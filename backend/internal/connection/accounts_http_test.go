package connection

import (
	"net/http"
	"testing"

	"sub-pool/backend/internal/auth"
)

func TestManagedHTTPRejectsIdentityRebindingAndUntrustedInputs(t *testing.T) {
	s, _, token := setup(t)
	boundary, err := auth.NewHandler(s.auth, "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	handler := &AccountsHandler{Service: s, Boundary: boundary}
	valid := `{"after":"","search":"","limit":100}`
	opts := jsonTestOptions{origin: "http://127.0.0.1:3000", cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: token}}
	for _, tc := range []struct {
		action, body string
		status       int
	}{
		{"list", `{"after":"","search":"","limit":101}`, 400},
		{"update", `{"id":"AAAAAAAAAAAAAAAAAAAAAA","revision":"1","name":"Test","monitoring":false,"source_mode":"active","upstream_id":"2"}`, 400},
		{"adopt", `{"source_id":"AAAAAAAAAAAAAAAAAAAAAA","connection_revision":"1","upstream_id":"1","name":"Test","source_mode":"active"}`, 400},
		{"list", valid, 200},
	} {
		w := serveJSON(t, handler, http.MethodPost, "/api/v1/accounts/"+tc.action, tc.body, opts)
		if w.Code != tc.status {
			t.Fatalf("%s: %d, expected %d; %s", tc.action, w.Code, tc.status, w.Body.String())
		}
	}
}
