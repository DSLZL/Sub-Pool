package connection

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func buildUsageDaySummary(ctx context.Context, tx pgx.Tx) (bool, error) {
	var id, daySeconds int64
	err := tx.QueryRow(ctx, `SELECT c.id,extract(epoch FROM c.collection_day::timestamp)::bigint
		FROM usage_projection_progress p JOIN usage_captures c ON c.id=p.capture_id
		WHERE p.complete AND p.day_summary IS NULL AND NOT c.staging AND c.collection_day IS NOT NULL
		ORDER BY c.id LIMIT 1 FOR KEY SHARE OF c SKIP LOCKED`).Scan(&id, &daySeconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	measures := make([]string, 0, len(usageMeasures))
	for _, measure := range usageMeasures {
		measures = append(measures, "CASE WHEN count("+measure+")=count(*) THEN sum("+measure+") END AS "+measure)
	}
	_, err = tx.Exec(ctx, `WITH groups AS (
		SELECT a.participant_id,a.basis,count(*) AS request_count,`+strings.Join(measures, ",")+`
		FROM usage_fact_projections p JOIN usage_attributions a USING(capture_id,upstream_id)
		WHERE p.capture_id=$1 AND p.created_seconds >= $2::bigint AND p.created_seconds < $2::bigint+86400
		GROUP BY a.participant_id,a.basis
	)
	UPDATE usage_projection_progress SET day_summary=COALESCE((SELECT jsonb_agg(groups) FROM groups), '[]'::jsonb)
	WHERE capture_id=$1`, id, daySeconds)
	return err == nil, err
}

func usageDaySummariesCover(ctx context.Context, tx pgx.Tx, ids []int64, result AttributedUsageView, windows map[string][]UsageSelection) (bool, error) {
	if len(ids) == 0 || len(windows) != len(ids) {
		return false, nil
	}
	days := make([]string, 0, len(ids))
	for _, id := range ids {
		selections := windows[strconv.FormatInt(id, 10)]
		if len(selections) != 1 {
			return false, nil
		}
		w := selections[0]
		from := w.StartAt.UTC()
		if !from.Equal(from.Truncate(24*time.Hour)) || !w.EndAt.Equal(from.Add(24*time.Hour)) ||
			result.QueryStartAt != nil && (from.Before(*result.QueryStartAt) || w.EndAt.After(*result.QueryEndAt)) {
			return false, nil
		}
		days = append(days, from.Format(weeklyDate))
	}
	var ready bool
	err := tx.QueryRow(ctx, `SELECT count(*)=cardinality($1::bigint[])
		FROM unnest($1::bigint[],$2::text[]) AS w(id,day)
		JOIN usage_captures c ON c.id=w.id AND c.collection_day=w.day::date AND NOT c.staging
		JOIN usage_projection_progress p ON p.capture_id=w.id
		WHERE p.complete AND p.day_summary IS NOT NULL`, ids, days).Scan(&ready)
	return ready, err
}

func usageDaySummarySource(scope, participantFilter, grain string) string {
	bucket := "c.collection_day::timestamp"
	if grain == "month" {
		bucket = "date_trunc('month',c.collection_day::timestamp)"
	}
	fields := []string{"participant_id text", "basis text", "request_count bigint"}
	for _, measure := range usageMeasures {
		fields = append(fields, measure+" numeric")
	}
	return `(SELECT c.account_id,a.*,a.participant_id IS NOT NULL AS assigned,
		extract(epoch FROM ` + bucket + `)::bigint AS bucket
		FROM usage_projection_progress p JOIN usage_captures c ON c.id=p.capture_id,
		LATERAL jsonb_to_recordset(p.day_summary) AS a(` + strings.Join(fields, ",") + `)
		WHERE c.id=ANY($1::bigint[]) AND ` + scope + participantFilter + `) m`
}
