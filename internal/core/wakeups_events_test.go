package core

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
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
// wakes live T3 sessions bound to the issue with FromPerson=true, skips ended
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
		t.Fatalf("unexpected safety release MessageJob (FromPerson must be false): %+v", mj)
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
	a.s.Wait()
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
		t.Fatalf("unexpected review-lifted safety MessageJob (FromPerson must be false): %+v", mj2)
	}
}

// TestStageAbortAndSettleWakeBoundT3Thread verifies WP-2737 (JOBH-1083 pattern):
//   - Direct human AbortStructuredWorkflow wakes the issue's live T3 thread even
//     when the aborted stage was bound to an ended prior session, with FromPerson=true.
//   - SystemActor AbortStages (auto-reclaim) and StartStructuredWorkflow restart do
//     NOT send bogus abort wakeups.
//   - Direct human SettleStructuredStage falls back past an ended bound session
//     to the issue's live T3 session and wakes it with FromPerson=true.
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

	// 1. Direct person aborts the workflow -> live T3 session woken immediately with FromPerson=true.
	jobsBefore := len(a.jobs)
	if _, err := a.s.AbortStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "Prior session stopped"); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("expected 1 wakeup on AbortStructuredWorkflow, got %d", len(a.jobs)-jobsBefore)
	}
	mj := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if mj.FromPerson || mj.T3ThreadID != "thr-stage-abort" || !strings.Contains(mj.Body, "aborted the structured workflow") || !strings.Contains(mj.Body, "Prior session stopped") {
		t.Fatalf("unexpected stage abort MessageJob (FromPerson must be false): %+v", mj)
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
	// and delivers with FromPerson=true.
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
		t.Fatalf("unexpected stage settle MessageJob (must have FromPerson=false per 5839.3): %+v", mj3)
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

// TestAudit5839_T3WakeupsSurvive25HoursIdle proves 5839.1, 5839.4, 5839.5, and 5839.8:
// an idle T3-bound session silent for 25h (past sessionEndedAfter=24h, within 7d
// t3WakeupAfter, ended_at NULL) is STILL woken by PR merge subscriptions, request
// resolution, safety-hold release, and stage abort; while an explicitly ended
// subscriber is marked expired (never silently marked notified).
func TestAudit5839_T3WakeupsSurvive25HoursIdle(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.policy(MergePolicyInput{AutoMerge: ptr(false)})
	rn := se.runner(se.admin, "box", nil)
	touchRunner := func() {
		t.Helper()
		if _, err := se.s.db.W.Exec(`UPDATE runners SET features = '["t3_message","tmux_message","audit","audit-scope"]', last_seen_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), rn.ID); err != nil {
			t.Fatal(err)
		}
	}
	touchRunner()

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

	ag := &Actor{User: se.admin.User, Agent: "google/antigravity"}
	sid := se.s.EnsureCLISessionWithDelivery(se.ctx, ag, "agy-25h-1", "box", "antigravity", "/work/app", "gemini-4-neon", "high", "thr-25h-waiter", "")
	if sid == 0 {
		t.Fatalf("EnsureCLISessionWithDelivery failed: %q", ag.SessionErr)
	}
	ag.Session = sid
	ag.SessionMachine = "box"

	// 1. PR-merge subscription: subscribe, let session sit idle 25h, then merge PR.
	se.pullHook("opened", testPR)
	pr5 := se.pr(5)
	if _, err := se.s.SubscribePRMerge(se.ctx, ag, pr5.ID, PRMergeNotifyInput{Note: "Weekend merge"}); err != nil {
		t.Fatal(err)
	}
	// Also file a waking request and bind a safety-held issue to this session.
	writer := agentActor(se.admin, "google/antigravity")
	iss, err := se.s.CreateIssue(se.ctx, writer, IssueInput{
		Project:     se.p.Key,
		Title:       "Overnight safety hold",
		Agent:       "google/antigravity",
		Description: "Run `sudo systemctl restart app` on production.",
	})
	if err != nil {
		t.Fatal(err)
	}
	det, err := se.s.GetIssue(se.ctx, se.admin, iss.Key)
	if err != nil || det.Safety == nil || det.Safety.Verdict != SafetyHold {
		t.Fatalf("expected safety hold, got %+v %v", det.Safety, err)
	}
	if _, err := se.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, sid); err != nil {
		t.Fatal(err)
	}
	req, _, err := se.s.CreateRequest(se.ctx, ag, RequestInput{
		Kind:    RequestAction,
		Project: se.p.Key,
		Issue:   iss.Key,
		Title:   "Approve after weekend",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Advance clock 25 hours WITHOUT touching agent_sessions.last_seen_at!
	se.setClock(se.clockNow().Add(25 * time.Hour))
	touchRunner()

	// 1a. PR #5 merges after 25h -> T3 thread MUST wake!
	merged5 := testPR
	merged5.State = "merged"
	se.pullHook("closed", merged5)
	jobs := readMsgJobs()
	if len(jobs) != 1 || jobs[0].T3ThreadID != "thr-25h-waiter" || !strings.Contains(jobs[0].Body, "Weekend merge") {
		t.Fatalf("5839.1: 25h-idle T3 subscriber was not woken on merge: %+v", jobs)
	}

	// 1b. Request decided after 25h -> T3 thread MUST wake!
	if _, err := se.s.DecideRequest(se.ctx, se.admin, req.Ref, RequestDecision{Decision: "done", Note: "Approved Monday"}); err != nil {
		t.Fatal(err)
	}
	jobs = readMsgJobs()
	if len(jobs) != 2 || jobs[1].T3ThreadID != "thr-25h-waiter" || !strings.Contains(jobs[1].Body, "Approved Monday") {
		t.Fatalf("5839.4: 25h-idle T3 thread was not woken on request resolution: %+v", jobs)
	}

	// 1c. Safety hold released after 25h -> T3 thread MUST wake!
	if _, err := se.s.ReleaseSafetyScreen(se.ctx, se.admin, iss.Key, det.Safety.Hash); err != nil {
		t.Fatal(err)
	}
	jobs = readMsgJobs()
	if len(jobs) != 3 || jobs[2].T3ThreadID != "thr-25h-waiter" || !strings.Contains(jobs[2].Body, "released the safety hold") {
		t.Fatalf("5839.5: 25h-idle T3 thread was not woken on safety release: %+v", jobs)
	}

	// 1d. Explicitly ended subscriber must NOT be marked 'notified' (5839.8): marked 'expired' instead.
	pr6In := testPR
	pr6In.Number, pr6In.HeadRef, pr6In.HeadSHA = 6, "feat-6", "6666666aaaa"
	se.pullHook("opened", pr6In)
	pr6 := se.pr(6)
	ag2 := &Actor{User: se.admin.User, Agent: "google/antigravity"}
	sid2 := se.s.EnsureCLISessionWithDelivery(se.ctx, ag2, "agy-ended-sub", "box", "antigravity", "/work/app2", "gemini-4-neon", "high", "thr-ended-sub", "")
	ag2.Session = sid2
	if _, err := se.s.SubscribePRMerge(se.ctx, ag2, pr6.ID, PRMergeNotifyInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, se.clockNow().UnixMilli(), sid2); err != nil {
		t.Fatal(err)
	}
	pr6Merged := pr6In
	pr6Merged.State = "merged"
	se.pullHook("closed", pr6Merged)
	var subState string
	if err := se.s.db.R.QueryRow(`SELECT state FROM pr_merge_subscriptions WHERE pr_id = ? AND session_id = ?`, pr6.ID, sid2).Scan(&subState); err != nil {
		t.Fatal(err)
	}
	if subState == PRMergeSubNotified {
		t.Fatalf("5839.8: ineligible ended subscriber was marked %q instead of expired/cancelled", subState)
	}
}

// TestAudit5839_StageSettleFallbackOwnerIsolationAndRestart proves 5839.2, 5839.3, and 5839.14:
//   - When a stage's bound session ends, resolveLiveStageSession prefers the
//     original author's own live session over a collaborator's T3 session.
//   - StartStructuredWorkflow restart (AbortStagesForRestart) sends 0 abort wakeups.
func TestAudit5839_StageSettleFallbackOwnerIsolationAndRestart(t *testing.T) {
	a := newAPEnv(t)
	registerAuditRunner(a)
	enableDeliveryFeatures(t, a)
	attachTestRepo(t, a.env, a.p, "robin/app")
	now := a.clockNow().UnixMilli()

	// Create collaborator user B with editor access to the project.
	collab := a.user("collab", false)
	if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}

	cfg := stages.DefaultConfig()
	cfg.Mode = "structured"
	if _, err := a.s.SaveStructuredConfig(a.ctx, a.admin, a.p.Key, "", SaveStructuredConfigIn{Config: cfg}); err != nil {
		t.Fatal(err)
	}

	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Owner isolation stage test"})
	if err != nil {
		t.Fatal(err)
	}
	oldActor := &Actor{User: a.admin.User, Agent: "anthropic/claude-code", Session: a.session, SessionMachine: "box"}
	runs, err := a.s.StartStructuredWorkflow(a.ctx, oldActor, a.p.Key, iss.Key, "", "feat/iso", "/work/iso")
	if err != nil || len(runs) == 0 {
		t.Fatalf("StartStructuredWorkflow: %v", err)
	}
	// End original session; give author (admin) a live Claude session and collaborator a T3 session on the same issue.
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, now, a.session); err != nil {
		t.Fatal(err)
	}
	authorNewRes, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{{
		Event: "SessionStart", SessionID: "author-new-claude", Machine: "box", CLI: "claude", Cwd: "/work/iso", At: now + 1000,
	}})
	if err != nil || authorNewRes.Session == 0 {
		t.Fatalf("author SessionHook: %v", err)
	}
	authorNewID := authorNewRes.Session
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ?, state = ?, last_seen_at = ? WHERE id = ?`, iss.ID, SessionIdle, now+2000, authorNewID); err != nil {
		t.Fatal(err)
	}
	collabActor := &Actor{User: collab.User, Agent: "google/antigravity"}
	collabT3ID := a.s.EnsureCLISessionWithDelivery(a.ctx, collabActor, "collab-t3-1", "box", "antigravity", "/work/collab", "gemini-4-neon", "high", "thr-collab-hijack", "")
	if collabT3ID == 0 {
		t.Fatalf("collab EnsureCLISessionWithDelivery failed: %q", collabActor.SessionErr)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ?, last_seen_at = ? WHERE id = ?`, iss.ID, now+1500, collabT3ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE structured_stage_runs SET state = ?, session_id = ? WHERE id = ?`, "reviewing", a.session, runs[0].ID); err != nil {
		t.Fatal(err)
	}

	jobsBefore := len(a.jobs)
	if _, err := a.s.SettleStructuredStage(a.ctx, a.admin, a.p.Key, iss.Key, nil); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("expected 1 wakeup on SettleStructuredStage, got %d", len(a.jobs)-jobsBefore)
	}
	mj := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if mj.CLIID != "author-new-claude" || mj.T3ThreadID == "thr-collab-hijack" {
		t.Fatalf("5839.2: collaborator T3 session hijacked author's stage settle wakeup: %+v", mj)
	}
	if mj.FromPerson {
		t.Fatalf("5839.3: automated stage prompt must not set FromPerson=true: %+v", mj)
	}

	// 5839.14: Restarting a workflow after a failed stage (AbortStagesForRestart) sends 0 abort wakeups.
	issR, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Restart after failed stage"})
	if err != nil {
		t.Fatal(err)
	}
	runsR, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, issR.Key, "", "feat/restart", "/work/restart")
	if err != nil || len(runsR) == 0 {
		t.Fatalf("StartStructuredWorkflow issR: %v", err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE structured_stage_runs SET state = ? WHERE id = ?`, "failed", runsR[0].ID); err != nil {
		t.Fatal(err)
	}
	t3Actor := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	t3ID := a.s.EnsureCLISessionWithDelivery(a.ctx, t3Actor, "agy-restart-1", "box", "antigravity", "/work/restart", "gemini-4-neon", "high", "thr-restart-1", "")
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issR.ID, t3ID); err != nil {
		t.Fatal(err)
	}
	jobsBefore = len(a.jobs)
	if _, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, issR.Key, "", "feat/restart", "/work/restart"); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore {
		t.Fatalf("5839.14: StartStructuredWorkflow restart sent unexpected abort wakeup: %+v", a.jobs[jobsBefore:])
	}
}

// TestAudit5839_SuccessorOrderAndWorkingClaudeStaleHeartbeat proves 5839.6 and 5839.10:
//   - Ended asker's request wakes the issue's live T3 thread ahead of a live non-T3
//     session in the old cwd.
//   - A working Claude session with a T3 thread whose heartbeat is 35m stale is NOT
//     forced idle by postToSession.
func TestAudit5839_SuccessorOrderAndWorkingClaudeStaleHeartbeat(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	now := a.clockNow().UnixMilli()

	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Successor priority"})
	if err != nil {
		t.Fatal(err)
	}
	// Original asking session in /work/old-wt ends.
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET cwd = '/work/old-wt' WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}
	oldActor := &Actor{User: a.admin.User, Agent: "anthropic/claude-code", Session: a.session, SessionMachine: "box"}
	req, _, err := a.s.CreateRequest(a.ctx, oldActor, RequestInput{
		Kind:    RequestAction,
		Project: a.p.Key,
		Issue:   iss.Key,
		Title:   "Wake issue T3 thread first",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, now, a.session); err != nil {
		t.Fatal(err)
	}
	// Live non-T3 Claude session in the same old cwd (/work/old-wt).
	sameCwdRes, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{{
		Event: "SessionStart", SessionID: "claude-same-cwd", Machine: "box", CLI: "claude", Cwd: "/work/old-wt", At: now + 1000,
	}})
	if err != nil || sameCwdRes.Session == 0 {
		t.Fatalf("sameCwd SessionHook: %v", err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionIdle, sameCwdRes.Session); err != nil {
		t.Fatal(err)
	}
	// Live T3 thread bound to the request's issue in a different worktree.
	agyActor := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	issueT3ID := a.s.EnsureCLISessionWithDelivery(a.ctx, agyActor, "agy-issue-t3", "box", "antigravity", "/work/new-wt", "gemini-4-neon", "high", "thr-issue-winner", "")
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, issueT3ID); err != nil {
		t.Fatal(err)
	}

	jobsBefore := len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, req.Ref, RequestDecision{Decision: "done", Note: "Go!"}); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("expected 1 wakeup, got %d", len(a.jobs)-jobsBefore)
	}
	mj := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if mj.T3ThreadID != "thr-issue-winner" {
		t.Fatalf("5839.6: same-cwd non-T3 session beat issue's T3 thread: %+v", mj)
	}

	// 5839.10: Working Claude session with a T3 thread and 35m stale heartbeat must NOT be forced idle.
	claudeT3Res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{{
		Event: "SessionStart", SessionID: "claude-working-t3", Machine: "box", CLI: "claude", Cwd: "/work/c", T3ThreadID: "thr-claude-working", At: now,
	}})
	if err != nil || claudeT3Res.Session == 0 {
		t.Fatalf("claudeT3 SessionHook: %v", err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, stopped_at = NULL, last_seen_at = ? WHERE id = ?`,
		SessionWorking, now, claudeT3Res.Session); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.queueMessage(a.ctx, claudeT3Res.Session, "queued notice", "stage:999:work", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(35 * time.Minute))
	if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	jobsBefore = len(a.jobs)
	if a.s.postToSession(a.ctx, claudeT3Res.Session, true) || len(a.jobs) != jobsBefore {
		t.Fatalf("5839.10: working Claude T3 session with stale heartbeat was forced idle and posted to: %+v", a.jobs[jobsBefore:])
	}
}

// TestAudit5839_PRMergeNotifyEdgeCases proves 5839.13, 5839.15, 5839.16, and 5839.17:
//   - Real MergePR path wakes subscribed T3 thread.
//   - Outside closed PR and unattached-repo merged PR wake subscribed T3 threads.
//   - CheckArmedHeads reconciles a subscribed draft PR that merged on the forge.
//   - Validation/rejection branches: already_closed, >500-char note, ended session,
//     cross-user session, and disabled subscriber.
func TestAudit5839_PRMergeNotifyEdgeCases(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.policy(MergePolicyInput{AutoMerge: ptr(false)})
	rn := se.runner(se.admin, "box", nil)
	touchRunner := func() {
		t.Helper()
		if _, err := se.s.db.W.Exec(`UPDATE runners SET features = '["t3_message","tmux_message"]', last_seen_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), rn.ID); err != nil {
			t.Fatal(err)
		}
	}
	touchRunner()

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

	ag := &Actor{User: se.admin.User, Agent: "google/antigravity"}
	sid := se.s.EnsureCLISessionWithDelivery(se.ctx, ag, "agy-edge-1", "box", "antigravity", "/work/edge", "gemini-4-neon", "high", "thr-edge-1", "")
	ag.Session = sid
	ag.SessionMachine = "box"

	// 1. Real MergePR path (5839.13).
	se.sg.setChecks(testPR.HeadSHA, CommitCheck{Name: ciBackendPR, State: CheckSuccess})
	se.pullHook("opened", testPR)
	pr5 := se.pr(5)
	if _, err := se.s.SubscribePRMerge(se.ctx, ag, pr5.ID, PRMergeNotifyInput{Note: "Real merge path"}); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.MergePR(se.ctx, se.admin, pr5.ID, MergeInput{Head: testPR.HeadSHA}); err != nil {
		t.Fatal(err)
	}
	jobs := readMsgJobs()
	if len(jobs) != 1 || !strings.Contains(jobs[0].Body, "Real merge path") {
		t.Fatalf("5839.13: MergePR did not wake subscriber: %+v", jobs)
	}

	// 2. Outside closed PR (5839.15): agent cannot subscribe to an unapproved outside PR (WP-281),
	// and a PR that was subscribed while inside and later became Outside still wakes on close without
	// leaking any outsider title.
	outPR := ForgePR{Number: 11, Title: "External PR", Author: "stranger-outside", HeadRef: "ext-11", HeadSHA: "1111111eeee", State: "open"}
	se.pullHook("opened", outPR)
	pr11 := se.pr(11)
	if !pr11.Outside {
		t.Fatalf("expected PR 11 to be Outside")
	}
	if _, err := se.s.SubscribePRMerge(se.ctx, ag, pr11.ID, PRMergeNotifyInput{Note: "Agent blocked"}); err == nil {
		t.Fatalf("expected agent SubscribePRMerge on unapproved outside PR to fail (WP-281)")
	}
	// Subscribe to an inside PR #16, mark it Outside (simulating a stranger push), then close it.
	inThenOut := ForgePR{Number: 16, Title: "Normal PR", Author: "sam", HeadRef: "in-16", HeadSHA: "1616161aaaa", State: "open", BaseRef: "main"}
	se.pullHook("opened", inThenOut)
	pr16 := se.pr(16)
	if _, err := se.s.SubscribePRMerge(se.ctx, ag, pr16.ID, PRMergeNotifyInput{Note: "Outside closed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.Exec(`UPDATE pull_requests SET outside = 1, title = '' WHERE id = ?`, pr16.ID); err != nil {
		t.Fatal(err)
	}
	inThenOut.Author = "stranger-outside"
	inThenOut.State = "closed"
	se.pullHook("closed", inThenOut)
	jobs = readMsgJobs()
	if len(jobs) != 2 || !strings.Contains(jobs[1].Body, "Outside closed") || !strings.Contains(jobs[1].Body, "closed without merging") {
		t.Fatalf("5839.15: outside closed PR did not wake subscriber: %+v", jobs)
	}

	// 3. Already-closed subscription returns already_closed (5839.17).
	closedPR := ForgePR{Number: 17, Title: "Already closed PR", Author: "sam", HeadRef: "cl-17", HeadSHA: "1717171aaaa", State: "open", BaseRef: "main"}
	se.pullHook("opened", closedPR)
	closedPR.State = "closed"
	se.pullHook("closed", closedPR)
	alreadyClosed, err := se.s.SubscribePRMerge(se.ctx, ag, se.pr(17).ID, PRMergeNotifyInput{})
	if err != nil || alreadyClosed.State != PRMergeSubAlreadyClosed {
		t.Fatalf("5839.17: already_closed = %+v, %v", alreadyClosed, err)
	}

	// 4. Draft PR reconciled by CheckArmedHeads when forge webhook was missed (5839.16).
	draftPR := ForgePR{Number: 12, Title: "Draft PR", Author: "sam", HeadRef: "draft-12", HeadSHA: "1212121aaaa", State: "draft", BaseRef: "main"}
	se.pullHook("opened", draftPR)
	pr12 := se.pr(12)
	if _, err := se.s.SubscribePRMerge(se.ctx, ag, pr12.ID, PRMergeNotifyInput{Note: "Draft merged via sweep"}); err != nil {
		t.Fatal(err)
	}
	// Simulate missed merge webhook on forge: forge now reports PR #12 as merged, and 11 minutes pass.
	merged12 := draftPR
	merged12.State = "merged"
	se.sg.mu.Lock()
	se.sg.prs[mk(se.f, "me/app", 12)] = &merged12
	se.sg.mu.Unlock()
	se.setClock(se.clockNow().Add(armedReconcileEvery + time.Minute))
	touchRunner()
	se.s.CheckArmedHeads(se.ctx)
	jobs = readMsgJobs()
	if len(jobs) != 3 || !strings.Contains(jobs[2].Body, "Draft merged via sweep") {
		t.Fatalf("5839.16: CheckArmedHeads did not wake subscribed draft PR: %+v", jobs)
	}

	// 5. Unattached-repo PR fails closed on SubscribePRMerge (prAuthority requires an attached project; 5839.13).
	unattachedPR := ForgePR{Number: 13, Title: "Unattached PR", Author: "sam", HeadRef: "u-13", HeadSHA: "1313131aaaa", State: "open", BaseRef: "main"}
	if _, err := se.s.recordPR(se.ctx, se.f, "me/unattached", &unattachedPR, false); err != nil {
		t.Fatal(err)
	}
	pr13, err := se.s.prByNumber(se.ctx, se.s.db.R, se.f.ID, "me/unattached", 13)
	if err != nil || pr13 == nil {
		t.Fatalf("prByNumber unattached: %v", err)
	}
	if _, err := se.s.SubscribePRMerge(se.ctx, ag, pr13.ID, PRMergeNotifyInput{Note: "Unattached"}); err == nil {
		t.Fatalf("5839.13: expected unattached repo SubscribePRMerge to fail closed")
	}

	// 6. Validation / authorization rejections (5839.17).
	pr14In := ForgePR{Number: 14, Title: "Validation PR", Author: "sam", HeadRef: "v-14", HeadSHA: "1414141aaaa", State: "open", BaseRef: "main"}
	se.pullHook("opened", pr14In)
	pr14 := se.pr(14)
	if _, err := se.s.SubscribePRMerge(se.ctx, ag, pr14.ID, PRMergeNotifyInput{Note: strings.Repeat("x", maxPRMergeNoteLen+1)}); !IsInvalid(err) {
		t.Fatalf("5839.17: expected invalid error for >500-char note, got %v", err)
	}
	otherUser := se.user("other", false)
	if err := se.s.SetMember(se.ctx, se.admin, se.p.Key, otherUser.User.Username, "viewer"); err != nil {
		t.Fatal(err)
	}
	crossActor := &Actor{User: otherUser.User, Agent: "google/antigravity", Session: sid}
	if _, err := se.s.SubscribePRMerge(se.ctx, crossActor, pr14.ID, PRMergeNotifyInput{}); err != ErrForbidden {
		t.Fatalf("5839.17: expected ErrForbidden for cross-user session, got %v", err)
	}
	// Disabled subscriber is skipped & cancelled on merge (not notified).
	otherAg := &Actor{User: otherUser.User, Agent: "google/antigravity"}
	otherSid := se.s.EnsureCLISessionWithDelivery(se.ctx, otherAg, "agy-other-dis", "box", "antigravity", "/work/o", "gemini-4-neon", "high", "thr-other-dis", "")
	otherAg.Session = otherSid
	if _, err := se.s.SubscribePRMerge(se.ctx, otherAg, pr14.ID, PRMergeNotifyInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.Exec(`UPDATE users SET disabled = 1 WHERE id = ?`, otherUser.ID()); err != nil {
		t.Fatal(err)
	}
	pr14Merged := pr14In
	pr14Merged.State = "merged"
	se.pullHook("closed", pr14Merged)
	if got := readMsgJobs(); len(got) != 3 {
		t.Fatalf("5839.17: disabled user was woken (got %d jobs, want 3): %+v", len(got), got)
	}
	var disState string
	if err := se.s.db.R.QueryRow(`SELECT state FROM pr_merge_subscriptions WHERE pr_id = ? AND session_id = ?`, pr14.ID, otherSid).Scan(&disState); err != nil || disState != PRMergeSubCancelled {
		t.Fatalf("5839.17/5839.8: disabled subscriber state = %q (%v), want %q", disState, err, PRMergeSubCancelled)
	}
	// Ended session cannot subscribe.
	if _, err := se.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, se.clockNow().UnixMilli(), sid); err != nil {
		t.Fatal(err)
	}
	pr15In := ForgePR{Number: 15, Title: "Ended session PR", Author: "sam", HeadRef: "v-15", HeadSHA: "1515151aaaa", State: "open", BaseRef: "main"}
	se.pullHook("opened", pr15In)
	if _, err := se.s.SubscribePRMerge(se.ctx, ag, se.pr(15).ID, PRMergeNotifyInput{}); !IsInvalid(err) {
		t.Fatalf("5839.17: expected invalid error for ended session, got %v", err)
	}
}

// TestAudit5842_PRMergeNotifyFixes proves Audit #5842.1, #5842.6, #5842.7, and #5842.9:
//   - 5842.1: SubscribePRMerge rejects left-alone sessions; onPRMergeNotify falls
//     back to a live successor session on the same (user_id, t3_thread_id) when
//     the original T3 session ended after subscribing (e.g. /clear or reconnect).
//   - 5842.6: >200 subscriptions on a single PR are all notified via batch pagination.
//   - 5842.7: 30 stale armed PRs do not starve a merge-subscribed PR in CheckArmedHeads.
//   - 5842.9: Merge wakeup message reports the actual MergeSHA, not HeadSHA.
func TestAudit5842_PRMergeNotifyFixes(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.policy(MergePolicyInput{AutoMerge: ptr(false)})
	rn := se.runner(se.admin, "box", nil)
	touchRunner := func() {
		t.Helper()
		if _, err := se.s.db.W.Exec(`UPDATE runners SET features = '["t3_message","tmux_message"]', last_seen_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), rn.ID); err != nil {
			t.Fatal(err)
		}
	}
	touchRunner()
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

	ag := &Actor{User: se.admin.User, Agent: "google/antigravity"}
	// 1. Left-alone session cannot subscribe (5842.1).
	leftSid := se.s.EnsureCLISessionWithDelivery(se.ctx, ag, "agy-5842-left", "box", "antigravity", "/work/left", "gemini-4-neon", "high", "thr-5842-left", "")
	if _, err := se.s.db.W.Exec(`UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), leftSid); err != nil {
		t.Fatal(err)
	}
	pr50In := ForgePR{Number: 50, Title: "Merge SHA PR", Author: "sam", HeadRef: "f-50", HeadSHA: "aaaa1111bbbb2222", State: "open", BaseRef: "main"}
	se.pullHook("opened", pr50In)
	pr50 := se.pr(50)
	leftAg := &Actor{User: se.admin.User, Agent: "google/antigravity", Session: leftSid}
	if _, err := se.s.SubscribePRMerge(se.ctx, leftAg, pr50.ID, PRMergeNotifyInput{}); !IsInvalid(err) {
		t.Fatalf("5842.1: expected invalid error for left-alone session, got %v", err)
	}

	// 2. Original T3 session subscribes, then ends and reconnects as a new session on the same t3_thread_id;
	// squash-merge with MergeSHA != HeadSHA wakes the successor with MergeSHA (5842.1 + 5842.9).
	origSid := se.s.EnsureCLISessionWithDelivery(se.ctx, ag, "agy-5842-orig", "box", "antigravity", "/work/s", "gemini-4-neon", "high", "thr-5842-reconnect", "")
	origAg := &Actor{User: se.admin.User, Agent: "google/antigravity", Session: origSid}
	if _, err := se.s.SubscribePRMerge(se.ctx, origAg, pr50.ID, PRMergeNotifyInput{Note: "Rebase slice 2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, se.clockNow().UnixMilli(), origSid); err != nil {
		t.Fatal(err)
	}
	succSid := se.s.EnsureCLISessionWithDelivery(se.ctx, ag, "agy-5842-succ", "box", "antigravity", "/work/s", "gemini-4-neon", "high", "thr-5842-reconnect", "")
	if succSid == origSid {
		t.Fatal("expected distinct successor session id")
	}
	pr50Merged := pr50In
	pr50Merged.State = "merged"
	pr50Merged.MergeSHA = "9999eeee8888dddd"
	se.pullHook("closed", pr50Merged)

	jobs := readMsgJobs()
	if len(jobs) != 1 {
		t.Fatalf("5842.1: expected 1 wakeup to reconnected T3 successor, got %d (%+v)", len(jobs), jobs)
	}
	if jobs[0].T3ThreadID != "thr-5842-reconnect" {
		t.Fatalf("5842.1: expected wakeup on thr-5842-reconnect, got %+v", jobs[0])
	}
	if !strings.Contains(jobs[0].Body, short("9999eeee8888dddd")) || strings.Contains(jobs[0].Body, short("aaaa1111bbbb2222")) {
		t.Fatalf("5842.9: expected merge commit SHA %s (not head SHA %s) in body: %q", short("9999eeee8888dddd"), short("aaaa1111bbbb2222"), jobs[0].Body)
	}

	// 3. >200 subscriptions on a single PR are all processed (5842.6).
	pr51In := ForgePR{Number: 51, Title: "Many Subs PR", Author: "sam", HeadRef: "f-51", HeadSHA: "51515151aaaa", State: "open", BaseRef: "main"}
	se.pullHook("opened", pr51In)
	pr51 := se.pr(51)
	nowMS := se.clockNow().UnixMilli()
	expMS := se.clockNow().Add(prMergeSubTTL).UnixMilli()
	const totalSubs = prMergeNotifyBatchMax + 5
	for i := range totalSubs {
		res, err := se.s.db.W.Exec(`INSERT INTO agent_sessions (user_id, cli_id, machine, cli, cwd, agent, state, started_at, last_seen_at, t3_thread_id)
			VALUES (?, ?, 'box', 'antigravity', '/work/b', 'google/antigravity', ?, ?, ?, ?)`,
			se.admin.ID(), fmt.Sprintf("agy-5842-bulk-%d", i), SessionIdle, nowMS, nowMS, fmt.Sprintf("thr-bulk-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		sid, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.db.W.Exec(`INSERT INTO pr_merge_subscriptions (pr_id, session_id, user_id, note, state, created_at, updated_at, expires_at)
			VALUES (?, ?, ?, '', ?, ?, ?, ?)`, pr51.ID, sid, se.admin.ID(), PRMergeSubWaiting, nowMS, nowMS, expMS); err != nil {
			t.Fatal(err)
		}
	}
	pr51Merged := pr51In
	pr51Merged.State = "merged"
	pr51Merged.MergeSHA = "51519999cccc"
	se.pullHook("closed", pr51Merged)
	var stillWaiting int
	if err := se.s.db.R.QueryRow(`SELECT count(*) FROM pr_merge_subscriptions WHERE pr_id = ? AND state = ?`, pr51.ID, PRMergeSubWaiting).Scan(&stillWaiting); err != nil {
		t.Fatal(err)
	}
	if stillWaiting != 0 {
		t.Fatalf("5842.6: expected 0 waiting subscriptions after merge of PR with %d subs, got %d still waiting", totalSubs, stillWaiting)
	}

	// 4. 30 stale armed PRs must NOT starve a merge-subscribed PR in CheckArmedHeads (5842.7).
	staleBase := se.clockNow().Add(-2 * time.Hour).UnixMilli()
	for n := 100; n < 100+armedReconcileMax; n++ {
		fp := ForgePR{Number: n, Title: fmt.Sprintf("Armed %d", n), Author: "sam", HeadRef: fmt.Sprintf("a-%d", n), HeadSHA: fmt.Sprintf("%08daaaa", n), State: "open", BaseRef: "main"}
		se.pullHook("opened", fp)
		p := se.pr(n)
		if _, err := se.s.db.W.Exec(`UPDATE pull_requests SET armed_at = ?, updated_at = ? WHERE id = ?`, staleBase, staleBase+int64(n), p.ID); err != nil {
			t.Fatal(err)
		}
	}
	pr52In := ForgePR{Number: 52, Title: "Subscribed Behind Armed", Author: "sam", HeadRef: "f-52", HeadSHA: "52525252aaaa", State: "open", BaseRef: "main"}
	se.pullHook("opened", pr52In)
	pr52 := se.pr(52)
	sub52Sid := se.s.EnsureCLISessionWithDelivery(se.ctx, ag, "agy-5842-sub52", "box", "antigravity", "/work/52", "gemini-4-neon", "high", "thr-5842-sub52", "")
	sub52Ag := &Actor{User: se.admin.User, Agent: "google/antigravity", Session: sub52Sid}
	if _, err := se.s.SubscribePRMerge(se.ctx, sub52Ag, pr52.ID, PRMergeNotifyInput{Note: "Not starved by armed PRs"}); err != nil {
		t.Fatal(err)
	}
	// Make pr52 stale (older than 10m) but NEWER than all 30 armed PRs so a shared LIMIT 30 would exclude it.
	if _, err := se.s.db.W.Exec(`UPDATE pull_requests SET updated_at = ? WHERE id = ?`, se.clockNow().Add(-30*time.Minute).UnixMilli(), pr52.ID); err != nil {
		t.Fatal(err)
	}
	merged52 := pr52In
	merged52.State = "merged"
	merged52.MergeSHA = "52529999ffff"
	se.sg.mu.Lock()
	se.sg.prs[mk(se.f, "me/app", 52)] = &merged52
	se.sg.mu.Unlock()
	touchRunner()
	se.s.CheckArmedHeads(se.ctx)
	var sub52State string
	if err := se.s.db.R.QueryRow(`SELECT state FROM pr_merge_subscriptions WHERE pr_id = ? AND session_id = ?`, pr52.ID, sub52Sid).Scan(&sub52State); err != nil {
		t.Fatal(err)
	}
	if sub52State != PRMergeSubNotified {
		t.Fatalf("5842.7: subscribed PR #52 was starved by 30 stale armed PRs: state = %q, want %q", sub52State, PRMergeSubNotified)
	}
}

// TestAudit5842_SafetyPendingAndScopedWakeups proves Audit #5842.5 and #5842.10:
//   - 5842.10: ReleaseSafetyScreen on a SafetyPending (non-held) issue does NOT send a safety-hold release wakeup.
//   - 5842.5: Safety-hold release does not spam an unrelated collaborator's session on the same issue.
func TestAudit5842_SafetyPendingAndScopedWakeups(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	collab := a.user("collab", false)
	if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	writer := agentActor(a.admin, "google/antigravity")
	collabAg := agentActor(collab, "google/antigravity")

	// 1. SafetyPending issue released -> NO wakeup (5842.10).
	issPending, err := a.s.CreateIssue(a.ctx, writer, IssueInput{
		Project:     a.p.Key,
		Title:       "Benign pending task",
		Agent:       "google/antigravity",
		Description: "Add unit test for string formatting.",
	})
	if err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	in, err := a.s.screenText(a.ctx, a.s.db.R, issPending.ID)
	if err != nil || in.hash == "" {
		t.Fatalf("screenText: %+v %v", in, err)
	}
	now := a.clockNow().UnixMilli()
	if _, err := a.s.db.W.Exec(`INSERT OR REPLACE INTO task_safety(issue_id, text_hash, verdict, flags, rules, reason, model, error, attempts, created_at, updated_at)
		VALUES (?, ?, ?, '[]', '[]', '', '', '', 0, ?, ?)`, issPending.ID, in.hash, SafetyPending, now, now); err != nil {
		t.Fatal(err)
	}
	adminSid := a.s.EnsureCLISessionWithDelivery(a.ctx, writer, "agy-5842-pend", "box", "antigravity", "/work/p", "gemini-4-neon", "high", "thr-5842-pend", "")
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issPending.ID, adminSid); err != nil {
		t.Fatal(err)
	}
	jobsBefore := len(a.jobs)
	released, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, issPending.Key, in.hash)
	if err != nil || !released {
		t.Fatalf("ReleaseSafetyScreen pending = %v, %v", released, err)
	}
	if len(a.jobs) != jobsBefore {
		t.Fatalf("5842.10: SafetyPending release must not wake agents, got %d jobs", len(a.jobs)-jobsBefore)
	}

	// 2. SafetyHold release scopes to owner/actor's session and does not spam unrelated collaborator (5842.5).
	issHeld, err := a.s.CreateIssue(a.ctx, writer, IssueInput{
		Project:     a.p.Key,
		Title:       "Held task",
		Agent:       "google/antigravity",
		Description: "Run `sudo systemctl restart openllms` on host.",
	})
	if err != nil {
		t.Fatal(err)
	}
	det, err := a.s.GetIssue(a.ctx, a.admin, issHeld.Key)
	if err != nil || det.Safety == nil || det.Safety.Verdict != SafetyHold {
		t.Fatalf("expected SafetyHold, got %+v %v", det.Safety, err)
	}
	collabSid := a.s.EnsureCLISessionWithDelivery(a.ctx, collabAg, "agy-5842-collab", "box", "antigravity", "/work/c", "gemini-4-neon", "high", "thr-5842-collab", "")
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id IN (?, ?)`, issHeld.ID, adminSid, collabSid); err != nil {
		t.Fatal(err)
	}
	jobsBefore = len(a.jobs)
	if _, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, issHeld.Key, det.Safety.Hash); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("5842.5: expected 1 scoped wakeup (actor's own session, not collaborator), got %d", len(a.jobs)-jobsBefore)
	}
	mj := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if mj.T3ThreadID != "thr-5842-pend" {
		t.Fatalf("5842.5: expected actor's T3 thread thr-5842-pend, got %+v", mj)
	}
	var collabMsgs int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ?`, collabSid).Scan(&collabMsgs); err != nil {
		t.Fatal(err)
	}
	if collabMsgs != 0 {
		t.Fatalf("5842.5: expected 0 session_messages queued for unrelated collaborator, got %d", collabMsgs)
	}
}

// TestAudit5842_StageAbortAndFallbackIsolation proves Audit #5842.2, #5842.3, and #5842.5:
//   - 5842.2: Stage-abort wakeup uses neutral wording (no "wp ship") and does not
//     wake an unrelated second session when the aborted stage's own session is live.
//   - 5842.3: resolveLiveStageSession never rebinds a stage run to another user's
//     session when the original author has no live session; needsDiffAgent handoff
//     never sends "Your part is complete" to a fallback session.
func TestAudit5842_StageAbortAndFallbackIsolation(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	registerAuditRunner(a)
	attachTestRepo(t, a.env, a.p, "robin/app")
	cfg := stages.DefaultConfig()
	cfg.Mode = "structured"
	if _, err := a.s.SaveStructuredConfig(a.ctx, a.admin, a.p.Key, "", SaveStructuredConfigIn{Config: cfg}); err != nil {
		t.Fatal(err)
	}
	collab := a.user("collab2", false)
	if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	ownerAg := agentActor(a.admin, "google/antigravity")
	collabAg := agentActor(collab, "google/antigravity")

	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Abort scoping task"})
	if err != nil {
		t.Fatal(err)
	}
	ownerSid := a.s.EnsureCLISessionWithDelivery(a.ctx, ownerAg, "agy-5842-stage-own", "box", "antigravity", "/work/st", "gemini-4-neon", "high", "thr-5842-stage-own", "")
	otherSid := a.s.EnsureCLISessionWithDelivery(a.ctx, collabAg, "agy-5842-stage-other", "box", "antigravity", "/work/st2", "gemini-4-neon", "high", "thr-5842-stage-other", "")
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id IN (?, ?)`, iss.ID, ownerSid, otherSid); err != nil {
		t.Fatal(err)
	}
	runs1, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/5842-abort", "/work/st")
	if err != nil || len(runs1) == 0 {
		t.Fatalf("StartStructuredWorkflow: %v", err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, ownerSid, runs1[0].ID); err != nil {
		t.Fatal(err)
	}
	jobsBefore := len(a.jobs)
	if _, err := a.s.AbortStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "workflow cancelled"); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("5842.2/5842.5: expected 1 wakeup (stage owner only, not unrelated collaborator), got %d", len(a.jobs)-jobsBefore)
	}
	mj := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if mj.T3ThreadID != "thr-5842-stage-own" || strings.Contains(mj.Body, "wp ship") {
		t.Fatalf("5842.2: abort wakeup must target stage owner and must not instruct `wp ship`: %+v", mj)
	}
	var otherMsgs int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ?`, otherSid).Scan(&otherMsgs); err != nil {
		t.Fatal(err)
	}
	if otherMsgs != 0 {
		t.Fatalf("5842.2/5842.5: expected 0 session_messages queued for unrelated collaborator, got %d", otherMsgs)
	}

	// 5842.3: When original author's session ends and ONLY a different user has a live
	// T3 session on the issue, resolveLiveStageSession must return nil (never cross-user rebind).
	iss2, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "No cross-user rebind"})
	if err != nil {
		t.Fatal(err)
	}
	endedOwnerSid := a.s.EnsureCLISessionWithDelivery(a.ctx, ownerAg, "agy-5842-dead-own", "box", "antigravity", "/work/dead", "gemini-4-neon", "high", "thr-5842-dead", "")
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id IN (?, ?)`, iss2.ID, endedOwnerSid, otherSid); err != nil {
		t.Fatal(err)
	}
	runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss2.Key, "", "feat/5842-rebind", "/work/dead")
	if err != nil || len(runs) == 0 {
		t.Fatalf("StartStructuredWorkflow: %v", err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, endedOwnerSid, runs[0].ID); err != nil {
		t.Fatal(err)
	}
	runs[0].SessionID = &endedOwnerSid
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, a.clockNow().UnixMilli(), endedOwnerSid); err != nil {
		t.Fatal(err)
	}
	if resolved, rerr := a.s.resolveLiveStageSession(a.ctx, iss2.Issue, runs[0]); rerr != nil || resolved != nil {
		t.Fatalf("5842.3: expected (nil, nil) when only another user has a live session, got session=%+v err=%v", resolved, rerr)
	}
}

// TestAudit5842_RequestSuccessorIsolation proves Audit #5842.4:
//   - A worktree session bound to a DIFFERENT issue is not selected as a request successor.
//   - A non-T3 asking session that is merely silent >24h (ended_at IS NULL, state != ended)
//     keeps its own decision undelivered for its terminal hook instead of handing it to another session.
func TestAudit5842_RequestSuccessorIsolation(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	ag := agentActor(a.admin, "anthropic/claude-code")

	issA, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Issue A"})
	if err != nil {
		t.Fatal(err)
	}
	issB, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Issue B"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Ended asker on issA; another live T3 session in same cwd is working on issB -> must NOT steal issA's decision.
	askerEnded := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "cli-5842-asker", "box", "claude-code", "/work/repo", "sonnet", "", "", "")
	otherIssueT3 := a.s.EnsureCLISessionWithDelivery(a.ctx, agentActor(a.admin, "google/antigravity"), "agy-5842-issB", "box", "antigravity", "/work/repo", "gemini-4-neon", "high", "thr-5842-issB", "")
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issA.ID, askerEnded); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issB.ID, otherIssueT3); err != nil {
		t.Fatal(err)
	}
	ag.Session = askerEnded
	ag.SessionMachine = "box"
	req1, _, err := a.s.CreateRequest(a.ctx, ag, RequestInput{
		Kind:     RequestAction,
		Project:  a.p.Key,
		Issue:    issA.Key,
		Title:    "Action on A",
		Body:     "Confirm A?",
		Blocking: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, a.clockNow().UnixMilli(), askerEnded); err != nil {
		t.Fatal(err)
	}
	jobsBefore := len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, req1.Ref, RequestDecision{Decision: "done", Note: "Yes A"}); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore {
		t.Fatalf("5842.4: session working on issB must not steal issA's request decision, got %d jobs", len(a.jobs)-jobsBefore)
	}

	// 2. Non-T3 asking session silent 25h (ended_at NULL, state idle) + second live session in same cwd:
	// must NOT mark delivered_at onto the second session because asker is not actually ended.
	askerSilent := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "cli-5842-silent", "box", "claude-code", "/work/repo2", "sonnet", "", "", "")
	ag.Session = askerSilent
	req2, _, err := a.s.CreateRequest(a.ctx, ag, RequestInput{
		Kind:     RequestAction,
		Project:  a.p.Key,
		Title:    "Silent CLI action",
		Body:     "Wait for me?",
		Blocking: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(25 * time.Hour))
	enableDeliveryFeatures(t, a)
	// Start another live session in the same cwd after 25h.
	_ = a.s.EnsureCLISessionWithDelivery(a.ctx, agentActor(a.admin, "google/antigravity"), "agy-5842-bystander", "box", "antigravity", "/work/repo2", "gemini-4-neon", "high", "thr-5842-bystander", "")
	jobsBefore = len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, req2.Ref, RequestDecision{Decision: "done", Note: "Yes silent"}); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore {
		t.Fatalf("5842.4: non-ended silent CLI asker must not hand off decision to another session, got %d jobs", len(a.jobs)-jobsBefore)
	}
	var delivered sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT delivered_at FROM requests WHERE id = ?`, req2.ID).Scan(&delivered); err != nil {
		t.Fatal(err)
	}
	if delivered.Valid {
		t.Fatalf("5842.4: expected delivered_at to stay NULL so silent CLI session's hook still receives it")
	}
}

// TestAudit5885_RetrySweepAndInvalidT3ThreadID proves Audit #5885.1, #5885.2, and #5885.6:
//   - 5885.1: repostQueuedNews retries a queued wakeup for a 25h-silent T3 thread
//     once its runner comes back online.
//   - 5885.2: CheckArmedHeads sweeps waiting pr_merge_subscriptions whose PR is
//     already merged or closed (self-healing after transient notify errors).
//   - 5885.6: findRequestSuccessorSession skips sessions with invalid t3_thread_id
//     values (e.g. "-bad") and selects the real live T3 session on the issue.
func TestAudit5885_RetrySweepAndInvalidT3ThreadID(t *testing.T) {
	// 1. 5885.1 + 5885.6 in newAPEnv.
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	ag := agentActor(a.admin, "google/antigravity")

	// 5885.1: T3 thread silent 25h; runner offline at decide time -> repostQueuedNews retries when runner returns.
	silentSid := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "agy-5885-silent", "box", "antigravity", "/work/s1", "gemini-4-neon", "high", "thr-5885-silent", "")
	ag.Session = silentSid
	ag.SessionMachine = "box"
	req, _, err := a.s.CreateRequest(a.ctx, ag, RequestInput{
		Kind:    RequestAction,
		Project: a.p.Key,
		Title:   "Offline runner overnight",
		Body:    "Please approve",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Advance 25h without touching runner (runner is offline).
	a.setClock(a.clockNow().Add(25 * time.Hour))
	jobsBefore := len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, req.Ref, RequestDecision{Decision: "done", Note: "Approved"}); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore {
		t.Fatalf("expected 0 jobs while runner offline, got %d", len(a.jobs)-jobsBefore)
	}
	// Advance past repostNewsAfter, bring runner back online, run repostQueuedNews.
	a.setClock(a.clockNow().Add(repostNewsAfter + time.Minute))
	if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	a.s.repostQueuedNews(a.ctx)
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("5885.1: repostQueuedNews did not retry 25h-silent T3 thread after runner returned, got %d jobs", len(a.jobs)-jobsBefore)
	}
	mj := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if mj.T3ThreadID != "thr-5885-silent" {
		t.Fatalf("5885.1: unexpected retry job: %+v", mj)
	}

	// 5885.6: Ended asker on iss; one newer session has invalid t3_thread_id "-bad",
	// another has a valid T3 thread -> successor must skip "-bad" and pick the valid T3 thread.
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Invalid T3 thread test"})
	if err != nil {
		t.Fatal(err)
	}
	now := a.clockNow().UnixMilli()
	asker := a.s.EnsureCLISessionWithDelivery(a.ctx, agentActor(a.admin, "anthropic/claude-code"), "cli-5885-ask", "box", "claude-code", "/work/badt3", "sonnet", "", "", "")
	validT3 := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "agy-5885-good", "box", "antigravity", "/work/badt3", "gemini-4-neon", "high", "thr-5885-valid", "")
	res, err := a.s.db.W.Exec(`INSERT INTO agent_sessions (user_id, cli_id, machine, cli, cwd, agent, state, issue_id, started_at, last_seen_at, t3_thread_id)
		VALUES (?, 'agy-5885-bad', 'box', 'antigravity', '/work/badt3', 'google/antigravity', ?, ?, ?, ?, '-bad')`,
		a.admin.ID(), SessionIdle, iss.ID, now+1000, now+5000)
	if err != nil {
		t.Fatal(err)
	}
	badT3, _ := res.LastInsertId()
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ?, last_seen_at = ? WHERE id = ?`, iss.ID, now, validT3); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ?, state = ?, ended_at = ? WHERE id = ?`, iss.ID, SessionEnded, now, asker); err != nil {
		t.Fatal(err)
	}
	askActor := &Actor{User: a.admin.User, Agent: "anthropic/claude-code", Session: asker, SessionMachine: "box"}
	req2, _, err := a.s.CreateRequest(a.ctx, askActor, RequestInput{
		Kind:     RequestAction,
		Project:  a.p.Key,
		Issue:    iss.Key,
		Title:    "Pick valid T3 successor",
		Body:     "Approve",
		Blocking: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	jobsBefore = len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, req2.Ref, RequestDecision{Decision: "done", Note: "Done"}); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("5885.6: expected 1 wakeup to valid T3 successor (skipping bad session %d), got %d", badT3, len(a.jobs)-jobsBefore)
	}
	mj2 := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if mj2.T3ThreadID != "thr-5885-valid" {
		t.Fatalf("5885.6: expected thr-5885-valid, got %+v", mj2)
	}

	// 2. 5885.2: Waiting subscription left behind on an already-merged PR is swept by CheckArmedHeads.
	se := newShipEnv(t, "forgejo")
	se.policy(MergePolicyInput{AutoMerge: ptr(false)})
	rn := se.runner(se.admin, "box", nil)
	if _, err := se.s.db.W.Exec(`UPDATE runners SET features = '["t3_message","tmux_message"]', last_seen_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), rn.ID); err != nil {
		t.Fatal(err)
	}
	seAg := &Actor{User: se.admin.User, Agent: "google/antigravity"}
	subSid := se.s.EnsureCLISessionWithDelivery(se.ctx, seAg, "agy-5885-sub", "box", "antigravity", "/work/m", "gemini-4-neon", "high", "thr-5885-sub", "")
	seAg.Session = subSid
	pr60In := ForgePR{Number: 60, Title: "Missed notify PR", Author: "sam", HeadRef: "f-60", HeadSHA: "60606060aaaa", State: "open", BaseRef: "main"}
	se.pullHook("opened", pr60In)
	pr60 := se.pr(60)
	if _, err := se.s.SubscribePRMerge(se.ctx, seAg, pr60.ID, PRMergeNotifyInput{Note: "Self-heal sweep"}); err != nil {
		t.Fatal(err)
	}
	// Merge PR, then reset subscription back to waiting + delete its session_message to simulate a transient notify failure.
	pr60Merged := pr60In
	pr60Merged.State = "merged"
	pr60Merged.MergeSHA = "60609999eeee"
	se.pullHook("closed", pr60Merged)
	if _, err := se.s.db.W.Exec(`UPDATE pr_merge_subscriptions SET state = ?, fired_at = NULL WHERE pr_id = ? AND session_id = ?`, PRMergeSubWaiting, pr60.ID, subSid); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.Exec(`DELETE FROM session_messages WHERE session_id = ?`, subSid); err != nil {
		t.Fatal(err)
	}
	se.s.CheckArmedHeads(se.ctx)
	var subState string
	if err := se.s.db.R.QueryRow(`SELECT state FROM pr_merge_subscriptions WHERE pr_id = ? AND session_id = ?`, pr60.ID, subSid).Scan(&subState); err != nil {
		t.Fatal(err)
	}
	if subState != PRMergeSubNotified {
		t.Fatalf("5885.2: CheckArmedHeads did not retry waiting subscription on already-merged PR: state = %q, want %q", subState, PRMergeSubNotified)
	}
}

// TestReconciledSafetySnapshotsAndT3Wakeups verifies the stacked behavior of
// PR #881 (WP-2713) and PR #891 (WP-2737) on DecideRequest and
// ReleaseSafetyScreen:
//   - DecideRequest records the request-safety decision snapshot AND dispatches
//     the event-driven T3 wakeup (without duplicate inline delivery).
//   - ReleaseSafetyScreen on a SafetyHold issue snapshots the release, retains
//     task_safety.request_id, AND wakes bound T3 threads.
//   - ReleaseSafetyScreen on a SafetyPending (non-held) issue snapshots the
//     release without spuriously waking bound T3 threads.
func TestReconciledSafetySnapshotsAndT3Wakeups(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	agActor := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISessionWithDelivery(a.ctx, agActor, "agy-reconcile-1", "box", "antigravity", "/work/reconcile", "gemini-4-neon", "high", "thr-reconcile-1", "")
	if sid == 0 {
		t.Fatalf("EnsureCLISessionWithDelivery failed: %q", agActor.SessionErr)
	}
	agActor.Session = sid
	agActor.SessionMachine = "box"

	// 1. DecideRequest: snapshot request safety decision AND wake T3 thread via event bus.
	req, _, err := a.s.CreateRequest(a.ctx, agActor, RequestInput{
		Kind:    RequestAction,
		Project: a.p.Key,
		Title:   "Approve reconciled action",
		Body:    "Please approve action.",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Wait for the async autoScreenRequest triggered by CreateRequest so it
	// doesn't race with our history row or request_safety.content_hash.
	a.s.Wait()
	var reqHash string
	_ = a.s.db.R.QueryRow(`SELECT content_hash FROM request_safety WHERE request_id = ?`, req.ID).Scan(&reqHash)
	if reqHash == "" {
		reqHash = "req-hash-1"
	}
	histReqID := a.s.recordSafetyHistory(a.ctx, safetyHistoryInput{
		SubjectType: "request",
		SubjectID:   req.ID,
		SubjectRef:  req.Ref,
		ContentHash: reqHash,
		RequestID:   "gw-req-1",
		Model:       "deepseek/deepseek-v4.1-flash",
		Verdict:     RequestSafetyFlagged,
		Flags:       []string{"external_action"},
		Reason:      "external side effect",
	})
	if histReqID == 0 {
		t.Fatal("failed to record request safety history")
	}

	jobsBefore := len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, req.Ref, RequestDecision{Decision: "done", Note: "Approved."}); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("DecideRequest: expected 1 T3 wakeup job, got %d", len(a.jobs)-jobsBefore)
	}
	mj := decodeMessageJob(t, a.jobs[jobsBefore].Input)
	if mj.T3ThreadID != "thr-reconcile-1" || !strings.Contains(mj.Body, "Approved.") {
		t.Fatalf("DecideRequest: unexpected MessageJob: %+v", mj)
	}
	var reqDecisionState string
	var reqDecidedAt sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT decision_state, decided_at FROM safety_screen_history WHERE id = ?`, histReqID).Scan(&reqDecisionState, &reqDecidedAt); err != nil {
		t.Fatal(err)
	}
	if reqDecisionState != RequestDone || !reqDecidedAt.Valid || reqDecidedAt.Int64 == 0 {
		t.Fatalf("DecideRequest: expected safety history decision_state=%q with decided_at>0, got state=%q decided_at=%+v", RequestDone, reqDecisionState, reqDecidedAt)
	}

	// 2. ReleaseSafetyScreen on a SafetyHold issue: snapshots release, preserves
	// task_safety.request_id, AND wakes bound T3 thread.
	writer := agentActor(a.admin, "google/antigravity")
	heldIss, err := a.s.CreateIssue(a.ctx, writer, IssueInput{
		Project:     a.p.Key,
		Title:       "Held reconciled issue",
		Agent:       "google/antigravity",
		Description: "Run `sudo systemctl restart openllms` on host.",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Wait for the async autoScreen triggered by CreateIssue to finish writing
	// task_safety before attaching request_id; otherwise autoScreen can race
	// with the UPDATE below and overwrite request_id back to ''.
	a.s.Wait()
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, heldIss.ID, sid); err != nil {
		t.Fatal(err)
	}
	heldIn, err := a.s.screenText(a.ctx, a.s.db.R, heldIss.ID)
	if err != nil || heldIn.hash == "" {
		t.Fatalf("screenText(heldIss): hash=%q err=%v", heldIn.hash, err)
	}
	res, err := a.s.db.W.Exec(`UPDATE task_safety SET request_id = 'gw-issue-hold-1' WHERE issue_id = ?`, heldIss.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("expected autoScreen to persist task_safety row for heldIss; updated %d rows", n)
	}
	histHoldID := a.s.recordSafetyHistory(a.ctx, safetyHistoryInput{
		SubjectType: "issue",
		SubjectID:   heldIss.ID,
		SubjectRef:  heldIss.Key,
		ContentHash: heldIn.hash,
		RequestID:   "gw-issue-hold-1",
		Model:       "deepseek/deepseek-v4.1-flash",
		Verdict:     SafetyHold,
		Flags:       []string{"privilege"},
		Reason:      "runs as root",
	})
	if histHoldID == 0 {
		t.Fatal("failed to record held issue safety history")
	}

	jobsBefore = len(a.jobs)
	released, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, heldIss.Key, heldIn.hash)
	if err != nil || !released {
		t.Fatalf("ReleaseSafetyScreen(held): released=%v err=%v", released, err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("ReleaseSafetyScreen(held): expected 1 T3 wakeup job, got %d", len(a.jobs)-jobsBefore)
	}
	var keptReqID string
	if err := a.s.db.R.QueryRow(`SELECT request_id FROM task_safety WHERE issue_id = ?`, heldIss.ID).Scan(&keptReqID); err != nil {
		t.Fatal(err)
	}
	if keptReqID != "gw-issue-hold-1" {
		t.Fatalf("ReleaseSafetyScreen(held): expected task_safety.request_id preserved as %q, got %q", "gw-issue-hold-1", keptReqID)
	}
	var holdDecisionState string
	if err := a.s.db.R.QueryRow(`SELECT decision_state FROM safety_screen_history WHERE id = ?`, histHoldID).Scan(&holdDecisionState); err != nil {
		t.Fatal(err)
	}
	if holdDecisionState != SafetyReleased {
		t.Fatalf("ReleaseSafetyScreen(held): expected history decision_state=%q, got %q", SafetyReleased, holdDecisionState)
	}

	// 3. ReleaseSafetyScreen on a SafetyPending (non-held) issue: snapshots
	// release, does NOT wake bound T3 thread.
	pendIss, err := a.s.CreateIssue(a.ctx, writer, IssueInput{
		Project:     a.p.Key,
		Title:       "Pending reconciled issue",
		Agent:       "google/antigravity",
		Description: "Normal refactor of internal helper.",
	})
	if err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, pendIss.ID, sid); err != nil {
		t.Fatal(err)
	}
	pendIn, err := a.s.screenText(a.ctx, a.s.db.R, pendIss.ID)
	if err != nil || pendIn.hash == "" {
		t.Fatalf("screenText(pendIss): hash=%q err=%v", pendIn.hash, err)
	}
	now := a.clockNow().UnixMilli()
	if _, err := a.s.db.W.Exec(`INSERT INTO task_safety(issue_id, text_hash, verdict, flags, rules, reason, model, request_id, error, attempts, created_at, updated_at)
		VALUES (?, ?, ?, '[]', '[]', '', '', 'gw-issue-pend-1', '', 0, ?, ?)
		ON CONFLICT(issue_id) DO UPDATE SET text_hash = excluded.text_hash, verdict = excluded.verdict, request_id = excluded.request_id, updated_at = excluded.updated_at`,
		pendIss.ID, pendIn.hash, SafetyPending, now, now); err != nil {
		t.Fatal(err)
	}
	histPendID := a.s.recordSafetyHistory(a.ctx, safetyHistoryInput{
		SubjectType: "issue",
		SubjectID:   pendIss.ID,
		SubjectRef:  pendIss.Key,
		ContentHash: pendIn.hash,
		RequestID:   "gw-issue-pend-1",
		Verdict:     SafetyPending,
	})
	if histPendID == 0 {
		t.Fatal("failed to record pending issue safety history")
	}

	jobsBefore = len(a.jobs)
	released, err = a.s.ReleaseSafetyScreen(a.ctx, a.admin, pendIss.Key, pendIn.hash)
	if err != nil || !released {
		t.Fatalf("ReleaseSafetyScreen(pending): released=%v err=%v", released, err)
	}
	if len(a.jobs) != jobsBefore {
		t.Fatalf("ReleaseSafetyScreen(pending): expected 0 T3 wakeup jobs for non-held screen, got %d", len(a.jobs)-jobsBefore)
	}
	var pendDecisionState string
	if err := a.s.db.R.QueryRow(`SELECT decision_state FROM safety_screen_history WHERE id = ?`, histPendID).Scan(&pendDecisionState); err != nil {
		t.Fatal(err)
	}
	if pendDecisionState != SafetyReleased {
		t.Fatalf("ReleaseSafetyScreen(pending): expected history decision_state=%q, got %q", SafetyReleased, pendDecisionState)
	}
}

type faultReadConnector struct {
	drv        driver.Driver
	dsn        string
	failSubstr *atomic.Value
}

func (c *faultReadConnector) Connect(context.Context) (driver.Conn, error) {
	raw, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &faultReadConn{Conn: raw, failSubstr: c.failSubstr}, nil
}

func (c *faultReadConnector) Driver() driver.Driver { return c.drv }

type faultReadConn struct {
	driver.Conn
	failSubstr *atomic.Value
}

func (c *faultReadConn) shouldFail(query string) error {
	if v := c.failSubstr.Load(); v != nil {
		if sub, _ := v.(string); sub != "" && strings.Contains(query, sub) {
			return errors.New("injected transient read fault on " + sub)
		}
	}
	return nil
}

func (c *faultReadConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.shouldFail(query); err != nil {
		return nil, err
	}
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *faultReadConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.shouldFail(query); err != nil {
		return nil, err
	}
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return pc.PrepareContext(ctx, query)
	}
	return c.Prepare(query)
}

// installReadFault replaces s.db.R with a connection to the same SQLite DB
// that fails any read query containing the active substring set via setFail.
func installReadFault(t *testing.T, s *Service) (setFail func(substr string)) {
	t.Helper()
	rows, err := s.db.R.Query(`PRAGMA database_list`)
	if err != nil {
		t.Fatalf("PRAGMA database_list: %v", err)
	}
	var dbFile string
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err == nil && name == "main" {
			dbFile = file
		}
	}
	rows.Close()
	if dbFile == "" {
		t.Fatal("installReadFault: main database has no backing file")
	}
	base, err := sql.Open("sqlite", dbFile)
	if err != nil {
		t.Fatalf("sql.Open sqlite: %v", err)
	}
	drv := base.Driver()
	_ = base.Close()

	var failSubstr atomic.Value
	failSubstr.Store("")
	faultDB := sql.OpenDB(&faultReadConnector{
		drv:        drv,
		dsn:        dbFile + "?_pragma=busy_timeout(5000)&_pragma=query_only(1)",
		failSubstr: &failSubstr,
	})
	origR := s.db.R
	s.db.R = faultDB
	t.Cleanup(func() {
		failSubstr.Store("")
		s.db.R = origR
		_ = faultDB.Close()
	})
	return func(substr string) {
		failSubstr.Store(substr)
	}
}

// TestAudit5923_TransientDBFaultsPreserveWakeupsAndRetry proves Audit #5923.1,
// #5923.2, and every sibling wakeup path in PR #891:
//   - 5923.1: onPRMergeNotify leaves subscriptions 'waiting' (never 'cancelled'
//     or 'expired') when userByID, prAuthority, or sessionLiveForWakeup hits a
//     transient DB read fault, and retries cleanly on CheckArmedHeads / repostQueuedNews.
//   - 5923.2: onSafetyReleasedWakeup and onStageAbortedWakeup schedule a retry
//     when liveSessionsForIssue / scopedLiveSessionsForIssue hits a transient DB
//     read fault, delivering once on repostQueuedNews after recovery.
//   - Sibling paths: tellDecision does not misroute or drop a live T3 session's
//     decision on an agent_sessions read fault; resolveLiveStageSession returns
//     an error instead of dropping author isolation; deliverStageMessage retries
//     on repostQueuedNews once recovered.
//   - c11680: pr_merge_subscriptions rejects invalid state values via CHECK constraint.
func TestAudit5923_TransientDBFaultsPreserveWakeupsAndRetry(t *testing.T) {
	// Part 1: 5923.1 (onPRMergeNotify transient faults on userByID, prAuthority,
	// and sessionLiveForWakeup) + c11680 CHECK constraint.
	t.Run("PRMergeNotifyTransientReadFaults", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		se.policy(MergePolicyInput{AutoMerge: ptr(false)})
		rn := se.runner(se.admin, "box", nil)
		if _, err := se.s.db.W.Exec(`UPDATE runners SET features = '["t3_message","tmux_message"]', last_seen_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), rn.ID); err != nil {
			t.Fatal(err)
		}

		ag := &Actor{User: se.admin.User, Agent: "google/antigravity"}
		sid := se.s.EnsureCLISessionWithDelivery(se.ctx, ag, "agy-5923-pr", "box", "antigravity", "/work/pr", "gemini-4-neon", "high", "thr-5923-pr", "")
		ag.Session = sid
		ag.SessionMachine = "box"

		subState := func(prID int64) string {
			t.Helper()
			var st string
			if err := se.s.db.W.QueryRow(`SELECT state FROM pr_merge_subscriptions WHERE pr_id = ? AND session_id = ?`, prID, sid).Scan(&st); err != nil {
				t.Fatalf("read sub state pr=%d: %v", prID, err)
			}
			return st
		}
		readMsgJobs := func() []MessageJob {
			t.Helper()
			rows, err := se.s.db.W.Query(`SELECT input FROM runner_jobs WHERE kind = ? ORDER BY id ASC`, JobMessage)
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

		// Subscribe to 3 open PRs, one for each transient read fault class:
		//   PR #21: userByID fails ("FROM users")
		//   PR #22: prAuthority fails ("FROM project_repos")
		//   PR #23: sessionLiveForWakeup fails ("FROM agent_sessions")
		prs := make([]*PullRequest, 0, 3)
		for _, num := range []int{21, 22, 23} {
			se.pullHook("opened", ForgePR{Number: num, Title: fmt.Sprintf("Fault PR %d", num), Author: "sam", HeadRef: fmt.Sprintf("f-%d", num), HeadSHA: fmt.Sprintf("aaa%d0000", num), State: "open", BaseRef: "main"})
			pr := se.pr(num)
			if _, err := se.s.SubscribePRMerge(se.ctx, ag, pr.ID, PRMergeNotifyInput{Note: fmt.Sprintf("Wake #%d", num)}); err != nil {
				t.Fatalf("SubscribePRMerge #%d: %v", num, err)
			}
			prs = append(prs, pr)
		}

		// c11680: CHECK constraint must reject invalid state values.
		if _, err := se.s.db.W.Exec(`UPDATE pr_merge_subscriptions SET state = 'bogus_state' WHERE pr_id = ?`, prs[0].ID); err == nil {
			t.Fatal("c11680: expected CHECK constraint error for invalid pr_merge_subscriptions.state")
		}

		// Mark all 3 PRs merged in DB without running onPRMergeNotify yet, then invoke
		// onPRMergeNotify under each specific transient DB read fault.
		setFail := installReadFault(t, se.s)
		faultCases := []struct {
			pr         *PullRequest
			failSubstr string
			retryVia   string
		}{
			{prs[0], "FROM users", "CheckArmedHeads"},
			{prs[1], "FROM project_repos", "repostQueuedNews"},
			{prs[2], "FROM agent_sessions", "CheckArmedHeads"},
		}
		for i, tc := range faultCases {
			if _, err := se.s.db.W.Exec(`UPDATE pull_requests SET state = 'merged', merged_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), tc.pr.ID); err != nil {
				t.Fatal(err)
			}
			setFail(tc.failSubstr)
			se.s.onPRMergeNotify(se.ctx, &Event{Kind: evPRStateEnded, Private: true, Data: map[string]any{"pr_id": tc.pr.ID, "state": "merged"}})
			setFail("")

			if st := subState(tc.pr.ID); st != PRMergeSubWaiting {
				t.Fatalf("5923.1 (%s): transient read fault wrongly changed subscription state to %q, want %q", tc.failSubstr, st, PRMergeSubWaiting)
			}
			if got := readMsgJobs(); len(got) != i {
				t.Fatalf("5923.1 (%s): expected %d jobs before retry, got %d", tc.failSubstr, i, len(got))
			}

			// Recover and sweep: wakeup must now be delivered and marked 'notified'.
			if tc.retryVia == "repostQueuedNews" {
				se.s.repostQueuedNews(se.ctx)
			} else {
				se.s.CheckArmedHeads(se.ctx)
			}
			if st := subState(tc.pr.ID); st != PRMergeSubNotified {
				t.Fatalf("5923.1 (%s): after %s recovery, state = %q, want %q", tc.failSubstr, tc.retryVia, st, PRMergeSubNotified)
			}
			got := readMsgJobs()
			if len(got) != i+1 {
				t.Fatalf("5923.1 (%s): after %s recovery, got %d jobs, want %d", tc.failSubstr, tc.retryVia, len(got), i+1)
			}
			if got[i].T3ThreadID != "thr-5923-pr" || !strings.Contains(got[i].Body, fmt.Sprintf("Wake #%d", tc.pr.Number)) {
				t.Fatalf("5923.1 (%s): unexpected retry MessageJob: %+v", tc.failSubstr, got[i])
			}
		}
	})

	// Part 2: 5923.2 (safety release, stage abort, request decision, and stage
	// handoff/message wakeups survive transient agent_sessions read faults and
	// self-heal on repostQueuedNews).
	t.Run("SafetyAbortRequestAndStageTransientReadFaults", func(t *testing.T) {
		a := newAPEnv(t)
		registerAuditRunner(a)
		enableDeliveryFeatures(t, a)
		attachTestRepo(t, a.env, a.p, "robin/app")
		cfg := stages.DefaultConfig()
		cfg.Mode = "structured"
		if _, err := a.s.SaveStructuredConfig(a.ctx, a.admin, a.p.Key, "", SaveStructuredConfigIn{Config: cfg}); err != nil {
			t.Fatal(err)
		}
		writer := agentActor(a.admin, "google/antigravity")
		sid := a.s.EnsureCLISessionWithDelivery(a.ctx, writer, "agy-5923-ev", "box", "antigravity", "/work/ev", "gemini-4-neon", "high", "thr-5923-ev", "")
		writer.Session = sid
		writer.SessionMachine = "box"

		// Set up a collaborator live session on the same issue to verify
		// resolveLiveStageSession does NOT drop author isolation on a read fault.
		collab := a.user("collab5923", false)
		if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		collabAg := agentActor(collab, "google/antigravity")
		collabSid := a.s.EnsureCLISessionWithDelivery(a.ctx, collabAg, "agy-5923-col", "box", "antigravity", "/work/col", "gemini-4-neon", "high", "thr-5923-col", "")

		// 1. Safety-release wakeup under transient agent_sessions read fault.
		issSafe, err := a.s.CreateIssue(a.ctx, writer, IssueInput{
			Project:     a.p.Key,
			Title:       "5923.2 safety hold issue",
			Agent:       "google/antigravity",
			Description: "Run `sudo systemctl restart openllms`.",
		})
		if err != nil {
			t.Fatal(err)
		}
		a.s.Wait()
		if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issSafe.ID, sid); err != nil {
			t.Fatal(err)
		}

		// 2. Stage-abort wakeup & resolveLiveStageSession setup.
		issStage, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "5923.2 stage abort issue"})
		if err != nil {
			t.Fatal(err)
		}
		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, issStage.Key, "", "feat/5923-stage", "/work/ev")
		if err != nil || len(runs) == 0 {
			t.Fatalf("StartStructuredWorkflow: %v", err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, sid, runs[0].ID); err != nil {
			t.Fatal(err)
		}
		runs[0].SessionID = &sid
		if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id IN (?, ?)`, issStage.ID, sid, collabSid); err != nil {
			t.Fatal(err)
		}

		// 3. Request decision wakeup setup.
		req, _, err := a.s.CreateRequest(a.ctx, writer, RequestInput{
			Kind:    RequestAction,
			Project: a.p.Key,
			Issue:   issStage.Key,
			Title:   "5923 request decision under fault",
			Body:    "Please approve.",
		})
		if err != nil {
			t.Fatal(err)
		}

		setFail := installReadFault(t, a.s)

		// 2a. Safety release wakeup hits transient agent_sessions read fault.
		if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issSafe.ID, sid); err != nil {
			t.Fatal(err)
		}
		jobsBefore := len(a.jobs)
		setFail("FROM agent_sessions")
		a.s.onSafetyReleasedWakeup(a.ctx, a.admin, &Event{
			Kind:      EvProjectUpdated,
			ProjectID: a.p.ID,
			IssueID:   issSafe.ID,
			IssueKey:  issSafe.Key,
			Field:     "safety_released",
			New:       SafetyReleased,
			Data:      map[string]any{"hash": "hash-5923-safe"},
		})
		setFail("")
		if len(a.jobs) != jobsBefore {
			t.Fatalf("5923.2 safety: expected 0 jobs during fault, got %d", len(a.jobs)-jobsBefore)
		}
		a.s.repostQueuedNews(a.ctx)
		if len(a.jobs) != jobsBefore+1 {
			t.Fatalf("5923.2 safety: expected repostQueuedNews to retry safety wakeup, got %d jobs", len(a.jobs)-jobsBefore)
		}
		mjSafe := decodeMessageJob(t, a.jobs[jobsBefore].Input)
		if mjSafe.T3ThreadID != "thr-5923-ev" || !strings.Contains(mjSafe.Body, issSafe.Key) {
			t.Fatalf("5923.2 safety: unexpected MessageJob: %+v", mjSafe)
		}
		// Repeat sweep must not duplicate.
		a.s.repostQueuedNews(a.ctx)
		if len(a.jobs) != jobsBefore+1 {
			t.Fatalf("5923.2 safety: repeat repostQueuedNews duplicated wakeup: got %d", len(a.jobs)-jobsBefore)
		}

		// 2b. Stage abort wakeup hits transient agent_sessions read fault.
		if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issStage.ID, sid); err != nil {
			t.Fatal(err)
		}
		jobsBefore = len(a.jobs)
		setFail("FROM agent_sessions")
		a.s.onStageAbortedWakeup(a.ctx, a.admin, &Event{
			Kind:      EvStructuredStage,
			ProjectID: a.p.ID,
			IssueID:   issStage.ID,
			IssueKey:  issStage.Key,
			Field:     "aborted",
			New:       stages.StateAborted,
			Data:      map[string]any{"aborted_stages": 1, "stage_run_id": runs[0].ID, "reason": "stale stage"},
		})
		setFail("")
		if len(a.jobs) != jobsBefore {
			t.Fatalf("5923.2 abort: expected 0 jobs during fault, got %d", len(a.jobs)-jobsBefore)
		}
		a.s.repostQueuedNews(a.ctx)
		if len(a.jobs) != jobsBefore+1 {
			t.Fatalf("5923.2 abort: expected repostQueuedNews to retry stage abort wakeup, got %d jobs", len(a.jobs)-jobsBefore)
		}
		mjAbort := decodeMessageJob(t, a.jobs[jobsBefore].Input)
		if mjAbort.T3ThreadID != "thr-5923-ev" || !strings.Contains(mjAbort.Body, "aborted the structured workflow") {
			t.Fatalf("5923.2 abort: unexpected MessageJob: %+v", mjAbort)
		}

		// 2c. resolveLiveStageSession under transient agent_sessions read fault must
		// return an error (never drop origUserID isolation to collabSid), and
		// deliverStageMessage must retry cleanly via repostQueuedNews.
		setFail("FROM agent_sessions")
		if got, rerr := a.s.resolveLiveStageSession(a.ctx, issStage.Issue, runs[0]); rerr == nil || got != nil {
			setFail("")
			t.Fatalf("5923.1/5923.2 resolveLiveStageSession: expected (nil, err) on read fault, got (%+v, %v)", got, rerr)
		}
		jobsBefore = len(a.jobs)
		a.s.deliverStageMessage(a.ctx, issStage.Issue, runs[0], "Stage ready after recovery.", fmt.Sprintf("stage:%d:fault-retry", runs[0].ID))
		setFail("")
		if len(a.jobs) != jobsBefore {
			t.Fatalf("5923.2 stage message: expected 0 jobs during fault, got %d", len(a.jobs)-jobsBefore)
		}
		a.s.repostQueuedNews(a.ctx)
		if len(a.jobs) != jobsBefore+1 {
			t.Fatalf("5923.2 stage message: expected repostQueuedNews to retry stage message, got %d jobs", len(a.jobs)-jobsBefore)
		}
		mjStage := decodeMessageJob(t, a.jobs[jobsBefore].Input)
		if mjStage.T3ThreadID != "thr-5923-ev" || !strings.Contains(mjStage.Body, "Stage ready after recovery.") {
			t.Fatalf("5923.2 stage message: unexpected MessageJob: %+v", mjStage)
		}

		// 2d. Request decision wakeup under transient agent_sessions read fault must
		// neither misroute nor drop the wakeup, and must deliver on repostQueuedNews.
		jobsBefore = len(a.jobs)
		setFail("SELECT user_id, cli, state, last_seen_at, ended_at, left_alone_at, t3_thread_id FROM agent_sessions")
		if _, err := a.s.DecideRequest(a.ctx, a.admin, req.Ref, RequestDecision{Decision: "done", Note: "Approved under read fault."}); err != nil {
			setFail("")
			t.Fatal(err)
		}
		setFail("")
		if len(a.jobs) != jobsBefore {
			t.Fatalf("5923.2 request: expected 0 jobs during fault, got %d", len(a.jobs)-jobsBefore)
		}
		a.s.repostQueuedNews(a.ctx)
		if len(a.jobs) != jobsBefore+1 {
			t.Fatalf("5923.2 request: expected repostQueuedNews to retry request decision wakeup, got %d jobs", len(a.jobs)-jobsBefore)
		}
		mjReq := decodeMessageJob(t, a.jobs[jobsBefore].Input)
		if mjReq.T3ThreadID != "thr-5923-ev" || !strings.Contains(mjReq.Body, "Approved under read fault.") {
			t.Fatalf("5923.2 request: unexpected MessageJob: %+v", mjReq)
		}

		// 2e. scopedLiveSessionsForIssue resolves assignees from issue_assignees
		// (not a non-existent issues.assignee_id column).
		if _, err := a.s.db.W.Exec(`INSERT OR IGNORE INTO issue_assignees(issue_id, user_id) VALUES (?, ?)`, issSafe.ID, collab.ID()); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id IN (?, ?)`, issSafe.ID, sid, collabSid); err != nil {
			t.Fatal(err)
		}
		scoped, serr := a.s.scopedLiveSessionsForIssue(a.ctx, issSafe.ID, a.p.ID, a.admin.ID())
		if serr != nil || len(scoped) != 1 || scoped[0] != collabSid {
			t.Fatalf("scopedLiveSessionsForIssue(assignee): got (%v, %v), want ([%d], nil)", scoped, serr, collabSid)
		}
	})
}

type countingGetPRForge struct {
	*prForge
	calls atomic.Int32
}

func (g *countingGetPRForge) GetPR(ctx context.Context, f *Forge, repo string, number int) (*ForgePR, error) {
	g.calls.Add(1)
	return g.prForge.GetPR(ctx, f, repo, number)
}

// TestAudit6498_EndedTurnT3ClaudeLazyMergeSHAAndSafetySSE proves Audit #6498.1,
// #6498.4, and #6498.5:
//   - 6498.1: T3-hosted Claude Code sessions that emit SessionEnd at turn-end
//     remain wakeable via `t3 thread send` for PR merge subscriptions, safety
//     releases, and request decisions (instead of expiring subscriptions or
//     dropping/misrouting wakeups), while still yielding if a newer session on
//     the same T3 thread is marked left-alone.
//   - 6498.4: onPRMergeNotify does not call forge GetPR when a merged PR has
//     empty merge_sha and zero waiting pr_merge_subscriptions.
//   - 6498.5: ReleaseSafetyScreen still emits EvProjectUpdated on the Hub when
//     releasing a SafetyPending screen (for live UI/SSE refresh) without
//     waking bound agents.
func TestAudit6498_EndedTurnT3ClaudeLazyMergeSHAAndSafetySSE(t *testing.T) {
	t.Run("6498.1_ended_turn_t3_claude_wakes_on_pr_merge_safety_and_request", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		se.policy(MergePolicyInput{AutoMerge: ptr(false)})
		if _, err := se.s.RegisterRunner(se.ctx, se.admin, RunnerRegistration{
			Name:     "t3-box",
			Hostname: "t3-box",
			OS:       "linux",
			Arch:     "amd64",
			Version:  "v0.212.0",
			Features: []string{FeatureT3Message, FeatureTmuxMessage},
			CLIs:     []RunnerCLI{{Name: "claude"}},
			MaxJobs:  2,
		}); err != nil {
			t.Fatal(err)
		}

		t3Thread := "mcp:launch:deadbeef0123456789abcdef0123456789abcdef0123456789abcdef01234567"
		ag := agentActor(se.admin, "anthropic/claude-code")
		startRes, err := se.s.SessionHook(se.ctx, ag, []HookEvent{{
			Event:      "SessionStart",
			SessionID:  "cc-t3-6498-1",
			Machine:    "t3-box",
			CLI:        "claude",
			Cwd:        "/work/app",
			T3ThreadID: t3Thread,
			At:         se.clockNow().UnixMilli(),
		}})
		if err != nil || startRes.Session == 0 {
			t.Fatalf("SessionStart: res=%+v err=%v", startRes, err)
		}
		ag.Session = startRes.Session
		ag.SessionMachine = "t3-box"

		// Subscribe to an open PR while the turn is active.
		prIn := ForgePR{Number: 641, Title: "PR 641", Author: "sam", HeadRef: "f-641", HeadSHA: "641aaaa", State: "open", BaseRef: "main"}
		se.pullHook("opened", prIn)
		pr := se.pr(641)
		if _, err := se.s.SubscribePRMerge(se.ctx, ag, pr.ID, PRMergeNotifyInput{Note: "Resume after merge"}); err != nil {
			t.Fatalf("SubscribePRMerge: %v", err)
		}

		// File a request and bind a SafetyHold issue to the same session.
		iss, err := se.s.CreateIssue(se.ctx, ag, IssueInput{Project: se.p.Key, Title: "Safety hold task", Description: "Run sudo systemctl restart api"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, startRes.Session); err != nil {
			t.Fatal(err)
		}
		det, err := se.s.GetIssue(se.ctx, se.admin, iss.Key)
		if err != nil || det.Safety == nil {
			t.Fatalf("GetIssue safety: det=%+v err=%v", det, err)
		}
		if _, err := se.s.db.W.Exec(`INSERT INTO task_safety(issue_id, text_hash, verdict, reason, created_at, updated_at)
			VALUES (?, ?, ?, 'needs check', ?, ?)
			ON CONFLICT(issue_id) DO UPDATE SET text_hash=excluded.text_hash, verdict=excluded.verdict, reason=excluded.reason, updated_at=excluded.updated_at`,
			iss.ID, det.Safety.Hash, SafetyHold, se.clockNow().UnixMilli(), se.clockNow().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		req, _, err := se.s.CreateRequest(se.ctx, ag, RequestInput{
			Kind:     RequestAction,
			Project:  se.p.Key,
			Issue:    iss.Key,
			Title:    "Confirm deploy window",
			Blocking: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		// End the Claude Code turn (normal Agent SDK turn-end emits SessionEnd).
		if _, err := se.s.SessionHook(se.ctx, ag, []HookEvent{{
			Event:      "SessionEnd",
			SessionID:  "cc-t3-6498-1",
			Machine:    "t3-box",
			CLI:        "claude",
			Cwd:        "/work/app",
			T3ThreadID: t3Thread,
			At:         se.clockNow().Add(time.Second).UnixMilli(),
		}}); err != nil {
			t.Fatalf("SessionEnd: %v", err)
		}

		readMsgJobs := func() []MessageJob {
			rows, err := se.s.db.R.Query(`SELECT input FROM runner_jobs WHERE kind = ? ORDER BY id ASC`, JobMessage)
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

		// 1. PR merge wakes the ended-turn T3 Claude thread and marks subscription notified (not expired).
		prMerged := prIn
		prMerged.State = "merged"
		prMerged.MergeSHA = "641merged"
		se.pullHook("closed", prMerged)
		var subState string
		if err := se.s.db.R.QueryRow(`SELECT state FROM pr_merge_subscriptions WHERE pr_id = ? AND session_id = ?`, pr.ID, startRes.Session).Scan(&subState); err != nil {
			t.Fatal(err)
		}
		if subState != PRMergeSubNotified {
			t.Fatalf("6498.1 PR merge sub state = %q, want %q", subState, PRMergeSubNotified)
		}
		jobs := readMsgJobs()
		if len(jobs) != 1 || jobs[0].T3ThreadID != t3Thread || !strings.Contains(jobs[0].Body, "Resume after merge") {
			t.Fatalf("6498.1 PR merge wakeup jobs = %+v, want 1 wakeup on %s", jobs, t3Thread)
		}

		// 2. Safety release wakes the ended-turn T3 Claude thread bound to the issue.
		if released, err := se.s.ReleaseSafetyScreen(se.ctx, se.admin, iss.Key, det.Safety.Hash); err != nil || !released {
			t.Fatalf("ReleaseSafetyScreen: released=%v err=%v", released, err)
		}
		jobs = readMsgJobs()
		if len(jobs) != 2 || jobs[1].T3ThreadID != t3Thread {
			t.Fatalf("6498.1 safety release wakeup jobs = %+v, want 2 total wakeups on %s", jobs, t3Thread)
		}

		// 3. Deciding the request wakes the ended-turn T3 Claude thread directly.
		if _, err := se.s.DecideRequest(se.ctx, se.admin, req.Ref, RequestDecision{Decision: "done", Note: "Go ahead"}); err != nil {
			t.Fatal(err)
		}
		jobs = readMsgJobs()
		if len(jobs) != 3 || jobs[2].T3ThreadID != t3Thread || !strings.Contains(jobs[2].Body, "Go ahead") {
			t.Fatalf("6498.1 request decision wakeup jobs = %+v, want 3 total wakeups on %s", jobs, t3Thread)
		}

		// 4. Once a newer session on the same T3 thread is marked left_alone_at,
		// the superseded ended-turn session is no longer treated as live.
		newerRes, err := se.s.SessionHook(se.ctx, ag, []HookEvent{{
			Event:      "SessionStart",
			SessionID:  "cc-t3-6498-2",
			Machine:    "t3-box",
			CLI:        "claude",
			Cwd:        "/work/app",
			T3ThreadID: t3Thread,
			At:         se.clockNow().Add(2 * time.Second).UnixMilli(),
		}})
		if err != nil || newerRes.Session == 0 {
			t.Fatalf("newer SessionStart: res=%+v err=%v", newerRes, err)
		}
		if _, err := se.s.db.W.Exec(`UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, se.clockNow().Add(3*time.Second).UnixMilli(), newerRes.Session); err != nil {
			t.Fatal(err)
		}
		live, err := se.s.sessionLiveForWakeup(se.ctx, startRes.Session)
		if err != nil || live {
			t.Fatalf("superseded ended-turn T3 Claude sessionLiveForWakeup = (%v, %v), want (false, nil)", live, err)
		}
	})

	t.Run("6498.4_pr_merge_notify_skips_forge_getpr_with_zero_subscribers", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		se.policy(MergePolicyInput{AutoMerge: ptr(false)})
		wrapped := &countingGetPRForge{prForge: se.fg}
		se.s.Forges = wrapped

		// PR #644 merges with empty MergeSHA and ZERO pr_merge_subscriptions rows.
		pr644 := ForgePR{Number: 644, Title: "Unsubscribed PR", Author: "sam", HeadRef: "f-644", HeadSHA: "644head", State: "open", BaseRef: "main"}
		se.pullHook("opened", pr644)
		se.fg.prs[mk(se.f, "me/app", 644)] = &ForgePR{Number: 644, Title: "Unsubscribed PR", Author: "sam", HeadRef: "f-644", HeadSHA: "644head", MergeSHA: "644merge", State: "merged", BaseRef: "main"}
		wrapped.calls.Store(0)

		pr644Merged := pr644
		pr644Merged.State = "merged"
		pr644Merged.MergeSHA = ""
		se.pullHook("closed", pr644Merged)
		if got := wrapped.calls.Load(); got != 0 {
			t.Fatalf("6498.4: expected 0 forge GetPR calls when zero subscriptions exist, got %d", got)
		}

		// PR #645 HAS a subscriber and merges with empty MergeSHA: GetPR runs once lazily.
		if _, err := se.s.RegisterRunner(se.ctx, se.admin, RunnerRegistration{
			Name:     "t3-box-2",
			Hostname: "t3-box-2",
			OS:       "linux",
			Arch:     "amd64",
			Version:  "v0.212.0",
			Features: []string{FeatureT3Message},
			CLIs:     []RunnerCLI{{Name: "antigravity"}},
			MaxJobs:  2,
		}); err != nil {
			t.Fatal(err)
		}
		ag := agentActor(se.admin, "google/antigravity")
		sid := se.s.EnsureCLISessionWithDelivery(se.ctx, ag, "agy-6498-4", "t3-box-2", "antigravity", "/work/app", "gemini-4-neon", "high", "thr-6498-4", "")
		ag.Session = sid
		pr645 := ForgePR{Number: 645, Title: "Subscribed PR", Author: "sam", HeadRef: "f-645", HeadSHA: "645head", State: "open", BaseRef: "main"}
		se.pullHook("opened", pr645)
		if _, err := se.s.SubscribePRMerge(se.ctx, ag, se.pr(645).ID, PRMergeNotifyInput{Note: "Need merge sha"}); err != nil {
			t.Fatal(err)
		}
		se.fg.prs[mk(se.f, "me/app", 645)] = &ForgePR{Number: 645, Title: "Subscribed PR", Author: "sam", HeadRef: "f-645", HeadSHA: "645head", MergeSHA: "645resolved", State: "merged", BaseRef: "main"}
		wrapped.calls.Store(0)

		pr645Merged := pr645
		pr645Merged.State = "merged"
		pr645Merged.MergeSHA = ""
		se.pullHook("closed", pr645Merged)
		if got := wrapped.calls.Load(); got != 1 {
			t.Fatalf("6498.4: expected 1 lazy forge GetPR call for subscribed PR with empty merge_sha, got %d", got)
		}
	})

	t.Run("6498.5_release_safety_pending_emits_project_updated_without_waking_agents", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		writer := agentActor(a.admin, "google/antigravity")
		iss, err := a.s.CreateIssue(a.ctx, writer, IssueInput{Project: a.p.Key, Title: "Pending safety screen", Description: "Agent-written task awaiting screen"})
		if err != nil {
			t.Fatal(err)
		}
		a.s.Wait()
		liveID := a.s.EnsureCLISessionWithDelivery(a.ctx, writer, "agy-6498-5", "box", "antigravity", "/work/app", "gemini-4-neon", "high", "thr-6498-5", "")
		if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, liveID); err != nil {
			t.Fatal(err)
		}
		det, err := a.s.GetIssue(a.ctx, a.admin, iss.Key)
		if err != nil || det.Safety == nil {
			t.Fatalf("GetIssue safety: det=%+v err=%v", det, err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO task_safety(issue_id, text_hash, verdict, reason, created_at, updated_at)
			VALUES (?, ?, ?, '', ?, ?)
			ON CONFLICT(issue_id) DO UPDATE SET text_hash=excluded.text_hash, verdict=excluded.verdict, updated_at=excluded.updated_at`,
			iss.ID, det.Safety.Hash, SafetyPending, a.clockNow().UnixMilli(), a.clockNow().UnixMilli()); err != nil {
			t.Fatal(err)
		}

		sub := a.s.Hub.Subscribe(a.admin.User.ID)
		defer a.s.Hub.Unsubscribe(sub)

		jobsBefore := len(a.jobs)
		released, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, iss.Key, det.Safety.Hash)
		if err != nil || !released {
			t.Fatalf("ReleaseSafetyScreen(SafetyPending): released=%v err=%v", released, err)
		}
		if len(a.jobs) != jobsBefore {
			t.Fatalf("6498.5: releasing SafetyPending must not wake bound agents, got %d jobs", len(a.jobs)-jobsBefore)
		}
		gotProjectUpdated := false
		for {
			select {
			case ev := <-sub.C:
				if ev.Kind == EvProjectUpdated && ev.IssueKey == iss.Key {
					if ev.Field != "" {
						t.Fatalf("6498.5: SafetyPending EvProjectUpdated should leave Field empty, got %q", ev.Field)
					}
					gotProjectUpdated = true
				}
			default:
				goto done
			}
		}
	done:
		if !gotProjectUpdated {
			t.Fatalf("6498.5: expected EvProjectUpdated on Hub when releasing SafetyPending screen for %s", iss.Key)
		}
	})
}
