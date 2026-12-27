package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/fakesub2api"
)

func TestManualUsageDayContinuesAfterLogoutOrExpiry(t *testing.T) {
	for _, endSession := range []string{"logout", "expiry"} {
		t.Run(endSession, func(t *testing.T) {
			s, pool, token := setup(t)
			ctx := context.Background()
			day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
			upstream := httptest.NewServer(fakesub2api.New(fakesub2api.Options{At: day.Add(time.Hour), UsageRows: 900, UsageSpacing: time.Second}))
			defer upstream.Close()
			c := save(t, s, token, upstream.URL)
			a := adoptManaged(t, s, token, c, 1, "Queued day")
			input := UsageCaptureInput{AccountReadInput: readInput(a, c), StartAt: day.Format(time.RFC3339), EndAt: day.AddDate(0, 0, 1).Format(time.RFC3339)}
			body, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			const origin = "http://127.0.0.1:3000"
			boundary, err := auth.NewHandler(s.auth, origin, true)
			if err != nil {
				t.Fatal(err)
			}
			usage := &UsageHandler{Service: s, Boundary: boundary}
			call := func(handler http.Handler, path string, body []byte, status int) {
				t.Helper()
				r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
				r.Header.Set("Origin", origin)
				r.Header.Set("Content-Type", "application/json")
				r.AddCookie(&http.Cookie{Name: "sub_pool_dev_session", Value: token})
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != status {
					t.Fatalf("%s returned %d, want %d: %s", path, w.Code, status, w.Body)
				}
			}
			call(usage, "/api/v1/usage/days/queue", body, http.StatusOK)
			conn, err := pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Release()
			if did, err := s.processUsageDay(ctx, conn); err != nil || !did {
				t.Fatal("first batch did not run", did, err)
			}
			var state string
			if err = conn.QueryRow(ctx, `SELECT state FROM usage_day_jobs WHERE account_id=$1`, a.ID).Scan(&state); err != nil || state != "collecting" {
				t.Fatal("expected an incomplete first batch", state, err)
			}
			if endSession == "logout" {
				call(boundary, "/api/v1/auth/logout", []byte(`{}`), http.StatusOK)
			} else {
				exec(t, pool, `UPDATE auth_sessions SET created_at=clock_timestamp()-interval '1 hour',idle_expires_at=clock_timestamp()-interval '1 second'`)
			}
			call(usage, "/api/v1/usage/days/queue", body, http.StatusUnauthorized)
			for range 4 {
				if did, err := s.processUsageDay(ctx, conn); err != nil || !did {
					t.Fatal("queued work could not continue", did, err)
				}
				if err = conn.QueryRow(ctx, `SELECT state FROM usage_day_jobs WHERE account_id=$1`, a.ID).Scan(&state); err != nil {
					t.Fatal(err)
				}
				if state == "complete" {
					break
				}
			}
			var facts int
			err = conn.QueryRow(ctx, `SELECT count(*) FROM usage_day_jobs j
				JOIN usage_captures c ON c.id=j.published_capture_id AND c.snapshot->>'source_id'=j.source_id AND c.account_id=j.account_id AND NOT c.staging
				JOIN usage_capture_facts f ON f.capture_id=c.id WHERE j.account_id=$1 AND j.source_id=$2 AND j.day=$3::date`, a.ID, *c.SourceID, day.Format(weeklyDate)).Scan(&facts)
			if err != nil || state != "complete" || facts != 900 {
				t.Fatal("published day disagrees with the queued fixture", state, facts, err)
			}
		})
	}
}

func TestUsageDayResumesAndPublishesFiftyThousandFacts(t *testing.T) {
	testUsageDayResumesAndPublishes(t, 50000, time.Second)
}

func TestUsageDayResumesBeyondPreviousEstimatorLimit(t *testing.T) {
	testUsageDayResumesAndPublishes(t, 100001, 500*time.Millisecond)
}

func testUsageDayResumesAndPublishes(t *testing.T, count int, spacing time.Duration) {
	t.Helper()
	if testing.Short() {
		t.Skip("large usage pagination and recovery fixture")
	}
	s, pool, token := setup(t)
	ctx := context.Background()
	leader, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer leader.Release()
	now := time.Now().UTC()
	day := now.Truncate(24*time.Hour).AddDate(0, 0, -1)
	fixture := fakesub2api.New(fakesub2api.Options{At: day.Add(time.Hour), UsageRows: count, UsageSpacing: spacing})
	var fault, requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/admin/usage" {
			requests.Add(1)
			if r.Method != http.MethodGet {
				t.Error("usage collector attempted a native write")
				http.Error(w, "method", http.StatusMethodNotAllowed)
				return
			}
			switch fault.Load() {
			case 502:
				http.Error(w, "disconnected", http.StatusBadGateway)
				return
			case 429:
				w.Header().Set("Retry-After", "3")
				http.Error(w, "rate limited", http.StatusTooManyRequests)
				return
			}
		}
		fixture.ServeHTTP(w, r)
	}))
	defer upstream.Close()
	c := save(t, s, token, upstream.URL)
	a := adoptManaged(t, s, token, c, 1, "Recorded day")
	input := UsageCaptureInput{
		AccountReadInput: readInput(a, c), StartAt: day.Format(time.RFC3339), EndAt: day.AddDate(0, 0, 1).Format(time.RFC3339),
	}
	initial, err := s.QueueUsageDays(ctx, token, input)
	if err != nil || len(initial.Days) != 1 || initial.Days[0].State != "queued" {
		t.Fatalf("queue: %+v %v", initial, err)
	}
	status := func() UsageDay {
		t.Helper()
		result, err := s.UsageDayStatus(ctx, token, input)
		if err != nil || len(result.Days) != 1 {
			t.Fatalf("status: %+v %v", result, err)
		}
		return result.Days[0]
	}
	process := func() {
		t.Helper()
		if did, err := s.processUsageDay(ctx, leader); !did || err != nil {
			t.Fatalf("worker did not advance: %v %v, %+v", did, err, status())
		}
	}
	process()
	first := status()
	if first.Records != "800" || first.State != "collecting" {
		t.Fatalf("unexpected first checkpoint: %+v", first)
	}
	retained, err := s.ListUsageCaptures(ctx, token, a.ID, "0", 100)
	if err != nil || len(retained.Captures) != 0 {
		t.Fatalf("working capture leaked into legacy history: %+v %v", retained, err)
	}
	fault.Store(502)
	process()
	if row := status(); row.State != "waiting" || row.Records != first.Records {
		t.Fatalf("network error lost the checkpoint: %+v", row)
	}
	makeDue := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE usage_day_jobs SET retry_at=now() WHERE account_id=$1`, a.ID); err != nil {
			t.Fatal(err)
		}
	}
	makeDue()
	fault.Store(429)
	process()
	limited := status()
	if limited.Reason != "RATE_LIMITED" || limited.Records != first.Records || limited.NextAttempt == nil || !limited.NextAttempt.After(time.Now()) {
		t.Fatalf("Retry-After was not retained: %+v", limited)
	}
	if did, err := s.processUsageDay(ctx, leader); did || err != nil {
		t.Fatalf("waiting job dispatched early: %v %v", did, err)
	}
	fault.Store(0)
	makeDue()
	for i := 0; i < 150 && status().State != "complete"; i++ {
		process()
	}
	final, expected := status(), strconv.Itoa(count)
	if final.State != "complete" || final.Records != expected || final.Total == nil || *final.Total != expected || final.CompletedAt == nil {
		t.Fatalf("day incomplete: %+v", final)
	}
	pages := (count + usagePageSize - 1) / usagePageSize
	t.Logf("%d facts, %d native usage requests across pagination, retry and verification", count, requests.Load())
	if int(requests.Load()) > pages+pages/4+20 {
		t.Fatalf("a healthy scan repeated the full day: %d requests for %d facts", requests.Load(), count)
	}
	retained, err = s.ListUsageCaptures(ctx, token, a.ID, "0", 100)
	if err != nil || len(retained.Captures) != 1 || retained.Captures[0].Complete || retained.Captures[0].SettlementEligible {
		t.Fatalf("published capture or financial gate: %+v %v", retained, err)
	}
	var facts, attributions int
	err = pool.QueryRow(ctx, `SELECT count(*),count(a.upstream_id)
		FROM usage_capture_facts f LEFT JOIN usage_attributions a USING(capture_id,upstream_id)
		WHERE f.capture_id=$1`, retained.Captures[0].ID).Scan(&facts, &attributions)
	if err != nil || facts != count || attributions != facts {
		t.Fatalf("durable usage and attribution counts: %d %d %v", facts, attributions, err)
	}
	query := RecordedUsageQuery{AccountIDs: []string{a.ID}, AttributedUsageQuery: AttributedUsageQuery{
		After: "0", Limit: 100, Grain: "day", StartAt: input.StartAt, EndAt: input.EndAt,
	}}
	view, err := s.GetRecordedUsage(ctx, token, query)
	if err != nil || view.View == nil || view.View.Summary.RequestCount != expected || len(view.View.Records) != 100 || view.View.NextAfter == nil ||
		view.View.Summary.Metrics["total_cost"] == nil || *view.View.Summary.Metrics["total_cost"] != usageDecimal(big.NewRat(int64(count), 10)) ||
		view.View.Summary.Metrics["actual_cost"] == nil || *view.View.Summary.Metrics["actual_cost"] != usageDecimal(big.NewRat(int64(count), 5)) || view.View.SettlementEligible {
		t.Fatalf("server summary or first page disagrees with the fixture: %+v %v", view.View, err)
	}
	query.After, query.Basis = *view.View.NextAfter, view.Basis
	next, err := s.GetRecordedUsage(ctx, token, query)
	if err != nil || next.View == nil || len(next.View.Records) != 100 || next.View.Records[0].Fact.ID != "101" || next.Basis != view.Basis {
		t.Fatalf("read-back cursor failed: %+v %v", next, err)
	}

	captureID := retained.Captures[0].ID
	exec(t, pool, `DELETE FROM usage_fact_projections WHERE capture_id=$1 AND upstream_id<=1100`, captureID)
	exec(t, pool, `DELETE FROM usage_projection_progress WHERE capture_id=$1`, captureID)
	runProjectionStep := func(step func(context.Context, pgx.Tx) (bool, error)) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if worked, err := step(ctx, tx); err != nil || !worked {
			t.Fatal("usage projection job did not advance", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	runProjectionStep(backfillUsageProjection)
	var after int64
	var complete bool
	progress := func() {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT after_id,complete FROM usage_projection_progress WHERE capture_id=$1`, captureID).
			Scan(&after, &complete); err != nil {
			t.Fatal(err)
		}
	}
	progress()
	if after != 1000 || complete {
		t.Fatal("partial projection was published before its last batch", after, complete)
	}
	if s, err = New(pool, s.auth, bytes.Repeat([]byte{7}, 32), true); err != nil {
		t.Fatal(err)
	}
	during, err := s.GetRecordedUsage(ctx, token, query)
	if err != nil || !reflect.DeepEqual(during, next) {
		t.Fatal("partially backfilled capture changed its visible result", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if worked, err := backfillUsageProjection(ctx, tx); err != nil || !worked {
		_ = tx.Rollback(ctx)
		t.Fatal("interrupted projection batch did not advance", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	progress()
	if after != 1000 || complete {
		t.Fatal("rolled-back projection advanced the durable cursor", after, complete)
	}
	runProjectionStep(backfillUsageProjection)
	progress()
	if after != 1100 || !complete {
		t.Fatal("usage projections did not resume after service reconstruction", after, complete)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM usage_fact_projections WHERE capture_id=$1`, captureID).Scan(&facts); err != nil || facts != count {
		t.Fatal("projection marked an incomplete capture complete", facts, count, err)
	}
	runProjectionStep(buildUsageDaySummary)
	afterSummary, err := s.GetRecordedUsage(ctx, token, query)
	if err != nil || !reflect.DeepEqual(afterSummary, next) {
		t.Fatal("full-day summary changed the filtered page or totals", err)
	}
}

func TestUsageDaysRecheckChangedFactsAndScheduleOpenDay(t *testing.T) {
	s, pool, token := setup(t)
	ctx := context.Background()
	leader, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer leader.Release()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	closed, empty := today.AddDate(0, 0, -1), today.AddDate(0, 0, -2)
	firstAt := closed.Add(time.Hour)
	closedInitial := fakesub2api.New(fakesub2api.Options{At: firstAt, UsageRows: 202})
	closedChanged := fakesub2api.New(fakesub2api.Options{At: firstAt.Add(time.Nanosecond), UsageRows: 202})
	closedLate := fakesub2api.New(fakesub2api.Options{At: firstAt.Add(time.Nanosecond), UsageRows: 203})
	openAt := maxTime(today, time.Now().UTC().Add(-time.Minute))
	var changeDuringScan, appended, late atomic.Bool
	var appendAt atomic.Pointer[time.Time]
	var closedFirstPage, openCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/admin/users/22" {
			respond(w, nativeUserRow(22))
			return
		}
		if r.URL.Path == "/api/v1/admin/usage" {
			switch r.URL.Query().Get("start_date") {
			case today.Format(weeklyDate):
				openCalls.Add(1)
				q := r.URL.Query()
				size, _ := strconv.Atoi(q.Get("page_size"))
				page, _ := strconv.Atoi(q.Get("page"))
				total := 102
				if appended.Load() {
					total = 105
				}
				if late.Load() {
					total = 106
				}
				items := []map[string]any{}
				for offset := (page - 1) * size; offset < min(page*size, total); offset++ {
					id, at := offset+1, openAt
					if q.Get("sort_order") == "desc" {
						id = total - offset
					}
					if id > 102 && id <= 105 {
						at = *appendAt.Load()
					}
					items = append(items, fakesub2api.UsageRow(int64(1000+id), at.Format(time.RFC3339Nano)))
				}
				respond(w, map[string]any{"items": items, "total": total, "page": page, "page_size": size})
				return
			case closed.Format(weeklyDate):
				if late.Load() {
					closedLate.ServeHTTP(w, r)
					return
				}
				q := r.URL.Query()
				if changeDuringScan.Load() && (closedFirstPage.Load() > 1 ||
					q.Get("sort_order") == "asc" && q.Get("page") == "1" && closedFirstPage.Add(1) > 1) {
					closedChanged.ServeHTTP(w, r)
					return
				}
			}
		}
		closedInitial.ServeHTTP(w, r)
	}))
	defer upstream.Close()
	c := save(t, s, token, upstream.URL)
	a := adoptManaged(t, s, token, c, 1, "Recorded days")
	previous := createParticipant(t, s, token, c, 21, "Previous owner")
	edit := participantEdit(previous, c)
	edit.UpstreamID = "22"
	if _, err = s.SaveParticipant(ctx, token, edit); err != nil {
		t.Fatal(err)
	}
	current := createParticipant(t, s, token, c, 21, "Current owner")
	exec(t, pool, `UPDATE participant_bindings SET started_at=$1, ended_at=$2 WHERE id=$3`, closed, today, previous.Binding.ID)
	exec(t, pool, `UPDATE participant_bindings SET started_at=$1 WHERE id=$2`, today, current.Binding.ID)
	input := func(start, end time.Time) UsageCaptureInput {
		return UsageCaptureInput{AccountReadInput: readInput(a, c), StartAt: start.Format(time.RFC3339), EndAt: end.Format(time.RFC3339)}
	}
	closedInput, zeroInput, openInput := input(closed, today), input(empty, closed), input(today, today.AddDate(0, 0, 1))
	process := func(want bool) {
		t.Helper()
		if did, err := s.processUsageDay(ctx, leader); did != want || err != nil {
			t.Fatalf("worker progress: %v, want %v: %v", did, want, err)
		}
	}
	status := func(input UsageCaptureInput) UsageDay {
		t.Helper()
		result, err := s.UsageDayStatus(ctx, token, input)
		if err != nil || len(result.Days) != 1 {
			t.Fatalf("day status on %s: %+v %v", input.StartAt, result, err)
		}
		return result.Days[0]
	}
	due := func(day time.Time) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE usage_day_jobs SET retry_at=now() WHERE account_id=$1 AND day=$2`, a.ID, day); err != nil {
			t.Fatal(err)
		}
	}
	policy, err := s.GetMonitoringConfig(ctx, token)
	if err != nil || policy.UsageEnabled || policy.UsageIntervalSeconds != policy.IntervalSeconds {
		t.Fatalf("new usage policy: %+v %v", policy, err)
	}
	legacy, err := s.CaptureUsage(ctx, token, closedInput)
	if err != nil || legacy.ObservedCount != "202" || legacy.CollectionDay != "" {
		t.Fatalf("capture legacy history: %+v %v", legacy, err)
	}
	if _, err = s.QueueUsageDays(ctx, token, zeroInput); err != nil {
		t.Fatal(err)
	}
	process(true)
	zero := status(zeroInput)
	if zero.State != "complete" || zero.Total == nil || *zero.Total != "0" || zero.Records != "0" {
		t.Fatalf("verified zero day: %+v", zero)
	}
	if _, err = s.QueueUsageDays(ctx, token, closedInput); err != nil {
		t.Fatal(err)
	}
	changeDuringScan.Store(true)
	process(true)
	if day := status(closedInput); day.Reason != "PAGINATION_CHANGED" || day.Records != "0" {
		t.Fatalf("same-size edit survived verification: %+v", day)
	}
	due(closed)
	process(true)
	if day := status(closedInput); day.State != "complete" || day.Records != "202" {
		t.Fatalf("rescan failed: %+v", day)
	}
	if retained := status(zeroInput); !retained.CompletedAt.Equal(*zero.CompletedAt) {
		t.Fatalf("rescan changed another day: %+v", retained)
	}
	raw, err := s.GetUsageCapture(ctx, token, UsageQuery{ID: legacy.ID, After: "0", Limit: 1, Grain: "day"})
	if err != nil || len(raw.Records) != 1 || !raw.Records[0].CreatedAt.Equal(firstAt) {
		t.Fatalf("legacy fact was replaced: %+v %v", raw, err)
	}
	process(false)
	policy.Enabled, policy.UsageEnabled, policy.UsageIntervalSeconds = true, true, 120
	policy, err = s.UpdateMonitoringConfig(ctx, token, policy)
	if err != nil || !policy.UsageEnabled {
		t.Fatalf("enable usage scheduling: %+v %v", policy, err)
	}
	process(true)
	open := status(openInput)
	if open.State != "partial" || open.Records != "102" || open.NextAttempt == nil || open.NextAttempt.Before(time.Now().Add(110*time.Second)) {
		t.Fatalf("open-day scheduled result: %+v", open)
	}
	if result, err := s.QueueUsageDays(ctx, token, openInput); err != nil || result.Days[0].Records != "102" || !result.Days[0].NextAttempt.Equal(*open.NextAttempt) {
		t.Fatalf("manual queue did not reuse the to-be-scheduled job: %+v %v", result, err)
	}
	stamp := time.Now().UTC()
	appendAt.Store(&stamp)
	appended.Store(true)
	process(false)
	immediate := openInput
	immediate.Immediate = true
	for range 2 {
		if queued, err := s.QueueUsageDays(ctx, token, immediate); err != nil || len(queued.Days) != 1 ||
			queued.Days[0].NextAttempt == nil || queued.Days[0].NextAttempt.After(time.Now()) {
			t.Fatalf("immediate sync should reuse and wake the existing open day: %+v %v", queued, err)
		}
	}
	calls := openCalls.Load()
	process(true)
	if day := status(openInput); day.State != "partial" || day.Records != "105" {
		t.Fatalf("open day did not append: %+v", day)
	}
	if calls = openCalls.Load() - calls; calls != 4 {
		t.Fatalf("open day should share its tail and data request and recheck both boundaries: %d requests", calls)
	}
	policy.UsageIntervalSeconds = 60
	if policy, err = s.UpdateMonitoringConfig(ctx, token, policy); err != nil {
		t.Fatal(err)
	}
	due(today)
	before := time.Now()
	process(true)
	if next := status(openInput).NextAttempt; next == nil || next.Before(before.Add(50*time.Second)) || next.After(time.Now().Add(50*time.Second)) {
		t.Fatal("verified open day did not reserve time for page refresh", next)
	}
	var priorCapture string
	if err = pool.QueryRow(ctx, `SELECT work_capture_id::text FROM usage_day_jobs WHERE account_id=$1 AND day=$2`, a.ID, today).Scan(&priorCapture); err != nil {
		t.Fatal(err)
	}
	late.Store(true)
	due(today)
	process(true)
	if day := status(openInput); day.Reason != "PAGINATION_CHANGED" || day.Records != "0" {
		t.Fatalf("late row reopened verified coverage: %+v", day)
	}
	due(today)
	process(true)
	if day := status(openInput); day.State != "partial" || day.Records != "106" {
		t.Fatalf("late row was not recovered: %+v", day)
	}
	archived, err := s.GetUsageCapture(ctx, token, UsageQuery{ID: priorCapture, After: "0", Limit: 1, Grain: "day"})
	if err != nil || len(archived.Records) != 1 || archived.Capture.ObservedCount != "105" {
		t.Fatalf("late corrections replaced the previous capture: %+v %v", archived, err)
	}
	// An already scheduled current day must not mask a gap in the prior UTC day.
	exec(t, pool, `UPDATE managed_accounts SET created_at=$1 WHERE id=$2`, closed, a.ID)
	exec(t, pool, `UPDATE monitoring_config SET usage_enabled_at=$1`, closed)
	due(closed)
	process(true)
	rescanned := status(closedInput)
	if rescanned.State != "complete" || rescanned.Records != "203" || rescanned.CoveredThrough == nil || !rescanned.CoveredThrough.Equal(today) {
		t.Fatalf("missed late closed-day charge: %+v", rescanned)
	}
	due(closed)
	process(true)
	if repeated := status(closedInput); repeated.Records != "203" || !repeated.CompletedAt.Equal(*rescanned.CompletedAt) {
		t.Fatalf("unchanged probe republished or duplicated records: %+v", repeated)
	}
	query := RecordedUsageQuery{AccountIDs: []string{a.ID}, ParticipantBreakdown: "day",
		AttributedUsageQuery: AttributedUsageQuery{After: "0", Limit: 100, Grain: "day", StartAt: closedInput.StartAt, EndAt: time.Now().UTC().Format(time.RFC3339Nano)}}
	seen := map[string]bool{}
	for {
		result, err := s.GetRecordedUsage(ctx, token, query)
		if err != nil || result.View == nil || result.ParticipantBreakdown == nil || result.View.Summary.RequestCount != "309" || result.View.Assigned.RequestCount != "309" {
			t.Fatalf("late facts across bindings: %v, %d records read", err, len(seen))
		}
		counts := map[string]string{}
		for _, part := range *result.ParticipantBreakdown {
			counts[part.ParticipantID] = part.Summary.RequestCount
		}
		if len(counts) != 2 || counts[previous.ID] != "203" || counts[current.ID] != "106" {
			t.Fatalf("unexpected totals after rebinding: %v", counts)
		}
		for _, row := range result.View.Records {
			owner := previous
			if !row.Fact.CreatedAt.Before(today) {
				owner = current
			}
			if seen[row.Fact.ID] || usageValue(row.Attribution.ParticipantID) != owner.ID || usageValue(row.Attribution.BindingID) != owner.Binding.ID {
				t.Fatalf("duplicate or reassigned log %s: %+v", row.Fact.ID, row.Attribution)
			}
			seen[row.Fact.ID] = true
		}
		if result.View.NextAfter == nil {
			break
		}
		query.After, query.Basis = *result.View.NextAfter, result.Basis
	}
	if len(seen) != 309 {
		t.Fatalf("missing recorded details: %d of 309", len(seen))
	}
	policy.UsageEnabled = false
	if _, err = s.UpdateMonitoringConfig(ctx, token, policy); err != nil {
		t.Fatal(err)
	}
	due(today)
	process(false)
	if day := status(openInput); day.State != "blocked" || day.Reason != "COLLECTION_DISABLED" || day.Records != "106" {
		t.Fatalf("disabled automatic work changed its checkpoint: %+v", day)
	}
	loggedOut := input(empty.AddDate(0, 0, -1), empty)
	if _, err = s.QueueUsageDays(ctx, token, loggedOut); err != nil {
		t.Fatal(err)
	}
	if err = s.auth.Logout(ctx, token); err != nil {
		t.Fatal(err)
	}
	process(true)
	var state, reason string
	err = pool.QueryRow(ctx, `SELECT state,reason FROM usage_day_jobs WHERE account_id=$1 AND day=$2::date`, a.ID, loggedOut.StartAt[:10]).Scan(&state, &reason)
	if err != nil || state != "complete" {
		t.Fatalf("logout stopped authorized usage collection: %s %s %v", state, reason, err)
	}
	_, fresh, err := s.auth.Login(ctx, "admin", "TestPassword123", netip.MustParseAddr("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.QueueUsageDays(ctx, fresh, loggedOut); err != nil {
		t.Fatal(err)
	}
	replacement := httptest.NewServer(closedInitial)
	defer replacement.Close()
	save(t, s, fresh, replacement.URL)
	process(false)
	if _, err = s.UsageDayStatus(ctx, fresh, loggedOut); !errors.Is(err, auth.ErrConflict) {
		t.Fatalf("old source job was eligible after rebinding: %v", err)
	}
	old, err := s.GetUsageCapture(ctx, fresh, UsageQuery{ID: legacy.ID, After: "0", Limit: 1, Grain: "day"})
	if err != nil || old.Capture.SourceCurrent || old.Summary.RequestCount != "202" {
		t.Fatalf("switching sources changed retained raw history: %+v %v", old.Capture, err)
	}
}
