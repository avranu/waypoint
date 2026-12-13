package core

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Taskless pre-PR adversarial review (WP-2158): a branch-only wp ship with no
// named or held task still holds the pull request when the project has pre-PR
// review on, audits the branch, and opens the pull request once the audit is
// clean.
func TestTasklessReviewBeforePR(t *testing.T) {
	a, box, g := firstEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{Merge: true,
		Limits: AutopilotLimits{Review: ptrOf(true), SpacingMinutes: ptrOf(120)}}); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(time.Minute))

	res, err := a.ship("", ShipAuto, func(in *OpenPRInput) {
		in.Head = "fix-typo"
		in.Title = "Fix typo in helper"
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Held, "end your turn") || res.Notice != "" || res.Pull != nil || len(g.created) != 0 {
		t.Fatalf("held = %+v (opened %d)", res, len(g.created))
	}

	var roundID int64
	var issueID, runID, projectID sql.NullInt64
	var raw string
	if err := a.s.db.R.QueryRow(`SELECT id, issue_id, run_id, project_id, before_pr FROM work_log WHERE kind = 'review'`).
		Scan(&roundID, &issueID, &runID, &projectID, &raw); err != nil {
		t.Fatal(err)
	}
	if issueID.Valid || runID.Valid || !projectID.Valid || projectID.Int64 != a.p.ID {
		t.Fatalf("work_log refs: issue=%+v run=%+v project=%+v (want NULL, NULL, %d)", issueID, runID, projectID, a.p.ID)
	}
	if b := roundBeforePR(a.ctx, a.s.db.R, roundID); b == nil || b.Branch != "fix-typo" || b.Base != "main" || b.Repo != "acme/app" {
		t.Fatalf("before_pr = %q", raw)
	}
	a.s.sweepRounds(a.ctx)
	if r := a.round(roundID); r.state != RoundPending {
		t.Fatalf("swept: %+v", r)
	}

	note := a.stopWith("Pushed fix-typo; waiting for review.")
	if !strings.Contains(note.Note, "adversarial review comes next") {
		t.Errorf("note = %q", note.Note)
	}
	st := a.step()
	if st.state != StepDue || st.reviewID.Int64 != roundID || st.dueAt != a.clockNow().UnixMilli()+reviewStartDelay {
		t.Fatalf("step = %+v", st)
	}

	a.tick(61 * time.Second)
	ra, au := a.roundAuditRow(roundID)
	if au == nil || au.Target != "branch" || au.Ref != "fix-typo" || au.Base != "main" || au.Purpose != AuditReview || ra.note != "" {
		t.Fatalf("round audit = %+v %+v", ra, au)
	}
	a.endAudit(box, "done")
	a.tick(time.Second)
	a.s.Wait()
	for _, j := range a.jobs {
		var in AutopilotJob
		_ = json.Unmarshal(j.Input, &in)
		if in.ReviewOf != "" {
			t.Fatalf("clean audit typed a review job: %+v", in)
		}
	}
	if len(g.created) != 1 {
		t.Fatalf("opened %d PRs, want 1", len(g.created))
	}
	if g.created[0].Head != "fix-typo" || g.created[0].Title != "Fix typo in helper" {
		t.Fatalf("created PR = %+v", g.created[0])
	}
	if r := a.round(roundID); r.state != RoundDone {
		t.Fatalf("round after ship = %+v", r)
	}
	if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp == nil || !bp.ShipDone {
		t.Fatalf("before_pr after ship = %+v", bp)
	}
}

// Taskless wp ship respects --skip-review, stays silent when review is off,
// and warns with a notice (rather than failing silently) when review is on
// but no runner is online (WP-2158).
func TestTasklessReviewSkipAndNotice(t *testing.T) {
	t.Run("skip-review opens immediately and records triage skip", func(t *testing.T) {
		a, _, g := firstEnv(t)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{Merge: true,
			Limits: AutopilotLimits{Review: ptrOf(true)}}); err != nil {
			t.Fatal(err)
		}
		a.setClock(a.clockNow().Add(time.Minute))

		// First hold a round, then bypass with --skip-review.
		if res, err := a.ship("", ShipAuto, func(in *OpenPRInput) { in.Head = "quick-fix" }); err != nil || res.Held == "" {
			t.Fatalf("first ship = %+v, %v", res, err)
		}
		roundID := a.newestRoundID()

		res, err := a.ship("", ShipSkip, func(in *OpenPRInput) {
			in.Head = "quick-fix"
			in.Reason = "trivial comment fix"
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Held != "" || res.Pull == nil || len(g.created) != 1 {
			t.Fatalf("skip-review ship = %+v (created %d)", res, len(g.created))
		}
		if r := a.round(roundID); r.state != RoundSkipped {
			t.Fatalf("pending taskless round after skip = %+v, want skipped", r)
		}
		var issueID sql.NullInt64
		var projectID int64
		var action, why string
		if err := a.s.db.R.QueryRow(`SELECT issue_id, project_id, action, why FROM review_triage ORDER BY id DESC LIMIT 1`).
			Scan(&issueID, &projectID, &action, &why); err != nil {
			t.Fatal(err)
		}
		if issueID.Valid || projectID != a.p.ID || action != triageSkip || why != triageWhyAgentSkip {
			t.Fatalf("triage row = issue:%+v project:%d action:%q why:%q", issueID, projectID, action, why)
		}
	})

	t.Run("review off opens silently", func(t *testing.T) {
		a, _, g := firstEnv(t)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{Merge: true,
			Limits: AutopilotLimits{Review: ptrOf(false)}}); err != nil {
			t.Fatal(err)
		}
		res, err := a.ship("", ShipAuto, func(in *OpenPRInput) { in.Head = "no-review-branch" })
		if err != nil {
			t.Fatal(err)
		}
		if res.Held != "" || res.Notice != "" || res.Pull == nil || len(g.created) != 1 {
			t.Fatalf("review off ship = %+v (created %d)", res, len(g.created))
		}
	})

	t.Run("no online runner warns with notice", func(t *testing.T) {
		a, _, g := firstEnv(t)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{Merge: true,
			Limits: AutopilotLimits{Review: ptrOf(true)}}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`DELETE FROM runners`); err != nil {
			t.Fatal(err)
		}
		res, err := a.ship("", ShipAuto, func(in *OpenPRInput) { in.Head = "no-runner-branch" })
		if err != nil {
			t.Fatal(err)
		}
		if res.Held != "" || res.Pull == nil || len(g.created) != 1 {
			t.Fatalf("no runner ship = %+v (created %d)", res, len(g.created))
		}
		if !strings.Contains(res.Notice, "opens without its adversarial review first") {
			t.Fatalf("expected notice when review wanted but no runner online, got %q", res.Notice)
		}
	})
}

// Docs-only taskless changes still skip via triage without falsely flagging
// RiskErr when issueID == 0 (WP-2158).
func TestTasklessReviewDocsTriageSkips(t *testing.T) {
	a, _, g := firstEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{Merge: true,
		Limits: AutopilotLimits{Review: ptrOf(true), ReviewSkip: ptrOf(ReviewSkipOn)}}); err != nil {
		t.Fatal(err)
	}
	// Pick a branch head whose deterministic holdout roll is outside the 20% holdout.
	head := "docs-only-tweak"
	for i := 0; i < 100 && triageRoll(0, head) < triageHoldoutPct; i++ {
		head = "docs-only-tweak-" + itoa64(int64(i))
	}
	res, err := a.ship("", ShipAuto, func(in *OpenPRInput) {
		in.Head = head
		in.Change = &ChangeFacts{
			Numstat: "8\t2\tdocs/DEPLOY.md\n",
			Commits: 1,
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Held != "" || res.Pull == nil || len(g.created) != 1 {
		t.Fatalf("docs-only taskless ship = %+v (created %d)", res, len(g.created))
	}
	var issueID sql.NullInt64
	var action, rule string
	if err := a.s.db.R.QueryRow(`SELECT issue_id, action, rule FROM review_triage ORDER BY id DESC LIMIT 1`).
		Scan(&issueID, &action, &rule); err != nil {
		t.Fatal(err)
	}
	if issueID.Valid || action != triageSkip || rule != "docs" {
		t.Fatalf("triage = issue:%+v action:%q rule:%q, want NULL/skip/docs", issueID, action, rule)
	}
}

// Taskless review with findings queues a tmux review job with ReviewOf set to
// the branch name (and empty Key/Done), enforces marking before shipping, and
// supports multi-round review loops (including stakes inheritance and earlier
// findings context) before opening the pull request (WP-2158).
func TestTasklessReviewFindingsAndSecondRound(t *testing.T) {
	a, box, g := firstEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{Merge: true,
		Limits: AutopilotLimits{Review: ptrOf(true)}}); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(time.Minute))

	res, err := a.ship("", ShipAuto, func(in *OpenPRInput) {
		in.Head = "feat-auth"
		in.Title = "Harden auth check"
		in.Change = &ChangeFacts{
			Numstat: "30\t0\tinternal/auth/login.go\n",
			Commits: 1,
		}
	})
	if err != nil || res.Held == "" {
		t.Fatalf("first ship = %+v, %v", res, err)
	}
	round1 := a.newestRoundID()
	a.stopWith("Pushed feat-auth.")
	a.tick(61 * time.Second)
	a.endAudit(box, "done", "Missing nil check on session token")
	a.tick(time.Second)

	// Review job must carry branch name in ReviewOf and empty Done/Key.
	if len(a.jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(a.jobs))
	}
	var jobIn AutopilotJob
	if err := json.Unmarshal(a.jobs[0].Input, &jobIn); err != nil {
		t.Fatal(err)
	}
	if jobIn.ReviewOf != "feat-auth" || jobIn.Done != "" || jobIn.Key != "" {
		t.Fatalf("review job input = %+v", jobIn)
	}

	// Runner delivers the review prompt to the session.
	a.prompt(jobIn.Review)
	a.jobDone(1, AutopilotJobResult{Outcome: "reviewing"})

	// Trying to ship before marking findings stays held and names the finding.
	_, au1 := a.roundAuditRow(round1)
	unmarked, err := a.ship("", ShipPR, func(in *OpenPRInput) { in.Head = "feat-auth" })
	if err != nil || unmarked.Pull != nil || !strings.Contains(unmarked.Held, "1 finding still to decide") {
		t.Fatalf("unmarked ship = %+v, %v", unmarked, err)
	}

	// Mark the finding fixed and ship again with a new head SHA.
	fid := itoa64(au1.ID) + ".1"
	if _, err := a.s.MarkAuditFindings(a.ctx, a.ag, MarkFindings{
		IDs: []string{fid}, State: "fixed", Note: "Added nil check",
	}); err != nil {
		t.Fatal(err)
	}
	newHead := "2222222222222222222222222222222222222222"
	g.sm.Lock()
	g.heads["feat-auth"] = newHead
	g.sm.Unlock()

	res2, err := a.ship("", ShipPR, func(in *OpenPRInput) {
		in.Head = "feat-auth"
		in.HeadSHA = newHead
		in.HeadTime = shippedHeadTime + 60
	})
	if err != nil || res2.Held == "" {
		t.Fatalf("second ship = %+v, %v", res2, err)
	}
	a.stopWith("Waiting for check of marks.")
	a.endCheck(box, "done")
	a.s.Wait()

	round2 := a.newestRoundID()
	if round2 == round1 {
		t.Fatalf("expected round 2 after high finding on round 1, still on round %d", round1)
	}
	var r2Issue sql.NullInt64
	var r2Project int64
	if err := a.s.db.R.QueryRow(`SELECT issue_id, project_id FROM work_log WHERE id = ?`, round2).Scan(&r2Issue, &r2Project); err != nil {
		t.Fatal(err)
	}
	if r2Issue.Valid || r2Project != a.p.ID {
		t.Fatalf("round 2 refs: issue=%+v project=%d", r2Issue, r2Project)
	}
	r2Row, err := roundByID(a.ctx, a.s.db.R, round2)
	if err != nil {
		t.Fatal(err)
	}
	if ctxText := a.s.roundContext(a.ctx, r2Row); !strings.Contains(ctxText, "Missing nil check on session token") {
		t.Errorf("round 2 context missing earlier finding: %q", ctxText)
	}

	// Run round 2 audit clean -> auto-opens the PR.
	a.stopWith("Fixed the nil check.")
	a.tick(61 * time.Second)
	a.endAudit(box, "done")
	a.tick(time.Second)
	a.s.Wait()

	// Verify round 2 inherited high stakes from round 1.
	var stakes2 string
	if err := a.s.db.R.QueryRow(`SELECT tier FROM review_stakes WHERE round_id = ?`, round2).Scan(&stakes2); err != nil {
		t.Fatal(err)
	}
	if stakes2 != StakesHigh {
		t.Errorf("round 2 stakes = %q, want %q (inherited from round 1)", stakes2, StakesHigh)
	}
	if len(g.created) != 1 {
		t.Fatalf("opened %d PRs after clean round 2, want 1", len(g.created))
	}
}

// CLI-polled non-Claude sessions (Antigravity, Codex, OpenCode, Gemini) get
// taskless pre-PR adversarial review without tmux, receive findings via
// AwaitShipNewsFor/AckShipNewsFor keyed by branch, and receive ShipNewsPull
// when a clean round auto-opens the PR (WP-2158).
func TestTasklessCLIPolledShipNews(t *testing.T) {
	a, _, g := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-taskless-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Repo: "acme/app", Head: "ag-branch", Title: "Branch-only change",
		Body: "Changes.", Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Held == "" || res.Pull != nil {
		t.Fatalf("expected held for taskless CLI-polled ship, got %+v", res)
	}

	a.tick(time.Second)
	var auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE 'review-round:%' ORDER BY id DESC LIMIT 1`).Scan(&auditID); err != nil {
		t.Fatalf("expected review audit to be queued: %v", err)
	}

	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = '1 finding', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Unhandled error in handler', 'internal/api/handler.go', 42, 'high', 'Error ignored.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)
	if len(a.jobs) != 0 {
		t.Fatalf("unexpected tmux jobs for CLI-polled session: %+v", a.jobs)
	}

	news, err := a.s.AwaitShipNewsFor(a.ctx, ag, "ag-taskless-1", "laptop", "", "ag-branch", 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if news.Outcome != ShipNewsFindings || !strings.Contains(news.Text, "Unhandled error in handler") || len(news.IDs) == 0 {
		t.Fatalf("AwaitShipNewsFor = %+v", news)
	}
	if err := a.s.AckShipNewsFor(a.ctx, ag, "ag-taskless-1", "laptop", "", "ag-branch", news.IDs); err != nil {
		t.Fatal(err)
	}
	after, err := a.s.AwaitShipNewsFor(a.ctx, ag, "ag-taskless-1", "laptop", "", "ag-branch", 30*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if after.Outcome != ShipNewsWaiting {
		t.Fatalf("after ack = %+v, want waiting", after)
	}

	// Clean taskless branch auto-opens PR and returns ShipNewsPull via branch wait.
	g.sm.Lock()
	g.heads["ag-clean"] = shippedHead
	g.sm.Unlock()
	res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Repo: "acme/app", Head: "ag-clean", Title: "Clean branch",
		Body: "Clean.", Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res2.Held == "" {
		t.Fatalf("second ship = %+v, %v", res2, err)
	}
	a.tick(time.Second)
	var audit2 int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE 'review-round:%' ORDER BY id DESC LIMIT 1`).Scan(&audit2); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Clean', finished_at = ? WHERE id = ?`, a.s.nowMS(), audit2); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)
	a.s.Wait()

	pulled, err := a.s.AwaitShipNewsFor(a.ctx, ag, "ag-taskless-1", "laptop", "", "ag-clean", 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if pulled.Outcome != ShipNewsPull || pulled.Pull == nil || pulled.Pull.Number == 0 {
		t.Fatalf("clean taskless AwaitShipNewsFor = %+v, want ShipNewsPull", pulled)
	}
}

// ReportReviewBranch lets a session record its own review findings for a
// taskless branch round without needing a task key (WP-2158).
func TestTasklessReportReviewBranch(t *testing.T) {
	a, box, _ := firstEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{Merge: true,
		Limits: AutopilotLimits{Review: ptrOf(true)}}); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(time.Minute))

	res, err := a.ship("", ShipAuto, func(in *OpenPRInput) { in.Head = "own-review-branch" })
	if err != nil || res.Held == "" {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	a.stopWith("Pushed.")
	a.tick(61 * time.Second)
	for i := 0; i < 4; i++ {
		var status string
		if a.s.db.R.QueryRow(`SELECT status FROM code_audits ORDER BY id DESC LIMIT 1`).Scan(&status) == nil && (status == "queued" || status == "running") {
			a.endAudit(box, "failed")
			a.tick(time.Second)
		}
	}
	if len(a.jobs) == 0 {
		t.Fatalf("expected fallback review job for session")
	}
	a.jobDone(len(a.jobs), AutopilotJobResult{Outcome: "reviewing"})

	// A --none report with no reviewer report on record must be refused (audit 2671.1 / 2673.1).
	if _, err := a.s.ReportReviewBranch(a.ctx, a.ag, "own-review-branch", ReviewReportInput{
		None:    true,
		Summary: "Checked auth path",
	}); err == nil || !strings.Contains(err.Error(), "Waypoint kept no report of a reviewer") {
		t.Fatalf("--none without reviewer report: err = %v, want refusal", err)
	}

	// A task run of the session that ended recently must not take the review
	// of the branch-only round (audit 2687.1).
	old := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Earlier task"})
	if _, err := a.s.db.W.Exec(`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id) VALUES (?, 'claude', 'work', ?, ?, ?, 'done', ?)`,
		old.ID, a.admin.User.ID, a.s.nowMS()-1000, a.s.nowMS()-500, a.ag.Session); err != nil {
		t.Fatal(err)
	}

	// Recording a taskless SubagentStop adversarial review stores a WorkOwnReview
	// row and allows --none reporting.
	if _, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{{
		Event:       "SubagentStop",
		SessionID:   a.cli,
		Machine:     "box",
		AgentType:   "adversarial-review",
		AgentReport: "Reviewed own-review-branch thoroughly; no issues found.",
	}}); err != nil {
		t.Fatal(err)
	}
	var ownCount int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = ? AND issue_id IS NULL AND project_id = ? AND session_id = ?`,
		WorkOwnReview, a.p.ID, a.ag.Session).Scan(&ownCount); err != nil || ownCount != 1 {
		t.Fatalf("taskless own_review rows = %d, %v (want 1)", ownCount, err)
	}
	if _, err := a.s.ReportReviewBranch(a.ctx, a.ag, "own-review-branch", ReviewReportInput{
		None:    true,
		Summary: "Adversarial subagent reviewed own-review-branch and found no issues.",
	}); err != nil {
		t.Fatalf("--none after SubagentStop own review: %v", err)
	}

	rep, err := a.s.ReportReviewBranch(a.ctx, a.ag, "own-review-branch", ReviewReportInput{
		Summary: "Checked auth path",
		Report:  `{"summary":"Found 1 bug","findings":[{"title":"Nil deref","path":"a.go","line":10,"severity":"high","problem":"p is nil","outcome":"fixed","note":"guarded"}]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Audit == nil || len(rep.Audit.Findings) != 1 || rep.Audit.Findings[0].Title != "Nil deref" {
		t.Fatalf("report = %+v", rep)
	}
}

// Reusing a branch name for a new taskless ship after the previous PR merged
// starts a fresh review round instead of treating the earlier completed round
// as covering the new changes (WP-2158).
func TestTasklessBranchReuseAfterMergeGetsFreshReview(t *testing.T) {
	a, box, g := firstEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{Merge: true,
		Limits: AutopilotLimits{Review: ptrOf(true)}}); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(time.Minute))

	res, err := a.ship("", ShipAuto, func(in *OpenPRInput) { in.Head = "reuse-branch" })
	if err != nil || res.Held == "" {
		t.Fatalf("first ship = %+v, %v", res, err)
	}
	firstRound := a.newestRoundID()
	a.stopWith("Pushed first.")
	a.tick(61 * time.Second)
	a.endAudit(box, "done")
	a.tick(time.Second)
	a.s.Wait()
	if len(g.created) != 1 {
		t.Fatalf("created %d PRs, want 1", len(g.created))
	}

	// Mark the first PR merged, push a new head on the same branch name, and ship again.
	if _, err := a.s.db.W.Exec(`UPDATE pull_requests SET state = 'merged' WHERE head_ref = 'reuse-branch'`); err != nil {
		t.Fatal(err)
	}
	secondHead := "3333333333333333333333333333333333333333"
	g.sm.Lock()
	g.heads["reuse-branch"] = secondHead
	g.sm.Unlock()
	a.setClock(a.clockNow().Add(time.Minute))

	res2, err := a.ship("", ShipAuto, func(in *OpenPRInput) {
		in.Head = "reuse-branch"
		in.HeadSHA = secondHead
		in.HeadTime = shippedHeadTime + 120
	})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Held == "" || res2.Pull != nil || len(g.created) != 1 {
		t.Fatalf("expected fresh review hold after merge, got %+v (created %d)", res2, len(g.created))
	}
	if secondRound := a.newestRoundID(); secondRound == firstRound {
		t.Fatalf("expected a new round ID, still %d", firstRound)
	}
}

// Work log stats, triage stats, stakes stats, nitpick stats, and PR merge hold
// all work cleanly with taskless review rounds (issue_id IS NULL) (WP-2158).
func TestTasklessReviewStatsAndMergeHold(t *testing.T) {
	a, box, _ := firstEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{Merge: true,
		Limits: AutopilotLimits{Review: ptrOf(true)}}); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(time.Minute))

	// Open a PR with --skip-review first, then request an explicit --review round on it.
	opened, err := a.ship("", ShipSkip, func(in *OpenPRInput) {
		in.Head = "hold-branch"
		in.Reason = "open draft first"
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial ship = %+v, %v", opened, err)
	}
	// Request a taskless review round while the PR is open.
	held, err := a.ship("", ShipReview, func(in *OpenPRInput) {
		in.Head = "hold-branch"
		in.Force = true
	})
	if err != nil || held.Held == "" {
		t.Fatalf("--review ship = %+v, %v", held, err)
	}
	// Merge hold must see the pending taskless round for this PR's repo+branch.
	pr, err := a.s.prByID(a.ctx, a.s.db.R, opened.Pull.ID)
	if err != nil {
		t.Fatal(err)
	}
	if why, _, err := a.s.reviewHold(a.ctx, pr); err != nil || why == "" {
		t.Fatalf("reviewHold = %q, %v (want non-empty hold while taskless round active)", why, err)
	}

	// Finish the round so work_log, review_triage, and review_stakes all have taskless rows.
	a.stopWith("Pushed for review.")
	a.tick(61 * time.Second)
	a.endAudit(box, "done")
	a.tick(time.Second)
	a.s.Wait()

	if stats, err := a.s.GetWorkLogStats(a.ctx, a.admin, a.p.Key, 30); err != nil || stats.Total.Rounds < 1 {
		t.Fatalf("GetWorkLogStats = %+v, %v", stats, err)
	}
	if ts, err := a.s.GetReviewTriageStats(a.ctx, a.admin, a.p.Key, 30, true); err != nil || len(ts.Rows) < 1 {
		t.Fatalf("GetReviewTriageStats = %+v, %v", ts, err)
	}
	if _, err := a.s.GetRoundStats(a.ctx, a.admin, a.p.Key, 30, true); err != nil {
		t.Fatalf("GetRoundStats err = %v", err)
	}
}

// Taskless --skip-review only sweeps pending taskless rounds matching the same
// project and repo (as well as branch), so shipping a common branch name like
// fix-typo in one project/repo never silently skips another session's pending
// review round in a different project or repo (audit 2658.1).
func TestTasklessSkipReviewDoesNotSweepOtherRepoOrProject(t *testing.T) {
	a, _, g := firstEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{Merge: true,
		Limits: AutopilotLimits{Review: ptrOf(true)}}); err != nil {
		t.Fatal(err)
	}

	// Second project + repo owned by the same user, plus a second repo in the first project.
	p2 := a.project(a.admin, "OPS", "kanban")
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, p2.Key, AutopilotSettingInput{Merge: true,
		Limits: AutopilotLimits{Review: ptrOf(true)}}); err != nil {
		t.Fatal(err)
	}
	var forgeID int64
	if err := a.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, a.p.ID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.AddProjectRepo(a.ctx, a.admin, p2.Key, forgeID, "acme/ops", false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.AddProjectRepo(a.ctx, a.admin, a.p.Key, forgeID, "acme/docs", false); err != nil {
		t.Fatal(err)
	}

	startSess := func(cli, cwd, repo string) *Actor {
		ag := &Actor{User: a.admin.User, Agent: "claude"}
		res, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
			Event: "SessionStart", SessionID: cli, Machine: "box", Cwd: cwd, Repo: repo,
		}})
		if err != nil {
			t.Fatal(err)
		}
		ag.Session = res.Session
		return ag
	}

	sessOtherProj := startSess("cli-ops", "/work/ops", "acme/ops")
	sessOtherRepo := startSess("cli-docs", "/work/docs", "acme/docs")
	sessSameRepo := startSess("cli-app-2", "/work/app2", "acme/app")

	a.setClock(a.clockNow().Add(time.Minute))
	g.sm.Lock()
	g.heads["fix-typo"] = "5h1pped"
	g.sm.Unlock()

	shipTaskless := func(actor *Actor, proj, repo, review, reason string) *OpenPRResult {
		t.Helper()
		res, err := a.s.OpenPullRequest(a.ctx, actor, OpenPRInput{
			Project:  proj,
			Repo:     repo,
			Head:     "fix-typo",
			Title:    "Fix typo",
			Review:   review,
			Reason:   reason,
			HeadSHA:  "5h1pped",
			HeadTime: shippedHeadTime,
		})
		if err != nil {
			t.Fatalf("OpenPullRequest(%s, %s, %s): %v", proj, repo, review, err)
		}
		return res
	}

	// Schedule pending taskless rounds for branch "fix-typo" in:
	// 1. project a.p / acme/app (session a.ag)
	// 2. project p2  / acme/ops (session sessOtherProj)
	// 3. project a.p / acme/docs (session sessOtherRepo)
	if res := shipTaskless(a.ag, a.p.Key, "acme/app", ShipAuto, ""); res.Held == "" {
		t.Fatalf("app ship not held: %+v", res)
	}
	roundApp := a.newestRoundID()
	if res := shipTaskless(sessOtherProj, p2.Key, "acme/ops", ShipAuto, ""); res.Held == "" {
		t.Fatalf("ops ship not held: %+v", res)
	}
	roundOps := a.newestRoundID()
	if res := shipTaskless(sessOtherRepo, a.p.Key, "acme/docs", ShipAuto, ""); res.Held == "" {
		t.Fatalf("docs ship not held: %+v", res)
	}
	roundDocs := a.newestRoundID()

	// Skip review for acme/app fix-typo from another session in the same project & repo.
	// This MUST sweep roundApp, and MUST NOT touch roundOps or roundDocs.
	res := shipTaskless(sessSameRepo, a.p.Key, "acme/app", ShipSkip, "trivial typo")
	if res.Pull == nil {
		t.Fatalf("skip ship did not open PR: %+v", res)
	}

	if got := a.round(roundApp).state; got != RoundSkipped {
		t.Errorf("same-repo round %d state = %q, want %q", roundApp, got, RoundSkipped)
	}
	if got := a.round(roundOps).state; got != RoundPending {
		t.Errorf("other-project round %d state = %q, want %q (must not be swept)", roundOps, got, RoundPending)
	}
	if got := a.round(roundDocs).state; got != RoundPending {
		t.Errorf("other-repo round %d state = %q, want %q (must not be swept)", roundDocs, got, RoundPending)
	}
	var opsStep, docsStep string
	if err := a.s.db.R.QueryRow(`SELECT state FROM autopilot_steps WHERE session_id = ?`, sessOtherProj.Session).Scan(&opsStep); err != nil || opsStep != StepDue {
		t.Errorf("other-project step = %q, %v (want %q)", opsStep, err, StepDue)
	}
	if err := a.s.db.R.QueryRow(`SELECT state FROM autopilot_steps WHERE session_id = ?`, sessOtherRepo.Session).Scan(&docsStep); err != nil || docsStep != StepDue {
		t.Errorf("other-repo step = %q, %v (want %q)", docsStep, err, StepDue)
	}
}

// Server-side ship of a taskless held review round with an empty stored
// beforePR.Title must not fall back straight to an opaque branch name like
// t3/89eb73d0 when Message, Summary, commit subjects, or a descriptive branch
// name are available (WP-2286).
func TestTasklessHeldShipTitleFallback(t *testing.T) {
	cases := []struct {
		name       string
		branch     string
		message    string
		summary    string
		bodyInputs *PRBodyInputs
		wantTitle  string
	}{
		{
			name:      "prefers first line of message on opaque branch",
			branch:    "t3/89eb73d0",
			message:   "Add job deduplication\n\nNormalizes URLs before insert.",
			summary:   "Shipped deduplication.",
			wantTitle: "Add job deduplication",
		},
		{
			name:    "ignores reply-style summary and uses commit subject",
			branch:  "t3/56e88f6b",
			summary: "Done, ready for you.",
			bodyInputs: &PRBodyInputs{
				Commits: []string{"Fix retry backoff", "Add test"},
			},
			wantTitle: "Fix retry backoff",
		},
		{
			name:    "skips placeholder summary and uses first meaningful commit subject",
			branch:  "t3/9cf9b276",
			summary: "{task} shipped in PR #{pr} ({url}): fixed parser timeout.",
			bodyInputs: &PRBodyInputs{
				Summary: "- Merge branch 'main'\n- Fix parser timeout",
				Commits: []string{
					"Merge branch 'main' into t3/9cf9b276",
					"Fix parser timeout\n\nBound HTTP client timeout.",
					"Add timeout regression test",
				},
			},
			wantTitle: "Fix parser timeout",
		},
		{
			name:      "humanizes descriptive non-opaque branch when no message or summary",
			branch:    "feat/add-salary-filter",
			wantTitle: "Add salary filter",
		},
		{
			name:      "falls back to raw branch only when opaque and no other context exists",
			branch:    "t3/4f479820",
			wantTitle: "t3/4f479820",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, box, g := firstEnv(t)
			if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
				Merge:  true,
				Limits: AutopilotLimits{Review: ptrOf(true), SpacingMinutes: ptrOf(120)},
			}); err != nil {
				t.Fatal(err)
			}
			a.setClock(a.clockNow().Add(time.Minute))

			res, err := a.ship("", ShipAuto, func(in *OpenPRInput) {
				in.Head = tc.branch
				in.Title = "placeholder-cleared-below"
				if tc.message != "" {
					m := tc.message
					in.Message = &m
				}
				if tc.summary != "" {
					s := tc.summary
					in.Summary = &s
				}
				in.BodyInputs = tc.bodyInputs
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Held == "" || len(g.created) != 0 {
				t.Fatalf("expected held round, got %+v (created %d)", res, len(g.created))
			}

			// Simulate a stored held round whose before_pr.title is empty
			// (the exact failure path at review_held.go:239-248).
			var roundID int64
			var raw string
			if err := a.s.db.R.QueryRow(`SELECT id, before_pr FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID, &raw); err != nil {
				t.Fatal(err)
			}
			var bp beforePR
			if err := json.Unmarshal([]byte(raw), &bp); err != nil {
				t.Fatal(err)
			}
			bp.Title = ""
			patched, err := json.Marshal(bp)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = ? WHERE id = ?`, string(patched), roundID); err != nil {
				t.Fatal(err)
			}

			a.stopWith("Pushed " + tc.branch + "; waiting for review.")
			a.tick(61 * time.Second)
			a.endAudit(box, "done")
			a.tick(time.Second)
			a.s.Wait()

			if len(g.created) != 1 {
				t.Fatalf("opened %d PRs, want 1", len(g.created))
			}
			if got := g.created[0].Title; got != tc.wantTitle {
				t.Errorf("PR title = %q, want %q", got, tc.wantTitle)
			}
		})
	}
}
