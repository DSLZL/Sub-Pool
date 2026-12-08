package connection

import (
	"encoding/json"
	"testing"
	"time"
)

func TestWeeklyIssuanceWaitingStatePriority(t *testing.T) {
	for _, example := range []struct{ lower, higher, state string }{
		{"", "account_unavailable", "waiting_estimate"},
		{"account_unavailable", "waiting_actual_cost", "waiting_actual_cost"},
		{"waiting_actual_cost", "usage_unavailable", "waiting_evidence"},
		{"waiting_actual_cost", "usage_conflict", "waiting_evidence"},
		{"usage_conflict", "amount_precision_unverified", "amount_precision_unverified"},
		{"amount_precision_unverified", "legacy_credit_unverified", "legacy_credit_unverified"},
		{"legacy_credit_unverified", "cycle_conflict", "cycle_conflict"},
	} {
		low := weeklyIssuanceIssue{weeklyWalletGroupIssue: weeklyWalletGroupIssue{Reason: example.lower}}
		high := weeklyIssuanceIssue{weeklyWalletGroupIssue: weeklyWalletGroupIssue{Reason: example.higher}}
		if forward, reverse := weeklyIssuanceWaitingState([]weeklyIssuanceIssue{low, high}), weeklyIssuanceWaitingState([]weeklyIssuanceIssue{high, low}); forward != example.state || reverse != example.state {
			t.Fatalf("priority for %q and %q: got %q / %q, want %q", example.lower, example.higher, forward, reverse, example.state)
		}
	}
}

func TestWeeklyIssuanceKeepsHistoricalDebtAndCredit(t *testing.T) {
	start := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	key := weeklyWalletAccountKey{"pool", "account"}
	cycle := weeklyWalletCycle{weeklyWalletAccountKey: key, Start: start, End: start.Add(nativeWeek)}
	next := weeklyWalletCycle{weeklyWalletAccountKey: key, Start: cycle.End, End: cycle.End.Add(nativeWeek)}
	advance := weeklyIssuancePosition{
		weeklyIssuanceContribution: weeklyIssuanceContribution{weeklyWalletCycle: cycle, Phase: "advance", Gross: "50", Amount: "50"},
		origin:                     "issuance:1:0",
	}
	var old weeklyIssuanceContribution
	if err := json.Unmarshal([]byte(`{"phase":"settlement","gross":"30","prior_issued":"50","amount":"0","debt":"20","tail":"0","offsets":[]}`), &old); err != nil {
		t.Fatal(err)
	}
	old.weeklyWalletCycle = cycle
	if old.AdvanceSurplus != "" || old.Debt != "20" {
		t.Fatalf("legacy settlement acquired new surplus semantics: %+v", old)
	}
	book := weeklyIssuanceBook{advance, {weeklyIssuanceContribution: old, origin: "issuance:2:0"}}
	prepay := weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{{weeklyWalletCycle: next, Phase: "advance", Gross: "50"}}}
	if issues := book.apply(&prepay); len(issues) != 0 || prepay.Amount != "30" || len(prepay.Contributions[0].Offsets) != 1 ||
		prepay.Contributions[0].Offsets[0].Origin != "issuance:2:0" || prepay.Contributions[0].Offsets[0].Amount != "20" {
		t.Fatalf("expected a single 20 offset and credit 30: %+v %v", prepay, issues)
	}
	book = append(book, weeklyIssuancePosition{weeklyIssuanceContribution: prepay.Contributions[0], origin: "issuance:3:0"})
	following := weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{{weeklyWalletCycle: next, Phase: "settlement", Gross: "50"}}}
	if issues := book.apply(&following); len(issues) != 0 || following.Amount != "0" || following.Contributions[0].Debt != "0" ||
		len(following.Contributions[0].Offsets) != 0 {
		t.Fatalf("previously spent offset was counted again: %+v %v", following, issues)
	}

	baseline, oldTarget := "30", "50"
	p := Participant{Binding: ParticipantBinding{SourceID: "source", UpstreamUserID: "21"}}
	request := WalletApplicationSnapshot{Unit: "native_wallet", State: "pending", Details: &WalletApplicationDetails{
		Input:          walletApplicationReceiptInput{WalletApplicationInput: WalletApplicationInput{WalletExpected: WalletExpected{SourceID: p.Binding.SourceID}, NativeDelta: "20"}},
		UpstreamUserID: p.Binding.UpstreamUserID, NativeAdjustment: &nativeWalletAdjustment{BalanceBefore: &baseline},
	}}
	original, _ := json.Marshal(request)
	request.State, request.DispatchState = "applied", "confirmed"
	request.Details.NativeAdjustment.BalanceAfter, request.Details.NativeAdjustment.LedgerID = &oldTarget, "1"
	result, _ := json.Marshal(request)
	credited, ledgerID, proven := legacyWeeklyCredit(original, result, p)
	advance.Amount, advance.origin = credited, "legacy:single:1"
	remaining := weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{{weeklyWalletCycle: cycle, Phase: "settlement", Gross: "100"}}}
	if issues := (weeklyIssuanceBook{advance}).apply(&remaining); !proven || credited != "20" || ledgerID != "1" || remaining.Amount != "80" || len(issues) != 0 {
		t.Fatalf("expected credit 80 based on old native credit 20: %+v %v", remaining, issues)
	}
	request.Details.Input.NativeDelta = "-20"
	mismatched, _ := json.Marshal(request)
	if _, _, ok := legacyWeeklyCredit(original, mismatched, p); ok {
		t.Fatal("accepted a mismatched adjustment as legacy proof")
	}
}

func TestWeeklyIssuanceRecordsConfirmedAdvanceSurplus(t *testing.T) {
	start := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	cycle := weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{"pool", "account"}, Start: start, End: start.Add(nativeWeek)}
	confirmed := start.Add(time.Hour)
	advance := weeklyIssuancePosition{
		weeklyIssuanceContribution: weeklyIssuanceContribution{weeklyWalletCycle: cycle, Phase: "advance", Gross: "120", Amount: "120", bindingID: "1"},
		origin:                     "issuance:1:0", confirmedAt: &confirmed, ledgerID: "42",
	}
	for _, tc := range []struct {
		name, binding, account, wantAmount, wantSurplus string
		unverified                                      bool
	}{
		{"same cycle and binding", "1", "account", "0", "20", false},
		{"different binding", "2", "account", "0", "", false},
		{"different account", "1", "other", "100", "", false},
		{"unverified credit", "1", "account", "0", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			term := weeklyIssuanceContribution{weeklyWalletCycle: cycle, Phase: "settlement", Gross: "100", bindingID: tc.binding}
			term.AccountID = tc.account
			plan := weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{term}}
			credit := advance
			credit.ambiguous = tc.unverified
			issues := (weeklyIssuanceBook{credit}).apply(&plan)
			item := plan.Contributions[0]
			if len(issues) != 0 || plan.Amount != tc.wantAmount || item.AdvanceSurplus != tc.wantSurplus || item.Debt != "0" ||
				tc.wantSurplus != "" && item.Advance != advance.origin {
				t.Fatalf("wrong settlement terms: %+v, issues=%v", item, issues)
			}
		})
	}
}

func TestWeeklyIssuancePrecisionLeavesTheTail(t *testing.T) {
	plan := weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{
		{weeklyWalletCycle: weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{"pool", "a"}}, Gross: "0.009"},
		{weeklyWalletCycle: weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{"pool", "b"}}, Gross: "0.009"},
		{weeklyWalletCycle: weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{"pool", "c"}}, Gross: "68.33333333"},
		{weeklyWalletCycle: weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{"pool", "d"}}, Gross: "1000000000000.001"},
	}}
	issues := (weeklyIssuanceBook{}).apply(&plan)
	if plan.Amount != "68.33" || len(plan.Contributions) != 3 || plan.Contributions[0].Amount != "0" ||
		plan.Contributions[0].Tail != "0.009" || plan.Contributions[1].Amount != "0" || plan.Contributions[2].Tail != "0.00333333" ||
		len(issues) != 1 || issues[0].AccountID != "d" {
		t.Fatalf("incorrect issuance precision boundary: %+v %v", plan, issues)
	}
}

func TestWeeklyIssuanceDeductsUncoveredSettlementUsage(t *testing.T) {
	start := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	key := weeklyWalletAccountKey{"pool", "account"}
	cycle := weeklyWalletCycle{weeklyWalletAccountKey: key, Start: start, End: start.Add(nativeWeek)}
	posted, confirmed := start.Add(time.Hour), start.Add(2*time.Hour)
	for _, tc := range []struct {
		name, advance, before, after, historical, want, covered, surplus, tail string
	}{
		{"no prepay", "", "20", "0", "", "80", "0", "", "0"},
		{"covered by prepay", "50", "0", "20", "", "50", "20", "", "0"},
		{"before and after prepay", "50", "20", "10", "", "30", "10", "", "0"},
		{"use exceeds the confirmed prepay", "50", "0", "70", "", "30", "50", "", "0"},
		{"no new credit or historical debt", "50", "60", "15", "", "0", "15", "", "0"},
		{"historical offset and tail", "", "20.005", "0", "5", "74.99", "0", "", "0.005"},
		{"confirmed advance exceeds gross", "110", "20", "0", "", "0", "0", "10", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var book weeklyIssuanceBook
			if tc.advance != "" {
				book = append(book, weeklyIssuancePosition{
					weeklyIssuanceContribution: weeklyIssuanceContribution{weeklyWalletCycle: cycle, Phase: "advance", Amount: tc.advance},
					origin:                     "issuance:1:0", recordedAt: posted, confirmedAt: &confirmed, ledgerID: "42",
				})
			}
			if tc.historical != "" {
				past := weeklyWalletCycle{weeklyWalletAccountKey: key, Start: start.Add(-nativeWeek), End: start}
				book = append(book, weeklyIssuancePosition{
					weeklyIssuanceContribution: weeklyIssuanceContribution{weeklyWalletCycle: past, Phase: "settlement", Debt: tc.historical},
					origin:                     "issuance:2:0",
				})
			}
			spent := weeklyWalletAmount(tc.before)
			spent.Add(spent, weeklyWalletAmount(tc.after))
			usage := &weeklySettlementUsage{Spent: usageDecimal(spent), AdvanceSpent: "0", uses: []weeklyWalletUse{
				{"1", key, start, tc.before}, {"2", key, confirmed.Add(time.Second), tc.after},
			}}
			plan := weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{{
				weeklyWalletCycle: cycle, Phase: "settlement", Gross: "100", settlementUsage: usage,
			}}}
			issues := book.apply(&plan)
			if len(issues) != 0 || len(plan.Contributions) != 1 {
				t.Fatalf("settlement not ready: %+v, %+v", plan, issues)
			}
			item := plan.Contributions[0]
			if plan.Amount != tc.want || usage.AdvanceSpent != tc.covered || item.AdvanceSurplus != tc.surplus || item.Debt != "0" || item.Tail != tc.tail {
				t.Fatalf("got amount %s, prepay coverage %s, surplus %s, debt %s, tail %s", plan.Amount, usage.AdvanceSpent, item.AdvanceSurplus, item.Debt, item.Tail)
			}
		})
	}
}
