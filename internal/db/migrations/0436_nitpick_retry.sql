-- Set while a merged pull request's nitpick sweep still owes a comment the
-- safety screen failed to read; a scheduled job retries it (WP-2710).
ALTER TABLE pull_requests ADD COLUMN nitpicks_retry_at INTEGER;
