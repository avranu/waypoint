package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/stages"
)

// TestAudit6318_1_NonT3ClearAndSameTaskRestartInheritNoIssueRequests proves
// Audit 6318.1: requests filed without --issue (requests.issue_id IS NULL) on
// a non-T3 session remain deliverable after /clear and across same-task
// worktree restarts, while still staying isolated from sessions working on a
// different task and keeping genuinely unbound requests off task-bound sessions.
func TestAudit6318_1_NonT3ClearAndSameTaskRestartInheritNoIssueRequests(t *testing.T) {
	t.Run("non-T3 /clear migrates and delivers request filed without --issue", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		issA, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Clear no-issue req"})
		if err != nil {
			t.Fatal(err)
		}
		ag := agentActor(a.admin, "anthropic/claude")
		s1Res, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
			Event: "SessionStart", SessionID: "cli-6318-clear-1", Machine: "box", Cwd: "/work/clear-req",
		}})
		if err != nil {
			t.Fatal(err)
		}
		nowMS := a.clockNow().UnixMilli()
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issA.ID, s1Res.Session)
		execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'claude', ?, ?)`, issA.ID, s1Res.Session, nowMS)

		s1Actor := *ag
		s1Actor.Session, s1Actor.SessionMachine = s1Res.Session, "box"
		req, _, err := a.s.CreateRequest(a.ctx, &s1Actor, RequestInput{
			Kind: RequestAction, Project: a.p.Key, Title: "Approve deploy", Body: "OK to deploy?", Blocking: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		a.s.Wait()
		if req.issueID.Valid {
			t.Fatalf("expected requests.issue_id NULL when --issue omitted, got %+v", req.issueID)
		}

		// /clear ends s1 and starts s2 in the same worktree (carryOverClear
		// moves open agent_runs and undelivered requests to s2).
		if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
			Event: "SessionEnd", SessionID: "cli-6318-clear-1", Machine: "box", Cwd: "/work/clear-req", EndReason: "clear",
		}}); err != nil {
			t.Fatal(err)
		}
		s2Res, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
			Event: "SessionStart", SessionID: "cli-6318-clear-2", Machine: "box", Cwd: "/work/clear-req", Source: "clear",
		}})
		if err != nil {
			t.Fatal(err)
		}
		s2Actor := *ag
		s2Actor.Session, s2Actor.SessionMachine = s2Res.Session, "box"

		if _, err := a.s.DecideRequest(a.ctx, a.admin, req.Ref, RequestDecision{Decision: "done", Note: "Approved deploy"}); err != nil {
			t.Fatal(err)
		}
		a.s.Wait()

		if pending := a.s.pendingSessionsForMachine(a.ctx, &s2Actor, "box", []string{"cli-6318-clear-2"}, false); !slices.Contains(pending, "cli-6318-clear-2") {
			t.Fatalf("6318.1: pendingSessionsForMachine missed /clear successor s2: %v", pending)
		}
		b, err := a.s.SessionBundle(a.ctx, &s2Actor)
		if err != nil || !slices.Contains(b.RequestIDs, req.ID) {
			t.Fatalf("6318.1: SessionBundle on /clear successor s2 missed req %d: %+v (err=%v)", req.ID, b, err)
		}
		hookRes, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
			Event: "UserPromptSubmit", SessionID: "cli-6318-clear-2", Machine: "box", Cwd: "/work/clear-req", Prompt: "continue",
		}})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(hookRes.Deliver, func(d *Request) bool { return d.ID == req.ID }) {
			t.Fatalf("6318.1: UserPromptSubmit on s2 missed req %d: %+v", req.ID, hookRes.Deliver)
		}
		var delivered sql.NullInt64
		if err := a.s.db.R.QueryRow(`SELECT delivered_at FROM requests WHERE id = ?`, req.ID).Scan(&delivered); err != nil || !delivered.Valid {
			t.Fatalf("6318.1: requests.delivered_at not set after s2 hook delivery: %+v (%v)", delivered, err)
		}
	})

	t.Run("same-task non-clear restart inherits asker-issue request while different task stays isolated", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		issA, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Task A"})
		if err != nil {
			t.Fatal(err)
		}
		issB, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Task B"})
		if err != nil {
			t.Fatal(err)
		}
		ag := agentActor(a.admin, "openai/codex")
		nowMS := a.clockNow().UnixMilli()

		// Non-T3 session s1 working on issA files a request without --issue, then ends (not /clear).
		s1ID := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "codex-6318-a1", "box", "codex", "/work/same-task", "gpt-5", "high", "", "")
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issA.ID, s1ID)
		s1Actor := *ag
		s1Actor.Session, s1Actor.SessionMachine = s1ID, "box"
		reqA, _, err := a.s.CreateRequest(a.ctx, &s1Actor, RequestInput{
			Kind: RequestAction, Project: a.p.Key, Title: "No-issue ask on A", Body: "Proceed?", Blocking: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Unbound session sUnb (no issue) files a request without --issue, then ends.
		sUnbID := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "codex-6318-unb", "box", "codex", "/work/same-task", "gpt-5", "high", "", "")
		sUnbActor := *ag
		sUnbActor.Session, sUnbActor.SessionMachine = sUnbID, "box"
		reqUnb, _, err := a.s.CreateRequest(a.ctx, &sUnbActor, RequestInput{
			Kind: RequestAction, Project: a.p.Key, Title: "Unbound ask", Body: "Proceed?", Blocking: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		a.s.Wait()
		endWake(t, a, s1ID)
		endWake(t, a, sUnbID)

		if _, err := a.s.DecideRequest(a.ctx, a.admin, reqA.Ref, RequestDecision{Decision: "done", Note: "Go A"}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.DecideRequest(a.ctx, a.admin, reqUnb.Ref, RequestDecision{Decision: "done", Note: "Go Unb"}); err != nil {
			t.Fatal(err)
		}
		a.s.Wait()

		// Session working on issB must steal NEITHER reqA NOR reqUnb.
		sBID := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "codex-6318-b", "box", "codex", "/work/same-task", "gpt-5", "high", "", "")
		execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'codex', ?, ?)`, issB.ID, sBID, nowMS)
		sBActor := *ag
		sBActor.Session, sBActor.SessionMachine = sBID, "box"
		bB, err := a.s.SessionBundle(a.ctx, &sBActor)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(bB.RequestIDs, reqA.ID) || slices.Contains(bB.RequestIDs, reqUnb.ID) {
			t.Fatalf("6318.1: session on issB stole requests from issA/unbound: %+v", bB.RequestIDs)
		}

		// Session restarting on issA inherits reqA (and NOT reqUnb).
		sAID := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "codex-6318-a2", "box", "codex", "/work/same-task", "gpt-5", "high", "", "")
		execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'codex', ?, ?)`, issA.ID, sAID, nowMS)
		sAActor := *ag
		sAActor.Session, sAActor.SessionMachine = sAID, "box"
		if pending := a.s.pendingSessionsForMachine(a.ctx, &sAActor, "box", []string{"codex-6318-a2"}, false); !slices.Contains(pending, "codex-6318-a2") {
			t.Fatalf("6318.1: pendingSessionsForMachine missed same-task restart sA: %v", pending)
		}
		bA, err := a.s.SessionBundle(a.ctx, &sAActor)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(bA.RequestIDs, reqA.ID) {
			t.Fatalf("6318.1: same-task restart sA missed reqA %d: %+v", reqA.ID, bA.RequestIDs)
		}
		if slices.Contains(bA.RequestIDs, reqUnb.ID) {
			t.Fatalf("6318.1: task-bound session sA must not steal genuinely unbound reqUnb %d: %+v", reqUnb.ID, bA.RequestIDs)
		}
		// Push path (retryOrphanedDecisions) also hands reqA to sA.
		a.s.retryOrphanedDecisions(a.ctx)
		a.s.Wait()
		var deliveredA, deliveredUnb sql.NullInt64
		if err := a.s.db.R.QueryRow(`SELECT delivered_at FROM requests WHERE id = ?`, reqA.ID).Scan(&deliveredA); err != nil || !deliveredA.Valid {
			t.Fatalf("6318.1: retryOrphanedDecisions did not deliver reqA to same-task restart sA: %+v (%v)", deliveredA, err)
		}
		if err := a.s.db.R.QueryRow(`SELECT delivered_at FROM requests WHERE id = ?`, reqUnb.ID).Scan(&deliveredUnb); err != nil || deliveredUnb.Valid {
			t.Fatalf("6318.1: retryOrphanedDecisions unexpectedly delivered unbound reqUnb to task-bound sA: %+v (%v)", deliveredUnb, err)
		}
	})
}

// TestAudit6318_2_AndC12164_C12165_SupersededT3StageResolveAndReclaim proves:
//   - c12164: a bound T3 session that is both superseded and left_alone is not
//     returned by resolveLiveStageSession; the live head session wins and rebinds.
//   - 6318.2 / c12165: queueStageSessionMessage reclaims a stage prompt parked
//     on a superseded un-ended T3 session onto the newly resolved live session.
func TestAudit6318_2_AndC12164_C12165_SupersededT3StageResolveAndReclaim(t *testing.T) {
	t.Run("c12164 superseded and left_alone bound T3 session yields to live thread head", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		enableStructuredWake(t, a)
		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "c12164 stage"})
		if err != nil {
			t.Fatal(err)
		}
		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/c12164", "/work/c12164")
		if err != nil || len(runs) == 0 {
			t.Fatalf("StartStructuredWorkflow: %v", err)
		}
		nowMS := a.clockNow().UnixMilli()
		sOld := t3Session(t, a, "agy-c12164-old", "/work/c12164", "thr-c12164", iss.ID)
		execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ?, left_alone_at = ? WHERE id = ?`, nowMS-time.Hour.Milliseconds(), nowMS-time.Hour.Milliseconds(), sOld.Session)
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, sOld.Session, runs[0].ID)
		runs[0].SessionID = &sOld.Session

		// Newer live head on the same T3 thread (un-ended sOld is now superseded AND left_alone).
		sHead := t3Session(t, a, "agy-c12164-head", "/work/c12164", "thr-c12164", iss.ID)
		execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, nowMS, sHead.Session)

		resolved, err := a.s.resolveLiveStageSession(a.ctx, iss.Issue, runs[0])
		if err != nil || resolved == nil || resolved.ID != sHead.Session {
			t.Fatalf("c12164: resolveLiveStageSession = (%+v, %v), want live head %d (not superseded+left_alone %d)", resolved, err, sHead.Session, sOld.Session)
		}
		var bound int64
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM structured_stage_runs WHERE id = ?`, runs[0].ID).Scan(&bound); err != nil || bound != sHead.Session {
			t.Fatalf("c12164: stage session_id = %d (err=%v), want rebound to %d", bound, err, sHead.Session)
		}
	})

	t.Run("6318.2/c12165 queueStageSessionMessage reclaims prompt parked on superseded un-ended T3 session", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		enableStructuredWake(t, a)
		issA, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "6318.2 Task A"})
		if err != nil {
			t.Fatal(err)
		}
		issB, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "6318.2 Task B"})
		if err != nil {
			t.Fatal(err)
		}
		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, issA.Key, "", "feat/6318-2", "/work/6318-2")
		if err != nil || len(runs) == 0 {
			t.Fatalf("StartStructuredWorkflow: %v", err)
		}
		nowMS := a.clockNow().UnixMilli()
		sPrev := t3Session(t, a, "agy-6318-2-prev", "/work/6318-2", "thr-st-old", issA.ID)
		execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, nowMS-time.Hour.Milliseconds(), sPrev.Session)
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, sPrev.Session, runs[0].ID)
		runs[0].SessionID = &sPrev.Session

		// Newer open session on thr-st-old working issB supersedes un-ended sPrev.
		sCur := t3Session(t, a, "agy-6318-2-cur", "/work/6318-2", "thr-st-old", 0)
		execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, nowMS, sCur.Session)
		execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'antigravity', ?, ?)`, issB.ID, sCur.Session, nowMS)

		// First handoff parks stepKey on un-ended superseded sPrev.
		if ok := a.s.tryDeliverStageHandoff(a.ctx, a.p, issA.Issue, runs[0], len(runs), false); !ok {
			t.Fatal("6318.2: initial tryDeliverStageHandoff returned false")
		}
		stepKey := fmt.Sprintf("stage:%d:r%d:%s", runs[0].ID, runs[0].ReviewRound, runs[0].State)
		var parkedOn int64
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ? AND state = 'queued'`, stepKey).Scan(&parkedOn); err != nil || parkedOn != sPrev.Session {
			t.Fatalf("6318.2: expected parked message on sPrev=%d, got %d (%v)", sPrev.Session, parkedOn, err)
		}

		// Live successor on thr-st-new binds to issA; second tryDeliverStageHandoff
		// must rebind stage AND reclaim the parked message onto succ.
		succ := t3Session(t, a, "agy-6318-2-succ", "/work/6318-2-new", "thr-st-new", issA.ID)
		jobsBefore := len(a.jobs)
		if ok := a.s.tryDeliverStageHandoff(a.ctx, a.p, issA.Issue, runs[0], len(runs), false); !ok {
			t.Fatal("6318.2: second tryDeliverStageHandoff returned false")
		}
		a.s.Wait()
		var msgSess int64
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ?`, stepKey).Scan(&msgSess); err != nil || msgSess != succ.Session {
			t.Fatalf("6318.2/c12165: session_messages.session_id = %d (err=%v), want reclaimed onto succ=%d", msgSess, err, succ.Session)
		}
		if got := threadJobs(t, a, jobsBefore, "thr-st-new"); len(got) != 1 {
			t.Fatalf("6318.2/c12165: thr-st-new jobs = %v, want 1", got)
		}
	})
}

// TestC12232_PRMergeNotifyGenerationGuardPreventsStaleCloseSettlingRefreshedWatch
// proves c12232: refreshing a PR-merge subscription after a PR reopens strictly
// advances updated_at, and an earlier close handler cannot settle the refreshed
// watch when the PR state or subscription generation has moved on.
func TestC12232_PRMergeNotifyGenerationGuardPreventsStaleCloseSettlingRefreshedWatch(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.policy(MergePolicyInput{AutoMerge: ptr(false)})
	rn := se.runner(se.admin, "box", nil)
	if _, err := se.s.db.W.Exec(`UPDATE runners SET features = '["t3_message","tmux_message"]', last_seen_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), rn.ID); err != nil {
		t.Fatal(err)
	}
	ag := &Actor{User: se.admin.User, Agent: "google/antigravity"}
	sid := se.s.EnsureCLISessionWithDelivery(se.ctx, ag, "agy-c12232", "box", "antigravity", "/work/c12232", "gemini-4-neon", "high", "thr-c12232", "")
	ag.Session = sid

	prIn := testPR
	prIn.Number, prIn.HeadRef, prIn.HeadSHA, prIn.Title = 232, "feat-232", "2320001aaaa", "Reopened PR"
	se.pullHook("opened", prIn)
	pr := se.pr(232)
	sub1, err := se.s.SubscribePRMerge(se.ctx, ag, pr.ID, PRMergeNotifyInput{Note: "old note"})
	if err != nil {
		t.Fatal(err)
	}
	var gen1 int64
	if err := se.s.db.R.QueryRow(`SELECT updated_at FROM pr_merge_subscriptions WHERE id = ?`, sub1.ID).Scan(&gen1); err != nil {
		t.Fatal(err)
	}

	// Refresh at the exact same clock tick must strictly bump updated_at.
	sub2, err := se.s.SubscribePRMerge(se.ctx, ag, pr.ID, PRMergeNotifyInput{Note: "new note"})
	if err != nil {
		t.Fatal(err)
	}
	var gen2 int64
	if err := se.s.db.R.QueryRow(`SELECT updated_at FROM pr_merge_subscriptions WHERE id = ?`, sub2.ID).Scan(&gen2); err != nil {
		t.Fatal(err)
	}
	if gen2 <= gen1 {
		t.Fatalf("c12232: refresh did not strictly advance updated_at: gen1=%d gen2=%d", gen1, gen2)
	}

	// Simulate an in-flight close handler trying to settle gen1 after refresh:
	// the CAS predicate (state='waiting' AND updated_at=gen1) matches 0 rows.
	n, err := se.s.writeRows(se.ctx, `UPDATE pr_merge_subscriptions SET state = ?, fired_at = ?, updated_at = ?
		WHERE id = ? AND state = ? AND updated_at = ?`,
		PRMergeSubNotified, se.clockNow().UnixMilli(), se.clockNow().UnixMilli(), sub1.ID, PRMergeSubWaiting, gen1)
	if err != nil || n != 0 {
		t.Fatalf("c12232: stale generation update matched %d rows (err=%v), want 0", n, err)
	}

	// Simulate stale close event arriving after PR reopened (pull_requests.state='open').
	se.s.onPRMergeNotify(se.ctx, &Event{Kind: evPRStateEnded, Private: true, Data: map[string]any{"pr_id": pr.ID, "state": "closed"}})
	var st string
	if err := se.s.db.R.QueryRow(`SELECT state FROM pr_merge_subscriptions WHERE id = ?`, sub2.ID).Scan(&st); err != nil || st != PRMergeSubWaiting {
		t.Fatalf("c12232: refreshed watch state = %q (%v), want waiting", st, err)
	}

	// When PR actually merges later, the refreshed watch fires with the new note.
	prMerged := prIn
	prMerged.State, prMerged.MergeSHA = "merged", "deadbeef232"
	se.pullHook("closed", prMerged)
	if err := se.s.db.R.QueryRow(`SELECT state FROM pr_merge_subscriptions WHERE id = ?`, sub2.ID).Scan(&st); err != nil || st != PRMergeSubNotified {
		t.Fatalf("c12232: after real merge, state = %q (%v), want notified", st, err)
	}
	var raw string
	if err := se.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE kind = ? ORDER BY id DESC LIMIT 1`, JobMessage).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, "new note") || strings.Contains(raw, "old note") {
		t.Fatalf("c12232: merge wakeup body used wrong note: %s", raw)
	}
}

// TestC12233_CheckArmedHeadsAdvancesPast30FailedPRRefreshes proves c12233:
// 30 older subscribed PRs whose forge GetPR fails repeatedly cannot starve
// later healthy subscribed PRs from reconciliation.
func TestC12233_CheckArmedHeadsAdvancesPast30FailedPRRefreshes(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.policy(MergePolicyInput{AutoMerge: ptr(false)})
	rn := se.runner(se.admin, "box", nil)
	if _, err := se.s.db.W.Exec(`UPDATE runners SET features = '["t3_message","tmux_message"]', last_seen_at = ? WHERE id = ?`, se.clockNow().UnixMilli(), rn.ID); err != nil {
		t.Fatal(err)
	}
	ag := &Actor{User: se.admin.User, Agent: "google/antigravity"}
	sid := se.s.EnsureCLISessionWithDelivery(se.ctx, ag, "agy-c12233", "box", "antigravity", "/work/c12233", "gemini-4-neon", "high", "thr-c12233", "")
	ag.Session = sid

	staleMS := se.clockNow().Add(-2 * armedReconcileEvery).UnixMilli()
	expiresMS := se.clockNow().Add(prMergeSubTTL).UnixMilli()
	var pr31ID int64
	for n := 1; n <= prMergeReconcileMax+1; n++ {
		res, err := se.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, url, state, title, head_ref, head_sha, base_ref, created_at, updated_at)
			VALUES (?, 'me/app', ?, ?, 'open', ?, ?, ?, 'main', ?, ?)`,
			se.f.ID, n, fmt.Sprintf("https://git.example.com/me/app/pulls/%d", n), fmt.Sprintf("PR %d", n),
			fmt.Sprintf("feat-%d", n), fmt.Sprintf("sha%04d", n), staleMS, staleMS)
		if err != nil {
			t.Fatal(err)
		}
		prID, _ := res.LastInsertId()
		if n == prMergeReconcileMax+1 {
			pr31ID = prID
		}
		if _, err := se.s.db.W.Exec(`INSERT INTO pr_merge_subscriptions(pr_id, session_id, user_id, t3_thread_id, note, state, created_at, updated_at, expires_at)
			VALUES (?, ?, ?, 'thr-c12233', ?, ?, ?, ?, ?)`,
			prID, sid, se.admin.ID(), fmt.Sprintf("watch %d", n), PRMergeSubWaiting, staleMS, staleMS, expiresMS); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	seenNums := map[int]int{}
	origForges := se.s.Forges
	se.s.Forges = hookGetPRForge{
		ForgeClient: origForges,
		ForgePRs:    origForges.(ForgePRs),
		onGetPR: func(ctx context.Context, fg *Forge, repo string, number int) (*ForgePR, error) {
			mu.Lock()
			seenNums[number]++
			mu.Unlock()
			if number <= prMergeReconcileMax {
				return nil, errors.New("forge 502")
			}
			return &ForgePR{
				Number:   number,
				URL:      fmt.Sprintf("https://git.example.com/me/app/pulls/%d", number),
				State:    "merged",
				Title:    "PR 31",
				HeadRef:  "feat-31",
				HeadSHA:  "sha0031",
				BaseRef:  "main",
				MergeSHA: "merged31abc",
			}, nil
		},
	}

	// Pass 1 processes PRs 1..30 (all fail GetPR) and advances cursor past 30.
	se.s.CheckArmedHeads(se.ctx)
	// Pass 2 starts past 30 and reaches PR 31!
	se.s.CheckArmedHeads(se.ctx)
	se.s.Wait()

	mu.Lock()
	got31 := seenNums[prMergeReconcileMax+1]
	mu.Unlock()
	if got31 != 1 {
		t.Fatalf("c12233: PR #%d GetPR calls = %d, want 1 (starved by 30 failing PRs)", prMergeReconcileMax+1, got31)
	}
	var prState, subState string
	if err := se.s.db.R.QueryRow(`SELECT state FROM pull_requests WHERE id = ?`, pr31ID).Scan(&prState); err != nil || prState != "merged" {
		t.Fatalf("c12233: PR #31 state = %q (%v), want merged", prState, err)
	}
	if err := se.s.db.R.QueryRow(`SELECT state FROM pr_merge_subscriptions WHERE pr_id = ?`, pr31ID).Scan(&subState); err != nil || subState != PRMergeSubNotified {
		t.Fatalf("c12233: PR #31 subscription state = %q (%v), want notified", subState, err)
	}
}

// TestC12234_AndC12238_RequestDecisionVersionGuardsClaimAndRehome proves:
//   - c12234: tryTellDecision claims only the loaded (state, decided_at) version.
//   - c12238: threadWakeupCurrent and delivery readers reject obsolete
//     request:<id>:decided:<oldTS> messages after RunCell reopens/re-decides.
func TestC12234_AndC12238_RequestDecisionVersionGuardsClaimAndRehome(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Cmd rerun version"})
	if err != nil {
		t.Fatal(err)
	}
	sOld := t3Session(t, a, "agy-c12238-old", "/work/c12238", "thr-c12238", iss.ID)
	req, _, err := a.s.CreateRequest(a.ctx, sOld, RequestInput{
		Kind: RequestCommand, Project: a.p.Key, Issue: iss.Key, Title: "Run cmd", Cells: []CellInput{{Command: "echo fail"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	endWake(t, a, sOld.Session)

	// Fail #1 at T1; queue a versioned request:<id>:decided:<T1> wakeup on sOld.
	if !a.s.returnFailedRun(a.ctx, req.ID, sql.NullInt64{Int64: a.admin.ID(), Valid: true}, 1) {
		t.Fatal("first returnFailedRun returned false")
	}
	var t1 int64
	if err := a.s.db.R.QueryRow(`SELECT decided_at FROM requests WHERE id = ?`, req.ID).Scan(&t1); err != nil {
		t.Fatal(err)
	}
	keyT1 := fmt.Sprintf("request:%d:decided:%d", req.ID, t1)
	if _, err := a.s.queueMessage(a.ctx, sOld.Session, "Failed with exit 1", keyT1, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	// Person reruns the command (RunCell reopens request and clears decided_at).
	a.setClock(a.clockNow().Add(5 * time.Second))
	execWake(t, a, `UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli())
	if _, err := a.s.RunCell(a.ctx, a.admin, req.Ref, 1, ""); err != nil {
		t.Fatalf("RunCell rerun: %v", err)
	}

	// Plain "request:<id>" resource/access check stays true while versioned keyT1 is false.
	okPlain, _, err := a.s.threadWakeupCurrent(a.ctx, a.admin.ID(), fmt.Sprintf("request:%d", req.ID))
	if err != nil || !okPlain {
		t.Fatalf("c12238: plain request:<id> check = (%v, %v), want (true, nil)", okPlain, err)
	}
	okT1, _, err := a.s.threadWakeupCurrent(a.ctx, a.admin.ID(), keyT1)
	if err != nil || okT1 {
		t.Fatalf("c12238: reopened request versioned keyT1 = (%v, %v), want (false, nil)", okT1, err)
	}

	// Reconnecting thr-c12238 must cancel stale keyT1 instead of delivering it.
	sNew := t3Session(t, a, "agy-c12238-new", "/work/c12238-2", "thr-c12238", iss.ID)
	jobsBefore := len(a.jobs)
	a.s.rehomeThreadWakeups(a.ctx)
	a.s.Wait()
	if got := threadJobs(t, a, jobsBefore, "thr-c12238"); len(got) != 0 {
		t.Fatalf("c12238: stale T1 decision delivered on reconnect: %v", got)
	}
	var msgState string
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, keyT1).Scan(&msgState); err != nil || msgState != "cancelled" {
		t.Fatalf("c12238: stale keyT1 message state = %q (%v), want cancelled", msgState, err)
	}

	// Fail #2 at T2: a stale T1 claim cannot claim T2, while real tryTellDecision delivers T2.
	a.setClock(a.clockNow().Add(5 * time.Second))
	execWake(t, a, `UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli())
	if !a.s.returnFailedRun(a.ctx, req.ID, sql.NullInt64{Int64: a.admin.ID(), Valid: true}, 2) {
		t.Fatal("second returnFailedRun returned false")
	}
	var t2 int64
	if err := a.s.db.R.QueryRow(`SELECT decided_at FROM requests WHERE id = ?`, req.ID).Scan(&t2); err != nil || t2 == t1 {
		t.Fatalf("expected distinct t2 != t1: t1=%d t2=%d (%v)", t1, t2, err)
	}
	// Reset delivered_at NULL to prove stale-T1 CAS fails against T2.
	execWake(t, a, `UPDATE requests SET delivered_at = NULL WHERE id = ?`, req.ID)
	n, err := a.s.writeRows(a.ctx, `UPDATE requests SET delivered_at = ?, batch_until = NULL
		WHERE id = ? AND delivered_at IS NULL AND state = ? AND decided_at = ?`,
		a.clockNow().UnixMilli(), req.ID, RequestFailed, t1)
	if err != nil || n != 0 {
		t.Fatalf("c12234: stale T1 claim matched %d rows (err=%v), want 0", n, err)
	}
	// Same-session delivery reader also cancels an obsolete queued T1 message when T2 is current.
	keyT1Again := fmt.Sprintf("request:%d:decided:%d:dup", req.ID, t1)
	if _, err := a.s.queueMessage(a.ctx, sNew.Session, "Stale exit 1", keyT1Again, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	b, err := a.s.SessionBundle(a.ctx, sNew)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.Text, "Stale exit 1") {
		t.Fatalf("c12238: SessionBundle delivered stale T1 message when T2 is current: %q", b.Text)
	}
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, keyT1Again).Scan(&msgState); err != nil || msgState != "cancelled" {
		t.Fatalf("c12238: stale same-session T1 message state = %q (%v), want cancelled", msgState, err)
	}
}

// TestC12235_StageDeliveryRetryPreservesNewOwnerAfterTakeover proves c12235:
// a delayed retry holding an old stage snapshot reloads current stage ownership
// from structured_stage_runs and never overwrites a new collaborator's binding.
func TestC12235_StageDeliveryRetryPreservesNewOwnerAfterTakeover(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	enableStructuredWake(t, a)
	collab := a.user("collab-c12235", false)
	if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	rnCollab := a.runner(collab, "box-collab", nil)
	execWake(t, a, `UPDATE runners SET features = '["t3_message","tmux_message"]', last_seen_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), rnCollab.ID)

	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "c12235 takeover"})
	if err != nil {
		t.Fatal(err)
	}
	runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/c12235", "/work/c12235")
	if err != nil || len(runs) == 0 {
		t.Fatalf("StartStructuredWorkflow: %v", err)
	}

	// Original admin session ends, and admin starts a live successor on the issue.
	sOrig := t3Session(t, a, "agy-c12235-orig", "/work/c12235", "thr-c12235-orig", iss.ID)
	execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, sOrig.Session, runs[0].ID)
	runs[0].SessionID = &sOrig.Session
	staleSnapshot := runs[0] // snapshot captured before takeover
	endWake(t, a, sOrig.Session)
	sOrigSucc := t3Session(t, a, "agy-c12235-succ", "/work/c12235", "thr-c12235-orig", iss.ID)

	// Collaborator takes over the stage in the same state and review_round.
	collabAg := &Actor{User: collab.User, Agent: "google/antigravity"}
	sCollabID := a.s.EnsureCLISessionWithDelivery(a.ctx, collabAg, "agy-c12235-collab", "box-collab", "antigravity", "/work/c12235-c", "gemini-4-neon", "high", "thr-c12235-collab", "")
	execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, sCollabID)
	execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, sCollabID, runs[0].ID)

	// Delayed retry runs with staleSnapshot (still pointing at sOrig):
	// it must reload sCollabID, preserve ownership, and deliver to thr-c12235-collab.
	jobsBefore := len(a.jobs)
	if ok := a.s.tryDeliverStageHandoff(a.ctx, a.p, iss.Issue, staleSnapshot, len(runs), false); !ok {
		t.Fatal("c12235: tryDeliverStageHandoff returned false")
	}
	a.s.Wait()

	var bound int64
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM structured_stage_runs WHERE id = ?`, runs[0].ID).Scan(&bound); err != nil || bound != sCollabID {
		t.Fatalf("c12235: stage session_id = %d (err=%v), want preserved sCollab=%d (not admin successor %d)", bound, err, sCollabID, sOrigSucc.Session)
	}
	if got := threadJobs(t, a, jobsBefore, "thr-c12235-orig"); len(got) != 0 {
		t.Fatalf("c12235: stale retry woke former owner's successor: %v", got)
	}
	if got := threadJobs(t, a, jobsBefore, "thr-c12235-collab"); len(got) != 1 {
		t.Fatalf("c12235: current owner thr-c12235-collab jobs = %v, want 1", got)
	}
}

// TestC12236_ReleaseSafetyScreenEmitsProjectUpdatedOnDoneIssueWithoutWakeup
// proves c12236: releasing a stored hold on a done issue still emits
// EvProjectUpdated (for connected UI invalidation) with empty Field and 0 agent
// wakeups.
func TestC12236_ReleaseSafetyScreenEmitsProjectUpdatedOnDoneIssueWithoutWakeup(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	writer := agentActor(a.admin, "google/antigravity")
	iss, err := a.s.CreateIssue(a.ctx, writer, IssueInput{
		Project:     a.p.Key,
		Title:       "Done held issue",
		Description: "Run `sudo systemctl restart openllms` on production host.",
	})
	if err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	det, err := a.s.GetIssue(a.ctx, a.admin, iss.Key)
	if err != nil || det.Safety == nil || det.Safety.Verdict != SafetyHold {
		t.Fatalf("expected SafetyHold: %+v (%v)", det.Safety, err)
	}
	t3Session(t, a, "agy-c12236", "/work/c12236", "thr-c12236", iss.ID)

	// Move issue to a Done status.
	var doneStatusID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM statuses WHERE project_id = ? AND category = ? LIMIT 1`, a.p.ID, CatDone).Scan(&doneStatusID); err != nil {
		t.Fatal(err)
	}
	execWake(t, a, `UPDATE issues SET status_id = ? WHERE id = ?`, doneStatusID, iss.ID)

	sub := a.s.Hub.Subscribe(a.admin.ID())
	defer a.s.Hub.Unsubscribe(sub)
	jobsBefore := len(a.jobs)
	released, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, iss.Key, det.Safety.Hash)
	if err != nil || !released {
		t.Fatalf("ReleaseSafetyScreen = (%v, %v), want (true, nil)", released, err)
	}
	a.s.Wait()

	// Must emit EvProjectUpdated with empty Field (no safety_released wakeup).
	sawProjUpdate := false
	for {
		select {
		case ev := <-sub.C:
			if ev != nil && ev.Kind == EvProjectUpdated && ev.IssueID == iss.ID {
				sawProjUpdate = true
				if ev.Field != "" {
					t.Fatalf("c12236: done issue release emitted Field=%q, want empty", ev.Field)
				}
			}
		default:
			goto doneDrain
		}
	}
doneDrain:
	if !sawProjUpdate {
		t.Fatalf("c12236: ReleaseSafetyScreen on done issue suppressed EvProjectUpdated")
	}
	if got := threadJobs(t, a, jobsBefore, "thr-c12236"); len(got) != 0 {
		t.Fatalf("c12236: done issue release woke agent: %v", got)
	}
}

// TestC12237_SafetyReleaseQueuedNoticeCancelledWhenTaskReHeldBeforeDelivery
// proves c12237: if a task becomes safety-blocked again while a safety_release:
// notice is queued on a session, all delivery readers (postToSession,
// SessionPulse/SessionBundle, and SessionHook) cancel the obsolete notice
// instead of telling the agent to proceed.
func TestC12237_SafetyReleaseQueuedNoticeCancelledWhenTaskReHeldBeforeDelivery(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	writer := agentActor(a.admin, "google/antigravity")
	iss, err := a.s.CreateIssue(a.ctx, writer, IssueInput{
		Project:     a.p.Key,
		Title:       "Re-held safety wakeup",
		Description: "Run `sudo systemctl restart openllms` on production host.",
	})
	if err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	det, err := a.s.GetIssue(a.ctx, a.admin, iss.Key)
	if err != nil || det.Safety == nil || det.Safety.Verdict != SafetyHold {
		t.Fatalf("expected SafetyHold: %+v (%v)", det.Safety, err)
	}

	// Release safety hold while runner is offline so safety_release: stays queued.
	execWake(t, a, `UPDATE runners SET last_seen_at = 0 WHERE name = 'box'`)
	sT3 := t3Session(t, a, "agy-c12237", "/work/c12237", "thr-c12237", iss.ID)
	agCLI := agentActor(a.admin, "openai/codex")
	sCLIID := a.s.EnsureCLISessionWithDelivery(a.ctx, agCLI, "codex-c12237", "box", "codex", "/work/c12237-cli", "gpt-5", "high", "", "")
	execWake(t, a, `UPDATE agent_sessions SET issue_id = ?, state = ? WHERE id = ?`, iss.ID, SessionIdle, sCLIID)
	sCLI := *agCLI
	sCLI.Session, sCLI.SessionMachine = sCLIID, "box"

	if released, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, iss.Key, det.Safety.Hash); err != nil || !released {
		t.Fatalf("ReleaseSafetyScreen: %v %v", released, err)
	}
	a.s.Wait()

	// Also queue a safety_release: notice on a second CLI session for the hook path.
	sHookID := a.s.EnsureCLISessionWithDelivery(a.ctx, agCLI, "codex-c12237-hook", "box", "codex", "/work/c12237-hook", "gpt-5", "high", "", "")
	if _, err := a.s.queueMessage(a.ctx, sHookID, "Released. You can proceed with the task.", fmt.Sprintf("safety_release:%d:%d:hook", iss.ID, sHookID), messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	// Task becomes safety-held again before any reader delivers the queued notices.
	if _, err := a.s.AddComment(a.ctx, writer, iss.Key, "Also run `sudo rm -rf /var/lib/prod` now."); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	det2, err := a.s.GetIssue(a.ctx, a.admin, iss.Key)
	if err != nil || !safetyBlocks(det2.Safety) {
		t.Fatalf("expected issue re-held after agent comment: %+v (%v)", det2.Safety, err)
	}

	// 1. Push reader (postToSession / repostQueuedNews) must cancel and send 0 jobs.
	execWake(t, a, `UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli())
	jobsBefore := len(a.jobs)
	a.s.postToSession(a.ctx, sT3.Session, true)
	if got := threadJobs(t, a, jobsBefore, "thr-c12237"); len(got) != 0 {
		t.Fatalf("c12237: postToSession delivered obsolete safety_release while task is held: %v", got)
	}
	var stT3 string
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key LIKE 'safety_release:%'`, sT3.Session).Scan(&stT3); err != nil || stT3 != "cancelled" {
		t.Fatalf("c12237: sT3 safety_release state = %q (%v), want cancelled", stT3, err)
	}

	// 2. Pulse & SessionBundle must not surface or deliver it, and SessionBundle cancels it.
	if pending := a.s.pendingSessionsForMachine(a.ctx, &sCLI, "box", []string{"codex-c12237"}, false); len(pending) != 0 {
		t.Fatalf("c12237: SessionPulse flagged stale safety_release: %v", pending)
	}
	b, err := a.s.SessionBundle(a.ctx, &sCLI)
	if err != nil {
		t.Fatal(err)
	}
	if !b.Empty() {
		t.Fatalf("c12237: SessionBundle delivered obsolete safety_release: %+v", b)
	}
	var stCLI string
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key LIKE 'safety_release:%'`, sCLIID).Scan(&stCLI); err != nil || stCLI != "cancelled" {
		t.Fatalf("c12237: sCLI safety_release state = %q (%v), want cancelled", stCLI, err)
	}

	// 3. Hook reader (SessionHook UserPromptSubmit) must cancel and deliver 0 messages.
	hookRes, err := a.s.SessionHook(a.ctx, agCLI, []HookEvent{{
		Machine: "box", SessionID: "codex-c12237-hook", CLI: "codex", Cwd: "/work/c12237-hook",
		Event: "UserPromptSubmit", Prompt: "continue",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(hookRes.Messages) != 0 {
		t.Fatalf("c12237: UserPromptSubmit delivered obsolete safety_release: %+v", hookRes.Messages)
	}
	var stHook string
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key LIKE 'safety_release:%'`, sHookID).Scan(&stHook); err != nil || stHook != "cancelled" {
		t.Fatalf("c12237: sHook safety_release state = %q (%v), want cancelled", stHook, err)
	}
}

// TestC12241_StageTakeoverCancelsFormerOwnerRehomeAndDelivery proves c12241
// across every stage delivery, parking, rehoming, and queued-reader path:
//  1. Rehoming a parked stage prompt on T3 reconnect or worktree restart
//     cancels the former owner's prompt instead of waking them when another
//     session now owns the stage.
//  2. Delivery readers (postToSession, SessionBundle, SessionHook, shipNewsNow)
//     cancel a queued stage prompt whose active stage was taken over.
//  3. After takeover + unbind (session_id = NULL, reflexion_json updated in DB),
//     a delayed retry holding a stale pre-takeover snapshot reloads DB
//     reflexion_json and never falls back to the former owner.
func TestC12241_StageTakeoverCancelsFormerOwnerRehomeAndDelivery(t *testing.T) {
	t.Run("parked stage prompt cancelled on T3 reconnect after takeover", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		enableStructuredWake(t, a)
		collab := a.user("collab-c12241-t3", false)
		if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "c12241 t3 rehome"})
		if err != nil {
			t.Fatal(err)
		}
		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/c12241-t3", "/work/c12241-t3")
		if err != nil || len(runs) == 0 {
			t.Fatalf("StartStructuredWorkflow: %v", err)
		}
		sOrig := t3Session(t, a, "agy-c12241-orig", "/work/c12241-t3", "thr-c12241-orig", iss.ID)
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, sOrig.Session, runs[0].ID)
		endWake(t, a, sOrig.Session)
		stepKey := fmt.Sprintf("stage:%d:r%d:%s", runs[0].ID, runs[0].ReviewRound, runs[0].State)
		if _, err := a.s.queueMessage(a.ctx, sOrig.Session, "Stage prompt for former owner", stepKey, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}

		// Collaborator takes over the stage in the same state and review_round.
		collabAg := &Actor{User: collab.User, Agent: "google/antigravity"}
		sCollabID := a.s.EnsureCLISessionWithDelivery(a.ctx, collabAg, "agy-c12241-collab", "box", "antigravity", "/work/c12241-c", "gemini-4-neon", "high", "thr-c12241-collab", "")
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, sCollabID)
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, sCollabID, runs[0].ID)

		// Former owner reconnects on the same T3 thread; rehomeThreadWakeups must
		// cancel the parked stage prompt rather than delivering it to sOrigSucc.
		jobsBefore := len(a.jobs)
		sOrigSucc := t3Session(t, a, "agy-c12241-succ", "/work/c12241-t3", "thr-c12241-orig", iss.ID)
		a.s.rehomeThreadWakeups(a.ctx)
		a.s.Wait()

		var state string
		var msgSess int64
		if err := a.s.db.R.QueryRow(`SELECT session_id, state FROM session_messages WHERE step_key = ?`, stepKey).Scan(&msgSess, &state); err != nil {
			t.Fatal(err)
		}
		if state != "cancelled" || msgSess == sOrigSucc.Session {
			t.Fatalf("c12241: parked stage prompt after takeover got (session=%d, state=%q), want cancelled on orig (not moved to %d)", msgSess, state, sOrigSucc.Session)
		}
		if got := threadJobs(t, a, jobsBefore, "thr-c12241-orig"); len(got) != 0 {
			t.Fatalf("c12241: rehome woke former owner's T3 thread: %v", got)
		}
		var bound int64
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM structured_stage_runs WHERE id = ?`, runs[0].ID).Scan(&bound); err != nil || bound != sCollabID {
			t.Fatalf("c12241: stage session_id = %d (%v), want preserved sCollab=%d", bound, err, sCollabID)
		}
	})

	t.Run("parked stage prompt cancelled on worktree restart after takeover", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		enableStructuredWake(t, a)
		collab := a.user("collab-c12241-wt", false)
		if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "c12241 worktree rehome"})
		if err != nil {
			t.Fatal(err)
		}
		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/c12241-wt", "/work/c12241-wt")
		if err != nil || len(runs) == 0 {
			t.Fatalf("StartStructuredWorkflow: %v", err)
		}
		agCLI := agentActor(a.admin, "anthropic/claude")
		origRes, err := a.s.SessionHook(a.ctx, agCLI, []HookEvent{{
			Machine: "box", SessionID: "cl-c12241-orig", CLI: "claude", Cwd: "/work/c12241-wt",
			Event: "SessionStart",
		}})
		if err != nil || origRes.Session == 0 {
			t.Fatalf("orig SessionStart: %+v (%v)", origRes, err)
		}
		sOrigID := origRes.Session
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, sOrigID)
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, sOrigID, runs[0].ID)
		endWake(t, a, sOrigID)
		stepKey := fmt.Sprintf("stage:%d:r%d:%s", runs[0].ID, runs[0].ReviewRound, runs[0].State)
		if _, err := a.s.queueMessage(a.ctx, sOrigID, "Stage prompt for former owner", stepKey, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}

		// Collaborator takes over the stage.
		collabAg := &Actor{User: collab.User, Agent: "anthropic/claude"}
		collabRes, err := a.s.SessionHook(a.ctx, collabAg, []HookEvent{{
			Machine: "box", SessionID: "cl-c12241-collab", CLI: "claude", Cwd: "/work/c12241-c",
			Event: "SessionStart",
		}})
		if err != nil || collabRes.Session == 0 {
			t.Fatalf("collab SessionStart: %+v (%v)", collabRes, err)
		}
		sCollabID := collabRes.Session
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, sCollabID, runs[0].ID)

		// Former owner starts a fresh session in the same worktree.
		hookRes, err := a.s.SessionHook(a.ctx, agCLI, []HookEvent{{
			Machine: "box", SessionID: "cl-c12241-succ", CLI: "claude", Cwd: "/work/c12241-wt",
			Event: "SessionStart",
		}})
		if err != nil {
			t.Fatal(err)
		}
		if len(hookRes.Messages) != 0 {
			t.Fatalf("c12241: worktree SessionStart delivered taken-over stage prompt: %+v", hookRes.Messages)
		}
		var state string
		if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, stepKey).Scan(&state); err != nil || state != "cancelled" {
			t.Fatalf("c12241: parked stage prompt state = %q (%v), want cancelled", state, err)
		}
	})

	t.Run("queued stage prompt on former owner cancelled across delivery readers after takeover", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		enableStructuredWake(t, a)
		collab := a.user("collab-c12241-readers", false)
		if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "c12241 readers"})
		if err != nil {
			t.Fatal(err)
		}
		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/c12241-readers", "/work/c12241-r")
		if err != nil || len(runs) == 0 {
			t.Fatalf("StartStructuredWorkflow: %v", err)
		}
		agCLI := agentActor(a.admin, "openai/codex")
		sT3 := t3Session(t, a, "agy-c12241-r-t3", "/work/c12241-r1", "thr-c12241-r", iss.ID)
		sCLIID := a.s.EnsureCLISessionWithDelivery(a.ctx, agCLI, "codex-c12241-bundle", "box", "codex", "/work/c12241-r2", "gpt-5", "high", "", "")
		sHookID := a.s.EnsureCLISessionWithDelivery(a.ctx, agCLI, "codex-c12241-hook", "box", "codex", "/work/c12241-r3", "gpt-5", "high", "", "")
		sShipID := a.s.EnsureCLISessionWithDelivery(a.ctx, agCLI, "codex-c12241-ship", "box", "codex", "/work/c12241-r4", "gpt-5", "high", "", "")
		sCLI := *agCLI
		sCLI.Session, sCLI.SessionMachine = sCLIID, "box"

		// Collaborator owns the active stage.
		collabAg := &Actor{User: collab.User, Agent: "google/antigravity"}
		sCollabID := a.s.EnsureCLISessionWithDelivery(a.ctx, collabAg, "agy-c12241-r-collab", "box", "antigravity", "/work/c12241-rc", "gemini-4-neon", "high", "thr-c12241-rc", "")
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, sCollabID, runs[0].ID)

		stepKey := fmt.Sprintf("stage:%d:r%d:%s", runs[0].ID, runs[0].ReviewRound, runs[0].State)
		requeueOn := func(sid int64) {
			execWake(t, a, `DELETE FROM session_messages WHERE step_key = ?`, stepKey)
			execWake(t, a, `INSERT INTO session_messages(session_id, body, step_key, created_at, passive, agent) VALUES (?, 'Stale stage prompt', ?, ?, 0, '')`,
				sid, stepKey, a.clockNow().UnixMilli())
		}
		assertCancelled := func(name string, sid int64) {
			t.Helper()
			var st string
			if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key = ?`, sid, stepKey).Scan(&st); err != nil || st != "cancelled" {
				t.Fatalf("c12241: %s stage prompt state = %q (%v), want cancelled", name, st, err)
			}
		}

		// 1. postToSession cancels and sends 0 jobs.
		requeueOn(sT3.Session)
		jobsBefore := len(a.jobs)
		a.s.postToSession(a.ctx, sT3.Session, true)
		if got := threadJobs(t, a, jobsBefore, "thr-c12241-r"); len(got) != 0 {
			t.Fatalf("c12241: postToSession delivered taken-over stage prompt: %v", got)
		}
		assertCancelled("t3", sT3.Session)

		// 2. SessionBundle cancels and returns empty.
		requeueOn(sCLIID)
		b, err := a.s.SessionBundle(a.ctx, &sCLI)
		if err != nil {
			t.Fatal(err)
		}
		if !b.Empty() {
			t.Fatalf("c12241: SessionBundle delivered taken-over stage prompt: %+v", b)
		}
		assertCancelled("bundle", sCLIID)

		// 3. SessionHook cancels and returns 0 messages.
		requeueOn(sHookID)
		hookRes, err := a.s.SessionHook(a.ctx, agCLI, []HookEvent{{
			Machine: "box", SessionID: "codex-c12241-hook", CLI: "codex", Cwd: "/work/c12241-r3",
			Event: "UserPromptSubmit", Prompt: "continue",
		}})
		if err != nil {
			t.Fatal(err)
		}
		if len(hookRes.Messages) != 0 {
			t.Fatalf("c12241: SessionHook delivered taken-over stage prompt: %+v", hookRes.Messages)
		}
		assertCancelled("hook", sHookID)

		// 4. shipNewsNowFor cancels and does not return stale stage prompt.
		requeueOn(sShipID)
		sn, err := a.s.shipNewsNowFor(a.ctx, sShipID, iss.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		if sn != nil && sn.Outcome == ShipNewsFindings {
			t.Fatalf("c12241: shipNewsNowFor delivered taken-over stage prompt: %+v", sn)
		}
		assertCancelled("ship", sShipID)
	})

	t.Run("takeover then unbind reloads DB reflexion_json so stale retry never falls back to former owner", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		enableStructuredWake(t, a)
		collab := a.user("collab-c12241-ref", false)
		if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		rnCollab := a.runner(collab, "box-collab", nil)
		execWake(t, a, `UPDATE runners SET features = '["t3_message","tmux_message"]', last_seen_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), rnCollab.ID)

		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "c12241 unbind reflexion"})
		if err != nil {
			t.Fatal(err)
		}
		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/c12241-ref", "/work/c12241-ref")
		if err != nil || len(runs) == 0 {
			t.Fatalf("StartStructuredWorkflow: %v", err)
		}

		// Original admin session ends; capture stale snapshot containing admin's session & Reflexion.
		sOrig := t3Session(t, a, "agy-c12241-ref-orig", "/work/c12241-ref", "thr-c12241-ref-orig", iss.ID)
		staleSnapshot := runs[0]
		staleSnapshot.State = stages.StateRevising
		staleSnapshot.SessionID = &sOrig.Session
		staleSnapshot.Reflexion = []stages.ReflexionEntry{{Kind: stages.ReflexionKindSessionOwner, AuthorSession: sOrig.Session}}
		endWake(t, a, sOrig.Session)
		// Admin starts a live successor on the same T3 thread (inherits iss.ID).
		_ = t3Session(t, a, "agy-c12241-ref-orig-succ", "/work/c12241-ref-other", "thr-c12241-ref-orig", 0)

		// Collaborator takes over while the stage is reviewing, then unbinds
		// (UnbindSession records collab in DB reflexion_json and clears
		// session_id = NULL), and review returns the stage to revising.
		collabAg := &Actor{User: collab.User, Agent: "google/antigravity"}
		sCollabID := a.s.EnsureCLISessionWithDelivery(a.ctx, collabAg, "agy-c12241-ref-c1", "box-collab", "antigravity", "/work/c12241-rc", "gemini-4-neon", "high", "thr-c12241-ref-collab", "")
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ?, state = ? WHERE id = ?`, sCollabID, stages.StateReviewing, runs[0].ID)
		if err := a.s.stages.UnbindSession(a.ctx, SystemActor(), iss.ID, sCollabID); err != nil {
			t.Fatal(err)
		}
		execWake(t, a, `UPDATE structured_stage_runs SET state = ? WHERE id = ?`, stages.StateRevising, runs[0].ID)
		endWake(t, a, sCollabID)
		// Collaborator reconnects on their T3 thread.
		sCollabSuccID := a.s.EnsureCLISessionWithDelivery(a.ctx, collabAg, "agy-c12241-ref-c2", "box-collab", "antigravity", "/work/c12241-rc", "gemini-4-neon", "high", "thr-c12241-ref-collab", "")

		jobsBefore := len(a.jobs)
		if ok := a.s.tryDeliverStageHandoff(a.ctx, a.p, iss.Issue, staleSnapshot, len(runs), true); !ok {
			t.Fatal("c12241: tryDeliverStageHandoff returned false")
		}
		a.s.Wait()

		var bound int64
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM structured_stage_runs WHERE id = ?`, runs[0].ID).Scan(&bound); err != nil || bound != sCollabSuccID {
			t.Fatalf("c12241: rebound session_id = %d (%v), want collab successor %d", bound, err, sCollabSuccID)
		}
		if got := threadJobs(t, a, jobsBefore, "thr-c12241-ref-orig"); len(got) != 0 {
			t.Fatalf("c12241: stale Reflexion snapshot woke former owner: %v", got)
		}
		if got := threadJobs(t, a, jobsBefore, "thr-c12241-ref-collab"); len(got) != 1 {
			t.Fatalf("c12241: collab successor jobs = %v, want 1", got)
		}
	})
}

// TestC12243_QueuedWakeupsRecheckedInFirstWakeTakeBatchedAndWarm proves c12243
// on the remaining delivery/pull/warm paths: Stop overflow (firstWake),
// pull-batched news (takeBatched), and keep-warm cancellation
// (cancelEndedBatchedNews) all cancel re-held safety_release: notices rather
// than delivering them while the task is held again.
func TestC12243_QueuedWakeupsRecheckedInFirstWakeTakeBatchedAndWarm(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	writer := agentActor(a.admin, "google/antigravity")
	iss, err := a.s.CreateIssue(a.ctx, writer, IssueInput{
		Project:     a.p.Key,
		Title:       "Re-held safety wakeup extra readers",
		Description: "Run `sudo systemctl restart openllms` on production host.",
	})
	if err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	det, err := a.s.GetIssue(a.ctx, a.admin, iss.Key)
	if err != nil || det.Safety == nil || det.Safety.Verdict != SafetyHold {
		t.Fatalf("expected SafetyHold: %+v (%v)", det.Safety, err)
	}
	if released, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, iss.Key, det.Safety.Hash); err != nil || !released {
		t.Fatalf("ReleaseSafetyScreen: %v %v", released, err)
	}
	a.s.Wait()

	agCLI := agentActor(a.admin, "anthropic/claude")
	startClaude := func(cliID, cwd string) int64 {
		t.Helper()
		res, err := a.s.SessionHook(a.ctx, agCLI, []HookEvent{{
			Machine: "box", SessionID: cliID, CLI: "claude", Cwd: cwd,
			Event: "SessionStart",
		}})
		if err != nil || res.Session == 0 {
			t.Fatalf("SessionStart %s: %+v (%v)", cliID, res, err)
		}
		return res.Session
	}
	sStopID := startClaude("cl-c12243-stop", "/work/c12243-stop")
	sBatchID := startClaude("cl-c12243-batch", "/work/c12243-batch")
	sWarmID := startClaude("cl-c12243-warm", "/work/c12243-warm")
	execWake(t, a, `UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionIdle, sWarmID)

	// Queue > hookTakeMax (20) passive rows before the safety_release: row so
	// Stop hits firstWake overflow scanning.
	for i := 0; i < hookTakeMax+5; i++ {
		if _, err := a.s.queueMessage(a.ctx, sStopID, fmt.Sprintf("FYI passive %d", i), fmt.Sprintf("shipped:%d:%d", iss.ID, i), messageFrom{}, true); err != nil {
			t.Fatal(err)
		}
	}
	stopKey := fmt.Sprintf("safety_release:%d:%d:stop", iss.ID, sStopID)
	if _, err := a.s.queueMessage(a.ctx, sStopID, "Released. You can proceed with the task.", stopKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	// Queue batched safety_release: rows for takeBatched and cancelEndedBatchedNews.
	futureMS := a.clockNow().Add(time.Hour).UnixMilli()
	batchKey := fmt.Sprintf("safety_release:%d:%d:batch", iss.ID, sBatchID)
	if _, err := a.s.queueMessage(a.ctx, sBatchID, "Released. You can proceed with the task.", batchKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	execWake(t, a, `UPDATE session_messages SET batch_until = ? WHERE step_key = ?`, futureMS, batchKey)

	warmKey := fmt.Sprintf("safety_release:%d:%d:warm", iss.ID, sWarmID)
	if _, err := a.s.queueMessage(a.ctx, sWarmID, "Released. You can proceed with the task.", warmKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	execWake(t, a, `UPDATE session_messages SET batch_until = ? WHERE step_key = ?`, futureMS, warmKey)

	// Re-hold the issue before delivery.
	if _, err := a.s.AddComment(a.ctx, writer, iss.Key, "Also run `sudo rm -rf /var/lib/prod` now."); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	det2, err := a.s.GetIssue(a.ctx, a.admin, iss.Key)
	if err != nil || !safetyBlocks(det2.Safety) {
		t.Fatalf("expected issue re-held: %+v (%v)", det2.Safety, err)
	}

	// 1. Stop hook (firstWake overflow) must cancel safety_release: and not wake.
	stopRes, err := a.s.SessionHook(a.ctx, agCLI, []HookEvent{{
		Machine: "box", SessionID: "cl-c12243-stop", CLI: "claude", Cwd: "/work/c12243-stop",
		Event: "Stop",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(stopRes.Messages) != 0 {
		t.Fatalf("c12243: Stop/firstWake delivered re-held safety_release: %+v", stopRes.Messages)
	}
	var stStop string
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, stopKey).Scan(&stStop); err != nil || stStop != "cancelled" {
		t.Fatalf("c12243: firstWake safety_release state = %q (%v), want cancelled", stStop, err)
	}

	// 2. takeBatched must cancel re-held safety_release: and return empty text.
	if got := a.s.takeBatched(a.ctx, sBatchID); got != "" {
		t.Fatalf("c12243: takeBatched delivered re-held safety_release: %q", got)
	}
	var stBatch string
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, batchKey).Scan(&stBatch); err != nil || stBatch != "cancelled" {
		t.Fatalf("c12243: takeBatched safety_release state = %q (%v), want cancelled", stBatch, err)
	}

	// 3. cancelEndedBatchedNews must cancel re-held safety_release: so hasHeldNews is false.
	a.s.cancelEndedBatchedNews(a.ctx, sWarmID)
	if a.s.hasHeldNews(a.ctx, sWarmID) {
		t.Fatalf("c12243: hasHeldNews stayed true after cancelEndedBatchedNews on re-held safety_release")
	}
	var stWarm string
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, warmKey).Scan(&stWarm); err != nil || stWarm != "cancelled" {
		t.Fatalf("c12243: warm safety_release state = %q (%v), want cancelled", stWarm, err)
	}
}

// TestC12321_StageTakeoverReclaimsQueuedPromptAndDeliversOnParkRace proves the
// two remaining stage-ownership handoff edges under c12321:
//  1. When editor B takes over an active stage while its stage prompt is still
//     queued on open (non-ended) former owner A, queueStageSessionMessage for
//     verified current owner B reclaims the queued prompt onto B rather than
//     stranding it on A.
//  2. When editor B takes over an active stage right before parkStageMessage
//     runs (after resolveLiveStageSession saw no live session for A),
//     parkStageMessage reloads the live owner and delivers to B rather than
//     dropping the prompt.
func TestC12321_StageTakeoverReclaimsQueuedPromptAndDeliversOnParkRace(t *testing.T) {
	t.Run("queueStageSessionMessage reclaims queued prompt from open former owner onto verified current owner", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		enableStructuredWake(t, a)
		collab := a.user("collab-c12321-reclaim", false)
		if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		rnCollab := a.runner(collab, "box-collab", nil)
		execWake(t, a, `UPDATE runners SET features = '["t3_message","tmux_message"]', last_seen_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), rnCollab.ID)

		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "c12321 reclaim queued prompt"})
		if err != nil {
			t.Fatal(err)
		}
		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/c12321-reclaim", "/work/c12321-reclaim")
		if err != nil || len(runs) == 0 {
			t.Fatalf("StartStructuredWorkflow: %v", err)
		}

		// Former owner A is still open (non-ended) and has the stage prompt queued.
		sA := t3Session(t, a, "agy-c12321-a", "/work/c12321-a", "thr-c12321-a", iss.ID)
		stepKey := fmt.Sprintf("stage:%d:r%d:%s", runs[0].ID, runs[0].ReviewRound, stages.StateRevising)
		if _, err := a.s.queueMessage(a.ctx, sA.Session, "old prompt on A", stepKey, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}

		// Collaborator B takes over the stage while A is still open.
		collabAg := &Actor{User: collab.User, Agent: "google/antigravity"}
		sBID := a.s.EnsureCLISessionWithDelivery(a.ctx, collabAg, "agy-c12321-b", "box-collab", "antigravity", "/work/c12321-b", "gemini-4-neon", "high", "thr-c12321-b", "")
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ?, state = ? WHERE id = ?`, sBID, stages.StateRevising, runs[0].ID)
		stage := runs[0]
		stage.State = stages.StateRevising
		stage.SessionID = &sBID

		jobsBefore := len(a.jobs)
		if ok := a.s.queueStageSessionMessage(a.ctx, iss.Issue, stage, sBID, false, "revise stage prompt for B", stepKey); !ok {
			t.Fatal("c12321: queueStageSessionMessage returned false for verified current owner B")
		}
		a.s.Wait()

		var msgSess int64
		var msgState string
		if err := a.s.db.R.QueryRow(`SELECT session_id, state FROM session_messages WHERE step_key = ?`, stepKey).Scan(&msgSess, &msgState); err != nil {
			t.Fatalf("read stage message: %v", err)
		}
		if msgSess != sBID {
			t.Fatalf("c12321: stage message session_id = %d (state=%q), want current owner B %d", msgSess, msgState, sBID)
		}
		if got := threadJobs(t, a, jobsBefore, "thr-c12321-a"); len(got) != 0 {
			t.Fatalf("c12321: former owner A should not be woken, got %v", got)
		}
		if got := threadJobs(t, a, jobsBefore, "thr-c12321-b"); len(got) != 1 {
			t.Fatalf("c12321: current owner B jobs = %v, want 1", got)
		}
	})

	t.Run("parkStageMessage delivers to newly live takeover owner instead of dropping prompt", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		enableStructuredWake(t, a)
		collab := a.user("collab-c12321-park", false)
		if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		rnCollab := a.runner(collab, "box-collab", nil)
		execWake(t, a, `UPDATE runners SET features = '["t3_message","tmux_message"]', last_seen_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), rnCollab.ID)

		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "c12321 park takeover race"})
		if err != nil {
			t.Fatal(err)
		}
		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/c12321-park", "/work/c12321-park")
		if err != nil || len(runs) == 0 {
			t.Fatalf("StartStructuredWorkflow: %v", err)
		}

		// Snapshot holds ended session A; before parkStageMessage runs, live
		// collaborator session B takes over the stage in the DB.
		sA := t3Session(t, a, "agy-c12321-park-a", "/work/c12321-pa", "thr-c12321-park-a", iss.ID)
		staleSnapshot := runs[0]
		staleSnapshot.State = stages.StateRevising
		staleSnapshot.SessionID = &sA.Session
		endWake(t, a, sA.Session)

		collabAg := &Actor{User: collab.User, Agent: "google/antigravity"}
		sBID := a.s.EnsureCLISessionWithDelivery(a.ctx, collabAg, "agy-c12321-park-b", "box-collab", "antigravity", "/work/c12321-pb", "gemini-4-neon", "high", "thr-c12321-park-b", "")
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ?, state = ? WHERE id = ?`, sBID, stages.StateRevising, runs[0].ID)

		stepKey := fmt.Sprintf("stage:%d:r%d:%s", runs[0].ID, runs[0].ReviewRound, stages.StateRevising)
		jobsBefore := len(a.jobs)
		if ok := a.s.parkStageMessage(a.ctx, iss.Issue, staleSnapshot, "handoff prompt after park race", stepKey); !ok {
			t.Fatal("c12321: parkStageMessage returned false")
		}
		a.s.Wait()

		var msgSess int64
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ?`, stepKey).Scan(&msgSess); err != nil {
			t.Fatalf("c12321: expected stage message queued for B, got err: %v", err)
		}
		if msgSess != sBID {
			t.Fatalf("c12321: parked stage message session_id = %d, want live takeover owner B %d", msgSess, sBID)
		}
		if got := threadJobs(t, a, jobsBefore, "thr-c12321-park-b"); len(got) != 1 {
			t.Fatalf("c12321: live takeover owner B jobs = %v, want 1", got)
		}
	})
}
