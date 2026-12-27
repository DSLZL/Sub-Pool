package database

import (
	"context"
	"sync"
	"testing"
	"testing/fstest"

	"sub-pool/backend/internal/testdb"
)

func TestMigrationsConcurrentRepeatAndDrift(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Go(func() { errs <- Migrate(ctx, pool) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE schema_migrations SET digest='changed'`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, pool); err == nil {
		t.Fatal("accepted changed applied migration")
	}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('auth_users') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		t.Fatal("drift check damaged existing tables")
	}
}

func TestMigrationFailureRollsBack(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	source := fstest.MapFS{
		"migrations/001.sql": {Data: []byte(`CREATE TABLE rollback_probe(id integer)`)},
		"migrations/002.sql": {Data: []byte(`THIS IS INVALID SQL`)},
	}
	if err := apply(ctx, pool, source); err == nil {
		t.Fatal("invalid migration succeeded")
	}
	var clean bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('rollback_probe') IS NULL AND to_regclass('schema_migrations') IS NULL`).Scan(&clean); err != nil || !clean {
		t.Fatal("migration failure was not atomic")
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO schema_migrations VALUES ('migrations/future.sql','future')`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, pool); err == nil {
		t.Fatal("accepted unknown newer database version")
	}
}

func TestUsageDaysUpgradePreservesSettingsAndStartsDisabled(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	err := apply(ctx, pool, migrationsBefore(t, "033_usage_days.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE monitoring_config SET enabled=true,interval_seconds=420 WHERE singleton`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = Migrate(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	var safe bool
	err = pool.QueryRow(ctx, `SELECT enabled AND NOT usage_enabled AND interval_seconds=420
		AND usage_interval_seconds=420 AND usage_enabled_at IS NULL AND NOT EXISTS(SELECT 1 FROM usage_day_jobs)
		FROM monitoring_config WHERE singleton`).Scan(&safe)
	if err != nil || !safe {
		t.Fatalf("upgrade enabled usage or changed previously saved monitoring: %v", err)
	}
}

func TestBackgroundMonitoringMigrationKeepsExistingSettings(t *testing.T) {
	before := migrationsBefore(t, "041_background_monitoring.sql")
	for _, test := range []struct {
		name     string
		existing bool
		managed  bool
		state    string
	}{
		{"fresh", false, false, "pending"},
		{"existing without accounts", true, false, "complete"},
		{"existing with disabled collection", true, true, "review_settings"},
	} {
		t.Run(test.name, func(t *testing.T) {
			pool := testdb.Open(t)
			ctx := context.Background()
			if err := apply(ctx, pool, before); err != nil {
				t.Fatal(err)
			}
			if test.existing {
				if _, err := pool.Exec(ctx, `INSERT INTO auth_users(id,username,role,password_hash,created_at)
					VALUES ('AAAAAAAAAAAAAAAAAAAAAA','admin','admin','fixture',now())`); err != nil {
					t.Fatal(err)
				}
			}
			if test.managed {
				if _, err := pool.Exec(ctx, `INSERT INTO connection_sources VALUES ('AAAAAAAAAAAAAAAAAAAAAA','https://example.invalid',now());
					INSERT INTO managed_accounts(id,source_id,upstream_id,name,monitoring,source_mode,identity_state,snapshot,read_check,last_attempt_at,observed_at,observed_connection_revision,created_at,saved_at)
					VALUES ('AAAAAAAAAAAAAAAAAAAAAA','AAAAAAAAAAAAAAAAAAAAAA',1,'Preserved',false,'passive','unverified','{}','{}',now(),now(),1,now(),now());
					UPDATE monitoring_config SET usage_enabled=true,interval_seconds=720,usage_interval_seconds=960,revision=2,saved_at=now()`); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := Migrate(ctx, pool); err != nil {
					t.Fatal(err)
				}
			}
			var state string
			var enabled, usage bool
			var interval, usageInterval int
			err := pool.QueryRow(ctx, `SELECT w.setup_state,c.enabled,c.usage_enabled,c.interval_seconds,c.usage_interval_seconds
				FROM monitoring_worker w CROSS JOIN monitoring_config c`).Scan(&state, &enabled, &usage, &interval, &usageInterval)
			if err != nil || state != test.state || enabled || usage != test.managed ||
				test.managed && (interval != 720 || usageInterval != 960) ||
				test.existing && !test.managed && (interval != 300 || usageInterval != 300) {
				t.Fatalf("upgrade changed collection policy or setup state: %s %v %v %d %d %v", state, enabled, usage, interval, usageInterval, err)
			}
		})
	}
}

func TestSecurityUpgradePreservesExistingHistoryAndBackfillsOnce(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	if err := apply(ctx, pool, migrationsBefore(t, "006_security.sql")); err != nil {
		t.Fatal(err)
	}
	const actor = "AAAAAAAAAAAAAAAAAAAAAA"
	if _, err := pool.Exec(ctx, `
		INSERT INTO auth_users(id,username,role,password_hash,created_at,read_features) VALUES ($1,'legacy.admin','admin','preserved-hash',now(),ARRAY['overview']);
	`, actor); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO auth_events(occurred_at,action,outcome,user_id,target_user_id,source_ip) VALUES (now(),'bootstrap','success',$1,NULL,'local'),(now(),'user.update','success',$1,$1,'127.0.0.1')`, actor); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO connection_sources VALUES ($1,'https://example.invalid',now())`, actor); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO system_events(occurred_at,actor_id,source_id,revision,action) VALUES (now(),$1,$1,2,'connection.save')`, actor); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO managed_accounts(id,source_id,upstream_id,name,monitoring,source_mode,identity_state,snapshot,read_check,last_attempt_at,observed_at,observed_connection_revision,created_at,saved_at) VALUES ($1,$1,1,'Preserved',false,'active','unverified','{}','{}',now(),now(),1,now(),now())`, actor); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO account_events(occurred_at,actor_id,account_id,revision,action) VALUES (now(),$1,$1,2,'account.update')`, actor); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := Migrate(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	var preserved bool
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM management_events)=4 AND (SELECT count(*) FROM auth_events)=2 AND (SELECT count(*) FROM managed_accounts)=1 AND (SELECT password_hash='preserved-hash' AND read_features=ARRAY['overview'] FROM auth_users WHERE id=$1) AND NOT (SELECT network_diagnostics_enabled FROM security_config) AND (SELECT count(*) FROM source_blocks)=0 AND NOT EXISTS(SELECT 1 FROM auth_events WHERE source_kind<>'legacy')`, actor).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("upgrade changed history, inferred source trust or duplicated backfill: %v", err)
	}
}

func TestParticipantUpgradePreservesFactsWithoutInventingHistoricalAttribution(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	if err := apply(ctx, pool, migrationsBefore(t, "009_participants.sql")); err != nil {
		t.Fatal(err)
	}
	const actor = "AAAAAAAAAAAAAAAAAAAAAA"
	if _, err := pool.Exec(ctx, `INSERT INTO auth_users(id,username,role,password_hash,created_at) VALUES ($1,'legacy.admin','admin','preserved-hash',now())`, actor); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO connection_sources VALUES ($1,'https://example.invalid',now())`, actor); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO managed_accounts(id,source_id,upstream_id,name,monitoring,source_mode,identity_state,snapshot,read_check,last_attempt_at,observed_at,observed_connection_revision,created_at,saved_at) VALUES ($1,$1,1,'Preserved',false,'passive','unverified','{}','{}',now(),now(),1,now(),now())`, actor); err != nil {
		t.Fatal(err)
	}
	var capture int64
	if err := pool.QueryRow(ctx, `INSERT INTO usage_captures(account_id,actor_id,captured_at,snapshot) VALUES ($1,$1,now(),'{"state":"exhausted","observed_count":"1"}') RETURNING id`, actor).Scan(&capture); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO usage_capture_facts(capture_id,upstream_id,fact) VALUES ($1,7,'{"id":"7","user_id":"21","created_at":"2020-01-01T00:00:00Z","metrics":{"total_cost":"0.1","actual_cost":"0.2"}}')`, capture); err != nil {
		t.Fatal(err)
	}
	var original string
	if err := pool.QueryRow(ctx, `SELECT fact::text FROM usage_capture_facts`).Scan(&original); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO participants(id,name,contact,notes,enabled,created_at,saved_at) VALUES ($1,'New binding','','',true,now(),now())`, actor); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO participant_bindings(participant_id,source_id,upstream_user_id,snapshot,started_at) VALUES ($1,$1,21,'{"upstream_id":"21"}',now())`, actor); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var retained bool
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM usage_attributions)=1 AND (SELECT basis='mapping_not_recorded' AND participant_id IS NULL AND binding_id IS NULL AND participant_name IS NULL FROM usage_attributions) AND (SELECT fact::text=$1 FROM usage_capture_facts) AND (SELECT snapshot->>'observed_count'='1' FROM usage_captures) AND (SELECT password_hash='preserved-hash' FROM auth_users)`, original).Scan(&retained); err != nil || !retained {
		t.Fatal("upgrade/repeat/current binding rewrote earlier facts or invented ownership", err)
	}
}

func TestPoolUpgradePreservesAssignedFactsWithoutInventingContracts(t *testing.T) {
	pool := testdb.Open(t)
	ctx := context.Background()
	err := apply(ctx, pool, migrationsBefore(t, "010_pool_contracts.sql"))
	if err != nil {
		t.Fatal(err)
	}
	const actor = "AAAAAAAAAAAAAAAAAAAAAA"
	for _, statement := range []string{
		`INSERT INTO auth_users(id,username,role,password_hash,created_at) VALUES ($1,'legacy.pool.admin','admin','preserved-hash',now())`,
		`INSERT INTO connection_sources VALUES ($1,'https://example.invalid',now())`,
		`INSERT INTO managed_accounts(id,source_id,upstream_id,name,monitoring,source_mode,identity_state,snapshot,read_check,last_attempt_at,observed_at,observed_connection_revision,created_at,saved_at) VALUES($1,$1,1,'Legacy root',false,'passive','unverified','{}','{}',now(),now(),1,now(),now())`,
		`INSERT INTO participants(id,name,contact,notes,enabled,created_at,saved_at) VALUES($1,'Recorded member','preserved-contact','preserved-note',true,now(),now())`,
		`INSERT INTO participant_bindings(participant_id,source_id,upstream_user_id,snapshot,started_at) VALUES($1,$1,21,'{"upstream_id":"21"}',now())`,
	} {
		if _, err = pool.Exec(ctx, statement, actor); err != nil {
			t.Fatal(err)
		}
	}
	var capture int64
	if err = pool.QueryRow(ctx, `INSERT INTO usage_captures(account_id,actor_id,captured_at,snapshot) VALUES($1,$1,now(),'{"state":"exhausted","observed_count":"1"}') RETURNING id`, actor).Scan(&capture); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO usage_capture_facts(capture_id,upstream_id,fact) VALUES($1,7,'{"id":"7","metrics":{"total_cost":"0.1","actual_cost":"0.2"}}')`, capture); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO usage_attributions(capture_id,upstream_id,participant_id,binding_id,participant_name,basis) VALUES($1,7,$2,1,'Recorded member','local_binding_at_log_time')`, capture, actor); err != nil {
		t.Fatal(err)
	}
	var original string
	if err = pool.QueryRow(ctx, `SELECT fact::text FROM usage_capture_facts`).Scan(&original); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = Migrate(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	var intact bool
	if err = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM pools)=0 AND (SELECT count(*) FROM pool_contracts)=0 AND (SELECT pool_contract_id IS NULL AND pool_basis='mapping_not_recorded' AND participant_id=$1 AND binding_id=1 AND participant_name='Recorded member' AND basis='local_binding_at_log_time' FROM usage_attributions) AND (SELECT fact::text=$2 FROM usage_capture_facts) AND (SELECT password_hash='preserved-hash' FROM auth_users) AND (SELECT contact='preserved-contact' FROM participants)`, actor, original).Scan(&intact); err != nil || !intact {
		t.Fatal("upgrade/repeat rewrote identity, fees or invented historical pool membership", err)
	}
}
