package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/fakesub2api"
)

type r456CheckoutTrace struct {
	mu      sync.Mutex
	started map[*pgx.Conn]time.Time
	total   time.Duration
	max     time.Duration
}

func (*r456CheckoutTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}
func (*r456CheckoutTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (*r456CheckoutTrace) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	return ctx
}
func (r *r456CheckoutTrace) TraceAcquireEnd(_ context.Context, _ *pgxpool.Pool, d pgxpool.TraceAcquireEndData) {
	if d.Err == nil && d.Conn != nil {
		r.mu.Lock()
		r.started[d.Conn] = time.Now()
		r.mu.Unlock()
	}
}
func (r *r456CheckoutTrace) TraceRelease(_ *pgxpool.Pool, d pgxpool.TraceReleaseData) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if at, ok := r.started[d.Conn]; ok {
		took := time.Since(at)
		r.total += took
		r.max = max(r.max, took)
		delete(r.started, d.Conn)
	}
}

func TestR456WarmCycle(t *testing.T) {
	ctx := context.Background()
	s, db, token := setup(t)
	limit, rows := 20, 50000
	if os.Getenv("SUB_POOL_R456_PERF_SMOKE") == "1" {
		limit, rows = 2, 20
	}
	configuredAt := time.Now().UTC()
	epoch := configuredAt.Truncate(24 * time.Hour).Add(36 * time.Hour)
	periodStart := epoch.Truncate(24 * time.Hour)
	periodEnd := periodStart.Add(nativeWeek)
	points := []time.Time{epoch.Add(-3 * time.Hour), epoch.Add(-2 * time.Hour), epoch.Add(-time.Second)}
	accountPayload := func(id int, at time.Time, percent int) map[string]any {
		body := fullManagedAccount(id, fmt.Sprintf("r456-fixture-%d", id))
		body["extra"] = map[string]any{"codex_usage_updated_at": at, "codex_7d_window_minutes": 10080, "codex_7d_used_percent": percent, "codex_7d_reset_at": periodEnd}
		return body
	}
	fixture, _ := fakesub2api.NewBrowserSmoke(configuredAt, "0.2.23")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		path := r.URL.Path
		switch {
		case strings.HasPrefix(path, "/api/v1/admin/accounts/"):
			if id, err := strconv.Atoi(strings.TrimPrefix(path, "/api/v1/admin/accounts/")); err == nil {
				respond(w, accountPayload(id, points[2], 24))
				return
			}
		case path == "/api/v1/admin/usage" && r.URL.Query().Get("account_id") != "":
			q := r.URL.Query()
			id, _ := strconv.Atoi(q.Get("account_id"))
			size, _ := strconv.Atoi(q.Get("page_size"))
			page, _ := strconv.Atoi(q.Get("page"))
			items := []map[string]any{}
			if q.Get("start_date") == periodStart.Format(weeklyDate) {
				for i, point := range points {
					items = append(items, map[string]any{"id": i + 1, "account_id": id, "user_id": 21, "model": "gpt-5",
						"created_at": point.Add(-time.Millisecond), "total_cost": 4, "actual_cost": json.Number("2.4"), "billing_type": i % 2})
				}
			}
			if q.Get("sort_order") == "desc" {
				slices.Reverse(items)
			}
			total := len(items)
			offset := min(len(items), max(0, (page-1)*size))
			items = items[offset:min(len(items), offset+size)]
			respond(w, map[string]any{"items": items, "total": total, "page": page, "page_size": size})
			return
		case strings.HasPrefix(path, "/api/v1/admin/users/") && r.Method == http.MethodGet:
			walletPath := strings.TrimPrefix(path, "/api/v1/admin/users/")
			if strings.HasSuffix(walletPath, "/balance-history") && walletPath != "21/balance-history" {
				respond(w, map[string]any{"items": []any{}, "total": 0, "page": 1, "page_size": 1, "pages": 1, "total_recharged": 0})
				return
			}
			if id, err := strconv.Atoi(walletPath); err == nil && id != 21 {
				row := nativeUserRow(id)
				row["balance"], row["frozen_balance"] = 0, 0
				respond(w, row)
				return
			}
		}
		fixture.ServeHTTP(w, r)
	}))
	defer upstream.Close()
	c := save(t, s, token, upstream.URL)
	stopBudget, err := s.EnableUpstreamLimits(ctx, db, "baseline-warm-fixture", 4, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer stopBudget()
	cfg, err := s.GetMonitoringConfig(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Enabled, cfg.UsageEnabled = true, true
	if _, err = s.UpdateMonitoringConfig(ctx, token, cfg); err != nil {
		t.Fatal(err)
	}
	var accountRefs []ManagedAccount
	accounts := make([]string, 0, limit)
	for i := 1; i <= limit; i++ {
		a := passiveManaged(t, s, token, c, i)
		accountRefs = append(accountRefs, a)
		accounts = append(accounts, a.ID)
	}
	var member Participant
	for i := 21; i < 71; i++ {
		bound := createParticipant(t, s, token, c, i, fmt.Sprintf("P%d", i))
		if i == 21 {
			member = bound
		}
	}
	pool, err := s.SavePool(ctx, token, PoolUpdate{PoolInput: PoolInput{
		SourceID: *c.SourceID, ConnectionRevision: c.Revision, Name: "Warm wallet cycle", Enabled: true,
		Accounts:     []PoolMemberInput{{ID: accountRefs[0].ID, Revision: accountRefs[0].Revision}},
		Participants: []PoolShareInput{{PoolMemberInput: PoolMemberInput{ID: member.ID, Revision: member.Revision}, SharePercent: "100"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	setTestWriteGrant(t, s, token, writeWallet, true)
	control, err := s.GetWeeklyWallet(ctx, token, pool.PoolID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.ConfigureWeeklyWallet(ctx, token, WeeklyWalletInput{ID: pool.PoolID, PoolRevision: pool.Revision, Revision: control.Revision, AutoAllocate: true}); err != nil {
		t.Fatal(err)
	}

	start := periodStart.AddDate(0, 0, -7)
	now := epoch.Add(-time.Second)
	exec(t, db, `ALTER TABLE usage_attributions SET UNLOGGED;
		ALTER TABLE usage_fact_projections SET UNLOGGED;
		ALTER TABLE usage_capture_facts SET UNLOGGED;
		ALTER TABLE usage_attributions DISABLE TRIGGER ALL;
		ALTER TABLE usage_fact_projections DISABLE TRIGGER ALL;
		ALTER TABLE usage_capture_facts DISABLE TRIGGER ALL`)
	build := time.Now()
	for i, account := range accounts {
		for d := 0; d < 7; d++ {
			day := start.AddDate(0, 0, d)
			var capture int64
			e := db.QueryRow(ctx, `INSERT INTO usage_captures(account_id,captured_at,snapshot,collection_day)
				VALUES($1,$2,jsonb_build_object('account_id',$1::text,'start_at',$3::timestamptz,
				'end_at',$3::timestamptz+interval '24 hours','captured_at',$2::timestamptz,'state','exhausted'),$4::date)
				RETURNING id`, account, now, day, day.Format(weeklyDate)).Scan(&capture)
			if e != nil {
				t.Fatal(e)
			}
			exec(t, db, `INSERT INTO usage_day_jobs(source_id,account_id,day,connection_revision,fingerprint,scheduled,state,
				reason,completed_at,published_capture_id)
				SELECT source_id,id,$2::date,$3,resource_fingerprint,true,'complete','COMPLETE',$4,$5
				FROM managed_accounts WHERE id=$1`, account, day.Format(weeklyDate), c.Revision, now, capture)
			base := (i*7 + d) * rows
			exec(t, db, `INSERT INTO usage_capture_facts(capture_id,upstream_id,fact)
				SELECT $1,n+$2::bigint,jsonb_build_object('id',(n+$2::bigint)::text,'model',CASE WHEN n%1000=0 THEN 'rare' ELSE 'standard' END,
					'user_id',(21+n%50)::text,'api_key_id',(1+n%5)::text,'billing_type',n%2,
					'created_at',to_char(($3::timestamptz+(n/50)*interval '1 second') AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS"Z"'),
					'metrics',jsonb_build_object('input_tokens','23','output_tokens','31','total_cost','0.01234567890123456789',
						'actual_cost',CASE WHEN n%2000=1 THEN NULL ELSE '0.0075' END))
				FROM generate_series(1,$4::int) n`, capture, base, day, rows)
			exec(t, db, `INSERT INTO usage_attributions(capture_id,upstream_id,participant_id,binding_id,participant_name,basis)
				SELECT $1,n+$2::bigint,p.id,b.id,p.name,'local_binding_at_log_time'
				FROM generate_series(1,$3::int) n JOIN participant_bindings b ON b.upstream_user_id=21+n%50
				JOIN participants p ON p.id=b.participant_id`, capture, base, rows)
			exec(t, db, `INSERT INTO usage_fact_projections(capture_id,upstream_id,account_id,user_id,api_key_id,model,
					created_seconds,created_nanoseconds,billing_type,input_tokens,output_tokens,total_cost,actual_cost)
				SELECT $1,n+$2::bigint,$3,21+n%50,1+n%5,CASE WHEN n%1000=0 THEN 'rare' ELSE 'standard' END,
					($4::bigint+n/50),0,n%2,23,31,0.01234567890123456789,CASE WHEN n%2000=1 THEN NULL ELSE 0.0075 END
				FROM generate_series(1,$5::int) n`, capture, base, account, day.Unix(), rows)
			exec(t, db, `INSERT INTO usage_projection_progress(capture_id,complete) VALUES($1,true)`, capture)
		}
		if (i+1)%2 == 0 || i+1 == limit {
			var bytes int64
			if e := db.QueryRow(ctx, "SELECT pg_database_size(current_database())").Scan(&bytes); e != nil {
				t.Fatal(e)
			}
			t.Logf("usage loaded %d accounts facts=%d db_bytes=%d elapsed=%v", i+1, (i+1)*7*rows, bytes, time.Since(build))
			if bytes > int64(6400)*1024*1024 {
				t.Fatal("isolated performance database exceeded local disk budget")
			}
		}
	}
	exec(t, db, "ALTER TABLE usage_attributions ENABLE TRIGGER ALL; ALTER TABLE usage_fact_projections ENABLE TRIGGER ALL; ALTER TABLE usage_capture_facts ENABLE TRIGGER ALL")
	exec(t, db, "ANALYZE usage_capture_facts; ANALYZE usage_fact_projections; ANALYZE usage_attributions; ANALYZE usage_captures; ANALYZE usage_day_jobs")
	rollupStart := time.Now()
	var rollups int
	for {
		tx, e := db.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		worked, e := buildUsageDaySummary(ctx, tx)
		if e != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(e)
		}
		if e = tx.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		if !worked {
			break
		}
		rollups++
	}
	if rollups != len(accounts)*7 {
		t.Fatalf("built %d whole-day summaries", rollups)
	}
	t.Logf("built %d whole-day summaries in %v", rollups, time.Since(rollupStart))

	for _, a := range accountRefs {
		for i, at := range points[:2] {
			upstreamID, _ := strconv.Atoi(a.UpstreamID)
			body, _ := json.Marshal(accountPayload(upstreamID, at, 8*(i+1)))
			q, ok := passiveQuota(body)
			if !ok {
				t.Fatal("invalid fixture snapshot")
			}
			q.SourceID, q.ConnectionRevision, q.AccountRevision, q.ReceivedAt = a.SourceID, c.Revision, a.Revision, at
			exec(t, db, `WITH run AS (INSERT INTO collection_runs(reason,selected,created_at)
					VALUES('scheduled',false,$5) RETURNING id), job AS (
					INSERT INTO collection_jobs(run_id,account_id,source_id,connection_revision,account_revision,policy_revision,source_mode,
						state,reason,read_check,queued_at,started_at,finished_at)
					SELECT id,$1,$2,$3,$4,1,'passive','succeeded','VERIFIED_PASSIVE_SNAPSHOT','{}',$5,$5,$5 FROM run RETURNING id)
					INSERT INTO quota_observations(job_id,account_id,received_at,snapshot) SELECT id,$1,$5,$6 FROM job`,
				a.ID, a.SourceID, c.Revision, a.Revision, at, q)
		}
	}
	for {
		worked, e := s.processReadProjections(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if !worked {
			break
		}
	}
	measure := time.Now()
	s.clock = func() time.Time { return epoch.Add(time.Since(measure)) }
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.RunCollector(run) }()
	defer func() { stop(); <-done }()
	elapsed := time.Duration(0)
	var quota, usage, estimates, samples, suggestions, issuance int
	for {
		err = db.QueryRow(ctx, `SELECT
			(SELECT count(DISTINCT account_id) FROM quota_observations WHERE received_at >= $1),
			(SELECT count(DISTINCT j.account_id) FROM usage_day_jobs j WHERE j.day=$2::date AND j.work_capture_id IS NOT NULL
			  AND (SELECT count(*) FROM usage_fact_projections f WHERE f.capture_id=j.work_capture_id)=3),
			(SELECT count(DISTINCT account_id) FROM native_weekly_estimates WHERE work->>'wallet_capacity' IS NOT NULL),
			(SELECT count(DISTINCT binding_id) FROM wallet_reads WHERE "trigger"='scheduled'),
			(SELECT count(*) FROM weekly_wallet_recommendations),
			(SELECT count(*) FROM weekly_wallet_issuances w JOIN wallet_application_results r ON r.application_id=w.application_id WHERE r.snapshot->>'state'='applied')`,
			epoch, periodStart).Scan(&quota, &usage, &estimates, &samples, &suggestions, &issuance)
		if err != nil {
			t.Fatal(err)
		}
		elapsed = time.Since(measure)
		if quota == limit && usage == limit && estimates == limit && samples == 50 && suggestions > 0 && issuance == 1 {
			break
		}
		if elapsed > 115*time.Second {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("warm cycle facts=%d quotas=%d usage=%d estimates=%d wallets=%d suggestions=%d applied=%d elapsed=%v", limit*7*rows, quota, usage, estimates, samples, suggestions, issuance, elapsed)
	stop()
	<-done
	probe := &r456CheckoutTrace{started: make(map[*pgx.Conn]time.Time)}
	traceConfig := db.Config()
	traceConfig.ConnConfig.Tracer = probe
	tracePool, err := pgxpool.NewWithConfig(ctx, traceConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer tracePool.Close()
	reader, err := New(tracePool, auth.New(tracePool), bytes.Repeat([]byte{7}, 32), true)
	if err != nil {
		t.Fatal(err)
	}
	reader.upstream.budget = s.upstream.budget
	traced, err := reader.GetWallet(ctx, token, member.ID)
	if err != nil || traced.LatestRead == nil {
		t.Fatal("missing wallet evidence", err)
	}
	probe.mu.Lock()
	probe.total = 0
	probe.max = 0
	probe.mu.Unlock()
	before := time.Now()
	_, err = reader.RefreshWallet(ctx, token, WalletExpected{ParticipantID: member.ID, ParticipantRevision: member.Revision, BindingID: member.Binding.ID,
		SourceID: *c.SourceID, ConnectionRevision: c.Revision, LatestID: traced.LatestRead.ID})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("wallet refresh wall=%v total_db_checkout=%v max_checkout=%v", time.Since(before), probe.total, probe.max)
	if quota != limit || usage != limit || estimates != limit || samples != 50 || suggestions == 0 || issuance != 1 || elapsed > 60*time.Second || probe.total > 100*time.Millisecond {
		t.Fatal("warm cycle or wallet checkout did not meet the measured acceptance budget")
	}
}
