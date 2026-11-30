package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

const (
	lineageSHA1 = "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	lineageSHA2 = "2222222bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	lineageSHA3 = "3333333ccccccccccccccccccccccccccccccccc"
)

// finishAuditAtSHA completes a claimed audit job via FinishRunnerJob, setting
// result["base"] so CodeAudit.ToSHA records the commit the runner actually read.
func (a *apEnv) finishAuditAtSHA(j *RunnerClaim, sha, severity string, titles ...string) {
	a.t.Helper()
	var list []map[string]any
	for i, title := range titles {
		list = append(list, map[string]any{
			"title": title, "path": "internal/merge.go", "line": 10 + i,
			"severity": severity, "problem": "Problem of " + title, "confirm": "Merge twice",
		})
	}
	res := auditResult("Read it.", list...)
	if sha != "" {
		res["base"] = sha
	}
	if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, j.ID, RunnerFinish{State: "done", Result: []byte(mustJSON(res))}); err != nil {
		a.t.Fatal(err)
	}
	a.s.Wait()
	a.s.Wait()
}

// sonnetWinsRound starts a round at sha1 where the primary audit is still running
// past patience and the parallel :sonnet reviewer finishes first at sha1 with
// the given findings, then delivers them to the session.
func (e *loopEnv) sonnetWinsRound(sha1, severity string, titles ...string) (roundID, primaryID, sonnetID int64) {
	e.t.Helper()
	e.g.tips = map[string]string{"wp-1-first": sha1}
	e.g.heads = map[string]string{"wp-1-first": sha1}
	headTime := e.clockNow().Unix()
	if res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
		in.HeadSHA = sha1
		in.HeadTime = headTime
		in.Message = ptrOf("Initial fix commit")
		in.Summary = ptrOf("Shipped {task} in PR #{pr}.")
	}); err != nil || res.Held == "" {
		e.t.Fatalf("ship = %+v, %v", res, err)
	}
	e.stopWith("Pushed; the review comes first.")
	roundID = e.step().reviewID.Int64
	e.tick(61 * time.Second)
	// Claim the primary audit and leave it running past patience so :sonnet starts.
	primaryClaim := e.poll(e.admin, e.box, RunnerPoll{})
	if primaryClaim.Job == nil || primaryClaim.Job.Kind != JobAudit {
		e.t.Fatalf("expected primary audit job, got %+v", primaryClaim.Job)
	}
	ra, _ := e.roundAuditRow(roundID)
	primaryID = ra.id
	e.tick(reviewAuditPatience + time.Minute)
	// Claim the :sonnet reviewer audit and complete it at sha1.
	sonnetClaim := e.poll(e.admin, e.box, RunnerPoll{})
	if sonnetClaim.Job == nil || sonnetClaim.Job.Kind != JobAudit {
		e.t.Fatalf("expected sonnet reviewer job, got %+v", sonnetClaim.Job)
	}
	e.finishAuditAtSHA(sonnetClaim.Job, sha1, severity, titles...)
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(reviewerAuditKey, roundID)).Scan(&sonnetID); err != nil {
		e.t.Fatalf("sonnet audit row: %v", err)
	}
	e.exec(`UPDATE code_audits SET model = 'claude-sonnet-5-5' WHERE id = ?`, sonnetID)
	e.tick(time.Second)
	if len(e.jobs) == 0 {
		e.t.Fatal("no review prompt job queued after sonnet finished")
	}
	var in AutopilotJob
	_ = json.Unmarshal(e.jobs[len(e.jobs)-1].Input, &in)
	e.prompt(in.Review)
	e.jobDone(len(e.jobs), AutopilotJobResult{Outcome: "reviewing"})
	if r := e.round(roundID); r.state != RoundRunning {
		e.t.Fatalf("round %d state = %s, want running", roundID, r.state)
	}
	return roundID, primaryID, sonnetID
}

// WP-2119: When a round's reviewer finds a low issue on C1, the agent fixes it
// in C2, pushes C2, marks it fixed, ships, and Haiku mark-check verifies C2
// with 0 disagreements, Waypoint must open and arm the PR pinned to C2 (not
// kill the round as RoundInterrupted/roundRestarted because C2 != C1).
func TestReviewLineageFixCommitCheckedOpensPinnedPR(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor log wording typo")

	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
		IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed wording in " + lineageSHA2[:7],
	}); err != nil {
		t.Fatal(err)
	}

	// Agent pushes fix commit C2 and runs wp ship.
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	fixTime := e.clockNow().Unix() + 10
	res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA2
		in.HeadTime = fixTime
	})
	if err != nil || res.Pull != nil || !strings.Contains(res.Held, "checking your marks") {
		t.Fatalf("ship for check = %+v, %v", res, err)
	}
	e.stopWith("Waiting for mark check.")

	// Haiku check reads C2 and agrees (0 findings).
	checkClaim := e.poll(e.admin, e.box, RunnerPoll{})
	if checkClaim.Job == nil || checkClaim.Job.Kind != JobAudit {
		t.Fatalf("no check job: %+v", checkClaim.Job)
	}
	e.finishAuditAtSHA(checkClaim.Job, lineageSHA2, "low")

	if len(e.g.created) != 1 {
		t.Fatalf("opened %d pull requests, want 1 (round state=%s reason=%q)", len(e.g.created), e.round(r1).state, e.roundReason(r1))
	}
	if r := e.round(r1); r.state != RoundDone {
		t.Fatalf("round 1 state = %s (%s), want done", r.state, e.roundReason(r1))
	}
	var found, fixed, rejected int
	if err := e.s.db.R.QueryRow(`SELECT found, fixed, rejected FROM work_log WHERE id = ?`, r1).Scan(&found, &fixed, &rejected); err != nil {
		t.Fatal(err)
	}
	if found != 1 || fixed != 1 || rejected != 0 {
		t.Errorf("work_log counts = %d found, %d fixed, %d rejected; want 1, 1, 0 (from winning sonnet audit)", found, fixed, rejected)
	}
	if arm, idx, _, _, next := e.decision(r1); arm != AgainEnough || idx != 1 || next != 0 {
		t.Errorf("decision = arm=%s idx=%d next=%d; want enough, 1, 0", arm, idx, next)
	}
	var armed int
	_ = e.s.db.R.QueryRow(`SELECT count(*) FROM pull_requests WHERE armed_at IS NOT NULL`).Scan(&armed)
	if armed != 1 {
		t.Errorf("armed pull requests = %d, want 1 (pinned to verified C2)", armed)
	}
}

// WP-2119: When Round 1 (:sonnet winning) finds a high issue on C1, agent fixes
// in C2, pushes C2, and Haiku mark-check agrees on C2, server-side continuation
// must record Round 1 as RoundDone (arm=again), immediately schedule Round 2
// with HeadSHA=C2, PrevHeadSHA=C1, preserved Message/Summary, and an active
// autopilot step (no 3m reviveHeldRounds wait), pass Round 1's findings in
// Round 2's <earlier> context, and open/arm the PR when Round 2 finishes clean
// even while the session is SessionWorking.
func TestReviewLineageHighFindingAdvancesToRound2WithLineageAndStep(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Merge loses concurrent update")

	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
		IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Guarded merge under tx in " + lineageSHA2[:7],
	}); err != nil {
		t.Fatal(err)
	}

	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	fixTime := e.clockNow().Unix() + 20
	res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA2
		in.HeadTime = fixTime
		in.Message = ptrOf("Fixed concurrent merge update")
		in.Summary = ptrOf("Fixed and shipped {task} in PR #{pr}.")
	})
	if err != nil || res.Pull != nil || !strings.Contains(res.Held, "checking your marks") {
		t.Fatalf("ship for check = %+v, %v", res, err)
	}
	e.stopWith("Waiting for mark check.")

	checkClaim := e.poll(e.admin, e.box, RunnerPoll{})
	if checkClaim.Job == nil || checkClaim.Job.Kind != JobAudit {
		t.Fatalf("no check job: %+v", checkClaim.Job)
	}
	e.finishAuditAtSHA(checkClaim.Job, lineageSHA2, "high")

	if len(e.g.created) != 0 {
		t.Fatalf("opened %d pull requests before round 2", len(e.g.created))
	}
	if r := e.round(r1); r.state != RoundDone {
		t.Fatalf("round 1 state = %s (%s), want done", r.state, e.roundReason(r1))
	}
	arm, idx, _, _, r2 := e.decision(r1)
	if arm != AgainReview || idx != 1 || r2 == 0 {
		t.Fatalf("round 1 decision = arm=%s idx=%d next=%d; want again, 1, non-zero", arm, idx, r2)
	}
	bp2 := roundBeforePR(e.ctx, e.s.db.R, r2)
	if bp2 == nil {
		t.Fatal("round 2 missing before_pr")
	}
	if bp2.HeadSHA != lineageSHA2 {
		t.Errorf("round 2 HeadSHA = %q, want %q (C2)", bp2.HeadSHA, lineageSHA2)
	}
	if bp2.HeadTime != fixTime {
		t.Errorf("round 2 HeadTime = %d, want %d (C2 commit time)", bp2.HeadTime, fixTime)
	}
	if bp2.PrevHeadSHA != lineageSHA1 {
		t.Errorf("round 2 PrevHeadSHA = %q, want %q (C1)", bp2.PrevHeadSHA, lineageSHA1)
	}
	if bp2.Message != "Fixed concurrent merge update" {
		t.Errorf("round 2 Message = %q, want preserved message", bp2.Message)
	}
	if bp2.Summary != "Fixed and shipped {task} in PR #{pr}." {
		t.Errorf("round 2 Summary = %q, want preserved summary", bp2.Summary)
	}

	// Step must already point to Round 2 immediately (no 3m reviveHeldRounds stall).
	st := e.step()
	if st == nil || st.reviewID.Int64 != r2 || st.state != StepDue {
		t.Fatalf("step after round 2 scheduled = %+v, want due step for round %d", st, r2)
	}

	// Simulate Claude Code staying SessionWorking (e.g. synchronous AwaitShipNews):
	// ticking 1s must start Round 2's audit immediately, include Round 1 in <earlier>,
	// and when Round 2 finishes clean at C2, open & arm the PR immediately.
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	e.tick(time.Second)
	r2Claim := e.poll(e.admin, e.box, RunnerPoll{})
	if r2Claim.Job == nil || r2Claim.Job.Kind != JobAudit {
		t.Fatalf("round 2 audit did not start immediately: %+v", r2Claim.Job)
	}
	var r2Prompt string
	if err := e.s.db.R.QueryRow(`SELECT prompt FROM code_audits WHERE request_key = ?`, fmt.Sprintf(reviewAuditKey, r2)).Scan(&r2Prompt); err != nil {
		t.Fatalf("read round 2 audit prompt: %v", err)
	}
	if !strings.Contains(r2Prompt, "Merge loses concurrent update") {
		t.Errorf("round 2 audit prompt missing Round 1 finding in <earlier>:\n%s", r2Prompt)
	}
	e.finishAuditAtSHA(r2Claim.Job, lineageSHA2, "low")
	e.tick(time.Second)
	e.s.Wait()
	if len(e.g.created) != 1 {
		t.Fatalf("opened %d pull requests after clean round 2 while SessionWorking, want 1", len(e.g.created))
	}
	if r := e.round(r2); r.state != RoundDone {
		t.Fatalf("round 2 state = %s (%s), want done", r.state, e.roundReason(r2))
	}
}

// WP-2119: If an external unreviewed push C3 lands after Haiku verified C2,
// server-side shipping must still fail closed (0 PRs opened, nothing armed).
func TestReviewLineageExternalPushAfterCheckFailsClosed(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor log wording typo")

	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
		IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed in " + lineageSHA2[:7],
	}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	if res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA2
		in.HeadTime = e.clockNow().Unix() + 10
	}); err != nil || !strings.Contains(res.Held, "checking your marks") {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	e.stopWith("Waiting for check.")

	// External unreviewed commit C3 lands before check completes and ship runs.
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	checkClaim := e.poll(e.admin, e.box, RunnerPoll{})
	if checkClaim.Job == nil {
		t.Fatal("no check job")
	}
	e.finishAuditAtSHA(checkClaim.Job, lineageSHA2, "low")

	if len(e.g.created) != 0 {
		t.Fatalf("opened %d pull requests for unreviewed external push C3, want 0", len(e.g.created))
	}
	if r := e.round(r1); r.state != RoundInterrupted || e.roundReason(r1) != roundRestarted {
		t.Fatalf("round 1 = %s (%s), want interrupted (%s)", r.state, e.roundReason(r1), roundRestarted)
	}
}

// WP-2119 (M1): When :sonnet wins over a slow primary audit and the mark check
// fails, carryAudits must carry and reopen the winning :sonnet audit's
// unchecked high/critical rejections (not the outwaited primary audit), and
// messageTask must bind :sonnet audit messages to the task for AwaitShipNews.
func TestReviewLineageSonnetCarryAuditsAndMessageTask(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1, primaryID, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Auth bypass on token refresh")

	// Verify messageTask binds :sonnet audit messages to the task.
	taskID, bound := messageTask(e.ctx, e.s.db.R, fmt.Sprintf("audit:%d:done", sonnetID))
	if !bound || taskID != e.task.ID {
		t.Errorf("messageTask(audit:%d:done) = (%d, %v), want (%d, true)", sonnetID, taskID, bound, e.task.ID)
	}

	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
		IDs: []string{full.Findings[0].ID}, State: "rejected", Note: "Claimed false positive",
	}); err != nil {
		t.Fatal(err)
	}
	if res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA1
		in.HeadTime = e.clockNow().Unix() + 5
	}); err != nil || !strings.Contains(res.Held, "checking your marks") {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	e.stopWith("Waiting for check.")
	e.endCheck(e.box, "failed")
	e.s.Wait()

	// Round 2 scheduled after failed check; let Round 2 finish clean on C1.
	_, _, _, _, r2 := e.decision(r1)
	if r2 == 0 {
		t.Fatal("expected round 2 after failed check")
	}
	e.tick(time.Second)
	r2Claim := e.poll(e.admin, e.box, RunnerPoll{})
	if r2Claim.Job == nil {
		t.Fatal("expected round 2 audit job")
	}
	e.finishAuditAtSHA(r2Claim.Job, lineageSHA1, "low")
	e.tick(time.Second)
	e.s.Wait()

	if len(e.g.created) != 1 {
		t.Fatalf("opened %d PRs, want 1", len(e.g.created))
	}
	var prID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	todo, err := e.s.auditTodoErr(e.ctx, prID)
	if err != nil {
		t.Fatal(err)
	}
	foundSonnet := false
	wantPrefix := fmt.Sprintf("%d.", sonnetID)
	for _, f := range todo {
		if strings.HasPrefix(f.ID, wantPrefix) && strings.Contains(f.Title, "Auth bypass on token refresh") {
			foundSonnet = true
		}
	}
	if !foundSonnet {
		t.Errorf("winning sonnet audit #%d (primary #%d) unchecked high rejection was NOT carried/reopened on PR %d; todo = %+v", sonnetID, primaryID, prID, todo)
	}
}

// WP-2119: A superseded round whose successor round is actively progressing
// past heldScreenWait (2h) must stay doWait instead of firing doShipCarried.
func TestReviewLineageSupersededRoundWaitsWhileSuccessorActive(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1 := e.review("Merge loses an update")
	e.mark(r1, "fixed")
	res, err := e.ship(e.task.Key, ShipAuto)
	if err != nil || !strings.Contains(res.Held, "checking your marks") {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	e.stopWith("Waiting for check.")
	e.endCheck(e.box, "done")
	e.s.Wait()
	_, _, _, _, r2 := e.decision(r1)
	if r2 == 0 {
		t.Fatal("expected round 2")
	}

	// Advance clock 3 hours (past heldScreenWait = 2h), while Round 2 was
	// updated 5 minutes ago (actively running/working).
	e.setClock(e.clockNow().Add(3 * time.Hour))
	recent := e.clockNow().Add(-5 * time.Minute).UnixMilli()
	e.exec(`UPDATE work_log SET updated_at = ? WHERE id = ?`, recent, r2)

	in, err := e.s.roundInOf(e.ctx, r1)
	if err != nil {
		t.Fatal(err)
	}
	out := decideRound(in)
	if out.Do != doWait {
		t.Fatalf("superseded round 1 with active round 2 returned do=%d (why=%q), want doWait", out.Do, out.Why)
	}
}
