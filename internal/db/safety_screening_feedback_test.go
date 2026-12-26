package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
)

// TestSafetyScreeningFeedbackMigration verifies the actual
// 0403_safety_screening_feedback.sql migration file:
//   - creates safety_screen_history (with xcheck retry columns) and safety_feedback
//   - adds request_id columns and goal_drift_flags.input_hash
//   - upgrades legacy default task_safety gateway rows from 'free' to
//     'extract/safety' with a 'free' fallback (preserving existing fallbacks)
//     when the gateway declares routes, and records the one-time sentinel
//   - leaves admin-customized task_safety models and non-routes gateways untouched.
func TestSafetyScreeningFeedbackMigration(t *testing.T) {
	ctx := context.Background()

	t.Run("upgrades default free on routes gateway and sets sentinel", func(t *testing.T) {
		w, body := migrateBefore(ctx, t, "0403_safety_screening_feedback.sql")
		for _, q := range []string{
			`INSERT INTO ai_providers(id, name, kind, base_url, api_key, created_at) VALUES (2, 'Other', 'openai', 'http://other/v1', 'k', 1), (9, 'LLM gateway', 'openai', 'http://gw/v1', 'k', 1)`,
			`INSERT INTO server_settings(key, value) VALUES ('llm_gateway_provider', '9'), ('llm_gateway_extensions', 'routes,routing,feedback')`,
			`INSERT INTO ai_tasks(task, provider_id, model, fallbacks) VALUES ('task_safety', 9, 'free', '[{"provider_id":2,"model":"old-model"}]')`,
		} {
			if _, err := w.ExecContext(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		if err := apply(ctx, w, "0403_safety_screening_feedback.sql", body); err != nil {
			t.Fatal(err)
		}

		// Verify all new columns and tables exist.
		for _, q := range []string{
			`SELECT llm_request_id FROM request_safety LIMIT 1`,
			`SELECT request_id FROM task_safety LIMIT 1`,
			`SELECT request_id FROM safety_drill_cases LIMIT 1`,
			`SELECT input_hash FROM goal_drift_flags LIMIT 1`,
			`SELECT id, subject_type, subject_id, subject_ref, content_hash, request_id, model, verdict, flags, rules, reason, created_at, decision_state, decided_at, xcheck_status, xcheck_result, xcheck_model, xcheck_note, xcheck_at, xcheck_attempts, xcheck_next_try_at FROM safety_screen_history LIMIT 1`,
			`SELECT request_id, history_id, subject_type, asked_at, verified, false_positives, source, detail, reported_at, tries, next_try_at, error FROM safety_feedback LIMIT 1`,
		} {
			rows, err := w.QueryContext(ctx, q)
			if err != nil {
				t.Fatalf("schema check %q failed: %v", q, err)
			}
			rows.Close()
		}

		var gotModel, gotFB string
		if err := w.QueryRowContext(ctx, `SELECT model, fallbacks FROM ai_tasks WHERE task = 'task_safety'`).Scan(&gotModel, &gotFB); err != nil {
			t.Fatal(err)
		}
		if gotModel != "extract/safety" {
			t.Fatalf("upgraded task_safety model = %q, want extract/safety", gotModel)
		}
		var fbs []struct {
			ProviderID int64  `json:"provider_id"`
			Model      string `json:"model"`
		}
		if err := json.Unmarshal([]byte(gotFB), &fbs); err != nil {
			t.Fatalf("unmarshal fallbacks %q: %v", gotFB, err)
		}
		if len(fbs) != 2 || fbs[0].ProviderID != 9 || fbs[0].Model != "free" || fbs[1].ProviderID != 2 || fbs[1].Model != "old-model" {
			t.Fatalf("upgraded fallbacks = %+v, want [{9 free} {2 old-model}]", fbs)
		}

		var sentinel string
		if err := w.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = 'gateway_safety_purpose_migrated'`).Scan(&sentinel); err != nil || sentinel != "1" {
			t.Fatalf("gateway_safety_purpose_migrated = %q (%v), want 1", sentinel, err)
		}
	})

	t.Run("preserves admin-customized model on routes gateway", func(t *testing.T) {
		w, body := migrateBefore(ctx, t, "0403_safety_screening_feedback.sql")
		for _, q := range []string{
			`INSERT INTO ai_providers(id, name, kind, base_url, api_key, created_at) VALUES (9, 'LLM gateway', 'openai', 'http://gw/v1', 'k', 1)`,
			`INSERT INTO server_settings(key, value) VALUES ('llm_gateway_provider', '9'), ('llm_gateway_extensions', 'routes,routing,feedback')`,
			`INSERT INTO ai_tasks(task, provider_id, model, fallbacks) VALUES ('task_safety', 9, 'custom/my-model', '[]')`,
		} {
			if _, err := w.ExecContext(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		if err := apply(ctx, w, "0403_safety_screening_feedback.sql", body); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := w.QueryRowContext(ctx, `SELECT model FROM ai_tasks WHERE task = 'task_safety'`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != "custom/my-model" {
			t.Fatalf("custom task_safety model = %q, want custom/my-model", got)
		}
	})

	t.Run("prepends gateway free fallback even when another provider has a free fallback", func(t *testing.T) {
		w, body := migrateBefore(ctx, t, "0403_safety_screening_feedback.sql")
		for _, q := range []string{
			`INSERT INTO ai_providers(id, name, kind, base_url, api_key, created_at) VALUES (2, 'Other', 'openai', 'http://other/v1', 'k', 1), (9, 'LLM gateway', 'openai', 'http://gw/v1', 'k', 1)`,
			`INSERT INTO server_settings(key, value) VALUES ('llm_gateway_provider', '9'), ('llm_gateway_extensions', 'routes,routing,feedback')`,
			`INSERT INTO ai_tasks(task, provider_id, model, fallbacks) VALUES ('task_safety', 9, 'free', '[{"provider_id":2,"model":"free"}]')`,
		} {
			if _, err := w.ExecContext(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		if err := apply(ctx, w, "0403_safety_screening_feedback.sql", body); err != nil {
			t.Fatal(err)
		}
		var gotModel, gotFB string
		if err := w.QueryRowContext(ctx, `SELECT model, fallbacks FROM ai_tasks WHERE task = 'task_safety'`).Scan(&gotModel, &gotFB); err != nil {
			t.Fatal(err)
		}
		if gotModel != "extract/safety" {
			t.Fatalf("upgraded task_safety model = %q, want extract/safety", gotModel)
		}
		var fbs []struct {
			ProviderID int64  `json:"provider_id"`
			Model      string `json:"model"`
		}
		if err := json.Unmarshal([]byte(gotFB), &fbs); err != nil {
			t.Fatalf("unmarshal fallbacks %q: %v", gotFB, err)
		}
		if len(fbs) != 2 || fbs[0].ProviderID != 9 || fbs[0].Model != "free" || fbs[1].ProviderID != 2 || fbs[1].Model != "free" {
			t.Fatalf("upgraded fallbacks = %+v, want [{9 free} {2 free}]", fbs)
		}
	})

	t.Run("trims fallbacks to 10 when prepending gateway free to a full 10-fallback chain", func(t *testing.T) {
		w, body := migrateBefore(ctx, t, "0403_safety_screening_feedback.sql")
		tenFallbacks := `[` +
			`{"provider_id":2,"model":"m0"},` +
			`{"provider_id":2,"model":"m1"},` +
			`{"provider_id":2,"model":"m2"},` +
			`{"provider_id":2,"model":"m3"},` +
			`{"provider_id":2,"model":"m4"},` +
			`{"provider_id":2,"model":"m5"},` +
			`{"provider_id":2,"model":"m6"},` +
			`{"provider_id":2,"model":"m7"},` +
			`{"provider_id":2,"model":"m8"},` +
			`{"provider_id":2,"model":"m9"}]`
		for _, q := range []string{
			`INSERT INTO ai_providers(id, name, kind, base_url, api_key, created_at) VALUES (2, 'Other', 'openai', 'http://other/v1', 'k', 1), (9, 'LLM gateway', 'openai', 'http://gw/v1', 'k', 1)`,
			`INSERT INTO server_settings(key, value) VALUES ('llm_gateway_provider', '9'), ('llm_gateway_extensions', 'routes,routing,feedback')`,
			`INSERT INTO ai_tasks(task, provider_id, model, fallbacks) VALUES ('task_safety', 9, 'free', '` + tenFallbacks + `')`,
		} {
			if _, err := w.ExecContext(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		if err := apply(ctx, w, "0403_safety_screening_feedback.sql", body); err != nil {
			t.Fatal(err)
		}
		var gotModel, gotFB string
		if err := w.QueryRowContext(ctx, `SELECT model, fallbacks FROM ai_tasks WHERE task = 'task_safety'`).Scan(&gotModel, &gotFB); err != nil {
			t.Fatal(err)
		}
		if gotModel != "extract/safety" {
			t.Fatalf("upgraded task_safety model = %q, want extract/safety", gotModel)
		}
		var fbs []struct {
			ProviderID int64  `json:"provider_id"`
			Model      string `json:"model"`
		}
		if err := json.Unmarshal([]byte(gotFB), &fbs); err != nil {
			t.Fatalf("unmarshal fallbacks %q: %v", gotFB, err)
		}
		if len(fbs) != 10 {
			t.Fatalf("upgraded fallbacks len = %d, want 10 (max SetAITask limit): %+v", len(fbs), fbs)
		}
		if fbs[0].ProviderID != 9 || fbs[0].Model != "free" || fbs[1].Model != "m0" || fbs[9].Model != "m8" {
			t.Fatalf("upgraded fallbacks order = %+v, want [{9 free} {2 m0} ... {2 m8}]", fbs)
		}
	})

	t.Run("leaves free untouched when gateway has no routes extension", func(t *testing.T) {
		w, body := migrateBefore(ctx, t, "0403_safety_screening_feedback.sql")
		for _, q := range []string{
			`INSERT INTO ai_providers(id, name, kind, base_url, api_key, created_at) VALUES (9, 'LLM gateway', 'openai', 'http://gw/v1', 'k', 1)`,
			`INSERT INTO server_settings(key, value) VALUES ('llm_gateway_provider', '9'), ('llm_gateway_extensions', 'routing,feedback')`,
			`INSERT INTO ai_tasks(task, provider_id, model, fallbacks) VALUES ('task_safety', 9, 'free', '[]')`,
		} {
			if _, err := w.ExecContext(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		if err := apply(ctx, w, "0403_safety_screening_feedback.sql", body); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := w.QueryRowContext(ctx, `SELECT model FROM ai_tasks WHERE task = 'task_safety'`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != "free" {
			t.Fatalf("no-routes task_safety model = %q, want free", got)
		}
		var sentinel string
		err := w.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = 'gateway_safety_purpose_migrated'`).Scan(&sentinel)
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("sentinel on non-routes gateway = %q (%v), want ErrNoRows", sentinel, err)
		}
	})
}
