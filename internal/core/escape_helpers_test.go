package core

import (
	"strings"
	"testing"
	"time"
)

type escapeEnv struct {
	*env
	forge int64
	proj  *Project
}

func newEscapeEnv(t *testing.T) *escapeEnv {
	t.Helper()
	e := newEnv(t)
	p := e.project(e.admin, "Alpha", "kanban")
	res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO forges(kind, name, base_url, token, created_at) VALUES ('forgejo','F','http://f.test','x',1)`)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return &escapeEnv{env: e, forge: id, proj: p}
}

// mergedPR adds a merged pull request, returning its id.
func (e *escapeEnv) mergedPR(t *testing.T, n int, at time.Time, merge string) int64 {
	t.Helper()
	res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO pull_requests(forge_id, repo, number, url, state, merge_sha, merged_at, created_at, updated_at)
		VALUES (?, 'o/r', ?, ?, 'merged', ?, ?, ?, ?)`, e.forge, n, "http://f.test/o/r/pulls/"+itoa(n), merge, at.UnixMilli(), at.UnixMilli(), at.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func (e *escapeEnv) bug(t *testing.T, title string, pr int) *IssueDetail {
	t.Helper()
	i := e.issue(e.admin, IssueInput{Project: e.proj.Key, Title: title, Type: "bug"})
	if pr > 0 {
		e.link(t, i.ID, pr)
	}
	return i
}

func (e *escapeEnv) link(t *testing.T, issue int64, pr int) {
	t.Helper()
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
		VALUES (?, 'forgejo', 'pull', ?, 'o/r', ?, 't', 'merged', 1)`, issue, "http://f.test/o/r/pulls/"+itoa(pr), pr); err != nil {
		t.Fatal(err)
	}
}

// planOf returns the EXPLAIN QUERY PLAN detail lines of a query.
func (e *escapeEnv) planOf(t *testing.T, q string, args ...any) []string {
	t.Helper()
	rows, err := e.s.db.R.QueryContext(e.ctx, "EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// scansBigTable: a plan line that reads all of pull_requests or
// external_links, by alias or name, with or without an index. A bare scan
// prints as just "SCAN p".
func scansBigTable(detail string) bool {
	return scansAny(detail, "p", "el", "pull_requests", "external_links")
}

// scansCollectorTable is scansBigTable plus the tables the hourly collector
// queries read: issues, the fix tables (and prepDoneTasks's op alias) and usage_machines.
func scansCollectorTable(detail string) bool {
	return scansAny(detail, "p", "op", "el", "i", "ft", "fp", "m", "f", "pull_requests", "external_links", "issues", "fix_traces", "fix_proofs", "usage_machines", "session_fact_files")
}

func scansAny(detail string, tables ...string) bool {
	for _, tbl := range tables {
		if detail == "SCAN "+tbl || strings.HasPrefix(detail, "SCAN "+tbl+" ") {
			return true
		}
	}
	return false
}

func TestScansBigTable(t *testing.T) {
	for d, want := range map[string]bool{"SCAN p": true, "SCAN el": true, "SCAN p USING INDEX x": true, "SCAN pull_requests AS p": true,
		"SCAN (subquery-1)": false, "SCAN ft": false, "SEARCH p USING INTEGER PRIMARY KEY (rowid=?)": false, "SCAN pending": false} {
		if scansBigTable(d) != want {
			t.Errorf("scansBigTable(%q) = %v", d, !want)
		}
	}
	for d, want := range map[string]bool{"SCAN ft": true, "SCAN i": true, "SCAN issues AS i": true, "SCAN fp USING INDEX x": true, "SCAN p": true,
		"SCAN (subquery-1)": false, "SCAN ix": false, "SEARCH i USING INTEGER PRIMARY KEY (rowid=?)": false} {
		if scansCollectorTable(d) != want {
			t.Errorf("scansCollectorTable(%q) = %v", d, !want)
		}
	}
}

func TestLinkedMergedPRQueryUsesIndexes(t *testing.T) {
	e := newEscapeEnv(t)
	for _, d := range e.planOf(t, linkedMergedPRSQL, 1, "u") {
		t.Logf("linked merged pr: %s", d)
		if strings.Contains(d, "AUTOMATIC") && (strings.HasPrefix(d, "SEARCH p ") || strings.HasPrefix(d, "SEARCH el ")) {
			t.Errorf("linked merged pr: builds an index on the fly: %s", d)
		}
		if strings.HasPrefix(d, "SEARCH p USING INDEX pull_requests_repo_number") && strings.Contains(d, "(repo=?)") {
			t.Errorf("linked merged pr: walks a repo's pull requests per link: %s", d)
		}
		if scansBigTable(d) {
			t.Errorf("linked merged pr: full scan in plan: %s", d)
		}
	}
}

// TestEscapesDueMultiRepoProjectMatchesEachCheckout proves WP-2516: when one
// project holds multiple repos on a runner (and an unmounted repo with older
// fixes), EscapesDue and EscapeProofsDue return every mounted repo paired with
// its own checkout directory and do not starve them behind unmounted repos.
func TestEscapesDueMultiRepoProjectMatchesEachCheckout(t *testing.T) {
	e := newEscapeEnv(t)
	now := e.clockNow()
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runners(owner_id, name, allowed_dirs, online, last_seen_at, created_at)
		VALUES (?, 'runner1', '["/src"]', 1, ?, ?)`, e.admin.User.ID, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// Two distinct repo checkouts under the SAME project on runner1, plus a
	// legacy repo-less session row that must not broaden the query to unmounted repos.
	for i, s := range []struct {
		repo, cwd string
		at        int64
	}{
		{"", "/src/legacy-no-repo", now.Add(-2 * time.Hour).UnixMilli()},
		{"o/alpha", "/src/alpha", now.UnixMilli()},
		{"o/beta", "/src/beta", now.Add(-time.Hour).UnixMilli()},
	} {
		if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cwd, repo, worktree, project_id, started_at, last_seen_at)
			VALUES (?, 'runner1', ?, ?, ?, 0, ?, ?, ?)`, e.admin.User.ID, "cli-"+itoa(i), s.cwd, s.repo, e.proj.ID, s.at, s.at); err != nil {
			t.Fatal(err)
		}
	}

	addFix := func(repo string, num int, at time.Time) int64 {
		url := "http://f.test/" + repo + "/pulls/" + itoa(num)
		res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO pull_requests(forge_id, repo, number, url, state, merge_sha, merged_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'merged', ?, ?, ?, ?)`, e.forge, repo, num, url, "sha"+itoa(num), at.UnixMilli(), at.UnixMilli(), at.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		pr, _ := res.LastInsertId()
		bug := e.issue(e.admin, IssueInput{Project: e.proj.Key, Title: "bug " + repo + " " + itoa(num), Type: "bug"})
		if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
			VALUES (?, 'forgejo', 'pull', ?, ?, ?, 't', 'merged', 1)`, bug.ID, url, repo, num); err != nil {
			t.Fatal(err)
		}
		return pr
	}

	addFix("o/unmounted", 1, now.Add(-10*time.Hour))
	alphaPR := addFix("o/alpha", 2, now.Add(-2*time.Hour))
	betaPR := addFix("o/beta", 3, now.Add(-3*time.Hour))

	due, err := e.s.EscapesDue(e.ctx, e.admin, "runner1", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	gotDir := map[string]string{}
	for _, d := range due {
		gotDir[d.Repo] = d.Dir
	}
	if len(due) != 2 || gotDir["o/alpha"] != "/src/alpha" || gotDir["o/beta"] != "/src/beta" {
		t.Fatalf("EscapesDue = %+v (dirs %v), want o/alpha->/src/alpha and o/beta->/src/beta without o/unmounted", due, gotDir)
	}

	// Trace all three and verify EscapeProofsDue also returns both mounted repos
	// with their exact checkouts and excludes o/unmounted.
	for _, x := range []struct {
		pr  int64
		sha string
	}{{alphaPR, "sha2"}, {betaPR, "sha3"}} {
		if err := e.s.RecordFixTrace(e.ctx, e.admin, FixTraceInput{PR: x.pr, Machine: "runner1", TriedMerge: x.sha, Commit: x.sha, Method: "szz"}); err != nil {
			t.Fatal(err)
		}
	}
	unmPR := addFix("o/unmounted", 4, now.Add(-1*time.Hour))
	if err := e.s.RecordFixTrace(e.ctx, e.admin, FixTraceInput{PR: unmPR, Machine: "other", TriedMerge: "sha4", Commit: "sha4", Method: "szz"}); err != nil {
		t.Fatal(err)
	}
	pdue, err := e.s.EscapeProofsDue(e.ctx, e.admin, "runner1", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	gotProofDir := map[string]string{}
	for _, d := range pdue {
		gotProofDir[d.Repo] = d.Dir
	}
	if len(pdue) != 2 || gotProofDir["o/alpha"] != "/src/alpha" || gotProofDir["o/beta"] != "/src/beta" {
		t.Fatalf("EscapeProofsDue = %+v (dirs %v), want both mounted repos only", pdue, gotProofDir)
	}
}
