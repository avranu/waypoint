package core

import (
	"strings"
	"testing"
)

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
	iss, err := a.s.CreateIssue(a.ctx, a.admin, IssueInput{Project: a.p.Key, Title: "Staged work"})
	if err != nil {
		t.Fatal(err)
	}
	old := t3Session(t, a, "agy-stage", "/work/s", "thr-stage", iss.ID)
	endWake(t, a, old.Session)
	jobs := len(a.jobs)
	a.s.onStageAbortedWakeup(a.ctx, a.admin, &Event{Kind: EvStructuredStage, Field: "aborted", ProjectID: a.p.ID, IssueID: iss.ID, IssueKey: iss.Key,
		Data: map[string]any{"session_ids": []int64{old.Session}, "stage_run_id": int64(7), "aborted_stages": int64(1)}})
	a.s.deliverStageMessage(a.ctx, iss.Issue, StructuredStageRun{SessionID: &old.Session}, "Stage settled.", "stage:8:complete")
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
