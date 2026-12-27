package connection

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"sub-pool/backend/internal/audit"
	"sub-pool/backend/internal/auth"
	"sub-pool/backend/internal/timeutil"
)

type UsageDay struct {
	Day            string     `json:"day"`
	State          string     `json:"state"`
	Reason         string     `json:"reason"`
	Records        string     `json:"records"`
	Total          *string    `json:"total"`
	NextAttempt    *time.Time `json:"next_attempt_at"`
	CompletedAt    *time.Time `json:"completed_at"`
	CoveredThrough *time.Time `json:"covered_through,omitempty"`
}

type UsageDays struct {
	Days []UsageDay `json:"days"`
}

type usageDayJob struct {
	source, account, connection string
	fingerprint                 []byte
	actor, actorRevision        *string
	revision                    int64
	day                         time.Time
	scheduled                   bool
	workCapture                 *string
	published                   *string
	state, reason               string
	checkpoint                  usageDayCheckpoint
	ranges                      []usageDayRange
	claim                       collectorClaim
}

const usageDayColumns = `j.source_id,j.account_id,j.connection_revision::text,j.fingerprint,
	j.actor_id,j.actor_revision::text,j.revision,j.day,j.scheduled,j.work_capture_id::text,j.published_capture_id::text,j.state,j.reason,j.checkpoint`

func scanUsageDay(row pgx.Row) (usageDayJob, error) {
	var j usageDayJob
	err := row.Scan(&j.source, &j.account, &j.connection, &j.fingerprint,
		&j.actor, &j.actorRevision, &j.revision, &j.day, &j.scheduled, &j.workCapture, &j.published, &j.state, &j.reason, &j.checkpoint)
	return j, err
}

func usageDayAvailable(a storedAccount, c storedConfig) bool {
	return a.SourceCurrent && a.ConnectionAvailable && a.Monitoring && a.IdentityState == "verified" &&
		len(a.fingerprint) != 0 && a.ObservedConnectionRevision == c.Revision && a.Read.State == "available"
}

func (s *Service) UsageDayStatus(ctx context.Context, token string, input UsageCaptureInput) (UsageDays, error) {
	return s.usageDays(ctx, token, input, false)
}

func (s *Service) QueueUsageDays(ctx context.Context, token string, input UsageCaptureInput) (UsageDays, error) {
	return s.usageDays(ctx, token, input, true)
}

func (s *Service) usageDays(ctx context.Context, token string, input UsageCaptureInput, enqueue bool) (UsageDays, error) {
	result := UsageDays{Days: []UsageDay{}}
	start, end, valid := usageRange(input.StartAt, input.EndAt)
	first, last := start.Truncate(24*time.Hour), end.Add(-time.Nanosecond).Truncate(24*time.Hour)
	now := time.Now().UTC()
	if !valid || !validAccountRead(input.AccountReadInput) || last.After(now.Truncate(24*time.Hour)) {
		return result, auth.ErrInput
	}
	tx, actor, err := s.begin(ctx, token, true)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)
	policy, err := readMonitoringConfig(ctx, tx, false)
	if err != nil {
		return result, err
	}
	c, err := s.config(ctx, tx, false)
	if err != nil {
		return result, err
	}
	a, err := readManaged(ctx, tx, input.ID, c, false)
	if err != nil {
		return result, err
	}
	if !accountReadMatches(input.AccountReadInput, a, c) || !a.SourceCurrent {
		return result, auth.ErrConflict
	}
	auto := policy.Enabled && policy.UsageEnabled
	if enqueue {
		if !usageDayAvailable(a, c) {
			return result, auth.ErrConflict
		}
		digest := sha256.Sum256([]byte(token))
		admitted, err := tx.Exec(ctx, `INSERT INTO usage_day_jobs AS j
			(source_id,account_id,day,connection_revision,fingerprint,scheduled,actor_id,actor_revision,session_digest)
			SELECT $1,$2,day::date,$5::bigint,$6,false,$7,$8::bigint,$9 FROM generate_series($3::date::timestamp,$4::date::timestamp,'1 day') day
			ON CONFLICT(source_id,account_id,day) DO UPDATE SET scheduled=false,actor_id=excluded.actor_id,
				actor_revision=excluded.actor_revision,session_digest=excluded.session_digest,revision=j.revision+1,
				state='queued',reason='QUEUED',retry_at=CASE WHEN j.state='waiting' THEN greatest(j.retry_at,now()) ELSE now() END,
				updated_at=now()
			WHERE j.state='blocked' OR j.scheduled AND (NOT $10 OR j.checkpoint->>'weekly_only'='true') AND j.state <> 'complete' OR
				j.state='complete' AND (j.connection_revision<>excluded.connection_revision OR j.fingerprint<>excluded.fingerprint)`,
			a.SourceID, a.ID, first, last, c.Revision, a.fingerprint, actor.ID, actor.Revision, digest[:], auto)
		if err != nil {
			return result, err
		}
		changed := admitted.RowsAffected() != 0
		if input.Immediate && first.Equal(last) && first.Equal(now.Truncate(24*time.Hour)) && !changed {
			// Wake only a verified open day. Do not replace a claim or a failed read's backoff.
			wake, err := tx.Exec(ctx, `UPDATE usage_day_jobs j SET retry_at=now()
				WHERE source_id=$1 AND account_id=$2 AND day=$3 AND connection_revision=$4 AND fingerprint=$5
				AND state='partial' AND reason='DAY_OPEN' AND retry_at>now()
				AND NOT EXISTS (SELECT 1 FROM background_work_claims WHERE kind='usage' AND expires_at>now()
				 AND work_key=j.source_id||'/'||j.account_id||'/'||to_char(j.day,'YYYY-MM-DD'))`,
				a.SourceID, a.ID, first, c.Revision, a.fingerprint)
			if err != nil {
				return result, err
			}
			changed = wake.RowsAffected() != 0
		}
		if changed {
			if _, err = audit.Record(ctx, tx, audit.Entry{ActorID: &actor.ID, Action: "usage.days.queue", Outcome: "succeeded",
				TargetType: "account", TargetID: a.ID, SourceID: &a.SourceID, Revision: &c.Revision}); err != nil {
				return result, err
			}
		}
	}
	rows, err := tx.Query(ctx, `SELECT day::text,state,reason,retry_at,completed_at,checkpoint,connection_revision::text,fingerprint,scheduled
		FROM usage_day_jobs WHERE source_id=$1 AND account_id=$2 AND day BETWEEN $3 AND $4 ORDER BY day`, a.SourceID, a.ID, first, last)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var status UsageDay
		var checkpoint usageDayCheckpoint
		var revision string
		var fingerprint []byte
		var retry time.Time
		var scheduled bool
		if err = rows.Scan(&status.Day, &status.State, &status.Reason, &retry, &status.CompletedAt, &checkpoint, &revision, &fingerprint, &scheduled); err != nil {
			rows.Close()
			return result, err
		}
		status.Records = strconv.FormatInt(checkpoint.Stored, 10)
		if checkpoint.Anchored {
			total := strconv.FormatInt(checkpoint.Total, 10)
			status.Total = &total
		}
		status.CompletedAt = timeutil.UTC(status.CompletedAt)
		if len(checkpoint.Coverage) > 0 {
			status.CoveredThrough = timeutil.UTC(&checkpoint.Coverage[len(checkpoint.Coverage)-1].End)
		}
		switch {
		case revision != c.Revision || !bytes.Equal(fingerprint, a.fingerprint):
			status.CoveredThrough = nil
			status.State, status.Reason = "blocked", "BINDING_CHANGED"
		case status.State != "complete" && status.Reason != "SCOPED_READ" &&
			(!usageDayAvailable(a, c) || scheduled && (!auto || checkpoint.WeeklyOnly)) &&
			(!scheduled || !policy.Enabled || !a.Monitoring || !checkpoint.Weekly.current(a, c, now)):
			status.State, status.Reason = "blocked", "COLLECTION_DISABLED"
		case status.State != "complete" && status.State != "blocked" && status.Reason != "SCOPED_READ":
			status.NextAttempt = timeutil.UTC(&retry)
		}
		result.Days = append(result.Days, status)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return result, err
	}
	return result, s.finish(ctx, tx, token, true)
}

const usageDayScheduleCandidates = `FROM managed_accounts a
CROSS JOIN LATERAL (SELECT greatest((a.created_at AT TIME ZONE 'UTC')::date,$3::date) AS first_day) start_at
CROSS JOIN LATERAL (
 SELECT min(candidate) AS day FROM (
   SELECT first_day AS candidate UNION ALL
   SELECT day+1 FROM usage_day_jobs WHERE source_id=a.source_id AND account_id=a.id AND day>=first_day AND scheduled
 ) days WHERE NOT EXISTS (
   SELECT 1 FROM usage_day_jobs j WHERE j.source_id=a.source_id AND j.account_id=a.id AND j.day=candidate
   AND j.scheduled AND j.checkpoint->>'weekly_only' IS DISTINCT FROM 'true'
 )
) d
		WHERE a.source_id=$1 AND a.monitoring AND a.identity_state='verified' AND a.resource_fingerprint IS NOT NULL
			AND a.observed_connection_revision=$2::bigint`

func scheduleUsageDays(ctx context.Context, tx pgx.Tx, policy MonitoringConfig, c storedConfig, now time.Time) error {
	if c.SourceID == nil || !c.CredentialSet || !policy.Enabled || !policy.UsageEnabled || policy.UsageEnabledAt == nil {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO usage_day_jobs AS j
		(source_id,account_id,day,connection_revision,fingerprint,scheduled)
		SELECT a.source_id,a.id,d.day,$2::bigint,a.resource_fingerprint,true `+usageDayScheduleCandidates+`
		AND d.day <= $4::date
		ORDER BY d.day,a.id LIMIT 32
		ON CONFLICT(source_id,account_id,day) DO UPDATE SET scheduled=true,actor_id=NULL,actor_revision=NULL,
			session_digest=NULL,revision=j.revision+1,
			state=CASE WHEN j.state='blocked' OR j.reason='SCOPED_READ' THEN 'queued' ELSE j.state END,
			reason=CASE WHEN j.state='blocked' OR j.reason='SCOPED_READ' THEN 'QUEUED' ELSE j.reason END,
			retry_at=CASE WHEN j.reason='SCOPED_READ' THEN now() ELSE j.retry_at END,
			checkpoint=j.checkpoint-'weekly_only' WHERE NOT j.scheduled OR j.checkpoint->>'weekly_only'='true'`,
		*c.SourceID, c.Revision, policy.UsageEnabledAt.UTC().Truncate(24*time.Hour), now.Truncate(24*time.Hour))
	return err
}

const usageDayWork = `FROM usage_day_jobs j
	JOIN managed_accounts a ON a.id=j.account_id
WHERE j.source_id=$1 AND j.state<>'blocked' AND j.reason<>'SCOPED_READ'
AND (j.state<>'complete' OR j.scheduled AND $2 AND j.checkpoint->>'weekly_only' IS DISTINCT FROM 'true'
     AND j.connection_revision=$3::text::bigint AND j.fingerprint=a.resource_fingerprint)
		AND a.monitoring AND a.identity_state='verified' AND (
		  (NOT j.scheduled OR $2 AND j.checkpoint->>'weekly_only' IS DISTINCT FROM 'true')
		    AND a.read_check->>'state'='available' AND a.observed_connection_revision=$3::text::bigint
		  OR j.scheduled AND $4 AND j.checkpoint #>> '{weekly,connection_revision}'=$3
		    AND j.checkpoint #>> '{weekly,account_revision}'=a.revision::text)`

func (s *Service) nextUsageDay(ctx context.Context, db workerDatabase) (usageDayJob, storedConfig, storedAccount, MonitoringConfig, error) {
	var j usageDayJob
	var c storedConfig
	var a storedAccount
	tx, err := db.Begin(ctx)
	if err != nil {
		return j, c, a, MonitoringConfig{}, err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(ctx, tx); err != nil {
		return j, c, a, MonitoringConfig{}, err
	}
	policy, err := readMonitoringConfig(ctx, tx, false)
	if err != nil {
		return j, c, a, policy, err
	}
	c, err = s.config(ctx, tx, false)
	if err != nil {
		return j, c, a, policy, err
	}
	if c.SourceID == nil || !c.CredentialSet || !c.SecretStorageAvailable {
		return j, c, a, policy, pgx.ErrNoRows
	}
	now := s.monitoringNow()
	if err = scheduleUsageDays(ctx, tx, policy, c, now); err != nil {
		return j, c, a, policy, err
	}
	var retryClock *time.Time
	if s.clock != nil {
		retryClock = &now
	}
	j, err = scanUsageDay(tx.QueryRow(ctx, `SELECT `+usageDayColumns+` `+usageDayWork+`
		AND (j.retry_at<=COALESCE($6::timestamptz,clock_timestamp()) OR j.reason='DAY_OPEN' AND j.day<$5::date)
		AND NOT EXISTS(SELECT 1 FROM background_work_claims claim WHERE claim.kind='usage' AND claim.expires_at>clock_timestamp()
			AND claim.work_key=j.source_id||'/'||j.account_id||'/'||to_char(j.day,'YYYY-MM-DD'))
ORDER BY j.state='complete',j.updated_at,j.day,j.account_id LIMIT 1 FOR UPDATE OF j SKIP LOCKED`,
		*c.SourceID, policy.Enabled && policy.UsageEnabled, c.Revision, policy.Enabled, now.Truncate(24*time.Hour), retryClock))
	if errors.Is(err, pgx.ErrNoRows) {
		if commit := tx.Commit(ctx); commit != nil {
			err = commit
		}
		return j, c, a, policy, err
	}
	if err != nil {
		return j, c, a, policy, err
	}
	key := j.source + "/" + j.account + "/" + j.day.Format(weeklyDate)
	j.claim, err = claimCollectorWork(ctx, tx, "usage", key)
	if err != nil {
		return j, c, a, policy, err
	}
	if err = tx.Commit(ctx); err != nil {
		return j, c, a, policy, err
	}
	j, c, a, policy, err = s.prepareUsageDay(withCollectorClaim(ctx, j.claim), db, j)
	if err != nil {
		s.releaseCollectorClaim(ctx, j.claim)
	}
	return j, c, a, policy, err
}

func (s *Service) prepareUsageDay(ctx context.Context, db workerDatabase, j usageDayJob) (usageDayJob, storedConfig, storedAccount, MonitoringConfig, error) {
	var c storedConfig
	var a storedAccount
	tx, err := db.Begin(ctx)
	if err != nil {
		return j, c, a, MonitoringConfig{}, err
	}
	defer tx.Rollback(ctx)
	if err = lockCollectorWork(ctx, tx); err != nil {
		return j, c, a, MonitoringConfig{}, err
	}
	policy, err := readMonitoringConfig(ctx, tx, false)
	if err != nil {
		return j, c, a, policy, err
	}
	c, err = s.config(ctx, tx, false)
	if err != nil {
		return j, c, a, policy, err
	}
	if c.SourceID == nil || *c.SourceID != j.source || !c.CredentialSet || !c.SecretStorageAvailable {
		return j, c, a, policy, pgx.ErrNoRows
	}
	var current bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM usage_day_jobs WHERE source_id=$1 AND account_id=$2 AND day=$3 AND revision=$4)`,
		j.source, j.account, j.day, j.revision).Scan(&current)
	if err != nil {
		return j, c, a, policy, err
	}
	if !current {
		return j, c, a, policy, pgx.ErrNoRows
	}
	a, err = readManaged(ctx, tx, j.account, c, false)
	if err != nil {
		return j, c, a, policy, err
	}
	j.ranges, err = usageDayScanRanges(ctx, tx, policy, c, a, j, s.monitoringNow())
	if err != nil {
		return j, c, a, policy, err
	}
	if len(j.ranges) == 0 {
		_, err = tx.Exec(ctx, `UPDATE usage_day_jobs SET state='blocked',reason='COLLECTION_DISABLED',revision=revision+1,updated_at=now()
			WHERE source_id=$1 AND account_id=$2 AND day=$3 AND revision=$4`, j.source, j.account, j.day, j.revision)
		if err == nil {
			err = tx.Commit(ctx)
		}
		if err != nil {
			return j, c, a, policy, err
		}
		return j, c, a, policy, pgx.ErrNoRows
	}
	if !j.scheduled {
		_, err = s.auth.AuthorizeBackgroundAdmin(ctx, tx, *j.actor, *j.actorRevision)
		if err != nil {
			if !auth.BackgroundAuthorityLost(err) {
				return j, c, a, policy, err
			}
			_, err = tx.Exec(ctx, `UPDATE usage_day_jobs SET state='blocked',reason='AUTHORITY_CHANGED',revision=revision+1,updated_at=now()
				WHERE source_id=$1 AND account_id=$2 AND day=$3 AND revision=$4`, j.source, j.account, j.day, j.revision)
			if err == nil {
				err = tx.Commit(ctx)
			}
			if err == nil {
				err = pgx.ErrNoRows
			}
			return j, c, a, policy, err
		}
	}
	return j, c, a, policy, tx.Commit(ctx)
}
