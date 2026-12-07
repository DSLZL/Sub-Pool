package connection

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/auth"
)

func readAttributedUsageFacts(ctx context.Context, tx pgx.Tx, access auth.Access, input AttributedUsageQuery, ids []int64,
	location *time.Location, result AttributedUsageView, windows map[string][]UsageSelection) (AttributedUsageView, error) {
	hasTemporary, err := projectUsageForRead(ctx, tx, ids)
	if err != nil {
		return AttributedUsageView{}, err
	}
	result, err = readProjectedUsage(ctx, tx, access, input, ids, location, result, windows, hasTemporary)
	if err == nil {
		result.Summary.roundMoney()
		result.Assigned.roundMoney()
		result.Unassigned.roundMoney()
		for i := range result.Groups {
			result.Groups[i].roundMoney()
		}
		for i := range result.KeyGroups {
			result.KeyGroups[i].roundMoney()
		}
		// A civil day can span disjoint buckets. Charts sum those spans before rounding.
		for i := range result.participantUsage {
			result.participantUsage[i].Summary.roundMoney()
		}
	}
	return result, err
}

type projectedUsageSummary struct {
	Kind          string  `json:"kind"`
	AccountID     *string `json:"account_id"`
	ParticipantID *string `json:"participant_id"`
	Basis         *string `json:"basis"`
	APIKeyID      *string `json:"api_key_id"`
	Bucket        *int64  `json:"bucket"`
	UsageSummary
}

func readProjectedUsage(ctx context.Context, tx pgx.Tx, access auth.Access, input AttributedUsageQuery, ids []int64,
	location *time.Location, result AttributedUsageView, windows map[string][]UsageSelection, hasTemporary bool) (AttributedUsageView, error) {
	scope, args, err := access.ScopeSQL(pgx.Identifier{"c", "account_id"}, pgx.Identifier{"a", "participant_id"}, 2)
	if err != nil {
		return AttributedUsageView{}, err
	}
	args = append([]any{ids}, args...)
	param := func(value any, cast string) string {
		args = append(args, value)
		return "$" + strconv.Itoa(len(args)) + "::" + cast
	}
	projection := usageProjectionTable
	if hasTemporary {
		temporary := pgx.Identifier{"pg_temp", usageReadProjectionTable}.Sanitize()
		// Backfill may finish a batch while this request is preparing the same facts.
		projection = "(SELECT * FROM " + usageProjectionTable + " UNION ALL SELECT r.* FROM " + temporary +
			" r WHERE NOT EXISTS (SELECT FROM " + usageProjectionTable + " p WHERE p.capture_id=r.capture_id AND p.upstream_id=r.upstream_id))"
	}
	predicate := "p.capture_id=ANY($1::bigint[]) AND " + scope
	participantFilter := ""
	if input.ParticipantID != "" {
		participantFilter = " AND a.participant_id=" + param(input.ParticipantID, "text")
		predicate += participantFilter
	}
	if input.Model != "" {
		predicate += " AND p.model=" + param(input.Model, "text")
	}
	if input.APIKeyID != "" {
		key, err := strconv.ParseInt(input.APIKeyID, 10, 64)
		if err != nil {
			return AttributedUsageView{}, err
		}
		predicate += " AND p.api_key_id=" + param(key, "bigint")
	}
	const instant = "(p.created_seconds,p.created_nanoseconds)"
	if result.QueryStartAt != nil {
		bound := func(at time.Time) string {
			return "(" + param(at.Unix(), "bigint") + "," + param(int32(at.Nanosecond()), "integer") + ")"
		}
		predicate += " AND " + instant + ">=" + bound(*result.QueryStartAt) + " AND " + instant + "<" + bound(*result.QueryEndAt)
	}
	duplicate := "false"
	duplicateCandidates := ""
	if windows != nil {
		var captures, begins, ends []int64
		var beginNS, endNS []int32
		for capture, periods := range windows {
			id, err := strconv.ParseInt(capture, 10, 64)
			if err != nil {
				return AttributedUsageView{}, err
			}
			for _, period := range periods {
				captures = append(captures, id)
				begins = append(begins, period.StartAt.Unix())
				ends = append(ends, period.EndAt.Unix())
				beginNS = append(beginNS, int32(period.StartAt.Nanosecond()))
				endNS = append(endNS, int32(period.EndAt.Nanosecond()))
			}
		}
		windowTable := "unnest(" + strings.Join([]string{param(captures, "bigint[]"), param(begins, "bigint[]"),
			param(beginNS, "integer[]"), param(ends, "bigint[]"), param(endNS, "integer[]")}, ",") +
			") AS w(capture_id,start_s,start_ns,end_s,end_ns)"
		predicate += " AND EXISTS (SELECT 1 FROM " + windowTable + " WHERE w.capture_id=p.capture_id AND " +
			instant + ">=(w.start_s,w.start_ns) AND " + instant + "<(w.end_s,w.end_ns))"
		if len(ids) > 1 {
			// Disjoint native ID ranges cannot repeat a fact, even if their time windows overlap.
			duplicateCandidates = `, ranges AS MATERIALIZED (
				SELECT c.id,c.account_id,
					(SELECT upstream_id FROM usage_capture_facts WHERE capture_id=c.id ORDER BY upstream_id LIMIT 1) AS low,
					(SELECT upstream_id FROM usage_capture_facts WHERE capture_id=c.id ORDER BY upstream_id DESC LIMIT 1) AS high
				FROM usage_captures c WHERE c.id=ANY($1::bigint[])
			), candidates AS MATERIALIZED (
				SELECT DISTINCT a.id FROM ranges a JOIN ranges b ON a.account_id=b.account_id
				AND a.id<>b.id AND a.low<=b.high AND b.low<=a.high
			)`
			duplicate = `CASE WHEN EXISTS (SELECT FROM candidates) THEN
				EXISTS (SELECT FROM matched m JOIN candidates c ON c.id=m.capture_id
				GROUP BY m.account_id,m.upstream_id HAVING count(*)>1) ELSE false END`
		}
	}

	bucket := "(m.created_seconds/3600)*3600"
	bucketTable, bucketJoin := "", ""
	summarySource := "matched m"
	summaryCTEs := ""
	requestCount := "count(*)"
	var bucketEnds map[int64]int64
	var ready map[int64]int64
	var segments map[int64]usageSegmentWindow
	if input.Grain != "hour" {
		days, begins, ends, labels := usageBucketBounds(result.StartAt, result.EndAt, input.Grain, location)
		bucketEnds = labels
		if !hasTemporary && windows != nil && input.Model == "" && input.APIKeyID == "" {
			ready, segments, err = readyUsageDaySummaries(ctx, tx, ids, windows, labels)
			if err != nil {
				return AttributedUsageView{}, err
			}
		}
		if len(ready) < len(ids) {
			bucket = "b.start_s"
			bucketTable = "unnest(" + strings.Join([]string{param(days, "bigint[]"), param(begins, "bigint[]"), param(ends, "bigint[]")}, ",") + ") AS b(utc_day,start_s,end_s)"
			bucketJoin = " LEFT JOIN " + bucketTable + " ON m.created_seconds/86400=b.utc_day AND m.created_seconds>=b.start_s AND m.created_seconds<b.end_s"
		}
	}
	if len(ready) > 0 || len(segments) > 0 {
		var summaryIDs, summaryBuckets, rawIDs []int64
		var segmentIDs, segmentDays, segmentStarts, segmentEnds []int64
		for _, id := range ids {
			if bucket, ok := ready[id]; ok {
				summaryIDs, summaryBuckets = append(summaryIDs, id), append(summaryBuckets, bucket)
			} else if window, ok := segments[id]; ok {
				segmentIDs = append(segmentIDs, id)
				segmentDays, segmentStarts, segmentEnds = append(segmentDays, window.day), append(segmentStarts, window.start), append(segmentEnds, window.end)
			} else {
				rawIDs = append(rawIDs, id)
			}
		}
		const columns = "account_id,participant_id,basis,assigned"
		measures := strings.Join(usageMeasures, ",")
		var sources []string
		if len(summaryIDs) > 0 {
			daily := usageDaySummarySource(param(summaryIDs, "bigint[]"), param(summaryBuckets, "bigint[]"), scope, participantFilter)
			sources = append(sources, "SELECT "+columns+",m.bucket,request_count,"+measures+" FROM "+daily)
		}
		if len(segmentIDs) > 0 {
			segmentWindows := "unnest(" + strings.Join([]string{param(segmentIDs, "bigint[]"), param(segmentDays, "bigint[]"),
				param(segmentStarts, "bigint[]"), param(segmentEnds, "bigint[]")}, ",") + ") AS w(id,day,start_ns,end_ns)"
			summaryCTEs = usageSegmentCTEs(segmentWindows, bucketTable)
			sources = append(sources, usageSegmentSummarySource(scope, participantFilter), usageSegmentEdgeSource(scope, participantFilter))
		}
		if len(rawIDs) > 0 {
			sources = append(sources, `SELECT clipped.* FROM unnest(`+param(rawIDs, "bigint[]")+`) target(id)
				CROSS JOIN LATERAL (SELECT `+columns+`,`+bucket+`,count(*) AS request_count,`+usageSummaryMeasures()+`
				FROM matched m`+bucketJoin+` WHERE m.capture_id=target.id GROUP BY `+columns+`,`+bucket+`) clipped`)
		} else {
			// The planner still costs fallback fact scans when summaries cover every capture.
			if _, err := tx.Exec(ctx, "SET LOCAL jit = off"); err != nil {
				return AttributedUsageView{}, err
			}
		}
		summarySource = "(" + strings.Join(sources, " UNION ALL ") + ") m"
		bucket, bucketJoin = "m.bucket", ""
		requestCount = "COALESCE(sum(request_count),0)"
	}
	grouping := "(),(assigned),(account_id,participant_id,basis),(" + bucket + ")"
	bucketLabel, participantLabel := "", ""
	if input.participantBreakdown != "" {
		grouping += ",(participant_id)"
		participantLabel = " WHEN GROUPING(participant_id)=0 THEN 'participant'"
	}
	if input.participantBreakdown == "day" {
		grouping += ",(participant_id," + bucket + ")"
		bucketLabel = "WHEN GROUPING(participant_id)=0 AND GROUPING(" + bucket + ")=0 THEN 'participant_bucket' "
	}
	keyColumn, keyLabel := "NULL::text", ""
	if result.History != nil && windows == nil {
		grouping += ",(account_id,participant_id,basis,api_key_id)"
		keyColumn = "api_key_id::text"
		keyLabel = " WHEN GROUPING(api_key_id)=0 THEN 'key'"
	}
	metrics := make([]string, 0, len(usageMeasures))
	for _, measure := range usageMeasures {
		metrics = append(metrics, "'"+measure+"',CASE WHEN count("+measure+")=count(*) THEN sum("+measure+")::text END")
	}
	afterCapture, afterFact, _ := attributionCursor(input.After)
	page := " '[]'::jsonb"
	if input.Limit > 0 {
		afterCaptureArg, afterFactArg := param(afterCapture, "bigint"), param(afterFact, "bigint")
		pageLimit := param(input.Limit+1, "integer")
		// Only visit later captures when earlier ones have not already filled the page.
		page = `COALESCE((WITH RECURSIVE ordered AS MATERIALIZED (
				SELECT array_agg(id ORDER BY id) AS ids FROM unnest($1::bigint[]) AS captures(id) WHERE id>=` + afterCaptureArg + `
			), pages(position,seen,capture_id,ids) AS (
				SELECT 0,0,0::bigint,'{}'::bigint[]
				UNION ALL
				SELECT prev.position+1,prev.seen+cardinality(found.ids),c.id,found.ids
				FROM pages prev CROSS JOIN ordered
				CROSS JOIN LATERAL (SELECT ordered.ids[prev.position+1] AS id) c
				CROSS JOIN LATERAL (SELECT ARRAY(SELECT upstream_id FROM matched WHERE capture_id=c.id
					AND upstream_id>(CASE WHEN c.id=` + afterCaptureArg + ` THEN ` + afterFactArg + ` ELSE 0 END)
					ORDER BY upstream_id LIMIT (` + pageLimit + `-prev.seen)) AS ids) found
				WHERE c.id IS NOT NULL AND prev.seen<` + pageLimit + `
			)
			SELECT jsonb_agg(jsonb_build_object('capture_id',f.capture_id::text,'account_id',c.account_id,
				'attribution',jsonb_build_object('participant_id',a.participant_id,'binding_id',a.binding_id::text,
					'participant_name',a.participant_name,'basis',a.basis),'fact',f.fact) ORDER BY f.capture_id,f.upstream_id)
			FROM pages p CROSS JOIN LATERAL unnest(p.ids) AS item(upstream_id)
			JOIN usage_capture_facts f ON f.capture_id=p.capture_id AND f.upstream_id=item.upstream_id
			JOIN usage_attributions a ON a.capture_id=f.capture_id AND a.upstream_id=f.upstream_id
			JOIN usage_captures c ON c.id=f.capture_id), '[]'::jsonb)`
	}

	// One statement keeps totals, duplicates and page selection on the same snapshot.
	query := `WITH matched AS NOT MATERIALIZED (
		SELECT p.*,a.participant_id,a.binding_id,a.participant_name,a.basis,a.participant_id IS NOT NULL AS assigned
		FROM ` + projection + ` p JOIN usage_captures c ON c.id=p.capture_id
		JOIN usage_attributions a USING(capture_id,upstream_id) WHERE ` + predicate + `
	)` + duplicateCandidates + summaryCTEs + `, summaries AS (
		SELECT CASE ` + bucketLabel + `WHEN GROUPING(` + bucket + `)=0 THEN 'bucket'` + keyLabel + `
			WHEN GROUPING(account_id)=0 THEN 'group'` + participantLabel + ` WHEN GROUPING(assigned)=0 THEN
				CASE WHEN assigned THEN 'assigned' ELSE 'unassigned' END ELSE 'total' END AS kind,
			account_id,participant_id,basis,` + keyColumn + ` AS api_key_id,` + bucket + ` AS bucket,
			(` + requestCount + `)::text AS request_count,jsonb_build_object(` + strings.Join(metrics, ",") + `) AS metrics
		FROM ` + summarySource + bucketJoin + ` GROUP BY GROUPING SETS ( ` + grouping + ` )
	)
	SELECT ` + duplicate + `,(SELECT jsonb_agg(summaries) FROM summaries),` + page

	var repeated bool
	var summaries []projectedUsageSummary
	if err := tx.QueryRow(ctx, query, args...).Scan(&repeated, &summaries, &result.Records); err != nil {
		return AttributedUsageView{}, err
	}
	if repeated {
		return AttributedUsageView{}, auth.ErrConflict
	}

	result.Assigned = summarizeUsage(nil)
	if access.AllData {
		empty := summarizeUsage(nil)
		result.Unassigned = &empty
	}
	result.Buckets = []UsageBucket{}
	bucketStart, bucketEnd := result.StartAt, result.EndAt
	if result.QueryStartAt != nil {
		bucketStart = maxTime(bucketStart, *result.QueryStartAt)
		if result.QueryEndAt.Before(bucketEnd) {
			bucketEnd = *result.QueryEndAt
		}
	}
	participants := map[string]RecordedParticipantUsage{}
	for _, row := range summaries {
		for name, value := range row.Metrics {
			if value != nil && strings.Contains(*value, ".") {
				text := strings.TrimSuffix(strings.TrimRight(*value, "0"), ".")
				row.Metrics[name] = &text
			}
		}
		switch row.Kind {
		case "total":
			result.Summary = row.UsageSummary
		case "assigned":
			result.Assigned = row.UsageSummary
		case "unassigned":
			if access.AllData {
				sum := row.UsageSummary
				result.Unassigned = &sum
			}
		case "group", "key":
			group := AttributedUsageGroup{AccountID: *row.AccountID, ParticipantID: row.ParticipantID,
				Basis: *row.Basis, UsageSummary: row.UsageSummary}
			if row.Kind == "group" {
				result.Groups = append(result.Groups, group)
			} else {
				result.KeyGroups = append(result.KeyGroups, AttributedUsageKeyGroup{AttributedUsageGroup: group, APIKeyID: row.APIKeyID})
			}
		case "participant":
			if row.ParticipantID != nil {
				id := *row.ParticipantID
				part := participants[id]
				part.ParticipantID, part.Summary = id, row.UsageSummary
				participants[id] = part
			}
		case "bucket", "participant_bucket":
			if row.Bucket == nil {
				continue
			}
			end := *row.Bucket + 3600
			if bucketEnds != nil {
				end = bucketEnds[*row.Bucket]
			}
			from, to := maxTime(bucketStart, time.Unix(*row.Bucket, 0).UTC()), time.Unix(end, 0).UTC()
			if to.After(bucketEnd) {
				to = bucketEnd
			}
			bucket := UsageBucket{StartAt: from, EndAt: to, UsageSummary: row.UsageSummary}
			if row.Kind == "bucket" {
				result.Buckets = append(result.Buckets, bucket)
			} else if row.ParticipantID != nil {
				id := *row.ParticipantID
				part := participants[id]
				part.Buckets = append(part.Buckets, bucket)
				participants[id] = part
			}
		}
	}
	sort.Slice(result.Buckets, func(i, j int) bool { return result.Buckets[i].StartAt.Before(result.Buckets[j].StartAt) })
	for _, part := range participants {
		sort.Slice(part.Buckets, func(i, j int) bool { return part.Buckets[i].StartAt.Before(part.Buckets[j].StartAt) })
		result.participantUsage = append(result.participantUsage, part)
	}
	sort.Slice(result.participantUsage, func(i, j int) bool {
		return result.participantUsage[i].ParticipantID < result.participantUsage[j].ParticipantID
	})
	sort.Slice(result.Groups, func(i, j int) bool { return usageGroupKey(result.Groups[i]) < usageGroupKey(result.Groups[j]) })
	sort.Slice(result.KeyGroups, func(i, j int) bool {
		a, b := result.KeyGroups[i], result.KeyGroups[j]
		return usageGroupKey(a.AttributedUsageGroup)+":"+usageValue(a.APIKeyID) < usageGroupKey(b.AttributedUsageGroup)+":"+usageValue(b.APIKeyID)
	})
	if len(result.Records) > input.Limit {
		result.Records = result.Records[:input.Limit]
		last := result.Records[input.Limit-1]
		next := last.CaptureID + "." + last.Fact.ID
		result.NextAfter = &next
	}
	return result, nil
}

func usageValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func usageGroupKey(group AttributedUsageGroup) string {
	return group.AccountID + ":" + usageValue(group.ParticipantID) + ":" + group.Basis
}

func usageBucketBounds(start, end time.Time, grain string, location *time.Location) (days, begins, ends []int64, labels map[int64]int64) {
	labels = make(map[int64]int64)
	from, through := start.UTC().Add(-48*time.Hour), end.UTC().Add(48*time.Hour)
	date := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	if grain == "month" {
		date = date.AddDate(0, 0, 1-date.Day())
	}
	for !date.After(through) {
		for _, period := range usageCalendarPeriods(date, grain, location) {
			low, high := period.start.Unix(), period.end.Unix()
			labels[low] = high
			for at := period.start.Truncate(24 * time.Hour); at.Before(period.end); at = at.Add(24 * time.Hour) {
				days = append(days, at.Unix()/86400)
				begins, ends = append(begins, low), append(ends, high)
			}
		}
		if grain == "month" {
			date = date.AddDate(0, 1, 0)
		} else {
			date = date.AddDate(0, 0, 1)
		}
	}
	return days, begins, ends, labels
}
