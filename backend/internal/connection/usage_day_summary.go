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
		WHERE p.complete AND (p.segment_bounds IS NULL OR p.segment_summary IS NULL) AND NOT c.staging AND c.collection_day IS NOT NULL
		ORDER BY c.id DESC LIMIT 1 FOR KEY SHARE OF c SKIP LOCKED`).Scan(&id, &daySeconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Keep equal instants together. Eight 512-fact pieces per block bound both JSON fanout and raw edge reads.
	_, err = tx.Exec(ctx, `WITH facts AS MATERIALIZED (
		SELECT (rank() OVER (ORDER BY p.created_seconds,p.created_nanoseconds)-1)/512 AS part,
			(p.created_seconds-$2::bigint)*1000000000+p.created_nanoseconds AS instant,
			a.participant_id,a.basis,`+strings.Join(usageMeasures, ",")+`
		FROM usage_fact_projections p JOIN usage_attributions a USING(capture_id,upstream_id)
		WHERE p.capture_id=$1 AND p.created_seconds >= $2::bigint AND p.created_seconds < $2::bigint+86400
	), groups AS MATERIALIZED (
		SELECT part/8 AS block,part,participant_id,basis,count(*) AS request_count,`+usageSummaryMeasures()+`
		FROM facts GROUP BY GROUPING SETS ((participant_id,basis),(part/8,participant_id,basis),(part/8,part,participant_id,basis))
	), bounds AS (
		SELECT part/8 AS block,part,min(instant) AS low,max(instant) AS high
		FROM facts GROUP BY GROUPING SETS ((part/8),(part/8,part))
	), segments AS (
		SELECT b.block,b.part IS NULL AS whole_block,b.low,b.high,
			lead(b.low,1,86400000000000) OVER (PARTITION BY b.part IS NULL ORDER BY b.low) AS next,s.summary
		FROM bounds b JOIN (SELECT block,part,jsonb_agg(jsonb_strip_nulls(to_jsonb(g)-'part'-'block')) AS summary
			FROM groups g WHERE block IS NOT NULL GROUP BY block,part) s
			ON s.block=b.block AND s.part IS NOT DISTINCT FROM b.part
	)
	UPDATE usage_projection_progress SET
		day_summary=COALESCE(day_summary,(SELECT jsonb_agg(to_jsonb(g)-'part'-'block') FROM groups g WHERE block IS NULL),'[]'::jsonb),
		segment_bounds=COALESCE((SELECT jsonb_agg(jsonb_build_object(
			'block',block,'whole_block',whole_block,'low',low,'high',high,'next',next)) FROM segments),'[]'::jsonb),
		segment_summary=COALESCE((SELECT jsonb_agg(jsonb_build_object(
			'whole_block',whole_block,'low',low,'summary',summary)) FROM segments),'[]'::jsonb)
	WHERE capture_id=$1`, id, daySeconds)
	return err == nil, err
}

func usageSummaryMeasures() string {
	measures := make([]string, 0, len(usageMeasures))
	for _, measure := range usageMeasures {
		measures = append(measures, "CASE WHEN count("+measure+")=count(*) THEN sum("+measure+") END AS "+measure)
	}
	return strings.Join(measures, ",")
}

type usageSegmentWindow struct {
	day, start, end int64
}

func readyUsageDaySummaries(ctx context.Context, tx pgx.Tx, ids []int64, windows map[string][]UsageSelection, labels map[int64]int64) (map[int64]int64, map[int64]usageSegmentWindow, error) {
	candidates := make([]int64, 0, len(ids))
	days := make([]string, 0, len(ids))
	fullBuckets := make([]*int64, 0, len(ids))
	for _, id := range ids {
		selections := windows[strconv.FormatInt(id, 10)]
		if len(selections) != 1 {
			continue
		}
		from := selections[0].StartAt.UTC()
		end := selections[0].EndAt
		var fullBucket *int64
		if from.Equal(from.Truncate(24*time.Hour)) && end.Equal(from.Add(24*time.Hour)) {
			for low, high := range labels {
				if low <= from.Unix() && end.Unix() <= high {
					fullBucket = &low
					break
				}
			}
		}
		candidates = append(candidates, id)
		days = append(days, from.Format(weeklyDate))
		fullBuckets = append(fullBuckets, fullBucket)
	}
	if len(candidates) == 0 {
		return nil, nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT w.id,w.bucket,first.created_seconds,first.created_nanoseconds,last.created_seconds,last.created_nanoseconds,
		p.segment_bounds IS NOT NULL AND p.segment_summary IS NOT NULL
		FROM unnest($1::bigint[],$2::text[],$3::bigint[]) AS w(id,day,bucket)
		JOIN usage_captures c ON c.id=w.id AND c.collection_day=w.day::date AND NOT c.staging
		JOIN usage_projection_progress p ON p.capture_id=w.id
		LEFT JOIN LATERAL (SELECT created_seconds,created_nanoseconds FROM usage_fact_projections WHERE w.bucket IS NULL AND capture_id=w.id
			ORDER BY created_seconds,created_nanoseconds LIMIT 1) first ON true
		LEFT JOIN LATERAL (SELECT created_seconds,created_nanoseconds FROM usage_fact_projections WHERE w.bucket IS NULL AND capture_id=w.id
			ORDER BY created_seconds DESC,created_nanoseconds DESC LIMIT 1) last ON true
		WHERE p.complete AND p.day_summary IS NOT NULL`, candidates, days, fullBuckets)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	ready := make(map[int64]int64, len(candidates))
	segments := make(map[int64]usageSegmentWindow)
	for rows.Next() {
		var id int64
		var bucket, firstSec, firstNS, lastSec, lastNS *int64
		var segmented bool
		if err := rows.Scan(&id, &bucket, &firstSec, &firstNS, &lastSec, &lastNS, &segmented); err != nil {
			return nil, nil, err
		}
		if bucket != nil {
			ready[id] = *bucket
			continue
		}
		if firstSec == nil || lastSec == nil {
			continue
		}
		selection := windows[strconv.FormatInt(id, 10)][0]
		// Reuse a stored summary only if the query and one civil period contain every fact.
		if !time.Unix(*firstSec, *firstNS).Before(selection.StartAt) && time.Unix(*lastSec, *lastNS).Before(selection.EndAt) {
			for start, end := range labels {
				if start <= *firstSec && *lastSec < end {
					ready[id] = start
					break
				}
			}
		}
		if _, whole := ready[id]; whole || !segmented {
			continue
		}
		day := selection.StartAt.UTC().Truncate(24 * time.Hour)
		if *firstSec >= day.Unix() && *lastSec < day.Unix()+86400 && !selection.EndAt.After(day.Add(24*time.Hour)) {
			segments[id] = usageSegmentWindow{day.Unix(), selection.StartAt.Sub(day).Nanoseconds(), selection.EndAt.Sub(day).Nanoseconds()}
		}
	}
	return ready, segments, rows.Err()
}

func usageSummaryFields() string {
	fields := []string{"participant_id text", "basis text", "request_count bigint"}
	for _, measure := range usageMeasures {
		fields = append(fields, measure+" numeric")
	}
	return strings.Join(fields, ",")
}

func usageDaySummarySource(ids, buckets, scope, participantFilter string) string {
	return `(SELECT c.account_id,a.*,a.participant_id IS NOT NULL AS assigned,w.bucket
		FROM unnest(` + ids + `,` + buckets + `) AS w(id,bucket)
		JOIN usage_captures c ON c.id=w.id JOIN usage_projection_progress p ON p.capture_id=w.id,
	LATERAL jsonb_to_recordset(p.day_summary) AS a(` + usageSummaryFields() + `)
		WHERE ` + scope + participantFilter + `) m`
}

func usageSegmentCTEs(windows, buckets string) string {
	// A segment contributes only to a window and civil bucket containing all its facts.
	// Its span runs to the next segment, so empty gaps never require raw index lookups.
	return `, eligible_parts AS MATERIALIZED (
		SELECT w.id,b.start_s AS bucket,part.*
		FROM ` + windows + ` JOIN usage_projection_progress p ON p.capture_id=w.id
		CROSS JOIN LATERAL jsonb_to_recordset(p.segment_bounds)
			AS part(block bigint,whole_block boolean,low bigint,high bigint,next bigint)
		JOIN ` + buckets + ` ON b.utc_day=w.day/86400
			AND b.start_s<=w.day+part.low/1000000000 AND w.day+part.high/1000000000<b.end_s
		WHERE w.start_ns<=part.low AND part.high<w.end_ns
	), covered_parts AS MATERIALIZED (
		SELECT part.* FROM eligible_parts part
		WHERE part.whole_block OR NOT EXISTS (SELECT FROM eligible_parts parent
			WHERE parent.whole_block AND parent.id=part.id AND parent.block=part.block)
	), edge_spans AS (
		SELECT w.id,w.day,b.start_s AS bucket,edge.span * civil.span AS span FROM ` + windows + `
		LEFT JOIN (SELECT id,range_agg(int8range(low,next)) AS covered FROM covered_parts GROUP BY id) parts USING(id)
		CROSS JOIN LATERAL unnest(int8multirange(int8range(w.start_ns,w.end_ns)) -
			COALESCE(parts.covered,'{}'::int8multirange)) AS edge(span)
		JOIN ` + buckets + ` ON b.utc_day=w.day/86400
		CROSS JOIN LATERAL (SELECT int8range((b.start_s-w.day)*1000000000,(b.end_s-w.day)*1000000000) AS span) civil
		WHERE edge.span && civil.span
	)`
}

func usageSegmentSummarySource(scope, participantFilter string) string {
	// Resolve compact bounds first and extract the selected payloads once per capture.
	return `SELECT c.account_id,selected.participant_id,selected.basis,selected.participant_id IS NOT NULL AS assigned,
		selected.bucket,selected.request_count,` + strings.Join(usageMeasures, ",") + `
		FROM (SELECT id,jsonb_build_object(
			'blocks',COALESCE(jsonb_agg(low) FILTER (WHERE whole_block),'[]'::jsonb),
			'pieces',COALESCE(jsonb_agg(low) FILTER (WHERE whole_block IS NOT TRUE),'[]'::jsonb)
		) AS wanted FROM covered_parts GROUP BY id) target
		JOIN usage_captures c ON c.id=target.id
		JOIN usage_projection_progress p ON p.capture_id=c.id
		CROSS JOIN LATERAL (
			SELECT a.participant_id,a.basis,part.bucket,sum(a.request_count) AS request_count,` + usageSummaryMeasures() + `
			FROM jsonb_path_query(p.segment_summary,
				'$[*] ? ((@.whole_block == true && @.low == $blocks[*]) ||
					((!exists(@.whole_block) || @.whole_block == false || @.whole_block == null) && @.low == $pieces[*]))',
				target.wanted) AS stored(value)
			JOIN covered_parts part ON part.id=target.id AND part.low=(stored.value->>'low')::bigint
				AND part.whole_block IS NOT DISTINCT FROM (stored.value->>'whole_block')::boolean
			CROSS JOIN LATERAL jsonb_to_recordset(stored.value->'summary') AS a(` + usageSummaryFields() + `)
			WHERE ` + scope + participantFilter + `
			GROUP BY a.participant_id,a.basis,part.bucket
		) selected`
}

func usageSegmentEdgeSource(scope, participantFilter string) string {
	// Look up only the clipped facts. A hash join can read a whole day's attributions for a single edge.
	return `SELECT c.account_id,clipped.participant_id,clipped.basis,clipped.participant_id IS NOT NULL AS assigned,
		target.bucket,clipped.request_count,` + strings.Join(usageMeasures, ",") + `
		FROM edge_spans target JOIN usage_captures c ON c.id=target.id
		CROSS JOIN LATERAL (SELECT a.participant_id,a.basis,count(*) AS request_count,` + usageSummaryMeasures() + `
			FROM usage_fact_projections p
			CROSS JOIN LATERAL (SELECT participant_id,basis FROM usage_attributions
				WHERE capture_id=p.capture_id AND upstream_id=p.upstream_id LIMIT 1) a
			WHERE p.capture_id=target.id
				AND (p.created_seconds,p.created_nanoseconds)>=(target.day+lower(target.span)/1000000000,(lower(target.span)%1000000000)::integer)
				AND (p.created_seconds,p.created_nanoseconds)<(target.day+upper(target.span)/1000000000,(upper(target.span)%1000000000)::integer)
				AND ` + scope + participantFilter + ` GROUP BY a.participant_id,a.basis) clipped`
}
