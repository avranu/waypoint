package core

import (
	"slices"
	"strings"
	"testing"
	"time"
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

	// 1. Deploy failure (like JobHunt #2683 camoucat fetch exit 1): no rerun,
	// immediately files #ci-urgent task with deploy job & log excerpt.
	deployLog := "#14 [6/8] RUN camoucat fetch\n#14 ERROR: process \"/bin/sh -c camoucat fetch\" did not complete successfully: exit code: 1\n##[error]Process completed with exit code 1.\n🏁  Job failed\n"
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
	if !strings.Contains(iss.Description, "deploy") || !strings.Contains(iss.Description, "camoucat fetch") {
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
