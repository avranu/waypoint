-- Deterministic, zero-LLM cross-session handoff snapshots (WP-2522, WP-1459, WP-ADR110 D4).
-- Persisted on pause, release, lapsed claim, resume, or on-demand via `wp session state`,
-- so resumed/compacted sessions recover branch, PR/audit state, open findings,
-- tree-matched test_evidence, uncommitted files, and linked tasks/decisions without
-- burning turns re-reading the repo.
CREATE TABLE session_handoff_states (
    id           INTEGER PRIMARY KEY,
    project_id   INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    issue_id     INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    session_id   INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
    agent        TEXT    NOT NULL DEFAULT '',
    trigger      TEXT    NOT NULL DEFAULT '',
    branch       TEXT    NOT NULL DEFAULT '',
    worktree     TEXT    NOT NULL DEFAULT '',
    head_sha     TEXT    NOT NULL DEFAULT '',
    tree_hash    TEXT    NOT NULL DEFAULT '',
    state_json   TEXT    NOT NULL DEFAULT '{}',
    compact_text TEXT    NOT NULL DEFAULT '',
    created_at   INTEGER NOT NULL
);

CREATE INDEX session_handoff_issue_at ON session_handoff_states(issue_id, created_at DESC, id DESC);
CREATE INDEX session_handoff_session_at ON session_handoff_states(session_id, created_at DESC, id DESC) WHERE session_id IS NOT NULL;
