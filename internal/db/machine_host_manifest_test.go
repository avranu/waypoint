package db

import (
	"context"
	"testing"
)

// TestMigration0423MachineHostManifest verifies migration 0423 adds the
// NOT NULL host_manifest column with empty-string default to existing
// machine_reports rows (WP-3105, Audit #7565.30).
func TestMigration0423MachineHostManifest(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, t.TempDir()+"/m0423.db")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	var hasCol int
	if err := d.R.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('machine_reports') WHERE name = 'host_manifest'`).Scan(&hasCol); err != nil {
		t.Fatal(err)
	}
	if hasCol != 1 {
		t.Fatalf("machine_reports missing host_manifest column (count=%d)", hasCol)
	}

	if _, err := d.W.ExecContext(ctx, `INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'mtest', 'mtest@example.com', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	// Insert omitting host_manifest to verify the '' DEFAULT works for legacy/existing rows.
	if _, err := d.W.ExecContext(ctx, `INSERT INTO machine_reports(user_id, machine, reported_at) VALUES (1, 'legacy-box', 1)`); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := d.R.QueryRowContext(ctx, `SELECT host_manifest FROM machine_reports WHERE user_id = 1 AND machine = 'legacy-box'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("expected default empty host_manifest, got %q", got)
	}
}
