package database

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"sub-pool/backend/internal/testdb"
)

const retireAuditMigration = "049_retire_obsolete_audit_storage.sql"

func seedAuditRetirement(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	owner, source, account, share := testdb.FixtureID(1), testdb.FixtureID(2), testdb.FixtureID(3), testdb.FixtureID(4)
	testdb.Exec(t, pool, `INSERT INTO auth_users(id,username,role,password_hash,created_at)
		VALUES ($1,'audit.owner','admin','preserved-hash','2026-01-01Z')`, owner)
	testdb.Exec(t, pool, `INSERT INTO connection_sources(id,base_url,created_at) VALUES ($1,'http://127.0.0.1:1','2026-01-01Z')`, source)
	testdb.Exec(t, pool, `INSERT INTO managed_accounts(id,source_id,upstream_id,name,monitoring,source_mode,identity_state,
		snapshot,read_check,last_attempt_at,observed_at,observed_connection_revision,created_at,saved_at)
		VALUES ($1,$2,1,'audit account',false,'passive','unverified','{}','{}','2026-01-01Z','2026-01-01Z',1,'2026-01-01Z','2026-01-01Z')`, account, source)
	testdb.Exec(t, pool, `INSERT INTO pools(id,name,enabled,created_at,saved_at)
		VALUES ($1,'audit pool',true,'2026-01-01Z','2026-01-01Z')`, share)
	testdb.Exec(t, pool, `INSERT INTO maintenance_plans(account_id,actor_id,created_at,expires_at,snapshot,state,reason,
		queued_actor_id,queued_actor_revision,queued_digest,queued_at)
		VALUES ($1,$2,'2026-01-01Z','2026-01-02Z','{"legacy":true}','queued','QUEUED',
		$2,3,decode(repeat('ab',32),'hex'),'2026-01-01T10:00:00Z')`, account, owner)

	testdb.Exec(t, pool, `INSERT INTO system_events(occurred_at,actor_id,source_id,revision,action)
		VALUES ('2026-01-01T10:00:00Z',$1,$2,2,'connection.test'),
		       ('2026-01-01T11:00:00Z',$1,$2,2,'connection.test'),
		       ('2026-01-01T12:00:00Z',$1,$2,2,'connection.test')`, owner, source)
	testdb.Exec(t, pool, `INSERT INTO management_events(operation_id,occurred_at,actor_id,action,outcome,target_type,target_id,target_revision,source_id)
		SELECT 'legacy:system:'||id,occurred_at,actor_id,action,'succeeded','connection',source_id,revision,source_id
		FROM system_events WHERE occurred_at='2026-01-01T10:00:00Z'`)
	testdb.Exec(t, pool, `INSERT INTO management_events(operation_id,occurred_at,actor_id,action,outcome,target_type,target_id,target_revision,source_id)
		VALUES ('dual-system','2026-01-01T12:00:00.001Z',$1,'connection.test','succeeded','connection',$2,2,$2)`, owner, source)
	testdb.Exec(t, pool, `INSERT INTO account_events(occurred_at,actor_id,account_id,revision,action)
		VALUES ('2026-01-01T10:00:00Z',$1,$2,5,'account.models.read'),
		       ('2026-01-01T12:00:00Z',$1,$2,5,'account.models.read')`, owner, account)
	testdb.Exec(t, pool, `INSERT INTO management_events(operation_id,occurred_at,actor_id,action,outcome,target_type,target_id,target_revision)
		VALUES ('dual-account','2026-01-01T10:00:00.001Z',$1,'account.models.read','succeeded','account',$2,5)`, owner, account)
	testdb.Exec(t, pool, `WITH contract AS (
		INSERT INTO pool_contracts(pool_id,revision,name,enabled,source_id,connection_revision,effective_at)
		VALUES ($1,2,'audit pool',true,$2,2,'2026-01-01T10:00:00Z') RETURNING id,pool_id,effective_at
	)
	INSERT INTO pool_events(occurred_at,actor_id,pool_id,contract_id,action)
	SELECT effective_at,$3,pool_id,id,'pool.participant.exit' FROM contract`, share, source, owner)
	testdb.Exec(t, pool, `WITH capture AS (
		INSERT INTO usage_captures(account_id,actor_id,captured_at,snapshot)
		VALUES ($1,$2,'2026-01-01T10:00:00Z',jsonb_build_object('state','partial','account_revision','5','source_id',$3::text))
		RETURNING id,actor_id,captured_at
	)
	INSERT INTO usage_events(occurred_at,actor_id,capture_id,action)
	SELECT captured_at,actor_id,id,'usage.capture' FROM capture`, account, owner, source)
	testdb.Exec(t, pool, `WITH change AS (
		INSERT INTO pricing_changes(revision,actor_id,request_id,request_digest,source_id,connection_revision,group_id,group_name,
			changes,native_before,native_target,state,reason,created_at,updated_at)
		VALUES (2,$1,'audit-request','digest',$2,2,7,'audit group','[]','{}','{}','applied','APPLIED','2026-01-01T10:00:00Z','2026-01-01T11:00:00Z')
		RETURNING id,actor_id,source_id,group_id
	)
	INSERT INTO pricing_events(change_id,occurred_at,snapshot)
	SELECT c.id,e.occurred_at,jsonb_build_object('id',c.id::text,'revision',e.revision,'actor_id',c.actor_id,
		'source_id',c.source_id,'group_id',c.group_id::text,'state',e.state)
	FROM change c CROSS JOIN (VALUES ('1','applying','2026-01-01T10:00:00Z'::timestamptz),('2','applied','2026-01-01T11:00:00Z'::timestamptz)) e(revision,state,occurred_at)`, owner, source)
	testdb.Exec(t, pool, `INSERT INTO management_events(operation_id,occurred_at,actor_id,action,outcome,target_type,target_id,target_revision,source_id)
		SELECT 'pricing:change:'||id,'2026-01-01T10:00:00.001Z',actor_id,'pricing.applying','pending','pricing_group',group_id::text,1,source_id
		FROM pricing_changes`)
}

func TestAuditRetirementReconcilesVerifiedOccurrences(t *testing.T) {
	ctx := t.Context()
	pool := testdb.Open(t)
	if err := apply(ctx, pool, migrationsBefore(t, retireAuditMigration)); err != nil {
		t.Fatal(err)
	}
	seedAuditRetirement(t, pool)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var correct bool
	err := pool.QueryRow(ctx, `SELECT count(*)=9
		AND count(*) FILTER (WHERE action='connection.test')=3
		AND count(*) FILTER (WHERE action='connection.test' AND operation_id LIKE 'legacy:system:%' AND occurred_at='2026-01-01T11:00:00Z')=1
		AND count(*) FILTER (WHERE action='account.models.read')=2
		AND count(*) FILTER (WHERE action='account.models.read' AND operation_id LIKE 'legacy:account:%' AND occurred_at='2026-01-01T12:00:00Z')=1
		AND count(*) FILTER (WHERE action='pool.participant.exit' AND target_type='pool' AND target_revision=2)=1
		AND count(*) FILTER (WHERE action='usage.capture' AND outcome='unknown' AND operation_id='usage:capture:'||target_id AND target_revision=5)=1
		AND count(*) FILTER (WHERE action='pricing.applying' AND outcome='pending' AND actor_id IS NOT NULL)=1
		AND count(*) FILTER (WHERE action='pricing.applied' AND outcome='succeeded' AND target_revision=2 AND actor_id IS NULL AND task_id LIKE 'legacy:pricing:%')=1
		FROM management_events`).Scan(&correct)
	if err != nil || !correct {
		t.Fatal("retirement lost or duplicated audit facts", err)
	}
	err = pool.QueryRow(ctx, `SELECT state='queued' AND reason='QUEUED' AND queued_actor_id=actor_id
		AND queued_actor_revision=3 AND queued_at='2026-01-01T10:00:00Z' AND snapshot='{"legacy":true}'
		AND NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='maintenance_plans'::regclass AND attname='queued_digest' AND NOT attisdropped)
		AND NOT EXISTS (SELECT FROM unnest(ARRAY['system_events','account_events','usage_events','pool_events',
			'pricing_events','wallet_automation','wallet_automatic_recommendation_once']) retired(name) WHERE to_regclass(retired.name) IS NOT NULL)
		FROM maintenance_plans`).Scan(&correct)
	if err != nil || !correct {
		t.Fatal("retirement changed queued work or kept obsolete storage", err)
	}
	if err = Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var total int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM management_events`).Scan(&total); err != nil || total != 9 {
		t.Fatal("repeated migration changed audit cardinality", total, err)
	}
}

func TestAuditRetirementRejectsUnverifiedPricingEvidence(t *testing.T) {
	ctx := t.Context()
	pool := testdb.Open(t)
	before := migrationsBefore(t, retireAuditMigration)
	if err := apply(ctx, pool, before); err != nil {
		t.Fatal(err)
	}
	seedAuditRetirement(t, pool)
	testdb.Exec(t, pool, `UPDATE pricing_events SET snapshot=jsonb_set(snapshot,'{group_id}','"99"') WHERE snapshot->>'revision'='2'`)
	var dbErr *pgconn.PgError
	if err := Migrate(ctx, pool); !errors.As(err, &dbErr) || dbErr.Code != "23514" {
		t.Fatal("unverified pricing scope migrated", err)
	}
	_, manifest, err := readMigrations(before)
	if err != nil {
		t.Fatal(err)
	}
	if err = CheckMigrations(ctx, pool, manifest); err != nil {
		t.Fatal("failed migration advanced the schema ledger", err)
	}
	var correct bool
	if err = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM pricing_events)=2 AND (SELECT count(*) FROM management_events)=4`).Scan(&correct); err != nil || !correct {
		t.Fatal("failed migration changed the historical evidence", err)
	}
}
