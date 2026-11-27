ALTER TABLE monitoring_worker
    ADD COLUMN setup_state text NOT NULL DEFAULT 'complete'
        CHECK (setup_state IN ('pending', 'defaults_enabled', 'review_settings', 'complete')),
    ADD COLUMN background_results jsonb NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(background_results) = 'object');

UPDATE monitoring_worker SET setup_state = CASE
    WHEN NOT EXISTS (SELECT 1 FROM auth_users)
        AND NOT EXISTS (SELECT 1 FROM connection_config WHERE saved_at IS NOT NULL OR source_id IS NOT NULL)
        AND NOT EXISTS (SELECT 1 FROM monitoring_config WHERE saved_at IS NOT NULL OR revision > 1
            OR enabled OR usage_enabled OR interval_seconds <> 300 OR usage_interval_seconds <> 300)
        AND NOT EXISTS (SELECT 1 FROM managed_accounts) THEN 'pending'
    WHEN EXISTS (SELECT 1 FROM managed_accounts)
        AND EXISTS (SELECT 1 FROM monitoring_config WHERE NOT enabled OR NOT usage_enabled) THEN 'review_settings'
    ELSE 'complete'
END;
