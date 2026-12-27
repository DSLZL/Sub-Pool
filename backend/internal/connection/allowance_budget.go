package connection

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/audit"
	"sub-pool/backend/internal/auth"
)

type allowanceReserve struct {
	PoolMemberInput
	Percent int `json:"percent"`
}

func readAllowanceReserve(ctx context.Context, tx pgx.Tx, id string) (allowanceReserve, error) {
	var r allowanceReserve
	err := tx.QueryRow(ctx, `SELECT p.id,coalesce(a.revision,1)::text,coalesce(a.percent,10)
 FROM pools p LEFT JOIN allowance_reserves a ON p.id=a.pool_id WHERE p.id=$1`, id).Scan(&r.ID, &r.Revision, &r.Percent)
	if errors.Is(err, pgx.ErrNoRows) {
		err = auth.ErrNotFound
	}
	return r, err
}

func (s *Service) allowanceReserve(ctx context.Context, token string, in allowanceReserve, save bool) (allowanceReserve, error) {
	tx, actor, err := s.manualSession(ctx, token)
	if err != nil {
		return in, err
	}
	defer tx.Rollback(ctx)
	if save {
		if in.Percent < 0 || in.Percent > 100 {
			return in, auth.ErrInput
		}
		var rev string
		if err = tx.QueryRow(ctx, `SELECT revision::text FROM pools WHERE id=$1 FOR UPDATE`, in.ID).Scan(&rev); err != nil {
			return in, auth.ErrConflict
		}
		current, err := readAllowanceReserve(ctx, tx, in.ID)
		if err != nil {
			return in, err
		}
		if in.Revision != current.Revision {
			return in, auth.ErrConflict
		}
		_, err = tx.Exec(ctx, `INSERT INTO allowance_reserves VALUES($1,2,$2,$3) ON CONFLICT(pool_id) DO UPDATE
    SET revision=allowance_reserves.revision+1,percent=excluded.percent,actor_id=excluded.actor_id`, in.ID, in.Percent, actor.ID)
		if err != nil {
			return in, err
		}
	}
	out, err := readAllowanceReserve(ctx, tx, in.ID)
	if err != nil {
		return out, err
	}
	if save {
		if _, err = audit.Record(ctx, tx, audit.Entry{ActorID: &actor.ID, Action: "allowance.reserve",
			TargetType: "pool", TargetID: in.ID, Revision: &out.Revision, Outcome: "succeeded"}); err != nil {
			return out, err
		}
	}
	return out, s.finish(ctx, tx, token, true)
}

func allowanceMoney(cents int64) string { return usageDecimal(big.NewRat(cents, 100)) }
func allowanceCents(n *big.Rat) int64 {
	if n.Sign() <= 0 {
		return 0
	}
	v := new(big.Rat).Mul(n, big.NewRat(100, 1))
	q := new(big.Int).Quo(v.Num(), v.Denom())
	if !q.IsInt64() {
		return 0
	}
	return q.Int64()
}

type allowanceDemand struct {
	manualAmount
	Assigned string `json:"assigned,omitempty"`
}

func allowanceSplit(strategy string, budget int64, members []allowanceDemand, shares map[string]int64) (map[string]int64, error) {
	weights, need, given := map[string]int64{}, map[string]int64{}, map[string]int64{}
	for _, m := range members {
		units, ok := shares[m.ID]
		amount, valid := manualCents(m.Amount)
		if _, dup := need[m.ID]; !ok || dup || !valid || strategy != "manual" && m.Assigned != "" {
			return nil, auth.ErrInput
		}
		need[m.ID] = amount
		switch strategy {
		case "manual":
			n, ok := manualCents(m.Assigned)
			if m.Assigned == "0" {
				ok = true
			}
			if !ok || n > amount || n > budget {
				return nil, auth.ErrInput
			}
			given[m.ID] = n
			budget -= n
		case "arrival":
			given[m.ID] = min(amount, budget)
			budget -= given[m.ID]
		case "demand":
			weights[m.ID] = amount
		case "share":
			if units <= 0 {
				return nil, auth.ErrInput
			}
			weights[m.ID] = units
		default:
			return nil, auth.ErrInput
		}
	}
	for budget > 0 && len(weights) > 0 {
		parts, err := distributeManualCents(budget, weights)
		if err != nil {
			return nil, err
		}
		for id, part := range parts {
			n := min(part, need[id]-given[id])
			given[id] += n
			budget -= n
			if given[id] == need[id] {
				delete(weights, id)
			}
		}
	}
	return given, nil
}

type allowanceCapacity struct {
	AccountID string    `json:"account_id"`
	Name      string    `json:"name"`
	Start     time.Time `json:"period_start"`
	End       time.Time `json:"period_end"`
	At        time.Time `json:"at"`
	Total     string    `json:"total"`
	Remaining string    `json:"remaining"`
	Held      string    `json:"held"`
	Available string    `json:"available"`
	Risk      string    `json:"risk,omitempty"`
}

func allowanceAvailable(total, remaining, held *big.Rat, percent int) int64 {
	reserve := new(big.Rat).Mul(total, big.NewRat(int64(percent), 100))
	free := new(big.Rat).Sub(remaining, reserve)
	return allowanceCents(free.Sub(free, held))
}

// A pending write stays reserved until its original receipt proves otherwise.
func (l allowanceLine) held(at time.Time) *big.Rat {
	n := weeklyWalletAmount(l.Committed)
	n.Sub(n, weeklyWalletAmount(l.Recovered))
	for _, u := range l.Debits {
		if !u.At.After(at) {
			n.Sub(n, weeklyWalletAmount(u.Amount))
		}
	}
	return n
}

func allowanceBudget(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, pool weeklyWalletPool, a storedAccount, reserve int, source string, unassigned int64, now time.Time) (allowanceCapacity, int64, error) {
	cap := allowanceCapacity{AccountID: a.ID, Name: a.Name}
	if !slices.Contains(pool.ReadyAccounts, a.ID) || !a.SourceCurrent || !a.ConnectionAvailable || a.ObservedConnectionRevision != env.config.Revision || a.Read.State != "available" {
		return cap, 0, weeklyIssuanceBlock("ACCOUNT_UNAVAILABLE")
	}
	est, err := env.weeklyEstimate(ctx, tx, a, now)
	if err != nil {
		return cap, 0, err
	}
	if !est.view.activeCycle(now) {
		return cap, 0, weeklyIssuanceBlock("CYCLE_UNAVAILABLE")
	}
	var ref weeklyWalletReferenceAccount
	total, err := readWeeklyWalletReferenceAccount(ctx, tx, env.config, a, est, &ref)
	if err != nil {
		return cap, 0, err
	}
	if total == nil || total.Sign() <= 0 || ref.BasisAt == nil || ref.BasisAt.Before(est.view.Period.StartAt) {
		return cap, 0, weeklyIssuanceBlock("REFERENCE_UNAVAILABLE")
	}
	cap.At, cap.Start, cap.End = est.view.Observation.At, est.view.Period.StartAt, est.view.Period.EndAt
	if ref.Reason != "ready" || est.view.stale(env.policy, now) || now.Sub(*ref.BasisAt) > time.Duration(env.policy.StaleAfterSeconds)*time.Second {
		cap.Risk = "STALE_ESTIMATE"
	}
	percent := weeklyWalletAmount(est.view.Observation.UsedPercent)
	if percent == nil || percent.Sign() < 0 || percent.Cmp(big.NewRat(100, 1)) > 0 || cap.At.After(now) {
		return cap, 0, weeklyIssuanceBlock("CYCLE_UNAVAILABLE")
	}
	remaining := new(big.Rat).Mul(total, new(big.Rat).Sub(big.NewRat(1, 1), percent.Quo(percent, big.NewRat(100, 1))))
	// Published wallet costs after the quota reading are not yet in the percentage.
	var extra string
	err = tx.QueryRow(ctx, `SELECT coalesce(sum(cost),0)::text FROM (
  SELECT DISTINCT ON(f.upstream_id) (f.fact#>>'{metrics,actual_cost}')::numeric cost
  FROM usage_day_jobs j JOIN usage_capture_facts f ON f.capture_id=j.published_capture_id
  WHERE j.source_id=$1 AND j.account_id=$2 AND j.fingerprint=$3 AND j.connection_revision=$4
   AND j.day>=($5::timestamptz AT TIME ZONE 'UTC')::date AND (f.fact->>'created_at')::timestamptz>$5
   AND f.fact->>'billing_candidate'='wallet') d`, a.SourceID, a.ID, a.fingerprint, env.config.Revision, cap.At).Scan(&extra)
	if err != nil {
		return cap, 0, err
	}
	remaining.Sub(remaining, weeklyWalletAmount(extra))
	var held, unallocated big.Rat
	rows, err := tx.Query(ctx, `SELECT snapshot->'input'->>'source',line FROM allowance_rounds r CROSS JOIN LATERAL jsonb_array_elements(snapshot->'lines') line
 WHERE pool_id=$1 AND source_id=$2 AND line->>'account_id'=$3 AND (next_check IS NOT NULL OR created_at>=$4 OR (line->>'period_end')::timestamptz>=$4 OR snapshot->'input'->>'cross_period'='true')`, pool.ID, a.SourceID, a.ID, cap.Start)
	if err != nil {
		return cap, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var funding string
		var l allowanceLine
		if err = rows.Scan(&funding, &l); err != nil {
			return cap, 0, err
		}
		held.Add(&held, l.held(now))
		if funding == "unassigned" {
			unallocated.Add(&unallocated, l.held(cap.Start))
		}
	}
	if err = rows.Err(); err != nil {
		return cap, 0, err
	}
	budget := allowanceAvailable(total, remaining, &held, reserve)
	if source == "unassigned" {
		maxFree := new(big.Rat).Mul(total, big.NewRat(unassigned, shareTotal))
		budget = min(budget, allowanceCents(maxFree.Sub(maxFree, &unallocated)))
	}
	cap.Total, cap.Remaining, cap.Held, cap.Available = usageDecimal(total), usageDecimal(remaining), usageDecimal(&held), allowanceMoney(budget)
	return cap, budget, nil
}
