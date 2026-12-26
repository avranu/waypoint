-- Bound PR overlap reconciliation deferrals and Stage-1/pre-push hold durations (WP-2730).
ALTER TABLE pr_overlaps ADD COLUMN stage_started_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pr_overlaps ADD COLUMN defer_count INTEGER NOT NULL DEFAULT 0;

UPDATE pr_overlaps SET stage_started_at = updated_at WHERE stage_started_at = 0;
