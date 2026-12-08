-- WP-2239: bounded server-side re-runs for armed, own-repo pull requests with
-- no active babysit (flake, runner-fault, cancelled). Capped per head; a new
-- head is a new row.
ALTER TABLE ci_heads ADD COLUMN armed_reruns INTEGER NOT NULL DEFAULT 0;
ALTER TABLE ci_heads ADD COLUMN armed_rerun_state TEXT NOT NULL DEFAULT '';
