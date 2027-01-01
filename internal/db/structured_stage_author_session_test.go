package db

import (
	"context"
	"database/sql"
	"testing"
)

func TestStructuredStageAuthorSessionMigration(t *testing.T) {
	ctx := context.Background()
	const mig = "0423_structured_stage_author_session.sql"
	w, body := migrateBefore(ctx, t, mig)

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := w.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'robin', 'r@example.com', 0, 0)`)
	exec(`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'WP', 'Waypoint', 0, 0)`)
	exec(`INSERT INTO statuses(id, project_id, name, category) VALUES (1, 1, 'In Progress', 'in_progress')`)
	exec(`INSERT INTO issues(id, project_id, number, title, created_at, updated_at, status_id, rank) VALUES (1, 1, 1, 'T', 0, 0, 1, 'a')`)
	exec(`INSERT INTO agent_sessions(id, user_id, cli_id, machine, state, started_at, last_seen_at) VALUES (10, 1, 'cli-10', 'box', 'active', 1, 1)`)
	exec(`INSERT INTO agent_sessions(id, user_id, cli_id, machine, state, started_at, last_seen_at) VALUES (20, 1, 'cli-20', 'box', 'active', 1, 1)`)

	// Seed rows in working, reviewing, revising, failed, and done states.
	exec(`INSERT INTO structured_stage_runs(id, project_id, issue_id, stage_index, stage_id, stage_name, state, session_id, updated_at)
		VALUES (1, 1, 1, 0, 's0', 'S0', 'working', 10, 1)`)
	exec(`INSERT INTO structured_stage_runs(id, project_id, issue_id, stage_index, stage_id, stage_name, state, session_id, updated_at)
		VALUES (2, 1, 1, 1, 's1', 'S1', 'reviewing', 10, 1)`)
	exec(`INSERT INTO structured_stage_runs(id, project_id, issue_id, stage_index, stage_id, stage_name, state, session_id, updated_at)
		VALUES (3, 1, 1, 2, 's2', 'S2', 'revising', 10, 1)`)
	exec(`INSERT INTO structured_stage_runs(id, project_id, issue_id, stage_index, stage_id, stage_name, state, session_id, updated_at)
		VALUES (4, 1, 1, 3, 's3', 'S3', 'failed', 20, 1)`)
	exec(`INSERT INTO structured_stage_runs(id, project_id, issue_id, stage_index, stage_id, stage_name, state, session_id, updated_at)
		VALUES (5, 1, 1, 4, 's4', 'S4', 'done', 20, 1)`)

	if err := apply(ctx, w, mig, body); err != nil {
		t.Fatalf("apply %s: %v", mig, err)
	}

	want := map[int64]sql.NullInt64{
		1: {},
		2: {Int64: 10, Valid: true},
		3: {},
		4: {Int64: 20, Valid: true},
		5: {},
	}
	for id, exp := range want {
		var got sql.NullInt64
		if err := w.QueryRowContext(ctx, `SELECT author_session_id FROM structured_stage_runs WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatalf("read row %d: %v", id, err)
		}
		if got != exp {
			t.Errorf("row %d author_session_id = %+v, want %+v", id, got, exp)
		}
	}

	// Deleting a referenced session clears author_session_id via ON DELETE SET NULL.
	exec(`DELETE FROM agent_sessions WHERE id = 20`)
	var afterDel sql.NullInt64
	if err := w.QueryRowContext(ctx, `SELECT author_session_id FROM structured_stage_runs WHERE id = 4`).Scan(&afterDel); err != nil {
		t.Fatalf("read row 4 after delete: %v", err)
	}
	if afterDel.Valid {
		t.Errorf("row 4 author_session_id after session delete = %d, want NULL", afterDel.Int64)
	}
}
