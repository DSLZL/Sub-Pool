package connection

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"sub-pool/backend/internal/auth"
)

func TestConnectionHTTPUsesStrictTrustBoundaryAndSafeFailures(t *testing.T) {
	s, _, token := setup(t)
	boundary, err := auth.NewHandler(s.auth, "http://127.0.0.1:3000", true)
	if err != nil {
		t.Fatal(err)
	}
	handler := &Handler{Service: s, Boundary: boundary}
	valid := `{"revision":"1","base_url":"https://target.example","credential_action":"replace","credential":"test-only-secret","confirmation":""}`
	const path = "/api/v1/connection/save"
	opts := jsonTestOptions{origin: "http://127.0.0.1:3000", cookie: &http.Cookie{Name: "sub_pool_dev_session", Value: token}}
	for _, body := range []string{
		strings.Replace(valid, `"revision":"1"`, `"revision":1`, 1),
		strings.Replace(valid, `"revision":"1"`, `"extra":true,"revision":"1"`, 1),
		valid + strings.Repeat(" ", 65537-len(valid)),
	} {
		w := serveJSON(t, handler, http.MethodPost, path, body, opts)
		if w.Code != 400 || strings.Contains(w.Body.String(), "test-only-secret") {
			t.Fatal("unsafe error for connection settings", w.Code)
		}
	}
	w := serveJSON(t, handler, http.MethodPost, path, valid, opts)
	if w.Code != 200 || strings.Contains(w.Body.String(), "test-only-secret") {
		t.Fatalf("valid save failed: %d %s", w.Code, w.Body.String())
	}
	var result SaveResult
	if err = json.Unmarshal(w.Body.Bytes(), &result); err != nil || !result.Configuration.CredentialSet {
		t.Fatal("save did not return safe persisted configuration")
	}
	if err = s.auth.Logout(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	w = serveJSON(t, handler, http.MethodPost, path, valid, opts)
	if w.Code != http.StatusUnauthorized {
		t.Fatal("revoked session retained write authority")
	}
}

func TestAddressAndCredentialValidation(t *testing.T) {
	s, _ := New(nil, nil, nil, true)
	for _, value := range []string{"https://user:secret@host.test", "https://host.test?x=1", "https://host.test#part", "https://host.test/../api", "https://host.test/%2e%2e/api", "http://external.example", "file:///tmp/key", "https://host.test\\api", "https://host.test:70000"} {
		if _, err := s.normalizeURL(value); err == nil {
			t.Fatalf("accepted unsafe address %q", value)
		}
	}
	if got, err := s.normalizeURL("https://HOST.test/prefix/"); err != nil || got != "https://host.test/prefix" {
		t.Fatal("base path normalization failed")
	}
	for _, value := range []string{"", "Bearer ", "key\r\nx-api-key: leaked", "key with spaces", "密钥"} {
		if _, _, err := credential(value); err == nil {
			t.Fatal("invalid credential header accepted")
		}
	}
	if _, err := New(nil, nil, []byte("short"), true); err == nil {
		t.Fatal("invalid encryption key accepted")
	}
}
