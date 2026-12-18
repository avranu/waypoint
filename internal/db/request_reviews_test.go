package db

import (
	"context"
	"testing"
)

func TestRequestReviewsMigration(t *testing.T) {
	ctx := context.Background()
	const name = "0344_request_reviews.sql"
	w, body := migrateBefore(ctx, t, name)
	for _, q := range []string{
		`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'robin', 'r@example.com', 0, 0)`,
		`INSERT INTO requests(id, number, user_id, kind, title, created_at, updated_at) VALUES (10, 1, 1, 'change', 'Bound lint memory', 100, 100)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := apply(ctx, w, name, body); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExecContext(ctx, `INSERT INTO request_reviews(request_id, status, verdict, summary, findings, suggested_alternative, model, error, attempts, created_at, updated_at)
		VALUES (10, 'done', 'concerns', 'Needs calibration', '[]', 'Check host RAM', 'deepseek-v4.1-flash', '', 1, 100, 200)`); err != nil {
		t.Fatalf("insert request_reviews: %v", err)
	}
	// Deleting the parent request must cascade-delete its review.
	if _, err := w.ExecContext(ctx, `DELETE FROM requests WHERE id = 10`); err != nil {
		t.Fatalf("delete request: %v", err)
	}
	var count int
	if err := w.QueryRowContext(ctx, `SELECT count(*) FROM request_reviews WHERE request_id = 10`).Scan(&count); err != nil {
		t.Fatalf("count request_reviews: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected cascade delete to remove request_reviews row, got %d", count)
	}
}
