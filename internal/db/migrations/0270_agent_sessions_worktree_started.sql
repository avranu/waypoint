-- WP-2338: bindOwnSessions looks for a worktree session of a user that began
-- after a step did. With only agent_sessions(user_id, cli_id) to go by, it
-- read every session the user ever had, once per open step, inside the write
-- lock (5 to 10 seconds a minute on a 4.8 GB database).
CREATE INDEX IF NOT EXISTS agent_sessions_worktree_started
    ON agent_sessions(user_id, started_at) WHERE worktree = 1;
