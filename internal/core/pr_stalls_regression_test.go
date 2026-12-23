package core

import (
	"encoding/json"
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
	be.exec(fmt.Sprintf(`UPDATE code_audits SET status = '%s', finished_at = %d WHERE id = %d`, AuditFailed, be.s.nowMS(), secondID))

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
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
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
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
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
		// Completing the held push job must update the restart-ended babysit's
		// round state to heldApplied (2932.14).
		heldJobID := be.heldJobs()[0]
		if err := be.s.write(be.ctx, SystemActor(), func(t *tx) error {
			return t.finishRunnerJob(be.ctx, heldJobID, "done", nil, []byte(`{}`), "")
		}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.Wait()
		oldAfter, err := scanBabysit(be.s.db.R.QueryRowContext(be.ctx, `SELECT `+babysitCols+babysitFrom+` WHERE b.id = ?`, oldID))
		if err != nil {
			t.Fatal(err)
		}
		if len(oldAfter.Rounds) == 0 || oldAfter.Rounds[0].Held == nil || oldAfter.Rounds[0].Held.State != heldApplied {
			t.Fatalf("orphaned babysit round after held push finished = %+v, want heldApplied", oldAfter.Rounds)
		}
	})

	t.Run("stopped by person is not applied", func(t *testing.T) {
		be, pr, job := protHeldEnv(t)
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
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
		// finishHeldJob must also ignore a babysit explicitly stopped by a person.
		be.s.finishHeldJob(be.ctx, pr.ID, oldID, 999999)
		oldAfter, err := scanBabysit(be.s.db.R.QueryRowContext(be.ctx, `SELECT `+babysitCols+babysitFrom+` WHERE b.id = ?`, oldID))
		if err != nil {
			t.Fatal(err)
		}
		if len(oldAfter.Rounds) == 0 || oldAfter.Rounds[0].Held == nil || oldAfter.Rounds[0].Held.State != heldAsked {
			t.Fatalf("finishHeldJob mutated person-stopped babysit: %+v", oldAfter.Rounds)
		}
	})

	t.Run("newer babysit stopped by person blocks orphaned approval", func(t *testing.T) {
		be, pr, job := protHeldEnv(t)
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
		be.finishHeld(job, protHeldCI, false)

		oldID := be.babysit().ID
		now := be.s.nowMS()
		be.exec(fmt.Sprintf(`UPDATE babysits SET state = '%s', end_reason = '%s', ended_at = %d WHERE id = %d`,
			BabysitStopped, resumeEnded, now-10_000, oldID))
		// A newer babysit was started after restart and then explicitly stopped by a person.
		be.exec(fmt.Sprintf(`INSERT INTO babysits(pr_id, owner_id, state, end_reason, rounds, created_at, updated_at, ended_at)
			VALUES (%d, %d, '%s', 'stopped by Robin', '[]', %d, %d, %d)`,
			pr.ID, be.admin.User.ID, BabysitStopped, now-5_000, now, now))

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
			t.Fatalf("orphaned approval pushed even though newer babysit was stopped by a person: heldJobs=%v", be.heldJobs())
		}
	})

	t.Run("moved head skips orphaned approval", func(t *testing.T) {
		be, pr, job := protHeldEnv(t)
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
		be.finishHeld(job, protHeldCI, false)

		oldID := be.babysit().ID
		be.exec(fmt.Sprintf(`UPDATE babysits SET state = '%s', end_reason = '%s', ended_at = %d WHERE id = %d`,
			BabysitStopped, resumeEnded, be.s.nowMS(), oldID))
		// Move PR head to an unrelated newer commit (neither r.SHA nor r.PushSHA).
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET head_sha = '9999999ffff' WHERE id = %d`, pr.ID))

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
			t.Fatalf("orphaned approval pushed onto moved PR head: heldJobs=%v", be.heldJobs())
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

	// Also seed 55 idle sessions on an offline machine + left-alone idle sessions
	// with newer last_seen_at so repostQueuedNews must scan past skippable idle
	// sessions instead of starving live online idle sessions behind a 50-row cap.
	for i := range 55 {
		machine := "offline-box"
		var leftAlone any
		if i%5 == 0 {
			machine = "box"
			leftAlone = now - time.Minute.Milliseconds()
		}
		res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli_id, machine, agent, state, started_at, last_seen_at, left_alone_at)
			VALUES (?, ?, ?, 'claude', ?, ?, ?, ?)`,
			e.admin.User.ID, fmt.Sprintf("skippable-idle-%03d", i), machine, SessionIdle, now, now, leftAlone)
		if err != nil {
			t.Fatalf("insert skippable idle session %d: %v", i, err)
		}
		sid, _ := res.LastInsertId()
		if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO session_messages(session_id, body, step_key, created_at, passive, agent)
			VALUES (?, 'Offline audit news', ?, ?, 0, '')`, sid, fmt.Sprintf("audit:skip:%d", i), oldMsg); err != nil {
			t.Fatalf("insert skippable idle message %d: %v", i, err)
		}
	}

	// Real idle session at the end (older last_seen_at and higher ID than the
	// 55 skippable idle sessions).
	res, err = e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli_id, machine, agent, state, started_at, last_seen_at)
		VALUES (?, 'idle-live-session', 'box', 'claude', ?, ?, ?)`,
		e.admin.User.ID, SessionIdle, now-2*time.Minute.Milliseconds(), now-2*time.Minute.Milliseconds())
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

// TestRepostQueuedNewsBoundsWorkPerPass proves that idle sessions which can't
// be posted to (no runner online) cost each repostQueuedNews pass at most
// repostNewsScanMax tries, and a live idle session after them still gets its
// news once the sweep resumes where the last pass stopped (audit 2980.1).
func TestRepostQueuedNewsBoundsWorkPerPass(t *testing.T) {
	a := newAPEnv(t)
	e := a.env
	now := e.s.nowMS()
	oldMsg := now - repostNewsAfter.Milliseconds() - 60_000
	addIdle := func(cli, machine string) int64 {
		t.Helper()
		res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, cli_id, machine, agent, state, started_at, last_seen_at)
			VALUES (?, ?, ?, 'claude', ?, ?, ?)`, e.admin.User.ID, cli, machine, SessionIdle, now, now)
		if err != nil {
			t.Fatal(err)
		}
		sid, _ := res.LastInsertId()
		if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO session_messages(session_id, body, step_key, created_at, passive, agent)
			VALUES (?, 'Audit news', ?, ?, 0, '')`, sid, fmt.Sprintf("audit:bound:%d", sid), oldMsg); err != nil {
			t.Fatal(err)
		}
		return sid
	}
	var offline []int64
	for i := range repostNewsScanMax + 5 {
		offline = append(offline, addIdle(fmt.Sprintf("offline-%03d", i), "offline-box"))
	}
	live := addIdle("idle-live-session", "box")

	messages := func() (n int) {
		for _, j := range a.jobs {
			if j.Kind == JobMessage && strings.Contains(string(j.Input), "idle-live-session") {
				n++
			}
		}
		return n
	}
	e.s.repostQueuedNews(e.ctx)
	if got := e.s.repostNewsAfterID.Load(); got != offline[repostNewsScanMax-1] {
		t.Fatalf("after pass 1 the sweep resumes after session %d, want %d (the %dth tried)", got, offline[repostNewsScanMax-1], repostNewsScanMax)
	}
	if messages() != 0 {
		t.Fatalf("pass 1 reached session %d beyond its scan cap", live)
	}
	e.s.repostQueuedNews(e.ctx)
	if messages() != 1 {
		t.Fatalf("pass 2 did not post the live idle session's news: jobs %+v", a.jobs)
	}
	if got := e.s.repostNewsAfterID.Load(); got != 0 {
		t.Fatalf("after pass 2 the sweep resumes after session %d, want 0 (wrapped)", got)
	}
}

// TestVerifyingCooldownDoesNotBlockBabysitWorkOrHidePersonWaits proves that a
// verifying-audit retry cooldown never blocks normal babysit rounds (e.g. CI
// failure) and never overwrites a non-audit person wait (e.g. requested
// changes) with BabysitWatching (Audits #2933.1, #2932.9).
func TestVerifyingCooldownDoesNotBlockBabysitWorkOrHidePersonWaits(t *testing.T) {
	setupCooldown := func(t *testing.T, ciState string) *bsEnv {
		t.Helper()
		be := newBabysitEnv(t)
		be.runnerOnline()
		box := be.auditBox()
		be.auditOn()
		pr := be.openMine()
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
			be.s.nowMS(), be.admin.User.ID, pr.ID))
		be.start(be.pr(7))

		be.endAudit(box, "done", [2]string{"high", "Carried bug"})
		carriedID := be.auditID()
		be.exec(fmt.Sprintf(`UPDATE code_audits SET request_key = 'review-round:91' WHERE id = %d`, carriedID))

		be.setClock(be.clockNow().Add(time.Minute))
		be.pushMine("8888888bbbb")
		agentActor := *be.admin
		agentActor.Agent = "anthropic/sonnet"
		if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
			IDs: []string{itoa64(carriedID) + ".1"}, State: "fixed", Note: "fixed",
		}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		secondID := be.auditID()
		be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = %d`, secondID))
		be.exec(fmt.Sprintf(`UPDATE code_audits SET status = '%s', finished_at = %d WHERE id = %d`, AuditFailed, be.s.nowMS(), secondID))
		be.ci("8888888bbbb", ciState)
		return be
	}

	t.Run("ci failure starts round during cooldown", func(t *testing.T) {
		be := setupCooldown(t, CheckFailed)
		be.step()
		if len(be.jobs()) != 1 {
			t.Fatalf("expected babysit round job on CI failure during cooldown, got %d jobs (state=%s wait=%q)", len(be.jobs()), be.babysit().State, be.babysit().Wait)
		}
	})

	t.Run("person requested changes stays needs_person during cooldown", func(t *testing.T) {
		be := setupCooldown(t, CheckSuccess)
		pr := be.pr(7)
		be.exec(fmt.Sprintf(`INSERT INTO pr_events(pr_id, kind, actor, bot, created_at) VALUES (%d, 'changes_requested', 'robin', 0, %d)`, pr.ID, be.s.nowMS()))
		be.step()
		b := be.babysit()
		if b.State != BabysitNeedsPerson || !strings.Contains(b.Wait, "robin asked for changes") {
			t.Fatalf("babysit during cooldown with changes_requested = %s %q, want needs_person for robin", b.State, b.Wait)
		}
	})
}

// TestVerifyingRetryBoundaryCapExhaustedMessageAndCouncilPreserved proves:
//   - exact cooldown boundary (< vs ==),
//   - council primary targetFamily and custom models are preserved across retry,
//   - verifyAuditMaxRetries caps automatic retries, and
//   - auditHolds replaces "wait for the follow-up audit" with an actionable
//     exhausted-retries message (Audits #2932.4, #2932.13, #2932.15, #2932.22).
func TestVerifyingRetryBoundaryCapExhaustedMessageAndCouncilPreserved(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	pr := be.openMine()
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.start(be.pr(7))

	be.endAudit(box, "done", [2]string{"high", "Carried security bug"})
	carriedID := be.auditID()
	be.exec(fmt.Sprintf(`UPDATE code_audits SET request_key = 'review-round:92' WHERE id = %d`, carriedID))

	be.setClock(be.clockNow().Add(time.Minute))
	be.pushMine("8888888bbbb")
	agentActor := *be.admin
	agentActor.Agent = "anthropic/sonnet"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(carriedID) + ".1"}, State: "fixed", Note: "fixed",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.ci("8888888bbbb", CheckSuccess)

	// Mark the queued verifying audit #2 as a council primary with target_family
	// and a custom model chain, then end it as AuditFailed.
	secondID := be.auditID()
	finishedAt := be.clockNow()
	customModels := `[{"cli":"cursor","model":"grok-4.7-medium"}]`
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = %d`, secondID))
	be.exec(fmt.Sprintf(`UPDATE code_audits SET status = '%s', finished_at = %d, target_family = 'grok', models = '%s' WHERE id = %d`,
		AuditFailed, finishedAt.UnixMilli(), customModels, secondID))

	// Exact boundary -1ms: must NOT retry yet.
	be.setClock(finishedAt.Add(verifyAuditRetryCooldown - time.Millisecond))
	be.step()
	if got := be.audits(); len(got) != 2 {
		t.Fatalf("retried 1ms before cooldown boundary: %v", got)
	}

	// Exact boundary == verifyAuditRetryCooldown: MUST retry and preserve
	// target_family and custom models.
	be.setClock(finishedAt.Add(verifyAuditRetryCooldown))
	be.step()
	if got := be.audits(); len(got) != 3 {
		t.Fatalf("did not retry at exact cooldown boundary: %v", got)
	}
	thirdID := be.auditID()
	var gotFam, gotModels string
	if err := be.s.db.R.QueryRow(`SELECT coalesce(target_family, ''), coalesce(models, '') FROM code_audits WHERE id = ?`, thirdID).Scan(&gotFam, &gotModels); err != nil {
		t.Fatal(err)
	}
	if gotFam != "grok" || !strings.Contains(gotModels, `"grok-4.7-medium"`) {
		t.Fatalf("retry audit #%d lost council target_family/models: target_family=%q models=%q", thirdID, gotFam, gotModels)
	}

	// Exhaust the remaining retries up to verifyAuditMaxRetries.
	curID := thirdID
	for attempt := 2; attempt <= verifyAuditMaxRetries; attempt++ {
		fin := be.clockNow()
		be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = %d`, curID))
		be.exec(fmt.Sprintf(`UPDATE code_audits SET status = '%s', finished_at = %d WHERE id = %d`, AuditFailed, fin.UnixMilli(), curID))
		be.setClock(fin.Add(verifyAuditRetryCooldown))
		be.step()
		if got := be.audits(); len(got) != 2+attempt {
			t.Fatalf("retry attempt %d not queued: %v", attempt, got)
		}
		curID = be.auditID()
	}

	// Fail the final retry, advance past cooldown, and confirm the cap stops
	// further retries and auditHolds reports the exhausted-retries guidance.
	fin := be.clockNow()
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = %d`, curID))
	be.exec(fmt.Sprintf(`UPDATE code_audits SET status = '%s', finished_at = %d WHERE id = %d`, AuditFailed, fin.UnixMilli(), curID))
	be.setClock(fin.Add(verifyAuditRetryCooldown + time.Minute))
	be.step()
	if got := be.audits(); len(got) != 2+verifyAuditMaxRetries {
		t.Fatalf("exceeded verifyAuditMaxRetries (%d): %v", verifyAuditMaxRetries, got)
	}
	reasons := be.reasons(7)
	if !strings.Contains(reasons, fmt.Sprintf("failed after %d retries", verifyAuditMaxRetries)) || !strings.Contains(reasons, "wp audit rerun") {
		t.Fatalf("exhausted hold message = %q, want retries-exhausted guidance with wp audit rerun", reasons)
	}
}

// TestCheckAuditsRetriesVerifyingFollowUpOnUnarmedDraftWithoutBabysit proves:
//   - a person's fixed mark queues NO verifying audit,
//   - an agent's fixed mark on a moved head queues a verifying audit via the
//     EvCodeAudit findings trigger alone (no babysit),
//   - duplicate push/mark triggers do not duplicate the verifying audit, and
//   - CheckAudits retries a failed verifying audit after cooldown even with no
//     active babysit (Audits #2932.6, #2932.18, #2932.20).
func TestCheckAuditsRetriesVerifyingFollowUpOnUnarmedDraftWithoutBabysit(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.auditBox()
	be.auditOn()
	p := bsPR
	p.Author = be.admin.User.Username
	p.State = "draft"
	be.pullHook("opened", p)
	be.s.Wait()
	be.drain()

	// Audit #1 finds two high findings on initial head 7777777aaaa.
	be.endAudit(box, "done", [2]string{"high", "Bug A"}, [2]string{"high", "Bug B"})
	firstID := be.auditID()

	// Push new head BEFORE any finding is marked fixed: no verifying audit yet.
	be.setClock(be.clockNow().Add(time.Minute))
	pushed := p
	pushed.HeadSHA = "8888888bbbb"
	be.pullHook("synchronize", pushed)
	be.s.Wait()
	be.drain()
	if got := be.audits(); len(got) != 1 {
		t.Fatalf("push without fixed findings queued extra audit: %v", got)
	}

	// Person marks 1.1 fixed: must NOT queue a verifying audit.
	if _, err := be.s.MarkAuditFindings(be.ctx, be.admin, MarkFindings{
		IDs: []string{itoa64(firstID) + ".1"}, State: "fixed", Note: "verified by person",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if got := be.audits(); len(got) != 1 {
		t.Fatalf("person fixed mark unexpectedly queued verifying audit: %v", got)
	}

	// Agent marks 1.2 fixed with NO babysit open: EvCodeAudit(findings) trigger
	// alone must queue verifying audit #2.
	agentActor := *be.admin
	agentActor.Agent = "anthropic/sonnet"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(firstID) + ".2"}, State: "fixed", Note: "fixed in 8888888",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if got := be.audits(); len(got) != 2 || !strings.Contains(got[1], "8888888bbbb") {
		t.Fatalf("agent finding mark without babysit did not queue verifying audit: %v", got)
	}

	// Duplicate push event on the same head must NOT duplicate audit #2.
	be.pullHook("synchronize", pushed)
	be.s.Wait()
	if got := be.audits(); len(got) != 2 {
		t.Fatalf("duplicate push created duplicate verifying audit: %v", got)
	}

	// Fail verifying audit #2; advance clock past cooldown; CheckAudits must
	// retry it automatically even though there is NO babysit on the PR.
	secondID := be.auditID()
	fin := be.clockNow()
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = %d`, secondID))
	be.exec(fmt.Sprintf(`UPDATE code_audits SET status = '%s', finished_at = %d WHERE id = %d`, AuditFailed, fin.UnixMilli(), secondID))
	be.setClock(fin.Add(verifyAuditRetryCooldown))
	be.s.CheckAudits(be.ctx)
	if got := be.audits(); len(got) != 3 || !strings.Contains(got[2], "8888888bbbb") {
		t.Fatalf("CheckAudits did not retry failed verifying audit on unarmed draft PR: %v", got)
	}
}

// cloneRow copies the row id of table with the columns in set replaced by
// the SQL expressions given, and returns the new row's id.
func (be *bsEnv) cloneRow(table string, id int64, set map[string]string) int64 {
	be.t.Helper()
	rows, err := be.s.db.R.QueryContext(be.ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		be.t.Fatal(err)
	}
	var cols, vals []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			be.t.Fatal(err)
		}
		cols = append(cols, c)
		if v, ok := set[c]; ok {
			vals = append(vals, v)
		} else if c == "id" {
			vals = append(vals, "NULL")
		} else {
			vals = append(vals, c)
		}
	}
	if err := rows.Close(); err != nil {
		be.t.Fatal(err)
	}
	res, err := be.s.db.W.ExecContext(be.ctx, fmt.Sprintf(`INSERT INTO %s(%s) SELECT %s FROM %s WHERE id = ?`,
		table, strings.Join(cols, ", "), strings.Join(vals, ", "), table), id)
	if err != nil {
		be.t.Fatal(err)
	}
	newID, _ := res.LastInsertId()
	return newID
}

// TestVerifyingRetrySweepNotStarvedByOlderSkippedAudits proves that older
// failed canonical PR audits the sweep cannot act on (retries exhausted, or no
// agent-marked fix to verify) do not fill the sweep's window ahead of a newer
// pull request whose verifying follow-up audit is due for a retry (Audits
// #2952.2, #2975.1).
func TestVerifyingRetrySweepNotStarvedByOlderSkippedAudits(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.auditBox()
	be.auditOn()
	p := bsPR
	p.Author = be.admin.User.Username
	p.State = "draft"
	be.pullHook("opened", p)
	be.s.Wait()
	be.drain()

	be.endAudit(box, "done", [2]string{"high", "Bug A"})
	firstID := be.auditID()
	be.setClock(be.clockNow().Add(time.Minute))
	pushed := p
	pushed.HeadSHA = "8888888bbbb"
	be.pullHook("synchronize", pushed)
	be.s.Wait()
	be.drain()
	agentActor := *be.admin
	agentActor.Agent = "anthropic/sonnet"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(firstID) + ".1"}, State: "fixed", Note: "fixed in 8888888",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if got := be.audits(); len(got) != 2 {
		t.Fatalf("agent fix did not queue verifying audit: %v", got)
	}
	dueID := be.auditID()
	fin := be.clockNow()
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = %d`, dueID))
	be.exec(fmt.Sprintf(`UPDATE code_audits SET status = '%s', finished_at = %d WHERE id = %d`, AuditFailed, fin.UnixMilli(), dueID))

	// Seed many older failed canonical audits on other open pull requests,
	// all finished before the due one: half have used up their retries, half
	// have no agent-marked fix to verify.
	prID := be.pr(7).ID
	const filler = 2 * verifySweepBatchMax
	for i := range filler {
		num := 1000 + i
		head := fmt.Sprintf("%07dcccc", num)
		otherPR := be.cloneRow("pull_requests", prID, map[string]string{
			"number":   itoa64(int64(num)),
			"head_sha": "'" + head + "'",
			"head_ref": fmt.Sprintf("'filler-%d'", num),
		})
		key := fmt.Sprintf("'pr-audit:%d:%s'", otherPR, head)
		old := itoa64(fin.Add(-time.Hour - time.Duration(filler-i)*time.Minute).UnixMilli())
		be.cloneRow("code_audits", dueID, map[string]string{
			"pr_id": itoa64(otherPR), "ref": "'" + head + "'", "request_key": key, "finished_at": old,
		})
		if i%2 == 0 {
			for r := range verifyAuditMaxRetries {
				be.cloneRow("code_audits", dueID, map[string]string{
					"pr_id": itoa64(otherPR), "ref": "'" + head + "'", "finished_at": old,
					"request_key": fmt.Sprintf("%s || ':verify-retry:%d'", key, r),
				})
			}
		}
	}

	be.setClock(fin.Add(verifyAuditRetryCooldown))
	be.s.CheckAudits(be.ctx)
	if got := be.audits(); len(got) != 3 || !strings.Contains(got[2], "8888888bbbb") {
		t.Fatalf("older skipped audits starved the due verifying retry: %v", got)
	}
}

// TestVerifyingRetrySweepBoundsWorkPerPass proves that PRs sitting on a failed
// canonical audit that never start a verifying retry (here: the agent-marked
// fix is on the current head, so nothing is unverified) cost each
// CheckAudits pass at most verifySweepScanMax checks, and still cannot keep a
// due PR from its retry: the sweep resumes where the last pass stopped and
// wraps around (audit 2980.1).
func TestVerifyingRetrySweepBoundsWorkPerPass(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.auditBox()
	be.auditOn()
	p := bsPR
	p.Author = be.admin.User.Username
	p.State = "draft"
	be.pullHook("opened", p)
	be.s.Wait()
	be.drain()

	be.endAudit(box, "done", [2]string{"high", "Bug A"})
	firstID := be.auditID()
	be.setClock(be.clockNow().Add(time.Minute))
	pushed := p
	pushed.HeadSHA = "8888888bbbb"
	be.pullHook("synchronize", pushed)
	be.s.Wait()
	be.drain()
	agentActor := *be.admin
	agentActor.Agent = "anthropic/sonnet"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(firstID) + ".1"}, State: "fixed", Note: "fixed in 8888888",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if got := be.audits(); len(got) != 2 {
		t.Fatalf("agent fix did not queue verifying audit: %v", got)
	}
	dueID := be.auditID()
	fin := be.clockNow()
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = %d`, dueID))
	be.exec(fmt.Sprintf(`UPDATE code_audits SET status = '%s', finished_at = %d WHERE id = %d`, AuditFailed, fin.UnixMilli(), dueID))
	var findingID int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM code_audit_findings WHERE audit_id = ?`, firstID).Scan(&findingID); err != nil {
		t.Fatal(err)
	}

	// Filler PRs, all after the due one by id, each with a failed canonical
	// audit past its cooldown and an agent-fixed finding on an audit of its
	// current head: the query keeps them, but none ever starts a retry.
	prID := be.pr(7).ID
	const filler = verifySweepScanMax + 10
	for i := range filler {
		num := 1000 + i
		head := fmt.Sprintf("%07dcccc", num)
		otherPR := be.cloneRow("pull_requests", prID, map[string]string{
			"number":   itoa64(int64(num)),
			"head_sha": "'" + head + "'",
			"head_ref": fmt.Sprintf("'filler-%d'", num),
		})
		old := itoa64(fin.Add(-time.Hour).UnixMilli())
		done := be.cloneRow("code_audits", firstID, map[string]string{
			"pr_id": itoa64(otherPR), "ref": "'" + head + "'", "to_sha": "'" + head + "'",
			"request_key": fmt.Sprintf("'filler-done:%d'", otherPR), "finished_at": old,
		})
		be.cloneRow("code_audit_findings", findingID, map[string]string{"audit_id": itoa64(done)})
		be.cloneRow("code_audits", dueID, map[string]string{
			"pr_id": itoa64(otherPR), "ref": "'" + head + "'",
			"request_key": fmt.Sprintf("'pr-audit:%d:%s'", otherPR, head), "finished_at": old,
		})
	}

	// Start the pass just after the due PR, as if an earlier pass stopped there.
	be.s.verifySweepAfter.Store(prID)
	be.setClock(fin.Add(verifyAuditRetryCooldown))
	be.s.CheckAudits(be.ctx)
	if got := be.audits(); len(got) != 2 {
		t.Fatalf("filler PRs started audits: %v", got)
	}
	// One pass checked exactly verifySweepScanMax filler PRs, no more.
	var nth int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM pull_requests WHERE id > ? ORDER BY id LIMIT 1 OFFSET ?`,
		prID, verifySweepScanMax-1).Scan(&nth); err != nil {
		t.Fatal(err)
	}
	if got := be.s.verifySweepAfter.Load(); got != nth {
		t.Fatalf("after pass 1 the sweep resumes after PR %d, want %d (the %dth filler)", got, nth, verifySweepScanMax)
	}
	// The second pass reads the last fillers and wraps; the third reaches the due PR.
	be.s.CheckAudits(be.ctx)
	if got := be.s.verifySweepAfter.Load(); got != 0 {
		t.Fatalf("after pass 2 the sweep resumes after PR %d, want 0 (wrapped)", got)
	}
	be.s.CheckAudits(be.ctx)
	if got := be.audits(); len(got) != 3 || !strings.Contains(got[2], "8888888bbbb") {
		t.Fatalf("due verifying retry not started after the sweep wrapped: %v", got)
	}
}

// TestVerifyingRetrySkipsForkAndOutsidePRs proves that fork PRs and outside PRs
// are excluded from automatic verifying follow-up retries (Audit #2932.22).
func TestVerifyingRetrySkipsForkAndOutsidePRs(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"fork PR", `UPDATE pull_requests SET head_repo = 'someone/fork' WHERE number = 7`},
		{"outside PR", `UPDATE pull_requests SET outside = 1 WHERE number = 7`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			box := be.auditBox()
			be.auditOn()
			pr := be.openMine()
			be.endAudit(box, "done", [2]string{"high", "Carried bug"})
			firstID := be.auditID()

			be.setClock(be.clockNow().Add(time.Minute))
			be.pushMine("8888888bbbb")
			agentActor := *be.admin
			agentActor.Agent = "anthropic/sonnet"
			if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
				IDs: []string{itoa64(firstID) + ".1"}, State: "fixed", Note: "fixed",
			}); err != nil {
				t.Fatal(err)
			}
			be.s.Wait()
			secondID := be.auditID()
			fin := be.clockNow()
			be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = %d`, secondID))
			be.exec(fmt.Sprintf(`UPDATE code_audits SET status = '%s', finished_at = %d WHERE id = %d`, AuditFailed, fin.UnixMilli(), secondID))
			be.exec(tc.sql)

			be.setClock(fin.Add(verifyAuditRetryCooldown + time.Minute))
			gotPR := be.pr(7)
			if waiting, retryLater := be.s.ensureVerifyingFollowUpAudit(be.ctx, gotPR); waiting || retryLater {
				t.Fatalf("%s: ensureVerifyingFollowUpAudit = (%v, %v), want (false, false) for pr=%d", tc.name, waiting, retryLater, pr.ID)
			}
			if got := be.audits(); len(got) != 2 {
				t.Fatalf("%s: unexpectedly queued retry audit: %v", tc.name, got)
			}
		})
	}
}

// TestHeldEditPushAndApplyingHeadHandling proves:
//   - a round that both pushed (r.PushSHA) and held a protected-file patch waits
//     for approval and is protected across ResumeBabysits,
//   - an applying held edit still blocks a new round after its push moves
//     pr.HeadSHA, and
//   - head scoping & multi-round scans behave properly (Audits #2932.1, #2932.19).
func TestHeldEditPushAndApplyingHeadHandling(t *testing.T) {
	t.Run("round that pushed and held still waits for approval on PushSHA", func(t *testing.T) {
		be, pr, job := protHeldEnv(t)
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
			be.s.nowMS(), be.admin.User.ID, pr.ID))
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
		// finishHeld sets Pushed=true, PushSHA="abc1234", and Held=heldAsked on r.SHA="7777777aaaa".
		be.finishHeld(job, protHeldCI, false)

		// Forge now reports the pushed head abc1234 with failing CI (clear any
		// queued review bot run triggered by the push so step reaches babysitRoundBy).
		be.push("abc1234")
		be.exec(`DELETE FROM bot_runs`)
		be.ci("abc1234", CheckFailed)
		be.step()

		if b := be.babysit(); b.State != BabysitNeedsPerson || !strings.Contains(b.Wait, "waits for your approval") {
			t.Fatalf("babysit on PushSHA with pending held approval = %s %q, want needs_person waiting for approval", b.State, b.Wait)
		}
		if len(be.jobs()) != 1 {
			t.Fatalf("started a second round while push+hold round waited for approval: %d jobs", len(be.jobs()))
		}
		be.s.ResumeBabysits(be.ctx)
		if be.babysitCount() != 1 {
			t.Fatalf("ResumeBabysits ended babysit with push+hold approval on PushSHA: %d babysits", be.babysitCount())
		}
	})

	t.Run("applying held edit blocks new round after head moves", func(t *testing.T) {
		be, _, job := protHeldEnv(t)
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldSays(heldAllow, false, true, true, "Safe cleanup.")
		be.finishHeld(job, protHeldCI, false)
		if h := be.heldOf(); h == nil || h.State != heldApplying {
			t.Fatalf("expected heldApplying, got %+v", h)
		}

		// Simulate the applying push job moving pr.HeadSHA to a new commit while
		// the held job is still running (before finishHeldJob runs).
		be.push("fedcba98765")
		be.exec(`DELETE FROM bot_runs`)
		be.ci("fedcba98765", CheckFailed)
		be.step()

		if b := be.babysit(); b.State != BabysitWatching || !strings.Contains(b.Wait, "is being pushed") {
			t.Fatalf("babysit while held push applying on moved head = %s %q, want watching/is being pushed", b.State, b.Wait)
		}
		if len(be.jobs()) != 1 {
			t.Fatalf("started a new round while held push was still applying: %d jobs", len(be.jobs()))
		}
	})

	t.Run("multi-round and older-head scoping", func(t *testing.T) {
		b := &Babysit{
			Rounds: []BabysitRound{
				{N: 1, SHA: "aaaa1111", Held: &HeldEdit{State: heldJudging, Files: []string{protHeldCI}}},
				{N: 2, SHA: "bbbb2222", Held: &HeldEdit{State: heldAsked, Files: []string{protHeldCI}}},
				{N: 3, SHA: "bbbb2222"},
			},
		}
		// Older-head heldJudging must not hold new head bbbb2222.
		if r := pendingHeldRound(b, "bbbb2222"); r != nil {
			t.Fatalf("pendingHeldRound matched older-head judging round: %+v", r)
		}
		// Earlier current-head heldAsked must hold even when round 3 has no Held.
		if r := activeHeldRound(b, "bbbb2222"); r == nil || r.N != 2 {
			t.Fatalf("activeHeldRound on bbbb2222 = %+v, want round 2", r)
		}
		// Completely new head cccc3333 has no active held edit (so resume proceeds).
		if hasActiveHeldEdit(b, "cccc3333") {
			t.Fatalf("hasActiveHeldEdit unexpectedly true for unrelated newer head cccc3333")
		}
	})
}

// TestLostDeclinedOrDismissedHeldRequestRecoversOnStep proves:
//   - when a held-edit request is dismissed/declined directly in DB (lost event),
//     heldWait transitions it to heldDeclined instead of parking forever (#2933.2),
//   - a resumeEnded stopped babysit with an open heldAsked is not replaced by
//     ResumeBabysits (#2932.5).
func TestLostDeclinedOrDismissedHeldRequestRecoversOnStep(t *testing.T) {
	t.Run("lost dismissed answer recovers in heldWait", func(t *testing.T) {
		be, pr, job := protHeldEnv(t)
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
			be.s.nowMS(), be.admin.User.ID, pr.ID))
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
		be.finishHeld(job, protHeldCI, true)
		if h := be.heldOf(); h == nil || h.State != heldAsked {
			t.Fatalf("expected heldAsked, got %+v", h)
		}

		// Dismiss the request directly in DB, simulating a lost event on restart.
		be.exec(fmt.Sprintf(`UPDATE requests SET state = '%s' WHERE id = %d`, RequestDismissed, be.heldOf().Request))
		be.s.ResumeBabysits(be.ctx)
		be.step()

		if h := be.heldOf(); h == nil || h.State != heldDeclined {
			t.Fatalf("held state after lost dismiss + step = %+v, want heldDeclined", h)
		}
		if b := be.babysit(); strings.Contains(b.Wait, "waits for your approval") {
			t.Fatalf("babysit still parked waiting for approval after request dismissed: %s %q", b.State, b.Wait)
		}
	})

	t.Run("resumeEnded stopped babysit with open heldAsked is not replaced", func(t *testing.T) {
		be, pr, job := protHeldEnv(t)
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
			be.s.nowMS(), be.admin.User.ID, pr.ID))
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
		be.finishHeld(job, protHeldCI, true)

		old := be.babysit()
		rawRounds, _ := json.Marshal(old.Rounds)
		be.exec(fmt.Sprintf(`UPDATE babysits SET state = '%s', end_reason = '%s', ended_at = %d, rounds = '%s' WHERE id = %d`,
			BabysitStopped, resumeEnded, be.s.nowMS(), strings.ReplaceAll(string(rawRounds), "'", "''"), old.ID))

		be.s.ResumeBabysits(be.ctx)
		if be.babysitCount() != 1 {
			t.Fatalf("ResumeBabysits replaced resumeEnded babysit with open heldAsked: %d babysits", be.babysitCount())
		}
	})
}

// TestBabysitSelfHealsFalseCarryAndQueuesVerifyingAudit reproduces the
// Assistant/JobHunt#479 / WP-2567 incident: a multi-commit forward push was
// falsely carried from the audited head while Forgejo's /pulls/N.diff lagged,
// leaving carried_sha set and the babysitter parked in needs_person over
// unverified agent-marked fixes. Both babysitStep and CheckAudits must
// invalidate the false carry, queue a verifying follow-up audit on the real
// head, and resume watching automatically.
func TestBabysitSelfHealsFalseCarryAndQueuesVerifyingAudit(t *testing.T) {
	const (
		auditedSHA = "cabc3a01111"
		midSHA     = "035171e2222"
		pushedSHA  = "7506dec3333"
	)
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	p := bsPR
	p.Author = be.admin.User.Username
	p.HeadSHA = auditedSHA
	be.pullHook("opened", p)
	be.s.Wait()
	be.drain()
	pr := be.pr(7)
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.start(be.pr(7))

	// Audit #1 on cabc3a0 finds a high defect; an agent marks it fixed.
	be.endAudit(box, "done", [2]string{"high", "Label-form sponsorship denial fails"})
	firstID := be.auditID()
	agentActor := *be.admin
	agentActor.Agent = "google/gemini-4-neon-high"
	// Allow mark by pushing the new head first, then corrupting carried_sha to
	// simulate the pre-fix Forgejo stale-diff false carry in production.
	pushed := p
	pushed.HeadSHA = pushedSHA
	be.fg.parents = map[string][]string{
		pushedSHA: {midSHA},
		midSHA:    {auditedSHA},
	}
	be.pullHook("synchronize", pushed)
	be.s.Wait()
	be.drain()
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(firstID) + ".1"}, State: "fixed", Note: "fixed in 035171e1",
	}); err != nil {
		t.Fatalf("agent mark fixed failed: %v", err)
	}
	be.s.Wait()
	be.ci(pushedSHA, CheckSuccess)

	// Remove any auto-queued audit or completed review on pushedSHA and inject
	// the pre-fix false carry + skipped bot_run + needs_person babysit state
	// observed on Assistant/JobHunt#479.
	be.exec(fmt.Sprintf(`DELETE FROM runner_jobs WHERE source = 'audit' AND source_id > %d`, firstID))
	be.exec(fmt.Sprintf(`DELETE FROM code_audits WHERE id > %d`, firstID))
	be.exec(fmt.Sprintf(`DELETE FROM bot_runs WHERE pr_id = %d AND lower(head_sha) = lower('%s')`, pr.ID, pushedSHA))
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET carried_sha = '%s', carried_from_sha = '%s', carried_at = %d WHERE id = %d`,
		pushedSHA, auditedSHA, be.s.nowMS(), pr.ID))
	be.exec(fmt.Sprintf(`INSERT OR REPLACE INTO reviewed_heads(pr_id, automation_id, head_sha, diff_hash, summary, content_sha, content_at, carried, from_sha, created_at)
		VALUES (%d, -1, '%s', 'stalehash', '', '%s', %d, 1, '%s', %d)`,
		pr.ID, pushedSHA, auditedSHA, be.s.nowMS(), auditedSHA, be.s.nowMS()))
	// Seed the false-carry skipped bot_run ("Same change as ...") that previously
	// kept computeGate green and signedOff true even after carried_sha was cleared (5491.2).
	be.exec(fmt.Sprintf(`INSERT INTO bot_runs(project_id, pr_id, kind, head_sha, status, summary, created_at, finished_at)
		VALUES (%d, %d, 'review', '%s', 'skipped', 'Same change as cabc3a0, already reviewed: No issues found', %d, %d)`,
		be.p.ID, pr.ID, pushedSHA, be.s.nowMS(), be.s.nowMS()))
	be.exec(`UPDATE babysits SET state = 'needs_person', job_id = NULL, wait = 'audit #1 has 1 finding marked fixed by an agent without a verifying follow-up audit (1.1): push the fix and wait for the follow-up audit, or have a person confirm'`)

	// Stepping the babysit must invalidate the false carry + its skipped bot_run,
	// requeue review, and move out of needs_person (into watching for the fresh review).
	be.step()
	if got := be.pr(7); got.carriedSHA != "" {
		t.Fatalf("false carry was not cleared: carriedSHA=%q", got.carriedSHA)
	}
	prNow := be.pr(7)
	if be.s.signedOff(be.ctx, &BotRun{PR: prNow}, pushedSHA, true) {
		t.Fatalf("signedOff stayed true after invalidating false-carry skipped bot_run")
	}
	if _, note, _, _, gerr := be.s.computeGate(be.ctx, prNow, "medium"); gerr != nil || note == "Reviewed: no issues found" {
		t.Fatalf("computeGate kept false-carry sign-off after invalidation: note=%q err=%v", note, gerr)
	}
	if b := be.babysit(); b.State == BabysitNeedsPerson {
		t.Fatalf("babysit stayed in needs_person after false-carry recovery: %s %q", b.State, b.Wait)
	}

	// Once the requeued review completes, the next step queues the verifying follow-up audit.
	be.drain()
	be.step()
	if got := be.audits(); len(got) != 2 || !strings.Contains(got[1], pushedSHA) {
		t.Fatalf("verifying follow-up audit not queued after clearing false carry: %v", got)
	}

	// Completing the verifying follow-up audit cleanly clears the hold.
	be.endAudit(box, "done")
	be.step()
	if r := be.reasons(7); strings.Contains(r, "without a verifying follow-up audit") {
		t.Fatalf("unverified hold remained after verifying audit finished: %q", r)
	}
}

// Audit #5491.3 and #5491.11: false carries with NO agent-marked findings must
// still be self-healed on babysitStep, and both the non-carry parent-shape and
// live diff-hash mismatch branches of invalidateFalseCarry must clear the carry.
func TestBabysitSelfHealsFalseCarryWithoutFindingsAndAllBranches(t *testing.T) {
	for _, tc := range []struct {
		name       string
		parents    map[string][]string
		storedHash string
	}{
		{
			name: "multi_commit_no_findings",
			parents: map[string][]string{
				"7506dec3333": {"035171e2222"},
				"035171e2222": {"cabc3a01111"},
			},
			storedHash: "", // proves Contains branch fires without needing diff hash
		},
		{
			name: "non_carry_parent_shape",
			parents: map[string][]string{
				"7506dec3333": {"other111111", "other222222", "other333333"},
			},
			storedHash: "", // proves default non-carry parent-shape branch fires
		},
		{
			name: "merge_shape_live_diff_mismatch",
			parents: map[string][]string{
				"7506dec3333": {"cabc3a01111", "basebase01"},
			},
			storedHash: "stalehash-mismatch", // valid merge shape; live diff hash mismatch clears carry
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			p := bsPR
			p.Author = be.admin.User.Username
			p.HeadSHA = "7506dec3333"
			be.pullHook("opened", p)
			be.s.Wait()
			be.drain()
			pr := be.pr(7)
			be.sg.parents = tc.parents
			be.fg.parents = tc.parents
			be.exec(fmt.Sprintf(`DELETE FROM bot_runs WHERE pr_id = %d AND lower(head_sha) = lower('7506dec3333')`, pr.ID))
			be.exec(fmt.Sprintf(`UPDATE pull_requests SET carried_sha = '7506dec3333', carried_from_sha = 'cabc3a01111', carried_at = %d WHERE id = %d`,
				be.s.nowMS(), pr.ID))
			be.exec(fmt.Sprintf(`INSERT OR REPLACE INTO reviewed_heads(pr_id, automation_id, head_sha, diff_hash, summary, content_sha, content_at, carried, from_sha, created_at)
				VALUES (%d, -1, '7506dec3333', '%s', '', 'cabc3a01111', %d, 1, 'cabc3a01111', %d)`,
				pr.ID, tc.storedHash, be.s.nowMS(), be.s.nowMS()))
			be.exec(fmt.Sprintf(`INSERT INTO bot_runs(project_id, pr_id, kind, head_sha, status, summary, created_at, finished_at)
				VALUES (%d, %d, 'review', '7506dec3333', 'skipped', 'Same change as cabc3a0, already reviewed: No issues found', %d, %d)`,
				be.p.ID, pr.ID, be.s.nowMS(), be.s.nowMS()))
			be.start(be.pr(7))
			// Babysitting armed it. Armed, passing CI lets the false carry's
			// sign-off merge it, racing the step that clears the carry: a step
			// that reads "merged" ends the babysit without looking.
			be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = NULL WHERE id = %d`, pr.ID))
			be.ci("7506dec3333", CheckSuccess)
			be.step()
			prNow := be.pr(7)
			if prNow.carriedSHA != "" {
				t.Fatalf("%s: false carry was not cleared: carriedSHA=%q", tc.name, prNow.carriedSHA)
			}
			if be.s.signedOff(be.ctx, &BotRun{PR: prNow}, "7506dec3333", true) {
				t.Fatalf("%s: signedOff stayed true after invalidating false-carry skipped bot_run", tc.name)
			}
			if _, note, _, _, err := be.s.computeGate(be.ctx, prNow, "medium"); err != nil || note == "Reviewed: no issues found" {
				t.Fatalf("%s: computeGate kept false-carry sign-off: note=%q err=%v", tc.name, note, err)
			}
			var invalidated, requeued int
			if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM bot_runs WHERE pr_id = ? AND kind = 'review' AND lower(head_sha) = lower('7506dec3333') AND status = 'failed' AND error LIKE 'invalidated false carry%'`, pr.ID).Scan(&invalidated); err != nil || invalidated != 1 {
				t.Fatalf("%s: expected 1 invalidated false-carry bot_run, got %d (err=%v)", tc.name, invalidated, err)
			}
			if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM bot_runs WHERE pr_id = ? AND kind = 'review' AND lower(head_sha) = lower('7506dec3333') AND status != 'failed'`, pr.ID).Scan(&requeued); err != nil || requeued != 1 {
				t.Fatalf("%s: expected 1 requeued review bot_run, got %d (err=%v)", tc.name, requeued, err)
			}
		})
	}
}

// Audit #5491.4: if a verifying audit V1 created AFTER an agent's fix mark on
// the new head reports its own open high finding V1.1, ensureVerifyingFollowUpAuditState
// must NOT replace V1 with a second audit V2 on the unchanged head, and V1.1
// must continue holding the merge.
func TestVerifyingAuditWithOpenHighFindingNotOverwrittenOnSameHead(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	p := bsPR
	p.Author = be.admin.User.Username
	be.pullHook("opened", p)
	be.s.Wait()
	be.drain()
	be.start(be.pr(7))

	// Audit #1 on initial head is a carried review-round audit with a high finding.
	be.endAudit(box, "done", [2]string{"high", "Original bug"})
	firstID := be.auditID()
	be.exec(fmt.Sprintf(`UPDATE code_audits SET request_key = 'review-round:777:audit' WHERE id = %d`, firstID))

	// Push new head first (so MarkAuditFindings allows marking fixed), mark 1.1
	// fixed by agent, then advance clock so V1 is created AFTER decided_at.
	pushed := p
	pushed.HeadSHA = "8888888bbbb"
	be.pullHook("synchronize", pushed)
	be.s.Wait()
	be.drain()
	be.exec(fmt.Sprintf(`DELETE FROM runner_jobs WHERE source = 'audit' AND source_id > %d`, firstID))
	be.exec(fmt.Sprintf(`DELETE FROM code_audits WHERE id > %d`, firstID))
	agentActor := *be.admin
	agentActor.Agent = "anthropic/claude-sonnet-5-5"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(firstID) + ".1"}, State: "fixed", Note: "fixed",
	}); err != nil {
		t.Fatalf("mark fixed: %v", err)
	}
	be.setClock(be.clockNow().Add(2 * time.Minute))
	be.ci("8888888bbbb", CheckSuccess)
	be.step()

	// Finish verifying audit V1 on 8888888bbbb WITH its own open high finding.
	be.endAudit(box, "done", [2]string{"high", "New regression on 8888888"})
	v1ID := be.auditID()

	// Re-running ensureVerifyingFollowUpAuditState must NOT queue V2 on 8888888bbbb.
	st := be.s.ensureVerifyingFollowUpAuditState(be.ctx, be.pr(7))
	if st.started {
		t.Fatalf("unexpectedly queued a replacement audit over V1 #%d on unchanged head", v1ID)
	}
	if got := be.audits(); len(got) != 2 {
		t.Fatalf("expected exactly 2 audits (original + V1), got %d: %v", len(got), got)
	}
	if r := be.reasons(7); !strings.Contains(r, fmt.Sprintf("%d.1", v1ID)) {
		t.Fatalf("V1 open high finding %d.1 stopped holding merge: %q", v1ID, r)
	}
}

// Audit #5497.1 & #5497.7:
//   - If V0 on head H was created BEFORE an agent marked an older finding fixed
//     and V0 finishes with its own open high finding V0.1, rotating V0 to
//     :prior-verify:<V0> to queue V1 on H must NEVER drop V0.1 from auditHolds
//     or auditTodo even when V1 finishes clean.
//   - sweepVerifyingFollowUpAudits must select a PR whose current head only has
//     a done canonical audit created before the fix mark.
func TestReplacedSameHeadAuditRetainsOpenHighFindingsAndSweepSelectsIt(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	p := bsPR
	p.Author = be.admin.User.Username
	be.pullHook("opened", p)
	be.s.Wait()
	be.drain()
	be.start(be.pr(7))

	// Audit #1 on initial head is a carried review-round audit with a high defect.
	be.endAudit(box, "done", [2]string{"high", "Original carried defect"})
	firstID := be.auditID()
	be.exec(fmt.Sprintf(`UPDATE code_audits SET request_key = 'review-round:778:audit' WHERE id = %d`, firstID))

	// Push head H and finish V0 on H WITH its own open high finding BEFORE marking 1.1 fixed.
	pushed := p
	pushed.HeadSHA = "9999999cccc"
	be.pullHook("synchronize", pushed)
	be.s.Wait()
	be.drain()
	be.s.requestPRAudit(be.ctx, be.pr(7).ID)
	be.s.Wait()
	be.endAudit(box, "done", [2]string{"high", "V0 new high defect on H"})
	v0ID := be.auditID()

	// Advance clock so decided_at is strictly after V0's created_at, then mark 1.1 fixed.
	be.setClock(be.clockNow().Add(5 * time.Minute))
	be.exec(fmt.Sprintf(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'anthropic/claude-sonnet-5-5', decided_at = %d WHERE audit_id = %d AND ordinal = 1`,
		be.s.nowMS(), firstID))

	// sweepVerifyingFollowUpAudits must select this PR and queue V1 (replacing V0's key).
	be.s.verifySweepAfter.Store(0)
	be.s.sweepVerifyingFollowUpAudits(be.ctx)
	be.s.Wait()
	if got := be.audits(); len(got) < 3 {
		t.Fatalf("sweepVerifyingFollowUpAudits did not queue V1 over predating done V0: %v", got)
	}

	// Finish V1 cleanly with zero findings.
	be.endAudit(box, "done")
	v1ID := be.auditID()
	if v1ID == v0ID {
		t.Fatalf("expected distinct V1 audit after rotating V0 #%d", v0ID)
	}

	// V0.1 MUST still appear in both auditTodo and merge holds (auditHolds).
	wantID := fmt.Sprintf("%d.1", v0ID)
	todo := be.s.auditTodo(be.ctx, be.pr(7).ID)
	foundTodo := false
	for _, f := range todo {
		if f.ID == wantID {
			foundTodo = true
			break
		}
	}
	if !foundTodo {
		t.Fatalf("auditTodo dropped rotated V0 finding %s after clean V1 #%d: %+v", wantID, v1ID, todo)
	}
	if r := be.reasons(7); !strings.Contains(r, wantID) {
		t.Fatalf("merge holds dropped rotated V0 finding %s after clean V1 #%d: %q", wantID, v1ID, r)
	}
}

// TestVerifyingFollowUpAuditNotBlockedByPriorDoneAuditOnSameHead proves that a
// done PR audit created before an agent marked a carried finding fixed cannot
// block ensureVerifyingFollowUpAuditState from queueing a fresh verifying audit.
func TestVerifyingFollowUpAuditNotBlockedByPriorDoneAuditOnSameHead(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	p := bsPR
	p.Author = be.admin.User.Username
	be.pullHook("opened", p)
	be.s.Wait()
	be.drain()
	pr := be.pr(7)
	be.start(pr)

	// Audit #1 on initial head is a carried review-round audit with a high defect.
	be.endAudit(box, "done", [2]string{"high", "Missing null check"})
	firstID := be.auditID()
	be.exec(fmt.Sprintf(`UPDATE code_audits SET request_key = 'review-round:999:audit' WHERE id = %d`, firstID))

	// Push new head; Audit #2 runs and finishes on 8888888bbbb BEFORE finding 1.1 is marked fixed.
	pushed := p
	pushed.HeadSHA = "8888888bbbb"
	be.pullHook("synchronize", pushed)
	be.s.Wait()
	be.drain()
	be.s.requestPRAudit(be.ctx, be.pr(7).ID)
	be.s.Wait()
	be.endAudit(box, "done")
	secondID := be.auditID()

	// Advance clock so decided_at is strictly after Audit #2's created_at, then mark 1.1 fixed.
	be.setClock(be.clockNow().Add(5 * time.Minute))
	agentActor := *be.admin
	agentActor.Agent = "anthropic/claude-sonnet-5-5"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(firstID) + ".1"}, State: "fixed", Note: "already fixed in 8888888",
	}); err != nil {
		t.Fatalf("mark fixed: %v", err)
	}
	be.s.Wait()
	be.ci("8888888bbbb", CheckSuccess)
	be.step()

	got := be.audits()
	if len(got) < 3 || !strings.Contains(got[len(got)-1], "8888888bbbb") {
		t.Fatalf("prior done audit #%d blocked queueing a verifying follow-up audit after late fix mark: %v", secondID, got)
	}
	if b := be.babysit(); b.State == BabysitNeedsPerson {
		t.Fatalf("babysit entered needs_person instead of waiting for verifying audit: %+v", b)
	}

	// The verifying audit fails: the hold still says when it is retried, though
	// the older done audit of this head (now rotated aside) predates the mark.
	be.exec(fmt.Sprintf(`UPDATE code_audits SET status = 'failed', error = 'plan spent', finished_at = %d WHERE id = (SELECT max(id) FROM code_audits)`, be.s.nowMS()))
	if r := be.reasons(7); !strings.Contains(r, "Waypoint retries it") {
		t.Fatalf("hold dropped the scheduled retry: %q", r)
	}
}

// TestBabysitRecoversAgentFixedFindingWithoutNewCommit proves that if an agent
// marks a regular PR audit high finding fixed without advancing the PR head,
// the babysitter dispatches a recovery round instead of parking immediately in
// needs_person at round 0/25.
func TestBabysitRecoversAgentFixedFindingWithoutNewCommit(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	p := bsPR
	p.Author = be.admin.User.Username
	be.pullHook("opened", p)
	be.s.Wait()
	be.drain()
	be.start(be.pr(7))

	// Audit #1 finds a high defect on 7777777aaaa.
	be.endAudit(box, "done", [2]string{"high", "Unchecked error return"})
	firstID := be.auditID()
	be.ci("7777777aaaa", CheckSuccess)

	// Simulate an agent marking 1.1 fixed while HEAD is still 7777777aaaa (e.g.
	// a round marked fixed and failed to push, or direct DB/round-own mark).
	be.exec(fmt.Sprintf(`UPDATE code_audit_findings SET state = 'fixed', decided_by = NULL, decided_agent = 'anthropic/claude-code', decided_at = %d WHERE audit_id = %d AND ordinal = 1`,
		be.s.nowMS(), firstID))

	// Stepping the babysit must dispatch a recovery round rather than immediately
	// parking in needs_person at round 0.
	be.step()
	jobs := be.jobs()
	if len(jobs) != 1 {
		b := be.babysit()
		t.Fatalf("expected 1 recovery round job for unpushed agent-fixed finding, got %d jobs (babysit=%s %q)", len(jobs), b.State, b.Wait)
	}
	if b := be.babysit(); b.State == BabysitNeedsPerson {
		t.Fatalf("babysit entered needs_person instead of dispatching recovery round: %+v", b)
	}

	// Audit #5505.1: simulate Round 1 carrying 1.1, marking it fixed without pushing,
	// and ending; stepping the babysitter must queue Recovery Round 2 whose prompt
	// includes 1.1 AND the "[marked fixed without a new commit]" guidance.
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'done', finished_at = %d WHERE id = %d`, be.s.nowMS(), jobs[0]))
	be.setClock(be.clockNow().Add(time.Minute))
	be.runnerOnline()
	be.step()
	jobsAfter := be.jobs()
	if len(jobsAfter) != 2 {
		b := be.babysit()
		t.Fatalf("expected Recovery Round 2 after Round 1 ended without push, got %d jobs (babysit=%s %q)", len(jobsAfter), b.State, b.Wait)
	}
	var rawInput string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT input FROM runner_jobs WHERE id = ?`, jobsAfter[1]).Scan(&rawInput); err != nil {
		t.Fatalf("read Round 2 job input: %v", err)
	}
	var round2In struct {
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal([]byte(rawInput), &round2In); err != nil {
		t.Fatalf("unmarshal Round 2 job input: %v", err)
	}
	if !strings.Contains(round2In.Prompt, fmt.Sprintf("%d.1", firstID)) || !strings.Contains(round2In.Prompt, "[marked fixed without a new commit]") {
		t.Fatalf("Recovery Round 2 prompt omitted unverified finding %d.1 or guidance:\n%s", firstID, round2In.Prompt)
	}

	// Audit #5491.10: verify unverifiedFixRetryable boundary conditions (seen=1, seen=2, pushed).
	markAt := be.s.now()
	tf := TodoFinding{CodeAuditFinding: CodeAuditFinding{ID: "1.1", At: &markAt}, UnverifiedFix: true}
	if !unverifiedFixRetryable([]BabysitRound{{N: 1, At: markAt.Add(-time.Minute), Findings: []string{"1.1"}}}, tf) {
		t.Fatalf("seen=1 unpushed round before mark should be retryable")
	}
	if unverifiedFixRetryable([]BabysitRound{
		{N: 1, At: markAt.Add(-2 * time.Minute), Findings: []string{"1.1"}},
		{N: 2, At: markAt.Add(-time.Minute), Findings: []string{"1.1"}},
	}, tf) {
		t.Fatalf("seen=2 (at cap %d) must stop retrying", unverifiedFixMaxRounds)
	}
	if unverifiedFixRetryable([]BabysitRound{{N: 1, At: markAt.Add(-time.Minute), Findings: []string{"1.1"}, Pushed: true}}, tf) {
		t.Fatalf("pushed round must not retry")
	}

	// Audit #5508.1: a footprint audit finding marked fixed without a new commit
	// must also appear in auditTodoWithUnverified so a recovery round is started.
	be.exec(fmt.Sprintf(`INSERT INTO code_audits(project_id, forge_id, repo, pr_id, owner_id, purpose, target, ref, status, model, created_at, finished_at)
		SELECT project_id, forge_id, repo, pr_id, owner_id, '%s', target, ref, 'done', model, created_at, finished_at FROM code_audits WHERE id = %d`,
		AuditFootprint, firstID))
	var fpID int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT max(id) FROM code_audits WHERE pr_id = ? AND purpose = ?`, be.pr(7).ID, AuditFootprint).Scan(&fpID); err != nil {
		t.Fatal(err)
	}
	be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, severity, problem, state, decided_agent, decided_at)
		VALUES (%d, 1, 'Extra file outside task', 'medium', 'Unrelated edit', 'fixed', 'anthropic/claude-code', %d)`,
		fpID, be.s.nowMS()))
	todoWithFP := be.s.auditTodoWithUnverified(be.ctx, be.pr(7).ID)
	wantFP := fmt.Sprintf("%d.1", fpID)
	foundFP := false
	for _, f := range todoWithFP {
		if f.ID == wantFP && f.Footprint && f.UnverifiedFix {
			foundFP = true
			break
		}
	}
	if !foundFP {
		t.Fatalf("footprint finding %s marked fixed without commit missing from auditTodoWithUnverified: %+v", wantFP, todoWithFP)
	}
}
