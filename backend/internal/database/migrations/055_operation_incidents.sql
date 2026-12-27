CREATE TABLE operation_incidents (
    id text PRIMARY KEY,
    source_id text NOT NULL REFERENCES connection_sources(id),
    fingerprint text NOT NULL,
    started_at timestamptz NOT NULL,
    closed_at timestamptz,
    snapshot jsonb NOT NULL CHECK (jsonb_typeof(snapshot) = 'object')
);
CREATE UNIQUE INDEX operation_incidents_open ON operation_incidents(source_id, fingerprint) WHERE closed_at IS NULL;
CREATE INDEX operation_incidents_closed ON operation_incidents(source_id, closed_at DESC, id) WHERE closed_at IS NOT NULL;

ALTER TABLE notifications DROP CONSTRAINT notifications_kind_check, DROP CONSTRAINT notifications_check;
ALTER TABLE notifications ADD CHECK (kind IN ('test','collection_failed','temporary_near','temporary_exhausted','balance_low','recommendation_changed','estimate_changed','operation'));
ALTER TABLE notifications ADD CHECK (
    (kind='test' AND actor_id IS NOT NULL AND actor_revision IS NOT NULL AND octet_length(actor_digest)=32 AND request_key IS NOT NULL AND subject_type='system' AND temporary_round_id IS NULL)
    OR (kind='collection_failed' AND actor_id IS NULL AND actor_revision IS NULL AND actor_digest IS NULL AND request_key IS NULL AND subject_type='account' AND source_id IS NOT NULL AND connection_revision IS NOT NULL AND subject_revision IS NOT NULL AND temporary_round_id IS NULL)
    OR (kind IN ('temporary_near','temporary_exhausted') AND actor_id IS NULL AND actor_revision IS NULL AND actor_digest IS NULL AND request_key IS NULL AND subject_type='account' AND participant_id IS NOT NULL AND source_id IS NOT NULL AND connection_revision IS NOT NULL AND subject_revision IS NOT NULL AND temporary_round_id IS NOT NULL AND temporary_revision > 0 AND temporary_observation_id IS NOT NULL AND temporary_expires_at IS NOT NULL)
    OR (kind IN ('balance_low','recommendation_changed','estimate_changed') AND actor_id IS NULL AND actor_revision IS NULL AND actor_digest IS NULL AND request_key IS NULL AND source_id IS NOT NULL AND connection_revision IS NOT NULL AND connection_revision > 0 AND subject_revision IS NOT NULL AND subject_revision > 0 AND temporary_round_id IS NULL
        AND ((kind='estimate_changed' AND subject_type='account' AND participant_id IS NULL) OR (kind IN ('balance_low','recommendation_changed') AND subject_type='participant' AND participant_id IS NOT NULL AND participant_id=subject_id)))
    OR (kind='operation' AND subject_type='system' AND participant_id IS NULL AND subject_id ~ '^[A-Za-z0-9_-]{21}[AQgw]$'
        AND actor_id IS NOT NULL AND actor_revision IS NOT NULL AND actor_digest IS NULL AND request_key IS NULL AND source_id IS NOT NULL
        AND connection_revision IS NOT NULL AND subject_revision IS NOT NULL AND temporary_round_id IS NULL)
);
