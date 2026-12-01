package connection

import (
	"testing"
	"time"
)

func TestWeeklyWalletCalibrationAmounts(t *testing.T) {
	cases := []struct {
		name, balance, frozen, protected, issue, reclaim, delta, target string
	}{
		{"old balance", "141.16", "0", "0", "126.26", "141.16", "-14.9", "126.26"},
		{"formal settlement", "141.16", "0", "40", "126.26", "101.16", "25.1", "166.26"},
		{"overdrawn", "-5", "0", "0", "126.26", "0", "126.26", "121.26"},
		{"late usage", "30", "0", "40", "0", "0", "0", "30"},
		{"reclaim only", "50", "0", "0", "0", "50", "-50", "0"},
		{"frozen", "50", "20", "0", "10", "30", "-20", "10"},
		{"overlapping windows", "80", "0", "30", "0", "50", "-50", "30"},
		{"unknown usage", "80", "0", "40", "0", "40", "-40", "40"},
		{"usage before first issue", "100", "0", "60", "20", "40", "-20", "80"},
		{"unspent overadvance returned with grant", "50", "0", "0", "50", "50", "0", "50"},
		{"rounding leaves a positive tail", "10.239", "0", "0", "0", "10.23", "-10.23", "0.009"},
	}
	for _, row := range cases {
		t.Run(row.name, func(t *testing.T) {
			plan := weeklyIssuancePlan{Balance: &row.balance, Frozen: &row.frozen, Amount: row.issue}
			reclaim := &weeklyIssuanceReclaim{Protected: row.protected}
			if !plan.applyReclaim(&weeklyCalibration{}, reclaim, nil) ||
				reclaim.Amount != row.reclaim || plan.Delta != row.delta || plan.Target != row.target {
				t.Fatalf("reclaim=%s delta=%s target=%s", reclaim.Amount, plan.Delta, plan.Target)
			}
		})
	}
}

func TestWeeklyWalletCalibrationSettlesOveradvance(t *testing.T) {
	for _, row := range []struct{ spent, remaining, issue, repay string }{
		{"0", "50", "50", "20"}, {"40", "10", "40", "10"}, {"50", "0", "30", "0"},
	} {
		t.Run(row.spent, func(t *testing.T) {
			start := time.Unix(0, 0)
			old := weeklyWalletCycle{weeklyWalletAccountKey{"pool", "account"}, start, start.Add(nativeWeek)}
			newCycle := weeklyWalletCycle{old.weeklyWalletAccountKey, old.End, old.End.Add(nativeWeek)}
			book := weeklyIssuanceBook{{origin: "old", weeklyIssuanceContribution: weeklyIssuanceContribution{
				weeklyWalletCycle: old, Phase: "settlement", Debt: "20", Amount: "0",
			}}}
			unused := book[0].unusedOveradvance(weeklyWalletAmount("50"), weeklyWalletAmount(row.spent), weeklyWalletAmount("20"))
			cal := &weeklyCalibration{}
			if unused.Sign() > 0 {
				book[0].heldDebt = unused
				cal.repayable = []weeklyIssuanceOffset{{"old", old, usageDecimal(unused)}}
			}
			zero := "0"
			plan := weeklyIssuancePlan{Balance: &row.remaining, Frozen: &zero, Contributions: []weeklyIssuanceContribution{
				{weeklyWalletCycle: newCycle, Phase: "advance", Gross: "50"},
			}}
			if issues := book.apply(&plan); len(issues) != 0 || plan.Amount != row.issue {
				t.Fatalf("wrong next grant: %+v %v", plan, issues)
			}
			reclaim := &weeklyIssuanceReclaim{Protected: "0"}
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
		})
	}
}
