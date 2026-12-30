package core

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

// pushedStackEnv drives a stack decision (#10 onto #11) to its dispatched
// Stage-2 job, then slips #10's base back to main, so that whatever the Stage-2
// job reports pushing lands on a child still targeting the shared base. It
// returns the Stage-2 job and the decision to answer it with.
func pushedStackEnv(t *testing.T) (*bsEnv, int64, PROverlapDecision) {
	t.Helper()
	be := newOverlapEnv(t)
	be.runnerOnline()
	diff := `diff --git a/internal/core/foo.go b/internal/core/foo.go
--- a/internal/core/foo.go
+++ b/internal/core/foo.go
@@ -10,4 +10,5 @@ func foo() {
+	x()
`
	for _, sha := range []string{"10aaa", "11bbb", "m", "10new", "11new"} {
		setOverlapDiff(be, sha, diff)
	}
	for _, p := range []ForgePR{
		{Number: 10, Title: "PR Ten", HeadRef: "feat-10", HeadSHA: "10aaa"},
		{Number: 11, Title: "PR Eleven", HeadRef: "feat-11", HeadSHA: "11bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = p.Title + "\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 Stage-1 job, got %d", len(jobs))
	}
	dec := PROverlapDecision{
		Action: PROverlapActionStack, ParentPRNumber: 11, ChildPRNumber: 10,
		GoalAlignment: "g", ArchitecturePlan: "plan", Summary: "stack #10 onto #11",
	}
	be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})
	jobs = overlapReconcileJobs(t, be)
	if len(jobs) != 2 {
		t.Fatalf("expected Stage-2 job, got %d", len(jobs))
	}
	slipBase(t, be)
	dec.ImplementedOnBranch = "feat-10"
	return be, jobs[1], dec
}

// slipBase puts #10 back on main, on the forge and locally: someone retargeted
// it after Stage 1 stacked it.
func slipBase(t *testing.T, be *bsEnv) {
	t.Helper()
	be.sg.mu.Lock()
	if pr := be.sg.prs[mk(be.f, "me/app", 10)]; pr != nil {
		pr.BaseRef = "main"
	}
	be.sg.mu.Unlock()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'main' WHERE id = ?`, be.pr(10).ID); err != nil {
		t.Fatal(err)
	}
}

func pushedResult(dec PROverlapDecision) map[string]any {
	return map[string]any{"structured": dec, "pushed": true, "commit": "m", "commits": []string{"m"}}
}

func overlapState(t *testing.T, be *bsEnv) (status, stage string) {
	t.Helper()
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, stage FROM pr_overlaps LIMIT 1`).Scan(&status, &stage); err != nil {
		t.Fatal(err)
	}
	return status, stage
}

// wantPushedStackHeld asserts the one overlap row is still a pushed-stack row
// in wantStatus and that it holds #10 from merging.
func wantPushedStackHeld(t *testing.T, be *bsEnv, wantStatus, when string) {
	t.Helper()
	status, stage := overlapState(t, be)
	if status != wantStatus || stage != proverlap.StageRetarget {
		t.Fatalf("%s: row = %s/%s, want %s/%s", when, status, stage, wantStatus, proverlap.StageRetarget)
	}
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(10)); err != nil || why == "" {
		t.Fatalf("%s: #10 carries #11's merged commits on main but is not held (why=%q err=%v)", when, why, err)
	}
}

func (be *bsEnv) pauseAgents(paused bool) {
	be.t.Helper()
	cur, err := be.s.projectByID(be.ctx, be.s.db.R, be.p.ID)
	if err != nil {
		be.t.Fatal(err)
	}
	st := cur.Settings
	st.AgentsPaused = paused
	if _, err := be.s.UpdateProject(be.ctx, be.admin, be.p.Key, ProjectInput{Settings: &st}); err != nil {
		be.t.Fatal(err)
	}
}

func (be *bsEnv) overlapPush(number int, sha string) {
	be.t.Helper()
	pr := be.pr(number)
	be.pullHook("synchronize", ForgePR{
		Number: number, Title: pr.Title, Author: "claude",
		Body:    pr.Title + "\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: pr.BaseRef, HeadRef: pr.HeadRef, HeadRepo: "me/app", HeadSHA: sha, State: "open",
	})
	be.s.Wait()
}

// 5400.2: a push to the parent or the child while the retarget is waiting to be
// retried must not reset the row to detected/assess. With agents paused nothing
// would be dispatched for a reset row, so the child would lose its merge hold
// while carrying the parent's merged commits on the shared base.
func TestPROverlapPushedStackSurvivesPushesWhileRetargetPending(t *testing.T) {
	be, job, dec := pushedStackEnv(t)
	be.sg.baseErr = errors.New("forge down")
	be.endRound(job, "done", "", pushedResult(dec))
	slipBase(t, be)
	wantPushedStackHeld(t, be, PROverlapStatusApplying, "after the stage-2 push")

	be.pauseAgents(true)
	be.overlapPush(11, "11new")
	wantPushedStackHeld(t, be, PROverlapStatusApplying, "after a push to the parent")
	be.overlapPush(10, "10new")
	wantPushedStackHeld(t, be, PROverlapStatusApplying, "after a push to the child")
	if got := overlapReconcileJobs(t, be); len(got) != 2 {
		t.Fatalf("pushes during the retarget window enqueued runner jobs: got %d, want 2", len(got))
	}

	// The forge recovers: the retry finishes the stack on the new heads.
	be.pauseAgents(false)
	be.sg.baseErr = nil
	be.setClock(be.clockNow().Add(prReconcileRetryDelay + time.Minute))
	be.s.CheckPROverlaps(be.ctx)
	be.s.Wait()
	if status, _ := overlapState(t, be); status != PROverlapStatusReconciled {
		t.Fatalf("status after the retarget retry = %q, want reconciled", status)
	}
	if got := be.pr(10).BaseRef; got != "feat-11" {
		t.Fatalf("#10 base_ref = %q, want feat-11", got)
	}
}

// 5400.1 (1): Stage-1 attempts carry into Stage 2, so the stage-2 job can finish
// already out of attempts. The escalation it goes straight to must record the
// pushed commit and StageRetarget, or the push's own webhook reads as new
// commits, resets needs_person, and drops the hold.
func TestPROverlapEscalationAtFinalAttemptSurvivesPushWebhook(t *testing.T) {
	be, job, dec := pushedStackEnv(t)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET attempts = ?`, prReconcileApplyMaxAttempts); err != nil {
		t.Fatal(err)
	}
	be.sg.baseErr = errors.New("forge down")
	be.endRound(job, "done", "", pushedResult(dec))
	// The forge refresh failed with the rest of the forge: #10's head is still
	// the one from before the push.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'main', head_sha = '10aaa' WHERE id = ?`, be.pr(10).ID); err != nil {
		t.Fatal(err)
	}
	wantPushedStackHeld(t, be, PROverlapStatusNeedsPerson, "after the exhausted stage-2 retarget")
	var lowSHA string
	var reqID int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT low_head_sha, coalesce(request_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&lowSHA, &reqID); err != nil {
		t.Fatal(err)
	}
	if lowSHA != "m" || reqID == 0 {
		t.Fatalf("escalated row low_head_sha = %q request = %d, want the pushed commit m and a request", lowSHA, reqID)
	}

	be.pauseAgents(true)
	be.overlapPush(10, "m")
	wantPushedStackHeld(t, be, PROverlapStatusNeedsPerson, "after the webhook for the pushed commit")
	be.overlapPush(11, "11new")
	wantPushedStackHeld(t, be, PROverlapStatusNeedsPerson, "after a later push to the parent")
	be.s.CheckPROverlaps(be.ctx)
	be.s.Wait()
	wantPushedStackHeld(t, be, PROverlapStatusNeedsPerson, "after a sweep")
	if got := overlapReconcileJobs(t, be); len(got) != 2 {
		t.Fatalf("escalated row enqueued runner jobs: got %d, want 2", len(got))
	}

	// Someone stacks #10 by hand: the row has nothing left to hold.
	be.pauseAgents(false)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'feat-11' WHERE id = ?`, be.pr(10).ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.DetectPROverlaps(be.ctx, be.pr(10).ID); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if status, _ := overlapState(t, be); status != PROverlapStatusResolved {
		t.Fatalf("status once #10 is stacked by hand = %q, want resolved", status)
	}
}

// 5400.1 (2): the retries run out while pull_requests still has the head from
// before the push (the forge refresh failed in the same outage and the webhook
// is late). The escalation must not write that stale head over the pushed one,
// and the webhook, when it comes, must not reset the escalation.
func TestPROverlapEscalationWithStaleHeadSurvivesLateWebhook(t *testing.T) {
	be, job, dec := pushedStackEnv(t)
	be.sg.baseErr = errors.New("forge down")
	be.endRound(job, "done", "", pushedResult(dec))
	stale := func() {
		t.Helper()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'main', head_sha = '10aaa' WHERE id = ?`, be.pr(10).ID); err != nil {
			t.Fatal(err)
		}
	}
	stale()
	wantPushedStackHeld(t, be, PROverlapStatusApplying, "after the stage-2 push")

	var status string
	for i := 0; i < prReconcileApplyMaxAttempts+2; i++ {
		stale()
		be.setClock(be.clockNow().Add(prReconcileRetryDelay + time.Minute))
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		if status, _ = overlapState(t, be); status != PROverlapStatusApplying {
			break
		}
		wantPushedStackHeld(t, be, PROverlapStatusApplying, fmt.Sprintf("retry %d", i))
	}
	stale()
	wantPushedStackHeld(t, be, PROverlapStatusNeedsPerson, "after the retries ran out")

	be.pauseAgents(true)
	be.overlapPush(10, "m")
	wantPushedStackHeld(t, be, PROverlapStatusNeedsPerson, "after the late webhook for the pushed commit")
	if got := overlapReconcileJobs(t, be); len(got) != 2 {
		t.Fatalf("late webhook enqueued runner jobs: got %d, want 2", len(got))
	}
}

// A stage-2 job that pushed and then went wrong some other way (it timed out
// after the runner delivered its commits, its answer was unusable, it changed
// its mind) has still put merged commits on an unstacked child: each such exit
// parks the row for the retarget instead of failing or resolving it.
func TestPROverlapPushedStackParksOnEveryStage2Exit(t *testing.T) {
	cases := []struct {
		name   string
		state  string
		result func(dec PROverlapDecision) map[string]any
	}{
		{"timed out after delivering commits", "failed", func(dec PROverlapDecision) map[string]any {
			return map[string]any{"answer": "", "timed_out": true, "pushed": true, "commit": "m", "commits": []string{"m"}}
		}},
		{"unusable answer", "done", func(dec PROverlapDecision) map[string]any {
			return map[string]any{"answer": "no decision here", "pushed": true, "commit": "m", "commits": []string{"m"}}
		}},
		{"changed its mind", "done", func(dec PROverlapDecision) map[string]any {
			dec.Action, dec.ParentPRNumber, dec.ChildPRNumber = PROverlapActionKeepSeparate, 0, 0
			return pushedResult(dec)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			be, job, dec := pushedStackEnv(t)
			be.sg.baseErr = errors.New("forge down")
			be.endRound(job, tc.state, "ran out of time", tc.result(dec))
			slipBase(t, be)
			wantPushedStackHeld(t, be, PROverlapStatusApplying, "after the stage-2 job ended")

			be.sg.baseErr = nil
			be.setClock(be.clockNow().Add(prReconcileRetryDelay + time.Minute))
			be.s.CheckPROverlaps(be.ctx)
			be.s.Wait()
			if status, _ := overlapState(t, be); status != PROverlapStatusReconciled {
				t.Fatalf("status after the retarget retry = %q, want reconciled", status)
			}
			if got := be.pr(10).BaseRef; got != "feat-11" {
				t.Fatalf("#10 base_ref = %q, want feat-11", got)
			}
			if got := overlapReconcileJobs(t, be); len(got) != 2 {
				t.Fatalf("parking enqueued runner jobs: got %d, want 2", len(got))
			}
		})
	}
}

// The parent moving to another base while the retarget is pending leaves the
// child carrying its merged commits on the shared base: the stale cleanup keeps
// the row, the child stays held, and the retry still stacks it.
func TestPROverlapPushedStackHeldWhenParentChangesBase(t *testing.T) {
	be, job, dec := pushedStackEnv(t)
	be.sg.baseErr = errors.New("forge down")
	be.endRound(job, "done", "", pushedResult(dec))
	slipBase(t, be)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'release-1' WHERE id = ?`, be.pr(11).ID); err != nil {
		t.Fatal(err)
	}
	wantPushedStackHeld(t, be, PROverlapStatusApplying, "after the parent moved to release-1")
	be.s.resolveStaleOverlapsSweep(be.ctx)
	if _, err := be.s.DetectPROverlaps(be.ctx, be.pr(10).ID); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	wantPushedStackHeld(t, be, PROverlapStatusApplying, "after the stale cleanup")

	be.sg.baseErr = nil
	be.setClock(be.clockNow().Add(prReconcileRetryDelay + time.Minute))
	be.s.CheckPROverlaps(be.ctx)
	be.s.Wait()
	if status, _ := overlapState(t, be); status != PROverlapStatusReconciled {
		t.Fatalf("status after the retarget retry = %q, want reconciled", status)
	}

	// A child that left the shared base itself is no longer this row's to hold.
	t.Run("child moved away", func(t *testing.T) {
		be, job, dec := pushedStackEnv(t)
		be.sg.baseErr = errors.New("forge down")
		be.endRound(job, "done", "", pushedResult(dec))
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'release-1' WHERE id = ?`, be.pr(10).ID); err != nil {
			t.Fatal(err)
		}
		be.s.resolveStaleOverlapsSweep(be.ctx)
		if status, _ := overlapState(t, be); status != PROverlapStatusResolved {
			t.Fatalf("status once the child targets release-1 = %q, want resolved", status)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(10)); err != nil || why != "" {
			t.Fatalf("#10 on release-1 is still held: why=%q err=%v", why, err)
		}
	})
}

// 5411.1: two pull requests are only "stacked" for a pushed-stack row when the
// child sits on the parent. The parent stacked onto the child is the other way
// round: the child is at the bottom, still on the shared base, carrying the
// parent's merged commits, and nothing else holds it. Neither the pending
// retarget nor the escalation its stack-cycle check ends in may be finalized or
// resolved as "now stacked".
func TestPROverlapPushedStackHeldWhenParentStacksOntoChild(t *testing.T) {
	be, job, dec := pushedStackEnv(t)
	be.sg.baseErr = errors.New("forge down")
	be.endRound(job, "done", "", pushedResult(dec))
	slipBase(t, be)
	setBase := func(number int, base string) {
		t.Helper()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = ? WHERE id = ?`, base, be.pr(number).ID); err != nil {
			t.Fatal(err)
		}
	}
	staleCleanup := func() {
		t.Helper()
		be.s.resolveStaleOverlapsSweep(be.ctx)
		if _, err := be.s.DetectPROverlaps(be.ctx, be.pr(10).ID); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
	}
	setBase(11, "feat-10")
	staleCleanup()
	wantPushedStackHeld(t, be, PROverlapStatusApplying, "with the parent stacked onto the child")

	// The retry can't stack #10 onto #11 without a cycle: it hands the row to a
	// person, and the stale cleanup leaves that escalation alone too.
	be.sg.baseErr = nil
	be.setClock(be.clockNow().Add(prReconcileRetryDelay + time.Minute))
	be.s.CheckPROverlaps(be.ctx)
	be.s.Wait()
	wantPushedStackHeld(t, be, PROverlapStatusNeedsPerson, "after the retry refused the stack cycle")
	staleCleanup()
	wantPushedStackHeld(t, be, PROverlapStatusNeedsPerson, "after the stale cleanup of the escalation")
	if got := be.pr(10).BaseRef; got != "main" {
		t.Fatalf("#10 base_ref = %q, want main", got)
	}

	// Someone puts the stack the right way up: nothing is left to hold.
	setBase(11, "main")
	setBase(10, "feat-11")
	staleCleanup()
	if status, _ := overlapState(t, be); status != PROverlapStatusResolved {
		t.Fatalf("status once #10 is stacked on #11 = %q, want resolved", status)
	}
}

// 5411.2: detection records new heads on a pushed-stack row without the overlap
// lock, so a push that lands while the retarget retry is in its forge call must
// not make the retry's write miss: the attempt has to be counted, and an
// escalation has to move the row along with the request it opened, or the next
// dispatch opens another.
func TestPROverlapRetargetRetryOutcomeSurvivesPushDuringForgeCall(t *testing.T) {
	be, job, dec := pushedStackEnv(t)
	be.sg.baseErr = errors.New("forge down")
	be.endRound(job, "done", "", pushedResult(dec))
	slipBase(t, be)
	wantPushedStackHeld(t, be, PROverlapStatusApplying, "after the stage-2 push")
	var id int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM pr_overlaps LIMIT 1`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	// What the retry read before its forge call, then the push that arrives
	// during it.
	before := func() *prOverlapRow {
		t.Helper()
		row, err := be.s.prOverlapByID(be.ctx, be.s.db.R, id)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	retryWithPushDuring := func(row *prOverlapRow, number int, sha string) {
		t.Helper()
		be.pauseAgents(true)
		be.overlapPush(number, sha)
		be.pauseAgents(false)
		if cur := before(); cur.LowHeadSHA != sha && cur.HighHeadSHA != sha {
			t.Fatalf("row heads = %q/%q, want the pushed %q recorded", cur.LowHeadSHA, cur.HighHeadSHA, sha)
		}
		unlock := be.s.overlapLocks.lock(id)
		defer unlock()
		if err := be.s.retryOverlapRetargetLocked(be.ctx, row); err != nil {
			t.Fatal(err)
		}
	}

	row := before()
	retryWithPushDuring(row, 11, "11new")
	after := before()
	if after.Attempts != row.Attempts+1 || after.NextRetryAt == nil || !after.NextRetryAt.After(be.clockNow()) {
		t.Fatalf("failed retarget was not recorded: attempts %d -> %d, next retry %v", row.Attempts, after.Attempts, after.NextRetryAt)
	}
	wantPushedStackHeld(t, be, PROverlapStatusApplying, "after a failed retry raced by a push")

	// The last attempt: the escalation must land on the row.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET attempts = ? WHERE id = ?`, prReconcileApplyMaxAttempts-1, id); err != nil {
		t.Fatal(err)
	}
	retryWithPushDuring(before(), 10, "10new")
	wantPushedStackHeld(t, be, PROverlapStatusNeedsPerson, "after the final retry raced by a push")
	var reqID int64
	var requests int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT coalesce(request_id, 0) FROM pr_overlaps WHERE id = ?`, id).Scan(&reqID); err != nil {
		t.Fatal(err)
	}
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM requests WHERE title LIKE '%overlapping PRs%'`).Scan(&requests); err != nil {
		t.Fatal(err)
	}
	if reqID == 0 || requests != 1 {
		t.Fatalf("escalation request = %d with %d overlap request(s), want one request recorded on the row", reqID, requests)
	}
}

// 5411.3: a pair that moves together to another shared base, heads unchanged,
// is reset to detected/assess on the new base. A dispatch that was reading
// diffs against the old base at that moment must not attach its job to the
// reset row: the assessment would be of the wrong diffs, and nothing would
// notice when it finished.
func TestPROverlapDispatchAbortsWhenSharedBaseMovesDuringDiff(t *testing.T) {
	be := newOverlapEnv(t)
	hf := &overlapHookForge{shipForge: be.sg}
	be.s.Forges = hf
	diff := "diff --git a/internal/base.go b/internal/base.go\n--- a/internal/base.go\n+++ b/internal/base.go\n@@ -1,2 +1,3 @@\n+func base() {}\n"
	setOverlapDiff(be, "170aaa", diff)
	setOverlapDiff(be, "171bbb", diff)
	// No runner yet: the row waits in detected/assess without a job.
	for _, p := range []ForgePR{
		{Number: 170, Title: "PR 170", HeadRef: "feat-170", HeadSHA: "170aaa"},
		{Number: 171, Title: "PR 171", HeadRef: "feat-171", HeadSHA: "171bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(170).ID)
	if err != nil || len(ovs) != 1 {
		t.Fatalf("ListPROverlaps: err=%v len=%d", err, len(ovs))
	}
	ovID := ovs[0].ID
	if ovs[0].Status != PROverlapStatusDetected || ovs[0].RunnerJobID != 0 || len(overlapReconcileJobs(t, be)) != 0 {
		t.Fatalf("expected a waiting detected row without a job, got status=%q job=%d", ovs[0].Status, ovs[0].RunnerJobID)
	}

	be.runnerOnline()
	inDiff := make(chan struct{})
	releaseDiff := make(chan struct{})
	var once sync.Once
	hf.mu.Lock()
	hf.onDiff = func(string) {
		once.Do(func() {
			close(inDiff)
			<-releaseDiff
		})
	}
	hf.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- be.s.dispatchPROverlapReconcile(be.ctx, ovID) }()
	select {
	case <-inDiff:
	case err := <-done:
		t.Fatalf("dispatchPROverlapReconcile returned before reading a diff: err=%v", err)
	}

	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'develop' WHERE id IN (?, ?)`, be.pr(170).ID, be.pr(171).ID); err != nil {
		t.Fatal(err)
	}
	sig := &proverlap.OverlapSignal{Severity: proverlap.SeverityHigh, Reasons: []string{proverlap.ReasonHunkConflict}, SharedFiles: []string{"internal/base.go"}, ConflictFiles: []string{"internal/base.go"}}
	if _, _, err := be.s.recordDetectedOverlap(be.ctx, be.p.ID, be.pr(170), be.pr(171), sig, "", false); err != nil {
		t.Fatal(err)
	}
	close(releaseDiff)
	if err := <-done; err != nil {
		t.Fatalf("dispatchPROverlapReconcile: %v", err)
	}
	be.s.Wait()

	got, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != PROverlapStatusDetected || got.Stage != proverlap.StageAssess || got.BaseRef != "develop" || got.RunnerJobID != 0 {
		t.Fatalf("a dispatch built on main's diffs took the row reset for develop: status=%q stage=%q base=%q job=%d",
			got.Status, got.Stage, got.BaseRef, got.RunnerJobID)
	}
	for _, jid := range overlapReconcileJobs(t, be) {
		var st string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, jid).Scan(&st); err != nil {
			t.Fatal(err)
		}
		if st != "cancelled" {
			t.Errorf("stale-base runner job #%d state = %q, want none left queued", jid, st)
		}
	}
}

// c10881 / 5400.3: rows that need nothing must not keep the stale sweep from
// reaching a stale row, however many of them are older than it.
func TestPROverlapStaleSweepReachesRowsBehindUnchangedOnes(t *testing.T) {
	be := newBabysitEnv(t) // reconciliation off: the rows below are the only overlaps
	open := func(n int, base string) *PullRequest {
		t.Helper()
		be.pullHook("opened", ForgePR{
			Number: n, Title: fmt.Sprintf("PR %d", n), Author: "claude",
			Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: fmt.Sprintf("feat-%d", n), HeadRepo: "me/app", HeadSHA: fmt.Sprintf("%daaa", n), State: "open",
		})
		be.s.Wait()
		if base != "main" {
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = ? WHERE id = ?`, base, be.pr(n).ID); err != nil {
				t.Fatal(err)
			}
		}
		return be.pr(n)
	}
	old := be.s.nowMS() - 3_600_000
	insert := func(a, b *PullRequest, status, stage, action string, parent, child int64, updatedAt int64) int64 {
		t.Helper()
		lo, hi := min(a.ID, b.ID), max(a.ID, b.ID)
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pr_overlaps(forge_id, repo, base_ref, low_pr_id, high_pr_id, status, stage, action, parent_pr_id, child_pr_id, created_at, updated_at)
			VALUES (?, 'me/app', 'main', ?, ?, ?, ?, ?, ?, ?, ?, ?)`, be.f.ID, lo, hi, status, stage, action, nullID(parent), nullID(child), updatedAt, updatedAt)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	statusOf := func(id int64) string {
		t.Helper()
		var st string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM pr_overlaps WHERE id = ?`, id).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}

	// 105 live needs_person rows (every pair of 15 open pull requests on main),
	// all older than the stale row.
	var onMain []*PullRequest
	for n := 100; n < 115; n++ {
		onMain = append(onMain, open(n, "main"))
	}
	live := 0
	for i, a := range onMain {
		for _, b := range onMain[i+1:] {
			insert(a, b, proverlap.StatusNeedsPerson, proverlap.StageAssess, "", 0, 0, old+int64(live))
			live++
		}
	}
	// 110 more that the SQL staleness test lets through but that still need
	// nothing: pushed stacks whose parent moved to another base while the child
	// stays on main. The sweep has to page past them.
	var onOther []*PullRequest
	for n := 200; n < 210; n++ {
		onOther = append(onOther, open(n, "release-1"))
	}
	kept := 0
	for _, child := range onMain[:11] {
		for _, parent := range onOther {
			insert(child, parent, proverlap.StatusApplying, proverlap.StageRetarget, proverlap.ActionStack, parent.ID, child.ID, old+int64(live+kept))
			kept++
		}
	}
	if live <= prOverlapSweepBatch || kept <= prOverlapSweepBatch {
		t.Fatalf("test needs more than one sweep page of each kind, got %d live and %d kept", live, kept)
	}
	// The stale rows are the newest and the last by id: one whose pull request
	// closed, one whose pull requests are now stacked.
	closed, other := open(300, "main"), open(301, "main")
	closedRow := insert(closed, other, proverlap.StatusDetected, proverlap.StageAssess, "", 0, 0, be.s.nowMS())
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET state = 'closed' WHERE id = ?`, closed.ID); err != nil {
		t.Fatal(err)
	}
	top, bottom := open(302, "main"), open(303, "feat-302")
	stackedRow := insert(top, bottom, proverlap.StatusNeedsPerson, proverlap.StageAssess, "", 0, 0, be.s.nowMS())

	be.s.resolveStaleOverlapsSweep(be.ctx)
	if st := statusOf(closedRow); st != proverlap.StatusResolved {
		t.Errorf("row for a closed pull request behind %d unchanged rows = %q, want resolved", live+kept, st)
	}
	if st := statusOf(stackedRow); st != proverlap.StatusResolved {
		t.Errorf("row for a now-stacked pair behind %d unchanged rows = %q, want resolved", live+kept, st)
	}
	var untouched int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM pr_overlaps WHERE status IN (?, ?) AND updated_at < ?`,
		proverlap.StatusNeedsPerson, proverlap.StatusApplying, old+int64(live+kept)).Scan(&untouched); err != nil {
		t.Fatal(err)
	}
	if untouched != live+kept {
		t.Errorf("sweep changed rows that needed nothing: %d of %d left as they were", untouched, live+kept)
	}
}

func TestOverlapRelationComparison(t *testing.T) {
	follows := proverlap.RelationSignal{Kind: "follows", SourcePRID: 1, TargetPRID: 2, SourceIssue: "A-1", TargetIssue: "A-2", Summary: "one"}
	reworded := follows
	reworded.Summary = "the same relation, described differently"
	relates := follows
	relates.Kind = "relates"
	reversed := follows
	reversed.SourcePRID, reversed.TargetPRID, reversed.SourceIssue, reversed.TargetIssue = 2, 1, "A-2", "A-1"
	type rels = []proverlap.RelationSignal
	for _, tc := range []struct {
		name          string
		now, before   rels
		wantNew, same bool
	}{
		{"unchanged", rels{follows}, rels{reworded}, false, true},
		{"both empty", nil, rels{}, false, true},
		{"reordered", rels{follows, relates}, rels{relates, follows}, false, true},
		{"added", rels{follows, relates}, rels{follows}, true, false},
		{"removed", rels{follows}, rels{follows, relates}, false, false},
		{"replaced with another kind", rels{follows}, rels{relates}, true, false},
		{"reversed", rels{reversed}, rels{follows}, true, false},
	} {
		if got := hasNewOverlapRelation(tc.now, tc.before); got != tc.wantNew {
			t.Errorf("%s: hasNewOverlapRelation = %v, want %v", tc.name, got, tc.wantNew)
		}
		if got := sameOverlapRelations(tc.now, tc.before); got != tc.same {
			t.Errorf("%s: sameOverlapRelations = %v, want %v", tc.name, got, tc.same)
		}
	}
}

// c10882 / 5400.4: a settled pair is assessed again when a relation between its
// issues is replaced at the same count, and when both pull requests move to
// another shared base. Neither changes a head or the number of relations.
func TestPROverlapReassessesOnReplacedRelationAndBaseChange(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	diff := `diff --git a/internal/core/loop.go b/internal/core/loop.go
--- a/internal/core/loop.go
+++ b/internal/core/loop.go
@@ -1,3 +1,4 @@ package core
+var loop = 1
`
	setOverlapDiff(be, "82aaa", diff)
	setOverlapDiff(be, "83bbb", diff)
	iss82, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Type: "task", Title: "Task 82"})
	if err != nil {
		t.Fatal(err)
	}
	iss83, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Type: "task", Title: "Task 83"})
	if err != nil {
		t.Fatal(err)
	}
	if err := be.s.AddRelation(be.ctx, be.admin, iss83.Key, "follows", iss82.Key); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{82, 83} {
		be.pullHook("opened", ForgePR{
			Number: n, Title: fmt.Sprintf("PR %d", n), Author: "claude",
			Body:    fmt.Sprintf("PR %d\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)", n),
			BaseRef: "main", HeadRef: fmt.Sprintf("feat-%d", n), HeadRepo: "me/app", HeadSHA: map[int]string{82: "82aaa", 83: "83bbb"}[n], State: "open",
		})
		be.s.Wait()
	}
	linkPRToIssue(t, be, iss82.ID, be.pr(82))
	linkPRToIssue(t, be, iss83.ID, be.pr(83))
	// Settle whatever the opening hooks queued before the links existed, then
	// detect with the relation in place.
	keepSeparate := func() {
		t.Helper()
		jobs := overlapReconcileJobs(t, be)
		be.endRound(jobs[len(jobs)-1], "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionKeepSeparate, GoalAlignment: "Independent.",
				ArchitecturePlan: "None.", Summary: "Keep separate.",
			},
			"pushed": false,
		})
		be.s.Wait()
	}
	settled := func(when string) *PROverlap {
		t.Helper()
		ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(82).ID)
		if err != nil || len(ovs) != 1 {
			t.Fatalf("%s: overlaps = %+v err=%v", when, ovs, err)
		}
		return ovs[0]
	}
	keepSeparate()
	if _, err := be.s.DetectPROverlaps(be.ctx, be.pr(82).ID); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if ov := settled("with the relation in place"); ov.Status != PROverlapStatusResolved {
		keepSeparate()
	}
	ov := settled("after keep_separate")
	if ov.Status != PROverlapStatusResolved || len(ov.Relations) != 1 || ov.Relations[0].Kind != "follows" {
		t.Fatalf("expected a resolved row recording one follows relation, got status=%q relations=%+v", ov.Status, ov.Relations)
	}
	jobsBefore := len(overlapReconcileJobs(t, be))

	// Unchanged pair: the fast path answers, nothing is queued.
	if _, err := be.s.DetectPROverlaps(be.ctx, be.pr(82).ID); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if got := len(overlapReconcileJobs(t, be)); got != jobsBefore {
		t.Fatalf("unchanged resolved pair was re-queued: %d -> %d jobs", jobsBefore, got)
	}

	// The recorded relation was a 'relates' the other way round; the issues
	// now say 'follows'. Same count, different relation.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET relations_json = ? WHERE id = ?`,
		fmt.Sprintf(`[{"kind":"relates","source_pr_id":%d,"target_pr_id":%d,"source_issue":%q,"target_issue":%q,"summary":"old"}]`,
			ov.Relations[0].TargetPRID, ov.Relations[0].SourcePRID, ov.Relations[0].TargetIssue, ov.Relations[0].SourceIssue), ov.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.DetectPROverlaps(be.ctx, be.pr(82).ID); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if got := len(overlapReconcileJobs(t, be)); got != jobsBefore+1 {
		t.Fatalf("replaced relation at the same count did not re-queue reconciliation: %d -> %d jobs", jobsBefore, got)
	}
	if ov := settled("after the relation was replaced"); len(ov.Relations) != 1 || ov.Relations[0].Kind != "follows" {
		t.Fatalf("relations after re-detection = %+v, want the follows relation", ov.Relations)
	}
	keepSeparate()
	if ov := settled("after the second keep_separate"); ov.Status != PROverlapStatusResolved {
		t.Fatalf("status = %q, want resolved", ov.Status)
	}
	jobsBefore = len(overlapReconcileJobs(t, be))

	// Both pull requests move to another shared base: same heads, same relations.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'develop' WHERE id IN (?, ?)`, be.pr(82).ID, be.pr(83).ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.DetectPROverlaps(be.ctx, be.pr(82).ID); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if got := len(overlapReconcileJobs(t, be)); got != jobsBefore+1 {
		t.Fatalf("base change on unchanged heads did not re-queue reconciliation: %d -> %d jobs", jobsBefore, got)
	}
	if ov := settled("after the base change"); ov.BaseRef != "develop" || proverlap.IsTerminal(ov.Status) {
		t.Fatalf("row after the base change = base %q status %q, want develop and an active assessment", ov.BaseRef, ov.Status)
	}
}

// 5981.1: Once Stage 2 has pushed parent commits onto a child still targeting
// the shared base (StageRetarget), closing the parent without merging into the
// shared base must NOT drop the child's merge hold or resolve the row — across
// overlapHoldReasonAt (both applying and needs_person), reconcileStaleOverlapRow,
// and retryOverlapRetargetLocked. Merging the parent into the shared base DOES
// clear the hold cleanly.
func TestPROverlapPushedStackRetargetHoldWhenParentEnds(t *testing.T) {
	t.Run("parent_closed_without_merging_keeps_hold_and_escalates", func(t *testing.T) {
		be, job, dec := pushedStackEnv(t)
		be.sg.baseErr = errors.New("forge down")
		be.endRound(job, "done", "", pushedResult(dec))
		slipBase(t, be)
		wantPushedStackHeld(t, be, PROverlapStatusApplying, "after stage-2 push parked in retarget")

		// Mark parent #11 closed without merging directly in DB first to test
		// overlapHoldReasonAt on StatusApplying/StageRetarget before any sweep runs.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET state = 'closed' WHERE id = ?`, be.pr(11).ID); err != nil {
			t.Fatal(err)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(10)); err != nil || why == "" {
			t.Fatalf("5981.1: applying/retarget child #10 lost merge hold when parent closed without merging: why=%q err=%v", why, err)
		}

		// Running the stale sweep must escalate applying/retarget to needs_person/retarget
		// (never resolve it) and keep the child merge-held.
		be.s.resolveStaleOverlapsSweep(be.ctx)
		wantPushedStackHeld(t, be, PROverlapStatusNeedsPerson, "after stale sweep with closed parent")
		var reqID int64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT coalesce(request_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&reqID); err != nil {
			t.Fatal(err)
		}
		if reqID == 0 {
			t.Fatal("5981.1: expected escalation request filed when parent closed under StageRetarget")
		}
		// A second stale sweep on the needs_person/retarget row must keep holding too.
		be.s.resolveStaleOverlapsSweep(be.ctx)
		wantPushedStackHeld(t, be, PROverlapStatusNeedsPerson, "after second stale sweep on needs_person/retarget")
	})

	t.Run("retry_retarget_with_closed_parent_escalates_instead_of_resolving", func(t *testing.T) {
		be, job, dec := pushedStackEnv(t)
		be.sg.baseErr = errors.New("forge down")
		be.endRound(job, "done", "", pushedResult(dec))
		slipBase(t, be)
		wantPushedStackHeld(t, be, PROverlapStatusApplying, "parked applying/retarget")

		var ovID int64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM pr_overlaps LIMIT 1`).Scan(&ovID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET state = 'closed' WHERE id = ?`, be.pr(11).ID); err != nil {
			t.Fatal(err)
		}
		if err := be.s.retryOverlapRetarget(be.ctx, ovID, false); err != nil {
			t.Fatalf("retryOverlapRetarget err = %v", err)
		}
		wantPushedStackHeld(t, be, PROverlapStatusNeedsPerson, "after retryOverlapRetarget with closed parent")
	})

	t.Run("parent_merged_into_other_base_keeps_hold", func(t *testing.T) {
		be, job, dec := pushedStackEnv(t)
		be.sg.baseErr = errors.New("forge down")
		be.endRound(job, "done", "", pushedResult(dec))
		slipBase(t, be)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET state = 'merged', base_ref = 'release-1' WHERE id = ?`, be.pr(11).ID); err != nil {
			t.Fatal(err)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(10)); err != nil || why == "" {
			t.Fatalf("5981.1: child #10 on main must stay held when parent merged into release-1, got why=%q err=%v", why, err)
		}
		be.s.resolveStaleOverlapsSweep(be.ctx)
		wantPushedStackHeld(t, be, PROverlapStatusNeedsPerson, "after stale sweep with parent merged into other base")
	})

	t.Run("parent_merged_into_shared_base_releases_hold_and_resolves", func(t *testing.T) {
		be, job, dec := pushedStackEnv(t)
		be.sg.baseErr = errors.New("forge down")
		be.endRound(job, "done", "", pushedResult(dec))
		slipBase(t, be)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET state = 'merged' WHERE id = ?`, be.pr(11).ID); err != nil {
			t.Fatal(err)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(10)); err != nil || why != "" {
			t.Fatalf("expected child #10 unheld once parent merged into shared base main, got why=%q err=%v", why, err)
		}
		be.s.resolveStaleOverlapsSweep(be.ctx)
		if status, _ := overlapState(t, be); status != PROverlapStatusResolved {
			t.Fatalf("expected resolved after parent merged into shared base, got %q", status)
		}
	})
}
