CREATE TABLE weekly_observation_projections (
    observation_id bigint PRIMARY KEY REFERENCES quota_observations(id) ON DELETE CASCADE,
    account_id text NOT NULL,
    source_id text NOT NULL,
    received_at timestamptz NOT NULL,
    excluded boolean NOT NULL,
    observed_seconds bigint,
    observed_nanoseconds integer,
    period_start_seconds bigint,
    period_start_nanoseconds integer,
    period_start_offset integer,
    period_end_seconds bigint,
    period_end_nanoseconds integer,
    period_end_offset integer,
    used_percent text,
    qualified_generation bigint
);

CREATE INDEX weekly_observation_projection_window
    ON weekly_observation_projections(account_id, source_id, received_at)
    WHERE NOT excluded;

CREATE TABLE weekly_observation_checkpoints (
    account_id text PRIMARY KEY REFERENCES managed_accounts(id) ON DELETE CASCADE,
    after_id bigint NOT NULL DEFAULT 0,
    complete boolean NOT NULL DEFAULT false,
    generation bigint NOT NULL DEFAULT 0,
    source_id text,
    next_check timestamptz,
    checkpoint jsonb
);
