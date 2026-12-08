-- Deterministic PR review churn tracking and architectural diagnosis records
-- (WP-2232, WP-ADR170).

-- Bounded per-push diffs captured for PR commits (both external and babysitter
-- pushes) so deterministic heuristic/regex-churn analysis runs offline with
-- zero extra forge or LLM calls.
CREATE TABLE pr_push_diffs (
    id         INTEGER PRIMARY KEY,
    pr_id      INTEGER NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    sha        TEXT    NOT NULL,
    prev_sha   TEXT    NOT NULL DEFAULT '',
    diff       TEXT    NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    UNIQUE (pr_id, sha)
);
CREATE INDEX pr_push_diffs_pr ON pr_push_diffs(pr_id, created_at, id);

-- Architectural diagnosis verdicts recorded to resolve a PR churn hold.
CREATE TABLE pr_churn_diagnoses (
    id              INTEGER PRIMARY KEY,
    pr_id           INTEGER NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    head_sha        TEXT    NOT NULL DEFAULT '',
    verdict         TEXT    NOT NULL, -- rearchitect, simplify, narrow, defer, proceed
    summary         TEXT    NOT NULL,
    signals         TEXT    NOT NULL DEFAULT '[]',
    hot_files       TEXT    NOT NULL DEFAULT '[]',
    tripped_rounds  INTEGER NOT NULL DEFAULT 0,
    max_file_rounds INTEGER NOT NULL DEFAULT 0,
    by_kind         TEXT    NOT NULL DEFAULT '', -- person, agent
    by_name         TEXT    NOT NULL DEFAULT '',
    user_id         INTEGER REFERENCES users(id) ON DELETE SET NULL,
    agent           TEXT    NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL,
    session_id       INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
    session_issue_id INTEGER REFERENCES issues(id) ON DELETE SET NULL
);
CREATE INDEX pr_churn_diagnoses_pr ON pr_churn_diagnoses(pr_id, id DESC);
