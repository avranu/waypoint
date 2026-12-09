package core

import (
	"encoding/json"
	"strings"
	"testing"
)

const jobWorktree = "/home/u/.cache/waypoint/runner/work/job12517-2063317048"

// jobAgent is an agent of ana's whose session runs in a runner job's
// worktree on machine, in a checkout of repo ("" for none).
func (r *reqEnv) jobAgent(machine, cwd, repo string) *Actor {
	r.t.Helper()
	ag := agentActor(r.ana, "anthropic/opus")
	res, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook(machine, "job-"+cwd+repo, "SessionStart", func(h *HookEvent) {
		h.Cwd, h.Repo, h.Branch, h.Worktree = cwd, repo, "t3/e81bc2b7", true
	})})
	if err != nil {
		r.t.Fatal(err)
	}
	a := *ag
	a.Session = res.Session
	return &a
}

// checkout records a session of ana's in a persistent checkout of repo at cwd.
func (r *reqEnv) checkout(machine, cwd, repo string) {
	r.t.Helper()
	if _, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook(machine, "co-"+cwd, "SessionStart", func(h *HookEvent) {
		h.Cwd, h.Repo = cwd, repo
	})}); err != nil {
		r.t.Fatal(err)
	}
}

// runDir runs cell n of a request filed by ag and returns the directory of
// the command job ana's runner rn gets, or RunCell's error.
func (r *reqEnv) runDir(ag *Actor, rn *Runner, cells ...CellInput) func(n int) (string, error) {
	r.t.Helper()
	q, _, err := r.s.CreateRequest(r.ctx, ag, RequestInput{Kind: RequestCommand, Title: "Run", Cells: cells})
	if err != nil {
		r.t.Fatal(err)
	}
	return func(n int) (string, error) {
		r.t.Helper()
		if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, n, ""); err != nil {
			if w := r.poll(r.ana, rn, RunnerPoll{}); w.Job != nil {
				r.t.Fatalf("RunCell failed (%v) but queued %s", err, w.Job.Input)
			}
			return "", err
		}
		w := r.poll(r.ana, rn, RunnerPoll{})
		var cj CommandJob
		if w.Job == nil || json.Unmarshal(w.Job.Input, &cj) != nil {
			r.t.Fatalf("no command job: %+v", w)
		}
		if _, err := r.s.FinishRunnerJob(r.ctx, r.ana, w.Job.ID, RunnerFinish{State: "done"}); err != nil {
			r.t.Fatal(err)
		}
		return cj.Dir, nil
	}
}

// WP-2279: a command filed from a runner job runs in the same place in a
// persistent checkout the runner allows, not in the job's worktree, which
// is gone and which no runner allows.
func TestCommandFromRunnerJobRunsInAllowedCheckout(t *testing.T) {
	r := newReqEnv(t)
	rn := r.env.runner(r.ana, "box1", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/repos"} })
	r.checkout("box1", "/srv/repos/ImageInn/web", "Robin/ImageInn") // started in a subdirectory
	r.checkout("box1", "/elsewhere/ImageInn", "Robin/ImageInn")     // not allowed
	run := r.runDir(r.jobAgent("box1", jobWorktree, "Robin/ImageInn"), rn,
		CellInput{Command: "make test"},
		CellInput{Command: "make migrate", Dir: jobWorktree + "/db"},
		CellInput{Command: "ls", Dir: "/srv/repos/other"})
	for n, want := range map[int]string{1: "/srv/repos/ImageInn", 2: "/srv/repos/ImageInn/db", 3: "/srv/repos/other"} {
		if got, err := run(n); err != nil || got != want {
			t.Errorf("cell %d ran in %q (%v), want %q", n, got, err, want)
		}
	}

	// An --allow directory named after the repository is its checkout; an
	// objective run's worktree is a job's too.
	rn2 := r.env.runner(r.ana, "box2", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/x", "/srv/imageinn"} })
	run = r.runDir(r.jobAgent("box2", "/home/u/.cache/waypoint/runner/work/job7-obj-99", "Robin/ImageInn"), rn2, CellInput{Command: "make"})
	if got, err := run(1); err != nil || got != "/srv/imageinn" {
		t.Errorf("ran in %q (%v)", got, err)
	}
}

// A command from a job in no repository (a host-level docker pull) runs in
// the runner's allowed directory when it has exactly one; otherwise, as
// with a repository the runner has no checkout of, it fails saying what to
// do and queues nothing.
func TestCommandFromRunnerJobNeverGuessesADirectory(t *testing.T) {
	r := newReqEnv(t)
	one := r.env.runner(r.ana, "box1", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/repos"} })
	two := r.env.runner(r.ana, "box2", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/a", "/srv/b"} })

	if got, err := r.runDir(r.jobAgent("box1", jobWorktree, ""), one, CellInput{Command: "docker pull img:1"})(1); err != nil || got != "/srv/repos" {
		t.Fatalf("host-level command ran in %q (%v)", got, err)
	}
	for _, c := range []struct {
		rn            *Runner
		repo, dir, in string
	}{
		{two, "", "", "names no repository"},
		{one, "", jobWorktree + "/db", "names no repository"},
		{one, "Robin/ImageInn", "", "box1 allows no checkout of Robin/ImageInn"},
	} {
		_, err := r.runDir(r.jobAgent(c.rn.Name, jobWorktree, c.repo), c.rn, CellInput{Command: "make", Dir: c.dir})(1)
		if !IsInvalid(err) || !strings.Contains(err.Error(), c.in) || !strings.Contains(err.Error(), "file it again with --dir") {
			t.Errorf("%+v: %v", c, err)
		}
	}
	// The failure is on the run, for the person who pressed Run.
	var msg string
	if err := r.s.db.R.QueryRow(`SELECT error FROM request_cell_runs WHERE state = 'failed' ORDER BY id DESC LIMIT 1`).Scan(&msg); err != nil || !strings.HasPrefix(msg, "Couldn't choose where to run it: it was filed from runner job worktree "+jobWorktree) {
		t.Errorf("run error = %q (%v)", msg, err)
	}
}

// Only the worktrees the runner makes move: a directory that merely looks
// like one is the runner's --allow check's to judge, as before.
func TestCommandDirLeavesOtherDirsAlone(t *testing.T) {
	r := newReqEnv(t)
	r.env.runner(r.ana, "box1", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/repos"} })
	for _, dir := range []string{"/home/robin/work/job24-2026", "/srv/runner/work/jobs-1", "/srv/runner/work/job1-x", "relative/dir", ""} {
		if got, err := r.s.commandDir(r.ctx, r.ana.ID(), "box1", dir, "Robin/ImageInn"); err != nil || got != dir {
			t.Errorf("commandDir(%q) = %q, %v", dir, got, err)
		}
	}
	if _, err := r.s.commandDir(r.ctx, r.ana.ID(), "nobox", jobWorktree, ""); err != ErrNoRunner {
		t.Errorf("no runner on the machine: %v", err)
	}
}

// A cmd-ok watch from a runner job's session polls in the checkout too.
func TestCmdOKWatchFromRunnerJobUsesCheckout(t *testing.T) {
	r := newReqEnv(t)
	rn := r.env.runner(r.ana, "box1", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/repos/ImageInn"} })
	r.env.runner(r.ana, "box2", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/a", "/srv/b"} })
	for machine, want := range map[string]string{"box1": "/srv/repos/ImageInn", "box2": ""} {
		q, _, err := r.s.CreateRequest(r.ctx, r.jobAgent(machine, jobWorktree, "Robin/ImageInn"), RequestInput{Kind: RequestCommand, Title: "Run", Cells: []CellInput{{Command: "make"}}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.s.AddRequestWatch(r.ctx, r.ana, q.Ref, WatchInput{Kind: WatchCmdOK, Target: "true"})
		var stored string
		_ = r.s.db.R.QueryRow(`SELECT dir FROM request_watches WHERE request_id = ?`, q.ID).Scan(&stored)
		if want == "" {
			if !IsInvalid(err) || stored != "" {
				t.Errorf("%s: err %v, stored %q", machine, err, stored)
			}
		} else if err != nil || stored != want {
			t.Errorf("%s: stored %q (%v), want %q", machine, stored, err, want)
		}
	}
	// The poll reaches the runner, in that directory.
	r.s.CheckRequestWatches(r.ctx)
	w := r.poll(r.ana, rn, RunnerPoll{})
	var cj CommandJob
	if w.Job == nil || json.Unmarshal(w.Job.Input, &cj) != nil || cj.Dir != "/srv/repos/ImageInn" || cj.Command != "true" {
		t.Fatalf("poll job: %+v", w.Job)
	}
}
