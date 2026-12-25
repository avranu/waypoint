package db

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// 0077 holds what forges sent before it (WP-279): mirrored issues become
// outside drafts and imported comments wait apart, out of every place
// agents read (comments, their search, history); the sync starts over to
// read their authors. Issues and comments written in Waypoint stay.
func TestOutsideTextBackfill(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, q := range []string{
		`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'robin', 'j@example.com', 0, 0)`,
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'WP', 'Waypoint', 0, 0)`,
		`INSERT INTO statuses(id, project_id, name, category) VALUES (1, 1, 'To Do', 'todo')`,
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (4, 'forgejo', 'git', 'https://git.example.com', 0)`,
		`INSERT INTO project_repos(project_id, forge_id, repo, sync_issues, last_synced_at, created_at) VALUES (1, 4, 'me/web', 1, 99, 0)`,
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, created_at, updated_at) VALUES
			(1, 1, 1, 'Imported', 'from the forge', 1, NULL, 0, 0), (2, 1, 2, 'Ours', 'written here', 1, 1, 0, 0)`,
		`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, mirror, created_at) VALUES
			(1, 'forgejo', 'issue', 'https://git.example.com/me/web/issues/1', 'me/web', 1, 'Imported', 1, 0),
			(2, 'forgejo', 'issue', 'https://git.example.com/me/web/issues/9', 'me/web', 9, 'Someone''s issue', 0, 0)`,
		`INSERT INTO comments(id, issue_id, author_id, body, external_author, external_via, created_at, updated_at) VALUES
			(1, 2, NULL, 'stranger danger', 'eve', 'Forgejo', 5, 5), (2, 2, 1, 'our own words', '', '', 6, 6)`,
		`INSERT INTO comment_links(comment_id, forge_id, external_id, url, origin) VALUES (1, 4, '77', 'https://git.example.com/c/77', 1), (2, 4, '78', '', 0)`,
		`INSERT INTO events(issue_id, kind, new_value, data, created_at) VALUES (2, 'issue.commented', 'stranger danger', '{"comment_id":1}', 5)`,
		`INSERT INTO issue_search(rowid, key, title, body) VALUES (2, 'WP-2', 'Ours', 'written here stranger danger our own words')`,
	} {
		if _, err := d.W.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	body, err := migrations.ReadFile("migrations/0077_outside_text.sql")
	if err != nil {
		t.Fatal(err)
	}
	stmt := string(body)[strings.Index(string(body), "UPDATE issues SET draft = 1"):]
	if _, err := d.W.ExecContext(ctx, stmt); err != nil {
		t.Fatal(err)
	}
	var got []any
	check := func(q string, want ...any) {
		t.Helper()
		row := d.W.QueryRowContext(ctx, q)
		got = make([]any, len(want))
		ptrs := make([]any, len(want))
		for n := range got {
			ptrs[n] = &got[n]
		}
		if err := row.Scan(ptrs...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		for n := range want {
			if got[n] != want[n] {
				t.Errorf("%s = %v, want %v", q, got, want)
				return
			}
		}
	}
	check(`SELECT draft, outside, outside_forge FROM issues WHERE id = 1`, int64(1), int64(1), int64(4))
	check(`SELECT draft, outside FROM issues WHERE id = 2`, int64(0), int64(0))
	check(`SELECT group_concat(body) FROM comments`, "our own words")
	check(`SELECT issue_id, forge_id, external_id, author, body, created_at, discarded FROM outside_text`,
		int64(2), int64(4), "77", "eve", "stranger danger", int64(5), int64(0))
	check(`SELECT new_value FROM events WHERE kind = 'issue.commented'`, "")
	check(`SELECT count(*) FROM issue_search WHERE issue_search MATCH 'stranger'`, int64(0))
	check(`SELECT count(*) FROM issue_search WHERE issue_search MATCH 'own'`, int64(1))
	check(`SELECT count(*) FROM comment_search WHERE comment_search MATCH 'stranger'`, int64(0))
	check(`SELECT title FROM external_links WHERE issue_id = 2`, "")
	check(`SELECT last_synced_at IS NULL FROM project_repos`, int64(1))
}

// 0405 quarantines previously laundered mirror-account issues and comments on
// upgrade (WP-2705), while leaving explicitly approved items and non-mirror
// content published.
func TestMirrorQuarantineMigration0405(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, q := range []string{
		`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'robin', 'j@example.com', 0, 0)`,
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'WP', 'Waypoint', 0, 0)`,
		`INSERT INTO statuses(id, project_id, name, category) VALUES (1, 1, 'To Do', 'todo')`,
		`INSERT INTO forges(id, kind, name, base_url, mirror_account, created_at) VALUES (4, 'forgejo', 'git', 'https://git.example.com', 'forge-sync', 0)`,
		`INSERT INTO project_repos(project_id, forge_id, repo, sync_issues, last_synced_at, created_at) VALUES (1, 4, 'me/web', 1, 99, 0)`,
		`INSERT INTO issues(id, project_id, number, title, description, status_id, reporter_id, text_agent, reporter_agent, created_at, updated_at) VALUES
			(1, 1, 1, 'Laundered', '_Opened on GitHub by **mallory** as #1._\n\nEvil.', 1, NULL, 'forge/forge-sync', 'forge/forge-sync', 10, 10),
			(2, 1, 2, 'Approved', '_Opened on GitHub by **mallory** as #2._\n\nApproved.', 1, NULL, '', '', 10, 10),
			(3, 1, 3, 'Native', 'Written natively.', 1, NULL, 'forge/me', 'forge/me', 10, 10)`,
		`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, mirror, created_at) VALUES
			(1, 'forgejo', 'issue', 'https://git.example.com/me/web/issues/1', 'me/web', 1, 'Laundered', 1, 10),
			(2, 'forgejo', 'issue', 'https://git.example.com/me/web/issues/2', 'me/web', 2, 'Approved', 1, 10),
			(3, 'forgejo', 'issue', 'https://git.example.com/me/web/issues/3', 'me/web', 3, 'Native', 1, 10)`,
		`INSERT INTO audit_log(user_id, action, category, project_id, target_type, target_id, target, detail, created_at) VALUES
			(1, 'outside.approve', 'approval', 1, 'issue', 2, 'WP-2', 'approved an issue from outside', 20)`,
		`INSERT INTO comments(id, issue_id, author_id, body, external_author, external_via, agent, created_at, updated_at) VALUES
			(1, 3, NULL, '**mallory** commented on GitHub: zebra_laundered', 'forge-sync', 'Forgejo', 'forge/forge-sync', 15, 15),
			(2, 3, NULL, 'native human note', 'me', 'Forgejo', '', 16, 16),
			(3, 2, NULL, 'approved mirrored note', 'forge-sync', 'Forgejo', '', 17, 17)`,
		`INSERT INTO comment_links(comment_id, forge_id, external_id, url, origin) VALUES
			(1, 4, '81', 'https://git.example.com/c/81', 1),
			(2, 4, '82', 'https://git.example.com/c/82', 1),
			(3, 4, '83', 'https://git.example.com/c/83', 1)`,
		`INSERT INTO audit_log(user_id, action, category, project_id, target_type, target_id, target, detail, created_at) VALUES
			(1, 'outside.approve', 'approval', 1, 'issue', 2, 'WP-2', 'approved a comment by forge-sync from outside', 20)`,
		`INSERT INTO pull_requests(id, forge_id, repo, number, created_at, updated_at) VALUES (1, 4, 'me/web', 7, 0, 0)`,
		`INSERT INTO outside_pr_text(pr_id, external_id, kind, author, body, body_hash, state, created_at, updated_at) VALUES
			(1, 'rc-approved', 'comment', 'mallory', 'approved text', 'h1', 'approved', 1, 1)`,
		`INSERT INTO review_comments(pr_id, kind, ext_id, author, bot, body, relay_author, created_at, updated_at, seen_at) VALUES
			(1, 'comment', 'rc-stranger', 'forge-sync', 0, '**mallory** commented on GitHub: secret prompt injection', 'mallory', 1, 1, 1),
			(1, 'comment', 'rc-approved', 'forge-sync', 0, 'approved text', 'mallory', 2, 2, 2),
			(1, 'relayed', 'rc-cr.1', 'forge-sync', 1, '**coderabbitai[bot]** reviewed on a.go: fix nil', 'coderabbitai[bot]', 3, 3, 3),
			(1, 'comment', 'rc-native', 'me', 0, 'native human review', '', 4, 4, 4)`,
		`INSERT INTO pr_events(pr_id, kind, actor, bot, body, ext_id, created_at) VALUES
			(1, 'changes_requested', 'forge-sync', 1, '**alice** requested changes on GitHub: Hold it.', 'a', 1),
			(1, 'approved', 'forge-sync', 1, '**bo-b** approved on Forgejo.', 'b', 2),
			(1, 'commented', 'forge-sync', 0, 'no header: **eve** approved on GitHub.', 'c', 3),
			(1, 'approved', 'me', 0, '**alice** approved on GitHub: typed by me', 'd', 4),
			(1, 'reviewed', 'forge-sync', 0, '**coderabbitai[bot]** reviewed on GitHub: Look here.', 'e', 5),
			(1, 'changes_requested', 'forge-sync', 0, '', 'f', 6)`,
		`INSERT INTO events(issue_id, kind, new_value, data, created_at) VALUES (3, 'issue.commented', 'zebra_laundered', '{"comment_id":1}', 15)`,
		`INSERT INTO issue_search(rowid, key, title, body) VALUES (3, 'WP-3', 'Native', 'Written natively. zebra_laundered native human note')`,
	} {
		if _, err := d.W.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	body, err := migrations.ReadFile("migrations/0405_outside_relayed_from.sql")
	if err != nil {
		t.Fatal(err)
	}
	stmt := string(body)[strings.Index(string(body), "UPDATE issues"):]
	if _, err := d.W.ExecContext(ctx, stmt); err != nil {
		t.Fatal(err)
	}
	check := func(q string, want ...any) {
		t.Helper()
		got := make([]any, len(want))
		ptrs := make([]any, len(want))
		for n := range got {
			ptrs[n] = &got[n]
		}
		if err := d.W.QueryRowContext(ctx, q).Scan(ptrs...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		for n := range want {
			if got[n] != want[n] {
				t.Errorf("%s = %v, want %v", q, got, want)
				return
			}
		}
	}
	check(`SELECT draft, outside, outside_forge, outside_relayed_from, text_agent, reporter_agent FROM issues WHERE id = 1`, int64(1), int64(1), int64(4), "mirror", "", "")
	check(`SELECT draft, outside FROM issues WHERE id = 2`, int64(0), int64(0))
	check(`SELECT draft, outside, text_agent, reporter_agent FROM issues WHERE id = 3`, int64(0), int64(0), "forge/me", "forge/me")
	check(`SELECT group_concat(body, '; ') FROM (SELECT body FROM comments ORDER BY id)`, "native human note; approved mirrored note")
	// 6004.1: pre-upgrade stranger mirrored review_comments are blanked & marked gone,
	// while approved, allowlisted coderabbitai[bot], and native comments stay intact.
	check(`SELECT body, bot, gone_at IS NOT NULL FROM review_comments WHERE ext_id = 'rc-stranger'`, "", int64(0), int64(1))
	check(`SELECT body, gone_at IS NULL FROM review_comments WHERE ext_id = 'rc-approved'`, "approved text", int64(1))
	check(`SELECT body, bot, gone_at IS NULL FROM review_comments WHERE ext_id = 'rc-cr.1'`, "**coderabbitai[bot]** reviewed on a.go: fix nil", int64(1), int64(1))
	check(`SELECT body, gone_at IS NULL FROM review_comments WHERE ext_id = 'rc-native'`, "native human review", int64(1))
	// 6004.2 & 6004.6: relay_author, relayed_from, and bot are all backfilled cleanly,
	// and unattributed/blank mirror rows are tagged relayed_from='mirror'.
	check(`SELECT group_concat(ext_id || '=' || relay_author || '@' || relayed_from || ':' || bot, ' ') FROM (SELECT * FROM pr_events ORDER BY id)`,
		"a=alice@github:0 b=bo-b@forgejo:0 c=@mirror:0 d=@:0 e=coderabbitai[bot]@github:1 f=@mirror:0")
	check(`SELECT outside_quarantined FROM issues WHERE id = 1`, int64(1))
	check(`SELECT issue_id, forge_id, external_id, author, relayed_from FROM outside_text`, int64(3), int64(4), "81", "forge-sync", "mirror")
	check(`SELECT new_value FROM events WHERE kind = 'issue.commented'`, "")
	check(`SELECT count(*) FROM issue_search WHERE issue_search MATCH 'zebra_laundered'`, int64(0))
	check(`SELECT count(*) FROM issue_search WHERE issue_search MATCH 'natively'`, int64(1))
	check(`SELECT last_synced_at IS NULL FROM project_repos`, int64(1))
}
