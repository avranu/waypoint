package db

import (
	"context"
	"testing"
)

// TestBabysitWaitKindMigration verifies migration 0271 adds wait_kind and
// wake_event, creates idx_babysits_active_wait_kind, backfills active rows with
// non-wakeable precedence, and leaves ended/working rows empty (WP-2238).
func TestBabysitWaitKindMigration(t *testing.T) {
	ctx := context.Background()
	w, body := migrateBefore(ctx, t, "0271_babysit_wait_kind.sql")
	for _, q := range []string{
		`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'robin', 'r@example.com', 0, 0)`,
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (1, 'forgejo', 'git', 'https://git.example.com', 0)`,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, author, url, head_sha, created_at, updated_at) VALUES
			(1, 1, 'me/app', 1, 't', 'a', 'u', 'h1', 0, 0),
			(2, 1, 'me/app', 2, 't', 'a', 'u', 'h2', 0, 0),
			(3, 1, 'me/app', 3, 't', 'a', 'u', 'h3', 0, 0),
			(4, 1, 'me/app', 4, 't', 'a', 'u', 'h4', 0, 0),
			(5, 1, 'me/app', 5, 't', 'a', 'u', 'h5', 0, 0),
			(6, 1, 'me/app', 6, 't', 'a', 'u', 'h6', 0, 0),
			(7, 1, 'me/app', 7, 't', 'a', 'u', 'h7', 0, 0),
			(8, 1, 'me/app', 8, 't', 'a', 'u', 'h8', 0, 0),
			(9, 1, 'me/app', 9, 't', 'a', 'u', 'h9', 0, 0),
			(10, 1, 'me/app', 10, 't', 'a', 'u', 'h10', 0, 0),
			(11, 1, 'me/app', 11, 't', 'a', 'u', 'h11', 0, 0),
			(12, 1, 'me/app', 12, 't', 'a', 'u', 'h12', 0, 0),
			(13, 1, 'me/app', 13, 't', 'a', 'u', 'h13', 0, 0),
			(14, 1, 'me/app', 14, 't', 'a', 'u', 'h14', 0, 0),
			(15, 1, 'me/app', 15, 't', 'a', 'u', 'h15', 0, 0),
			(16, 1, 'me/app', 16, 't', 'a', 'u', 'h16', 0, 0)`,
		`INSERT INTO babysits(id, pr_id, state, wait, owner_id, created_at, updated_at, ended_at) VALUES
			(1,  1,  'watching',     'waiting for a runner of robin to come online to take the next round', 1, 0, 0, NULL),
			(2,  2,  'needs_person', 'round 1 needs a person (no live session): no runner of robin is online', 1, 0, 0, NULL),
			(3,  3,  'needs_person', 'audit #12 has 1 finding marked fixed by an agent without a verifying follow-up audit', 1, 0, 0, NULL),
			(4,  4,  'watching',     'waiting for verifying follow-up audit to finish', 1, 0, 0, NULL),
			(5,  5,  'watching',     'verifying follow-up audit failed; retrying after cooldown', 1, 0, 0, NULL),
			(6,  6,  'watching',     'its follow-up audit ran out of model quota; Waypoint retries it at 14:30 UTC, try 1 of 4', 1, 0, 0, NULL),
			(7,  7,  'watching',     'robin''s usage limit stopped the last round, which doesn''t count; the next goes after 15:00 UTC', 1, 0, 0, NULL),
			(8,  8,  'needs_person', 'waiting for a person''s answer: should we split this?', 1, 0, 0, NULL),
			(9,  9,  'resting',      'dependency age gate (pkg@1.2.3); re-runs at 2026-12-14 00:00 UTC', 1, 0, 0, NULL),
			(10, 10, 'needs_person', 'round 1''s fix changes protected files (.github/ci.yml), which a round may not push', 1, 0, 0, NULL),
			(11, 11, 'needs_person', 'review gate: audit #3 found something', 1, 0, 0, NULL),
			(12, 12, 'needs_person', 'carol asked for changes', 1, 0, 0, NULL),
			(13, 13, 'needs_person', 'couldn''t merge: branch protection blocked push', 1, 0, 0, NULL),
			(14, 14, 'needs_person', 'still a draft', 1, 0, 0, NULL),
			(15, 15, 'working',      'round 2 running', 1, 0, 0, NULL),
			(16, 16, 'stopped',      'waiting for a runner of robin to come online', 1, 0, 0, 100)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := apply(ctx, w, "0271_babysit_wait_kind.sql", body); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := w.QueryRowContext(ctx, `SELECT group_concat(id || ':' || wait_kind, ' ') FROM (SELECT id, wait_kind FROM babysits ORDER BY id)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	want := "1:runner 2:runner 3:audit 4:audit 5:cooldown 6:cooldown 7:cooldown 8:park 9:park 10:protected 11:review_gate 12:person 13:person 14:person 15: 16:"
	if got != want {
		t.Fatalf("wait_kind backfill =\n  %s\nwant:\n  %s", got, want)
	}
	var idxName string
	if err := w.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_babysits_active_wait_kind'`).Scan(&idxName); err != nil {
		t.Fatalf("partial index missing: %v", err)
	}
}
