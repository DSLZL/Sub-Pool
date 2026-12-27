package backups

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/database"
)

// Runtime identities and target-local recovery material never travel in a business archive.
var legacyExcludedTables = []string{"auth_sessions", "backup_archives", "monitoring_worker", "restore_plans"}
var beforeWorkerExclusions = []string{"auth_sessions", "backup_archives", "backup_blob_chunks", "backup_blobs", "monitoring_worker", "restore_plans"}
var beforeReadProjectionExclusions = []string{"auth_sessions", "background_work_claims", "backup_archives", "backup_blob_chunks", "backup_blobs", "monitoring_worker", "restore_plans", "upstream_request_budgets"}
var readProjectionTables = []string{"usage_fact_projections", "usage_projection_progress", "weekly_observation_checkpoints", "weekly_observation_projections"}
var beforeScheduledWalletExclusions = append(append([]string{}, beforeReadProjectionExclusions...), readProjectionTables...)
var excludedTables = append(slices.Clone(beforeScheduledWalletExclusions), "weekly_wallet_recommendation_queue")

const (
	weeklyGroupsMigration                = "migrations/035_weekly_wallet_groups.sql"
	streamingMigration                   = "migrations/037_streaming_backups.sql"
	backgroundWorkersMigration           = "migrations/042_background_workers.sql"
	usageProjectionMigration             = "migrations/043_usage_fact_projection.sql"
	weeklyProjectionMigration            = "migrations/044_weekly_observation_projection.sql"
	scheduledWalletMigration             = "migrations/046_scheduled_wallets.sql"
	weeklyWalletCycleResolutionMigration = "migrations/048_weekly_wallet_cycle_resolutions.sql"
	retireAuditMigration                 = "migrations/049_retire_obsolete_audit_storage.sql"
	weeklyWalletCycleResolutionTable     = "weekly_wallet_cycle_resolutions"
)

func archiveExclusions(shape schema) []string {
	if _, current := shape.Migrations[scheduledWalletMigration]; current {
		return excludedTables
	}
	if _, current := shape.Migrations[weeklyProjectionMigration]; current {
		return beforeScheduledWalletExclusions
	}
	if _, current := shape.Migrations[backgroundWorkersMigration]; current {
		return beforeReadProjectionExclusions
	}
	if _, streamed := shape.Migrations[streamingMigration]; streamed {
		return beforeWorkerExclusions
	}
	return legacyExcludedTables
}

var singletonTables = []string{"connection_config", "monitoring_config", "notification_config", "security_config", "system_settings", "wallet_automation"}
var historicalBusinessTables = []string{
	"account_events", "announcement_reads", "auth_api_keys", "auth_events", "auth_login_limits", "auth_users",
	"collection_jobs", "collection_runs", "connection_config", "connection_sources", "dispatch_events", "dispatch_pauses", "estimate_config", "estimate_results",
	"maintenance_plans", "managed_accounts", "management_events", "monitoring_config", "native_wallet_financial_samples", "native_weekly_estimates", "notification_config", "notifications",
	"observation_changes", "observation_management", "participant_bindings", "participant_events", "participants",
	"pool_contract_accounts", "pool_contract_participants", "pool_contracts", "pool_events", "pools", "pricing_changes", "pricing_events", "quota_observations",
	"security_config", "source_blocks", "system_events", "system_settings", "temporary_events", "temporary_exits", "temporary_rounds", "upstream_write_grants", "usage_attributions", "usage_capture_facts",
	"usage_captures", "usage_day_jobs", "usage_events", "wallet_application_requests", "wallet_application_results", "wallet_automation", "wallet_reads", "wallet_recommendations", "weekly_wallet_allocations", "weekly_wallet_groups",
	"weekly_wallet_issuance_phases", "weekly_wallet_issuances", "weekly_wallet_recommendations",
	weeklyWalletCycleResolutionTable,
}
var retiredAuditTables = []string{"account_events", "pool_events", "pricing_events", "system_events", "usage_events", "wallet_automation"}
var beforeManualIssuance = slices.DeleteFunc(slices.Clone(historicalBusinessTables), func(name string) bool {
	return slices.Contains(retiredAuditTables, name)
})
var beforeAllowances = append(slices.Clone(beforeManualIssuance), "manual_issuance_items")
var beforeReconciliation = append(slices.Clone(beforeAllowances), "allowance_reserves", "allowance_rounds", "allowance_operations")
var beforeOperations = append(slices.Clone(beforeReconciliation), "wallet_debts", "wallet_corrections")
var businessTables = append(slices.Clone(beforeOperations), "operation_incidents")

func businessCatalog(shape schema) []string {
	if shape.Migrations[retireAuditMigration] == "" {
		return historicalBusinessTables
	}
	if shape.Migrations["migrations/052_manual_issuance.sql"] == "" {
		return beforeManualIssuance
	}
	if shape.Migrations["migrations/053_allowances.sql"] == "" {
		return beforeAllowances
	}
	if shape.Migrations["migrations/054_wallet_reconciliation.sql"] == "" {
		return beforeReconciliation
	}
	if shape.Migrations["migrations/055_operation_incidents.sql"] == "" {
		return beforeOperations
	}
	return businessTables
}

type column struct {
	Name      string              `json:"name"`
	Type      string              `json:"type"`
	NotNull   bool                `json:"not_null"`
	Identity  string              `json:"identity"`
	Generated string              `json:"generated"`
	Default   string              `json:"default"`
	Sequence  *sequenceDefinition `json:"sequence"`
}
type sequenceDefinition struct {
	Name      string `json:"name"`
	Start     string `json:"start"`
	Increment string `json:"increment"`
	Min       string `json:"min"`
	Max       string `json:"max"`
	Cache     string `json:"cache"`
	Cycle     bool   `json:"cycle"`
}
type tableSchema struct {
	Name        string   `json:"name"`
	Columns     []column `json:"columns"`
	Primary     []string `json:"primary"`
	Constraints []string `json:"constraints"`
	Indexes     []string `json:"indexes"`
	Triggers    []string `json:"triggers"`
}
type schema struct {
	Namespace   string
	Fingerprint string
	Migrations  map[string]string
	Tables      map[string]tableSchema
}

func ident(parts ...string) string        { return pgx.Identifier(parts).Sanitize() }
func (s schema) table(name string) string { return ident(s.Namespace, name) }
func tempTable(name string) string        { return ident("pg_temp", "sp_restore_"+name) }

func archiveBusinessTables(shape schema) []string {
	var tables []string
	for _, name := range businessCatalog(shape) {
		if _, exists := shape.Tables[name]; exists {
			tables = append(tables, name)
		}
	}
	return tables
}

func names(columns []column) []string {
	result := make([]string, len(columns))
	for i, c := range columns {
		result[i] = c.Name
	}
	return result
}
func columnSQL(columns []string) string {
	result := make([]string, len(columns))
	for i, c := range columns {
		result[i] = ident(c)
	}
	return strings.Join(result, ",")
}

func readSchema(ctx context.Context, tx pgx.Tx) (schema, error) {
	expected, err := database.MigrationManifest()
	if err != nil {
		return schema{}, err
	}
	return readSchemaWithManifest(ctx, tx, expected)
}

func readSchemaWithManifest(ctx context.Context, tx pgx.Tx, expected map[string]string) (schema, error) {
	s := schema{Tables: map[string]tableSchema{}}
	if err := tx.QueryRow(ctx, `SELECT current_schema()`).Scan(&s.Namespace); err != nil {
		return s, err
	}
	rows, err := tx.Query(ctx, `SELECT name,digest FROM schema_migrations ORDER BY name`)
	if err != nil {
		return s, err
	}
	s.Migrations = map[string]string{}
	for rows.Next() {
		var name, digest string
		if err = rows.Scan(&name, &digest); err != nil {
			break
		}
		s.Migrations[name] = digest
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return s, err
	}
	if !reflect.DeepEqual(expected, s.Migrations) {
		return s, ErrSchema
	}
	actual, err := schemaTableNames(ctx, tx, s.Namespace)
	if err != nil {
		return s, err
	}
	want := append(append(slices.Clone(businessCatalog(s)), archiveExclusions(s)...), "schema_migrations")
	if _, current := s.Migrations[scheduledWalletMigration]; !current {
		want = slices.DeleteFunc(want, func(name string) bool { return name == "weekly_wallet_recommendations" })
	}
	if _, current := s.Migrations[weeklyWalletCycleResolutionMigration]; !current {
		want = slices.DeleteFunc(want, func(name string) bool { return name == weeklyWalletCycleResolutionTable })
	}
	sort.Strings(want)
	if !reflect.DeepEqual(actual, want) {
		return s, ErrSchema
	}
	return describeSchema(ctx, tx, s, want)
}

func schemaTableNames(ctx context.Context, tx pgx.Tx, namespace string) ([]string, error) {
	var tables []string
	err := tx.QueryRow(ctx, `SELECT ARRAY(SELECT relname FROM pg_class WHERE relnamespace=$1::regnamespace
		AND relkind IN ('r','p','v','m','f') ORDER BY relname)`, ident(namespace)).Scan(&tables)
	return tables, err
}

func describeSchema(ctx context.Context, tx pgx.Tx, s schema, tables []string) (schema, error) {
	normalize := func(value string) string {
		value = strings.ReplaceAll(value, ident(s.Namespace)+".", "")
		return strings.ReplaceAll(value, s.Namespace+".", "")
	}
	descriptors := make([]tableSchema, 0, len(tables))
	for _, name := range tables {
		t := tableSchema{Name: name, Columns: []column{}, Primary: []string{}, Constraints: []string{}, Indexes: []string{}, Triggers: []string{}}
		rows, err := tx.Query(ctx, `SELECT a.attname,format_type(a.atttypid,a.atttypmod),a.attnotnull,a.attidentity::text,a.attgenerated::text,COALESCE(pg_get_expr(d.adbin,d.adrelid),'') FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum WHERE a.attrelid=$1::regclass AND a.attnum>0 AND NOT a.attisdropped ORDER BY a.attnum`, s.table(name))
		if err != nil {
			return s, err
		}
		for rows.Next() {
			var c column
			if err = rows.Scan(&c.Name, &c.Type, &c.NotNull, &c.Identity, &c.Generated, &c.Default); err != nil {
				break
			}
			c.Default = normalize(c.Default)
			if c.Generated != "" {
				err = ErrSchema
				break
			}
			t.Columns = append(t.Columns, c)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return s, err
		}
		if err = tx.QueryRow(ctx, `SELECT ARRAY(SELECT a.attname FROM pg_constraint c CROSS JOIN LATERAL unnest(c.conkey) WITH ORDINALITY k(num,ord) JOIN pg_attribute a ON a.attrelid=c.conrelid AND a.attnum=k.num WHERE c.conrelid=$1::regclass AND c.contype='p' ORDER BY k.ord)`, s.table(name)).Scan(&t.Primary); err != nil {
			return s, err
		}
		if len(t.Primary) == 0 {
			return s, ErrSchema
		}
		queries := []struct {
			sql string
			out *[]string
		}{
			{`SELECT conname||':'||pg_get_constraintdef(oid,true) FROM pg_constraint WHERE conrelid=$1::regclass ORDER BY conname`, &t.Constraints},
			{`SELECT pg_get_indexdef(indexrelid,0,true) FROM pg_index WHERE indrelid=$1::regclass ORDER BY indexrelid::regclass::text`, &t.Indexes},
			{`SELECT pg_get_triggerdef(oid,true) FROM pg_trigger WHERE tgrelid=$1::regclass AND NOT tgisinternal ORDER BY tgname`, &t.Triggers},
		}
		for _, q := range queries {
			rows, err = tx.Query(ctx, q.sql, s.table(name))
			if err != nil {
				return s, err
			}
			for rows.Next() {
				var value string
				if err = rows.Scan(&value); err != nil {
					break
				}
				*q.out = append(*q.out, normalize(value))
			}
			if err == nil {
				err = rows.Err()
			}
			rows.Close()
			if err != nil {
				return s, err
			}
		}
		// Product migrations install no custom triggers; imports must not execute an added hook.
		if len(t.Triggers) != 0 {
			return s, ErrSchema
		}
		for i, c := range t.Columns {
			if c.Identity == "" && !strings.HasPrefix(c.Default, "nextval(") {
				continue
			}
			var seq string
			if err = tx.QueryRow(ctx, `SELECT pg_get_serial_sequence($1,$2)`, s.table(name), c.Name).Scan(&seq); err != nil {
				return s, err
			}
			var d sequenceDefinition
			if err = tx.QueryRow(ctx, `SELECT c.relname,s.seqstart::text,s.seqincrement::text,s.seqmin::text,s.seqmax::text,s.seqcache::text,s.seqcycle FROM pg_sequence s JOIN pg_class c ON c.oid=s.seqrelid WHERE s.seqrelid=$1::regclass`, seq).Scan(&d.Name, &d.Start, &d.Increment, &d.Min, &d.Max, &d.Cache, &d.Cycle); err != nil {
				return s, err
			}
			if d.Increment != "1" || d.Cycle || d.Cache != "1" {
				return s, ErrSchema
			}
			t.Columns[i].Sequence = &d
		}
		s.Tables[name] = t
		descriptors = append(descriptors, t)
	}
	body, err := json.Marshal(descriptors)
	if err != nil {
		return s, err
	}
	s.Fingerprint = hash(body)
	return s, nil
}

func validateRows(ctx context.Context, tx pgx.Tx, shape schema, data snapshot) error {
	tables := archiveBusinessTables(shape)
	if data.Format != fileFormat || data.SchemaFingerprint != shape.Fingerprint || !reflect.DeepEqual(data.Migrations, shape.Migrations) || !reflect.DeepEqual(data.Excluded, archiveExclusions(shape)) || len(data.Tables) != len(tables) {
		return ErrSchema
	}
	for i, name := range tables {
		t := data.Tables[i]
		expected := shape.Tables[name]
		if t.Name != name || !reflect.DeepEqual(t.Columns, names(expected.Columns)) || t.Rows == nil || len(t.Rows) > maxTableRows {
			return ErrSchema
		}
		if slices.Contains(singletonTables, name) && len(t.Rows) != 1 {
			return ErrInvalid
		}
		for _, row := range t.Rows {
			if !rowFields(row, t.Columns) {
				return ErrInvalid
			}
		}
		if err := createCandidate(ctx, tx, shape, name); err != nil {
			return err
		}
		body, err := json.Marshal(t.Rows)
		if err != nil {
			return ErrInvalid
		}
		if err = insertCandidate(ctx, tx, shape, name, t.Columns, body); err != nil {
			return err
		}
	}
	return validateCandidate(ctx, tx, shape, data.IncludeSecrets, data.Sequences)
}

func createCandidate(ctx context.Context, tx pgx.Tx, shape schema, name string) error {
	_, err := tx.Exec(ctx, `CREATE TEMP TABLE `+tempTable(name)+` (LIKE `+shape.table(name)+` INCLUDING ALL) ON COMMIT DROP`)
	return err
}

func insertCandidate(ctx context.Context, tx pgx.Tx, shape schema, name string, columns []string, body []byte) error {
	list := columnSQL(columns)
	if _, err := tx.Exec(ctx, `INSERT INTO `+tempTable(name)+` (`+list+`) OVERRIDING SYSTEM VALUE SELECT `+list+` FROM json_populate_recordset(NULL::`+shape.table(name)+`,$1::json)`, string(body)); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrInvalid
	}
	return nil
}

func validateCandidate(ctx context.Context, tx pgx.Tx, shape schema, includeSecrets bool, sequences []sequenceNext) error {
	// LIKE copies checks, indexes and uniqueness; foreign keys must refer to the candidate tables.
	tables := archiveBusinessTables(shape)
	for _, name := range tables {
		rows, err := tx.Query(ctx, `SELECT c.conname,pg_get_constraintdef(c.oid,true),c.confrelid::regclass::text,r.relname FROM pg_constraint c JOIN pg_class r ON r.oid=c.confrelid WHERE c.conrelid=$1::regclass AND c.contype='f' ORDER BY c.conname`, shape.table(name))
		if err != nil {
			return err
		}
		type constraint struct{ name, definition, reference, target string }
		var all []constraint
		for rows.Next() {
			var c constraint
			if err = rows.Scan(&c.name, &c.definition, &c.reference, &c.target); err != nil {
				break
			}
			all = append(all, c)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return err
		}
		for _, c := range all {
			if !slices.Contains(tables, c.target) {
				return ErrSchema
			}
			needle := "REFERENCES " + c.reference
			if !strings.Contains(c.definition, needle) {
				return errors.New("foreign key descriptor unavailable")
			}
			definition := strings.Replace(c.definition, needle, "REFERENCES "+tempTable(c.target), 1)
			if _, err = tx.Exec(ctx, `ALTER TABLE `+tempTable(name)+` ADD CONSTRAINT `+ident(c.name)+` `+definition); err != nil {
				return ErrInvalid
			}
		}
	}
	var admin bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+tempTable("auth_users")+` WHERE role='admin' AND enabled)`).Scan(&admin); err != nil {
		return err
	}
	if !admin {
		return ErrInvalid
	}
	if !includeSecrets {
		var clean bool
		if err := tx.QueryRow(ctx, `SELECT c.secret IS NULL AND c.credential_kind IS NULL AND n.secret IS NULL FROM `+tempTable("connection_config")+` c CROSS JOIN `+tempTable("notification_config")+` n`).Scan(&clean); err != nil {
			return ErrInvalid
		}
		if !clean {
			return ErrInvalid
		}
	}
	return validateSequences(ctx, tx, shape, snapshot{Sequences: sequences})
}
