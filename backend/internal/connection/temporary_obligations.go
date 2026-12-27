package connection

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

func temporaryObligations(ctx context.Context, tx pgx.Tx, source *string, participants []string) (bool, error) {
	var now time.Time
	var activeRounds []string
	var carry bool
	err := tx.QueryRow(ctx, `WITH checked AS (
 SELECT clock_timestamp() AS instant
 ), rounds AS (
 SELECT r.id,r.started_at,r.deadline FROM temporary_rounds r
 WHERE ($1::text IS NULL OR r.snapshot->'scope'->>'source_id'=$1)
 AND ($2::text[] IS NULL OR EXISTS(
  SELECT 1 FROM jsonb_array_elements(r.snapshot->'scope'->'wallets') w WHERE w->>'participant_id'=ANY($2)))
 ), settlements AS (
 SELECT DISTINCT ON(e.round_id,e.account_id) e.* FROM temporary_events e JOIN rounds r ON r.id=e.round_id
 WHERE e.kind='settlement' ORDER BY e.round_id,e.account_id,e.id DESC
 ), rights AS (
 SELECT s.account_id, a.key AS participant_id, s.snapshot->'next_period' AS period, a.value::numeric AS delta
 FROM settlements s CROSS JOIN LATERAL jsonb_each_text(s.snapshot->'adjustments') a
 WHERE s.snapshot->>'state'='settled'
 UNION ALL
 SELECT e.account_id,e.snapshot->>'participant_id',e.snapshot->'period',(e.snapshot->>'delta')::numeric
 FROM temporary_events e JOIN rounds r ON r.id=e.round_id WHERE e.kind='rights'
 )
 SELECT checked.instant, ARRAY(
 SELECT r.id FROM rounds r LEFT JOIN temporary_exits x ON x.round_id=r.id
 WHERE r.started_at<=checked.instant AND r.deadline>checked.instant
 AND (x.round_id IS NULL OR x.exited_at>checked.instant)
 ), EXISTS(SELECT 1 FROM allowance_rounds
 WHERE next_check IS NOT NULL AND ($1::text IS NULL OR source_id=$1)
 AND ($2::text[] IS NULL OR participants && $2)) OR EXISTS(
 SELECT 1 FROM rights WHERE (period->>'end_at')::timestamptz>checked.instant
 AND ($2::text[] IS NULL OR participant_id=ANY($2))
 GROUP BY account_id,participant_id,period HAVING sum(delta)<>0
 ) FROM checked`, source, participants).Scan(&now, &activeRounds, &carry)
	if err != nil || carry {
		return carry, err
	}
	// Only unexpired rounds need the archived observations checked for an earlier period change.
	for _, id := range activeRounds {
		round, err := temporaryRound(ctx, tx, id)
		if err != nil {
			return false, err
		}
		exit, err := temporaryEffectiveExit(ctx, tx, round, now)
		if err != nil {
			return false, err
		}
		if exit == nil || exit.ExitedAt.After(now) {
			return true, nil
		}
	}
	return false, nil
}
