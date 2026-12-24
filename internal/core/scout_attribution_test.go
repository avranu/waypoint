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
