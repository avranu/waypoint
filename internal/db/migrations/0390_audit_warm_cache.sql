-- Persist warm-cache session lease metadata on finished code_audits for
-- warm-cache affinity vs. cold-cache cross-family rotation, and record whether
-- the caller passed an explicit model list (WP-2573, WP-ADR178).

ALTER TABLE code_audits ADD COLUMN warm_session TEXT NOT NULL DEFAULT '';
ALTER TABLE code_audits ADD COLUMN warm_until INTEGER NOT NULL DEFAULT 0;
ALTER TABLE code_audits ADD COLUMN explicit_models INTEGER NOT NULL DEFAULT 0;

CREATE INDEX idx_code_audits_pr_warm ON code_audits(pr_id, status, finished_at DESC) WHERE pr_id IS NOT NULL;
