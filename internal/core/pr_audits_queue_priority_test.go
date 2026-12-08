package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestQueuedPRAuditHoldsPastQueueWaitWhileGatewayDraining verifies that a
// queued PR audit on gateway/audit does not expire from auditGoingErr after
// auditQueueWait (15m) while an online runner is actively draining
// gateway/audit jobs, preventing armed PR babysitters from falsely re-parking
// in needs_person, while still failing open once no gateway audits are
// actively draining, the runner goes offline, or auditWaitMax elapses (WP-2229).
func TestQueuedPRAuditHoldsPastQueueWaitWhileGatewayDraining(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	box := be.runner(be.admin, "legba", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
	})
	be.auditOn()
	pr := be.openMine()
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.start(be.pr(7))

	// First-head audit completes with a high finding.
	be.endAudit(box, "done", [2]string{"high", "Nil pointer dereference"})
	firstAuditID := be.auditID()

	// Push fix commit and mark the finding fixed as an agent -> queues a
	// verifying follow-up PR audit on gateway/audit.
	be.setClock(be.clockNow().Add(time.Minute))
	be.env.poll(be.admin, box, RunnerPoll{})
	be.pushMine("8888888bbbb")
	agentActor := *be.admin
	agentActor.Agent = "anthropic/sonnet"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(firstAuditID) + ".1"}, State: "fixed", Note: "guarded nil pointer",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.ci("8888888bbbb", CheckSuccess)

	verifyingID := be.auditID()
	if verifyingID == firstAuditID {
		t.Fatalf("expected verifying follow-up audit to be queued after agent fix mark")
	}

	// Simulate another gateway/audit job actively running on legba while the
	// verifying PR audit stays queued behind it.
	gwRaw, _ := json.Marshal(AgentJob{CLI: GatewayCLI, Model: gatewayAuditModel, Prompt: "other audit", Repo: "https://x.test/a/b.git"})
	activeJob := be.enqueue(be.admin, RunnerJobInput{Kind: JobAudit, Input: gwRaw})
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'running', runner_id = %d, runner_name = 'legba', started_at = %d WHERE id = %d`,
		box.ID, be.s.nowMS(), activeJob.ID))

	// Advance clock past auditQueueWait (20m) while keeping legba online.
	be.setClock(be.clockNow().Add(auditQueueWait + 5*time.Minute))
	be.exec(fmt.Sprintf(`UPDATE runners SET last_seen_at = %d, online = 1 WHERE id = %d`, be.s.nowMS(), box.ID))

	// 1. auditGoingErr and auditGoingExceptFootprint must still treat the
	// queued verifying audit as holding.
	goingID, going, err := be.s.auditGoingErr(be.ctx, pr.ID)
	if err != nil || !going || goingID != verifyingID {
		t.Fatalf("auditGoingErr after %s while gateway draining = (%d, %v, %v), want (%d, true, nil)",
			auditQueueWait+5*time.Minute, goingID, going, err, verifyingID)
	}
	goingNoFP, okNoFP, err := be.s.auditGoingExceptFootprint(be.ctx, pr.ID)
	if err != nil || !okNoFP || goingNoFP != verifyingID {
		t.Fatalf("auditGoingExceptFootprint = (%d, %v, %v), want (%d, true, nil)", goingNoFP, okNoFP, err, verifyingID)
	}

	// 2. auditDeadline must return a future re-check time, not an expired timestamp.
	dl, err := be.s.auditDeadline(be.ctx, verifyingID)
	if err != nil || dl == nil || !dl.After(be.clockNow()) {
		t.Fatalf("auditDeadline = %v (%v), want future recheck after %v", dl, err, be.clockNow())
	}

	// 3. PRReadiness and babysitStep must keep waiting on the queued audit
	// rather than re-parking the babysitter in needs_person.
	rd, err := be.s.PRReadiness(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rd.Reasons) == 0 || !strings.Contains(rd.Reasons[0], fmt.Sprintf("waiting for audit #%d", verifyingID)) {
		t.Fatalf("PRReadiness reasons = %v, want waiting for audit #%d", rd.Reasons, verifyingID)
	}
	be.step()
	if b := be.babysit(); b.State != BabysitWaitingReview {
		t.Fatalf("babysit state = %s (%q), want %s while verifying audit is actively queued", b.State, b.Wait, BabysitWaitingReview)
	}

	// 4. Hard upper bound: past auditWaitMax, even active draining stops holding.
	be.setClock(be.clockNow().Add(auditWaitMax))
	be.exec(fmt.Sprintf(`UPDATE runners SET last_seen_at = %d, online = 1 WHERE id = %d`, be.s.nowMS(), box.ID))
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET started_at = %d WHERE id = %d`, be.s.nowMS()-int64(time.Minute/time.Millisecond), activeJob.ID))
	if id, stillGoing, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || stillGoing {
		t.Fatalf("auditGoingErr past auditWaitMax = (%d, %v, %v), want (0, false, nil)", id, stillGoing, err)
	}

	// Reset clock back to +20m to verify fail-open when runner goes offline or
	// when no gateway audit is actively running.
	be.setClock(be.clockNow().Add(-auditWaitMax))
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET started_at = %d WHERE id = %d`, be.s.nowMS()-int64(time.Minute/time.Millisecond), activeJob.ID))

	// 5. Runner offline (> runnerOnlineFor) -> fails open.
	be.exec(fmt.Sprintf(`UPDATE runners SET last_seen_at = %d, online = 0 WHERE id = %d`,
		be.s.nowMS()-runnerOnlineFor.Milliseconds()-1000, box.ID))
	if id, stillGoing, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || stillGoing {
		t.Fatalf("auditGoingErr with offline runner = (%d, %v, %v), want (0, false, nil)", id, stillGoing, err)
	}

	// 6. Runner online and gateway audit running, but runner cannot take the
	// queued job (e.g. disallowed dir via runnerCanTake) -> fails open.
	be.exec(fmt.Sprintf(`UPDATE runners SET last_seen_at = %d, online = 1 WHERE id = %d`, be.s.nowMS(), box.ID))
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET dir = '/restricted' WHERE source = 'audit' AND source_id = %d`, verifyingID))
	if id, stillGoing, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || stillGoing {
		t.Fatalf("auditGoingErr when runnerCanTake rejects queued job = (%d, %v, %v), want (0, false, nil)", id, stillGoing, err)
	}
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET dir = '' WHERE source = 'audit' AND source_id = %d`, verifyingID))

	// 7. Runner online again, but active gateway audit finished (0 draining) -> fails open.
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'done', finished_at = %d WHERE id = %d`, be.s.nowMS(), activeJob.ID))
	if id, stillGoing, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || stillGoing {
		t.Fatalf("auditGoingErr with no running gateway audit = (%d, %v, %v), want (0, false, nil)", id, stillGoing, err)
	}
}

// TestQueuedPRAuditActiveQueueVsNonAuditBusyRunner verifies that a queued
// non-gateway PR audit holds past auditQueueWait while the online runner is
// actively running another audit on the same CLI, but still fails open when
// the runner is only busy with a non-audit job (WP-356, WP-2229).
func TestQueuedPRAuditActiveQueueVsNonAuditBusyRunner(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.auditBox()
	be.auditOn()
	pr := be.openMine()
	auditID := be.auditID()

	// Enqueue a running cursor audit on box, advance > 15m while keeping box online.
	cursorAuditRaw, _ := json.Marshal(AgentJob{CLI: "cursor", Model: "grok-4.7-high", Prompt: "other", Repo: "https://x.test/a/b.git"})
	otherAudit := be.enqueue(be.admin, RunnerJobInput{Kind: JobAudit, Input: cursorAuditRaw})
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'running', runner_id = %d, runner_name = 'box', started_at = %d WHERE id = %d`,
		box.ID, be.s.nowMS(), otherAudit.ID))

	be.setClock(be.clockNow().Add(auditQueueWait + 5*time.Minute))
	be.exec(fmt.Sprintf(`UPDATE runners SET last_seen_at = %d, online = 1 WHERE id = %d`, be.s.nowMS(), box.ID))

	if id, going, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || !going || id != auditID {
		t.Fatalf("auditGoingErr while same-CLI audit draining = (%d, %v, %v), want (%d, true, nil)", id, going, err, auditID)
	}

	// Replace the running job with a non-audit job (e.g. a babysit round / command):
	// fail-open must still release the queued audit after auditQueueWait.
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'done', finished_at = %d WHERE id = %d`, be.s.nowMS(), otherAudit.ID))
	nonAudit := be.enqueue(be.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("make test", "/work")})
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'running', runner_id = %d, runner_name = 'box', started_at = %d WHERE id = %d`,
		box.ID, be.s.nowMS(), nonAudit.ID))

	if id, going, err := be.s.auditGoingErr(be.ctx, pr.ID); err != nil || going {
		t.Fatalf("auditGoingErr when runner only runs non-audit job = (%d, %v, %v), want (0, false, nil)", id, going, err)
	}
}

// TestBabysitWakesWhenQueuedVerifyingAuditStartsAndFinishes verifies that if a
// babysitter fell into needs_person because its verifying audit expired while
// no runner was draining, claiming the queued audit wakes the babysitter back
// to watching, and finishing it cleanly allows the PR to proceed (WP-2229).
func TestBabysitWakesWhenQueuedVerifyingAuditStartsAndFinishes(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	box := be.runner(be.admin, "legba", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
	})
	be.auditOn()
	pr := be.openMine()
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.start(be.pr(7))

	be.endAudit(box, "done", [2]string{"high", "Race condition"})
	firstAuditID := be.auditID()

	be.setClock(be.clockNow().Add(time.Minute))
	be.env.poll(be.admin, box, RunnerPoll{})
	be.pushMine("8888888bbbb")
	agentActor := *be.admin
	agentActor.Agent = "anthropic/sonnet"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(firstAuditID) + ".1"}, State: "fixed", Note: "added mutex",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.ci("8888888bbbb", CheckSuccess)
	verifyingID := be.auditID()

	// Runner goes offline for > 15m (no draining) -> fail-open -> babysit enters needs_person.
	be.setClock(be.clockNow().Add(auditQueueWait + 5*time.Minute))
	be.step()
	if b := be.babysit(); b.State != BabysitNeedsPerson {
		t.Fatalf("babysit after offline queue expiry = %s (%q), want %s", b.State, b.Wait, BabysitNeedsPerson)
	}

	// Runner comes back online and claims the queued verifying audit ->
	// babysitter must wake cleanly back to waiting_review while the audit runs.
	claim := be.takeAudit(box)
	be.s.Wait()
	if b := be.babysit(); b.State != BabysitWaitingReview || !strings.Contains(b.Wait, fmt.Sprintf("audit #%d", verifyingID)) {
		t.Fatalf("babysit after runner claimed queued audit = %s (%q), want %s for audit #%d", b.State, b.Wait, BabysitWaitingReview, verifyingID)
	}

	// Verifying audit finishes clean -> PR merges cleanly.
	be.finishAudit(claim, "done")
	be.s.Wait()
	if cur := be.pr(7); cur.State != "merged" {
		t.Fatalf("PR state after verifying audit finished clean = %s, want merged", cur.State)
	}
}

// TestClaimPrioritizesArmedAndOpenPRAuditsOverPrePRBranchAudits verifies that
// runners claim queued gateway/audit jobs in strict priority order:
//  1. Armed open/draft PR audits (merge-blocking)
//  2. Unarmed open/draft PR audits
//  3. Pre-PR branch audits and closed/merged PR audits (FIFO)
//
// and that jobsAhead agrees with this order (WP-2229).
func TestClaimPrioritizesArmedAndOpenPRAuditsOverPrePRBranchAudits(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.runner(be.admin, "legba", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
	})

	insertPR := func(number int, state string, armed bool) int64 {
		t.Helper()
		var armedAt any
		if armed {
			armedAt = be.s.nowMS()
		}
		res, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO pull_requests(forge_id, repo, number, state, title, head_sha, head_ref, base_ref, author, armed_at, created_at, updated_at)
			 VALUES (?, 'me/app', ?, ?, ?, ?, ?, 'main', ?, ?, ?, ?)`,
			be.f.ID, number, state, fmt.Sprintf("PR #%d", number), fmt.Sprintf("sha%04d", number),
			fmt.Sprintf("feat-%d", number), be.admin.User.Username, armedAt, be.s.nowMS(), be.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}

	mergedPR := insertPR(101, "merged", false)
	openPR := insertPR(102, "open", false)
	armedPR := insertPR(103, "open", true)

	gwRaw, _ := json.Marshal(AgentJob{CLI: GatewayCLI, Model: gatewayAuditModel, Prompt: "audit", Repo: "https://x.test/me/app.git"})
	enqueueAudit := func(target string, prID *int64, ref string) int64 {
		t.Helper()
		var pid any
		if prID != nil {
			pid = *prID
		}
		res, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, pr_id, title, prompt, models, status, owner_id, created_at)
			 VALUES (?, ?, 'me/app', ?, ?, 'main', ?, ?, 'p', '[]', 'running', ?, ?)`,
			be.p.ID, be.f.ID, target, ref, pid, "audit "+ref, be.admin.User.ID, be.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		aid, _ := res.LastInsertId()
		job := be.enqueue(be.admin, RunnerJobInput{Kind: JobAudit, Input: gwRaw, Source: auditSource, SourceID: aid})
		be.exec(fmt.Sprintf(`UPDATE code_audits SET job_id = %d WHERE id = %d`, job.ID, aid))
		return job.ID
	}

	// Enqueue in reverse priority order: branch audit first, then merged PR,
	// then unarmed open PR, then armed open PR last.
	branchJob := enqueueAudit("branch", nil, "feat-pre-pr")
	mergedJob := enqueueAudit("pr", &mergedPR, "sha0101")
	openJob := enqueueAudit("pr", &openPR, "sha0102")
	armedJob := enqueueAudit("pr", &armedPR, "sha0103")

	// Verify jobsAhead matches claimOrder before claiming.
	runners, err := be.s.ownerRunners(be.ctx, be.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	jobInfo := func(id int64) *RunnerJobInfo {
		t.Helper()
		j, err := be.s.GetRunnerJob(be.ctx, be.admin, id, -1)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	for _, tc := range []struct {
		name  string
		jobID int64
		want  int
	}{
		{"armed open PR audit", armedJob, 0},
		{"unarmed open PR audit", openJob, 1},
		{"pre-PR branch audit", branchJob, 2},
		{"merged PR audit", mergedJob, 3},
	} {
		got, err := be.s.jobsAhead(be.ctx, jobInfo(tc.jobID), runners)
		if err != nil || got != tc.want {
			t.Errorf("jobsAhead(%s) = (%d, %v), want (%d, nil)", tc.name, got, err, tc.want)
		}
	}

	// Claim all 4 jobs via LaneGateway and assert strict priority order.
	var claimed []int64
	for range 4 {
		w := be.env.poll(be.admin, box, RunnerPoll{Lanes: []string{LaneGateway}})
		if w.Job == nil {
			t.Fatalf("expected job on poll, got nil (claimed so far: %v)", claimed)
		}
		claimed = append(claimed, w.Job.ID)
	}
	want := []int64{armedJob, openJob, branchJob, mergedJob}
	if !slices.Equal(claimed, want) {
		t.Fatalf("claimed order = %v, want [armed=%d open=%d branch=%d merged=%d]",
			claimed, armedJob, openJob, branchJob, mergedJob)
	}
}
