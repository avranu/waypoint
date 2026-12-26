-- Narrow covering partial indexes on runner_jobs for recent finished audit
-- statistics and queued audit depth (auditLandingChance and auditProgress,
-- WP-2888).
--
-- Previously auditLandingChance and auditProgress fell back to
-- runner_jobs_state(state, created_at) across every done/failed runner job in
-- the table plus a temp B-tree for ORDER BY id DESC, causing 1.1s-2.2s reads
-- that pinned SQLite readers and starved WAL checkpoints.
--
-- Excluding gateway no_model_at_bar refusals in the partial predicate makes
-- auditLandingChance and auditProgress 100% index-covered (zero main-table
-- seeks even during a no_model_at_bar outage) and satisfies ORDER BY id DESC
-- without a temp B-tree.
CREATE INDEX IF NOT EXISTS runner_jobs_audit_finished
    ON runner_jobs(cli, id DESC, finished_at, started_at, state)
    WHERE kind = 'audit' AND source != 'prep_agent' AND state IN ('done', 'failed')
      AND started_at IS NOT NULL AND finished_at IS NOT NULL
      AND (state = 'done' OR CASE WHEN json_valid(result) THEN coalesce(json_extract(result, '$.gateway_error'), '') ELSE '' END != 'no_model_at_bar');

-- Tiny partial index covering queued audit jobs so auditLandingChance's
-- queued-ahead count never falls back to a rowid<? scan after ANALYZE.
CREATE INDEX IF NOT EXISTS runner_jobs_audit_queued
    ON runner_jobs(cli, id)
    WHERE state = 'queued' AND kind = 'audit' AND source != 'prep_agent';
