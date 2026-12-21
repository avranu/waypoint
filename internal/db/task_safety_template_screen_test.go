package db

import (
	"context"
	"testing"
)

// 0389 adds template_screen to task_safety without touching any existing rows,
// preserving existing human releases and pure-template stamps.
func TestMigration0389TaskSafetyTemplateScreen(t *testing.T) {
	ctx := context.Background()
	w, body := migrateBefore(ctx, t, "0398_task_safety_template_screen.sql")

	// Seed a project, status, user, and two issues with pre-migration
	// task_safety rows (one human-released, one pure template).
	if _, err := w.ExecContext(ctx, `INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'robin', 'robin@example.net', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExecContext(ctx, `INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'APP', 'App', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExecContext(ctx, `INSERT INTO statuses(id, project_id, name, category, position) VALUES (1, 1, 'To Do', 'todo', 0)`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{10, 11} {
		if _, err := w.ExecContext(ctx, `INSERT INTO issues(id, project_id, number, type, title, status_id, priority, rank, created_at, updated_at)
			VALUES (?, 1, ?, 'task', 't', 1, 3, 'a', 1, 1)`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.ExecContext(ctx, `INSERT INTO task_safety(issue_id, text_hash, verdict, released_by, released_at, created_at, updated_at)
		VALUES (10, 'oldhash123', 'released', 1, 50, 10, 50)`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExecContext(ctx, `INSERT INTO task_safety(issue_id, text_hash, verdict, template_hash, created_at, updated_at)
		VALUES (11, '', 'clear', 'tmplhash456', 10, 10)`); err != nil {
		t.Fatal(err)
	}

	if err := apply(ctx, w, "0398_task_safety_template_screen.sql", body); err != nil {
		t.Fatalf("apply 0389: %v", err)
	}

	var hash, verdict, ts string
	var releasedBy int64
	if err := w.QueryRowContext(ctx, `SELECT text_hash, verdict, released_by, template_screen FROM task_safety WHERE issue_id = 10`).
		Scan(&hash, &verdict, &releasedBy, &ts); err != nil {
		t.Fatal(err)
	}
	if hash != "oldhash123" || verdict != "released" || releasedBy != 1 || ts != "" {
		t.Fatalf("released row altered: hash=%q verdict=%q releasedBy=%d template_screen=%q", hash, verdict, releasedBy, ts)
	}
	var th string
	if err := w.QueryRowContext(ctx, `SELECT template_hash, verdict, template_screen FROM task_safety WHERE issue_id = 11`).
		Scan(&th, &verdict, &ts); err != nil {
		t.Fatal(err)
	}
	if th != "tmplhash456" || verdict != "clear" || ts != "" {
		t.Fatalf("pure template row altered: template_hash=%q verdict=%q template_screen=%q", th, verdict, ts)
	}
}
