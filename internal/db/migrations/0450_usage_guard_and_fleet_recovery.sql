-- Indexes eliminating O(days^2) / full-table scans in GET /api/v1/usage/guard
-- and guardNonClaudeSessionsWith that pinned SQLite WAL checkpoints (WP-2999).
CREATE INDEX IF NOT EXISTS usage_sessions_user_session
    ON usage_sessions(user_id, session, machine)
    WHERE machine != '';

CREATE INDEX IF NOT EXISTS usage_sessions_user_null_last
    ON usage_sessions(user_id)
    WHERE last_at IS NULL;

CREATE INDEX IF NOT EXISTS agent_sessions_user_nonclaude_seen
    ON agent_sessions(user_id, last_seen_at, machine, cli_id)
    WHERE cli != '' AND cli != 'claude';

CREATE INDEX IF NOT EXISTS agent_sessions_user_nonclaude_open
    ON agent_sessions(user_id, machine, cli_id)
    WHERE cli != '' AND cli != 'claude' AND ended_at IS NULL;

CREATE INDEX IF NOT EXISTS runner_jobs_guard_window
    ON runner_jobs(owner_id, finished_at, started_at, kind, cli, source)
    WHERE state NOT IN ('queued', 'running') AND finished_at IS NOT NULL;

-- Bounded idempotent recovery ledger for Layer 2 independent fleet stall
-- detection and automatic self-recovery (WP-2999).
CREATE TABLE IF NOT EXISTS fleet_recovery_actions (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    kind            TEXT    NOT NULL,
    target_type     TEXT    NOT NULL,
    target_id       INTEGER NOT NULL,
    fingerprint     TEXT    NOT NULL,
    attempts        INTEGER NOT NULL DEFAULT 0,
    last_attempt_at INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER NOT NULL DEFAULT 0,
    escalated_at    INTEGER NOT NULL DEFAULT 0,
    last_outcome    TEXT    NOT NULL DEFAULT '',
    detail          TEXT    NOT NULL DEFAULT '',
    UNIQUE(kind, target_type, target_id, fingerprint)
);

CREATE INDEX IF NOT EXISTS fleet_recovery_actions_lookup
    ON fleet_recovery_actions(kind, target_type, target_id);
