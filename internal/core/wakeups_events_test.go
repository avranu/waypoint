package core

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/stages"
)

func decodeMessageJob(t *testing.T, raw json.RawMessage) MessageJob {
	t.Helper()
	var mj MessageJob
	if err := json.Unmarshal(raw, &mj); err != nil {
		t.Fatalf("unmarshal MessageJob: %v (%s)", err, string(raw))
	}
	return mj
}

// TestT3RequestResolutionWakeupAndFollowupSemantics verifies WP-2737:
//   - Resolving a non-blocking waking request for a T3-bound session wakes the
//     thread immediately even when its prompt cache is cold (7h+ old, like JOBH:R-288).
//   - `--followup never` and non-matching `--followup-on` strictly suppress wakeups.
//   - Re-dispatching does not duplicate delivery.
//   - `repostQueuedNews` retries undelivered waking requests once the runner returns.
func TestT3RequestResolutionWakeupAndFollowupSemantics(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	agActor := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISessionWithDelivery(a.ctx, agActor, "agy-req-1", "box", "antigravity", "/work/jobh", "gemini-4-neon", "high", "thr-jobh-1083", "")
	if sid == 0 {
		t.Fatalf("EnsureCLISessionWithDelivery failed: %q", agActor.SessionErr)
	}
	agActor.Session = sid
	agActor.SessionMachine = "box"

	// 1. Non-blocking request with cold cache (7h old): deciding 'done' wakes T3 thread immediately.
	req, _, err := a.s.CreateRequest(a.ctx, agActor, RequestInput{
		Kind:    RequestAction,
		Project: a.p.Key,
		Title:   "Abort stale stage on JOBH-1083",
		Body:    "Please abort stale stage 122.",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Advance clock 7 hours so prompt cache is cold (would have hit 24h batchColdWait before WP-2737).
	a.setClock(a.clockNow().Add(7 * time.Hour))
	if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	jobsBefore := len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, req.Ref, RequestDecision{Decision: "done", Note: "Stage aborted."}); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("expected 1 immediate T3 wakeup job on cold-cache request resolution, got %d", len(a.jobs)-jobsBefore)
	}
	mj := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if !mj.FromPerson || mj.T3ThreadID != "thr-jobh-1083" || !strings.Contains(mj.Body, "Stage aborted.") {
		t.Fatalf("unexpected MessageJob: %+v", mj)
	}
	// Deduplication: re-invoking onRequestUpdatedWakeup / tellDecision must not send again.
	a.s.onRequestUpdatedWakeup(a.ctx, &Event{Kind: EvRequestUpdated, Data: map[string]any{"request": req.ID, "state": RequestDone}})
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("duplicate wakeup enqueued on re-dispatch: got %d jobs", len(a.jobs)-jobsBefore)
	}

	// 2. --followup never MUST NOT wake the T3 thread (even after releaseDueBatches / repostQueuedNews).
	reqNever, _, err := a.s.CreateRequest(a.ctx, agActor, RequestInput{
		Kind:     RequestAction,
		Project:  a.p.Key,
		Title:    "Grant vendor consents (optional)",
		Followup: "never",
	})
	if err != nil {
		t.Fatal(err)
	}
	jobsBefore = len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, reqNever.Ref, RequestDecision{Decision: "done", Note: "Granted."}); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(repostNewsAfter + time.Minute))
	if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	a.s.releaseDueBatches(a.ctx)
	a.s.repostQueuedNews(a.ctx)
	if len(a.jobs) != jobsBefore {
		t.Fatalf("--followup never woke the T3 thread: got %d job(s): %+v", len(a.jobs)-jobsBefore, a.jobs[jobsBefore:])
	}

	// 3. --followup on: non-matching decision does not wake; matching decision wakes immediately.
	reqOnNoMatch, _, err := a.s.CreateRequest(a.ctx, agActor, RequestInput{
		Kind:       RequestAction,
		Project:    a.p.Key,
		Title:      "Only wake if dismissed",
		Followup:   "on",
		FollowupOn: []string{"dismissed"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.DecideRequest(a.ctx, a.admin, reqOnNoMatch.Ref, RequestDecision{Decision: "done"}); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore {
		t.Fatalf("non-matching --followup on woke thread: got %d", len(a.jobs)-jobsBefore)
	}

	reqOnMatch, _, err := a.s.CreateRequest(a.ctx, agActor, RequestInput{
		Kind:       RequestAction,
		Project:    a.p.Key,
		Title:      "Wake when done",
		Followup:   "on",
		FollowupOn: []string{"done"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.DecideRequest(a.ctx, a.admin, reqOnMatch.Ref, RequestDecision{Decision: "done", Note: "Go ahead."}); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("matching --followup on did not wake T3 thread: got %d", len(a.jobs)-jobsBefore)
	}

	// 4. Transiently offline runner: repostQueuedNews retries undelivered waking request once online.
	reqRetry, _, err := a.s.CreateRequest(a.ctx, agActor, RequestInput{
		Kind:    RequestAction,
		Project: a.p.Key,
		Title:   "Retry after offline runner",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Mark runner offline before deciding.
	if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = 0`); err != nil {
		t.Fatal(err)
	}
	jobsBefore = len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, reqRetry.Ref, RequestDecision{Decision: "done", Note: "Ready now."}); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore {
		t.Fatalf("expected 0 jobs while runner offline, got %d", len(a.jobs)-jobsBefore)
	}
	a.setClock(a.clockNow().Add(repostNewsAfter + time.Second))
	if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	a.s.repostQueuedNews(a.ctx)
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("expected repostQueuedNews to deliver queued request decision, got %d", len(a.jobs)-jobsBefore)
	}
	mjRetry := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if !mjRetry.FromPerson || mjRetry.T3ThreadID != "thr-jobh-1083" || !strings.Contains(mjRetry.Body, "Ready now.") {
		t.Fatalf("repost MessageJob = %+v", mjRetry)
	}
}

// TestRequestResolutionWakesSuccessorT3SessionWhenAskerEnded verifies WP-2737
// (OPEN:R-313 pattern): when the asking session ended, resolving a waking
// request wakes the live T3 session on the same issue (or same worktree) once,
// while --followup never stays silent.
func TestRequestResolutionWakesSuccessorT3SessionWhenAskerEnded(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)

	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "OPEN-893 model upgrade"})
	if err != nil {
		t.Fatal(err)
	}
	// Original asking Claude session files request and then ends.
	oldActor := &Actor{User: a.admin.User, Agent: "anthropic/claude-code", Session: a.session, SessionMachine: "box"}
	req, _, err := a.s.CreateRequest(a.ctx, oldActor, RequestInput{
		Kind:    RequestAction,
		Project: a.p.Key,
		Issue:   iss.Key,
		Title:   "Release OPEN-893 safety hold?",
	})
	if err != nil {
		t.Fatal(err)
	}
	reqNever, _, err := a.s.CreateRequest(a.ctx, oldActor, RequestInput{
		Kind:     RequestAction,
		Project:  a.p.Key,
		Issue:    iss.Key,
		Title:    "Optional followup never task",
		Followup: "never",
	})
	if err != nil {
		t.Fatal(err)
	}
	// End the original asking session.
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, a.clockNow().UnixMilli(), a.session); err != nil {
		t.Fatal(err)
	}
	// Live successor Antigravity T3 session bound to the same issue (different cwd).
	succActor := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	succID := a.s.EnsureCLISessionWithDelivery(a.ctx, succActor, "agy-succ-1", "box", "antigravity", "/work/other-wt", "gemini-4-neon", "high", "thr-open-893", "")
	if succID == 0 {
		t.Fatalf("EnsureCLISessionWithDelivery failed: %q", succActor.SessionErr)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, succID); err != nil {
		t.Fatal(err)
	}

	jobsBefore := len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, req.Ref, RequestDecision{Decision: "done", Note: "Released!"}); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("expected 1 wakeup to successor T3 session, got %d", len(a.jobs)-jobsBefore)
	}
	mj := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if !mj.FromPerson || mj.T3ThreadID != "thr-open-893" || !strings.Contains(mj.Body, "Released!") {
		t.Fatalf("unexpected successor MessageJob: %+v", mj)
	}
	// Re-dispatch must not duplicate.
	a.s.tellDecision(a.ctx, req.ID)
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("duplicate successor wakeup: got %d", len(a.jobs)-jobsBefore)
	}

	// --followup never on ended asking session must NOT wake successor either.
	jobsBefore = len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, reqNever.Ref, RequestDecision{Decision: "done"}); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore {
		t.Fatalf("--followup never woke successor session: got %d", len(a.jobs)-jobsBefore)
	}
}

// TestFinishApplyWakesT3SessionViaEventDispatch verifies that completing an
// approved change request via finishApply wakes the asking T3 session through
// event dispatch without requiring an inline tellDecision call.
func TestFinishApplyWakesT3SessionViaEventDispatch(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	agActor := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISessionWithDelivery(a.ctx, agActor, "agy-apply-1", "box", "antigravity", "/work/app", "gemini-4-neon", "high", "thr-apply-1", "")
	if sid == 0 {
		t.Fatalf("EnsureCLISessionWithDelivery failed: %q", agActor.SessionErr)
	}
	agActor.Session = sid
	agActor.SessionMachine = "box"

	req, _, err := a.s.CreateRequest(a.ctx, agActor, RequestInput{
		Kind:    RequestChange,
		Project: a.p.Key,
		Title:   "Update config",
		Message: "update config",
		Files:   []RequestFileInput{{Path: "cfg.yaml", BaseSHA: "", Content: "a: 1\n"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Move request directly into applying state (as DecideRequest approve does) and complete via finishApply.
	if _, err := a.s.db.W.Exec(`UPDATE requests SET state = ?, decision = 'approve', decided_by = ?, decided_at = ? WHERE id = ?`,
		RequestApplying, a.admin.ID(), a.clockNow().UnixMilli(), req.ID); err != nil {
		t.Fatal(err)
	}
	loaded, err := a.s.loadRequests(a.ctx, SystemActor(), true, `r.id = ?`, req.ID)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("loadRequests: %v %d", err, len(loaded))
	}
	jobsBefore := len(a.jobs)
	a.s.finishApply(a.ctx, SystemActor(), loaded[0], RequestApplied, "runner", RequestResult{Commit: "deadbeef1234"}, "")
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("finishApply did not wake T3 session via event dispatch: got %d jobs", len(a.jobs)-jobsBefore)
	}
	mj := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if mj.T3ThreadID != "thr-apply-1" || !strings.Contains(mj.Body, "deadbeef") {
		t.Fatalf("unexpected finishApply MessageJob: %+v", mj)
	}
}

// TestSafetyHoldReleaseWakesBoundT3ThreadAndDeduplicates verifies WP-2737:
// releasing a safety hold via ReleaseSafetyScreen (and lifting one via Review)
// wakes live T3 sessions bound to the issue with FromPerson=false (generated text), skips ended
// and left-alone sessions, and deduplicates repeat events for the same hash.
func TestSafetyHoldReleaseWakesBoundT3ThreadAndDeduplicates(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)

	// Agent creates an issue with risky text that triggers a safety hold.
	writer := agentActor(a.admin, "google/antigravity")
	iss, err := a.s.CreateIssue(a.ctx, writer, IssueInput{
		Project:     a.p.Key,
		Title:       "Production rollout check",
		Agent:       "google/antigravity",
		Description: "Run `sudo systemctl restart openllms` on production host.",
	})
	if err != nil {
		t.Fatal(err)
	}
	det, err := a.s.GetIssue(a.ctx, a.admin, iss.Key)
	if err != nil || det.Safety == nil || det.Safety.Verdict != SafetyHold {
		t.Fatalf("expected safety hold on risky issue, got safety=%+v err=%v", det.Safety, err)
	}

	// Bind one live T3 session, one ended session, and one left-alone session to the issue.
	liveID := a.s.EnsureCLISessionWithDelivery(a.ctx, writer, "agy-safe-live", "box", "antigravity", "/work/open", "gemini-4-neon", "high", "thr-safe-live", "")
	endedID := a.s.EnsureCLISessionWithDelivery(a.ctx, writer, "agy-safe-ended", "box", "antigravity", "/work/open2", "gemini-4-neon", "high", "thr-safe-ended", "")
	leftID := a.s.EnsureCLISessionWithDelivery(a.ctx, writer, "agy-safe-left", "box", "antigravity", "/work/open3", "gemini-4-neon", "high", "thr-safe-left", "")
	now := a.clockNow().UnixMilli()
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id IN (?, ?, ?)`, iss.ID, liveID, endedID, leftID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, now, endedID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, now, leftID); err != nil {
		t.Fatal(err)
	}

	jobsBefore := len(a.jobs)
	released, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, iss.Key, det.Safety.Hash)
	if err != nil || !released {
		t.Fatalf("ReleaseSafetyScreen = %v, %v", released, err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("expected exactly 1 wakeup (live session only), got %d", len(a.jobs)-jobsBefore)
	}
	mj := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if mj.FromPerson || mj.T3ThreadID != "thr-safe-live" || !strings.Contains(mj.Body, iss.Key) || !strings.Contains(mj.Body, "released the safety hold") {
		t.Fatalf("unexpected safety release MessageJob: %+v", mj)
	}

	// Re-emitting the same safety release event with the same hash must deduplicate.
	a.s.onSafetyReleasedWakeup(a.ctx, a.admin, &Event{
		Kind:      EvProjectUpdated,
		ProjectID: a.p.ID,
		IssueID:   iss.ID,
		IssueKey:  iss.Key,
		Field:     "safety_released",
		New:       SafetyReleased,
		Data:      map[string]any{"hash": det.Safety.Hash},
	})
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("duplicate safety release wakeup: got %d", len(a.jobs)-jobsBefore)
	}

	// Second held issue lifted via wp review (Service.Review) also wakes bound T3 thread.
	iss2, err := a.s.CreateIssue(a.ctx, writer, IssueInput{
		Project:     a.p.Key,
		Title:       "Second risky task",
		Description: "Run sudo rm -rf /tmp/test on prod.",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Persist a SafetyHold row matching the unreviewed text hash (simulating screened hold).
	det2, err := a.s.GetIssue(a.ctx, a.admin, iss2.Key)
	if err != nil || det2.Safety == nil {
		t.Fatalf("GetIssue iss2: %v %+v", err, det2)
	}
	if _, err := a.s.db.W.Exec(`INSERT OR REPLACE INTO task_safety(issue_id, text_hash, verdict, flags, rules, reason, model, error, attempts, created_at, updated_at)
		VALUES (?, ?, ?, '[]', '[]', 'held', '', '', 0, ?, ?)`, iss2.ID, det2.Safety.Hash, SafetyHold, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss2.ID, liveID); err != nil {
		t.Fatal(err)
	}
	jobsBefore = len(a.jobs)
	if _, err := a.s.Review(a.ctx, a.admin, ReviewIssue, iss2.Key, ""); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("expected 1 wakeup when Review lifted safety hold, got %d", len(a.jobs)-jobsBefore)
	}
	mj2 := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if mj2.FromPerson || mj2.T3ThreadID != "thr-safe-live" || !strings.Contains(mj2.Body, "lifted its safety hold") {
		t.Fatalf("unexpected review-lifted safety MessageJob: %+v", mj2)
	}
}

// TestStageAbortAndSettleWakeBoundT3Thread verifies WP-2737 (JOBH-1083 pattern):
//   - Direct human AbortStructuredWorkflow wakes the issue's live T3 thread even
//     when the aborted stage was bound to an ended prior session, with FromPerson=false (generated text).
//   - SystemActor AbortStages (auto-reclaim) and StartStructuredWorkflow restart do
//     NOT send bogus abort wakeups.
//   - Direct human SettleStructuredStage falls back past an ended bound session
//     to the issue's live T3 session and wakes it with FromPerson=false (generated text).
func TestStageAbortAndSettleWakeBoundT3Thread(t *testing.T) {
	a := newAPEnv(t)
	registerAuditRunner(a)
	enableDeliveryFeatures(t, a)
	now := a.clockNow().UnixMilli()

	// Helper to configure strict structured workflow on project.
	attachTestRepo(t, a.env, a.p, "robin/app")
	cfg := stages.DefaultConfig()
	cfg.Mode = "structured"
	if _, err := a.s.SaveStructuredConfig(a.ctx, a.admin, a.p.Key, "", SaveStructuredConfigIn{Config: cfg}); err != nil {
		t.Fatal(err)
	}

	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "JOBH-1083 stage abort wakeup"})
	if err != nil {
		t.Fatal(err)
	}
	// Start structured workflow bound to old Claude session, then end that Claude session.
	oldActor := &Actor{User: a.admin.User, Agent: "anthropic/claude-code", Session: a.session, SessionMachine: "box"}
	runs, err := a.s.StartStructuredWorkflow(a.ctx, oldActor, a.p.Key, iss.Key, "", "feat/jobh-1083", "/work/jobh")
	if err != nil || len(runs) == 0 {
		t.Fatalf("StartStructuredWorkflow: %v (%d)", err, len(runs))
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, now, a.session); err != nil {
		t.Fatal(err)
	}
	// Bind live Antigravity T3 session to the issue.
	agyActor := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	liveID := a.s.EnsureCLISessionWithDelivery(a.ctx, agyActor, "agy-stage-1", "box", "antigravity", "/work/jobh", "gemini-4-neon", "high", "thr-stage-abort", "")
	if liveID == 0 {
		t.Fatalf("EnsureCLISessionWithDelivery failed: %q", agyActor.SessionErr)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, liveID); err != nil {
		t.Fatal(err)
	}

	// 1. Direct person aborts the workflow -> live T3 session woken immediately with FromPerson=false (generated text).
	jobsBefore := len(a.jobs)
	if _, err := a.s.AbortStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "Prior session stopped"); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("expected 1 wakeup on AbortStructuredWorkflow, got %d", len(a.jobs)-jobsBefore)
	}
	mj := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if mj.FromPerson || mj.T3ThreadID != "thr-stage-abort" || !strings.Contains(mj.Body, "aborted the structured workflow") || !strings.Contains(mj.Body, "Prior session stopped") {
		t.Fatalf("unexpected stage abort MessageJob: %+v", mj)
	}

	// 2. SystemActor AbortStages (auto-reclaim) must NOT wake the T3 thread.
	iss2, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "System abort no wakeup"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss2.Key, "", "feat/sys", "/work/sys"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss2.ID, liveID); err != nil {
		t.Fatal(err)
	}
	jobsBefore = len(a.jobs)
	if _, _, err := a.s.stages.AbortStages(a.ctx, SystemActor(), a.p.ID, iss2.ID, "auto-recovered: reclaim"); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore {
		t.Fatalf("SystemActor AbortStages unexpectedly woke thread: got %d", len(a.jobs)-jobsBefore)
	}

	// 3. Direct person SettleStructuredStage falls back past a timed-out/ended bound
	// session (even with ended_at IS NULL, last_seen_at > 24h) to the live T3 session
	// and delivers with FromPerson=false (generated text).
	iss3, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Settle stage wakeup"})
	if err != nil {
		t.Fatal(err)
	}
	runs3, err := a.s.StartStructuredWorkflow(a.ctx, oldActor, a.p.Key, iss3.Key, "", "feat/settle", "/work/settle")
	if err != nil || len(runs3) == 0 {
		t.Fatalf("StartStructuredWorkflow iss3: %v", err)
	}
	// Simulate stage 0 in reviewing state bound to an old session whose state='ended' (ended_at NULL).
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = NULL WHERE id = ?`, SessionEnded, a.session); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE structured_stage_runs SET state = ?, session_id = ? WHERE id = ?`, "reviewing", a.session, runs3[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss3.ID, liveID); err != nil {
		t.Fatal(err)
	}
	jobsBefore = len(a.jobs)
	if _, err := a.s.SettleStructuredStage(a.ctx, a.admin, a.p.Key, iss3.Key, nil); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("expected 1 wakeup on SettleStructuredStage, got %d", len(a.jobs)-jobsBefore)
	}
	mj3 := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if mj3.FromPerson || mj3.T3ThreadID != "thr-stage-abort" {
		t.Fatalf("unexpected stage settle MessageJob: %+v", mj3)
	}
}

// TestPRMergeSubscriptionEventDrivenWakeup verifies WP-2737:
//   - Subscribing a T3-bound session to a PR persists in pr_merge_subscriptions,
//     is idempotent, enforces per-session bounds, and returns immediately on
//     already-merged/closed PRs.
//   - Merging (or closing) the PR wakes the subscribed T3 thread once via
//     event dispatch with FromPerson=false and includes the optional note.
//   - Duplicate merge webhooks do not double-deliver.
//   - UnsubscribePRMerge suppresses wakeups.
//   - Expired subscriptions are ignored and expired cleanly.
//   - repostQueuedNews retries undelivered pr_merge:% wakeups once runner returns.
func TestPRMergeSubscriptionEventDrivenWakeup(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.policy(MergePolicyInput{AutoMerge: ptr(false)})

	// Register an online runner with FeatureT3Message on "box".
	rn := se.runner(se.admin, "box", nil)
	registerRunner := func(online bool) {
		t.Helper()
		seen := se.clockNow().UnixMilli()
		if !online {
			seen = 0
		}
		if _, err := se.s.db.W.Exec(`UPDATE runners SET features = '["t3_message","tmux_message"]', last_seen_at = ? WHERE id = ?`, seen, rn.ID); err != nil {
			t.Fatal(err)
		}
	}
	registerRunner(true)

	readMsgJobs := func() []MessageJob {
		t.Helper()
		rows, err := se.s.db.R.QueryContext(se.ctx, `SELECT input FROM runner_jobs WHERE kind = ? ORDER BY id ASC`, JobMessage)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []MessageJob
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			out = append(out, decodeMessageJob(t, json.RawMessage(raw)))
		}
		return out
	}

	// Open PR #5.
	se.pullHook("opened", testPR)
	pr5 := se.pr(5)

	// Register a T3-bound Antigravity session.
	ag := &Actor{User: se.admin.User, Agent: "google/antigravity"}
	sid := se.s.EnsureCLISessionWithDelivery(se.ctx, ag, "agy-sub-1", "box", "antigravity", "/work/jobh", "gemini-4-neon", "high", "thr-jobh-1081", "")
	if sid == 0 {
		t.Fatalf("EnsureCLISessionWithDelivery failed: %q", ag.SessionErr)
	}
	ag.Session = sid
	ag.SessionMachine = "box"

	// 1. Subscribe + idempotent re-subscribe.
	sub, err := se.s.SubscribePRMerge(se.ctx, ag, pr5.ID, PRMergeNotifyInput{Note: "Start Slice 2 after #5 merges"})
	if err != nil || sub.State != PRMergeSubWaiting || sub.T3ThreadID != "thr-jobh-1081" {
		t.Fatalf("SubscribePRMerge = %+v, %v", sub, err)
	}
	sub2, err := se.s.SubscribePRMerge(se.ctx, ag, pr5.ID, PRMergeNotifyInput{})
	if err != nil || sub2.ID != sub.ID || sub2.Note != "Start Slice 2 after #5 merges" {
		t.Fatalf("idempotent re-subscribe = %+v, %v (want id=%d keeping note)", sub2, err, sub.ID)
	}

	// 2. Merge PR #5 via webhook -> wakes T3 thread once with FromPerson=false and note.
	merged5 := testPR
	merged5.State = "merged"
	se.pullHook("closed", merged5)
	jobs := readMsgJobs()
	if len(jobs) != 1 {
		t.Fatalf("expected 1 PR-merge wakeup job, got %d: %+v", len(jobs), jobs)
	}
	if jobs[0].FromPerson || jobs[0].T3ThreadID != "thr-jobh-1081" ||
		!strings.Contains(jobs[0].Body, "me/app#5") ||
		!strings.Contains(jobs[0].Body, "merged") ||
		!strings.Contains(jobs[0].Body, "Start Slice 2 after #5 merges") {
		t.Fatalf("unexpected PR-merge MessageJob: %+v", jobs[0])
	}

	// Duplicate merge webhook must NOT produce a second wakeup.
	se.pullHook("closed", merged5)
	if got := readMsgJobs(); len(got) != 1 {
		t.Fatalf("duplicate merge webhook produced %d jobs, want 1", len(got))
	}

	// Subscribing on already-merged PR returns already_merged without inserting a waiting row.
	already, err := se.s.SubscribePRMerge(se.ctx, ag, pr5.ID, PRMergeNotifyInput{})
	if err != nil || already.State != PRMergeSubAlreadyMerged {
		t.Fatalf("already-merged subscribe = %+v, %v", already, err)
	}

	// 3. UnsubscribePRMerge suppresses wakeup on PR #6.
	pr6In := testPR
	pr6In.Number, pr6In.HeadRef, pr6In.HeadSHA, pr6In.Title = 6, "feat-6", "6666666aaaa", "Feature 6"
	se.pullHook("opened", pr6In)
	pr6 := se.pr(6)
	if _, err := se.s.SubscribePRMerge(se.ctx, ag, pr6.ID, PRMergeNotifyInput{}); err != nil {
		t.Fatal(err)
	}
	cancelled, err := se.s.UnsubscribePRMerge(se.ctx, ag, pr6.ID)
	if err != nil || !cancelled {
		t.Fatalf("UnsubscribePRMerge = %v, %v", cancelled, err)
	}
	pr6Merged := pr6In
	pr6Merged.State = "merged"
	se.pullHook("closed", pr6Merged)
	if got := readMsgJobs(); len(got) != 1 {
		t.Fatalf("cancelled subscription still woke thread: got %d jobs", len(got))
	}

	// 4. Closed-without-merging PR #7 wakes subscriber cleanly, and retries via repostQueuedNews if runner was offline.
	pr7In := testPR
	pr7In.Number, pr7In.HeadRef, pr7In.HeadSHA, pr7In.Title = 7, "feat-7", "7777777aaaa", "Feature 7"
	se.pullHook("opened", pr7In)
	pr7 := se.pr(7)
	if _, err := se.s.SubscribePRMerge(se.ctx, ag, pr7.ID, PRMergeNotifyInput{Note: "Check alternative"}); err != nil {
		t.Fatal(err)
	}
	registerRunner(false)
	pr7Closed := pr7In
	pr7Closed.State = "closed"
	se.pullHook("closed", pr7Closed)
	if got := readMsgJobs(); len(got) != 1 {
		t.Fatalf("expected 0 new jobs while runner offline, got %d total", len(got))
	}
	se.setClock(se.clockNow().Add(repostNewsAfter + time.Second))
	registerRunner(true)
	se.s.repostQueuedNews(se.ctx)
	jobs = readMsgJobs()
	if len(jobs) != 2 || jobs[1].FromPerson || !strings.Contains(jobs[1].Body, "me/app#7") || !strings.Contains(jobs[1].Body, "closed without merging") || !strings.Contains(jobs[1].Body, "Check alternative") {
		t.Fatalf("repostQueuedNews for closed PR = %+v", jobs)
	}

	// 5. Expired subscription does NOT wake on merge and is swept to expired.
	pr8In := testPR
	pr8In.Number, pr8In.HeadRef, pr8In.HeadSHA, pr8In.Title = 8, "feat-8", "8888888aaaa", "Feature 8"
	se.pullHook("opened", pr8In)
	pr8 := se.pr(8)
	if _, err := se.s.SubscribePRMerge(se.ctx, ag, pr8.ID, PRMergeNotifyInput{}); err != nil {
		t.Fatal(err)
	}
	se.setClock(se.clockNow().Add(prMergeSubTTL + time.Minute))
	// Refresh session liveness so only the subscription expired.
	if _, err := se.s.db.W.Exec(`UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), sid); err != nil {
		t.Fatal(err)
	}
	registerRunner(true)
	pr8Merged := pr8In
	pr8Merged.State = "merged"
	se.pullHook("closed", pr8Merged)
	if got := readMsgJobs(); len(got) != 2 {
		t.Fatalf("expired subscription woke thread: got %d jobs", len(got))
	}
	se.s.expirePRMergeSubscriptions(se.ctx)
	var expState string
	if err := se.s.db.R.QueryRow(`SELECT state FROM pr_merge_subscriptions WHERE pr_id = ? AND session_id = ?`, pr8.ID, sid).Scan(&expState); err != nil || expState != PRMergeSubExpired {
		t.Fatalf("expired sub state = %q (%v), want %q", expState, err, PRMergeSubExpired)
	}

	// 6. Per-session subscription bound is enforced.
	for n := 100; n < 100+maxPRMergeSubsPerSession; n++ {
		pIn := testPR
		pIn.Number, pIn.HeadRef, pIn.HeadSHA = n, "feat-"+itoa64(int64(n)), "aaaa000"+itoa64(int64(n))
		se.pullHook("opened", pIn)
		if _, err := se.s.SubscribePRMerge(se.ctx, ag, se.pr(n).ID, PRMergeNotifyInput{}); err != nil {
			t.Fatalf("sub #%d: %v", n, err)
		}
	}
	pOver := testPR
	pOver.Number, pOver.HeadRef, pOver.HeadSHA = 999, "feat-999", "aaaa000999"
	se.pullHook("opened", pOver)
	if _, err := se.s.SubscribePRMerge(se.ctx, ag, se.pr(999).ID, PRMergeNotifyInput{}); err == nil || !IsInvalid(err) {
		t.Fatalf("expected per-session cap invalid error, got %v", err)
	}
}

// TestRequestWakeupReachesT3ThreadSilentOverADay verifies a T3 thread that sat
// idle past sessionEndedAfter (Waypoint hears nothing from an idle session)
// is still woken by a person's decision and a safety release, but a silent
// non-T3 session is not (WP-2737, audit 5839.4/5839.5).
func TestRequestWakeupReachesT3ThreadSilentOverADay(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	agActor := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISessionWithDelivery(a.ctx, agActor, "agy-silent-1", "box", "antigravity", "/work/silent", "gemini-4-neon", "high", "thr-silent-1", "")
	if sid == 0 {
		t.Fatalf("EnsureCLISessionWithDelivery failed: %q", agActor.SessionErr)
	}
	agActor.Session, agActor.SessionMachine = sid, "box"
	req, _, err := a.s.CreateRequest(a.ctx, agActor, RequestInput{Kind: RequestAction, Project: a.p.Key, Title: "Approve overnight"})
	if err != nil {
		t.Fatal(err)
	}
	// Overnight: 25 hours with no word from the thread; the runner is fresh.
	a.setClock(a.clockNow().Add(25 * time.Hour))
	if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if !a.s.sessionLiveForWakeup(a.ctx, sid) {
		t.Fatal("a T3 thread silent for 25h should still be wakeable")
	}
	jobsBefore := len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, req.Ref, RequestDecision{Decision: "done", Note: "Approved."}); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("expected the silent T3 thread to be woken once, got %d job(s)", len(a.jobs)-jobsBefore)
	}
	if mj := decodeMessageJob(t, a.jobs[jobsBefore].Input); mj.T3ThreadID != "thr-silent-1" || !strings.Contains(mj.Body, "Approved.") {
		t.Fatalf("unexpected MessageJob: %+v", mj)
	}

	// The same 25h of silence is "ended" for a session with no T3 thread.
	plain := a.s.EnsureCLISessionWithDelivery(a.ctx, &Actor{User: a.admin.User, Agent: "google/antigravity"}, "agy-silent-2", "box", "antigravity", "/work/plain", "gemini-4-neon", "high", "", "")
	if plain == 0 {
		t.Fatal("plain session not created")
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, a.clockNow().Add(-25*time.Hour).UnixMilli(), plain); err != nil {
		t.Fatal(err)
	}
	if a.s.sessionLiveForWakeup(a.ctx, plain) {
		t.Fatal("a non-T3 session silent for 25h must not count as live")
	}
	if !a.s.sessionQueueable(a.ctx, plain) {
		t.Fatal("a non-T3 session silent for 25h is still queueable (a revive reads the message)")
	}
	// An abandoned T3 thread, silent beyond t3WakeupHorizon, is not revived.
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, a.clockNow().Add(-t3WakeupHorizon-time.Hour).UnixMilli(), sid); err != nil {
		t.Fatal(err)
	}
	if a.s.sessionLiveForWakeup(a.ctx, sid) {
		t.Fatal("a T3 thread silent past the horizon must not be woken")
	}
}

// TestRequestSuccessorPrefersIssueT3OverSameWorktreeSession verifies that when
// the asking session ended, the T3 thread on the request's issue gets the
// decision even if an unrelated live session of the same person still sits in
// the old worktree (audit 5839.6).
func TestRequestSuccessorPrefersIssueT3OverSameWorktreeSession(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Successor order"})
	if err != nil {
		t.Fatal(err)
	}
	oldActor := &Actor{User: a.admin.User, Agent: "anthropic/claude-code", Session: a.session, SessionMachine: "box"}
	req, _, err := a.s.CreateRequest(a.ctx, oldActor, RequestInput{Kind: RequestAction, Project: a.p.Key, Issue: iss.Key, Title: "Approve?"})
	if err != nil {
		t.Fatal(err)
	}
	var machine, cwd string
	if err := a.s.db.R.QueryRow(`SELECT machine, cwd FROM agent_sessions WHERE id = ?`, a.session).Scan(&machine, &cwd); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, a.clockNow().UnixMilli(), a.session); err != nil {
		t.Fatal(err)
	}
	// An unrelated live session in the old worktree, and the waiting T3 thread elsewhere.
	other := a.s.EnsureCLISessionWithDelivery(a.ctx, &Actor{User: a.admin.User, Agent: "google/antigravity"}, "agy-other-wt", machine, "antigravity", cwd, "gemini-4-neon", "high", "", "")
	t3 := a.s.EnsureCLISessionWithDelivery(a.ctx, &Actor{User: a.admin.User, Agent: "google/antigravity"}, "agy-waiter", "box", "antigravity", "/work/waiter", "gemini-4-neon", "high", "thr-waiter", "")
	if other == 0 || t3 == 0 {
		t.Fatalf("sessions not created: other=%d t3=%d", other, t3)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, t3); err != nil {
		t.Fatal(err)
	}
	list, err := a.s.loadRequests(a.ctx, SystemActor(), true, `r.id = ?`, req.ID)
	if err != nil || len(list) != 1 {
		t.Fatalf("loadRequests: %v", err)
	}
	if got := a.s.findRequestSuccessorSession(a.ctx, list[0]); got != t3 {
		t.Fatalf("successor = %d, want the issue's T3 thread %d (other worktree session is %d)", got, t3, other)
	}
}

// TestStageFallbackStaysWithStageOwnerAndMessageIsAutomation verifies that the
// stage-session fallback never moves a stage onto a collaborator's session and
// that Waypoint-generated stage text isn't stored as a person's words (audit
// 5839.2/5839.3).
func TestStageFallbackStaysWithStageOwnerAndMessageIsAutomation(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	bob := a.user("bob", false)
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Stage owner"})
	if err != nil {
		t.Fatal(err)
	}
	full, err := a.s.GetIssue(a.ctx, a.admin, iss.Key)
	if err != nil {
		t.Fatal(err)
	}
	// The stage's bound session ended; the owner has a plain live session and a
	// collaborator has a (preferred-by-ordering) T3 session on the same issue.
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, a.clockNow().UnixMilli(), a.session); err != nil {
		t.Fatal(err)
	}
	mine := a.s.EnsureCLISessionWithDelivery(a.ctx, &Actor{User: a.admin.User, Agent: "google/antigravity"}, "agy-owner", "box", "antigravity", "/work/own", "gemini-4-neon", "high", "", "")
	theirs := a.s.EnsureCLISessionWithDelivery(a.ctx, &Actor{User: bob.User, Agent: "google/antigravity"}, "agy-bob", "box", "antigravity", "/work/bob", "gemini-4-neon", "high", "thr-bob", "")
	if mine == 0 || theirs == 0 {
		t.Fatalf("sessions not created: mine=%d theirs=%d", mine, theirs)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id IN (?, ?)`, iss.ID, mine, theirs); err != nil {
		t.Fatal(err)
	}
	bound := a.session
	x := a.s.resolveLiveStageSession(a.ctx, full.Issue, StructuredStageRun{SessionID: &bound})
	if x == nil || x.ID != mine {
		t.Fatalf("fallback = %+v, want the owner's session %d (not the collaborator's %d)", x, mine, theirs)
	}

	a.s.deliverStageMessage(a.ctx, full.Issue, StructuredStageRun{ID: 0, StageID: "plan", SessionID: &bound}, "Stage text", "stage:test:automation")
	var by sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT created_by FROM session_messages WHERE step_key = ?`, "stage:test:automation").Scan(&by); err != nil {
		t.Fatal(err)
	}
	if by.Valid {
		t.Fatalf("generated stage message has created_by = %d, want NULL", by.Int64)
	}
}

// TestPRMergeSubscriptionSilentAndIneligibleSessions verifies a merge still
// reaches a T3 thread silent for over a day, is queued (not dropped) for a
// silent plain session, and is consumed without a message for a session that
// ended or lost access (audit 5839.1/5839.8/5839.17).
func TestPRMergeSubscriptionSilentAndIneligibleSessions(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.policy(MergePolicyInput{AutoMerge: ptr(false)})
	rn := se.runner(se.admin, "box", nil)
	if _, err := se.s.db.W.Exec(`UPDATE runners SET features = '["t3_message","tmux_message"]', last_seen_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), rn.ID); err != nil {
		t.Fatal(err)
	}
	se.pullHook("opened", testPR)
	pr5 := se.pr(5)

	mk := func(cliID, cwd, thread string) *Actor {
		ag := &Actor{User: se.admin.User, Agent: "google/antigravity"}
		sid := se.s.EnsureCLISessionWithDelivery(se.ctx, ag, cliID, "box", "antigravity", cwd, "gemini-4-neon", "high", thread, "")
		if sid == 0 {
			t.Fatalf("session %s: %q", cliID, ag.SessionErr)
		}
		ag.Session, ag.SessionMachine = sid, "box"
		return ag
	}
	t3 := mk("agy-s-t3", "/w/t3", "thr-silent-merge")
	plain := mk("agy-s-plain", "/w/plain", "")
	ended := mk("agy-s-ended", "/w/ended", "thr-ended-merge")
	for _, ag := range []*Actor{t3, plain, ended} {
		if _, err := se.s.SubscribePRMerge(se.ctx, ag, pr5.ID, PRMergeNotifyInput{}); err != nil {
			t.Fatal(err)
		}
	}
	// Rejections: oversized note, a session that isn't the caller's.
	if _, err := se.s.SubscribePRMerge(se.ctx, t3, pr5.ID, PRMergeNotifyInput{Note: strings.Repeat("x", maxPRMergeNoteLen+1)}); err == nil || !IsInvalid(err) {
		t.Fatalf("oversized note: %v", err)
	}
	if _, err := se.s.SubscribePRMerge(se.ctx, &Actor{User: se.admin.User}, pr5.ID, PRMergeNotifyInput{}); err == nil || !IsInvalid(err) {
		t.Fatalf("subscribe without a session: %v", err)
	}

	se.setClock(se.clockNow().Add(25 * time.Hour))
	if _, err := se.s.db.W.Exec(`UPDATE runners SET last_seen_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), rn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, se.clockNow().UnixMilli(), ended.Session); err != nil {
		t.Fatal(err)
	}
	merged := testPR
	merged.State = "merged"
	se.pullHook("closed", merged)

	var jobs int
	if err := se.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs WHERE kind = ?`, JobMessage).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("message jobs = %d (%v), want exactly 1 (the silent T3 thread)", jobs, err)
	}
	queued := func(sid int64) int {
		var n int
		if err := se.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key LIKE 'pr_merge:%'`, sid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if queued(t3.Session) != 1 || queued(plain.Session) != 1 || queued(ended.Session) != 0 {
		t.Fatalf("queued messages: t3=%d plain=%d ended=%d, want 1/1/0", queued(t3.Session), queued(plain.Session), queued(ended.Session))
	}
	var notified int
	if err := se.s.db.R.QueryRow(`SELECT count(*) FROM pr_merge_subscriptions WHERE pr_id = ? AND state = ?`, pr5.ID, PRMergeSubNotified).Scan(&notified); err != nil || notified != 3 {
		t.Fatalf("notified subscriptions = %d (%v), want 3", notified, err)
	}
	// Subscribing to an already merged PR answers at once, without a row.
	if _, err := se.s.db.W.Exec(`UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), t3.Session); err != nil {
		t.Fatal(err)
	}
	got, err := se.s.SubscribePRMerge(se.ctx, t3, pr5.ID, PRMergeNotifyInput{})
	if err != nil || got.State != PRMergeSubAlreadyMerged {
		t.Fatalf("subscribe to merged PR = %+v, %v", got, err)
	}
}
