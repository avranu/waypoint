package core

import (
	"encoding/json"
	"strings"
	"testing"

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
	b906After, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr906.ID)
	if err != nil || b906After == nil || b906After.JobID == 0 || isPROverlapWait(b906After.Wait) {
		t.Fatalf("5831.15: expected target #906 babysitter to resume after Stage-2 apply finished, got %+v err=%v", b906After, err)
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

	// 5831.10 + 5831.11: Also verify Stage-2 dispatch withdraws a queued babysit
	// round with the applying-changes message and babysit re-issues after Stage-2.
	// Reset Stage-2 to deferred (runner_job_id NULL) and queue a fresh babysit
	// round on #908, then call dispatchPROverlapReconcile directly.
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
	if err := be.s.dispatchPROverlapReconcile(be.ctx, ovs[0].ID); err != nil {
		t.Fatal(err)
	}
	var bsState, bsErr string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state, coalesce(error, '') FROM runner_jobs WHERE id = ?`, queuedBSJobID).Scan(&bsState, &bsErr); err != nil {
		t.Fatal(err)
	}
	if bsState != "cancelled" || !strings.Contains(bsErr, "PR overlap reconciliation with #907 is applying changes") {
		t.Fatalf("5831.10: expected queued babysit round withdrawn for Stage-2 apply, got state=%q err=%q", bsState, bsErr)
	}
	ovDispatched, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil || ovDispatched.RunnerJobID == 0 {
		t.Fatalf("expected Stage-2 apply job dispatched after withdrawing queued babysit round, got %+v err=%v", ovDispatched, err)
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

// Audit 5831.14 + 5831.22:
//   - ActionConsolidate (including keep_pr_id fallback when target_pr_id is NULL)
//     gates keepPR while Stage-2 apply is running and does not block closePR.
//   - A parent-branch push during running Stage-2 ActionStack apply is safely
//     detected on completion and re-queues Stage-2 on fresh heads.
func TestPROverlapConsolidateKeepPRTargetAndParentPushDuringApply(t *testing.T) {
	t.Run("consolidate_keep_pr_id_fallback", func(t *testing.T) {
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
		// target_pr_id is NULL and keep_pr_id = pr910.ID.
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
		if active, _ := be.s.activePROverlapApplyFor(be.ctx, pr911.ID); active != nil {
			t.Fatalf("5831.14: expected closePR #911 not blocked by keepPR's apply gate, got %+v", active)
		}
	})

	t.Run("parent_push_during_running_stack_apply_requeues_cleanly", func(t *testing.T) {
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
		// Stage-2 finishes without pushing -> completion-time head check must
		// detect parent's new SHA and re-queue Stage-2 on fresh heads!
		be.endRound(stage2JobID, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionStack, ParentPRNumber: 912, ChildPRNumber: 913,
				GoalAlignment: "stack", ArchitecturePlan: "stack #913 onto #912", Summary: "Stack.",
				ImplementedOnBranch: "feat-913", ConflictsResolved: true,
			},
			"pushed": false,
		})
		after, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if after.Status != PROverlapStatusApplying || after.Stage != proverlap.StageApply || after.LowHeadSHA != "912ccc" || after.RunnerJobID == 0 || after.RunnerJobID == stage2JobID {
			t.Fatalf("5831.22: expected Stage-2 apply to re-queue on parent's fresh SHA 912ccc, got %+v", after)
		}
	})
}
