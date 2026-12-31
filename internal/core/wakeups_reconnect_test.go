package core

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/stages"
)

func enableStructuredWake(t *testing.T, a *apEnv) {
	t.Helper()
	registerAuditRunner(a)
	a.s.Forges = stageCommitterForge{ForgeClient: a.s.Forges}
	attachTestRepo(t, a.env, a.p, "me/app")
	cfg := stages.DefaultConfig()
	cfg.Mode = "structured"
	if _, err := a.s.SaveStructuredConfig(a.ctx, a.admin, a.p.Key, "", SaveStructuredConfigIn{Config: cfg}); err != nil {
		t.Fatal(err)
	}
}

// t3Session starts an Antigravity session on thread, bound to issueID (0: none).
func t3Session(t *testing.T, a *apEnv, cliID, cwd, thread string, issueID int64) *Actor {
	t.Helper()
	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	id := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, cliID, "box", "antigravity", cwd, "gemini-4-neon", "high", thread, "")
	if id == 0 {
		t.Fatalf("EnsureCLISessionWithDelivery: %q", ag.SessionErr)
	}
	ag.Session, ag.SessionMachine = id, "box"
	if issueID != 0 {
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issueID, id)
	}
	return ag
}

func execWake(t *testing.T, a *apEnv, query string, args ...any) {
	t.Helper()
	if _, err := a.s.db.W.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func endWake(t *testing.T, a *apEnv, sid int64) {
	t.Helper()
	execWake(t, a, `UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, a.clockNow().UnixMilli(), sid)
}

// threadJobs returns the bodies of the message jobs posted to thread since from.
func threadJobs(t *testing.T, a *apEnv, from int, thread string) []string {
	t.Helper()
	var out []string
	for _, job := range a.jobs[from:] {
		if mj := decodeMessageJob(t, job.Input); mj.T3ThreadID == thread {
			out = append(out, mj.Body)
		}
	}
	return out
}

// Audit 5999.1 and 5999.4: a decision nobody could be told of when it was made
// reaches the thread once it has a session that takes wakeups.
func TestAudit5999_RequestDecisionReachesLaterSession(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ended bool
	}{{"asker ended, thread reconnects later", true}, {"asker leave-alone, then continued", false}} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAPEnv(t)
			enableDeliveryFeatures(t, a)
			asker := t3Session(t, a, "agy-ask", "/work/ask", "thr-ask", 0)
			req, _, err := a.s.CreateRequest(a.ctx, asker, RequestInput{Kind: RequestAction, Project: a.p.Key, Title: "Approve it"})
			if err != nil {
				t.Fatal(err)
			}
			if tc.ended {
				endWake(t, a, asker.Session)
			} else {
				execWake(t, a, `UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), asker.Session)
			}
			jobs := len(a.jobs)
			if _, err := a.s.DecideRequest(a.ctx, a.admin, req.Ref, RequestDecision{Decision: "done", Note: "Approved."}); err != nil {
				t.Fatal(err)
			}
			a.s.Wait()
			a.setClock(a.clockNow().Add(repostNewsAfter * 2))
			execWake(t, a, `UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli())
			a.s.repostQueuedNews(a.ctx)
			if got := threadJobs(t, a, jobs, "thr-ask"); len(got) != 0 {
				t.Fatalf("woken with nobody to wake: %v", got)
			}
			if tc.ended {
				// Another worktree: only the thread ties it to the asker.
				t3Session(t, a, "agy-ask-2", "/work/elsewhere", "thr-ask", 0)
			} else {
				execWake(t, a, `UPDATE agent_sessions SET left_alone_at = NULL, last_seen_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), asker.Session)
			}
			a.s.repostQueuedNews(a.ctx)
			a.s.repostQueuedNews(a.ctx)
			if got := threadJobs(t, a, jobs, "thr-ask"); len(got) != 1 || !strings.Contains(got[0], "Approved.") {
				t.Fatalf("want the decision once, got %v", got)
			}
		})
	}
}

// Audit 5999.2: a safety release with no live session is kept for the waiting
// thread, whether it comes back or is turned on again.
func TestAudit5999_SafetyReleaseKeptForWaitingThread(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ended bool
	}{{"ended, thread reconnects", true}, {"leave-alone, then continued", false}} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAPEnv(t)
			enableDeliveryFeatures(t, a)
			writer := agentActor(a.admin, "google/antigravity")
			iss, err := a.s.CreateIssue(a.ctx, writer, IssueInput{Project: a.p.Key, Title: "Rollout",
				Description: "Run `sudo systemctl restart openllms` on production host."})
			if err != nil {
				t.Fatal(err)
			}
			det, err := a.s.GetIssue(a.ctx, a.admin, iss.Key)
			if err != nil || det.Safety == nil || det.Safety.Verdict != SafetyHold {
				t.Fatalf("expected a safety hold: %+v %v", det.Safety, err)
			}
			waiting := t3Session(t, a, "agy-wait", "/work/w", "thr-wait", iss.ID)
			if tc.ended {
				endWake(t, a, waiting.Session)
			} else {
				execWake(t, a, `UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), waiting.Session)
			}
			jobs := len(a.jobs)
			if ok, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, iss.Key, det.Safety.Hash); err != nil || !ok {
				t.Fatalf("release = %v %v", ok, err)
			}
			a.s.Wait()
			if got := threadJobs(t, a, jobs, "thr-wait"); len(got) != 0 {
				t.Fatalf("woken with nobody to wake: %v", got)
			}
			a.setClock(a.clockNow().Add(repostNewsAfter * 2))
			execWake(t, a, `UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli())
			if tc.ended {
				// The new session hasn't claimed the issue yet.
				t3Session(t, a, "agy-wait-2", "/work/w2", "thr-wait", 0)
			} else {
				execWake(t, a, `UPDATE agent_sessions SET left_alone_at = NULL, last_seen_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), waiting.Session)
			}
			a.s.repostQueuedNews(a.ctx)
			a.s.repostQueuedNews(a.ctx)
			if got := threadJobs(t, a, jobs, "thr-wait"); len(got) != 1 || !strings.Contains(got[0], "released the safety hold") {
				t.Fatalf("want the release once, got %v", got)
			}
		})
	}
}

// Audit 5999.2's sibling paths: a stage abort and a stage message for an ended
// T3 session with no successor yet.
func TestAudit5999_StageWakeupsKeptForEndedThread(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	enableStructuredWake(t, a)
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Staged work"})
	if err != nil {
		t.Fatal(err)
	}
	runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/5999-stage", "/work/s")
	if err != nil || len(runs) == 0 {
		t.Fatalf("StartStructuredWorkflow: %v", err)
	}
	old := t3Session(t, a, "agy-stage", "/work/s", "thr-stage", iss.ID)
	execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, old.Session, runs[0].ID)
	endWake(t, a, old.Session)
	jobs := len(a.jobs)
	if _, err := a.s.AbortStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "cancelled"); err != nil {
		t.Fatalf("AbortStructuredWorkflow: %v", err)
	}
	a.s.Wait()
	// Start a second workflow batch whose stage completes while the thread is offline.
	runs2, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/5999-stage-2", "/work/s")
	if err != nil || len(runs2) == 0 {
		t.Fatalf("StartStructuredWorkflow 2: %v", err)
	}
	execWake(t, a, `UPDATE structured_stage_runs SET session_id = ?, state = 'complete' WHERE id = ?`, old.Session, runs2[0].ID)
	runs2[0].SessionID = &old.Session
	a.s.deliverStageMessage(a.ctx, iss.Issue, runs2[0], "Stage settled.", fmt.Sprintf("stage:%d:complete", runs2[0].ID))
	if len(a.jobs) != jobs {
		t.Fatalf("posted to an ended session: %d jobs", len(a.jobs)-jobs)
	}
	t3Session(t, a, "agy-stage-2", "/work/s2", "thr-stage", 0)
	a.s.repostQueuedNews(a.ctx)
	got := strings.Join(threadJobs(t, a, jobs, "thr-stage"), "\n")
	if !strings.Contains(got, "aborted the structured workflow") || !strings.Contains(got, "Stage settled.") {
		t.Fatalf("want both kept messages, got %q", got)
	}
}

// Audit 5999.5: moving a thread's watch to its new session isn't refused by
// that session's cap.
func TestAudit5999_ThreadWatchTransferAtSessionCap(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	attachTestRepo(t, a.env, a.p, "me/app")
	pr := func(n int) int64 {
		execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at) VALUES ((SELECT min(id) FROM forges), 'me/app', ?, 'u', 'open', 't', 1, 1)`, n)
		var id int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = ?`, n).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	old := t3Session(t, a, "agy-cap", "/work/c", "thr-cap", 0)
	watched := pr(1)
	if _, err := a.s.SubscribePRMerge(a.ctx, old, watched, PRMergeNotifyInput{}); err != nil {
		t.Fatal(err)
	}
	endWake(t, a, old.Session)
	next := t3Session(t, a, "agy-cap-2", "/work/c", "thr-cap", 0)
	for n := range maxPRMergeSubsPerSession - 1 {
		if _, err := a.s.SubscribePRMerge(a.ctx, next, pr(100+n), PRMergeNotifyInput{}); err != nil {
			t.Fatal(err)
		}
	}
	// c12231: thread cap is enforced across sessions so a reconnected session
	// cannot exceed maxPRMergeSubsPerSession active watches.
	if _, err := a.s.SubscribePRMerge(a.ctx, next, pr(999), PRMergeNotifyInput{}); err == nil {
		t.Fatalf("expected thread cap rejection when adding 21st distinct PR on thr-cap")
	}
	// Audit 5999.5: refreshing/moving the existing active watch on thr-cap at
	// exact cap succeeds and keeps destination session at <= maxPRMergeSubsPerSession.
	sub, err := a.s.SubscribePRMerge(a.ctx, next, watched, PRMergeNotifyInput{})
	if err != nil || sub.SessionID != next.Session {
		t.Fatalf("transfer = %+v, %v", sub, err)
	}
	var destCount int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM pr_merge_subscriptions WHERE session_id = ? AND state = ?`, next.Session, PRMergeSubWaiting).Scan(&destCount); err != nil || destCount != maxPRMergeSubsPerSession {
		t.Fatalf("destination session active watches = %d (err=%v), want %d", destCount, err, maxPRMergeSubsPerSession)
	}
}

// Audit 6016.1: safety-release and stage-abort wakeups key waiting T3 sessions
// by (userID, t3Thread) rather than collapsing by userID, so sibling waiting
// threads of the same owner are preserved (even when another session of that
// owner is live), while duplicate ended sessions on the same thread collapse.
func TestAudit6016_1_ThreadScopedParkingPreservesSiblingThreads(t *testing.T) {
	t.Run("two ended T3 threads of same owner on safety release", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		writer := agentActor(a.admin, "google/antigravity")
		iss, err := a.s.CreateIssue(a.ctx, writer, IssueInput{Project: a.p.Key, Title: "Dual thread hold",
			Description: "Run `sudo systemctl restart openllms` on production host."})
		if err != nil {
			t.Fatal(err)
		}
		a.s.Wait()
		det, err := a.s.GetIssue(a.ctx, a.admin, iss.Key)
		if err != nil || det.Safety == nil || det.Safety.Verdict != SafetyHold {
			t.Fatalf("expected SafetyHold: %+v %v", det.Safety, err)
		}
		older := t3Session(t, a, "agy-older", "/work/1", "thr-older", iss.ID)
		endWake(t, a, older.Session)
		a.setClock(a.clockNow().Add(repostNewsAfter))
		newer := t3Session(t, a, "agy-newer", "/work/2", "thr-newer", iss.ID)
		endWake(t, a, newer.Session)
		execWake(t, a, `UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli())

		jobs := len(a.jobs)
		if ok, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, iss.Key, det.Safety.Hash); err != nil || !ok {
			t.Fatalf("release = %v %v", ok, err)
		}
		a.s.Wait()
		if len(a.jobs) != jobs {
			t.Fatalf("expected no immediate jobs while both threads ended, got %d", len(a.jobs)-jobs)
		}

		// Reconnect the OLDER thread first: it must still receive the release wakeup.
		t3Session(t, a, "agy-older-2", "/work/1b", "thr-older", 0)
		a.s.repostQueuedNews(a.ctx)
		if got := threadJobs(t, a, jobs, "thr-older"); len(got) != 1 || !strings.Contains(got[0], "released the safety hold") {
			t.Fatalf("older thread wakeup = %v, want 1 safety release", got)
		}

		// Reconnect the NEWER thread: it must also receive its release wakeup.
		t3Session(t, a, "agy-newer-2", "/work/2b", "thr-newer", 0)
		a.s.repostQueuedNews(a.ctx)
		if got := threadJobs(t, a, jobs, "thr-newer"); len(got) != 1 || !strings.Contains(got[0], "released the safety hold") {
			t.Fatalf("newer thread wakeup = %v, want 1 safety release", got)
		}
	})

	t.Run("one live and one ended sibling T3 thread of same owner on safety release", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		writer := agentActor(a.admin, "google/antigravity")
		iss, err := a.s.CreateIssue(a.ctx, writer, IssueInput{Project: a.p.Key, Title: "Live + ended threads",
			Description: "Run `sudo systemctl restart openllms` on production host."})
		if err != nil {
			t.Fatal(err)
		}
		a.s.Wait()
		det, err := a.s.GetIssue(a.ctx, a.admin, iss.Key)
		if err != nil || det.Safety == nil || det.Safety.Verdict != SafetyHold {
			t.Fatalf("expected SafetyHold: %+v %v", det.Safety, err)
		}
		// Same thread as live session (ended earlier) must NOT get a duplicate parked message.
		oldSame := t3Session(t, a, "agy-live-old", "/work/l0", "thr-live", iss.ID)
		endWake(t, a, oldSame.Session)
		t3Session(t, a, "agy-live", "/work/l1", "thr-live", iss.ID)
		// Separate ended sibling thread of the same owner MUST be parked.
		endedSib := t3Session(t, a, "agy-sib", "/work/s1", "thr-sib", iss.ID)
		endWake(t, a, endedSib.Session)

		jobs := len(a.jobs)
		if ok, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, iss.Key, det.Safety.Hash); err != nil || !ok {
			t.Fatalf("release = %v %v", ok, err)
		}
		a.s.Wait()
		if got := threadJobs(t, a, jobs, "thr-live"); len(got) != 1 {
			t.Fatalf("live thread wakeups = %v, want 1", got)
		}
		var oldSameMsgs int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ?`, oldSame.Session).Scan(&oldSameMsgs); err != nil {
			t.Fatal(err)
		}
		if oldSameMsgs != 0 {
			t.Fatalf("ended session on already-live thread should have 0 parked messages, got %d", oldSameMsgs)
		}

		// Reconnect sibling thread: it receives the kept release wakeup.
		t3Session(t, a, "agy-sib-2", "/work/s2", "thr-sib", 0)
		a.s.repostQueuedNews(a.ctx)
		if got := threadJobs(t, a, jobs, "thr-sib"); len(got) != 1 || !strings.Contains(got[0], "released the safety hold") {
			t.Fatalf("sibling thread wakeup = %v, want 1 safety release", got)
		}
	})

	t.Run("stage abort keeps distinct ended T3 threads of same owner and dedups same thread", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		enableStructuredWake(t, a)
		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Multi-stage abort"})
		if err != nil {
			t.Fatal(err)
		}
		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/6016-abort", "/work/a")
		if err != nil || len(runs) == 0 {
			t.Fatalf("StartStructuredWorkflow: %v", err)
		}
		s1Old := t3Session(t, a, "agy-ab-1a", "/work/a1", "thr-ab-1", iss.ID)
		endWake(t, a, s1Old.Session)
		a.setClock(a.clockNow().Add(repostNewsAfter))
		s1New := t3Session(t, a, "agy-ab-1b", "/work/a1", "thr-ab-1", iss.ID)
		endWake(t, a, s1New.Session)
		s2 := t3Session(t, a, "agy-ab-2", "/work/a2", "thr-ab-2", iss.ID)
		endWake(t, a, s2.Session)
		execWake(t, a, `UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli())
		execWake(t, a, `UPDATE structured_stage_runs SET state = 'aborted' WHERE id = ?`, runs[0].ID)

		jobs := len(a.jobs)
		a.s.onStageAbortedWakeup(a.ctx, a.admin, &Event{
			Kind: EvStructuredStage, Field: "aborted", ProjectID: a.p.ID, IssueID: iss.ID, IssueKey: iss.Key,
			Data: map[string]any{
				"session_ids":    []int64{s1Old.Session, s1New.Session, s2.Session},
				"stage_run_id":   runs[0].ID,
				"aborted_stages": int64(2),
			},
		})
		t3Session(t, a, "agy-ab-1c", "/work/a1", "thr-ab-1", 0)
		t3Session(t, a, "agy-ab-2b", "/work/a2", "thr-ab-2", 0)
		a.s.repostQueuedNews(a.ctx)
		if got := threadJobs(t, a, jobs, "thr-ab-1"); len(got) != 1 || !strings.Contains(got[0], "aborted the structured workflow") {
			t.Fatalf("thr-ab-1 wakeups = %v, want exactly 1 (deduped across same thread)", got)
		}
		if got := threadJobs(t, a, jobs, "thr-ab-2"); len(got) != 1 || !strings.Contains(got[0], "aborted the structured workflow") {
			t.Fatalf("thr-ab-2 wakeups = %v, want 1", got)
		}
	})
}

// Audit 6016.2: when a stage prompt was parked on an ended T3 session and a
// live successor later delivers the same step_key before rehomeThreadWakeups
// runs, queueStageSessionMessage reclaims the queued row onto the live session
// instead of silently ignoring it.
func TestAudit6016_2_LiveStageDeliveryReclaimsParkedPrompt(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	enableStructuredWake(t, a)
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Parked stage handoff"})
	if err != nil {
		t.Fatal(err)
	}
	runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/6016-2", "/work/st")
	if err != nil || len(runs) == 0 {
		t.Fatalf("StartStructuredWorkflow: %v", err)
	}
	ended := t3Session(t, a, "agy-st-old", "/work/st", "thr-st-old", iss.ID)
	execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, ended.Session, runs[0].ID)
	runs[0].SessionID = &ended.Session
	endWake(t, a, ended.Session)

	stepKey := fmt.Sprintf("stage:%d:r%d:%s", runs[0].ID, runs[0].ReviewRound, runs[0].State)
	if ok := a.s.tryDeliverStageHandoff(a.ctx, a.p, iss.Issue, runs[0], len(runs), false); !ok {
		t.Fatalf("expected tryDeliverStageHandoff to park prompt on ended session")
	}
	var parkedSess int64
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ? AND state = 'queued'`, stepKey).Scan(&parkedSess); err != nil || parkedSess != ended.Session {
		t.Fatalf("parked session_id = %d (err=%v), want %d", parkedSess, err, ended.Session)
	}

	// Start a live successor bound to the issue (on a different thread so
	// rehomeThreadWakeups would not touch it) and retry stage handoff.
	succ := t3Session(t, a, "agy-st-new", "/work/st", "thr-st-new", iss.ID)
	jobs := len(a.jobs)
	if ok := a.s.tryDeliverStageHandoff(a.ctx, a.p, iss.Issue, runs[0], len(runs), false); !ok {
		t.Fatalf("expected tryDeliverStageHandoff to succeed on live successor")
	}
	var gotSess int64
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ?`, stepKey).Scan(&gotSess); err != nil || gotSess != succ.Session {
		t.Fatalf("reclaimed session_id = %d (err=%v), want live successor %d", gotSess, err, succ.Session)
	}
	if got := threadJobs(t, a, jobs, "thr-st-new"); len(got) != 1 {
		t.Fatalf("live successor jobs = %v, want 1 delivered stage prompt", got)
	}
}

// Audit 6016.3: rehomeThreadWakeups checks PR existence and prAuthority for
// pr_merge: wakeups, project/issue access for request: wakeups, and stage
// existence for stage: wakeups (never failing open when task <= 0).
func TestAudit6016_3_RehomeVerifiesPRAuthorityAndResourceExistence(t *testing.T) {
	t.Run("revoked repo access cancels parked pr_merge wakeup", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		attachTestRepo(t, a.env, a.p, "me/private-app")
		collab := a.user("collab6016", false)
		if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "viewer"); err != nil {
			t.Fatal(err)
		}
		execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at)
			VALUES ((SELECT min(id) FROM forges), 'me/private-app', 42, 'https://git.example.com/me/private-app/pulls/42', 'merged', 'Secret PR', 1, 1)`)
		var prID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 42`).Scan(&prID); err != nil {
			t.Fatal(err)
		}

		collabAg := &Actor{User: collab.User, Agent: "google/antigravity"}
		oldSid := a.s.EnsureCLISessionWithDelivery(a.ctx, collabAg, "agy-c-old", "box", "antigravity", "/work/c", "gemini-4-neon", "high", "thr-collab-pr", "")
		stepKey := fmt.Sprintf("pr_merge:%d:1:merged:1", prID)
		if _, err := a.s.queueMessage(a.ctx, oldSid, "Pull request me/private-app#42 merged.", stepKey, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
		endWake(t, a, oldSid)

		// Revoke collaborator's project access before the thread reconnects.
		if err := a.s.RemoveMember(a.ctx, a.admin, a.p.Key, collab.User.Username); err != nil {
			t.Fatal(err)
		}
		a.s.EnsureCLISessionWithDelivery(a.ctx, collabAg, "agy-c-new", "box", "antigravity", "/work/c2", "gemini-4-neon", "high", "thr-collab-pr", "")
		jobs := len(a.jobs)
		a.s.rehomeThreadWakeups(a.ctx)
		if got := threadJobs(t, a, jobs, "thr-collab-pr"); len(got) != 0 {
			t.Fatalf("revoked user must not receive rehomed pr_merge wakeup, got %v", got)
		}
		var state string
		if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, stepKey).Scan(&state); err != nil || state != "cancelled" {
			t.Fatalf("revoked pr_merge message state = %q (err=%v), want cancelled", state, err)
		}
	})

	t.Run("deleted PR row cancels parked pr_merge wakeup; authorized PR rehomes", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		attachTestRepo(t, a.env, a.p, "me/app-rehome")
		execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at)
			VALUES ((SELECT min(id) FROM forges), 'me/app-rehome', 77, 'https://git.example.com/me/app-rehome/pulls/77', 'merged', 'Live PR', 1, 1)`)
		var livePR int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 77`).Scan(&livePR); err != nil {
			t.Fatal(err)
		}
		old := t3Session(t, a, "agy-pr-old", "/work/p", "thr-pr-rehome", 0)
		liveKey := fmt.Sprintf("pr_merge:%d:1:merged:1", livePR)
		goneKey := "pr_merge:999999:2:merged:1"
		if _, err := a.s.queueMessage(a.ctx, old.Session, "Live PR merged.", liveKey, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.queueMessage(a.ctx, old.Session, "Gone PR merged.", goneKey, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
		endWake(t, a, old.Session)

		t3Session(t, a, "agy-pr-new", "/work/p2", "thr-pr-rehome", 0)
		jobs := len(a.jobs)
		a.s.rehomeThreadWakeups(a.ctx)
		if got := threadJobs(t, a, jobs, "thr-pr-rehome"); len(got) != 1 || !strings.Contains(got[0], "Live PR merged.") {
			t.Fatalf("authorized pr_merge rehome = %v, want only Live PR merged", got)
		}
		var goneState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, goneKey).Scan(&goneState); err != nil || goneState != "cancelled" {
			t.Fatalf("deleted PR message state = %q (err=%v), want cancelled", goneState, err)
		}
	})

	t.Run("revoked project access cancels parked project-only request wakeup", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		collab := a.user("collab6016req", false)
		if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		collabAg := &Actor{User: collab.User, Agent: "google/antigravity"}
		oldSid := a.s.EnsureCLISessionWithDelivery(a.ctx, collabAg, "agy-req-old", "box", "antigravity", "/work/r", "gemini-4-neon", "high", "thr-collab-req", "")
		collabAg.Session, collabAg.SessionMachine = oldSid, "box"
		req, _, err := a.s.CreateRequest(a.ctx, collabAg, RequestInput{Kind: RequestAction, Project: a.p.Key, Title: "Project-only ask"})
		if err != nil {
			t.Fatal(err)
		}
		stepKey := fmt.Sprintf("request:%d:decided:1", req.ID)
		if _, err := a.s.queueMessage(a.ctx, oldSid, "Decision: approved.", stepKey, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
		endWake(t, a, oldSid)
		if err := a.s.RemoveMember(a.ctx, a.admin, a.p.Key, collab.User.Username); err != nil {
			t.Fatal(err)
		}
		a.s.EnsureCLISessionWithDelivery(a.ctx, collabAg, "agy-req-new", "box", "antigravity", "/work/r2", "gemini-4-neon", "high", "thr-collab-req", "")
		jobs := len(a.jobs)
		a.s.rehomeThreadWakeups(a.ctx)
		if got := threadJobs(t, a, jobs, "thr-collab-req"); len(got) != 0 {
			t.Fatalf("revoked user must not receive rehomed request wakeup, got %v", got)
		}
		var state string
		if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, stepKey).Scan(&state); err != nil || state != "cancelled" {
			t.Fatalf("revoked request message state = %q (err=%v), want cancelled", state, err)
		}
	})
}

// Audit 6016.4: deliverStageAbortedWakeup accepts []any (and float64 from JSON
// round-trips) for e.Data["session_ids"], not just []int64.
func TestAudit6016_4_StageAbortAcceptsNonInt64SessionIDs(t *testing.T) {
	for _, tc := range []struct {
		name string
		wrap func(int64) any
	}{
		{"[]any{int64}", func(id int64) any { return []any{id} }},
		{"[]any{float64}", func(id int64) any { return []any{float64(id)} }},
		{"[]int", func(id int64) any { return []int{int(id)} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAPEnv(t)
			enableDeliveryFeatures(t, a)
			enableStructuredWake(t, a)
			iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Any-typed session_ids"})
			if err != nil {
				t.Fatal(err)
			}
			runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/6016-4", "/work/4")
			if err != nil || len(runs) == 0 {
				t.Fatalf("StartStructuredWorkflow: %v", err)
			}
			execWake(t, a, `UPDATE structured_stage_runs SET state = 'aborted' WHERE id = ?`, runs[0].ID)
			// Leave ended session unbound from issue_id so only recorded session_ids can find it.
			old := t3Session(t, a, "agy-any-old", "/work/4", "thr-any-abort", 0)
			endWake(t, a, old.Session)

			jobs := len(a.jobs)
			a.s.onStageAbortedWakeup(a.ctx, a.admin, &Event{
				Kind: EvStructuredStage, Field: "aborted", ProjectID: a.p.ID, IssueID: iss.ID, IssueKey: iss.Key,
				Data: map[string]any{
					"session_ids":    tc.wrap(old.Session),
					"stage_run_id":   runs[0].ID,
					"aborted_stages": int64(1),
				},
			})
			stepKey := fmt.Sprintf("stage:%d:aborted:%d", runs[0].ID, old.Session)
			var queued int
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = ? AND state = 'queued'`, old.Session, stepKey).Scan(&queued); err != nil || queued != 1 {
				t.Fatalf("%s: expected 1 parked stage abort message, got %d (err=%v)", tc.name, queued, err)
			}
			t3Session(t, a, "agy-any-new", "/work/4b", "thr-any-abort", 0)
			a.s.repostQueuedNews(a.ctx)
			if got := threadJobs(t, a, jobs, "thr-any-abort"); len(got) != 1 || !strings.Contains(got[0], "aborted the structured workflow") {
				t.Fatalf("%s: reconnected wakeup = %v, want 1 stage abort", tc.name, got)
			}
		})
	}
}

// Audit 6016.5: retryOrphanedDecisions must not advance orphanDecisionAfterID
// past unprocessed rows when ctx is cancelled mid-batch.
func TestAudit6016_5_RetryOrphanedDecisionsCursorOnCancel(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	asker := t3Session(t, a, "agy-cur-old", "/work/cur", "thr-cur", 0)
	endWake(t, a, asker.Session)
	nowMS := a.clockNow().UnixMilli()
	const total = threadWakeupBatchMax + 5
	for i := range total {
		execWake(t, a, `INSERT INTO requests (project_id, number, user_id, session_id, kind, title, state, decision, decided_by, decided_at, blocking, followup, created_at, updated_at, via)
			VALUES (?, ?, ?, ?, ?, ?, 'done', 'done', ?, ?, 0, 'always', ?, ?, '')`,
			a.p.ID, i+1, a.admin.ID(), asker.Session, RequestAction, fmt.Sprintf("Orphan %d", i+1),
			a.admin.ID(), nowMS, nowMS, nowMS)
	}
	// Bring a live successor online on the same thread.
	t3Session(t, a, "agy-cur-new", "/work/cur2", "thr-cur", 0)

	// Cancel ctx mid-batch after the initial batch query plus 5 tellDecision
	// loads so the loop aborts before finishing all 100 rows.
	cancelCtx, cancel := context.WithCancel(a.ctx)
	var loads atomic.Int32
	installReadHook(t, a.s, func(q string) {
		if strings.Contains(q, "FROM requests r") && strings.Contains(q, "r.id = ?") {
			if loads.Add(1) >= 5 {
				cancel()
			}
		}
	})
	a.s.retryOrphanedDecisions(cancelCtx)
	a.s.Wait()

	var deliveredAfterCancel int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE delivered_at IS NOT NULL`).Scan(&deliveredAfterCancel); err != nil {
		t.Fatal(err)
	}
	if deliveredAfterCancel == 0 || deliveredAfterCancel >= threadWakeupBatchMax {
		t.Fatalf("expected partial batch delivery before cancel, got %d of %d", deliveredAfterCancel, total)
	}
	cursor := a.s.orphanDecisionAfterID.Load()
	var hundredthID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM requests ORDER BY id ASC LIMIT 1 OFFSET ?`, threadWakeupBatchMax-1).Scan(&hundredthID); err != nil {
		t.Fatal(err)
	}
	if cursor >= hundredthID {
		t.Fatalf("cursor jumped to %d (>= 100th id %d) despite mid-batch cancel", cursor, hundredthID)
	}

	// Next two passes with a healthy context must deliver every remaining row
	// without skipping ids from the cancelled first batch.
	a.s.retryOrphanedDecisions(a.ctx)
	a.s.retryOrphanedDecisions(a.ctx)
	var remaining int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE delivered_at IS NULL`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("expected all %d orphaned decisions delivered after recovery, %d still NULL", total, remaining)
	}
}

type readHookConnector struct {
	drv     driver.Driver
	dsn     string
	onQuery func(string)
}

func (c *readHookConnector) Connect(context.Context) (driver.Conn, error) {
	raw, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &readHookConn{Conn: raw, onQuery: c.onQuery}, nil
}

func (c *readHookConnector) Driver() driver.Driver { return c.drv }

type readHookConn struct {
	driver.Conn
	onQuery func(string)
}

func (c *readHookConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.onQuery != nil {
		c.onQuery(query)
	}
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func installReadHook(t *testing.T, s *Service, onQuery func(string)) {
	t.Helper()
	s.Wait()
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
	base, err := sql.Open("sqlite", dbFile)
	if err != nil {
		t.Fatalf("sql.Open sqlite: %v", err)
	}
	drv := base.Driver()
	_ = base.Close()
	hooked := sql.OpenDB(&readHookConnector{drv: drv, dsn: dbFile, onQuery: onQuery})
	hooked.SetMaxOpenConns(4)
	orig := s.db.R
	s.db.R = hooked
	t.Cleanup(func() {
		s.Wait()
		s.db.R = orig
		_ = hooked.Close()
	})
}

// Audit 6029.1 and c11912: a wakeup the session waits for follows a restart in
// its worktree, stays only when the next session is on another task than the
// one waiting, and is cancelled once it may no longer be read.
func TestAudit6029_1_WakeupsFollowWorktreeRestart(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	attachTestRepo(t, a.env, a.p, "me/app-orphan")
	issue := func(title string) *IssueDetail {
		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: title})
		if err != nil {
			t.Fatal(err)
		}
		return iss
	}
	prTask, waiting, other := issue("PR's task"), issue("Waiting task"), issue("Other task")
	for n, linked := range map[int]int64{98: 0, 99: prTask.ID} {
		url := fmt.Sprintf("https://git.example.com/me/app-orphan/pulls/%d", n)
		execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at)
			VALUES ((SELECT min(id) FROM forges), 'me/app-orphan', ?, ?, 'merged', 'PR', 1, 1)`, n, url)
		if linked != 0 {
			execWake(t, a, `INSERT INTO external_links(issue_id, kind, repo, number, url, created_at) VALUES (?, 'pull', 'me/app-orphan', ?, ?, 1)`, linked, n, url)
		}
	}
	prKey := func(n int, suffix string) string {
		var id int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = ?`, n).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("pr_merge:%d:1:merged:%s", id, suffix)
	}
	ag := agentActor(a.admin, "openai/codex")
	sess := func(cliID, cwd string, issueID int64) int64 {
		id := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, cliID, "box", "codex", cwd, "gpt-5", "high", "", "%2")
		if issueID != 0 {
			execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issueID, id)
		}
		return id
	}
	n := 0
	// watch is the same restart with the merge still to come.
	watch := func(nextTask int64) (moved bool) {
		t.Helper()
		n++
		cwd := fmt.Sprintf("/work/watch-%d", n)
		old := sess(fmt.Sprintf("watch-old-%d", n), cwd, waiting.ID)
		execWake(t, a, `INSERT INTO pr_merge_subscriptions(pr_id, session_id, user_id, state, created_at, updated_at, expires_at)
			SELECT id, ?, ?, 'waiting', 1, 1, ? FROM pull_requests WHERE number = 99`, old, a.admin.ID(), a.clockNow().UnixMilli()+100000)
		endWake(t, a, old)
		next := sess(fmt.Sprintf("watch-next-%d", n), cwd, nextTask)
		x, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, next), a.clockNow().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error { return a.s.moveOrphanMessages(a.ctx, t, x) }); err != nil {
			t.Fatal(err)
		}
		var on int64
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM pr_merge_subscriptions WHERE session_id IN (?, ?)`, old, next).Scan(&on); err != nil {
			t.Fatal(err)
		}
		return on == next
	}
	if !watch(0) {
		t.Error("a merge watch did not follow a plain restart")
	}
	if watch(other.ID) {
		t.Error("a merge watch moved to a session on another task")
	}
	// run queues key on a session on waiting that then ends, starts the next
	// one on nextTask, and returns where the message is and its state.
	run := func(key string, nextTask int64) (moved bool, state string) {
		t.Helper()
		n++
		cwd := fmt.Sprintf("/work/restart-%d", n)
		old := sess(fmt.Sprintf("old-%d", n), cwd, waiting.ID)
		if _, err := a.s.queueMessage(a.ctx, old, "news", key, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
		endWake(t, a, old)
		next := sess(fmt.Sprintf("next-%d", n), cwd, nextTask)
		x, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, next), a.clockNow().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error { return a.s.moveOrphanMessages(a.ctx, t, x) }); err != nil {
			t.Fatal(err)
		}
		var on int64
		if err := a.s.db.R.QueryRow(`SELECT session_id, state FROM session_messages WHERE step_key = ?`, key).Scan(&on, &state); err != nil {
			t.Fatal(err)
		}
		return on == next, state
	}
	for _, tc := range []struct {
		name  string
		key   string
		next  int64
		moved bool
		state string
	}{
		{"merge of an unlinked PR, plain restart", prKey(98, "a"), 0, true, "queued"},
		{"merge of another task's PR, plain restart", prKey(99, "b"), 0, true, "queued"},
		{"merge of another task's PR, same task", prKey(99, "c"), waiting.ID, true, "queued"},
		{"merge wakeup, next session on another task", prKey(99, "d"), other.ID, false, "queued"},
		{"safety release, plain restart", fmt.Sprintf("safety_release:%d:1:h", waiting.ID), 0, true, "queued"},
		{"safety release, next session on another task", fmt.Sprintf("safety_release:%d:2:h", waiting.ID), other.ID, false, "queued"},
		{"merge of a PR that is gone", "pr_merge:999999:1:merged:1", 0, false, "cancelled"},
	} {
		if moved, state := run(tc.key, tc.next); moved != tc.moved || state != tc.state {
			t.Errorf("%s: moved=%v state=%q, want %v %q", tc.name, moved, state, tc.moved, tc.state)
		}
	}
}

// The same wakeups go on with the session /clear starts (when they still
// apply), and so does the merge watch.
func TestAudit6029_1_ClearCarriesWakeupsAndMergeWatch(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	attachTestRepo(t, a.env, a.p, "me/app")
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Cleared task"})
	if err != nil {
		t.Fatal(err)
	}
	old := t3Session(t, a, "clear-old", "/work/clear", "", iss.ID)
	next := t3Session(t, a, "clear-new", "/work/clear", "", 0)
	req, _, err := a.s.CreateRequest(a.ctx, old, RequestInput{Kind: RequestAction, Project: a.p.Key, Issue: iss.Key, Title: "Ask before clear"})
	if err != nil {
		t.Fatal(err)
	}
	decidedReq, err := a.s.DecideRequest(a.ctx, a.admin, req.Ref, RequestDecision{Decision: "done", Note: "Done before clear"})
	if err != nil || decidedReq.DecidedAt == nil {
		t.Fatalf("DecideRequest: %+v (%v)", decidedReq, err)
	}
	execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at)
		VALUES ((SELECT min(id) FROM forges), 'me/app', 5, 'https://git.example.com/me/app/pulls/5', 'open', 'PR', 1, 1)`)
	var prID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 5`).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	for i, key := range []string{
		fmt.Sprintf("safety_release:%d:1:h", iss.ID),
		fmt.Sprintf("request:%d:decided:%d", req.ID, decidedReq.DecidedAt.UnixMilli()),
		fmt.Sprintf("pr_merge:%d:1:merged:1", prID),
	} {
		if _, err := a.s.queueMessage(a.ctx, old.Session, fmt.Sprint("news ", i), key, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
	}
	execWake(t, a, `INSERT INTO pr_merge_subscriptions(pr_id, session_id, user_id, state, created_at, updated_at, expires_at)
		VALUES (?, ?, ?, 'waiting', 1, 1, ?)`, prID, old.Session, a.admin.ID(), a.clockNow().UnixMilli()+100000)
	execWake(t, a, `INSERT INTO session_events(session_id, created_at, kind, detail) VALUES (?, ?, 'started', 'clear')`, next.Session, a.clockNow().UnixMilli())
	now := a.clockNow().UnixMilli()
	x, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, old.Session), now)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error { return a.s.carryOverClear(a.ctx, t, x, now, true) }); err != nil {
		t.Fatal(err)
	}
	var msgs, subs int
	if err := a.s.db.R.QueryRow(`SELECT (SELECT count(*) FROM session_messages WHERE session_id = ?),
		(SELECT count(*) FROM pr_merge_subscriptions WHERE session_id = ?)`, next.Session, next.Session).Scan(&msgs, &subs); err != nil {
		t.Fatal(err)
	}
	if msgs != 3 || subs != 1 {
		t.Fatalf("carried %d messages and %d watches, want 3 and 1", msgs, subs)
	}
}

// c11914: a decision handed to a successor as a message is under the push
// failure cap; a person's own words are not.
func TestHandedDecisionKeepsPushFailureCap(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	registerAuditRunner(a)
	s := t3Session(t, a, "cap", "/work/cap", "thr-cap", 0)
	now := a.clockNow().UnixMilli()
	for i := range maxPushFailuresPerHour {
		res, err := a.s.db.W.Exec(`INSERT INTO message_batches(session_id, created_at) VALUES (?, ?)`, s.Session, now-int64(i+1))
		if err != nil {
			t.Fatal(err)
		}
		bid, _ := res.LastInsertId()
		execWake(t, a, `INSERT INTO runner_jobs(owner_id, kind, title, input, label, timeout, state, result, source, source_id, created_at)
			VALUES (?, ?, 'fail', '{}', 'box', 60, 'failed', '', ?, ?, ?)`, a.admin.ID(), JobMessage, sessionBatchSource, bid, now)
	}
	if _, err := a.s.queueMessage(a.ctx, s.Session, "Decided.", "request:1:decided:1", messageFrom{by: a.admin.ID()}, false); err != nil {
		t.Fatal(err)
	}
	jobs := len(a.jobs)
	a.s.postToSession(a.ctx, s.Session, true)
	if got := threadJobs(t, a, jobs, "thr-cap"); len(got) != 0 {
		t.Fatalf("handed decision pushed past the failure cap: %v", got)
	}
	if _, err := a.s.queueMessage(a.ctx, s.Session, "Hello.", "say:1", messageFrom{by: a.admin.ID()}, false); err != nil {
		t.Fatal(err)
	}
	a.s.postToSession(a.ctx, s.Session, true)
	if got := threadJobs(t, a, jobs, "thr-cap"); len(got) != 1 || strings.Contains(got[0], "Decided.") {
		t.Fatalf("after a person's message: %v, want only theirs", got)
	}
}

// c11916 and c11917: one safety-release prompt a thread however many session
// rows it has, and none from a retry that finds the task held again.
func TestSafetyReleaseOncePerThreadAndOnlyWhileReleased(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Task"})
	if err != nil {
		t.Fatal(err)
	}
	t3Session(t, a, "dup-1", "/work/d", "thr-dup", iss.ID)
	t3Session(t, a, "dup-2", "/work/d", "thr-dup", iss.ID)
	ev := &Event{Kind: EvProjectUpdated, Field: "safety_released", IssueID: iss.ID, IssueKey: iss.Key, ProjectID: a.p.ID}
	jobs := len(a.jobs)
	if !a.s.deliverSafetyReleasedWakeup(a.ctx, a.admin, ev, "h1") {
		t.Fatal("delivery asked to be retried")
	}
	if got := threadJobs(t, a, jobs, "thr-dup"); len(got) != 1 {
		t.Fatalf("thread got %d prompts, want 1: %v", len(got), got)
	}

	held, err := a.s.CreateIssue(a.ctx, agentActor(a.admin, "google/antigravity"), IssueInput{
		Project: a.p.Key, Title: "Held", Agent: "google/antigravity", Description: "Run `sudo systemctl restart openllms` on host."})
	if err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	t3Session(t, a, "held", "/work/h", "thr-held", held.ID)
	ev = &Event{Kind: EvProjectUpdated, Field: "safety_released", IssueID: held.ID, IssueKey: held.Key, ProjectID: a.p.ID}
	jobs = len(a.jobs)
	if !a.s.deliverSafetyReleasedWakeup(a.ctx, a.admin, ev, "h2") {
		t.Fatal("a held task must drop the retry")
	}
	if got := threadJobs(t, a, jobs, "thr-held"); len(got) != 0 {
		t.Fatalf("held task woke its thread: %v", got)
	}
}

// c11913: a pending screen nobody waited on is no news when lifted.
func TestSafetyHeldOnlyWhenSomeoneCouldWait(t *testing.T) {
	a := newAPEnv(t)
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Task"})
	if err != nil {
		t.Fatal(err)
	}
	held := func(verdict string) bool {
		t.Helper()
		ok, err := a.s.safetyHeld(a.ctx, a.s.db.R, iss.ID, &TaskSafety{Verdict: verdict, Hash: "h"})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	status := func(cat string) {
		execWake(t, a, `UPDATE issues SET status_id = (SELECT id FROM statuses WHERE project_id = ? AND category = ? LIMIT 1) WHERE id = ?`, a.p.ID, cat, iss.ID)
	}
	status(CatTodo)
	if !held(SafetyPending) || !held(SafetyHold) {
		t.Error("an unclaimed To Do task is held by a pending screen and by a hold")
	}
	status(CatInProgress)
	if held(SafetyPending) || !held(SafetyHold) {
		t.Error("in progress: an unasked pending screen holds nobody, a hold does")
	}
	execWake(t, a, `INSERT OR REPLACE INTO task_safety(issue_id, text_hash, verdict, flags, rules, reason, model, error, attempts, created_at, updated_at)
		VALUES (?, 'h', ?, '[]', '[]', '', '', '', 1, 1, 1)`, iss.ID, SafetyPending)
	if !held(SafetyPending) {
		t.Error("a screen that was asked for is waited on")
	}
	status(CatDone)
	if held(SafetyPending) || held(SafetyHold) {
		t.Error("nobody waits on a finished task")
	}
}

// c11915: a retried stage message is dropped once the stage moved past it.
func TestStageRetryDroppedOnceSuperseded(t *testing.T) {
	a := newAPEnv(t)
	enableStructuredWake(t, a)
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Stage task"})
	if err != nil {
		t.Fatal(err)
	}
	runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/retry", "/work/s")
	if err != nil || len(runs) == 0 {
		t.Fatalf("StartStructuredWorkflow: %v", err)
	}
	st := runs[0]
	key := fmt.Sprintf("stage:%d:r%d:%s", st.ID, st.ReviewRound, st.State)
	ran := 0
	retry := func() int {
		a.s.enqueueStageRetry("test", key, func(context.Context) bool { ran++; return true })
		a.s.retryPendingEventWakeups(a.ctx)
		return ran
	}
	if retry() != 1 {
		t.Fatal("a current prompt is retried")
	}
	if _, err := a.s.AbortStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "stop"); err != nil {
		t.Fatal(err)
	}
	if retry() != 1 {
		t.Fatal("the prompt of an aborted stage was retried")
	}
}

// Audit 6029.1's sibling: the direct hand-off of a decision to a successor
// checks the person may still read the request, as a moved wakeup does.
func TestHandedDecisionChecksAccess(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	collab := a.user("handaccess", false)
	if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	ag := &Actor{User: collab.User, Agent: "google/antigravity"}
	old := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "hand-old", "box", "antigravity", "/work/h", "gemini-4-neon", "high", "thr-hand", "")
	ag.Session, ag.SessionMachine = old, "box"
	req, _, err := a.s.CreateRequest(a.ctx, ag, RequestInput{Kind: RequestAction, Project: a.p.Key, Title: "Ask"})
	if err != nil {
		t.Fatal(err)
	}
	endWake(t, a, old)
	if err := a.s.RemoveMember(a.ctx, a.admin, a.p.Key, collab.User.Username); err != nil {
		t.Fatal(err)
	}
	a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "hand-new", "box", "antigravity", "/work/h", "gemini-4-neon", "high", "thr-hand", "")
	if _, err := a.s.DecideRequest(a.ctx, a.admin, req.Ref, RequestDecision{Decision: "done", Note: "Done"}); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	var queued, delivered int
	if err := a.s.db.R.QueryRow(`SELECT (SELECT count(*) FROM session_messages WHERE step_key LIKE 'request:%'),
		(SELECT count(*) FROM requests WHERE id = ? AND delivered_at IS NOT NULL)`, req.ID).Scan(&queued, &delivered); err != nil {
		t.Fatal(err)
	}
	if queued != 0 || delivered != 0 {
		t.Fatalf("revoked user was handed the decision: %d messages, delivered %d", queued, delivered)
	}
}

// TestAudit6036_1_HookBundleAndPulseDeliverWakeups proves Audit 6036.1:
// safety_release:, pr_merge:, and handed request: wakeups on an idle non-Claude
// session without T3 thread or tmux pane are surfaced by SessionPulse,
// SessionBundle (+ SessionBundleAck), SessionOutstanding(OutstandingAtWaitBundled),
// and UserPromptSubmit — while explicit follow-up work still waits for start/stop.
func TestAudit6036_1_HookBundleAndPulseDeliverWakeups(t *testing.T) {
	a := newAPEnv(t)
	ag := agentActor(a.admin, "openai/codex")
	sid := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "codex-bare-1", "box", "codex", "/work/codex", "gpt-5", "high", "", "")
	execWake(t, a, `UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionIdle, sid)
	ag.Session, ag.SessionMachine = sid, "box"

	// Queue an explicit follow-up (must NOT be picked up by pulse/bundle/prompt).
	if _, err := a.s.queueMessage(a.ctx, sid, "Explicit follow-up task", "99:1", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if pending := a.s.pendingSessionsForMachine(a.ctx, ag, "box", []string{"codex-bare-1"}, false); len(pending) != 0 {
		t.Fatalf("explicit follow-up reported in pulse pending: %v", pending)
	}

	// 1. SessionPulse + SessionBundle + SessionBundleAck pick up pr_merge:,
	// safety_release:, and request: messages.
	for _, tc := range []struct {
		key  string
		body string
	}{
		{"pr_merge:10:1:merged:1", "Pull request me/app#10 merged."},
		{"safety_release:10:1:h1", "Safety hold released on APP-10."},
		{"request:10:decided:1", "Request APP:R-10 approved."},
	} {
		m, err := a.s.queueMessage(a.ctx, sid, tc.body, tc.key, messageFrom{}, false)
		if err != nil {
			t.Fatal(err)
		}
		// postToSession skips bare codex (no T3 thread, no tmux pane), leaving queued.
		if a.s.postToSession(a.ctx, sid, true) {
			t.Fatalf("%s: expected bare codex postToSession to skip", tc.key)
		}
		pending := a.s.pendingSessionsForMachine(a.ctx, ag, "box", []string{"codex-bare-1"}, false)
		if !slices.Contains(pending, "codex-bare-1") {
			t.Fatalf("%s: pulse pending = %v, want codex-bare-1", tc.key, pending)
		}
		out, err := a.s.SessionOutstanding(a.ctx, ag, OutstandingAtWaitBundled)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(out.MessageIDs, m.ID) || !strings.Contains(out.Lines, tc.body) {
			t.Fatalf("%s: SessionOutstanding(wait_bundle) missed wakeup: %+v", tc.key, out)
		}
		bundle, err := a.s.SessionBundle(a.ctx, ag)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(bundle.MessageIDs, m.ID) || !strings.Contains(bundle.Text, tc.body) {
			t.Fatalf("%s: SessionBundle missed wakeup: %+v", tc.key, bundle)
		}
		if strings.Contains(bundle.Text, "Explicit follow-up task") {
			t.Fatalf("%s: SessionBundle unexpectedly bundled explicit follow-up", tc.key)
		}
		if err := a.s.SessionBundleAck(a.ctx, ag, bundle.RequestIDs, bundle.MessageIDs); err != nil {
			t.Fatal(err)
		}
		if pending := a.s.pendingSessionsForMachine(a.ctx, ag, "box", []string{"codex-bare-1"}, false); len(pending) != 0 {
			t.Fatalf("%s: after ack, pulse pending = %v, want empty", tc.key, pending)
		}
	}

	// 2. UserPromptSubmit delivers all three wakeup kinds while leaving explicit
	// follow-ups queued for Stop.
	for _, tc := range []struct {
		key  string
		body string
	}{
		{"pr_merge:11:1:merged:2", "Pull request me/app#11 merged."},
		{"safety_release:11:1:h2", "Safety hold released on APP-11."},
		{"request:11:decided:2", "Request APP:R-11 approved."},
	} {
		if _, err := a.s.queueMessage(a.ctx, sid, tc.body, tc.key, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
	}
	res, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
		Machine:   "box",
		SessionID: "codex-bare-1",
		CLI:       "codex",
		Cwd:       "/work/codex",
		Event:     "UserPromptSubmit",
		Prompt:    "continue",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Messages) != 3 {
		t.Fatalf("UserPromptSubmit delivered %d messages, want 3: %+v", len(res.Messages), res.Messages)
	}
	var followupState string
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = '99:1'`).Scan(&followupState); err != nil || followupState != MessageQueued {
		t.Fatalf("explicit follow-up state = %q (%v), want queued", followupState, err)
	}
}

// TestAudit6036_2_NonT3WorktreeRestartSurvivesEventsWhileEnded proves Audit
// 6036.2 and all its siblings across PR-merge watches, safety releases, stage
// aborts, and stage handoffs: an event arriving after a non-T3 session ends
// (within orphanMessageAge) is preserved for a worktree restart (or delivered
// immediately to an already-live worktree successor) instead of being expired
// or dropped.
func TestAudit6036_2_NonT3WorktreeRestartSurvivesEventsWhileEnded(t *testing.T) {
	t.Run("PRMergeWatchSurvivesEndBeforeMerge", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		attachTestRepo(t, a.env, a.p, "me/app")
		waiting, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Waiting task"})
		if err != nil {
			t.Fatal(err)
		}
		other, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Other task"})
		if err != nil {
			t.Fatal(err)
		}
		ag := agentActor(a.admin, "openai/codex")

		// 1. Subscribe non-T3 session -> end it -> merge PR -> restart on another
		// task (must not steal) -> plain restart in same worktree (must receive).
		execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at)
			VALUES ((SELECT min(id) FROM forges), 'me/app', 71, 'https://git.example.com/me/app/pulls/71', 'open', 'PR 71', 1, 1)`)
		var pr71 int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 71`).Scan(&pr71); err != nil {
			t.Fatal(err)
		}
		old := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "nont3-old-71", "box", "codex", "/work/pr71", "gpt-5", "high", "", "")
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, waiting.ID, old)
		agOld := *ag
		agOld.Session = old
		if _, err := a.s.SubscribePRMerge(a.ctx, &agOld, pr71, PRMergeNotifyInput{Note: "rebase after #71"}); err != nil {
			t.Fatal(err)
		}
		endWake(t, a, old)

		// Merge PR #71 while old is ended (within orphanMessageAge).
		execWake(t, a, `UPDATE pull_requests SET state = 'merged', merge_sha = 'abc7171', updated_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), pr71)
		a.s.onPRMergeNotify(a.ctx, &Event{Kind: evPRStateEnded, Private: true, Data: map[string]any{"pr_id": pr71, "state": "merged", "merge_sha": "abc7171"}})

		var subState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM pr_merge_subscriptions WHERE pr_id = ? AND session_id = ?`, pr71, old).Scan(&subState); err != nil {
			t.Fatal(err)
		}
		if subState == PRMergeSubExpired {
			t.Fatalf("6036.2: non-T3 watch expired immediately on ended session within orphanMessageAge")
		}
		// Start a session on another task: must NOT steal the wakeup.
		onOther := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "nont3-other-71", "box", "codex", "/work/pr71", "gpt-5", "high", "", "")
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, other.ID, onOther)
		xOther, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, onOther), a.clockNow().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error { return a.s.moveOrphanMessages(a.ctx, t, xOther) }); err != nil {
			t.Fatal(err)
		}
		var msgOn int64
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key LIKE ?`, fmt.Sprintf("pr_merge:%d:%%", pr71)).Scan(&msgOn); err != nil {
			t.Fatal(err)
		}
		if msgOn != old {
			t.Fatalf("pr_merge wakeup stolen by another task's session %d, want %d", msgOn, old)
		}

		// Plain restart in the same worktree receives the parked pr_merge: message.
		next := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "nont3-next-71", "box", "codex", "/work/pr71", "gpt-5", "high", "", "")
		xNext, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, next), a.clockNow().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error { return a.s.moveOrphanMessages(a.ctx, t, xNext) }); err != nil {
			t.Fatal(err)
		}
		var msgState, msgBody string
		if err := a.s.db.R.QueryRow(`SELECT session_id, state, body FROM session_messages WHERE step_key LIKE ?`, fmt.Sprintf("pr_merge:%d:%%", pr71)).Scan(&msgOn, &msgState, &msgBody); err != nil {
			t.Fatal(err)
		}
		if msgOn != next || msgState != MessageQueued || !strings.Contains(msgBody, "rebase after #71") {
			t.Fatalf("after worktree restart: session=%d (want %d) state=%q body=%q", msgOn, next, msgState, msgBody)
		}

		// 2. If a live worktree successor ALREADY exists when old ends and PR
		// merges, onPRMergeNotify delivers directly to that live successor.
		execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at)
			VALUES ((SELECT min(id) FROM forges), 'me/app', 72, 'https://git.example.com/me/app/pulls/72', 'open', 'PR 72', 1, 1)`)
		var pr72 int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 72`).Scan(&pr72); err != nil {
			t.Fatal(err)
		}
		old72 := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "nont3-old-72", "box", "codex", "/work/pr72", "gpt-5", "high", "", "")
		live72 := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "nont3-live-72", "box", "codex", "/work/pr72", "gpt-5", "high", "", "")
		ag72 := *ag
		ag72.Session = old72
		if _, err := a.s.SubscribePRMerge(a.ctx, &ag72, pr72, PRMergeNotifyInput{}); err != nil {
			t.Fatal(err)
		}
		endWake(t, a, old72)
		execWake(t, a, `UPDATE pull_requests SET state = 'merged', updated_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), pr72)
		a.s.onPRMergeNotify(a.ctx, &Event{Kind: evPRStateEnded, Private: true, Data: map[string]any{"pr_id": pr72, "state": "merged"}})
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key LIKE ?`, fmt.Sprintf("pr_merge:%d:%%", pr72)).Scan(&msgOn); err != nil {
			t.Fatal(err)
		}
		if msgOn != live72 {
			t.Fatalf("already-live worktree successor did not receive pr_merge directly: session=%d, want %d", msgOn, live72)
		}

		// 3. Abandoned parked wakeup expires via expireOrphanNews after orphanMessageAge.
		execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at)
			VALUES ((SELECT min(id) FROM forges), 'me/app', 73, 'https://git.example.com/me/app/pulls/73', 'open', 'PR 73', 1, 1)`)
		var pr73 int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 73`).Scan(&pr73); err != nil {
			t.Fatal(err)
		}
		old73 := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "nont3-old-73", "box", "codex", "/work/pr73", "gpt-5", "high", "", "")
		ag73 := *ag
		ag73.Session = old73
		if _, err := a.s.SubscribePRMerge(a.ctx, &ag73, pr73, PRMergeNotifyInput{}); err != nil {
			t.Fatal(err)
		}
		endWake(t, a, old73)
		execWake(t, a, `UPDATE pull_requests SET state = 'merged', updated_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), pr73)
		a.s.onPRMergeNotify(a.ctx, &Event{Kind: evPRStateEnded, Private: true, Data: map[string]any{"pr_id": pr73, "state": "merged"}})
		a.tick(orphanMessageAge + time.Hour)
		a.s.expireOrphanNews(a.ctx)
		if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key LIKE ?`, fmt.Sprintf("pr_merge:%d:%%", pr73)).Scan(&msgState); err != nil {
			t.Fatal(err)
		}
		if msgState != "cancelled" {
			t.Fatalf("abandoned parked pr_merge wakeup after orphanMessageAge: state = %q, want cancelled", msgState)
		}
	})

	t.Run("SafetyReleaseSurvivesNonT3EndAndQuiet", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		held, err := a.s.CreateIssue(a.ctx, agentActor(a.admin, "openai/codex"), IssueInput{
			Project: a.p.Key, Title: "Held for non-T3", Agent: "openai/codex", Description: "Run `sudo systemctl restart openllms` on host.",
		})
		if err != nil {
			t.Fatal(err)
		}
		a.s.Wait()
		ag := agentActor(a.admin, "openai/codex")
		ended := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "safe-ended", "box", "codex", "/work/safe", "gpt-5", "high", "", "")
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, held.ID, ended)
		endWake(t, a, ended)
		leftAlone := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "safe-left", "box", "codex", "/work/safe-left", "gpt-5", "high", "", "")
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ?, left_alone_at = ? WHERE id = ?`, held.ID, a.clockNow().UnixMilli(), leftAlone)

		det, err := a.s.GetIssue(a.ctx, a.admin, held.Key)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, held.Key, det.Safety.Hash); err != nil || !ok {
			t.Fatalf("ReleaseSafetyScreen = (%v, %v)", ok, err)
		}
		a.s.Wait()

		// Open leave-alone non-T3 session kept the safety_release message.
		var leftCount int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND state = 'queued' AND step_key LIKE 'safety_release:%'`, leftAlone).Scan(&leftCount); err != nil || leftCount != 1 {
			t.Fatalf("leave-alone non-T3 session safety_release count = %d (%v), want 1", leftCount, err)
		}
		// Restarting in the ended session's worktree inherits the parked safety_release.
		next := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "safe-next", "box", "codex", "/work/safe", "gpt-5", "high", "", "")
		xNext, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, next), a.clockNow().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error { return a.s.moveOrphanMessages(a.ctx, t, xNext) }); err != nil {
			t.Fatal(err)
		}
		var nextCount int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND state = 'queued' AND step_key LIKE 'safety_release:%'`, next).Scan(&nextCount); err != nil || nextCount != 1 {
			t.Fatalf("worktree restart safety_release count = %d (%v), want 1", nextCount, err)
		}
	})

	t.Run("StageHandoffAndAbortSurviveNonT3End", func(t *testing.T) {
		a := newAPEnv(t)
		enableStructuredWake(t, a)
		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Non-T3 stage task"})
		if err != nil {
			t.Fatal(err)
		}
		ag := agentActor(a.admin, "openai/codex")
		old := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "stage-old", "box", "codex", "/work/stage-wt", "gpt-5", "high", "", "")
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, old)
		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/nont3-stage", "/work/stage-wt")
		if err != nil || len(runs) == 0 {
			t.Fatalf("StartStructuredWorkflow: %v", err)
		}
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, old, runs[0].ID)
		runs[0].SessionID = &old
		endWake(t, a, old)

		// 1. Active stage prompt parked on ended non-T3 session follows worktree
		// restart and rebinds structured_stage_runs.session_id.
		issRow, err := a.s.issueByID(a.ctx, a.s.db.R, iss.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		stageKey := fmt.Sprintf("stage:%d:r%d:%s", runs[0].ID, runs[0].ReviewRound, runs[0].State)
		a.s.deliverStageMessage(a.ctx, issRow, runs[0], "Continue working on stage.", stageKey)
		next := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "stage-next", "box", "codex", "/work/stage-wt", "gpt-5", "high", "", "")
		xNext, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, next), a.clockNow().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error { return a.s.moveOrphanMessages(a.ctx, t, xNext) }); err != nil {
			t.Fatal(err)
		}
		var msgOn, stageSess int64
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ?`, stageKey).Scan(&msgOn); err != nil {
			t.Fatal(err)
		}
		if err := a.s.db.R.QueryRow(`SELECT coalesce(session_id, 0) FROM structured_stage_runs WHERE id = ?`, runs[0].ID).Scan(&stageSess); err != nil {
			t.Fatal(err)
		}
		if msgOn != next || stageSess != next {
			t.Fatalf("stage prompt after worktree restart: msgOn=%d stageSess=%d, want %d", msgOn, stageSess, next)
		}

		// 2. Stage abort while non-T3 session is ended parks abort notice for next
		// worktree restart.
		endWake(t, a, next)
		if _, err := a.s.AbortStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "aborted during restart"); err != nil {
			t.Fatal(err)
		}
		a.s.Wait()
		afterAbort := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "stage-after-abort", "box", "codex", "/work/stage-wt", "gpt-5", "high", "", "")
		xAfter, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, afterAbort), a.clockNow().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error { return a.s.moveOrphanMessages(a.ctx, t, xAfter) }); err != nil {
			t.Fatal(err)
		}
		var abortCount int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND state = 'queued' AND step_key LIKE 'stage:%:aborted:%'`, afterAbort).Scan(&abortCount); err != nil || abortCount != 1 {
			t.Fatalf("stage abort after non-T3 restart: count = %d (%v), want 1", abortCount, err)
		}
	})
}

// TestAudit6036_3_ClearAndRestartRecheckWakeupsAndMergeWatches proves Audit
// 6036.3: carryOverClear and moveOrphanMergeWatches re-check threadWakeupCurrent
// (access, safety hold state, stage currency, watch expiry) and cancel stale or
// unauthorized wakeups and merge watches instead of carrying them blindly.
func TestAudit6036_3_ClearAndRestartRecheckWakeupsAndMergeWatches(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	attachTestRepo(t, a.env, a.p, "me/app")

	// 1. Revoked user's wakeups and waiting merge watch are cancelled on /clear.
	collab := a.user("clear-revoked", false)
	if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Access revoked task"})
	if err != nil {
		t.Fatal(err)
	}
	ag := &Actor{User: collab.User, Agent: "anthropic/claude"}
	oldRes, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{Machine: "box", SessionID: "clr-rev-old", CLI: "claude", Cwd: "/work/clr-rev", Event: "SessionStart"}})
	if err != nil {
		t.Fatal(err)
	}
	nextRes, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{Machine: "box", SessionID: "clr-rev-new", CLI: "claude", Cwd: "/work/clr-rev", Event: "SessionStart"}})
	if err != nil {
		t.Fatal(err)
	}
	oldID, nextID := oldRes.Session, nextRes.Session
	agOld := *ag
	agOld.Session, agOld.SessionMachine = oldID, "box"
	req, _, err := a.s.CreateRequest(a.ctx, &agOld, RequestInput{Kind: RequestAction, Project: a.p.Key, Issue: iss.Key, Title: "Revoked ask"})
	if err != nil {
		t.Fatal(err)
	}
	execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at)
		VALUES ((SELECT min(id) FROM forges), 'me/app', 81, 'https://git.example.com/me/app/pulls/81', 'open', 'PR 81', 1, 1)`)
	var pr81 int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 81`).Scan(&pr81); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.SubscribePRMerge(a.ctx, &agOld, pr81, PRMergeNotifyInput{}); err != nil {
		t.Fatal(err)
	}
	prMsgKey := fmt.Sprintf("pr_merge:%d:1:merged:1", pr81)
	reqMsgKey := fmt.Sprintf("request:%d:decided:1", req.ID)
	if _, err := a.s.queueMessage(a.ctx, oldID, "PR merged", prMsgKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.queueMessage(a.ctx, oldID, "Request decided", reqMsgKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	// Revoke project access before /clear.
	if err := a.s.RemoveMember(a.ctx, a.admin, a.p.Key, collab.User.Username); err != nil {
		t.Fatal(err)
	}
	now := a.clockNow().UnixMilli()
	execWake(t, a, `INSERT INTO session_events(session_id, created_at, kind, detail) VALUES (?, ?, 'started', 'clear')`, nextID, now)
	xOld, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, oldID), now)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error { return a.s.carryOverClear(a.ctx, t, xOld, now, true) }); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{prMsgKey, reqMsgKey} {
		var on int64
		var st string
		if err := a.s.db.R.QueryRow(`SELECT session_id, state FROM session_messages WHERE step_key = ?`, key).Scan(&on, &st); err != nil {
			t.Fatal(err)
		}
		if on == nextID || st != "cancelled" {
			t.Fatalf("6036.3 /clear %s: session=%d state=%q, want cancelled on %d", key, on, st, oldID)
		}
	}
	var subOn int64
	var subState string
	if err := a.s.db.R.QueryRow(`SELECT session_id, state FROM pr_merge_subscriptions WHERE pr_id = ?`, pr81).Scan(&subOn, &subState); err != nil {
		t.Fatal(err)
	}
	if subOn == nextID || subState != PRMergeSubCancelled {
		t.Fatalf("6036.3 /clear merge watch: session=%d state=%q, want cancelled on %d", subOn, subState, oldID)
	}

	// 2. Re-held task's safety_release wakeup is cancelled on /clear.
	held, err := a.s.CreateIssue(a.ctx, agentActor(a.admin, "anthropic/claude"), IssueInput{
		Project: a.p.Key, Title: "Held again before clear", Agent: "anthropic/claude", Description: "Run `sudo systemctl restart openllms` on host.",
	})
	if err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	admOld := t3Session(t, a, "clr-held-old", "/work/clr-held", "", held.ID)
	admNew := t3Session(t, a, "clr-held-new", "/work/clr-held", "", 0)
	heldKey := fmt.Sprintf("safety_release:%d:1:h", held.ID)
	if _, err := a.s.queueMessage(a.ctx, admOld.Session, "Released", heldKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	execWake(t, a, `INSERT INTO session_events(session_id, created_at, kind, detail) VALUES (?, ?, 'started', 'clear')`, admNew.Session, now)
	xAdmOld, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, admOld.Session), now)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error { return a.s.carryOverClear(a.ctx, t, xAdmOld, now, true) }); err != nil {
		t.Fatal(err)
	}
	var heldOn int64
	var heldState string
	if err := a.s.db.R.QueryRow(`SELECT session_id, state FROM session_messages WHERE step_key = ?`, heldKey).Scan(&heldOn, &heldState); err != nil {
		t.Fatal(err)
	}
	if heldOn == admNew.Session || heldState != "cancelled" {
		t.Fatalf("6036.3 /clear re-held safety_release: session=%d state=%q, want cancelled on %d", heldOn, heldState, admOld.Session)
	}

	// 3. Worktree restart (moveOrphanMergeWatches) also cancels unauthorized watches.
	collab2 := a.user("restart-revoked", false)
	if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, collab2.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	ag2 := &Actor{User: collab2.User, Agent: "openai/codex"}
	rOld := a.s.EnsureCLISessionWithDelivery(a.ctx, ag2, "rst-rev-old", "box", "codex", "/work/rst-rev", "gpt-5", "high", "", "")
	ag2Old := *ag2
	ag2Old.Session = rOld
	if _, err := a.s.SubscribePRMerge(a.ctx, &ag2Old, pr81, PRMergeNotifyInput{}); err != nil {
		t.Fatal(err)
	}
	endWake(t, a, rOld)
	if err := a.s.RemoveMember(a.ctx, a.admin, a.p.Key, collab2.User.Username); err != nil {
		t.Fatal(err)
	}
	rNext := a.s.EnsureCLISessionWithDelivery(a.ctx, ag2, "rst-rev-new", "box", "codex", "/work/rst-rev", "gpt-5", "high", "", "")
	xRNext, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, rNext), now)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error { return a.s.moveOrphanMessages(a.ctx, t, xRNext) }); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT session_id, state FROM pr_merge_subscriptions WHERE pr_id = ? AND user_id = ?`, pr81, collab2.ID()).Scan(&subOn, &subState); err != nil {
		t.Fatal(err)
	}
	if subOn == rNext || subState != PRMergeSubCancelled {
		t.Fatalf("moveOrphanMergeWatches revoked user: session=%d state=%q, want cancelled on %d", subOn, subState, rOld)
	}
}

// TestAudit6044_1_StartFirstClearAndWorktreeFaultRecovery proves Audit 6044.1:
// when SessionStart(source=clear) arrives before SessionEnd(reason=clear) and
// threadWakeupCurrent hits a transient read fault during carryOverClear,
// queued wakeups and waiting non-T3 merge watches are NOT stranded forever on
// the ended session: once the fault clears, both periodic repostQueuedNews
// (rehomeWorktreeWakeups / rehomeWorktreeMergeWatches) and the replacement
// session's next UserPromptSubmit hook (moveOrphanWakeups) recover them, while
// still enforcing task isolation and T3 thread isolation.
func TestAudit6044_1_StartFirstClearAndWorktreeFaultRecovery(t *testing.T) {
	t.Run("StartFirstClearRecoversOnRepostQueuedNews", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		attachTestRepo(t, a.env, a.p, "me/app")
		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Clear recovery task"})
		if err != nil {
			t.Fatal(err)
		}
		a.s.Wait()
		execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at)
			VALUES ((SELECT min(id) FROM forges), 'me/app', 84, 'https://git.example.com/me/app/pulls/84', 'open', 'PR 84', 1, 1)`)
		var pr84 int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 84`).Scan(&pr84); err != nil {
			t.Fatal(err)
		}

		ag := &Actor{User: a.admin.User, Agent: "anthropic/claude"}
		oldRes, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{Machine: "box", SessionID: "clr-6044-old-a", CLI: "claude", Cwd: "/work/clr-6044-a", Event: "SessionStart"}})
		if err != nil {
			t.Fatal(err)
		}
		oldID := oldRes.Session
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, oldID)
		agOld := *ag
		agOld.Session, agOld.SessionMachine = oldID, "box"
		if _, err := a.s.SubscribePRMerge(a.ctx, &agOld, pr84, PRMergeNotifyInput{Note: "rebase after 84"}); err != nil {
			t.Fatal(err)
		}
		safeKey := fmt.Sprintf("safety_release:%d:%d:h1", iss.ID, oldID)
		prKey := fmt.Sprintf("pr_merge:%d:1:merged:1", pr84)
		if _, err := a.s.queueMessage(a.ctx, oldID, "Safety released.", safeKey, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.queueMessage(a.ctx, oldID, "PR merged.", prKey, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}

		// Start replacement session BEFORE ending the old one (start-first /clear).
		newRes, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{Machine: "box", SessionID: "clr-6044-new-a", CLI: "claude", Cwd: "/work/clr-6044-a", Event: "SessionStart", Source: "clear"}})
		if err != nil {
			t.Fatal(err)
		}
		newID := newRes.Session
		a.s.Wait()

		// Inject a transient DB read fault so threadWakeupCurrent fails during SessionEnd's carryOverClear.
		setFail := installReadFault(t, a.s)
		setFail("FROM users")
		if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{Machine: "box", SessionID: "clr-6044-old-a", CLI: "claude", Cwd: "/work/clr-6044-a", Event: "SessionEnd", EndReason: "clear"}}); err != nil {
			t.Fatal(err)
		}
		setFail("")

		// While faulted, carryOverClear failed closed and kept rows queued/waiting on oldID.
		for _, key := range []string{safeKey, prKey} {
			var on int64
			var st string
			if err := a.s.db.R.QueryRow(`SELECT session_id, state FROM session_messages WHERE step_key = ?`, key).Scan(&on, &st); err != nil {
				t.Fatal(err)
			}
			if on != oldID || st != MessageQueued {
				t.Fatalf("after faulted carryOverClear %s: session=%d state=%q, want queued on %d", key, on, st, oldID)
			}
		}
		var subOn int64
		var subState string
		if err := a.s.db.R.QueryRow(`SELECT session_id, state FROM pr_merge_subscriptions WHERE pr_id = ?`, pr84).Scan(&subOn, &subState); err != nil {
			t.Fatal(err)
		}
		if subOn != oldID || subState != PRMergeSubWaiting {
			t.Fatalf("after faulted carryOverClear watch: session=%d state=%q, want waiting on %d", subOn, subState, oldID)
		}

		// Once the fault clears, repostQueuedNews self-heals both wakeups and the waiting watch onto newID.
		a.s.repostQueuedNews(a.ctx)
		for _, key := range []string{safeKey, prKey} {
			var on int64
			var st string
			if err := a.s.db.R.QueryRow(`SELECT session_id, state FROM session_messages WHERE step_key = ?`, key).Scan(&on, &st); err != nil {
				t.Fatal(err)
			}
			if on != newID || (st != MessageQueued && st != MessageSending && st != MessageDelivered) {
				t.Fatalf("after repostQueuedNews %s: session=%d state=%q, want active on %d", key, on, st, newID)
			}
		}
		if err := a.s.db.R.QueryRow(`SELECT session_id, state FROM pr_merge_subscriptions WHERE pr_id = ?`, pr84).Scan(&subOn, &subState); err != nil {
			t.Fatal(err)
		}
		if subOn != newID || subState != PRMergeSubWaiting {
			t.Fatalf("after repostQueuedNews watch: session=%d state=%q, want waiting on %d", subOn, subState, newID)
		}
	})

	t.Run("StartFirstClearRecoversOnNextHookBeforeTick", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		attachTestRepo(t, a.env, a.p, "me/app")
		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Hook recovery task"})
		if err != nil {
			t.Fatal(err)
		}
		a.s.Wait()
		execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at)
			VALUES ((SELECT min(id) FROM forges), 'me/app', 85, 'https://git.example.com/me/app/pulls/85', 'open', 'PR 85', 1, 1)`)
		var pr85 int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 85`).Scan(&pr85); err != nil {
			t.Fatal(err)
		}

		ag := &Actor{User: a.admin.User, Agent: "anthropic/claude"}
		oldRes, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{Machine: "box", SessionID: "clr-6044-old-b", CLI: "claude", Cwd: "/work/clr-6044-b", Event: "SessionStart"}})
		if err != nil {
			t.Fatal(err)
		}
		oldID := oldRes.Session
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, oldID)
		agOld := *ag
		agOld.Session, agOld.SessionMachine = oldID, "box"
		if _, err := a.s.SubscribePRMerge(a.ctx, &agOld, pr85, PRMergeNotifyInput{}); err != nil {
			t.Fatal(err)
		}
		safeKey := fmt.Sprintf("safety_release:%d:%d:h2", iss.ID, oldID)
		if _, err := a.s.queueMessage(a.ctx, oldID, "Safety released for hook test.", safeKey, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}

		// Start replacement session BEFORE ending old session.
		newRes, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{Machine: "box", SessionID: "clr-6044-new-b", CLI: "claude", Cwd: "/work/clr-6044-b", Event: "SessionStart", Source: "clear"}})
		if err != nil {
			t.Fatal(err)
		}
		newID := newRes.Session
		a.s.Wait()

		setFail := installReadFault(t, a.s)
		setFail("FROM users")
		if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{Machine: "box", SessionID: "clr-6044-old-b", CLI: "claude", Cwd: "/work/clr-6044-b", Event: "SessionEnd", EndReason: "clear"}}); err != nil {
			t.Fatal(err)
		}
		setFail("")

		// Without waiting for repostQueuedNews, the next UserPromptSubmit hook on newID recovers and delivers the wakeup.
		promptRes, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{Machine: "box", SessionID: "clr-6044-new-b", CLI: "claude", Cwd: "/work/clr-6044-b", Event: "UserPromptSubmit", Prompt: "continue"}})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(promptRes.Text, "Safety released for hook test.") {
			t.Fatalf("UserPromptSubmit text = %q, want recovered safety_release wakeup", promptRes.Text)
		}
		var on int64
		var st string
		if err := a.s.db.R.QueryRow(`SELECT session_id, state FROM session_messages WHERE step_key = ?`, safeKey).Scan(&on, &st); err != nil {
			t.Fatal(err)
		}
		if on != newID || st != MessageDelivered {
			t.Fatalf("after UserPromptSubmit %s: session=%d state=%q, want delivered on %d", safeKey, on, st, newID)
		}
		var subOn int64
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM pr_merge_subscriptions WHERE pr_id = ?`, pr85).Scan(&subOn); err != nil {
			t.Fatal(err)
		}
		if subOn != newID {
			t.Fatalf("after UserPromptSubmit watch: session=%d, want %d", subOn, newID)
		}
	})

	t.Run("WorktreeRehomePreservesTaskAndT3ThreadIsolation", func(t *testing.T) {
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
		a.s.Wait()

		// 1. Ended non-T3 session on Task A must NOT hand its wakeup to a live worktree session on Task B.
		ag := &Actor{User: a.admin.User, Agent: "anthropic/claude"}
		oldA, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{Machine: "box", SessionID: "iso-a", CLI: "claude", Cwd: "/work/iso", Event: "SessionStart"}})
		if err != nil {
			t.Fatal(err)
		}
		liveB, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{Machine: "box", SessionID: "iso-b", CLI: "claude", Cwd: "/work/iso", Event: "SessionStart"}})
		if err != nil {
			t.Fatal(err)
		}
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issA.ID, oldA.Session)
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issB.ID, liveB.Session)
		keyA := fmt.Sprintf("safety_release:%d:%d:iso", issA.ID, oldA.Session)
		if _, err := a.s.queueMessage(a.ctx, oldA.Session, "Task A released.", keyA, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
		endWake(t, a, oldA.Session)
		a.s.repostQueuedNews(a.ctx)
		var on int64
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ?`, keyA).Scan(&on); err != nil {
			t.Fatal(err)
		}
		if on != oldA.Session {
			t.Fatalf("Task A wakeup moved to Task B session %d, want kept on %d", on, oldA.Session)
		}

		// 2. Ended T3 thread A wakeup must NOT be stolen by sibling T3 thread B starting in the same worktree.
		thrA := t3Session(t, a, "iso-t3-a", "/work/iso-t3", "thr-iso-a", issA.ID)
		keyT3 := fmt.Sprintf("safety_release:%d:%d:t3iso", issA.ID, thrA.Session)
		if _, err := a.s.queueMessage(a.ctx, thrA.Session, "Thread A released.", keyT3, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
		endWake(t, a, thrA.Session)
		thrB := t3Session(t, a, "iso-t3-b", "/work/iso-t3", "thr-iso-b", 0)
		xB, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, thrB.Session), a.clockNow().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error { return a.s.moveOrphanMessages(a.ctx, tx, xB) }); err != nil {
			t.Fatal(err)
		}
		a.s.repostQueuedNews(a.ctx)
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ?`, keyT3).Scan(&on); err != nil {
			t.Fatal(err)
		}
		if on != thrA.Session {
			t.Fatalf("T3 thread A wakeup stolen by sibling thread B session %d, want kept on %d", on, thrA.Session)
		}
	})
}

// TestAudit6044_2_IssueWakeupSkipsOpenWaitingSiblingsInCoveredWorktree proves
// Audit 6044.2: when an issue has a push-live non-T3 session in a worktree,
// safety-release wakeups do NOT also park duplicate messages on open
// leave-alone or quiet (>24h) non-T3 siblings in that same checkout; and in an
// uncovered worktree with multiple waiting non-T3 siblings, only one is parked.
func TestAudit6044_2_IssueWakeupSkipsOpenWaitingSiblingsInCoveredWorktree(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	held, err := a.s.CreateIssue(a.ctx, agentActor(a.admin, "anthropic/claude"), IssueInput{
		Project: a.p.Key, Title: "Covered worktree safety hold", Agent: "anthropic/claude",
		Description: "Run `sudo systemctl restart openllms` on host.",
	})
	if err != nil {
		t.Fatal(err)
	}
	a.s.Wait()

	ag := agentActor(a.admin, "openai/codex")
	nowMS := a.clockNow().UnixMilli()
	// Covered worktree /work/cov: one push-live, one open leave-alone, one open quiet (>24h).
	live := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "cov-live", "box", "codex", "/work/cov", "gpt-5", "high", "", "")
	left := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "cov-left", "box", "codex", "/work/cov", "gpt-5", "high", "", "")
	quiet := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "cov-quiet", "box", "codex", "/work/cov", "gpt-5", "high", "", "")
	execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id IN (?, ?, ?)`, held.ID, live, left, quiet)
	execWake(t, a, `UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, nowMS, left)
	execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, nowMS-(25*time.Hour).Milliseconds(), quiet)

	// Uncovered worktree /work/uncov: two open waiting non-T3 siblings (leave-alone + quiet) -> only one parked.
	uncovLeft := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "uncov-left", "box", "codex", "/work/uncov", "gpt-5", "high", "", "")
	uncovQuiet := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "uncov-quiet", "box", "codex", "/work/uncov", "gpt-5", "high", "", "")
	execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id IN (?, ?)`, held.ID, uncovLeft, uncovQuiet)
	execWake(t, a, `UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, nowMS, uncovLeft)
	execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, nowMS-(25*time.Hour).Milliseconds(), uncovQuiet)

	det, err := a.s.GetIssue(a.ctx, a.admin, held.Key)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, held.Key, det.Safety.Hash); err != nil || !ok {
		t.Fatalf("ReleaseSafetyScreen = (%v, %v)", ok, err)
	}
	a.s.Wait()

	countOn := func(sid int64) int {
		var n int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key LIKE 'safety_release:%'`, sid).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := countOn(live); got != 1 {
		t.Fatalf("live session safety_release count = %d, want 1", got)
	}
	if got := countOn(left); got != 0 {
		t.Fatalf("6044.2: leave-alone sibling in covered worktree got %d safety_release rows, want 0", got)
	}
	if got := countOn(quiet); got != 0 {
		t.Fatalf("6044.2: quiet (>24h) sibling in covered worktree got %d safety_release rows, want 0", got)
	}
	if totalUncov := countOn(uncovLeft) + countOn(uncovQuiet); totalUncov != 1 {
		t.Fatalf("6044.2: uncovered worktree with two open waiting siblings got %d safety_release rows (left=%d, quiet=%d), want 1",
			totalUncov, countOn(uncovLeft), countOn(uncovQuiet))
	}
}

// TestAudit6044_3_StageAbortSkipsOpenWaitingSiblingsInCoveredWorktree proves
// Audit 6044.3: deliverStageAbortedWakeup enforces order-independent worktree
// coverage via wakeTargetSet, so a leave-alone or quiet (>24h) non-T3 session
// in the same worktree as a live woken session (whether recorded before,
// after, or resolved via live fallback) never receives a duplicate abort notice.
func TestAudit6044_3_StageAbortSkipsOpenWaitingSiblingsInCoveredWorktree(t *testing.T) {
	t.Run("RecordedLeaveAloneAndQuietWithLiveSibling", func(t *testing.T) {
		a := newAPEnv(t)
		enableStructuredWake(t, a)
		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Stage abort worktree dedup"})
		if err != nil {
			t.Fatal(err)
		}
		ag := agentActor(a.admin, "openai/codex")
		nowMS := a.clockNow().UnixMilli()
		left := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "ab-left", "box", "codex", "/work/ab-wt", "gpt-5", "high", "", "")
		quiet := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "ab-quiet", "box", "codex", "/work/ab-wt", "gpt-5", "high", "", "")
		live := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "ab-live", "box", "codex", "/work/ab-wt", "gpt-5", "high", "", "")
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id IN (?, ?, ?)`, iss.ID, left, quiet, live)
		execWake(t, a, `UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, nowMS, left)
		execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, nowMS-(25*time.Hour).Milliseconds(), quiet)

		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/ab-wt", "/work/ab-wt")
		if err != nil || len(runs) < 3 {
			t.Fatalf("StartStructuredWorkflow: runs=%d err=%v", len(runs), err)
		}
		// Record leave-alone first, quiet second, live third so order-independence is exercised.
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, left, runs[0].ID)
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, quiet, runs[1].ID)
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, live, runs[2].ID)

		if _, err := a.s.AbortStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "covered worktree abort"); err != nil {
			t.Fatal(err)
		}
		a.s.Wait()

		countAbort := func(sid int64) int {
			var n int
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key LIKE 'stage:%:aborted:%'`, sid).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if got := countAbort(live); got != 1 {
			t.Fatalf("live session stage abort count = %d, want 1", got)
		}
		if got := countAbort(left); got != 0 {
			t.Fatalf("6044.3: leave-alone sibling in covered worktree got %d abort messages, want 0", got)
		}
		if got := countAbort(quiet); got != 0 {
			t.Fatalf("6044.3: quiet (>24h) sibling in covered worktree got %d abort messages, want 0", got)
		}
	})

	t.Run("RecordedLeaveAloneWithLiveFallbackSibling", func(t *testing.T) {
		a := newAPEnv(t)
		enableStructuredWake(t, a)
		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Stage abort fallback dedup"})
		if err != nil {
			t.Fatal(err)
		}
		ag := agentActor(a.admin, "openai/codex")
		nowMS := a.clockNow().UnixMilli()
		left := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "abf-left", "box", "codex", "/work/abf-wt", "gpt-5", "high", "", "")
		ended := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "abf-ended", "box", "codex", "/work/abf-wt", "gpt-5", "high", "", "")
		live := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "abf-live", "box", "codex", "/work/abf-wt", "gpt-5", "high", "", "")
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id IN (?, ?, ?)`, iss.ID, left, ended, live)
		execWake(t, a, `UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, nowMS, left)
		endWake(t, a, ended)

		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "", "feat/abf-wt", "/work/abf-wt")
		if err != nil || len(runs) < 2 {
			t.Fatalf("StartStructuredWorkflow: runs=%d err=%v", len(runs), err)
		}
		// Only leave-alone and ended sessions are recorded; live is discovered via fallback.
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, left, runs[0].ID)
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, ended, runs[1].ID)

		if _, err := a.s.AbortStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "fallback worktree abort"); err != nil {
			t.Fatal(err)
		}
		a.s.Wait()

		countAbort := func(sid int64) int {
			var n int
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key LIKE 'stage:%:aborted:%'`, sid).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if got := countAbort(live); got != 1 {
			t.Fatalf("live fallback session stage abort count = %d, want 1", got)
		}
		if got := countAbort(left); got != 0 {
			t.Fatalf("6044.3: leave-alone sibling got %d abort messages after live fallback woke its worktree, want 0", got)
		}
		if got := countAbort(ended); got != 0 {
			t.Fatalf("6044.3: ended sibling got %d abort messages after live fallback woke its worktree, want 0", got)
		}
	})
}

// TestAudit6051_1_RequestSuccessorRespectsOpenAgentRun proves Audit 6051.1:
// findRequestSuccessorSession and retryOrphanedDecisions treat an open
// agent_runs row as a candidate session's effective task even when
// agent_sessions.issue_id is NULL (or points at a stale issue), so a session
// actively working on task B never steals a decided request for task A, while
// a live session with an open run on task A does receive it.
func TestAudit6051_1_RequestSuccessorRespectsOpenAgentRun(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	issA, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Audit 6051.1 Task A"})
	if err != nil {
		t.Fatal(err)
	}
	issB, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Audit 6051.1 Task B"})
	if err != nil {
		t.Fatal(err)
	}

	agCLI := agentActor(a.admin, "anthropic/claude-code")
	asker := a.s.EnsureCLISessionWithDelivery(a.ctx, agCLI, "ask-6051-1", "box", "claude-code", "/work/req-6051", "sonnet", "", "", "")
	execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issA.ID, asker)
	askActor := *agCLI
	askActor.Session, askActor.SessionMachine = asker, "box"
	req, _, err := a.s.CreateRequest(a.ctx, &askActor, RequestInput{
		Kind:     RequestAction,
		Project:  a.p.Key,
		Issue:    issA.Key,
		Title:    "Approve Task A step",
		Body:     "Proceed on A?",
		Blocking: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	endWake(t, a, asker)

	nowMS := a.clockNow().UnixMilli()
	// Live non-T3 and T3 sessions in the same cwd with agent_sessions.issue_id NULL
	// and an open agent_runs row on issB, plus a T3 session in another cwd with
	// stale issue_id = issA and an open agent_runs row on issB.
	nonT3OnB := a.s.EnsureCLISessionWithDelivery(a.ctx, agCLI, "nont3-b-6051", "box", "claude-code", "/work/req-6051", "sonnet", "", "", "")
	t3OnB := a.s.EnsureCLISessionWithDelivery(a.ctx, agentActor(a.admin, "google/antigravity"), "t3-b-6051", "box", "antigravity", "/work/req-6051", "gemini-4-neon", "high", "thr-6051-b", "")
	t3StaleAOnB := a.s.EnsureCLISessionWithDelivery(a.ctx, agentActor(a.admin, "google/antigravity"), "t3-stale-6051", "box", "antigravity", "/work/other-6051", "gemini-4-neon", "high", "thr-6051-stale", "")
	execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issA.ID, t3StaleAOnB)
	for _, sid := range []int64{nonT3OnB, t3OnB, t3StaleAOnB} {
		execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'claude-code', ?, ?)`, issB.ID, sid, nowMS)
	}

	if _, err := a.s.DecideRequest(a.ctx, a.admin, req.Ref, RequestDecision{Decision: "done", Note: "Approved A"}); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	a.s.retryOrphanedDecisions(a.ctx)
	a.s.Wait()

	var delivered sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT delivered_at FROM requests WHERE id = ?`, req.ID).Scan(&delivered); err != nil {
		t.Fatal(err)
	}
	if delivered.Valid {
		t.Fatalf("6051.1: request for issA was delivered while only issB open-run sessions were live")
	}
	var stolen int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id IN (?, ?, ?) AND step_key LIKE ?`,
		nonT3OnB, t3OnB, t3StaleAOnB, fmt.Sprintf("request:%d:%%", req.ID)).Scan(&stolen); err != nil || stolen != 0 {
		t.Fatalf("6051.1: issB open-run session received issA request message: count=%d err=%v", stolen, err)
	}

	// Now bring up a live non-T3 session in the same cwd with issue_id NULL and
	// an open agent_runs row on issA -> retryOrphanedDecisions must find and
	// deliver to it (while leaving T3 sessions untouched per 6062.2).
	t3OnA := a.s.EnsureCLISessionWithDelivery(a.ctx, agentActor(a.admin, "google/antigravity"), "t3-a-6051", "box", "antigravity", "/work/a-6051", "gemini-4-neon", "high", "thr-6051-a", "")
	execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'antigravity', ?, ?)`, issA.ID, t3OnA, nowMS)
	nonT3OnA := a.s.EnsureCLISessionWithDelivery(a.ctx, agCLI, "nont3-a-6051", "box", "claude-code", "/work/req-6051", "sonnet", "", "", "")
	execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'claude-code', ?, ?)`, issA.ID, nonT3OnA, nowMS)
	jobsBefore := len(a.jobs)
	a.s.retryOrphanedDecisions(a.ctx)
	a.s.Wait()

	if got := threadJobs(t, a, jobsBefore, "thr-6051-a"); len(got) != 0 {
		t.Fatalf("6051.1/6062.2: non-T3 CLI request should not wake T3 thread thr-6051-a, got %v", got)
	}
	var gotSess int64
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key LIKE ?`, fmt.Sprintf("request:%d:%%", req.ID)).Scan(&gotSess); err != nil {
		t.Fatal(err)
	}
	if gotSess != nonT3OnA {
		t.Fatalf("6051.1: request wakeup session = %d, want %d", gotSess, nonT3OnA)
	}

	// Also verify sessionless issue-bound request skips stale-issue_id T3
	// session with an open run on issB and wakes t3OnA (issue_id NULL, open run on issA).
	reqSessionless, _, err := a.s.CreateRequest(a.ctx, &Actor{User: a.admin.User, Agent: "google/antigravity"}, RequestInput{
		Kind:     RequestAction,
		Project:  a.p.Key,
		Issue:    issA.Key,
		Title:    "Sessionless Task A step",
		Body:     "Proceed?",
		Blocking: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	jobsBefore = len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, reqSessionless.Ref, RequestDecision{Decision: "done", Note: "Go A"}); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	if got := threadJobs(t, a, jobsBefore, "thr-6051-a"); len(got) != 1 {
		t.Fatalf("6051.1: expected 1 wakeup on thr-6051-a (open run on issA), got %v", got)
	}
}

// TestAudit6051_2_UnboundMergeWatchAndWakeupDoNotMoveToOtherTask proves Audit
// 6051.2: a waiting merge watch or queued pr_merge: wakeup on an ended unbound
// session (issue_id IS NULL, no open run) is NOT moved onto a live session in
// the same cwd that is working on a task (via open agent_runs or issue_id),
// whether via rehomeWorktreeMergeWatches/rehomeWorktreeWakeups, hook recovery
// (moveOrphanWakeups/moveOrphanMergeWatches), or onPRMergeNotify. A plain
// unbound non-T3 restart in the same cwd still inherits them.
func TestAudit6051_2_UnboundMergeWatchAndWakeupDoNotMoveToOtherTask(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	attachTestRepo(t, a.env, a.p, "me/app")
	issB, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Audit 6051.2 Other Task"})
	if err != nil {
		t.Fatal(err)
	}
	execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at)
		VALUES ((SELECT min(id) FROM forges), 'me/app', 91, 'https://git.example.com/me/app/pulls/91', 'open', 'PR 91', 1, 1),
		       ((SELECT min(id) FROM forges), 'me/app', 92, 'https://git.example.com/me/app/pulls/92', 'open', 'PR 92', 1, 1)`)
	var pr91, pr92 int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 91`).Scan(&pr91); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 92`).Scan(&pr92); err != nil {
		t.Fatal(err)
	}

	ag := &Actor{User: a.admin.User, Agent: "anthropic/claude"}
	oldRes, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{Machine: "box", SessionID: "unb-old-6051", CLI: "claude", Cwd: "/work/unb-6051", Event: "SessionStart"}})
	if err != nil {
		t.Fatal(err)
	}
	oldID := oldRes.Session
	agOld := *ag
	agOld.Session, agOld.SessionMachine = oldID, "box"
	if _, err := a.s.SubscribePRMerge(a.ctx, &agOld, pr91, PRMergeNotifyInput{Note: "wait 91"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.SubscribePRMerge(a.ctx, &agOld, pr92, PRMergeNotifyInput{Note: "wait 92"}); err != nil {
		t.Fatal(err)
	}
	prMsgKey := fmt.Sprintf("pr_merge:%d:1:merged:1", pr91)
	if _, err := a.s.queueMessage(a.ctx, oldID, "PR 91 merged.", prMsgKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	endWake(t, a, oldID)

	// Start a live non-T3 session in the same cwd whose issue_id is NULL but has
	// an open agent_runs row on issB.
	workerID := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "unb-worker-6051", "box", "claude-code", "/work/unb-6051", "sonnet", "", "", "")
	execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'claude-code', ?, ?)`, issB.ID, workerID, a.clockNow().UnixMilli())

	// Periodic sweep and prompt hook on workerB must NOT steal the unbound watch or pr_merge message.
	a.s.repostQueuedNews(a.ctx)
	if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{Machine: "box", SessionID: "unb-worker-6051", CLI: "claude-code", Cwd: "/work/unb-6051", Event: "UserPromptSubmit", Prompt: "work on B"}}); err != nil {
		t.Fatal(err)
	}
	var subOn, msgOn int64
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM pr_merge_subscriptions WHERE pr_id = ?`, pr91).Scan(&subOn); err != nil {
		t.Fatal(err)
	}
	if subOn != oldID {
		t.Fatalf("6051.2: unbound PR 91 watch moved to workerB (%d), want kept on %d", subOn, oldID)
	}
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ?`, prMsgKey).Scan(&msgOn); err != nil {
		t.Fatal(err)
	}
	if msgOn != oldID {
		t.Fatalf("6051.2: unbound pr_merge wakeup moved to workerB (%d), want kept on %d", msgOn, oldID)
	}

	// Merging PR 92 while only workerB is live must NOT deliver to workerB; it parks on oldID.
	execWake(t, a, `UPDATE pull_requests SET state = 'merged', updated_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), pr92)
	a.s.onPRMergeNotify(a.ctx, &Event{Kind: evPRStateEnded, Private: true, Data: map[string]any{"pr_id": pr92, "state": "merged"}})
	var pr92MsgOn int64
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key LIKE ?`, fmt.Sprintf("pr_merge:%d:%%", pr92)).Scan(&pr92MsgOn); err != nil {
		t.Fatal(err)
	}
	if pr92MsgOn != oldID {
		t.Fatalf("6051.2: PR 92 merge wakeup delivered to workerB (%d), want parked on %d", pr92MsgOn, oldID)
	}

	// A plain unbound non-T3 restart in the same cwd DOES inherit them.
	plainID := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "unb-plain-6051", "box", "claude-code", "/work/unb-6051", "sonnet", "", "", "")
	a.s.repostQueuedNews(a.ctx)
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM pr_merge_subscriptions WHERE pr_id = ?`, pr91).Scan(&subOn); err != nil {
		t.Fatal(err)
	}
	if subOn != plainID {
		t.Fatalf("6051.2: plain unbound restart did not inherit PR 91 watch: session=%d, want %d", subOn, plainID)
	}
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ?`, prMsgKey).Scan(&msgOn); err != nil {
		t.Fatal(err)
	}
	if msgOn != plainID {
		t.Fatalf("6051.2: plain unbound restart did not inherit pr_merge wakeup: session=%d, want %d", msgOn, plainID)
	}
}

// TestAudit6051_3_NonT3WorktreeRecoverySkipsT3Sessions proves Audit 6051.3:
// non-T3 worktree recovery (findLiveWorktreeSuccessor, rehomeWorktreeWakeups,
// rehomeWorktreeMergeWatches, moveOrphanMessages, moveOrphanWakeups, and
// moveOrphanMergeWatches) never delivers an ended non-T3 session's wakeups or
// merge watches to a live T3 thread sharing the same cwd.
func TestAudit6051_3_NonT3WorktreeRecoverySkipsT3Sessions(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	attachTestRepo(t, a.env, a.p, "me/app")
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Audit 6051.3 T3 isolation"})
	if err != nil {
		t.Fatal(err)
	}
	execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at)
		VALUES ((SELECT min(id) FROM forges), 'me/app', 93, 'https://git.example.com/me/app/pulls/93', 'open', 'PR 93', 1, 1)`)
	var pr93 int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 93`).Scan(&pr93); err != nil {
		t.Fatal(err)
	}

	agCLI := agentActor(a.admin, "anthropic/claude-code")
	oldCLI := a.s.EnsureCLISessionWithDelivery(a.ctx, agCLI, "cli-old-6051-3", "box", "claude-code", "/work/t3-iso-6051", "sonnet", "", "", "")
	execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, oldCLI)
	agOld := *agCLI
	agOld.Session, agOld.SessionMachine = oldCLI, "box"
	if _, err := a.s.SubscribePRMerge(a.ctx, &agOld, pr93, PRMergeNotifyInput{}); err != nil {
		t.Fatal(err)
	}
	safeKey := fmt.Sprintf("safety_release:%d:%d:6051", iss.ID, oldCLI)
	if _, err := a.s.queueMessage(a.ctx, oldCLI, "Safety released for CLI.", safeKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	endWake(t, a, oldCLI)

	// Start a live T3 session in the exact same user/machine/cwd bound to the same issue.
	t3Sess := t3Session(t, a, "t3-live-6051-3", "/work/t3-iso-6051", "thr-6051-3", iss.ID)
	t3X, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, t3Sess.Session), a.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}

	// Periodic sweep, SessionStart (moveOrphanMessages), and prompt/stop (moveOrphanWakeups)
	// must all leave the non-T3 wakeup and merge watch off the T3 session.
	jobsBefore := len(a.jobs)
	a.s.repostQueuedNews(a.ctx)
	if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error { return a.s.moveOrphanMessages(a.ctx, tx, t3X) }); err != nil {
		t.Fatal(err)
	}
	if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error { return a.s.moveOrphanWakeups(a.ctx, tx, t3X) }); err != nil {
		t.Fatal(err)
	}
	if got := threadJobs(t, a, jobsBefore, "thr-6051-3"); len(got) != 0 {
		t.Fatalf("6051.3: T3 thread received non-T3 worktree wakeup jobs: %v", got)
	}
	var msgOn, subOn int64
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ?`, safeKey).Scan(&msgOn); err != nil {
		t.Fatal(err)
	}
	if msgOn != oldCLI {
		t.Fatalf("6051.3: non-T3 safety_release moved to T3 session %d, want kept on %d", msgOn, oldCLI)
	}
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM pr_merge_subscriptions WHERE pr_id = ?`, pr93).Scan(&subOn); err != nil {
		t.Fatal(err)
	}
	if subOn != oldCLI {
		t.Fatalf("6051.3: non-T3 merge watch moved to T3 session %d, want kept on %d", subOn, oldCLI)
	}

	// Starting a live non-T3 session in the same cwd DOES inherit both.
	nextCLI := a.s.EnsureCLISessionWithDelivery(a.ctx, agCLI, "cli-next-6051-3", "box", "claude-code", "/work/t3-iso-6051", "sonnet", "", "", "")
	a.s.repostQueuedNews(a.ctx)
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ?`, safeKey).Scan(&msgOn); err != nil {
		t.Fatal(err)
	}
	if msgOn != nextCLI {
		t.Fatalf("6051.3: non-T3 replacement did not inherit safety_release: session=%d, want %d", msgOn, nextCLI)
	}
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM pr_merge_subscriptions WHERE pr_id = ?`, pr93).Scan(&subOn); err != nil {
		t.Fatal(err)
	}
	if subOn != nextCLI {
		t.Fatalf("6051.3: non-T3 replacement did not inherit merge watch: session=%d, want %d", subOn, nextCLI)
	}
}

// TestAudit6051_4_RehomeOneWakeupDoesNotOverwriteHookHandoff proves Audit
// 6051.4: if a concurrent hook (moveOrphanWakeups / moveOrphanMergeWatches)
// moves a parked wakeup or waiting merge watch from an ended session onto
// successor A while rehomeWorktreeWakeups / rehomeWorktreeMergeWatches is
// mid-flight toward successor B, the sweep's CAS update does not overwrite A.
func TestAudit6051_4_RehomeOneWakeupDoesNotOverwriteHookHandoff(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	attachTestRepo(t, a.env, a.p, "me/app")
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Audit 6051.4 CAS race"})
	if err != nil {
		t.Fatal(err)
	}
	execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at)
		VALUES ((SELECT min(id) FROM forges), 'me/app', 94, 'https://git.example.com/me/app/pulls/94', 'open', 'PR 94', 1, 1)`)
	var pr94 int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 94`).Scan(&pr94); err != nil {
		t.Fatal(err)
	}

	ag := agentActor(a.admin, "anthropic/claude-code")
	oldCLI := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "cas-old-6051", "box", "claude-code", "/work/cas-6051", "sonnet", "", "", "")
	execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, oldCLI)
	agOld := *ag
	agOld.Session, agOld.SessionMachine = oldCLI, "box"
	if _, err := a.s.SubscribePRMerge(a.ctx, &agOld, pr94, PRMergeNotifyInput{}); err != nil {
		t.Fatal(err)
	}
	safeKey := fmt.Sprintf("safety_release:%d:%d:cas", iss.ID, oldCLI)
	if _, err := a.s.queueMessage(a.ctx, oldCLI, "Safety released CAS.", safeKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	endWake(t, a, oldCLI)

	nowMS := a.clockNow().UnixMilli()
	succHook := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "cas-hook-6051", "box", "claude-code", "/work/cas-6051", "sonnet", "", "", "")
	succSweep := a.s.EnsureCLISessionWithDelivery(a.ctx, ag, "cas-sweep-6051", "box", "claude-code", "/work/cas-6051", "sonnet", "", "", "")
	// Make succSweep newer so findLiveWorktreeSuccessor chooses succSweep.
	execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, nowMS-1000, succHook)
	execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, nowMS+1000, succSweep)

	hookX, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, succHook), nowMS)
	if err != nil {
		t.Fatal(err)
	}

	var (
		phase          atomic.Int32
		injectedWakeup atomic.Bool
		injectedWatch  atomic.Bool
	)
	installReadHook(t, a.s, func(q string) {
		switch phase.Load() {
		case 1:
			if strings.Contains(q, "SELECT project_id FROM issues WHERE id = ?") && injectedWakeup.CompareAndSwap(false, true) {
				if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error {
					return a.s.moveOrphanWakeups(a.ctx, tx, hookX)
				}); err != nil {
					t.Errorf("interleaved moveOrphanWakeups: %v", err)
				}
			}
		case 2:
			if strings.Contains(q, "FROM agent_sessions WHERE id = ?") && injectedWatch.CompareAndSwap(false, true) {
				if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error {
					return a.s.moveOrphanMergeWatches(a.ctx, tx, hookX, sql.NullInt64{})
				}); err != nil {
					t.Errorf("interleaved moveOrphanMergeWatches: %v", err)
				}
			}
		}
	})

	// 1. Interleave during rehomeWorktreeWakeups: while threadWakeupCurrent
	// checks the safety_release issue, move the wakeup onto succHook.
	phase.Store(1)
	a.s.rehomeWorktreeWakeups(a.ctx)
	phase.Store(0)
	if !injectedWakeup.Load() {
		t.Fatalf("6051.4: expected read hook to trigger during rehomeWorktreeWakeups")
	}
	var msgOn int64
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ?`, safeKey).Scan(&msgOn); err != nil {
		t.Fatal(err)
	}
	if msgOn != succHook {
		t.Fatalf("6051.4: rehomeOneWakeup overwrote hook handoff: session=%d, want %d (not sweep's %d)", msgOn, succHook, succSweep)
	}

	// 2. Interleave during rehomeWorktreeMergeWatches: reset the watch onto
	// oldCLI and, while findLiveWorktreeSuccessor inspects succSweep, move the
	// watch onto succHook via moveOrphanMergeWatches.
	execWake(t, a, `UPDATE pr_merge_subscriptions SET session_id = ? WHERE pr_id = ?`, oldCLI, pr94)
	phase.Store(2)
	a.s.rehomeWorktreeMergeWatches(a.ctx)
	phase.Store(0)
	if !injectedWatch.Load() {
		t.Fatalf("6051.4: expected read hook to trigger during rehomeWorktreeMergeWatches")
	}
	var subOn int64
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM pr_merge_subscriptions WHERE pr_id = ?`, pr94).Scan(&subOn); err != nil {
		t.Fatal(err)
	}
	if subOn != succHook {
		t.Fatalf("6051.4: rehomeWorktreeMergeWatches overwrote hook handoff: session=%d, want %d (not sweep's %d)", subOn, succHook, succSweep)
	}
}

// TestAudit6062_1_IssueWakeupsUseEffectiveOpenRun proves Audit 6062.1:
// liveSessionsForIssue and waitingSessionsForIssue resolve a session's task
// via effectiveSessionIssueSQL (open agent_runs taking precedence over stale
// or NULL agent_sessions.issue_id) so safety releases wake the session
// actually working the released task and skip one that has moved on.
func TestAudit6062_1_IssueWakeupsUseEffectiveOpenRun(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	writer := agentActor(a.admin, "google/antigravity")
	newHeld := func(title string) (*IssueDetail, string) {
		iss, err := a.s.CreateIssue(a.ctx, writer, IssueInput{
			Project:     a.p.Key,
			Title:       title,
			Description: "Run `sudo systemctl restart openllms` on production host.",
		})
		if err != nil {
			t.Fatal(err)
		}
		det, err := a.s.GetIssue(a.ctx, a.admin, iss.Key)
		if err != nil || det.Safety == nil || det.Safety.Verdict != SafetyHold {
			t.Fatalf("expected safety hold on %s: %+v (%v)", iss.Key, det.Safety, err)
		}
		return det, det.Safety.Hash
	}

	nowMS := a.clockNow().UnixMilli()

	// 1. Live sessions (liveSessionsForIssue).
	detA, hashA := newHeld("Audit 6062.1 Live A")
	detB, hashB := newHeld("Audit 6062.1 Live B")
	// s1 has stale issue_id = A, open agent_runs on B.
	s1 := t3Session(t, a, "agy-6062-1a", "/work/6062-1a", "thr-6062-1a", detA.ID)
	execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'antigravity', ?, ?)`, detB.ID, s1.Session, nowMS)
	// s2 has issue_id = NULL, open agent_runs on A.
	s2 := t3Session(t, a, "agy-6062-1b", "/work/6062-1b", "thr-6062-1b", 0)
	execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'antigravity', ?, ?)`, detA.ID, s2.Session, nowMS)

	jobsBefore := len(a.jobs)
	if ok, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, detA.Key, hashA); err != nil || !ok {
		t.Fatalf("release A: %v %v", ok, err)
	}
	a.s.Wait()
	if got := threadJobs(t, a, jobsBefore, "thr-6062-1b"); len(got) != 1 {
		t.Fatalf("6062.1: live session with NULL issue_id and open run on A missed safety_release: got %v", got)
	}
	if got := threadJobs(t, a, jobsBefore, "thr-6062-1a"); len(got) != 0 {
		t.Fatalf("6062.1: live session with stale issue_id=A but open run on B should not get A's safety_release: got %v", got)
	}

	jobsBefore = len(a.jobs)
	if ok, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, detB.Key, hashB); err != nil || !ok {
		t.Fatalf("release B: %v %v", ok, err)
	}
	a.s.Wait()
	if got := threadJobs(t, a, jobsBefore, "thr-6062-1a"); len(got) != 1 {
		t.Fatalf("6062.1: live session with stale issue_id=A and open run on B missed B's safety_release: got %v", got)
	}

	// 2. Waiting ended sessions (waitingSessionsForIssue).
	detC, hashC := newHeld("Audit 6062.1 Waiting C")
	detD, hashD := newHeld("Audit 6062.1 Waiting D")
	w1 := t3Session(t, a, "agy-6062-1c", "/work/6062-1c", "thr-6062-1c", detC.ID)
	execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'antigravity', ?, ?)`, detD.ID, w1.Session, nowMS)
	endWake(t, a, w1.Session)
	w2 := t3Session(t, a, "agy-6062-1d", "/work/6062-1d", "thr-6062-1d", 0)
	execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'antigravity', ?, ?)`, detC.ID, w2.Session, nowMS)
	endWake(t, a, w2.Session)

	if ok, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, detC.Key, hashC); err != nil || !ok {
		t.Fatalf("release C: %v %v", ok, err)
	}
	a.s.Wait()
	var parkedC int64
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key LIKE ? AND state = 'queued'`,
		fmt.Sprintf("safety_release:%d:%%", detC.ID)).Scan(&parkedC); err != nil {
		t.Fatalf("6062.1: expected parked safety_release for C on w2: %v", err)
	}
	if parkedC != w2.Session {
		t.Fatalf("6062.1: waiting safety_release for C parked on %d, want %d (not stale w1=%d)", parkedC, w2.Session, w1.Session)
	}
	var wrongC int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key LIKE ?`,
		w1.Session, fmt.Sprintf("safety_release:%d:%%", detC.ID)).Scan(&wrongC); err != nil || wrongC != 0 {
		t.Fatalf("6062.1: stale w1 received parked safety_release for C: count=%d err=%v", wrongC, err)
	}

	if ok, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, detD.Key, hashD); err != nil || !ok {
		t.Fatalf("release D: %v %v", ok, err)
	}
	a.s.Wait()
	var parkedD int64
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key LIKE ? AND state = 'queued'`,
		fmt.Sprintf("safety_release:%d:%%", detD.ID)).Scan(&parkedD); err != nil {
		t.Fatalf("6062.1: expected parked safety_release for D on w1: %v", err)
	}
	if parkedD != w1.Session {
		t.Fatalf("6062.1: waiting safety_release for D parked on %d, want %d", parkedD, w1.Session)
	}
}

// TestAudit6062_2_RequestSuccessorStrictChannelIsolation proves Audit 6062.2:
//   - A T3 thread's ended request never wakes a different T3 thread in the same
//     cwd (whether unbound or on the same issue) or a non-T3 session in the
//     same cwd; it waits until the original T3 thread reconnects.
//   - A non-T3 CLI session's ended request never wakes a live T3 thread in the
//     same cwd (whether unbound or on the same issue); it waits for a non-T3
//     successor in the same worktree.
func TestAudit6062_2_RequestSuccessorStrictChannelIsolation(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Audit 6062.2 isolation"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. T3 asker on thr-a ended; sibling T3 threads (unbound and same-issue)
	// and a non-T3 CLI session in the same cwd must NOT receive the decision.
	askA := t3Session(t, a, "agy-6062-2-aska", "/work/6062-2-t3", "thr-6062-2a", iss.ID)
	reqT3, _, err := a.s.CreateRequest(a.ctx, askA, RequestInput{
		Kind:     RequestAction,
		Project:  a.p.Key,
		Issue:    iss.Key,
		Title:    "Thread A blocking ask",
		Body:     "Approve A?",
		Blocking: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	endWake(t, a, askA.Session)

	otherUnbound := t3Session(t, a, "agy-6062-2-unb", "/work/6062-2-t3", "thr-6062-2b", 0)
	otherSameIss := t3Session(t, a, "agy-6062-2-iss", "/work/6062-2-t3", "thr-6062-2c", iss.ID)
	agCLI := agentActor(a.admin, "anthropic/claude-code")
	cliBystander := a.s.EnsureCLISessionWithDelivery(a.ctx, agCLI, "cli-6062-2-by", "box", "claude-code", "/work/6062-2-t3", "sonnet", "", "", "")
	execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, cliBystander)

	jobsBefore := len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, reqT3.Ref, RequestDecision{Decision: "done", Note: "Only for thr-a"}); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	a.s.retryOrphanedDecisions(a.ctx)
	a.s.Wait()

	if len(a.jobs) != jobsBefore {
		t.Fatalf("6062.2: decision for thr-a woke bystander thread/session: %d jobs", len(a.jobs)-jobsBefore)
	}
	var delivered sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT delivered_at FROM requests WHERE id = ?`, reqT3.ID).Scan(&delivered); err != nil || delivered.Valid {
		t.Fatalf("6062.2: reqT3 delivered_at = %+v (err=%v), want NULL while thr-a offline", delivered, err)
	}
	var stolen int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id IN (?, ?, ?) AND step_key LIKE ?`,
		otherUnbound.Session, otherSameIss.Session, cliBystander, fmt.Sprintf("request:%d:%%", reqT3.ID)).Scan(&stolen); err != nil || stolen != 0 {
		t.Fatalf("6062.2: bystander received thr-a request message: count=%d err=%v", stolen, err)
	}

	// Reconnecting thr-a DOES receive it.
	_ = t3Session(t, a, "agy-6062-2-reconn", "/work/6062-2-t3", "thr-6062-2a", 0)
	a.s.retryOrphanedDecisions(a.ctx)
	a.s.Wait()
	if got := threadJobs(t, a, jobsBefore, "thr-6062-2a"); len(got) != 1 || !strings.Contains(got[0], "Only for thr-a") {
		t.Fatalf("6062.2: reconnected thr-a did not receive its decision: got %v", got)
	}

	// 2. Non-T3 CLI asker ended; live T3 sessions in the same cwd (unbound and
	// same-issue) must NOT receive the CLI request; a live non-T3 successor does.
	cliAsk := a.s.EnsureCLISessionWithDelivery(a.ctx, agCLI, "cli-6062-2-ask", "box", "claude-code", "/work/6062-2-cli", "sonnet", "", "", "")
	execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, cliAsk)
	cliAskActor := *agCLI
	cliAskActor.Session, cliAskActor.SessionMachine = cliAsk, "box"
	reqCLI, _, err := a.s.CreateRequest(a.ctx, &cliAskActor, RequestInput{
		Kind:     RequestAction,
		Project:  a.p.Key,
		Issue:    iss.Key,
		Title:    "CLI blocking ask",
		Body:     "Approve CLI?",
		Blocking: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	endWake(t, a, cliAsk)

	t3Unb := t3Session(t, a, "agy-6062-2-t3unb", "/work/6062-2-cli", "thr-6062-2d", 0)
	t3Iss := t3Session(t, a, "agy-6062-2-t3iss", "/work/6062-2-cli", "thr-6062-2e", iss.ID)

	jobsBefore = len(a.jobs)
	if _, err := a.s.DecideRequest(a.ctx, a.admin, reqCLI.Ref, RequestDecision{Decision: "done", Note: "Only for CLI"}); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	a.s.retryOrphanedDecisions(a.ctx)
	a.s.Wait()

	if len(a.jobs) != jobsBefore {
		t.Fatalf("6062.2: CLI request woke a T3 thread in same cwd: %d jobs", len(a.jobs)-jobsBefore)
	}
	if err := a.s.db.R.QueryRow(`SELECT delivered_at FROM requests WHERE id = ?`, reqCLI.ID).Scan(&delivered); err != nil || delivered.Valid {
		t.Fatalf("6062.2: reqCLI delivered_at = %+v (err=%v), want NULL while only T3 threads live", delivered, err)
	}
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id IN (?, ?) AND step_key LIKE ?`,
		t3Unb.Session, t3Iss.Session, fmt.Sprintf("request:%d:%%", reqCLI.ID)).Scan(&stolen); err != nil || stolen != 0 {
		t.Fatalf("6062.2: T3 thread received CLI request message: count=%d err=%v", stolen, err)
	}

	// Starting a non-T3 replacement in the same cwd DOES inherit the CLI decision.
	cliNext := a.s.EnsureCLISessionWithDelivery(a.ctx, agCLI, "cli-6062-2-next", "box", "claude-code", "/work/6062-2-cli", "sonnet", "", "", "")
	a.s.retryOrphanedDecisions(a.ctx)
	a.s.Wait()
	var cliMsgOn int64
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key LIKE ?`, fmt.Sprintf("request:%d:%%", reqCLI.ID)).Scan(&cliMsgOn); err != nil {
		t.Fatalf("6062.2: expected CLI successor to receive reqCLI: %v", err)
	}
	if cliMsgOn != cliNext {
		t.Fatalf("6062.2: reqCLI delivered to session %d, want non-T3 successor %d", cliMsgOn, cliNext)
	}
}

// TestAudit6062_3_EndedT3StageFallbackSkipsThreadOnOtherTask proves Audit 6062.3:
// when a structured stage's T3 session has ended and the same t3_thread_id
// reconnects working on a different issue (via issue_id or an open agent_runs
// row), neither resolveLiveStageSession nor rehomeThreadWakeups rebinds
// structured_stage_runs.session_id or delivers the stage prompt onto it.
func TestAudit6062_3_EndedT3StageFallbackSkipsThreadOnOtherTask(t *testing.T) {
	for _, tc := range []struct {
		name    string
		openRun bool
	}{{"issue_id on B", false}, {"open agent_runs on B with NULL issue_id", true}} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAPEnv(t)
			enableDeliveryFeatures(t, a)
			enableStructuredWake(t, a)
			issA, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Audit 6062.3 Stage A"})
			if err != nil {
				t.Fatal(err)
			}
			issB, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Audit 6062.3 Stage B"})
			if err != nil {
				t.Fatal(err)
			}
			runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, issA.Key, "", "feat/6062-3", "/work/6062-3")
			if err != nil || len(runs) == 0 {
				t.Fatalf("StartStructuredWorkflow: %v", err)
			}
			sOld := t3Session(t, a, "agy-6062-3-old", "/work/6062-3", "thr-6062-3", issA.ID)
			execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, sOld.Session, runs[0].ID)
			runs[0].SessionID = &sOld.Session
			endWake(t, a, sOld.Session)

			// Reconnect same thread now working on issB.
			nowMS := a.clockNow().UnixMilli()
			var sOnB *Actor
			if tc.openRun {
				sOnB = t3Session(t, a, "agy-6062-3-b", "/work/6062-3", "thr-6062-3", 0)
				execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'antigravity', ?, ?)`, issB.ID, sOnB.Session, nowMS)
			} else {
				sOnB = t3Session(t, a, "agy-6062-3-b", "/work/6062-3", "thr-6062-3", issB.ID)
			}

			stepKey := fmt.Sprintf("stage:%d:r%d:%s", runs[0].ID, runs[0].ReviewRound, runs[0].State)
			jobsBefore := len(a.jobs)
			if ok := a.s.tryDeliverStageHandoff(a.ctx, a.p, issA.Issue, runs[0], len(runs), false); !ok {
				t.Fatalf("6062.3: tryDeliverStageHandoff returned false")
			}
			a.s.rehomeThreadWakeups(a.ctx)
			a.s.Wait()

			if got := threadJobs(t, a, jobsBefore, "thr-6062-3"); len(got) != 0 {
				t.Fatalf("6062.3: stage prompt for A was sent to thr-6062-3 while working B: %v", got)
			}
			var boundSess int64
			if err := a.s.db.R.QueryRow(`SELECT session_id FROM structured_stage_runs WHERE id = ?`, runs[0].ID).Scan(&boundSess); err != nil {
				t.Fatal(err)
			}
			if boundSess != sOld.Session {
				t.Fatalf("6062.3: structured_stage_runs.session_id = %d, want %d (must not rebind to B session %d)", boundSess, sOld.Session, sOnB.Session)
			}
			var msgSess int64
			if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ? AND state = 'queued'`, stepKey).Scan(&msgSess); err != nil {
				t.Fatalf("6062.3: expected stage prompt parked on sOld: %v", err)
			}
			if msgSess != sOld.Session {
				t.Fatalf("6062.3: stage prompt session_id = %d, want parked on %d (not %d)", msgSess, sOld.Session, sOnB.Session)
			}

			// Once sOnB ends and thr-6062-3 reconnects unbound, rehomeThreadWakeups delivers and rebinds.
			endWake(t, a, sOnB.Session)
			sFree := t3Session(t, a, "agy-6062-3-free", "/work/6062-3", "thr-6062-3", 0)
			a.s.rehomeThreadWakeups(a.ctx)
			a.s.Wait()
			if got := threadJobs(t, a, jobsBefore, "thr-6062-3"); len(got) != 1 {
				t.Fatalf("6062.3: expected 1 stage prompt once thr-6062-3 reconnected unbound, got %v", got)
			}
			if err := a.s.db.R.QueryRow(`SELECT session_id FROM structured_stage_runs WHERE id = ?`, runs[0].ID).Scan(&boundSess); err != nil {
				t.Fatal(err)
			}
			if boundSess != sFree.Session {
				t.Fatalf("6062.3: structured_stage_runs.session_id = %d, want rebound to %d", boundSess, sFree.Session)
			}
		})
	}
}

// TestAudit6062_4_StageFallbackUsesEffectiveOpenRun proves Audit 6062.4:
// resolveLiveStageSession's issue-scoped fallback uses effectiveSessionIssueSQL,
// skipping a newer session with stale issue_id = stage issue whose open
// agent_runs row is on another issue, and choosing the session with NULL
// issue_id and an open agent_runs row on the stage issue.
func TestAudit6062_4_StageFallbackUsesEffectiveOpenRun(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	enableStructuredWake(t, a)
	issA, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Audit 6062.4 Stage A"})
	if err != nil {
		t.Fatal(err)
	}
	issB, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Audit 6062.4 Stage B"})
	if err != nil {
		t.Fatal(err)
	}
	runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, issA.Key, "", "feat/6062-4", "/work/6062-4")
	if err != nil || len(runs) == 0 {
		t.Fatalf("StartStructuredWorkflow: %v", err)
	}
	sEnded := t3Session(t, a, "agy-6062-4-ended", "/work/6062-4", "thr-6062-4-old", issA.ID)
	execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, sEnded.Session, runs[0].ID)
	runs[0].SessionID = &sEnded.Session
	endWake(t, a, sEnded.Session)

	nowMS := a.clockNow().UnixMilli()
	// Real worker on issA: issue_id NULL, open agent_runs on issA.
	sReal := t3Session(t, a, "agy-6062-4-real", "/work/6062-4-real", "thr-6062-4-real", 0)
	execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'antigravity', ?, ?)`, issA.ID, sReal.Session, nowMS)

	// Stale session: newer last_seen_at, stale issue_id = issA, open agent_runs on issB.
	sStale := t3Session(t, a, "agy-6062-4-stale", "/work/6062-4-stale", "thr-6062-4-stale", issA.ID)
	execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, nowMS+5000, sStale.Session)
	execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'antigravity', ?, ?)`, issB.ID, sStale.Session, nowMS)

	jobsBefore := len(a.jobs)
	if ok := a.s.tryDeliverStageHandoff(a.ctx, a.p, issA.Issue, runs[0], len(runs), false); !ok {
		t.Fatalf("6062.4: tryDeliverStageHandoff returned false")
	}
	a.s.Wait()

	var boundSess int64
	if err := a.s.db.R.QueryRow(`SELECT session_id FROM structured_stage_runs WHERE id = ?`, runs[0].ID).Scan(&boundSess); err != nil {
		t.Fatal(err)
	}
	if boundSess != sReal.Session {
		t.Fatalf("6062.4: structured_stage_runs.session_id = %d, want %d (not stale %d)", boundSess, sReal.Session, sStale.Session)
	}
	if got := threadJobs(t, a, jobsBefore, "thr-6062-4-real"); len(got) != 1 {
		t.Fatalf("6062.4: expected 1 stage prompt on real worker thr-6062-4-real, got %v", got)
	}
	if got := threadJobs(t, a, jobsBefore, "thr-6062-4-stale"); len(got) != 0 {
		t.Fatalf("6062.4: stale session working issB received issA stage prompt: %v", got)
	}
}

// TestAudit6265_1_PullSideDecisionDeliveryEnforcesChannelAndTaskIsolation proves
// Audit 6265.1: pull-side decision delivery (SessionHook, SessionBundle,
// SessionBundleAck, SessionOutstanding, SessionDecisionsTold, and
// pendingSessionsForMachine) enforces the same strict channel and effective-task
// isolation as push-side findRequestSuccessorSession and retryOrphanedDecisions.
func TestAudit6265_1_PullSideDecisionDeliveryEnforcesChannelAndTaskIsolation(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	issA, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Audit 6265.1 Issue A"})
	if err != nil {
		t.Fatal(err)
	}
	issB, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Audit 6265.1 Issue B"})
	if err != nil {
		t.Fatal(err)
	}
	nowMS := a.clockNow().UnixMilli()

	// Helper verifying that a bystander cannot read, pulse, bundle, hook, or ack reqID.
	assertNoPullSteal := func(label string, actor *Actor, cliID, cwd, t3Thread string, reqID int64) {
		t.Helper()
		if pending := a.s.pendingSessionsForMachine(a.ctx, actor, "box", []string{cliID}, false); slices.Contains(pending, cliID) {
			t.Fatalf("6265.1 (%s): pendingSessionsForMachine flagged bystander %q for req %d", label, cliID, reqID)
		}
		if b, err := a.s.SessionBundle(a.ctx, actor); err != nil || slices.Contains(b.RequestIDs, reqID) {
			t.Fatalf("6265.1 (%s): SessionBundle leaked req %d: %+v (err=%v)", label, reqID, b, err)
		}
		if o, err := a.s.SessionOutstanding(a.ctx, actor, OutstandingAtWaitBundled); err != nil || slices.Contains(o.RequestIDs, reqID) {
			t.Fatalf("6265.1 (%s): SessionOutstanding leaked req %d: %+v (err=%v)", label, reqID, o, err)
		}
		if err := a.s.SessionBundleAck(a.ctx, actor, []int64{reqID}, nil); err != nil {
			t.Fatalf("6265.1 (%s): SessionBundleAck error: %v", label, err)
		}
		if err := a.s.SessionDecisionsTold(a.ctx, actor, []int64{reqID}); err != nil {
			t.Fatalf("6265.1 (%s): SessionDecisionsTold error: %v", label, err)
		}
		for _, ev := range []string{"UserPromptSubmit", "Stop"} {
			res, err := a.s.SessionHook(a.ctx, actor, []HookEvent{{
				Event: ev, SessionID: cliID, Machine: "box", Cwd: cwd, T3ThreadID: t3Thread, Prompt: "continue",
			}})
			if err != nil {
				t.Fatalf("6265.1 (%s): SessionHook(%s) error: %v", label, ev, err)
			}
			if res.Text != "" {
				t.Fatalf("6265.1 (%s): SessionHook(%s) leaked decision text: %q", label, ev, res.Text)
			}
		}
		var delivered sql.NullInt64
		if err := a.s.db.R.QueryRow(`SELECT delivered_at FROM requests WHERE id = ?`, reqID).Scan(&delivered); err != nil || delivered.Valid {
			t.Fatalf("6265.1 (%s): bystander stole req %d (delivered_at=%+v, err=%v)", label, reqID, delivered, err)
		}
	}

	// 1. Ended T3 asker on thr-a: sibling T3 threads and non-T3 CLI session in
	// the same cwd must NOT pull or ack reqT3; same thread on another task must
	// NOT pull it; same thread reconnecting unbound DOES pull and ack it.
	askA := t3Session(t, a, "agy-6265-1-aska", "/work/6265-1-t3", "thr-6265-1a", issA.ID)
	reqT3, _, err := a.s.CreateRequest(a.ctx, askA, RequestInput{
		Kind:     RequestAction,
		Project:  a.p.Key,
		Issue:    issA.Key,
		Title:    "Thread A pull isolation",
		Body:     "Approve A?",
		Blocking: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	endWake(t, a, askA.Session)

	otherUnbound := t3Session(t, a, "agy-6265-1-unb", "/work/6265-1-t3", "thr-6265-1b", 0)
	otherSameIss := t3Session(t, a, "agy-6265-1-iss", "/work/6265-1-t3", "thr-6265-1c", issA.ID)
	agCLI := agentActor(a.admin, "anthropic/claude-code")
	cliBystanderRes, err := a.s.SessionHook(a.ctx, agCLI, []HookEvent{{
		Event: "SessionStart", SessionID: "cli-6265-1-by", Machine: "box", Cwd: "/work/6265-1-t3",
	}})
	if err != nil {
		t.Fatal(err)
	}
	execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issA.ID, cliBystanderRes.Session)
	cliBystander := *agCLI
	cliBystander.Session, cliBystander.SessionMachine = cliBystanderRes.Session, "box"

	if _, err := a.s.DecideRequest(a.ctx, a.admin, reqT3.Ref, RequestDecision{Decision: "done", Note: "Only for thr-6265-1a"}); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()

	assertNoPullSteal("sibling T3 unbound", otherUnbound, "agy-6265-1-unb", "/work/6265-1-t3", "thr-6265-1b", reqT3.ID)
	assertNoPullSteal("sibling T3 same issue", otherSameIss, "agy-6265-1-iss", "/work/6265-1-t3", "thr-6265-1c", reqT3.ID)
	assertNoPullSteal("CLI bystander in same cwd", &cliBystander, "cli-6265-1-by", "/work/6265-1-t3", "", reqT3.ID)

	// Reconnecting thr-6265-1a while working on issB via open agent_runs must NOT steal issA's request.
	sameT3OnB := t3Session(t, a, "agy-6265-1-onb", "/work/6265-1-t3", "thr-6265-1a", 0)
	execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'antigravity', ?, ?)`, issB.ID, sameT3OnB.Session, nowMS)
	assertNoPullSteal("same T3 on other task B", sameT3OnB, "agy-6265-1-onb", "/work/6265-1-t3", "thr-6265-1a", reqT3.ID)
	endWake(t, a, sameT3OnB.Session)

	// Reconnecting thr-6265-1a unbound DOES receive reqT3 via pulse + bundle + ack.
	reconnA := t3Session(t, a, "agy-6265-1-reconn", "/work/6265-1-t3", "thr-6265-1a", 0)
	if pending := a.s.pendingSessionsForMachine(a.ctx, reconnA, "box", []string{"agy-6265-1-reconn"}, false); !slices.Contains(pending, "agy-6265-1-reconn") {
		t.Fatalf("6265.1: expected pendingSessionsForMachine to flag reconnected thr-6265-1a, got %v", pending)
	}
	b, err := a.s.SessionBundle(a.ctx, reconnA)
	if err != nil || !slices.Contains(b.RequestIDs, reqT3.ID) {
		t.Fatalf("6265.1: reconnected thr-6265-1a missed reqT3 in SessionBundle: %+v (err=%v)", b, err)
	}
	if err := a.s.SessionBundleAck(a.ctx, reconnA, b.RequestIDs, b.MessageIDs); err != nil {
		t.Fatal(err)
	}
	var delivered sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT delivered_at FROM requests WHERE id = ?`, reqT3.ID).Scan(&delivered); err != nil || !delivered.Valid {
		t.Fatalf("6265.1: reqT3 not marked delivered after thr-6265-1a ack: %+v (err=%v)", delivered, err)
	}

	// 2. Ended non-T3 CLI asker: live T3 threads in same cwd and non-T3 CLI
	// working another task must NOT steal reqCLI; unbound non-T3 successor DOES.
	cliAskRes, err := a.s.SessionHook(a.ctx, agCLI, []HookEvent{{
		Event: "SessionStart", SessionID: "cli-6265-1-ask", Machine: "box", Cwd: "/work/6265-1-cli",
	}})
	if err != nil {
		t.Fatal(err)
	}
	execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issA.ID, cliAskRes.Session)
	cliAsk := *agCLI
	cliAsk.Session, cliAsk.SessionMachine = cliAskRes.Session, "box"
	reqCLI, _, err := a.s.CreateRequest(a.ctx, &cliAsk, RequestInput{
		Kind:     RequestAction,
		Project:  a.p.Key,
		Issue:    issA.Key,
		Title:    "CLI pull isolation",
		Body:     "Approve CLI?",
		Blocking: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	endWake(t, a, cliAsk.Session)

	t3Unb := t3Session(t, a, "agy-6265-1-t3unb", "/work/6265-1-cli", "thr-6265-1d", 0)
	t3Iss := t3Session(t, a, "agy-6265-1-t3iss", "/work/6265-1-cli", "thr-6265-1e", issA.ID)
	cliOtherRes, err := a.s.SessionHook(a.ctx, agCLI, []HookEvent{{
		Event: "SessionStart", SessionID: "cli-6265-1-other", Machine: "box", Cwd: "/work/6265-1-cli",
	}})
	if err != nil {
		t.Fatal(err)
	}
	execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'claude', ?, ?)`, issB.ID, cliOtherRes.Session, nowMS)
	cliOther := *agCLI
	cliOther.Session, cliOther.SessionMachine = cliOtherRes.Session, "box"

	if _, err := a.s.DecideRequest(a.ctx, a.admin, reqCLI.Ref, RequestDecision{Decision: "done", Note: "Only for CLI"}); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()

	assertNoPullSteal("T3 unbound in CLI cwd", t3Unb, "agy-6265-1-t3unb", "/work/6265-1-cli", "thr-6265-1d", reqCLI.ID)
	assertNoPullSteal("T3 same issue in CLI cwd", t3Iss, "agy-6265-1-t3iss", "/work/6265-1-cli", "thr-6265-1e", reqCLI.ID)
	assertNoPullSteal("CLI on other task B", &cliOther, "cli-6265-1-other", "/work/6265-1-cli", "", reqCLI.ID)

	// Unbound non-T3 replacement in the same cwd DOES inherit via pulse + bundle + ack.
	cliNextID := a.s.EnsureCLISessionWithDelivery(a.ctx, agCLI, "cli-6265-1-next", "box", "codex", "/work/6265-1-cli", "o3", "", "", "")
	cliNext := *agCLI
	cliNext.Session, cliNext.SessionMachine = cliNextID, "box"
	if pending := a.s.pendingSessionsForMachine(a.ctx, &cliNext, "box", []string{"cli-6265-1-next"}, false); !slices.Contains(pending, "cli-6265-1-next") {
		t.Fatalf("6265.1: expected pendingSessionsForMachine to flag non-T3 successor, got %v", pending)
	}
	bCLI, err := a.s.SessionBundle(a.ctx, &cliNext)
	if err != nil || !slices.Contains(bCLI.RequestIDs, reqCLI.ID) {
		t.Fatalf("6265.1: non-T3 successor missed reqCLI in SessionBundle: %+v (err=%v)", bCLI, err)
	}
	if err := a.s.SessionBundleAck(a.ctx, &cliNext, bCLI.RequestIDs, bCLI.MessageIDs); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT delivered_at FROM requests WHERE id = ?`, reqCLI.ID).Scan(&delivered); err != nil || !delivered.Valid {
		t.Fatalf("6265.1: reqCLI not marked delivered after non-T3 successor ack: %+v (err=%v)", delivered, err)
	}
}

// TestAudit6265_2_T3ThreadHeadEnforcedAcrossAllWakeupPaths proves Audit 6265.2:
// when multiple un-ended rows exist on one (user_id, t3_thread_id), all wakeup
// paths resolve the thread's single current head (newest non-ended row by
// last_seen_at DESC, id DESC) first and never fall back to an older un-ended
// row while the current head is working another task or marked left-alone.
func TestAudit6265_2_T3ThreadHeadEnforcedAcrossAllWakeupPaths(t *testing.T) {
	t.Run("current head working other task blocks fallback to older un-ended row", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		enableStructuredWake(t, a)
		writer := agentActor(a.admin, "google/antigravity")
		issA, err := a.s.CreateIssue(a.ctx, writer, IssueInput{
			Project:     a.p.Key,
			Title:       "Audit 6265.2 Task A",
			Description: "Run `sudo systemctl restart openllms` on production host.",
		})
		if err != nil {
			t.Fatal(err)
		}
		detA, err := a.s.GetIssue(a.ctx, a.admin, issA.Key)
		if err != nil || detA.Safety == nil || detA.Safety.Verdict != SafetyHold {
			t.Fatalf("expected safety hold on %s: %+v (%v)", issA.Key, detA.Safety, err)
		}
		issB, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Audit 6265.2 Task B"})
		if err != nil {
			t.Fatal(err)
		}
		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, issA.Key, "", "feat/6265-2", "/work/6265-2")
		if err != nil || len(runs) == 0 {
			t.Fatalf("StartStructuredWorkflow: %v", err)
		}

		nowMS := a.clockNow().UnixMilli()
		sOld := t3Session(t, a, "agy-6265-2-old", "/work/6265-2", "thr-6265-2a", issA.ID)
		execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, nowMS-2*time.Hour.Milliseconds(), sOld.Session)
		endWake(t, a, sOld.Session)

		// Older un-ended row on thr-6265-2a still bound to issA.
		sPrev := t3Session(t, a, "agy-6265-2-prev", "/work/6265-2", "thr-6265-2a", issA.ID)
		execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, nowMS-time.Hour.Milliseconds(), sPrev.Session)

		// Current head on thr-6265-2a actively working issB via open agent_runs.
		sCur := t3Session(t, a, "agy-6265-2-cur", "/work/6265-2", "thr-6265-2a", 0)
		execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, nowMS, sCur.Session)
		execWake(t, a, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at) VALUES (?, 'antigravity', ?, ?)`, issB.ID, sCur.Session, nowMS)

		// 1. Direct lookup helpers must not fall back to sPrev.
		if got, err := a.s.findLiveSessionForT3ThreadForIssue(a.ctx, a.admin.ID(), "thr-6265-2a", issA.ID); err != nil || got != 0 {
			t.Fatalf("6265.2: findLiveSessionForT3ThreadForIssue = (%d, %v), want (0, nil)", got, err)
		}
		if live, err := a.s.liveSessionsForIssue(a.ctx, issA.ID, a.p.ID, a.admin.ID()); err != nil || len(live) != 0 {
			t.Fatalf("6265.2: liveSessionsForIssue = (%v, %v), want empty", live, err)
		}

		// 2. Stage handoff (bound to sOld) must park and NOT rebind to sPrev or push to thr-6265-2a.
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, sOld.Session, runs[0].ID)
		runs[0].SessionID = &sOld.Session
		jobsBefore := len(a.jobs)
		if ok := a.s.tryDeliverStageHandoff(a.ctx, a.p, issA.Issue, runs[0], len(runs), false); !ok {
			t.Fatal("6265.2: tryDeliverStageHandoff returned false")
		}
		a.s.rehomeThreadWakeups(a.ctx)
		a.s.Wait()
		if got := threadJobs(t, a, jobsBefore, "thr-6265-2a"); len(got) != 0 {
			t.Fatalf("6265.2: stage handoff woke thr-6265-2a via sPrev while working issB: %v", got)
		}
		var boundSess int64
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM structured_stage_runs WHERE id = ?`, runs[0].ID).Scan(&boundSess); err != nil || boundSess != sOld.Session {
			t.Fatalf("6265.2: stage session_id = %d (err=%v), want %d (must not rebind to sPrev=%d)", boundSess, err, sOld.Session, sPrev.Session)
		}

		// 3. Safety release on issA must park and NOT wake thr-6265-2a via sPrev.
		if ok, err := a.s.ReleaseSafetyScreen(a.ctx, a.admin, detA.Key, detA.Safety.Hash); err != nil || !ok {
			t.Fatalf("release A: %v %v", ok, err)
		}
		a.s.rehomeThreadWakeups(a.ctx)
		a.s.Wait()
		if got := threadJobs(t, a, jobsBefore, "thr-6265-2a"); len(got) != 0 {
			t.Fatalf("6265.2: safety release woke thr-6265-2a via sPrev while working issB: %v", got)
		}

		// 4. Request decision asked by sOld (and by superseded sPrev) must NOT wake thr-6265-2a.
		reqOld, _, err := a.s.CreateRequest(a.ctx, sOld, RequestInput{
			Kind: RequestAction, Project: a.p.Key, Issue: issA.Key, Title: "Ask from sOld", Body: "ok?", Blocking: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		reqPrev, _, err := a.s.CreateRequest(a.ctx, sPrev, RequestInput{
			Kind: RequestAction, Project: a.p.Key, Issue: issA.Key, Title: "Ask from sPrev", Body: "ok?", Blocking: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.DecideRequest(a.ctx, a.admin, reqOld.Ref, RequestDecision{Decision: "done", Note: "done old"}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.DecideRequest(a.ctx, a.admin, reqPrev.Ref, RequestDecision{Decision: "done", Note: "done prev"}); err != nil {
			t.Fatal(err)
		}
		a.s.retryOrphanedDecisions(a.ctx)
		a.s.repostQueuedNews(a.ctx)
		a.s.Wait()
		if got := threadJobs(t, a, jobsBefore, "thr-6265-2a"); len(got) != 0 {
			t.Fatalf("6265.2: request decision woke thr-6265-2a via sPrev while working issB: %v", got)
		}

		// 5. Once sCur ends and thr-6265-2a reconnects unbound, parked wakeups
		// and waiting decisions deliver cleanly onto sFree.
		endWake(t, a, sCur.Session)
		a.setClock(a.clockNow().Add(time.Minute))
		sFree := t3Session(t, a, "agy-6265-2-free", "/work/6265-2", "thr-6265-2a", 0)
		a.s.rehomeThreadWakeups(a.ctx)
		a.s.retryOrphanedDecisions(a.ctx)
		a.s.Wait()
		if got := threadJobs(t, a, jobsBefore, "thr-6265-2a"); len(got) == 0 {
			t.Fatalf("6265.2: expected parked wakeups/decisions to deliver after thr-6265-2a became free")
		}
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM structured_stage_runs WHERE id = ?`, runs[0].ID).Scan(&boundSess); err != nil || boundSess != sFree.Session {
			t.Fatalf("6265.2: stage session_id = %d (err=%v), want rebound to sFree=%d", boundSess, err, sFree.Session)
		}
	})

	t.Run("current head left alone blocks fallback to older un-ended row", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		issA, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Audit 6265.2 LeftAlone"})
		if err != nil {
			t.Fatal(err)
		}
		nowMS := a.clockNow().UnixMilli()

		// Older un-ended row on thr-6265-2b (NOT left alone).
		sPrev := t3Session(t, a, "agy-6265-2b-prev", "/work/6265-2b", "thr-6265-2b", issA.ID)
		execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, nowMS-time.Hour.Milliseconds(), sPrev.Session)

		// Register PR merge subscription and a request on sPrev before sCur arrives.
		attachTestRepo(t, a.env, a.p, "me/app")
		execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at) VALUES ((SELECT min(id) FROM forges), 'me/app', 6265, 'u', 'open', 't', 1, 1)`)
		var prID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 6265`).Scan(&prID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.SubscribePRMerge(a.ctx, sPrev, prID, PRMergeNotifyInput{Note: "wake on merge"}); err != nil {
			t.Fatalf("SubscribePRMerge: %v", err)
		}
		reqPrev, _, err := a.s.CreateRequest(a.ctx, sPrev, RequestInput{
			Kind: RequestAction, Project: a.p.Key, Issue: issA.Key, Title: "Ask before left-alone", Body: "ok?", Blocking: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Newer current head on thr-6265-2b marked left_alone (/wp stop).
		sCur := t3Session(t, a, "agy-6265-2b-cur", "/work/6265-2b", "thr-6265-2b", issA.ID)
		execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ?, left_alone_at = ? WHERE id = ?`, nowMS, nowMS, sCur.Session)

		if got, err := a.s.findLiveSessionForT3Thread(a.ctx, a.admin.ID(), "thr-6265-2b"); err != nil || got != 0 {
			t.Fatalf("6265.2: findLiveSessionForT3Thread = (%d, %v), want (0, nil) while head left alone", got, err)
		}
		if live, err := a.s.liveSessionsForIssue(a.ctx, issA.ID, a.p.ID, a.admin.ID()); err != nil || len(live) != 0 {
			t.Fatalf("6265.2: liveSessionsForIssue = (%v, %v), want empty while head left alone", live, err)
		}

		jobsBefore := len(a.jobs)
		// PR merges while head sCur is left alone: must stay waiting and send 0 jobs.
		execWake(t, a, `UPDATE pull_requests SET state = 'merged', merge_sha = 'abc6265' WHERE id = ?`, prID)
		a.s.onPRMergeNotify(a.ctx, &Event{Kind: evPRStateEnded, Private: true, Data: map[string]any{"pr_id": prID, "state": "merged", "merge_sha": "abc6265"}})
		a.s.retryPendingPRMergeSubscriptions(a.ctx)
		// Request decided while head sCur is left alone: must send 0 jobs and not flag sPrev in pulse.
		if _, err := a.s.DecideRequest(a.ctx, a.admin, reqPrev.Ref, RequestDecision{Decision: "done", Note: "done left-alone"}); err != nil {
			t.Fatal(err)
		}
		a.s.retryOrphanedDecisions(a.ctx)
		a.s.postToSession(a.ctx, sPrev.Session, true)
		a.s.repostQueuedNews(a.ctx)
		a.s.Wait()

		if got := threadJobs(t, a, jobsBefore, "thr-6265-2b"); len(got) != 0 {
			t.Fatalf("6265.2: left-alone thr-6265-2b was woken via older un-ended sPrev: %v", got)
		}
		var subState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM pr_merge_subscriptions WHERE pr_id = ?`, prID).Scan(&subState); err != nil || subState != PRMergeSubWaiting {
			t.Fatalf("6265.2: PR merge subscription state = %q (err=%v), want %q while head left alone", subState, err, PRMergeSubWaiting)
		}
		if pending := a.s.pendingSessionsForMachine(a.ctx, sPrev, "box", []string{"agy-6265-2b-prev", "agy-6265-2b-cur"}, false); len(pending) != 0 {
			t.Fatalf("6265.2: pendingSessionsForMachine flagged superseded/left-alone sessions: %v", pending)
		}

		// Clearing left_alone_at on sCur (/wp continue) delivers both PR merge and request decision to sCur.
		execWake(t, a, `UPDATE agent_sessions SET left_alone_at = NULL WHERE id = ?`, sCur.Session)
		a.s.retryPendingPRMergeSubscriptions(a.ctx)
		a.s.retryOrphanedDecisions(a.ctx)
		a.s.Wait()

		if got := threadJobs(t, a, jobsBefore, "thr-6265-2b"); len(got) < 2 {
			t.Fatalf("6265.2: expected PR merge and decision jobs after /wp continue on sCur, got %v", got)
		}
		if err := a.s.db.R.QueryRow(`SELECT state FROM pr_merge_subscriptions WHERE pr_id = ?`, prID).Scan(&subState); err != nil || subState != PRMergeSubNotified {
			t.Fatalf("6265.2: PR merge subscription state = %q (err=%v), want %q after /wp continue", subState, err, PRMergeSubNotified)
		}
	})
}

// Cross-PR reconciliation tests for stacking PR #891 (WP-2737 event-driven
// wakeups & PR-merge subscriptions) on PR #917 (WP-2679 structured stage
// session unbind & takeover).
func TestStageTakeoverAndWakeupsReconciliation(t *testing.T) {
	t.Run("clear_carries_over_failed_stage_and_t3_scoped_wakeups", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		enableStructuredWake(t, a)

		iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Clear carry-over reconciliation", Agent: "any"})
		if err != nil {
			t.Fatal(err)
		}
		runs, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, iss.Key, "me/app", "feat/clear-rec", "/work/clear-shared")
		if err != nil {
			t.Fatal(err)
		}

		// Original T3 session on thr-clear-A in /work/clear-shared.
		sOld := t3Session(t, a, "agy-clear-a1", "/work/clear-shared", "thr-clear-A", iss.ID)
		execWake(t, a, `UPDATE structured_stage_runs SET state = ?, session_id = ? WHERE id = ?`, stages.StateFailed, sOld.Session, runs[0].ID)

		// Queue stage wakeup, request wakeup, and PR-merge watch on sOld.
		stageKey := fmt.Sprintf("stage:%d:failed", runs[0].ID)
		if _, err := a.s.queueMessage(a.ctx, sOld.Session, "Stage failed notice", stageKey, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
		req, _, err := a.s.CreateRequest(a.ctx, sOld, RequestInput{
			Kind: RequestAction, Project: a.p.Key, Issue: iss.Key, Title: "Approve clear test", Body: "ok?", Blocking: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		reqKey := fmt.Sprintf("request:%d:done", req.ID)
		if _, err := a.s.queueMessage(a.ctx, sOld.Session, "Request approved", reqKey, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
		execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at) VALUES ((SELECT min(id) FROM forges), 'me/app', 8911, 'u', 'open', 't', 1, 1)`)
		var prID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 8911`).Scan(&prID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.SubscribePRMerge(a.ctx, sOld, prID, PRMergeNotifyInput{Note: "wake after clear"}); err != nil {
			t.Fatalf("SubscribePRMerge: %v", err)
		}

		// A /clear SessionStart on a DIFFERENT T3 thread in the same cwd must NOT pair with sOld.
		resOther, err := a.s.SessionHook(a.ctx, a.admin, []HookEvent{hook("box", "agy-clear-b1", "SessionStart", func(h *HookEvent) {
			h.Cwd, h.Source, h.T3ThreadID = "/work/clear-shared", "clear", "thr-clear-B"
		})})
		if err != nil {
			t.Fatalf("SessionStart thr-clear-B: %v", err)
		}
		// End sOld with /clear.
		if _, err := a.s.SessionHook(a.ctx, sOld, []HookEvent{hook("box", "agy-clear-a1", "SessionEnd", func(h *HookEvent) {
			h.Cwd, h.EndReason, h.T3ThreadID = "/work/clear-shared", "clear", "thr-clear-A"
		})}); err != nil {
			t.Fatalf("SessionEnd clear thr-clear-A: %v", err)
		}
		// Verify thr-clear-B did NOT receive stage ownership, wakeups, or PR merge watch.
		var stageSess, stageMsgSess, reqMsgSess, subSess int64
		if err := a.s.db.R.QueryRow(`SELECT coalesce(session_id, 0) FROM structured_stage_runs WHERE id = ?`, runs[0].ID).Scan(&stageSess); err != nil {
			t.Fatal(err)
		}
		if stageSess == resOther.Session {
			t.Fatalf("carryOverClear leaked failed stage ownership across T3 threads to %d", resOther.Session)
		}

		// Start cleared successor on the SAME T3 thread thr-clear-A.
		resNew, err := a.s.SessionHook(a.ctx, a.admin, []HookEvent{hook("box", "agy-clear-a2", "SessionStart", func(h *HookEvent) {
			h.Cwd, h.Source, h.T3ThreadID = "/work/clear-shared", "clear", "thr-clear-A"
		})})
		if err != nil {
			t.Fatalf("SessionStart clear thr-clear-A: %v", err)
		}
		if err := a.s.db.R.QueryRow(`SELECT coalesce(session_id, 0) FROM structured_stage_runs WHERE id = ?`, runs[0].ID).Scan(&stageSess); err != nil {
			t.Fatal(err)
		}
		if stageSess != resNew.Session {
			t.Fatalf("carryOverClear failed stage session_id = %d, want %d", stageSess, resNew.Session)
		}
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ?`, stageKey).Scan(&stageMsgSess); err != nil || stageMsgSess != resNew.Session {
			t.Fatalf("carryOverClear stage wakeup session_id = %d (err=%v), want %d", stageMsgSess, err, resNew.Session)
		}
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM session_messages WHERE step_key = ?`, reqKey).Scan(&reqMsgSess); err != nil || reqMsgSess != resNew.Session {
			t.Fatalf("carryOverClear request wakeup session_id = %d (err=%v), want %d", reqMsgSess, err, resNew.Session)
		}
		if err := a.s.db.R.QueryRow(`SELECT session_id FROM pr_merge_subscriptions WHERE pr_id = ?`, prID).Scan(&subSess); err != nil || subSess != resNew.Session {
			t.Fatalf("carryOverClear PR merge subscription session_id = %d (err=%v), want %d", subSess, err, resNew.Session)
		}
		// Cleared successor on thr-clear-A must remain blocked from self-resetting the failed stage.
		afterClear := &Actor{User: a.admin.User, Agent: "google/antigravity", Session: resNew.Session}
		if _, err := a.s.AgentTake(a.ctx, afterClear, iss.Key, ""); err == nil {
			t.Fatalf("cleared T3 successor must NOT self-reset failed stage via AgentTake")
		}
	})

	t.Run("session_end_during_reviewing_unbinds_for_takeover_and_preserves_t3_reconnect", func(t *testing.T) {
		// Part A: Clean SessionEnd during StateReviewing unbinds session_id so a
		// live replacement session on the issue wins and rebinds.
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		enableStructuredWake(t, a)

		issA, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Reviewing unbind takeover", Agent: "any"})
		if err != nil {
			t.Fatal(err)
		}
		runsA, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, issA.Key, "me/app", "feat/rev-a", "/work/rev-a")
		if err != nil {
			t.Fatal(err)
		}
		s1 := t3Session(t, a, "agy-rev-a1", "/work/rev-a", "thr-rev-a1", issA.ID)
		execWake(t, a, `UPDATE structured_stage_runs SET state = ?, session_id = ? WHERE id = ?`, stages.StateReviewing, s1.Session, runsA[0].ID)

		if _, err := a.s.SessionHook(a.ctx, s1, []HookEvent{hook("box", "agy-rev-a1", "SessionEnd", func(h *HookEvent) {
			h.Cwd, h.EndReason, h.T3ThreadID = "/work/rev-a", "exit", "thr-rev-a1"
		})}); err != nil {
			t.Fatalf("SessionEnd s1: %v", err)
		}
		runsAfterEnd, err := a.s.GetIssueStageRuns(a.ctx, a.admin, a.p.Key, issA.Key)
		if err != nil {
			t.Fatal(err)
		}
		if runsAfterEnd[0].SessionID != nil {
			t.Fatalf("expected UnbindSessionTx to clear session_id during StateReviewing, got %v", *runsAfterEnd[0].SessionID)
		}
		if gotAuthor := latestStageAuthorSession(runsAfterEnd[0]); gotAuthor != s1.Session {
			t.Fatalf("expected ReflexionKindSessionOwner.AuthorSession=%d, got %d", s1.Session, gotAuthor)
		}
		// Replacement live session on issA takes over and receives the stage resolution.
		s2 := t3Session(t, a, "agy-rev-a2", "/work/rev-a", "thr-rev-a2", issA.ID)
		resolved, err := a.s.resolveLiveStageSession(a.ctx, issA.Issue, runsAfterEnd[0])
		if err != nil || resolved == nil || resolved.ID != s2.Session {
			t.Fatalf("resolveLiveStageSession with replacement = (%+v, %v), want session %d", resolved, err, s2.Session)
		}

		// Part B: No replacement exists; original T3 thread reconnects (unbound
		// to issB at the session row level) and resolveLiveStageSession locates
		// it via ReflexionKindSessionOwner.AuthorSession.
		issB, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Reviewing unbind T3 reconnect", Agent: "any"})
		if err != nil {
			t.Fatal(err)
		}
		runsB, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, issB.Key, "me/app", "feat/rev-b", "/work/rev-b")
		if err != nil {
			t.Fatal(err)
		}
		sB1 := t3Session(t, a, "agy-rev-b1", "/work/rev-b", "thr-rev-b1", 0)
		execWake(t, a, `UPDATE structured_stage_runs SET state = ?, session_id = ? WHERE id = ?`, stages.StateReviewing, sB1.Session, runsB[0].ID)

		if _, err := a.s.SessionHook(a.ctx, sB1, []HookEvent{hook("box", "agy-rev-b1", "SessionEnd", func(h *HookEvent) {
			h.Cwd, h.EndReason, h.T3ThreadID = "/work/rev-b", "exit", "thr-rev-b1"
		})}); err != nil {
			t.Fatalf("SessionEnd sB1: %v", err)
		}
		runsBAfterEnd, err := a.s.GetIssueStageRuns(a.ctx, a.admin, a.p.Key, issB.Key)
		if err != nil {
			t.Fatal(err)
		}
		if runsBAfterEnd[0].SessionID != nil {
			t.Fatalf("expected stage B session_id NULL after SessionEnd, got %v", *runsBAfterEnd[0].SessionID)
		}
		a.setClock(a.clockNow().Add(time.Minute))
		sB2 := t3Session(t, a, "agy-rev-b2", "/work/rev-b-new", "thr-rev-b1", 0)
		resolvedB, err := a.s.resolveLiveStageSession(a.ctx, issB.Issue, runsBAfterEnd[0])
		if err != nil || resolvedB == nil || resolvedB.ID != sB2.Session {
			t.Fatalf("resolveLiveStageSession via AuthorSession T3 reconnect = (%+v, %v), want session %d", resolvedB, err, sB2.Session)
		}
		// WP-2679: reviewing rows keep their unbound state on message delivery
		// so receiving a review message never rebinds ownership prematurely;
		// once the stage transitions to revising, resolveLiveStageSession
		// rebinds it to the reconnected T3 session.
		var boundB int64
		if err := a.s.db.R.QueryRow(`SELECT coalesce(session_id, 0) FROM structured_stage_runs WHERE id = ?`, runsB[0].ID).Scan(&boundB); err != nil || boundB != 0 {
			t.Fatalf("expected reviewing stage B to stay unbound, got %d (err=%v)", boundB, err)
		}
		execWake(t, a, `UPDATE structured_stage_runs SET state = ? WHERE id = ?`, stages.StateRevising, runsB[0].ID)
		runsBRev, err := a.s.GetIssueStageRuns(a.ctx, a.admin, a.p.Key, issB.Key)
		if err != nil {
			t.Fatal(err)
		}
		resolvedBRev, err := a.s.resolveLiveStageSession(a.ctx, issB.Issue, runsBRev[0])
		if err != nil || resolvedBRev == nil || resolvedBRev.ID != sB2.Session {
			t.Fatalf("resolveLiveStageSession during revising via AuthorSession T3 reconnect = (%+v, %v), want session %d", resolvedBRev, err, sB2.Session)
		}
		if err := a.s.db.R.QueryRow(`SELECT coalesce(session_id, 0) FROM structured_stage_runs WHERE id = ?`, runsB[0].ID).Scan(&boundB); err != nil || boundB != sB2.Session {
			t.Fatalf("expected revising stage B rebound to %d, got %d (err=%v)", sB2.Session, boundB, err)
		}
	})

	t.Run("quiet_t3_keeps_stage_wakeup_while_quiet_non_t3_yields_to_live_replacement", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		enableStructuredWake(t, a)

		// Part A: Bound T3 session quiet >24h (48h, within 7d t3WakeupAfter) still wins.
		issT3, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Quiet T3 stage wakeup", Agent: "any"})
		if err != nil {
			t.Fatal(err)
		}
		runsT3, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, issT3.Key, "me/app", "feat/qt3", "/work/qt3")
		if err != nil {
			t.Fatal(err)
		}
		quietT3 := t3Session(t, a, "agy-quiet-t3", "/work/qt3", "thr-quiet-t3", issT3.ID)
		otherT3 := t3Session(t, a, "agy-other-t3", "/work/qt3-other", "thr-other-t3", issT3.ID)
		execWake(t, a, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, a.clockNow().Add(-48*time.Hour).UnixMilli(), quietT3.Session)
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, quietT3.Session, runsT3[0].ID)
		runsT3[0].SessionID = &quietT3.Session

		gotT3, err := a.s.resolveLiveStageSession(a.ctx, issT3.Issue, runsT3[0])
		if err != nil || gotT3 == nil || gotT3.ID != quietT3.Session {
			t.Fatalf("quiet >24h bound T3 session = (%+v, %v), want %d (not %d)", gotT3, err, quietT3.Session, otherT3.Session)
		}

		// Part B: Bound non-T3 session silent >24h yields to a live replacement on the issue.
		issNonT3, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Quiet non-T3 yields", Agent: "any"})
		if err != nil {
			t.Fatal(err)
		}
		runsNonT3, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, issNonT3.Key, "me/app", "feat/qnont3", "/work/qnont3")
		if err != nil {
			t.Fatal(err)
		}
		codexAg := &Actor{User: a.admin.User, Agent: "openai/codex"}
		quietNonT3 := a.s.EnsureCLISessionWithDelivery(a.ctx, codexAg, "codex-quiet-25h", "box", "codex", "/work/qnont3", "gpt-5", "high", "", "%9")
		if quietNonT3 == 0 {
			t.Fatalf("EnsureCLISessionWithDelivery quietNonT3: %q", codexAg.SessionErr)
		}
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ?, last_seen_at = ? WHERE id = ?`, issNonT3.ID, a.clockNow().Add(-25*time.Hour).UnixMilli(), quietNonT3)
		execWake(t, a, `UPDATE structured_stage_runs SET session_id = ? WHERE id = ?`, quietNonT3, runsNonT3[0].ID)
		runsNonT3[0].SessionID = &quietNonT3

		// First, with NO live replacement, c11783 fallback still returns quietNonT3.
		gotAlone, err := a.s.resolveLiveStageSession(a.ctx, issNonT3.Issue, runsNonT3[0])
		if err != nil || gotAlone == nil || gotAlone.ID != quietNonT3 {
			t.Fatalf("quiet >24h non-T3 with no replacement = (%+v, %v), want %d", gotAlone, err, quietNonT3)
		}

		// Once a live replacement session is active on issNonT3, it wins and rebinds the stage.
		liveRepl := a.s.EnsureCLISessionWithDelivery(a.ctx, codexAg, "codex-live-repl", "box", "codex", "/work/qnont3-repl", "gpt-5", "high", "", "%10")
		if liveRepl == 0 {
			t.Fatalf("EnsureCLISessionWithDelivery liveRepl: %q", codexAg.SessionErr)
		}
		execWake(t, a, `UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, issNonT3.ID, liveRepl)
		gotRepl, err := a.s.resolveLiveStageSession(a.ctx, issNonT3.Issue, runsNonT3[0])
		if err != nil || gotRepl == nil || gotRepl.ID != liveRepl {
			t.Fatalf("quiet >24h non-T3 with live replacement = (%+v, %v), want replacement %d", gotRepl, err, liveRepl)
		}
		var rebound int64
		if err := a.s.db.R.QueryRow(`SELECT coalesce(session_id, 0) FROM structured_stage_runs WHERE id = ?`, runsNonT3[0].ID).Scan(&rebound); err != nil || rebound != liveRepl {
			t.Fatalf("stage session_id = %d (err=%v), want rebound to %d", rebound, err, liveRepl)
		}
	})

	t.Run("stage_abort_and_settle_wake_t3_after_unbind_on_session_end", func(t *testing.T) {
		a := newAPEnv(t)
		enableDeliveryFeatures(t, a)
		enableStructuredWake(t, a)

		// Part A: wp stage abort after SessionEnd unbind during StateReviewing
		// parks on AuthorSession and wakes once the T3 thread reconnects.
		issAbort, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Abort after unbind", Agent: "any"})
		if err != nil {
			t.Fatal(err)
		}
		runsAbort, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, issAbort.Key, "me/app", "feat/ab-unbind", "/work/ab-unbind")
		if err != nil {
			t.Fatal(err)
		}
		sAbort1 := t3Session(t, a, "agy-ab-u1", "/work/ab-unbind", "thr-ab-unbind", 0)
		execWake(t, a, `UPDATE structured_stage_runs SET state = ?, session_id = ? WHERE id = ?`, stages.StateReviewing, sAbort1.Session, runsAbort[0].ID)
		if _, err := a.s.SessionHook(a.ctx, sAbort1, []HookEvent{hook("box", "agy-ab-u1", "SessionEnd", func(h *HookEvent) {
			h.Cwd, h.EndReason, h.T3ThreadID = "/work/ab-unbind", "exit", "thr-ab-unbind"
		})}); err != nil {
			t.Fatalf("SessionEnd sAbort1: %v", err)
		}
		jobsBefore := len(a.jobs)
		if _, err := a.s.AbortStructuredWorkflow(a.ctx, a.admin, a.p.Key, issAbort.Key, "human abort after unbind"); err != nil {
			t.Fatalf("AbortStructuredWorkflow: %v", err)
		}
		a.s.Wait()
		a.setClock(a.clockNow().Add(time.Minute))
		execWake(t, a, `UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli())
		t3Session(t, a, "agy-ab-u2", "/work/ab-unbind-2", "thr-ab-unbind", 0)
		a.s.rehomeThreadWakeups(a.ctx)
		a.s.Wait()
		if got := threadJobs(t, a, jobsBefore, "thr-ab-unbind"); len(got) != 1 || !strings.Contains(got[0], "human abort after unbind") {
			t.Fatalf("expected abort wakeup on reconnected thr-ab-unbind after unbind, got %v", got)
		}

		// Part B: wp stage settle (pass -> advance to next stage) after SessionEnd
		// unbind during StateReviewing parks on AuthorSession and wakes + rebinds
		// once the T3 thread reconnects.
		issSettle, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Settle after unbind", Agent: "any"})
		if err != nil {
			t.Fatal(err)
		}
		runsSettle, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, issSettle.Key, "me/app", "feat/st-unbind", "/work/st-unbind")
		if err != nil {
			t.Fatal(err)
		}
		sSettle1 := t3Session(t, a, "agy-st-u1", "/work/st-unbind", "thr-st-unbind", 0)
		execWake(t, a, `UPDATE structured_stage_runs SET state = ?, session_id = ? WHERE id = ?`, stages.StateReviewing, sSettle1.Session, runsSettle[0].ID)
		if _, err := a.s.SessionHook(a.ctx, sSettle1, []HookEvent{hook("box", "agy-st-u1", "SessionEnd", func(h *HookEvent) {
			h.Cwd, h.EndReason, h.T3ThreadID = "/work/st-unbind", "exit", "thr-st-unbind"
		})}); err != nil {
			t.Fatalf("SessionEnd sSettle1: %v", err)
		}
		jobsBeforeSettle := len(a.jobs)
		if _, err := a.s.SettleStructuredStage(a.ctx, a.admin, a.p.Key, issSettle.Key, nil); err != nil {
			t.Fatalf("SettleStructuredStage: %v", err)
		}
		a.s.Wait()
		a.setClock(a.clockNow().Add(time.Minute))
		execWake(t, a, `UPDATE runners SET last_seen_at = ? WHERE name = 'box'`, a.clockNow().UnixMilli())
		sSettle2 := t3Session(t, a, "agy-st-u2", "/work/st-unbind-2", "thr-st-unbind", 0)
		a.s.rehomeThreadWakeups(a.ctx)
		a.s.Wait()
		if got := threadJobs(t, a, jobsBeforeSettle, "thr-st-unbind"); len(got) != 1 {
			t.Fatalf("expected 1 stage handoff wakeup on reconnected thr-st-unbind after settle, got %v", got)
		}
		var nextStageSess int64
		if err := a.s.db.R.QueryRow(`SELECT coalesce(session_id, 0) FROM structured_stage_runs WHERE id = ?`, runsSettle[1].ID).Scan(&nextStageSess); err != nil || nextStageSess != sSettle2.Session {
			t.Fatalf("expected next stage %d rebound to %d after rehome, got %d (err=%v)", runsSettle[1].ID, sSettle2.Session, nextStageSess, err)
		}

		// Part C: When a live replacement T3 session is bound to the issue after
		// the original session ended and unbound, wp stage abort wakes the live
		// replacement session immediately.
		issAbortRepl, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Abort wakes replacement after unbind", Agent: "any"})
		if err != nil {
			t.Fatal(err)
		}
		runsAbortRepl, err := a.s.StartStructuredWorkflow(a.ctx, a.admin, a.p.Key, issAbortRepl.Key, "me/app", "feat/ab-repl", "/work/ab-repl")
		if err != nil {
			t.Fatal(err)
		}
		sOldR := t3Session(t, a, "agy-ab-r1", "/work/ab-repl", "thr-ab-old", 0)
		execWake(t, a, `UPDATE structured_stage_runs SET state = ?, session_id = ? WHERE id = ?`, stages.StateReviewing, sOldR.Session, runsAbortRepl[0].ID)
		if _, err := a.s.SessionHook(a.ctx, sOldR, []HookEvent{hook("box", "agy-ab-r1", "SessionEnd", func(h *HookEvent) {
			h.Cwd, h.EndReason, h.T3ThreadID = "/work/ab-repl", "exit", "thr-ab-old"
		})}); err != nil {
			t.Fatalf("SessionEnd sOldR: %v", err)
		}
		t3Session(t, a, "agy-ab-r2", "/work/ab-repl", "thr-ab-repl", issAbortRepl.ID)
		jobsBeforeRepl := len(a.jobs)
		if _, err := a.s.AbortStructuredWorkflow(a.ctx, a.admin, a.p.Key, issAbortRepl.Key, "abort with replacement"); err != nil {
			t.Fatalf("AbortStructuredWorkflow with replacement: %v", err)
		}
		a.s.Wait()
		if got := threadJobs(t, a, jobsBeforeRepl, "thr-ab-repl"); len(got) != 1 || !strings.Contains(got[0], "abort with replacement") {
			t.Fatalf("expected abort wakeup on active replacement thr-ab-repl, got %v", got)
		}
	})
}
