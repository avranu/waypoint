-- Periodic project health and improvement reviews (WP-2355).

CREATE TABLE periodic_review_configs (
    project_id    INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    owner_user_id INTEGER REFERENCES users(id), -- who last saved it: whose runners it uses (NULL: an agent saved it)
    config_json   TEXT    NOT NULL,
    updated_at    INTEGER NOT NULL
);

CREATE TABLE periodic_review_runs (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id          INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    owner_user_id       INTEGER REFERENCES users(id), -- pinned at run creation so verify/fallback use the same owner (WP-2388)
    cadence             TEXT    NOT NULL,
    period_key          TEXT    NOT NULL,
    attempt             INTEGER NOT NULL DEFAULT 1, -- a scheduled period's retries after failures keep the earlier runs
    trigger_kind        TEXT    NOT NULL,
    status              TEXT    NOT NULL,
    model               TEXT    NOT NULL DEFAULT '',
    runner_job_id       INTEGER REFERENCES runner_jobs(id) ON DELETE SET NULL,
    verify_job_id       INTEGER REFERENCES runner_jobs(id) ON DELETE SET NULL,
    page_id             INTEGER REFERENCES pages(id) ON DELETE SET NULL,
    -- 1: collected with telemetry only instance admins may see. It decides whether
    -- the run's job gets a read-only token and who may read the run, so it has no
    -- default: every insert says which.
    server_wide         INTEGER NOT NULL CHECK (server_wide IN (0, 1)),
    snapshot_json       TEXT    NOT NULL DEFAULT '{}',
    deltas_json         TEXT    NOT NULL DEFAULT '{}',
    report_json         TEXT    NOT NULL DEFAULT '{}',
    report_text         TEXT    NOT NULL DEFAULT '',
    verification_json   TEXT    NOT NULL DEFAULT '{}',
    findings_count      INTEGER NOT NULL DEFAULT 0,
    filed_issues_json   TEXT    NOT NULL DEFAULT '[]',
    filed_requests_json TEXT    NOT NULL DEFAULT '[]',
    coverage_verified   INTEGER,
    error               TEXT    NOT NULL DEFAULT '',
    started_at          INTEGER NOT NULL,
    finished_at         INTEGER,
    UNIQUE(project_id, cadence, period_key, attempt)
);

CREATE INDEX idx_periodic_review_runs_proj_cadence ON periodic_review_runs(project_id, cadence, started_at DESC);
CREATE INDEX idx_periodic_review_runs_status ON periodic_review_runs(status);
