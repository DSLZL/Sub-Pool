package connection

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/telemetry"
	"sub-pool/backend/internal/timeutil"
)

type walletWritePreflight struct {
	CheckedAt     *time.Time           `json:"checked_at"`
	BlockedReason *weeklyIssuanceBlock `json:"blocked_reason"`
	busyUntil     *time.Time
}

func walletSourceBlocker(c storedConfig) weeklyIssuanceBlock {
	switch {
	case c.reverificationRequired:
		return "CONNECTION_REVERIFICATION_REQUIRED"
	case c.SourceID == nil || !c.CredentialSet:
		return "CONNECTION_NOT_CONFIGURED"
	case !c.SecretStorageAvailable:
		return "SECRET_STORAGE_UNAVAILABLE"
	default:
		return ""
	}
}

func readWeeklyWalletPreflight(ctx context.Context, tx pgx.Tx, c storedConfig) (walletWritePreflight, error) {
	var out walletWritePreflight
	var reason *string
	err := tx.QueryRow(ctx, `SELECT (background_results #>> '{weekly_wallet_preflight,checked_at}')::timestamptz,
		background_results #>> '{weekly_wallet_preflight,blocked_reason}',
		(background_results #>> '{weekly_wallet_preflight,busy_until}')::timestamptz
		FROM monitoring_worker WHERE singleton
		AND background_results #>> '{weekly_wallet_preflight,source_id}'=$1
		AND background_results #>> '{weekly_wallet_preflight,connection_revision}'=$2`, c.SourceID, c.Revision).
		Scan(&out.CheckedAt, &reason, &out.busyUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	out.CheckedAt = timeutil.UTC(out.CheckedAt)
	if reason != nil {
		blocker := weeklyIssuanceBlock(*reason)
		out.BlockedReason = &blocker
	}
	return out, err
}

func saveWeeklyWalletPreflight(ctx context.Context, tx pgx.Tx, c storedConfig, checked time.Time, reason weeklyIssuanceBlock) error {
	_, err := tx.Exec(ctx, `UPDATE monitoring_worker SET background_results=jsonb_set(background_results,'{weekly_wallet_preflight}',
		jsonb_build_object('source_id',$1::text,'connection_revision',$2::text,'checked_at',$3::timestamptz,
			'blocked_reason',NULLIF($4::text,''),'busy_until',CASE WHEN $4='UPSTREAM_BUSY' THEN clock_timestamp()+interval '4 seconds' END))
		WHERE singleton AND EXISTS(SELECT 1 FROM connection_config WHERE singleton AND source_id=$1 AND revision::text=$2 FOR SHARE)
		AND (background_results #>> '{weekly_wallet_preflight,source_id}' IS DISTINCT FROM $1
			OR background_results #>> '{weekly_wallet_preflight,connection_revision}' IS DISTINCT FROM $2
			OR (background_results #>> '{weekly_wallet_preflight,checked_at}')::timestamptz <= $3)`,
		c.SourceID, c.Revision, checked.Truncate(time.Microsecond), string(reason))
	return err
}

func (s *Service) recordWeeklyWalletPreflight(ctx context.Context, c storedConfig, checked time.Time, reason weeklyIssuanceBlock) {
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 500*time.Millisecond)
	defer cancel()
	tx, err := s.pool.Begin(write)
	if err != nil {
		telemetry.Error(ctx, "weekly_wallet_preflight", err)
		return
	}
	defer tx.Rollback(write)
	if err = lockCollectorWork(write, tx); err == nil {
		err = saveWeeklyWalletPreflight(write, tx, c, checked, reason)
	}
	if err == nil {
		err = tx.Commit(write)
	}
	if err != nil && !errors.Is(err, errCollectorSuperseded) {
		telemetry.Error(ctx, "weekly_wallet_preflight", err)
	}
}

func (s *Service) recordWeeklyWalletReadFailure(ctx context.Context, env weeklyWalletGroupEnvironment, attemptedAt time.Time) {
	read := newWalletRead(env.config, env.member)
	read.AttemptedAt = attemptedAt
	read.Read = unknown("users.read", "WALLET_FIELDS_UNVERIFIED")
	read.Balance = walletField(nil, false, false)
	read.FrozenBalance = walletField(nil, true, false)
	write, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if err := s.saveBackgroundWalletRead(write, env.policy.Revision, &read, "manual"); err != nil && !errors.Is(err, errCollectorSuperseded) {
		telemetry.Error(ctx, "weekly_wallet_preflight", err)
	}
}

func (s *Service) weeklyWalletPreflightView(ctx context.Context, tx pgx.Tx, c storedConfig, policy MonitoringConfig) (walletWritePreflight, error) {
	if reason := walletSourceBlocker(c); reason != "" {
		return walletWritePreflight{BlockedReason: &reason}, nil
	}
	out, err := readWeeklyWalletPreflight(ctx, tx, c)
	if err != nil {
		return out, err
	}
	now := s.monitoringNow()
	var reason weeklyIssuanceBlock
	switch {
	case out.CheckedAt == nil:
		reason = "WRITE_PREFLIGHT_REQUIRED"
	case now.Before(*out.CheckedAt), now.Sub(*out.CheckedAt) > time.Duration(policy.StaleAfterSeconds)*time.Second:
		reason = "WRITE_PREFLIGHT_STALE"
	case out.BlockedReason == nil:
		return out, nil
	case *out.BlockedReason == "UPSTREAM_BUSY":
		origin, err := upstreamOrigin(c.BaseURL)
		if err != nil {
			return out, err
		}
		var cooling bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM upstream_request_budgets WHERE origin=$1 AND retry_at>$2)`, origin, now).
			Scan(&cooling)
		if err != nil {
			return out, err
		}
		if !cooling && (out.busyUntil == nil || !now.Before(*out.busyUntil)) {
			out.BlockedReason = nil
		}
		return out, nil
	default:
		return out, nil
	}
	out.BlockedReason = &reason
	return out, nil
}
