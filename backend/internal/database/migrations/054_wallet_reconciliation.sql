CREATE TABLE wallet_debts (
    id text PRIMARY KEY,
    binding_id bigint NOT NULL REFERENCES participant_bindings(id),
    pool_id text NOT NULL REFERENCES pools(id),
    account_id text NOT NULL REFERENCES managed_accounts(id),
    period_start timestamptz NOT NULL,
    period_end timestamptz NOT NULL CHECK (period_end > period_start),
    recorded_at timestamptz NOT NULL,
    principal numeric NOT NULL CHECK (principal > 0),
    application_id bigint REFERENCES wallet_application_requests(id),
    proof jsonb NOT NULL CHECK (jsonb_typeof(proof)='object')
);
CREATE INDEX wallet_debt_owner ON wallet_debts(binding_id,pool_id,account_id,period_end);

CREATE TABLE wallet_corrections (
    id text PRIMARY KEY,
    origin text NOT NULL,
    actor_id text NOT NULL REFERENCES auth_users(id),
    binding_id bigint NOT NULL REFERENCES participant_bindings(id),
    recorded_at timestamptz NOT NULL,
    kind text NOT NULL CHECK (kind IN ('credit','recover','waive')),
    amount numeric NOT NULL CHECK (amount > 0),
    application_id bigint UNIQUE REFERENCES wallet_application_requests(id),
    snapshot jsonb NOT NULL CHECK (jsonb_typeof(snapshot)='object'),
    CHECK ((kind='waive')=(application_id IS NULL))
);
CREATE INDEX wallet_correction_origin ON wallet_corrections(origin,recorded_at,id);
CREATE INDEX weekly_wallet_history_time ON weekly_wallet_issuances(recorded_at,id);
CREATE INDEX weekly_wallet_group_time ON weekly_wallet_groups(recorded_at,id);
CREATE INDEX weekly_wallet_allocation_time ON weekly_wallet_allocations(recorded_at,id);
