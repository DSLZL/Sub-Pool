package connection

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"sub-pool/backend/internal/auth"
)

func TestWalletStrictHTTPAndNoFinancialOverrides(t *testing.T) {
	f := newWalletFixture(t, true)
	boundary, err := auth.NewHandler(f.s.auth, "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	h := &WalletsHandler{Service: f.s, Boundary: boundary}
	expected, _ := json.Marshal(walletExpected(f.p, f.c, "0"))
	get := `{"participant_id":"` + f.p.ID + `"}`
	opts := jsonTestOptions{origin: "http://127.0.0.1:3000", cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: f.token}}
	for _, c := range []struct {
		path, body string
		status     int
	}{
		{"get", get, 200},
		{"breakdown", strings.TrimSuffix(get, "}") + `,"after":"","limit":10}`, 200},
		{"breakdown", strings.TrimSuffix(get, "}") + `,"after":"","limit":10,"all_data":true}`, 400},
		{"apply", `{}`, 404},
		{"get", `{"participant_id":1}`, 400},
		{"refresh", strings.TrimSuffix(string(expected), "}") + `,"complete":true}`, 400},
		{"refresh", strings.TrimSuffix(string(expected), "}") + `,"target":"0"}`, 400},
		{"list", `{"after":"","limit":101}`, 400},
	} {
		w := serveJSON(t, h, http.MethodPost, "http://127.0.0.1:3000/api/v1/wallets/"+c.path, c.body, opts)
		if w.Code != c.status {
			t.Fatalf("%s: %d expected %d: %s", c.path, w.Code, c.status, w.Body.String())
		}
	}
}
