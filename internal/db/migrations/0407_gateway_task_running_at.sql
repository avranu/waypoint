-- Track when a gateway task first entered 'running' so the server can bound
-- stalled running tasks independently of queue wait time (WP-2743).
-- Pre-migration rows stay at running_at=0 so unknown prior queue wait is never
-- conflated with running time (Audit #5851.1).
ALTER TABLE gateway_tasks ADD COLUMN running_at INTEGER NOT NULL DEFAULT 0;
