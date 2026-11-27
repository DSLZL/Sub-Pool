package backups

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
)

const backgroundAuthorityMigration = "migrations/040_background_authority.sql"

func schemaBeforeBackgroundAuthority(shape schema) (schema, error) {
	previous := shape
	previous.Migrations = maps.Clone(shape.Migrations)
	delete(previous.Migrations, backgroundAuthorityMigration)
	previous.Tables = maps.Clone(shape.Tables)
	users := previous.Tables["auth_users"]
	users.Columns = slices.DeleteFunc(slices.Clone(users.Columns), func(c column) bool {
		return c.Name == "background_min_revision"
	})
	users.Constraints = slices.DeleteFunc(slices.Clone(users.Constraints), func(definition string) bool {
		name, _, _ := strings.Cut(definition, ":")
		return name == "auth_users_background_min_revision_check" || name == "auth_users_background_min_revision_not_null"
	})
	previous.Tables[users.Name] = users
	descriptor, err := json.Marshal(slices.SortedFunc(maps.Values(previous.Tables), func(a, b tableSchema) int {
		return strings.Compare(a.Name, b.Name)
	}))
	if err != nil {
		return schema{}, err
	}
	previous.Fingerprint = hash(descriptor)
	return previous, nil
}

func compatibleBackgroundAuthoritySnapshot(shape schema, data snapshot) (snapshot, error) {
	previous, err := schemaBeforeBackgroundAuthority(shape)
	if err != nil {
		return snapshot{}, err
	}
	upgraded, err := compatibleSnapshot(previous, data)
	if err != nil {
		return snapshot{}, err
	}
	tables := archiveBusinessTables(previous)
	if !reflect.DeepEqual(upgraded.Migrations, previous.Migrations) || len(upgraded.Tables) != len(tables) {
		return snapshot{}, ErrSchema
	}
	at := slices.Index(tables, "auth_users")
	users := upgraded.Tables[at]
	if users.Name != "auth_users" || !reflect.DeepEqual(users.Columns, names(previous.Tables["auth_users"].Columns)) || users.Rows == nil {
		return snapshot{}, ErrSchema
	}
	rows := make([]json.RawMessage, len(users.Rows))
	for i, body := range users.Rows {
		var row map[string]json.RawMessage
		if !rowFields(body, users.Columns) || json.Unmarshal(body, &row) != nil {
			return snapshot{}, ErrInvalid
		}
		row["background_min_revision"] = row["revision"]
		if rows[i], err = json.Marshal(row); err != nil {
			return snapshot{}, ErrInvalid
		}
	}
	users.Columns, users.Rows = names(shape.Tables[users.Name].Columns), rows
	upgraded.Tables = slices.Clone(upgraded.Tables)
	upgraded.Tables[at] = users
	upgraded.SchemaFingerprint, upgraded.Migrations = shape.Fingerprint, shape.Migrations
	return upgraded, nil
}
