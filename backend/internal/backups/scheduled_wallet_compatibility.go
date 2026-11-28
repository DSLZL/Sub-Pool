package backups

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
)

func schemaBeforeScheduledWallets(shape schema) (schema, error) {
	if _, present := shape.Migrations[scheduledWalletMigration]; !present {
		return shape, nil
	}
	previous := shape
	previous.Migrations = maps.Clone(shape.Migrations)
	delete(previous.Migrations, scheduledWalletMigration)
	previous.Tables = maps.Clone(shape.Tables)
	delete(previous.Tables, "weekly_wallet_recommendations")
	delete(previous.Tables, "weekly_wallet_recommendation_queue")
	claims := previous.Tables["background_work_claims"]
	claims.Constraints = slices.Clone(claims.Constraints)
	for i, definition := range claims.Constraints {
		if strings.HasPrefix(definition, "background_work_claims_kind_check:") {
			claims.Constraints[i] = strings.Replace(definition, ", 'wallet_sample'::text, 'weekly_wallet_recommendation'::text", "", 1)
		}
	}
	previous.Tables[claims.Name] = claims
	wallet := previous.Tables["wallet_reads"]
	wallet.Columns = slices.DeleteFunc(slices.Clone(wallet.Columns), func(c column) bool { return c.Name == "trigger" })
	wallet.Constraints = slices.DeleteFunc(slices.Clone(wallet.Constraints), func(value string) bool {
		return strings.HasPrefix(value, "wallet_reads_trigger_check:")
	})
	wallet.Indexes = slices.DeleteFunc(slices.Clone(wallet.Indexes), func(value string) bool {
		return strings.HasPrefix(value, "CREATE INDEX wallet_reads_scheduled_idx ON ")
	})
	previous.Tables[wallet.Name] = wallet
	return withCatalogFingerprint(previous)
}

func compatibleScheduledWalletSnapshot(shape schema, data snapshot) (snapshot, error) {
	previous, err := schemaBeforeScheduledWallets(shape)
	if err != nil {
		return snapshot{}, err
	}
	upgraded, err := compatibleSnapshot(previous, data)
	if err != nil || !reflect.DeepEqual(upgraded.Migrations, previous.Migrations) ||
		!reflect.DeepEqual(upgraded.Excluded, archiveExclusions(previous)) ||
		len(upgraded.Tables) != len(archiveBusinessTables(previous)) {
		return snapshot{}, ErrSchema
	}
	upgraded.Tables = slices.Clone(upgraded.Tables)
	index := slices.IndexFunc(upgraded.Tables, func(t tableData) bool { return t.Name == "wallet_reads" })
	if index < 0 {
		return snapshot{}, ErrSchema
	}
	wallet := upgraded.Tables[index]
	if !reflect.DeepEqual(wallet.Columns, names(previous.Tables[wallet.Name].Columns)) || wallet.Rows == nil {
		return snapshot{}, ErrSchema
	}
	rows := make([]json.RawMessage, len(wallet.Rows))
	for i, body := range wallet.Rows {
		if !rowFields(body, wallet.Columns) {
			return snapshot{}, ErrInvalid
		}
		var row map[string]json.RawMessage
		if json.Unmarshal(body, &row) != nil {
			return snapshot{}, ErrInvalid
		}
		row["trigger"] = json.RawMessage("null")
		if rows[i], err = json.Marshal(row); err != nil {
			return snapshot{}, ErrInvalid
		}
	}
	wallet.Columns, wallet.Rows = names(shape.Tables[wallet.Name].Columns), rows
	upgraded.Tables[index] = wallet
	const recommendations = "weekly_wallet_recommendations"
	upgraded.Tables = append(upgraded.Tables, tableData{Name: recommendations, Columns: names(shape.Tables[recommendations].Columns), Rows: []json.RawMessage{}})
	upgraded.SchemaFingerprint, upgraded.Migrations, upgraded.Excluded = shape.Fingerprint, shape.Migrations, archiveExclusions(shape)
	return upgraded, nil
}
