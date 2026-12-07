package connection

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const usageProjectionTable = "usage_fact_projections"
const usageReadProjectionTable = "usage_read_projection"
const usageProjectionBatchSize = 1000

func markUsageProjectionComplete(ctx context.Context, tx pgx.Tx, captureID string) error {
	_, err := tx.Exec(ctx, `INSERT INTO usage_projection_progress(capture_id,complete) VALUES ($1,true)`, captureID)
	return err
}

func copyUsageProjection(ctx context.Context, tx pgx.Tx, table pgx.Identifier, captureID int64, accountID string, facts []UsageFact) error {
	if len(facts) == 0 {
		return nil
	}
	columns := append([]string{"capture_id", "upstream_id", "account_id", "user_id", "api_key_id", "model",
		"created_seconds", "created_nanoseconds", "billing_type"}, usageMeasures...)
	_, err := tx.CopyFrom(ctx, table, columns, pgx.CopyFromSlice(len(facts), func(i int) ([]any, error) {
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

	after, complete, err := copyUsageProjectionBatch(ctx, tx, pgx.Identifier{usageProjectionTable}, captureID, accountID, after)
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO usage_projection_progress(capture_id,after_id,complete) VALUES ($1,$2,$3)
		ON CONFLICT (capture_id) DO UPDATE SET after_id=EXCLUDED.after_id,complete=EXCLUDED.complete`, captureID, after, complete)
	return err == nil, err
}

func copyUsageProjectionBatch(ctx context.Context, tx pgx.Tx, table pgx.Identifier, captureID int64, accountID string, after int64) (int64, bool, error) {
	rows, err := tx.Query(ctx, `SELECT f.upstream_id,f.fact FROM usage_capture_facts f
		WHERE f.capture_id=$1 AND f.upstream_id>$2 AND NOT EXISTS (
			SELECT 1 FROM usage_fact_projections p WHERE p.capture_id=f.capture_id AND p.upstream_id=f.upstream_id)
		ORDER BY f.upstream_id LIMIT $3`, captureID, after, usageProjectionBatchSize)
	if err != nil {
		return after, false, err
	}
	defer rows.Close()
	var facts []UsageFact
	for rows.Next() {
		var body []byte
		var fact UsageFact
		if err := rows.Scan(&after, &body); err != nil {
			return after, false, err
		}
		if err := json.Unmarshal(body, &fact); err != nil {
			return after, false, err
		}
		if fact.ID != strconv.FormatInt(after, 10) {
			return after, false, fmt.Errorf("usage fact identity does not match its stored key")
		}
		facts = append(facts, fact)
	}
	if err := rows.Err(); err != nil {
		return after, false, err
	}
	if err := copyUsageProjection(ctx, tx, table, captureID, accountID, facts); err != nil {
		return after, false, err
	}
	return after, len(facts) < usageProjectionBatchSize, nil
}

func projectUsageForRead(ctx context.Context, tx pgx.Tx, ids []int64) (bool, error) {
	type capture struct {
		ID      int64
		Account string
	}
	rows, err := tx.Query(ctx, `SELECT c.id,c.account_id FROM usage_captures c WHERE c.id=ANY($1::bigint[])
		AND NOT EXISTS (SELECT FROM usage_projection_progress p WHERE p.capture_id=c.id AND p.complete)`, ids)
	if err != nil {
		return false, err
	}
	captures, err := pgx.CollectRows(rows, pgx.RowToStructByPos[capture])
	if err != nil || len(captures) == 0 {
		return false, err
	}
	// Restore can publish captures before the durable projections have been rebuilt.
	temporary := pgx.Identifier{"pg_temp", usageReadProjectionTable}
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE IF NOT EXISTS `+usageReadProjectionTable+
		` (LIKE `+usageProjectionTable+` INCLUDING INDEXES) ON COMMIT DROP; TRUNCATE `+temporary.Sanitize()); err != nil {
		return false, err
	}
	for _, c := range captures {
		var after int64
		var complete bool
		for !complete {
			after, complete, err = copyUsageProjectionBatch(ctx, tx, temporary, c.ID, c.Account, after)
			if err != nil {
				return false, err
			}
		}
	}
	return true, nil
}
