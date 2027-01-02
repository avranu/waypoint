package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// ensureCLISessionActiveCountSQL mirrors the exact active non-claude CLI cap
// count query in Service.EnsureCLISessionWithContext (internal/core/sessions.go).
const ensureCLISessionActiveCountSQL = `SELECT count(*) FROM agent_sessions WHERE user_id = ? AND cli != 'claude' AND ended_at IS NULL AND state NOT IN (?, ?) AND last_seen_at > ?`

func TestEnsureCLISessionActiveCLIIndexQueryPlan(t *testing.T) {
	e := newEnv(t)
	other := e.user("other", false)

	now := e.clockNow()
	nowMS := now.UnixMilli()
	staleMS := now.Add(-sessionIdleAfter - time.Hour).UnixMilli()
	activeCutoff := now.Add(-sessionIdleAfter).UnixMilli()

	// Seed realistic history for the target user plus noise for another user.
	tx, err := e.s.db.W.BeginTx(e.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(e.ctx, `INSERT INTO agent_sessions(
		user_id, machine, cli_id, cli, agent, cwd, state, started_at, last_seen_at, ended_at, kind
	) VALUES (?, 'box', ?, ?, ?, '/work/app', ?, ?, ?, ?, 'yours')`)
	if err != nil {
		t.Fatal(err)
	}
	insert := func(uid int64, cliID, cli, agent, state string, lastSeen int64, ended any) {
		t.Helper()
		if _, err := stmt.ExecContext(e.ctx, uid, cliID, cli, agent, state, lastSeen-1000, lastSeen, ended); err != nil {
			t.Fatal(err)
		}
	}

	// Historical ended non-claude rows (both old and recent).
	for i := range 300 {
		seen := staleMS - int64(i)*1000
		if i%3 == 0 {
			seen = nowMS - int64(i)*100
		}
		insert(e.admin.User.ID, fmt.Sprintf("ended-%d", i), "codex", "openai/codex", SessionEnded, seen, seen)
	}
	// Historical stale (past idle cutoff) non-claude rows with ended_at IS NULL.
	for i := range 300 {
		seen := staleMS - int64(i)*1000
		insert(e.admin.User.ID, fmt.Sprintf("stale-%d", i), "antigravity", "google/antigravity", SessionWorking, seen, nil)
	}
	// Recent idle non-claude rows (excluded by state NOT IN).
	for i := range 100 {
		insert(e.admin.User.ID, fmt.Sprintf("idle-%d", i), "codex", "openai/codex", SessionIdle, nowMS-int64(i)*100, nil)
	}
	// Active claude rows (excluded by partial WHERE cli != 'claude').
	for i := range 100 {
		insert(e.admin.User.ID, fmt.Sprintf("claude-%d", i), "claude", "anthropic/claude-code", SessionWorking, nowMS-int64(i)*100, nil)
	}
	// Active non-claude rows that must be counted.
	const wantActive = 12
	for i := range wantActive {
		cli, agent, state := "codex", "openai/codex", SessionWorking
		if i%2 == 0 {
			cli, agent, state = "antigravity", "google/antigravity", SessionWaiting
		}
		insert(e.admin.User.ID, fmt.Sprintf("active-%d", i), cli, agent, state, nowMS-int64(i)*100, nil)
	}
	// Another user's active non-claude rows.
	for i := range 20 {
		insert(other.User.ID, fmt.Sprintf("other-active-%d", i), "codex", "openai/codex", SessionWorking, nowMS-int64(i)*100, nil)
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var got int
	if err := e.s.db.W.QueryRowContext(e.ctx, ensureCLISessionActiveCountSQL,
		e.admin.User.ID, SessionIdle, SessionEnded, activeCutoff).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != wantActive {
		t.Fatalf("active count = %d, want %d", got, wantActive)
	}

	checkPlan := func(t *testing.T) {
		t.Helper()
		rows, err := e.s.db.W.QueryContext(e.ctx, "EXPLAIN QUERY PLAN "+ensureCLISessionActiveCountSQL,
			e.admin.User.ID, SessionIdle, SessionEnded, activeCutoff)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN failed: %v", err)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(details, "\n")
		if !strings.Contains(joined, "COVERING INDEX agent_sessions_active_cli_count") {
			t.Fatalf("expected COVERING INDEX agent_sessions_active_cli_count, got:\n%s", joined)
		}
		if strings.Contains(joined, "agent_sessions_cli") {
			t.Fatalf("unexpected fallback to agent_sessions_cli:\n%s", joined)
		}
		if strings.Contains(joined, "SCAN agent_sessions") {
			t.Fatalf("unexpected full table scan:\n%s", joined)
		}
	}

	t.Run("before ANALYZE", checkPlan)

	if _, err := e.s.db.W.ExecContext(e.ctx, "ANALYZE"); err != nil {
		t.Fatal(err)
	}

	t.Run("after ANALYZE", checkPlan)
}

func TestEnsureCLISessionActiveCLICap(t *testing.T) {
	e := newEnv(t)
	other := e.user("other-cap", false)

	now := e.clockNow()
	nowMS := now.UnixMilli()
	staleMS := now.Add(-sessionIdleAfter - time.Hour).UnixMilli()

	// Seed rows that must NOT count toward the cap.
	insert := func(uid int64, cliID, cli, agent, state string, lastSeen int64, ended any) int64 {
		t.Helper()
		res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(
			user_id, machine, cli_id, cli, agent, cwd, state, started_at, last_seen_at, ended_at, kind
		) VALUES (?, 'box', ?, ?, ?, '/work/app', ?, ?, ?, ?, 'yours')`,
			uid, cliID, cli, agent, state, lastSeen-1000, lastSeen, ended)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	for i := range 20 {
		insert(e.admin.User.ID, fmt.Sprintf("hist-ended-%d", i), "codex", "openai/codex", SessionEnded, nowMS, nowMS)
		insert(e.admin.User.ID, fmt.Sprintf("hist-stale-%d", i), "antigravity", "google/antigravity", SessionWorking, staleMS, nil)
		insert(e.admin.User.ID, fmt.Sprintf("hist-idle-%d", i), "codex", "openai/codex", SessionIdle, nowMS, nil)
		insert(e.admin.User.ID, fmt.Sprintf("hist-claude-%d", i), "claude", "anthropic/claude-code", SessionWorking, nowMS, nil)
		insert(other.User.ID, fmt.Sprintf("other-active-%d", i), "codex", "openai/codex", SessionWorking, nowMS, nil)
	}

	var firstActiveID int64
	for i := range maxActiveCLISessionsPerUser {
		state := SessionWorking
		if i%2 == 1 {
			state = SessionWaiting
		}
		id := insert(e.admin.User.ID, fmt.Sprintf("active-%d", i), "codex", "openai/codex", state, nowMS-int64(i)*1000, nil)
		if i == 0 {
			firstActiveID = id
		}
	}

	// 65th new non-claude session must be refused at the active cap.
	ag65 := &Actor{User: e.admin.User, Agent: "google/antigravity"}
	if got := e.s.EnsureCLISessionWithContext(e.ctx, ag65, CLISessionContext{
		CLIID: "active-65", Machine: "box", CLI: "antigravity", Cwd: "/work/app",
	}); got != 0 || ag65.SessionErr != activeCapErr {
		t.Fatalf("65th session = (%d, %q), want (0, %q)", got, ag65.SessionErr, activeCapErr)
	}

	// An already-active session is still allowed at the cap.
	agExisting := &Actor{User: e.admin.User, Agent: "openai/codex"}
	if got := e.s.EnsureCLISessionWithContext(e.ctx, agExisting, CLISessionContext{
		CLIID: "active-0", Machine: "box", CLI: "codex", Cwd: "/work/app",
	}); got != firstActiveID || agExisting.SessionErr != "" {
		t.Fatalf("existing active session = (%d, %q), want (%d, \"\")", got, agExisting.SessionErr, firstActiveID)
	}

	// Reviving a stale/idle/ended row at the cap must also be refused.
	for _, id := range []string{"hist-ended-0", "hist-stale-0", "hist-idle-0"} {
		agRevive := &Actor{User: e.admin.User, Agent: "openai/codex"}
		if got := e.s.EnsureCLISessionWithContext(e.ctx, agRevive, CLISessionContext{
			CLIID: id, Machine: "box", CLI: "codex", Cwd: "/work/app",
		}); got != 0 || agRevive.SessionErr != activeCapErr {
			t.Fatalf("reviving %s at cap = (%d, %q), want (0, %q)", id, got, agRevive.SessionErr, activeCapErr)
		}
	}

	// Ending one active session frees a slot for the 65th session.
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE agent_sessions SET state = ?, ended_at = ? WHERE user_id = ? AND cli_id = 'active-1'`,
		SessionEnded, nowMS, e.admin.User.ID); err != nil {
		t.Fatal(err)
	}
	ag65Retry := &Actor{User: e.admin.User, Agent: "google/antigravity"}
	if got := e.s.EnsureCLISessionWithContext(e.ctx, ag65Retry, CLISessionContext{
		CLIID: "active-65", Machine: "box", CLI: "antigravity", Cwd: "/work/app",
	}); got == 0 || ag65Retry.SessionErr != "" {
		t.Fatalf("65th session after ending one = (%d, %q), want (non-zero, \"\")", got, ag65Retry.SessionErr)
	}

	// Letting another active session pass sessionIdleAfter frees a slot for the 66th session.
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE agent_sessions SET last_seen_at = ? WHERE user_id = ? AND cli_id = 'active-2'`,
		now.Add(-sessionIdleAfter-time.Second).UnixMilli(), e.admin.User.ID); err != nil {
		t.Fatal(err)
	}
	ag66 := &Actor{User: e.admin.User, Agent: "google/antigravity"}
	if got := e.s.EnsureCLISessionWithContext(e.ctx, ag66, CLISessionContext{
		CLIID: "active-66", Machine: "box", CLI: "antigravity", Cwd: "/work/app",
	}); got == 0 || ag66.SessionErr != "" {
		t.Fatalf("66th session after one expired = (%d, %q), want (non-zero, \"\")", got, ag66.SessionErr)
	}
}
