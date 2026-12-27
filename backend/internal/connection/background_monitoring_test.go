package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/fakesub2api"
)

func TestBackgroundDefaultsThroughHTTPAndWorker(t *testing.T) {
	s, pool, token := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	fixture := fakesub2api.New(fakesub2api.Options{
		At: time.Now().UTC().Truncate(24 * time.Hour), UsageRows: 3, UsageSpacing: time.Millisecond,
	})
	var failUsage atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failUsage.Load() && r.URL.Path == "/api/v1/admin/usage" {
			http.Error(w, "fixture private diagnostic", http.StatusServiceUnavailable)
			return
		}
		fixture.ServeHTTP(w, r)
	}))
	defer upstream.Close()
	const origin = "http://127.0.0.1:3000"
	boundary, err := auth.NewHandler(s.auth, origin, true)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	connection := &Handler{Service: s, Boundary: boundary}
	mux.Handle("/api/v1/connection", connection)
	mux.Handle("/api/v1/connection/", connection)
	mux.Handle("/api/v1/accounts/", &AccountsHandler{Service: s, Boundary: boundary})
	mux.Handle("/api/v1/monitoring/", &MonitoringHandler{Service: s, Boundary: boundary})

	call := func(method, path, caller, requestToken string, input, output any, status int) {
		t.Helper()
		var body []byte
		if input != nil {
			body, err = json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(body)).WithContext(ctx)
		r.Header.Set("Origin", caller)
		if input != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		if requestToken != "" {
			r.AddCookie(&http.Cookie{Name: "sub_pool_dev_session", Value: requestToken})
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status || strings.Contains(w.Body.String(), "fixture private diagnostic") {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, status, w.Body)
		}
		if output != nil && json.Unmarshal(w.Body.Bytes(), output) != nil {
			t.Fatalf("could not decode %s", path)
		}
	}
	const backgroundPath = "/api/v1/monitoring/background"
	const dismissPath = "/api/v1/monitoring/notice/dismiss"
	read := func() MonitoringBackground {
		t.Helper()
		var state MonitoringBackground
		call(http.MethodGet, backgroundPath, origin, token, nil, &state, http.StatusOK)
		return state
	}
	before := read()
	if len(before.Tasks) != 5 || before.Config.Enabled || before.Notice != nil {
		t.Fatalf("unexpected initial state: %+v", before)
	}
	for kind, task := range before.Tasks {
		if task.State != "disabled" || task.LastRunAt != nil || task.NextRunAt != nil || task.LastError != nil {
			t.Fatalf("%s has unearned initial status: %+v", kind, task)
		}
	}

	var stored Configuration
	var saved SaveResult
	call(http.MethodGet, "/api/v1/connection", origin, token, nil, &stored, http.StatusOK)
	call(http.MethodPost, "/api/v1/connection/save", origin, token, SaveInput{
		Revision: stored.Revision, BaseURL: upstream.URL, CredentialAction: "replace", Credential: "adm_sc_test_only_secret",
	}, &saved, http.StatusOK)
	c := saved.Configuration
	var diagnosis Diagnostic
	call(http.MethodPost, "/api/v1/connection/test", origin, token,
		map[string]string{"revision": c.Revision, "base_url": c.BaseURL, "credential": ""}, &diagnosis, http.StatusOK)
	if !diagnosis.Saved {
		t.Fatal("connection was not checked")
	}
	if status := read(); status.Config.Enabled || status.Notice != nil {
		t.Fatal("a connection without adoption enabled collection")
	}
	input := AdoptInput{SourceID: *c.SourceID, ConnectionRevision: c.Revision, UpstreamID: "1", Name: "First account", Monitoring: true, SourceMode: "passive"}
	var adopted Adoption
	call(http.MethodPost, "/api/v1/accounts/adopt", origin, token, input, &adopted, http.StatusOK)
	call(http.MethodPost, "/api/v1/accounts/adopt", origin, token, input, nil, http.StatusConflict)
	if adopted.Account == nil {
		t.Fatal("account was not adopted")
	}
	failUsage.Store(true)
	schedulers := make(chan error, 2)
	for range 2 {
		go func() {
			conn, err := pool.Acquire(ctx)
			if err == nil {
				defer conn.Release()
				err = s.scheduleCollections(ctx, conn, &quotaSchedule{})
			}
			schedulers <- err
		}()
	}
	for range 2 {
		if err := <-schedulers; err != nil {
			t.Fatal(err)
		}
	}

	worker, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunCollector(worker)
	}()
	defer func() { stop(); <-done }()
	wait := func(accept func(MonitoringBackground) bool) MonitoringBackground {
		t.Helper()
		tick := time.NewTicker(40 * time.Millisecond)
		defer tick.Stop()
		for {
			status := read()
			if accept(status) {
				return status
			}
			select {
			case <-ctx.Done():
				t.Fatalf("worker did not produce the expected results: %+v", status.Tasks)
			case <-tick.C:
			}
		}
	}
	first := wait(func(status MonitoringBackground) bool {
		return status.Tasks[backgroundCollection].LastRunAt != nil && status.Tasks[backgroundUsage].LastError != nil
	})
	usage := first.Tasks[backgroundUsage]
	if first.Notice == nil || *first.Notice != monitoringNoticeEnabled ||
		!first.Config.Enabled || !first.Config.UsageEnabled || first.Config.IntervalSeconds != 60 || first.Config.UsageIntervalSeconds != 60 ||
		first.Config.Revision != "2" || usage.LastError.Code != "UPSTREAM_ERROR" || usage.NextRunAt == nil {
		t.Fatalf("unexpected activation or usage failure: %+v %+v", first, usage)
	}
	if task := first.Tasks[backgroundEstimate]; task.LastRunAt != nil {
		t.Fatal("estimate account cursor was presented as a run")
	}
	var activations int
	var enabledAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT usage_enabled_at,(SELECT count(*) FROM management_events
		WHERE action='monitoring.defaults.enable') FROM monitoring_config WHERE singleton`).Scan(&enabledAt, &activations); err != nil || enabledAt == nil || activations != 1 {
		t.Fatalf("activation was not atomic and unique: %v %d %v", enabledAt, activations, err)
	}
	failUsage.Store(false)
	exec(t, pool, `UPDATE usage_day_jobs SET retry_at=clock_timestamp() WHERE reason='UPSTREAM_ERROR'`)
	second := wait(func(status MonitoringBackground) bool {
		task := status.Tasks[backgroundUsage]
		return task.LastRunAt != nil && task.LastRunAt.After(*usage.LastRunAt)
	})
	if failure := second.Tasks[backgroundUsage].LastError; failure == nil || !failure.At.Equal(usage.LastError.At) {
		t.Fatal("successful retry erased the most recent error")
	}
	var facts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM usage_capture_facts`).Scan(&facts); err != nil || facts != 3 {
		t.Fatalf("successful worker retry did not store usage facts: %d %v", facts, err)
	}
	dismiss := MonitoringNotice{Notice: monitoringNoticeEnabled}
	call(http.MethodGet, backgroundPath, origin, "", nil, nil, http.StatusUnauthorized)
	ordinary, err := s.auth.CreateUser(ctx, token, auth.UserCreate{
		Username: "background-reader", Password: "ReaderPassword123", Enabled: true,
		Grants: auth.Grants{Features: []string{}, AccountIDs: []string{}, ParticipantIDs: []string{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, readerToken, err := s.auth.Login(ctx, ordinary.Username, "ReaderPassword123", netip.MustParseAddr("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	call(http.MethodGet, backgroundPath, origin, readerToken, nil, nil, http.StatusForbidden)
	call(http.MethodPost, dismissPath, origin, readerToken, dismiss, nil, http.StatusForbidden)
	call(http.MethodPost, dismissPath, "http://127.0.0.1:9000", token, dismiss, nil, http.StatusForbidden)
	if read().Notice == nil {
		t.Fatal("wrong origin removed the notice")
	}
	call(http.MethodPost, dismissPath, origin, token, dismiss, nil, http.StatusOK)
	call(http.MethodPost, dismissPath, origin, token, dismiss, nil, http.StatusOK)
	stop()
	<-done
	restarted, err := New(pool, auth.New(pool), bytes.Repeat([]byte{7}, 32), true)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := restarted.GetMonitoringBackground(ctx, token)
	if err != nil || reloaded.Notice != nil || reloaded.Tasks[backgroundUsage].LastError == nil {
		t.Fatalf("restart lost the notice dismissal or run history: %+v %v", reloaded, err)
	}
	policy := reloaded.Config
	policy.Enabled, policy.UsageEnabled, policy.IntervalSeconds = false, false, 660
	if _, err = restarted.UpdateMonitoringConfig(ctx, token, policy); err != nil {
		t.Fatal(err)
	}
	replacement := httptest.NewServer(fakesub2api.New(fakesub2api.Options{}))
	defer replacement.Close()
	changed := save(t, restarted, token, replacement.URL)
	passiveManaged(t, restarted, token, changed, 1)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if err = restarted.scheduleCollections(ctx, conn, &quotaSchedule{}); err != nil {
		t.Fatal(err)
	}
	current, err := restarted.GetMonitoringBackground(ctx, token)
	if err != nil || current.Config.Enabled || current.Config.UsageEnabled || current.Config.IntervalSeconds != 660 || current.Notice != nil {
		t.Fatalf("source change or repeated adoption overrode an explicit save: %+v %v", current, err)
	}
	for kind, task := range current.Tasks {
		if task.LastRunAt != nil || task.LastError != nil {
			t.Fatalf("%s retained a result from a previous source: %+v", kind, task)
		}
	}
}

func TestExplicitMonitoringSaveCancelsPendingDefaults(t *testing.T) {
	s, pool, token := setup(t)
	ctx := context.Background()
	upstream := httptest.NewServer(fakesub2api.New(fakesub2api.Options{}))
	defer upstream.Close()
	c := save(t, s, token, upstream.URL)
	policy, err := s.GetMonitoringConfig(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	policy.IntervalSeconds, policy.UsageIntervalSeconds = 720, 960
	stale := policy
	policy, err = s.UpdateMonitoringConfig(ctx, token, policy)
	if err != nil {
		t.Fatal(err)
	}
	stale.IntervalSeconds, stale.UsageIntervalSeconds = 60, 60
	if _, err := s.UpdateMonitoringConfig(ctx, token, stale); err != auth.ErrConflict {
		t.Fatalf("stale one-minute preview overwrote current settings: %v", err)
	}
	passiveManaged(t, s, token, c, 1)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if err = s.scheduleCollections(ctx, conn, &quotaSchedule{}); err != nil {
		t.Fatal(err)
	}
	status, err := s.GetMonitoringBackground(ctx, token)
	if err != nil || status.Notice != nil || status.Config.Revision != policy.Revision ||
		status.Config.Enabled || status.Config.UsageEnabled || status.Config.IntervalSeconds != 720 || status.Config.UsageIntervalSeconds != 960 {
		t.Fatalf("default activation overrode the saved policy: %+v %v", status, err)
	}
}
