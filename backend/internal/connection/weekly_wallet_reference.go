package connection

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"sub-pool/backend/internal/estimation"
)

const weeklyWalletReferenceLimit = 500

type weeklyWalletEstimate struct {
	view         *NativeWeeklyCurrent
	plan         nativeWeeklyPlan
	wallet       *nativeWeeklyJob
	walletLoaded bool
}

func (env weeklyWalletGroupEnvironment) weeklyEstimate(ctx context.Context, tx pgx.Tx, account storedAccount, now time.Time) (*weeklyWalletEstimate, error) {
	if saved := env.estimates[account.ID]; saved != nil {
		return saved, nil
	}
	view, plan, err := readNativeWeeklyPlan(ctx, tx, account, env.config, env.policy, now)
	if err != nil {
		return nil, err
	}
	out := &weeklyWalletEstimate{view: view, plan: plan}
	if env.estimates != nil {
		env.estimates[account.ID] = out
	}
	return out, nil
}

func (e *weeklyWalletEstimate) walletResult(ctx context.Context, tx pgx.Tx, account storedAccount, c storedConfig) (*nativeWeeklyJob, error) {
	if e.walletLoaded {
		return e.wallet, nil
	}
	result, err := readNativeWeeklyResult(ctx, tx, account, c, e.plan, false, true)
	if err == nil {
		e.wallet, e.walletLoaded = result, true
	}
	return result, err
}

type weeklyWalletReference struct {
	Amount    *string                        `json:"amount"`
	Accounts  []weeklyWalletReferenceAccount `json:"accounts"`
	Truncated bool                           `json:"truncated,omitempty"`
}

type weeklyWalletReferenceAccount struct {
	weeklyWalletAccountKey
	Name         string     `json:"name"`
	SharePercent *string    `json:"share_percent"`
	Amount       *string    `json:"amount"`
	BasisAt      *time.Time `json:"basis_at"`
	UsedPercent  *string    `json:"used_percent"`
	Samples      int        `json:"samples"`
	Reason       string     `json:"reason"`
}

func (s *Service) readWeeklyWalletReference(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment) (*weeklyWalletReference, error) {
	out := &weeklyWalletReference{}
	now := s.monitoringNow()
	c, member := env.config, env.member
	total, complete := new(big.Rat), true
	seen := make(map[string]bool)
	for _, pool := range env.pools {
		p, err := s.readWeeklyWalletPool(ctx, tx, c, pool.ID)
		if err != nil {
			return nil, err
		}
		var units int64
		err = tx.QueryRow(ctx, `SELECT share_units FROM pool_contract_participants
		 WHERE contract_id=$1 AND participant_id=$2 AND binding_id=$3`, p.ContractID, member.ID, member.Binding.ID).Scan(&units)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		memberCurrent := err == nil && units >= 0 && units <= shareTotal
		if len(p.AccountIDs) == 0 {
			complete = false
		}
		for _, id := range p.AccountIDs {
			if len(out.Accounts) == weeklyWalletReferenceLimit {
				out.Truncated = true
				return out, nil
			}
			row := weeklyWalletReferenceAccount{
				weeklyWalletAccountKey: weeklyWalletAccountKey{PoolID: p.ID, AccountID: id},
				Name:                   id, Reason: "account_unavailable",
			}
			duplicate := seen[id]
			seen[id] = true
			var capacity *big.Rat
			if !memberCurrent || duplicate {
				row.Reason = "condition_changed"
			} else if slices.Contains(p.ReadyAccounts, id) {
				account, err := readManaged(ctx, tx, id, c, false)
				if err != nil {
					return nil, err
				}
				percent := sharePercent(units)
				row.SharePercent = &percent
				evidence, err := env.weeklyEstimate(ctx, tx, account, now)
				if err != nil {
					return nil, err
				}
				capacity, err = readWeeklyWalletReferenceAccount(ctx, tx, c, account, evidence, &row)
				if err != nil {
					return nil, err
				}
			}
			if capacity == nil {
				complete = false
			} else {
				share := capacity.Mul(capacity, big.NewRat(units, shareTotal))
				total.Add(total, share)
				amount := usageDecimal(estimation.RoundMoney(share))
				row.Amount = &amount
			}
			out.Accounts = append(out.Accounts, row)
		}
	}
	if len(out.Accounts) == 0 {
		return nil, nil
	}
	if complete {
		amount := usageDecimal(estimation.RoundMoney(total))
		out.Amount = &amount
	}
	return out, nil
}

func readWeeklyWalletReferenceAccount(ctx context.Context, tx pgx.Tx, c storedConfig, account storedAccount, evidence *weeklyWalletEstimate, row *weeklyWalletReferenceAccount) (*big.Rat, error) {
	row.Name = account.Name
	view, plan := evidence.view, evidence.plan
	if view == nil {
		return nil, nil
	}
	switch view.State {
	case "source_stale", "condition_changed":
		row.Reason = view.State
	case "period_unknown", "invalid_evidence", "quota_decreased", "observation_limit":
		row.Reason = "period_unavailable"
	case "awaiting_observation", "awaiting_increase", "collecting":
		row.Reason = "waiting_estimate"
	}
	if len(plan.Points) == 0 {
		return nil, nil
	}
	settlement, err := evidence.walletResult(ctx, tx, account, c)
	if err != nil {
		return nil, err
	}
	if settlement != nil {
		capacity, _ := settlement.Work.WalletCapacity.Rational()
		point := &settlement.Result.Observation
		row.BasisAt, row.UsedPercent = &point.At, &point.UsedPercent
		row.Samples, row.Reason = 3, "ready"
		return capacity, nil
	}
	if view.State == "source_stale" {
		return nil, nil
	}
	_, latest, err := readNativeWeeklyWork(ctx, tx, account.ID, plan.key())
	if err != nil || latest == nil {
		return nil, err
	}
	if latest.Work.Plan.Period == nil || !latest.Work.Plan.Period.StartAt.Equal(plan.Period.StartAt) {
		row.Reason = "period_changed"
		return nil, nil
	}
	matches, err := plan.includesSaved(ctx, tx, latest.Work.Plan, true)
	if err != nil {
		return nil, err
	}
	if !matches || latest.Work.Plan.CostVersion != plan.CostVersion {
		row.Reason = "condition_changed"
		return nil, nil
	}
	current, err := nativeWeeklyLocalCurrent(ctx, tx, account, c, latest.Work)
	if err != nil || !current {
		return nil, err
	}
	points, _, _ := latest.Work.checkpoints(true)
	row.Samples = min(len(points), 3)
	row.Reason = "waiting_actual_cost"
	if len(points) == 0 {
		return nil, nil
	}
	last := points[len(points)-1]
	capacity, _ := last.Capacity.Rational()
	row.BasisAt, row.UsedPercent = &last.Observation.At, &last.Observation.UsedPercent
	if last.Observation.UsedPercent != latest.Result.Observation.UsedPercent {
		return capacity, nil
	}

	standard := latest.Result.Cumulative
	switch {
	case last.Observation.UsedPercent != view.Observation.UsedPercent:
		row.Reason = "waiting_latest_estimate"
	case len(points) < 3 || standard == nil || len(standard.Checkpoints) < 3:
		row.Reason = "collecting_samples"
	default:
		switch weeklyConfidence(points[len(points)-3:]) {
		case "collecting":
			row.Reason = "below_minimum_usage"
		case "unstable":
			row.Reason = "unstable_estimate"
		default:
			if standard.Confidence == "unstable" {
				row.Reason = "unstable_estimate"
			}
		}
	}
	return capacity, nil
}
