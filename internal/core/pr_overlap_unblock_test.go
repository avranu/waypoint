package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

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

	// 5874.1: If a running Stage-2 ActionStack job already pushed commits onto
	// childPR and parentPR closes without merging (or the job fails/cancels
	// after pushing), Gate 2 must hold childPR in StatusNeedsPerson/StageApply
	// rather than dropping the merge hold.
	t.Run("parent_closes_after_stage2_push_holds_child_for_person", func(t *testing.T) {
		be4 := newOverlapEnv(t)
		be4.runnerOnline()
		openOverlapPR(be4, 617, "617aaa", conflictDiff)
		openOverlapPR(be4, 618, "618bbb", conflictDiff)
		jobs4 := overlapReconcileJobs(t, be4)
		dec4 := PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 617, ChildPRNumber: 618,
			GoalAlignment: "stack", ArchitecturePlan: "stack #618 onto #617", Summary: "stack #618 onto #617",
		}
		be4.endRound(jobs4[0], "done", "", map[string]any{"structured": dec4, "pushed": false})
		ov4 := overlapRowByPair(t, be4, 617, 618)
		if ov4.RunnerJobID == 0 {
			t.Fatalf("expected Stage-2 job, got %+v", ov4)
		}
		if _, err := be4.s.db.W.ExecContext(be4.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, ov4.RunnerJobID); err != nil {
			t.Fatal(err)
		}
		// Parent closes WITHOUT merging while Stage-2 is running.
		be4.pullHook("closed", ForgePR{
			Number: 617, Title: "PR 617", Author: "claude",
			Body:    "PR 617\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-617", HeadRepo: "me/app", HeadSHA: "617aaa", State: "closed",
		})
		be4.s.Wait()
		// Stage-2 finishes after having already pushed commits to child #618.
		be4.endRound(ov4.RunnerJobID, "done", "", map[string]any{"structured": dec4, "pushed": true, "commit": "618pushed"})
		ovEnd := overlapRowByPair(t, be4, 617, 618)
		if ovEnd.Status != PROverlapStatusNeedsPerson || ovEnd.Stage != proverlap.StageApply || ovEnd.RequestID == 0 {
			t.Fatalf("5874.1: expected StatusNeedsPerson/StageApply with request on child after unmerged parent closed, got status=%q stage=%q req=%d note=%q",
				ovEnd.Status, ovEnd.Stage, ovEnd.RequestID, ovEnd.OutcomeNote)
		}
		if why, err := be4.s.mergeOverlapHold(be4.ctx, be4.pr(618)); err != nil || why == "" {
			t.Fatalf("5874.1: child #618 must remain merge-held after unmerged parent closed with pushed commits, got why=%q err=%v", why, err)
		}
	})

	t.Run("parent_merges_with_clean_stage2_push_resolves_child", func(t *testing.T) {
		be5 := newOverlapEnv(t)
		be5.runnerOnline()
		openOverlapPR(be5, 619, "619aaa", conflictDiff)
		openOverlapPR(be5, 660, "660bbb", conflictDiff)
		jobs5 := overlapReconcileJobs(t, be5)
		dec5 := PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 619, ChildPRNumber: 660,
			GoalAlignment: "stack", ArchitecturePlan: "stack #660 onto #619", Summary: "stack #660 onto #619",
		}
		be5.endRound(jobs5[0], "done", "", map[string]any{"structured": dec5, "pushed": false})
		ov5 := overlapRowByPair(t, be5, 619, 660)
		if _, err := be5.s.db.W.ExecContext(be5.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, ov5.RunnerJobID); err != nil {
			t.Fatal(err)
		}
		be5.pullHook("closed", ForgePR{
			Number: 619, Title: "PR 619", Author: "claude",
			Body:    "PR 619\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-619", HeadRepo: "me/app", HeadSHA: "619aaa", State: "merged",
		})
		be5.s.Wait()
		be5.endRound(ov5.RunnerJobID, "done", "", map[string]any{"structured": dec5, "pushed": true, "commit": "660pushed"})
		ovEnd := overlapRowByPair(t, be5, 619, 660)
		if ovEnd.Status != PROverlapStatusResolved {
			t.Fatalf("5874.1: expected clean resolution when parent merged and Stage-2 finished ActionStack, got status=%q note=%q",
				ovEnd.Status, ovEnd.OutcomeNote)
		}
	})

	// 5908.3: When parent merges while Stage-2 is running and Stage-2 finishes
	// done with pushed=true but an invalid/incomplete decision (missing or
	// mismatched PR numbers), Gate 2 must validate the decision and hold the
	// child in StatusNeedsPerson/StageApply rather than resolving.
	t.Run("parent_merges_with_invalid_stage2_decision_holds_child", func(t *testing.T) {
		be6 := newOverlapEnv(t)
		be6.runnerOnline()
		openOverlapPR(be6, 661, "661aaa", conflictDiff)
		openOverlapPR(be6, 662, "662bbb", conflictDiff)
		jobs6 := overlapReconcileJobs(t, be6)
		dec6 := PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 661, ChildPRNumber: 662,
			GoalAlignment: "stack", ArchitecturePlan: "stack #662 onto #661", Summary: "stack #662 onto #661",
		}
		be6.endRound(jobs6[0], "done", "", map[string]any{"structured": dec6, "pushed": false})
		ov6 := overlapRowByPair(t, be6, 661, 662)
		if _, err := be6.s.db.W.ExecContext(be6.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, ov6.RunnerJobID); err != nil {
			t.Fatal(err)
		}
		be6.pullHook("closed", ForgePR{
			Number: 661, Title: "PR 661", Author: "claude",
			Body:    "PR 661\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-661", HeadRepo: "me/app", HeadSHA: "661aaa", State: "merged",
		})
		be6.s.Wait()
		// Invalid decision: action=stack with missing parent/child PR numbers.
		be6.endRound(ov6.RunnerJobID, "done", "", map[string]any{
			"structured": PROverlapDecision{Action: PROverlapActionStack},
			"pushed":     true,
			"commit":     "662pushed",
		})
		ovEnd := overlapRowByPair(t, be6, 661, 662)
		if ovEnd.Status != PROverlapStatusNeedsPerson || ovEnd.Stage != proverlap.StageApply {
			t.Fatalf("5908.3: invalid Stage-2 decision after parent merge must hold child, got status=%q stage=%q note=%q",
				ovEnd.Status, ovEnd.Stage, ovEnd.OutcomeNote)
		}
		if why, err := be6.s.mergeOverlapHold(be6.ctx, be6.pr(662)); err != nil || why == "" {
			t.Fatalf("5908.3: child #662 must remain merge-held, got why=%q err=%v", why, err)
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
		// c11698: give the row an exhausted defer_count so the assertion
		// genuinely exercises the overlapIsRetargetStage exemption rather than
		// short-circuiting on DeferCount <= 0.
		if row.DeferCount = prReconcileMaxDeferrals; overlapDeferralExpired(row, later) {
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

// WP-2674 / WP-2730: Single disjoint hub-file + noise/distinct-migration
// touches do not trigger overlap detection, while real hunk conflicts on
// existing migrations or secrets are detected and reconciled, and paused or
// upgrade-backfilled rows never prematurely expire their deferral budget.
func TestPROverlapNoiseGatingAndMigrationConflicts(t *testing.T) {
	t.Run("single_disjoint_file_and_noise_skipped", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()

		diffA := strings.Join([]string{
			"diff --git a/internal/core/hub.go b/internal/core/hub.go",
			"index aaa1111..bbb1111 100644",
			"--- a/internal/core/hub.go",
			"+++ b/internal/core/hub.go",
			"@@ -5,2 +5,3 @@",
			"+func hubA() {}",
			"diff --git a/internal/core/hub_test.go b/internal/core/hub_test.go",
			"index aaa1111..bbb1111 100644",
			"--- a/internal/core/hub_test.go",
			"+++ b/internal/core/hub_test.go",
			"@@ -5,2 +5,3 @@",
			"+func TestHubA() {}",
			"diff --git a/internal/db/migrations/0402_feature_a.sql b/internal/db/migrations/0402_feature_a.sql",
			"new file mode 100644",
			"--- /dev/null",
			"+++ b/internal/db/migrations/0402_feature_a.sql",
			"@@ -0,0 +1,2 @@",
			"+SELECT 1;",
			"diff --git a/internal/proto/foo.pb.go b/internal/proto/foo.pb.go",
			"--- a/internal/proto/foo.pb.go",
			"+++ b/internal/proto/foo.pb.go",
			"@@ -5,2 +5,3 @@",
			"+// protoA",
			"diff --git a/go.sum b/go.sum",
			"--- a/go.sum",
			"+++ b/go.sum",
			"@@ -1,2 +1,3 @@",
			"+mod v1.0.0 h1:aaa",
		}, "\n") + "\n"
		diffB := strings.Join([]string{
			"diff --git a/internal/core/hub.go b/internal/core/hub.go",
			"index aaa1111..ccc1111 100644",
			"--- a/internal/core/hub.go",
			"+++ b/internal/core/hub.go",
			"@@ -400,2 +400,3 @@",
			"+func hubB() {}",
			"diff --git a/internal/core/hub_test.go b/internal/core/hub_test.go",
			"index aaa1111..ccc1111 100644",
			"--- a/internal/core/hub_test.go",
			"+++ b/internal/core/hub_test.go",
			"@@ -400,2 +400,3 @@",
			"+func TestHubB() {}",
			"diff --git a/internal/db/migrations/0402_feature_b.sql b/internal/db/migrations/0402_feature_b.sql",
			"new file mode 100644",
			"--- /dev/null",
			"+++ b/internal/db/migrations/0402_feature_b.sql",
			"@@ -0,0 +1,2 @@",
			"+SELECT 2;",
			"diff --git a/internal/proto/foo.pb.go b/internal/proto/foo.pb.go",
			"--- a/internal/proto/foo.pb.go",
			"+++ b/internal/proto/foo.pb.go",
			"@@ -400,2 +400,3 @@",
			"+// protoB",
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

	// 5898.2: Two PRs editing the same existing numbered migration at
	// overlapping lines must create an overlap record and dispatch Stage-1.
	t.Run("same_path_migration_hunk_conflict_reconciled", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		migA := "diff --git a/internal/db/migrations/0401_pr_overlaps.sql b/internal/db/migrations/0401_pr_overlaps.sql\n" +
			"--- a/internal/db/migrations/0401_pr_overlaps.sql\n+++ b/internal/db/migrations/0401_pr_overlaps.sql\n@@ -1,2 +1,3 @@\n+SELECT 1;\n"
		migB := "diff --git a/internal/db/migrations/0401_pr_overlaps.sql b/internal/db/migrations/0401_pr_overlaps.sql\n" +
			"--- a/internal/db/migrations/0401_pr_overlaps.sql\n+++ b/internal/db/migrations/0401_pr_overlaps.sql\n@@ -1,2 +1,3 @@\n+SELECT 2;\n"

		openOverlapPR(be, 642, "642aaa", migA)
		openOverlapPR(be, 643, "643bbb", migB)

		ov := overlapRowByPair(t, be, 642, 643)
		if !slices.Equal(ov.ConflictFiles, []string{"internal/db/migrations/0401_pr_overlaps.sql"}) {
			t.Fatalf("5898.2: ConflictFiles=%v, want [internal/db/migrations/0401_pr_overlaps.sql]", ov.ConflictFiles)
		}
		if ov.Status != PROverlapStatusQueued || ov.RunnerJobID == 0 {
			t.Fatalf("5898.2: expected queued Stage-1 job for conflicting migration edit, got status=%q job=%d", ov.Status, ov.RunnerJobID)
		}
	})

	// 5874.11: Overlapping edits to encrypted secret files (*.sops.*) must be
	// detected as hunk conflicts rather than ignored as noise.
	t.Run("sops_secret_hunk_conflict_reconciled", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		sopsA := "diff --git a/secrets/prod.sops.env b/secrets/prod.sops.env\n--- a/secrets/prod.sops.env\n+++ b/secrets/prod.sops.env\n@@ -1,2 +1,3 @@\n+KEY=ENC[A]\n"
		sopsB := "diff --git a/secrets/prod.sops.env b/secrets/prod.sops.env\n--- a/secrets/prod.sops.env\n+++ b/secrets/prod.sops.env\n@@ -1,2 +1,3 @@\n+KEY=ENC[B]\n"

		openOverlapPR(be, 644, "644aaa", sopsA)
		openOverlapPR(be, 645, "645bbb", sopsB)

		ov := overlapRowByPair(t, be, 644, 645)
		if !slices.Equal(ov.ConflictFiles, []string{"secrets/prod.sops.env"}) {
			t.Fatalf("5874.11: ConflictFiles=%v, want [secrets/prod.sops.env]", ov.ConflictFiles)
		}
		if ov.Status != PROverlapStatusQueued || ov.RunnerJobID == 0 {
			t.Fatalf("5874.11: expected queued Stage-1 job for sops conflict, got status=%q job=%d", ov.Status, ov.RunnerJobID)
		}
	})

	// 5874.6: Paused agents must never fail an overlap row after 30 minutes
	// when no deferral occurred; once unpaused, reconciliation dispatches cleanly.
	t.Run("agents_paused_over_30m_does_not_fail_overlap", func(t *testing.T) {
		be := newOverlapEnv(t)
		now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
		be.setClock(now)
		be.runnerOnline()

		be.pauseAgents(true)
		conflictDiff := "diff --git a/internal/paused.go b/internal/paused.go\n--- a/internal/paused.go\n+++ b/internal/paused.go\n@@ -1,2 +1,3 @@\n+func p() {}\n"
		openOverlapPR(be, 646, "646aaa", conflictDiff)
		openOverlapPR(be, 647, "647bbb", conflictDiff)

		ov := overlapRowByPair(t, be, 646, 647)
		if ov.Status != PROverlapStatusDetected || ov.DeferCount != 0 {
			t.Fatalf("expected detected/defer_count=0 while agents paused, got status=%q defer_count=%d", ov.Status, ov.DeferCount)
		}

		// Advance 45m while still paused and run CheckPROverlaps.
		later := now.Add(45 * time.Minute)
		be.setClock(later)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, later.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		ovPaused := overlapRowByPair(t, be, 646, 647)
		if ovPaused.Status != PROverlapStatusDetected {
			t.Fatalf("5874.6: paused overlap must stay detected after 45m, got status=%q note=%q", ovPaused.Status, ovPaused.OutcomeNote)
		}

		// Unpause: row dispatches cleanly instead of failing immediately.
		be.pauseAgents(false)
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		ovResumed := overlapRowByPair(t, be, 646, 647)
		if ovResumed.Status != PROverlapStatusQueued || ovResumed.RunnerJobID == 0 {
			t.Fatalf("5874.6: expected queued Stage-1 job after unpausing, got status=%q job=%d note=%q",
				ovResumed.Status, ovResumed.RunnerJobID, ovResumed.OutcomeNote)
		}
	})

	// 5870.13 / 5874.14 / c11697: Verify post-migration 0409 backfill semantics
	// on legacy rows (stage_started_at = old updated_at, defer_count = 0; the
	// SQL migration itself is verified in internal/db/pr_overlaps_bounds_test.go):
	// backfilled rows must not expire immediately on upgrade and must get a full
	// deferral budget starting at now on their first actual deferral.
	t.Run("migration_0409_backfilled_row_gets_full_deferral_budget", func(t *testing.T) {
		be := newOverlapEnv(t)
		now := time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)
		be.setClock(now)
		// Offline runner so CheckPROverlaps exercises pre-enqueue deferral.
		conflictDiff := "diff --git a/internal/mig.go b/internal/mig.go\n--- a/internal/mig.go\n+++ b/internal/mig.go\n@@ -1,2 +1,3 @@\n+func mig() {}\n"
		openOverlapPR(be, 654, "654aaa", conflictDiff)
		openOverlapPR(be, 655, "655bbb", conflictDiff)
		ov := overlapRowByPair(t, be, 654, 655)

		oldUpdated := now.Add(-2 * time.Hour).UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`UPDATE pr_overlaps SET status = ?, stage = ?, runner_job_id = NULL, defer_count = 0, stage_started_at = ?, next_retry_at = NULL, updated_at = ? WHERE id = ?`,
			proverlap.StatusDetected, proverlap.StageAssess, oldUpdated, oldUpdated, ov.ID); err != nil {
			t.Fatal(err)
		}

		// Sweep after upgrade: row gets deferred with a fresh stage_started_at=now
		// instead of immediately failing.
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		ovAfter := overlapRowByPair(t, be, 654, 655)
		if ovAfter.Status != PROverlapStatusDetected || ovAfter.DeferCount != 1 {
			t.Fatalf("5874.14: backfilled row should get first deferral (detected, defer_count=1), got status=%q defer_count=%d note=%q",
				ovAfter.Status, ovAfter.DeferCount, ovAfter.OutcomeNote)
		}
		if !ovAfter.StageStartedAt.Equal(now) {
			t.Fatalf("5874.14: expected fresh stage_started_at=%v on first deferral, got %v", now, ovAfter.StageStartedAt)
		}
	})

	// c11696: Pairs sharing a single non-lockfile file with disjoint hunks must
	// not re-download PR diffs on every 5-minute CheckPROverlaps sweep (and
	// within a single sweep each PR's diff is fetched at most once). Pushing a
	// new commit or flipping mergeable=false invalidates the cached clean check.
	t.Run("disjoint_single_file_skips_repeated_diff_fetches_and_invalidates_on_change", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		hookForge := &overlapHookForge{shipForge: be.sg}
		be.s.Forges = hookForge

		diff660 := "diff --git a/internal/core/busy.go b/internal/core/busy.go\nindex aaa1111..b660b660 100644\n--- a/internal/core/busy.go\n+++ b/internal/core/busy.go\n@@ -1,2 +1,3 @@\n+func busy660() {}\n"
		diff661 := "diff --git a/internal/core/busy.go b/internal/core/busy.go\nindex aaa1111..b661b661 100644\n--- a/internal/core/busy.go\n+++ b/internal/core/busy.go\n@@ -100,2 +100,3 @@\n+func busy661() {}\n"
		diff662 := "diff --git a/internal/core/busy.go b/internal/core/busy.go\nindex aaa1111..b662b662 100644\n--- a/internal/core/busy.go\n+++ b/internal/core/busy.go\n@@ -200,2 +200,3 @@\n+func busy662() {}\n"

		openOverlapPR(be, 660, "660aaa", diff660)
		openOverlapPR(be, 661, "661bbb", diff661)
		openOverlapPR(be, 662, "662ccc", diff662)

		var count int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM pr_overlaps`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("expected 0 pr_overlaps rows for 3 disjoint single-file PRs, got %d", count)
		}

		// Repeated periodic sweeps with unchanged heads must make 0 PRDiff calls.
		hookForge.diffCalls.Store(0)
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		if calls := hookForge.diffCalls.Load(); calls != 0 {
			t.Fatalf("c11696: repeated CheckPROverlaps sweeps made %d PRDiff calls for unchanged disjoint single-file pairs, want 0", calls)
		}

		// Clear the clean cache to simulate cold start / restart and verify a
		// single sweep downloads each PR's diff at most once (3 calls, not 6).
		be.s.overlapClean.deletePR(be.pr(660).ID)
		be.s.overlapClean.deletePR(be.pr(661).ID)
		be.s.overlapClean.deletePR(be.pr(662).ID)
		hookForge.diffCalls.Store(0)
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		if calls := hookForge.diffCalls.Load(); calls != 3 {
			t.Fatalf("c11696: cold sweep over 3 disjoint single-file PRs made %d PRDiff calls, want 3 (once per PR)", calls)
		}
		// Immediately following sweep hits the clean cache again (0 PRDiff calls).
		hookForge.diffCalls.Store(0)
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		if calls := hookForge.diffCalls.Load(); calls != 0 {
			t.Fatalf("c11696: post-warm sweep made %d PRDiff calls, want 0", calls)
		}

		// Pushing a conflicting commit on #661 invalidates its cached clean pairs
		// and creates an overlap record with #660.
		conflict661 := "diff --git a/internal/core/busy.go b/internal/core/busy.go\nindex aaa1111..c661c661 100644\n--- a/internal/core/busy.go\n+++ b/internal/core/busy.go\n@@ -1,2 +1,3 @@\n+func busy661Conflict() {}\n"
		setOverlapDiff(be, "661ddd", conflict661)
		be.pullHook("synchronize", ForgePR{
			Number: 661, Title: "PR 661", Author: "claude",
			Body:    "PR 661\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-661", HeadRepo: "me/app", HeadSHA: "661ddd", State: "open",
		})
		be.s.Wait()

		ov := overlapRowByPair(t, be, 660, 661)
		if !slices.Equal(ov.ConflictFiles, []string{"internal/core/busy.go"}) {
			t.Fatalf("c11696: expected conflict detected after head push on #661, got %+v", ov)
		}

		// Flipping mergeable=false on #662 invalidates the clean cache for #660/#662.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET mergeable = 0 WHERE id = ?`, be.pr(662).ID); err != nil {
			t.Fatal(err)
		}
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		ovMerge := overlapRowByPair(t, be, 660, 662)
		if !slices.Contains(ovMerge.Reasons, proverlap.ReasonForgeConflict) {
			t.Fatalf("c11696: expected forge_conflict detected when #662 mergeable flipped false, got %+v", ovMerge)
		}
	})
}

// overlapStaleRefForge reports an old head for the diff of the listed PRs.
type overlapStaleRefForge struct {
	*shipForge
	stale map[int]string
}

func (f *overlapStaleRefForge) PRDiffHead(_ context.Context, _ *Forge, _ string, number int) (string, error) {
	if sha, ok := f.stale[number]; ok {
		return sha, nil
	}
	return "", ErrUnsupported
}

// c11884: a diff the forge still serves for the previous head must not settle
// the new head as clean; the conflict shows once the forge catches up.
func TestPROverlapStaleForgeDiffIsNotRememberedAsClean(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	forge := &overlapStaleRefForge{shipForge: be.sg, stale: map[int]string{}}
	be.s.Forges = forge
	diff := func(blob string, line int) string {
		return fmt.Sprintf("diff --git a/lag.go b/lag.go\nindex aaa1111..%s 100644\n--- a/lag.go\n+++ b/lag.go\n@@ -%d,2 +%d,3 @@\n+func f%s() {}\n", blob, line, line, blob)
	}
	openOverlapPR(be, 670, "670aaa", diff("b670b67", 1))
	openOverlapPR(be, 671, "671bbb", diff("b671b67", 100))

	setOverlapDiff(be, "671ddd", diff("b671b67", 100)) // still the old head's
	forge.stale[671] = "671bbb"
	pushed := ForgePR{
		Number: 671, Title: "PR 671", Author: "claude",
		Body:    "PR 671\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-671", HeadRepo: "me/app", HeadSHA: "671ddd", State: "open",
	}
	be.pullHook("synchronize", pushed)
	be.s.Wait()

	be.fg.setPR(be.f, "me/app", pushed, diff("c671c67", 1))
	delete(forge.stale, 671)
	be.s.CheckPROverlaps(be.ctx)
	be.s.Wait()
	if ov := overlapRowByPair(t, be, 670, 671); !slices.Equal(ov.ConflictFiles, []string{"lag.go"}) {
		t.Fatalf("conflict pushed to #671 not detected: %+v", ov)
	}
}

// c11885: time with agents paused can use up the deferral budget, but the row
// still gets an attempt, and fails only when that one can't dispatch either.
func TestPROverlapExpiredBudgetStillGetsAnAttempt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		online bool
		want   string
	}{{"runner_back", true, PROverlapStatusQueued}, {"runner_still_offline", false, PROverlapStatusFailed}} {
		t.Run(tc.name, func(t *testing.T) {
			be := newOverlapEnv(t)
			now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
			be.setClock(now)
			conflict := "diff --git a/late.go b/late.go\n--- a/late.go\n+++ b/late.go\n@@ -1,2 +1,3 @@\n+func p() {}\n"
			openOverlapPR(be, 672, "672aaa", conflict)
			openOverlapPR(be, 673, "673bbb", conflict)
			if ov := overlapRowByPair(t, be, 672, 673); ov.Status != PROverlapStatusDetected || ov.DeferCount != 1 {
				t.Fatalf("want one deferral with no runner, got status=%q defer_count=%d", ov.Status, ov.DeferCount)
			}
			be.pauseAgents(true)
			be.setClock(now.Add(prReconcileAssessDeferMax + 15*time.Minute))
			be.s.CheckPROverlaps(be.ctx)
			be.s.Wait()
			if tc.online {
				be.runnerOnline()
			}
			be.pauseAgents(false)
			be.s.CheckPROverlaps(be.ctx)
			be.s.Wait()
			if ov := overlapRowByPair(t, be, 672, 673); ov.Status != tc.want {
				t.Fatalf("status = %q, want %q (note %q)", ov.Status, tc.want, ov.OutcomeNote)
			}
		})
	}
}
