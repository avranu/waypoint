package db

import (
	"context"
	"testing"
)

// 0241 holds the owners of babysits an automation or arming started before
// it, and resumes of those, to the pull request's project they are a member
// of (audit #2882.2); ones a person started stay 0.
func TestBabysitOwnerProjectMigration(t *testing.T) {
	ctx := context.Background()
	w, body := migrateBefore(ctx, t, "0241_babysit_owner_project.sql")
	for _, q := range []string{
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'AA', 'A', 0, 0), (2, 'BB', 'B', 0, 0)`,
		`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'robin', 'r@example.com', 0, 0), (2, 'bob', 'b@example.com', 0, 0)`,
		`INSERT INTO project_members(project_id, user_id, role, created_at) VALUES (2, 1, 'editor', 0)`,
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (1, 'forgejo', 'git', 'https://git.example.com', 0)`,
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (1, 1, 'me/app', 0), (2, 1, 'Me/App', 0)`,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, author, url, head_sha, created_at, updated_at) VALUES
			(1, 1, 'me/app', 1, 't', 'a', 'u', 'h', 0, 0), (2, 1, 'me/app', 2, 't', 'a', 'u', 'h', 0, 0), (3, 1, 'me/app', 3, 't', 'a', 'u', 'h', 0, 0), (4, 1, 'me/app', 4, 't', 'a', 'u', 'h', 0, 0)`,
		// 1: a rule's (robin, a member of B); 2: armed (bob, a member of
		// neither); 3, 4: a person's and its resume; 5, 6: an armed one's
		// and its resume.
		`INSERT INTO babysits(id, pr_id, state, owner_id, started_by, started_via, created_at, updated_at, ended_at) VALUES
			(1, 1, 'watching', 1, 2, 'automation', 0, 0, NULL),
			(2, 2, 'watching', 2, NULL, 'automation', 0, 0, NULL),
			(3, 3, 'gave_up', 1, 1, 'cli', 0, 0, 1),
			(4, 3, 'watching', 1, NULL, 'resume', 0, 0, NULL),
			(5, 4, 'gave_up', 1, NULL, 'automation', 0, 0, 1),
			(6, 4, 'watching', 1, NULL, 'resume', 0, 0, NULL)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := apply(ctx, w, "0241_babysit_owner_project.sql", body); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := w.QueryRowContext(ctx, `SELECT group_concat(id || ':' || owner_project_id, ' ') FROM (SELECT id, owner_project_id FROM babysits ORDER BY id)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "1:2 2:1 3:0 4:0 5:2 6:2"; got != want {
		t.Fatalf("owner_project_id = %s, want %s", got, want)
	}
}
