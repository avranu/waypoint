package core

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

type doctorTestForge struct {
	ForgeClient
	*doctorLogForge
}

func seedDoctorTestEvidence(t *testing.T, e *env, forgeID int64, repo string, taskID int64, sha, pkg, name, outcome string, at time.Time) {
	t.Helper()
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT OR IGNORE INTO ci_tests(forge_id, repo, package, name) VALUES (?, ?, ?, ?)`,
		forgeID, repo, pkg, name); err != nil {
		t.Fatal(err)
	}
	var testID int64
	if err := e.s.db.R.QueryRowContext(e.ctx,
		`SELECT id FROM ci_tests WHERE forge_id = ? AND repo = ? AND package = ? AND name = ?`,
		forgeID, repo, pkg, name).Scan(&testID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT OR REPLACE INTO ci_test_runs(test_id, task_id, sha, ref, event, tier, on_default, outcome, ms, at)
		VALUES (?, ?, ?, 'main', 'pull_request', '', 0, ?, 50, ?)`,
		testID, taskID, sha, outcome, at.UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

func seedDoctorJobRow(t *testing.T, e *env, forgeID int64, repo string, taskID, runNum int64, workflow, name, status string, end time.Time) {
	t.Helper()
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT OR IGNORE INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at)
		VALUES (?, ?, ?, ?, ?, ?, 'pull_request', 'feat', ?, '', ?, ?, ?)`,
		forgeID, repo, taskID, runNum, workflow, name, fmt.Sprintf("sha%d", runNum), status,
		end.Add(-5*time.Minute).UnixMilli(), end.UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

func setupDoctorEvidenceEnv(t *testing.T) (*env, *Project, *Forge) {
	t.Helper()
	e := newEnv(t)
	e.setClock(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC))
	p := e.project(e.admin, "App", "kanban")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{
		Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr("https://git.example"), Token: ptr("tok"),
	})
	if err != nil {
		t.Fatal(err)
	}
	f, err = e.s.forgeByID(e.ctx, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`,
		p.ID, f.ID); err != nil {
		t.Fatal(err)
	}
	return e, p, f
}

func installDoctorSnapshot(e *env, p *Project, f *Forge, repo string, tasks []ActionTask) {
	now := e.clockNow()
	runs := map[int64]ActionRun{}
	for _, tk := range tasks {
		runs[tk.RunNumber] = ActionRun{
			ID: tk.RunNumber, Index: tk.RunNumber, WorkflowID: tk.WorkflowID,
			PrettyRef: tk.Branch, Event: tk.Event, Status: tk.Status,
			CommitSHA: tk.SHA, Created: tk.Started.Add(-time.Minute),
		}
	}
	snap := &ciSnapshot{
		at: now,
		repos: []*ciRepoData{{
			ref:  ciRepoRef{forge: f, repo: repo, projects: []ciProject{{id: p.ID, key: p.Key}}},
			hist: &ciHistory{at: now, tasks: tasks, runs: runs},
		}},
		runners: map[int64]ciRunners{},
		prs:     map[string]CIPRRef{},
	}
	e.s.ciBoard.mu.Lock()
	e.s.ciBoard.snap = snap
	e.s.ciBoard.at = now
	e.s.ciBoard.mu.Unlock()
}

// WP-2256: unreliable_job surfaces tests that repeated in >= 3 failing runs
// across the 24h doctor window from stored test evidence, ordered by failure
// frequency, even when the latest failing run failed for a different reason,
// without calling the forge's raw job log endpoint.
func TestCIDoctorRepeatFailingTestsRankingAndFiltering(t *testing.T) {
	e, p, f := setupDoctorEvidenceEnv(t)
	now := e.clockNow()
	const repo, wf, job = "acme/app", "ci.yml", "go-race"

	var tasks []ActionTask
	// 10 passing runs + 8 failing runs in the 24h window.
	for i := int64(1); i <= 10; i++ {
		end := now.Add(-time.Duration(20-i) * time.Hour)
		tasks = append(tasks, ActionTask{
			ID: 100 + i, RunNumber: 100 + i, WorkflowID: wf, Name: job,
			SHA: fmt.Sprintf("pass%d", i), Branch: "feat", Event: "pull_request",
			Status: "success", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorJobRow(t, e, f.ID, repo, 100+i, 100+i, wf, job, "success", end)
		seedDoctorTestEvidence(t, e, f.ID, repo, 100+i, fmt.Sprintf("pass%d", i), "internal/core", "TestHealthy", "pass", end)
	}
	for i := int64(1); i <= 8; i++ {
		end := now.Add(-time.Duration(9-i) * time.Hour)
		tid := 200 + i
		sha := fmt.Sprintf("fail%d", i)
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: job,
			SHA: sha, Branch: "feat", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorJobRow(t, e, f.ID, repo, tid, tid, wf, job, "failure", end)
		// TestActivityEventsKeepTheStallWatchAtBay fails in runs 1..6 (6 runs),
		// NOT in the latest failing run 8.
		if i <= 6 {
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/core", "TestActivityEventsKeepTheStallWatchAtBay", "fail", end)
		}
		// Tie at 4 failing runs: TestTieB and TestTieA should sort alphabetically.
		if i <= 4 {
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/core", "TestTieB", "fail", end)
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/core", "TestTieA", "fail", end)
		}
		// Exactly at threshold (3 failing runs).
		if i <= 3 {
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/api", "TestAtThreshold", "fail", end)
		}
		// Below threshold (2 failing runs): must be filtered out.
		if i <= 2 {
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/core", "TestBelowThreshold", "fail", end)
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/core", "TestOutsideWindow", "fail", end)
		}
		// Latest failing run (8) fails only on a one-off test.
		if i == 8 {
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/core", "TestLatestOneOff", "fail", end)
		}
	}
	// Extra failures of TestOutsideWindow older than the 24h doctor window:
	// must NOT push TestOutsideWindow over the >= 3 threshold.
	for i := int64(1); i <= 3; i++ {
		old := now.Add(-26*time.Hour - time.Duration(i)*time.Minute)
		seedDoctorTestEvidence(t, e, f.ID, repo, 500+i, fmt.Sprintf("old%d", i), "internal/core", "TestOutsideWindow", "fail", old)
	}

	logs := &doctorLogForge{
		jobs: map[int64][]ActionJob{208: {{ID: 999, Name: job, TaskID: 208}}},
		logs: map[int64]string{999: "--- FAIL: TestLatestOneOff (0.01s)\n"},
	}
	e.s.Forges = &doctorTestForge{doctorLogForge: logs}
	installDoctorSnapshot(e, p, f, repo, tasks)

	d, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if logs.reads != 0 {
		t.Errorf("raw forge log reads = %d, want 0 when stored test evidence exists", logs.reads)
	}
	ji := slices.IndexFunc(d.Jobs, func(j CIDoctorJob) bool { return j.Name == job })
	if ji < 0 {
		t.Fatalf("no %s job in %+v", job, d.Jobs)
	}
	gotJob := d.Jobs[ji]
	wantTests := []string{"TestActivityEventsKeepTheStallWatchAtBay", "TestTieA", "TestTieB", "TestAtThreshold"}
	if !slices.Equal(gotJob.Tests, wantTests) {
		t.Fatalf("j.Tests = %q, want %q", gotJob.Tests, wantTests)
	}
	wantFails := []int{6, 4, 4, 3}
	if len(gotJob.RepeatTests) != len(wantFails) {
		t.Fatalf("j.RepeatTests = %+v, want %d entries", gotJob.RepeatTests, len(wantFails))
	}
	for i, w := range wantFails {
		if gotJob.RepeatTests[i].Name != wantTests[i] || gotJob.RepeatTests[i].Fails != w {
			t.Errorf("RepeatTests[%d] = %+v, want %s (%d)", i, gotJob.RepeatTests[i], wantTests[i], w)
		}
	}

	fi := slices.IndexFunc(d.Findings, func(f CIFinding) bool { return f.Kind == "unreliable_job" })
	if fi < 0 {
		t.Fatalf("no unreliable_job finding in %+v", d.Findings)
	}
	fnd := d.Findings[fi]
	if !strings.Contains(fnd.Title, ": TestActivityEventsKeepTheStallWatchAtBay, TestTieA, TestTieB and 1 more") {
		t.Errorf("title = %q, want top 3 repeat-failing tests and 1 more", fnd.Title)
	}
	if strings.Contains(fnd.Title, "TestBelowThreshold") || strings.Contains(fnd.Title, "TestOutsideWindow") || strings.Contains(fnd.Title, "TestLatestOneOff") {
		t.Errorf("title leaked <3 or out-of-window test: %q", fnd.Title)
	}
	if !strings.Contains(fnd.Detail, "Repeat failures (last 24h): TestActivityEventsKeepTheStallWatchAtBay (6 failing runs; no open issue in APP)") {
		t.Errorf("detail = %q, want repeat failures summary with project hint", fnd.Detail)
	}
}

// WP-2256: when a job HAS stored test evidence in the doctor window, tests with
// < 3 failing runs are filtered out and do not fall back to raw log reads.
func TestCIDoctorRepeatTestsBelowThresholdNoFallback(t *testing.T) {
	e, p, f := setupDoctorEvidenceEnv(t)
	now := e.clockNow()
	const repo, wf, job = "acme/app", "ci.yml", "go-race"

	var tasks []ActionTask
	for i := int64(1); i <= 4; i++ {
		end := now.Add(-time.Duration(10-i) * time.Hour)
		status := "success"
		if i >= 3 {
			status = "failure"
		}
		tasks = append(tasks, ActionTask{
			ID: 10 + i, RunNumber: 10 + i, WorkflowID: wf, Name: job,
			SHA: fmt.Sprintf("sha%d", i), Branch: "feat", Event: "pull_request",
			Status: status, Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorJobRow(t, e, f.ID, repo, 10+i, 10+i, wf, job, status, end)
		outcome := "pass"
		if status == "failure" {
			outcome = "fail"
		}
		seedDoctorTestEvidence(t, e, f.ID, repo, 10+i, fmt.Sprintf("sha%d", i), "internal/core", "TestOnlyTwice", outcome, end)
	}
	logs := &doctorLogForge{
		jobs: map[int64][]ActionJob{14: {{ID: 88, Name: job, TaskID: 14}}},
		logs: map[int64]string{88: "--- FAIL: TestOnlyTwice (0.01s)\n"},
	}
	e.s.Forges = &doctorTestForge{doctorLogForge: logs}
	installDoctorSnapshot(e, p, f, repo, tasks)

	d, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if logs.reads != 0 {
		t.Errorf("raw forge log reads = %d, want 0 when job has stored evidence", logs.reads)
	}
	ji := slices.IndexFunc(d.Jobs, func(j CIDoctorJob) bool { return j.Name == job })
	if ji < 0 {
		t.Fatalf("no %s job in %+v", job, d.Jobs)
	}
	if len(d.Jobs[ji].Tests) != 0 || len(d.Jobs[ji].RepeatTests) != 0 {
		t.Errorf("tests = %v, repeat = %+v; want empty for < 3 failing runs", d.Jobs[ji].Tests, d.Jobs[ji].RepeatTests)
	}
}

// WP-2256: jobs without stored test evidence do not borrow another job's stored
// tests, fall back cleanly when no log reader is present (empty Tests), and
// still isolate per-job stored tests across shards.
func TestCIDoctorMissingEvidenceFallbackAndJobIsolation(t *testing.T) {
	e, p, f := setupDoctorEvidenceEnv(t)
	now := e.clockNow()
	const repo, wf = "acme/app", "ci.yml"

	var tasks []ActionTask
	// go-race (shard 1): has stored evidence with TestShardOne failing 4x.
	for i := int64(1); i <= 4; i++ {
		end := now.Add(-time.Duration(6-i) * time.Hour)
		tid := 100 + i
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: "backend shard (1)",
			SHA: fmt.Sprintf("s1-%d", i), Branch: "feat", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorJobRow(t, e, f.ID, repo, tid, tid, wf, "backend shard (1)", "failure", end)
		seedDoctorTestEvidence(t, e, f.ID, repo, tid, fmt.Sprintf("s1-%d", i), "internal/a", "TestShardOne", "fail", end)
	}
	// backend shard (2): has stored evidence with TestShardTwo failing 3x.
	for i := int64(1); i <= 4; i++ {
		end := now.Add(-time.Duration(6-i) * time.Hour)
		tid := 200 + i
		status := "failure"
		if i == 4 {
			status = "success"
		}
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: "backend shard (2)",
			SHA: fmt.Sprintf("s2-%d", i), Branch: "feat", Event: "pull_request",
			Status: status, Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorJobRow(t, e, f.ID, repo, tid, tid, wf, "backend shard (2)", status, end)
		outcome := "fail"
		if status == "success" {
			outcome = "pass"
		}
		seedDoctorTestEvidence(t, e, f.ID, repo, tid, fmt.Sprintf("s2-%d", i), "internal/b", "TestShardTwo", outcome, end)
	}
	// e2e shard 2: NO stored test evidence at all.
	for i := int64(1); i <= 4; i++ {
		end := now.Add(-time.Duration(6-i) * time.Hour)
		tid := 300 + i
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: "e2e shard 2",
			SHA: fmt.Sprintf("e2e-%d", i), Branch: "feat", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorJobRow(t, e, f.ID, repo, tid, tid, wf, "e2e shard 2", "failure", end)
	}

	// Case 1: no jobLogReader configured -> e2e shard 2 degrades cleanly to empty Tests.
	e.s.Forges = nil
	installDoctorSnapshot(e, p, f, repo, tasks)
	d, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	jobByName := func(d *CIDoctor, name string) CIDoctorJob {
		t.Helper()
		i := slices.IndexFunc(d.Jobs, func(j CIDoctorJob) bool { return j.Name == name })
		if i < 0 {
			t.Fatalf("missing job %q in %+v", name, d.Jobs)
		}
		return d.Jobs[i]
	}
	if got := jobByName(d, "backend shard (1)").Tests; !slices.Equal(got, []string{"TestShardOne"}) {
		t.Errorf("shard 1 tests = %q, want [TestShardOne]", got)
	}
	if got := jobByName(d, "backend shard (2)").Tests; !slices.Equal(got, []string{"TestShardTwo"}) {
		t.Errorf("shard 2 tests = %q, want [TestShardTwo]", got)
	}
	if got := jobByName(d, "e2e shard 2"); len(got.Tests) != 0 || len(got.RepeatTests) != 0 {
		t.Errorf("e2e without evidence borrowed tests: %+v", got)
	}
	// Finding for e2e shard 2 still renders cleanly with no suffix or repeat line.
	e2eIdx := slices.IndexFunc(d.Findings, func(f CIFinding) bool { return f.Kind == "unreliable_job" && strings.Contains(f.Title, "e2e shard 2") })
	if e2eIdx < 0 {
		t.Fatalf("no unreliable_job finding for e2e shard 2 in %+v", d.Findings)
	}
	if strings.Contains(d.Findings[e2eIdx].Title, "TestShard") || strings.Contains(d.Findings[e2eIdx].Detail, "Repeat failures") {
		t.Errorf("e2e finding polluted by Go evidence: %+v", d.Findings[e2eIdx])
	}

	// Case 2: jobLogReader present -> e2e falls back to latest log, while Go shards still make 0 log reads.
	logs := &doctorLogForge{
		jobs: map[int64][]ActionJob{304: {{ID: 777, Name: "e2e shard 2", TaskID: 304}}},
		logs: map[int64]string{777: "== 62-audits.mjs\nFAIL audit renders\nFAILED: 62-audits.mjs\n-- 62-audits.mjs took 10s\n"},
	}
	e.s.Forges = &doctorTestForge{doctorLogForge: logs}
	d2, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if logs.reads != 1 {
		t.Errorf("log reads = %d, want 1 (only for e2e without stored evidence)", logs.reads)
	}
	if got := jobByName(d2, "e2e shard 2").Tests; !slices.Equal(got, []string{"62-audits.mjs: audit renders"}) {
		t.Errorf("e2e fallback tests = %q, want Playwright test name", got)
	}
	if got := jobByName(d2, "backend shard (1)").Tests; !slices.Equal(got, []string{"TestShardOne"}) {
		t.Errorf("shard 1 tests = %q, want [TestShardOne]", got)
	}
}

// WP-2256: open-issue hint checks only open, visible issues in the repo's
// owning project (matching title or description on identifier boundaries;
// ignoring closed issues and other projects).
func TestCIDoctorOpenIssueHintSameProjectOnly(t *testing.T) {
	e, ownProj, f := setupDoctorEvidenceEnv(t)
	otherProj := e.project(e.admin, "Other", "kanban")
	now := e.clockNow()
	const repo, wf, job = "acme/app", "ci.yml", "go-race"

	// Open issue in owning project matching by title.
	titleIssue, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{
		Project: ownProj.Key, Type: "bug", Title: "Flaky in CI: TestTrackedTitle",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Open issue in owning project matching by description.
	descIssue, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{
		Project: ownProj.Key, Type: "bug", Title: "Investigate race failures",
		Description: "Repeatedly fails in `TestTrackedDesc` under -race.",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Closed (done) issue in owning project: must NOT match.
	closedIssue, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{
		Project: ownProj.Key, Type: "bug", Title: "Flaky in CI: TestClosedOnly",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`UPDATE issues SET status_id = (SELECT id FROM statuses WHERE project_id = ? AND category = 'done' LIMIT 1) WHERE id = ?`,
		ownProj.ID, closedIssue.ID); err != nil {
		t.Fatal(err)
	}
	// Open issue in owning project mentioning a longer identifier (TestPrefixExtra):
	// must NOT falsely match TestPrefix.
	if _, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{
		Project: ownProj.Key, Type: "bug", Title: "Flaky in CI: TestPrefixExtra",
	}); err != nil {
		t.Fatal(err)
	}
	// Open issue in a DIFFERENT project mentioning TestUntrackedInOwn:
	// must NOT match (same project only, no cross-project noise).
	if _, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{
		Project: otherProj.Key, Type: "bug", Title: "Flaky in CI: TestUntrackedInOwn",
	}); err != nil {
		t.Fatal(err)
	}

	var tasks []ActionTask
	for i := int64(1); i <= 6; i++ {
		end := now.Add(-time.Duration(7-i) * time.Hour)
		tid := 400 + i
		sha := fmt.Sprintf("h%d", i)
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: job,
			SHA: sha, Branch: "feat", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorJobRow(t, e, f.ID, repo, tid, tid, wf, job, "failure", end)
		// Ranked order: TestTrackedTitle (6), TestTrackedDesc (5), TestUntrackedInOwn (4).
		seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/core", "TestTrackedTitle", "fail", end)
		if i <= 5 {
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/core", "TestTrackedDesc", "fail", end)
		}
		if i <= 4 {
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/core", "TestUntrackedInOwn", "fail", end)
		}
	}
	installDoctorSnapshot(e, ownProj, f, repo, tasks)

	d, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	ji := slices.IndexFunc(d.Jobs, func(j CIDoctorJob) bool { return j.Name == job })
	if ji < 0 {
		t.Fatalf("missing job %s", job)
	}
	rep := d.Jobs[ji].RepeatTests
	if len(rep) != 3 {
		t.Fatalf("RepeatTests = %+v, want 3", rep)
	}
	if rep[0].Name != "TestTrackedTitle" || rep[0].Issue != titleIssue.Key {
		t.Errorf("rep[0] = %+v, want %s with issue %s", rep[0], "TestTrackedTitle", titleIssue.Key)
	}
	if rep[1].Name != "TestTrackedDesc" || rep[1].Issue != descIssue.Key {
		t.Errorf("rep[1] = %+v, want %s with issue %s", rep[1], "TestTrackedDesc", descIssue.Key)
	}
	if rep[2].Name != "TestUntrackedInOwn" || rep[2].Issue != "" {
		t.Errorf("rep[2] = %+v, want TestUntrackedInOwn with empty Issue (must not match %s)", rep[2], otherProj.Key)
	}
	fi := slices.IndexFunc(d.Findings, func(f CIFinding) bool { return f.Kind == "unreliable_job" })
	if fi < 0 {
		t.Fatalf("no unreliable_job finding in %+v", d.Findings)
	}
	detail := d.Findings[fi].Detail
	for _, want := range []string{
		fmt.Sprintf("TestTrackedTitle (6 failing runs; open issue %s)", titleIssue.Key),
		fmt.Sprintf("TestTrackedDesc (5 failing runs; open issue %s)", descIssue.Key),
		fmt.Sprintf("TestUntrackedInOwn (4 failing runs; no open issue in %s)", ownProj.Key),
	} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail = %q, missing %q", detail, want)
		}
	}

	// Verify closed (done and canceled) issues and prefix-only identifiers do not match.
	canceledIssue, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{
		Project: ownProj.Key, Type: "bug", Title: "Flaky in CI: TestCanceledOnly",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`UPDATE issues SET status_id = (SELECT id FROM statuses WHERE project_id = ? AND category = 'canceled' LIMIT 1) WHERE id = ?`,
		ownProj.ID, canceledIssue.ID); err != nil {
		t.Fatal(err)
	}
	if got, ok := e.s.doctorTestOpenIssue(e.ctx, e.admin, ownProj.ID, "TestClosedOnly"); !ok || got != "" {
		t.Errorf("closed issue = (%q, %v), want (\"\", true)", got, ok)
	}
	if got, ok := e.s.doctorTestOpenIssue(e.ctx, e.admin, ownProj.ID, "TestCanceledOnly"); !ok || got != "" {
		t.Errorf("canceled issue = (%q, %v), want (\"\", true)", got, ok)
	}
	if got, ok := e.s.doctorTestOpenIssue(e.ctx, e.admin, ownProj.ID, "TestPrefix"); !ok || got != "" {
		t.Errorf("prefix-only identifier = (%q, %v), want (\"\", true)", got, ok)
	}
	// Verify non-member actor sees no issues from ownProj directly or via CIDoctor.
	outsider := e.user("outsider", false)
	if got, ok := e.s.doctorTestOpenIssue(e.ctx, outsider, ownProj.ID, "TestTrackedTitle"); !ok || got != "" {
		t.Errorf("unauthorized actor = (%q, %v), want (\"\", true)", got, ok)
	}
	// Attach a second project that outsider CAN view: CIDoctor picks the first
	// attached project the actor can see (3529.18) and checks open issues there.
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`,
		otherProj.ID, f.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetMember(e.ctx, e.admin, otherProj.Key, outsider.User.Username, "viewer"); err != nil {
		t.Fatal(err)
	}
	e.s.ciBoard.mu.Lock()
	e.s.ciBoard.snap.repos[0].ref.projects = append(e.s.ciBoard.snap.repos[0].ref.projects, ciProject{id: otherProj.ID, key: otherProj.Key})
	e.s.ciBoard.mu.Unlock()
	dOut, err := e.s.CIDoctor(e.ctx, outsider)
	if err != nil {
		t.Fatal(err)
	}
	jiOut := slices.IndexFunc(dOut.Jobs, func(j CIDoctorJob) bool { return j.Name == job })
	if jiOut < 0 {
		t.Fatalf("outsider missing job %s in %+v", job, dOut.Jobs)
	}
	if dOut.Jobs[jiOut].Project != otherProj.Key {
		t.Errorf("outsider project = %q, want %q", dOut.Jobs[jiOut].Project, otherProj.Key)
	}
	if got := dOut.Jobs[jiOut].RepeatTests[0].Issue; got != "" {
		t.Errorf("outsider leaked ownProj issue %q", got)
	}
	if got := dOut.Jobs[jiOut].RepeatTests[2].Issue; !strings.HasPrefix(got, otherProj.Key+"-") {
		t.Errorf("outsider missed %s open issue, got %q", otherProj.Key, got)
	}
}

// 3529.1, 3529.3: when open-issue lookup fails or context is canceled,
// repeatTestsDetail must NOT falsely claim "no open issue in PROJECT".
func TestCIDoctorOpenIssueLookupFailureNoFalseNegative(t *testing.T) {
	e, p, _ := setupDoctorEvidenceEnv(t)
	if _, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{
		Project: p.Key, Type: "bug", Title: "Flaky in CI: TestCanceledCtx",
	}); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(e.ctx)
	cancel()
	if key, ok := e.s.doctorTestOpenIssue(cctx, e.admin, p.ID, "TestCanceledCtx"); ok || key != "" {
		t.Errorf("canceled lookup = (%q, %v), want (\"\", false)", key, ok)
	}
	// Render detail with an unchecked test vs a checked negative test.
	detail := repeatTestsDetail([]CIDoctorTest{
		{Name: "TestChecked", Fails: 4, IssueChecked: true},
		{Name: "TestUnchecked", Fails: 3, IssueChecked: false},
	}, p.Key)
	if !strings.Contains(detail, "TestChecked (4 failing runs; no open issue in "+p.Key+")") {
		t.Errorf("checked negative missing hint: %q", detail)
	}
	if !strings.Contains(detail, "TestUnchecked (3 failing runs)") || strings.Contains(detail, "TestUnchecked (3 failing runs; no open issue") {
		t.Errorf("unchecked test falsely printed negative hint: %q", detail)
	}
}

// 3529.2, 3529.6: tasks excluded by fatesOf as not the job's own (conflicted
// stack runs, failed-after) do not count toward repeat-failing tests; and
// OnePR stored-evidence jobs name only that PR's own failing runs.
func TestCIDoctorExcludesNotOwnAndOnePRUnrelatedRuns(t *testing.T) {
	e, p, f := setupDoctorEvidenceEnv(t)
	now := e.clockNow()
	const repo, wf = "acme/app", "ci.yml"

	res, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO pull_requests(forge_id, repo, number, url, title, state, base_ref, head_ref, head_sha, author, created_at, updated_at)
		VALUES (?, ?, 42, 'https://git.example/acme/app/pulls/42', 'PR 42', 'open', 'main', 'pr42', 'pr42sha', 'alice', ?, ?)`,
		f.ID, repo, now.Add(-2*time.Hour).UnixMilli(), now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	prID, _ := res.LastInsertId()

	// Part 1: Unreliable job with 3 passes + 2 own failures (TestOwnTwice) + 3 conflicted
	// stack failures (TestConflictOnly) -> Runs=8, Failure=2 (unreliable), TestConflictOnly must NOT be named!
	var tasks []ActionTask
	for i := int64(1); i <= 3; i++ {
		end := now.Add(-time.Duration(10-i) * time.Hour)
		tid := 100 + i
		sha := fmt.Sprintf("ok%d", i)
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: "go-race",
			SHA: sha, Branch: "feat", Event: "pull_request",
			Status: "success", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/core", "TestHealthy", "pass", end)
	}
	for i := int64(1); i <= 2; i++ {
		end := now.Add(-time.Duration(5-i) * time.Hour)
		tid := 200 + i
		sha := fmt.Sprintf("own%d", i)
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: "go-race",
			SHA: sha, Branch: "feat", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/core", "TestOwnTwice", "fail", end)
	}
	for i := int64(1); i <= 3; i++ {
		end := now.Add(-time.Duration(3-i) * time.Hour)
		tid := 300 + i
		sha := fmt.Sprintf("conf%d", i)
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: "go-race",
			SHA: sha, Branch: stackPrefix + "main/1-a", Event: "push",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, created_at)
			VALUES (?, ?, 'main', ?, 'b', '[]', 0, ?, ?, ?, ?)`,
			f.ID, repo, prID, stackPrefix+"main/1-a", sha, stackConflict, end.Add(-time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/core", "TestConflictOnly", "fail", end)
	}

	// Part 2: OnePR job ("go-unit"): 5 passes + 2 own failures on PR #42's head
	// (TestPR42Only) + 1 conflicted failure on another PR (TestUnrelatedPR).
	for i := int64(1); i <= 5; i++ {
		end := now.Add(-time.Duration(10-i) * time.Hour)
		tid := 400 + i
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: "go-unit",
			SHA: fmt.Sprintf("upass%d", i), Branch: "feat", Event: "pull_request",
			Status: "success", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorTestEvidence(t, e, f.ID, repo, tid, fmt.Sprintf("upass%d", i), "internal/core", "TestHealthy", "pass", end)
	}
	for i := int64(1); i <= 2; i++ {
		end := now.Add(-time.Duration(3-i) * time.Hour)
		tid := 500 + i
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: "go-unit",
			SHA: "pr42sha", Branch: "pr42", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorTestEvidence(t, e, f.ID, repo, tid, "pr42sha", "internal/core", "TestPR42Only", "fail", end)
	}
	// Add a conflicted task for go-unit with TestUnrelatedPR (notOwn, not PR 42).
	end := now.Add(-30 * time.Minute)
	tasks = append(tasks, ActionTask{
		ID: 599, RunNumber: 599, WorkflowID: wf, Name: "go-unit",
		SHA: "confother", Branch: stackPrefix + "main/9-z", Event: "push",
		Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
	})
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, created_at)
		VALUES (?, ?, 'main', ?, 'b', '[]', 0, ?, 'confother', ?, ?)`,
		f.ID, repo, prID, stackPrefix+"main/9-z", stackConflict, end.Add(-time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	seedDoctorTestEvidence(t, e, f.ID, repo, 599, "confother", "internal/core", "TestUnrelatedPR", "fail", end)

	installDoctorSnapshot(e, p, f, repo, tasks)
	d, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	seenRace, seenUnit := false, false
	for _, j := range d.Jobs {
		switch j.Name {
		case "go-race":
			seenRace = true
			if !j.Unreliable {
				t.Fatalf("go-race = %+v, want Unreliable=true", j)
			}
			if len(j.Tests) != 0 || len(j.RepeatTests) != 0 {
				t.Errorf("go-race counted conflicted notOwn tasks: Tests=%v RepeatTests=%+v", j.Tests, j.RepeatTests)
			}
		case "go-unit":
			seenUnit = true
			if j.OnePR != 42 || j.Unreliable {
				t.Fatalf("go-unit = %+v, want OnePR=42, Unreliable=false", j)
			}
			if !slices.Equal(j.Tests, []string{"TestPR42Only"}) {
				t.Errorf("go-unit Tests = %q, want [TestPR42Only]", j.Tests)
			}
		}
	}
	if !seenRace || !seenUnit {
		t.Fatalf("expected both go-race (%v) and go-unit (%v) in %+v", seenRace, seenUnit, d.Jobs)
	}
}

// 3529.4, 3529.9: a job with no stored evidence tasks (e.g. cancel-only) does
// not inherit repo-wide failing tests, and two forges with identically named
// repos do not leak stored evidence across forges.
func TestCIDoctorNoRepoWideLeakAndCrossForgeIsolation(t *testing.T) {
	e, p, f1 := setupDoctorEvidenceEnv(t)
	f2, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{
		Kind: ptr("forgejo"), Name: ptr("Forge2"), BaseURL: ptr("https://git2.example"), Token: ptr("tok2"),
	})
	if err != nil {
		t.Fatal(err)
	}
	f2, err = e.s.forgeByID(e.ctx, f2.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := e.clockNow()
	const repo, wf = "acme/app", "ci.yml"

	// Forge 1 has stored evidence with TestForge1 failing 4x in go-race.
	for i := int64(1); i <= 4; i++ {
		seedDoctorTestEvidence(t, e, f1.ID, repo, 100+i, fmt.Sprintf("f1-%d", i), "internal/core", "TestForge1", "fail", now.Add(-time.Hour))
	}
	// Forge 2 has a cancel-only unreliable job (lastFail.task == 0) and no evidence.
	d := &CIDoctor{
		GeneratedAt: now,
		Jobs: []CIDoctorJob{
			{Repo: repo, Workflow: wf, Name: "cancel-only", Unreliable: true, forgeIDs: []int64{f2.ID}},
			{Repo: repo, Workflow: wf, Name: "no-forge", Unreliable: true},
		},
	}
	hist := map[string]*ciRepoData{
		ciRepoKey(f1.ID, repo): {ref: ciRepoRef{forge: f1, repo: repo}, hist: &ciHistory{at: now}},
		ciRepoKey(f2.ID, repo): {ref: ciRepoRef{forge: f2, repo: repo}, hist: &ciHistory{at: now}},
	}
	if err := e.s.readDoctorTests(e.ctx, e.admin, nil, d, hist); err != nil {
		t.Fatal(err)
	}
	for _, j := range d.Jobs {
		if len(j.Tests) != 0 || len(j.RepeatTests) != 0 {
			t.Errorf("job %s leaked tests from another forge/empty map: Tests=%v Repeat=%+v", j.Name, j.Tests, j.RepeatTests)
		}
	}
	_ = p
}

// 3529.5: errors loading stored test evidence are surfaced in CIDoctor's
// Missing list instead of being dropped silently.
func TestCIDoctorEvidenceReadErrorSurfacesInMissing(t *testing.T) {
	e, p, f := setupDoctorEvidenceEnv(t)
	now := e.clockNow()
	const repo, wf, job = "acme/app", "ci.yml", "go-race"

	var tasks []ActionTask
	for i := int64(1); i <= 4; i++ {
		end := now.Add(-time.Duration(5-i) * time.Hour)
		tasks = append(tasks, ActionTask{
			ID: 100 + i, RunNumber: 100 + i, WorkflowID: wf, Name: job,
			SHA: fmt.Sprintf("s%d", i), Branch: "feat", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
	}
	installDoctorSnapshot(e, p, f, repo, tasks)

	if _, err := e.s.db.W.ExecContext(e.ctx, `ALTER TABLE ci_test_runs RENAME TO ci_test_runs_away`); err != nil {
		t.Fatal(err)
	}
	d, err := e.s.CIDoctor(e.ctx, e.admin)
	if _, rerr := e.s.db.W.ExecContext(context.Background(), `ALTER TABLE ci_test_runs_away RENAME TO ci_test_runs`); rerr != nil {
		t.Fatal(rerr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(d.Missing, func(m string) bool { return strings.Contains(m, "the failing tests of the unreliable jobs") }) {
		t.Fatalf("missing = %q, want failing tests error reported", d.Missing)
	}
}

// 3529.10, 3529.11, 3549.2: duplicate test names across packages stay consistent
// between title and detail ("and N more"), Package tie-breaks deterministically,
// ci_jobs maps kept/non-snapshot tasks, unmapped tasks are excluded, and JSON
// fields marshal cleanly.
func TestCIDoctorDuplicateNamesCiJobsUnmappedAndJSON(t *testing.T) {
	e, p, f := setupDoctorEvidenceEnv(t)
	now := e.clockNow()
	const repo, wf, job = "acme/app", "ci.yml", "go-race"

	var tasks []ActionTask
	// Put only tasks 101..104 in the live snapshot.
	for i := int64(1); i <= 4; i++ {
		end := now.Add(-time.Duration(8-i) * time.Hour)
		tid := 100 + i
		sha := fmt.Sprintf("s%d", i)
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: job,
			SHA: sha, Branch: "feat", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		// TestDup fails 4x in internal/a and 4x in internal/b (Package tie-break: a before b).
		seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/b", "TestDup", "fail", end)
		seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/a", "TestDup", "fail", end)
		if i <= 3 {
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, sha, "internal/c", "TestThird", "fail", end)
		}
	}
	// TestFourth fails once in live task 101 and twice in ci_jobs-only kept
	// tasks 201 and 202 (tests ci_jobs SQL mapping) -> total 3.
	seedDoctorTestEvidence(t, e, f.ID, repo, 101, "s1", "internal/d", "TestFourth", "fail", now.Add(-7*time.Hour))
	seedDoctorJobRow(t, e, f.ID, repo, 201, 201, wf, job, "failure", now.Add(-6*time.Hour))
	seedDoctorTestEvidence(t, e, f.ID, repo, 201, "s201", "internal/d", "TestFourth", "fail", now.Add(-6*time.Hour))
	seedDoctorJobRow(t, e, f.ID, repo, 202, 202, wf, job, "failure", now.Add(-5*time.Hour))
	seedDoctorTestEvidence(t, e, f.ID, repo, 202, "s202", "internal/d", "TestFourth", "fail", now.Add(-5*time.Hour))
	// 3549.2: TestUnmappedOnly fails twice in mapped tasks (101, 102) plus
	// twice in unmapped tasks (301, 302) absent from snapshot and ci_jobs ->
	// unmapped tasks must NOT be credited to go-race, so count stays 2 (< 3).
	seedDoctorTestEvidence(t, e, f.ID, repo, 101, "s1", "internal/e", "TestUnmappedOnly", "fail", now.Add(-7*time.Hour))
	seedDoctorTestEvidence(t, e, f.ID, repo, 102, "s2", "internal/e", "TestUnmappedOnly", "fail", now.Add(-6*time.Hour))
	seedDoctorTestEvidence(t, e, f.ID, repo, 301, "s301", "internal/e", "TestUnmappedOnly", "fail", now.Add(-5*time.Hour))
	seedDoctorTestEvidence(t, e, f.ID, repo, 302, "s302", "internal/e", "TestUnmappedOnly", "fail", now.Add(-4*time.Hour))

	installDoctorSnapshot(e, p, f, repo, tasks)
	d, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	ji := slices.IndexFunc(d.Jobs, func(j CIDoctorJob) bool { return j.Name == job })
	if ji < 0 {
		t.Fatalf("missing job %s", job)
	}
	gotJob := d.Jobs[ji]
	wantLabels := []string{"internal/a: TestDup", "internal/b: TestDup", "TestFourth", "TestThird"}
	if !slices.Equal(gotJob.Tests, wantLabels) {
		t.Fatalf("Tests = %q, want %q", gotJob.Tests, wantLabels)
	}
	if len(gotJob.RepeatTests) != 4 || gotJob.RepeatTests[0].Package != "internal/a" || gotJob.RepeatTests[1].Package != "internal/b" {
		t.Fatalf("RepeatTests = %+v, want internal/a before internal/b", gotJob.RepeatTests)
	}
	fi := slices.IndexFunc(d.Findings, func(f CIFinding) bool { return f.Kind == "unreliable_job" })
	if fi < 0 {
		t.Fatalf("no unreliable_job finding in %+v", d.Findings)
	}
	if !strings.Contains(d.Findings[fi].Title, ": internal/a: TestDup, internal/b: TestDup, TestFourth and 1 more") {
		t.Errorf("title = %q", d.Findings[fi].Title)
	}
	if !strings.Contains(d.Findings[fi].Detail, "internal/a: TestDup (4 failing runs; no open issue in APP), internal/b: TestDup (4 failing runs; no open issue in APP), TestFourth (3 failing runs; no open issue in APP) and 1 more.") {
		t.Errorf("detail = %q", d.Findings[fi].Detail)
	}
	// Verify JSON marshaling of repeat_tests, project, and omitempty.
	raw, err := json.Marshal(gotJob)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"repeat_tests":[`) || !strings.Contains(string(raw), `"project":"APP"`) || !strings.Contains(string(raw), `"issue_checked":true`) {
		t.Errorf("json = %s", raw)
	}
	emptyRaw, err := json.Marshal(CIDoctorJob{Repo: repo, Name: "other"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(emptyRaw), `"repeat_tests"`) || strings.Contains(string(emptyRaw), `"project"`) {
		t.Errorf("empty job json should omit repeat_tests/project: %s", emptyRaw)
	}
}

// 3547.1, 3549.1: when a job has stored pass rows on healthy runs, but its
// latest failing task (for unreliable_job or OnePR) has no stored rows in
// ci_test_runs, readDoctorTests falls back to reading that failing task's log.
func TestCIDoctorLogFallbackWhenPassingHasEvidenceButFailingDoesNot(t *testing.T) {
	t.Run("latest failures unrecorded", func(t *testing.T) { testCIDoctorLogFallback(t, false) })
	// 3578.1: the latest failures have passing rows but no failing row
	// (partial recording, a timeout after some tests passed): their stored
	// rows don't say what failed, so their logs are still read.
	t.Run("latest failures with passing rows only", func(t *testing.T) { testCIDoctorLogFallback(t, true) })
}

func testCIDoctorLogFallback(t *testing.T, latestPassRows bool) {
	e, p, f := setupDoctorEvidenceEnv(t)
	now := e.clockNow()
	const repo, wf = "acme/app", "ci.yml"

	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO pull_requests(forge_id, repo, number, url, title, state, base_ref, head_ref, head_sha, author, created_at, updated_at)
		VALUES (?, ?, 77, 'https://git.example/acme/app/pulls/77', 'PR 77', 'open', 'main', 'pr77', 'pr77sha', 'alice', ?, ?)`,
		f.ID, repo, now.Add(-2*time.Hour).UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	var tasks []ActionTask
	// Job 1 (unreliable): 2 passing runs with stored pass rows + 2 failing runs
	// with NO stored rows. Latest failing task 104 has a log naming TestFromLog.
	for i := int64(1); i <= 2; i++ {
		end := now.Add(-time.Duration(6-i) * time.Hour)
		tid := 100 + i
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: "go-race",
			SHA: fmt.Sprintf("p%d", i), Branch: "feat", Event: "pull_request",
			Status: "success", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorTestEvidence(t, e, f.ID, repo, tid, fmt.Sprintf("p%d", i), "internal/core", "TestHealthy", "pass", end)
	}
	for i := int64(3); i <= 4; i++ {
		end := now.Add(-time.Duration(6-i) * time.Hour)
		tid := 100 + i
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: "go-race",
			SHA: fmt.Sprintf("f%d", i), Branch: "feat", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		if latestPassRows && i == 4 {
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, fmt.Sprintf("f%d", i), "internal/core", "TestHealthy", "pass", end)
		}
	}
	// Job 2 (OnePR #77): 4 passing runs with stored pass rows + 2 failing runs
	// on PR #77 where earlier failing task 205 HAS a stored fail row (TestOld)
	// but latest failing task 206 has NO stored rows and a log naming TestOnePRLog
	// (3571.1: must fall back to 206's log, not return stale TestOld).
	for i := int64(1); i <= 4; i++ {
		end := now.Add(-time.Duration(8-i) * time.Hour)
		tid := 200 + i
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: "go-unit",
			SHA: fmt.Sprintf("up%d", i), Branch: "feat", Event: "pull_request",
			Status: "success", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorTestEvidence(t, e, f.ID, repo, tid, fmt.Sprintf("up%d", i), "internal/core", "TestHealthy", "pass", end)
	}
	for i := int64(5); i <= 6; i++ {
		end := now.Add(-time.Duration(8-i) * time.Hour)
		tid := 200 + i
		tasks = append(tasks, ActionTask{
			ID: tid, RunNumber: tid, WorkflowID: wf, Name: "go-unit",
			SHA: "pr77sha", Branch: "pr77", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		if i == 5 {
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, "pr77sha", "internal/core", "TestOld", "fail", end)
		}
		if latestPassRows && i == 6 {
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, "pr77sha", "internal/core", "TestHealthy", "pass", end)
		}
	}

	logs := &doctorLogForge{
		jobs: map[int64][]ActionJob{
			104: {{ID: 904, Name: "go-race", TaskID: 104}},
			206: {{ID: 906, Name: "go-unit", TaskID: 206}},
		},
		logs: map[int64]string{
			904: "--- FAIL: TestFromLog (0.01s)\n",
			906: "--- FAIL: TestOnePRLog (0.01s)\n",
		},
	}
	e.s.Forges = &doctorTestForge{doctorLogForge: logs}
	installDoctorSnapshot(e, p, f, repo, tasks)

	d, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if logs.reads != 2 {
		t.Errorf("log reads = %d, want 2 (fallback for both unrecorded failing tasks)", logs.reads)
	}
	seenRace, seenUnit := false, false
	for _, j := range d.Jobs {
		switch j.Name {
		case "go-race":
			seenRace = true
			if !slices.Equal(j.Tests, []string{"TestFromLog"}) {
				t.Errorf("go-race Tests = %q, want [TestFromLog]", j.Tests)
			}
		case "go-unit":
			seenUnit = true
			if j.OnePR != 77 || !slices.Equal(j.Tests, []string{"TestOnePRLog"}) {
				t.Errorf("go-unit OnePR=%d Tests=%q, want OnePR=77 [TestOnePRLog]", j.OnePR, j.Tests)
			}
		}
	}
	if !seenRace || !seenUnit {
		t.Fatalf("expected go-race (%v) and go-unit (%v) in %+v", seenRace, seenUnit, d.Jobs)
	}
}

type forgeRecordingLogReader struct {
	ForgeClient
	jobs     map[int64]map[int64][]ActionJob // forgeID -> runNumber -> jobs
	logs     map[int64]map[int64]string      // forgeID -> jobID -> log
	readFrom []int64
}

func (f *forgeRecordingLogReader) ActionRunNumber(_ context.Context, fg *Forge, _ string, n int64) (*ActionRun, error) {
	if f.jobs[fg.ID] == nil || len(f.jobs[fg.ID][n]) == 0 {
		return nil, ErrNotFound
	}
	return &ActionRun{ID: n, Index: n}, nil
}

func (f *forgeRecordingLogReader) ActionJobs(_ context.Context, fg *Forge, _ string, runID int64) ([]ActionJob, error) {
	return f.jobs[fg.ID][runID], nil
}

func (f *forgeRecordingLogReader) ActionJobLog(_ context.Context, fg *Forge, _ string, jobID int64) (string, error) {
	f.readFrom = append(f.readFrom, fg.ID)
	return f.logs[fg.ID][jobID], nil
}

// 3547.2, 3547.3: when two forges share a repo and job name, stored-evidence
// ranking is independent of snapshot repo order, and the raw log fallback
// always reads from lf.forge (the forge owning the failing run/task).
func TestCIDoctorMultiForgeOrderAndLogFallbackForgeMatch(t *testing.T) {
	e, p, f1 := setupDoctorEvidenceEnv(t)
	f2, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{
		Kind: ptr("forgejo"), Name: ptr("Forge2"), BaseURL: ptr("https://git2.example"), Token: ptr("tok2"),
	})
	if err != nil {
		t.Fatal(err)
	}
	f2, err = e.s.forgeByID(e.ctx, f2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`,
		p.ID, f2.ID); err != nil {
		t.Fatal(err)
	}
	now := e.clockNow()
	const repo, wf = "acme/app", "ci.yml"

	// Part A (3547.2): Forge 1 has 4 fails of TestA; Forge 2 has 4 fails of TestB
	// in job "go-race". Both snapshot orders [f1, f2] and [f2, f1] must yield
	// the exact same Tests [TestA, TestB].
	var f1Tasks, f2Tasks []ActionTask
	for i := int64(1); i <= 4; i++ {
		end := now.Add(-time.Duration(6-i) * time.Hour)
		f1Tasks = append(f1Tasks, ActionTask{
			ID: 100 + i, RunNumber: 100 + i, WorkflowID: wf, Name: "go-race",
			SHA: fmt.Sprintf("a%d", i), Branch: "feat", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorTestEvidence(t, e, f1.ID, repo, 100+i, fmt.Sprintf("a%d", i), "internal/core", "TestA", "fail", end)
		f2Tasks = append(f2Tasks, ActionTask{
			ID: 200 + i, RunNumber: 200 + i, WorkflowID: wf, Name: "go-race",
			SHA: fmt.Sprintf("b%d", i), Branch: "feat", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorTestEvidence(t, e, f2.ID, repo, 200+i, fmt.Sprintf("b%d", i), "internal/core", "TestB", "fail", end)
	}

	// Part B (3547.3): For job "e2e" (no stored evidence), Forge 1 has 2 failing
	// runs (latest run 302, task 302) and Forge 2 has 2 passing runs only.
	// Even when Forge 2 is visited last, log fallback MUST read from Forge 1.
	for i := int64(1); i <= 2; i++ {
		end := now.Add(-time.Duration(4-i) * time.Hour)
		f1Tasks = append(f1Tasks, ActionTask{
			ID: 300 + i, RunNumber: 300 + i, WorkflowID: wf, Name: "e2e",
			SHA: fmt.Sprintf("e1-%d", i), Branch: "feat", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		f2Tasks = append(f2Tasks, ActionTask{
			ID: 400 + i, RunNumber: 400 + i, WorkflowID: wf, Name: "e2e",
			SHA: fmt.Sprintf("e2-%d", i), Branch: "feat", Event: "pull_request",
			Status: "success", Started: end.Add(-5 * time.Minute), Updated: end,
		})
	}

	makeRepo := func(fg *Forge, ts []ActionTask) *ciRepoData {
		runs := map[int64]ActionRun{}
		for _, tk := range ts {
			runs[tk.RunNumber] = ActionRun{
				ID: tk.RunNumber, Index: tk.RunNumber, WorkflowID: tk.WorkflowID,
				PrettyRef: tk.Branch, Event: tk.Event, Status: tk.Status,
				CommitSHA: tk.SHA, Created: tk.Started.Add(-time.Minute),
			}
		}
		return &ciRepoData{
			ref:  ciRepoRef{forge: fg, repo: repo, projects: []ciProject{{id: p.ID, key: p.Key}}},
			hist: &ciHistory{at: now, tasks: ts, runs: runs},
		}
	}

	for _, order := range [][2]*ciRepoData{
		{makeRepo(f1, f1Tasks), makeRepo(f2, f2Tasks)},
		{makeRepo(f2, f2Tasks), makeRepo(f1, f1Tasks)},
	} {
		rec := &forgeRecordingLogReader{
			jobs: map[int64]map[int64][]ActionJob{
				f1.ID: {302: {{ID: 801, Name: "e2e", TaskID: 302}}},
			},
			logs: map[int64]map[int64]string{
				f1.ID: {801: "== 01-login.mjs\nFAIL login form\nFAILED: 01-login.mjs\n-- 01-login.mjs took 5s\n"},
			},
		}
		e.s.Forges = rec
		e.s.ciBoard.mu.Lock()
		e.s.ciBoard.tests = nil
		e.s.ciBoard.snap = &ciSnapshot{
			at:      now,
			repos:   []*ciRepoData{order[0], order[1]},
			runners: map[int64]ciRunners{},
			prs:     map[string]CIPRRef{},
		}
		e.s.ciBoard.at = now
		e.s.ciBoard.mu.Unlock()

		d, err := e.s.CIDoctor(e.ctx, e.admin)
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range d.Jobs {
			switch j.Name {
			case "go-race":
				if !slices.Equal(j.Tests, []string{"TestA", "TestB"}) {
					t.Errorf("go-race Tests = %q, want [TestA TestB] regardless of snapshot order", j.Tests)
				}
			case "e2e":
				if !slices.Equal(j.Tests, []string{"01-login.mjs: login form"}) {
					t.Errorf("e2e Tests = %q, want [01-login.mjs: login form]", j.Tests)
				}
			}
		}
		if !slices.Equal(rec.readFrom, []int64{f1.ID}) {
			t.Errorf("log reads went to forges %v, want [%d]", rec.readFrom, f1.ID)
		}
	}
}

// 3529.8: mentionsTestName respects Unicode Go identifier boundaries.
func TestMentionsTestNameBoundaries(t *testing.T) {
	cases := []struct {
		text, name string
		want       bool
	}{
		{"Flaky in CI: TestFoo", "TestFoo", true},
		{"Seeing `TestFoo` fail", "TestFoo", true},
		{"TestFoo/subtest failed", "TestFoo", true},
		{"TestFooBar failed", "TestFoo", false},
		{"MyTestFoo failed", "TestFoo", false},
		{"TestFoo_2 failed", "TestFoo", false},
		{"ÉTestFoo failed", "TestFoo", false},
		{"TestFooÉ failed", "TestFoo", false},
		{"«TestFoo» failed", "TestFoo", true},
		{"", "TestFoo", false},
		{"TestFoo", "", false},
	}
	for _, c := range cases {
		if got := mentionsTestName(c.text, c.name); got != c.want {
			t.Errorf("mentionsTestName(%q, %q) = %v, want %v", c.text, c.name, got, c.want)
		}
	}
}

// Verify cancel-unreliable jobs whose own failures all belong to OnePR keep
// PR-scoped test names on job_fails_with_pr without attributing PR failures
// to unreliable_job (or dropping them at < 3).
func TestCIDoctorOnePRAndCancelUnreliable(t *testing.T) {
	e, p, f := setupDoctorEvidenceEnv(t)
	now := e.clockNow()
	const repo, wf = "acme/app", "ci.yml"

	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO pull_requests(forge_id, repo, number, url, title, state, base_ref, head_ref, head_sha, author, created_at, updated_at)
		VALUES (?, ?, 88, 'https://git.example/acme/app/pulls/88', 'PR 88', 'open', 'main', 'pr88', 'pr88sha', 'alice', ?, ?)`,
		f.ID, repo, now.Add(-2*time.Hour).UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	var tasks []ActionTask
	// Job A: 10 runs = 3 passes + 2 PR #88 failures + 5 unexplained cancels -> OnePR=88 && Unreliable=true.
	// Job B: 10 runs = 2 passes + 3 PR #88 failures + 5 unexplained cancels -> OnePR=88 && Unreliable=true.
	addJob := func(name string, passes, fails int64, baseID int64) {
		var idx int64
		for i := int64(1); i <= passes; i++ {
			idx++
			end := now.Add(-time.Duration(12-idx) * time.Hour)
			tid := baseID + idx
			tasks = append(tasks, ActionTask{
				ID: tid, RunNumber: tid, WorkflowID: wf, Name: name,
				SHA: fmt.Sprintf("%s-p%d", name, i), Branch: "feat", Event: "pull_request",
				Status: "success", Started: end.Add(-5 * time.Minute), Updated: end,
			})
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, fmt.Sprintf("%s-p%d", name, i), "internal/core", "TestHealthy", "pass", end)
		}
		for i := int64(1); i <= fails; i++ {
			idx++
			end := now.Add(-time.Duration(12-idx) * time.Hour)
			tid := baseID + idx
			tasks = append(tasks, ActionTask{
				ID: tid, RunNumber: tid, WorkflowID: wf, Name: name,
				SHA: "pr88sha", Branch: "pr88", Event: "pull_request",
				Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
			})
			seedDoctorTestEvidence(t, e, f.ID, repo, tid, "pr88sha", "internal/core", "TestPR88", "fail", end)
		}
		for i := int64(1); i <= 5; i++ {
			idx++
			end := now.Add(-time.Duration(12-idx) * time.Hour)
			tid := baseID + idx
			tasks = append(tasks, ActionTask{
				ID: tid, RunNumber: tid, WorkflowID: wf, Name: name,
				SHA: fmt.Sprintf("%s-c%d", name, i), Branch: "feat", Event: "pull_request",
				Status: "cancelled", Started: end.Add(-5 * time.Minute), Updated: end,
			})
		}
	}
	addJob("job-two-fails", 3, 2, 100)
	addJob("job-three-fails", 2, 3, 200)

	installDoctorSnapshot(e, p, f, repo, tasks)
	d, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"job-two-fails", "job-three-fails"} {
		ji := slices.IndexFunc(d.Jobs, func(j CIDoctorJob) bool { return j.Name == name })
		if ji < 0 {
			t.Fatalf("missing job %s in %+v", name, d.Jobs)
		}
		j := d.Jobs[ji]
		if j.OnePR != 88 || !j.Unreliable {
			t.Fatalf("%s = %+v, want OnePR=88 and Unreliable=true", name, j)
		}
		if !slices.Equal(j.Tests, []string{"TestPR88"}) {
			t.Errorf("%s Tests = %q, want [TestPR88]", name, j.Tests)
		}
		if len(j.RepeatTests) != 0 || j.Project != "" {
			t.Errorf("%s RepeatTests=%+v Project=%q, want empty for OnePR job", name, j.RepeatTests, j.Project)
		}
		prIdx := slices.IndexFunc(d.Findings, func(f CIFinding) bool { return f.Kind == "job_fails_with_pr" && strings.Contains(f.Title, name) })
		if prIdx < 0 || !strings.Contains(d.Findings[prIdx].Title, ": TestPR88") {
			t.Errorf("%s job_fails_with_pr missing TestPR88: %+v", name, d.Findings)
		}
		unIdx := slices.IndexFunc(d.Findings, func(f CIFinding) bool { return f.Kind == "unreliable_job" && strings.Contains(f.Title, name) })
		if unIdx < 0 {
			t.Fatalf("%s has no unreliable_job finding: %+v", name, d.Findings)
		}
		if strings.Contains(d.Findings[unIdx].Title, "TestPR88") || strings.Contains(d.Findings[unIdx].Detail, "Repeat failures") {
			t.Errorf("%s unreliable_job should not blame PR #88 test: %+v", name, d.Findings[unIdx])
		}
	}
}

// Verify agent actors (HidesDrafts == true) never receive open-issue hints
// pointing to draft issues, while admins see them.
func TestCIDoctorOpenIssueHidesDraftsFromAgents(t *testing.T) {
	e, p, _ := setupDoctorEvidenceEnv(t)
	draftIssue, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{
		Project: p.Key, Type: "bug", Title: "Flaky in CI: TestDraftSecret", Draft: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	agentActor := &Actor{User: e.admin.User, AgentEnv: "claude"}
	if !agentActor.HidesDrafts() {
		t.Fatal("expected agentActor.HidesDrafts() == true")
	}
	if got, ok := e.s.doctorTestOpenIssue(e.ctx, agentActor, p.ID, "TestDraftSecret"); !ok || got != "" {
		t.Errorf("agent saw draft issue = (%q, %v), want (\"\", true)", got, ok)
	}
	if got, ok := e.s.doctorTestOpenIssue(e.ctx, e.admin, p.ID, "TestDraftSecret"); !ok || got != draftIssue.Key {
		t.Errorf("admin lookup = (%q, %v), want (%q, true)", got, ok, draftIssue.Key)
	}
}

// WP-2256: verify the new stored-evidence and open-issue SQL queries use
// indexes without full-scanning ci_test_runs or issues, both before and after
// ANALYZE.
func TestCIDoctorStoredEvidenceQueryPlans(t *testing.T) {
	e, p, f := setupDoctorEvidenceEnv(t)
	now := e.clockNow()

	cases := []struct {
		name      string
		query     string
		args      []any
		wantIndex []string
		forbid    []string
	}{
		{
			name:      "ciTestsEvidenceTasksSQL",
			query:     ciTestsEvidenceTasksSQL,
			args:      []any{f.ID, "acme/app", now.Add(-ciHistoryWindow).UnixMilli()},
			wantIndex: []string{"ci_test_runs_test_at"},
			forbid:    []string{"SCAN r", "SCAN ci_test_runs"},
		},
		{
			name:      "ciTestsFailedTasksSQL",
			query:     ciTestsFailedTasksSQL,
			args:      []any{now.Add(-ciHistoryWindow).UnixMilli(), f.ID, "acme/app"},
			wantIndex: []string{"ci_test_runs_fail_at"},
			forbid:    []string{"SCAN r", "SCAN ci_test_runs"},
		},
		{
			name:      "doctorTestOpenIssueSQL",
			query:     doctorTestOpenIssueSQL,
			args:      []any{p.ID, p.ID, 0, "TestFoo", "TestFoo", "TestFoo"},
			wantIndex: []string{"issues_project_status"},
			forbid:    []string{"SCAN i", "SCAN issues"},
		},
	}
	checkAll := func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rows, err := e.s.db.R.QueryContext(e.ctx, "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
				if err != nil {
					t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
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
				plan := strings.Join(lines, "\n")
				for _, idx := range tc.wantIndex {
					if !strings.Contains(plan, idx) {
						t.Errorf("plan missing index %q:\n%s", idx, plan)
					}
				}
				for _, bad := range tc.forbid {
					if strings.Contains(plan, bad) {
						t.Errorf("plan contains forbidden %q:\n%s", bad, plan)
					}
				}
			})
		}
	}

	t.Run("without_analyze", checkAll)

	for i := int64(1); i <= 40; i++ {
		outcome := "pass"
		if i%5 == 0 {
			outcome = "fail"
		}
		seedDoctorTestEvidence(t, e, f.ID, "acme/app", i, fmt.Sprintf("s%d", i), "internal/core", fmt.Sprintf("TestN%d", i%5), outcome, now.Add(-time.Duration(i)*time.Minute))
	}
	for i := range 20 {
		if _, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Type: "task", Title: fmt.Sprintf("Task %d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	t.Run("with_analyze", checkAll)
}

// 3699.2: an unreliable job's repeat-failing tests count only its own failing
// runs, the runs its Failure counts. Cancelled runs and passing runs (a test
// rerun that passed) can store failing rows, but they aren't failing runs; a
// failure the forge no longer lists, kept in ci_jobs, still is.
func TestCIDoctorRepeatTestsCountOnlyOwnFailures(t *testing.T) {
	e, p, f := setupDoctorEvidenceEnv(t)
	now := e.clockNow()
	const repo, wf, job = "acme/app", "ci.yml", "go-race"

	var tasks []ActionTask
	add := func(id int64, status string, ago time.Duration) (int64, string, time.Time) {
		end := now.Add(-ago)
		sha := fmt.Sprintf("s%d", id)
		tasks = append(tasks, ActionTask{
			ID: id, RunNumber: id, WorkflowID: wf, Name: job,
			SHA: sha, Branch: "feat", Event: "pull_request",
			Status: status, Started: end.Add(-5 * time.Minute), Updated: end,
		})
		return id, sha, end
	}
	for i := int64(1); i <= 3; i++ {
		id, sha, end := add(100+i, "success", time.Duration(20-i)*time.Hour)
		seedDoctorTestEvidence(t, e, f.ID, repo, id, sha, "internal/core", "TestHealthy", "pass", end)
	}
	// Passing runs whose rerun of a failed test passed.
	for i := int64(1); i <= 3; i++ {
		id, sha, end := add(200+i, "success", time.Duration(16-i)*time.Hour)
		seedDoctorTestEvidence(t, e, f.ID, repo, id, sha, "internal/core", "TestRerunPassed", "fail", end)
	}
	// Cancelled runs that stored a failing test before they were stopped.
	for i := int64(1); i <= 3; i++ {
		id, sha, end := add(300+i, "cancelled", time.Duration(12-i)*time.Hour)
		seedDoctorTestEvidence(t, e, f.ID, repo, id, sha, "internal/core", "TestCancelledOnly", "fail", end)
	}
	// Own failures: two the forge lists, one only kept in ci_jobs.
	for i := int64(1); i <= 2; i++ {
		id, sha, end := add(400+i, "failure", time.Duration(8-i)*time.Hour)
		seedDoctorTestEvidence(t, e, f.ID, repo, id, sha, "internal/core", "TestOwnFlake", "fail", end)
	}
	installDoctorSnapshot(e, p, f, repo, tasks)
	keptEnd := now.Add(-18 * time.Hour)
	seedDoctorJobRow(t, e, f.ID, repo, 500, 500, wf, job, "failure", keptEnd)
	seedDoctorTestEvidence(t, e, f.ID, repo, 500, "sha500", "internal/core", "TestOwnFlake", "fail", keptEnd)
	e.s.ciBoard.mu.Lock()
	e.s.ciBoard.snap.repos[0].hist.kept = []ciKeptJob{{ActionTask: ActionTask{
		ID: 500, RunNumber: 500, WorkflowID: wf, Name: job, SHA: "sha500", Branch: "feat", Event: "pull_request",
		Status: "failure", Started: keptEnd.Add(-5 * time.Minute), Created: keptEnd.Add(-5 * time.Minute), Updated: keptEnd,
	}}}
	e.s.ciBoard.mu.Unlock()
	e.s.Forges = &doctorTestForge{doctorLogForge: &doctorLogForge{}}

	d, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	ji := slices.IndexFunc(d.Jobs, func(j CIDoctorJob) bool { return j.Name == job })
	if ji < 0 {
		t.Fatalf("no %s job in %+v", job, d.Jobs)
	}
	j := d.Jobs[ji]
	if !j.Unreliable || j.Failure != 3 {
		t.Fatalf("%s = %+v, want unreliable with 3 failures", job, j)
	}
	if !slices.Equal(j.Tests, []string{"TestOwnFlake"}) {
		t.Errorf("Tests = %q, want [TestOwnFlake]: cancelled and passing runs aren't failing runs", j.Tests)
	}
	if len(j.RepeatTests) != 1 || j.RepeatTests[0].Fails != 3 {
		t.Errorf("RepeatTests = %+v, want TestOwnFlake with 3 failing runs", j.RepeatTests)
	}
}

// 3699.1: a job whose repo has the same name on two forges takes stored
// evidence only from the forges the viewer can see: doctorJobs builds a job's
// forges from the visible repos alone.
func TestCIDoctorEvidenceOnlyFromVisibleForges(t *testing.T) {
	e, pa, f1 := setupDoctorEvidenceEnv(t)
	pb := e.project(e.admin, "Hidden", "kanban")
	f2, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{
		Kind: ptr("forgejo"), Name: ptr("Forge2"), BaseURL: ptr("https://git2.example"), Token: ptr("tok2"),
	})
	if err != nil {
		t.Fatal(err)
	}
	f2, err = e.s.forgeByID(e.ctx, f2.ID)
	if err != nil {
		t.Fatal(err)
	}
	const repo, wf = "acme/app", "ci.yml"
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, 0)`,
		pb.ID, f2.ID, repo); err != nil {
		t.Fatal(err)
	}
	viewer := e.user("vera", false)
	if err := e.s.SetMember(e.ctx, e.admin, pa.Key, "vera", "viewer"); err != nil {
		t.Fatal(err)
	}
	now := e.clockNow()
	var f1Tasks, f2Tasks []ActionTask
	for i := int64(1); i <= 4; i++ {
		end := now.Add(-time.Duration(6-i) * time.Hour)
		f1Tasks = append(f1Tasks, ActionTask{
			ID: 100 + i, RunNumber: 100 + i, WorkflowID: wf, Name: "go-race",
			SHA: fmt.Sprintf("a%d", i), Branch: "feat", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorTestEvidence(t, e, f1.ID, repo, 100+i, fmt.Sprintf("a%d", i), "internal/core", "TestVisible", "fail", end)
		f2Tasks = append(f2Tasks, ActionTask{
			ID: 200 + i, RunNumber: 200 + i, WorkflowID: wf, Name: "go-race",
			SHA: fmt.Sprintf("b%d", i), Branch: "feat", Event: "pull_request",
			Status: "failure", Started: end.Add(-5 * time.Minute), Updated: end,
		})
		seedDoctorTestEvidence(t, e, f2.ID, repo, 200+i, fmt.Sprintf("b%d", i), "internal/core", "TestHiddenForge", "fail", end)
	}
	makeRepo := func(fg *Forge, p *Project, ts []ActionTask) *ciRepoData {
		runs := map[int64]ActionRun{}
		for _, tk := range ts {
			runs[tk.RunNumber] = ActionRun{
				ID: tk.RunNumber, Index: tk.RunNumber, WorkflowID: tk.WorkflowID,
				PrettyRef: tk.Branch, Event: tk.Event, Status: tk.Status,
				CommitSHA: tk.SHA, Created: tk.Started.Add(-time.Minute),
			}
		}
		return &ciRepoData{
			ref:  ciRepoRef{forge: fg, repo: repo, projects: []ciProject{{id: p.ID, key: p.Key}}},
			hist: &ciHistory{at: now, tasks: ts, runs: runs},
		}
	}
	e.s.Forges = &doctorTestForge{doctorLogForge: &doctorLogForge{}}
	e.s.ciBoard.mu.Lock()
	e.s.ciBoard.snap = &ciSnapshot{
		at:      now,
		repos:   []*ciRepoData{makeRepo(f1, pa, f1Tasks), makeRepo(f2, pb, f2Tasks)},
		runners: map[int64]ciRunners{},
		prs:     map[string]CIPRRef{},
	}
	e.s.ciBoard.at = now
	e.s.ciBoard.mu.Unlock()

	for _, tc := range []struct {
		who   string
		actor *Actor
		want  []string
	}{
		{"viewer of the first forge's project", viewer, []string{"TestVisible"}},
		{"admin", e.admin, []string{"TestHiddenForge", "TestVisible"}},
	} {
		d, err := e.s.CIDoctor(e.ctx, tc.actor)
		if err != nil {
			t.Fatal(err)
		}
		ji := slices.IndexFunc(d.Jobs, func(j CIDoctorJob) bool { return j.Name == "go-race" })
		if ji < 0 {
			t.Fatalf("%s: no go-race job in %+v", tc.who, d.Jobs)
		}
		if got := d.Jobs[ji].Tests; !slices.Equal(got, tc.want) {
			t.Errorf("%s: Tests = %q, want %q", tc.who, got, tc.want)
		}
		for _, fnd := range d.Findings {
			if tc.actor == viewer && strings.Contains(fnd.Title+fnd.Detail, "TestHiddenForge") {
				t.Errorf("%s: finding names the hidden forge's test: %+v", tc.who, fnd)
			}
		}
	}
}
