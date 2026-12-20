-- Record the agent session that opened a pull request via Waypoint (WP-2519),
-- matching session_id on issues, pages, comments and work_log (0179_row_session.sql).
-- Unlike pr_claims (an expiring advisory lease), this durably identifies the
-- opening session even after pr_claims expires or a webhook updates pull_requests.agent.
ALTER TABLE pull_requests ADD COLUMN session_id INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL;
CREATE INDEX pull_requests_session ON pull_requests(session_id) WHERE session_id IS NOT NULL;
