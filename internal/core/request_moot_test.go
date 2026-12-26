package core

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

// seedAuditFinding inserts a minimal code_audits + code_audit_findings row so
// behavioral tests can exercise audit-finding filing guards, event/sweeper
// auto-close, and cross-agent moot withdrawal.
func seedAuditFinding(t *testing.T, e *env, projectID int64, auditID int64, ordinal int, state string) {
	t.Helper()
	now := e.s.nowMS()
	var forgeID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
		f, ferr := e.s.CreateForge(e.ctx, e.admin, ForgeInput{
			Kind:    ptr("forgejo"),
			Name:    ptr("Test Forge"),
			BaseURL: ptr("https://git.example.com"),
			Token:   ptr("tok"),
		})
		if ferr != nil {
			t.Fatal(ferr)
		}
		forgeID = f.ID
	}
	_, err := e.s.db.W.Exec(`INSERT OR IGNORE INTO code_audits(id, project_id, forge_id, repo, target, title, status, owner_id, created_at)
		VALUES (?, ?, ?, 'me/app', 'pr', 'Audit', 'done', ?, ?)`,
		auditID, projectID, forgeID, e.admin.ID(), now)
	if err != nil {
		t.Fatal(err)
	}
	var decidedAt any
	if state != "open" {
		decidedAt = now
	}
	_, err = e.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, severity, state, decided_at)
		VALUES (?, ?, 'Finding', 'medium', ?, ?)`,
		auditID, ordinal, state, decidedAt)
	if err != nil {
		t.Fatal(err)
	}
}

// WP-2856: filing-time auto-linking of single unambiguous title issue keys,
// duplicate coalescing across command/action/change, and rejection of already
// moot or unrunnable requests.
func TestFilingTimeCoalescingAndMootRejectionWP2856(t *testing.T) {
	r := newReqEnv(t)
	iss1 := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "First task"})
	iss2 := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Second task"})
	secret := r.project(r.admin, "Secret", "kanban")
	hidden := r.issue(r.admin, IssueInput{Project: secret.Key, Title: "Hidden task"})

	// 1. Single unambiguous title issue key auto-links; multiple keys, personal
	// requests, and unreadable projects do not.
	linked, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Configure webhook for " + iss1.Key,
	})
	if err != nil || !created || linked.Issue == nil || linked.Issue.Key != iss1.Key {
		t.Fatalf("auto-link single title issue: req=%+v created=%v err=%v", linked, created, err)
	}
	ambig, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Compare " + iss1.Key + " vs " + iss2.Key,
	})
	if err != nil || ambig.Issue != nil {
		t.Fatalf("ambiguous title should not auto-link: issue=%+v err=%v", ambig.Issue, err)
	}
	personal, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:    RequestAction,
		Project: "me",
		Title:   "Personal reminder about " + iss1.Key,
	})
	if err != nil || personal.Issue != nil {
		t.Fatalf("personal request should not auto-link: issue=%+v err=%v", personal.Issue, err)
	}
	unseen, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Mentions hidden " + hidden.Key,
	})
	if err != nil || unseen.Issue != nil {
		t.Fatalf("hidden issue should not auto-link: issue=%+v err=%v", unseen.Issue, err)
	}

	// 2. Duplicate coalescing for command, action, audit-finding action, and change.
	cmd1, new1, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestCommand,
		Issue: iss1.Key,
		Title: "Run: make deploy",
		Cells: []CellInput{{Command: "make deploy"}},
	})
	if err != nil || !new1 {
		t.Fatalf("cmd1: new=%v err=%v", new1, err)
	}
	cmd2, new2, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestCommand,
		Issue: iss1.Key,
		Title: "Deploy via make deploy",
		Cells: []CellInput{{Command: "make deploy"}},
	})
	if err != nil || new2 || cmd2.ID != cmd1.ID {
		t.Fatalf("cmd2 should coalesce into cmd1(%d): id=%d new=%v err=%v", cmd1.ID, cmd2.ID, new2, err)
	}
	cmdForced, newForced, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestCommand,
		Issue: iss1.Key,
		Title: "Run: make deploy",
		Cells: []CellInput{{Command: "make deploy"}},
		Force: true,
	})
	if err != nil || !newForced || cmdForced.ID == cmd1.ID {
		t.Fatalf("forced cmd should create new row: id=%d new=%v err=%v", cmdForced.ID, newForced, err)
	}

	// Audit-finding actions targeting the same findings and same intent coalesce;
	// opposite intents (reject vs fix) do NOT coalesce.
	seedAuditFinding(t, r.env, r.p.ID, 193, 1, "open")
	seedAuditFinding(t, r.env, r.p.ID, 193, 2, "open")
	a1, newA1, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Reject audit findings 193.1-193.2",
	})
	if err != nil || !newA1 {
		t.Fatalf("a1: new=%v err=%v", newA1, err)
	}
	a2, newA2, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Please dismiss audit findings 193.1,193.2.",
	})
	if err != nil || newA2 || a2.ID != a1.ID {
		t.Fatalf("a2 should coalesce into a1(%d): id=%d new=%v err=%v", a1.ID, a2.ID, newA2, err)
	}
	aFix, newAFix, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Fix audit findings 193.1-193.2",
	})
	if err != nil || !newAFix || aFix.ID == a1.ID {
		t.Fatalf("opposite-intent fix action should NOT coalesce with reject: id=%d new=%v err=%v", aFix.ID, newAFix, err)
	}
	// Differing non-empty bodies on actions do NOT silently coalesce.
	b1, newB1, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{Kind: RequestAction, Title: "Rotate API key", Body: "For staging"})
	if err != nil || !newB1 {
		t.Fatalf("b1: %v", err)
	}
	b2, newB2, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{Kind: RequestAction, Title: "Rotate API key", Body: "For production"})
	if err != nil || !newB2 || b2.ID == b1.ID {
		t.Fatalf("differing body should NOT coalesce: id=%d new=%v err=%v", b2.ID, newB2, err)
	}

	// Identical change requests (same files + commit message) coalesce; distinct message stays separate.
	fileIn := []RequestFileInput{{Path: "CLAUDE.md", BaseSHA: udiff.GitBlobSHA("a\n"), Base: "a\n", Content: "b\n"}}
	ch1, newCh1, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{Kind: RequestChange, Issue: iss1.Key, Title: "Update CLAUDE.md", Message: "Tighten rules", Files: fileIn})
	if err != nil || !newCh1 {
		t.Fatalf("ch1: new=%v err=%v", newCh1, err)
	}
	ch2, newCh2, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{Kind: RequestChange, Issue: iss1.Key, Title: "Update CLAUDE.md again", Message: "Tighten rules", Files: fileIn})
	if err != nil || newCh2 || ch2.ID != ch1.ID {
		t.Fatalf("ch2 should coalesce into ch1(%d): id=%d new=%v err=%v", ch1.ID, ch2.ID, newCh2, err)
	}
	ch3, newCh3, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{Kind: RequestChange, Issue: iss1.Key, Title: "Update CLAUDE.md", Message: "Different commit message", Files: fileIn})
	if err != nil || !newCh3 || ch3.ID == ch1.ID {
		t.Fatalf("different change message should NOT coalesce: id=%d new=%v err=%v", ch3.ID, newCh3, err)
	}

	// 3. Hardcoded ephemeral runner job worktree in command string is rejected (WP-504).
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestCommand,
		Title: "Run tests in runner job dir",
		Cells: []CellInput{{Command: "cd /home/u/.cache/waypoint/runner/work/job716-1021246405 && npm test"}},
	}); !IsInvalid(err) || !strings.Contains(err.Error(), "runner job worktree") {
		t.Fatalf("embedded job worktree command: err=%v, want invalid", err)
	}

	// 4. Already-cancelled issue rejects filing (unless Force=true).
	cancelIss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Dropped work"})
	var cancelName string
	if err := r.s.db.R.QueryRow(`SELECT name FROM statuses WHERE project_id = ? AND category = 'canceled' LIMIT 1`, r.p.ID).Scan(&cancelName); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.UpdateIssue(r.ctx, r.admin, cancelIss.Key, IssuePatch{Status: &cancelName}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Settle " + cancelIss.Key + "'s Plan stage",
	}); !IsInvalid(err) {
		t.Fatalf("request for cancelled issue: err=%v, want invalid", err)
	}
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Settle " + cancelIss.Key + "'s Plan stage",
		Force: true,
	}); err != nil {
		t.Fatalf("forced request for cancelled issue failed: %v", err)
	}

	// 5. Issue superseded by a Done issue rejects filing.
	oldIss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Old approach"})
	newIss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "New approach"})
	doneSt := "Done"
	if _, err := r.s.UpdateIssue(r.ctx, r.admin, newIss.Key, IssuePatch{Status: &doneSt}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.Relate(r.ctx, r.admin, newIss.Key, RelationInput{Kind: "supersedes", Issue: oldIss.Key}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Issue: oldIss.Key,
		Title: "Switch settings after " + oldIss.Key + " deploys",
	}); !IsInvalid(err) || !strings.Contains(err.Error(), "superseded") {
		t.Fatalf("request for superseded issue: err=%v, want invalid", err)
	}

	// 6. Pre-ship action on Done issue is rejected; post-deploy action is allowed.
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Release " + newIss.Key + "'s safety screen so wp ship can open its PR",
	}); !IsInvalid(err) {
		t.Fatalf("pre-ship action on Done issue: err=%v, want invalid", err)
	}
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Issue: newIss.Key,
		Title: "Rotate prod token after " + newIss.Key + " deploys",
	}); err != nil {
		t.Fatalf("post-deploy action on Done issue should succeed: %v", err)
	}

	// 7. Already-settled (fixed/rejected) audit findings reject rejection asks,
	// while 'confirmed' findings (still open work to fix!) and reopen asks are allowed.
	seedAuditFinding(t, r.env, r.p.ID, 202, 1, "rejected")
	seedAuditFinding(t, r.env, r.p.ID, 202, 2, "confirmed")
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Reject audit finding 202.1.",
	}); !IsInvalid(err) || !strings.Contains(err.Error(), "already decided") {
		t.Fatalf("request for already-decided audit finding: err=%v, want invalid", err)
	}
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Fix audit finding 202.2",
	}); err != nil {
		t.Fatalf("confirmed finding is still open work and must be allowed: %v", err)
	}
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Reopen audit finding 202.1",
	}); err != nil {
		t.Fatalf("reopen ask for decided finding should succeed: %v", err)
	}
	// Oversized audit range fails closed instead of extracting a subset.
	if refs, _ := extractAuditFindingRefs("Reject audit findings 202.1-202.25", nil); len(refs) != 0 {
		t.Fatalf("oversized range must fail closed, got %+v", refs)
	}
	// Adjacent comma-no-space and trailing period extract ALL refs cleanly.
	if refs, intent := extractAuditFindingRefs("Reject audit findings 202.1,202.2.", nil); !intent || len(refs) != 2 {
		t.Fatalf("adjacent comma + trailing period: refs=%+v intent=%v, want 2 refs + intent", refs, intent)
	}

	// 8. Pre-merge PR diagnostic on already-merged PR is rejected; post-merge rollout
	// and follow-up review asks are allowed.
	var forgeID int64
	if err := r.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	now := r.s.nowMS()
	if _, err := r.s.db.W.Exec(`INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, sync_issues, created_at, hook_state) VALUES (?, ?, 'acme/app', 0, ?, '')`, r.p.ID, forgeID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at, merged_at)
		VALUES (?, 'acme/app', 646, 'Merged PR', 'dev', 'https://git.example.com/acme/app/pulls/646', 'main', 'feat-646', 'abc', 'merged', ?, ?, ?)`,
		forgeID, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestCommand,
		Title: "Paste the failed CodeQL report for PR 646",
		Cells: []CellInput{{Command: "curl -sS http://10.2.0.246/646.md"}},
	}); !IsInvalid(err) || !strings.Contains(err.Error(), "already merged") {
		t.Fatalf("pre-merge request on merged PR: err=%v, want invalid", err)
	}
	for _, allowedTitle := range []string{
		"Roll out merged acme/app#646 onto legba",
		"Deploy after merge of PR 646",
		"Review PR 646 changes for follow-up bugs",
		"Investigate why wp ship hung on " + newIss.Key,
	} {
		if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:  RequestAction,
			Title: allowedTitle,
		}); err != nil {
			t.Fatalf("legitimate follow-up %q was wrongly rejected: %v", allowedTitle, err)
		}
	}
}

// WP-2856: event-time and sweeper auto-close for exit-0 commands, decided audit
// findings, superseded/cancelled title-named issues, title-named merged PRs,
// pre-ship actions on Done issues, and ended ephemeral runner-worktree commands.
func TestEventAndSweeperAutoCloseWP2856(t *testing.T) {
	t.Run("command_exit_0_immediate_and_historical_sweep", func(t *testing.T) {
		r := newReqEnv(t)
		run := r.runner()
		zero := 0

		// Single-cell command: edited dry-run exit 0 keeps it open; exact command exit 0 completes it.
		q := r.ask(RequestInput{Kind: RequestCommand, Title: "Deploy hotfix", Cells: []CellInput{{Command: "make deploy"}}})
		if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, "make deploy --dry-run"); err != nil {
			t.Fatal(err)
		}
		run.finish(r, 1, RunnerJob{State: "done", ExitCode: &zero, Output: "dry-run ok\n"})
		if got, _ := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0); got.State != RequestOpen {
			t.Fatalf("edited dry-run closed command request: state=%s", got.State)
		}
		if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); err != nil {
			t.Fatal(err)
		}
		run.finish(r, 2, RunnerJob{State: "done", ExitCode: &zero, Output: "deployed\n"})
		if got, _ := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0); got.State != RequestDone || got.Decision != "ran" || got.DecidedBy == nil || got.DecidedBy.Username != "ana" {
			t.Fatalf("exact exit 0 command: state=%s decision=%q by=%+v", got.State, got.Decision, got.DecidedBy)
		}
		if res := r.stop(); !strings.Contains(res.Text, "Deploy hotfix") || !strings.Contains(res.Text, "(exit 0)") {
			t.Fatalf("agent not told of auto-completed command: %q", res.Text)
		}

		// Multi-cell command stays open until ALL cells finish exit 0.
		multi := r.ask(RequestInput{Kind: RequestCommand, Title: "Migrate and seed", Cells: []CellInput{{Command: "make migrate"}, {Command: "make seed"}}})
		if _, err := r.s.RunCell(r.ctx, r.ana, multi.Ref, 1, ""); err != nil {
			t.Fatal(err)
		}
		run.finish(r, 3, RunnerJob{State: "done", ExitCode: &zero, Output: "migrated\n"})
		if got, _ := r.s.GetRequest(r.ctx, r.ana, multi.Ref, 0); got.State != RequestOpen {
			t.Fatalf("multi-cell closed after only cell 1: state=%s", got.State)
		}
		if _, err := r.s.RunCell(r.ctx, r.ana, multi.Ref, 2, ""); err != nil {
			t.Fatal(err)
		}
		run.finish(r, 4, RunnerJob{State: "done", ExitCode: &zero, Output: "seeded\n"})
		if got, _ := r.s.GetRequest(r.ctx, r.ana, multi.Ref, 0); got.State != RequestDone {
			t.Fatalf("multi-cell after both exit 0: state=%s", got.State)
		}

		// Action with a command cell stays open after cell exits 0 (manual step remains).
		act := r.ask(RequestInput{Kind: RequestAction, Title: "Rotate secret then verify", Cells: []CellInput{{Command: "make verify-secret"}}})
		if _, err := r.s.RunCell(r.ctx, r.ana, act.Ref, 1, ""); err != nil {
			t.Fatal(err)
		}
		run.finish(r, 5, RunnerJob{State: "done", ExitCode: &zero, Output: "ok\n"})
		if got, _ := r.s.GetRequest(r.ctx, r.ana, act.Ref, 0); got.State != RequestOpen {
			t.Fatalf("action closed on cell exit 0: state=%s", got.State)
		}

		// Historical open command with pre-existing exit-0 run closes via sweeper without waking.
		hist := r.ask(RequestInput{Kind: RequestCommand, Title: "Historical deploy", Cells: []CellInput{{Command: "make deploy-old"}}})
		var cellID int64
		if err := r.s.db.R.QueryRow(`SELECT id FROM request_cells WHERE request_id = ?`, hist.ID).Scan(&cellID); err != nil {
			t.Fatal(err)
		}
		now := r.s.nowMS()
		if _, err := r.s.db.W.Exec(`INSERT INTO request_cell_runs(cell_id, command, state, exit_code, output, run_by, created_at, finished_at) VALUES (?, 'make deploy-old', 'done', 0, 'ok', ?, ?, ?)`,
			cellID, r.ana.ID(), now, now); err != nil {
			t.Fatal(err)
		}
		r.s.CheckRequestWatches(r.ctx)
		if got, _ := r.s.GetRequest(r.ctx, r.ana, hist.Ref, 0); got.State != RequestDone || got.DeliveredAt == nil {
			t.Fatalf("historical exit-0 command after sweep: state=%s delivered=%v", got.State, got.DeliveredAt)
		}
	})

	t.Run("audit_findings_superseded_cancelled_pr_and_worktree", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		seedAuditFinding(t, be.env, be.p.ID, 310, 1, "open")
		seedAuditFinding(t, be.env, be.p.ID, 310, 2, "open")

		// Audit-finding request stays open until ALL referenced findings are decided, then auto-closes on MarkAuditFindings.
		audReq := be.ask(RequestInput{Kind: RequestAction, Project: be.p.Key, Title: "Reject audit findings 310.1-310.2"})
		reopenReq := be.ask(RequestInput{Kind: RequestAction, Project: be.p.Key, Title: "Reopen audit finding 310.1"})
		if _, err := be.s.MarkAuditFindings(be.ctx, be.admin, MarkFindings{IDs: []string{"310.1"}, State: "rejected", Note: "false positive"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if got := be.request(audReq.ID); got.State != RequestOpen {
			t.Fatalf("audit request closed while 310.2 still open: state=%s", got.State)
		}
		if _, err := be.s.MarkAuditFindings(be.ctx, be.admin, MarkFindings{IDs: []string{"310.2"}, State: "rejected", Note: "false positive"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if got := be.request(audReq.ID); got.State != RequestDismissed || !strings.Contains(got.Note, "310.1, 310.2") {
			t.Fatalf("audit request after both decided: state=%s note=%q", got.State, got.Note)
		}
		if got := be.request(reopenReq.ID); got.State != RequestOpen {
			t.Fatalf("reopen audit request closed unexpectedly: state=%s note=%q", got.State, got.Note)
		}

		// Superseded issue auto-closes immediately on Relate(supersedes) event.
		oldIss := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Old task"})
		repIss := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Replacement task"})
		doneSt := "Done"
		if _, err := be.s.UpdateIssue(be.ctx, be.admin, repIss.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}
		supReq := be.ask(RequestInput{Kind: RequestAction, Issue: oldIss.Key, Title: "Switch config after " + oldIss.Key + " lands"})
		if _, err := be.s.Relate(be.ctx, be.admin, repIss.Key, RelationInput{Kind: "supersedes", Issue: oldIss.Key}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if got := be.request(supReq.ID); got.State != RequestDismissed || !strings.Contains(got.Note, "superseded") {
			t.Fatalf("superseded issue request: state=%s note=%q", got.State, got.Note)
		}

		// Historical request with issue_id=NULL naming a cancelled issue in Title closes on cancel.
		cancelIss := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Abandoned plan"})
		histCancelReq := be.ask(RequestInput{Kind: RequestAction, Project: be.p.Key, Title: "Settle " + cancelIss.Key + "'s Plan stage"})
		// Simulate historical row with issue_id=NULL.
		if _, err := be.s.db.W.Exec(`UPDATE requests SET issue_id = NULL WHERE id = ?`, histCancelReq.ID); err != nil {
			t.Fatal(err)
		}
		var cancelName string
		if err := be.s.db.R.QueryRow(`SELECT name FROM statuses WHERE project_id = ? AND category = 'canceled' LIMIT 1`, be.p.ID).Scan(&cancelName); err != nil {
			t.Fatal(err)
		}
		be.setClock(be.clockNow().Add(time.Second))
		if _, err := be.s.UpdateIssue(be.ctx, be.admin, cancelIss.Key, IssuePatch{Status: &cancelName}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if got := be.request(histCancelReq.ID); got.State != RequestDismissed || !strings.Contains(got.Note, cancelIss.Key) {
			t.Fatalf("historical null-issue_id cancelled request: state=%s note=%q", got.State, got.Note)
		}

		// Pre-ship action closes on Done while post-deploy action stays open.
		shipIss := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Ship me"})
		preShip := be.ask(RequestInput{Kind: RequestAction, Issue: shipIss.Key, Title: "Open the PR for " + shipIss.Key + ": wp ship hung twice"})
		postDeploy := be.ask(RequestInput{Kind: RequestAction, Issue: shipIss.Key, Title: "Rotate prod token after " + shipIss.Key + " deploys"})
		be.setClock(be.clockNow().Add(time.Second))
		if _, err := be.s.UpdateIssue(be.ctx, be.admin, shipIss.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if got := be.request(preShip.ID); got.State != RequestDismissed {
			t.Fatalf("pre-ship action on Done issue: state=%s note=%q", got.State, got.Note)
		}
		if got := be.request(postDeploy.ID); got.State != RequestOpen {
			t.Fatalf("post-deploy action closed unexpectedly: state=%s note=%q", got.State, got.Note)
		}

		// Title-named PR command closes on merge; post-merge rollout action stays open.
		prCmd := be.ask(RequestInput{Kind: RequestCommand, Project: be.p.Key, Title: "Paste the failed CodeQL report for PR 7", Cells: []CellInput{{Command: "curl -sS http://10.2.0.246/7.md"}}})
		postMergeRollout := be.ask(RequestInput{Kind: RequestAction, Project: be.p.Key, Title: "Roll out merged me/app#7 onto legba"})
		be.setClock(be.clockNow().Add(time.Second))
		pMerged := bsPR
		pMerged.State = "merged"
		be.pullHook("closed", pMerged)
		be.s.Wait()
		if got := be.request(prCmd.ID); got.State != RequestDismissed || !strings.Contains(got.Note, "me/app#7") {
			t.Fatalf("title-named PR command after merge: state=%s note=%q", got.State, got.Note)
		}
		if got := be.request(postMergeRollout.ID); got.State != RequestOpen {
			t.Fatalf("post-merge rollout closed unexpectedly: state=%s note=%q", got.State, got.Note)
		}
		_ = pr

		// Ephemeral runner-worktree command with no allowed checkout stays open while
		// session is live and closes once the session ends (WP-504).
		be.runner(be.admin, "jobbox", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/a", "/srv/b"} })
		jobAg := agentActor(be.admin, "anthropic/claude-code")
		res, err := be.s.SessionHook(be.ctx, jobAg, []HookEvent{hook("jobbox", "ephem-1", "SessionStart", func(h *HookEvent) {
			h.Cwd, h.Repo, h.Branch, h.Worktree = jobWorktree, "me/app", "feat-ephem", true
		})})
		if err != nil {
			t.Fatal(err)
		}
		jobActor := *jobAg
		jobActor.Session = res.Session
		wtCmd, _, err := be.s.CreateRequest(be.ctx, &jobActor, RequestInput{
			Kind:  RequestCommand,
			Title: "Run vitest in runner checkout",
			Cells: []CellInput{{Command: "npx vitest run"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		be.s.CheckRequestWatches(be.ctx)
		if got := be.request(wtCmd.ID); got.State != RequestOpen {
			t.Fatalf("live runner worktree command closed before session end: state=%s note=%q", got.State, got.Note)
		}
		if _, err := be.s.SessionHook(be.ctx, jobAg, []HookEvent{hook("jobbox", "ephem-1", "SessionEnd", func(h *HookEvent) {
			h.Cwd = jobWorktree
		})}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if got := be.request(wtCmd.ID); got.State != RequestDismissed || !strings.Contains(got.Note, "deleted runner job worktree") {
			t.Fatalf("ended runner worktree command: state=%s note=%q", got.State, got.Note)
		}
	})
}

// WP-2858: another unrestricted agent on the same user's account may withdraw
// objectively moot non-question requests (command, action, change) with a
// mandatory reason, server-verified mootness proof, event metadata, and audit
// logging — while active non-moot requests, permission, env-vouch, server/babysit
// requests, restricted tokens, and DecideRequest remain strictly forbidden.
func TestGuardrailedCrossAgentMootWithdrawWP2858(t *testing.T) {
	r := newReqEnv(t)
	supervisor := agentActor(r.ana, "google/antigravity")

	// 1. command_succeeded: historical command whose cell ran with exit 0.
	cmdRan := r.ask(RequestInput{Kind: RequestCommand, Title: "Deploy hotfix 163", Cells: []CellInput{{Command: "make deploy-163"}}})
	var cellID int64
	if err := r.s.db.R.QueryRow(`SELECT id FROM request_cells WHERE request_id = ?`, cmdRan.ID).Scan(&cellID); err != nil {
		t.Fatal(err)
	}
	now := r.s.nowMS()
	if _, err := r.s.db.W.Exec(`INSERT INTO request_cell_runs(cell_id, command, state, exit_code, output, run_by, created_at, finished_at) VALUES (?, 'make deploy-163', 'done', 0, 'healthy', ?, ?, ?)`,
		cellID, r.ana.ID(), now, now); err != nil {
		t.Fatal(err)
	}

	// Empty reason must be rejected as invalid.
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, cmdRan.Ref, "  "); !IsInvalid(err) {
		t.Fatalf("moot withdraw without reason: err=%v, want invalid", err)
	}
	// DecideRequest(done/dismiss) remains forbidden even for objectively moot requests.
	for _, op := range []string{"done", "dismiss"} {
		if _, err := r.s.DecideRequest(r.ctx, supervisor, cmdRan.Ref, RequestDecision{Decision: op, Note: "ran exit 0"}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("supervisor DecideRequest(%s) on moot command: err=%v, want ErrForbidden", op, err)
		}
	}
	// Restricted token, runner job token, MCP, read-only, and other user's admin stay forbidden.
	restricted := agentActor(r.ana, "google/antigravity")
	restricted.Permissions = PermissionSet{PermRequestsRead: true, PermRequestsCreate: true}
	if _, err := r.s.WithdrawRequest(r.ctx, restricted, cmdRan.Ref, "ran exit 0"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("restricted token withdrew moot command: %v", err)
	}
	mcpActor := agentActor(r.ana, "google/antigravity")
	mcpActor.MCP = true
	if _, err := r.s.WithdrawRequest(r.ctx, mcpActor, cmdRan.Ref, "ran exit 0"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("MCP withdrew moot command: %v", err)
	}
	otherAdmin := agentActor(r.admin, "google/antigravity")
	if _, err := r.s.WithdrawRequest(r.ctx, otherAdmin, cmdRan.Ref, "ran exit 0"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("other user's admin agent withdrew moot command: %v", err)
	}

	sub := r.s.Hub.Subscribe(r.ana.User.ID)
	defer r.s.Hub.Unsubscribe(sub)
	got, err := r.s.WithdrawRequest(r.ctx, supervisor, cmdRan.Ref, "Already deployed and healthy per run log")
	if err != nil {
		t.Fatalf("supervisor withdraw exit-0 command: %v", err)
	}
	if got.State != RequestWithdrawn || got.Result.MootPredicate != MootCommandSucceeded || got.Result.MootProof == "" || got.Note != "Already deployed and healthy per run log" {
		t.Fatalf("withdrawn moot command: state=%s result=%+v note=%q", got.State, got.Result, got.Note)
	}
	var sawMeta bool
	for {
		select {
		case ev := <-sub.C:
			if ev.Kind == EvRequestUpdated && ev.Data["withdrawn_by"] == "google/antigravity" && ev.Data["moot_predicate"] == MootCommandSucceeded {
				sawMeta = true
			}
		default:
			goto doneSub
		}
	}
doneSub:
	if !sawMeta {
		t.Fatalf("EvRequestUpdated missing withdrawn_by/moot_predicate")
	}
	var auditDetail string
	if err := r.s.db.R.QueryRow(`SELECT detail FROM audit_log WHERE action = 'request.withdraw' AND target_id = ? ORDER BY id DESC LIMIT 1`, cmdRan.ID).Scan(&auditDetail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(auditDetail, MootCommandSucceeded) || !strings.Contains(auditDetail, "Already deployed") {
		t.Fatalf("audit detail missing proof/reason: %q", auditDetail)
	}

	// 2. audit_findings_decided.
	seedAuditFinding(t, r.env, r.p.ID, 412, 1, "open")
	audAct := r.ask(RequestInput{Kind: RequestAction, Title: "Reject audit finding 412.1"})
	// While finding is still open, cross-agent withdraw MUST be forbidden.
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, audAct.Ref, "claiming moot prematurely"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("withdraw open-finding action: err=%v, want ErrForbidden", err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'rejected', decided_at = ? WHERE audit_id = 412 AND ordinal = 1`, now); err != nil {
		t.Fatal(err)
	}
	gotAud, err := r.s.WithdrawRequest(r.ctx, supervisor, audAct.Ref, "Finding 412.1 already rejected")
	if err != nil || gotAud.Result.MootPredicate != MootAuditFindingsDecided {
		t.Fatalf("withdraw decided-finding action: err=%v result=%+v", err, gotAud)
	}

	// 3. exact_duplicate: withdrawing duplicate leaves the sole remaining copy protected!
	dup1 := r.ask(RequestInput{Kind: RequestAction, Title: "Rotate production TLS cert"})
	dup2, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{Kind: RequestAction, Title: "Rotate production TLS cert", Force: true})
	if err != nil {
		t.Fatal(err)
	}
	gotDup, err := r.s.WithdrawRequest(r.ctx, supervisor, dup2.Ref, "Duplicate of "+dup1.Ref)
	if err != nil || gotDup.Result.MootPredicate != MootExactDuplicate {
		t.Fatalf("withdraw duplicate action: err=%v result=%+v", err, gotDup)
	}
	// Now dup1 is the ONLY open copy — attempting to withdraw dup1 MUST be forbidden!
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, dup1.Ref, "Trying to silence the remaining copy"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("withdrew last remaining copy: err=%v, want ErrForbidden", err)
	}

	// 4. pr_closed_or_merged on ended session (WP:R-606 style action + RequestChange).
	prAct := r.ask(RequestInput{Kind: RequestAction, Title: "Fix runner CodeQL image for branch"})
	prChg := r.ask(RequestInput{
		Kind:  RequestChange,
		Title: "Patch workflow for branch",
		Files: []RequestFileInput{{Path: "AGENTS.md", BaseSHA: udiff.GitBlobSHA("x\n"), Base: "x\n", Content: "y\n"}},
	})
	var forgeID int64
	if err := r.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, sync_issues, created_at, hook_state) VALUES (?, ?, 'me/app', 0, ?, '')`, r.p.ID, forgeID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET repo = 'me/app', branch = 'feat-615' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at, merged_at)
		VALUES (?, 'me/app', 615, 'PR 615', 'dev', 'https://git.example.com/me/app/pulls/615', 'main', 'feat-615', 'abc', 'merged', ?, ?, ?)`,
		forgeID, now, now, now+1000); err != nil {
		t.Fatal(err)
	}
	// While asking session is still live, generic action on merged branch PR stays forbidden.
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, prAct.Ref, "PR merged"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("withdraw live-session action: err=%v, want ErrForbidden", err)
	}
	// Simulate a historical already-ended asking session (before the periodic
	// sweeper runs) -> now WP:R-606 style pre-ship action and RequestChange are
	// withdrawable via objective mootness!
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET ended_at = ? WHERE id = ?`, now+1500, r.session); err != nil {
		t.Fatal(err)
	}
	gotPR, err := r.s.WithdrawRequest(r.ctx, supervisor, prAct.Ref, "PR me/app#615 already merged")
	if err != nil || gotPR.Result.MootPredicate != MootPRClosedOrMerged {
		t.Fatalf("withdraw merged-PR action: err=%v result=%+v", err, gotPR)
	}
	gotChg, err := r.s.WithdrawRequest(r.ctx, supervisor, prChg.Ref, "PR me/app#615 already merged")
	if err != nil || gotChg.Result.MootPredicate != MootPRClosedOrMerged {
		t.Fatalf("withdraw merged-PR change: err=%v result=%+v", err, gotChg)
	}

	// 5. issue_closed (Won't Do): objective mootness works across ALL request kinds
	// (including env-vouch and waypoint/-filed requests — request kind does not
	// gate withdrawal per WP-2858 #7947), while LIVE active env-vouch and
	// waypoint/ requests remain forbidden for an unknown-model agent.
	liveIss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Live task"})
	liveAg := agentActor(r.ana, "anthropic/claude-code")
	liveRes, err := r.s.SessionHook(r.ctx, liveAg, []HookEvent{hook("box", "cli-live-env", "SessionStart", nil)})
	if err != nil {
		t.Fatal(err)
	}
	liveActor := *liveAg
	liveActor.Session = liveRes.Session
	liveEnvVouch, _, err := r.s.CreateRequest(r.ctx, &liveActor, RequestInput{
		Kind:    RequestQuestion,
		Issue:   liveIss.Key,
		Title:   "Allow reads on live prod",
		envRead: &EnvReadAsk{Environment: "production", URL: "https://live.example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	liveWPSys, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, RequestInput{
		Kind:      RequestAction,
		Issue:     liveIss.Key,
		Project:   r.p.Key,
		Title:     "Live server hold action",
		ToolUseID: "auto:babysit-held:77:1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, liveEnvVouch.Ref, "trying without competence or mootness"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unknown-model agent withdrew live env-vouch: err=%v, want ErrForbidden", err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, liveWPSys.Ref, "trying without competence or mootness"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unknown-model agent withdrew live waypoint/ action: err=%v, want ErrForbidden", err)
	}

	cancelIss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Cancelled task"})
	cancelAct := r.ask(RequestInput{Kind: RequestAction, Issue: cancelIss.Key, Title: "Manual setup for cancelled task"})
	cancelEnvVouch, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:    RequestQuestion,
		Issue:   cancelIss.Key,
		Title:   "Allow reads on cancelled staging",
		envRead: &EnvReadAsk{Environment: "staging", URL: "https://staging.example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE issues SET status_id = (SELECT id FROM statuses WHERE project_id = ? AND category = 'canceled' LIMIT 1), resolved_at = ? WHERE id = ?`,
		r.p.ID, now+2000, cancelIss.ID); err != nil {
		t.Fatal(err)
	}
	gotCancel, err := r.s.WithdrawRequest(r.ctx, supervisor, cancelAct.Ref, "Issue moved to Won't Do")
	if err != nil || gotCancel.Result.MootPredicate != MootIssueClosed {
		t.Fatalf("withdraw cancelled-issue action: err=%v result=%+v", err, gotCancel)
	}
	gotCancelEnv, err := r.s.WithdrawRequest(r.ctx, supervisor, cancelEnvVouch.Ref, "Issue moved to Won't Do")
	if err != nil || gotCancelEnv.Result.MootPredicate != MootIssueClosed {
		t.Fatalf("withdraw objectively moot env-vouch on cancelled issue: err=%v result=%+v", err, gotCancelEnv)
	}

	// Person-filed request (Agent == "") is NEVER withdrawable by another agent, even if cancelled.
	personReq, _, err := r.s.CreateRequest(r.ctx, r.ana, RequestInput{Kind: RequestAction, Project: r.p.Key, Issue: cancelIss.Key, Title: "Personal note to self", Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, personReq.Ref, "cancelled"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("agent withdrew person-filed request: err=%v, want ErrForbidden", err)
	}

	// 6. issue_superseded: action on an issue superseded by a Done issue.
	oldIss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Old approach"})
	repIss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Replacement approach"})
	supAct, _, err := r.s.CreateRequest(r.ctx, &liveActor, RequestInput{Kind: RequestAction, Project: r.p.Key, Issue: oldIss.Key, Title: "Flip config after old approach"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE issues SET status_id = (SELECT id FROM statuses WHERE project_id = ? AND category = 'done' LIMIT 1), resolved_at = ? WHERE id = ?`,
		r.p.ID, now+3000, repIss.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`INSERT INTO issue_relations(source_id, target_id, kind, created_at) VALUES (?, ?, 'supersedes', ?)`, repIss.ID, oldIss.ID, now); err != nil {
		t.Fatal(err)
	}
	gotSup, err := r.s.WithdrawRequest(r.ctx, supervisor, supAct.Ref, "Superseded by "+repIss.Key)
	if err != nil || gotSup.Result.MootPredicate != MootIssueSuperseded {
		t.Fatalf("withdraw superseded-issue action: err=%v result=%+v", err, gotSup)
	}

	// 7. ephemeral_worktree_gone: command from ended runner job worktree with no runnable checkout.
	r.env.runner(r.ana, "jobbox2", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/a", "/srv/b"} })
	jobAg := agentActor(r.ana, "anthropic/claude-code")
	jRes, err := r.s.SessionHook(r.ctx, jobAg, []HookEvent{hook("jobbox2", "ephem-w", "SessionStart", func(h *HookEvent) {
		h.Cwd, h.Repo, h.Branch, h.Worktree = jobWorktree, "acme/app", "feat-ephem-w", true
	})})
	if err != nil {
		t.Fatal(err)
	}
	jActor := *jobAg
	jActor.Session = jRes.Session
	ephemCmd, _, err := r.s.CreateRequest(r.ctx, &jActor, RequestInput{
		Kind:  RequestCommand,
		Title: "Run build in runner worktree",
		Cells: []CellInput{{Command: "make build"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, ephemCmd.Ref, "still live"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("withdrew live runner worktree command: err=%v, want ErrForbidden", err)
	}
	if _, err := r.s.SessionHook(r.ctx, jobAg, []HookEvent{hook("jobbox2", "ephem-w", "SessionEnd", func(h *HookEvent) {
		h.Cwd = jobWorktree
	})}); err != nil {
		t.Fatal(err)
	}
	gotEphem, err := r.s.WithdrawRequest(r.ctx, supervisor, ephemCmd.Ref, "Runner job worktree deleted after job ended")
	if err != nil || gotEphem.Result.MootPredicate != MootEphemeralWorktreeGone {
		t.Fatalf("withdraw ended runner worktree command: err=%v result=%+v", err, gotEphem)
	}
}

// WP-2858 (Jess #7947): request kind and original-agent identity do NOT block
// withdrawal; a competent agent (model strength + reasoning level >= filer;
// flagship+ for waypoint/ or unrecorded filers) with a solid prose reason
// assessed as safe by an independent cross-family assessor may withdraw ANY
// agent-filed request kind (command, action, change, permission, env-vouch,
// waypoint/), while weaker models, lower reasoning effort, same-agent weaker
// sessions, weak/unsafe reasons, and person-filed requests fail closed.
func TestCompetentAgentWithdrawWithAssessorWP2858(t *testing.T) {
	r := newReqEnv(t)

	var assessorAnswer atomic.Value
	var assessorModel atomic.Value
	assessorModel.Store("gemini-4-neon")
	assessorAnswer.Store(`{"approve_withdrawal":true,"reason_solid":true,"safe_to_withdraw":true,"assessment":"Concrete superseding migration verified; withdrawing prevents inbox noise."}`)

	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		ans := assessorAnswer.Load().(string)
		mod := assessorModel.Load().(string)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-withdraw-test",
			"model": mod,
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": ans},
			}},
		})
	}))
	t.Cleanup(gw.Close)
	r.s.LLM = gatewayClient()
	if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}
	pid := r.s.gatewayID(r.ctx)
	if err := r.s.SetAITask(r.ctx, r.admin, "review", pid, "review", nil); err != nil {
		t.Fatalf("SetAITask review: %v", err)
	}

	makeSession := func(cliID, agentName, model, effort string) *Actor {
		t.Helper()
		ag := agentActor(r.ana, agentName)
		res, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", cliID, "SessionStart", func(h *HookEvent) {
			h.Model = model
		})})
		if err != nil {
			t.Fatal(err)
		}
		if effort != "" {
			if _, err := r.s.db.W.Exec(`INSERT INTO session_observed(session_id, kind, value, source, at) VALUES (?, 'effort', ?, 'transcript', ?)`, res.Session, effort, r.s.nowMS()); err != nil {
				t.Fatal(err)
			}
		}
		a := *ag
		a.Session = res.Session
		return &a
	}

	sonnetLow := makeSession("sess-sonnet-low", "anthropic/claude-code", "claude-sonnet-5-5", "low")
	sonnetHigh := makeSession("sess-sonnet-high", "anthropic/claude-code", "claude-sonnet-5-5", "high")
	opusHigh := makeSession("sess-opus-high", "anthropic/claude-code", "claude-opus-5-5", "high")
	haikuHigh := makeSession("sess-haiku-high", "anthropic/claude-code", "claude-haiku-5-5", "high")

	// 1. Jess's exact scenario: Sonnet (low) files LIVE requests of EVERY kind
	// (command, action, change, permission, env-vouch) — Opus (high) withdraws
	// ALL of them with a solid assessed reason!
	liveCmd, _, err := r.s.CreateRequest(r.ctx, sonnetLow, RequestInput{
		Kind:  RequestCommand,
		Title: "Run obsolete migration script",
		Cells: []CellInput{{Command: "make migrate-old"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	liveChg, _, err := r.s.CreateRequest(r.ctx, sonnetLow, RequestInput{
		Kind:  RequestChange,
		Title: "Patch AGENTS.md with stale note",
		Files: []RequestFileInput{{Path: "AGENTS.md", BaseSHA: udiff.GitBlobSHA("a\n"), Base: "a\n", Content: "b\n"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	livePerm, _, err := r.s.CreateRequest(r.ctx, sonnetLow, RequestInput{
		Kind:      RequestPermission,
		Title:     "Allow Bash: rm -rf /tmp/old",
		Tool:      "Bash",
		ToolInput: json.RawMessage(`{"command":"rm -rf /tmp/old"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	liveEnv, _, err := r.s.CreateRequest(r.ctx, sonnetLow, RequestInput{
		Kind:    RequestQuestion,
		Title:   "Allow reads on staging-old",
		envRead: &EnvReadAsk{Environment: "staging-old", URL: "https://old.example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		ref  string
	}{
		{"command", liveCmd.Ref},
		{"change", liveChg.Ref},
		{"permission", livePerm.Ref},
		{"env-vouch", liveEnv.Ref},
	} {
		got, err := r.s.WithdrawRequest(r.ctx, opusHigh, tc.ref, "Superseded by PR #895 which removes the legacy path entirely; human action would break the new schema.")
		if err != nil {
			t.Fatalf("opus-high failed to withdraw sonnet-low %s (%s): %v", tc.name, tc.ref, err)
		}
		if got.State != RequestWithdrawn || !strings.HasPrefix(got.Result.WithdrawerStrength, "at_least:") || got.Result.WithdrawalAssessor != "gemini-4-neon" || got.Result.WithdrawalAssessment == "" {
			t.Fatalf("withdrawn %s provenance incomplete: state=%s result=%+v", tc.name, got.State, got.Result)
		}
	}

	// 2. Server-filed (waypoint/babysit) request: Sonnet-high is refused (requires flagship+),
	// while Opus-high succeeds with a solid assessed reason!
	wpHeld, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Title:     "Approve held protected edit?",
		Questions: choiceQ(),
		ToolUseID: "auto:babysit-held:555:1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, sonnetHigh, wpHeld.Ref, "Concrete reason for babysit hold"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("sonnet-high withdrew waypoint/ request: err=%v, want ErrForbidden", err)
	}
	gotWP, err := r.s.WithdrawRequest(r.ctx, opusHigh, wpHeld.Ref, "The held CI edit was superseded by the updated workflow in main and is no longer applicable.")
	if err != nil || gotWP.State != RequestWithdrawn || gotWP.Result.WithdrawalAssessor != "gemini-4-neon" {
		t.Fatalf("opus-high withdraw waypoint/ request: err=%v got=%+v", err, gotWP)
	}

	// 3. Competence blocks: Haiku blocked; Sonnet-low blocked against Sonnet-high
	// (even with the SAME agent name "anthropic/claude-code" in a different session!);
	// Sonnet-high blocked against Opus-high!
	reqBySonnetHigh, _, err := r.s.CreateRequest(r.ctx, sonnetHigh, RequestInput{Kind: RequestAction, Title: "Configure prod webhook"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, haikuHigh, reqBySonnetHigh.Ref, "Solid reason"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("haiku withdrew sonnet-high request: err=%v, want ErrForbidden", err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, sonnetLow, reqBySonnetHigh.Ref, "Solid reason"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("sonnet-low (same agent name, different session) withdrew sonnet-high request: err=%v, want ErrForbidden", err)
	}
	reqByOpusHigh, _, err := r.s.CreateRequest(r.ctx, opusHigh, RequestInput{Kind: RequestAction, Title: "Rotate master KMS key"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, sonnetHigh, reqByOpusHigh.Ref, "Solid reason"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("sonnet-high withdrew opus-high request: err=%v, want ErrForbidden", err)
	}

	// 4. Assessor fail-closed gates: weak reason, unsafe withdrawal, or same-family
	// assessor ALL block even Opus-high!
	assessorAnswer.Store(`{"approve_withdrawal":true,"reason_solid":false,"safe_to_withdraw":true,"assessment":"Reason is too vague."}`)
	if _, err := r.s.WithdrawRequest(r.ctx, opusHigh, reqBySonnetHigh.Ref, "not needed"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("weak reason passed assessor: err=%v, want ErrForbidden", err)
	}
	assessorAnswer.Store(`{"approve_withdrawal":true,"reason_solid":true,"safe_to_withdraw":false,"assessment":"Active production webhook still needed."}`)
	if _, err := r.s.WithdrawRequest(r.ctx, opusHigh, reqBySonnetHigh.Ref, "Attempting to drop active prod ask"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unsafe withdrawal passed assessor: err=%v, want ErrForbidden", err)
	}
	assessorAnswer.Store(`{"approve_withdrawal":true,"reason_solid":true,"safe_to_withdraw":true,"assessment":"Looks fine"}`)
	assessorModel.Store("claude-opus-5-6") // same family as claude-opus-5-5 -> must fail closed!
	if _, err := r.s.WithdrawRequest(r.ctx, opusHigh, reqBySonnetHigh.Ref, "Solid reason"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("same-family assessor approved withdrawal: err=%v, want ErrForbidden", err)
	}
	// Verify reqBySonnetHigh remained open throughout all rejected attempts!
	if cur, err := r.s.GetRequest(r.ctx, r.ana, reqBySonnetHigh.Ref, 0); err != nil || cur.State != RequestOpen {
		t.Fatalf("rejected withdrawals mutated request: state=%v err=%v", cur, err)
	}

	// 5. Person-filed request stays person-only even for Opus-high + approving cross-family assessor!
	assessorModel.Store("gemini-4-neon")
	personAsk, _, err := r.s.CreateRequest(r.ctx, r.ana, RequestInput{Kind: RequestAction, Project: r.p.Key, Title: "Personal prod checklist"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, opusHigh, personAsk.Ref, "Trying to withdraw human reminder"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("opus-high withdrew person-filed request: err=%v, want ErrForbidden", err)
	}

	// 6. Agent session with empty AgentName (WAYPOINT_AGENT=none inside an agent
	// session) must NOT short-circuit isSameRequestAsker on person-filed or
	// another session's requests.
	blankAgentSess := *r.ana
	blankAgentSess.Session = sonnetLow.Session
	if _, err := r.s.WithdrawRequest(r.ctx, &blankAgentSess, personAsk.Ref, "bypass"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("sessioned empty-agent actor withdrew person-filed request: err=%v, want ErrForbidden", err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, &blankAgentSess, reqBySonnetHigh.Ref, "bypass"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("sessioned empty-agent actor withdrew another session's request: err=%v, want ErrForbidden", err)
	}

	// 7. Same-tier withdrawer with unrecorded effort cannot override a same-tier
	// high-effort filer.
	sonnetNoEffort := makeSession("sess-sonnet-noeff", "anthropic/claude-code", "claude-sonnet-5-5", "")
	if _, err := r.s.WithdrawRequest(r.ctx, sonnetNoEffort, reqBySonnetHigh.Ref, "Concrete reason"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unrecorded-effort sonnet withdrew high-effort sonnet request: err=%v, want ErrForbidden", err)
	}

	// 8. In-process waypoint/babysit (TokenID == 0) CAN withdraw its own parked
	// question, while an external token-backed actor cannot, and minting an API
	// token with a reserved waypoint/ or automation/ agent prefix is rejected.
	wpPark, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Title:     "Parked babysit question?",
		Questions: choiceQ(),
		ToolUseID: "auto:babysit-park:999:1",
	})
	if err != nil {
		t.Fatal(err)
	}
	spoofTok := &Actor{User: r.ana.User, TokenID: 42, Agent: "waypoint/babysit"}
	if _, err := r.s.WithdrawRequest(r.ctx, spoofTok, wpPark.Ref, "spoofed token"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("token-backed waypoint/ actor withdrew babysit park: err=%v, want ErrForbidden", err)
	}
	if gotPark, err := r.s.WithdrawRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, wpPark.Ref, "Settled without an answer"); err != nil || gotPark.State != RequestWithdrawn {
		t.Fatalf("in-process waypoint/babysit failed to withdraw its own park request: err=%v got=%+v", err, gotPark)
	}
	for _, bad := range []string{"waypoint/babysit", "Waypoint/Evil", "automation/bot"} {
		if _, _, err := r.s.CreateToken(r.ctx, r.ana, TokenSpec{Name: "bad-" + bad, Agent: bad}); !IsInvalid(err) {
			t.Fatalf("CreateToken(%q): err=%v, want invalid", bad, err)
		}
	}
}

// TestAdversarialReviewRegressionsWP2856AndWP2858 covers the edge cases raised
// during the pre-PR adversarial reviews of WP-2856 and WP-2858.
func TestAdversarialReviewRegressionsWP2856AndWP2858(t *testing.T) {
	r := newReqEnv(t)
	supervisor := agentActor(r.ana, "google/antigravity")

	makeSessActor := func(cliID, machine, repo, cwd string) *Actor {
		t.Helper()
		ag := agentActor(r.ana, "anthropic/claude-code")
		res, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook(machine, cliID, "SessionStart", func(h *HookEvent) {
			h.Repo, h.Cwd = repo, cwd
		})})
		if err != nil {
			t.Fatal(err)
		}
		a := *ag
		a.Session = res.Session
		return &a
	}

	// 1. RequestChange coalescing & exact_duplicate respect repo and machine.
	sessRepoA := makeSessActor("chg-repo-a", "hostA", "acme/app", "/srv/app")
	sessRepoB := makeSessActor("chg-repo-b", "hostA", "acme/other", "/srv/other")
	sessHostB := makeSessActor("chg-host-b", "hostB", "acme/app", "/srv/app")
	fileIn := []RequestFileInput{{Path: "AGENTS.md", BaseSHA: udiff.GitBlobSHA("a\n"), Base: "a\n", Content: "b\n"}}
	chA, newA, err := r.s.CreateRequest(r.ctx, sessRepoA, RequestInput{Kind: RequestChange, Project: r.p.Key, Title: "Update AGENTS.md", Message: "Sync", Files: fileIn})
	if err != nil || !newA {
		t.Fatalf("chA: new=%v err=%v", newA, err)
	}
	chB, newB, err := r.s.CreateRequest(r.ctx, sessRepoB, RequestInput{Kind: RequestChange, Project: r.p.Key, Title: "Update AGENTS.md", Message: "Sync", Files: fileIn})
	if err != nil || !newB || chB.ID == chA.ID {
		t.Fatalf("change on different repo coalesced: id=%d new=%v err=%v", chB.ID, newB, err)
	}
	chHostB, newHB, err := r.s.CreateRequest(r.ctx, sessHostB, RequestInput{Kind: RequestChange, Project: r.p.Key, Title: "Update AGENTS.md", Message: "Sync", Files: fileIn})
	if err != nil || !newHB || chHostB.ID == chA.ID {
		t.Fatalf("change on different machine coalesced: id=%d new=%v err=%v", chHostB.ID, newHB, err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, chB.Ref, "claiming exact duplicate across repos"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("cross-repo change withdrawn as exact_duplicate: err=%v, want ErrForbidden", err)
	}

	// 2. RequestCommand coalescing respects effective session cwd when cell Dir is empty.
	sessWeb := makeSessActor("cmd-web", "hostA", "acme/app", "/srv/app/web")
	sessAPI := makeSessActor("cmd-api", "hostA", "acme/app", "/srv/app/api")
	cmdWeb, newWeb, err := r.s.CreateRequest(r.ctx, sessWeb, RequestInput{Kind: RequestCommand, Project: r.p.Key, Title: "Run: make test", Cells: []CellInput{{Command: "make test"}}})
	if err != nil || !newWeb {
		t.Fatalf("cmdWeb: new=%v err=%v", newWeb, err)
	}
	cmdAPI, newAPI, err := r.s.CreateRequest(r.ctx, sessAPI, RequestInput{Kind: RequestCommand, Project: r.p.Key, Title: "Run: make test", Cells: []CellInput{{Command: "make test"}}})
	if err != nil || !newAPI || cmdAPI.ID == cmdWeb.ID {
		t.Fatalf("command in different session cwd coalesced: id=%d new=%v err=%v", cmdAPI.ID, newAPI, err)
	}

	// 3. Audit-finding action coalescing preserves differing bodies, cells, and issue scope.
	seedAuditFinding(t, r.env, r.p.ID, 510, 1, "open")
	a1, newA1, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{Kind: RequestAction, Project: r.p.Key, Title: "Fix audit finding 510.1", Body: "Approach A"})
	if err != nil || !newA1 {
		t.Fatalf("a1: new=%v err=%v", newA1, err)
	}
	a2, newA2, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{Kind: RequestAction, Project: r.p.Key, Title: "Fix audit finding 510.1", Body: "Approach B"})
	if err != nil || !newA2 || a2.ID == a1.ID {
		t.Fatalf("audit action with different body coalesced: id=%d new=%v err=%v", a2.ID, newA2, err)
	}
	a3, newA3, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{Kind: RequestAction, Project: r.p.Key, Title: "Fix audit finding 510.1", Body: "Approach A", Cells: []CellInput{{Command: "make backfill"}}})
	if err != nil || !newA3 || a3.ID == a1.ID {
		t.Fatalf("audit action with different cells coalesced: id=%d new=%v err=%v", a3.ID, newA3, err)
	}

	// 4. Compound audit commands and post-hoc audit titles are NOT rejected,
	// NOT auto-closed when the finding settles, and NOT objective-moot withdrawable.
	seedAuditFinding(t, r.env, r.p.ID, 511, 1, "open")
	compoundCmd := r.ask(RequestInput{
		Kind:  RequestCommand,
		Title: "Mark audit finding 511.1 rejected and restart api",
		Cells: []CellInput{{Command: "wp audit mark 511.1 rejected && sudo systemctl restart api"}},
	})
	postHocAct := r.ask(RequestInput{
		Kind:  RequestAction,
		Title: "Fix deploy script after audit finding 511.1 was rejected",
	})
	now := r.s.nowMS()
	if _, err := r.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'rejected', decided_at = ? WHERE audit_id = 511 AND ordinal = 1`, now+1000); err != nil {
		t.Fatal(err)
	}
	r.s.CheckRequestWatches(r.ctx)
	for _, ref := range []string{compoundCmd.Ref, postHocAct.Ref} {
		got, err := r.s.GetRequest(r.ctx, r.ana, ref, 0)
		if err != nil || got.State != RequestOpen {
			t.Fatalf("compound/post-hoc audit request %s closed unexpectedly: state=%v err=%v", ref, got, err)
		}
	}
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, compoundCmd.Ref, "511.1 settled"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("compound audit command withdrawn as moot: err=%v, want ErrForbidden", err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, postHocAct.Ref, "511.1 settled"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("post-hoc audit action withdrawn as moot: err=%v, want ErrForbidden", err)
	}
	// Filing a post-hoc action referencing an already-settled finding is allowed.
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Fix rollback script after audit finding 511.1 was rejected",
	}); err != nil {
		t.Fatalf("post-hoc action referencing settled finding rejected at filing: %v", err)
	}

	// 5. Forced (--new) request filed AFTER supersession stays open across sweeps
	// and is not objectively moot-withdrawable.
	oldIss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Old superseded task"})
	repIss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Replacement done task"})
	doneSt := "Done"
	if _, err := r.s.UpdateIssue(r.ctx, r.admin, repIss.Key, IssuePatch{Status: &doneSt}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.Relate(r.ctx, r.admin, repIss.Key, RelationInput{Kind: "supersedes", Issue: oldIss.Key}); err != nil {
		t.Fatal(err)
	}
	r.setClock(r.clockNow().Add(2 * time.Second))
	forcedAfterSup, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Issue: oldIss.Key,
		Title: "Verify cleanup note for " + oldIss.Key,
		Force: true,
	})
	if err != nil {
		t.Fatalf("forced post-supersession ask: %v", err)
	}
	r.s.CheckRequestWatches(r.ctx)
	if got, err := r.s.GetRequest(r.ctx, r.ana, forcedAfterSup.Ref, 0); err != nil || got.State != RequestOpen {
		t.Fatalf("forced post-supersession request closed by sweep: state=%v err=%v", got, err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, forcedAfterSup.Ref, "superseded earlier"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("forced post-supersession request withdrawn as moot: err=%v, want ErrForbidden", err)
	}

	// 6. Premature prerequisite request ("once KEY is released" while KEY is To Do)
	// is rejected at filing time, and allowed once In Progress or with Force.
	prereqIss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Unstarted prerequisite"})
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Start run_meter experiment once " + prereqIss.Key + " is released",
	}); !IsInvalid(err) || !strings.Contains(err.Error(), prereqIss.Key) {
		t.Fatalf("premature prerequisite request: err=%v, want invalid naming %s", err, prereqIss.Key)
	}
	inProg := "In Progress"
	if _, err := r.s.UpdateIssue(r.ctx, r.admin, prereqIss.Key, IssuePatch{Status: &inProg}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Start run_meter experiment once " + prereqIss.Key + " is released",
	}); err != nil {
		t.Fatalf("in-progress prerequisite request rejected: %v", err)
	}

	// 7. Pre-merge external ops actions (e.g. DNS update naming PR #646) stay open
	// on PR merge, and ended-session post-deploy actions on Done issues stay
	// protected from unranked objective-moot withdrawal.
	var forgeID int64
	if err := r.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	opsPR := r.ask(RequestInput{Kind: RequestAction, Title: "Update DNS records for me/app#646"})
	postDeployIss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "TLS service rollout"})
	sessEnd := makeSessActor("ended-ops", "hostA", "me/app", "/srv/app")
	postDeployAct, _, err := r.s.CreateRequest(r.ctx, sessEnd, RequestInput{
		Kind:  RequestAction,
		Issue: postDeployIss.Key,
		Title: "Rotate production TLS key",
	})
	if err != nil {
		t.Fatal(err)
	}
	r.setClock(r.clockNow().Add(2 * time.Second))
	if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at, merged_at)
		VALUES (?, 'me/app', 646, 'PR 646', 'dev', 'https://git.example.com/me/app/pulls/646', 'main', 'feat-646', 'abc', 'merged', ?, ?, ?)`,
		forgeID, r.s.nowMS(), r.s.nowMS(), r.s.nowMS()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.UpdateIssue(r.ctx, r.admin, postDeployIss.Key, IssuePatch{Status: &doneSt}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("hostA", "ended-ops", "SessionEnd", nil)}); err != nil {
		t.Fatal(err)
	}
	r.s.Wait()
	r.s.CheckRequestWatches(r.ctx)
	if got, err := r.s.GetRequest(r.ctx, r.ana, opsPR.Ref, 0); err != nil || got.State != RequestOpen {
		t.Fatalf("external ops action naming merged PR closed unexpectedly: state=%v err=%v", got, err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, opsPR.Ref, "PR 646 merged"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("external ops action naming merged PR withdrawn as moot: err=%v, want ErrForbidden", err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, postDeployAct.Ref, "issue done and session ended"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ended-session post-deploy action withdrawn as objective moot: err=%v, want ErrForbidden", err)
	}

	// 8. Ephemeral runner worktree with NO registered runner (ErrNoRunner) closes
	// automatically on SessionEnd (via EvSessionEnded nudge, without manual sweep).
	ephemDir := "/home/u/.cache/waypoint/runner/work/job999-12345"
	noRunnerSess := makeSessActor("ephem-norunner", "gone-runner-host", "me/app", ephemDir)
	ephemCmd, _, err := r.s.CreateRequest(r.ctx, noRunnerSess, RequestInput{
		Kind:  RequestCommand,
		Title: "Run build in job worktree",
		Cells: []CellInput{{Command: "make build"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("gone-runner-host", "ephem-norunner", "SessionEnd", func(h *HookEvent) {
		h.Cwd = ephemDir
	})}); err != nil {
		t.Fatal(err)
	}
	r.s.Wait()
	if got, err := r.s.GetRequest(r.ctx, r.ana, ephemCmd.Ref, 0); err != nil || got.State != RequestDismissed {
		t.Fatalf("ephemeral runner worktree command without runner did not auto-close on SessionEnd: state=%v err=%v", got, err)
	}
}

// TestAudit6379RegressionsWP2856AndWP2858 adds behavioral regression tests for
// every finding in audit #6379 (6379.1 through 6379.11).
func TestAudit6379RegressionsWP2856AndWP2858(t *testing.T) {
	t.Run("6379.1_agent_shell_WAYPOINT_AGENT_none_cannot_bypass_withdrawal_gates", func(t *testing.T) {
		r := newReqEnv(t)
		opusAg := agentActor(r.ana, "anthropic/claude-code")
		res, err := r.s.SessionHook(r.ctx, opusAg, []HookEvent{hook("box", "opus-6379-1", "SessionStart", func(h *HookEvent) {
			h.Model = "claude-opus-5-5"
		})})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`INSERT INTO session_observed(session_id, kind, value, source, at) VALUES (?, 'effort', 'high', 'transcript', ?)`, res.Session, r.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		opusSess := *opusAg
		opusSess.Session = res.Session

		cmdReq, _, err := r.s.CreateRequest(r.ctx, &opusSess, RequestInput{
			Kind:  RequestCommand,
			Title: "Run production migration",
			Cells: []CellInput{{Command: "make migrate-prod"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		chgReq, _, err := r.s.CreateRequest(r.ctx, &opusSess, RequestInput{
			Kind:  RequestChange,
			Title: "Update security policy",
			Files: []RequestFileInput{{Path: "POLICY.md", BaseSHA: udiff.GitBlobSHA("a\n"), Base: "a\n", Content: "b\n"}},
		})
		if err != nil {
			t.Fatal(err)
		}

		// Coding-agent shell with personal token, WAYPOINT_AGENT=none (Agent=""),
		// AgentEnv="claude", Session=0, TokenID>0 must NOT bypass withdrawal gates
		// or DecideRequest(dismiss).
		shellBypass := &Actor{
			User:     r.ana.User,
			TokenID:  99,
			Agent:    "",
			AgentEnv: "claude",
			Session:  0,
		}
		if _, err := r.s.WithdrawRequest(r.ctx, shellBypass, cmdReq.Ref, ""); !errors.Is(err, ErrForbidden) {
			t.Fatalf("agent shell WAYPOINT_AGENT=none withdrew command without gates: err=%v, want ErrForbidden", err)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, shellBypass, chgReq.Ref, "claiming reason"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("agent shell WAYPOINT_AGENT=none withdrew change without gates: err=%v, want ErrForbidden", err)
		}
		if _, err := r.s.DecideRequest(r.ctx, shellBypass, cmdReq.Ref, RequestDecision{Decision: "dismiss", Note: "bypass"}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("agent shell WAYPOINT_AGENT=none dismissed command via DecideRequest: err=%v, want ErrForbidden", err)
		}
		if got, _ := r.s.GetRequest(r.ctx, r.ana, cmdReq.Ref, 0); got.State != RequestOpen {
			t.Fatalf("command mutated after blocked shell bypass: state=%s", got.State)
		}
		// Direct human (AgentEnv=="") still succeeds.
		if got, err := r.s.WithdrawRequest(r.ctx, r.ana, cmdReq.Ref, ""); err != nil || got.State != RequestWithdrawn {
			t.Fatalf("direct human withdraw failed: err=%v got=%+v", err, got)
		}
	})

	t.Run("6379.2_runnable_post_deploy_command_from_runner_job_worktree_stays_open", func(t *testing.T) {
		be := newBabysitEnv(t)
		_ = be.open()
		const jobWT = "/home/u/.cache/waypoint/runner/work/job777-9999"
		// Register a runner whose AllowedDirs contains a persistent checkout for me/app
		// so s.commandDirOn remaps cleanly and the command is runnable!
		be.runner(be.admin, "deploybox", func(reg *RunnerRegistration) {
			reg.WorkDir = "/home/u/.cache/waypoint/runner/work"
			reg.AllowedDirs = []string{"/srv/me-app"}
		})
		jobAg := agentActor(be.admin, "anthropic/claude-code")
		res, err := be.s.SessionHook(be.ctx, jobAg, []HookEvent{hook("deploybox", "job-deploy", "SessionStart", func(h *HookEvent) {
			h.Cwd, h.Repo, h.Branch, h.Worktree = jobWT, "me/app", bsPR.HeadRef, true
		})})
		if err != nil {
			t.Fatal(err)
		}
		jActor := *jobAg
		jActor.Session = res.Session
		iss := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Release service"})
		postDeploy, _, err := be.s.CreateRequest(be.ctx, &jActor, RequestInput{
			Kind:  RequestCommand,
			Issue: iss.Key,
			Title: "Deploy to prod after PR merges",
			Cells: []CellInput{{Command: "make deploy-prod"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		be.setClock(be.clockNow().Add(2 * time.Second))
		pMerged := bsPR
		pMerged.State = "merged"
		be.pullHook("closed", pMerged)
		doneSt := "Done"
		if _, err := be.s.UpdateIssue(be.ctx, be.admin, iss.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.SessionHook(be.ctx, jobAg, []HookEvent{hook("deploybox", "job-deploy", "SessionEnd", func(h *HookEvent) {
			h.Cwd = jobWT
		})}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.CheckRequestWatches(be.ctx)
		if got := be.request(postDeploy.ID); got.State != RequestOpen {
			t.Fatalf("runnable post-deploy command from runner job worktree auto-closed: state=%s note=%q", got.State, got.Note)
		}
	})

	t.Run("6379.3_and_6379.4_and_6379.6_filer_shadowing_chain_fallback_and_server_assessor_bar", func(t *testing.T) {
		r := newReqEnv(t)

		var assessorAnswer atomic.Value
		var assessorModel atomic.Value
		assessorModel.Store("gemini-4-neon")
		assessorAnswer.Store(`{"approve_withdrawal":true,"reason_solid":true,"safe_to_withdraw":true,"assessment":"Verified obsolete."}`)

		llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			ans := assessorAnswer.Load().(string)
			mod := assessorModel.Load().(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "chatcmpl-6379",
				"model": mod,
				"choices": []map[string]any{{
					"index":         0,
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": ans},
				}},
			})
		}))
		t.Cleanup(llmSrv.Close)
		r.s.LLM = gatewayClient()
		prov, err := r.s.CreateAIProvider(r.ctx, r.admin, AIProviderInput{
			Name:    ptr("test-openai"),
			Kind:    ptr("openai"),
			BaseURL: ptr(llmSrv.URL),
			APIKey:  ptr("sk-test"),
		})
		if err != nil {
			t.Fatalf("CreateAIProvider: %v", err)
		}

		makeSession := func(cliID, agentName, model, effort string, extraModels ...string) *Actor {
			t.Helper()
			ag := agentActor(r.ana, agentName)
			res, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", cliID, "SessionStart", func(h *HookEvent) {
				h.Model = model
			})})
			if err != nil {
				t.Fatal(err)
			}
			now := r.s.nowMS()
			for i, em := range extraModels {
				if _, err := r.s.db.W.Exec(`INSERT INTO session_observed(session_id, kind, value, source, at) VALUES (?, 'model', ?, 'transcript', ?)`, res.Session, em, now+int64(i+1)); err != nil {
					t.Fatal(err)
				}
			}
			if effort != "" {
				if _, err := r.s.db.W.Exec(`INSERT INTO session_observed(session_id, kind, value, source, at) VALUES (?, 'effort', ?, 'transcript', ?)`, res.Session, effort, now); err != nil {
					t.Fatal(err)
				}
			}
			a := *ag
			a.Session = res.Session
			return &a
		}

		// 6379.3: "unknown" or unranked model must NOT shadow claude-fable-5-2 (Tier 4 Apex)
		// or claude-opus-5-5 (high)!
		fableWithUnknown := makeSession("fable-unk", "anthropic/claude-code", "unknown", "high", "claude-fable-5-2")
		opusWithUnranked := makeSession("opus-unr", "anthropic/claude-code", "opencode/muse-spark-1.3", "high", "claude-opus-5-5")
		neonMed := makeSession("neon-med", "google/antigravity", "gemini-4-neon", "medium")
		opusHigh := makeSession("opus-hi", "anthropic/claude-code", "claude-opus-5-5", "high")

		// Configure review with an ineligible unranked model (opencode/muse-spark-1.3)
		// and task_safety with a valid flagship cross-family assessor (gemini-4-neon) -> tests 6379.4!
		if err := r.s.SetAITask(r.ctx, r.admin, "review", prov.ID, "opencode/muse-spark-1.3", nil); err != nil {
			t.Fatal(err)
		}
		if err := r.s.SetAITask(r.ctx, r.admin, "task_safety", prov.ID, "gemini-4-neon", nil); err != nil {
			t.Fatal(err)
		}

		reqFable, _, err := r.s.CreateRequest(r.ctx, fableWithUnknown, RequestInput{Kind: RequestAction, Title: "Fable apex decision"})
		if err != nil {
			t.Fatal(err)
		}
		// Tier 3 medium neon MUST be rejected against Tier 4 Fable even though "unknown" was recorded first.
		if _, err := r.s.WithdrawRequest(r.ctx, neonMed, reqFable.Ref, "Trying to withdraw fable request"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("tier-3 withdrawer bypassed Tier 4 Fable shadowed by unknown: err=%v, want ErrForbidden", err)
		}
		// Even Opus-high (Tier 3) MUST be rejected against Tier 4 Fable.
		if _, err := r.s.WithdrawRequest(r.ctx, opusHigh, reqFable.Ref, "Trying to withdraw fable request"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("tier-3 opus bypassed Tier 4 Fable shadowed by unknown: err=%v, want ErrForbidden", err)
		}

		reqOpus, _, err := r.s.CreateRequest(r.ctx, opusWithUnranked, RequestInput{Kind: RequestAction, Title: "Opus high decision"})
		if err != nil {
			t.Fatal(err)
		}
		// Tier 3 medium neon MUST be rejected against Opus-high even though unranked muse-spark preceded opus-5-5.
		if _, err := r.s.WithdrawRequest(r.ctx, neonMed, reqOpus.Ref, "Trying to withdraw opus-high with medium effort"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("medium-effort neon bypassed Opus-high shadowed by unranked model: err=%v, want ErrForbidden", err)
		}

		// 6379.4: With review="opencode/muse-spark-1.3" (ineligible) and task_safety="gemini-4-neon",
		// Opus-high withdrawing Opus-high's request MUST fall back to task_safety and succeed!
		gotFallback, err := r.s.WithdrawRequest(r.ctx, opusHigh, reqOpus.Ref, "Superseded by finalized design note WP-ADR172.")
		if err != nil || gotFallback.State != RequestWithdrawn || gotFallback.Result.WithdrawalAssessor != "gemini-4-neon" {
			t.Fatalf("6379.4 fallback to task_safety failed: err=%v got=%+v", err, gotFallback)
		}

		// 6379.6: Server-filed waypoint/ request linked to a Tier 2 (sonnet) session
		// must reject a Tier 2 assessor (grok-4.7) and require a Flagship+ assessor!
		sonnetSess := makeSession("wp-sonnet", "anthropic/claude-code", "claude-sonnet-5-5", "medium")
		wpActor := &Actor{User: r.ana.User, Agent: "waypoint/babysit", Session: sonnetSess.Session}
		wpReq, _, err := r.s.CreateRequest(r.ctx, wpActor, RequestInput{
			Kind:      RequestQuestion,
			Project:   r.p.Key,
			Title:     "Approve server hold on sonnet session?",
			Questions: choiceQ(),
			ToolUseID: "auto:babysit-held:6379:1",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Configure BOTH review and task_safety with a Tier 2 non-gateway model (grok-4.7).
		assessorModel.Store("grok-4.7")
		if err := r.s.SetAITask(r.ctx, r.admin, "review", prov.ID, "grok-4.7", nil); err != nil {
			t.Fatal(err)
		}
		if err := r.s.SetAITask(r.ctx, r.admin, "task_safety", prov.ID, "grok-4.7", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, opusHigh, wpReq.Ref, "Solid reason to clear server hold"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("6379.6 Tier 2 assessor approved withdrawal of server-filed waypoint/ request: err=%v, want ErrForbidden", err)
		}
		// Upgrade task_safety to flagship cross-family assessor -> now succeeds!
		assessorModel.Store("gemini-4-neon")
		if err := r.s.SetAITask(r.ctx, r.admin, "task_safety", prov.ID, "gemini-4-neon", nil); err != nil {
			t.Fatal(err)
		}
		if gotWP, err := r.s.WithdrawRequest(r.ctx, opusHigh, wpReq.Ref, "Solid reason to clear server hold"); err != nil || gotWP.State != RequestWithdrawn {
			t.Fatalf("6379.6 flagship assessor failed to approve server-filed withdrawal: err=%v got=%+v", err, gotWP)
		}
	})

	t.Run("6379.5_hidden_project_PR_state_does_not_leak", func(t *testing.T) {
		r := newReqEnv(t)
		secretProj := r.project(r.admin, "SecretPR", "kanban")
		pubProj := r.project(r.admin, "PublicPR", "kanban")
		if err := r.s.SetMember(r.ctx, r.admin, pubProj.Key, "bob", "editor"); err != nil {
			t.Fatal(err)
		}
		f, ferr := r.s.CreateForge(r.ctx, r.admin, ForgeInput{
			Kind:    ptr("forgejo"),
			Name:    ptr("Test Forge 6379.5"),
			BaseURL: ptr("https://git.example.com"),
			Token:   ptr("tok"),
		})
		if ferr != nil {
			t.Fatal(ferr)
		}
		forgeID := f.ID
		now := r.s.nowMS()
		if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, sync_issues, created_at, hook_state) VALUES (?, ?, 'secret/repo', 0, ?, '')`, secretProj.ID, forgeID, now); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at, merged_at)
			VALUES (?, 'secret/repo', 42, 'Secret PR', 'dev', 'https://git.example.com/secret/repo/pulls/42', 'main', 'feat-42', 'abc', 'merged', ?, ?, ?)`,
			forgeID, now, now, now+5000); err != nil {
			t.Fatal(err)
		}

		// Bob has NO access to SecretPR. Filing "Close PR secret/repo#42" in "me"
		// or in PublicPR must NOT fail with "already merged" (must not leak existence).
		bobAg := agentActor(r.bob, "anthropic/claude-code")
		meReq, _, err := r.s.CreateRequest(r.ctx, bobAg, RequestInput{
			Kind:    RequestAction,
			Project: "me",
			Title:   "Close PR secret/repo#42",
		})
		if err != nil {
			t.Fatalf("personal request leaked hidden PR state: %v", err)
		}
		pubReq, _, err := r.s.CreateRequest(r.ctx, bobAg, RequestInput{
			Kind:    RequestAction,
			Project: pubProj.Key,
			Title:   "Close PR secret/repo#42",
		})
		if err != nil {
			t.Fatalf("unrelated project request leaked hidden PR state: %v", err)
		}
		// Unranked agent on Bob's account must NOT be able to probe secret/repo#42 via moot withdrawal.
		bobOther := agentActor(r.bob, "google/antigravity")
		if _, err := r.s.WithdrawRequest(r.ctx, bobOther, meReq.Ref, "probing"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("moot withdrawal leaked hidden PR state on me request: err=%v, want ErrForbidden", err)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, bobOther, pubReq.Ref, "probing"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("moot withdrawal leaked hidden PR state on unrelated project: err=%v, want ErrForbidden", err)
		}
		// Sweeper must also NOT leak hidden PR state into Bob's requests.
		r.s.CheckRequestWatches(r.ctx)
		if got, _ := r.s.GetRequest(r.ctx, r.bob, meReq.Ref, 0); got.State != RequestOpen {
			t.Fatalf("sweeper leaked hidden PR state on me request: state=%s note=%q", got.State, got.Note)
		}
		if got, _ := r.s.GetRequest(r.ctx, r.bob, pubReq.Ref, 0); got.State != RequestOpen {
			t.Fatalf("sweeper leaked hidden PR state on unrelated project: state=%s note=%q", got.State, got.Note)
		}
	})

	t.Run("6379.7_dedup_action_machine_repo_change_cwd_and_snoozed_all_kinds", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")
		makeSess := func(cliID, machine, repo, cwd string) *Actor {
			t.Helper()
			ag := agentActor(r.ana, "anthropic/claude-code")
			res, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook(machine, cliID, "SessionStart", func(h *HookEvent) {
				h.Repo, h.Cwd = repo, cwd
			})})
			if err != nil {
				t.Fatal(err)
			}
			a := *ag
			a.Session = res.Session
			return &a
		}

		// 1. RequestAction respects machine AND repo.
		sLegba := makeSess("act-legba", "legba", "acme/app", "/srv/app")
		sChiron := makeSess("act-chiron", "chiron", "acme/app", "/srv/app")
		sOtherRepo := makeSess("act-repo", "legba", "acme/other", "/srv/app")
		act1, new1, err := r.s.CreateRequest(r.ctx, sLegba, RequestInput{Kind: RequestAction, Project: r.p.Key, Title: "Restart nginx", Cells: []CellInput{{Command: "sudo systemctl restart nginx"}}})
		if err != nil || !new1 {
			t.Fatalf("act1: new=%v err=%v", new1, err)
		}
		act2, new2, err := r.s.CreateRequest(r.ctx, sChiron, RequestInput{Kind: RequestAction, Project: r.p.Key, Title: "Restart nginx", Cells: []CellInput{{Command: "sudo systemctl restart nginx"}}})
		if err != nil || !new2 || act2.ID == act1.ID {
			t.Fatalf("action on different machine coalesced: id=%d new=%v err=%v", act2.ID, new2, err)
		}
		act3, new3, err := r.s.CreateRequest(r.ctx, sOtherRepo, RequestInput{Kind: RequestAction, Project: r.p.Key, Title: "Restart nginx", Cells: []CellInput{{Command: "sudo systemctl restart nginx"}}})
		if err != nil || !new3 || act3.ID == act1.ID {
			t.Fatalf("action on different repo coalesced: id=%d new=%v err=%v", act3.ID, new3, err)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, supervisor, act2.Ref, "dup across machines"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("cross-machine action withdrawn as exact_duplicate: err=%v, want ErrForbidden", err)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, supervisor, act3.Ref, "dup across repos"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("cross-repo action withdrawn as exact_duplicate: err=%v, want ErrForbidden", err)
		}

		// 2. RequestChange respects worktree cwd on same machine/repo.
		sWT1 := makeSess("chg-wt1", "chiron", "acme/app", "/srv/app-wt1")
		sWT2 := makeSess("chg-wt2", "chiron", "acme/app", "/srv/app-wt2")
		fIn := []RequestFileInput{{Path: "README.md", BaseSHA: udiff.GitBlobSHA("a\n"), Base: "a\n", Content: "b\n"}}
		cWT1, nWT1, err := r.s.CreateRequest(r.ctx, sWT1, RequestInput{Kind: RequestChange, Project: r.p.Key, Title: "Update README", Message: "Docs", Files: fIn})
		if err != nil || !nWT1 {
			t.Fatalf("cWT1: new=%v err=%v", nWT1, err)
		}
		cWT2, nWT2, err := r.s.CreateRequest(r.ctx, sWT2, RequestInput{Kind: RequestChange, Project: r.p.Key, Title: "Update README", Message: "Docs", Files: fIn})
		if err != nil || !nWT2 || cWT2.ID == cWT1.ID {
			t.Fatalf("change in different worktree cwd coalesced: id=%d new=%v err=%v", cWT2.ID, nWT2, err)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, supervisor, cWT2.Ref, "dup across worktrees"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("different-worktree change withdrawn as exact_duplicate: err=%v, want ErrForbidden", err)
		}

		// 3. Snoozed requests are excluded from dedup and exact_duplicate on ALL kinds
		// (command, action, change).
		until := r.clockNow().Add(2 * time.Hour)
		cmdS, _, err := r.s.CreateRequest(r.ctx, sLegba, RequestInput{Kind: RequestCommand, Project: r.p.Key, Title: "Run: make check-prod", Cells: []CellInput{{Command: "make check-prod"}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.SnoozeRequest(r.ctx, r.ana, cmdS.Ref, &until); err != nil {
			t.Fatal(err)
		}
		cmdVis, newCmdVis, err := r.s.CreateRequest(r.ctx, sLegba, RequestInput{Kind: RequestCommand, Project: r.p.Key, Title: "Run: make check-prod", Cells: []CellInput{{Command: "make check-prod"}}})
		if err != nil || !newCmdVis || cmdVis.ID == cmdS.ID {
			t.Fatalf("command coalesced into snoozed row: id=%d new=%v err=%v", cmdVis.ID, newCmdVis, err)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, supervisor, cmdVis.Ref, "only other copy is snoozed"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("visible command withdrawn as duplicate of snoozed copy: err=%v, want ErrForbidden", err)
		}

		if _, err := r.s.SnoozeRequest(r.ctx, r.ana, act1.Ref, &until); err != nil {
			t.Fatal(err)
		}
		actVis, newActVis, err := r.s.CreateRequest(r.ctx, sLegba, RequestInput{Kind: RequestAction, Project: r.p.Key, Title: "Restart nginx", Cells: []CellInput{{Command: "sudo systemctl restart nginx"}}})
		if err != nil || !newActVis || actVis.ID == act1.ID {
			t.Fatalf("action coalesced into snoozed row: id=%d new=%v err=%v", actVis.ID, newActVis, err)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, supervisor, actVis.Ref, "only other copy is snoozed"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("visible action withdrawn as duplicate of snoozed copy: err=%v, want ErrForbidden", err)
		}

		if _, err := r.s.SnoozeRequest(r.ctx, r.ana, cWT1.Ref, &until); err != nil {
			t.Fatal(err)
		}
		chgVis, newChgVis, err := r.s.CreateRequest(r.ctx, sWT1, RequestInput{Kind: RequestChange, Project: r.p.Key, Title: "Update README", Message: "Docs", Files: fIn})
		if err != nil || !newChgVis || chgVis.ID == cWT1.ID {
			t.Fatalf("change coalesced into snoozed row: id=%d new=%v err=%v", chgVis.ID, newChgVis, err)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, supervisor, chgVis.Ref, "only other copy is snoozed"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("visible change withdrawn as duplicate of snoozed copy: err=%v, want ErrForbidden", err)
		}
	})

	t.Run("6379.8_forced_audit_followup_after_decided_at_stays_open", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")
		seedAuditFinding(t, r.env, r.p.ID, 638, 1, "rejected")
		// Advance clock so the forced --new request is strictly after decided_at.
		r.setClock(r.clockNow().Add(2 * time.Second))
		forced, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:  RequestAction,
			Title: "Mark audit finding 638.1 fixed instead of rejected",
			Force: true,
		})
		if err != nil {
			t.Fatalf("forced audit follow-up failed: %v", err)
		}
		r.s.CheckRequestWatches(r.ctx)
		if got, _ := r.s.GetRequest(r.ctx, r.ana, forced.Ref, 0); got.State != RequestOpen {
			t.Fatalf("forced audit follow-up auto-dismissed by sweep: state=%s note=%q", got.State, got.Note)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, supervisor, forced.Ref, "already rejected earlier"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("forced audit follow-up withdrawn as moot: err=%v, want ErrForbidden", err)
		}
	})

	t.Run("6379.9_compound_and_multicell_ops_commands_not_classified_preship", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")
		iss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Release cleanup"})
		compoundCmd := r.ask(RequestInput{
			Kind:  RequestCommand,
			Issue: iss.Key,
			Title: "Finish release cleanup",
			Cells: []CellInput{{Command: "wp audit mark 511.1 rejected && sudo systemctl restart api"}},
		})
		multiCmd := r.ask(RequestInput{
			Kind:  RequestCommand,
			Issue: iss.Key,
			Title: "Finish release cleanup step 2",
			Cells: []CellInput{{Command: "wp ship"}, {Command: "make deploy-prod"}},
		})
		r.setClock(r.clockNow().Add(2 * time.Second))
		doneSt := "Done"
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, iss.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}
		r.s.Wait()
		r.s.CheckRequestWatches(r.ctx)
		for _, req := range []*Request{compoundCmd, multiCmd} {
			if got, _ := r.s.GetRequest(r.ctx, r.ana, req.Ref, 0); got.State != RequestOpen {
				t.Fatalf("compound/multi-cell ops command %s closed on Done: state=%s note=%q", req.Ref, got.State, got.Note)
			}
			if _, err := r.s.WithdrawRequest(r.ctx, supervisor, req.Ref, "issue done"); !errors.Is(err, ErrForbidden) {
				t.Fatalf("compound/multi-cell ops command %s withdrawn as moot: err=%v, want ErrForbidden", req.Ref, err)
			}
		}
	})

	t.Run("6379.10_unqualified_PR_mention_with_empty_defaultRepo_fails_closed", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")
		f, ferr := r.s.CreateForge(r.ctx, r.admin, ForgeInput{
			Kind:    ptr("forgejo"),
			Name:    ptr("Test Forge 6379.5"),
			BaseURL: ptr("https://git.example.com"),
			Token:   ptr("tok"),
		})
		if ferr != nil {
			t.Fatal(ferr)
		}
		forgeID := f.ID
		now := r.s.nowMS()
		// Attach two repos so defaultRepoForRequestTx returns "" for sessionless requests.
		for _, repo := range []string{"other/repo", "acme/second"} {
			if _, err := r.s.db.W.Exec(`INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, sync_issues, created_at, hook_state) VALUES (?, ?, ?, 0, ?, '')`, r.p.ID, forgeID, repo, now); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at, merged_at)
			VALUES (?, 'other/repo', 99, 'PR 99', 'dev', 'https://git.example.com/other/repo/pulls/99', 'main', 'feat-99', 'abc', 'merged', ?, ?, ?)`,
			forgeID, now, now, now+5000); err != nil {
			t.Fatal(err)
		}
		// Sessionless agent in multi-repo project (defaultRepo == ""):
		sessionless := agentActor(r.ana, "anthropic/claude-code")
		req, _, err := r.s.CreateRequest(r.ctx, sessionless, RequestInput{
			Kind:    RequestAction,
			Project: r.p.Key,
			Title:   "Close PR #15 (superseded by other/repo#99)",
		})
		if err != nil {
			t.Fatalf("multi-PR title with unqualified PR #15 wrongly rejected at filing: %v", err)
		}
		r.s.CheckRequestWatches(r.ctx)
		if got, _ := r.s.GetRequest(r.ctx, r.ana, req.Ref, 0); got.State != RequestOpen {
			t.Fatalf("multi-PR title with unqualified PR #15 wrongly auto-dismissed: state=%s note=%q", got.State, got.Note)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, supervisor, req.Ref, "other/repo#99 merged"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("multi-PR title with unqualified PR #15 wrongly moot-withdrawn: err=%v, want ErrForbidden", err)
		}
	})

	t.Run("6379.11_title_issue_autolink_does_not_overwrite_org_or_session_project", func(t *testing.T) {
		r := newReqEnv(t)
		org := r.project(r.admin, "OrgParent", "kanban")
		child := r.project(r.admin, "ChildSub", "kanban")
		other := r.project(r.admin, "OtherProj", "kanban")
		for _, p := range []*Project{org, child, other} {
			if err := r.s.SetMember(r.ctx, r.admin, p.Key, "ana", "editor"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.s.db.W.Exec(`UPDATE projects SET parent_id = ? WHERE id = ?`, org.ID, child.ID); err != nil {
			t.Fatal(err)
		}
		childIss := r.issue(r.admin, IssueInput{Project: child.Key, Title: "Child item"})
		otherIss := r.issue(r.admin, IssueInput{Project: other.Key, Title: "Other item"})

		ag := agentActor(r.ana, "anthropic/claude-code")
		res, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", "child-sess", "SessionStart", nil)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET project_id = ? WHERE id = ?`, child.ID, res.Session); err != nil {
			t.Fatal(err)
		}
		childSess := *ag
		childSess.Session = res.Session

		// With Organization: true, projectID lifts to ORG and must NOT be overwritten back to CHILD.
		orgReq, _, err := r.s.CreateRequest(r.ctx, &childSess, RequestInput{
			Kind:         RequestAction,
			Organization: true,
			Title:        "Update org policy for " + childIss.Key,
		})
		if err != nil {
			t.Fatal(err)
		}
		if orgReq.Project == nil || orgReq.Project.Key != org.Key {
			t.Fatalf("--org request project overwritten: got %+v, want %q", orgReq.Project, org.Key)
		}
		// Without Organization, session in CHILD referencing OTHER-1 must stay in CHILD.
		childReq, _, err := r.s.CreateRequest(r.ctx, &childSess, RequestInput{
			Kind:  RequestAction,
			Title: "Review dependency on " + otherIss.Key,
		})
		if err != nil {
			t.Fatal(err)
		}
		if childReq.Project == nil || childReq.Project.Key != child.Key {
			t.Fatalf("session-scoped request moved across projects: got %+v, want %q", childReq.Project, child.Key)
		}
	})
}

// TestAudit6498RegressionsWP2856AndWP2858 proves Audit #6498.3 and every sibling
// cell-vs-title classifier in internal/core/request_moot.go:
//   - isPreShipWorkflowRequest never falls back to preShipTitleRE when non-empty
//     command cells exist (such as `wp audit mark ... open|confirmed` or ops
//     commands under a pre-ship title), and never treats prose open/confirmed
//     audit-mark titles as pre-ship.
//   - isCodeScopedOrPreShip and checkFilingMootTx step 4 (via isPreMergePRRequest)
//     do not let preMergeFilingTitleRE override non-pre-ship or compound ops cells
//     while preserving single-cell read-only CodeQL report fetches (WP:R-607).
//   - extractAuditFindingRefs fails closed on open/confirmed and vetoed prose
//     audit titles as well as non-settled `wp audit mark` cells.
func TestAudit6498RegressionsWP2856AndWP2858(t *testing.T) {
	t.Run("6498.3_preship_open_confirmed_and_ops_cells_never_fall_through_to_title", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")
		seedAuditFinding(t, r.env, r.p.ID, 511, 1, "rejected")
		iss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Completed feature"})

		// File open/confirmed audit-mark commands, multi-cell ops commands under
		// a pre-ship title, and prose open/confirmed actions BEFORE moving iss to Done,
		// so we test sweep auto-dismissal and cross-agent moot withdrawal too.
		cases := []struct {
			name string
			in   RequestInput
		}{
			{
				name: "audit_mark_open_cmd",
				in: RequestInput{
					Kind:  RequestCommand,
					Issue: iss.Key,
					Title: "Run: wp audit mark 511.1 open",
					Cells: []CellInput{{Command: "wp audit mark 511.1 open"}},
				},
			},
			{
				name: "audit_mark_confirmed_cmd",
				in: RequestInput{
					Kind:  RequestCommand,
					Issue: iss.Key,
					Title: "Run: wp audit mark 511.1 confirmed",
					Cells: []CellInput{{Command: "wp audit mark 511.1 confirmed"}},
				},
			},
			{
				name: "audit_mark_open_with_fixed_in_quoted_msg",
				in: RequestInput{
					Kind:  RequestCommand,
					Issue: iss.Key,
					Title: "Run: wp audit mark 511.1 open",
					Cells: []CellInput{{Command: `wp audit mark 511.1 open -m "not actually fixed"`}},
				},
			},
			{
				name: "multicell_ops_under_preship_title",
				in: RequestInput{
					Kind:  RequestCommand,
					Issue: iss.Key,
					Title: "Plan stage ops rollout",
					Cells: []CellInput{{Command: "sudo systemctl restart api"}, {Command: "make deploy-prod"}},
				},
			},
			{
				name: "prose_action_audit_mark_open",
				in: RequestInput{
					Kind:  RequestAction,
					Issue: iss.Key,
					Title: "Run: wp audit mark 511.1 open",
				},
			},
			{
				name: "prose_action_mark_confirmed",
				in: RequestInput{
					Kind:  RequestAction,
					Issue: iss.Key,
					Title: "Mark audit finding 511.1 confirmed",
				},
			},
		}
		var filed []*Request
		for _, tc := range cases {
			req, _, err := r.s.CreateRequest(r.ctx, r.agent, tc.in)
			if err != nil {
				t.Fatalf("%s: CreateRequest before Done failed: %v", tc.name, err)
			}
			filed = append(filed, req)
		}

		// Move issue to Done and run stale sweep.
		r.setClock(r.clockNow().Add(2 * time.Second))
		doneSt := "Done"
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, iss.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}
		r.s.Wait()
		r.s.CheckRequestWatches(r.ctx)

		for i, tc := range cases {
			req := filed[i]
			if got, _ := r.s.GetRequest(r.ctx, r.ana, req.Ref, 0); got.State != RequestOpen {
				t.Fatalf("%s (%s): wrongly auto-dismissed on Done: state=%s note=%q", tc.name, req.Ref, got.State, got.Note)
			}
			if _, err := r.s.WithdrawRequest(r.ctx, supervisor, req.Ref, "issue done"); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s (%s): wrongly moot-withdrawn on Done: err=%v, want ErrForbidden", tc.name, req.Ref, err)
			}
			// Filing the same non-pre-ship request directly on an already-Done issue
			// must also be accepted (distinct body so dedup does not coalesce it).
			tc2 := tc.in
			tc2.Body = "filed after done: " + tc.name
			if _, _, err := r.s.CreateRequest(r.ctx, r.agent, tc2); err != nil {
				t.Fatalf("%s: CreateRequest on already-Done issue wrongly rejected: %v", tc.name, err)
			}
		}

		// Positive check: a genuine settled `wp audit mark ... rejected` command
		// (even with "open" inside its quoted -m note) IS still pre-ship and rejected on Done.
		if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:  RequestCommand,
			Issue: iss.Key,
			Title: "Run: wp audit mark 511.1 rejected",
			Cells: []CellInput{{Command: `wp audit mark 511.1 rejected -m "still open elsewhere"`}},
		}); !IsInvalid(err) {
			t.Fatalf("settled wp audit mark rejected on Done issue: err=%v, want invalid", err)
		}
	})

	t.Run("6498.3_sibling_premerge_title_and_audit_vetoes", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")
		seedAuditFinding(t, r.env, r.p.ID, 712, 1, "rejected")

		var forgeID int64
		if err := r.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
			t.Fatal(err)
		}
		now := r.s.nowMS()
		if _, err := r.s.db.W.Exec(`INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, sync_issues, created_at, hook_state) VALUES (?, ?, 'acme/app', 0, ?, '')`, r.p.ID, forgeID, now); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at)
			VALUES (?, 'acme/app', 88, 'PR 88', 'dev', 'https://git.example.com/acme/app/pulls/88', 'main', 'feat-88', 'abc', 'open', ?, ?)`,
			forgeID, now, now); err != nil {
			t.Fatal(err)
		}

		opsPRCases := []struct {
			name string
			in   RequestInput
		}{
			{
				name: "ops_cell_under_close_pr_title",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Close PR #88",
					Cells:   []CellInput{{Command: "sudo systemctl restart api"}},
				},
			},
			{
				name: "compound_cell_under_fix_ci_title",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Fix CI on PR #88",
					Cells:   []CellInput{{Command: "wp pr close 88 && make deploy-prod"}},
				},
			},
			{
				name: "compound_title_close_pr_and_restart",
				in: RequestInput{
					Kind:    RequestAction,
					Project: r.p.Key,
					Title:   "Close PR #88 and restart prod",
				},
			},
			{
				name: "mutating_curl_post_under_codeql_title",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 88",
					Cells:   []CellInput{{Command: "curl -X POST http://10.2.0.246/deploy"}},
				},
			},
		}
		var filed []*Request
		for _, tc := range opsPRCases {
			req, _, err := r.s.CreateRequest(r.ctx, r.agent, tc.in)
			if err != nil {
				t.Fatalf("%s: CreateRequest while PR open failed: %v", tc.name, err)
			}
			filed = append(filed, req)
		}

		// Merge PR #88 after requests were filed and run stale sweep.
		r.setClock(r.clockNow().Add(2 * time.Second))
		if _, err := r.s.db.W.Exec(`UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ? WHERE forge_id = ? AND repo = 'acme/app' AND number = 88`,
			r.s.nowMS(), r.s.nowMS(), forgeID); err != nil {
			t.Fatal(err)
		}
		r.s.CheckRequestWatches(r.ctx)

		for i, tc := range opsPRCases {
			req := filed[i]
			if got, _ := r.s.GetRequest(r.ctx, r.ana, req.Ref, 0); got.State != RequestOpen {
				t.Fatalf("%s (%s): wrongly auto-dismissed on PR merge: state=%s note=%q", tc.name, req.Ref, got.State, got.Note)
			}
			if _, err := r.s.WithdrawRequest(r.ctx, supervisor, req.Ref, "PR merged"); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s (%s): wrongly moot-withdrawn on PR merge: err=%v, want ErrForbidden", tc.name, req.Ref, err)
			}
			tc2 := tc.in
			tc2.Body = "filed after merge: " + tc.name
			if _, _, err := r.s.CreateRequest(r.ctx, r.agent, tc2); err != nil {
				t.Fatalf("%s: CreateRequest on merged PR wrongly rejected: %v", tc.name, err)
			}
		}

		// Positive check: read-only CodeQL fetch on merged PR IS still rejected at filing.
		if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:    RequestCommand,
			Project: r.p.Key,
			Title:   "Paste the failed CodeQL report for PR 88",
			Cells:   []CellInput{{Command: "curl -sS http://10.2.0.246/88.md"}},
		}); !IsInvalid(err) || !strings.Contains(err.Error(), "already merged") {
			t.Fatalf("read-only CodeQL fetch on merged PR: err=%v, want invalid already merged", err)
		}

		// Vetoed / open-confirm prose audit requests on an already-rejected finding
		// must NOT be rejected at filing, auto-dismissed, or moot-withdrawable.
		for _, title := range []string{
			"Do not reject audit finding 712.1",
			"Mark audit finding 712.1 confirmed",
		} {
			req, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
				Kind:    RequestAction,
				Project: r.p.Key,
				Title:   title,
			})
			if err != nil {
				t.Fatalf("%q: wrongly rejected at filing: %v", title, err)
			}
			r.s.CheckRequestWatches(r.ctx)
			if got, _ := r.s.GetRequest(r.ctx, r.ana, req.Ref, 0); got.State != RequestOpen {
				t.Fatalf("%q: wrongly auto-dismissed: state=%s note=%q", title, got.State, got.Note)
			}
			if _, err := r.s.WithdrawRequest(r.ctx, supervisor, req.Ref, "finding rejected"); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%q: wrongly moot-withdrawn: err=%v, want ErrForbidden", title, err)
			}
		}
	})
}

// TestAudit6634RegressionsWP2856AndWP2858 covers every finding from audit #6634:
//   - 6634.1: private-project and draft issues never leak through supersedes,
//     duplicates, or background sweep title resolution.
//   - 6634.2: prerequisite-gated and post-merge titles are not auto-linked to
//     issue_id, not auto-dismissed on Done, and not moot-withdrawable on Done.
//   - 6634.3: completeSucceededCommand writes request.ran into audit_log.
//   - 6634.4: free-model filer gateway withdrawal accepts Tier 2 assessor
//     matching VerifierBar while still failing closed for Tier 1 / unrecorded.
//   - 6634.5: audit-finding settlement checks only apply to Action/Command.
//   - 6634.6: wp audit mark parses --message as a value flag and ignores
//     numbers inside quoted flag text when extracting finding refs.
//   - 6634.7: shell background (&), command substitution ($(), backticks),
//     output redirection (>, >>), curl --json, and -o/-O/--output-document
//     file writes fail closed on pre-ship and diagnostic classifiers.
//   - 6634.8: closeStaleMootOpenRequests excludes automation/ and matches
//     waypoint/ case-insensitively.
func TestAudit6634RegressionsWP2856AndWP2858(t *testing.T) {
	t.Run("6634.1_private_and_draft_issues_do_not_leak", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")

		// Create a private project inaccessible to ana (non-admin).
		secretKey, secretName := "SECRET", "Secret"
		secretProj, err := r.s.CreateProject(r.ctx, r.admin, ProjectInput{Key: &secretKey, Name: &secretName})
		if err != nil {
			t.Fatal(err)
		}
		doneSt := "Done"
		canceledSt := "Cancelled"

		visIss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Visible task"})
		visIssDup := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Visible task dup"})
		secretSup := r.issue(r.admin, IssueInput{Project: secretProj.Key, Title: "Secret superseder"})
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, secretSup.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}
		draftSup := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Draft superseder", Draft: true})
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, draftSup.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}
		draftCanceled := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Cancelled draft", Draft: true})
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, draftCanceled.Key, IssuePatch{Status: &canceledSt}); err != nil {
			t.Fatal(err)
		}

		// File open requests BEFORE adding relations / draft status so sweep &
		// withdrawal timestamps qualify.
		openOnVis, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:  RequestAction,
			Issue: visIss.Key,
			Title: "Confirm rollout plan",
		})
		if err != nil {
			t.Fatalf("file on visIss: %v", err)
		}
		openOnVisDup, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:  RequestAction,
			Issue: visIssDup.Key,
			Title: "Confirm duplicate rollout plan",
		})
		if err != nil {
			t.Fatalf("file on visIssDup: %v", err)
		}
		openMentionDraft, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:    RequestAction,
			Project: r.p.Key,
			Title:   "Check notes for " + draftCanceled.Key,
		})
		if err != nil {
			t.Fatalf("file mentioning draft key: %v", err)
		}

		// Link visIss <- supersedes <- secretSup and draftSup; link visIssDup -> duplicates -> secretSup and draftSup.
		r.setClock(r.clockNow().Add(2 * time.Second))
		now := r.s.nowMS()
		for _, rel := range []struct {
			src, dst int64
			kind     string
		}{
			{secretSup.ID, visIss.ID, "supersedes"},
			{draftSup.ID, visIss.ID, "supersedes"},
			{visIssDup.ID, secretSup.ID, "duplicates"},
			{visIssDup.ID, draftSup.ID, "duplicates"},
		} {
			if _, err := r.s.db.W.Exec(`INSERT INTO issue_relations(source_id, target_id, kind, created_at) VALUES (?, ?, ?, ?)`,
				rel.src, rel.dst, rel.kind, now); err != nil {
				t.Fatal(err)
			}
		}
		// Advance draftCanceled resolved_at after openMentionDraft creation.
		if _, err := r.s.db.W.Exec(`UPDATE issues SET resolved_at = ? WHERE id = ?`, now, draftCanceled.ID); err != nil {
			t.Fatal(err)
		}

		// 1. Filing on visIss must NOT reject or leak SECRET-1 / draft key.
		if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:  RequestAction,
			Issue: visIss.Key,
			Title: "Follow-up rollout check",
		}); err != nil {
			t.Fatalf("filing on visIss leaked hidden superseder: %v", err)
		}

		// 2. Cross-agent withdrawal must fail closed without leaking hidden keys.
		for _, ref := range []string{openOnVis.Ref, openOnVisDup.Ref, openMentionDraft.Ref} {
			if _, err := r.s.WithdrawRequest(r.ctx, supervisor, ref, "superseded"); !errors.Is(err, ErrForbidden) {
				t.Fatalf("withdraw %s: err=%v, want ErrForbidden", ref, err)
			}
		}

		// 3. Background moot sweep must NOT dismiss or leak SECRET / draft keys into Note.
		r.s.CheckRequestWatches(r.ctx)
		for _, ref := range []string{openOnVis.Ref, openOnVisDup.Ref, openMentionDraft.Ref} {
			got, err := r.s.GetRequest(r.ctx, r.ana, ref, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != RequestOpen || strings.Contains(got.Note, "SECRET") || strings.Contains(got.Note, draftSup.Key) || strings.Contains(got.Note, draftCanceled.Key) {
				t.Fatalf("%s leaked hidden issue during sweep: state=%s note=%q", ref, got.State, got.Note)
			}
		}
	})

	t.Run("6634.2_prereq_and_postmerge_requests_survive_done", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")
		prereq := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Release feature X"})
		inProg := "In Progress"
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, prereq.Key, IssuePatch{Status: &inProg}); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name     string
			in       RequestInput
			wantLink bool
		}{
			{
				name: "unlinked_question_once_released",
				in: RequestInput{
					Kind:      RequestQuestion,
					Project:   r.p.Key,
					Title:     "Which region should run the experiment once " + prereq.Key + " is released?",
					Questions: choiceQ(),
				},
			},
			{
				name: "unlinked_change_after_deploys",
				in: RequestInput{
					Kind:    RequestChange,
					Project: r.p.Key,
					Title:   "Enable flag after " + prereq.Key + " deploys",
					Files:   []RequestFileInput{{Path: "flags.yaml", BaseSHA: udiff.GitBlobSHA("a\n"), Base: "a\n", Content: "b\n"}},
				},
			},
			{
				name: "unlinked_permission_once_released",
				in: RequestInput{
					Kind:      RequestPermission,
					Project:   r.p.Key,
					Title:     "Allow deploy tool once " + prereq.Key + " is released",
					Tool:      "Bash",
					ToolInput: json.RawMessage(`{"command":"make enable-flag"}`),
				},
			},
			{
				name: "explicitly_linked_question_once_released",
				in: RequestInput{
					Kind:      RequestQuestion,
					Issue:     prereq.Key,
					Title:     "Confirm target cohort once " + prereq.Key + " is released",
					Questions: choiceQ(),
				},
				wantLink: true,
			},
		}

		var filed []*Request
		for _, tc := range cases {
			req, _, err := r.s.CreateRequest(r.ctx, r.agent, tc.in)
			if err != nil {
				t.Fatalf("%s: CreateRequest failed: %v", tc.name, err)
			}
			if !tc.wantLink && req.Issue != nil {
				t.Fatalf("%s: unexpectedly auto-linked issue %+v", tc.name, req.Issue)
			}
			filed = append(filed, req)
		}

		r.setClock(r.clockNow().Add(2 * time.Second))
		doneSt := "Done"
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, prereq.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}
		r.s.Wait()
		r.s.CheckRequestWatches(r.ctx)

		for i, tc := range cases {
			req := filed[i]
			got, err := r.s.GetRequest(r.ctx, r.ana, req.Ref, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != RequestOpen {
				t.Fatalf("%s (%s): wrongly auto-dismissed on Done: state=%s note=%q", tc.name, req.Ref, got.State, got.Note)
			}
			if _, err := r.s.WithdrawRequest(r.ctx, supervisor, req.Ref, "prereq done"); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s (%s): wrongly moot-withdrawn on Done: err=%v, want ErrForbidden", tc.name, req.Ref, err)
			}
		}
	})

	t.Run("6634.3_completeSucceededCommand_records_audit_log", func(t *testing.T) {
		r := newReqEnv(t)
		run := r.runner()
		zero := 0

		q := r.ask(RequestInput{Kind: RequestCommand, Title: "Run audited command", Cells: []CellInput{{Command: "make verify"}}})
		if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); err != nil {
			t.Fatal(err)
		}
		run.finish(r, 1, RunnerJob{State: "done", ExitCode: &zero, Output: "ok\n"})
		if got, _ := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0); got.State != RequestDone {
			t.Fatalf("command state = %s, want done", got.State)
		}
		var count int
		var actorCol, detail string
		if err := r.s.db.R.QueryRow(`SELECT count(*), coalesce(max(actor), ''), coalesce(max(detail), '') FROM audit_log WHERE action = 'request.ran' AND target_id = ?`, q.ID).
			Scan(&count, &actorCol, &detail); err != nil {
			t.Fatal(err)
		}
		if count != 1 || actorCol == "" || !strings.Contains(detail, "exited 0") {
			t.Fatalf("request.ran audit_log: count=%d actor=%q detail=%q, want 1 row with actor and detail", count, actorCol, detail)
		}
	})

	t.Run("6634.4_free_model_filer_gateway_tier2_assessor_succeeds", func(t *testing.T) {
		r := newReqEnv(t)

		var assessorModel atomic.Value
		assessorModel.Store("grok-4.7")
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "chatcmpl-free-filer-test",
				"model": assessorModel.Load().(string),
				"choices": []map[string]any{{
					"index":         0,
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": `{"approve_withdrawal":true,"reason_solid":true,"safe_to_withdraw":true,"assessment":"Concrete replacement verified."}`},
				}},
			})
		}))
		t.Cleanup(gw.Close)
		r.s.LLM = gatewayClient()
		if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid := r.s.gatewayID(r.ctx)
		if err := r.s.SetAITask(r.ctx, r.admin, "review", pid, "review", nil); err != nil {
			t.Fatal(err)
		}

		makeSession := func(cliID, agentName, model, effort string) *Actor {
			ag := agentActor(r.ana, agentName)
			res, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", cliID, "SessionStart", func(h *HookEvent) {
				h.Model = model
			})})
			if err != nil {
				t.Fatal(err)
			}
			if effort != "" {
				if _, err := r.s.db.W.Exec(`INSERT INTO session_observed(session_id, kind, value, source, at) VALUES (?, 'effort', ?, 'transcript', ?)`, res.Session, effort, r.s.nowMS()); err != nil {
					t.Fatal(err)
				}
			}
			a := *ag
			a.Session = res.Session
			return &a
		}

		freeFiler := makeSession("sess-free", "opencode/agent", "opencode/muse-spark-1.3-free", "")
		opusHigh := makeSession("sess-opus", "anthropic/claude-code", "claude-opus-5-5", "high")

		req, _, err := r.s.CreateRequest(r.ctx, freeFiler, RequestInput{
			Kind:  RequestAction,
			Title: "Restart legacy staging worker",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Tier 2 gateway assessor (grok-4.7, matching VerifierBar) must succeed.
		got, err := r.s.WithdrawRequest(r.ctx, opusHigh, req.Ref, "Legacy staging worker was removed in PR #910; restarting it is a no-op.")
		if err != nil {
			t.Fatalf("withdraw free-model request with Tier 2 assessor failed: %v", err)
		}
		if got.State != RequestWithdrawn || got.Result.WithdrawalAssessor != "grok-4.7" {
			t.Fatalf("withdrawn result = %+v, want withdrawn by grok-4.7", got.Result)
		}

		// Tier 1 gateway assessor must still fail closed even for a free-model filer.
		req2, _, err := r.s.CreateRequest(r.ctx, freeFiler, RequestInput{
			Kind:  RequestAction,
			Title: "Restart second legacy worker",
		})
		if err != nil {
			t.Fatal(err)
		}
		assessorModel.Store("gemini-4-flash")
		if _, err := r.s.WithdrawRequest(r.ctx, opusHigh, req2.Ref, "Legacy worker removed in PR #910."); !errors.Is(err, ErrForbidden) {
			t.Fatalf("tier-1 assessor on free-model filer: err=%v, want ErrForbidden", err)
		}
	})

	t.Run("6634.5_audit_finding_settlement_gated_to_action_and_command", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")
		seedAuditFinding(t, r.env, r.p.ID, 620, 1, "rejected")
		seedAuditFinding(t, r.env, r.p.ID, 620, 2, "open")

		// Non-action/command kinds mentioning an already-rejected finding must be accepted at filing.
		alreadySettledCases := []RequestInput{
			{
				Kind:      RequestQuestion,
				Project:   r.p.Key,
				Title:     "Should we reject audit finding 620.1 or leave it open?",
				Questions: choiceQ(),
			},
			{
				Kind:    RequestChange,
				Project: r.p.Key,
				Title:   "Fix audit finding 620.1 in handler.go",
				Files:   []RequestFileInput{{Path: "handler.go", BaseSHA: udiff.GitBlobSHA("a\n"), Base: "a\n", Content: "b\n"}},
			},
			{
				Kind:      RequestPermission,
				Project:   r.p.Key,
				Title:     "Allow tool to resolve audit finding 620.1",
				Tool:      "Bash",
				ToolInput: json.RawMessage(`{"command":"go test ./..."}`),
			},
		}
		for _, in := range alreadySettledCases {
			if _, _, err := r.s.CreateRequest(r.ctx, r.agent, in); err != nil {
				t.Fatalf("%s (%q) wrongly rejected at filing: %v", in.Kind, in.Title, err)
			}
		}

		// File all three kinds while 620.2 is open, then reject 620.2: none may
		// be auto-dismissed or moot-withdrawn.
		var openReqs []*Request
		for _, in := range []RequestInput{
			{
				Kind:      RequestQuestion,
				Project:   r.p.Key,
				Title:     "Should we reject audit finding 620.2?",
				Questions: choiceQ(),
			},
			{
				Kind:    RequestChange,
				Project: r.p.Key,
				Title:   "Fix audit finding 620.2 in handler.go",
				Files:   []RequestFileInput{{Path: "handler2.go", BaseSHA: udiff.GitBlobSHA("a\n"), Base: "a\n", Content: "b\n"}},
			},
			{
				Kind:      RequestPermission,
				Project:   r.p.Key,
				Title:     "Allow tool to resolve audit finding 620.2",
				Tool:      "Bash",
				ToolInput: json.RawMessage(`{"command":"go test ./internal/core"}`),
			},
		} {
			req, _, err := r.s.CreateRequest(r.ctx, r.agent, in)
			if err != nil {
				t.Fatal(err)
			}
			openReqs = append(openReqs, req)
		}
		r.setClock(r.clockNow().Add(2 * time.Second))
		if _, err := r.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'rejected', decided_at = ? WHERE audit_id = 620 AND ordinal = 2`, r.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		r.s.CheckRequestWatches(r.ctx)
		for _, req := range openReqs {
			if got, _ := r.s.GetRequest(r.ctx, r.ana, req.Ref, 0); got.State != RequestOpen {
				t.Fatalf("%s (%s) wrongly auto-dismissed on finding settle: state=%s note=%q", req.Kind, req.Ref, got.State, got.Note)
			}
			if _, err := r.s.WithdrawRequest(r.ctx, supervisor, req.Ref, "finding settled"); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s (%s) wrongly moot-withdrawn on finding settle: err=%v, want ErrForbidden", req.Kind, req.Ref, err)
			}
		}
	})

	t.Run("6634.6_audit_mark_message_flag_and_quoted_decimals", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")
		seedAuditFinding(t, r.env, r.p.ID, 630, 1, "rejected")
		seedAuditFinding(t, r.env, r.p.ID, 630, 2, "open")

		// --message open must NOT be read as an "open" verdict; 630.1 is rejected -> rejected at filing.
		if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:    RequestCommand,
			Project: r.p.Key,
			Title:   "Mark 630.1 rejected",
			Cells:   []CellInput{{Command: `wp audit mark 630.1 rejected --message open`}},
		}); !IsInvalid(err) || !strings.Contains(err.Error(), "already decided") {
			t.Fatalf("--message open command on rejected finding: err=%v, want invalid already decided", err)
		}

		// Missing verdict with --message rejected must NOT be treated as settled.
		noVerdict, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:    RequestCommand,
			Project: r.p.Key,
			Title:   "Run audit command",
			Cells:   []CellInput{{Command: `wp audit mark 630.1 --message rejected`}},
		})
		if err != nil {
			t.Fatalf("command without verdict wrongly rejected at filing: %v", err)
		}
		r.s.CheckRequestWatches(r.ctx)
		if got, _ := r.s.GetRequest(r.ctx, r.ana, noVerdict.Ref, 0); got.State != RequestOpen {
			t.Fatalf("command without verdict wrongly auto-dismissed: state=%s note=%q", got.State, got.Note)
		}

		// Quoted decimal "Go 1.24 false positive" must NOT produce phantom finding 1.24.
		if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:    RequestCommand,
			Project: r.p.Key,
			Title:   "Reject 630.1",
			Cells:   []CellInput{{Command: `wp audit mark 630.1 rejected -m "Go 1.24 false positive"`}},
		}); !IsInvalid(err) || !strings.Contains(err.Error(), "already decided") {
			t.Fatalf("quoted decimal in -m broke finding extraction: err=%v, want invalid already decided", err)
		}

		// Also prove sweep + cross-agent withdrawal work cleanly with quoted decimal once 630.2 settles.
		reqDec, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:    RequestCommand,
			Project: r.p.Key,
			Title:   "Reject 630.2",
			Cells:   []CellInput{{Command: `wp audit mark 630.2 rejected --message "Go 1.24 false positive"`}},
		})
		if err != nil {
			t.Fatal(err)
		}
		r.setClock(r.clockNow().Add(2 * time.Second))
		if _, err := r.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'rejected', decided_at = ? WHERE audit_id = 630 AND ordinal = 2`, r.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		gotW, err := r.s.WithdrawRequest(r.ctx, supervisor, reqDec.Ref, "630.2 already rejected")
		if err != nil || gotW.State != RequestWithdrawn || gotW.Result.MootPredicate != MootAuditFindingsDecided {
			t.Fatalf("withdraw with quoted decimal failed: err=%v got=%+v", err, gotW)
		}
	})

	t.Run("6634.7_shell_background_subst_redirect_and_http_mutations", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")

		f, err := r.s.CreateForge(r.ctx, r.admin, ForgeInput{
			Kind:    ptr("forgejo"),
			Name:    ptr("Test Forge"),
			BaseURL: ptr("https://git.example.com"),
			Token:   ptr("tok"),
		})
		if err != nil {
			t.Fatal(err)
		}
		forgeID := f.ID
		now := r.s.nowMS()
		if _, err := r.s.db.W.Exec(`INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, sync_issues, created_at, hook_state) VALUES (?, ?, 'acme/app', 0, ?, '')`, r.p.ID, forgeID, now); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at)
			VALUES (?, 'acme/app', 99, 'PR 99', 'dev', 'https://git.example.com/acme/app/pulls/99', 'main', 'feat-99', 'abc', 'open', ?, ?)`,
			forgeID, now, now); err != nil {
			t.Fatal(err)
		}
		iss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Shipped issue"})

		unsafeCases := []struct {
			name string
			in   RequestInput
		}{
			{
				name: "bg_exec_preship",
				in: RequestInput{
					Kind:  RequestCommand,
					Issue: iss.Key,
					Title: "Run wp ship",
					Cells: []CellInput{{Command: "wp ship & make deploy-prod"}},
				},
			},
			{
				name: "cmd_subst_dollar_preship",
				in: RequestInput{
					Kind:  RequestCommand,
					Issue: iss.Key,
					Title: "Run wp ship",
					Cells: []CellInput{{Command: "wp ship $(make deploy-prod)"}},
				},
			},
			{
				name: "cmd_subst_dquote_preship",
				in: RequestInput{
					Kind:  RequestCommand,
					Issue: iss.Key,
					Title: "Run wp ship",
					Cells: []CellInput{{Command: `wp ship -m "$(make deploy-prod)"`}},
				},
			},
			{
				name: "cmd_subst_backtick_preship",
				in: RequestInput{
					Kind:  RequestCommand,
					Issue: iss.Key,
					Title: "Run wp ship",
					Cells: []CellInput{{Command: "wp ship `make deploy-prod`"}},
				},
			},
			{
				name: "curl_json_post_codeql",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 99",
					Cells:   []CellInput{{Command: `curl --json '{"deploy":true}' https://api.example.com`}},
				},
			},
			{
				name: "curl_output_short_codeql",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 99",
					Cells:   []CellInput{{Command: "curl -sLo /tmp/out.md https://api.example.com/99.md"}},
				},
			},
			{
				name: "curl_output_long_codeql",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 99",
					Cells:   []CellInput{{Command: "curl --output /tmp/out.md https://api.example.com/99.md"}},
				},
			},
			{
				name: "curl_remote_name_codeql",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 99",
					Cells:   []CellInput{{Command: "curl -O https://api.example.com/99.md"}},
				},
			},
			{
				name: "wget_output_doc_codeql",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 99",
					Cells:   []CellInput{{Command: "wget --output-document /etc/app.conf https://api.example.com/99.md"}},
				},
			},
			{
				name: "cat_redirect_codeql",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 99",
					Cells:   []CellInput{{Command: "cat report > /etc/app.conf"}},
				},
			},
		}

		var filed []*Request
		for _, tc := range unsafeCases {
			req, _, err := r.s.CreateRequest(r.ctx, r.agent, tc.in)
			if err != nil {
				t.Fatalf("%s: CreateRequest failed: %v", tc.name, err)
			}
			filed = append(filed, req)
		}

		// Finish issue and merge PR #99, then run stale sweep.
		r.setClock(r.clockNow().Add(2 * time.Second))
		doneSt := "Done"
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, iss.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ? WHERE forge_id = ? AND repo = 'acme/app' AND number = 99`,
			r.s.nowMS(), r.s.nowMS(), forgeID); err != nil {
			t.Fatal(err)
		}
		r.s.Wait()
		r.s.CheckRequestWatches(r.ctx)

		for i, tc := range unsafeCases {
			req := filed[i]
			if got, _ := r.s.GetRequest(r.ctx, r.ana, req.Ref, 0); got.State != RequestOpen {
				t.Fatalf("%s (%s): wrongly auto-dismissed: state=%s note=%q", tc.name, req.Ref, got.State, got.Note)
			}
			if _, err := r.s.WithdrawRequest(r.ctx, supervisor, req.Ref, "done/merged"); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s (%s): wrongly moot-withdrawn: err=%v, want ErrForbidden", tc.name, req.Ref, err)
			}
			tc2 := tc.in
			tc2.Body = "filed after done/merge: " + tc.name
			if _, _, err := r.s.CreateRequest(r.ctx, r.agent, tc2); err != nil {
				t.Fatalf("%s: wrongly rejected at filing after done/merge: %v", tc.name, err)
			}
		}

		// Positive check: read-only curl with quoted URL query string (& inside single quotes) IS still recognized.
		if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:    RequestCommand,
			Project: r.p.Key,
			Title:   "Paste the failed CodeQL report for PR 99",
			Cells:   []CellInput{{Command: "curl -sS 'https://api.example.com/99.md?a=1&b=2'"}},
		}); !IsInvalid(err) || !strings.Contains(err.Error(), "already merged") {
			t.Fatalf("read-only curl with quoted query string: err=%v, want invalid already merged", err)
		}
	})

	t.Run("6634.8_moot_sweep_excludes_automation_and_case_insensitive_waypoint", func(t *testing.T) {
		r := newReqEnv(t)
		seedAuditFinding(t, r.env, r.p.ID, 640, 1, "open")

		autoReq, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "automation/nightly"}, RequestInput{
			Kind:    RequestAction,
			Project: r.p.Key,
			Title:   "Reject audit finding 640.1",
		})
		if err != nil {
			t.Fatal(err)
		}
		wpUpperReq, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "Waypoint/babysit"}, RequestInput{
			Kind:    RequestAction,
			Project: r.p.Key,
			Title:   "Reject audit finding 640.1",
			Body:    "second distinct body",
		})
		if err != nil {
			t.Fatal(err)
		}

		r.setClock(r.clockNow().Add(2 * time.Second))
		if _, err := r.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'rejected', decided_at = ? WHERE audit_id = 640 AND ordinal = 1`, r.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		r.s.CheckRequestWatches(r.ctx)

		for _, ref := range []string{autoReq.Ref, wpUpperReq.Ref} {
			if got, _ := r.s.GetRequest(r.ctx, r.ana, ref, 0); got.State != RequestOpen {
				t.Fatalf("server-owned request %s wrongly dismissed by moot sweep: state=%s note=%q", ref, got.State, got.Note)
			}
		}
	})
}

// TestAudit6718RegressionsWP2856AndWP2858 covers every finding from audit #6718
// and all sibling paths across the PR:
//   - 6718.1: closeStaleMergedPRsSQL and closeStaleClosedBranchPRsSQL skip
//     prerequisite-gated and post-merge titles; isPostCompletionOrPrereqTitle
//     and prematurePrereqRE recognize active-verb prerequisite phrasings
//     ("once WP-10 deploys", "when WP-10 ships", "once WP-10 finishes", etc.).
//   - 6718.2: cross-project private issues and PRs never leak into shared
//     project notes/MootProof/audit_log (even for admin/dual-project owners)
//     and lookupIssueTerminalPRTx / closeStaleMergedPRsSQL /
//     sessionBranchForgeMatchSQL enforce project scope and visibility.
//   - 6718.3: separate curl and wget allowlists fail closed on wget boolean
//     short flags (-b/-r/-m/-E/-H/-x), file writes (-a/--save-cookies/-e),
//     default disk-writing `wget URL`, and allow stdout-only `wget -O -` /
//     `wget -qO-`; hasShellCompoundOrRedirect and splitSimpleShellTokens fail
//     closed on bash ANSI-C $'...' quoting.
//   - 6718.4: auditMarkPositionals recognizes Go single-dash long flags
//     (-message, -issue, -evidence) in both command cells and default
//     "Run: wp audit mark ..." titles.
func TestAudit6718RegressionsWP2856AndWP2858(t *testing.T) {
	t.Run("6718.1_prereq_and_postmerge_survive_pr_merge_and_active_verbs", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")

		f, err := r.s.CreateForge(r.ctx, r.admin, ForgeInput{
			Kind:    ptr("forgejo"),
			Name:    ptr("Test Forge 6718.1"),
			BaseURL: ptr("https://git.example.com"),
			Token:   ptr("tok"),
		})
		if err != nil {
			t.Fatal(err)
		}
		forgeID := f.ID
		now := r.s.nowMS()
		if _, err := r.s.db.W.Exec(`INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, sync_issues, created_at, hook_state) VALUES (?, ?, 'acme/app', 0, ?, '')`, r.p.ID, forgeID, now); err != nil {
			t.Fatal(err)
		}

		// In-progress prerequisite with an open linked PR and a session-branch PR.
		prereq := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Ship feature X"})
		inProg := "In Progress"
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, prereq.Key, IssuePatch{Status: &inProg}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at)
			VALUES (?, 'acme/app', 101, 'Prereq PR', 'dev', 'https://git.example.com/acme/app/pulls/101', 'main', 'feat-prereq', 'aaa', 'open', ?, ?)`,
			forgeID, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, created_at)
			VALUES (?, 'forgejo', 'pull', 'https://git.example.com/acme/app/pulls/101', 'acme/app', 101, ?)`,
			prereq.ID, now); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET repo = 'acme/app', branch = 'feat-prereq' WHERE id = ?`, r.session); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name     string
			in       RequestInput
			wantLink bool
		}{
			{
				name: "explicitly_linked_question_once_released",
				in: RequestInput{
					Kind:      RequestQuestion,
					Issue:     prereq.Key,
					Title:     "Confirm target cohort once " + prereq.Key + " is released",
					Questions: choiceQ(),
				},
				wantLink: true,
			},
			{
				name: "session_branch_post_merge_question",
				in: RequestInput{
					Kind:      RequestQuestion,
					Project:   r.p.Key,
					Title:     "After PR #101 merges, which cohort should we enable?",
					Questions: choiceQ(),
				},
			},
			{
				name: "active_verb_once_deploys_question",
				in: RequestInput{
					Kind:      RequestQuestion,
					Project:   r.p.Key,
					Title:     "Enable flag once " + prereq.Key + " deploys",
					Questions: choiceQ(),
				},
			},
			{
				name: "active_verb_when_ships_question",
				in: RequestInput{
					Kind:      RequestQuestion,
					Project:   r.p.Key,
					Title:     "Confirm cohort when " + prereq.Key + " ships",
					Questions: choiceQ(),
				},
			},
			{
				name: "active_verb_once_ships_question",
				in: RequestInput{
					Kind:      RequestQuestion,
					Project:   r.p.Key,
					Title:     "Which cohort once " + prereq.Key + " ships?",
					Questions: choiceQ(),
				},
			},
			{
				name: "active_verb_once_finishes_change",
				in: RequestInput{
					Kind:    RequestChange,
					Project: r.p.Key,
					Title:   "Enable flag once " + prereq.Key + " finishes",
					Files:   []RequestFileInput{{Path: "flags.yaml", BaseSHA: udiff.GitBlobSHA("a\n"), Base: "a\n", Content: "b\n"}},
				},
			},
		}

		var filed []*Request
		for _, tc := range cases {
			req, _, err := r.s.CreateRequest(r.ctx, r.agent, tc.in)
			if err != nil {
				t.Fatalf("%s: CreateRequest failed: %v", tc.name, err)
			}
			if !tc.wantLink && req.Issue != nil {
				t.Fatalf("%s: active-verb/post-merge title unexpectedly auto-linked issue %+v", tc.name, req.Issue)
			}
			filed = append(filed, req)
		}

		// Merge PR #101 AND mark prereq Done after requests were filed, then sweep.
		r.setClock(r.clockNow().Add(2 * time.Second))
		if _, err := r.s.db.W.Exec(`UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ? WHERE forge_id = ? AND repo = 'acme/app' AND number = 101`,
			r.s.nowMS(), r.s.nowMS(), forgeID); err != nil {
			t.Fatal(err)
		}
		doneSt := "Done"
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, prereq.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}
		r.s.Wait()
		r.s.CheckRequestWatches(r.ctx)

		for i, tc := range cases {
			req := filed[i]
			got, err := r.s.GetRequest(r.ctx, r.ana, req.Ref, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != RequestOpen {
				t.Fatalf("%s (%s): wrongly dismissed on PR merge/Done: state=%s note=%q", tc.name, req.Ref, got.State, got.Note)
			}
			if _, err := r.s.WithdrawRequest(r.ctx, supervisor, req.Ref, "pr merged"); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s (%s): wrongly moot-withdrawn on PR merge/Done: err=%v, want ErrForbidden", tc.name, req.Ref, err)
			}
		}

		// Sanity check: "when merging" (present participle bug description) is NOT treated as post-merge.
		if isPostCompletionOrPrereqTitle("CI fails when merging PR #101") {
			t.Fatal("present-participle bug title wrongly classified as post-completion")
		}
	})

	t.Run("6718.2_cross_project_private_issues_and_prs_never_leak", func(t *testing.T) {
		r := newReqEnv(t)

		// Shared project PUB where both admin and bob (non-admin editor) have access.
		// Private project SECRET where ONLY admin has access (bob and ana have none).
		pubKey, pubName := "PUB", "Public Shared"
		pubProj, err := r.s.CreateProject(r.ctx, r.admin, ProjectInput{Key: &pubKey, Name: &pubName})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.s.SetMember(r.ctx, r.admin, pubProj.Key, r.bob.User.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		if err := r.s.SetMember(r.ctx, r.admin, pubProj.Key, r.ana.User.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		secretKey, secretName := "SECRET", "Secret Private"
		secretProj, err := r.s.CreateProject(r.ctx, r.admin, ProjectInput{Key: &secretKey, Name: &secretName})
		if err != nil {
			t.Fatal(err)
		}

		f, err := r.s.CreateForge(r.ctx, r.admin, ForgeInput{
			Kind:    ptr("forgejo"),
			Name:    ptr("Test Forge 6718.2"),
			BaseURL: ptr("https://git.example.com"),
			Token:   ptr("tok"),
		})
		if err != nil {
			t.Fatal(err)
		}
		forgeID := f.ID
		now := r.s.nowMS()
		if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, sync_issues, created_at, hook_state) VALUES (?, ?, 'secret/repo', 0, ?, '')`, secretProj.ID, forgeID, now); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at)
			VALUES (?, 'secret/repo', 42, 'Secret PR', 'dev', 'https://git.example.com/secret/repo/pulls/42', 'main', 'feat-secret', 'abc', 'open', ?, ?)`,
			forgeID, now, now); err != nil {
			t.Fatal(err)
		}

		pubIss := r.issue(r.admin, IssueInput{Project: pubProj.Key, Title: "Shared task"})
		pubIssDup := r.issue(r.admin, IssueInput{Project: pubProj.Key, Title: "Shared task dup"})
		secretIss := r.issue(r.admin, IssueInput{Project: secretProj.Key, Title: "Private superseder"})
		doneSt := "Done"
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, secretIss.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}

		// Admin-owned agent session (with secret/repo branch) files requests in shared PUB.
		adminAg := agentActor(r.admin, "anthropic/claude-code")
		adminRes, err := r.s.SessionHook(r.ctx, adminAg, []HookEvent{hook("box", "admin-secret-sess", "SessionStart", func(h *HookEvent) {
			h.Repo = "secret/repo"
			h.Branch = "feat-secret"
		})})
		if err != nil {
			t.Fatal(err)
		}
		adminSessActor := *adminAg
		adminSessActor.Session = adminRes.Session
		adminOtherAg := agentActor(r.admin, "google/antigravity")

		// 1. Admin's open request in PUB linked to PUB-1 (which SECRET-1 will supersede).
		pubSupReq, _, err := r.s.CreateRequest(r.ctx, &adminSessActor, RequestInput{
			Kind:  RequestAction,
			Issue: pubIss.Key,
			Title: "Confirm shared rollout",
		})
		if err != nil {
			t.Fatal(err)
		}
		// 2. Admin's open request in PUB linked to PUB-2 (which will duplicate SECRET-1).
		pubDupReq, _, err := r.s.CreateRequest(r.ctx, &adminSessActor, RequestInput{
			Kind:  RequestAction,
			Issue: pubIssDup.Key,
			Title: "Confirm shared dup rollout",
		})
		if err != nil {
			t.Fatal(err)
		}
		// 3. Admin's open request in PUB naming secret/repo#42 in title.
		pubTitlePRReq, _, err := r.s.CreateRequest(r.ctx, &adminSessActor, RequestInput{
			Kind:    RequestAction,
			Project: pubProj.Key,
			Title:   "Close PR secret/repo#42",
		})
		if err != nil {
			t.Fatal(err)
		}
		// 4. Admin's open question in PUB from session on secret/repo branch.
		pubBranchQ, _, err := r.s.CreateRequest(r.ctx, &adminSessActor, RequestInput{
			Kind:      RequestQuestion,
			Project:   pubProj.Key,
			Title:     "Should we keep old config?",
			Questions: choiceQ(),
		})
		if err != nil {
			t.Fatal(err)
		}
		// 5. Non-admin ana's pre-ship action AND question in PUB linked to PUB-1
		// (where PUB-1 will be linked via external_links to secret/repo#42).
		anaAg := agentActor(r.ana, "anthropic/claude-code")
		anaOtherAg := agentActor(r.ana, "google/antigravity")
		anaPreShipReq, _, err := r.s.CreateRequest(r.ctx, anaAg, RequestInput{
			Kind:  RequestAction,
			Issue: pubIss.Key,
			Title: "Run wp ship for " + pubIss.Key,
		})
		if err != nil {
			t.Fatal(err)
		}
		anaLinkedQ, _, err := r.s.CreateRequest(r.ctx, anaAg, RequestInput{
			Kind:      RequestQuestion,
			Issue:     pubIss.Key,
			Title:     "Should we keep default timeout?",
			Questions: choiceQ(),
		})
		if err != nil {
			t.Fatal(err)
		}

		// Now advance clock, attach cross-project SECRET relations + external_link
		// to secret/repo#42, merge secret/repo#42, and end admin's session.
		r.setClock(r.clockNow().Add(2 * time.Second))
		later := r.s.nowMS()
		for _, rel := range []struct {
			src, dst int64
			kind     string
		}{
			{secretIss.ID, pubIss.ID, "supersedes"},
			{pubIssDup.ID, secretIss.ID, "duplicates"},
		} {
			if _, err := r.s.db.W.Exec(`INSERT INTO issue_relations(source_id, target_id, kind, created_at) VALUES (?, ?, ?, ?)`,
				rel.src, rel.dst, rel.kind, later); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.s.db.W.Exec(`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, created_at)
			VALUES (?, 'forgejo', 'pull', 'https://git.example.com/secret/repo/pulls/42', 'secret/repo', 42, ?)`,
			pubIss.ID, later); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ? WHERE forge_id = ? AND repo = 'secret/repo' AND number = 42`,
			later, later, forgeID); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET ended_at = ? WHERE id = ?`, later, adminRes.Session); err != nil {
			t.Fatal(err)
		}

		// Sweep must NOT dismiss ANY of these or leak SECRET / secret/repo#42 to bob or ana.
		r.s.CheckRequestWatches(r.ctx)
		allReqs := []*Request{pubSupReq, pubDupReq, pubTitlePRReq, pubBranchQ, anaPreShipReq, anaLinkedQ}
		for _, req := range allReqs {
			got, err := r.s.GetRequest(r.ctx, r.bob, req.Ref, 0)
			if err != nil {
				t.Fatalf("bob GetRequest(%s): %v", req.Ref, err)
			}
			if got.State != RequestOpen || strings.Contains(got.Note, "SECRET") || strings.Contains(got.Note, "secret/repo") || strings.Contains(got.Result.MootProof, "SECRET") || strings.Contains(got.Result.MootProof, "secret/repo") {
				t.Fatalf("sweep leaked private project state into %s: state=%s note=%q moot_proof=%q", req.Ref, got.State, got.Note, got.Result.MootProof)
			}
		}

		// Cross-agent moot withdrawal as admin's other agent (on PUB requests) and
		// ana's other agent (on anaPreShipReq / anaLinkedQ) must fail closed without leaking.
		for _, tc := range []struct {
			actor *Actor
			ref   string
		}{
			{adminOtherAg, pubSupReq.Ref},
			{adminOtherAg, pubDupReq.Ref},
			{adminOtherAg, pubTitlePRReq.Ref},
			{anaOtherAg, anaPreShipReq.Ref},
			{anaOtherAg, anaLinkedQ.Ref},
		} {
			if _, err := r.s.WithdrawRequest(r.ctx, tc.actor, tc.ref, "moot"); !errors.Is(err, ErrForbidden) {
				t.Fatalf("withdraw %s leaked private cross-project state: err=%v, want ErrForbidden", tc.ref, err)
			}
			got, err := r.s.GetRequest(r.ctx, r.bob, tc.ref, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != RequestOpen || strings.Contains(got.Note, "SECRET") || strings.Contains(got.Note, "secret/repo") || strings.Contains(got.Result.MootProof, "SECRET") || strings.Contains(got.Result.MootProof, "secret/repo") {
				t.Fatalf("%s leaked private project state after withdraw attempt: state=%s note=%q moot_proof=%q", tc.ref, got.State, got.Note, got.Result.MootProof)
			}
		}

		// Verify no audit_log entry in PUB mentions SECRET or secret/repo.
		var leakedAudit int
		if err := r.s.db.R.QueryRow(`SELECT count(*) FROM audit_log WHERE project_id = ? AND (detail LIKE '%SECRET%' OR detail LIKE '%secret/repo%')`, pubProj.ID).Scan(&leakedAudit); err != nil {
			t.Fatal(err)
		}
		if leakedAudit != 0 {
			t.Fatalf("PUB audit_log leaked private project identifiers in %d rows", leakedAudit)
		}
	})

	t.Run("6718.3_wget_flags_default_file_write_and_ansi_c_quoting", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")

		f, err := r.s.CreateForge(r.ctx, r.admin, ForgeInput{
			Kind:    ptr("forgejo"),
			Name:    ptr("Test Forge 6718.3"),
			BaseURL: ptr("https://git.example.com"),
			Token:   ptr("tok"),
		})
		if err != nil {
			t.Fatal(err)
		}
		forgeID := f.ID
		now := r.s.nowMS()
		if _, err := r.s.db.W.Exec(`INSERT OR IGNORE INTO project_repos(project_id, forge_id, repo, sync_issues, created_at, hook_state) VALUES (?, ?, 'acme/app', 0, ?, '')`, r.p.ID, forgeID, now); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at)
			VALUES (?, 'acme/app', 103, 'PR 103', 'dev', 'https://git.example.com/acme/app/pulls/103', 'main', 'feat-103', 'abc', 'open', ?, ?)`,
			forgeID, now, now); err != nil {
			t.Fatal(err)
		}
		iss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Shipped 6718.3"})

		unsafeCases := []struct {
			name string
			in   RequestInput
		}{
			{
				name: "wget_bg_then_output",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 103",
					Cells:   []CellInput{{Command: "wget -b -O /etc/app.conf https://api.example.com/103.md"}},
				},
			},
			{
				name: "wget_bg_cluster_output",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 103",
					Cells:   []CellInput{{Command: "wget -bO /etc/app.conf https://api.example.com/103.md"}},
				},
			},
			{
				name: "wget_recursive_prefix",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 103",
					Cells:   []CellInput{{Command: "wget -r -P /etc https://api.example.com/103.md"}},
				},
			},
			{
				name: "wget_adjust_ext_then_output",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 103",
					Cells:   []CellInput{{Command: "wget -E -O /etc/app.conf https://api.example.com/103.md"}},
				},
			},
			{
				name: "wget_default_writes_file",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 103",
					Cells:   []CellInput{{Command: "wget https://api.example.com/103.md"}},
				},
			},
			{
				name: "wget_stdout_plus_append_log",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 103",
					Cells:   []CellInput{{Command: "wget -O - -a /tmp/wget.log https://api.example.com/103.md"}},
				},
			},
			{
				name: "wget_stdout_plus_save_cookies",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 103",
					Cells:   []CellInput{{Command: "wget -O - --save-cookies /tmp/c https://api.example.com/103.md"}},
				},
			},
			{
				name: "ansi_c_quote_compound_preship",
				in: RequestInput{
					Kind:  RequestCommand,
					Issue: iss.Key,
					Title: "Run wp ship",
					Cells: []CellInput{{Command: `wp ship $'foo\'' ; make deploy-prod #'`}},
				},
			},
			{
				name: "ansi_c_quote_compound_curl",
				in: RequestInput{
					Kind:    RequestCommand,
					Project: r.p.Key,
					Title:   "Paste the failed CodeQL report for PR 103",
					Cells:   []CellInput{{Command: `curl -sS $'https://api.example.com/103.md\'' ; make deploy-prod #'`}},
				},
			},
		}

		var filed []*Request
		for _, tc := range unsafeCases {
			req, _, err := r.s.CreateRequest(r.ctx, r.agent, tc.in)
			if err != nil {
				t.Fatalf("%s: CreateRequest failed: %v", tc.name, err)
			}
			filed = append(filed, req)
		}

		r.setClock(r.clockNow().Add(2 * time.Second))
		doneSt := "Done"
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, iss.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ? WHERE forge_id = ? AND repo = 'acme/app' AND number = 103`,
			r.s.nowMS(), r.s.nowMS(), forgeID); err != nil {
			t.Fatal(err)
		}
		r.s.Wait()
		r.s.CheckRequestWatches(r.ctx)

		for i, tc := range unsafeCases {
			req := filed[i]
			if got, _ := r.s.GetRequest(r.ctx, r.ana, req.Ref, 0); got.State != RequestOpen {
				t.Fatalf("%s (%s): wrongly auto-dismissed: state=%s note=%q", tc.name, req.Ref, got.State, got.Note)
			}
			if _, err := r.s.WithdrawRequest(r.ctx, supervisor, req.Ref, "done/merged"); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s (%s): wrongly moot-withdrawn: err=%v, want ErrForbidden", tc.name, req.Ref, err)
			}
			tc2 := tc.in
			tc2.Body = "after merge: " + tc.name
			if _, _, err := r.s.CreateRequest(r.ctx, r.agent, tc2); err != nil {
				t.Fatalf("%s: wrongly rejected at filing after merge: %v", tc.name, err)
			}
		}

		// Positive check: stdout-only wget (-O - and -qO-) IS recognized as read-only diagnostic.
		for _, cmd := range []string{
			"wget -O - https://api.example.com/103.md",
			"wget -qO- https://api.example.com/103.md",
			"wget --quiet --output-document=- https://api.example.com/103.md",
		} {
			if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
				Kind:    RequestCommand,
				Project: r.p.Key,
				Title:   "Paste the failed CodeQL report for PR 103",
				Cells:   []CellInput{{Command: cmd}},
			}); !IsInvalid(err) || !strings.Contains(err.Error(), "already merged") {
				t.Fatalf("stdout-only %q: err=%v, want invalid already merged", cmd, err)
			}
		}
	})

	t.Run("6718.4_audit_mark_single_dash_long_flags", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")
		seedAuditFinding(t, r.env, r.p.ID, 650, 1, "rejected")
		seedAuditFinding(t, r.env, r.p.ID, 650, 2, "open")

		// Missing verdict with Go single-dash -message rejected must NOT be treated as settled.
		noVerdict, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:    RequestCommand,
			Project: r.p.Key,
			Title:   "Run audit command",
			Cells:   []CellInput{{Command: `wp audit mark 650.1 -message rejected`}},
		})
		if err != nil {
			t.Fatalf("single-dash -message without verdict wrongly rejected at filing: %v", err)
		}
		r.s.CheckRequestWatches(r.ctx)
		if got, _ := r.s.GetRequest(r.ctx, r.ana, noVerdict.Ref, 0); got.State != RequestOpen {
			t.Fatalf("single-dash -message without verdict wrongly auto-dismissed: state=%s note=%q", got.State, got.Note)
		}

		// Single-dash -message with decimal "Go 1.24" must NOT extract phantom finding 1.24,
		// including when the default "Run: wp audit mark ..." title carries the command.
		for _, tc := range []struct {
			title string
			cmd   string
		}{
			{"Reject 650.1", `wp audit mark 650.1 rejected -message "Go 1.24 false positive"`},
			{`Run: wp audit mark 650.1 rejected -message "Go 1.24 false positive"`, `wp audit mark 650.1 rejected -message "Go 1.24 false positive"`},
			{"Reject 650.1", `wp audit mark 650.1 rejected -evidence "Go 1.24 false positive" -issue WP-1`},
		} {
			if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
				Kind:    RequestCommand,
				Project: r.p.Key,
				Title:   tc.title,
				Cells:   []CellInput{{Command: tc.cmd}},
			}); !IsInvalid(err) || !strings.Contains(err.Error(), "already decided") {
				t.Fatalf("single-dash flag %q (%q): err=%v, want invalid already decided", tc.cmd, tc.title, err)
			}
		}

		// Sweep & cross-agent withdrawal also work cleanly once 650.2 settles.
		reqSingleDash, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:    RequestCommand,
			Project: r.p.Key,
			Title:   `Run: wp audit mark 650.2 rejected -message "Go 1.24 false positive"`,
			Cells:   []CellInput{{Command: `wp audit mark 650.2 rejected -message "Go 1.24 false positive"`}},
		})
		if err != nil {
			t.Fatal(err)
		}
		r.setClock(r.clockNow().Add(2 * time.Second))
		if _, err := r.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'rejected', decided_at = ? WHERE audit_id = 650 AND ordinal = 2`, r.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		gotW, err := r.s.WithdrawRequest(r.ctx, supervisor, reqSingleDash.Ref, "650.2 already rejected")
		if err != nil || gotW.State != RequestWithdrawn || gotW.Result.MootPredicate != MootAuditFindingsDecided {
			t.Fatalf("withdraw single-dash -message command failed: err=%v got=%+v", err, gotW)
		}
	})
}
