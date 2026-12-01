-- WP-2066 / WP-2068 / WP-2069: record judge_model and diff_type on helper runs
-- and quality check runs so tiered-model and diff-gated check efficacy can be
-- measured per (check, model, judge_model, diff_type).

ALTER TABLE audit_helper_runs ADD COLUMN judge_model TEXT NOT NULL DEFAULT '';
ALTER TABLE audit_helper_runs ADD COLUMN diff_type TEXT NOT NULL DEFAULT '';

ALTER TABLE quality_check_runs ADD COLUMN judge_model TEXT NOT NULL DEFAULT '';
ALTER TABLE quality_check_runs ADD COLUMN diff_type TEXT NOT NULL DEFAULT '';
