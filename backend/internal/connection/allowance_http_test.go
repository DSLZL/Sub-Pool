package connection

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"testing"

	"sub-pool/backend/internal/auth"
)

func TestAllowanceHTTP(t *testing.T) {
	s, _, token := setup(t)
	ctx := context.Background()
	_, err := s.auth.CreateUser(ctx, token, auth.UserCreate{Username: "allowance-reader", Password: "ReaderPassword123", Enabled: true,
		Grants: auth.Grants{Features: []string{}, AccountIDs: []string{}, ParticipantIDs: []string{}}})
	if err != nil {
		t.Fatal(err)
	}
	_, reader, err := s.auth.Login(ctx, "allowance-reader", "ReaderPassword123", netip.MustParseAddr("127.0.0.2"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.planAllowance(ctx, reader, allowanceConfirm{}, true); !errors.Is(err, auth.ErrForbidden) {
		t.Fatal(err)
	}
	key, err := s.auth.IssueAPIKey(ctx, token, "allowance test", "management")
	if err != nil {
		t.Fatal(err)
	}
	boundary, err := auth.NewHandler(s.auth, "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	h := &TemporaryHandler{Service: s, Boundary: boundary}
	opts := jsonTestOptions{origin: "http://127.0.0.1:3000", cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: token}}
	for _, action := range []string{"start", "stop", "exit", "rights/apply", "status"} {
		w := serveJSON(t, h, http.MethodPost, "http://127.0.0.1:3000/api/v1/temporary/"+action, `{}`, opts)
		if w.Code != http.StatusNotFound {
			t.Fatal(action, w.Code)
		}
	}
	for action, body := range map[string]string{"get": `{"id":"a"}`, "history": `{"after":"","limit":10}`, "reserve": `{"id":"a"}`, "configure": `{"id":"a","revision":"1","percent":25}`,
		"preview": `{"input":{}}`, "create": `{"input":{},"id":"a","basis":"a","accept":true,"risk":true,"transfer":false}`, "end": `{"id":"a","revision":"1"}`, "renew": `{"id":"a","revision":"1","until":"2027-01-02T01:00:00Z"}`} {
		url := "http://127.0.0.1:3000" + allowancePrefix + action
		for _, authOpts := range []jsonTestOptions{{authorization: "Bearer " + key.Secret, remoteAddr: "127.0.0.1:5000"}, {origin: opts.origin, cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: reader}}} {
			w := serveJSON(t, h, http.MethodPost, url, body, authOpts)
			if w.Code != 403 {
				t.Fatal("non-admin", action, w.Code, w.Body.String())
			}
		}
		if action == "history" {
			w := serveJSON(t, h, http.MethodPost, url, body, opts)
			if w.Code != 200 {
				t.Fatal(w.Body.String())
			}
		}
	}
}
