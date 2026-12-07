package backups

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"sub-pool/backend/internal/secretbox"
)

func encodeLegacyForTest(t *testing.T, s *Service, data snapshot) []byte {
	t.Helper()
	body, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := secretbox.Seal(s.aead, body, []byte(fileHeader))
	if err != nil {
		t.Fatal(err)
	}
	return []byte(fileHeader + base64.StdEncoding.EncodeToString(sealed) + "\n")
}

func storeLegacyArchive(t *testing.T, f fixture, kind string, data snapshot) (string, []byte) {
	t.Helper()
	raw := encodeLegacyForTest(t, f.s, data)
	metadata, err := json.Marshal(manifest(data))
	if err != nil {
		t.Fatal(err)
	}
	archiveID := id(t)
	exec(t, f.pool, `INSERT INTO backup_archives
		(id,kind,created_at,actor_id,actor_username,include_secrets,source_cutoff,file_sha256,file,manifest)
		VALUES($1,$2,clock_timestamp(),$3,$4,$5,$6,$7,$8,$9)`,
		archiveID, kind, f.admin.ID, f.admin.Username, data.IncludeSecrets, data.CreatedAt, hash(raw), string(raw), metadata)
	return archiveID, raw
}

func TestStoredV1ArchiveAndReadyPlanRemainUsable(t *testing.T) {
	f := setup(t)
	h, cookie := browser(t, f)
	ctx := context.Background()
	source := currentSnapshot(t, f)
	archiveID, raw := storeLegacyArchive(t, f, "export", source)
	w := serveBackupRequest(h, downloadRequest(archiveID, ""), cookie, "", testOrigin)
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), raw) || w.Header().Get("X-Backup-SHA256") != hash(raw) {
		t.Fatal("legacy download changed the saved file", w.Code)
	}
	w = httpRequest(h, "/api/v1/backups/preflight", jsonBody(map[string]string{"request_id": id(t), "archive_id": archiveID}), cookie, "", testOrigin)
	var p Plan
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.State != "ready" || p.Source.Format != fileFormat ||
		p.SourceBytes == nil || p.FileSHA256 != hash(raw) || p.BeforeArchiveID == nil {
		t.Fatal("stored v1 archive did not enter the streamed preflight", w.Code, w.Body.String())
	}
	w = serveBackupRequest(h, uploadRequest(id(t), bytes.NewReader(raw)), cookie, "", testOrigin)
	if w.Code != 200 {
		t.Fatal("downloaded v1 archive could not be uploaded again", w.Code, w.Body.String())
	}

	exec(t, f.pool, `UPDATE system_settings SET timezone='Asia/Taipei'`)
	target := currentSnapshot(t, f)
	beforeID, before := storeLegacyArchive(t, f, "pre_restore", target)
	metadata, err := json.Marshal(manifest(source))
	if err != nil {
		t.Fatal(err)
	}
	planID := id(t)
	targetBasis := basis(target)
	exec(t, f.pool, `INSERT INTO restore_plans
		(id,created_at,expires_at,actor_id,actor_username,file_sha256,file,manifest,target_basis,before_archive_id,state,reason,blockers)
		VALUES($1,statement_timestamp(),statement_timestamp()+interval '10 minutes',$2,$3,$4,$5,$6,$7,$8,'ready','READY','{}')`,
		planID, f.admin.ID, f.admin.Username, hash(raw), string(raw), metadata, targetBasis, beforeID)
	w = serveBackupRequest(h, downloadRequest(beforeID, planID), cookie, "", testOrigin)
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), before) {
		t.Fatal("valid legacy plan could not download its original before-image", w.Code)
	}
	w = httpRequest(h, "/api/v1/backups/plan", jsonBody(map[string]string{"id": planID}), cookie, "", testOrigin)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || !p.BeforeDownloaded ||
		p.State != "ready" || p.TargetBasis != targetBasis || p.Source.Format != fileFormat {
		t.Fatal("valid legacy plan lost its basis or before-image receipt", w.Code, w.Body.String())
	}
	// Existing confirmations still work with the original actor and basis.
	p, err = f.s.Apply(ctx, f.token, ApplyInput{planID, targetBasis, true})
	if err != nil || p.State != "applied" {
		t.Fatal("historical plan could not complete its original confirmation", p.State, p.Reason, err)
	}
	var timezone string
	if err = f.pool.QueryRow(ctx, `SELECT timezone FROM system_settings`).Scan(&timezone); err != nil || timezone != "UTC" {
		t.Fatal("legacy restore did not replace the stored data", timezone, err)
	}
}
