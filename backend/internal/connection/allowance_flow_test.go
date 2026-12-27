package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/fakesub2api"
)

func TestAllowanceFlow(t *testing.T) {
	for _, scenario := range []string{"normal", "unassigned", "freeze", "concurrent", "transfer", "compensate", "timed", "stale", "overdraft"} {
		t.Run(scenario, func(t *testing.T) { testAllowanceFlow(t, scenario) })
	}
}

func testAllowanceFlow(t *testing.T, scenario string) {
	s, db, token := setup(t)
	ctx := context.Background()
	h, event := fakesub2api.NewBrowserSmoke(time.Now(), "0.2.23")
	change := func(e fakesub2api.BrowserEvent) {
		if _, err := event(e); err != nil {
			t.Fatal(err)
		}
	}
	change(fakesub2api.BrowserEvent{Kind: "reset_weekly_data"})
	transfer := scenario == "transfer" || scenario == "compensate"
	var donorBalance atomic.Int64
	var hidden atomic.Bool
	var receiverReads atomic.Int32
	var history []map[string]any
	var mu sync.Mutex
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/api/v1/admin/users/21" && scenario == "compensate" && receiverReads.Add(1) == 3 {
			http.Error(w, "identity no longer available", 404)
			return
		}
		if !transfer {
			h.ServeHTTP(w, req)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch req.URL.Path {
		case "/api/v1/admin/users/22":
			row := nativeUserRow(22)
			row["balance"], row["frozen_balance"] = donorBalance.Load(), 0
			respond(w, row)
		case "/api/v1/admin/users/22/balance":
			var body struct {
				Notes, Operation string
				Balance          int64
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body.Operation == "subtract" {
				body.Balance = -body.Balance
			}
			donorBalance.Add(body.Balance)
			history = append(history, map[string]any{"id": len(history) + 1, "value": body.Balance, "used_by": 22, "status": "used", "type": "admin_balance", "notes": body.Notes})
			respond(w, map[string]int{"id": 22})
		case "/api/v1/admin/users/22/balance-history":
			rows := history
			if hidden.Load() && len(rows) > 1 {
				rows = rows[:len(rows)-1]
			}
			respond(w, map[string]any{"items": rows, "page": 1, "page_size": 100, "total": len(rows)})
		default:
			h.ServeHTTP(w, req)
		}
	}))
	defer up.Close()
	c := save(t, s, token, up.URL)
	a := passiveManaged(t, s, token, c, 1)
	m := createParticipant(t, s, token, c, 21, "Allowance member")
	members, shares := []Participant{m}, []string{"100"}
	if scenario == "unassigned" {
		shares[0] = "70"
	}
	var donor Participant
	if transfer {
		donor = createParticipant(t, s, token, c, 22, "Donor")
		members, shares = []Participant{m, donor}, []string{"50", "50"}
	}
	p := savePool(t, s, token, PoolUpdate{PoolInput: poolInput(c, []ManagedAccount{a}, members, shares)})
	setTestWriteGrant(t, s, token, writeWallet, true)
	no := false
	if _, err := s.ConfigureWeeklyWallet(ctx, token, WeeklyWalletInput{ID: p.PoolID, PoolRevision: p.Revision, Revision: "1", AutoAllocate: true, CalibrateBalance: &no}); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.GetMonitoringConfig(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Enabled, cfg.UsageEnabled, cfg.StaleAfterSeconds = true, true, 3*24*60*60
	if _, err = s.UpdateMonitoringConfig(ctx, token, cfg); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(-12 * time.Hour)
	if scenario == "operations" {
		requireOperation(t, s, token, "waiting", "waiting_estimate")
	}
	for i := range 3 {
		cost := json.Number("10")
		percent := float64(10 * (i + 1))
		if transfer {
			cost = "30"
		}
		if scenario == "concurrent" {
			percent = float64(2*(i+1) + 4)
			cost = json.Number([]string{"6", "2", "2"}[i])
		}
		change(fakesub2api.BrowserEvent{Kind: "observe", At: start.Add(time.Duration(i+1) * time.Hour), ResetAt: start.Add(nativeWeek), UsedPercent: percent, ActualCost: cost, TotalCost: cost})
		collectObservation(t, s, db, token, c, a)
		for range 4 {
			collectWeeklyTestRound(t, s, ctx, "")
		}
	}
	now := time.Now().UTC()
	s.clock = func() time.Time { return time.Now().UTC() }
	if scenario == "operations" {
		requireOperation(t, s, token, "waiting", "usage_unavailable")
	}
	collectSettlementForTest(t, s, ctx, token, m.ID)
	if scenario == "operations" {
		checkWeeklyOperations(t, s, token, m, p.PoolID, cfg.IntervalSeconds)
		s.clock = func() time.Time { return time.Now().UTC() }
		change(fakesub2api.BrowserEvent{Kind: "observe", At: now.Add(-time.Minute), ResetAt: start.Add(nativeWeek + 2*time.Hour), UsedPercent: 40})
		collectObservation(t, s, db, token, c, a)
		if row := requireOperation(t, s, token, "open", "cycle_conflict"); row.Action != "cycle" || row.Pool != p.PoolID || row.Member != m.ID || !row.Start.Equal(start.Add(nativeWeek)) || !row.End.Equal(start.Add(nativeWeek+2*time.Hour)) {
			t.Fatal(row)
		}
		return
	}
	until := now.Add(3 * time.Hour).Truncate(time.Microsecond)
	in := allowanceInput{Pool: PoolMemberInput{p.PoolID, p.Revision}, Source: "shared", Mode: "both", Until: &until, Strategy: "share", Members: []allowanceDemand{{manualAmount{m.ID, "30"}, ""}}}
	plan := func(input allowanceInput) allowanceConfirm {
		t.Helper()
		r, err := s.planAllowance(ctx, token, allowanceConfirm{Input: input}, false)
		if err != nil {
			t.Fatal("preview", err)
		}
		return allowanceConfirm{Input: input, ID: r.ID, Basis: r.Basis, Accept: true}
	}
	in.Source = "unassigned"
	if scenario != "unassigned" {
		if _, err = s.planAllowance(ctx, token, plan(in), true); !errors.Is(err, auth.ErrConflict) {
			t.Fatal("fully assigned", err)
		}
	}
	in.Source = "shared"
	if scenario == "overdraft" {
		in.Source = "overdraft"
	}
	if scenario == "unassigned" {
		in.Source = "unassigned"
		in.Members[0].Amount = "50"
	}
	if scenario == "concurrent" {
		in.Mode, in.Until, in.Members[0].Amount = "amount", nil, "80"
		empty := auth.Grants{Features: []string{}, AccountIDs: []string{}, ParticipantIDs: []string{}}
		admin, err := s.auth.CreateUser(ctx, token, auth.UserCreate{Username: "second-admin", Password: "SecondPassword123",
			Enabled: true, Role: "admin", CurrentPassword: "TestPassword123", Grants: empty})
		if err != nil {
			t.Fatal(err)
		}
		_, secondToken, err := s.auth.Login(ctx, admin.Username, "SecondPassword123", netip.MustParseAddr("127.0.0.1"))
		if err != nil {
			t.Fatal(err)
		}
		requests := map[string]allowanceConfirm{}
		for _, adminToken := range []string{token, secondToken} {
			quote, err := s.planAllowance(ctx, adminToken, allowanceConfirm{Input: in}, false)
			if err != nil || len(quote.Lines) != 1 || quote.Lines[0].Committed != "80" {
				t.Fatal("concurrent plan", err, quote.Capacity)
			}
			requests[adminToken] = allowanceConfirm{Input: in, ID: quote.ID, Basis: quote.Basis, Accept: true, Risk: true}
		}
		var wg sync.WaitGroup
		var accepted atomic.Int64
		for adminToken, req := range requests {
			wg.Go(func() {
				if _, err := s.planAllowance(ctx, adminToken, req, true); err == nil {
					accepted.Add(1)
				} else if !errors.Is(err, auth.ErrConflict) {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if accepted.Load() != 1 {
			t.Fatal(accepted.Load())
		}
		for range 4 {
			wg.Go(func() {
				if _, err := s.processAllowance(ctx); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		var committed string
		var ops int
		if err = db.QueryRow(ctx, `SELECT snapshot#>>'{lines,0,committed}',(SELECT count(*) FROM allowance_operations) FROM allowance_rounds`).Scan(&committed, &ops); err != nil || committed != "80" || ops != 1 {
			t.Fatal(committed, ops, err)
		}
		return
	}
	if scenario == "timed" || scenario == "stale" {
		in.Mode = "timed"
	}
	if transfer || scenario == "normal" || scenario == "short" || scenario == "excess" {
		amount, recipient := "100", donor.ID
		if !transfer {
			amount, recipient = "20", m.ID
			if scenario == "excess" {
				amount = "100"
			}
		}
		manual := ManualIssuanceInput{manualTerms: manualTerms{Mode: "advance", Source: "amount", Distribution: "each", Split: "single"}, Amount: amount, Pools: []manualPool{{in.Pool, []string{a.ID}}}, Members: []manualMember{{manualAmount: manualAmount{ID: recipient}}}}
		batch, err := s.PlanManualIssuance(ctx, token, manual)
		if err != nil {
			t.Fatal(err)
		}
		item, err := s.PreviewManualIssuance(ctx, token, ManualPreviewInput{RequestID: batch.Items[0].RequestID})
		if err != nil || item.State != "ready" {
			t.Fatal(err, item)
		}
		out, err := s.ApplyManualIssuance(ctx, token, ManualConfirmInput{RequestID: item.RequestID, Basis: item.Basis})
		if err != nil || out.State != "applied" {
			t.Fatal(err, out)
		}
		if transfer {
			in.Donor, in.Source, in.Members[0].Amount = donor.ID, "transfer", "100"
		}
		if scenario == "short" || scenario == "excess" {
			exec(t, db, `UPDATE weekly_wallet_issuances SET snapshot=jsonb_set(snapshot,'{contributions,0,gross}','"80"')`)
			if scenario == "excess" {
				change(fakesub2api.BrowserEvent{Kind: "spend", ActualCost: "92"})
				tx, err := db.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx)
				conf, err := s.config(ctx, tx, false)
				if err != nil {
					t.Fatal(err)
				}
				account, err := readManaged(ctx, tx, a.ID, conf, false)
				if err != nil {
					t.Fatal(err)
				}
				cutoff := s.monitoringNow().UTC()
				if err = queueWeeklyUsage(ctx, tx, conf, account, usageDayRange{start, cutoff}, cutoff, cutoff.Add(time.Hour), true, true, &cutoff); err != nil {
					t.Fatal(err)
				}
				if err = tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				for range 12 {
					collectUsageTestRound(t, s, ctx)
				}
			}
			checkCorrection(t, s, token, scenario, change)
			return
		}
	}
	request := plan(in)
	if transfer {
		if _, err = s.planAllowance(ctx, token, request, true); !errors.Is(err, auth.ErrInput) {
			t.Fatal("missing consent", err)
		}
		request.Transfer = true
	}
	r, err := s.planAllowance(ctx, token, request, true)
	if err != nil {
		t.Fatal("create", err)
	}
	if again, err := s.planAllowance(ctx, token, request, true); err != nil || again.ID != r.ID {
		t.Fatal("duplicate", err)
	}
	if _, err = s.ExitParticipant(ctx, token, m.ID, m.Revision, m.Name); !errors.Is(err, errParticipantExitBlocked) {
		t.Fatal("exit", err)
	}
	if _, err = s.SavePool(ctx, token, PoolUpdate{ID: p.PoolID, Revision: p.Revision, PoolInput: poolInput(c, []ManagedAccount{a}, []Participant{m}, []string{"100"})}); !errors.Is(err, errPoolChangeBlocked) {
		t.Fatal("pool", err)
	}
	tick := func() allowanceLine {
		t.Helper()
		exec(t, db, `UPDATE allowance_rounds SET next_check=now()-interval '10 seconds' WHERE next_check IS NOT NULL`)
		if worked, err := s.processAllowance(ctx); err != nil || !worked {
			t.Fatal("process", err)
		}
		if err = db.QueryRow(ctx, `SELECT snapshot FROM allowance_rounds WHERE id=$1`, r.ID).Scan(&r); err != nil {
			t.Fatal(err)
		}
		l := r.Lines[0]
		return l
	}
	if transfer {
		hidden.Store(true)
		tick()
		if l := tick(); l.State != "review" || donorBalance.Load() != 0 || len(l.Operations) != 1 {
			t.Fatal("transfer not held", l)
		}
		hidden.Store(false)
		tick()
		if scenario == "compensate" {
			receiverReads.Store(1)
			tick()
			tick()
			if l := tick(); l.State != "settled" || l.Issued != "0" || l.Returned != "100" || donorBalance.Load() != 100 {
				t.Fatal("failed receipt not compensated", l)
			}
			return
		}
		change(fakesub2api.BrowserEvent{Kind: "delay_balance_proof"})
		tick()
		if l := tick(); l.State != "review" || l.Transferred != "100" || len(l.Operations) != 2 {
			t.Fatal("issue not held", l)
		}
		change(fakesub2api.BrowserEvent{Kind: "release_balance_proof"})
		tick()
		if l := tick(); l.Issued != "100" {
			t.Fatal(l)
		}
		change(fakesub2api.BrowserEvent{Kind: "spend", ActualCost: "60"})
		if _, err = s.changeAllowance(ctx, token, allowanceAction{PoolMemberInput{r.ID, "1"}, nil}, true); err != nil {
			t.Fatal(err)
		}
		change(fakesub2api.BrowserEvent{Kind: "delay_balance_proof"})
		tick()
		for range 12 {
			collectUsageTestRound(t, s, ctx)
		}
		tick()
		if l := tick(); l.State != "review" || len(l.Operations) != 3 || l.Used != "60" {
			t.Fatal("recovery not held", l)
		}
		change(fakesub2api.BrowserEvent{Kind: "release_balance_proof"})
		tick()
		hidden.Store(true)
		tick()
		if l := tick(); l.State != "review" || len(l.Operations) != 4 || l.Recovered != "40" || donorBalance.Load() != 40 {
			t.Fatal("return not held", l)
		}
		hidden.Store(false)
		tick()
		if l := tick(); l.Returned != "40" || l.State != "settled" || len(l.Operations) != 4 || donorBalance.Load() != 40 {
			t.Fatal("wrong return", l)
		}
		return
	}
	if scenario == "timed" || scenario == "stale" {
		tick()
		tick()
		change(fakesub2api.BrowserEvent{Kind: "spend", ActualCost: "29"})
		if scenario == "stale" {
			cfg, err = s.GetMonitoringConfig(ctx, token)
			if err != nil {
				t.Fatal(err)
			}
			cfg.StaleAfterSeconds = 3600
			if _, err = s.UpdateMonitoringConfig(ctx, token, cfg); err != nil {
				t.Fatal(err)
			}
		}
		s.clock = func() time.Time { return now.Add(2 * time.Hour) }
		tick()
		for range 12 {
			collectUsageTestRound(t, s, ctx)
		}
		l := tick()
		if scenario == "stale" {
			if len(l.Operations) != 1 || l.State != "review" || l.Used != "29" {
				t.Fatal("stale automatic issue", l)
			}
			return
		}
		if l.Used != "29" || len(l.Operations) != 2 {
			t.Fatal("no refill", l)
		}
		s.clock = func() time.Time { return until }
		if l := tick(); !l.Closing || len(l.Operations) != 2 {
			t.Fatal("expired", l)
		}
		return
	}
	change(fakesub2api.BrowserEvent{Kind: "delay_balance_proof"})
	tick()
	if l := tick(); l.State != "review" || len(l.Operations) != 1 {
		t.Fatal("unknown", l)
	}
	change(fakesub2api.BrowserEvent{Kind: "release_balance_proof"})
	tick()
	if l := tick(); l.Issued != "30" || len(l.Operations) != 1 {
		t.Fatal("receipt", l)
	}
	if scenario == "normal" {
		view, err := s.WalletBreakdown(ctx, token, breakdownQuery{ParticipantID: m.ID, Limit: 10})
		if err != nil || len(view.Sources) != 1 || len(view.Sources[0].Temporary) != 1 || view.Sources[0].Temporary[0].Issued != "30" || view.Sources[0].Temporary[0].End == nil || view.Changes[0].Kind != "temporary_issue" {
			t.Fatal("temporary breakdown", view, err)
		}
	}
	until = until.Add(time.Hour)
	action := allowanceAction{PoolMemberInput{r.ID, r.Revision}, &until}
	if _, err = s.changeAllowance(ctx, token, action, false); err != nil {
		t.Fatal("renew", err)
	}
	action.Revision = "2"
	if _, err = s.changeAllowance(ctx, token, action, true); err != nil {
		t.Fatal("end", err)
	}
	if _, err = s.changeAllowance(ctx, token, action, false); !errors.Is(err, auth.ErrConflict) {
		t.Fatal("reopened", err)
	}
	// Consumption can continue upstream after an early stop while the collector is offline.
	spend := fakesub2api.BrowserEvent{Kind: "spend", ActualCost: "5"}
	if scenario == "normal" {
		spend.ActualCost = "25"
	}
	change(spend)
	change(fakesub2api.BrowserEvent{Kind: "freeze", FrozenBalance: 5})
	for range 3 {
		tick()
		for range 10 {
			collectUsageTestRound(t, s, ctx)
		}
	}
	if l := tick(); l.State != "review" || l.Recovered != "0" || l.Used != "5" {
		t.Fatal("freeze", l)
	}
	if scenario == "normal" {
		if _, err := s.processOperations(ctx); err != nil {
			t.Fatal(err)
		}
		if row := requireOperation(t, s, token, "open", "recovery_delayed"); row.Action != "round" || row.Round != r.ID || row.Member != m.ID || row.Account != a.ID {
			t.Fatal(row)
		}
	}
	change(fakesub2api.BrowserEvent{Kind: "freeze"})
	tick()
	if l := tick(); l.State != "settled" || l.Recovered != "25" || len(l.Operations) != 2 {
		t.Fatal("recovery", l)
	}
	if scenario == "normal" {
		if _, err := s.processOperations(ctx); err != nil {
			t.Fatal(err)
		}
		row := requireOperation(t, s, token, "resolved", "recovery_delayed")
		if row.Result != "recovered" || row.Steps[len(row.Steps)-1].Reference != r.ID {
			t.Fatal("missing verified round", row)
		}
	}
	l := r.Lines[0]
	if l.Unused != "0" || len(l.Debits) != 1 {
		t.Fatal("missing evidence", l)
	}
	if scenario == "overdraft" {
		history := func(paid, waived, remaining string) reconciliationEntry {
			t.Helper()
			page, err := s.Reconciliation(ctx, token, reconciliationQuery{WalletApplicationQuery: WalletApplicationQuery{Limit: 10, ParticipantID: m.ID}, PoolID: p.PoolID})
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range page.Entries {
				line := row.Lines[0]
				if line.Phase == "debt" {
					if line.Principal != "5" || line.Paid != paid || line.Handled != waived || line.Remaining != remaining || len(line.Findings) > 0 {
						t.Fatal("debt mismatch", line)
					}
					return row
				}
			}
			t.Fatal("missing overdraft", page)
			return reconciliationEntry{}
		}
		history("0", "0", "5")
		next := start.Add(nativeWeek + time.Hour)
		s.clock = func() time.Time { return next.Add(time.Minute) }
		change(fakesub2api.BrowserEvent{Kind: "observe", At: next, ResetAt: start.Add(2 * nativeWeek), UsedPercent: 8})
		collectObservation(t, s, db, token, c, a)
		issue := func(amount, want string) {
			t.Helper()
			input := ManualIssuanceInput{manualTerms: manualTerms{Mode: "advance", Source: "amount", Distribution: "each", Split: "single"}, Amount: amount,
				Pools: []manualPool{{in.Pool, []string{a.ID}}}, Members: []manualMember{{manualAmount: manualAmount{ID: m.ID}}}}
			batch, err := s.PlanManualIssuance(ctx, token, input)
			if err != nil {
				t.Fatal("plan", err)
			}
			item, err := s.PreviewManualIssuance(ctx, token, ManualPreviewInput{RequestID: batch.Items[0].RequestID})
			if err != nil || item.State != "ready" || item.Issuance.Amount != want || len(item.Issuance.Contributions[0].Offsets) != 1 {
				t.Fatal("offset preview", err, item)
			}
			out, err := s.ApplyManualIssuance(ctx, token, ManualConfirmInput{RequestID: item.RequestID, Basis: item.Basis})
			if err != nil || out.State != "applied" {
				t.Fatal("offset", err, out)
			}
		}
		issue("3", "0")
		row := history("3", "0", "2")
		proof, err := s.previewCorrection(ctx, token, correctionInput{row.ID, row.Lines[0].Origin, "1", "减免部分欠额"})
		if err != nil || proof.Kind != "waive" || proof.Limit != "2" {
			t.Fatal("waiver preview", err, proof)
		}
		receipt, err := s.applyCorrection(ctx, token, correctionConfirm{proof.correctionInput, proof.ID, proof.Basis, false})
		if err != nil || receipt.State != "applied" || receipt.Application != "" {
			t.Fatal("waiver", err, receipt)
		}
		s, err = New(db, auth.New(db), bytes.Repeat([]byte{7}, 32), true)
		if err != nil {
			t.Fatal(err)
		}
		s.clock = func() time.Time { return next.Add(time.Minute * 2) }
		history("3", "1", "1")
		issue("7", "6")
		history("4", "1", "0")
		history("4", "1", "0")
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		conf, err := s.config(ctx, tx, false)
		if err != nil {
			t.Fatal(err)
		}
		kind, key, err := s.decrypt(conf)
		if err != nil {
			t.Fatal(err)
		}
		rows, scan := s.nativeLedger(ctx, conf, kind, key, "21")
		values := map[string]int{}
		for _, v := range rows {
			values[v.value]++
		}
		if scan.Limit != "" || len(rows) != 3 || values["30"] != 1 || values["-25"] != 1 || values["6"] != 1 {
			t.Fatal("unexpected native movements", values, scan)
		}
		return
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	fact := l.Debits[0]
	uses := []weeklyWalletUse{{ID: fact.ID, At: fact.At, Cost: string(spend.ActualCost)}}
	ready, err := excludeAllowanceDebits(ctx, tx, l.Binding, l.weeklyWalletAccountKey, uses)
	if err != nil || !ready || scenario == "normal" && uses[0].Cost != "20" || scenario != "normal" && uses[0].Cost != "0" {
		t.Fatal("weekly double charge", uses, err)
	}
}
