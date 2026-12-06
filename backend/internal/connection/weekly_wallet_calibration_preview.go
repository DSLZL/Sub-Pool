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

type weeklyWalletShareKey struct{ contract, participant, binding string }
type weeklyWalletShare struct{ units, total int64 }

func readWeeklyWalletPreviewShares(ctx context.Context, tx pgx.Tx, members []string) (map[weeklyWalletShareKey]weeklyWalletShare, error) {
	rows, err := tx.Query(ctx, `WITH requested AS MATERIALIZED (
	 SELECT m.contract_id,m.participant_id,m.binding_id,m.share_units
	 FROM pool_contract_participants m
	 JOIN pool_contracts c ON c.id=m.contract_id AND c.enabled
	 JOIN pools p ON p.id=c.pool_id AND p.revision=c.revision AND p.enabled
	 JOIN participant_bindings b ON b.id=m.binding_id AND b.ended_at IS NULL
	 WHERE m.participant_id=ANY($1)
	), totals AS MATERIALIZED (
	 SELECT r.contract_id,(SELECT sum(m.share_units) FROM pool_contract_participants m WHERE m.contract_id=r.contract_id) AS total
	 FROM (SELECT DISTINCT contract_id FROM requested) r
	)
	SELECT r.contract_id::text,r.participant_id,r.binding_id::text,r.share_units,t.total
	FROM requested r JOIN totals t USING(contract_id)`, members)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	shares := make(map[weeklyWalletShareKey]weeklyWalletShare)
	for rows.Next() {
		var key weeklyWalletShareKey
		var share weeklyWalletShare
		if err := rows.Scan(&key.contract, &key.participant, &key.binding, &share.units, &share.total); err != nil {
			return nil, err
		}
		shares[key] = share
	}
	return shares, rows.Err()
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
	var shares map[weeklyWalletShareKey]weeklyWalletShare
	if len(page.Participants) > 1 {
		members := make([]string, len(page.Participants))
		for i, member := range page.Participants {
			members[i] = member.ID
		}
		shares, err = readWeeklyWalletPreviewShares(ctx, tx, members)
		if err != nil {
			return out, err
		}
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
			} else if err := s.previewWeeklyWalletMember(ctx, tx, env, id, shares, &row); err != nil {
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

func (s *Service) previewWeeklyWalletMember(ctx context.Context, tx pgx.Tx, env weeklyWalletGroupEnvironment, id string, shares map[weeklyWalletShareKey]weeklyWalletShare, row *weeklyCalibrationPreviewRow) error {
	candidate, err := s.weeklyIssuanceCandidate(ctx, tx, env, id, &weeklyWalletManual{preview: true, previewPool: id, previewShares: shares})
	entry := candidate.entry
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
