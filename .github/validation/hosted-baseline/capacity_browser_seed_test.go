package connection

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"sub-pool/backend/internal/auth"
)

func TestSeedBrowserRecordedUsage(t *testing.T) {
	dsn := os.Getenv("SUB_POOL_E2E_SEED_DATABASE")
	if dsn == "" {
		t.Skip("requires an isolated Playwright database")
	}
	dbConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil || dbConfig.ConnConfig.Host != "127.0.0.1" ||
		!strings.HasPrefix(dbConfig.ConnConfig.Database, "subpool_test_browser_") {
		t.Fatal("seed requires a loopback subpool_test_browser_ database")
	}
	day, err := time.Parse(weeklyDate, os.Getenv("SUB_POOL_E2E_SEED_DAY"))
	if err != nil || !day.Add(24*time.Hour).Before(time.Now()) {
		t.Fatal("seed requires a closed UTC day")
	}
	key, err := base64.StdEncoding.DecodeString(os.Getenv("SUB_POOL_E2E_SEED_KEY"))
	if err != nil || len(key) != 32 {
		t.Fatal("seed requires the isolated Go server's key")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	db, err := pgxpool.NewWithConfig(ctx, dbConfig)
	if err != nil {
		t.Fatal("open isolated Playwright database")
	}
	defer db.Close()
	s, err := New(db, auth.New(db), key, true)
	if err != nil {
		t.Fatal(err)
	}
	token := os.Getenv("SUB_POOL_E2E_SEED_SESSION")
	config, err := s.Get(ctx, token)
	if err != nil || config.SourceID != nil {
		t.Fatal("seed requires the administrator of a fresh Playwright installation")
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/admin/accounts/"):
			id, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/api/v1/admin/accounts/"))
			respond(w, fullManagedAccount(id, fmt.Sprintf("browser-load-%d", id)))
		case strings.HasPrefix(r.URL.Path, "/api/v1/admin/users/"):
			id, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/api/v1/admin/users/"))
			respond(w, nativeUserRow(id))
		default:
			validUpstream(w, r)
		}
	}))
	defer upstream.Close()
	config = save(t, s, token, upstream.URL)
	exec(t, db, `UPDATE monitoring_worker SET setup_state='complete';
		UPDATE monitoring_config SET enabled=false,usage_enabled=false`)
	policy, err := s.GetMonitoringConfig(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 50; i++ {
		createParticipant(t, s, token, config, 100+i, fmt.Sprintf("Load member %d", i))
	}
	exec(t, db, "UPDATE participant_bindings SET started_at=$1", day.AddDate(0, 0, -6))
	metrics := make(map[string]*string, len(usageMeasures))
	for _, measure := range usageMeasures {
		metrics[measure] = nil
	}
	for measure, value := range map[string]string{"input_tokens": "23", "output_tokens": "31", "total_cost": "0.01234567890123456789", "actual_cost": "0.0075"} {
		metrics[measure] = &value
	}
	billingType := int8(0)
	template, err := json.Marshal(UsageFact{Model: "fixture-model", BillingType: &billingType, BillingCandidate: "wallet", DeductionState: "unknown", Metrics: metrics})
	if err != nil {
		t.Fatal(err)
	}
	exec(t, db, `ALTER TABLE usage_attributions SET UNLOGGED;
		ALTER TABLE usage_fact_projections SET UNLOGGED;
		ALTER TABLE usage_capture_facts SET UNLOGGED;
		ALTER TABLE usage_attributions DISABLE TRIGGER ALL;
		ALTER TABLE usage_fact_projections DISABLE TRIGGER ALL;
		ALTER TABLE usage_capture_facts DISABLE TRIGGER ALL`)

	rowsPerDay, observations := 50000, 10000
	if os.Getenv("PERF_BASELINE_SMOKE") == "1" {
		rowsPerDay, observations = 40, 100
	}
	now := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < 20; i++ {
		adoption, err := s.Adopt(ctx, token, AdoptInput{
			SourceID: *config.SourceID, ConnectionRevision: config.Revision, UpstreamID: strconv.Itoa(i + 1),
			Name: fmt.Sprintf("Load account %d", i+1), Monitoring: true, SourceMode: "passive",
		})
		if err != nil || adoption.Account == nil {
			t.Fatalf("adopt capacity fixture account: %v", err)
		}
		account := *adoption.Account
		upstreamAccount := fullManagedAccount(i+1, fmt.Sprintf("browser-load-%d", i+1))
		upstreamAccount["extra"] = map[string]any{
			"codex_usage_updated_at": now, "codex_7d_window_minutes": 10080,
			"codex_7d_used_percent": 20, "codex_7d_reset_at": now.Add(5 * 24 * time.Hour),
		}
		accountPayload, err := json.Marshal(upstreamAccount)
		if err != nil {
			t.Fatal(err)
		}
		snapshot, valid := passiveQuota(accountPayload)
		if !valid || len(snapshot.Windows) != 1 || snapshot.Windows[0].Kind != "seven_day" {
			t.Fatal("invalid browser quota fixture")
		}
		snapshot.SourceID, snapshot.ConnectionRevision, snapshot.AccountRevision = account.SourceID, config.Revision, account.Revision
		snapshot.ReceivedAt = now
		exec(t, db, `WITH runs AS (
			INSERT INTO collection_runs(reason,selected,created_at)
			SELECT 'scheduled',false,$5::timestamptz FROM generate_series(1,$6::int) RETURNING id
		), jobs AS (
			INSERT INTO collection_jobs(run_id,account_id,source_id,connection_revision,account_revision,policy_revision,
				source_mode,state,reason,read_check,queued_at,started_at,finished_at)
			SELECT id,$1,$2,$3,$4,$8::text::bigint,'passive','succeeded','VERIFIED_PASSIVE_SNAPSHOT','{}',$5,$5,$5 FROM runs RETURNING id
		), moments AS (
			SELECT id,row_number() OVER (ORDER BY id) AS n FROM jobs
		), points AS (
			SELECT id,n,$5::timestamptz-(($6::int-n)*0.1+5)*interval '1 second' AS observed_at FROM moments
		) INSERT INTO quota_observations(job_id,account_id,received_at,snapshot)
		SELECT id,$1,observed_at,jsonb_set($7::jsonb||jsonb_build_object('received_at',observed_at,'source_at',observed_at),
			'{windows,0,used_percent}',to_jsonb((n::numeric*20/$6::int)::text)) FROM points ORDER BY id`,
			account.ID, *config.SourceID, config.Revision, account.Revision, now, observations, snapshot, policy.Revision)
		for d := 0; d < 7; d++ {
			start := day.AddDate(0, 0, d-6)
			end := start.Add(24 * time.Hour)
			snapshot := UsageCapture{AccountID: account.ID, StartAt: start, EndAt: end, CapturedAt: end, State: "exhausted"}
			var capture int64
			err := db.QueryRow(ctx, `WITH capture AS (
				INSERT INTO usage_captures(account_id,captured_at,snapshot,collection_day,staging)
				VALUES($1,$2,$3::jsonb,$4::date,true) RETURNING id
				) INSERT INTO usage_projection_progress(capture_id,complete) SELECT id,true FROM capture RETURNING capture_id`,
				account.ID, end, snapshot, start.Format(weeklyDate)).Scan(&capture)
			if err != nil {
				t.Fatal(err)
			}
			base := int64((i*7 + d) * rowsPerDay)
			exec(t, db, `INSERT INTO usage_capture_facts(capture_id,upstream_id,fact)
				SELECT $1,n+$2::bigint,jsonb_strip_nulls($3::jsonb)||jsonb_build_object('metrics',$3::jsonb->'metrics',
					'id',(n+$2::bigint)::text,'user_id',(101+n%50)::text,
					'api_key_id',(1+n%5)::text,'created_at',to_char(($4::timestamptz+(n/50)*interval '1 second')
					AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS"Z"'))
				FROM generate_series(1,$5::int) n`, capture, base, template, start, rowsPerDay)
			exec(t, db, `INSERT INTO usage_attributions(capture_id,upstream_id,participant_id,binding_id,participant_name,basis)
				SELECT $1,n+$2::bigint,p.id,b.id,p.name,'local_binding_at_log_time' FROM generate_series(1,$3::int) n
				JOIN participant_bindings b ON b.upstream_user_id=101+n%50 JOIN participants p ON p.id=b.participant_id`, capture, base, rowsPerDay)
			exec(t, db, `INSERT INTO usage_fact_projections(capture_id,upstream_id,account_id,user_id,api_key_id,model,
				created_seconds,created_nanoseconds,billing_type,input_tokens,output_tokens,total_cost,actual_cost)
				SELECT $1,n+$2::bigint,$3,101+n%50,1+n%5,'fixture-model',($4::bigint+n/50),0,0,23,31,0.01234567890123456789,0.0075
				FROM generate_series(1,$5::int) n`, capture, base, account.ID, start.Unix(), rowsPerDay)
			exec(t, db, `INSERT INTO usage_day_jobs(source_id,account_id,day,connection_revision,fingerprint,scheduled,state,reason,completed_at,published_capture_id)
				SELECT source_id,id,$2::date,$3,resource_fingerprint,true,'complete','COMPLETE',$4,$5
				FROM managed_accounts WHERE id=$1`, account.ID, start.Format(weeklyDate), config.Revision, end, capture)
			exec(t, db, "UPDATE usage_captures SET staging=false WHERE id=$1", capture)
		}
	}
	exec(t, db, `ALTER TABLE usage_attributions ENABLE TRIGGER ALL;
		ALTER TABLE usage_fact_projections ENABLE TRIGGER ALL;
		ALTER TABLE usage_capture_facts ENABLE TRIGGER ALL;
		ANALYZE usage_capture_facts; ANALYZE usage_fact_projections; ANALYZE usage_attributions; ANALYZE usage_captures; ANALYZE usage_day_jobs`)
	for {
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		worked, err := buildUsageDaySummary(ctx, tx)
		if err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if !worked {
			break
		}
	}
	var ready int
	err = db.QueryRow(ctx, "SELECT count(*) FROM usage_projection_progress WHERE segment_bounds IS NOT NULL AND segment_summary IS NOT NULL").Scan(&ready)
	if err != nil || ready != 140 {
		t.Fatalf("want 140 published segment summaries, got %d: %v", ready, err)
	}
	// The projection worker can mark an empty account complete while the fixture inserts observations.
	exec(t, db, "UPDATE weekly_observation_checkpoints SET complete=false,checkpoint=NULL,next_check=NULL")
	for {
		worked, err := s.processReadProjections(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !worked {
			break
		}
	}
	exec(t, db, "ANALYZE quota_observations")
	exec(t, db, "UPDATE monitoring_config SET enabled=true,usage_enabled=false")
	t.Logf("capacity browser fixture accounts=20 participants=50 facts=%d observations_per_account=%d", 20*7*rowsPerDay, observations)
}
