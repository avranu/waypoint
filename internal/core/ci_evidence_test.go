package core

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/db"
	"git.jmann.me/claude/waypoint/internal/testevidence"
)

// evidenceLog is a job log ending in p's evidence lines.
func evidenceLog(t *testing.T, p *testevidence.Payload) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("ok  \tgit.jmann.me/claude/waypoint/internal/x\t1.2s\n")
	if err := testevidence.Encode(&b, p); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// The history pass reads each backend shard's evidence once: test results,
// the shards' coverage merged into the commit's, the suppression ledger;
// a job kind whose logs carry none stops being read after three; and the
// readers see flaky tests, coverage and suppressions (WP-704).
func TestCIEvidence(t *testing.T) {
	e := newEnv(t)
	e.setClock(time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC))
	p := e.project(e.admin, "Alpha", "kanban")
	a, _, cl := newAPIFake(t, "forgejo")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Forges = cl
	f, err = e.s.forgeByID(e.ctx, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.s.db.W.ExecContext(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID)
	a.setReply("GET /repos/acme/app", map[string]any{"default_branch": "main"})

	runJobs := map[int64][]map[string]any{}
	job := func(task, run int64, name, event, ref, sha, title string, end time.Duration, log string) {
		t.Helper()
		tier := ""
		if draftTitle(title) {
			tier = ciDraftTier
		}
		exec(`INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at)
			VALUES (?, 'acme/app', ?, ?, 'ci.yml', ?, ?, ?, ?, ?, 'success', ?, ?)`, f.ID, task, run, name, event, ref, sha, tier,
			e.clockNow().Add(end-time.Minute).UnixMilli(), e.clockNow().Add(end).UnixMilli())
		runJobs[run] = append(runJobs[run], map[string]any{"id": 1000 + task, "run_id": 5000 + run, "name": name, "task_id": task, "status": "success"})
		a.setReply(fmt.Sprintf("GET /repos/acme/app/actions/runs?run_number=%d&limit=1", run), map[string]any{"workflow_runs": []map[string]any{{"id": 5000 + run, "index_in_repo": run}}})
		a.setReply(fmt.Sprintf("GET /repos/acme/app/actions/runs/%d/jobs", 5000+run), runJobs[run])
		a.setReply(fmt.Sprintf("GET /repos/acme/app/actions/jobs/%d/logs", 1000+task), log)
	}
	file := func(hit byte) []testevidence.File {
		return []testevidence.File{
			{Path: "internal/x/a.go", Stmts: []int{2, 3}, Hit: []byte{hit}},
			{Path: "internal/y/b.go", Stmts: []int{5}, Hit: []byte{0}},
		}
	}
	nosec := testevidence.Suppression{Kind: testevidence.NoSec, Rules: []string{"G304"}, Path: "internal/x/a.go", Line: 10, Code: "os.ReadFile(p)", Reason: "p is ours"}
	nolint := testevidence.Suppression{Kind: testevidence.NoLint, Path: "internal/y/b.go", Line: 3, Code: "x := 1"}

	job(1, 10, "backend shard (1)", "push", "main", "aaaa111", "Merge", -30*time.Minute, evidenceLog(t, &testevidence.Payload{V: 1, Shard: "1/2",
		Tests: []testevidence.Test{{Package: "internal/x", Name: "TestA", Outcome: "pass", Ms: 1200}, {Package: "internal/x", Name: "TestFlaky", Outcome: "fail", Ms: 30}},
		Cover: file(1), Suppressions: []testevidence.Suppression{nosec}, ScannedSuppressions: true}))
	job(2, 10, "backend shard (2)", "push", "main", "aaaa111", "Merge", -29*time.Minute, evidenceLog(t, &testevidence.Payload{V: 1, Shard: "2/2",
		Tests: []testevidence.Test{{Package: "internal/x", Name: "TestFlaky", Outcome: "pass", Ms: 40}, {Package: "internal/y", Name: "TestB", Outcome: "fail", Ms: 5}},
		Cover: file(2)}))
	for i := int64(0); i < 4; i++ {
		job(20+i, 10, "lint", "push", "main", "aaaa111", "Merge", time.Duration(-28+i)*time.Minute, "golangci-lint: 0 issues\n")
	}
	job(30, 11, "backend shard (1)", "pull_request", "feature", "bbbb222", "WIP: Try", -20*time.Minute, evidenceLog(t, &testevidence.Payload{V: 1, Shard: "1/2",
		Tests: []testevidence.Test{{Package: "internal/y", Name: "TestB", Outcome: "fail", Ms: 6}}, Cover: file(0)}))
	job(31, 12, "backend shard (2)", "pull_request", "feature", "bbbb222", "Try", -19*time.Minute, "wp-evidence v1 1/1 AAAA\n")
	job(32, 12, "backend shard (1)", "pull_request", "feature", "bbbb222", "Try", -time.Minute, evidenceLog(t, &testevidence.Payload{V: 1}))

	if err := e.s.readCIEvidence(e.ctx, f, "acme/app"); err != nil {
		t.Fatal(err)
	}
	verdict := func(task int64) any {
		t.Helper()
		var v *int
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT evidence FROM ci_jobs WHERE task_id = ?`, task).Scan(&v); err != nil {
			t.Fatal(err)
		}
		if v == nil {
			return nil
		}
		return *v
	}
	want := map[int64]any{1: evidenceKept, 2: evidenceKept, 20: evidenceNone, 21: evidenceNone, 22: evidenceNone, 23: evidenceSkipped, 30: evidenceKept, 31: evidenceUnreadable, 32: nil}
	for task, w := range want {
		if got := verdict(task); got != w {
			t.Errorf("task %d: evidence = %v, want %v", task, got, w)
		}
	}
	if c := a.call("GET", "/repos/acme/app/actions/jobs/1023/logs"); c != nil {
		t.Error("the fourth lint log was read; after three without evidence it should be skipped")
	}

	n := len(a.allCalls())
	if err := e.s.readCIEvidence(e.ctx, f, "acme/app"); err != nil {
		t.Fatal(err)
	}
	if got := len(a.allCalls()); got != n {
		t.Errorf("second pass made %d forge calls, want none", got-n)
	}

	tests, err := e.s.CITests(e.ctx, e.admin, CITestsInput{Repo: "acme/app"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tests.Flaky) != 1 || tests.Flaky[0].Name != "TestFlaky" || tests.Flaky[0].Score != 1 || tests.Flaky[0].Fails != 1 || tests.Flaky[0].Runs != 2 {
		t.Errorf("flaky = %+v, want TestFlaky with score 1 (1 fail, 2 runs)", tests.Flaky)
	}
	if len(tests.Failing) != 1 || tests.Failing[0].Name != "TestB" || tests.Failing[0].Fails != 1 || tests.Failing[0].OtherRefs != 1 || tests.Failing[0].LastPass != nil {
		t.Errorf("failing = %+v, want TestB, 1 fail, 1 elsewhere", tests.Failing)
	}
	if len(tests.Slow) == 0 || tests.Slow[0].Name != "TestA" || tests.Slow[0].AvgMs != 1200 {
		t.Errorf("slow = %+v, want TestA first at 1200ms", tests.Slow)
	}
	if tests.Jobs != 3 || tests.Tests != 3 {
		t.Errorf("jobs %d tests %d, want 3 and 3", tests.Jobs, tests.Tests)
	}
	pk, err := e.s.CITests(e.ctx, e.admin, CITestsInput{Repo: "acme/app", View: "slow", Package: "internal/y"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pk.Slow) != 0 || pk.Flaky != nil || pk.Tests != 1 {
		t.Errorf("package internal/y, slow: %+v, want no passing tests and only TestB counted", pk)
	}

	cov, err := e.s.CICoverage(e.ctx, e.admin, CICoverageInput{})
	if err != nil {
		t.Fatal(err)
	}
	if cov.SHA != "aaaa111" || !cov.Complete || cov.Stmts != 10 || cov.Covered != 5 || !cov.OnDefault {
		t.Errorf("coverage = %+v, want aaaa111 complete, 5 of 10", cov)
	}
	if len(cov.Rows) != 2 || cov.Rows[0].Path != "internal/x" || cov.Rows[0].Covered != 5 || cov.Rows[1].Covered != 0 {
		t.Errorf("rows = %+v, want internal/x 5/5 and internal/y 0/5", cov.Rows)
	}
	pr, err := e.s.CICoverage(e.ctx, e.admin, CICoverageInput{SHA: "bbbb", Path: "internal/x"})
	if err != nil {
		t.Fatal(err)
	}
	if pr.Complete || pr.Covered != 0 || pr.Stmts != 5 || len(pr.Rows) != 1 || pr.Rows[0].Path != "internal/x/a.go" {
		t.Errorf("PR coverage of internal/x = %+v, want partial, a.go 0 of 5", pr)
	}
	if _, err := e.s.CICoverage(e.ctx, e.admin, CICoverageInput{SHA: "cccc"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown sha: err = %v, want not found", err)
	}

	sup, err := e.s.CISuppressions(e.ctx, e.admin, CISuppressionsInput{})
	if err != nil {
		t.Fatal(err)
	}
	if sup.Count != 1 || len(sup.Added) != 0 || len(sup.Removed) != 0 || sup.NoReason != 0 {
		t.Errorf("first scan: %+v, want 1, none added or removed", sup)
	}
	e.setClock(e.clockNow().Add(time.Hour))
	job(40, 13, "backend shard (1)", "push", "main", "cccc333", "Merge", -10*time.Minute, evidenceLog(t, &testevidence.Payload{V: 1, Shard: "1/2",
		Tests: []testevidence.Test{{Package: "internal/y", Name: "TestB", Outcome: "pass", Ms: 5}},
		Cover: []testevidence.File{
			{Path: "internal/x/a.go", Stmts: []int{2, 3}, Hit: []byte{1}},
			{Path: "internal/x/sub/c.go", Stmts: []int{4}, Hit: []byte{0}},
		},
		Suppressions: []testevidence.Suppression{nolint}, ScannedSuppressions: true}))
	if err := e.s.readCIEvidence(e.ctx, f, "acme/app"); err != nil {
		t.Fatal(err)
	}
	sup, err = e.s.CISuppressions(e.ctx, e.admin, CISuppressionsInput{All: true})
	if err != nil {
		t.Fatal(err)
	}
	if sup.Count != 1 || sup.NoReason != 1 || len(sup.Added) != 1 || sup.Added[0].Kind != "nolint" || len(sup.Removed) != 1 || sup.Removed[0].Path != "internal/x/a.go" || len(sup.Scans) != 2 {
		t.Errorf("second scan: %+v, want the nolint added, the nosec removed", sup)
	}
	exec(`INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, status, created_at) VALUES (?, 'acme/app', 9, 'ci.yml', 'push', 'main', 'aaaa000', 'success', ?)`,
		f.ID, e.clockNow().Add(-3*time.Hour).UnixMilli())
	job(41, 9, "backend shard (1)", "push", "main", "aaaa000", "Merge", -5*time.Minute, evidenceLog(t, &testevidence.Payload{V: 1, Shard: "1/2",
		Suppressions: []testevidence.Suppression{nosec}, ScannedSuppressions: true}))
	if err := e.s.readCIEvidence(e.ctx, f, "acme/app"); err != nil {
		t.Fatal(err)
	}
	sup, err = e.s.CISuppressions(e.ctx, e.admin, CISuppressionsInput{All: true})
	if err != nil {
		t.Fatal(err)
	}
	if sup.SHA != "cccc333" || sup.Count != 1 || len(sup.All) != 1 || sup.All[0].Kind != "nolint" || len(sup.Scans) != 3 {
		t.Errorf("after an older commit's late scan: %+v, want the ledger still at cccc333 (the nolint only), 3 scans", sup)
	}

	sub, err := e.s.CICoverage(e.ctx, e.admin, CICoverageInput{SHA: "cccc", Path: "internal/x"})
	if err != nil {
		t.Fatal(err)
	}
	if sub.Stmts != 5 || sub.Covered != 2 || len(sub.Trend) == 0 || sub.Trend[0].SHA != "cccc333" || sub.Trend[0].Stmts != 5 || sub.Trend[0].Covered != 2 {
		t.Errorf("internal/x at cccc333 = %d/%d, trend %+v; want 2 of 5 in both", sub.Covered, sub.Stmts, sub.Trend)
	}

	tests, err = e.s.CITests(e.ctx, e.admin, CITestsInput{View: "failing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tests.Failing) != 0 {
		t.Errorf("failing after TestB passed on main = %+v, want none", tests.Failing)
	}

	bob := e.user("bob", false)
	if _, err := e.s.CITests(e.ctx, bob, CITestsInput{Repo: "acme/app"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob: err = %v, want not found", err)
	}
	if _, err := e.s.CITests(e.ctx, nil, CITestsInput{}); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("no actor: err = %v, want unauthorized", err)
	}
	if _, err := e.s.CICoverage(e.ctx, bob, CICoverageInput{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob coverage: err = %v, want not found", err)
	}

	e.setClock(e.clockNow().Add(31 * 24 * time.Hour))
	e.s.pruneCIEvidence(e.ctx)
	var runs, filesKept, pkgs int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT (SELECT count(*) FROM ci_test_runs), (SELECT count(*) FROM ci_coverage WHERE files IS NOT NULL), (SELECT count(*) FROM ci_coverage_pkgs)`).Scan(&runs, &filesKept, &pkgs); err != nil {
		t.Fatal(err)
	}
	if runs != 0 || filesKept != 0 || pkgs == 0 {
		t.Errorf("after a month: %d runs, %d coverage files, %d package rows; want 0, 0, some", runs, filesKept, pkgs)
	}
	old, err := e.s.CICoverage(e.ctx, e.admin, CICoverageInput{Path: "internal/x"})
	if err != nil {
		t.Fatal(err)
	}
	if !old.FilesGone || old.Covered != 5 {
		t.Errorf("old coverage of internal/x = %+v, want files gone, package 5 covered", old)
	}
}

// A flake re-run replaces the failed jobs' logs, so their evidence is kept
// first, under the job's task, and the history pass doesn't read it again.
func TestCIEvidenceBeforeRerun(t *testing.T) {
	e := newEnv(t)
	e.setClock(time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC))
	a, _, cl := newAPIFake(t, "forgejo")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Forges = cl
	f, err = e.s.forgeByID(e.ctx, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.setReply("GET /repos/acme/app", map[string]any{"default_branch": "main"})
	a.setReply("GET /repos/acme/app/actions/runs?page=1&limit=50", map[string]any{"total_count": 2, "workflow_runs": []map[string]any{
		{"id": 77, "index_in_repo": 7, "commit_sha": "dddd444", "trigger_event": "pull_request", "prettyref": "feature", "title": "Try", "status": "failure", "stopped": "2026-11-07T11:50:00Z"},
		{"id": 78, "index_in_repo": 8, "commit_sha": "dddd444", "trigger_event": "push", "prettyref": "main", "title": "Merge", "status": "failure", "stopped": "2026-11-07T11:51:00Z"},
	}})
	a.setReply("GET /repos/acme/app/actions/runs/78/jobs", []map[string]any{
		{"id": 711, "run_id": 78, "name": "backend shard (1)", "task_id": 81, "status": "failure"},
	})
	a.setReply("GET /repos/acme/app/actions/jobs/711/logs", evidenceLog(t, &testevidence.Payload{V: 1, Shard: "1/2",
		Tests: []testevidence.Test{{Package: "internal/x", Name: "TestFlaky", Outcome: "fail", Ms: 31}}}))
	a.setReply("GET /repos/acme/app/actions/runs/77/jobs", []map[string]any{
		{"id": 701, "run_id": 77, "name": "backend shard (1)", "task_id": 71, "status": "failure"},
		{"id": 702, "run_id": 77, "name": "lint", "task_id": 72, "status": "success"},
	})
	a.setReply("GET /repos/acme/app/actions/jobs/701/logs", evidenceLog(t, &testevidence.Payload{V: 1, Shard: "1/2",
		Tests: []testevidence.Test{{Package: "internal/x", Name: "TestFlaky", Outcome: "fail", Ms: 30}}}))
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, status, started_at, ended_at)
		VALUES (?, 'acme/app', 71, 7, 'ci.yml', 'backend shard (1)', 'pull_request', 'feature', 'dddd444', 'failure', 0, ?)`, f.ID, e.clockNow().Add(-10*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	e.s.keepFailedEvidence(e.ctx, f, "acme/app", "dddd444")
	var outcome string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT r.outcome FROM ci_test_runs r JOIN ci_tests t ON t.id = r.test_id WHERE t.name = 'TestFlaky' AND r.task_id = 71`).Scan(&outcome); err != nil {
		t.Fatal(err)
	}
	if outcome != "fail" {
		t.Errorf("outcome = %q, want fail", outcome)
	}
	var onDefault bool
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT r.on_default FROM ci_test_runs r WHERE r.task_id = 81`).Scan(&onDefault); err != nil {
		t.Fatal(err)
	}
	if !onDefault {
		t.Error("the push to main's failed job was kept as not on the default branch")
	}
	if c := a.call("GET", "/repos/acme/app/actions/jobs/702/logs"); c != nil {
		t.Error("read a job that didn't fail")
	}
	var v *int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT evidence FROM ci_jobs WHERE task_id = 71`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v == nil || *v != evidenceKept {
		t.Errorf("job 71 evidence = %v, want kept so the history pass skips it", v)
	}
}

// A kind skipped for carrying no evidence is probed again after an hour,
// then twice as long after each empty probe, never more than a week apart.
func TestEvidenceProbeAfter(t *testing.T) {
	for _, c := range []struct {
		misses, limit int
		want          time.Duration
	}{
		{3, 3, time.Hour},
		{4, 3, 2 * time.Hour},
		{6, 3, 8 * time.Hour},
		{20, 20, time.Hour},
		{50, 3, evidenceReprobe},
	} {
		if got := evidenceProbeAfter(c.misses, c.limit); got != c.want {
			t.Errorf("evidenceProbeAfter(%d, %d) = %v, want %v", c.misses, c.limit, got, c.want)
		}
	}
}

// A kind skipped after three logs without evidence (say, the jobs from
// before a deploy) is probed an hour later; once a log has evidence, the
// jobs skipped meanwhile are read too.
func TestCIEvidenceKindProbe(t *testing.T) {
	e := newEnv(t)
	e.setClock(time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC))
	a, _, cl := newAPIFake(t, "forgejo")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Forges = cl
	f, err = e.s.forgeByID(e.ctx, f.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.setReply("GET /repos/acme/app", map[string]any{"default_branch": "main"})
	withEvidence := evidenceLog(t, &testevidence.Payload{V: 1, Shard: "1/1", Tests: []testevidence.Test{{Package: "internal/x", Name: "TestA", Outcome: "pass", Ms: 3}}})
	job := func(task int64, end time.Duration, log string) {
		t.Helper()
		if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, status, started_at, ended_at)
			VALUES (?, 'acme/app', ?, ?, 'ci.yml', 'backend shard (1)', 'pull_request', 'feature', 'eeee555', 'success', 0, ?)`, f.ID, task, task, e.clockNow().Add(end).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		a.setReply(fmt.Sprintf("GET /repos/acme/app/actions/runs?run_number=%d&limit=1", task), map[string]any{"workflow_runs": []map[string]any{{"id": 5000 + task, "index_in_repo": task}}})
		a.setReply(fmt.Sprintf("GET /repos/acme/app/actions/runs/%d/jobs", 5000+task), []map[string]any{{"id": 1000 + task, "run_id": 5000 + task, "name": "backend shard (1)", "task_id": task, "status": "success"}})
		a.setReply(fmt.Sprintf("GET /repos/acme/app/actions/jobs/%d/logs", 1000+task), log)
	}
	verdict := func(task int64) any {
		t.Helper()
		var v *int
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT evidence FROM ci_jobs WHERE task_id = ?`, task).Scan(&v); err != nil {
			t.Fatal(err)
		}
		if v == nil {
			return nil
		}
		return *v
	}
	pass := func() {
		t.Helper()
		if err := e.s.readCIEvidence(e.ctx, f, "acme/app"); err != nil {
			t.Fatal(err)
		}
	}
	for i := int64(1); i <= 3; i++ {
		job(i, time.Duration(-40+i)*time.Minute, "ok  \tgit.jmann.me/claude/waypoint/internal/x\t1.2s\n")
	}
	job(4, -30*time.Minute, withEvidence)
	pass()
	if got := verdict(4); got != evidenceSkipped {
		t.Fatalf("job 4 = %v, want skipped after three misses", got)
	}

	e.setClock(e.clockNow().Add(30 * time.Minute))
	job(5, -5*time.Minute, withEvidence)
	pass()
	if got := verdict(5); got != evidenceSkipped {
		t.Errorf("job 5 half an hour on = %v, want skipped", got)
	}

	e.setClock(e.clockNow().Add(31 * time.Minute))
	job(6, -5*time.Minute, withEvidence)
	pass()
	if got := verdict(6); got != evidenceKept {
		t.Errorf("job 6 = %v, want kept", got)
	}
	if got := verdict(4); got != nil {
		t.Errorf("job 4 after the probe found evidence = %v, want unread again", got)
	}
	pass()
	for _, task := range []int64{4, 5} {
		if got := verdict(task); got != evidenceKept {
			t.Errorf("job %d = %v, want kept", task, got)
		}
	}

	if d := evidenceProbeAfter(evidenceMisses+2, evidenceMisses); d != 4*time.Hour {
		t.Errorf("after two empty probes: wait %v, want 4h", d)
	}
	if d := evidenceProbeAfter(evidenceMisses+40, evidenceMisses); d != evidenceReprobe {
		t.Errorf("after many: wait %v, want %v", d, evidenceReprobe)
	}
}

func setupEvidenceRepo(t *testing.T) (*env, *Forge) {
	t.Helper()
	e := newEnv(t)
	e.setClock(time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC))
	p := e.project(e.admin, "Alpha", "kanban")
	a, _, _ := newAPIFake(t, "forgejo")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID); err != nil {
		t.Fatal(err)
	}
	return e, f
}

// Concurrent CI shards reporting coverage for the same commit (including
// same-shard re-runs with additional hit bits and mixed default/PR metadata)
// must merge via optimistic CAS without losing any shard or hit bit (WP-2247).
func TestKeepEvidenceConcurrentCoverageMerge(t *testing.T) {
	e, f := setupEvidenceRepo(t)
	now := e.clockNow().UnixMilli()

	const numShards = 8
	const numPkgs = 4
	const filesPerPkg = 5
	// Each file has 16 blocks (2 bytes): bits 0..7 are owned by shards 1..8,
	// bits 8..9 are owned by two concurrent same-shard reruns (shards 1/8 and 2/8).
	stmts := make([]int, 16)
	for i := range stmts {
		stmts[i] = i + 1
	}
	makeCover := func(hit0, hit1 byte) []testevidence.File {
		files := make([]testevidence.File, 0, numPkgs*filesPerPkg)
		for p := range numPkgs {
			for fi := range filesPerPkg {
				files = append(files, testevidence.File{
					Path:  fmt.Sprintf("internal/pkg%d/f%d.go", p, fi),
					Stmts: slices.Clone(stmts),
					Hit:   []byte{hit0, hit1},
				})
			}
		}
		return files
	}

	type req struct {
		job     evidenceJob
		payload *testevidence.Payload
	}
	var reqs []req
	for i := range numShards {
		onDef := i == 3
		ref, ev := "feature", "pull_request"
		if onDef {
			ref, ev = "main", "push"
		}
		reqs = append(reqs, req{
			job: evidenceJob{
				task:      int64(100 + i),
				sha:       "beef1111",
				ref:       ref,
				event:     ev,
				at:        now + int64(i),
				onDefault: onDef,
			},
			payload: &testevidence.Payload{
				V:     1,
				Shard: fmt.Sprintf("%d/%d", i+1, numShards),
				Cover: makeCover(1<<uint(i), 0),
			},
		})
	}
	// Two concurrent reruns reusing existing shard labels ("1/8" and "2/8")
	// but adding new hit bits in byte 1 — verifies CAS checks blob contents,
	// not just the shards string.
	for i := range 2 {
		reqs = append(reqs, req{
			job: evidenceJob{
				task:  int64(200 + i),
				sha:   "beef1111",
				ref:   "feature",
				event: "pull_request",
				at:    now + 50 + int64(i),
			},
			payload: &testevidence.Payload{
				V:     1,
				Shard: fmt.Sprintf("%d/%d", i+1, numShards),
				Cover: makeCover(0, 1<<uint(i)),
			},
		})
	}

	start := make(chan struct{})
	errs := make([]error, len(reqs))
	var wg sync.WaitGroup
	for idx, r := range reqs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[idx] = e.s.keepEvidence(e.ctx, f.ID, "acme/app", r.job, r.payload)
		}()
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d: keepEvidence failed: %v", i, err)
		}
	}

	// Expected totals: bits 0..9 set out of 16 blocks -> stmts 1..10 covered (sum=55) out of 1..16 (sum=136) per file.
	wantFileStmts := 136
	wantFileCovered := 55
	wantTotalStmts := numPkgs * filesPerPkg * wantFileStmts
	wantTotalCovered := numPkgs * filesPerPkg * wantFileCovered

	checkCov := func(label string) {
		t.Helper()
		cov, err := e.s.CICoverage(e.ctx, e.admin, CICoverageInput{Repo: "acme/app", SHA: "beef1111"})
		if err != nil {
			t.Fatalf("%s: CICoverage: %v", label, err)
		}
		if !cov.Complete || !cov.OnDefault || cov.Ref != "main" {
			t.Errorf("%s: complete=%v onDefault=%v ref=%q, want true, true, main", label, cov.Complete, cov.OnDefault, cov.Ref)
		}
		if cov.At.UnixMilli() != now+51 {
			t.Errorf("%s: updated_at=%d, want %d (monotonic max across concurrent shards)", label, cov.At.UnixMilli(), now+51)
		}
		if len(cov.Shards) != numShards {
			t.Errorf("%s: shards=%v, want %d shards", label, cov.Shards, numShards)
		}
		if cov.Stmts != wantTotalStmts || cov.Covered != wantTotalCovered {
			t.Errorf("%s: covered %d/%d, want %d/%d", label, cov.Covered, cov.Stmts, wantTotalCovered, wantTotalStmts)
		}
		if len(cov.Rows) != numPkgs {
			t.Fatalf("%s: pkg rows = %d, want %d", label, len(cov.Rows), numPkgs)
		}
		for _, row := range cov.Rows {
			if row.Stmts != filesPerPkg*wantFileStmts || row.Covered != filesPerPkg*wantFileCovered {
				t.Errorf("%s: pkg %s = %d/%d, want %d/%d", label, row.Path, row.Covered, row.Stmts, filesPerPkg*wantFileCovered, filesPerPkg*wantFileStmts)
			}
		}
	}
	checkCov("after concurrent merge")

	// Re-ingesting the same shard payload must be completely idempotent.
	if err := e.s.keepEvidence(e.ctx, f.ID, "acme/app", reqs[0].job, reqs[0].payload); err != nil {
		t.Fatalf("idempotent re-ingest: %v", err)
	}
	checkCov("after idempotent replay")
}

// Once pruneCIEvidence clears ci_coverage.files, neither a subsequent merge
// nor an in-flight merge whose commit lands after pruning may overwrite the
// pruned row (WP-2247).
func TestKeepEvidenceCoveragePrunedMidMerge(t *testing.T) {
	e, f := setupEvidenceRepo(t)
	now := e.clockNow().UnixMilli()
	j1 := evidenceJob{task: 1, sha: "pruned11", ref: "main", event: "push", at: now, onDefault: true}
	p1 := &testevidence.Payload{
		V:     1,
		Shard: "1/2",
		Cover: []testevidence.File{{Path: "internal/x/a.go", Stmts: []int{2, 3}, Hit: []byte{1}}},
	}
	if err := e.s.keepEvidence(e.ctx, f.ID, "acme/app", j1, p1); err != nil {
		t.Fatal(err)
	}

	// Simulate an in-flight merge that read the snapshot before pruneCIEvidence ran.
	snap, err := readCoverageSnapshot(e.ctx, e.s.db.R, f.ID, "acme/app", "pruned11")
	if err != nil {
		t.Fatal(err)
	}
	j2 := evidenceJob{task: 2, sha: "pruned11", ref: "main", event: "push", at: now + 1, onDefault: true}
	p2 := &testevidence.Payload{
		V:     1,
		Shard: "2/2",
		Cover: []testevidence.File{{Path: "internal/x/a.go", Stmts: []int{2, 3}, Hit: []byte{2}}},
	}
	merged, err := computeMergedCoverage(snap, p2)
	if err != nil {
		t.Fatal(err)
	}

	// Prune the files blob while the merge is in flight.
	e.setClock(e.clockNow().Add(31 * 24 * time.Hour))
	e.s.pruneCIEvidence(e.ctx)

	_, committed, err := e.s.commitMergedCoverage(e.ctx, f.ID, "acme/app", j2, snap, merged)
	if err != nil {
		t.Fatalf("commitMergedCoverage after prune: %v", err)
	}
	if !committed {
		t.Fatal("commitMergedCoverage returned committed=false for pruned row, want true (no-op)")
	}

	// Also verify a fresh keepEvidence call sees the pruned row and leaves it untouched.
	if err := e.s.keepEvidence(e.ctx, f.ID, "acme/app", j2, p2); err != nil {
		t.Fatalf("keepEvidence after prune: %v", err)
	}
	var blob []byte
	var shards string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT files, shards FROM ci_coverage WHERE forge_id = ? AND repo = ? AND sha = ?`, f.ID, "acme/app", "pruned11").Scan(&blob, &shards); err != nil {
		t.Fatal(err)
	}
	if len(blob) != 0 || shards != "1/2" {
		t.Errorf("after prune: len(blob)=%d shards=%q, want 0 and 1/2", len(blob), shards)
	}
}

// Large test payloads span multiple bounded write transactions, deduplicate
// repeated (package, name) entries (last wins), ignore malformed entries,
// support idempotent re-ingestion, and stay safe under concurrent writers
// and concurrent pruning (WP-2247).
func TestKeepEvidenceLargeTestRunBatchingAndIdempotency(t *testing.T) {
	e, f := setupEvidenceRepo(t)
	now := e.clockNow().UnixMilli()

	const distinct = evidenceTestBatch*2 + 37 // spans 3 chunks
	tests := make([]testevidence.Test, 0, distinct+4)
	for i := range distinct {
		outcome := testevidence.Pass
		ms := int64(i + 1)
		if i == 0 {
			ms = -5 // negative ms should clamp to 0
		}
		if i%17 == 0 {
			outcome = testevidence.Skip
		}
		tests = append(tests, testevidence.Test{
			Package: fmt.Sprintf("internal/p%d", i%5),
			Name:    fmt.Sprintf("TestCase%03d", i),
			Outcome: outcome,
			Ms:      ms,
		})
	}
	// Malformed entries must be skipped.
	tests = append(tests,
		testevidence.Test{Package: "internal/p0", Name: "", Outcome: testevidence.Pass, Ms: 1},
		testevidence.Test{Package: "internal/p0", Name: "TestBadOutcome", Outcome: "unknown", Ms: 1},
	)
	// Duplicate entry for TestCase001: later outcome/ms must win.
	tests = append(tests, testevidence.Test{
		Package: "internal/p1",
		Name:    "TestCase001",
		Outcome: testevidence.Fail,
		Ms:      777,
	})

	j := evidenceJob{task: 500, sha: "batch111", ref: "main", event: "push", at: now, onDefault: true}
	if err := e.s.keepEvidence(e.ctx, f.ID, "acme/app", j, &testevidence.Payload{V: 1, Tests: tests}); err != nil {
		t.Fatalf("keepEvidence: %v", err)
	}

	var testCount, runCount int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT (SELECT count(*) FROM ci_tests), (SELECT count(*) FROM ci_test_runs)`).Scan(&testCount, &runCount); err != nil {
		t.Fatal(err)
	}
	if testCount != distinct || runCount != distinct {
		t.Fatalf("counts = (%d tests, %d runs), want (%d, %d)", testCount, runCount, distinct, distinct)
	}

	var dupOutcome string
	var dupMs int64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT r.outcome, r.ms FROM ci_test_runs r JOIN ci_tests t ON t.id = r.test_id WHERE t.package = 'internal/p1' AND t.name = 'TestCase001' AND r.task_id = 500`).Scan(&dupOutcome, &dupMs); err != nil {
		t.Fatal(err)
	}
	if dupOutcome != testevidence.Fail || dupMs != 777 {
		t.Errorf("duplicate test = (%q, %d), want (fail, 777)", dupOutcome, dupMs)
	}
	var clampedMs int64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT r.ms FROM ci_test_runs r JOIN ci_tests t ON t.id = r.test_id WHERE t.package = 'internal/p0' AND t.name = 'TestCase000' AND r.task_id = 500`).Scan(&clampedMs); err != nil {
		t.Fatal(err)
	}
	if clampedMs != 0 {
		t.Errorf("negative ms stored as %d, want 0", clampedMs)
	}

	// Idempotent re-ingest with updated outcome/ms updates existing rows without duplicates.
	if err := e.s.keepEvidence(e.ctx, f.ID, "acme/app", j, &testevidence.Payload{
		V:     1,
		Tests: []testevidence.Test{{Package: "internal/p1", Name: "TestCase001", Outcome: testevidence.Pass, Ms: 12}},
	}); err != nil {
		t.Fatalf("idempotent re-ingest: %v", err)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT r.outcome, r.ms FROM ci_test_runs r JOIN ci_tests t ON t.id = r.test_id WHERE t.package = 'internal/p1' AND t.name = 'TestCase001' AND r.task_id = 500`).Scan(&dupOutcome, &dupMs); err != nil {
		t.Fatal(err)
	}
	if dupOutcome != testevidence.Pass || dupMs != 12 {
		t.Errorf("after re-ingest = (%q, %d), want (pass, 12)", dupOutcome, dupMs)
	}

	// Seed expired (>30d old) ci_tests and ci_test_runs rows—both expired-only
	// names and names overlapping with the concurrent workers below—so
	// pruneCIEvidence actively executes DELETE FROM ci_tests (and rowid reuse)
	// while keepTestRunsBatch runs concurrently.
	expiredAt := e.clockNow().Add(-35 * 24 * time.Hour).UnixMilli()
	expiredTests := make([]testevidence.Test, 0, 40)
	for i := range 20 {
		expiredTests = append(expiredTests,
			testevidence.Test{Package: fmt.Sprintf("internal/p%d", i%5), Name: fmt.Sprintf("TestExpired%03d", i), Outcome: testevidence.Pass, Ms: 1},
			testevidence.Test{Package: fmt.Sprintf("internal/p%d", i%5), Name: fmt.Sprintf("TestConcurrent%03d", i), Outcome: testevidence.Pass, Ms: 1},
		)
	}
	if err := e.s.keepEvidence(e.ctx, f.ID, "acme/app", evidenceJob{task: 599, sha: "dead0001", ref: "main", event: "push", at: expiredAt, onDefault: true}, &testevidence.Payload{V: 1, Tests: expiredTests}); err != nil {
		t.Fatalf("seed expired tests: %v", err)
	}

	// Concurrent keepEvidence calls across overlapping test names alongside
	// pruneCIEvidence must succeed cleanly with no foreign-key or lock errors.
	const workers = 4
	start := make(chan struct{})
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			wt := make([]testevidence.Test, 0, evidenceTestBatch+20)
			for i := range evidenceTestBatch + 20 {
				wt = append(wt, testevidence.Test{
					Package: fmt.Sprintf("internal/p%d", i%5),
					Name:    fmt.Sprintf("TestConcurrent%03d", i+w*10),
					Outcome: testevidence.Pass,
					Ms:      int64(i + 1),
				})
			}
			wj := evidenceJob{task: int64(600 + w), sha: "batch222", ref: "main", event: "push", at: now, onDefault: true}
			errs[w] = e.s.keepEvidence(e.ctx, f.ID, "acme/app", wj, &testevidence.Payload{V: 1, Tests: wt})
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for range 3 {
			e.s.pruneCIEvidence(e.ctx)
		}
	}()
	close(start)
	wg.Wait()
	for w, err := range errs {
		if err != nil {
			t.Fatalf("concurrent worker %d: %v", w, err)
		}
	}
	var concurrentRuns, expiredLeft int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM ci_test_runs WHERE task_id >= 600 AND task_id < ?`, 600+workers).Scan(&concurrentRuns); err != nil {
		t.Fatal(err)
	}
	if want := workers * (evidenceTestBatch + 20); concurrentRuns != want {
		t.Errorf("concurrent runs = %d, want %d", concurrentRuns, want)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM ci_tests WHERE name LIKE 'TestExpired%'`).Scan(&expiredLeft); err != nil {
		t.Fatal(err)
	}
	if expiredLeft != 0 {
		t.Errorf("expired-only ci_tests remaining after concurrent prune = %d, want 0", expiredLeft)
	}
}

// Large keepEvidence calls must split into multiple short write transactions
// (chunked test runs + off-lock coverage merge + suppressions) and yield the
// single SQLite write connection between them so concurrent API writers
// interleave instead of stalling behind one monolithic transaction (WP-2247).
func TestKeepEvidenceYieldsWriteLockToConcurrentWriters(t *testing.T) {
	// Capture every write transaction and write statement via db.SetSlowHandler
	// so assertions on transaction splitting and interleaving are deterministic
	// and independent of host CPU speed or ambient WAYPOINT_SLOW_STATEMENT.
	t.Setenv("WAYPOINT_SLOW_STATEMENT", "1ns")
	e, f := setupEvidenceRepo(t)
	now := e.clockNow().UnixMilli()

	const numTests = evidenceTestBatch*6 + 15 // 7 chunks
	makeTests := func(offset int) []testevidence.Test {
		out := make([]testevidence.Test, numTests)
		for i := range numTests {
			out[i] = testevidence.Test{
				Package: fmt.Sprintf("internal/pkg%d", i%10),
				Name:    fmt.Sprintf("TestLarge%04d", i+offset),
				Outcome: testevidence.Pass,
				Ms:      int64(i%50 + 1),
			}
		}
		return out
	}
	makeCover := func(hit byte) []testevidence.File {
		stmts := make([]int, 128)
		for i := range stmts {
			stmts[i] = 2
		}
		files := make([]testevidence.File, 60)
		for i := range files {
			h := make([]byte, 16)
			for j := range h {
				h[j] = hit
			}
			files[i] = testevidence.File{
				Path:  fmt.Sprintf("internal/pkg%d/file%02d.go", i%10, i),
				Stmts: stmts,
				Hit:   h,
			}
		}
		return files
	}
	sups := make([]testevidence.Suppression, 30)
	for i := range sups {
		sups[i] = testevidence.Suppression{
			Kind:   testevidence.NoLint,
			Rules:  []string{"gosec"},
			Path:   fmt.Sprintf("internal/pkg%d/file%02d.go", i%10, i),
			Line:   i + 10,
			Code:   fmt.Sprintf("x := %d", i),
			Reason: "intentional",
		}
	}

	// Pre-build both shard payloads before measuring so the concurrent writer
	// cannot accumulate writes during payload construction.
	type shardWork struct {
		job     evidenceJob
		payload *testevidence.Payload
	}
	shards := []shardWork{
		{
			job: evidenceJob{task: 901, sha: "cafe1111", ref: "main", event: "push", at: now + 1, onDefault: true},
			payload: &testevidence.Payload{
				V:                   1,
				Shard:               "1/2",
				Tests:               makeTests(0),
				Cover:               makeCover(1),
				Suppressions:        sups,
				ScannedSuppressions: true,
			},
		},
		{
			job: evidenceJob{task: 902, sha: "cafe1111", ref: "main", event: "push", at: now + 2, onDefault: true},
			payload: &testevidence.Payload{
				V:     1,
				Shard: "2/2",
				Tests: makeTests(numTests),
				Cover: makeCover(2),
			},
		},
	}

	// Observe the exact ordering of keepEvidence write-tx commits vs probe writes.
	var (
		mu                   sync.Mutex
		recording            bool
		keepTxCount          int
		probesAfterFirstTx   int
		probesBetweenKeepTxs int
	)
	e.s.db.SetSlowHandler(func(ss db.SlowStatement) {
		mu.Lock()
		defer mu.Unlock()
		if !recording {
			return
		}
		switch {
		case ss.Tx && strings.Contains(ss.Caller, "ci_evidence.go"):
			keepTxCount++
			if keepTxCount > 1 && probesAfterFirstTx > 0 {
				probesBetweenKeepTxs += probesAfterFirstTx
				probesAfterFirstTx = 0
			}
		case !ss.Tx && ss.Pool == "write" && strings.Contains(ss.Query, "wp2247_probe"):
			if keepTxCount > 0 {
				probesAfterFirstTx++
			}
		}
	})
	defer e.s.db.SetSlowHandler(nil)

	// Start a concurrent writer simulating API writes (/api/v1/sessions/hook,
	// /api/v1/ci/report) contending for s.db.W while keepEvidence ingests shard 1.
	stop := make(chan struct{})
	ready := make(chan struct{})
	var readyOnce sync.Once
	markReady := func() { readyOnce.Do(func() { close(ready) }) }
	var writeErr atomic.Value
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer markReady()
		var n int64
		for {
			select {
			case <-stop:
				return
			default:
			}
			n++
			if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO server_settings(key, value) VALUES ('wp2247_probe', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, fmt.Sprintf("%d", n)); err != nil {
				writeErr.Store(err)
				return
			}
			if n == 1 {
				markReady()
			}
		}
	}()
	<-ready

	// Measure a single keepEvidence call: 7 test chunks + 1 coverage commit + 1 suppression commit = 9 write txs.
	mu.Lock()
	recording = true
	mu.Unlock()
	err := e.s.keepEvidence(e.ctx, f.ID, "acme/app", shards[0].job, shards[0].payload)
	mu.Lock()
	recording = false
	gotTxs := keepTxCount
	gotInterleaved := probesBetweenKeepTxs
	mu.Unlock()
	close(stop)
	wg.Wait()

	if err != nil {
		t.Fatalf("shard 1 keepEvidence: %v", err)
	}
	if errVal := writeErr.Load(); errVal != nil {
		t.Fatalf("concurrent writer failed: %v", errVal)
	}
	if gotTxs != 9 {
		t.Errorf("single keepEvidence call used %d write transactions, want 9 (7 test chunks + 1 coverage + 1 suppressions)", gotTxs)
	}
	if gotInterleaved < 1 {
		t.Errorf("concurrent writer completed %d writes strictly between keepEvidence transactions, want >= 1", gotInterleaved)
	}

	// Merge shard 2 as well (decompressing + merging shard 1's blob off-lock) and verify complete coverage.
	if err := e.s.keepEvidence(e.ctx, f.ID, "acme/app", shards[1].job, shards[1].payload); err != nil {
		t.Fatalf("shard 2 keepEvidence: %v", err)
	}
	cov, err := e.s.CICoverage(e.ctx, e.admin, CICoverageInput{Repo: "acme/app", SHA: "cafe1111"})
	if err != nil {
		t.Fatalf("CICoverage: %v", err)
	}
	if !cov.Complete || cov.Stmts != 60*128*2 {
		t.Errorf("coverage = %+v, want complete with %d stmts", cov, 60*128*2)
	}
}

// TestCITestsUsesCoveringAndPartialIndexes proves WP-2516: GET /api/v1/ci/tests
// queries (summary, slow, flaky, failing) all use covering or narrow partial
// indexes instead of random table lookups across millions of ci_test_runs rows.
func TestCITestsUsesCoveringAndPartialIndexes(t *testing.T) {
	e := newEnv(t)
	since := e.clockNow().Add(-14 * 24 * time.Hour).UnixMilli()
	base := append([]any{int64(1), "acme/app", since}, pkgArgs("")...)

	plan := func(q string, args ...any) string {
		t.Helper()
		rows, err := e.s.db.R.QueryContext(e.ctx, "EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatalf("EXPLAIN failed for %s: %v", q, err)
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
		return strings.Join(lines, "\n")
	}

	if got := plan(ciTestsSummarySQL, base...); !strings.Contains(got, "COVERING INDEX ci_test_runs_test_at") {
		t.Errorf("summary plan should use COVERING INDEX ci_test_runs_test_at:\n%s", got)
	}
	if got := plan(ciTestsSlowSQL, base...); !strings.Contains(got, "COVERING INDEX ci_test_runs_slow_pass") {
		t.Errorf("slow plan should use COVERING INDEX ci_test_runs_slow_pass:\n%s", got)
	}
	if got := plan(ciTestsFlakySQL, append([]any{since}, base...)...); !strings.Contains(got, "ci_test_runs_fail_at") {
		t.Errorf("flaky plan should use ci_test_runs_fail_at:\n%s", got)
	}
	if got := plan(ciTestsFailingSQL, append([]any{since}, base...)...); !strings.Contains(got, "ci_test_runs_default_fail") || !strings.Contains(got, "ci_test_runs_default") {
		t.Errorf("failing plan should use ci_test_runs_default_fail and ci_test_runs_default:\n%s", got)
	}
}

// TestCIFailingOtherRefsChunksLargeTestLists proves audit 4946.8: when more
// than 500 tests are failing on the default branch, ciFailingOf chunks the
// OtherRefs IN-list cleanly and returns accurate counts across chunk boundaries.
func TestCIFailingOtherRefsChunksLargeTestLists(t *testing.T) {
	e := newEnv(t)
	now := e.clockNow()
	p := e.project(e.admin, "Chunk", "")
	a, _, cl := newAPIFake(t, "forgejo")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: ptr("forgejo"), Name: ptr("Forge"), BaseURL: ptr(a.srv.URL), Token: ptr("tok")})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Forges = cl
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 0)`, p.ID, f.ID); err != nil {
		t.Fatal(err)
	}

	const total = 550
	at := now.Add(-time.Hour).UnixMilli()
	tx, err := e.s.db.W.BeginTx(e.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range total {
		name := fmt.Sprintf("TestFail_%04d", i)
		res, err := tx.ExecContext(e.ctx, `INSERT INTO ci_tests(forge_id, repo, package, name) VALUES (?, 'acme/app', 'pkg/a', ?)`, f.ID, name)
		if err != nil {
			t.Fatal(err)
		}
		tid, _ := res.LastInsertId()
		if _, err := tx.ExecContext(e.ctx, `INSERT INTO ci_test_runs(test_id, task_id, sha, on_default, outcome, ms, at) VALUES (?, 1, 'aaa', 1, 'fail', 10, ?)`, tid, at); err != nil {
			t.Fatal(err)
		}
		// Give tests in both the first chunk (i=0) and second chunk (i=549) a
		// non-default branch failure to verify every chunk is queried.
		if i == 0 || i == total-1 {
			if _, err := tx.ExecContext(e.ctx, `INSERT INTO ci_test_runs(test_id, task_id, sha, on_default, outcome, ms, at) VALUES (?, 2, 'bbb', 0, 'fail', 10, ?)`, tid, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	out := &CITests{}
	since := now.Add(-14 * 24 * time.Hour).UnixMilli()
	base := append([]any{f.ID, "acme/app", since}, pkgArgs("")...)
	if err := e.s.ciFailingOf(e.ctx, ciRepoRef{forge: f, repo: "acme/app"}, since, base, out); err != nil {
		t.Fatalf("ciFailingOf failed on %d failing tests: %v", total, err)
	}
	if len(out.Failing) != total {
		t.Fatalf("got %d failing tests, want %d", len(out.Failing), total)
	}
	byName := map[string]int{}
	for _, x := range out.Failing {
		byName[x.Name] = x.OtherRefs
	}
	if byName["TestFail_0000"] != 1 || byName[fmt.Sprintf("TestFail_%04d", total-1)] != 1 || byName["TestFail_0250"] != 0 {
		t.Fatalf("unexpected OtherRefs across chunks: first=%d mid=%d last=%d", byName["TestFail_0000"], byName["TestFail_0250"], byName[fmt.Sprintf("TestFail_%04d", total-1)])
	}
}
