-- WP-2717: Automated safety screening history, outcome/cross-check scoring,
-- and OpenLLMs POST /v1/feedback loop for extract/safety.

-- Persist the gateway X-Request-ID on latest screen rows so feedback and
-- diagnostics can trace every chat safety call back to OpenLLMs.
-- Note: request_safety.request_id is already the FK to requests(id), so the
-- gateway X-Request-ID column is named llm_request_id on request_safety.
-- Also persist input_hash on goal_drift_flags so drift outcome scoring matches
-- the exact screened PR revision instead of guessing by timestamp (WP-2717).
ALTER TABLE request_safety ADD COLUMN llm_request_id TEXT NOT NULL DEFAULT '';
ALTER TABLE task_safety ADD COLUMN request_id TEXT NOT NULL DEFAULT '';
ALTER TABLE safety_drill_cases ADD COLUMN request_id TEXT NOT NULL DEFAULT '';
ALTER TABLE goal_drift_flags ADD COLUMN input_hash TEXT NOT NULL DEFAULT '';

-- One-time upgrade of existing default task_safety gateway rows from 'free' to
-- 'extract/safety' with a 'free' fallback when the gateway declares routes,
-- leaving admin-customized chains untouched. Also record the migration sentinel
-- so a subsequent restart never overrides an admin who explicitly chooses 'free'.
UPDATE ai_tasks
SET model = 'extract/safety',
    fallbacks = CASE
        WHEN NOT json_valid(fallbacks) OR json_type(fallbacks) != 'array' OR json_array_length(fallbacks) = 0
            THEN json_array(json_object('provider_id', provider_id, 'model', 'free'))
        WHEN EXISTS (
            SELECT 1 FROM json_each(fallbacks)
            WHERE json_extract(value, '$.provider_id') = ai_tasks.provider_id
              AND json_extract(value, '$.model') = 'free'
              AND COALESCE(json_extract(value, '$.cli'), '') = ''
        ) THEN (
            SELECT json_group_array(json(value))
            FROM (
                SELECT value FROM json_each(ai_tasks.fallbacks)
                ORDER BY CAST(key AS INTEGER)
                LIMIT 10
            )
        )
        ELSE (
            SELECT json_group_array(json(val))
            FROM (
                SELECT json_object('provider_id', ai_tasks.provider_id, 'model', 'free') AS val, -1 AS ord
                UNION ALL
                SELECT value AS val, CAST(key AS INTEGER) AS ord
                FROM json_each(ai_tasks.fallbacks)
                ORDER BY ord
                LIMIT 10
            )
        )
    END
WHERE task = 'task_safety'
  AND model = 'free'
  AND provider_id = CAST((SELECT value FROM server_settings WHERE key = 'llm_gateway_provider') AS INTEGER)
  AND EXISTS (
      SELECT 1 FROM server_settings
      WHERE key = 'llm_gateway_extensions'
        AND (',' || value || ',') LIKE '%,routes,%'
  );

INSERT OR IGNORE INTO server_settings(key, value)
SELECT 'gateway_safety_purpose_migrated', '1'
FROM server_settings
WHERE key = 'llm_gateway_extensions'
  AND (',' || value || ',') LIKE '%,routes,%';

-- Append-only history of safety screens across issues, human requests, drills,
-- and goal drift checks. Stores decision-time snapshots (requests and issue
-- releases) and bounded-retry cross-family shadow check state.
CREATE TABLE safety_screen_history (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    subject_type       TEXT    NOT NULL,             -- issue, request, drill, drift
    subject_id         INTEGER NOT NULL DEFAULT 0,   -- issue_id, request_id, pr_id, drill_id, or 0 for probe
    subject_ref        TEXT    NOT NULL DEFAULT '',  -- e.g. WP-123, R-42, drill case name, repo#pr
    content_hash       TEXT    NOT NULL DEFAULT '',
    request_id         TEXT    NOT NULL DEFAULT '',  -- gateway X-Request-ID ('' when Jev/non-gateway)
    model              TEXT    NOT NULL DEFAULT '',
    verdict            TEXT    NOT NULL,             -- clear, hold, flagged
    flags              TEXT    NOT NULL DEFAULT '[]',
    rules              TEXT    NOT NULL DEFAULT '[]',
    reason             TEXT    NOT NULL DEFAULT '',
    created_at         INTEGER NOT NULL,
    decision_state     TEXT    NOT NULL DEFAULT '',  -- request decision-time state or issue 'released' snapshot
    decided_at         INTEGER,
    xcheck_status      TEXT    NOT NULL DEFAULT '',  -- '', done, skipped
    xcheck_result      TEXT    NOT NULL DEFAULT '',  -- none, tautology, overflagged, missed_risk
    xcheck_model       TEXT    NOT NULL DEFAULT '',
    xcheck_note        TEXT    NOT NULL DEFAULT '',
    xcheck_at          INTEGER,
    xcheck_attempts    INTEGER NOT NULL DEFAULT 0,
    xcheck_next_try_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_safety_screen_history_subject ON safety_screen_history(subject_type, subject_id, id DESC);
CREATE INDEX idx_safety_screen_history_request_id ON safety_screen_history(request_id) WHERE request_id != '';
CREATE INDEX idx_safety_screen_history_xcheck ON safety_screen_history(xcheck_status, xcheck_next_try_at, subject_type, created_at) WHERE request_id != '';
CREATE INDEX idx_safety_screen_history_created ON safety_screen_history(created_at);

-- Queued and reported OpenLLMs POST /v1/feedback records for extract/safety.
-- Higher-precedence evidence (drill > deterministic > lifecycle > cross_check)
-- supersedes lower-precedence verdicts and clears reported_at so OpenLLMs
-- receives the updated verdict.
CREATE TABLE safety_feedback (
    request_id      TEXT    PRIMARY KEY,
    history_id      INTEGER REFERENCES safety_screen_history(id) ON DELETE SET NULL,
    subject_type    TEXT    NOT NULL,
    asked_at        INTEGER NOT NULL,
    verified        INTEGER NOT NULL,
    false_positives INTEGER NOT NULL,
    source          TEXT    NOT NULL, -- drill, deterministic, lifecycle, cross_check
    detail          TEXT    NOT NULL DEFAULT '',
    reported_at     INTEGER,
    tries           INTEGER NOT NULL DEFAULT 0,
    next_try_at     INTEGER NOT NULL DEFAULT 0,
    error           TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX idx_safety_feedback_due ON safety_feedback(reported_at, next_try_at, asked_at);
