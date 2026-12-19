package core

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// snapshotStatements returns every literal SQL statement the periodic review
// snapshot sends through the read connection, keyed by source line.
func snapshotStatements(t *testing.T) map[int]string {
	t.Helper()
	fset := token.NewFileSet()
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
		lit, ok := call.Args[1].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		q, err := strconv.Unquote(lit.Value)
		if err != nil {
			t.Fatal(err)
		}
		out[fset.Position(lit.Pos()).Line] = q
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
		}
		err = rows.Err()
		_ = rows.Close()
	}
	took := time.Since(start)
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
	time.Sleep(300 * time.Millisecond) // let every caller join the build in flight
	close(release)
	wg.Wait()
	if got := e.s.snapshots.builds.Load(); got != 1 {
		t.Fatalf("collectors ran %d times for %d concurrent calls, want 1", got, n)
	}
	// A call after it finished starts a new build, and another project doesn't share it.
	e.s.collectHealthSnapshot(e.ctx, 1, "WP", 7, false)
	e.s.collectHealthSnapshot(e.ctx, 2, "XX", 7, false)
	if got := e.s.snapshots.builds.Load(); got != 3 {
		t.Fatalf("builds = %d, want 3", got)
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

// TestSnapshotOverallDeadline: the snapshot as a whole is bounded too.
func TestSnapshotOverallDeadline(t *testing.T) {
	e := newEnv(t)
	e.s.snapshots.timeout = time.Nanosecond
	snap := e.s.collectHealthSnapshot(e.ctx, 1, "WP", 7, false)
	if len(snap.Errors) == 0 {
		t.Fatal("snapshot past its deadline recorded no error")
	}
}
