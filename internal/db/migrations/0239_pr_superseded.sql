-- WP-2157: Record when a pull request has been superseded by replacement PRs so
-- it stays disarmed, stops babysitting, pauses bots, and cannot merge.
ALTER TABLE pull_requests ADD COLUMN superseded_at INTEGER;
ALTER TABLE pull_requests ADD COLUMN superseded_by TEXT NOT NULL DEFAULT '';
ALTER TABLE pull_requests ADD COLUMN superseded_note TEXT NOT NULL DEFAULT '';
