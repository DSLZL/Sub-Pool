//go:build e2e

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
	exec(t, db, "UPDATE monitoring_config SET enabled=false,usage_enabled=false")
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
	for i := range 20 {
		account := adoptManaged(t, s, token, config, i+1, fmt.Sprintf("Load account %d", i+1))
		for d := range 7 {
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
			base := int64((i*7 + d) * 50000)
			exec(t, db, `INSERT INTO usage_capture_facts(capture_id,upstream_id,fact)
				SELECT $1,n+$2::bigint,jsonb_strip_nulls($3::jsonb)||jsonb_build_object('metrics',$3::jsonb->'metrics',
					'id',(n+$2::bigint)::text,'user_id',(101+n%50)::text,
					'api_key_id',(1+n%5)::text,'created_at',to_char(($4::timestamptz+(n/50)*interval '1 second')
					AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS"Z"'))
				FROM generate_series(1,50000) n`, capture, base, template, start)
			exec(t, db, `INSERT INTO usage_attributions(capture_id,upstream_id,participant_id,binding_id,participant_name,basis)
				SELECT $1,n+$2::bigint,p.id,b.id,p.name,'local_binding_at_log_time' FROM generate_series(1,50000) n
				JOIN participant_bindings b ON b.upstream_user_id=101+n%50 JOIN participants p ON p.id=b.participant_id`, capture, base)
			exec(t, db, `INSERT INTO usage_fact_projections(capture_id,upstream_id,account_id,user_id,api_key_id,model,
				created_seconds,created_nanoseconds,billing_type,input_tokens,output_tokens,total_cost,actual_cost)
				SELECT $1,n+$2::bigint,$3,101+n%50,1+n%5,'fixture-model',($4::bigint+n/50),0,0,23,31,0.01234567890123456789,0.0075
				FROM generate_series(1,50000) n`, capture, base, account.ID, start.Unix())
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
}
