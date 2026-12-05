package backups

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
)

const sourceExpiryMigration = "migrations/038_source_block_expiry.sql"
const backgroundMonitoringMigration = "migrations/041_background_monitoring.sql"
const backgroundWorkersMigration = "migrations/042_background_workers.sql"
const usageProjectionMigration = "migrations/043_usage_fact_projection.sql"
const weeklyProjectionMigration = "migrations/044_weekly_observation_projection.sql"
const usageSegmentMigration = "migrations/045_usage_segment_summary.sql"
const scheduledWalletMigration = "migrations/046_scheduled_wallets.sql"

func schemaBeforeUsageSegments(shape schema) (schema, error) {
	if _, present := shape.Migrations[usageSegmentMigration]; !present {
		return shape, nil
	}
	previous := shape
	previous.Migrations = maps.Clone(shape.Migrations)
	delete(previous.Migrations, usageSegmentMigration)
	previous.Tables = maps.Clone(shape.Tables)
	progress := previous.Tables["usage_projection_progress"]
	progress.Columns = slices.DeleteFunc(slices.Clone(progress.Columns), func(c column) bool {
		return c.Name == "segment_bounds" || c.Name == "segment_summary"
	})
	previous.Tables[progress.Name] = progress
	return withCatalogFingerprint(previous)
}

func schemaBeforeReadProjections(shape schema) (schema, error) {
	previous := shape
	previous.Migrations = maps.Clone(shape.Migrations)
	delete(previous.Migrations, usageProjectionMigration)
	delete(previous.Migrations, weeklyProjectionMigration)
	delete(previous.Migrations, usageSegmentMigration)
	previous.Tables = maps.Clone(shape.Tables)
	for _, name := range readProjectionTables {
		delete(previous.Tables, name)
	}
	return withCatalogFingerprint(previous)
}

func withCatalogFingerprint(shape schema) (schema, error) {
	body, err := json.Marshal(slices.SortedFunc(maps.Values(shape.Tables), func(a, b tableSchema) int {
		return strings.Compare(a.Name, b.Name)
	}))
	if err != nil {
		return schema{}, err
	}
	shape.Fingerprint = hash(body)
	return shape, nil
}

func schemaBeforeBackgroundWorkers(shape schema) (schema, error) {
	previous := shape
	previous.Migrations = maps.Clone(shape.Migrations)
	delete(previous.Migrations, backgroundWorkersMigration)
	previous.Tables = maps.Clone(shape.Tables)
	delete(previous.Tables, "background_work_claims")
	delete(previous.Tables, "upstream_request_budgets")
	return withCatalogFingerprint(previous)
}

func schemaBeforeBackgroundMonitoring(shape schema) (schema, error) {
	// Excluded rows still contribute their table descriptors to the archive fingerprint.
	previous := shape
	previous.Migrations = maps.Clone(shape.Migrations)
	delete(previous.Migrations, backgroundMonitoringMigration)
	previous.Tables = maps.Clone(shape.Tables)
	worker := previous.Tables["monitoring_worker"]
	worker.Columns = slices.DeleteFunc(slices.Clone(worker.Columns), func(c column) bool {
		return c.Name == "setup_state" || c.Name == "background_results"
	})
	worker.Constraints = slices.DeleteFunc(slices.Clone(worker.Constraints), func(definition string) bool {
		name, _, _ := strings.Cut(definition, ":")
		switch name {
		case "monitoring_worker_setup_state_check", "monitoring_worker_setup_state_not_null",
			"monitoring_worker_background_results_check", "monitoring_worker_background_results_not_null":
			return true
		default:
			return false
		}
	})
	previous.Tables[worker.Name] = worker
	descriptor, err := json.Marshal(slices.SortedFunc(maps.Values(previous.Tables), func(a, b tableSchema) int {
		return strings.Compare(a.Name, b.Name)
	}))
	if err != nil {
		return schema{}, err
	}
	previous.Fingerprint = hash(descriptor)
	return previous, nil
}

// Derive the exact 037 catalog used to authenticate pre-expiry archive contents.
func schemaBeforeSourceExpiry(shape schema) (schema, error) {
	previous := shape
	previous.Migrations = maps.Clone(shape.Migrations)
	delete(previous.Migrations, sourceExpiryMigration)
	previous.Tables = maps.Clone(shape.Tables)
	rules := previous.Tables["source_blocks"]
	rules.Columns = slices.DeleteFunc(slices.Clone(rules.Columns), func(c column) bool {
		return c.Name == "reason" || c.Name == "expires_at"
	})
	rules.Constraints = slices.DeleteFunc(slices.Clone(rules.Constraints), func(definition string) bool {
		name, _, _ := strings.Cut(definition, ":")
		return name == "source_blocks_reason_check" || name == "source_blocks_expires_at_check"
	})
	rules.Indexes = slices.DeleteFunc(slices.Clone(rules.Indexes), func(definition string) bool {
		return strings.HasPrefix(definition, "CREATE INDEX source_blocks_expiry_idx ON ")
	})
	previous.Tables[rules.Name] = rules
	tables := slices.SortedFunc(maps.Values(previous.Tables), func(a, b tableSchema) int {
		return strings.Compare(a.Name, b.Name)
	})
	descriptor, err := json.Marshal(tables)
	if err != nil {
		return schema{}, err
	}
	previous.Fingerprint = hash(descriptor)
	return previous, nil
}

func compatibleSnapshot(shape schema, data snapshot) (snapshot, error) {
	if data.SchemaFingerprint == shape.Fingerprint && reflect.DeepEqual(data.Migrations, shape.Migrations) {
		return data, nil
	}
	if _, present := shape.Migrations[weeklyWalletCycleResolutionMigration]; present {
		previous, err := schemaBeforeWeeklyCycleResolutions(shape)
		if err != nil {
			return snapshot{}, err
		}
		upgraded, err := compatibleSnapshot(previous, data)
		if err != nil || len(upgraded.Tables) != len(archiveBusinessTables(previous)) {
			return snapshot{}, ErrSchema
		}
		upgraded.Tables = append(slices.Clone(upgraded.Tables), tableData{
			Name: weeklyWalletCycleResolutionTable, Columns: names(shape.Tables[weeklyWalletCycleResolutionTable].Columns), Rows: []json.RawMessage{},
		})
		upgraded.SchemaFingerprint, upgraded.Migrations = shape.Fingerprint, shape.Migrations
		return upgraded, nil
	}
	if _, present := shape.Migrations[weeklyCalibrationMigration]; present {
		previous, err := schemaBeforeWeeklyCalibration(shape)
		if err != nil {
			return snapshot{}, err
		}
		upgraded, err := compatibleSnapshot(previous, data)
		if err != nil || !reflect.DeepEqual(upgraded.Migrations, previous.Migrations) ||
			!reflect.DeepEqual(upgraded.Excluded, archiveExclusions(previous)) {
			return snapshot{}, ErrSchema
		}
		upgraded.SchemaFingerprint, upgraded.Migrations = shape.Fingerprint, shape.Migrations
		return upgraded, nil
	}
	if _, present := shape.Migrations[scheduledWalletMigration]; present {
		return compatibleScheduledWalletSnapshot(shape, data)
	}
	var priorCatalog func(schema) (schema, error)
	if _, present := shape.Migrations[usageSegmentMigration]; present {
		priorCatalog = schemaBeforeUsageSegments
	} else if _, present := shape.Migrations[weeklyProjectionMigration]; present {
		priorCatalog = schemaBeforeReadProjections
	} else if _, present := shape.Migrations[backgroundWorkersMigration]; present {
		priorCatalog = schemaBeforeBackgroundWorkers
	}
	if priorCatalog != nil {
		previous, err := priorCatalog(shape)
		if err != nil {
			return snapshot{}, err
		}
		upgraded, err := compatibleSnapshot(previous, data)
		if err != nil || !reflect.DeepEqual(upgraded.Migrations, previous.Migrations) || !reflect.DeepEqual(upgraded.Excluded, archiveExclusions(previous)) {
			return snapshot{}, ErrSchema
		}
		upgraded.SchemaFingerprint, upgraded.Migrations, upgraded.Excluded = shape.Fingerprint, shape.Migrations, archiveExclusions(shape)
		return upgraded, nil
	}
	if _, present := shape.Migrations[backgroundMonitoringMigration]; present {
		previous, err := schemaBeforeBackgroundMonitoring(shape)
		if err != nil {
			return snapshot{}, err
		}
		upgraded, err := compatibleSnapshot(previous, data)
		if err != nil || !reflect.DeepEqual(upgraded.Migrations, previous.Migrations) {
			return snapshot{}, ErrSchema
		}
		upgraded.SchemaFingerprint, upgraded.Migrations = shape.Fingerprint, shape.Migrations
		return upgraded, nil
	}
	if data.SchemaFingerprint == shape.Fingerprint {
		return snapshot{}, ErrSchema
	}
	if _, present := shape.Migrations[backgroundAuthorityMigration]; present {
		return compatibleBackgroundAuthoritySnapshot(shape, data)
	}
	if _, present := shape.Migrations[weeklyIssuanceMigration]; present {
		previous, err := schemaBeforeWeeklyIssuance(shape)
		if err != nil {
			return snapshot{}, err
		}
		upgraded, err := compatibleSnapshot(previous, data)
		if err != nil || !reflect.DeepEqual(upgraded.Migrations, previous.Migrations) || len(upgraded.Tables) != len(archiveBusinessTables(previous)) {
			return snapshot{}, ErrSchema
		}
		upgraded.Tables = slices.Clone(upgraded.Tables)
		for _, name := range weeklyIssuanceTables {
			upgraded.Tables = append(upgraded.Tables, tableData{Name: name, Columns: names(shape.Tables[name].Columns), Rows: []json.RawMessage{}})
		}
		sequence := shape.Tables["weekly_wallet_issuances"].Columns[0].Sequence
		upgraded.Sequences = append(slices.Clone(upgraded.Sequences), sequenceNext{Table: "weekly_wallet_issuances", Column: "id", Next: sequence.Start})
		upgraded.SchemaFingerprint, upgraded.Migrations = shape.Fingerprint, shape.Migrations
		return upgraded, nil
	}
	previous, err := schemaBeforeSourceExpiry(shape)
	if err != nil {
		return snapshot{}, err
	}
	upgraded, err := nativeFinancialCompatibleSnapshot(previous, data)
	if err != nil {
		return snapshot{}, err
	}
	tables := archiveBusinessTables(shape)
	at := slices.Index(tables, "source_blocks")
	if len(upgraded.Tables) != len(tables) {
		return snapshot{}, ErrSchema
	}
	rules := upgraded.Tables[at]
	if rules.Name != "source_blocks" || !reflect.DeepEqual(rules.Columns, names(previous.Tables[rules.Name].Columns)) || rules.Rows == nil {
		return snapshot{}, ErrSchema
	}
	rows := make([]json.RawMessage, len(rules.Rows))
	for i, body := range rules.Rows {
		if !rowFields(body, rules.Columns) {
			return snapshot{}, ErrInvalid
		}
		var row map[string]json.RawMessage
		if err = json.Unmarshal(body, &row); err != nil {
			return snapshot{}, ErrInvalid
		}
		row["reason"], row["expires_at"] = json.RawMessage("null"), json.RawMessage("null")
		if rows[i], err = json.Marshal(row); err != nil {
			return snapshot{}, ErrInvalid
		}
	}
	rules.Columns, rules.Rows = names(shape.Tables[rules.Name].Columns), rows
	upgraded.Tables = slices.Clone(upgraded.Tables)
	upgraded.Tables[at] = rules
	upgraded.SchemaFingerprint, upgraded.Migrations = shape.Fingerprint, shape.Migrations
	return upgraded, nil
}
