package backups

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/connection"
	"sub-pool/backend/internal/fakesub2api"
)

func TestStreamRejectsWrongKeyReorderedTruncatedAndExtendedFiles(t *testing.T) {
	var archive bytes.Buffer
	plain := bytes.Repeat([]byte("sample"), frameSize/4)
	encode, err := newStreamEncoder(&archive, fixtureKey, lightScope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = encode.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err = encode.finish(streamFooter{BodySHA256: hash(plain)}); err != nil {
		t.Fatal(err)
	}
	read := func(raw, key []byte) error {
		decoder, err := newStreamDecoder(bytes.NewReader(raw), key)
		if err != nil {
			return err
		}
		body, err := io.ReadAll(decoder)
		if err != nil {
			return err
		}
		footer, err := decoder.finish()
		if err == nil && (decoder.scope != lightScope || !bytes.Equal(body, plain) || footer.BodySHA256 != hash(plain)) {
			t.Fatal("archive changed scope, body or footer")
		}
		return err
	}
	raw := archive.Bytes()
	if err = read(raw, fixtureKey); err != nil {
		t.Fatal(err)
	}
	first := streamHeaderSize + framePrefixSize + int(binary.BigEndian.Uint32(raw[streamHeaderSize+9:]))
	next := first + framePrefixSize + int(binary.BigEndian.Uint32(raw[first+9:]))
	reordered := append(append(append(bytes.Clone(raw[:streamHeaderSize]), raw[first:next]...), raw[streamHeaderSize:first]...), raw[next:]...)
	tampered := bytes.Clone(raw)
	tampered[len(streamHeader)] = 1
	for name, invalid := range map[string][]byte{
		"reordered": reordered, "missing footer": raw[:next], "truncated tag": raw[:len(raw)-1],
		"trailing byte": append(bytes.Clone(raw), 0), "modified scope": tampered,
	} {
		t.Run(name, func(t *testing.T) {
			if err := read(invalid, fixtureKey); !errors.Is(err, ErrInvalid) {
				t.Fatal("invalid archive accepted", err)
			}
		})
	}
	if err = read(raw, bytes.Repeat([]byte{7}, 32)); !errors.Is(err, ErrInvalid) {
		t.Fatal("different protection key accepted", err)
	}
}

func downloadBytes(t *testing.T, f fixture, archiveID, planID string) []byte {
	t.Helper()
	response := httptest.NewRecorder()
	if err := f.s.download(context.Background(), response, f.token, archiveID, planID); err != nil {
		t.Fatal(err)
	}
	raw := response.Body.Bytes()
	if response.Code != 200 || response.Header().Get("X-Backup-SHA256") != hash(raw) ||
		response.Header().Get("Content-Length") != strconv.Itoa(len(raw)) {
		t.Fatal("download receipt differs from saved archive", response.Code)
	}
	return raw
}

func TestStreamPreIssuanceCatalogAndHistoryProtection(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	current, err := readSchema(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	beforeWallets := dropScheduledWalletsForTest(t, tx, current)
	beforeProjections, err := schemaBeforeReadProjections(beforeWallets)
	if err != nil {
		t.Fatal(err)
	}
	beforeWorkers, err := schemaBeforeBackgroundWorkers(beforeProjections)
	if err != nil {
		t.Fatal(err)
	}
	beforeMonitoring, err := schemaBeforeBackgroundMonitoring(beforeWorkers)
	if err != nil {
		t.Fatal(err)
	}
	beforeBackgroundAuthority, err := schemaBeforeBackgroundAuthority(beforeMonitoring)
	if err != nil {
		t.Fatal(err)
	}
	previous, err := schemaBeforeWeeklyIssuance(beforeBackgroundAuthority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `ALTER TABLE auth_users DROP COLUMN background_min_revision`); err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	encoder, err := newStreamEncoder(&raw, f.s.key, fullScope)
	if err != nil {
		t.Fatal(err)
	}
	footer, err := captureStream(ctx, tx, previous, fullScope, true, encoder)
	if err != nil {
		t.Fatal(err)
	}
	if err = encoder.finish(footer); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	legacy := raw.Bytes()
	plan, err := f.s.preflightFile(ctx, f.token, id(t), bytes.NewReader(legacy))
	if err != nil || plan.State != "ready" {
		t.Fatalf("current schema could not read a 038 protected archive: %s %v %v", plan.State, plan.Blockers, err)
	}
	seedEveryBusinessTable(t, f)
	// Only the 039 ledgers should account for the protected-history blocker in this fixture.
	exec(t, f.pool, `DELETE FROM weekly_wallet_groups; DELETE FROM weekly_wallet_allocations`)
	plan, err = f.s.preflightFile(ctx, f.token, id(t), bytes.NewReader(legacy))
	if err != nil || plan.State != "blocked" || !slices.Contains(plan.Blockers, "WEEKLY_WALLET_HISTORY_CHANGED") {
		t.Fatalf("038 archive erased confirmed issuance history: %s %v %v", plan.State, plan.Blockers, err)
	}
}

func TestRestoreArchivesBeforeBackgroundAuthority(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	exec(t, f.pool, `UPDATE auth_users SET revision=7 WHERE id=$1`, f.admin.ID)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	current, err := readSchema(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	beforeWallets := dropScheduledWalletsForTest(t, tx, current)
	beforeProjections, err := schemaBeforeReadProjections(beforeWallets)
	if err != nil {
		t.Fatal(err)
	}
	beforeWorkers, err := schemaBeforeBackgroundWorkers(beforeProjections)
	if err != nil {
		t.Fatal(err)
	}
	beforeMonitoring, err := schemaBeforeBackgroundMonitoring(beforeWorkers)
	if err != nil {
		t.Fatal(err)
	}
	projected, err := schemaBeforeBackgroundAuthority(beforeMonitoring)
	if err != nil {
		t.Fatal(err)
	}
	dropReadProjectionsForTest(t, tx)
	if _, err = tx.Exec(ctx, `DROP TABLE background_work_claims,upstream_request_budgets;
		DELETE FROM schema_migrations WHERE name IN ('migrations/042_background_workers.sql','migrations/041_background_monitoring.sql','migrations/040_background_authority.sql');
		ALTER TABLE auth_users DROP COLUMN background_min_revision;
		ALTER TABLE monitoring_worker DROP COLUMN setup_state, DROP COLUMN background_results`); err != nil {
		t.Fatal(err)
	}
	previous, err := readSchemaWithManifest(ctx, tx, projected.Migrations)
	if err != nil || previous.Fingerprint != projected.Fingerprint {
		t.Fatal("historical catalog projection diverged from the database", err)
	}
	legacy, err := captureLegacySnapshot(ctx, tx, previous)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	encoder, err := newStreamEncoder(&archive, f.s.key, fullScope)
	if err != nil {
		t.Fatal(err)
	}
	footer, err := captureStream(ctx, tx, previous, fullScope, true, encoder)
	if err != nil {
		t.Fatal(err)
	}
	if err = encoder.finish(footer); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	converted, err := compatibleSnapshot(current, legacy)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Rollback(ctx)
	if err = validateRows(ctx, candidate, current, converted); err != nil {
		t.Fatal("legacy JSON candidate was rejected", err)
	}
	var minimum int64
	if err = candidate.QueryRow(ctx, `SELECT background_min_revision FROM `+tempTable("auth_users")+` WHERE id=$1`, f.admin.ID).Scan(&minimum); err != nil || minimum != 7 {
		t.Fatal("legacy JSON widened background authority", minimum, err)
	}
	if err = candidate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	plan, err := f.s.preflightFile(ctx, f.token, id(t), bytes.NewReader(archive.Bytes()))
	if err != nil || plan.State != "ready" || plan.BeforeArchiveID == nil {
		t.Fatal("previous streamed archive was rejected", plan.State, plan.Blockers, err)
	}
	downloadBytes(t, f, *plan.BeforeArchiveID, plan.ID)
	plan, err = f.s.Apply(ctx, f.token, ApplyInput{plan.ID, plan.TargetBasis, true})
	if err != nil || plan.State != "applied" {
		t.Fatal("previous streamed archive did not restore", plan.State, err)
	}
	if err = f.pool.QueryRow(ctx, `SELECT background_min_revision FROM auth_users WHERE id=$1`, f.admin.ID).Scan(&minimum); err != nil || minimum != 7 {
		t.Fatal("stream restore widened background authority", minimum, err)
	}
}

func TestRestoreArchivesBeforeBackgroundMonitoring(t *testing.T) {
	t.Run("040", func(t *testing.T) { testRestorePreviousWorkerCatalog(t, 40) })
	t.Run("041", func(t *testing.T) { testRestorePreviousWorkerCatalog(t, 41) })
	t.Run("042", func(t *testing.T) { testRestorePreviousWorkerCatalog(t, 42) })
	t.Run("044", func(t *testing.T) { testRestorePreviousWorkerCatalog(t, 44) })
	t.Run("045", func(t *testing.T) { testRestorePreviousWorkerCatalog(t, 45) })
	t.Run("046", func(t *testing.T) { testRestorePreviousWorkerCatalog(t, 46) })
	t.Run("047", func(t *testing.T) { testRestorePreviousWorkerCatalog(t, 47) })
}

func TestHistoricalRestoreRevokesLegacyDefaultCredential(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	source := netip.MustParseAddr("127.0.0.1")
	if started, err := f.identity.EnsureInitialAdmin(ctx, nil); err != nil || started != (auth.InitialAdminSetup{}) {
		t.Fatal("secure target should only record its credential check", err)
	}
	if _, err := f.identity.IssueAPIKey(ctx, f.token, "Before legacy restore", "management"); err != nil {
		t.Fatal(err)
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	current, err := readSchema(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	previous := dropWeeklyCycleResolutionsForTest(t, tx, current)
	salt := bytes.Repeat([]byte{17}, 16)
	key, err := pbkdf2.Key(sha256.New, "admin", salt, 600000, 32)
	if err != nil {
		t.Fatal(err)
	}
	legacy := "pbkdf2-sha256-v1$600000$" + base64.RawStdEncoding.EncodeToString(salt) + "$" + base64.RawStdEncoding.EncodeToString(key)
	// The archive contains a different credential for the same user and revision as the checked target.
	if _, err = tx.Exec(ctx, `UPDATE auth_users SET password_hash=$2 WHERE id=$1`, f.admin.ID, legacy); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	encoder, err := newStreamEncoder(&archive, f.s.key, fullScope)
	if err != nil {
		t.Fatal(err)
	}
	footer, err := captureStream(ctx, tx, previous, fullScope, true, encoder)
	if err != nil {
		t.Fatal(err)
	}
	if err = encoder.finish(footer); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	plan, err := f.s.preflightFile(ctx, f.token, id(t), bytes.NewReader(archive.Bytes()))
	if err != nil || plan.State != "ready" || plan.BeforeArchiveID == nil {
		t.Fatal("historical candidate was not accepted", plan.State, plan.Blockers, err)
	}
	downloadBytes(t, f, *plan.BeforeArchiveID, plan.ID)
	plan, err = f.s.Apply(ctx, f.token, ApplyInput{plan.ID, plan.TargetBasis, true})
	if err != nil || plan.State != "applied" {
		t.Fatal("historical archive was not restored", plan.State, err)
	}
	if _, _, err = f.identity.Login(ctx, f.admin.Username, "admin", source); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatal("restore exposed the legacy password before the next startup", err)
	}
	if _, err = f.identity.Current(ctx, f.token, false); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatal("restore left the previous session active", err)
	}
	var keys, revocations int
	if err = f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM auth_api_keys WHERE revoked_at IS NOT NULL),
		(SELECT count(*) FROM management_events WHERE action='user.revoke_legacy_initial_password' AND target_id=$1)`,
		f.admin.ID).Scan(&keys, &revocations); err != nil || keys != 1 || revocations != 1 {
		t.Fatal("restore did not persist credential revocation", keys, revocations, err)
	}
	if restarted, err := auth.New(f.pool).EnsureInitialAdmin(ctx, nil); err != nil || restarted != (auth.InitialAdminSetup{}) {
		t.Fatal("restart replayed the archived revocation", err)
	}
	const recovery = "RecoveredAdministrator271"
	if err = f.identity.ResetAdministratorPassword(ctx, f.admin.Username, recovery); err != nil {
		t.Fatal("local recovery failed after the legacy restore", err)
	}
	session, token, err := f.identity.Login(ctx, f.admin.Username, recovery, source)
	if err != nil || !session.MustChangePassword {
		t.Fatal("restored administrator did not require a password change", err)
	}
	if err = f.identity.ChangePassword(ctx, token, recovery, fixturePassword); err != nil {
		t.Fatal("could not complete recovered administrator setup", err)
	}
}

func dropWeeklyCycleResolutionsForTest(t *testing.T, tx pgx.Tx, shape schema) schema {
	t.Helper()
	previous, err := schemaBeforeWeeklyCycleResolutions(shape)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(context.Background(), `DROP TABLE IF EXISTS weekly_wallet_cycle_resolutions`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(context.Background(), `DELETE FROM schema_migrations WHERE name=$1`, weeklyWalletCycleResolutionMigration); err != nil {
		t.Fatal(err)
	}
	return previous
}

func dropWeeklyCalibrationForTest(t *testing.T, tx pgx.Tx, shape schema) schema {
	t.Helper()
	if _, exists := shape.Migrations[weeklyWalletCycleResolutionMigration]; exists {
		shape = dropWeeklyCycleResolutionsForTest(t, tx, shape)
	}
	if _, exists := shape.Migrations[weeklyCalibrationMigration]; !exists {
		return shape
	}
	previous, err := schemaBeforeWeeklyCalibration(shape)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile("../database/migrations/039_weekly_wallet_issuance.sql")
	if err != nil {
		t.Fatal(err)
	}
	start := bytes.Index(original, []byte("ALTER TABLE wallet_application_results DROP CONSTRAINT"))
	end := bytes.Index(original, []byte("CREATE UNIQUE INDEX"))
	if start < 0 || end <= start {
		t.Fatal("missing the original receipt constraint")
	}
	if _, err = tx.Exec(context.Background(), `ALTER TABLE weekly_wallet_issuance_phases DROP CONSTRAINT weekly_wallet_issuance_phases_phase_check,
		ADD CONSTRAINT weekly_wallet_issuance_phases_phase_check CHECK (phase IN ('advance','settlement'));
		DELETE FROM schema_migrations WHERE name='migrations/047_weekly_wallet_calibration.sql';`+string(original[start:end])); err != nil {
		t.Fatal(err)
	}
	return previous
}

func dropScheduledWalletsForTest(t *testing.T, tx pgx.Tx, shape schema) schema {
	t.Helper()
	shape = dropWeeklyCalibrationForTest(t, tx, shape)
	previous, err := schemaBeforeScheduledWallets(shape)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(context.Background(), `DROP TABLE weekly_wallet_recommendation_queue,weekly_wallet_recommendations;
		ALTER TABLE wallet_reads DROP COLUMN "trigger";
		ALTER TABLE background_work_claims DROP CONSTRAINT background_work_claims_kind_check,
			ADD CONSTRAINT background_work_claims_kind_check CHECK (kind IN ('leader', 'usage', 'estimate', 'issuance'));
		DELETE FROM schema_migrations WHERE name='migrations/046_scheduled_wallets.sql'`); err != nil {
		t.Fatal(err)
	}
	return previous
}

func dropReadProjectionsForTest(t *testing.T, tx pgx.Tx) {
	t.Helper()
	if _, err := tx.Exec(context.Background(), `DROP TABLE usage_fact_projections,usage_projection_progress,
		weekly_observation_checkpoints,weekly_observation_projections;
		DELETE FROM schema_migrations WHERE name IN ('migrations/043_usage_fact_projection.sql','migrations/044_weekly_observation_projection.sql','migrations/045_usage_segment_summary.sql')`); err != nil {
		t.Fatal(err)
	}
}

func testRestorePreviousWorkerCatalog(t *testing.T, migration int) {
	f := setup(t)
	ctx := context.Background()
	upstream := httptest.NewServer(fakesub2api.New(fakesub2api.Options{}))
	defer upstream.Close()
	initial, err := f.connection.Get(ctx, f.token)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := f.connection.Save(ctx, f.token, connection.SaveInput{
		Revision: initial.Revision, BaseURL: upstream.URL, CredentialAction: "replace", Credential: "adm_sc_test_only_secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	if migration == 47 {
		seedBusinessTables(t, f, saved.Configuration)
		seedConfirmedWeeklyReclaim(t, f)
		exec(t, f.pool, `DELETE FROM weekly_wallet_cycle_resolutions; UPDATE managed_accounts SET monitoring=false`)
	}
	exec(t, f.pool, `UPDATE monitoring_config SET enabled=true,usage_enabled=true,interval_seconds=420,usage_interval_seconds=660;
		UPDATE monitoring_worker SET setup_state='pending',background_results='{"usage":{"last_run_at":"2026-11-26T12:00:00Z"}}';
		INSERT INTO background_work_claims(kind,work_key,generation,token) VALUES('usage','old-work','old','token');
		INSERT INTO upstream_request_budgets(origin,max_in_flight,requests_per_second,retry_at)
			VALUES('http://127.0.0.1:80',4,10,'2099-12-31T00:00:00Z')`)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	current, err := readSchema(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	previous := dropWeeklyCycleResolutionsForTest(t, tx, current)
	if migration < 47 {
		previous = dropWeeklyCalibrationForTest(t, tx, previous)
	}
	if migration < 46 {
		previous = dropScheduledWalletsForTest(t, tx, previous)
	}
	if migration < 45 {
		previous, err = schemaBeforeUsageSegments(previous)
		if err != nil {
			t.Fatal(err)
		}
	}
	if migration < 44 {
		previous, err = schemaBeforeReadProjections(previous)
		if err != nil {
			t.Fatal(err)
		}
		dropReadProjectionsForTest(t, tx)
	} else if migration < 45 {
		if _, err = tx.Exec(ctx, `ALTER TABLE usage_projection_progress DROP COLUMN segment_bounds, DROP COLUMN segment_summary;
			DELETE FROM schema_migrations WHERE name='migrations/045_usage_segment_summary.sql'`); err != nil {
			t.Fatal(err)
		}
	}
	if migration < 42 {
		previous, err = schemaBeforeBackgroundWorkers(previous)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `DROP TABLE background_work_claims,upstream_request_budgets;
			DELETE FROM schema_migrations WHERE name='migrations/042_background_workers.sql'`); err != nil {
			t.Fatal(err)
		}
	}
	if migration < 41 {
		previous, err = schemaBeforeBackgroundMonitoring(previous)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `ALTER TABLE monitoring_worker DROP COLUMN setup_state, DROP COLUMN background_results;
			DELETE FROM schema_migrations WHERE name='migrations/041_background_monitoring.sql'`); err != nil {
			t.Fatal(err)
		}
	}
	historical, err := readSchemaWithManifest(ctx, tx, previous.Migrations)
	if err != nil || historical.Fingerprint != previous.Fingerprint {
		t.Fatal("historical catalog projection diverged from the database", err)
	}
	legacy, err := captureLegacySnapshot(ctx, tx, previous)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	encoder, err := newStreamEncoder(&archive, f.s.key, fullScope)
	if err != nil {
		t.Fatal(err)
	}
	footer, err := captureStream(ctx, tx, previous, fullScope, true, encoder)
	if err != nil {
		t.Fatal(err)
	}
	if err = encoder.finish(footer); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	converted, err := compatibleSnapshot(current, legacy)
	if err != nil {
		t.Fatal("historical JSON manifest was rejected", err)
	}
	candidate, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Rollback(ctx)
	if err = validateRows(ctx, candidate, current, converted); err != nil {
		t.Fatal("historical JSON candidate was rejected", err)
	}
	if err = candidate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	legacy.Migrations[backgroundAuthorityMigration] = "wrong"
	if _, err = compatibleSnapshot(current, legacy); err == nil {
		t.Fatal("accepted an incompatible manifest with the same business fingerprint")
	}
	plan, err := f.s.preflightFile(ctx, f.token, id(t), bytes.NewReader(archive.Bytes()))
	if err != nil || plan.State != "ready" || plan.BeforeArchiveID == nil {
		t.Fatal("historical stream was rejected", plan.State, plan.Blockers, err)
	}
	downloadBytes(t, f, *plan.BeforeArchiveID, plan.ID)
	plan, err = f.s.Apply(ctx, f.token, ApplyInput{plan.ID, plan.TargetBasis, true})
	if err != nil || plan.State != "applied" {
		t.Fatal("historical stream did not restore", plan.State, err)
	}
	var paused bool
	err = f.pool.QueryRow(ctx, `SELECT NOT c.enabled AND NOT c.usage_enabled AND c.interval_seconds=420 AND c.usage_interval_seconds=660
		AND w.setup_state='complete' AND w.background_results='{}'::jsonb AND w.heartbeat_at IS NULL
		AND NOT EXISTS(SELECT 1 FROM background_work_claims)
		AND EXISTS(SELECT 1 FROM upstream_request_budgets WHERE origin='http://127.0.0.1:80' AND retry_at='2099-12-31T00:00:00Z')
		FROM monitoring_config c CROSS JOIN monitoring_worker w`).Scan(&paused)
	if err != nil || !paused {
		t.Fatal("restore did not pause monitoring and clear setup and history", err)
	}
	if migration == 47 {
		var ledger, recovered string
		err = f.pool.QueryRow(ctx, `SELECT r.snapshot #>> '{details,native_adjustment,ledger_id}', w.snapshot #>> '{reclaim,amount}'
			FROM weekly_wallet_issuance_phases k JOIN weekly_wallet_issuances w ON w.id=k.issuance_id
			JOIN wallet_application_results r ON r.application_id=w.application_id AND r.resolved WHERE k.phase='reclaim'`).Scan(&ledger, &recovered)
		if err != nil || ledger != "1368" || recovered != "435.61" {
			t.Fatal("047 restore changed the confirmed debit", ledger, recovered, err)
		}
	}
	token := login(t, f, f.admin.Username)
	config, err := f.connection.Get(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.connection.Test(ctx, token, connection.TestInput{Revision: config.Revision, BaseURL: config.BaseURL}); err != nil {
		t.Fatal(err)
	}
	config, err = f.connection.Get(ctx, token)
	if err != nil || config.SourceID == nil {
		t.Fatal("could not read the reverified connection", err)
	}
	adopted, err := f.connection.Adopt(ctx, token, connection.AdoptInput{SourceID: *config.SourceID,
		ConnectionRevision: config.Revision, UpstreamID: "1", Name: "After recovery", Monitoring: true, SourceMode: "passive"})
	if err != nil || adopted.Account == nil {
		t.Fatal("could not adopt after verification", adopted.Read, err)
	}
	run, cancel := context.WithTimeout(ctx, 8*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.connection.RunCollector(run)
	}()
	defer func() { cancel(); <-done }()
	tick := time.NewTicker(30 * time.Millisecond)
	defer tick.Stop()
	for !f.connection.Heartbeat.Recent(time.Minute) {
		select {
		case <-run.Done():
			t.Fatal("restored collector did not finish a pass")
		case <-tick.C:
		}
	}
	status, err := f.connection.GetMonitoringBackground(ctx, token)
	if err != nil || status.Config.Enabled || status.Config.UsageEnabled || status.Notice != nil ||
		status.Tasks["collection"].LastRunAt != nil || status.Tasks["usage"].LastRunAt != nil {
		t.Fatal("reverification or adoption restarted collection after recovery", status, err)
	}
}

func TestStreamLightOverwriteAndRecoveryCopy(t *testing.T) {
	f := setup(t)
	seedEveryBusinessTable(t, f)
	ctx := context.Background()
	exec(t, f.pool, `UPDATE notifications SET state='queued',reason='QUEUED',started_at=NULL,finished_at=NULL`)
	busy, err := f.s.export(ctx, f.token, id(t), true, lightScope)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, f.pool, `UPDATE notifications SET state='unknown',reason='WORKER_INTERRUPTED',started_at=clock_timestamp(),finished_at=clock_timestamp()`)
	blocked, err := f.s.preflightStream(ctx, f.token, id(t), nil, busy.ID)
	if err != nil || blocked.State != "blocked" || !slices.Contains(blocked.Blockers, "BACKUP_MAIL_ACTIVE") ||
		!slices.Contains(blocked.Blockers, "WEEKLY_WALLET_HISTORY_CHANGED") || blocked.BeforeArchiveID != nil {
		t.Fatal("light archive lost source blockers or current protected history", blocked.Blockers, err)
	}
	exec(t, f.pool, `DELETE FROM weekly_wallet_issuance_phases; DELETE FROM weekly_wallet_issuances;
	 DELETE FROM weekly_wallet_groups; DELETE FROM weekly_wallet_allocations`)
	exec(t, f.pool, `UPDATE usage_capture_facts SET fact=fact || jsonb_build_object('wide',repeat('x',1300000))`)
	otherToken := login(t, f, f.admin.Username)
	archive, err := f.s.export(ctx, f.token, id(t), true, lightScope)
	if err != nil || len(archive.Tables) != len(lightTables) {
		t.Fatal("light export", archive.Tables, err)
	}
	raw := downloadBytes(t, f, archive.ID, "")
	planID := id(t)
	plan, err := f.s.preflightFile(ctx, f.token, planID, bytes.NewReader(raw))
	if err != nil || plan.State != "ready" || plan.BeforeArchiveID == nil || len(plan.ClearedTables) != len(businessTables)-len(lightTables) {
		t.Fatal("light preflight", plan.State, plan.Blockers, err)
	}
	for _, name := range []string{"usage_capture_facts", "quota_observations", weeklyWalletCycleResolutionTable} {
		found := false
		for _, table := range plan.ClearedTables {
			found = found || table.Name == name && table.Rows == "1"
		}
		if !found {
			t.Fatal("missing actual cleanup count", name)
		}
	}
	again, err := f.s.preflightFile(ctx, f.token, planID, bytes.NewReader(raw))
	if err != nil || *again.BeforeArchiveID != *plan.BeforeArchiveID {
		t.Fatal("reused preflight created another copy", err)
	}
	if _, err = f.s.preflightFile(ctx, f.token, planID, bytes.NewReader(append(bytes.Clone(raw), 0))); !errors.Is(err, auth.ErrConflict) {
		t.Fatal("a changed upload reused the preflight", err)
	}
	input := ApplyInput{plan.ID, plan.TargetBasis, true}
	if _, err = f.s.Apply(ctx, f.token, input); !errors.Is(err, auth.ErrConflict) {
		t.Fatal("restore did not require copy transfer proof", err)
	}
	before := downloadBytes(t, f, *plan.BeforeArchiveID, plan.ID)
	if len(before) <= frameSize {
		t.Fatal("wide business row was not included")
	}
	if _, err = f.s.Apply(ctx, otherToken, input); !errors.Is(err, auth.ErrConflict) {
		t.Fatal("different session reused transfer proof", err)
	}
	applied, err := f.s.Apply(ctx, f.token, input)
	if err != nil || applied.State != "applied" {
		t.Fatal("light overwrite", applied.State, applied.Reason, err)
	}
	var resolutions int
	if err = f.pool.QueryRow(ctx, `SELECT count(*) FROM weekly_wallet_cycle_resolutions`).Scan(&resolutions); err != nil || resolutions != 0 {
		t.Fatal("light overwrite retained cycle decisions", resolutions, err)
	}
	var usage, observations, bindings int
	if err = f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM usage_capture_facts),
		(SELECT count(*) FROM quota_observations),(SELECT count(*) FROM participant_bindings)`).Scan(&usage, &observations, &bindings); err != nil ||
		usage != 0 || observations != 0 || bindings != 1 {
		t.Fatal("wrong historical cleanup or retained binding", usage, observations, bindings, err)
	}
	f.token = login(t, f, f.admin.Username)
	rollback, err := f.s.preflightFile(ctx, f.token, id(t), bytes.NewReader(before))
	if err != nil || rollback.State != "ready" || rollback.BeforeArchiveID == nil {
		t.Fatal("full recovery copy", rollback.Blockers, err)
	}
	downloadBytes(t, f, *rollback.BeforeArchiveID, rollback.ID)
	applied, err = f.s.Apply(ctx, f.token, ApplyInput{rollback.ID, rollback.TargetBasis, true})
	if err != nil || applied.State != "applied" {
		t.Fatal("recovery copy apply", applied.State, applied.Reason, err)
	}
	var width int
	var amount string
	if err = f.pool.QueryRow(ctx, `SELECT length(fact->>'wide'),fact->>'actual_cost' FROM usage_capture_facts`).Scan(&width, &amount); err != nil ||
		width != 1300000 || amount != "12345678901234567890.1234567890123456789" {
		t.Fatal("wide row or exact amount was lost", width, amount, err)
	}
}

func TestStreamUploadFailureLeavesNoPayloadOrPlan(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	seedEveryBusinessTable(t, f)
	exec(t, f.pool, `UPDATE usage_capture_facts SET fact=fact || jsonb_build_object('wide',repeat('x',1300000))`)
	archive, err := f.s.export(ctx, f.token, id(t), true, fullScope)
	if err != nil {
		t.Fatal(err)
	}
	raw := downloadBytes(t, f, archive.ID, "")
	if len(raw) < frameSize {
		t.Fatal("fixture must cross a stored chunk boundary")
	}
	fail := func(reader io.Reader, want error) {
		t.Helper()
		planID := id(t)
		if _, err := f.s.preflightFile(ctx, f.token, planID, reader); !errors.Is(err, want) {
			t.Fatal("upload did not return the expected failure", want, err)
		}
		if _, err := f.s.GetPlan(ctx, f.token, planID); !errors.Is(err, auth.ErrNotFound) {
			t.Fatal("failed upload published a restore plan", err)
		}
		var payloads int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM backup_blobs`).Scan(&payloads); err != nil || payloads != 1 {
			t.Fatal("failed upload retained a payload", payloads, err)
		}
	}
	max := f.s.MaxBytes
	f.s.MaxBytes = int64(len(raw) - 1)
	fail(bytes.NewReader(raw), ErrLimit)
	f.s.MaxBytes = max
	unknown := bytes.Clone(raw[:len(streamHeader)])
	unknown[len(unknown)-2] = '9'
	fail(bytes.NewReader(unknown), ErrSchema)
	fail(io.MultiReader(bytes.NewReader(raw[:len(raw)-20]), canceledRead{}), context.Canceled)
	f.s.MaxBytes = int64(len(raw))
	exec(t, f.pool, `UPDATE notifications SET state='queued',reason='QUEUED',started_at=NULL,finished_at=NULL`)
	atLimit, err := f.s.preflightFile(ctx, f.token, id(t), bytes.NewReader(raw))
	if err != nil || atLimit.State != "blocked" || atLimit.SourceBytes == nil || *atLimit.SourceBytes != strconv.Itoa(len(raw)) ||
		!slices.Contains(atLimit.Blockers, "MAIL_ACTIVE") || atLimit.BeforeArchiveID != nil {
		t.Fatal("exact-size upload did not reach target state validation", atLimit.State, err)
	}
}

type canceledRead struct{}

func (canceledRead) Read([]byte) (int, error) { return 0, context.Canceled }
