package connection

import (
	"cmp"
	"time"
)

type weeklyWalletAccountKey struct {
	PoolID    string `json:"pool_id"`
	AccountID string `json:"account_id"`
}

type weeklyWalletCycle struct {
	weeklyWalletAccountKey
	Start      time.Time  `json:"period_start"`
	End        time.Time  `json:"period_end"`
	AnchorEnd  *time.Time `json:"anchor_end,omitempty"`
	Resolution string     `json:"cycle_resolution,omitempty"`
}

func (cycle weeklyWalletCycle) phaseEnd() time.Time {
	if cycle.AnchorEnd != nil {
		return *cycle.AnchorEnd
	}
	return cycle.End
}

type weeklyWalletContribution struct {
	weeklyWalletCycle
	Name               string  `json:"name"`
	ContractID         string  `json:"contract_id"`
	Phase              string  `json:"phase"`
	EstimateID         *string `json:"estimate_id"`
	SharePercent       string  `json:"share_percent"`
	UnallocatedPercent string  `json:"unallocated_percent,omitempty"`
	Gross              string  `json:"gross"`
	Spent              string  `json:"spent"`
	OpeningDebt        string  `json:"opening_debt"`
	Covered            string  `json:"covered"`
	UsedToCover        string  `json:"used_to_cover"`
	Debt               string  `json:"debt"`
	Remaining          string  `json:"remaining"`
	LastFormalGross    string  `json:"last_formal_gross"`
}

type weeklyWalletOffset struct {
	From   weeklyWalletCycle `json:"from"`
	To     weeklyWalletCycle `json:"to"`
	Amount string            `json:"amount"`
	At     time.Time         `json:"at"`
}

type weeklyWalletGroupPlan struct {
	Cutoff        time.Time                  `json:"cutoff"`
	BalanceBefore string                     `json:"balance_before"`
	Target        string                     `json:"target"`
	Delta         string                     `json:"delta"`
	Contributions []weeklyWalletContribution `json:"contributions"`
	Closed        []weeklyWalletContribution `json:"closed"`
	Offsets       []weeklyWalletOffset       `json:"offsets"`
}

type weeklyWalletUse struct {
	ID      string
	Account weeklyWalletAccountKey
	At      time.Time
	Cost    string
}

func compareWeeklyWalletCycle(left, right weeklyWalletCycle) int {
	return cmp.Or(left.End.Compare(right.End), cmp.Compare(left.PoolID, right.PoolID), cmp.Compare(left.AccountID, right.AccountID))
}
