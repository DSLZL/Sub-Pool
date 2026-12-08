package connection

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"sub-pool/backend/internal/estimation"
)

type weeklyIssuanceOffset struct {
	Origin       string              `json:"origin"`
	Cycle        weeklyWalletCycle   `json:"cycle"`
	Amount       string              `json:"amount"`
	AdvanceUsage *weeklyAdvanceUsage `json:"advance_usage,omitempty"`
}

type weeklyAdvanceUsage struct {
	AdvanceOrigin string   `json:"advance_origin"`
	LedgerID      string   `json:"ledger_id"`
	Spent         string   `json:"spent"`
	Recovered     string   `json:"recovered"`
	Captures      []string `json:"captures"`
}

type weeklyIssuanceUsage struct {
	Observed     time.Time `json:"observed_at"`
	Rows         int       `json:"rows"`
	Unattributed int       `json:"unattributed_rows"`
	CostIssues   int       `json:"cost_issue_rows"`
}

type weeklyIssuanceIssue struct {
	weeklyWalletGroupIssue
	Usage         *weeklyIssuanceUsage       `json:"usage,omitempty"`
	CycleConflict *weeklyWalletCycleConflict `json:"cycle_conflict,omitempty"`
}

type weeklyIssuanceContribution struct {
	weeklyWalletCycle
	Name           string                 `json:"name"`
	Phase          string                 `json:"phase"`
	ContractID     string                 `json:"contract_id"`
	EstimateID     *string                `json:"estimate_id"`
	Share          string                 `json:"share_percent"`
	Gross          string                 `json:"gross"`
	Prior          string                 `json:"prior_issued"`
	Amount         string                 `json:"amount"`
	Debt           string                 `json:"debt"`
	Tail           string                 `json:"tail"`
	Offsets        []weeklyIssuanceOffset `json:"offsets"`
	Advance        string                 `json:"advance_origin,omitempty"`
	AdvanceSurplus string                 `json:"advance_surplus,omitempty"`
	Usage          *weeklyIssuanceUsage   `json:"usage,omitempty"`
	conflict       *weeklyWalletCycleConflict

	bindingID       string
	settlementUsage *weeklySettlementUsage
}

func (item weeklyIssuanceContribution) follows(previous weeklyIssuanceContribution) bool {
	gap := item.Start.Sub(previous.End)
	return item.bindingID == previous.bindingID && item.weeklyWalletAccountKey == previous.weeklyWalletAccountKey &&
		gap >= 0 && gap <= nativeResetDrift
}

type weeklyIssuancePlan struct {
	Amount          string                       `json:"amount"`
	OutstandingDebt string                       `json:"outstanding_debt"`
	Balance         *string                      `json:"balance"`
	Frozen          *string                      `json:"frozen"`
	Contributions   []weeklyIssuanceContribution `json:"contributions"`
	Reclaim         *weeklyIssuanceReclaim       `json:"reclaim,omitempty"`
	Target          string                       `json:"target,omitempty"`
	Delta           string                       `json:"delta,omitempty"`
}

func (plan *weeklyIssuancePlan) nativeDelta() string {
	if plan.Delta != "" {
		return plan.Delta
	}
	return plan.Amount
}

type weeklyIssuanceAuthority struct {
	PoolID          string `json:"pool_id"`
	PoolRevision    string `json:"pool_revision"`
	ContractID      string `json:"contract_id"`
	ControlRevision string `json:"control_revision"`
	AccountID       string `json:"account_id"`
	AccountRevision string `json:"account_revision"`
	ActorID         string `json:"actor_id"`
	ActorRevision   string `json:"actor_revision"`
}

type weeklyIssuanceRecord struct {
	*weeklyIssuancePlan
	Authority      []weeklyIssuanceAuthority `json:"authority,omitempty"`
	WalletGrant    string                    `json:"wallet_grant_id,omitempty"`
	PolicyRevision string                    `json:"policy_revision,omitempty"`
	Calibration    *weeklyCalibrationScope   `json:"calibration,omitempty"`

	SettlementUsage []weeklySettlementUsage `json:"settlement_usage,omitempty"`
}

type weeklyIssuancePosition struct {
	weeklyIssuanceContribution
	origin             string
	ambiguous          bool
	retry              bool
	repaid             *big.Rat
	heldDebt           *big.Rat
	recordedAt         time.Time
	confirmedAt        *time.Time
	ledgerID           string
	recovered          *big.Rat
	recoveryUnverified bool
	advanceDebt        *weeklyIssuanceOffset
}

type weeklyIssuanceBook []weeklyIssuancePosition

func (book weeklyIssuanceBook) debtBalances() map[string]*big.Rat {
	balances := make(map[string]*big.Rat)
	for _, position := range book {
		if position.retry {
			continue
		}
		debt := weeklyWalletAmount(position.Debt)
		if position.advanceDebt != nil {
			debt = weeklyWalletAmount(position.advanceDebt.Amount)
		}
		if debt != nil && debt.Sign() > 0 {
			if position.repaid != nil {
				debt.Sub(debt, position.repaid)
			}
			balances[position.origin] = debt
		}
	}
	for _, position := range book {
		if position.retry {
			continue
		}
		for _, offset := range position.Offsets {
			if balance := balances[offset.Origin]; balance != nil {
				balance.Sub(balance, weeklyWalletAmount(offset.Amount))
			}
		}
	}
	return balances
}

func (book weeklyIssuanceBook) apply(plan *weeklyIssuancePlan) []weeklyIssuanceIssue {
	slices.SortFunc(plan.Contributions, func(a, b weeklyIssuanceContribution) int {
		return compareWeeklyWalletCycle(a.weeklyWalletCycle, b.weeklyWalletCycle)
	})
	slices.SortFunc(book, func(a, b weeklyIssuancePosition) int {
		return compareWeeklyWalletCycle(a.weeklyWalletCycle, b.weeklyWalletCycle)
	})
	debts := book.debtBalances()
	var outstanding big.Rat
	for _, debt := range debts {
		if debt.Sign() > 0 {
			outstanding.Add(&outstanding, debt)
		}
	}
	plan.OutstandingDebt = usageDecimal(&outstanding)
	for _, position := range book {
		if position.heldDebt != nil {
			debts[position.origin].Sub(debts[position.origin], position.heldDebt)
		}
	}
	var issues []weeklyIssuanceIssue
	total := new(big.Rat)
	ready := plan.Contributions[:0]
	for _, item := range plan.Contributions {
		item.Prior, item.Debt, item.Tail = "0", "0", "0"
		item.Offsets = []weeklyIssuanceOffset{}
		gross := weeklyWalletAmount(item.Gross)
		net := new(big.Rat).Set(gross)
		var advance *weeklyIssuancePosition
		for _, position := range book {
			if position.retry || item.Phase != "settlement" || position.Phase != "advance" || position.weeklyWalletAccountKey != item.weeklyWalletAccountKey || !position.phaseEnd().Equal(item.phaseEnd()) {
				continue
			}
			advance = &position
			item.Advance, item.Prior = position.origin, position.Amount
			net.Sub(net, weeklyWalletAmount(position.Amount))
			for _, previous := range position.Offsets {
				net.Sub(net, weeklyWalletAmount(previous.Amount))
			}
		}
		if advance != nil && advance.bindingID == item.bindingID && !advance.ambiguous && !advance.recoveryUnverified &&
			advance.confirmedAt != nil && validRevision(advance.ledgerID) {
			surplus := new(big.Rat).Sub(weeklyWalletAmount(advance.Amount), gross)
			if surplus.Sign() > 0 {
				item.AdvanceSurplus = usageDecimal(surplus)
			}
		}
		if net.Sign() < 0 {
			net.SetInt64(0)
		}
		if usage := item.settlementUsage; usage != nil {
			uncovered := weeklyWalletAmount(usage.Spent)
			if advance != nil && weeklyWalletAmount(advance.Amount).Sign() > 0 {
				spent, certain := allocateWeeklyCreditUses([]weeklyIssuancePosition{*advance}, usage.uses, make(map[string]*big.Rat))
				if !certain {
					issues = append(issues, weeklyIssuanceIssue{weeklyWalletGroupIssue: weeklyWalletGroupIssue{item.weeklyWalletAccountKey, "usage_conflict"}, Usage: item.Usage})
					continue
				}
				usage.AdvanceSpent = usageDecimal(&spent[0])
				uncovered.Sub(uncovered, &spent[0])
			}
			net.Sub(net, uncovered)
			if net.Sign() < 0 {
				net.SetInt64(0)
			}
		}
		for _, position := range book {
			debt := debts[position.origin]
			if net.Sign() == 0 || debt == nil || debt.Sign() <= 0 || position.End.After(item.Start) {
				continue
			}
			term := weeklyIssuanceOffset{Origin: position.origin, Cycle: position.weeklyWalletCycle}
			if position.advanceDebt != nil {
				if !item.follows(position.weeklyIssuanceContribution) {
					continue
				}
				term.AdvanceUsage = position.advanceDebt.AdvanceUsage
			}
			offset := net
			if net.Cmp(debt) > 0 {
				offset = debt
			}
			term.Amount = usageDecimal(offset)
			item.Offsets = append(item.Offsets, term)
			net.Sub(net, offset)
		}
		minor := estimation.TruncateMoney(net)
		sum := new(big.Rat).Add(total, minor)
		item.Amount = usageDecimal(minor)
		if minor.Sign() > 0 && (!validNativeDelta(item.Amount) || !validNativeDelta(usageDecimal(sum))) {
			issues = append(issues, weeklyIssuanceIssue{weeklyWalletGroupIssue: weeklyWalletGroupIssue{item.weeklyWalletAccountKey, "amount_precision_unverified"}, Usage: item.Usage})
			continue
		}
		item.Tail = usageDecimal(net.Sub(net, minor))
		for _, offset := range item.Offsets {
			debts[offset.Origin].Sub(debts[offset.Origin], weeklyWalletAmount(offset.Amount))
		}
		total.Set(sum)
		ready = append(ready, item)
	}
	plan.Contributions, plan.Amount = ready, usageDecimal(total)
	return issues
}

func readWeeklyIssuanceBook(ctx context.Context, tx pgx.Tx, member Participant) (weeklyIssuanceBook, error) {
	book, err := readLegacyWeeklyIssuanceBook(ctx, tx, member)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT w.id::text,w.snapshot,w.recorded_at,w.binding_id::text,
	 COALESCE(`+walletApplicationSnapshotSQL+` #>> '{details,native_adjustment,ledger_id}',''),
	 CASE WHEN w.application_id IS NULL THEN w.recorded_at ELSE
	  (SELECT x.recorded_at FROM wallet_application_results x WHERE x.application_id=w.application_id ORDER BY x.id DESC LIMIT 1) END,COALESCE(
	  CASE WHEN w.application_id IS NULL THEN COALESCE(w.snapshot->>'delta',w.snapshot->>'amount')='0' ELSE
	   (`+walletApplicationResolvedSQL+`) AND r.snapshot #> '{details,native_adjustment,weekly_issuance}'='true'
	   AND `+walletApplicationSnapshotSQL+` #>> '{details,native_adjustment,ledger_id}' ~ '^[1-9][0-9]*$'
	   AND r.snapshot #>> '{details,input,source_id}'=b.source_id
	   AND r.snapshot #>> '{details,upstream_user_id}'=b.upstream_user_id::text
	   AND r.snapshot #>> '{details,input,native_delta}'=COALESCE(w.snapshot->>'delta',w.snapshot->>'amount')
	  END,false), COALESCE(`+walletApplicationSnapshotSQL+`->>'dispatch_state'='not_dispatched',false)
	 FROM weekly_wallet_issuances w
	 JOIN participant_bindings b ON b.id=w.binding_id LEFT JOIN wallet_application_requests r ON r.id=w.application_id
	 WHERE b.source_id=$1 AND b.upstream_user_id=$2::text::bigint AND
	  (w.application_id IS NULL OR `+walletApplicationSnapshotSQL+`->>'state'='applied'
	   OR ((`+walletApplicationResolvedSQL+`) AND `+walletApplicationSnapshotSQL+`->>'dispatch_state'='not_dispatched'))
	 ORDER BY w.id`, member.Binding.SourceID, member.Binding.UpstreamUserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	repayments := make(map[string]*big.Rat)
	recoveries := make(map[string]*big.Rat)
	for rows.Next() {
		var id, bindingID, ledgerID string
		var plan weeklyIssuancePlan
		var proven, retry bool
		var recordedAt time.Time
		var confirmedAt *time.Time
		if err = rows.Scan(&id, &plan, &recordedAt, &bindingID, &ledgerID, &confirmedAt, &proven, &retry); err != nil {
			return nil, err
		}
		if proven && plan.Reclaim != nil {
			allocated := new(big.Rat)
			for _, recovery := range plan.Reclaim.Recoveries {
				amount := weeklyWalletAmount(recovery.Amount)
				if amount == nil || amount.Sign() <= 0 {
					continue
				}
				allocated.Add(allocated, amount)
			}
			if amount := weeklyWalletAmount(plan.Reclaim.Amount); amount != nil && amount.Cmp(allocated) == 0 {
				var originalLedger int64
				for _, recovery := range plan.Reclaim.Recoveries {
					amount := weeklyWalletAmount(recovery.Amount)
					if amount == nil || amount.Sign() <= 0 {
						continue
					}
					if recoveries[recovery.Origin] == nil {
						recoveries[recovery.Origin] = new(big.Rat)
					}
					recoveries[recovery.Origin].Add(recoveries[recovery.Origin], amount)
					if ledgerID == "" {
						for _, position := range book {
							if position.origin == recovery.Origin {
								originID, _ := strconv.ParseInt(position.ledgerID, 10, 64)
								if originID > 0 && (originalLedger == 0 || originID < originalLedger) {
									originalLedger = originID
								}
								break
							}
						}
					}
				}
				if ledgerID == "" && originalLedger != 0 {
					ledgerID = strconv.FormatInt(originalLedger, 10)
				}
			} else {
				for i := range book {
					// Older sweeps did not identify the recovered credit.
					if len(plan.Reclaim.Pools) == 0 || slices.Contains(plan.Reclaim.Pools, book[i].PoolID) {
						book[i].recoveryUnverified = true
					}
				}
				if allocated.Sign() == 0 {
					confirmedAt = nil
				}
			}
			for _, payment := range plan.Reclaim.Repayments {
				amount := weeklyWalletAmount(payment.Amount)
				if amount == nil || amount.Sign() <= 0 {
					continue
				}
				if repayments[payment.Origin] == nil {
					repayments[payment.Origin] = amount
				} else {
					repayments[payment.Origin].Add(repayments[payment.Origin], amount)
				}
			}
		}
		for i, item := range plan.Contributions {
			item.bindingID = bindingID
			if !proven {
				item.Amount, item.Debt, item.Offsets = "0", "0", nil
			}
			book = append(book, weeklyIssuancePosition{
				weeklyIssuanceContribution: item, origin: fmt.Sprintf("issuance:%s:%d", id, i), ambiguous: !proven, retry: retry,
				recordedAt: recordedAt, confirmedAt: confirmedAt, ledgerID: ledgerID,
			})
		}
	}
	for i := range book {
		book[i].repaid = repayments[book[i].origin]
		book[i].recovered = recoveries[book[i].origin]
	}
	return book, rows.Err()
}

func listWeeklyIssuances(ctx context.Context, tx pgx.Tx, pool string) ([]weeklyWalletEntry, error) {
	rows, err := tx.Query(ctx, `SELECT w.id::text,b.participant_id,p.name,w.recorded_at,w.snapshot,w.application_id::text,
	  COALESCE(`+walletApplicationSnapshotSQL+`->>'state','applied') FROM weekly_wallet_issuances w
	 JOIN participant_bindings b ON b.id=w.binding_id JOIN participants p ON p.id=b.participant_id
	 LEFT JOIN wallet_application_requests r ON r.id=w.application_id
	 WHERE EXISTS(SELECT 1 FROM weekly_wallet_issuance_phases k WHERE k.issuance_id=w.id AND k.pool_id=$1)
	    OR (w.snapshot #> '{reclaim,pools}') ? $1
	 ORDER BY w.id DESC LIMIT 100`, pool)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []weeklyWalletEntry{}
	for rows.Next() {
		var item weeklyWalletEntry
		if err = rows.Scan(&item.ID, &item.ParticipantID, &item.Name, &item.RecordedAt, &item.Issuance, &item.ApplicationID, &item.State); err != nil {
			return nil, err
		}
		item.RecordedAt = item.RecordedAt.UTC()
		summarizeWeeklyIssuance(&item)
		out = append(out, item)
	}
	return out, rows.Err()
}

func summarizeWeeklyIssuance(entry *weeklyWalletEntry) {
	if len(entry.Issuance.Contributions) == 0 {
		entry.Phase, entry.PeriodEnd = "reclaim", entry.RecordedAt
		return
	}
	entry.Phase = "advance"
	for _, item := range entry.Issuance.Contributions {
		entry.PeriodEnd = maxTime(entry.PeriodEnd, item.End.UTC())
		if item.Phase == "settlement" {
			entry.Phase = "settlement"
		}
	}
}

func saveWeeklyIssuance(ctx context.Context, tx pgx.Tx, member Participant, entry *weeklyWalletEntry) error {
	entry.issuanceRecord.weeklyIssuancePlan = entry.Issuance
	err := tx.QueryRow(ctx, `INSERT INTO weekly_wallet_issuances(binding_id,application_id,recorded_at,basis,snapshot)
	 VALUES($1,$2,$3,$4,$5) RETURNING id::text`, member.Binding.ID, entry.ApplicationID, entry.RecordedAt, entry.basis, entry.issuanceRecord).Scan(&entry.ID)
	if err != nil {
		return err
	}
	for _, item := range entry.Issuance.Contributions {
		if err := reserveWeeklyIssuancePhase(ctx, tx, member, entry.ID, item.weeklyWalletCycle, item.Phase); err != nil {
			return err
		}
	}
	if entry.Issuance.Reclaim != nil {
		seen := make(map[weeklyReclaimCycleKey]bool)
		for _, recovery := range entry.Issuance.Reclaim.Recoveries {
			cycle := recovery.Cycle
			key := reclaimCycleKey(cycle)
			if seen[key] {
				continue
			}
			seen[key] = true
			if err := reserveWeeklyIssuancePhase(ctx, tx, member, entry.ID, cycle, "reclaim"); err != nil {
				return err
			}
		}
	}
	return nil
}

func reserveWeeklyIssuancePhase(ctx context.Context, tx pgx.Tx, member Participant, issuanceID string, cycle weeklyWalletCycle, phase string) error {
	count, err := tx.Exec(ctx, `INSERT INTO weekly_wallet_issuance_phases(source_id,upstream_user_id,pool_id,account_id,period_end,phase,issuance_id)
		 VALUES($1,$2::text::bigint,$3,$4,$5,$6,$7)
		 ON CONFLICT(source_id,upstream_user_id,pool_id,account_id,period_end,phase) DO UPDATE SET issuance_id=EXCLUDED.issuance_id
	WHERE EXISTS(SELECT 1 FROM weekly_wallet_issuances w LEFT JOIN wallet_application_requests r ON r.id=w.application_id
	  WHERE w.id=weekly_wallet_issuance_phases.issuance_id AND (
	   (`+walletApplicationResolvedSQL+` AND `+walletApplicationSnapshotSQL+`->>'dispatch_state'='not_dispatched')
	   OR ($6='reclaim' AND w.snapshot #> '{reclaim,recoveries}' IS NOT NULL AND
	    (w.application_id IS NULL OR (`+walletApplicationResolvedSQL+` AND `+walletApplicationSnapshotSQL+`->>'state'='applied')))))`,
		member.Binding.SourceID, member.Binding.UpstreamUserID, cycle.PoolID, cycle.AccountID, cycle.phaseEnd(), phase, issuanceID)
	if err != nil {
		return err
	}
	if count.RowsAffected() != 1 {
		return errors.New("weekly wallet phase already reserved")
	}
	return nil
}
