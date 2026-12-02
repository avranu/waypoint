-- waypoint:no-foreign-keys
-- Taskless pre-PR adversarial review rounds (WP-2158): branch-only wp ship
-- calls with no named or held task run the same pre-PR review lifecycle.
-- Make issue_id nullable on work_log, review_triage, review_stakes,
-- review_again_decisions, and review_ship_holds, and store project_id on
-- work_log, review_again_decisions, and review_ship_holds so project-scoped
-- queries, events, and stats include taskless rounds.

CREATE TABLE work_log_new (
    id          INTEGER PRIMARY KEY,
    issue_id    INTEGER REFERENCES issues(id) ON DELETE CASCADE,
    project_id  INTEGER REFERENCES projects(id) ON DELETE CASCADE,
    kind        TEXT    NOT NULL,
    state       TEXT    NOT NULL DEFAULT '',
    tag         TEXT    NOT NULL DEFAULT '',
    session_id  INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
    run_id      INTEGER REFERENCES agent_runs(id) ON DELETE SET NULL,
    user_id     INTEGER REFERENCES users(id) ON DELETE SET NULL,
    agent       TEXT    NOT NULL DEFAULT '',
    prompt      TEXT    NOT NULL DEFAULT '',
    body        TEXT    NOT NULL DEFAULT '',
    reason      TEXT    NOT NULL DEFAULT '',
    found       INTEGER,
    fixed       INTEGER,
    rejected    INTEGER,
    items       TEXT    NOT NULL DEFAULT '[]',
    heads       TEXT    NOT NULL DEFAULT '{}',
    read_state  TEXT    NOT NULL DEFAULT '',
    read_by     TEXT    NOT NULL DEFAULT '',
    read_tries  INTEGER NOT NULL DEFAULT 0,
    read_at     INTEGER,
    started_at  INTEGER,
    ended_at    INTEGER,
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL,
    audit_id    INTEGER REFERENCES code_audits(id) ON DELETE SET NULL,
    audit_at    INTEGER,
    audit_note  TEXT    NOT NULL DEFAULT '',
    before_pr   TEXT    NOT NULL DEFAULT '',
    audit_alt   TEXT    NOT NULL DEFAULT ''
);
INSERT INTO work_log_new (id, issue_id, project_id, kind, state, tag, session_id, run_id, user_id, agent, prompt, body, reason,
    found, fixed, rejected, items, heads, read_state, read_by, read_tries, read_at, started_at, ended_at, created_at, updated_at,
    audit_id, audit_at, audit_note, before_pr, audit_alt)
SELECT w.id, w.issue_id, (SELECT i.project_id FROM issues i WHERE i.id = w.issue_id), w.kind, w.state, w.tag, w.session_id, w.run_id, w.user_id, w.agent, w.prompt, w.body, w.reason,
    w.found, w.fixed, w.rejected, w.items, w.heads, w.read_state, w.read_by, w.read_tries, w.read_at, w.started_at, w.ended_at, w.created_at, w.updated_at,
    w.audit_id, w.audit_at, w.audit_note, w.before_pr, w.audit_alt
FROM work_log w;
DROP TABLE work_log;
ALTER TABLE work_log_new RENAME TO work_log;
CREATE INDEX work_log_issue ON work_log(issue_id, created_at);
CREATE INDEX work_log_project ON work_log(project_id, created_at);
CREATE INDEX work_log_session ON work_log(session_id, issue_id) WHERE kind = 'review';
CREATE INDEX work_log_live ON work_log(state) WHERE kind = 'review' AND state IN ('pending', 'running');
CREATE INDEX work_log_unread ON work_log(read_state, read_at) WHERE read_state = 'pending';
CREATE INDEX work_log_audit ON work_log(audit_id) WHERE audit_id IS NOT NULL;

CREATE TABLE review_triage_new (
    id         INTEGER PRIMARY KEY,
    round_id   INTEGER REFERENCES work_log(id) ON DELETE SET NULL,
    issue_id   INTEGER REFERENCES issues(id) ON DELETE CASCADE,
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    repo       TEXT    NOT NULL DEFAULT '',
    head       TEXT    NOT NULL DEFAULT '',
    base       TEXT    NOT NULL DEFAULT '',
    rule       TEXT    NOT NULL,
    would_skip INTEGER NOT NULL DEFAULT 0,
    action     TEXT    NOT NULL,
    why        TEXT    NOT NULL DEFAULT '',
    version    TEXT    NOT NULL DEFAULT '',
    features   TEXT    NOT NULL DEFAULT '{}',
    created_at INTEGER NOT NULL
);
INSERT INTO review_triage_new (id, round_id, issue_id, project_id, repo, head, base, rule, would_skip, action, why, version, features, created_at)
SELECT id, round_id, issue_id, project_id, repo, head, base, rule, would_skip, action, why, version, features, created_at
FROM review_triage;
DROP TABLE review_triage;
ALTER TABLE review_triage_new RENAME TO review_triage;
CREATE INDEX review_triage_project ON review_triage(project_id, created_at);
CREATE INDEX review_triage_round ON review_triage(round_id);
CREATE INDEX review_triage_issue ON review_triage(issue_id);

CREATE TABLE review_stakes_new (
    round_id   INTEGER PRIMARY KEY REFERENCES work_log(id) ON DELETE CASCADE,
    issue_id   INTEGER REFERENCES issues(id) ON DELETE CASCADE,
    rule       TEXT    NOT NULL,
    tier       TEXT    NOT NULL,
    why        TEXT    NOT NULL DEFAULT '',
    bar        TEXT    NOT NULL DEFAULT '',
    source     TEXT    NOT NULL DEFAULT 'rule',
    created_at INTEGER NOT NULL
);
INSERT INTO review_stakes_new (round_id, issue_id, rule, tier, why, bar, source, created_at)
SELECT round_id, issue_id, rule, tier, why, bar, source, created_at
FROM review_stakes;
DROP TABLE review_stakes;
ALTER TABLE review_stakes_new RENAME TO review_stakes;
CREATE INDEX review_stakes_issue ON review_stakes(issue_id, round_id);

CREATE TABLE review_again_decisions_new (
    id            INTEGER PRIMARY KEY,
    round_id      INTEGER NOT NULL REFERENCES work_log(id) ON DELETE CASCADE,
    issue_id      INTEGER REFERENCES issues(id) ON DELETE CASCADE,
    project_id    INTEGER REFERENCES projects(id) ON DELETE CASCADE,
    audit_id      INTEGER REFERENCES code_audits(id) ON DELETE SET NULL,
    findings      INTEGER NOT NULL DEFAULT 0,
    fixed         INTEGER NOT NULL DEFAULT 0,
    rejected      INTEGER NOT NULL DEFAULT 0,
    left_open     INTEGER NOT NULL DEFAULT 0,
    issues_score  INTEGER NOT NULL DEFAULT 0,
    fixes_score   INTEGER NOT NULL DEFAULT 0,
    probs         TEXT    NOT NULL DEFAULT '{}',
    model         TEXT    NOT NULL DEFAULT '',
    arm           TEXT    NOT NULL,
    next_round_id INTEGER REFERENCES work_log(id) ON DELETE SET NULL,
    created_at    INTEGER NOT NULL,
    round_index   INTEGER NOT NULL DEFAULT 1,
    tier          TEXT    NOT NULL DEFAULT '',
    worst         REAL    NOT NULL DEFAULT 0,
    worst_all     REAL    NOT NULL DEFAULT 0,
    fixes_mean    REAL    NOT NULL DEFAULT 0,
    novel         INTEGER NOT NULL DEFAULT 0,
    repeats       INTEGER NOT NULL DEFAULT 0,
    yield_p       REAL    NOT NULL DEFAULT -1,
    signals       INTEGER NOT NULL DEFAULT 0,
    checked       INTEGER NOT NULL DEFAULT -1,
    unchecked     INTEGER NOT NULL DEFAULT 0,
    labels        INTEGER NOT NULL DEFAULT 0,
    samples       INTEGER NOT NULL DEFAULT 0,
    spread        TEXT    NOT NULL DEFAULT '{}',
    filed         INTEGER NOT NULL DEFAULT 0,
    need          INTEGER NOT NULL DEFAULT 0,
    weight        INTEGER NOT NULL DEFAULT 0,
    serious       INTEGER NOT NULL DEFAULT 0
);
INSERT INTO review_again_decisions_new (id, round_id, issue_id, project_id, audit_id, findings, fixed, rejected, left_open, issues_score, fixes_score,
    probs, model, arm, next_round_id, created_at, round_index, tier, worst, worst_all, fixes_mean, novel, repeats, yield_p,
    signals, checked, unchecked, labels, samples, spread, filed, need, weight, serious)
SELECT d.id, d.round_id, d.issue_id, (SELECT i.project_id FROM issues i WHERE i.id = d.issue_id), d.audit_id, d.findings, d.fixed, d.rejected, d.left_open, d.issues_score, d.fixes_score,
    d.probs, d.model, d.arm, d.next_round_id, d.created_at, d.round_index, d.tier, d.worst, d.worst_all, d.fixes_mean, d.novel, d.repeats, d.yield_p,
    d.signals, d.checked, d.unchecked, d.labels, d.samples, d.spread, d.filed, d.need, d.weight, d.serious
FROM review_again_decisions d;
DROP TABLE review_again_decisions;
ALTER TABLE review_again_decisions_new RENAME TO review_again_decisions;
CREATE UNIQUE INDEX review_again_round ON review_again_decisions(round_id);
CREATE INDEX review_again_at ON review_again_decisions(created_at);
CREATE INDEX review_again_project ON review_again_decisions(project_id, created_at);

CREATE TABLE review_ship_holds_new (
    id         INTEGER PRIMARY KEY,
    issue_id   INTEGER REFERENCES issues(id) ON DELETE CASCADE,
    project_id INTEGER REFERENCES projects(id) ON DELETE CASCADE,
    audit_id   INTEGER NOT NULL DEFAULT 0,
    round_id   INTEGER NOT NULL DEFAULT 0,
    check_name TEXT    NOT NULL,
    findings   INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);
INSERT INTO review_ship_holds_new (id, issue_id, project_id, audit_id, round_id, check_name, findings, created_at)
SELECT h.id, h.issue_id, (SELECT i.project_id FROM issues i WHERE i.id = h.issue_id), h.audit_id, h.round_id, h.check_name, h.findings, h.created_at
FROM review_ship_holds h;
DROP TABLE review_ship_holds;
ALTER TABLE review_ship_holds_new RENAME TO review_ship_holds;
CREATE INDEX review_ship_holds_issue ON review_ship_holds(issue_id, created_at);
CREATE INDEX review_ship_holds_project ON review_ship_holds(project_id, created_at);
