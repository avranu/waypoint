-- Deduplicates unexpected mid-period quota reset notifications (one per user,
-- pool, account, span, and detected reset timestamp; WP-2998).
CREATE TABLE quota_reset_alerts (
    user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    pool        TEXT NOT NULL,
    account     TEXT NOT NULL DEFAULT '',
    span        TEXT NOT NULL,
    resets_at   INTEGER NOT NULL,
    reset_at    INTEGER NOT NULL,
    was_pct     REAL NOT NULL,
    now_pct     REAL NOT NULL,
    notified_at INTEGER NOT NULL,
    PRIMARY KEY (user_id, pool, account, span, reset_at)
);
