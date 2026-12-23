package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/periodicreview"
)

// stringConsts collects the string constants (any scope) declared in files.
func stringConsts(t *testing.T, fset *token.FileSet, files ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			gd, ok := n.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				return true
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, id := range vs.Names {
					if i < len(vs.Values) {
						if v, ok := constString(vs.Values[i], out); ok {
							out[id.Name] = v
						}
					}
				}
			}
			return true
		})
	}
	return out
}

// constString evaluates a string literal, a constant, or a + of them. A name it
// doesn't know (a variable) counts as empty text: the statements that splice
// one in (a fixed condition) still run through EXPLAIN.
func constString(e ast.Expr, consts map[string]string) (string, bool) {
	switch e := e.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		q, err := strconv.Unquote(e.Value)
		return q, err == nil
	case *ast.ParenExpr:
		return constString(e.X, consts)
	case *ast.Ident:
		return consts[e.Name], true
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		l, ok1 := constString(e.X, consts)
		r, ok2 := constString(e.Y, consts)
		return l + r, ok1 && ok2
	}
	return "", false
}

// snapshotStatements returns every SQL statement the periodic review snapshot
// sends through the read connection, keyed by source line, with the constants
// joined to it spliced in.
func snapshotStatements(t *testing.T) map[int]string {
	t.Helper()
	fset := token.NewFileSet()
	consts := stringConsts(t, fset, "periodic_review_snapshot.go", "mistake_classes.go")
	f, err := parser.ParseFile(fset, "periodic_review_snapshot.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int]string{}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "QueryContext" && sel.Sel.Name != "QueryRowContext") {
			return true
		}
		q, ok := constString(call.Args[1], consts)
		if !ok {
			t.Errorf("periodic_review_snapshot.go:%d: statement is not made of literals and constants, so its plan can't be checked", fset.Position(call.Args[1].Pos()).Line)
			return true
		}
		out[fset.Position(call.Args[1].Pos()).Line] = q
		return true
	})
	return out
}

var fromAlias = regexp.MustCompile(`(?i)\b(?:FROM|JOIN)\s+([a-z_][a-z0-9_]*)(?:\s+(?:AS\s+)?([a-z_][a-z0-9_]*))?`)

// TestSnapshotStatementsUseIndexes (WP-2608): in production the snapshot's
// statements walked whole tables and ran for nearly an hour each. No
// statement in periodic_review_snapshot.go may scan one of the big tables.
func TestSnapshotStatementsUseIndexes(t *testing.T) {
	e := newEnv(t)
	big := map[string]bool{}
	for _, name := range strings.Fields(`agent_sessions issues ci_test_runs ci_tests ci_jobs ci_runs events
		transcript_pieces pull_requests code_audits code_audit_findings external_links review_comments
		own_comments usage_hours usage_sessions cli_hours fact_tool_calls ai_calls work_log`) {
		big[name] = true
	}
	// Not indexed yet: the indexes are too big to build in a migration
	// (WP-2609). These read under the collector deadline meanwhile.
	for _, name := range []string{"usage_hours", "usage_sessions", "cli_hours", "fact_tool_calls"} {
		delete(big, name)
	}
	stmts := snapshotStatements(t)
	t.Logf("%d statements", len(stmts))
	if len(stmts) < 50 {
		t.Fatalf("found only %d statements; the parser lost track of the file", len(stmts))
	}
	for line, q := range stmts {
		table := map[string]string{}
		for _, m := range fromAlias.FindAllStringSubmatch(q, -1) {
			table[m[1]] = m[1]
			if m[2] != "" && !strings.EqualFold(m[2], "ON") && !strings.EqualFold(m[2], "WHERE") {
				table[m[2]] = m[1]
			}
		}
		args := make([]any, strings.Count(q, "?"))
		for i := range args {
			args[i] = int64(1)
		}
		rows, err := e.s.db.R.QueryContext(e.ctx, "EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Errorf("line %d: explain: %v", line, err)
			continue
		}
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			f := strings.Fields(detail)
			if len(f) >= 2 && f[0] == "SCAN" && big[table[f[1]]] {
				t.Errorf("periodic_review_snapshot.go:%d scans %s: %s", line, table[f[1]], detail)
			}
		}
		_ = rows.Close()
	}
}

// TestReadDeadlineInterruptsStatement (WP-2608): the read pool's driver
// (modernc.org/sqlite) must abort a running statement when its context ends,
// and give the connection back, or the snapshot deadlines would do nothing.
func TestReadDeadlineInterruptsStatement(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithTimeout(e.ctx, 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	rows, err := e.s.db.R.QueryContext(ctx, `WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM c WHERE n < 4000000000) SELECT count(*) FROM c`)
	if err == nil {
		for rows.Next() {
			if time.Since(start) > 5*time.Second {
				break // the driver ignored the deadline
			}
		}
		err = rows.Err()
		_ = rows.Close()
	}
	took := time.Since(start)
	if err == nil && took > 2*time.Second {
		err = errors.New("ran past its deadline")
	}
	if err == nil {
		t.Fatalf("a 4-billion-row statement finished in %s", took)
	}
	if took > 2*time.Second {
		t.Fatalf("statement ran %s after a 200ms deadline: %v", took, err)
	}
	t.Logf("interrupted after %s: %v", took, err)
	var one int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT 1`).Scan(&one); err != nil || one != 1 {
		t.Fatalf("read pool unusable after the interrupt: %d, %v", one, err)
	}
}

// TestSnapshotBuildsDoNotStack (WP-2608): concurrent snapshots for one project
// share a single run of the collectors.
func TestSnapshotBuildsDoNotStack(t *testing.T) {
	e := newEnv(t)
	release := make(chan struct{})
	e.s.snapshots.onBuild = func() { <-release }

	const n = 8
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			snap := e.s.collectHealthSnapshot(e.ctx, 1, "WP", 7, false)
			if snap.ProjectKey != "WP" {
				t.Errorf("project key = %q", snap.ProjectKey)
			}
		}()
	}
	// Each caller counts itself once it has joined the build in flight.
	waitFor(t, func() bool { return e.s.snapshots.joined.Load() == n })
	close(release)
	wg.Wait()
	if got := e.s.snapshots.builds.Load(); got != 1 {
		t.Fatalf("collectors ran %d times for %d concurrent calls, want 1", got, n)
	}
	// A call after it finished starts a new build, and another project doesn't share it.
	e.s.snapshots.onBuild = nil
	e.s.collectHealthSnapshot(e.ctx, 1, "WP", 7, false)
	e.s.collectHealthSnapshot(e.ctx, 2, "XX", 7, false)
	if got := e.s.snapshots.builds.Load(); got != 3 {
		t.Fatalf("builds = %d, want 3", got)
	}
}

// waitFor returns once cond holds, or fails the test after a generous bound.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestSnapshotBuildsOfOneProjectRunOneAtATime: snapshots for the same project
// that differ in window or scope can't share a result, but must not run their
// statements at the same time.
func TestSnapshotBuildsOfOneProjectRunOneAtATime(t *testing.T) {
	e := newEnv(t)
	var cur, peak atomic.Int64
	e.s.snapshots.onBuild = func() {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		cur.Add(-1)
	}
	var wg sync.WaitGroup
	for days := 1; days <= 8; days++ {
		for _, wide := range []bool{false, true} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				e.s.collectHealthSnapshot(e.ctx, 1, "WP", days, wide)
			}()
		}
	}
	wg.Wait()
	if got := e.s.snapshots.builds.Load(); got != 16 {
		t.Fatalf("builds = %d, want 16 (one per window and scope)", got)
	}
	if got := peak.Load(); got != 1 {
		t.Fatalf("%d builds of one project ran at once, want 1", got)
	}
}

// TestSnapshotCallerCancel: a caller that gives up gets an error snapshot at
// once; the build goes on and the others get its result.
func TestSnapshotCallerCancel(t *testing.T) {
	e := newEnv(t)
	release := make(chan struct{})
	e.s.snapshots.onBuild = func() { <-release }
	cctx, cancel := context.WithCancel(e.ctx)
	gone := make(chan periodicSnapshotResult, 1)
	go func() { gone <- periodicSnapshotResult{e.s.collectHealthSnapshot(cctx, 1, "WP", 7, false)} }()
	stayed := make(chan periodicSnapshotResult, 1)
	go func() { stayed <- periodicSnapshotResult{e.s.collectHealthSnapshot(e.ctx, 1, "WP", 7, false)} }()
	waitFor(t, func() bool { return e.s.snapshots.joined.Load() == 2 })
	cancel()
	g := (<-gone).snap
	if len(g.Errors) != 1 || g.Errors[0].Source != "snapshot" || !strings.Contains(g.Errors[0].Error, context.Canceled.Error()) {
		t.Fatalf("cancelled caller's snapshot errors = %+v", g.Errors)
	}
	select {
	case <-stayed:
		t.Fatal("the other caller returned before the build finished")
	default:
	}
	close(release)
	st := (<-stayed).snap
	if len(st.Errors) != 0 {
		t.Fatalf("the other caller got errors: %+v", st.Errors)
	}
	if got := e.s.snapshots.builds.Load(); got != 1 {
		t.Fatalf("builds = %d, want 1", got)
	}
}

type periodicSnapshotResult struct{ snap periodicreview.Snapshot }

// TestSnapshotPanicFailsOneSnapshot: a panic in a collector is returned as an
// error, not left to take the process down.
func TestSnapshotPanicFailsOneSnapshot(t *testing.T) {
	e := newEnv(t)
	e.s.snapshots.onBuild = func() { panic("boom") }
	snap := e.s.collectHealthSnapshot(e.ctx, 1, "WP", 7, false)
	if len(snap.Errors) != 1 || !strings.Contains(snap.Errors[0].Error, "panicked") {
		t.Fatalf("errors = %+v", snap.Errors)
	}
	// The project's slot is free again.
	e.s.snapshots.onBuild = nil
	if snap := e.s.collectHealthSnapshot(e.ctx, 1, "WP", 7, false); len(snap.Errors) != 0 {
		t.Fatalf("next snapshot errors = %+v", snap.Errors)
	}
}

// TestSnapshotCollectorDeadline (WP-2608): a collector that outlives its
// deadline records an error and the snapshot still comes back.
func TestSnapshotCollectorDeadline(t *testing.T) {
	e := newEnv(t)
	e.s.snapshots.collectTimeout = time.Nanosecond
	snap := e.s.collectHealthSnapshot(e.ctx, 1, "WP", 7, true)
	got := map[string]bool{}
	for _, ce := range snap.Errors {
		got[ce.Source] = true
	}
	for _, name := range []string{"ci", "problems", "duplicates", "stranded", "reviews", "usage", "backlog", "heartbeats"} {
		if !got["snapshot."+name] {
			t.Errorf("no deadline error for collector %q; errors: %+v", name, snap.Errors)
		}
	}
	if snap.ProjectKey != "WP" {
		t.Errorf("project key = %q", snap.ProjectKey)
	}
}

// TestSnapshotOverallDeadline: the snapshot as a whole is bounded too, and
// says the deadline is why.
func TestSnapshotOverallDeadline(t *testing.T) {
	e := newEnv(t)
	e.s.snapshots.timeout = time.Nanosecond
	start := time.Now()
	snap := e.s.collectHealthSnapshot(e.ctx, 1, "WP", 7, false)
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("snapshot took %s past a 1ns deadline", took)
	}
	if len(snap.Errors) == 0 {
		t.Fatal("snapshot past its deadline recorded no error")
	}
	for _, ce := range snap.Errors {
		if !strings.Contains(ce.Error, context.DeadlineExceeded.Error()) {
			t.Errorf("error %s: %q does not name the deadline", ce.Source, ce.Error)
		}
	}
}

// TestSnapshotSlowCIBoardKeepsCollectorBudget: the wait for a slow CI board
// read is not charged to the CI collector's own deadline, so the statements
// after it still run.
func TestSnapshotSlowCIBoardKeepsCollectorBudget(t *testing.T) {
	ae := newAgentEnv(t)
	p, err := ae.s.projectByRef(ae.ctx, ae.s.db.R, ae.p.Key)
	if err != nil {
		t.Fatal(err)
	}
	var forgeID int64
	if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, p.ID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	now := ae.s.now()
	ae.exec(`INSERT INTO ci_runs(forge_id, repo, number, status, created_at, started_at, stopped_at) VALUES (?, 'me/app', 3, 'failure', ?, ?, ?)`,
		forgeID, now.UnixMilli()-1000, now.UnixMilli()-900, now.UnixMilli()-500)
	stale := &ciSnapshot{at: now.Add(-time.Hour)}
	b := &ciBuild{done: make(chan struct{}), snap: stale}
	ae.s.ciBoard.snap, ae.s.ciBoard.at, ae.s.ciBoard.building = stale, stale.at, b
	ae.s.snapshots.collectTimeout = 200 * time.Millisecond
	go func() {
		time.Sleep(600 * time.Millisecond) // the board read outlasts a collector's deadline
		close(b.done)
	}()
	snap := ae.s.collectHealthSnapshot(ae.ctx, p.ID, p.Key, 7, false)
	if snap.CI.TotalRuns24h != 1 || snap.CI.FailedRuns24h != 1 {
		t.Fatalf("CI runs = %d (%d failed), want 1 (1); errors: %+v", snap.CI.TotalRuns24h, snap.CI.FailedRuns24h, snap.Errors)
	}
	for _, ce := range snap.Errors {
		if ce.Source == "snapshot.ci" {
			t.Fatalf("CI collector hit its deadline: %+v", snap.Errors)
		}
	}
}

// TestSnapshotDuplicatePRsAndUnreviewedTasks: external links name their pull
// request by url or by repo and number; both ways count, one PR matched both
// ways counts once, and a code audit of a PR reached either way is a review.
func TestSnapshotDuplicatePRsAndUnreviewedTasks(t *testing.T) {
	ae := newAgentEnv(t)
	p, err := ae.s.projectByRef(ae.ctx, ae.s.db.R, ae.p.Key)
	if err != nil {
		t.Fatal(err)
	}
	var forgeID int64
	if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, p.ID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	nowMS := ae.s.now().UnixMilli()
	var done int64
	if err := ae.s.db.R.QueryRow(`SELECT id FROM statuses WHERE project_id = ? AND category = 'done' LIMIT 1`, p.ID).Scan(&done); err != nil {
		t.Fatal(err)
	}
	repo := "me/app"
	url := func(n int) string { return fmt.Sprintf("https://forge.test/me/app/pulls/%d", n) }
	for n := 20; n <= 25; n++ {
		ae.exec(`INSERT INTO pull_requests(id, forge_id, repo, number, title, state, url, created_at, updated_at) VALUES (?, ?, ?, ?, 'pr', 'open', ?, ?, ?)`,
			n, forgeID, repo, n, url(n), nowMS, nowMS)
	}
	link := func(issueID int64, linkURL string, linkRepo string, n int) {
		ae.exec(`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, state, created_at) VALUES (?, 'forgejo', 'pull', ?, ?, ?, 'open', ?)`,
			issueID, linkURL, linkRepo, n, nowMS)
	}
	session := func(issueID int64, id string) {
		ae.exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, project_id, issue_id, model, state, started_at, last_seen_at, ended_at) VALUES (?, 'm1', ?, ?, ?, 'm', 'ended', ?, ?, ?)`,
			ae.admin.User.ID, id, p.ID, issueID, nowMS-1000, nowMS-500, nowMS-500)
	}
	finish := func(issueID int64) {
		ae.exec(`UPDATE issues SET status_id = ?, updated_at = ? WHERE id = ?`, done, nowMS, issueID)
	}

	// dup: PR 20 by url and by repo+number (one PR, matched both ways), PR 21
	// by repo+number only (url blank), and PR 22 by url only (repo blank).
	dup := ae.issue(ae.admin, IssueInput{Project: p.Key, Title: "dup"})
	link(dup.ID, url(20), repo, 20)
	link(dup.ID, "", "ME/APP", 21)
	link(dup.ID, url(22), "", 0)
	// single: PR 23 reached by two links, one each way, is still one PR.
	single := ae.issue(ae.admin, IssueInput{Project: p.Key, Title: "single"})
	link(single.ID, url(23), "", 0)
	link(single.ID, "", repo, 23)

	// Finished tasks with sessions and no review round: audited by url, audited
	// by repo+number, and not audited.
	byURL := ae.issue(ae.admin, IssueInput{Project: p.Key, Title: "audited by url"})
	link(byURL.ID, url(24), "", 0)
	byNum := ae.issue(ae.admin, IssueInput{Project: p.Key, Title: "audited by number"})
	link(byNum.ID, "", "Me/App", 25)
	bare := ae.issue(ae.admin, IssueInput{Project: p.Key, Title: "never reviewed"})
	for i, is := range []*IssueDetail{byURL, byNum, bare} {
		finish(is.ID)
		session(is.ID, fmt.Sprintf("s%d", i))
	}
	for i, n := range []int{24, 25} {
		ae.exec(`INSERT INTO code_audits(id, project_id, forge_id, repo, target, pr_id, pr_number, owner_id, created_at) VALUES (?, ?, ?, ?, 'pr', ?, ?, ?, ?)`,
			i+1, p.ID, forgeID, repo, n, n, ae.admin.User.ID, nowMS)
	}

	snap := ae.s.collectHealthSnapshot(ae.ctx, p.ID, p.Key, 7, false)
	for _, ce := range snap.Errors {
		t.Errorf("collector error: %+v", ce)
	}
	if snap.Duplicates.DuplicatePRCount != 1 || len(snap.Duplicates.Issues) != 1 {
		t.Fatalf("Duplicates = %+v, want only the dup issue", snap.Duplicates)
	}
	d := snap.Duplicates.Issues[0]
	if d.IssueKey != dup.Key || d.OpenPRCount != 3 || !slices.Equal(d.PRNumbers, []int{20, 21, 22}) {
		t.Fatalf("duplicate issue = %+v, want %s with PRs 20, 21, 22", d, dup.Key)
	}
	if got := snap.Reviews.Adversarial.ActiveTasksNoReview; got != 1 {
		t.Fatalf("ActiveTasksNoReview = %d, want 1 (only the never reviewed task)", got)
	}
}

// TestLatestPeriodicSnapshotSkipsDeadlineCutBaselines: a snapshot a deadline
// cut short holds partial counts and is no baseline for the next run's delta.
func TestLatestPeriodicSnapshotSkipsDeadlineCutBaselines(t *testing.T) {
	ae := newAgentEnv(t)
	p, err := ae.s.projectByRef(ae.ctx, ae.s.db.R, ae.p.Key)
	if err != nil {
		t.Fatal(err)
	}
	nowMS := ae.s.now().UnixMilli()
	run := func(period, status string, startedAt int64, snap periodicreview.Snapshot) {
		raw, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		ae.exec(`INSERT INTO periodic_review_runs(project_id, cadence, period_key, trigger_kind, status, server_wide, snapshot_json, started_at) VALUES (?, 'weekly', ?, 'schedule', ?, 0, ?, ?)`,
			p.ID, period, status, string(raw), startedAt)
	}
	good := periodicreview.Snapshot{ProjectKey: p.Key, CapturedAt: ae.s.now().Add(-48 * time.Hour), CI: periodicreview.CISnapshot{TotalRuns24h: 40}}
	cut := periodicreview.Snapshot{ProjectKey: p.Key, CapturedAt: ae.s.now().Add(-24 * time.Hour),
		Errors: []periodicreview.CheckError{{Source: "snapshot.ci", Error: "collector stopped: context deadline exceeded"}}}
	run("2026-W01", periodicreview.StatusDone, nowMS-2000, good)
	run("2026-W02", periodicreview.StatusDone, nowMS-1000, cut)
	got := ae.s.latestPeriodicSnapshot(ae.ctx, p.ID, "weekly", false)
	if got == nil || got.CI.TotalRuns24h != 40 || len(got.Errors) != 0 {
		t.Fatalf("baseline = %+v, want the earlier whole snapshot", got)
	}
}
