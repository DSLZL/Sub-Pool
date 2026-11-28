ALTER TABLE wallet_reads
    ADD COLUMN "trigger" text CONSTRAINT wallet_reads_trigger_check CHECK ("trigger" IN ('manual', 'scheduled'));

CREATE INDEX wallet_reads_scheduled_idx ON wallet_reads (binding_id, connection_revision, attempted_at DESC, id DESC)
    WHERE "trigger" = 'scheduled';

ALTER TABLE background_work_claims
    DROP CONSTRAINT background_work_claims_kind_check,
    ADD CONSTRAINT background_work_claims_kind_check
    CHECK (kind IN ('leader', 'usage', 'estimate', 'issuance', 'wallet_sample', 'weekly_wallet_recommendation'));

CREATE TABLE weekly_wallet_recommendations (
    binding_id bigint NOT NULL REFERENCES participant_bindings(id),
    period_key text NOT NULL,
    participant_revision bigint NOT NULL CHECK (participant_revision > 0),
    connection_revision bigint NOT NULL CHECK (connection_revision > 0),
    policy_revision bigint NOT NULL CHECK (policy_revision > 0),
    generated_at timestamptz NOT NULL,
    snapshot jsonb NOT NULL CHECK (jsonb_typeof(snapshot) = 'object'),
    PRIMARY KEY (binding_id, period_key)
);

CREATE INDEX weekly_wallet_recommendations_latest_idx
    ON weekly_wallet_recommendations (binding_id, connection_revision, participant_revision, policy_revision, generated_at DESC);

CREATE TABLE weekly_wallet_recommendation_queue (
    binding_id bigint PRIMARY KEY REFERENCES participant_bindings(id),
    actor_id text NOT NULL REFERENCES auth_users(id),
    actor_revision bigint NOT NULL CHECK (actor_revision > 0),
    participant_revision bigint NOT NULL CHECK (participant_revision > 0),
    connection_revision bigint NOT NULL CHECK (connection_revision > 0),
    policy_revision bigint NOT NULL CHECK (policy_revision > 0),
    requested_at timestamptz NOT NULL
);
