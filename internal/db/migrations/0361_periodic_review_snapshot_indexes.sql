-- Index for the periodic review health snapshot (WP-2608). In production its
-- reads ran for nearly an hour each and held the WAL checkpoint back; the
-- stale-in-progress NOT EXISTS and the overlapping-session check walked all of
-- agent_sessions once per issue.

-- Sessions of an issue by start. The older agent_sessions_live_issue is partial
-- (ended_at IS NULL) and cannot serve them: a session whose state is still
-- working or waiting can have ended_at set.
--
-- The snapshot's other large-table indexes (ci_test_runs, usage_hours,
-- usage_sessions, cli_hours, fact_tool_calls) are not built here: migrations run
-- before the listener and a deploy rolls back after 3 minutes without /healthz.
-- See WP-2609.
CREATE INDEX IF NOT EXISTS agent_sessions_issue_started
    ON agent_sessions(issue_id, started_at);
