package connection

import (
	"testing"
	"time"
)

func TestWeeklyWalletCycleResolutionKeepsPriorPhase(t *testing.T) {
	key := weeklyWalletAccountKey{"pool", "account"}
	oldEnd := time.Date(2026, 12, 9, 18, 18, 0, 0, time.UTC)
	newEnd := time.Date(2026, 12, 10, 15, 27, 31, 0, time.UTC)
	old := weeklyWalletCycle{weeklyWalletAccountKey: key, Start: oldEnd.Add(-nativeWeek), End: oldEnd}
	next := weeklyWalletCycle{weeklyWalletAccountKey: key, Start: newEnd.Add(-nativeWeek), End: newEnd}
	book := weeklyIssuanceBook{{weeklyIssuanceContribution: weeklyIssuanceContribution{weeklyWalletCycle: old, Phase: "advance", Amount: "315.67"}}}
	observed := next.Start.Add(time.Hour)
	if _, ok := selectWeeklyWalletCycle(next, observed, &book[0], nil); ok {
		t.Fatal("overlap resolved without a decision")
	}
	for _, decision := range []string{"same_cycle", "new_cycle"} {
		t.Run(decision, func(t *testing.T) {
			history := append(weeklyIssuanceBook(nil), book...)
			anchor := oldEnd
			if decision == "new_cycle" {
				anchor = newEnd
			}
			resolutions := []weeklyWalletCycleResolution{{previous: old, current: next, anchor: anchor, decision: decision, basis: "decision"}}
			applyWeeklyCycleResolutions(history, key, resolutions)
			current, ok := selectWeeklyWalletCycle(next, observed, &history[0], resolutions)
			if !ok || !current.End.Equal(newEnd) || !current.phaseEnd().Equal(anchor) || current.Resolution != "decision" {
				t.Fatalf("wrong current cycle: %+v", current)
			}
			if decision == "same_cycle" && !history[0].End.After(oldEnd) ||
				decision == "new_cycle" && !history[0].End.Equal(next.Start) || !history[0].phaseEnd().Equal(oldEnd) {
				t.Fatalf("changed effective dates or historical key incorrectly: %+v", history[0])
			}
			plan := &weeklyIssuancePlan{Contributions: []weeklyIssuanceContribution{{weeklyWalletCycle: current, Phase: "settlement", Gross: "681.37"}}}
			history.apply(plan)
			expected := map[string]string{"same_cycle": "365.7", "new_cycle": "681.37"}[decision]
			if plan.Amount != expected {
				t.Fatalf("settlement was %s, want %s", plan.Amount, expected)
			}
			if decision == "same_cycle" {
				if _, accepted := selectWeeklyWalletCycle(next, observed, &history[0], nil); accepted {
					t.Fatal("accepted a resolution outside its verified identity")
				}
			}
		})
	}
}

func TestWeeklyWalletCycleResolutionIdentity(t *testing.T) {
	var account storedAccount
	account.SourceID, account.UpstreamID, account.fingerprint = "source", "8", []byte{1}
	view := &NativeWeeklyCurrent{management: "observations"}
	before := walletCycleIdentity(account, view)
	for _, change := range []func(*storedAccount, *NativeWeeklyCurrent){
		func(a *storedAccount, _ *NativeWeeklyCurrent) { a.SourceID = "new-source" },
		func(a *storedAccount, _ *NativeWeeklyCurrent) { a.UpstreamID = "9" },
		func(a *storedAccount, _ *NativeWeeklyCurrent) { a.fingerprint = []byte{2} },
		func(_ *storedAccount, v *NativeWeeklyCurrent) { v.management = "new-observations" },
	} {
		a, v := account, *view
		change(&a, &v)
		if walletCycleIdentity(a, &v) == before {
			t.Fatal("previous review still addresses changed evidence identity")
		}
	}
}
