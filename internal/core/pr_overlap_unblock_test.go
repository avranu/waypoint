package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

// advancingUpdateForge wraps shipForge so UpdateBranch simulates a real forge
// advancing the child PR's head SHA when the branch update succeeds.
type advancingUpdateForge struct {
	*shipForge
	newHead map[int]string
}

func (a *advancingUpdateForge) UpdateBranch(ctx context.Context, f *Forge, repo string, number int) error {
	if err := a.shipForge.UpdateBranch(ctx, f, repo, number); err != nil {
		return err
	}
	if sha := a.newHead[number]; sha != "" {
		a.mu.Lock()
		if pr := a.prs[mk(f, repo, number)]; pr != nil {
			pr.HeadSHA = sha
		}
		a.mu.Unlock()
	}
	return nil
}

func openOverlapPR(be *bsEnv, num int, sha, diff string) {
	be.t.Helper()
	setOverlapDiff(be, sha, diff)
	be.pullHook("opened", ForgePR{
		Number:   num,
		Title:    fmt.Sprintf("PR %d", num),
		Author:   "claude",
		Body:     fmt.Sprintf("PR %d\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)", num),
		BaseRef:  "main",
		HeadRef:  fmt.Sprintf("feat-%d", num),
		HeadRepo: "me/app",
		HeadSHA:  sha,
		State:    "open",
	})
	be.s.Wait()
}

func overlapJobState(t *testing.T, be *bsEnv, jobID int64) string {
	t.Helper()
	var state string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, jobID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func armOverlapPR(t *testing.T, be *bsEnv, prNum int, ciState string) {
	t.Helper()
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`UPDATE pull_requests SET armed_at = ?, ci_state = ? WHERE id = ?`,
		be.s.nowMS(), ciState, be.pr(prNum).ID); err != nil {
		t.Fatal(err)
	}
}

func overlapRowByPair(t *testing.T, be *bsEnv, numA, numB int) *PROverlap {
	t.Helper()
	idA, idB := be.pr(numA).ID, be.pr(numB).ID
	lowID, highID := idA, idB
	if lowID > highID {
		lowID, highID = highID, lowID
	}
	var ovID int64
	if err := be.s.db.R.QueryRowContext(be.ctx,
		`SELECT id FROM pr_overlaps WHERE low_pr_id = ? AND high_pr_id = ?`,
		lowID, highID).Scan(&ovID); err != nil {
		t.Fatalf("pr_overlaps row for #%d/#%d: %v", numA, numB, err)
	}
	ov, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
	if err != nil {
		t.Fatal(err)
	}
	return ov
}

// WP-2730: Stage-2 ActionStack mutates only child_pr_id, never parent_pr_id.
// The parent PR must not be held from merging, must not show an active overlap
// reconciliation lock, and must not block an unrelated third PR from starting
// Stage-1 assessment immediately. When the parent merges while the child's
// Stage-2 job is still queued, the overlap resolves cleanly and cancels the
// queued Stage-2 job.
func TestPROverlapActionStackStage2DoesNotHoldOrBlockParent(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	conflictDiff := "diff --git a/internal/stackp.go b/internal/stackp.go\n" +
		"--- a/internal/stackp.go\n+++ b/internal/stackp.go\n@@ -1,2 +1,3 @@\n+func stackp() {}\n"
	openOverlapPR(be, 610, "610aaa", conflictDiff)
	openOverlapPR(be, 611, "611bbb", conflictDiff)

	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 Stage-1 job for #610/#611, got %d", len(jobs))
	}
	dec := PROverlapDecision{
		Action:           PROverlapActionStack,
		ParentPRNumber:   610,
		ChildPRNumber:    611,
		GoalAlignment:    "Layer #611 on top of #610.",
		ArchitecturePlan: "Retarget #611 onto feat-610 and resolve conflict in stackp.go.",
		Summary:          "Stack #611 onto #610",
	}
	be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})

	ov := overlapRowByPair(t, be, 610, 611)
	if ov.Status != PROverlapStatusApplying || ov.Stage != proverlap.StageApply || ov.RunnerJobID == 0 {
		t.Fatalf("expected Stage-2 applying job on #611, got %+v", ov)
	}
	childStage2Job := ov.RunnerJobID

	// Parent #610 must NOT be held or treated as having an active reconciliation.
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(610)); err != nil || why != "" {
		t.Fatalf("parent #610 unexpectedly held during child Stage-2 apply: why=%q err=%v", why, err)
	}
	if active, other := be.s.activePROverlapFor(be.ctx, be.pr(610).ID); active != nil {
		t.Fatalf("parent #610 unexpectedly reports activePROverlapFor=%+v (other=#%d)", active, other)
	}

	// Child #611 MUST still be held and report the active Stage-2 job.
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(611)); err != nil || why == "" {
		t.Fatalf("child #611 expected to be held during Stage-2 apply, got why=%q err=%v", why, err)
	}
	if active, _ := be.s.activePROverlapFor(be.ctx, be.pr(611).ID); active == nil || active.ID != ov.ID {
		t.Fatalf("child #611 expected activePROverlapFor=%d, got %+v", ov.ID, active)
	}

	// A third PR #612 conflicting with parent #610 must dispatch Stage-1
	// immediately instead of deferring with "another reconciliation is active on #610".
	openOverlapPR(be, 612, "612ccc", conflictDiff)
	ovThird := overlapRowByPair(t, be, 610, 612)
	if ovThird.Status != PROverlapStatusQueued || ovThird.RunnerJobID == 0 {
		t.Fatalf("#610/#612 Stage-1 should dispatch immediately, got status=%q job=%d note=%q",
			ovThird.Status, ovThird.RunnerJobID, ovThird.OutcomeNote)
	}
	if strings.Contains(ovThird.OutcomeNote, "another reconciliation is active on #610") {
		t.Fatalf("#610/#612 was blocked by parent's child Stage-2 job: %q", ovThird.OutcomeNote)
	}

	// Parent #610 merges while child #611's Stage-2 job is still queued:
	// overlap resolves cleanly and the queued Stage-2 job is cancelled.
	be.pullHook("closed", ForgePR{
		Number:   610,
		Title:    "PR 610",
		Author:   "claude",
		Body:     "PR 610\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef:  "main",
		HeadRef:  "feat-610",
		HeadRepo: "me/app",
		HeadSHA:  "610aaa",
		State:    "merged",
	})
	be.s.Wait()

	ovAfter, err := be.s.GetPROverlap(be.ctx, be.admin, ov.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ovAfter.Status != PROverlapStatusResolved {
		t.Fatalf("after parent #610 merged, child overlap status=%q (want %q), note=%q",
			ovAfter.Status, PROverlapStatusResolved, ovAfter.OutcomeNote)
	}
	if got := overlapJobState(t, be, childStage2Job); got != "cancelled" {
		t.Fatalf("after parent #610 merged, queued Stage-2 job %d state=%q (want cancelled)", childStage2Job, got)
	}

	// 5870.1: Parent MUST stay held when Stage-1 retarget fails transiently and
	// child is still on main; once retarget succeeds, parent unholds immediately.
	t.Run("parent_stays_held_until_child_retarget_succeeds", func(t *testing.T) {
		be2 := newOverlapEnv(t)
		be2.runnerOnline()
		openOverlapPR(be2, 613, "613aaa", conflictDiff)
		openOverlapPR(be2, 614, "614bbb", conflictDiff)

		// Bump defer_count before Stage-1 finishes to verify 5870.12 (reset on transition).
		ovInit := overlapRowByPair(t, be2, 613, 614)
		if _, err := be2.s.db.W.ExecContext(be2.ctx, `UPDATE pr_overlaps SET defer_count = 4 WHERE id = ?`, ovInit.ID); err != nil {
			t.Fatal(err)
		}

		be2.sg.baseErr = errors.New("forge 503")
		jobs2 := overlapReconcileJobs(t, be2)
		be2.endRound(jobs2[0], "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionStack, ParentPRNumber: 613, ChildPRNumber: 614,
				GoalAlignment: "stack", ArchitecturePlan: "stack #614 onto #613", Summary: "stack #614 onto #613",
			},
			"pushed": false,
		})

		ovMid := overlapRowByPair(t, be2, 613, 614)
		if ovMid.DeferCount != 0 {
			t.Fatalf("5870.12: expected defer_count reset to 0 after transitionOverlapToApply, got %d", ovMid.DeferCount)
		}
		if got := be2.pr(614).BaseRef; got != "main" {
			t.Fatalf("expected child #614 still on main after failed retarget, got %q", got)
		}
		if why, err := be2.s.mergeOverlapHold(be2.ctx, be2.pr(613)); err != nil || why == "" {
			t.Fatalf("5870.1: parent #613 must stay held while child #614 is still on main, got why=%q err=%v", why, err)
		}

		// Forge recovers: retry retargets #614 onto feat-613 and dispatches Stage-2.
		be2.sg.baseErr = nil
		be2.setClock(be2.clockNow().Add(prReconcileRetryDelay + time.Minute))
		be2.s.CheckPROverlaps(be2.ctx)
		be2.s.Wait()
		if got := be2.pr(614).BaseRef; got != "feat-613" {
			t.Fatalf("expected child #614 retargeted onto feat-613, got %q", got)
		}
		if why, err := be2.s.mergeOverlapHold(be2.ctx, be2.pr(613)); err != nil || why != "" {
			t.Fatalf("5870.1: parent #613 should unhold once child #614 is stacked on feat-613, got why=%q err=%v", why, err)
		}
	})

	// 5870.25: Parent merging while child's Stage-2 job is actively running
	// requests cooperative cancellation (cancel_requested=1) while keeping
	// runner_job_id intact so handleReconcileJobFinished still inspects outcomes.
	t.Run("parent_merge_with_running_stage2_job_keeps_finish_inspection", func(t *testing.T) {
		be3 := newOverlapEnv(t)
		be3.runnerOnline()
		openOverlapPR(be3, 615, "615aaa", conflictDiff)
		openOverlapPR(be3, 616, "616bbb", conflictDiff)
		jobs3 := overlapReconcileJobs(t, be3)
		be3.endRound(jobs3[0], "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionStack, ParentPRNumber: 615, ChildPRNumber: 616,
				GoalAlignment: "stack", ArchitecturePlan: "stack #616 onto #615", Summary: "stack #616 onto #615",
			},
			"pushed": false,
		})
		ov3 := overlapRowByPair(t, be3, 615, 616)
		if ov3.RunnerJobID == 0 {
			t.Fatalf("expected Stage-2 job, got %+v", ov3)
		}
		if _, err := be3.s.db.W.ExecContext(be3.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, ov3.RunnerJobID); err != nil {
			t.Fatal(err)
		}
		// Parent merges while child's Stage-2 job is running.
		be3.pullHook("closed", ForgePR{
			Number: 615, Title: "PR 615", Author: "claude",
			Body:    "PR 615\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-615", HeadRepo: "me/app", HeadSHA: "615aaa", State: "merged",
		})
		be3.s.Wait()

		var cancelReq int
		if err := be3.s.db.R.QueryRowContext(be3.ctx, `SELECT cancel_requested FROM runner_jobs WHERE id = ?`, ov3.RunnerJobID).Scan(&cancelReq); err != nil {
			t.Fatal(err)
		}
		if cancelReq != 1 {
			t.Fatalf("5870.25: expected cancel_requested=1 on running Stage-2 job, got %d", cancelReq)
		}
		ovMid := overlapRowByPair(t, be3, 615, 616)
		if ovMid.RunnerJobID != ov3.RunnerJobID || ovMid.Status != PROverlapStatusApplying {
			t.Fatalf("5870.25: expected runner_job_id kept intact until finish inspection, got status=%q job=%d", ovMid.Status, ovMid.RunnerJobID)
		}
		// Once the running job exits cleanly without held protected files, overlap resolves.
		be3.endRound(ov3.RunnerJobID, "cancelled", "cancelled after parent merge", map[string]any{"pushed": false})
		ovEnd := overlapRowByPair(t, be3, 615, 616)
		if ovEnd.Status != PROverlapStatusResolved {
			t.Fatalf("5870.25: expected resolved after cancelled Stage-2 job finished, got %q", ovEnd.Status)
		}
	})
}

// WP-2730: Pre-push deferrals and queued overlap jobs expire by bounded age/count
// budgets so PRs cannot remain indefinitely wedged, while running Stage-2 jobs
// and post-push StageRetarget rows remain protected.
func TestPROverlapBoundedDeferralsAndQueuedJobExpiry(t *testing.T) {
	conflictDiff := "diff --git a/internal/bound.go b/internal/bound.go\n" +
		"--- a/internal/bound.go\n+++ b/internal/bound.go\n@@ -1,2 +1,3 @@\n+func bound() {}\n"

	t.Run("deferred_stage_apply_expires_by_age", func(t *testing.T) {
		be := newOverlapEnv(t)
		now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
		be.setClock(now)
		be.runnerOnline()
		be.sharedLogins()

		openOverlapPR(be, 620, "620aaa", conflictDiff)
		openOverlapPR(be, 621, "621bbb", conflictDiff)

		jobs := overlapReconcileJobs(t, be)
		if len(jobs) != 1 {
			t.Fatalf("expected 1 Stage-1 job, got %d", len(jobs))
		}
		// Take runner offline before Stage-1 ends so Stage-2 defers with runner_job_id=NULL.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = 0`); err != nil {
			t.Fatal(err)
		}
		dec := PROverlapDecision{
			Action:           PROverlapActionConsolidate,
			KeepPRNumber:     620,
			ClosePRNumber:    621,
			GoalAlignment:    "Consolidate duplicate change.",
			ArchitecturePlan: "Fold #621 into #620.",
			Summary:          "Consolidate #621 into #620",
		}
		be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})

		ov := overlapRowByPair(t, be, 620, 621)
		if ov.Status != PROverlapStatusApplying || ov.Stage != proverlap.StageApply || ov.RunnerJobID != 0 {
			t.Fatalf("expected deferred Stage-2 apply with no runner job, got %+v", ov)
		}
		for _, num := range []int{620, 621} {
			if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(num)); err != nil || why == "" {
				t.Fatalf("expected #%d held initially during deferred apply, got why=%q err=%v", num, why, err)
			}
		}

		// Advance clock past prReconcileApplyDeferMax: hold fails open before sweep
		// and CheckPROverlaps transitions the row to failed.
		be.setClock(now.Add(prReconcileApplyDeferMax + time.Minute))
		for _, num := range []int{620, 621} {
			if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(num)); err != nil || why != "" {
				t.Fatalf("expected #%d hold to fail open past apply defer max, got why=%q err=%v", num, why, err)
			}
		}
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()

		ovAfter, err := be.s.GetPROverlap(be.ctx, be.admin, ov.ID)
		if err != nil {
			t.Fatal(err)
		}
		if ovAfter.Status != PROverlapStatusFailed {
			t.Fatalf("after apply defer max: status=%q (want %q), note=%q",
				ovAfter.Status, PROverlapStatusFailed, ovAfter.OutcomeNote)
		}
	})

	t.Run("pre_enqueue_deferrals_expire_by_count", func(t *testing.T) {
		be := newOverlapEnv(t)
		now := time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)
		be.setClock(now)
		// No runner online so every dispatch attempt defers pre-enqueue.
		openOverlapPR(be, 622, "622aaa", conflictDiff)
		openOverlapPR(be, 623, "623bbb", conflictDiff)

		ov := overlapRowByPair(t, be, 622, 623)
		if ov.Status != PROverlapStatusDetected {
			t.Fatalf("expected detected status on initial offline deferral, got %+v", ov)
		}

		// Repeatedly trigger immediate retries (1s apart, well under the 30m age cap)
		// until defer_count reaches prReconcileMaxDeferrals.
		for i := 2; i <= prReconcileMaxDeferrals; i++ {
			now = now.Add(time.Second)
			be.setClock(now)
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET next_retry_at = NULL WHERE id = ?`, ov.ID); err != nil {
				t.Fatal(err)
			}
			be.s.CheckPROverlaps(be.ctx)
			be.s.Wait()

			cur, err := be.s.GetPROverlap(be.ctx, be.admin, ov.ID)
			if err != nil {
				t.Fatal(err)
			}
			if i < prReconcileMaxDeferrals {
				if cur.Status != PROverlapStatusDetected {
					t.Fatalf("attempt %d/%d: prematurely transitioned to status=%q (defer_count=%d)",
						i, prReconcileMaxDeferrals, cur.Status, cur.DeferCount)
				}
			} else {
				if cur.Status != PROverlapStatusFailed {
					t.Fatalf("attempt %d/%d: expected status=%q, got %q (defer_count=%d, note=%q)",
						i, prReconcileMaxDeferrals, PROverlapStatusFailed, cur.Status, cur.DeferCount, cur.OutcomeNote)
				}
			}
		}
	})

	t.Run("stale_queued_job_cancelled_but_running_job_preserved", func(t *testing.T) {
		// Part A: stale queued Stage-1 job is cancelled and hold clears.
		beA := newOverlapEnv(t)
		now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		beA.setClock(now)
		beA.runnerOnline()
		openOverlapPR(beA, 624, "624aaa", conflictDiff)
		openOverlapPR(beA, 625, "625bbb", conflictDiff)

		ovA := overlapRowByPair(t, beA, 624, 625)
		if ovA.Status != PROverlapStatusQueued || ovA.RunnerJobID == 0 {
			t.Fatalf("expected queued Stage-1 job, got %+v", ovA)
		}
		if why, err := beA.s.mergeOverlapHold(beA.ctx, beA.pr(624)); err != nil || why == "" {
			t.Fatalf("expected #624 held initially, got why=%q err=%v", why, err)
		}

		beA.setClock(now.Add(prReconcileAssessDeferMax + time.Minute))
		beA.s.CheckPROverlaps(beA.ctx)
		beA.s.Wait()

		if got := overlapJobState(t, beA, ovA.RunnerJobID); got != "cancelled" {
			t.Fatalf("stale queued Stage-1 job state=%q, want cancelled", got)
		}
		ovAAfter, err := beA.s.GetPROverlap(beA.ctx, beA.admin, ovA.ID)
		if err != nil {
			t.Fatal(err)
		}
		if ovAAfter.Status != PROverlapStatusFailed {
			t.Fatalf("stale queued Stage-1 overlap status=%q, want %q", ovAAfter.Status, PROverlapStatusFailed)
		}
		if why, err := beA.s.mergeOverlapHold(beA.ctx, beA.pr(624)); err != nil || why != "" {
			t.Fatalf("expected #624 hold cleared after stale queued job expired, got why=%q err=%v", why, err)
		}

		// Part B: running Stage-2 apply job is NEVER cancelled by queue-age expiry.
		beB := newOverlapEnv(t)
		nowB := time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC)
		beB.setClock(nowB)
		beB.runnerOnline()
		beB.sharedLogins()
		openOverlapPR(beB, 626, "626aaa", conflictDiff)
		openOverlapPR(beB, 627, "627bbb", conflictDiff)

		jobsB := overlapReconcileJobs(t, beB)
		if len(jobsB) != 1 {
			t.Fatalf("expected 1 Stage-1 job, got %d", len(jobsB))
		}
		dec := PROverlapDecision{
			Action:           PROverlapActionConsolidate,
			KeepPRNumber:     626,
			ClosePRNumber:    627,
			GoalAlignment:    "Consolidate.",
			ArchitecturePlan: "Fold #627 into #626.",
			Summary:          "Consolidate #627 into #626",
		}
		beB.endRound(jobsB[0], "done", "", map[string]any{"structured": dec, "pushed": false})

		ovB := overlapRowByPair(t, beB, 626, 627)
		if ovB.Status != PROverlapStatusApplying || ovB.Stage != proverlap.StageApply || ovB.RunnerJobID == 0 {
			t.Fatalf("expected Stage-2 applying job, got %+v", ovB)
		}
		if _, err := beB.s.db.W.ExecContext(beB.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, ovB.RunnerJobID); err != nil {
			t.Fatal(err)
		}

		laterB := nowB.Add(prReconcileApplyDeferMax + time.Minute)
		beB.setClock(laterB)
		if _, err := beB.s.db.W.ExecContext(beB.ctx, `UPDATE runners SET last_seen_at = ?`, laterB.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		beB.s.CheckPROverlaps(beB.ctx)
		beB.s.Wait()

		if got := overlapJobState(t, beB, ovB.RunnerJobID); got != "running" {
			t.Fatalf("running Stage-2 job state=%q, want running", got)
		}
		ovBAfter, err := beB.s.GetPROverlap(beB.ctx, beB.admin, ovB.ID)
		if err != nil {
			t.Fatal(err)
		}
		if ovBAfter.Status != PROverlapStatusApplying {
			t.Fatalf("running Stage-2 overlap status=%q, want %q", ovBAfter.Status, PROverlapStatusApplying)
		}

		// Part C (5870.11): needs_person rows are NEVER touched by expireStaleQueuedOverlapJobs.
		beC := newOverlapEnv(t)
		nowC := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
		beC.setClock(nowC)
		beC.runnerOnline()
		openOverlapPR(beC, 628, "628aaa", conflictDiff)
		openOverlapPR(beC, 629, "629bbb", conflictDiff)
		ovC := overlapRowByPair(t, beC, 628, 629)
		if _, err := beC.s.db.W.ExecContext(beC.ctx, `UPDATE pr_overlaps SET status = ? WHERE id = ?`, proverlap.StatusNeedsPerson, ovC.ID); err != nil {
			t.Fatal(err)
		}
		beC.setClock(nowC.Add(prReconcileApplyDeferMax + time.Hour))
		beC.s.expireStaleQueuedOverlapJobs(beC.ctx)
		ovCAfter, err := beC.s.GetPROverlap(beC.ctx, beC.admin, ovC.ID)
		if err != nil {
			t.Fatal(err)
		}
		if ovCAfter.Status != PROverlapStatusNeedsPerson {
			t.Fatalf("5870.11: expireStaleQueuedOverlapJobs modified needs_person row to %q", ovCAfter.Status)
		}
	})

	t.Run("pushed_stack_retarget_never_expires_by_deferral_budget", func(t *testing.T) {
		be, job2, dec := pushedStackEnv(t)
		now := be.clockNow()
		be.sg.baseErr = errors.New("forge 503")
		be.endRound(job2, "done", "", pushedResult(dec))
		wantPushedStackHeld(t, be, PROverlapStatusApplying, "after retarget failure")

		later := now.Add(3 * time.Hour)
		be.setClock(later)
		row, err := be.s.prOverlapByID(be.ctx, be.s.db.R, overlapRowByPair(t, be, 10, 11).ID)
		if err != nil {
			t.Fatal(err)
		}
		if overlapDeferralExpired(row, later) {
			t.Fatalf("pushed-stack StageRetarget must never expire by deferral budget: %+v", row)
		}
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		wantPushedStackHeld(t, be, PROverlapStatusApplying, "after 3h with forge error")
	})
}

// WP-2730: Front-of-line protection prevents an unready sibling from holding a
// ready PR during a read-only Stage-1 assessment without hunk conflicts or
// explicit relations. Stage-1 holds also fail open after their configured budget
// and expose wake times on both mergeOverlapHoldWake and readiness.
func TestPROverlapFrontOfLineProtectionAndAssessFailOpen(t *testing.T) {
	disjointA := "diff --git a/internal/a.go b/internal/a.go\n--- a/internal/a.go\n+++ b/internal/a.go\n@@ -1,2 +1,3 @@\n+func a() {}\n" +
		"diff --git a/internal/b.go b/internal/b.go\n--- a/internal/b.go\n+++ b/internal/b.go\n@@ -1,2 +1,3 @@\n+func b() {}\n"
	disjointB := "diff --git a/internal/a.go b/internal/a.go\n--- a/internal/a.go\n+++ b/internal/a.go\n@@ -50,2 +50,3 @@\n+func a2() {}\n" +
		"diff --git a/internal/b.go b/internal/b.go\n--- a/internal/b.go\n+++ b/internal/b.go\n@@ -50,2 +50,3 @@\n+func b2() {}\n"
	conflictDiff := "diff --git a/internal/conf.go b/internal/conf.go\n--- a/internal/conf.go\n+++ b/internal/conf.go\n@@ -1,2 +1,3 @@\n+func conf() {}\n"

	t.Run("front_of_line_ready_pr_not_held_by_unready_non_conflicting_sibling", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()

		openOverlapPR(be, 630, "630aaa", disjointA)
		openOverlapPR(be, 631, "631bbb", disjointB)
		ov := overlapRowByPair(t, be, 630, 631)
		if ov.Status != PROverlapStatusQueued || ov.RunnerJobID == 0 {
			t.Fatalf("expected queued Stage-1 job for #630/#631, got %+v", ov)
		}
		if len(ov.ConflictFiles) != 0 {
			t.Fatalf("expected zero conflict files for disjoint pair, got %v", ov.ConflictFiles)
		}

		// Arm #630 with passing CI; leave #631 unarmed/pending.
		armOverlapPR(t, be, 630, CIPassed)
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(630)); err != nil || why != "" {
			t.Fatalf("ready PR #630 should not be held by unready non-conflicting sibling #631, got why=%q err=%v", why, err)
		}

		// A real hunk conflict still holds #632 even when #633 is unready.
		openOverlapPR(be, 632, "632aaa", conflictDiff)
		openOverlapPR(be, 633, "633bbb", conflictDiff)
		armOverlapPR(t, be, 632, CIPassed)
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(632)); err != nil || why == "" {
			t.Fatalf("ready PR #632 with real hunk conflict should still be held, got why=%q err=%v", why, err)
		}
	})

	t.Run("stage1_assess_fails_open_after_budget_and_sets_wake", func(t *testing.T) {
		be := newOverlapEnv(t)
		now := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
		be.setClock(now)
		be.runnerOnline()

		// Non-conflicting multi-file pair (#634, #635), both armed with passing CI.
		openOverlapPR(be, 634, "634aaa", disjointA)
		openOverlapPR(be, 635, "635bbb", disjointB)
		armOverlapPR(t, be, 634, CIPassed)
		armOverlapPR(t, be, 635, CIPassed)

		ovNoConf := overlapRowByPair(t, be, 634, 635)
		rowNoConf, err := be.s.prOverlapByID(be.ctx, be.s.db.R, ovNoConf.ID)
		if err != nil {
			t.Fatal(err)
		}
		wantWakeNoConf := overlapStageStart(rowNoConf).Add(prReconcileAssessNoConflictHoldMax)

		why, wake, err := be.s.mergeOverlapHoldWake(be.ctx, be.pr(634))
		if err != nil || why == "" {
			t.Fatalf("expected #634 held before budget expires, got why=%q err=%v", why, err)
		}
		if wake == nil || !wake.Equal(wantWakeNoConf) {
			t.Fatalf("mergeOverlapHoldWake(#634) wake=%v, want %v", wake, wantWakeNoConf)
		}
		rd, err := be.s.readiness(be.ctx, be.pr(634))
		if err != nil {
			t.Fatal(err)
		}
		if rd.wake == nil || !rd.wake.Equal(wantWakeNoConf) {
			t.Fatalf("readiness(#634).wake=%v, want %v", rd.wake, wantWakeNoConf)
		}

		be.setClock(now.Add(prReconcileAssessNoConflictHoldMax))
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(634)); err != nil || why != "" {
			t.Fatalf("expected non-conflicting Stage-1 hold on #634 to fail open after %v, got why=%q err=%v",
				prReconcileAssessNoConflictHoldMax, why, err)
		}

		// Conflicting pair (#636, #637) stays held past no-conflict budget and
		// fails open after prReconcileAssessConflictHoldMax.
		be2 := newOverlapEnv(t)
		be2.setClock(now)
		be2.runnerOnline()
		openOverlapPR(be2, 636, "636aaa", conflictDiff)
		openOverlapPR(be2, 637, "637bbb", conflictDiff)
		armOverlapPR(t, be2, 636, CIPassed)
		armOverlapPR(t, be2, 637, CIPassed)

		be2.setClock(now.Add(prReconcileAssessNoConflictHoldMax + 5*time.Minute))
		if why, err := be2.s.mergeOverlapHold(be2.ctx, be2.pr(636)); err != nil || why == "" {
			t.Fatalf("conflicting pair #636 should remain held at %v, got why=%q err=%v",
				prReconcileAssessNoConflictHoldMax+5*time.Minute, why, err)
		}
		be2.setClock(now.Add(prReconcileAssessConflictHoldMax))
		if why, err := be2.s.mergeOverlapHold(be2.ctx, be2.pr(636)); err != nil || why != "" {
			t.Fatalf("conflicting pair #636 should fail open after %v, got why=%q err=%v",
				prReconcileAssessConflictHoldMax, why, err)
		}
	})
}

// WP-2674: Single disjoint file + test/migration/lockfile noise does not
// trigger overlap detection, and zero-conflict ActionStack merges cleanly via
// forge UpdateBranch without enqueuing a Stage-2 LLM job (falling back to
// Stage-2 only when UpdateBranch fails).
func TestPROverlapNoiseGatingAndDeterministicCleanStackMerge(t *testing.T) {
	t.Run("single_disjoint_file_and_noise_skipped", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()

		diffA := strings.Join([]string{
			"diff --git a/internal/core/hub.go b/internal/core/hub.go",
			"--- a/internal/core/hub.go",
			"+++ b/internal/core/hub.go",
			"@@ -5,2 +5,3 @@",
			"+func hubA() {}",
			"diff --git a/internal/core/hub_test.go b/internal/core/hub_test.go",
			"--- a/internal/core/hub_test.go",
			"+++ b/internal/core/hub_test.go",
			"@@ -5,2 +5,3 @@",
			"+func TestHubA() {}",
			"diff --git a/internal/db/migrations/0401_pr_overlaps.sql b/internal/db/migrations/0401_pr_overlaps.sql",
			"--- a/internal/db/migrations/0401_pr_overlaps.sql",
			"+++ b/internal/db/migrations/0401_pr_overlaps.sql",
			"@@ -1,2 +1,3 @@",
			"+SELECT 1;",
			"diff --git a/go.sum b/go.sum",
			"--- a/go.sum",
			"+++ b/go.sum",
			"@@ -1,2 +1,3 @@",
			"+mod v1.0.0 h1:aaa",
		}, "\n") + "\n"
		diffB := strings.Join([]string{
			"diff --git a/internal/core/hub.go b/internal/core/hub.go",
			"--- a/internal/core/hub.go",
			"+++ b/internal/core/hub.go",
			"@@ -400,2 +400,3 @@",
			"+func hubB() {}",
			"diff --git a/internal/core/hub_test.go b/internal/core/hub_test.go",
			"--- a/internal/core/hub_test.go",
			"+++ b/internal/core/hub_test.go",
			"@@ -400,2 +400,3 @@",
			"+func TestHubB() {}",
			"diff --git a/internal/db/migrations/0401_pr_overlaps.sql b/internal/db/migrations/0401_pr_overlaps.sql",
			"--- a/internal/db/migrations/0401_pr_overlaps.sql",
			"+++ b/internal/db/migrations/0401_pr_overlaps.sql",
			"@@ -1,2 +1,3 @@",
			"+SELECT 2;",
			"diff --git a/go.sum b/go.sum",
			"--- a/go.sum",
			"+++ b/go.sum",
			"@@ -1,2 +1,3 @@",
			"+mod v1.0.1 h1:bbb",
		}, "\n") + "\n"

		openOverlapPR(be, 640, "640aaa", diffA)
		openOverlapPR(be, 641, "641bbb", diffB)

		var count int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM pr_overlaps`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("expected 0 pr_overlaps rows for 1 disjoint file + noise, got %d", count)
		}
		if jobs := overlapReconcileJobs(t, be); len(jobs) != 0 {
			t.Fatalf("expected 0 pr_reconcile jobs for 1 disjoint file + noise, got %d", len(jobs))
		}
	})

	setupFollowsPair := func(t *testing.T, be *bsEnv, parentNum, childNum int, parentSHA, childSHA string) int64 {
		t.Helper()
		issA, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Type: "task", Title: fmt.Sprintf("Parent %d", parentNum)})
		if err != nil {
			t.Fatal(err)
		}
		issB, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Type: "task", Title: fmt.Sprintf("Child %d", childNum)})
		if err != nil {
			t.Fatal(err)
		}
		if err := be.s.AddRelation(be.ctx, be.admin, issB.Key, "follows", issA.Key); err != nil {
			t.Fatal(err)
		}
		diffA := fmt.Sprintf("diff --git a/internal/parent_%d.go b/internal/parent_%d.go\n--- a/internal/parent_%d.go\n+++ b/internal/parent_%d.go\n@@ -1,2 +1,3 @@\n+func p%d() {}\n", parentNum, parentNum, parentNum, parentNum, parentNum)
		diffB := fmt.Sprintf("diff --git a/internal/child_%d.go b/internal/child_%d.go\n--- a/internal/child_%d.go\n+++ b/internal/child_%d.go\n@@ -1,2 +1,3 @@\n+func c%d() {}\n", childNum, childNum, childNum, childNum, childNum)
		openOverlapPR(be, parentNum, parentSHA, diffA)
		linkPRToIssue(t, be, issA.ID, be.pr(parentNum))
		openOverlapPR(be, childNum, childSHA, diffB)
		linkPRToIssue(t, be, issB.ID, be.pr(childNum))
		if _, err := be.s.TriggerPROverlapCheck(be.ctx, be.admin, be.pr(childNum).ID); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		jobs := overlapReconcileJobs(t, be)
		if len(jobs) != 1 {
			t.Fatalf("expected 1 Stage-1 job for #%d/#%d, got %d", parentNum, childNum, len(jobs))
		}
		return jobs[0]
	}

	t.Run("deterministic_zero_conflict_stack_merge_skips_stage2_llm", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		be.s.Forges = &advancingUpdateForge{shipForge: be.sg, newHead: map[int]string{643: "643merged"}}
		be.sg.behind = map[string]bool{"643bbb": true}

		stage1Job := setupFollowsPair(t, be, 642, 643, "642aaa", "643bbb")

		// Take runner offline before Stage-1 ends to prove no LLM runner is needed.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = 0`); err != nil {
			t.Fatal(err)
		}
		dec := PROverlapDecision{
			Action:           PROverlapActionStack,
			ParentPRNumber:   642,
			ChildPRNumber:    643,
			GoalAlignment:    "Follows relation.",
			ArchitecturePlan: "Cleanly stack #643 onto #642.",
			Summary:          "Stack #643 onto #642",
		}
		be.endRound(stage1Job, "done", "", map[string]any{"structured": dec, "pushed": false})

		if got := be.pr(643).BaseRef; got != "feat-642" {
			t.Fatalf("child #643 base_ref=%q, want feat-642", got)
		}
		if got := be.pr(643).HeadSHA; got != "643merged" {
			t.Fatalf("child #643 head_sha=%q, want 643merged", got)
		}
		be.sg.sm.Lock()
		updates := append([]int(nil), be.sg.updates...)
		be.sg.sm.Unlock()
		if !slices.Contains(updates, 643) {
			t.Fatalf("expected UpdateBranch called for #643, got updates=%v", updates)
		}
		ov := overlapRowByPair(t, be, 642, 643)
		if ov.Status != PROverlapStatusReconciled {
			t.Fatalf("expected status=%q after deterministic stack update, got %q (note=%q)",
				PROverlapStatusReconciled, ov.Status, ov.OutcomeNote)
		}
		if !strings.Contains(ov.OutcomeNote, "updated branch from parent") {
			t.Fatalf("5870.27: outcome_note=%q, want updated branch wording", ov.OutcomeNote)
		}
		if jobs := overlapReconcileJobs(t, be); len(jobs) != 1 {
			t.Fatalf("expected exactly 1 pr_reconcile job (no Stage-2 LLM), got %d", len(jobs))
		}
	})

	// 5870.2: UpdateBranch returning nil without advancing the child head SHA
	// must NOT falsely finalize as reconciled; it must fall back to Stage-2.
	t.Run("deterministic_update_without_head_advance_falls_back_to_stage2", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		be.sg.behind = map[string]bool{"647bbb": true}
		// Plain shipForge.UpdateBranch returns nil without advancing HeadSHA.

		stage1Job := setupFollowsPair(t, be, 646, 647, "646aaa", "647bbb")
		dec := PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 646, ChildPRNumber: 647,
			GoalAlignment: "Follows relation.", ArchitecturePlan: "Stack #647 onto #646.", Summary: "Stack #647 onto #646",
		}
		be.endRound(stage1Job, "done", "", map[string]any{"structured": dec, "pushed": false})

		ov := overlapRowByPair(t, be, 646, 647)
		if ov.Status != PROverlapStatusApplying || ov.Stage != proverlap.StageApply {
			t.Fatalf("5870.2: expected fallback to applying/apply when head did not move, got status=%q stage=%q", ov.Status, ov.Stage)
		}
		if jobs := overlapReconcileJobs(t, be); len(jobs) != 2 {
			t.Fatalf("5870.2: expected 2 pr_reconcile jobs (Stage-2 fallback), got %d", len(jobs))
		}
	})

	// 5870.9: BehindBase error must NOT invoke UpdateBranch; fall back to Stage-2.
	t.Run("behind_base_error_skips_update_branch_and_falls_back", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		be.sg.behindErr = errors.New("forge timeout")

		stage1Job := setupFollowsPair(t, be, 648, 649, "648aaa", "649bbb")
		dec := PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 648, ChildPRNumber: 649,
			GoalAlignment: "Follows relation.", ArchitecturePlan: "Stack #649 onto #648.", Summary: "Stack #649 onto #648",
		}
		be.endRound(stage1Job, "done", "", map[string]any{"structured": dec, "pushed": false})

		be.sg.sm.Lock()
		updates := append([]int(nil), be.sg.updates...)
		be.sg.sm.Unlock()
		if len(updates) != 0 {
			t.Fatalf("5870.9: expected 0 UpdateBranch calls on BehindBase error, got %v", updates)
		}
		if jobs := overlapReconcileJobs(t, be); len(jobs) != 2 {
			t.Fatalf("5870.9: expected Stage-2 fallback (2 jobs), got %d", len(jobs))
		}
	})

	// 5870.6: GitLab forge and unmergeable child skip deterministic UpdateBranch.
	t.Run("gitlab_and_unmergeable_child_skip_deterministic_update", func(t *testing.T) {
		beGL := newOverlapEnv(t)
		beGL.runnerOnline()
		stage1GL := setupFollowsPair(t, beGL, 650, 651, "650aaa", "651bbb")
		if _, err := beGL.s.db.W.ExecContext(beGL.ctx, `UPDATE forges SET kind = 'gitlab' WHERE id = ?`, beGL.f.ID); err != nil {
			t.Fatal(err)
		}
		beGL.endRound(stage1GL, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionStack, ParentPRNumber: 650, ChildPRNumber: 651,
				GoalAlignment: "g", ArchitecturePlan: "a", Summary: "s",
			},
			"pushed": false,
		})
		beGL.sg.sm.Lock()
		glUpdates := len(beGL.sg.updates)
		beGL.sg.sm.Unlock()
		if glUpdates != 0 || len(overlapReconcileJobs(t, beGL)) != 2 {
			t.Fatalf("5870.6 gitlab: updates=%d jobs=%d, want 0 updates and 2 jobs", glUpdates, len(overlapReconcileJobs(t, beGL)))
		}

		beUnm := newOverlapEnv(t)
		beUnm.runnerOnline()
		stage1Unm := setupFollowsPair(t, beUnm, 652, 653, "652aaa", "653bbb")
		if _, err := beUnm.s.db.W.ExecContext(beUnm.ctx, `UPDATE pull_requests SET mergeable = 0 WHERE id = ?`, beUnm.pr(653).ID); err != nil {
			t.Fatal(err)
		}
		beUnm.endRound(stage1Unm, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionStack, ParentPRNumber: 652, ChildPRNumber: 653,
				GoalAlignment: "g", ArchitecturePlan: "a", Summary: "s",
			},
			"pushed": false,
		})
		beUnm.sg.sm.Lock()
		unmUpdates := len(beUnm.sg.updates)
		beUnm.sg.sm.Unlock()
		if unmUpdates != 0 || len(overlapReconcileJobs(t, beUnm)) != 2 {
			t.Fatalf("5870.6 unmergeable: updates=%d jobs=%d, want 0 updates and 2 jobs", unmUpdates, len(overlapReconcileJobs(t, beUnm)))
		}
	})

	// 5870.13: Verify migration 0402 backfill semantics on legacy rows (stage_started_at = 0).
	t.Run("migration_0402_backfills_stage_started_at", func(t *testing.T) {
		be := newOverlapEnv(t)
		conflictDiff := "diff --git a/internal/mig.go b/internal/mig.go\n--- a/internal/mig.go\n+++ b/internal/mig.go\n@@ -1,2 +1,3 @@\n+func mig() {}\n"
		openOverlapPR(be, 654, "654aaa", conflictDiff)
		openOverlapPR(be, 655, "655bbb", conflictDiff)
		ov := overlapRowByPair(t, be, 654, 655)
		wantUpdated := int64(1766000000000)
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`UPDATE pr_overlaps SET stage_started_at = 0, updated_at = ? WHERE id = ?`, wantUpdated, ov.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`UPDATE pr_overlaps SET stage_started_at = updated_at WHERE stage_started_at = 0`); err != nil {
			t.Fatal(err)
		}
		var gotStarted sql.NullInt64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT stage_started_at FROM pr_overlaps WHERE id = ?`, ov.ID).Scan(&gotStarted); err != nil {
			t.Fatal(err)
		}
		if !gotStarted.Valid || gotStarted.Int64 != wantUpdated {
			t.Fatalf("5870.13: stage_started_at backfill = %v, want %d", gotStarted, wantUpdated)
		}
	})

	t.Run("deterministic_stack_merge_conflict_falls_back_to_stage2_llm", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		be.sg.behind = map[string]bool{"645bbb": true}
		be.sg.updateErr = &forgeAPIError{method: "POST", path: "/pulls/update", status: 409, body: "merge conflict"}

		stage1Job := setupFollowsPair(t, be, 644, 645, "644aaa", "645bbb")
		dec := PROverlapDecision{
			Action:           PROverlapActionStack,
			ParentPRNumber:   644,
			ChildPRNumber:    645,
			GoalAlignment:    "Follows relation.",
			ArchitecturePlan: "Stack #645 onto #644.",
			Summary:          "Stack #645 onto #644",
		}
		be.endRound(stage1Job, "done", "", map[string]any{"structured": dec, "pushed": false})

		if got := be.pr(645).BaseRef; got != "feat-644" {
			t.Fatalf("child #645 base_ref=%q, want feat-644", got)
		}
		be.sg.sm.Lock()
		updates := append([]int(nil), be.sg.updates...)
		be.sg.sm.Unlock()
		if !slices.Contains(updates, 645) {
			t.Fatalf("expected UpdateBranch attempted for #645, got updates=%v", updates)
		}
		ov := overlapRowByPair(t, be, 644, 645)
		if ov.Status != PROverlapStatusApplying || ov.Stage != proverlap.StageApply {
			t.Fatalf("expected fallback to applying/apply, got status=%q stage=%q (note=%q)",
				ov.Status, ov.Stage, ov.OutcomeNote)
		}
		if jobs := overlapReconcileJobs(t, be); len(jobs) != 2 {
			t.Fatalf("expected 2 pr_reconcile jobs (Stage-1 + Stage-2 fallback), got %d", len(jobs))
		}
	})
}
