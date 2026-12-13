package core

import (
	"strings"
	"testing"
	"time"
)

// seedBindLoad fills the tables bindOwnSessions reads with production-like
// volume (WP-2338: its prestarted-session UPDATE held the single writer for
// 5 to 10 seconds every minute on a 4.8 GB database): sessions of the user in
// worktrees, typed_prompts of every kind consumed over time, and a few open
// started steps that no session ever binds.
func seedBindLoad(t *testing.T, a *apEnv, sessions, prompts, steps int) {
	t.Helper()
	uid, pid := a.admin.User.ID, a.p.ID
	now := a.clockNow().UnixMilli()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := a.s.db.W.ExecContext(a.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Sessions begin before the steps do, so none of them can bind.
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
		INSERT INTO agent_sessions (user_id, machine, cli_id, worktree, project_id, started_at, last_seen_at)
		SELECT ?, 'seed', 'seed-' || i, 1, ?, ? - 86400000 * 30 + i * 1000, ? FROM n`, sessions, uid, pid, now, now)
	var first int64
	if err := a.s.db.W.QueryRowContext(a.ctx, `SELECT min(id) FROM agent_sessions WHERE cli_id = 'seed-1'`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
		INSERT INTO typed_prompts (session_id, user_id, hash, kind, created_at, expires_at, consumed_at)
		SELECT ? + i % ?, ?, 'h' || i,
			CASE i % 4 WHEN 0 THEN ? ELSE 'message' END, ? - 86400000 * 30 + i * 1000, ? + 1, ? - 86400000 * 30 + i * 1000 FROM n`,
		prompts, first, sessions, uid, TypedKickoff, now, now, now)
	issue := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Seeded", Agent: "claude"})
	for i := 0; i < steps; i++ {
		exec(`INSERT INTO autopilot_steps (user_id, project_id, session_id, stop_at, state, due_at, next_issue, created_at, updated_at)
			VALUES (?, ?, NULL, ?, ?, ?, ?, ?, ?)`, uid, pid, now, StepStarted, now, issue.ID, now-3600000, now-60000)
	}
	exec(`ANALYZE`)
}

func TestBindOwnSessionsIsCheapOnALargeDatabase(t *testing.T) {
	a := newSweepEnv(t)
	seedBindLoad(t, a, 150000, 300000, 20)
	now := a.clockNow().UnixMilli()
	rows, err := a.s.db.W.QueryContext(a.ctx, `EXPLAIN QUERY PLAN `+bindPrestartedSQL, TypedKickoff, a.admin.User.ID, a.p.ID, StepStarted, now)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var d string
		if err := rows.Scan(&id, &parent, &unused, &d); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, d)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(plan, "\n")
	if !strings.Contains(all, "agent_sessions_worktree_started") || strings.Contains(all, "SCAN x") {
		t.Errorf("the prestarted-session bind reads sessions without agent_sessions_worktree_started:\n%s", all)
	}
	start := time.Now()
	if err := a.s.bindOwnSessions(a.ctx, a.admin.User.ID, a.p.ID, now); err != nil {
		t.Fatal(err)
	}
	// It held the writer 5 to 10 s in production; on an index it takes
	// milliseconds, so this bound only fails on a scan of every session.
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("bindOwnSessions took %v with 150k sessions and 20 open steps", d)
	}
}
