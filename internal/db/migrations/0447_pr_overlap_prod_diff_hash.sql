-- Record the SHA-256 of all non-test, non-noise production file diffs on
-- pr_overlaps so test-only or lockfile babysit commits do not re-trigger an
-- identical keep_separate LLM assessment while any production code change
-- immediately re-assesses.
ALTER TABLE pr_overlaps ADD COLUMN prod_diff_hash TEXT NOT NULL DEFAULT '';
