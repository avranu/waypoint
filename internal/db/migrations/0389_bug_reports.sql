-- First-class Bug Reports (B-N): unverified sightings and anomaly leads
-- separated from human-only requests (R-N) and work issues (WP-ADR172).

CREATE TABLE bug_reports (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id            INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    number                INTEGER NOT NULL,
    fingerprint           TEXT    NOT NULL DEFAULT '',

    -- Epistemically separated, bounded fields.
    title                 TEXT    NOT NULL CHECK(length(title) <= 160),
    symptom               TEXT    NOT NULL CHECK(length(symptom) > 0 AND length(symptom) <= 2000),
    expected              TEXT    NOT NULL DEFAULT '' CHECK(length(expected) <= 500),
    evidence              TEXT    NOT NULL DEFAULT '' CHECK(length(evidence) <= 4000),
    repro                 TEXT    NOT NULL DEFAULT '' CHECK(length(repro) <= 1000),
    hypothesis            TEXT    NOT NULL DEFAULT '' CHECK(length(hypothesis) <= 800),

    -- Classification.
    kind                  TEXT    NOT NULL DEFAULT 'unknown' CHECK(kind IN ('logic','crash','flaky','perf','security','data','infra','ux','unknown')),
    severity              TEXT    NOT NULL DEFAULT 'medium'  CHECK(severity IN ('low','medium','high','critical')),
    confidence            TEXT    NOT NULL DEFAULT 'medium'  CHECK(confidence IN ('low','medium','high')),
    environment           TEXT    NOT NULL DEFAULT 'unknown' CHECK(environment IN ('local','ci','production','staging','unknown')),

    -- Anchors and provenance.
    commit_sha            TEXT    NOT NULL DEFAULT '' CHECK(length(commit_sha) <= 64),
    branch                TEXT    NOT NULL DEFAULT '' CHECK(length(branch) <= 200),
    release_version       TEXT    NOT NULL DEFAULT '' CHECK(length(release_version) <= 100),
    reporter_user_id      INTEGER REFERENCES users(id) ON DELETE SET NULL,
    reporter_agent        TEXT    NOT NULL DEFAULT '' CHECK(length(reporter_agent) <= 120),
    reporter_model        TEXT    NOT NULL DEFAULT '' CHECK(length(reporter_model) <= 120),
    reporter_effort       TEXT    NOT NULL DEFAULT '' CHECK(length(reporter_effort) <= 20),
    source_session_id     INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
    source_issue_id       INTEGER REFERENCES issues(id) ON DELETE SET NULL,
    source_pr_id          INTEGER REFERENCES pull_requests(id) ON DELETE SET NULL,
    source_request_id     INTEGER REFERENCES requests(id) ON DELETE SET NULL,
    origin_issue_id       INTEGER REFERENCES issues(id) ON DELETE SET NULL,
    origin_depth          INTEGER NOT NULL DEFAULT 0,
    -- The agent session that wrote the row and the task it held (WP-ADR145
    -- point 6); NULL for a person or a client that sent no session.
    session_id            INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
    session_issue_id      INTEGER REFERENCES issues(id) ON DELETE SET NULL,

    -- Safety screening (WP-ADR10 / WP-ADR11).
    safety_verdict        TEXT    NOT NULL DEFAULT 'pending' CHECK(safety_verdict IN ('pending','clear','hold','released')),
    safety_flags          TEXT    NOT NULL DEFAULT '[]',
    safety_hash           TEXT    NOT NULL DEFAULT '',
    safety_released_by    INTEGER REFERENCES users(id) ON DELETE SET NULL,
    safety_released_at    INTEGER,

    -- Lifecycle and settlement.
    state                 TEXT    NOT NULL DEFAULT 'open' CHECK(state IN ('open','investigating','confirmed','fixed','duplicate','invalid','stale','withdrawn')),
    investigation_issue_id INTEGER REFERENCES issues(id) ON DELETE SET NULL,
    investigation_attempts INTEGER NOT NULL DEFAULT 0,
    investigating_since   INTEGER,
    resolution_issue_id   INTEGER REFERENCES issues(id) ON DELETE SET NULL,
    duplicate_of_id       INTEGER REFERENCES bug_reports(id) ON DELETE SET NULL,
    related_report_id     INTEGER REFERENCES bug_reports(id) ON DELETE SET NULL,
    fixed_commit_sha      TEXT    NOT NULL DEFAULT '' CHECK(length(fixed_commit_sha) <= 64),
    fixed_pr_id           INTEGER REFERENCES pull_requests(id) ON DELETE SET NULL,
    decided_by            INTEGER REFERENCES users(id) ON DELETE SET NULL,
    decided_agent         TEXT    NOT NULL DEFAULT '' CHECK(length(decided_agent) <= 120),
    decided_model         TEXT    NOT NULL DEFAULT '' CHECK(length(decided_model) <= 120),
    decided_effort        TEXT    NOT NULL DEFAULT '' CHECK(length(decided_effort) <= 20),
    decided_at            INTEGER,
    resolution_note       TEXT    NOT NULL DEFAULT '' CHECK(length(resolution_note) <= 2000),
    resolution_evidence   TEXT    NOT NULL DEFAULT '' CHECK(length(resolution_evidence) <= 4000),

    -- Freshness counters and pruning-resilient strength/sighter trackers.
    sighting_count        INTEGER NOT NULL DEFAULT 1,
    distinct_sighters     INTEGER NOT NULL DEFAULT 1,
    seen_sighters         TEXT    NOT NULL DEFAULT '[]',
    strongest_model       TEXT    NOT NULL DEFAULT '' CHECK(length(strongest_model) <= 120),
    strongest_effort      TEXT    NOT NULL DEFAULT '' CHECK(length(strongest_effort) <= 20),
    first_seen_at         INTEGER NOT NULL,
    last_seen_at          INTEGER NOT NULL,
    last_seen_commit      TEXT    NOT NULL DEFAULT '' CHECK(length(last_seen_commit) <= 64),
    stale_reason          TEXT    NOT NULL DEFAULT '' CHECK(length(stale_reason) <= 500),
    staleness_checked_at  INTEGER,

    created_at            INTEGER NOT NULL,
    updated_at            INTEGER NOT NULL,

    UNIQUE(project_id, number)
);

-- Atomically collapse concurrent duplicate writes for active reports.
CREATE UNIQUE INDEX idx_bug_reports_open_fingerprint
    ON bug_reports(project_id, fingerprint)
    WHERE fingerprint != '' AND state IN ('open', 'investigating');

CREATE INDEX idx_bug_reports_project_state_seen
    ON bug_reports(project_id, state, safety_verdict, last_seen_at DESC);

CREATE INDEX idx_bug_reports_project_fingerprint
    ON bug_reports(project_id, fingerprint)
    WHERE fingerprint != '';

CREATE INDEX idx_bug_reports_rate_limit
    ON bug_reports(project_id, reporter_user_id, created_at);

CREATE INDEX idx_bug_reports_investigation_issue
    ON bug_reports(investigation_issue_id)
    WHERE investigation_issue_id IS NOT NULL;

CREATE INDEX idx_bug_reports_pending_safety
    ON bug_reports(safety_verdict, updated_at)
    WHERE safety_verdict = 'pending';

-- Append-only corroborating sightings; bounded retention keeps first 3 + latest 7 rows.
CREATE TABLE bug_report_sightings (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    report_id         INTEGER NOT NULL REFERENCES bug_reports(id) ON DELETE CASCADE,
    seen_at           INTEGER NOT NULL,
    commit_sha        TEXT    NOT NULL DEFAULT '' CHECK(length(commit_sha) <= 64),
    branch            TEXT    NOT NULL DEFAULT '' CHECK(length(branch) <= 200),
    environment       TEXT    NOT NULL DEFAULT 'unknown' CHECK(environment IN ('local','ci','production','staging','unknown')),
    reporter_user_id  INTEGER REFERENCES users(id) ON DELETE SET NULL,
    reporter_agent    TEXT    NOT NULL DEFAULT '' CHECK(length(reporter_agent) <= 120),
    reporter_model    TEXT    NOT NULL DEFAULT '' CHECK(length(reporter_model) <= 120),
    reporter_effort   TEXT    NOT NULL DEFAULT '' CHECK(length(reporter_effort) <= 20),
    source_session_id INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
    source_issue_id   INTEGER REFERENCES issues(id) ON DELETE SET NULL,
    source_pr_id      INTEGER REFERENCES pull_requests(id) ON DELETE SET NULL,
    session_id        INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
    session_issue_id  INTEGER REFERENCES issues(id) ON DELETE SET NULL,
    evidence_excerpt  TEXT    NOT NULL DEFAULT '' CHECK(length(evidence_excerpt) <= 1500),
    safety_verdict    TEXT    NOT NULL DEFAULT 'pending' CHECK(safety_verdict IN ('pending','clear','hold','released')),
    safety_flags      TEXT    NOT NULL DEFAULT '[]',
    safety_hash       TEXT    NOT NULL DEFAULT ''
);

CREATE INDEX idx_bug_report_sightings_report_seen
    ON bug_report_sightings(report_id, seen_at, id);

CREATE INDEX idx_bug_report_sightings_cooldown
    ON bug_report_sightings(report_id, reporter_user_id, source_session_id, seen_at DESC);

CREATE INDEX idx_bug_report_sightings_pending_safety
    ON bug_report_sightings(safety_verdict, id)
    WHERE safety_verdict = 'pending';

-- Structural file/symbol anchors (max 10 per report, validated with plainNameRE).
CREATE TABLE bug_report_paths (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    report_id  INTEGER NOT NULL REFERENCES bug_reports(id) ON DELETE CASCADE,
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    repo       TEXT    NOT NULL DEFAULT '' CHECK(length(repo) <= 200),
    path       TEXT    NOT NULL CHECK(length(path) BETWEEN 1 AND 200),
    symbol     TEXT    NOT NULL DEFAULT '' CHECK(length(symbol) <= 200),
    UNIQUE(report_id, repo, path, symbol)
);

CREATE INDEX idx_bug_report_paths_lookup
    ON bug_report_paths(project_id, repo, path);

CREATE INDEX idx_bug_report_paths_report
    ON bug_report_paths(report_id);
