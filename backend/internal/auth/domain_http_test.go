package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDomainJSONBoundary(t *testing.T) {
	const origin = "http://127.0.0.1:3000"
	const valid = `{"id":"example"}`
	h, err := NewHandler(New(nil), origin, true)
	if err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("A", 43)
	for _, tc := range []struct {
		name   string
		body   string
		change func(*http.Request)
		status int
	}{
		{"valid", valid, nil, http.StatusOK},
		{"escaped Unicode", `{"id":"\ud83d\ude00","note":"ok"}`, nil, http.StatusOK},
		{"wrong method", valid, func(r *http.Request) { r.Method = http.MethodPut }, http.StatusMethodNotAllowed},
		{"missing Origin", valid, func(r *http.Request) { r.Header.Del("Origin") }, http.StatusForbidden},
		{"foreign Origin", valid, func(r *http.Request) { r.Header.Set("Origin", "https://other.example") }, http.StatusForbidden},
		{"duplicate Origin", valid, func(r *http.Request) { r.Header.Add("Origin", origin) }, http.StatusForbidden},
		{"missing cookie", valid, func(r *http.Request) { r.Header.Del("Cookie") }, http.StatusUnauthorized},
		{"duplicate cookie", valid, func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: h.cookieName, Value: token})
		}, http.StatusUnauthorized},
		{"invalid cookie", valid, func(r *http.Request) { r.Header.Set("Cookie", h.cookieName+"=invalid") }, http.StatusUnauthorized},
		{"query", valid, func(r *http.Request) { r.URL.RawQuery = "id=other" }, http.StatusBadRequest},
		{"malformed query", valid, func(r *http.Request) { r.URL.RawQuery = "id=%GG" }, http.StatusBadRequest},
		{"bare query", valid, func(r *http.Request) { r.URL.ForceQuery = true }, http.StatusBadRequest},
		{"duplicate key", `{"id":"first","id":"second"}`, nil, http.StatusBadRequest},
		{"duplicate escaped key", `{"id":"first","\u0069d":"second"}`, nil, http.StatusBadRequest},
		{"case alias", `{"ID":"example"}`, nil, http.StatusBadRequest},
		{"required null", `{"id":null}`, nil, http.StatusBadRequest},
		{"optional null", `{"id":"example","note":null}`, nil, http.StatusBadRequest},
		{"object null", `null`, nil, http.StatusBadRequest},
		{"trailing JSON", valid + `{}`, nil, http.StatusBadRequest},
		{"missing required field", `{}`, nil, http.StatusBadRequest},
		{"unknown field", `{"id":"example","extra":true}`, nil, http.StatusBadRequest},
		{"wrong field type", `{"id":12}`, nil, http.StatusBadRequest},
		{"malformed Unicode", `{"id":"\ud800"}`, nil, http.StatusBadRequest},
		{"large body", `{"id":"` + strings.Repeat("x", 96) + `"}`, nil, http.StatusBadRequest},
		{"wrong media type", valid, func(r *http.Request) {
			r.Header.Set("Content-Type", "text/plain")
		}, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/v1/fixture", strings.NewReader(tc.body))
			r.RemoteAddr = ""
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", origin)
			r.AddCookie(&http.Cookie{Name: h.cookieName, Value: token})
			if tc.change != nil {
				tc.change(r)
			}
			w := httptest.NewRecorder()
			handled := false
			h.HandleJSON(w, r, http.MethodPost, JSONOptions{Required: []string{"id"}, Optional: []string{"note"}, Limit: 96},
				DecodeJSON(func(_ context.Context, session string, input struct {
					ID   string `json:"id"`
					Note string `json:"note"`
				}) (any, error) {
					handled = true
					if session != token || input.ID == "" {
						t.Fatal("validated input was lost")
					}
					return input, nil
				}))
			if w.Code != tc.status || handled != (tc.status == http.StatusOK) {
				t.Fatalf("status=%d handled=%t body=%s", w.Code, handled, w.Body.String())
			}
			if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" || len(w.Header().Values("Set-Cookie")) != 0 {
				t.Fatal("domain response changed cache or cookie state")
			}
			if tc.status == http.StatusMethodNotAllowed && w.Header().Get("Allow") != http.MethodPost {
				t.Fatal("missing allowed method")
			}
		})
	}
}
