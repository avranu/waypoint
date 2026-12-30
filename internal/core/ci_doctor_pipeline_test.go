package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCIDoctorPipelineHealthStackingCandYieldAndRounds(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := be.clockNow()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, 0)`, be.p.ID, be.f.ID, "me/app"); err != nil {
		t.Fatal(err)
	}

	insertPR := func(num int, base, head, ciState string, armed bool, openedAgo time.Duration, pushes int, bsState string) int64 {
		t.Helper()
		var armedAt any
		if armed {
			armedAt = now.Add(-openedAgo).UnixMilli()
		}
		opened := now.Add(-openedAgo).UnixMilli()
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
			(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, armed_at, opened_at, created_at, updated_at)
			VALUES (?, 'me/app', ?, ?, 'draft', ?, ?, ?, ?, 'alice', ?, ?, ?, ?, ?)`,
			be.f.ID, num, "PR", base, head, "sha"+string(rune('0'+num)), "https://forge/me/app/pulls/1", ciState, armedAt, opened, opened, opened)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		for i := range pushes {
			if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pr_events (pr_id, kind, actor, sha, created_at) VALUES (?, 'pushed', 'alice', ?, ?)`,
				id, "pushsha", now.Add(-time.Duration(i+1)*time.Minute).UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		if bsState != "" {
			if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
				VALUES (?, ?, 'test', ?, ?, ?, ?)`,
				id, bsState, be.admin.User.ID, opened, now.UnixMilli(), now.UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}

	// 1 root PR (working => unstable) + 3 stacked PRs (depths 1, 2, 1) => 3/4 stacked (75%).
	rootID := insertPR(10, "main", "feat/root", CIPassed, true, 10*time.Hour, 2, BabysitWorking)
	_ = insertPR(11, "feat/root", "feat/child1", CIPassed, true, 20*time.Hour, 8, BabysitWatching)
	_ = insertPR(12, "feat/child1", "feat/grandchild", CIPassed, true, 30*time.Hour, 10, BabysitWatching)
	_ = insertPR(13, "feat/root", "feat/child2", CIPassed, true, 20*time.Hour, 5, BabysitWatching)

	// 8 ended merge-queue candidates (1 merged on, 6 cancelled head_left_line, 1 failed) + 2 base_red (excluded).
	insertCand := func(idx int, state, endReason, note string, multi bool) {
		t.Helper()
		heads := []stackHead{{PRID: rootID, Number: 10, SHA: "sha10"}}
		pos := 0
		if multi {
			heads = append(heads, stackHead{PRID: rootID + 1, Number: 11, SHA: "sha11"})
			pos = 1
		}
		raw, _ := json.Marshal(heads)
		created := now.Add(-2 * time.Hour).UnixMilli()
		ended := now.Add(-1 * time.Hour).UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO queue_stacks
			(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, note, end_reason, created_at, ended_at)
			VALUES (?, 'me/app', 'main', ?, 'base1', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			be.f.ID, rootID, string(raw), pos, "wp-queue/main/c"+string(rune('a'+idx)), "csha"+string(rune('a'+idx)), state, note, endReason, created, ended); err != nil {
			t.Fatal(err)
		}
	}
	insertCand(0, stackMerged, endMerged, ciLineMergedPrefix+"abc123", true)
	for i := 1; i <= 6; i++ {
		insertCand(i, stackCancelled, endHeadLeftLine, "#10 left the line", i <= 3)
	}
	insertCand(7, stackFailed, endFailed, "ci / backend failed", false)
	insertCand(8, stackCancelled, endBaseRed, "base red", false)
	insertCand(9, stackCancelled, endBaseRed, "base red", false)

	// 10 babysitter rounds in the last 7d: 5 nothing_pushed, 2 repeat, 1 caused_by_last, 2 new => 70% waste (warn).
	rounds := []BabysitRound{
		{N: 1, At: now.Add(-3 * time.Hour), Class: RoundNothingPushed},
		{N: 2, At: now.Add(-3 * time.Hour), Class: RoundNothingPushed},
		{N: 3, At: now.Add(-3 * time.Hour), Class: RoundNothingPushed},
		{N: 4, At: now.Add(-3 * time.Hour), Class: RoundNothingPushed},
		{N: 5, At: now.Add(-3 * time.Hour), Class: RoundNothingPushed},
		{N: 6, At: now.Add(-2 * time.Hour), Class: RoundRepeat},
		{N: 7, At: now.Add(-2 * time.Hour), Class: RoundRepeat},
		{N: 8, At: now.Add(-2 * time.Hour), Class: RoundCaused},
		{N: 9, At: now.Add(-1 * time.Hour), Class: RoundNew},
		{N: 10, At: now.Add(-1 * time.Hour), Class: RoundNew},
	}
	rawRounds, _ := json.Marshal(rounds)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET rounds = ?, updated_at = ? WHERE pr_id = ?`, string(rawRounds), now.UnixMilli(), rootID); err != nil {
		t.Fatal(err)
	}

	d, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Pipeline) != 1 {
		t.Fatalf("pipeline = %+v, want 1 repo", d.Pipeline)
	}
	ph := d.Pipeline[0]
	if ph.OpenPRs != 4 || ph.StackedPRs != 3 || ph.MaxStackDepth != 2 || ph.StackedBlockedByParent != 3 {
		t.Fatalf("stacking metrics = %+v", ph)
	}
	if ph.OpenPushesTotal != 25 || ph.OpenPushesStacked != 23 {
		t.Fatalf("push metrics = %+v, want 25 total / 23 stacked", ph)
	}
	if ph.CandEnded != 8 || ph.CandMergedOn != 1 || ph.CandBatchEnded != 4 || ph.CandBatchMergedOn != 1 || ph.CandCancelled != 6 || ph.TopCancelReason != "head left line" || ph.TopCancelCount != 6 {
		t.Fatalf("candidate metrics = %+v", ph)
	}
	if ph.RoundsTotal != 10 || ph.RoundsNothingPushed != 5 || ph.RoundsRepeat != 2 || ph.RoundsCausedByLast != 1 {
		t.Fatalf("round metrics = %+v", ph)
	}

	findingsByKind := map[string]CIFinding{}
	for _, f := range d.Findings {
		findingsByKind[f.Kind] = f
	}
	for _, kind := range []string{"stacking_drag", "speculative_low_yield", "babysit_round_churn"} {
		f, ok := findingsByKind[kind]
		if !ok {
			t.Errorf("missing finding %q in %+v", kind, d.Findings)
			continue
		}
		if f.Level != "warn" {
			t.Errorf("finding %q level = %q, want warn (%s)", kind, f.Level, f.Title)
		}
	}
}

func TestCIDoctorFullRunIncludesQueuePushCandidates(t *testing.T) {
	at := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	m := func(n int) time.Time { return at.Add(time.Duration(n) * time.Minute) }

	h := &ciHistory{
		runs: map[int64]ActionRun{
			10: {Index: 10, Event: "pull_request", PrettyRef: "feat/a", Created: m(-30), Draft: true},
			20: {Index: 20, Event: "push", PrettyRef: "wp-queue/main/42-abc", Created: m(-22)},
			21: {Index: 21, Event: "pull_request", PrettyRef: "feat/a", Created: m(-1)},
			30: {Index: 30, Event: "push", PrettyRef: "main", Created: m(0)},
		},
		tasks: []ActionTask{
			// Draft PR run on PR head: ignored by fullRunOf.
			{Name: "backend", RunNumber: 10, WorkflowID: "ci.yml", Event: "pull_request", SHA: "prhead", Status: "success", Started: m(-29), Updated: m(-10)},
			// Real full-tier run on wp-queue/* merge-queue candidate: 20m backend + 15m lint.
			{Name: "lint", RunNumber: 20, WorkflowID: "ci.yml", Event: "push", SHA: "candsha", Status: "success", Started: m(-20), Updated: m(-5)},
			{Name: "backend", RunNumber: 20, WorkflowID: "ci.yml", Event: "push", SHA: "candsha", Status: "success", Started: m(-20), Updated: m(0)},
			// Post-ready pull_request edited stub on PR head: only 4s `current`.
			{Name: "current", RunNumber: 21, WorkflowID: "ci.yml", Event: "pull_request", SHA: "prhead", Status: "success", Started: m(-1), Updated: m(-1).Add(4 * time.Second)},
			// Normal main push run: MUST remain excluded from full-tier PR job timing.
			{Name: "release", RunNumber: 30, WorkflowID: "ci.yml", Event: "push", SHA: "mainsha", Status: "success", Started: m(1), Updated: m(25)},
		},
	}

	// Without candidate SHAs, fullRunOf sees only the 4s `current` stub.
	stub := fullRunOf(h, "prhead")
	if !stub.ok || stub.last != "current" {
		t.Fatalf("expected stub current run, got %+v", stub)
	}

	// With candidate SHA, fullRunForMerge resolves the actual 20m wp-queue/* run ending on backend.
	real := fullRunForMerge(h, "prhead", []string{"candsha"})
	if !real.ok || real.last != "backend" || !real.start.Equal(m(-20)) || !real.end.Equal(m(0)) || !real.trigger.Equal(m(-22)) {
		t.Fatalf("expected 20m wp-queue candidate run ending on backend, got %+v", real)
	}

	// doctorJobs includes wp-queue/* candidate push runs for slowest-job ranking, but excludes main push runs.
	d := &CIDoctor{}
	b := &CIBoard{Stats: []CIJobStats{
		{Repo: "me/app", Workflow: "ci.yml", Name: "backend", Runs: 1, Success: 1},
		{Repo: "me/app", Workflow: "ci.yml", Name: "lint", Runs: 1, Success: 1},
		{Repo: "me/app", Workflow: "ci.yml", Name: "current", Runs: 1, Success: 1},
		{Repo: "me/app", Workflow: "ci.yml", Name: "release", Runs: 1, Success: 1},
	}}
	snap := &ciSnapshot{repos: []*ciRepoData{{
		ref:  ciRepoRef{forge: &Forge{ID: 1}, repo: "me/app"},
		hist: h,
	}}}
	doctorJobs(d, b, snap, nil, nil, nil, at.Add(time.Minute), func(int64, string) (string, bool) { return "APP", true })
	byName := map[string]CIDoctorJob{}
	for _, j := range d.Jobs {
		byName[j.Name] = j
	}
	if j, ok := byName["backend"]; !ok || j.SlowRank != 1 || j.P50 != 1200 {
		t.Fatalf("expected backend slowest #1 (1200s), got %+v (all=%+v)", j, d.Jobs)
	}
	if j, ok := byName["lint"]; !ok || j.SlowRank != 2 || j.P50 != 900 {
		t.Fatalf("expected lint slowest #2 (900s), got %+v", j)
	}
	if _, ok := byName["release"]; ok {
		t.Fatalf("main push run release should not be timed as a PR full-tier job: %+v", byName["release"])
	}
	if !strings.Contains(byName["backend"].Name, "backend") {
		t.Fatal("unreachable sanity check")
	}
}
