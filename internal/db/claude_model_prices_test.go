package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestClaudeModelPricesMigration(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	type priceRow struct {
		in, out, cw5, cw1, cr float64
		updatedAt             int64
	}
	readPrice := func(model string) priceRow {
		t.Helper()
		var r priceRow
		if err := d.R.QueryRowContext(ctx, `SELECT input, output, cache_write_5m, cache_write_1h, cache_read, updated_at FROM model_prices WHERE model = ?`, model).
			Scan(&r.in, &r.out, &r.cw5, &r.cw1, &r.cr, &r.updatedAt); err != nil {
			t.Fatalf("read model_prices %q: %v", model, err)
		}
		return r
	}

	// Fresh DB has 0308 applied: Fable/Mythos 5.2 seeded and Sonnet 5.5 cache_read corrected to 0.1.
	for _, m := range []string{"claude-fable-5-2", "claude-mythos-5-2"} {
		got := readPrice(m)
		want := priceRow{in: 8, out: 40, cw5: 10, cw1: 16, cr: 0.2, updatedAt: 0}
		if got != want {
			t.Errorf("%s = %+v, want %+v", m, got, want)
		}
	}
	if got := readPrice("claude-sonnet-5-5"); got.cr != 0.1 || got.updatedAt != 0 {
		t.Errorf("claude-sonnet-5-5 = %+v, want cache_read=0.1 updated_at=0", got)
	}

	body, err := migrations.ReadFile("migrations/0323_claude_model_prices.sql")
	if err != nil {
		t.Fatal(err)
	}

	// Simulate an existing DB with admin-edited rows before 0308 runs:
	// custom sonnet cache_read (with updated_at > 0 and updated_by set) and
	// custom fable-5-2 row must be preserved untouched.
	for _, q := range []string{
		`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'admin', 'admin@example.com', 0, 0)`,
		`UPDATE model_prices SET cache_read = 0.2, updated_at = 1700000000000, updated_by = 1 WHERE model = 'claude-sonnet-5-5'`,
		`UPDATE model_prices SET input = 9, output = 45, cache_write_5m = 11.25, cache_write_1h = 18, cache_read = 0.3, updated_at = 1700000000000, updated_by = 1 WHERE model = 'claude-fable-5-2'`,
		`DELETE FROM model_prices WHERE model = 'claude-mythos-5-2'`,
	} {
		if _, err := d.W.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := d.W.ExecContext(ctx, string(body)); err != nil {
		t.Fatalf("re-run 0308: %v", err)
	}

	if got := readPrice("claude-sonnet-5-5"); got.cr != 0.2 || got.updatedAt != 1700000000000 {
		t.Errorf("admin-edited claude-sonnet-5-5 was overwritten: %+v", got)
	}
	if got := readPrice("claude-fable-5-2"); got.in != 9 || got.cr != 0.3 || got.updatedAt != 1700000000000 {
		t.Errorf("admin-edited claude-fable-5-2 was overwritten: %+v", got)
	}
	if got := readPrice("claude-mythos-5-2"); got != (priceRow{in: 8, out: 40, cw5: 10, cw1: 16, cr: 0.2, updatedAt: 0}) {
		t.Errorf("missing claude-mythos-5-2 not seeded on upgrade: %+v", got)
	}
}
