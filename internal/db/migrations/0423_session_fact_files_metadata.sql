-- Multi-harness session fact metadata (WP-2845, WP-ADR181, WP-2386).
-- Nullable columns are populated on derivation and via lazy background backfill
-- (no startup-blocking mass UPDATE on existing session_fact_files rows).

ALTER TABLE session_fact_files ADD COLUMN canonical_session TEXT;
ALTER TABLE session_fact_files ADD COLUMN harness TEXT;
ALTER TABLE session_fact_files ADD COLUMN session_kind TEXT;
ALTER TABLE session_fact_files ADD COLUMN repo TEXT;
ALTER TABLE session_fact_files ADD COLUMN first_at INTEGER;
ALTER TABLE session_fact_files ADD COLUMN last_at INTEGER;

CREATE INDEX IF NOT EXISTS idx_session_fact_files_query
    ON session_fact_files(user_id, harness, session_kind, repo, last_at);

CREATE INDEX IF NOT EXISTS idx_session_fact_files_time
    ON session_fact_files(user_id, last_at DESC);

CREATE INDEX IF NOT EXISTS idx_session_fact_files_canonical
    ON session_fact_files(user_id, canonical_session);

-- Partial index so backfillSessionFactFileMetadata does an O(1) empty-index
-- probe every 5 minutes once all legacy rows have been populated.
CREATE INDEX IF NOT EXISTS idx_session_fact_files_needs_meta
    ON session_fact_files(user_id, machine, session, file, gen)
    WHERE canonical_session IS NULL OR harness IS NULL OR session_kind IS NULL;
