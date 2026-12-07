package database

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"sub-pool/backend/internal/testdb"
)

const legacyCheckpointMigration = "050_migrate_legacy_diagnostics_and_checkpoints.sql"

func seedProjectionAccount(t *testing.T, pool *pgxpool.Pool, source, account string, upstreamID int) {
	t.Helper()
	testdb.Exec(t, pool, `INSERT INTO connection_sources(id,base_url,created_at)
		VALUES ($1,'http://127.0.0.1:1','2026-01-01Z') ON CONFLICT (id) DO NOTHING`, source)
	testdb.Exec(t, pool, `INSERT INTO managed_accounts(id,source_id,upstream_id,name,monitoring,source_mode,identity_state,
		snapshot,read_check,last_attempt_at,observed_at,observed_connection_revision,created_at,saved_at)
		VALUES ($1,$2,$3,'upgrade fixture',false,'passive','unverified','{}','{}',
		'2026-01-01Z','2026-01-01Z',1,'2026-01-01Z','2026-01-01Z')`, account, source, upstreamID)
}

func TestLegacyDiagnosticsAndUsageCheckpointsMigrateInPlace(t *testing.T) {
	ctx := t.Context()
	pool := testdb.Open(t)
	if err := apply(ctx, pool, migrationsBefore(t, legacyCheckpointMigration)); err != nil {
		t.Fatal(err)
	}
	source, account := testdb.FixtureID(1), testdb.FixtureID(2)
	seedProjectionAccount(t, pool, source, account, 1)
	const diagnostic = `{"version":"0.2.23","run_mode":null,"checked_at":"2026-01-01T10:00:00.123456789Z","usage_page_size":500,"checks":[
		{"id":"version.read","state":"available","reason":"VERSION_UNVERIFIED","http_status":200},
		{"id":"run_mode","state":"unverified","reason":"MODE_REQUIRES_JWT","latency_ms":null},
		{"id":"run_mode","state":"unverified","reason":"MODE_REQUIRES_JWT"},
		{"id":"quota.read","state":"unverified","reason":"MODE_REQUIRES_JWT"}]}`
	testdb.Exec(t, pool, `UPDATE connection_config SET diagnostic=$1`, diagnostic)
	const v0 = `{"anchored":true,"anchor":9007199254740993,"total":12,"seen":7,"last":6,"stored":4,"last_page":"proof",
		"pinned_at":"2026-01-01T10:00:00.123456789Z","scope":[{"start":"2026-01-01T00:00:00Z","end":"2026-01-02T00:00:00Z"}]}`
	checkpoints := []struct {
		raw      string
		migrated bool
	}{
		{v0, true},
		{`{"version":0,"anchored":false,"anchor":0,"total":0,"seen":0,"last":0,"stored":0,"last_page":""}`, true},
		{`{"version":2,"page_size":500,"anchored":true,"total":12}`, false},
		{`{}`, false},
		{`{"anchored":true,"anchor":1,"total":"12","seen":7,"last":6,"stored":4,"last_page":"proof"}`, false},
		{`{"anchored":true,"anchor":9223372036854775808,"total":12,"seen":7,"last":6,"stored":4,"last_page":"proof"}`, false},
	}
	for i, c := range checkpoints {
		testdb.Exec(t, pool, `INSERT INTO usage_day_jobs(source_id,account_id,day,connection_revision,fingerprint,scheduled,state,reason,checkpoint)
			VALUES ($1,$2,DATE '2026-01-01'+$3::integer,1,decode(repeat('ab',32),'hex'),true,'waiting','RATE_LIMITED',$4)`, source, account, i, c.raw)
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var unchanged bool
	if err := pool.QueryRow(ctx, `SELECT diagnostic = jsonb_set(jsonb_set($1::jsonb,
			'{checks,0,reason}','"VERIFIED_READ"'),'{checks,1,reason}','"MODE_PROBE_REQUIRED"') FROM connection_config`, diagnostic).Scan(&unchanged); err != nil || !unchanged {
		t.Fatal("legacy diagnostic lost evidence or its original mode boundary", err)
	}
	for i, c := range checkpoints {
		if err := pool.QueryRow(ctx, `SELECT checkpoint = CASE WHEN $3 THEN $2::jsonb || '{"version":1,"verify_paging":true}'::jsonb ELSE $2::jsonb END
			AND state='waiting' AND reason='RATE_LIMITED' AND revision=1 FROM usage_day_jobs WHERE day=DATE '2026-01-01'+$1::integer`,
			i, c.raw, c.migrated).Scan(&unchanged); err != nil || !unchanged {
			t.Fatalf("checkpoint %d changed beyond its verified paging shape: %v", i, err)
		}
	}
}

func TestWeeklyWalletContinuityMigrationUsesOnlyCurrentLegacyEvidence(t *testing.T) {
	ctx := t.Context()
	pool := testdb.Open(t)
	if err := apply(ctx, pool, migrationsBefore(t, "051_migrate_weekly_wallet_source_continuity.sql")); err != nil {
		t.Fatal(err)
	}
	source, previous, actor := testdb.FixtureID(1), testdb.FixtureID(2), testdb.FixtureID(3)
	testdb.Exec(t, pool, `INSERT INTO connection_sources(id,base_url,created_at) VALUES
		($1,'http://127.0.0.1:1','2026-01-01Z'),($2,'http://127.0.0.1:2','2026-01-01Z')`, source, previous)
	testdb.Exec(t, pool, `INSERT INTO auth_users(id,username,role,password_hash,created_at)
		VALUES ($1,'upgrade.owner','admin','fixture-hash','2026-01-01Z')`, actor)
	testdb.Exec(t, pool, `UPDATE connection_config SET source_id=$1,revision=7,credential_kind='api_key',secret=decode('ff','hex')`, source)
	tests := []struct {
		name, settingsPatch string
		contractRevision    int
		ready, want         bool
	}{
		{"eligible", `{}`, 7, true, true},
		{"balance calibration", `{"enabled":false,"calibrate_balance":true}`, 7, true, true},
		{"paused connection", `{"connection_revision":"6"}`, 7, true, false},
		{"paused contract", `{}`, 6, true, false},
		{"switched source", `{"source_id":"` + previous + `"}`, 7, true, false},
		{"conflicting account set", `{"account_id":"different-account"}`, 7, true, false},
		{"unverified fingerprint", `{}`, 7, false, false},
		{"disabled settings", `{"enabled":false}`, 7, true, false},
	}
	for i, tc := range tests {
		account, poolID := testdb.FixtureID(10+i), testdb.FixtureID(30+i)
		seedProjectionAccount(t, pool, source, account, i+1)
		testdb.Exec(t, pool, `UPDATE managed_accounts SET monitoring=true,identity_state='verified',
			snapshot='{"account":{"platform":"openai","type":"oauth"}}',
			resource_fingerprint=decode(lpad(to_hex(CASE WHEN $2 THEN $3::bigint ELSE $3::bigint+100 END),64,'0'),'hex')
			WHERE id=$1`, account, tc.ready, i+1)
		testdb.Exec(t, pool, `WITH created AS (
			INSERT INTO pools(id,name,enabled,created_at,saved_at,weekly_wallet)
			VALUES($1,$2,true,'2026-01-01Z','2026-01-01Z',jsonb_build_object('revision','2','enabled',true,'auto_allocate',false,
				'account_id',$3::text,'source_id',$4::text,'connection_revision','7','actor_id',$5::text,'actor_revision','1') || $6::jsonb)
			RETURNING id,name
		), contract AS (
			INSERT INTO pool_contracts(pool_id,revision,name,enabled,source_id,connection_revision,effective_at)
			SELECT id,1,name,true,$4,$7,'2026-01-01Z' FROM created RETURNING id
		) INSERT INTO pool_contract_accounts(contract_id,account_id,revision,name,source_id,upstream_id,resource_fingerprint,current)
		SELECT id,$3,1,'upgrade fixture',$4,$8,decode(lpad(to_hex($8::bigint),64,'0'),'hex'),true FROM contract`,
			poolID, tc.name, account, source, actor, tc.settingsPatch, tc.contractRevision, i+1)
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var correct bool
			if err := pool.QueryRow(ctx, `SELECT (weekly_wallet @> '{"source_continuity":true}')=$2
				AND weekly_wallet @> $3::jsonb AND weekly_wallet->>'revision'='2' FROM pools WHERE name=$1`,
				tc.name, tc.want, tc.settingsPatch).Scan(&correct); err != nil || !correct {
				t.Fatal("migration changed switches or continued unverified settings", err)
			}
		})
	}
}
