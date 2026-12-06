package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestDraftPRPushTriggersVerifyingFollowUpAuditForAgentFixedFinding proves that
// pushing a fix commit to a draft PR after an agent marked a high-severity
// audit finding fixed automatically schedules a verifying follow-up audit
// instead of deadlocking in BabysitNeedsPerson.
func TestDraftPRPushTriggersVerifyingFollowUpAuditForAgentFixedFinding(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	p := bsPR
	p.Author = be.admin.User.Username
	p.State = "draft"
	be.pullHook("opened", p)
	be.s.Wait()
	be.drain()
	pr := be.pr(7)
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET wip_auto = 1, armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.start(be.pr(7))

	// First audit finds a high-severity defect on the initial head.
	be.endAudit(box, "done", [2]string{"high", "Missing authorization guard"})
	firstID := be.auditID()

	// Babysit round marks the finding fixed as an agent, then pushes a new head.
	be.ci("7777777aaaa", CheckSuccess)
	be.step()
	jobs := be.jobs()
	if len(jobs) != 1 {
		t.Fatalf("expected 1 babysit round job, got %d", len(jobs))
	}
	roundActor := *be.admin
	roundActor.Agent, roundActor.RunnerJob = "claude", jobs[0]
	if _, err := be.s.MarkAuditFindings(be.ctx, &roundActor, MarkFindings{
		IDs: []string{itoa64(firstID) + ".1"}, State: "fixed", Note: "fixed in next push",
	}); err != nil {
		t.Fatalf("agent mark fixed failed: %v", err)
	}
	be.finish(jobs[0], true)

	// Push the fix commit onto the draft PR and mark CI green.
	be.setClock(be.clockNow().Add(time.Minute))
	pushed := p
	pushed.HeadSHA = "8888888bbbb"
	be.pullHook("synchronize", pushed)
	be.s.Wait()
	be.drain()

	// The push must have automatically queued a verifying follow-up audit on the
	// new head even while the PR is still a draft.
	if got := be.audits(); len(got) != 2 || !strings.Contains(got[1], "8888888bbbb") {
		t.Fatalf("audits after draft fix push = %v, want verifying follow-up audit on 8888888bbbb", got)
	}
	be.ci("8888888bbbb", CheckSuccess)
	be.step()
	if b := be.babysit(); b.State == BabysitNeedsPerson {
		t.Fatalf("babysit entered needs_person while verifying follow-up audit is queued: %+v", b)
	}

	// Completing the follow-up audit cleanly clears the unverified-fix hold.
	be.endAudit(box, "done")
	if r := be.reasons(7); strings.Contains(r, "audit #") {
		t.Fatalf("audit hold did not clear after verifying follow-up audit finished: %q", r)
	}
}

// TestBabysitStepRecoversStalledDraftPRWaitingForVerifyingAudit proves that a
// draft PR already sitting in needs_person on an unaudited head after an agent
// marked a finding fixed recovers on the next babysit step by queueing the
// verifying follow-up audit and moving back to watching.
func TestBabysitStepRecoversStalledDraftPRWaitingForVerifyingAudit(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	p := bsPR
	p.Author = be.admin.User.Username
	p.State = "draft"
	be.pullHook("opened", p)
	be.s.Wait()
	be.drain()
	pr := be.pr(7)
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET wip_auto = 1, armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.start(be.pr(7))

	be.endAudit(box, "done", [2]string{"high", "Broken boundary check"})
	firstID := be.auditID()

	// Push new head as a draft, mark the finding fixed as an agent, and report
	// green CI; then delete the event-triggered follow-up audit and put the
	// babysit in needs_person so we prove babysitStep itself recovers
	// already-stalled PRs.
	pushed := p
	pushed.HeadSHA = "8888888bbbb"
	be.pullHook("synchronize", pushed)
	be.s.Wait()
	be.drain()
	agentActor := *be.admin
	agentActor.Agent = "anthropic/opus"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(firstID) + ".1"}, State: "fixed", Note: "fixed in 8888888",
	}); err != nil {
		t.Fatalf("agent mark fixed failed: %v", err)
	}
	be.s.Wait()
	be.ci("8888888bbbb", CheckSuccess)
	be.exec(fmt.Sprintf(`DELETE FROM runner_jobs WHERE source = 'audit' AND source_id > %d`, firstID))
	be.exec(fmt.Sprintf(`DELETE FROM code_audits WHERE id > %d`, firstID))
	be.exec(`UPDATE babysits SET state = 'needs_person', job_id = NULL, wait = 'audit #1 has 1 finding marked fixed by an agent without a verifying follow-up audit (1.1)'`)

	be.step()
	if got := be.audits(); len(got) != 2 || !strings.Contains(got[1], "8888888bbbb") {
		t.Fatalf("babysitStep did not queue verifying follow-up audit: %v", got)
	}
	if b := be.babysit(); (b.State != BabysitWatching && b.State != BabysitWaitingReview) || !strings.Contains(b.Wait, "audit #") {
		t.Fatalf("babysit after recovery step = %s %q, want watching/waiting_review for follow-up audit", b.State, b.Wait)
	}
}

// TestFailedVerifyingFollowUpAuditRetriesAfterCooldown proves that when a
// verifying follow-up audit ends limited/failed (e.g. model quota) while a
// carried audit's agent-marked fix still holds the PR, Waypoint waits out the
// cooldown, automatically retries up to verifyAuditMaxRetries times, and clears
// the hold once the retry succeeds.
func TestFailedVerifyingFollowUpAuditRetriesAfterCooldown(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	pr := be.openMine()
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.start(be.pr(7))

	// Carried review-round audit #1 has a high finding.
	be.endAudit(box, "done", [2]string{"high", "Carried security bug"})
	carriedID := be.auditID()
	be.exec(fmt.Sprintf(`UPDATE code_audits SET request_key = 'review-round:77' WHERE id = %d`, carriedID))

	// Push fix commit and mark 1.1 fixed by an agent, then report green CI.
	be.setClock(be.clockNow().Add(time.Minute))
	be.pushMine("8888888bbbb")
	agentActor := *be.admin
	agentActor.Agent = "anthropic/sonnet"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(carriedID) + ".1"}, State: "fixed", Note: "fixed in 8888888",
	}); err != nil {
		t.Fatalf("agent mark fixed failed: %v", err)
	}
	be.s.Wait()
	be.ci("8888888bbbb", CheckSuccess)

	// Verifying audit #2 was queued on 8888888bbbb; simulate quota exhaustion.
	if got := be.audits(); len(got) != 2 {
		t.Fatalf("expected verifying audit #2 queued, got %v", got)
	}
	secondID := be.auditID()
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = %d`, secondID))
	be.exec(fmt.Sprintf(`UPDATE code_audits SET status = '%s', finished_at = %d WHERE id = %d`, AuditLimited, be.s.nowMS(), secondID))

	// Before cooldown elapses: no retry yet, and babysit watches (does not park).
	be.step()
	if got := be.audits(); len(got) != 2 {
		t.Fatalf("retried verifying audit before cooldown: %v", got)
	}
	if b := be.babysit(); b.State != BabysitWatching {
		t.Fatalf("during retry cooldown babysit = %s %q, want watching", b.State, b.Wait)
	}

	// After cooldown elapses: step retries automatically with a fresh audit #3.
	be.setClock(be.clockNow().Add(verifyAuditRetryCooldown + time.Minute))
	be.step()
	if got := be.audits(); len(got) != 3 || !strings.Contains(got[2], "8888888bbbb") {
		t.Fatalf("expected verifying retry audit #3 after cooldown, got %v", got)
	}
	thirdID := be.auditID()
	if thirdID == secondID {
		t.Fatalf("expected new audit ID after retry, still %d", thirdID)
	}
	be.endAudit(box, "done")
	if r := be.reasons(7); strings.Contains(r, "audit #") {
		t.Fatalf("hold did not clear after retry audit succeeded: %q", r)
	}
}

// TestDraftPRPushWithoutUnverifiedFindingsDoesNotTriggerExtraAudit ensures
// ordinary WIP pushes on a draft PR without unverified agent-fixed findings do
// not spend extra audit quota.
func TestDraftPRPushWithoutUnverifiedFindingsDoesNotTriggerExtraAudit(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.auditBox()
	be.auditOn()
	p := bsPR
	p.Author = be.admin.User.Username
	p.State = "draft"
	be.pullHook("opened", p)
	be.s.Wait()
	be.drain()
	be.endAudit(box, "done") // clean first audit

	pushed := p
	pushed.HeadSHA = "8888888bbbb"
	be.pullHook("synchronize", pushed)
	be.s.Wait()
	be.drain()

	if got := be.audits(); len(got) != 1 {
		t.Fatalf("draft push with no unverified findings triggered extra audit: %v", got)
	}
}

// TestResumeBabysitsPreservesPendingHeldApprovalAndHonorsPushIt proves that a
// server restart (ResumeBabysits) does not kill a babysit waiting on a person's
// protected-file approval, so answering "Push it" applies the approved patch
// instead of looping into a second approval request.
func TestResumeBabysitsPreservesPendingHeldApprovalAndHonorsPushIt(t *testing.T) {
	be, pr, job := protHeldEnv(t)
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"weakens": true, "reason": "It changes CI timeout."}`
	be.finishHeld(job, protHeldCI, false)

	if h := be.heldOf(); h == nil || h.State != heldAsked {
		t.Fatalf("expected heldAsked, got %+v", h)
	}
	if b := be.babysit(); b.State != BabysitNeedsPerson {
		t.Fatalf("expected needs_person, got %+v", b)
	}

	// Simulate Waypoint restarting while the approval request is still open.
	be.s.ResumeBabysits(be.ctx)
	if n := be.babysitCount(); n != 1 {
		t.Fatalf("ResumeBabysits ended babysit waiting on protected-file approval: %d babysits", n)
	}
	if h := be.heldOf(); h == nil || h.State != heldAsked {
		t.Fatalf("held state lost after ResumeBabysits: %+v", h)
	}

	// Answering "Push it" must enqueue the held-patch push job.
	var reqID int64
	if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id LIKE ?`, heldRequestKey+"%").Scan(&reqID); err != nil {
		t.Fatal(err)
	}
	q := be.request(reqID)
	if _, err := be.s.DecideRequest(be.ctx, be.admin, q.Ref, RequestDecision{Decision: "answer", Text: heldPush}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.s.Wait()

	if h := be.heldOf(); h == nil || h.State != heldApplying || len(be.heldJobs()) != 1 {
		t.Fatalf("after Push it: held=%+v heldJobs=%v, want applying with 1 job", h, be.heldJobs())
	}
}

// TestHeldApprovalStillAppliesWhenOldBabysitWasEndedByRestartResume proves that
// an approval request already orphaned by an earlier restart resume still
// applies on "Push it" while the PR remains on the same head, whereas a
// babysit stopped by a person does not.
func TestHeldApprovalStillAppliesWhenOldBabysitWasEndedByRestartResume(t *testing.T) {
	t.Run("orphaned by restart resume", func(t *testing.T) {
		be, pr, job := protHeldEnv(t)
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"weakens": true, "reason": "It changes CI timeout."}`
		be.finishHeld(job, protHeldCI, false)

		// Simulate the pre-fix state where ResumeBabysits ended the old babysit.
		oldID := be.babysit().ID
		be.exec(fmt.Sprintf(`UPDATE babysits SET state = '%s', end_reason = '%s', ended_at = %d WHERE id = %d`,
			BabysitStopped, resumeEnded, be.s.nowMS(), oldID))

		var reqID int64
		if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id LIKE ?`, heldRequestKey+"%").Scan(&reqID); err != nil {
			t.Fatal(err)
		}
		q := be.request(reqID)
		if _, err := be.s.DecideRequest(be.ctx, be.admin, q.Ref, RequestDecision{Decision: "answer", Text: heldPush}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.Wait()

		if len(be.heldJobs()) != 1 {
			t.Fatalf("orphaned held approval did not enqueue push job: heldJobs=%v (pr=%d)", be.heldJobs(), pr.ID)
		}
	})

	t.Run("stopped by person is not applied", func(t *testing.T) {
		be, _, job := protHeldEnv(t)
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"weakens": true, "reason": "It changes CI timeout."}`
		be.finishHeld(job, protHeldCI, false)

		oldID := be.babysit().ID
		be.exec(fmt.Sprintf(`UPDATE babysits SET state = '%s', end_reason = 'stopped by Robin', ended_at = %d WHERE id = %d`,
			BabysitStopped, be.s.nowMS(), oldID))

		var reqID int64
		if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id LIKE ?`, heldRequestKey+"%").Scan(&reqID); err != nil {
			t.Fatal(err)
		}
		q := be.request(reqID)
		if _, err := be.s.DecideRequest(be.ctx, be.admin, q.Ref, RequestDecision{Decision: "answer", Text: heldPush}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.Wait()

		if len(be.heldJobs()) != 0 {
			t.Fatalf("manually stopped babysit unexpectedly applied held patch: heldJobs=%v", be.heldJobs())
		}
	})
}

// TestRepostQueuedNewsSkipsWorkingAndEndedSessionsAndUnblocksIdleSessions
// proves that stale working sessions (including >50 of them, and sessions past
// sessionEndedAfter) neither starve idle sessions behind the LIMIT 50 window
// nor trigger message delivery jobs on timed-out sessions.
func TestRepostQueuedNewsSkipsWorkingAndEndedSessionsAndUnblocksIdleSessions(t *testing.T) {
	a := newAPEnv(t)
	e := a.env
	now := e.s.nowMS()
	oldMsg := now - repostNewsAfter.Milliseconds() - 60_000

	// Seed 55 stale working/timed-out sessions ahead of the real idle session:
	// before the fix, these 55 rows filled LIMIT 50 so the idle session never
	// received its queued audit news.
	for i := range 55 {
		lastSeen := now - 5*time.Minute.Milliseconds()
		if i%2 == 0 {
			lastSeen = now - sessionEndedAfter.Milliseconds() - time.Hour.Milliseconds()
		}
		res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli_id, machine, agent, state, started_at, last_seen_at)
			VALUES (?, ?, 'box', 'google/antigravity', ?, ?, ?)`,
			e.admin.User.ID, fmt.Sprintf("stale-session-%03d", i), SessionWorking, lastSeen, lastSeen)
		if err != nil {
			t.Fatalf("insert stale session %d: %v", i, err)
		}
		sid, _ := res.LastInsertId()
		if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO session_messages(session_id, body, step_key, created_at, passive, agent)
			VALUES (?, 'Audit findings waiting', ?, ?, 0, '')`, sid, fmt.Sprintf("audit:stale:%d", i), oldMsg); err != nil {
			t.Fatalf("insert stale message %d: %v", i, err)
		}
	}

	// Also seed a timed-out session that HAS stopped_at set (older than 24h):
	// postToSession must treat it as ended and never enqueue a JobMessage.
	endedSeen := now - sessionEndedAfter.Milliseconds() - time.Hour.Milliseconds()
	res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli_id, machine, agent, state, started_at, last_seen_at, stopped_at)
		VALUES (?, 'timed-out-stopped', 'box', 'claude', ?, ?, ?, ?)`,
		e.admin.User.ID, SessionWorking, endedSeen, endedSeen, endedSeen)
	if err != nil {
		t.Fatalf("insert timed-out stopped session: %v", err)
	}
	timedOutID, _ := res.LastInsertId()
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO session_messages(session_id, body, step_key, created_at, passive, agent)
		VALUES (?, 'Old audit news', 'audit:2', ?, 0, '')`, timedOutID, oldMsg); err != nil {
		t.Fatalf("insert timed-out message: %v", err)
	}

	// Real idle session at the end (higher ID than all 55 stale sessions).
	res, err = e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli_id, machine, agent, state, started_at, last_seen_at)
		VALUES (?, 'idle-live-session', 'box', 'claude', ?, ?, ?)`,
		e.admin.User.ID, SessionIdle, now-time.Minute.Milliseconds(), now-time.Minute.Milliseconds())
	if err != nil {
		t.Fatalf("insert idle session: %v", err)
	}
	idleID, _ := res.LastInsertId()
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO session_messages(session_id, body, step_key, created_at, passive, agent)
		VALUES (?, 'Audit finished for live session', 'audit:3', ?, 0, '')`, idleID, oldMsg); err != nil {
		t.Fatalf("insert idle message: %v", err)
	}

	jobsBefore := len(a.jobs)
	e.s.repostQueuedNews(e.ctx)

	var deliveredCLI []string
	for _, j := range a.jobs[jobsBefore:] {
		if j.Kind == JobMessage {
			deliveredCLI = append(deliveredCLI, string(j.Input))
		}
	}
	if len(deliveredCLI) != 1 || !strings.Contains(deliveredCLI[0], "idle-live-session") {
		t.Fatalf("repostQueuedNews jobs = %v, want exactly 1 JobMessage for idle-live-session", deliveredCLI)
	}

	// Direct postToSession on the timed-out stopped session must also refuse it.
	jobsBefore = len(a.jobs)
	e.s.postToSession(e.ctx, timedOutID, true)
	if len(a.jobs) != jobsBefore {
		t.Fatalf("postToSession posted to a >24h timed-out session: %+v", a.jobs[jobsBefore:])
	}
}
