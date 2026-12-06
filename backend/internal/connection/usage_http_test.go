package connection

import (
	"net/http"
	"strings"
	"testing"

	"sub-pool/backend/internal/auth"
)

func TestUsageHTTPUsesStrictCurrentTrustBoundary(t *testing.T) {
	s, _, token := setup(t)
	boundary, err := auth.NewHandler(s.auth, "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	handler := &UsageHandler{Service: s, Boundary: boundary}
	valid := `{"account_id":"AAAAAAAAAAAAAAAAAAAAAA","after":"0","limit":100}`
	opts := jsonTestOptions{origin: "http://127.0.0.1:3000", cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: token}}
	for _, tc := range []struct {
		action, body string
		status       int
	}{
		{"captures/list", strings.Replace(valid, `"after":"0"`, `"after":"01"`, 1), 400},
		{"captures/list", strings.Replace(valid, `"limit":100`, `"limit":101`, 1), 400},
		{"captures/list", `{"account_id":"AAAAAAAAAAAAAAAAAAAAAA","limit":1}`, 400},
		{"captures/list", valid, 200},
		{"capture", `{"id":"AAAAAAAAAAAAAAAAAAAAAA","revision":"1","source_id":"AAAAAAAAAAAAAAAAAAAAAA","connection_revision":"1","start_at":"2026-11-01T00:00:00Z","end_at":"2026-12-03T00:00:00Z"}`, 400},
		{"capture", `{}`, 404},
	} {
		w := serveJSON(t, handler, http.MethodPost, "/api/v1/usage/"+tc.action, tc.body, opts)
		if w.Code != tc.status {
			t.Fatalf("%s: %d want %d; %s", tc.action, w.Code, tc.status, w.Body.String())
		}
	}
}
