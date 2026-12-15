package db

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// 0271 relabels as pr.adopt only the earlier pr.open rows whose pull request
// already existed when the row was written (WP-2278, audit 4306.1): one
// Waypoint opened for an agent keeps pr.open, so agent supersede still trusts
// it.
func TestPROpenAuditUntrusted(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, q := range []string{
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (1, 'forgejo', 'f', 'https://f', 0)`,
		// 1: opened by Waypoint. 2: on the forge an hour before. 3: on the
		// forge just now but recorded by Waypoint an hour before. 4: no forge
		// created time. 5: forge clock a little ahead.
		`INSERT INTO pull_requests(id, forge_id, repo, number, state, created_at, updated_at, opened_at) VALUES
			(1, 1, 'me/app', 1, 'open', 1000005000, 0, 1000003000),
			(2, 1, 'me/app', 2, 'open', 1000004000, 0, 996400000),
			(3, 1, 'me/app', 3, 'open', 996400000, 0, 1000000000),
			(4, 1, 'me/app', 4, 'open', 1000000000, 0, NULL),
			(5, 1, 'me/app', 5, 'open', 1000001000, 0, 1000030000)`,
		`INSERT INTO audit_log(id, about_agent, action, category, target_type, target_id, detail, created_at) VALUES
			(1, 'a', 'pr.open', 'control', 'pr', 1, 'opened “one” into main', 1000006000),
			(2, 'a', 'pr.open', 'control', 'pr', 2, 'opened “two” into main', 1000006000),
			(3, 'a', 'pr.open', 'control', 'pr', 3, 'opened “three” into main', 1000006000),
			(4, 'a', 'pr.open', 'control', 'pr', 4, 'opened “four” into main', 1000006000),
			(5, 'a', 'pr.open', 'control', 'pr', 5, 'opened “five” into main', 1000006000),
			(6, 'a', 'pr.open', 'control', 'pr', 99, 'opened “gone” into main', 1000006000),
			(7, '', 'pr.open', 'control', 'pr', 2, 'opened “two” into main', 1000006000)`,
	} {
		if _, err := d.W.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	body, err := migrations.ReadFile("migrations/0271_pr_open_audit_untrusted.sql")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "--") {
			lines = append(lines, l)
		}
	}
	if _, err := d.W.ExecContext(ctx, strings.Join(lines, "\n")); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int][2]string{
		1: {"pr.open", "opened “one” into main"},
		2: {"pr.adopt", "found already open: “two” into main"},
		3: {"pr.adopt", "found already open: “three” into main"},
		4: {"pr.adopt", "found already open: “four” into main"},
		5: {"pr.open", "opened “five” into main"},
		6: {"pr.adopt", "found already open: “gone” into main"},
		7: {"pr.open", "opened “two” into main"},
	} {
		var action, detail string
		if err := d.R.QueryRowContext(ctx, `SELECT action, detail FROM audit_log WHERE id = ?`, id).Scan(&action, &detail); err != nil {
			t.Fatal(err)
		}
		if action != want[0] || detail != want[1] {
			t.Errorf("row %d: %s %q, want %s %q", id, action, detail, want[0], want[1])
		}
	}
}
