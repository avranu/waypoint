package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

// WP-2856: filing-time duplicate coalescing across command/action/change and
// rejection of objectively moot or unrunnable requests based strictly on
// authoritative server state and structural paths (no prose-title auto-linking).
func TestFilingTimeCoalescingAndMootRejectionWP2856(t *testing.T) {
	r := newReqEnv(t)
	iss1 := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "First task"})

	// 1. Naming an issue key in a prose title does NOT silently auto-link issue_id.
	unlinked, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Title: "Configure webhook once " + iss1.Key + " deploys",
	})
	if err != nil || !created || unlinked.Issue != nil {
		t.Fatalf("prose title should not silently auto-link: issue=%+v created=%v err=%v", unlinked.Issue, created, err)
	}

	// 2. Duplicate coalescing for command, action, and change (with Force override).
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

	// Action dedup coalesces identical normalized title+body+cells; differing
	// non-empty bodies stay separate.
	b1, newB1, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{Kind: RequestAction, Title: "Rotate API key", Body: "For staging"})
	if err != nil || !newB1 {
		t.Fatalf("b1: %v", err)
	}
	b1Dup, newB1Dup, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{Kind: RequestAction, Title: "Rotate API key!", Body: "For staging"})
	if err != nil || newB1Dup || b1Dup.ID != b1.ID {
		t.Fatalf("identical action should coalesce into b1(%d): id=%d new=%v err=%v", b1.ID, b1Dup.ID, newB1Dup, err)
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

	// 4. Explicitly linked cancelled issue rejects filing (unless Force=true).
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
		Issue: cancelIss.Key,
		Title: "Settle plan stage",
	}); !IsInvalid(err) {
		t.Fatalf("request for cancelled issue: err=%v, want invalid", err)
	}
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Issue: cancelIss.Key,
		Title: "Settle plan stage",
		Force: true,
	}); err != nil {
		t.Fatalf("forced request for cancelled issue failed: %v", err)
	}

	// 5. Explicitly linked issue superseded by a Done issue rejects filing.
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
		Title: "Switch settings for old approach",
	}); !IsInvalid(err) || !strings.Contains(err.Error(), "superseded") {
		t.Fatalf("request for superseded issue: err=%v, want invalid", err)
	}

	// 6. Post-deploy action on Done issue is allowed.
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestAction,
		Issue: newIss.Key,
		Title: "Rotate prod token after rollout",
	}); err != nil {
		t.Fatalf("post-deploy action on Done issue should succeed: %v", err)
	}
}

// WP-2856: event-time and sweeper auto-close for exit-0 commands, superseded
// explicitly linked issues, and ended ephemeral runner-worktree commands.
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
		// Audit log records request.ran with explicit actor and detail.
		var count int
		var actorCol, detail string
		if err := r.s.db.R.QueryRow(`SELECT count(*), coalesce(max(actor), ''), coalesce(max(detail), '') FROM audit_log WHERE action = 'request.ran' AND target_id = ?`, q.ID).
			Scan(&count, &actorCol, &detail); err != nil {
			t.Fatal(err)
		}
		if count != 1 || actorCol == "" || !strings.Contains(detail, "exited 0") {
			t.Fatalf("request.ran audit_log: count=%d actor=%q detail=%q, want 1 row with actor and detail", count, actorCol, detail)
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

	t.Run("superseded_and_ephemeral_worktree_auto_close", func(t *testing.T) {
		be := newBabysitEnv(t)
		_ = be.open()

		// Superseded explicitly linked issue auto-closes immediately on Relate(supersedes) event.
		oldIss := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Old task"})
		repIss := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Replacement task"})
		doneSt := "Done"
		if _, err := be.s.UpdateIssue(be.ctx, be.admin, repIss.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}
		supReq := be.ask(RequestInput{Kind: RequestAction, Issue: oldIss.Key, Title: "Switch config for old task"})
		if _, err := be.s.Relate(be.ctx, be.admin, repIss.Key, RelationInput{Kind: "supersedes", Issue: oldIss.Key}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if got := be.request(supReq.ID); got.State != RequestDismissed || !strings.Contains(got.Note, "superseded") {
			t.Fatalf("superseded issue request: state=%s note=%q", got.State, got.Note)
		}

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
// objectively moot requests of any kind with a mandatory reason, server-verified
// mootness proof, event metadata, and audit logging — while active non-moot
// requests, restricted tokens, person-filed requests, and DecideRequest remain
// strictly forbidden.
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
	// Restricted token, MCP, and other user's admin stay forbidden.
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

	// 2. exact_duplicate: withdrawing duplicate leaves the sole remaining copy protected.
	dup1 := r.ask(RequestInput{Kind: RequestAction, Title: "Rotate production TLS cert"})
	dup2, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{Kind: RequestAction, Title: "Rotate production TLS cert", Force: true})
	if err != nil {
		t.Fatal(err)
	}
	gotDup, err := r.s.WithdrawRequest(r.ctx, supervisor, dup2.Ref, "Duplicate of "+dup1.Ref)
	if err != nil || gotDup.Result.MootPredicate != MootExactDuplicate {
		t.Fatalf("withdraw duplicate action: err=%v result=%+v", err, gotDup)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, dup1.Ref, "Trying to silence the remaining copy"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("withdrew last remaining copy: err=%v, want ErrForbidden", err)
	}

	// 3. pr_closed_or_merged on ended session: code-scoped RequestChange is
	// objectively moot when branch PR merges, while RequestAction requires
	// competence + cross-family assessment.
	prAct := r.ask(RequestInput{Kind: RequestAction, Title: "Follow-up ops action for branch"})
	prChg := r.ask(RequestInput{
		Kind:  RequestChange,
		Title: "Patch workflow for branch",
		Files: []RequestFileInput{{Path: "AGENTS.md", BaseSHA: udiff.GitBlobSHA("x\n"), Base: "x\n", Content: "y\n"}},
	})
	var forgeID int64
	if err := r.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
		f, ferr := r.s.CreateForge(r.ctx, r.admin, ForgeInput{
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
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET ended_at = ? WHERE id = ?`, now+1500, r.session); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, prAct.Ref, "PR merged"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unranked agent withdrew action on merged PR without assessor: err=%v, want ErrForbidden", err)
	}
	gotChg, err := r.s.WithdrawRequest(r.ctx, supervisor, prChg.Ref, "PR me/app#615 already merged")
	if err != nil || gotChg.Result.MootPredicate != MootPRClosedOrMerged {
		t.Fatalf("withdraw merged-PR change: err=%v result=%+v", err, gotChg)
	}

	// 4. issue_closed (Won't Do): objective mootness works across ALL request kinds
	// (including env-vouch), while live active env-vouch and waypoint/ requests
	// remain forbidden for an unknown-model agent.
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

	// 5. issue_superseded: action on an explicitly linked issue superseded by a Done issue.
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

	// 6. ephemeral_worktree_gone: command from ended runner job worktree with no runnable checkout.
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

// WP-2858 (#7947): request kind and original-agent identity do NOT block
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

	// 1. Sonnet (low) files LIVE requests of EVERY kind (command, change,
	// permission, env-vouch) — Opus (high) withdraws ALL of them with a solid
	// assessed reason.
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
	// while Opus-high succeeds with a solid assessed reason.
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
	// (even with the SAME agent name "anthropic/claude-code" in a different session);
	// Sonnet-high blocked against Opus-high.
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
	// assessor ALL block even Opus-high.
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
	if cur, err := r.s.GetRequest(r.ctx, r.ana, reqBySonnetHigh.Ref, 0); err != nil || cur.State != RequestOpen {
		t.Fatalf("rejected withdrawals mutated request: state=%v err=%v", cur, err)
	}

	// 5. Person-filed request stays person-only even for Opus-high + approving cross-family assessor.
	assessorModel.Store("gemini-4-neon")
	personAsk, _, err := r.s.CreateRequest(r.ctx, r.ana, RequestInput{Kind: RequestAction, Project: r.p.Key, Title: "Personal prod checklist"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, opusHigh, personAsk.Ref, "Trying to withdraw human reminder"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("opus-high withdrew person-filed request: err=%v, want ErrForbidden", err)
	}

	// 6. Agent session with empty AgentName (WAYPOINT_AGENT=none inside an agent
	// session) must NOT short-circuit isSameRequestAsker.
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

	// 8. In-process waypoint/babysit and automation/<name> (TokenID == 0) CAN
	// withdraw their own requests, while token-backed spoofs and mismatched
	// automations cannot, and minting tokens with reserved prefixes is rejected.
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

	autoOwner := &Actor{User: r.ana.User, Automation: &AutomationRef{ID: 1, Name: "Ask"}, Agent: "automation/Ask"}
	autoReq, _, err := r.s.CreateRequest(r.ctx, autoOwner, RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Title:     "Ship today?",
		Questions: choiceQ(),
		ToolUseID: "auto:1:ask:0:0:0",
	})
	if err != nil {
		t.Fatal(err)
	}
	otherAuto := &Actor{User: r.ana.User, Automation: &AutomationRef{ID: 2, Name: "Other"}, Agent: "automation/Ask"}
	if _, err := r.s.WithdrawRequest(r.ctx, otherAuto, autoReq.Ref, "wrong automation"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("mismatched automation withdrew ask_person request: err=%v, want ErrForbidden", err)
	}
	spoofAutoTok := &Actor{User: r.ana.User, TokenID: 43, Automation: &AutomationRef{ID: 1, Name: "Ask"}, Agent: "automation/Ask"}
	if _, err := r.s.WithdrawRequest(r.ctx, spoofAutoTok, autoReq.Ref, "token spoof"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("token-backed automation actor withdrew ask_person request: err=%v, want ErrForbidden", err)
	}
	if gotAuto, err := r.s.WithdrawRequest(r.ctx, autoOwner, autoReq.Ref, "Nobody answered in time."); err != nil || gotAuto.State != RequestWithdrawn {
		t.Fatalf("in-process automation failed to withdraw its own ask_person request: err=%v got=%+v", err, gotAuto)
	}

	for _, bad := range []string{"waypoint/babysit", "Waypoint/Evil", "automation/bot"} {
		if _, _, err := r.s.CreateToken(r.ctx, r.ana, TokenSpec{Name: "bad-" + bad, Agent: bad}); !IsInvalid(err) {
			t.Fatalf("CreateToken(%q): err=%v, want invalid", bad, err)
		}
	}
}

// TestRegressionsWP2856AndWP2858 covers security, visibility, dedup scoping,
// competence-bar, and TOCTOU invariants verified across review rounds.
func TestRegressionsWP2856AndWP2858(t *testing.T) {
	t.Run("dedup_machine_repo_cwd_and_snoozed", func(t *testing.T) {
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

		// 1. RequestAction respects machine and repo.
		sHostA := makeSess("act-hosta", "hostA", "acme/app", "/srv/app")
		sHostB := makeSess("act-hostb", "hostB", "acme/app", "/srv/app")
		sOtherRepo := makeSess("act-repo", "hostA", "acme/other", "/srv/app")
		act1, new1, err := r.s.CreateRequest(r.ctx, sHostA, RequestInput{Kind: RequestAction, Project: r.p.Key, Title: "Restart nginx", Cells: []CellInput{{Command: "sudo systemctl restart nginx"}}})
		if err != nil || !new1 {
			t.Fatalf("act1: new=%v err=%v", new1, err)
		}
		act2, new2, err := r.s.CreateRequest(r.ctx, sHostB, RequestInput{Kind: RequestAction, Project: r.p.Key, Title: "Restart nginx", Cells: []CellInput{{Command: "sudo systemctl restart nginx"}}})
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

		// 2. RequestCommand respects effective session cwd when cell Dir is empty.
		sessWeb := makeSess("cmd-web", "hostA", "acme/app", "/srv/app/web")
		sessAPI := makeSess("cmd-api", "hostA", "acme/app", "/srv/app/api")
		cmdWeb, newWeb, err := r.s.CreateRequest(r.ctx, sessWeb, RequestInput{Kind: RequestCommand, Project: r.p.Key, Title: "Run: make test", Cells: []CellInput{{Command: "make test"}}})
		if err != nil || !newWeb {
			t.Fatalf("cmdWeb: new=%v err=%v", newWeb, err)
		}
		cmdAPI, newAPI, err := r.s.CreateRequest(r.ctx, sessAPI, RequestInput{Kind: RequestCommand, Project: r.p.Key, Title: "Run: make test", Cells: []CellInput{{Command: "make test"}}})
		if err != nil || !newAPI || cmdAPI.ID == cmdWeb.ID {
			t.Fatalf("command in different session cwd coalesced: id=%d new=%v err=%v", cmdAPI.ID, newAPI, err)
		}

		// 3. RequestChange respects worktree cwd on same machine/repo.
		sWT1 := makeSess("chg-wt1", "hostB", "acme/app", "/srv/app-wt1")
		sWT2 := makeSess("chg-wt2", "hostB", "acme/app", "/srv/app-wt2")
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

		// 4. Snoozed requests are excluded from dedup and exact_duplicate on ALL kinds.
		until := r.clockNow().Add(2 * time.Hour)
		cmdS, _, err := r.s.CreateRequest(r.ctx, sHostA, RequestInput{Kind: RequestCommand, Project: r.p.Key, Title: "Run: make check-prod", Cells: []CellInput{{Command: "make check-prod"}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.SnoozeRequest(r.ctx, r.ana, cmdS.Ref, &until); err != nil {
			t.Fatal(err)
		}
		cmdVis, newCmdVis, err := r.s.CreateRequest(r.ctx, sHostA, RequestInput{Kind: RequestCommand, Project: r.p.Key, Title: "Run: make check-prod", Cells: []CellInput{{Command: "make check-prod"}}})
		if err != nil || !newCmdVis || cmdVis.ID == cmdS.ID {
			t.Fatalf("command coalesced into snoozed row: id=%d new=%v err=%v", cmdVis.ID, newCmdVis, err)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, supervisor, cmdVis.Ref, "only other copy is snoozed"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("visible command withdrawn as duplicate of snoozed copy: err=%v, want ErrForbidden", err)
		}

		if _, err := r.s.SnoozeRequest(r.ctx, r.ana, act1.Ref, &until); err != nil {
			t.Fatal(err)
		}
		actVis, newActVis, err := r.s.CreateRequest(r.ctx, sHostA, RequestInput{Kind: RequestAction, Project: r.p.Key, Title: "Restart nginx", Cells: []CellInput{{Command: "sudo systemctl restart nginx"}}})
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

	t.Run("forced_post_supersession_and_ephemeral_no_runner_session_end", func(t *testing.T) {
		r := newReqEnv(t)
		supervisor := agentActor(r.ana, "google/antigravity")

		// Forced (--new) request filed AFTER supersession stays open across sweeps.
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

		// Ephemeral runner worktree with NO registered runner closes on SessionEnd.
		ephemDir := "/home/u/.cache/waypoint/runner/work/job999-12345"
		ag := agentActor(r.ana, "anthropic/claude-code")
		res, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("gone-runner-host", "ephem-norunner", "SessionStart", func(h *HookEvent) {
			h.Repo, h.Cwd = "me/app", ephemDir
		})})
		if err != nil {
			t.Fatal(err)
		}
		noRunnerSess := *ag
		noRunnerSess.Session = res.Session
		ephemCmd, _, err := r.s.CreateRequest(r.ctx, &noRunnerSess, RequestInput{
			Kind:  RequestCommand,
			Title: "Run build in job worktree",
			Cells: []CellInput{{Command: "make build"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("gone-runner-host", "ephem-norunner", "SessionEnd", func(h *HookEvent) {
			h.Cwd = ephemDir
		})}); err != nil {
			t.Fatal(err)
		}
		r.s.Wait()
		if got, err := r.s.GetRequest(r.ctx, r.ana, ephemCmd.Ref, 0); err != nil || got.State != RequestDismissed {
			t.Fatalf("ephemeral runner worktree command without runner did not auto-close on SessionEnd: state=%v err=%v", got, err)
		}
	})

	t.Run("agent_shell_WAYPOINT_AGENT_none_cannot_bypass_withdrawal_gates", func(t *testing.T) {
		r := newReqEnv(t)
		opusAg := agentActor(r.ana, "anthropic/claude-code")
		res, err := r.s.SessionHook(r.ctx, opusAg, []HookEvent{hook("box", "opus-shell-1", "SessionStart", func(h *HookEvent) {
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
		if got, err := r.s.WithdrawRequest(r.ctx, r.ana, cmdReq.Ref, ""); err != nil || got.State != RequestWithdrawn {
			t.Fatalf("direct human withdraw failed: err=%v got=%+v", err, got)
		}
	})

	t.Run("runnable_post_deploy_command_from_runner_job_worktree_stays_open", func(t *testing.T) {
		be := newBabysitEnv(t)
		_ = be.open()
		const jobWT = "/home/u/.cache/waypoint/runner/work/job777-9999"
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

	t.Run("filer_shadowing_chain_fallback_and_server_assessor_bar", func(t *testing.T) {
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

		fableWithUnknown := makeSession("fable-unk", "anthropic/claude-code", "unknown", "high", "claude-fable-5-2")
		opusWithUnranked := makeSession("opus-unr", "anthropic/claude-code", "opencode/muse-spark-1.3", "high", "claude-opus-5-5")
		neonMed := makeSession("neon-med", "google/antigravity", "gemini-4-neon", "medium")
		opusHigh := makeSession("opus-hi", "anthropic/claude-code", "claude-opus-5-5", "high")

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
		if _, err := r.s.WithdrawRequest(r.ctx, neonMed, reqFable.Ref, "Trying to withdraw fable request"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("tier-3 withdrawer bypassed Tier 4 Fable shadowed by unknown: err=%v, want ErrForbidden", err)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, opusHigh, reqFable.Ref, "Trying to withdraw fable request"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("tier-3 opus bypassed Tier 4 Fable shadowed by unknown: err=%v, want ErrForbidden", err)
		}

		reqOpus, _, err := r.s.CreateRequest(r.ctx, opusWithUnranked, RequestInput{Kind: RequestAction, Title: "Opus high decision"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, neonMed, reqOpus.Ref, "Trying to withdraw opus-high with medium effort"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("medium-effort neon bypassed Opus-high shadowed by unranked model: err=%v, want ErrForbidden", err)
		}

		// Fallback from ineligible review chain to task_safety flagship cross-family assessor succeeds.
		gotFallback, err := r.s.WithdrawRequest(r.ctx, opusHigh, reqOpus.Ref, "Superseded by finalized design note WP-ADR172.")
		if err != nil || gotFallback.State != RequestWithdrawn || gotFallback.Result.WithdrawalAssessor != "gemini-4-neon" {
			t.Fatalf("fallback to task_safety failed: err=%v got=%+v", err, gotFallback)
		}

		// Server-filed waypoint/ request linked to a Tier 2 session still requires Flagship+ assessor.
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
		assessorModel.Store("grok-4.7")
		if err := r.s.SetAITask(r.ctx, r.admin, "review", prov.ID, "grok-4.7", nil); err != nil {
			t.Fatal(err)
		}
		if err := r.s.SetAITask(r.ctx, r.admin, "task_safety", prov.ID, "grok-4.7", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.WithdrawRequest(r.ctx, opusHigh, wpReq.Ref, "Solid reason to clear server hold"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("Tier 2 assessor approved withdrawal of server-filed waypoint/ request: err=%v, want ErrForbidden", err)
		}
		assessorModel.Store("gemini-4-neon")
		if err := r.s.SetAITask(r.ctx, r.admin, "task_safety", prov.ID, "gemini-4-neon", nil); err != nil {
			t.Fatal(err)
		}
		if gotWP, err := r.s.WithdrawRequest(r.ctx, opusHigh, wpReq.Ref, "Solid reason to clear server hold"); err != nil || gotWP.State != RequestWithdrawn {
			t.Fatalf("flagship assessor failed to approve server-filed withdrawal: err=%v got=%+v", err, gotWP)
		}
	})

	t.Run("free_model_filer_gateway_tier2_assessor_succeeds", func(t *testing.T) {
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
		got, err := r.s.WithdrawRequest(r.ctx, opusHigh, req.Ref, "Legacy staging worker was removed in PR #910; restarting it is a no-op.")
		if err != nil {
			t.Fatalf("withdraw free-model request with Tier 2 assessor failed: %v", err)
		}
		if got.State != RequestWithdrawn || got.Result.WithdrawalAssessor != "grok-4.7" {
			t.Fatalf("withdrawn result = %+v, want withdrawn by grok-4.7", got.Result)
		}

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

	t.Run("moot_sweep_excludes_automation_and_case_insensitive_waypoint", func(t *testing.T) {
		r := newReqEnv(t)
		oldIss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Old server-watched task"})
		repIss := r.issue(r.admin, IssueInput{Project: r.p.Key, Title: "Replacement task"})
		doneSt := "Done"
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, repIss.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}

		autoReq, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "automation/nightly"}, RequestInput{
			Kind:  RequestAction,
			Issue: oldIss.Key,
			Title: "Server automation action",
		})
		if err != nil {
			t.Fatal(err)
		}
		wpUpperReq, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "Waypoint/babysit"}, RequestInput{
			Kind:  RequestAction,
			Issue: oldIss.Key,
			Title: "Server babysit action",
		})
		if err != nil {
			t.Fatal(err)
		}

		r.setClock(r.clockNow().Add(2 * time.Second))
		if _, err := r.s.Relate(r.ctx, r.admin, repIss.Key, RelationInput{Kind: "supersedes", Issue: oldIss.Key}); err != nil {
			t.Fatal(err)
		}
		r.s.Wait()
		r.s.CheckRequestWatches(r.ctx)

		for _, ref := range []string{autoReq.Ref, wpUpperReq.Ref} {
			if got, _ := r.s.GetRequest(r.ctx, r.ana, ref, 0); got.State != RequestOpen {
				t.Fatalf("server-owned request %s wrongly dismissed by moot sweep: state=%s note=%q", ref, got.State, got.Note)
			}
		}
	})

	t.Run("private_and_draft_issues_and_prs_never_leak", func(t *testing.T) {
		r := newReqEnv(t)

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
			Name:    ptr("Test Forge Private"),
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
		draftSup := r.issue(r.admin, IssueInput{Project: pubProj.Key, Title: "Draft superseder", Draft: true})
		doneSt := "Done"
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, secretIss.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.UpdateIssue(r.ctx, r.admin, draftSup.Key, IssuePatch{Status: &doneSt}); err != nil {
			t.Fatal(err)
		}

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

		pubSupReq, _, err := r.s.CreateRequest(r.ctx, &adminSessActor, RequestInput{
			Kind:  RequestAction,
			Issue: pubIss.Key,
			Title: "Confirm shared rollout",
		})
		if err != nil {
			t.Fatal(err)
		}
		pubDupReq, _, err := r.s.CreateRequest(r.ctx, &adminSessActor, RequestInput{
			Kind:  RequestAction,
			Issue: pubIssDup.Key,
			Title: "Confirm shared dup rollout",
		})
		if err != nil {
			t.Fatal(err)
		}
		pubBranchQ, _, err := r.s.CreateRequest(r.ctx, &adminSessActor, RequestInput{
			Kind:      RequestQuestion,
			Project:   pubProj.Key,
			Title:     "Should we keep old config?",
			Questions: choiceQ(),
		})
		if err != nil {
			t.Fatal(err)
		}
		anaAg := agentActor(r.ana, "anthropic/claude-code")
		anaOtherAg := agentActor(r.ana, "google/antigravity")
		anaLinkedQ, _, err := r.s.CreateRequest(r.ctx, anaAg, RequestInput{
			Kind:      RequestQuestion,
			Issue:     pubIss.Key,
			Title:     "Should we keep default timeout?",
			Questions: choiceQ(),
		})
		if err != nil {
			t.Fatal(err)
		}

		// Attach cross-project SECRET + draft relations and external_link to secret/repo#42.
		r.setClock(r.clockNow().Add(2 * time.Second))
		later := r.s.nowMS()
		for _, rel := range []struct {
			src, dst int64
			kind     string
		}{
			{secretIss.ID, pubIss.ID, "supersedes"},
			{draftSup.ID, pubIss.ID, "supersedes"},
			{pubIssDup.ID, secretIss.ID, "duplicates"},
			{pubIssDup.ID, draftSup.ID, "duplicates"},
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

		// Filing on pubIss must NOT reject or leak SECRET-1 / draft key.
		if _, _, err := r.s.CreateRequest(r.ctx, anaAg, RequestInput{
			Kind:  RequestAction,
			Issue: pubIss.Key,
			Title: "Follow-up rollout check",
		}); err != nil {
			t.Fatalf("filing on pubIss leaked hidden superseder: %v", err)
		}

		// Sweep must NOT dismiss any of these or leak SECRET / draft / secret/repo#42.
		r.s.CheckRequestWatches(r.ctx)
		allReqs := []*Request{pubSupReq, pubDupReq, pubBranchQ, anaLinkedQ}
		for _, req := range allReqs {
			got, err := r.s.GetRequest(r.ctx, r.bob, req.Ref, 0)
			if err != nil {
				t.Fatalf("bob GetRequest(%s): %v", req.Ref, err)
			}
			if got.State != RequestOpen || strings.Contains(got.Note, "SECRET") || strings.Contains(got.Note, draftSup.Key) || strings.Contains(got.Note, "secret/repo") || strings.Contains(got.Result.MootProof, "SECRET") || strings.Contains(got.Result.MootProof, "secret/repo") {
				t.Fatalf("sweep leaked private/draft state into %s: state=%s note=%q moot_proof=%q", req.Ref, got.State, got.Note, got.Result.MootProof)
			}
		}

		// Cross-agent moot withdrawal must fail closed without leaking.
		for _, tc := range []struct {
			actor *Actor
			ref   string
		}{
			{adminOtherAg, pubSupReq.Ref},
			{adminOtherAg, pubDupReq.Ref},
			{anaOtherAg, anaLinkedQ.Ref},
		} {
			if _, err := r.s.WithdrawRequest(r.ctx, tc.actor, tc.ref, "moot"); !errors.Is(err, ErrForbidden) {
				t.Fatalf("withdraw %s leaked private cross-project state: err=%v, want ErrForbidden", tc.ref, err)
			}
		}

		var leakedAudit int
		if err := r.s.db.R.QueryRow(`SELECT count(*) FROM audit_log WHERE project_id = ? AND (detail LIKE '%SECRET%' OR detail LIKE '%secret/repo%')`, pubProj.ID).Scan(&leakedAudit); err != nil {
			t.Fatal(err)
		}
		if leakedAudit != 0 {
			t.Fatalf("PUB audit_log leaked private project identifiers in %d rows", leakedAudit)
		}
	})
}

type failSelectQueryer struct {
	queryer
	match string
	err   error
}

func (f failSelectQueryer) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, f.match) {
		return nil, f.err
	}
	return f.queryer.QueryContext(ctx, query, args...)
}

// c12318: transient DB or context errors during runner/checkout lookup in the
// ephemeral-worktree mootness predicate must propagate/fail closed instead of
// being treated as proof that no runnable checkout exists.
func TestEphemeralWorktreeMootTransientErrorsFailClosed(t *testing.T) {
	r := newReqEnv(t)
	supervisor := agentActor(r.ana, "google/antigravity")
	rn := r.env.runner(r.ana, "jobbox-err", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/srv/repos", "/srv/other"}
	})
	r.checkout("jobbox-err", "/srv/repos/app", "/srv/repos/app", "acme/app")

	jobAg := agentActor(r.ana, "anthropic/claude-code")
	jRes, err := r.s.SessionHook(r.ctx, jobAg, []HookEvent{hook("jobbox-err", "ephem-err-1", "SessionStart", func(h *HookEvent) {
		h.Cwd, h.Repo, h.Branch, h.Worktree = jobWorktree, "acme/app", "feat-ephem-err", true
	})})
	if err != nil {
		t.Fatal(err)
	}
	jActor := *jobAg
	jActor.Session = jRes.Session
	ephemCmd, _, err := r.s.CreateRequest(r.ctx, &jActor, RequestInput{
		Kind:  RequestCommand,
		Title: "Run tests in runnable checkout",
		Cells: []CellInput{{Command: "make test"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.SessionHook(r.ctx, jobAg, []HookEvent{hook("jobbox-err", "ephem-err-1", "SessionEnd", func(h *HookEvent) {
		h.Cwd = jobWorktree
	})}); err != nil {
		t.Fatal(err)
	}

	// Baseline: command has a runnable checkout (/srv/repos/app), so it is NOT moot.
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, ephemCmd.Ref, "trying to withdraw runnable cmd"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("baseline withdraw runnable cmd: err=%v, want ErrForbidden", err)
	}

	// 1. Transient DB error looking up runners must fail WithdrawRequest and
	// leave the request open during CheckRequestWatches.
	t.Run("runner lookup DB error fails closed", func(t *testing.T) {
		if _, err := r.s.db.W.Exec(`ALTER TABLE runners RENAME TO runners_tmp_err`); err != nil {
			t.Fatal(err)
		}
		restored := false
		restore := func() {
			if !restored {
				restored = true
				_, _ = r.s.db.W.Exec(`ALTER TABLE runners_tmp_err RENAME TO runners`)
			}
		}
		t.Cleanup(restore)

		if got, err := r.s.WithdrawRequest(r.ctx, supervisor, ephemCmd.Ref, "db glitch"); err == nil {
			t.Fatalf("WithdrawRequest succeeded during runners DB error: state=%s result=%+v", got.State, got.Result)
		} else if errors.Is(err, ErrForbidden) {
			t.Fatalf("WithdrawRequest swallowed runners DB error as ErrForbidden: %v", err)
		}

		r.s.CheckRequestWatches(r.ctx)
		restore()

		got, err := r.s.GetRequest(r.ctx, r.ana, ephemCmd.Ref, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != RequestOpen {
			t.Fatalf("request closed during runners DB error: state=%s note=%q", got.State, got.Note)
		}
	})

	// 2. Cancelled context during allowedCheckout must propagate context.Canceled
	// instead of returning a no-checkout validation error.
	t.Run("cancelled context propagates from commandDirOn", func(t *testing.T) {
		cctx, cancel := context.WithCancel(r.ctx)
		cancel()
		if _, err := r.s.commandDirOn(cctx, r.ana.ID(), rn, jobWorktree, "acme/app"); !errors.Is(err, context.Canceled) {
			t.Fatalf("commandDirOn(canceled) err = %v, want context.Canceled", err)
		}
	})

	// 3. Transient DB error inside allowedCheckout must propagate from
	// evaluateObjectiveMootnessTx and return empty from staleMootNote.
	t.Run("allowedCheckout DB error fails closed", func(t *testing.T) {
		transientErr := errors.New("transient sqlite timeout")
		fq := failSelectQueryer{queryer: r.s.db.R, match: "SELECT root FROM agent_sessions", err: transientErr}
		req, err := r.s.loadRequestsQ(r.ctx, r.s.db.R, r.ana, ephemCmd.ID)
		if err != nil {
			t.Fatal(err)
		}
		moot, err := r.s.evaluateObjectiveMootnessTx(r.ctx, fq, supervisor, req, r.s.nowMS())
		if moot != nil || !errors.Is(err, transientErr) {
			t.Fatalf("evaluateObjectiveMootnessTx(allowedCheckout err) = (%+v, %v), want (nil, %v)", moot, err, transientErr)
		}
		if note := r.s.staleMootNote(r.ctx, fq, req.ID, req.userID, req.projectID, req.sessionID, req.issueID, req.Kind, req.Title, req.Agent, req.CreatedAt.UnixMilli(), r.s.nowMS()); note != "" {
			t.Fatalf("staleMootNote(allowedCheckout err) = %q, want empty", note)
		}
	})
}

// WP-3014: cross-family withdrawal assessor routing & under-bar retry behavior.
// Covers the live production failures where OpenLLMs returned
// antigravity-claude/claude-sonnet-5-5-medium for sonnet 5.6 (high), sonnet 5.5
// (high), gemini-4-neon (high), and server-filed waypoint/ requests.
func TestWithdrawAssessorUnderBarRetryAndRoutingWP3014(t *testing.T) {
	const approveJSON = `{"approve_withdrawal":true,"reason_solid":true,"safe_to_withdraw":true,"assessment":"Concrete superseding PR verified; safe to withdraw."}`
	const rejectJSON = `{"approve_withdrawal":false,"reason_solid":false,"safe_to_withdraw":false,"assessment":"Action is still required."}`

	type gwReq struct {
		weakest  string
		excludes []string
	}

	makeSession := func(t *testing.T, r *reqEnv, cliID, agentName, model, effort string) *Actor {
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

	parseGWReq := func(req *http.Request) gwReq {
		var body struct {
			Routing struct {
				Weakest string `json:"weakest"`
			} `json:"routing"`
			Exclude []string `json:"exclude"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		return gwReq{weakest: body.Routing.Weakest, excludes: body.Exclude}
	}

	writeChatResp := func(w http.ResponseWriter, model, content string) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(servedModelHeader, model)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-wp3014",
			"model": model,
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": content},
			}},
		})
	}

	t.Run("sonnet_5_6_high_preserves_effort_and_retries_past_sonnet_5_5_medium", func(t *testing.T) {
		r := newReqEnv(t)
		var mu sync.Mutex
		var seen []gwReq
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.Header.Get("X-Request-ID"), "wp-req-withdraw-") {
				http.Error(w, "ignored background task", http.StatusServiceUnavailable)
				return
			}
			gr := parseGWReq(req)
			mu.Lock()
			seen = append(seen, gr)
			attempt := len(seen)
			mu.Unlock()
			if attempt == 1 {
				writeChatResp(w, "antigravity-claude/claude-sonnet-5-5-medium", approveJSON)
				return
			}
			writeChatResp(w, "claude-opus-5-5", approveJSON)
		}))
		t.Cleanup(func() { r.s.Wait(); gw.Close() })
		r.s.LLM = gatewayClient()
		if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid := r.s.gatewayID(r.ctx)
		if err := r.s.SetAITask(r.ctx, r.admin, "review", pid, "review", nil); err != nil {
			t.Fatal(err)
		}

		sonnet56High := makeSession(t, r, "s-sonnet56-hi", "anthropic/claude-code", "claude-sonnet-5-6[1m]", "high")
		neonHigh := makeSession(t, r, "s-neon-hi", "google/antigravity", "gemini-4-neon", "high")
		reqItem, _, err := r.s.CreateRequest(r.ctx, sonnet56High, RequestInput{
			Kind:  RequestCommand,
			Title: "Run gitleaks 8.30.1 on PR 943's narrowed allowlist",
			Cells: []CellInput{{Command: "gitleaks detect"}},
		})
		if err != nil {
			t.Fatal(err)
		}

		got, err := r.s.WithdrawRequest(r.ctx, neonHigh, reqItem.Ref, "PR #943 was closed and superseded by #960; allowlist no longer exists.")
		if err != nil {
			t.Fatalf("WithdrawRequest failed after under-bar first gateway reply: %v", err)
		}
		if got.State != RequestWithdrawn || got.Result.WithdrawalAssessor != "claude-opus-5-5" {
			t.Fatalf("got state=%s assessor=%q, want withdrawn by claude-opus-5-5", got.State, got.Result.WithdrawalAssessor)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 2 {
			t.Fatalf("gateway attempts = %d, want 2", len(seen))
		}
		if seen[0].weakest != "claude-sonnet-5-6-high" {
			t.Fatalf("attempt 1 weakest = %q, want claude-sonnet-5-6-high", seen[0].weakest)
		}
		if !slices.Contains(seen[0].excludes, "*gemini*") || !slices.Contains(seen[0].excludes, "*haiku*") {
			t.Fatalf("attempt 1 excludes = %v, want *gemini* and Tier-1 *haiku*", seen[0].excludes)
		}
		if slices.Contains(seen[0].excludes, "*sonnet*") {
			t.Fatalf("attempt 1 excludes = %v, must not pre-exclude *sonnet* for Tier-2 sonnet 5.6 filer", seen[0].excludes)
		}
		if !slices.Contains(seen[1].excludes, "antigravity-claude/claude-sonnet-5-5-medium") || !slices.Contains(seen[1].excludes, "*sonnet-5-5*") {
			t.Fatalf("attempt 2 excludes = %v, want rejected sonnet-5-5-medium and *sonnet-5-5*", seen[1].excludes)
		}
	})

	t.Run("sonnet_5_5_high_retries_without_excluding_sonnet_5_5_high", func(t *testing.T) {
		r := newReqEnv(t)
		var mu sync.Mutex
		var seen []gwReq
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.Header.Get("X-Request-ID"), "wp-req-withdraw-") {
				http.Error(w, "ignored background task", http.StatusServiceUnavailable)
				return
			}
			gr := parseGWReq(req)
			mu.Lock()
			seen = append(seen, gr)
			attempt := len(seen)
			mu.Unlock()
			if attempt == 1 {
				writeChatResp(w, "antigravity-claude/claude-sonnet-5-5-medium", approveJSON)
				return
			}
			writeChatResp(w, "anthropic/claude-sonnet-5-5-high", approveJSON)
		}))
		t.Cleanup(func() { r.s.Wait(); gw.Close() })
		r.s.LLM = gatewayClient()
		if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid := r.s.gatewayID(r.ctx)
		if err := r.s.SetAITask(r.ctx, r.admin, "review", pid, "review", nil); err != nil {
			t.Fatal(err)
		}

		sonnet55High := makeSession(t, r, "s-sonnet55-hi", "anthropic/claude-code", "claude-sonnet-5-5", "high")
		neonHigh := makeSession(t, r, "s-neon-hi-2", "google/antigravity", "gemini-4-neon", "high")
		reqItem, _, err := r.s.CreateRequest(r.ctx, sonnet55High, RequestInput{
			Kind:  RequestAction,
			Title: "Restart legacy staging sync",
		})
		if err != nil {
			t.Fatal(err)
		}

		got, err := r.s.WithdrawRequest(r.ctx, neonHigh, reqItem.Ref, "Legacy staging sync was retired in PR #560.")
		if err != nil {
			t.Fatalf("WithdrawRequest failed: %v", err)
		}
		if got.State != RequestWithdrawn || got.Result.WithdrawalAssessor != "anthropic/claude-sonnet-5-5-high" {
			t.Fatalf("got state=%s assessor=%q", got.State, got.Result.WithdrawalAssessor)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 2 {
			t.Fatalf("gateway attempts = %d, want 2", len(seen))
		}
		if seen[0].weakest != "claude-sonnet-5-5-high" {
			t.Fatalf("attempt 1 weakest = %q, want claude-sonnet-5-5-high", seen[0].weakest)
		}
		if !slices.Contains(seen[1].excludes, "antigravity-claude/claude-sonnet-5-5-medium") {
			t.Fatalf("attempt 2 excludes = %v, want exact medium model excluded", seen[1].excludes)
		}
		if slices.Contains(seen[1].excludes, "*sonnet-5-5*") {
			t.Fatalf("attempt 2 excludes = %v, must NOT exclude *sonnet-5-5* when only effort failed", seen[1].excludes)
		}
	})

	t.Run("flagship_filers_preexclude_subtier_and_retry_underbar_or_same_family", func(t *testing.T) {
		r := newReqEnv(t)
		var mu sync.Mutex
		var seen []gwReq
		var replySeq []string
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.Header.Get("X-Request-ID"), "wp-req-withdraw-") {
				http.Error(w, "ignored background task", http.StatusServiceUnavailable)
				return
			}
			gr := parseGWReq(req)
			mu.Lock()
			seen = append(seen, gr)
			idx := len(seen) - 1
			mod := "claude-opus-5-5"
			if idx < len(replySeq) {
				mod = replySeq[idx]
			}
			mu.Unlock()
			writeChatResp(w, mod, approveJSON)
		}))
		t.Cleanup(func() { r.s.Wait(); gw.Close() })
		r.s.LLM = gatewayClient()
		if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid := r.s.gatewayID(r.ctx)
		if err := r.s.SetAITask(r.ctx, r.admin, "review", pid, "review", nil); err != nil {
			t.Fatal(err)
		}

		neonHigh := makeSession(t, r, "s-neon-flag", "google/antigravity", "gemini-4-neon", "high")
		wpReq, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, RequestInput{
			Kind:      RequestQuestion,
			Project:   r.p.Key,
			Title:     "Server-filed hold on closed PR",
			Questions: choiceQ(),
			ToolUseID: "auto:babysit-held:3014:1",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Simulate gateway returning an unglobbed same-family alias then an
		// unranked model (neither covered by initial excludes), then qualifying opus.
		replySeq = []string{"antigravity/neon-4-high", "nvidia/qwen/qwen4-35b-a3b", "claude-opus-5-5"}
		got, err := r.s.WithdrawRequest(r.ctx, neonHigh, wpReq.Ref, "Held PR was closed and replaced by PR #970.")
		if err != nil {
			t.Fatalf("WithdrawRequest failed on flagship retry sequence: %v", err)
		}
		if got.State != RequestWithdrawn || got.Result.WithdrawalAssessor != "claude-opus-5-5" {
			t.Fatalf("got state=%s assessor=%q", got.State, got.Result.WithdrawalAssessor)
		}
		mu.Lock()
		gotSeen := slices.Clone(seen)
		mu.Unlock()
		if len(gotSeen) != 3 {
			t.Fatalf("gateway attempts = %d, want 3", len(gotSeen))
		}
		if gotSeen[0].weakest != "gemini-4-neon" {
			t.Fatalf("attempt 1 weakest = %q, want gemini-4-neon", gotSeen[0].weakest)
		}
		for _, wantEx := range []string{"*gemini*", "*sonnet*", "*grok*", "*gpt-4*", "*haiku*", "*flash*"} {
			if !slices.Contains(gotSeen[0].excludes, wantEx) {
				t.Fatalf("attempt 1 excludes = %v, missing flagship sub-tier exclude %q", gotSeen[0].excludes, wantEx)
			}
		}
		if !slices.Contains(gotSeen[1].excludes, "antigravity/neon-4-high") {
			t.Fatalf("attempt 2 excludes = %v, missing unglobbed same-family alias", gotSeen[1].excludes)
		}
		if !slices.Contains(gotSeen[2].excludes, "nvidia/qwen/qwen4-35b-a3b") || !slices.Contains(gotSeen[2].excludes, "*qwen*") {
			t.Fatalf("attempt 3 excludes = %v, missing unranked qwen excludes", gotSeen[2].excludes)
		}
	})

	t.Run("gateway_underbar_then_no_model_falls_through_to_non_gateway_fallback", func(t *testing.T) {
		r := newReqEnv(t)
		gwCalls := 0
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.Header.Get("X-Request-ID"), "wp-req-withdraw-") {
				http.Error(w, "ignored background task", http.StatusServiceUnavailable)
				return
			}
			gwCalls++
			if gwCalls == 1 {
				writeChatResp(w, "nvidia/qwen/qwen4-35b-a3b", approveJSON)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"type":"no_model_at_bar","code":"no_model_at_bar","message":"no model at the quality bar"}}`))
		}))
		t.Cleanup(func() { r.s.Wait(); gw.Close() })
		directCalls := 0
		direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			directCalls++
			writeChatResp(w, "gpt-5.2", approveJSON)
		}))
		t.Cleanup(func() { r.s.Wait(); direct.Close() })

		r.s.LLM = gatewayClient()
		if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		gwID := r.s.gatewayID(r.ctx)
		directProv, err := r.s.CreateAIProvider(r.ctx, r.admin, AIProviderInput{
			Name:    ptr("direct-openai"),
			Kind:    ptr("openai"),
			BaseURL: ptr(direct.URL),
			APIKey:  ptr("sk-direct"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.s.SetAITask(r.ctx, r.admin, "review", gwID, "review", []ChainModel{
			{ProviderID: gwID, Model: "grok-4.7-medium"}, // weak concrete gateway entry: skipped for flagship filer
			{ProviderID: directProv.ID, Model: "gpt-5.2"},
		}); err != nil {
			t.Fatal(err)
		}

		neonHigh := makeSession(t, r, "s-neon-fb", "google/antigravity", "gemini-4-neon", "high")
		wpReq, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, RequestInput{
			Kind:      RequestAction,
			Project:   r.p.Key,
			Title:     "Server-filed task needing fallback assessor",
			ToolUseID: "auto:babysit-held:3014:2",
		})
		if err != nil {
			t.Fatal(err)
		}

		got, err := r.s.WithdrawRequest(r.ctx, neonHigh, wpReq.Ref, "Superseded by merged PR #980.")
		if err != nil {
			t.Fatalf("WithdrawRequest failed to fall through to direct provider: %v", err)
		}
		if got.State != RequestWithdrawn || got.Result.WithdrawalAssessor != "gpt-5.2" {
			t.Fatalf("got state=%s assessor=%q, want gpt-5.2", got.State, got.Result.WithdrawalAssessor)
		}
		if gwCalls != 2 || directCalls != 1 {
			t.Fatalf("calls gw=%d direct=%d, want gw=2 direct=1", gwCalls, directCalls)
		}
	})

	t.Run("eligible_assessor_rejection_never_retries_and_no_model_at_bar_does_not_park_gateway", func(t *testing.T) {
		r := newReqEnv(t)
		var mode atomic.Int32
		var calls atomic.Int32
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.Header.Get("X-Request-ID"), "wp-req-withdraw-") {
				http.Error(w, "ignored background task", http.StatusServiceUnavailable)
				return
			}
			calls.Add(1)
			switch mode.Load() {
			case 0:
				writeChatResp(w, "claude-opus-5-5", rejectJSON)
			case 1:
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "600")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"type":"no_model_at_bar","code":"no_model_at_bar","message":"no model at the quality bar"}}`))
			case 2:
				writeChatResp(w, "claude-opus-5-5", approveJSON)
			}
		}))
		t.Cleanup(func() { r.s.Wait(); gw.Close() })
		r.s.LLM = gatewayClient()
		if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid := r.s.gatewayID(r.ctx)
		if err := r.s.SetAITask(r.ctx, r.admin, "review", pid, "review", nil); err != nil {
			t.Fatal(err)
		}

		neonHigh := makeSession(t, r, "s-neon-nopark", "google/antigravity", "gemini-4-neon", "high")
		sonnetHigh := makeSession(t, r, "s-sonnet-nopark", "anthropic/claude-code", "claude-sonnet-5-5", "high")
		reqItem, _, err := r.s.CreateRequest(r.ctx, sonnetHigh, RequestInput{
			Kind:  RequestAction,
			Title: "Rotate prod signing key",
		})
		if err != nil {
			t.Fatal(err)
		}

		// 1. Eligible assessor disagrees -> fail closed immediately with 1 call (no verdict shopping).
		mode.Store(0)
		if _, err := r.s.WithdrawRequest(r.ctx, neonHigh, reqItem.Ref, "Claiming key rotation is unnecessary."); !errors.Is(err, ErrForbidden) {
			t.Fatalf("rejected withdrawal err = %v, want ErrForbidden", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("assessor calls on eligible rejection = %d, want 1", got)
		}

		// 2. Per-request no_model_at_bar fails closed AND must NOT park the shared gateway route.
		mode.Store(1)
		if _, err := r.s.WithdrawRequest(r.ctx, neonHigh, reqItem.Ref, "Superseded by automated rotation."); !errors.Is(err, ErrForbidden) {
			t.Fatalf("no_model_at_bar err = %v, want ErrForbidden", err)
		}
		mode.Store(2)
		got, err := r.s.WithdrawRequest(r.ctx, neonHigh, reqItem.Ref, "Superseded by automated rotation in PR #990.")
		if err != nil {
			t.Fatalf("subsequent withdrawal blocked by parked gateway route: %v", err)
		}
		if got.State != RequestWithdrawn {
			t.Fatalf("state = %s, want withdrawn", got.State)
		}
	})
}
