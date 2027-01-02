-- Set while a merged pull request's nitpick sweep still owes a comment the
-- safety screen failed to read; a scheduled job retries it with bounded
-- exponential backoff (WP-2710, audit 7658.4).
ALTER TABLE pull_requests ADD COLUMN nitpicks_retry_at INTEGER;
ALTER TABLE pull_requests ADD COLUMN nitpicks_retry_attempts INTEGER NOT NULL DEFAULT 0;
