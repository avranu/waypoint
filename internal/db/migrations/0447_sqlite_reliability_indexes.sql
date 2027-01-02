-- Covering/partial indexes for SQLite writer & reader hotspots observed under
-- multi-agent load (EnsureCLISessionWithContext, ExpireRequests, mergedInto,
-- and branchVerifierAudits).

CREATE INDEX IF NOT EXISTS agent_sessions_active_nonclaude
    ON agent_sessions(user_id, last_seen_at)
    WHERE cli != 'claude' AND ended_at IS NULL AND state NOT IN ('idle', 'ended') AND runner_job IS NULL;

CREATE INDEX IF NOT EXISTS agent_sessions_header_created
    ON agent_sessions(user_id, started_at)
    WHERE via_header = 1 AND cli != 'claude';

CREATE INDEX IF NOT EXISTS requests_open_expirable
    ON requests(session_id, id)
    WHERE state = 'open';

CREATE INDEX IF NOT EXISTS pull_requests_merged_base_ref
    ON pull_requests(forge_id, repo COLLATE NOCASE, base_ref)
    WHERE state = 'merged';

CREATE INDEX IF NOT EXISTS code_audits_branch_verifier
    ON code_audits(forge_id, repo COLLATE NOCASE, base, id)
    WHERE pr_id IS NULL AND status = 'done' AND purpose = '';
