package connection

import (
	"context"

	"github.com/jackc/pgx/v5"

	"sub-pool/backend/internal/auth"
)

type PoolUsageEvidence struct {
	UpstreamID    string  `json:"upstream_id"`
	ParticipantID *string `json:"participant_id"`
	ContractID    *string `json:"contract_id"`
	Basis         string  `json:"basis"`
}
type PoolUsageEvidencePage struct {
	CaptureID string              `json:"capture_id"`
	Records   []PoolUsageEvidence `json:"records"`
	NextAfter *string             `json:"next_after"`
}

func (s *Service) GetPoolUsageEvidence(ctx context.Context, token, capture, after string, limit int) (PoolUsageEvidencePage, error) {
	if !validRevision(capture) || !validUsageAfter(after) || limit < 1 || limit > 100 {
		return PoolUsageEvidencePage{}, auth.ErrInput
	}
	tx, _, err := s.begin(ctx, token, false)
	if err != nil {
		return PoolUsageEvidencePage{}, err
	}
	defer tx.Rollback(ctx)
	access, err := s.auth.AuthorizeRead(ctx, tx, token, "usage")
	if err != nil {
		return PoolUsageEvidencePage{}, err
	}
	visible, args, err := visibleCaptureSQL(access, 2)
	if err != nil {
		return PoolUsageEvidencePage{}, err
	}
	args = append([]any{capture}, args...)
	var exists bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM usage_captures c WHERE c.id=$1 AND `+visible+`)`, args...).Scan(&exists)
	if err != nil {
		return PoolUsageEvidencePage{}, err
	}
	if !exists {
		return PoolUsageEvidencePage{}, auth.ErrNotFound
	}
	scope, args, err := access.ScopeSQL(pgx.Identifier{"c", "account_id"}, pgx.Identifier{"a", "participant_id"}, 4)
	if err != nil {
		return PoolUsageEvidencePage{}, err
	}
	args = append([]any{capture, after, limit + 1}, args...)
	rows, err := tx.Query(ctx, `SELECT a.upstream_id::text,a.participant_id,a.pool_contract_id::text,a.pool_basis
        FROM usage_attributions a JOIN usage_captures c ON c.id=a.capture_id
        WHERE a.capture_id=$1 AND a.upstream_id>$2::bigint AND `+scope+` ORDER BY a.upstream_id LIMIT $3`, args...)
	if err != nil {
		return PoolUsageEvidencePage{}, err
	}
	result := PoolUsageEvidencePage{CaptureID: capture, Records: []PoolUsageEvidence{}}
	for rows.Next() {
		var r PoolUsageEvidence
		if err = rows.Scan(&r.UpstreamID, &r.ParticipantID, &r.ContractID, &r.Basis); err != nil {
			break
		}
		result.Records = append(result.Records, r)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return PoolUsageEvidencePage{}, err
	}
	if len(result.Records) > limit {
		result.Records = result.Records[:limit]
		result.NextAfter = &result.Records[limit-1].UpstreamID
	}
	if _, err = s.auth.AuthorizeRead(ctx, tx, token, "usage"); err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		return PoolUsageEvidencePage{}, err
	}
	return result, nil
}
