-- Multi-harness session fact metadata (WP-2845, WP-ADR181, WP-2386).
-- Nullable columns are populated on derivation and via lazy background backfill
-- (no startup-blocking mass UPDATE on existing session_fact_files rows).

ALTER TABLE session_fact_files ADD COLUMN canonical_session TEXT;
ALTER TABLE session_fact_files ADD COLUMN harness TEXT;
ALTER TABLE session_fact_files ADD COLUMN session_kind TEXT;
ALTER TABLE session_fact_files ADD COLUMN repo TEXT;

CREATE INDEX IF NOT EXISTS idx_session_fact_files_query
    ON session_fact_files(user_id, harness, session_kind, repo, derived_at);

CREATE INDEX IF NOT EXISTS idx_session_fact_files_canonical
    ON session_fact_files(user_id, canonical_session);
