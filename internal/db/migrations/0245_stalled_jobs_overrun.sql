-- Expected runtime and overrun tracking on stalled background jobs (WP-1158).
-- Runners using policy v3 report the command's historical expected duration and
-- elapsed run time (excluding slot queue wait when holding a test slot), and mark
-- jobs that far exceed their expected runtime even when child processes burn low
-- CPU or exchange pipe/heartbeat I/O.
ALTER TABLE stalled_jobs ADD COLUMN expected_secs INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stalled_jobs ADD COLUMN elapsed_secs  INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stalled_jobs ADD COLUMN overrun       INTEGER NOT NULL DEFAULT 0;
