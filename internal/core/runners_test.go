package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func (e *env) runner(a *Actor, name string, mod func(*RunnerRegistration)) *Runner {
	e.t.Helper()
	reg := RunnerRegistration{Name: name, Hostname: name, OS: "linux", Arch: "amd64", Version: "test", AllowedDirs: []string{"/work"}}
	if mod != nil {
		mod(&reg)
	}
	r, err := e.s.RegisterRunner(e.ctx, a, reg)
	if err != nil {
		e.t.Fatalf("register %s: %v", name, err)
	}
	return r
}

func cmdInput(command, dir string) json.RawMessage {
	b, _ := json.Marshal(CommandJob{Command: command, Dir: dir})
	return b
}

func (e *env) enqueue(a *Actor, in RunnerJobInput) *RunnerJob {
	e.t.Helper()
	j, err := e.s.EnqueueRunnerJob(e.ctx, a, in)
	if err != nil {
		e.t.Fatalf("enqueue: %v", err)
	}
	return j
}

func (e *env) poll(a *Actor, r *Runner, in RunnerPoll) *RunnerWork {
	e.t.Helper()
	in.Runner = r.ID
	if in.Wait == nil {
		zero := 0.0
		in.Wait = &zero
	}
	w, err := e.s.RunnerPoll(e.ctx, a, in)
	if err != nil {
		e.t.Fatalf("poll: %v", err)
	}
	return w
}

func TestRegisterRunnerIsIdempotentPerOwnerAndName(t *testing.T) {
	e := newEnv(t)
	bob := e.user("bob", false)
	r1 := e.runner(e.admin, "laptop", func(r *RunnerRegistration) { r.Labels = []string{"gpu"} })
	r2 := e.runner(e.admin, "laptop", func(r *RunnerRegistration) { r.Labels = []string{"gpu", "mac"}; r.Version = "v2" })
	if r1.ID != r2.ID || r2.Version != "v2" || len(r2.Labels) != 2 {
		t.Errorf("same owner+name should update one runner: %+v %+v", r1, r2)
	}
	if r3 := e.runner(bob, "laptop", nil); r3.ID == r1.ID {
		t.Error("another person's runner of the same name is its own runner")
	}
	if !r2.Online || r2.LastSeenAt == nil {
		t.Errorf("registering should mark it online: %+v", r2)
	}
	for _, bad := range []func(*RunnerRegistration){
		func(r *RunnerRegistration) { r.AllowedDirs = []string{"relative/dir"} },
		func(r *RunnerRegistration) { r.AllowedDirs = []string{"/work/../etc"} },
		func(r *RunnerRegistration) { r.AllowedDirs = []string{"/"} },
		func(r *RunnerRegistration) { r.Labels = []string{"has space"} },
		func(r *RunnerRegistration) { r.Name = "  " },
	} {
		reg := RunnerRegistration{Name: "x", AllowedDirs: []string{"/work"}}
		bad(&reg)
		if _, err := e.s.RegisterRunner(e.ctx, e.admin, reg); !IsInvalid(err) {
			t.Errorf("accepted %+v: %v", reg, err)
		}
	}
	agent := &Actor{User: e.admin.User, Agent: "anthropic/claude-code"}
	if _, err := e.s.RegisterRunner(e.ctx, agent, RunnerRegistration{Name: "agentbox"}); err == nil {
		t.Error("an agent registered a runner")
	}
	ro := &Actor{User: e.admin.User, ReadOnly: true}
	if _, err := e.s.RegisterRunner(e.ctx, ro, RunnerRegistration{Name: "ro"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("read-only token: %v", err)
	}
}

func TestRunnerJobsRunOnlyOnTheirOwnersRunners(t *testing.T) {
	e := newEnv(t)
	bob := e.user("bob", false)
	mine := e.runner(e.admin, "mine", nil)
	theirs := e.runner(bob, "theirs", nil)

	if _, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, RunnerJobInput{Kind: JobCommand, RunnerID: theirs.ID, Input: cmdInput("true", "/work")}); !errors.Is(err, ErrForbidden) {
		t.Errorf("job on another person's runner by id: %v", err)
	}
	if _, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, RunnerJobInput{Kind: JobCommand, OwnerID: bob.User.ID, Input: cmdInput("true", "/work")}); !errors.Is(err, ErrForbidden) {
		t.Errorf("job for another owner: %v", err)
	}
	auto := &Actor{User: e.admin.User, Automation: &AutomationRef{ID: 1, Name: "nightly"}}
	if _, err := e.s.EnqueueRunnerJob(e.ctx, auto, RunnerJobInput{Kind: JobCommand, OwnerID: bob.User.ID, Input: cmdInput("true", "/work"), Source: "automation_step", SourceID: 9}); !errors.Is(err, ErrForbidden) {
		t.Errorf("automation job on another person's runner: %v", err)
	}
	j := e.enqueue(bob, RunnerJobInput{Kind: JobCommand, Input: cmdInput("true", "/work"), Source: "automation_step", SourceID: 9})
	if w := e.poll(e.admin, mine, RunnerPoll{}); w.Job != nil {
		t.Errorf("robin's runner took bob's job: %+v", w.Job)
	}
	w := e.poll(bob, theirs, RunnerPoll{})
	if w.Job == nil || w.Job.ID != j.ID || w.Job.Kind != JobCommand {
		t.Fatalf("bob's runner should take it: %+v", w)
	}
	if _, err := e.s.RunnerPoll(e.ctx, bob, RunnerPoll{Runner: mine.ID}); !errors.Is(err, ErrNotFound) {
		t.Errorf("polling someone else's runner: %v", err)
	}
	agent := &Actor{User: e.admin.User, Agent: "anthropic/claude-code"}
	if _, err := e.s.EnqueueRunnerJob(e.ctx, agent, RunnerJobInput{Kind: JobCommand, Input: cmdInput("true", "/work")}); !errors.Is(err, ErrForbidden) {
		t.Errorf("agent enqueued: %v", err)
	}
	carol := e.user("carol", false)
	if _, err := e.s.EnqueueRunnerJob(e.ctx, carol, RunnerJobInput{Kind: JobCommand, Input: cmdInput("true", "/work")}); !errors.Is(err, ErrNoRunner) {
		t.Errorf("no runner: %v", err)
	}
	if _, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, RunnerJobInput{Kind: JobCommand, Label: "gpu", Input: cmdInput("true", "/work")}); !errors.Is(err, ErrNoRunner) {
		t.Errorf("no runner with the label: %v", err)
	}
}

func TestRunnerJobInputIsChecked(t *testing.T) {
	e := newEnv(t)
	e.runner(e.admin, "mine", func(r *RunnerRegistration) {
		r.AllowedDirs = []string{"/work/proj"}
		r.CLIs = []RunnerCLI{{Name: "claude"}}
		r.Features = []string{FeatureConfine}
	})
	apply := func(f FileChange, dir string) json.RawMessage {
		b, _ := json.Marshal(ApplyJob{Dir: dir, Files: []FileChange{f}})
		return b
	}
	agent := func(a AgentJob) json.RawMessage { b, _ := json.Marshal(a); return b }
	for name, in := range map[string]RunnerJobInput{
		"dir outside the allowed ones":  {Kind: JobCommand, Input: cmdInput("ls", "/etc")},
		"dir with ..":                   {Kind: JobCommand, Input: cmdInput("ls", "/work/proj/../../etc")},
		"sibling with the same prefix":  {Kind: JobCommand, Input: cmdInput("ls", "/work/project")},
		"relative dir":                  {Kind: JobCommand, Input: cmdInput("ls", "proj")},
		"empty command":                 {Kind: JobCommand, Input: cmdInput("  ", "/work/proj")},
		"apply path escape":             {Kind: JobApply, Input: apply(FileChange{Path: "../x", Content: "y"}, "/work/proj")},
		"apply into .git":               {Kind: JobApply, Input: apply(FileChange{Path: ".git/hooks/pre-commit", Content: "y"}, "/work/proj")},
		"apply absolute path":           {Kind: JobApply, Input: apply(FileChange{Path: "/etc/passwd", Content: "y"}, "/work/proj")},
		"apply bad base":                {Kind: JobApply, Input: apply(FileChange{Path: "a", BaseSHA: "xyz", Content: "y"}, "/work/proj")},
		"unknown kind":                  {Kind: "shell", Input: cmdInput("ls", "/work/proj")},
		"timeout too long":              {Kind: JobCommand, Timeout: 3 * 3600, Input: cmdInput("ls", "/work/proj")},
		"unknown source":                {Kind: JobCommand, Source: "cron", Input: cmdInput("ls", "/work/proj")},
		"agent without a CLI installed": {Kind: JobAgent, Input: agent(AgentJob{CLI: "codex", Prompt: "hi", Repo: "https://x.test/a/b.git"})},
		"clone of a local path":         {Kind: JobAgent, Input: agent(AgentJob{CLI: "claude", Prompt: "hi", Repo: "/etc"})},
		"clone through ext::":           {Kind: JobAgent, Input: agent(AgentJob{CLI: "claude", Prompt: "hi", Repo: "ext::sh -c touch% /tmp/x"})},
		"option-looking branch":         {Kind: JobAgent, Input: agent(AgentJob{CLI: "claude", Prompt: "hi", Repo: "https://x.test/a/b.git", Branch: "--upload-pack=x"})},
		"branch with a //":              {Kind: JobAgent, Input: agent(AgentJob{CLI: "claude", Prompt: "hi", Repo: "https://x.test/a/b.git", Branch: "a//b"})},
		"branch with a .lock part":      {Kind: JobAgent, Input: agent(AgentJob{CLI: "claude", Prompt: "hi", Repo: "https://x.test/a/b.git", Branch: "a.lock/b"})},
		"branch with a hidden part":     {Kind: JobAgent, Input: agent(AgentJob{CLI: "claude", Prompt: "hi", Repo: "https://x.test/a/b.git", Branch: "a/.b"})},
		"read-only that pushes":         {Kind: JobAgent, Input: agent(AgentJob{CLI: "claude", Prompt: "hi", Repo: "https://x.test/a/b.git", ReadOnly: true, Push: true})},
	} {
		if _, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, in); !IsInvalid(err) {
			t.Errorf("%s: accepted (%v)", name, err)
		}
	}
	e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("ls", "/work/proj/sub/")})
	e.enqueue(e.admin, RunnerJobInput{Kind: JobAgent, Input: agent(AgentJob{CLI: "claude", Prompt: "hi", Repo: "git@git.example.com:a/b.git"})})
	rv := e.enqueue(e.admin, RunnerJobInput{Kind: JobReview, Input: agent(AgentJob{CLI: "claude", Prompt: "review", Repo: "https://x.test/a/b.git", Branch: "x", Push: true})})
	info, err := e.s.GetRunnerJob(e.ctx, e.admin, rv.ID, -1)
	if err != nil || !strings.Contains(string(info.Input), `"read_only":true`) || strings.Contains(string(info.Input), `"push":true`) {
		t.Errorf("review input = %s (%v)", info.Input, err)
	}
}

// An audit's job may run as long as the gateway's agent may, with its
// Haiku helpers (runnerAuditMaxTimeout);
// no other kind's may run past runnerMaxTimeout.
func TestAuditJobTimeoutReachesTheGatewayLimit(t *testing.T) {
	e := newEnv(t)
	e.runner(e.admin, "devhost", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureAudit}
	})
	audit, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git"})
	e.enqueue(e.admin, RunnerJobInput{Kind: JobAudit, Timeout: runnerAuditMaxTimeout, Input: audit})
	if _, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, RunnerJobInput{Kind: JobAudit, Timeout: runnerAuditMaxTimeout + 1, Input: audit}); !IsInvalid(err) {
		t.Errorf("an audit past %d seconds: %v", runnerAuditMaxTimeout, err)
	}
	if _, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, RunnerJobInput{Kind: JobCommand, Timeout: runnerMaxTimeout + 1, Input: cmdInput("ls", "/work")}); !IsInvalid(err) {
		t.Errorf("a command past %d seconds: %v", runnerMaxTimeout, err)
	}
}

func TestClaimGoesInOrderAndHonoursLabelsAndCLIs(t *testing.T) {
	e := newEnv(t)
	plain := e.runner(e.admin, "plain", nil)
	gpu := e.runner(e.admin, "gpu", func(r *RunnerRegistration) {
		r.Labels = []string{"gpu"}
		no := false
		r.CLIs = []RunnerCLI{{Name: "claude", SignedIn: &no}, {Name: "codex"}}
	})
	agent := func(cli string) json.RawMessage {
		b, _ := json.Marshal(AgentJob{CLI: cli, Prompt: "hi", Repo: "https://x.test/a/b.git"})
		return b
	}
	first := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Label: "gpu", Input: cmdInput("train", "/work")})
	second := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("a", "/work")})
	third := e.enqueue(e.admin, RunnerJobInput{Kind: JobAgent, Input: agent("codex")})
	if _, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, RunnerJobInput{Kind: JobAgent, Input: agent("claude")}); !IsInvalid(err) {
		t.Errorf("claude is signed out everywhere: %v", err)
	}

	if w := e.poll(e.admin, plain, RunnerPoll{}); w.Job == nil || w.Job.ID != second.ID {
		t.Errorf("plain runner skips the gpu job and takes the next: %+v", w.Job)
	}
	if w := e.poll(e.admin, plain, RunnerPoll{}); w.Job != nil {
		t.Errorf("plain runner has no codex: %+v", w.Job)
	}
	if w := e.poll(e.admin, gpu, RunnerPoll{}); w.Job == nil || w.Job.ID != first.ID {
		t.Errorf("gpu runner takes the oldest it may: %+v", w.Job)
	}
	zero := 0
	if w := e.poll(e.admin, gpu, RunnerPoll{Free: &zero}); w.Job != nil {
		t.Errorf("a full runner took a job: %+v", w.Job)
	}
	if w := e.poll(e.admin, gpu, RunnerPoll{}); w.Job == nil || w.Job.ID != third.ID {
		t.Errorf("then the codex job: %+v", w.Job)
	}
	got, _ := e.s.GetRunnerJob(e.ctx, e.admin, first.ID, -1)
	if got.State != "running" || got.Runner != "gpu" || got.Attempts != 1 || got.StartedAt == nil {
		t.Errorf("claimed job = %+v", got)
	}
}

func TestClaimLooksPastOlderJobsTheRunnerCantTake(t *testing.T) {
	e := newEnv(t)
	plain := e.runner(e.admin, "plain", nil)
	e.runner(e.admin, "gpu", func(r *RunnerRegistration) { r.Labels = []string{"gpu"} })
	for range 105 {
		e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Label: "gpu", Input: cmdInput("train", "/work")})
	}
	mine := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("a", "/work")})
	if w := e.poll(e.admin, plain, RunnerPoll{}); w.Job == nil || w.Job.ID != mine.ID {
		t.Errorf("the plain runner never reaches its job behind 105 gpu jobs: %+v", w.Job)
	}
}

func TestClaimTakesAuditsAfterEverythingElse(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "devhost", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureAudit}
	})
	audit, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git"})
	var audits []int64
	for range 3 {
		audits = append(audits, e.enqueue(e.admin, RunnerJobInput{Kind: JobAudit, Input: audit}).ID)
	}
	round := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("make check", "/work")})
	var got []int64
	for range 5 {
		w := e.poll(e.admin, r, RunnerPoll{})
		if w.Job == nil {
			break
		}
		got = append(got, w.Job.ID)
	}
	if want := append([]int64{round.ID}, audits...); !slices.Equal(got, want) {
		t.Errorf("claimed %v, want the command first, then the audits oldest first: %v", got, want)
	}
}

func TestHeldPollUsesTheRunnerAsItIsNow(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "mine", nil)
	e.runner(e.admin, "other", nil)
	wait := 1.0
	got := make(chan *RunnerWork, 1)
	go func() {
		w, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &wait})
		if err != nil {
			t.Error(err)
		}
		got <- w
	}()
	time.Sleep(150 * time.Millisecond)
	e.runner(e.admin, "mine", func(r *RunnerRegistration) { r.AllowedDirs = []string{"/elsewhere"} })
	e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("true", "/work")})
	select {
	case w := <-got:
		if w.Job != nil {
			t.Errorf("a held poll claimed a job in a directory the runner no longer allows: %+v", w.Job)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the poll never ended")
	}
}

func TestLongCLIReportDoesNotFailThePoll(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "mine", nil)
	clis := []RunnerCLI{{Name: "claude"}, {Name: "codex"}, {Name: "opencode"}, {Name: "claude"}, {Name: "mystery"}, {Name: "codex"}}
	e.poll(e.admin, r, RunnerPoll{CLIs: &clis})
	got, err := e.s.runnerByID(e.ctx, e.s.db.R, r.ID)
	if err != nil || len(got.CLIs) != 3 {
		t.Errorf("clis = %+v (%v)", got.CLIs, err)
	}
}

func TestPollIsHeldAndWokenByANewJob(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "mine", nil)
	got := make(chan *RunnerWork, 1)
	go func() {
		w, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID})
		if err != nil {
			t.Error(err)
		}
		got <- w
	}()
	select {
	case <-got:
		t.Fatal("poll returned with nothing to do")
	case <-time.After(150 * time.Millisecond):
	}
	j := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("true", "/work")})
	select {
	case w := <-got:
		if w.Job == nil || w.Job.ID != j.ID {
			t.Errorf("woken poll = %+v", w)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the held poll was not woken by the new job")
	}
	short := 0.1
	start := time.Now()
	w := e.poll(e.admin, r, RunnerPoll{Wait: &short})
	if w.Job != nil || time.Since(start) < 90*time.Millisecond {
		t.Errorf("short wait: %+v after %v", w.Job, time.Since(start))
	}
}

func TestLogFinishAndEvents(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "mine", nil)
	sub := e.s.Hub.Subscribe(e.admin.User.ID)
	defer e.s.Hub.Unsubscribe(sub)
	j := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("make", "/work"), Source: "request_cell", SourceID: 42})
	e.poll(e.admin, r, RunnerPoll{})

	ack, err := e.s.AppendRunnerLog(e.ctx, e.admin, j.ID, 0, "hello\n")
	if err != nil || ack.Size != 6 || ack.Cancel {
		t.Fatalf("log: %+v %v", ack, err)
	}
	if ack, _ = e.s.AppendRunnerLog(e.ctx, e.admin, j.ID, 0, "hello\n"); ack.Size != 6 {
		t.Errorf("resent chunk: %+v", ack)
	}
	if ack, _ = e.s.AppendRunnerLog(e.ctx, e.admin, j.ID, 3, "lo\nworld\n"); ack.Size != 12 {
		t.Errorf("overlapping chunk: %+v", ack)
	}
	got, _ := e.s.GetRunnerJob(e.ctx, e.admin, j.ID, 0)
	if got.Log == nil || *got.Log != "hello\nworld\n" || got.LogSize != 12 {
		t.Errorf("log = %v size %d", got.Log, got.LogSize)
	}
	if tail, _ := e.s.GetRunnerJob(e.ctx, e.admin, j.ID, 6); *tail.Log != "world\n" {
		t.Errorf("tail = %q", *tail.Log)
	}
	bob := e.user("bob", false)
	if _, err := e.s.AppendRunnerLog(e.ctx, bob, j.ID, 0, "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob wrote to robin's job: %v", err)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, bob, j.ID, RunnerFinish{State: "done"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob finished robin's job: %v", err)
	}

	zero := 0
	st, err := e.s.FinishRunnerJob(e.ctx, e.admin, j.ID, RunnerFinish{State: "done", ExitCode: &zero, Result: json.RawMessage(`{"exit_code":0}`)})
	if err != nil || st != "done" {
		t.Fatalf("finish: %q %v", st, err)
	}
	var finished *Event
	for len(sub.C) > 0 {
		if ev := <-sub.C; ev.Kind == EvRunnerJobFinished {
			finished = ev
		}
	}
	if finished == nil || finished.Data["job"] != j.ID || finished.Data["state"] != "done" || finished.Data["kind"] != JobCommand ||
		finished.Data["source"] != "request_cell" || finished.Data["source_id"] != int64(42) {
		t.Errorf("finished event = %+v", finished)
	}
	if st, _ := e.s.FinishRunnerJob(e.ctx, e.admin, j.ID, RunnerFinish{State: "failed"}); st != "done" {
		t.Errorf("late report changed the state to %q", st)
	}
	out, err := e.s.RunnerJobByID(e.ctx, e.admin, j.ID)
	if err != nil || out.State != "done" || out.Output != "hello\nworld\n" || string(out.Result) != `{"exit_code":0}` || *out.ExitCode != 0 {
		t.Errorf("job for other parts = %+v %v", out, err)
	}
	if ack, _ := e.s.AppendRunnerLog(e.ctx, e.admin, j.ID, 12, "more"); !ack.Cancel {
		t.Error("log after the end should say stop")
	}
}

func TestLogIsCappedAtOneMegabyte(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "mine", nil)
	j := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("yes", "/work")})
	e.poll(e.admin, r, RunnerPoll{})
	chunk := strings.Repeat("é", 1<<18)
	var off int64
	var ack *LogAck
	for range 4 {
		ack, _ = e.s.AppendRunnerLog(e.ctx, e.admin, j.ID, off, chunk)
		off += int64(len(chunk))
	}
	if !ack.Truncated || ack.Size < runnerLogCap || ack.Size > runnerLogCap+100 {
		t.Errorf("ack = %+v", ack)
	}
	got, _ := e.s.GetRunnerJob(e.ctx, e.admin, j.ID, 0)
	if !strings.HasSuffix(*got.Log, strings.TrimSpace(logTruncated)+"\n") || !strings.HasPrefix(*got.Log, "ééé") {
		t.Errorf("log ends %q", (*got.Log)[len(*got.Log)-40:])
	}
}

// A job Waypoint ended itself (an audit called off) that prints nothing is
// only stopped if the poll says so: its runner uploads no log to be told on
// (WP-870).
func TestPollStopsJobsWaypointEnded(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "mine", nil)
	silent := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("a", "/work")})
	other := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("b", "/work")})
	e.poll(e.admin, r, RunnerPoll{})
	e.poll(e.admin, r, RunnerPoll{Running: []int64{silent.ID}})
	both := []int64{silent.ID, other.ID}
	if w := e.poll(e.admin, r, RunnerPoll{Running: both}); len(w.Cancel) != 0 {
		t.Fatalf("nothing to stop yet: %+v", w.Cancel)
	}
	e.s.cancelStepJob(e.ctx, silent.ID, "The audit was cancelled.")
	if w := e.poll(e.admin, r, RunnerPoll{Running: both}); len(w.Cancel) != 0 {
		t.Errorf("told to stop a job that only just ended: %+v", w.Cancel)
	}
	e.setClock(e.clockNow().Add(runnerEndedGrace + time.Second))
	third := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("c", "/work")})
	w := e.poll(e.admin, r, RunnerPoll{Running: both})
	if len(w.Cancel) != 1 || w.Cancel[0] != silent.ID {
		t.Fatalf("the poll should stop the ended job, and only it: %+v", w.Cancel)
	}
	if w.Job != nil {
		t.Errorf("a poll that stops a job hands out none: %+v", w.Job)
	}
	bob := e.user("bob", false)
	theirs := e.runner(bob, "theirs", nil)
	if w := e.poll(bob, theirs, RunnerPoll{Running: both}); len(w.Cancel) != 0 {
		t.Errorf("a runner was told about a job that isn't its own: %+v", w.Cancel)
	}
	if st, _ := e.s.FinishRunnerJob(e.ctx, e.admin, silent.ID, RunnerFinish{State: "failed"}); st != "cancelled" {
		t.Errorf("state = %s", st)
	}
	if w := e.poll(e.admin, r, RunnerPoll{Running: []int64{other.ID}}); len(w.Cancel) != 0 || w.Job == nil || w.Job.ID != third.ID {
		t.Errorf("the next poll should stop nothing and take the waiting job: %+v", w)
	}
}

// The query that looks the listed ids up is built to their number: one id,
// the most it looks up, and more than that must all bind (audit 543.1).
func TestPollLooksUpAnyNumberOfRunningJobs(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "mine", nil)
	ended := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("a", "/work")})
	e.poll(e.admin, r, RunnerPoll{})
	e.s.cancelStepJob(e.ctx, ended.ID, "The audit was cancelled.")
	e.setClock(e.clockNow().Add(runnerEndedGrace + time.Second))
	for _, n := range []int{1, 2, runnerEndedMax - 1, runnerEndedMax, runnerEndedMax + 1, 3 * runnerEndedMax} {
		ids := []int64{ended.ID}
		for i := 1; i < n; i++ {
			ids = append(ids, ended.ID+int64(i))
		}
		if w := e.poll(e.admin, r, RunnerPoll{Running: ids}); len(w.Cancel) != 1 || w.Cancel[0] != ended.ID {
			t.Errorf("%d ids listed: cancel = %+v", n, w.Cancel)
		}
	}
}

func TestCancel(t *testing.T) {
	e := newEnv(t)
	bob := e.user("bob", false)
	r := e.runner(e.admin, "mine", nil)
	first := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("a", "/work")})
	second := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("b", "/work")})
	e.poll(e.admin, r, RunnerPoll{})

	if _, err := e.s.CancelRunnerJob(e.ctx, bob, second.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob cancelled robin's job: %v", err)
	}
	agent := &Actor{User: e.admin.User, Agent: "anthropic/claude-code"}
	if _, err := e.s.CancelRunnerJob(e.ctx, agent, second.ID); !errors.Is(err, ErrForbidden) {
		t.Errorf("an agent cancelled: %v", err)
	}
	j, err := e.s.CancelRunnerJob(e.ctx, e.admin, second.ID)
	if err != nil || j.State != "cancelled" {
		t.Fatalf("cancel waiting job: %+v %v", j, err)
	}
	j, err = e.s.CancelRunnerJob(e.ctx, e.admin, first.ID)
	if err != nil || j.State != "running" || !j.CancelRequested {
		t.Fatalf("cancel running job: %+v %v", j, err)
	}
	if w := e.poll(e.admin, r, RunnerPoll{}); len(w.Cancel) != 1 || w.Cancel[0] != first.ID {
		t.Errorf("poll should carry the cancel: %+v", w)
	}
	if ack, _ := e.s.AppendRunnerLog(e.ctx, e.admin, first.ID, 0, "x"); !ack.Cancel {
		t.Error("log answer should carry the cancel")
	}
	if st, _ := e.s.FinishRunnerJob(e.ctx, e.admin, first.ID, RunnerFinish{State: "failed"}); st != "cancelled" {
		t.Errorf("state = %s", st)
	}
	if _, err := e.s.CancelRunnerJob(e.ctx, e.admin, first.ID); !IsInvalid(err) {
		t.Errorf("cancelling a finished job: %v", err)
	}
	other := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("c", "/work")})
	e.poll(e.admin, r, RunnerPoll{})
	e.setClock(e.clockNow().Add(10 * time.Minute))
	if j, _ := e.s.CancelRunnerJob(e.ctx, e.admin, other.ID); j.State != "cancelled" {
		t.Errorf("job on an offline runner: %+v", j)
	}
}

func TestOnlineStatusAndExpiry(t *testing.T) {
	e := newEnv(t)
	sub := e.s.Hub.Subscribe(e.admin.User.ID)
	defer e.s.Hub.Unsubscribe(sub)
	status := func() (bool, bool) {
		for len(sub.C) > 0 {
			if ev := <-sub.C; ev.Kind == EvRunnerStatus {
				return ev.Data["online"].(bool), true
			}
		}
		return false, false
	}
	r := e.runner(e.admin, "mine", nil)
	if on, ok := status(); !ok || !on {
		t.Errorf("registering should announce online: %v %v", on, ok)
	}
	e.setClock(e.clockNow().Add(60 * time.Second))
	e.s.CheckRunners(e.ctx)
	if _, ok := status(); ok {
		t.Error("announced a change at 60 s")
	}
	e.setClock(e.clockNow().Add(40 * time.Second))
	e.s.CheckRunners(e.ctx)
	if on, ok := status(); !ok || on {
		t.Errorf("should have gone offline: %v %v", on, ok)
	}
	if got, _ := e.s.GetRunner(e.ctx, e.admin, r.ID); got.Online {
		t.Error("offline runner listed online")
	}
	e.s.CheckRunners(e.ctx)
	if _, ok := status(); ok {
		t.Error("announced offline twice")
	}
	e.poll(e.admin, r, RunnerPoll{})
	if on, ok := status(); !ok || !on {
		t.Errorf("poll should announce online: %v %v", on, ok)
	}

	running := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Timeout: 60, Input: cmdInput("sleep", "/work")})
	e.poll(e.admin, r, RunnerPoll{})
	waiting := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("later", "/work")})
	state := func(id int64) string {
		j, _ := e.s.GetRunnerJob(e.ctx, e.admin, id, -1)
		return j.State
	}
	e.setClock(e.clockNow().Add(60*time.Second + 4*time.Minute))
	e.s.CheckRunners(e.ctx)
	if state(running.ID) != "running" {
		t.Error("expired before timeout + 5 minutes")
	}
	e.setClock(e.clockNow().Add(2 * time.Minute))
	e.s.CheckRunners(e.ctx)
	if state(running.ID) != "expired" {
		t.Errorf("running job past its timeout: %s", state(running.ID))
	}
	if state(waiting.ID) != "queued" {
		t.Errorf("waiting job: %s", state(waiting.ID))
	}
	e.setClock(e.clockNow().Add(24 * time.Hour))
	e.s.CheckRunners(e.ctx)
	if state(waiting.ID) != "expired" {
		t.Errorf("job nobody took in a day: %s", state(waiting.ID))
	}
	n := 0
	for len(sub.C) > 0 {
		if ev := <-sub.C; ev.Kind == EvRunnerJobFinished && ev.Data["state"] == "expired" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("expired events = %d", n)
	}
}

func TestPollFailsJobsTheRunnerLost(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "mine", nil)
	kept := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("a", "/work")})
	lost := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("b", "/work")})
	e.poll(e.admin, r, RunnerPoll{})
	e.poll(e.admin, r, RunnerPoll{})
	e.poll(e.admin, r, RunnerPoll{Running: []int64{}})
	if j, _ := e.s.GetRunnerJob(e.ctx, e.admin, lost.ID, -1); j.State != "running" {
		t.Errorf("failed within the grace period: %s", j.State)
	}
	e.setClock(e.clockNow().Add(time.Minute))
	e.poll(e.admin, r, RunnerPoll{Running: []int64{kept.ID}})
	if j, _ := e.s.GetRunnerJob(e.ctx, e.admin, lost.ID, -1); j.State != "failed" || !strings.Contains(j.Error, "lost") {
		t.Errorf("lost job = %+v", j)
	}
	if j, _ := e.s.GetRunnerJob(e.ctx, e.admin, kept.ID, -1); j.State != "running" {
		t.Errorf("listed job = %s", j.State)
	}
}

func TestDeleteRunnerEndsItsJobs(t *testing.T) {
	e := newEnv(t)
	bob := e.user("bob", false)
	r := e.runner(e.admin, "mine", nil)
	other := e.runner(e.admin, "other", nil)
	targeted := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, RunnerID: r.ID, Input: cmdInput("a", "/work")})
	running := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, RunnerID: r.ID, Input: cmdInput("b", "/work")})
	e.poll(e.admin, r, RunnerPoll{})
	any := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("c", "/work")})
	if err := e.s.DeleteRunner(e.ctx, bob, r.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob removed robin's runner: %v", err)
	}
	if err := e.s.DeleteRunner(e.ctx, e.admin, r.ID); err != nil {
		t.Fatal(err)
	}
	st := func(id int64) string { j, _ := e.s.GetRunnerJob(e.ctx, e.admin, id, -1); return j.State }
	if st(targeted.ID) != "failed" {
		t.Errorf("a job the runner was running = %s", st(targeted.ID))
	}
	if st(running.ID) != "cancelled" {
		t.Errorf("a job waiting for that runner = %s", st(running.ID))
	}
	if st(any.ID) != "queued" {
		t.Errorf("a job for any runner should wait for another: %s", st(any.ID))
	}
	if w := e.poll(e.admin, other, RunnerPoll{}); w.Job == nil || w.Job.ID != any.ID {
		t.Errorf("other runner = %+v", w.Job)
	}
	if _, err := e.s.GetRunner(e.ctx, e.admin, r.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("runner still there: %v", err)
	}
}

func TestListingAndAdminView(t *testing.T) {
	e := newEnv(t)
	bob := e.user("bob", false)
	carol := e.user("carol", false)
	br := e.runner(bob, "bobs", nil)
	e.runner(carol, "carols", nil)
	bj := e.enqueue(bob, RunnerJobInput{Kind: JobCommand, Input: cmdInput("secret --token=abc", "/work"), Source: "manual"})
	e.poll(bob, br, RunnerPoll{})

	if rs, _ := e.s.ListRunners(e.ctx, bob, false); len(rs) != 1 || rs[0].Name != "bobs" || rs[0].Running != 1 {
		t.Errorf("bob's runners = %+v", rs)
	}
	if _, err := e.s.ListRunners(e.ctx, bob, true); !errors.Is(err, ErrForbidden) {
		t.Errorf("a member listed everyone's runners: %v", err)
	}
	if rs, _ := e.s.ListRunners(e.ctx, e.admin, true); len(rs) != 2 {
		t.Errorf("admin sees %d runners", len(rs))
	}
	if _, err := e.s.GetRunner(e.ctx, carol, br.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("carol read bob's runner: %v", err)
	}
	if _, err := e.s.GetRunnerJob(e.ctx, carol, bj.ID, 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("carol read bob's job: %v", err)
	}
	if js, _ := e.s.ListRunnerJobs(e.ctx, carol, RunnerJobFilter{}); len(js) != 0 {
		t.Errorf("carol sees %d jobs", len(js))
	}
	js, err := e.s.ListRunnerJobs(e.ctx, e.admin, RunnerJobFilter{All: true})
	if err != nil || len(js) != 1 || !js[0].Redacted || js[0].Title != "" {
		t.Errorf("admin list = %+v %v", js, err)
	}
	if d, _ := e.s.GetRunnerJob(e.ctx, e.admin, bj.ID, 0); !d.Redacted || len(d.Input) != 0 || d.Log != nil {
		t.Errorf("admin detail = %+v", d)
	}
	if _, err := e.s.ListRunnerJobs(e.ctx, bob, RunnerJobFilter{All: true}); !errors.Is(err, ErrForbidden) {
		t.Errorf("member asked for all jobs: %v", err)
	}
	own, _ := e.s.ListRunnerJobs(e.ctx, bob, RunnerJobFilter{RunnerID: br.ID, States: []string{"running"}, Source: "manual"})
	if len(own) != 1 || own[0].Title != "secret --token=abc" || own[0].CreatedBy == nil || own[0].CreatedBy.Username != "bob" {
		t.Errorf("bob's list = %+v", own)
	}
}

// A person's cancel keeps its reason when Waypoint cancels the job again: the
// reason is what stops a held review opening its pull request (WP-752).
func TestRunnerJobFirstCancelReasonStays(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "mine", nil)
	j := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("a", "/work")})
	e.poll(e.admin, r, RunnerPoll{})
	if _, err := e.s.CancelRunnerJob(e.ctx, e.admin, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.cancelRunnerJob(e.ctx, &Actor{User: e.admin.User}, j.ID, "No runner finished it within 12 minutes."); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, j.ID, RunnerFinish{State: "cancelled", Error: "killed"}); err != nil {
		t.Fatal(err)
	}
	got, _ := e.s.GetRunnerJob(e.ctx, e.admin, j.ID, 0)
	if !strings.HasPrefix(got.Error, roundCancelledBy) {
		t.Fatalf("error = %q", got.Error)
	}
}

// A job's result is kept up to RunnerResultMax and refused over it with the
// words the runner reads to send less (WP-1320): an audit's result holds its
// helpers' runs, which passed the old 256 KB.
func TestFinishRunnerJobResultLimit(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "mine", nil)
	j := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("make", "/work")})
	e.poll(e.admin, r, RunnerPoll{})
	over := json.RawMessage(`{"pad":"` + strings.Repeat("x", RunnerResultMax) + `"}`)
	_, err := e.s.FinishRunnerJob(e.ctx, e.admin, j.ID, RunnerFinish{State: "done", Result: over})
	if !IsInvalid(err) || !strings.Contains(err.Error(), RunnerResultTooLarge) {
		t.Fatalf("a result over the most: %v", err)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, j.ID, RunnerFinish{State: "done", Result: json.RawMessage(`{"pad": `)}); !IsInvalid(err) || !strings.Contains(err.Error(), "JSON") {
		t.Fatalf("a result that isn't JSON: %v", err)
	}
	mid := json.RawMessage(`{"pad":"` + strings.Repeat("x", 1<<20) + `"}`)
	if st, err := e.s.FinishRunnerJob(e.ctx, e.admin, j.ID, RunnerFinish{State: "done", Result: mid}); err != nil || st != "done" {
		t.Fatalf("a 1 MB result: %q %v", st, err)
	}
	got, err := e.s.GetRunnerJob(e.ctx, e.admin, j.ID, 0)
	if err != nil || len(got.Result) != len(mid) {
		t.Errorf("stored %d bytes, want %d (%v)", len(got.Result), len(mid), err)
	}
}

// WP-2154: when multiple runners of the same owner are online, at most one
// drains for an upgrade at a time so queued work keeps running across the
// fleet. Single-runner fleets still drain normally, mixed-version older
// runners reporting DrainingFor are respected, and lease release/offline
// expiry lets the next runner take its turn.
func TestRunnerPollStaggersUpgradeDrains(t *testing.T) {
	e := newEnv(t)
	bob := e.user("bob", false)
	stagger := func(actor *Actor, name string) *Runner {
		r, err := e.s.RegisterRunner(e.ctx, actor, RunnerRegistration{
			Name: name, AllowedDirs: []string{"/work"}, Features: []string{FeatureStaggerDrain},
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	// Single online runner: allowed to drain immediately without taking a queued job.
	runner1 := stagger(e.admin, "runner1")
	j1 := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("echo one", "/work")})
	w := e.poll(e.admin, runner1, RunnerPoll{WantDrain: true})
	if w.HoldDrain || w.Job != nil {
		t.Fatalf("single online runner should get drain grant without claiming job: %+v", w)
	}
	// Clear runner1's drain lease by registering it again on the new version.
	runner1 = stagger(e.admin, "runner1")

	// Two online runners for the same owner: runner1 gets the drain lease;
	// runner2 gets HoldDrain=true and claims the queued job instead of freezing.
	runner2 := stagger(e.admin, "runner2")
	w1 := e.poll(e.admin, runner1, RunnerPoll{WantDrain: true})
	if w1.HoldDrain || w1.Job != nil {
		t.Fatalf("first runner should be granted drain: %+v", w1)
	}
	w2 := e.poll(e.admin, runner2, RunnerPoll{WantDrain: true})
	if !w2.HoldDrain {
		t.Fatalf("second runner must be held while first holds drain lease: %+v", w2)
	}
	if w2.Job == nil || w2.Job.ID != j1.ID {
		t.Fatalf("held runner must keep claiming queued jobs, got %+v", w2.Job)
	}

	// Another owner's runner is completely independent.
	bobRunner := stagger(bob, "bobs-box")
	if wb := e.poll(bob, bobRunner, RunnerPoll{WantDrain: true}); wb.HoldDrain {
		t.Fatalf("another owner's drain must not be blocked: %+v", wb)
	}

	// While runner1 reports DrainingFor, runner2 stays held.
	zero := 0
	if w := e.poll(e.admin, runner1, RunnerPoll{Free: &zero, Lanes: []string{}, Capacity: &RunnerCapacity{DrainingFor: "v1.2.0"}}); w.HoldDrain {
		t.Fatalf("draining lease holder should stay draining: %+v", w)
	}
	if w := e.poll(e.admin, runner2, RunnerPoll{WantDrain: true}); !w.HoldDrain {
		t.Fatalf("second runner must stay held while first reports DrainingFor: %+v", w)
	}

	// Once runner1 restarts and re-registers, its capacity and drain lease clear,
	// so runner2 gets its turn immediately.
	stagger(e.admin, "runner1")
	if w := e.poll(e.admin, runner2, RunnerPoll{WantDrain: true}); w.HoldDrain {
		t.Fatalf("second runner should get drain grant after first re-registered: %+v", w)
	}
	// Runner2 enters draining and reports DrainingFor.
	if w := e.poll(e.admin, runner2, RunnerPoll{Free: &zero, Lanes: []string{}, Capacity: &RunnerCapacity{DrainingFor: "v1.2.0"}}); w.HoldDrain {
		t.Fatalf("draining runner2 should stay draining: %+v", w)
	}

	// Mixed-version safety (reverse poll order): runner1 is downgraded to an
	// older binary without FeatureStaggerDrain and starts draining while runner2
	// is already reporting DrainingFor.
	// 1. Legacy runner1 must be held for its poll wait (no 0ms tight loop!) and
	//    keep its DrainingFor intact.
	// 2. New runner2 must receive HoldDrain=true immediately so it resumes taking
	//    work instead of leaving both runners draining.
	runner1 = e.runner(e.admin, "runner1", nil) // no FeatureStaggerDrain
	wait := 0.15
	start := time.Now()
	if w, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: runner1.ID, Free: &zero, Lanes: []string{}, Wait: &wait, Capacity: &RunnerCapacity{DrainingFor: "v1.2.0"}}); err != nil {
		t.Fatalf("legacy poll: %v", err)
	} else if w.HoldDrain {
		t.Fatalf("legacy runner without FeatureStaggerDrain should not receive HoldDrain: %+v", w)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("legacy draining runner returned in %s, want held poll (no spin loop)", elapsed)
	}
	if cap := e.s.capacityOf(runner1.ID); cap == nil || cap.DrainingFor != "v1.2.0" {
		t.Fatalf("legacy runner's DrainingFor must not be erased: %+v", cap)
	}
	longWait := 5.0
	start = time.Now()
	if w, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: runner2.ID, Free: &zero, Lanes: []string{}, Wait: &longWait, Capacity: &RunnerCapacity{DrainingFor: "v1.2.0", Agents: 1, DrainingLight: true}}); err != nil {
		t.Fatalf("new runner yield poll: %v", err)
	} else if !w.HoldDrain {
		t.Fatalf("draining new runner must yield when a legacy peer reports DrainingFor: %+v", w)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("yielding new runner should return immediately, took %s", elapsed)
	}
	// The yield clears the whole drain, the light-open claim with it (WP-2415).
	if cap := e.s.capacityOf(runner2.ID); cap == nil || cap.DrainingFor != "" || cap.DrainingLight {
		t.Fatalf("yielded runner still reports a drain: %+v", cap)
	}

	// Offline expiry: if the draining runner goes silent past runnerOnlineFor,
	// CheckRunners drops its capacity and lease so the surviving runner can drain.
	e.setClock(e.clockNow().Add(runnerOnlineFor + time.Second))
	e.s.CheckRunners(e.ctx)
	if w := e.poll(e.admin, runner2, RunnerPoll{WantDrain: true}); w.HoldDrain {
		t.Fatalf("surviving runner should drain once draining peer went offline: %+v", w)
	}
}

// WP-2227: RunnerPoll returns ErrRunnerRemoved when the runner row is absent
// for the caller (deleted or owned by another user, keeping responses uniform
// so IDs cannot be probed), and never masks a canceled context as ErrNotFound
// or ErrRunnerRemoved.
func TestRunnerPollRemovalAndCancellation(t *testing.T) {
	e := newEnv(t)
	bob := e.user("bob", false)
	r := e.runner(e.admin, "runner1", nil)

	// Another user polling someone else's runner gets the same ErrRunnerRemoved
	// as a missing ID (no existence oracle).
	zero := 0.0
	if _, err := e.s.RunnerPoll(e.ctx, bob, RunnerPoll{Runner: r.ID, Wait: &zero}); !errors.Is(err, ErrRunnerRemoved) || !errors.Is(err, ErrNotFound) {
		t.Fatalf("other user poll: got %v, want ErrRunnerRemoved (wrapping ErrNotFound)", err)
	}

	// A canceled context (e.g. server shutdown during deploy) must return
	// context.Canceled rather than being masked as ErrNotFound / ErrRunnerRemoved.
	cctx, cancel := context.WithCancel(e.ctx)
	cancel()
	if _, err := e.s.RunnerPoll(cctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero}); !errors.Is(err, context.Canceled) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrRunnerRemoved) {
		t.Fatalf("canceled poll: got %v, want context.Canceled (never ErrNotFound/ErrRunnerRemoved)", err)
	}

	// Deleting a runner while a held poll is waiting wakes the poll and returns ErrRunnerRemoved.
	longWait := 10.0
	pollErr := make(chan error, 1)
	go func() {
		_, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &longWait})
		pollErr <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if err := e.s.DeleteRunner(e.ctx, e.admin, r.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-pollErr:
		if !errors.Is(err, ErrRunnerRemoved) {
			t.Fatalf("woken poll after DeleteRunner: got %v, want ErrRunnerRemoved", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("held poll did not wake after DeleteRunner")
	}

	// A fresh poll after deletion (with and without CLIs) also returns ErrRunnerRemoved.
	if _, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero}); !errors.Is(err, ErrRunnerRemoved) {
		t.Fatalf("poll after DeleteRunner: got %v, want ErrRunnerRemoved", err)
	}
	clis := []RunnerCLI{{Name: "claude"}}
	if _, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero, CLIs: &clis}); !errors.Is(err, ErrRunnerRemoved) {
		t.Fatalf("poll with CLIs after DeleteRunner: got %v, want ErrRunnerRemoved", err)
	}

	// Missing/non-owned runner job log and finish return ErrRunnerJobNotFound.
	if _, err := e.s.AppendRunnerLog(e.ctx, e.admin, 999999, 0, "hi"); !errors.Is(err, ErrRunnerJobNotFound) || !errors.Is(err, ErrNotFound) {
		t.Fatalf("AppendRunnerLog missing job: got %v, want ErrRunnerJobNotFound", err)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, 999999, RunnerFinish{State: "done"}); !errors.Is(err, ErrRunnerJobNotFound) || !errors.Is(err, ErrNotFound) {
		t.Fatalf("FinishRunnerJob missing job: got %v, want ErrRunnerJobNotFound", err)
	}
}

// WP-2415: the runner says it keeps the light lane open while draining
// (RunnerCapacity.DrainingLight); the server keeps the claim only when an
// agent job runs and memory doesn't stop the lane, so status/waiting
// diagnostics and review failover distinguish light-open draining from full
// draining.
func TestRunnerPollDerivesDrainingLightAndWaitingReason(t *testing.T) {
	e := newEnv(t)
	r, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name:        "runner1",
		AllowedDirs: []string{"/work"},
		CLIs:        []RunnerCLI{{Name: "claude"}},
		Features:    []string{FeatureConfine, FeatureLightLane, FeatureAgentLane, FeatureStaggerDrain},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Draining poll with light lane open -> DrainingLight=true.
	three := 3
	e.poll(e.admin, r, RunnerPoll{
		Free:  &three,
		Lanes: []string{LaneLight},
		Capacity: &RunnerCapacity{
			Level:       "calm",
			Max:         3,
			Limit:       3,
			MaxLight:    3,
			Light:       0,
			MaxAgents:   3,
			Agents:      1,
			DrainingFor: "v0.189.0",

			DrainingLight: true,
		},
	})
	if c := e.s.capacityOf(r.ID); c == nil || !c.DrainingLight || c.DrainingFor != "v0.189.0" {
		t.Fatalf("after light-open drain poll: cap=%+v, want DrainingLight=true", c)
	}

	// Waiting explanation: a queued heavy command sees the light-only drain
	// message, while a queued light review sees normal online readiness.
	heavyJob := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("make", "/work")})
	gotHeavy, err := e.s.GetRunnerJob(e.ctx, e.admin, heavyJob.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotHeavy.Waiting, "only takes light audits/reviews") {
		t.Fatalf("heavy job waiting = %q, want light-only drain reason", gotHeavy.Waiting)
	}
	revIn, _ := json.Marshal(AgentJob{CLI: "claude", Prompt: "review", Repo: "https://x.test/a/b.git", ReadOnly: true})
	lightJob := e.enqueue(e.admin, RunnerJobInput{Kind: JobReview, Input: revIn})
	gotLight, err := e.s.GetRunnerJob(e.ctx, e.admin, lightJob.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(gotLight.Waiting, "draining") {
		t.Fatalf("light job waiting = %q, must not report draining while light lane is open", gotLight.Waiting)
	}

	zero := 0
	for _, tc := range []struct {
		name string
		cap  RunnerCapacity
		want bool
	}{
		{"claim without draining", RunnerCapacity{Light: 1, Agents: 1, DrainingLight: true, DrainingFor: "-"}, false},
		{"all light slots busy, agent running, runner says open", RunnerCapacity{Light: 3, Agents: 1, DrainingLight: true}, true},
		{"runner sends no claim (major jump, rollback)", RunnerCapacity{Light: 3, Agents: 1}, false},
		{"claim with no agent job left", RunnerCapacity{Light: 3, Agents: 0, DrainingLight: true}, false},
		{"claim while memory stops the light lane", RunnerCapacity{Light: 1, Agents: 1, LightStopped: "memory is short", DrainingLight: true}, false},
	} {
		c := tc.cap
		c.Level, c.Max, c.Limit, c.MaxLight, c.MaxAgents = "calm", 3, 3, 3, 3
		if c.DrainingFor == "" {
			c.DrainingFor = "v0.189.0"
		} else {
			c.DrainingFor = ""
		}
		e.poll(e.admin, r, RunnerPoll{Free: &zero, Lanes: []string{}, Capacity: &c})
		if got := e.s.capacityOf(r.ID); got == nil || got.DrainingLight != tc.want {
			t.Fatalf("%s: cap=%+v, want DrainingLight=%v", tc.name, got, tc.want)
		}
	}
	gotLight, err = e.s.GetRunnerJob(e.ctx, e.admin, lightJob.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The last poll had memory stop the light lane: the reason shows too.
	if !strings.Contains(gotLight.Waiting, "takes no new jobs") || !strings.Contains(gotLight.Waiting, "while memory is short (memory is short)") {
		t.Fatalf("light job waiting after a memory-shut drain = %q, want full drain message with the memory reason", gotLight.Waiting)
	}
	e.poll(e.admin, r, RunnerPoll{Free: &zero, Lanes: []string{}, Capacity: &RunnerCapacity{Level: "calm", Max: 3, Limit: 3, MaxLight: 3, Light: 3, MaxAgents: 3, Agents: 1, DrainingFor: "v0.189.0"}})
	gotLight, err = e.s.GetRunnerJob(e.ctx, e.admin, lightJob.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotLight.Waiting, "takes no new jobs") || strings.Contains(gotLight.Waiting, "memory") {
		t.Fatalf("light job waiting after full drain = %q, want full drain message", gotLight.Waiting)
	}
}

func TestRunnerWarmAuditInputValidation(t *testing.T) {
	check := func(kind string, in AgentJob) (AgentJob, error) {
		in.CLI = cmp(in.CLI, "cursor")
		in.Prompt = cmp(in.Prompt, "Audit")
		in.Repo = cmp(in.Repo, "https://x.test/a/b.git")
		raw, _ := json.Marshal(in)
		_, _, out, err := checkRunnerInput(kind, raw)
		if err != nil {
			return AgentJob{}, err
		}
		var got AgentJob
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatal(err)
		}
		return got, nil
	}

	got, err := check(JobAudit, AgentJob{WarmKey: "pr:42", ResumeSession: "sess-abc-1", WarmTTLSecs: 1200})
	if err != nil {
		t.Fatalf("valid warm audit rejected: %v", err)
	}
	if got.WarmKey != "pr:42" || got.ResumeSession != "sess-abc-1" || got.WarmTTLSecs != 1200 {
		t.Fatalf("got = %+v", got)
	}

	// Invalid warm_key, option-like resume_session, and negative TTL are rejected.
	for _, tc := range []struct {
		name string
		in   AgentJob
	}{
		{"option warm_key", AgentJob{WarmKey: "--bad"}},
		{"space warm_key", AgentJob{WarmKey: "pr 42"}},
		{"option resume_session", AgentJob{WarmKey: "pr:42", ResumeSession: "--force"}},
		{"negative ttl", AgentJob{WarmKey: "pr:42", WarmTTLSecs: -1}},
	} {
		if _, err := check(JobAudit, tc.in); !IsInvalid(err) {
			t.Errorf("%s: err = %v, want invalid", tc.name, err)
		}
	}

	// Without warm_key, resume_session and warm_ttl_secs are cleared.
	if got, err := check(JobAudit, AgentJob{ResumeSession: "sess-1", WarmTTLSecs: 300}); err != nil || got.ResumeSession != "" || got.WarmTTLSecs != 0 {
		t.Errorf("without warm_key: got=%+v err=%v", got, err)
	}

	// Non-audit jobs clear warm fields.
	if got, err := check(JobReview, AgentJob{CLI: "claude", WarmKey: "pr:42", ResumeSession: "sess-1", WarmTTLSecs: 300}); err != nil || got.WarmKey != "" || got.ResumeSession != "" || got.WarmTTLSecs != 0 {
		t.Errorf("non-audit job kept warm fields: got=%+v err=%v", got, err)
	}
}

func TestRunnerJobGitRefAndBranchValidation(t *testing.T) {
	e := newEnv(t)
	yes := true
	e.runner(e.admin, "box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		r.Features = []string{FeatureAudit}
	})
	enqueue := func(kind string, in AgentJob) error {
		in.CLI = cmp(in.CLI, "claude")
		in.Prompt = cmp(in.Prompt, "Check")
		in.Repo = cmp(in.Repo, "https://git.example.com/homelab/infrastructure.git")
		raw, _ := json.Marshal(in)
		_, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, RunnerJobInput{Kind: kind, Input: raw})
		return err
	}

	// Valid git branch names and refs (following git-check-ref-format(1),
	// including Renovate grouped branches, punctuation like #, =, &, leading
	// underscore, and non-ASCII UTF-8) are accepted across Base, Branch,
	// Target, DiffFrom, and DiffOver.
	maxLenName := strings.Repeat("a", 255)
	for _, ref := range []string{
		"renovate/rclone-(binary-+-image)",
		"renovate/@types/node-22.x",
		"renovate/group-(a,-b)",
		"release/v1.0.0+build.1",
		"feat_fix",
		"fix/#123",
		"feat/a=b",
		"fix/R&D",
		"feature/ümlaut",
		"développement",
		"_wip",
		"_integration",
		"release/#2",
		maxLenName,
	} {
		if err := enqueue(JobAgent, AgentJob{Base: ref, Branch: ref, Target: ref, Push: true}); err != nil {
			t.Errorf("valid agent ref/branch %q rejected: %v", ref, err)
		}
		if err := enqueue(JobAudit, AgentJob{Base: ref, DiffFrom: "main", DiffOver: ref, OverPrompt: "diff"}); err != nil {
			t.Errorf("valid audit ref %q rejected: %v", ref, err)
		}
	}
	for _, base := range []string{"HEAD~1", "abc1234^1", "main~2^1", "refs/heads/main^{commit}", "main@{0}"} {
		if err := enqueue(JobAgent, AgentJob{Base: base, Target: base}); err != nil {
			t.Errorf("valid revspec %q rejected: %v", base, err)
		}
		if err := enqueue(JobAudit, AgentJob{Base: base, DiffFrom: base, DiffOver: base, OverPrompt: "diff"}); err != nil {
			t.Errorf("valid audit revspec %q rejected: %v", base, err)
		}
	}

	// Unsafe or git-invalid refs/branches are rejected as invalid runner input.
	for _, tc := range []struct {
		name string
		kind string
		in   AgentJob
	}{
		{"option base", JobAgent, AgentJob{Base: "--upload-pack=evil"}},
		{"range base", JobAgent, AgentJob{Base: "main..other"}},
		{"revspec range base", JobAgent, AgentJob{Base: "HEAD^1..other"}},
		{"space base", JobAgent, AgentJob{Base: "foo bar"}},
		{"newline base", JobAgent, AgentJob{Base: "foo\nbar"}},
		{"tab base", JobAgent, AgentJob{Base: "foo\tbar"}},
		{"nul base", JobAgent, AgentJob{Base: "foo\x00bar"}},
		{"del base", JobAgent, AgentJob{Base: "foo\x7fbar"}},
		{"over-255 base", JobAgent, AgentJob{Base: strings.Repeat("a", 256)}},
		{"double slash base", JobAgent, AgentJob{Base: "foo//bar"}},
		{"leading slash base", JobAgent, AgentJob{Base: "/main"}},
		{"dot segment base", JobAgent, AgentJob{Base: "foo/.bar"}},
		{"leading dot base", JobAgent, AgentJob{Base: ".hidden"}},
		{"trailing dot base", JobAgent, AgentJob{Base: "foo."}},
		{"trailing slash base", JobAgent, AgentJob{Base: "foo/"}},
		{"lock suffix base", JobAgent, AgentJob{Base: "feat/a.lock"}},
		{"bare at base", JobAgent, AgentJob{Base: "@"}},
		{"bare revspec base", JobAgent, AgentJob{Base: "^1"}},
		{"colon base", JobAgent, AgentJob{Base: "HEAD:file"}},
		{"glob star base", JobAgent, AgentJob{Base: "feat/*"}},
		{"glob question base", JobAgent, AgentJob{Base: "feat/?"}},
		{"bracket base", JobAgent, AgentJob{Base: "feat/[a]"}},
		{"backslash base", JobAgent, AgentJob{Base: `feat\a`}},
		{"bad revspec base", JobAgent, AgentJob{Base: "main~bad"}},
		{"option target", JobAgent, AgentJob{Base: "main", Target: "--bad"}},
		{"range target", JobAgent, AgentJob{Base: "main", Target: "bad..base"}},
		{"trailing slash target", JobAgent, AgentJob{Base: "main", Target: "main/"}},
		{"double slash target", JobAgent, AgentJob{Base: "main", Target: "release//v1"}},
		{"space target", JobAgent, AgentJob{Base: "main", Target: "bad target"}},
		{"control target", JobAgent, AgentJob{Base: "main", Target: "bad\ntarget"}},
		{"range diff_from", JobAudit, AgentJob{Base: "main", DiffFrom: "a..b"}},
		{"trailing slash diff_from", JobAudit, AgentJob{Base: "main", DiffFrom: "main/"}},
		{"double slash diff_over", JobAudit, AgentJob{Base: "main", DiffFrom: "main", DiffOver: "release//v1", OverPrompt: "x"}},
		{"tilde branch", JobAgent, AgentJob{Base: "main", Branch: "HEAD~1"}},
		{"caret branch", JobAgent, AgentJob{Base: "main", Branch: "HEAD^1"}},
		{"reflog branch", JobAgent, AgentJob{Base: "main", Branch: "main@{0}"}},
		{"bare at branch", JobAgent, AgentJob{Base: "main", Branch: "@"}},
		{"lock suffix branch", JobAgent, AgentJob{Base: "main", Branch: "feat/a.lock"}},
		{"lock middle branch", JobAgent, AgentJob{Base: "main", Branch: "a/b.lock/c"}},
		{"dotdot branch", JobAgent, AgentJob{Base: "main", Branch: "a..b"}},
		{"double slash branch", JobAgent, AgentJob{Base: "main", Branch: "a//b"}},
		{"trailing slash branch", JobAgent, AgentJob{Base: "main", Branch: "a/"}},
		{"over-255 branch", JobAgent, AgentJob{Base: "main", Branch: strings.Repeat("b", 256)}},
	} {
		err := enqueue(tc.kind, tc.in)
		if !IsInvalid(err) || !isInvalidRunnerInput(err) {
			t.Errorf("%s: err = %v, want IsInvalid && isInvalidRunnerInput", tc.name, err)
		}
	}

	// Direct validator check for invalid UTF-8 (encoding/json coerces invalid bytes to U+FFFD).
	if validBranch(string([]byte{0xff, 'a'})) || validGitRef(string([]byte{0xff, 'a'})) {
		t.Error("invalid UTF-8 bytes accepted by validBranch/validGitRef")
	}

	// Runner availability errors (e.g. missing CLI on runners) are InvalidError
	// but must NOT be wrapped as invalidRunnerInputError (transient, not permanent).
	if err := enqueue(JobAgent, AgentJob{CLI: "codex", Base: "main"}); !IsInvalid(err) || isInvalidRunnerInput(err) {
		t.Errorf("missing CLI on runner: err = %v, want IsInvalid && !isInvalidRunnerInput", err)
	}
}

// Audit creation must enforce the exact same validGitRef rules as runner job
// enqueue so malformed refs like main/ or release//v1 are rejected upfront and
// valid git branch names like renovate/rclone-(binary-+-image) or release/#2
// are accepted consistently (WP-2640).
func TestCodeAuditRefValidationMatchesRunnerEnqueue(t *testing.T) {
	ae := newAgentEnv(t)
	for _, bad := range []string{"main/", "release//v1", "foo/.bar", "foo.", "a..b", "--bad"} {
		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Target: "branch", Ref: bad, Base: "main"}); !IsInvalid(err) {
			t.Errorf("RequestAudit accepted invalid Ref %q: err=%v", bad, err)
		}
		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Target: "branch", Ref: "feat", Base: bad}); !IsInvalid(err) {
			t.Errorf("RequestAudit accepted invalid Base %q: err=%v", bad, err)
		}
	}
	for _, tc := range []struct{ ref, base string }{
		{"renovate/rclone-(binary-+-image)", "main"},
		{"fix/#123", "release/#2"},
		{"feature/ümlaut", "développement"},
	} {
		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Target: "branch", Ref: tc.ref, Base: tc.base}); err != nil {
			t.Errorf("RequestAudit rejected valid refs %q against %q: %v", tc.ref, tc.base, err)
		}
	}
}

// TestJobReviewEnforcesConfinableCLIs proves that confined JobReview jobs only
// accept confinable CLIs (claude, opencode) across checkRunnerInput,
// EnqueueRunnerJob, hasOnlineRunner, and runnerCanTake/RunnerPoll (WP-2865).
func TestJobReviewEnforcesConfinableCLIs(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "all-clis", func(reg *RunnerRegistration) {
		reg.CLIs = []RunnerCLI{
			{Name: "claude"},
			{Name: "opencode"},
			{Name: "codex"},
			{Name: "cursor"},
			{Name: "antigravity"},
		}
		reg.Features = []string{FeatureConfine}
	})

	for _, cli := range []string{"antigravity", "codex", "cursor"} {
		raw, _ := json.Marshal(AgentJob{
			CLI:        cli,
			Prompt:     "review this",
			Repo:       "https://git.example.com/me/app.git",
			ReadOnly:   true,
			Permission: AgentRead,
		})
		if e.s.hasOnlineRunner(e.ctx, e.admin.ID(), JobReview, raw) {
			t.Errorf("hasOnlineRunner(JobReview, %q) = true, want false", cli)
		}
		if _, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
			Kind:    JobReview,
			OwnerID: e.admin.ID(),
			Source:  periodicReviewVerifySrc,
			Input:   raw,
		}); !IsInvalid(err) {
			t.Errorf("EnqueueRunnerJob(JobReview, %q) err = %v, want IsInvalid", cli, err)
		}
	}
	if e.s.hasOnlineRunner(e.ctx, e.admin.ID(), JobReview, json.RawMessage(`{bad`)) {
		t.Error("hasOnlineRunner(JobReview, malformed JSON) = true, want false")
	}

	// Defense in depth: even if pre-existing queued JobReview rows with an
	// unconfined or empty CLI exist in SQLite, RunnerPoll must never claim them.
	for _, legacyCLI := range []string{"antigravity", ""} {
		legacyRaw, _ := json.Marshal(AgentJob{
			CLI:        legacyCLI,
			Model:      "gemini-4-neon",
			Prompt:     "legacy verify",
			Repo:       "https://git.example.com/me/app.git",
			ReadOnly:   true,
			Permission: AgentRead,
			Confine:    true,
		})
		if _, err := e.s.db.W.ExecContext(e.ctx, `
			INSERT INTO runner_jobs(owner_id, kind, title, cli, input, timeout, source, created_at)
			VALUES (?, ?, 'legacy unconfined review', ?, ?, 300, ?, ?)`,
			e.admin.ID(), JobReview, legacyCLI, string(legacyRaw), periodicReviewVerifySrc, e.s.nowMS(),
		); err != nil {
			t.Fatal(err)
		}
	}
	zero := 0.0
	w, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if w.Job != nil {
		t.Fatalf("runner claimed unconfined legacy JobReview #%d (kind=%s)", w.Job.ID, w.Job.Kind)
	}

	// Confinable CLIs (claude, opencode) remain accepted and claimable.
	for _, cli := range []string{"claude", "opencode"} {
		raw, _ := json.Marshal(AgentJob{
			CLI:        cli,
			Prompt:     "review this",
			Repo:       "https://git.example.com/me/app.git",
			ReadOnly:   true,
			Permission: AgentRead,
		})
		if !e.s.hasOnlineRunner(e.ctx, e.admin.ID(), JobReview, raw) {
			t.Errorf("hasOnlineRunner(JobReview, %q) = false, want true", cli)
		}
		j, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
			Kind:    JobReview,
			OwnerID: e.admin.ID(),
			Source:  periodicReviewVerifySrc,
			Input:   raw,
		})
		if err != nil {
			t.Fatalf("EnqueueRunnerJob(JobReview, %q): %v", cli, err)
		}
		w, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil || w.Job == nil || w.Job.ID != j.ID {
			t.Fatalf("RunnerPoll for confinable %q got job=%+v err=%v, want #%d", cli, w.Job, err, j.ID)
		}
		if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, j.ID, RunnerFinish{State: "done"}); err != nil {
			t.Fatal(err)
		}
	}
}
