package core

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestT3AndTmuxDeliveryCapture(t *testing.T) {
	a := newAPEnv(t)

	// 1. Hook payload captures valid t3_thread_id (mutually exclusive with tmux_pane).
	res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{{
		Event:      "SessionStart",
		SessionID:  "agy-hook-1",
		Machine:    "box",
		CLI:        "antigravity",
		Cwd:        "/work/app",
		T3ThreadID: "thread:delegated-task:abc%3A123",
		TmuxPane:   "%12",
		At:         a.clockNow().UnixMilli(),
	}})
	if err != nil || res.Session == 0 {
		t.Fatalf("SessionHook: session=%d err=%v", res.Session, err)
	}
	sess, err := a.s.sessionByID(a.ctx, a.s.db.R, a.admin, res.Session)
	if err != nil {
		t.Fatal(err)
	}
	if sess.T3ThreadID != "thread:delegated-task:abc%3A123" || sess.TmuxPane != "" {
		t.Fatalf("hook captured t3=%q pane=%q, want thread:delegated-task:abc%%3A123 and ''", sess.T3ThreadID, sess.TmuxPane)
	}

	// Non-SessionStart hook values (invalid or conflicting) must not overwrite an already-bound target.
	if _, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{{
		Event:      "UserPromptSubmit",
		SessionID:  "agy-hook-1",
		Machine:    "box",
		CLI:        "antigravity",
		Prompt:     "hi",
		T3ThreadID: "other-thread-should-not-overwrite",
		TmuxPane:   "%99",
		At:         a.clockNow().Add(time.Second).UnixMilli(),
	}}); err != nil {
		t.Fatal(err)
	}
	sess, _ = a.s.sessionByID(a.ctx, a.s.db.R, a.admin, res.Session)
	if sess.T3ThreadID != "thread:delegated-task:abc%3A123" || sess.TmuxPane != "" {
		t.Fatalf("non-SessionStart hook overwrote bound target: t3=%q pane=%q", sess.T3ThreadID, sess.TmuxPane)
	}

	// SessionStart switching to a standalone tmux pane clears stale t3_thread_id.
	if _, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{{
		Event:     "SessionStart",
		SessionID: "agy-hook-1",
		Machine:   "box",
		CLI:       "antigravity",
		Cwd:       "/work/app",
		TmuxPane:  "%15",
		At:        a.clockNow().Add(2 * time.Second).UnixMilli(),
	}}); err != nil {
		t.Fatal(err)
	}
	sess, _ = a.s.sessionByID(a.ctx, a.s.db.R, a.admin, res.Session)
	if sess.T3ThreadID != "" || sess.TmuxPane != "%15" {
		t.Fatalf("SessionStart switch to tmux: t3=%q pane=%q, want '' and %%15", sess.T3ThreadID, sess.TmuxPane)
	}

	// A SessionStart older than the session's last sighting (replayed late
	// from an outbox) says nothing about its host now: the pane stays.
	bare := func(at time.Time) {
		t.Helper()
		if _, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{{
			Event: "SessionStart", SessionID: "agy-hook-1", Machine: "box", CLI: "antigravity", Cwd: "/work/app", At: at.UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
	}
	bare(a.clockNow().Add(time.Second))
	if sess, _ = a.s.sessionByID(a.ctx, a.s.db.R, a.admin, res.Session); sess.TmuxPane != "%15" {
		t.Fatalf("a replayed older SessionStart cleared the pane: t3=%q pane=%q", sess.T3ThreadID, sess.TmuxPane)
	}
	// Resumed outside T3 and tmux: the old host is cleared (c10070).
	bare(a.clockNow().Add(3 * time.Second))
	if sess, _ = a.s.sessionByID(a.ctx, a.s.db.R, a.admin, res.Session); sess.T3ThreadID != "" || sess.TmuxPane != "" {
		t.Fatalf("SessionStart outside T3 and tmux kept the old host: t3=%q pane=%q", sess.T3ThreadID, sess.TmuxPane)
	}

	// 2. EnsureCLISessionWithDelivery captures targets on insert and binds once (never ping-pongs).
	agActor := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	id2 := a.s.EnsureCLISessionWithDelivery(a.ctx, agActor, "agy-hdr-1", "box", "antigravity", "/work/app", "gemini-4-neon", "high", "7b424380-c7b9-4d46-94e6-d3001db8f88b", "")
	if id2 == 0 {
		t.Fatalf("EnsureCLISessionWithDelivery returned 0 (err=%q)", agActor.SessionErr)
	}
	sess2, err := a.s.sessionByID(a.ctx, a.s.db.R, a.admin, id2)
	if err != nil {
		t.Fatal(err)
	}
	if sess2.T3ThreadID != "7b424380-c7b9-4d46-94e6-d3001db8f88b" || sess2.TmuxPane != "" {
		t.Fatalf("header insert: t3=%q pane=%q", sess2.T3ThreadID, sess2.TmuxPane)
	}
	// Conflicting header from a sibling call must not overwrite the bound T3 thread or add a tmux pane.
	a.s.EnsureCLISessionWithDelivery(a.ctx, agActor, "agy-hdr-1", "box", "antigravity", "/work/app", "gemini-4-neon", "high", "conflicting-thread-2", "%7")
	sess2, _ = a.s.sessionByID(a.ctx, a.s.db.R, a.admin, id2)
	if sess2.T3ThreadID != "7b424380-c7b9-4d46-94e6-d3001db8f88b" || sess2.TmuxPane != "" {
		t.Fatalf("conflicting header overwrote bound delivery: t3=%q pane=%q", sess2.T3ThreadID, sess2.TmuxPane)
	}

	// 3. RecordSessionDelivery binds on an existing Claude session (e.g. Claude in T3) and clears tmux_pane.
	a.s.RecordSessionDelivery(a.ctx, a.ag, a.session, a.cli, "box", "claude-t3-thread-9", "%3")
	claudeSess, _ := a.s.sessionByID(a.ctx, a.s.db.R, a.admin, a.session)
	if claudeSess.T3ThreadID != "claude-t3-thread-9" || claudeSess.TmuxPane != "" {
		t.Fatalf("RecordSessionDelivery: t3=%q pane=%q, want claude-t3-thread-9 and ''", claudeSess.T3ThreadID, claudeSess.TmuxPane)
	}

	// 4. ownStartFinished links and backfills t3_thread_id from execAutopilotStartT3
	// by worktree+machine, without attaching to an unrelated session on another machine.
	issue, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "T3 start task"})
	if err != nil {
		t.Fatal(err)
	}
	now := a.clockNow().UnixMilli()
	stepRes, err := a.s.db.W.Exec(`INSERT INTO autopilot_steps(user_id, project_id, session_id, stop_at, state, due_at, next_issue, created_at, updated_at)
		VALUES (?, ?, NULL, ?, ?, ?, ?, ?, ?)`, a.admin.ID(), a.p.ID, now, StepStarting, now, issue.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	stepID, _ := stepRes.LastInsertId()
	// Unrelated session on another machine working on the same issue must NOT be matched.
	// Same worktree path, so only the machine tells them apart (c10110).
	otherSessID := a.s.EnsureCLISessionWithDelivery(a.ctx, agActor, "agy-other-box", "other-box", "antigravity", "/work/wt-t3", "", "", "", "")
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issue.ID, otherSessID); err != nil {
		t.Fatal(err)
	}
	// Session appears in the T3 worktree on the runner's machine without t3_thread_id yet.
	wtSessID := a.s.EnsureCLISessionWithDelivery(a.ctx, agActor, "agy-wt-1", "box", "antigravity", "/work/wt-t3", "", "", "", "")
	if wtSessID == 0 {
		t.Fatal("EnsureCLISessionWithDelivery for wt session failed")
	}
	st, err := scanStep(a.s.db.R.QueryRow(`SELECT `+stepCols+` FROM autopilot_steps WHERE id = ?`, stepID))
	if err != nil {
		t.Fatal(err)
	}
	// Invalid thread id and pane are rejected by both SessionHook and EnsureCLISessionWithDelivery (Audit 4389.17).
	badHookRes, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{{
		Event:      "SessionStart",
		SessionID:  "agy-bad-vals",
		Machine:    "box",
		CLI:        "antigravity",
		Cwd:        "/work/app",
		T3ThreadID: "--evil-flag",
		TmuxPane:   "not-a-pane",
		At:         a.clockNow().UnixMilli(),
	}})
	if err != nil || badHookRes.Session == 0 {
		t.Fatalf("bad-vals SessionHook: session=%d err=%v", badHookRes.Session, err)
	}
	badHookSess, _ := a.s.sessionByID(a.ctx, a.s.db.R, a.admin, badHookRes.Session)
	if badHookSess.T3ThreadID != "" || badHookSess.TmuxPane != "" {
		t.Fatalf("invalid hook values were stored: t3=%q pane=%q", badHookSess.T3ThreadID, badHookSess.TmuxPane)
	}
	badHdrID := a.s.EnsureCLISessionWithDelivery(a.ctx, agActor, "agy-bad-hdr", "box", "antigravity", "/work/app", "", "", "--inject", "bad-pane")
	if badHdrID == 0 {
		t.Fatal("EnsureCLISessionWithDelivery with bad delivery headers should still register session")
	}
	badHdrSess, _ := a.s.sessionByID(a.ctx, a.s.db.R, a.admin, badHdrID)
	if badHdrSess.T3ThreadID != "" || badHdrSess.TmuxPane != "" {
		t.Fatalf("invalid header values were stored: t3=%q pane=%q", badHdrSess.T3ThreadID, badHdrSess.TmuxPane)
	}

	// ownStartFinished with no runner/machine must NOT match by cwd alone (Audit 4389.8).
	nomachSessID := a.s.EnsureCLISessionWithDelivery(a.ctx, agActor, "agy-nomach", "box", "antigravity", "/work/wt-nomach", "", "", "", "")
	stepNoMachRes, err := a.s.db.W.Exec(`INSERT INTO autopilot_steps(user_id, project_id, session_id, stop_at, state, due_at, next_issue, created_at, updated_at)
		VALUES (?, ?, NULL, ?, ?, ?, ?, ?, ?)`, a.admin.ID(), a.p.ID, now, StepStarting, now, issue.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	stepNoMachID, _ := stepNoMachRes.LastInsertId()
	stNoMach, _ := scanStep(a.s.db.R.QueryRow(`SELECT `+stepCols+` FROM autopilot_steps WHERE id = ?`, stepNoMachID))
	a.s.ownStartFinished(a.ctx, stNoMach, &RunnerJob{ID: 0, State: "done"}, AutopilotJobResult{
		Outcome:    "started",
		Via:        "t3",
		T3ThreadID: "thr-nomach-99",
		Worktree:   "/work/wt-nomach",
	}, now+1000)
	nomachSess, _ := a.s.sessionByID(a.ctx, a.s.db.R, a.admin, nomachSessID)
	if nomachSess.T3ThreadID != "" {
		t.Fatalf("ownStartFinished with empty machine bound t3_thread_id = %q by cwd alone", nomachSess.T3ThreadID)
	}
	// A job with no runner whose label happens to read like the machine:
	// a label names a runner group, never a machine (c10079).
	labelRes, err := a.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, title, input, label, timeout, state, created_at)
		VALUES (?, ?, 'start', '{}', 'box', 60, 'done', ?)`, a.admin.ID(), JobAutopilotStart, now)
	if err != nil {
		t.Fatal(err)
	}
	labelJobID, _ := labelRes.LastInsertId()
	a.s.ownStartFinished(a.ctx, stNoMach, &RunnerJob{ID: labelJobID, State: "done"}, AutopilotJobResult{
		Outcome:    "started",
		Via:        "t3",
		T3ThreadID: "thr-label-98",
		Worktree:   "/work/wt-nomach",
	}, now+1000)
	if nomachSess, _ = a.s.sessionByID(a.ctx, a.s.db.R, a.admin, nomachSessID); nomachSess.T3ThreadID != "" {
		t.Fatalf("ownStartFinished took the job's label for a machine and bound t3_thread_id = %q by cwd", nomachSess.T3ThreadID)
	}

	var boxRunnerID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM runners WHERE name = 'box'`).Scan(&boxRunnerID); err != nil {
		t.Fatal(err)
	}
	a.s.ownStartFinished(a.ctx, st, &RunnerJob{ID: 77, State: "done", RunnerID: &boxRunnerID}, AutopilotJobResult{
		Outcome:    "started",
		Via:        "t3",
		T3ThreadID: "thr-autopilot-42",
		Worktree:   "/work/wt-t3",
	}, now+1000)
	wtSess, _ := a.s.sessionByID(a.ctx, a.s.db.R, a.admin, wtSessID)
	if wtSess.T3ThreadID != "thr-autopilot-42" {
		t.Fatalf("ownStartFinished backfilled t3_thread_id = %q, want thr-autopilot-42", wtSess.T3ThreadID)
	}
	otherSess, _ := a.s.sessionByID(a.ctx, a.s.db.R, a.admin, otherSessID)
	if otherSess.T3ThreadID != "" {
		t.Fatalf("ownStartFinished mis-attached t3_thread_id = %q to unrelated session on other-box", otherSess.T3ThreadID)
	}

	// The session the runner names (by its cli id) takes the thread it was
	// just started in, over a stale one and its old tmux pane (c10080).
	staleID := a.s.EnsureCLISessionWithDelivery(a.ctx, agActor, "agy-stale-t3", "box", "antigravity", "/work/wt-stale", "", "", "thr-old-1", "")
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET worktree = 1, issue_id = ?, tmux_pane = '%4' WHERE id = ?`, issue.ID, staleID); err != nil {
		t.Fatal(err)
	}
	stepStaleRes, err := a.s.db.W.Exec(`INSERT INTO autopilot_steps(user_id, project_id, session_id, stop_at, state, due_at, next_issue, created_at, updated_at)
		VALUES (?, ?, NULL, ?, ?, ?, ?, ?, ?)`, a.admin.ID(), a.p.ID, now, StepStarting, now, issue.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	stepStaleID, _ := stepStaleRes.LastInsertId()
	stStale, _ := scanStep(a.s.db.R.QueryRow(`SELECT `+stepCols+` FROM autopilot_steps WHERE id = ?`, stepStaleID))
	a.s.ownStartFinished(a.ctx, stStale, &RunnerJob{ID: 78, State: "done", RunnerID: &boxRunnerID}, AutopilotJobResult{
		Outcome:    "started",
		Via:        "t3",
		NewCLI:     "agy-stale-t3",
		T3ThreadID: "thr-new-2",
		Worktree:   "/work/wt-stale",
	}, now+1000)
	if staleSess, _ := a.s.sessionByID(a.ctx, a.s.db.R, a.admin, staleID); staleSess.T3ThreadID != "thr-new-2" || staleSess.TmuxPane != "" {
		t.Fatalf("ownStartFinished left the old host: t3=%q pane=%q, want thr-new-2 and ''", staleSess.T3ThreadID, staleSess.TmuxPane)
	}
}

func enableDeliveryFeatures(t *testing.T, a *apEnv) {
	t.Helper()
	if _, err := a.s.db.W.Exec(`UPDATE runners SET features = '["autopilot","autopilot_review","t3_message","tmux_message"]' WHERE name = 'box'`); err != nil {
		t.Fatal(err)
	}
}

func TestDeliverCLIReviewPushesToIdleT3SessionWithoutDoubleDelivery(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	enableDeliveryFeatures(t, a)
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity', t3_thread_id = 'thr-idle-1', state = 'idle' WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}
	now := a.clockNow().UnixMilli()
	st, err := scanStep(a.s.db.R.QueryRow(`SELECT `+stepCols+` FROM autopilot_steps WHERE review_id = ?`, round))
	if err != nil {
		t.Fatal(err)
	}
	x, err := a.s.sessionByID(a.ctx, a.s.db.R, a.admin, a.session)
	if err != nil {
		t.Fatal(err)
	}
	rev, err := roundByID(a.ctx, a.s.db.R, round)
	if err != nil {
		t.Fatal(err)
	}

	// Case A: no AwaitShipNews hold -> deliverCLIReview queues review:<round> AND
	// pushes a JobMessage with T3ThreadID immediately, marking the message 'sending'
	// so neither AwaitShipNews nor hooks can double-deliver it.
	jobsBefore := len(a.jobs)
	if err := a.s.deliverCLIReview(a.ctx, st, x, rev, "1 finding: nil deref", now); err != nil {
		t.Fatal(err)
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("expected 1 JobMessage for idle T3 session, got %d (%+v)", len(a.jobs)-jobsBefore, a.jobs[jobsBefore:])
	}
	jobIn := a.jobs[jobsBefore]
	if jobIn.Kind != JobMessage || jobIn.Source != sessionBatchSource {
		t.Fatalf("unexpected job: %+v", jobIn)
	}
	var mj MessageJob
	if err := json.Unmarshal(jobIn.Input, &mj); err != nil {
		t.Fatal(err)
	}
	if mj.T3ThreadID != "thr-idle-1" || mj.CLI != "antigravity" || !strings.Contains(mj.Body, "nil deref") {
		t.Fatalf("MessageJob = %+v, want T3ThreadID=thr-idle-1 CLI=antigravity", mj)
	}
	reviewKey := "review:" + itoa64(round)
	if state, _ := a.messageState(reviewKey); state != MessageSending {
		t.Fatalf("message state while JobMessage in flight = %q, want %q", state, MessageSending)
	}
	// While in flight ('sending'), AwaitShipNews must NOT double-deliver it.
	news, err := a.s.shipNewsNow(a.ctx, a.session, held.ID)
	if err != nil {
		t.Fatal(err)
	}
	if news != nil && news.Outcome == ShipNewsFindings {
		t.Fatalf("AwaitShipNews saw in-flight sending message: %+v", news)
	}
	// Completing the runner job with via:"t3" marks the message delivered via "t3".
	jobID := int64(jobsBefore + 1)
	a.res[jobID] = RunnerJob{ID: jobID, Kind: JobMessage, State: "done", Result: json.RawMessage(`{"delivered":true,"via":"t3"}`)}
	a.s.dispatch(a.ctx, SystemActor(), []*Event{{
		Kind: EvRunnerJobFinished,
		Data: map[string]any{"job": jobID, "kind": JobMessage, "state": "done", "source": jobIn.Source, "source_id": jobIn.SourceID},
	}})
	if state, via := a.messageState(reviewKey); state != MessageDelivered || via != "t3" {
		t.Fatalf("after t3 job done: state=%q via=%q, want delivered/t3", state, via)
	}

	// Case B: when AwaitShipNews IS actively holding the task, deliverCLIReview
	// must keep synchronous AwaitShipNews delivery primary (zero JobMessage enqueued).
	a2, held2, round2 := shipNewsEnv(t)
	enableDeliveryFeatures(t, a2)
	if _, err := a2.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity', t3_thread_id = 'thr-held-2', state = 'working' WHERE id = ?`, a2.session); err != nil {
		t.Fatal(err)
	}
	now2 := a2.clockNow().UnixMilli()
	st2, err := scanStep(a2.s.db.R.QueryRow(`SELECT `+stepCols+` FROM autopilot_steps WHERE review_id = ?`, round2))
	if err != nil {
		t.Fatal(err)
	}
	x2, _ := a2.s.sessionByID(a2.ctx, a2.s.db.R, a2.admin, a2.session)
	rev2, _ := roundByID(a2.ctx, a2.s.db.R, round2)
	endWait := a2.s.openShipWait(a2.session, held2.ID)
	jobsBefore2 := len(a2.jobs)
	if err := a2.s.deliverCLIReview(a2.ctx, st2, x2, rev2, "finding while waiting", now2); err != nil {
		t.Fatal(err)
	}
	if len(a2.jobs) != jobsBefore2 {
		t.Fatalf("deliverCLIReview enqueued JobMessage while AwaitShipNews held wait: %+v", a2.jobs[jobsBefore2:])
	}
	got2, err := a2.s.shipNewsNow(a2.ctx, a2.session, held2.ID)
	if err != nil || got2 == nil || got2.Outcome != ShipNewsFindings {
		t.Fatalf("shipNewsNow = %+v, err=%v, want findings", got2, err)
	}

	// Case C: if AwaitShipNews lapses WITHOUT acking, shipWaitLapsed pushes the
	// queued review findings via T3 so the session is never stranded.
	endWait()
	a2.setClock(a2.clockNow().Add(shipWaitLinger + 2*time.Second))
	a2.s.shipWaitLapsed(a2.ctx, a2.session)
	if len(a2.jobs) != jobsBefore2+1 {
		t.Fatalf("expected shipWaitLapsed to push 1 JobMessage via T3, got %d", len(a2.jobs)-jobsBefore2)
	}
	// If the T3 job reports delivered:false, unsendBatch reverts the message to queued.
	failJob := a2.jobs[jobsBefore2]
	failJobID := int64(jobsBefore2 + 1)
	a2.res[failJobID] = RunnerJob{ID: failJobID, Kind: JobMessage, State: "done", Result: json.RawMessage(`{"delivered":false,"held":"busy"}`)}
	a2.s.dispatch(a2.ctx, SystemActor(), []*Event{{
		Kind: EvRunnerJobFinished,
		Data: map[string]any{"job": failJobID, "kind": JobMessage, "state": "done", "source": failJob.Source, "source_id": failJob.SourceID},
	}})
	if state, _ := a2.messageState("review:" + itoa64(round2)); state != MessageQueued {
		t.Fatalf("message state after delivered:false = %q, want %q", state, MessageQueued)
	}
	// And repostQueuedNews retries review: messages for T3 sessions after repostNewsAfter.
	a2.setClock(a2.clockNow().Add(repostNewsAfter + time.Minute))
	if _, err := a2.s.db.W.Exec(`UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a2.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	a2.s.repostQueuedNews(a2.ctx)
	if len(a2.jobs) != jobsBefore2+2 {
		t.Fatalf("expected repostQueuedNews to retry review: via T3, jobs=%d", len(a2.jobs)-jobsBefore2)
	}
}

func TestStandaloneTmuxNonClaudeDeliveryAndUnpushableSkip(t *testing.T) {
	a, _, round := shipNewsEnv(t)
	now := a.clockNow().UnixMilli()
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundRunning, round); err != nil {
		t.Fatal(err)
	}
	reviewKey := "review:" + itoa64(round)
	if _, err := a.s.storeMessage(a.ctx, a.session, "tmux finding", reviewKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	// 1. Non-Claude session with neither t3_thread_id nor tmux_pane: postToSession skips cleanly.
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'codex', t3_thread_id = '', tmux_pane = '', state = 'idle' WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}
	if a.s.postToSession(a.ctx, a.session, true) {
		t.Fatal("expected postToSession to skip non-Claude session without t3_thread_id or tmux_pane")
	}

	// 2. Non-Claude standalone tmux session while actively working (no stopped_at): skips.
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET tmux_pane = '%14', state = 'working', stopped_at = NULL, last_seen_at = ? WHERE id = ?`, now, a.session); err != nil {
		t.Fatal(err)
	}
	if a.s.postToSession(a.ctx, a.session, true) {
		t.Fatal("expected postToSession to skip busy standalone tmux session")
	}

	// 3. Older runner lacking FeatureTmuxMessage skips cleanly without fail-looping.
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = 'idle' WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}
	if a.s.postToSession(a.ctx, a.session, true) {
		t.Fatal("expected postToSession to skip when runner lacks FeatureTmuxMessage")
	}

	// 4. Once runner supports FeatureTmuxMessage, idle standalone tmux non-Claude session receives JobMessage.
	enableDeliveryFeatures(t, a)
	jobsBefore := len(a.jobs)
	if !a.s.postToSession(a.ctx, a.session, true) {
		t.Fatal("expected postToSession to push to idle standalone tmux non-Claude session")
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("expected 1 tmux JobMessage, got %d", len(a.jobs)-jobsBefore)
	}
	var mj MessageJob
	if err := json.Unmarshal(a.jobs[jobsBefore].Input, &mj); err != nil {
		t.Fatal(err)
	}
	if mj.CLI != "codex" || mj.TmuxPane != "%14" || !mj.Type || mj.T3ThreadID != "" || mj.Cwd == "" {
		t.Fatalf("tmux MessageJob = %+v, want CLI=codex TmuxPane=%%14 Type=true non-empty Cwd", mj)
	}

	// 4b. Standalone tmux session with empty cwd skips in postToSession, and
	// checkRunnerInput rejects empty cwd on standalone tmux and malformed non-empty CLIID (Audit 4389.5, 4389.26).
	aCwd, _, roundCwd := shipNewsEnv(t)
	enableDeliveryFeatures(t, aCwd)
	if _, err := aCwd.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'codex', tmux_pane = '%19', cwd = '', state = 'idle' WHERE id = ?`, aCwd.session); err != nil {
		t.Fatal(err)
	}
	if _, err := aCwd.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundRunning, roundCwd); err != nil {
		t.Fatal(err)
	}
	if _, err := aCwd.s.storeMessage(aCwd.ctx, aCwd.session, "no cwd", "review:"+itoa64(roundCwd), messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if aCwd.s.postToSession(aCwd.ctx, aCwd.session, true) {
		t.Fatal("expected postToSession to skip standalone tmux session with empty cwd")
	}
	if _, _, _, err := checkRunnerInput(JobMessage, json.RawMessage(`{"cli_id":"codex-1","cli":"codex","tmux_pane":"%19","body":"hi"}`)); err == nil {
		t.Fatal("checkRunnerInput accepted standalone tmux MessageJob without cwd")
	}
	if _, _, _, err := checkRunnerInput(JobMessage, json.RawMessage(`{"cli_id":"bad cli id!","cli":"antigravity","t3_thread_id":"thr-1","body":"hi"}`)); err == nil {
		t.Fatal("checkRunnerInput accepted malformed non-empty cli_id with valid t3_thread_id")
	}
	// Only a non-Claude T3 job goes by its thread alone (c10072).
	for _, in := range []string{
		`{"cli":"claude","t3_thread_id":"thr-1","body":"hi"}`,
		`{"t3_thread_id":"thr-1","body":"hi"}`,
	} {
		if _, _, _, err := checkRunnerInput(JobMessage, json.RawMessage(in)); err == nil {
			t.Fatalf("checkRunnerInput accepted a Claude/cli-less message job with no cli_id: %s", in)
		}
	}
	if _, _, _, err := checkRunnerInput(JobMessage, json.RawMessage(`{"cli":"antigravity","t3_thread_id":"thr-1","body":"hi"}`)); err != nil {
		t.Fatalf("checkRunnerInput refused a non-Claude T3 job with no cli_id: %v", err)
	}

	// 4c. Waiting standalone tmux session with state='working' and stopped_at set still pushes (Audit 4389.20).
	aWaitTmux, _, roundWaitTmux := shipNewsEnv(t)
	enableDeliveryFeatures(t, aWaitTmux)
	nowWT := aWaitTmux.clockNow().UnixMilli()
	if _, err := aWaitTmux.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'codex', tmux_pane = '%21', cwd = '/work/app', state = 'working', stopped_at = ?, last_seen_at = ? WHERE id = ?`, nowWT, nowWT, aWaitTmux.session); err != nil {
		t.Fatal(err)
	}
	if _, err := aWaitTmux.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundRunning, roundWaitTmux); err != nil {
		t.Fatal(err)
	}
	if _, err := aWaitTmux.s.storeMessage(aWaitTmux.ctx, aWaitTmux.session, "stopped-working finding", "review:"+itoa64(roundWaitTmux), messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if !aWaitTmux.s.postToSession(aWaitTmux.ctx, aWaitTmux.session, true) {
		t.Fatal("expected postToSession(waiting=true) to push to working+stopped_at standalone tmux session")
	}

	// 5. Taskless branch-keyed ship wait protects its review round from duplicate push.
	a3, _, round3 := shipNewsEnv(t)
	enableDeliveryFeatures(t, a3)
	if _, err := a3.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity', t3_thread_id = 'thr-branch-hold', state = 'working' WHERE id = ?`, a3.session); err != nil {
		t.Fatal(err)
	}
	if _, err := a3.s.db.W.Exec(`UPDATE work_log SET issue_id = NULL WHERE id = ?`, round3); err != nil {
		t.Fatal(err)
	}
	rev3, err := roundByID(a3.ctx, a3.s.db.R, round3)
	if err != nil {
		t.Fatal(err)
	}
	st3, err := scanStep(a3.s.db.R.QueryRow(`SELECT `+stepCols+` FROM autopilot_steps WHERE review_id = ?`, round3))
	if err != nil {
		t.Fatal(err)
	}
	x3, _ := a3.s.sessionByID(a3.ctx, a3.s.db.R, a3.admin, a3.session)
	endBranchWait := a3.s.openShipWaitKey(a3.session, shipWaitKey{branch: rev3.branch})
	defer endBranchWait()
	jobsBefore3 := len(a3.jobs)
	if err := a3.s.deliverCLIReview(a3.ctx, st3, x3, rev3, "branch-held finding", a3.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if len(a3.jobs) != jobsBefore3 {
		t.Fatalf("deliverCLIReview pushed JobMessage while branch-keyed ship wait was active: %+v", a3.jobs[jobsBefore3:])
	}

	// 6. Push delivery caps repeated automated failures within pushFailureWindow
	// (boundary: old >1h failures, cancelled jobs, and 4 recent failures still push;
	// 5 recent failures cap automated news while still allowing human messages; Audit 4389.6/14/16).
	a4, _, round4 := shipNewsEnv(t)
	enableDeliveryFeatures(t, a4)
	now4 := a4.clockNow().UnixMilli()
	if _, err := a4.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity', t3_thread_id = 'thr-dead', state = 'idle' WHERE id = ?`, a4.session); err != nil {
		t.Fatal(err)
	}
	if _, err := a4.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundRunning, round4); err != nil {
		t.Fatal(err)
	}
	insertJob := func(state, result string, at int64) {
		res, err := a4.s.db.W.Exec(`INSERT INTO message_batches(session_id, created_at) VALUES (?,?)`, a4.session, at)
		if err != nil {
			t.Fatal(err)
		}
		bid, _ := res.LastInsertId()
		if _, err := a4.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, title, input, label, timeout, state, result, source, source_id, created_at)
			VALUES (?, ?, 'fail', '{}', 'box', 60, ?, ?, ?, ?, ?)`,
			a4.admin.ID(), JobMessage, state, result, sessionBatchSource, bid, at); err != nil {
			t.Fatal(err)
		}
	}
	insertFail := func(state string, at int64) { insertJob(state, "", at) }
	// Delivered pushes and unparsable results don't count.
	insertJob("done", `{"delivered":true,"via":"t3"}`, now4-200)
	insertJob("done", `not json`, now4-200)
	// 5 failures older than pushFailureWindow + 5 recent cancelled + 4 recent failed -> still below cap (4 < 5).
	for i := 0; i < maxPushFailuresPerHour; i++ {
		insertFail("failed", now4-pushFailureWindow.Milliseconds()-int64(i+1)*1000)
		insertFail("cancelled", now4-int64(i+1)*1000)
	}
	for i := 0; i < maxPushFailuresPerHour-1; i++ {
		insertFail("failed", now4-int64(i+1)*1000)
	}
	if _, err := a4.s.storeMessage(a4.ctx, a4.session, "below cap finding", "review:"+itoa64(round4), messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if !a4.s.postToSession(a4.ctx, a4.session, true) {
		t.Fatal("expected postToSession to push when below maxPushFailuresPerHour (old + cancelled + 4 recent)")
	}
	// Reset message to queued and add the 5th recent failure -> automated news now capped.
	if _, err := a4.s.db.W.Exec(`UPDATE session_messages SET state = 'queued' WHERE session_id = ?`, a4.session); err != nil {
		t.Fatal(err)
	}
	// The 5th is a job that ended done but delivered nothing: its batch was
	// requeued like a failed one's, so it counts (c10071).
	insertJob("done", `{"delivered":false,"held":"thread gone"}`, now4-500)
	if a4.s.postToSession(a4.ctx, a4.session, true) {
		t.Fatal("expected postToSession to cap automated news after hitting maxPushFailuresPerHour")
	}
	// Human message still pushes even when automated failure cap is tripped.
	if _, err := a4.s.storeMessage(a4.ctx, a4.session, "human note", "", messageFrom{by: a4.admin.ID()}, false); err != nil {
		t.Fatal(err)
	}
	jobsBeforeHuman := len(a4.jobs)
	if !a4.s.postToSession(a4.ctx, a4.session, true) || len(a4.jobs) != jobsBeforeHuman+1 {
		t.Fatalf("expected human message to bypass automated failure cap (jobs=%d)", len(a4.jobs)-jobsBeforeHuman)
	}
	var humanJob MessageJob
	if err := json.Unmarshal(a4.jobs[jobsBeforeHuman].Input, &humanJob); err != nil || !humanJob.FromPerson || !strings.Contains(humanJob.Body, "human note") {
		t.Fatalf("human bypass job = %+v (err=%v), want FromPerson=true with human note", humanJob, err)
	}
}

func TestExpireOrphanNewsCleansStaleHooklessReviewMessages(t *testing.T) {
	a, _, round := shipNewsEnv(t)
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity', ended_at = NULL WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundRunning, round); err != nil {
		t.Fatal(err)
	}
	reviewKey := "review:" + itoa64(round)
	if _, err := a.s.storeMessage(a.ctx, a.session, "live finding", reviewKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	// Live round + fresh hookless session -> stays queued.
	a.s.expireOrphanNews(a.ctx)
	if st, _ := a.messageState(reviewKey); st != MessageQueued {
		t.Fatalf("live review message became %q, want queued", st)
	}

	// Once the review round ends (e.g. timed out & shipped), expireOrphanNews cancels it immediately.
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundDone, round); err != nil {
		t.Fatal(err)
	}
	a.s.expireOrphanNews(a.ctx)
	if st, _ := a.messageState(reviewKey); st != "cancelled" {
		t.Fatalf("ended-round review message became %q, want cancelled", st)
	}

	// A stale hookless session past sessionEndedAfter (ended_at still NULL) also expires its queued news.
	// The round runs again, and the message stays queued while the session
	// is fresh, so only the session's staleness can cancel it (c10111).
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundRunning, round); err != nil {
		t.Fatal(err)
	}
	staleKey := "shipped:" + itoa64(round)
	if _, err := a.s.storeMessage(a.ctx, a.session, "shipped notice", staleKey, messageFrom{}, true); err != nil {
		t.Fatal(err)
	}
	a.s.expireOrphanNews(a.ctx)
	if st, _ := a.messageState(staleKey); st != MessageQueued {
		t.Fatalf("fresh hookless session message became %q, want queued", st)
	}
	old := a.clockNow().Add(-sessionEndedAfter - time.Hour).UnixMilli()
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET last_seen_at = ?, ended_at = NULL WHERE id = ?`, old, a.session); err != nil {
		t.Fatal(err)
	}
	a.s.expireOrphanNews(a.ctx)
	if st, _ := a.messageState(staleKey); st != "cancelled" {
		t.Fatalf("stale hookless session message became %q, want cancelled", st)
	}

	// A Claude session idle >24h with ended_at IS NULL (resumable via --resume)
	// must NOT lose its queued news in expireOrphanNews.
	aClaude, _, roundClaude := shipNewsEnv(t)
	if _, err := aClaude.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundRunning, roundClaude); err != nil {
		t.Fatal(err)
	}
	claudeKey := "shipped:" + itoa64(roundClaude)
	if _, err := aClaude.s.storeMessage(aClaude.ctx, aClaude.session, "keep for claude resume", claudeKey, messageFrom{}, true); err != nil {
		t.Fatal(err)
	}
	oldClaude := aClaude.clockNow().Add(-sessionEndedAfter - time.Hour).UnixMilli()
	if _, err := aClaude.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'claude', last_seen_at = ?, ended_at = NULL WHERE id = ?`, oldClaude, aClaude.session); err != nil {
		t.Fatal(err)
	}
	aClaude.s.expireOrphanNews(aClaude.ctx)
	if st, _ := aClaude.messageState(claudeKey); st != MessageQueued {
		t.Fatalf("idle Claude session message became %q, want queued", st)
	}
}

// A follow-up's tell_agent types into a standalone tmux pane only while the
// session is idle: one whose stored state is still idle but which was last
// seen past sessionEndedAfter is ended, and its pane is left alone (c10134).
// x.State is already the effective state (scanSession).
func TestTellAgentStandaloneTmuxSkipsEndedIdleSession(t *testing.T) {
	for _, tc := range []struct {
		name   string
		seen   time.Duration // how long before now the session was last seen
		posted bool
	}{
		{"idle", sessionIdleAfter + time.Minute, true},
		{"ended", sessionEndedAfter + time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFUEnv(t)
			box := f.runner(f.admin, "box", nil)
			if _, err := f.s.db.W.Exec(`UPDATE runners SET features = '["tmux_message"]' WHERE id = ?`, box.ID); err != nil {
				t.Fatal(err)
			}
			seen := f.clockNow().Add(-tc.seen).UnixMilli()
			if _, err := f.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'codex', tmux_pane = '%7', cwd = '/work/app', state = 'idle', last_seen_at = ?, ended_at = NULL WHERE id = ?`, seen, f.sid); err != nil {
				t.Fatal(err)
			}
			f.queue(step("tell_agent", map[string]any{"message": "Open a PR.", "wait": false}))
			if _, err := f.s.RunFollowUpNow(f.ctx, f.admin, f.sid); err != nil {
				t.Fatal(err)
			}
			f.work()
			w := f.poll(f.admin, box, RunnerPoll{})
			if posted := w.Job != nil && w.Job.Kind == JobMessage; posted != tc.posted {
				t.Fatalf("message job posted = %v, want %v (job %+v)", posted, tc.posted, w.Job)
			}
			if !tc.posted {
				return
			}
			var in MessageJob
			if err := json.Unmarshal(w.Job.Input, &in); err != nil || in.TmuxPane != "%7" || !in.Type || in.Cwd != "/work/app" {
				t.Fatalf("tmux message job: %+v %v", in, err)
			}
		})
	}
}

// WP-2866: RegisterRunner must preserve FeatureT3Message and FeatureTmuxMessage
// (previously silently dropped by runnerFeatures, stalling every T3/Antigravity
// review and mark-check wakeup in production), and PollRunner must enforce
// FeatureT3Message / FeatureTmuxMessage at claim time via jobFeatureCol.
func TestRegisterRunnerPreservesDeliveryFeaturesAndClaimsT3Wakeup(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	// Use real EnqueueRunnerJob instead of apEnv's stub so RegisterRunner,
	// EnqueueRunnerJob, and PollRunner are all exercised end-to-end.
	a.s.enqueueJobFn = nil
	a.s.lookupJobFn = nil

	// Register a real runner on "box" via Service.RegisterRunner (no SQL hack).
	box, err := a.s.RegisterRunner(a.ctx, a.admin, RunnerRegistration{
		Name:     "box",
		Hostname: "box",
		OS:       "linux",
		Arch:     "amd64",
		Version:  "test",
		Features: []string{
			FeatureAutopilot, FeatureAutopilotReview, FeatureAutopilotT3,
			FeatureT3Message, FeatureTmuxMessage, FeatureMessageLane, FeatureAudit,
		},
		AllowedDirs: []string{"/work"},
	})
	if err != nil {
		t.Fatalf("RegisterRunner(box): %v", err)
	}
	if !slices.Contains(box.Features, FeatureT3Message) || !slices.Contains(box.Features, FeatureTmuxMessage) {
		t.Fatalf("RegisterRunner dropped delivery features: got %v, want %q and %q", box.Features, FeatureT3Message, FeatureTmuxMessage)
	}

	// Register a second runner lacking FeatureT3Message; it must NOT claim a
	// non-Claude T3 MessageJob even if untargeted (jobFeatureCol enforcement).
	noT3, err := a.s.RegisterRunner(a.ctx, a.admin, RunnerRegistration{
		Name:        "old-box",
		Hostname:    "old-box",
		OS:          "linux",
		Arch:        "amd64",
		Version:     "test",
		Features:    []string{FeatureAutopilot, FeatureMessageLane},
		AllowedDirs: []string{"/work"},
	})
	if err != nil {
		t.Fatalf("RegisterRunner(old-box): %v", err)
	}

	// Put the originating Antigravity session in a completed/idle T3 thread.
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity', machine = 'box', t3_thread_id = '7b424380-c7b9-4d46-94e6-d3001db8f88b', state = 'idle' WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}
	now := a.clockNow().UnixMilli()
	st, err := scanStep(a.s.db.R.QueryRow(`SELECT `+stepCols+` FROM autopilot_steps WHERE review_id = ?`, round))
	if err != nil {
		t.Fatal(err)
	}
	x, err := a.s.sessionByID(a.ctx, a.s.db.R, a.admin, a.session)
	if err != nil {
		t.Fatal(err)
	}
	rev, err := roundByID(a.ctx, a.s.db.R, round)
	if err != nil {
		t.Fatal(err)
	}

	// External audit findings transition step to waiting-for-session and enqueue
	// a real JobMessage for box with T3ThreadID.
	if err := a.s.deliverCLIReview(a.ctx, st, x, rev, "1 high finding: nil pointer in handler", now); err != nil {
		t.Fatalf("deliverCLIReview: %v", err)
	}
	var stepDetail string
	if err := a.s.db.R.QueryRow(`SELECT detail FROM autopilot_steps WHERE id = ?`, st.id).Scan(&stepDetail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stepDetail, "waiting for antigravity session to address") {
		t.Fatalf("step detail = %q, want waiting for antigravity session to address", stepDetail)
	}

	// Verify claim-time jobFeatureCol rejects a runner without FeatureT3Message:
	// clear target_runner_id to test feature filtering directly against old-box.
	var jobID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM runner_jobs WHERE kind = ? AND source = ? ORDER BY id DESC LIMIT 1`, JobMessage, sessionBatchSource).Scan(&jobID); err != nil {
		t.Fatalf("expected queued JobMessage after deliverCLIReview: %v", err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE runner_jobs SET target_runner_id = NULL WHERE id = ?`, jobID); err != nil {
		t.Fatal(err)
	}
	oldPoll := a.poll(a.admin, noT3, RunnerPoll{})
	if oldPoll.Job != nil {
		t.Fatalf("runner without FeatureT3Message claimed T3 JobMessage: %+v", oldPoll.Job)
	}
	// Verify jobFeatureColJ (GetRunnerJob / queuedWhy) agrees with claim-time
	// jobFeatureCol when only old-box (lacking t3_message) is targeted.
	if _, err := a.s.db.W.Exec(`UPDATE runner_jobs SET target_runner_id = ? WHERE id = ?`, noT3.ID, jobID); err != nil {
		t.Fatal(err)
	}
	if info, err := a.s.GetRunnerJob(a.ctx, a.admin, jobID, -1); err != nil {
		t.Fatalf("GetRunnerJob: %v", err)
	} else if !strings.Contains(info.Waiting, "No runner can take this job") {
		t.Fatalf("GetRunnerJob.Waiting for runner lacking t3_message = %q, want 'No runner can take this job.'", info.Waiting)
	}
	// Restore target_runner_id and verify box claims the JobMessage with T3ThreadID.
	if _, err := a.s.db.W.Exec(`UPDATE runner_jobs SET target_runner_id = ? WHERE id = ?`, box.ID, jobID); err != nil {
		t.Fatal(err)
	}
	boxPoll := a.poll(a.admin, box, RunnerPoll{})
	if boxPoll.Job == nil || boxPoll.Job.ID != jobID || boxPoll.Job.Kind != JobMessage {
		t.Fatalf("box PollRunner = %+v, want JobMessage #%d", boxPoll.Job, jobID)
	}
	var mj MessageJob
	if err := json.Unmarshal(boxPoll.Job.Input, &mj); err != nil {
		t.Fatal(err)
	}
	if mj.T3ThreadID != "7b424380-c7b9-4d46-94e6-d3001db8f88b" || mj.CLI != "antigravity" || !strings.Contains(mj.Body, "nil pointer in handler") {
		t.Fatalf("claimed MessageJob = %+v, want T3ThreadID + findings body", mj)
	}

	// Finish the job with via:"t3" -> session_messages becomes delivered/t3 and
	// a subsequent repostQueuedNews does not double-wake.
	if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, jobID, RunnerFinish{
		State:  "done",
		Result: json.RawMessage(`{"delivered":true,"via":"t3","thread_id":"7b424380-c7b9-4d46-94e6-d3001db8f88b"}`),
	}); err != nil {
		t.Fatalf("FinishRunnerJob: %v", err)
	}
	a.s.Wait()
	reviewKey := "review:" + itoa64(round)
	if state, via := a.messageState(reviewKey); state != MessageDelivered || via != "t3" {
		t.Fatalf("after FinishRunnerJob: state=%q via=%q, want delivered/t3", state, via)
	}
	a.setClock(a.clockNow().Add(repostNewsAfter + time.Minute))
	if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), box.ID); err != nil {
		t.Fatal(err)
	}
	a.s.repostQueuedNews(a.ctx)
	if again := a.poll(a.admin, box, RunnerPoll{}); again.Job != nil {
		t.Fatalf("repostQueuedNews double-woke already-delivered review: %+v", again.Job)
	}

	// Silence unused held warning while verifying the round belonged to held.
	if held == nil || held.ID == 0 {
		t.Fatal("expected held issue")
	}
}

// WP-2866: When wp ship transitions a step to waiting on a completed T3/Antigravity
// session via fallback self-review (external audit failed and no Claude reviewer
// can run), Waypoint must automatically enqueue a T3 wakeup for that thread.
func TestT3AutoWakeOnFallbackSelfReview(t *testing.T) {
	a, _, g := firstEnv(t)
	a.s.enqueueJobFn = nil
	a.s.lookupJobFn = nil

	// Replace the default runner with one registered through Service.RegisterRunner
	// that has audit + t3_message (no Claude CLI so external audit fails over to
	// in-session self-review).
	if _, err := a.s.db.W.Exec(`DELETE FROM runners`); err != nil {
		t.Fatal(err)
	}
	box, err := a.s.RegisterRunner(a.ctx, a.admin, RunnerRegistration{
		Name:        "box",
		Hostname:    "box",
		OS:          "linux",
		Arch:        "amd64",
		Version:     "test",
		CLIs:        []RunnerCLI{{Name: "antigravity"}},
		Features:    []string{FeatureAudit, FeatureAutopilotT3, FeatureT3Message, FeatureMessageLane},
		AllowedDirs: []string{"/work"},
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}

	const branch = "wp-2866-fallback"
	g.heads[branch] = shippedHead
	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "agy-fallback-1", "box", "antigravity", "/work/app", "gemini-4-neon", "high", "thr-fallback-self-review", "")
	if sid == 0 {
		t.Fatalf("EnsureCLISessionWithDelivery failed: %s", ag.SessionErr)
	}
	ag.Session = sid
	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Fallback self-review wakeup", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Issue: task.Key, For: task.Key,
		Head: branch, Title: task.Title, Body: "Changes.",
		Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" || res.Pull != nil {
		t.Fatalf("OpenPullRequest = %+v, err=%v; want held pre-PR review", res, err)
	}
	var roundID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
		t.Fatal(err)
	}

	// Simulate the T3 turn ending without holding AwaitShipNews (--no-wait / timeout),
	// and tick autopilot: no external reviewer can run, so planReview falls back to
	// in-session self-review and deliverCLIReview auto-wakes the T3 thread.
	a.tick(time.Second)

	var roundState, stepDetail string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&roundState); err != nil {
		t.Fatal(err)
	}
	if roundState != RoundRunning {
		t.Fatalf("round state = %q, want %q after fallback self-review delivery", roundState, RoundRunning)
	}
	if err := a.s.db.R.QueryRow(`SELECT detail FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepDetail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stepDetail, "waiting for antigravity session to address") {
		t.Fatalf("step detail = %q, want waiting for antigravity session to address", stepDetail)
	}

	// box claims the auto-wakeup JobMessage with T3ThreadID and self-review prompt.
	w := a.poll(a.admin, box, RunnerPoll{})
	if w.Job == nil || w.Job.Kind != JobMessage {
		t.Fatalf("PollRunner = %+v, want JobMessage for fallback self-review", w.Job)
	}
	var mj MessageJob
	if err := json.Unmarshal(w.Job.Input, &mj); err != nil {
		t.Fatal(err)
	}
	if mj.T3ThreadID != "thr-fallback-self-review" || mj.CLI != "antigravity" || !strings.Contains(mj.Body, "wp ship") {
		t.Fatalf("fallback self-review MessageJob = %+v, want T3ThreadID=thr-fallback-self-review and self-review instructions", mj)
	}
}

// WP-2866: When a round's mark check finishes and disagrees with marks,
// Waypoint must auto-wake the completed T3/Antigravity thread immediately
// (even when the session has a moving sibling PR babysit), never double-wake
// while AwaitShipNews is open, and be idempotent across duplicate calls.
func TestT3AutoWakeOnDisagreedMarkCheck(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	a.s.enqueueJobFn = nil
	a.s.lookupJobFn = nil

	box, err := a.s.RegisterRunner(a.ctx, a.admin, RunnerRegistration{
		Name:     "box",
		Hostname: "box",
		OS:       "linux",
		Arch:     "amd64",
		Version:  "test",
		Features: []string{
			FeatureAutopilot, FeatureAutopilotReview, FeatureAutopilotT3,
			FeatureT3Message, FeatureTmuxMessage, FeatureMessageLane, FeatureAudit,
		},
		AllowedDirs: []string{"/work"},
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}

	const threadID = "thr-check-disagreed-1"
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity', machine = 'box', t3_thread_id = ?, state = 'idle' WHERE id = ?`, threadID, a.session); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundRunning, round); err != nil {
		t.Fatal(err)
	}

	// Insert an unrelated moving sibling PR babysit on the same session to prove
	// tellCheck wakes the session immediately instead of holding for 5m in batchOrTell.
	now := a.clockNow().UnixMilli()
	var forgeID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM forges ORDER BY id LIMIT 1`).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	prRes, err := a.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, created_at, updated_at)
		VALUES (?, 'acme/app', 77, 'Sibling PR', 'https://forge/acme/app/pulls/77', 'open', 'other-branch', 'main', ?, ?)`, forgeID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	siblingPRID, _ := prRes.LastInsertId()
	if _, err := a.s.db.W.Exec(`INSERT INTO babysits(pr_id, owner_id, session_id, state, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		siblingPRID, a.admin.ID(), a.session, BabysitWatching, now, now); err != nil {
		t.Fatal(err)
	}

	// Create a finished AuditCheck with 1 disagreed finding.
	chkRes, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, title, instructions, models, status, purpose, request_key, session_id, blocking, owner_id, created_at, finished_at)
		VALUES (?, ?, 'acme/app', 'branch', 'feat', 'main', 'check marks', 'check marks', '[]', ?, ?, ?, ?, 1, ?, ?, ?)`,
		a.p.ID, forgeID, AuditDone, AuditCheck, "review-round:"+itoa64(round)+":check", a.session, a.admin.ID(), now-10_000, now)
	if err != nil {
		t.Fatal(err)
	}
	checkID, _ := chkRes.LastInsertId()
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
		VALUES (?, 1, 'Rejection contradicted by handler.go', 'internal/handler.go', 88, 'high', 'Nil check is still missing.', 'open')`, checkID); err != nil {
		t.Fatal(err)
	}
	chk, err := a.s.auditRow(a.ctx, checkID)
	if err != nil {
		t.Fatal(err)
	}

	// Also insert an unrelated non-blocking batched notice (batch_until IS NOT NULL)
	// to prove tellCheck while AwaitShipNews is open does not prematurely unbatch
	// and push unrelated queued notices via T3.
	batchedUntil := now + time.Hour.Milliseconds()
	if _, err := a.s.db.W.Exec(`INSERT INTO session_messages(session_id, body, step_key, state, created_at, passive, blocking, batch_until)
		VALUES (?, 'Sibling PR merged', 'babysit:77:merged', 'queued', ?, 0, 0, ?)`, a.session, now, batchedUntil); err != nil {
		t.Fatal(err)
	}

	// 1. While AwaitShipNews is actively open, tellCheck queues check:<id>:done
	//    without enqueuing a duplicate T3 JobMessage or flushing unrelated batched news.
	endWait := a.s.openShipWait(a.session, held.ID)
	a.s.tellCheck(a.ctx, chk)
	if w := a.poll(a.admin, box, RunnerPoll{}); w.Job != nil {
		t.Fatalf("tellCheck pushed JobMessage while AwaitShipNews was open: %+v", w.Job)
	}
	var siblingBatch sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT batch_until FROM session_messages WHERE step_key = 'babysit:77:merged'`).Scan(&siblingBatch); err != nil {
		t.Fatal(err)
	}
	if !siblingBatch.Valid || siblingBatch.Int64 != batchedUntil {
		t.Fatalf("unrelated batched notice lost batch_until during active ship wait: got %v, want %d", siblingBatch, batchedUntil)
	}
	checkKey := "check:" + itoa64(checkID) + ":" + AuditDone
	if st, _ := a.messageState(checkKey); st != MessageQueued {
		t.Fatalf("check message state while ship wait active = %q, want queued", st)
	}
	// Verify batch_until is NOT set (no 5m sibling babysit delay).
	var batchUntil any
	if err := a.s.db.R.QueryRow(`SELECT batch_until FROM session_messages WHERE step_key = ?`, checkKey).Scan(&batchUntil); err != nil {
		t.Fatal(err)
	}
	if batchUntil != nil {
		t.Fatalf("check message had batch_until = %v despite active ship disagreement, want NULL", batchUntil)
	}

	// 2. When AwaitShipNews lapses (e.g. --no-wait or wait timeout) without ack,
	//    the completed T3 thread is woken immediately with the disagreed mark.
	endWait()
	a.setClock(a.clockNow().Add(shipWaitLinger + 2*time.Second))
	if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), box.ID); err != nil {
		t.Fatal(err)
	}
	a.s.shipWaitLapsed(a.ctx, a.session)

	w := a.poll(a.admin, box, RunnerPoll{})
	if w.Job == nil || w.Job.Kind != JobMessage {
		t.Fatalf("expected box to claim T3 JobMessage for disagreed mark check, got %+v", w.Job)
	}
	var mj MessageJob
	if err := json.Unmarshal(w.Job.Input, &mj); err != nil {
		t.Fatal(err)
	}
	if mj.T3ThreadID != threadID || mj.CLI != "antigravity" || !strings.Contains(mj.Body, "disagrees with 1 mark") || !strings.Contains(mj.Body, "Rejection contradicted by handler.go") {
		t.Fatalf("disagreed check MessageJob = %+v, want T3ThreadID + disagreed mark text", mj)
	}

	// 3. Idempotency: calling tellCheck again while the job is in flight (or
	//    after completion) must NOT enqueue a second JobMessage.
	a.s.tellCheck(a.ctx, chk)
	if w2 := a.poll(a.admin, box, RunnerPoll{}); w2.Job != nil {
		t.Fatalf("duplicate tellCheck while in flight enqueued second job: %+v", w2.Job)
	}
	if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, w.Job.ID, RunnerFinish{
		State:  "done",
		Result: json.RawMessage(`{"delivered":true,"via":"t3","thread_id":"` + threadID + `"}`),
	}); err != nil {
		t.Fatalf("FinishRunnerJob: %v", err)
	}
	a.s.Wait()
	if st, via := a.messageState(checkKey); st != MessageDelivered || via != "t3" {
		t.Fatalf("after check wakeup done: state=%q via=%q, want delivered/t3", st, via)
	}
	a.s.tellCheck(a.ctx, chk)
	if w3 := a.poll(a.admin, box, RunnerPoll{}); w3.Job != nil {
		t.Fatalf("duplicate tellCheck after delivery enqueued second job: %+v", w3.Job)
	}

	// 4. Direct immediate wake (no AwaitShipNews open, e.g. --no-wait or already
	//    completed T3 turn) even with a moving sibling PR babysit and an unrelated
	//    batched notice: tellCheck -> deliverCheckMessage -> postToSession pushes
	//    immediately without waiting for shipWaitLapsed or batchBlockingWait.
	chkRes2, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, title, instructions, models, status, purpose, request_key, session_id, blocking, owner_id, created_at, finished_at)
		VALUES (?, ?, 'acme/app', 'branch', 'feat', 'main', 'check marks 2', 'check marks 2', '[]', ?, ?, ?, ?, 1, ?, ?, ?)`,
		a.p.ID, forgeID, AuditDone, AuditCheck, "review-round:"+itoa64(round)+":check:abc1234", a.session, a.admin.ID(), now-5_000, now)
	if err != nil {
		t.Fatal(err)
	}
	checkID2, _ := chkRes2.LastInsertId()
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
		VALUES (?, 1, 'Fix missing guard in auth.go', 'internal/auth.go', 55, 'high', 'Guard was not added.', 'open')`, checkID2); err != nil {
		t.Fatal(err)
	}
	chk2, err := a.s.auditRow(a.ctx, checkID2)
	if err != nil {
		t.Fatal(err)
	}
	batchedUntil2 := a.clockNow().Add(time.Hour).UnixMilli()
	if _, err := a.s.db.W.Exec(`INSERT INTO session_messages(session_id, body, step_key, state, created_at, passive, blocking, batch_until)
		VALUES (?, 'Another sibling notice', 'babysit:77:ready', 'queued', ?, 0, 0, ?)`, a.session, a.clockNow().UnixMilli(), batchedUntil2); err != nil {
		t.Fatal(err)
	}
	a.s.tellCheck(a.ctx, chk2)
	wDirect := a.poll(a.admin, box, RunnerPoll{})
	if wDirect.Job == nil || wDirect.Job.Kind != JobMessage {
		t.Fatalf("direct tellCheck without open AwaitShipNews did not immediately enqueue JobMessage: %+v", wDirect.Job)
	}
	var mjDirect MessageJob
	if err := json.Unmarshal(wDirect.Job.Input, &mjDirect); err != nil {
		t.Fatal(err)
	}
	if mjDirect.T3ThreadID != threadID || mjDirect.CLI != "antigravity" || !strings.Contains(mjDirect.Body, "Fix missing guard in auth.go") {
		t.Fatalf("direct check MessageJob = %+v, want T3ThreadID + disagreed mark text", mjDirect)
	}
	var siblingBatch2 sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT batch_until FROM session_messages WHERE step_key = 'babysit:77:ready'`).Scan(&siblingBatch2); err != nil {
		t.Fatal(err)
	}
	if !siblingBatch2.Valid || siblingBatch2.Int64 != batchedUntil2 {
		t.Fatalf("unrelated batched notice lost batch_until on direct tellCheck: got %v, want %d", siblingBatch2, batchedUntil2)
	}
}
