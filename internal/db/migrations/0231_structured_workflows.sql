-- WP-2076: Adaptive, blind structured multi-stage workflows, per-project &
-- per-repo strategy configuration with CAS versioning, evidence-based decision
-- and outcome tracking, and per-issue stage execution with Reflexion ledger.

CREATE TABLE structured_configs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	repo TEXT NOT NULL DEFAULT '',
	config_json TEXT NOT NULL DEFAULT '{}',
	version INTEGER NOT NULL DEFAULT 1,
	updated_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	UNIQUE(project_id, repo)
);

CREATE INDEX idx_structured_configs_project ON structured_configs(project_id);

CREATE TABLE structured_decisions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	issue_id INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
	repo TEXT NOT NULL DEFAULT '',
	strategy TEXT NOT NULL,
	risk_score REAL NOT NULL DEFAULT 0,
	signals_json TEXT NOT NULL DEFAULT '{}',
	reasons_json TEXT NOT NULL DEFAULT '[]',
	override_by TEXT NOT NULL DEFAULT '',
	outcome TEXT NOT NULL DEFAULT '',
	review_rounds INTEGER NOT NULL DEFAULT 0,
	findings_total INTEGER NOT NULL DEFAULT 0,
	decided_at INTEGER NOT NULL,
	completed_at INTEGER
);

CREATE INDEX idx_sd_project_decided ON structured_decisions(project_id, decided_at DESC);
CREATE INDEX idx_sd_issue_decided ON structured_decisions(issue_id, decided_at DESC);

CREATE TABLE structured_stage_runs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	issue_id INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
	decision_id INTEGER REFERENCES structured_decisions(id) ON DELETE SET NULL,
	repo TEXT NOT NULL DEFAULT '',
	stage_index INTEGER NOT NULL,
	stage_id TEXT NOT NULL,
	stage_name TEXT NOT NULL,
	state TEXT NOT NULL,
	fresh_session INTEGER NOT NULL DEFAULT 1,
	blind INTEGER NOT NULL DEFAULT 1,
	allow_red_tests INTEGER NOT NULL DEFAULT 0,
	non_diff_review INTEGER NOT NULL DEFAULT 0,
	from_workflow INTEGER NOT NULL DEFAULT 0,
	stage_agent TEXT NOT NULL DEFAULT '',
	review_enabled INTEGER NOT NULL DEFAULT 1,
	first_review_model TEXT NOT NULL DEFAULT '',
	followup_review_model TEXT NOT NULL DEFAULT '',
	done_condition TEXT NOT NULL DEFAULT '',
	instructions TEXT NOT NULL DEFAULT '',
	review_round INTEGER NOT NULL DEFAULT 0,
	max_rounds INTEGER NOT NULL DEFAULT 3,
	audit_id INTEGER REFERENCES code_audits(id) ON DELETE SET NULL,
	session_id INTEGER REFERENCES agent_sessions(id) ON DELETE SET NULL,
	branch TEXT NOT NULL DEFAULT '',
	worktree TEXT NOT NULL DEFAULT '',
	artifact_ref TEXT NOT NULL DEFAULT '',
	last_summary TEXT NOT NULL DEFAULT '',
	reflexion_json TEXT NOT NULL DEFAULT '[]',
	started_at INTEGER,
	finished_at INTEGER,
	updated_at INTEGER NOT NULL
);

CREATE UNIQUE INDEX idx_ssr_active_stage
	ON structured_stage_runs(issue_id, stage_index)
	WHERE state IN ('pending', 'working', 'reviewing', 'revising');
CREATE INDEX idx_ssr_issue_idx ON structured_stage_runs(issue_id, stage_index);
CREATE INDEX idx_ssr_audit ON structured_stage_runs(audit_id) WHERE audit_id IS NOT NULL;
CREATE INDEX idx_ssr_active_state ON structured_stage_runs(state)
	WHERE state IN ('working', 'reviewing', 'revising');

-- Explicit stage handoff marker on autopilot_steps so fresh-session stage
-- retries never collide with ordinary Start-in-session / /wp next retries (WP-2076).
ALTER TABLE autopilot_steps ADD COLUMN stage_run_id INTEGER REFERENCES structured_stage_runs(id) ON DELETE SET NULL;
