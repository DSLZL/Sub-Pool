package connection

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"sub-pool/backend/internal/auth"
)

func TestPricingHTTPUsesCurrentAdminStrictReadsAndRejectsIncompleteMutationInputs(t *testing.T) {
	s, _, token := setup(t)
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method == http.MethodGet && r.URL.RequestURI() == keyRunModePath {
			respond(w, map[string][]string{"models": {"gpt-5"}})
			return
		}
		if r.Method != "GET" || r.URL.Path != "/api/v1/admin/groups" {
			t.Error("unexpected native request")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(pricingTestPage(pricingTestGroup)))
	}))
	defer upstream.Close()
	c := save(t, s, token, upstream.URL)
	boundary, err := auth.NewHandler(s.auth, "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	h := &PricingHandler{Service: s, Boundary: boundary}
	encoded, _ := json.Marshal(PricingGroupsInput{Revision: c.Revision, SourceID: *c.SourceID, Page: 1})
	body := string(encoded)
	opts := jsonTestOptions{origin: "http://127.0.0.1:3000", cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: token}}
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"groups", body, 200},
		{"groups", strings.Replace(body, `"page":1`, `"page":0`, 1), 400},
		{"groups", strings.Replace(body, `"page":1`, `"page":1,"can_apply":true`, 1), 400},
		{"groups", `{"revision":"1"}`, 400},
		{"group", `{"revision":"1","source_id":"x","group_id":"01","page":1}`, 400},
		{"default", `{"revision":"1","source_id":"x","model":"bad\nmodel"}`, 400},
		{"apply", body, 400},
		{"apply", `{}`, 400},
		{"retry", `{}`, 400},
		{"revert", `{}`, 400},
	} {
		before := calls.Load()
		w := serveJSON(t, h, http.MethodPost, "http://127.0.0.1:3000/api/v1/pricing/"+tc.path, tc.body, opts)
		if w.Code != tc.status {
			t.Fatalf("%s: %d expected %d: %s", tc.path, w.Code, tc.status, w.Body.String())
		}
		if tc.status != 200 && calls.Load() != before {
			t.Fatal("invalid or undeclared request contacted upstream", tc.path)
		}
	}
}
