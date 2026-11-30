-- WP-2077: Unified sparse 3-tier quality pipeline configuration (user opt-in
-- defaults -> project overrides -> per-repo overrides with CAS versioning) and
-- server-derived check efficacy telemetry.

CREATE TABLE user_pipeline_defaults (
	user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	expanded_checks INTEGER NOT NULL DEFAULT 0,
	overrides_json TEXT NOT NULL DEFAULT '{}',
	version INTEGER NOT NULL DEFAULT 1,
	updated_at INTEGER NOT NULL
);

CREATE TABLE quality_pipelines (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	repo TEXT NOT NULL DEFAULT '',
	overrides_json TEXT NOT NULL DEFAULT '{}',
	version INTEGER NOT NULL DEFAULT 1,
	updated_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	UNIQUE(project_id, repo)
);

CREATE INDEX idx_quality_pipelines_project ON quality_pipelines(project_id);

CREATE TABLE quality_check_runs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	repo TEXT NOT NULL DEFAULT '',
	issue_id INTEGER REFERENCES issues(id) ON DELETE SET NULL,
	audit_id INTEGER REFERENCES code_audits(id) ON DELETE SET NULL,
	helper_run_id INTEGER REFERENCES audit_helper_runs(id) ON DELETE SET NULL,
	phase TEXT NOT NULL,
	category TEXT NOT NULL,
	check_name TEXT NOT NULL,
	model TEXT NOT NULL DEFAULT '',
	verdict TEXT NOT NULL,
	findings_count INTEGER NOT NULL DEFAULT 0,
	confirmed_count INTEGER NOT NULL DEFAULT 0,
	fixed_count INTEGER NOT NULL DEFAULT 0,
	rejected_count INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL DEFAULT 0,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	summary TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);

CREATE INDEX idx_qcr_project_created ON quality_check_runs(project_id, created_at DESC);
CREATE INDEX idx_qcr_audit ON quality_check_runs(audit_id);
CREATE INDEX idx_qcr_issue ON quality_check_runs(issue_id);
CREATE UNIQUE INDEX idx_qcr_helper_run ON quality_check_runs(helper_run_id) WHERE helper_run_id IS NOT NULL;

ALTER TABLE audit_helper_runs ADD COLUMN model TEXT NOT NULL DEFAULT '';
