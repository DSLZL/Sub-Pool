package backups

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"sub-pool/backend/internal/auth"
)

const testOrigin = "http://127.0.0.1:4200"

func httpRequest(handler http.Handler, path, body, cookie, authorization, origin string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, testOrigin+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return serveBackupRequest(handler, r, cookie, authorization, origin)
}

func serveBackupRequest(handler http.Handler, r *http.Request, cookie, authorization, origin string) *httptest.ResponseRecorder {
	r.RemoteAddr = "127.0.0.1:51321"
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if cookie != "" {
		r.Header.Set("Cookie", cookie)
	}
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func uploadRequest(requestID string, body io.Reader) *http.Request {
	r := httptest.NewRequest(http.MethodPost, testOrigin+"/api/v1/backups/preflight-file", body)
	r.Header.Set("Content-Type", "application/octet-stream")
	r.Header.Set("X-Backup-Request-ID", requestID)
	return r
}

func downloadRequest(archiveID, planID string) *http.Request {
	form := url.Values{"id": {archiveID}}
	if planID != "" {
		form.Set("plan_id", planID)
	}
	r := httptest.NewRequest(http.MethodPost, testOrigin+"/api/v1/backups/download", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

func browser(t *testing.T, f fixture) (*Handler, string) {
	t.Helper()
	boundary, err := auth.NewHandler(f.identity, testOrigin, true)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"username": f.admin.Username, "password": fixturePassword})
	w := httpRequest(boundary, "/api/v1/auth/login", string(body), "", "", testOrigin)
	if w.Code != 200 || len(w.Result().Cookies()) != 1 {
		t.Fatal("native HTTP login failed", w.Code)
	}
	cookie := w.Result().Cookies()[0]
	return &Handler{Service: f.s, Boundary: boundary}, cookie.Name + "=" + cookie.Value
}
func jsonBody(value any) string { body, _ := json.Marshal(value); return string(body) }

func TestBackupHTTPCurrentAdminOriginSourceAndClosedMachineCatalog(t *testing.T) {
	f := setup(t)
	h, cookie := browser(t, f)
	key, err := f.identity.IssueAPIKey(context.Background(), f.token, "owned recovery exclusion", "management")
	if err != nil {
		t.Fatal(err)
	}
	exportInput := map[string]any{"request_id": id(t), "include_secrets": false, "scope": fullScope}
	w := httpRequest(h, "/api/v1/backups/export", jsonBody(exportInput), cookie, "", testOrigin)
	var archive Archive
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &archive) != nil || archive.Scope != fullScope || archive.Format != streamFormat {
		t.Fatal("explicit full export failed", w.Code, w.Body.String())
	}
	preflightInput := map[string]any{"request_id": id(t), "archive_id": archive.ID}
	w = httpRequest(h, "/api/v1/backups/preflight", jsonBody(preflightInput), cookie, "", testOrigin)
	var p Plan
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.State != "ready" || p.BeforeArchiveID == nil || p.FileSHA256 != archive.FileSHA256 || p.BeforeDownloaded {
		t.Fatal("saved archive preflight did not bind the original file", w.Code, w.Body.String())
	}
	requests := map[string]any{
		"export": exportInput, "get": map[string]any{"id": archive.ID}, "list": map[string]any{"after": "", "limit": 10},
		"preflight": preflightInput, "plan": map[string]any{"id": p.ID}, "apply": ApplyInput{p.ID, p.TargetBasis, true}, "checks": map[string]any{"id": p.ID}, "review": map[string]any{"id": p.ID, "acknowledged": true},
	}
	for path, input := range requests {
		t.Run(path, func(t *testing.T) {
			body := jsonBody(input)
			route := "/api/v1/backups/" + path
			if w := httpRequest(h, route, body, "", "", testOrigin); w.Code != 401 {
				t.Fatal("missing session accepted", w.Code)
			}
			if w := httpRequest(h, route, body, cookie, "", "http://127.0.0.1:4201"); w.Code != 403 {
				t.Fatal("foreign Origin accepted", w.Code)
			}
			if w := httpRequest(h, route, body, "", "Bearer "+key.Secret, ""); w.Code != 403 {
				t.Fatal("management key reached recovery domain", w.Code)
			}
		})
	}
	w = httpRequest(h, "/api/v1/backups/get", jsonBody(requests["get"]), cookie, "", testOrigin)
	decoder := json.NewDecoder(w.Body)
	decoder.DisallowUnknownFields()
	var meta File
	if w.Code != 200 || decoder.Decode(&meta) != nil || meta.Archive.ID != archive.ID || meta.Archive.FileSHA256 != archive.FileSHA256 {
		t.Fatal("get did not return metadata only", w.Code)
	}
	w = serveBackupRequest(h, downloadRequest(archive.ID, ""), cookie, "", testOrigin)
	raw := bytes.Clone(w.Body.Bytes())
	if w.Code != 200 || hash(raw) != archive.FileSHA256 || w.Header().Get("X-Backup-SHA256") != archive.FileSHA256 ||
		w.Header().Get("Content-Length") != archive.Bytes || w.Header().Get("Content-Disposition") != `attachment; filename="`+meta.Filename+`"` {
		t.Fatal("download did not match the archive metadata", w.Code)
	}
	if w = serveBackupRequest(h, downloadRequest(archive.ID, p.ID), cookie, "", testOrigin); w.Code != 409 {
		t.Fatal("unrelated archive accepted as a before-image", w.Code)
	}
	assertReceipt := func(want bool) {
		t.Helper()
		w := httpRequest(h, "/api/v1/backups/plan", jsonBody(requests["plan"]), cookie, "", testOrigin)
		var got Plan
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.BeforeDownloaded != want {
			t.Fatal("unexpected session download proof", w.Code, got.BeforeDownloaded, want)
		}
	}
	if w = serveBackupRequest(h, downloadRequest(*p.BeforeArchiveID, ""), cookie, "", testOrigin); w.Code != 200 {
		t.Fatal("unbound download failed", w.Code)
	}
	assertReceipt(false)
	if w = serveBackupRequest(h, downloadRequest(*p.BeforeArchiveID, p.ID), cookie, "", testOrigin); w.Code != 200 {
		t.Fatal("bound download failed", w.Code)
	}
	assertReceipt(true)
	otherSession, err := f.s.GetPlan(context.Background(), f.token, p.ID)
	if err != nil || otherSession.BeforeDownloaded {
		t.Fatal("download proof was shared across sessions", err)
	}
	transfers := []func() *http.Request{
		func() *http.Request { return uploadRequest(id(t), bytes.NewReader(raw)) },
		func() *http.Request { return downloadRequest(*p.BeforeArchiveID, p.ID) },
	}
	for _, transfer := range transfers {
		if w = serveBackupRequest(h, transfer(), "", "", testOrigin); w.Code != 401 {
			t.Fatal("anonymous transfer accepted", w.Code)
		}
		if w = serveBackupRequest(h, transfer(), cookie, "", "http://127.0.0.1:4201"); w.Code != 403 {
			t.Fatal("cross-origin transfer accepted", w.Code)
		}
		if w = serveBackupRequest(h, transfer(), "", "Bearer "+key.Secret, testOrigin); w.Code != 403 {
			t.Fatal("management API key authorized a transfer", w.Code)
		}
	}
	exec(t, f.pool, `INSERT INTO source_blocks(ip,revision,blocked,saved_at,actor_id) VALUES('127.0.0.1',1,true,clock_timestamp(),$1)`, f.admin.ID)
	if w := httpRequest(h, "/api/v1/backups/list", jsonBody(requests["list"]), cookie, "", testOrigin); w.Code != 403 {
		t.Fatal("blocked source reached backups", w.Code)
	}
	exec(t, f.pool, `DELETE FROM source_blocks WHERE ip='127.0.0.1'`)
	exec(t, f.pool, `UPDATE auth_users SET role='user',revision=revision+1 WHERE id=$1`, f.admin.ID)
	for path, input := range requests {
		if w := httpRequest(h, "/api/v1/backups/"+path, jsonBody(input), cookie, "", testOrigin); w.Code != 403 {
			t.Fatal("current ordinary user reached recovery domain", path, w.Code)
		}
	}
	for _, transfer := range transfers {
		if w = serveBackupRequest(h, transfer(), cookie, "", testOrigin); w.Code != 403 {
			t.Fatal("ordinary user reached file transfer", w.Code)
		}
	}
	var exports, applying int
	if err = f.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM backup_archives WHERE kind='export'),(SELECT count(*) FROM restore_plans WHERE state IN ('applying','applied'))`).Scan(&exports, &applying); err != nil || exports != 1 || applying != 0 {
		t.Fatal("denied request mutated backup intent", exports, applying, err)
	}
}

func TestBackupHTTPRequiresScopeAndSavedArchiveID(t *testing.T) {
	f := setup(t)
	h, cookie := browser(t, f)
	requestID := id(t)
	for _, input := range []map[string]any{
		{"request_id": requestID, "include_secrets": false},
		{"request_id": requestID, "include_secrets": false, "scope": ""},
		{"request_id": requestID, "include_secrets": false, "scope": "all"},
		{"request_id": requestID, "include_secrets": false, "scope": nil},
	} {
		if w := httpRequest(h, "/api/v1/backups/export", jsonBody(input), cookie, "", testOrigin); w.Code != 400 {
			t.Fatal("scope was not enforced", w.Code)
		}
	}
	w := httpRequest(h, "/api/v1/backups/export", jsonBody(map[string]any{"request_id": requestID, "include_secrets": false, "scope": lightScope}), cookie, "", testOrigin)
	var archive Archive
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &archive) != nil || archive.Scope != lightScope || archive.Format != streamFormat {
		t.Fatal("light export failed", w.Code, w.Body.String())
	}
	prefix := `{"request_id":"` + id(t) + `",`
	for _, body := range []string{
		prefix + `"filename":"name-only.spbak"}`,
		prefix + `"content":"SUB-POOL-PG-BACKUP/1\nAAAA\n"}`,
		prefix + `"archive_id":null}`,
		prefix + `"archive_id":"bad"}`,
		prefix + `"archive_id":"` + archive.ID + `","content":"old"}`,
		prefix + `"archive_id":"` + archive.ID + `","archive_id":"` + archive.ID + `"}`,
	} {
		if w = httpRequest(h, "/api/v1/backups/preflight", body, cookie, "", testOrigin); w.Code != 400 {
			t.Fatal("preflight accepted fields outside the archive ID contract", w.Code)
		}
	}
	valid := prefix + `"archive_id":"` + archive.ID + `"}`
	if w = httpRequest(h, "/api/v1/backups/preflight", valid+strings.Repeat(" ", 65536), cookie, "", testOrigin); w.Code != 400 {
		t.Fatal("metadata request bypassed the JSON limit", w.Code)
	}
}

func TestBackupHTTPPreflightRejectsImportedCurrentSourceBlock(t *testing.T) {
	f := setup(t)
	h, cookie := browser(t, f)
	for _, tc := range []struct{ offset, state string }{{"", "blocked"}, {"1 hour", "blocked"}, {"-1 second", "ready"}} {
		// Represent a valid archive exported by an operator from a different network.
		exec(t, f.pool, `INSERT INTO source_blocks(ip,revision,blocked,saved_at,actor_id,reason,expires_at)
			VALUES('127.0.0.1',1,true,clock_timestamp(),$1,'maintenance',clock_timestamp()+NULLIF($2,'')::interval)`, f.admin.ID, tc.offset)
		archive := export(t, f, false)
		exec(t, f.pool, `DELETE FROM source_blocks WHERE ip='127.0.0.1'`)
		w := httpRequest(h, "/api/v1/backups/preflight", jsonBody(map[string]any{"request_id": id(t), "archive_id": archive.ID}), cookie, "", testOrigin)
		var p Plan
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.State != tc.state ||
			slices.Contains(p.Blockers, "BACKUP_SOURCE_BLOCKED") != (tc.state == "blocked") || (p.BeforeArchiveID != nil) != (tc.state == "ready") {
			t.Fatal("restore source gate disagreed with the candidate deadline", w.Code, p.State, p.Blockers)
		}
	}
}
