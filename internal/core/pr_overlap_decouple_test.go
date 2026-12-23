package core

import (
	"encoding/json"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

// WP-2735: While PR overlap reconciliation is in Stage-1 assessment
// (detected/queued/running, strictly read-only), own-PR CI babysitting must NOT
// be blocked or withdrawn, while merge readiness remains gated until the
// overlap resolves.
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
	// Advance past flake-rerun settle window (keeping runner online) -> rerun
	// still fails, so babysitter dispatches a real round.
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

	// 3. Merge readiness MUST remain strictly gated while Stage-1 overlap
	// assessment is active, even after CI turns green.
	be.endRound(roundJobID, "done", "", map[string]any{"pushed": false})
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
// on the PR must still trigger normal babysit rounds (including early rounds
// while CI is still running), while merge readiness remains gated.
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
	// Claim the audit job for PR #903 using the audit runner box.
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
			// Finish any other PR's audit cleanly so #903's audit is claimed next.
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

	// Merge readiness remains gated on the overlap.
	rd, err := be.s.readinessFor(be.ctx, be.pr(903), true)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !strings.Contains(strings.Join(rd.Reasons, "; "), "PR overlap reconciliation") {
		t.Fatalf("expected merge readiness to stay gated by overlap, got ready=%v reasons=%v", rd.Ready, rd.Reasons)
	}
}

// WP-2735: During an active Stage-2 apply job (ActionStack: parent #905, child
// #906), only the mutated target branch (#906) defers/withdraws babysit rounds
// and held-edit pushes, while the non-target parent branch (#905) can continue
// fixing its own failing CI checks. Claim-time mutual exclusion also prevents
// concurrent execution of a babysit push and a Stage-2 apply push on #906.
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
	// apply job targets #906 only.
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

	// A. Non-target parent PR (#905) has failing CI -> its babysitter MUST NOT
	// be blocked by child #906's Stage-2 apply job (flake rerun first, then round).
	be.drain()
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
		t.Fatalf("expected parent PR #905 babysit to dispatch during child #906 Stage-2 apply, got %+v err=%v", b905, err)
	}
	if isPROverlapWait(b905.Wait) {
		t.Fatalf("parent PR #905 must not wait on child's Stage-2 apply, got %q", b905.Wait)
	}

	// B. Target child PR (#906) has failing CI -> its babysitter MUST defer
	// while Stage-2 apply is active on #906's branch.
	be.start(pr906)
	be.sg.setChecks(pr906.HeadSHA, CommitCheck{Name: "ci / backend", State: CheckFailed})
	be.poll()
	be.s.babysitStep(be.ctx, pr906.ID, true)
	be.s.Wait()
	b906, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr906.ID)
	if err != nil || b906 == nil {
		t.Fatalf("latestBabysit #906: %v", err)
	}
	if b906.JobID != 0 {
		t.Fatalf("expected target PR #906 babysit to defer during active Stage-2 apply, but dispatched job %d", b906.JobID)
	}
	if !strings.Contains(b906.Wait, "waiting for PR overlap reconciliation with #905") {
		t.Fatalf("expected target PR #906 wait about PR overlap reconciliation with #905, got %q", b906.Wait)
	}

	// C. Claim-time mutual exclusion on #906:
	// Cancel #905's queued babysit job so only #906 jobs compete for claims.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'cancelled' WHERE id = ?`, b905.JobID); err != nil {
		t.Fatal(err)
	}
	// Seed a queued babysit round on #906 (simulating an enqueue race) while
	// Stage-2 apply job is running on #906 -> claimRunnerJob must NOT claim #906's
	// babysit round.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, stage2JobID); err != nil {
		t.Fatal(err)
	}
	rawBS, _ := json.Marshal(AgentJob{
		CLI: claudeCLI, Prompt: "fix ci", Repo: "https://github.com/me/app.git",
		Base: pr906.HeadRef, Branch: pr906.HeadRef, Push: true, Permission: AgentEditRun,
	})
	raceBSJob, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID,
		Input: rawBS, Source: babysitSource, SourceID: b906.ID, Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET job_id = ? WHERE id = ?`, raceBSJob.ID, b906.ID); err != nil {
		t.Fatal(err)
	}
	claimed, err := be.s.claimRunnerJob(be.ctx, be.admin, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if claimed != nil && claimed.ID == raceBSJob.ID {
		t.Fatalf("claimRunnerJob claimed #906 babysit push job %d while Stage-2 apply job %d was running on #906", raceBSJob.ID, stage2JobID)
	}
	be.s.Wait()

	// Reverse direction: if a babysit round is already running on #906 and a
	// Stage-2 apply job targeting #906 is queued, claimRunnerJob must NOT claim
	// the Stage-2 apply job until the running babysit round finishes.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, raceBSJob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET job_id = ? WHERE id = ?`, raceBSJob.ID, b906.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'queued', runner_id = NULL, runner_name = '', started_at = NULL WHERE id = ?`, stage2JobID); err != nil {
		t.Fatal(err)
	}
	claimed2, err := be.s.claimRunnerJob(be.ctx, be.admin, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if claimed2 != nil && claimed2.ID == stage2JobID {
		t.Fatalf("claimRunnerJob claimed Stage-2 apply job %d while babysit job %d was running on #906", stage2JobID, raceBSJob.ID)
	}
	// Verify queuedWhy explains the Stage-2 deferral clearly.
	stage2Info, err := scanJob(be.s.db.R.QueryRowContext(be.ctx, `SELECT `+jobCols+` FROM runner_jobs j LEFT JOIN users cu ON cu.id = j.created_by WHERE j.id = ?`, stage2JobID))
	if err != nil {
		t.Fatal(err)
	}
	if why := be.s.queuedWhy(be.ctx, stage2Info); !strings.Contains(why, "active babysit job pushing") {
		t.Fatalf("expected queuedWhy to explain active babysit push deferral, got %q", why)
	}

	// Once the running babysit round finishes, claimRunnerJob CAN claim Stage-2 apply.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'done' WHERE id = ?`, raceBSJob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET job_id = NULL WHERE id = ?`, b906.ID); err != nil {
		t.Fatal(err)
	}
	claimed3, err := be.s.claimRunnerJob(be.ctx, be.admin, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if claimed3 == nil || claimed3.ID != stage2JobID {
		t.Fatalf("expected claimRunnerJob to claim Stage-2 apply job %d after babysit finished, got %+v", stage2JobID, claimed3)
	}
}
