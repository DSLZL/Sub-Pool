package connection

import (
	"context"
	"errors"
	"net/http"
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

func (s *Service) applyWeeklyIssuance(ctx context.Context, pool, participant string, manual *weeklyWalletManual) (_ weeklyWalletEntry, runErr error) {
	var entry weeklyWalletEntry
	var statusConfig storedConfig
	var started time.Time
	var reason string
	var claim collectorClaim
	defer func() { s.releaseCollectorClaim(ctx, claim) }()
	defer func() {
		if blocker, ok := errors.AsType[weeklyIssuanceBlock](runErr); ok {
			if manual != nil {
				runErr = blocker.failure()
				return
			}
			reason, runErr = string(blocker), nil
		}
		if manual == nil {
			s.recordBackgroundAttempt(ctx, backgroundIssuance, statusConfig, started, reason, runErr)
		}
	}()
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
		return entry, weeklyIssuanceEnvironmentBlocker(env)
	}
	claim, err = claimCollectorWork(ctx, tx, "issuance", nativeWalletLockKey(env.member.Binding.SourceID, env.member.Binding.UpstreamUserID))
	if errors.Is(err, pgx.ErrNoRows) {
		return entry, weeklyIssuanceBlock("ISSUANCE_IN_PROGRESS")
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
		statusConfig, started = env.config, time.Now().UTC()
		if manual != nil || !weekly {
			return entry, weeklyIssuanceBlock("PENDING_ADJUSTMENT")
		}
		out, err := scanWalletApplication(tx.QueryRow(ctx, `SELECT `+walletApplicationColumns+` FROM wallet_application_requests r WHERE r.id=$1`, id))
		if err != nil {
			return entry, err
		}
		if !weeklyReceiptUnresolved(out) || out.Details.Input.SourceID != env.member.Binding.SourceID ||
			out.Details.UpstreamUserID != env.member.Binding.UpstreamUserID {
			return entry, weeklyIssuanceBlock("PENDING_ADJUSTMENT")
		}
		if err = tx.Commit(ctx); err != nil {
			return entry, err
		}
		out, err = s.observeWeeklyIssuance(ctx, env.config, out, "", "weekly_wallet", "")
		if out.State != "applied" {
			reason = out.Reason
		}
		return entry, err
	}
	if manual != nil && manual.forced != nil {
		env.settlementCutoffs = weeklyIssuanceRecord{SettlementUsage: manual.forced.proof.Usage}.cutoffs()
	} else if manual != nil {
		// Recheck the server's preview cutoff, never one supplied by the client.
		var saved weeklyWalletRecommendationSnapshot
		err = tx.QueryRow(ctx, `SELECT snapshot FROM weekly_wallet_recommendations
 WHERE binding_id=$1 AND participant_revision=$2 AND connection_revision=$3 AND policy_revision=$4
 ORDER BY generated_at DESC LIMIT 1`, env.member.Binding.ID, env.member.Revision, env.config.Revision, env.policy.Revision).Scan(&saved)
		if errors.Is(err, pgx.ErrNoRows) {
			return entry, weeklyIssuanceBlock("BASIS_CHANGED")
		}
		if err != nil {
			return entry, err
		}
		if saved.Basis.SettlementVersion != weeklySettlementVersion {
			return entry, weeklyIssuanceBlock("BASIS_CHANGED")
		}
		if proposal := saved.Result.Proposal; proposal != nil && proposal.Issuance != nil && proposal.Issuance.Reclaim != nil {
			manual.recoveries = proposal.Issuance.Reclaim.Recoveries
		}
		env.settlementCutoffs = saved.Basis.cutoffs()
	}
	candidate, err := s.weeklyIssuanceCandidate(ctx, tx, env, pool, manual)
	entry = candidate.entry
	if err != nil {
		return entry, err
	}
	if manual == nil {
		for _, issue := range candidate.issues {
			switch issue.Reason {
			case "usage_unavailable":
				reason = "USAGE_UNAVAILABLE"
			case "usage_conflict":
				reason = "USAGE_CONFLICT"
			}
		}
		if reason != "" {
			statusConfig, started = env.config, time.Now().UTC()
		}
		if err = queueWeeklySettlementDemands(ctx, tx, env.config, entry); err != nil {
			return entry, err
		}
	}
	if manual == nil && entry.State != "ready" && entry.State != "reclaim_ready" {
		if len(entry.settlementDemands) != 0 {
			return entry, tx.Commit(ctx)
		}
		return entry, nil
	}
	c := env.config
	statusConfig, started = c, time.Now().UTC()
	var expected *NativeUser
	if manual != nil && manual.forced != nil {
		expected = env.member.Binding.Identity
	}
	var basis string
	if manual != nil {
		basis = manual.basis
	}
	if blocker := s.weeklyIssuanceCandidateBlocker(entry, basis); blocker != "" {
		return entry, blocker
	}
	var protection *weeklyIssuanceReclaim
	if entry.calibration != nil {
		protection, err = entry.calibration.readProtection(ctx, tx, env, entry.RecordedAt)
		if err != nil {
			return entry, err
		}
		if entry.State == "reclaim_ready" && !protection.hasRecoverableCredit() {
			if manual == nil && len(entry.settlementDemands) != 0 {
				return entry, tx.Commit(ctx)
			}
			return entry, weeklyIssuanceBlock("ISSUANCE_PLAN_UNAVAILABLE")
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return entry, err
	}
	network := allowUpstreamWait(ctx)
	var kind, secret string
	var creditBlocker weeklyIssuanceBlock
	if entry.Issuance.Amount != "0" || entry.calibration != nil || manual != nil && manual.forced != nil {
		kind, secret, err = s.decrypt(c)
		if err != nil {
			return entry, err
		}
		readBalance := func() weeklyIssuanceBlock {
			attemptedAt := s.monitoringNow().Truncate(time.Microsecond)
			before, frozen, verified := s.boundWalletFields(network, c, kind, secret, env.member.Binding.UpstreamUserID, expected)
			if !verified {
				if ctx.Err() == nil {
					s.recordWeeklyWalletReadFailure(ctx, env, attemptedAt)
				}
				return "WALLET_FIELDS_UNVERIFIED"
			}
			if manual != nil && manual.forced != nil && !manual.forced.matchesBalance(before, frozen) {
				return "BASIS_CHANGED"
			}
			entry.Issuance.Balance, entry.Issuance.Frozen = before, frozen
			return ""
		}
		if entry.calibration == nil {
			if blocker := readBalance(); blocker != "" {
				return entry, blocker
			}
		}
		checked := s.monitoringNow()
		if blocker := s.weeklyWalletWriteBlocker(network, c, kind, secret, entry.Issuance.Amount != "0"); blocker != "" {
			if entry.calibration == nil || !weeklyWalletCreditOnlyBlock(blocker) {
				if ctx.Err() == nil {
					s.recordWeeklyWalletPreflight(ctx, c, checked, blocker)
				}
				return entry, blocker
			}
			creditBlocker = blocker
		}
		if entry.calibration != nil {
			if blocker := readBalance(); blocker != "" {
				return entry, blocker
			}
		}
		wait, cancel := context.WithTimeout(ctx, s.upstream.readTimeout)
		err = s.upstream.waitToWrite(wait, c.BaseURL)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				s.recordWeeklyWalletPreflight(ctx, c, checked, "UPSTREAM_BUSY")
			}
			return entry, weeklyIssuanceBlock("UPSTREAM_BUSY")
		}
		if entry.Issuance.Amount != "0" {
			defer s.recordWeeklyWalletPreflight(ctx, c, checked, creditBlocker)
		}
	}
	intent, err := s.persistWeeklyIssuance(ctx, pool, participant, manual, &entry, protection, creditBlocker, kind, secret)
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

func (s *Service) persistWeeklyIssuance(ctx context.Context, pool, participant string, manual *weeklyWalletManual, entry *weeklyWalletEntry, protection *weeklyIssuanceReclaim, creditBlocker weeklyIssuanceBlock, kind, secret string) (*WalletApplication, error) {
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
		return nil, weeklyIssuanceEnvironmentBlocker(env)
	}
	wallet := nativeWalletLockKey(env.member.Binding.SourceID, env.member.Binding.UpstreamUserID)
	if err = lockWallet(ctx, tx, wallet); err != nil {
		return nil, err
	}
	if id, _, err := pendingWeeklyIssuance(ctx, tx, env.member); err != nil || id != "" {
		if err == nil {
			err = weeklyIssuanceBlock("PENDING_ADJUSTMENT")
		}
		return nil, err
	}
	cutoffs := entry.issuanceRecord.cutoffs()
	env.settlementCutoffs = cutoffs
	candidate, err := s.weeklyIssuanceCandidate(ctx, tx, env, pool, manual)
	if err != nil {
		return nil, err
	}
	current, actor, grant := candidate.entry, candidate.actorID, candidate.grantID
	if blocker := s.weeklyIssuanceCandidateBlocker(current, entry.basis); blocker != "" {
		return nil, blocker
	}
	if current.Issuance.Amount != "0" || current.calibration != nil || manual != nil && manual.forced != nil {
		current.Issuance.Balance, current.Issuance.Frozen = entry.Issuance.Balance, entry.Issuance.Frozen
		if current.calibration != nil {
			proof, err := current.calibration.readProtection(ctx, tx, env, protection.Cutoff)
			if err != nil {
				return nil, err
			}
			if err = s.verifyWeeklyReclaimLedger(ctx, tx, env.config, kind, secret, env.member, proof); err != nil {
				return nil, err
			}
			cap, err := s.weeklyReclaimCap(ctx, tx, env.member, manual, current.Issuance, proof)
			if err != nil {
				return nil, err
			}
			if !current.Issuance.applyReclaim(current.calibration, proof, cap) {
				if current.Issuance.Balance == nil || current.Issuance.Frozen == nil {
					return nil, weeklyIssuanceBlock("WALLET_FIELDS_UNVERIFIED")
				}
				return nil, weeklyIssuanceBlock("ISSUANCE_PLAN_UNAVAILABLE")
			}
			if manual != nil && !sameWeeklyRecoveries(proof.Recoveries, manual.recoveries) {
				return nil, weeklyIssuanceBlock("BASIS_CHANGED")
			}
			if current.State == "reclaim_ready" && current.Issuance.Reclaim.Amount == "0" {
				return nil, weeklyIssuanceBlock("ISSUANCE_PLAN_UNAVAILABLE")
			}
		}
	}
	if manual != nil && manual.forced != nil && current.Issuance.nativeDelta() != manual.forced.row.Issuance.nativeDelta() {
		return nil, weeklyIssuanceBlock("BASIS_CHANGED")
	}
	if creditBlocker != "" && weeklyWalletAmount(current.Issuance.nativeDelta()).Sign() > 0 {
		return nil, creditBlocker
	}
	*entry = current
	c := env.config
	var intent *WalletApplication
	entry.State = "applied"
	if entry.Issuance.nativeDelta() != "0" {
		out, err := makeWeeklyIssuanceIntent(ctx, tx, actor, c, env.member, *entry)
		if err != nil {
			return nil, err
		}
		entry.ApplicationID, intent, entry.State = &out.ID, &out, "pending"
	}
	if err = saveWeeklyIssuance(ctx, tx, env.member, entry); err != nil {
		return nil, err
	}
	if manual != nil && manual.forced != nil {
		tag, err := tx.Exec(ctx, `UPDATE manual_issuance_items SET issuance_id=$1 WHERE request_id=$2 AND actor_id=$3 AND issuance_id IS NULL
		 AND snapshot->>'state'='ready' AND snapshot->>'basis'=$4`, entry.ID, manual.forced.row.RequestID, actor, entry.basis)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() != 1 {
			return nil, auth.ErrConflict
		}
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
		env.settlementCutoffs = cutoffs
		candidate, err := s.weeklyIssuanceCandidate(ctx, dispatch, env, pool, manual)
		if err != nil {
			if !auth.BackgroundAuthorityLost(err) {
				return nil, err
			}
			authorityErr = err
		}
		if err == nil && candidate.entry.basis == entry.basis {
			sendCtx := ctx
			var expected *NativeUser
			if manual == nil {
				// Preflight cannot reserve a slot across the intent commit. Queue one POST, bounded by its evidence.
				until := time.Now().Add(s.upstream.readTimeout)
				for _, part := range entry.Issuance.Contributions {
					until = minTimeLimit(until, part.End)
				}
				if entry.Issuance.Reclaim != nil {
					for _, cycle := range entry.Issuance.Reclaim.Cycles {
						until = minTimeLimit(until, cycle.End)
					}
				}
				for _, usage := range entry.issuanceRecord.SettlementUsage {
					remaining := usage.Cutoff.Add(time.Duration(env.policy.StaleAfterSeconds) * time.Second).Sub(s.monitoringNow())
					until = minTimeLimit(until, time.Now().Add(remaining))
				}
				var cancel context.CancelFunc
				sendCtx, cancel = context.WithDeadline(allowUpstreamWait(ctx), until)
				defer cancel()
			} else if manual.forced != nil {
				expected = env.member.Binding.Identity
				sendCtx = allowUpstreamWait(ctx)
			}
			sent, err := s.dispatchNativeWalletAdjustment(sendCtx, dispatch, env.config, kind, secret, grant, intent, func() (bool, error) {
				if manual != nil {
					if _, err := s.auth.AuthorizeAdminSession(ctx, dispatch, manual.token); err != nil {
						if auth.BackgroundAuthorityLost(err) {
							authorityErr = err
							return false, nil
						}
						return false, err
					}
				}
				if manual != nil && manual.forced != nil && (entry.Issuance.Reclaim == nil || entry.Issuance.Reclaim.Amount == "0") {
					balance, frozen, ok := s.boundWalletFields(allowUpstreamWait(ctx), env.config, kind, secret, env.member.Binding.UpstreamUserID, expected)
					if !ok || !manual.forced.matchesBalance(balance, frozen) {
						return false, nil
					}
					if err := s.upstream.waitToWrite(ctx, env.config.BaseURL); err != nil {
						intent.Reason = "UPSTREAM_BUSY"
						return false, nil
					}
				}
				if entry.Issuance.Reclaim != nil {
					if entry.Issuance.Reclaim.Amount != "0" {
						check := candidate.entry
						if check.calibration == nil {
							return false, nil
						}
						balance, frozen, verified := s.boundWalletFields(allowUpstreamWait(ctx), env.config, kind, secret, env.member.Binding.UpstreamUserID, expected)
						if !verified {
							return false, nil
						}
						proof, err := check.calibration.readProtection(ctx, dispatch, env, s.monitoringNow().Truncate(time.Microsecond))
						if err != nil {
							return false, err
						}
						if err = s.verifyWeeklyReclaimLedger(ctx, dispatch, env.config, kind, secret, env.member, proof); err != nil {
							return false, err
						}
						check.Issuance.Balance, check.Issuance.Frozen = balance, frozen
						cap := weeklyWalletAmount(entry.Issuance.Reclaim.Amount)
						if !check.Issuance.applyReclaim(check.calibration, proof, cap) || check.Issuance.nativeDelta() != entry.Issuance.nativeDelta() ||
							proof.Protected != entry.Issuance.Reclaim.Protected || proof.BalanceBefore != entry.Issuance.Reclaim.BalanceBefore ||
							*frozen != *entry.Issuance.Frozen ||
							!sameWeeklyRecoveries(check.Issuance.Reclaim.Recoveries, entry.Issuance.Reclaim.Recoveries) {
							return false, nil
						}
						// The final wallet and ledger reads consume upstream request slots.
						wait, cancel := context.WithTimeout(ctx, s.upstream.readTimeout)
						err = s.upstream.waitToWrite(wait, env.config.BaseURL)
						cancel()
						if err != nil {
							intent.Reason = "UPSTREAM_BUSY"
							return false, nil
						}
					}
				}
				now := time.Now()
				if manual != nil && !manual.reclaimExpires.IsZero() && !s.monitoringNow().Before(manual.reclaimExpires) {
					return false, nil
				}
				for _, usage := range entry.issuanceRecord.SettlementUsage {
					if s.monitoringNow().After(usage.Cutoff.Add(time.Duration(env.policy.StaleAfterSeconds) * time.Second)) {
						return false, nil
					}
				}
				for _, part := range entry.Issuance.Contributions {
					if !now.Before(part.End) {
						return false, nil
					}
				}
				if entry.Issuance.Reclaim != nil {
					for _, cycle := range entry.Issuance.Reclaim.Cycles {
						if !now.Before(cycle.End) {
							return false, nil
						}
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

type weeklyIssuanceBlock string

func (b weeklyIssuanceBlock) Error() string { return string(b) }

func (b weeklyIssuanceBlock) failure() *auth.Failure {
	if b == "UPSTREAM_BUSY" {
		return &auth.Failure{Status: http.StatusServiceUnavailable, Code: "WEEKLY_ISSUANCE_UNAVAILABLE", Reason: string(b)}
	}
	return &auth.Failure{Status: http.StatusConflict, Code: "WEEKLY_ISSUANCE_BLOCKED", Reason: string(b)}
}

func weeklyIssuanceEnvironmentBlocker(env weeklyWalletGroupEnvironment) weeklyIssuanceBlock {
	switch {
	case !env.policy.Enabled:
		return "MONITORING_DISABLED"
	case env.config.reverificationRequired:
		return "CONNECTION_REVERIFICATION_REQUIRED"
	case env.config.SourceID == nil || !env.config.CredentialSet:
		return "CONNECTION_NOT_CONFIGURED"
	default:
		return "PARTICIPANT_OR_POOL_UNAVAILABLE"
	}
}

func (s *Service) weeklyIssuanceCandidateBlocker(entry weeklyWalletEntry, expectedBasis string) weeklyIssuanceBlock {
	switch {
	case entry.State != "ready" && entry.State != "reclaim_ready":
		return "ISSUANCE_PLAN_UNAVAILABLE"
	case entry.basis == "" && s.UpstreamWritesDisabled:
		return writesDisabled
	case entry.basis == "":
		return writeGrantNeeded
	case expectedBasis != "" && entry.basis != expectedBasis:
		return "BASIS_CHANGED"
	default:
		return ""
	}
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
	// An intervening inconclusive lookup cannot invalidate proof for the same unresolved request.
	unchanged := before == nil && current.UpdatedAt == nil || before != nil && current.UpdatedAt != nil && before.Equal(*current.UpdatedAt)
	if weeklyReceiptUnresolved(current) && (out.State == "applied" || unchanged &&
		(current.State == "pending" || token != "" || current.Details.NativeAdjustment.Search == nil && out.Details.NativeAdjustment.Search != nil)) {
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
