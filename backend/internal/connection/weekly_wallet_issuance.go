package connection

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/audit"
	"sub-pool/backend/internal/auth"
)

func pendingWeeklyIssuance(ctx context.Context, tx pgx.Tx, member Participant) (string, bool, error) {
	var id string
	var weekly bool
	err := tx.QueryRow(ctx, `SELECT r.id::text,
	 (EXISTS(SELECT 1 FROM weekly_wallet_issuances w WHERE w.application_id=r.id)
	  OR EXISTS(SELECT 1 FROM weekly_wallet_allocations w WHERE w.application_id=r.id)
	  OR EXISTS(SELECT 1 FROM weekly_wallet_groups w WHERE w.application_id=r.id))
	 FROM wallet_application_requests r JOIN participant_bindings b ON b.id=r.binding_id
	 WHERE b.source_id=$1 AND b.upstream_user_id=$2::text::bigint AND r.snapshot->>'unit'='native_wallet'
	  AND NOT (`+walletApplicationResolvedSQL+`)
	 ORDER BY r.id DESC LIMIT 1`, member.Binding.SourceID, member.Binding.UpstreamUserID).Scan(&id, &weekly)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return id, weekly, err
}

func (s *Service) weeklyIssuanceRecommendation(ctx context.Context, tx pgx.Tx, token string, out WeeklyWalletRecommendation) (WeeklyWalletRecommendation, weeklyWalletGroupEnvironment, error) {
	manual := &weeklyWalletManual{token: token, preview: true}
	env, ok, err := s.weeklyWalletGroupEnvironment(ctx, tx, out.ParticipantID, manual)
	if err != nil || !ok {
		return out, env, err
	}
	out.Pool = &env.pools[0]
	id, _, err := pendingWeeklyIssuance(ctx, tx, env.member)
	if err != nil {
		return out, env, err
	}
	if id != "" {
		out.State = "pending"
		return out, env, nil
	}
	entry, issues, _, _, err := s.weeklyIssuanceCandidate(ctx, tx, env, out.Pool.ID, manual)
	if err != nil {
		return out, env, err
	}
	out.State, out.Issues = entry.State, issues
	if entry.Issuance != nil {
		out.Proposal = &weeklyWalletProposal{PeriodEnd: entry.PeriodEnd, Delta: entry.Issuance.Amount, Issuance: entry.Issuance}
		if entry.basis != "" {
			out.Proposal.Basis = &entry.basis
		}
	} else if entry.State == "waiting_estimate" || entry.State == "waiting_actual_cost" {
		out.Reference, err = s.readWeeklyWalletReference(ctx, tx, env.config, env.policy, env.member, env.pools)
	}
	return out, env, err
}

func (s *Service) applyWeeklyIssuance(ctx context.Context, pool, participant string, manual *weeklyWalletManual) (_ weeklyWalletEntry, runErr error) {
	var entry weeklyWalletEntry
	var statusConfig storedConfig
	var started time.Time
	var reason string
	var claim collectorClaim
	defer func() { s.releaseCollectorClaim(ctx, claim) }()
	if manual == nil {
		defer func() { s.recordBackgroundAttempt(ctx, backgroundIssuance, statusConfig, started, reason, runErr) }()
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return entry, err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(ctx, tx); err != nil {
		return entry, err
	}
	env, active, err := s.weeklyWalletGroupEnvironment(ctx, tx, participant, manual)
	if err != nil {
		return entry, err
	}
	if !active {
		return entry, weeklyIssuanceConflict(manual)
	}
	claim, err = claimCollectorWork(ctx, tx, "issuance", nativeWalletLockKey(env.member.Binding.SourceID, env.member.Binding.UpstreamUserID))
	if errors.Is(err, pgx.ErrNoRows) {
		return entry, nil
	}
	if err != nil {
		return entry, err
	}
	ctx = withCollectorClaim(ctx, claim)
	id, weekly, err := pendingWeeklyIssuance(ctx, tx, env.member)
	if err != nil {
		return entry, err
	}
	if id != "" {
		if manual != nil {
			return entry, auth.ErrConflict
		}
		if !weekly {
			return entry, nil
		}
		out, err := scanWalletApplication(tx.QueryRow(ctx, `SELECT `+walletApplicationColumns+` FROM wallet_application_requests r WHERE r.id=$1`, id))
		if err != nil {
			return entry, err
		}
		if !weeklyReceiptUnresolved(out) || out.Details.Input.SourceID != env.member.Binding.SourceID ||
			out.Details.UpstreamUserID != env.member.Binding.UpstreamUserID {
			return entry, nil
		}
		if err = tx.Commit(ctx); err != nil {
			return entry, err
		}
		statusConfig, started = env.config, time.Now().UTC()
		out, err = s.observeWeeklyIssuance(ctx, env.config, out, "", "weekly_wallet", "")
		if out.State != "applied" {
			reason = out.Reason
		}
		return entry, err
	}
	entry, _, _, _, err = s.weeklyIssuanceCandidate(ctx, tx, env, pool, manual)
	if err != nil {
		return entry, err
	}
	if entry.State != "ready" || entry.basis == "" || manual != nil && entry.basis != manual.basis {
		return entry, weeklyIssuanceConflict(manual)
	}
	if err = tx.Commit(ctx); err != nil {
		return entry, err
	}
	c, network := env.config, allowUpstreamWait(ctx)
	statusConfig, started = c, time.Now().UTC()
	var kind, secret string
	if entry.Issuance.Amount != "0" {
		kind, secret, err = s.decrypt(c)
		if err != nil {
			return entry, err
		}
		before, frozen, verified := s.nativeWalletUserFields(network, c, kind, secret, env.member.Binding.UpstreamUserID)
		if !verified {
			reason = "WALLET_FIELDS_UNVERIFIED"
			return entry, weeklyIssuanceConflict(manual)
		}
		if !s.weeklyWalletWriteAvailable(network, c, kind, secret, true) {
			return entry, weeklyIssuanceConflict(manual)
		}
		wait, cancel := context.WithTimeout(ctx, s.upstream.readTimeout)
		err = s.upstream.waitToWrite(wait, c.BaseURL)
		cancel()
		if err != nil {
			reason = "UPSTREAM_ADMISSION_UNAVAILABLE"
			return entry, weeklyIssuanceConflict(manual)
		}
		entry.Issuance.Balance, entry.Issuance.Frozen = before, frozen
	}
	intent, err := s.persistWeeklyIssuance(ctx, pool, participant, manual, &entry, kind, secret)
	if err != nil || intent == nil {
		return entry, err
	}
	if intent.State == "unknown" {
		actor, token := "", ""
		if manual != nil {
			actor, token = intent.Details.ActorID, manual.token
		}
		out, err := s.observeWeeklyIssuance(ctx, c, *intent, actor, "weekly_wallet", token)
		if err != nil {
			return entry, err
		}
		entry.State, intent = out.State, &out
	}
	if intent.State != "applied" {
		reason = intent.Reason
	}
	return entry, nil
}

func (s *Service) persistWeeklyIssuance(ctx context.Context, pool, participant string, manual *weeklyWalletManual, entry *weeklyWalletEntry, kind, secret string) (*WalletApplication, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(ctx, tx); err != nil {
		return nil, err
	}
	if err = lockWallet(ctx, tx, participant); err != nil {
		return nil, err
	}
	env, active, err := s.weeklyWalletGroupEnvironment(ctx, tx, participant, manual)
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, weeklyIssuanceConflict(manual)
	}
	wallet := nativeWalletLockKey(env.member.Binding.SourceID, env.member.Binding.UpstreamUserID)
	if err = lockWallet(ctx, tx, wallet); err != nil {
		return nil, err
	}
	if id, _, err := pendingWeeklyIssuance(ctx, tx, env.member); err != nil || id != "" {
		if err == nil {
			err = weeklyIssuanceConflict(manual)
		}
		return nil, err
	}
	current, _, actor, grant, err := s.weeklyIssuanceCandidate(ctx, tx, env, pool, manual)
	if err != nil {
		return nil, err
	}
	if current.basis != entry.basis {
		return nil, weeklyIssuanceConflict(manual)
	}
	current.Issuance.Balance, current.Issuance.Frozen = entry.Issuance.Balance, entry.Issuance.Frozen
	*entry = current
	c := env.config
	var intent *WalletApplication
	entry.State = "applied"
	if entry.Issuance.Amount != "0" {
		out, err := makeWeeklyIssuanceIntent(ctx, tx, actor, c, env.member, *entry)
		if err != nil {
			return nil, err
		}
		entry.ApplicationID, intent, entry.State = &out.ID, &out, "pending"
	}
	if err = saveWeeklyIssuance(ctx, tx, env.member, entry); err != nil {
		return nil, err
	}
	task, outcome := "weekly_wallet", "succeeded"
	if intent != nil {
		outcome = "pending"
	}
	event := audit.Entry{
		TaskID: &task, OperationID: "weekly-wallet-issuance:" + entry.ID, Action: "pool.weekly_wallet." + entry.Phase,
		Outcome: outcome, TargetType: "participant", TargetID: participant, SourceID: c.SourceID,
	}
	if manual != nil {
		event.ActorID, event.TaskID = &actor, nil
	}
	if _, err = audit.Record(ctx, tx, event); err != nil {
		return nil, err
	}
	if intent == nil {
		if manual != nil {
			if _, err = s.auth.AuthorizeAdminSession(ctx, tx, manual.token); err != nil {
				return nil, err
			}
		}
		return nil, tx.Commit(ctx)
	}
	for _, lock := range []string{participant, wallet} {
		if _, err = tx.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 1380991564))`, lock); err != nil {
			return nil, err
		}
		defer unlockWalletSession(conn, lock)
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_lock_shared($1)`, temporaryLock); err != nil {
		return nil, err
	}
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), 2*time.Second)
		defer done()
		if _, err := conn.Exec(cleanup, `SELECT pg_advisory_unlock_shared($1)`, temporaryLock); err != nil {
			_ = conn.Conn().Close(cleanup)
		}
	}()
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}

	dispatch, err := conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer dispatch.Rollback(ctx)
	if err = lockCollectorWork(ctx, dispatch); err != nil {
		return nil, err
	}
	intent.State, intent.DispatchState, intent.Reason = "rejected", "not_dispatched", "NATIVE_WALLET_PRECONDITION_CHANGED"
	env, active, err = s.weeklyWalletGroupEnvironment(ctx, dispatch, participant, manual)
	var authorityErr error
	if err != nil {
		if !auth.BackgroundAuthorityLost(err) {
			return nil, err
		}
		authorityErr = err
	}
	if active {
		current, _, _, _, err := s.weeklyIssuanceCandidate(ctx, dispatch, env, pool, manual)
		if err != nil {
			if !auth.BackgroundAuthorityLost(err) {
				return nil, err
			}
			authorityErr = err
		}
		if err == nil && current.basis == entry.basis {
			sent, err := s.dispatchNativeWalletAdjustment(tryUpstreamOnce(ctx), dispatch, env.config, kind, secret, grant, intent, func() (bool, error) {
				if manual != nil {
					if _, err := s.auth.AuthorizeAdminSession(ctx, dispatch, manual.token); err != nil {
						if auth.BackgroundAuthorityLost(err) {
							authorityErr = err
							return false, nil
						}
						return false, err
					}
				}
				now := time.Now()
				for _, part := range entry.Issuance.Contributions {
					if !now.Before(part.End) {
						return false, nil
					}
				}
				return true, nil
			})
			if err != nil {
				return nil, err
			}
			if sent {
				intent.State, intent.DispatchState, intent.Reason = "unknown", "unknown", "NATIVE_WALLET_WRITE_UNCONFIRMED"
			}
		}
	}
	intent.Details.Reasons = []string{intent.Reason}
	if manual == nil {
		actor = ""
	}
	if err = saveWalletApplicationResult(ctx, dispatch, intent, actor, "weekly_wallet"); err != nil {
		return nil, err
	}
	entry.State = intent.State
	if err = dispatch.Commit(ctx); err != nil {
		return nil, err
	}
	return intent, authorityErr
}

func weeklyIssuanceConflict(manual *weeklyWalletManual) error {
	if manual != nil {
		return auth.ErrConflict
	}
	return nil
}

func weeklyReceiptUnresolved(out WalletApplication) bool {
	return (out.State == "pending" || out.State == "unknown") && out.Details != nil && out.Details.NativeAdjustment != nil
}

func checkWeeklyWalletReceiptScope(ctx context.Context, tx pgx.Tx, c storedConfig, out WalletApplication) error {
	if c.SourceID == nil || *c.SourceID != out.Details.Input.SourceID || c.reverificationRequired {
		return auth.ErrConflict
	}
	if err := lockWallet(ctx, tx, nativeWalletLockKey(*c.SourceID, out.Details.UpstreamUserID)); err != nil {
		return err
	}
	var recorded bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM participant_bindings
	 WHERE id=$1 AND participant_id=$2 AND source_id=$3 AND upstream_user_id::text=$4)`,
		out.Details.Input.BindingID, out.ParticipantID, *c.SourceID, out.Details.UpstreamUserID).Scan(&recorded)
	if err == nil && !recorded {
		err = auth.ErrConflict
	}
	return err
}

func (s *Service) observeWeeklyIssuance(ctx context.Context, c storedConfig, out WalletApplication, actor, task, token string) (WalletApplication, error) {
	before := out.UpdatedAt
	s.observeNativeWalletApplication(allowUpstreamWait(ctx), c, &out)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return WalletApplication{}, err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(ctx, tx); err != nil {
		return WalletApplication{}, err
	}
	if token != "" {
		if _, err = s.auth.AuthorizeAdminSession(ctx, tx, token); err != nil {
			return WalletApplication{}, err
		}
	}
	if err = lockWallet(ctx, tx, out.ParticipantID); err != nil {
		return WalletApplication{}, err
	}
	cfg, err := s.config(ctx, tx, false)
	if err != nil {
		return WalletApplication{}, err
	}
	if cfg.Revision != c.Revision {
		return WalletApplication{}, auth.ErrConflict
	}
	if err = checkWeeklyWalletReceiptScope(ctx, tx, cfg, out); err != nil {
		return WalletApplication{}, err
	}
	current, err := scanWalletApplication(tx.QueryRow(ctx, `SELECT `+walletApplicationColumns+` FROM wallet_application_requests r WHERE r.id=$1`, out.ID))
	if err != nil {
		return WalletApplication{}, err
	}
	if current.Details == nil || current.Details.Input != out.Details.Input ||
		current.Details.UpstreamUserID != out.Details.UpstreamUserID {
		return WalletApplication{}, auth.ErrConflict
	}
	if weeklyReceiptUnresolved(current) &&
		(before == nil && current.UpdatedAt == nil || before != nil && current.UpdatedAt != nil && before.Equal(*current.UpdatedAt)) &&
		(out.State == "applied" || current.State == "pending") {
		out.Details.Reasons = []string{out.Reason}
		if err = saveWalletApplicationResult(ctx, tx, &out, actor, task); err != nil {
			return WalletApplication{}, err
		}
		current = out
	}
	if token != "" {
		if _, err = s.auth.AuthorizeAdminSession(ctx, tx, token); err != nil {
			return WalletApplication{}, err
		}
	}
	return current, tx.Commit(ctx)
}
