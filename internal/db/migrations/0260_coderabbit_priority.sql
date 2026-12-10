-- Track rate-limited CodeRabbit asks and deferred initial asks so large PRs
-- are prioritized over small PRs when CodeRabbit quota is tight or recovering
-- from a rate-limit cooldown (WP-2288).
ALTER TABLE own_comments ADD COLUMN rate_limited_at INTEGER;

CREATE INDEX own_comments_coderabbit_recent
    ON own_comments(body, created_at)
    WHERE rate_limited_at IS NULL;

CREATE TABLE coderabbit_deferred (
    pr_id           INTEGER NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    automation_id   INTEGER NOT NULL REFERENCES automations(id) ON DELETE CASCADE,
    forge_id        INTEGER NOT NULL,
    head_sha        TEXT    NOT NULL DEFAULT '',
    reason          TEXT    NOT NULL DEFAULT '',
    fail_count      INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    PRIMARY KEY (pr_id, automation_id)
);

CREATE INDEX coderabbit_deferred_forge ON coderabbit_deferred(forge_id, updated_at);
