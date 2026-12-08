package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/fakesub2api"
)

func TestBackgroundSevenDaysAfterAPILogout(t *testing.T) {
	if testing.Short() {
		t.Skip("seven-day background integration soak")
	}
	s, db, token := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	fixture, event := fakesub2api.NewBrowserSmoke(time.Now(), "")
	if _, err := event(fakesub2api.BrowserEvent{Kind: "reset_weekly_data"}); err != nil {
		t.Fatal(err)
	}

	var upstreamReads, adjustments atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			upstreamReads.Add(1)
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/admin/users/21/balance" {
			adjustments.Add(1)
		}
		fixture.ServeHTTP(w, r)
	}))
	defer upstream.Close()

	const origin = "http://127.0.0.1:3000"
	boundary, err := auth.NewHandler(s.auth, origin, true)
	if err != nil {
		t.Fatal(err)
	}
	handler := http.NewServeMux()
	handler.Handle("/api/v1/auth/", boundary)
	connection := &Handler{Service: s, Boundary: boundary}
	handler.Handle("/api/v1/connection", connection)
	handler.Handle("/api/v1/connection/", connection)
	handler.Handle("/api/v1/accounts/", &AccountsHandler{Service: s, Boundary: boundary})
	handler.Handle("/api/v1/monitoring/", &MonitoringHandler{Service: s, Boundary: boundary})
	handler.Handle("/api/v1/participants/", &ParticipantsHandler{Service: s, Boundary: boundary})
	handler.Handle("/api/v1/pools/", &PoolsHandler{Service: s, Boundary: boundary})
	handler.Handle("/api/v1/wallets/", &WalletsHandler{Service: s, Boundary: boundary})
	call := func(method, path string, input, output any, status int) *httptest.ResponseRecorder {
		t.Helper()
		var body []byte
		if input != nil {
			encoded, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			body = encoded
		}
		req := httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(body)).WithContext(ctx)
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.AddCookie(&http.Cookie{Name: "sub_pool_dev_session", Value: token})
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != status {
			t.Fatalf("%s %s: status %d, want %d: %s", method, path, response.Code, status, response.Body)
		}
		if output != nil {
			if err := json.Unmarshal(response.Body.Bytes(), output); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
		}
		return response
	}
	post := func(path string, input, output any) {
		t.Helper()
		call(http.MethodPost, path, input, output, http.StatusOK)
	}

	var previous Configuration
	call(http.MethodGet, "/connection", nil, &previous, http.StatusOK)
	var saved SaveResult
	post("/connection/save", SaveInput{
		Revision: previous.Revision, BaseURL: upstream.URL, CredentialAction: "replace", Credential: fakesub2api.ManagementKey,
	}, &saved)
	c := saved.Configuration
	post("/connection/test", map[string]string{"revision": c.Revision, "base_url": c.BaseURL, "credential": ""}, nil)
	var adopted Adoption
	post("/accounts/adopt", AdoptInput{
		SourceID: *c.SourceID, ConnectionRevision: c.Revision, UpstreamID: "1", Name: "Usage account",
		Monitoring: true, SourceMode: "passive",
	}, &adopted)
	if adopted.Account == nil {
		t.Fatal("account not adopted")
	}
	account := *adopted.Account
	var policy MonitoringConfig
	call(http.MethodGet, "/monitoring/config", nil, &policy, http.StatusOK)
	post("/monitoring/config/update", map[string]any{
		"revision": policy.Revision, "enabled": true, "interval_seconds": 300, "stale_after_seconds": 900,
		"refresh_on_change": false, "near_reset_enabled": false, "near_reset_lead_seconds": 1800,
		"near_reset_interval_seconds": 60, "stale_warnings_enabled": false, "usage_enabled": true, "usage_interval_seconds": 300,
	}, nil)

	participant := func(id, name string) Participant {
		t.Helper()
		var result ParticipantMutation
		post("/participants/create", ParticipantInput{
			SourceID: *c.SourceID, ConnectionRevision: c.Revision, UpstreamID: id, Name: name, Enabled: true,
		}, &result)
		if result.Participant == nil {
			t.Fatal("participant not bound")
		}
		return *result.Participant
	}
	member, standalone := participant("21", "Pool member"), participant("22", "Standalone wallet")
	post("/wallets/refresh", WalletExpected{
		ParticipantID: standalone.ID, ParticipantRevision: standalone.Revision, BindingID: standalone.Binding.ID,
		ConnectionRevision: c.Revision, SourceID: *c.SourceID, LatestID: "0",
	}, nil)
	var pool PoolContract
	post("/pools/create", PoolInput{
		SourceID: *c.SourceID, ConnectionRevision: c.Revision, Name: "Automatic test pool", Enabled: true,
		Accounts:     []PoolMemberInput{{ID: account.ID, Revision: account.Revision}},
		Participants: []PoolShareInput{{PoolMemberInput: PoolMemberInput{ID: member.ID, Revision: member.Revision}, SharePercent: "100"}},
	}, &pool)
	allow := true
	post("/connection/write-grants/update", WriteGrantUpdate{
		SourceID: *c.SourceID, ConnectionRevision: c.Revision, Capability: writeWallet, ExpectedGrantID: "0", Enabled: &allow,
		ConfirmationSHA256: writeGrantConfirmationHash, CurrentPassword: "TestPassword123",
	}, nil)
	var control WeeklyWalletStatus
	post("/pools/weekly-wallet", map[string]string{"id": pool.PoolID}, &control)
	calibrateBalance := false
	post("/pools/weekly-wallet/configure", WeeklyWalletInput{
		ID: pool.PoolID, PoolRevision: pool.Revision, Revision: control.Revision, AutoAllocate: true,
		CalibrateBalance: &calibrateBalance,
	}, &control)
	if control.State != "enabled" {
		t.Fatalf("automatic issuance not enabled: %+v", control)
	}

	subject := map[string]string{"id": member.ID}
	const recommendation = "/pools/weekly-wallet/recommendation"
	before := upstreamReads.Load()
	var first, second weeklyWalletRecommendationRequest
	post(recommendation+"/recalculate", subject, &first)
	post(recommendation+"/recalculate", subject, &second)
	var queued WeeklyWalletRecommendation
	post(recommendation, subject, &queued)
	if first.ParticipantID != member.ID || first.RequestedAt.IsZero() || !first.RequestedAt.Equal(second.RequestedAt) ||
		!queued.Queued || queued.GeneratedAt != nil || upstreamReads.Load() != before || adjustments.Load() != 0 {
		t.Fatalf("request was not queued exclusively for read-only computation: %+v %+v %+v", first, second, queued)
	}
	post("/auth/logout", map[string]string{}, nil)
	call(http.MethodPost, recommendation, subject, nil, http.StatusUnauthorized)

	var offset atomic.Int64
	s.clock = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	collector := s.ForBackground(db, auth.New(db))
	worker, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	defer stop()
	check := func(query string, args ...any) bool {
		t.Helper()
		var ok bool
		if err := db.QueryRow(ctx, query, args...).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	waitFor := func(stage string, ready func() bool) {
		t.Helper()
		deadline := time.Now().Add(14 * time.Second)
		for !ready() {
			if time.Now().After(deadline) {
				var progress string
				_ = db.QueryRow(ctx, `SELECT COALESCE(json_agg(json_build_array(day,state,reason,retry_at) ORDER BY day)::text, '[]')
					FROM usage_day_jobs WHERE account_id=$1`, account.ID).Scan(&progress)
				t.Fatalf("timed out waiting for %s at %s; usage days: %s", stage, s.monitoringNow().Format(time.RFC3339), progress)
			}
			time.Sleep(75 * time.Millisecond)
		}
	}
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	for day := 0; day <= 7; day++ {
		date := start.AddDate(0, 0, day)
		at, end, percent := date.Add(12*time.Hour), start.Add(7*24*time.Hour), float64((day+1)*10)
		if day == 7 {
			end, percent = end.Add(7*24*time.Hour), 10
		}
		if _, err := event(fakesub2api.BrowserEvent{
			Kind: "observe", At: at, ResetAt: end, UsedPercent: percent, TotalCost: "4", ActualCost: "2",
		}); err != nil {
			t.Fatal(err)
		}
		offset.Store(int64(time.Until(at)))
		if day == 0 {
			go func() { defer close(done); collector.RunCollector(worker) }()
			defer func() { stop(); <-done }()
		}
		waitFor("quota, runtime state, and wallets", func() bool {
			return check(`SELECT
				EXISTS(SELECT 1 FROM quota_observations WHERE account_id=$1 AND received_at>=$2)
				AND EXISTS(SELECT 1 FROM managed_accounts WHERE id=$1 AND observed_at>=$2 AND revision=$3)
				AND (SELECT count(*) FROM wallet_reads WHERE "trigger"='scheduled' AND attempted_at>=$2)=2`, account.ID, at, account.Revision)
		})
		if day > 0 {
			waitFor("closed usage day", func() bool {
				return check(`SELECT EXISTS(SELECT 1 FROM usage_day_jobs WHERE account_id=$1 AND day=$2::date
					AND scheduled AND state='complete' AND published_capture_id IS NOT NULL)`, account.ID, date.AddDate(0, 0, -1))
			})
		}
		waitFor("persisted recommendation", func() bool {
			return check(`SELECT EXISTS(SELECT 1 FROM weekly_wallet_recommendations WHERE binding_id=$1 AND generated_at>=$2)
				AND NOT EXISTS(SELECT 1 FROM weekly_wallet_recommendation_queue WHERE binding_id=$1)`, member.Binding.ID, at)
		})
		if day == 6 {
			// Keep the simulated cycle open until the worker confirms the adjustment.
			waitFor("native estimate and confirmed automatic issuance", func() bool {
				return check(`SELECT EXISTS(SELECT 1 FROM native_weekly_estimates WHERE account_id=$1 AND work->>'wallet_capacity' IS NOT NULL)
					AND EXISTS(SELECT 1 FROM weekly_wallet_issuances w JOIN wallet_application_requests r ON r.id=w.application_id
					WHERE w.binding_id=$2 AND `+walletApplicationSnapshotSQL+`->>'state'='applied')`, account.ID, member.Binding.ID)
			})
		}
	}
	stop()
	<-done
	call(http.MethodPost, recommendation, subject, nil, http.StatusUnauthorized)
	if adjustments.Load() == 0 {
		t.Fatal("no adjustment reached the isolated upstream")
	}
	if !check(`SELECT count(*)=1 FROM wallet_reads WHERE binding_id=$1 AND "trigger"='manual'`, standalone.Binding.ID) {
		t.Fatal("immediate wallet read lost its provenance")
	}
	token = ""
	response := call(http.MethodPost, "/auth/login", map[string]string{"username": "admin", "password": "TestPassword123"}, nil, http.StatusOK)
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "sub_pool_dev_session" {
			token = cookie.Value
		}
	}
	if token == "" {
		t.Fatal("fixture could not establish the separate evidence-read session")
	}
	var result WeeklyWalletStatus
	post("/pools/weekly-wallet", map[string]string{"id": pool.PoolID}, &result)
	if len(result.Issuances) != 1 || result.Issuances[0].State != "applied" ||
		result.Issuances[0].Issuance == nil || adjustments.Load() != 1 {
		t.Fatalf("unexpected automatic issuance/read-back: %+v, %d upstream adjustments", result.Issuances, adjustments.Load())
	}
	entry := result.Issuances[0]
	var usage []weeklySettlementUsage
	if err := db.QueryRow(ctx, "SELECT snapshot->'settlement_usage' FROM weekly_wallet_issuances WHERE id=$1", entry.ID).Scan(&usage); err != nil ||
		len(usage) != 1 || usage[0].AccountID != account.ID || len(entry.Issuance.Contributions) != 1 {
		t.Fatalf("missing automatic usage evidence: %+v %v", usage, err)
	}
	spent := 0
	for day := range 7 {
		loggedAt := start.AddDate(0, 0, day).Add(12*time.Hour - time.Millisecond)
		if loggedAt.Before(usage[0].Cutoff) {
			spent += 2
		}
	}
	if spent == 0 || usage[0].Spent != strconv.Itoa(spent) || entry.Issuance.Contributions[0].Gross != "20" ||
		entry.Issuance.Amount != strconv.Itoa(20-spent) {
		t.Fatalf("background did not settle the unspent weekly amount: expected use=%d, usage=%+v, plan=%+v", spent, usage, entry.Issuance)
	}
	var view ManagedView
	before = upstreamReads.Load()
	post("/accounts/get", map[string]string{"id": account.ID}, &view)
	post(recommendation, subject, &queued)
	if queued.GeneratedAt == nil || queued.Queued || upstreamReads.Load() != before || view.Account.ObservedAt.Before(start.Add(7*24*time.Hour)) {
		t.Fatalf("local read-back missing: %v %+v %d upstream reads", view.Account.ObservedAt, queued, upstreamReads.Load()-before)
	}
}
