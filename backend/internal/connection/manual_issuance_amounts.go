package connection

import (
	"cmp"
	"math/big"
	"slices"
	"strings"
	"unicode"

	"sub-pool/backend/internal/allocation"
	"sub-pool/backend/internal/auth"
)

type manualTerms struct {
	Mode         string `json:"mode"`
	Source       string `json:"source"`
	Distribution string `json:"distribution"`
	Split        string `json:"split"`
	Note         string `json:"note"`
}

type ManualIssuanceInput struct {
	manualTerms
	Amount  string         `json:"amount,omitempty"`
	Pools   []manualPool   `json:"pools"`
	Members []manualMember `json:"members"`
}
type manualPool struct {
	PoolMemberInput
	Accounts []string `json:"accounts"`
}
type manualAmount struct {
	ID     string `json:"id"`
	Amount string `json:"amount"`
}
type manualMember struct {
	manualAmount
	Splits []manualAmount `json:"splits,omitempty"`
}
type manualTarget struct {
	weeklyWalletAccountKey
	PoolRevision string
	ContractID   string
	Units        int64
	Cents        int64
}
type manualSelection struct {
	SourceID, ConnectionRevision, BindingID, ParticipantRevision, ActorRevision string
	Targets                                                                     []manualTarget
}

func manualCents(value string) (int64, bool) {
	_, frac, _ := strings.Cut(value, ".")
	if len(frac) > 2 || !validNativeDelta(value) || value[0] == '-' {
		return 0, false
	}
	n := weeklyWalletAmount(value)
	return n.Mul(n, big.NewRat(100, 1)).Num().Int64(), true
}

func (in ManualIssuanceInput) valid() bool {
	if !slices.Contains([]string{"advance", "gift", "fixed", "week_extra", "raise", "permanent"}, in.Mode) ||
		len(in.Note) > 512 || strings.IndexFunc(in.Note, unicode.IsControl) >= 0 ||
		len(in.Members) < 1 || len(in.Members) > allocation.MemberLimit || len(in.Pools) < 1 || len(in.Pools) > 500 {
		return false
	}
	switch in.Source {
	case "amount":
		if !slices.Contains([]string{"each", "weighted", "equal", "individual"}, in.Distribution) ||
			!slices.Contains([]string{"single", "weighted", "custom"}, in.Split) || in.Split == "single" && len(in.Pools) != 1 {
			return false
		}
		if in.Distribution != "individual" {
			if _, ok := manualCents(in.Amount); !ok {
				return false
			}
		} else if in.Amount != "" {
			return false
		}
	case "reference", "previous":
		if in.Amount != "" || in.Distribution != "basis" || in.Split != "basis" {
			return false
		}
	default:
		return false
	}
	pools := map[string]bool{}
	for _, p := range in.Pools {
		if !managedID(p.ID) || !validRevision(p.Revision) || pools[p.ID] || len(p.Accounts) == 0 || len(p.Accounts) > 100 {
			return false
		}
		pools[p.ID] = true
		accounts := map[string]bool{}
		for _, a := range p.Accounts {
			if !managedID(a) || accounts[a] {
				return false
			}
			accounts[a] = true
		}
	}
	members := map[string]bool{}
	for _, m := range in.Members {
		if !managedID(m.ID) || members[m.ID] || (in.Split == "custom") != (m.Splits != nil) || len(m.Splits) > len(in.Pools) {
			return false
		}
		members[m.ID] = true
		if in.Distribution == "individual" {
			if _, ok := manualCents(m.Amount); !ok {
				return false
			}
		} else if m.Amount != "" {
			return false
		}
		seen := map[string]bool{}
		for _, part := range m.Splits {
			if _, ok := manualCents(part.Amount); !ok || !pools[part.ID] || seen[part.ID] {
				return false
			}
			seen[part.ID] = true
		}
	}
	return true
}

// Divide integer cents by exact contract weights. Stable IDs break ties regardless of page order.
func distributeManualCents(cents int64, weights map[string]int64) (map[string]int64, error) {
	var total int64
	for _, w := range weights {
		total += w
	}
	if total <= 0 || cents <= 0 {
		return nil, auth.ErrInput
	}
	result := make(map[string]int64, len(weights))
	remainders := make(map[string]int64, len(weights))
	ids := make([]string, 0, len(weights))
	left := cents
	for id, w := range weights {
		product := new(big.Int).Mul(big.NewInt(cents), big.NewInt(w))
		var rem big.Int
		share, _ := product.QuoRem(product, big.NewInt(total), &rem)
		result[id], remainders[id] = share.Int64(), rem.Int64()
		ids = append(ids, id)
		left -= result[id]
	}
	slices.SortFunc(ids, func(a, b string) int {
		if c := cmp.Compare(remainders[b], remainders[a]); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	for _, id := range ids[:left] {
		result[id]++
	}
	return result, nil
}

func (in ManualIssuanceInput) allocate(selections map[string]*manualSelection) error {
	weights := make(map[string]int64, len(in.Members))
	for _, m := range in.Members {
		selected := selections[m.ID]
		if selected == nil || len(selected.Targets) == 0 || len(selected.Targets) > 500 {
			return auth.ErrConflict
		}
		seen := map[string]bool{}
		for _, part := range selected.Targets {
			if !seen[part.PoolID] {
				weights[m.ID] += part.Units
				seen[part.PoolID] = true
			}
		}
		if in.Distribution == "equal" {
			weights[m.ID] = 1
		}
	}
	if in.Source != "amount" {
		return nil
	}
	amount, _ := manualCents(in.Amount)
	if in.Distribution == "weighted" || in.Distribution == "equal" {
		var err error
		weights, err = distributeManualCents(amount, weights)
		if err != nil {
			return err
		}
	}
	for _, m := range in.Members {
		cents := weights[m.ID]
		switch in.Distribution {
		case "each":
			cents = amount
		case "individual":
			cents, _ = manualCents(m.Amount)
		}
		targets := selections[m.ID].Targets
		pools := map[string]int64{}
		accounts := map[string]map[string]int64{}
		for _, part := range targets {
			pools[part.PoolID] = part.Units
			if accounts[part.PoolID] == nil {
				accounts[part.PoolID] = map[string]int64{}
			}
			accounts[part.PoolID][part.AccountID] = part.Units
		}
		switch in.Split {
		case "single":
			pools[in.Pools[0].ID] = cents
		case "weighted":
			parts, err := distributeManualCents(cents, pools)
			if err != nil {
				return err
			}
			pools = parts
		case "custom":
			if len(m.Splits) != len(pools) {
				return auth.ErrInput
			}
			var sum int64
			for _, p := range m.Splits {
				if _, ok := pools[p.ID]; !ok {
					return auth.ErrInput
				}
				pools[p.ID], _ = manualCents(p.Amount)
				sum += pools[p.ID]
			}
			if sum != cents {
				return auth.ErrInput
			}
		}
		for id, shares := range accounts {
			if len(shares) == 1 {
				for a := range shares {
					shares[a] = 1
				}
			}
			parts, err := distributeManualCents(pools[id], shares)
			if err != nil {
				return err
			}
			accounts[id] = parts
		}
		for i, p := range targets {
			targets[i].Cents = accounts[p.PoolID][p.AccountID]
			if targets[i].Cents == 0 {
				return auth.ErrInput
			}
		}
	}
	return nil
}
