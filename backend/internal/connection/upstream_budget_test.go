package connection

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestUpstreamBudgetNormalizesEffectiveOrigin(t *testing.T) {
	for base, want := range map[string]string{
		"https://SUB2.EXAMPLE":          "https://sub2.example:443",
		"https://sub2.example:00443/v1": "https://sub2.example:443",
		"http://SUB2.EXAMPLE:8080":      "http://sub2.example:8080",
		"http://[::1]":                  "http://[::1]:80",
	} {
		got, err := upstreamOrigin(base)
		if err != nil || got != want {
			t.Fatal(base, got, err)
		}
	}
}

func TestUpstreamBudgetSharesLimitsAndCooldownAcrossPools(t *testing.T) {
	_, db, _ := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	open := func(name string, maximum int) *upstreamClient {
		t.Helper()
		cfg := db.Config()
		cfg.ConnConfig.RuntimeParams["application_name"] = name
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		s := &Service{upstream: newUpstreamClient(4*time.Second, time.Second)}
		release, err := s.EnableUpstreamLimits(ctx, pool, name, maximum, 25)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		return s.upstream
	}

	var mu sync.Mutex
	var starts []time.Time
	inFlight, peak := 0, 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		starts = append(starts, time.Now())
		inFlight++
		peak = max(peak, inFlight)
		mu.Unlock()
		defer func() {
			mu.Lock()
			inFlight--
			mu.Unlock()
		}()
		switch r.URL.Path {
		case "/seconds":
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		case "/date":
			w.Header().Set("Retry-After", time.Now().Add(2*time.Second).UTC().Format(http.TimeFormat))
			w.WriteHeader(http.StatusTooManyRequests)
		case "/disconnect":
			if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
				t.Error("a budgeted GET acquired a wire body")
			}
			if socket, _, err := w.(http.Hijacker).Hijack(); err == nil {
				socket.Close()
			} else {
				t.Error(err)
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			timer := time.NewTimer(160 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
				fmt.Fprint(w, "{}")
			case <-r.Context().Done():
			}
		}
	}))
	defer upstream.Close()
	a, b := open("budget-fixture-a", 2), open("budget-fixture-b", 2)
	read := func(ctx context.Context, client *upstreamClient, path string) Check {
		_, check := client.get(ctx, upstream.URL, path, "api_key", "", "budget.fixture", false)
		return check
	}
	replies := make(chan Check, 8)
	for i := range 8 {
		client := []*upstreamClient{a, b}[i%2]
		go func() { replies <- read(allowUpstreamWait(ctx), client, "/success") }()
	}
	for range 8 {
		if got := <-replies; got.State != "available" {
			t.Fatal("shared budget dropped a valid bounded read", got)
		}
	}
	mu.Lock()
	trace := append([]time.Time(nil), starts...)
	gotPeak := peak
	mu.Unlock()
	if len(trace) != 8 || gotPeak != 2 {
		t.Fatalf("recorded %d starts and %d peak, want 8 and 2", len(trace), gotPeak)
	}
	if elapsed := trace[len(trace)-1].Sub(trace[0]); elapsed < 270*time.Millisecond {
		t.Fatal("requests bypassed paced admission", elapsed)
	}
	t.Logf("two_pools wire_starts=%d wire_peak=%d first_to_last_ms=%d", len(trace), gotPeak, trace[len(trace)-1].Sub(trace[0]).Milliseconds())

	mismatch := open("budget-fixture-mismatch", 3)
	if got := read(tryUpstreamOnce(ctx), mismatch, "/success"); got.attempted || got.Reason != "UPSTREAM_BUDGET_CONFIGURATION" {
		t.Fatal("a conflicting live budget reached upstream", got)
	}
	for _, path := range []string{"/seconds", "/date"} {
		limited := read(allowUpstreamWait(ctx), a, path)
		if limited.HTTPStatus == nil || *limited.HTTPStatus != http.StatusTooManyRequests || limited.retryAfter == nil {
			t.Fatal("lost the real 429 evidence", limited)
		}
		blocked := read(tryUpstreamOnce(ctx), b, "/success")
		if blocked.attempted || !blocked.admissionDenied || blocked.HTTPStatus != nil || blocked.retryAfter == nil {
			t.Fatal("peer ignored the shared 429 delay", blocked)
		}
		wait, stop := context.WithTimeout(allowUpstreamWait(ctx), 40*time.Millisecond)
		cancelled := read(wait, b, "/success")
		stop()
		if cancelled.attempted || !cancelled.admissionDenied {
			t.Fatal("canceled waiting request reached upstream", cancelled)
		}
		if got := read(allowUpstreamWait(ctx), b, "/success"); got.State != "available" {
			t.Fatal("peer did not resume after the cooldown", got)
		}
	}
	mu.Lock()
	before := len(starts)
	mu.Unlock()
	var reused atomic.Bool
	traceCtx := httptrace.WithClientTrace(allowUpstreamWait(ctx), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if info.Reused {
			reused.Store(true)
		}
	}})
	_, check := b.request(traceCtx, http.MethodGet, upstream.URL, "/disconnect", "", "", "budget.fixture", nil, false, "")
	mu.Lock()
	after := len(starts)
	mu.Unlock()
	if !reused.Load() || !check.attempted || after-before != 1 || check.Reason != "NETWORK_ERROR" {
		t.Fatal("a keep-alive failure bypassed the per-attempt budget", reused.Load(), after-before, check)
	}
}
