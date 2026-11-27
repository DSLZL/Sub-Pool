ALTER TABLE auth_users ADD COLUMN background_min_revision bigint NOT NULL DEFAULT 1;
UPDATE auth_users SET background_min_revision = revision;
ALTER TABLE auth_users ADD CONSTRAINT auth_users_background_min_revision_check
    CHECK (background_min_revision BETWEEN 1 AND revision);
