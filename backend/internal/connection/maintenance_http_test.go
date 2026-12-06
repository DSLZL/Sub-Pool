package connection

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sub-pool/backend/internal/auth"
)

func TestMaintenanceStrictSessionHTTPAndExplicitPlanConfirmation(t *testing.T) {
	s, db, token, c, calls := maintenanceFixture(t)
	a := passiveManaged(t, s, token, c, 1)
	fact := collectObservation(t, s, db, token, c, a)
	boundary, err := auth.NewHandler(s.auth, "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	handler := &MaintenanceHandler{Service: s, Boundary: boundary}
	opts := jsonTestOptions{origin: "http://127.0.0.1:3000", cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: token}}
	invoke := func(path, body string) *httptest.ResponseRecorder {
		return serveJSON(t, handler, http.MethodPost, "http://127.0.0.1:3000/api/v1/maintenance/"+path, body, opts)
	}
	in, _ := json.Marshal(maintenanceInputFor(a, fact, fact))
	before := calls.Load()
	for _, test := range []struct {
		name, path, body string
		status           int
	}{
		{"unknown route", "repair-upstream", `{}`, 404},
		{"extra financial field", "preflight", strings.TrimSuffix(string(in), "}") + `,"wallet_target":"100"}`, 400},
		{"missing acknowledgement", "apply", `{"id":"1","basis":"` + strings.Repeat("a", 64) + `"}`, 400},
		{"false acknowledgement", "apply", `{"id":"1","basis":"` + strings.Repeat("a", 64) + `","confirmation":false}`, 400},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := invoke(test.path, test.body)
			if w.Code != test.status {
				t.Fatalf("strict boundary status %d, want %d: %s", w.Code, test.status, w.Body.String())
			}
		})
	}
	w := invoke("preflight", string(in))
	var p MaintenancePlan
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.State != "ready" || p.ResultID != nil {
		t.Fatal("native HTTP preflight failed", w.Code, w.Body.String())
	}
	confirmation := `{"id":"` + p.ID + `","basis":"` + p.Basis.Fingerprint + `","confirmation":true}`
	w = invoke("apply", confirmation)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.State != "queued" || p.ResultID != nil {
		t.Fatal("HTTP acknowledgement was not a pending receipt", w.Code, w.Body.String())
	}
	processMaintenanceForTest(t, s)
	w = invoke("plan", `{"id":"`+p.ID+`"}`)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.State != "applied" || p.ResultID == nil {
		t.Fatal("HTTP read did not return the persisted result", w.Code, w.Body.String())
	}
	if calls.Load() != before {
		t.Fatal("maintenance HTTP contacted upstream")
	}
	if _, err := s.GetMaintenancePlan(context.Background(), token, "9223372036854775807"); err != auth.ErrNotFound {
		t.Fatal("absent plan did not return the declared failure", err)
	}
}
