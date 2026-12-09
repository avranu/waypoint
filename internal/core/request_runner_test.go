package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

// runnersFor sets up ana's runner on the session's machine, another of hers
// on a different machine, and the admin's on the same machine name.
func (r *reqEnv) runnersFor() (box, other, adminBox *Runner) {
	r.t.Helper()
	box = r.env.runner(r.ana, "box", nil)
	other = r.env.runner(r.ana, "elsewhere", nil)
	adminBox = r.env.runner(r.admin, "box", nil)
	return
}

func TestCommandCellRunsOnTheDecidersRunner(t *testing.T) {
	r := newReqEnv(t)
	box, other, adminBox := r.runnersFor()
	q := r.ask(RequestInput{Kind: RequestCommand, Title: "Run the migration", Cells: []CellInput{{Command: "make migrate", Dir: "/work/app/db"}, {Command: "make seed"}}})

	got, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, "make migrate ARGS=--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	if run := got.Cells[0].Runs[0]; run.State != "queued" {
		t.Fatalf("run after queueing: %+v", run)
	}
	if w := r.poll(r.ana, other, RunnerPoll{}); w.Job != nil {
		t.Fatalf("ana's runner on another machine took it: %+v", w.Job)
	}
	if w := r.poll(r.admin, adminBox, RunnerPoll{}); w.Job != nil {
		t.Fatalf("the admin's runner of the same name took it: %+v", w.Job)
	}
	w := r.poll(r.ana, box, RunnerPoll{})
	if w.Job == nil || w.Job.Kind != JobCommand {
		t.Fatalf("ana's runner on box didn't get it: %+v", w)
	}
	var cj CommandJob
	if err := json.Unmarshal(w.Job.Input, &cj); err != nil || cj.Command != "make migrate ARGS=--dry-run" || cj.Dir != "/work/app/db" {
		t.Fatalf("job input: %+v %v", cj, err)
	}
	if mid, _ := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0); mid.Cells[0].Runs[0].State != "running" || mid.Cells[0].Runs[0].FinishedAt != nil {
		t.Errorf("run while the job runs: %+v", mid.Cells[0].Runs[0])
	}

	if _, err := r.s.AppendRunnerLog(r.ctx, r.ana, w.Job.ID, 0, "migrating…\nboom\n"); err != nil {
		t.Fatal(err)
	}
	r.setClock(r.clockNow().Add(7 * time.Second))
	three := 3
	if _, err := r.s.FinishRunnerJob(r.ctx, r.ana, w.Job.ID, RunnerFinish{State: "failed", ExitCode: &three, Error: "exit status 3"}); err != nil {
		t.Fatal(err)
	}
	done, err := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	cr := done.Cells[0].Runs[0]
	if cr.State != "failed" || cr.ExitCode == nil || *cr.ExitCode != 3 || cr.Output != "migrating…\nboom\n" || cr.DurationMS != 7000 || cr.FinishedAt == nil {
		t.Fatalf("saved run: %+v", cr)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 2, ""); err != nil {
		t.Fatal(err)
	}
	w2 := r.poll(r.ana, box, RunnerPoll{})
	if w2.Job == nil {
		t.Fatal("second command wasn't handed out")
	}
	_ = json.Unmarshal(w2.Job.Input, &cj)
	if cj.Command != "make seed" || cj.Dir != "/work/app" {
		t.Errorf("second job: %+v", cj)
	}
	zero := 0
	if _, err := r.s.AppendRunnerLog(r.ctx, r.ana, w2.Job.ID, 0, "seeded\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.FinishRunnerJob(r.ctx, r.ana, w2.Job.ID, RunnerFinish{State: "done", ExitCode: &zero}); err != nil {
		t.Fatal(err)
	}
	done, _ = r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if c2 := done.Cells[1].Runs[0]; c2.State != "done" || *c2.ExitCode != 0 || c2.Output != "seeded\n" || len(done.Cells[0].Runs) != 1 {
		t.Errorf("second run: %+v", c2)
	}
}

func TestCommandCellNeedsTheDecidersOwnRunner(t *testing.T) {
	r := newReqEnv(t)
	r.env.runner(r.admin, "box", nil)
	q := r.ask(RequestInput{Kind: RequestCommand, Title: "x", Cells: []CellInput{{Command: "ls"}}})
	_, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, "")
	if !IsInvalid(err) || !strings.Contains(err.Error(), "No runner online on box") {
		t.Fatalf("ana ran it on the admin's runner: %v", err)
	}
	got, _ := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if len(got.Cells[0].Runs) != 1 || got.Cells[0].Runs[0].State != "failed" {
		t.Errorf("runs: %+v", got.Cells[0].Runs)
	}
}

func TestApprovedChangeAppliesThroughARealRunnerJob(t *testing.T) {
	r := newReqEnv(t)
	box, _, _ := r.runnersFor()
	base := "# Rules\n"
	q := claudeMDChange(r, base, "# Rules\nbe brief\n")
	if got, _ := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0); got.Runner == nil || !got.Runner.Online || got.Runner.Machine != "box" {
		t.Fatalf("runner info: %+v", got.Runner)
	}
	got, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != RequestApplying || got.ApplyPath != "runner" {
		t.Fatalf("after approving: %s via %q", got.State, got.ApplyPath)
	}
	w := r.poll(r.ana, box, RunnerPoll{})
	if w.Job == nil || w.Job.Kind != JobApply {
		t.Fatalf("the runner got %+v", w)
	}
	var in ApplyJob
	if err := json.Unmarshal(w.Job.Input, &in); err != nil || in.Dir != "/work/app" || in.Commit != "Tighten the rules" || len(in.Files) != 2 || in.Files[0].BaseSHA != udiff.GitBlobSHA(base) {
		t.Fatalf("apply job: %+v %v", in, err)
	}
	if res := r.stop(); len(res.Deliver) != 0 {
		t.Fatal("told the agent before it was applied")
	}
	if _, err := r.s.FinishRunnerJob(r.ctx, r.ana, w.Job.ID, RunnerFinish{State: "done", Result: json.RawMessage(`{"files":["CLAUDE.md","docs/new.md"],"commit":"abcdef0123456789"}`)}); err != nil {
		t.Fatal(err)
	}
	got, _ = r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if got.State != RequestApplied || got.Result.Commit != "abcdef0123456789" || got.ApplyPath != "runner" {
		t.Fatalf("after the job: %s %+v", got.State, got.Result)
	}
	res := r.stop()
	if len(res.Deliver) != 1 || !strings.Contains(res.Text, "applied in your worktree as commit abcdef01") {
		t.Fatalf("delivery: %q", res.Text)
	}
}

func TestApplyJobBaseMismatchEndsAsConflict(t *testing.T) {
	r := newReqEnv(t)
	box, _, _ := r.runnersFor()
	q := claudeMDChange(r, "# a\n", "# b\n")
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve", ApplyPath: "runner"}); err != nil {
		t.Fatal(err)
	}
	w := r.poll(r.ana, box, RunnerPoll{})
	if w.Job == nil {
		t.Fatal("no job")
	}
	result := json.RawMessage(`{"conflicts":[{"path":"CLAUDE.md","reason":"changed"}]}`)
	if _, err := r.s.FinishRunnerJob(r.ctx, r.ana, w.Job.ID, RunnerFinish{State: "failed", Result: result,
		Error: "Not applied, nothing was written: CLAUDE.md (changed) differs from what the change was made against."}); err != nil {
		t.Fatal(err)
	}
	got, _ := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if got.State != RequestConflict || len(got.Result.Conflicts) != 1 || got.Result.Conflicts[0] != "CLAUDE.md" || !strings.Contains(got.Result.Reason, "CLAUDE.md (changed)") {
		t.Fatalf("conflict: %s %+v", got.State, got.Result)
	}
	if res := r.stop(); len(res.Deliver) != 1 || !strings.Contains(res.Text, "files changed since you made it") {
		t.Fatalf("delivery: %q", res.Text)
	}
	q2 := claudeMDChange(r, "# a\n", "# c\n")
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q2.Ref, RequestDecision{Decision: "approve", ApplyPath: "runner"}); err != nil {
		t.Fatal(err)
	}
	w2 := r.poll(r.ana, box, RunnerPoll{})
	if _, err := r.s.FinishRunnerJob(r.ctx, r.ana, w2.Job.ID, RunnerFinish{State: "failed", Error: "The files are written and staged but the commit failed: no identity"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.s.GetRequest(r.ctx, r.ana, q2.Ref, 0); got.State != RequestFailed || !strings.Contains(got.Error, "commit failed") {
		t.Fatalf("failure: %s %q", got.State, got.Error)
	}
}

// checkoutSession records a persistent checkout of Robin/ImageInn at cwd on machine.
func (r *reqEnv) checkoutSession(machine, cwd string) {
	r.t.Helper()
	ag := agentActor(r.ana, "anthropic/claude-code")
	if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook(machine, "checkout-"+cwd, "SessionStart", func(h *HookEvent) {
		h.Cwd, h.Repo = cwd, "Robin/ImageInn"
	})}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *reqEnv) runnerJobAgent(machine, cliID, cwd, repo string) *Actor {
	r.t.Helper()
	ag := agentActor(r.ana, "anthropic/opus")
	res, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook(machine, cliID, "SessionStart", func(h *HookEvent) {
		h.Cwd = cwd
		h.Repo = repo
		h.Branch = "t3/e81bc2b7"
		h.Worktree = true
	})})
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET project_id = ?, repo = ? WHERE id = ?`, r.p.ID, repo, res.Session); err != nil {
		r.t.Fatal(err)
	}
	a := *ag
	a.Session = res.Session
	return &a
}

// A command that names no repository (host-level, like a docker pull) from an
// ephemeral job worktree runs in the runner's one allowed directory.
func TestCommandCellFromEphemeralRunnerWorkdirFallsBackToAllowedDir(t *testing.T) {
	r := newReqEnv(t)
	runner1 := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/srv/repos"}
	})
	ephemeral := "/home/claude/.cache/waypoint/runner/work/job12517-2063317048"
	ag := r.runnerJobAgent("runner1", "job-12517", ephemeral, "")

	q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{
		Kind:  RequestCommand,
		Title: "Run: docker pull codeql-job:2.27.2-2",
		Cells: []CellInput{{Command: "docker pull codeql-job:2.27.2-2"}},
	})
	if err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	// Agent view must not persist the ephemeral dir or leak runner allowed dirs.
	if q.Cells[0].Dir != "" {
		t.Fatalf("agent CreateRequest cell dir = %q, want empty", q.Cells[0].Dir)
	}
	// Decider view shows the resolved execution directory instead of the ephemeral cwd.
	forAna, err := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if forAna.Cells[0].Dir != "/srv/repos" {
		t.Fatalf("decider GetRequest cell dir = %q, want /srv/repos", forAna.Cells[0].Dir)
	}
	// Agent GetRequest still does not expose runner allowed dirs.
	forAgent, err := r.s.GetRequest(r.ctx, ag, q.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if forAgent.Cells[0].Dir != "" {
		t.Fatalf("agent GetRequest leaked cell dir = %q, want empty", forAgent.Cells[0].Dir)
	}
	// Agent running with personal token (AgentEnv / Session set) must not leak allowed dirs either.
	shellAgent := *r.ana
	shellAgent.AgentEnv = "claude-code"
	forShellAgent, err := r.s.GetRequest(r.ctx, &shellAgent, q.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if forShellAgent.Cells[0].Dir != "" {
		t.Fatalf("agent-shell GetRequest leaked cell dir = %q, want empty", forShellAgent.Cells[0].Dir)
	}

	got, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, "")
	if err != nil {
		t.Fatalf("RunCell failed: %v", err)
	}
	if got.Cells[0].Runs[0].State != "queued" {
		t.Fatalf("run state = %s (%q)", got.Cells[0].Runs[0].State, got.Cells[0].Runs[0].Error)
	}
	w := r.poll(r.ana, runner1, RunnerPoll{})
	if w.Job == nil || w.Job.Kind != JobCommand {
		t.Fatalf("runner1 did not claim command job: %+v", w)
	}
	var cj CommandJob
	if err := json.Unmarshal(w.Job.Input, &cj); err != nil || cj.Command != "docker pull codeql-job:2.27.2-2" || cj.Dir != "/srv/repos" {
		t.Fatalf("job input = %+v (err=%v), want dir /srv/repos", cj, err)
	}
}

// 3881.1/3839.3/3839.7: with no checkout of the repo, or several allowed
// directories and no repo, nothing guesses the runner's first allowed
// directory, which may be another repository.
func TestCommandCellFromEphemeralRunnerWorkdirNeverGuessesAllowedDir(t *testing.T) {
	r := newReqEnv(t)
	runner1 := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/srv/waypoint", "/srv/other"}
	})
	ephemeral := "/home/claude/.cache/waypoint/runner/work/job12517-2063317048"
	run := func(repo, wantErr string) {
		t.Helper()
		ag := r.runnerJobAgent("runner1", "job-"+repo, ephemeral, repo)
		q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{Kind: RequestCommand, Title: "Test", Cells: []CellInput{{Command: "make test"}}})
		if err != nil {
			t.Fatal(err)
		}
		// The decider's view keeps the stored (blank) dir rather than a guess.
		if view, err := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0); err != nil || view.Cells[0].Dir != "" {
			t.Fatalf("decider view dir = %q (err %v), want blank", view.Cells[0].Dir, err)
		}
		_, err = r.s.RunCell(r.ctx, r.ana, q.Ref, 1, "")
		if !IsInvalid(err) || !strings.Contains(err.Error(), wantErr) || !strings.HasPrefix(err.Error(), "Couldn't choose a directory to run it in: ") {
			t.Fatalf("repo %q: RunCell err = %v, want %q", repo, err, wantErr)
		}
		if w := r.poll(r.ana, runner1, RunnerPoll{}); w.Job != nil {
			t.Fatalf("repo %q: a job was queued in %s", repo, w.Job.Input)
		}
	}
	run("Robin/ImageInn", "no allowed checkout of Robin/ImageInn was found on runner1;")
	run("", "allows several (/srv/waypoint, /srv/other)")

	// 3839.6: the cmd-ok watch from such a session is refused up front, and
	// none is stored.
	ag := r.runnerJobAgent("runner1", "job-watch", ephemeral, "Robin/ImageInn")
	q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{Kind: RequestCommand, Title: "Test", Cells: []CellInput{{Command: "make test"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.AddRequestWatch(r.ctx, r.ana, q.Ref, WatchInput{Kind: WatchCmdOK, Target: "true"}); !IsInvalid(err) || !strings.Contains(err.Error(), "no allowed checkout") {
		t.Fatalf("AddRequestWatch: %v", err)
	}
	var watches int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM request_watches`).Scan(&watches); err != nil || watches != 0 {
		t.Fatalf("request_watches rows = %d (err %v), want 0", watches, err)
	}
}

// 3881.2: a machine-less request that two runners could run equally is
// refused rather than sent to whichever registered first.
func TestCommandCellMachineLessAmbiguousRunnersFails(t *testing.T) {
	r := newReqEnv(t)
	for _, name := range []string{"box1", "box2"} {
		r.env.runner(r.ana, name, func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/" + name} })
	}
	noSess := agentActor(r.ana, "anthropic/opus")
	q, _, err := r.s.CreateRequest(r.ctx, noSess, RequestInput{Kind: RequestCommand, Project: r.p.Key, Title: "Pull", Cells: []CellInput{{Command: "docker pull img:1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); !IsInvalid(err) || !strings.Contains(err.Error(), "runners box1, box2 could each run it") {
		t.Fatalf("RunCell: %v", err)
	}
}

// 3881.6/3839.1: an explicit absolute --dir that only looks like a job
// worktree, and isn't the session's own, is not rewritten: the runner's
// --allow check refuses it.
func TestExplicitJobShapedDirOutsideSessionIsNotRewritten(t *testing.T) {
	r := newReqEnv(t)
	r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/repos"} })
	agMain := agentActor(r.ana, "anthropic/claude-code")
	if _, err := r.s.SessionHook(r.ctx, agMain, []HookEvent{hook("runner1", "main", "SessionStart", func(h *HookEvent) {
		h.Cwd, h.Repo = "/srv/repos/ImageInn", "Robin/ImageInn"
	})}); err != nil {
		t.Fatal(err)
	}
	ag := r.runnerJobAgent("runner1", "job-1", "/mnt/nvme/wp-cache/work/job888-55555", "Robin/ImageInn")
	for _, dir := range []string{"/home/robin/work/job24-2026", "/mnt/x/work/job1-2/db"} {
		q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{Kind: RequestCommand, Title: "Run", Cells: []CellInput{{Command: "ls", Dir: dir}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); !IsInvalid(err) || !strings.Contains(err.Error(), "no runner allows "+dir) {
			t.Fatalf("dir %s: RunCell err = %v, want the --allow refusal", dir, err)
		}
	}
	// 3839.10: a --dir inside the session's own custom-cache job worktree is
	// refused when filed, as the CLI refuses it.
	if _, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{Kind: RequestCommand, Title: "Run", Cells: []CellInput{{Command: "ls", Dir: "/mnt/nvme/wp-cache/work/job888-55555/db"}}}); !IsInvalid(err) || !strings.Contains(err.Error(), "inside this runner job's worktree") {
		t.Fatalf("CreateRequest in session job worktree: %v", err)
	}
}

// 3839.11: a broad --allow that contains the runner's own cache does not make
// an ephemeral session cwd usable.
func TestEphemeralCwdUnderBroadAllowIsStillAvoided(t *testing.T) {
	r := newReqEnv(t)
	runner1 := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/home/claude"} })
	agMain := agentActor(r.ana, "anthropic/claude-code")
	if _, err := r.s.SessionHook(r.ctx, agMain, []HookEvent{hook("runner1", "main", "SessionStart", func(h *HookEvent) {
		h.Cwd, h.Repo = "/home/claude/repos/ImageInn", "Robin/ImageInn"
	})}); err != nil {
		t.Fatal(err)
	}
	ag := r.runnerJobAgent("runner1", "job-1", "/home/claude/.cache/waypoint/runner/work/job1-2", "Robin/ImageInn")
	q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{Kind: RequestCommand, Title: "Run", Cells: []CellInput{{Command: "make"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.AddRequestWatch(r.ctx, r.ana, q.Ref, WatchInput{Kind: WatchCmdOK, Target: "true"}); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := r.s.db.R.QueryRow(`SELECT dir FROM request_watches WHERE request_id = ?`, q.ID).Scan(&stored); err != nil || stored != "/home/claude/repos/ImageInn" {
		t.Fatalf("watch dir = %q (err %v)", stored, err)
	}
	if view, _ := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0); view.Cells[0].Dir != "/home/claude/repos/ImageInn" {
		t.Fatalf("decider view dir = %q", view.Cells[0].Dir)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); err != nil {
		t.Fatal(err)
	}
	w := r.poll(r.ana, runner1, RunnerPoll{})
	var cj CommandJob
	if w.Job == nil || json.Unmarshal(w.Job.Input, &cj) != nil || cj.Dir != "/home/claude/repos/ImageInn" {
		t.Fatalf("job = %+v", w.Job)
	}
}

func TestCommandCellFromEphemeralRunnerWorkdirPrefersRepoCheckout(t *testing.T) {
	r := newReqEnv(t)
	runner1 := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/srv/repos"}
	})
	agMain := agentActor(r.ana, "anthropic/claude-code")
	// Persistent main checkout session (worktree = false).
	if _, err := r.s.SessionHook(r.ctx, agMain, []HookEvent{hook("runner1", "main-checkout", "SessionStart", func(h *HookEvent) {
		h.Cwd = "/srv/repos/ImageInn"
		h.Repo = "Robin/ImageInn"
		h.Worktree = false
	})}); err != nil {
		t.Fatal(err)
	}
	r.setClock(r.clockNow().Add(time.Minute))
	// Each newer row below is an allowed path ending in the repo name, so it
	// would be returned ahead of the main checkout if the filter it names were
	// removed (3839.12). Linked worktree: the SQL worktree = 0 filter.
	if _, err := r.s.SessionHook(r.ctx, agMain, []HookEvent{hook("runner1", "wt-checkout", "SessionStart", func(h *HookEvent) {
		h.Cwd = "/srv/repos/worktrees/ImageInn"
		h.Repo = "Robin/ImageInn"
		h.Worktree = true
	})}); err != nil {
		t.Fatal(err)
	}
	r.setClock(r.clockNow().Add(time.Minute))
	// Ephemeral runner workdir under an allowed root: the IsRunnerWorkdir guard in findAllowedRepoDir.
	if _, err := r.s.SessionHook(r.ctx, agMain, []HookEvent{hook("runner1", "eph-nonwt", "SessionStart", func(h *HookEvent) {
		h.Cwd = "/srv/repos/runner/work/job999-111111/ImageInn"
		h.Repo = "Robin/ImageInn"
		h.Worktree = false
	})}); err != nil {
		t.Fatal(err)
	}
	r.setClock(r.clockNow().Add(time.Minute))
	// Newer worktree=0 session outside AllowedDirs (exercises dirAllowed filter in findAllowedRepoDir).
	if _, err := r.s.SessionHook(r.ctx, agMain, []HookEvent{hook("runner1", "outside-allow", "SessionStart", func(h *HookEvent) {
		h.Cwd = "/elsewhere/ImageInn"
		h.Repo = "Robin/ImageInn"
		h.Worktree = false
	})}); err != nil {
		t.Fatal(err)
	}
	r.setClock(r.clockNow().Add(time.Minute))
	// Owned by bob on the same machine: the user_id = ? owner filter.
	agBob := agentActor(r.bob, "anthropic/claude-code")
	if _, err := r.s.SessionHook(r.ctx, agBob, []HookEvent{hook("runner1", "bob-checkout", "SessionStart", func(h *HookEvent) {
		h.Cwd = "/srv/repos/bob/ImageInn"
		h.Repo = "Robin/ImageInn"
		h.Worktree = false
	})}); err != nil {
		t.Fatal(err)
	}

	ag := r.runnerJobAgent("runner1", "job-12517", "/home/claude/.cache/waypoint/runner/work/job12517-2063317048", "Robin/ImageInn")
	q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{
		Kind:  RequestCommand,
		Title: "Run migrations",
		Cells: []CellInput{
			{Command: "docker pull codeql-job:2.27.2-2"},
			{Command: "make migrate", Dir: "db"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); err != nil {
		t.Fatalf("RunCell 1: %v", err)
	}
	w1 := r.poll(r.ana, runner1, RunnerPoll{})
	if w1.Job == nil {
		t.Fatal("runner1 did not claim job 1")
	}
	var cj CommandJob
	_ = json.Unmarshal(w1.Job.Input, &cj)
	if cj.Dir != "/srv/repos/ImageInn" {
		t.Fatalf("cell 1 dir = %q, want /srv/repos/ImageInn", cj.Dir)
	}
	zero := 0
	if _, err := r.s.FinishRunnerJob(r.ctx, r.ana, w1.Job.ID, RunnerFinish{State: "done", ExitCode: &zero}); err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 2, ""); err != nil {
		t.Fatalf("RunCell 2: %v", err)
	}
	w2 := r.poll(r.ana, runner1, RunnerPoll{})
	if w2.Job == nil {
		t.Fatal("runner1 did not claim job 2")
	}
	_ = json.Unmarshal(w2.Job.Input, &cj)
	if cj.Dir != "/srv/repos/ImageInn/db" {
		t.Fatalf("cell 2 dir = %q, want /srv/repos/ImageInn/db", cj.Dir)
	}
}

func TestCommandCellFromEphemeralRunnerWorkdirPrefersMatchingAllowedDir(t *testing.T) {
	r := newReqEnv(t)
	runner1 := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/srv/waypoint", "/srv/ImageInn"}
	})
	ag := r.runnerJobAgent("runner1", "job-42", "/home/claude/.cache/waypoint/runner/work/job42-obj-999", "Robin/ImageInn")
	q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{
		Kind:  RequestCommand,
		Title: "Run scan",
		Cells: []CellInput{{Command: "make scan"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); err != nil {
		t.Fatalf("RunCell: %v", err)
	}
	w := r.poll(r.ana, runner1, RunnerPoll{})
	if w.Job == nil {
		t.Fatal("runner1 did not claim job")
	}
	var cj CommandJob
	_ = json.Unmarshal(w.Job.Input, &cj)
	if cj.Dir != "/srv/ImageInn" {
		t.Fatalf("dir = %q, want /srv/ImageInn", cj.Dir)
	}
}

func TestCommandCellFromEphemeralWorkdirRelativeDirWithoutRepoCheckoutFailsClearly(t *testing.T) {
	r := newReqEnv(t)
	runner1 := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/srv/repos"}
	})
	ag := r.runnerJobAgent("runner1", "job-12517", "/home/claude/.cache/waypoint/runner/work/job12517-2063317048", "Robin/ImageInn")
	q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{
		Kind:  RequestCommand,
		Title: "Run migration",
		Cells: []CellInput{{Command: "make migrate", Dir: "db"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.s.RunCell(r.ctx, r.ana, q.Ref, 1, "")
	if !IsInvalid(err) || !strings.Contains(err.Error(), "no allowed checkout") {
		t.Fatalf("expected clear error about missing repo checkout, got: %v", err)
	}
	// Failed run must be recorded and no runner job enqueued.
	got, err := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Cells[0].Runs) != 1 || got.Cells[0].Runs[0].State != "failed" || !strings.Contains(got.Cells[0].Runs[0].Error, "no allowed checkout") {
		t.Fatalf("failed run record = %+v", got.Cells[0].Runs)
	}
	if w := r.poll(r.ana, runner1, RunnerPoll{}); w.Job != nil {
		t.Fatalf("unexpected runner job enqueued after resolve failure: %+v", w.Job)
	}
}

func TestCreateRequestRejectsEphemeralAndInvalidCellDirs(t *testing.T) {
	r := newReqEnv(t)
	bad := []string{
		"/home/claude/.cache/waypoint/runner/work/job12517-2063317048",
		"/home/claude/.cache/waypoint/runner/work/job12517-2063317048/sub",
		"/home/claude/.cache/waypoint/runner/work/job42-obj-987654",
		`C:\Users\alice\AppData\Local\waypoint\runner\work\job1-2`,
		`./C:/Users/alice/AppData/Local/waypoint/runner/work/job1-2`,
		"./C:/other/dir",
		"./C:relative",
		`\\server\share`,
		"../etc",
		`..\etc`,
		"db/../../etc",
		"/work/../etc",
		"C:relative",
		"/work\x00bad",
		"/work\nbad",
		"/work\rbad",
		"/" + strings.Repeat("a", 512), // 513 bytes (over 512 limit)
		"/" + strings.Repeat("a", 999), // checkCells' old 1000 limit no longer applies
		"/work/\xff",                   // invalid UTF-8 would reach the runner as U+FFFD
	}
	for _, d := range bad {
		if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:  RequestCommand,
			Title: "Run",
			Cells: []CellInput{{Command: "ls", Dir: d}},
		}); !IsInvalid(err) {
			t.Errorf("CreateRequest with dir %q succeeded or wrong error: %v", d, err)
		}
	}
	// None of the rejected inputs may have persisted a request row.
	if page, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{State: "all"}); err != nil || page.Total != 0 {
		t.Fatalf("rejected CreateRequest calls wrote %d rows (err=%v)", page.Total, err)
	}
	// 512-byte boundary, ".", "./db/", and ordinary ~/work/job24-2026 are accepted.
	max512 := "/" + strings.Repeat("a", 511)
	q, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:  RequestCommand,
		Title: "Run",
		Cells: []CellInput{
			{Command: "ls", Dir: "."},
			{Command: "make", Dir: "./db/"},
			{Command: "pwd", Dir: max512},
			{Command: "pwd", Dir: "/home/robin/work/job24-2026"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRequest valid dirs: %v", err)
	}
	if q.Cells[0].Dir != "" || q.Cells[1].Dir != "db" || q.Cells[2].Dir != max512 || q.Cells[3].Dir != "/home/robin/work/job24-2026" {
		t.Fatalf("normalized cell dirs = %q, %q, %dB, %q", q.Cells[0].Dir, q.Cells[1].Dir, len(q.Cells[2].Dir), q.Cells[3].Dir)
	}
}

func TestCommandCellRelativeDirInNormalSessionAndDisallowedExplicitDir(t *testing.T) {
	r := newReqEnv(t)
	box, _, _ := r.runnersFor()
	q := r.ask(RequestInput{
		Kind:  RequestCommand,
		Title: "Run commands",
		Cells: []CellInput{
			{Command: "make migrate", Dir: "db"},
			{Command: "cat /etc/hosts", Dir: "/etc"},
		},
	})
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); err != nil {
		t.Fatalf("relative dir in normal session failed: %v", err)
	}
	w := r.poll(r.ana, box, RunnerPoll{})
	if w.Job == nil {
		t.Fatal("box did not claim relative-dir job")
	}
	var cj CommandJob
	_ = json.Unmarshal(w.Job.Input, &cj)
	if cj.Dir != "/work/app/db" {
		t.Fatalf("resolved relative dir = %q, want /work/app/db", cj.Dir)
	}
	// Explicit disallowed absolute dir must still fail with runner --allow error.
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 2, ""); !IsInvalid(err) || !strings.Contains(err.Error(), "no runner allows /etc") {
		t.Fatalf("explicit disallowed dir: got %v, want no runner allows /etc", err)
	}
}

func TestCmdOKWatchFromEphemeralRunnerWorkdir(t *testing.T) {
	r := newReqEnv(t)
	runner1 := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/srv/repos"}
	})
	r.checkoutSession("runner1", "/srv/repos/ImageInn")
	ag := r.runnerJobAgent("runner1", "job-12517", "/home/claude/.cache/waypoint/runner/work/job12517-2063317048", "Robin/ImageInn")
	q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{
		Kind:  RequestCommand,
		Title: "Pull image",
		Cells: []CellInput{{Command: "docker pull codeql-job:2.27.2-2"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.AddRequestWatch(r.ctx, r.ana, q.Ref, WatchInput{Kind: WatchCmdOK, Target: "docker image inspect codeql-job:2.27.2-2"}); err != nil {
		t.Fatalf("AddRequestWatch cmd-ok: %v", err)
	}
	// Verify checkWatch persisted the resolved directory rather than the ephemeral cwd.
	var storedDir string
	if err := r.s.db.R.QueryRow(`SELECT dir FROM request_watches WHERE request_id = ?`, q.ID).Scan(&storedDir); err != nil {
		t.Fatal(err)
	}
	if storedDir != "/srv/repos/ImageInn" {
		t.Fatalf("stored request_watches.dir = %q, want /srv/repos/ImageInn", storedDir)
	}
	r.s.CheckRequestWatches(r.ctx)
	w := r.poll(r.ana, runner1, RunnerPoll{})
	if w.Job == nil || w.Job.Kind != JobCommand {
		t.Fatalf("runner1 did not claim cmd-ok watch job: %+v", w)
	}
	var cj CommandJob
	_ = json.Unmarshal(w.Job.Input, &cj)
	if cj.Dir != "/srv/repos/ImageInn" {
		t.Fatalf("watch job dir = %q, want /srv/repos/ImageInn", cj.Dir)
	}
}

func TestIsRunnerWorkdirTable(t *testing.T) {
	cases := []struct {
		dir  string
		want bool
	}{
		{"/home/claude/.cache/waypoint/runner/work/job12517-2063317048", true},
		{"/home/claude/.cache/waypoint/runner/work/job12517-2063317048/", true},
		{"/home/claude/.cache/waypoint/runner/work/job12517-2063317048/sub/dir", true},
		{"/home/claude/.cache/waypoint/runner/work/job42-obj-987654", true},
		{"/mnt/nvme/RUNNER/WORK/Job99-OBJ-12345/nested", true},
		{`C:\Users\alice\AppData\Local\waypoint\runner\work\job1-2`, true},
		// Persistent user dirs without runner/ are NOT misclassified by IsRunnerWorkdir.
		{"/home/robin/work/job24-2026", false},
		{"/mnt/nvme/wp-cache/work/job99-12345", false},
		{"/home/claude/repos/waypoint", false},
		{"/home/claude/runner/work/job-x", false},
		{"/home/claude/runner/work/jobs1-2", false},
		{"/home/claude/runner/work/job1-", false},
		{"/home/claude/runner/work/job1-abc", false},
		{"/home/claude/runner/workx/job1-2", false},
		{"relative/runner/work/job1-2", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsRunnerWorkdir(tc.dir); got != tc.want {
			t.Errorf("IsRunnerWorkdir(%q) = %v, want %v", tc.dir, got, tc.want)
		}
	}
}

func TestCommandCellCustomCacheSubdirTrimAndLegacyEphemeralRow(t *testing.T) {
	r := newReqEnv(t)
	runner1 := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/srv/repos"}
	})
	// Prior persistent session ran in a subdirectory of the repo checkout.
	agMain := agentActor(r.ana, "anthropic/claude-code")
	if _, err := r.s.SessionHook(r.ctx, agMain, []HookEvent{hook("runner1", "subdir-sess", "SessionStart", func(h *HookEvent) {
		h.Cwd = "/srv/repos/ImageInn/web"
		h.Repo = "Robin/ImageInn"
		h.Worktree = false
	})}); err != nil {
		t.Fatal(err)
	}
	// Runner job using a custom WAYPOINT_RUNNER_CACHE without a "runner/" segment.
	customWork := "/mnt/nvme/wp-cache/work/job888-55555"
	ag := r.runnerJobAgent("runner1", "job-888", customWork, "Robin/ImageInn")
	q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{
		Kind:  RequestCommand,
		Title: "Run migration",
		Cells: []CellInput{{Command: "make migrate", Dir: "db"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a legacy DB row that stored an ephemeral absolute dir + subdir.
	if _, err := r.s.db.W.Exec(`UPDATE request_cells SET dir = ? WHERE request_id = ?`, customWork+"/db", q.ID); err != nil {
		t.Fatal(err)
	}
	// Decider GetRequest displays the trimmed repo root + preserved "db" subdir.
	view, err := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if view.Cells[0].Dir != "/srv/repos/ImageInn/db" {
		t.Fatalf("decider GetRequest legacy cell dir = %q, want /srv/repos/ImageInn/db", view.Cells[0].Dir)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); err != nil {
		t.Fatalf("RunCell legacy ephemeral cell: %v", err)
	}
	w := r.poll(r.ana, runner1, RunnerPoll{})
	if w.Job == nil {
		t.Fatal("runner1 did not claim legacy cell job")
	}
	var cj CommandJob
	_ = json.Unmarshal(w.Job.Input, &cj)
	if cj.Dir != "/srv/repos/ImageInn/db" {
		t.Fatalf("legacy cell job dir = %q, want /srv/repos/ImageInn/db", cj.Dir)
	}
}

func TestCommandCellMultiRunnerSelectionAndPinningWithoutMachine(t *testing.T) {
	r := newReqEnv(t)
	// Two online runners both allow /srv/repos, but only box2 has the repo checkout.
	box1 := r.env.runner(r.ana, "box1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/srv/repos"}
	})
	box2 := r.env.runner(r.ana, "box2", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/srv/repos"}
	})
	// Attach a single repo to project so sessionless requests resolve repo via project_repos.
	f, err := r.s.CreateForge(r.ctx, r.admin, ForgeInput{Kind: ptr("github")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.AddProjectRepo(r.ctx, r.admin, r.p.Key, f.ID, "Robin/ImageInn", false); err != nil {
		t.Fatal(err)
	}
	agMain := agentActor(r.ana, "anthropic/claude-code")
	if _, err := r.s.SessionHook(r.ctx, agMain, []HookEvent{hook("box2", "b2-main", "SessionStart", func(h *HookEvent) {
		h.Cwd = "/srv/repos/ImageInn"
		h.Repo = "Robin/ImageInn"
		h.Worktree = false
	})}); err != nil {
		t.Fatal(err)
	}
	// File command request without a session (machine == ""), so RunCell must pick box2 and pin it.
	noSessAgent := agentActor(r.ana, "anthropic/opus")
	q, _, err := r.s.CreateRequest(r.ctx, noSessAgent, RequestInput{
		Kind:    RequestCommand,
		Project: r.p.Key,
		Title:   "Run migration",
		Cells:   []CellInput{{Command: "make migrate", Dir: "db"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); err != nil {
		t.Fatalf("RunCell multi-runner: %v", err)
	}
	// box1 must NOT be able to steal the pinned job even though it also allows /srv/repos.
	if w1 := r.poll(r.ana, box1, RunnerPoll{}); w1.Job != nil {
		t.Fatalf("box1 stole job pinned to box2: %+v", w1.Job)
	}
	w2 := r.poll(r.ana, box2, RunnerPoll{})
	if w2.Job == nil {
		t.Fatal("box2 did not receive pinned job")
	}
	var cj CommandJob
	_ = json.Unmarshal(w2.Job.Input, &cj)
	if cj.Dir != "/srv/repos/ImageInn/db" {
		t.Fatalf("job dir = %q, want /srv/repos/ImageInn/db", cj.Dir)
	}
}

func TestLegacyEphemeralCmdOKWatchRecoversOnPoll(t *testing.T) {
	r := newReqEnv(t)
	runner1 := r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/srv/repos"}
	})
	r.checkoutSession("runner1", "/srv/repos/ImageInn")
	ephemeral := "/home/claude/.cache/waypoint/runner/work/job12517-2063317048"
	ag := r.runnerJobAgent("runner1", "job-12517", ephemeral, "Robin/ImageInn")
	q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{
		Kind:  RequestCommand,
		Title: "Pull image",
		Cells: []CellInput{{Command: "docker pull codeql-job:2.27.2-2"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.AddRequestWatch(r.ctx, r.ana, q.Ref, WatchInput{Kind: WatchCmdOK, Target: "docker image inspect codeql-job:2.27.2-2"}); err != nil {
		t.Fatal(err)
	}
	// Overwrite watch dir to simulate a pre-existing legacy row with ephemeral dir.
	if _, err := r.s.db.W.Exec(`UPDATE request_watches SET dir = ? WHERE request_id = ?`, ephemeral, q.ID); err != nil {
		t.Fatal(err)
	}
	r.s.CheckRequestWatches(r.ctx)
	w := r.poll(r.ana, runner1, RunnerPoll{})
	if w.Job == nil {
		t.Fatal("runner1 did not claim recovered legacy watch job")
	}
	var cj CommandJob
	_ = json.Unmarshal(w.Job.Input, &cj)
	if cj.Dir != "/srv/repos/ImageInn" {
		t.Fatalf("recovered watch job dir = %q, want /srv/repos/ImageInn", cj.Dir)
	}
}

func TestPersistentUserWorkJobDirUnderAllowedRootIsNotSkipped(t *testing.T) {
	r := newReqEnv(t)
	box := r.env.runner(r.ana, "box", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/home/robin/work"}
	})
	ag := agentActor(r.ana, "anthropic/claude-code")
	res, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", "user-job-dir", "SessionStart", func(h *HookEvent) {
		h.Cwd = "/home/robin/work/job24-2026"
		h.Repo = "robin/job24"
		h.Worktree = false
	})})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET project_id = ? WHERE id = ?`, r.p.ID, res.Session); err != nil {
		t.Fatal(err)
	}
	a := *ag
	a.Session = res.Session
	q, _, err := r.s.CreateRequest(r.ctx, &a, RequestInput{
		Kind:  RequestCommand,
		Title: "Run build",
		Cells: []CellInput{{Command: "make build"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); err != nil {
		t.Fatalf("RunCell in persistent ~/work/job24-2026: %v", err)
	}
	w := r.poll(r.ana, box, RunnerPoll{})
	if w.Job == nil {
		t.Fatal("box did not claim job")
	}
	var cj CommandJob
	_ = json.Unmarshal(w.Job.Input, &cj)
	if cj.Dir != "/home/robin/work/job24-2026" {
		t.Fatalf("dir = %q, want /home/robin/work/job24-2026", cj.Dir)
	}
}

func TestCommandCellMultiRunnerPrefersOnlineOverOffline(t *testing.T) {
	r := newReqEnv(t)
	offline := r.env.runner(r.ana, "offline-box", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/srv/offline"}
	})
	online := r.env.runner(r.ana, "online-box", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/srv/online"}
	})
	// Mark offline-box as stale so it is offline while online-box stays online.
	stale := r.clockNow().Add(-5 * time.Minute).UnixMilli()
	if _, err := r.s.db.W.Exec(`UPDATE runners SET last_seen_at = ? WHERE id = ?`, stale, offline.ID); err != nil {
		t.Fatal(err)
	}
	noSess := agentActor(r.ana, "anthropic/opus")
	q, _, err := r.s.CreateRequest(r.ctx, noSess, RequestInput{
		Kind:    RequestCommand,
		Project: r.p.Key,
		Title:   "Pull image",
		Cells:   []CellInput{{Command: "docker pull img:1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// A sessionless blank dir shows the dir it will run in (3839.14).
	if view, err := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0); err != nil || view.Cells[0].Dir != "/srv/online" {
		t.Fatalf("decider view dir = %q (err %v), want /srv/online", view.Cells[0].Dir, err)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); err != nil {
		t.Fatalf("RunCell: %v", err)
	}
	w := r.poll(r.ana, online, RunnerPoll{})
	if w.Job == nil {
		t.Fatal("online-box did not receive job")
	}
	var cj CommandJob
	_ = json.Unmarshal(w.Job.Input, &cj)
	if cj.Dir != "/srv/online" {
		t.Fatalf("dir = %q, want /srv/online", cj.Dir)
	}
}

func TestCommandDirErrorAndFallbackBranches(t *testing.T) {
	r := newReqEnv(t)
	ephemeral := "/home/claude/.cache/waypoint/runner/work/job12517-2063317048"
	ag := r.runnerJobAgent("runner1", "job-err", ephemeral, "Robin/ImageInn")
	q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{
		Kind:  RequestCommand,
		Title: "Pull",
		Cells: []CellInput{{Command: "docker pull x"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. No runner on machine: GetRequest ignores resolve error (keeps dir empty),
	//    RunCell returns No runner online, and cmd-ok AddRequestWatch returns No runner online.
	if view, err := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0); err != nil || view.Cells[0].Dir != "" {
		t.Fatalf("GetRequest with no runner: dir=%q err=%v", view.Cells[0].Dir, err)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); !IsInvalid(err) || !strings.Contains(err.Error(), "No runner online on runner1") {
		t.Fatalf("RunCell no runner: %v", err)
	}
	if _, err := r.s.AddRequestWatch(r.ctx, r.ana, q.Ref, WatchInput{Kind: WatchCmdOK, Target: "true"}); !IsInvalid(err) || !strings.Contains(err.Error(), "No runner online on runner1") {
		t.Fatalf("AddRequestWatch cmd-ok no runner: %v", err)
	}
	var watches int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM request_watches WHERE request_id = ?`, q.ID).Scan(&watches); err != nil || watches != 0 {
		t.Fatalf("rejected cmd-ok watch stored %d rows (err %v)", watches, err)
	}

	// 2. Machine-pinned runner with empty AllowedDirs: clear error on RunCell and pollCommand.
	r.env.runner(r.ana, "runner1", func(reg *RunnerRegistration) {
		reg.AllowedDirs = nil
	})
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); !IsInvalid(err) || !strings.Contains(err.Error(), "allows no directories") {
		t.Fatalf("RunCell empty AllowedDirs: %v", err)
	}
	if _, err := r.s.AddRequestWatch(r.ctx, r.ana, q.Ref, WatchInput{Kind: WatchCmdOK, Target: "true"}); !IsInvalid(err) || !strings.Contains(err.Error(), "allows no directories") {
		t.Fatalf("AddRequestWatch empty AllowedDirs: %v", err)
	}
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM request_watches WHERE request_id = ?`, q.ID).Scan(&watches); err != nil || watches != 0 {
		t.Fatalf("rejected cmd-ok watch stored %d rows (err %v)", watches, err)
	}
	// Legacy ephemeral watch row hits pollCommand resolve error -> records "could not start the check".
	if _, err := r.s.db.W.Exec(`INSERT INTO request_watches(request_id, kind, target, ref_id, every_sec, machine, dir, run_by, next_at, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		q.ID, WatchCmdOK, "true", 0, 60, "runner1", ephemeral, r.ana.ID(), 0, r.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	r.s.CheckRequestWatches(r.ctx)
	var note string
	if err := r.s.db.R.QueryRow(`SELECT note FROM request_watches WHERE request_id = ?`, q.ID).Scan(&note); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(note, "could not start the check") || !strings.Contains(note, "allows no directories") {
		t.Fatalf("pollCommand resolve error note = %q", note)
	}

	// 3. Machine-less request when all runners have empty AllowedDirs.
	noSess := agentActor(r.ana, "anthropic/opus")
	qNoMach, _, err := r.s.CreateRequest(r.ctx, noSess, RequestInput{
		Kind:    RequestCommand,
		Project: r.p.Key,
		Title:   "Migrate",
		Cells:   []CellInput{{Command: "make migrate", Dir: "db"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, qNoMach.Ref, 1, ""); !IsInvalid(err) || !strings.Contains(err.Error(), "allows no directories") {
		t.Fatalf("machine-less empty AllowedDirs: %v", err)
	}

	// 4. Machine-less request with relative Dir when runner has AllowedDirs but no matching repo checkout.
	r.env.runner(r.ana, "other", func(reg *RunnerRegistration) {
		reg.AllowedDirs = []string{"/srv/unrelated"}
	})
	if _, err := r.s.RunCell(r.ctx, r.ana, qNoMach.Ref, 1, ""); !IsInvalid(err) || !strings.Contains(err.Error(), "no allowed checkout") {
		t.Fatalf("machine-less missing checkout: %v", err)
	}
}
