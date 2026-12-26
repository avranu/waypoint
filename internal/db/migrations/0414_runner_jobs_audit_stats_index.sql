-- Narrow partial index on runner_jobs for recent finished audit statistics
-- (auditLandingChance and auditProgress, WP-2888).
--
-- Previously both queries fell back to runner_jobs_state(state, created_at)
-- across every done/failed runner job in the table plus a temp B-tree for
-- ORDER BY id DESC, causing 1.1s-2.2s reads that pinned SQLite readers and
-- starved WAL checkpoints.
--
-- Keying (cli, id DESC, finished_at, started_at, state) on the partial
-- predicate satisfies ORDER BY id DESC without a temp B-tree and lets SQLite's
-- DeferredSeek skip main-table reads for all 'done' rows and out-of-window
-- rows, reading result only for recent 'failed' audit rows.
CREATE INDEX IF NOT EXISTS runner_jobs_audit_finished
    ON runner_jobs(cli, id DESC, finished_at, started_at, state)
    WHERE kind = 'audit' AND source != 'prep_agent' AND state IN ('done', 'failed')
      AND started_at IS NOT NULL AND finished_at IS NOT NULL;
