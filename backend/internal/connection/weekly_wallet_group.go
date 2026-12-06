package connection

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/allocation"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/estimation"
)

type weeklyWalletGroupIssue struct {
	weeklyWalletAccountKey
	Reason string `json:"reason"`
}

type weeklyWalletGroupEnvironment struct {
	config    storedConfig
	member    Participant
	policy    MonitoringConfig
	pools     []weeklyWalletRef
	estimates map[string]*weeklyWalletEstimate

	settlementCutoffs map[weeklyWalletAccountKey]time.Time
}

func weeklyWalletGroupRequired(ctx context.Context, tx pgx.Tx, participant string) (bool, error) {
	var grouped bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM weekly_wallet_groups WHERE participant_id=$1) OR (
	 SELECT count(*)>1 FROM pool_contract_participants m JOIN pool_contracts pc ON pc.id=m.contract_id AND pc.enabled
	 JOIN pools p ON p.id=pc.pool_id AND p.revision=pc.revision AND p.enabled
	 LEFT JOIN pool_contract_accounts ca ON ca.contract_id=pc.id WHERE m.participant_id=$1)`, participant).Scan(&grouped)
	return grouped, err
}

func (s *Service) weeklyWalletGroupEnvironment(ctx context.Context, tx pgx.Tx, participant string, manual *weeklyWalletManual) (weeklyWalletGroupEnvironment, bool, error) {
	var env weeklyWalletGroupEnvironment
	var err error
	if manual != nil {
		if _, err = s.auth.AuthorizeAdminSession(ctx, tx, manual.token); err != nil {
			return env, false, err
		}
	}
	env.policy, err = readMonitoringConfig(ctx, tx, false)
	if err != nil || !env.policy.Enabled {
		return env, false, err
	}
	env.config, err = s.config(ctx, tx, false)
	if err != nil || env.config.SourceID == nil || !env.config.CredentialSet || env.config.reverificationRequired {
		return env, false, err
	}
	env.member, err = readParticipant(ctx, tx, participant, env.config, false, true)
	if errors.Is(err, auth.ErrNotFound) {
		return env, false, nil
	}
	if err != nil || !env.member.Enabled || !env.member.SourceCurrent || env.member.Binding.EndedAt != nil {
		return env, false, err
	}
	rows, err := tx.Query(ctx, `SELECT p.id,p.name FROM pools p
	 JOIN pool_contracts pc ON pc.pool_id=p.id AND pc.revision=p.revision AND pc.enabled
	 JOIN pool_contract_participants m ON m.contract_id=pc.id
	 WHERE p.enabled AND m.participant_id=$1 AND m.binding_id=$2 ORDER BY p.id`, participant, env.member.Binding.ID)
	if err != nil {
		return env, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var ref weeklyWalletRef
		if err = rows.Scan(&ref.ID, &ref.Name); err != nil {
			return env, false, err
		}
		env.pools = append(env.pools, ref)
	}
	return env, len(env.pools) != 0, rows.Err()
}

type weeklyWalletGroupOrigin struct {
	plan   weeklyWalletGroupPlan
	legacy bool
}

func readWeeklyWalletGroupOrigin(ctx context.Context, tx pgx.Tx, member Participant) (weeklyWalletGroupOrigin, error) {
	var prior weeklyWalletGroupOrigin
	err := tx.QueryRow(ctx, `SELECT g.snapshot FROM weekly_wallet_groups g
	 LEFT JOIN wallet_application_requests r ON r.id=g.application_id
	 WHERE g.binding_id=$1 AND g.participant_id=$2 AND
	  (g.application_id IS NULL OR `+walletApplicationSnapshotSQL+`->>'state'='applied')
	 ORDER BY g.id DESC LIMIT 1`, member.Binding.ID, member.ID).Scan(&prior.plan)
	if !errors.Is(err, pgx.ErrNoRows) {
		return prior, err
	}
	prior.plan.Target, prior.plan.Cutoff = "0", member.Binding.StartedAt
	var oldPool, oldAccount, phase string
	var end time.Time
	var old weeklyWalletPlan
	err = tx.QueryRow(ctx, `SELECT w.pool_id,w.account_id,w.phase,w.period_end,w.recorded_at,w.snapshot
	 FROM weekly_wallet_allocations w LEFT JOIN wallet_application_requests r ON r.id=w.application_id
	 WHERE w.binding_id=$1 AND w.participant_id=$2 AND
	  (w.application_id IS NULL OR `+walletApplicationSnapshotSQL+`->>'state'='applied')
	 ORDER BY w.id DESC LIMIT 1`, member.Binding.ID, member.ID).Scan(
		&oldPool, &oldAccount, &phase, &end, &prior.plan.Cutoff, &old)
	if errors.Is(err, pgx.ErrNoRows) {
		return prior, nil
	}
	if err != nil {
		return prior, err
	}
	cycle := weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{oldPool, oldAccount}, Start: end.Add(-nativeWeek).UTC(), End: end.UTC()}
	contribution := weeklyWalletContribution{
		weeklyWalletCycle: cycle, ContractID: old.ContractID, Phase: phase,
		EstimateID: old.EstimateID, SharePercent: old.SharePercent, Gross: old.Gross,
		Spent: old.Spent, OpeningDebt: old.OpeningDebt, Covered: "0", UsedToCover: "0",
		Debt: old.Debt, Remaining: old.Target, LastFormalGross: "0",
	}
	final, err := previousWeeklyWallet(ctx, tx, weeklyWalletPool{ID: oldPool, AccountID: oldAccount}, member, true)
	if final != nil {
		contribution.LastFormalGross = final.Plan.Gross
	}
	prior.legacy, prior.plan.Target = true, old.Target
	prior.plan.Contributions = []weeklyWalletContribution{contribution}
	return prior, err
}

func weeklyWalletUsageCycle(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, p weeklyWalletPool, a storedAccount,
	old *weeklyWalletContribution, now, cutoff time.Time) (weeklyWalletCycle, bool, error) {
	cycle := weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{p.ID, a.ID}}
	view, plan, err := readNativeWeeklyPlan(ctx, tx, a, env.config, env.policy, now)
	if err != nil || !view.activeCycle(now) {
		return cycle, false, err
	}
	cycle.Start, cycle.End = view.Period.StartAt.UTC().Truncate(time.Microsecond), view.Period.EndAt.UTC().Truncate(time.Microsecond)
	phase := "unfunded"
	if old != nil {
		drift := cycle.End.Sub(old.End)
		if drift >= -nativeResetDrift && drift <= nativeResetDrift && view.Observation.At.Before(old.End) {
			cycle, phase = old.weeklyWalletCycle, old.Phase
		} else {
			if drift <= nativeResetDrift || view.Observation.At.Before(old.End) || cycle.Start.Before(old.End.Add(-nativeResetDrift)) {
				return cycle, false, nil
			}
			cycle.Start = maxTime(cycle.Start, old.End)
		}
	}
	if cutoff.Before(cycle.Start) || !now.Before(cycle.End) {
		return cycle, false, nil
	}
	if phase == "settlement" {
		return cycle, true, nil
	}
	shares, unassigned, err := readWeeklyWalletShares(ctx, tx, p.ContractID)
	if err != nil {
		return cycle, false, err
	}
	if _, found := shares[env.member.ID]; !found || unassigned < 0 {
		return cycle, false, nil
	}
	if len(plan.Points) != 0 {
		latest, err := readNativeWeeklyResult(ctx, tx, a, env.config, plan, false, true)
		if err != nil {
			return cycle, false, err
		}
		if latest != nil {
			capacity, _ := latest.Work.WalletCapacity.Rational()
			current := make(map[string]string, len(shares))
			for id, weight := range shares {
				current[id] = usageDecimal(big.NewRat(weight, shareTotal))
			}
			evaluated := allocation.Evaluate(allocation.Input{
				Remaining: estimation.Exact(capacity), Current: current,
				Complete: true, CostBasis: "wallet_deducted_usd",
			})
			return cycle, evaluated.State == "scenario", nil
		}
	}
	return cycle, view.State != "source_stale" && phase != "unfunded", nil
}

func readWeeklyWalletShares(ctx context.Context, tx pgx.Tx, contract string) (map[string]int64, int64, error) {
	rows, err := tx.Query(ctx, `SELECT participant_id,share_units FROM pool_contract_participants WHERE contract_id=$1`, contract)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	shares := make(map[string]int64)
	unassigned := int64(shareTotal)
	for rows.Next() {
		var id string
		var units int64
		if err = rows.Scan(&id, &units); err != nil {
			return nil, 0, err
		}
		shares[id] = units
		unassigned -= units
	}
	return shares, unassigned, rows.Err()
}

func (s *Service) discoverWeeklyWalletUsage(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, anchor string, cutoff time.Time) ([]weeklyWalletUsageRequest, error) {
	now := s.monitoringNow()
	if cutoff.After(now) || now.Sub(cutoff) > time.Duration(env.policy.StaleAfterSeconds)*time.Second {
		return nil, nil
	}
	prior, err := readWeeklyWalletGroupOrigin(ctx, tx, env.member)
	if err != nil || prior.plan.Cutoff.After(cutoff) {
		return nil, err
	}
	c := env.config
	if _, _, err := s.decrypt(c); err != nil {
		return nil, err
	}

	old := make(map[weeklyWalletAccountKey]*weeklyWalletContribution)
	for i := range prior.plan.Contributions {
		item := &prior.plan.Contributions[i]
		old[item.weeklyWalletAccountKey] = item
	}
	var requests []weeklyWalletUsageRequest
	addRequest := func(key weeklyWalletAccountKey, account storedAccount, start, end time.Time) {
		readFrom := maxTime(prior.plan.Cutoff, start)
		if prior.legacy {
			readFrom = start
		}
		requests = append(requests, weeklyWalletUsageRequest{
			Key: weeklyWalletUsageKey{key, usageDayRange{readFrom.UTC(), end.UTC()}}, Account: account,
		})
	}

	var current []weeklyWalletCycle
	for _, ref := range env.pools {
		p, err := s.readWeeklyWalletPool(ctx, tx, c, ref.ID)
		if err != nil {
			return requests, err
		}
		var memberCurrent bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pool_contract_participants
		 WHERE contract_id=$1 AND participant_id=$2 AND binding_id=$3)`, p.ContractID, env.member.ID, env.member.Binding.ID).Scan(&memberCurrent)
		if err != nil {
			return requests, err
		}
		if p.ID == anchor && p.current(c) {
			_, err := s.auth.AuthorizeBackgroundAdmin(ctx, tx, p.Control.ActorID, p.Control.ActorRevision)
			if err != nil && !auth.BackgroundAuthorityLost(err) {
				return requests, err
			}
		}
		for _, id := range p.AccountIDs {
			if !memberCurrent || !slices.Contains(p.ReadyAccounts, id) {
				continue
			}
			account, err := readManaged(ctx, tx, id, c, false)
			if err != nil {
				return requests, err
			}
			key := weeklyWalletAccountKey{p.ID, id}
			previous := old[key]
			delete(old, key)
			next, available, err := weeklyWalletUsageCycle(ctx, tx, env, p, account, previous, now, cutoff)
			if err != nil {
				return requests, err
			}
			if !available {
				continue
			}
			current = append(current, next)
			start := next.Start
			if previous != nil {
				start = previous.Start
			}
			addRequest(key, account, maxTime(start, env.member.Binding.StartedAt), cutoff)
		}
	}
	for i := range prior.plan.Contributions {
		previous := &prior.plan.Contributions[i]
		key := previous.weeklyWalletAccountKey
		if old[key] == nil {
			continue
		}
		var verified bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pool_contract_accounts ca JOIN managed_accounts a ON a.id=ca.account_id
		 WHERE ca.contract_id=$1 AND ca.account_id=$2 AND a.source_id=$3 AND ca.source_id=a.source_id
		  AND a.resource_fingerprint=ca.resource_fingerprint AND a.identity_state='verified')`, previous.ContractID, key.AccountID, c.SourceID).Scan(&verified)
		if err != nil {
			return requests, err
		}
		if !verified || slices.ContainsFunc(current, func(next weeklyWalletCycle) bool {
			return next.AccountID == key.AccountID && next.Start.Before(previous.End)
		}) {
			continue
		}
		account, err := readManaged(ctx, tx, key.AccountID, c, false)
		if err != nil {
			return requests, err
		}
		end := cutoff
		if previous.End.After(cutoff) {
			current = append(current, previous.weeklyWalletCycle)
		} else {
			end = previous.End
		}
		addRequest(key, account, maxTime(previous.Start, env.member.Binding.StartedAt), end)
	}
	return requests, nil
}
