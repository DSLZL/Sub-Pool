package connection

import (
	"context"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"

	"sub-pool/backend/internal/auth"
)

type weeklyCalibrationPreviewRow struct {
	ParticipantID string     `json:"participant_id"`
	Name          string     `json:"name"`
	State         string     `json:"state"`
	BalanceBefore *string    `json:"balance_before"`
	Protected     *string    `json:"protected"`
	Reclaim       *string    `json:"reclaim"`
	Target        *string    `json:"target"`
	ReadAt        *time.Time `json:"read_at"`
}

type weeklyCalibrationPreview struct {
	PoolID       string                        `json:"pool_id"`
	PoolRevision string                        `json:"pool_revision"`
	Rows         []weeklyCalibrationPreviewRow `json:"rows"`
	NextAfter    *string                       `json:"next_after"`
}

func (s *Service) PreviewWeeklyWalletCalibration(ctx context.Context, token, id, after string, limit int) (weeklyCalibrationPreview, error) {
	out := weeklyCalibrationPreview{PoolID: id, Rows: []weeklyCalibrationPreviewRow{}}
	if !managedID(id) || after != "" && !managedID(after) || limit < 1 || limit > 100 {
		return out, auth.ErrInput
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	if _, err = s.auth.AuthorizeAdminSession(ctx, tx, token); err != nil {
		return out, err
	}
	c, err := s.config(ctx, tx, false)
	if err != nil {
		return out, err
	}
	p, err := s.readWeeklyWalletPool(ctx, tx, c, id)
	if err != nil {
		return out, err
	}
	out.PoolRevision = p.Revision
	page, err := readPoolContractRange(ctx, tx, p.ContractID, c, auth.Access{AllData: true}, after, limit+1)
	if err != nil {
		return out, err
	}
	if len(page.Participants) > limit {
		page.Participants = page.Participants[:limit]
		out.NextAfter = &page.Participants[limit-1].ID
	}
	for _, member := range page.Participants {
		row := weeklyCalibrationPreviewRow{ParticipantID: member.ID, Name: member.Name, State: "unavailable"}
		env, active, err := s.weeklyWalletGroupEnvironment(ctx, tx, member.ID, nil)
		if err != nil {
			return out, err
		}
		if active {
			pending, _, err := pendingWeeklyIssuance(ctx, tx, env.member)
			if err != nil {
				return out, err
			}
			if pending != "" {
				row.State = "pending"
			} else if err := s.previewWeeklyWalletMember(ctx, tx, env, id, &row); err != nil {
				return out, err
			}
		}
		out.Rows = append(out.Rows, row)
	}
	if _, err = s.auth.AuthorizeAdminSession(ctx, tx, token); err != nil {
		return out, err
	}
	return out, tx.Commit(ctx)
}

func (s *Service) previewWeeklyWalletMember(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, id string, row *weeklyCalibrationPreviewRow) error {
	entry, _, _, _, err := s.weeklyIssuanceCandidate(ctx, tx, env, id, &weeklyWalletManual{preview: true, previewPool: id})
	if err != nil || entry.Issuance == nil {
		return err
	}
	proposal, err := s.weeklyIssuanceProposal(ctx, tx, env, entry)
	if err != nil {
		return err
	}
	plan := proposal.Issuance
	if plan.Balance != nil && plan.Frozen != nil {
		balance := usageDecimal(new(big.Rat).Sub(weeklyWalletAmount(*plan.Balance), weeklyWalletAmount(*plan.Frozen)))
		row.BalanceBefore = &balance
	}
	if plan.Reclaim != nil {
		row.State = "ready"
		if plan.Reclaim.Conservative {
			row.State = "conservative"
		}
		row.Protected, row.Reclaim, row.Target = &plan.Reclaim.Protected, &plan.Reclaim.Amount, &plan.Target
		row.ReadAt = &plan.Reclaim.Cutoff
	} else if entry.calibration == nil && row.BalanceBefore != nil {
		target := usageDecimal(new(big.Rat).Add(weeklyWalletAmount(*row.BalanceBefore), weeklyWalletAmount(plan.Amount)))
		zero := "0"
		row.Reclaim, row.Target = &zero, &target
	}
	return nil
}
