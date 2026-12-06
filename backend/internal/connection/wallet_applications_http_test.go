package connection

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"sub-pool/backend/internal/auth"
)

func TestWalletApplicationStrictHTTPRejectsFinancialOverrides(t *testing.T) {
	f := newWalletFixture(t, true)
	boundary, err := auth.NewHandler(f.s.auth, "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	h := &WalletApplicationsHandler{Service: f.s, Boundary: boundary}
	input, _ := json.Marshal(applicationInput(f, 1))
	list := `{"participant_id":"","start_at":"","end_at":"","after":"0","limit":100}`
	opts := jsonTestOptions{origin: "http://127.0.0.1:3000", cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: f.token}}
	for _, c := range []struct {
		path, body string
		status     int
	}{
		{"request", string(input), 200},
		{"list", list, 200},
		{"automation/history", `{"after":"0","limit":25}`, 200},
		{"simulate", `{}`, 404},
		{"reconcile", `{}`, 400},
		{"request", strings.TrimSuffix(string(input), "}") + `,"target":"0"}`, 400},
		{"request", strings.TrimSuffix(string(input), "}") + `,"confirmed":true}`, 400},
		{"request", strings.TrimSuffix(string(input), "}") + `,"complete":true}`, 400},
		{"list", strings.Replace(list, `"limit":100`, `"limit":101`, 1), 400},
	} {
		w := serveJSON(t, h, http.MethodPost, "http://127.0.0.1:3000/api/v1/wallet-applications/"+c.path, c.body, opts)
		if w.Code != c.status {
			t.Fatalf("%s: %d expected %d: %s", c.path, w.Code, c.status, w.Body.String())
		}
	}
}
