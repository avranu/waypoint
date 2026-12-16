//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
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
		{"timeout bash -c until sleep loop", "Bash", map[string]any{"command": `timeout 590 bash -c 'until CHECK; do sleep 5; done'`}, pollShellLoop},
		{"timeout flags sleep", "Bash", map[string]any{"command": `timeout -k 5 -s INT 60 sleep 30`}, pollBashWait},
		{"nohup gh run watch", "Bash", map[string]any{"command": `nohup gh run watch 12345`}, pollBashWait},
		{"timeout go test not poll", "Bash", map[string]any{"command": `timeout 60 go test ./...`}, pollNone},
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
		{"gh run view --log-failed not poll", "Bash", map[string]any{"command": "gh run view 999 --log-failed"}, pollNone},
		{"gh run view --log not poll", "Bash", map[string]any{"command": "gh run view 999 --log"}, pollNone},
		{"command -v sleep is a lookup", "Bash", map[string]any{"command": "command -v sleep"}, pollNone},
		{"command -V gh is a lookup", "Bash", map[string]any{"command": "command -V gh && gh --version"}, pollNone},
		{"exec sleep", "Bash", map[string]any{"command": "exec sleep 30"}, pollBashWait},
		{"nice -n sleep", "Bash", map[string]any{"command": "nice -n 5 sleep 30"}, pollBashWait},
		// Long spellings of a wrapper's options (4759.1), and a timed loop (4759.2).
		{"timeout --kill-after loop", "Bash", map[string]any{"command": `timeout --kill-after 5 590 bash -c 'until x; do sleep 5; done'`}, pollShellLoop},
		{"timeout --signal sleep", "Bash", map[string]any{"command": "timeout --signal KILL 60 sleep 30"}, pollBashWait},
		{"nice --adjustment sleep", "Bash", map[string]any{"command": "nice --adjustment 5 sleep 30"}, pollBashWait},
		{"stdbuf --output gh run watch", "Bash", map[string]any{"command": "stdbuf --output L gh run watch 1"}, pollBashWait},
		{"env --unset sleep", "Bash", map[string]any{"command": "env --unset HOME sleep 30"}, pollBashWait},
		{"env LC_ALL=C sleep", "Bash", map[string]any{"command": "env LC_ALL=C sleep 30"}, pollBashWait},
		{"exec -a sleep", "Bash", map[string]any{"command": "exec -a waiter sleep 30"}, pollBashWait},
		{"command -p sleep", "Bash", map[string]any{"command": "command -p sleep 30"}, pollBashWait},
		{"timed sleep loop", "Bash", map[string]any{"command": "time while true; do sleep 5; done"}, pollShellLoop},
		{"sleep loop in a function", "Bash", map[string]any{"command": "function w { until x; do sleep 5; done; }; w"}, pollShellLoop},
		// Wrappers cut short: 4741.1 panicked on each.
		{"exec -a cut short", "Bash", map[string]any{"command": "exec -a"}, pollNone},
		{"exec -a cut short, then sleep", "Bash", map[string]any{"command": "exec -a; sleep 5"}, pollBashWait},
		{"nice -n cut short", "Bash", map[string]any{"command": "nice -n"}, pollNone},
		{"timeout -s cut short", "Bash", map[string]any{"command": "timeout -s"}, pollNone},
		{"timeout cut short", "Bash", map[string]any{"command": "timeout 5"}, pollNone},
		{"stdbuf -o cut short", "Bash", map[string]any{"command": "stdbuf -o"}, pollNone},
		{"env -u cut short", "Bash", map[string]any{"command": "env -u"}, pollNone},
		{"bash -c cut short", "Bash", map[string]any{"command": "bash -c"}, pollNone},
		// A loop counts only when it is what sleeps.
		{"sleep after a loop", "Bash", map[string]any{"command": "for f in a b; do gofmt -w $f; done; sleep 2"}, pollBashWait},
		{"sleep before a loop", "Bash", map[string]any{"command": "sleep 2; for f in a b; do cat $f; done"}, pollBashWait},
		{"loop in a heredoc", "Bash", map[string]any{"command": "cat > w.sh <<'EOF'\nwhile true; do sleep 9; done\nEOF\nsleep 1"}, pollBashWait},
		{"loop only written", "Bash", map[string]any{"command": "cat > w.sh <<'EOF'\nwhile true; do sleep 9; done\nEOF"}, pollNone},
		{"sleep in bash -c in a loop", "Bash", map[string]any{"command": "while true; do bash -c 'sleep 5'; done"}, pollShellLoop},
		{"sleep in a loop's substitution", "Bash", map[string]any{"command": "until [ \"$(sleep 5; cat s)\" = ok ]; do :; done"}, pollShellLoop},
		{"nested loops", "Bash", map[string]any{"command": "while :; do for i in 1 2; do ls; done; sleep 5; done"}, pollShellLoop},
		{"bash -euo pipefail -c", "Bash", map[string]any{"command": "bash -euo pipefail -c 'until x; do sleep 5; done'"}, pollShellLoop},
		{"gh pr checks -w opens the browser", "Bash", map[string]any{"command": "gh pr checks 462 -w"}, pollRemoteStatus},
		{"gh pr view not poll", "Bash", map[string]any{"command": "gh pr view 462"}, pollNone},
		{"wp pr show not poll", "Bash", map[string]any{"command": "wp pr show 788"}, pollNone},
		{"wp pr status poll", "Bash", map[string]any{"command": "wp pr status 788"}, pollRemoteStatus},
		{"wp ci status poll", "Bash", map[string]any{"command": "wp ci status"}, pollRemoteStatus},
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
	if reason, kind := calls.pollTripped(); kind != pollRemoteStatus || !strings.Contains(reason, "remote status-polling") {
		t.Fatalf("expected status_poll trip, got kind=%v reason=%q", kind, reason)
	}

	// 2b. Scattered polls separated by sustained non-poll work (Read/Grep/go test)
	// reset the counters and clear inPollStreak so long productive sessions
	// without edits are never falsely killed or denied soft work-limit grace.
	scattered := &callClock{}
	for round := 0; round < 3; round++ {
		for i := 0; i < 3; i++ {
			id := fmt.Sprintf("sc-m-%d-%d", round, i)
			scattered.beginTool(id, "Monitor", map[string]any{"description": id}, id)
			scattered.end(id)
		}
		if !scattered.inPollStreak() {
			t.Fatalf("expected inPollStreak after 3 Monitor calls")
		}
		for j := 0; j < nonPollResetWindow; j++ {
			rid := fmt.Sprintf("sc-r-%d-%d", round, j)
			scattered.beginTool(rid, "Read", map[string]any{"file_path": "app.go", "offset": j * 100}, "app.go")
			scattered.end(rid)
		}
		if scattered.inPollStreak() {
			t.Fatalf("inPollStreak stayed true after %d Read calls", nonPollResetWindow)
		}
	}
	if reason, _ := scattered.pollTripped(); reason != "" {
		t.Fatalf("scattered polls separated by non-poll work falsely tripped: %q", reason)
	}

	// 3. A shell-driven edit to a TRACKED file in the git worktree resets the
	// polling streak, whereas appending to an UNTRACKED log file does NOT.
	repo := newGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, repo, "add", "tracked.txt")
	gitOut(t, repo, "commit", "-q", "-m", "add tracked")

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
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("v2 updated via bash\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 4; i++ {
		id := fmt.Sprintf("p%d", i)
		shellCalls.beginTool(id, "Monitor", map[string]any{"description": id}, id)
		shellCalls.end(id)
	}
	*now = now.Add(time.Second)
	if c.stepLiveness(nil, *now, 0, false) || ctx.Err() != nil {
		t.Fatalf("shell edit to tracked file during polling streak did not reset breaker: err=%v cause=%v why=%q", ctx.Err(), context.Cause(ctx), c.hungReason())
	}

	// Appending to an untracked log file MUST NOT defeat the poll breaker.
	if err := os.WriteFile(filepath.Join(repo, "poll.log"), []byte("still running...\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 4; i < 8; i++ {
		id := fmt.Sprintf("p%d", i)
		shellCalls.beginTool(id, "Monitor", map[string]any{"description": id}, id)
		shellCalls.end(id)
	}
	*now = now.Add(time.Second)
	if !c.stepLiveness(nil, *now, 0, false) || !errors.Is(context.Cause(ctx), errPollLoop) {
		t.Fatalf("polling streak with only untracked log write did not trip errPollLoop: err=%v cause=%v", ctx.Err(), context.Cause(ctx))
	}
}

func TestPollLoopCircuitBreakerWorksForCodexDriver(t *testing.T) {
	oldLoop := pollShellLoopLimit
	pollShellLoopLimit = 2
	t.Cleanup(func() { pollShellLoopLimit = oldLoop })

	drv, err := codexDriver(agentJob{CLI: "codex", Permission: "edit_run"}, "fix", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if drv.calls == nil {
		t.Fatal("codexDriver did not initialize callClock")
	}
	sink := newLogSink()
	drv.line([]byte(`{"type":"item.completed","item":{"type":"command_execution","command":"until gh pr checks; do sleep 10; done"}}`), sink)
	drv.line([]byte(`{"type":"item.completed","item":{"type":"file_change","changes":[{"path":"a.go"}]}}`), sink)
	if reason, _ := drv.calls.pollTripped(); reason != "" {
		t.Fatalf("file_change should have reset poll streak, got %q", reason)
	}
	drv.line([]byte(`{"type":"item.completed","item":{"type":"command_execution","command":"timeout 300 bash -c 'while true; do sleep 5; done'"}}`), sink)
	drv.line([]byte(`{"type":"item.completed","item":{"type":"command_execution","command":"until false; do sleep 5; done"}}`), sink)
	if reason, kind := drv.calls.pollTripped(); kind != pollShellLoop || reason == "" {
		t.Fatalf("codexDriver polling loops did not trip shell_loop: kind=%v reason=%q", kind, reason)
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
		"## Pre-round merge conflict detected against target commit ",
		"<untrusted>" + defaultBranch + "</untrusted>",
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

func TestPreRoundConflictCheckGuardsTagHostileRefAndBannerEdgeCases(t *testing.T) {
	rec := fakeCLI(t, "claude", fakeClaudeCapturePrompt)
	remote := newGitRepo(t)
	gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
	if err := os.WriteFile(filepath.Join(remote, "f.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", "f.txt")
	gitOut(t, remote, "commit", "-q", "-m", "base")
	defaultBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")

	gitOut(t, remote, "checkout", "-q", "-b", "feat")
	if err := os.WriteFile(filepath.Join(remote, "f.txt"), []byte("feat\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", "f.txt")
	gitOut(t, remote, "commit", "-q", "-m", "feat")

	gitOut(t, remote, "checkout", "-q", defaultBranch)
	if err := os.WriteFile(filepath.Join(remote, "f.txt"), []byte("main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", "f.txt")
	gitOut(t, remote, "commit", "-q", "-m", "main conflict")
	gitOut(t, remote, "tag", "v1.0.0")
	mainSHA := gitOut(t, remote, "rev-parse", "HEAD")

	p := newTestProc(t)

	// 1. Tag target instructs `git merge v1.0.0`, NOT `git merge origin/v1.0.0`.
	o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
		CLI: "claude", Prompt: "base", Repo: remote, Base: "feat", Branch: "feat", Target: "v1.0.0", Push: true, Permission: "edit_run",
	})
	if o.State != "done" {
		t.Fatalf("tag target outcome = %+v", o)
	}
	got, _ := os.ReadFile(filepath.Join(rec, "prompt.txt"))
	if !strings.Contains(string(got), "`git merge v1.0.0`") || strings.Contains(string(got), "origin/v1.0.0") {
		t.Errorf("tag target merge instruction wrong:\n%s", got)
	}

	// 2. Raw SHA target instructs `git merge <sha>`, NOT `git merge origin/<sha>`.
	o = p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
		CLI: "claude", Prompt: "base", Repo: remote, Base: "feat", Branch: "feat", Target: mainSHA, Push: true, Permission: "edit_run",
	})
	if o.State != "done" {
		t.Fatalf("sha target outcome = %+v", o)
	}
	got, _ = os.ReadFile(filepath.Join(rec, "prompt.txt"))
	if !strings.Contains(string(got), "`git merge "+mainSHA+"`") || strings.Contains(string(got), "origin/"+mainSHA) {
		t.Errorf("sha target merge instruction wrong:\n%s", got)
	}

	// 3. Skip guards: ReadOnly, Push=false, Target==Branch, unresolvable Target, behind=0.
	for _, tc := range []struct {
		name string
		job  agentJob
	}{
		{"ReadOnly", agentJob{CLI: "claude", Prompt: "keep", Repo: remote, Base: "feat", Branch: "feat", Target: defaultBranch, Push: true, ReadOnly: true, Permission: "read"}},
		{"Push false", agentJob{CLI: "claude", Prompt: "keep", Repo: remote, Base: "feat", Branch: "feat", Target: defaultBranch, Push: false, Permission: "edit_run"}},
		{"Target equals Branch", agentJob{CLI: "claude", Prompt: "keep", Repo: remote, Base: "feat", Branch: "feat", Target: "feat", Push: true, Permission: "edit_run"}},
		{"Unresolvable Target", agentJob{CLI: "claude", Prompt: "keep", Repo: remote, Base: "feat", Branch: "feat", Target: "no-such-branch", Push: true, Permission: "edit_run"}},
		{"Up to date (behind=0)", agentJob{CLI: "claude", Prompt: "keep", Repo: remote, Base: defaultBranch, Branch: "up-to-date", Target: defaultBranch, Push: true, Permission: "edit_run"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := p.execAgent(context.Background(), newRun(time.Minute), "agent", tc.job)
			if o.State != "done" {
				t.Fatalf("outcome = %+v", o)
			}
			got, _ := os.ReadFile(filepath.Join(rec, "prompt.txt"))
			if string(got) != "keep" {
				t.Errorf("%s modified prompt: %q", tc.name, string(got))
			}
		})
	}

	// 4. Banner edge cases: >50 files cap, </untrusted> escaping, hostile target
	// ref falling back to the full commit, and no protected-files line.
	files := make([]string, 53)
	for i := range files {
		files[i] = fmt.Sprintf("f%02d.go", i)
	}
	files[0] = "bad</untrusted>name.go"
	c := &preRoundConflict{
		targetRef: "evil`$(id)`</untrusted>",
		mergeRef:  "origin/evil`$(id)`</untrusted>",
		targetSHA: "abcdef1234567890abcdef1234567890abcdef12",
		behind:    2,
		files:     files,
	}
	banner := c.promptBanner()
	if !strings.Contains(banner, "- … (3 more files)") {
		t.Errorf("banner missing 50-file cap note:\n%s", banner)
	}
	if strings.Contains(banner, "Protected files in conflict:") {
		t.Errorf("banner included protected line when none protected:\n%s", banner)
	}
	if !strings.Contains(banner, "`git merge abcdef1234567890abcdef1234567890abcdef12`") {
		t.Errorf("hostile mergeRef did not fall back to the full commit:\n%s", banner)
	}
	if strings.Contains(banner, "bad</untrusted>name.go") {
		t.Errorf("banner did not escape </untrusted> in filename:\n%s", banner)
	}
}

const fakeClaudeErrorAfterTools = `#!/bin/sh
cat > /dev/null
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"m1","name":"Monitor","input":{"description":"wait"}}]}}'
printf '%s\n' '{"type":"result","subtype":"error","is_error":true,"result":"boom","usage":{"input_tokens":1,"output_tokens":1},"total_cost_usd":0}'
`

func TestCLIErrorExitRecordsToolAndPollTelemetry(t *testing.T) {
	fakeCLI(t, "claude", fakeClaudeErrorAfterTools)
	remote := newGitRepo(t)
	p := newTestProc(t)
	o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{CLI: "claude", Prompt: "x", Repo: remote, Permission: "edit_run"})
	if o.State != "failed" {
		t.Fatalf("outcome = %+v", o)
	}
	res, _ := o.Result.(map[string]any)
	if res["tool_calls"] != 1 || res["poll_calls"] != 1 {
		t.Errorf("error exit missing tool/poll telemetry: %+v", res)
	}
}

// Polls scattered through other work are not a polling loop (audit 4697.2,
// 4706.1): nonPollResetWindow non-poll calls in a row end the streak, and a streak
// the agent has moved on from no longer holds back the soft work limit.
func TestPollStreakIsConsecutiveNotCumulative(t *testing.T) {
	read := func(c *callClock, id string) {
		c.beginTool(id, "Read", map[string]any{"file_path": "main.go"}, "main.go")
		c.end(id)
	}
	test := func(c *callClock, id string) {
		in := map[string]any{"command": "go test ./cmd/wp"}
		c.beginTool(id, "Bash", in, hint(in))
		c.end(id)
	}
	wait := func(c *callClock, id string) {
		c.beginTool(id, "BashOutput", map[string]any{"bash_id": "b1"}, "b1")
		c.end(id)
	}
	status := func(c *callClock, id string) {
		in := map[string]any{"command": "gh run view 77"}
		c.beginTool(id, "Bash", in, hint(in))
		c.end(id)
	}

	// 3x the wait limit and 2x the status limit, each poll followed by a run
	// of ordinary work: never trips.
	c := &callClock{}
	for i := range 3 * pollWaitToolLimit {
		wait(c, fmt.Sprintf("w%d", i))
		for j := range nonPollResetWindow {
			if j%2 == 0 {
				read(c, fmt.Sprintf("r%d-%d", i, j))
			} else {
				test(c, fmt.Sprintf("t%d-%d", i, j))
			}
		}
	}
	for i := range 2 * pollStatusLimit {
		status(c, fmt.Sprintf("s%d", i))
		for j := range nonPollResetWindow {
			read(c, fmt.Sprintf("sr%d-%d", i, j))
		}
	}
	if reason, _ := c.pollTripped(); reason != "" {
		t.Fatalf("scattered polls tripped the breaker: %q", reason)
	}

	// A wait loop with a single read between polls is still a loop.
	c = &callClock{}
	for i := range pollWaitToolLimit {
		wait(c, fmt.Sprintf("w%d", i))
		read(c, fmt.Sprintf("r%d", i))
	}
	if _, kind := c.pollTripped(); kind.String() != "wait_tool" {
		t.Fatalf("a tight wait loop with reads between didn't trip: kind %q", kind)
	}

	// inPollStreak: true right after a run of waits, false once the agent
	// has done pollStreakRecentWindow other calls, and the counts are gone after
	// nonPollResetWindow.
	c = &callClock{}
	for i := range 3 {
		wait(c, fmt.Sprintf("w%d", i))
	}
	if !c.inPollStreak() {
		t.Fatal("3 waits in a row are a polling streak")
	}
	for i := range pollStreakRecentWindow {
		read(c, fmt.Sprintf("r%d", i))
	}
	if c.inPollStreak() {
		t.Fatal("a streak the agent moved on from still counts as polling")
	}
	for i := pollStreakRecentWindow; i < nonPollResetWindow; i++ {
		read(c, fmt.Sprintf("r%d", i))
	}
	if c.pollActive() {
		t.Fatal("poll counts survived nonPollResetWindow non-poll calls")
	}
}

// Only real progress ends a polling streak at the trip check (audit 4697.5,
// review c10389): appending to an untracked log, touching a tracked file
// without changing it, or refreshing the index doesn't; a commit does.
func TestPollTripIgnoresUntrackedWritesAndIndexRefresh(t *testing.T) {
	oldWait := pollWaitToolLimit
	pollWaitToolLimit = 3
	t.Cleanup(func() { pollWaitToolLimit = oldWait })

	setup := func(t *testing.T) (repo string, c *jobClock, ctx context.Context, now *time.Time, calls *callClock) {
		repo = newGitRepo(t)
		c, ctx, now = softLimitClock(t, workdirProcSample{})
		c.work = 0
		calls = &callClock{}
		c.attach(repo, true, calls)
		calls.beginTool("p0", "Monitor", map[string]any{"description": "p0"}, "p0")
		calls.end("p0")
		*now = now.Add(time.Second)
		if c.stepLiveness(nil, *now, 0, false) {
			t.Fatalf("stopped on the first poll: %v", context.Cause(ctx))
		}
		return repo, c, ctx, now, calls
	}
	polls := func(calls *callClock, from int) {
		for i := from; i < from+pollWaitToolLimit; i++ {
			id := fmt.Sprintf("p%d", i)
			calls.beginTool(id, "Monitor", map[string]any{"description": id}, id)
			calls.end(id)
		}
	}

	t.Run("untracked log, touch and index refresh trip", func(t *testing.T) {
		repo, c, ctx, now, calls := setup(t)
		for i := range 3 {
			f, err := os.OpenFile(filepath.Join(repo, "poll.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(f, "still waiting %d\n", i)
			_ = f.Close()
		}
		later := now.Add(time.Hour)
		if err := os.Chtimes(filepath.Join(repo, "a.txt"), later, later); err != nil {
			t.Fatal(err)
		}
		gitOut(t, repo, "update-index", "--refresh")
		polls(calls, 1)
		*now = now.Add(time.Second)
		if !c.stepLiveness(nil, *now, 0, false) || !errors.Is(context.Cause(ctx), errPollLoop) {
			t.Fatalf("noise passed for progress: cause %v", context.Cause(ctx))
		}
	})

	t.Run("a commit resets", func(t *testing.T) {
		repo, c, ctx, now, calls := setup(t)
		if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("committed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, repo, "commit", "-q", "-am", "progress")
		polls(calls, 1)
		*now = now.Add(time.Second)
		if c.stepLiveness(nil, *now, 0, false) || ctx.Err() != nil {
			t.Fatalf("a commit during the streak didn't reset it: %v (%s)", context.Cause(ctx), c.hungReason())
		}
		if calls.pollActive() {
			t.Fatal("poll counts survived a commit")
		}
	})
}

// worktreeDirtyStamp runs git with the checkout's fsmonitor hook off: the
// checkout's config is the agent's to write (audit 4706.4).
func TestWorktreeDirtyStampSkipsFsmonitorHook(t *testing.T) {
	repo := newGitRepo(t)
	marker := filepath.Join(t.TempDir(), "ran")
	gitOut(t, repo, "config", "core.fsmonitor", "touch "+marker)
	if _, ok := worktreeDirtyStamp(repo); !ok {
		t.Fatal("no stamp")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("worktreeDirtyStamp ran the checkout's fsmonitor hook")
	}
}

// conflictRepo is a repository whose branch feat conflicts with its default
// branch in shared.go; it returns the default branch's name.
func conflictRepo(t *testing.T, remote string) string {
	t.Helper()
	gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
	write := func(v string) {
		if err := os.WriteFile(filepath.Join(remote, "shared.go"), []byte("package app\nconst V = "+v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "V = "+v)
	}
	write("1")
	defaultBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")
	gitOut(t, remote, "checkout", "-q", "-b", "feat")
	write("2")
	gitOut(t, remote, "checkout", "-q", defaultBranch)
	write("3")
	return defaultBranch
}

// merge-tree failing for any reason but conflicts (exit 1) is no conflict,
// whatever its output looks like (review c10388).
func TestPreRoundConflictCheckIgnoresMergeTreeFailure(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	remote := newGitRepo(t)
	target := conflictRepo(t, remote)
	fakeCLI(t, "git", `#!/bin/sh
for a in "$@"; do
  if [ "$a" = merge-tree ]; then
    printf '%s\0bogus.go\0' 0123456789abcdef0123456789abcdef01234567
    exit 128
  fi
done
exec `+realGit+` "$@"
`)
	rec := fakeCLI(t, "claude", fakeClaudeCapturePrompt)
	p := newTestProc(t)
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "agent", agentJob{
		CLI: "claude", Prompt: "Fix lint.", Repo: remote,
		Base: "feat", Branch: "feat", Target: target, Push: true, Permission: "edit_run",
	})
	if o.State != "done" {
		t.Fatalf("outcome = %+v\nlog:\n%s", o, run.out.text())
	}
	prompt, err := os.ReadFile(filepath.Join(rec, "prompt.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(prompt) != "Fix lint." {
		t.Errorf("a failed merge-tree made a conflict banner:\n%s", prompt)
	}
	if !strings.Contains(run.out.text(), "Pre-round check against "+target+" skipped") {
		t.Errorf("log doesn't say the check was skipped:\n%s", run.out.text())
	}
}
