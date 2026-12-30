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

// WP-2947: verify allowedCheckoutQ and escapeMachinePlaces under skewed
// agent_sessions cardinality and both sparse and dense agent_runs tables:
//   - both queries use their covering partial indexes with exact machine/repo
//     search constraints, zero main-table seeks or scans, and agent_sessions
//     as the driving table of the agent_runs join (both before and after
//     ANALYZE), and migration 0420 drops agent_sessions_nonworktree;
//   - allowedCheckoutQ enforces user, machine (NOCASE), and repo (NOCASE)
//     semantics, while escapeMachinePlaces enforces user, machine (NOCASE),
//     worktree = 0, and cwd != ” on both the direct and agent_runs-joined
//     branches.
func TestAllowedCheckoutAndEscapeMachinePlacesQueryPlans(t *testing.T) {
	t.Parallel()
	r := newReqEnv(t)
	other := r.bob
	otherProj := r.project(r.ana, "OTH", "kanban")
	runIssue := r.issue(r.ana, IssueInput{Project: otherProj.Key, Title: "run-linked"})
	now := r.s.nowMS()

	// Seed a skewed distribution across users, machines, repos, and worktrees:
	// ~75% on host-a + org/app-a, ~15% on host-b, ~8% on host-c, ~2% on host-d.
	// Newer negative fixtures below exercise each filter predicate individually.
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
	pickMachine := func(i int) string {
		switch p := i % 100; {
		case p < 75:
			return "host-a"
		case p < 90:
			return "host-b"
		case p < 98:
			return "host-c"
		default:
			return "host-d"
		}
	}
	pickRepo := func(i int) string {
		switch p := (i * 7) % 100; {
		case p < 70:
			return "Org/app-a"
		case p < 85:
			return "Org/app-b"
		case p < 95:
			return "Org/app-c"
		default:
			return "Org/app-d"
		}
	}
	var hostBNonWTIDs []int64
	for i := range 800 {
		m := pickMachine(i)
		repo := pickRepo(i)
		wt := 1
		if i%5 == 0 {
			wt = 0
		}
		at := now - int64(i+50)*1000
		cwd := fmt.Sprintf("/projects/ana/%s/%s/wt%d", m, repo, wt)
		root := fmt.Sprintf("/projects/ana/%s/%s", m, repo)
		res, err := stmt.ExecContext(r.ctx, r.ana.ID(), r.p.ID, fmt.Sprintf("sess-%d", i), m, repo, cwd, root, wt, at-500, at)
		if err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if m == "host-b" && wt == 0 {
			if id, idErr := res.LastInsertId(); idErr == nil {
				hostBNonWTIDs = append(hostBNonWTIDs, id)
			}
		}
	}
	// Exact behavioral fixtures with newer timestamps:
	// 1. Target user+machine+repo checkout (non-worktree, direct project_id).
	if _, err := stmt.ExecContext(r.ctx, r.ana.ID(), r.p.ID, "target-direct", "host-b", "Org/app-a",
		"/projects/ana/host-b/direct", "/projects/ana/host-b/target-root", 0, now-20000, now-10000); err != nil {
		_ = stmt.Close()
		_ = tx.Rollback()
		t.Fatal(err)
	}
	// 2. Target user+machine non-worktree session with project_id IS NULL,
	//    reachable ONLY via agent_runs -> issues (second UNION ALL branch).
	resRunSess, err := stmt.ExecContext(r.ctx, r.ana.ID(), nil, "target-run-joined", "host-b", "Org/app-b",
		"/projects/ana/host-b/via-run", "", 0, now-19000, now-9000)
	if err != nil {
		_ = stmt.Close()
		_ = tx.Rollback()
		t.Fatal(err)
	}
	runSessID, _ := resRunSess.LastInsertId()
	// 3. Negative rows that are NEWER than target-direct, covering every
	//    filter predicate for allowedCheckoutQ (user_id, machine, repo) and
	//    both UNION ALL branches of escapeMachinePlaces (user_id, machine,
	//    worktree=0, cwd!='').
	if _, err := stmt.ExecContext(r.ctx, r.ana.ID(), r.p.ID, "neg-other-repo", "host-b", "Org/app-b",
		"/projects/ana/host-b/other-repo", "/projects/ana/host-b/other-repo-root", 0, now-8000, now-1500); err != nil {
		_ = stmt.Close()
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err := stmt.ExecContext(r.ctx, r.ana.ID(), r.p.ID, "neg-other-machine", "host-c", "Org/app-a",
		"/projects/ana/host-c/newer", "/projects/ana/host-c/newer-root", 0, now-8000, now-2000); err != nil {
		_ = stmt.Close()
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err := stmt.ExecContext(r.ctx, other.ID(), r.p.ID, "neg-other-user", "host-b", "Org/app-a",
		"/projects/bob/host-b/newer", "/projects/bob/host-b/newer-root", 0, now-8000, now-1000); err != nil {
		_ = stmt.Close()
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err := stmt.ExecContext(r.ctx, r.ana.ID(), r.p.ID, "neg-worktree", "host-b", "Org/app-a",
		"/projects/ana/host-b/worktree-only", "", 1, now-8000, now-1500); err != nil {
		_ = stmt.Close()
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err := stmt.ExecContext(r.ctx, r.ana.ID(), r.p.ID, "neg-empty-cwd", "host-b", "Org/app-a",
		"", "", 0, now-8000, now-1500); err != nil {
		_ = stmt.Close()
		_ = tx.Rollback()
		t.Fatal(err)
	}
	// Negative sessions with project_id IS NULL linked to agent_runs below so
	// dropping y.user_id, y.machine, y.worktree=0, or y.cwd!='' on the joined
	// branch leaks into escapeMachinePlaces.
	var negRunSessIDs []int64
	for _, neg := range []struct {
		uid     int64
		cliID   string
		machine string
		cwd     string
		wt      int
	}{
		{other.ID(), "neg-run-other-user", "host-b", "/projects/bob/host-b/via-run", 0},
		{r.ana.ID(), "neg-run-other-machine", "host-c", "/projects/ana/host-c/via-run", 0},
		{r.ana.ID(), "neg-run-worktree", "host-b", "/projects/ana/host-b/via-run-wt1", 1},
		{r.ana.ID(), "neg-run-empty-cwd", "host-b", "", 0},
	} {
		resNeg, err := stmt.ExecContext(r.ctx, neg.uid, nil, neg.cliID, neg.machine, "Org/app-b",
			neg.cwd, "", neg.wt, now-8000, now-1500)
		if err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if id, idErr := resNeg.LastInsertId(); idErr == nil {
			negRunSessIDs = append(negRunSessIDs, id)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	assertPlans := func(phase string) {
		t.Helper()
		explain := func(name, query string, args ...any) []string {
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
			return lines
		}

		checkoutLines := explain(phase+"/allowedCheckoutQ", allowedCheckoutSQL, r.ana.ID(), "HOST-B", "org/app-a")
		checkoutPlan := strings.Join(checkoutLines, "\n  ")
		wantCheckout := "SEARCH agent_sessions USING COVERING INDEX agent_sessions_checkout_lookup (user_id=? AND machine=? AND repo=?)"
		if !strings.Contains(checkoutPlan, wantCheckout) {
			t.Errorf("%s allowedCheckoutQ missing %q:\n  %s", phase, wantCheckout, checkoutPlan)
		}
		for _, bad := range []string{"SCAN agent_sessions", "USING INDEX agent_sessions_", "USE TEMP B-TREE FOR GROUP BY"} {
			if strings.Contains(checkoutPlan, bad) {
				t.Errorf("%s allowedCheckoutQ contains forbidden %q:\n  %s", phase, bad, checkoutPlan)
			}
		}

		escapeLines := explain(phase+"/escapeMachinePlaces", escapeMachinePlacesSQL, r.ana.ID(), "HOST-B", r.ana.ID(), "HOST-B")
		escapePlan := strings.Join(escapeLines, "\n  ")
		wantDirect := "SEARCH agent_sessions USING COVERING INDEX agent_sessions_nonworktree_machine (user_id=? AND machine=? AND project_id>?)"
		wantJoinedY := "SEARCH y USING COVERING INDEX agent_sessions_nonworktree_machine (user_id=? AND machine=?)"
		for _, want := range []string{wantDirect, wantJoinedY} {
			if !strings.Contains(escapePlan, want) {
				t.Errorf("%s escapeMachinePlacesSQL missing %q:\n  %s", phase, want, escapePlan)
			}
		}
		// Verify join order in the second UNION ALL branch: y (agent_sessions)
		// must be the outer driving step before indexed lookup on r (agent_runs).
		yIdx, rIdx := -1, -1
		for idx, line := range escapeLines {
			if yIdx < 0 && strings.Contains(line, wantJoinedY) {
				yIdx = idx
			}
			if rIdx < 0 && strings.Contains(line, "SEARCH r ") {
				rIdx = idx
			}
		}
		if yIdx < 0 || rIdx < 0 || yIdx >= rIdx {
			t.Errorf("%s escapeMachinePlacesSQL join order must drive from y before indexed SEARCH r (yIdx=%d, rIdx=%d):\n  %s", phase, yIdx, rIdx, escapePlan)
		}
		for _, bad := range []string{"SCAN agent_sessions", "SCAN y", "SCAN r ", "USING INDEX agent_sessions_", "USING INTEGER PRIMARY KEY"} {
			// Ignore the expected issues PK lookup; forbid PK lookup on agent_sessions/y.
			if bad == "USING INTEGER PRIMARY KEY" {
				for _, line := range escapeLines {
					if (strings.Contains(line, "SEARCH agent_sessions ") || strings.Contains(line, "SEARCH y ")) && strings.Contains(line, bad) {
						t.Errorf("%s escapeMachinePlacesSQL fell back to rowid lookup on agent_sessions:\n  %s", phase, escapePlan)
					}
				}
				continue
			}
			if strings.Contains(escapePlan, bad) {
				t.Errorf("%s escapeMachinePlacesSQL contains forbidden %q:\n  %s", phase, bad, escapePlan)
			}
		}
	}

	// Verify migration 0420 installed both covering partial indexes and dropped
	// the superseded agent_sessions_nonworktree index.
	var oldIdxCount, newIdxCount int
	if err := r.s.db.R.QueryRowContext(r.ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'agent_sessions_nonworktree'`).Scan(&oldIdxCount); err != nil {
		t.Fatalf("check old index: %v", err)
	}
	if oldIdxCount != 0 {
		t.Errorf("agent_sessions_nonworktree should be dropped by migration 0420, found %d", oldIdxCount)
	}
	if err := r.s.db.R.QueryRowContext(r.ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name IN ('agent_sessions_checkout_lookup', 'agent_sessions_nonworktree_machine')`).Scan(&newIdxCount); err != nil {
		t.Fatalf("check new indexes: %v", err)
	}
	if newIdxCount != 2 {
		t.Errorf("expected both 0420 indexes in sqlite_master, found %d", newIdxCount)
	}

	// 1. Before ANALYZE, then after ANALYZE with sparse agent_runs (including
	//    the negative run-linked sessions so joined-branch predicates are tested).
	assertPlans("before-analyze")
	for _, negSID := range negRunSessIDs {
		if _, err := r.s.db.W.ExecContext(r.ctx,
			`INSERT INTO agent_runs (issue_id, agent, session_id, started_at) VALUES (?, 'claude', ?, ?)`,
			runIssue.ID, negSID, now-1500); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 5 {
		sid := runSessID
		if i > 0 && len(hostBNonWTIDs) > 0 {
			sid = hostBNonWTIDs[i%len(hostBNonWTIDs)]
		}
		if _, err := r.s.db.W.ExecContext(r.ctx,
			`INSERT INTO agent_runs (issue_id, agent, session_id, started_at) VALUES (?, 'claude', ?, ?)`,
			runIssue.ID, sid, now-int64(i)*1000); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.s.db.W.ExecContext(r.ctx, "ANALYZE"); err != nil {
		t.Fatalf("ANALYZE (sparse agent_runs): %v", err)
	}
	assertPlans("after-analyze-sparse-runs")

	// 2. After ANALYZE with dense agent_runs (1200 rows, many more than
	//    sessions per machine) to verify join order still drives from the
	//    covering partial index on agent_sessions.
	txRuns, err := r.s.db.W.BeginTx(r.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	runStmt, err := txRuns.PrepareContext(r.ctx,
		`INSERT INTO agent_runs (issue_id, agent, session_id, started_at) VALUES (?, 'claude', ?, ?)`)
	if err != nil {
		_ = txRuns.Rollback()
		t.Fatal(err)
	}
	for i := range 1200 {
		sid := runSessID
		if len(hostBNonWTIDs) > 0 && i%4 != 0 {
			sid = hostBNonWTIDs[i%len(hostBNonWTIDs)]
		}
		if _, err := runStmt.ExecContext(r.ctx, runIssue.ID, sid, now-int64(i+10)*1000); err != nil {
			_ = runStmt.Close()
			_ = txRuns.Rollback()
			t.Fatal(err)
		}
	}
	_ = runStmt.Close()
	if err := txRuns.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.ExecContext(r.ctx, "ANALYZE"); err != nil {
		t.Fatalf("ANALYZE (dense agent_runs): %v", err)
	}
	assertPlans("after-analyze-dense-runs")

	// Behavioral checks:
	// 1. allowedCheckoutQ must honor user_id + machine (NOCASE) + repo (NOCASE)
	//    and ignore newer rows from other users or machines.
	rn := r.env.runner(r.ana, "HOST-B", func(reg *RunnerRegistration) { reg.AllowedDirs = []string{"/projects"} })
	gotRoot, err := r.s.allowedCheckoutQ(r.ctx, r.s.db.R, r.ana.ID(), rn, "org/app-a", nil)
	if err != nil || gotRoot != "/projects/ana/host-b/target-root" {
		t.Fatalf("allowedCheckoutQ = (%q, %v), want (/projects/ana/host-b/target-root, nil)", gotRoot, err)
	}

	// 2. escapeMachinePlaces must include both the direct non-worktree place
	//    and the agent_runs-joined place for (ana, host-b), and exclude other
	//    users, other machines, worktree=1 rows, and empty-cwd rows.
	places, err := r.s.escapeMachinePlaces(r.ctx, r.ana.ID(), "HOST-B")
	if err != nil {
		t.Fatalf("escapeMachinePlaces: %v", err)
	}
	var sawDirect, sawJoined bool
	for _, pl := range places {
		if pl.ProjectID == r.p.ID && pl.Dir == "/projects/ana/host-b/direct" {
			sawDirect = true
		}
		if pl.ProjectID == otherProj.ID && pl.Dir == "/projects/ana/host-b/via-run" {
			sawJoined = true
		}
		if strings.HasPrefix(pl.Dir, "/projects/bob/") {
			t.Errorf("escapeMachinePlaces leaked another user's dir: %+v", pl)
		}
		if strings.HasPrefix(pl.Dir, "/projects/ana/host-c/") || strings.HasPrefix(pl.Dir, "/projects/ana/host-a/") || strings.HasPrefix(pl.Dir, "/projects/ana/host-d/") {
			t.Errorf("escapeMachinePlaces leaked another machine's dir: %+v", pl)
		}
		if strings.HasSuffix(pl.Dir, "/wt1") || pl.Dir == "/projects/ana/host-b/worktree-only" || pl.Dir == "/projects/ana/host-b/via-run-wt1" {
			t.Errorf("escapeMachinePlaces leaked worktree=1 dir: %+v", pl)
		}
		if pl.Dir == "" {
			t.Errorf("escapeMachinePlaces returned empty dir: %+v", pl)
		}
	}
	if !sawDirect || !sawJoined {
		t.Errorf("escapeMachinePlaces missing expected places (sawDirect=%v, sawJoined=%v); got %d places", sawDirect, sawJoined, len(places))
	}
}
