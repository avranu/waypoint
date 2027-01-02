package escape

import (
	"strings"
	"testing"
	"time"
)

// planOf returns the EXPLAIN QUERY PLAN detail lines of a query.
func (r *rig) planOf(t *testing.T, q string, args ...any) []string {
	t.Helper()
	rows, err := r.K.DB.R.QueryContext(r.Ctx, "EXPLAIN QUERY PLAN "+q, args...)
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

func scansAny(detail string, tables ...string) bool {
	for _, tbl := range tables {
		if detail == "SCAN "+tbl || strings.HasPrefix(detail, "SCAN "+tbl+" ") {
			return true
		}
	}
	return false
}

func scansBigTable(detail string) bool {
	return scansAny(detail, "p", "el", "pull_requests", "external_links")
}

// assertNoFullScan fails when a plan reads all of pull_requests or
// external_links (WP-999: the due query scanned every pull request per project).
func (r *rig) assertNoFullScan(t *testing.T, name, q string, args ...any) {
	t.Helper()
	for _, d := range r.planOf(t, q, args...) {
		t.Logf("%s: %s", name, d)
		if strings.Contains(d, "AUTOMATIC") && (strings.HasPrefix(d, "SEARCH p ") || strings.HasPrefix(d, "SEARCH el ")) {
			t.Errorf("%s: builds an index on the fly: %s", name, d)
		}
		if strings.HasPrefix(d, "SEARCH p USING INDEX pull_requests_repo_number") && strings.Contains(d, "(repo=?)") {
			t.Errorf("%s: walks a repo's pull requests per link: %s", name, d)
		}
		if scansBigTable(d) {
			t.Errorf("%s: full scan in plan: %s", name, d)
		}
	}
}

func TestEscapesDueQueryUsesIndexes(t *testing.T) {
	r := newRig(t)
	r.assertNoFullScan(t, "due", escapesDueSQL(""), r.proj.ID)
	r.assertNoFullScan(t, "due by repo", escapesDueSQL(escapeRepoSQL), r.proj.ID, "o/r")
}

// WP-2897: escapesDueSQL must use the partial issues_project_bug index rather
// than scanning every issue in project_id via issues_project_status, both
// before and after ANALYZE.
func TestEscapesDueQueryUsesBugPartialIndex(t *testing.T) {
	r := newRig(t)
	var todoStatus int64
	if err := r.K.DB.R.QueryRowContext(r.Ctx, `SELECT id FROM statuses WHERE project_id = ? ORDER BY position LIMIT 1`, r.proj.ID).Scan(&todoStatus); err != nil {
		t.Fatal(err)
	}
	if _, err := r.K.DB.W.ExecContext(r.Ctx, `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 500)
		INSERT INTO issues(project_id, number, type, title, status_id, reporter_id, created_at, updated_at)
		SELECT ?, x, 'task', 'Task ' || x, ?, ?, 1000, 1000 FROM n`, r.proj.ID, todoStatus, r.admin.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.K.DB.W.ExecContext(r.Ctx, `WITH RECURSIVE n(x) AS (SELECT 501 UNION ALL SELECT x+1 FROM n WHERE x < 505)
		INSERT INTO issues(project_id, number, type, title, status_id, reporter_id, created_at, updated_at)
		SELECT ?, x, 'bug', 'Bug ' || x, ?, ?, 1000, 1000 FROM n`, r.proj.ID, todoStatus, r.admin.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.K.DB.W.ExecContext(r.Ctx, `INSERT INTO issues(project_id, number, type, category, title, status_id, reporter_id, created_at, updated_at)
		VALUES (?, 506, 'task', 'bugfix', 'Bugfix task', ?, ?, 1000, 1000)`, r.proj.ID, todoStatus, r.admin.ID()); err != nil {
		t.Fatal(err)
	}

	checkPlans := func(phase string) {
		t.Helper()
		for _, tc := range []struct {
			name string
			q    string
			args []any
		}{
			{"due", escapesDueSQL(""), []any{r.proj.ID}},
			{"due by repo", escapesDueSQL(escapeRepoSQL), []any{r.proj.ID, "o/r"}},
		} {
			lines := r.planOf(t, tc.q, tc.args...)
			plan := strings.Join(lines, "\n  ")
			t.Logf("%s %s:\n  %s", phase, tc.name, plan)
			if !strings.Contains(plan, "USING INDEX issues_project_bug") {
				t.Errorf("%s %s did not use issues_project_bug:\n  %s", phase, tc.name, plan)
			}
			if strings.Contains(plan, "issues_project_status") || strings.Contains(plan, "issues_project_updated") {
				t.Errorf("%s %s still scanned all project issues:\n  %s", phase, tc.name, plan)
			}
		}
	}

	checkPlans("before ANALYZE")
	if _, err := r.K.DB.W.ExecContext(r.Ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	checkPlans("after ANALYZE")
}

func TestEscapesPendingQueryUsesIndexes(t *testing.T) {
	r := newRig(t)
	r.assertNoFullScan(t, "pending", escapesPendingSQL(1, ""), r.proj.ID)
	r.assertNoFullScan(t, "pending by repo", escapesPendingSQL(2, escapeRepoSQL), r.proj.ID, r.proj.ID, "o/r")
}

func TestEscapeFixLinkQueriesUseIndexes(t *testing.T) {
	r := newRig(t)
	r.assertNoFullScan(t, "may trace", mayTraceFixSQL, 1)
	r.assertNoFullScan(t, "missing", missingEscapesSQL(""))
	r.assertNoFullScan(t, "missing one", missingEscapesSQL(" AND ft.pr_id = ?"), 1)
}

// A repo-filtered due or pending query must cost what the unfiltered one
// does: with the repo index driving the join it walked all of a repo's pull
// requests once per link (WP-999: 6s for 300 links against 5,700 pull
// requests, against milliseconds).
func TestEscapesDueByRepoIsNotSlowerThanBefore(t *testing.T) {
	r := newRig(t)
	const links, prs = 300, 6000
	if _, err := r.K.DB.W.ExecContext(r.Ctx, `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < ?)
		INSERT INTO pull_requests(forge_id, repo, number, url, state, merge_sha, merged_at, created_at, updated_at)
		SELECT ?, 'o/r', x, 'http://f.test/o/r/pulls/' || x, 'merged', 'm' || x, 1000 + x, 1000, 1000 + x FROM n`, prs, r.forge); err != nil {
		t.Fatal(err)
	}
	var todoStatus int64
	if err := r.K.DB.R.QueryRowContext(r.Ctx, `SELECT id FROM statuses WHERE project_id = ? ORDER BY position LIMIT 1`, r.proj.ID).Scan(&todoStatus); err != nil {
		t.Fatal(err)
	}
	if _, err := r.K.DB.W.ExecContext(r.Ctx, `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < ?)
		INSERT INTO issues(project_id, number, type, title, status_id, reporter_id, created_at, updated_at)
		SELECT ?, x, 'bug', 'Bug ' || x, ?, ?, 1000, 1000 FROM n`, links, r.proj.ID, todoStatus, r.admin.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.K.DB.W.ExecContext(r.Ctx, `INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
		SELECT id, 'forgejo', 'pull', 'http://f.test/o/r/pulls/' || number, 'o/r', number, 't', 'merged', 1
		FROM issues WHERE project_id = ?`, r.proj.ID); err != nil {
		t.Fatal(err)
	}
	took := func(name string, f func() (int, error)) (int, time.Duration) {
		t.Helper()
		start := time.Now()
		n, err := f()
		if err != nil {
			t.Fatal(err)
		}
		return n, time.Since(start)
	}
	var plain time.Duration
	_, plain = took("due", func() (int, error) { d, err := r.svc.escapesDueIn(r.Ctx, r.proj.ID, ""); return len(d), err })
	got, byRepo := took("due by repo", func() (int, error) { d, err := r.svc.escapesDueIn(r.Ctx, r.proj.ID, "o/r"); return len(d), err })
	if got == 0 {
		t.Fatal("the seeded fixes weren't found")
	}
	pending, pendingRepo := took("pending by repo", func() (int, error) {
		return r.svc.escapesPending(r.Ctx, r.admin, EscapeQuery{Repo: "o/r"})
	})
	if pending != links {
		t.Errorf("pending = %d, want %d", pending, links)
	}
	t.Logf("due %v, due by repo %v, pending by repo %v", plain, byRepo, pendingRepo)
	for name, d := range map[string]time.Duration{"due by repo": byRepo, "pending by repo": pendingRepo} {
		if d > 3*time.Second {
			t.Errorf("%s took %v (unfiltered %v)", name, d, plain)
		}
	}
}
