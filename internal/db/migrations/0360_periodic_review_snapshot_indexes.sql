-- Indexes for the periodic review health snapshot (WP-2608). In production its
-- reads ran for nearly an hour each and held the WAL checkpoint back; each of
-- these statements walked a whole table.

-- Sessions of an issue, newest start first: the "stale in progress" NOT EXISTS
-- and the overlapping-session duplicate check. The older agent_sessions_live_issue
-- is partial (ended_at IS NULL) and cannot serve them: a session whose state is
-- still working or waiting can have ended_at set.
CREATE INDEX IF NOT EXISTS agent_sessions_issue_started
    ON agent_sessions(issue_id, started_at);

-- Slowest tests in a window: read (test_id, at, ms) from the index instead of
-- the table. The existing ci_test_runs_slow_pass is partial and not usable here.
CREATE INDEX IF NOT EXISTS ci_test_runs_test_at_ms
    ON ci_test_runs(test_id, at, ms);

-- Time-window reads of the usage tables, whose other indexes lead with user_id.
CREATE INDEX IF NOT EXISTS usage_hours_hour ON usage_hours(hour);
CREATE INDEX IF NOT EXISTS usage_sessions_last_at ON usage_sessions(last_at);
CREATE INDEX IF NOT EXISTS cli_hours_hour ON cli_hours(hour);
CREATE INDEX IF NOT EXISTS fact_tool_calls_at ON fact_tool_calls(at);
