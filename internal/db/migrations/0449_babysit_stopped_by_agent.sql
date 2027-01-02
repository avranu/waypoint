-- Record whether a stopped babysit was stopped by an agent so agents can
-- always stop churning or broken babysitters without silently waiving open
-- review comments on merge readiness, and track PR-close review requests so
-- human decisions ("Close pull request" / "Keep pull request open") execute
-- automatically and persist per PR head (WP-2987).
ALTER TABLE babysits ADD COLUMN stopped_by_agent INTEGER NOT NULL DEFAULT 0;

CREATE TABLE pr_close_requests (
    request_id INTEGER PRIMARY KEY REFERENCES requests(id) ON DELETE CASCADE,
    pr_id INTEGER NOT NULL REFERENCES pull_requests(id) ON DELETE CASCADE,
    head_sha TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    decision TEXT NOT NULL DEFAULT '',
    decided_at INTEGER
);
CREATE INDEX pr_close_requests_pr ON pr_close_requests(pr_id, request_id DESC);
