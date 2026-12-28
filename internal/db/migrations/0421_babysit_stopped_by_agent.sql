-- Record whether a stopped babysit was stopped by an agent so agents can
-- always stop churning or broken babysitters without silently waiving open
-- review comments on merge readiness (WP-2987).
ALTER TABLE babysits ADD COLUMN stopped_by_agent INTEGER NOT NULL DEFAULT 0;
