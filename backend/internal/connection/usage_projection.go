package connection

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func markUsageProjectionComplete(ctx context.Context, tx pgx.Tx, captureID string) error {
	_, err := tx.Exec(ctx, `INSERT INTO usage_projection_progress(capture_id,complete) VALUES ($1,true)`, captureID)
	return err
}

func copyUsageProjection(ctx context.Context, tx pgx.Tx, captureID int64, accountID string, facts []UsageFact) error {
	if len(facts) == 0 {
		return nil
	}
	columns := append([]string{"capture_id", "upstream_id", "account_id", "user_id", "api_key_id", "model",
		"created_seconds", "created_nanoseconds", "billing_type"}, usageMeasures...)
	_, err := tx.CopyFrom(ctx, pgx.Identifier{"usage_fact_projections"}, columns, pgx.CopyFromSlice(len(facts), func(i int) ([]any, error) {
		fact := facts[i]
		id, err := strconv.ParseInt(fact.ID, 10, 64)
		if err != nil {
			return nil, err
		}
		user, err := usageProjectionInt(fact.UserID)
		if err != nil {
			return nil, err
		}
		key, err := usageProjectionInt(fact.APIKeyID)
		if err != nil {
			return nil, err
		}

		values := make([]any, 0, len(columns))
		values = append(values, captureID, id, accountID, user, key, fact.Model, fact.CreatedAt.Unix(), int32(fact.CreatedAt.Nanosecond()), fact.BillingType)
		for _, name := range usageMeasures {
			metric := fact.Metrics[name]
			switch name {
			case "total_cost", "actual_cost", "account_stats_cost":
				var value pgtype.Numeric
				if metric != nil {
					if err := value.Scan(*metric); err != nil {
						return nil, err
					}
				}
				values = append(values, value)
			default:
				value, err := usageProjectionInt(metric)
				if err != nil {
					return nil, err
				}
				values = append(values, value)
			}
		}
		return values, nil
	}))
	return err
}

func usageProjectionInt(value *string) (*int64, error) {
	if value == nil {
		return nil, nil
	}
	n, err := strconv.ParseInt(*value, 10, 64)
	return &n, err
}

func backfillUsageProjection(ctx context.Context, tx pgx.Tx) (bool, error) {
	const batchSize = 1000
	var captureID, after int64
	var accountID string
	err := tx.QueryRow(ctx, `SELECT c.id,c.account_id,COALESCE(p.after_id,0)
		FROM usage_captures c LEFT JOIN usage_projection_progress p ON p.capture_id=c.id
		WHERE p.complete IS DISTINCT FROM true ORDER BY c.id LIMIT 1 FOR KEY SHARE OF c SKIP LOCKED`).
		Scan(&captureID, &accountID, &after)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	// New facts, including appends to a staging capture, are projected in their own write transaction.
	rows, err := tx.Query(ctx, `SELECT f.upstream_id,f.fact FROM usage_capture_facts f
		WHERE f.capture_id=$1 AND f.upstream_id>$2 AND NOT EXISTS (
			SELECT 1 FROM usage_fact_projections p WHERE p.capture_id=f.capture_id AND p.upstream_id=f.upstream_id)
		ORDER BY f.upstream_id LIMIT $3`, captureID, after, batchSize)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var facts []UsageFact
	for rows.Next() {
		var body []byte
		var fact UsageFact
		if err := rows.Scan(&after, &body); err != nil {
			return false, err
		}
		if err := json.Unmarshal(body, &fact); err != nil {
			return false, err
		}
		if fact.ID != strconv.FormatInt(after, 10) {
			return false, fmt.Errorf("usage fact identity does not match its stored key")
		}
		facts = append(facts, fact)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if err := copyUsageProjection(ctx, tx, captureID, accountID, facts); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO usage_projection_progress(capture_id,after_id,complete) VALUES ($1,$2,$3)
		ON CONFLICT (capture_id) DO UPDATE SET after_id=EXCLUDED.after_id,complete=EXCLUDED.complete`,
		captureID, after, len(facts) < batchSize)
	return err == nil, err
}
