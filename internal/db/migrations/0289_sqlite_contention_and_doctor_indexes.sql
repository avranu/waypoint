-- SQLite write contention reductions, append-only runner log chunks, and
-- indexes for hot writes, FK cascades, prunes, CI doctor, and stranded branch
-- rescue (WP-2377).

-- Append-only chunks for streaming runner job logs. Avoids rewriting up to
-- 1 MB in runner_job_logs and up to 4 MB runner_jobs rows on every 1s append.
CREATE TABLE IF NOT EXISTS runner_job_log_chunks (
    job_id INTEGER NOT NULL REFERENCES runner_jobs(id) ON DELETE CASCADE,
    offset INTEGER NOT NULL,
    text   TEXT    NOT NULL,
    PRIMARY KEY (job_id, offset)
);

-- Indexes for hot writes, FK cascades, and prunes.
CREATE INDEX IF NOT EXISTS babysits_job
    ON babysits(job_id) WHERE job_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS code_audits_job
    ON code_audits(job_id) WHERE job_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS runner_jobs_prune
    ON runner_jobs(finished_at) WHERE state NOT IN ('queued', 'running') AND finished_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS ci_coverage_files_updated
    ON ci_coverage(updated_at) WHERE files IS NOT NULL;
CREATE INDEX IF NOT EXISTS ci_job_packages_prune
    ON ci_job_packages(at);
CREATE INDEX IF NOT EXISTS usage_chunks_user_time
    ON usage_chunks(user_id, created_at);
CREATE INDEX IF NOT EXISTS otlp_seen_user_time
    ON otlp_seen(user_id, created_at);
CREATE INDEX IF NOT EXISTS usage_hours_otlp
    ON usage_hours(user_id, session) WHERE via = 'otlp';
CREATE INDEX IF NOT EXISTS tool_hours_otlp
    ON tool_hours(user_id, session) WHERE via = 'otlp';
CREATE INDEX IF NOT EXISTS permission_events_otlp
    ON permission_events(user_id, session) WHERE via = 'otlp';
CREATE INDEX IF NOT EXISTS ci_job_usage_unnamed
    ON ci_job_usage(forge_id, started_at) WHERE repo = '' OR status = '';

-- Indexes for CI doctor (#9982: doctorStrandedAudits, timeLimitFindings,
-- ciLimitsOf) and RescueStrandedBranches.
CREATE INDEX IF NOT EXISTS agent_sessions_live_repo_branch
    ON agent_sessions(repo COLLATE NOCASE, branch) WHERE ended_at IS NULL;
CREATE INDEX IF NOT EXISTS agent_sessions_live_issue
    ON agent_sessions(issue_id) WHERE ended_at IS NULL AND issue_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS agent_runs_open_issue
    ON agent_runs(issue_id, session_id) WHERE ended_at IS NULL AND issue_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS session_messages_delivered
    ON session_messages(session_id, delivered_at) WHERE delivered_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS code_audits_done_no_pr_time
    ON code_audits(coalesce(finished_at, created_at), id)
    WHERE status = 'done' AND requeued_as IS NULL AND pr_id IS NULL;
CREATE INDEX IF NOT EXISTS code_audits_repo_ref
    ON code_audits(forge_id, repo COLLATE NOCASE, ref, id) WHERE target = 'branch';
CREATE INDEX IF NOT EXISTS pull_requests_forge_repo_head
    ON pull_requests(forge_id, repo COLLATE NOCASE, head_ref, id);
CREATE INDEX IF NOT EXISTS pull_requests_merged_time_base
    ON pull_requests(coalesce(merged_at, updated_at), forge_id, repo COLLATE NOCASE, base_ref)
    WHERE state = 'merged';
CREATE INDEX IF NOT EXISTS ci_checks_failed_updated
    ON ci_checks(updated_at) WHERE state = 'failed';
CREATE INDEX IF NOT EXISTS ci_jobs_repo_ended
    ON ci_jobs(forge_id, repo, ended_at);
