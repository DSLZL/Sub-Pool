package connection

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"sub-pool/backend/internal/notifications"
)

func (s *Service) readBackgroundTasks(ctx context.Context, tx pgx.Tx, policy MonitoringConfig, c storedConfig, quotaNext *time.Time) (map[string]BackgroundTask, error) {
	usable := c.SourceID != nil && c.CredentialSet && c.SecretStorageAvailable && !c.reverificationRequired
	now := time.Now().UTC()
	quota, err := backgroundCollectionStatus(ctx, tx, policy, c, usable, quotaNext)
	if err != nil {
		return nil, err
	}
	usage, err := backgroundUsageStatus(ctx, tx, policy, c, usable, now)
	if err != nil {
		return nil, err
	}
	wallet, err := backgroundWalletStatus(ctx, tx, policy, c, now)
	if err != nil {
		return nil, err
	}
	estimate, err := backgroundEstimateStatus(ctx, tx, policy, c, usable, now)
	if err != nil {
		return nil, err
	}
	issuance, err := backgroundIssuanceStatus(ctx, tx, policy, c, usable)
	if err != nil {
		return nil, err
	}
	return map[string]BackgroundTask{
		backgroundCollection: quota, backgroundUsage: usage, backgroundWallet: wallet,
		backgroundEstimate: estimate, backgroundIssuance: issuance,
	}, nil
}

func backgroundCollectionStatus(ctx context.Context, tx pgx.Tx, policy MonitoringConfig, c storedConfig, usable bool, next *time.Time) (BackgroundTask, error) {
	if c.SourceID == nil {
		return backgroundTaskState(policy.Enabled, false, nil), nil
	}
	var started, failed, queued *time.Time
	var reason string
	err := tx.QueryRow(ctx, `SELECT
		(SELECT max(started_at) FROM collection_jobs WHERE source_id=$1 AND connection_revision=$2),
		failure.finished_at,COALESCE(failure.reason,''),
		(SELECT min(queued_at) FROM collection_jobs WHERE source_id=$1 AND connection_revision=$2 AND state='queued')
		FROM (SELECT 1) AS base
		LEFT JOIN LATERAL (
			SELECT finished_at,reason FROM collection_jobs WHERE source_id=$1 AND connection_revision=$2 AND started_at IS NOT NULL
			AND (state IN ('failed','interrupted') OR state='conflict' AND reason='RESOURCE_IDENTITY_CHANGED')
			ORDER BY finished_at DESC,id DESC LIMIT 1
		) failure ON true`, *c.SourceID, c.Revision).Scan(&started, &failed, &reason, &queued)
	if !usable {
		next, queued = nil, nil
	}
	if queued != nil && (next == nil || queued.Before(*next)) {
		next = queued
	}
	task := backgroundTaskState(policy.Enabled || queued != nil, false, next)
	task.LastRunAt = utc(started)
	if failed != nil {
		task.LastError = &BackgroundTaskError{At: failed.UTC(), Code: safeBackgroundReason(reason)}
	}
	return task, err
}

func backgroundUsageStatus(ctx context.Context, tx pgx.Tx, policy MonitoringConfig, c storedConfig, usable bool, now time.Time) (BackgroundTask, error) {
	enabled := policy.Enabled && policy.UsageEnabled
	if !usable {
		return backgroundTaskState(enabled, false, nil), nil
	}
	var next *time.Time
	err := tx.QueryRow(ctx, `SELECT min(CASE WHEN j.reason='DAY_OPEN' THEN
		LEAST(j.retry_at,(j.day+1)::timestamp AT TIME ZONE 'UTC') ELSE j.retry_at END) `+usageDayWork,
		*c.SourceID, enabled, c.Revision, policy.Enabled).Scan(&next)
	if err != nil {
		return BackgroundTask{}, err
	}
	if enabled && policy.UsageEnabledAt != nil {
		var daily *time.Time
		err = tx.QueryRow(ctx, `SELECT min(GREATEST(d.day::timestamp AT TIME ZONE 'UTC',$4::timestamptz)) `+usageDayScheduleCandidates,
			*c.SourceID, c.Revision, policy.UsageEnabledAt.UTC().Truncate(24*time.Hour), now).Scan(&daily)
		if err != nil {
			return BackgroundTask{}, err
		}
		if daily != nil && (next == nil || daily.Before(*next)) {
			next = daily
		}
	}
	return backgroundTaskState(enabled || next != nil, false, next), nil
}

func backgroundWalletStatus(ctx context.Context, tx pgx.Tx, policy MonitoringConfig, c storedConfig, now time.Time) (BackgroundTask, error) {
	source := nativeFinancialSource(c)
	if !policy.Enabled || source == "" {
		return backgroundTaskState(policy.Enabled, false, nil), nil
	}
	revision, preferences, err := notifications.ReadNativePolicy(ctx, tx, source)
	if err != nil {
		return BackgroundTask{}, err
	}
	if !preferences.BalanceLow && !preferences.RecommendationChanged {
		return backgroundTaskState(false, false, nil), nil
	}
	var next *time.Time
	err = tx.QueryRow(ctx, `SELECT min(due.due_at) `+nativeWalletNotificationSchedule,
		source, revision, c.Revision, policy.IntervalSeconds, now).Scan(&next)
	return backgroundTaskState(true, false, next), err
}

func backgroundEstimateStatus(ctx context.Context, tx pgx.Tx, policy MonitoringConfig, c storedConfig, usable bool, now time.Time) (BackgroundTask, error) {
	if !policy.Enabled || !usable {
		return backgroundTaskState(policy.Enabled, false, nil), nil
	}
	var eligible bool
	var accountID *string
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 `+nativeWeeklyScheduledAccounts+`),
		(SELECT n.account_id FROM native_weekly_estimates n WHERE n.result IS NULL AND n.retry_at>$2
		AND n.account_id IN (SELECT id `+nativeWeeklyScheduledAccounts+`) ORDER BY n.retry_at,n.id LIMIT 1)`,
		*c.SourceID, now).Scan(&eligible, &accountID)
	if err != nil || accountID == nil {
		return backgroundTaskState(true, eligible, nil), err
	}
	// Confirm the queue head against the same observation and checkpoint rules as the worker.
	a, err := readManaged(ctx, tx, *accountID, c, false)
	if err != nil {
		return BackgroundTask{}, err
	}
	view, plan, err := readNativeWeeklyPlan(ctx, tx, a, c, policy, now)
	if err != nil || len(plan.Points) == 0 || view.State == "source_stale" {
		return backgroundTaskState(true, eligible, nil), err
	}
	pending, latest, err := readNativeWeeklyWork(ctx, tx, a.ID, plan.key())
	if err != nil || pending == nil || pending.Work.Local == nil || !pending.Retry.After(now) ||
		pending.Work.Plan.CostVersion != plan.CostVersion ||
		pending.Work.State == "no_cost" || pending.Work.State == "cost_unavailable" {
		return backgroundTaskState(true, eligible, nil), err
	}
	matches, err := plan.includesSaved(ctx, tx, pending.Work.Plan, false)
	if err != nil || !matches {
		return backgroundTaskState(true, eligible, nil), err
	}
	if latest != nil && plan.sameCheckpoints(latest.Work.Plan) && plan.includesCompleted(latest.Work.Plan) {
		current, err := nativeWeeklyLocalCurrent(ctx, tx, a, c, latest.Work)
		if err != nil || current {
			return backgroundTaskState(true, eligible, nil), err
		}
	}
	return backgroundTaskState(true, eligible, &pending.Retry), nil
}

func backgroundIssuanceStatus(ctx context.Context, tx pgx.Tx, policy MonitoringConfig, c storedConfig, usable bool) (BackgroundTask, error) {
	if !policy.Enabled {
		return backgroundTaskState(false, false, nil), nil
	}
	var enabled, eligible bool
	err := tx.QueryRow(ctx, `WITH active AS (SELECT p.id,p.revision FROM pools p WHERE `+weeklyWalletWorkerPools+`)
		SELECT EXISTS(SELECT 1 FROM active),$2 AND EXISTS(
			SELECT 1 FROM active p JOIN pool_contracts pc ON pc.pool_id=p.id AND pc.revision=p.revision AND pc.enabled
			JOIN pool_contract_participants m ON m.contract_id=pc.id
			JOIN participants x ON x.id=m.participant_id AND x.enabled AND x.deleted_at IS NULL
			JOIN participant_bindings b ON b.id=m.binding_id AND b.participant_id=x.id AND b.ended_at IS NULL AND b.source_id=$1
		)`, c.SourceID, usable).Scan(&enabled, &eligible)
	return backgroundTaskState(enabled, eligible, nil), err
}
