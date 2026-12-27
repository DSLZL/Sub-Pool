package connection

import (
	"context"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
)

type debtProof struct {
	Advance  *weeklyAdvanceUsage `json:"advance,omitempty"`
	Debit    *allowanceDebit     `json:"debit,omitempty"`
	Round    string              `json:"round,omitempty"`
	Captures []string            `json:"captures,omitempty"`
}

// A debt belongs to the binding that incurred it. A gap in membership cannot be bridged by a new contract.
const debtContinuousSQL = `b.ended_at IS NULL AND EXISTS(SELECT 1 FROM connection_config cfg WHERE cfg.source_id=b.source_id)
 AND EXISTS(SELECT 1 FROM participants p WHERE p.id=b.participant_id AND p.enabled)
 AND COALESCE((SELECT range_agg(tstzrange(pc.effective_at,pc.ended_at,'[)')) @>
 tstzrange(least(d.recorded_at,d.period_end-interval '1 microsecond'),greatest($1::timestamptz,d.recorded_at)+interval '1 microsecond','[)')
 FROM pool_contracts pc JOIN pool_contract_participants pm ON pm.contract_id=pc.id
 JOIN pool_contract_accounts ca ON ca.contract_id=pc.id
 JOIN managed_accounts a ON a.id=ca.account_id AND a.source_id=ca.source_id AND a.resource_fingerprint=ca.resource_fingerprint
 WHERE pc.enabled AND pc.pool_id=d.pool_id AND pc.source_id=b.source_id AND pm.binding_id=b.id
 AND ca.account_id=d.account_id AND ca.source_id=b.source_id),false)`

func recordDebt(ctx context.Context, tx pgx.Tx, origin, binding string, cycle weeklyWalletCycle, at time.Time, principal, app string, proof debtProof) error {
	tag, err := tx.Exec(ctx, `INSERT INTO wallet_debts(id,binding_id,pool_id,account_id,period_start,period_end,recorded_at,principal,application_id,proof)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,'')::bigint,$10) ON CONFLICT(id) DO NOTHING`, origin, binding, cycle.PoolID, cycle.AccountID, cycle.Start, cycle.End, at, principal, app, proof)
	if err != nil || tag.RowsAffected() == 1 {
		return err
	}
	var same bool
	err = tx.QueryRow(ctx, `SELECT binding_id=$2 AND pool_id=$3 AND account_id=$4 AND period_end=$5 AND principal=$6 AND application_id IS NOT DISTINCT FROM NULLIF($7,'')::bigint
 FROM wallet_debts WHERE id=$1`, origin, binding, cycle.PoolID, cycle.AccountID, cycle.End, principal, app).Scan(&same)
	if err == nil && !same {
		return auth.ErrConflict
	}
	return err
}

func recordOverdraft(ctx context.Context, tx pgx.Tx, r *allowanceRound, l *allowanceLine, from int) error {
	if r.Input.Source != "overdraft" || from >= len(l.Debits) {
		return nil
	}
	apps := map[string]allowanceMovement{}
	for _, op := range l.Operations {
		if op.Kind == "issue" && op.State == "applied" && op.Ledger != "" {
			apps[op.ID] = op
		}
	}
	for _, d := range l.Debits[from:] {
		op, ok := apps[d.Operation]
		if !ok || op.PeriodEnd.IsZero() {
			return auth.ErrConflict
		}
		cycle := l.weeklyWalletCycle
		cycle.End = op.PeriodEnd
		if !d.At.Before(cycle.End) {
			cycle.End = cycle.End.Add((1 + d.At.Sub(cycle.End)/nativeWeek) * nativeWeek)
		}
		cycle.Start = cycle.End.Add(-nativeWeek)
		if err := recordDebt(ctx, tx, "overdraft:"+op.ID+":"+d.ID, l.Binding, cycle, d.At, d.Amount, op.Application, debtProof{Debit: &d, Round: r.ID, Captures: l.Captures}); err != nil {
			return err
		}
	}
	return nil
}

// Attach the recorded principal only after calibration, so debt rows never look like wallet credits.
func rollingBook(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, book weeklyIssuanceBook, plan *weeklyIssuancePlan, now time.Time) (weeklyIssuanceBook, error) {
	if len(plan.Contributions) == 0 {
		return book, nil
	}
	selected := map[weeklyWalletAccountKey]bool{}
	for _, part := range plan.Contributions {
		selected[part.weeklyWalletAccountKey] = true
	}
	positions := map[string]int{}
	for i := range book {
		positions[book[i].origin] = i
		pos := &book[i]
		if pos.advanceDebt != nil {
			err := tx.QueryRow(ctx, `SELECT NOT (`+debtContinuousSQL+`)
				FROM participant_bindings b CROSS JOIN (SELECT $3::text pool_id, $4::text account_id,
				$5::timestamptz period_end,$1::timestamptz recorded_at) d WHERE b.id=$2`,
				now, pos.bindingID, pos.PoolID, pos.AccountID, pos.End).Scan(&pos.interrupted)
			if err != nil {
				return nil, err
			}
		}
	}
	rows, err := tx.Query(ctx, `SELECT d.id,d.pool_id,d.account_id,d.period_start,d.period_end,d.principal::text,d.proof,
  (SELECT coalesce(sum(c.amount),0)::text FROM wallet_corrections c WHERE c.origin=d.id AND c.kind='waive'),`+debtContinuousSQL+`
  FROM wallet_debts d JOIN participant_bindings b ON b.id=d.binding_id WHERE b.id=$2 ORDER BY d.period_end,d.recorded_at,d.id`, now, env.member.Binding.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, amount, waived string
		var cycle weeklyWalletCycle
		var proof debtProof
		var current bool
		if err = rows.Scan(&id, &cycle.PoolID, &cycle.AccountID, &cycle.Start, &cycle.End, &amount, &proof, &waived, &current); err != nil {
			return nil, err
		}
		if !selected[cycle.weeklyWalletAccountKey] {
			continue
		}
		cycle.Start, cycle.End = cycle.Start.UTC(), cycle.End.UTC()
		index, found := positions[id]
		if !found {
			if proof.Debit == nil {
				continue
			}
			index = len(book)
			book = append(book, weeklyIssuancePosition{origin: id, weeklyIssuanceContribution: weeklyIssuanceContribution{weeklyWalletCycle: cycle, bindingID: env.member.Binding.ID, Amount: "0"}})
		}
		pos := &book[index]
		pos.interrupted = !current
		pos.advanceDebt = &weeklyIssuanceOffset{Origin: id, Cycle: cycle, Amount: amount, AdvanceUsage: proof.Advance}
		pos.repaid = new(big.Rat).Add(weeklyWalletAmount(waived), zeroIfNil(pos.repaid))
	}
	return book, rows.Err()
}

func zeroIfNil(n *big.Rat) *big.Rat {
	if n == nil {
		return new(big.Rat)
	}
	return n
}
