package db

import (
	"context"
	"testing"
)

// WP-2770: a person's dismissal made before agents could clear pairs doesn't
// read as an agent's clearance; decided pairs keep their action.
func TestPROverlapPersonDismissalsMigration(t *testing.T) {
	ctx := context.Background()
	name := migrationBySuffix(t, "_pr_overlap_person_dismissals.sql")
	w, body := migrateBefore(ctx, t, name)
	for _, q := range []string{
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (1, 'forgejo', 'git', 'https://git.example.com', 0)`,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, author, url, head_sha, created_at, updated_at) VALUES
			(1, 1, 'me/app', 1, 't', 'a', 'u1', 'aaa', 0, 0),
			(2, 1, 'me/app', 2, 't', 'a', 'u2', 'bbb', 0, 0),
			(3, 1, 'me/app', 3, 't', 'a', 'u3', 'ccc', 0, 0)`,
		`INSERT INTO pr_overlaps(id, forge_id, repo, base_ref, low_pr_id, high_pr_id, low_head_sha, high_head_sha, status, stage, action, created_at, updated_at) VALUES
			(1, 1, 'me/app', 'main', 1, 2, 'aaa', 'bbb', 'dismissed', 'assess', 'keep_separate', 0, 0),
			(2, 1, 'me/app', 'main', 1, 3, 'aaa', 'ccc', 'resolved', 'assess', 'keep_separate', 0, 0)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := apply(ctx, w, name, body); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int]string{1: "", 2: "keep_separate"} {
		var got string
		if err := w.QueryRowContext(ctx, `SELECT action FROM pr_overlaps WHERE id = ?`, id).Scan(&got); err != nil || got != want {
			t.Errorf("overlap %d: action = %q (err %v), want %q", id, got, err, want)
		}
	}
}
