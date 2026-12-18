package db

import (
	"context"
	"strings"
	"testing"
)

func migrationBySuffix(t *testing.T, suffix string) string {
	t.Helper()
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), suffix) {
			return e.Name()
		}
	}
	t.Fatalf("no migration matching suffix %q", suffix)
	return ""
}

// WP-2458: babysit_live_defer adds live_defer_sha and live_defer_at with
// defaults ” and 0 so pre-existing babysits rows migrate cleanly without
// NULLs or errors, and existing agent_sessions belong to no runner job.
func TestBabysitLiveDeferMigration(t *testing.T) {
	ctx := context.Background()
	name := migrationBySuffix(t, "_babysit_live_defer.sql")
	w, body := migrateBefore(ctx, t, name)
	for _, q := range []string{
		`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'robin', 'r@example.com', 0, 0)`,
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (1, 'forgejo', 'git', 'https://git.example.com', 0)`,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, author, url, head_sha, created_at, updated_at) VALUES
			(1, 1, 'me/app', 1, 't', 'a', 'u', 'aaa1111', 0, 0),
			(2, 1, 'me/app', 2, 't2', 'a', 'u2', 'bbb2222', 0, 0)`,
		`INSERT INTO babysits(id, pr_id, state, owner_id, head_sha, created_at, updated_at, ended_at) VALUES
			(1, 1, 'watching', 1, 'aaa1111', 0, 0, NULL),
			(2, 2, 'merged', 1, 'bbb2222', 0, 0, 100)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, started_at, last_seen_at) VALUES (1, 1, 'box', 's1', 0, 0)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := apply(ctx, w, name, body); err != nil {
		t.Fatal(err)
	}
	var noJob bool
	if err := w.QueryRowContext(ctx, `SELECT runner_job IS NULL FROM agent_sessions WHERE id = 1`).Scan(&noJob); err != nil || !noJob {
		t.Fatalf("session migrated with runner_job IS NULL = %v (err %v), want true", noJob, err)
	}
	rows, err := w.QueryContext(ctx, `SELECT id, live_defer_sha, live_defer_at FROM babysits ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var id int64
		var sha string
		var at int64
		if err := rows.Scan(&id, &sha, &at); err != nil {
			t.Fatal(err)
		}
		if sha != "" || at != 0 {
			t.Fatalf("babysit %d migrated with live_defer_sha=%q live_defer_at=%d, want ('', 0)", id, sha, at)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("migrated %d babysits rows, want 2", count)
	}
}
