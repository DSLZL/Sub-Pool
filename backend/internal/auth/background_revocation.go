package auth

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"sub-pool/backend/internal/audit"
)

// The caller holds the user row lock and has advanced the user revision.
func revokeBackgroundAuthority(ctx context.Context, tx pgx.Tx, userID string, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE auth_users SET background_min_revision=revision WHERE id=$1`, userID); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `WITH collections AS (
		UPDATE collection_jobs j SET state='skipped',reason='ACTOR_UNAVAILABLE',finished_at=$2,
			retry_after=GREATEST(j.retry_after,j.started_at+interval '60 seconds')
		FROM collection_runs r WHERE r.id=j.run_id AND r.reason='manual' AND r.actor_id=$1 AND j.state IN ('queued','running')
		RETURNING j.id,j.account_id,j.account_revision,j.source_id
	), usage_jobs AS (
		UPDATE usage_day_jobs SET state='blocked',reason='AUTHORITY_CHANGED',revision=revision+1,updated_at=$2
		WHERE NOT scheduled AND actor_id=$1 AND state NOT IN ('complete','blocked')
		RETURNING account_id,connection_revision,source_id
	), maintenance AS (
		UPDATE maintenance_plans SET state='failed',reason='ACTOR_UNAVAILABLE',finished_at=$2
		WHERE queued_actor_id=$1 AND state IN ('queued','running')
		RETURNING id,snapshot #>> '{basis,source_id}' AS source_id
	), mail AS (
		UPDATE notifications SET state='skipped',reason='ACTOR_UNAVAILABLE',finished_at=$2
		WHERE actor_id=$1 AND kind='test' AND state='queued'
		RETURNING id,config_revision,source_id
	), recommendations AS (
		DELETE FROM weekly_wallet_recommendation_queue q USING participant_bindings b
		WHERE q.actor_id=$1 AND q.binding_id=b.id
		RETURNING b.participant_id,q.participant_revision,b.source_id
	)
	SELECT 'collection:job:'||id,'collection.result','denied','account',account_id,account_revision::text,source_id FROM collections
	UNION ALL SELECT '','usage.days.cancel','denied','account',account_id,connection_revision::text,source_id FROM usage_jobs
	UNION ALL SELECT 'maintenance:'||id,'maintenance.apply','failed','maintenance',id::text,NULL,source_id FROM maintenance
	UNION ALL SELECT 'notification:'||id,'notification.result','denied','notification',id::text,config_revision::text,source_id FROM mail
	UNION ALL SELECT '','wallet.weekly.recalculate','denied','participant',participant_id,participant_revision::text,source_id FROM recommendations`, userID, now)
	if err != nil {
		return err
	}
	defer rows.Close()
	task := "background_authority.revoke"
	var entries []audit.Entry
	for rows.Next() {
		entry := audit.Entry{TaskID: &task}
		if err = rows.Scan(&entry.OperationID, &entry.Action, &entry.Outcome, &entry.TargetType, &entry.TargetID, &entry.Revision, &entry.SourceID); err != nil {
			return err
		}
		entries = append(entries, entry)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, entry := range entries {
		if _, err = audit.Record(ctx, tx, entry); err != nil {
			return err
		}
	}
	return nil
}
