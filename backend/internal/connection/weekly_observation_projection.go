package connection

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

type weeklyCheckpoint struct {
	Management  string `json:"-"`
	Complete    bool   `json:"-"`
	Scanned     bool
	HasPoints   bool
	ValidFrom   time.Time
	NextCheck   *time.Time
	LatestAt    time.Time
	EarliestEnd time.Time
	LatestEnd   time.Time
	PreviousEnd *time.Time
	Period      *ObservationPeriod
	Observation *NativeWeeklyPoint
	Samples     []NativeWeeklyPoint
	Compressed  bool
}

type weeklyMembership struct {
	account    string
	generation int64
	latestAt   time.Time
}

func (p nativeWeeklyPlan) includesSaved(ctx context.Context, tx pgx.Tx, old nativeWeeklyPlan, completed bool) (bool, error) {
	if completed && p.matchesCompletedBinding(old.Binding) {
		old.Binding = p.Binding
	}
	if p.includes(old) {
		return true, nil
	}
	if p.projection == nil || !p.matches(old) {
		return false, nil
	}
	ids := make([]int64, 0, len(old.Points))
	for _, point := range old.Points {
		id, err := strconv.ParseInt(point.ID, 10, 64)
		if err != nil || point.At.After(p.projection.latestAt) {
			return false, nil
		}
		ids = append(ids, id)
	}
	rows, err := tx.Query(ctx, `SELECT observation_id::text,observed_seconds,observed_nanoseconds,used_percent
		FROM weekly_observation_projections WHERE account_id=$1 AND qualified_generation=$2 AND NOT excluded
		AND observation_id=ANY($3::bigint[])`, p.projection.account, p.projection.generation, ids)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	matched := make(map[string]NativeWeeklyPoint, len(ids))
	for rows.Next() {
		var point NativeWeeklyPoint
		var seconds, nanoseconds int64
		if err := rows.Scan(&point.ID, &seconds, &nanoseconds, &point.UsedPercent); err != nil {
			return false, err
		}
		point.At = time.Unix(seconds, nanoseconds).UTC()
		matched[point.ID] = point
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, point := range old.Points {
		if !sameWeeklyPoint(point, matched[point.ID]) {
			return false, nil
		}
	}
	return true, nil
}

func (c weeklyCheckpoint) validAt(at time.Time) bool {
	return !at.Before(c.ValidFrom) && (c.NextCheck == nil || at.Before(*c.NextCheck))
}

func (c *weeklyCheckpoint) checkAt(at time.Time) {
	if c.NextCheck == nil || at.Before(*c.NextCheck) {
		c.NextCheck = &at
	}
}

func readWeeklyCheckpoint(ctx context.Context, tx pgx.Tx, a storedAccount, now time.Time) (weeklyCheckpoint, *weeklyMembership, error) {
	var state weeklyCheckpoint
	var generation int64
	var body []byte
	err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT revision FROM observation_management WHERE account_id=$1),1)::text,
		COALESCE(p.complete,false),COALESCE(p.generation,0),CASE WHEN p.source_id=$2 THEN p.checkpoint END
		FROM (SELECT $1::text AS id) a LEFT JOIN weekly_observation_checkpoints p ON p.account_id=a.id`,
		a.ID, a.SourceID).Scan(&state.Management, &state.Complete, &generation, &body)
	if err != nil || !state.Complete || body == nil {
		return state, nil, err
	}
	if err := json.Unmarshal(body, &state); err != nil {
		return state, nil, err
	}
	if !state.validAt(now) {
		return state, nil, nil
	}
	return state, &weeklyMembership{a.ID, generation, state.LatestAt}, nil
}

type projectedWeeklyObservation struct {
	id              int64
	account, source string
	receivedAt      time.Time
	excluded        bool
	point           weeklyPoint
}

func copyWeeklyProjections(ctx context.Context, tx pgx.Tx, rows []projectedWeeklyObservation) error {
	if len(rows) == 0 {
		return nil
	}
	_, err := tx.CopyFrom(ctx, pgx.Identifier{"weekly_observation_projections"}, []string{
		"observation_id", "account_id", "source_id", "received_at", "excluded",
		"observed_seconds", "observed_nanoseconds", "period_start_seconds", "period_start_nanoseconds", "period_start_offset",
		"period_end_seconds", "period_end_nanoseconds", "period_end_offset", "used_percent",
	}, pgx.CopyFromSlice(len(rows), func(i int) ([]any, error) {
		row := rows[i]
		values := []any{row.id, row.account, row.source, row.receivedAt, row.excluded}
		p := row.point
		if p.period == nil {
			return append(values, nil, nil, nil, nil, nil, nil, nil, nil, nil), nil
		}
		start, end := p.period.StartAt, p.period.EndAt
		_, startOffset := start.Zone()
		_, endOffset := end.Zone()
		return append(values, p.At.Unix(), int32(p.At.Nanosecond()),
			start.Unix(), int32(start.Nanosecond()), int32(startOffset),
			end.Unix(), int32(end.Nanosecond()), int32(endOffset), p.UsedPercent), nil
	}))
	return err
}

func recordWeeklyProjection(ctx context.Context, tx pgx.Tx, id int64, job CollectionJob, snapshot QuotaSnapshot) error {
	point := weeklyObservation(strconv.FormatInt(id, 10), snapshot)
	if err := copyWeeklyProjections(ctx, tx, []projectedWeeklyObservation{{id, job.AccountID, job.SourceID, snapshot.ReceivedAt, false, point}}); err != nil {
		return err
	}
	var generation int64
	var body []byte
	err := tx.QueryRow(ctx, `SELECT generation,checkpoint FROM weekly_observation_checkpoints
		WHERE account_id=$1 AND source_id=$2 AND complete AND checkpoint IS NOT NULL FOR UPDATE`,
		job.AccountID, job.SourceID).Scan(&generation, &body)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var state weeklyCheckpoint
	if err := json.Unmarshal(body, &state); err != nil {
		return err
	}
	advanced, qualified := state.advance(point, snapshot.ReceivedAt)
	if !advanced {
		return invalidateWeeklyCheckpoint(ctx, tx, job.AccountID)
	}
	if qualified {
		if _, err := tx.Exec(ctx, `UPDATE weekly_observation_projections SET qualified_generation=$2 WHERE observation_id=$1`, id, generation); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE weekly_observation_checkpoints SET checkpoint=$2,next_check=$3 WHERE account_id=$1`,
		job.AccountID, state, state.NextCheck)
	return err
}

func (c *weeklyCheckpoint) advance(point weeklyPoint, receivedAt time.Time) (advanced, qualified bool) {
	// Both ends of the suffix must still join, and its predecessor must still be excluded.
	if point.period == nil || c.Observation == nil || !c.validAt(receivedAt) ||
		!point.At.After(c.LatestAt) || !joinsWeeklySuffix(c.EarliestEnd, point) ||
		!joinsWeeklySuffix(c.LatestEnd, point) || c.PreviousEnd != nil && joinsWeeklySuffix(*c.PreviousEnd, point) {
		return false, false
	}
	// An older request clock must continue to exclude this newly admitted source instant.
	c.ValidFrom = maxTime(c.ValidFrom, point.At)
	c.LatestAt = point.At
	if point.period.EndAt.Before(c.EarliestEnd) {
		c.EarliestEnd = point.period.EndAt
	}
	c.LatestEnd = maxTime(c.LatestEnd, point.period.EndAt)
	c.checkAt(receivedAt.Add(nativeWeek + time.Microsecond))
	current, _ := new(big.Rat).SetString(c.Observation.UsedPercent)
	if point.value.Cmp(current) < 0 {
		return true, false
	}
	c.Observation = &point.NativeWeeklyPoint
	if point.value.Sign() == 0 || !point.At.After(c.Period.StartAt) {
		return true, false
	}
	if len(c.Samples) == 0 || c.Samples[len(c.Samples)-1].UsedPercent != point.UsedPercent {
		c.Samples = append(c.Samples, point.NativeWeeklyPoint)
		if c.Compressed || len(c.Samples) > nativeWeeklyPointLimit {
			c.Samples = compressWeeklySamples(c.Samples, c.Period.StartAt)
			c.Compressed = true
		}
	}
	return true, true
}

func invalidateWeeklyCheckpoint(ctx context.Context, tx pgx.Tx, account string) error {
	_, err := tx.Exec(ctx, `UPDATE weekly_observation_checkpoints SET checkpoint=NULL,next_check=NULL WHERE account_id=$1`, account)
	return err
}

func readWeeklyProjection(ctx context.Context, tx pgx.Tx, account, source string, now time.Time) ([]weeklyPoint, weeklyCheckpoint, error) {
	state := weeklyCheckpoint{ValidFrom: now}
	rows, err := tx.Query(ctx, `SELECT observation_id::text,received_at,used_percent,
		observed_seconds,observed_nanoseconds,period_start_seconds,period_start_nanoseconds,period_start_offset,
		period_end_seconds,period_end_nanoseconds,period_end_offset
		FROM weekly_observation_projections p WHERE account_id=$1 AND source_id=$2 AND NOT excluded
		AND received_at >= $3 ORDER BY p.observation_id`, account, source, now.Add(-nativeWeek))
	if err != nil {
		return nil, state, err
	}
	defer rows.Close()
	var points []weeklyPoint
	for rows.Next() {
		var id string
		var received time.Time
		var pct *string
		var atSeconds, atNanos, startSeconds, startNanos, startOffset, endSeconds, endNanos, endOffset *int64
		if err := rows.Scan(&id, &received, &pct, &atSeconds, &atNanos, &startSeconds, &startNanos, &startOffset,
			&endSeconds, &endNanos, &endOffset); err != nil {
			return nil, state, err
		}
		state.Scanned = true
		state.checkAt(received.Add(nativeWeek + time.Microsecond))
		if pct == nil {
			continue
		}
		at := time.Unix(*atSeconds, *atNanos).UTC()
		if at.After(now) {
			state.checkAt(at)
			continue
		}
		state.LatestAt = maxTime(state.LatestAt, at)
		period := &ObservationPeriod{
			Kind: "seven_day", StartAt: weeklyPeriodTime(*startSeconds, *startNanos, *startOffset),
			EndAt:           weeklyPeriodTime(*endSeconds, *endNanos, *endOffset),
			DurationSeconds: "604800", Basis: "native_reset_and_duration",
		}
		value, ok := new(big.Rat).SetString(*pct)
		if !ok {
			return nil, state, errors.New("invalid projected quota proportion")
		}
		points = append(points, weeklyPoint{NativeWeeklyPoint{id, at, *pct}, period, value})
	}
	state.HasPoints = len(points) != 0
	return points, state, rows.Err()
}

func weeklyPeriodTime(seconds, nanoseconds, offset int64) time.Time {
	at := time.Unix(seconds, nanoseconds).UTC()
	if offset == 0 {
		return at
	}
	// The serialized period contributes to existing plan keys.
	return at.In(time.FixedZone("", int(offset)))
}

func backfillWeeklyProjection(ctx context.Context, tx pgx.Tx) (bool, error) {
	const batchSize = 512
	var account string
	var after int64
	err := tx.QueryRow(ctx, `SELECT a.id,COALESCE(p.after_id,0) FROM managed_accounts a
		LEFT JOIN weekly_observation_checkpoints p ON p.account_id=a.id
		WHERE p.complete IS DISTINCT FROM true ORDER BY a.id LIMIT 1 FOR UPDATE OF a SKIP LOCKED`).
		Scan(&account, &after)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	rows, err := tx.Query(ctx, `SELECT q.id,j.source_id,q.received_at,q.snapshot,
		COALESCE((SELECT action='exclude' FROM observation_changes WHERE observation_id=q.id ORDER BY id DESC LIMIT 1),false)
		FROM quota_observations q JOIN collection_jobs j ON j.id=q.job_id
		WHERE q.account_id=$1 AND q.id>$2 AND j.source_mode='passive' AND j.state='succeeded' AND j.reason='VERIFIED_PASSIVE_SNAPSHOT'
		AND NOT EXISTS(SELECT 1 FROM weekly_observation_projections p WHERE p.observation_id=q.id)
		ORDER BY q.id LIMIT $3`, account, after, batchSize)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var entries []projectedWeeklyObservation
	for rows.Next() {
		var snapshot QuotaSnapshot
		entry := projectedWeeklyObservation{account: account}
		if err := rows.Scan(&entry.id, &entry.source, &entry.receivedAt, &snapshot, &entry.excluded); err != nil {
			return false, err
		}
		entry.point = weeklyObservation(strconv.FormatInt(entry.id, 10), snapshot)
		entries = append(entries, entry)
		after = entry.id
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if err := copyWeeklyProjections(ctx, tx, entries); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO weekly_observation_checkpoints(account_id,after_id,complete) VALUES ($1,$2,$3)
		ON CONFLICT (account_id) DO UPDATE SET after_id=EXCLUDED.after_id,complete=EXCLUDED.complete`,
		account, after, len(entries) < batchSize)
	return err == nil, err
}

func rebuildWeeklyCheckpoint(ctx context.Context, tx pgx.Tx, now time.Time) (bool, error) {
	var account, source string
	var generation int64
	err := tx.QueryRow(ctx, `SELECT a.id,a.source_id,p.generation+1 FROM managed_accounts a
		JOIN weekly_observation_checkpoints p ON p.account_id=a.id
		WHERE p.complete AND (p.checkpoint IS NULL OR p.source_id<>a.source_id OR p.next_check<=$1)
		ORDER BY a.id LIMIT 1 FOR UPDATE OF a SKIP LOCKED`, now).Scan(&account, &source, &generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	points, state, err := readWeeklyProjection(ctx, tx, account, source, now)
	if err != nil {
		return false, err
	}
	suffix, previousEnd := weeklyCycleSuffix(points)
	period, qualified, current := reduceWeeklyCycle(suffix)
	state.Observation, state.Period = current, period
	if len(suffix) != 0 {
		state.EarliestEnd = suffix[0].period.EndAt
		state.LatestEnd = state.EarliestEnd
		state.PreviousEnd = previousEnd
		for _, point := range suffix {
			if point.period.EndAt.Before(state.EarliestEnd) {
				state.EarliestEnd = point.period.EndAt
			}
			state.LatestEnd = maxTime(state.LatestEnd, point.period.EndAt)
		}
	}
	if len(qualified) != 0 {
		state.Samples = sampleWeeklyPoints(qualified, period.StartAt)
		ids := make([]int64, 0, len(qualified))
		var distinct int
		var previous string
		for _, point := range qualified {
			id, err := strconv.ParseInt(point.ID, 10, 64)
			if err != nil {
				return false, err
			}
			ids = append(ids, id)
			if point.UsedPercent != previous {
				previous = point.UsedPercent
				distinct++
			}
		}
		state.Compressed = distinct > nativeWeeklyPointLimit
		if _, err := tx.Exec(ctx, `UPDATE weekly_observation_projections SET qualified_generation=$2
			WHERE observation_id=ANY($1::bigint[])`, ids, generation); err != nil {
			return false, err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE weekly_observation_checkpoints SET generation=$2,source_id=$3,next_check=$4,checkpoint=$5
		WHERE account_id=$1`, account, generation, source, state.NextCheck, state)
	return err == nil, err
}
