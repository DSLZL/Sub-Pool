package connection

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sub-pool/backend/internal/auth"
)

func TestMonitoringStrictBoundaryAndProcessOnlyHealth(t *testing.T) {
	boundary, err := auth.NewHandler(auth.New(nil), "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	h := &MonitoringHandler{Boundary: boundary}
	for _, test := range []struct {
		path, body string
		status     int
	}{
		{"collect", `{"source_id":"AAAAAAAAAAAAAAAAAAAAAA","connection_revision":"1","account_ids":[]}`, 400},
		{"config/update", `{"revision":"1","enabled":true}`, 400},
	} {
		w := serveJSON(t, h, http.MethodPost, "http://127.0.0.1:3000/api/v1/monitoring/"+test.path, test.body, jsonTestOptions{origin: "http://127.0.0.1:3000"})
		if w.Code != test.status {
			t.Fatalf("unsafe monitoring boundary %s: %d %s", test.path, w.Code, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	ProcessHealth(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/health", nil))
	if w.Code != 200 || w.Body.String() != `{"status":"ok","scope":"process"}` || strings.Contains(w.Body.String(), "database") {
		t.Fatal("public health claimed business/database health")
	}
}
