package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

// stage2OverlapSetup drives two PRs (parent/keep, child/close) to a dispatched
// Stage-2 apply job for action and returns the env, Stage-2 job ID, and decision.
func stage2OverlapSetup(t *testing.T, parent, child int, action string) (*bsEnv, int64, PROverlapDecision) {
	t.Helper()
	be := newOverlapEnv(t)
	be.runnerOnline()
	be.sharedLogins()
	diff := fmt.Sprintf("diff --git a/internal/x%d.go b/internal/x%d.go\n--- a/internal/x%d.go\n+++ b/internal/x%d.go\n@@ -1,2 +1,3 @@\n+func x() {}\n", parent, parent, parent, parent)
	setOverlapDiff(be, fmt.Sprintf("%daaa", parent), diff)
	setOverlapDiff(be, fmt.Sprintf("%dbbb", child), diff)
	setOverlapDiff(be, fmt.Sprintf("%dpushed", parent), diff)
	setOverlapDiff(be, fmt.Sprintf("%dpushed", child), diff)
	for _, p := range []ForgePR{
		{Number: parent, Title: "Parent", HeadRef: fmt.Sprintf("feat-%d", parent), HeadSHA: fmt.Sprintf("%daaa", parent)},
		{Number: child, Title: "Child", HeadRef: fmt.Sprintf("feat-%d", child), HeadSHA: fmt.Sprintf("%dbbb", child)},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 Stage-1 job, got %d", len(jobs))
	}
	dec := PROverlapDecision{Action: action, Summary: "reconcile", GoalAlignment: "g", ArchitecturePlan: "a"}
	if action == PROverlapActionStack {
		dec.ParentPRNumber, dec.ChildPRNumber = parent, child
	} else {
		dec.KeepPRNumber, dec.ClosePRNumber = parent, child
	}
	be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})
	jobs = overlapReconcileJobs(t, be)
	if len(jobs) != 2 {
		t.Fatalf("expected Stage-2 job, got %d", len(jobs))
	}
	return be, jobs[1], dec
}

// 5567.1: a Stage-2 run that held protected-file changes back (a held_patch with
// held_all=false, commits pushed) must leave the pair needs_person and merge
// held however the run ended: a salvaged timeout (state failed), unusable
// output, an answer that deviates from the plan, or a child pushed while still
// on the shared base. None of these may retry, fail, or reconcile the row.
func TestPROverlapStage2PartialHoldSurvivesEveryExit(t *testing.T) {
	const patch = "diff --git a/AGENTS.md b/AGENTS.md\n+rule\n"

	stage2 := stage2OverlapSetup
	pushedHeld := func(child int) map[string]any {
		sha := fmt.Sprintf("%dpushed", child)
		return map[string]any{"pushed": true, "commit": sha, "commits": []string{sha}, "held_all": false, "held_patch": patch}
	}
	with := func(m map[string]any, k string, v any) map[string]any { m[k] = v; return m }

	assertHeld := func(t *testing.T, be *bsEnv, hold int, wantStage string) {
		t.Helper()
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		var status, stage string
		var reqID int64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, stage, coalesce(request_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&status, &stage, &reqID); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusNeedsPerson || reqID == 0 {
			t.Fatalf("status=%q stage=%q req=%d, want needs_person with a request", status, stage, reqID)
		}
		if wantStage != "" && stage != wantStage {
			t.Fatalf("stage=%q, want %q", stage, wantStage)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(hold)); err != nil || why == "" {
			t.Fatalf("PR #%d lost its merge hold: why=%q err=%v", hold, why, err)
		}
	}

	for _, action := range []string{PROverlapActionStack, PROverlapActionConsolidate} {
		hold := 361 // the child (stack) or the kept PR (consolidate)
		if action == PROverlapActionConsolidate {
			hold = 360
		}
		runs := map[string]func(m map[string]any, dec PROverlapDecision) (string, map[string]any){
			"timed_out_salvage": func(m map[string]any, dec PROverlapDecision) (string, map[string]any) {
				return "failed", m
			},
			"malformed_output": func(m map[string]any, dec PROverlapDecision) (string, map[string]any) {
				return "done", with(m, "answer", "no json here")
			},
			"invalid_decision": func(m map[string]any, dec PROverlapDecision) (string, map[string]any) {
				dec.ParentPRNumber, dec.ChildPRNumber, dec.KeepPRNumber, dec.ClosePRNumber = 999, 998, 999, 998
				return "done", with(m, "structured", dec)
			},
			"escalated_after_push": func(m map[string]any, dec PROverlapDecision) (string, map[string]any) {
				dec.Action = PROverlapActionEscalate
				dec.NeedsHumanReason = "agent gave up"
				return "done", with(m, "structured", dec)
			},
			"deviating_action": func(m map[string]any, dec PROverlapDecision) (string, map[string]any) {
				dec.Action = PROverlapActionKeepSeparate
				return "done", with(m, "structured", dec)
			},
		}
		for name, run := range runs {
			t.Run(action+"/"+name, func(t *testing.T) {
				be, job, dec := stage2(t, 360, 361, action)
				state, res := run(pushedHeld(361), dec)
				be.endRound(job, state, "timed out", res)
				assertHeld(t, be, hold, "")
				if n := len(overlapReconcileJobs(t, be)); n != 2 {
					t.Fatalf("a held run was retried: %d reconcile jobs", n)
				}
			})
		}
	}

	// The child was pushed while still on the shared base and the retarget
	// fails: it parks in held_retarget (not retarget, whose retry would
	// reconcile the row and release the hold), and later sweeps keep the hold.
	for _, name := range []string{"timed_out_salvage", "malformed_output"} {
		t.Run("stack/unstacked_push/"+name, func(t *testing.T) {
			be, job, _ := stage2(t, 362, 363, PROverlapActionStack)
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'main' WHERE id = ?`, be.pr(363).ID); err != nil {
				t.Fatal(err)
			}
			be.sg.baseErr = errors.New("forge down")
			state, res := "failed", pushedHeld(363)
			if name == "malformed_output" {
				state, res = "done", with(pushedHeld(363), "answer", "no json here")
			}
			be.endRound(job, state, "timed out", res)
			assertHeld(t, be, 363, "")

			be.sg.baseErr = nil
			be.setClock(be.clockNow().Add(prReconcileRetryDelay + time.Minute))
			be.s.CheckPROverlaps(be.ctx)
			be.s.Wait()
			assertHeld(t, be, 363, "")
		})
	}
}

// 5572.1: When the sibling PR merges or closes while a Stage-2 stack or
// consolidate job is finishing (or racing with stale cleanup), a partial
// protected-file hold on the still-open target PR must NEVER be dropped to
// resolved — it must stay held in StageApply/needs_person with an escalation
// request (and never attempt a doomed retarget onto an ended parent).
func TestPROverlapStage2PartialHoldSurvivesSiblingEnd(t *testing.T) {
	const patch = "diff --git a/AGENTS.md b/AGENTS.md\n+rule\n"

	for _, tc := range []struct {
		name       string
		action     string
		parentNum  int
		childNum   int
		endNum     int
		endState   string
		holdNum    int
		raceStale  bool
		cleanAbort bool
	}{
		{
			name:      "stack/parent_merged_before_finish",
			action:    PROverlapActionStack,
			parentNum: 370, childNum: 371, endNum: 370, endState: "merged", holdNum: 371,
		},
		{
			name:      "consolidate/close_pr_closed_before_finish",
			action:    PROverlapActionConsolidate,
			parentNum: 372, childNum: 373, endNum: 373, endState: "closed", holdNum: 372,
		},
		{
			name:      "stack/stale_cleanup_races_running_job_with_held_patch",
			action:    PROverlapActionStack,
			parentNum: 374, childNum: 375, endNum: 374, endState: "merged", holdNum: 375,
			raceStale: true,
		},
		{
			name:      "consolidate/stale_cleanup_races_running_job_with_held_patch",
			action:    PROverlapActionConsolidate,
			parentNum: 376, childNum: 377, endNum: 377, endState: "closed", holdNum: 376,
			raceStale: true,
		},
		{
			name:      "stack/stale_cleanup_running_job_clean_cancel_releases_hold",
			action:    PROverlapActionStack,
			parentNum: 378, childNum: 379, endNum: 378, endState: "merged", holdNum: 379,
			raceStale: true, cleanAbort: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be, job, dec := stage2OverlapSetup(t, tc.parentNum, tc.childNum, tc.action)

			// For stack, move child back to main as afterStackMerge would when parent merges,
			// confirming holdStage2ProtectedLocked does not try to retarget onto the ended parent.
			if tc.action == PROverlapActionStack {
				if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'main' WHERE id = ?`, be.pr(tc.childNum).ID); err != nil {
					t.Fatal(err)
				}
			}

			if tc.raceStale {
				if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, job); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET state = ? WHERE id = ?`, tc.endState, be.pr(tc.endNum).ID); err != nil {
				t.Fatal(err)
			}

			if tc.raceStale {
				be.s.resolveStaleOverlapsForPR(be.ctx, be.pr(tc.endNum))
				be.s.resolveStaleOverlapsSweep(be.ctx)
				be.s.Wait()

				// Running Stage-2 job must NOT have its runner_job_id wiped; it gets
				// cooperative cancellation while keeping targetPR merge-held until
				// handleReconcileJobFinished inspects its final result.
				var st string
				var jid int64
				var cancelReq int
				if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, coalesce(runner_job_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&st, &jid); err != nil {
					t.Fatal(err)
				}
				if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT cancel_requested FROM runner_jobs WHERE id = ?`, job).Scan(&cancelReq); err != nil {
					t.Fatal(err)
				}
				if st != PROverlapStatusApplying || jid != job || cancelReq != 1 {
					t.Fatalf("during in-flight race: status=%q job=%d cancel_requested=%d, want applying/%d/1", st, jid, cancelReq, job)
				}
				if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(tc.holdNum)); err != nil || why == "" {
					t.Fatalf("target PR #%d lost merge hold while Stage-2 job was still running: why=%q err=%v", tc.holdNum, why, err)
				}
			}

			if tc.cleanAbort {
				be.endRound(job, "cancelled", "cancelled", map[string]any{"pushed": false})
				var st string
				if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM pr_overlaps LIMIT 1`).Scan(&st); err != nil {
					t.Fatal(err)
				}
				if st != PROverlapStatusResolved {
					t.Fatalf("clean cancel without push/hold: status=%q, want resolved", st)
				}
				if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(tc.holdNum)); err != nil || why != "" {
					t.Fatalf("clean cancel left stale merge hold: why=%q err=%v", why, err)
				}
				return
			}

			baseTriesBefore := be.sg.baseTries
			sha := fmt.Sprintf("%dpushed", tc.holdNum)
			be.endRound(job, "done", "", map[string]any{
				"structured": dec,
				"pushed":     true,
				"commit":     sha,
				"commits":    []string{sha},
				"held_all":   false,
				"held_patch": patch,
			})

			be.s.CheckPROverlaps(be.ctx)
			be.s.Wait()

			var status, stage string
			var reqID int64
			if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, stage, coalesce(request_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&status, &stage, &reqID); err != nil {
				t.Fatal(err)
			}
			if status != PROverlapStatusNeedsPerson || stage != proverlap.StageApply || reqID == 0 {
				t.Fatalf("5572.1: status=%q stage=%q req=%d, want needs_person/apply with request", status, stage, reqID)
			}
			if tc.action == PROverlapActionStack && be.sg.baseTries != baseTriesBefore {
				t.Fatalf("5572.1: attempted EditPRBase (%d -> %d) onto already-merged parent #%d", baseTriesBefore, be.sg.baseTries, tc.endNum)
			}
			if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(tc.holdNum)); err != nil || why == "" {
				t.Fatalf("5572.1: still-open target PR #%d lost its merge hold: why=%q err=%v", tc.holdNum, why, err)
			}
		})
	}
}

// 5572.2: Stage-2 ActionConsolidate pushes closePR's merged commits onto keepPR
// on the shared base branch. On ANY failure exit after pushing (SupersedePullRequest
// failing, timed-out salvage push after webhook head update, malformed/invalid/
// deviating output, or sibling ending), the row must escalate to needs_person in
// StageApply with the pushed SHA recorded and keep BOTH keepPR and (while open)
// closePR merge-held — never failing open or resetting to detected.
func TestPROverlapStage2ConsolidatePushHoldsOnEveryFailureExit(t *testing.T) {
	pushed := func(keepNum int) map[string]any {
		sha := fmt.Sprintf("%dpushed", keepNum)
		return map[string]any{"pushed": true, "commit": sha, "commits": []string{sha}}
	}
	with := func(m map[string]any, k string, v any) map[string]any { m[k] = v; return m }

	for _, tc := range []struct {
		name      string
		keepNum   int
		closeNum  int
		setup     func(t *testing.T, be *bsEnv, keepNum, closeNum int)
		complete  func(dec PROverlapDecision, keepNum int) (string, map[string]any)
		closeOpen bool
	}{
		{
			name: "supersede_failure", keepNum: 380, closeNum: 381, closeOpen: true,
			setup: func(t *testing.T, be *bsEnv, _, closeNum int) {
				// Simulate SupersedePullRequest failing at commit time after keepPR pushed.
				if _, err := be.s.db.W.ExecContext(be.ctx, fmt.Sprintf(`CREATE TEMP TRIGGER fail_supersede_%d
					BEFORE UPDATE ON pull_requests WHEN NEW.id = %d AND NEW.superseded_at IS NOT NULL
					BEGIN SELECT RAISE(ABORT, 'simulated supersede failure'); END`, closeNum, be.pr(closeNum).ID)); err != nil {
					t.Fatal(err)
				}
			},
			complete: func(dec PROverlapDecision, keepNum int) (string, map[string]any) {
				return "done", with(pushed(keepNum), "structured", dec)
			},
		},
		{
			name: "timed_out_salvage_with_webhook_head_update", keepNum: 382, closeNum: 383, closeOpen: true,
			setup: func(t *testing.T, be *bsEnv, keepNum, _ int) {
				if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET head_sha = ? WHERE id = ?`, fmt.Sprintf("%dpushed", keepNum), be.pr(keepNum).ID); err != nil {
					t.Fatal(err)
				}
			},
			complete: func(_ PROverlapDecision, keepNum int) (string, map[string]any) {
				return "failed", pushed(keepNum)
			},
		},
		{
			name: "malformed_output", keepNum: 384, closeNum: 385, closeOpen: true,
			complete: func(_ PROverlapDecision, keepNum int) (string, map[string]any) {
				return "done", with(pushed(keepNum), "answer", "not json")
			},
		},
		{
			name: "invalid_decision", keepNum: 386, closeNum: 387, closeOpen: true,
			complete: func(dec PROverlapDecision, keepNum int) (string, map[string]any) {
				dec.KeepPRNumber, dec.ClosePRNumber = 999, 998
				return "done", with(pushed(keepNum), "structured", dec)
			},
		},
		{
			name: "deviating_action", keepNum: 388, closeNum: 389, closeOpen: true,
			complete: func(dec PROverlapDecision, keepNum int) (string, map[string]any) {
				dec.Action = PROverlapActionKeepSeparate
				return "done", with(pushed(keepNum), "structured", dec)
			},
		},
		{
			name: "close_pr_ended_before_finish", keepNum: 390, closeNum: 391, closeOpen: false,
			setup: func(t *testing.T, be *bsEnv, _, closeNum int) {
				if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET state = 'closed' WHERE id = ?`, be.pr(closeNum).ID); err != nil {
					t.Fatal(err)
				}
			},
			complete: func(dec PROverlapDecision, keepNum int) (string, map[string]any) {
				return "done", with(pushed(keepNum), "structured", dec)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be, job, dec := stage2OverlapSetup(t, tc.keepNum, tc.closeNum, PROverlapActionConsolidate)
			if in := be.jobInput(job); in.KeepOnTimeout {
				t.Fatalf("Stage-2 consolidation job must set KeepOnTimeout=false")
			}
			wantSHA := fmt.Sprintf("%dpushed", tc.keepNum)
			// Reflect the pushed commit on the fake forge just as a real push does.
			be.sg.mu.Lock()
			if fp := be.sg.prs[mk(be.f, "me/app", tc.keepNum)]; fp != nil {
				fp.HeadSHA = wantSHA
			}
			be.sg.mu.Unlock()
			if tc.setup != nil {
				tc.setup(t, be, tc.keepNum, tc.closeNum)
			}
			state, res := tc.complete(dec, tc.keepNum)
			be.endRound(job, state, "timed out", res)

			// Verify pushed SHA was immediately recorded on pr_overlaps before any sweep.
			var lowSHA, highSHA string
			if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT low_head_sha, high_head_sha FROM pr_overlaps LIMIT 1`).Scan(&lowSHA, &highSHA); err != nil {
				t.Fatal(err)
			}
			if lowSHA != wantSHA && highSHA != wantSHA {
				t.Fatalf("5572.2: pushed SHA %q was not recorded immediately on overlap row (%q/%q)", wantSHA, lowSHA, highSHA)
			}

			// Periodic sweep must keep the hold and not reset to detected or re-enqueue.
			be.s.CheckPROverlaps(be.ctx)
			be.s.Wait()

			var status, stage string
			var reqID int64
			if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, stage, low_head_sha, high_head_sha, coalesce(request_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&status, &stage, &lowSHA, &highSHA, &reqID); err != nil {
				t.Fatal(err)
			}
			if status != PROverlapStatusNeedsPerson || stage != proverlap.StageApply || reqID == 0 {
				t.Fatalf("5572.2: status=%q stage=%q req=%d, want needs_person/apply with request", status, stage, reqID)
			}
			if lowSHA != wantSHA && highSHA != wantSHA {
				t.Fatalf("5572.2: pushed SHA %q lost after sweep (%q/%q)", wantSHA, lowSHA, highSHA)
			}
			if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(tc.keepNum)); err != nil || why == "" {
				t.Fatalf("5572.2: keepPR #%d lost its merge hold: why=%q err=%v", tc.keepNum, why, err)
			}
			if tc.closeOpen {
				if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(tc.closeNum)); err != nil || why == "" {
					t.Fatalf("5572.2: closePR #%d lost its merge hold: why=%q err=%v", tc.closeNum, why, err)
				}
			}
			if n := len(overlapReconcileJobs(t, be)); n != 2 {
				t.Fatalf("5572.2: unfinished consolidation push re-triggered reconciliation (%d jobs)", n)
			}
		})
	}
}

// c11163: Enabling NoPROverlapReconcile while a Stage-2 job is in flight must
// stop new automated forge mutations while preserving post-push safety holds
// (unstacked stack pushes, held protected-file changes, and consolidation pushes)
// both in handleReconcileJobFinished AND in mergeOverlapHold. Unpushed Stage-2
// jobs still resolve cleanly when opted out.
func TestPROverlapProjectOptOutPreservesPostPushHolds(t *testing.T) {
	const patch = "diff --git a/AGENTS.md b/AGENTS.md\n+rule\n"

	t.Run("stack/unstacked_push_optout_keeps_hold_without_forge_calls", func(t *testing.T) {
		be, job, dec := stage2OverlapSetup(t, 400, 401, PROverlapActionStack)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'main' WHERE id = ?`, be.pr(401).ID); err != nil {
			t.Fatal(err)
		}
		be.setPROverlapReconcile(false)
		baseTriesBefore := be.sg.baseTries

		be.endRound(job, "done", "", map[string]any{
			"structured": dec,
			"pushed":     true,
			"commit":     "401pushed",
			"commits":    []string{"401pushed"},
		})

		if be.sg.baseTries != baseTriesBefore {
			t.Fatalf("c11163: EditPRBase called (%d -> %d) despite NoPROverlapReconcile=true", baseTriesBefore, be.sg.baseTries)
		}
		var status, stage string
		var reqID int64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, stage, coalesce(request_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&status, &stage, &reqID); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusNeedsPerson || stage != proverlap.StageRetarget || reqID == 0 {
			t.Fatalf("c11163: status=%q stage=%q req=%d, want needs_person/retarget with request", status, stage, reqID)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(401)); err != nil || why == "" {
			t.Fatalf("c11163: unstacked child #401 lost merge hold when NoPROverlapReconcile=true: why=%q err=%v", why, err)
		}
	})

	t.Run("stack/held_protected_optout_keeps_hold_without_forge_calls", func(t *testing.T) {
		be, job, dec := stage2OverlapSetup(t, 402, 403, PROverlapActionStack)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'main' WHERE id = ?`, be.pr(403).ID); err != nil {
			t.Fatal(err)
		}
		be.setPROverlapReconcile(false)
		baseTriesBefore := be.sg.baseTries

		be.endRound(job, "done", "", map[string]any{
			"structured": dec,
			"pushed":     true,
			"commit":     "403pushed",
			"commits":    []string{"403pushed"},
			"held_all":   false,
			"held_patch": patch,
		})

		if be.sg.baseTries != baseTriesBefore {
			t.Fatalf("c11163: EditPRBase called (%d -> %d) despite NoPROverlapReconcile=true", baseTriesBefore, be.sg.baseTries)
		}
		var status, stage string
		var reqID int64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, stage, coalesce(request_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&status, &stage, &reqID); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusNeedsPerson || stage != proverlap.StageHeldRetarget || reqID == 0 {
			t.Fatalf("c11163: status=%q stage=%q req=%d, want needs_person/retarget_held with request", status, stage, reqID)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(403)); err != nil || why == "" {
			t.Fatalf("c11163: held child #403 lost merge hold when NoPROverlapReconcile=true: why=%q err=%v", why, err)
		}
	})

	t.Run("consolidate/push_optout_keeps_both_holds_without_superseding", func(t *testing.T) {
		be, job, dec := stage2OverlapSetup(t, 404, 405, PROverlapActionConsolidate)
		be.setPROverlapReconcile(false)

		be.endRound(job, "done", "", map[string]any{
			"structured": dec,
			"pushed":     true,
			"commit":     "404pushed",
			"commits":    []string{"404pushed"},
		})

		if be.pr(405).SupersededAt != nil {
			t.Fatalf("c11163: closePR #405 was superseded despite NoPROverlapReconcile=true")
		}
		var status, stage string
		var reqID int64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, stage, coalesce(request_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&status, &stage, &reqID); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusNeedsPerson || stage != proverlap.StageApply || reqID == 0 {
			t.Fatalf("c11163: status=%q stage=%q req=%d, want needs_person/apply with request", status, stage, reqID)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(404)); err != nil || why == "" {
			t.Fatalf("c11163: keepPR #404 lost merge hold when NoPROverlapReconcile=true: why=%q err=%v", why, err)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(405)); err != nil || why == "" {
			t.Fatalf("c11163: closePR #405 lost merge hold when NoPROverlapReconcile=true: why=%q err=%v", why, err)
		}
	})

	t.Run("unpushed_stage2_optout_resolves_cleanly", func(t *testing.T) {
		be, job, dec := stage2OverlapSetup(t, 406, 407, PROverlapActionConsolidate)
		be.setPROverlapReconcile(false)

		be.endRound(job, "done", "", map[string]any{
			"structured": dec,
			"pushed":     false,
		})

		var status string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM pr_overlaps LIMIT 1`).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusResolved {
			t.Fatalf("unpushed Stage-2 opt-out: status=%q, want resolved", status)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(406)); err != nil || why != "" {
			t.Fatalf("unpushed Stage-2 opt-out left hold on #406: why=%q err=%v", why, err)
		}
	})
}

// 5575.1: A transient DB read error on pull_requests or project_repos during
// Stage-2 completion must NOT resolve the overlap or clear runner_job_id; the
// target PR keeps its merge hold and CheckPROverlaps recovers the finished job
// once the read succeeds.
func TestPROverlapStage2CompletionReadFaultPreservesHoldAndRecovers(t *testing.T) {
	const patch = "diff --git a/AGENTS.md b/AGENTS.md\n+rule\n"

	for _, tc := range []struct {
		name       string
		parentNum  int
		childNum   int
		action     string
		holdNum    int
		breakTbl   string
		result     func(dec PROverlapDecision) map[string]any
		wantStatus string
	}{
		{
			name:      "stack/held_all_pull_requests_fault",
			parentNum: 410, childNum: 411, action: PROverlapActionStack, holdNum: 411, breakTbl: "pull_requests",
			result: func(dec PROverlapDecision) map[string]any {
				return map[string]any{"structured": dec, "pushed": false, "held_all": true, "held_patch": patch}
			},
			wantStatus: PROverlapStatusNeedsPerson,
		},
		{
			name:      "stack/pushed_held_patch_pull_requests_fault",
			parentNum: 412, childNum: 413, action: PROverlapActionStack, holdNum: 413, breakTbl: "pull_requests",
			result: func(dec PROverlapDecision) map[string]any {
				return map[string]any{"structured": dec, "pushed": true, "commit": "413pushed", "commits": []string{"413pushed"}, "held_all": false, "held_patch": patch}
			},
			wantStatus: PROverlapStatusNeedsPerson,
		},
		{
			name:      "consolidate/pushed_pull_requests_fault",
			parentNum: 414, childNum: 415, action: PROverlapActionConsolidate, holdNum: 414, breakTbl: "pull_requests",
			result: func(dec PROverlapDecision) map[string]any {
				// Supersede will fail or be incomplete — use malformed output so post-push hold stays needs_person.
				return map[string]any{"answer": "no json", "pushed": true, "commit": "414pushed", "commits": []string{"414pushed"}}
			},
			wantStatus: PROverlapStatusNeedsPerson,
		},
		{
			name:      "stack/held_patch_project_repos_fault",
			parentNum: 416, childNum: 417, action: PROverlapActionStack, holdNum: 417, breakTbl: "project_repos",
			result: func(dec PROverlapDecision) map[string]any {
				return map[string]any{"structured": dec, "pushed": true, "commit": "417pushed", "commits": []string{"417pushed"}, "held_all": false, "held_patch": patch}
			},
			wantStatus: PROverlapStatusNeedsPerson,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be, job, dec := stage2OverlapSetup(t, tc.parentNum, tc.childNum, tc.action)
			raw, err := json.Marshal(tc.result(dec))
			if err != nil {
				t.Fatal(err)
			}
			// Mark the runner job done in SQLite without firing the completion
			// event yet, then invoke handleReconcileJobFinished while the table
			// is broken to simulate a transient read fault on completion.
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'done', result = ?, finished_at = ? WHERE id = ?`,
				string(raw), be.clockNow().UnixMilli(), job); err != nil {
				t.Fatal(err)
			}
			restore := be.breakTable(tc.breakTbl)
			be.s.handleReconcileJobFinished(be.ctx, job)
			restore()

			var status string
			var jobID int64
			if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, coalesce(runner_job_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&status, &jobID); err != nil {
				t.Fatal(err)
			}
			if status != PROverlapStatusApplying || jobID != job {
				t.Fatalf("5575.1: read fault on %s mutated overlap to status=%q job=%d, want applying with job=%d", tc.breakTbl, status, jobID, job)
			}
			if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(tc.holdNum)); err != nil || why == "" {
				t.Fatalf("5575.1: PR #%d lost merge hold after transient %s read fault: why=%q err=%v", tc.holdNum, tc.breakTbl, why, err)
			}

			// Next periodic sweep recovers the finished job cleanly now that the DB is readable.
			be.s.CheckPROverlaps(be.ctx)
			be.s.Wait()
			var reqID int64
			if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, coalesce(runner_job_id, 0), coalesce(request_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&status, &jobID, &reqID); err != nil {
				t.Fatal(err)
			}
			if status != tc.wantStatus || jobID != 0 || reqID == 0 {
				t.Fatalf("5575.1: after recovery status=%q job=%d req=%d, want %q with job=0 and request", status, jobID, reqID, tc.wantStatus)
			}
			if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(tc.holdNum)); err != nil || why == "" {
				t.Fatalf("5575.1: PR #%d lost merge hold after recovery: why=%q err=%v", tc.holdNum, why, err)
			}
		})
	}
}

// 5575.2: Stale cleanup and non-overlapping cleanup must treat transient
// pull_requests read errors (and cancelled contexts) as aborted reads, never as
// ended/deleted PRs that drop Stage-2 holds or cancel running jobs.
func TestPROverlapStaleCleanupReadFaultPreservesHoldsAndJobs(t *testing.T) {
	t.Run("held_retarget_needs_person", func(t *testing.T) {
		be := newOverlapEnv(t)
		ovID, reqID := heldRetargetNeedsPerson(t, be, 420, 421)
		childPR := be.pr(421)

		restore := be.breakTable("pull_requests")
		be.s.resolveStaleOverlapsForPR(be.ctx, childPR)
		restore()

		var status, stage string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, stage FROM pr_overlaps WHERE id = ?`, ovID).Scan(&status, &stage); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusNeedsPerson || stage != proverlap.StageHeldRetarget {
			t.Fatalf("5575.2: transient read error dropped StageHeldRetarget hold: status=%q stage=%q", status, stage)
		}
		var reqState string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM requests WHERE id = ?`, reqID).Scan(&reqState); err != nil {
			t.Fatal(err)
		}
		if reqState != RequestOpen {
			t.Fatalf("5575.2: escalation request #%d closed on transient read error: state=%q", reqID, reqState)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(421)); err != nil || why == "" {
			t.Fatalf("5575.2: child #421 lost merge hold after transient read error: why=%q err=%v", why, err)
		}
	})

	t.Run("stage_apply_needs_person", func(t *testing.T) {
		const patch = "diff --git a/AGENTS.md b/AGENTS.md\n+rule\n"
		be, job, dec := stage2OverlapSetup(t, 422, 423, PROverlapActionStack)
		be.endRound(job, "done", "", map[string]any{
			"structured": dec, "pushed": true, "commit": "423pushed", "commits": []string{"423pushed"},
			"held_all": false, "held_patch": patch,
		})
		childPR := be.pr(423)

		restore := be.breakTable("pull_requests")
		be.s.resolveStaleOverlapsForPR(be.ctx, childPR)
		restore()

		var status, stage string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, stage FROM pr_overlaps LIMIT 1`).Scan(&status, &stage); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusNeedsPerson || stage != proverlap.StageApply {
			t.Fatalf("5575.2: transient read error dropped StageApply/NeedsPerson hold: status=%q stage=%q", status, stage)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(423)); err != nil || why == "" {
			t.Fatalf("5575.2: child #423 lost merge hold after transient read error: why=%q err=%v", why, err)
		}
	})

	t.Run("stage_apply_active_job", func(t *testing.T) {
		be, job, _ := stage2OverlapSetup(t, 424, 425, PROverlapActionStack)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, job); err != nil {
			t.Fatal(err)
		}
		childPR := be.pr(425)

		restore := be.breakTable("pull_requests")
		be.s.resolveStaleOverlapsForPR(be.ctx, childPR)
		restore()

		var status, jState string
		var jobID int64
		var cancelReq int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, coalesce(runner_job_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&status, &jobID); err != nil {
			t.Fatal(err)
		}
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state, cancel_requested FROM runner_jobs WHERE id = ?`, job).Scan(&jState, &cancelReq); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusApplying || jobID != job || jState != "running" || cancelReq != 0 {
			t.Fatalf("5575.2: transient read error corrupted active Stage-2 job: status=%q job=%d jState=%q cancel=%d", status, jobID, jState, cancelReq)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(425)); err != nil || why == "" {
			t.Fatalf("5575.2: child #425 lost merge hold after transient read error: why=%q err=%v", why, err)
		}
	})

	t.Run("non_overlapping_cleanup_canceled_context", func(t *testing.T) {
		be, job, _ := stage2OverlapSetup(t, 426, 427, PROverlapActionConsolidate)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, job); err != nil {
			t.Fatal(err)
		}
		lowID, highID := be.pr(426).ID, be.pr(427).ID
		if highID < lowID {
			lowID, highID = highID, lowID
		}
		canceled, cancel := context.WithCancel(be.ctx)
		cancel()
		be.s.resolveOverlapPairIfNoLongerOverlapping(canceled, lowID, highID, "no overlap")

		var status, jState string
		var jobID int64
		var cancelReq int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, coalesce(runner_job_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&status, &jobID); err != nil {
			t.Fatal(err)
		}
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state, cancel_requested FROM runner_jobs WHERE id = ?`, job).Scan(&jState, &cancelReq); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusApplying || jobID != job || jState != "running" || cancelReq != 0 {
			t.Fatalf("5575.2: canceled context corrupted active Stage-2 job: status=%q job=%d jState=%q cancel=%d", status, jobID, jState, cancelReq)
		}
	})
}

// 5575.3: A clean pre-push Stage-2 ActionEscalate (pushed=false, no held
// protected-file edits) is NOT a post-push hold: enabling NoPROverlapReconcile
// must release its merge hold and suppress re-filing escalation requests.
func TestPROverlapProjectOptOutReleasesCleanStage2Escalate(t *testing.T) {
	t.Run("clean_stage2_escalate_released_on_optout", func(t *testing.T) {
		be, job, _ := stage2OverlapSetup(t, 430, 431, PROverlapActionStack)
		be.endRound(job, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionEscalate, NeedsHumanReason: "incompatible architectures",
				GoalAlignment: "conflict", ArchitecturePlan: "needs person", Summary: "cannot merge cleanly",
			},
			"pushed": false,
		})

		var ovID int64
		var status, stage, action string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id, status, stage, action FROM pr_overlaps LIMIT 1`).Scan(&ovID, &status, &stage, &action); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusNeedsPerson || stage != proverlap.StageApply || action != PROverlapActionEscalate {
			t.Fatalf("setup: status=%q stage=%q action=%q, want needs_person/apply/escalate", status, stage, action)
		}
		// While opted in, both PRs are held.
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(430)); err != nil || why == "" {
			t.Fatalf("expected parent #430 held before opt-out: why=%q err=%v", why, err)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(431)); err != nil || why == "" {
			t.Fatalf("expected child #431 held before opt-out: why=%q err=%v", why, err)
		}

		// Opt out and clear request_id to simulate a missing/auto-closed request.
		be.setPROverlapReconcile(false)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET request_id = NULL, next_retry_at = NULL WHERE id = ?`, ovID); err != nil {
			t.Fatal(err)
		}

		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(430)); err != nil || why != "" {
			t.Fatalf("5575.3: parent #430 still held after NoPROverlapReconcile=true on clean Stage-2 escalate: why=%q err=%v", why, err)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(431)); err != nil || why != "" {
			t.Fatalf("5575.3: child #431 still held after NoPROverlapReconcile=true on clean Stage-2 escalate: why=%q err=%v", why, err)
		}

		be.s.ensureOverlapEscalationRequest(be.ctx, ovID)
		var reqID int64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT coalesce(request_id, 0) FROM pr_overlaps WHERE id = ?`, ovID).Scan(&reqID); err != nil {
			t.Fatal(err)
		}
		if reqID != 0 {
			t.Fatalf("5575.3: ensureOverlapEscalationRequest filed request #%d despite NoPROverlapReconcile=true on clean Stage-2 escalate", reqID)
		}
	})

	t.Run("unpushed_stage2_consolidate_supersede_refusal_fails_not_postpush_hold", func(t *testing.T) {
		be, job, dec := stage2OverlapSetup(t, 432, 433, PROverlapActionConsolidate)
		// Simulate closePR becoming person-authored before Stage 2 finishes, while Stage 2 pushed nothing.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET author = 'human-dev', agent = '' WHERE id = ?`, be.pr(433).ID); err != nil {
			t.Fatal(err)
		}
		be.endRound(job, "done", "", map[string]any{
			"structured": dec,
			"pushed":     false,
		})
		var status string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM pr_overlaps LIMIT 1`).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusFailed {
			t.Fatalf("5575.3: unpushed Stage-2 consolidation with supersede refusal got status=%q, want failed (not a phantom post-push hold)", status)
		}
	})
}
