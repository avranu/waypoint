package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// disarm leaves #n as a pull request nobody asked to merge.
func (be *bsEnv) disarm(n int) {
	be.t.Helper()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = NULL, arm_declined = 1 WHERE number = ?`, n); err != nil {
		be.t.Fatal(err)
	}
}

// rested says #7's babysit has waited on the same thing for d.
func (be *bsEnv) rested(d time.Duration) {
	be.t.Helper()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET wait_at = ? WHERE pr_id = ?`, be.s.now().Add(-d).UnixMilli(), be.pr(7).ID); err != nil {
		be.t.Fatal(err)
	}
}

func (be *bsEnv) revive() {
	be.t.Helper()
	be.s.reviveStaleBabysits(be.ctx)
	be.s.Wait()
}

func (be *bsEnv) personRequests() int {
	be.t.Helper()
	var n int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM requests WHERE tool_use_id LIKE ?`, personRequestKey+"%").Scan(&n); err != nil {
		be.t.Fatal(err)
	}
	return n
}

// startRested is #7 under a babysit that has held the given wait for d.
func startRested(t *testing.T, state, wait string, d time.Duration) *bsEnv {
	t.Helper()
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.setBabysitState(state, wait, false)
	be.rested(d)
	return be
}

// A babysit left waiting for nobody gets the assessor once; when the
// assessor's round moves nothing it rests out of the merge line, nobody
// asked (WP-930), and no round runs before the rest is over.
func TestWatchdogSendsTheAssessorThenRests(t *testing.T) {
	be := startRested(t, BabysitNeedsPerson, "a round found nothing it could change", 7*time.Hour)
	be.revive()
	b := be.babysit()
	jobs := be.jobs()
	if len(jobs) != 1 || len(b.Rounds) != 1 || !b.Rounds[0].Assessor {
		t.Fatalf("no assessor round: %+v jobs %v", b, jobs)
	}
	be.finish(jobs[0], false)
	be.setBabysitState(BabysitNeedsPerson, "a round found nothing it could change", false)
	be.rested(7 * time.Hour)
	be.revive()
	b = be.babysit()
	if len(be.jobs()) != 1 || !strings.HasPrefix(b.Wait, restWait) || !resting(lastRound(b)) {
		t.Fatalf("a second assessor on the same head: %+v jobs %v", b, be.jobs())
	}
	var asked int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM requests WHERE tool_use_id LIKE ?`, parkRequestKey+"%").Scan(&asked); err != nil || asked != 0 {
		t.Fatalf("park questions = %d, %v", asked, err)
	}
	be.rested(48 * time.Hour)
	be.revive()
	if len(be.jobs()) != 1 {
		t.Fatalf("a resting babysit got another round: %v", be.jobs())
	}
}

// Comments only a person can settle get one request, with no agent sent.
func TestWatchdogAsksAboutPersonComments(t *testing.T) {
	be, ref := restedOnComment(t, func(be *bsEnv) *Actor { return be.admin })
	be.revive()
	be.rested(30 * time.Hour)
	be.revive()
	if n := be.personRequests(); n != 1 {
		t.Fatalf("requests = %d", n)
	}
	if len(be.jobs()) != 0 {
		t.Errorf("an agent was sent to a person's own verdict: %v", be.jobs())
	}
	var body string
	if err := be.s.db.R.QueryRow(`SELECT body FROM requests WHERE tool_use_id LIKE ?`, personRequestKey+"%").Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "Handle empty rows.") || !strings.Contains(body, "app/export.go:4") || strings.Contains(body, ref) || strings.Contains(body, "An agent") || !strings.Contains(body, "/agents?tab=pulls&pr=") || !strings.Contains(body, "Dismiss") {
		t.Errorf("request body = %q", body)
	}
}

// A wait from before WP-759 on a comment an agent left goes to the assessor,
// with no request for its owner.
func TestWatchdogSendsTheAssessorToAnAgentsHold(t *testing.T) {
	be, ref := restedOnComment(t, func(be *bsEnv) *Actor { return be.agent })
	be.revive()
	b := be.babysit()
	if len(be.jobs()) != 1 || b.State != BabysitWorking || !b.Rounds[0].Assessor || !slices.Contains(b.Rounds[0].Comments, ref) {
		t.Fatalf("no assessor round: %+v", b)
	}
	if be.personRequests() != 0 {
		t.Error("a person was asked to do an agent's work")
	}
}

// restedOnComment is #7's babysit resting 7 hours on a review comment that
// actor left for a person.
func restedOnComment(t *testing.T, actor func(*bsEnv) *Actor) (*bsEnv, string) {
	t.Helper()
	be := newBabysitEnv(t)
	be.sg.threads = humanThread()
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	ref := be.comment("501").Ref
	if _, err := be.s.AckReviewComments(be.ctx, actor(be), AckInput{IDs: []string{ref}, Verdict: "needs-person", Note: "A product call."}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.setBabysitState(BabysitNeedsPerson, "1 review comment waits for a person: "+ref, false)
	be.rested(7 * time.Hour)
	return be, ref
}

// refusedAndRested is #7's babysit resting 7 hours on round 1's fix refused
// for a protected file; mine says the pull request changes that file itself.
func refusedAndRested(t *testing.T, mine bool) *bsEnv {
	t.Helper()
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	if mine {
		be.sg.mu.Lock()
		be.sg.diffs["7777777aaaa"] = "diff --git a/.github/scripts/run.py b/.github/scripts/run.py\n--- a/.github/scripts/run.py\n+++ b/.github/scripts/run.py\n@@ -1 +1 @@\n-a\n+b\n"
		be.sg.mu.Unlock()
		if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET files_sha = '' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
	}
	be.start(pr)
	be.ci("7777777aaaa", CheckFailed)
	jobs := be.jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs %v", jobs)
	}
	be.refuseProtected(jobs[0], ".github/scripts/run.py")
	if b := be.babysit(); b.State != BabysitNeedsPerson || !waitsForSession(b) {
		t.Fatalf("not handed to a session: %+v", b)
	}
	be.rested(7 * time.Hour)
	return be
}

// A fix refused for protected files the pull request doesn't change itself
// gets the assessor's round once rested (WP-1043): before WP-750 a base
// merge's CI files were refused that way and the handoff sat for a week.
func TestWatchdogRevivesRefusalOutsideDiff(t *testing.T) {
	be := refusedAndRested(t, false)
	be.revive()
	b := be.babysit()
	jobs := be.jobs()
	if len(jobs) != 2 || len(b.Rounds) != 2 || !b.Rounds[1].Assessor {
		t.Fatalf("no assessor round: %+v jobs %v", b, jobs)
	}
	be.refuseProtected(jobs[1], ".github/scripts/run.py")
	be.rested(7 * time.Hour)
	be.revive()
	if len(be.jobs()) != 2 {
		t.Fatalf("a second assessor on the same head: %v", be.jobs())
	}
}

// One the pull request changes itself stays with the session's task.
func TestWatchdogLeavesRefusalInDiff(t *testing.T) {
	be := refusedAndRested(t, true)
	be.revive()
	if len(be.jobs()) != 1 || !waitsForSession(be.babysit()) {
		t.Fatalf("acted: jobs %v, %+v", be.jobs(), be.babysit())
	}
}

// What is someone else's to lift, or hasn't rested long, is left alone.
func TestWatchdogLeavesAlone(t *testing.T) {
	for _, tc := range []struct {
		name, state, wait string
		rest              time.Duration
	}{
		{"not long enough", BabysitNeedsPerson, "a round found nothing it could change", 2 * time.Hour},
		{"parked", BabysitNeedsPerson, parkWait + " on the assessor's question", 30 * time.Hour},
		{"protected files", BabysitNeedsPerson, "a round needed protected files changed", 30 * time.Hour},
		{"review gate", BabysitNeedsPerson, "review gate: audit #3 found something", 30 * time.Hour},
		{"change request", BabysitNeedsPerson, "carol asked for changes", 30 * time.Hour},
		{"watching for something else", BabysitWatching, "waiting for a runner", 30 * time.Hour},
		{"outside PR", BabysitNeedsPerson, outsidePRWait, 30 * time.Hour},
		{"waiting for a person", BabysitNeedsPerson, "waiting for a person to decide", 30 * time.Hour},
		{"goal drift stop", BabysitNeedsPerson, driftStopReason + `drifts from goal "ship v2"`, 30 * time.Hour},
		{"stacked on closed PR", BabysitNeedsPerson, stackClosedPrefix + ": main", 30 * time.Hour},
		{"human draft PR", BabysitNeedsPerson, reasonDraft, 30 * time.Hour},
		{"merge refused", BabysitNeedsPerson, mergeFailedNote + "the person who armed it is gone", 30 * time.Hour},
		{"cancelled checks", BabysitNeedsPerson, cancelledChecksWait + "ci / test), not failed by the code; Waypoint re-ran them 3 times and they were cancelled again.", 30 * time.Hour},
		{"full run stalled", BabysitNeedsPerson, "full run hasn't finished since it was marked ready (1 of 3 checks) in 120m (default)", 30 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := startRested(t, tc.state, tc.wait, tc.rest)
			be.revive()
			if len(be.jobs()) != 0 || be.personRequests() != 0 {
				t.Fatalf("acted: jobs %v, requests %d, %+v", be.jobs(), be.personRequests(), be.babysit())
			}
		})
	}
}

// A babysit whose checks seem to have stopped reads them again, hourly: a
// stale read kept a pull request saying "checks running" for good.
func TestWatchdogReadsStaleChecks(t *testing.T) {
	for _, wait := range []string{
		checksWait + " on 7777777",
		"checks haven't been read yet",
		joinLineWait + "main" + joinLineChecksError,
	} {
		t.Run(wait, func(t *testing.T) { testWatchdogReadsStaleChecks(t, wait) })
	}
}

func testWatchdogReadsStaleChecks(t *testing.T, wait string) {
	be := startRested(t, BabysitWatching, wait, 2*time.Hour)
	state := func() string {
		var s string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM ci_heads WHERE sha = '7777777aaaa'`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	be.sg.setChecks("7777777aaaa", CommitCheck{Name: "ci / test", State: CheckSuccess})
	be.revive()
	if got := state(); got != "passed" {
		t.Fatalf("checks weren't read again: %q", got)
	}
	be.setBabysitState(BabysitWatching, wait, false)
	be.rested(2 * time.Hour)
	be.sg.setChecks("7777777aaaa", CommitCheck{Name: "ci / test", State: CheckFailed})
	be.revive()
	if got := state(); got != "passed" {
		t.Errorf("read again within the hour: %q", got)
	}
}

// A ready pull request nobody armed is brought up to date with its base,
// and its checks are watched again.
func TestReadyCatchUp(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.disarm(7)
	be.sg.behind = map[string]bool{"7777777aaaa": true}
	be.ci("7777777aaaa", CheckSuccess)
	b := be.babysit()
	if be.sg.updated() != 1 || b.State != BabysitWatching || !strings.HasPrefix(b.Wait, checksWait+" after merging") {
		t.Fatalf("updates %d: %+v", be.sg.updated(), b)
	}
	if len(be.sg.merged()) != 0 {
		t.Errorf("merged an unarmed pull request: %+v", be.sg.merged())
	}
}

// Only a few at a time per base: a run of them mustn't take the CI pool.
func TestReadyCatchUpLimit(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.disarm(7)
	for _, n := range []int{8, 9} {
		p := bsPR
		p.Number, p.HeadRef, p.HeadSHA = n, fmt.Sprintf("other-%d", n), fmt.Sprintf("%d%d%d%daaaa", n, n, n, n)
		// Independent branches should touch distinct files so proactive PR overlap
		// detection does not treat them as conflicting with #7.
		setOverlapDiff(be, p.HeadSHA, fmt.Sprintf("diff --git a/app/other_%d.go b/app/other_%d.go\n--- /dev/null\n+++ b/app/other_%d.go\n@@ -0,0 +1,2 @@\n+package app\n+var other%d = %d\n", n, n, n, n, n))
		be.pullHook("opened", p)
		be.s.Wait()
		be.drain()
		if _, err := be.s.StartBabysit(be.ctx, be.agent, be.pr(n).ID, BabysitInput{Via: "ship"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.disarm(n)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET state = ?, wait = ?, wait_at = ?, job_id = NULL WHERE pr_id = ?`,
			BabysitWatching, checksWait+" after merging main into it", be.s.nowMS(), be.pr(n).ID); err != nil {
			t.Fatal(err)
		}
	}
	be.sg.behind = map[string]bool{"7777777aaaa": true}
	be.sg.setChecks("7777777aaaa", CommitCheck{Name: "ci / test", State: CheckSuccess})
	be.poll()
	be.s.Wait()
	be.step()
	if be.sg.updated() != 0 || be.babysit().State != BabysitReady {
		t.Fatalf("updates %d: %+v", be.sg.updated(), be.babysit())
	}
}

// A conflict found on the way sends a round to settle it.
func TestReadyCatchUpConflict(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.disarm(7)
	be.sg.behind = map[string]bool{"7777777aaaa": true}
	be.sg.updateErr = &forgeAPIError{method: "POST", path: "/repos/me/app/pulls/7/update", status: 409, body: "merge conflict"}
	be.ci("7777777aaaa", CheckSuccess)
	be.step()
	if len(be.jobs()) != 1 {
		t.Fatalf("no round for the conflict: %+v", be.babysit())
	}
}

// With no merge coming, a late minor finding gets one closing round.
func TestLateMinorClosingRoundWhenUnarmed(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT OR IGNORE INTO forge_people(forge_id, login, user_id) VALUES (?, 'mirror', NULL)`, be.f.ID); err != nil {
		t.Fatal(err)
	}
	carol := PRNote{ID: "601", Kind: "comment", Author: "carol", Body: "Should exports include archived rows?", At: be.clockNow()}
	be.sg.setNotes(carol)
	pr := be.open()
	be.start(pr)
	be.disarm(7)
	be.ci("7777777aaaa", CheckSuccess)
	jobs := be.jobs()
	if len(jobs) != 1 {
		t.Fatalf("no round for carol's comment: %+v", be.babysit())
	}
	if _, err := be.s.AckReviewComments(be.ctx, be.roundAgent(jobs[0]), AckInput{IDs: []string{be.comment("601").Ref}, Verdict: VerdictRejected, Note: "Archived rows stay out, as the spec says."}); err != nil {
		t.Fatal(err)
	}
	be.setClock(be.clockNow().Add(10 * time.Minute))
	be.sg.setNotes(carol, PRNote{ID: "602", Kind: "comment", Author: "mirror", At: be.clockNow(),
		Body: "**coderabbitai[bot]** commented on GitHub:\n\n_⚠️ Potential issue_ | _🟡 Minor_\n\nTrim the name before comparing.\n\n<!-- mirror:comment github 9 -->"})
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, jobs[0]); err != nil {
		t.Fatal(err)
	}
	be.push("8888888bbbb")
	be.finish(jobs[0], true)
	be.ci("8888888bbbb", CheckSuccess)
	be.step()
	jobs = be.jobs()
	if len(jobs) != 2 {
		t.Fatalf("no closing round: %+v", be.babysit())
	}
	if b := be.babysit(); !slices.Contains(b.Rounds[len(b.Rounds)-1].Comments, be.comment("602").Ref) {
		t.Errorf("the round wasn't given the finding: %+v", b.Rounds)
	}
	be.finish(jobs[1], false)
	be.step()
	if len(be.jobs()) != 2 {
		t.Errorf("offered twice: %v", be.jobs())
	}
}

// A comment verified with no reply gets one, once: Forgejo before 18 can't resolve a
// thread, and silence reads as ignored.
func TestVerifiedCommentGetsOneReply(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = oneFinding
	pr := be.open()
	be.start(pr)
	var finding *PRReviewComment
	for _, c := range be.comments() {
		if c.FindingID != 0 {
			finding = c
		}
	}
	if finding == nil {
		t.Fatalf("no finding: %+v", be.comments())
	}
	if err := be.s.write(be.ctx, SystemActor(), func(t *tx) error {
		_, err := be.s.setFindingState(be.ctx, t, finding.FindingID, FindingFixed, byVerify("m"), "8888888bbbb", "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		n := 0
		for _, r := range be.sg.replies {
			if strings.Contains(r, verifiedReply) {
				n++
			}
		}
		return n
	}
	be.step()
	if c := be.comment(finding.extID); c.Verdict != VerdictVerified || count() != 1 {
		t.Fatalf("verified = %+v replies %v", c, be.sg.replies)
	}
	be.step()
	if count() != 1 {
		t.Errorf("replied again: %v", be.sg.replies)
	}
}

// A round's own job token records verdicts on its pull request's audit,
// and nothing else: it still can't ask for audits, or touch another's.
func TestRoundMarksItsOwnAuditFindings(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	pr := be.openMine()
	be.start(pr)
	be.s.Wait()
	running := be.env.poll(be.admin, box, RunnerPoll{}).Job
	if running == nil {
		t.Fatal("no audit job")
	}
	be.ci("7777777aaaa", CheckSuccess)
	be.step()
	id := be.auditID()
	be.finishAudit(running, "done", [2]string{"high", "Anyone exports"})
	b := be.babysit()
	if b.JobID == 0 {
		t.Fatalf("no round: %+v", b)
	}
	token := func(job int64) *Actor {
		a := *be.agent
		a.RunnerJob, a.Permissions = job, permissionSet(jobTokenPermissions)
		return &a
	}
	mark := MarkFindings{IDs: []string{itoa64(id) + ".1"}, State: "fixed", Note: "Reverted."}
	var pe *PermissionError
	if _, err := be.s.MarkAuditFindings(be.ctx, token(b.JobID+999), mark); !errors.As(err, &pe) {
		t.Fatalf("another job's token: %v", err)
	}
	if _, err := be.s.MarkAuditFindings(be.ctx, token(b.JobID), mark); err != nil {
		t.Fatalf("the round's own token: %v", err)
	}
	if todo := be.s.auditTodo(be.ctx, pr.ID); len(todo) != 0 {
		t.Errorf("still to do: %+v", todo)
	}
}

// A babysit whose step is running (its lock is held) is passed over: the
// stale-babysit job goes on to the next one instead of waiting for the lock.
func TestWatchdogPassesOverALockedBabysit(t *testing.T) {
	be, prs, _ := twoBabysits(t)
	wait := checksWait + " on 7777777"
	// The first has waited longest, so the job reaches it first.
	for i, d := range []time.Duration{3 * time.Hour, 2 * time.Hour} {
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET state = ?, wait = ?, job_id = NULL, wait_at = ? WHERE pr_id = ? AND ended_at IS NULL`,
			BabysitWatching, wait, be.s.now().Add(-d).UnixMilli(), prs[i].ID); err != nil {
			t.Fatal(err)
		}
	}
	unlock := be.s.babysitLocks.lock(prs[0].ID)
	defer unlock()
	within(t, "reviveStaleBabysits", func() { be.s.reviveStaleBabysits(be.ctx) })
	if _, ok := be.s.staleChecksRead.Load(prs[0].ID); ok {
		t.Error("the babysit whose step was running was handled")
	}
	if _, ok := be.s.staleChecksRead.Load(prs[1].ID); !ok {
		t.Error("the babysit after the locked one was not handled")
	}
}

// A pull request stuck at the merge-line join gate with CINone and no Actions
// run on its head moves to needs_person instead of waiting silently forever.
func TestWatchdogAlertsWhenNoCIRunStarted(t *testing.T) {
	wait := joinLineWait + "main" + joinLineChecksError
	setup := func(t *testing.T, withHistory bool, runs []ActionRun) *bsEnv {
		t.Helper()
		be := startRested(t, BabysitWatching, wait, 2*time.Hour)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE forges SET kind = 'forgejo' WHERE id = ?`, be.f.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET state = 'draft', wip_auto = 1, ci_state = ?, ci_sha = head_sha WHERE id = ?`, CINone, be.pr(7).ID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE ci_heads SET state = ? WHERE sha = '7777777aaaa'`, CINone); err != nil {
			t.Fatal(err)
		}
		be.setClock(be.clockNow().Add(2 * time.Hour))
		be.sg.setChecks("7777777aaaa")
		if withHistory {
			pr := be.pr(7)
			id, err := be.s.trackHead(be.ctx, pr.ForgeID, pr.Repo, "olderhead111")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE ci_heads SET state = ? WHERE id = ?`, CIPassed, id); err != nil {
				t.Fatal(err)
			}
		}
		rf := newRunsAtForge(be.sg)
		rf.runs = runs
		be.s.Forges = rf
		return be
	}

	t.Run("alerts when repo has CI and forge has no run", func(t *testing.T) {
		be := setup(t, true, nil)
		be.revive()
		b := be.babysit()
		if b.State != BabysitNeedsPerson || !strings.Contains(b.Wait, "no CI run started on 7777777") {
			t.Fatalf("babysit = %s %q, want needs_person about missing CI run", b.State, b.Wait)
		}
		// A later babysit sweep on the same head must preserve needs_person.
		be.step()
		b = be.babysit()
		if b.State != BabysitNeedsPerson || !strings.Contains(b.Wait, "no CI run started on 7777777") {
			t.Fatalf("after step, babysit = %s %q, want needs_person preserved", b.State, b.Wait)
		}
	})

	t.Run("stays watching when a CI run exists", func(t *testing.T) {
		be := setup(t, true, []ActionRun{{ID: 1, CommitSHA: "7777777aaaa", Status: "waiting"}})
		be.revive()
		b := be.babysit()
		if b.State != BabysitWatching {
			t.Fatalf("babysit = %s %q, want watching", b.State, b.Wait)
		}
	})

	t.Run("stays watching when repo has no CI history or required checks", func(t *testing.T) {
		be := setup(t, false, nil)
		be.revive()
		b := be.babysit()
		if b.State != BabysitWatching {
			t.Fatalf("babysit = %s %q, want watching", b.State, b.Wait)
		}
	})

	t.Run("alerts on github forge without calling ActionRunsAt", func(t *testing.T) {
		be := setup(t, true, nil)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE forges SET kind = 'github' WHERE id = ?`, be.f.ID); err != nil {
			t.Fatal(err)
		}
		be.s.Forges = be.sg // plain shipForge without ActionRunsAt
		be.revive()
		b := be.babysit()
		if b.State != BabysitNeedsPerson || !strings.Contains(b.Wait, "no CI run started on 7777777") {
			t.Fatalf("babysit = %s %q, want needs_person on github forge", b.State, b.Wait)
		}
	})

	t.Run("does not treat a pending head as CI history", func(t *testing.T) {
		be := setup(t, false, nil)
		pr := be.pr(7)
		if _, err := be.s.trackHead(be.ctx, pr.ForgeID, pr.Repo, "pendinghead111"); err != nil {
			t.Fatal(err)
		}
		be.revive()
		b := be.babysit()
		if b.State != BabysitWatching {
			t.Fatalf("babysit = %s %q, want watching when only pending head exists", b.State, b.Wait)
		}
	})

	t.Run("does not alert when check refresh fails", func(t *testing.T) {
		be := setup(t, true, nil)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE forges SET kind = 'github' WHERE id = ?`, be.f.ID); err != nil {
			t.Fatal(err)
		}
		be.s.Forges = checksErrForge{be.sg}
		be.revive()
		b := be.babysit()
		if b.State != BabysitWatching {
			t.Fatalf("babysit = %s %q, want watching when check read failed", b.State, b.Wait)
		}
	})

	t.Run("alerts on repos with required checks and recovers on late CI pass", func(t *testing.T) {
		be := setup(t, false, nil)
		if err := be.s.SetRepoMergePolicy(be.ctx, be.admin, be.p.Key, be.repo.ID, MergePolicyInput{RequiredChecks: &[]string{"ci / test"}}); err != nil {
			t.Fatal(err)
		}
		be.setBabysitState(BabysitWatching, "required check ci / test hasn't reported", false)
		be.rested(2 * time.Hour)
		be.revive()
		b := be.babysit()
		if b.State != BabysitNeedsPerson || !strings.Contains(b.Wait, "no CI run started on 7777777") {
			t.Fatalf("babysit = %s %q, want needs_person on repo with required checks", b.State, b.Wait)
		}
		// Periodic sweep while still CINone keeps needs_person.
		be.step()
		if b = be.babysit(); b.State != BabysitNeedsPerson {
			t.Fatalf("after step while CINone, babysit = %s %q, want needs_person", b.State, b.Wait)
		}
		// After an hour, checks pass without a pending webhook; revive re-reads
		// checks even from needs_person and moves the PR back to watching/queued.
		be.sg.setChecks("7777777aaaa", CommitCheck{Name: "ci / test", State: CheckSuccess})
		be.setClock(be.clockNow().Add(2 * time.Hour))
		be.revive()
		be.s.Wait()
		be.drain()
		be.step()
		b = be.babysit()
		if b.State == BabysitNeedsPerson {
			t.Fatalf("after late CI pass, babysit stuck in needs_person: %s %q", b.State, b.Wait)
		}
		if !slices.Contains(queueStates, b.State) && b.State != BabysitMerged {
			t.Fatalf("after late CI pass, babysit state = %q, want queued or merged", b.State)
		}
	})
}

// WP-2456: the 6h watchdog must not flip an outside PR out of needs_person or
// loop appending dead session rounds every 6h on a permanent gate refusal
// (such as a fork PR).
func TestWatchdogDoesNotReviveOutsidePROrLoopPermanentSessionHandover(t *testing.T) {
	t.Run("outside PR stays untouched even with revivable wait", func(t *testing.T) {
		// Use a normally-revivable wait string so this directly exercises the
		// pr.Outside early guard rather than staleWaitRevivable.
		be := startRested(t, BabysitNeedsPerson, "a round found nothing it could change", 8*time.Hour)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET outside = 1 WHERE id = ?`, be.pr(7).ID); err != nil {
			t.Fatal(err)
		}
		be.revive()
		b := be.babysit()
		if b.State != BabysitNeedsPerson || len(be.jobs()) != 0 || len(b.Rounds) != 0 {
			t.Fatalf("watchdog acted on outside PR: state=%s wait=%q jobs=%v rounds=%+v", b.State, b.Wait, be.jobs(), b.Rounds)
		}
	})

	t.Run("live session handover is not revived by watchdog", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		nowMS := be.s.nowMS()
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, state, cwd, started_at, last_seen_at) VALUES (?, 'm1', 'sess-live-1', 'claude', 'claude', 'working', '/tmp', ?, ?)`,
			be.admin.User.ID, nowMS, nowMS)
		if err != nil {
			t.Fatal(err)
		}
		sessID, _ := res.LastInsertId()
		roundsJSON := `[{"n":1,"sha":"7777777aaaa","to":"session","why":"handed to session","recoverable":false}]`
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET state = ?, wait = ?, session_id = ?, round = 1, round_sha = '7777777aaaa', rounds = ?, job_id = NULL, wait_at = ? WHERE pr_id = ?`,
			BabysitNeedsPerson, "round 1 handed over: handed to session", sessID, roundsJSON, be.s.now().Add(-8*time.Hour).UnixMilli(), pr.ID); err != nil {
			t.Fatal(err)
		}
		be.revive()
		b := be.babysit()
		if len(b.Rounds) != 1 || len(be.jobs()) != 0 {
			t.Fatalf("watchdog acted on live-session handover: rounds=%+v jobs=%v", b.Rounds, be.jobs())
		}
	})

	t.Run("permanent gate refusal does not append dead session rounds every 6h", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		// Turn PR #7 into a fork on the forge so babysitGateFor permanently refuses runner dispatch.
		be.sg.mu.Lock()
		fp := bsPR
		fp.HeadRepo = "other/app"
		be.sg.prs[mk(be.f, pr.Repo, pr.Number)] = &fp
		be.sg.mu.Unlock()
		orig := be.s.Forges
		origPRs := orig.(ForgePRs)
		var reads int
		be.s.Forges = hookGetPRForge{ForgeClient: orig, ForgePRs: origPRs,
			onGetPR: func(ctx context.Context, fg *Forge, repo string, number int) (*ForgePR, error) {
				reads++
				return origPRs.GetPR(ctx, fg, repo, number)
			}}

		// Record round 1 handed over to session (non-recoverable) on the same head.
		roundsJSON := `[{"n":1,"sha":"7777777aaaa","to":"session","why":"it comes from a fork","recoverable":false}]`
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET state = ?, wait = ?, round = 1, round_sha = '7777777aaaa', rounds = ?, job_id = NULL, session_id = NULL, wait_at = ? WHERE pr_id = ?`,
			BabysitNeedsPerson, "round 1 needs a person (no live session): it comes from a fork", roundsJSON, be.s.now().Add(-8*time.Hour).UnixMilli(), pr.ID); err != nil {
			t.Fatal(err)
		}

		be.revive()
		be.rested(8 * time.Hour)
		be.revive()
		b := be.babysit()
		if len(b.Rounds) != 1 || len(be.jobs()) != 0 {
			t.Fatalf("watchdog appended dead rounds on fork PR: rounds=%+v jobs=%v", b.Rounds, be.jobs())
		}
		if reads == 0 {
			t.Fatal("the watchdog never read the gate: the test didn't reach the fork refusal")
		}
	})
}

// WP-2456: cancelled-only checks and stalled full runs refresh checks hourly
// without firing an LLM assessor round, so a late CI pass recovers cleanly.
func TestWatchdogRefreshesCancelledAndStalledFullRunWithoutFiringAssessor(t *testing.T) {
	for _, tc := range []struct {
		name, wait string
	}{
		{"cancelled checks", cancelledChecksWait + "ci / test), not failed by the code; Waypoint re-ran them 3 times and they were cancelled again."},
		{"stalled full run", "full run hasn't finished since it was marked ready (1 of 3 checks) in 120m (default)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := startRested(t, BabysitNeedsPerson, tc.wait, 8*time.Hour)
			be.sg.setChecks("7777777aaaa", CommitCheck{Name: "ci / test", State: CheckSuccess})
			be.revive()
			if len(be.jobs()) != 0 {
				t.Fatalf("watchdog fired an assessor job on %s: %v", tc.name, be.jobs())
			}
			var ciState string
			if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM ci_heads WHERE sha = '7777777aaaa'`).Scan(&ciState); err != nil {
				t.Fatal(err)
			}
			if ciState != "passed" {
				t.Fatalf("expected hourly check refresh to update ci_heads to passed, got %q", ciState)
			}
		})
	}
}

// A draft waits on a person only as isPersonalReason has it: armed, and not
// an automatic WIP draft. The watchdog still revives an auto-WIP draft's
// needs_person rest (review c10391).
func TestWatchdogRevivesAutoWIPDraft(t *testing.T) {
	be := startRested(t, BabysitNeedsPerson, reasonDraft, 30*time.Hour)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET wip_auto = 1 WHERE id = ?`, be.pr(7).ID); err != nil {
		t.Fatal(err)
	}
	be.revive()
	b := be.babysit()
	if len(be.jobs()) != 1 || len(b.Rounds) != 1 || !b.Rounds[0].Assessor {
		t.Fatalf("auto-WIP draft not revived: %+v jobs %v", b, be.jobs())
	}
}

// A failed forge read at the gate is no refusal: the watchdog goes ahead, as
// every other gate caller does, rather than leaving a dead session handover
// where it is for as long as the read fails (audit 4697.4, 4706.2, review
// c10390). The babysit's own session is cleared so the check is reached.
func TestWatchdogTransientGateReadDoesNotBlockRevival(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	roundsJSON := `[{"n":1,"sha":"7777777aaaa","to":"session","why":"no runner took it","recoverable":false}]`
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET state = ?, wait = ?, round = 1, round_sha = '7777777aaaa', rounds = ?, job_id = NULL, session_id = NULL, wait_at = ? WHERE pr_id = ?`,
		BabysitNeedsPerson, "round 1 needs a person (no live session): no runner took it", roundsJSON, be.s.now().Add(-8*time.Hour).UnixMilli(), pr.ID); err != nil {
		t.Fatal(err)
	}
	orig := be.s.Forges
	origPRs := orig.(ForgePRs)
	var reads int
	be.s.Forges = hookGetPRForge{ForgeClient: orig, ForgePRs: origPRs,
		onGetPR: func(ctx context.Context, fg *Forge, repo string, number int) (*ForgePR, error) {
			reads++
			if reads == 1 {
				return nil, errors.New("forge unavailable")
			}
			return origPRs.GetPR(ctx, fg, repo, number)
		}}
	be.revive()
	if reads == 0 {
		t.Fatal("the watchdog never read the gate")
	}
	b := be.babysit()
	if len(b.Rounds) < 2 {
		t.Fatalf("a transient gate read blocked the revival: state=%s wait=%q rounds=%+v jobs=%v", b.State, b.Wait, b.Rounds, be.jobs())
	}
}
