-- WP-2520: failed checks captured before a merge-line candidate rerun
-- (candRerun), so a passing rerun files the flake via fileFlake, plus an
-- index on ci_heads(sha) so CIHistory looks up auxiliary rerun/fail-fast
-- evidence only for SHAs in the queried ci_runs window.
ALTER TABLE queue_stacks ADD COLUMN flake_rerun TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS ci_heads_sha ON ci_heads(sha);
