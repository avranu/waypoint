-- Durable reactive incident trigger state for periodic admin reviews (WP-2568).
-- Tracks active operational stall fingerprints, cooldown/backoff streaks, and
-- recovery across server restarts so stall checks never loop on an unchanged
-- incident and cleanly re-arm after recovery.

CREATE TABLE periodic_review_incident_state (
    project_id         INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    active_fingerprint TEXT    NOT NULL DEFAULT '',
    active_since       INTEGER,
    last_triggered_at  INTEGER,
    last_triggered_fp  TEXT    NOT NULL DEFAULT '',
    trigger_streak     INTEGER NOT NULL DEFAULT 0,
    last_cleared_at    INTEGER,
    updated_at         INTEGER NOT NULL
);

-- Indexes for cheap 5-minute recent-audit outage probes (WP-2568).
CREATE INDEX idx_code_audits_created_status ON code_audits(created_at, status);
CREATE INDEX idx_code_audits_project_created ON code_audits(project_id, created_at);
