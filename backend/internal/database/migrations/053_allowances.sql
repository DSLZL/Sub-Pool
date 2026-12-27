CREATE TABLE allowance_reserves (
    pool_id text PRIMARY KEY REFERENCES pools(id),
    revision bigint NOT NULL CHECK (revision > 0),
    percent integer NOT NULL CHECK (percent BETWEEN 0 AND 100),
    actor_id text NOT NULL REFERENCES auth_users(id)
);

CREATE TABLE allowance_rounds (
    id text PRIMARY KEY,
    pool_id text NOT NULL REFERENCES pools(id),
    source_id text NOT NULL REFERENCES connection_sources(id),
    actor_id text NOT NULL REFERENCES auth_users(id),
    participants text[] NOT NULL,
    created_at timestamptz NOT NULL,
    next_check timestamptz,
    snapshot jsonb NOT NULL CHECK (snapshot->>'id'=id AND jsonb_typeof(snapshot->'lines')='array')
);
CREATE INDEX allowance_due ON allowance_rounds(next_check) WHERE next_check IS NOT NULL;
CREATE INDEX allowance_pool ON allowance_rounds(pool_id,created_at);

CREATE TABLE allowance_operations (
    id text PRIMARY KEY,
    round_id text NOT NULL REFERENCES allowance_rounds(id),
    line_no integer NOT NULL CHECK (line_no >= 0),
    kind text NOT NULL CHECK (kind IN ('transfer','issue','recover','return')),
    application_id bigint NOT NULL UNIQUE REFERENCES wallet_application_requests(id),
    period_end timestamptz NOT NULL,
    amount numeric NOT NULL CHECK (amount > 0)
);
CREATE INDEX allowance_history ON allowance_operations(round_id,line_no);
