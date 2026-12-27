package backups

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"sub-pool/backend/internal/database"
)

type verifiedMigration struct {
	name, digest, sql string
}

func replayFiles(t *testing.T) []verifiedMigration {
	t.Helper()
	manifest, err := database.MigrationManifest()
	if err != nil {
		t.Fatal(err)
	}
	files := make([]verifiedMigration, 0, len(manifest))
	for _, name := range slices.Sorted(maps.Keys(manifest)) {
		body, err := os.ReadFile(filepath.Join("..", "database", name))
		if err != nil || hash(body) != manifest[name] {
			t.Fatalf("migration %s does not match its embedded digest: %v", name, err)
		}
		files = append(files, verifiedMigration{name, manifest[name], string(body)})
	}
	return files
}

func replayManifest(files []verifiedMigration) map[string]string {
	out := make(map[string]string, len(files))
	for _, file := range files {
		out[file.name] = file.digest
	}
	return out
}

func applyFixtureMigrations(t *testing.T, ctx context.Context, tx pgx.Tx, files []verifiedMigration) {
	t.Helper()
	for _, file := range files {
		if _, err := tx.Exec(ctx, file.sql); err != nil {
			t.Fatalf("replay %s: %v", file.name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations(name,digest) VALUES($1,$2)`, file.name, file.digest); err != nil {
			t.Fatal(err)
		}
	}
}

func historicalFixture(t *testing.T, ctx context.Context, tx pgx.Tx, version int) schema {
	t.Helper()
	live, err := readSchema(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	namespace := "restore_fixture_" + id(t)
	if _, err = tx.Exec(ctx, `CREATE SCHEMA `+ident(namespace)); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SELECT set_config('search_path',$1,true)`, ident(namespace)+", pg_temp"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `CREATE TABLE schema_migrations(name text PRIMARY KEY,digest text NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	files := replayFiles(t)[:version]
	applyFixtureMigrations(t, ctx, tx, files)
	tables, err := schemaTableNames(ctx, tx, namespace)
	if err != nil {
		t.Fatal(err)
	}
	source, err := describeSchema(ctx, tx, schema{Namespace: namespace, Migrations: replayManifest(files), Tables: map[string]tableSchema{}}, tables)
	if err != nil {
		t.Fatal(err)
	}
	order, err := importOrder(ctx, tx, source)
	if err != nil {
		t.Fatal(err)
	}
	order = slices.DeleteFunc(order, func(name string) bool {
		_, exists := live.Tables[name]
		return !exists
	})
	for _, name := range slices.Backward(order) {
		if _, err = tx.Exec(ctx, `DELETE FROM `+source.table(name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range order {
		liveColumns := names(live.Tables[name].Columns)
		columns := columnSQL(slices.DeleteFunc(names(source.Tables[name].Columns), func(column string) bool {
			return !slices.Contains(liveColumns, column)
		}))
		if _, err = tx.Exec(ctx, `INSERT INTO `+source.table(name)+` (`+columns+`) OVERRIDING SYSTEM VALUE SELECT `+columns+` FROM `+live.table(name)); err != nil {
			t.Fatal(err)
		}
	}
	sequences := []sequenceNext{}
	for _, name := range order {
		sequences, err = readSequenceHeads(ctx, tx, live, name, sequences)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err = restartSequences(ctx, tx, source, sequences); err != nil {
		t.Fatal(err)
	}
	return source
}

func encodeHistoricalStream(t *testing.T, ctx context.Context, tx pgx.Tx, shape schema, scope string, excluded []string) []byte {
	t.Helper()
	var raw bytes.Buffer
	encoder, err := newStreamEncoder(&raw, fixtureKey, scope, streamFormatForSchema(shape))
	if err != nil {
		t.Fatal(err)
	}
	footer, err := captureStream(ctx, tx, shape, scope, true, encoder)
	if err != nil {
		t.Fatal(err)
	}
	footer.Manifest.Excluded = excluded
	if err = encoder.finish(footer); err != nil {
		t.Fatal(err)
	}
	return raw.Bytes()
}

func historicalStream(t *testing.T, f fixture, version int) []byte {
	t.Helper()
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	source := historicalFixture(t, ctx, tx, version)
	return encodeHistoricalStream(t, ctx, tx, source, fullScope, archiveExclusions(source))
}

type upgradedFixture struct {
	fingerprint string
	rows        map[string]string
	sequences   []sequenceNext
}

func nativeUpgradeFixture(t *testing.T, ctx context.Context, tx pgx.Tx, source schema, suffix []verifiedMigration, scope string) upgradedFixture {
	t.Helper()
	sub, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Rollback(ctx)
	if scope == lightScope {
		order, err := importOrder(ctx, sub, source)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range slices.Backward(order) {
			if !included(scope, name) {
				if _, err = sub.Exec(ctx, `DELETE FROM `+source.table(name)); err != nil {
					t.Fatal(err)
				}
				for _, col := range source.Tables[name].Columns {
					if col.Sequence != nil {
						_, err = sub.Exec(ctx, `ALTER SEQUENCE `+ident(source.Namespace, col.Sequence.Name)+` RESTART WITH `+col.Sequence.Start)
						if err != nil {
							t.Fatal(err)
						}
					}
				}
			}
		}
	}
	applyFixtureMigrations(t, ctx, sub, suffix)
	current, err := readSchema(ctx, sub)
	if err != nil {
		t.Fatal(err)
	}
	sequences := []sequenceNext{}
	for _, name := range archiveBusinessTables(current) {
		sequences, err = readSequenceHeads(ctx, sub, current, name, sequences)
		if err != nil {
			t.Fatal(err)
		}
	}
	return upgradedFixture{current.Fingerprint, candidateRowDigests(t, ctx, sub, current, current.table), sequences}
}

func candidateRowDigests(t *testing.T, ctx context.Context, tx pgx.Tx, shape schema, table func(string) string) map[string]string {
	t.Helper()
	if _, err := tx.Exec(ctx, `SET LOCAL TIME ZONE 'UTC'`); err != nil {
		t.Fatal(err)
	}
	digests := make(map[string]string, len(businessTables))
	for _, name := range archiveBusinessTables(shape) {
		var rows string
		sql := `SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY ` + columnSQL(shape.Tables[name].Primary) + `),'[]'::jsonb)::text FROM ` + table(name) + ` r`
		if err := tx.QueryRow(ctx, sql).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		digests[name] = hash([]byte(rows))
	}
	return digests
}

func TestCurrentRestoreAcceptsHistoricalMigrationCheckpoints(t *testing.T) {
	f := setup(t)
	seedEveryBusinessTable(t, f)
	files := replayFiles(t)
	ctx := t.Context()
	for version := 35; version <= len(files); version++ {
		t.Run(fmt.Sprintf("%03d", version), func(t *testing.T) {
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			target, err := readSchema(ctx, tx)
			if err != nil {
				t.Fatal(err)
			}
			historical := historicalFixture(t, ctx, tx, version)
			if _, err = tx.Exec(ctx, `UPDATE `+historical.table("auth_users")+` SET revision=7`); err != nil {
				t.Fatal(err)
			}
			legacyProjection := version == 42 || version == 44
			if legacyProjection {
				if _, err = tx.Exec(ctx, `UPDATE connection_config SET diagnostic='{"checks":[
					{"id":"version.read","state":"available","reason":"VERSION_UNVERIFIED"}]}';
					UPDATE usage_day_jobs SET checkpoint='{"anchored":true,"anchor":9007199254740993,
						"total":12,"seen":7,"last":6,"stored":4,"last_page":"proof"}';
					UPDATE managed_accounts SET snapshot=snapshot||'{"account":{"platform":"openai","type":"oauth"}}';
					UPDATE pools p SET weekly_wallet=jsonb_build_object('revision','2','enabled',true,'account_id',a.account_id,
						'source_id',c.source_id,'connection_revision',c.revision::text)
					FROM pool_contracts pc JOIN pool_contract_accounts a ON a.contract_id=pc.id CROSS JOIN connection_config c
					WHERE pc.pool_id=p.id AND pc.revision=p.revision AND c.singleton`); err != nil {
					t.Fatal(err)
				}
			}
			excluded := archiveExclusions(historical)
			allowed := version != 43
			if !allowed {
				excluded = append(slices.Clone(excluded), "usage_fact_projections", "usage_projection_progress")
			}
			legacy, err := captureLegacySnapshot(ctx, tx, historical)
			if err != nil {
				t.Fatal(err)
			}
			legacy.Excluded = excluded
			archives := map[string][]byte{"v1": encodeLegacyForTest(t, f.s, legacy)}
			if version >= 37 {
				for _, scope := range []string{fullScope, lightScope} {
					archives[scope] = encodeHistoricalStream(t, ctx, tx, historical, scope, excluded)
				}
			}
			var full, light upgradedFixture
			if allowed {
				full = nativeUpgradeFixture(t, ctx, tx, historical, files[version:], fullScope)
				if version >= 37 {
					light = nativeUpgradeFixture(t, ctx, tx, historical, files[version:], lightScope)
				}
			}
			t.Logf("catalog %s; last migration %s SHA-256 %s", historical.Fingerprint, files[version-1].name, files[version-1].digest)
			if err = tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			for _, format := range slices.Sorted(maps.Keys(archives)) {
				t.Run(format, func(t *testing.T) {
					raw := archives[format]
					candidate, err := f.pool.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer candidate.Rollback(ctx)
					receipt, err := f.s.loadArchiveCandidate(ctx, candidate, target, bytes.NewReader(raw), int64(len(raw)))
					if tcAccepted := err == nil; tcAccepted != allowed || !allowed && !errors.Is(err, ErrSchema) {
						t.Fatalf("historical version %03d accepted=%t, want %t: %v", version, tcAccepted, allowed, err)
					}
					if !allowed {
						return
					}
					var path string
					var clean bool
					if err = candidate.QueryRow(ctx, `SELECT current_schema(),to_regclass('pg_temp.schema_migrations') IS NULL`).Scan(&path, &clean); err != nil || path != target.Namespace || !clean {
						t.Fatal("replay did not restore the live search path or remove its temporary catalog", path, clean, err)
					}
					want := full
					if format == lightScope {
						want = light
					}
					if want.fingerprint != target.Fingerprint {
						t.Fatal("native upgrade changed the expected current catalog")
					}
					got := candidateRowDigests(t, ctx, candidate, target, tempTable)
					for name, expected := range want.rows {
						if got[name] != expected {
							t.Errorf("upgraded candidate rows differ: %s", name)
						}
					}
					if !reflect.DeepEqual(receipt.Sequences, want.sequences) {
						t.Error("upgraded candidate sequence continuations differ")
					}
					if legacyProjection {
						var normalized bool
						if err := candidate.QueryRow(ctx, `SELECT (SELECT diagnostic #>> '{checks,0,reason}'='VERIFIED_READ' FROM `+
							tempTable("connection_config")+`) AND (SELECT bool_and(weekly_wallet @> '{"source_continuity":true}'::jsonb) FROM `+
							tempTable("pools")+`) AND ($1 OR EXISTS(SELECT FROM `+tempTable("usage_day_jobs")+`
							WHERE checkpoint @> '{"version":1,"verify_paging":true,"anchor":9007199254740993,"seen":7}'))`,
							format == lightScope).Scan(&normalized); err != nil || !normalized {
							t.Fatal("legacy archive lost its verified diagnostics, checkpoint or source continuity", err)
						}
					}
				})
			}
		})
	}
}

func TestMigrationReplayRejectsChangedAndNonPrefixEvidence(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	files := replayFiles(t)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	prefix := replayManifest(files[:42])
	if err = database.ReplayMigrations(ctx, tx, prefix); err == nil {
		t.Fatal("replay accepted the live search path")
	}
	if _, err = tx.Exec(ctx, `SET LOCAL search_path TO pg_temp`); err != nil {
		t.Fatal(err)
	}
	changed := maps.Clone(prefix)
	changed[files[0].name] = files[1].digest
	gap := maps.Clone(prefix)
	delete(gap, files[1].name)
	untrusted := maps.Clone(prefix)
	untrusted["migrations/999_untrusted.sql"] = files[0].digest
	for _, manifest := range []map[string]string{nil, changed, gap, untrusted} {
		if err = database.ReplayMigrations(ctx, tx, manifest); !errors.Is(err, database.ErrMigrationMismatch) {
			t.Fatal("untrusted migration evidence accepted", err)
		}
	}
	var clean bool
	if err = tx.QueryRow(ctx, `SELECT to_regclass('pg_temp.schema_migrations') IS NULL`).Scan(&clean); err != nil || !clean {
		t.Fatal("untrusted evidence created replay state", err)
	}
}

func TestRestoreV2ArchiveWithRetiredAuditFacts(t *testing.T) {
	f := setup(t)
	seedEveryBusinessTable(t, f)
	ctx := t.Context()
	targetBasis := basis(currentSnapshot(t, f))
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	source := historicalFixture(t, ctx, tx, 48)
	if _, err = tx.Exec(ctx, `INSERT INTO system_events(occurred_at,actor_id,revision,action)
		SELECT '2026-01-01T10:00:00Z',id,2,'settings.update' FROM auth_users WHERE role='admin';
		INSERT INTO usage_events(occurred_at,actor_id,capture_id,action)
		SELECT captured_at,actor_id,id,'usage.capture' FROM usage_captures WHERE id=9007199254740993;
		UPDATE pricing_changes SET revision=2;
		INSERT INTO pricing_events(change_id,occurred_at,snapshot)
		SELECT id,updated_at,jsonb_build_object('id',id::text,'actor_id',actor_id,'source_id',source_id,'group_id',group_id::text,
			'revision',revision::text,'state',state) FROM pricing_changes`); err != nil {
		t.Fatal(err)
	}
	raw := encodeHistoricalStream(t, ctx, tx, source, fullScope, archiveExclusions(source))
	if _, err = tx.Exec(ctx, `UPDATE pricing_events SET snapshot=jsonb_set(snapshot,'{group_id}','"99"')`); err != nil {
		t.Fatal(err)
	}
	bad := encodeHistoricalStream(t, ctx, tx, source, fullScope, archiveExclusions(source))
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.preflightFile(ctx, f.token, id(t), bytes.NewReader(bad)); !errors.Is(err, ErrInvalid) {
		t.Fatal("preflight accepted unverified archival evidence", err)
	}
	if basis(currentSnapshot(t, f)) != targetBasis {
		t.Fatal("failed archival replay changed live rows or sequence heads")
	}
	blocked, err := f.s.preflightFile(ctx, f.token, id(t), bytes.NewReader(raw))
	if err != nil || blocked.State != "blocked" || !slices.Contains(blocked.Blockers, "WEEKLY_WALLET_HISTORY_CHANGED") {
		t.Fatal("V2 restore would drop native allowances", blocked.Blockers, err)
	}
	exec(t, f.pool, `DELETE FROM wallet_corrections; DELETE FROM wallet_debts; DELETE FROM allowance_operations; DELETE FROM allowance_rounds`)
	plan := preflight(t, f, raw)
	if plan.Source.Format != streamV2Format || len(plan.Source.Tables) != len(historicalBusinessTables) {
		t.Fatal("restore lost source archive metadata", plan.Source.Format, len(plan.Source.Tables))
	}
	plan, err = f.s.Apply(ctx, f.token, ApplyInput{plan.ID, plan.TargetBasis, true})
	if err != nil || plan.State != "applied" {
		t.Fatal("previous archive did not restore", plan.State, err)
	}
	var preserved bool
	if err = f.pool.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE operation_id LIKE 'legacy:system:%' AND action='settings.update' AND actor_id=$1 AND target_revision=2)=1
		AND count(*) FILTER (WHERE action='usage.capture' AND target_id='9007199254740993' AND outcome='unknown' AND actor_id=$1)=1
		AND count(*) FILTER (WHERE action='pricing.reviewed' AND target_id='9007199254740993' AND target_revision=2 AND outcome='unknown'
			AND actor_id IS NULL AND task_id LIKE 'legacy:pricing:%')=1 FROM management_events`, f.admin.ID).Scan(&preserved); err != nil || !preserved {
		t.Fatal("restore lost historical audit facts", err)
	}
}

func TestMigrationReplayFailureLeavesCurrentSchemaAndSequencesIntact(t *testing.T) {
	f := setup(t)
	seedEveryBusinessTable(t, f)
	files := replayFiles(t)
	ctx := t.Context()
	original := basis(currentSnapshot(t, f))
	var namespace string
	err := f.s.runtime.Exclusive(ctx, func(conn *pgxpool.Conn) error {
		if release, entered := f.s.runtime.TryEnter(); entered {
			release()
			return errors.New("ordinary requests entered during exclusive migration replay")
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `SET LOCAL search_path TO pg_temp`); err != nil {
			return err
		}
		if err = database.ReplayMigrations(ctx, tx, replayManifest(files[:42])); err != nil {
			return err
		}
		if err = tx.QueryRow(ctx, `SELECT current_schema()`).Scan(&namespace); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE system_settings SET timezone='Asia/Taipei';
			ALTER SEQUENCE usage_captures_id_seq RESTART WITH 3;
			CREATE TABLE usage_fact_projections (id bigint PRIMARY KEY)`); err != nil {
			return err
		}
		return database.ReplayMigrations(ctx, tx, replayManifest(files))
	})
	var dbErr *pgconn.PgError
	if !errors.As(err, &dbErr) || dbErr.Code != "42P07" {
		t.Fatal("expected the 043 replay to fail on a duplicate temporary table", err)
	}
	if basis(currentSnapshot(t, f)) != original {
		t.Fatal("failed replay changed the live rows or sequence heads")
	}
	var removed bool
	if err = f.pool.QueryRow(ctx, `SELECT to_regclass($1) IS NULL`, ident(namespace, "schema_migrations")).Scan(&removed); err != nil || !removed {
		t.Fatal("rollback left a replay table behind", err)
	}
	release, available := f.s.runtime.TryEnter()
	if !available {
		t.Fatal("failed replay left the runtime gate closed")
	}
	release()
}
