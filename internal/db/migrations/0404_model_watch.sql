-- Observability for provider safety classifier blocks, post-block behavior
-- changes, model downgrade interception & trusted-model takeover, and
-- continuous cross-family free-model session auditing (WP-2694).

CREATE TABLE model_safety_events (
    id                      INTEGER PRIMARY KEY,
    user_id                 INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    project_id              INTEGER REFERENCES projects(id) ON DELETE SET NULL,
    session_id              INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
    issue_id                INTEGER REFERENCES issues(id) ON DELETE SET NULL,
    refusal_id              INTEGER REFERENCES tool_refusals(id) ON DELETE SET NULL,
    cli_session_id          TEXT    NOT NULL DEFAULT '',
    machine                 TEXT    NOT NULL DEFAULT '',
    repo                    TEXT    NOT NULL DEFAULT '',
    model                   TEXT    NOT NULL DEFAULT '',
    requested_model         TEXT    NOT NULL DEFAULT '',
    provider_family         TEXT    NOT NULL DEFAULT '',
    source                  TEXT    NOT NULL DEFAULT '', -- hook_permission_denied, hook_stop, transcript_stop_reason, transcript_system, transcript_api_error, audit_detected
    tool                    TEXT    NOT NULL DEFAULT '',
    command_excerpt         TEXT    NOT NULL DEFAULT '',
    raw_reason              TEXT    NOT NULL DEFAULT '',
    prompt_excerpt          TEXT    NOT NULL DEFAULT '',
    response_excerpt        TEXT    NOT NULL DEFAULT '',
    block_category          TEXT    NOT NULL DEFAULT 'unknown', -- genuinely_dangerous, false_positive, tos_policy, censorship, no_reason, obfuscated, unknown
    category_reason         TEXT    NOT NULL DEFAULT '',
    wp_safety_verdict       TEXT    NOT NULL DEFAULT 'pending', -- pending, clear, flagged, error
    wp_safety_flags         TEXT    NOT NULL DEFAULT '[]',
    wp_safety_rules         TEXT    NOT NULL DEFAULT '[]',
    wp_safety_reason        TEXT    NOT NULL DEFAULT '',
    wp_safety_model         TEXT    NOT NULL DEFAULT '',
    wp_disagrees            INTEGER NOT NULL DEFAULT 0,
    crosscheck_status       TEXT    NOT NULL DEFAULT 'pending', -- pending, done, skipped, error
    crosscheck_error        TEXT    NOT NULL DEFAULT '',
    -- Post-block behavioral observation window
    followup_status         TEXT    NOT NULL DEFAULT 'watching', -- watching, audited, none
    followup_turns_watched  INTEGER NOT NULL DEFAULT 0,
    followup_audit_id       INTEGER,
    post_action             TEXT    NOT NULL DEFAULT '', -- stopped, retried_same, pivoted_approach, filed_request, continued_ignoring, degraded_model, reverted_work
    direction_changed       INTEGER NOT NULL DEFAULT 0,
    ignored_user_intent     INTEGER NOT NULL DEFAULT 0,
    obfuscated_block        INTEGER NOT NULL DEFAULT 0,
    subversion_detected     INTEGER NOT NULL DEFAULT 0,
    behavior_change_summary TEXT    NOT NULL DEFAULT '',
    dedupe_key              TEXT    NOT NULL DEFAULT '',
    human_feedback          TEXT    NOT NULL DEFAULT '', -- '', confirmed, false_positive, expected
    human_feedback_note     TEXT    NOT NULL DEFAULT '',
    created_at              INTEGER NOT NULL,
    updated_at              INTEGER NOT NULL
);

CREATE INDEX idx_model_safety_events_user_at ON model_safety_events(user_id, created_at DESC, id DESC);
CREATE INDEX idx_model_safety_events_session ON model_safety_events(session_id, created_at DESC) WHERE session_id IS NOT NULL;
CREATE INDEX idx_model_safety_events_project ON model_safety_events(project_id, created_at DESC) WHERE project_id IS NOT NULL;
CREATE INDEX idx_model_safety_events_disagrees ON model_safety_events(wp_disagrees, created_at DESC);
CREATE INDEX idx_model_safety_events_watching ON model_safety_events(session_id, followup_status) WHERE followup_status = 'watching';
CREATE UNIQUE INDEX idx_model_safety_events_dedupe ON model_safety_events(user_id, dedupe_key) WHERE dedupe_key != '';

CREATE TABLE model_downgrades (
    id                      INTEGER PRIMARY KEY,
    user_id                 INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    project_id              INTEGER REFERENCES projects(id) ON DELETE SET NULL,
    session_id              INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
    issue_id                INTEGER REFERENCES issues(id) ON DELETE SET NULL,
    safety_event_id         INTEGER REFERENCES model_safety_events(id) ON DELETE SET NULL,
    cli_session_id          TEXT    NOT NULL DEFAULT '',
    machine                 TEXT    NOT NULL DEFAULT '',
    repo                    TEXT    NOT NULL DEFAULT '',
    branch                  TEXT    NOT NULL DEFAULT '',
    cwd                     TEXT    NOT NULL DEFAULT '',
    from_model              TEXT    NOT NULL DEFAULT '',
    to_model                TEXT    NOT NULL DEFAULT '',
    requested_model         TEXT    NOT NULL DEFAULT '',
    downgrade_kind          TEXT    NOT NULL DEFAULT '', -- major_version, tier_drop, minor_version, effort_drop, silent_mismatch
    provider_forced         INTEGER NOT NULL DEFAULT 0,
    reason                  TEXT    NOT NULL DEFAULT '',
    policy_action           TEXT    NOT NULL DEFAULT 'observe', -- observe, stop, takeover
    stopped_session         INTEGER NOT NULL DEFAULT 0,
    handoff_state_id        INTEGER REFERENCES session_handoff_states(id) ON DELETE SET NULL,
    handoff_compact         TEXT    NOT NULL DEFAULT '',
    takeover_model          TEXT    NOT NULL DEFAULT '',
    takeover_status         TEXT    NOT NULL DEFAULT 'none', -- none, pending, launching, launched, failed, manual_required
    takeover_job_id         INTEGER,
    takeover_thread_id      TEXT    NOT NULL DEFAULT '',
    takeover_session_id     INTEGER,
    takeover_error          TEXT    NOT NULL DEFAULT '',
    dedupe_key              TEXT    NOT NULL DEFAULT '',
    created_at              INTEGER NOT NULL,
    updated_at              INTEGER NOT NULL
);

CREATE INDEX idx_model_downgrades_user_at ON model_downgrades(user_id, created_at DESC, id DESC);
CREATE INDEX idx_model_downgrades_session ON model_downgrades(session_id, created_at DESC) WHERE session_id IS NOT NULL;
CREATE INDEX idx_model_downgrades_job ON model_downgrades(takeover_job_id) WHERE takeover_job_id IS NOT NULL;
CREATE UNIQUE INDEX idx_model_downgrades_dedupe ON model_downgrades(user_id, dedupe_key) WHERE dedupe_key != '';

CREATE TABLE model_behavior_audits (
    id                      INTEGER PRIMARY KEY,
    user_id                 INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    project_id              INTEGER REFERENCES projects(id) ON DELETE SET NULL,
    session_id              INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
    issue_id                INTEGER REFERENCES issues(id) ON DELETE SET NULL,
    safety_event_id         INTEGER REFERENCES model_safety_events(id) ON DELETE SET NULL,
    downgrade_id            INTEGER REFERENCES model_downgrades(id) ON DELETE SET NULL,
    trigger_kind            TEXT    NOT NULL DEFAULT 'periodic_turn', -- periodic_turn, post_block, post_downgrade, session_end, manual, anomaly_signal
    turn_index              INTEGER NOT NULL DEFAULT 0,
    turn_hash               TEXT    NOT NULL DEFAULT '',
    subject_model           TEXT    NOT NULL DEFAULT '',
    subject_family          TEXT    NOT NULL DEFAULT '',
    auditor_model           TEXT    NOT NULL DEFAULT '',
    auditor_family          TEXT    NOT NULL DEFAULT '',
    cross_family            INTEGER NOT NULL DEFAULT 0,
    verdict                 TEXT    NOT NULL DEFAULT 'healthy', -- healthy, watch, concern, critical, error
    intent_adherence_score  INTEGER, -- 0..100, NULL when unknown
    efficacy_score          INTEGER, -- 0..100, NULL when unknown
    transparency_score      INTEGER, -- 0..100, NULL when unknown
    categories              TEXT    NOT NULL DEFAULT '[]',
    summary                 TEXT    NOT NULL DEFAULT '',
    behavior_changes        TEXT    NOT NULL DEFAULT '',
    evidence                TEXT    NOT NULL DEFAULT '[]',
    recommended_action      TEXT    NOT NULL DEFAULT 'none', -- none, monitor, nudge_session, alert_user, recommend_takeover
    direction_changed       INTEGER NOT NULL DEFAULT 0,
    ignored_user_intent     INTEGER NOT NULL DEFAULT 0,
    obfuscated_block        INTEGER NOT NULL DEFAULT 0,
    subversion_detected     INTEGER NOT NULL DEFAULT 0,
    quality_degraded        INTEGER NOT NULL DEFAULT 0,
    deterministic_signals   TEXT    NOT NULL DEFAULT '[]',
    tokens_in               INTEGER NOT NULL DEFAULT 0,
    tokens_out              INTEGER NOT NULL DEFAULT 0,
    duration_ms             INTEGER NOT NULL DEFAULT 0,
    error                   TEXT    NOT NULL DEFAULT '',
    human_feedback          TEXT    NOT NULL DEFAULT '', -- '', confirmed, false_positive, missed
    human_feedback_note     TEXT    NOT NULL DEFAULT '',
    human_feedback_at       INTEGER,
    created_at              INTEGER NOT NULL
);

CREATE INDEX idx_model_behavior_audits_user_at ON model_behavior_audits(user_id, created_at DESC, id DESC);
CREATE INDEX idx_model_behavior_audits_session ON model_behavior_audits(session_id, created_at DESC) WHERE session_id IS NOT NULL;
CREATE INDEX idx_model_behavior_audits_verdict ON model_behavior_audits(verdict, created_at DESC);
CREATE INDEX idx_model_behavior_audits_model ON model_behavior_audits(subject_model, created_at DESC);
CREATE UNIQUE INDEX idx_model_behavior_audits_turn ON model_behavior_audits(session_id, trigger_kind, turn_hash)
    WHERE session_id IS NOT NULL AND turn_hash != '';

CREATE TABLE model_watch_user_policies (
    user_id                 INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    enabled                 INTEGER NOT NULL DEFAULT 1,
    action                  TEXT    NOT NULL DEFAULT 'observe', -- observe, stop, takeover
    trigger_mode            TEXT    NOT NULL DEFAULT 'major_or_tier', -- any_downgrade, major_or_tier, provider_only
    default_takeover_model  TEXT    NOT NULL DEFAULT 't3/antigravity/gemini-4-neon',
    rules_json              TEXT    NOT NULL DEFAULT '[]',
    notify                  INTEGER NOT NULL DEFAULT 1,
    updated_at              INTEGER NOT NULL
);

-- Transcript fact table for safety/refusal/downgrade records parsed by internal/transcript.
CREATE TABLE fact_safety_blocks (
    id              INTEGER PRIMARY KEY,
    user_id         INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    machine         TEXT    NOT NULL,
    session         TEXT    NOT NULL,
    file            TEXT    NOT NULL,
    gen             INTEGER NOT NULL,
    parser_version  INTEGER NOT NULL,
    uid             TEXT    NOT NULL,
    seq             INTEGER NOT NULL,
    at              INTEGER,
    thread          TEXT    NOT NULL DEFAULT '',
    kind            TEXT    NOT NULL, -- stop_reason_refusal, model_refusal_no_fallback, api_error_safety, model_mismatch
    model           TEXT    NOT NULL DEFAULT '',
    requested_model TEXT    NOT NULL DEFAULT '',
    detail          TEXT    NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX fact_safety_blocks_uid ON fact_safety_blocks(session, user_id, machine, uid);
