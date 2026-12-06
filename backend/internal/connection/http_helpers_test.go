package connection

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type jsonTestOptions struct {
	origin        string
	cookie        *http.Cookie
	authorization string
	remoteAddr    string
}

func serveJSON(t *testing.T, handler http.Handler, method, path, body string, opts jsonTestOptions) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if opts.origin != "" {
		request.Header.Set("Origin", opts.origin)
	}
	if opts.cookie != nil {
		request.AddCookie(opts.cookie)
	}
	if opts.authorization != "" {
		request.Header.Set("Authorization", opts.authorization)
	}
	if opts.remoteAddr != "" {
		request.RemoteAddr = opts.remoteAddr
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
