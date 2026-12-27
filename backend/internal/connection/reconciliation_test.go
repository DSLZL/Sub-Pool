package connection

import (
	"context"
	"encoding/json"
	"errors"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/fakesub2api"
	"testing"
	"time"
)

func TestReconciliationPages(t *testing.T) {
	f := newWalletFixture(t, false)
	ctx := context.Background()
	a := passiveManaged(t, f.s, f.token, f.c, 8)
	pool := savePool(t, f.s, f.token, PoolUpdate{PoolInput: poolInput(f.c, []ManagedAccount{a}, []Participant{f.p}, []string{"100"})})
	at := time.Now().UTC().Add(time.Second).Truncate(time.Microsecond)
	exec(t, f.db, `INSERT INTO weekly_wallet_allocations(pool_id,account_id,participant_id,binding_id,period_end,phase,recorded_at,snapshot)
 SELECT $1,$2,$3,$4,$5::timestamptz + i*interval '7 days','advance',$5,'{"gross":"30","debt":"0"}'::jsonb FROM generate_series(1,102) i`, pool.PoolID, a.ID, f.p.ID, f.p.Binding.ID, at)
	exec(t, f.db, `INSERT INTO weekly_wallet_groups(pool_ids,participant_id,binding_id,period_end,phase,recorded_at,basis,snapshot)
 VALUES(ARRAY[$1::text],$2,$3,$4,'settlement',$4,repeat('a',64),$5)`, pool.PoolID, f.p.ID, f.p.Binding.ID, at,
		weeklyWalletGroupPlan{Contributions: []weeklyWalletContribution{{Gross: "30"}, {Gross: "40"}}})
	exec(t, f.db, `INSERT INTO weekly_wallet_issuances(binding_id,recorded_at,basis,snapshot) VALUES($1,$2,repeat('a',64),$3)`, f.p.Binding.ID, at,
		weeklyIssuanceRecord{SettlementVersion: 2, weeklyIssuancePlan: &weeklyIssuancePlan{Amount: "0", Contributions: []weeklyIssuanceContribution{
			{weeklyWalletCycle: weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{pool.PoolID, a.ID}, Start: at, End: at.Add(nativeWeek)}, Phase: "advance", Gross: "0", Amount: "0", ContractID: pool.ID},
		}}})
	q := reconciliationQuery{WalletApplicationQuery: WalletApplicationQuery{Limit: 100, ParticipantID: f.p.ID, StartAt: at.Add(-time.Second).Format(time.RFC3339Nano)}, PoolID: pool.PoolID}
	if _, err := f.s.Reconciliation(ctx, "", q); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for i := range 2 {
		page, err := f.s.Reconciliation(ctx, f.token, q)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range page.Entries {
			if seen[row.ID] {
				t.Fatal("duplicate", row.ID)
			}
			seen[row.ID] = true
			if row.ID == "issuance:1" && (row.State != "zero" || row.Lines[0].Difference != "0") {
				t.Fatal(row)
			}
			if row.ID == "legacy:group:1" && (len(row.Lines) != 2 || row.Lines[0].Actual != "" || row.Lines[0].Action != "") {
				t.Fatal(row)
			}
		}
		if i == 0 {
			if len(page.Entries) != 100 || page.Next == nil {
				t.Fatal(len(page.Entries))
			}
			q.After = *page.Next
		} else if len(page.Entries) != 4 || page.Next != nil {
			t.Fatal(len(page.Entries))
		}
	}
	if len(seen) != 104 {
		t.Fatal(len(seen))
	}
	q.After = ""
	q.EndAt = at.Format(time.RFC3339Nano)
	if page, err := f.s.Reconciliation(ctx, f.token, q); err != nil || len(page.Entries) != 0 {
		t.Fatal("end boundary", err)
	}
}

func TestReconciliationDifferences(t *testing.T) {
	for _, tc := range []struct{ gross, actual, want, action string }{{"100", "100", "0", ""}, {"120", "60", "60", "credit"}, {"80", "100", "20", "recover"}, {"110", "", "", ""}, {"60", "0", "60", "credit"}} {
		l := reconciliationLine{Actual: tc.actual}
		l.compare(weeklyIssuanceContribution{Gross: tc.gross, Phase: "advance"}, "0", false)
		if l.Expected != tc.gross || l.Difference != tc.want || l.Action != tc.action {
			t.Fatal(tc, l)
		}
	}
	l := reconciliationLine{Actual: "20"}
	l.compare(weeklyIssuanceContribution{Gross: "20", Phase: "advance"}, "0", true)
	if l.Difference != "20" || l.Findings[0] != "duplicate" {
		t.Fatal(l)
	}
	for _, offsets := range [][]weeklyIssuanceOffset{
		{{Origin: "d", Amount: "-5"}}, {{Origin: "d", Amount: "65"}}, {{Amount: "5"}}, {{Origin: "d", Amount: "5"}, {Origin: "d", Amount: "5"}},
	} {
		l = reconciliationLine{Actual: "20"}
		l.compare(weeklyIssuanceContribution{Gross: "60", Phase: "advance", Offsets: offsets}, "0", false)
		if l.Action != "" || l.Findings[0] != "incorrect_offset" {
			t.Fatal(l)
		}
	}
	l = reconciliationLine{Actual: "20"}
	estimate := "1"
	l.compare(weeklyIssuanceContribution{Gross: "60", Phase: "settlement", EstimateID: &estimate, Prior: "0", Offsets: []weeklyIssuanceOffset{{Origin: "d", Amount: "5"}},
		Settlement: &weeklySettlementBreakdown{Spent: "0", AdvanceSpent: "0", AdvanceRemaining: "0", HistoricalOffset: "5"}}, "0", false)
	if l.Action != "" || l.Findings[0] != "missing_evidence" {
		t.Fatal("an offset cannot prove usage", l)
	}
}

func TestReconciliationOperations(t *testing.T) {
	for _, scenario := range []string{"short", "excess"} {
		t.Run(scenario, func(t *testing.T) { testAllowanceFlow(t, scenario) })
	}
}

func checkCorrection(t *testing.T, s *Service, token, scenario string, change func(fakesub2api.BrowserEvent)) {
	ctx := context.Background()
	history := func() reconciliationEntry {
		t.Helper()
		page, err := s.Reconciliation(ctx, token, reconciliationQuery{WalletApplicationQuery: WalletApplicationQuery{Limit: 10}})
		if err != nil || len(page.Entries) != 1 || len(page.Entries[0].Lines) != 1 {
			t.Fatal("history", err, page)
		}
		return page.Entries[0]
	}
	row := history()
	line := row.Lines[0]
	if row.State != "confirmed" || line.Expected != "80" || line.Action == "" {
		t.Fatal("unverified", row)
	}
	preview := func(amount string) correctionPreview {
		t.Helper()
		p, err := s.previewCorrection(ctx, token, correctionInput{row.ID, line.Origin, amount, "当期对账"})
		if err != nil {
			t.Fatal("preview", err)
		}
		return p
	}
	confirm := func(p correctionPreview, debit bool) (correctionReceipt, error) {
		return s.applyCorrection(ctx, token, correctionConfirm{p.correctionInput, p.ID, p.Basis, debit})
	}
	debit := scenario == "excess"
	p := preview("20")
	if debit {
		if p.Kind != "recover" || p.Limit != "8" {
			t.Fatal("recoverable", p)
		}
		if _, err := confirm(p, true); !errors.Is(err, auth.ErrConflict) {
			t.Fatal("exceeds limit", err)
		}
		p = preview("8")
		if _, err := confirm(p, false); !errors.Is(err, auth.ErrConflict) {
			t.Fatal("missing debit consent", err)
		}
	} else if p.Kind != "credit" || p.Limit != "60" {
		t.Fatal("credit", p)
	}
	stale := preview(p.Amount)
	type attempt struct {
		in  correctionPreview
		out correctionReceipt
		err error
	}
	tries := make(chan attempt, 2)
	for _, in := range []correctionPreview{p, stale} {
		go func() { out, err := confirm(in, debit); tries <- attempt{in, out, err} }()
	}
	winner, loser := <-tries, <-tries
	if winner.err != nil {
		winner, loser = loser, winner
	}
	p, out, err := winner.in, winner.out, winner.err
	if err != nil || out.State != "applied" || out.Ledger == "" || !errors.Is(loser.err, auth.ErrConflict) {
		t.Fatal("competing confirmations", err, out, loser.err)
	}
	if again, err := confirm(p, debit); err != nil || again != out {
		t.Fatal("idempotency", err, again, out)
	}
	if _, err = confirm(loser.in, debit); !errors.Is(err, auth.ErrConflict) {
		t.Fatal("stale", err)
	}
	updated := history()
	if debit && updated.CorrectedNet != "92" || !debit && updated.CorrectedNet != "40" {
		t.Fatal("net after correction", updated)
	}
	now := updated.Lines[0]
	if now.Actual != line.Actual || len(now.Decisions) != 1 || now.Handled != p.Amount {
		t.Fatal("must retain original", now)
	}
	if debit {
		if now.Remaining != "12" || preview("1").Limit != "0" {
			t.Fatal("spent balance", now)
		}
		return
	}
	if now.Remaining != "40" {
		t.Fatal(now)
	}
	change(fakesub2api.BrowserEvent{Kind: "delay_balance_proof"})
	p = preview("10")
	out, err = confirm(p, false)
	if err != nil || out.State != "unknown" || history().Lines[0].Action != "" {
		t.Fatal("pending", err, out)
	}
	if _, err = s.previewCorrection(ctx, token, p.correctionInput); !errors.Is(err, auth.ErrConflict) {
		t.Fatal("duplicate", err)
	}
	scan := func() {
		t.Helper()
		if _, err := s.processOperations(ctx); err != nil {
			t.Fatal(err)
		}
	}
	scan()
	unknown := requireOperation(t, s, token, "open", "unconfirmed")
	if unknown.Application != out.Application || !unknown.Notice || unknown.Attempt == nil {
		t.Fatal(unknown)
	}
	s.clock = func() time.Time { return unknown.Attempt.Add(time.Minute + time.Second) }
	scan()
	if pending := requireOperation(t, s, token, "open", "unconfirmed"); pending.ID != unknown.ID || pending.Next == nil || pending.Steps[len(pending.Steps)-1].Result != "receipt_check" {
		t.Fatal(pending)
	}
	change(fakesub2api.BrowserEvent{Kind: "release_balance_proof"})
	scan()
	if paused := requireOperation(t, s, token, "open", "unconfirmed"); paused.ID != unknown.ID {
		t.Fatal("premature retry", paused)
	}
	s.clock = func() time.Time { return unknown.Attempt.Add(3 * time.Minute) }
	scan()
	scan()
	if resolved := requireOperation(t, s, token, "resolved", "unconfirmed"); resolved.ID != unknown.ID || resolved.Result != "applied" {
		t.Fatal(resolved)
	}
	if checked, err := s.ReconcileWalletApplication(ctx, token, out.Application); err != nil || checked.State != "applied" {
		t.Fatal("check", err, checked)
	}
	if again, err := confirm(p, false); err != nil || again.State != "applied" || again.Application != out.Application || history().Lines[0].Remaining != "30" {
		t.Fatal("replay", err, again)
	}
}

func TestReconciliationMissedRecovery(t *testing.T) {
	rec := weeklyIssuanceRecord{SettlementVersion: weeklySettlementVersion, weeklyIssuancePlan: &weeklyIssuancePlan{Amount: "0", Delta: "-20", Reclaim: &weeklyIssuanceReclaim{Amount: "20", Recoveries: []weeklyIssuanceOffset{{Origin: "issuance:1:0", Amount: "20"}}}}}
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"not_dispatched", "unknown"} {
		f := historyFact{snapshot: data}
		f.State = state
		if err := f.describeIssuance(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		l := f.Lines[0]
		if state == "not_dispatched" && (l.Findings[0] != "missed_recovery" || l.Action != "recover" || l.Difference != "20") || state == "unknown" && l.Action != "" {
			t.Fatal(l)
		}
	}
}

func TestReconciliationWaiver(t *testing.T) {
	f := newWalletFixture(t, false)
	ctx := context.Background()
	a := passiveManaged(t, f.s, f.token, f.c, 8)
	pool := savePool(t, f.s, f.token, PoolUpdate{PoolInput: poolInput(f.c, []ManagedAccount{a}, []Participant{f.p}, []string{"100"})})
	end := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	cycle := weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{pool.PoolID, a.ID}, Start: end.Add(-nativeWeek), End: end}
	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	const origin = "overdraft:123456789012345678901A:2"
	if err = recordDebt(ctx, tx, origin, f.p.Binding.ID, cycle, end, "40", "", debtProof{Debit: &allowanceDebit{ID: "2", Amount: "40"}}); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	in := correctionInput{"debt:" + origin, origin, "15", "合同中断，批准部分减免"}
	p, err := f.s.previewCorrection(ctx, f.token, in)
	if err != nil || p.Limit != "40" || len(p.Original.Findings) != 1 || p.Original.Findings[0] != "interrupted" {
		t.Fatal("gap", err, p)
	}
	confirm := correctionConfirm{in, p.ID, p.Basis, false}
	for range 2 {
		r, err := f.s.applyCorrection(ctx, f.token, confirm)
		if err != nil || r.Application != "" || r.Kind != "waive" || r.Actor == "" || r.Reason != in.Reason {
			t.Fatal(r, err)
		}
	}
	p, err = f.s.previewCorrection(ctx, f.token, in)
	if err != nil || p.Original.Handled != "15" || p.Limit != "25" || len(p.Original.Decisions) != 1 {
		t.Fatal("waiver replay", p, err)
	}
	check := func(owner Participant, want string) {
		t.Helper()
		tx, err := f.db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		plan := weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{{weeklyWalletCycle: weeklyWalletCycle{weeklyWalletAccountKey: cycle.weeklyWalletAccountKey, Start: end, End: end.Add(nativeWeek)}, Gross: "50", bindingID: owner.Binding.ID}}}
		book, err := rollingBook(ctx, tx, weeklyWalletGroupEnvironment{member: owner}, nil, &plan, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if issues := book.apply(&plan); len(issues) != 0 || plan.Amount != want {
			t.Fatal("unexpected deduction", plan, issues)
		}
	}
	check(f.p, "50")
	exec(t, f.db, `UPDATE pool_contracts SET effective_at=$2 WHERE id=$1`, pool.ID, cycle.Start)
	check(f.p, "25")
	exec(t, f.db, `UPDATE participants SET enabled=false WHERE id=$1`, f.p.ID)
	check(f.p, "50")
	exec(t, f.db, `UPDATE participants SET enabled=true WHERE id=$1`, f.p.ID)
	exec(t, f.db, `UPDATE participant_bindings SET ended_at=now() WHERE id=$1`, f.p.Binding.ID)
	check(f.p, "50")
}

func TestReconciliationChain(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	part := func(n int, phase, gross string) weeklyIssuanceContribution {
		return weeklyIssuanceContribution{weeklyWalletCycle: weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{"p", "a"}, Start: start.Add(nativeWeek * time.Duration(n)), End: start.Add(nativeWeek * time.Duration(n+1))}, Phase: phase, Gross: gross, bindingID: "old"}
	}
	initial := weeklyIssuancePosition{origin: "issuance:2:0", weeklyIssuanceContribution: part(0, "settlement", "50"), advanceDebt: &weeklyIssuanceOffset{Amount: "100", AdvanceUsage: &weeklyAdvanceUsage{LedgerID: "1"}}}
	book := weeklyIssuanceBook{initial}
	for _, test := range []struct {
		n                    int
		phase, gross, amount string
	}{{1, "advance", "30", "0"}, {1, "settlement", "60", "0"}, {2, "settlement", "80", "40"}} {
		p := weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{part(test.n, test.phase, test.gross)}}
		if issues := book.apply(&p); len(issues) != 0 || p.Amount != test.amount || p.Contributions[0].Offsets[0].Origin != initial.origin {
			t.Fatal(p, issues)
		}
		book = append(book, weeklyIssuancePosition{weeklyIssuanceContribution: p.Contributions[0]})
	}
	if book.debtBalances()[initial.origin].Sign() != 0 {
		t.Fatal("debt not cleared")
	}
	for _, id := range []string{"new", "other-pool", "interrupted"} {
		next := part(1, "advance", "80")
		if id == "new" {
			next.bindingID = "new"
		} else if id == "other-pool" {
			next.PoolID = "other"
		} else {
			initial.interrupted = true
		}
		plan := weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{next}}
		weeklyIssuanceBook{initial}.apply(&plan)
		if plan.Amount != "80" {
			t.Fatal("wrong owner", id)
		}
	}
}
