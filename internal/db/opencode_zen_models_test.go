package db

import (
	"context"
	"path/filepath"
	"testing"
)

// 0299 moves saved choices of OpenCode Zen's models to OpenLLMs (WP-2473),
// and leaves alone what only looks like one: a prompt, the server's own AI
// provider, another CLI's model and a model already behind OpenLLMs.
func TestOpencodeZenModelsMigration(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.W.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'robin', 'j@example.com', 0, 0)`)
	exec(`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'WP', 'Waypoint', 0, 0)`)
	exec(`INSERT INTO statuses(id, project_id, name, category) VALUES (1, 1, 'To Do', 'todo')`)
	exec(`INSERT INTO issues(id, project_id, number, title, created_at, updated_at, status_id, rank) VALUES (1, 1, 1, 'T', 0, 0, 1, 'a')`)

	cases := []struct{ name, insert, read, in, want string }{
		{
			"a rule's chains",
			`INSERT INTO automations(id, project_id, name, rule, created_at, updated_at) VALUES (1, NULL, 'a', ?, 0, 0)`,
			`SELECT rule FROM automations WHERE id = 1`,
			`{"z":1.50,"actions":[{"type":"agent","prompt":"try opencode/beam-free <now>","agents":[{"cli":"claude","model":"sonnet"},{"cli":"opencode","model":"opencode/muse-spark-1.3-contributor-free"},{"cli":"opencode"},{"cli":"opencode","model":"openllms/grok"},{"cli":"opencode","model":"openrouter/a/b"}]},{"type":"pr.review","models":[{"provider_id":3,"model":"opencode/big-pickle"},{"model":"big-pickle","cli":"opencode"}],"verify_models":[{"cli":"opencode","model":"OpenCode/x"}]}]}`,
			`{"z":1.50,"actions":[{"type":"agent","prompt":"try opencode/beam-free <now>","agents":[{"cli":"claude","model":"sonnet"},{"cli":"opencode","model":"openllms/free"},{"cli":"opencode"},{"cli":"opencode","model":"openllms/grok"},{"cli":"opencode","model":"openrouter/a/b"}]},{"type":"pr.review","models":[{"provider_id":3,"model":"opencode/big-pickle"},{"model":"openllms/free","cli":"opencode"}],"verify_models":[{"cli":"opencode","model":"openllms/free"}]}]}`,
		},
		{
			"a rule without one, as it was written",
			`INSERT INTO automations(id, project_id, name, rule, created_at, updated_at) VALUES (2, NULL, 'b', ?, 0, 0)`,
			`SELECT rule FROM automations WHERE id = 2`,
			`{ "actions": [ {"cli": "cursor", "model": "grok-4.7-high"} ] }`,
			`{ "actions": [ {"cli": "cursor", "model": "grok-4.7-high"} ] }`,
		},
		{
			"a rule that isn't JSON",
			`INSERT INTO automations(id, project_id, name, rule, created_at, updated_at) VALUES (3, NULL, 'c', ?, 0, 0)`,
			`SELECT rule FROM automations WHERE id = 3`,
			`not json`, `not json`,
		},
		{
			"the audit chain",
			`INSERT OR REPLACE INTO server_settings(key, value) VALUES ('audit_models', ?)`,
			`SELECT value FROM server_settings WHERE key = 'audit_models'`,
			`{"models":["cursor/grok-4.7-high","opencode/beam-free","opencode/opencode/x","opencode/openllms/grok"]}`,
			`{"models":["cursor/grok-4.7-high","opencode/openllms/free","opencode/openllms/free","opencode/openllms/grok"]}`,
		},
		{
			"another setting",
			`INSERT OR REPLACE INTO server_settings(key, value) VALUES ('other', ?)`,
			`SELECT value FROM server_settings WHERE key = 'other'`,
			`{"models":["opencode/beam-free"]}`, `{"models":["opencode/beam-free"]}`,
		},
		{
			"an objective's judges",
			`INSERT INTO objectives(issue_id, judge_models, round_started_at, created_at, updated_at) VALUES (1, ?, 0, 0, 0)`,
			`SELECT judge_models FROM objectives WHERE issue_id = 1`,
			`["claude/sonnet","opencode/beam-free"]`, `["claude/sonnet","opencode/openllms/free"]`,
		},
		{
			"autopilot's reviewer",
			`INSERT INTO autopilot_settings(user_id, limits, updated_at) VALUES (1, ?, 0)`,
			`SELECT limits FROM autopilot_settings WHERE user_id = 1`,
			`{"review_text":"opencode/beam-free","review_model":"opencode/opencode/beam-free"}`,
			`{"review_text":"opencode/beam-free","review_model":"opencode/openllms/free"}`,
		},
		{
			"a person's family targets",
			`INSERT INTO user_pipeline_defaults(user_id, overrides_json, updated_at) VALUES (1, ?, 0)`,
			`SELECT overrides_json FROM user_pipeline_defaults WHERE user_id = 1`,
			`{"multi_model":{"family_targets":{"deepseek":"opencode/deepseek-v4.1-flash-free","gpt":null,"grok":"cursor/grok-4.7-high"}}}`,
			`{"multi_model":{"family_targets":{"deepseek":"opencode/openllms/free","gpt":null,"grok":"cursor/grok-4.7-high"}}}`,
		},
		{
			"a project's family targets",
			`INSERT INTO quality_pipelines(project_id, overrides_json, created_at, updated_at) VALUES (1, ?, 0, 0)`,
			`SELECT overrides_json FROM quality_pipelines WHERE project_id = 1`,
			`{"multi_model":{"family_targets":{"deepseek":"opencode/opencode/deepseek-v4.1-flash-free"}}}`,
			`{"multi_model":{"family_targets":{"deepseek":"opencode/openllms/free"}}}`,
		},
		{
			"a workflow's steps",
			`INSERT INTO workflows(id, name, steps, created_at) VALUES (90, 'w', ?, 0)`,
			`SELECT steps FROM workflows WHERE id = 90`,
			`[{"name":"a","instructions":"opencode/beam-free","first_review_model":"opencode/beam-free"},{"name":"b","followup_review_model":"opencode/opencode/y"}]`,
			`[{"name":"a","instructions":"opencode/beam-free","first_review_model":"opencode/openllms/free"},{"name":"b","followup_review_model":"opencode/openllms/free"}]`,
		},
		{
			"a structured workflow's stages",
			`INSERT INTO structured_configs(project_id, config_json, created_at, updated_at) VALUES (1, ?, 0, 0)`,
			`SELECT config_json FROM structured_configs WHERE project_id = 1`,
			`{"stages":[{"id":"s","first_review_model":"opencode/beam-free","followup_review_model":"gateway/audit"}]}`,
			`{"stages":[{"id":"s","first_review_model":"opencode/openllms/free","followup_review_model":"gateway/audit"}]}`,
		},
		{
			"a stage under way",
			`INSERT INTO structured_stage_runs(project_id, issue_id, stage_index, stage_id, stage_name, state, first_review_model, followup_review_model, updated_at) VALUES (1, 1, 0, 's', 'S', 'working', ?, 'claude/sonnet', 0)`,
			`SELECT first_review_model || ' ' || followup_review_model FROM structured_stage_runs WHERE stage_id = 's'`,
			`opencode/beam-free`, `opencode/openllms/free claude/sonnet`,
		},
		{
			"a finished stage",
			`INSERT INTO structured_stage_runs(project_id, issue_id, stage_index, stage_id, stage_name, state, first_review_model, followup_review_model, updated_at) VALUES (1, 1, 1, 'd', 'D', 'done', ?, 'opencode/beam-free', 0)`,
			`SELECT first_review_model || ' ' || followup_review_model FROM structured_stage_runs WHERE stage_id = 'd'`,
			`opencode/beam-free`, `opencode/beam-free opencode/beam-free`,
		},
	}
	for _, c := range cases {
		exec(c.insert, c.in)
	}
	body, err := migrations.ReadFile("migrations/0324_opencode_zen_models.sql")
	if err != nil {
		t.Fatal(err)
	}
	exec(string(body))
	for _, c := range cases {
		var got string
		if err := d.W.QueryRowContext(ctx, c.read).Scan(&got); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s = %s\nwant %s", c.name, got, c.want)
		}
	}
}
