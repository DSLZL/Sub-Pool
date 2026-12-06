package connection

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sub-pool/backend/internal/auth"
	"testing"
)

func TestEstimateStrictHTTPRoutesAndNoFinancialInputs(t *testing.T) {
	s, db, token, c, calls := estimateFixture(t)
	a := passiveManaged(t, s, token, c, 1)
	boundary, err := auth.NewHandler(s.auth, "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	handler := &EstimatesHandler{Service: s, Boundary: boundary}
	opts := jsonTestOptions{origin: "http://127.0.0.1:3000", cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: token}}
	invoke := func(path, body string) *httptest.ResponseRecorder {
		return serveJSON(t, handler, http.MethodPost, "http://127.0.0.1:3000/api/v1/estimates/"+path, body, opts)
	}
	current := `{"account_id":"` + a.ID + `"}`
	before := calls.Load()
	for _, c := range []struct {
		name, path, body string
		status           int
	}{
		{"unconfigured", "current", current, 200},
		{"weekly history first page", "weekly-history", strings.TrimSuffix(current, "}") + `,"before":"0"}`, 200},
		{"number id", "record", `{"id":1}`, 400},
		{"retired configuration", "configure", `{}`, 404},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := invoke(c.path, c.body)
			if w.Code != c.status {
				t.Fatalf("status %d expected %d: %s", w.Code, c.status, w.Body.String())
			}
		})
	}
	if calls.Load() != before {
		t.Fatal("local configuration sent remote write/read")
	}
	result, err := seedArchivedEstimate(context.Background(), db, a, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(context.Background(), `UPDATE estimate_results SET snapshot=snapshot || '{"private":"archive-canary"}'::jsonb WHERE id=$1`, result.ID); err != nil {
		t.Fatal(err)
	}
	if w := invoke("record", `{"id":"`+result.ID+`"}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	history := strings.TrimSuffix(current, "}") + `,"after":"0","limit":1,"window_kind":"all","period_end_at":""}`
	if w := invoke("history", history); w.Code != 200 || strings.Contains(w.Body.String(), "archive-canary") || !strings.Contains(w.Body.String(), `"id":"`+result.ID+`"`) {
		t.Fatal("archive history did not return only projected fields", w.Code, w.Body.String())
	}
}
