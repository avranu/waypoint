-- Record token/cache breakdown, LLM call counts, deterministic skip/dedup
-- counts, and Claude session IDs on audit helper runs (WP-2404).
ALTER TABLE audit_helper_runs ADD COLUMN input_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE audit_helper_runs ADD COLUMN output_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE audit_helper_runs ADD COLUMN cache_read_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE audit_helper_runs ADD COLUMN cache_write_5m_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE audit_helper_runs ADD COLUMN cache_write_1h_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE audit_helper_runs ADD COLUMN llm_calls INTEGER NOT NULL DEFAULT 0;
ALTER TABLE audit_helper_runs ADD COLUMN det_skipped INTEGER NOT NULL DEFAULT 0;
ALTER TABLE audit_helper_runs ADD COLUMN session_ids TEXT NOT NULL DEFAULT '[]';
