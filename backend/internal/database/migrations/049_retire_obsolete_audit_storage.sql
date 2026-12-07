CREATE TEMP TABLE retiring_audit_facts ON COMMIT DROP AS
SELECT 'legacy:system:' || e.id AS evidence, e.occurred_at, e.actor_id, NULL::text AS task_id,
       e.action, 'succeeded'::text AS outcome,
       CASE WHEN e.action = 'settings.update' THEN 'settings' ELSE 'connection' END AS target_type,
       COALESCE(e.source_id, 'global') AS target_id,
       e.revision AS target_revision, e.source_id, NULL::text AS paired_operation, true AS verified
FROM system_events e
UNION ALL
SELECT 'legacy:account:' || e.id, e.occurred_at, e.actor_id, NULL, e.action, 'succeeded',
       'account', e.account_id, e.revision, NULL, NULL, true
FROM account_events e
UNION ALL
SELECT 'legacy:pool:' || e.id, e.occurred_at, e.actor_id, NULL, e.action, 'succeeded',
       'pool', e.pool_id, c.revision, c.source_id, NULL, c.id IS NOT NULL
FROM pool_events e
LEFT JOIN pool_contracts c ON c.id = e.contract_id AND c.pool_id = e.pool_id
UNION ALL
SELECT 'legacy:usage:' || e.id, e.occurred_at, e.actor_id, NULL, e.action,
       CASE c.snapshot->>'state' WHEN 'exhausted' THEN 'succeeded' WHEN 'failed' THEN 'failed' ELSE 'unknown' END,
       'usage_capture', e.capture_id::text, NULLIF(c.snapshot->>'account_revision', '')::bigint, c.snapshot->>'source_id',
       'usage:capture:' || e.capture_id,
       c.actor_id = e.actor_id AND (c.snapshot->>'source_id' IS NULL OR s.id IS NOT NULL)
FROM usage_events e
LEFT JOIN usage_captures c ON c.id = e.capture_id
LEFT JOIN connection_sources s ON s.id = c.snapshot->>'source_id'
UNION ALL
SELECT 'legacy:pricing:' || e.id, e.occurred_at,
       CASE WHEN revision.number = 1 THEN c.actor_id END,
       CASE WHEN revision.number <> 1 THEN 'legacy:pricing:' || e.id END,
       'pricing.' || (e.snapshot->>'state'),
       CASE e.snapshot->>'state'
           WHEN 'applying' THEN 'pending'
           WHEN 'reverting' THEN 'pending'
           WHEN 'needs_review' THEN 'unknown'
           WHEN 'reviewed' THEN 'unknown'
           WHEN 'rejected' THEN 'denied'
           WHEN 'conflict' THEN 'conflict'
           ELSE 'succeeded'
       END,
       'pricing_group', c.group_id::text, revision.number, c.source_id, 'pricing:change:' || e.change_id,
       e.snapshot->>'id' = e.change_id::text AND e.snapshot->>'actor_id' = c.actor_id
           AND e.snapshot->>'source_id' = c.source_id AND e.snapshot->>'group_id' = c.group_id::text
           AND revision.number BETWEEN 1 AND c.revision
           AND e.snapshot->>'state' IN ('applying','applied','reverting','reverted','rejected','conflict','needs_review','reviewed')
FROM pricing_events e
JOIN pricing_changes c ON c.id = e.change_id
CROSS JOIN LATERAL (VALUES ((e.snapshot->>'revision')::bigint)) revision(number);

ALTER TABLE pg_temp.retiring_audit_facts ADD CONSTRAINT retiring_audit_evidence
    CHECK ((verified AND (target_revision IS NULL OR target_revision > 0)) IS TRUE);

-- Older usage rows may lack optional snapshot metadata. Their capture ID and actor still identify the audit fact.
WITH facts AS (
    SELECT f.*, jsonb_build_array(action, outcome, target_type, target_id,
        CASE WHEN target_type <> 'usage_capture' THEN target_revision END,
        CASE WHEN target_type <> 'usage_capture' THEN source_id END,
        CASE WHEN target_type <> 'pricing_group' THEN actor_id END, paired_operation) AS fact_key
    FROM pg_temp.retiring_audit_facts f
), journal AS (
    SELECT m.id, m.operation_id, m.occurred_at, jsonb_build_array(action, outcome, target_type, target_id,
        CASE WHEN target_type <> 'usage_capture' THEN target_revision END,
        CASE WHEN target_type <> 'usage_capture' THEN source_id END,
        CASE WHEN target_type <> 'pricing_group' THEN actor_id END,
        CASE WHEN target_type IN ('usage_capture','pricing_group') THEN operation_id END) AS fact_key
    FROM management_events m
    WHERE target_type IN ('connection','settings','account','pool','usage_capture','pricing_group')
), exact_matches AS (
    SELECT DISTINCT ON (f.evidence) f.evidence, m.id
    FROM facts f JOIN journal m ON m.operation_id = f.evidence AND m.fact_key = f.fact_key
    ORDER BY f.evidence, m.id
), timeline AS (
    SELECT f.fact_key, f.occurred_at, f.evidence AS tie_break, -1 AS change, f.evidence
    FROM facts f WHERE NOT EXISTS (SELECT 1 FROM exact_matches m WHERE m.evidence = f.evidence)
    UNION ALL
    SELECT m.fact_key, m.occurred_at, m.id::text, 1, NULL
    FROM journal m
    WHERE NOT EXISTS (SELECT 1 FROM exact_matches f WHERE f.id = m.id)
      AND EXISTS (SELECT 1 FROM facts f WHERE f.fact_key = m.fact_key)
), balances AS (
    -- Walk backwards so that each audit row covers at most one occurrence that preceded it.
    SELECT *, sum(change) OVER (PARTITION BY fact_key ORDER BY occurred_at DESC, change DESC, tie_break
        ROWS UNBOUNDED PRECEDING) AS balance
    FROM timeline
), unmatched AS (
    SELECT *, least(0, coalesce(min(balance) OVER (
        PARTITION BY fact_key ORDER BY occurred_at DESC, change DESC, tie_break
        ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING), 0)) AS covered
    FROM balances
)
INSERT INTO management_events(operation_id, occurred_at, actor_id, task_id, action, outcome, target_type, target_id, target_revision, source_id)
SELECT COALESCE(f.paired_operation, f.evidence), f.occurred_at, f.actor_id, f.task_id, f.action, f.outcome,
       f.target_type, f.target_id, f.target_revision, f.source_id
FROM unmatched u JOIN facts f ON f.evidence = u.evidence
WHERE u.balance < u.covered
ORDER BY f.occurred_at, f.evidence;

DROP TABLE pg_temp.retiring_audit_facts;
DROP TABLE system_events, account_events, usage_events, pool_events, pricing_events, wallet_automation;
DROP INDEX wallet_automatic_recommendation_once;
ALTER TABLE maintenance_plans DROP COLUMN queued_digest;
