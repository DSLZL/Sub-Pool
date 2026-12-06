package connection

import (
	"net/http"
	"testing"

	"sub-pool/backend/internal/auth"
)

func TestTemporaryHTTPRejectsEnablingOverridesAndUndeclaredMutations(t *testing.T) {
	f := newWalletFixture(t, true)
	boundary, err := auth.NewHandler(f.s.auth, "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	h := &TemporaryHandler{Service: f.s, Boundary: boundary}
	opts := jsonTestOptions{origin: "http://127.0.0.1:3000", cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: f.token}}
	for _, c := range []struct {
		path, body string
		status     int
	}{
		{"start", `{}`, 404},
		{"history", `{"after":"","limit":1}`, 200},
		{"history", `{"after":"","limit":0}`, 400},
		{"history", `{"after":"","limit":1,"complete":true}`, 400},
	} {
		w := serveJSON(t, h, http.MethodPost, "http://127.0.0.1:3000/api/v1/temporary/"+c.path, c.body, opts)
		if w.Code != c.status {
			t.Fatalf("%s: %d expected %d: %s", c.path, w.Code, c.status, w.Body.String())
		}
	}
}
