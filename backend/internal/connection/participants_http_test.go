package connection

import (
	"net/http"
	"strings"
	"testing"

	"sub-pool/backend/internal/auth"
)

func TestParticipantHTTPUsesExistingStrictCurrentBoundary(t *testing.T) {
	s, _, token := setup(t)
	boundary, err := auth.NewHandler(s.auth, "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	handler := &ParticipantsHandler{Service: s, Boundary: boundary}
	valid := `{"after":"","search":"","limit":100}`
	usage := `{"capture_ids":["1"],"participant_id":"","model":"","api_key_id":"","grain":"day","after":"0","limit":100}`
	window := strings.TrimSuffix(usage, "}") + `,"start_at":"2026-11-01T00:00:00Z","end_at":"2026-11-02T00:00:00Z"}`
	opts := jsonTestOptions{origin: "http://127.0.0.1:3000", cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: token}}
	for _, tc := range []struct {
		action, body string
		status       int
	}{
		{"list", `{"after":"","limit":100}`, 400},
		{"list", valid, 200},
		{"usage/view", `{"capture_ids":[],"participant_id":"","model":"","api_key_id":"","grain":"day","after":"0","limit":100}`, 400},
		{"usage/view", `{"capture_ids":["1","1"],"participant_id":"","model":"","api_key_id":"","grain":"day","after":"0","limit":100}`, 400},
		{"usage/view", `{"capture_ids":["1"],"participant_id":"","model":"","api_key_id":"","grain":"day","after":"1.bad","limit":100}`, 400},
		{"usage/view", window, 400},
		{"usage/window", usage, 400},
		{"usage/window", window, 404},
		{"usage/history", usage, 400},
		{"usage/history", window, 404},
		{"usage/history", strings.Replace(window, `"grain":"day"`, `"grain":"month"`, 1), 404},
		{"usage/history", strings.Replace(window, `"grain":"day"`, `"grain":"hour"`, 1), 400},
		{"usage/history", strings.Replace(window, `"limit":100`, `"limit":100,"history":true`, 1), 400},
		{"usage/history", strings.Replace(window, "2026-11-02", "2027-11-03", 1), 400},
		{"usage/window", strings.Replace(window, `"2026-11-01T00:00:00Z"`, `""`, 1), 400},
		{"usage/window", strings.Replace(window, "2026-11-01", "2026-11-03", 1), 400},
		{"usage/window", strings.Replace(window, "2026-11-02", "2026-12-04", 1), 400},
		{"usage/window", strings.Replace(window, "T00:00:00Z", "T00:00:00+00:00", 1), 400},
		{"create", `{"role":"admin"}`, 400},
		{"update", `{"id":"","revision":"","source_id":"AAAAAAAAAAAAAAAAAAAAAA","connection_revision":"1","upstream_id":"21","name":"Member","contact":"","notes":"","enabled":true}`, 400},
		{"exit", `{"id":"AAAAAAAAAAAAAAAAAAAAAA","revision":"1","confirmation":"Member","confirmed":true}`, 400},
		{"exit", `{"id":"AAAAAAAAAAAAAAAAAAAAAA","revision":"1","confirmation":"Member"}`, 404},
		{"exit-result", `{"id":"AAAAAAAAAAAAAAAAAAAAAA","revision":"1"}`, 404},
	} {
		w := serveJSON(t, handler, http.MethodPost, "/api/v1/participants/"+tc.action, tc.body, opts)
		if w.Code != tc.status {
			t.Fatalf("%s: %d want %d; %s", tc.action, w.Code, tc.status, w.Body.String())
		}
	}
}
