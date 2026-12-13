-- Server-verified human-prompt provenance (WP-2352).
--
-- session_human_prompts stores verbatim prompts recorded on the server from
-- interactive session hooks that passed strict human-origin verification.
-- Rows are append-only and enforced immutable by triggers; session_id and
-- user_id use ON DELETE SET NULL so deleting a user or session preserves the
-- provenance row and keeps linked Waypoint items intact.
CREATE TABLE session_human_prompts (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id   INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
    user_id      INTEGER REFERENCES users(id) ON DELETE SET NULL,
    token_id     INTEGER NOT NULL DEFAULT 0,
    hook_key     TEXT    NOT NULL DEFAULT '',
    harness      TEXT    NOT NULL DEFAULT '',
    body         TEXT    NOT NULL,
    body_sha256  TEXT    NOT NULL,
    truncated    INTEGER NOT NULL DEFAULT 0,
    original_len INTEGER NOT NULL DEFAULT 0,
    origin       TEXT    NOT NULL DEFAULT 'interactive_hook',
    created_at   INTEGER NOT NULL
);

CREATE TRIGGER session_human_prompts_no_update
BEFORE UPDATE ON session_human_prompts
WHEN NEW.body != OLD.body
  OR NEW.body_sha256 != OLD.body_sha256
  OR NEW.origin != OLD.origin
  OR NEW.harness != OLD.harness
  OR NEW.hook_key != OLD.hook_key
  OR NEW.token_id != OLD.token_id
  OR NEW.truncated != OLD.truncated
  OR NEW.original_len != OLD.original_len
  OR NEW.created_at != OLD.created_at
  OR (NEW.session_id IS NOT NULL AND NEW.session_id IS NOT OLD.session_id)
  OR (NEW.user_id IS NOT NULL AND NEW.user_id IS NOT OLD.user_id)
BEGIN
    SELECT RAISE(ABORT, 'session_human_prompts rows are immutable');
END;

CREATE TRIGGER session_human_prompts_no_delete
BEFORE DELETE ON session_human_prompts
BEGIN
    SELECT RAISE(ABORT, 'session_human_prompts rows are immutable');
END;

CREATE INDEX session_human_prompts_session ON session_human_prompts(session_id, id DESC);
CREATE UNIQUE INDEX session_human_prompts_hook_key ON session_human_prompts(session_id, hook_key) WHERE session_id IS NOT NULL AND hook_key != '';

-- active_human_prompt_id is the session's currently active verified human
-- prompt for the live turn; cleared on turn Stop, any non-human prompt,
-- non-prompt wakeup, or session end. spawned_by records launcher/follow-up
-- provenance (e.g. WAYPOINT_FOLLOWUP) so server-side checks fail closed.
ALTER TABLE agent_sessions ADD COLUMN active_human_prompt_id INTEGER REFERENCES session_human_prompts(id) ON DELETE SET NULL;
ALTER TABLE agent_sessions ADD COLUMN spawned_by TEXT NOT NULL DEFAULT '';

-- Carry verified human-prompt provenance onto agent-written Waypoint items.
ALTER TABLE issues ADD COLUMN human_prompt_id INTEGER REFERENCES session_human_prompts(id) ON DELETE SET NULL;
ALTER TABLE comments ADD COLUMN human_prompt_id INTEGER REFERENCES session_human_prompts(id) ON DELETE SET NULL;
ALTER TABLE design_notes ADD COLUMN human_prompt_id INTEGER REFERENCES session_human_prompts(id) ON DELETE SET NULL;
ALTER TABLE design_revisions ADD COLUMN human_prompt_id INTEGER REFERENCES session_human_prompts(id) ON DELETE SET NULL;
ALTER TABLE pages ADD COLUMN human_prompt_id INTEGER REFERENCES session_human_prompts(id) ON DELETE SET NULL;

-- Record whether a safety screen evaluation received verified human prompt evidence.
ALTER TABLE task_safety ADD COLUMN had_verified_human_prompt INTEGER NOT NULL DEFAULT 0;
