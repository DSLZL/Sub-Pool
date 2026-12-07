WITH checks AS (
    SELECT value, ordinal, row_number() OVER (PARTITION BY value->>'id' ORDER BY ordinal) AS occurrence
    FROM connection_config c
    CROSS JOIN LATERAL jsonb_array_elements(
        CASE WHEN jsonb_typeof(c.diagnostic->'checks') = 'array' THEN c.diagnostic->'checks' ELSE '[]'::jsonb END
    ) WITH ORDINALITY AS item(value, ordinal)
    WHERE c.singleton
), revised AS (
    SELECT jsonb_agg(CASE
        WHEN occurrence = 1 AND value @> '{"id":"version.read","state":"available","reason":"VERSION_UNVERIFIED"}'
            THEN jsonb_set(value, '{reason}', '"VERIFIED_READ"')
        WHEN occurrence = 1 AND value @> '{"id":"run_mode","state":"unverified","reason":"MODE_REQUIRES_JWT"}'
            THEN jsonb_set(value, '{reason}', '"MODE_PROBE_REQUIRED"')
        ELSE value
    END ORDER BY ordinal) AS checks
    FROM checks
)
UPDATE connection_config c SET diagnostic = jsonb_set(c.diagnostic, '{checks}', revised.checks)
FROM revised
WHERE c.singleton AND revised.checks IS NOT NULL AND revised.checks IS DISTINCT FROM c.diagnostic->'checks';

-- The old page boundaries still require the scanner's normal restart or page-size selection.
UPDATE usage_day_jobs
SET checkpoint = checkpoint || '{"version":1,"verify_paging":true}'::jsonb
WHERE jsonb_typeof(checkpoint->'anchored') = 'boolean'
  AND (NOT checkpoint ? 'version' OR jsonb_typeof(checkpoint->'version') = 'number' AND checkpoint->>'version' = '0')
  AND NOT checkpoint ? 'verify_paging'
  AND NOT EXISTS (
    SELECT FROM unnest(ARRAY['anchor', 'total', 'seen', 'last', 'stored']) AS field(name)
    WHERE jsonb_typeof(checkpoint->field.name) IS DISTINCT FROM 'number'
       OR checkpoint->>field.name !~ '^[0-9]+$'
       OR NOT pg_input_is_valid(checkpoint->>field.name, 'bigint')
  )
  AND jsonb_typeof(checkpoint->'last_page') = 'string'
  AND (NOT checkpoint ? 'pinned_at' OR pg_input_is_valid(checkpoint->>'pinned_at', 'timestamp with time zone'));
