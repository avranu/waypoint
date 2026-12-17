package db

import (
	"context"
	"database/sql"
	"testing"
)

func TestHumanPromptDelegationWakeupMigration(t *testing.T) {
	ctx := context.Background()
	w, body := migrateBefore(ctx, t, "0340_human_prompt_delegation_wakeup.sql")

	const (
		genuinePrompt = "Please run adversarial reviews and file an ADR."
		bogusWakeup   = `Delegated task node:delegated-task:command%3Amcp%3A123 (Haiku fanout: verify ADR assumptions) in child thread thread:delegated-task:command%3Amcp%3A123 [completed]. Use task_status to read the result.`
	)

	for _, q := range []string{
		`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'jess', 'jess@example.com', 0, 0)`,
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'WP', 'Waypoint', 0, 0)`,
		`INSERT INTO statuses(id, project_id, name, category) VALUES (1, 1, 'To Do', 'todo')`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, started_at, last_seen_at) VALUES
			(10, 1, 'box', 'sess-good', 0, 0),
			(11, 1, 'box', 'sess-bad', 0, 0)`,
		`INSERT INTO session_human_prompts(id, session_id, user_id, token_id, hook_key, harness, body, body_sha256, truncated, original_len, origin, created_at) VALUES
			(1, 10, 1, 0, 'k1', 'antigravity', '` + genuinePrompt + `', 'sha-good', 0, 47, 'interactive_hook', 100),
			(2, 11, 1, 0, 'k2', 'antigravity', '` + bogusWakeup + `', 'sha-bad', 0, 210, 'interactive_hook', 200)`,
		`UPDATE agent_sessions SET active_human_prompt_id = 1 WHERE id = 10`,
		`UPDATE agent_sessions SET active_human_prompt_id = 2 WHERE id = 11`,
		`INSERT INTO issues(id, project_id, number, title, created_at, updated_at, status_id, rank, human_prompt_id) VALUES
			(1, 1, 1, 'Good issue', 0, 0, 1, 'a', 1),
			(2, 1, 2, 'Bad issue', 0, 0, 1, 'b', 2)`,
		`INSERT INTO comments(id, issue_id, body, created_at, updated_at, human_prompt_id) VALUES
			(1, 1, 'Good comment', 0, 0, 1),
			(2, 2, 'Bad comment', 0, 0, 2)`,
		`INSERT INTO design_notes(id, project_id, kind, title, body, created_at, updated_at, human_prompt_id) VALUES
			(1, 1, 'decision', 'Good ADR', 'body', 0, 0, 1),
			(2, 1, 'decision', 'Bad ADR', 'body', 0, 0, 2)`,
		`INSERT INTO design_revisions(id, note_id, kind, title, body, state, created_at, human_prompt_id) VALUES
			(1, 1, 'edit', 'Good ADR', 'body', 'approved', 0, 1),
			(2, 2, 'edit', 'Bad ADR', 'body', 'pending', 0, 2)`,
		`INSERT INTO pages(id, project_id, owner_id, title, body, created_at, updated_at, human_prompt_id) VALUES
			(1, 1, 1, 'Good page', 'body', 0, 0, 1),
			(2, 1, 1, 'Bad page', 'body', 0, 0, 2)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	if err := apply(ctx, w, "0340_human_prompt_delegation_wakeup.sql", body); err != nil {
		t.Fatalf("apply 0333: %v", err)
	}

	// Verify agent_sessions.delegation_human_prompt_id column exists.
	var deleg sql.NullInt64
	if err := w.QueryRowContext(ctx, `SELECT delegation_human_prompt_id FROM agent_sessions WHERE id = 10`).Scan(&deleg); err != nil {
		t.Fatalf("delegation_human_prompt_id column missing: %v", err)
	}

	checkNull := func(table, col string, id int64, wantValid bool, wantVal int64) {
		t.Helper()
		var got sql.NullInt64
		if err := w.QueryRowContext(ctx, `SELECT `+col+` FROM `+table+` WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatalf("%s.%s id=%d: %v", table, col, id, err)
		}
		if got.Valid != wantValid || (wantValid && got.Int64 != wantVal) {
			t.Errorf("%s.%s id=%d = %v, want valid=%v val=%d", table, col, id, got, wantValid, wantVal)
		}
	}

	// Good links untouched; bogus links cleared to NULL.
	checkNull("agent_sessions", "active_human_prompt_id", 10, true, 1)
	checkNull("agent_sessions", "active_human_prompt_id", 11, false, 0)
	checkNull("issues", "human_prompt_id", 1, true, 1)
	checkNull("issues", "human_prompt_id", 2, false, 0)
	checkNull("comments", "human_prompt_id", 1, true, 1)
	checkNull("comments", "human_prompt_id", 2, false, 0)
	checkNull("design_notes", "human_prompt_id", 1, true, 1)
	checkNull("design_notes", "human_prompt_id", 2, false, 0)
	checkNull("design_revisions", "human_prompt_id", 1, true, 1)
	checkNull("design_revisions", "human_prompt_id", 2, false, 0)
	checkNull("pages", "human_prompt_id", 1, true, 1)
	checkNull("pages", "human_prompt_id", 2, false, 0)

	// Immutability preserved: both rows remain in session_human_prompts.
	var count int
	if err := w.QueryRowContext(ctx, `SELECT count(*) FROM session_human_prompts`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("session_human_prompts count = %d (err=%v), want 2", count, err)
	}
}
