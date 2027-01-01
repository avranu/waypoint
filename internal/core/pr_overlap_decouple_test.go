package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

// WP-2735: While PR overlap reconciliation is in Stage-1 assessment
// (detected/queued/running, strictly read-only), own-PR CI babysitting and
// held-edit pushes must NOT be blocked or withdrawn, while merge readiness
// remains gated until the overlap resolves.
func TestPROverlapAssessDoesNotBlockOrWithdrawCIBabysit(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := `diff --git a/internal/core/decouple_ci.go b/internal/core/decouple_ci.go
--- a/internal/core/decouple_ci.go
+++ b/internal/core/decouple_ci.go
@@ -1,3 +1,5 @@ package core
+var decoupleCI = 1
`
	setOverlapDiff(be, "901aaa", diff)
	setOverlapDiff(be, "902bbb", diff)

	for _, p := range []ForgePR{
		{Number: 901, Title: "PR 901", HeadRef: "feat-901", HeadSHA: "901aaa"},
		{Number: 902, Title: "PR 902", HeadRef: "feat-902", HeadSHA: "902bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}

	pr901 := be.pr(901)
	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, pr901.ID)
	if err != nil || len(ovs) != 1 || ovs[0].Status != PROverlapStatusQueued || ovs[0].Stage != proverlap.StageAssess || ovs[0].RunnerJobID == 0 {
		t.Fatalf("expected 1 queued Stage-1 assessment overlap, got %+v err=%v", ovs, err)
	}
	assessJobID := ovs[0].RunnerJobID

	// 1. Failing CI check while Stage-1 assessment is queued -> babysitter must
	// NOT defer to Stage-1 overlap: first step runs the flake rerun, and once
	// the rerun settles still failing, the next step dispatches a babysit round.
	be.drain()
	be.start(pr901)
	be.sg.setChecks(pr901.HeadSHA, CommitCheck{Name: "ci / backend", State: CheckFailed})
	be.poll()
	be.s.babysitStep(be.ctx, pr901.ID, true)
	be.s.Wait()
	bFlake, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr901.ID)
	if err != nil || bFlake == nil {
		t.Fatalf("latestBabysit after flake check: b=%v err=%v", bFlake, err)
	}
	if isPROverlapWait(bFlake.Wait) {
		t.Fatalf("first CI failure must not defer to Stage-1 overlap assessment, got %q", bFlake.Wait)
	}
	be.setClock(be.clockNow().Add(faultRerunSettle))
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ? WHERE last_seen_at IS NOT NULL`, be.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr901.ID, true)
	be.s.Wait()

	bNow, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr901.ID)
	if err != nil || bNow == nil {
		t.Fatalf("latestBabysit: b=%v err=%v", bNow, err)
	}
	if bNow.JobID == 0 {
		t.Fatalf("expected babysit round to dispatch for failing CI during queued Stage-1 assess, got JobID=0 state=%q wait=%q", bNow.State, bNow.Wait)
	}
	if isPROverlapWait(bNow.Wait) {
		t.Fatalf("babysit wait must not defer to Stage-1 overlap assessment, got %q", bNow.Wait)
	}
	roundJobID := bNow.JobID

	// 2. Subsequent babysitStep while Stage-1 assessment is queued AND while
	// Stage-1 assessment is running must NOT withdraw the queued babysit round.
	be.s.babysitStep(be.ctx, pr901.ID, false)
	be.s.Wait()
	bAfterQueued, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr901.ID)
	if err != nil || bAfterQueued == nil || bAfterQueued.JobID != roundJobID {
		t.Fatalf("queued babysit round %d was withdrawn during queued Stage-1 assess: %+v err=%v", roundJobID, bAfterQueued, err)
	}

	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, assessJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET status = ? WHERE id = ?`, PROverlapStatusRunning, ovs[0].ID); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr901.ID, false)
	be.s.Wait()
	bAfterRunning, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr901.ID)
	if err != nil || bAfterRunning == nil || bAfterRunning.JobID != roundJobID {
		t.Fatalf("queued babysit round %d was withdrawn during running Stage-1 assess: %+v err=%v", roundJobID, bAfterRunning, err)
	}

	// 3. Stage-1 assessment must also NOT block applyHeld (5831.9).
	be.endRound(roundJobID, "done", "", map[string]any{"pushed": false})
	bHeld, err := be.s.activeBabysit(be.ctx, be.s.db.R, pr901.ID)
	if err != nil || bHeld == nil {
		t.Fatalf("activeBabysit: b=%v err=%v", bHeld, err)
	}
	heldRound := BabysitRound{
		N:   bHeld.Round + 1,
		SHA: pr901.HeadSHA,
		Held: &HeldEdit{
			State: heldVerified,
			Files: []string{"AGENTS.md"},
			Patch: "diff --git a/AGENTS.md b/AGENTS.md\n+rule\n",
		},
	}
	bHeld.Rounds = append(bHeld.Rounds, heldRound)
	be.s.applyHeld(be.ctx, bHeld, pr901, &bHeld.Rounds[len(bHeld.Rounds)-1], false)
	gotHeld := bHeld.Rounds[len(bHeld.Rounds)-1].Held
	if gotHeld.State != heldApplying || gotHeld.Job == 0 {
		t.Fatalf("5831.9: expected applyHeld to enqueue during Stage-1 assess, got state=%q job=%d wait=%q", gotHeld.State, gotHeld.Job, bHeld.Wait)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'done' WHERE id = ?`, gotHeld.Job); err != nil {
		t.Fatal(err)
	}

	// 4. Merge readiness MUST remain strictly gated while Stage-1 overlap
	// assessment is active, even after CI turns green.
	be.sg.setChecks(pr901.HeadSHA, CommitCheck{Name: "ci / backend", State: CheckSuccess})
	be.poll()
	rd, err := be.s.readinessFor(be.ctx, be.pr(901), true)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !strings.Contains(strings.Join(rd.Reasons, "; "), "PR overlap reconciliation") {
		t.Fatalf("expected merge readiness to stay gated by Stage-1 overlap assessment, got ready=%v reasons=%v", rd.Ready, rd.Reasons)
	}
}

// WP-2735: While PR overlap assessment is queued/running, open audit findings
// on the PR must still trigger normal babysit rounds whose prompt addresses
// those findings (5831.13), while merge readiness remains gated.
func TestPROverlapAssessDoesNotBlockAuditFindingBabysit(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	be.auditOn()
	box := be.auditBox()

	diff := `diff --git a/internal/core/decouple_audit.go b/internal/core/decouple_audit.go
--- a/internal/core/decouple_audit.go
+++ b/internal/core/decouple_audit.go
@@ -1,3 +1,5 @@ package core
+var decoupleAudit = 1
`
	setOverlapDiff(be, "903aaa", diff)
	setOverlapDiff(be, "904bbb", diff)

	for _, p := range []ForgePR{
		{Number: 903, Title: "PR 903", HeadRef: "feat-903", HeadSHA: "903aaa"},
		{Number: 904, Title: "PR 904", HeadRef: "feat-904", HeadSHA: "904bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = be.admin.User.Username, "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}

	pr903 := be.pr(903)
	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, pr903.ID)
	if err != nil || len(ovs) != 1 || ovs[0].Status != PROverlapStatusQueued || ovs[0].Stage != proverlap.StageAssess {
		t.Fatalf("expected 1 queued Stage-1 assessment overlap, got %+v err=%v", ovs, err)
	}

	// Start babysitting PR #903, pass CI, drain the review gate, and land a
	// high-severity audit finding while Stage-1 overlap assessment is queued.
	be.drain()
	be.start(pr903)
	be.s.Wait()
	be.sg.setChecks("903aaa", CommitCheck{Name: "ci / backend", State: CheckSuccess})
	be.poll()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ? WHERE last_seen_at IS NOT NULL`, be.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var auditClaim *RunnerClaim
	for range 5 {
		job := be.env.poll(be.admin, box, RunnerPoll{}).Job
		if job == nil {
			break
		}
		if job.Kind == JobAudit {
			var prID int64
			if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT pr_id FROM code_audits WHERE id = (SELECT source_id FROM runner_jobs WHERE id = ?)`, job.ID).Scan(&prID); err == nil && prID == pr903.ID {
				auditClaim = job
				break
			}
			be.finishAudit(job, "done")
		}
	}
	if auditClaim == nil {
		t.Fatal("expected audit job for PR #903")
	}
	be.finishAudit(auditClaim, "done", [2]string{"high", "Unhandled nil pointer in handler"})
	be.s.babysitStep(be.ctx, pr903.ID, true)
	be.s.Wait()

	bNow, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr903.ID)
	if err != nil || bNow == nil {
		t.Fatalf("latestBabysit: b=%v err=%v", bNow, err)
	}
	if bNow.JobID == 0 || bNow.Round < 1 {
		t.Fatalf("expected babysit round to dispatch for open audit finding during queued Stage-1 assess, got state=%q wait=%q round=%d job=%d",
			bNow.State, bNow.Wait, bNow.Round, bNow.JobID)
	}
	if isPROverlapWait(bNow.Wait) {
		t.Fatalf("babysit wait must not defer audit finding fix to Stage-1 overlap, got %q", bNow.Wait)
	}
	// 5831.13: verify the dispatched round specifically targets the audit finding.
	if len(bNow.Rounds) == 0 || len(bNow.Rounds[0].Findings) != 1 {
		t.Fatalf("expected dispatched round to carry 1 audit finding, got %+v", bNow.Rounds)
	}
	if in := be.jobInput(bNow.JobID); !strings.Contains(in.Prompt, "Unhandled nil pointer in handler") {
		t.Fatalf("expected dispatched round prompt to include audit finding text, got:\n%s", in.Prompt)
	}

	// Merge readiness remains gated on the overlap.
	rd, err := be.s.readinessFor(be.ctx, be.pr(903), true)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !strings.Contains(strings.Join(rd.Reasons, "; "), "PR overlap reconciliation") {
		t.Fatalf("expected merge readiness to stay gated by overlap, got ready=%v reasons=%v", rd.Ready, rd.Reasons)
	}
}

// WP-2735 + Audit 5831.1/5831.3/5831.6/5831.7/5831.12/5831.15:
//   - While Stage-2 apply is ONLY queued (not yet running) on target #906,
//     both parent #905 AND target #906 can run CI babysit rounds (5831.3).
//   - Once Stage-2 apply is RUNNING on #906, target #906 defers/withdraws
//     babysit rounds, while non-target parent #905 is still unblocked.
//   - While Stage-2 apply has reached 'done' BEFORE handleReconcileJobFinished
//     clears runner_job_id, target #906 STILL stays deferred (5831.1).
//   - Claim-time mutual exclusion prevents concurrent pushes between babysit /
//     babysit_held and Stage-2 apply with zero deadlock when both are queued
//     (5831.6, 5831.7, 5831.12).
//   - Merge readiness remains gated during Stage-2 apply, and target #906's
//     babysitter resumes after Stage-2 finishes (5831.15).
func TestPROverlapStage2ApplyGatesOnlyTargetBranchAndPreventsConcurrentPush(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	runners, err := be.s.ownerRunners(be.ctx, be.admin.User.ID)
	if err != nil || len(runners) == 0 {
		t.Fatalf("ownerRunners: %v, len=%d", err, len(runners))
	}
	r := runners[0]

	diff := `diff --git a/internal/core/decouple_stage2.go b/internal/core/decouple_stage2.go
--- a/internal/core/decouple_stage2.go
+++ b/internal/core/decouple_stage2.go
@@ -1,3 +1,5 @@ package core
+var decoupleStage2 = 1
`
	setOverlapDiff(be, "905aaa", diff)
	setOverlapDiff(be, "906bbb", diff)

	for _, p := range []ForgePR{
		{Number: 905, Title: "PR 905 (parent)", HeadRef: "feat-905", HeadSHA: "905aaa"},
		{Number: 906, Title: "PR 906 (child)", HeadRef: "feat-906", HeadSHA: "906bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}

	pr905 := be.pr(905)
	pr906 := be.pr(906)
	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, pr905.ID)
	if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
		t.Fatalf("expected 1 Stage-1 overlap job, got %+v err=%v", ovs, err)
	}

	// Complete Stage-1 with ActionStack (parent #905, child #906) -> Stage-2
	// apply job targets #906 only and starts in state='queued'.
	be.endRound(ovs[0].RunnerJobID, "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action:           PROverlapActionStack,
			ParentPRNumber:   905,
			ChildPRNumber:    906,
			GoalAlignment:    "stack child onto parent",
			ArchitecturePlan: "stack #906 onto #905",
			Summary:          "Stack #906 onto #905.",
		},
		"pushed": false,
	})

	ovMid, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil || ovMid.Status != PROverlapStatusApplying || ovMid.Stage != proverlap.StageApply || ovMid.TargetPRID != pr906.ID || ovMid.RunnerJobID == 0 {
		t.Fatalf("expected Stage-2 apply targeting #906, got %+v err=%v", ovMid, err)
	}
	stage2JobID := ovMid.RunnerJobID

	// 5831.15: Merge readiness MUST remain gated during Stage-2 apply.
	if rd, err := be.s.readinessFor(be.ctx, be.pr(906), true); err != nil || rd.Ready || !strings.Contains(strings.Join(rd.Reasons, "; "), "PR overlap reconciliation") {
		t.Fatalf("5831.15: expected merge readiness on #906 gated during Stage-2 apply, got ready=%v reasons=%v err=%v", rd.Ready, rd.Reasons, err)
	}

	// 5831.3: While Stage-2 apply on #906 is ONLY queued (not yet running),
	// target PR #906 can still run its own CI babysit round!
	be.drain()
	be.start(pr906)
	be.sg.setChecks(pr906.HeadSHA, CommitCheck{Name: "ci / backend", State: CheckFailed})
	be.poll()
	be.s.babysitStep(be.ctx, pr906.ID, true)
	be.s.Wait()
	be.setClock(be.clockNow().Add(faultRerunSettle))
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ? WHERE last_seen_at IS NOT NULL`, be.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr906.ID, true)
	be.s.Wait()
	b906Queued, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr906.ID)
	if err != nil || b906Queued == nil || b906Queued.JobID == 0 {
		t.Fatalf("5831.3: expected target #906 babysit to dispatch while Stage-2 apply is only queued, got %+v err=%v", b906Queued, err)
	}
	if isPROverlapWait(b906Queued.Wait) {
		t.Fatalf("5831.3: target #906 must not wait while Stage-2 apply is only queued, got %q", b906Queued.Wait)
	}

	// Once Stage-2 apply starts RUNNING on #906:
	//  - #906's queued babysit round is withdrawn and future steps defer.
	//  - Non-target parent #905 is NOT blocked and dispatches its CI round.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, stage2JobID); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr906.ID, false)
	be.s.Wait()
	b906Running, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr906.ID)
	if err != nil || b906Running == nil {
		t.Fatalf("latestBabysit #906: %v", err)
	}
	if b906Running.JobID != 0 {
		t.Fatalf("expected target #906 queued babysit round withdrawn while Stage-2 apply is running, got job %d", b906Running.JobID)
	}
	if !strings.Contains(b906Running.Wait, "waiting for PR overlap reconciliation with #905") {
		t.Fatalf("expected target #906 wait about PR overlap reconciliation with #905, got %q", b906Running.Wait)
	}

	be.start(pr905)
	be.sg.setChecks(pr905.HeadSHA, CommitCheck{Name: "ci / lint", State: CheckFailed})
	be.poll()
	be.s.babysitStep(be.ctx, pr905.ID, true)
	be.s.Wait()
	be.setClock(be.clockNow().Add(faultRerunSettle))
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ? WHERE last_seen_at IS NOT NULL`, be.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr905.ID, true)
	be.s.Wait()
	b905, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr905.ID)
	if err != nil || b905 == nil || b905.JobID == 0 {
		t.Fatalf("expected parent PR #905 babysit to dispatch while Stage-2 apply runs on child #906, got %+v err=%v", b905, err)
	}
	if isPROverlapWait(b905.Wait) {
		t.Fatalf("parent PR #905 must not wait on child's Stage-2 apply, got %q", b905.Wait)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'cancelled' WHERE id = ?`, b905.JobID); err != nil {
		t.Fatal(err)
	}

	// 5831.1: Stage-2 apply job reaches 'done' BEFORE handleReconcileJobFinished
	// clears pr_overlaps.runner_job_id -> target #906 MUST STILL stay deferred!
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'done' WHERE id = ?`, stage2JobID); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr906.ID, false)
	be.s.Wait()
	b906DonePending, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr906.ID)
	if err != nil || b906DonePending == nil {
		t.Fatalf("latestBabysit #906 (done pending finish): %v", err)
	}
	if b906DonePending.JobID != 0 || !strings.Contains(b906DonePending.Wait, "waiting for PR overlap reconciliation with #905") {
		t.Fatalf("5831.1: target #906 must stay deferred while Stage-2 job is done but finish handler has not cleared runner_job_id, got job=%d wait=%q",
			b906DonePending.JobID, b906DonePending.Wait)
	}

	// Restore Stage-2 apply job to 'running' to test claim-time mutual exclusion
	// for BOTH babysit AND babysit_held jobs, proving the guard skips them in
	// favor of an unrelated job (5831.6, 5831.7, 5831.12).
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, stage2JobID); err != nil {
		t.Fatal(err)
	}
	rawBS, _ := json.Marshal(AgentJob{
		CLI: claudeCLI, Prompt: "fix ci", Repo: "https://github.com/me/app.git",
		Base: pr906.HeadRef, Branch: pr906.HeadRef, Push: true, Permission: AgentEditRun,
	})
	raceBSJob, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID,
		Input: rawBS, Source: babysitSource, SourceID: b906Running.ID, Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET job_id = ? WHERE id = ?`, raceBSJob.ID, b906Running.ID); err != nil {
		t.Fatal(err)
	}
	heldJob, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID,
		Input: rawBS, Source: babysitHeldSource, SourceID: b906Running.ID, Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	unrelatedJob, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID,
		Input: rawBS, Source: "manual", Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify queuedWhy & jobsAhead on the deferred babysit_held job and the later unrelated job.
	heldInfo, err := scanJob(be.s.db.R.QueryRowContext(be.ctx, `SELECT `+jobCols+` FROM runner_jobs j LEFT JOIN users cu ON cu.id = j.created_by WHERE j.id = ?`, heldJob.ID))
	if err != nil {
		t.Fatal(err)
	}
	if why := be.s.queuedWhy(be.ctx, heldInfo); !strings.Contains(why, "PR overlap reconciliation applying changes") {
		t.Fatalf("5831.12: expected queuedWhy on babysit_held to explain Stage-2 apply deferral, got %q", why)
	}
	unrelInfo, err := scanJob(be.s.db.R.QueryRowContext(be.ctx, `SELECT `+jobCols+` FROM runner_jobs j LEFT JOIN users cu ON cu.id = j.created_by WHERE j.id = ?`, unrelatedJob.ID))
	if err != nil {
		t.Fatal(err)
	}
	if ahead, err := be.s.jobsAhead(be.ctx, unrelInfo, runners); err != nil || ahead != 0 {
		t.Fatalf("5831.12: expected deferred babysit/babysit_held jobs not to count ahead of unrelated job, got ahead=%d err=%v", ahead, err)
	}

	// 5831.7: claimRunnerJob must skip BOTH raceBSJob and heldJob and claim unrelatedJob!
	claimed, err := be.s.claimRunnerJob(be.ctx, be.admin, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if claimed == nil || claimed.ID != unrelatedJob.ID {
		t.Fatalf("5831.7/5831.12: expected claimRunnerJob to skip deferred babysit/held jobs and claim unrelated job %d, got %+v", unrelatedJob.ID, claimed)
	}
	be.s.Wait()

	// Reverse direction: babysit_held job is RUNNING on #906 and Stage-2 apply
	// is QUEUED -> claimRunnerJob skips Stage-2 apply and claims a second
	// unrelated job; once babysit_held finishes, Stage-2 apply is claimed.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, heldJob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'queued', runner_id = NULL, runner_name = '', started_at = NULL WHERE id = ?`, stage2JobID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'done' WHERE id = ?`, unrelatedJob.ID); err != nil {
		t.Fatal(err)
	}
	unrelatedJob2, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID,
		Input: rawBS, Source: "manual", Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	stage2Info, err := scanJob(be.s.db.R.QueryRowContext(be.ctx, `SELECT `+jobCols+` FROM runner_jobs j LEFT JOIN users cu ON cu.id = j.created_by WHERE j.id = ?`, stage2JobID))
	if err != nil {
		t.Fatal(err)
	}
	if why := be.s.queuedWhy(be.ctx, stage2Info); !strings.Contains(why, "active babysit job pushing") {
		t.Fatalf("expected queuedWhy to explain active babysit push deferral, got %q", why)
	}
	claimed2, err := be.s.claimRunnerJob(be.ctx, be.admin, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if claimed2 == nil || claimed2.ID != unrelatedJob2.ID {
		t.Fatalf("5831.7: expected claimRunnerJob to skip Stage-2 apply while babysit_held is running and claim unrelated job %d, got %+v", unrelatedJob2.ID, claimed2)
	}

	// 5831.6: Deadlock freedom when BOTH babysit_held AND Stage-2 apply are
	// queued on #906 -> claimRunnerJob must claim one (no circular deferral),
	// and while that one runs, the other is deferred.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'queued', runner_id = NULL, runner_name = '', started_at = NULL WHERE id = ?`, heldJob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'done' WHERE id = ?`, unrelatedJob2.ID); err != nil {
		t.Fatal(err)
	}
	firstClaim, err := be.s.claimRunnerJob(be.ctx, be.admin, r, nil)
	if err != nil || firstClaim == nil || (firstClaim.ID != stage2JobID && firstClaim.ID != heldJob.ID) {
		t.Fatalf("5831.6: expected one of queued Stage-2 apply (%d) or babysit_held (%d) to be claimed with no deadlock, got %+v err=%v", stage2JobID, heldJob.ID, firstClaim, err)
	}
	secondClaim, err := be.s.claimRunnerJob(be.ctx, be.admin, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if secondClaim != nil {
		t.Fatalf("5831.6: expected mutual exclusion while %d runs, but also claimed %d", firstClaim.ID, secondClaim.ID)
	}

	// Finish whichever claimed first, then claim the second, and finally finish
	// Stage-2 apply cleanly -> verify target #906's babysitter resumes (5831.15)!
	if firstClaim.ID == heldJob.ID {
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'done' WHERE id = ?`, heldJob.ID); err != nil {
			t.Fatal(err)
		}
		claimedS2, err := be.s.claimRunnerJob(be.ctx, be.admin, r, nil)
		if err != nil || claimedS2 == nil || claimedS2.ID != stage2JobID {
			t.Fatalf("expected Stage-2 apply %d claimable after babysit_held finished, got %+v err=%v", stage2JobID, claimedS2, err)
		}
	} else {
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'done' WHERE id = ?`, heldJob.ID); err != nil {
			t.Fatal(err)
		}
	}
	be.endRound(stage2JobID, "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action:              PROverlapActionStack,
			ParentPRNumber:      905,
			ChildPRNumber:       906,
			GoalAlignment:       "stacked",
			ArchitecturePlan:    "stacked",
			Summary:             "Stacked #906 onto #905.",
			ImplementedOnBranch: pr906.HeadRef,
			ConflictsResolved:   true,
		},
		"pushed": false,
	})
	be.s.babysitStep(be.ctx, pr906.ID, true)
	be.s.Wait()
	b906Held, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr906.ID)
	if err != nil || b906Held == nil || b906Held.JobID != 0 || isPROverlapWait(b906Held.Wait) || b906Held.Wait != stackedParentHoldWait(905, "CI failed") {
		t.Fatalf("5831.15: expected target #906 to leave overlap wait and hold behind CI-failed stacked parent #905 with JobID=0, got %+v err=%v", b906Held, err)
	}

	// Once parent #905 settles (CI green, babysit watching), #906's babysitter resumes and dispatches a round!
	be.sg.setChecks(pr905.HeadSHA, CommitCheck{Name: "ci / lint", State: CheckSuccess})
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET ci_state = ? WHERE id = ?`, CIPassed, pr905.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET state = ?, wait = 'watching', job_id = NULL WHERE pr_id = ? AND ended_at IS NULL`, BabysitWatching, pr905.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ? WHERE last_seen_at IS NOT NULL`, be.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr906.ID, true)
	be.s.Wait()
	b906After, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr906.ID)
	if err != nil || b906After == nil || b906After.JobID == 0 || isPROverlapWait(b906After.Wait) {
		t.Fatalf("5831.15: expected target #906 babysitter to resume after Stage-2 apply finished and parent #905 settled, got %+v err=%v", b906After, err)
	}
}

// Audit 5831.2 + 5831.10 + 5831.11:
//   - If a babysit round is already running on the Stage-2 target when Stage-1
//     finishes, Stage-2 defers (runner_job_id NULL). As soon as that running
//     babysit round ends (even with CI still failing), the deferred Stage-2
//     apply immediately dispatches instead of being starved by back-to-back CI
//     babysit rounds (5831.2).
//   - If a babysit round is queued on the Stage-2 target during dispatch,
//     Stage-2 withdraws it with the applying-changes message (5831.10), and
//     once Stage-2 finishes with CI still failing, babysit re-issues a round
//     (5831.11).
func TestPROverlapDeferredStage2NotStarvedByBabysitRounds(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := `diff --git a/internal/core/decouple_starve.go b/internal/core/decouple_starve.go
--- a/internal/core/decouple_starve.go
+++ b/internal/core/decouple_starve.go
@@ -1,3 +1,5 @@ package core
+var decoupleStarve = 1
`
	setOverlapDiff(be, "907aaa", diff)
	setOverlapDiff(be, "908bbb", diff)

	for _, p := range []ForgePR{
		{Number: 907, Title: "PR 907", HeadRef: "feat-907", HeadSHA: "907aaa"},
		{Number: 908, Title: "PR 908", HeadRef: "feat-908", HeadSHA: "908bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}

	pr908 := be.pr(908)
	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, pr908.ID)
	if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
		t.Fatalf("expected 1 Stage-1 overlap job, got %+v err=%v", ovs, err)
	}

	// Start a babysit round on #908 while Stage-1 assessment is queued and mark
	// that babysit round as actively running.
	be.drain()
	be.start(pr908)
	be.sg.setChecks(pr908.HeadSHA, CommitCheck{Name: "ci / backend", State: CheckFailed})
	be.poll()
	be.s.babysitStep(be.ctx, pr908.ID, true)
	be.s.Wait()
	be.setClock(be.clockNow().Add(faultRerunSettle))
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ? WHERE last_seen_at IS NOT NULL`, be.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr908.ID, true)
	be.s.Wait()
	b908, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr908.ID)
	if err != nil || b908 == nil || b908.JobID == 0 {
		t.Fatalf("expected babysit round on #908, got %+v err=%v", b908, err)
	}
	runningRoundID := b908.JobID
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, runningRoundID); err != nil {
		t.Fatal(err)
	}

	// Complete Stage-1 with ActionStack targeting #908 -> Stage-2 must defer
	// because #908 has a running babysit round.
	be.endRound(ovs[0].RunnerJobID, "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action:           PROverlapActionStack,
			ParentPRNumber:   907,
			ChildPRNumber:    908,
			GoalAlignment:    "stack",
			ArchitecturePlan: "stack #908 onto #907",
			Summary:          "Stack #908 onto #907.",
		},
		"pushed": false,
	})
	ovDeferred, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil || ovDeferred.Status != PROverlapStatusApplying || ovDeferred.Stage != proverlap.StageApply || ovDeferred.RunnerJobID != 0 {
		t.Fatalf("expected deferred Stage-2 apply with runner_job_id=0, got %+v err=%v", ovDeferred, err)
	}
	if !strings.Contains(ovDeferred.OutcomeNote, "waiting for running babysit round") {
		t.Fatalf("expected deferral note mentioning running babysit round, got %q", ovDeferred.OutcomeNote)
	}

	// End the running babysit round WITHOUT fixing CI -> deferred Stage-2 apply
	// must immediately dispatch (not starve waiting for CheckPROverlaps while
	// CI babysit starts another round!).
	be.endRound(runningRoundID, "done", "", map[string]any{"pushed": false})
	ovResumed, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if ovResumed.RunnerJobID == 0 {
		t.Fatalf("5831.2: deferred Stage-2 apply was not dispatched after running babysit round ended: %+v", ovResumed)
	}

	// 5834.5 + 5831.11: Stage-2 dispatch must NOT withdraw a queued babysit round
	// before enqueue/CAS succeeds (e.g. if no runner is online, the queued CI
	// round survives). Once Stage-2 actually enqueues and transitions to running
	// (reconcileJobStarted), the queued babysit round IS withdrawn, and once
	// Stage-2 finishes with CI still failing, babysit re-issues a round.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'cancelled' WHERE id = ?`, ovResumed.RunnerJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET runner_job_id = NULL, next_retry_at = NULL WHERE id = ?`, ovs[0].ID); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr908.ID, true)
	be.s.Wait()
	bQueued, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr908.ID)
	if err != nil || bQueued == nil || bQueued.JobID == 0 {
		t.Fatalf("expected queued babysit round on #908 before Stage-2 dispatch, got %+v err=%v", bQueued, err)
	}
	queuedBSJobID := bQueued.JobID

	// 5834.5: Take runners offline so Stage-2 dispatch defers -> queued babysit
	// round MUST remain queued (never cancelled by a failed Stage-2 dispatch).
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, be.clockNow().Add(-time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := be.s.dispatchPROverlapReconcile(be.ctx, ovs[0].ID); err != nil {
		t.Fatal(err)
	}
	var bsStateOffline string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, queuedBSJobID).Scan(&bsStateOffline); err != nil {
		t.Fatal(err)
	}
	if bsStateOffline != "queued" {
		t.Fatalf("5834.5: failed Stage-2 dispatch prematurely cancelled queued babysit round %d (state=%q)", queuedBSJobID, bsStateOffline)
	}

	// Bring runner back online and dispatch Stage-2 -> queued babysit round stays
	// intact while Stage-2 is queued, then is withdrawn once Stage-2 starts running.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, be.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := be.s.dispatchPROverlapReconcile(be.ctx, ovs[0].ID); err != nil {
		t.Fatal(err)
	}
	ovDispatched, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil || ovDispatched.RunnerJobID == 0 {
		t.Fatalf("expected Stage-2 apply job dispatched alongside queued babysit round, got %+v err=%v", ovDispatched, err)
	}
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, queuedBSJobID).Scan(&bsStateOffline); err != nil {
		t.Fatal(err)
	}
	if bsStateOffline != "queued" {
		t.Fatalf("5834.5: queued Stage-2 apply must not prematurely cancel queued babysit round %d (state=%q)", queuedBSJobID, bsStateOffline)
	}
	// Transition Stage-2 to running and fire reconcileJobStarted -> babysitter
	// withdraws the queued round immediately.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, ovDispatched.RunnerJobID); err != nil {
		t.Fatal(err)
	}
	be.s.reconcileJobStarted(be.ctx, &Event{
		Kind: EvRunnerJobUpdated,
		Data: map[string]any{"job": ovDispatched.RunnerJobID, "state": "running"},
	})
	be.s.Wait()
	var bsState, bsErr string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state, coalesce(error, '') FROM runner_jobs WHERE id = ?`, queuedBSJobID).Scan(&bsState, &bsErr); err != nil {
		t.Fatal(err)
	}
	if bsState != "cancelled" || !strings.Contains(bsErr, "waiting for PR overlap reconciliation with #907") {
		t.Fatalf("expected queued babysit round withdrawn when Stage-2 apply starts running, got state=%q err=%q", bsState, bsErr)
	}
	// Finish Stage-2 cleanly -> babysit must re-issue a round for the still-failing CI!
	be.endRound(ovDispatched.RunnerJobID, "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action:              PROverlapActionStack,
			ParentPRNumber:      907,
			ChildPRNumber:       908,
			GoalAlignment:       "stacked",
			ArchitecturePlan:    "stacked",
			Summary:             "Stacked #908 onto #907.",
			ImplementedOnBranch: pr908.HeadRef,
			ConflictsResolved:   true,
		},
		"pushed": false,
	})
	be.s.babysitStep(be.ctx, pr908.ID, true)
	be.s.Wait()
	bReissued, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr908.ID)
	if err != nil || bReissued == nil || bReissued.JobID == 0 || bReissued.JobID == queuedBSJobID {
		t.Fatalf("5831.11: expected babysit round to re-issue after Stage-2 finished, got %+v err=%v", bReissued, err)
	}
}

// Audit 5831.14 + 5831.22 + 5834.3:
//   - ActionConsolidate (including keep_pr_id fallback when target_pr_id is NULL)
//     gates BOTH keepPR and closePR while Stage-2 apply is running so closePR
//     cannot push mid-consolidation and abort into needs_person (5834.3).
//   - A parent-branch push during running Stage-2 ActionStack apply stays
//     unblocked and re-queues Stage-2, whether the run pushed or not (5931.1).
func TestPROverlapConsolidateKeepPRTargetAndParentPushDuringApply(t *testing.T) {
	t.Run("consolidate_gates_keep_and_close_pr", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()

		diff := "diff --git a/internal/core/cons_gate.go b/internal/core/cons_gate.go\n--- a/internal/core/cons_gate.go\n+++ b/internal/core/cons_gate.go\n@@ -1,2 +1,3 @@\n+var consGate = 1\n"
		setOverlapDiff(be, "910aaa", diff)
		setOverlapDiff(be, "911bbb", diff)
		for _, p := range []ForgePR{
			{Number: 910, Title: "PR 910 (keep)", HeadRef: "feat-910", HeadSHA: "910aaa"},
			{Number: 911, Title: "PR 911 (close)", HeadRef: "feat-911", HeadSHA: "911bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		pr910, pr911 := be.pr(910), be.pr(911)
		ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, pr910.ID)
		if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
			t.Fatalf("expected 1 overlap, got %+v err=%v", ovs, err)
		}
		// Simulate an active running Stage-2 ActionConsolidate row where
		// target_pr_id is NULL and keep_pr_id = pr910.ID, close_pr_id = pr911.ID.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, ovs[0].RunnerJobID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps
			SET status = ?, stage = ?, action = ?, target_pr_id = NULL, child_pr_id = NULL, keep_pr_id = ?, close_pr_id = ?
			WHERE id = ?`,
			proverlap.StatusApplying, proverlap.StageApply, proverlap.ActionConsolidate, pr910.ID, pr911.ID, ovs[0].ID); err != nil {
			t.Fatal(err)
		}
		if active, other := be.s.activePROverlapApplyFor(be.ctx, pr910.ID); active == nil || other != 911 {
			t.Fatalf("5831.14: expected keepPR #910 gated via keep_pr_id fallback, got active=%v other=%d", active, other)
		}
		if active, other := be.s.activePROverlapApplyFor(be.ctx, pr911.ID); active == nil || other != 910 {
			t.Fatalf("5834.3: expected closePR #911 also gated during running ActionConsolidate apply, got active=%v other=%d", active, other)
		}

		// Verify reconcileJobBabysitPushQ also defers a queued Stage-2 consolidate
		// apply job while a babysit push job is running on closePR #911.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'queued' WHERE id = ?`, ovs[0].RunnerJobID); err != nil {
			t.Fatal(err)
		}
		b911 := be.start(pr911)
		rawBS, _ := json.Marshal(AgentJob{
			CLI: claudeCLI, Prompt: "fix ci", Repo: "https://github.com/me/app.git",
			Base: pr911.HeadRef, Branch: pr911.HeadRef, Push: true, Permission: AgentEditRun,
		})
		bs911Job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID,
			Input: rawBS, Source: babysitSource, SourceID: b911.ID, Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET job_id = ? WHERE id = ?`, bs911Job.ID, b911.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, bs911Job.ID); err != nil {
			t.Fatal(err)
		}
		if gotPR, deferring := be.s.reconcileJobBabysitPushQ(be.ctx, be.s.db.R, ovs[0].RunnerJobID); !deferring || gotPR != pr911.ID {
			t.Fatalf("5834.3: expected Stage-2 consolidate job deferred while closePR #911 has running babysit push, got pr=%d deferring=%v", gotPR, deferring)
		}
	})

	for _, pushed := range []bool{false, true} {
		t.Run(fmt.Sprintf("parent_push_during_running_stack_apply_requeues_pushed_%t", pushed), func(t *testing.T) {
			testParentPushDuringStackApply(t, pushed)
		})
	}
}

// testParentPushDuringStackApply lands a parent push while Stage-2 runs on the
// child, then ends that run with or without a push of its own.
func testParentPushDuringStackApply(t *testing.T, pushed bool) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff1 := "diff --git a/internal/core/parent_push.go b/internal/core/parent_push.go\n--- a/internal/core/parent_push.go\n+++ b/internal/core/parent_push.go\n@@ -1,2 +1,3 @@\n+var p1 = 1\n"
	diff2 := "diff --git a/internal/core/parent_push.go b/internal/core/parent_push.go\n--- a/internal/core/parent_push.go\n+++ b/internal/core/parent_push.go\n@@ -1,2 +1,4 @@\n+var p1 = 1\n+var p2 = 2\n"
	setOverlapDiff(be, "912aaa", diff1)
	setOverlapDiff(be, "913bbb", diff1)
	setOverlapDiff(be, "912ccc", diff2)
	for _, p := range []ForgePR{
		{Number: 912, Title: "PR 912 (parent)", HeadRef: "feat-912", HeadSHA: "912aaa"},
		{Number: 913, Title: "PR 913 (child)", HeadRef: "feat-913", HeadSHA: "913bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(912).ID)
	if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
		t.Fatalf("expected 1 overlap, got %+v err=%v", ovs, err)
	}
	be.endRound(ovs[0].RunnerJobID, "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 912, ChildPRNumber: 913,
			GoalAlignment: "stack", ArchitecturePlan: "stack #913 onto #912", Summary: "Stack.",
		},
		"pushed": false,
	})
	ovMid, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil || ovMid.Stage != proverlap.StageApply || ovMid.RunnerJobID == 0 {
		t.Fatalf("expected Stage-2 apply job, got %+v err=%v", ovMid, err)
	}
	stage2JobID := ovMid.RunnerJobID
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, stage2JobID); err != nil {
		t.Fatal(err)
	}
	// Parent PR #912 receives a babysit CI-fix push while Stage-2 runs on child #913.
	be.pullHook("synchronize", ForgePR{
		Number: 912, Title: "PR 912 (parent)", Author: "claude",
		Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-912", HeadRepo: "me/app", HeadSHA: "912ccc", State: "open",
	})
	be.s.Wait()
	// Stage-2 ends: the parent's new commit must be integrated by another run.
	result := map[string]any{
		"structured": PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 912, ChildPRNumber: 913,
			GoalAlignment: "stack", ArchitecturePlan: "stack #913 onto #912", Summary: "Stack.",
			ImplementedOnBranch: "feat-913", ConflictsResolved: true,
		},
		"pushed": pushed,
	}
	childSHA := "913bbb"
	if pushed {
		// The child's push webhook has not arrived yet.
		childSHA = "913ddd"
		result["commit"] = childSHA
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET conflict_files_json = '["internal/core/parent_push.go"]' WHERE id = ?`, ovs[0].ID); err != nil {
			t.Fatal(err)
		}
	}
	be.endRound(stage2JobID, "done", "", result)
	after, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != PROverlapStatusApplying || after.Stage != proverlap.StageApply || after.LowHeadSHA != "912ccc" || after.HighHeadSHA != childSHA || after.RunnerJobID == 0 || after.RunnerJobID == stage2JobID {
		t.Fatalf("5931.1: expected Stage-2 apply to re-queue on parent 912ccc and child %s, got %+v", childSHA, after)
	}
	if !pushed {
		return
	}
	// The re-run finds the parent already merged and has nothing to push.
	be.pullHook("synchronize", ForgePR{
		Number: 913, Title: "PR 913 (child)", Author: "claude",
		Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "feat-912", HeadRef: "feat-913", HeadRepo: "me/app", HeadSHA: childSHA, State: "open",
	})
	be.s.Wait()
	delete(result, "commit")
	result["pushed"] = false
	be.endRound(after.RunnerJobID, "done", "", result)
	done, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != proverlap.StatusReconciled {
		t.Fatalf("5931.1: expected the re-run with nothing to push to reconcile, got %+v", done)
	}
}

// Audit 5869.1 + 5869.2 + 5834.4:
//   - 5869.1 recovery invariant: a Stage-2 apply job left in a terminal state
//     (failed/cancelled) before handleReconcileJobFinished runs keeps target
//     babysit safely deferred until CheckPROverlaps sweeps and recovers it,
//     after which target babysit immediately dispatches.
//   - 5869.2: resumeDeferredPROverlapApplyForPR wakes ONLY rows deferred for
//     babysit/protected-file push — never applying/apply rows with
//     next_retry_at IS NULL or an unrelated outcome_note.
//   - 5834.4: queuedFrontRounds does not let a newer front-of-line babysit
//     round jump ahead of an older queued Stage-2 apply job on the same PR.
func TestPROverlapTerminalSweepRecoveryResumeFilterAndFrontOrder(t *testing.T) {
	t.Run("terminal_stage2_swept_by_check_proverlaps_unblocks_babysit", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()

		diff := "diff --git a/internal/core/sweep_recover.go b/internal/core/sweep_recover.go\n--- a/internal/core/sweep_recover.go\n+++ b/internal/core/sweep_recover.go\n@@ -1,2 +1,3 @@\n+var sweepRecover = 1\n"
		setOverlapDiff(be, "920aaa", diff)
		setOverlapDiff(be, "921bbb", diff)
		for _, p := range []ForgePR{
			{Number: 920, Title: "PR 920 (parent)", HeadRef: "feat-920", HeadSHA: "920aaa"},
			{Number: 921, Title: "PR 921 (child)", HeadRef: "feat-921", HeadSHA: "921bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		pr921 := be.pr(921)
		ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, pr921.ID)
		if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
			t.Fatalf("expected 1 Stage-1 overlap, got %+v err=%v", ovs, err)
		}
		be.endRound(ovs[0].RunnerJobID, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionStack, ParentPRNumber: 920, ChildPRNumber: 921,
				GoalAlignment: "stack", ArchitecturePlan: "stack #921 onto #920", Summary: "Stack.",
			},
			"pushed": false,
		})
		ovS2, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
		if err != nil || ovS2.Stage != proverlap.StageApply || ovS2.RunnerJobID == 0 {
			t.Fatalf("expected Stage-2 apply job, got %+v err=%v", ovS2, err)
		}
		// Simulate a missed EvRunnerJobFinished after Stage-2 job is cancelled.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'cancelled', error = 'runner crashed' WHERE id = ?`, ovS2.RunnerJobID); err != nil {
			t.Fatal(err)
		}
		be.drain()
		be.start(pr921)
		be.sg.setChecks(pr921.HeadSHA, CommitCheck{Name: "ci / backend", State: CheckFailed})
		be.poll()
		be.s.babysitStep(be.ctx, pr921.ID, true)
		be.s.Wait()
		bBefore, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr921.ID)
		if err != nil || bBefore == nil || bBefore.JobID != 0 || !isPROverlapWait(bBefore.Wait) {
			t.Fatalf("5831.1: expected target #921 deferred before finish sweep, got %+v err=%v", bBefore, err)
		}

		// CheckPROverlaps Step 1 sweeps the dead terminal Stage-2 job, runs
		// handleReconcileJobFinished (clearing runner_job_id), and unblocks babysit.
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		ovAfter, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if ovAfter.RunnerJobID != 0 || ovAfter.Status != PROverlapStatusFailed {
			t.Fatalf("5869.1: expected CheckPROverlaps to recover cancelled Stage-2 job and clear runner_job_id, got %+v", ovAfter)
		}
		be.s.babysitStep(be.ctx, pr921.ID, true)
		be.s.Wait()
		be.setClock(be.clockNow().Add(faultRerunSettle))
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ? WHERE last_seen_at IS NOT NULL`, be.clockNow().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.s.babysitStep(be.ctx, pr921.ID, true)
		be.s.Wait()
		bAfter, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr921.ID)
		if err != nil || bAfter == nil || bAfter.JobID == 0 || isPROverlapWait(bAfter.Wait) {
			t.Fatalf("5869.1: expected target #921 babysit to dispatch after CheckPROverlaps recovery, got %+v err=%v", bAfter, err)
		}
	})

	t.Run("resume_ignores_non_babysit_deferred_and_null_retry_rows", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()

		diff := "diff --git a/internal/core/resume_filter.go b/internal/core/resume_filter.go\n--- a/internal/core/resume_filter.go\n+++ b/internal/core/resume_filter.go\n@@ -1,2 +1,3 @@\n+var resumeFilter = 1\n"
		setOverlapDiff(be, "922aaa", diff)
		setOverlapDiff(be, "923bbb", diff)
		for _, p := range []ForgePR{
			{Number: 922, Title: "PR 922 (parent)", HeadRef: "feat-922", HeadSHA: "922aaa"},
			{Number: 923, Title: "PR 923 (child)", HeadRef: "feat-923", HeadSHA: "923bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		pr923 := be.pr(923)
		ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, pr923.ID)
		if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
			t.Fatalf("expected 1 overlap, got %+v err=%v", ovs, err)
		}
		// Park row in applying/apply with runner_job_id=NULL, next_retry_at=NULL,
		// and an unrelated outcome_note (never deferred for babysit).
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'cancelled' WHERE id = ?`, ovs[0].RunnerJobID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps
			SET status = ?, stage = ?, action = ?, parent_pr_id = ?, child_pr_id = ?, target_pr_id = ?,
			    runner_job_id = NULL, next_retry_at = NULL, outcome_note = 'parked for unrelated reason'
			WHERE id = ?`,
			proverlap.StatusApplying, proverlap.StageApply, proverlap.ActionStack,
			be.pr(922).ID, pr923.ID, pr923.ID, ovs[0].ID); err != nil {
			t.Fatal(err)
		}
		be.s.resumeDeferredPROverlapApplyForPR(be.ctx, pr923.ID)
		gotNull, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotNull.RunnerJobID != 0 {
			t.Fatalf("5869.2: resumeDeferredPROverlapApplyForPR dispatched non-babysit row with next_retry_at=NULL: %+v", gotNull)
		}

		// Also verify an expired next_retry_at with an unrelated outcome_note is NOT woken.
		past := be.clockNow().Add(-time.Minute).UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps
			SET next_retry_at = ?, outcome_note = 'another reconciliation is active on #922'
			WHERE id = ?`, past, ovs[0].ID); err != nil {
			t.Fatal(err)
		}
		be.s.resumeDeferredPROverlapApplyForPR(be.ctx, pr923.ID)
		gotUnrel, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotUnrel.RunnerJobID != 0 {
			t.Fatalf("5869.2: resumeDeferredPROverlapApplyForPR dispatched non-babysit row with expired next_retry_at: %+v", gotUnrel)
		}
	})

	for _, urgent := range []bool{false, true} {
		t.Run(fmt.Sprintf("newer_round_cannot_jump_older_stage2_apply_urgent_%t", urgent), func(t *testing.T) {
			testNewerRoundBehindStage2Apply(t, urgent)
		})
	}
}

// testNewerRoundBehindStage2Apply queues a babysit round after a Stage-2 apply
// job on the same branch and checks a runner still takes the apply first.
func testNewerRoundBehindStage2Apply(t *testing.T, urgent bool) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	runners, err := be.s.ownerRunners(be.ctx, be.admin.User.ID)
	if err != nil || len(runners) == 0 {
		t.Fatalf("ownerRunners: %v", err)
	}
	r := runners[0]

	diff := "diff --git a/internal/core/front_order.go b/internal/core/front_order.go\n--- a/internal/core/front_order.go\n+++ b/internal/core/front_order.go\n@@ -1,2 +1,3 @@\n+var frontOrder = 1\n"
	setOverlapDiff(be, "924aaa", diff)
	setOverlapDiff(be, "925bbb", diff)
	for _, p := range []ForgePR{
		{Number: 924, Title: "PR 924 (parent)", HeadRef: "feat-924", HeadSHA: "924aaa"},
		{Number: 925, Title: "PR 925 (child)", HeadRef: "feat-925", HeadSHA: "925bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	pr925 := be.pr(925)
	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, pr925.ID)
	if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
		t.Fatalf("expected 1 overlap, got %+v err=%v", ovs, err)
	}
	be.endRound(ovs[0].RunnerJobID, "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 924, ChildPRNumber: 925,
			GoalAlignment: "stack", ArchitecturePlan: "stack #925 onto #924", Summary: "Stack.",
		},
		"pushed": false,
	})
	ovS2, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil || ovS2.RunnerJobID == 0 {
		t.Fatalf("expected queued Stage-2 apply job, got %+v err=%v", ovS2, err)
	}
	stage2JobID := ovS2.RunnerJobID

	// Enqueue a NEWER babysit round on front-of-line #925 (now stacked on feat-924,
	// so #925 is the front of its own merge line base_ref=feat-924).
	b925 := be.start(pr925)
	rawBS, _ := json.Marshal(AgentJob{
		CLI: claudeCLI, Prompt: "fix ci", Repo: "https://github.com/me/app.git",
		Base: pr925.HeadRef, Branch: pr925.HeadRef, Push: true, Permission: AgentEditRun,
	})
	newerBSJob, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID,
		Input: rawBS, Source: babysitSource, SourceID: b925.ID, Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET job_id = ? WHERE id = ?`, newerBSJob.ID, b925.ID); err != nil {
		t.Fatal(err)
	}
	if newerBSJob.ID <= stage2JobID {
		t.Fatalf("expected newer babysit job %d > stage2 job %d", newerBSJob.ID, stage2JobID)
	}
	// Neither the front-of-line tier nor, for a ci-urgent pull request, the
	// urgent tier may put the newer round ahead of the older apply (5931.2).
	if urgent {
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET labels = '["ci-urgent"]' WHERE id = ?`, pr925.ID); err != nil {
			t.Fatal(err)
		}
	}
	claimed, err := be.s.claimRunnerJob(be.ctx, be.admin, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if claimed == nil || claimed.ID != stage2JobID {
		t.Fatalf("5834.4: expected older Stage-2 apply %d claimed before newer front-of-line babysit %d, got %+v", stage2JobID, newerBSJob.ID, claimed)
	}
}

// WP-2735 + WP-2730 / 5926.1 / c11694: Waiting on a healthy, bounded in-flight
// blocker (a running babysit round, an active protected-file push, or another
// pair's active reconciliation job) must NOT burn or expire the deferral budget
// or drop the merge hold while the blocker is still working, and Stage-2 must
// still wake immediately via resumeDeferredPROverlapApplyForPR when the babysit
// round finishes.
func TestPROverlapActiveBlockerWaitsPreserveBudgetAndHold(t *testing.T) {
	t.Run("long_babysit_round_preserves_hold_and_resumes_stage2", func(t *testing.T) {
		be := newOverlapEnv(t)
		now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		be.setClock(now)
		be.runnerOnline()
		be.sharedLogins()

		diff := "diff --git a/internal/core/defer_resume.go b/internal/core/defer_resume.go\n" +
			"--- a/internal/core/defer_resume.go\n+++ a/internal/core/defer_resume.go\n@@ -1,2 +1,3 @@\n+var deferResume = 1\n"
		setOverlapDiff(be, "930aaa", diff)
		setOverlapDiff(be, "931bbb", diff)
		for _, p := range []ForgePR{
			{Number: 930, Title: "PR 930 (keep)", HeadRef: "feat-930", HeadSHA: "930aaa"},
			{Number: 931, Title: "PR 931 (close)", HeadRef: "feat-931", HeadSHA: "931bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}

		pr931 := be.pr(931)
		ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, pr931.ID)
		if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
			t.Fatalf("expected 1 Stage-1 overlap job, got %+v err=%v", ovs, err)
		}

		// Start a running babysit round on #931 before Stage-1 finishes.
		be.drain()
		b931 := be.start(pr931)
		rawBS, _ := json.Marshal(AgentJob{
			CLI: claudeCLI, Prompt: "fix ci", Repo: "https://github.com/me/app.git",
			Base: pr931.HeadRef, Branch: pr931.HeadRef, Push: true, Permission: AgentEditRun,
		})
		bsJob, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID,
			Input: rawBS, Source: babysitSource, SourceID: b931.ID, Timeout: babysitJobTimeout,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET job_id = ?, state = 'working', round = 1 WHERE id = ?`, bsJob.ID, b931.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, bsJob.ID); err != nil {
			t.Fatal(err)
		}

		// Stage-1 completes with ActionConsolidate (gates both #930 and #931) ->
		// Stage-2 defers on #931's running babysit round.
		be.endRound(ovs[0].RunnerJobID, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionConsolidate, KeepPRNumber: 930, ClosePRNumber: 931,
				GoalAlignment: "consolidate", ArchitecturePlan: "fold #931 into #930", Summary: "Consolidate.",
			},
			"pushed": false,
		})

		ov1, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if ov1.Status != PROverlapStatusApplying || ov1.Stage != proverlap.StageApply || ov1.RunnerJobID != 0 {
			t.Fatalf("expected deferred Stage-2 apply, got %+v", ov1)
		}
		if ov1.DeferCount != 0 {
			t.Fatalf("5926.1: waiting on active babysit round must not burn defer_count, got %d", ov1.DeferCount)
		}
		if !strings.HasPrefix(ov1.OutcomeNote, prOverlapWaitBabysitPrefix) {
			t.Fatalf("expected outcome_note prefixed with %q, got %q", prOverlapWaitBabysitPrefix, ov1.OutcomeNote)
		}

		// Advance clock past BOTH prReconcileMaxDeferrals (15 sweeps) AND
		// prReconcileApplyDeferMax (75m, within a 90m assessor babysit round)
		// while the babysit round stays running.
		for range 15 {
			now = now.Add(5 * time.Minute)
			be.setClock(now)
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ? WHERE last_seen_at IS NOT NULL`, now.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			be.s.CheckPROverlaps(be.ctx)
			be.s.Wait()
		}

		ovMid, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if ovMid.Status != PROverlapStatusApplying || ovMid.RunnerJobID != 0 || ovMid.DeferCount != 0 {
			t.Fatalf("5926.1: Stage-2 apply must stay applying/defer_count=0 while babysit runs (75m/15 sweeps), got status=%q job=%d defer_count=%d note=%q",
				ovMid.Status, ovMid.RunnerJobID, ovMid.DeferCount, ovMid.OutcomeNote)
		}
		// Sibling PR #930 (not itself babysitting) MUST remain merge-held.
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(930)); err != nil || why == "" {
			t.Fatalf("5926.1: expected non-babysat sibling #930 to stay merge-held while #931 babysit runs, got why=%q err=%v", why, err)
		}

		// Finishing the babysit round immediately wakes Stage-2 via
		// resumeDeferredPROverlapApplyForPR (before next_retry_at).
		be.endRound(bsJob.ID, "done", "", map[string]any{"pushed": false})
		ovResumed, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if ovResumed.Status != PROverlapStatusApplying || ovResumed.RunnerJobID == 0 {
			t.Fatalf("5926.1: expected Stage-2 apply immediately dispatched when babysit finished, got %+v", ovResumed)
		}
	})

	t.Run("prior_transient_deferral_does_not_expire_while_babysit_running", func(t *testing.T) {
		be := newOverlapEnv(t)
		now := time.Date(2026, 12, 23, 14, 0, 0, 0, time.UTC)
		be.setClock(now)
		be.runnerOnline()
		be.sharedLogins()

		diff := "diff --git a/internal/core/defer_prior.go b/internal/core/defer_prior.go\n" +
			"--- a/internal/core/defer_prior.go\n+++ a/internal/core/defer_prior.go\n@@ -1,2 +1,3 @@\n+var deferPrior = 1\n"
		setOverlapDiff(be, "932aaa", diff)
		setOverlapDiff(be, "933bbb", diff)
		for _, p := range []ForgePR{
			{Number: 932, Title: "PR 932 (keep)", HeadRef: "feat-932", HeadSHA: "932aaa"},
			{Number: 933, Title: "PR 933 (close)", HeadRef: "feat-933", HeadSHA: "933bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}

		pr933 := be.pr(933)
		ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, pr933.ID)
		if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
			t.Fatalf("expected 1 Stage-1 overlap job, got %+v err=%v", ovs, err)
		}
		// Take runner offline so Stage-2 takes an initial unhealthy deferral (defer_count=1).
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = 0`); err != nil {
			t.Fatal(err)
		}
		be.endRound(ovs[0].RunnerJobID, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionConsolidate, KeepPRNumber: 932, ClosePRNumber: 933,
				GoalAlignment: "consolidate", ArchitecturePlan: "fold #933 into #932", Summary: "Consolidate.",
			},
			"pushed": false,
		})
		ovOff, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
		if err != nil || ovOff.DeferCount != 1 {
			t.Fatalf("expected defer_count=1 after offline deferral, got %+v err=%v", ovOff, err)
		}

		// Runner returns and a running babysit round starts on #933.
		be.drain()
		b933 := be.start(pr933)
		rawBS, _ := json.Marshal(AgentJob{
			CLI: claudeCLI, Prompt: "fix ci", Repo: "https://github.com/me/app.git",
			Base: pr933.HeadRef, Branch: pr933.HeadRef, Push: true, Permission: AgentEditRun,
		})
		bsJob, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID,
			Input: rawBS, Source: babysitSource, SourceID: b933.ID, Timeout: babysitJobTimeout,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET job_id = ?, state = 'working', round = 1 WHERE id = ?`, bsJob.ID, b933.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, bsJob.ID); err != nil {
			t.Fatal(err)
		}

		// Advance past prReconcileApplyDeferMax from the old transient deferral:
		// dispatch sees the active babysit round before expiry and clears stale
		// defer_count so neither the row nor the merge hold expires while running.
		now = now.Add(prReconcileApplyDeferMax + 5*time.Minute)
		be.setClock(now)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()

		ovWait, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if ovWait.Status != PROverlapStatusApplying || ovWait.DeferCount != 0 {
			t.Fatalf("5926.1: active babysit round must prevent expiry from prior transient deferral, got status=%q defer_count=%d note=%q",
				ovWait.Status, ovWait.DeferCount, ovWait.OutcomeNote)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(932)); err != nil || why == "" {
			t.Fatalf("5926.1: expected #932 merge hold preserved while #933 babysit runs, got why=%q err=%v", why, err)
		}

		be.endRound(bsJob.ID, "done", "", map[string]any{"pushed": false})
		ovDone, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
		if err != nil || ovDone.RunnerJobID == 0 {
			t.Fatalf("expected Stage-2 apply dispatched on babysit finish, got %+v err=%v", ovDone, err)
		}
	})

	t.Run("stage1_waiting_on_sibling_reconcile_survives_past_assess_defer_max", func(t *testing.T) {
		be := newOverlapEnv(t)
		now := time.Date(2026, 12, 23, 16, 0, 0, 0, time.UTC)
		be.setClock(now)
		be.runnerOnline()

		diff := "diff --git a/internal/core/sibling_wait.go b/internal/core/sibling_wait.go\n" +
			"--- a/internal/core/sibling_wait.go\n+++ a/internal/core/sibling_wait.go\n@@ -1,2 +1,3 @@\n+var siblingWait = 1\n"
		setOverlapDiff(be, "934aaa", diff)
		setOverlapDiff(be, "935bbb", diff)
		setOverlapDiff(be, "936ccc", diff)

		for _, p := range []ForgePR{
			{Number: 934, Title: "PR 934", HeadRef: "feat-934", HeadSHA: "934aaa"},
			{Number: 935, Title: "PR 935", HeadRef: "feat-935", HeadSHA: "935bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		ov1 := overlapRowByPair(t, be, 934, 935)
		if ov1.RunnerJobID == 0 {
			t.Fatalf("expected active Stage-1 job for #934/#935, got %+v", ov1)
		}
		// Mark #934/#935's job running so it represents healthy in-flight work
		// (allowed up to prReconcileWorkTimeout = 45m).
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, ov1.RunnerJobID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET status = ? WHERE id = ?`, proverlap.StatusRunning, ov1.ID); err != nil {
			t.Fatal(err)
		}

		// Open #936 overlapping #934: #934/#936 defers waiting on #934/#935.
		be.pullHook("opened", ForgePR{
			Number: 936, Title: "PR 936", Author: "claude",
			Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-936", HeadRepo: "me/app", HeadSHA: "936ccc", State: "open",
		})
		be.s.Wait()

		ov2 := overlapRowByPair(t, be, 934, 936)
		if ov2.Status != PROverlapStatusDetected || ov2.RunnerJobID != 0 || ov2.DeferCount != 0 {
			t.Fatalf("c11694: expected #934/#936 deferred without burning defer_count, got status=%q job=%d defer_count=%d note=%q",
				ov2.Status, ov2.RunnerJobID, ov2.DeferCount, ov2.OutcomeNote)
		}

		// Advance 40m (past 30m prReconcileAssessDeferMax, within 45m work timeout)
		// across multiple sweeps while #934/#935 is still running.
		for range 4 {
			now = now.Add(10 * time.Minute)
			be.setClock(now)
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, now.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			be.s.CheckPROverlaps(be.ctx)
			be.s.Wait()
		}

		ov2Mid := overlapRowByPair(t, be, 934, 936)
		if ov2Mid.Status != PROverlapStatusDetected || ov2Mid.DeferCount != 0 {
			t.Fatalf("c11694: #934/#936 must not fail at 40m while sibling #934/#935 is still running, got status=%q defer_count=%d note=%q",
				ov2Mid.Status, ov2Mid.DeferCount, ov2Mid.OutcomeNote)
		}

		// Once #934/#935 finishes, #934/#936 dispatches cleanly on the next retry.
		be.endRound(ov1.RunnerJobID, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionKeepSeparate, GoalAlignment: "independent", Summary: "Keep separate.",
			},
			"pushed": false,
		})
		now = now.Add(prReconcileRetryDelay + time.Second)
		be.setClock(now)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()

		ov2After := overlapRowByPair(t, be, 934, 936)
		if ov2After.Status != PROverlapStatusQueued || ov2After.RunnerJobID == 0 {
			t.Fatalf("c11694: expected #934/#936 dispatched once sibling reconciliation finished, got status=%q job=%d note=%q",
				ov2After.Status, ov2After.RunnerJobID, ov2After.OutcomeNote)
		}
	})
}

// overlapApplyPair opens two overlapping PRs and finishes their Stage-1
// assessment with action (the first is the parent or the PR kept), after
// running before. It returns the PRs and the overlap row.
func overlapApplyPair(t *testing.T, be *bsEnv, first, second int, action string, before func(pr *PullRequest)) (a, b *PullRequest, ov *PROverlap) {
	t.Helper()
	diff := fmt.Sprintf("diff --git a/pair%d.go b/pair%d.go\n--- a/pair%d.go\n+++ b/pair%d.go\n@@ -1,2 +1,3 @@\n+var pair = 1\n", first, first, first, first)
	for _, n := range []int{first, second} {
		sha := fmt.Sprintf("%daaa", n)
		setOverlapDiff(be, sha, diff)
		p := ForgePR{Number: n, Title: fmt.Sprintf("PR %d", n), HeadRef: fmt.Sprintf("feat-%d", n), HeadSHA: sha,
			Author: "claude", BaseRef: "main", HeadRepo: "me/app", State: "open",
			Body: "🤖 Generated with [Claude Code](https://claude.com/claude-code)"}
		be.pullHook("opened", p)
		be.s.Wait()
	}
	a, b = be.pr(first), be.pr(second)
	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, b.ID)
	if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
		t.Fatalf("expected 1 Stage-1 overlap job, got %+v err=%v", ovs, err)
	}
	if before != nil {
		before(b)
	}
	dec := PROverlapDecision{Action: action, GoalAlignment: "g", ArchitecturePlan: "p", Summary: "s"}
	if action == PROverlapActionStack {
		dec.ParentPRNumber, dec.ChildPRNumber = first, second
	} else {
		dec.KeepPRNumber, dec.ClosePRNumber = first, second
	}
	be.endRound(ovs[0].RunnerJobID, "done", "", map[string]any{"structured": dec, "pushed": false})
	ov, err = be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil || ov.Status != PROverlapStatusApplying || ov.Stage != proverlap.StageApply {
		t.Fatalf("expected a Stage-2 apply, got %+v err=%v", ov, err)
	}
	return a, b, ov
}

// failingCIRound starts a babysit on pr with failing CI and returns the job of
// the round it sends.
func failingCIRound(t *testing.T, be *bsEnv, pr *PullRequest) int64 {
	t.Helper()
	be.drain()
	be.start(pr)
	be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / backend", State: CheckFailed})
	be.poll()
	be.s.babysitStep(be.ctx, pr.ID, true)
	be.s.Wait()
	be.setClock(be.clockNow().Add(faultRerunSettle))
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ? WHERE last_seen_at IS NOT NULL`, be.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr.ID, true)
	be.s.Wait()
	return roundJobOf(t, be, pr)
}

func roundJobOf(t *testing.T, be *bsEnv, pr *PullRequest) int64 {
	t.Helper()
	b, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr.ID)
	if err != nil || b == nil {
		t.Fatalf("latestBabysit: %+v err=%v", b, err)
	}
	return b.JobID
}

func overlapExec(t *testing.T, be *bsEnv, q string, args ...any) {
	t.Helper()
	if _, err := be.s.db.W.ExecContext(be.ctx, q, args...); err != nil {
		t.Fatal(err)
	}
}

// Audit 5961.1: a push on the same base while Stage-2 is queued or deferred
// keeps the approved plan instead of starting over at Stage-1.
func TestPROverlapPushKeepsUnclaimedStage2Apply(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	be.sharedLogins()
	_, _, ov := overlapApplyPair(t, be, 930, 931, PROverlapActionConsolidate, nil)
	if ov.RunnerJobID == 0 {
		t.Fatalf("expected a queued Stage-2 job, got %+v", ov)
	}
	push := func(sha string) *PROverlap {
		setOverlapDiff(be, sha, "diff --git a/pair930.go b/pair930.go\n--- a/pair930.go\n+++ b/pair930.go\n@@ -1,2 +1,3 @@\n+var pair = 2\n")
		be.pullHook("synchronize", ForgePR{Number: 930, Title: "PR 930", HeadRef: "feat-930", HeadSHA: sha,
			Author: "claude", BaseRef: "main", HeadRepo: "me/app", State: "open",
			Body: "🤖 Generated with [Claude Code](https://claude.com/claude-code)"})
		be.s.Wait()
		got, err := be.s.GetPROverlap(be.ctx, be.admin, ov.ID)
		if err != nil || got.Status != PROverlapStatusApplying || got.Stage != proverlap.StageApply ||
			got.Action != PROverlapActionConsolidate || got.Attempts != ov.Attempts || got.LowHeadSHA != sha {
			t.Fatalf("push %s: Stage-2 plan not kept: %+v err=%v", sha, got, err)
		}
		return got
	}
	if got := push("930bbb"); got.RunnerJobID != ov.RunnerJobID {
		t.Fatalf("queued Stage-2 job replaced: %d -> %d", ov.RunnerJobID, got.RunnerJobID)
	}
	// Deferred: no job, backing off.
	overlapExec(t, be, `UPDATE runner_jobs SET state = 'cancelled' WHERE id = ?`, ov.RunnerJobID)
	overlapExec(t, be, `UPDATE pr_overlaps SET runner_job_id = NULL, next_retry_at = ? WHERE id = ?`, be.clockNow().Add(time.Hour).UnixMilli(), ov.ID)
	if got := push("930ccc"); got.RunnerJobID != 0 {
		t.Fatalf("a push cut the backoff short: %+v", got)
	}
}

// Audit 5961.2: a round whose finish event was missed doesn't queue the next
// round ahead of the Stage-2 apply that waited for it.
func TestPROverlapMissedRoundFinishDispatchesStage2First(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	var round int64
	_, child, ov := overlapApplyPair(t, be, 932, 933, PROverlapActionStack, func(child *PullRequest) {
		if round = failingCIRound(t, be, child); round == 0 {
			t.Fatal("no babysit round")
		}
		overlapExec(t, be, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, round)
	})
	if ov.RunnerJobID != 0 {
		t.Fatalf("expected Stage-2 deferred behind the running round, got %+v", ov)
	}
	overlapExec(t, be, `UPDATE runner_jobs SET state = 'done', result = '{"pushed":false}' WHERE id = ?`, round)
	be.s.babysitStep(be.ctx, child.ID, false)
	be.s.Wait()
	got, err := be.s.GetPROverlap(be.ctx, be.admin, ov.ID)
	if err != nil || got.RunnerJobID == 0 {
		t.Fatalf("deferred Stage-2 apply not dispatched: %+v err=%v", got, err)
	}
	if next := roundJobOf(t, be, child); next != 0 && next < got.RunnerJobID {
		t.Fatalf("round %d queued ahead of Stage-2 apply %d", next, got.RunnerJobID)
	}
}

// Audit 5961.3: in the gap where a Stage-2 apply has no job yet, a babysit
// step either gives it one before queuing its round, or waits.
func TestPROverlapRoundInStage2GapQueuesBehindApply(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	_, child, ov := overlapApplyPair(t, be, 934, 935, PROverlapActionStack, nil)
	overlapExec(t, be, `UPDATE runner_jobs SET state = 'cancelled' WHERE id = ?`, ov.RunnerJobID)
	overlapExec(t, be, `UPDATE pr_overlaps SET runner_job_id = NULL, next_retry_at = NULL WHERE id = ?`, ov.ID)

	// Another goroutine is dispatching it: the round waits.
	unlock := be.s.overlapLocks.lock(ov.ID)
	if job := failingCIRound(t, be, child); job != 0 {
		unlock()
		t.Fatalf("round %d queued while the Stage-2 dispatch was in flight", job)
	}
	unlock()

	be.s.babysitStep(be.ctx, child.ID, true)
	be.s.Wait()
	got, err := be.s.GetPROverlap(be.ctx, be.admin, ov.ID)
	if err != nil || got.RunnerJobID == 0 {
		t.Fatalf("Stage-2 apply has no job: %+v err=%v", got, err)
	}
	if job := roundJobOf(t, be, child); job <= got.RunnerJobID {
		t.Fatalf("want a round queued behind Stage-2 apply %d, got %d", got.RunnerJobID, job)
	}
}

// A consolidation waiting for one PR's running round holds new pushes on BOTH
// gated PRs: the sibling (so the two don't alternate and starve Stage-2) and
// the PR itself (so a second push such as an approved held edit cannot enqueue
// on top of the running round while Stage-2 waits for it, c11873). Once that
// running round finishes, Stage-2 dispatches and the gate clears.
func TestPROverlapDeferredConsolidateHoldsSiblingPush(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	be.sharedLogins()
	var round int64
	keep, closing, ov := overlapApplyPair(t, be, 936, 937, PROverlapActionConsolidate, func(closing *PullRequest) {
		round = failingCIRound(t, be, be.pr(936))
		if round == 0 {
			t.Fatal("no babysit round")
		}
		overlapExec(t, be, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, round)
	})
	if ov.RunnerJobID != 0 {
		t.Fatalf("expected Stage-2 deferred behind the running round, got %+v", ov)
	}
	if wait := be.s.holdPushForPROverlapApply(be.ctx, closing.ID); wait != prOverlapWait(keep.Number) {
		t.Fatalf("sibling push wait = %q", wait)
	}
	// c11873: a new push on the PR whose own round is running must also wait
	// while Stage-2 is deferred behind that running round.
	if wait := be.s.holdPushForPROverlapApply(be.ctx, keep.ID); wait != prOverlapWait(closing.Number) {
		t.Fatalf("own new-push wait = %q, want %q", wait, prOverlapWait(closing.Number))
	}
	// Behavioral check: an approved held edit on keep must NOT enqueue a
	// babysit_held push job while keep's round is running and Stage-2 waits.
	bKeep, err := be.s.activeBabysit(be.ctx, be.s.db.R, keep.ID)
	if err != nil || bKeep == nil || len(bKeep.Rounds) == 0 {
		t.Fatalf("activeBabysit(keep): %+v err=%v", bKeep, err)
	}
	bKeep.Rounds[len(bKeep.Rounds)-1].Held = &HeldEdit{
		State: heldAsked,
		Files: []string{"Makefile"},
		Patch: "diff --git a/Makefile b/Makefile\n--- a/Makefile\n+++ b/Makefile\n@@ -1 +1 @@\n-a\n+b\n",
	}
	be.s.applyHeld(be.ctx, bKeep, keep, &bKeep.Rounds[len(bKeep.Rounds)-1], true)
	if h := bKeep.Rounds[len(bKeep.Rounds)-1].Held; h.State != heldAsked || h.Job != 0 {
		t.Fatalf("c11873: applyHeld on keep enqueued a push while Stage-2 waited on keep's running round: %+v", h)
	}

	// Once keep's running round ends, holding dispatches Stage-2 and allows a
	// new push to queue behind it.
	overlapExec(t, be, `UPDATE runner_jobs SET state = 'done', result = '{"pushed":false}' WHERE id = ?`, round)
	if wait := be.s.holdPushForPROverlapApply(be.ctx, keep.ID); wait != "" {
		t.Fatalf("push wait after running round ended = %q", wait)
	}
	got, err := be.s.GetPROverlap(be.ctx, be.admin, ov.ID)
	if err != nil || got.RunnerJobID == 0 {
		t.Fatalf("expected Stage-2 apply dispatched once running round ended, got %+v err=%v", got, err)
	}
}

// Claim-time mutual exclusion also gates babysit_held push jobs whose babysit
// row was ended by restart-resume (resumeEnded), matching hasActiveBabysitHeldJob.
func TestPROverlapClaimGatesResumedEndedHeldPush(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	_, child, ov := overlapApplyPair(t, be, 944, 945, PROverlapActionStack, nil)
	if ov.RunnerJobID == 0 {
		t.Fatalf("expected queued Stage-2 apply job, got %+v", ov)
	}
	be.start(child)
	b, err := be.s.activeBabysit(be.ctx, be.s.db.R, child.ID)
	if err != nil || b == nil {
		t.Fatalf("activeBabysit: %+v err=%v", b, err)
	}
	// Mark babysit ended (as on restart-resume) while a babysit_held push job is active.
	overlapExec(t, be, `UPDATE babysits SET ended_at = ?, state = ?, end_reason = ? WHERE id = ?`,
		be.clockNow().UnixMilli(), BabysitStopped, resumeEnded, b.ID)
	heldJob, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: be.admin.User.ID,
		Input:  json.RawMessage(`{"cli":"claude","prompt":"apply","repo":"https://git.example.com/me/app.git","branch":"feat-945","push":true}`),
		Source: babysitHeldSource, SourceID: b.ID, Timeout: 600, ProjectID: be.p.ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stage-2 running -> queued babysit_held job on ended babysit is deferred.
	overlapExec(t, be, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, ov.RunnerJobID)
	if prID, deferring := be.s.babysitJobOverlapApplyQ(be.ctx, be.s.db.R, heldJob.ID); !deferring || prID != child.ID {
		t.Fatalf("babysitJobOverlapApplyQ(resumeEnded heldJob) = (%d, %v), want (%d, true)", prID, deferring, child.ID)
	}

	// Stage-2 queued, babysit_held running -> queued Stage-2 is deferred.
	overlapExec(t, be, `UPDATE runner_jobs SET state = 'queued' WHERE id = ?`, ov.RunnerJobID)
	overlapExec(t, be, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, heldJob.ID)
	if prID, deferring := be.s.reconcileJobBabysitPushQ(be.ctx, be.s.db.R, ov.RunnerJobID); !deferring || prID != child.ID {
		t.Fatalf("reconcileJobBabysitPushQ(resumeEnded heldJob) = (%d, %v), want (%d, true)", prID, deferring, child.ID)
	}
}

// A commit pushed while Stage-2 waited in the queue is in the branches the run
// clones: claiming records it, so finishing doesn't re-run the apply for it.
func TestPROverlapStage2ClaimRecordsHeads(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	parent, _, ov := overlapApplyPair(t, be, 938, 939, PROverlapActionStack, nil)
	runners, err := be.s.ownerRunners(be.ctx, be.admin.User.ID)
	if err != nil || len(runners) == 0 || ov.RunnerJobID == 0 {
		t.Fatalf("runners=%d err=%v ov=%+v", len(runners), err, ov)
	}
	overlapExec(t, be, `UPDATE pull_requests SET head_sha = '938bbb' WHERE id = ?`, parent.ID)
	claimed, err := be.s.claimRunnerJob(be.ctx, be.admin, runners[0], nil)
	if err != nil || claimed == nil || claimed.ID != ov.RunnerJobID {
		t.Fatalf("claimed %+v err=%v, want %d", claimed, err, ov.RunnerJobID)
	}
	got, err := be.s.GetPROverlap(be.ctx, be.admin, ov.ID)
	if err != nil || got.LowHeadSHA != "938bbb" {
		t.Fatalf("parent head not recorded at claim: %+v err=%v", got, err)
	}
}

// Audit 5966.1: a dispatch that returns without giving an owed Stage-2 apply a
// job (here its CAS loses to a head change) holds the push, whatever wait note
// the row was left with. One parked for another reason, or in a project that
// reconciles no more, doesn't.
func TestPROverlapUndispatchedStage2ApplyHoldsPush(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	parent, child, ov := overlapApplyPair(t, be, 940, 941, PROverlapActionStack, nil)
	overlapExec(t, be, `UPDATE runner_jobs SET state = 'cancelled' WHERE id = ?`, ov.RunnerJobID)
	gap := func(note string, retry any) {
		overlapExec(t, be, `UPDATE pr_overlaps SET runner_job_id = NULL, outcome_note = ?, next_retry_at = ? WHERE id = ?`, note, retry, ov.ID)
	}
	moves := 0
	be.s.overlapBeforeDispatchCommitHook = func(overlapID, _ int64) {
		moves++
		overlapExec(t, be, `UPDATE pr_overlaps SET low_head_sha = ? WHERE id = ?`, fmt.Sprint("moved", moves), overlapID)
	}
	defer func() { be.s.overlapBeforeDispatchCommitHook = nil }()

	for _, tc := range []struct {
		name, note string
		retry      any
	}{
		{"never deferred", "", nil},
		{"retry due", "no runner", be.clockNow().Add(-time.Minute).UnixMilli()},
		{"ended babysit push", prOverlapWaitBabysitPrefix + " #1 on #941", be.clockNow().Add(time.Minute).UnixMilli()},
	} {
		gap(tc.note, tc.retry)
		before := moves
		if wait := be.s.holdPushForPROverlapApply(be.ctx, child.ID); wait != prOverlapWait(parent.Number) {
			t.Fatalf("%s: push wait = %q", tc.name, wait)
		}
		if moves == before {
			t.Fatalf("%s: dispatch never reached its commit", tc.name)
		}
	}

	gap("no runner", be.clockNow().Add(time.Hour).UnixMilli())
	if wait := be.s.holdPushForPROverlapApply(be.ctx, child.ID); wait != "" {
		t.Fatalf("parked apply held the push: %q", wait)
	}

	gap("", nil)
	overlapExec(t, be, `DELETE FROM project_repos`)
	if wait := be.s.holdPushForPROverlapApply(be.ctx, child.ID); wait != "" {
		t.Fatalf("detached repository held the push: %q", wait)
	}
	if err := be.s.dispatchPROverlapReconcile(be.ctx, ov.ID); err != nil {
		t.Fatalf("dispatch for a detached repository: %v", err)
	}
}

// Audit 5966.2: a push gate that can't be read is closed, when a push is
// queued and when a runner claims one.
func TestPROverlapUnreadablePushGatesHold(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	var round int64
	_, child, ov := overlapApplyPair(t, be, 942, 943, PROverlapActionStack, func(child *PullRequest) {
		if round = failingCIRound(t, be, child); round == 0 {
			t.Fatal("no babysit round")
		}
	})
	if ov.RunnerJobID == 0 {
		t.Fatalf("expected a queued Stage-2 job, got %+v", ov)
	}

	restore := be.breakTable("pr_overlaps")
	wait := be.s.holdPushForPROverlapApply(be.ctx, child.ID)
	_, roundHeld := be.s.babysitJobOverlapApplyQ(be.ctx, be.s.db.R, round)
	_, applyHeld := be.s.reconcileJobBabysitPushQ(be.ctx, be.s.db.R, ov.RunnerJobID)
	restore()
	if wait != prOverlapWait(0) || !roundHeld || !applyHeld {
		t.Fatalf("unreadable overlaps: wait=%q round held=%v apply held=%v", wait, roundHeld, applyHeld)
	}

	restore = be.breakTable("babysits")
	_, err := be.s.blockingBabysitPushForOverlap(be.ctx, []*PullRequest{child})
	restore()
	if err == nil {
		t.Fatal("an unreadable babysit read as no running push")
	}

	old := lookupRunnerJob
	defer func() { lookupRunnerJob = old }()
	lookupRunnerJob = func(context.Context, *Service, int64) (*RunnerJob, error) { return nil, errors.New("database is gone") }
	if _, err := be.s.blockingBabysitPushForOverlap(be.ctx, []*PullRequest{child}); err == nil {
		t.Fatal("an unreadable job read as no running push")
	}
}
