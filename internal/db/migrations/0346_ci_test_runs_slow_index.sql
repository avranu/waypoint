-- Partial covering index for GET /api/v1/ci/tests slow-test aggregation so
-- 14d-30d queries read (test_id, at, ms) directly from the index instead of
-- doing random table lookups across millions of ci_test_runs rows (WP-2516).
CREATE INDEX IF NOT EXISTS ci_test_runs_slow_pass
    ON ci_test_runs(test_id, at, ms) WHERE tier = '' AND outcome = 'pass';
