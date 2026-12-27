package core

import (
	"encoding/json"
	"fmt"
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

// checkout records a session of ana's at cwd in a checkout of repo whose
// root, as git reports it, is root ("" as from a wp too old to send it).
func (r *reqEnv) checkout(machine, cwd, root, repo string) {
	r.t.Helper()
	if _, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook(machine, "co-"+cwd+root, "SessionStart", func(h *HookEvent) {
		h.Cwd, h.Root, h.Repo = cwd, root, repo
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
// checkout a session on the machine recorded and the runner allows, not in
// the job's worktree, which is gone and which no runner allows.
func TestCommandFromRunnerJobRunsInAllowedCheckout(t *testing.T) {
	r := newReqEnv(t)
	rn := r.env.runner(r.ana, "box1", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/repos"} })
	r.checkout("box1", "/srv/repos/ImageInn/web", "/srv/repos/ImageInn", "Robin/ImageInn") // started in a subdirectory
	r.checkout("box1", "/elsewhere/ImageInn", "/elsewhere/ImageInn", "Robin/ImageInn")     // not allowed
	run := r.runDir(r.jobAgent("box1", jobWorktree, "Robin/ImageInn"), rn,
		CellInput{Command: "make test"},
		CellInput{Command: "make migrate", Dir: jobWorktree + "/db"},
		CellInput{Command: "ls", Dir: "/srv/repos/other"})
	for n, want := range map[int]string{1: "/srv/repos/ImageInn", 2: "/srv/repos/ImageInn/db", 3: "/srv/repos/other"} {
		if got, err := run(n); err != nil || got != want {
			t.Errorf("cell %d ran in %q (%v), want %q", n, got, err, want)
		}
	}
}

// Audit 3959.1: nothing is picked by its name. An --allow directory named
// after the repository is not its checkout; the root git reported is, even
// when a package directory inside it shares the repository's name; and a
// runner whose cache is elsewhere has its jobs' worktrees recognised from
// the work directory it reported.
func TestCommandFromRunnerJobUsesRecordedRootNotNames(t *testing.T) {
	r := newReqEnv(t)
	// (a) /srv/other-owner/app is allowed and named app; x/app's checkout is /srv/mine/code.
	a := r.env.runner(r.ana, "boxa", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/other-owner/app", "/srv/mine"} })
	r.checkout("boxa", "/srv/mine/code/cmd", "/srv/mine/code", "x/app")
	r.checkout("boxa", "/srv/mine/stale", "", "x/app") // a session from a wp too old to send its root
	if got, err := r.runDir(r.jobAgent("boxa", jobWorktree, "x/app"), a, CellInput{Command: "make"})(1); err != nil || got != "/srv/mine/code" {
		t.Errorf("(a) ran in %q (%v)", got, err)
	}
	// (b) psf/requests keeps its package in requests/requests.
	b := r.env.runner(r.ana, "boxb", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/repos"} })
	r.checkout("boxb", "/srv/repos/requests/requests", "/srv/repos/requests", "psf/requests")
	if got, err := r.runDir(r.jobAgent("boxb", jobWorktree+"/src", "psf/requests"), b, CellInput{Command: "pytest"})(1); err != nil || got != "/srv/repos/requests/src" {
		t.Errorf("(b) ran in %q (%v)", got, err)
	}
	// (c) WAYPOINT_RUNNER_CACHE=/mnt/wp-cache: its jobs are /mnt/wp-cache/work/job…
	c := r.env.runner(r.ana, "boxc", func(reg *RunnerRegistration) {
		reg.AllowedDirs, reg.WorkDir = []string{"/srv/repos"}, "/mnt/wp-cache/work/"
	})
	if c.WorkDir != "/mnt/wp-cache/work" {
		t.Fatalf("work dir stored as %q", c.WorkDir)
	}
	r.checkout("boxc", "/srv/repos/ImageInn", "/srv/repos/ImageInn", "Robin/ImageInn")
	if got, err := r.runDir(r.jobAgent("boxc", "/mnt/wp-cache/work/job1-2", "Robin/ImageInn"), c, CellInput{Command: "make"}, CellInput{Command: "ls", Dir: "/mnt/wp-cache/work/job1-obj-3/head/web"})(2); err != nil || got != "/srv/repos/ImageInn/web" {
		t.Errorf("(c) ran in %q (%v)", got, err)
	}
	// A recorded root inside a job's worktree is never a checkout.
	d := r.env.runner(r.ana, "boxd", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/mnt"}; reg.WorkDir = "/mnt/c/work" })
	r.checkout("boxd", "/mnt/c/work/job5-6", "/mnt/c/work/job5-6", "Robin/ImageInn")
	if _, err := r.runDir(r.jobAgent("boxd", "/mnt/c/work/job7-8/db", "Robin/ImageInn"), d, CellInput{Command: "make"})(1); !IsInvalid(err) {
		t.Errorf("(d) %v", err)
	}
}

// A command filed at the top of a job's worktree with no checkout to run
// it in (a host-level docker pull, from a job in a repository or not) runs
// in the runner's allowed directory when it has exactly one; otherwise it
// fails saying what to do and queues nothing.
func TestCommandFromRunnerJobNeverGuessesADirectory(t *testing.T) {
	r := newReqEnv(t)
	one := r.env.runner(r.ana, "box1", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/repos"} })
	two := r.env.runner(r.ana, "box2", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/a", "/srv/b"} })

	for _, repo := range []string{"", "Robin/ImageInn"} {
		if got, err := r.runDir(r.jobAgent("box1", jobWorktree, repo), one, CellInput{Command: "docker pull img:1"})(1); err != nil || got != "/srv/repos" {
			t.Fatalf("host-level command from a job in %q ran in %q (%v)", repo, got, err)
		}
	}
	for _, c := range []struct {
		rn            *Runner
		repo, dir, in string
	}{
		{two, "", "", "names no repository (box2 allows /srv/a, /srv/b)"},
		{one, "", jobWorktree + "/db", "names no repository"},
		{two, "Robin/ImageInn", "", "no session on box2 recorded a checkout of Robin/ImageInn that it allows"},
		{one, "Robin/ImageInn", jobWorktree + "/db", "no session on box1 recorded a checkout of Robin/ImageInn"},
	} {
		_, err := r.runDir(r.jobAgent(c.rn.Name, jobWorktree, c.repo), c.rn, CellInput{Command: "make", Dir: c.dir})(1)
		if !IsInvalid(err) || !strings.Contains(err.Error(), c.in) || !strings.Contains(err.Error(), "file it again with --dir") {
			t.Errorf("%+v: %v", c, err)
		}
	}
	// The failure is on the run, for the person who pressed Run.
	var msg string
	if err := r.s.db.R.QueryRow(`SELECT error FROM request_cell_runs WHERE state = 'failed' ORDER BY id DESC LIMIT 1`).Scan(&msg); err != nil || !strings.HasPrefix(msg, "Couldn't choose where to run it: it was filed in runner job worktree "+jobWorktree) {
		t.Errorf("run error = %q (%v)", msg, err)
	}
}

// Audit 3959.2: the request says where Run runs a command from a job's
// worktree, or why it can't, in the list and on its page, before anyone
// runs it; and each run says where it ran.
func TestRequestShowsWhereRunRunsIt(t *testing.T) {
	r := newReqEnv(t)
	rn := r.env.runner(r.ana, "box1", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/repos"} })
	r.checkout("box1", "/srv/repos/ImageInn", "/srv/repos/ImageInn", "Robin/ImageInn")
	q, _, err := r.s.CreateRequest(r.ctx, r.jobAgent("box1", jobWorktree, "Robin/ImageInn"), RequestInput{Kind: RequestCommand, Title: "Run", Cells: []CellInput{
		{Command: "make"}, {Command: "ls", Dir: "/srv/repos/other"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	cells := func() [][]*RequestCell {
		got, err := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
		if err != nil {
			t.Fatal(err)
		}
		page, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{})
		if err != nil || len(page.Requests) == 0 {
			t.Fatalf("list: %v", err)
		}
		return [][]*RequestCell{got.Cells, page.Requests[0].Cells}
	}
	for _, cs := range cells() {
		if len(cs) != 2 || cs[0].RunsIn != "/srv/repos/ImageInn" || cs[0].CantRunIn != "" || cs[1].RunsIn != "" {
			t.Fatalf("cells: %+v %+v", cs[0], cs[1])
		}
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); err != nil {
		t.Fatal(err)
	}
	w := r.poll(r.ana, rn, RunnerPoll{})
	if w.Job == nil {
		t.Fatal("no job")
	}
	if got := cells()[0][0].Runs; len(got) != 1 || got[0].Dir != "/srv/repos/ImageInn" {
		t.Errorf("runs: %+v", got)
	}

	// With nowhere to run it, the request says why.
	r.env.runner(r.ana, "box2", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/a", "/srv/b"} })
	q2, _, err := r.s.CreateRequest(r.ctx, r.jobAgent("box2", jobWorktree, ""), RequestInput{Kind: RequestCommand, Title: "Run", Cells: []CellInput{{Command: "docker pull x"}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.s.GetRequest(r.ctx, r.ana, q2.Ref, 0)
	if err != nil || got.Cells[0].RunsIn != "" || !strings.Contains(got.Cells[0].CantRunIn, "file it again with --dir") {
		t.Errorf("cell: %+v (%v)", got.Cells[0], err)
	}
}

// Only the worktrees the runner makes move: a directory that merely looks
// like one is the runner's --allow check's to judge, as before.
func TestCommandDirLeavesOtherDirsAlone(t *testing.T) {
	r := newReqEnv(t)
	r.env.runner(r.ana, "box1", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/repos"} })
	r.env.runner(r.ana, "box2", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/srv/repos"}; reg.WorkDir = "/mnt/c/work" })
	for _, dir := range []string{"/home/robin/work/job24-2026", "/srv/runner/work/jobs-1", "/srv/runner/work/job1-x", "/mnt/c/work", "/mnt/c/workjob1-2", "/mnt/c/work/x/job1-2", "relative/dir", ""} {
		for _, box := range []string{"box1", "box2"} {
			if got, err := r.s.commandDir(r.ctx, r.ana.ID(), box, dir, "Robin/ImageInn"); err != nil || got != dir {
				t.Errorf("%s: commandDir(%q) = %q, %v", box, dir, got, err)
			}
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

// WP-2947: allowedCheckoutQ and escapeMachinePlacesSQL must use covering
// partial indexes on agent_sessions (zero main-table seeks) both before and
// after ANALYZE, even with many machines/repos/worktrees for the same user.
func TestAllowedCheckoutAndEscapeMachinePlacesQueryPlans(t *testing.T) {
	t.Parallel()
	r := newReqEnv(t)
	now := r.s.nowMS()

	// Seed skewed agent_sessions rows across multiple machines, repos, and
	// worktrees so ANALYZE has realistic cardinality.
	tx, err := r.s.db.W.BeginTx(r.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(r.ctx, `INSERT INTO agent_sessions
		(user_id, project_id, cli_id, machine, repo, branch, cwd, root, worktree, started_at, last_seen_at)
		VALUES (?, ?, ?, ?, ?, 'main', ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	machines := []string{"eshu", "legba", "chiron", "heka"}
	repos := []string{"Jess/waypoint", "Jess/openllms", "Homelab/infrastructure", "Assistant/JobHunt"}
	for i := range 800 {
		m := machines[i%len(machines)]
		repo := repos[(i/len(machines))%len(repos)]
		wt := 0
		if i%3 == 0 {
			wt = 1
		}
		cwd := fmt.Sprintf("/projects/%s/sub-%d", repo, i%5)
		root := fmt.Sprintf("/projects/%s", repo)
		at := now - int64(i)*1000
		if _, err := stmt.ExecContext(r.ctx, r.ana.ID(), r.p.ID, fmt.Sprintf("sess-%d", i), m, repo, cwd, root, wt, at-500, at); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	explain := func(name, query string, args ...any) string {
		t.Helper()
		rows, err := r.s.db.R.QueryContext(r.ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("%s: EXPLAIN QUERY PLAN failed: %v", name, err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("%s: scan: %v", name, err)
			}
			lines = append(lines, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: rows: %v", name, err)
		}
		return strings.Join(lines, "\n  ")
	}

	check := func(phase string) {
		t.Helper()
		checkoutPlan := explain(phase+"/allowedCheckoutQ", allowedCheckoutSQL, r.ana.ID(), "ESHU", "jess/waypoint")
		if !strings.Contains(checkoutPlan, "COVERING INDEX agent_sessions_checkout_lookup") {
			t.Errorf("%s allowedCheckoutQ did not use covering index agent_sessions_checkout_lookup:\n  %s", phase, checkoutPlan)
		}
		if strings.Contains(checkoutPlan, "USE TEMP B-TREE FOR GROUP BY") {
			t.Errorf("%s allowedCheckoutQ used temp B-tree for GROUP BY:\n  %s", phase, checkoutPlan)
		}

		escapePlan := explain(phase+"/escapeMachinePlaces", escapeMachinePlacesSQL, r.ana.ID(), "ESHU", r.ana.ID(), "ESHU")
		if got := strings.Count(escapePlan, "COVERING INDEX agent_sessions_nonworktree_machine"); got < 2 {
			t.Errorf("%s escapeMachinePlacesSQL expected covering index agent_sessions_nonworktree_machine on both UNION ALL branches (got %d):\n  %s", phase, got, escapePlan)
		}
	}

	check("before-analyze")
	if _, err := r.s.db.W.ExecContext(r.ctx, "ANALYZE"); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}
	check("after-analyze")

	// Behavioral sanity check with mixed-case machine/repo lookup.
	rn := r.env.runner(r.ana, "ESHU", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/projects"} })
	gotRoot, err := r.s.allowedCheckoutQ(r.ctx, r.s.db.R, r.ana.ID(), rn, "jess/waypoint", nil)
	if err != nil || gotRoot != "/projects/Jess/waypoint" {
		t.Fatalf("allowedCheckoutQ = (%q, %v), want (/projects/Jess/waypoint, nil)", gotRoot, err)
	}
	places, err := r.s.escapeMachinePlaces(r.ctx, r.ana.ID(), "ESHU")
	if err != nil || len(places) == 0 {
		t.Fatalf("escapeMachinePlaces = (%d places, %v), want non-empty", len(places), err)
	}
}
