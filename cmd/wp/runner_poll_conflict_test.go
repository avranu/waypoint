//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestToolPollKindClassification(t *testing.T) {
	cases := []struct {
		name  string
		tool  string
		input map[string]any
		want  pollKind
	}{
		{"Monitor tool", "Monitor", map[string]any{"command": "tail -f log"}, pollWaitTool},
		{"ScheduleWakeup tool", "ScheduleWakeup", map[string]any{"seconds": 60}, pollWaitTool},
		{"TaskOutput tool", "TaskOutput", map[string]any{"task_id": "t1"}, pollWaitTool},
		{"until sleep loop", "Bash", map[string]any{"command": "until gh pr checks 462; do sleep 30; done"}, pollShellLoop},
		{"while sleep loop", "Bash", map[string]any{"command": "while true; do git status; sleep 15; done"}, pollShellLoop},
		{"for sleep loop", "Bash", map[string]any{"command": "for i in 1 2 3 4 5; do curl -sf localhost:8080 && break; sleep 5; done"}, pollShellLoop},
		{"sh -c until sleep loop", "Bash", map[string]any{"command": `sh -c 'until test -f /tmp/done; do sleep 10; done'`}, pollShellLoop},
		{"standalone sleep", "Bash", map[string]any{"command": "sleep 30 && gh pr checks"}, pollBashWait},
		{"env prefixed sleep", "Bash", map[string]any{"command": "FOO=1 sleep 10"}, pollBashWait},
		{"gh run watch", "Bash", map[string]any{"command": "gh run watch 12345"}, pollBashWait},
		{"gh pr checks --watch", "Bash", map[string]any{"command": "gh pr checks 788 --watch"}, pollBashWait},
		{"gh -R repo pr checks --watch", "Bash", map[string]any{"command": "gh -R org/repo pr checks 788 --watch"}, pollBashWait},
		{"wp pr wait", "Bash", map[string]any{"command": "wp pr wait 788"}, pollBashWait},
		{"wp -p WP pr wait", "Bash", map[string]any{"command": "wp -p WP pr wait 788"}, pollBashWait},
		{"wp ci wait", "Bash", map[string]any{"command": "wp ci wait"}, pollBashWait},
		{"gh pr checks poll", "Bash", map[string]any{"command": "gh pr checks 462"}, pollRemoteStatus},
		{"gh run view poll", "Bash", map[string]any{"command": "gh run view 999"}, pollRemoteStatus},
		{"wp pr show poll", "Bash", map[string]any{"command": "wp pr show 788"}, pollRemoteStatus},
		{"quoted until sleep not loop", "Bash", map[string]any{"command": `echo "until done; sleep 10"`}, pollNone},
		{"commit msg while sleep not loop", "Bash", map[string]any{"command": `git commit -m "fix while sleep loop"`}, pollNone},
		{"grep while not loop", "Bash", map[string]any{"command": `grep -n "while" main.go`}, pollNone},
		{"wp testsum not poll", "Bash", map[string]any{"command": "wp testsum -- go test ./internal/core"}, pollNone},
		{"wp test not poll", "Bash", map[string]any{"command": "wp test ./cmd/wp"}, pollNone},
		{"wp slot not poll", "Bash", map[string]any{"command": "wp slot run tests -- make check"}, pollNone},
		{"ordinary go test", "Bash", map[string]any{"command": "go test ./..."}, pollNone},
		{"Read tool", "Read", map[string]any{"file_path": "main.go"}, pollNone},
		{"Edit tool", "Edit", map[string]any{"file_path": "main.go"}, pollNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := toolPollKind(tc.tool, tc.input); got != tc.want {
				t.Fatalf("toolPollKind(%q, %v) = %v, want %v", tc.tool, tc.input, got, tc.want)
			}
		})
	}
}

// Reproduces job20134: interleaved Monitor + status Bash calls with no edits
// or commits trip the runner circuit breaker early while still salvaging any
// commits made before the loop began.
const fakeClaudeMonitorLoop = `#!/bin/sh
cat > /dev/null
echo fixed > fix.txt
git add fix.txt
git -c user.name=agent -c user.email=agent@example.invalid commit -q -m "Fix bug before polling"
i=0
while [ $i -lt 20 ]; do
  printf '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"m%d","name":"Monitor","input":{"description":"check %d"}}]}}\n' "$i" "$i"
  printf '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"m%d","content":"still running %d","is_error":false}]}}\n' "$i" "$i"
  printf '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"b%d","name":"Bash","input":{"command":"git status"}}]}}\n' "$i"
  printf '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"b%d","content":"clean %d","is_error":false}]}}\n' "$i" "$i"
  i=$((i + 1))
  sleep 0.05
done
exec sleep 60
`

func TestPollLoopCircuitBreakerStopsMonitorLoopAndSalvagesCommits(t *testing.T) {
	fakeCLI(t, "claude", fakeClaudeMonitorLoop)
	remote := newGitRepo(t)
	gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
	p := newTestProc(t)

	oldClock, oldWaitLimit := clockEvery, pollWaitToolLimit
	clockEvery = 25 * time.Millisecond
	pollWaitToolLimit = 4
	t.Cleanup(func() {
		clockEvery = oldClock
		pollWaitToolLimit = oldWaitLimit
	})

	run := newRun(30 * time.Second)
	start := time.Now()
	o := p.execAgent(context.Background(), run, "agent", agentJob{
		CLI: "claude", Prompt: "fix it", Repo: remote, Branch: "agent/poll-monitor", Push: true,
		Permission: "edit_run", CommitMessage: "Round", KeepOnTimeout: true,
	})
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("took %s: polling circuit breaker did not stop job early", d)
	}
	if o.State != "failed" || !strings.Contains(o.Error, "polling/wait loop") || !strings.Contains(o.Error, "polling/wait tool calls") {
		t.Fatalf("outcome = %+v\nlog:\n%s", o, run.out.text())
	}
	res, _ := o.Result.(map[string]any)
	if res["stop_reason"] != "poll_loop" || res["poll_loop_kind"] != "wait_tool" {
		t.Fatalf("missing poll telemetry in result: %+v", res)
	}
	if res["pushed"] != true || res["timed_out"] != true {
		t.Fatalf("polling-loop stop did not salvage commits: %+v", res)
	}
	if got := gitOut(t, remote, "log", "-1", "--format=%s", "agent/poll-monitor"); got != "Fix bug before polling" {
		t.Errorf("pushed commit = %q, want Fix bug before polling", got)
	}
}

// Reproduces job20132: distinct Bash until/while+sleep polling loops without
// file edits or commits trip pollShellLoopLimit even though each command differs.
const fakeClaudeShellPollLoops = `#!/bin/sh
cat > /dev/null
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"s1","name":"Bash","input":{"command":"until gh pr checks 462; do sleep 20; done"}}]}}'
printf '%s\n' '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"s1","content":"check 1 pending","is_error":false}]}}'
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"s2","name":"Bash","input":{"command":"while ! gh run view 100; do sleep 30; done"}}]}}'
printf '%s\n' '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"s2","content":"check 2 pending","is_error":false}]}}'
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"s3","name":"Bash","input":{"command":"until curl -sf https://example.invalid/ci; do sleep 15; done"}}]}}'
exec sleep 60
`

func TestPollLoopCircuitBreakerStopsBashWhileUntilLoops(t *testing.T) {
	fakeCLI(t, "claude", fakeClaudeShellPollLoops)
	remote := newGitRepo(t)
	p := newTestProc(t)

	oldClock, oldLoopLimit := clockEvery, pollShellLoopLimit
	clockEvery = 25 * time.Millisecond
	pollShellLoopLimit = 3
	t.Cleanup(func() {
		clockEvery = oldClock
		pollShellLoopLimit = oldLoopLimit
	})

	run := newRun(30 * time.Second)
	start := time.Now()
	o := p.execAgent(context.Background(), run, "agent", agentJob{
		CLI: "claude", Prompt: "fix it", Repo: remote, Permission: "edit_run",
	})
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("took %s: shell poll loop breaker did not stop job early", d)
	}
	if o.State != "failed" || !strings.Contains(o.Error, "polling/wait loop") || !strings.Contains(o.Error, "shell sleep/polling loops") {
		t.Fatalf("outcome = %+v\nlog:\n%s", o, run.out.text())
	}
	res, _ := o.Result.(map[string]any)
	if res["stop_reason"] != "poll_loop" || res["poll_loop_kind"] != "shell_loop" {
		t.Fatalf("unexpected telemetry: %+v", res)
	}
	if n, _ := res["poll_calls"].(int); n < 3 {
		t.Errorf("poll_calls = %v, want >= 3", res["poll_calls"])
	}
}

func TestPollLoopCircuitBreakerResetsOnEditsAndDirtyWorktreeProgress(t *testing.T) {
	oldWait, oldStatus := pollWaitToolLimit, pollStatusLimit
	pollWaitToolLimit = 4
	pollStatusLimit = 5
	t.Cleanup(func() {
		pollWaitToolLimit = oldWait
		pollStatusLimit = oldStatus
	})

	// 1. Edit tool calls reset the poll streak so intermittent checks never trip.
	calls := &callClock{}
	for round := 0; round < 3; round++ {
		for i := 0; i < 3; i++ {
			id := fmt.Sprintf("m-%d-%d", round, i)
			calls.beginTool(id, "Monitor", map[string]any{"description": id}, id)
			calls.end(id)
		}
		if reason, _ := calls.pollTripped(); reason != "" {
			t.Fatalf("tripped below threshold: %q", reason)
		}
		editID := fmt.Sprintf("e-%d", round)
		calls.beginTool(editID, "Edit", map[string]any{"file_path": "app.go"}, "app.go")
		calls.end(editID)
	}
	if reason, _ := calls.pollTripped(); reason != "" {
		t.Fatalf("Edit calls did not reset poll streak: %q", reason)
	}

	// 2. Repeated remote status polls without edits trip status_poll.
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("st-%d", i)
		in := map[string]any{"command": fmt.Sprintf("gh run view %d", 100+i)}
		calls.beginTool(id, "Bash", in, hint(in))
		calls.end(id)
	}
	if reason, kind := calls.pollTripped(); kind != "status_poll" || !strings.Contains(reason, "remote status-polling") {
		t.Fatalf("expected status_poll trip, got kind=%q reason=%q", kind, reason)
	}

	// 3. A shell-driven file edit in the git worktree during a polling streak
	// resets the streak in jobClock.stepLiveness instead of killing the job.
	repo := newGitRepo(t)
	c, ctx, now := softLimitClock(t, workdirProcSample{})
	c.work = 0
	shellCalls := &callClock{}
	c.attach(repo, true, shellCalls)

	// Start the polling streak so stepLiveness records the clean baseline.
	shellCalls.beginTool("p0", "Monitor", map[string]any{"description": "check 0"}, "check 0")
	shellCalls.end("p0")
	*now = now.Add(time.Second)
	if c.stepLiveness(nil, *now, 0, false) {
		t.Fatalf("stopped on first poll: %v", context.Cause(ctx))
	}

	// Simulate a Bash command modifying a tracked file without calling Edit.
	if err := os.WriteFile(filepath.Join(repo, "shell-edit.txt"), []byte("updated via bash\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 4; i++ {
		id := fmt.Sprintf("p%d", i)
		shellCalls.beginTool(id, "Monitor", map[string]any{"description": id}, id)
		shellCalls.end(id)
	}
	*now = now.Add(time.Second)
	if c.stepLiveness(nil, *now, 0, false) || ctx.Err() != nil {
		t.Fatalf("shell file edit during polling streak did not reset breaker: err=%v cause=%v why=%q", ctx.Err(), context.Cause(ctx), c.hungReason())
	}

	// Now 4 more Monitor calls with NO further edits MUST trip errPollLoop.
	for i := 4; i < 8; i++ {
		id := fmt.Sprintf("p%d", i)
		shellCalls.beginTool(id, "Monitor", map[string]any{"description": id}, id)
		shellCalls.end(id)
	}
	*now = now.Add(time.Second)
	if !c.stepLiveness(nil, *now, 0, false) || !errors.Is(context.Cause(ctx), errPollLoop) {
		t.Fatalf("subsequent no-progress polling streak did not trip errPollLoop: err=%v cause=%v", ctx.Err(), context.Cause(ctx))
	}
}

func TestPollStreakDoesNotExtendSoftWorkLimit(t *testing.T) {
	c, ctx, now := softLimitClock(t, workdirProcSample{})
	calls := &callClock{}
	c.attach(t.TempDir(), true, calls)
	// Emit 3 Monitor calls (below pollWaitToolLimit=10, but inside inPollStreak()).
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("m%d", i)
		calls.beginTool(id, "Monitor", map[string]any{"description": id}, id)
		calls.end(id)
		c.noteOutput()
	}
	*now = now.Add(2 * time.Minute)
	c.noteOutput() // polling stream line keeps lastActivity fresh
	if !c.stepLiveness(nil, *now, 0, false) || !errors.Is(context.Cause(ctx), errWorkLimit) {
		t.Fatalf("polling streak extended soft work limit instead of stopping with errWorkLimit: err=%v cause=%v", ctx.Err(), context.Cause(ctx))
	}
}

// fakeClaudeCapturePrompt writes stdin (the prompt) to FAKE_OUT/prompt.txt and
// returns a clean result.
const fakeClaudeCapturePrompt = `#!/bin/sh
cat > "$FAKE_OUT/prompt.txt"
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done","usage":{"input_tokens":1,"output_tokens":1},"total_cost_usd":0}'
`

func TestPreRoundConflictCheckSurfacesConflictsInOpeningPrompt(t *testing.T) {
	rec := fakeCLI(t, "claude", fakeClaudeCapturePrompt)
	remote := newGitRepo(t)
	gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")

	// Seed shared.go and a protected workflow file on main.
	if err := os.MkdirAll(filepath.Join(remote, ".github", "workflows"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remote, "shared.go"), []byte("package app\nconst V = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remote, ".github", "workflows", "ci.yml"), []byte("name: ci\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", "-A")
	gitOut(t, remote, "commit", "-q", "-m", "base files")
	defaultBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")

	// Branch feat modifies both files one way.
	gitOut(t, remote, "checkout", "-q", "-b", "feat")
	if err := os.WriteFile(filepath.Join(remote, "shared.go"), []byte("package app\nconst V = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remote, ".github", "workflows", "ci.yml"), []byte("name: ci-feat\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", "-A")
	gitOut(t, remote, "commit", "-q", "-m", "feat change")

	// Target branch moves ahead with conflicting changes to both files.
	gitOut(t, remote, "checkout", "-q", defaultBranch)
	if err := os.WriteFile(filepath.Join(remote, "shared.go"), []byte("package app\nconst V = 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remote, ".github", "workflows", "ci.yml"), []byte("name: ci-main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", "-A")
	gitOut(t, remote, "commit", "-q", "-m", "main conflicting change")

	p := newTestProc(t)
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "agent", agentJob{
		CLI: "claude", Prompt: "Fix failing unit test.", Repo: remote,
		Base: "feat", Branch: "feat", Target: defaultBranch, Push: true,
		Permission: "edit_run", ProtectPaths: []string{".github/**"},
	})
	if o.State != "done" {
		t.Fatalf("outcome = %+v\nlog:\n%s", o, run.out.text())
	}
	promptBytes, err := os.ReadFile(filepath.Join(rec, "prompt.txt"))
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(promptBytes)
	for _, want := range []string{
		"## Pre-round merge conflict detected against " + defaultBranch,
		"shared.go",
		".github/workflows/ci.yml",
		"Protected files in conflict:",
		"git merge origin/" + defaultBranch,
		"Fix failing unit test.",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, prompt)
		}
	}
	if !strings.HasPrefix(prompt, "## Pre-round merge conflict detected") {
		t.Errorf("conflict banner should be prepended at top of prompt, got:\n%s", prompt)
	}
	res, _ := o.Result.(map[string]any)
	gotFiles, _ := res["pre_round_conflicts"].([]string)
	wantFiles := []string{".github/workflows/ci.yml", "shared.go"}
	if !slices.Equal(gotFiles, wantFiles) {
		t.Errorf("pre_round_conflicts = %v, want %v", gotFiles, wantFiles)
	}
	if !strings.Contains(run.out.text(), "Pre-round check: feat conflicts with "+defaultBranch) {
		t.Errorf("log missing pre-round conflict note:\n%s", run.out.text())
	}
}

func TestPreRoundConflictCheckSkipsCleanMergeAndReadOnly(t *testing.T) {
	rec := fakeCLI(t, "claude", fakeClaudeCapturePrompt)
	remote := newGitRepo(t)
	gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
	defaultBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")

	// Branch feat touches feat.txt; target touches main.txt (clean merge).
	gitOut(t, remote, "checkout", "-q", "-b", "feat")
	if err := os.WriteFile(filepath.Join(remote, "feat.txt"), []byte("feat\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", "feat.txt")
	gitOut(t, remote, "commit", "-q", "-m", "feat work")

	gitOut(t, remote, "checkout", "-q", defaultBranch)
	if err := os.WriteFile(filepath.Join(remote, "main.txt"), []byte("main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", "main.txt")
	gitOut(t, remote, "commit", "-q", "-m", "main work")

	p := newTestProc(t)
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "agent", agentJob{
		CLI: "claude", Prompt: "Fix lint.", Repo: remote,
		Base: "feat", Branch: "feat", Target: defaultBranch, Push: true,
		Permission: "edit_run",
	})
	if o.State != "done" {
		t.Fatalf("outcome = %+v\nlog:\n%s", o, run.out.text())
	}
	promptBytes, err := os.ReadFile(filepath.Join(rec, "prompt.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(promptBytes) != "Fix lint." {
		t.Errorf("clean merge modified prompt: %q", string(promptBytes))
	}
	res, _ := o.Result.(map[string]any)
	if _, exists := res["pre_round_conflicts"]; exists {
		t.Errorf("clean merge set pre_round_conflicts: %+v", res)
	}
	if !strings.Contains(run.out.text(), "merges cleanly with no conflicts") {
		t.Errorf("log missing clean-merge note:\n%s", run.out.text())
	}
}
