package core

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/stages"
)

func enableStructuredWake(t *testing.T, a *apEnv) {
	t.Helper()
	registerAuditRunner(a)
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
	for n := range maxPRMergeSubsPerSession {
		if _, err := a.s.SubscribePRMerge(a.ctx, next, pr(100+n), PRMergeNotifyInput{}); err != nil {
			t.Fatal(err)
		}
	}
	sub, err := a.s.SubscribePRMerge(a.ctx, next, watched, PRMergeNotifyInput{})
	if err != nil || sub.SessionID != next.Session {
		t.Fatalf("transfer = %+v, %v", sub, err)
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
	hooked.SetMaxOpenConns(1)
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

// The same wakeups go on with the session /clear starts, and so does the merge
// watch, which would expire with the old session.
func TestAudit6029_1_ClearCarriesWakeupsAndMergeWatch(t *testing.T) {
	a := newAPEnv(t)
	enableDeliveryFeatures(t, a)
	attachTestRepo(t, a.env, a.p, "me/app")
	old := t3Session(t, a, "clear-old", "/work/clear", "", 0)
	next := t3Session(t, a, "clear-new", "/work/clear", "", 0)
	for i, key := range []string{"safety_release:1:1:h", "request:1:decided:1", "pr_merge:1:1:merged:1"} {
		if _, err := a.s.queueMessage(a.ctx, old.Session, fmt.Sprint("news ", i), key, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
	}
	execWake(t, a, `INSERT INTO pull_requests(forge_id, repo, number, url, state, title, created_at, updated_at)
		VALUES ((SELECT min(id) FROM forges), 'me/app', 5, 'https://git.example.com/me/app/pulls/5', 'open', 'PR', 1, 1)`)
	execWake(t, a, `INSERT INTO pr_merge_subscriptions(pr_id, session_id, user_id, state, created_at, updated_at, expires_at)
		SELECT id, ?, ?, 'waiting', 1, 1, ? FROM pull_requests WHERE number = 5`, old.Session, a.admin.ID(), a.clockNow().UnixMilli()+100000)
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
