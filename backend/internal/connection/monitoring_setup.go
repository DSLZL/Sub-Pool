package connection

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"sub-pool/backend/internal/audit"
	"sub-pool/backend/internal/auth"
)

const (
	monitoringSetupPending  = "pending"
	monitoringNoticeEnabled = "defaults_enabled"
	monitoringNoticeReview  = "review_settings"
)

type MonitoringNotice struct {
	Notice string `json:"notice"`
}

func (s *Service) DismissMonitoringNotice(ctx context.Context, token, notice string) (MonitoringNotice, error) {
	if notice != monitoringNoticeEnabled && notice != monitoringNoticeReview {
		return MonitoringNotice{}, auth.ErrInput
	}
	tx, _, err := s.begin(ctx, token, true)
	if err != nil {
		return MonitoringNotice{}, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `UPDATE monitoring_worker SET setup_state='complete' WHERE singleton AND setup_state=$1`, notice); err != nil {
		return MonitoringNotice{}, err
	}
	return MonitoringNotice{Notice: notice}, s.finish(ctx, tx, token, true)
}

func (s *Service) enableMonitoringDefaults(ctx context.Context, tx pgx.Tx, policy MonitoringConfig, c storedConfig) (MonitoringConfig, error) {
	if c.SourceID == nil || c.SavedAt == nil || !c.CredentialSet || !c.SecretStorageAvailable || c.reverificationRequired {
		return policy, nil
	}
	// The policy row is already locked. Recheck the setup state in case an explicit save won that lock.
	changed, err := tx.Exec(ctx, `UPDATE monitoring_worker SET setup_state='defaults_enabled'
		WHERE singleton AND setup_state=$1 AND EXISTS(
			SELECT 1 FROM managed_accounts WHERE source_id=$2 AND observed_connection_revision=$3 AND observed_at IS NOT NULL
		)`, monitoringSetupPending, *c.SourceID, c.Revision)
	if err != nil || changed.RowsAffected() == 0 {
		return policy, err
	}
	if _, err = tx.Exec(ctx, `UPDATE monitoring_config SET revision=revision+1,enabled=true,usage_enabled=true,
interval_seconds=60,usage_interval_seconds=60,near_reset_interval_seconds=60,saved_at=$1,usage_enabled_at=$1 WHERE singleton`, time.Now().UTC()); err != nil {
		return policy, err
	}
	policy, err = readMonitoringConfig(ctx, tx, true)
	if err == nil {
		task := "collection:setup"
		_, err = audit.Record(ctx, tx, audit.Entry{TaskID: &task, Action: "monitoring.defaults.enable", Outcome: "succeeded",
			TargetType: "monitoring", TargetID: "global", Revision: &policy.Revision, SourceID: c.SourceID})
	}
	return policy, err
}
