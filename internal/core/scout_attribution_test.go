package core

import "testing"

// A scout's session claims no task, so its cost counts toward the task its
// parent session was on (WP-ADR129).
func TestScoutAttributionFollowsTheParentSessionsTask(t *testing.T) {
	e := newAnalyticsEnv(t)
	alpha := e.project(e.me, "Alpha", "kanban")
	parentTask := e.issue(e.me, IssueInput{Project: alpha.Key, Title: "Search"})
	ownTask := e.issue(e.me, IssueInput{Project: alpha.Key, Title: "Export"})
	ag := agentActor(e.me, "anthropic/claude-code")

	start := func(cli, spawnedBy string) int64 {
		t.Helper()
		res, err := e.s.SessionHook(e.ctx, ag, []HookEvent{hook("box", cli, "SessionStart", func(h *HookEvent) {
			h.Source, h.SpawnedBy = "startup", spawnedBy
		})})
		if err != nil {
			t.Fatal(err)
		}
		return res.Session
	}

	parent := start("parent-cli", "")
	e.run(parent, parentTask.ID, e.hour(-1), 0)
	start("scout-cli", ScoutSpawnedByPrefix+"parent-cli")
	claiming := start("claiming-cli", ScoutSpawnedByPrefix+"parent-cli")
	e.run(claiming, ownTask.ID, e.hour(0), 0)
	// This parent left its task hours before it scouted.
	left := start("left-cli", "")
	e.run(left, parentTask.ID, e.hour(-9), e.hour(-8))
	start("late-scout-cli", ScoutSpawnedByPrefix+"left-cli")
	start("orphan-scout-cli", ScoutSpawnedByPrefix+"no-such-cli")

	var runSession int64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT session_id FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL`, parentTask.ID).Scan(&runSession); err != nil {
		t.Fatal(err)
	}
	if runSession != parent {
		t.Errorf("the parent's run moved to session %d, want %d", runSession, parent)
	}

	const model = "claude-haiku-5-5"
	row := func(session string, n int64) UsageMessageRow {
		return msg(e.hour(0), session, "acme/web", model, "main", n, 1000, 100, 0, 0, 0)
	}
	e.ingest(e.me, "c1", "box", UsageChunk{Messages: []UsageMessageRow{
		row("scout-cli", 1), row("claiming-cli", 2), row("late-scout-cli", 4), row("orphan-scout-cli", 8),
	}})

	trends := e.trends(e.me, UsageQuery{})
	for key, want := range map[string]float64{parentTask.Key: 1, ownTask.Key: 2} {
		r := taskRow(trends, key)
		if r == nil || float64(r.Messages) != want {
			t.Errorf("%s trend row = %+v, want %v messages", key, r, want)
		}
	}
	if got := float64(trends.NoTask.Messages); got != 12 {
		t.Errorf("messages on no task = %v, want 12 (the late and orphan scouts)", got)
	}

	usage, err := e.s.UsageForTask(e.ctx, e.me, UsageQuery{}, parentTask.Key)
	if err != nil {
		t.Fatal(err)
	}
	if float64(usage.Messages) != 1 {
		t.Errorf("%s usage = %v messages, want the scout's 1", parentTask.Key, usage.Messages)
	}

	// Start-zero parent span (issue_id set on parent with no agent_runs) and
	// runGrace boundary (59m inside grace vs 61m outside grace).
	noRunTask := e.issue(e.me, IssueInput{Project: alpha.Key, Title: "NoRun"})
	graceTask := e.issue(e.me, IssueInput{Project: alpha.Key, Title: "Grace"})
	noRunParent := start("norun-parent", "")
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, noRunTask.ID, noRunParent); err != nil {
		t.Fatal(err)
	}
	start("norun-scout", ScoutSpawnedByPrefix+"norun-parent")

	graceParent := start("grace-parent", "")
	runEnd := e.hour(-2)
	e.run(graceParent, graceTask.ID, e.hour(-3), runEnd)
	startAt := func(cli, spawnedBy string, atMS int64) {
		t.Helper()
		id := start(cli, spawnedBy)
		if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE agent_sessions SET started_at = ?, last_seen_at = ? WHERE id = ?`, atMS, e.hour(0), id); err != nil {
			t.Fatal(err)
		}
	}
	startAt("grace-in-scout", ScoutSpawnedByPrefix+"grace-parent", runEnd+runGrace-60_000)
	startAt("grace-out-scout", ScoutSpawnedByPrefix+"grace-parent", runEnd+runGrace+60_000)

	e.ingest(e.me, "c2", "box", UsageChunk{Messages: []UsageMessageRow{
		row("norun-scout", 3), row("grace-in-scout", 5), row("grace-out-scout", 7),
	}})
	trends2 := e.trends(e.me, UsageQuery{})
	for key, want := range map[string]float64{noRunTask.Key: 3, graceTask.Key: 5} {
		r := taskRow(trends2, key)
		if r == nil || float64(r.Messages) != want {
			t.Errorf("%s trend row = %+v, want %v messages", key, r, want)
		}
	}
	if got := float64(trends2.NoTask.Messages); got != 19 {
		t.Errorf("messages on no task = %v, want 19 (12 earlier + 7 past runGrace)", got)
	}
}

// A session may only attribute to a distinct parent session belonging to the
// same user on the same machine: cross-user scout:<other-cli> claims are
// rejected at hook ingest AND ignored during admin who=all queries (5946.4).
func TestScoutAttributionRejectsCrossUserAndSelfParentClaims(t *testing.T) {
	e := newAnalyticsEnv(t)
	bob := e.user("bob", false)
	alpha := e.project(e.me, "Alpha", "kanban")
	aliceTask := e.issue(e.me, IssueInput{Project: alpha.Key, Title: "Alice task"})

	aliceAg := agentActor(e.me, "anthropic/claude-code")
	bobAg := agentActor(bob, "anthropic/claude-code")

	startFor := func(ag *Actor, cli, spawnedBy string) int64 {
		t.Helper()
		res, err := e.s.SessionHook(e.ctx, ag, []HookEvent{hook("box", cli, "SessionStart", func(h *HookEvent) {
			h.Source, h.SpawnedBy = "startup", spawnedBy
		})})
		if err != nil {
			t.Fatal(err)
		}
		return res.Session
	}

	aliceParent := startFor(aliceAg, "alice-parent", "")
	e.run(aliceParent, aliceTask.ID, e.hour(-1), 0)

	// 1. Bob attempts to claim Alice's parent session via SessionHook:
	// touchSession must drop the cross-user spawned_by claim.
	bobSpoof := startFor(bobAg, "bob-spoof", ScoutSpawnedByPrefix+"alice-parent")
	var stored string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT spawned_by FROM agent_sessions WHERE id = ?`, bobSpoof).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "" {
		t.Errorf("cross-user spawned_by persisted as %q, want empty", stored)
	}

	// Self-claim and empty parent claim are also dropped.
	selfSess := startFor(aliceAg, "self-cli", ScoutSpawnedByPrefix+"self-cli")
	emptySess := startFor(aliceAg, "empty-cli", ScoutSpawnedByPrefix)
	for name, id := range map[string]int64{"self": selfSess, "empty": emptySess} {
		var sp string
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT spawned_by FROM agent_sessions WHERE id = ?`, id).Scan(&sp); err != nil {
			t.Fatal(err)
		}
		if sp != "" {
			t.Errorf("%s spawned_by persisted as %q, want empty", name, sp)
		}
	}

	// 2. Even if a pre-existing DB row already carries a cross-user
	// scout:<alice-parent> value (or Bob creates a dummy session sharing the
	// same cli_id without a run), admin who=all must NOT attribute Bob's usage
	// to Alice's task.
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE agent_sessions SET spawned_by = ? WHERE id = ?`,
		ScoutSpawnedByPrefix+"alice-parent", bobSpoof); err != nil {
		t.Fatal(err)
	}
	startFor(bobAg, "alice-parent", "") // Bob's own session with the same cli_id, no task

	const model = "claude-haiku-5-5"
	e.ingest(bob, "b1", "box", UsageChunk{Messages: []UsageMessageRow{
		msg(e.hour(0), "bob-spoof", "acme/web", model, "main", 6, 1000, 100, 0, 0, 0),
	}})
	// Legitimate same-user scout for Alice still attributes to aliceTask.
	startFor(aliceAg, "alice-scout", ScoutSpawnedByPrefix+"alice-parent")
	e.ingest(e.me, "a1", "box", UsageChunk{Messages: []UsageMessageRow{
		msg(e.hour(0), "alice-scout", "acme/web", model, "main", 2, 1000, 100, 0, 0, 0),
	}})

	trends := e.trends(e.admin, UsageQuery{User: "all"})
	if r := taskRow(trends, aliceTask.Key); r == nil || float64(r.Messages) != 2 {
		t.Errorf("who=all %s row = %+v, want only Alice's 2 messages (not Bob's 6)", aliceTask.Key, r)
	}
	if got := float64(trends.NoTask.Messages); got != 6 {
		t.Errorf("who=all NoTask messages = %v, want Bob's 6", got)
	}
}
