package database

import (
	"errors"
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"sub-pool/backend/internal/testdb"
)

func migrationsBefore(t *testing.T, next string) fstest.MapFS {
	t.Helper()
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	before := fstest.MapFS{}
	for _, name := range names {
		if name >= "migrations/"+next {
			continue
		}
		body, err := migrations.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		before[name] = &fstest.MapFile{Data: body}
	}
	return before
}

func TestBackgroundAuthorityMigrationCopiesCurrentRevision(t *testing.T) {
	pool := testdb.Open(t)
	ctx := t.Context()
	if err := apply(ctx, pool, migrationsBefore(t, "040_background_authority.sql")); err != nil {
		t.Fatal(err)
	}
	admin, reader := testdb.FixtureID(1), testdb.FixtureID(2)
	testdb.Exec(t, pool, `INSERT INTO auth_users(id,username,role,password_hash,created_at,revision)
		VALUES ($1,'legacy.owner','admin','preserved-hash',now(),7),
		       ($2,'legacy.reader','user','preserved-hash',now(),3)`, admin, reader)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var copied bool
	if err := pool.QueryRow(ctx, `SELECT count(*)=2 AND bool_and(background_min_revision=revision)
		FROM auth_users`).Scan(&copied); err != nil || !copied {
		t.Fatal("legacy background authority did not start at the saved revision", err)
	}
	testdb.Exec(t, pool, `UPDATE auth_users SET revision=revision+1 WHERE id=$1`, admin)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var revision, minimum int
	if err := pool.QueryRow(ctx, `SELECT revision,background_min_revision FROM auth_users WHERE id=$1`, admin).
		Scan(&revision, &minimum); err != nil || revision != 8 || minimum != 7 {
		t.Fatal("migration repeat changed the existing authority boundary", revision, minimum, err)
	}
}

func TestProjectionUpgradeKeepsItsLiveRuntimeGuard(t *testing.T) {
	for _, next := range []string{"043_usage_fact_projection.sql", "044_weekly_observation_projection.sql"} {
		t.Run(next, func(t *testing.T) {
			ctx := t.Context()
			pool := testdb.Open(t)
			prefix := migrationsBefore(t, next)
			if err := apply(ctx, pool, prefix); err != nil {
				t.Fatal(err)
			}
			otherConfig := pool.Config()
			otherConfig.ConnConfig.RuntimeParams["application_name"] = "sub-pool-projection-guard-fixture"
			other, err := pgxpool.NewWithConfig(ctx, otherConfig)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			runtime, err := NewRuntime(ctx, other)
			if err != nil {
				t.Fatal(err)
			}
			defer runtime.Close()
			if err = Migrate(ctx, pool); !errors.Is(err, ErrRuntimeBusy) {
				t.Fatal("projection upgrade proceeded with another runtime present", err)
			}
			_, known, err := readMigrations(prefix)
			if err != nil {
				t.Fatal(err)
			}
			if err = CheckMigrations(ctx, pool, known); err != nil {
				t.Fatal("denied upgrade changed the live ledger", err)
			}
			runtime.Close()
			if err = Migrate(ctx, pool); err != nil {
				t.Fatal("projection upgrade was blocked after the runtime closed", err)
			}
		})
	}
}

func TestSchemaRejectsInvalidRows(t *testing.T) {
	pool := testdb.Open(t)
	ctx := t.Context()
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	actor, other := testdb.FixtureID(1), testdb.FixtureID(2)
	for _, seed := range []string{
		`INSERT INTO auth_users(id,username,role,password_hash,created_at) VALUES($1,'constraint.owner','admin','fixture-hash',now())`,
		`INSERT INTO connection_sources VALUES($1,'https://example.invalid',now())`,
		`INSERT INTO collection_runs(reason,selected,created_at) SELECT 'scheduled',false,now() FROM auth_users WHERE id=$1`,
		`INSERT INTO participants(id,name,contact,notes,enabled,created_at,saved_at) VALUES($1,'Fixture member','','',true,now(),now())`,
		`INSERT INTO participant_bindings(participant_id,source_id,upstream_user_id,snapshot,started_at) VALUES($1,$1,21,'{}',now())`,
		`INSERT INTO wallet_application_requests(actor_id,request_id,request_digest,participant_id,binding_id,attempted_at,snapshot)
			SELECT $1,$1,repeat('a',64),$1,id,now(),'{"state":"rejected","dispatch_state":"not_dispatched","target":null,"unit":"native_wallet"}'
			FROM participant_bindings WHERE participant_id=$1`,
	} {
		testdb.Exec(t, pool, seed, actor)
	}
	for i, account := range []string{actor, other} {
		testdb.Exec(t, pool, `INSERT INTO managed_accounts(id,source_id,upstream_id,name,monitoring,source_mode,
			identity_state,snapshot,read_check,last_attempt_at,observed_at,observed_connection_revision,created_at,saved_at)
			VALUES($1,$2,$3,'Fixture account',false,'passive','unverified','{}','{}',now(),now(),1,now(),now())`,
			account, actor, i+1)
	}
	testdb.Exec(t, pool, `INSERT INTO collection_jobs(run_id,account_id,source_id,connection_revision,account_revision,
		policy_revision,source_mode,state,reason,queued_at)
		SELECT id,$1,$1,1,1,1,'passive','succeeded','FIXTURE',now() FROM collection_runs`, actor)
	testdb.Exec(t, pool, `INSERT INTO quota_observations(job_id,account_id,received_at,snapshot)
		SELECT id,$1,now(),'{}'::jsonb FROM collection_jobs`, actor)
	testdb.Exec(t, pool, `INSERT INTO observation_management(account_id) VALUES($1)`, other)

	const resultInsert = `INSERT INTO wallet_application_results(application_id,recorded_at,resolved,snapshot)
		SELECT id,now(),true,$1 FROM wallet_application_requests`
	for _, test := range []struct {
		name, sql, code string
		args            []any
	}{
		{"cross-account observation", `INSERT INTO observation_changes(account_id,revision,action,observation_id,reason,actor_id,occurred_at)
			SELECT $2,2,'exclude',id,'Outside the account',$1,now() FROM quota_observations`, "23503", []any{actor, other}},
		{"applied maintenance without execution", `INSERT INTO maintenance_plans(account_id,actor_id,created_at,expires_at,snapshot,state,reason)
			VALUES($1,$1,now(),now()+interval '10 minutes','{}','applied','APPLIED')`, "23514", []any{actor}},
		{"partial estimate configuration", `INSERT INTO estimate_config(account_id,configuration) VALUES($1,'{}')`, "23514", []any{actor}},
		{"missing wallet resolution", resultInsert, "23514", []any{`{}`}},
		{"native wallet resolution", resultInsert, "23514", []any{`{"unit":"native_wallet","state":"applied","dispatch_state":"confirmed","simulation":{"environment":"simulated"}}`}},
		{"unconfirmed applied wallet resolution", resultInsert, "23514", []any{`{"unit":"simulated_wallet_usd","state":"applied","dispatch_state":"unknown","simulation":{"environment":"simulated"}}`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := pool.Exec(ctx, test.sql, test.args...)
			if failure, ok := errors.AsType[*pgconn.PgError](err); !ok || failure.Code != test.code {
				t.Fatalf("expected SQLSTATE %s, got %v", test.code, err)
			}
		})
	}
}
