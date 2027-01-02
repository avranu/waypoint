package core

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestEnsureCLISessionExcludesRunnerJobsAndAvoidsWriteLockWhenCapped(t *testing.T) {
	a, _, _ := firstEnv(t)
	now := a.s.nowMS()

	// 1. Runner-job sessions (automated audits/babysits) must not count against
	// a user's interactive CLI session cap.
	for i := range maxActiveCLISessionsPerUser + 5 {
		if _, err := a.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, cwd, state, started_at, last_seen_at, kind, runner_job)
			VALUES (?, 'eshu', ?, 'opencode', 'opencode', '/work/app', 'working', ?, ?, 'task', ?)`,
			a.admin.User.ID, fmt.Sprintf("runner-sess-%d", i), now, now, 1000+i); err != nil {
			t.Fatal(err)
		}
	}
	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "interactive-1", "chiron", "antigravity", "/work/app")
	if sid == 0 || ag.SessionErr != "" {
		t.Fatalf("runner_job sessions starved interactive CLI registration: sid=%d err=%q", sid, ag.SessionErr)
	}

	// 2. Fill the interactive active cap completely.
	for i := range maxActiveCLISessionsPerUser - 1 {
		if _, err := a.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, cwd, state, started_at, last_seen_at, kind)
			VALUES (?, 'chiron', ?, 'antigravity', 'google/antigravity', '/work/app', 'working', ?, ?, 'yours')`,
			a.admin.User.ID, fmt.Sprintf("interactive-cap-%d", i), now, now); err != nil {
			t.Fatal(err)
		}
	}

	// Hold the single SQLite writer connection so any call that tries to open
	// s.write(...) will block until its short context deadline expires.
	wtx, err := a.s.db.W.BeginTx(a.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wtx.Rollback() }()

	shortCtx, cancel := context.WithTimeout(a.ctx, 150*time.Millisecond)
	defer cancel()
	capped := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	got := a.s.EnsureCLISession(shortCtx, capped, "over-cap-no-write-lock", "chiron", "antigravity", "/work/app")
	if got != 0 {
		t.Fatalf("expected cap refusal, got sid=%d", got)
	}
	if !strings.Contains(strings.ToLower(capped.SessionErr), "session limit") {
		t.Fatalf("EnsureCLISession at cap blocked on write lock instead of fast-failing on reader: SessionErr=%q", capped.SessionErr)
	}
}

func TestExpireRequestsSkipsWriteLockWhenNoExpirableOpenRequests(t *testing.T) {
	a, _, _ := firstEnv(t)

	// Hold the single SQLite writer connection; an hourly ExpireRequests sweep
	// with no open expirable requests must not queue on the writer lock.
	wtx, err := a.s.db.W.BeginTx(a.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wtx.Rollback() }()

	shortCtx, cancel := context.WithTimeout(a.ctx, 150*time.Millisecond)
	defer cancel()
	n, err := a.s.ExpireRequests(shortCtx)
	if err != nil {
		t.Fatalf("ExpireRequests blocked on writer lock with no expirable requests: %v", err)
	}
	if n != 0 {
		t.Fatalf("ExpireRequests = %d, want 0", n)
	}
}

func TestSessionCachePrunesExpiredWithoutWipingActive(t *testing.T) {
	a, _, _ := firstEnv(t)
	now := a.s.now()

	// Register one active session so it enters sessCache.
	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "active-keep", "chiron", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatalf("EnsureCLISession failed: %q", ag.SessionErr)
	}

	// Fill sessCache with >1000 already-expired entries, then trigger a cache
	// write for a second active session.
	a.s.sessCache.mu.Lock()
	for i := range 1005 {
		a.s.sessCache.m[fmt.Sprintf("99|box|expired-%d", i)] = sessionCacheEntry{
			id:        int64(i + 1),
			until:     now.Add(-time.Minute),
			touchedAt: now.Add(-2 * time.Minute),
		}
	}
	a.s.sessCache.mu.Unlock()

	ag2 := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	if sid2 := a.s.EnsureCLISession(a.ctx, ag2, "active-trigger", "chiron", "antigravity", "/work/app"); sid2 == 0 {
		t.Fatalf("second EnsureCLISession failed: %q", ag2.SessionErr)
	}

	// Hold the writer lock: active-keep must still be served from sessCache
	// without touching SQLite.
	wtx, err := a.s.db.W.BeginTx(a.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wtx.Rollback() }()

	shortCtx, cancel := context.WithTimeout(a.ctx, 150*time.Millisecond)
	defer cancel()
	if got := a.s.EnsureCLISession(shortCtx, ag, "active-keep", "chiron", "antigravity", "/work/app"); got != sid {
		t.Fatalf("active-keep was wiped from sessCache: got=%d want=%d err=%q", got, sid, ag.SessionErr)
	}
}

func explainPlan(t *testing.T, s *Service, query string, args ...any) string {
	t.Helper()
	rows, err := s.db.R.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed: %v\nquery: %s", err, query)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	return strings.Join(lines, "\n")
}

func TestSQLiteHotspotQueryPlansUseIndexes(t *testing.T) {
	a, _, _ := firstEnv(t)

	cases := []struct {
		name      string
		query     string
		args      []any
		wantSub   string
		forbidSub string
	}{
		{
			name: "countActive",
			query: `SELECT count(*) FROM agent_sessions
				WHERE user_id = ? AND cli != 'claude' AND ended_at IS NULL
				  AND state NOT IN ('idle', 'ended') AND runner_job IS NULL AND last_seen_at > ?`,
			args:      []any{1, int64(1000)},
			wantSub:   "agent_sessions_active_nonclaude",
			forbidSub: "agent_sessions_cwd",
		},
		{
			name: "countCreatedPerDay",
			query: `SELECT count(*) FROM agent_sessions
				WHERE user_id = ? AND via_header = 1 AND cli != 'claude' AND started_at > ?`,
			args:      []any{1, int64(1000)},
			wantSub:   "agent_sessions_header_created",
			forbidSub: "agent_sessions_cwd",
		},
		{
			name: "mergedInto",
			query: `SELECT EXISTS (SELECT 1 FROM pull_requests
				WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ? AND state = 'merged')`,
			args:      []any{1, "Jess/waypoint", "main"},
			wantSub:   "pull_requests_merged_base_ref",
			forbidSub: "pull_requests_forge_repo_head",
		},
		{
			name: "branchVerifierAudits",
			query: `SELECT a.id FROM code_audits a
				WHERE a.pr_id IS NULL AND a.forge_id = ? AND a.repo = ? COLLATE NOCASE AND a.id > ?
				  AND a.status = 'done' AND a.purpose = '' AND a.base = ?`,
			args:      []any{1, "Jess/waypoint", 10, "main"},
			wantSub:   "code_audits_branch_verifier",
			forbidSub: "INTEGER PRIMARY KEY",
		},
		{
			name: "fixedAfterCheck",
			query: `SELECT count(*) > 0, coalesce(max(coalesce(f.decided_at, 0)), 0)
				FROM code_audit_findings f
				WHERE f.state = 'fixed'
				  AND f.audit_id IN (
					SELECT ? UNION SELECT ? UNION
					SELECT ca.id FROM code_audits ca
					WHERE ca.request_key >= ? AND ca.request_key < ? AND (ca.request_key = ? OR ca.request_key >= ?) AND ca.id < ?
				  )
				  AND (f.audit_id = ? OR coalesce(f.decided_at, 0) > ?)`,
			args:      []any{10, 5, "review-round:1:check", "review-round:1:check;", "review-round:1:check", "review-round:1:check:", 10, 10, int64(1000)},
			wantSub:   "sqlite_autoindex_code_audit_findings_1",
			forbidSub: "SCAN f",
		},
		{
			name: "expireRequestsEnded",
			query: `SELECT r.id FROM requests r WHERE ` + expirable + `
				AND EXISTS (SELECT 1 FROM agent_sessions s WHERE s.id = r.session_id AND s.state = 'ended')`,
			args:      nil,
			wantSub:   "requests_open_expirable",
			forbidSub: "SCAN agent_sessions",
		},
		{
			name:      "bugMistakes",
			query:     `SELECT i.id, p.id ` + mistakeBugFixes + ` ORDER BY i.id, p.id`,
			args:      []any{1, int64(0)},
			wantSub:   "SEARCH p USING INTEGER PRIMARY KEY",
			forbidSub: "SCAN p",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := explainPlan(t, a.s, tc.query, tc.args...)
			if !strings.Contains(plan, tc.wantSub) {
				t.Errorf("plan missing %q:\n%s", tc.wantSub, plan)
			}
			if tc.forbidSub != "" && strings.Contains(plan, tc.forbidSub) {
				t.Errorf("plan unexpectedly contains %q:\n%s", tc.forbidSub, plan)
			}
		})
	}
}
