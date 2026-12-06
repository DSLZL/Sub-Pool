package connection

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
)

func TestObservationStrictHTTPBoundaryAndCurrentAuthority(t *testing.T) {
	s, db, token, c, calls := observationFixture(t)
	ctx := context.Background()
	a := passiveManaged(t, s, token, c, 1)
	item := collectObservation(t, s, db, token, c, a)
	boundary, err := auth.NewHandler(s.auth, "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	h := &ObservationsHandler{Service: s, Boundary: boundary}
	request := func(path, body, session string) *httptest.ResponseRecorder {
		opts := jsonTestOptions{origin: "http://127.0.0.1:3000", cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: session}}
		return serveJSON(t, h, http.MethodPost, "http://127.0.0.1:3000/api/v1/observations/"+path, body, opts)
	}
	queryJSON, _ := json.Marshal(observationQuery())
	dailyJSON, _ := json.Marshal(dailyFixtureQuery(t, db, a.ID, item.Snapshot.ReceivedAt.Add(-time.Second).Format(time.RFC3339Nano), item.Snapshot.ReceivedAt.Add(time.Second).Format(time.RFC3339Nano)))
	for _, test := range []struct {
		name, path, body string
		status           int
	}{
		{"list", "list", string(queryJSON), 200},
		{"list-usage", "list-usage", string(queryJSON), 200},
		{"list-usage-extra", "list-usage", strings.TrimSuffix(string(queryJSON), "}") + `,"complete":true}`, 400},
		{"state", "state", `{"account_id":"` + a.ID + `"}`, 200},
		{"estimate-link", "estimate-link", `{"id":"` + item.ID + `"}`, 200},
		{"estimate-link-extra", "estimate-link", `{"id":"` + item.ID + `","account_id":"` + a.ID + `"}`, 400},
		{"usage-evidence", "usage-evidence", `{"id":"` + item.ID + `"}`, 200},
		{"usage-evidence-extra", "usage-evidence", `{"id":"` + item.ID + `","account_id":"` + a.ID + `"}`, 400},
		{"daily-history", "daily-history", string(dailyJSON), 200},
		{"daily-history-extra", "daily-history", strings.TrimSuffix(string(dailyJSON), "}") + `,"complete":true}`, 400},
		{"daily-history-range", "daily-history", `{"account_id":"` + a.ID + `","start_at":"2026-11-01T00:00:00Z","end_at":"2026-12-03T00:00:00Z","settings_revision":"1"}`, 400},
		{"unknown-route", "destroy", `{}`, 404},
		{"number-id", "get", `{"id":1}`, 400},
		{"unknown-field", "get", `{"id":"1","all":true}`, 400},
		{"missing-bool", "review", `{"account_id":"` + a.ID + `","revision":"1","observation_id":"1","reason":"test"}`, 400},
		{"recommendation-link", "recommendation-link", `{"id":"` + item.ID + `"}`, 200},
		{"recommendation-link-extra", "recommendation-link", `{"id":"` + item.ID + `","target":"0"}`, 400},
		{"recommendation-link-invalid", "recommendation-link", `{"id":"01"}`, 400},
		{"empty-start-cannot-revoke", "start", `{"account_id":"` + a.ID + `","revision":"1","start_observation_id":"","end_observation_id":"","window_kind":"","reason":"test"}`, 400},
		{"revoke-cannot-set", "revoke", `{"account_id":"` + a.ID + `","revision":"1","start_observation_id":"1","reason":"test"}`, 400},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := request(test.path, test.body, token)
			if w.Code != test.status {
				t.Fatalf("boundary status %d, want %d: %s", w.Code, test.status, w.Body.String())
			}
		})
	}
	for _, mutate := range []func(*ObservationQuery){
		func(q *ObservationQuery) { q.StartAt = "2026-11-01T00:00:00+00:00" },
		func(q *ObservationQuery) { q.StartAt = "2026-11-01T00:00:00,1Z" },
		func(q *ObservationQuery) { q.StartAt = "2026-11-01T00:00:00.1234567890Z" },
		func(q *ObservationQuery) { q.StartAt = "1969-12-31T00:00:00Z" },
		func(q *ObservationQuery) { q.EndAt = "9999-01-01T00:00:00Z" },
		func(q *ObservationQuery) { q.EndAt = q.StartAt },
		func(q *ObservationQuery) { q.SourceMode = "guess" },
		func(q *ObservationQuery) { q.Validity = "deleted" },
		func(q *ObservationQuery) { q.Limit = 0 },
		func(q *ObservationQuery) { q.After = "01" },
	} {
		query := observationQuery()
		mutate(&query)
		body, _ := json.Marshal(query)
		if w := request("list", string(body), token); w.Code != 400 {
			t.Fatal("invalid query accepted", string(body), w.Code, w.Body.String())
		}
	}
	_, err = s.auth.CreateUser(ctx, token, auth.UserCreate{Username: "observer", Password: "ReaderPassword123", Enabled: true, Grants: auth.Grants{Features: []string{"observations"}, AccountIDs: []string{a.ID}, ParticipantIDs: []string{}}})
	if err != nil {
		t.Fatal(err)
	}
	_, scoped, err := s.auth.Login(ctx, "observer", "ReaderPassword123", netip.MustParseAddr("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	before := calls.Load()
	if w := request("estimate-link", `{"id":"`+item.ID+`"}`, scoped); w.Code != 403 {
		t.Fatal("observation grant exposed estimate reference", w.Code, w.Body.String())
	}
	reviewJSON, _ := json.Marshal(ObservationReviewInput{AccountID: a.ID, Revision: "1", ObservationID: item.ID, Excluded: true, Reason: "Local review"})
	if w := request("review", string(reviewJSON), scoped); w.Code != 403 {
		t.Fatal("ordinary observation reader acquired mutation authority", w.Code, w.Body.String())
	}
	if w := request("get", `{"id":"`+item.ID+`"}`, scoped); w.Code != 200 {
		t.Fatal("observation-only reader required unrelated feature grants", w.Code, w.Body.String())
	}
	if err = s.auth.Logout(ctx, scoped); err != nil {
		t.Fatal(err)
	}
	if w := request("get", `{"id":"`+item.ID+`"}`, scoped); w.Code != 401 || calls.Load() != before {
		t.Fatal("revoked read or local-only boundary failed", w.Code, w.Body.String())
	}
}

func TestObservationPeriodRejectsMissingOrMismatchedNativeEvidence(t *testing.T) {
	at := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	later, reset := at.Add(time.Minute), at.Add(time.Hour)
	duration, percent := "10800", "0"
	first := ObservationRecord{ID: "1", AccountID: "account", Snapshot: QuotaSnapshot{SourceID: "source", SourceMode: "passive", SourceAt: &at, ReceivedAt: at.Add(time.Second), Windows: []QuotaWindow{{Kind: "short", DurationSeconds: &duration, UsedPercent: &percent, ResetAt: &reset}}}}
	last := ObservationRecord{ID: "2", AccountID: "account", Snapshot: QuotaSnapshot{SourceID: "source", SourceMode: "passive", SourceAt: &later, ReceivedAt: later.Add(time.Second), Windows: []QuotaWindow{{Kind: "short", DurationSeconds: &duration, UsedPercent: &percent, ResetAt: &reset}}}}
	if period := observationPeriod(first, last, "short"); period == nil || period.DurationSeconds != "10800" {
		t.Fatal("complete native period rejected")
	}
	preciseSource := at.Add(499 * time.Nanosecond)
	if got := ceilMicrosecond(preciseSource); !got.Equal(at.Add(time.Microsecond)) || got.Before(preciseSource) || !ceilMicrosecond(at).Equal(at) {
		t.Fatal("database receipt quantization moved a received native source into the future", got)
	}
	for name, mutate := range map[string]func(*ObservationRecord){
		"same-id":                   func(item *ObservationRecord) { item.ID = first.ID },
		"account":                   func(item *ObservationRecord) { item.AccountID = "other" },
		"source":                    func(item *ObservationRecord) { item.Snapshot.SourceID = "other" },
		"mode":                      func(item *ObservationRecord) { item.Snapshot.SourceMode = "active" },
		"missing-source-time":       func(item *ObservationRecord) { item.Snapshot.SourceAt = nil },
		"non-advancing-source-time": func(item *ObservationRecord) { item.Snapshot.SourceAt = &at },
		"future-source-time":        func(item *ObservationRecord) { item.Snapshot.ReceivedAt = at },
		"missing-reset":             func(item *ObservationRecord) { item.Snapshot.Windows[0].ResetAt = nil },
		"different-reset": func(item *ObservationRecord) {
			value := reset.Add(time.Second)
			item.Snapshot.Windows[0].ResetAt = &value
		},
		"missing-duration":   func(item *ObservationRecord) { item.Snapshot.Windows[0].DurationSeconds = nil },
		"different-duration": func(item *ObservationRecord) { value := "18000"; item.Snapshot.Windows[0].DurationSeconds = &value },
		"missing-percent":    func(item *ObservationRecord) { item.Snapshot.Windows[0].UsedPercent = nil },
		"outside-period": func(item *ObservationRecord) {
			value := reset.Add(time.Second)
			item.Snapshot.SourceAt = &value
			item.Snapshot.ReceivedAt = value.Add(time.Second)
		},
	} {
		t.Run(name, func(t *testing.T) {
			body, _ := json.Marshal(last)
			var changed ObservationRecord
			if err := json.Unmarshal(body, &changed); err != nil {
				t.Fatal(err)
			}
			mutate(&changed)
			if observationPeriod(first, changed, "short") != nil {
				t.Fatal("incomplete or incompatible native evidence invented a period")
			}
		})
	}
}
