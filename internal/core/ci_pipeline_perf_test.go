package core

import (
	"strconv"
	"strings"
	"testing"
)

// TestCIPipelineQueryPlans guards the query plans of the hot database queries
// measured in production (WP-1768, migration 0230_ci_pipeline_indexes.sql):
// none of them may regress to full table scans on large tables, either on an
// empty database or after ANALYZE on populated tables. Every case executes the
// exact production SQL constant or builder so edits to production queries are
// caught immediately.
func TestCIPipelineQueryPlans(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "P", "kanban")
	now := e.s.nowMS()

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	res, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO forges (name, kind, base_url, token, created_at) VALUES ('f1', 'forgejo', 'https://git.example', 'tok', ?)`, now)
	if err != nil {
		t.Fatal(err)
	}
	forgeID, _ := res.LastInsertId()
	res, err = e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO runners (owner_id, name, created_at) VALUES (?, 'r1', ?)`, e.admin.User.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	runnerID, _ := res.LastInsertId()

	cancelsQ, cancelsArgs := cancelsForSQL(runnerID, []int64{10, 20}, now-60000)

	cases := []struct {
		name      string
		query     string
		args      []any
		wantIndex []string
		forbid    []string
	}{
		{
			name:      "mergeAfterOnce",
			query:     mergeAfterTaskSQL,
			args:      []any{forgeID, "https://git.example/a/b/pulls/1", 1, "a/b", CatCanceled, 1, 1, forgeID, "a/b", forgeID, "a/b"},
			wantIndex: []string{"external_links_url", "external_links_number", "pull_requests_url", "pull_requests_repo_number"},
			forbid:    []string{"SCAN el", "SCAN bl", "SCAN pr", "SCAN pull_requests"},
		},
		{
			name:      "nudgeMergeWaiters",
			query:     nudgeMergeWaitersSQL,
			args:      []any{forgeID, "https://git.example/a/b/pulls/1", 1, "a/b", 1, forgeID, "a/b", "feat", "feat", 1, 1, 1},
			wantIndex: []string{"external_links_url", "external_links_number", "pull_requests_open_base_ref", "pull_requests_url", "pull_requests_repo_number"},
			forbid:    []string{"SCAN bl", "SCAN el", "SCAN w", "SCAN pull_requests"},
		},
		{
			name:      "onMergeOrderEvent",
			query:     onMergeOrderEventSQL,
			args:      []any{1, 1},
			wantIndex: []string{"babysits_active", "pull_requests_url", "pull_requests_repo_number"},
			forbid:    []string{"SCAN el", "SCAN w", "SCAN pull_requests"},
		},
		{
			name:      "followUpGoing",
			query:     followUpGoingSQL,
			args:      []any{"pr-audit:1:abc"},
			wantIndex: []string{"code_audits_request_key"},
			forbid:    []string{"SCAN code_audits"},
		},
		{
			name:      "cancelsFor",
			query:     cancelsQ,
			args:      cancelsArgs,
			wantIndex: []string{"runner_jobs_running_runner"},
			forbid:    []string{"SCAN runner_jobs", "runner_jobs_runner"},
		},
		{
			name:      "runnerBusyWith",
			query:     runnerBusyWithSQL,
			args:      []any{runnerID},
			wantIndex: []string{"runner_jobs_running_runner"},
			forbid:    []string{"SCAN runner_jobs", "runner_jobs_runner"},
		},
		{
			name:      "testMistakes",
			query:     testMistakesSQL,
			args:      []any{p.ID, now - 86400000},
			wantIndex: []string{"ci_test_runs_default_fail"},
			forbid:    []string{"SCAN ci_test_runs", "SCAN r"},
		},
		{
			name:      "ciTestsOfSummary",
			query:     ciTestsSummarySQL,
			args:      append([]any{forgeID, "a/b", now - 86400000}, pkgArgs("")...),
			wantIndex: []string{"ci_test_runs_test_at"},
			forbid:    []string{"SCAN r", "SCAN ci_test_runs"},
		},
		{
			name:      "ciTestsOfFlaky",
			query:     ciTestsFlakySQL,
			args:      append([]any{now - 86400000, forgeID, "a/b", now - 86400000}, pkgArgs("")...),
			wantIndex: []string{"ci_test_runs_fail_at", "ci_test_runs_test_at"},
			forbid:    []string{"SCAN r", "SCAN ci_test_runs"},
		},
		{
			name:      "pollCILiveHead",
			query:     pollCISQL,
			args:      []any{now - 1000, now - 500, now - 2000, now - 1000, now - 1500},
			wantIndex: []string{"ci_heads_pending", "pull_requests_open_head"},
			forbid:    []string{"SCAN p", "SCAN pull_requests"},
		},
		{
			name:      "promotedHead",
			query:     promotedHeadSQL,
			args:      []any{forgeID, "a/b", "abc", "abc"},
			wantIndex: []string{"pull_requests_open_head"},
			forbid:    []string{"SCAN pull_requests"},
		},
		{
			name:      "closeStaleMergedPRs",
			query:     closeStaleMergedPRsSQL,
			args:      []any{0, staleSweepBatch},
			wantIndex: []string{"requests_open_stale", "pull_requests_repo_number", "pull_requests_merged_head_ref"},
			forbid:    []string{"SCAN r", "SCAN pr", "SCAN l", "SCAN x"},
		},
		{
			name:  "sessionPlaces",
			query: sessionPlacesSQL,
			args:  []any{e.admin.User.ID, e.admin.User.ID},
			wantIndex: []string{
				"SEARCH agent_sessions USING COVERING INDEX agent_sessions_nonworktree_machine (user_id=?)",
				"SEARCH y USING COVERING INDEX agent_sessions_nonworktree_machine (user_id=?)",
			},
			forbid: []string{"SCAN agent_sessions", "SCAN y"},
		},
		{
			name:  "allowedCheckout",
			query: allowedCheckoutSQL,
			args:  []any{e.admin.User.ID, "m1", "a/b"},
			wantIndex: []string{
				"SEARCH agent_sessions USING COVERING INDEX agent_sessions_checkout_lookup (user_id=? AND machine=? AND repo=?)",
			},
			forbid: []string{"SCAN agent_sessions", "USE TEMP B-TREE FOR GROUP BY"},
		},
		{
			name:  "escapeMachinePlaces",
			query: escapeMachinePlacesSQL,
			args:  []any{e.admin.User.ID, "m1", e.admin.User.ID, "m1"},
			wantIndex: []string{
				"SEARCH agent_sessions USING COVERING INDEX agent_sessions_nonworktree_machine (user_id=? AND machine=? AND project_id>?)",
				"SEARCH y USING COVERING INDEX agent_sessions_nonworktree_machine (user_id=? AND machine=?)",
			},
			forbid: []string{"SCAN agent_sessions", "SCAN y"},
		},
		{
			name:  "collectorNonWorktreeRepos",
			query: collectorNonWorktreeReposSQL,
			wantIndex: []string{
				"SCAN agent_sessions USING COVERING INDEX agent_sessions_nonworktree_machine",
			},
			forbid: []string{"USING INDEX agent_sessions_"},
		},
	}

	explain := func(t *testing.T, query string, args ...any) []string {
		t.Helper()
		rows, err := e.s.db.R.QueryContext(e.ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN failed: %v\nquery: %s", err, query)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan plan: %v", err)
			}
			lines = append(lines, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("plan rows: %v", err)
		}
		return lines
	}

	hasForbidden := func(lines []string, bad string) bool {
		for _, line := range lines {
			if strings.HasPrefix(bad, "SCAN ") {
				if line == bad || strings.HasPrefix(line, bad+" ") {
					return true
				}
			} else if strings.Contains(line, bad) {
				return true
			}
		}
		return false
	}

	checkAll := func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lines := explain(t, tc.query, tc.args...)
				plan := strings.Join(lines, "\n")
				t.Logf("plan:\n%s", plan)
				for _, want := range tc.wantIndex {
					if !strings.Contains(plan, want) {
						t.Errorf("plan missing expected index %q:\n%s", want, plan)
					}
				}
				for _, bad := range tc.forbid {
					if hasForbidden(lines, bad) {
						t.Errorf("plan contains forbidden scan %q:\n%s", bad, plan)
					}
				}
			})
		}
	}

	t.Run("without_analyze", checkAll)

	// Populate realistic table shapes and run ANALYZE so SQLite's cost-based
	// planner exercises sqlite_stat1 selectivity estimates on every index.
	iss := e.issue(e.admin, IssueInput{Project: p.Key, Title: "seed"})
	exec(`INSERT INTO project_repos (project_id, forge_id, repo, created_at) VALUES (?, ?, 'a/b', ?)`, p.ID, forgeID, now)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 500)
		INSERT INTO pull_requests (forge_id, repo, number, url, title, state, head_ref, base_ref, head_sha, merged_at, created_at, updated_at)
		SELECT ?, 'a/b', i, 'https://git.example/a/b/pulls/' || i, 'pr',
		       CASE WHEN i <= 20 THEN 'open' ELSE 'merged' END,
		       'feat-' || i, CASE WHEN i <= 5 THEN 'feat' ELSE 'main' END, 'sha-' || i,
		       CASE WHEN i > 20 THEN ? ELSE NULL END, ?, ? FROM n`, forgeID, now, now, now)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 500)
		INSERT INTO external_links (issue_id, provider, kind, url, repo, number, created_at)
		SELECT ?, 'forgejo', 'pull', 'https://git.example/a/b/pulls/' || i, 'a/b', i, ? FROM n`, iss.ID, now)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 500)
		INSERT INTO code_audits (project_id, forge_id, repo, target, owner_id, request_key, created_at)
		SELECT ?, ?, 'a/b', 'pr', ?, CASE WHEN i % 2 = 0 THEN 'pr-audit:' || i || ':abc' ELSE '' END, ? FROM n`,
		p.ID, forgeID, e.admin.User.ID, now)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 500)
		INSERT INTO runner_jobs (owner_id, kind, state, runner_id, timeout, created_at, started_at, finished_at)
		SELECT ?, 'command', CASE WHEN i <= 2 THEN 'running' ELSE 'done' END, ?, 60, ?, ?, ? FROM n`,
		e.admin.User.ID, runnerID, now, now, now)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 200)
		INSERT INTO ci_tests (forge_id, repo, package, name)
		SELECT ?, 'a/b', 'pkg/' || (i % 10), 'Test' || i FROM n`, forgeID)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 2000)
		INSERT INTO ci_test_runs (test_id, task_id, sha, on_default, outcome, ms, at)
		SELECT 1 + (i % 200), i, 'sha-' || (i % 50), 1,
		       CASE WHEN i <= 10 THEN 'fail' ELSE 'pass' END, 10, ? - i * 1000 FROM n`, now)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 500)
		INSERT INTO ci_heads (forge_id, repo, sha, state, seen_at, checked_at)
		SELECT ?, 'a/b', 'sha-' || i, CASE WHEN i <= 10 THEN 'pending' ELSE 'passed' END, ?, ? FROM n`, forgeID, now, now)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 500)
		INSERT INTO agent_sessions (user_id, machine, cli_id, cwd, root, repo, branch, worktree, project_id, started_at, last_seen_at)
		SELECT ?, CASE WHEN i % 5 = 0 THEN 'm2' ELSE 'm1' END, 'cli-' || i, '/repo', '/repo', 'a/b', 'feat-' || i,
		       CASE WHEN i <= 20 THEN 0 ELSE 1 END, ?, ?, ? FROM n`, e.admin.User.ID, p.ID, now, now)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 100)
		INSERT INTO agent_runs (issue_id, agent, session_id, started_at)
		SELECT ?, 'claude', 1 + (i % 20), ? FROM n`, iss.ID, now)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 500)
		INSERT INTO requests (project_id, number, user_id, session_id, issue_id, kind, title, state, created_at, updated_at)
		SELECT ?, i, ?, 1, ?, CASE WHEN i % 4 = 0 THEN 'question' ELSE 'action' END, 'req',
		       CASE WHEN i <= 5 THEN 'open' ELSE 'answered' END, ?, ? FROM n`, p.ID, e.admin.User.ID, iss.ID, now-5000, now)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 50)
		INSERT INTO babysits (pr_id, owner_id, wait, created_at, updated_at, ended_at)
		SELECT i, ?, CASE WHEN i <= 3 THEN 'merge after #1' ELSE '' END, ?, ?,
		       CASE WHEN i <= 5 THEN NULL ELSE ? END FROM n`, e.admin.User.ID, now, now, now)
	exec(`ANALYZE`)

	t.Run("with_analyze", checkAll)
}

// TestMergeAfterOnceIndexedSemantics verifies the CTE rewrite of mergeAfterOnce
// matches by URL, by case-insensitive repo+number on the same forge, ignores
// another forge with the same repo+number, and stays fast with hundreds of PRs.
func TestMergeAfterOnceIndexedSemantics(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "P", "kanban")
	now := e.s.nowMS()

	r1, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO forges (name, kind, base_url, token, created_at) VALUES ('f1', 'forgejo', 'https://git.one.test', 't1', ?)`, now)
	if err != nil {
		t.Fatal(err)
	}
	f1ID, _ := r1.LastInsertId()
	r2, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO forges (name, kind, base_url, token, created_at) VALUES ('f2', 'forgejo', 'https://git.two.test', 't2', ?)`, now)
	if err != nil {
		t.Fatal(err)
	}
	f2ID, _ := r2.LastInsertId()

	// Seed 250 unrelated pull requests to verify non-trivial table sizes stay fast.
	for i := 1; i <= 250; i++ {
		_, err := e.s.db.W.ExecContext(e.ctx,
			`INSERT INTO pull_requests (forge_id, repo, number, url, title, state, head_ref, base_ref, head_sha, created_at, updated_at)
			 VALUES (?, 'me/app', ?, ?, 'noise', 'open', 'h', 'main', 'aaa', ?, ?)`,
			f1ID, 1000+i, "https://git.one.test/me/app/pulls/"+strconv.Itoa(1000+i), now, now)
		if err != nil {
			t.Fatal(err)
		}
	}

	blocker := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Blocker"})
	blocked := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Blocked"})
	if err := e.s.AddRelation(e.ctx, e.admin, blocker.Key, "blocks", blocked.Key); err != nil {
		t.Fatal(err)
	}

	// Target PR (blocked) on forge 1, linked via differing case repo + number URL.
	res, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO pull_requests (forge_id, repo, number, url, title, state, head_ref, base_ref, head_sha, created_at, updated_at)
		 VALUES (?, 'Me/App', 7, 'https://git.one.test/Me/App/pulls/7', 'blocked pr', 'open', 'b7', 'main', '777', ?, ?)`,
		f1ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	blockedPRID, _ := res.LastInsertId()

	// Blocker PR on forge 1 (matched by case-insensitive repo+number, different URL case).
	res, err = e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO pull_requests (forge_id, repo, number, url, title, state, head_ref, base_ref, head_sha, created_at, updated_at)
		 VALUES (?, 'Me/App', 8, 'https://git.one.test/Me/App/pulls/8', 'blocker pr', 'open', 'b8', 'main', '888', ?, ?)`,
		f1ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	blockerPRID, _ := res.LastInsertId()

	// Same repo+number on a DIFFERENT forge (f2): must NOT match f1's link.
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO pull_requests (forge_id, repo, number, url, title, state, head_ref, base_ref, head_sha, created_at, updated_at)
		 VALUES (?, 'Me/App', 8, 'https://git.two.test/Me/App/pulls/8', 'other forge pr', 'open', 'b8', 'main', '999', ?, ?)`,
		f2ID, now, now); err != nil {
		t.Fatal(err)
	}

	// Link blocked issue by repo+number with lowercase repo; link blocker similarly.
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO external_links (issue_id, provider, kind, url, repo, number, created_at)
		 VALUES (?, 'forgejo', 'pull', 'https://git.one.test/me/app/pulls/7', 'me/app', 7, ?)`,
		blocked.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO external_links (issue_id, provider, kind, url, repo, number, created_at)
		 VALUES (?, 'forgejo', 'pull', 'https://git.one.test/me/app/pulls/8', 'me/app', 8, ?)`,
		blocker.ID, now); err != nil {
		t.Fatal(err)
	}

	pr, err := e.s.prByID(e.ctx, e.s.db.R, blockedPRID)
	if err != nil {
		t.Fatal(err)
	}
	waits, err := e.s.mergeAfterOnce(e.ctx, e.s.db.R, pr)
	if err != nil {
		t.Fatalf("mergeAfterOnce: %v", err)
	}
	if len(waits) != 1 || waits[0].PRID != blockerPRID {
		t.Fatalf("waits = %+v, want only forge-1 blocker PR %d", waits, blockerPRID)
	}
}
