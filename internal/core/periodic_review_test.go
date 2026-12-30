package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/periodicreview"
)

func healthyDiskSpace(string) (int64, int64, error) {
	return 500 << 30, 1000 << 30, nil
}

func TestPeriodicReviewMigrationAndConfig(t *testing.T) {
	e := newEnv(t)
	e.s.diskSpace = healthyDiskSpace
	p := e.project(e.admin, "Waypoint", "")
	viewer := e.user("pat", false)
	editor := e.user("alex", false)
	if err := e.s.SetMember(e.ctx, e.admin, p.Key, "pat", "viewer"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetMember(e.ctx, e.admin, p.Key, "alex", "editor"); err != nil {
		t.Fatal(err)
	}

	// Defaults before any config is saved.
	view, err := e.s.GetPeriodicReviewConfig(e.ctx, viewer, p.Key)
	if err != nil {
		t.Fatalf("GetPeriodicReviewConfig: %v", err)
	}
	if view.ProjectKey != p.Key {
		t.Fatalf("ProjectKey = %q, want %q", view.ProjectKey, p.Key)
	}
	if view.Config.Enabled {
		t.Error("expected default Enabled=false")
	}
	if view.Config.Model.CLI != periodicreview.DefaultModelCLI || view.Config.Model.Model != periodicreview.DefaultModelName {
		t.Errorf("default model = %+v", view.Config.Model)
	}
	if len(view.Config.Checks) != 19 {
		t.Errorf("default checks = %d, want 19", len(view.Config.Checks))
	}
	if len(view.Heartbeat) != 3 {
		t.Errorf("heartbeat count = %d, want 3", len(view.Heartbeat))
	}

	// Non-owners cannot update config.
	cfg := view.Config
	cfg.Enabled = true
	if _, err := e.s.UpdatePeriodicReviewConfig(e.ctx, viewer, p.Key, cfg); !errors.Is(err, ErrForbidden) {
		t.Errorf("viewer UpdatePeriodicReviewConfig err = %v, want ErrForbidden", err)
	}
	if _, err := e.s.UpdatePeriodicReviewConfig(e.ctx, editor, p.Key, cfg); !errors.Is(err, ErrForbidden) {
		t.Errorf("editor UpdatePeriodicReviewConfig err = %v, want ErrForbidden", err)
	}

	// Owner updates toggles, schedule extra prompt, disables a built-in check, and adds a custom check.
	cfg.TimeZone = "UTC"
	cfg.Daily.WakeOnlyOnChange = true
	cfg.Daily.ExtraPrompt = "Watch database lock contention closely."
	cfg.Checks[0].Enabled = false
	cfg.Checks = append(cfg.Checks, periodicreview.CheckConfig{
		ID:      "custom_api_latency",
		Title:   "Custom API p99 latency",
		Cadence: periodicreview.CadenceDaily,
		Enabled: true,
		Prompt:  "Check HTTP API p99 latency spikes.",
	})

	updated, err := e.s.UpdatePeriodicReviewConfig(e.ctx, e.admin, p.Key, cfg)
	if err != nil {
		t.Fatalf("owner UpdatePeriodicReviewConfig: %v", err)
	}
	if !updated.Config.Enabled || !updated.Config.Daily.WakeOnlyOnChange {
		t.Fatalf("updated config flags not persisted: %+v", updated.Config)
	}
	if updated.Config.Daily.ExtraPrompt != "Watch database lock contention closely." {
		t.Errorf("ExtraPrompt = %q", updated.Config.Daily.ExtraPrompt)
	}
	if len(updated.Config.Checks) != 20 {
		t.Errorf("checks = %d, want 20", len(updated.Config.Checks))
	}
	if updated.Config.Checks[0].Enabled {
		t.Error("expected disabled builtin check to stay disabled")
	}
	if updated.NextRuns[periodicreview.CadenceDaily] == nil {
		t.Error("expected NextRuns[daily] when enabled")
	}
	if updated.UpdatedAt == nil {
		t.Error("expected UpdatedAt to be set")
	}
}

func TestPeriodicReviewHealthSnapshotCollectors(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	now := ae.clockNow()
	nowMS := now.UnixMilli()
	hourMS := time.Hour.Milliseconds()
	dayMS := (24 * time.Hour).Milliseconds()

	p, err := ae.s.projectByRef(ae.ctx, ae.s.db.R, ae.p.Key)
	if err != nil {
		t.Fatal(err)
	}
	var forgeID int64
	if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, p.ID).Scan(&forgeID); err != nil {
		t.Fatalf("read project_repos: %v", err)
	}
	repo := "me/app"

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := ae.s.db.W.ExecContext(ae.ctx, q, args...); err != nil {
			t.Fatalf("seed SQL failed:\n%s\nerr: %v", q, err)
		}
	}

	// Find status IDs for todo, in_progress, done.
	statusID := func(cat string) int64 {
		var id int64
		if err := ae.s.db.R.QueryRow(`SELECT id FROM statuses WHERE project_id = ? AND category = ? LIMIT 1`, p.ID, cat).Scan(&id); err != nil {
			t.Fatalf("status %s: %v", cat, err)
		}
		return id
	}
	todoStatus := statusID("todo")
	inProgStatus := statusID("in_progress")
	doneStatus := statusID("done")

	// Seed issues:
	// 1. Dup-session & dup-PR issue
	issDup := ae.issue(ae.admin, IssueInput{Project: p.Key, Title: "Duplicate dispatch issue"})
	// 2. Stranded work + stale in-progress issue (>24h untouched, no active session)
	issStranded := ae.issue(ae.admin, IssueInput{Project: p.Key, Title: "Stranded stale task"})
	exec(`UPDATE issues SET status_id = ?, updated_at = ? WHERE id = ?`, inProgStatus, nowMS-36*hourMS, issStranded.ID)
	// 3. Done parent with open child
	issParent := ae.issue(ae.admin, IssueInput{Project: p.Key, Title: "Done parent"})
	exec(`UPDATE issues SET status_id = ?, resolved_at = ? WHERE id = ?`, doneStatus, nowMS-hourMS, issParent.ID)
	issChild := ae.issue(ae.admin, IssueInput{Project: p.Key, Title: "Open child", Parent: issParent.Key})
	// 4. Stale To Do > 30d
	issStaleTodo := ae.issue(ae.admin, IssueInput{Project: p.Key, Title: "Very old todo"})
	exec(`UPDATE issues SET status_id = ?, updated_at = ? WHERE id = ?`, todoStatus, nowMS-45*dayMS, issStaleTodo.ID)

	// 1) CI runs, jobs, tests, stalled merge, merged PR.
	// ci_runs keeps finished runs only; one is older than the 24h its totals cover.
	exec(`INSERT INTO ci_runs(forge_id, repo, number, status, created_at, started_at, stopped_at) VALUES
		(?, ?, 3, 'failure', ?, ?, ?),
		(?, ?, 4, 'success', ?, ?, ?),
		(?, ?, 5, 'failure', ?, ?, ?)`,
		forgeID, repo, nowMS-2*hourMS, nowMS-2*hourMS+60*1000, nowMS-2*hourMS+180*1000,
		forgeID, repo, nowMS-3*hourMS, nowMS-3*hourMS+30*1000, nowMS-3*hourMS+90*1000,
		forgeID, repo, nowMS-48*hourMS, nowMS-48*hourMS, nowMS-48*hourMS+60*1000,
	)
	// What runs now is the CI board's: a run stuck for two days counts, a
	// waiting one doesn't, nor does another project's.
	ciRepo := func(project int64, name string, active ...ActionRun) *ciRepoData {
		return &ciRepoData{ref: ciRepoRef{forge: &Forge{ID: forgeID, token: "t"}, repo: name, projects: []ciProject{{id: project}}}, active: active}
	}
	ae.s.ciBoard.snap = &ciSnapshot{at: now, repos: []*ciRepoData{
		ciRepo(p.ID, repo, ActionRun{ID: 6, Index: 6, Status: "running", Created: now.Add(-48 * time.Hour)}, ActionRun{ID: 7, Index: 7, Status: "waiting", Created: now}),
		ciRepo(p.ID+1000, "me/other", ActionRun{ID: 8, Index: 8, Status: "running", Created: now}),
	}}
	ae.s.ciBoard.at = now
	exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, name, status, started_at, ended_at, wait_s) VALUES
		(?, ?, 101, 3, 'test', 'failure', ?, ?, 45),
		(?, ?, 102, 4, 'test', 'success', ?, ?, 15)`,
		forgeID, repo, nowMS-2*hourMS, nowMS-2*hourMS+120*1000,
		forgeID, repo, nowMS-3*hourMS, nowMS-3*hourMS+60*1000,
	)
	exec(`INSERT INTO ci_tests(id, forge_id, repo, package, name) VALUES (1, ?, ?, 'internal/core', 'TestSlowThing')`, forgeID, repo)
	exec(`INSERT INTO ci_test_runs(test_id, task_id, sha, outcome, ms, at) VALUES (1, 101, 'abc', 'pass', 12500, ?)`, nowMS-hourMS)

	// Pull requests:
	// PR 10: open, armed >2h ago (stalled merge), linked to issDup, 4 code_audits (churn), has CodeRabbit comment
	// PR 11: open, ci_state='pending' (queued CI!), linked to issDup (duplicate open PR!), NO CodeRabbit comment
	// PR 12: merged in window, NO code_audits and NO work_log review (zero gate merge), open-to-merge = 120m, has fix_proof proven
	// PR 13: merged in window, has fix_proof passes (not proven)
	exec(`INSERT INTO pull_requests(id, forge_id, repo, number, title, state, ci_state, url, commits, created_at, updated_at, opened_at, merged_at, armed_at) VALUES
		(10, ?, ?, 10, 'Churn PR', 'open', 'passed', 'https://forge.test/me/app/pulls/10', 9, ?, ?, ?, NULL, ?),
		(11, ?, ?, 11, 'Second PR for same issue', 'open', 'pending', 'https://forge.test/me/app/pulls/11', 2, ?, ?, ?, NULL, NULL),
		(12, ?, ?, 12, 'Unreviewed merge', 'merged', 'passed', 'https://forge.test/me/app/pulls/12', 1, ?, ?, ?, ?, NULL),
		(13, ?, ?, 13, 'Fix without proof', 'merged', 'passed', 'https://forge.test/me/app/pulls/13', 1, ?, ?, ?, ?, NULL)`,
		forgeID, repo, nowMS-4*hourMS, nowMS-hourMS, nowMS-4*hourMS, nowMS-3*hourMS,
		forgeID, repo, nowMS-2*hourMS, nowMS-hourMS, nowMS-2*hourMS,
		forgeID, repo, nowMS-5*hourMS, nowMS-hourMS, nowMS-3*hourMS, nowMS-hourMS,
		forgeID, repo, nowMS-6*hourMS, nowMS-2*hourMS, nowMS-4*hourMS, nowMS-2*hourMS,
	)
	exec(`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, state, created_at) VALUES
		(?, 'forgejo', 'pull', 'https://forge.test/me/app/pulls/10', ?, 10, 'open', ?),
		(?, 'forgejo', 'pull', 'https://forge.test/me/app/pulls/11', ?, 11, 'open', ?)`,
		issDup.ID, repo, nowMS-4*hourMS,
		issDup.ID, repo, nowMS-2*hourMS,
	)

	// 2) Server problems, job_health, collector_health, ai_calls, stalled_jobs, babysits.
	exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count)
		VALUES ('forge sync', 'connection refused', 'me/app', 'error', ?, ?, 5, ?, 5)`,
		nowMS-5*hourMS, nowMS-hourMS, nowMS-5*hourMS)
	// A failed job_health entry is listed but not stalled. One is stalled when a
	// run, or skipping because of it, outlasts what its period allows: at work
	// for a while is healthy, and a slow job gets longer than a fast one.
	exec(`INSERT INTO job_health(name, last_result, last_note, last_end)
		VALUES ('forge sync', 'failed', 'timeout', ?)`, nowMS-hourMS)
	minMS := time.Minute.Milliseconds()
	exec(`INSERT INTO job_health(name, period_ms, last_result, last_end, running_since, busy_since) VALUES
		('ci poll', ?, 'clean', ?, NULL, ?),
		('busy now', ?, 'clean', ?, ?, ?),
		('slow export', ?, 'clean', ?, ?, NULL),
		('hung sweep', ?, 'failed', ?, ?, NULL)`,
		minMS, nowMS-3*hourMS, nowMS-2*hourMS,
		minMS, nowMS-6*minMS, nowMS-5*minMS, nowMS-4*minMS,
		dayMS, nowMS-dayMS, nowMS-2*hourMS,
		minMS, nowMS-hourMS, nowMS-30*minMS)
	exec(`INSERT INTO collector_health(name, stalled_since, waiting, oldest_wait_at, last_output_at, checked_at, dropped, off)
		VALUES ('session_facts', ?, 4, ?, ?, ?, 3, 0)`,
		nowMS-3*hourMS, nowMS-4*hourMS, nowMS-5*hourMS, nowMS)
	exec(`INSERT INTO ai_calls(at, task, provider_id, model, outcome, tokens_in, tokens_out) VALUES
		(?, 'review', 1, 'grok-4', 'timeout', 0, 0),
		(?, 'review', 1, 'grok-4', 'timeout', 0, 0),
		(?, 'review', 1, 'grok-4', 'rate_limit', 0, 0),
		(?, 'title', 1, 'haiku', 'ok', 0, 0)`,
		nowMS-3*hourMS, nowMS-2*hourMS, nowMS-hourMS, nowMS-hourMS)
	// One active stalled_jobs spell (settled_at IS NULL) and one settled spell (must be ignored).
	exec(`INSERT INTO stalled_jobs(user_id, project_id, cli_session, task, started_at, quiet_from, seen_at, settled_at) VALUES
		(?, ?, 'cli-1', 't1', ?, ?, ?, NULL),
		(?, ?, 'cli-2', 't2', ?, ?, ?, ?)`,
		ae.admin.User.ID, p.ID, nowMS-2*hourMS, nowMS-hourMS, nowMS,
		ae.admin.User.ID, p.ID, nowMS-3*hourMS, nowMS-2*hourMS, nowMS-hourMS, nowMS-hourMS)
	exec(`INSERT INTO babysits(pr_id, state, model, owner_id, created_at, updated_at)
		VALUES (10, 'watching', 'opus', ?, ?, ?)`,
		ae.admin.User.ID, nowMS-30*hourMS, nowMS-26*hourMS)

	// 3) Duplicate agent sessions:
	// - sess-1 & sess-2 on issDup started 30m apart (true duplicate dispatch!)
	// - sess-retry-1 & sess-retry-2 on issStaleTodo 5h apart (ended before retry: NOT a duplicate!)
	// - sess-stuck >24h working
	exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, project_id, issue_id, model, state, started_at, last_seen_at, ended_at) VALUES
		(?, 'm1', 'sess-1', ?, ?, 'claude-sonnet', 'ended', ?, ?, ?),
		(?, 'm1', 'sess-2', ?, ?, '', 'ended', ?, ?, ?),
		(?, 'm1', 'sess-retry-1', ?, ?, 'claude-sonnet', 'ended', ?, ?, ?),
		(?, 'm1', 'sess-retry-2', ?, ?, 'claude-sonnet', 'ended', ?, ?, ?),
		(?, 'm1', 'sess-stuck', ?, NULL, 'claude-opus', 'working', ?, ?, NULL)`,
		ae.admin.User.ID, p.ID, issDup.ID, nowMS-90*60*1000, nowMS-50*60*1000, nowMS-50*60*1000,
		ae.admin.User.ID, p.ID, issDup.ID, nowMS-60*60*1000, nowMS-30*60*1000, nowMS-30*60*1000,
		ae.admin.User.ID, p.ID, issStaleTodo.ID, nowMS-8*hourMS, nowMS-7*hourMS, nowMS-7*hourMS,
		ae.admin.User.ID, p.ID, issStaleTodo.ID, nowMS-3*hourMS, nowMS-2*hourMS, nowMS-2*hourMS,
		ae.admin.User.ID, p.ID, nowMS-30*hourMS, nowMS-26*hourMS,
	)

	// 4) Stranded work rows:
	// - Active open issue (issStranded) within 30d -> counted
	// - Done issue (issParent) -> ignored
	// - Old row (>30d) on open issue -> ignored
	exec(`INSERT INTO stranded_work(issue_id, branch, top, unpushed, file_count, why, at, pushed) VALUES
		(?, 'feat/stranded', '/tmp/wt1', 2, 0, 'exit', ?, ''),
		(?, 'feat/done-old', '/tmp/wt2', 1, 0, 'exit', ?, ''),
		(?, 'feat/ancient', '/tmp/wt3', 1, 0, 'exit', ?, '')`,
		issStranded.ID, nowMS-2*hourMS,
		issParent.ID, nowMS-2*hourMS,
		issStaleTodo.ID, nowMS-45*dayMS)

	// 5) Reviews: work_log, review_quota_events, CodeRabbit comments, code_audits & unexplained rejection, fix_proofs.
	// Unfinished: a round interrupted in the window, and ones still pending or
	// running too long, though they began before it. Not the ones under way, nor
	// what ended before the window.
	for _, r := range []struct {
		state        string
		created, run int64 // how long ago, in ms; run 0: not started
	}{
		{"done", 3 * hourMS, 3 * hourMS},
		{"skipped", hourMS, 0},
		{"interrupted", hourMS, hourMS},
		{"running", 20 * dayMS, 20 * dayMS},
		{"pending", 2 * hourMS, 0},
		{"running", 4 * hourMS, 5 * minMS},
		{"pending", 5 * minMS, 0},
		{"interrupted", 20 * dayMS, 20 * dayMS},
		{"skipped", 20 * dayMS, 0},
	} {
		var started any
		if r.run != 0 {
			started = nowMS - r.run
		}
		exec(`INSERT INTO work_log(issue_id, project_id, kind, state, created_at, updated_at, started_at) VALUES (?, ?, 'review', ?, ?, ?, ?)`,
			issChild.ID, p.ID, r.state, nowMS-r.created, nowMS-r.created, started)
	}
	exec(`INSERT INTO review_quota_events(project_id, user_id, strategy, created_at)
		VALUES (?, ?, 'skipped_low_quota', ?)`, p.ID, ae.admin.User.ID, nowMS-hourMS)
	exec(`INSERT INTO review_comments(pr_id, kind, ext_id, author, body, created_at, updated_at, seen_at)
		VALUES (10, 'comment', 'cr-1', 'coderabbitai[bot]', 'Looks good', ?, ?, ?)`, nowMS-hourMS, nowMS-hourMS, nowMS-hourMS)
	for i := 1; i <= 4; i++ {
		exec(`INSERT INTO code_audits(id, project_id, forge_id, repo, target, pr_id, pr_number, owner_id, created_at)
			VALUES (?, ?, ?, ?, 'pr', 10, 10, ?, ?)`, i, p.ID, forgeID, repo, ae.admin.User.ID, nowMS-hourMS)
	}
	exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, severity, state, note, decided_at)
		VALUES (1, 1, 'Missing check', 'high', 'rejected', 'nah', ?)`, nowMS-hourMS)
	exec(`INSERT INTO fix_proofs(pr_id, outcome, proved_at) VALUES (12, 'proven', ?), (13, 'passes', ?)`, nowMS-hourMS, nowMS-hourMS)

	// 6) Requests & refused risky_commands.
	exec(`INSERT INTO requests(project_id, number, user_id, kind, title, body, state, created_at, updated_at) VALUES
		(?, 1, ?, 'question', 'Fresh design question', 'Should we use A or B?', 'open', ?, ?),
		(?, 2, ?, 'action', 'Old stale request', 'Still waiting', 'open', ?, ?),
		(?, 3, ?, 'permission', 'Need agents.manage', 'My token lacks agents.manage permission, please run: wp grant', 'open', ?, ?)`,
		p.ID, ae.admin.User.ID, nowMS-dayMS, nowMS-dayMS,
		p.ID, ae.admin.User.ID, nowMS-20*dayMS, nowMS-20*dayMS,
		p.ID, ae.admin.User.ID, nowMS-2*dayMS, nowMS-2*dayMS,
	)
	exec(`INSERT INTO risky_commands(user_id, at, machine, session, repo, issue_id, kind, level, outcome, source)
		VALUES (?, ?, 'm1', 's1', ?, ?, 'delete', 'high', 'refused', 'hook')`,
		ae.admin.User.ID, nowMS-hourMS, repo, issDup.ID)

	// 7) Usage: usage_sessions multi-compaction & fact_tool_calls wp CLI errors.
	exec(`INSERT INTO usage_sessions(user_id, machine, session, repo, first_at, last_at, compactions)
		VALUES (?, 'm1', 'u1', ?, ?, ?, 3)`,
		ae.admin.User.ID, repo, nowMS-4*hourMS, nowMS-hourMS)
	exec(`INSERT INTO fact_tool_calls(user_id, machine, session, file, gen, parser_version, uid, seq, at, thread, tool, target, target_kind, is_error) VALUES
		(?, 'm1', 'u1', 'f1', 1, 1, 't1', 1, ?, 'main', 'Bash', 'wp next WP-1', 'command', 0),
		(?, 'm1', 'u1', 'f1', 1, 1, 't2', 2, ?, 'main', 'Bash', 'wp ship --bad', 'command', 1)`,
		ae.admin.User.ID, nowMS-hourMS,
		ae.admin.User.ID, nowMS-hourMS,
	)

	// 8) Backlog: active goal with zero issue work (even with a design self-row in goal_traces!),
	// scoped ungrounded open issue, and open mistake class.
	exec(`INSERT INTO design_notes(id, project_id, kind, title, status, created_at, updated_at)
		VALUES (501, ?, 'goal', 'Zero work goal', 'active', ?, ?)`, p.ID, nowMS-dayMS, nowMS-dayMS)
	exec(`INSERT OR REPLACE INTO goal_traces(item_type, item_id, project_id, grounding, goal_id, hops, person_touches, scoped, computed_at) VALUES
		('design', 501, ?, 'person_goal', 501, 0, 1, 1, ?),
		('issue', ?, ?, 'none', NULL, 0, 0, 1, ?)`,
		p.ID, nowMS, issStaleTodo.ID, p.ID, nowMS)
	exec(`INSERT INTO mistake_classes(project_id, key, label, issue_id, created_at)
		VALUES (?, 'ci:flake', 'Recurring flake', ?, ?)`, p.ID, issDup.ID, nowMS-dayMS)
	// A class whose task was deleted (issue_id set NULL) is declined, not open.
	exec(`INSERT INTO mistake_classes(project_id, key, label, issue_id, created_at)
		VALUES (?, 'ci:declined', 'Declined check', NULL, ?)`, p.ID, nowMS-dayMS)

	res, err := ae.s.HealthSnapshot(ae.ctx, ae.admin, p.Key, 7)
	if err != nil {
		t.Fatalf("HealthSnapshot: %v", err)
	}
	snap := res.Snapshot
	if len(snap.Errors) != 0 {
		t.Fatalf("expected 0 collector errors, got %+v", snap.Errors)
	}

	// Verify CI metrics.
	if snap.CI.QueuedRuns != 1 || snap.CI.RunningRuns != 1 || snap.CI.FailedRuns24h != 1 || snap.CI.TotalRuns24h != 2 {
		t.Errorf("CI runs = %+v", snap.CI)
	}
	if snap.CI.StalledMerges != 1 {
		t.Errorf("CI StalledMerges = %d, want 1", snap.CI.StalledMerges)
	}
	if snap.CI.QueueWaitP90Sec != 45 || snap.CI.RunDurationP90Sec != 120 || snap.CI.OpenToMergeP50Min != 120 {
		t.Errorf("CI latencies = wait_p90=%.1f dur_p90=%.1f merge_p50=%.1f", snap.CI.QueueWaitP90Sec, snap.CI.RunDurationP90Sec, snap.CI.OpenToMergeP50Min)
	}
	if len(snap.CI.SlowestTests) != 1 || snap.CI.SlowestTests[0].Name != "TestSlowThing" {
		t.Errorf("CI SlowestTests = %+v", snap.CI.SlowestTests)
	}

	// Verify Problems metrics (settled stalled_jobs row and the failed, unstalled job_health
	// entry are not counted -> StalledJobs == 3: 1 active stalled_job + 2 stuck job_health).
	if snap.Problems.UnackedProblems != 1 || snap.Problems.StalledCollectors != 1 || snap.Problems.DroppedSessions != 3 {
		t.Errorf("Problems = %+v", snap.Problems)
	}
	if snap.Problems.StalledJobs != 3 || snap.Problems.FailingAITasks != 2 || snap.Problems.StaleBabysits != 1 || snap.Problems.StuckSessions != 1 {
		t.Errorf("Problems details = %+v", snap.Problems)
	}
	jobs := map[string]string{}
	for _, j := range snap.Problems.Jobs {
		jobs[j.Name] = j.Status
	}
	if want := map[string]string{"forge sync": "failed", "ci poll": "stuck", "hung sweep": "stuck"}; !maps.Equal(jobs, want) {
		t.Errorf("Problems.Jobs = %v, want %v", jobs, want)
	}
	// The last error is the latest failure's, not the last one by name.
	if f := snap.Problems.AITaskFailures; len(f) == 0 || f[0].Kind != "review" || f[0].LastError != "rate_limit" || !f[0].LastAt.Equal(msTime(nowMS-hourMS)) {
		t.Errorf("Problems.AITaskFailures = %+v, want review's last error rate_limit", f)
	}

	// Verify Duplicates metrics (retry 5h apart on issStaleTodo is NOT flagged).
	if snap.Duplicates.DuplicateDispatchCount != 1 || snap.Duplicates.DuplicatePRCount != 1 {
		t.Errorf("Duplicates = %+v", snap.Duplicates)
	}

	// Verify Stranded metrics (closed issue & >30d stranded_work rows ignored -> UnpushedBranches == 1).
	if snap.Stranded.UnpushedBranches != 1 || snap.Stranded.DoneWithOpenChild != 1 || snap.Stranded.TotalStranded != 3 {
		t.Errorf("Stranded = %+v", snap.Stranded)
	}

	// Verify Reviews metrics.
	if snap.Reviews.UnfinishedRounds != 3 || snap.Reviews.SkipReviewCount != 2 || snap.Reviews.SkipMissingRetro != 1 {
		t.Errorf("Reviews rounds/skips = %+v", snap.Reviews)
	}
	if snap.Reviews.ZeroGateMerges < 1 || snap.Reviews.CodeRabbitMissing < 1 || snap.Reviews.RejectedUnexplained != 1 || snap.Reviews.ChurnPRCount != 1 {
		t.Errorf("Reviews quality = %+v", snap.Reviews)
	}
	if !snap.Reviews.HasFixProofRate || snap.Reviews.FixProofRatePct != 50 {
		t.Errorf("FixProofRate = %v %.1f", snap.Reviews.HasFixProofRate, snap.Reviews.FixProofRatePct)
	}

	// Verify Requests metrics and R-N ID formatting.
	if snap.Requests.OpenCount != 3 || snap.Requests.StaleOver14dCount != 1 || snap.Requests.QuestionableCount != 1 || snap.Requests.GuardBlocksNoReq != 1 {
		t.Errorf("Requests = %+v", snap.Requests)
	}
	if len(snap.Requests.Flagged) < 2 || snap.Requests.Flagged[0].ID != "R-2" || snap.Requests.Flagged[1].ID != "R-3" {
		t.Errorf("Flagged requests should use R-N IDs, got %+v", snap.Requests.Flagged)
	}

	// Verify Usage metrics.
	if snap.Usage.SessionsCount != 5 || snap.Usage.EmptyModelSessions != 1 || snap.Usage.MultiCompactionSessions != 1 || snap.Usage.HeavyModelBabysits != 1 || snap.Usage.RateLimit429Count != 1 {
		t.Errorf("Usage = %+v", snap.Usage)
	}
	if snap.Usage.WPCommandCount != 2 || snap.Usage.WPErrorRatePct != 50 {
		t.Errorf("Usage WP CLI = %d %.1f%%", snap.Usage.WPCommandCount, snap.Usage.WPErrorRatePct)
	}

	// Verify Backlog metrics (goal self-row ignored -> ZeroWorkGoals == 1; scoped ungrounded -> 1).
	if snap.Backlog.StaleTodoOver30d != 1 || snap.Backlog.ZeroWorkGoals != 1 || snap.Backlog.UngroundedOpenIssues != 1 || snap.Backlog.OpenMistakeClasses != 1 || snap.Backlog.MistakesNoDetCheck != 1 {
		t.Errorf("Backlog = %+v", snap.Backlog)
	}

	// Verify Anomalies & Markdown.
	if len(snap.Anomalies) == 0 {
		t.Error("expected deterministic anomalies to be populated")
	}
	if !strings.Contains(res.Markdown, "Project Health Snapshot ("+p.Key+")") {
		t.Errorf("unexpected markdown:\n%s", res.Markdown)
	}

	// Verify Delta computation uses most recent 'done' run and ignores newer 'quiet' runs.
	cleanBase := periodicreview.Snapshot{
		ProjectKey: p.Key,
		CapturedAt: now.Add(-48 * time.Hour),
		WindowDays: 7,
	}
	cleanBytes, _ := json.Marshal(cleanBase)
	quietBase := periodicreview.Snapshot{
		ProjectKey: p.Key,
		CapturedAt: now.Add(-24 * time.Hour),
		WindowDays: 7,
		Problems:   periodicreview.ProblemsSnapshot{UnackedProblems: 99},
	}
	quietBytes, _ := json.Marshal(quietBase)
	exec(`INSERT INTO periodic_review_runs(project_id, cadence, period_key, trigger_kind, status, server_wide, snapshot_json, started_at, finished_at) VALUES
		(?, 'daily', '2026-10-03', 'scheduled', 'done', 0, ?, ?, ?),
		(?, 'daily', '2026-10-04', 'scheduled', 'quiet', 0, ?, ?, ?)`,
		p.ID, string(cleanBytes), nowMS-2*dayMS, nowMS-2*dayMS,
		p.ID, string(quietBytes), nowMS-dayMS, nowMS-dayMS)

	res2, err := ae.s.HealthSnapshot(ae.ctx, ae.admin, p.Key, 7)
	if err != nil {
		t.Fatalf("HealthSnapshot with baseline: %v", err)
	}
	if !res2.Delta.HasBaseline || !res2.Delta.HasSignificantChange || len(res2.Delta.NewAnomalies) == 0 {
		t.Errorf("expected significant delta with new anomalies, got %+v", res2.Delta)
	}
	if res2.Delta.PrevCapturedAt == nil || !res2.Delta.PrevCapturedAt.Equal(cleanBase.CapturedAt) {
		t.Errorf("baseline should be 'done' run (%v), not newer 'quiet' run (%v)", cleanBase.CapturedAt, res2.Delta.PrevCapturedAt)
	}
}

func TestPeriodicReviewSchedulerQuietAndIdempotency(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	ae.setClock(time.Date(2026, 10, 5, 7, 5, 0, 0, time.UTC))

	cfg := periodicreview.DefaultConfig()
	cfg.Enabled = true
	cfg.TimeZone = "UTC"
	cfg.Daily.Enabled = true
	cfg.Daily.At = "07:00"
	cfg.Daily.WakeOnlyOnChange = true
	cfg.Weekly.Enabled = false
	cfg.Monthly.Enabled = false

	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
		t.Fatalf("UpdatePeriodicReviewConfig: %v", err)
	}

	// First tick: project is clean -> quiet run, zero runner jobs enqueued.
	ae.s.CheckPeriodicReviews(ae.ctx)

	runs, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily, 10)
	if err != nil {
		t.Fatalf("ListPeriodicReviewRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(runs))
	}
	if runs[0].Status != periodicreview.StatusQuiet || runs[0].PeriodKey != "2026-10-05" || runs[0].TriggerKind != periodicreview.TriggerScheduled {
		t.Fatalf("run[0] = %+v", runs[0])
	}
	var jobCount int
	if err := ae.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs WHERE source IN ('periodic_review','periodic_review_verify')`).Scan(&jobCount); err != nil {
		t.Fatal(err)
	}
	if jobCount != 0 {
		t.Errorf("quiet run enqueued %d runner jobs, want 0", jobCount)
	}

	// Second tick in same period: must NOT duplicate.
	ae.setClock(time.Date(2026, 10, 5, 7, 15, 0, 0, time.UTC))
	ae.s.CheckPeriodicReviews(ae.ctx)

	runs2, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs2) != 1 {
		t.Fatalf("second tick created duplicate run: got %d runs", len(runs2))
	}

	// A failed scheduled run holds the period only until it is retryable; the
	// retry is a new attempt and the failed run stays as history.
	failedAt := time.Date(2026, 10, 5, 7, 20, 0, 0, time.UTC).UnixMilli()
	if _, err := ae.s.db.W.Exec(`UPDATE periodic_review_runs SET status = ?, started_at = ?, error = 'no runner' WHERE id = ?`,
		periodicreview.StatusFailed, failedAt, runs2[0].ID); err != nil {
		t.Fatal(err)
	}
	ae.setClock(time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)) // under an hour: still held
	ae.s.CheckPeriodicReviews(ae.ctx)
	runs3, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs3) != 1 || runs3[0].Status != periodicreview.StatusFailed {
		t.Fatalf("failed run retried before periodicReviewRetryAfter: %+v", runs3)
	}
	ae.setClock(time.Date(2026, 10, 5, 8, 30, 0, 0, time.UTC))
	ae.s.CheckPeriodicReviews(ae.ctx)
	runs4, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs4) != 2 || runs4[0].Status != periodicreview.StatusQuiet || runs4[0].PeriodKey != "2026-10-05" {
		t.Fatalf("quiet retry did not land as a new attempt: %+v", runs4)
	}
	if runs4[1].ID != runs2[0].ID || runs4[1].Status != periodicreview.StatusFailed || runs4[1].Error != "no runner" {
		t.Fatalf("retry erased the failed run's history: %+v", runs4[1])
	}

	// Every attempt fails: the period gets periodicReviewMaxAttempts runs, no more.
	clock := time.Date(2026, 10, 5, 8, 30, 0, 0, time.UTC)
	for i := 0; i < 2*periodicReviewMaxAttempts; i++ {
		if _, err := ae.s.db.W.Exec(`UPDATE periodic_review_runs SET status = ? WHERE project_id = ? AND period_key = '2026-10-05'`,
			periodicreview.StatusFailed, ae.p.ID); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(periodicReviewRetryAfter + time.Minute)
		ae.setClock(clock)
		ae.s.CheckPeriodicReviews(ae.ctx)
	}
	var attempts int
	if err := ae.s.db.R.QueryRow(`SELECT count(*) FROM periodic_review_runs WHERE project_id = ? AND period_key = '2026-10-05'`, ae.p.ID).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != periodicReviewMaxAttempts {
		t.Fatalf("a period whose runs keep failing got %d runs, want %d", attempts, periodicReviewMaxAttempts)
	}
}

// The delta baseline is the last done run; with none, the first quiet run, so
// wake_only_on_change on a clean project still gets a baseline to wake on.
func TestPeriodicReviewBaselineSnapshot(t *testing.T) {
	ae := newAgentEnv(t)
	insert := func(status string, startedAt int64, key string) {
		t.Helper()
		snap := fmt.Sprintf(`{"project_key":%q,"captured_at":%q}`, ae.p.Key, time.UnixMilli(startedAt).UTC().Format(time.RFC3339))
		if _, err := ae.s.db.W.Exec(`INSERT INTO periodic_review_runs(project_id, cadence, period_key, trigger_kind, status, server_wide, snapshot_json, started_at)
			VALUES (?, 'daily', ?, 'scheduled', ?, 0, ?, ?)`, ae.p.ID, key, status, snap, startedAt); err != nil {
			t.Fatal(err)
		}
	}
	at := func(day int) int64 { return time.Date(2026, 10, day, 7, 0, 0, 0, time.UTC).UnixMilli() }
	baseline := func() time.Time {
		t.Helper()
		snap := ae.s.latestPeriodicSnapshot(ae.ctx, ae.p.ID, periodicreview.CadenceDaily, false)
		if snap == nil {
			t.Fatal("no baseline snapshot")
		}
		return snap.CapturedAt
	}

	if ae.s.latestPeriodicSnapshot(ae.ctx, ae.p.ID, periodicreview.CadenceDaily, false) != nil {
		t.Fatal("baseline before any run")
	}
	insert(periodicreview.StatusQuiet, at(1), "2026-10-01")
	insert(periodicreview.StatusQuiet, at(2), "2026-10-02")
	insert(periodicreview.StatusFailed, at(3), "2026-10-03")
	if got := baseline(); got.UnixMilli() != at(1) {
		t.Errorf("with only quiet runs the baseline is %v, want the first quiet run", got)
	}
	insert(periodicreview.StatusDone, at(4), "2026-10-04")
	insert(periodicreview.StatusDone, at(5), "2026-10-05")
	insert(periodicreview.StatusQuiet, at(6), "2026-10-06")
	if got := baseline(); got.UnixMilli() != at(5) {
		t.Errorf("baseline is %v, want the last done run", got)
	}
}

func TestPeriodicReviewFullLifecycleAndFallback(t *testing.T) {
	t.Run("antigravity_primary_and_haiku_verify_fail_closed", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace

		// Register a runner that supports both antigravity and claude + FeatureConfine.
		agBox := ae.runner(ae.admin, "ag-box", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "antigravity"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureUnreported}
		})

		cfg := periodicreview.DefaultConfig()
		cfg.Enabled = false // manual trigger test; keep scheduled ticks off
		cfg.VerifyCoverage = true
		if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
			t.Fatal(err)
		}
		// A non-admin member keeps the run project-scoped, so it gets a report
		// Page (a run with server-wide telemetry doesn't).
		ae.user("lifecycle_viewer", false)
		if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "lifecycle_viewer", "viewer"); err != nil {
			t.Fatal(err)
		}

		// Issues the reviewer comments on: one gets a comment during the run,
		// the other gets none and must not count as commented.
		commented := ae.issue(ae.admin, IssueInput{Project: ae.p.Key, Title: "Existing runner issue"})
		uncommented := ae.issue(ae.admin, IssueInput{Project: ae.p.Key, Title: "Untouched old issue"})

		// Trigger manual daily review.
		run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
		if err != nil {
			t.Fatalf("TriggerPeriodicReview: %v", err)
		}
		if run.Status != periodicreview.StatusRunning || run.RunnerJobID == nil {
			t.Fatalf("run after trigger = status %q job %v error %q", run.Status, run.RunnerJobID, run.Error)
		}
		if run.Model != "antigravity/gemini-4-neon:high" {
			t.Errorf("model = %q, want antigravity/gemini-4-neon:high", run.Model)
		}

		// Runner claims the primary review job.
		work := ae.rpoll(ae.admin, agBox)
		if work.Job == nil {
			t.Fatal("expected primary JobAgent to be claimed by agBox")
		}
		if work.Job.Kind != JobAgent {
			t.Fatalf("primary job kind = %q, want %q", work.Job.Kind, JobAgent)
		}
		in := agentJobOf(t, work.Job)
		if in.CLI != "antigravity" || in.Model != "gemini-4-neon" || in.Effort != "high" || in.Permission != AgentEditRun || in.JSONSchema == "" {
			t.Fatalf("unexpected primary AgentJob: %+v", in)
		}

		// The reviewer, with its job's token, files a task, a request and a
		// comment; it also reports a key it never filed. During the run a
		// person files a task and comments on the issue the reviewer never
		// touched: neither is the reviewer's, so neither counts as filed by it.
		reviewer, err := ae.s.TokenActor(ae.ctx, work.Job.Token)
		if err != nil || reviewer.Agent == "" {
			t.Fatalf("reviewer's job token: actor %+v err %v", reviewer, err)
		}
		filedTask := ae.issue(reviewer, IssueInput{Project: ae.p.Key, Title: "Fix CI queue stall"})
		humanTask := ae.issue(ae.admin, IssueInput{Project: ae.p.Key, Title: "Filed by a person during the run"})
		nowMS := ae.s.nowMS()
		if _, err := ae.s.db.W.Exec(`INSERT INTO requests(project_id, number, user_id, agent, kind, title, state, created_at, updated_at)
			VALUES (?, 42, ?, ?, 'question', 'Approve runner scaling budget', 'open', ?, ?)`, ae.p.ID, ae.admin.User.ID, reviewer.Agent, nowMS, nowMS); err != nil {
			t.Fatal(err)
		}
		if _, err := ae.s.db.W.Exec(`INSERT INTO requests(project_id, number, user_id, kind, title, state, created_at, updated_at)
			VALUES (?, 43, ?, 'question', 'Asked by a person', 'open', ?, ?)`, ae.p.ID, ae.admin.User.ID, nowMS, nowMS); err != nil {
			t.Fatal(err)
		}
		if _, err := ae.s.AddComment(ae.ctx, reviewer, commented.Key, "Seen again in the review."); err != nil {
			t.Fatal(err)
		}
		if _, err := ae.s.AddComment(ae.ctx, ae.admin, uncommented.Key, "A person's comment during the run."); err != nil {
			t.Fatal(err)
		}

		// Complete primary job with structured report (1 high finding, 1 filed task, 1 filed request, 1 made-up key).
		primaryStructured := map[string]any{
			"summary":        "Found one stalled CI runner and filed follow-ups.",
			"overall_status": "critical",
			"check_results": []map[string]any{
				{"check_id": "ci_backlog", "status": "finding", "summary": "Queue wait spiked", "finding_count": 1},
				{"check_id": "alerts_and_problems", "status": "ok", "summary": "No unacked problems"},
			},
			"findings": []map[string]any{
				{
					"check_id":   "ci_backlog",
					"title":      "CI queue wait p90 exceeded threshold",
					"severity":   "high",
					"confidence": "high",
					"recurrence": "new",
					"summary":    "Queue wait reached 18m.",
					"evidence":   "ci_runs #3 and #4 waited >15m",
					"filed_key":  filedTask.Key,
				},
			},
			"filed_items": []map[string]any{
				{"kind": "task", "key": filedTask.Key, "title": "Fix CI queue stall", "check_id": "ci_backlog"},
				{"kind": "request", "key": "R-42", "title": "Approve runner scaling budget", "check_id": "ci_backlog"},
				{"kind": "task", "key": ae.p.Key + "-9999", "title": "Never filed", "check_id": "ci_backlog"},
				{"kind": "comment", "key": commented.Key, "title": "Seen again", "check_id": "ci_backlog"},
				{"kind": "comment", "key": uncommented.Key, "title": "Never commented", "check_id": "ci_backlog"},
				{"kind": "task", "key": humanTask.Key, "title": "A person's", "check_id": "ci_backlog"},
				{"kind": "request", "key": "R-43", "title": "A person's", "check_id": "ci_backlog"},
			},
		}
		ae.finish(work.Job.ID, "done", map[string]any{"answer": "Completed daily review.", "structured": primaryStructured}, "")

		// Scheduler tick processes primary completion -> creates Page -> enqueues Haiku JobReview verifier.
		ae.s.CheckPeriodicReviews(ae.ctx)

		mid, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if mid.Status != periodicreview.StatusVerifying || mid.VerifyJobID == nil {
			t.Fatalf("mid run = status %q verify_job %v error %q", mid.Status, mid.VerifyJobID, mid.Error)
		}
		if mid.PageID == nil || mid.PageCode == "" {
			t.Fatalf("expected persistent report Page, got id=%v code=%q", mid.PageID, mid.PageCode)
		}
		// The made-up key, the comment never made and the person's task and
		// request are dropped and become a finding of their own.
		if mid.FindingsCount != 2 || len(mid.FiledIssues) != 2 || len(mid.FiledRequests) != 1 {
			t.Fatalf("parsed counts = findings=%d issues=%d reqs=%d", mid.FindingsCount, len(mid.FiledIssues), len(mid.FiledRequests))
		}
		if mid.Report == nil || len(mid.Report.Findings) < 2 {
			t.Fatalf("mid run report = %+v, want the reviewer's finding and the filed_items one", mid.Report)
		}
		if mid.FiledIssues[0].Key != filedTask.Key || mid.FiledIssues[1].Key != commented.Key || mid.Report.Findings[0].FiledKey != filedTask.Key ||
			mid.Report.Findings[1].CheckID != "filed_items" || !strings.Contains(mid.Report.Findings[1].Evidence, ae.p.Key+"-9999") ||
			!strings.Contains(mid.Report.Findings[1].Evidence, uncommented.Key) || !strings.Contains(mid.Report.Findings[1].Evidence, humanTask.Key) ||
			!strings.Contains(mid.Report.Findings[1].Evidence, "R-43") {
			t.Fatalf("filed items not checked against Waypoint: issues=%+v findings=%+v", mid.FiledIssues, mid.Report.Findings)
		}

		// Claim verifier job and verify it is read-only Haiku JobReview.
		vWork := ae.rpoll(ae.admin, agBox)
		if vWork.Job == nil {
			t.Fatal("expected verifier JobReview to be claimed")
		}
		if vWork.Job.Kind != JobReview {
			t.Fatalf("verify job kind = %q, want %q", vWork.Job.Kind, JobReview)
		}
		vIn := agentJobOf(t, vWork.Job)
		if vIn.CLI != "claude" || vIn.Model != "haiku" || !vIn.ReadOnly || vIn.Permission != AgentRead {
			t.Fatalf("unexpected verify AgentJob: %+v", vIn)
		}

		// Verifier intentionally reports only 2 of the 9 daily checks -> fail-closed marks remaining 7 as missed.
		verifyStructured := map[string]any{
			"summary": "Only ci_backlog and alerts_and_problems were checked.",
			"checks": []map[string]any{
				{"check_id": "ci_backlog", "status": "verified", "evidence": "Cited ci_runs #3/#4"},
				{"check_id": "alerts_and_problems", "status": "verified", "evidence": "Checked job_problems"},
			},
		}
		ae.finish(vWork.Job.ID, "done", map[string]any{"answer": "Verified.", "structured": verifyStructured}, "")

		// Scheduler tick finalizes verification.
		ae.s.CheckPeriodicReviews(ae.ctx)

		done, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if done.Status != periodicreview.StatusDone || done.FinishedAt == nil {
			t.Fatalf("final run = status %q finished=%v", done.Status, done.FinishedAt)
		}
		if done.CoverageVerified == nil || *done.CoverageVerified {
			t.Fatalf("expected fail-closed CoverageVerified=false, got %v", done.CoverageVerified)
		}
		if done.Verification == nil || done.Verification.CheckedCount != 2 || done.Verification.MissedCount != 7 || done.Verification.AllChecked {
			t.Fatalf("unexpected verification = %+v", done.Verification)
		}

		// Verify report Page was updated with Coverage Verification section.
		pg, err := ae.s.GetPage(ae.ctx, ae.admin, *done.PageID)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(pg.Body, "## Executive Summary") || !strings.Contains(pg.Body, "## Coverage Verification") {
			t.Errorf("page body missing expected sections:\n%s", pg.Body)
		}

		// Verify project owner received a NotifyAudit notification.
		ns, _, err := ae.s.ListNotifications(ae.ctx, ae.admin, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		foundNotice := false
		for _, n := range ns {
			if n.Kind == NotifyAudit && strings.Contains(n.Title, ae.p.Key) && strings.Contains(n.Title, "daily health review") {
				foundNotice = true
				break
			}
		}
		if !foundNotice {
			t.Errorf("expected NotifyAudit notification for owner, got %+v", ns)
		}
	})

	// The reviewer is whoever its job's token acts as, fixed when the job was
	// enqueued: another owner saving the config while the run is in flight
	// changes the config's owner, not who filed the run's items.
	t.Run("config_saved_mid_run_keeps_reviewers_filed_items", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace
		coOwner := ae.user("co_owner", false)
		if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "co_owner", "owner"); err != nil {
			t.Fatal(err)
		}
		cfg := periodicreview.DefaultConfig()
		cfg.Enabled = false
		if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
			t.Fatal(err)
		}
		run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
		if err != nil || run.Status != periodicreview.StatusRunning {
			t.Fatalf("trigger: run %+v err %v", run, err)
		}
		claim := ae.take()
		reviewer, err := ae.s.TokenActor(ae.ctx, claim.Token)
		if err != nil || reviewer.Agent == "" {
			t.Fatalf("reviewer's job token: actor %+v err %v", reviewer, err)
		}
		filed := ae.issue(reviewer, IssueInput{Project: ae.p.Key, Title: "Filed by the reviewer"})

		if v, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, coOwner, ae.p.Key, cfg); err != nil || v.OwnerUserID != coOwner.ID() {
			t.Fatalf("co-owner's save: owner %d err %v", v.OwnerUserID, err)
		}

		ae.finish(claim.ID, "done", map[string]any{"answer": "Done.", "structured": map[string]any{
			"summary": "Filed one task.", "overall_status": "attention", "check_results": []map[string]any{}, "findings": []map[string]any{},
			"filed_items": []map[string]any{{"kind": "task", "key": filed.Key, "title": "Filed by the reviewer", "check_id": "ci_backlog"}},
		}}, "")
		ae.s.CheckPeriodicReviews(ae.ctx)

		got, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.FiledIssues) != 1 || got.FiledIssues[0].Key != filed.Key {
			t.Fatalf("filed issues after a mid-run config save = %+v, want %s", got.FiledIssues, filed.Key)
		}
		if got.Report == nil {
			t.Fatalf("run finished without its report: status %q error %q", got.Status, got.Error)
		}
		for _, f := range got.Report.Findings {
			if f.CheckID == "filed_items" {
				t.Fatalf("the reviewer's own item was reported missing: %+v", f)
			}
		}
	})

	t.Run("fallback_to_claude_opus_when_only_claude_runner_online", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace
		// newAgentEnv's default runner ae.box has claude, opencode, cursor — NOT antigravity!

		run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceWeekly)
		if err != nil {
			t.Fatalf("TriggerPeriodicReview: %v", err)
		}
		if run.Status != periodicreview.StatusRunning || run.Model != "claude/opus:high" {
			t.Fatalf("expected fallback to claude/opus:high, got status=%q model=%q err=%q", run.Status, run.Model, run.Error)
		}
		claim := ae.take()
		in := agentJobOf(t, claim)
		if in.CLI != "claude" || in.Model != "opus" {
			t.Fatalf("claimed fallback job = %s/%s, want claude/opus", in.CLI, in.Model)
		}
	})
}

func TestPeriodicReviewCancel(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace

	run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
	if err != nil {
		t.Fatalf("TriggerPeriodicReview: %v", err)
	}
	if run.Status != periodicreview.StatusRunning || run.RunnerJobID == nil {
		t.Fatalf("expected running review with job, got %+v", run)
	}

	cancelled, err := ae.s.CancelPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
	if err != nil {
		t.Fatalf("CancelPeriodicReviewRun: %v", err)
	}
	if cancelled.Status != periodicreview.StatusCancelled || cancelled.FinishedAt == nil {
		t.Fatalf("cancelled run = status=%q finished=%v", cancelled.Status, cancelled.FinishedAt)
	}

	var jobState string
	if err := ae.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, *run.RunnerJobID).Scan(&jobState); err != nil {
		t.Fatal(err)
	}
	if jobState != "cancelled" {
		t.Errorf("underlying runner job state = %q, want cancelled", jobState)
	}
}

func TestPeriodicReviewPrivacyAndScoping(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	ae.setClock(time.Date(2026, 10, 5, 7, 5, 0, 0, time.UTC))
	nowMS := ae.clockNow().UnixMilli()
	hourMS := time.Hour.Milliseconds()

	// Seed server-wide problems, usage_sessions, and cli_hours.
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count)
		VALUES ('secret-host-job', 'internal host error', 'host-1', 'error', ?, ?, 3, ?, 3)`,
		nowMS-hourMS, nowMS, nowMS-hourMS); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO usage_sessions(user_id, machine, session, repo, first_at, last_at, compactions)
		VALUES (?, 'm1', 'u-priv', 'me/app', ?, ?, 4)`,
		ae.admin.User.ID, nowMS-hourMS, nowMS); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO cli_hours(user_id, hour, machine, session, repo, model, agent, kind, head, detail, n) VALUES
		(?, ?, 'm1', 's1', 'me/app', 'sonnet', 'main', 'wp', 'ls', '', 10),
		(?, ?, 'm1', 's1', 'me/app', 'sonnet', 'main', 'error', 'ls', 'usage', 2)`,
		ae.admin.User.ID, nowMS-hourMS,
		ae.admin.User.ID, nowMS-hourMS); err != nil {
		t.Fatal(err)
	}

	// 1. Admin-only project: scheduled & manual runs DO include server-wide telemetry
	// in the stored snapshot and LLM prompt; the report stays on the run (no project Page).
	// Opt into AllowServerWideAutoFile here to verify redaction of filed items when an admin enables it
	// (default false is verified separately in TestPeriodicReviewServerWideReadOnlyToken).
	cfg := periodicreview.DefaultConfig()
	cfg.Enabled = true
	cfg.AllowServerWideAutoFile = true
	cfg.TimeZone = "UTC"
	cfg.Daily.Enabled = true
	cfg.Daily.At = "07:00"
	cfg.Daily.WakeOnlyOnChange = false
	cfg.Weekly.Enabled = false
	cfg.Monthly.Enabled = false
	cfg.VerifyCoverage = false
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
		t.Fatal(err)
	}

	ae.s.CheckPeriodicReviews(ae.ctx)
	adminRuns, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily, 10)
	if err != nil || len(adminRuns) != 1 {
		t.Fatalf("expected 1 scheduled run on admin-only project, got len=%d err=%v", len(adminRuns), err)
	}
	adminSchedRun, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, adminRuns[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if adminSchedRun.Snapshot.Problems.UnackedProblems != 1 || adminSchedRun.Snapshot.Resources.DiskFreeMB == 0 {
		t.Fatalf("admin-only scheduled run should include server-wide telemetry, got problems=%+v resources=%+v",
			adminSchedRun.Snapshot.Problems, adminSchedRun.Snapshot.Resources)
	}
	adminClaim := ae.take()
	adminJob := agentJobOf(t, adminClaim)
	if !strings.Contains(adminJob.Prompt, "secret-host-job") || !strings.Contains(adminJob.Prompt, "unacked_problems") {
		t.Errorf("admin-only scheduled run prompt missing server-wide telemetry")
	}
	if !strings.Contains(adminJob.Prompt, "Server-wide telemetry stays out of filed items") {
		t.Errorf("server-wide run prompt doesn't keep server-wide telemetry out of filed items")
	}
	adminManualRun, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceWeekly)
	if err != nil {
		t.Fatalf("admin manual TriggerPeriodicReview on admin-only project: %v", err)
	}
	if adminManualRun.Snapshot.Problems.UnackedProblems != 1 || adminManualRun.Snapshot.Resources.DiskFreeMB == 0 {
		t.Fatalf("admin-only manual run should include server-wide telemetry, got problems=%+v resources=%+v",
			adminManualRun.Snapshot.Problems, adminManualRun.Snapshot.Resources)
	}
	if _, err := ae.s.CancelPeriodicReviewRun(ae.ctx, ae.admin, adminManualRun.ID); err != nil {
		t.Fatal(err)
	}

	// A non-admin owner joins while the scheduled run is in flight. The run
	// was collected with server-wide telemetry, so its report, which quotes
	// it, gets no project Page, and the late owner's notice leaves it out.
	lateOwner := ae.user("late_owner", false)
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "late_owner", "owner"); err != nil {
		t.Fatal(err)
	}
	reviewer, err := ae.s.TokenActor(ae.ctx, adminClaim.Token)
	if err != nil || reviewer.Agent == "" {
		t.Fatalf("reviewer's job token: actor %+v err %v", reviewer, err)
	}
	filedTask := ae.issue(reviewer, IssueInput{Project: ae.p.Key, Title: "Free disk on host-1"})
	otherTask := ae.issue(reviewer, IssueInput{Project: ae.p.Key, Title: "Fix a failing host job"})
	if _, err := ae.s.AddComment(ae.ctx, reviewer, filedTask.Key, "Seen again."); err != nil {
		t.Fatal(err)
	}
	// On another issue a person comments during the run as well as the
	// reviewer: the reviewer's comment is what makes the filed item count.
	cleanComment := ae.issue(ae.admin, IssueInput{Project: ae.p.Key, Title: "Slow builds"})
	if _, err := ae.s.AddComment(ae.ctx, ae.admin, cleanComment.Key, "I think builds are slow."); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.AddComment(ae.ctx, reviewer, cleanComment.Key, "Builds wait on the runner queue."); err != nil {
		t.Fatal(err)
	}
	ae.finish(adminClaim.ID, "done", map[string]any{
		"answer": "Done",
		"structured": map[string]any{
			"summary":        "secret-host-job keeps failing on host-1.",
			"overall_status": "attention",
			"check_results":  []map[string]any{},
			"findings": []map[string]any{{
				"check_id": "alerts_and_problems", "title": "Host job failing", "severity": "high",
				"confidence": "high", "recurrence": "new", "summary": "secret-host-job failing",
				"evidence": "job_problems", "filed_key": filedTask.Key,
			}},
			"filed_items": []map[string]any{
				{"kind": "task", "key": filedTask.Key, "title": "Free disk on host-1", "reason": "secret-host-job", "check_id": "alerts_and_problems"},
				{"kind": "task", "key": otherTask.Key, "title": "Fix a failing host job", "check_id": "alerts_and_problems"},
				{"kind": "comment", "key": filedTask.Key, "title": "Seen again", "check_id": "alerts_and_problems"},
				{"kind": "comment", "key": cleanComment.Key, "title": "Queue wait", "check_id": "alerts_and_problems"},
			},
		},
	}, "")
	ae.s.CheckPeriodicReviews(ae.ctx)
	adminSchedDone, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, adminSchedRun.ID)
	if err != nil {
		t.Fatal(err)
	}
	if adminSchedDone.Status != periodicreview.StatusDone || adminSchedDone.PageID != nil || adminSchedDone.PageCode != "" {
		t.Fatalf("server-wide run should finish without a project Page: status=%q page=%v/%q err=%q",
			adminSchedDone.Status, adminSchedDone.PageID, adminSchedDone.PageCode, adminSchedDone.Error)
	}
	if adminSchedDone.Report == nil || !strings.Contains(adminSchedDone.Report.Summary, "secret-host-job") || len(adminSchedDone.FiledIssues) != 4 {
		t.Fatalf("admin should read the server-wide run's report on the run: %+v", adminSchedDone)
	}
	// No page at all, whatever its text: the project had none before the run.
	if pages, err := ae.s.ListPages(ae.ctx, lateOwner, PageQuery{Project: ae.p.Key}); err != nil || len(pages) != 0 {
		t.Errorf("the server-wide run left a project Page: pages=%+v err=%v", pages, err)
	}
	notices := func(a *Actor) []Notification {
		t.Helper()
		ns, _, err := ae.s.ListNotifications(ae.ctx, a, false, 20)
		if err != nil {
			t.Fatal(err)
		}
		var out []Notification
		for _, n := range ns {
			if n.Kind == NotifyAudit && strings.Contains(n.Title, "daily health review") {
				out = append(out, n)
			}
		}
		return out
	}
	if ns := notices(ae.admin); len(ns) != 1 || !strings.Contains(ns[0].Body, "secret-host-job") {
		t.Errorf("admin notice should carry the report summary: %+v", ns)
	}
	if ns := notices(lateOwner); len(ns) != 1 || strings.Contains(ns[0].Body, "secret-host-job") || strings.Contains(ns[0].Title, "finding") || strings.Contains(ns[0].URL, "/pages/") {
		t.Errorf("non-admin owner's notice leaked the server-wide report: %+v", ns)
	}

	// 2. Add non-admin viewer and editor -> project is now shared.
	viewer := ae.user("viewer_u", false)
	editor := ae.user("editor_u", false)
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "viewer_u", "viewer"); err != nil {
		t.Fatal(err)
	}
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "editor_u", "editor"); err != nil {
		t.Fatal(err)
	}

	// A non-admin who joins later gets none of the server-wide run: not its
	// report, and not its snapshot or delta either, rather than an edited copy
	// whose derived counts, summaries or resolved anomalies could still carry
	// server-wide state (c10278).
	asViewerOld, err := ae.s.GetPeriodicReviewRun(ae.ctx, viewer, adminSchedDone.ID)
	if err != nil {
		t.Fatalf("viewer GetPeriodicReviewRun: %v", err)
	}
	if !asViewerOld.ReportWithheld || asViewerOld.FindingsCount != 0 || asViewerOld.Report != nil || asViewerOld.ReportText != "" ||
		len(asViewerOld.FiledIssues) != 0 || asViewerOld.PageID != nil {
		t.Errorf("viewer GetPeriodicReviewRun leaked the server-wide run's report: %+v", asViewerOld)
	}
	viewerList, err := ae.s.ListPeriodicReviewRuns(ae.ctx, viewer, ae.p.Key, periodicreview.CadenceDaily, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range viewerList {
		if r.ID == adminSchedDone.ID && (!r.ReportWithheld || r.FindingsCount != 0 || r.CoverageVerified != nil || r.CoveragePct != nil || r.Summary != "" || len(r.FiledIssues) != 0 || r.PageID != nil) {
			t.Errorf("viewer ListPeriodicReviewRuns leaked the server-wide run's report: %+v", r)
		}
	}
	if asViewerOld.Snapshot != nil || asViewerOld.Delta != nil {
		t.Errorf("viewer GetPeriodicReviewRun sent the server-wide run's snapshot or delta: snap=%+v delta=%+v", asViewerOld.Snapshot, asViewerOld.Delta)
	}
	if cancelled, err := ae.s.CancelPeriodicReviewRun(ae.ctx, editor, adminSchedDone.ID); err != nil {
		t.Fatalf("editor CancelPeriodicReviewRun on a finished run: %v", err)
	} else if !cancelled.ReportWithheld || cancelled.Snapshot != nil || cancelled.Delta != nil || cancelled.Report != nil {
		t.Errorf("CancelPeriodicReviewRun sent a non-admin the server-wide run: %+v", cancelled)
	}

	// 3. Live HealthSnapshot: viewer never sees server-wide telemetry; admin still sees it live.
	vSnap, err := ae.s.HealthSnapshot(ae.ctx, viewer, ae.p.Key, 7)
	if err != nil {
		t.Fatalf("viewer HealthSnapshot: %v", err)
	}
	if vSnap.Snapshot.Problems.UnackedProblems != 0 || len(vSnap.Snapshot.Problems.Problems) != 0 {
		t.Errorf("viewer HealthSnapshot leaked server-wide problems: %+v", vSnap.Snapshot.Problems)
	}
	if vSnap.Snapshot.Resources.DiskFreeMB != 0 || vSnap.Snapshot.Resources.DBSizeMB != 0 {
		t.Errorf("viewer HealthSnapshot leaked host resources: %+v", vSnap.Snapshot.Resources)
	}
	if vSnap.Snapshot.Usage.MultiCompactionSessions != 0 || vSnap.Snapshot.Usage.WPErrorRatePct != 0 {
		t.Errorf("viewer HealthSnapshot leaked cross-user usage: %+v", vSnap.Snapshot.Usage)
	}
	aSnap, err := ae.s.HealthSnapshot(ae.ctx, ae.admin, ae.p.Key, 7)
	if err != nil {
		t.Fatalf("admin HealthSnapshot: %v", err)
	}
	if aSnap.Snapshot.Problems.UnackedProblems != 1 || aSnap.Snapshot.Resources.DiskFreeMB == 0 {
		t.Errorf("admin live HealthSnapshot should still include server-wide telemetry: problems=%+v resources=%+v",
			aSnap.Snapshot.Problems, aSnap.Snapshot.Resources)
	}

	// 4. Non-admin editor TriggerPeriodicReview on shared project must NOT capture server-wide telemetry.
	edRun, err := ae.s.TriggerPeriodicReview(ae.ctx, editor, ae.p.Key, periodicreview.CadenceWeekly)
	if err != nil {
		t.Fatalf("editor TriggerPeriodicReview: %v", err)
	}
	edRunAsAdmin, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, edRun.ID)
	if err != nil {
		t.Fatal(err)
	}
	if edRunAsAdmin.Snapshot.Problems.UnackedProblems != 0 || edRunAsAdmin.Snapshot.Resources.DiskFreeMB != 0 {
		t.Errorf("non-admin editor trigger should not capture server-wide telemetry: problems=%+v resources=%+v",
			edRunAsAdmin.Snapshot.Problems, edRunAsAdmin.Snapshot.Resources)
	}
	if _, err := ae.s.CancelPeriodicReviewRun(ae.ctx, ae.admin, edRun.ID); err != nil {
		t.Fatal(err)
	}

	// 5. Admin-triggered manual run on shared project must ALSO exclude server-wide telemetry
	// from snapshot, LLM prompt, stored report, and project Page (zero indirect leak through LLM text).
	sharedManualRun, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
	if err != nil {
		t.Fatalf("admin TriggerPeriodicReview on shared project: %v", err)
	}
	if sharedManualRun.Snapshot.Problems.UnackedProblems != 0 || len(sharedManualRun.Snapshot.Problems.Problems) != 0 ||
		sharedManualRun.Snapshot.Resources.DiskFreeMB != 0 || sharedManualRun.Snapshot.Usage.MultiCompactionSessions != 0 {
		t.Fatalf("admin manual run on shared project leaked server-wide telemetry into snapshot: %+v", sharedManualRun.Snapshot)
	}
	sharedClaim := ae.take()
	sharedJob := agentJobOf(t, sharedClaim)
	if strings.Contains(sharedJob.Prompt, "secret-host-job") || strings.Contains(sharedJob.Prompt, "internal host error") ||
		strings.Contains(sharedJob.Prompt, "unacked_problems") {
		t.Errorf("admin manual run on shared project leaked server-wide telemetry into LLM prompt")
	}
	ae.finish(sharedClaim.ID, "done", map[string]any{
		"answer": "Done",
		"structured": map[string]any{
			"summary":        "Clean project health.",
			"overall_status": "healthy",
			"check_results":  []map[string]any{},
			"findings":       []map[string]any{},
		},
	}, "")
	ae.s.CheckPeriodicReviews(ae.ctx)
	sharedManualDone, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, sharedManualRun.ID)
	if err != nil || sharedManualDone.PageID == nil {
		t.Fatalf("expected finished shared run with page, got run=%+v err=%v", sharedManualDone, err)
	}
	pg, err := ae.s.GetPage(ae.ctx, viewer, *sharedManualDone.PageID)
	if err != nil {
		t.Fatalf("viewer GetPage: %v", err)
	}
	if strings.Contains(pg.Body, "secret-host-job") || strings.Contains(pg.Body, "internal host error") {
		t.Errorf("shared project Page leaked server-wide problem:\n%s", pg.Body)
	}

	// 6. Scheduled run on shared project (next day) must also exclude server-wide telemetry from snapshot & LLM prompt.
	ae.setClock(time.Date(2026, 10, 6, 7, 5, 0, 0, time.UTC))
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE runners SET last_seen_at = ?`, ae.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	ae.s.CheckPeriodicReviews(ae.ctx)
	sharedSchedClaim := ae.take()
	sharedSchedJob := agentJobOf(t, sharedSchedClaim)
	if strings.Contains(sharedSchedJob.Prompt, "secret-host-job") || strings.Contains(sharedSchedJob.Prompt, "internal host error") ||
		strings.Contains(sharedSchedJob.Prompt, "unacked_problems") {
		t.Errorf("scheduled run on shared project leaked server-wide telemetry into LLM prompt")
	}
	dayRuns, err := ae.s.ListPeriodicReviewRuns(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily, 10)
	if err != nil || len(dayRuns) == 0 {
		t.Fatalf("ListPeriodicReviewRuns: %v", err)
	}
	sharedSchedRun, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, dayRuns[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if sharedSchedRun.Snapshot.Problems.UnackedProblems != 0 || sharedSchedRun.Snapshot.Resources.DiskFreeMB != 0 {
		t.Errorf("scheduled run on shared project leaked server-wide telemetry into snapshot: %+v", sharedSchedRun.Snapshot)
	}
	if _, err := ae.s.CancelPeriodicReviewRun(ae.ctx, ae.admin, sharedSchedRun.ID); err != nil {
		t.Fatal(err)
	}

	// 7. Project with no active owner (only a non-admin editor): nobody saved the review,
	// so a manual trigger lends it no one's runners (gateway only), and with no
	// gateway it fails immediately instead of queuing a doomed run.
	noOwnerProj := ae.project(ae.admin, "NoOwner", "")
	if err := ae.s.SetMember(ae.ctx, ae.admin, noOwnerProj.Key, "editor_u", "editor"); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `DELETE FROM project_members WHERE project_id = ? AND user_id = ?`, noOwnerProj.ID, ae.admin.User.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.TriggerPeriodicReview(ae.ctx, editor, noOwnerProj.Key, periodicreview.CadenceDaily); err != nil {
		t.Fatalf("TriggerPeriodicReview by editor on ownerless project with a gateway: %v", err)
	}
	var ownerlessJobs int
	if err := ae.s.db.R.QueryRowContext(ae.ctx, `SELECT count(*) FROM runner_jobs WHERE project_id = ?`, noOwnerProj.ID).Scan(&ownerlessJobs); err != nil {
		t.Fatal(err)
	}
	if ownerlessJobs != 0 {
		t.Errorf("ownerless TriggerPeriodicReview queued %d runner job(s), want 0", ownerlessJobs)
	}
	var before int
	if err := ae.s.db.R.QueryRowContext(ae.ctx, `SELECT count(*) FROM periodic_review_runs WHERE project_id = ?`, noOwnerProj.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	ae.s.LLM = nil
	if _, err := ae.s.TriggerPeriodicReview(ae.ctx, editor, noOwnerProj.Key, periodicreview.CadenceDaily); !IsInvalid(err) {
		t.Fatalf("TriggerPeriodicReview by editor on ownerless project without a gateway err = %v, want IsInvalid", err)
	}
	var after int
	if err := ae.s.db.R.QueryRowContext(ae.ctx, `SELECT count(*) FROM periodic_review_runs WHERE project_id = ?`, noOwnerProj.ID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Errorf("ownerless TriggerPeriodicReview without a gateway queued %d doomed run(s), want 0", after-before)
	}
}

func TestPeriodicReviewOwnerValidationAndNotifications(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace

	owner1 := ae.user("owner1", false)
	owner2 := ae.user("owner2", false)
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "owner1", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "owner2", "owner"); err != nil {
		t.Fatal(err)
	}

	// owner1 saves config -> becomes owner_user_id.
	cfg := periodicreview.DefaultConfig()
	cfg.Enabled = true
	cfg.TimeZone = "UTC"
	cfg.Daily.Enabled = true
	cfg.Daily.At = "07:00"
	cfg.Weekly.Enabled = false
	cfg.Monthly.Enabled = false
	v1, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, owner1, ae.p.Key, cfg)
	if err != nil {
		t.Fatalf("owner1 UpdatePeriodicReviewConfig: %v", err)
	}
	if v1.OwnerUserID != owner1.ID() {
		t.Fatalf("OwnerUserID = %d, want owner1 (%d)", v1.OwnerUserID, owner1.ID())
	}

	// owner2 edits config -> owner2 becomes the runner owner: like an automation,
	// the review runs only on the runners of whoever last saved its prompts and repo.
	cfg.Daily.At = "07:15"
	v2, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, owner2, ae.p.Key, cfg)
	if err != nil {
		t.Fatalf("owner2 UpdatePeriodicReviewConfig: %v", err)
	}
	if v2.OwnerUserID != owner2.ID() {
		t.Fatalf("after owner2's save OwnerUserID = %d, want owner2 (%d)", v2.OwnerUserID, owner2.ID())
	}

	// An agent's save names nobody, so the review loses its runners.
	agent := &Actor{User: owner2.User, Agent: "anthropic/claude-opus-5-5"}
	v3, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, agent, ae.p.Key, cfg)
	if err != nil {
		t.Fatalf("agent UpdatePeriodicReviewConfig: %v", err)
	}
	if v3.OwnerUserID != 0 {
		t.Fatalf("after an agent's save OwnerUserID = %d, want 0", v3.OwnerUserID)
	}
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, owner1, ae.p.Key, cfg); err != nil {
		t.Fatalf("owner1 UpdatePeriodicReviewConfig: %v", err)
	}

	// Demote owner1 to viewer -> no runners: never another owner's (owner2 didn't save these prompts).
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "owner1", "viewer"); err != nil {
		t.Fatal(err)
	}
	resolved, err := ae.s.resolvePeriodicReviewOwner(ae.ctx, ae.p.ID, owner1.ID())
	if err != nil {
		t.Fatalf("resolvePeriodicReviewOwner after demotion: %v", err)
	}
	if resolved != 0 {
		t.Fatalf("after the saver's demotion the review uses user %d's runners, want none (owner1=%d, owner2=%d)", resolved, owner1.ID(), owner2.ID())
	}

	// Take all runners offline and disable LLM gateway so TriggerPeriodicReview fails immediately
	// and verify project_members owner lookup (ORDER BY created_at, user_id) delivers NotifyAudit
	// to owner2 with URL /p/<KEY>/settings?tab=health-reviews!
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE runners SET last_seen_at = 0`); err != nil {
		t.Fatal(err)
	}
	ae.s.LLM = nil
	failedRun, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
	if err != nil {
		t.Fatalf("TriggerPeriodicReview with offline runners: %v", err)
	}
	if failedRun.Status != periodicreview.StatusFailed {
		t.Fatalf("expected StatusFailed, got %q", failedRun.Status)
	}

	ns, _, err := ae.s.ListNotifications(ae.ctx, owner2, false, 10)
	if err != nil {
		t.Fatalf("owner2 ListNotifications: %v", err)
	}
	found := false
	wantLink := "/p/" + ae.p.Key + "/settings?tab=health-reviews"
	for _, n := range ns {
		if n.Kind == NotifyAudit && strings.Contains(n.Title, "health review failed") && n.URL == wantLink {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected owner2 to receive NotifyAudit with URL %q, got %+v", wantLink, ns)
	}
}

func TestPeriodicReviewFailClosedVerificationAndUnparseableOutput(t *testing.T) {
	t.Run("skipped_verification_fails_closed_with_non_nil_checks_and_notifies", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace

		// Runner supports antigravity (primary) only; does NOT support claude (verifier), and s.LLM is nil.
		agOnly := ae.runner(ae.admin, "ag-only", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "antigravity"}}
			r.Features = []string{FeatureConfine, FeatureUnreported}
		})
		// Take default claude runner offline and disable LLM gateway so verifier cannot dispatch.
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE runners SET last_seen_at = 0 WHERE id = ?`, ae.box.ID); err != nil {
			t.Fatal(err)
		}
		ae.s.LLM = nil

		cfg := periodicreview.DefaultConfig()
		cfg.Enabled = false
		cfg.VerifyCoverage = true
		if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
			t.Fatal(err)
		}

		run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
		if err != nil {
			t.Fatalf("TriggerPeriodicReview: %v", err)
		}
		work := ae.rpoll(ae.admin, agOnly)
		if work.Job == nil {
			t.Fatal("expected primary job on agOnly")
		}
		ae.finish(work.Job.ID, "done", map[string]any{
			"answer": "Clean.",
			"structured": map[string]any{
				"summary":        "Looks healthy.",
				"overall_status": "healthy",
				"check_results":  []map[string]any{},
				"findings":       []map[string]any{},
			},
		}, "")
		ae.s.CheckPeriodicReviews(ae.ctx)

		done, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if done.Status != periodicreview.StatusDone {
			t.Fatalf("status = %q, want done", done.Status)
		}
		if done.CoverageVerified == nil || *done.CoverageVerified {
			t.Fatalf("expected fail-closed CoverageVerified=false (non-nil), got %v", done.CoverageVerified)
		}
		if done.Verification == nil || done.Verification.Checks == nil {
			t.Fatalf("expected non-nil Verification.Checks, got %+v", done.Verification)
		}
		vJSON, _ := json.Marshal(done.Verification)
		if !strings.Contains(string(vJSON), `"checks":[]`) {
			t.Errorf("expected checks to marshal as [], got %s", string(vJSON))
		}
		ns, _, err := ae.s.ListNotifications(ae.ctx, ae.admin, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, n := range ns {
			if n.Kind == NotifyAudit && strings.Contains(n.Title, "incomplete check coverage") {
				found = true
			}
		}
		if !found {
			t.Errorf("expected incomplete check coverage notification, got %+v", ns)
		}
	})

	t.Run("unparseable_primary_output_attaches_finding_and_notifies", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace

		cfg := periodicreview.DefaultConfig()
		cfg.Enabled = false
		cfg.VerifyCoverage = false
		if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
			t.Fatal(err)
		}

		run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
		if err != nil {
			t.Fatal(err)
		}
		claim := ae.take()
		ae.finish(claim.ID, "done", map[string]any{"answer": "Oops, I forgot to output JSON!"}, "")
		ae.s.CheckPeriodicReviews(ae.ctx)

		done, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if done.FindingsCount != 1 || done.Report == nil || len(done.Report.Findings) != 1 || done.Report.Findings[0].CheckID != "output_format" {
			t.Fatalf("expected output_format finding for unparseable output, got %+v", done.Report)
		}
		ns, _, err := ae.s.ListNotifications(ae.ctx, ae.admin, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, n := range ns {
			if n.Kind == NotifyAudit && strings.Contains(n.Title, "unstructured reviewer output") {
				found = true
			}
		}
		if !found {
			t.Errorf("expected notification for unparseable output, got %+v", ns)
		}
	})
}

func TestPeriodicReviewFallbackModelOnFailure(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace

	// Register a runner supporting both antigravity and claude.
	agBox := ae.runner(ae.admin, "dual-box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "antigravity"}, {Name: "claude"}}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureUnreported}
	})

	cfg := periodicreview.DefaultConfig()
	cfg.Enabled = false
	cfg.VerifyCoverage = false
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
		t.Fatal(err)
	}

	run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
	if err != nil {
		t.Fatal(err)
	}
	if run.Model != "antigravity/gemini-4-neon:high" {
		t.Fatalf("initial model = %q, want antigravity/gemini-4-neon:high", run.Model)
	}
	firstJobID := *run.RunnerJobID

	// Claim and fail primary antigravity job.
	work1 := ae.rpoll(ae.admin, agBox)
	if work1.Job == nil || work1.Job.ID != firstJobID {
		t.Fatalf("expected primary job %d, got %+v", firstJobID, work1.Job)
	}
	ae.finish(work1.Job.ID, "failed", nil, "quota exhausted on gemini")

	// Next tick must retry on fallback model claude/opus instead of marking failed!
	ae.s.CheckPeriodicReviews(ae.ctx)

	mid, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if mid.Status != periodicreview.StatusRunning || mid.Model != "claude/opus:high" || mid.RunnerJobID == nil || *mid.RunnerJobID == firstJobID {
		t.Fatalf("expected retry on claude/opus:high with new job ID, got status=%q model=%q job=%v", mid.Status, mid.Model, mid.RunnerJobID)
	}

	// Claim and complete fallback job -> run finishes cleanly!
	work2 := ae.rpoll(ae.admin, agBox)
	if work2.Job == nil || work2.Job.ID != *mid.RunnerJobID {
		t.Fatalf("expected fallback job %d, got %+v", *mid.RunnerJobID, work2.Job)
	}
	ae.finish(work2.Job.ID, "done", map[string]any{
		"answer": "Recovered on fallback.",
		"structured": map[string]any{
			"summary":        "Fallback completed cleanly.",
			"overall_status": "healthy",
			"check_results":  []map[string]any{},
			"findings":       []map[string]any{},
		},
	}, "")
	ae.s.CheckPeriodicReviews(ae.ctx)

	final, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if final.Status != periodicreview.StatusDone || final.Model != "claude/opus:high" {
		t.Fatalf("expected done run on claude/opus:high, got status=%q model=%q", final.Status, final.Model)
	}
}

func TestPeriodicReviewCancelGuardInFlightAndOrphanRecovery(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	baseNow := ae.clockNow()

	// 1. In-flight guard prevents duplicate concurrent manual trigger for same cadence.
	run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily); !IsInvalid(err) {
		t.Fatalf("duplicate concurrent trigger err = %v, want IsInvalid", err)
	}

	// 2. Cancel guard: after cancelling run, calling finishPrimaryReview directly (simulating a race)
	// must NOT overwrite status='cancelled', must NOT create a Page, and must NOT notify owners.
	recBefore, err := ae.s.periodicRunRow(ae.ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.CancelPeriodicReviewRun(ae.ctx, ae.admin, run.ID); err != nil {
		t.Fatal(err)
	}
	// What a finished run could leave behind outside its own row.
	leftovers := func() map[string]int {
		t.Helper()
		out := map[string]int{}
		for _, table := range []string{"issues", "comments", "requests", "pages", "notifications", "runner_jobs"} {
			var n int
			if err := ae.s.db.R.QueryRowContext(ae.ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
				t.Fatal(err)
			}
			out[table] = n
		}
		return out
	}
	cfg := periodicreview.DefaultConfig()
	lateReport := `{"summary":"late","overall_status":"critical","check_results":[],"findings":[{"check_id":"ci_backlog","title":"Late","severity":"high","confidence":"high","recurrence":"new","summary":"s","evidence":"e"}],
		"filed_items":[{"kind":"task","key":"` + ae.p.Key + `-9001","title":"Late task","check_id":"ci_backlog"},{"kind":"comment","key":"` + ae.p.Key + `-9002","title":"Late comment","check_id":"ci_backlog"},{"kind":"request","key":"R-9003","title":"Late request","check_id":"ci_backlog"}]}`
	before := leftovers()
	ae.s.finishPrimaryReview(ae.ctx, recBefore, cfg, ae.admin.ID(), lateReport, nil, "")

	afterRace, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterRace.Status != periodicreview.StatusCancelled || afterRace.PageID != nil {
		t.Fatalf("cancel guard failed: status=%q pageID=%v", afterRace.Status, afterRace.PageID)
	}
	if after := leftovers(); !maps.Equal(before, after) {
		t.Errorf("finishing a cancelled run left something behind: before %v, after %v", before, after)
	}

	// 2b. A cancel that lands after the report is saved, before its Page is
	// linked: the Page goes, and nothing is verified or notified.
	run, err = ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
	if err != nil {
		t.Fatal(err)
	}
	if recBefore, err = ae.s.periodicRunRow(ae.ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	recBefore.ServerWide = false // a server-wide run gets no Page at all
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `CREATE TRIGGER cancel_after_save AFTER UPDATE OF report_json ON periodic_review_runs
		BEGIN UPDATE periodic_review_runs SET status = 'cancelled' WHERE id = NEW.id; END`); err != nil {
		t.Fatal(err)
	}
	before = leftovers()
	ae.s.finishPrimaryReview(ae.ctx, recBefore, cfg, ae.admin.ID(), lateReport, nil, "")
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `DROP TRIGGER cancel_after_save`); err != nil {
		t.Fatal(err)
	}
	if afterRace, err = ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID); err != nil {
		t.Fatal(err)
	}
	if afterRace.Status != periodicreview.StatusCancelled || afterRace.Report == nil || afterRace.PageID != nil {
		t.Fatalf("cancel after the report save: status=%q report=%v pageID=%v", afterRace.Status, afterRace.Report, afterRace.PageID)
	}
	if after := leftovers(); !maps.Equal(before, after) {
		t.Errorf("a cancel after the report save left something behind: before %v, after %v", before, after)
	}

	// 3. Orphan recovery: seed stale queued (>10m), running with NULL runner_job_id (>15m),
	// and verifying with NULL verify_job_id (>15m).
	oldQueuedMS := baseNow.Add(-12 * time.Minute).UnixMilli()
	oldActiveMS := baseNow.Add(-20 * time.Minute).UnixMilli()
	exec := func(q string, args ...any) int64 {
		res, err := ae.s.db.W.ExecContext(ae.ctx, q, args...)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	qID := exec(`INSERT INTO periodic_review_runs(project_id, cadence, period_key, trigger_kind, status, server_wide, started_at) VALUES (?, 'daily', 'orphan-q', 'manual', 'queued', 0, ?)`, ae.p.ID, oldQueuedMS)
	rID := exec(`INSERT INTO periodic_review_runs(project_id, cadence, period_key, trigger_kind, status, server_wide, started_at) VALUES (?, 'weekly', 'orphan-r', 'manual', 'running', 0, ?)`, ae.p.ID, oldActiveMS)
	vID := exec(`INSERT INTO periodic_review_runs(project_id, cadence, period_key, trigger_kind, status, server_wide, started_at) VALUES (?, 'monthly', 'orphan-v', 'manual', 'verifying', 0, ?)`, ae.p.ID, oldActiveMS)

	ae.s.CheckPeriodicReviews(ae.ctx)

	qRun, _ := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, qID)
	rRun, _ := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, rID)
	vRun, _ := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, vID)

	if qRun.Status != periodicreview.StatusFailed {
		t.Errorf("stale queued run status = %q, want failed", qRun.Status)
	}
	if rRun.Status != periodicreview.StatusFailed {
		t.Errorf("orphan running run status = %q, want failed", rRun.Status)
	}
	if vRun.Status != periodicreview.StatusDone || vRun.CoverageVerified == nil || *vRun.CoverageVerified || vRun.Verification == nil || vRun.Verification.Checks == nil {
		t.Errorf("orphan verifying run = status=%q cov=%v ver=%+v", vRun.Status, vRun.CoverageVerified, vRun.Verification)
	}
}

func TestPeriodicReviewCLIHoursNoDoubleCountAndCodeRabbitOptIn(t *testing.T) {
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	nowMS := ae.clockNow().UnixMilli()
	hourMS := time.Hour.Milliseconds()

	var forgeID int64
	if err := ae.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, ae.p.ID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}

	// Open PR with NO CodeRabbit history on the project -> CodeRabbitMissing must stay 0!
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO pull_requests(forge_id, repo, number, title, state, url, created_at, updated_at, opened_at)
		VALUES (?, 'me/app', 99, 'Normal PR', 'open', 'https://forge.test/me/app/pulls/99', ?, ?, ?)`,
		forgeID, nowMS-hourMS, nowMS-hourMS, nowMS-hourMS); err != nil {
		t.Fatal(err)
	}

	// cli_hours with wp=10, error=2, unknown_flag=1, unknown_command=1 -> WPErrorRatePct must be 20.0 (not 40.0!).
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `
		INSERT INTO cli_hours(user_id, hour, machine, session, repo, model, agent, kind, head, detail, n) VALUES
		(?, ?, 'm1', 's1', 'me/app', 'sonnet', 'main', 'wp', 'ls', '', 10),
		(?, ?, 'm1', 's1', 'me/app', 'sonnet', 'main', 'error', 'ls', 'usage', 2),
		(?, ?, 'm1', 's1', 'me/app', 'sonnet', 'main', 'unknown_flag', 'ls', '--bad', 1),
		(?, ?, 'm1', 's1', 'me/app', 'sonnet', 'main', 'unknown_command', 'foo', 'foo', 1)`,
		ae.admin.User.ID, nowMS-hourMS,
		ae.admin.User.ID, nowMS-hourMS,
		ae.admin.User.ID, nowMS-hourMS,
		ae.admin.User.ID, nowMS-hourMS); err != nil {
		t.Fatal(err)
	}

	// Open issue with 0 active goals -> UngroundedOpenIssues must be 0!
	_ = ae.issue(ae.admin, IssueInput{Project: ae.p.Key, Title: "Issue without project goals"})

	res, err := ae.s.HealthSnapshot(ae.ctx, ae.admin, ae.p.Key, 7)
	if err != nil {
		t.Fatal(err)
	}
	if res.Snapshot.Reviews.CodeRabbitMissing != 0 {
		t.Errorf("CodeRabbitMissing = %d, want 0 when project has no CodeRabbit history", res.Snapshot.Reviews.CodeRabbitMissing)
	}
	if res.Snapshot.Usage.WPCommandCount != 10 || res.Snapshot.Usage.WPErrorRatePct != 20.0 {
		t.Errorf("cli_hours WPErrorRatePct = %.1f%% (calls=%d), want 20.0%% (no double counting)", res.Snapshot.Usage.WPErrorRatePct, res.Snapshot.Usage.WPCommandCount)
	}
	if res.Snapshot.Backlog.UngroundedOpenIssues != 0 {
		t.Errorf("UngroundedOpenIssues = %d, want 0 when project has 0 active goals", res.Snapshot.Backlog.UngroundedOpenIssues)
	}
}

// serverWideReview is an admin-only project with a server-wide problem, so its
// reviews are collected with server-wide telemetry.
func serverWideReview(t *testing.T, change func(*periodicreview.Config)) *agentEnv {
	t.Helper()
	ae := newAgentEnv(t)
	ae.s.diskSpace = healthyDiskSpace
	nowMS := ae.s.nowMS()
	ae.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count)
		VALUES ('secret-host-job', 'internal host error', 'host-1', 'error', ?, ?, 3, ?, 3)`, nowMS-1000, nowMS, nowMS-1000)
	cfg := periodicreview.DefaultConfig()
	cfg.Enabled = false
	cfg.FallbackModels = []periodicreview.ModelChoice{{CLI: "claude", Model: "opus"}, {CLI: "claude", Model: "sonnet"}}
	if change != nil {
		change(&cfg)
	}
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
		t.Fatal(err)
	}
	return ae
}

// A run collected with server-wide telemetry can't put any of it where the
// project's members read: its agent's token writes nothing, on the first model
// and on a fallback, and neither of its jobs reports its session (c10357).
func TestPeriodicReviewServerWideRunCannotWrite(t *testing.T) {
	ae := serverWideReview(t, nil)
	existing := ae.issue(ae.admin, IssueInput{Project: ae.p.Key, Title: "An open task"})
	run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
	if err != nil || run.Snapshot == nil || !run.Snapshot.ServerWide {
		t.Fatalf("trigger: run %+v err %v, want a server-wide run", run, err)
	}

	claim := ae.take()
	checkReadOnly := func(claim *RunnerClaim) *Actor {
		t.Helper()
		if in := agentJobOf(t, claim); !in.Unreported || !strings.Contains(in.Prompt, "secret-host-job") || !strings.Contains(in.Prompt, "read-only Waypoint token") || strings.Contains(in.Prompt, "`auto_file_tasks=true`") {
			t.Errorf("job: unreported %v, prompt:\n%s", in.Unreported, in.Prompt)
		}
		reviewer, err := ae.s.TokenActor(ae.ctx, claim.Token)
		if err != nil || reviewer.Agent == "" {
			t.Fatalf("reviewer's job token: actor %+v err %v", reviewer, err)
		}
		if !reviewer.ReadOnly || reviewer.Need(PermIssuesRead) != nil || reviewer.Need(PermSessionsReport) == nil {
			t.Errorf("reviewer's token: read-only %v, permissions %v", reviewer.ReadOnly, reviewer.Permissions)
		}
		title, body := "secret-host-job keeps failing", "internal host error"
		if _, err := ae.s.CreateIssue(ae.ctx, reviewer, IssueInput{Project: ae.p.Key, Title: title}); !errors.Is(err, ErrForbidden) {
			t.Errorf("CreateIssue err = %v, want forbidden", err)
		}
		if _, err := ae.s.AddComment(ae.ctx, reviewer, existing.Key, body); !errors.Is(err, ErrForbidden) {
			t.Errorf("AddComment err = %v, want forbidden", err)
		}
		if _, err := ae.s.CreatePage(ae.ctx, reviewer, PageInput{Title: &title, Body: &body, Project: Some(ae.p.Key)}); !errors.Is(err, ErrForbidden) {
			t.Errorf("CreatePage err = %v, want forbidden", err)
		}
		return reviewer
	}
	checkReadOnly(claim)
	ae.finish(claim.ID, "failed", nil, "model unavailable")
	ae.s.CheckPeriodicReviews(ae.ctx)
	claim = ae.take()
	if in := agentJobOf(t, claim); in.Model != "sonnet" {
		t.Fatalf("fallback model = %q, want sonnet", in.Model)
	}
	reviewer := checkReadOnly(claim)

	// An item the same agent identity filed in another session isn't this
	// run's, whatever the report says and whatever the settings say by now.
	allow := periodicreview.DefaultConfig()
	allow.Enabled, allow.AllowServerWideAutoFile = false, true
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, allow); err != nil {
		t.Fatal(err)
	}
	elsewhere := ae.issue(&Actor{User: ae.admin.User, Agent: reviewer.Agent}, IssueInput{Project: ae.p.Key, Title: "Filed elsewhere"})
	ae.finish(claim.ID, "done", map[string]any{"answer": "Done.", "structured": map[string]any{
		"summary": "secret-host-job keeps failing.", "overall_status": "attention", "check_results": []map[string]any{}, "findings": []map[string]any{},
		"filed_items": []map[string]any{{"kind": "task", "key": elsewhere.Key, "title": "Filed elsewhere"}},
	}}, "")
	ae.s.CheckPeriodicReviews(ae.ctx)
	got, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
	if err != nil || got.Report == nil {
		t.Fatalf("run %+v err %v", got, err)
	}
	if len(got.FiledIssues) != 0 || !slices.ContainsFunc(got.Report.Findings, func(f periodicreview.Finding) bool {
		return f.CheckID == "filed_items" && strings.Contains(f.Evidence, elsewhere.Key)
	}) {
		t.Errorf("filed %+v, findings %+v: want the claimed item dropped and reported", got.FiledIssues, got.Report.Findings)
	}

	// The coverage check reads the report, so its session goes unreported too.
	if verify := agentJobOf(t, ae.take()); !verify.Unreported || verify.Permission != AgentRead || !strings.Contains(verify.Prompt, "secret-host-job") {
		t.Errorf("verify job: unreported %v, permission %q", verify.Unreported, verify.Permission)
	}
}

// Letting a server-wide run file items is an instance admin's choice, not a
// project owner's or an agent's; it doesn't make the run's session reported.
func TestPeriodicReviewServerWideAutoFileIsAnAdminsChoice(t *testing.T) {
	ae := serverWideReview(t, nil)
	owner := ae.user("plain_owner", false)
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "plain_owner", "owner"); err != nil {
		t.Fatal(err)
	}
	cfg := periodicreview.DefaultConfig()
	cfg.Enabled, cfg.AllowServerWideAutoFile = false, true
	for who, a := range map[string]*Actor{"a project owner": owner, "an admin's agent": {User: ae.admin.User, Agent: "anthropic/claude-opus-5-5"}} {
		if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, a, ae.p.Key, cfg); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s turned it on: err %v", who, err)
		}
	}
	if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
		t.Fatal(err)
	}
	// Once an admin chose it, an owner's or agent's save (even omitting the
	// omitempty flag) preserves it rather than silently turning it off (audit 4908.3).
	if v, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, owner, ae.p.Key, cfg); err != nil || !v.Config.AllowServerWideAutoFile {
		t.Fatalf("owner's later save: %+v err %v", v, err)
	}
	omitted := periodicreview.DefaultConfig()
	omitted.Enabled = false
	omitted.AllowServerWideAutoFile = false
	for who, a := range map[string]*Actor{"a project owner": owner, "an admin's agent": {User: ae.admin.User, Agent: "anthropic/claude-opus-5-5"}} {
		if v, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, a, ae.p.Key, omitted); err != nil || !v.Config.AllowServerWideAutoFile {
			t.Errorf("%s omitting the flag wiped AllowServerWideAutoFile: %+v err %v", who, v, err)
		}
	}
	// A human instance admin can still turn it off explicitly.
	if v, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, omitted); err != nil || v.Config.AllowServerWideAutoFile {
		t.Fatalf("admin turning it off: %+v err %v", v, err)
	}

	ae = serverWideReview(t, func(c *periodicreview.Config) { c.AllowServerWideAutoFile = true })
	if _, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily); err != nil {
		t.Fatal(err)
	}
	claim := ae.take()
	reviewer, err := ae.s.TokenActor(ae.ctx, claim.Token)
	if err != nil || reviewer.ReadOnly {
		t.Fatalf("allowed reviewer's token: actor %+v err %v", reviewer, err)
	}
	if reviewer.Need(PermSessionsReport) == nil {
		t.Fatal("server-wide reviewer token must not carry PermSessionsReport even when AllowServerWideAutoFile is on")
	}
	ae.issue(reviewer, IssueInput{Project: ae.p.Key, Title: "Filed by the reviewer"})
	if !agentJobOf(t, claim).Unreported {
		t.Error("the allowed run's session is reported: its last message is the withheld report")
	}

	// A run without server-wide telemetry files and reports as any job does.
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, ae.user("viewer_u", false).User.Username, "viewer"); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceWeekly); err != nil {
		t.Fatal(err)
	}
	sharedClaim := ae.take()
	if in := agentJobOf(t, sharedClaim); in.TokenReadOnly || in.Unreported {
		t.Errorf("shared project's job: token read-only %v, unreported %v", in.TokenReadOnly, in.Unreported)
	}
	if sharedReviewer, err := ae.s.TokenActor(ae.ctx, sharedClaim.Token); err != nil || sharedReviewer.Need(PermSessionsReport) != nil {
		t.Errorf("shared project reviewer token should allow PermSessionsReport: actor %+v err %v", sharedReviewer, err)
	}
}

// An older runner without FeatureUnreported cannot take a server-wide periodic
// review job (neither primary JobAgent nor verifier JobReview), so server-wide
// session privacy never depends on an unchecked runner capability (audit 4908.1).
func TestPeriodicReviewServerWideRequiresUnreportedRunnerFeature(t *testing.T) {
	ae := serverWideReview(t, nil)
	ae.s.LLM = nil // force runner-only path so lacking FeatureUnreported fails instead of queueing for gateway
	// Downgrade the runner to an older build that lacks FeatureUnreported.
	ae.exec(`UPDATE runners SET features = '["confine","audit"]' WHERE id = ?`, ae.box.ID)

	run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != periodicreview.StatusFailed || run.RunnerJobID != nil {
		t.Fatalf("expected server-wide run not to dispatch to runner lacking FeatureUnreported, got status=%q job=%v", run.Status, run.RunnerJobID)
	}
	if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
		t.Fatalf("older runner should not claim any job, got %+v", w.Job)
	}

	// Even when a newer runner exists so the unreported JobAgent or JobReview
	// can be queued, the older runner without FeatureUnreported cannot claim
	// it, while the newer runner with FeatureUnreported can.
	for _, kind := range []string{JobAgent, JobReview} {
		perm := AgentEditRun
		if kind == JobReview {
			perm = AgentRead
		}
		newer := ae.runner(ae.admin, "newer-"+kind, func(r *RunnerRegistration) {
			r.AllowedDirs = []string{"/work"}
			r.CLIs = []RunnerCLI{{Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureUnreported}
		})
		inBytes, err := marshalPeriodicAgentJob(periodicreview.ModelChoice{CLI: "claude", Model: "sonnet"}, "Review", "https://git.example.com/me/app.git", periodicreview.ReviewReportSchema, perm, kind == JobAgent, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ae.s.EnqueueRunnerJob(ae.ctx, SystemActor(), RunnerJobInput{
			Kind:      kind,
			OwnerID:   ae.admin.ID(),
			ProjectID: ae.p.ID,
			Source:    periodicReviewSource,
			SourceID:  run.ID,
			Input:     inBytes,
		}); err != nil {
			t.Fatalf("enqueue %s: %v", kind, err)
		}
		if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
			t.Fatalf("older runner without FeatureUnreported claimed unreported %s job %d", kind, w.Job.ID)
		}
		if w := ae.rpoll(ae.admin, newer); w.Job == nil || w.Job.Kind != kind {
			t.Fatalf("newer runner with FeatureUnreported did not claim unreported %s job: %+v", kind, w.Job)
		}
	}
}

// Whether a run was collected with server-wide telemetry is on its snapshot.
// When that can't be read, the run is treated as if it was: it isn't shown to a
// non-admin, and no job of it is started with a token that may write.
func TestPeriodicReviewUnreadableSnapshotFailsClosed(t *testing.T) {
	ae := serverWideReview(t, nil)
	run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
	if err != nil {
		t.Fatal(err)
	}
	ae.exec(`UPDATE periodic_review_runs SET snapshot_json = '{"server_wide": tru', findings_count = 3, report_json = '{"summary":"secret-host-job"}' WHERE id = ?`, run.ID)
	viewer := ae.user("viewer_u", false)
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "viewer_u", "viewer"); err != nil {
		t.Fatal(err)
	}
	if got, err := ae.s.GetPeriodicReviewRun(ae.ctx, viewer, run.ID); err != nil || !got.ReportWithheld || got.Report != nil || got.FindingsCount != 0 {
		t.Errorf("viewer's run = %+v err %v, want it withheld", got, err)
	}
	if list, err := ae.s.ListPeriodicReviewRuns(ae.ctx, viewer, ae.p.Key, "", 10); err != nil || len(list) != 1 || !list[0].ReportWithheld || list[0].Summary != "" || list[0].FindingsCount != 0 {
		t.Errorf("viewer's list = %+v err %v, want it withheld", list, err)
	}

	ae.finish(ae.take().ID, "failed", nil, "model unavailable")
	ae.s.CheckPeriodicReviews(ae.ctx)
	if got, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID); err != nil || got.Status != periodicreview.StatusFailed {
		t.Errorf("run = %+v err %v, want it failed rather than tried on a fallback", got, err)
	}
	ae.exec(`UPDATE periodic_review_runs SET status = ?, finished_at = NULL WHERE id = ?`, periodicreview.StatusQueued, run.ID)
	ae.s.CheckPeriodicReviews(ae.ctx)
	if got, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID); err != nil || got.Status != periodicreview.StatusFailed || !strings.Contains(got.Error, "snapshot") {
		t.Errorf("queued run = %+v err %v, want it failed for its snapshot", got, err)
	}
	if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
		t.Errorf("a job was started for it: %+v", w.Job)
	}
}

// WP-2840: done-but-empty or unparseable structured output from a periodic
// review primary or verifier runner job must trigger model fallback rather
// than silently finalizing at 0% coverage, while bounding retries so exhausted
// fallback chains still fail closed cleanly without looping.
func TestPeriodicReviewFallbackOnEmptyOrUnparseableOutput(t *testing.T) {
	t.Run("done_with_empty_output_triggers_fallback_model", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace
		ae.s.LLM = nil

		agBox := ae.runner(ae.admin, "dual-box", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "antigravity"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureUnreported}
		})

		cfg := periodicreview.DefaultConfig()
		cfg.Enabled = false
		cfg.VerifyCoverage = false
		cfg.FallbackModels = []periodicreview.ModelChoice{{CLI: "claude", Model: "opus", Effort: "high"}}
		if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
			t.Fatal(err)
		}

		run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
		if err != nil {
			t.Fatal(err)
		}
		if run.Model != "antigravity/gemini-4-neon:high" || run.RunnerJobID == nil {
			t.Fatalf("initial run = model %q job %v, want antigravity/gemini-4-neon:high", run.Model, run.RunnerJobID)
		}
		firstJobID := *run.RunnerJobID

		work1 := ae.rpoll(ae.admin, agBox)
		if work1.Job == nil || work1.Job.ID != firstJobID {
			t.Fatalf("expected primary job %d, got %+v", firstJobID, work1.Job)
		}
		// Simulate a runner job finishing "done" with empty answer and no structured output.
		ae.finish(work1.Job.ID, "done", map[string]any{"answer": ""}, "")
		ae.s.CheckPeriodicReviews(ae.ctx)

		mid, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if mid.Status != periodicreview.StatusRunning || mid.Model != "claude/opus:high" || mid.RunnerJobID == nil || *mid.RunnerJobID == firstJobID {
			t.Fatalf("expected fallback retry on claude/opus:high, got status=%q model=%q job=%v", mid.Status, mid.Model, mid.RunnerJobID)
		}

		work2 := ae.rpoll(ae.admin, agBox)
		if work2.Job == nil || work2.Job.ID != *mid.RunnerJobID {
			t.Fatalf("expected fallback job %d, got %+v", *mid.RunnerJobID, work2.Job)
		}
		ae.finish(work2.Job.ID, "done", map[string]any{
			"answer": "Recovered on fallback.",
			"structured": map[string]any{
				"summary":        "Fallback completed cleanly.",
				"overall_status": "healthy",
				"check_results":  []map[string]any{},
				"findings":       []map[string]any{},
			},
		}, "")
		ae.s.CheckPeriodicReviews(ae.ctx)

		final, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if final.Status != periodicreview.StatusDone || final.Model != "claude/opus:high" || final.FindingsCount != 0 {
			t.Fatalf("final = status=%q model=%q findings=%d, want done on claude/opus:high with 0 findings", final.Status, final.Model, final.FindingsCount)
		}
	})

	t.Run("unparseable_output_exhausts_fallbacks_cleanly_without_looping", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace
		ae.s.LLM = nil

		agBox := ae.runner(ae.admin, "dual-box-2", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "antigravity"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureUnreported}
		})

		cfg := periodicreview.DefaultConfig()
		cfg.Enabled = false
		cfg.VerifyCoverage = false
		cfg.FallbackModels = []periodicreview.ModelChoice{{CLI: "claude", Model: "opus", Effort: "high"}}
		if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
			t.Fatal(err)
		}

		run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
		if err != nil {
			t.Fatal(err)
		}
		work1 := ae.rpoll(ae.admin, agBox)
		if work1.Job == nil {
			t.Fatal("expected primary job")
		}
		ae.finish(work1.Job.ID, "done", map[string]any{"answer": "I checked logs but forgot JSON"}, "")
		ae.s.CheckPeriodicReviews(ae.ctx)

		mid, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if mid.Status != periodicreview.StatusRunning || mid.Model != "claude/opus:high" {
			t.Fatalf("expected fallback to claude/opus:high, got status=%q model=%q", mid.Status, mid.Model)
		}

		work2 := ae.rpoll(ae.admin, agBox)
		if work2.Job == nil {
			t.Fatal("expected fallback job")
		}
		ae.finish(work2.Job.ID, "done", map[string]any{"answer": "Still not JSON"}, "")
		ae.s.CheckPeriodicReviews(ae.ctx)

		mid2, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if mid2.Status != periodicreview.StatusRunning || !strings.HasPrefix(mid2.Model, "antigravity/") || mid2.RunnerJobID == nil {
			t.Fatalf("expected safety fallback to antigravity sonnet, got status=%q model=%q job=%v", mid2.Status, mid2.Model, mid2.RunnerJobID)
		}

		work3 := ae.rpoll(ae.admin, agBox)
		if work3.Job == nil || work3.Job.ID != *mid2.RunnerJobID {
			t.Fatalf("expected safety fallback job %d, got %+v", *mid2.RunnerJobID, work3.Job)
		}
		ae.finish(work3.Job.ID, "done", map[string]any{"answer": "Still not JSON on safety"}, "")
		ae.s.CheckPeriodicReviews(ae.ctx)

		final, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if final.Status != periodicreview.StatusDone || final.FindingsCount != 1 || final.Report == nil || final.Report.Findings[0].CheckID != "output_format" {
			t.Fatalf("expected fail-closed output_format after exhausting fallbacks, got status=%q findings=%d report=%+v", final.Status, final.FindingsCount, final.Report)
		}
		_, attempts := ae.s.periodicRunTriedModels(ae.ctx, periodicReviewSource, run.ID)
		if attempts != 3 {
			t.Errorf("attempts = %d, want 3 (primary + configured fallback + safety fallback, no loop)", attempts)
		}
	})

	t.Run("verifier_done_with_empty_output_triggers_fallback_verify", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace

		kind, name, baseURL, apiKey := "openai", "openllms", "http://openllms.test", "k"
		prov, err := ae.s.CreateAIProvider(ae.ctx, ae.admin, AIProviderInput{Kind: &kind, Name: &name, BaseURL: &baseURL, APIKey: &apiKey})
		if err != nil {
			t.Fatal(err)
		}
		if err := ae.s.SetAITask(ae.ctx, ae.admin, "automation", prov.ID, "free/verify-model", nil); err != nil {
			t.Fatal(err)
		}

		cfg := periodicreview.DefaultConfig()
		cfg.Enabled = false
		cfg.VerifyCoverage = true
		for i := range cfg.Checks {
			cfg.Checks[i].Enabled = false
		}
		cfg.Checks = append(cfg.Checks, periodicreview.CheckConfig{
			ID:      "single_check",
			Title:   "Single Check",
			Cadence: periodicreview.CadenceDaily,
			Enabled: true,
			Prompt:  "Check one thing.",
		})
		if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
			t.Fatal(err)
		}
		fakeLLM := &fakeTriageLLM{resp: `{"summary":"All checks verified.","checks":[{"check_id":"single_check","status":"verified","evidence":"Covered."}],"all_checked":true}`}
		ae.s.LLM = fakeLLM

		run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
		if err != nil {
			t.Fatal(err)
		}
		primaryJob := ae.take()
		ae.finish(primaryJob.ID, "done", map[string]any{
			"answer": "Healthy.",
			"structured": map[string]any{
				"summary":        "All good.",
				"overall_status": "healthy",
				"check_results":  []map[string]any{{"check_id": "single_check", "status": "ok", "summary": "Checked."}},
				"findings":       []map[string]any{},
			},
		}, "")
		ae.s.CheckPeriodicReviews(ae.ctx)

		verifying, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
		if err != nil || verifying.Status != periodicreview.StatusVerifying {
			t.Fatalf("expected verifying run, got %+v err=%v", verifying, err)
		}
		verifyJob := ae.take()
		// Verifier finishes done with empty output -> must trigger confinable runner fallback (opencode) first.
		ae.finish(verifyJob.ID, "done", map[string]any{"answer": ""}, "")
		ae.s.CheckPeriodicReviews(ae.ctx)

		verifyJob2 := ae.take()
		if in := agentJobOf(t, verifyJob2); in.CLI != "opencode" {
			t.Fatalf("fallback verifier CLI = %q, want opencode", in.CLI)
		}
		// Fallback runner verifier also finishes done with empty output -> must fall back to LLM gateway.
		ae.finish(verifyJob2.ID, "done", map[string]any{"answer": ""}, "")
		ae.s.CheckPeriodicReviews(ae.ctx)

		final, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if final.Status != periodicreview.StatusDone || final.CoverageVerified == nil || !*final.CoverageVerified {
			t.Fatalf("expected coverage verified via fallback verifier, got status=%q coverage=%v ver=%+v", final.Status, final.CoverageVerified, final.Verification)
		}
		if fakeLLM.calls != 1 {
			t.Errorf("fallback verifier LLM calls = %d, want 1", fakeLLM.calls)
		}
	})

	t.Run("gateway_fallback_failure_restores_db_model_and_runner_job_id", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace

		kind, name, baseURL, apiKey := "openai", "openllms", "http://openllms.test", "k"
		prov, err := ae.s.CreateAIProvider(ae.ctx, ae.admin, AIProviderInput{Kind: &kind, Name: &name, BaseURL: &baseURL, APIKey: &apiKey})
		if err != nil {
			t.Fatal(err)
		}
		if err := ae.s.SetAITask(ae.ctx, ae.admin, "automation", prov.ID, "free/primary-fallback", nil); err != nil {
			t.Fatal(err)
		}
		fakeLLM := &fakeTriageLLM{err: errors.New("gateway unavailable")}
		ae.s.LLM = fakeLLM

		cfg := periodicreview.DefaultConfig()
		cfg.Enabled = false
		cfg.VerifyCoverage = false
		if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
			t.Fatal(err)
		}

		run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
		if err != nil {
			t.Fatal(err)
		}
		claim := ae.take()
		// Empty JSON object {} is unparseable as a ReviewReport; no other runner is online,
		// so gateway fallback runs, fails, and must restore model + runner_job_id in DB.
		ae.finish(claim.ID, "done", map[string]any{"answer": "", "structured": map[string]any{}}, "")
		ae.s.CheckPeriodicReviews(ae.ctx)

		final, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if fakeLLM.calls != 1 {
			t.Fatalf("gateway fallback calls = %d, want 1", fakeLLM.calls)
		}
		if final.Status != periodicreview.StatusDone || final.Model != "claude/opus:high" {
			t.Fatalf("final = status=%q model=%q, want done on claude/opus:high", final.Status, final.Model)
		}
		if final.RunnerJobID == nil || *final.RunnerJobID != claim.ID {
			t.Fatalf("final RunnerJobID = %v, want restored job %d", final.RunnerJobID, claim.ID)
		}
		if final.FindingsCount != 1 || final.Report == nil || final.Report.Findings[0].CheckID != "output_format" {
			t.Fatalf("expected fail-closed output_format finding, got %+v", final.Report)
		}
	})

	t.Run("verifier_fallback_tries_alternate_runner_model_when_not_quota_blocked", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			state  string
			result map[string]any
			errMsg string
		}{
			{
				name:   "failed_empty_output",
				state:  "failed",
				result: map[string]any{"answer": "", "empty_output": true},
				errMsg: "claude ended without an answer",
			},
			{
				name:   "done_unparseable_output",
				state:  "done",
				result: map[string]any{"answer": "I reviewed the report but forgot JSON"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ae := newAgentEnv(t)
				ae.s.diskSpace = healthyDiskSpace
				ae.s.LLM = nil

				dualBox := ae.runner(ae.admin, "dual-verify-box", func(r *RunnerRegistration) {
					r.CLIs = []RunnerCLI{{Name: "claude"}, {Name: "antigravity"}, {Name: "opencode"}}
					r.Features = []string{FeatureConfine, FeatureAudit, FeatureUnreported, FeatureOpenLLMs}
				})

				cfg := periodicreview.DefaultConfig()
				cfg.Enabled = false
				cfg.VerifyCoverage = true
				for i := range cfg.Checks {
					cfg.Checks[i].Enabled = false
				}
				cfg.Checks = append(cfg.Checks, periodicreview.CheckConfig{
					ID:      "single_check",
					Title:   "Single Check",
					Cadence: periodicreview.CadenceDaily,
					Enabled: true,
					Prompt:  "Check one thing.",
				})
				if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
					t.Fatal(err)
				}

				run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
				if err != nil {
					t.Fatal(err)
				}
				primaryWork := ae.rpoll(ae.admin, dualBox)
				if primaryWork.Job == nil {
					t.Fatal("expected primary runner job")
				}
				ae.finish(primaryWork.Job.ID, "done", map[string]any{
					"answer": "Healthy.",
					"structured": map[string]any{
						"summary":        "All good.",
						"overall_status": "healthy",
						"check_results":  []map[string]any{{"check_id": "single_check", "status": "ok", "summary": "Checked."}},
						"findings":       []map[string]any{},
					},
				}, "")
				ae.s.CheckPeriodicReviews(ae.ctx)

				// Default VerifyModel (claude/haiku) runs first.
				v1 := ae.rpoll(ae.admin, dualBox)
				if v1.Job == nil || v1.Job.Kind != JobReview {
					t.Fatalf("expected initial verifier job, got %+v", v1.Job)
				}
				if in := agentJobOf(t, v1.Job); in.CLI != "claude" || in.Model != "haiku" {
					t.Fatalf("initial verifier = %s/%s, want claude/haiku", in.CLI, in.Model)
				}
				ae.finish(v1.Job.ID, tc.state, tc.result, tc.errMsg)
				ae.s.CheckPeriodicReviews(ae.ctx)

				// Must fall back to a confinable alternate runner model (opencode, skipping unconfined antigravity)
				// even though claude/haiku is not quota-blocked.
				mid, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
				if err != nil {
					t.Fatal(err)
				}
				if mid.Status != periodicreview.StatusVerifying || mid.VerifyJobID == nil || *mid.VerifyJobID == v1.Job.ID {
					t.Fatalf("expected fallback verifier job, got status=%q verify_job=%v", mid.Status, mid.VerifyJobID)
				}
				v2 := ae.rpoll(ae.admin, dualBox)
				if v2.Job == nil || v2.Job.ID != *mid.VerifyJobID {
					t.Fatalf("expected fallback verifier job %d, got %+v", *mid.VerifyJobID, v2.Job)
				}
				if in := agentJobOf(t, v2.Job); in.CLI != "opencode" {
					t.Fatalf("fallback verifier CLI = %q, want opencode", in.CLI)
				}
				ae.finish(v2.Job.ID, "done", map[string]any{
					"answer": "Verified on opencode.",
					"structured": map[string]any{
						"summary":     "All checks verified.",
						"checks":      []map[string]any{{"check_id": "single_check", "status": "verified", "evidence": "Covered."}},
						"all_checked": true,
					},
				}, "")
				ae.s.CheckPeriodicReviews(ae.ctx)

				final, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
				if err != nil {
					t.Fatal(err)
				}
				if final.Status != periodicreview.StatusDone || final.CoverageVerified == nil || !*final.CoverageVerified {
					t.Fatalf("final = status=%q cov=%v err=%q, want done + coverage_verified=true", final.Status, final.CoverageVerified, final.Error)
				}
			})
		}
	})

	t.Run("fail_periodic_review_run_persists_restored_model_and_job_id", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.s.diskSpace = healthyDiskSpace

		kind, name, baseURL, apiKey := "openai", "openllms", "http://openllms.test", "k"
		prov, err := ae.s.CreateAIProvider(ae.ctx, ae.admin, AIProviderInput{Kind: &kind, Name: &name, BaseURL: &baseURL, APIKey: &apiKey})
		if err != nil {
			t.Fatal(err)
		}
		if err := ae.s.SetAITask(ae.ctx, ae.admin, "automation", prov.ID, "free/primary-fallback", nil); err != nil {
			t.Fatal(err)
		}
		ae.s.LLM = &fakeTriageLLM{err: errors.New("gateway unavailable")}

		cfg := periodicreview.DefaultConfig()
		cfg.Enabled = false
		cfg.VerifyCoverage = false
		if _, err := ae.s.UpdatePeriodicReviewConfig(ae.ctx, ae.admin, ae.p.Key, cfg); err != nil {
			t.Fatal(err)
		}
		run, err := ae.s.TriggerPeriodicReview(ae.ctx, ae.admin, ae.p.Key, periodicreview.CadenceDaily)
		if err != nil {
			t.Fatal(err)
		}
		claim := ae.take()

		// Simulate a transient DB restore miss leaving model="gateway/automation" and runner_job_id=NULL
		// right before failPeriodicReviewRun persists rec with restored origModel/origJobID (6402.2).
		if _, err := ae.s.db.W.Exec(`UPDATE periodic_review_runs SET model = 'gateway/automation', runner_job_id = NULL WHERE id = ?`, run.ID); err != nil {
			t.Fatal(err)
		}
		rec, err := ae.s.periodicRunRow(ae.ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		origID := claim.ID
		rec.Model = "claude/opus:high"
		rec.RunnerJobID = &origID
		ae.s.failPeriodicReviewRun(ae.ctx, rec, ae.admin.ID(), "claude ended without an answer")

		final, err := ae.s.GetPeriodicReviewRun(ae.ctx, ae.admin, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if final.Status != periodicreview.StatusFailed || final.Model != "claude/opus:high" {
			t.Fatalf("final = status=%q model=%q, want failed on claude/opus:high", final.Status, final.Model)
		}
		if final.RunnerJobID == nil || *final.RunnerJobID != claim.ID {
			t.Fatalf("final RunnerJobID = %v, want %d", final.RunnerJobID, claim.ID)
		}
	})
}
