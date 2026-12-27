package connection

import (
	"cmp"
	"context"
	"math/big"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

type allowanceProof struct {
	normal, other, recent big.Rat
	cutoff                time.Time
	captures              []string
	debits                map[string][]allowanceDebit
	credits               []allowanceCredit
}

type allowanceCredit struct {
	id, round, ledger  string
	at, confirmed, end time.Time
	remaining          *big.Rat
}

// A single ordered pass per binding/account keeps overlapping rounds from spending the same fact.
func (p *allowanceProof) apply(uses []weeklyWalletUse, interval time.Duration) error {
	// Renewal can change the order of expiration. Keep previous splits attached to their receipts.
	if p.debits == nil {
		p.debits = map[string][]allowanceDebit{}
	}
	paid := map[string][]allowanceDebit{}
	for _, debits := range p.debits {
		for _, d := range debits {
			paid[d.ID] = append(paid[d.ID], d)
		}
	}
	slices.SortStableFunc(p.credits, func(a, b allowanceCredit) int {
		if (a.round == "") != (b.round == "") {
			if a.round == "" {
				return -1
			}
			return 1
		}
		return cmp.Or(a.end.Compare(b.end), a.confirmed.Compare(b.confirmed), cmp.Compare(a.id, b.id))
	})
	slices.SortStableFunc(uses, func(a, b weeklyWalletUse) int { return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.ID, b.ID)) })
	seen := map[string]bool{}
	for _, u := range uses {
		if seen[u.ID] {
			continue
		}
		seen[u.ID] = true
		cost := weeklyWalletAmount(u.Cost)
		if !u.At.Before(p.cutoff.Add(-interval)) {
			p.recent.Add(&p.recent, cost)
		}
		for _, d := range paid[u.ID] {
			if !u.At.Equal(d.At) || cost.Sub(cost, weeklyWalletAmount(d.Amount)).Sign() < 0 {
				return weeklyIssuanceBlock("BASIS_CHANGED")
			}
		}
		for _, c := range p.credits {
			if cost.Sign() == 0 {
				break
			}
			if u.At.Before(c.at) || c.remaining.Sign() <= 0 || c.round == "" && !u.At.Before(c.end) {
				continue
			}
			if !u.At.After(c.confirmed) {
				return weeklyIssuanceBlock("USAGE_UNAVAILABLE")
			}
			n := new(big.Rat).Set(minWeeklyAmount(cost, c.remaining))
			if c.round != "" {
				p.debits[c.round] = append(p.debits[c.round], allowanceDebit{u.ID, u.At, usageDecimal(n), c.id})
			}
			c.remaining.Sub(c.remaining, n)
			cost.Sub(cost, n)
		}
	}
	for _, c := range p.credits {
		if c.round == "" && p.cutoff.Before(c.end) {
			p.normal.Add(&p.normal, c.remaining)
		} else {
			p.other.Add(&p.other, c.remaining)
		}
	}
	return nil
}

func allowanceEvidence(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, a storedAccount, pool string, start, now time.Time, queue bool) (allowanceProof, error) {
	p := allowanceProof{debits: map[string][]allowanceDebit{}}
	member := env.member
	key := weeklyWalletAccountKey{pool, a.ID}
	book, err := readWeeklyIssuanceBook(ctx, tx, member)
	if err != nil {
		return p, err
	}
	for _, item := range book {
		if item.retry {
			continue
		}
		n := weeklyWalletAmount(item.Amount)
		if n == nil || item.ambiguous || item.recoveryUnverified {
			return p, weeklyIssuanceBlock("BASIS_CHANGED")
		}
		if item.recovered != nil {
			n.Sub(n, item.recovered)
		}
		if n.Sign() <= 0 {
			continue
		}
		if item.bindingID != member.Binding.ID || item.weeklyWalletAccountKey != key || !item.End.After(start) {
			p.other.Add(&p.other, n)
			continue
		}
		if item.confirmedAt == nil || item.ledgerID == "" {
			return p, weeklyIssuanceBlock("BASIS_CHANGED")
		}
		p.credits = append(p.credits, allowanceCredit{item.origin, "", item.ledgerID, item.recordedAt, *item.confirmedAt, item.End, n})
	}
	rows, err := tx.Query(ctx, `SELECT id, snapshot->'input'->>'until',(snapshot->'input'->>'cross_period')::boolean,line FROM allowance_rounds r
  CROSS JOIN LATERAL jsonb_array_elements(snapshot->'lines') line
  WHERE r.source_id=$1 AND (line->>'binding'=$2 OR snapshot->>'donor_binding'=$2)
   AND (next_check IS NOT NULL OR (line->>'period_end')::timestamptz>$3 OR snapshot->'input'->>'cross_period'='true')
  ORDER BY created_at,id`, member.Binding.SourceID, member.Binding.ID, start)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	var outgoing big.Rat
	for rows.Next() {
		var id string
		var until *string
		var cross bool
		var l allowanceLine
		if err = rows.Scan(&id, &until, &cross, &l); err != nil {
			return p, err
		}
		if l.Binding != member.Binding.ID {
			if l.weeklyWalletAccountKey == key && l.End.After(start) {
				outgoing.Add(&outgoing, weeklyWalletAmount(l.Transferred))
				outgoing.Sub(&outgoing, weeklyWalletAmount(l.Returned))
			}
			continue
		}
		if l.weeklyWalletAccountKey != key {
			p.other.Add(&p.other, l.held(now))
			continue
		}
		end := l.End
		if cross {
			end = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
		}
		if until != nil {
			if t, e := time.Parse(time.RFC3339Nano, *until); e == nil && t.Before(end) {
				end = t
			}
		}
		if l.CheckAfter != nil && l.CheckAfter.Before(end) {
			end = *l.CheckAfter
		}
		p.debits[id] = l.Debits
		spent := map[string]*big.Rat{}
		for _, d := range l.Debits {
			if spent[d.Operation] == nil {
				spent[d.Operation] = new(big.Rat)
			}
			spent[d.Operation].Add(spent[d.Operation], weeklyWalletAmount(d.Amount))
		}
		recovered := weeklyWalletAmount(l.Recovered)
		for _, op := range l.Operations {
			if op.Kind != "issue" || op.State != "applied" || op.Confirmed == nil {
				continue
			}
			n := weeklyWalletAmount(op.Amount)
			if prev := spent[op.ID]; prev != nil {
				if n.Sub(n, prev).Sign() < 0 {
					return p, weeklyIssuanceBlock("BASIS_CHANGED")
				}
				delete(spent, op.ID)
			}
			take := new(big.Rat).Set(minWeeklyAmount(recovered, n))
			recovered.Sub(recovered, take)
			n.Sub(n, take)
			if n.Sign() > 0 {
				p.credits = append(p.credits, allowanceCredit{op.ID, id, op.Ledger, op.At, *op.Confirmed, end, n})
			}
		}
		if len(spent) != 0 || recovered.Sign() != 0 {
			return p, weeklyIssuanceBlock("BASIS_CHANGED")
		}
	}
	if err = rows.Err(); err != nil {
		return p, err
	}
	for _, c := range p.credits {
		if c.round == "" && outgoing.Sign() > 0 {
			take := new(big.Rat).Set(minWeeklyAmount(c.remaining, &outgoing))
			c.remaining.Sub(c.remaining, take)
			outgoing.Sub(&outgoing, take)
		}
	}
	if outgoing.Sign() > 0 {
		return p, weeklyIssuanceBlock("BASIS_CHANGED")
	}
	start = maxTime(start, member.Binding.StartedAt)
	var uses []weeklyWalletUse
	for start.Before(now) {
		end := now
		if end.Sub(start) > 30*24*time.Hour {
			end = start.Add(30 * 24 * time.Hour)
		}
		req := weeklyWalletUsageRequest{weeklyWalletUsageKey{key, usageDayRange{start, end}}, a}
		covered, err := weeklyWalletCoveredThrough(ctx, tx, env.config, req)
		if err != nil {
			return p, err
		}
		if covered.Before(end) && (!end.Equal(now) || !covered.After(start) || now.Sub(covered) > time.Duration(min(env.policy.StaleAfterSeconds, env.policy.UsageIntervalSeconds))*time.Second) {
			if queue {
				if err = queueWeeklyUsage(ctx, tx, env.config, a, req.Key.Range, now, now.Add(10*time.Minute), true, true, &end); err != nil {
					return p, err
				}
			}
			return p, weeklyIssuanceBlock("USAGE_UNAVAILABLE")
		}
		req.Key.Range.End = covered
		result, err := readWeeklyWalletSettlementUsage(ctx, tx, env, req)
		if err != nil {
			return p, err
		}
		if !result.Ready {
			return p, weeklyIssuanceBlock("USAGE_UNAVAILABLE")
		}
		uses = append(uses, result.Uses...)
		p.captures = append(p.captures, result.references()...)
		p.cutoff = covered
		start = end
	}
	if p.cutoff.IsZero() {
		return p, weeklyIssuanceBlock("USAGE_UNAVAILABLE")
	}
	return p, p.apply(uses, time.Duration(env.policy.UsageIntervalSeconds)*time.Second)
}

// The weekly settlement must not charge a debit already paid by an allowance.
func excludeAllowanceDebits(ctx context.Context, tx pgx.Tx, binding string, key weeklyWalletAccountKey, uses []weeklyWalletUse) (bool, error) {
	if len(uses) == 0 {
		return true, nil
	}
	rows, err := tx.Query(ctx, `SELECT l FROM allowance_rounds r CROSS JOIN LATERAL jsonb_array_elements(r.snapshot->'lines') l
	 WHERE pool_id=$1 AND l->>'account_id'=$2 AND l->>'binding'=$3`, key.PoolID, key.AccountID, binding)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var byID map[string]int
	for rows.Next() {
		var l allowanceLine
		if err = rows.Scan(&l); err != nil {
			return false, err
		}
		if l.State != "settled" && len(l.Operations) > 0 {
			for _, use := range uses {
				if !use.At.Before(l.Operations[0].At) && (l.Cutoff == nil || !use.At.Before(*l.Cutoff)) {
					return false, nil
				}
			}
		}
		if byID == nil {
			byID = make(map[string]int, len(uses))
			for i := range uses {
				byID[uses[i].ID] = i
			}
		}
		for _, d := range l.Debits {
			i, ok := byID[d.ID]
			if !ok {
				continue
			}
			left := new(big.Rat).Sub(weeklyWalletAmount(uses[i].Cost), weeklyWalletAmount(d.Amount))
			if !d.At.Equal(uses[i].At) || left.Sign() < 0 {
				return false, nil
			}
			uses[i].Cost = usageDecimal(left)
		}
	}
	return true, rows.Err()
}

func (p *allowanceProof) protection(round string) *weeklyIssuanceReclaim {
	total := new(big.Rat).Add(&p.normal, &p.other)
	proof := &weeklyIssuanceReclaim{Cutoff: p.cutoff}
	for _, c := range p.credits {
		if c.round != round || c.remaining.Sign() == 0 || round == "" && !p.cutoff.Before(c.end) {
			continue
		}
		total.Sub(total, c.remaining)
		proof.Credits = append(proof.Credits, weeklyReclaimCredit{LedgerID: c.ledger, Limit: usageDecimal(c.remaining), Complete: true})
	}
	proof.Protected = usageDecimal(total)
	return proof
}

func (l *allowanceLine) accountFor(r *allowanceRound, p *allowanceProof) error {
	var used big.Rat
	for _, u := range p.debits[r.ID] {
		used.Add(&used, weeklyWalletAmount(u.Amount))
	}
	left := new(big.Rat).Sub(weeklyWalletAmount(l.Issued), weeklyWalletAmount(l.Recovered))
	if used.Cmp(left) > 0 || used.Cmp(weeklyWalletAmount(l.Used)) < 0 {
		return weeklyIssuanceBlock("BASIS_CHANGED")
	}
	l.Used, l.Debits, l.Cutoff, l.Captures = usageDecimal(&used), p.debits[r.ID], &p.cutoff, p.captures
	if r.Input.Source == "overdraft" {
		l.Debt = l.Used
	}
	return nil
}

// The baseline recorded one 7-unit burst between two reads. Cover two sampling intervals,
// refill below one interval and never exceed the administrator's per-batch ceiling.
func allowanceRefill(limit int64, remaining, rate *big.Rat, budget int64) int64 {
	target := limit
	if rate.Sign() > 0 {
		target = min(limit, max(1, allowanceCents(new(big.Rat).Mul(rate, big.NewRat(2, 1)))))
	}
	available := allowanceCents(remaining)
	if available*2 >= target {
		return 0
	}
	return min(target-available, budget)
}
