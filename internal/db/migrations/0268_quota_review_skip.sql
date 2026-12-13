-- Skip adversarial review when Claude quota is low and queue a retrospective
-- adversarial review task after quota resets (WP-1081).

ALTER TABLE project_repos ADD COLUMN skip_review_on_low_quota INTEGER NOT NULL DEFAULT 1;

-- Records both when the low-quota skip strategy ran (skipped_low_quota) and
-- when it was not employed (not_employed_repo_off, mid_turn_exhausted), with
-- the quota snapshot at decision time so impact on PR review comments, Claude
-- quota spent fixing them, retrospective review findings/cost, and post-reset
-- token usage & review efficacy can be measured (WP-1081, WP-1082).
CREATE TABLE review_quota_events (
    id                 INTEGER PRIMARY KEY,
    project_id         INTEGER REFERENCES projects(id) ON DELETE CASCADE,
    issue_id           INTEGER REFERENCES issues(id) ON DELETE SET NULL,
    round_id           INTEGER REFERENCES work_log(id) ON DELETE SET NULL,
    pr_id              INTEGER REFERENCES pull_requests(id) ON DELETE SET NULL,
    retro_issue_id     INTEGER REFERENCES issues(id) ON DELETE SET NULL,
    session_id         INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
    user_id            INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    repo               TEXT    NOT NULL DEFAULT '',
    branch             TEXT    NOT NULL DEFAULT '',
    head_sha           TEXT    NOT NULL DEFAULT '',
    stakes_tier        TEXT    NOT NULL DEFAULT '',
    -- skipped_low_quota, not_employed_repo_off, mid_turn_exhausted
    strategy           TEXT    NOT NULL,
    -- openllms_failed, openllms_refused, openllms_timeout, openllms_empty, review_audit, babysit_round, session_turn
    trigger_source     TEXT    NOT NULL DEFAULT '',
    reason             TEXT    NOT NULL DEFAULT '',
    openllms_error     TEXT    NOT NULL DEFAULT '',
    quota_window       TEXT    NOT NULL DEFAULT '', -- five_hour, seven_day, both
    five_hour_pct      REAL,
    five_hour_resets   INTEGER,
    week_pct           REAL,
    week_even_pct      REAL,
    week_resets        INTEGER,
    reset_at           INTEGER, -- effective quota reset timestamp (ms)
    exhausted_mid_turn INTEGER NOT NULL DEFAULT 0,
    exhausted_at       INTEGER,
    exhausted_detail   TEXT    NOT NULL DEFAULT '',
    created_at         INTEGER NOT NULL
);

CREATE INDEX review_quota_events_project_time ON review_quota_events(project_id, created_at);
CREATE INDEX review_quota_events_round ON review_quota_events(round_id) WHERE round_id IS NOT NULL;
CREATE INDEX review_quota_events_pr ON review_quota_events(pr_id) WHERE pr_id IS NOT NULL;
CREATE INDEX review_quota_events_retro ON review_quota_events(retro_issue_id) WHERE retro_issue_id IS NOT NULL;
CREATE INDEX review_quota_events_user_reset ON review_quota_events(user_id, reset_at, created_at);
CREATE UNIQUE INDEX review_quota_events_round_strategy ON review_quota_events(round_id, strategy) WHERE round_id IS NOT NULL;
