package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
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
	return e.sonnetWinsRoundWith(sha1, severity, nil, titles...)
}

func (e *loopEnv) sonnetWinsRoundWith(sha1, severity string, opt func(*OpenPRInput), titles ...string) (roundID, primaryID, sonnetID int64) {
	e.t.Helper()
	e.g.tips = map[string]string{"wp-1-first": sha1}
	e.g.heads = map[string]string{"wp-1-first": sha1}
	headTime := e.clockNow().Unix()
	if res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
		in.HeadSHA = sha1
		in.HeadTime = headTime
		in.Message = ptrOf("Initial fix commit")
		in.Summary = ptrOf("Shipped {task} in PR #{pr}.")
		if opt != nil {
			opt(in)
		}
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
	e.s.Wait()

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
	var headSHA string
	var armedAt *int64
	if err := e.s.db.R.QueryRow(`SELECT head_sha, armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&headSHA, &armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt == nil || headSHA != lineageSHA2 {
		t.Errorf("PR head_sha=%q armed_at=%v; want armed and pinned to %q", headSHA, armedAt, lineageSHA2)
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
	e.s.Wait()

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
	e.s.Wait()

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
	// Verify uncheckedLines banner was NOT duplicated when shipOpen -> reviewAgain created Round 2.
	if n := strings.Count(e.g.created[0].Body, "The marks it didn't check go to the pull request's review gate."); n != 1 {
		t.Errorf("unchecked banner appeared %d times in PR body, want 1:\n%s", n, e.g.created[0].Body)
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

// WP-2119 (Sonnet A): If an external unreviewed commit C3 lands BEFORE the
// mark-check runner starts (so the runner checks out branch tip C3 and agrees),
// reviewedHead must reject check.ToSHA != bp.ShippedHeadSHA (C3 != C2) and fail
// closed: 0 PRs opened, nothing armed.
func TestReviewLineageUnshippedPushBeforeCheckRunsFailsClosed(t *testing.T) {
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
	e.s.Wait()

	// Unreviewed commit C3 is pushed BEFORE the runner starts the mark check,
	// so the runner reads C3 and reports ToSHA = C3 with 0 findings.
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	checkClaim := e.poll(e.admin, e.box, RunnerPoll{})
	if checkClaim.Job == nil {
		t.Fatal("no check job")
	}
	e.finishAuditAtSHA(checkClaim.Job, lineageSHA3, "low")

	if len(e.g.created) != 0 {
		t.Fatalf("opened %d pull requests for unshipped push C3 checked before ship, want 0", len(e.g.created))
	}
	if r := e.round(r1); r.state != RoundInterrupted || e.roundReason(r1) != roundRestarted {
		t.Fatalf("round 1 = %s (%s), want interrupted (%s)", r.state, e.roundReason(r1), roundRestarted)
	}
}

// WP-2119 (Sonnet D): When a mark check FAILS on a fix commit C2 after a high
// finding in Round 1, Waypoint must NOT open a PR on unchecked C2, and instead
// advance cleanly to Round 2 at HeadSHA=C2, PrevHeadSHA=C1 with <earlier> intact.
func TestReviewLineageFailedCheckOnFixCommitAdvancesToRound2(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRoundWith(lineageSHA1, "high", func(in *OpenPRInput) {
		in.Draft, in.Ready = true, false
	}, "Race on concurrent write")

	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
		IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Serialized in " + lineageSHA2[:7],
	}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	// Follow-up ship gives neither --draft nor --ready; Round 2 must still
	// inherit Draft=true from Round 1.
	if res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
		in.Ready = false
		in.HeadSHA = lineageSHA2
		in.HeadTime = e.clockNow().Unix() + 15
	}); err != nil || !strings.Contains(res.Held, "checking your marks") {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	e.stopWith("Waiting for check.")
	e.s.Wait()
	e.endCheck(e.box, "failed")
	e.s.Wait()

	if len(e.g.created) != 0 {
		t.Fatalf("opened %d pull requests on failed check for fix commit C2, want 0", len(e.g.created))
	}
	if r := e.round(r1); r.state != RoundDone {
		t.Fatalf("round 1 state = %s (%s), want done", r.state, e.roundReason(r1))
	}
	arm, idx, _, _, r2 := e.decision(r1)
	if arm != AgainReview || idx != 1 || r2 == 0 {
		t.Fatalf("decision = arm=%s idx=%d next=%d; want again, 1, non-zero", arm, idx, r2)
	}
	bp2 := roundBeforePR(e.ctx, e.s.db.R, r2)
	if bp2 == nil || bp2.HeadSHA != lineageSHA2 || bp2.PrevHeadSHA != lineageSHA1 {
		t.Fatalf("round 2 before_pr lineage = %+v, want HeadSHA=%q PrevHeadSHA=%q", bp2, lineageSHA2, lineageSHA1)
	}
	// Verify --draft from Round 1's ship wasn't dropped on Round 2 (Gemini #3).
	if !bp2.Draft {
		t.Errorf("round 2 Draft = false, want true (preserved from Round 1)")
	}
}

// WP-2119 (Sonnet E + Gemini #1): If a clean Round 2 finishes while the session
// is SessionWorking and the forge returns a transient error on CreatePR, the
// step stops cleanly so shipSettledRounds retries after backoff without stranding
// or busy-spinning.
func TestReviewLineageTransientForgeErrorWhileWorkingRetriesViaSweep(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Missing lock on state map")

	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
		IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Added mutex in " + lineageSHA2[:7],
	}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	if res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA2
		in.HeadTime = e.clockNow().Unix() + 15
	}); err != nil || !strings.Contains(res.Held, "checking your marks") {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	e.stopWith("Waiting for check.")
	e.s.Wait()
	checkClaim := e.poll(e.admin, e.box, RunnerPoll{})
	if checkClaim.Job == nil {
		t.Fatal("no check job")
	}
	e.finishAuditAtSHA(checkClaim.Job, lineageSHA2, "high")
	_, _, _, _, r2 := e.decision(r1)
	if r2 == 0 {
		t.Fatal("expected round 2")
	}

	// Session stays working; Round 2 audit finishes clean, but forge returns 502.
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	e.tick(time.Second)
	r2Claim := e.poll(e.admin, e.box, RunnerPoll{})
	if r2Claim.Job == nil {
		t.Fatal("expected round 2 audit job")
	}
	e.g.createErr = errors.New("forge 502 temporary outage")
	e.finishAuditAtSHA(r2Claim.Job, lineageSHA2, "low")
	e.tick(time.Second)
	e.s.Wait()

	if len(e.g.created) != 0 {
		t.Fatalf("created %d PRs during forge outage, want 0", len(e.g.created))
	}
	if st := e.step(); st != nil && st.state != StepStopped {
		t.Fatalf("step after clean round + transient forge err = %s (%s), want stopped so sweep retries", st.state, st.reason)
	}

	// Forge recovers; after retry backoff, shipSettledRounds opens and arms the PR
	// even while the session is still SessionWorking.
	e.g.createErr = nil
	e.setClock(e.clockNow().Add(5 * time.Minute))
	e.s.shipSettledRounds(e.ctx)
	e.s.Wait()

	if len(e.g.created) != 1 {
		t.Fatalf("opened %d PRs after forge recovered while SessionWorking, want 1", len(e.g.created))
	}
	var headSHA string
	var armedAt *int64
	if err := e.s.db.R.QueryRow(`SELECT head_sha, armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&headSHA, &armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt == nil || headSHA != lineageSHA2 {
		t.Errorf("PR head_sha=%q armed_at=%v, want armed at %q", headSHA, armedAt, lineageSHA2)
	}
}

// WP-2119 (Sonnet B & C + Gemini #4): A superseded Round 1 whose Round 2 is
// still pending/running past 2h (without touching updated_at, e.g. a 3h audit)
// must stay doWait with 0 PRs opened and 0 ship_tries; and if Round 2 is
// skipped, Round 1 must NEVER ship armed as reviewed (only unarmed release).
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

	// Advance clock 3 hours (past heldScreenWait = 2h) WITHOUT touching
	// work_log.updated_at — simulating a 3h Round 2 audit.
	e.setClock(e.clockNow().Add(3 * time.Hour))
	e.s.shipSettledRounds(e.ctx)
	e.s.Wait()

	if len(e.g.created) != 0 {
		t.Fatalf("opened %d PRs while Round 2 is still pending past 2h, want 0", len(e.g.created))
	}
	if bp1 := roundBeforePR(e.ctx, e.s.db.R, r1); bp1 == nil || bp1.ShipTries != 0 {
		t.Fatalf("round 1 before_pr = %+v while Round 2 is live, want ShipTries 0", bp1)
	}

	// Now skip Round 2 and stop its step: even 3h later, Round 1 must NEVER
	// ship armed or open an unarmed PR (WP-2378, WP:R-677): it escalates cleanly.
	e.exec(`UPDATE work_log SET state = ?, reason = 'skipped by test' WHERE id = ?`, RoundSkipped, r2)
	e.exec(`UPDATE autopilot_steps SET state = ? WHERE review_id = ?`, StepStopped, r2)
	e.setClock(e.clockNow().Add(3 * time.Hour))
	e.s.shipSettledRounds(e.ctx)
	e.s.Wait()

	if len(e.g.created) != 0 {
		t.Fatalf("opened %d pull requests once Round 2 was skipped, want 0 (escalated without unarmed PR)", len(e.g.created))
	}
	if bp1 := roundBeforePR(e.ctx, e.s.db.R, r1); bp1 == nil || bp1.ShipStop == "" {
		t.Fatalf("round 1 before_pr = %+v once Round 2 was skipped, want ShipStop set on escalation", bp1)
	}
	var armed int
	_ = e.s.db.R.QueryRow(`SELECT count(*) FROM pull_requests WHERE armed_at IS NOT NULL`).Scan(&armed)
	if armed != 0 {
		t.Fatalf("armed %d pull requests when Round 2 was skipped, want 0 (never arm when successor didn't finish)", armed)
	}
}

// highFindingFixed starts a loop whose round 1 found a high issue on C1 that
// the session marked fixed, with C2 pushed.
func highFindingFixed(t *testing.T, opt func(*OpenPRInput)) (e *loopEnv, r1 int64) {
	t.Helper()
	e = newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRoundWith(lineageSHA1, "high", opt, "Merge loses concurrent update")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
		IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Guarded in " + lineageSHA2[:7],
	}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	return e, r1
}

func (e *loopEnv) shipHeld(opt func(*OpenPRInput)) {
	e.t.Helper()
	if res, err := e.ship(e.task.Key, ShipAuto, opt); err != nil || res.Pull != nil || res.Held == "" {
		e.t.Fatalf("ship = %+v, %v", res, err)
	}
}

// WP-2119: a wp ship that records newer words while Waypoint schedules the
// next round isn't overwritten by what Waypoint read before its write.
func TestReviewLineageWordsShippedDuringHandoffReachNextRound(t *testing.T) {
	e, r1 := highFindingFixed(t, nil)
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for mark check.")
	e.s.Wait()
	e.s.beforeRoundWrite = func(ctx context.Context) {
		e.s.refreshBeforePR(ctx, e.ag, r1, beforePR{Branch: "wp-1-first", Title: "Newer title", Body: "Newer body", Also: []string{"WP-9"}},
			ptrOf("Newer message"), ptrOf("Newer summary"))
	}
	check := e.poll(e.admin, e.box, RunnerPoll{})
	if check.Job == nil {
		t.Fatal("no check job")
	}
	e.finishAuditAtSHA(check.Job, lineageSHA2, "high")
	_, _, _, _, r2 := e.decision(r1)
	bp := roundBeforePR(e.ctx, e.s.db.R, r2)
	if bp == nil || bp.Message != "Newer message" || bp.Summary != "Newer summary" ||
		bp.Title != "Newer title" || bp.Body != "Newer body" || len(bp.Also) != 1 || bp.Also[0] != "WP-9" {
		t.Fatalf("round 2 before_pr = %+v, want the newer title, body, --also, message and summary", bp)
	}
}

// WP-2119: a session's ship carries what it gave itself into the next round
// and the rest from the round's record as it stands in the write.
func TestNextRoundBeforePRSessionShipKeepsItsOwnWords(t *testing.T) {
	prev := &beforePR{Title: "Old title", Body: "Old body", Also: []string{"WP-1"}, TokenID: 7, Message: "Old message",
		Summary: "Old summary", Draft: true, HeadSHA: lineageSHA1, ShippedHeadSHA: lineageSHA2, ShippedHeadTime: 20, ShipTries: 3, CheckErr: "x"}
	got := nextRoundBeforePR(beforePR{Title: "Own title", Message: "Own message", Ready: true}, prev, false, lineageSHA1, "")
	want := beforePR{Title: "Own title", Body: "Old body", Also: []string{"WP-1"}, TokenID: 7, Message: "Own message",
		Summary: "Old summary", Ready: true, HeadSHA: lineageSHA2, HeadTime: 20, PrevHeadSHA: lineageSHA1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("next round = %+v, want %+v", got, want)
	}
	got = nextRoundBeforePR(beforePR{Title: "Issue title", Body: "Old body plus lines", HeadSHA: lineageSHA3}, prev, true, "", "")
	want = beforePR{Title: "Old title", Body: "Old body", Also: []string{"WP-1"}, TokenID: 7, Message: "Old message",
		Summary: "Old summary", Draft: true, HeadSHA: lineageSHA3, PrevHeadSHA: lineageSHA1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("next round of Waypoint's ship = %+v, want %+v", got, want)
	}
}

// WP-2119: a later wp ship's --ready replaces an earlier --draft, on the round
// it ships and on the one that follows.
func TestReviewLineageLaterReadyReplacesDraft(t *testing.T) {
	e, r1 := highFindingFixed(t, func(in *OpenPRInput) { in.Draft = true })
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA, in.Ready = lineageSHA2, true })
	e.stopWith("Waiting for mark check.")
	e.s.Wait()
	check := e.poll(e.admin, e.box, RunnerPoll{})
	if check.Job == nil {
		t.Fatal("no check job")
	}
	e.finishAuditAtSHA(check.Job, lineageSHA2, "high")
	_, _, _, _, r2 := e.decision(r1)
	for _, round := range []int64{r1, r2} {
		if bp := roundBeforePR(e.ctx, e.s.db.R, round); bp == nil || bp.Draft || !bp.Ready {
			t.Errorf("round %d before_pr = %+v, want ready and not draft", round, bp)
		}
	}
}

// WP-2119: a ship from an older wp, which sends a newer commit's time and no
// SHA, doesn't pair that time with the SHA an earlier ship recorded.
func TestReviewLineageNewerCommitWithoutSHADropsOldSHA(t *testing.T) {
	e, r1 := highFindingFixed(t, nil)
	at := e.clockNow().Unix()
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA, in.HeadTime = lineageSHA2, at+10 })
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA, in.HeadTime = "", at+20 })
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || bp.ShippedHeadSHA != "" || bp.ShippedHeadTime != at+20 {
		t.Fatalf("round 1 before_pr = %+v, want no shipped SHA at time %d", bp, at+20)
	}
}

// WP-2119: a ship that names a new commit without its time doesn't keep the
// time an earlier ship recorded for another commit.
func TestReviewLineageNewSHAWithoutTimeDropsOldTime(t *testing.T) {
	e, r1 := highFindingFixed(t, nil)
	at := e.clockNow().Unix()
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA, in.HeadTime = lineageSHA2, at+10 })
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA, in.HeadTime = lineageSHA3, 0 })
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || !sameSHA(bp.ShippedHeadSHA, lineageSHA3) || bp.ShippedHeadTime != 0 {
		t.Fatalf("round 1 before_pr = %+v, want shipped %s with no time", bp, lineageSHA3)
	}
}

// WP-2119 (audits 2554.17, 2554.32, review c8060): every place the next round's head and
// its time are taken from different records pairs a time only with the
// commit it was sent with. Each case below fails if its guard is removed.
func TestNextRoundBeforePRPairsHeadAndTime(t *testing.T) {
	prev := beforePR{HeadSHA: lineageSHA1, HeadTime: 10, ShippedHeadSHA: lineageSHA2, ShippedHeadTime: 20}
	noShipped := beforePR{HeadSHA: lineageSHA1, HeadTime: 10}
	for _, c := range []struct {
		name      string
		bp, prev  beforePR
		checkHead string
		head      string
		time      int64
	}{
		{"older wp, no time: the shipped commit and its time", beforePR{}, prev, "", lineageSHA2, 20},
		{"older wp, the shipped commit's time", beforePR{HeadTime: 20}, prev, "", lineageSHA2, 20},
		{"older wp, a newer commit's time: no SHA", beforePR{HeadTime: 30}, prev, "", "", 30},
		{"older wp, the scheduled commit's time: that commit", beforePR{HeadTime: 10}, prev, "", lineageSHA1, 10},
		{"older wp, nothing shipped, a newer time: no SHA", beforePR{HeadTime: 30}, noShipped, "", "", 30},
		{"older wp, nothing shipped, no time: the scheduled commit", beforePR{}, noShipped, "", lineageSHA1, 10},
		{"check read the shipped commit: its time", beforePR{}, prev, lineageSHA2, lineageSHA2, 20},
		{"check read another commit: no time", beforePR{}, prev, lineageSHA3, lineageSHA3, 0},
		{"check read the scheduled commit: its time", beforePR{}, noShipped, lineageSHA1, lineageSHA1, 10},
		{"older wp, a newer commit's time, check read another: no SHA", beforePR{HeadTime: 30}, prev, lineageSHA3, "", 30},
		{"older wp, a newer commit's time, check read the shipped one: no SHA", beforePR{HeadTime: 30}, prev, lineageSHA2, "", 30},
		{"older wp, the shipped commit's time, check read it: that commit", beforePR{HeadTime: 20}, prev, lineageSHA2, lineageSHA2, 20},
		{"older wp, the shipped commit's time, check read another: the shipped commit", beforePR{HeadTime: 20}, prev, lineageSHA3, lineageSHA2, 20},
		{"older wp, the scheduled commit's time, check read it: that commit", beforePR{HeadTime: 10}, noShipped, lineageSHA1, lineageSHA1, 10},
		{"ship names a new commit without time: no time", beforePR{HeadSHA: lineageSHA3}, prev, "", lineageSHA3, 0},
		{"ship names its commit and time", beforePR{HeadSHA: lineageSHA3, HeadTime: 40}, prev, "", lineageSHA3, 40},
	} {
		p := c.prev
		got := nextRoundBeforePR(c.bp, &p, false, "", c.checkHead)
		if got.HeadSHA != c.head || got.HeadTime != c.time {
			t.Errorf("%s: head %q at %d, want %q at %d", c.name, got.HeadSHA, got.HeadTime, c.head, c.time)
		}
	}
}

// WP-2119 with WP-2064: the next round keeps the diff's paths and domains a
// ship without its diff (Waypoint's own) didn't send, and takes a session
// ship's newer ones.
func TestNextRoundBeforePRCarriesPaths(t *testing.T) {
	prev := &beforePR{Paths: []string{"a.go"}, Domains: []string{"backend"}}
	if got := nextRoundBeforePR(beforePR{}, prev, false, "", ""); !reflect.DeepEqual(got.Paths, prev.Paths) || !reflect.DeepEqual(got.Domains, prev.Domains) {
		t.Errorf("session ship with no diff: paths %v domains %v, want the round's", got.Paths, got.Domains)
	}
	own := beforePR{Paths: []string{"b.ts"}, Domains: []string{"frontend"}}
	if got := nextRoundBeforePR(own, prev, false, "", ""); !reflect.DeepEqual(got.Paths, own.Paths) || !reflect.DeepEqual(got.Domains, own.Domains) {
		t.Errorf("session ship with its diff: paths %v domains %v, want its own", got.Paths, got.Domains)
	}
	if got := nextRoundBeforePR(own, prev, true, "", ""); !reflect.DeepEqual(got.Paths, prev.Paths) {
		t.Errorf("Waypoint's ship: paths %v, want the round's", got.Paths)
	}
}

// WP-2119: shipOpen sends the time a later ship recorded only with that
// ship's commit; any other pinned commit goes with the round's own time.
func TestOpenHeadTimePairsShippedTimeWithItsCommit(t *testing.T) {
	bp := &beforePR{HeadSHA: lineageSHA1, HeadTime: 10, ShippedHeadSHA: lineageSHA2, ShippedHeadTime: 20}
	for _, c := range []struct {
		head string
		want int64
	}{{lineageSHA2, 20}, {lineageSHA1, 10}, {lineageSHA3, 10}, {"", 10}} {
		if got := openHeadTime(bp, c.head); got != c.want {
			t.Errorf("openHeadTime(%q) = %d, want %d", c.head, got, c.want)
		}
	}
	if got := openHeadTime(&beforePR{HeadTime: 10, ShippedHeadSHA: lineageSHA2}, lineageSHA2); got != 10 {
		t.Errorf("openHeadTime with no shipped time = %d, want the round's 10", got)
	}
}

// WP-2119: reviewedHead takes the mark check's commit only from a check that
// finished, agreed on every mark, marked none of its own findings fixed, and
// read the commit the session shipped; else the round's review's commit; and
// with no review that read anything, the head the round was scheduled at.
func TestReviewLineageReviewedHeadTrustsOnlyACleanMatchingCheck(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, primaryID, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor log wording typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for mark check.")
	e.s.Wait()
	check := e.poll(e.admin, e.box, RunnerPoll{})
	if check.Job == nil {
		t.Fatal("no check job")
	}
	e.finishAuditAtSHA(check.Job, lineageSHA2, "low")
	var checkID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&checkID); err != nil {
		t.Fatal(err)
	}
	r := e.round(r1)
	shipped := beforePR{HeadSHA: lineageSHA1, ShippedHeadSHA: lineageSHA2}
	head := func(bp beforePR) string { return e.s.reviewedHead(e.ctx, r, &bp) }
	if got := head(shipped); got != lineageSHA2 {
		t.Fatalf("clean check of the shipped commit: reviewed head = %q, want the check's %q", got, lineageSHA2)
	}
	if got := head(beforePR{HeadSHA: lineageSHA1}); got != lineageSHA1 {
		t.Errorf("no shipped SHA (an older wp): reviewed head = %q, want the review's %q", got, lineageSHA1)
	}
	if got := head(beforePR{HeadSHA: lineageSHA1, ShippedHeadSHA: lineageSHA3}); got != lineageSHA1 {
		t.Errorf("shipped another commit: reviewed head = %q, want the review's %q", got, lineageSHA1)
	}
	e.exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, severity, problem, state) VALUES (?, 1, 'Mark disputed', 'low', 'Problem', 'open')`, checkID)
	if got := head(shipped); got != lineageSHA1 {
		t.Errorf("check with a mark to do: reviewed head = %q, want the review's %q", got, lineageSHA1)
	}
	e.exec(`UPDATE code_audit_findings SET state = 'fixed' WHERE audit_id = ?`, checkID)
	if got := head(shipped); got != lineageSHA1 {
		t.Errorf("check finding marked fixed: reviewed head = %q, want the review's %q", got, lineageSHA1)
	}
	e.exec(`DELETE FROM code_audit_findings WHERE audit_id = ?`, checkID)
	e.exec(`UPDATE code_audits SET status = 'failed' WHERE id = ?`, checkID)
	if got := head(shipped); got != lineageSHA1 {
		t.Errorf("failed check: reviewed head = %q, want the review's %q", got, lineageSHA1)
	}
	e.exec(`UPDATE code_audits SET status = 'failed' WHERE id IN (?, ?)`, primaryID, sonnetID)
	if got := head(beforePR{HeadSHA: lineageSHA3, ShippedHeadSHA: lineageSHA2}); got != lineageSHA3 {
		t.Errorf("no review read anything: reviewed head = %q, want the round's scheduled head %q", got, lineageSHA3)
	}
}

// WP-2119: a round waits on every round its decisions chain to, not only the
// next: a live round two decisions on keeps it superseded and waiting, its
// newest change counts as the earlier round's, and a decision that names an
// earlier round doesn't loop.
func TestReviewLineageSuccessorChainTwoRoundsOn(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1 := e.review("Merge loses an update")
	e.shipAndCheck(r1, []string{"fixed"})
	_, _, _, _, r2 := e.decision(r1)
	if r2 == 0 {
		t.Fatal("round 1's decision scheduled no round")
	}
	e.exec(`CREATE TEMP TABLE round3 AS SELECT * FROM work_log WHERE id = ?`, r2)
	e.exec(`UPDATE round3 SET id = (SELECT max(id) + 1 FROM work_log), state = 'pending', updated_at = ?`, e.clockNow().UnixMilli())
	e.exec(`INSERT INTO work_log SELECT * FROM round3`)
	var r3 int64
	if err := e.s.db.R.QueryRow(`SELECT max(id) FROM work_log`).Scan(&r3); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE work_log SET state = 'done' WHERE id = ?`, r2)
	e.exec(`INSERT INTO review_again_decisions(round_id, issue_id, arm, next_round_id, created_at)
		SELECT ?, issue_id, 'again', ?, 0 FROM work_log WHERE id = ?`, r2, r3, r2)
	e.exec(`INSERT INTO review_again_decisions(round_id, issue_id, arm, next_round_id, created_at)
		SELECT ?, issue_id, 'again', ?, 0 FROM work_log WHERE id = ?`, r3, r1, r3)
	e.setClock(e.clockNow().Add(3 * time.Hour))
	e.exec(`UPDATE work_log SET updated_at = ? WHERE id = ?`, e.clockNow().Add(-time.Minute).UnixMilli(), r3)
	in, err := e.s.roundInOf(e.ctx, r1)
	if err != nil || !in.Superseded || !in.SuccessorLive {
		t.Fatalf("round 1 facts = %+v, %v: want superseded with a live successor two rounds on", in, err)
	}
	if in.SinceChange > time.Minute {
		t.Errorf("round 1 SinceChange = %s, want at most the minute since round 3 changed", in.SinceChange)
	}
	e.exec(`UPDATE work_log SET state = 'done' WHERE id = ?`, r3)
	if in, err := e.s.roundInOf(e.ctx, r1); err != nil || !in.Superseded || in.SuccessorLive {
		t.Fatalf("round 1 facts = %+v, %v: want superseded with no live successor", in, err)
	}
}

// WP-2119: a failed check on the commit the session shipped is routed through
// the round's decision only to hold it; when the decision needs no further
// round, nothing is opened at the unchecked commit and the round starts over.
func TestReviewLineageFailedCheckWithNoNextRoundOpensNothing(t *testing.T) {
	failedCheckWithNoNextRound(t, false)
}

// The same with the branch's pull request already open: it is neither moved
// nor armed at the unchecked commit.
func TestReviewLineageFailedCheckWithNoNextRoundLeavesOpenPRAlone(t *testing.T) {
	failedCheckWithNoNextRound(t, true)
}

func failedCheckWithNoNextRound(t *testing.T, open bool) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor log wording typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check.")
	e.s.Wait()
	if open {
		var forge int64
		if err := e.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forge); err != nil {
			t.Fatal(err)
		}
		bp := roundBeforePR(e.ctx, e.s.db.R, r1)
		now := e.clockNow().UnixMilli()
		e.exec(`INSERT INTO pull_requests(forge_id, repo, number, url, state, head_ref, base_ref, head_sha, created_at, updated_at) VALUES (?, ?, 77, 'https://forge.test/acme/app/pulls/77', 'open', 'wp-1-first', 'other', ?, ?, ?)`,
			forge, bp.Repo, lineageSHA2, now, now)
		if _, err := e.s.AddLink(e.ctx, e.admin, e.task.Key, "https://forge.test/acme/app/pulls/77", ""); err != nil {
			t.Fatal(err)
		}
	}
	e.endCheck(e.box, "failed")
	e.s.Wait()
	if len(e.g.created) != 0 {
		t.Fatalf("opened %d pull requests at the unchecked commit, want 0", len(e.g.created))
	}
	if r := e.round(r1); r.state != RoundInterrupted || e.roundReason(r1) != roundRestarted {
		t.Fatalf("round 1 = %s (%s), want interrupted (%s)", r.state, e.roundReason(r1), roundRestarted)
	}
	var touched int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM pull_requests WHERE armed_at IS NOT NULL OR base_ref = 'main'`).Scan(&touched); err != nil || touched != 0 {
		t.Fatalf("%d pull requests armed or moved to main, %v: want 0", touched, err)
	}
}

// WP-2119: a round restarted because its branch moved is asked again at the
// session's Stop without the head it was scheduled at or anything of its
// ship: the next review reads what is pushed now. Its words stay.
func TestReviewLineageRestartedRoundAskedAgainWithoutItsHead(t *testing.T) {
	a, _, _ := heldEnv(t)
	r1 := a.heldRound()
	bp := roundBeforePR(a.ctx, a.s.db.R, r1)
	if bp == nil {
		t.Fatal("held round has no before_pr")
	}
	old := *bp
	old.Title, old.HeadSHA, old.HeadTime, old.PrevHeadSHA = "Kept title", lineageSHA2, 20, lineageSHA1
	old.ShippedHeadSHA, old.ShippedHeadTime, old.ShipTries, old.ShipErr, old.CheckErr = lineageSHA3, 30, 2, "forge down", "check failed"
	a.exec(`UPDATE work_log SET state = ?, reason = ?, ended_at = ?, before_pr = ? WHERE id = ?`,
		RoundInterrupted, roundRestarted, a.clockNow().UnixMilli(), mustJSON(old), r1)
	a.stopWith("Pushed more.")
	var r2 int64
	if err := a.s.db.R.QueryRow(`SELECT max(id) FROM work_log WHERE kind = 'review'`).Scan(&r2); err != nil || r2 == r1 {
		t.Fatalf("no round asked again after round %d: %d, %v", r1, r2, err)
	}
	got := roundBeforePR(a.ctx, a.s.db.R, r2)
	want := *bp
	want.Title, want.HeadSHA, want.HeadTime, want.PrevHeadSHA = "Kept title", "", 0, ""
	if got == nil || !reflect.DeepEqual(*got, want) {
		t.Fatalf("round asked again: before_pr = %+v, want %+v", got, want)
	}
}

// WP-2119 (audit 2554.26): Waypoint's own ship carries a copy of the round's
// words, so it never writes them back over what a session's ship recorded; a
// session's ship does.
func TestReviewLineageOnlySessionShipRefreshesWords(t *testing.T) {
	e, r1 := highFindingFixed(t, nil)
	_, _ = e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
		in.byWaypoint, in.HeadSHA = true, lineageSHA2
		in.Message, in.Summary = ptrOf("Waypoint's copy"), ptrOf("Waypoint's summary")
	})
	if bp := roundBeforePR(e.ctx, e.s.db.R, r1); bp == nil || bp.Message != "Initial fix commit" || bp.ShippedHeadSHA != "" {
		t.Fatalf("round 1 before_pr after Waypoint's ship = %+v, want the session's words and no shipped head", bp)
	}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA, in.Message = lineageSHA2, ptrOf("Session's words") })
	if bp := roundBeforePR(e.ctx, e.s.db.R, r1); bp == nil || bp.Message != "Session's words" || !sameSHA(bp.ShippedHeadSHA, lineageSHA2) {
		t.Fatalf("round 1 before_pr after the session's ship = %+v, want its words and head", bp)
	}
}

// WP-2119 (audit 2554.31): a round's audit under any of its keys (:sonnet,
// :other) is bound to the round's task and keeps the round's audit alive; a
// key of another round that starts with the same digits is neither.
func TestReviewLineageRoundKeysBindOnlyTheirRound(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1, primaryID, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Merge loses concurrent update")
	e.exec(`UPDATE code_audits SET status = 'failed' WHERE id = ?`, primaryID)
	for _, c := range []struct {
		key  string
		task int64
		live bool
	}{
		{fmt.Sprintf(reviewerAuditKey, r1), e.task.ID, true},
		{fmt.Sprintf(reviewOtherAuditKey, r1), e.task.ID, true},
		{fmt.Sprintf("review-round:%d9:other", r1), 0, false},
		{fmt.Sprintf("review-round:%d9", r1), 0, false},
	} {
		e.exec(`UPDATE code_audits SET request_key = ? WHERE id = ?`, c.key, sonnetID)
		if task, bound := messageTask(e.ctx, e.s.db.R, fmt.Sprintf("audit:%d:done", sonnetID)); task != c.task || !bound {
			t.Errorf("%s: messageTask = (%d, %v), want (%d, true)", c.key, task, bound, c.task)
		}
		if live := e.s.roundAuditLives(e.ctx, r1); live != c.live {
			t.Errorf("%s: roundAuditLives = %v, want %v", c.key, live, c.live)
		}
	}
}

// WP-2119 (audit 2554.33): effectiveRoundAuditID is the winning reviewer's
// audit of a round whose primary gave way, and 0 with no error for no round
// or a missing one.
func TestEffectiveRoundAuditID(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Merge loses concurrent update")
	for _, c := range []struct {
		round, want int64
	}{{r1, sonnetID}, {0, 0}, {r1 + 1000, 0}} {
		if got, err := e.s.effectiveRoundAuditID(e.ctx, e.s.db.R, c.round); err != nil || got != c.want {
			t.Errorf("effectiveRoundAuditID(%d) = %d, %v, want %d", c.round, got, err, c.want)
		}
	}
}

// WP-2119 (review c8059): once a round's decision scheduled the next round on
// the session's step, what the finished round's tick ends (its stop, or its
// unshipped stop) leaves that step to the next round.
func TestReviewLineageFinishedRoundLeavesNextRoundsStep(t *testing.T) {
	e, r1 := highFindingFixed(t, nil)
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for mark check.")
	e.s.Wait()
	check := e.poll(e.admin, e.box, RunnerPoll{})
	if check.Job == nil {
		t.Fatal("no check job")
	}
	e.finishAuditAtSHA(check.Job, lineageSHA2, "high")
	_, _, _, _, r2 := e.decision(r1)
	st := e.step()
	if r2 == 0 || st.reviewID.Int64 != r2 || st.state != StepDue {
		t.Fatalf("step = %+v after round 2 (%d) was scheduled, want due for it", st, r2)
	}
	old := *st
	old.reviewID = sql.NullInt64{Int64: r1, Valid: true}
	if !e.s.stepMovedOn(e.ctx, &old) {
		t.Error("stepMovedOn = false for round 1's reading, want true")
	}
	if e.s.stepMovedOn(e.ctx, st) {
		t.Error("stepMovedOn = true for round 2's reading, want false")
	}
	if err := e.s.stepEndRound(e.ctx, st.id, r1, "reviewed", "the adversarial review finished"); err != nil {
		t.Fatal(err)
	}
	if got := e.step(); got.state != StepDue || got.reviewID.Int64 != r2 {
		t.Fatalf("step after round 1's stop = %s (%s) for round %d, want due for round %d", got.state, got.reason, got.reviewID.Int64, r2)
	}
	if r := roundByIDOrFail(t, e, r2); r.state != RoundPending {
		t.Fatalf("round 2 = %s after round 1's stop, want pending", r.state)
	}
	if err := e.s.stepEndRound(e.ctx, st.id, r2, "reviewed", "the adversarial review finished"); err != nil {
		t.Fatal(err)
	}
	if got := e.step(); got.state != StepStopped {
		t.Fatalf("step after round 2's own stop = %s, want stopped", got.state)
	}
}

func roundByIDOrFail(t *testing.T, e *loopEnv, id int64) *roundRow {
	t.Helper()
	r, err := roundByID(e.ctx, e.s.db.R, id)
	if err != nil || r == nil {
		t.Fatalf("round %d: %v", id, err)
	}
	return r
}

// WP-2119 (review c8061): a later held ship's --urgent is kept on the round
// it ships, so Waypoint's ship after the mark check and the next round have
// it; a ship after that which leaves it out doesn't take it back.
func TestReviewLineageLaterUrgentIsKept(t *testing.T) {
	e, r1 := highFindingFixed(t, nil)
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA, in.Urgent = lineageSHA2, true })
	if bp := roundBeforePR(e.ctx, e.s.db.R, r1); bp == nil || !bp.Urgent {
		t.Fatalf("round 1 before_pr = %+v after an urgent ship, want urgent", bp)
	}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	if bp := roundBeforePR(e.ctx, e.s.db.R, r1); bp == nil || !bp.Urgent {
		t.Fatalf("round 1 before_pr = %+v after a ship without --urgent, want still urgent", bp)
	}
	e.stopWith("Waiting for mark check.")
	e.s.Wait()
	check := e.poll(e.admin, e.box, RunnerPoll{})
	if check.Job == nil {
		t.Fatal("no check job")
	}
	e.finishAuditAtSHA(check.Job, lineageSHA2, "high")
	_, _, _, _, r2 := e.decision(r1)
	if bp := roundBeforePR(e.ctx, e.s.db.R, r2); bp == nil || !bp.Urgent {
		t.Fatalf("round 2 before_pr = %+v, want urgent", bp)
	}
}
