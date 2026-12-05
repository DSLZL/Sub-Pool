CREATE TABLE weekly_wallet_cycle_resolutions (
    source_id text NOT NULL REFERENCES connection_sources(id),
    account_id text NOT NULL REFERENCES managed_accounts(id),
    account_identity text NOT NULL CHECK (account_identity ~ '^[0-9a-f]{64}$'),
    previous_start timestamptz NOT NULL,
    previous_end timestamptz NOT NULL,
    window_start timestamptz NOT NULL,
    window_end timestamptz NOT NULL,
    anchor_end timestamptz NOT NULL,
    decision text NOT NULL CHECK (decision IN ('same_cycle', 'new_cycle')),
    basis text NOT NULL CHECK (basis ~ '^[0-9a-f]{64}$'),
    actor_id text NOT NULL REFERENCES auth_users(id),
    decided_at timestamptz NOT NULL,
    evidence jsonb NOT NULL CHECK (jsonb_typeof(evidence) = 'object'),
    PRIMARY KEY (source_id, account_id, account_identity, window_start, window_end),
    CHECK (previous_start < previous_end AND window_start < window_end),
    CHECK (decision <> 'new_cycle' OR anchor_end = window_end)
);
