package core

import (
	"strconv"
	"strings"
	"testing"
)

// TestCIPipelineQueryPlans guards the query plans of the hot database queries
// measured in production (WP-1768, migration 0227_ci_pipeline_indexes.sql):
// none of them may regress to full table scans on large tables.
func TestCIPipelineQueryPlans(t *testing.T) {
	e := newEnv(t)

	explain := func(t *testing.T, query string, args ...any) string {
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
		return strings.Join(lines, "\n")
	}

	cases := []struct {
		name      string
		query     string
		args      []any
		wantIndex []string
		forbid    []string
	}{
		{
			name: "mergeAfterOnce",
			query: `WITH pr_forge(kind, prefix) AS (
					SELECT kind, rtrim(base_url, '/') || '/%' FROM forges WHERE id = ?
				),
				pr_issues(issue_id) AS (
					SELECT el.issue_id FROM external_links el
					WHERE el.kind = 'pull' AND el.url = ?
					UNION
					SELECT el.issue_id FROM external_links el, pr_forge pf
					WHERE el.kind = 'pull' AND el.number = ? AND el.repo = ? COLLATE NOCASE
					  AND el.provider = pf.kind AND el.url LIKE pf.prefix
				),
				blocker_links AS (
					SELECT DISTINCT r.source_id AS bi_id, pi.issue_id AS ai_id,
						bp.key || '-' || bi.number AS blocker_key,
						ap.key || '-' || ai.number AS blocked_key,
						bi.project_id AS bi_project_id,
						ai.project_id AS ai_project_id,
						bl.url AS bl_url, bl.repo AS bl_repo, bl.number AS bl_number, bl.provider AS bl_provider
					FROM pr_issues pi
					JOIN issue_relations r ON r.kind = 'blocks' AND r.target_id = pi.issue_id
					JOIN issues ai ON ai.id = pi.issue_id JOIN projects ap ON ap.id = ai.project_id
					JOIN issues bi ON bi.id = r.source_id JOIN projects bp ON bp.id = bi.project_id
					JOIN statuses bs ON bs.id = bi.status_id
					JOIN external_links bl ON bl.issue_id = bi.id AND bl.kind = 'pull'
					WHERE bs.category != ?
				),
				matched AS (
					SELECT o.id, o.repo, o.number, o.url, o.state, b.blocker_key, b.blocked_key,
						b.bi_project_id, b.ai_project_id, b.bi_id, b.ai_id, o.forge_id
					FROM blocker_links b
					CROSS JOIN pull_requests o ON o.url = b.bl_url
					WHERE o.id != ?
					UNION
					SELECT o.id, o.repo, o.number, o.url, o.state, b.blocker_key, b.blocked_key,
						b.bi_project_id, b.ai_project_id, b.bi_id, b.ai_id, o.forge_id
					FROM blocker_links b
					CROSS JOIN pull_requests o ON o.repo = b.bl_repo COLLATE NOCASE AND o.number = b.bl_number
					JOIN forges f ON f.id = o.forge_id
					WHERE o.id != ? AND b.bl_provider = f.kind AND b.bl_url LIKE rtrim(f.base_url, '/') || '/%'
				)
				SELECT m.id FROM matched m ORDER BY m.id, m.bi_id, m.ai_id`,
			args:      []any{1, "https://git.example/a/b/pulls/1", 1, "a/b", CatCanceled, 1, 1},
			wantIndex: []string{"external_links_url", "external_links_number", "pull_requests_url", "pull_requests_repo_number"},
			forbid:    []string{"SCAN el", "SCAN bl", "SCAN o"},
		},
		{
			name:      "followUpGoing",
			query:     `SELECT status, over_ref, followed_up FROM code_audits WHERE request_key = ?`,
			args:      []any{"pr-audit:1:abc"},
			wantIndex: []string{"code_audits_request_key"},
			forbid:    []string{"SCAN code_audits"},
		},
		{
			name:      "cancelsFor",
			query:     `SELECT id FROM runner_jobs WHERE runner_id = ? AND state = 'running' AND cancel_requested = 1`,
			args:      []any{1},
			wantIndex: []string{"runner_jobs_running_runner"},
			forbid:    []string{"SCAN runner_jobs", "runner_jobs_runner"},
		},
		{
			name:      "runnerBusyWith",
			query:     `SELECT kind, source, cli FROM runner_jobs WHERE runner_id = ? AND state = 'running' ORDER BY started_at, id`,
			args:      []any{1},
			wantIndex: []string{"runner_jobs_running_runner"},
			forbid:    []string{"SCAN runner_jobs", "runner_jobs_runner"},
		},
		{
			name: "testMistakes",
			query: `SELECT t.id, t.package, t.name, r.outcome, r.sha, r.at
				FROM project_repos pr JOIN ci_tests t ON t.forge_id = pr.forge_id AND t.repo = pr.repo COLLATE NOCASE
				JOIN ci_test_runs r ON r.test_id = t.id
				WHERE pr.project_id = ? AND r.on_default = 1 AND r.outcome IN ('pass', 'fail')
				  AND r.test_id IN (SELECT test_id FROM ci_test_runs WHERE on_default = 1 AND outcome = 'fail' AND at >= ?)
				ORDER BY t.id, r.at, r.sha`,
			args:      []any{1, int64(0)},
			wantIndex: []string{"ci_test_runs_default_fail"},
			forbid:    []string{"SCAN ci_test_runs"},
		},
		{
			name: "ciTestsOfSummary",
			query: `SELECT min(r.at), count(DISTINCT r.task_id), count(DISTINCT r.test_id), count(*)
				FROM ci_test_runs r JOIN ci_tests t ON t.id = r.test_id
				WHERE t.forge_id = ? AND t.repo = ? AND r.at >= ? AND (? = '' OR t.package = ? OR substr(t.package, 1, ?) = ?)`,
			args:      append([]any{1, "a/b", int64(0)}, pkgArgs("")...),
			wantIndex: []string{"ci_test_runs_test_at"},
			forbid:    []string{"SCAN r", "SCAN ci_test_runs"},
		},
		{
			name: "pollCILiveHead",
			query: `SELECT h.forge_id, h.repo, h.sha FROM ci_heads h WHERE h.state = 'pending' AND (
					(h.seen_at > ? AND h.checked_at < ?)
					OR (h.checked_at < CASE WHEN h.seen_at > ? THEN ? ELSE ? END AND ` + liveHeadSQL + `)
				) ORDER BY h.checked_at LIMIT 50`,
			args:      []any{int64(1), int64(2), int64(3), int64(4), int64(5)},
			wantIndex: []string{"ci_heads_pending", "pull_requests_open_head"},
			forbid:    []string{"SCAN p", "SCAN pull_requests"},
		},
		{
			name: "closeStaleRequests",
			query: `SELECT id, repo, number FROM (
				SELECT r.id, pr.repo, pr.number
				FROM requests r
				JOIN external_links l ON l.issue_id = r.issue_id AND l.kind = 'pull'
				JOIN pull_requests pr ON pr.repo = l.repo COLLATE NOCASE AND pr.number = l.number
				WHERE r.state = 'open' AND r.kind IN ('question', 'permission', 'change') AND r.issue_id IS NOT NULL
				  AND pr.state = 'merged' AND pr.merged_at IS NOT NULL AND pr.merged_at > r.created_at
				UNION
				SELECT r.id, pr.repo, pr.number
				FROM requests r
				JOIN agent_sessions x ON x.id = r.session_id
				JOIN pull_requests pr ON pr.repo = x.repo COLLATE NOCASE AND pr.head_ref = x.branch
				WHERE r.state = 'open' AND r.kind IN ('question', 'permission', 'change') AND r.session_id IS NOT NULL
				  AND pr.state = 'merged' AND pr.merged_at IS NOT NULL AND pr.merged_at > r.created_at
				  AND x.branch != pr.base_ref
			) ORDER BY id LIMIT 200`,
			wantIndex: []string{"requests_open_stale", "pull_requests_repo_number", "pull_requests_merged_head_ref"},
			forbid:    []string{"SCAN r", "SCAN pr", "SCAN l", "SCAN x"},
		},
		{
			name: "sessionPlaces",
			query: `SELECT p.key, s.machine, s.cwd
				FROM (
					SELECT project_id AS pid, machine, cwd, last_seen_at
					FROM agent_sessions
					WHERE user_id = ? AND worktree = 0 AND cwd != '' AND project_id IS NOT NULL
					UNION ALL
					SELECT i.project_id AS pid, y.machine, y.cwd, y.last_seen_at
					FROM agent_sessions y
					JOIN agent_runs r ON r.session_id = y.id
					JOIN issues i ON i.id = r.issue_id
					WHERE y.user_id = ? AND y.worktree = 0 AND y.cwd != ''
				) s
				JOIN projects p ON p.id = s.pid
				GROUP BY p.key, s.machine, s.cwd ORDER BY max(s.last_seen_at) DESC LIMIT 500`,
			args:      []any{1, 1},
			wantIndex: []string{"agent_sessions_nonworktree"},
			forbid:    []string{"SCAN agent_sessions", "SCAN y"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := explain(t, tc.query, tc.args...)
			t.Logf("plan:\n%s", plan)
			for _, want := range tc.wantIndex {
				if !strings.Contains(plan, want) {
					t.Errorf("plan missing expected index %q:\n%s", want, plan)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(plan, bad) {
					t.Errorf("plan contains forbidden scan %q:\n%s", bad, plan)
				}
			}
		})
	}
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
