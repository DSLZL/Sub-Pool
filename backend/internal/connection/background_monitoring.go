package connection

import (
	"context"
	"errors"
	"regexp"
	"time"

	"sub-pool/backend/internal/telemetry"
	"sub-pool/backend/internal/timeutil"
)

const (
	backgroundCollection = "collection"
	backgroundUsage      = "usage"
	backgroundWallet     = "wallet_notification"
	backgroundEstimate   = "estimate"
	backgroundIssuance   = "issuance"
)

type BackgroundTaskError struct {
	At   time.Time `json:"at"`
	Code string    `json:"code"`
}

type BackgroundTask struct {
	State     string               `json:"state"`
	LastRunAt *time.Time           `json:"last_run_at"`
	NextRunAt *time.Time           `json:"next_run_at"`
	LastError *BackgroundTaskError `json:"last_error"`
}

type MonitoringBackground struct {
	ConnectionRevision string                    `json:"connection_revision"`
	Config             MonitoringConfig          `json:"config"`
	Monitoring         MonitoringStatus          `json:"monitoring"`
	Tasks              map[string]BackgroundTask `json:"tasks"`
	Notice             *string                   `json:"notice"`
}

type backgroundRecord struct {
	Source     string               `json:"source_id"`
	Connection string               `json:"connection_revision"`
	LastRunAt  *time.Time           `json:"last_run_at"`
	LastError  *BackgroundTaskError `json:"last_error"`
}

var backgroundReason = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

func safeBackgroundReason(reason string) string {
	if backgroundReason.MatchString(reason) {
		return reason
	}
	return "TASK_FAILED"
}

// A diagnostic write follows the business transaction while the worker still holds the runtime gate.
func (s *Service) recordBackgroundAttempt(ctx context.Context, task string, c storedConfig, started time.Time, reason string, err error) {
	if started.IsZero() || c.SourceID == nil || errors.Is(err, context.Canceled) {
		return
	}
	switch {
	case reason != "":
		reason = safeBackgroundReason(reason)
	case errors.Is(err, context.DeadlineExceeded):
		reason = "TASK_TIMEOUT"
	case err != nil:
		reason = "TASK_FAILED"
	}
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 500*time.Millisecond)
	defer cancel()
	tx, err := s.pool.Begin(write)
	if err != nil {
		telemetry.Error(ctx, "background_status", err)
		return
	}
	defer tx.Rollback(write)
	if err = lockCollectorGeneration(write, tx); err != nil {
		if !errors.Is(err, errCollectorSuperseded) {
			telemetry.Error(ctx, "background_status", err)
		}
		return
	}
	_, err = tx.Exec(write, `UPDATE monitoring_worker SET background_results=jsonb_set(background_results,ARRAY[$1::text],
		jsonb_build_object('source_id',$2::text,'connection_revision',$3::text,'last_run_at',GREATEST($4::timestamptz,
			CASE WHEN background_results #>> ARRAY[$1,'source_id']=$2 AND background_results #>> ARRAY[$1,'connection_revision']=$3
				THEN (background_results #>> ARRAY[$1,'last_run_at'])::timestamptz END),
		'last_error',CASE
			WHEN $5::text<>'' THEN jsonb_build_object('at',clock_timestamp(),'code',$5)
			WHEN background_results #>> ARRAY[$1,'source_id']=$2 AND background_results #>> ARRAY[$1,'connection_revision']=$3
				THEN background_results #> ARRAY[$1,'last_error']
			ELSE NULL END))
		WHERE singleton AND EXISTS(SELECT 1 FROM connection_config WHERE singleton AND source_id=$2 AND revision::text=$3)`,
		task, *c.SourceID, c.Revision, started, reason)
	if err == nil {
		err = tx.Commit(write)
	}
	if err != nil {
		telemetry.Error(ctx, "background_status", err)
	}
}

func backgroundTaskState(enabled, eligible bool, next *time.Time) BackgroundTask {
	switch {
	case !enabled:
		return BackgroundTask{State: "disabled"}
	case next != nil:
		return BackgroundTask{State: "scheduled", NextRunAt: timeutil.UTC(next)}
	case eligible:
		return BackgroundTask{State: "unknown"}
	default:
		return BackgroundTask{State: "waiting"}
	}
}

func (s *Service) GetMonitoringBackground(ctx context.Context, token string) (MonitoringBackground, error) {
	tx, _, err := s.begin(ctx, token, true)
	if err != nil {
		return MonitoringBackground{}, err
	}
	defer tx.Rollback(ctx)
	policy, err := readMonitoringConfig(ctx, tx, false)
	if err != nil {
		return MonitoringBackground{}, err
	}
	c, err := s.config(ctx, tx, false)
	if err != nil {
		return MonitoringBackground{}, err
	}
	status, err := s.readMonitoringStatus(ctx, tx, policy, c)
	if err != nil {
		return MonitoringBackground{}, err
	}
	var setup string
	var records map[string]backgroundRecord
	if err = tx.QueryRow(ctx, `SELECT setup_state,background_results FROM monitoring_worker WHERE singleton`).Scan(&setup, &records); err != nil {
		return MonitoringBackground{}, err
	}
	tasks, err := s.readBackgroundTasks(ctx, tx, policy, c, status.NextScheduledAt)
	if err != nil {
		return MonitoringBackground{}, err
	}
	for name, record := range records {
		task, present := tasks[name]
		if !present || name == backgroundCollection || c.SourceID == nil || record.Source != *c.SourceID || record.Connection != c.Revision {
			continue
		}
		task.LastRunAt, task.LastError = timeutil.UTC(record.LastRunAt), record.LastError
		if task.LastError != nil {
			task.LastError.At = task.LastError.At.UTC()
			task.LastError.Code = safeBackgroundReason(task.LastError.Code)
		}
		tasks[name] = task
	}
	result := MonitoringBackground{ConnectionRevision: c.Revision, Config: policy, Monitoring: status, Tasks: tasks}
	if setup == monitoringNoticeEnabled || setup == monitoringNoticeReview && (!policy.Enabled || !policy.UsageEnabled) {
		result.Notice = &setup
	}
	return result, s.finish(ctx, tx, token, true)
}
