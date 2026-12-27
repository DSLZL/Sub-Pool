package connection

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"sub-pool/backend/internal/auth"
)

const scheduledWalletDue = `FROM participants p
	JOIN participant_bindings b ON b.participant_id=p.id AND b.ended_at IS NULL AND b.source_id=$1
	LEFT JOIN LATERAL (
		SELECT attempted_at+make_interval(secs => CASE WHEN $3::int=60
			AND snapshot#>>'{field_authority,state}'='available' AND snapshot#>>'{read,state}'='available'
			AND snapshot#>>'{balance,state}'='reported' AND snapshot#>>'{frozen_balance,state}'='reported'
			THEN $5::int ELSE $3 END) AS due_at FROM wallet_reads
		WHERE binding_id=b.id AND connection_revision=$2 AND "trigger"='scheduled'
		ORDER BY attempted_at DESC,id DESC LIMIT 1
	) w ON true
	WHERE p.enabled`

func walletSamplingAvailable(c storedConfig) bool {
	return walletSourceBlocker(c) == ""
}

type scheduledWalletWork struct {
	config       storedConfig
	member       Participant
	policy       string
	claim        collectorClaim
	preflightDue bool
}

func (s *Service) nextScheduledWallet(ctx context.Context, now time.Time) (scheduledWalletWork, error) {
	var work scheduledWalletWork
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return work, err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorGeneration(ctx, tx); err != nil {
		return work, err
	}
	policy, err := readMonitoringConfig(ctx, tx, false)
	if err != nil || !policy.Enabled {
		return work, err
	}
	c, err := s.config(ctx, tx, false)
	if err != nil || !walletSamplingAvailable(c) {
		return work, err
	}
	var id string
	err = tx.QueryRow(ctx, `SELECT p.id `+scheduledWalletDue+`
		AND (w.due_at IS NULL OR w.due_at<=$4)
		ORDER BY w.due_at NULLS FIRST,p.id LIMIT 1`, c.SourceID, c.Revision, policy.IntervalSeconds, now, automaticMinuteInterval.Seconds()).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return work, nil
	}
	if err != nil {
		return work, err
	}
	member, err := readParticipant(ctx, tx, id, c, false, true)
	if err != nil || !member.Enabled || !member.SourceCurrent || member.Binding.EndedAt != nil {
		return work, err
	}
	preflight, err := readWeeklyWalletPreflight(ctx, tx, c)
	if err != nil {
		return work, err
	}
	due := preflight.CheckedAt == nil || preflight.CheckedAt.After(now) ||
		now.Sub(*preflight.CheckedAt) >= time.Duration(policy.IntervalSeconds)*time.Second
	claim, err := claimCollectorWork(ctx, tx, "wallet_sample", member.Binding.ID)
	if err != nil {
		return work, err
	}
	if err = tx.Commit(ctx); err != nil {
		return work, err
	}
	return scheduledWalletWork{config: c, member: member, policy: policy.Revision, claim: claim, preflightDue: due}, nil
}

func (s *Service) processScheduledWallet(ctx context.Context) (_ bool, runErr error) {
	release, err := s.Runtime.Enter(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	work, err := s.nextScheduledWallet(ctx, s.monitoringNow())
	if err != nil || work.member.ID == "" {
		return false, err
	}
	defer s.releaseCollectorClaim(ctx, work.claim)
	ctx = withCollectorClaim(ctx, work.claim)
	c, p := work.config, work.member
	read := newWalletRead(c, p)
	read.AttemptedAt = s.monitoringNow().Truncate(time.Microsecond)
	var reason string
	defer func() { s.recordBackgroundAttempt(ctx, backgroundWallet, c, read.AttemptedAt, reason, runErr) }()
	kind, secret, err := s.decrypt(c)
	if err != nil {
		return true, err
	}
	network, stop := context.WithTimeout(allowUpstreamWait(ctx), 3*time.Second)
	read.FieldAuthority = s.nativeWalletAuthority(network, c, p, kind, secret)
	s.readNativeWalletProfile(network, c, p, kind, secret, &read)
	stop()
	switch {
	case read.FieldAuthority.State != "available":
		reason = read.FieldAuthority.Reason
	case read.Read.State != "available":
		reason = read.Read.Reason
	case read.Balance.Value == nil || read.FrozenBalance.Value == nil:
		reason = "WALLET_FIELDS_UNVERIFIED"
	}
	if err = s.saveBackgroundWalletRead(ctx, work.policy, &read, "scheduled"); err != nil {
		return true, err
	}
	if work.preflightDue && read.ID != "" {
		started := s.monitoringNow()
		probe, stop := context.WithTimeout(allowUpstreamWait(ctx), 3*time.Second)
		blocker := s.weeklyWalletWriteBlocker(probe, c, kind, secret, true)
		stop()
		s.recordWeeklyWalletPreflight(ctx, c, started, blocker)
	}
	return true, nil
}

func (s *Service) saveBackgroundWalletRead(ctx context.Context, policyRevision string, read *WalletRead, trigger string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(ctx, tx); err != nil {
		return err
	}
	if err = lockWallet(ctx, tx, read.ParticipantID); err != nil {
		return err
	}
	policy, err := readMonitoringConfig(ctx, tx, false)
	if err != nil || !policy.Enabled || policy.Revision != policyRevision {
		return err
	}
	c, p, err := s.walletReferences(ctx, tx, WalletExpected{
		ParticipantID: read.ParticipantID, ParticipantRevision: read.ParticipantRevision,
		BindingID: read.BindingID, SourceID: read.SourceID, ConnectionRevision: read.ConnectionRevision,
	})
	if errors.Is(err, auth.ErrConflict) || errors.Is(err, auth.ErrNotFound) {
		return nil
	}
	if err != nil || !p.Enabled || !walletSamplingAvailable(c) {
		return err
	}
	latest, err := latestWalletRead(ctx, tx, p.ID, p.Binding.ID, false)
	if err != nil || latest != nil && !latest.AttemptedAt.Before(read.AttemptedAt) {
		return err
	}
	if err = saveWalletRead(ctx, tx, read, trigger); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
