package connection

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"sub-pool/backend/internal/estimation"
	"sub-pool/backend/internal/secretbox"
)

type weeklyProtectedCycle struct {
	weeklyWalletCycle
	Name     string    `json:"name"`
	Issued   string    `json:"issued"`
	Spent    string    `json:"spent"`
	Cutoff   time.Time `json:"usage_cutoff"`
	Captures []string  `json:"captures"`
	Complete bool      `json:"complete"`
}

type weeklyIssuanceReclaim struct {
	BalanceBefore  string                 `json:"balance_before"`
	Protected      string                 `json:"protected"`
	Amount         string                 `json:"amount"`
	Cutoff         time.Time              `json:"usage_cutoff"`
	Cycles         []weeklyProtectedCycle `json:"cycles"`
	Expired        []weeklyWalletCycle    `json:"expired,omitempty"`
	Pools          []string               `json:"pools"`
	Repayments     []weeklyIssuanceOffset `json:"repayments,omitempty"`
	Recoveries     []weeklyIssuanceOffset `json:"recoveries,omitempty"`
	Credits        []weeklyReclaimCredit  `json:"credits,omitempty"`
	DebtEvidence   []weeklyProtectedCycle `json:"debt_evidence,omitempty"`
	DeferredDebt   string                 `json:"deferred_debt,omitempty"`
	ConfirmedLimit string                 `json:"confirmed_limit,omitempty"`
	Conservative   bool                   `json:"conservative"`
	Unverified     bool                   `json:"unverified_credits,omitempty"`
}

type weeklyCalibrationScope struct {
	Active  []weeklyWalletCycle `json:"active"`
	Expired []weeklyWalletCycle `json:"expired,omitempty"`
}

type weeklyCalibrationPool struct {
	weeklyWalletPool
	units         int64
	actor         string
	actorRevision string
}

type weeklyCalibration struct {
	scope     weeklyCalibrationScope
	pools     []string
	authority []weeklyIssuanceAuthority
	accounts  map[weeklyWalletAccountKey]storedAccount
	book      weeklyIssuanceBook
	repayable []weeklyIssuanceOffset
	disputed  big.Rat
	surpluses map[string]weeklyAdvanceSurplus
}

type weeklyAdvanceSurplus struct {
	amount string
	cutoff time.Time
}

// Only current selected cycles may supply a debit. A different binding or
// pool keeps its credit even when both use the same upstream wallet.
func selectedCredit(item weeklyIssuancePosition, binding string) bool {
	return !item.gift() && !item.retry && !item.ambiguous && item.bindingID != "" && item.bindingID == binding
}

func (cal *weeklyCalibration) reserveOtherCredits(out *weeklyIssuanceReclaim, cycles []weeklyWalletCycle, binding string) *big.Rat {
	selected := make(map[weeklyReclaimCycleKey]bool, len(cycles))
	for _, cycle := range cycles {
		selected[reclaimCycleKey(cycle)] = true
	}
	protected := new(big.Rat)
	for _, item := range cal.book {
		if item.retry {
			continue
		}
		amount := weeklyWalletAmount(item.Amount)
		if item.bindingID == "" || item.ambiguous || item.recoveryUnverified || amount == nil {
			out.Unverified, out.Conservative = true, true
			continue
		}
		if selected[reclaimCycleKey(item.weeklyWalletCycle)] && selectedCredit(item, binding) {
			continue
		}
		if item.recovered != nil {
			amount.Sub(amount, item.recovered)
		}
		if amount.Sign() > 0 {
			protected.Add(protected, amount)
		}
	}
	return protected
}

func normalizeWeeklyIssuanceCycle(cycle weeklyWalletCycle, observed time.Time, previous *weeklyIssuancePosition) (weeklyWalletCycle, bool) {
	if previous != nil {
		drift := cycle.End.Sub(previous.End)
		switch {
		case drift >= -nativeResetDrift && drift <= nativeResetDrift && observed.Before(previous.End):
			cycle = previous.weeklyWalletCycle
		case drift <= nativeResetDrift || observed.Before(previous.End) || cycle.Start.Before(previous.End.Add(-nativeResetDrift)):
			return cycle, false
		default:
			cycle.Start = maxTime(cycle.Start, previous.End)
		}
	}
	return cycle, true
}

func (s *Service) weeklyCalibrationScope(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, pools []weeklyCalibrationPool, book weeklyIssuanceBook, now time.Time) (*weeklyCalibration, error) {
	cal := &weeklyCalibration{
		scope:    weeklyCalibrationScope{Active: []weeklyWalletCycle{}},
		accounts: make(map[weeklyWalletAccountKey]storedAccount),
	}
	for _, p := range pools {
		selected := false
		for _, id := range p.AccountIDs {
			if !slices.Contains(p.ReadyAccounts, id) || len(cal.authority) >= 500 {
				continue
			}
			a, err := readManaged(ctx, tx, id, env.config, false)
			if err != nil {
				return nil, err
			}
			cal.authority = append(cal.authority, weeklyIssuanceAuthority{
				PoolID: p.ID, PoolRevision: p.Revision, ContractID: p.ContractID, ControlRevision: p.Control.Revision,
				AccountID: id, AccountRevision: a.Revision, ActorID: p.actor, ActorRevision: p.actorRevision,
			})
			if p.units == 0 {
				continue
			}
			evidence, err := env.weeklyEstimate(ctx, tx, a, now)
			if err != nil {
				return nil, err
			}
			view := evidence.view
			if view == nil || view.Period == nil || view.Observation == nil {
				continue
			}
			key := weeklyWalletAccountKey{p.ID, id}
			cycle, conflict, err := resolveWeeklyWalletCycle(ctx, tx, env, a, p.weeklyWalletPool, view, book)
			if err != nil {
				return nil, err
			}
			if conflict != nil || now.Before(cycle.Start) {
				continue
			}
			selected = true
			cal.accounts[key] = a

			if now.Before(cycle.End) {
				cal.scope.Active = append(cal.scope.Active, cycle)
			}
		}
		if selected {
			cal.pools = append(cal.pools, p.ID)
		}
	}
	if len(cal.accounts) == 0 {
		return nil, nil
	}
	cal.book = book
	expired := make(map[weeklyReclaimCycleKey]bool)
	for _, credit := range book {
		_, relevant := cal.accounts[credit.weeklyWalletAccountKey]
		if amount := weeklyWalletAmount(credit.Amount); relevant && !credit.gift() && !credit.retry && !credit.End.After(now) &&
			amount != nil && amount.Sign() > 0 && (credit.recovered == nil || amount.Cmp(credit.recovered) > 0) {
			key := reclaimCycleKey(credit.weeklyWalletCycle)
			if !expired[key] {
				cal.scope.Expired = append(cal.scope.Expired, credit.weeklyWalletCycle)
				expired[key] = true
			}
		}
	}
	if err := cal.prepareDebt(ctx, tx, env, book, now); err != nil {
		return nil, err
	}
	return cal, nil
}

func (cal *weeklyCalibration) prepareDebt(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, book weeklyIssuanceBook, now time.Time) error {
	debts := book.debtBalances()
	for _, item := range book {
		if item.advanceDebt != nil {
			delete(debts, item.origin)
		}
	}
	if len(debts) == 0 {
		return nil
	}
	evidence, err := cal.readProtection(ctx, tx, env, now)
	if err != nil {
		return err
	}
	slices.SortStableFunc(book, func(a, b weeklyIssuancePosition) int {
		return compareWeeklyWalletCycle(a.weeklyWalletCycle, b.weeklyWalletCycle)
	})
	for i := range book {
		item := &book[i]
		debt := debts[item.origin]
		if debt == nil || debt.Sign() <= 0 || item.End.After(now) {
			continue
		}

		available := new(big.Rat)
		proved := false
		for _, credit := range evidence.Credits {
			if reclaimCycleKey(credit.Cycle) == reclaimCycleKey(item.weeklyWalletCycle) && credit.Complete {
				available.Add(available, weeklyWalletAmount(credit.Limit))
				proved = true
			}
		}
		if !proved {
			item.heldDebt = debt
			cal.disputed.Add(&cal.disputed, debt)
			continue
		}
		unused := minWeeklyAmount(available, debt)
		if unused.Sign() > 0 {
			item.heldDebt = unused
			cal.repayable = append(cal.repayable, weeklyIssuanceOffset{Origin: item.origin, Cycle: item.weeklyWalletCycle, Amount: usageDecimal(item.heldDebt)})
		}
	}
	return nil
}

type weeklyReclaimCycleKey struct {
	weeklyWalletAccountKey
	end time.Time
}

func reclaimCycleKey(cycle weeklyWalletCycle) weeklyReclaimCycleKey {
	return weeklyReclaimCycleKey{cycle.weeklyWalletAccountKey, cycle.phaseEnd().UTC()}
}

func (r *weeklyIssuanceReclaim) hasRecoverableCredit() bool {
	return slices.ContainsFunc(r.Credits, func(credit weeklyReclaimCredit) bool { return credit.Limit != "0" })
}

func sameWeeklyRecoveries(a, b []weeklyIssuanceOffset) bool {
	return slices.EqualFunc(a, b, func(left, right weeklyIssuanceOffset) bool {
		return left.Origin == right.Origin && left.Amount == right.Amount
	})
}

type weeklyReclaimCredit struct {
	Origin         string            `json:"origin"`
	Cycle          weeklyWalletCycle `json:"cycle"`
	LedgerID       string            `json:"ledger_id,omitempty"`
	Issued         string            `json:"issued"`
	Spent          string            `json:"spent"`
	Recovered      string            `json:"recovered"`
	Limit          string            `json:"limit"`
	Captures       []string          `json:"captures"`
	Complete       bool              `json:"complete"`
	AdvanceSurplus string            `json:"advance_surplus,omitempty"`
	cutoff         time.Time
}

func allocateWeeklyCreditUses(credits []weeklyIssuancePosition, usage []weeklyWalletUse, remaining map[string]*big.Rat) ([]big.Rat, bool) {
	spent := make([]big.Rat, len(credits))
	slices.SortStableFunc(usage, func(a, b weeklyWalletUse) int { return a.At.Compare(b.At) })
	certain := true
	for _, debit := range usage {
		cost := remaining[debit.ID]
		if cost == nil {
			cost = weeklyWalletAmount(debit.Cost)
			remaining[debit.ID] = cost
		}
		for i, credit := range credits {
			if cost.Sign() == 0 || debit.At.Before(credit.recordedAt) {
				continue
			}
			if credit.confirmedAt == nil || !debit.At.After(*credit.confirmedAt) {
				certain = false
				break
			}
			available := new(big.Rat).Sub(weeklyWalletAmount(credit.Amount), &spent[i])
			used := new(big.Rat).Set(minWeeklyAmount(available, cost))
			spent[i].Add(&spent[i], used)
			cost.Sub(cost, used)
		}
	}
	return spent, certain
}

func (cal *weeklyCalibration) readProtection(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, cutoff time.Time) (*weeklyIssuanceReclaim, error) {
	out := &weeklyIssuanceReclaim{
		Cutoff: cutoff, Cycles: []weeklyProtectedCycle{}, Pools: cal.pools, Expired: cal.scope.Expired,
		Conservative: cal.disputed.Sign() > 0,
	}
	cycles := append(slices.Clone(cal.scope.Expired), cal.scope.Active...)
	slices.SortStableFunc(cycles, compareWeeklyWalletCycle)
	protected := cal.reserveOtherCredits(out, cycles, env.member.Binding.ID)
	remaining := make(map[string]*big.Rat)
	var earliest time.Time
	accountIDs := make([]string, 0, len(cal.accounts))
	for key := range cal.accounts {
		accountIDs = append(accountIDs, key.AccountID)
	}
	for _, cycle := range cycles {
		var credits []weeklyIssuancePosition
		for _, item := range cal.book {
			if amount := weeklyWalletAmount(item.Amount); selectedCredit(item, env.member.Binding.ID) &&
				reclaimCycleKey(item.weeklyWalletCycle) == reclaimCycleKey(cycle) && !item.recordedAt.After(cutoff) &&
				amount != nil && amount.Sign() > 0 {
				credits = append(credits, item)
			}
		}
		if len(credits) == 0 {
			continue
		}
		slices.SortStableFunc(credits, func(a, b weeklyIssuancePosition) int {
			return a.recordedAt.Compare(b.recordedAt)
		})
		account := cal.accounts[cycle.weeklyWalletAccountKey]
		start := credits[0].recordedAt
		if earliest.IsZero() || start.Before(earliest) {
			earliest = start
		}
		var use weeklyWalletUsageResult
		end := cutoff
		if cycle.End.Before(end) {
			end = cycle.End
		}
		active := cutoff.Before(cycle.End)
		if active {
			for _, credit := range credits {
				surplus := cal.surpluses[credit.origin]
				if !surplus.cutoff.IsZero() && surplus.cutoff.Before(end) {
					end = surplus.cutoff
				}
			}
		}
		cutoffProven := !start.Before(end)
		if start.Before(end) {
			req := weeklyWalletUsageRequest{weeklyWalletUsageKey{cycle.weeklyWalletAccountKey, usageDayRange{Start: start, End: end}}, account}
			covered, err := weeklyWalletCoveredThrough(ctx, tx, env.config, req)
			if err != nil {
				return nil, err
			}
			if covered.After(start) {
				req.Key.Range.End = covered
				use, err = readWeeklyWalletUsage(ctx, tx, env.config, req, env.member.Binding.UpstreamUserID)
				if err != nil {
					return nil, err
				}
				cutoffProven = use.Ready && covered.Equal(end)
			}
		}
		spent, ordered := allocateWeeklyCreditUses(credits, use.Uses, remaining)
		captures := append([]string{}, use.references()...)
		row := weeklyProtectedCycle{weeklyWalletCycle: cycle, Name: account.Name, Cutoff: end, Captures: captures, Complete: cutoffProven && ordered}
		var issued, consumed big.Rat
		for i, item := range credits {
			amount := weeklyWalletAmount(item.Amount)
			issued.Add(&issued, amount)
			consumed.Add(&consumed, &spent[i])
			recovered := new(big.Rat)
			if item.recovered != nil {
				recovered.Set(item.recovered)
			}
			leftover := new(big.Rat).Sub(amount, &spent[i])
			leftover.Sub(leftover, recovered)
			if leftover.Sign() < 0 {
				leftover.SetInt64(0)
			}
			complete := row.Complete && item.confirmedAt != nil && !item.confirmedAt.After(end) && !item.recoveryUnverified && item.ledgerID != ""
			out.Conservative = out.Conservative || !complete
			var surplus weeklyAdvanceSurplus
			if active {
				protected.Add(protected, leftover)
				surplus = cal.surpluses[item.origin]
				if surplus.amount == "" {
					continue
				}
				complete = complete && !surplus.cutoff.IsZero()
				remaining := new(big.Rat).Sub(weeklyWalletAmount(surplus.amount), recovered)
				leftover = minWeeklyAmount(leftover, remaining)
				if leftover.Sign() < 0 {
					leftover.SetInt64(0)
				}
			}
			if !complete {
				if !active {
					protected.Add(protected, leftover)
				}
				leftover.SetInt64(0)
				out.Conservative = true
			}
			out.Credits = append(out.Credits, weeklyReclaimCredit{
				Origin: item.origin, Cycle: cycle, LedgerID: item.ledgerID,
				Issued: item.Amount, Spent: usageDecimal(&spent[i]), Recovered: usageDecimal(recovered),
				Limit: usageDecimal(leftover), Captures: captures, Complete: complete,
				AdvanceSurplus: surplus.amount, cutoff: end,
			})
		}
		if active {
			row.Issued, row.Spent = usageDecimal(&issued), usageDecimal(&consumed)
			row.Complete = row.Complete && !slices.ContainsFunc(credits, func(item weeklyIssuancePosition) bool {
				return item.confirmedAt == nil || item.confirmedAt.After(end) || item.recoveryUnverified
			})
			out.Cycles = append(out.Cycles, row)
		}
	}
	if len(out.Credits) != 0 {
		// A shared wallet can spend or receive balance outside these cycle records.
		var outside bool
		var latestSpend *int64
		err := tx.QueryRow(ctx, `WITH uses AS (
			SELECT f.account_id,f.created_seconds FROM usage_fact_projections f
			JOIN managed_accounts a ON a.id=f.account_id WHERE a.source_id=$1
			AND f.user_id=$2::text::bigint AND f.billing_type IS DISTINCT FROM 1
			AND f.created_seconds BETWEEN $3 AND $6)
			SELECT EXISTS(SELECT 1 FROM uses WHERE NOT (account_id=ANY($4::text[])))
			OR EXISTS(SELECT 1 FROM wallet_application_requests r JOIN participant_bindings b ON b.id=r.binding_id
			WHERE b.source_id=$1 AND b.upstream_user_id=$2::text::bigint AND r.attempted_at >= $5
			AND r.snapshot->>'unit'='native_wallet'
			AND left(r.snapshot #>> '{details,input,native_delta}',1)='-'
			AND r.snapshot #>> '{details,native_adjustment,weekly_issuance}' IS DISTINCT FROM 'true'
			AND `+walletApplicationSnapshotSQL+`->>'state'='applied'), (SELECT MAX(created_seconds) FROM uses)`,
			env.member.Binding.SourceID, env.member.Binding.UpstreamUserID, earliest.Unix(), accountIDs, earliest, cutoff.Unix()).
			Scan(&outside, &latestSpend)
		if err != nil {
			return nil, err
		}
		for i := range out.Credits {
			credit := &out.Credits[i]
			if out.Unverified || outside || latestSpend != nil && !time.Unix(*latestSpend, 0).Before(credit.cutoff) {
				credit.Complete, credit.Limit, out.Conservative = false, "0", true
			}
			if credit.AdvanceSurplus != "" {
				protected.Sub(protected, weeklyWalletAmount(credit.Limit))
			}
		}
	}
	var temporary string
	if err := tx.QueryRow(ctx, `SELECT coalesce(sum((l->>'committed')::numeric-(l->>'used')::numeric-(l->>'recovered')::numeric),0)::text
	 FROM allowance_rounds a CROSS JOIN LATERAL jsonb_array_elements(a.snapshot->'lines') l
	 JOIN participant_bindings b ON b.id=(l->>'binding')::bigint
	 WHERE a.next_check IS NOT NULL AND b.source_id=$1 AND b.upstream_user_id=$2::text::bigint`,
		env.member.Binding.SourceID, env.member.Binding.UpstreamUserID).Scan(&temporary); err != nil {
		return nil, err
	}
	out.Protected = usageDecimal(protected.Add(protected, weeklyWalletAmount(temporary)))
	return out, nil
}

func (s *Service) verifyWeeklyReclaimLedger(ctx context.Context, tx pgx.Tx, c storedConfig, kind, secret string,
	member Participant, proof *weeklyIssuanceReclaim) error {
	if !proof.hasRecoverableCredit() {
		return nil
	}
	var approved []string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(array_agg(x.snapshot #>> '{details,native_adjustment,ledger_id}'),'{}')
FROM (SELECT application_id,binding_id FROM weekly_wallet_issuances WHERE snapshot #> '{reclaim,recoveries}' IS NOT NULL
		UNION ALL SELECT application_id,binding_id FROM wallet_corrections WHERE kind='recover'
 UNION ALL SELECT a.application_id,q.binding_id FROM allowance_operations a JOIN wallet_application_requests q ON q.id=a.application_id WHERE a.kind='recover') w JOIN participant_bindings b ON b.id=w.binding_id
		JOIN wallet_application_requests r ON r.id=w.application_id
		JOIN LATERAL(SELECT snapshot FROM wallet_application_results WHERE application_id=w.application_id ORDER BY id DESC LIMIT 1) x ON true
WHERE b.source_id=$1 AND b.upstream_user_id=$2::text::bigint
		AND `+walletApplicationResolvedSQL+` AND x.snapshot->>'state'='applied'`, member.Binding.SourceID, member.Binding.UpstreamUserID).Scan(&approved); err != nil {
		return err
	}
	known := make(map[string]bool, len(approved))
	for _, id := range approved {
		known[id] = true
	}
	ledger, scan := s.nativeLedger(allowUpstreamWait(ctx), c, kind, secret, member.Binding.UpstreamUserID)
	var lastUnattributedDebit int64
	for id, row := range ledger {
		if weeklyWalletAmount(row.value).Sign() < 0 && !known[strconv.FormatInt(id, 10)] {
			lastUnattributedDebit = max(lastUnattributedDebit, id)
		}
	}
	for i := range proof.Credits {
		credit := &proof.Credits[i]
		id, _ := strconv.ParseInt(credit.LedgerID, 10, 64)
		if _, seen := ledger[id]; credit.Limit != "0" && (scan.Limit != "" || !seen || lastUnattributedDebit > id) {
			if credit.AdvanceSurplus != "" {
				proof.Protected = usageDecimal(new(big.Rat).Add(weeklyWalletAmount(proof.Protected), weeklyWalletAmount(credit.Limit)))
			}
			credit.Limit, credit.Complete, proof.Conservative = "0", false, true
		}
	}
	return nil
}

func (plan *weeklyIssuancePlan) applyReclaim(cal *weeklyCalibration, reclaim *weeklyIssuanceReclaim, cap *big.Rat) bool {
	if cal == nil || reclaim == nil || plan.Balance == nil || plan.Frozen == nil {
		return false
	}
	balance, frozen := weeklyWalletAmount(*plan.Balance), weeklyWalletAmount(*plan.Frozen)
	if balance == nil || frozen == nil || frozen.Sign() < 0 {
		return false
	}
	before := new(big.Rat).Sub(balance, frozen)
	amount := new(big.Rat).Sub(before, weeklyWalletAmount(reclaim.Protected))
	amount.Sub(amount, &cal.disputed)
	eligible := new(big.Rat)
	for _, credit := range reclaim.Credits {
		eligible.Add(eligible, weeklyWalletAmount(credit.Limit))
	}
	amount = minWeeklyAmount(amount, eligible)
	if amount.Sign() < 0 {
		amount.SetInt64(0)
	}
	amount = estimation.TruncateMoney(amount)
	if cap != nil && amount.Cmp(cap) > 0 {
		amount.Set(cap)
	}
	delta := new(big.Rat).Sub(weeklyWalletAmount(plan.Amount), amount)
	if delta.Sign() != 0 && !validNativeDelta(usageDecimal(delta)) {
		return false
	}
	plan.Delta, plan.Target = usageDecimal(delta), usageDecimal(new(big.Rat).Add(before, delta))
	reclaim.BalanceBefore, reclaim.Amount = usageDecimal(before), usageDecimal(amount)
	if cal.disputed.Sign() > 0 {
		reclaim.DeferredDebt = usageDecimal(&cal.disputed)
		reclaim.Conservative = true
	}
	if cap != nil {
		reclaim.ConfirmedLimit = usageDecimal(cap)
	}
	left := new(big.Rat).Set(amount)
	recovered := make(map[weeklyReclaimCycleKey]*big.Rat)
	for _, credit := range reclaim.Credits {
		if left.Sign() == 0 {
			break
		}
		take := new(big.Rat).Set(minWeeklyAmount(left, weeklyWalletAmount(credit.Limit)))
		if take.Sign() <= 0 {
			continue
		}
		entry := weeklyIssuanceOffset{Origin: credit.Origin, Cycle: credit.Cycle, Amount: usageDecimal(take)}
		reclaim.Recoveries = append(reclaim.Recoveries, entry)
		key := reclaimCycleKey(credit.Cycle)
		if recovered[key] == nil {
			recovered[key] = new(big.Rat)
		}
		recovered[key].Add(recovered[key], take)
		left.Sub(left, take)
	}
	for _, entry := range cal.repayable {
		left := recovered[reclaimCycleKey(entry.Cycle)]
		if left == nil || left.Sign() == 0 {
			continue
		}
		paid := minWeeklyAmount(weeklyWalletAmount(entry.Amount), left)
		entry.Amount = usageDecimal(paid)
		reclaim.Repayments = append(reclaim.Repayments, entry)
		left.Sub(left, paid)
	}
	plan.Reclaim = reclaim
	return true
}

type weeklyReclaimConsent struct {
	Basis        string
	Amount       string
	Balance      string
	Frozen       string
	Protected    string
	LastIssuance string
	Expires      time.Time
}

func (s *Service) sealWeeklyReclaim(source, basis string, plan *weeklyIssuancePlan, lastIssuance string, expires time.Time) (string, error) {
	if plan.Balance == nil || plan.Frozen == nil {
		return "", weeklyIssuanceBlock("WALLET_FIELDS_UNVERIFIED")
	}
	body, err := json.Marshal(weeklyReclaimConsent{Basis: basis, Amount: plan.Reclaim.Amount, LastIssuance: lastIssuance,
		Balance: *plan.Balance, Frozen: *plan.Frozen, Protected: plan.Reclaim.Protected, Expires: expires})
	if err != nil {
		return "", err
	}
	sealed, err := s.encrypt(source, "weekly_reclaim", string(body))
	return base64.RawURLEncoding.EncodeToString(sealed), err
}

func (s *Service) weeklyReclaimCap(ctx context.Context, tx pgx.Tx, member Participant, manual *weeklyWalletManual, plan *weeklyIssuancePlan, proof *weeklyIssuanceReclaim) (*big.Rat, error) {
	if manual == nil {
		return nil, nil
	}
	if manual.forced != nil {
		confirmed := manual.forced.row.Issuance.Reclaim
		if confirmed == nil || confirmed.Amount != "0" && confirmed.Amount != manual.reclaimConfirmation ||
			!manual.forced.matchesBalance(plan.Balance, plan.Frozen) || proof.Protected != confirmed.Protected {
			return nil, weeklyIssuanceBlock("BASIS_CHANGED")
		}
		return weeklyWalletAmount(confirmed.Amount), nil
	}
	if manual.reclaimConfirmation == "" {
		if len(manual.recoveries) != 0 {
			return nil, weeklyIssuanceBlock("BASIS_CHANGED")
		}
		return new(big.Rat), nil
	}
	if s.aead == nil || len(manual.reclaimConfirmation) > 1024 {
		return nil, weeklyIssuanceBlock("BASIS_CHANGED")
	}
	sealed, err := base64.RawURLEncoding.DecodeString(manual.reclaimConfirmation)
	if err != nil {
		return nil, weeklyIssuanceBlock("BASIS_CHANGED")
	}
	body, err := secretbox.Open(s.aead, sealed, []byte(member.Binding.SourceID+":weekly_reclaim"))
	var consent weeklyReclaimConsent
	if err != nil || json.Unmarshal(body, &consent) != nil || consent.Basis != manual.basis || !s.monitoringNow().Before(consent.Expires) ||
		plan.Balance == nil || plan.Frozen == nil || *plan.Balance != consent.Balance || *plan.Frozen != consent.Frozen ||
		proof.Protected != consent.Protected {
		return nil, weeklyIssuanceBlock("BASIS_CHANGED")
	}
	cap := weeklyWalletAmount(consent.Amount)
	if cap == nil || cap.Sign() <= 0 || !estimation.HasCentPrecision(consent.Amount) {
		return nil, weeklyIssuanceBlock("BASIS_CHANGED")
	}
	var lastIssuance string
	if err = tx.QueryRow(ctx, `SELECT COALESCE(MAX(id),0)::text FROM weekly_wallet_issuances WHERE binding_id=$1`, member.Binding.ID).Scan(&lastIssuance); err != nil {
		return nil, err
	}
	if lastIssuance != consent.LastIssuance {
		return nil, weeklyIssuanceBlock("BASIS_CHANGED")
	}
	manual.reclaimExpires = consent.Expires
	return cap, nil
}
