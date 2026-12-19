package core

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

// WP-904: a change request filed from a runner job's temporary worktree
// reports job_worktree=true, refuses explicit runner apply before mutating
// state, and automatically opens a pull request instead of failing on --allow.
func TestChangeFromRunnerJobWorktreeDefaultsToPRAndRefusesRunner(t *testing.T) {
	r := newReqEnv(t)
	rn := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/projects"}
		reg.WorkDir = "/home/claude/.cache/waypoint/runner/work"
		reg.Features = []string{FeatureLiveAllow}
	})
	base := "jobs:\n  lint:\n    runs-on: ubuntu\n"
	r.forgejo(map[string]string{"ci.yml": udiff.GitBlobSHA(base)})

	ag := r.jobAgent("runner1", "/home/claude/.cache/waypoint/runner/work/job22121-4112851049", "acme/app")
	q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{
		Kind:    RequestChange,
		Title:   "Bound golangci-lint memory",
		Message: "ci: bound lint memory",
		Files: []RequestFileInput{{
			Path:    "ci.yml",
			BaseSHA: udiff.GitBlobSHA(base),
			Base:    base,
			Content: base + "    env:\n      GOMEMLIMIT: 2GiB\n",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Runner == nil || !got.Runner.Online || !got.Runner.JobWorktree || got.Runner.Allowed == nil || *got.Runner.Allowed {
		t.Fatalf("runner info for job worktree change: %+v", got.Runner)
	}
	if got.Runner.AllowCmd != "" || got.Runner.CanAllow {
		t.Fatalf("job worktree must never suggest --allow or remote allow: %+v", got.Runner)
	}

	// Explicit runner apply is refused BEFORE recording a failed decision.
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve", ApplyPath: "runner"}); !IsInvalid(err) || !strings.Contains(err.Error(), "temporary runner job worktree") || !strings.Contains(err.Error(), "--apply pr") {
		t.Fatalf("explicit runner apply on job worktree: %v", err)
	}
	if still, _ := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0); still.State != RequestOpen {
		t.Fatalf("request state changed after refusal: %s", still.State)
	}

	// Automatic approval opens a PR through the forge and queues no runner job.
	applied, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if applied.State != RequestApplied || applied.ApplyPath != "pr" || applied.Result.PRURL == "" {
		t.Fatalf("auto approve on job worktree: state=%s path=%q result=%+v err=%q", applied.State, applied.ApplyPath, applied.Result, applied.Error)
	}
	if w := r.poll(r.ana, rn, RunnerPoll{}); w.Job != nil {
		t.Fatalf("queued a runner job for a job-worktree change: %+v", w.Job)
	}

	// Outside-file change targeting a job worktree is refused explicitly and on auto apply (4897.18).
	outWT, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{
		Kind:  RequestChange,
		Title: "Edit file in job worktree",
		Files: []RequestFileInput{{Path: "/home/claude/.cache/waypoint/runner/work/job22121-4112851049/notes.txt", Outside: true, Content: "x\n"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, outWT.Ref, RequestDecision{Decision: "approve", ApplyPath: "runner"}); !IsInvalid(err) || !strings.Contains(err.Error(), "targets temporary runner job worktree") {
		t.Fatalf("outside job worktree explicit runner apply: %v", err)
	}
	autoOutWT, err := r.s.DecideRequest(r.ctx, r.ana, outWT.Ref, RequestDecision{Decision: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if autoOutWT.State != RequestFailed || !strings.Contains(autoOutWT.Error, "targets temporary runner job worktree") {
		t.Fatalf("outside job worktree auto apply: state=%s err=%q", autoOutWT.State, autoOutWT.Error)
	}
}

// WP-904: when a real directory isn't allowed by the runner, GetRequest and
// EnqueueRunnerJob report what the runner currently allows and the exact
// wp runner allow command; auto-approval of a repo change falls back to PR.
func TestDisallowedDirReportsExactFixCommandAndFallsBackToPR(t *testing.T) {
	r := newReqEnv(t)
	rn := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/projects"}
		reg.Features = []string{FeatureLiveAllow}
	})
	ag := agentActor(r.ana, "anthropic/claude-code")
	res, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("runner1", "sess-other", "SessionStart", func(h *HookEvent) {
		h.Cwd, h.Repo, h.Branch = "/srv/acme/router", "acme/router", "main"
	})})
	if err != nil {
		t.Fatal(err)
	}
	agSess := *ag
	agSess.Session = res.Session

	// 1. Command request in disallowed real dir reports allow metadata and actionable RunCell error.
	cmdReq, _, err := r.s.CreateRequest(r.ctx, &agSess, RequestInput{
		Kind:  RequestCommand,
		Title: "Restart router",
		Cells: []CellInput{{Command: "make reload"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	gotCmd, err := r.s.GetRequest(r.ctx, r.ana, cmdReq.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotCmd.Cells) != 1 || gotCmd.Cells[0].AllowDir != "/srv/acme/router" ||
		gotCmd.Cells[0].AllowCmd != "wp runner allow /srv/acme/router" ||
		gotCmd.Cells[0].RunnerID != rn.ID || !gotCmd.Cells[0].CanAllow {
		t.Fatalf("command cell allow info: %+v", gotCmd.Cells[0])
	}
	if c := gotCmd.Cells[0]; !slices.Equal(c.AllowedDirs, []string{"/projects"}) || c.RunnerOnline == nil || !*c.RunnerOnline {
		t.Fatalf("command cell should carry its runner's allowed dirs and online state: %+v", c)
	}
	// A cell on another machine than the request's carries that machine's
	// runner, not the request's (c10762).
	other := r.env.runner(r.ana, "otherbox", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/data"}
	})
	if _, err := r.s.db.W.Exec(`UPDATE request_cells SET machine = 'otherbox' WHERE request_id = (SELECT id FROM requests ORDER BY id DESC LIMIT 1)`); err != nil {
		t.Fatal(err)
	}
	gotOther, err := r.s.GetRequest(r.ctx, r.ana, cmdReq.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if c := gotOther.Cells[0]; c.RunnerID != other.ID || !slices.Equal(c.AllowedDirs, []string{"/data"}) || c.CanAllow ||
		gotOther.Runner == nil || gotOther.Runner.ID != rn.ID || !slices.Equal(gotOther.Runner.AllowedDirs, []string{"/projects"}) {
		t.Fatalf("cell on otherbox: cell=%+v runner=%+v", c, gotOther.Runner)
	}
	if _, err := r.s.db.W.Exec(`UPDATE request_cells SET machine = 'runner1' WHERE request_id = (SELECT id FROM requests ORDER BY id DESC LIMIT 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, cmdReq.Ref, 1, ""); !IsInvalid(err) ||
		!strings.Contains(err.Error(), "no runner allows /srv/acme/router") ||
		!strings.Contains(err.Error(), "runner1 allows /projects") ||
		!strings.Contains(err.Error(), "On runner1, run: wp runner allow /srv/acme/router") {
		t.Fatalf("RunCell error = %v", err)
	}

	// 2. Outside change in disallowed dir reports allow_cmd and can_allow on RequestRunner.
	outReq, _, err := r.s.CreateRequest(r.ctx, &agSess, RequestInput{
		Kind:  RequestChange,
		Title: "Update router config",
		Files: []RequestFileInput{{Path: "/srv/acme/router/config.yaml", Outside: true, Content: "ok: true\n"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	gotOut, err := r.s.GetRequest(r.ctx, r.ana, outReq.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if gotOut.Runner == nil || gotOut.Runner.Allowed == nil || *gotOut.Runner.Allowed || gotOut.Runner.JobWorktree ||
		gotOut.Runner.AllowCmd != "wp runner allow /srv/acme/router" || !gotOut.Runner.CanAllow || gotOut.Runner.ID != rn.ID {
		t.Fatalf("outside change runner info: %+v", gotOut.Runner)
	}
	decOut, err := r.s.DecideRequest(r.ctx, r.ana, outReq.Ref, RequestDecision{Decision: "approve", ApplyPath: "runner"})
	if err != nil {
		t.Fatal(err)
	}
	if decOut.State != RequestFailed || !strings.Contains(decOut.Error, "On runner1, run: wp runner allow /srv/acme/router") {
		t.Fatalf("failed outside change: state=%s err=%q", decOut.State, decOut.Error)
	}

	// 3. Paths with spaces are properly shell-quoted in the error and allow_cmd.
	spaceReq, _, err := r.s.CreateRequest(r.ctx, &agSess, RequestInput{
		Kind:  RequestCommand,
		Title: "Run in spaced dir",
		Cells: []CellInput{{Command: "ls", Dir: "/srv/my app/dir"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	gotSpace, _ := r.s.GetRequest(r.ctx, r.ana, spaceReq.Ref, 0)
	if gotSpace.Cells[0].AllowCmd != "wp runner allow '/srv/my app/dir'" {
		t.Fatalf("quoted allow_cmd = %q", gotSpace.Cells[0].AllowCmd)
	}

	// 4. Auto-approval of a repo change in a disallowed real directory falls back to PR (4897.19).
	base := "hello\n"
	r.forgejo(map[string]string{"README.md": udiff.GitBlobSHA(base)})
	repoChg, _, err := r.s.CreateRequest(r.ctx, &agSess, RequestInput{
		Kind:    RequestChange,
		Project: r.p.Key,
		Title:   "Update README from disallowed checkout",
		Files:   []RequestFileInput{{Path: "README.md", BaseSHA: udiff.GitBlobSHA(base), Base: base, Content: "hello world\n"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	applied, err := r.s.DecideRequest(r.ctx, r.ana, repoChg.Ref, RequestDecision{Decision: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if applied.State != RequestApplied || applied.ApplyPath != "pr" || applied.Result.PRURL == "" {
		t.Fatalf("disallowed real dir auto fallback: state=%s path=%q result=%+v err=%q", applied.State, applied.ApplyPath, applied.Result, applied.Error)
	}

	// 5. Windows backslash session cwd matches forward-slash AllowedDirs (4897.8).
	r.env.runner(r.ana, "winbox", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"C:/projects"}
		reg.Features = []string{FeatureLiveAllow}
	})
	winRes, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("winbox", "sess-win", "SessionStart", func(h *HookEvent) {
		h.Cwd, h.Repo, h.Branch = `C:\projects\app`, "acme/app", "main"
	})})
	if err != nil {
		t.Fatal(err)
	}
	winAg := *ag
	winAg.Session = winRes.Session
	winChg, _, err := r.s.CreateRequest(r.ctx, &winAg, RequestInput{
		Kind:  RequestChange,
		Title: "Windows change",
		Files: []RequestFileInput{{Path: "README.md", BaseSHA: udiff.GitBlobSHA(base), Base: base, Content: "win\n"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	gotWin, err := r.s.GetRequest(r.ctx, r.ana, winChg.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if gotWin.Runner == nil || gotWin.Runner.Allowed == nil || !*gotWin.Runner.Allowed || gotWin.Runner.AllowCmd != "" {
		t.Fatalf("Windows backslash cwd should be allowed: %+v", gotWin.Runner)
	}
}

// WP-904: AllowRunnerDir enforces direct owner-only human access, refuses
// zero-allow checkout-only runners and temporary job worktrees, and confirms
// live updates when the runner re-registers or reports allow_done.
func TestAllowRunnerDirSecurityAndLiveDelivery(t *testing.T) {
	oldWait := runnerAllowWait
	runnerAllowWait = 2 * time.Second
	t.Cleanup(func() { runnerAllowWait = oldWait })

	r := newReqEnv(t)
	rn := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/projects"}
		reg.WorkDir = "/var/cache/wp/work"
		reg.Features = []string{FeatureLiveAllow}
	})
	zeroAllow := r.env.runner(r.ana, "checkout-only", func(reg *RunnerRegistration) {
		reg.AllowedDirs = nil
		reg.Features = []string{FeatureLiveAllow}
	})
	oldRunner := r.env.runner(r.ana, "legacy", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/projects"}
		reg.Features = nil
	})

	// Security boundaries: agents, non-owners, root, job worktrees, zero-allow runners, old runners.
	if _, err := r.s.AllowRunnerDir(r.ctx, r.agent, rn.ID, "/srv/new"); err == nil {
		t.Fatal("agent was allowed to call AllowRunnerDir")
	}
	if _, err := r.s.AllowRunnerDir(r.ctx, r.admin, rn.ID, "/srv/new"); err == nil {
		t.Fatal("admin was allowed to modify another user's runner")
	}
	if _, err := r.s.AllowRunnerDir(r.ctx, r.ana, rn.ID, "/"); !IsInvalid(err) {
		t.Fatalf("root path: %v", err)
	}
	if _, err := r.s.AllowRunnerDir(r.ctx, r.ana, rn.ID, "/var/cache/wp/work/job12-34"); !IsInvalid(err) || !strings.Contains(err.Error(), "temporary runner job worktree") {
		t.Fatalf("job worktree: %v", err)
	}
	if _, err := r.s.AllowRunnerDir(r.ctx, r.ana, zeroAllow.ID, "/srv/new"); !IsInvalid(err) || !strings.Contains(err.Error(), "no --allow directories yet") {
		t.Fatalf("zero-allow runner: %v", err)
	}
	if _, err := r.s.AllowRunnerDir(r.ctx, r.ana, oldRunner.ID, "/srv/new"); !IsInvalid(err) || !strings.Contains(err.Error(), "wp runner allow /srv/new") {
		t.Fatalf("legacy runner: %v", err)
	}

	// Happy path: runner polls, receives allow op, re-registers with the new dir.
	done := make(chan error, 1)
	go func() {
		wait := 1.5
		w, err := r.s.RunnerPoll(r.ctx, r.ana, RunnerPoll{Runner: rn.ID, Wait: &wait})
		if err != nil {
			done <- err
			return
		}
		if len(w.Allow) != 1 || w.Allow[0].Dir != "/srv/acme" {
			done <- invalid("unexpected poll allow ops: %+v", w.Allow)
			return
		}
		_, err = r.s.RegisterRunner(r.ctx, r.ana, RunnerRegistration{
			Name:        rn.Name,
			AllowedDirs: []string{"/projects", "/srv/acme"},
			WorkDir:     rn.WorkDir,
			Features:    []string{FeatureLiveAllow},
		})
		done <- err
	}()
	time.Sleep(25 * time.Millisecond)
	updated, err := r.s.AllowRunnerDir(r.ctx, r.ana, rn.ID, "/srv/acme")
	if err != nil {
		t.Fatalf("AllowRunnerDir: %v", err)
	}
	if pollErr := <-done; pollErr != nil {
		t.Fatalf("runner poll/register: %v", pollErr)
	}
	if !dirAllowed("/srv/acme", updated.AllowedDirs) {
		t.Fatalf("updated runner dirs: %+v", updated.AllowedDirs)
	}

	// Error path: runner rejects a nonexistent dir via AllowDone; no audit row is written (4897.11).
	var auditsBefore int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'runner.allow'`).Scan(&auditsBefore); err != nil {
		t.Fatal(err)
	}
	errDone := make(chan error, 1)
	go func() {
		wait := 1.5
		w, err := r.s.RunnerPoll(r.ctx, r.ana, RunnerPoll{Runner: rn.ID, Wait: &wait})
		if err != nil || len(w.Allow) != 1 {
			errDone <- invalid("expected allow op, got %+v (%v)", w, err)
			return
		}
		zero := 0.0
		_, err = r.s.RunnerPoll(context.Background(), r.ana, RunnerPoll{
			Runner:    rn.ID,
			Wait:      &zero,
			AllowDone: []RunnerAllowResult{{ID: w.Allow[0].ID, Error: "no such file or directory"}},
		})
		errDone <- err
	}()
	time.Sleep(25 * time.Millisecond)
	if _, err := r.s.AllowRunnerDir(r.ctx, r.ana, rn.ID, "/srv/missing"); !IsInvalid(err) || !strings.Contains(err.Error(), "no such file or directory") {
		t.Fatalf("AllowRunnerDir error path = %v", err)
	}
	if pollErr := <-errDone; pollErr != nil {
		t.Fatalf("runner error poll: %v", pollErr)
	}
	var auditsAfter int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'runner.allow'`).Scan(&auditsAfter); err != nil {
		t.Fatal(err)
	}
	if auditsAfter != auditsBefore {
		t.Fatalf("failed AllowRunnerDir wrote an audit row: before=%d after=%d", auditsBefore, auditsAfter)
	}

	// Symlink mismatch: runner registers resolved target /data/projects instead of /home/me/projects (4897.9).
	symDone := make(chan error, 1)
	go func() {
		wait := 1.5
		w, err := r.s.RunnerPoll(r.ctx, r.ana, RunnerPoll{Runner: rn.ID, Wait: &wait})
		if err != nil || len(w.Allow) != 1 {
			symDone <- invalid("expected allow op, got %+v (%v)", w, err)
			return
		}
		_, err = r.s.RegisterRunner(r.ctx, r.ana, RunnerRegistration{
			Name:        rn.Name,
			AllowedDirs: []string{"/projects", "/srv/acme", "/data/projects"},
			WorkDir:     rn.WorkDir,
			Features:    []string{FeatureLiveAllow},
		})
		if err != nil {
			symDone <- err
			return
		}
		zero := 0.0
		_, err = r.s.RunnerPoll(context.Background(), r.ana, RunnerPoll{
			Runner:    rn.ID,
			Wait:      &zero,
			AllowDone: []RunnerAllowResult{{ID: w.Allow[0].ID}},
		})
		symDone <- err
	}()
	time.Sleep(25 * time.Millisecond)
	if _, err := r.s.AllowRunnerDir(r.ctx, r.ana, rn.ID, "/home/me/projects"); !IsInvalid(err) || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink mismatch should return error instead of silent success: %v", err)
	}
	if pollErr := <-symDone; pollErr != nil {
		t.Fatalf("runner symlink poll: %v", pollErr)
	}
}

// WP-904 / c10763: a poll whose claim fails keeps the live-allow ops it would
// have carried, so the runner's next poll still gets them.
func TestRunnerPollKeepsAllowOpsWhenClaimFails(t *testing.T) {
	r := newReqEnv(t)
	rn := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/projects"}
		reg.Features = []string{FeatureLiveAllow}
	})
	r.env.enqueue(r.ana, RunnerJobInput{Kind: JobCommand, Input: cmdInput("true", "/projects")})
	op := r.s.enqueueAllowOp(rn.ID, "/srv/acme")
	defer r.s.removeAllowOp(op)

	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	hooked := false
	r.s.runners.claimBeforeWrite = func(int) { hooked = true; cancel() }
	zero := 0.0
	_, err := r.s.RunnerPoll(ctx, r.ana, RunnerPoll{Runner: rn.ID, Wait: &zero})
	r.s.runners.claimBeforeWrite = nil
	if err == nil || !hooked {
		t.Fatalf("expected the claim to fail: err=%v hooked=%v", err, hooked)
	}
	if r.s.allowOpSent(op) {
		t.Fatal("a poll that failed marked its allow op sent, so the runner never gets it")
	}
	w, err := r.s.RunnerPoll(r.ctx, r.ana, RunnerPoll{Runner: rn.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Allow) != 1 || w.Allow[0].ID != op.id || !r.s.allowOpSent(op) {
		t.Fatalf("next poll should carry the allow op: %+v", w.Allow)
	}
}

// WP-904 / c10761: what AllowRunnerDir says matches what happened. An op the
// runner never got changes nothing; one it has may still land; a symlink's
// real path that the runner allowed is audited though the answer is an error.
func TestAllowRunnerDirSaysWhatHappened(t *testing.T) {
	oldWait := runnerAllowWait
	runnerAllowWait = 150 * time.Millisecond
	t.Cleanup(func() { runnerAllowWait = oldWait })

	r := newReqEnv(t)
	rn := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/projects"}
		reg.Features = []string{FeatureLiveAllow}
	})
	audits := func() (n int) {
		t.Helper()
		if err := r.s.db.R.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'runner.allow'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Never polled: the op is dropped with the answer.
	_, err := r.s.AllowRunnerDir(r.ctx, r.ana, rn.ID, "/srv/acme")
	if !IsInvalid(err) || !strings.Contains(err.Error(), "nothing changed") {
		t.Fatalf("unsent op timeout = %v", err)
	}
	zero := 0.0
	if w := r.env.poll(r.ana, rn, RunnerPoll{Wait: &zero}); len(w.Allow) != 0 {
		t.Fatalf("a timed-out op was still delivered: %+v", w.Allow)
	}

	// Polled but not confirmed: the answer says it may still be allowed.
	go func() {
		wait := 1.0
		_, _ = r.s.RunnerPoll(r.ctx, r.ana, RunnerPoll{Runner: rn.ID, Wait: &wait})
	}()
	time.Sleep(25 * time.Millisecond)
	_, err = r.s.AllowRunnerDir(r.ctx, r.ana, rn.ID, "/srv/acme")
	if !IsInvalid(err) || !strings.Contains(err.Error(), "may still allow it") {
		t.Fatalf("sent op timeout = %v", err)
	}

	// Symlink: the runner allowed the real path, which is audited.
	runnerAllowWait = 2 * time.Second
	before := audits()
	symDone := make(chan error, 1)
	go func() {
		wait := 1.5
		w, err := r.s.RunnerPoll(r.ctx, r.ana, RunnerPoll{Runner: rn.ID, Wait: &wait})
		if err != nil || len(w.Allow) != 1 {
			symDone <- invalid("expected allow op, got %+v (%v)", w, err)
			return
		}
		if _, err = r.s.RegisterRunner(r.ctx, r.ana, RunnerRegistration{
			Name: rn.Name, AllowedDirs: []string{"/projects", "/data/projects"}, Features: []string{FeatureLiveAllow},
		}); err != nil {
			symDone <- err
			return
		}
		_, err = r.s.RunnerPoll(context.Background(), r.ana, RunnerPoll{
			Runner: rn.ID, Wait: &zero,
			AllowDone: []RunnerAllowResult{{ID: w.Allow[0].ID, Resolved: "/data/projects"}},
		})
		symDone <- err
	}()
	time.Sleep(25 * time.Millisecond)
	_, err = r.s.AllowRunnerDir(r.ctx, r.ana, rn.ID, "/home/me/projects")
	if !IsInvalid(err) || !strings.Contains(err.Error(), "/data/projects is now allowed") {
		t.Fatalf("symlink answer = %v", err)
	}
	if pollErr := <-symDone; pollErr != nil {
		t.Fatalf("runner symlink poll: %v", pollErr)
	}
	if got := audits(); got != before+1 {
		t.Fatalf("the real path the runner allowed should be audited once: before=%d after=%d", before, got)
	}
	var detail string
	if err := r.s.db.R.QueryRow(`SELECT detail FROM audit_log WHERE action = 'runner.allow' ORDER BY id DESC LIMIT 1`).Scan(&detail); err != nil || !strings.Contains(detail, "/data/projects") {
		t.Fatalf("audit detail = %q (%v)", detail, err)
	}
}
