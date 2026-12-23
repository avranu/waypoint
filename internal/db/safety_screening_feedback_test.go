package db

import (
	"context"
	"path/filepath"
	"testing"
)

// TestSafetyScreeningFeedbackMigration verifies 0402_safety_screening_feedback.sql:
//   - creates safety_screen_history and safety_feedback tables and adds request_id columns
//   - upgrades legacy default task_safety gateway rows from 'free' to 'extract/safety'
//     when the gateway declares routes
//   - leaves admin-customized task_safety models and non-routes gateways untouched.
func TestSafetyScreeningFeedbackMigration(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// Verify new columns and tables exist on a freshly migrated DB.
	for _, q := range []string{
		`SELECT llm_request_id FROM request_safety LIMIT 1`,
		`SELECT request_id FROM task_safety LIMIT 1`,
		`SELECT request_id FROM safety_drill_cases LIMIT 1`,
		`SELECT id, subject_type, subject_id, subject_ref, content_hash, request_id, model, verdict, flags, rules, reason, created_at, decision_state, decided_at, xcheck_status, xcheck_result, xcheck_model, xcheck_note, xcheck_at FROM safety_screen_history LIMIT 1`,
		`SELECT request_id, history_id, subject_type, asked_at, verified, false_positives, source, detail, reported_at, tries, next_try_at, error FROM safety_feedback LIMIT 1`,
	} {
		rows, err := d.R.QueryContext(ctx, q)
		if err != nil {
			t.Fatalf("schema check %q failed: %v", q, err)
		}
		rows.Close()
	}

	// Simulate an existing site that still had task_safety pointing at the
	// gateway's 'free' route before 0402 ran, and re-run the UPDATE statement.
	if _, err := d.W.ExecContext(ctx, `INSERT INTO ai_providers(id, name, kind, base_url, api_key, created_at) VALUES (9, 'LLM gateway', 'openai', 'http://gw/v1', 'k', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.W.ExecContext(ctx, `INSERT INTO server_settings(key, value) VALUES ('llm_gateway_provider', '9'), ('llm_gateway_extensions', 'routes,routing,feedback')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.W.ExecContext(ctx, `INSERT INTO ai_tasks(task, provider_id, model, fallbacks) VALUES ('task_safety', 9, 'free', '[]') ON CONFLICT(task) DO UPDATE SET provider_id = 9, model = 'free'`); err != nil {
		t.Fatal(err)
	}

	upgradeSQL := `UPDATE ai_tasks
SET model = 'extract/safety'
WHERE task = 'task_safety'
  AND model = 'free'
  AND provider_id = CAST((SELECT value FROM server_settings WHERE key = 'llm_gateway_provider') AS INTEGER)
  AND EXISTS (
      SELECT 1 FROM server_settings
      WHERE key = 'llm_gateway_extensions'
        AND (',' || value || ',') LIKE '%,routes,%'
  )`
	if _, err := d.W.ExecContext(ctx, upgradeSQL); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := d.R.QueryRowContext(ctx, `SELECT model FROM ai_tasks WHERE task = 'task_safety'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "extract/safety" {
		t.Fatalf("upgraded task_safety model = %q, want extract/safety", got)
	}

	// Admin-customized model must NOT be overwritten.
	if _, err := d.W.ExecContext(ctx, `UPDATE ai_tasks SET model = 'custom/my-model' WHERE task = 'task_safety'`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.W.ExecContext(ctx, upgradeSQL); err != nil {
		t.Fatal(err)
	}
	if err := d.R.QueryRowContext(ctx, `SELECT model FROM ai_tasks WHERE task = 'task_safety'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "custom/my-model" {
		t.Fatalf("custom task_safety model = %q, want custom/my-model", got)
	}

	// Gateway without routes extension must NOT upgrade 'free'.
	if _, err := d.W.ExecContext(ctx, `UPDATE ai_tasks SET model = 'free' WHERE task = 'task_safety'`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.W.ExecContext(ctx, `UPDATE server_settings SET value = 'routing,feedback' WHERE key = 'llm_gateway_extensions'`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.W.ExecContext(ctx, upgradeSQL); err != nil {
		t.Fatal(err)
	}
	if err := d.R.QueryRowContext(ctx, `SELECT model FROM ai_tasks WHERE task = 'task_safety'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "free" {
		t.Fatalf("no-routes task_safety model = %q, want free", got)
	}
}
