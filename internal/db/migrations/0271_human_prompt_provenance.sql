-- Server-verified human-prompt provenance (WP-2352).
--
-- session_human_prompts stores verbatim prompts recorded on the server from
-- interactive session hooks that passed strict human-origin verification.
-- Rows are immutable and kept independently of session_events trimming so
-- linked Waypoint items and the safety screen always have exact evidence.
CREATE TABLE session_human_prompts (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id  INTEGER NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
    user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    hook_key    TEXT    NOT NULL DEFAULT '',
    harness     TEXT    NOT NULL DEFAULT '',
    body        TEXT    NOT NULL,
    body_sha256 TEXT    NOT NULL,
    origin      TEXT    NOT NULL DEFAULT 'interactive_hook',
    created_at  INTEGER NOT NULL
);

CREATE INDEX session_human_prompts_session ON session_human_prompts(session_id, id DESC);
CREATE UNIQUE INDEX session_human_prompts_hook_key ON session_human_prompts(session_id, hook_key) WHERE hook_key != '';

-- active_human_prompt_id is the session's currently active verified human
-- prompt for the live turn; cleared on any non-human prompt, non-prompt wakeup,
-- or session end. spawned_by records launcher/follow-up provenance (e.g.
-- WAYPOINT_FOLLOWUP) so server-side checks fail closed on spawned sessions.
ALTER TABLE agent_sessions ADD COLUMN active_human_prompt_id INTEGER REFERENCES session_human_prompts(id) ON DELETE SET NULL;
ALTER TABLE agent_sessions ADD COLUMN spawned_by TEXT NOT NULL DEFAULT '';

-- Carry verified human-prompt provenance onto agent-written Waypoint items.
ALTER TABLE issues ADD COLUMN human_prompt_id INTEGER REFERENCES session_human_prompts(id) ON DELETE SET NULL;
ALTER TABLE comments ADD COLUMN human_prompt_id INTEGER REFERENCES session_human_prompts(id) ON DELETE SET NULL;
ALTER TABLE design_notes ADD COLUMN human_prompt_id INTEGER REFERENCES session_human_prompts(id) ON DELETE SET NULL;
ALTER TABLE design_revisions ADD COLUMN human_prompt_id INTEGER REFERENCES session_human_prompts(id) ON DELETE SET NULL;
ALTER TABLE pages ADD COLUMN human_prompt_id INTEGER REFERENCES session_human_prompts(id) ON DELETE SET NULL;
