-- Stop duplicate autopilot dispatches by construction (WP-2334, WP-2340, WP-2345).
--
-- active_issue equals next_issue while an autopilot step is actively starting
-- or holding a dispatched task (until its run completes terminally, the task
-- leaves In Progress, its bound session ends/moves on, or its unbound start
-- is reconciled as ended/expired). The partial unique index enforces at most
-- one active autopilot dispatch per issue at the database layer regardless of
-- caller or race.
ALTER TABLE autopilot_steps ADD COLUMN active_issue INTEGER REFERENCES issues(id) ON DELETE SET NULL;
ALTER TABLE autopilot_steps ADD COLUMN next_branch TEXT NOT NULL DEFAULT '';
ALTER TABLE autopilot_steps ADD COLUMN next_thread_id TEXT NOT NULL DEFAULT '';
ALTER TABLE autopilot_steps ADD COLUMN next_worktree TEXT NOT NULL DEFAULT '';

-- Backfill any in-flight starting steps (at most the newest per issue).
UPDATE autopilot_steps SET active_issue = next_issue
WHERE id IN (
    SELECT max(id) FROM autopilot_steps
    WHERE state = 'starting' AND next_issue IS NOT NULL
    GROUP BY next_issue
);

-- Also backfill in-flight started steps whose task is still In Progress with
-- no terminal run since the step began and no starting step already claiming it.
UPDATE autopilot_steps SET active_issue = next_issue
WHERE id IN (
    SELECT max(st.id) FROM autopilot_steps st
    JOIN issues i ON i.id = st.next_issue
    JOIN statuses s ON s.id = i.status_id
    WHERE st.state = 'started'
      AND st.next_issue IS NOT NULL
      AND s.category = 'in_progress'
      AND NOT EXISTS (
          SELECT 1 FROM autopilot_steps other
          WHERE other.active_issue = st.next_issue
      )
      AND NOT EXISTS (
          SELECT 1 FROM agent_runs r
          WHERE r.issue_id = st.next_issue
            AND r.ended_at IS NOT NULL
            AND r.ended_at >= st.created_at
            AND r.outcome NOT IN ('expired', 'paused', 'timeout')
      )
    GROUP BY st.next_issue
);

CREATE UNIQUE INDEX IF NOT EXISTS autopilot_steps_one_active_issue
    ON autopilot_steps(active_issue) WHERE active_issue IS NOT NULL;

CREATE INDEX IF NOT EXISTS autopilot_steps_active_project
    ON autopilot_steps(user_id, project_id) WHERE active_issue IS NOT NULL;

-- Record the initial branch a session started on (never overwritten by later
-- checkouts) so branch-based binding survives branch switches, and index open
-- sessions by branch, start_branch and cwd so minute-sweep binds stay O(log N)
-- under the write lock (WP-2338).
ALTER TABLE agent_sessions ADD COLUMN start_branch TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS agent_sessions_open_branch
    ON agent_sessions(user_id, branch) WHERE ended_at IS NULL;

CREATE INDEX IF NOT EXISTS agent_sessions_open_start_branch
    ON agent_sessions(user_id, start_branch) WHERE ended_at IS NULL;

CREATE INDEX IF NOT EXISTS agent_sessions_open_cwd
    ON agent_sessions(user_id, cwd) WHERE ended_at IS NULL;

-- Tie unbound kickoff prompt records directly to the autopilot step that
-- created them so SessionHook binds step, session, and open run on the first
-- prompt without waiting for a sweep or relying on branch/clock matching.
ALTER TABLE typed_prompts ADD COLUMN step_id INTEGER REFERENCES autopilot_steps(id) ON DELETE SET NULL;
CREATE INDEX typed_prompts_step ON typed_prompts(step_id, kind) WHERE step_id IS NOT NULL;
