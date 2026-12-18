package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// timeoutLog is a backend job stopped by go test's -timeout.
const timeoutLog = "=== RUN   TestSyncRefreshesMergeable\n" +
	"panic: test timed out after 30m0s\n\trunning tests:\n\t\tTestSyncRefreshesMergeable (4s)\n\ngoroutine 1 [running]:\n" +
	"FAIL\tgit.example.com/me/app/internal/core\t1800.208s\nFAIL\n"

// otherTimeout records a backend job of sha (on ref) that go test's
// -timeout stopped ago before now.
func (be *bsEnv) otherTimeout(task int64, sha, ref string, ago time.Duration) {
	be.t.Helper()
	end := be.clockNow().Add(-ago).UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at)
		VALUES (?, 'me/app', ?, ?, 'ci.yml', 'backend', 'push', ?, ?, '', 'failure', ?, ?)`, be.f.ID, task, task, ref, sha, end-31*60_000, end); err != nil {
		be.t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_job_packages(forge_id, repo, task_id, package, outcome, ms, limit_ms, running, at)
		VALUES (?, 'me/app', ?, 'internal/core', 'timeout', 1800200, 1800000, 'TestSyncRefreshesMergeable', ?)`, be.f.ID, task, end); err != nil {
		be.t.Fatal(err)
	}
}

// timeoutAtFront queues #7 and #8 and times out #7's full run in the
// backend job, as it timed out lately on the commits others names.
func timeoutAtFront(t *testing.T, others func(be *bsEnv)) (be *bsEnv, head7, head8 string) {
	t.Helper()
	return failAtFront(t, timeoutLog, false, others)
}

// failAtFront queues #7 and #8 and fails #7's full run in the backend job
// with log, after others made the lately-failed commits. With unarmed, #7 is
// a draft in work: not armed, in no queue, still babysat.
func failAtFront(t *testing.T, log string, unarmed bool, others func(be *bsEnv)) (be *bsEnv, head7, head8 string) {
	t.Helper()
	be = newBabysitEnvOn(t, "forgejo")
	be.sg.files[".forgejo/workflows/ci.yml"] = ciOnEdit
	be.sg.noRetry = true
	be.runnerOnline()
	head7, head8 = "7777777aaaa", "8888888cccc"
	be.queuedDraft(7, "add-export", head7)
	be.queuedDraft(8, "add-import", head8)
	be.draftChecks(head7, CommitCheck{State: CheckSuccess, ID: 5, Description: "Successful in 4m"}, CommitCheck{State: CheckSuccess, ID: 6, Description: "Has been skipped"})
	be.draftChecks(head8, CommitCheck{State: CheckSuccess, ID: 7, Description: "Successful in 4m"}, CommitCheck{State: CheckSuccess, ID: 8, Description: "Has been skipped"})
	if pr := be.pr(7); pr.ReadyAt == nil || pr.QueuedAt == nil {
		t.Fatalf("#7 isn't the front: %+v", pr)
	}
	if unarmed {
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = NULL, queued_at = NULL, ready_at = NULL WHERE id = ?`, be.pr(7).ID); err != nil {
			t.Fatal(err)
		}
	}
	others(be)
	if b := be.babysitOf(7); b.sessionID != be.agent.Session {
		t.Fatalf("#7's babysit has session %d, not the shipper's", b.sessionID)
	}
	be.sg.sm.Lock()
	be.sg.logs["ci / backend (pull_request)"] = log
	be.sg.sm.Unlock()
	be.draftChecks(head7, CommitCheck{State: CheckFailed, ID: 9, Description: "Failing after 31m"}, CommitCheck{State: CheckSuccess, ID: 10, Description: "Successful in 18m"})
	return be, head7, head8
}

func TestSharedTimeoutGivesUpTheFront(t *testing.T) {
	be, head7, head8 := timeoutAtFront(t, func(be *bsEnv) {
		be.otherTimeout(100, "d145047aaaa", "main", 2*time.Hour)
		be.otherTimeout(101, "5555555bbbb", "#5", time.Hour)
		be.otherTimeout(102, "7777777zzzz", "#7", time.Hour)
		be.otherTimeout(103, "6666666dddd", "wp-queue/main/7-8", time.Hour)
	})
	b := be.babysitOf(7)
	if b.State != BabysitWatching || b.Round != 0 || len(be.jobs()) != 0 ||
		!strings.Contains(b.Wait, "go test timed out in ci / backend (pull_request), as it did lately on #5 5555555 and main d145047: the suite is slow, not this change") ||
		!strings.Contains(b.Wait, "out of the merge line until main moves on") {
		t.Fatalf("#7 after a shared timeout: %+v jobs %v", b, be.jobs())
	}
	if be.flakeRerunSince(head7, 0) {
		t.Error("re-ran a shared timeout as a flake")
	}
	if pr := be.pr(7); pr.QueuedAt != nil {
		t.Fatalf("#7 still holds the line: %+v", pr)
	}
	if pr := be.pr(8); pr.ReadyAt == nil || pr.QueuedAt == nil {
		t.Fatalf("#8 didn't get the front: %+v %q", pr, be.babysitOf(8).Wait)
	}
	key, prio, text := be.limitTask()
	if key == "" || prio != "3" || !strings.Contains(text, "`me/app#7` held by it: `ci / backend (pull_request)` timed out on 7777777") ||
		!strings.Contains(text, "Problem: `internal/core in backend") {
		t.Fatalf("task %s %s:\n%s", key, prio, text)
	}
	if !strings.Contains(b.Wait, "("+key+" tracks the slow suite)") {
		t.Errorf("wait doesn't name %s: %q", key, b.Wait)
	}
	told := be.told()
	if m := lastOf(told); !strings.Contains(m, "Waypoint starts no round for it") || !strings.Contains(m, "don't push to re-run it") || !strings.Contains(m, key) ||
		!strings.Contains(m, "timed out in `ci / backend (pull_request)`, as it did lately on `#5 5555555 and main d145047`") {
		t.Errorf("told %q", m)
	}
	be.step()
	if _, _, again := be.limitTask(); again != text || len(be.told()) != len(told) || be.pr(7).QueuedAt != nil {
		t.Fatalf("held twice:\n%s", again)
	}

	be.sg.baseTip = "tip-2"
	be.sg.behind = map[string]bool{head7: true}
	be.step()
	if pr := be.pr(7); pr.QueuedAt != nil {
		t.Fatalf("#7 back in the line ahead of #8's full run: %+v", pr)
	}
	if w := be.babysitOf(7).Wait; !strings.Contains(w, "main moved on, so it is tried again on it at its turn, behind #8") {
		t.Fatalf("#7 waits %q", w)
	}
	if w := be.babysitOf(8).Wait; strings.Contains(w, "behind #7") {
		t.Fatalf("#8 waits %q", w)
	}
	if u := be.sg.updatedPRs(); len(u) != 0 {
		t.Fatalf("updated %v behind #8", u)
	}

	be.draftChecks(head8, CommitCheck{State: CheckSuccess, ID: 11, Description: "Successful in 16m"}, CommitCheck{State: CheckSuccess, ID: 12, Description: "Successful in 18m"})
	if pr := be.pr(8); pr.State != "merged" {
		t.Fatalf("#8: %+v (%q)", pr, be.babysitOf(8).Wait)
	}
	be.step()
	if u := be.sg.updatedPRs(); len(u) != 1 || u[0] != 7 {
		t.Fatalf("updates %v", u)
	}
	if w := be.babysitOf(7).Wait; !strings.Contains(w, "tried again on the new main: merged main into it") || strings.Contains(w, "front of the merge queue") {
		t.Fatalf("#7 waits %q", w)
	}
	if st := be.s.sharedTimeoutState(be.ctx, be.babysitOf(7)); st.Tries != 1 || st.Retry || st.Tip != "tip-2" {
		t.Fatalf("state %+v", st)
	}
}

// Behind its base when first held, it stays held: the base hasn't moved
// since the hold.
func TestSharedTimeoutBehindAtFirstHold(t *testing.T) {
	be, _, _ := timeoutAtFront(t, func(be *bsEnv) {
		be.otherTimeout(100, "d145047aaaa", "main", 2*time.Hour)
		be.otherTimeout(101, "5555555bbbb", "#5", time.Hour)
		be.sg.baseTip = "tip-1"
		be.sg.behind = map[string]bool{"7777777aaaa": true}
	})
	b := be.babysitOf(7)
	if !strings.Contains(b.Wait, "out of the merge line until main moves on") || strings.Contains(b.Wait, "moved on") {
		t.Fatalf("#7 behind at its first hold: %q", b.Wait)
	}
	if st := be.s.sharedTimeoutState(be.ctx, b); st.Tip != "tip-1" || st.Retry || st.Tries != 0 {
		t.Fatalf("state %+v", st)
	}
	be.step()
	if pr := be.pr(7); pr.QueuedAt != nil || len(be.sg.updatedPRs()) != 0 {
		t.Fatalf("#7 rejoined on a base that hasn't moved: %+v %q", pr, be.babysitOf(7).Wait)
	}
}

// With fewer than sharedTimeoutOthers other commits timed out alike, a
// timeout goes the usual way.
func TestSharedTimeoutNeedsOthers(t *testing.T) {
	be, _, _ := timeoutAtFront(t, func(be *bsEnv) {
		be.otherTimeout(100, "d145047aaaa", "main", 2*time.Hour)
		be.otherTimeout(101, "5555555bbbb", "#5", 7*time.Hour)
		be.otherTimeout(102, "7777777zzzz", "#7", time.Hour)
	})
	b := be.babysitOf(7)
	if strings.Contains(b.Wait, "the suite is slow") {
		t.Fatalf("held on one other: %+v", b)
	}
	if key, _, _ := be.limitTask(); key != "" {
		t.Fatalf("filed %s", key)
	}
}

// After sharedTimeoutRetries tries on a moved base, its timeouts go the
// usual way: they may be its own after all.
func TestSharedTimeoutRetriesEnd(t *testing.T) {
	be, _, _ := timeoutAtFront(t, func(be *bsEnv) {
		be.otherTimeout(100, "d145047aaaa", "main", 2*time.Hour)
		be.otherTimeout(101, "5555555bbbb", "#5", time.Hour)
	})
	b := be.babysitOf(7)
	if !strings.Contains(b.Wait, "the suite is slow") {
		t.Fatalf("not held: %+v", b)
	}
	be.s.saveSharedTimeout(be.ctx, b, sharedTimeoutState{SHA: be.pr(7).HeadSHA, Tip: "tip-1", Tries: sharedTimeoutRetries})
	be.step()
	if b := be.babysitOf(7); strings.Contains(b.Wait, "the suite is slow") {
		t.Fatalf("still held after %d tries: %+v", sharedTimeoutRetries, b)
	}
}

// A failure that isn't only timeouts is the change's.
func TestSharedTimeoutOnlyTimeouts(t *testing.T) {
	be, _, _ := timeoutAtFront(t, func(be *bsEnv) {
		be.otherTimeout(100, "d145047aaaa", "main", 2*time.Hour)
		be.otherTimeout(101, "5555555bbbb", "#5", time.Hour)
		be.sg.sm.Lock()
		be.sg.logs["ci / e2e (pull_request)"] = "--- FAIL: TestExport (0.01s)\n    export_test.go:12: got 1, want 2\nFAIL\tapp\n"
		be.sg.sm.Unlock()
	})
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE ci_checks SET state = 'failed', log = ? WHERE name = 'ci / e2e (pull_request)'`,
		"--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"); err != nil {
		t.Fatal(err)
	}
	if ev := be.s.sharedTimeoutOf(be.ctx, be.pr(7)); ev != nil {
		t.Fatalf("a code failure with the timeout taken as shared: %+v", ev)
	}
}

// A test that failed in the job that timed out is the change's too.
func TestSharedTimeoutMixedLog(t *testing.T) {
	be, _, _ := timeoutAtFront(t, func(be *bsEnv) {
		be.otherTimeout(100, "d145047aaaa", "main", 2*time.Hour)
		be.otherTimeout(101, "5555555bbbb", "#5", time.Hour)
	})
	mixed := "--- FAIL: TestRealBug (0.01s)\nFAIL\tgit.example.com/me/app/internal/api\t12.0s\n" + timeoutLog
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE ci_checks SET log = ? WHERE name = 'ci / backend (pull_request)'`, mixed); err != nil {
		t.Fatal(err)
	}
	if ev := be.s.sharedTimeoutOf(be.ctx, be.pr(7)); ev != nil {
		t.Fatalf("a failed test beside the timeout taken as shared: %+v", ev)
	}
}

func TestOnlyGoTimeouts(t *testing.T) {
	for log, want := range map[string]bool{
		timeoutLog: true,
		"ok  \tgit.example.com/me/app/internal/api\t12.0s\n" + timeoutLog:                          true,
		"--- FAIL: TestRealBug (0.01s)\n" + timeoutLog:                                             false,
		"FAIL\tgit.example.com/me/app/internal/api\t12.0s\n" + timeoutLog:                          false,
		"FAIL\tgit.example.com/me/app/internal/api [build failed]\n" + timeoutLog:                  false,
		"FAIL\tgit.example.com/me/app/internal/core\t2.0s\nFAIL\n":                                 false,
		"panic: test timed out after 30m0s\nFAIL\tgit.example.com/me/app/internal/core\t20.000s\n": false,
	} {
		if got := onlyGoTimeouts(cleanLog(log)); got != want {
			t.Errorf("onlyGoTimeouts(%q) = %v, want %v", log, got, want)
		}
	}
}

func TestCheckJobName(t *testing.T) {
	if a, b := evidenceKind(checkJobName("ci / backend shard 1 (pull_request)")), evidenceKind("backend shard 3"); a != b {
		t.Errorf("shard kinds differ: %q, %q", a, b)
	}
	for in, want := range map[string]string{
		"ci / backend shard 1 (pull_request)": "backend shard 1",
		"ci / e2e (push)":                     "e2e",
		"backend":                             "backend",
		"test (1, linux)":                     "test",
	} {
		if got := checkJobName(in); got != want {
			t.Errorf("checkJobName(%q) = %q, want %q", in, got, want)
		}
	}
}

// A check read as failed-then-stopped counts its job as stopping itself in
// the doctor: the check's name is the forge job's ("e2e"), not the status
// context's ("ci / e2e").
func TestSelfStoppedFromChecks(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at) VALUES (?, 'me/app', 'abc1234', 'failed', ?)`, be.f.ID, be.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	head, _ := res.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_checks(head_id, name, state, description, updated_at) VALUES (?, 'ci / e2e (pull_request)', 'failed', ?, ?)`,
		head, failedThenStopped, be.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if self := be.s.selfStoppedJobs(be.ctx, be.clockNow().Add(-time.Hour)); !self[selfStoppedKey(be.f.ID, "me/app", "abc1234", "e2e")] {
		t.Fatalf("not self-stopped: %v", self)
	}
}

// The merge line can't be read when the base moves on: the held pull request
// isn't taken for the front, so its branch isn't brought up to date ahead of
// #8 (audit 1520.3).
func TestSharedTimeoutRetryWaitsOnAnUnreadableLine(t *testing.T) {
	be, head7, _ := timeoutAtFront(t, func(be *bsEnv) {
		be.otherTimeout(100, "d145047aaaa", "main", 2*time.Hour)
		be.otherTimeout(101, "5555555bbbb", "#5", time.Hour)
	})
	if pr := be.pr(7); pr.QueuedAt != nil {
		t.Fatalf("#7 still holds the line: %+v", pr)
	}
	be.sg.baseTip = "tip-2"
	be.sg.behind = map[string]bool{head7: true}
	restore := be.breakTable("branch_activity")
	be.step()
	restore()
	if u := be.sg.updatedPRs(); len(u) != 0 {
		t.Fatalf("updated %v without its place in the line", u)
	}
	if w := be.babysitOf(7).Wait; !strings.Contains(w, "couldn't be read") {
		t.Fatalf("#7 waits %q", w)
	}
	if st := be.s.sharedTimeoutState(be.ctx, be.babysitOf(7)); st.Tries != 0 {
		t.Fatalf("a try counted: %+v", st)
	}
}

// A held pull request takes its place in the line by when it was armed, as if
// it were in it: a member armed after it is behind it, one armed before it is
// ahead (WP-1700).
func TestSharedTimeoutRetryTakesItsPlaceByArming(t *testing.T) {
	for _, tc := range []struct {
		name    string
		armed8  int64
		updated bool
		waits   string
	}{
		{"member armed after", 2000, true, ""},
		{"member armed before", 500, false, "behind #8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be, head7, _ := timeoutAtFront(t, func(be *bsEnv) {
				be.otherTimeout(100, "d145047aaaa", "main", 2*time.Hour)
				be.otherTimeout(101, "5555555bbbb", "#5", time.Hour)
			})
			if pr := be.pr(7); pr.QueuedAt != nil {
				t.Fatalf("#7 still holds the line: %+v", pr)
			}
			for _, q := range []struct {
				sql string
				id  int64
			}{
				{`UPDATE pull_requests SET armed_at = 1000 WHERE id = ?`, be.pr(7).ID},
				{`UPDATE pull_requests SET ready_at = NULL, wip_auto = 0, armed_at = ` + fmt.Sprint(tc.armed8) + ` WHERE id = ?`, be.pr(8).ID},
			} {
				if _, err := be.s.db.W.ExecContext(be.ctx, q.sql, q.id); err != nil {
					t.Fatal(err)
				}
			}
			be.sg.baseTip = "tip-2"
			be.sg.behind = map[string]bool{head7: true}
			be.step()
			u := be.sg.updatedPRs()
			if tc.updated {
				if len(u) != 1 || u[0] != 7 {
					t.Fatalf("updates %v, wait %q", u, be.babysitOf(7).Wait)
				}
				return
			}
			if len(u) != 0 || !strings.Contains(be.babysitOf(7).Wait, tc.waits) {
				t.Fatalf("updates %v, wait %q", u, be.babysitOf(7).Wait)
			}
		})
	}
}

// oomLog is a backend job whose compiler the kernel killed for want of
// memory, as go test reports it, and the wrapper job that says so.
const oomLog = "# git.example.com/me/app/internal/core\n" +
	"/opt/hostedtoolcache/go/1.27.4/x64/pkg/tool/linux_amd64/compile: signal: killed\n" +
	"FAIL\tgit.example.com/me/app/internal/core [build failed]\nFAIL\n"

// otherOOMPR opens pull request n at sha and fails its backend job's build
// with log, ago before now.
func (be *bsEnv) otherOOMPR(n int, sha string, ago time.Duration) {
	be.t.Helper()
	p := bsPR
	p.Number, p.HeadRef, p.HeadSHA, p.BaseRef = n, fmt.Sprintf("other-%d", n), sha, "main"
	be.pullHook("opened", p)
	be.s.Wait()
	be.failedHead(sha, "ci / backend (pull_request)", oomLog, ago)
}

// failedHead stores a failed check of a commit.
func (be *bsEnv) failedHead(sha, check, log string, ago time.Duration) {
	be.t.Helper()
	at := be.clockNow().Add(-ago).UnixMilli()
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at) VALUES (?, 'me/app', ?, 'failed', ?)
		ON CONFLICT(forge_id, repo, sha) DO UPDATE SET state = 'failed'`, be.f.ID, sha, at)
	if err != nil {
		be.t.Fatal(err)
	}
	var head int64
	if err := be.s.db.W.QueryRowContext(be.ctx, `SELECT id FROM ci_heads WHERE forge_id = ? AND repo = 'me/app' AND sha = ?`, be.f.ID, sha).Scan(&head); err != nil {
		be.t.Fatal(err, res)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_checks(head_id, name, state, log, updated_at) VALUES (?, ?, 'failed', ?, ?)
		ON CONFLICT(head_id, name) DO UPDATE SET log = excluded.log, state = 'failed', updated_at = excluded.updated_at`, head, check, log, at); err != nil {
		be.t.Fatal(err)
	}
}

// baseOOM fails the build of a push to main, ago before now.
func (be *bsEnv) baseOOM(sha string, ago time.Duration) {
	be.t.Helper()
	be.failedHead(sha, "ci / backend (push)", oomLog, ago)
	end := be.clockNow().Add(-ago).UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at)
		VALUES (?, 'me/app', ?, ?, 'ci.yml', 'backend', 'push', 'main', ?, '', 'failure', ?, ?)`, be.f.ID, 900+int(end%1000), 900, sha, end-60_000, end); err != nil {
		be.t.Fatal(err)
	}
}

// oomTasks counts the open OOM tasks of me/app and joins their text.
func (be *bsEnv) oomTasks() (n int, key, text string) {
	be.t.Helper()
	rows, err := be.s.db.R.QueryContext(be.ctx, `SELECT p.key || '-' || i.number, i.priority, i.description || coalesce((SELECT group_concat(c.body, char(10)) FROM comments c WHERE c.issue_id = i.id), '')
		FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.title = ?`, sharedOOMTitle("me/app"))
	if err != nil {
		be.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var prio string
		if err := rows.Scan(&key, &prio, &text); err != nil {
			be.t.Fatal(err)
		}
		n++
	}
	return n, key, text
}

// addDerived stores the wrapper job that fails to say the shards did.
func (be *bsEnv) addDerived(sha string) {
	be.t.Helper()
	be.failedHead(sha, "ci / backend gate (pull_request)", "the backend shards ended as 'failure'\n", 0)
}

// A build killed for want of memory on two other pull requests is CI's: an
// armed pull request leaves the merge line and no round starts; one task
// tracks it, however many pull requests it holds.
func TestSharedOOMGivesUpTheFront(t *testing.T) {
	be, head7, _ := failAtFront(t, oomLog, false, func(be *bsEnv) {
		be.otherOOMPR(20, "2020202aaaa", 2*time.Hour)
		be.otherOOMPR(21, "2121212bbbb", time.Hour)
	})
	be.addDerived(head7)
	be.step()
	b := be.babysitOf(7)
	if b.State != BabysitWatching || b.Round != 0 || len(be.jobs()) != 0 ||
		!strings.Contains(b.Wait, "the build was killed for want of memory (OOM) in ci / backend (pull_request), as it was lately on #20 and #21: CI is short of memory, not this change") ||
		!strings.Contains(b.Wait, "out of the merge line until main moves on") {
		t.Fatalf("#7 after a shared OOM: %+v jobs %v", b, be.jobs())
	}
	if pr := be.pr(7); pr.QueuedAt != nil {
		t.Fatalf("#7 still holds the line: %+v", pr)
	}
	if pr := be.pr(8); pr.ReadyAt == nil || pr.QueuedAt == nil {
		t.Fatalf("#8 didn't get the front: %+v", pr)
	}
	n, key, text := be.oomTasks()
	if n != 1 || !strings.Contains(text, "`me/app#7` held by it: `ci / backend (pull_request)` was killed for want of memory on 7777777") ||
		!strings.Contains(text, "own pull request") || !strings.Contains(b.Wait, "("+key+" tracks the memory kills)") {
		t.Fatalf("tasks %d %s:\n%s\nwait %q", n, key, text, b.Wait)
	}
	if k, _, _ := be.limitTask(); k != "" {
		t.Errorf("filed a limits task %s for an OOM", k)
	}
	if m := lastOf(be.told()); !strings.Contains(m, "Waypoint starts no round for it") || !strings.Contains(m, key+" tracks the memory kills") {
		t.Errorf("told %q", m)
	}
	// A second pull request hit by it adds to the task.
	if got, err := be.s.fileSharedOOM(be.ctx, be.f.ID, "me/app", "`me/app#8` held by it too.\n"); err != nil || got != key {
		t.Fatalf("second sighting: %q %v", got, err)
	}
	if n, _, text := be.oomTasks(); n != 1 || !strings.Contains(text, "`me/app#8` held by it too.") {
		t.Fatalf("tasks %d:\n%s", n, text)
	}
	told := len(be.told())
	be.step()
	if len(be.jobs()) != 0 || be.pr(7).QueuedAt != nil || len(be.told()) != told {
		t.Fatalf("held twice")
	}
	if st := be.s.sharedTimeoutState(be.ctx, be.babysitOf(7)); st.SHA != head7 {
		t.Fatalf("state %+v", st)
	}
}

// A draft in work (not armed) is held too: no round, one task; it goes the
// usual way once the base has moved, and isn't updated by Waypoint.
func TestSharedOOMHoldsAnUnarmedDraft(t *testing.T) {
	be, head7, _ := failAtFront(t, oomLog, true, func(be *bsEnv) {
		be.otherOOMPR(20, "2020202aaaa", 2*time.Hour)
		be.otherOOMPR(21, "2121212bbbb", time.Hour)
		be.sg.baseTip = "tip-1"
		be.sg.behind = map[string]bool{"7777777aaaa": true}
	})
	if pr := be.pr(7); pr.ArmedAt != nil || pr.QueuedAt != nil {
		t.Fatalf("#7 is armed: %+v", pr)
	}
	b := be.babysitOf(7)
	if b.State != BabysitWatching || b.Round != 0 || len(be.jobs()) != 0 ||
		!strings.Contains(b.Wait, "CI is short of memory, not this change; with no round started until main moves on") {
		t.Fatalf("#7 after a shared OOM: %+v jobs %v", b, be.jobs())
	}
	n, key, _ := be.oomTasks()
	if n != 1 || !strings.Contains(b.Wait, key) {
		t.Fatalf("tasks %d %s, wait %q", n, key, b.Wait)
	}
	be.step()
	if len(be.jobs()) != 0 || len(be.sg.updatedPRs()) != 0 {
		t.Fatalf("held twice: jobs %v updates %v", be.jobs(), be.sg.updatedPRs())
	}

	be.sg.baseTip = "tip-2"
	// Released: babysitting goes on as usual (a round for the failure),
	// and Waypoint doesn't merge the base into a draft in work.
	if be.s.waitOnSharedTimeout(be.ctx, be.babysitOf(7), be.pr(7)) {
		t.Fatalf("still held after the base moved: %q", be.babysitOf(7).Wait)
	}
	if u := be.sg.updatedPRs(); len(u) != 0 {
		t.Fatalf("updated an unarmed draft: %v", u)
	}
	if st := be.s.sharedTimeoutState(be.ctx, be.babysitOf(7)); st.Tries != 1 || st.Tip != "tip-2" || st.SHA != head7 {
		t.Fatalf("state %+v", st)
	}
	if n, _, _ := be.oomTasks(); n != 1 {
		t.Fatalf("%d tasks", n)
	}
}

// One failure of the base branch's own is enough to take it as CI's.
func TestSharedOOMOnTheBase(t *testing.T) {
	be, _, _ := failAtFront(t, oomLog, false, func(be *bsEnv) {
		be.baseOOM("d145047aaaa", 2*time.Hour)
	})
	if w := be.babysitOf(7).Wait; !strings.Contains(w, "as it was lately on main d145047") || len(be.jobs()) != 0 {
		t.Fatalf("not held: %q", w)
	}
	if n, _, _ := be.oomTasks(); n != 1 {
		t.Fatalf("%d tasks", n)
	}
}

// An OOM no other commit saw, or only one other pull request, or the
// others too long ago, is the change's own and goes the usual way.
func TestSharedOOMNeedsOthers(t *testing.T) {
	for name, others := range map[string]func(be *bsEnv){
		"alone":     func(be *bsEnv) {},
		"one other": func(be *bsEnv) { be.otherOOMPR(20, "2020202aaaa", time.Hour) },
		"too old": func(be *bsEnv) {
			be.otherOOMPR(20, "2020202aaaa", 7*time.Hour)
			be.otherOOMPR(21, "2121212bbbb", 8*time.Hour)
			be.baseOOM("d145047aaaa", 9*time.Hour)
		},
	} {
		t.Run(name, func(t *testing.T) {
			be, _, _ := failAtFront(t, oomLog, false, others)
			if w := be.babysitOf(7).Wait; strings.Contains(w, "short of memory") {
				t.Fatalf("held: %q", w)
			}
			if n, _, _ := be.oomTasks(); n != 0 {
				t.Fatalf("filed %d tasks", n)
			}
			if ev := be.s.sharedTimeoutOf(be.ctx, be.pr(7)); ev != nil {
				t.Fatalf("evidence %+v", ev)
			}
		})
	}
}

// A real failure beside the kill, or a line a test passed on, is not a
// shared OOM, however many others were killed.
func TestSharedOOMNotWithRealFailures(t *testing.T) {
	for name, log := range map[string]string{
		"failed test":   "--- FAIL: TestFoo (0.01s)\nFAIL\tgit.example.com/me/app/internal/api\t1.0s\n" + oomLog,
		"compile error": "internal/core/x.go:12:3: undefined: foo\n" + oomLog,
		"passed test":   "TestKill ... ok\ncompile: signal: killed ... ok\nFAIL\tgit.example.com/me/app/internal/core [build failed]\n",
		"build failed":  "FAIL\tgit.example.com/me/app/internal/core [build failed]\n",
	} {
		t.Run(name, func(t *testing.T) {
			be, _, _ := failAtFront(t, log, false, func(be *bsEnv) {
				be.otherOOMPR(20, "2020202aaaa", 2*time.Hour)
				be.otherOOMPR(21, "2121212bbbb", time.Hour)
				be.baseOOM("d145047aaaa", time.Hour)
			})
			if ev := be.s.sharedTimeoutOf(be.ctx, be.pr(7)); ev != nil {
				t.Fatalf("evidence %+v", ev)
			}
			if n, _, _ := be.oomTasks(); n != 0 {
				t.Fatalf("filed %d tasks", n)
			}
		})
	}
}

// run7032LintLog is the failing section of a lint job whose golangci-lint
// subshell was SIGKILLed by the OOM killer.
const run7032LintLog = `/var/run/act/workflow/12.sh: line 78:   643 Killed                  ( set -euo pipefail; unfmt=$(gofmt -l cmd internal); if [ -n "$unfmt" ]; then
    echo "gofmt: unformatted files:"; echo "$unfmt"; exit 1;
fi; golangci-lint run ./cmd/... ./internal/... ./web ) > "$tmp/golangci.log" 2>&1
##[group]web
All matched files use Prettier code style!
##[endgroup]
=== golangci failed (exit 137) ===
::error title=golangci::failed (exit 137)
⚙️ [runner]: exitcode '1': failure
`

// oomKillFixtures are all positive logs that onlyOOMFailures must accept.
// Shared with TestOOMCorroborationPrefilterMatchesAllGoFixtures so the SQLite
// prefilter (mayBeKilled) and Go classifier (onlyOOMFailures) cannot drift.
var oomKillFixtures = map[string]string{
	"compile killed":                      oomLog,
	"link killed":                         "/go/pkg/tool/linux_amd64/link: signal: killed\nFAIL\tx/y [build failed]\n",
	"runtime oom":                         "fatal error: runtime: out of memory\n",
	"oomkilled":                           "container state: OOMKilled\n",
	"exit 137":                            "exit status 137\n",
	"process exit code 137":               "Error: Process completed with exit code 137.\n",
	"bare Killed":                         "Killed\n",
	"run 7032 full lint kill":             run7032LintLog,
	"golangci excerpt exit 137":           "=== golangci failed (exit 137) ===\n::error title=golangci::failed (exit 137)\n",
	"annotation-only step exit 137":       "::error title=golangci::failed (exit 137)\n",
	"non-137 step with Go toolchain kill": "=== cross failed (exit 1) ===\n# git.example.com/me/app/internal/core\n/usr/local/go/pkg/tool/linux_amd64/compile: signal: killed\nFAIL\tgit.example.com/me/app/cmd/wp [build failed]\n::error title=cross::failed (exit 1)\n",
	"non-137 step with runtime OOM":       "=== sast failed (exit 2) ===\nfatal error: runtime: out of memory\n::error title=sast::failed (exit 2)\n",
	"multiple killed steps":               "=== golangci failed (exit 137) ===\n::error title=golangci::failed (exit 137)\n=== wplint failed (exit 137) ===\n::error title=wplint::failed (exit 137)\n",
}

func TestOnlyOOMFailures(t *testing.T) {
	const kill = "/usr/local/go/pkg/tool/linux_amd64/compile: signal: killed\n"
	for name, log := range oomKillFixtures {
		if got := onlyOOMFailures(cleanLog(log)); !got {
			t.Errorf("%s: onlyOOMFailures(%q) = false, want true", name, log)
		}
	}
	for name, log := range map[string]string{
		"build failed, no kill":    "FAIL\tx/y [build failed]\n",
		"failed test":              "--- FAIL: TestFoo (0.1s)\n" + kill,
		"package failed":           "FAIL\tx/y\t2.0s\n" + kill,
		"compile error":            "x/y/z.go:3:4: syntax error\n" + kill,
		"passed line":              "compile: signal: killed ... ok\n",
		"passed line plus build":   "compile: signal: killed ... ok\nFAIL\tx/y [build failed]\n",
		"nothing":                  "ok  \tx/y\t1.0s\n",
		"genuine golangci finding": "=== golangci failed (exit 1) ===\ninternal/core/foo.go:42:10: Error return value of `s.write` is not checked (errcheck)\n::error title=golangci::failed (exit 1)\n",
		"genuine lint finding quoting step exit 137":           "=== golangci failed (exit 1) ===\ninternal/core/ci_shared_timeout_test.go:10:2: x is unused (unused)\n\tx := \"=== golangci failed (exit 137) ===\"\n::error title=golangci::failed (exit 1)\n",
		"genuine lint finding quoting compile kill":            "=== golangci failed (exit 1) ===\ninternal/core/ci_shared_timeout_test.go:10:2: x is unused (unused)\n\tconst kill = \"/usr/local/go/pkg/tool/linux_amd64/compile: signal: killed\"\n::error title=golangci::failed (exit 1)\n",
		"quoted step exit 137 in code snippet":                 "\tx := \"=== golangci failed (exit 137) ===\"\n",
		"indented step header without top-level report":        "    === golangci failed (exit 137) ===\n",
		"lint finding before kill":                             "=== golangci failed (exit 137) ===\ninternal/core/foo.go:42:10: undefined: bar (typecheck)\n::error title=golangci::failed (exit 137)\n",
		"parallel step web failed TS beside golangci kill":     run7032LintLog + "=== web failed (exit 2) ===\nsrc/App.tsx(12,3): error TS2322: bad type\n::error title=web::failed (exit 2)\n",
		"parallel step web failed ESLint beside golangci kill": run7032LintLog + "=== web failed (exit 1) ===\n 12:3 error 'x' is not defined no-undef\nnpm ERR! exit 1\n::error title=web::failed (exit 1)\n",
		"parallel step web with stray Killed line and exit 1":  run7032LintLog + "=== web failed (exit 1) ===\nKilled\n 12:3 error 'x' is not defined no-undef\n::error title=web::failed (exit 1)\n",
		"parallel step rust failed beside golangci kill":       run7032LintLog + "=== rust failed (exit 101) ===\nerror[E0308]: mismatched types\n::error title=rust::failed (exit 101)\n",
		"non-137 step exit beside kill":                        run7032LintLog + "=== shard-check failed (exit 1) ===\n",
		"cross step failed test":                               "=== cross failed (exit 1) ===\n--- FAIL: TestInitStaysCheap (0.05s)\nFAIL\tgit.example.com/me/app/cmd/wp\t0.121s\n::error title=cross::failed (exit 1)\n",
		"gofmt unformatted files":                              "=== golangci failed (exit 1) ===\ngofmt: unformatted files:\ninternal/core/foo.go\n::error title=golangci::failed (exit 1)\n",
		"bash child SIGKILL without step report":               "/var/run/act/workflow/12.sh: line 78:   643 Killed                  ( golangci-lint run )\n",
		"structured tool exit 137 without step report":         "golangci-lint: exit=137 duration=412s\n",
		"runner exitcode 137 without step report":              "⚙️ [runner]: exitcode '137': failure\n",
		"step exit 0 alone":                                    "=== golangci failed (exit 0) ===\n::error title=golangci::failed (exit 0)\n",
		"mismatched footer exit 1 after header exit 137":       "=== golangci failed (exit 137) ===\n::error title=golangci::failed (exit 1)\n",
	} {
		if got := onlyOOMFailures(cleanLog(log)); got {
			t.Errorf("%s: onlyOOMFailures(%q) = true, want false", name, log)
		}
	}
}

// TestOOMCorroborationPrefilterMatchesAllGoFixtures guarantees that every
// positive fixture accepted by onlyOOMFailures also passes the SQLite
// mayBeKilled prefilter in oomCorroboration (both for corroborating PRs and
// the base branch).
func TestOOMCorroborationPrefilterMatchesAllGoFixtures(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	pr7 := be.open()
	p20 := bsPR
	p20.Number, p20.HeadRef, p20.HeadSHA, p20.BaseRef = 20, "other-20", "2020202aaaa", "main"
	be.pullHook("opened", p20)
	be.s.Wait()
	end := be.clockNow().Add(-time.Hour).UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at)
		VALUES (?, 'me/app', 901, 901, 'ci.yml', 'lint', 'push', 'main', 'd145047aaaa', '', 'failure', ?, ?)`,
		be.f.ID, end-60_000, end); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{evidenceKind("lint"): true}
	since := be.clockNow().Add(-sharedTimeoutWindow).UnixMilli()
	for name, log := range oomKillFixtures {
		t.Run(name, func(t *testing.T) {
			be.failedHead("2020202aaaa", "ci / lint (pull_request)", log, time.Hour)
			be.failedHead("d145047aaaa", "ci / lint (push)", log, time.Hour)
			var labels []string
			onBase := be.s.oomCorroboration(be.ctx, pr7, kinds, since, func(_, label string) {
				labels = append(labels, label)
			})
			if !onBase {
				t.Errorf("fixture %q: oomCorroboration onBase = false, want true (labels=%v)", name, labels)
			}
			gotPR := false
			for _, l := range labels {
				if l == "#20" {
					gotPR = true
					break
				}
			}
			if !gotPR {
				t.Errorf("fixture %q: corroborating PR #20 not noted (labels=%v)", name, labels)
			}
		})
	}
}

// Lint OOM kills corroborate via step-report exit-137 excerpts (without a
// literal "killed" substring), and a merge-line candidate's lint OOM kill
// holds the ejected PR and recovers when main moves.
func TestSharedOOMLintPrefilterAndCandidateRecovery(t *testing.T) {
	openOtherLint := func(be *bsEnv, n int, sha, log string, ago time.Duration) {
		p := bsPR
		p.Number, p.HeadRef, p.HeadSHA, p.BaseRef = n, fmt.Sprintf("other-%d", n), sha, "main"
		be.pullHook("opened", p)
		be.s.Wait()
		be.failedHead(sha, "ci / lint (pull_request)", log, ago)
	}
	baseLintOOM := func(be *bsEnv, sha, log string, ago time.Duration) {
		be.failedHead(sha, "ci / lint (push)", log, ago)
		end := be.clockNow().Add(-ago).UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at)
			VALUES (?, 'me/app', ?, ?, 'ci.yml', 'lint', 'push', 'main', ?, '', 'failure', ?, ?)`, be.f.ID, 900+int(end%1000), 900, sha, end-60_000, end); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("step-report exit-137 prefilter", func(t *testing.T) {
		be := newBabysitEnvOn(t, "forgejo")
		be.sg.files[".forgejo/workflows/ci.yml"] = ciOnEdit
		be.sg.noRetry = true
		be.runnerOnline()
		head7, head8 := "7777777aaaa", "8888888cccc"
		be.queuedDraft(7, "add-export", head7)
		be.queuedDraft(8, "add-import", head8)
		be.draftChecks(head7, CommitCheck{State: CheckSuccess, ID: 5, Description: "Successful in 4m"}, CommitCheck{State: CheckSuccess, ID: 6, Description: "Has been skipped"})
		be.draftChecks(head8, CommitCheck{State: CheckSuccess, ID: 7, Description: "Successful in 4m"}, CommitCheck{State: CheckSuccess, ID: 8, Description: "Has been skipped"})
		openOtherLint(be, 20, "2020202aaaa", "=== golangci failed (exit 137) ===\n::error title=golangci::failed (exit 137)\n", 2*time.Hour)
		openOtherLint(be, 21, "2121212bbbb", "::error title=golangci::failed (exit 137)\n", time.Hour)
		be.sg.sm.Lock()
		be.sg.logs["ci / lint (pull_request)"] = run7032LintLog
		be.sg.sm.Unlock()
		be.sg.setChecks(head7,
			CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess, ID: 9, Description: "Successful in 16m"},
			CommitCheck{Name: "ci / e2e (pull_request)", State: CheckSuccess, ID: 10, Description: "Successful in 18m"},
			CommitCheck{Name: "ci / lint (pull_request)", State: CheckFailed, ID: 11, Description: "Failing after 7m"},
		)
		be.poll()
		be.s.Wait()
		be.step()
		b := be.babysitOf(7)
		if b.State != BabysitWatching || b.Round != 0 || len(be.jobs()) != 0 ||
			!strings.Contains(b.Wait, "ci / lint (pull_request)") ||
			!strings.Contains(b.Wait, "CI is short of memory") ||
			!strings.Contains(b.Wait, "out of the merge line until main moves on") {
			t.Fatalf("#7 after lint OOM: %+v jobs %v", b, be.jobs())
		}
		if pr := be.pr(7); pr.QueuedAt != nil {
			t.Fatalf("#7 still holds the line: %+v", pr)
		}
		if n, _, _ := be.oomTasks(); n != 1 {
			t.Fatalf("oom tasks %d, want 1", n)
		}
	})

	setupCandidateEject := func(t *testing.T, lintLog string) (*bsEnv, string) {
		t.Helper()
		be := newBabysitEnvOn(t, "forgejo")
		be.sg.files[".forgejo/workflows/ci.yml"] = ciOnEdit
		be.sg.noRetry = true
		be.runnerOnline()
		head7 := "7777777aaaa"
		be.queuedDraft(7, "add-export", head7)
		be.draftChecks(head7, CommitCheck{State: CheckSuccess, ID: 5, Description: "Successful in 4m"}, CommitCheck{State: CheckSuccess, ID: 6, Description: "Has been skipped"})
		baseLintOOM(be, "d145047aaaa", "=== golangci failed (exit 137) ===\n::error title=golangci::failed (exit 137)\n", time.Hour)
		be.sg.sm.Lock()
		be.sg.logs["ci / lint (push)"] = lintLog
		be.sg.sm.Unlock()
		be.sg.setChecks(head7,
			CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess, ID: 9, Description: "Successful in 16m"},
			CommitCheck{Name: "ci / lint (pull_request)", State: CheckSuccess, ID: 10, Description: "Successful in 6m"},
		)
		pr := be.pr(7)
		now := be.s.nowMS()
		headsJSON := fmt.Sprintf(`[{"pr_id":%d,"number":7,"sha":%q}]`, pr.ID, head7)
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, created_at)
			VALUES (?, ?, ?, ?, 'd145047aaaa', ?, 0, 'wp-queue/main/7', 'cand2222bbbb', 'running', ?)`,
			pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID, headsJSON, now-60_000)
		if err != nil {
			t.Fatal(err)
		}
		stID, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		st := &queueStack{
			ID: stID, ForgeID: pr.ForgeID, Repo: pr.Repo, BaseRef: pr.BaseRef,
			PRID: pr.ID, BaseSHA: "d145047aaaa",
			Heads:     []stackHead{{PRID: pr.ID, Number: 7, SHA: head7}},
			Branch:    "wp-queue/main/7",
			CommitSHA: "cand2222bbbb",
			State:     stackRunning,
		}
		ls := &lineState{
			ref:  lineOf(pr),
			f:    be.f,
			prs:  map[int64]*PullRequest{pr.ID: pr},
			rows: map[int64]*queueStack{st.ID: st},
			polls: map[int64]candPoll{st.ID: {
				state: candFailed,
				note:  "ci / lint (push) failed",
				check: CommitCheck{Name: "ci / lint (push)", State: CheckFailed, URL: "https://git.example.com/me/app/actions/runs/7032/jobs/5"},
			}},
		}
		if err := be.s.lineEjectAct(be.ctx, ls, lineAction{Kind: lineEject, PR: pr.ID, Cand: st.ID}); err != nil {
			t.Fatalf("lineEjectAct: %v", err)
		}
		be.s.Wait()
		be.step()
		return be, head7
	}

	t.Run("merge-line candidate lint kill", func(t *testing.T) {
		be, head7 := setupCandidateEject(t, run7032LintLog)
		b := be.babysitOf(7)
		if b.State != BabysitWatching || b.Round != 0 || len(be.jobs()) != 0 ||
			!strings.Contains(b.Wait, "ci / lint (push)") ||
			!strings.Contains(b.Wait, "CI is short of memory") {
			t.Fatalf("#7 after candidate lint kill: %+v jobs %v", b, be.jobs())
		}
		if n, _, _ := be.oomTasks(); n != 1 {
			t.Fatalf("oom tasks %d, want 1", n)
		}
		be.sg.baseTip = "tip-2"
		be.sg.behind = map[string]bool{head7: true}
		be.step()
		if u := be.sg.updatedPRs(); len(u) != 1 || u[0] != 7 {
			t.Fatalf("updates after main moved: %v (wait %q)", u, be.babysitOf(7).Wait)
		}
		b = be.babysitOf(7)
		if !strings.Contains(b.Wait, "tried again on the new main: merged main into it") {
			t.Fatalf("#7 wait after main moved: %q", b.Wait)
		}
		if st := be.s.sharedTimeoutState(be.ctx, b); st.Tries != 1 || st.Retry || st.Tip != "tip-2" {
			t.Fatalf("sharedTimeoutState after main moved: %+v", st)
		}
		if n, _, _ := be.oomTasks(); n != 1 {
			t.Fatalf("oom tasks after main moved: %d, want 1", n)
		}
	})

	t.Run("genuine lint finding on candidate is not shared OOM", func(t *testing.T) {
		const genuine = "=== golangci failed (exit 1) ===\ninternal/core/foo.go:12:3: unused var\n::error title=golangci::failed (exit 1)\n"
		be, _ := setupCandidateEject(t, genuine)
		if ev := be.s.sharedTimeoutOf(be.ctx, be.pr(7)); ev != nil {
			t.Fatalf("sharedTimeoutOf = %+v, want nil", ev)
		}
		if n, _, _ := be.oomTasks(); n != 0 {
			t.Fatalf("oom tasks %d, want 0", n)
		}
		if w := be.babysitOf(7).Wait; strings.Contains(w, "short of memory") {
			t.Fatalf("held as OOM: %q", w)
		}
	})
}

// A read that fails while filing a shared CI task is an error the caller
// files again on, never "nobody to file it as" (audit #3954.6): both filers
// share repoTaskWriter.
func TestSharedTaskFilingReportsAFailedRead(t *testing.T) {
	pe := newPREnv(t, "forgejo")
	if _, err := pe.s.db.W.Exec(`ALTER TABLE users RENAME TO users_gone`); err != nil {
		t.Fatal(err)
	}
	if key, err := pe.s.fileSharedOOM(pe.ctx, pe.f.ID, "me/app", "seen\n"); err == nil {
		t.Errorf("shared OOM: %q with no error, though the owner couldn't be read", key)
	}
	if key, err := pe.s.fileCILimits(pe.ctx, pe.f.ID, "me/app", "problem", nil, "seen\n"); err == nil {
		t.Errorf("CI limits: %q with no error, though the owner couldn't be read", key)
	}
	if _, err := pe.s.db.W.Exec(`ALTER TABLE users_gone RENAME TO users`); err != nil {
		t.Fatal(err)
	}
	if key, err := pe.s.fileSharedOOM(pe.ctx, pe.f.ID, "me/app", "seen\n"); err != nil || key == "" {
		t.Errorf("shared OOM once readable: %q %v", key, err)
	}
}
