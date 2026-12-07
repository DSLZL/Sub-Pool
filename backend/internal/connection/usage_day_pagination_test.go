package connection

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/fakesub2api"
)

func TestUsageDayWideCheckpointResumeAndDowngrade(t *testing.T) {
	s, pool, token := setup(t)
	ctx := context.Background()
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	fake := fakesub2api.New(fakesub2api.Options{Version: "0.2.23", At: day.Add(time.Hour), UsageRows: 2400})
	var fault atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path == "/api/v1/admin/usage" && q.Get("account_id") == "1" && q.Get("page_size") != "1" {
			switch fault.Load() {
			case 1:
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"code":0,"data":{"items":[],"total":0,"page":%s,"page_size":500,"Page_Size":500}}`, q.Get("page"))
				return
			case 2:
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			case 3:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(make([]byte, (2<<20)+1))
				return
			case 4:
				if q.Get("page_size") == "500" {
					r = r.Clone(r.Context())
					q.Set("page_size", "100")
					r.URL.RawQuery = q.Encode()
				}
			}
		}
		fake.ServeHTTP(w, r)
	}))
	defer upstream.Close()
	c := save(t, s, token, upstream.URL)
	diag, err := s.Test(ctx, token, TestInput{Revision: c.Revision, BaseURL: c.BaseURL})
	if err != nil || !diag.Saved || diag.UsagePageSize != 1000 {
		t.Fatal("did not record the verified source capacity", diag, err)
	}
	a := adoptManaged(t, s, token, c, 1, "Wide scan")
	input := UsageCaptureInput{AccountReadInput: readInput(a, c), StartAt: day.Format(time.RFC3339), EndAt: day.AddDate(0, 0, 1).Format(time.RFC3339)}
	if _, err = s.QueueUsageDays(ctx, token, input); err != nil {
		t.Fatal(err)
	}
	exec(t, pool, `UPDATE usage_day_jobs SET checkpoint='{"version":1,"verify_paging":true}' WHERE account_id=$1`, a.ID)
	leader, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer leader.Release()
	run := func(want bool) usageDayJob {
		t.Helper()
		if did, err := s.processUsageDay(ctx, leader); did != want || err != nil {
			t.Fatalf("worker run = %v, %v, expected work = %v", did, err, want)
		}
		job, err := scanUsageDay(pool.QueryRow(ctx, `SELECT `+usageDayColumns+` FROM usage_day_jobs j WHERE account_id=$1`, a.ID))
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	due := func() { exec(t, pool, `UPDATE usage_day_jobs SET retry_at=now() WHERE account_id=$1`, a.ID) }
	first := run(true)
	if first.checkpoint.Version != 2 || first.checkpoint.pageSize() != 1000 || first.checkpoint.Seen != 1000 || first.workCapture == nil {
		t.Fatal("wide attempt did not persist its geometry and first batch", first)
	}
	s, err = New(pool, auth.New(pool), bytes.Repeat([]byte{7}, 32), true)
	if err != nil {
		t.Fatal(err)
	}
	resumed := run(true)
	if resumed.checkpoint.Seen != 2000 || resumed.workCapture == nil || *resumed.workCapture != *first.workCapture {
		t.Fatal("replacement lost wide checkpoint progress", resumed)
	}
	fault.Store(1)
	bad := run(true)
	if bad.reason != "INVALID_RESPONSE" || bad.checkpoint.Seen != 2000 || bad.checkpoint.pageSize() != 1000 {
		t.Fatal("ambiguous clamped response changed page geometry", bad)
	}
	due()
	fault.Store(2)
	limited := run(true)
	var retryAt time.Time
	err = pool.QueryRow(ctx, `SELECT retry_at FROM usage_day_jobs WHERE account_id=$1`, a.ID).Scan(&retryAt)
	if err != nil || limited.reason != "RATE_LIMITED" || limited.checkpoint.Seen != 2000 || limited.checkpoint.pageSize() != 1000 || !retryAt.After(time.Now()) {
		t.Fatal("rate limit lost the checkpoint or used page fallback", limited)
	}
	run(false)
	due()
	fault.Store(3)
	mid := run(true)
	if mid.checkpoint.Version != 2 || mid.checkpoint.pageSize() != 500 || mid.checkpoint.Seen != 0 || mid.workCapture != nil {
		t.Fatal("body overflow did not reset only the failed attempt", mid)
	}
	fault.Store(4)
	small := run(true)
	if small.checkpoint.Version != 1 || small.checkpoint.pageSize() != 100 || small.checkpoint.Seen != 0 {
		t.Fatal("valid smaller response did not fall back to legacy width", small)
	}
	for i := 0; i < 5 && small.state != "complete"; i++ {
		small = run(true)
	}
	if small.state != "complete" || small.published == nil || small.checkpoint.Stored != 2400 {
		t.Fatal("fallback did not publish every fact once", small)
	}
	var facts, captures, events int
	err = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM usage_capture_facts WHERE capture_id=$1),
		(SELECT count(*) FROM usage_captures WHERE account_id=$2),
		(SELECT count(*) FROM management_events WHERE action='usage.days.complete')`, *small.published, a.ID).Scan(&facts, &captures, &events)
	if err != nil || facts != 2400 || captures != 1 || events != 1 {
		t.Fatal("fallback duplicated or dropped published facts or events", facts, captures, events, err)
	}

	small.ranges = []usageDayRange{usageCalendarDay(day)}
	small.checkpoint.Scope = small.ranges
	small.checkpoint.VerifyPaging = true
	fault.Store(2)
	recheck, err := s.scanUsageDayBatch(ctx, small, storedConfig{Configuration: c}, storedAccount{ManagedAccount: a},
		"api_key", fakesub2api.ManagementKey, time.Minute, time.Now().UTC(), false)
	if err != nil || !recheck.reset || recheck.reason != "RATE_LIMITED" || recheck.checkpoint.Seen != 0 ||
		recheck.checkpoint.VerifyPaging || recheck.checkpoint.pageSize() != usagePageSize {
		t.Fatal("migrated anchored progress bypassed the original pagination restart", recheck, err)
	}
}

func TestUsageDayPageCapacityRequiresCurrentSavedEvidence(t *testing.T) {
	source, other, version := "source", "other", "0.2.23"
	base := storedConfig{Configuration: Configuration{SourceID: &source, Revision: "2"}}
	evidence := Diagnostic{SourceID: &source, Revision: "2", Saved: true, Version: &version, UsagePageSize: 500}
	for _, tc := range []struct {
		name string
		edit func(*storedConfig, *Diagnostic)
		want int
	}{
		{"verified", func(*storedConfig, *Diagnostic) {}, 500},
		{"preview", func(_ *storedConfig, d *Diagnostic) { d.Saved = false }, 100},
		{"rotated credential", func(c *storedConfig, _ *Diagnostic) { c.Revision = "3" }, 100},
		{"switched source", func(c *storedConfig, _ *Diagnostic) { c.SourceID = &other }, 100},
		{"restored", func(c *storedConfig, _ *Diagnostic) { c.reverificationRequired = true }, 100},
		{"unknown capability", func(_ *storedConfig, d *Diagnostic) { d.UsagePageSize = 0 }, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, d := base, evidence
			c.Diagnostic = &d
			tc.edit(&c, &d)
			if got := c.usageDayPageSize(); got != tc.want {
				t.Fatalf("capacity = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestUsagePageProbeSelectsWidthFromSample(t *testing.T) {
	for _, tc := range []struct {
		name        string
		bytes, want int
	}{
		{"empty", 0, 500},
		{"compact", 400, 1000},
		{"sparse native row", 2024, 500},
		{"expanded native row", 2150, 500},
		{"large", 4300, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Query().Get("page_size"); got != fmt.Sprint(tc.want) {
					t.Errorf("requested width = %s, want %d", got, tc.want)
				}
				respond(w, map[string]any{"items": []any{}, "total": 0, "page": 1, "page_size": tc.want})
			}))
			defer source.Close()
			u := newUpstreamClient(time.Second, time.Second)
			if got := u.probeUsagePageSize(context.Background(), source.URL, "api_key", "fixture", tc.bytes); got != tc.want {
				t.Fatalf("verified width = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestUsageDayWidePageRejectsInvalidFacts(t *testing.T) {
	day := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	row := func(id int64, at time.Time) map[string]any {
		return fakesub2api.UsageRow(id, at.Format(time.RFC3339Nano))
	}
	for _, tc := range []struct {
		name, reason string
		items        []map[string]any
	}{
		{"short", "INVALID_RESPONSE", []map[string]any{row(1, day)}},
		{"another UTC day", "INVALID_RESPONSE", []map[string]any{row(1, day), row(2, day.AddDate(0, 0, 1))}},
		{"duplicate ID", "PAGINATION_CHANGED", []map[string]any{row(1, day), row(1, day)}},
		{"unordered ID", "PAGINATION_CHANGED", []map[string]any{row(2, day), row(1, day)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				respond(w, map[string]any{"items": tc.items, "total": 2, "page": 1, "page_size": 1000})
			}))
			defer source.Close()
			s := &Service{upstream: newUpstreamClient(time.Second, time.Second)}
			cfg := storedConfig{Configuration: Configuration{BaseURL: source.URL}}
			got, check := s.usageDayPage(context.Background(), cfg, "api_key", "fixture", "1", day.Format(weeklyDate), 1, 1000, "asc")
			if check.Reason != tc.reason || check.bodyTooLarge || check.pageSizeMismatch || len(got.facts) != 0 {
				t.Fatal("invalid facts became accepted or triggered a width change", check, got)
			}
		})
	}
}
