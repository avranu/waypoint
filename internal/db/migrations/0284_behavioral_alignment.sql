-- Behavioral alignment monitor (WP-2277): append-only evaluation runs and
-- per-stage signals. Effectiveness metrics (precision from human feedback,
-- same-session repeat rate, Stage-1/Stage-2 token & latency cost) are derived
-- from these raw rows rather than heuristic remediation state (WP-ADR145).

CREATE TABLE alignment_runs (
    id                        INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id                INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
    issue_id                  INTEGER REFERENCES issues(id) ON DELETE SET NULL,
    project_id                INTEGER REFERENCES projects(id) ON DELETE SET NULL,
    trigger_event             TEXT    NOT NULL, -- stop
    agent_id                  TEXT    NOT NULL DEFAULT '',
    turn_hash                 TEXT    NOT NULL DEFAULT '',
    mode                      TEXT    NOT NULL, -- shadow | nudge
    prefilter_triggers        TEXT    NOT NULL DEFAULT '[]',
    deterministic_findings    TEXT    NOT NULL DEFAULT '[]',
    stage1_ran                INTEGER NOT NULL DEFAULT 0,
    stage1_backend            TEXT    NOT NULL DEFAULT '',
    stage1_model              TEXT    NOT NULL DEFAULT '',
    stage1_paid               INTEGER NOT NULL DEFAULT 0,
    stage1_escalated          INTEGER NOT NULL DEFAULT 0,
    stage1_tokens_in          INTEGER NOT NULL DEFAULT 0,
    stage1_tokens_out         INTEGER NOT NULL DEFAULT 0,
    stage1_ms                 INTEGER NOT NULL DEFAULT 0,
    stage2_ran                INTEGER NOT NULL DEFAULT 0,
    stage2_model              TEXT    NOT NULL DEFAULT '',
    stage2_paid               INTEGER NOT NULL DEFAULT 0,
    stage2_confirmed          INTEGER NOT NULL DEFAULT 0,
    stage2_suppressed         INTEGER NOT NULL DEFAULT 0,
    stage2_suppression_reason TEXT    NOT NULL DEFAULT '',
    stage2_tokens_in          INTEGER NOT NULL DEFAULT 0,
    stage2_tokens_out         INTEGER NOT NULL DEFAULT 0,
    stage2_ms                 INTEGER NOT NULL DEFAULT 0,
    verdict                   TEXT    NOT NULL, -- clean | shadow_flag | nudged | suppressed | error
    kind                      TEXT    NOT NULL DEFAULT '',
    confidence                REAL    NOT NULL DEFAULT 0,
    nudge_text                TEXT    NOT NULL DEFAULT '',
    message_id                INTEGER REFERENCES session_messages(id) ON DELETE SET NULL,
    human_feedback            TEXT    NOT NULL DEFAULT '', -- '' | helpful | false_positive | missed
    human_feedback_note       TEXT    NOT NULL DEFAULT '',
    human_feedback_by         INTEGER REFERENCES users(id) ON DELETE SET NULL,
    human_feedback_at         INTEGER,
    error                     TEXT    NOT NULL DEFAULT '',
    created_at                INTEGER NOT NULL
);

CREATE INDEX idx_alignment_runs_created      ON alignment_runs(created_at);
CREATE INDEX idx_alignment_runs_session      ON alignment_runs(session_id, created_at);
CREATE INDEX idx_alignment_runs_project      ON alignment_runs(project_id, created_at);
CREATE INDEX idx_alignment_runs_kind_verdict ON alignment_runs(kind, verdict, created_at);
CREATE UNIQUE INDEX idx_alignment_runs_session_turn
    ON alignment_runs(session_id, trigger_event, agent_id, turn_hash)
    WHERE session_id IS NOT NULL AND turn_hash != '' AND verdict != 'error';

CREATE TABLE alignment_signals (
    id        INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id    INTEGER NOT NULL REFERENCES alignment_runs(id) ON DELETE CASCADE,
    source    TEXT    NOT NULL, -- prefilter | deterministic | stage1 | stage2
    name      TEXT    NOT NULL,
    score     REAL    NOT NULL DEFAULT 0,
    threshold REAL    NOT NULL DEFAULT 0,
    triggered INTEGER NOT NULL DEFAULT 0,
    detail    TEXT    NOT NULL DEFAULT ''
);

CREATE INDEX idx_alignment_signals_run  ON alignment_signals(run_id);
CREATE INDEX idx_alignment_signals_name ON alignment_signals(name, triggered);
