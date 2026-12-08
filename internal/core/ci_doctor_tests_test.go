package core

import (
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

	// Verify closed issue and prefix-only identifier do not match.
	if got := e.s.doctorTestOpenIssue(e.ctx, e.admin, ownProj.ID, "TestClosedOnly"); got != "" {
		t.Errorf("closed issue matched: %q", got)
	}
	if got := e.s.doctorTestOpenIssue(e.ctx, e.admin, ownProj.ID, "TestPrefix"); got != "" {
		t.Errorf("prefix-only identifier matched: %q", got)
	}
	// Verify non-member actor sees no issues from ownProj.
	outsider := e.user("outsider", false)
	if got := e.s.doctorTestOpenIssue(e.ctx, outsider, ownProj.ID, "TestTrackedTitle"); got != "" {
		t.Errorf("unauthorized actor saw issue %q", got)
	}
}

// WP-2256: verify the new stored-evidence and open-issue SQL queries use
// indexes without full-scanning ci_test_runs or issues.
func TestCIDoctorStoredEvidenceQueryPlans(t *testing.T) {
	e, p, f := setupDoctorEvidenceEnv(t)
	now := e.clockNow()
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
			args:      []any{p.ID, p.ID, "TestFoo", "TestFoo", "TestFoo"},
			wantIndex: []string{"issues_project_status"},
			forbid:    []string{"SCAN i", "SCAN issues"},
		},
	}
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
