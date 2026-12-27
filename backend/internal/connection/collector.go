package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/notifications"
	"sub-pool/backend/internal/telemetry"
)

const collectorLock int64 = 0x53503241434f4c4c

func collectorPause(ctx context.Context) bool {
	return waitCollector(ctx, 2*time.Second, nil)
}

func waitCollector(ctx context.Context, delay time.Duration, wake <-chan struct{}) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-wake:
		return true
	case <-timer.C:
		return true
	}
}

// RunCollector owns one database session lock; browser lifetime never drives collection.
func (s *Service) RunCollector(ctx context.Context) {
	slog.Info("background worker started", "worker", "collector")
	defer slog.Info("background worker stopped", "worker", "collector")
	defer s.Heartbeat.Clear()
	for ctx.Err() == nil {
		conn, err := s.pool.Acquire(ctx)
		if err != nil {
			s.Heartbeat.Clear()
			if ctx.Err() == nil {
				telemetry.Error(ctx, "collector_database", err)
			}
			if !collectorPause(ctx) {
				return
			}
			continue
		}
		var leader bool
		err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, collectorLock).Scan(&leader)
		if err == nil && leader {
			err = s.collectorLeader(ctx, conn)
		} else if err == nil {
			s.Heartbeat.Beat()
			slog.Debug("background worker waiting for leadership", "worker", "collector")
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if leader {
			if _, unlockErr := conn.Exec(cleanup, `SELECT pg_advisory_unlock($1)`, collectorLock); unlockErr != nil {
				_ = conn.Conn().Close(cleanup)
			}
		}
		cancel()
		conn.Release()
		if err != nil && ctx.Err() == nil {
			s.Heartbeat.Clear()
			telemetry.Error(ctx, "collector_cycle", err)
		}
		if !collectorPause(ctx) {
			return
		}
	}
}

func (s *Service) collectorLeader(ctx context.Context, conn *pgxpool.Conn) error {
	generation, err := newAttemptID()
	if err != nil {
		return err
	}
	release, err := s.Runtime.Enter(ctx)
	if err != nil {
		return err
	}
	err = startCollectorGeneration(ctx, conn, generation)
	if err == nil {
		defer func() {
			s.Heartbeat.Clear()
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			if err := stopCollectorGeneration(cleanup, conn, generation); err != nil {
				telemetry.Error(cleanup, "collector_generation_stop", err)
			}
		}()
		err = telemetry.RunStep(ctx, "collection_recovery", func() error { return recoverCollections(ctx, conn) })
	}
	if err == nil {
		err = telemetry.RunStep(ctx, "maintenance_recovery", func() error { return recoverMaintenance(ctx, conn) })
	}
	release()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.WithValue(ctx, collectorGenerationKey{}, generation))
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	quotaReady := make(chan struct{}, 2)
	start := func(count int, name string, run func(context.Context) (bool, error)) {
		var wake <-chan struct{}
		if name == "collection" {
			wake = quotaReady
		}
		for range count {
			workers.Go(func() {
				for ctx.Err() == nil {
					worked, err := telemetry.RunJob(ctx, name, func() (bool, error) { return run(ctx) })
					if errors.Is(err, errCollectorSuperseded) {
						cancel()
						return
					}
					if (!worked || err != nil) && !waitCollector(ctx, 2*time.Second, wake) {
						return
					}
				}
			})
		}
	}
	start(2, "collection", s.collectQuota)
	start(2, "usage_day", func(ctx context.Context) (bool, error) { return s.processUsageDay(ctx, s.pool) })
	start(1, "read_projection", s.processReadProjections)
	start(1, "wallet_sample", s.processScheduledWallet)
	start(1, "allowances", s.processAllowance)
	start(1, "wallet_recommendations", s.processWeeklyWalletRecommendation)

	// A cursor returns empty at the end of a pass. Only then wait for new evidence.
	scan := func(name string, next func(context.Context, string) (string, error)) {
		var after string
		start(1, name, func(ctx context.Context) (bool, error) {
			id, err := next(ctx, after)
			worked := id != "" && id != after
			after = id
			return worked, err
		})
	}
	scan("native_weekly_estimates", s.processNativeWeekly)
	scan("weekly_wallet_usage", s.processWeeklyWalletUsage)
	scan("weekly_wallet", s.processWeeklyWallet)
	scan("wallet_notifications", s.processNativeWalletNotifications)
	var nextOperations time.Time
	start(1, "operations", func(ctx context.Context) (bool, error) {
		if time.Now().Before(nextOperations) {
			return false, nil
		}
		nextOperations = time.Now().Add(15 * time.Second)
		return s.processOperations(ctx)
	})
	recoverDispatch := true
	start(1, "collector_administration", func(ctx context.Context) (bool, error) {
		var err error
		worked, err := s.collectorAdministration(ctx, recoverDispatch)
		if err == nil {
			recoverDispatch = false
		}
		return worked, err
	})
	for ctx.Err() == nil {
		step, stop := context.WithTimeout(ctx, 6*time.Second)
		var schedule quotaSchedule
		err := s.collectorCycle(step, conn, &schedule)
		stop()
		if err != nil {
			return err
		}
		s.Heartbeat.Beat()
		for range min(schedule.queued, cap(quotaReady)) {
			select {
			case quotaReady <- struct{}{}:
			default:
			}
		}
		delay := 2 * time.Second
		if !schedule.next.IsZero() {
			delay = min(delay, max(0, schedule.next.Sub(s.monitoringNow())))
		}
		if !waitCollector(ctx, delay, nil) {
			break
		}
	}
	return ctx.Err()
}

type quotaSchedule struct {
	next   time.Time
	queued int
}

func (s *Service) collectorCycle(ctx context.Context, conn *pgxpool.Conn, schedule *quotaSchedule) error {
	release, err := s.Runtime.Enter(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err = telemetry.RunStep(ctx, "collection_schedule", func() error { return s.scheduleCollections(ctx, conn, schedule) }); err != nil {
		return err
	}
	_, err = conn.Exec(ctx, `UPDATE monitoring_worker SET heartbeat_at=clock_timestamp() WHERE singleton`)
	return err
}

func (s *Service) collectQuota(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	release, err := s.Runtime.Enter(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	return s.processCollection(ctx, s.pool)
}

func (s *Service) collectorAdministration(ctx context.Context, recoverDispatch bool) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	release, err := s.Runtime.Enter(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	if recoverDispatch {
		if err = telemetry.RunStep(ctx, "dispatch_recovery", func() error { return s.recoverDispatchIntents(ctx, true) }); err != nil {
			return false, err
		}
	}
	if err = telemetry.RunStep(ctx, "pricing_recovery", func() error { return s.recoverPricingIntents(ctx) }); err != nil {
		return false, err
	}
	maintained, err := telemetry.RunJob(ctx, "maintenance", func() (bool, error) { return s.processMaintenance(ctx, s.pool) })
	if err != nil {
		return false, err
	}
	dispatched, err := telemetry.RunJob(ctx, "dispatch_restore", func() (bool, error) { return s.processDispatchDue(ctx) })
	return maintained || dispatched, err
}

func recoverCollections(ctx context.Context, conn *pgxpool.Conn) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `UPDATE collection_jobs SET state='interrupted',reason='WORKER_INTERRUPTED',finished_at=$1 WHERE state='running' RETURNING `+jobColumns, time.Now().UTC())
	if err != nil {
		return err
	}
	jobs := []CollectionJob{}
	for rows.Next() {
		j, scanErr := scanJob(rows)
		if scanErr != nil {
			err = scanErr
			break
		}
		jobs = append(jobs, j)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if err = collectionAudit(ctx, tx, j, nil, "unknown", "collection.result"); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Service) scheduleCollections(ctx context.Context, conn *pgxpool.Conn, schedule *quotaSchedule) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(ctx, tx); err != nil {
		return err
	}
	var setup string
	if err = tx.QueryRow(ctx, `SELECT setup_state FROM monitoring_worker WHERE singleton`).Scan(&setup); err != nil {
		return err
	}
	pending := setup == monitoringSetupPending
	policy, err := readMonitoringConfig(ctx, tx, pending)
	if err != nil {
		return err
	}
	if !policy.Enabled && !pending {
		return tx.Commit(ctx)
	}
	c, err := s.config(ctx, tx, false)
	if err != nil {
		return err
	}
	if pending {
		policy, err = s.enableMonitoringDefaults(ctx, tx, policy, c)
		if err != nil {
			return err
		}
		if !policy.Enabled {
			return tx.Commit(ctx)
		}
	}
	accounts, err := loadCollectionAccounts(ctx, tx, c, true, []string{})
	if err != nil {
		return err
	}
	due := []storedAccount{}
	now := s.monitoringNow()
	accounts = slices.DeleteFunc(accounts, func(a storedAccount) bool {
		return !a.Monitoring || !a.SourceCurrent || a.SourceMode != "passive" || a.IdentityState != "verified"
	})
	history, err := readCollectionHistories(ctx, tx, collectionAccountIDs(accounts))
	if err != nil {
		return err
	}
	for _, a := range accounts {
		next := s.nextCollection(now, policy, a, c, history[a.ID])
		if next != nil && !next.After(now) {
			due = append(due, a)
		} else if next != nil && (schedule.next.IsZero() || next.Before(schedule.next)) {
			schedule.next = *next
		}
		if len(due) == 100 {
			break
		}
	}
	if len(due) > 0 {
		_, err = s.queueRun(ctx, tx, "scheduled", nil, nil, false, policy, c, due)
		schedule.queued = len(due)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	return err
}

func (s *Service) finishCollection(ctx context.Context, tx pgx.Tx, j CollectionJob, state, reason string, check *Check, snapshot *QuotaSnapshot, authorize func() error) error {
	now := s.monitoringNow().Truncate(time.Microsecond)
	var body []byte
	var err error
	if check != nil {
		body, err = json.Marshal(check)
		if err != nil {
			return err
		}
	}
	var retryAfter *time.Time
	if j.StartedAt != nil {
		until := j.StartedAt.Add(60 * time.Second)
		retryAfter = &until
	}
	if check != nil && check.retryAfter != nil && (retryAfter == nil || check.retryAfter.After(*retryAfter)) {
		retryAfter = check.retryAfter
	}
	result, err := tx.Exec(ctx, `UPDATE collection_jobs SET state=$2,reason=$3,read_check=$4,finished_at=$5,retry_after=$6
		WHERE id=$1 AND state='running' AND started_at=$7`, j.ID, state, reason, body, now, retryAfter, j.StartedAt)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return auth.ErrConflict
	}
	if snapshot != nil && state == "succeeded" {
		encoded, err := json.Marshal(snapshot)
		if err != nil {
			return err
		}
		var observationID int64
		if err = tx.QueryRow(ctx, `INSERT INTO quota_observations(job_id,account_id,received_at,snapshot) VALUES ($1,$2,$3,$4) RETURNING id`,
			j.ID, j.AccountID, snapshot.ReceivedAt, encoded).Scan(&observationID); err != nil {
			return err
		}
		if j.SourceMode == "passive" && reason == "VERIFIED_PASSIVE_SNAPSHOT" {
			if err := recordWeeklyProjection(ctx, tx, observationID, j, *snapshot); err != nil {
				return err
			}
		}
	}
	outcome := "failed"
	switch state {
	case "succeeded":
		outcome = "succeeded"
	case "skipped":
		outcome = "denied"
	case "conflict":
		outcome = "conflict"
	case "interrupted":
		outcome = "unknown"
	}
	if err = collectionAudit(ctx, tx, j, nil, outcome, "collection.result"); err != nil {
		return err
	}
	if state == "failed" {
		if err = notifications.RecordCollectionFailure(ctx, tx, j.ID); err != nil {
			return err
		}
	}
	if authorize != nil {
		if err = authorize(); err != nil {
			return err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	level := slog.LevelDebug
	if state == "failed" || state == "conflict" || state == "interrupted" {
		level = slog.LevelWarn
	}
	telemetry.Log(ctx, level, "collection result", slog.String("task", "collection"), slog.String("state", state), slog.String("reason", reason))
	return nil
}

func (s *Service) processCollection(ctx context.Context, db workerDatabase) (bool, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(ctx, tx); err != nil {
		return false, err
	}
	j, err := scanJob(tx.QueryRow(ctx, `SELECT `+jobColumns+` FROM collection_jobs WHERE state='queued' ORDER BY collection_jobs.id LIMIT 1 FOR UPDATE SKIP LOCKED`))
	if errors.Is(err, pgx.ErrNoRows) {
		return false, tx.Commit(ctx)
	}
	if err != nil {
		return false, err
	}
	started := s.monitoringNow().Truncate(time.Microsecond)
	if _, err = tx.Exec(ctx, `UPDATE collection_jobs SET state='running',reason='RUNNING',started_at=$2 WHERE id=$1`, j.ID, started); err != nil {
		return false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	j.StartedAt = &started
	err = s.executeCollection(ctx, db, j)
	if errors.Is(err, auth.ErrConflict) {
		return true, nil
	}
	if err != nil && collectorGeneration(ctx) != "" && !errors.Is(err, errCollectorSuperseded) {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		tx, cleanupErr := db.Begin(cleanup)
		if cleanupErr == nil {
			defer tx.Rollback(cleanup)
			if cleanupErr = lockCollectorWork(cleanup, tx); cleanupErr == nil {
				cleanupErr = s.finishCollection(cleanup, tx, j, "interrupted", "WORKER_INTERRUPTED", nil, nil, nil)
			}
		}
		if cleanupErr != nil && !errors.Is(cleanupErr, auth.ErrConflict) {
			telemetry.Error(cleanup, "collection_interrupt", cleanupErr)
		}
	}
	return true, err
}

func (s *Service) collectionBasis(ctx context.Context, tx pgx.Tx, j CollectionJob) (c storedConfig, a storedAccount, authorize func() error, err error) {
	if err = lockCollectorWork(ctx, tx); err != nil {
		return c, a, nil, err
	}
	var claimed bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM collection_jobs WHERE id=$1 AND state='running' AND started_at=$2)`, j.ID, j.StartedAt).Scan(&claimed)
	if err != nil || !claimed {
		return c, a, nil, err
	}
	var reason string
	var selected bool
	var actor, revision *string
	err = tx.QueryRow(ctx, `SELECT reason,selected,actor_id,actor_revision::text FROM collection_runs WHERE id=$1`, j.RunID).Scan(&reason, &selected, &actor, &revision)
	if err != nil {
		return c, a, nil, err
	}
	authorize = func() error {
		if reason == "scheduled" {
			return nil
		}
		if actor == nil || revision == nil {
			return auth.ErrUnauthorized
		}
		_, err := s.auth.AuthorizeBackgroundAdmin(ctx, tx, *actor, *revision)
		return err
	}
	if err = authorize(); err != nil {
		if auth.BackgroundAuthorityLost(err) {
			err = s.finishCollection(ctx, tx, j, "skipped", "ACTOR_UNAVAILABLE", nil, nil, nil)
			if errors.Is(err, auth.ErrConflict) {
				err = nil
			}
		}
		return c, a, nil, err
	}
	policy, err := readMonitoringConfig(ctx, tx, false)
	if err != nil {
		return c, a, nil, err
	}
	c, err = s.config(ctx, tx, false)
	if err != nil {
		return c, a, nil, err
	}
	a, err = readManaged(ctx, tx, j.AccountID, c, true)
	if err != nil {
		return c, a, nil, err
	}
	state, why := "", ""
	switch {
	case c.SourceID == nil || *c.SourceID != j.SourceID || !a.SourceCurrent:
		state, why = "conflict", "SOURCE_CHANGED"
	case j.ConnectionRevision != c.Revision:
		state, why = "conflict", "CONNECTION_CHANGED"
	case j.AccountRevision != a.Revision:
		state, why = "conflict", "ACCOUNT_CHANGED"
	case j.PolicyRevision != policy.Revision:
		state, why = "conflict", "POLICY_CHANGED"
	case reason == "scheduled" && !policy.Enabled || !selected && !a.Monitoring:
		state, why = "skipped", "PAUSED"
	case a.IdentityState != "verified":
		state, why = "skipped", "IDENTITY_UNVERIFIED"
	case a.SourceMode != "passive":
		state, why = "skipped", "ACTIVE_QUERY_SIDE_EFFECT"
	}
	if state != "" {
		return c, a, nil, s.finishCollection(ctx, tx, j, state, why, nil, nil, authorize)
	}
	return c, a, authorize, nil
}

func (s *Service) executeCollection(ctx context.Context, db workerDatabase, j CollectionJob) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	c, a, authorize, err := s.collectionBasis(ctx, tx, j)
	if err != nil || authorize == nil {
		return err
	}
	kind, secret, err := s.decrypt(c)
	if err != nil {
		return s.finishCollection(ctx, tx, j, "failed", "CONNECTION_UNAVAILABLE", nil, nil, authorize)
	}
	if err = authorize(); err != nil {
		if auth.BackgroundAuthorityLost(err) {
			return s.finishCollection(ctx, tx, j, "skipped", "ACTOR_UNAVAILABLE", nil, nil, nil)
		}
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	path := "/api/v1/admin/accounts/" + a.UpstreamID
	body, check := s.upstream.get(allowUpstreamWait(ctx), c.BaseURL, path, kind, secret, "quota.read", true)
	var snapshot *QuotaSnapshot
	var accountSnapshot *AccountSnapshot
	accountCheck := check
	accountCheck.ID = "accounts.read"
	observedAt := s.monitoringNow().Truncate(time.Microsecond)
	state, why := "failed", check.Reason
	if check.State == "available" {
		observed, valid := inspectAccount(body, a.UpstreamID, secret)
		if !valid {
			check = invalid(check)
			why = check.Reason
		} else if observed.identity != "verified" || !bytes.Equal(a.fingerprint, observed.fingerprint) {
			check.State, check.Reason = "unverified", "RESOURCE_IDENTITY_CHANGED"
			state, why = "conflict", check.Reason
		} else {
			accountSnapshot = &observed.AccountSnapshot
			value, valid := passiveQuota(body)
			if !valid {
				check = invalid(check)
				why = check.Reason
			} else if len(value.Windows) == 0 {
				check.State, check.Reason = "unverified", "SNAPSHOT_MISSING"
				state, why = "skipped", check.Reason
			} else {
				value.SourceID, value.ConnectionRevision, value.AccountRevision = a.SourceID, c.Revision, a.Revision
				value.ReceivedAt = ceilMicrosecond(s.monitoringNow())
				snapshot = &value
				check.Reason = "VERIFIED_PASSIVE_SNAPSHOT"
				state, why = "succeeded", check.Reason
			}
		}
	}
	tx, err = db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	_, _, authorize, err = s.collectionBasis(ctx, tx, j)
	if err != nil || authorize == nil {
		return err
	}
	if state == "conflict" {
		if _, err = tx.Exec(ctx, `UPDATE managed_accounts SET identity_state='conflict',revision=revision+1 WHERE id=$1`, a.ID); err != nil {
			return err
		}
	} else if accountSnapshot != nil {
		metadata, err := json.Marshal(accountSnapshot)
		if err != nil {
			return err
		}
		read, err := json.Marshal(accountCheck)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE managed_accounts SET snapshot=$2,read_check=$3,last_attempt_at=$4,
			observed_at=$5,observed_connection_revision=$6 WHERE id=$1 AND last_attempt_at<=$4`,
			a.ID, metadata, read, j.StartedAt, observedAt, c.Revision); err != nil {
			return err
		}
	}
	return s.finishCollection(ctx, tx, j, state, why, &check, snapshot, authorize)
}
