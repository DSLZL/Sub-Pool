package connection

import "time"

func walletTestCycle(pool, account string, at time.Time, gross string) weeklyWalletContribution {
	return weeklyWalletContribution{
		weeklyWalletCycle: weeklyWalletCycle{weeklyWalletAccountKey: weeklyWalletAccountKey{pool, account}, Start: at, End: at.Add(nativeWeek)},
		Gross:             gross, Spent: "0", OpeningDebt: "0", Covered: "0", UsedToCover: "0",
	}
}
