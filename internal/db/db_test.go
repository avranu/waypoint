package db

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestOpenOddPathAndBackup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "my #1 db?.sqlite")
	d, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.W.ExecContext(ctx, `CREATE TABLE t(x)`); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database not at the given path: %v", err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("database mode %v", fi.Mode().Perm())
	}
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "backup.db")
	if err := d.Backup(ctx, out); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(out)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup: %v %v", fi, err)
	}
}

func TestOpenTwiceSkipsAppliedMigrations(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "reopen.db")
	d, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	var count1 int
	if err := d.R.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&count1); err != nil || count1 == 0 {
		t.Fatalf("initial migrations: %d %v", count1, err)
	}
	if _, err := d.W.ExecContext(ctx, `INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'REOP', 'Reopen', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	d2, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("re-open failed: %v", err)
	}
	defer d2.Close()
	var count2 int
	if err := d2.R.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&count2); err != nil || count2 != count1 {
		t.Fatalf("migrations after reopen = %d, want %d (err=%v)", count2, count1, err)
	}
	var key string
	if err := d2.R.QueryRowContext(ctx, `SELECT key FROM projects WHERE id = 1`).Scan(&key); err != nil || key != "REOP" {
		t.Fatalf("row after reopen = %q %v", key, err)
	}
}

func TestRebuildMigrationKeepsDependants(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "rebuild.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, q := range []string{
		`CREATE TABLE p (id INTEGER PRIMARY KEY, kind TEXT CHECK (kind IN ('a')))`,
		`CREATE TABLE c (id INTEGER PRIMARY KEY, p_id INTEGER REFERENCES p(id) ON DELETE CASCADE)`,
		`INSERT INTO p VALUES (1, 'a')`, `INSERT INTO c VALUES (1, 1)`,
	} {
		if _, err := d.W.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	body := noForeignKeys + `
CREATE TABLE p_new (id INTEGER PRIMARY KEY, kind TEXT CHECK (kind IN ('a','b')));
INSERT INTO p_new SELECT * FROM p;
DROP TABLE p;
ALTER TABLE p_new RENAME TO p;`
	if err := apply(ctx, d.W, "test_rebuild", body); err != nil {
		t.Fatal(err)
	}
	var n, fk int
	if err := d.W.QueryRowContext(ctx, `SELECT count(*) FROM c`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("child rows after rebuild: %d %v", n, err)
	}
	if err := d.W.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign keys left off: %d %v", fk, err)
	}
	if _, err := d.W.ExecContext(ctx, `INSERT INTO p VALUES (2, 'b')`); err != nil {
		t.Fatal(err)
	}
	bad := noForeignKeys + "\nINSERT INTO c VALUES (2, 99);"
	if err := apply(ctx, d.W, "test_bad", bad); err == nil {
		t.Error("migration leaving a dangling reference was applied")
	}
}

// 0009 turns comment posting off for repos attached before 0008 added it,
// and leaves repos attached since alone.
func TestPostCommentsOffForOldRepos(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var applied int64
	if err := d.W.QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE name = '0008_forge_sync.sql'`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (1, 'github', 'GitHub', 'https://github.com', 0)`,
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'WEB', 'Web', 0, 0)`,
		`INSERT INTO project_repos(project_id, forge_id, repo, sync_issues, created_at) VALUES (1, 1, 'me/old', 1, ?)`,
		`INSERT INTO project_repos(project_id, forge_id, repo, sync_issues, created_at) VALUES (1, 1, 'me/new', 1, ?)`,
	} {
		args := []any{}
		if strings.Contains(q, "me/old") {
			args = append(args, applied*1000-60_000)
		} else if strings.Contains(q, "me/new") {
			args = append(args, applied*1000+60_000)
		}
		if _, err := d.W.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	body, err := migrations.ReadFile("migrations/0009_forge_fixes.sql")
	if err != nil {
		t.Fatal(err)
	}
	stmt := string(body)[strings.Index(string(body), "UPDATE project_repos SET post_comments = 0"):]
	if _, err := d.W.ExecContext(ctx, stmt); err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string]int{"me/old": 0, "me/new": 1} {
		var got int
		if err := d.W.QueryRowContext(ctx, `SELECT post_comments FROM project_repos WHERE repo = ?`, repo).Scan(&got); err != nil || got != want {
			t.Errorf("%s post_comments = %d (%v), want %d", repo, got, err, want)
		}
	}
}

func TestDefaultTagsBackfill(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, q := range []string{
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'OLD', 'Old', 0, 0)`,
		`INSERT INTO labels(project_id, name, color) VALUES (1, 'UI', '#ff0000')`,
	} {
		if _, err := d.W.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	body, err := migrations.ReadFile("migrations/0011_default_tags.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.W.ExecContext(ctx, string(body)); err != nil {
		t.Fatal(err)
	}
	var names string
	if err := d.W.QueryRowContext(ctx, `SELECT group_concat(name || ':' || color, ',') FROM (SELECT name, color FROM labels WHERE project_id = 1 ORDER BY id)`).Scan(&names); err != nil {
		t.Fatal(err)
	}
	if names != "UI:#ff0000,backend:#64748b" {
		t.Errorf("labels = %s (an existing tag must keep its colour; backend added)", names)
	}
}

// 0027 moves issue attachments to (target_type, target_id), keeps their ids
// and the id counter, and deletes files with the page, note or comment they
// were on.
func TestAttachmentsAnywhereMigration(t *testing.T) {
	ctx := context.Background()
	const target = "0027_attachments_anywhere.sql"
	w, _ := migrateBefore(ctx, t, target)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := w.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO users(id, username, email, password_hash, created_at, updated_at) VALUES (1, 'robin', 'j@example.com', '', 0, 0)`)
	exec(`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'WEB', 'Web', 0, 0)`)
	exec(`PRAGMA foreign_keys = OFF`)
	exec(`INSERT INTO issues(id, project_id, number, title, status_id, created_at, updated_at) VALUES (7, 1, 1, 'Has files', 1, 0, 0)`)
	exec(`PRAGMA foreign_keys = ON`)
	for _, id := range []int{1, 2, 5} {
		exec(`INSERT INTO attachments(id, issue_id, uploader_id, name, content_type, size, sha256, data, created_at) VALUES (?, 7, 1, 'a.png', 'image/png', 3, 'abc', x'010203', 99)`, id)
	}
	exec(`DELETE FROM attachments WHERE id = 5`)

	body, _ := migrations.ReadFile("migrations/" + target)
	if err := apply(ctx, w, target, string(body)); err != nil {
		t.Fatal(err)
	}
	var typ, agent, caption string
	var tid, iid, size int64
	if err := w.QueryRowContext(ctx, `SELECT target_type, target_id, issue_id, agent, caption, size FROM attachments WHERE id = 2`).Scan(&typ, &tid, &iid, &agent, &caption, &size); err != nil {
		t.Fatal(err)
	}
	if typ != "issue" || tid != 7 || iid != 7 || agent != "" || caption != "" || size != 3 {
		t.Errorf("migrated row = %s %d %d %q %q %d", typ, tid, iid, agent, caption, size)
	}
	var n int
	if w.QueryRowContext(ctx, `SELECT count(*) FROM attachments`).Scan(&n); n != 2 {
		t.Errorf("%d rows after the rebuild, want 2", n)
	}
	res, err := w.ExecContext(ctx, `INSERT INTO attachments(target_type, target_id, name, content_type, size, sha256, data, created_at) VALUES ('page', 1, 'p', 'text/plain', 1, 'x', x'41', 1)`)
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := res.LastInsertId(); id != 6 {
		t.Errorf("next id %d, want 6 (the counter survived)", id)
	}
	for _, q := range []string{
		`INSERT INTO pages(id, parent_id, project_id, title, created_at, updated_at) VALUES (1, NULL, 1, 'p', 0, 0)`,
		`INSERT INTO pages(id, parent_id, project_id, title, created_at, updated_at) VALUES (2, 1, 1, 'c', 0, 0)`,
		`INSERT INTO attachments(target_type, target_id, name, content_type, size, sha256, data, created_at) VALUES ('page', 2, 'p', 'text/plain', 1, 'x', x'41', 1)`,
		`INSERT INTO design_notes(id, project_id, title, created_at, updated_at) VALUES (3, 1, 'n', 0, 0)`,
		`INSERT INTO attachments(target_type, target_id, name, content_type, size, sha256, data, created_at) VALUES ('design', 3, 'p', 'text/plain', 1, 'x', x'41', 1)`,
		`INSERT INTO comments(id, issue_id, body, created_at, updated_at) VALUES (4, 7, 'hi', 0, 0)`,
		`INSERT INTO attachments(target_type, target_id, issue_id, name, content_type, size, sha256, data, created_at) VALUES ('comment', 4, 7, 'p', 'text/plain', 1, 'x', x'41', 1)`,
		`DELETE FROM pages WHERE id = 1`, `DELETE FROM design_notes WHERE id = 3`, `DELETE FROM comments WHERE id = 4`,
	} {
		exec(q)
	}
	if w.QueryRowContext(ctx, `SELECT count(*) FROM attachments WHERE target_type != 'issue'`).Scan(&n); n != 0 {
		t.Errorf("%d files outlived their page, note or comment", n)
	}
	exec(`DELETE FROM issues WHERE id = 7`)
	if w.QueryRowContext(ctx, `SELECT count(*) FROM attachments`).Scan(&n); n != 0 {
		t.Errorf("%d files outlived their issue", n)
	}
}

// 0041 makes every existing humans-only issue explicitly Humans only ('none')
// and leaves delegated ones alone; new rows default to Anyone (”).
func TestIssueAnyoneMigration(t *testing.T) {
	ctx := context.Background()
	const target = "0041_issue_anyone.sql"
	w, _ := migrateBefore(ctx, t, target)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := w.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'WEB', 'Web', 0, 0)`)
	exec(`PRAGMA foreign_keys = OFF`)
	for n, agent := range []string{"", "any", "claude haiku", ""} {
		exec(`INSERT INTO issues(project_id, number, title, status_id, agent, created_at, updated_at) VALUES (1, ?, 't', 1, ?, 0, 0)`, n+1, agent)
	}

	body, _ := migrations.ReadFile("migrations/" + target)
	if err := apply(ctx, w, target, string(body)); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := w.QueryRowContext(ctx, `SELECT group_concat(agent, '|') FROM (SELECT agent FROM issues ORDER BY number)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "none|any|claude haiku|none" {
		t.Errorf("agents after the migration = %q, want none|any|claude haiku|none (old humans-only issues explicit, delegated untouched)", got)
	}
	exec(`INSERT INTO issues(project_id, number, title, status_id, created_at, updated_at) VALUES (1, 9, 'new', 1, 0, 0)`)
	if err := w.QueryRowContext(ctx, `SELECT agent FROM issues WHERE number = 9`).Scan(&got); err != nil || got != "" {
		t.Errorf("a new issue's agent = %q (%v), want '' (Anyone)", got, err)
	}
}

// 0036 turns the pins' ranks into places 1, 2, 3, ... in the same order, so
// the queue reads as it did.
func TestQueuePinSlotsMigration(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, q := range []string{
		`PRAGMA foreign_keys = OFF`,
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'Q', 'Queue', 0, 0)`,
		`INSERT INTO issues(id, project_id, number, title, status_id, created_at, updated_at, agent_order) VALUES
			(1, 1, 1, 'a', 1, 0, 0, 3072.0), (2, 1, 2, 'b', 1, 0, 0, NULL), (3, 1, 3, 'c', 1, 0, 0, -1024.0),
			(4, 1, 4, 'd', 1, 0, 0, 1024.5), (5, 1, 5, 'e', 1, 0, 0, 1024.5)`,
	} {
		if _, err := d.W.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	body, err := migrations.ReadFile("migrations/0036_queue_pin_slots.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.W.ExecContext(ctx, string(body)); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := d.W.QueryRowContext(ctx, `SELECT group_concat(id || ':' || coalesce(agent_order, '-'), ' ') FROM (SELECT id, agent_order FROM issues ORDER BY id)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "1:4.0 2:- 3:1.0 4:2.0 5:3.0" {
		t.Errorf("places = %s (ranks -1024, 1024.5, 1024.5, 3072 should be 1..4, ties by id)", got)
	}
}

// Merge automatically (WP-133) is on for every repo but the one the
// migration names, whatever its case, and for repos attached later.
func TestMergeAutomaticallyDefaults(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	body, err := migrations.ReadFile("migrations/0049_merge_automatically.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (1, 'forgejo', 'Forgejo', 'https://git.example.com', 0)`,
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'APP', 'Harbor', 0, 0)`,
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (1, 1, 'Harbor/Quarry', 0)`,
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (1, 1, 'Harbor/Harbor-docs', 0)`,
	} {
		if _, err := d.W.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for _, repo := range []string{"Harbor/Quarry", "Harbor/Harbor-docs"} {
		var got, wait, quiet int
		var required string
		var reviewers sql.NullString
		if err := d.W.QueryRowContext(ctx, `SELECT auto_merge, review_wait_minutes, quiet_minutes, required_checks, external_reviewers FROM project_repos WHERE repo = ?`, repo).
			Scan(&got, &wait, &quiet, &required, &reviewers); err != nil {
			t.Fatal(err)
		}
		if got != 1 || wait != 30 || quiet != 10 || required != "[]" || reviewers.Valid {
			t.Errorf("%s: auto_merge %d (want 1), wait %d, quiet %d, required %s, reviewers %v", repo, got, wait, quiet, required, reviewers)
		}
	}
	for n, state := range map[int]string{1: "open", 2: "draft", 3: "merged"} {
		if _, err := d.W.ExecContext(ctx, `INSERT INTO pull_requests(forge_id, repo, number, state, created_at, updated_at) VALUES (1, 'Harbor/Quarry', ?, ?, 0, 0)`, n, state); err != nil {
			t.Fatal(err)
		}
	}
	i := strings.Index(string(body), "UPDATE pull_requests SET arm_declined = 2")
	if _, err := d.W.ExecContext(ctx, string(body)[i:i+strings.Index(string(body)[i:], ";")+1]); err != nil {
		t.Fatal(err)
	}
	var marked string
	if err := d.W.QueryRowContext(ctx, `SELECT group_concat(number || ':' || arm_declined, ' ') FROM (SELECT number, arm_declined FROM pull_requests ORDER BY number)`).Scan(&marked); err != nil || marked != "1:2 2:2 3:0" {
		t.Errorf("arm_declined = %q %v", marked, err)
	}
}

func TestRetireLLMReviewMigration(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	rows := map[string]any{
		"me/default": nil,
		"me/both":    `["llm-review","forge-checks/codeql"]`,
		"me/only":    `["LLM-review"]`,
		"me/other":   `["coderabbit"]`,
	}
	for _, q := range []string{
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (1, 'forgejo', 'Forgejo', 'https://git.example.com', 0)`,
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'WEB', 'Web', 0, 0)`,
	} {
		if _, err := d.W.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for repo, rv := range rows {
		if _, err := d.W.ExecContext(ctx, `INSERT INTO project_repos(project_id, forge_id, repo, created_at, external_reviewers) VALUES (1, 1, ?, 0, ?)`, repo, rv); err != nil {
			t.Fatal(err)
		}
	}
	body, err := migrations.ReadFile("migrations/0069_retire_llm_review.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.W.ExecContext(ctx, string(body)[strings.Index(string(body), "UPDATE"):]); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"me/default": "NULL", "me/both": `["forge-checks/codeql"]`, "me/only": "NULL", "me/other": `["coderabbit"]`}
	for repo, w := range want {
		var got sql.NullString
		if err := d.W.QueryRowContext(ctx, `SELECT external_reviewers FROM project_repos WHERE repo = ?`, repo).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if s := map[bool]string{true: got.String, false: "NULL"}[got.Valid]; s != w {
			t.Errorf("%s: external_reviewers = %s, want %s", repo, s, w)
		}
	}
}

// 0163 writes the old Forgejo default onto Forgejo repos that named no
// external reviewers, now that none is the default everywhere (WP-1185); a
// repo that named some, or one on another forge kind, keeps what it had.
func TestExternalReviewersNoneMigration(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, q := range []string{
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (1, 'forgejo', 'Forgejo', 'https://git.example.com', 0)`,
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (2, 'github', 'GitHub', 'https://github.com', 0)`,
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'WEB', 'Web', 0, 0)`,
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at, external_reviewers) VALUES (1, 1, 'me/default', 0, NULL)`,
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at, external_reviewers) VALUES (1, 1, 'me/none', 0, '[]')`,
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at, external_reviewers) VALUES (1, 1, 'me/other', 0, '["coderabbit"]')`,
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at, external_reviewers) VALUES (1, 2, 'me/hub', 0, NULL)`,
	} {
		if _, err := d.W.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	body, err := migrations.ReadFile("migrations/0163_external_reviewers_none.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.W.ExecContext(ctx, string(body)[strings.Index(string(body), "UPDATE"):]); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"me/default": `["forge-checks/codeql"]`, "me/none": "[]", "me/other": `["coderabbit"]`, "me/hub": "NULL"}
	for repo, w := range want {
		var got sql.NullString
		if err := d.W.QueryRowContext(ctx, `SELECT external_reviewers FROM project_repos WHERE repo = ?`, repo).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if s := map[bool]string{true: got.String, false: "NULL"}[got.Valid]; s != w {
			t.Errorf("%s: external_reviewers = %s, want %s", repo, s, w)
		}
	}
}

// 0144 names each forge's mirror account after the account that posted the
// relays already stored there (WP-459), so a site whose mirror's copies
// counted as bots' reviews before still has them counted; a forge with none
// has no mirror account.
func TestMirrorAccountMigration(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	body, err := migrations.ReadFile("migrations/0144_forge_mirror_account.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (1, 'forgejo', 'Forgejo', 'https://git.example.net', 0)`,
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (2, 'github', 'GitHub', 'https://github.com', 0)`,
		`INSERT INTO pull_requests(id, forge_id, repo, number, state, created_at, updated_at) VALUES (1, 1, 'me/app', 1, 'open', 0, 0)`,
		`INSERT INTO pull_requests(id, forge_id, repo, number, state, created_at, updated_at) VALUES (2, 2, 'me/app', 1, 'open', 0, 0)`,
		`INSERT INTO review_comments(pr_id, kind, ext_id, author, body, created_at, updated_at, seen_at, relay_author) VALUES (1, 'relayed', 'a', 'sync-bot', 'x', 0, 0, 0, 'coderabbitai[bot]')`,
		`INSERT INTO review_comments(pr_id, kind, ext_id, author, body, created_at, updated_at, seen_at, relay_author) VALUES (1, 'relayed', 'b', 'sync-bot', 'x', 0, 0, 0, 'octo')`,
		`INSERT INTO review_comments(pr_id, kind, ext_id, author, body, created_at, updated_at, seen_at, relay_author) VALUES (1, 'comment', 'c', 'eve', 'x', 0, 0, 0, 'renovate[bot]')`,
		`INSERT INTO review_comments(pr_id, kind, ext_id, author, body, created_at, updated_at, seen_at, relay_author) VALUES (2, 'comment', 'd', 'alice', 'x', 0, 0, 0, '')`,
	} {
		if _, err := d.W.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	stmt := string(body)[strings.Index(string(body), "UPDATE forges SET mirror_account"):]
	if _, err := d.W.ExecContext(ctx, stmt); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int]string{1: "sync-bot", 2: ""} {
		var got string
		if err := d.W.QueryRowContext(ctx, `SELECT mirror_account FROM forges WHERE id = ?`, id).Scan(&got); err != nil || got != want {
			t.Errorf("forge %d mirror_account = %q (%v), want %q", id, got, err, want)
		}
	}
}

// The prep experiment's tasks carry over to the prep policy (WP-250): every
// ready prep with picks keeps what it was (hidden = no pointers, shown = the
// chat prep's) at the share its run gave it, a prep with no picks or not
// ready has no arm, and the experiment's live run stops.
func TestPrepPolicyImportMigration(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	body, err := migrations.ReadFile("migrations/0157_prep_agent.sql")
	if err != nil {
		t.Fatal(err)
	}
	prep := func(issue int, state, notes string, held int, shown string) string {
		return fmt.Sprintf(`INSERT INTO task_preps(issue_id, text_hash, repo, commit_sha, machine, state, bundle, notes, model, dropped, error, held_out, priority, shown_at, created_at, updated_at)
			VALUES (%d, 'h', '', '', 'box', '%s', '{}', '%s', 'm', 0, '', %d, 'normal', %s, 1000, 1000)`, issue, state, notes, held, shown)
	}
	picks := `{"files":[{"path":"a.go"}],"symbols":[{"path":"b.go"}]}`
	qs := []string{
		`DELETE FROM prep_assignments`,
		`UPDATE experiment_runs SET stopped_at = 1 WHERE stopped_at IS NULL`,
		`INSERT INTO users(id, username, email, password_hash, created_at, updated_at) VALUES (1, 'u', 'u@example.com', '', 0, 0)`,
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'P', 'P', 0, 0)`,
		`INSERT INTO statuses(id, project_id, name, category, position) VALUES (1, 1, 'To Do', 'todo', 0)`,
		`INSERT INTO experiment_runs(id, experiment, weights, started_at) VALUES (7, 'prep', '{"shown":3,"hidden":1}', 0)`,
		`INSERT INTO experiment_runs(id, experiment, weights, started_at) VALUES (8, 'other', '{"a":1}', 0)`,
	}
	for n := 1; n <= 6; n++ {
		qs = append(qs, fmt.Sprintf(`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, created_at, updated_at) VALUES (%d, 1, %d, 'Twelve chars', 'and eight', 1, 1, 0, 0)`, n, n))
	}
	qs = append(qs,
		prep(1, "ready", picks, 0, "2000"),
		prep(2, "ready", picks, 1, "3000"),
		prep(3, "ready", picks, 0, "NULL"),
		prep(4, "ready", `{"files":[]}`, 0, "2000"),
		prep(5, "failed", "{}", 0, "NULL"),
		prep(6, "ready", picks, 1, "NULL"),
		`INSERT INTO experiment_units(run_id, issue_id, arm, via, assigned_at, exposed_at) VALUES (7, 1, 'shown', 'prep', 0, 2000)`,
		`INSERT INTO experiment_units(run_id, issue_id, arm, via, assigned_at, exposed_at) VALUES (7, 2, 'hidden', 'prep', 0, 3000)`,
	)
	for _, q := range qs {
		if _, err := d.W.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	stmt := string(body)[strings.Index(string(body), "INSERT INTO prep_assignments"):]
	if _, err := d.W.ExecContext(ctx, stmt); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := d.W.QueryRowContext(ctx, `SELECT group_concat(issue_id || ' ' || arm || ' ' || policy || ' ' || propensity || ' ' || text_len || ' ' || coalesce(exposed_at, 'no'), '; ')
		FROM (SELECT * FROM prep_assignments ORDER BY issue_id)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "1 chat import 0.75 21 2000; 2 none import 0.25 21 3000; 3 chat import 0.8 21 no; 6 none import 0.2 21 no"; got != want {
		t.Errorf("imported = %q\n      want %q", got, want)
	}
	if err := d.W.QueryRowContext(ctx, `SELECT group_concat(id || ' ' || (stopped_at IS NULL) || ' ' || (stop_reason LIKE '%prep policy%'), '; ') FROM (SELECT * FROM experiment_runs WHERE id IN (7, 8) ORDER BY id)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "7 0 1; 8 1 0"; got != want {
		t.Errorf("runs = %q, want %q", got, want)
	}
}

// A table rebuilt by a migration (CREATE t_new, copy, DROP t, RENAME) keeps
// only the columns the rebuild names, so a column another migration added
// is lost without an error when the two were written apart and merged
// (WP-250: a rebuild of gateway_tasks written before 0156_session_commands
// added five columns to it). Every column a migration adds must be in the
// final schema, unless a later migration drops it or its table by name.
func TestMigrationsKeepAddedColumns(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	stmt := regexp.MustCompile(`(?i)\bALTER\s+TABLE\s+(\w+)\s+ADD\s+(?:COLUMN\s+)?(\w+)` +
		`|\bALTER\s+TABLE\s+(\w+)\s+DROP\s+(?:COLUMN\s+)?(\w+)` +
		`|\bALTER\s+TABLE\s+(\w+)\s+RENAME\s+(?:COLUMN\s+)?(\w+)\s+TO\s+(\w+)` +
		`|\bALTER\s+TABLE\s+(\w+)\s+RENAME\s+TO\s+(\w+)` +
		`|\bDROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?(\w+)`)
	comment := regexp.MustCompile(`--[^\n]*`)
	type col struct{ table, name string }
	added := map[col]string{}
	seen := 0
	for _, name := range names {
		body, err := migrations.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		lower := strings.ToLower(comment.ReplaceAllString(string(body), ""))
		ms := stmt.FindAllStringSubmatch(lower, -1)
		for i, m := range ms {
			switch {
			case m[1] != "":
				added[col{m[1], m[2]}] = strings.TrimPrefix(name, "migrations/")
				seen++
			case m[3] != "":
				delete(added, col{m[3], m[4]})
			case m[5] != "":
				if by, ok := added[col{m[5], m[6]}]; ok {
					delete(added, col{m[5], m[6]})
					added[col{m[5], m[7]}] = by
				}
			case m[8] != "" && regexp.MustCompile(`\bcreate\s+table\s+(?:if\s+not\s+exists\s+)?`+m[8]+`\b`).MatchString(lower):
			case m[8] != "":
				for c, by := range added {
					if c.table == m[8] {
						delete(added, c)
						added[col{m[9], c.name}] = by
					}
				}
			case m[10] != "":
				rebuilt := false
				for _, later := range ms[i+1:] {
					rebuilt = rebuilt || later[9] == m[10]
				}
				for c := range added {
					if c.table == m[10] && !rebuilt {
						delete(added, c)
					}
				}
			}
		}
	}
	if seen < 100 {
		t.Fatalf("read only %d added columns from %d migrations: the pattern no longer matches them", seen, len(names))
	}
	rows, err := d.R.QueryContext(ctx, `SELECT lower(m.name), lower(p.name) FROM sqlite_master m, pragma_table_xinfo(m.name) p WHERE m.type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	have := map[col]bool{}
	for rows.Next() {
		var c col
		if err := rows.Scan(&c.table, &c.name); err != nil {
			t.Fatal(err)
		}
		have[c] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var lost []string
	for c, by := range added {
		if !have[c] {
			lost = append(lost, fmt.Sprintf("%s.%s (added by %s)", c.table, c.name, by))
		}
	}
	sort.Strings(lost)
	if len(lost) > 0 {
		t.Errorf("columns a migration added that the final schema lacks (a rebuild left them behind; carry them, or drop them by name):\n  %s", strings.Join(lost, "\n  "))
	}
}

// Migration 0246 backfills harness on pre-existing delegation_assignments rows
// from the issue's earliest session CLI or issues.claimed_by so prior
// non-Claude draws don't pollute Claude's partition (WP-2260).
func TestDelegationHarnessBackfillMigration(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	body, err := migrations.ReadFile("migrations/0252_delegation_harness.sql")
	if err != nil {
		t.Fatal(err)
	}
	idx := strings.Index(string(body), "UPDATE delegation_assignments")
	if idx < 0 {
		t.Fatal("migration 0246 missing backfill UPDATE")
	}
	backfillSQL := string(body)[idx:]

	// Reset delegation_assignments to its pre-0246 schema so the full migration
	// (including ALTER TABLE on populated rows and CREATE INDEX) runs end-to-end.
	qs := []string{
		`DROP INDEX IF EXISTS agent_sessions_issue`,
		`DROP INDEX IF EXISTS session_events_issue_claim`,
		`DROP TABLE delegation_assignments`,
		`CREATE TABLE delegation_assignments (
			issue_id    INTEGER PRIMARY KEY REFERENCES issues(id) ON DELETE CASCADE,
			arm         TEXT    NOT NULL,
			policy      TEXT    NOT NULL,
			propensity  REAL    NOT NULL DEFAULT 1,
			shares      TEXT    NOT NULL DEFAULT '{}',
			risk        TEXT    NOT NULL DEFAULT '',
			text_len    INTEGER NOT NULL DEFAULT 0,
			via         TEXT    NOT NULL DEFAULT '',
			assigned_at INTEGER NOT NULL
		)`,
		`CREATE INDEX delegation_assignments_at ON delegation_assignments(assigned_at)`,
		`INSERT INTO users(id, username, email, password_hash, created_at, updated_at) VALUES (1, 'u', 'u@example.com', '', 0, 0)`,
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'P', 'P', 0, 0)`,
		`INSERT INTO statuses(id, project_id, name, category, position) VALUES (1, 1, 'To Do', 'todo', 0)`,
		// 1: Claude claimed_by
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, claimed_at, created_at, updated_at) VALUES (1, 1, 1, 'T1', '', 1, 1, 'anthropic/claude-code', 50, 0, 0)`,
		// 2: Antigravity claimed_by
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, claimed_at, created_at, updated_at) VALUES (2, 1, 2, 'T2', '', 1, 1, 'google/antigravity', 50, 0, 0)`,
		// 3: Gemini MCP claimed_by
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, claimed_at, created_at, updated_at) VALUES (3, 1, 3, 'T3', '', 1, 1, 'google/gemini-4-neon', 50, 0, 0)`,
		// 4: Gemini CLI session overrides generic claimed_by
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (4, 1, 4, 'T4', '', 1, 1, 'google/gemini-2.5-pro', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (10, 1, 'box', 'g1', 'gemini', 'google/gemini-cli', 4, 'ended', 100, 100)`,
		// 5: Codex claimed_by
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, claimed_at, created_at, updated_at) VALUES (5, 1, 5, 'T5', '', 1, 1, 'openai/codex', 50, 0, 0)`,
		// 6: Unknown vendor claimed_by
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, claimed_at, created_at, updated_at) VALUES (6, 1, 6, 'T6', '', 1, 1, 'windsurf/cascade', 50, 0, 0)`,
		// 7: Empty claimed_by with no runs/sessions is explicitly marked 'unknown' (not assumed 'claude')
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (7, 1, 7, 'T7', '', 1, 1, '', 0, 0)`,
		// 8: Earlier Claude session ended before draw, later Antigravity session drew at 100000 -> antigravity
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (8, 1, 8, 'T8', '', 1, 1, 'google/antigravity', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (11, 1, 'box', 'cl-old', 'claude', 'anthropic/claude-code', 8, 'ended', 1000, 2000)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (12, 1, 'box', 'ag-new', 'antigravity', 'google/antigravity', 8, 'ended', 90000, 120000)`,
		// 9: Claude session active at draw 100000, later Antigravity session took over -> harness claude, marked mixed
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (9, 1, 9, 'T9', '', 1, 1, 'google/antigravity', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (13, 1, 'box', 'cl-draw', 'claude', 'anthropic/claude-code', 9, 'ended', 90000, 120000)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (14, 1, 'box', 'ag-later', 'antigravity', 'google/antigravity', 9, 'ended', 500000, 600000)`,
		// 10: Two different harnesses both overlap assigned_at=100000 -> ambiguous, marked policy='mixed'
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (10, 1, 10, 'T10', '', 1, 1, 'google/antigravity', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (15, 1, 'box', 'ag-ovl', 'antigravity', 'google/antigravity', 10, 'ended', 50000, 700000)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (16, 1, 'box', 'cl-ovl', 'claude', 'anthropic/claude-code', 10, 'ended', 80000, 700000)`,
		// 11: Unrelated earlier Claude session ended well before draw; session-less Antigravity draw falls through to claimed_by -> antigravity
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, claimed_at, created_at, updated_at) VALUES (11, 1, 11, 'T11', '', 1, 1, 'google/antigravity', 95000, 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (17, 1, 'box', 'cl-old-11', 'claude', 'anthropic/claude-code', 11, 'ended', 1000, 2000)`,
		// 12: Live overlapping Claude session disagrees with session-less Antigravity claimed_by -> marked mixed so it never pollutes Claude
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (12, 1, 12, 'T12', '', 1, 1, 'google/antigravity', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (18, 1, 'box', 'cl-live-12', 'claude', 'anthropic/claude-code', 12, 'working', 50000, 700000)`,
		// 13: Clean Claude session active at draw 100000 with matching claimed_by -> stays claude:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (13, 1, 13, 'T13', '', 1, 1, 'anthropic/claude-code', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (19, 1, 'box', 'cl-clean-13', 'claude', 'anthropic/claude-code', 13, 'ended', 90000, 120000)`,
		// 14: Shipped task (claimed_by='') with earlier ended Claude session/run and session-less Antigravity run at draw -> antigravity:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (14, 1, 14, 'T14', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (20, 1, 'box', 'cl-old-14', 'claude', 'anthropic/claude-code', 14, 'ended', 1000, 2000)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (1, 14, 'anthropic/claude-code', 1, 1000, 2000, 'released', 20)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (2, 14, 'google/antigravity', 1, 100000, 200000, 'done', NULL)`,
		// 15: Shipped task (claimed_by='') with live overlapping Claude session and session-less Antigravity run at draw -> antigravity:mixed (never claude:thompson)
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (15, 1, 15, 'T15', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (21, 1, 'box', 'cl-live-15', 'claude', 'anthropic/claude-code', 15, 'working', 50000, 700000)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (3, 15, 'google/antigravity', 1, 100000, 200000, 'done', NULL)`,
		// 16: Mirror of 15: shipped task (claimed_by='') with live overlapping Antigravity session and session-less Claude run at draw -> claude:mixed
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (16, 1, 16, 'T16', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (22, 1, 'box', 'ag-live-16', 'antigravity', 'google/antigravity', 16, 'working', 50000, 700000)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (4, 16, 'anthropic/claude-code', 1, 100000, 200000, 'done', NULL)`,
		// 17: Shipped task (claimed_by='') where Claude ran at draw and Antigravity took over later -> claude:mixed
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (17, 1, 17, 'T17', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (23, 1, 'box', 'cl-draw-17', 'claude', 'anthropic/claude-code', 17, 'ended', 90000, 150000)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (5, 17, 'anthropic/claude-code', 1, 100000, 150000, 'released', 23)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (6, 17, 'google/antigravity', 1, 500000, 600000, 'done', NULL)`,
		// 18: Upper window boundary inclusive (started_at = assigned_at + 60000 = 160000) -> matched as antigravity:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (18, 1, 18, 'T18', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (7, 18, 'google/antigravity', 1, 160000, 200000, 'done', NULL)`,
		// 19: Upper window boundary exclusive (started_at = assigned_at + 60001 = 160001) -> falls through to unknown, later run does not mark an unattributed row mixed
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (19, 1, 19, 'T19', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (8, 19, 'google/antigravity', 1, 160001, 200000, 'done', NULL)`,
		// 20: Lower window boundary inclusive (ended_at = assigned_at - 60000 = 40000) -> matched as antigravity:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (20, 1, 20, 'T20', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (9, 20, 'google/antigravity', 1, 10000, 40000, 'done', NULL)`,
		// 21: Lower window boundary exclusive (ended_at = assigned_at - 60001 = 39999) -> excluded, falls back to unknown:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (21, 1, 21, 'T21', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (10, 21, 'google/antigravity', 1, 10000, 39999, 'done', NULL)`,
		// 22: Non-thompson ('best') row with conflicting harnesses -> WHERE policy='thompson' preserves 'best'
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (22, 1, 22, 'T22', '', 1, 1, 'google/antigravity', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (24, 1, 'box', 'cl-best-22', 'claude', 'anthropic/claude-code', 22, 'ended', 90000, 120000)`,
		// 23: Non-thompson ('excluded') row with conflicting harnesses -> preserves 'excluded'
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (23, 1, 23, 'T23', '', 1, 1, 'google/antigravity', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (25, 1, 'box', 'cl-excl-23', 'claude', 'anthropic/claude-code', 23, 'ended', 90000, 120000)`,
		// 24: Rule 3 agent_sessions upper edge inclusive (s.started_at = 160000) -> antigravity:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (24, 1, 24, 'T24', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (26, 1, 'box', 'ag-edge-24', 'antigravity', 'google/antigravity', 24, 'ended', 160000, 200000)`,
		// 25: Rule 3 agent_sessions upper edge exclusive (s.started_at = 160001) -> excluded, falls back to unknown:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (25, 1, 25, 'T25', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (27, 1, 'box', 'ag-edge-25', 'antigravity', 'google/antigravity', 25, 'ended', 160001, 200000)`,
		// 26: Rule 3 agent_sessions lower edge inclusive (s.last_seen_at = 40000) -> antigravity:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (26, 1, 26, 'T26', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (28, 1, 'box', 'ag-edge-26', 'antigravity', 'google/antigravity', 26, 'ended', 10000, 40000)`,
		// 27: Rule 3 agent_sessions lower edge exclusive (s.last_seen_at = 39999) -> excluded, falls back to unknown:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (27, 1, 27, 'T27', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (29, 1, 'box', 'ag-edge-27', 'antigravity', 'google/antigravity', 27, 'ended', 10000, 39999)`,
		// 28: Mixed-run conflicting lower edge inclusive (r.ended_at = 40000) -> claude:mixed
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (28, 1, 28, 'T28', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (11, 28, 'anthropic/claude-code', 1, 100000, 150000, 'done', NULL)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (12, 28, 'google/antigravity', 1, 10000, 40000, 'released', NULL)`,
		// 29: Mixed-run conflicting lower edge exclusive (r.ended_at = 39999) -> claude:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (29, 1, 29, 'T29', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (13, 29, 'anthropic/claude-code', 1, 100000, 150000, 'done', NULL)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (14, 29, 'google/antigravity', 1, 10000, 39999, 'released', NULL)`,
		// 30: Mixed-session conflicting upper edge inclusive (s.started_at = 160000) -> claude:mixed
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (30, 1, 30, 'T30', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (15, 30, 'anthropic/claude-code', 1, 100000, 150000, 'done', NULL)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (30, 1, 'box', 'ag-mix-30', 'antigravity', 'google/antigravity', 30, 'ended', 160000, 200000)`,
		// 31: Mixed-session conflicting upper edge exclusive (s.started_at = 160001) -> claude:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (31, 1, 31, 'T31', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (16, 31, 'anthropic/claude-code', 1, 100000, 150000, 'done', NULL)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (31, 1, 'box', 'ag-mix-31', 'antigravity', 'google/antigravity', 31, 'ended', 160001, 200000)`,
		// 32: Mixed-session conflicting lower edge inclusive (s.last_seen_at = 40000) -> claude:mixed
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (32, 1, 32, 'T32', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (17, 32, 'anthropic/claude-code', 1, 100000, 150000, 'done', NULL)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (32, 1, 'box', 'ag-mix-32', 'antigravity', 'google/antigravity', 32, 'ended', 10000, 40000)`,
		// 33: Mixed-session conflicting lower edge exclusive (s.last_seen_at = 39999) -> claude:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (33, 1, 33, 'T33', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (18, 33, 'anthropic/claude-code', 1, 100000, 150000, 'done', NULL)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (33, 1, 'box', 'ag-mix-33', 'antigravity', 'google/antigravity', 33, 'ended', 10000, 39999)`,
		// Dedicated unrelated tasks B1 (100) and B2 (101) for session-move tests 34-36.
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (100, 1, 100, 'OtherB1', '', 1, 1, '', 0, 0)`,
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (101, 1, 101, 'OtherB2', '', 1, 1, '', 0, 0)`,
		// 34: Antigravity session claimed issue 34 at draw time then moved to issue 100 (agent_sessions.issue_id overwritten to 100), no agent_runs -> recovered via session_events as antigravity:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (34, 1, 34, 'T34', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (34, 1, 'box', 'ag-moved-34', 'antigravity', 'google/antigravity', 100, 'ended', 90000, 600000)`,
		`INSERT INTO session_events(session_id, kind, ref_type, ref_id, created_at) VALUES (34, 'claimed', 'issue', 34, 95000)`,
		`INSERT INTO session_events(session_id, kind, ref_type, ref_id, created_at) VALUES (34, 'claimed', 'issue', 100, 500000)`,
		// 35: Antigravity session was live on issue 100 at draw time and later claimed issue 35 (overwriting agent_sessions.issue_id=35), while Claude claimed 35 at draw time and moved to issue 101 -> harness claude, marked mixed
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (35, 1, 35, 'T35', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (35, 1, 'box', 'ag-later-35', 'antigravity', 'google/antigravity', 35, 'ended', 50000, 600000)`,
		`INSERT INTO session_events(session_id, kind, ref_type, ref_id, created_at) VALUES (35, 'claimed', 'issue', 100, 50000)`,
		`INSERT INTO session_events(session_id, kind, ref_type, ref_id, created_at) VALUES (35, 'claimed', 'issue', 35, 500000)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (36, 1, 'box', 'cl-draw-35', 'claude', 'anthropic/claude-code', 101, 'ended', 90000, 400000)`,
		`INSERT INTO session_events(session_id, kind, ref_type, ref_id, created_at) VALUES (36, 'claimed', 'issue', 35, 95000)`,
		`INSERT INTO session_events(session_id, kind, ref_type, ref_id, created_at) VALUES (36, 'claimed', 'issue', 101, 300000)`,
		// 36: Antigravity session was live on issue 100 at draw time and only claimed issue 36 well after draw (500000), no other session -> does NOT steal draw harness as antigravity:thompson; falls through to unknown:thompson (evidence-free rows are never marked mixed)
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (36, 1, 36, 'T36', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (37, 1, 'box', 'ag-later-36', 'antigravity', 'google/antigravity', 36, 'ended', 50000, 600000)`,
		`INSERT INTO session_events(session_id, kind, ref_type, ref_id, created_at) VALUES (37, 'claimed', 'issue', 100, 50000)`,
		`INSERT INTO session_events(session_id, kind, ref_type, ref_id, created_at) VALUES (37, 'claimed', 'issue', 36, 500000)`,
		// 37-42: the trial window closes at issues.resolved_at (200000 here); evidence from
		// another harness that began after resolution is not a takeover during the trial.
		// 37: Claude ran at draw, task resolved, Codex follow-up run ten days later -> claude:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at, resolved_at) VALUES (37, 1, 37, 'T37', '', 1, 1, '', 0, 0, 200000)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (19, 37, 'anthropic/claude-code', 1, 100000, 150000, 'done', NULL)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (20, 37, 'openai/codex', 1, 864100000, 864200000, 'done', NULL)`,
		// 38: Claude ran at draw, Antigravity run started at resolved_at (inclusive) -> claude:mixed
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at, resolved_at) VALUES (38, 1, 38, 'T38', '', 1, 1, '', 0, 0, 200000)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (21, 38, 'anthropic/claude-code', 1, 100000, 150000, 'released', NULL)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (22, 38, 'google/antigravity', 1, 200000, 210000, 'done', NULL)`,
		// 39: Claude ran at draw, resolved task re-claimed by Codex after resolution -> claude:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, claimed_at, created_at, updated_at, resolved_at) VALUES (39, 1, 39, 'T39', '', 1, 1, 'openai/codex', 864100000, 0, 0, 200000)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (23, 39, 'anthropic/claude-code', 1, 100000, 150000, 'done', NULL)`,
		// 40: Claude ran at draw, Codex claim taken before resolution and still held -> claude:mixed
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, claimed_at, created_at, updated_at, resolved_at) VALUES (40, 1, 40, 'T40', '', 1, 1, 'openai/codex', 180000, 0, 0, 200000)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (24, 40, 'anthropic/claude-code', 1, 100000, 150000, 'released', NULL)`,
		// 41: Claude session claimed at draw, Antigravity session claimed after resolution -> claude:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at, resolved_at) VALUES (41, 1, 41, 'T41', '', 1, 1, '', 0, 0, 200000)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (38, 1, 'box', 'cl-draw-41', 'claude', 'anthropic/claude-code', 41, 'ended', 90000, 150000)`,
		`INSERT INTO session_events(session_id, kind, ref_type, ref_id, created_at) VALUES (38, 'claimed', 'issue', 41, 95000)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (39, 1, 'box', 'ag-after-41', 'antigravity', 'google/antigravity', 41, 'ended', 800000, 1000000)`,
		`INSERT INTO session_events(session_id, kind, ref_type, ref_id, created_at) VALUES (39, 'claimed', 'issue', 41, 900000)`,
		// 42: Claude session claimed at draw, Antigravity session claimed before resolution -> claude:mixed
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at, resolved_at) VALUES (42, 1, 42, 'T42', '', 1, 1, '', 0, 0, 200000)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (40, 1, 'box', 'cl-draw-42', 'claude', 'anthropic/claude-code', 42, 'ended', 90000, 150000)`,
		`INSERT INTO session_events(session_id, kind, ref_type, ref_id, created_at) VALUES (40, 'claimed', 'issue', 42, 95000)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (41, 1, 'box', 'ag-before-42', 'antigravity', 'google/antigravity', 42, 'ended', 170000, 300000)`,
		`INSERT INTO session_events(session_id, kind, ref_type, ref_id, created_at) VALUES (41, 'claimed', 'issue', 42, 180000)`,
		// 43-46: the claimed_by fallback only counts a claim that began by the draw
		// (claimed_at <= assigned_at + 60000, and not after resolution); no other evidence.
		// 43: resolved task re-claimed by Antigravity after resolution -> unknown:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, claimed_at, created_at, updated_at, resolved_at) VALUES (43, 1, 43, 'T43', '', 1, 1, 'google/antigravity', 864100000, 0, 0, 200000)`,
		// 44: open task claimed by Codex well after the draw (claimed_at 160001, one past the slack) -> unknown:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, claimed_at, created_at, updated_at) VALUES (44, 1, 44, 'T44', '', 1, 1, 'openai/codex', 160001, 0, 0)`,
		// 45: open task claimed by Codex at the upper slack edge (claimed_at 160000, inclusive) -> codex:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, claimed_at, created_at, updated_at) VALUES (45, 1, 45, 'T45', '', 1, 1, 'openai/codex', 160000, 0, 0)`,
		// 46: claimed_by with no claimed_at (when the claim began is unknown) -> unknown:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (46, 1, 46, 'T46', '', 1, 1, 'google/antigravity', 0, 0)`,
		// 47: bare 'mcp' transport label in claimed_by carries no harness identity -> unknown:thompson (not 'other')
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, claimed_at, created_at, updated_at) VALUES (47, 1, 47, 'T47', '', 1, 1, 'mcp', 95000, 0, 0)`,
		// 48: Claude draw with overlapping session-less bare 'mcp' run -> claude:thompson (not 'mixed')
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (48, 1, 48, 'T48', '', 1, 1, 'mcp', 0, 0)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (25, 48, 'anthropic/claude-code', 1, 100000, 150000, 'done', NULL)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (26, 48, 'mcp', 1, 110000, 140000, 'done', NULL)`,
		// 49: Antigravity CLI session running with agent/claimed_by='anthropic/claude-code' -> antigravity:thompson (not falsely marked 'mixed' by claimed_by)
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, claimed_at, created_at, updated_at) VALUES (49, 1, 49, 'T49', '', 1, 1, 'anthropic/claude-code', 95000, 0, 0)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (42, 1, 'box', 'ag-cl-49', 'antigravity', 'anthropic/claude-code', 49, 'ended', 90000, 150000)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (27, 49, 'anthropic/claude-code', 1, 100000, 150000, 'done', 42)`,
		// 50: session-less bare 'mcp' run does not block fallback to overlapping Codex session -> codex:thompson
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, claimed_by, created_at, updated_at) VALUES (50, 1, 50, 'T50', '', 1, 1, '', 0, 0)`,
		`INSERT INTO agent_runs(id, issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (28, 50, 'mcp', 1, 100000, 150000, 'done', NULL)`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, cli, agent, issue_id, state, started_at, last_seen_at) VALUES (43, 1, 'box', 'cx-50', 'codex', 'openai/codex', 50, 'ended', 90000, 150000)`,
	}
	for n := 1; n <= 7; n++ {
		qs = append(qs, fmt.Sprintf(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at) VALUES (%d, 'scouts', 'thompson', 100)`, n))
	}
	for n := 8; n <= 21; n++ {
		qs = append(qs, fmt.Sprintf(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at) VALUES (%d, 'scouts', 'thompson', 100000)`, n))
	}
	qs = append(qs,
		`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at) VALUES (22, 'scouts', 'best', 100000)`,
		`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at) VALUES (23, 'none', 'excluded', 100000)`,
	)
	for n := 24; n <= 50; n++ {
		qs = append(qs, fmt.Sprintf(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at) VALUES (%d, 'scouts', 'thompson', 100000)`, n))
	}
	for _, q := range qs {
		if _, err := d.W.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// Run the entire migration (ALTER TABLE + CREATE INDEX + backfill UPDATEs) on populated rows.
	if _, err := d.W.ExecContext(ctx, string(body)); err != nil {
		t.Fatal(err)
	}
	want := "1=claude:thompson, 2=antigravity:thompson, 3=antigravity:thompson, 4=gemini-cli:thompson, 5=codex:thompson, 6=other:thompson, 7=unknown:thompson, 8=antigravity:thompson, 9=claude:mixed, 10=claude:mixed, 11=antigravity:thompson, 12=claude:mixed, 13=claude:thompson, 14=antigravity:thompson, 15=antigravity:mixed, 16=claude:mixed, 17=claude:mixed, 18=antigravity:thompson, 19=unknown:thompson, 20=antigravity:thompson, 21=unknown:thompson, 22=claude:best, 23=claude:excluded, 24=antigravity:thompson, 25=unknown:thompson, 26=antigravity:thompson, 27=unknown:thompson, 28=claude:mixed, 29=claude:thompson, 30=claude:mixed, 31=claude:thompson, 32=claude:mixed, 33=claude:thompson, 34=antigravity:thompson, 35=claude:mixed, 36=unknown:thompson, 37=claude:thompson, 38=claude:mixed, 39=claude:thompson, 40=claude:mixed, 41=claude:thompson, 42=claude:mixed, 43=unknown:thompson, 44=unknown:thompson, 45=codex:thompson, 46=unknown:thompson, 47=unknown:thompson, 48=claude:thompson, 49=antigravity:thompson, 50=codex:thompson"
	readBack := func() string {
		var got string
		if err := d.W.QueryRowContext(ctx, `SELECT group_concat(issue_id || '=' || harness || ':' || policy, ', ') FROM (SELECT issue_id, harness, policy FROM delegation_assignments ORDER BY issue_id)`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := readBack(); got != want {
		t.Errorf("backfilled rows = %q\n             want %q", got, want)
	}
	// Re-running the backfill UPDATEs is idempotent and preserves already-populated harness values
	// (WHERE harness = '' guard) even if a non-thompson row's fallback inputs change.
	if _, err := d.W.ExecContext(ctx, `UPDATE issues SET claimed_by = 'openai/codex' WHERE id = 22`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.W.ExecContext(ctx, backfillSQL); err != nil {
		t.Fatal(err)
	}
	if got := readBack(); got != want {
		t.Errorf("after re-run = %q\n          want %q", got, want)
	}
	// Confirm both indexes were created by the migration.
	for _, wantIdx := range []string{"agent_sessions_issue", "session_events_issue_claim"} {
		var idxName string
		if err := d.W.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name=?`, wantIdx).Scan(&idxName); err != nil || idxName != wantIdx {
			t.Errorf("%s index = %q, err=%v", wantIdx, idxName, err)
		}
	}
}
