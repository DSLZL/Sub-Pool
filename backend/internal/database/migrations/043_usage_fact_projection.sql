CREATE TABLE usage_fact_projections (
    capture_id bigint NOT NULL,
    upstream_id bigint NOT NULL,
    account_id text NOT NULL,
    user_id bigint,
    api_key_id bigint,
    model text NOT NULL,
    created_seconds bigint NOT NULL,
    created_nanoseconds integer NOT NULL CHECK (created_nanoseconds BETWEEN 0 AND 999999999),
    billing_type smallint,
    input_tokens bigint,
    output_tokens bigint,
    cache_creation_tokens bigint,
    cache_read_tokens bigint,
    cache_creation_5m_tokens bigint,
    cache_creation_1h_tokens bigint,
    image_input_tokens bigint,
    image_output_tokens bigint,
    total_cost numeric,
    actual_cost numeric,
    account_stats_cost numeric,
    PRIMARY KEY (capture_id, upstream_id),
    FOREIGN KEY (capture_id, upstream_id) REFERENCES usage_capture_facts(capture_id, upstream_id) ON DELETE CASCADE
);

CREATE INDEX usage_fact_projection_time ON usage_fact_projections(capture_id, created_seconds, created_nanoseconds);
CREATE INDEX usage_fact_projection_model ON usage_fact_projections(capture_id, model, created_seconds, created_nanoseconds);
CREATE INDEX usage_fact_projection_key ON usage_fact_projections(capture_id, api_key_id, created_seconds, created_nanoseconds);

CREATE TABLE usage_projection_progress (
    capture_id bigint PRIMARY KEY REFERENCES usage_captures(id) ON DELETE CASCADE,
    after_id bigint NOT NULL DEFAULT 0,
    complete boolean NOT NULL,
    day_summary jsonb
);
