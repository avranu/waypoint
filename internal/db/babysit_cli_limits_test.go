package db

import (
	"context"
	"testing"
)

// 0299 keeps the usage limits and fault waits babysits hold when it is
// applied, each in its own place: the one slot they shared held a fault's
// wait when fault_tries was set, else a Claude Code limit (audit #4772.1).
func TestBabysitCLILimitsMigration(t *testing.T) {
	ctx := context.Background()
	const name = "0315_babysit_cli_limits.sql"
	w, body := migrateBefore(ctx, t, name)
	for _, q := range []string{
		`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'robin', 'r@example.com', 0, 0)`,
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (1, 'forgejo', 'git', 'https://git.example.com', 0)`,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, author, url, head_sha, created_at, updated_at) VALUES (1, 1, 'me/app', 1, 't', 'a', 'u', 'h', 0, 0)`,
		// 1: limited; 2: waiting after a fault, which followed two limits;
		// 3: neither.
		`INSERT INTO babysits(id, pr_id, state, owner_id, created_at, updated_at, ended_at, limited_until, limited_at, limited_tries, fault_tries) VALUES
			(1, 1, 'stopped', 1, 0, 0, 1, 900, 100, 1, 0),
			(2, 1, 'stopped', 1, 0, 0, 1, 500, 100, 2, 3),
			(3, 1, 'stopped', 1, 0, 0, 1, 0, 0, 0, 0)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := apply(ctx, w, name, body); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int]string{
		1: `0 {"claude":{"until":900,"at":100,"tries":1}}`,
		2: `500 {"claude":{"until":0,"at":0,"tries":2}}`,
		3: `0 {}`,
	} {
		var got string
		if err := w.QueryRowContext(ctx, `SELECT fault_until || ' ' || cli_limits FROM babysits WHERE id = ?`, id).Scan(&got); err != nil || got != want {
			t.Errorf("babysit %d: %s (%v), want %s", id, got, err, want)
		}
	}
}
