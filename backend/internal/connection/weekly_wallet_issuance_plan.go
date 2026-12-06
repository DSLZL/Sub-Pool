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

func (s *Service) weeklyIssuanceCandidate(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, anchor string, manual *weeklyWalletManual) (weeklyWalletEntry, []weeklyIssuanceIssue, string, string, error) {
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
			return entry, nil, "", "", err
		}
	}
	book, err := readWeeklyIssuanceBook(ctx, tx, env.member)
	if err != nil {
		return entry, nil, "", "", err
	}
	var authority []weeklyIssuanceAuthority
	plan := &weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{}}
	var calibrationPools []weeklyCalibrationPool
	calibrate := true
	anchorFound := false
	for _, ref := range env.pools {
		p, err := s.readWeeklyWalletPool(ctx, tx, env.config, ref.ID)
		if err != nil {
			return entry, nil, "", "", err
		}
		if manual != nil && manual.preview && manual.previewPool == p.ID && p.Eligible {
			p.Control.CalibrateBalance = true
			p.Control.AccountID = strings.Join(p.AccountIDs, ",")
			p.Control.SourceID = env.member.Binding.SourceID
			p.Control.SourceContinuity = true
		}
		calibrate = calibrate && p.Control.CalibrateBalance && p.current(env.config)
		actor := identity
		if manual == nil {
			if !p.current(env.config) {
				continue
			}
			actor, err = s.auth.AuthorizeBackgroundAdmin(ctx, tx, p.Control.ActorID, p.Control.ActorRevision)
			if auth.BackgroundAuthorityLost(err) {
				calibrate = false
				continue
			}
			if err != nil {
				return entry, nil, "", "", err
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
				calibrate = false
				continue
			}
			if err != nil {
				return entry, nil, "", "", err
			}
		}
		units, total := share.units, share.total
		if p.ID == anchor {
			anchorFound, actorID = true, actor.ID
		}
		actorRevision := actor.Revision
		if manual == nil {
			actorRevision = p.Control.ActorRevision
		}
		calibrate = calibrate && total <= shareTotal
		if calibrate {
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
				return entry, nil, "", "", err
			}
			item, reason, err := weeklyIssuanceDue(ctx, tx, env, p, account, units, book, manual != nil, now)
			if err != nil {
				return entry, nil, "", "", err
			}
			if manual == nil && item != nil && item.Phase == "settlement" {
				usage, demand, err := readWeeklySettlementUsage(ctx, tx, env, item.weeklyWalletCycle, account, item.ContractID, now)
				if err != nil {
					return entry, nil, "", "", err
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
		return entry, issues, "", "", nil
	}
	if calibrate && len(calibrationPools) == len(env.pools) {
		cal, err := s.weeklyCalibrationScope(ctx, tx, env, calibrationPools, book, now)
		if err != nil {
			return entry, issues, "", "", err
		}
		if cal != nil && (manual != nil || len(cal.scope.Expired) != 0 || len(plan.Contributions) != 0) {
			entry.calibration = cal
			authority = append(authority, cal.authority...)
		}
	}
	issues = append(issues, book.apply(plan)...)
	if len(issues) > 500 {
		issues = issues[:500]
	}
	entry.State = "not_due"
	if len(plan.Contributions) == 0 && entry.calibration == nil {
		if len(issues) != 0 {
			entry.State = "waiting_estimate"
			for _, issue := range issues {
				switch issue.Reason {
				case "cycle_conflict":
					entry.State = "cycle_conflict"
				case "legacy_credit_unverified":
					if entry.State != "cycle_conflict" {
						entry.State = "legacy_credit_unverified"
					}
				case "amount_precision_unverified":
					if entry.State != "legacy_credit_unverified" && entry.State != "cycle_conflict" {
						entry.State = "amount_precision_unverified"
					}
				case "waiting_actual_cost":
					if entry.State == "waiting_estimate" {
						entry.State = "waiting_actual_cost"
					}
				case "usage_unavailable", "usage_conflict":
					if entry.State == "waiting_estimate" || entry.State == "waiting_actual_cost" {
						entry.State = "waiting_evidence"
					}
				}
			}
		}
		return entry, issues, "", "", nil
	}
	entry.State, entry.Issuance = "ready", plan
	summarizeWeeklyIssuance(&entry)
	entry.issuanceRecord = weeklyIssuanceRecord{Authority: authority, PolicyRevision: env.policy.Revision}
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
	if plan.Amount != "0" || entry.calibration != nil {
		id, reason, err := s.writeGrant(ctx, tx, env.config, writeWallet, false)
		if err != nil {
			return entry, issues, "", "", err
		}
		if reason != "" {
			return entry, issues, "", "", nil
		}
		grantID = id
	}
	entry.issuanceRecord.WalletGrant = grantID
	if manual == nil || !manual.preview {
		entry.basis, err = weeklyIssuanceBasis(env, anchor, entry.issuanceRecord, plan, manual != nil)
		if err != nil {
			return entry, issues, "", "", err
		}
	}
	return entry, issues, actorID, grantID, nil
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
		plan.OutstandingDebt, estimation.MoneyScale,
	}
	if record.Calibration != nil {
		terms = append(terms, record.Calibration)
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
		if !item.retry && item.Phase == "settlement" && !item.End.After(cycle.Start.Add(nativeResetDrift)) && (lastFormal == nil || item.End.After(lastFormal.End)) {
			lastFormal = item
		}
	}
	advanced := false
	for _, item := range book {
		if item.retry || item.weeklyWalletAccountKey != key || !item.phaseEnd().Equal(cycle.phaseEnd()) {
			continue
		}
		if item.Phase == "settlement" {
			return nil, "", nil
		}
		if advanced || item.ambiguous || item.recoveryUnverified || item.recovered != nil && item.recovered.Sign() > 0 {
			return nil, "legacy_credit_unverified", nil
		}
		advanced = true
	}
	out := &weeklyIssuanceContribution{
		weeklyWalletCycle: cycle, Name: account.Name, ContractID: pool.ContractID, Share: sharePercent(units),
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
			if gross := weeklyWalletAmount(lastFormal.Gross); gross != nil && gross.Sign() > 0 {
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
