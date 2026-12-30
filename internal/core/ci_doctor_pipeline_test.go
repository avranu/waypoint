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
	if !strings.Contains(findingsByKind["stacking_drag"].Detail, "unarmed, unsettled, or blocked parent") {
		t.Errorf("expected stacking_drag detail to mention unarmed parents, got %q", findingsByKind["stacking_drag"].Detail)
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
	// Verify explicit queue-push helper vs PR-head helper separation (7340.19) and fallback when no candidate matches.
	if qr := queuePushFullRunOf(h, "prhead"); qr.ok {
		t.Fatalf("queuePushFullRunOf must not match pull_request runs: %+v", qr)
	}
	if fb := fullRunForMerge(h, "prhead", []string{"missing-sha"}); !fb.ok || fb.last != "current" {
		t.Fatalf("fullRunForMerge fallback without matching candidate = %+v, want current", fb)
	}
	// Older wp-queue/* push tasks whose RunNumber fell out of the newest-50 h.runs window still match via ActionTask.Branch.
	if !isQueuePushRun(&ciHistory{}, ActionTask{Event: "push", Branch: "wp-queue/main/99-old"}) {
		t.Fatal("isQueuePushRun must recognize wp-queue/* tasks via ActionTask.Branch even when h.runs lacks the run")
	}
}

func TestCIDoctorPipelineIgnoresForksAndKeptBranches(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := be.clockNow()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, 0)`, be.p.ID, be.f.ID, "me/app"); err != nil {
		t.Fatal(err)
	}
	opened := now.Add(-10 * time.Hour).UnixMilli()
	// 1. A kept integration branch `develop` (recorded via keptBranchKey) has an open PR into `main`,
	// and a PR into `develop`. Because `develop` is kept, the PR into `develop` is NOT git-stacked.
	be.s.putSetting(be.ctx, keptBranchKey(be.f.ID, "me/app", "develop"), "1")
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, head_repo, url, author, ci_state, armed_at, opened_at, created_at, updated_at)
		VALUES
		(?, 'me/app', 1, 'Promote develop', 'open', 'main', 'develop', 'sha1', '', 'https://forge/me/app/pulls/1', 'alice', 'passed', ?, ?, ?, ?),
		(?, 'me/app', 2, 'Feature on develop', 'draft', 'develop', 'feat/x', 'sha2', '', 'https://forge/me/app/pulls/2', 'alice', 'passed', ?, ?, ?, ?),
		(?, 'me/app', 3, 'Fork PR with colliding head', 'open', 'main', 'feat/fork', 'sha3', 'other/app', 'https://forge/me/app/pulls/3', 'bob', 'passed', ?, ?, ?, ?),
		(?, 'me/app', 4, 'PR targeting fork branch name', 'draft', 'feat/fork', 'feat/child', 'sha4', '', 'https://forge/me/app/pulls/4', 'alice', 'passed', ?, ?, ?, ?)`,
		be.f.ID, opened, opened, opened, opened,
		be.f.ID, opened, opened, opened, opened,
		be.f.ID, opened, opened, opened, opened,
		be.f.ID, opened, opened, opened, opened); err != nil {
		t.Fatal(err)
	}
	d, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Pipeline) != 1 {
		t.Fatalf("pipeline = %+v, want 1", d.Pipeline)
	}
	if d.Pipeline[0].StackedPRs != 0 {
		t.Fatalf("fork PRs and kept branches must not be counted as git-stacked: %+v", d.Pipeline[0])
	}
}

func TestCIDoctorPipelineFindingsBoundaries(t *testing.T) {
	cases := []struct {
		name      string
		in        CIPipelineHealth
		wantKinds map[string]string // kind -> level
	}{
		{
			name: "below all floors produces no findings",
			in: CIPipelineHealth{
				Repo: "me/app", WindowDays: 7,
				OpenPRs: 4, StackedPRs: 2, OpenHoursTotal: 100, OpenHoursStacked: 90, // StackedPRs < 3
				CandEnded: 5, CandMergedOn: 0, // CandEnded < 6
				RoundsClassed: 9, RoundsNothingPushed: 9, // RoundsClassed < 10
			},
			wantKinds: map[string]string{},
		},
		{
			name: "exact 40% hours with StackedPRs < 3 is still suppressed",
			in: CIPipelineHealth{
				Repo: "me/app", WindowDays: 7,
				OpenPRs: 5, StackedPRs: 2, OpenHoursTotal: 100, OpenHoursStacked: 40,
			},
			wantKinds: map[string]string{},
		},
		{
			name: "healthy rates produce no findings",
			in: CIPipelineHealth{
				Repo: "me/app", WindowDays: 7,
				OpenPRs: 10, StackedPRs: 3, OpenHoursTotal: 100, OpenHoursStacked: 39, // 30% count < 50% and 39% hrs < 40%
				CandEnded: 10, CandMergedOn: 2, // 20% == floor -> ok
				RoundsClassed: 10, RoundsNothingPushed: 2, RoundsRepeat: 2, // 40% < 50%
			},
			wantKinds: map[string]string{},
		},
		{
			name: "rounds 50-64% emits info; hours>=40% triggers stacking_drag; yield<20% triggers speculative_low_yield",
			in: CIPipelineHealth{
				Repo: "me/app", WindowDays: 7,
				OpenPRs: 10, StackedPRs: 3, MaxStackDepth: 2, OpenHoursTotal: 100, OpenHoursStacked: 40,
				CandEnded: 6, CandMergedOn: 1, CandBatchEnded: 4, CandBatchMergedOn: 0, CandCancelled: 5, TopCancelReason: "head left line", TopCancelCount: 5,
				RoundsTotal: 12, RoundsClassed: 10, RoundsNothingPushed: 3, RoundsRepeat: 2, // 50% -> info
			},
			wantKinds: map[string]string{
				"stacking_drag":         "warn",
				"speculative_low_yield": "warn",
				"babysit_round_churn":   "info",
			},
		},
		{
			name: "count arm alone (>=50% stacked PRs with 0% open hours) triggers stacking_drag",
			in: CIPipelineHealth{
				Repo: "me/app", WindowDays: 7,
				OpenPRs: 10, StackedPRs: 5, MaxStackDepth: 1, OpenHoursTotal: 100, OpenHoursStacked: 0,
			},
			wantKinds: map[string]string{
				"stacking_drag": "warn",
			},
		},
		{
			name: "rounds 64% stays info",
			in: CIPipelineHealth{
				Repo: "me/app", WindowDays: 7,
				RoundsTotal: 100, RoundsClassed: 100, RoundsNothingPushed: 40, RoundsRepeat: 24, // 64% -> info
			},
			wantKinds: map[string]string{
				"babysit_round_churn": "info",
			},
		},
		{
			name: "rounds 49% stays silent",
			in: CIPipelineHealth{
				Repo: "me/app", WindowDays: 7,
				RoundsTotal: 100, RoundsClassed: 100, RoundsNothingPushed: 25, RoundsRepeat: 24, // 49% -> none
			},
			wantKinds: map[string]string{},
		},
		{
			name: "rounds >= 65% escalates babysit_round_churn to warn",
			in: CIPipelineHealth{
				Repo: "me/app", WindowDays: 7,
				RoundsTotal: 20, RoundsClassed: 20, RoundsNothingPushed: 10, RoundsRepeat: 3, // 65% -> warn
			},
			wantKinds: map[string]string{
				"babysit_round_churn": "warn",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := doctorPipelineFindings([]CIPipelineHealth{tc.in})
			if len(got) != len(tc.wantKinds) {
				t.Fatalf("got %d findings (%+v), want %d (%+v)", len(got), got, len(tc.wantKinds), tc.wantKinds)
			}
			for _, f := range got {
				wantLvl, ok := tc.wantKinds[f.Kind]
				if !ok || f.Level != wantLvl {
					t.Errorf("finding %q level=%q, want %q (ok=%v)", f.Kind, f.Level, wantLvl, ok)
				}
				if f.Kind == "speculative_low_yield" && tc.in.CandBatchEnded > 0 && !strings.Contains(f.Detail, "multi-PR batches: 0/4") {
					t.Errorf("expected multi-PR batch detail, got %q", f.Detail)
				}
			}
		})
	}
}

func TestCIDoctorMergedCandidateSHAsEndToEnd(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := be.clockNow()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, 0)`, be.p.ID, be.f.ID, "me/app"); err != nil {
		t.Fatal(err)
	}
	mergedAt := now.Add(-30 * time.Minute).UnixMilli()
	openedAt := now.Add(-2 * time.Hour).UnixMilli()
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, merged_at, head_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 77, 'Merged on candidate', 'merged', 'main', 'feat/77', 'prhead77', 'https://forge/me/app/pulls/77', 'alice', 'passed', ?, ?, ?, ?, ?)`,
		be.f.ID, mergedAt, openedAt, openedAt, openedAt, mergedAt)
	if err != nil {
		t.Fatal(err)
	}
	prID, _ := res.LastInsertId()
	headsRaw, _ := json.Marshal([]stackHead{{PRID: prID, Number: 77, SHA: "prhead77"}})
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO queue_stacks
		(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, note, end_reason, created_at, ended_at)
		VALUES
		(?, 'me/app', 'main', ?, 'base0', ?, 0, 'wp-queue/main/77-xyz', 'candsha77', ?, ?, ?, ?, ?),
		(?, 'me/app', 'main', ?, 'base0', ?, 0, 'wp-queue/main/77-other', 'candsha-other', ?, 'every head merged', 'merged', ?, ?)`,
		be.f.ID, prID, string(headsRaw), stackMerged, ciLineMergedPrefix+"m77", endMerged, now.Add(-60*time.Minute).UnixMilli(), mergedAt,
		be.f.ID, prID, string(headsRaw), stackMerged, now.Add(-90*time.Minute).UnixMilli(), now.Add(-40*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	ref := lineRef{forge: be.f.ID, repo: "me/app", base: "main"}
	got := be.s.mergedCandidateSHAs(be.ctx, ref, now.Add(-24*time.Hour))
	if len(got[prID]) != 1 || got[prID][0] != "candsha77" {
		t.Fatalf("mergedCandidateSHAs = %+v, want [%q] for pr %d", got, "candsha77", prID)
	}
	// Verify doctorLine wires mergedCandidateSHAs -> fullRunForMerge so the 20m candidate run wins over the 4s stub.
	hist := &ciHistory{
		runs: map[int64]ActionRun{
			50: {Index: 50, Event: "push", PrettyRef: "wp-queue/main/77-xyz", Created: now.Add(-55 * time.Minute)},
			51: {Index: 51, Event: "pull_request", PrettyRef: "feat/77", Created: now.Add(-31 * time.Minute)},
		},
		tasks: []ActionTask{
			{Name: "backend", RunNumber: 50, WorkflowID: "ci.yml", Event: "push", SHA: "candsha77", Status: "success", Started: now.Add(-54 * time.Minute), Updated: now.Add(-34 * time.Minute)},
			{Name: "current", RunNumber: 51, WorkflowID: "ci.yml", Event: "pull_request", SHA: "prhead77", Status: "success", Started: now.Add(-31 * time.Minute), Updated: now.Add(-31*time.Minute + 4*time.Second)},
		},
	}
	line, _, err := be.s.doctorLine(be.ctx, ref, be.p.Key, now, &ciRepoData{hist: hist})
	if err != nil {
		t.Fatal(err)
	}
	if len(line.Merged) != 1 || line.Merged[0].EndedBy != "backend" || line.Merged[0].FullRun != 1200 {
		t.Fatalf("expected doctorLine to time 20m candidate backend run, got %+v", line.Merged)
	}
}

func TestCIDoctorPipelineSupersededParentWindowVisibilityAndKeptError(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := be.clockNow()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, 0)`, be.p.ID, be.f.ID, "me/app"); err != nil {
		t.Fatal(err)
	}
	opened := now.Add(-10 * time.Hour).UnixMilli()
	// 1. KeepOpen-superseded open parent #80 + non-superseded child #81 stacked on it (7346.3).
	// Plus an outside=1 PR #82 (excluded from OpenPRs, 7346.5).
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, armed_at, superseded_at, outside, opened_at, created_at, updated_at)
		VALUES
		(?, 'me/app', 80, 'Superseded open parent', 'open', 'main', 'feat/sup80', 'sha80', 'https://forge/me/app/pulls/80', 'alice', 'passed', ?, ?, 0, ?, ?, ?),
		(?, 'me/app', 81, 'Child on superseded', 'draft', 'feat/sup80', 'feat/c81', 'sha81', 'https://forge/me/app/pulls/81', 'alice', 'passed', ?, NULL, 0, ?, ?, ?),
		(?, 'me/app', 82, 'Outside PR', 'open', 'main', 'feat/out82', 'sha82', 'https://forge/me/app/pulls/82', 'ext', 'passed', NULL, NULL, 1, ?, ?, ?)`,
		be.f.ID, opened, opened, opened, opened, opened,
		be.f.ID, opened, opened, opened, opened,
		be.f.ID, opened, opened, opened); err != nil {
		t.Fatal(err)
	}
	// Old babysit round (>7d ago) must be excluded from 7d round totals (7346.5).
	var c81ID int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM pull_requests WHERE number = 81`).Scan(&c81ID); err != nil {
		t.Fatal(err)
	}
	oldAndNewRounds, _ := json.Marshal([]BabysitRound{
		{N: 1, At: now.Add(-8 * 24 * time.Hour), Class: RoundNothingPushed}, // outside 7d window
		{N: 2, At: now.Add(-2 * time.Hour), Class: RoundNew},                // inside 7d window
	})
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, rounds, owner_id, created_at, updated_at, wait_at)
		VALUES (?, ?, 'watching', ?, ?, ?, ?, ?)`,
		c81ID, BabysitWatching, string(oldAndNewRounds), be.admin.User.ID, opened, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// Visible filter hiding the repo produces empty results (7346.5).
	hidden, _, err := be.s.doctorPipeline(be.ctx, now, func(int64, string) (string, bool) { return "", false })
	if err != nil || len(hidden) != 0 {
		t.Fatalf("hidden repo should return empty pipeline, got %+v err=%v", hidden, err)
	}

	// Visible repo counts #81 as stacked and blocked behind KeepOpen-superseded open parent #80,
	// excludes outside PR #82 and superseded PR #80 from OpenPRs, and excludes the 8d-old round.
	got, _, err := be.s.doctorPipeline(be.ctx, now, func(int64, string) (string, bool) { return "APP", true })
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].OpenPRs != 1 || got[0].StackedPRs != 1 || got[0].StackedBlockedByParent != 1 || got[0].RoundsTotal != 1 || got[0].RoundsNothingPushed != 0 {
		t.Fatalf("unexpected pipeline health for superseded parent + 7d window: %+v", got)
	}

	// branchKept DB read error must propagate as an error (so CIDoctor surfaces it in Missing rather than
	// silently treating the branch as kept and undercounting stacking, 7346.1).
	if _, err := be.s.db.W.ExecContext(be.ctx, `ALTER TABLE server_settings RENAME TO server_settings_away`); err != nil {
		t.Fatal(err)
	}
	_, _, berr := be.s.doctorPipeline(be.ctx, now, func(int64, string) (string, bool) { return "APP", true })
	if _, rerr := be.s.db.W.ExecContext(be.ctx, `ALTER TABLE server_settings_away RENAME TO server_settings`); rerr != nil {
		t.Fatal(rerr)
	}
	if berr == nil {
		t.Fatalf("expected doctorPipeline to return an error when branchKept fails, got nil")
	}
}
