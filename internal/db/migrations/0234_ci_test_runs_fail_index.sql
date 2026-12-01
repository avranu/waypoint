-- Partial index over failing test runs by time (ciTestsFlakySQL): lets the
-- flaky-test query locate only the small set of test_ids that failed in the
-- window before joining ci_test_runs via ci_test_runs_test_at, instead of
-- aggregating every passing run across all tests.
CREATE INDEX IF NOT EXISTS ci_test_runs_fail_at
    ON ci_test_runs(at, test_id) WHERE outcome = 'fail';
