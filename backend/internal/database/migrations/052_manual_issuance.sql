CREATE TABLE manual_issuance_items (
    request_id text PRIMARY KEY,
    batch_id text NOT NULL,
    actor_id text NOT NULL REFERENCES auth_users(id),
    participant_id text NOT NULL REFERENCES participants(id),
    created_at timestamptz NOT NULL,
    selection jsonb NOT NULL CHECK (jsonb_typeof(selection) = 'object'),
    snapshot jsonb NOT NULL CHECK (jsonb_typeof(snapshot) = 'object'),
    proof jsonb CHECK (jsonb_typeof(proof) = 'object'),
    issuance_id bigint UNIQUE REFERENCES weekly_wallet_issuances(id),
    replaces text UNIQUE REFERENCES manual_issuance_items(request_id),
    CHECK (snapshot->>'request_id' = request_id AND snapshot->>'batch_id' = batch_id
        AND snapshot->>'participant_id' = participant_id)
);
CREATE INDEX manual_issuance_batch ON manual_issuance_items(actor_id,batch_id,created_at);
CREATE INDEX manual_issuance_recent ON manual_issuance_items(actor_id,created_at DESC);
