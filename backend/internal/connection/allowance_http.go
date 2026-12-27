package connection

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
)

const allowancePrefix = "/api/v1/temporary/allowances/"

func (s *Service) allowanceRead(ctx context.Context, token string, values auth.JSONInput, detail bool) (any, error) {
	tx, _, err := s.manualSession(ctx, token)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if detail {
		in, err := auth.Decode[idInput](values)
		if err != nil {
			return nil, err
		}
		var r allowanceRound
		err = tx.QueryRow(ctx, `SELECT snapshot FROM allowance_rounds WHERE id=$1`, in.ID).Scan(&r)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, auth.ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		return r, s.finish(ctx, tx, token, true)
	}
	in, err := auth.Decode[pageInput](values)
	if err != nil || in.Limit < 1 || in.Limit > 100 || in.After != "" && !managedID(in.After) {
		return nil, auth.ErrInput
	}
	rows, err := tx.Query(ctx, `SELECT id,created_at,snapshot->>'state',snapshot#>>'{lines,0,name}',jsonb_array_length(snapshot->'input'->'members')
  FROM allowance_rounds WHERE $1='' OR (created_at,id)<(SELECT created_at,id FROM allowance_rounds WHERE id=$1)
  ORDER BY created_at DESC,id DESC LIMIT $2`, in.After, in.Limit+1)
	if err != nil {
		return nil, err
	}
	type summary struct {
		ID        string    `json:"id"`
		CreatedAt time.Time `json:"created_at"`
		State     string    `json:"state"`
		Name      string    `json:"name"`
		Count     int       `json:"count"`
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[summary])
	if err != nil {
		return nil, err
	}
	var next *string
	for i := range items {
		items[i].CreatedAt = items[i].CreatedAt.UTC()
	}
	if len(items) > in.Limit {
		items = items[:in.Limit]
		next = &items[in.Limit-1].ID
	}
	return map[string]any{"rounds": items, "next_after": next}, s.finish(ctx, tx, token, true)
}

func (s *Service) allowanceRequest(ctx context.Context, token, action string, fields auth.JSONInput) (any, error) {
	switch action {
	case "get", "history":
		return s.allowanceRead(ctx, token, fields, action == "get")
	case "reserve", "configure":
		in, err := auth.Decode[allowanceReserve](fields)
		if err != nil {
			return nil, err
		}
		return s.allowanceReserve(ctx, token, in, action == "configure")
	case "renew", "end":
		in, err := auth.Decode[allowanceAction](fields)
		if err != nil {
			return nil, err
		}
		result, err := s.changeAllowance(ctx, token, in, action == "end")
		if block, ok := errors.AsType[weeklyIssuanceBlock](err); ok {
			return nil, block.failure()
		}
		return result, err
	case "preview", "create":
		in, err := auth.Decode[allowanceConfirm](fields)
		if err != nil {
			return nil, err
		}
		result, err := s.planAllowance(ctx, token, in, action == "create")
		if block, ok := errors.AsType[weeklyIssuanceBlock](err); ok {
			return nil, block.failure()
		}
		return result, err
	}
	return nil, auth.ErrNotFound
}
