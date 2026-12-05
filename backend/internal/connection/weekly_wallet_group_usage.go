package connection

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

type weeklyWalletUsageKey struct {
	Account weeklyWalletAccountKey
	Range   usageDayRange
}

type weeklyWalletUsageRequest struct {
	Key     weeklyWalletUsageKey
	Account storedAccount
}

type weeklyWalletUsageProof struct {
	Day     time.Time
	Range   usageDayRange
	Capture string
}

type weeklyWalletUsageResult struct {
	Uses   []weeklyWalletUse
	Proofs []weeklyWalletUsageProof
	Ready  bool
}

func (r weeklyWalletUsageResult) references() []string {
	var refs []string
	for _, proof := range r.Proofs {
		refs = append(refs, proof.Day.Format(weeklyDate)+":capture:"+proof.Capture)
	}
	return refs
}

func readWeeklyWalletUsage(ctx context.Context, tx pgx.Tx, c storedConfig, request weeklyWalletUsageRequest, user string) (weeklyWalletUsageResult, error) {
	window := request.Key.Range
	if window.End.Sub(window.Start) > 31*24*time.Hour {
		return weeklyWalletUsageResult{}, nil
	}
	var result weeklyWalletUsageResult
	for day := window.Start.UTC().Truncate(24 * time.Hour); day.Before(window.End); day = day.AddDate(0, 0, 1) {
		part := window.intersect(usageCalendarDay(day))
		proof, err := readUsageDayProof(ctx, tx, c, request.Account, day)
		if err != nil || proof.Capture == "" || !usageDayRangesCover(proof.Ranges, part) {
			return weeklyWalletUsageResult{}, err
		}
		result.Proofs = append(result.Proofs, weeklyWalletUsageProof{Day: day, Range: part, Capture: proof.Capture})
		var after int64
		for {
			facts, next, err := readUsageDayFacts(ctx, tx, proof.Capture, user, after)
			if err != nil {
				return weeklyWalletUsageResult{}, err
			}
			for _, fact := range facts {
				if !part.contains(fact.CreatedAt) || fact.UserID != nil && *fact.UserID != user || fact.BillingCandidate == "subscription" {
					continue
				}
				text := fact.Metrics["actual_cost"]
				if fact.UserID == nil || fact.BillingCandidate != "wallet" || text == nil {
					return weeklyWalletUsageResult{}, nil
				}
				cost := weeklyWalletAmount(*text)
				if cost == nil || cost.Sign() < 0 {
					return weeklyWalletUsageResult{}, nil
				}
				result.Uses = append(result.Uses, weeklyWalletUse{fact.ID, request.Key.Account, fact.CreatedAt, usageDecimal(cost)})
			}
			if len(facts) < usageLocalPageSize {
				break
			}
			after = next
		}
	}
	result.Ready = true
	return result, nil
}

func weeklyWalletCoveredThrough(ctx context.Context, tx pgx.Tx, c storedConfig, request weeklyWalletUsageRequest) (time.Time, error) {
	window := request.Key.Range
	if window.End.Sub(window.Start) > 31*24*time.Hour {
		return window.Start, nil
	}
	for day := window.Start.UTC().Truncate(24 * time.Hour); day.Before(window.End); day = day.AddDate(0, 0, 1) {
		part := window.intersect(usageCalendarDay(day))
		proof, err := readUsageDayProof(ctx, tx, c, request.Account, day)
		if err != nil {
			return time.Time{}, err
		}
		if proof.Capture != "" && usageDayRangesCover(proof.Ranges, part) {
			continue
		}
		for _, r := range proof.Ranges {
			if r.contains(part.Start) {
				return r.End, nil
			}
		}
		return part.Start, nil
	}
	return window.End, nil
}
