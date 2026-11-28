ALTER TABLE usage_projection_progress
    ADD COLUMN segment_bounds jsonb,
    ADD COLUMN segment_summary jsonb;
