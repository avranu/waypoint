package core

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// 5567.1: a Stage-2 run that held protected-file changes back (a held_patch with
// held_all=false, commits pushed) must leave the pair needs_person and merge
// held however the run ended: a salvaged timeout (state failed), unusable
// output, an answer that deviates from the plan, or a child pushed while still
// on the shared base. None of these may retry, fail, or reconcile the row.
func TestPROverlapStage2PartialHoldSurvivesEveryExit(t *testing.T) {
	const patch = "diff --git a/AGENTS.md b/AGENTS.md\n+rule\n"

	// stage2 drives two PRs to a dispatched Stage-2 job for the action and
	// returns the env, the job, the decision and the two PR numbers.
	stage2 := func(t *testing.T, parent, child int, action string) (*bsEnv, int64, PROverlapDecision) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		be.sharedLogins()
		diff := fmt.Sprintf("diff --git a/internal/x%d.go b/internal/x%d.go\n--- a/internal/x%d.go\n+++ b/internal/x%d.go\n@@ -1,2 +1,3 @@\n+func x() {}\n", parent, parent, parent, parent)
		setOverlapDiff(be, fmt.Sprintf("%daaa", parent), diff)
		setOverlapDiff(be, fmt.Sprintf("%dbbb", child), diff)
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
