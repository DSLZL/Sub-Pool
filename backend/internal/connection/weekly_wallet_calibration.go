package connection

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"sub-pool/backend/internal/estimation"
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
	DebtEvidence   []weeklyProtectedCycle `json:"debt_evidence,omitempty"`
	DeferredDebt   string                 `json:"deferred_debt,omitempty"`
	ConfirmedLimit string                 `json:"confirmed_limit,omitempty"`
	Conservative   bool                   `json:"conservative"`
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
	scope        weeklyCalibrationScope
	pools        []string
	authority    []weeklyIssuanceAuthority
	accounts     map[weeklyWalletAccountKey]storedAccount
	issued       map[weeklyWalletAccountKey]*big.Rat
	repayable    []weeklyIssuanceOffset
	debtEvidence []weeklyProtectedCycle
	disputed     big.Rat
}

func weeklyCycleIssued(book weeklyIssuanceBook, cycle weeklyWalletCycle) (*big.Rat, bool) {
	issued := new(big.Rat)
	for _, item := range book {
		if item.retry || item.weeklyWalletAccountKey != cycle.weeklyWalletAccountKey || !item.End.Equal(cycle.End) {
			continue
		}
		amount := weeklyWalletAmount(item.Amount)
		if item.ambiguous || amount == nil || amount.Sign() < 0 {
			return nil, false
		}
		issued.Add(issued, amount)
	}
	return issued, true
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
		accounts: make(map[weeklyWalletAccountKey]storedAccount), issued: make(map[weeklyWalletAccountKey]*big.Rat),
	}
	for _, p := range pools {
		cal.pools = append(cal.pools, p.ID)
		for _, id := range p.AccountIDs {
			if !slices.Contains(p.ReadyAccounts, id) || len(cal.authority) >= 500 {
				return nil, nil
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
			view, _, err := readNativeWeeklyPlan(ctx, tx, a, env.config, env.policy, now)
			if err != nil {
				return nil, err
			}
			if view == nil || view.Period == nil || view.Observation == nil {
				return nil, nil
			}
			key := weeklyWalletAccountKey{p.ID, id}
			cycle := weeklyWalletCycle{key, view.Period.StartAt.UTC().Truncate(time.Microsecond), view.Period.EndAt.UTC().Truncate(time.Microsecond)}
			var previous *weeklyIssuancePosition
			for i := range book {
				item := &book[i]
				if item.weeklyWalletAccountKey == key && (previous == nil || item.End.After(previous.End)) {
					previous = item
				}
			}
			cycle, ok := normalizeWeeklyIssuanceCycle(cycle, view.Observation.At, previous)
			if !ok || now.Before(cycle.Start) {
				return nil, nil
			}
			cal.accounts[key] = a
			expired := cycle
			if now.Before(cycle.End) {
				issued, ok := weeklyCycleIssued(book, cycle)
				if !ok {
					return nil, nil
				}
				cal.scope.Active = append(cal.scope.Active, cycle)
				cal.issued[key] = issued
				expired = weeklyWalletCycle{key, cycle.Start.Add(-nativeWeek), cycle.Start}
			}
			if expired.End.Before(env.member.Binding.StartedAt) {
				continue
			}
			var applied bool
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM weekly_wallet_issuance_phases k
			 JOIN weekly_wallet_issuances w ON w.id=k.issuance_id
			 LEFT JOIN wallet_application_requests r ON r.id=w.application_id
			 WHERE k.source_id=$1 AND k.upstream_user_id=$2::text::bigint AND k.pool_id=$3 AND k.account_id=$4
			 AND k.phase='reclaim' AND k.period_end BETWEEN $5 AND $6
			 AND (w.application_id IS NULL OR `+walletApplicationSnapshotSQL+`->>'state'='applied'))`,
				env.member.Binding.SourceID, env.member.Binding.UpstreamUserID, key.PoolID, key.AccountID,
				expired.End.Add(-nativeResetDrift), expired.End.Add(nativeResetDrift)).Scan(&applied)
			if err != nil {
				return nil, err
			}
			if !applied {
				cal.scope.Expired = append(cal.scope.Expired, expired)
			}
		}
	}
	if len(cal.accounts) == 0 {
		return nil, nil
	}
	if err := cal.prepareDebt(ctx, tx, env, book, now); err != nil {
		return nil, err
	}
	return cal, nil
}

func (cal *weeklyCalibration) prepareDebt(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, book weeklyIssuanceBook, now time.Time) error {
	debts := book.debtBalances()
	slices.SortStableFunc(book, func(a, b weeklyIssuancePosition) int {
		if weeklyWalletCycleOrder(a.weeklyWalletCycle, b.weeklyWalletCycle) {
			return -1
		}
		if weeklyWalletCycleOrder(b.weeklyWalletCycle, a.weeklyWalletCycle) {
			return 1
		}
		return 0
	})
	for i := range book {
		item := &book[i]
		debt := debts[item.origin]
		if debt == nil || debt.Sign() <= 0 || item.End.After(now) {
			continue
		}
		account, present := cal.accounts[item.weeklyWalletAccountKey]
		issued, verified := weeklyCycleIssued(book, item.weeklyWalletCycle)
		var use weeklyWalletUsageResult
		if present && verified {
			var err error
			use, err = readWeeklyWalletUsage(ctx, tx, env.config, weeklyWalletUsageRequest{
				Key:     weeklyWalletUsageKey{item.weeklyWalletAccountKey, usageDayRange{Start: item.Start, End: item.End}},
				Account: account,
			}, env.member.Binding.UpstreamUserID)
			if err != nil {
				return err
			}
		}
		if !use.Ready {
			item.heldDebt = debt
			cal.disputed.Add(&cal.disputed, debt)
			continue
		}
		spent := weeklyReclaimSpent(use, map[string]bool{})
		cal.debtEvidence = append(cal.debtEvidence, weeklyProtectedCycle{
			weeklyWalletCycle: item.weeklyWalletCycle, Name: account.Name, Issued: usageDecimal(issued), Spent: usageDecimal(spent),
			Cutoff: item.End, Captures: append([]string{}, use.references()...), Complete: true,
		})
		unused := item.unusedOveradvance(issued, spent, debt)
		if unused.Sign() > 0 {
			item.heldDebt = unused
			cal.repayable = append(cal.repayable, weeklyIssuanceOffset{item.origin, item.weeklyWalletCycle, usageDecimal(item.heldDebt)})
		}
	}
	return nil
}

func (item weeklyIssuancePosition) unusedOveradvance(issued, spent, debt *big.Rat) *big.Rat {
	unused := new(big.Rat).Sub(issued, spent)
	if grossDebt := weeklyWalletAmount(item.Debt); unused.Cmp(grossDebt) > 0 {
		unused.Set(grossDebt)
	}
	if item.repaid != nil {
		unused.Sub(unused, item.repaid)
	}
	return minWeeklyAmount(unused, debt)
}

func weeklyReclaimSpent(use weeklyWalletUsageResult, seen map[string]bool) *big.Rat {
	spent := new(big.Rat)
	for _, item := range use.Uses {
		if !seen[item.ID] {
			spent.Add(spent, weeklyWalletAmount(item.Cost))
			seen[item.ID] = true
		}
	}
	return spent
}

func (cal *weeklyCalibration) readProtection(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, cutoff time.Time) (*weeklyIssuanceReclaim, error) {
	out := &weeklyIssuanceReclaim{
		Cutoff: cutoff, Cycles: []weeklyProtectedCycle{}, Pools: cal.pools, Expired: cal.scope.Expired,
		Conservative: cal.disputed.Sign() > 0,
	}
	seen := make(map[string]bool)
	protected := new(big.Rat)
	for _, cycle := range cal.scope.Active {
		issued := cal.issued[cycle.weeklyWalletAccountKey]
		row := weeklyProtectedCycle{weeklyWalletCycle: cycle, Name: cal.accounts[cycle.weeklyWalletAccountKey].Name, Issued: usageDecimal(issued), Spent: "0", Cutoff: cutoff, Captures: []string{}}
		if cutoff.After(cycle.Start) {
			req := weeklyWalletUsageRequest{
				Key:     weeklyWalletUsageKey{cycle.weeklyWalletAccountKey, usageDayRange{Start: cycle.Start, End: cutoff}},
				Account: cal.accounts[cycle.weeklyWalletAccountKey],
			}
			end, err := weeklyWalletCoveredThrough(ctx, tx, env.config, req)
			if err != nil {
				return nil, err
			}
			if end.After(cycle.Start) {
				req.Key.Range.End = end
				use, err := readWeeklyWalletUsage(ctx, tx, env.config, req, env.member.Binding.UpstreamUserID)
				if err != nil {
					return nil, err
				}
				if use.Ready {
					row.Spent, row.Cutoff = usageDecimal(weeklyReclaimSpent(use, seen)), end
					row.Captures = append(row.Captures, use.references()...)
					row.Complete = end.Equal(cutoff)
				}
			}
		} else {
			row.Complete = true
		}
		out.Conservative = out.Conservative || !row.Complete
		out.Cycles = append(out.Cycles, row)
		protected.Add(protected, issued).Sub(protected, weeklyWalletAmount(row.Spent))
	}
	if protected.Sign() < 0 {
		protected.SetInt64(0)
	}
	out.Protected = usageDecimal(protected)
	return out, nil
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
	reclaim.DebtEvidence = cal.debtEvidence
	if cal.disputed.Sign() > 0 {
		reclaim.DeferredDebt = usageDecimal(&cal.disputed)
		reclaim.Conservative = true
	}
	if cap != nil {
		reclaim.ConfirmedLimit = usageDecimal(cap)
	}
	left := new(big.Rat).Set(amount)
	for _, entry := range cal.repayable {
		if left.Sign() == 0 {
			break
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
	LastIssuance string
	Expires      time.Time
}

func (s *Service) sealWeeklyReclaim(source, basis, amount, lastIssuance string, expires time.Time) (string, error) {
	body, err := json.Marshal(weeklyReclaimConsent{basis, amount, lastIssuance, expires})
	if err != nil {
		return "", err
	}
	sealed, err := s.encrypt(source, "weekly_reclaim", string(body))
	return base64.RawURLEncoding.EncodeToString(sealed), err
}

func (s *Service) weeklyReclaimCap(ctx context.Context, tx pgx.Tx, member Participant, manual *weeklyWalletManual) (*big.Rat, error) {
	if manual == nil {
		return nil, nil
	}
	if manual.reclaimConfirmation == "" {
		return new(big.Rat), nil
	}
	if s.aead == nil || len(manual.reclaimConfirmation) > 1024 {
		return nil, weeklyIssuanceBlock("BASIS_CHANGED")
	}
	sealed, err := base64.RawURLEncoding.DecodeString(manual.reclaimConfirmation)
	if err != nil || len(sealed) < s.aead.NonceSize() {
		return nil, weeklyIssuanceBlock("BASIS_CHANGED")
	}
	n := s.aead.NonceSize()
	body, err := s.aead.Open(nil, sealed[:n], sealed[n:], []byte(member.Binding.SourceID+":weekly_reclaim"))
	var consent weeklyReclaimConsent
	if err != nil || json.Unmarshal(body, &consent) != nil || consent.Basis != manual.basis || !s.monitoringNow().Before(consent.Expires) {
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
	return cap, nil
}
