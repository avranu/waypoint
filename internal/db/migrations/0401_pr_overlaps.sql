-- Proactive PR overlap/conflict detection and goal-aware architectural reconciliation (WP-2565).

CREATE TABLE pr_overlaps (
    id                      INTEGER PRIMARY KEY AUTOINCREMENT,
    forge_id                INTEGER NOT NULL REFERENCES forges(id) ON DELETE CASCADE,
    repo                    TEXT    NOT NULL,
    base_ref                TEXT    NOT NULL DEFAULT '',
    low_pr_id               INTEGER NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    high_pr_id              INTEGER NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    low_head_sha            TEXT    NOT NULL DEFAULT '',
    high_head_sha           TEXT    NOT NULL DEFAULT '',
    status                  TEXT    NOT NULL DEFAULT 'detected',
    stage                   TEXT    NOT NULL DEFAULT 'assess',
    severity                TEXT    NOT NULL DEFAULT 'medium',
    reasons_json            TEXT    NOT NULL DEFAULT '[]',
    shared_files_json       TEXT    NOT NULL DEFAULT '[]',
    conflict_files_json     TEXT    NOT NULL DEFAULT '[]',
    relations_json          TEXT    NOT NULL DEFAULT '[]',
    suggested_parent_pr_id  INTEGER REFERENCES pull_requests(id) ON DELETE SET NULL,
    target_pr_id            INTEGER REFERENCES pull_requests(id) ON DELETE SET NULL,
    runner_job_id           INTEGER REFERENCES runner_jobs(id) ON DELETE SET NULL,
    action                  TEXT    NOT NULL DEFAULT '',
    parent_pr_id            INTEGER REFERENCES pull_requests(id) ON DELETE SET NULL,
    child_pr_id             INTEGER REFERENCES pull_requests(id) ON DELETE SET NULL,
    keep_pr_id              INTEGER REFERENCES pull_requests(id) ON DELETE SET NULL,
    close_pr_id             INTEGER REFERENCES pull_requests(id) ON DELETE SET NULL,
    decision_json           TEXT    NOT NULL DEFAULT '',
    context_summary         TEXT    NOT NULL DEFAULT '',
    outcome_note            TEXT    NOT NULL DEFAULT '',
    request_id              INTEGER REFERENCES requests(id) ON DELETE SET NULL,
    attempts                INTEGER NOT NULL DEFAULT 0,
    next_retry_at           INTEGER,
    created_at              INTEGER NOT NULL,
    updated_at              INTEGER NOT NULL,
    resolved_at             INTEGER,
    CHECK (low_pr_id < high_pr_id),
    UNIQUE (low_pr_id, high_pr_id)
);

CREATE INDEX idx_pr_overlaps_low ON pr_overlaps(low_pr_id);
CREATE INDEX idx_pr_overlaps_high ON pr_overlaps(high_pr_id);
CREATE INDEX idx_pr_overlaps_status ON pr_overlaps(status, next_retry_at);
CREATE INDEX idx_pr_overlaps_job ON pr_overlaps(runner_job_id) WHERE runner_job_id IS NOT NULL;
CREATE INDEX idx_pr_overlaps_request ON pr_overlaps(request_id) WHERE request_id IS NOT NULL;
