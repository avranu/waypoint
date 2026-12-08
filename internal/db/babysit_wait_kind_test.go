package db

import (
	"context"
	"testing"
)

// TestBabysitWaitKindMigration verifies that migration 0246 adds wait_kind and
// wake_event on babysits, backfills every active wait classification with
// conservative non-wakeable precedence, and leaves ended/working rows empty.
func TestBabysitWaitKindMigration(t *testing.T) {
	ctx := context.Background()
	w, body := migrateBefore(ctx, t, "0246_babysit_wait_kind.sql")
	for _, q := range []string{
		`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'robin', 'r@example.com', 0, 0)`,
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (1, 'forgejo', 'git', 'https://git.example.com', 0)`,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, author, url, head_sha, created_at, updated_at) VALUES
			(1, 1, 'me/app', 1, 't', 'a', 'u', 'h', 0, 0),
			(2, 1, 'me/app', 2, 't', 'a', 'u', 'h', 0, 0),
			(3, 1, 'me/app', 3, 't', 'a', 'u', 'h', 0, 0),
			(4, 1, 'me/app', 4, 't', 'a', 'u', 'h', 0, 0),
			(5, 1, 'me/app', 5, 't', 'a', 'u', 'h', 0, 0),
			(6, 1, 'me/app', 6, 't', 'a', 'u', 'h', 0, 0),
			(7, 1, 'me/app', 7, 't', 'a', 'u', 'h', 0, 0),
			(8, 1, 'me/app', 8, 't', 'a', 'u', 'h', 0, 0),
			(9, 1, 'me/app', 9, 't', 'a', 'u', 'h', 0, 0),
			(10, 1, 'me/app', 10, 't', 'a', 'u', 'h', 0, 0),
			(11, 1, 'me/app', 11, 't', 'a', 'u', 'h', 0, 0)`,
		`INSERT INTO babysits(id, pr_id, state, wait, owner_id, created_at, updated_at, ended_at) VALUES
			(1,  1,  'needs_person', 'waiting for a person''s answer: should we ship?', 1, 0, 0, NULL),
			(2,  2,  'needs_person', 'round 1''s change to protected files (.github/ci.yml) waits for your approval', 1, 0, 0, NULL),
			(3,  3,  'needs_person', 'review gate: waiting for review', 1, 0, 0, NULL),
			(4,  4,  'needs_person', 'carol asked for changes', 1, 0, 0, NULL),
			(5,  5,  'watching',     'verifying follow-up audit failed; retrying after cooldown', 1, 0, 0, NULL),
			(6,  6,  'needs_person', 'audit #12 has 1 finding marked fixed by an agent without a verifying follow-up audit (12.1)', 1, 0, 0, NULL),
			(7,  7,  'watching',     'waiting for a runner of Robin to come online to take the next round', 1, 0, 0, NULL),
			(8,  8,  'needs_person', 'round 1 needs a person (no live session): no runner of Robin is online', 1, 0, 0, NULL),
			(9,  9,  'resting',      'resting out of the merge line: CI flake; it tries again at 2026-12-09 00:00 UTC', 1, 0, 0, NULL),
			(10, 10, 'working',      'round 1: an agent is on it (job #4)', 1, 0, 0, NULL),
			(11, 11, 'merged',       'waiting for a runner of Robin to come online to take the next round', 1, 0, 0, 100)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := apply(ctx, w, "0246_babysit_wait_kind.sql", body); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := w.QueryRowContext(ctx, `SELECT group_concat(id || ':' || wait_kind, ' ') FROM (SELECT id, wait_kind FROM babysits ORDER BY id)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	want := "1:park 2:protected 3:review_gate 4:person 5:cooldown 6:audit 7:runner 8:runner 9:park 10: 11:"
	if got != want {
		t.Fatalf("wait_kind = %q, want %q", got, want)
	}
}
