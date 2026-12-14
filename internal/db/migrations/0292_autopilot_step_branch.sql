-- WP-2334: the branch a T3 start created for its session (autopilot-<key>),
-- so bindOwnSessions can tie the step to the session that reports it.
ALTER TABLE autopilot_steps ADD COLUMN next_branch TEXT NOT NULL DEFAULT '';

-- The bind looks an open session up by its branch once a minute per unbound
-- start, under the write lock; without this it reads every session the user
-- ever had (as WP-2338 found for the prestarted bind).
CREATE INDEX IF NOT EXISTS agent_sessions_open_branch
    ON agent_sessions(user_id, branch) WHERE ended_at IS NULL;
