-- WP-2520: failed checks captured before a merge-line candidate rerun
-- (candRerun), so a passing rerun files the flake via fileFlake.
ALTER TABLE queue_stacks ADD COLUMN flake_rerun TEXT NOT NULL DEFAULT '';
