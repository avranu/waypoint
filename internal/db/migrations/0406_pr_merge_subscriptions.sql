-- Server-persisted PR-merge thread/session subscriptions (WP-2737).
-- Lets an agent session register "wake this session/T3 thread when PR #N merges
-- (or closes)" without blocking long-polls or admin polling loops.

CREATE TABLE pr_merge_subscriptions (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    pr_id        INTEGER NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    session_id   INTEGER NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
    user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    note         TEXT    NOT NULL DEFAULT '',
    state        TEXT    NOT NULL DEFAULT 'waiting' CHECK (state IN ('waiting', 'notified', 'cancelled', 'expired')),
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,
    fired_at     INTEGER,
    UNIQUE (pr_id, session_id)
);

CREATE INDEX idx_pr_merge_subs_pr_waiting ON pr_merge_subscriptions(pr_id, expires_at) WHERE state = 'waiting';
CREATE INDEX idx_pr_merge_subs_session ON pr_merge_subscriptions(session_id, state);
CREATE INDEX idx_pr_merge_subs_user ON pr_merge_subscriptions(user_id, state);
