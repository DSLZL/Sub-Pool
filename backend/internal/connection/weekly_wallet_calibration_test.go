package connection

import (
	"context"
	"math/big"
	"testing"
	"time"
)

func TestWeeklyWalletCalibratesConfirmedAdvanceSurplus(t *testing.T) {
	f := newWalletFixture(t, false)
	ctx := context.Background()
	managed := passiveManaged(t, f.s, f.token, f.c, 8)
	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	config, err := f.s.config(ctx, tx, false)
	if err != nil {
		t.Fatal(err)
	}
	account, err := readManaged(ctx, tx, managed.ID, config, false)
	if err != nil {
		t.Fatal(err)
	}
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -2)
	posted, cutoff := day.Add(time.Hour), day.Add(8*time.Hour)
	confirmed := posted.Add(time.Minute)
	key := weeklyWalletAccountKey{"pool", account.ID}
	cycle := weeklyWalletCycle{weeklyWalletAccountKey: key, Start: day, End: day.Add(nativeWeek)}
	cost, user := "80", f.p.Binding.UpstreamUserID
	fact := UsageFact{ID: "1", CreatedAt: posted.Add(time.Hour), UserID: &user, Model: "gpt-5",
		BillingCandidate: "wallet", Metrics: map[string]*string{"actual_cost": &cost}}
	job := usageDayJob{day: day}
	checkpoint := usageDayCheckpoint{Version: 1, Coverage: []usageDayRange{{Start: day, End: cutoff}}, Stored: 1}
	if err := saveUsageDayCapture(ctx, tx, &job, account, config,
		usageDayBatch{checkpoint: checkpoint, facts: []UsageFact{fact}, state: "complete"}, cutoff, cutoff); err != nil {
		t.Fatal(err)
	}
	exec(t, tx, `INSERT INTO usage_day_jobs(source_id,account_id,day,connection_revision,fingerprint,scheduled,state,published_capture_id,checkpoint)
		VALUES($1,$2,$3,$4,$5,true,'complete',$6,$7)`, account.SourceID, account.ID, day, config.Revision, account.fingerprint, job.workCapture, checkpoint)

	env := weeklyWalletGroupEnvironment{config: config, member: f.p}
	for _, tc := range []struct {
		name, spent, balance, frozen, recovered, want string
		includeSurplus, missingProof                  bool
	}{
		{"60 spent", "60", "60", "0", "0", "20", true, false},
		{"100 spent", "100", "20", "0", "0", "20", true, false},
		{"115 spent", "115", "5", "0", "0", "5", true, false},
		{"120 spent", "120", "0", "0", "0", "0", true, false},
		{"confirmed unused surplus", "80", "40", "0", "0", "20", true, false},
		{"outside funds stay in wallet", "80", "440", "0", "0", "20", true, false},
		{"freeze leaves five available", "80", "40", "15", "0", "5", true, false},
		{"already recovered part", "80", "35", "0", "5", "15", true, false},
		{"no current recovery candidate", "80", "40", "0", "0", "0", false, false},
		{"unverified usage", "80", "440", "0", "0", "0", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec(t, tx, `UPDATE usage_capture_facts SET fact=jsonb_set(fact,'{metrics,actual_cost}',to_jsonb($2::text)) WHERE capture_id=$1`, job.workCapture, tc.spent)
			credit := weeklyIssuancePosition{
				weeklyIssuanceContribution: weeklyIssuanceContribution{weeklyWalletCycle: cycle, bindingID: f.p.Binding.ID, Phase: "advance", Amount: "120"},
				origin:                     "issuance:1:0", ledgerID: "42", recordedAt: posted, confirmedAt: &confirmed,
				recovered: weeklyWalletAmount(tc.recovered),
			}
			cal := &weeklyCalibration{
				scope:    weeklyCalibrationScope{Active: []weeklyWalletCycle{cycle}},
				accounts: map[weeklyWalletAccountKey]storedAccount{key: account},
				book:     weeklyIssuanceBook{credit},
			}
			if tc.includeSurplus {
				basisCutoff := cutoff
				if tc.missingProof {
					basisCutoff = cutoff.Add(time.Minute)
				}
				cal.surpluses = map[string]weeklyAdvanceSurplus{credit.origin: {amount: "20", cutoff: basisCutoff}}
			}
			proof, err := cal.readProtection(ctx, tx, env, cutoff.Add(2*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			plan := weeklyIssuancePlan{Amount: "0", Balance: &tc.balance, Frozen: &tc.frozen}
			if !plan.applyReclaim(cal, proof, nil) || proof.Amount != tc.want ||
				tc.want != "0" && (len(proof.Recoveries) != 1 || proof.Recoveries[0].Origin != credit.origin || len(proof.Credits[0].Captures) != 1) {
				t.Fatalf("recovery plan: %+v proof: %+v", plan, proof)
			}
		})
	}
}

func TestWeeklyWalletSharedRecovery(t *testing.T) {
	f := newWalletFixture(t, false)
	ctx := context.Background()
	a := passiveManaged(t, f.s, f.token, f.c, 8)
	b := passiveManaged(t, f.s, f.token, f.c, 9)
	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	c, err := f.s.config(ctx, tx, false)
	if err != nil {
		t.Fatal(err)
	}
	env := weeklyWalletGroupEnvironment{config: c, member: f.p}
	end := time.Now().UTC().Truncate(24 * time.Hour)
	day := end.Add(-24 * time.Hour)
	cal := weeklyCalibration{accounts: make(map[weeklyWalletAccountKey]storedAccount)}
	for i, key := range []weeklyWalletAccountKey{{"A", a.ID}, {"B", b.ID}} {
		account, err := readManaged(ctx, tx, key.AccountID, c, false)
		if err != nil {
			t.Fatal(err)
		}
		job := usageDayJob{day: day}
		checkpoint := usageDayCheckpoint{Version: 1, Coverage: []usageDayRange{usageCalendarDay(day)}}
		if err := saveUsageDayCapture(ctx, tx, &job, account, c, usageDayBatch{checkpoint: checkpoint, state: "complete"}, end, end); err != nil {
			t.Fatal(err)
		}
		exec(t, tx, `INSERT INTO usage_day_jobs(source_id,account_id,day,connection_revision,fingerprint,scheduled,state,published_capture_id,checkpoint)
 VALUES($1,$2,$3,$4,$5,true,'complete',$6,$7)`, account.SourceID, account.ID, day, c.Revision, account.fingerprint, job.workCapture, checkpoint)
		cycle := weeklyWalletCycle{weeklyWalletAccountKey: key, Start: end.Add(-nativeWeek), End: end}
		cal.book = append(cal.book, weeklyIssuancePosition{
			weeklyIssuanceContribution: weeklyIssuanceContribution{weeklyWalletCycle: cycle, bindingID: f.p.Binding.ID, Amount: "30"},
			origin:                     "issuance:" + []string{"1", "2"}[i] + ":0", ledgerID: []string{"11", "12"}[i], recordedAt: day, confirmedAt: &day,
		})
		cal.accounts[key] = account
	}
	for _, tc := range []struct {
		name, balance, second, protected, recover, target string
		both, ambiguous                                   bool
		binding                                           string
	}{
		{"B disabled, external 20", "100", "50", "50", "30", "70", false, false, f.p.Binding.ID},
		{"B cannot fund A", "55", "50", "50", "5", "50", false, false, f.p.Binding.ID},
		{"one shared cap", "35", "30", "0", "35", "0", true, false, f.p.Binding.ID},
		{"unknown legacy credit", "100", "50", "0", "0", "100", false, true, f.p.Binding.ID},
		{"previous binding", "100", "50", "50", "30", "70", true, false, "old"},
		{"missing binding", "100", "50", "0", "0", "100", true, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cal.book[1].Amount, cal.book[1].ambiguous, cal.book[1].bindingID = tc.second, tc.ambiguous, tc.binding
			cal.scope.Expired = []weeklyWalletCycle{cal.book[0].weeklyWalletCycle}
			if tc.both {
				cal.scope.Expired = append(cal.scope.Expired, cal.book[1].weeklyWalletCycle)
			}
			proof, err := cal.readProtection(ctx, tx, env, end)
			if err != nil {
				t.Fatal(err)
			}
			frozen := "0"
			plan := weeklyIssuancePlan{Amount: "0", Balance: &tc.balance, Frozen: &frozen}
			if !plan.applyReclaim(&cal, proof, nil) || proof.Protected != tc.protected || proof.Amount != tc.recover ||
				plan.Target != tc.target || proof.Unverified != (tc.ambiguous || tc.binding == "") {
				t.Fatalf("shared wallet: %+v, target %s", proof, plan.Target)
			}
			shared := tc.both && tc.binding == f.p.Binding.ID
			if shared && (len(proof.Recoveries) != 2 || proof.Recoveries[0].Amount != "30" || proof.Recoveries[1].Amount != "5") {
				t.Fatalf("shared limit reused: %+v", proof.Recoveries)
			}
			for _, recovery := range proof.Recoveries {
				if !shared && recovery.Cycle.PoolID != "A" {
					t.Fatalf("debited disabled pool: %+v", recovery)
				}
			}
		})
	}
}

func TestWeeklyWalletPositiveNetStillRequiresRecoveryConsent(t *testing.T) {
	f := newWalletFixture(t, false)
	ctx := context.Background()
	tx, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	balance, frozen := "55", "0"
	plan := weeklyIssuancePlan{Amount: "50", Balance: &balance, Frozen: &frozen}
	proof := weeklyIssuanceReclaim{Protected: "25", Credits: []weeklyReclaimCredit{{Origin: "issuance:1:0", Limit: "30"}}}
	if !plan.applyReclaim(&weeklyCalibration{}, &proof, nil) || plan.Delta != "20" {
		t.Fatal("expected a net credit with a recovery")
	}
	manual := &weeklyWalletManual{basis: "preview", recoveries: proof.Recoveries}
	verify := func(want string) {
		t.Helper()
		cap, err := f.s.weeklyReclaimCap(ctx, tx, f.p, manual, &plan, &proof)
		if want == "" {
			if err != weeklyIssuanceBlock("BASIS_CHANGED") {
				t.Fatal("unconfirmed debit was accepted", err)
			}
		} else if err != nil || cap == nil || usageDecimal(cap) != want {
			t.Fatal("wrong recovery cap", cap, err)
		}
	}
	verify("")
	manual.reclaimConfirmation, err = f.s.sealWeeklyReclaim(f.p.Binding.SourceID, manual.basis, &plan, "0", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	verify("30")
	proof.Protected = "26"
	verify("")
	proof.Protected = "25"
	manual = &weeklyWalletManual{forced: &manualWork{row: ManualIssuanceItem{Issuance: &plan}}}
	verify("")
	manual.reclaimConfirmation = "31"
	verify("")
	manual.reclaimConfirmation = "30"
	verify("30")
	changed := "56"
	copyPlan := plan
	copyPlan.Balance = &changed
	if _, err = f.s.weeklyReclaimCap(ctx, tx, f.p, manual, &copyPlan, &proof); err != weeklyIssuanceBlock("BASIS_CHANGED") {
		t.Fatal("balance changed after separate confirmation", err)
	}
}

func TestWeeklyWalletCalibrationAmounts(t *testing.T) {
	cases := []struct {
		name, balance, frozen, protected, issue, limit, reclaim, delta, target string
	}{
		{"old balance", "141.16", "0", "0", "126.26", "0", "0", "126.26", "267.42"},
		{"formal settlement", "141.16", "0", "40", "126.26", "200", "101.16", "25.1", "166.26"},
		{"overdrawn", "-5", "0", "0", "126.26", "50", "0", "126.26", "121.26"},
		{"late usage", "30", "0", "40", "0", "50", "0", "0", "30"},
		{"expiry cap", "435.61", "0", "0", "0", "35.61", "35.61", "-35.61", "400"},
		{"frozen", "50", "20", "0", "10", "50", "30", "-20", "10"},
		{"overlapping windows", "80", "0", "30", "0", "50", "50", "-50", "30"},
		{"unknown usage", "80", "0", "40", "0", "0", "0", "0", "80"},
		{"unspent overadvance returned with grant", "50", "0", "0", "50", "50", "50", "0", "50"},
		{"rounding leaves a positive tail", "10.239", "0", "0", "0", "10.239", "10.23", "-10.23", "0.009"},
	}
	for _, row := range cases {
		t.Run(row.name, func(t *testing.T) {
			plan := weeklyIssuancePlan{Balance: &row.balance, Frozen: &row.frozen, Amount: row.issue}
			reclaim := &weeklyIssuanceReclaim{Protected: row.protected, Credits: []weeklyReclaimCredit{{Limit: row.limit}}}
			if !plan.applyReclaim(&weeklyCalibration{}, reclaim, nil) ||
				reclaim.Amount != row.reclaim || plan.Delta != row.delta || plan.Target != row.target {
				t.Fatalf("reclaim=%s delta=%s target=%s", reclaim.Amount, plan.Delta, plan.Target)
			}
		})
	}
}

func TestWeeklyWalletCalibrationSettlesOveradvance(t *testing.T) {
	for _, row := range []struct{ remaining, issue, repay string }{
		{"50", "50", "20"}, {"10", "40", "10"}, {"0", "30", "0"},
	} {
		t.Run(row.remaining, func(t *testing.T) {
			start := time.Unix(0, 0)
			old := weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{"pool", "account"}, Start: start, End: start.Add(nativeWeek)}
			newCycle := weeklyWalletCycle{weeklyWalletAccountKey: old.weeklyWalletAccountKey, Start: old.End, End: old.End.Add(nativeWeek)}
			book := weeklyIssuanceBook{{origin: "old", weeklyIssuanceContribution: weeklyIssuanceContribution{
				weeklyWalletCycle: old, Phase: "settlement", Debt: "20", Amount: "0",
			}}}
			unused := minWeeklyAmount(weeklyWalletAmount(row.remaining), weeklyWalletAmount("20"))
			cal := &weeklyCalibration{}
			if unused.Sign() > 0 {
				book[0].heldDebt = unused
				cal.repayable = []weeklyIssuanceOffset{{Origin: "old", Cycle: old, Amount: usageDecimal(unused)}}
			}
			zero := "0"
			plan := weeklyIssuancePlan{Balance: &row.remaining, Frozen: &zero, Contributions: []weeklyIssuanceContribution{
				{weeklyWalletCycle: newCycle, Phase: "advance", Gross: "50"},
			}}
			if issues := book.apply(&plan); len(issues) != 0 || plan.Amount != row.issue {
				t.Fatalf("wrong next grant: %+v %v", plan, issues)
			}
			reclaim := &weeklyIssuanceReclaim{Protected: "0", Credits: []weeklyReclaimCredit{{
				Origin: "credit", Cycle: old, Limit: row.remaining,
			}}}
			if !plan.applyReclaim(cal, reclaim, nil) {
				t.Fatal("invalid net adjustment")
			}
			paid := "0"
			if len(reclaim.Repayments) != 0 {
				paid = reclaim.Repayments[0].Amount
			}
			if paid != row.repay || plan.Target != row.issue {
				t.Fatalf("wrong repayment or target: %s %s", paid, plan.Target)
			}
			if row.remaining == "50" && (plan.Delta != "0" || len(reclaim.Recoveries) != 1 ||
				reclaim.Recoveries[0].Origin != "credit" || reclaim.Recoveries[0].Amount != "50") {
				t.Fatalf("zero-net operation lost the recovery breakdown: %+v", reclaim)
			}
		})
	}
}

func TestWeeklyCreditUseRespectsReceiptOrder(t *testing.T) {
	first := time.Unix(100, 0)
	confirmed := first.Add(time.Second)
	credit := weeklyIssuancePosition{weeklyIssuanceContribution: weeklyIssuanceContribution{Amount: "50"},
		recordedAt: first, confirmedAt: &confirmed}
	uses := []weeklyWalletUse{
		{ID: "early", At: first.Add(-time.Second), Cost: "25"},
		{ID: "uncertain", At: first, Cost: "10"},
		{ID: "known", At: confirmed.Add(time.Second), Cost: "15"},
		{ID: "known", At: confirmed.Add(time.Second), Cost: "15"},
	}
	remaining := make(map[string]*big.Rat)
	spent, ordered := allocateWeeklyCreditUses([]weeklyIssuancePosition{credit}, uses, remaining)
	if ordered || usageDecimal(&spent[0]) != "15" {
		t.Fatalf("receipt order or duplicate usage lost: %v %v", ordered, spent)
	}
	credit.PoolID = "other-pool"
	spent, ordered = allocateWeeklyCreditUses([]weeklyIssuancePosition{credit}, uses[2:], remaining)
	if !ordered || spent[0].Sign() != 0 {
		t.Fatal("second pool reused a wallet expense")
	}
}
