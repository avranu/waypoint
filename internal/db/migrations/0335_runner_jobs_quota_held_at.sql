-- When a queued automated Claude job was last seen held by Claude quota, in
-- unix milliseconds (WP-2460). Its day in the queue counts from then, so a
-- job isn't expired as one no runner took the moment its hold clears.
ALTER TABLE runner_jobs ADD COLUMN quota_held_at INTEGER;
