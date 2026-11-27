CREATE TABLE background_work_claims (
    kind text NOT NULL CHECK (kind IN ('leader', 'usage', 'estimate', 'issuance')),
    work_key text NOT NULL,
    generation text NOT NULL,
    token text NOT NULL,
    expires_at timestamptz NOT NULL DEFAULT 'infinity',
    PRIMARY KEY (kind, work_key)
);

CREATE TABLE upstream_request_budgets (
    origin text PRIMARY KEY,
    max_in_flight integer NOT NULL CHECK (max_in_flight > 0),
    requests_per_second integer NOT NULL CHECK (requests_per_second > 0),
    next_at timestamptz,
    retry_at timestamptz,
    owners text[] NOT NULL DEFAULT '{}',
    permits jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(permits) = 'object')
);
