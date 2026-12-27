package connection

import (
	"context"
	"math/big"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

type weeklyWalletUsageKey struct {
	Account weeklyWalletAccountKey
	Range   usageDayRange
}

type weeklyWalletUsageRequest struct {
	Key     weeklyWalletUsageKey
	Account storedAccount
}

type weeklyWalletUsageProof struct {
	Day     time.Time
	Range   usageDayRange
	Capture string
}

type weeklyWalletUsageResult struct {
	Uses   []weeklyWalletUse
	Proofs []weeklyWalletUsageProof
	Ready  bool
}

type weeklySettlementDemand struct {
	weeklyWalletUsageRequest
	expires time.Time
	stale   bool
	cutoff  *time.Time
}

type weeklySettlementUsage struct {
	weeklyWalletAccountKey
	Cutoff       time.Time `json:"cutoff"`
	Captures     []string  `json:"captures"`
	Spent        string    `json:"spent"`
	AdvanceSpent string    `json:"advance_spent"`
	uses         []weeklyWalletUse
}

func readWeeklySettlementUsage(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, cycle weeklyWalletCycle, account storedAccount, contractID string, now time.Time) (*weeklySettlementUsage, *weeklySettlementDemand, error) {
	estimate := env.estimates[account.ID]
	observed := estimate.view.Observation.At
	if estimate.wallet != nil {
		observed = estimate.wallet.Result.Observation.At
	}
	staleAfter := time.Duration(env.policy.StaleAfterSeconds) * time.Second
	earliest := maxTime(maxTime(cycle.Start, observed), now.Add(-staleAfter))
	earliest = maxTime(earliest, env.member.Binding.StartedAt)
	cutoff, fixed := env.settlementCutoffs[cycle.weeklyWalletAccountKey]
	if !fixed {
		var pending *time.Time
		if err := tx.QueryRow(ctx, `SELECT MAX((checkpoint->>'settlement_cutoff')::timestamptz)
			FROM usage_day_jobs j JOIN pool_contracts pc ON pc.id=$7 WHERE j.source_id=$1 AND j.account_id=$2 AND j.connection_revision=$3
			AND j.fingerprint=$4 AND j.day >= ($5::timestamptz AT TIME ZONE 'UTC')::date
			AND (checkpoint->>'settlement_cutoff')::timestamptz BETWEEN GREATEST($5,pc.effective_at) AND $6`,
			account.SourceID, account.ID, env.config.Revision, account.fingerprint, earliest, now, contractID).Scan(&pending); err != nil {
			return nil, nil, err
		}
		cutoff = now
		if pending != nil {
			cutoff = *pending
		}
	}
	if !cutoff.After(cycle.Start) || cutoff.Before(earliest) || cutoff.After(now) || !cutoff.Before(cycle.End) {
		return nil, nil, nil
	}
	request := weeklyWalletUsageRequest{weeklyWalletUsageKey{cycle.weeklyWalletAccountKey, usageDayRange{cycle.Start, cutoff}}, account}
	probe := request
	probe.Key.Range.End = now
	covered, err := weeklyWalletCoveredThrough(ctx, tx, env.config, probe)
	if err != nil {
		return nil, nil, err
	}
	if covered.After(cutoff) {
		request.Key.Range.End = covered
	}
	usage, err := readWeeklyWalletSettlementUsage(ctx, tx, env, request)
	if err != nil {
		return nil, nil, err
	}
	if !usage.Ready {
		stale := estimate.view.State == "source_stale"
		expires := estimate.view.Observation.At.Add(staleAfter)
		if stale {
			expires = estimate.view.Period.EndAt
		}
		return nil, &weeklySettlementDemand{request, expires, stale, &request.Key.Range.End}, nil
	}
	if fixed && request.Key.Range.End.After(cutoff) && !slices.ContainsFunc(usage.Uses, func(use weeklyWalletUse) bool {
		return !use.At.Before(cutoff)
	}) {
		request.Key.Range.End = cutoff
		usage.Proofs = slices.DeleteFunc(usage.Proofs, func(proof weeklyWalletUsageProof) bool {
			return !proof.Range.Start.Before(cutoff)
		})
	}
	if ready, err := excludeAllowanceDebits(ctx, tx, env.member.Binding.ID, cycle.weeklyWalletAccountKey, usage.Uses); err != nil || !ready {
		return nil, nil, err
	}
	var spent big.Rat
	for _, use := range usage.Uses {
		spent.Add(&spent, weeklyWalletAmount(use.Cost))
	}
	return &weeklySettlementUsage{
		weeklyWalletAccountKey: cycle.weeklyWalletAccountKey, Cutoff: request.Key.Range.End.UTC(), Captures: usage.references(),
		Spent: usageDecimal(&spent), AdvanceSpent: "0", uses: usage.Uses,
	}, nil, nil
}

func readWeeklyAdvanceDebt(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, item weeklyIssuanceContribution,
	account storedAccount, book weeklyIssuanceBook) (string, *weeklySettlementDemand, error) {
	index := slices.IndexFunc(book, func(previous weeklyIssuancePosition) bool {
		return previous.Phase == "settlement" && !previous.retry && previous.AdvanceSurplus != "" && item.follows(previous.weeklyIssuanceContribution)
	})
	if index < 0 {
		return "", nil, nil
	}
	previous := &book[index]
	var recorded bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM wallet_debts WHERE id=$1)`, previous.origin).Scan(&recorded); err != nil || recorded {
		return "", nil, err
	}
	credits := book.advances(previous.weeklyIssuanceContribution)
	surplus, gross := weeklyWalletAmount(previous.AdvanceSurplus), book.formalGross(previous)
	if previous.ambiguous || len(credits) == 0 || credits[0].origin != previous.Advance || surplus == nil || gross == nil {
		return "legacy_credit_unverified", nil, nil
	}
	credit := credits[0]
	recovered := new(big.Rat)
	for _, part := range credits {
		if part.bindingID != previous.bindingID || part.ambiguous || part.recoveryUnverified || part.confirmedAt == nil || !validRevision(part.ledgerID) ||
			!part.recordedAt.Before(previous.End) || !part.confirmedAt.Before(previous.End) {
			return "legacy_credit_unverified", nil, nil
		}
		if part.recovered != nil {
			recovered.Add(recovered, part.recovered)
		}
	}
	remaining := new(big.Rat).Sub(surplus, recovered)
	if remaining.Sign() <= 0 {
		return "", nil, nil
	}
	request := weeklyWalletUsageRequest{weeklyWalletUsageKey{previous.weeklyWalletAccountKey, usageDayRange{credit.recordedAt, previous.End}}, account}
	use, err := readWeeklyWalletSettlementUsage(ctx, tx, env, request)
	if err != nil {
		return "", nil, err
	}
	if !use.Ready {
		return "usage_unavailable", &weeklySettlementDemand{weeklyWalletUsageRequest: request, expires: item.End}, nil
	}
	if ready, err := excludeAllowanceDebits(ctx, tx, env.member.Binding.ID, previous.weeklyWalletAccountKey, use.Uses); err != nil || !ready {
		return "usage_conflict", nil, err
	}
	spent, certain := allocateWeeklyCreditUses(credits, use.Uses, make(map[string]*big.Rat))
	if !certain {
		return "usage_conflict", nil, nil
	}
	var used big.Rat
	for i := range spent {
		used.Add(&used, &spent[i])
	}
	debt := minWeeklyAmount(new(big.Rat).Sub(&used, gross), remaining)
	if debt.Sign() > 0 {
		previous.advanceDebt = &weeklyIssuanceOffset{Origin: previous.origin, Cycle: previous.weeklyWalletCycle, Amount: usageDecimal(debt), AdvanceUsage: &weeklyAdvanceUsage{
			AdvanceOrigin: credit.origin, LedgerID: credit.ledgerID, Spent: usageDecimal(&used),
			Recovered: usageDecimal(recovered), Captures: use.references(),
		}}
	}
	return "", nil, nil
}

func queueWeeklySettlementDemands(ctx context.Context, tx pgx.Tx, c storedConfig, entry weeklyWalletEntry) error {
	for _, demand := range entry.settlementDemands {
		if err := queueWeeklyUsage(ctx, tx, c, demand.Account, demand.Key.Range, entry.RecordedAt, demand.expires, true, demand.stale, demand.cutoff); err != nil {
			return err
		}
	}
	return nil
}

func (r weeklyWalletUsageResult) references() []string {
	var refs []string
	for _, proof := range r.Proofs {
		refs = append(refs, proof.Day.Format(weeklyDate)+":capture:"+proof.Capture)
	}
	return refs
}

func readWeeklyWalletUsage(ctx context.Context, tx pgx.Tx, c storedConfig, request weeklyWalletUsageRequest, user string, scope ...usageDayRange) (weeklyWalletUsageResult, error) {
	window := request.Key.Range
	if window.End.Sub(window.Start) > 31*24*time.Hour {
		return weeklyWalletUsageResult{}, nil
	}
	var result weeklyWalletUsageResult
	var seen map[string]weeklyWalletUse
	if len(scope) != 0 {
		seen = make(map[string]weeklyWalletUse)
	}
	for day := window.Start.UTC().Truncate(24 * time.Hour); day.Before(window.End); day = day.AddDate(0, 0, 1) {
		part := window.intersect(usageCalendarDay(day))
		proof, err := readUsageDayProof(ctx, tx, c, request.Account, day)
		if err != nil || proof.Capture == "" || !usageDayRangesCover(proof.Ranges, part) {
			return weeklyWalletUsageResult{}, err
		}
		result.Proofs = append(result.Proofs, weeklyWalletUsageProof{Day: day, Range: part, Capture: proof.Capture})
		var after int64
		for {
			facts, next, err := readUsageDayFacts(ctx, tx, proof.Capture, user, after)
			if err != nil {
				return weeklyWalletUsageResult{}, err
			}
			for _, fact := range facts {
				if !part.contains(fact.CreatedAt) || fact.UserID != nil && *fact.UserID != user || fact.BillingCandidate == "subscription" {
					continue
				}
				if seen != nil && !usageDayRangesContain(scope, fact.CreatedAt) {
					continue
				}
				text := fact.Metrics["actual_cost"]
				if fact.UserID == nil || fact.BillingCandidate != "wallet" || text == nil {
					return weeklyWalletUsageResult{}, nil
				}
				cost := weeklyWalletAmount(*text)
				if cost == nil || cost.Sign() < 0 {
					return weeklyWalletUsageResult{}, nil
				}
				use := weeklyWalletUse{fact.ID, request.Key.Account, fact.CreatedAt, usageDecimal(cost)}
				if seen != nil {
					if previous, found := seen[use.ID]; found {
						if !previous.At.Equal(use.At) || previous.Cost != use.Cost {
							return weeklyWalletUsageResult{}, nil
						}
						continue
					}
					seen[use.ID] = use
				}
				result.Uses = append(result.Uses, use)
			}
			if len(facts) < usageLocalPageSize {
				break
			}
			after = next
		}
	}
	result.Ready = true
	return result, nil
}

func readWeeklyWalletSettlementUsage(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, request weeklyWalletUsageRequest) (weeklyWalletUsageResult, error) {
	account, window := request.Account, request.Key.Range
	start := maxTime(window.Start, env.member.Binding.StartedAt)
	rows, err := tx.Query(ctx, `SELECT GREATEST(c.effective_at,$6::timestamptz),LEAST(c.ended_at,$7::timestamptz)
		FROM pool_contracts c JOIN pool_contract_accounts a ON a.contract_id=c.id
		JOIN pool_contract_participants m ON m.contract_id=c.id
		WHERE c.pool_id=$1 AND a.account_id=$2 AND m.binding_id=$3 AND c.source_id=$4 AND a.source_id=$4
		AND m.participant_id=$8
		AND a.resource_fingerprint=$5 AND c.enabled AND c.effective_at<$7 AND (c.ended_at IS NULL OR c.ended_at>$6)
		ORDER BY c.effective_at`, request.Key.Account.PoolID, account.ID, env.member.Binding.ID, account.SourceID, account.fingerprint, start, window.End, env.member.ID)
	if err != nil {
		return weeklyWalletUsageResult{}, err
	}
	defer rows.Close()
	var scope []usageDayRange
	for rows.Next() {
		var span usageDayRange
		if err = rows.Scan(&span.Start, &span.End); err != nil {
			return weeklyWalletUsageResult{}, err
		}
		if !span.Start.Before(span.End) {
			continue
		}
		if len(scope) != 0 && span.Start.Before(scope[len(scope)-1].End) {
			return weeklyWalletUsageResult{}, nil
		}
		scope = append(scope, span)
	}
	if err = rows.Err(); err != nil || len(scope) == 0 {
		return weeklyWalletUsageResult{}, err
	}
	return readWeeklyWalletUsage(ctx, tx, env.config, request, env.member.Binding.UpstreamUserID, scope...)
}

func weeklyWalletCoveredThrough(ctx context.Context, tx pgx.Tx, c storedConfig, request weeklyWalletUsageRequest) (time.Time, error) {
	window := request.Key.Range
	if window.End.Sub(window.Start) > 31*24*time.Hour {
		return window.Start, nil
	}
	for day := window.Start.UTC().Truncate(24 * time.Hour); day.Before(window.End); day = day.AddDate(0, 0, 1) {
		part := window.intersect(usageCalendarDay(day))
		proof, err := readUsageDayProof(ctx, tx, c, request.Account, day)
		if err != nil {
			return time.Time{}, err
		}
		if proof.Capture != "" && usageDayRangesCover(proof.Ranges, part) {
			continue
		}
		for _, r := range proof.Ranges {
			if r.contains(part.Start) {
				return r.End, nil
			}
		}
		return part.Start, nil
	}
	return window.End, nil
}
