-- Push delivery targets for agent sessions (WP-2361): T3 Code thread id
-- (for `t3 thread send`) and standalone tmux pane (for non-Claude CLI
-- sessions running inside tmux without Claude Code's session registry).
ALTER TABLE agent_sessions ADD COLUMN t3_thread_id TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_sessions ADD COLUMN tmux_pane TEXT NOT NULL DEFAULT '';
