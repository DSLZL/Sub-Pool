package backups

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

func decodeStreamForTest(t *testing.T, raw []byte) ([]byte, streamFooter) {
	t.Helper()
	decoder, err := newStreamDecoder(bytes.NewReader(raw), fixtureKey)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(decoder)
	if err != nil {
		t.Fatal(err)
	}
	footer, err := decoder.finish()
	if err != nil {
		t.Fatal(err)
	}
	return body, footer
}

func TestBackupHTTPValidatesUploadedArchive(t *testing.T) {
	f := setup(t)
	h, cookie := browser(t, f)
	ctx := context.Background()
	savedConnection(t, f)
	exec(t, f.pool, `INSERT INTO auth_login_limits(bucket,window_start) VALUES($1,clock_timestamp())`, strings.Repeat("x", 100000))
	archive := export(t, f, true)
	raw := downloadBytes(t, f, archive.ID, "")
	if len(raw) <= 65536 {
		t.Fatal("fixture must be larger than metadata request limit")
	}
	body, footer := decodeStreamForTest(t, raw)
	encode := func(t *testing.T, body []byte, footer streamFooter, key []byte) []byte {
		t.Helper()
		var out bytes.Buffer
		writer, err := newStreamEncoder(&out, key, fullScope, streamFormat)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = writer.Write(body); err != nil {
			t.Fatal(err)
		}
		footer.BodySHA256 = hash(body)
		if err = writer.finish(footer); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	replace := func(from, to string) []byte {
		t.Helper()
		if len(from) != len(to) || !bytes.Contains(body, []byte(from)) {
			t.Fatal("fixture field missing or row length changed", from)
		}
		return bytes.Replace(body, []byte(from), []byte(to), 1)
	}
	uploadError := func(t *testing.T, h *Handler, input io.Reader, status int, code string) {
		t.Helper()
		response := serveBackupRequest(h, uploadRequest(id(t), input), cookie, "", testOrigin)
		var failure struct{ Code string }
		if response.Code != status || json.Unmarshal(response.Body.Bytes(), &failure) != nil || failure.Code != code {
			t.Fatal("unexpected upload response", response.Code, response.Body.String())
		}
	}

	for _, c := range []struct {
		name, from, to string
	}{
		{"unknown column", `"role":`, `"r0le":`},
		{"native check", `"role":"admin"`, `"role":"owner"`},
		{"native foreign key", `"user_id":"` + f.admin.ID + `"`, `"user_id":"` + id(t) + `"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			invalid := encode(t, replace(c.from, c.to), footer, fixtureKey)
			uploadError(t, h, bytes.NewReader(invalid), 400, "BACKUP_INVALID")
		})
	}
	for _, c := range []struct {
		name string
		edit func(*streamFooter)
	}{
		{"header footer mismatch", func(f *streamFooter) { f.Manifest.Scope = lightScope }},
		{"excluded runtime table missing", func(f *streamFooter) { f.Manifest.Excluded = f.Manifest.Excluded[1:] }},
		{"missing table", func(f *streamFooter) { f.Manifest.Tables = f.Manifest.Tables[1:] }},
		{"duplicate table", func(f *streamFooter) { f.Manifest.Tables[1] = f.Manifest.Tables[0] }},
		{"unsubstantiated row count", func(f *streamFooter) { f.Manifest.Rows = "1000000000" }},
		{"invalid sequence restart", func(f *streamFooter) {
			for i, seq := range f.Sequences {
				if seq.Table == "auth_events" {
					f.Sequences[i].Next = "1"
				}
			}
		}},
		{"secret removal claim", func(f *streamFooter) { f.Manifest.IncludeSecrets = false }},
	} {
		t.Run(c.name, func(t *testing.T) {
			wrong := footer
			wrong.Manifest.Tables = slices.Clone(footer.Manifest.Tables)
			wrong.Sequences = slices.Clone(footer.Sequences)
			c.edit(&wrong)
			uploadError(t, h, bytes.NewReader(encode(t, body, wrong, fixtureKey)), 400, "BACKUP_INVALID")
		})
	}
	hashMismatch := replace(footer.Migrations["migrations/001_auth.sql"], strings.Repeat("f", 64))
	uploadError(t, h, bytes.NewReader(encode(t, hashMismatch, footer, fixtureKey)), 409, "BACKUP_SCHEMA_INCOMPATIBLE")
	wrongKey := encode(t, body, footer, bytes.Repeat([]byte{7}, len(fixtureKey)))
	uploadError(t, h, bytes.NewReader(wrongKey), 400, "BACKUP_INVALID")
	badHeader := bytes.Clone(raw)
	badHeader[0] = 'X'
	uploadError(t, h, bytes.NewReader(badHeader), 400, "BACKUP_INVALID")
	badVersion := bytes.Clone(raw)
	badVersion[len(streamHeader)-2] = '9'
	uploadError(t, h, bytes.NewReader(badVersion), 409, "BACKUP_SCHEMA_INCOMPATIBLE")
	uploadError(t, h, bytes.NewReader(raw[:len(raw)-1]), 400, "BACKUP_INVALID")
	uploadError(t, h, bytes.NewReader(append(bytes.Clone(raw), 0)), 400, "BACKUP_INVALID")

	bounded := *f.s
	bounded.MaxBytes = int64(len(raw) - 1)
	boundedHTTP := &Handler{Service: &bounded, Boundary: h.Boundary}
	uploadError(t, boundedHTTP, bytes.NewReader(raw), 413, "BACKUP_LIMIT_EXCEEDED")
	uploadError(t, boundedHTTP, io.NopCloser(bytes.NewReader(raw)), 413, "BACKUP_LIMIT_EXCEEDED")
	noKey := *f.s
	noKey.key, noKey.aead = nil, nil
	uploadError(t, &Handler{Service: &noKey, Boundary: h.Boundary}, bytes.NewReader(raw), 503, "SECRET_STORAGE_UNAVAILABLE")
	if _, err := noKey.export(ctx, f.token, id(t), true, fullScope); !errors.Is(err, ErrKey) {
		t.Fatal("export without a key was allowed", err)
	}
	var plans, blobs int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM restore_plans),(SELECT count(*) FROM backup_blobs)`).Scan(&plans, &blobs); err != nil || plans != 0 || blobs != 1 {
		t.Fatal("rejected upload persisted payloads or plans", plans, blobs, err)
	}
	w := serveBackupRequest(h, uploadRequest(id(t), bytes.NewReader(raw)), cookie, "", testOrigin)
	var p Plan
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.State != "ready" || p.BeforeArchiveID == nil ||
		p.SourceBytes == nil || *p.SourceBytes != archive.Bytes || p.FileSHA256 != archive.FileSHA256 {
		t.Fatal("complete streamed file was not accepted", w.Code, w.Body.String())
	}
}

func TestPhysicalSchemaAndSecretOmissionAreReal(t *testing.T) {
	f := setup(t)
	savedConnection(t, f)
	exec(t, f.pool, `UPDATE notification_config SET secret=decode('010203','hex')`)
	archive := export(t, f, false)
	raw := downloadBytes(t, f, archive.ID, "")
	p := preflight(t, f, raw)
	if p.Source.IncludeSecrets {
		t.Fatal("export did not honor secret omission")
	}
	_, before := decodeStreamForTest(t, downloadBytes(t, f, *p.BeforeArchiveID, ""))
	if !before.Manifest.IncludeSecrets || streamBasis(before) != p.TargetBasis {
		t.Fatal("before-image did not capture the target including secrets")
	}
	ctx := context.Background()
	exec(t, f.pool, `ALTER TABLE system_settings ADD COLUMN unexpected text`)
	if _, err := f.s.preflightFile(ctx, f.token, id(t), bytes.NewReader(raw)); !errors.Is(err, ErrSchema) {
		t.Fatal("changed physical schema accepted", err)
	}
	exec(t, f.pool, `ALTER TABLE system_settings DROP COLUMN unexpected`)
	exec(t, f.pool, `CREATE TABLE unknown_business(id bigint PRIMARY KEY)`)
	if _, err := f.s.export(ctx, f.token, id(t), false, fullScope); !errors.Is(err, ErrSchema) {
		t.Fatal("unknown business table silently omitted", err)
	}
}
