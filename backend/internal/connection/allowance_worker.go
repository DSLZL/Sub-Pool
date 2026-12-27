package connection

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
)

func allowanceDelta(kind, amount string) string {
	if kind == "recover" || kind == "transfer" {
		return "-" + amount
	}
	return amount
}

func (l *allowanceLine) pending() *allowanceMovement {
	if n := len(l.Operations); n > 0 {
		op := &l.Operations[n-1]
		if op.State == "pending" || op.State == "unknown" {
			return op
		}
	}
	return nil
}

// Only the request's own native ledger receipt can advance a leg.
func (l *allowanceLine) accept(out WalletApplication) error {
	op := l.pending()
	if op == nil || op.Application != out.ID || out.Details == nil || out.Details.NativeAdjustment == nil ||
		op.ID != out.Details.Input.RequestID || out.Details.Input.NativeDelta != allowanceDelta(op.Kind, op.Amount) {
		return weeklyIssuanceBlock("BASIS_CHANGED")
	}
	if out.State == "rejected" && out.DispatchState == "not_dispatched" {
		op.State = "not_dispatched"
		if op.Kind == "issue" || op.Kind == "transfer" {
			l.Closing = true
			l.Committed = l.Issued
		}
		l.Reason = out.Reason
		return nil
	}
	if out.State != "applied" || out.DispatchState != "confirmed" || out.UpdatedAt == nil || out.Details.NativeAdjustment.LedgerID == "" {
		op.State = "unknown"
		return weeklyIssuanceBlock("PENDING_ADJUSTMENT")
	}
	op.State, op.Ledger, op.Confirmed = "applied", out.Details.NativeAdjustment.LedgerID, out.UpdatedAt
	field := map[string]*string{"transfer": &l.Transferred, "issue": &l.Issued, "recover": &l.Recovered, "return": &l.Returned}[op.Kind]
	if field == nil {
		return auth.ErrConflict
	}
	*field = usageDecimal(new(big.Rat).Add(weeklyWalletAmount(*field), weeklyWalletAmount(op.Amount)))
	return nil
}

func (l *allowanceLine) unused() *big.Rat {
	left := new(big.Rat).Sub(weeklyWalletAmount(l.Issued), weeklyWalletAmount(l.Used))
	return left.Sub(left, weeklyWalletAmount(l.Recovered))
}

func (l *allowanceLine) dueReturn() *big.Rat {
	n := new(big.Rat).Sub(weeklyWalletAmount(l.Transferred), weeklyWalletAmount(l.Returned))
	n.Sub(n, weeklyWalletAmount(l.Issued))
	return n.Add(n, weeklyWalletAmount(l.Recovered))
}

// Reconcile against the native receipts, including legs confirmed while the worker was offline.
func verifyAllowanceReceipts(ctx context.Context, tx pgx.Tx, r *allowanceRound, i int) error {
	l := &r.Lines[i]
	rows, err := tx.Query(ctx, `SELECT o.id,o.kind,o.amount::text,o.application_id::text,r.binding_id::text,
	 r.snapshot#>>'{details,input,native_delta}',`+walletApplicationSnapshotSQL+`->>'state',
	 `+walletApplicationSnapshotSQL+`->>'dispatch_state',coalesce(`+walletApplicationSnapshotSQL+`#>>'{details,native_adjustment,ledger_id}','')
	 FROM allowance_operations o JOIN wallet_application_requests r ON r.id=o.application_id
	 WHERE o.round_id=$1 AND o.line_no=$2 AND o.id=r.request_id AND (`+walletApplicationResolvedSQL+`)
	 ORDER BY o.application_id`, r.ID, i)
	if err != nil {
		return err
	}
	defer rows.Close()
	totals := map[string]*big.Rat{"transfer": {}, "issue": {}, "recover": {}, "return": {}}
	count := 0
	for rows.Next() {
		var id, kind, amount, app, binding, delta, state, dispatch, ledger string
		if err = rows.Scan(&id, &kind, &amount, &app, &binding, &delta, &state, &dispatch, &ledger); err != nil {
			return err
		}
		expected := l.Binding
		if kind == "transfer" || kind == "return" {
			expected = r.DonorBinding
		}
		if count >= len(l.Operations) || binding != expected || allowanceDelta(kind, amount) != delta {
			return weeklyIssuanceBlock("BASIS_CHANGED")
		}
		op := l.Operations[count]
		count++
		if op.ID != id || op.Application != app || op.Kind != kind || op.Amount != amount {
			return weeklyIssuanceBlock("BASIS_CHANGED")
		}
		if state == "rejected" && dispatch == "not_dispatched" && op.State == dispatch {
			continue
		}
		if state != "applied" || op.State != state || ledger == "" || op.Ledger != ledger || dispatch != "confirmed" {
			return weeklyIssuanceBlock("PENDING_ADJUSTMENT")
		}
		totals[kind].Add(totals[kind], weeklyWalletAmount(amount))
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if count != len(l.Operations) || usageDecimal(totals["issue"]) != l.Issued || usageDecimal(totals["transfer"]) != l.Transferred ||
		usageDecimal(totals["recover"]) != l.Recovered || usageDecimal(totals["return"]) != l.Returned {
		return weeklyIssuanceBlock("BASIS_CHANGED")
	}
	return nil
}

func (s *Service) processAllowance(ctx context.Context) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(ctx, tx); err != nil {
		return false, err
	}
	now := s.monitoringNow().UTC().Truncate(time.Microsecond)
	var r allowanceRound
	err = tx.QueryRow(ctx, `SELECT snapshot FROM allowance_rounds WHERE next_check<=$1
 AND EXISTS(SELECT 1 FROM monitoring_config WHERE enabled)
 ORDER BY next_check,id LIMIT 1 FOR UPDATE SKIP LOCKED`, now).Scan(&r)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(r.Lines) == 0 || r.Cursor < 0 || r.Cursor >= len(r.Lines) {
		return false, auth.ErrConflict
	}
	// Serialize the budget read and reservation across rounds and administrators.
	if err = lockPool(ctx, tx, r.Input.Pool.ID, r.Input.Pool.Revision); err != nil {
		return false, err
	}
	i := r.Cursor
	r.Cursor = (i + 1) % len(r.Lines)
	l := &r.Lines[i]
	var out *WalletApplication
	var c storedConfig
	if l.State != "settled" {
		l.Reason = ""
		out, c, err = s.prepareAllowance(ctx, tx, &r, i, now)
		if err != nil {
			if block, ok := errors.AsType[weeklyIssuanceBlock](err); ok {
				l.State, l.Reason = "review", string(block)
			} else if auth.BackgroundAuthorityLost(err) || errors.Is(err, auth.ErrConflict) || errors.Is(err, auth.ErrNotFound) {
				l.State, l.Reason = "review", "BASIS_CHANGED"
			} else {
				return false, err
			}
		}
	}
	if err = r.save(ctx, tx, now); err != nil {
		return false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	if out == nil {
		return true, nil
	}
	// A restart can observe a pending intent but never submit it a second time.
	if out.State == "pending" && l.pending() != nil && l.pending().State == "pending" && l.State == "pending" {
		if err = s.sendAllowance(ctx, r.ID, i, c, out); err != nil {
			return true, err
		}
	}
	if weeklyReceiptUnresolved(*out) {
		_, err = s.observeWeeklyIssuance(ctx, c, *out, "", "allowance", "")
	}
	return true, err
}

func (s *Service) prepareAllowance(ctx context.Context, tx pgx.Tx, r *allowanceRound, i int, now time.Time) (*WalletApplication, storedConfig, error) {
	l := &r.Lines[i]
	env, active, err := s.weeklyWalletGroupEnvironment(ctx, tx, l.Participant, nil)
	c := env.config
	if err != nil {
		return nil, c, err
	}
	if !active || *c.SourceID != r.SourceID || env.member.Binding.ID != l.Binding || !env.policy.UsageEnabled {
		return nil, c, weeklyIssuanceBlock("BASIS_CHANGED")
	}
	if r.expires(l, now) {
		l.Closing = true
	}
	if op := l.pending(); op != nil {
		original, err := scanWalletApplication(tx.QueryRow(ctx, `SELECT `+walletApplicationColumns+` FROM wallet_application_requests r WHERE r.id=$1`, op.Application))
		if err != nil {
			return nil, c, err
		}
		if err = l.accept(original); err != nil {
			if weeklyReceiptUnresolved(original) {
				return &original, c, err
			}
			return nil, c, err
		}
		if _, err = tx.Exec(ctx, `UPDATE allowance_rounds SET snapshot=$2 WHERE id=$1`, r.ID, r); err != nil {
			return nil, c, err
		}
	}
	if _, err = s.auth.AuthorizeBackgroundAdmin(ctx, tx, r.Actor, r.ActorRevision); err != nil {
		return nil, c, err
	}
	if block, err := s.checkWriteDispatch(ctx, tx, c, writeWallet, r.Grant); err != nil {
		return nil, c, err
	} else if block != "" {
		return nil, c, weeklyIssuanceBlock(block)
	}
	pool, err := s.readWeeklyWalletPool(ctx, tx, c, r.Input.Pool.ID)
	if err != nil {
		return nil, c, err
	}
	if r.Contract != pool.ContractID || !slices.Contains(pool.ReadyAccounts, l.AccountID) {
		return nil, c, weeklyIssuanceBlock("ACCOUNT_UNAVAILABLE")
	}
	a, err := readManaged(ctx, tx, l.AccountID, c, false)
	if err != nil {
		return nil, c, err
	}
	if l.Closing {
		l.Committed = l.Issued
	}
	l.State = "active"
	var proof *weeklyIssuanceReclaim
	var evidence allowanceProof
	var kind, amount string
	end := l.End
	if l.unused().Sign() > 0 || !l.Closing && r.Input.Mode == "timed" && l.Issued != "0" {
		if l.Closing && l.CheckAfter == nil {
			l.CheckAfter = &now
		}
		evidence, err = allowanceEvidence(ctx, tx, env, a, pool.ID, l.Start, now, true)
		if err != nil {
			return nil, c, err
		}
		if l.CheckAfter != nil && evidence.cutoff.Before(*l.CheckAfter) {
			if err = queueWeeklyUsage(ctx, tx, c, a, usageDayRange{evidence.cutoff, now}, now, now.Add(10*time.Minute), true, true, &now); err != nil {
				return nil, c, err
			}
			return nil, c, weeklyIssuanceBlock("USAGE_UNAVAILABLE")
		}
		firstNew := len(l.Debits)
		if err = l.accountFor(r, &evidence); err != nil {
			return nil, c, err
		}
		if err = recordOverdraft(ctx, tx, r, l, firstNew); err != nil {
			return nil, c, err
		}
	}
	if r.Input.Mode != "timed" && l.Issued != "0" && l.unused().Sign() == 0 {
		l.Closing = true
	}
	if l.Closing {
		l.State = "settling"
		if l.unused().Sign() > 0 {
			kind, amount = "recover", usageDecimal(l.unused())
			proof = evidence.protection(r.ID)
		} else if n := l.dueReturn(); r.Input.Source == "transfer" && n.Sign() > 0 {
			kind, amount = "return", usageDecimal(n)
		} else {
			if l.unused().Sign() != 0 || r.Input.Source == "transfer" && l.dueReturn().Sign() != 0 {
				return nil, c, weeklyIssuanceBlock("BASIS_CHANGED")
			}
			if err = verifyAllowanceReceipts(ctx, tx, r, i); err != nil {
				return nil, c, err
			}
			l.State = "settled"
			return nil, c, nil
		}
	} else {
		if l.Issued == l.Committed && r.Input.Mode != "timed" {
			return nil, c, nil
		}
		reserve, err := readAllowanceReserve(ctx, tx, pool.ID)
		if err != nil {
			return nil, c, err
		}
		_, unassigned, err := readWeeklyWalletShares(ctx, tx, pool.ContractID)
		if err != nil {
			return nil, c, err
		}
		cap, budget, err := allowanceBudget(ctx, tx, env, pool, a, reserve.Percent, r.Input.Source, unassigned, now)
		if err != nil {
			return nil, c, err
		}
		end = cap.End
		if !r.Input.CrossPeriod && end.Sub(l.End).Abs() > nativeResetDrift {
			return nil, c, weeklyIssuanceBlock("CYCLE_UNAVAILABLE")
		}
		if cap.Risk != "" && !(r.RiskAccepted && l.Issued == "0" && now.Sub(r.CreatedAt) < time.Minute &&
			slices.ContainsFunc(r.Capacity, func(original allowanceCapacity) bool {
				return original.AccountID == cap.AccountID && original.Risk == cap.Risk && original.At.Equal(cap.At)
			})) {
			return nil, c, weeklyIssuanceBlock("STALE_ESTIMATE")
		}
		n := allowanceCents(new(big.Rat).Sub(weeklyWalletAmount(l.Committed), weeklyWalletAmount(l.Issued)))
		if n == 0 {
			limit, _ := manualCents(l.Limit)
			remaining := new(big.Rat).Add(l.unused(), &evidence.normal)
			n = allowanceRefill(limit, remaining, &evidence.recent, budget)
			if n == 0 {
				return nil, c, nil
			}
			l.Committed = usageDecimal(new(big.Rat).Add(weeklyWalletAmount(l.Issued), big.NewRat(n, 100)))
		}
		free := new(big.Rat).Sub(weeklyWalletAmount(cap.Remaining), weeklyWalletAmount(cap.Held))
		if free.Cmp(new(big.Rat).Mul(weeklyWalletAmount(cap.Total), big.NewRat(int64(reserve.Percent), 100))) < 0 {
			return nil, c, weeklyIssuanceBlock("INSUFFICIENT_RESERVE")
		}
		kind, amount = "issue", allowanceMoney(n)
		if r.Input.Source == "transfer" && l.dueReturn().Sign() == 0 {
			kind = "transfer"
		}
	}
	if kind == "transfer" || kind == "return" {
		donor, err := allowanceMember(ctx, tx, c, r.Contract, r.Input.Donor)
		if err != nil {
			return nil, c, err
		}
		if donor.Binding.ID != r.DonorBinding {
			return nil, c, weeklyIssuanceBlock("BASIS_CHANGED")
		}
		env.member = donor
		if kind == "transfer" {
			donorProof, err := allowanceEvidence(ctx, tx, env, a, pool.ID, end.Add(-nativeWeek), now, true)
			if err != nil {
				return nil, c, err
			}
			if donorProof.normal.Cmp(weeklyWalletAmount(amount)) < 0 {
				return nil, c, weeklyIssuanceBlock("INSUFFICIENT_BALANCE")
			}
			proof = donorProof.protection("")
		}
	}
	if !validNativeDelta(amount) {
		return nil, c, weeklyIssuanceBlock("BASIS_CHANGED")
	}
	for _, key := range []string{env.member.ID, nativeWalletLockKey(r.SourceID, env.member.Binding.UpstreamUserID)} {
		if err = lockWallet(ctx, tx, key); err != nil {
			return nil, c, err
		}
	}
	if id, _, err := pendingWeeklyIssuance(ctx, tx, env.member); err != nil {
		return nil, c, err
	} else if id != "" {
		return nil, c, weeklyIssuanceBlock("PENDING_ADJUSTMENT")
	}
	credential, secret, err := s.decrypt(c)
	if err != nil {
		return nil, c, err
	}
	network := allowUpstreamWait(ctx)
	if block := s.weeklyWalletWriteBlocker(network, c, credential, secret, proof == nil); block != "" {
		return nil, c, block
	}
	balance, frozen, verified := s.boundWalletFields(network, c, credential, secret, env.member.Binding.UpstreamUserID, env.member.Binding.Identity)
	if !verified || balance == nil || frozen == nil {
		return nil, c, weeklyIssuanceBlock("WALLET_FIELDS_UNVERIFIED")
	}
	if proof != nil {
		if err = s.verifyWeeklyReclaimLedger(ctx, tx, c, credential, secret, env.member, proof); err != nil {
			return nil, c, err
		}
		free := new(big.Rat).Sub(weeklyWalletAmount(*balance), weeklyWalletAmount(*frozen))
		free.Sub(free, weeklyWalletAmount(proof.Protected))
		var eligible big.Rat
		for _, credit := range proof.Credits {
			eligible.Add(&eligible, weeklyWalletAmount(credit.Limit))
		}
		if free.Cmp(weeklyWalletAmount(amount)) < 0 || eligible.Cmp(weeklyWalletAmount(amount)) < 0 {
			return nil, c, weeklyIssuanceBlock("INSUFFICIENT_BALANCE")
		}
	}
	plan := &weeklyIssuancePlan{Balance: balance, Frozen: frozen, Amount: allowanceDelta(kind, amount)}
	if proof != nil {
		free := new(big.Rat).Sub(weeklyWalletAmount(*balance), weeklyWalletAmount(*frozen))
		plan.Target = usageDecimal(free.Sub(free, weeklyWalletAmount(amount)))
		plan.Reclaim = &weeklyIssuanceReclaim{Amount: amount}
	}
	entry := weeklyWalletEntry{RecordedAt: now, basis: r.Basis, Issuance: plan}
	out, err := makeWeeklyIssuanceIntent(ctx, tx, r.Actor, c, env.member, entry)
	if err != nil {
		return nil, c, err
	}
	op := allowanceMovement{ID: out.Details.Input.RequestID, Application: out.ID, Kind: kind, Amount: amount, PeriodEnd: end, At: now, State: "pending"}
	op.Frozen = *frozen
	_, err = tx.Exec(ctx, `INSERT INTO allowance_operations(id,round_id,line_no,kind,application_id,period_end,amount) VALUES($1,$2,$3,$4,$5,$6,$7)`, op.ID, r.ID, i, kind, out.ID, end, amount)
	if err != nil {
		return nil, c, err
	}
	l.Operations = append(l.Operations, op)
	l.State = "pending"
	return &out, c, nil
}

func (s *Service) sendAllowance(ctx context.Context, id string, i int, c storedConfig, out *WalletApplication) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(ctx, tx); err != nil {
		return err
	}
	var r allowanceRound
	if err = tx.QueryRow(ctx, `SELECT snapshot FROM allowance_rounds WHERE id=$1 FOR UPDATE`, id).Scan(&r); err != nil {
		return err
	}
	l := &r.Lines[i]
	op := l.pending()
	if op == nil || op.Application != out.ID {
		return auth.ErrConflict
	}
	out.State, out.DispatchState, out.Reason = "rejected", "not_dispatched", "NATIVE_WALLET_PRECONDITION_CHANGED"
	env, active, err := s.weeklyWalletGroupEnvironment(ctx, tx, out.ParticipantID, nil)
	if err != nil {
		return err
	}
	kind, secret, err := s.decrypt(c)
	if err != nil {
		return err
	}
	if active && env.config.Revision == c.Revision && env.member.Binding.ID == out.Details.Input.BindingID && env.policy.UsageEnabled {
		if err = lockWallet(ctx, tx, nativeWalletLockKey(r.SourceID, env.member.Binding.UpstreamUserID)); err != nil {
			return err
		}
		sent, err := s.dispatchNativeWalletAdjustment(allowUpstreamWait(ctx), tx, c, kind, secret, r.Grant, out, func() (bool, error) {
			if _, err := s.auth.AuthorizeBackgroundAdmin(ctx, tx, r.Actor, r.ActorRevision); err != nil {
				if auth.BackgroundAuthorityLost(err) {
					return false, nil
				}
				return false, err
			}
			before, frozen, ok := s.boundWalletFields(allowUpstreamWait(ctx), c, kind, secret, env.member.Binding.UpstreamUserID, env.member.Binding.Identity)
			if !ok || before == nil || frozen == nil || *frozen != op.Frozen || *before != *out.Details.NativeAdjustment.BalanceBefore {
				return false, nil
			}
			if op.Kind == "transfer" || op.Kind == "recover" {
				if new(big.Rat).Sub(weeklyWalletAmount(*before), weeklyWalletAmount(*frozen)).Cmp(weeklyWalletAmount(op.Amount)) < 0 {
					return false, nil
				}
			}
			wait, cancel := context.WithTimeout(ctx, s.upstream.readTimeout)
			defer cancel()
			if err := s.upstream.waitToWrite(wait, c.BaseURL); err != nil {
				out.Reason = "UPSTREAM_BUSY"
				return false, nil
			}
			now := s.monitoringNow()
			if op.Kind == "issue" || op.Kind == "transfer" {
				if r.expires(l, now) || !now.Before(op.PeriodEnd) {
					return false, nil
				}
			}
			return true, nil
		})
		if err != nil {
			return err
		}
		if sent {
			out.State, out.DispatchState, out.Reason = "unknown", "unknown", "NATIVE_WALLET_WRITE_UNCONFIRMED"
		}
	}
	out.Details.Reasons = []string{out.Reason}
	if err = saveWalletApplicationResult(ctx, tx, out, "", "allowance"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
