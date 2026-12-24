package core

import (
	"slices"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

// WP-904: a change request filed from a runner job's temporary worktree
// reports job_worktree=true, refuses explicit runner apply before mutating
// state while a pull request can be opened instead, and automatically opens
// that pull request instead of failing on --allow.
func TestChangeFromRunnerJobWorktreeDefaultsToPRAndRefusesRunner(t *testing.T) {
	r := newReqEnv(t)
	rn := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/projects"}
		reg.WorkDir = "/home/claude/.cache/waypoint/runner/work"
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

	// Even when a runner's allowed roots contain its work dir parent, a job
	// worktree is still classified as a temporary job worktree and refused.
	r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/home/claude"}
		reg.WorkDir = "/home/claude/.cache/waypoint/runner/work"
	})
	qParent, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{
		Kind:    RequestChange,
		Title:   "Change under parent-allowed worktree",
		Message: "ci: update",
		Files: []RequestFileInput{{
			Path:    "ci.yml",
			BaseSHA: udiff.GitBlobSHA(base),
			Base:    base,
			Content: base + "    env:\n      GOMEMLIMIT: 3GiB\n",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	gotParent, err := r.s.GetRequest(r.ctx, r.ana, qParent.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if gotParent.Runner == nil || !gotParent.Runner.JobWorktree || gotParent.Runner.Allowed == nil || *gotParent.Runner.Allowed {
		t.Fatalf("job worktree under allowed parent should still be refused: %+v", gotParent.Runner)
	}

	// An outside-file change targeting a job worktree has no pull request to
	// fall back on, so approving it is recorded and applying fails with the
	// reason, on the runner the person picked and on auto apply alike.
	for _, choice := range []string{"runner", ""} {
		outWT, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{
			Kind:  RequestChange,
			Title: "Edit file in job worktree " + choice,
			Files: []RequestFileInput{{Path: "/home/claude/.cache/waypoint/runner/work/job22121-4112851049/notes.txt", Outside: true, Content: "x\n"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.s.DecideRequest(r.ctx, r.ana, outWT.Ref, RequestDecision{Decision: "approve", ApplyPath: choice})
		if err != nil {
			t.Fatalf("outside job worktree apply %q: %v", choice, err)
		}
		if got.State != RequestFailed || got.Decision != "approve" || !strings.Contains(got.Error, "targets temporary runner job worktree") {
			t.Fatalf("outside job worktree apply %q: state=%s decision=%q err=%q", choice, got.State, got.Decision, got.Error)
		}
	}
}

// Audit 5211.1: a change that can be applied neither on the runner nor as a
// pull request (no project) can still be approved. The decision is recorded,
// applying fails with the reason, and it can be tried again.
func TestChangeWithNoWayToApplyCanStillBeApproved(t *testing.T) {
	r := newReqEnv(t)
	r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/projects"}
		reg.WorkDir = "/home/claude/.cache/waypoint/runner/work"
	})
	file := []RequestFileInput{{Path: "notes.md", Content: "x\n"}}
	for _, c := range []struct{ name, cwd, want string }{
		{"job worktree", "/home/claude/.cache/waypoint/runner/work/job22121-4112851049", "temporary runner job worktree"},
		{"dir not allowed", "/srv/acme/router", "runner1 allows /projects"},
	} {
		// A session in a repository no project has attached: no pull request.
		ag := r.jobAgent("runner1", c.cwd, "nobody/unattached")
		for _, choice := range []string{"runner", "pr", ""} {
			q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{Kind: RequestChange, Title: c.name + " " + choice, Files: file})
			if err != nil {
				t.Fatal(err)
			}
			if q.Project != nil {
				t.Fatalf("%s: the change has a project: %+v", c.name, q.Project)
			}
			got, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve", ApplyPath: choice})
			if err != nil {
				t.Fatalf("%s, apply %q: approving was refused: %v", c.name, choice, err)
			}
			if got.State != RequestFailed || got.Decision != "approve" || got.Error == "" {
				t.Fatalf("%s, apply %q: state=%s decision=%q err=%q", c.name, choice, got.State, got.Decision, got.Error)
			}
			if choice == "runner" && !strings.Contains(got.Error, c.want) {
				t.Fatalf("%s, apply runner: error %q doesn't say %q", c.name, got.Error, c.want)
			}
			if strings.Contains(got.Error, "open a PR instead") && !strings.Contains(got.Error, "you need edit access") {
				t.Fatalf("%s, apply %q: error %q points at a pull request that can't be opened", c.name, choice, got.Error)
			}
			// And it can be tried again.
			if again, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve", ApplyPath: choice}); err != nil || again.State != RequestFailed {
				t.Fatalf("%s, apply %q: trying again: %v", c.name, choice, err)
			}
		}
	}
}

// WP-904: when a real directory isn't allowed by the runner, GetRequest and
// EnqueueRunnerJob report what the runner currently allows; auto-approval of
// a repo change falls back to PR.
func TestDisallowedDirReportsAllowedRootsAndFallsBackToPR(t *testing.T) {
	r := newReqEnv(t)
	r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/projects"}
		reg.WorkDir = "/home/claude/.cache/waypoint/runner/work"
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

	// 1. RunCell error names what the candidate runner allows.
	cmdReq, _, err := r.s.CreateRequest(r.ctx, &agSess, RequestInput{
		Kind:  RequestCommand,
		Title: "Restart router",
		Cells: []CellInput{{Command: "make reload"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, cmdReq.Ref, 1, ""); !IsInvalid(err) ||
		!strings.Contains(err.Error(), "/srv/acme/router") ||
		!strings.Contains(err.Error(), "runner1") ||
		!strings.Contains(err.Error(), "/projects") ||
		!strings.Contains(err.Error(), "start the runner with --allow") {
		t.Fatalf("RunCell error = %v", err)
	}

	// 2. Outside change in disallowed dir reports allowed=false and allowed_dirs on RequestRunner.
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
		gotOut.Runner.Dir != "/srv/acme/router" || !slices.Equal(gotOut.Runner.AllowedDirs, []string{"/projects"}) {
		t.Fatalf("outside change runner info: %+v", gotOut.Runner)
	}
	decOut, err := r.s.DecideRequest(r.ctx, r.ana, outReq.Ref, RequestDecision{Decision: "approve", ApplyPath: "runner"})
	if err != nil {
		t.Fatal(err)
	}
	if decOut.State != RequestFailed || !strings.Contains(decOut.Error, "runner1 allows /projects") {
		t.Fatalf("failed outside change: state=%s err=%q", decOut.State, decOut.Error)
	}

	// 3. Auto-approval of a repo change in a disallowed real directory falls back to PR.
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
	gotRepo, err := r.s.GetRequest(r.ctx, r.ana, repoChg.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if gotRepo.Runner == nil || gotRepo.Runner.Allowed == nil || *gotRepo.Runner.Allowed || gotRepo.Runner.JobWorktree || gotRepo.Runner.Dir != "/srv/acme/router" {
		t.Fatalf("disallowed repo change runner info: %+v", gotRepo.Runner)
	}
	// Picking the runner is refused before anything is recorded, saying what
	// it allows and what to do instead (audit 5211.2).
	if _, err := r.s.DecideRequest(r.ctx, r.ana, repoChg.Ref, RequestDecision{Decision: "approve", ApplyPath: "runner"}); !IsInvalid(err) ||
		!strings.Contains(err.Error(), "/srv/acme/router") ||
		!strings.Contains(err.Error(), "/projects") ||
		!strings.Contains(err.Error(), "--apply pr") {
		t.Fatalf("explicit runner apply in a disallowed dir: %v", err)
	}
	if still, _ := r.s.GetRequest(r.ctx, r.ana, repoChg.Ref, 0); still.State != RequestOpen {
		t.Fatalf("request state changed after refusal: %s", still.State)
	}
	applied, err := r.s.DecideRequest(r.ctx, r.ana, repoChg.Ref, RequestDecision{Decision: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if applied.State != RequestApplied || applied.ApplyPath != "pr" || applied.Result.PRURL == "" {
		t.Fatalf("disallowed real dir auto fallback: state=%s path=%q result=%+v err=%q", applied.State, applied.ApplyPath, applied.Result, applied.Error)
	}

	// 4. Windows backslash session cwd matches forward-slash AllowedDirs.
	r.env.runner(r.ana, "winbox", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"C:/projects"}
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
	if gotWin.Runner == nil || gotWin.Runner.Allowed == nil || !*gotWin.Runner.Allowed {
		t.Fatalf("Windows backslash cwd should be allowed: %+v", gotWin.Runner)
	}
}
