UPDATE pools p
SET weekly_wallet = jsonb_set(p.weekly_wallet, '{source_continuity}', 'true')
FROM connection_config c, pool_contracts pc
WHERE c.singleton AND octet_length(c.secret) > 0 AND NOT c.reverification_required
  AND pc.pool_id = p.id AND pc.revision = p.revision AND p.enabled AND pc.enabled
  AND pc.source_id = c.source_id AND pc.connection_revision = c.revision
  AND p.weekly_wallet->>'source_id' = c.source_id
  AND p.weekly_wallet->>'connection_revision' = c.revision::text
  AND COALESCE(p.weekly_wallet->'source_continuity', 'false'::jsonb) IN ('false'::jsonb, 'null'::jsonb)
  AND (p.weekly_wallet @> '{"enabled":true}' OR p.weekly_wallet @> '{"auto_allocate":true}'
       OR p.weekly_wallet @> '{"calibrate_balance":true}')
  AND EXISTS (
    SELECT FROM pool_contract_accounts ca JOIN managed_accounts a ON a.id = ca.account_id
    WHERE ca.contract_id = pc.id
    HAVING string_agg(ca.account_id, ',' ORDER BY ca.account_id) = p.weekly_wallet->>'account_id'
       AND bool_or(ca.current AND ca.source_id = c.source_id AND a.source_id = ca.source_id
           AND a.resource_fingerprint = ca.resource_fingerprint AND a.identity_state = 'verified' AND a.monitoring
           AND a.source_mode = 'passive' AND a.snapshot #>> '{account,platform}' = 'openai'
           AND a.snapshot #>> '{account,type}' = 'oauth')
  );
