-- Indexes for the hot queries measured in production (wp server metrics,
-- WP-1768): runner job polling, code_audits request_key lookups, CI test
-- reports and default-branch failure tracking, open PR head/base lookups,
-- stale request cleanup, and non-worktree session places.

-- Active running jobs per runner (cancelsFor, runnerBusyWith): avoids scanning
-- all historical finished jobs for a runner via runner_jobs_runner(runner_id, id).
CREATE INDEX IF NOT EXISTS runner_jobs_running_runner
    ON runner_jobs(runner_id, id) WHERE state = 'running';

-- Non-partial index on code_audits(request_key): code_audits_request is partial
-- (WHERE request_key != ''), so bound-parameter queries (`WHERE request_key = ?`
-- and `IN (...)`) could not use it and full-scanned code_audits rows with large
-- prompt/output columns (followUpGoing, againReport, review helpers).
CREATE INDEX IF NOT EXISTS code_audits_request_key
    ON code_audits(request_key);

-- Failing default-branch test runs by time (testMistakes): avoids scanning all
-- passing ci_test_runs rows in the window.
CREATE INDEX IF NOT EXISTS ci_test_runs_default_fail
    ON ci_test_runs(at, test_id) WHERE on_default = 1 AND outcome = 'fail';

-- Per-test runs by time (ciTestsOf, ciFailingOf): lets CI test reports seek
-- directly to (test_id, at >= ?) and covers the summary counts without heap
-- lookups across all repos.
CREATE INDEX IF NOT EXISTS ci_test_runs_test_at
    ON ci_test_runs(test_id, at, task_id);

-- Open/draft pull requests by head_sha and base_ref (PollCI liveHeadSQL,
-- nudgeMergeWaiters): tiny partial indexes over only open/draft rows.
CREATE INDEX IF NOT EXISTS pull_requests_open_head
    ON pull_requests(forge_id, repo COLLATE NOCASE, head_sha) WHERE state IN ('open', 'draft');
CREATE INDEX IF NOT EXISTS pull_requests_open_base_ref
    ON pull_requests(forge_id, repo COLLATE NOCASE, base_ref) WHERE state IN ('open', 'draft');

-- Open requests and merged PR head refs (closeStaleRequests).
CREATE INDEX IF NOT EXISTS requests_open_stale
    ON requests(kind, created_at) WHERE state = 'open';
CREATE INDEX IF NOT EXISTS pull_requests_merged_head_ref
    ON pull_requests(repo COLLATE NOCASE, head_ref, merged_at) WHERE state = 'merged' AND merged_at IS NOT NULL;

-- Non-worktree sessions with a working directory (sessionPlaces).
CREATE INDEX IF NOT EXISTS agent_sessions_nonworktree
    ON agent_sessions(user_id, last_seen_at) WHERE worktree = 0 AND cwd != '';
