package core

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/redact"
	"git.jmann.me/claude/waypoint/internal/testevidence"
)

func mainRedIssues(t *testing.T, se *shipEnv) []*IssueDetail {
	t.Helper()
	rows, err := se.s.db.R.QueryContext(se.ctx, `SELECT p.key || '-' || i.number
		FROM issues i JOIN projects p ON p.id = i.project_id
		WHERE i.title LIKE 'Fix broken % CI on %'
		ORDER BY i.id`)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	rows.Close()
	out := make([]*IssueDetail, 0, len(keys))
	for _, k := range keys {
		d, err := se.s.GetIssue(se.ctx, se.admin, k)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func hasIssueLabel(d *IssueDetail, want string) bool {
	return slices.ContainsFunc(d.Labels, func(l Label) bool { return strings.EqualFold(l.Name, want) })
}

func issueComments(t *testing.T, se *shipEnv, key string) []Comment {
	t.Helper()
	cs, err := se.s.ListComments(se.ctx, se.admin, key)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// TestMainRecoveryCancelledBoundedRerunAndTask verifies that a cancelled
// default-branch push run (including one older than 24h, like a quiet repo's
// 90h-old cancelled run) gets a bounded idempotent rerun, escalates to a
// deduplicated #ci-urgent bug task if it remains red after retries, stops
// re-reading jobs once settled, and auto-resolves once a later main push goes
// green (WP-2954).
func TestMainRecoveryCancelledBoundedRerunAndTask(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	// 90h-old cancelled push run on main (pure cancellation: no step failed).
	cancelledAt := se.clockNow().Add(-90 * time.Hour)
	af.add(18, "main", "1111111", "cancelled", "runner received task 99\nJob cancelled before tests ran\n", cancelledAt)

	sweep := func(advance time.Duration) {
		t.Helper()
		se.s.Wait()
		se.setClock(se.clockNow().Add(advance))
		se.s.RecordCIHistory(se.ctx)
		se.s.Wait()
	}

	// Pass 1: triggers first bounded rerun; no urgent task yet.
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); !slices.Equal(got, []int64{118}) {
		t.Fatalf("pass 1 reruns = %v, want [118]", got)
	}
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("pass 1 filed %d issues before rerun settled", len(got))
	}

	// While still running, another pass does nothing.
	sweep(10 * time.Minute)
	if got := af.rerun(); len(got) != 1 {
		t.Fatalf("while running reruns = %v, want 1", got)
	}

	// First rerun ends cancelled -> pass 2 triggers second bounded rerun.
	af.end(18, "cancelled")
	sweep(10 * time.Minute)
	if got := af.rerun(); !slices.Equal(got, []int64{118, 118}) {
		t.Fatalf("pass 2 reruns = %v, want [118 118]", got)
	}
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("pass 2 filed %d issues while retries remained", len(got))
	}

	// Second rerun also ends cancelled -> retry cap exhausted: no 3rd rerun,
	// and a #ci-urgent bug task is filed in the owning project.
	af.end(18, "cancelled")
	sweep(10 * time.Minute)
	if got := af.rerun(); len(got) != 2 {
		t.Fatalf("pass 3 exceeded rerun cap: reruns = %v", got)
	}
	issues := mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("pass 3 filed %d issues, want 1", len(issues))
	}
	iss := issues[0]
	if iss.Type != "bug" || iss.Priority != 4 {
		t.Errorf("issue type=%q priority=%d, want bug priority 4 (urgent)", iss.Type, iss.Priority)
	}
	if !hasIssueLabel(iss, CIUrgentLabel) {
		t.Errorf("issue labels = %+v, want %q", iss.Labels, CIUrgentLabel)
	}
	if !strings.Contains(iss.Description, "#18") || !strings.Contains(iss.Description, "validate") {
		t.Errorf("issue description missing run/job details:\n%s", iss.Description)
	}

	// Subsequent pass on the same settled SHA does not rerun, file duplicates,
	// add duplicate comments, or re-read ActionJobs.
	readsBefore := af.jobReads
	commentsBefore := len(issueComments(t, se, iss.Key))
	sweep(ciIdleReread)
	if got := af.rerun(); len(got) != 2 {
		t.Fatalf("settled pass reran: %v", got)
	}
	if af.jobReads != readsBefore {
		t.Errorf("settled pass re-read ActionJobs: %d -> %d", readsBefore, af.jobReads)
	}
	issues = mainRedIssues(t, se)
	if len(issues) != 1 || len(issueComments(t, se, issues[0].Key)) != commentsBefore {
		t.Fatalf("settled pass created duplicate issue or comment: %d issues, %d comments", len(issues), len(issueComments(t, se, issues[0].Key)))
	}

	// Subsequent main push goes green -> auto-resolves the open #ci-urgent task.
	af.add(19, "main", "2222222", "success", "all green\n", se.clockNow())
	se.s.noteCIActive(se.f.ID, "me/app")
	sweep(10 * time.Minute)
	issues = mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("after green push: %d issues, want 1", len(issues))
	}
	resolved := issues[0]
	if resolved.Status.Category != "done" {
		t.Errorf("resolved status category = %q, want done", resolved.Status.Category)
	}
	if hasIssueLabel(resolved, CIUrgentLabel) {
		t.Errorf("resolved issue still has %q label", CIUrgentLabel)
	}
	comments := issueComments(t, se, resolved.Key)
	if len(comments) == 0 || !strings.Contains(comments[len(comments)-1].Body, "#19") {
		t.Errorf("resolved issue missing recovery comment mentioning #19: %+v", comments)
	}
}

// TestMainRecoveryKnownFlakyTestRerunAndRecovery verifies that a main push run
// failing solely on a known flaky test (either from ci_test_runs evidence or
// from an open #flaky tracking issue) triggers a bounded rerun, avoids filing
// an urgent task when the rerun passes, and escalates to a #ci-urgent bug task
// if the failure persists past the retry cap (WP-2954).
func TestMainRecoveryKnownFlakyTestRerunAndRecovery(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	// Seed stored test evidence showing TestConcurrentNormalTaskSubmissionsSucceed
	// both passed and failed on the same commit in the last 30 days.
	nowMS := se.clockNow().UnixMilli()
	res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_tests(forge_id, repo, package, name) VALUES (?, 'me/app', 'internal/queue', 'TestConcurrentNormalTaskSubmissionsSucceed')`, se.f.ID)
	if err != nil {
		t.Fatal(err)
	}
	testID, _ := res.LastInsertId()
	for _, row := range []struct {
		taskID  int64
		outcome string
	}{
		{5001, "fail"},
		{5002, "pass"},
	} {
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_test_runs(test_id, task_id, sha, ref, event, tier, on_default, outcome, ms, at)
			VALUES (?, ?, '0000001', 'main', 'push', '', 1, ?, 120, ?)`, testID, row.taskID, row.outcome, nowMS-3600_000); err != nil {
			t.Fatal(err)
		}
	}

	sweep := func(advance time.Duration) {
		t.Helper()
		se.s.Wait()
		se.setClock(se.clockNow().Add(advance))
		se.s.RecordCIHistory(se.ctx)
		se.s.Wait()
	}

	// Main push fails go-race on the known flaky test (and skips deploy).
	flakyLog := "=== RUN   TestConcurrentNormalTaskSubmissionsSucceed\n    queue_test.go:88: timed out\n--- FAIL: TestConcurrentNormalTaskSubmissionsSucceed (2.01s)\nFAIL\tinternal/queue\t2.05s\n🏁  Job failed\n"
	af.add(21, "main", "aaaa111", "failure", "", se.clockNow().Add(-10*time.Minute))
	af.mu.Lock()
	af.jobs[121] = []ActionJob{
		{ID: 2101, RunID: 121, Name: "go-race", Status: "failure"},
		{ID: 2102, RunID: 121, Name: "deploy", Status: "skipped"},
	}
	af.logs[2101] = flakyLog
	af.mu.Unlock()

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); !slices.Equal(got, []int64{121}) {
		t.Fatalf("known flake from evidence: reruns = %v, want [121]", got)
	}
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("known flake filed %d issues before rerun settled", len(got))
	}

	// Rerun succeeds -> no urgent task filed.
	af.end(21, "success")
	af.mu.Lock()
	af.jobs[121][1].Status = "success"
	af.mu.Unlock()
	sweep(10 * time.Minute)
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("passing flake rerun filed %d issues", len(got))
	}

	// Second source: open #flaky issue in the owning project (no ci_test_runs).
	if _, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{
		Project: se.p.Key,
		Type:    "bug",
		Labels:  []string{"flaky"},
		Title:   "Flaky in CI: TestKnownProjectFlake",
	}); err != nil {
		t.Fatal(err)
	}
	projectFlakeLog := "--- FAIL: TestKnownProjectFlake (0.50s)\n    flaky_test.go:19: race\nFAIL\tapp\t0.51s\n🏁  Job failed\n"
	af.add(22, "main", "bbbb222", "failure", projectFlakeLog, se.clockNow().Add(-5*time.Minute))
	se.s.noteCIActive(se.f.ID, "me/app")
	sweep(10 * time.Minute)
	if got := af.rerun(); !slices.Equal(got, []int64{121, 122}) {
		t.Fatalf("known flake from #flaky issue: reruns = %v, want [121 122]", got)
	}

	// If it stays red past the retry cap (2 reruns), file a #ci-urgent bug task.
	af.end(22, "failure")
	sweep(10 * time.Minute)
	if got := af.rerun(); !slices.Equal(got, []int64{121, 122, 122}) {
		t.Fatalf("second flake rerun: reruns = %v, want [121 122 122]", got)
	}
	af.end(22, "failure")
	sweep(10 * time.Minute)
	if got := af.rerun(); len(got) != 3 {
		t.Fatalf("exceeded flake rerun cap: reruns = %v", got)
	}
	issues := mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("persistent flake filed %d issues, want 1", len(issues))
	}
	if !hasIssueLabel(issues[0], CIUrgentLabel) || !strings.Contains(issues[0].Description, "TestKnownProjectFlake") {
		t.Errorf("persistent flake issue missing label or test name: labels=%+v desc=\n%s", issues[0].Labels, issues[0].Description)
	}
}

// TestMainRecoveryDeterministicAndDeployFailureFilesUrgentTask verifies that
// deploy/release failures, deterministic test failures, mixed flaky+unknown
// failures, and fail-fast cancelled runs with a real step failure are NOT
// rerun, immediately file/update a single deduplicated #ci-urgent bug task
// with failing job log excerpts, and auto-resolve when main goes green (WP-2954).
func TestMainRecoveryDeterministicAndDeployFailureFilesUrgentTask(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	sweep := func(advance time.Duration) {
		t.Helper()
		se.s.Wait()
		se.setClock(se.clockNow().Add(advance))
		se.s.RecordCIHistory(se.ctx)
		se.s.Wait()
	}

	// 1. Deploy failure (Dockerfile asset-fetch exit 1): no rerun,
	// immediately files #ci-urgent task with deploy job & log excerpt.
	deployLog := "#14 [6/8] RUN asset-fetch\n#14 ERROR: process \"/bin/sh -c asset-fetch\" did not complete successfully: exit code: 1\n##[error]Process completed with exit code 1.\n🏁  Job failed\n"
	af.add(30, "main", "afedce1", "failure", "", se.clockNow().Add(-10*time.Minute))
	af.mu.Lock()
	af.jobs[130] = []ActionJob{
		{ID: 3001, RunID: 130, Name: "test", Status: "success"},
		{ID: 3002, RunID: 130, Name: "deploy", Status: "failure"},
	}
	af.logs[3002] = deployLog
	af.mu.Unlock()

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("deploy failure was rerun: %v", got)
	}
	issues := mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("deploy failure filed %d issues, want 1", len(issues))
	}
	iss := issues[0]
	if iss.Type != "bug" || iss.Priority != 4 || !hasIssueLabel(iss, CIUrgentLabel) {
		t.Errorf("deploy issue metadata: type=%q prio=%d labels=%+v", iss.Type, iss.Priority, iss.Labels)
	}
	if !strings.Contains(iss.Description, "deploy") || !strings.Contains(iss.Description, "asset-fetch") {
		t.Errorf("deploy issue description missing job/excerpt:\n%s", iss.Description)
	}

	// 2. Newer main push fails deterministically (fail-fast cancelled run where
	// unit-tests actually had a step failure and lint was collateral-cancelled):
	// no rerun, updates the existing open task via comment (no duplicate!).
	unitLog := "=== RUN   TestDeterministicRegression\n    app_test.go:42: got 1, want 2\n--- FAIL: TestDeterministicRegression (0.01s)\nFAIL\tapp\t0.02s\n⚙️ [runner]: exitcode '1': failure\n🏁  Job failed\n"
	af.add(31, "main", "bbbb333", "cancelled", "", se.clockNow())
	af.mu.Lock()
	af.jobs[131] = []ActionJob{
		{ID: 3101, RunID: 131, Name: "unit-tests", Status: "cancelled"},
		{ID: 3102, RunID: 131, Name: "lint", Status: "cancelled"},
	}
	af.logs[3101] = unitLog
	af.logs[3102] = "Job was cancelled by fail-fast\n"
	af.mu.Unlock()
	se.s.noteCIActive(se.f.ID, "me/app")
	sweep(10 * time.Minute)
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("deterministic fail-fast failure was rerun: %v", got)
	}
	issues = mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("second red SHA created duplicate issue: %d issues", len(issues))
	}
	comments := issueComments(t, se, issues[0].Key)
	if len(comments) != 1 {
		t.Fatalf("second red SHA comments = %d, want 1", len(comments))
	}
	c := comments[0].Body
	if !strings.Contains(c, "#31") || !strings.Contains(c, "unit-tests") || !strings.Contains(c, "TestDeterministicRegression") {
		t.Errorf("update comment missing run/job/test:\n%s", c)
	}
	if strings.Contains(c, "**lint**") {
		t.Errorf("update comment should not blame collateral-cancelled job lint:\n%s", c)
	}

	// 3. Mixed known-flaky + unknown test failure in one job is treated as
	// deterministic (not rerun) and updates the open task.
	if _, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{
		Project: se.p.Key,
		Type:    "bug",
		Labels:  []string{"flaky"},
		Title:   "Flaky in CI: TestKnownFlakyOnly",
	}); err != nil {
		t.Fatal(err)
	}
	mixedLog := "--- FAIL: TestKnownFlakyOnly (0.10s)\n--- FAIL: TestBrandNewBreakage (0.05s)\nFAIL\tapp\t0.16s\n🏁  Job failed\n"
	af.add(32, "main", "cccc333", "failure", mixedLog, se.clockNow())
	se.s.noteCIActive(se.f.ID, "me/app")
	sweep(10 * time.Minute)
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("mixed flaky+deterministic failure was rerun: %v", got)
	}
	issues = mainRedIssues(t, se)
	if len(issues) != 1 || len(issueComments(t, se, issues[0].Key)) != 2 {
		t.Fatalf("mixed failure expected 1 issue with 2 comments, got %d issues / %d comments", len(issues), len(issueComments(t, se, issues[0].Key)))
	}

	// 4. Subsequent main push passes -> auto-resolves the open task.
	af.add(33, "main", "dddd444", "success", "ok\n", se.clockNow())
	se.s.noteCIActive(se.f.ID, "me/app")
	sweep(10 * time.Minute)
	issues = mainRedIssues(t, se)
	if len(issues) != 1 || issues[0].Status.Category != "done" {
		t.Fatalf("expected task auto-resolved after green push: %+v", issues)
	}
}

// TestMainRecoveryUnrecordedIsNotRerun verifies that a rerun is never
// triggered if persisting its idempotent recovery state fails (WP-2954).
func TestMainRecoveryUnrecordedIsNotRerun(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af
	af.add(40, "main", "dddd555", "cancelled", "cancelled\n", se.clockNow().Add(-10*time.Minute))

	for _, ev := range []string{"INSERT", "UPDATE"} {
		if _, err := se.s.db.W.ExecContext(se.ctx, `CREATE TRIGGER no_main_recovery_`+ev+` BEFORE `+ev+` ON server_settings
			WHEN NEW.key LIKE 'ci_main_recovery:%' BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		se.setClock(se.clockNow().Add(10 * time.Minute))
		se.s.RecordCIHistory(se.ctx)
		se.s.Wait()
	}
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("reran without durable state: %v", got)
	}
	for _, ev := range []string{"INSERT", "UPDATE"} {
		if _, err := se.s.db.W.ExecContext(se.ctx, `DROP TRIGGER no_main_recovery_`+ev); err != nil {
			t.Fatal(err)
		}
	}
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); !slices.Equal(got, []int64{140}) {
		t.Fatalf("after write restored, reruns = %v, want [140]", got)
	}
}

// TestMainRecoverySkipsRunnerFaultsAdvisoriesAndNonDefaultBranches verifies
// that runner faults stay owned by checkBaseFaults, advisories-only failures
// stay owned by checkBaseAdvisories, and non-default branches are untouched.
func TestMainRecoverySkipsRunnerFaultsAdvisoriesAndNonDefaultBranches(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	// Feature branch failure -> ignored by main recovery.
	af.add(50, "feature/x", "eeee666", "failure", "--- FAIL: TestNope\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	// Main advisories-only failure -> handled by checkBaseAdvisories, not main recovery.
	af.add(51, "main", "ffff777", "failure", "", se.clockNow().Add(-10*time.Minute))
	af.mu.Lock()
	af.jobs[151] = []ActionJob{{ID: 5101, RunID: 151, Name: advisoriesJob, Status: "failure"}}
	af.logs[5101] = "GO-2026-0001 called\n🏁  Job failed\n"
	af.mu.Unlock()

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("advisories-only / feature branch reran: %v", got)
	}
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("advisories-only / feature branch filed main-red issues: %d", len(got))
	}

	// Main runner-fault-only failure -> handled by checkBaseFaults, not main-red task.
	af.add(52, "main", "0000888", "failure", dnsCheckoutLog, se.clockNow())
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("runner-fault-only filed main-red issues: %d", len(got))
	}
}

// TestMainRecoveryMultiWorkflowGreenPushDoesNotCloseOtherFailedWorkflow verifies
// 6957.1: a later passing push that only triggers a different workflow (e.g.
// docs.yml) must NOT close the #ci-urgent task or drop state for an earlier
// failed deploy.yml run until deploy.yml itself passes.
func TestMainRecoveryMultiWorkflowGreenPushDoesNotCloseOtherFailedWorkflow(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	sweep := func(advance time.Duration) {
		t.Helper()
		se.s.Wait()
		se.setClock(se.clockNow().Add(advance))
		se.s.RecordCIHistory(se.ctx)
		se.s.Wait()
	}

	// Commit A fails deploy.yml -> files #ci-urgent task.
	af.add(60, "main", "aaaa600", "failure", "#14 ERROR: deploy failed\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "deploy.yml"
	af.jobs[160][0].Name = "deploy"
	af.mu.Unlock()

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	issues := mainRedIssues(t, se)
	if len(issues) != 1 || issues[0].Status.Category == "done" {
		t.Fatalf("expected 1 open issue after deploy failure, got %+v", issues)
	}

	// Commit B only triggers docs.yml and passes -> deploy.yml has NOT passed,
	// so the #ci-urgent task must stay open!
	af.add(61, "main", "bbbb610", "success", "docs ok\n", se.clockNow())
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "docs.yml"
	af.jobs[161][0].Name = "docs"
	af.mu.Unlock()
	se.s.noteCIActive(se.f.ID, "me/app")
	sweep(10 * time.Minute)

	issues = mainRedIssues(t, se)
	if len(issues) != 1 || issues[0].Status.Category == "done" {
		t.Fatalf("docs.yml passing wrongly closed deploy.yml task: status=%q", issues[0].Status.Category)
	}

	// Commit C runs deploy.yml and passes -> NOW auto-resolves the task.
	af.add(62, "main", "cccc620", "success", "deploy ok\n", se.clockNow())
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "deploy.yml"
	af.jobs[162][0].Name = "deploy"
	af.mu.Unlock()
	se.s.noteCIActive(se.f.ID, "me/app")
	sweep(10 * time.Minute)

	issues = mainRedIssues(t, se)
	if len(issues) != 1 || issues[0].Status.Category != "done" {
		t.Fatalf("deploy.yml passing should auto-resolve task: status=%q", issues[0].Status.Category)
	}
}

// TestMainRecoveryCancelledDeployNeverAutoRerun verifies 6957.2 & 6957.22
// (deploy exemption): a cancelled deploy/release job or workflow is never
// auto-rerun (files #ci-urgent instead), and a deploy job whose log names a
// known flaky test is also never auto-rerun.
func TestMainRecoveryCancelledDeployNeverAutoRerun(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	// Cancelled run whose deploy job was cancelled (e.g. human clicked cancel).
	af.add(70, "main", "aaaa700", "cancelled", "", se.clockNow().Add(-10*time.Minute))
	af.mu.Lock()
	af.jobs[170] = []ActionJob{
		{ID: 7001, RunID: 170, Name: "test", Status: "success"},
		{ID: 7002, RunID: 170, Name: "deploy", Status: "cancelled"},
	}
	af.logs[7002] = "Job cancelled while deploying\n"
	af.mu.Unlock()

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("cancelled deploy job was auto-rerun: %v", got)
	}
	issues := mainRedIssues(t, se)
	if len(issues) != 1 || !hasIssueLabel(issues[0], CIUrgentLabel) {
		t.Fatalf("cancelled deploy should file #ci-urgent task, got %d issues", len(issues))
	}

	// Deploy job failing with a known flaky test name in its log is also never rerun.
	if _, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{
		Project: se.p.Key,
		Type:    "bug",
		Labels:  []string{"flaky"},
		Title:   "Flaky in CI: TestDeployKnownFlake",
	}); err != nil {
		t.Fatal(err)
	}
	af.add(71, "main", "bbbb710", "failure", "", se.clockNow())
	af.mu.Lock()
	af.jobs[171] = []ActionJob{{ID: 7101, RunID: 171, Name: "deploy-prod", Status: "failure"}}
	af.logs[7101] = "--- FAIL: TestDeployKnownFlake (0.10s)\nFAIL\tapp\t0.11s\n🏁  Job failed\n"
	af.mu.Unlock()
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("deploy job with known flaky test name was rerun: %v", got)
	}
}

// TestMainRecoveryTimeLimitExhaustedFilesUrgentTask verifies 6957.4: when
// checkBaseFaults exhausts timeout-minutes reruns and sets baseFaultOther
// without filing a task, checkMainRecovery files the #ci-urgent task.
func TestMainRecoveryTimeLimitExhaustedFilesUrgentTask(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	const timeLimitLog = "deploy step running\n[runner]: context deadline exceeded: unable to copy /var/run/act/workflow/out\n🏁  Job failed\n"
	af.add(80, "main", "aaaa800", "failure", timeLimitLog, se.clockNow().Add(-10*time.Minute))
	af.mu.Lock()
	af.jobs[180][0].Name = "deploy"
	af.mu.Unlock()

	sweep := func(advance time.Duration) {
		t.Helper()
		se.s.Wait()
		se.setClock(se.clockNow().Add(advance))
		se.s.RecordCIHistory(se.ctx)
		se.s.Wait()
	}

	// Pass 1: checkBaseFaults triggers 1 time-limit rerun; no main-red task yet.
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); !slices.Equal(got, []int64{180}) {
		t.Fatalf("pass 1 reruns = %v, want [180]", got)
	}
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("pass 1 filed %d issues while baseFaults still retrying", len(got))
	}

	// Rerun fails with time limit again -> checkBaseFaults marks baseFaultOther
	// without filing; checkMainRecovery must file the #ci-urgent task.
	af.end(80, "failure")
	sweep(10 * time.Minute)
	issues := mainRedIssues(t, se)
	if len(issues) != 1 || !hasIssueLabel(issues[0], CIUrgentLabel) {
		t.Fatalf("exhausted time-limit failure on main should file #ci-urgent task, got %d issues", len(issues))
	}
	if !strings.Contains(issues[0].Description, "deploy") {
		t.Errorf("task missing deploy job name:\n%s", issues[0].Description)
	}
}

// customRecoveryForge wraps baseFaultForge to inject log errors, RetryRun
// errors/zero-job replies, and CanRetryChecks refusals for edge-case testing.
type customRecoveryForge struct {
	*baseFaultForge
	logErr    map[int64]error
	retryErr  error
	retryZero bool
	canRetry  *bool
}

func (c *customRecoveryForge) ActionJobLog(ctx context.Context, f *Forge, repo string, jobID int64) (string, error) {
	c.mu.Lock()
	err := c.logErr[jobID]
	c.mu.Unlock()
	if err != nil {
		return "", err
	}
	return c.baseFaultForge.ActionJobLog(ctx, f, repo, jobID)
}

func (c *customRecoveryForge) CanRetryChecks(ctx context.Context, f *Forge) (bool, error) {
	if c.canRetry != nil {
		return *c.canRetry, nil
	}
	return c.baseFaultForge.CanRetryChecks(ctx, f)
}

func (c *customRecoveryForge) RetryRun(ctx context.Context, f *Forge, repo string, runID int64) (int, error) {
	c.mu.Lock()
	rerr := c.retryErr
	zero := c.retryZero
	c.mu.Unlock()
	if rerr != nil {
		c.mu.Lock()
		c.reruns = append(c.reruns, runID)
		c.mu.Unlock()
		return 0, rerr
	}
	if zero {
		c.mu.Lock()
		c.reruns = append(c.reruns, runID)
		c.mu.Unlock()
		return 0, nil
	}
	return c.baseFaultForge.RetryRun(ctx, f, repo, runID)
}

// TestMainRecoveryMissingLogAndUnverifiedCancelledLog verifies 6957.5 & 6957.10:
// a failed job whose log returns 404 past settle does not block filing, and a
// cancelled job with a real task_id whose log is missing/empty is treated as
// unverified (not blindly rerun).
func TestMainRecoveryMissingLogAndUnverifiedCancelledLog(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	base := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	cf := &customRecoveryForge{baseFaultForge: base, logErr: map[int64]error{}}
	se.s.Forges = cf

	// 1. Failed job with 404 log past 5m settle window -> files task instead of blocking.
	base.add(90, "main", "aaaa900", "failure", "", se.clockNow().Add(-15*time.Minute))
	cf.logErr[1090] = ErrNotFound
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	issues := mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("failed job with 404 log blocked task filing: got %d issues, want 1", len(issues))
	}

	// 2. Cancelled job with TaskID != 0 whose log is missing (404) past settle
	// must NOT be blindly rerun (unverified whether a step failed).
	base.add(91, "main", "bbbb910", "cancelled", "", se.clockNow().Add(-15*time.Minute))
	base.mu.Lock()
	base.jobs[191][0].TaskID = 91001
	base.mu.Unlock()
	cf.logErr[1091] = ErrNotFound
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := base.rerun(); len(got) != 0 {
		t.Fatalf("cancelled job with TaskID!=0 and missing log was rerun: %v", got)
	}
	issues = mainRedIssues(t, se)
	if len(issues) != 1 || len(issueComments(t, se, issues[0].Key)) != 1 {
		t.Fatalf("expected update comment for unverified cancelled run #91, got %d comments", len(issueComments(t, se, issues[0].Key)))
	}
}

// TestMainRecoveryBusyMainFilesEarlierDeterministicFailure verifies 6957.6:
// while a newer SHA push is running, an earlier SHA's completed deterministic
// failure is still filed (without rerunning the superseded SHA).
func TestMainRecoveryBusyMainFilesEarlierDeterministicFailure(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	af.add(100, "main", "aaaa100", "failure", "deploy build error\n🏁  Job failed\n", se.clockNow().Add(-15*time.Minute))
	af.mu.Lock()
	af.jobs[200][0].Name = "deploy"
	af.mu.Unlock()
	af.add(101, "main", "bbbb101", "running", "", se.clockNow().Add(-2*time.Minute))

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("superseded SHA should not be rerun while newer SHA runs: %v", got)
	}
	issues := mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("busy main hid earlier deterministic failure: got %d issues, want 1", len(issues))
	}
	if !strings.Contains(issues[0].Description, "#100") {
		t.Errorf("task should cite failed run #100:\n%s", issues[0].Description)
	}
}

// TestMainRecoveryRetryRunErrorsNotReportedAsCompletedReruns verifies 6957.7:
// failed or 0-job RetryRun calls stay bounded and are NOT reported as completed
// automatic reruns in the filed task.
func TestMainRecoveryRetryRunErrorsNotReportedAsCompletedReruns(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	base := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	cf := &customRecoveryForge{baseFaultForge: base, retryErr: ErrUnavailable}
	se.s.Forges = cf

	base.add(110, "main", "aaaa110", "cancelled", "cancelled cleanly\n", se.clockNow().Add(-15*time.Minute))
	sweep := func() {
		t.Helper()
		se.s.Wait()
		se.setClock(se.clockNow().Add(10 * time.Minute))
		se.s.RecordCIHistory(se.ctx)
		se.s.Wait()
	}

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	sweep()
	sweep()
	if got := base.rerun(); len(got) != 2 {
		t.Fatalf("expected 2 bounded retry attempts, got %d (%v)", len(got), got)
	}
	issues := mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("expected 1 task after 2 failed retry attempts, got %d", len(issues))
	}
	if strings.Contains(issues[0].Description, "remained red after 2 bounded automatic reruns") {
		t.Errorf("task falsely claimed 2 completed reruns when RetryRun errored:\n%s", issues[0].Description)
	}
	if !strings.Contains(issues[0].Description, "failed") && !strings.Contains(issues[0].Description, "attempt") {
		t.Errorf("task should note failed retry attempts:\n%s", issues[0].Description)
	}
}

// TestMainRecoveryFlakeMatchingPrecision verifies 6957.11, 6957.12, 6957.20 &
// 6957.22:
//   - a flaky parent does NOT classify a deterministic subtest as known flaky,
//   - a mention in a flaky issue's description does NOT classify another test,
//   - an unreviewed agent-filed #flaky issue is NOT trusted,
//   - failing on SHA1 and passing on SHA2 in ci_test_runs is NOT flaky.
func TestMainRecoveryFlakeMatchingPrecision(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	// Seed ci_test_runs: fail on SHA1, pass on SHA2 (different SHAs -> NOT flaky).
	nowMS := se.clockNow().UnixMilli()
	res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_tests(forge_id, repo, package, name) VALUES (?, 'me/app', 'p', 'TestDiffSHAs')`, se.f.ID)
	if err != nil {
		t.Fatal(err)
	}
	diffID, _ := res.LastInsertId()
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_test_runs(test_id, task_id, sha, ref, event, tier, on_default, outcome, ms, at)
		VALUES (?, 6001, 'sha1', 'main', 'push', '', 1, 'fail', 10, ?), (?, 6002, 'sha2', 'main', 'push', '', 1, 'pass', 10, ?)`,
		diffID, nowMS-3600_000, diffID, nowMS-1800_000); err != nil {
		t.Fatal(err)
	}

	// Open human #flaky issue about TestParent that mentions TestInnocent in description.
	if _, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{
		Project:     se.p.Key,
		Type:        "bug",
		Labels:      []string{"flaky"},
		Title:       "Flaky: TestParent",
		Description: "Pasted log also showed TestInnocent passing earlier.",
	}); err != nil {
		t.Fatal(err)
	}

	// Unreviewed agent-filed #flaky issue about TestAgentGuess.
	agentActor := &Actor{User: se.admin.User, Agent: "claude"}
	if _, err := se.s.CreateIssue(se.ctx, agentActor, IssueInput{
		Project: se.p.Key,
		Type:    "bug",
		Labels:  []string{"flaky"},
		Title:   "Flaky: TestAgentGuess",
	}); err != nil {
		t.Fatal(err)
	}

	for i, tc := range []struct {
		name string
		test string
	}{
		{"subtest under flaky parent", "TestParent/deterministic_case"},
		{"description mention only", "TestInnocent"},
		{"unreviewed agent flaky issue", "TestAgentGuess"},
		{"different SHAs evidence", "TestDiffSHAs"},
	} {
		runNum := int64(120 + i)
		sha := "cccc" + string(rune('a'+i)) + "00"
		af.add(runNum, "main", sha, "failure", "--- FAIL: "+tc.test+" (0.01s)\nFAIL\tp\t0.02s\n🏁  Job failed\n", se.clockNow())
		se.s.noteCIActive(se.f.ID, "me/app")
		se.setClock(se.clockNow().Add(10 * time.Minute))
		se.s.RecordCIHistory(se.ctx)
		se.s.Wait()
		if got := af.rerun(); len(got) != 0 {
			t.Fatalf("%s (%s) was wrongly classed as known flaky and rerun: %v", tc.name, tc.test, got)
		}
	}
	issues := mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("expected 1 deduplicated #ci-urgent task for deterministic failures, got %d", len(issues))
	}
}

// TestMainRecoveryDoesNotAutoCloseHumanFiledTask verifies 6957.13: an open
// human-filed issue with the same title is NOT hijacked or auto-resolved by
// main recovery.
func TestMainRecoveryDoesNotAutoCloseHumanFiledTask(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	human, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{
		Project: se.p.Key,
		Type:    "bug",
		Title:   "Fix broken main CI on me/app",
		Labels:  []string{CIUrgentLabel},
	})
	if err != nil {
		t.Fatal(err)
	}
	af.add(130, "main", "aaaa130", "success", "all green\n", se.clockNow())
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	got, err := se.s.GetIssue(se.ctx, se.admin, human.Key)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Category == "done" {
		t.Fatalf("green push wrongly auto-closed human-filed issue %s", human.Key)
	}
}

// TestMainRecoveryRedactsSecretsPreservesTailAndCapsSize verifies 6957.14,
// 6957.19 & 6957.21:
//   - secrets in job logs are redacted before writing into #ci-urgent tasks,
//   - long excerpts keep the tail containing the terminal error,
//   - runs with many failed jobs stay under maxCommentLen / maxDescriptionLen.
func TestMainRecoveryRedactsSecretsPreservesTailAndCapsSize(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	// Build a 60-line error log > 3000 bytes with a secret near the end and a
	// terminal error marker on the last line.
	var sb strings.Builder
	for i := range 55 {
		sb.WriteString("ERROR: step lead-up line ")
		sb.WriteString(strings.Repeat("x", 90))
		sb.WriteString(string(rune('a'+(i%26))) + "\n")
	}
	// Build synthetic secret-like strings at runtime so static gitleaks scans
	// never flag the test fixture while redactCIExcerpt tests every real pattern.
	bearerTok := "super_secret_" + "tok_99999"
	apiVal := "hunter2" + "secret"
	urlPass := "pw" + "secret"
	skTok := "sk-" + "live_" + strings.Repeat("a", 16)
	ghTok := "ghp_" + strings.Repeat("b", 18)
	glTok := "glpat-" + strings.Repeat("c", 16)
	awsTok := "AKIA" + strings.Repeat("X", 16)
	sb.WriteString("ERROR: curl -" + "H 'Authorization: " + "Bearer " + bearerTok + "' API_" + "TOKEN=" + apiVal + " https://user:" + urlPass + "@hooks.example.com/hook?key=k1\n")
	sb.WriteString("ERROR: providers " + skTok + " " + ghTok + " " + glTok + " " + awsTok + " keep=sk-short\n")
	sb.WriteString("ERROR: TERMINAL_DOCKER_FAILURE_MARKER exit code 1\n")
	sb.WriteString("🏁  Job failed\n")
	longLog := sb.String()

	af.add(140, "main", "aaaa140", "failure", "", se.clockNow().Add(-10*time.Minute))
	af.mu.Lock()
	jobs := make([]ActionJob, 0, 40)
	for i := range 40 {
		jid := int64(14000 + i)
		jobs = append(jobs, ActionJob{ID: jid, RunID: 240, Name: "matrix-" + itoa(i), Status: "failure"})
		af.logs[jid] = longLog
	}
	af.jobs[240] = jobs
	af.mu.Unlock()

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	issues := mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("large 40-job failure failed to file task: got %d issues, want 1", len(issues))
	}
	desc := issues[0].Description
	for _, secret := range []string{bearerTok, apiVal, urlPass, skTok, ghTok, glTok, awsTok} {
		if strings.Contains(desc, secret) {
			t.Errorf("secret %q leaked into #ci-urgent task description", secret)
		}
	}
	if !strings.Contains(desc, "sk-short") {
		t.Errorf("short non-secret token sk-short was unexpectedly stripped")
	}
	if !strings.Contains(desc, "TERMINAL_DOCKER_FAILURE_MARKER") {
		t.Errorf("long excerpt dropped terminal error line:\n%s", desc[:min(len(desc), 1000)])
	}
	if len(desc) > maxCommentLen {
		t.Errorf("task description len = %d exceeds safe cap %d", len(desc), maxCommentLen)
	}
}

// TestMainRecoveryConcurrentWorkflowExhaustionUpdatesTask verifies 6957.16:
// when deploy.yml fails deterministically on Sweep 1 (filing the task) and
// ci.yml on the same SHA fails on a known flaky test and exhausts its 2 retries
// on Sweep 3, the open #ci-urgent task is updated with ci.yml's exhaustion.
func TestMainRecoveryConcurrentWorkflowExhaustionUpdatesTask(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	if _, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{
		Project: se.p.Key,
		Type:    "bug",
		Labels:  []string{"flaky"},
		Title:   "Flaky: TestConcurrentWF",
	}); err != nil {
		t.Fatal(err)
	}

	// Same SHA has ci.yml (#150, known flake) and deploy.yml (#151, deterministic).
	af.add(150, "main", "aaaa150", "failure", "--- FAIL: TestConcurrentWF (0.10s)\nFAIL\tp\t0.11s\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "ci.yml"
	af.jobs[250][0].Name = "go-race"
	af.mu.Unlock()

	af.add(151, "main", "aaaa150", "failure", "ERROR: deploy broken\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "deploy.yml"
	af.jobs[251][0].Name = "deploy"
	af.mu.Unlock()

	sweep := func() {
		t.Helper()
		se.s.Wait()
		se.setClock(se.clockNow().Add(10 * time.Minute))
		se.s.RecordCIHistory(se.ctx)
		se.s.Wait()
	}

	// Pass 1: deploy.yml files task; ci.yml gets rerun #1.
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); !slices.Equal(got, []int64{250}) {
		t.Fatalf("pass 1 reruns = %v, want [250]", got)
	}
	issues := mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("pass 1 issues = %d, want 1", len(issues))
	}

	// Pass 2: ci.yml fails again -> rerun #2; no duplicate comment for deploy.yml.
	af.end(150, "failure")
	sweep()
	if got := af.rerun(); !slices.Equal(got, []int64{250, 250}) {
		t.Fatalf("pass 2 reruns = %v, want [250 250]", got)
	}
	if cs := issueComments(t, se, issues[0].Key); len(cs) != 0 {
		t.Fatalf("pass 2 added premature comment: %d", len(cs))
	}

	// Pass 3: ci.yml fails again -> exhausted; task MUST be updated with #150!
	af.end(150, "failure")
	sweep()
	if got := af.rerun(); len(got) != 2 {
		t.Fatalf("pass 3 exceeded rerun cap: %v", got)
	}
	cs := issueComments(t, se, issues[0].Key)
	if len(cs) != 1 || !strings.Contains(cs[0].Body, "#150") || !strings.Contains(cs[0].Body, "TestConcurrentWF") {
		t.Fatalf("expected exhaustion update comment for #150, got %+v", cs)
	}
}

// TestMainRecoveryResolvesOldTipRunOffFreshPage verifies 6957.18: if a failed
// main push run fell off the forge's newest-50 listing (only in ci_runs) and
// was later rerun and passed (ActionRunNumber reports success), recovery
// updates ci_runs and resolves the open #ci-urgent task.
func TestMainRecoveryResolvesOldTipRunOffFreshPage(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	// Pass 1: run #160 fails deterministically -> files #ci-urgent task.
	af.add(160, "main", "aaaa160", "failure", "ERROR: broken\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	issues := mainRedIssues(t, se)
	if len(issues) != 1 || issues[0].Status.Category == "done" {
		t.Fatalf("expected 1 open issue, got %+v", issues)
	}

	// Simulate run #160 falling off ActionRuns page 1 (still stored as failure
	// in ci_runs), while ActionRunNumber reports it was rerun and passed!
	af.mu.Lock()
	af.runs[0].Status = "success"
	af.jobs[260][0].Status = "success"
	af.mu.Unlock()
	// Replace ActionRuns with an empty slice by wrapping, while keeping ActionRunNumber returning #160 success.
	offPage := &offPageForge{baseFaultForge: af}
	se.s.Forges = offPage
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	issues = mainRedIssues(t, se)
	if len(issues) != 1 || issues[0].Status.Category != "done" {
		t.Fatalf("passing off-page manual rerun should auto-resolve task, got status=%q", issues[0].Status.Category)
	}
}

type offPageForge struct {
	*baseFaultForge
}

func (o *offPageForge) ActionRuns(context.Context, *Forge, string, []string, int, int) ([]ActionRun, error) {
	return nil, nil
}

// TestMainRecoveryNoOwnerLaterEnabledFilesTask verifies 6957.9: when no
// enabled owner exists on a red SHA, recovery does not permanently settle
// without filing; once an owner is enabled and the retry interval passes, it
// files the #ci-urgent task.
func TestMainRecoveryNoOwnerLaterEnabledFilesTask(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE users SET disabled = 1`); err != nil {
		t.Fatal(err)
	}
	af.add(170, "main", "aaaa170", "failure", "ERROR: broken build\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("expected 0 issues while owner disabled, got %d", len(got))
	}

	// Re-enable owner and advance past no-writer retry window -> files task on same SHA!
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE users SET disabled = 0`); err != nil {
		t.Fatal(err)
	}
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(2 * time.Hour))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := mainRedIssues(t, se); len(got) != 1 {
		t.Fatalf("expected 1 issue after owner re-enabled on same SHA, got %d", len(got))
	}
}

// TestMainRecoveryTokenBoundariesAndCanRetryRefused verifies 6957.22:
// containsTestToken boundaries and refused CanRetryChecks fallback to task filing.
func TestMainRecoveryTokenBoundariesAndCanRetryRefused(t *testing.T) {
	if containsTestToken("Flaky: TestFooBar", "TestFoo") {
		t.Error("TestFoo should not match TestFooBar")
	}
	if !containsTestToken("Flaky in CI: TestFoo", "TestFoo") {
		t.Error("TestFoo should match standalone token")
	}
	if containsTestToken("Flaky: PrefixTestFoo", "TestFoo") {
		t.Error("TestFoo should not match PrefixTestFoo")
	}

	se := newShipEnv(t, "forgejo")
	base := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	no := false
	cf := &customRecoveryForge{baseFaultForge: base, canRetry: &no}
	se.s.Forges = cf

	// Cancelled run on a forge that refuses reruns immediately files #ci-urgent task.
	base.add(180, "main", "aaaa180", "cancelled", "cancelled cleanly\n", se.clockNow().Add(-10*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := base.rerun(); len(got) != 0 {
		t.Fatalf("refused forge should not call RetryRun: %v", got)
	}
	issues := mainRedIssues(t, se)
	if len(issues) != 1 || !strings.Contains(issues[0].Description, "could not be rerun automatically") {
		t.Fatalf("expected #ci-urgent task explaining refused rerun, got %+v", issues)
	}
}

// TestMainRecoverySupersededCancelledDeployNotFiled verifies 7010.1: on a busy
// main, when SHA A was concurrency-cancelled (including its deploy job) because
// SHA B started running on the same workflow, no false #ci-urgent task is filed.
func TestMainRecoverySupersededCancelledDeployNotFiled(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	af.add(200, "main", "aaaa200", "cancelled", "", se.clockNow().Add(-15*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "deploy.yml"
	af.jobs[300] = []ActionJob{{ID: 20001, RunID: 300, Name: "deploy", Status: "cancelled", TaskID: 0}}
	af.logs[20001] = ""
	af.mu.Unlock()

	af.add(201, "main", "bbbb201", "running", "", se.clockNow().Add(-1*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "deploy.yml"
	af.mu.Unlock()

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("superseded cancelled deploy was rerun: %v", got)
	}
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("superseded concurrency-cancelled deploy filed %d false tasks, want 0", len(got))
	}
}

// TestMainRecoveryOldRunnerFaultBeyondBaseFaultWindowFilesTask verifies 7010.2:
// a runner-fault or time-limit failure older than baseFaultWindow (24h) that
// checkBaseFaults ignores does not stall forever; checkMainRecovery files a
// #ci-urgent task.
func TestMainRecoveryOldRunnerFaultBeyondBaseFaultWindowFilesTask(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	af.add(210, "main", "aaaa210", "failure", dnsCheckoutLog, se.clockNow().Add(-30*time.Hour))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	issues := mainRedIssues(t, se)
	if len(issues) != 1 || !hasIssueLabel(issues[0], CIUrgentLabel) {
		t.Fatalf("30h-old runner fault outside baseFaultWindow should file #ci-urgent task, got %d issues", len(issues))
	}
}

// canRetryErrForge wraps baseFaultForge to inject transient CanRetryChecks errors.
type canRetryErrForge struct {
	*baseFaultForge
	canErr error
}

func (c *canRetryErrForge) CanRetryChecks(ctx context.Context, f *Forge) (bool, error) {
	c.mu.Lock()
	err := c.canErr
	c.mu.Unlock()
	if err != nil {
		return false, err
	}
	return c.baseFaultForge.CanRetryChecks(ctx, f)
}

// TestMainRecoveryTransientCanRetryErrorWaitsAndRerunsLater verifies 7010.3: a
// transient CanRetryChecks error does NOT file an urgent task or mark the
// workflow settled; once the forge recovers, the next pass calls RetryRun.
func TestMainRecoveryTransientCanRetryErrorWaitsAndRerunsLater(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	base := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	cf := &canRetryErrForge{baseFaultForge: base, canErr: ErrUnavailable}
	se.s.Forges = cf

	base.add(220, "main", "aaaa220", "cancelled", "cancelled cleanly\n", se.clockNow().Add(-15*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := base.rerun(); len(got) != 0 {
		t.Fatalf("unexpected rerun during CanRetryChecks error: %v", got)
	}
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("transient CanRetryChecks error wrongly filed %d issues", len(got))
	}

	// Forge recovers -> next pass triggers the bounded rerun.
	cf.mu.Lock()
	cf.canErr = nil
	cf.mu.Unlock()
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := base.rerun(); !slices.Equal(got, []int64{320}) {
		t.Fatalf("after forge recovered, reruns = %v, want [320]", got)
	}
}

// TestMainRecoveryResolveNonTransientFallbackAndBothFail verifies 7010.4,
// 7010.11 & 7010.16: when transitioning to "done" fails non-transiently (e.g.
// no done status in project), resolveMainRedTask falls back to removing
// ci-urgent and posting the recovery comment; if the fallback also fails,
// tracking state is NOT deleted and resolution is NOT falsely reported.
func TestMainRecoveryResolveNonTransientFallbackAndBothFail(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	// File a task on red run #230.
	af.add(230, "main", "aaaa230", "failure", "ERROR: broken\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	issues := mainRedIssues(t, se)
	if len(issues) != 1 || !hasIssueLabel(issues[0], CIUrgentLabel) {
		t.Fatalf("expected 1 open ci-urgent issue, got %+v", issues)
	}
	key := issues[0].Key

	// Delete the project's done-category statuses so Status:"done" fails with
	// non-transient ErrNotFound while RemLabels + Comment still succeeds.
	if _, err := se.s.db.W.ExecContext(se.ctx, `DELETE FROM statuses WHERE project_id = ? AND category = 'done'`, se.p.ID); err != nil {
		t.Fatal(err)
	}
	af.add(231, "main", "bbbb231", "success", "all green\n", se.clockNow())
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	got, err := se.s.GetIssue(se.ctx, se.admin, key)
	if err != nil {
		t.Fatal(err)
	}
	if hasIssueLabel(got, CIUrgentLabel) {
		t.Errorf("non-transient done refusal did not fall back to removing %q label", CIUrgentLabel)
	}
	cs := issueComments(t, se, key)
	if len(cs) == 0 || !strings.Contains(cs[len(cs)-1].Body, "#231") {
		t.Errorf("non-transient done refusal did not post recovery comment: %+v", cs)
	}

	// Second scenario (7010.11, c13260): when BOTH done transition AND untag
	// fallback fail non-transiently (merged PR owner has only viewer role ->
	// ErrForbidden), checkMainRecovery clears the now-passing workflow entry
	// (setting stateDirty=true) and exercises mainResolveBlocked to persist
	// tracking state without claiming resolution or throttling as no-writer.
	if _, err := se.s.UpdateIssue(se.ctx, se.admin, key, IssuePatch{AddLabels: []string{CIUrgentLabel}}); err != nil {
		t.Fatal(err)
	}
	commentsBefore := len(issueComments(t, se, key))
	settingKey := mainRecoverySettingKey(se.f.ID, "me/app", "main")
	seeded := mainRecoveryState{
		IssueKey: key,
		Workflows: map[string]*mainWorkflowState{
			"ci.yml": {SHA: "aaaa230", Run: 230, RedRun: 230, Settled: true, SettledRun: 230},
		},
	}
	if err := se.s.keepSetting(se.ctx, settingKey, encodeMainRecoveryState(seeded)); err != nil {
		t.Fatal(err)
	}
	viewer := se.user("viewer_only", false)
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO project_members(project_id, user_id, role, created_at) VALUES (?, ?, 'viewer', 0)`, se.p.ID, viewer.ID()); err != nil {
		t.Fatal(err)
	}
	// Make baseFaultOwner return viewer for SHA cccc232 via a merged PR armed by viewer.
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, merge_sha, merged_at, armed_by, created_at, updated_at)
		VALUES (?, 'me/app', 999, 'p', 'merged', 'main', 'feat', 'cccc232', 'cccc232', 100, ?, 100, 100)`, se.f.ID, viewer.ID()); err != nil {
		t.Fatal(err)
	}
	af.add(232, "main", "cccc232", "success", "all green\n", se.clockNow())
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	kept, err := se.s.serverSetting(se.ctx, se.s.db.R, settingKey)
	if err != nil {
		t.Fatalf("blocked resolve deleted tracking state: err=%v", err)
	}
	var gotState mainRecoveryState
	if err := json.Unmarshal([]byte(kept), &gotState); err != nil {
		t.Fatalf("unmarshal kept state %q: %v", kept, err)
	}
	if gotState.IssueKey != key || len(gotState.Workflows) != 0 || gotState.NotedResolveKey != "" || gotState.ResolveNoWriterAt != 0 {
		t.Fatalf("blocked resolve state mismatch (expected IssueKey=%q, empty Workflows/NotedResolveKey/ResolveNoWriterAt): %+v (raw=%q)", key, gotState, kept)
	}
	gotAfter, err := se.s.GetIssue(se.ctx, se.admin, key)
	if err != nil {
		t.Fatal(err)
	}
	if !hasIssueLabel(gotAfter, CIUrgentLabel) {
		t.Errorf("blocked resolve unexpectedly removed %q label", CIUrgentLabel)
	}
	if len(issueComments(t, se, key)) != commentsBefore {
		t.Errorf("blocked resolve unexpectedly added a recovery comment")
	}
}

// TestMainRecoveryAgedOutDeletedWorkflowResolves verifies 7010.5: when a broken
// workflow is deleted/renamed and ages out of the 14-day window while the new
// workflow passes, the stale workflow entry is pruned and the task resolves.
func TestMainRecoveryAgedOutDeletedWorkflowResolves(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	af.add(240, "main", "aaaa240", "failure", "ERROR: old wf broken\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "old.yml"
	af.mu.Unlock()
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := mainRedIssues(t, se); len(got) != 1 {
		t.Fatalf("expected 1 open issue, got %d", len(got))
	}

	// Advance past 14-day recovery window; only new.yml now runs and passes.
	se.setClock(se.clockNow().Add(mainRecoveryWindow + time.Hour))
	af.add(241, "main", "bbbb241", "success", "ok\n", se.clockNow())
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "new.yml"
	af.mu.Unlock()
	se.s.noteCIActive(se.f.ID, "me/app")
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	issues := mainRedIssues(t, se)
	if len(issues) != 1 || issues[0].Status.Category != "done" {
		t.Fatalf("aged-out deleted workflow blocked auto-resolve: status=%q", issues[0].Status.Category)
	}
}

// TestMainRecoveryAdvisoriesOnlyOnFixCommitResolvesTask verifies 7010.6: when
// SHA A fails a unit test (filing a task) and SHA B fixes it so only the
// advisories job fails, the main-red task auto-resolves.
func TestMainRecoveryAdvisoriesOnlyOnFixCommitResolvesTask(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	af.add(250, "main", "aaaa250", "failure", "--- FAIL: TestBroken\nFAIL\tp\t0.02s\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := mainRedIssues(t, se); len(got) != 1 || got[0].Status.Category == "done" {
		t.Fatalf("expected 1 open issue, got %+v", got)
	}

	// Fix commit passes unit tests and fails only advisories.
	af.add(251, "main", "bbbb251", "failure", "", se.clockNow())
	af.mu.Lock()
	af.jobs[351] = []ActionJob{
		{ID: 25101, RunID: 351, Name: "validate", Status: "success"},
		{ID: 25102, RunID: 351, Name: advisoriesJob, Status: "failure"},
	}
	af.logs[25102] = "GO-2026-0001 called\n🏁  Job failed\n"
	af.mu.Unlock()
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	issues := mainRedIssues(t, se)
	if len(issues) != 1 || issues[0].Status.Category != "done" {
		t.Fatalf("advisories-only failure on fix commit should resolve main-red task, got status=%q", issues[0].Status.Category)
	}
}

// TestMainRecoveryOlderCommitPathFilteredWorkflowNotRerun verifies 7010.7: a
// flaky/cancelled run on an older commit (SHA A) is NOT rerun once another
// workflow has advanced the branch head to SHA B.
func TestMainRecoveryOlderCommitPathFilteredWorkflowNotRerun(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	if _, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{
		Project: se.p.Key,
		Type:    "bug",
		Labels:  []string{"flaky"},
		Title:   "Flaky: TestOldWebFlake",
	}); err != nil {
		t.Fatal(err)
	}
	af.add(260, "main", "aaaa260", "failure", "--- FAIL: TestOldWebFlake (0.10s)\nFAIL\tweb\t0.11s\n🏁  Job failed\n", se.clockNow().Add(-30*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "web.yml"
	af.mu.Unlock()
	af.add(261, "main", "bbbb261", "success", "backend ok\n", se.clockNow().Add(-5*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "backend.yml"
	af.mu.Unlock()

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("older-SHA web.yml run was wrongly rerun after backend.yml advanced head: %v", got)
	}
}

// TestMainRecoveryBusyMainResolvesAfterGreenRunWhileNewerRunning verifies
// 7010.8: once a passing run completes after a failure, the #ci-urgent task
// resolves even if a newer commit is already running.
func TestMainRecoveryBusyMainResolvesAfterGreenRunWhileNewerRunning(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	af.add(270, "main", "aaaa270", "failure", "ERROR: broken\n🏁  Job failed\n", se.clockNow().Add(-20*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := mainRedIssues(t, se); len(got) != 1 || got[0].Status.Category == "done" {
		t.Fatalf("expected 1 open issue, got %+v", got)
	}

	// SHA B succeeded (#271), and SHA C (#272) is currently running.
	af.add(271, "main", "bbbb271", "success", "ok\n", se.clockNow().Add(-5*time.Minute))
	af.add(272, "main", "cccc272", "running", "", se.clockNow().Add(-1*time.Minute))
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	issues := mainRedIssues(t, se)
	if len(issues) != 1 || issues[0].Status.Category != "done" {
		t.Fatalf("busy main failed to resolve task after passing run #271: status=%q", issues[0].Status.Category)
	}
}

// TestMainRecoveryFlakyJobInDeployWorkflowNotRerun verifies 7010.9: a job
// inside deploy.yml or release.yml failing on a known flaky test is NOT
// auto-rerun.
func TestMainRecoveryFlakyJobInDeployWorkflowNotRerun(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	if _, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{
		Project: se.p.Key,
		Type:    "bug",
		Labels:  []string{"flaky"},
		Title:   "Flaky: TestInsideDeployWF",
	}); err != nil {
		t.Fatal(err)
	}
	af.add(280, "main", "aaaa280", "failure", "--- FAIL: TestInsideDeployWF (0.10s)\nFAIL\tp\t0.11s\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "deploy.yml"
	af.jobs[380][0].Name = "smoke-test"
	af.mu.Unlock()

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("flaky job inside deploy.yml was auto-rerun: %v", got)
	}
	if got := mainRedIssues(t, se); len(got) != 1 {
		t.Fatalf("expected #ci-urgent task for deploy.yml failure, got %d", len(got))
	}
}

// TestMainRecoveryResolvePreservesKeyWhenNoWriterAvailable verifies 7010.10:
// when main goes green while the project owner is disabled, recovery keeps the
// tracking key intact and resolves the task once the owner is re-enabled.
func TestMainRecoveryResolvePreservesKeyWhenNoWriterAvailable(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	af.add(290, "main", "aaaa290", "failure", "ERROR: broken\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	issues := mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("expected 1 open issue, got %d", len(issues))
	}
	// Rename title so only stored st.IssueKey can find it.
	renamed := "Custom renamed main CI bug"
	if _, err := se.s.UpdateIssue(se.ctx, se.admin, issues[0].Key, IssuePatch{Title: &renamed}); err != nil {
		t.Fatal(err)
	}

	// Disable owner while main goes green.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE users SET disabled = 1`); err != nil {
		t.Fatal(err)
	}
	af.add(291, "main", "bbbb291", "success", "ok\n", se.clockNow())
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	// Re-enable owner and advance past retry interval -> stored IssueKey must
	// still be present and resolve the renamed issue!
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE users SET disabled = 0`); err != nil {
		t.Fatal(err)
	}
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(2 * time.Hour))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	got, err := se.s.GetIssue(se.ctx, se.admin, issues[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Category != "done" {
		t.Fatalf("stored IssueKey was lost when owner disabled: status=%q, want done", got.Status.Category)
	}
}

// TestMainRecoveryFlakeEvidenceRespectsPackage verifies 7010.12: flaky
// ci_test_runs evidence for TestSharedName in internal/pkgA does NOT classify
// a deterministic failure of TestSharedName in internal/pkgB as known flaky.
func TestMainRecoveryFlakeEvidenceRespectsPackage(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	nowMS := se.clockNow().UnixMilli()
	res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_tests(forge_id, repo, package, name) VALUES (?, 'me/app', 'internal/pkgA', 'TestSharedName')`, se.f.ID)
	if err != nil {
		t.Fatal(err)
	}
	testID, _ := res.LastInsertId()
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_test_runs(test_id, task_id, sha, ref, event, tier, on_default, outcome, ms, at)
		VALUES (?, 7001, 'sha0', 'main', 'push', '', 1, 'fail', 10, ?), (?, 7002, 'sha0', 'main', 'push', '', 1, 'pass', 10, ?)`,
		testID, nowMS-3600_000, testID, nowMS-3500_000); err != nil {
		t.Fatal(err)
	}

	// Failure in internal/pkgB must NOT match pkgA's flake evidence.
	af.add(300, "main", "aaaa300", "failure", "--- FAIL: TestSharedName (0.01s)\nFAIL\tgit.example.com/me/app/internal/pkgB\t0.02s\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("pkgB failure wrongly matched pkgA flake evidence and reran: %v", got)
	}
	if got := mainRedIssues(t, se); len(got) != 1 {
		t.Fatalf("expected #ci-urgent task for pkgB deterministic failure, got %d", len(got))
	}
}

// TestMainRecoveryRestartDurabilityBudgetResetCorruptAndPreferredKeyGuard
// verifies 7010.14, 7010.17, 7010.18, 7010.19 & 7010.20:
//   - rerun cap persists across a fresh Service restart on the same DB,
//   - per-SHA rerun budget resets on a new SHA after exhausting an earlier SHA,
//   - corrupt JSON in server_settings resets cleanly without crashing,
//   - preferredKey pointing to a human-filed issue is NOT auto-closed,
//   - excerptTailKeepLines unit edge cases (budget<=0, UTF-8, newline cut).
func TestMainRecoveryRestartDurabilityBudgetResetCorruptAndPreferredKeyGuard(t *testing.T) {
	// Direct unit tests for excerptTailKeepLines (7010.19).
	if got := excerptTailKeepLines("short", 100); got != "short" {
		t.Errorf("short: got %q", got)
	}
	if got := excerptTailKeepLines("abcde", 2); got != "de" {
		t.Errorf("budget<=0 (maxBytes=2): got %q, want de", got)
	}
	utf8Str := strings.Repeat("é", 20) // 40 bytes, 2 bytes per rune
	gotUTF8 := excerptTailKeepLines(utf8Str, 15)
	if !strings.HasPrefix(gotUTF8, "…\n") || !strings.HasSuffix(gotUTF8, "é") || len(gotUTF8) > 15 {
		t.Errorf("utf8 boundary failed: %q (len %d)", gotUTF8, len(gotUTF8))
	}
	nlStr := "line1\nline2\nline3\nFINAL_ERR"
	if got := excerptTailKeepLines(nlStr, 20); got != "…\nline3\nFINAL_ERR" {
		t.Errorf("newline cut: got %q, want %q", got, "…\nline3\nFINAL_ERR")
	}

	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	// 1. Corrupt stored JSON resets cleanly (7010.14).
	settingKey := mainRecoverySettingKey(se.f.ID, "me/app", "main")
	if err := se.s.keepSetting(se.ctx, settingKey, "{not-valid-json"); err != nil {
		t.Fatal(err)
	}
	af.add(310, "main", "aaaa310", "cancelled", "cancelled cleanly\n", se.clockNow().Add(-15*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); !slices.Equal(got, []int64{410}) {
		t.Fatalf("pass 1 after corrupt reset reruns = %v, want [410]", got)
	}

	// 2. Restart a fresh Service on the same SQLite DB (7010.18): attempt #2
	// runs, and attempt #3 is capped (never loops after restart!).
	restarted := New(se.s.db, Config{BaseURL: "https://wp.test"}, nil)
	restarted.prSyncDelay = 0
	restarted.LLM = se.s.LLM
	restarted.StartHub()
	restarted.SetClock(se.clockNow)
	restarted.Forges = af
	t.Cleanup(restarted.Wait)

	af.end(310, "cancelled")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	restarted.RecordCIHistory(se.ctx)
	restarted.Wait()
	if got := af.rerun(); !slices.Equal(got, []int64{410, 410}) {
		t.Fatalf("after restart pass 2 reruns = %v, want [410 410]", got)
	}
	af.end(310, "cancelled")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	restarted.RecordCIHistory(se.ctx)
	restarted.Wait()
	if got := af.rerun(); len(got) != 2 {
		t.Fatalf("after restart exceeded rerun cap: %v", got)
	}

	// 3. Per-SHA rerun budget resets on a new SHA (7010.17).
	af.add(311, "main", "bbbb311", "cancelled", "cancelled cleanly\n", se.clockNow())
	restarted.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	restarted.RecordCIHistory(se.ctx)
	restarted.Wait()
	if got := af.rerun(); !slices.Equal(got, []int64{410, 410, 411}) {
		t.Fatalf("new SHA did not reset rerun budget: %v", got)
	}

	// 4. preferredKey pointing to a human-filed issue is NOT auto-closed (7010.20).
	human, err := restarted.CreateIssue(se.ctx, se.admin, IssueInput{
		Project: se.p.Key,
		Type:    "bug",
		Title:   "Human tracked incident",
		Labels:  []string{CIUrgentLabel},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.keepSetting(se.ctx, settingKey, `{"issue_key":"`+human.Key+`"}`); err != nil {
		t.Fatal(err)
	}
	af.add(312, "main", "cccc312", "success", "all green\n", se.clockNow())
	restarted.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	restarted.RecordCIHistory(se.ctx)
	restarted.Wait()
	gotHuman, err := restarted.GetIssue(se.ctx, se.admin, human.Key)
	if err != nil {
		t.Fatal(err)
	}
	if gotHuman.Status.Category == "done" {
		t.Fatalf("preferredKey pointing at human-filed issue %s was wrongly auto-closed", human.Key)
	}
}

// TestMainRecoveryAdvisoriesFixRetriesDeferredResolve verifies 7124.1: if an
// advisories-only fix commit cannot resolve the open task on its first pass
// (e.g. owner disabled), a later pass after the owner is re-enabled still sets
// latestGreen from the settled advisories-only run and resolves the task.
func TestMainRecoveryAdvisoriesFixRetriesDeferredResolve(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	af.add(320, "main", "aaaa320", "failure", "--- FAIL: TestBroken\nFAIL\tp\t0.02s\n🏁  Job failed\n", se.clockNow().Add(-20*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	issues := mainRedIssues(t, se)
	if len(issues) != 1 || issues[0].Status.Category == "done" {
		t.Fatalf("expected 1 open issue, got %+v", issues)
	}

	// Disable owner during the first pass of the advisories-only fix commit.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE users SET disabled = 1`); err != nil {
		t.Fatal(err)
	}
	af.add(321, "main", "bbbb321", "failure", "", se.clockNow().Add(-5*time.Minute))
	af.mu.Lock()
	af.jobs[421] = []ActionJob{
		{ID: 32101, RunID: 421, Name: "validate", Status: "success"},
		{ID: 32102, RunID: 421, Name: advisoriesJob, Status: "failure"},
	}
	af.logs[32102] = "GO-2026-0001 called\n🏁  Job failed\n"
	af.mu.Unlock()
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	// Re-enable owner and advance past throttle -> settled advisories-only run
	// must still supply latestGreen and auto-resolve the task.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE users SET disabled = 0`); err != nil {
		t.Fatal(err)
	}
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(2 * time.Hour))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	issues = mainRedIssues(t, se)
	if len(issues) != 1 || issues[0].Status.Category != "done" {
		t.Fatalf("deferred advisories-only fix never resolved task: status=%q", issues[0].Status.Category)
	}
}

// TestMainRecoveryNoWriterThrottleExpiresAcross30MinPasses verifies 7124.2:
// the 1h ResolveNoWriterAt throttle must NOT renew itself on intermediate 30m
// passes; once 1h has elapsed since the initial no-writer pass, an enabled
// owner resolves the task.
func TestMainRecoveryNoWriterThrottleExpiresAcross30MinPasses(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	af.add(330, "main", "aaaa330", "failure", "ERROR: broken\n🏁  Job failed\n", se.clockNow().Add(-20*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := mainRedIssues(t, se); len(got) != 1 {
		t.Fatalf("expected 1 open issue, got %d", len(got))
	}

	// Disable owner when main goes green -> stamps ResolveNoWriterAt.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE users SET disabled = 1`); err != nil {
		t.Fatal(err)
	}
	af.add(331, "main", "bbbb331", "success", "ok\n", se.clockNow())
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	// Re-enable owner and run passes in 30m steps (under 1h throttle).
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE users SET disabled = 0`); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		se.s.noteCIActive(se.f.ID, "me/app")
		se.setClock(se.clockNow().Add(30 * time.Minute))
		se.s.RecordCIHistory(se.ctx)
		se.s.Wait()
	}

	issues := mainRedIssues(t, se)
	if len(issues) != 1 || issues[0].Status.Category != "done" {
		t.Fatalf("no-writer throttle renewed itself across 30m steps: status=%q", issues[0].Status.Category)
	}
}

// TestMainRecoveryOlderCommitFlakyOrCancelledFilesWithoutRerun verifies 7124.3:
// a flaky or cancelled run on an older commit (after another workflow advanced
// branchHeadSHA) is NOT rerun, IS filed as #ci-urgent with an explanation, and
// settles instead of silently looping and re-reading jobs.
func TestMainRecoveryOlderCommitFlakyOrCancelledFilesWithoutRerun(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	af.add(340, "main", "aaaa340", "cancelled", "cancelled cleanly\n", se.clockNow().Add(-30*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "web.yml"
	af.mu.Unlock()
	af.add(341, "main", "bbbb341", "success", "backend ok\n", se.clockNow().Add(-5*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "backend.yml"
	af.mu.Unlock()

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("older-SHA cancelled workflow was wrongly rerun: %v", got)
	}
	issues := mainRedIssues(t, se)
	if len(issues) != 1 || !hasIssueLabel(issues[0], CIUrgentLabel) {
		t.Fatalf("older-SHA cancelled workflow should file #ci-urgent instead of dropping silently, got %d issues", len(issues))
	}
	if !strings.Contains(issues[0].Description, "older commit") {
		t.Errorf("task should explain rerun skipped due to older commit:\n%s", issues[0].Description)
	}
}

// TestMainRecoverySupersededRunnerFaultDoesNotFileUrgentTask verifies 7124.4:
// a transient runner fault (e.g. DNS) on a superseded commit while a newer push
// is already running on the same workflow does NOT file a false #ci-urgent task.
func TestMainRecoverySupersededRunnerFaultDoesNotFileUrgentTask(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	af.add(350, "main", "aaaa350", "failure", dnsCheckoutLog, se.clockNow().Add(-15*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "deploy.yml"
	af.mu.Unlock()
	af.add(351, "main", "bbbb351", "running", "", se.clockNow().Add(-2*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "deploy.yml"
	af.mu.Unlock()

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("superseded transient runner fault filed %d false #ci-urgent tasks, want 0", len(got))
	}
}

// TestMainRecoveryResolveFallbackDoesNotSpamComments verifies 7124.5: after
// the non-transient done refusal falls back to removing ci-urgent and posting
// a recovery comment, subsequent green passes must NOT post duplicate recovery
// comments.
func TestMainRecoveryResolveFallbackDoesNotSpamComments(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	af.add(360, "main", "aaaa360", "failure", "ERROR: broken\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	issues := mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("expected 1 issue, got %d", len(issues))
	}
	key := issues[0].Key

	if _, err := se.s.db.W.ExecContext(se.ctx, `DELETE FROM statuses WHERE project_id = ? AND category = 'done'`, se.p.ID); err != nil {
		t.Fatal(err)
	}
	af.add(361, "main", "bbbb361", "success", "all green\n", se.clockNow())
	for range 4 {
		se.s.noteCIActive(se.f.ID, "me/app")
		se.setClock(se.clockNow().Add(30 * time.Minute))
		se.s.RecordCIHistory(se.ctx)
		se.s.Wait()
	}

	cs := issueComments(t, se, key)
	if len(cs) != 1 {
		t.Fatalf("non-transient resolve fallback spammed %d comments across 4 passes, want 1", len(cs))
	}
}

// TestMainRecoveryGoTestWithoutPackageLineDoesNotMatchOtherPackageFlake
// verifies 7124.8: a Go test failure ("--- FAIL: TestSharedName") whose log is
// missing a closing "FAIL\t<pkg>" line does NOT fall back to a package-less
// ci_tests match against another package's flake evidence.
func TestMainRecoveryGoTestWithoutPackageLineDoesNotMatchOtherPackageFlake(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	nowMS := se.clockNow().UnixMilli()
	res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_tests(forge_id, repo, package, name) VALUES (?, 'me/app', 'internal/pkgA', 'TestSharedTruncated')`, se.f.ID)
	if err != nil {
		t.Fatal(err)
	}
	testID, _ := res.LastInsertId()
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_test_runs(test_id, task_id, sha, ref, event, tier, on_default, outcome, ms, at)
		VALUES (?, 8001, 'sha0', 'main', 'push', '', 1, 'fail', 10, ?), (?, 8002, 'sha0', 'main', 'push', '', 1, 'pass', 10, ?)`,
		testID, nowMS-3600_000, testID, nowMS-3500_000); err != nil {
		t.Fatal(err)
	}

	// Truncated Go log: has "--- FAIL: TestSharedTruncated" but no "FAIL\t<pkg>" line.
	af.add(370, "main", "aaaa370", "failure", "--- FAIL: TestSharedTruncated (0.01s)\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("truncated Go log without package line wrongly matched pkgA flake and reran: %v", got)
	}
	if got := mainRedIssues(t, se); len(got) != 1 {
		t.Fatalf("expected #ci-urgent task for truncated Go failure, got %d", len(got))
	}
}

// TestMainRecoverySameNamedTestInTwoPackagesNeedsEvidenceForBoth verifies
// 7200.2: one Go test name failing in two packages is flaky only when every
// failing package has flake evidence; a later package's evidence must not mask
// an earlier package's deterministic failure.
func TestMainRecoverySameNamedTestInTwoPackagesNeedsEvidenceForBoth(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	nowMS := se.clockNow().UnixMilli()
	res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_tests(forge_id, repo, package, name) VALUES (?, 'me/app', 'internal/pkgB', 'TestSharedName')`, se.f.ID)
	if err != nil {
		t.Fatal(err)
	}
	testID, _ := res.LastInsertId()
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_test_runs(test_id, task_id, sha, ref, event, tier, on_default, outcome, ms, at)
		VALUES (?, 7101, 'sha0', 'main', 'push', '', 1, 'fail', 10, ?), (?, 7102, 'sha0', 'main', 'push', '', 1, 'pass', 10, ?)`,
		testID, nowMS-3600_000, testID, nowMS-3500_000); err != nil {
		t.Fatal(err)
	}

	log := "--- FAIL: TestSharedName (0.01s)\nFAIL\tgit.example.com/me/app/internal/pkgA\t0.02s\n" +
		"--- FAIL: TestSharedName (0.01s)\nFAIL\tgit.example.com/me/app/internal/pkgB\t0.02s\n🏁  Job failed\n"
	af.add(400, "main", "aaaa400", "failure", log, se.clockNow().Add(-10*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); len(got) != 0 {
		t.Fatalf("pkgB flake evidence masked pkgA's deterministic failure and reran: %v", got)
	}
	if got := mainRedIssues(t, se); len(got) != 1 {
		t.Fatalf("expected #ci-urgent task, got %d", len(got))
	}

	pkgs, goTests := failingGoTestPackages(strings.Split(log, "\n"))
	if !goTests["TestSharedName"] || len(pkgs["TestSharedName"]) != 2 {
		t.Fatalf("failingGoTestPackages = %v, want both packages", pkgs)
	}
}

// TestMainRecoveryCollateralCancelledDeployJobDoesNotOverrideRunnerFault
// verifies 7200.1: a cancelled deploy job that is collateral of a transient
// runner fault on a superseded commit is not filed as a deterministic failure.
func TestMainRecoveryCollateralCancelledDeployJobDoesNotOverrideRunnerFault(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	af.add(450, "main", "aaaa450", "failure", dnsCheckoutLog, se.clockNow().Add(-15*time.Minute))
	af.mu.Lock()
	run := af.runs[len(af.runs)-1]
	af.runs[len(af.runs)-1].WorkflowID = "deploy.yml"
	af.jobs[run.ID] = append(af.jobs[run.ID], ActionJob{ID: run.ID*10 + 9, Name: "deploy", Status: "cancelled"})
	af.logs[run.ID*10+9] = "Cancelled by workflow concurrency\n"
	af.mu.Unlock()
	af.add(451, "main", "bbbb451", "running", "", se.clockNow().Add(-2*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "deploy.yml"
	af.mu.Unlock()

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("collateral-cancelled deploy job filed %d false #ci-urgent tasks, want 0", len(got))
	}
}

// TestMainRecoveryFlakeIssueForSubtestIsNotEvidenceForParent verifies
// 6957.11/6957.33: a flaky issue titled for one subtest does not make the
// parent test (or a sibling) known flaky.
func TestMainRecoveryFlakeIssueForSubtestIsNotEvidenceForParent(t *testing.T) {
	for _, tc := range []struct {
		title, test string
		want        bool
	}{
		{"Flaky: TestParent/case_a", "TestParent", false},
		{"Flaky: TestParent", "TestParent/case_a", false},
		{"Flaky: TestParent/case_a", "TestParent/case_a", true},
		{"Flaky: TestParent (intermittent)", "TestParent", true},
		{"Flaky: TestParent/case_a/deeper", "TestParent/case_a", false},
	} {
		if got := containsTestToken(tc.title, tc.test); got != tc.want {
			t.Errorf("containsTestToken(%q, %q) = %v, want %v", tc.title, tc.test, got, tc.want)
		}
	}
}

// TestMainRecoveryFlakyTestWithCollateralCancelledDeployJobReruns verifies that
// a non-deploy workflow (e.g. ci.yml) whose test job fails on a known flake and
// whose downstream deploy job is collateral-cancelled (never started or cleanly
// cancelled) is still classified as flaky and auto-rerun rather than falsely
// promoted to a deterministic deploy failure.
func TestMainRecoveryFlakyTestWithCollateralCancelledDeployJobReruns(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	nowMS := se.clockNow().UnixMilli()
	res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_tests(forge_id, repo, package, name) VALUES (?, 'me/app', 'internal/queue', 'TestFlakySubmit')`, se.f.ID)
	if err != nil {
		t.Fatal(err)
	}
	testID, _ := res.LastInsertId()
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_test_runs(test_id, task_id, sha, ref, event, tier, on_default, outcome, ms, at)
		VALUES (?, 8101, 'sha0', 'main', 'push', '', 1, 'fail', 10, ?), (?, 8102, 'sha0', 'main', 'push', '', 1, 'pass', 10, ?)`,
		testID, nowMS-3600_000, testID, nowMS-3500_000); err != nil {
		t.Fatal(err)
	}

	flakyLog := "--- FAIL: TestFlakySubmit (0.01s)\nFAIL\tgit.example.com/me/app/internal/queue\t0.02s\n🏁  Job failed\n"
	af.add(460, "main", "aaaa460", "failure", flakyLog, se.clockNow().Add(-15*time.Minute))
	af.mu.Lock()
	run := af.runs[len(af.runs)-1]
	af.runs[len(af.runs)-1].WorkflowID = "ci.yml"
	af.jobs[run.ID][0].Name = "go-race"
	af.jobs[run.ID] = append(af.jobs[run.ID], ActionJob{ID: run.ID*10 + 9, RunID: run.ID, Name: "deploy", Status: "cancelled", TaskID: 0})
	af.logs[run.ID*10+9] = ""
	af.mu.Unlock()

	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); !slices.Equal(got, []int64{run.ID}) {
		t.Fatalf("flaky run with collateral-cancelled downstream deploy was not rerun: got %v, want [%d]", got, run.ID)
	}
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("flaky run with collateral-cancelled downstream deploy filed %d premature #ci-urgent tasks", len(got))
	}
}

// TestMainRecoveryStructuredTestEvidenceIdentifiesFlakeWithoutPackageLine
// verifies that extractMainFailingTests prefers structured wp-evidence payloads
// when present (giving authoritative package+name pairs even without plain
// FAIL\t<pkg> lines) while rejecting failures in un-evidenced packages.
func TestMainRecoveryStructuredTestEvidenceIdentifiesFlakeWithoutPackageLine(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	nowMS := se.clockNow().UnixMilli()
	res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_tests(forge_id, repo, package, name) VALUES (?, 'me/app', 'internal/pkgB', 'TestEvFlake')`, se.f.ID)
	if err != nil {
		t.Fatal(err)
	}
	testID, _ := res.LastInsertId()
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO ci_test_runs(test_id, task_id, sha, ref, event, tier, on_default, outcome, ms, at)
		VALUES (?, 8201, 'sha0', 'main', 'push', '', 1, 'fail', 10, ?), (?, 8202, 'sha0', 'main', 'push', '', 1, 'pass', 10, ?)`,
		testID, nowMS-3600_000, testID, nowMS-3500_000); err != nil {
		t.Fatal(err)
	}

	encodeEv := func(pkg, name string) string {
		var buf bytes.Buffer
		if err := testevidence.Encode(&buf, &testevidence.Payload{
			Tests: []testevidence.Test{{Package: pkg, Name: name, Outcome: testevidence.Fail, Ms: 12}},
		}); err != nil {
			t.Fatal(err)
		}
		return buf.String() + "🏁  Job failed\n"
	}

	// 1. Structured evidence for (internal/pkgB, TestEvFlake) with no plain
	// FAIL\t<pkg> line -> recognized as known flaky and auto-rerun.
	af.add(470, "main", "aaaa470", "failure", encodeEv("internal/pkgB", "TestEvFlake"), se.clockNow().Add(-15*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); len(got) != 1 {
		t.Fatalf("structured wp-evidence flake was not auto-rerun: got %v", got)
	}

	// 2. Structured evidence for (internal/pkgA, TestEvFlake) (different package)
	// -> deterministic, NOT rerun, files #ci-urgent.
	af.add(471, "main", "bbbb471", "failure", encodeEv("internal/pkgA", "TestEvFlake"), se.clockNow().Add(-10*time.Minute))
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); len(got) != 1 {
		t.Fatalf("different-package structured evidence failure was wrongly rerun: got %v", got)
	}
	if got := mainRedIssues(t, se); len(got) != 1 {
		t.Fatalf("expected #ci-urgent task for other-package failure, got %d", len(got))
	}
}

// TestDecideMainRunVerdictPolicyMatrix exercises the pure run-level policy
// table across job-fact combinations so precedence cannot regress silently.
func TestDecideMainRunVerdictPolicyMatrix(t *testing.T) {
	ciRun := ActionRun{Index: 10, WorkflowID: "ci.yml", Status: "failure"}
	deployRun := ActionRun{Index: 11, WorkflowID: "deploy.yml", Status: "failure"}
	cancelRun := ActionRun{Index: 12, WorkflowID: "ci.yml", Status: "cancelled"}
	cancelDeployRun := ActionRun{Index: 13, WorkflowID: "deploy.yml", Status: "cancelled"}

	detJob := mainJobFact{kind: mainJobDeterministic, job: mainFailedJob{JobName: "build"}}
	flakyJob := mainJobFact{kind: mainJobFlaky, job: mainFailedJob{JobName: "test", Tests: []string{"TestF"}}, flakeSources: []string{"stored test evidence"}}
	flakyDeployJob := mainJobFact{kind: mainJobFlaky, isDeploy: true, job: mainFailedJob{JobName: "deploy", Tests: []string{"TestF"}}}
	cancelJob := mainJobFact{kind: mainJobCancelledClean, job: mainFailedJob{JobName: "test"}}
	cancelDeployJob := mainJobFact{kind: mainJobCancelledClean, isDeploy: true, job: mainFailedJob{JobName: "deploy"}}
	unverifiedCancelJob := mainJobFact{kind: mainJobCancelledUnverified, job: mainFailedJob{JobName: "test"}}
	runnerFaultJob := mainJobFact{kind: mainJobRunnerFault, job: mainFailedJob{JobName: "build"}}
	advJob := mainJobFact{kind: mainJobAdvisories}
	derivedJob := mainJobFact{kind: mainJobDerived}

	for _, tc := range []struct {
		name string
		in   mainRunPolicyInput
		want mainRunVerdict
	}{
		{
			name: "deterministic overrides flaky and runner fault",
			in:   mainRunPolicyInput{wfKey: "ci.yml", run: ciRun, baseFaultOwned: true, jobs: []mainJobFact{flakyJob, runnerFaultJob, detJob}},
			want: mainVerdictDeterministic,
		},
		{
			name: "superseded suppresses runner fault and collateral deploy cancel",
			in:   mainRunPolicyInput{wfKey: "deploy.yml", run: deployRun, superseded: true, jobs: []mainJobFact{runnerFaultJob, cancelDeployJob}},
			want: mainVerdictSuperseded,
		},
		{
			name: "superseded still files genuine deterministic failure",
			in:   mainRunPolicyInput{wfKey: "deploy.yml", run: deployRun, superseded: true, jobs: []mainJobFact{detJob, cancelDeployJob}},
			want: mainVerdictDeterministic,
		},
		{
			name: "owned runner fault suppresses collateral deploy cancel and unverified cancel",
			in:   mainRunPolicyInput{wfKey: "deploy.yml", run: deployRun, baseFaultOwned: true, jobs: []mainJobFact{runnerFaultJob, cancelDeployJob, unverifiedCancelJob}},
			want: mainVerdictRunnerFault,
		},
		{
			name: "runner fault already handled by baseFaultAsked settles without polling",
			in:   mainRunPolicyInput{wfKey: "ci.yml", run: ciRun, baseFaultOwned: true, baseFaultHandled: true, jobs: []mainJobFact{runnerFaultJob, cancelDeployJob}},
			want: mainVerdictRunnerFaultHandled,
		},
		{
			name: "unowned runner fault becomes deterministic",
			in:   mainRunPolicyInput{wfKey: "ci.yml", run: ciRun, baseFaultOwned: false, jobs: []mainJobFact{runnerFaultJob}},
			want: mainVerdictDeterministic,
		},
		{
			name: "flaky test in ci.yml with collateral-cancelled deploy reruns",
			in:   mainRunPolicyInput{wfKey: "ci.yml", run: ciRun, jobs: []mainJobFact{flakyJob, cancelDeployJob, derivedJob}},
			want: mainVerdictFlaky,
		},
		{
			name: "flaky test in deploy workflow never reruns",
			in:   mainRunPolicyInput{wfKey: "deploy.yml", run: deployRun, jobs: []mainJobFact{flakyJob}},
			want: mainVerdictDeterministic,
		},
		{
			name: "flaky deploy job in ci.yml never reruns",
			in:   mainRunPolicyInput{wfKey: "ci.yml", run: ciRun, jobs: []mainJobFact{flakyDeployJob}},
			want: mainVerdictDeterministic,
		},
		{
			name: "unverified cancelled job alongside flaky is deterministic",
			in:   mainRunPolicyInput{wfKey: "ci.yml", run: ciRun, jobs: []mainJobFact{flakyJob, unverifiedCancelJob}},
			want: mainVerdictDeterministic,
		},
		{
			name: "standalone cancelled deploy job is deterministic",
			in:   mainRunPolicyInput{wfKey: "ci.yml", run: cancelRun, jobs: []mainJobFact{cancelDeployJob}},
			want: mainVerdictDeterministic,
		},
		{
			name: "standalone cancelled deploy workflow with no jobs is deterministic",
			in:   mainRunPolicyInput{wfKey: "deploy.yml", run: cancelDeployRun},
			want: mainVerdictDeterministic,
		},
		{
			name: "standalone cancelled non-deploy job reruns",
			in:   mainRunPolicyInput{wfKey: "ci.yml", run: cancelRun, jobs: []mainJobFact{cancelJob}},
			want: mainVerdictCancelled,
		},
		{
			name: "advisories only clears main red",
			in:   mainRunPolicyInput{wfKey: "ci.yml", run: ciRun, jobs: []mainJobFact{advJob}},
			want: mainVerdictAdvisories,
		},
		{
			name: "failed run with no jobs falls back to deterministic",
			in:   mainRunPolicyInput{wfKey: "ci.yml", run: ciRun},
			want: mainVerdictDeterministic,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := decideMainRunVerdict(tc.in)
			if got.verdict != tc.want {
				t.Errorf("decideMainRunVerdict() verdict = %v (%q), want %v", got.verdict, got.reason, tc.want)
			}
		})
	}
}

// TestMainRecoveryAdvisoriesOnlyResolveCommentIsAccurate verifies Audit #7061:
// resolving a main-red task from an advisories-only fix commit does not falsely
// claim the failed run "succeeded".
func TestMainRecoveryAdvisoriesOnlyResolveCommentIsAccurate(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	af.add(480, "main", "aaaa480", "failure", "--- FAIL: TestBroken\nFAIL\tp\t0.02s\n🏁  Job failed\n", se.clockNow().Add(-15*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	issues := mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("expected 1 open issue, got %d", len(issues))
	}

	af.add(481, "main", "bbbb481", "failure", "", se.clockNow())
	af.mu.Lock()
	af.jobs[581] = []ActionJob{
		{ID: 48101, RunID: 581, Name: "validate", Status: "success"},
		{ID: 48102, RunID: 581, Name: advisoriesJob, Status: "failure"},
	}
	af.logs[48102] = "GO-2026-0001 called\n🏁  Job failed\n"
	af.mu.Unlock()
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	cs := issueComments(t, se, issues[0].Key)
	if len(cs) == 0 {
		t.Fatalf("expected closing comment on %s", issues[0].Key)
	}
	body := cs[len(cs)-1].Body
	if strings.Contains(body, "succeeded") {
		t.Errorf("advisories-only resolve comment falsely claimed run succeeded: %q", body)
	}
	if !strings.Contains(body, "passed all non-advisories jobs") || !strings.Contains(body, advisoriesJob) {
		t.Errorf("advisories-only resolve comment missing accurate explanation: %q", body)
	}
}

// TestMainRecoveryPermanentWriteRefusalThrottlesInsteadOfHotLooping verifies
// Audit #7061: when CreateIssue fails non-transiently (e.g. ErrForbidden for a
// viewer-only writer), checkMainRecovery throttles via NoWriterAt rather than
// returning workLeft=true and re-reading job logs on every pass.
func TestMainRecoveryPermanentWriteRefusalThrottlesInsteadOfHotLooping(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	viewer := se.user("viewer_writer", false)
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO project_members(project_id, user_id, role, created_at) VALUES (?, ?, 'viewer', 0)`, se.p.ID, viewer.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, merge_sha, merged_at, armed_by, created_at, updated_at)
		VALUES (?, 'me/app', 998, 'p', 'merged', 'main', 'feat', 'aaaa490', 'aaaa490', 100, ?, 100, 100)`, se.f.ID, viewer.ID()); err != nil {
		t.Fatal(err)
	}

	af.add(490, "main", "aaaa490", "failure", "ERROR: build failed\n🏁  Job failed\n", se.clockNow().Add(-15*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	// Stored state should record NoWriterAt throttle instead of leaving the
	// workflow unthrottled to hot-loop on every pass.
	settingKey := mainRecoverySettingKey(se.f.ID, "me/app", "main")
	raw, err := se.s.serverSetting(se.ctx, se.s.db.R, settingKey)
	if err != nil || !strings.Contains(raw, `"no_writer_at"`) {
		t.Fatalf("non-transient CreateIssue refusal did not record NoWriterAt throttle: raw=%q err=%v", raw, err)
	}
	// A direct call within the 1h throttle window returns workLeft=false.
	if workLeft := se.s.checkMainRecovery(se.ctx, se.f, "me/app", nil); workLeft {
		t.Fatalf("throttled non-transient write refusal returned workLeft=true")
	}
}

// TestFormatMainRedDetailsNoStrayFenceWithoutExcerpt verifies Audit #7061:
// truncating a huge first job without an excerpt emits no stray closing code
// fence, truncating with an excerpt balances fences, and multi-job truncation
// enforces mainRecoveryDetailsMax with an accurate omitted-job count.
func TestFormatMainRedDetailsNoStrayFenceWithoutExcerpt(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	run := ActionRun{Index: 500, WorkflowID: "ci.yml", CommitSHA: "deadbeef1234"}

	// 1. Oversized first job with NO excerpt (many long test names).
	longTests := make([]string, 0, 2000)
	for i := range 2000 {
		longTests = append(longTests, "TestVeryLongNameNumber"+itoa(i)+"_extra_padding")
	}
	noExcerptOut := formatMainRedDetails("me/app", "main", []mainClassifiedRun{{
		wfKey: "ci.yml",
		run:   run,
		jobs:  []mainFailedJob{{RunIndex: 500, JobName: "test", Status: "failure", Tests: longTests}},
	}}, nil, "", now)
	if strings.Contains(noExcerptOut, "````") {
		t.Errorf("oversized first job without excerpt emitted stray code fence")
	}
	if len(noExcerptOut) > mainRecoveryDetailsMax {
		t.Errorf("no-excerpt details len = %d exceeds mainRecoveryDetailsMax (%d)", len(noExcerptOut), mainRecoveryDetailsMax)
	}

	// 2. Oversized first job WITH excerpt -> balanced code fences.
	withExcerptOut := formatMainRedDetails("me/app", "main", []mainClassifiedRun{{
		wfKey: "ci.yml",
		run:   run,
		jobs:  []mainFailedJob{{RunIndex: 500, JobName: "test", Status: "failure", Excerpt: strings.Repeat("err line\n", 5000)}},
	}}, nil, "", now)
	if n := strings.Count(withExcerptOut, "````"); n != 2 {
		t.Errorf("truncated excerpt fence count = %d, want 2 (balanced)", n)
	}

	// 3. Many jobs -> respects mainRecoveryDetailsMax and reports exact omitted count.
	manyJobs := make([]mainFailedJob, 0, 30)
	for i := range 30 {
		manyJobs = append(manyJobs, mainFailedJob{
			RunIndex: 500,
			JobName:  "shard-" + itoa(i),
			Status:   "failure",
			Excerpt:  strings.Repeat("x", 2500),
		})
	}
	multiOut := formatMainRedDetails("me/app", "main", []mainClassifiedRun{{
		wfKey: "ci.yml",
		run:   run,
		jobs:  manyJobs,
	}}, nil, "", now)
	if len(multiOut) > mainRecoveryDetailsMax {
		t.Errorf("multi-job details len = %d exceeds mainRecoveryDetailsMax (%d)", len(multiOut), mainRecoveryDetailsMax)
	}
	if !strings.Contains(multiOut, "more failed jobs omitted") {
		t.Errorf("multi-job details missing omitted count line:\n%s", multiOut[max(0, len(multiOut)-300):])
	}
}

// TestHasJobWordBoundaries pins word-boundary and camelCase token matching for
// deploy/release/delivery jobs (7481.4).
func TestHasJobWordBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"deploy", true},
		{"ci / deploy-prod", true},
		{"release.yml", true},
		{"deployment.yml", true},
		{"Deployment", true},
		{"deployProd", true},
		{"deployProd.yml", true},
		{"publish", true},
		{"publish-npm.yml", true},
		{"ship", true},
		{"shipIt", true},
		{"cd", true},
		{"cd.yml", true},
		{"ci-cd.yml", true},
		{"redeploy", true},
		{"predeploy", false},
		{"prerelease-check", false},
		{"backend-tests", false},
		{"display", false},
		{"membership", false},
		{"cdrom", false},
	} {
		if got := isDeployOrReleaseJob(tc.name); got != tc.want {
			t.Errorf("isDeployOrReleaseJob(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestMainRecoveryPendingNewerSHAPreservesBudgetAndOpenTask verifies c13047:
// while a newer SHA is pending (e.g. during an automatic or manual rerun), an
// older completed run on a different SHA must NOT delete the newer SHA's retry
// budget, overwrite its workflow state, or prematurely resolve its open task.
func TestMainRecoveryPendingNewerSHAPreservesBudgetAndOpenTask(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	sweep := func(advance time.Duration) {
		t.Helper()
		se.s.Wait()
		se.setClock(se.clockNow().Add(advance))
		se.s.noteCIActive(se.f.ID, "me/app")
		se.s.RecordCIHistory(se.ctx)
		se.s.Wait()
	}

	// Run #600 (SHA A) succeeded; Run #601 (SHA B) ended cancelled.
	af.add(600, "main", "aaaa600", "success", "all green\n", se.clockNow().Add(-30*time.Minute))
	af.add(601, "main", "bbbb601", "cancelled", "cancelled cleanly\n", se.clockNow().Add(-15*time.Minute))

	// Pass 1: Run #601 gets automatic rerun #1 and transitions to running.
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := af.rerun(); !slices.Equal(got, []int64{701}) {
		t.Fatalf("pass 1 reruns = %v, want [701]", got)
	}

	// Pass 2: while Run #601 is still running, Run #600 (success) is latestDone
	// and must NOT delete Run #601's retry budget.
	sweep(2 * time.Minute)

	// Run #601 ends cancelled again -> Pass 3 triggers automatic rerun #2.
	af.end(601, "cancelled")
	sweep(10 * time.Minute)
	if got := af.rerun(); !slices.Equal(got, []int64{701, 701}) {
		t.Fatalf("pass 3 reruns = %v, want [701 701]", got)
	}

	// Pass 4: while rerun #2 is running, Run #600 must STILL preserve budget.
	sweep(2 * time.Minute)

	// Run #601 ends cancelled a 3rd time -> cap (2) exhausted; must file task
	// and NOT trigger a 3rd rerun.
	af.end(601, "cancelled")
	sweep(10 * time.Minute)
	if got := af.rerun(); len(got) != 2 {
		t.Fatalf("rerun budget bypassed across pending passes: reruns = %v (want 2)", got)
	}
	issues := mainRedIssues(t, se)
	if len(issues) != 1 || issues[0].Status.Category == "done" {
		t.Fatalf("expected 1 open #ci-urgent task after exhaustion, got %+v", issues)
	}

	// Part B: manual rerun puts Run #601 back to running; older success #600
	// must NOT resolve SHA B's open task while #601 is still running.
	af.mu.Lock()
	for i := range af.runs {
		if af.runs[i].Index == 601 {
			af.runs[i].Status = "running"
		}
	}
	af.mu.Unlock()
	sweep(5 * time.Minute)
	issues = mainRedIssues(t, se)
	if len(issues) != 1 || issues[0].Status.Category == "done" {
		t.Fatalf("older passing run #600 falsely resolved open task while #601 was running: status=%q", issues[0].Status.Category)
	}

	// Part C: on a second workflow, an older failure must NOT overwrite a newer
	// pending SHA's retry budget either.
	af.add(610, "main", "cccc610", "failure", "ERROR: old failure\n🏁  Job failed\n", se.clockNow().Add(-20*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "alt.yml"
	af.mu.Unlock()
	af.add(611, "main", "dddd611", "cancelled", "cancelled cleanly\n", se.clockNow().Add(-10*time.Minute))
	af.mu.Lock()
	af.runs[len(af.runs)-1].WorkflowID = "alt.yml"
	af.mu.Unlock()

	sweep(5 * time.Minute) // rerun 1 of #611
	sweep(2 * time.Minute) // #611 running while #610 (failure) is latestDone
	af.end(611, "cancelled")
	sweep(10 * time.Minute) // rerun 2 of #611
	sweep(2 * time.Minute)  // #611 running again
	af.end(611, "cancelled")
	sweep(10 * time.Minute) // exhausted
	var altReruns int
	for _, id := range af.rerun() {
		if id == 711 {
			altReruns++
		}
	}
	if altReruns != mainRecoveryMaxReruns {
		t.Fatalf("older failure overwrote newer pending SHA budget: alt.yml reruns = %d, want %d", altReruns, mainRecoveryMaxReruns)
	}
}

// TestMainRecoveryLongLogWithManyErrorsPreservesTerminalLine verifies c13048:
// when a job log contains more distinct error lines than failingExcerpt's line
// limit (>60), the terminal failure line is still preserved and secrets remain
// redacted in the filed task.
func TestMainRecoveryLongLogWithManyErrorsPreservesTerminalLine(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	var sb strings.Builder
	for i := range 90 {
		sb.WriteString("ERROR: verbose compiler step ")
		sb.WriteString(itoa(i))
		sb.WriteString(" " + strings.Repeat("w", 40) + "\n")
	}
	tokVal := "redacted_" + "bearer_" + "fixture_90"
	sb.WriteString("ERROR: Auth" + "orization: " + "Bear" + "er " + tokVal + "\n")
	sb.WriteString("ERROR: TERMINAL_BUILD_FAILURE_AFTER_90_LINES exit code 1\n")
	sb.WriteString("🏁  Job failed\n")

	af.add(620, "main", "aaaa620", "failure", sb.String(), se.clockNow().Add(-10*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	issues := mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("expected 1 issue, got %d", len(issues))
	}
	if !strings.Contains(issues[0].Description, "TERMINAL_BUILD_FAILURE_AFTER_90_LINES") {
		t.Errorf("excerpt after 90 distinct ERROR lines dropped terminal error:\n%s", issues[0].Description)
	}
	if strings.Contains(issues[0].Description, tokVal) {
		t.Errorf("secret leaked in tail excerpt")
	}
}

// TestMainRecoveryRestoreUrgentLabelFailureDoesNotSettle verifies c13049: if
// restoring the ci-urgent label on an existing open task fails, the failure
// update is NOT settled (no partial comment without label, NotedSHA not set)
// and retries once the writer can edit the issue.
func TestMainRecoveryRestoreUrgentLabelFailureDoesNotSettle(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	se.s.Forges = af

	// File initial open task on SHA 1, then remove ci-urgent (as resolution fallback does).
	af.add(630, "main", "aaaa630", "failure", "ERROR: first break\n🏁  Job failed\n", se.clockNow().Add(-30*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	issues := mainRedIssues(t, se)
	if len(issues) != 1 {
		t.Fatalf("expected 1 open issue, got %d", len(issues))
	}
	key := issues[0].Key
	if _, err := se.s.UpdateIssue(se.ctx, se.admin, key, IssuePatch{RemLabels: []string{CIUrgentLabel}}); err != nil {
		t.Fatal(err)
	}

	// Select a viewer-only writer for SHA 2: AddComment would succeed, but
	// UpdateIssue (to restore ci-urgent) fails with ErrForbidden.
	viewer := se.user("viewer_c13049", false)
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO project_members(project_id, user_id, role, created_at) VALUES (?, ?, 'viewer', 0)`, se.p.ID, viewer.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, merge_sha, merged_at, armed_by, created_at, updated_at)
		VALUES (?, 'me/app', 997, 'p', 'merged', 'main', 'feat', 'bbbb631', 'bbbb631', 100, ?, 100, 100)`, se.f.ID, viewer.ID()); err != nil {
		t.Fatal(err)
	}

	af.add(631, "main", "bbbb631", "failure", "ERROR: second break\n🏁  Job failed\n", se.clockNow().Add(-10*time.Minute))
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(10 * time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	// Must NOT have settled or posted an orphan comment while ci-urgent is missing.
	got, err := se.s.GetIssue(se.ctx, se.admin, key)
	if err != nil {
		t.Fatal(err)
	}
	if hasIssueLabel(got, CIUrgentLabel) {
		t.Fatalf("viewer unexpectedly added %q label", CIUrgentLabel)
	}
	if cs := issueComments(t, se, key); len(cs) != 0 {
		t.Fatalf("partial comment posted even though restoring %q failed: %+v", CIUrgentLabel, cs)
	}
	settingKey := mainRecoverySettingKey(se.f.ID, "me/app", "main")
	raw, err := se.s.serverSetting(se.ctx, se.s.db.R, settingKey)
	if err != nil || strings.Contains(raw, `"settled":true`) || !strings.Contains(raw, `"no_writer_at"`) {
		t.Fatalf("workflow should be throttled (not settled) when restoring ci-urgent fails: raw=%q err=%v", raw, err)
	}

	// Grant editor role and advance past throttle -> retry restores ci-urgent,
	// posts the update comment, and settles.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE project_members SET role = 'editor' WHERE project_id = ? AND user_id = ?`, se.p.ID, viewer.ID()); err != nil {
		t.Fatal(err)
	}
	se.s.noteCIActive(se.f.ID, "me/app")
	se.setClock(se.clockNow().Add(mainRecoveryNoWriterRetry + 5*time.Minute))
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	got, err = se.s.GetIssue(se.ctx, se.admin, key)
	if err != nil {
		t.Fatal(err)
	}
	if !hasIssueLabel(got, CIUrgentLabel) {
		t.Fatalf("retry after granting editor role did not restore %q label", CIUrgentLabel)
	}
	if cs := issueComments(t, se, key); len(cs) != 1 || !strings.Contains(cs[0].Body, "#631") {
		t.Fatalf("retry did not post #631 failure update comment: %+v", cs)
	}
}

// TestMainRecoveryLargeRecoveryNotesStayWithinCommentLimit verifies c13050:
// oversized recovery notes (e.g. hundreds of long flaky test names) and large
// run reference lists stay within mainRecoveryDetailsMax so AddComment never
// fails with "comment is too long".
func TestMainRecoveryLargeRecoveryNotesStayWithinCommentLimit(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	now := se.clockNow()

	var manyFlakes []string
	for i := range 200 {
		manyFlakes = append(manyFlakes, "TestExtremelyVerboseFlakyTestNameNumber_"+itoa(i)+"_"+strings.Repeat("x", 260))
	}
	run := ActionRun{Index: 640, WorkflowID: "ci.yml", CommitSHA: "aaaa640"}
	cr := mainClassifiedRun{
		wfKey:   "ci.yml",
		run:     run,
		verdict: mainVerdictFlaky,
		reason:  "known flaky test(s): " + joinAnd(manyFlakes),
		jobs:    []mainFailedJob{{RunIndex: 640, JobName: "test", Status: "failure", Excerpt: "FAIL"}},
	}
	wfStates := map[string]*mainWorkflowState{"ci.yml": {SHA: "aaaa640", Reruns: 2}}
	details := formatMainRedDetails("me/app", "main", []mainClassifiedRun{cr}, wfStates, "", now)
	if len(details) > mainRecoveryDetailsMax {
		t.Fatalf("details with 200 long flaky test names len = %d exceeds mainRecoveryDetailsMax (%d)", len(details), mainRecoveryDetailsMax)
	}
	if !strings.Contains(details, "FAIL") {
		t.Errorf("oversized recovery notes starved out job excerpt:\n%s", details[max(0, len(details)-300):])
	}

	// Verify fileOrUpdateMainRedTask can post this update as a comment on an
	// open task without hitting maxCommentLen.
	made, err := se.s.CreateIssue(se.ctx, &Actor{User: se.admin.User, TextAgent: "waypoint"}, IssueInput{
		Project:  se.p.Key,
		Type:     "bug",
		Priority: "urgent",
		Labels:   []string{"ci", CIUrgentLabel},
		Title:    mainRedTaskTitle("me/app", "main"),
	})
	if err != nil {
		t.Fatal(err)
	}
	st := mainRecoveryState{
		IssueKey:  made.Key,
		Workflows: wfStates,
	}
	if out := se.s.fileOrUpdateMainRedTask(se.ctx, se.f, "me/app", "main", []mainClassifiedRun{cr}, "", &st); out != mainTaskSettled {
		t.Fatalf("fileOrUpdateMainRedTask returned %v, want mainTaskSettled", out)
	}
	if cs := issueComments(t, se, made.Key); len(cs) != 1 {
		t.Fatalf("expected 1 update comment, got %d", len(cs))
	}

	// Many runs in runRefs also stay bounded within mainRecoveryDetailsMax.
	var manyRuns []mainClassifiedRun
	for i := range 150 {
		r := ActionRun{
			Index:      int64(700 + i),
			WorkflowID: "workflow-" + itoa(i) + "-" + strings.Repeat("w", 40) + ".yml",
			CommitSHA:  "sha" + itoa(i) + "00000",
			HTMLURL:    "https://forge.example/me/app/actions/runs/" + itoa(700+i),
		}
		manyRuns = append(manyRuns, mainClassifiedRun{
			wfKey:   r.WorkflowID,
			run:     r,
			verdict: mainVerdictDeterministic,
			reason:  "deterministic failure",
			jobs:    []mainFailedJob{{RunIndex: r.Index, JobName: "build", Status: "failure", Excerpt: "err"}},
		})
	}
	manyOut := formatMainRedDetails("me/app", "main", manyRuns, nil, "", now)
	if len(manyOut) > mainRecoveryDetailsMax {
		t.Fatalf("details with 150 runs len = %d exceeds mainRecoveryDetailsMax (%d)", len(manyOut), mainRecoveryDetailsMax)
	}
}

type countingDefaultBranchForge struct {
	*baseFaultForge
	defBranch string
	noRetry   bool
	defCalls  int
	jobCalls  int
	logCalls  int
}

func (c *countingDefaultBranchForge) CanRetryChecks(ctx context.Context, f *Forge) (bool, error) {
	if c.noRetry {
		return false, nil
	}
	return c.baseFaultForge.CanRetryChecks(ctx, f)
}

func (c *countingDefaultBranchForge) DefaultBranch(ctx context.Context, f *Forge, repo string) (string, error) {
	c.mu.Lock()
	c.defCalls++
	b := c.defBranch
	c.mu.Unlock()
	return b, nil
}

func (c *countingDefaultBranchForge) ActionJobs(ctx context.Context, f *Forge, repo string, runID int64) ([]ActionJob, error) {
	c.mu.Lock()
	c.jobCalls++
	c.mu.Unlock()
	return c.baseFaultForge.ActionJobs(ctx, f, repo, runID)
}

func (c *countingDefaultBranchForge) ActionJobLog(ctx context.Context, f *Forge, repo string, jobID int64) (string, error) {
	c.mu.Lock()
	c.logCalls++
	c.mu.Unlock()
	return c.baseFaultForge.ActionJobLog(ctx, f, repo, jobID)
}

// TestMainRecoveryUsesCachedDefaultBranchAndFiltersByBranch verifies 7481.5:
// mainRecoveryDefaultBranch uses cached ci_default_branch before calling the
// live forge API, and mainPushRuns only loads default-branch push runs.
func TestMainRecoveryUsesCachedDefaultBranchAndFiltersByBranch(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	base := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	cf := &countingDefaultBranchForge{baseFaultForge: base, defBranch: "main"}
	se.s.Forges = cf

	base.add(650, "main", "aaaa650", "success", "ok\n", se.clockNow().Add(-10*time.Minute))
	base.add(651, "wp-queue/p1", "bbbb651", "failure", "ERROR: queue fail\n", se.clockNow().Add(-5*time.Minute))
	base.add(652, "feature/other", "cccc652", "failure", "ERROR: feat fail\n", se.clockNow().Add(-4*time.Minute))

	// First pass populates ci_default_branch cache via recordDefaultBranch.
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()

	cf.mu.Lock()
	callsAfterFirst := cf.defCalls
	cf.mu.Unlock()

	// Direct checkMainRecovery pass must hit cached ci_default_branch with zero
	// live DefaultBranch calls.
	if workLeft := se.s.checkMainRecovery(se.ctx, se.f, "me/app", nil); workLeft {
		t.Fatalf("green main pass returned workLeft=true")
	}
	cf.mu.Lock()
	callsAfterSecond := cf.defCalls
	cf.mu.Unlock()
	if callsAfterSecond != callsAfterFirst {
		t.Fatalf("checkMainRecovery made live DefaultBranch call despite populated cache: %d -> %d", callsAfterFirst, callsAfterSecond)
	}
	runs, err := se.s.mainPushRuns(se.ctx, se.f.ID, "me/app", "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].Index != 650 || runs[0].PrettyRef != "main" {
		t.Fatalf("mainPushRuns should load only default-branch runs, got %+v", runs)
	}
}

// TestMainRecoveryBaseFaultAskedSettlesWithoutPollingOrDuplicateTask verifies
// 7481.6: once checkBaseFaults files a runner-fault task and marks the branch
// baseFaultAsked (forge cannot retry), checkMainRecovery settles without
// holding workLeft=true, polling job logs on later passes, or filing a
// duplicate #ci-urgent task after 24h.
func TestMainRecoveryBaseFaultAskedSettlesWithoutPollingOrDuplicateTask(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	base := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	cf := &countingDefaultBranchForge{baseFaultForge: base, defBranch: "main", noRetry: true}
	se.s.Forges = cf

	base.add(660, "main", "aaaa660", "failure", dnsCheckoutLog, se.clockNow().Add(-10*time.Minute))

	// Pass 1: checkBaseFaults records baseFaultAsked and files its runner-fault
	// task; checkMainRecovery settles without filing a duplicate #ci-urgent task.
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("pass 1 filed duplicate #ci-urgent task for baseFaultAsked run: %d", len(got))
	}

	cf.mu.Lock()
	jobsBefore := cf.jobCalls
	logsBefore := cf.logCalls
	cf.mu.Unlock()

	// Pass 2 (within 24h): must return workLeft=false and not re-read jobs/logs.
	if workLeft := se.s.checkMainRecovery(se.ctx, se.f, "me/app", nil); workLeft {
		t.Fatalf("baseFaultAsked run kept workLeft=true on pass 2")
	}
	cf.mu.Lock()
	jobsAfter := cf.jobCalls
	logsAfter := cf.logCalls
	cf.mu.Unlock()
	if jobsAfter != jobsBefore || logsAfter != logsBefore {
		t.Fatalf("settled baseFaultAsked run polled forge again: jobs %d->%d logs %d->%d", jobsBefore, jobsAfter, logsBefore, logsAfter)
	}

	// Pass 3 (past 24h baseFaultWindow): must STILL not poll or file a duplicate
	// #ci-urgent task.
	se.setClock(se.clockNow().Add(baseFaultWindow + time.Hour))
	se.s.noteCIActive(se.f.ID, "me/app")
	se.s.RecordCIHistory(se.ctx)
	se.s.Wait()
	if got := mainRedIssues(t, se); len(got) != 0 {
		t.Fatalf("after 24h, baseFaultAsked run filed duplicate #ci-urgent task: %d", len(got))
	}
	cf.mu.Lock()
	jobsAfter24h := cf.jobCalls
	logsAfter24h := cf.logCalls
	cf.mu.Unlock()
	if jobsAfter24h != jobsAfter || logsAfter24h != logsAfter {
		t.Fatalf("settled baseFaultAsked run polled forge after 24h: jobs %d->%d logs %d->%d", jobsAfter, jobsAfter24h, logsAfter, logsAfter24h)
	}
}

type failingDefaultBranchForge struct {
	*baseFaultForge
	defCalls int
}

func (f *failingDefaultBranchForge) DefaultBranch(ctx context.Context, forge *Forge, repo string) (string, error) {
	f.mu.Lock()
	f.defCalls++
	f.mu.Unlock()
	return "", ErrNotFound
}

// TestMainRecoveryIdleRepoWithoutCachedDefaultBranchStaysIdle verifies that an
// idle repo with no push runs, no recovery state, and no cached default branch
// returns workLeft=false without calling DefaultBranch (keeping idle-repo
// backoff intact; TestCIHistoryIdleRepos).
func TestMainRecoveryIdleRepoWithoutCachedDefaultBranchStaysIdle(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	base := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
	ff := &failingDefaultBranchForge{baseFaultForge: base}
	se.s.Forges = ff

	if workLeft := se.s.checkMainRecovery(se.ctx, se.f, "me/app", nil); workLeft {
		t.Fatalf("idle repo with no push runs and uncached default branch returned workLeft=true")
	}
	ff.mu.Lock()
	calls := ff.defCalls
	ff.mu.Unlock()
	if calls != 0 {
		t.Fatalf("idle repo made %d live DefaultBranch calls, want 0", calls)
	}
}

// TestMainRecoveryDoesNotAutoRerunDeploymentWorkflowVariants verifies 7481.4:
// cancelled runs on deployment-style workflows (deployment.yml, deployProd.yml,
// publish.yml, ship.yml, cd.yml) are NEVER auto-rerun and instead file a
// #ci-urgent task.
func TestMainRecoveryDoesNotAutoRerunDeploymentWorkflowVariants(t *testing.T) {
	for i, wf := range []string{"deployment.yml", "deployProd.yml", "publish.yml", "ship.yml", "cd.yml"} {
		t.Run(wf, func(t *testing.T) {
			se := newShipEnv(t, "forgejo")
			af := &baseFaultForge{shipForge: se.sg, jobs: map[int64][]ActionJob{}, logs: map[int64]string{}}
			se.s.Forges = af

			idx := int64(670 + i)
			af.add(idx, "main", "aaaa67"+itoa(i), "cancelled", "cancelled cleanly\n", se.clockNow().Add(-10*time.Minute))
			af.mu.Lock()
			af.runs[len(af.runs)-1].WorkflowID = wf
			af.mu.Unlock()

			se.s.RecordCIHistory(se.ctx)
			se.s.Wait()

			if got := af.rerun(); len(got) != 0 {
				t.Fatalf("workflow %q was auto-rerun (%v), want 0 reruns", wf, got)
			}
			if issues := mainRedIssues(t, se); len(issues) != 1 {
				t.Fatalf("workflow %q expected 1 #ci-urgent task, got %d", wf, len(issues))
			}
		})
	}
}

// TestRedactCIExcerptCoversCommonSecretsAndPreservesDiagnostics verifies
// 7481.3: Go %v header dumps, JSON/YAML key-value pairs, PEM private-key blocks
// (complete and truncated), modern token prefixes, JWTs, userinfo HTTP URLs,
// and secret URL query params are scrubbed before truncation while benign
// diagnostics like "got authorized=false want authorized=true" and non-secret
// URL paths remain intact.
func TestRedactCIExcerptCoversCommonSecretsAndPreservesDiagnostics(t *testing.T) {
	// Construct synthetic fixtures at runtime so static gitleaks scans never
	// flag test data.
	bearerVal := "abc123" + "def456"
	jsonPass := "hunter2" + "jsonpw"
	yamlTok := "yaml_tok_" + "secret99"
	pemBody := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcw" + "ggSjAgEAAoIBAQCtest"
	pemShortTail := "AgMB" + "AAE=="
	ghFine := "github_" + "pat_" + strings.Repeat("a", 24)
	slackTok := "xox" + "b-" + strings.Repeat("1", 12) + "-" + strings.Repeat("b", 12)
	googleKey := "AI" + "za" + strings.Repeat("c", 35)
	npmTok := "npm" + "_" + strings.Repeat("d", 24)
	jwtTok := "eyJ" + strings.Repeat("e", 14) + ".eyJ" + strings.Repeat("f", 14) + "." + strings.Repeat("g", 14)
	hexTok := "0123456789abcdef0123456789abcdef01234567"
	commitSHA := "fedcba9876543210fedcba9876543210fedcba98"

	input := strings.Join([]string{
		"ERROR: headers map[Auth" + "orization:[Bear" + "er " + bearerVal + "]]",
		`ERROR: body {"pass` + `word":"` + jsonPass + `","ok":true}`,
		"ERROR: tok" + "en: " + yamlTok,
		"-----BEGIN " + "PRIVATE KEY-----",
		pemBody,
		pemShortTail,
		"-----END " + "PRIVATE KEY-----",
		"ERROR: extra " + ghFine + " " + slackTok + " " + googleKey + " " + npmTok + " " + jwtTok,
		"ERROR: clone https://" + hexTok + "@git.example.com/me/app.git",
		"ERROR: query https://api.example.com/v1/runs?tok" + "en=" + yamlTok + "&page=2",
		"ERROR: got authorized=false want authorized=true has_token=false",
		"ERROR: link https://git.jmann.me/Jess/waypoint/pulls/974 commit " + commitSHA,
	}, "\n")

	got := redactCIExcerpt(input)
	for _, secret := range []string{bearerVal, jsonPass, yamlTok, pemBody, pemShortTail, ghFine, slackTok, googleKey, npmTok, jwtTok, hexTok} {
		if strings.Contains(got, secret) {
			t.Errorf("secret %q leaked in redactCIExcerpt output:\n%s", secret, got)
		}
	}
	for _, keep := range []string{
		"got authorized=false want authorized=true has_token=false",
		"https://git.jmann.me/Jess/waypoint/pulls/974",
		"commit " + commitSHA,
		"https://api.example.com/v1/runs?token=" + redact.Placeholder + "&page=2",
	} {
		if !strings.Contains(got, keep) {
			t.Errorf("benign diagnostic %q was unexpectedly modified:\n%s", keep, got)
		}
	}

	// Verify mainRecoveryLogExcerpt scrubs PEM blocks and secrets BEFORE
	// line-length / excerpt truncation so a truncated tail never leaks body lines.
	var big strings.Builder
	big.WriteString("ERROR: -----BEGIN " + "PRIVATE KEY-----\n")
	for range 30 {
		big.WriteString(pemBody + "\n")
	}
	big.WriteString(pemShortTail + "\n")
	big.WriteString("-----END " + "PRIVATE KEY-----\n")
	big.WriteString("ERROR: " + strings.Repeat("a", 380) + " " + ghFine + "\n")
	big.WriteString("ERROR: FINAL_MARKER\n")
	ex := mainRecoveryLogExcerpt(big.String(), mainRecoveryExcerptMax)
	if strings.Contains(ex, pemBody) || strings.Contains(ex, pemShortTail) || strings.Contains(ex, ghFine) || strings.Contains(ex, "github_pat_") {
		t.Errorf("mainRecoveryLogExcerpt leaked secret across truncation boundary:\n%s", ex)
	}
	if !strings.Contains(ex, "FINAL_MARKER") {
		t.Errorf("mainRecoveryLogExcerpt dropped FINAL_MARKER:\n%s", ex)
	}
}
