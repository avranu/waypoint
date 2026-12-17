package core

import (
	"context"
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
	rn := r.env.runner(r.ana, "chiron", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/projects"}
		reg.WorkDir = "/home/claude/.cache/waypoint/runner/work"
		reg.Features = []string{FeatureLiveAllow}
	})
	base := "jobs:\n  lint:\n    runs-on: ubuntu\n"
	r.forgejo(map[string]string{"ci.yml": udiff.GitBlobSHA(base)})

	ag := r.jobAgent("chiron", "/home/claude/.cache/waypoint/runner/work/job22121-4112851049", "acme/app")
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
}

// WP-904: when a real directory isn't allowed by the runner, GetRequest and
// EnqueueRunnerJob report what the runner currently allows and the exact
// wp runner allow command; auto-approval of a repo change falls back to PR.
func TestDisallowedDirReportsExactFixCommandAndFallsBackToPR(t *testing.T) {
	r := newReqEnv(t)
	rn := r.env.runner(r.ana, "chiron", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/projects"}
		reg.Features = []string{FeatureLiveAllow}
	})
	ag := agentActor(r.ana, "anthropic/claude-code")
	res, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("chiron", "sess-other", "SessionStart", func(h *HookEvent) {
		h.Cwd, h.Repo, h.Branch = "/srv/homelab/router", "Jess/router", "main"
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
	if len(gotCmd.Cells) != 1 || gotCmd.Cells[0].AllowDir != "/srv/homelab/router" ||
		gotCmd.Cells[0].AllowCmd != "wp runner allow /srv/homelab/router" ||
		gotCmd.Cells[0].RunnerID != rn.ID || !gotCmd.Cells[0].CanAllow {
		t.Fatalf("command cell allow info: %+v", gotCmd.Cells[0])
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, cmdReq.Ref, 1, ""); !IsInvalid(err) ||
		!strings.Contains(err.Error(), "no runner allows /srv/homelab/router") ||
		!strings.Contains(err.Error(), "chiron allows /projects") ||
		!strings.Contains(err.Error(), "On chiron, run: wp runner allow /srv/homelab/router") {
		t.Fatalf("RunCell error = %v", err)
	}

	// 2. Outside change in disallowed dir reports allow_cmd and can_allow on RequestRunner.
	outReq, _, err := r.s.CreateRequest(r.ctx, &agSess, RequestInput{
		Kind:  RequestChange,
		Title: "Update router config",
		Files: []RequestFileInput{{Path: "/srv/homelab/router/config.yaml", Outside: true, Content: "ok: true\n"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	gotOut, err := r.s.GetRequest(r.ctx, r.ana, outReq.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if gotOut.Runner == nil || gotOut.Runner.Allowed == nil || *gotOut.Runner.Allowed || gotOut.Runner.JobWorktree ||
		gotOut.Runner.AllowCmd != "wp runner allow /srv/homelab/router" || !gotOut.Runner.CanAllow || gotOut.Runner.ID != rn.ID {
		t.Fatalf("outside change runner info: %+v", gotOut.Runner)
	}
	decOut, err := r.s.DecideRequest(r.ctx, r.ana, outReq.Ref, RequestDecision{Decision: "approve", ApplyPath: "runner"})
	if err != nil {
		t.Fatal(err)
	}
	if decOut.State != RequestFailed || !strings.Contains(decOut.Error, "On chiron, run: wp runner allow /srv/homelab/router") {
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
}

// WP-904: AllowRunnerDir enforces direct owner-only human access, refuses
// zero-allow checkout-only runners and temporary job worktrees, and confirms
// live updates when the runner re-registers or reports allow_done.
func TestAllowRunnerDirSecurityAndLiveDelivery(t *testing.T) {
	oldWait := runnerAllowWait
	runnerAllowWait = 2 * time.Second
	t.Cleanup(func() { runnerAllowWait = oldWait })

	r := newReqEnv(t)
	rn := r.env.runner(r.ana, "chiron", func(reg *RunnerRegistration) {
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
		if len(w.Allow) != 1 || w.Allow[0].Dir != "/srv/homelab" {
			done <- invalid("unexpected poll allow ops: %+v", w.Allow)
			return
		}
		_, err = r.s.RegisterRunner(r.ctx, r.ana, RunnerRegistration{
			Name:        rn.Name,
			AllowedDirs: []string{"/projects", "/srv/homelab"},
			WorkDir:     rn.WorkDir,
			Features:    []string{FeatureLiveAllow},
		})
		done <- err
	}()
	time.Sleep(25 * time.Millisecond)
	updated, err := r.s.AllowRunnerDir(r.ctx, r.ana, rn.ID, "/srv/homelab")
	if err != nil {
		t.Fatalf("AllowRunnerDir: %v", err)
	}
	if pollErr := <-done; pollErr != nil {
		t.Fatalf("runner poll/register: %v", pollErr)
	}
	if !dirAllowed("/srv/homelab", updated.AllowedDirs) {
		t.Fatalf("updated runner dirs: %+v", updated.AllowedDirs)
	}

	// Error path: runner rejects a nonexistent dir via AllowDone.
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
}
