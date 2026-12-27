package connection

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/estimation"
)

type weeklyIssuanceSelection struct {
	entry   weeklyWalletEntry
	issues  []weeklyIssuanceIssue
	actorID string
	grantID string
}

var weeklyIssuanceIssuePriority = map[string]int{
	"cycle_conflict":              5,
	"legacy_credit_unverified":    4,
	"amount_precision_unverified": 3,
	"usage_unavailable":           2,
	"usage_conflict":              2,
	"waiting_actual_cost":         1,
}

func weeklyIssuanceWaitingState(issues []weeklyIssuanceIssue) string {
	state, highest := "waiting_estimate", 0
	for _, issue := range issues {
		if rank := weeklyIssuanceIssuePriority[issue.Reason]; rank > highest {
			state, highest = issue.Reason, rank
		}
	}
	if state == "usage_unavailable" || state == "usage_conflict" {
		return "waiting_evidence"
	}
	return state
}

func (s *Service) weeklyIssuanceCandidate(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, anchor string, manual *weeklyWalletManual) (weeklyIssuanceSelection, error) {
	now := s.monitoringNow().Truncate(time.Microsecond)
	if env.estimates == nil {
		env.estimates = make(map[string]*weeklyWalletEstimate)
	}
	entry := weeklyWalletEntry{ParticipantID: env.member.ID, Name: env.member.Name, RecordedAt: now, State: "unavailable"}
	var issues []weeklyIssuanceIssue
	var actorID string
	var identity auth.Identity
	if manual != nil && !manual.preview {
		var err error
		identity, err = s.auth.AuthorizeAdminSession(ctx, tx, manual.token)
		if err != nil {
			return weeklyIssuanceSelection{entry: entry}, err
		}
	}
	book, err := readWeeklyIssuanceBook(ctx, tx, env.member)
	if err != nil {
		return weeklyIssuanceSelection{entry: entry}, err
	}
	var authority []weeklyIssuanceAuthority
	var forced *manualWork
	if manual != nil && manual.forced != nil {
		forced = manual.forced
		if err := forced.start(identity, env, book); err != nil {
			return weeklyIssuanceSelection{}, err
		}
		if env.settlementCutoffs == nil {
			env.settlementCutoffs = make(map[weeklyWalletAccountKey]time.Time)
		}
	}
	plan := &weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{}}
	var calibrationPools []weeklyCalibrationPool
	anchorFound := false
	for _, ref := range env.pools {
		p, err := s.readWeeklyWalletPool(ctx, tx, env.config, ref.ID)
		if err != nil {
			return weeklyIssuanceSelection{entry: entry}, err
		}
		if manual != nil && manual.preview && manual.previewPool == p.ID && p.Eligible {
			p.Control.CalibrateBalance = true
			p.Control.AccountID = strings.Join(p.AccountIDs, ",")
			p.Control.SourceID = env.member.Binding.SourceID
			p.Control.SourceContinuity = true
		}
		actor := identity
		if manual == nil {
			if !p.current(env.config) {
				continue
			}
			actor, err = s.auth.AuthorizeBackgroundAdmin(ctx, tx, p.Control.ActorID, p.Control.ActorRevision)
			if auth.BackgroundAuthorityLost(err) {
				continue
			}
			if err != nil {
				return weeklyIssuanceSelection{entry: entry}, err
			}
		}
		var share weeklyWalletShare
		var found bool
		if manual != nil {
			share, found = manual.previewShares[weeklyWalletShareKey{p.ContractID, env.member.ID, env.member.Binding.ID}]
		}
		if !found {
			err = tx.QueryRow(ctx, `SELECT share_units,
			 (SELECT sum(share_units) FROM pool_contract_participants WHERE contract_id=$1)
			 FROM pool_contract_participants WHERE contract_id=$1 AND participant_id=$2 AND binding_id=$3`,
				p.ContractID, env.member.ID, env.member.Binding.ID).Scan(&share.units, &share.total)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return weeklyIssuanceSelection{entry: entry}, err
			}
		}
		units, total := share.units, share.total
		if manual == nil && anchor == "" {
			anchor = p.ID
		}
		if p.ID == anchor {
			anchorFound, actorID = true, actor.ID
		}
		actorRevision := actor.Revision
		if manual == nil {
			actorRevision = p.Control.ActorRevision
		}
		calibrate := p.Control.CalibrateBalance && p.current(env.config) && total <= shareTotal
		if manual != nil && manual.selected != nil {
			p.AccountIDs = slices.DeleteFunc(p.AccountIDs, func(id string) bool {
				return !manual.selected[weeklyWalletAccountKey{p.ID, id}]
			})
			if len(p.AccountIDs) == 0 {
				continue
			}
		}
		if calibrate && (forced == nil || forced.row.Mode == "fixed") {
			calibrationPools = append(calibrationPools, weeklyCalibrationPool{p, units, actor.ID, actorRevision})
		}
		for _, id := range p.AccountIDs {
			key := weeklyWalletAccountKey{p.ID, id}
			if len(plan.Contributions) >= 500 {
				break
			}
			if total > shareTotal {
				issues = append(issues, weeklyIssuanceIssue{weeklyWalletGroupIssue: weeklyWalletGroupIssue{key, "contract_changed"}})
				continue
			}
			if !slices.Contains(p.ReadyAccounts, id) {
				issues = append(issues, weeklyIssuanceIssue{weeklyWalletGroupIssue: weeklyWalletGroupIssue{key, "account_unavailable"}})
				continue
			}
			account, err := readManaged(ctx, tx, id, env.config, false)
			if err != nil {
				return weeklyIssuanceSelection{entry: entry}, err
			}
			var item *weeklyIssuanceContribution
			var reason string
			if forced != nil {
				item, err = forced.contribution(ctx, tx, env, p, ref.Name, account, units, book, now)
			} else {
				item, reason, err = weeklyIssuanceDue(ctx, tx, env, p, account, units, book, manual != nil, now)
			}
			if err != nil {
				return weeklyIssuanceSelection{entry: entry}, err
			}
			if item != nil && item.Phase != "" && !item.extra() {
				pending, demand, err := readWeeklyAdvanceDebt(ctx, tx, env, *item, account, book)
				if err != nil {
					return weeklyIssuanceSelection{entry: entry}, err
				}
				if demand != nil {
					entry.settlementDemands = append(entry.settlementDemands, *demand)
				}
				if pending != "" {
					issues = append(issues, weeklyIssuanceIssue{weeklyWalletGroupIssue: weeklyWalletGroupIssue{key, pending}})
					continue
				}
			}
			if item != nil && item.Phase == "settlement" && forced == nil {
				usage, demand, err := readWeeklySettlementUsage(ctx, tx, env, item.weeklyWalletCycle, account, item.ContractID, now)
				if err != nil {
					return weeklyIssuanceSelection{entry: entry}, err
				}
				if demand != nil {
					entry.settlementDemands = append(entry.settlementDemands, *demand)
				}
				if usage == nil {
					issues = append(issues, weeklyIssuanceIssue{weeklyWalletGroupIssue: weeklyWalletGroupIssue{key, "usage_unavailable"}, Usage: item.Usage})
					continue
				}
				item.settlementUsage = usage
			}
			if reason != "" {
				issue := weeklyIssuanceIssue{weeklyWalletGroupIssue: weeklyWalletGroupIssue{key, reason}}
				if item != nil {
					issue.Usage = item.Usage
					issue.CycleConflict = item.conflict
				}
				issues = append(issues, issue)
			}
			if item != nil && item.Phase != "" {
				plan.Contributions = append(plan.Contributions, *item)
				authority = append(authority, weeklyIssuanceAuthority{
					PoolID: p.ID, PoolRevision: p.Revision, ContractID: p.ContractID, ControlRevision: p.Control.Revision,
					AccountID: id, AccountRevision: account.Revision, ActorID: actor.ID, ActorRevision: actorRevision,
				})
			}
		}
	}
	if !anchorFound {
		return weeklyIssuanceSelection{entry: entry, issues: issues}, nil
	}
	if len(calibrationPools) != 0 {
		cal, err := s.weeklyCalibrationScope(ctx, tx, env, calibrationPools, book, now)
		if err != nil {
			return weeklyIssuanceSelection{entry: entry, issues: issues}, err
		}
		if cal != nil && (manual != nil || len(cal.scope.Expired) != 0 || len(plan.Contributions) != 0) {
			entry.calibration = cal
			authority = append(authority, cal.authority...)
		}
	}
	// Keep all wallet credits in the protection proof, but only offset selected debts.
	if manual != nil && manual.selected != nil {
		book = slices.DeleteFunc(slices.Clone(book), func(item weeklyIssuancePosition) bool {
			return !manual.selected[item.weeklyWalletAccountKey] || item.bindingID != env.member.Binding.ID
		})
	}
	for _, pos := range book {
		if pos.advanceDebt != nil {
			plan.newDebts = append(plan.newDebts, *pos.advanceDebt)
		}
	}
	book, err = rollingBook(ctx, tx, env, book, plan, now)
	if err != nil {
		return weeklyIssuanceSelection{entry: entry}, err
	}
	issues = append(issues, book.apply(plan)...)
	if manual != nil && manual.selected != nil && len(plan.Contributions) != len(manual.selected) {
		return weeklyIssuanceSelection{entry: entry, issues: issues}, weeklyIssuanceBlock("BASIS_CHANGED")
	}
	if cal := entry.calibration; cal != nil {
		cal.surpluses = make(map[string]weeklyAdvanceSurplus)
		for _, item := range plan.Contributions {
			if item.AdvanceSurplus == "" || !slices.Contains(cal.pools, item.PoolID) {
				continue
			}
			left := weeklyWalletAmount(item.AdvanceSurplus)
			for _, credit := range slices.Backward(book.advances(item)) {
				take := minWeeklyAmount(weeklyWalletAmount(credit.Amount), left)
				if take.Sign() > 0 {
					cal.surpluses[credit.origin] = weeklyAdvanceSurplus{amount: usageDecimal(take), cutoff: item.settlementUsage.Cutoff}
					left.Sub(left, take)
				}
			}
		}
	}
	if len(issues) > 500 {
		issues = issues[:500]
	}
	entry.State = "not_due"
	if len(plan.Contributions) == 0 && entry.calibration == nil {
		if len(issues) != 0 {
			entry.State = weeklyIssuanceWaitingState(issues)
		}
		return weeklyIssuanceSelection{entry: entry, issues: issues}, nil
	}
	entry.State, entry.Issuance = "ready", plan
	summarizeWeeklyIssuance(&entry)
	entry.issuanceRecord = weeklyIssuanceRecord{Authority: authority, PolicyRevision: env.policy.Revision, SettlementVersion: weeklySettlementVersion}
	for _, item := range plan.Contributions {
		if item.settlementUsage != nil {
			entry.issuanceRecord.SettlementUsage = append(entry.issuanceRecord.SettlementUsage, *item.settlementUsage)
		}
	}
	if entry.calibration != nil {
		entry.issuanceRecord.Calibration = &entry.calibration.scope
		if len(plan.Contributions) == 0 {
			entry.State = "reclaim_ready"
		}
	}
	var grantID string
	if forced != nil {
		proof := forced.proof
		entry.issuanceRecord.Manual = &proof
		if forced.row.Mode != "fixed" {
			entry.issuanceRecord.SettlementUsage = proof.Usage
		}
	}
	if forced != nil || plan.Amount != "0" || entry.calibration != nil {
		id, reason, err := s.writeGrant(ctx, tx, env.config, writeWallet, false)
		if err != nil {
			return weeklyIssuanceSelection{entry: entry, issues: issues}, err
		}
		if reason != "" {
			return weeklyIssuanceSelection{entry: entry, issues: issues}, nil
		}
		grantID = id
	}
	entry.issuanceRecord.WalletGrant = grantID
	if manual == nil || !manual.preview {
		entry.basis, err = weeklyIssuanceBasis(env, anchor, entry.issuanceRecord, plan, manual != nil)
		if err != nil {
			return weeklyIssuanceSelection{entry: entry, issues: issues}, err
		}
	}
	return weeklyIssuanceSelection{entry: entry, issues: issues, actorID: actorID, grantID: grantID}, nil
}

func weeklyIssuanceBasis(env weeklyWalletGroupEnvironment, anchor string, record weeklyIssuanceRecord, plan *weeklyIssuancePlan, manual bool) (string, error) {
	contributions := plan.Contributions
	if manual {
		// The receipt records the current qualifying estimate for the confirmed terms.
		contributions = slices.Clone(contributions)
		for i := range contributions {
			contributions[i].EstimateID = nil
			contributions[i].Usage = nil
		}
	}
	terms := []any{
		env.member.ID, env.member.Revision, env.member.Binding.ID, env.member.Binding.UpstreamUserID,
		env.config.SourceID, env.config.Revision, env.policy.Revision, anchor, record.Authority, record.WalletGrant, contributions,
		plan.OutstandingDebt, estimation.MoneyScale, record.SettlementVersion,
	}
	if record.Calibration != nil {
		terms = append(terms, record.Calibration)
	}
	if record.Manual != nil {
		terms = append(terms, record.Manual)
	}
	if len(record.SettlementUsage) != 0 {
		terms = append(terms, record.SettlementUsage)
	}
	basis, err := json.Marshal(terms)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(basis)), nil
}

func weeklyIssuanceDue(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, pool weeklyWalletPool, account storedAccount, units int64,
	book weeklyIssuanceBook, manual bool, now time.Time) (*weeklyIssuanceContribution, string, error) {
	evidence, err := env.weeklyEstimate(ctx, tx, account, now)
	if err != nil {
		return nil, "", err
	}
	view, plan := evidence.view, evidence.plan
	if !view.activeCycle(now) {
		return nil, "waiting_estimate", nil
	}
	key := weeklyWalletAccountKey{pool.ID, account.ID}
	cycle, conflict, err := resolveWeeklyWalletCycle(ctx, tx, env, account, pool, view, book)
	if err != nil {
		return nil, "", err
	}
	if conflict != nil {
		return &weeklyIssuanceContribution{conflict: conflict}, "cycle_conflict", nil
	}
	if now.Before(cycle.Start) || !now.Before(cycle.End) {
		return nil, "waiting_estimate", nil
	}
	var lastFormal *weeklyIssuancePosition
	for i := range book {
		item := &book[i]
		if item.weeklyWalletAccountKey != key {
			continue
		}
		if !item.retry && item.Phase == "settlement" && item.phaseEnd().Equal(cycle.phaseEnd()) {
			return nil, "", nil
		}
		if !item.retry && item.Phase == "settlement" && !item.End.After(cycle.Start.Add(nativeResetDrift)) && (lastFormal == nil || item.End.After(lastFormal.End)) {
			lastFormal = item
		}
	}
	advanced := false
	for _, item := range book {
		if item.retry || item.extra() || item.weeklyWalletAccountKey != key || !item.phaseEnd().Equal(cycle.phaseEnd()) {
			continue
		}
		if advanced && item.ManualMode != "advance" || item.ambiguous || item.recoveryUnverified || item.recovered != nil && item.recovered.Sign() > 0 {
			return nil, "legacy_credit_unverified", nil
		}
		advanced = true
	}
	out := &weeklyIssuanceContribution{
		weeklyWalletCycle: cycle, Name: account.Name, ContractID: pool.ContractID, Share: sharePercent(units),
		bindingID: env.member.Binding.ID,
	}
	var capacity *big.Rat
	if manual || pool.Control.AutoAllocate {
		latest, err := evidence.walletResult(ctx, tx, account, env.config)
		if err != nil {
			return nil, "", err
		}
		if latest != nil {
			capacity, _ = latest.Work.WalletCapacity.Rational()
			out.Phase, out.EstimateID = "settlement", &latest.Result.ID
			out.Usage = weeklyIssuanceSampleUsage(latest)
		}
	}
	if capacity != nil {
		out.Gross = usageDecimal(capacity.Mul(capacity, big.NewRat(units, shareTotal)))
		return out, "", nil
	}
	if !manual && view.State != "source_stale" && pool.Control.Enabled && !advanced {
		if lastFormal != nil {
			if gross := book.formalGross(lastFormal); gross != nil && gross.Sign() > 0 {
				out.Phase, out.Gross = "advance", usageDecimal(gross.Quo(gross, big.NewRat(2, 1)))
				return out, "", nil
			}
		}
		if configured := pool.Control.FirstWeekCapacity[account.ID]; configured != "" {
			eligible, err := weeklyIssuanceFirstCycle(ctx, tx, account, cycle)
			if err != nil {
				return nil, "", err
			}
			if eligible {
				if n := weeklyWalletAmount(configured); n != nil && n.Sign() > 0 {
					out.Phase = "advance"
					out.Gross = usageDecimal(n.Mul(n, big.NewRat(units, 2*shareTotal)))
					return out, "", nil
				}
			}
		}
	}
	if manual || pool.Control.AutoAllocate {
		if len(plan.Points) != 0 {
			reference, err := readNativeWeeklyResult(ctx, tx, account, env.config, plan, true, false)
			if err != nil {
				return nil, "", err
			}
			if reference != nil {
				out.Usage = weeklyIssuanceSampleUsage(reference)
				return out, "waiting_actual_cost", nil
			}
		}
		return nil, "waiting_estimate", nil
	}
	return nil, "", nil
}

func weeklyIssuanceSampleUsage(job *nativeWeeklyJob) *weeklyIssuanceUsage {
	usage := weeklyIssuanceUsage{Observed: job.Result.Observation.At.UTC()}
	diagnosed := 0
	for _, costs := range [][]nativeWeeklyCost{job.Work.Costs, job.Work.Tail} {
		for _, cost := range costs {
			usage.Rows += cost.Records
			usage.Unattributed += cost.UnattributedRows
			usage.CostIssues += cost.CostIssueRows
			diagnosed += cost.DiagnosedRows
		}
	}
	if usage.Rows == 0 || usage.Rows != diagnosed {
		return nil
	}
	return &usage
}

func weeklyIssuanceFirstCycle(ctx context.Context, tx pgx.Tx, account storedAccount, cycle weeklyWalletCycle) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(
	 SELECT 1 FROM pools p JOIN pool_contracts c ON c.pool_id=p.id AND c.revision=1
	 JOIN pool_contract_accounts a ON a.contract_id=c.id
	 WHERE p.id=$1 AND p.created_at >= $2 AND p.created_at < $3
	  AND a.account_id=$4 AND a.source_id=$5 AND a.resource_fingerprint=$6)`,
		cycle.PoolID, cycle.Start, cycle.End, account.ID, account.SourceID, account.fingerprint).Scan(&ok)
	return ok, err
}
