package db

import (
	"context"
	"testing"
)

// WP-2730 / c11697: Verify migration 0418_pr_overlaps_bounds.sql adds
// stage_started_at and defer_count and backfills stage_started_at = updated_at
// for pre-existing pr_overlaps rows.
func TestPROverlapsBoundsMigration(t *testing.T) {
	ctx := context.Background()
	name := migrationBySuffix(t, "_pr_overlaps_bounds.sql")
	w, body := migrateBefore(ctx, t, name)

	for _, q := range []string{
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (1, 'forgejo', 'git', 'https://git.example.com', 0)`,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, author, url, head_sha, created_at, updated_at) VALUES
			(1, 1, 'me/app', 1, 't1', 'a', 'u1', 'aaa1111', 0, 0),
			(2, 1, 'me/app', 2, 't2', 'a', 'u2', 'bbb2222', 0, 0),
			(3, 1, 'me/app', 3, 't3', 'a', 'u3', 'ccc3333', 0, 0)`,
		`INSERT INTO pr_overlaps(id, forge_id, repo, base_ref, low_pr_id, high_pr_id, low_head_sha, high_head_sha, status, stage, severity, created_at, updated_at) VALUES
			(1, 1, 'me/app', 'main', 1, 2, 'aaa1111', 'bbb2222', 'detected', 'assess', 'medium', 1700000000000, 1700000123456),
			(2, 1, 'me/app', 'main', 2, 3, 'bbb2222', 'ccc3333', 'applying', 'apply', 'high', 1700000000000, 1700000654321)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	if err := apply(ctx, w, name, body); err != nil {
		t.Fatal(err)
	}

	want := map[int64]int64{
		1: 1700000123456,
		2: 1700000654321,
	}
	rows, err := w.QueryContext(ctx, `SELECT id, stage_started_at, defer_count FROM pr_overlaps ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var id, stageStartedAt int64
		var deferCount int
		if err := rows.Scan(&id, &stageStartedAt, &deferCount); err != nil {
			t.Fatal(err)
		}
		if deferCount != 0 {
			t.Fatalf("overlap %d: defer_count = %d, want 0", id, deferCount)
		}
		if stageStartedAt != want[id] {
			t.Fatalf("overlap %d: stage_started_at = %d, want updated_at (%d)", id, stageStartedAt, want[id])
		}
		count++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if count != len(want) {
		t.Fatalf("migrated %d pr_overlaps rows, want %d", count, len(want))
	}
}
