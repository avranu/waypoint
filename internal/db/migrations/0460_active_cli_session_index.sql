-- WP-2904: Covering partial index for EnsureCLISessionWithContext active non-claude CLI cap check (#33500).
CREATE INDEX IF NOT EXISTS agent_sessions_active_cli_count
    ON agent_sessions(user_id, last_seen_at, state, cli, ended_at)
    WHERE cli != 'claude' AND ended_at IS NULL;
