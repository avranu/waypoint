package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fakeClaudeNoting = `#!/bin/sh
# Records where its commands are to note their slot waits, and whether the file exists.
out="$FAKE_OUT"
printf '%s' "$WAYPOINT_SLOT_WAITS" > "$out/waits"
if [ -f "$WAYPOINT_SLOT_WAITS" ]; then echo yes > "$out/exists"; fi
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done","usage":{"input_tokens":1,"output_tokens":1},"total_cost_usd":0}'
`

func TestAgentJobGetsASlotWaitsFile(t *testing.T) {
	rec := fakeCLI(t, "claude", fakeClaudeNoting)
	remote := newGitRepo(t)
	p := newTestProc(t)
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "agent", agentJob{CLI: "claude", Prompt: "x", Repo: remote, WorkTimeout: 30})
	if o.State != "done" {
		t.Fatalf("outcome = %+v\nlog:\n%s", o, run.out.text())
	}
	raw, err := os.ReadFile(filepath.Join(rec, "waits"))
	if err != nil || len(raw) == 0 {
		t.Fatalf("the CLI saw no WAYPOINT_SLOT_WAITS: %q, %v", raw, err)
	}
	if got := string(raw); !strings.HasPrefix(got, filepath.Join(p.cacheDir(), "work")) || !strings.HasSuffix(got, "job7.slotwaits") {
		t.Errorf("WAYPOINT_SLOT_WAITS = %q", got)
	}
	if b, _ := os.ReadFile(filepath.Join(rec, "exists")); strings.TrimSpace(string(b)) != "yes" {
		t.Errorf("the file didn't exist while the CLI ran")
	}
	if _, err := os.Stat(string(raw)); err == nil {
		t.Error("the waits file outlived the job")
	}
}

const fakeClaudeSlow = `#!/bin/sh
exec sleep 60
`

func TestAgentJobStopsAtItsWorkLimit(t *testing.T) {
	fakeCLI(t, "claude", fakeClaudeSlow)
	remote := newGitRepo(t)
	p := newTestProc(t)
	// The CLI's start counts as activity, so a silent one is stopped once
	// activeWorkGrace has passed after the target.
	old, oldGrace := clockEvery, activeWorkGrace
	clockEvery = 50 * time.Millisecond
	activeWorkGrace = 200 * time.Millisecond
	t.Cleanup(func() { clockEvery, activeWorkGrace = old, oldGrace })
	run := newRun(10 * time.Minute)
	start := time.Now()
	o := p.execAgent(context.Background(), run, "agent", agentJob{CLI: "claude", Prompt: "x", Repo: remote, WorkTimeout: 1})
	if o.State != "failed" || !strings.Contains(o.Error, "of work") || !strings.Contains(o.Error, "1s") {
		t.Fatalf("outcome = %+v\nlog:\n%s", o, run.out.text())
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("took %s: the work limit didn't end it", d)
	}
}

const fakeClaudeActivePastSoftLimit = `#!/bin/sh
cat > /dev/null
i=0
while [ $i -lt 8 ]; do
  printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"text","text":"working"}]}}'
  sleep 0.25
  i=$((i + 1))
done
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"finished cleanly","usage":{"input_tokens":1,"output_tokens":1},"total_cost_usd":0}'
`

func TestAgentJobFinishesPastSoftWorkLimitWhenActive(t *testing.T) {
	fakeCLI(t, "claude", fakeClaudeActivePastSoftLimit)
	remote := newGitRepo(t)
	p := newTestProc(t)
	oldClock, oldGrace := clockEvery, activeWorkGrace
	clockEvery = 50 * time.Millisecond
	activeWorkGrace = 1 * time.Second
	t.Cleanup(func() {
		clockEvery = oldClock
		activeWorkGrace = oldGrace
	})
	run := newRun(10 * time.Second)
	o := p.execAgent(context.Background(), run, "agent", agentJob{CLI: "claude", Prompt: "x", Repo: remote, WorkTimeout: 1})
	if o.State != "done" {
		t.Fatalf("actively progressing agent was killed instead of finishing: outcome = %+v\nlog:\n%s", o, run.out.text())
	}
	if !strings.Contains(run.out.text(), "still actively working") {
		t.Errorf("expected soft-limit extension note in log:\n%s", run.out.text())
	}
}

const fakeClaudeHangsAfterCommit = `#!/bin/sh
cat > /dev/null
echo done > saved.txt
git add saved.txt
git -c user.name=agent -c user.email=agent@example.invalid commit -q -m "Partial fix"
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"stuck-cmd"}}]}}'
exec sleep 60
`

func TestHungAgentStopsEarlyAndSalvagesCommits(t *testing.T) {
	fakeCLI(t, "claude", fakeClaudeHangsAfterCommit)
	remote := newGitRepo(t)
	gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
	p := newTestProc(t)
	oldClock, oldQuiet, oldToolQuiet, oldSample := clockEvery, hangQuietTimeout, hangToolQuietTimeout, procSampleEvery
	oldProcFn := sampleWorkdirProcsFn
	clockEvery = 50 * time.Millisecond
	procSampleEvery = 100 * time.Millisecond
	hangQuietTimeout = 300 * time.Millisecond
	hangToolQuietTimeout = 400 * time.Millisecond
	sampleWorkdirProcsFn = func(string) (workdirProcSample, bool) {
		k := procKey{pid: 999, start: 1}
		return workdirProcSample{procs: map[procKey]uint64{k: 1}, io: map[procKey]uint64{k: 1}, cpu: 1, ioSum: 1}, true
	}
	t.Cleanup(func() {
		clockEvery = oldClock
		hangQuietTimeout = oldQuiet
		hangToolQuietTimeout = oldToolQuiet
		procSampleEvery = oldSample
		sampleWorkdirProcsFn = oldProcFn
	})
	run := newRun(30 * time.Second)
	start := time.Now()
	o := p.execAgent(context.Background(), run, "agent", agentJob{
		CLI: "claude", Prompt: "x", Repo: remote, Branch: "agent/hung", Push: true,
		Permission: "edit_run", CommitMessage: "Round", KeepOnTimeout: true,
	})
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("took %s: hang detector did not stop job early", d)
	}
	if o.State != "failed" || !strings.Contains(o.Error, "timed out after appearing hung") || !strings.Contains(o.Error, "stuck-cmd") {
		t.Fatalf("outcome = %+v\nlog:\n%s", o, run.out.text())
	}
	res, _ := o.Result.(map[string]any)
	if res["pushed"] != true || res["timed_out"] != true {
		t.Fatalf("hung job did not salvage commits: %+v", res)
	}
	if got := gitOut(t, remote, "log", "-1", "--format=%s", "agent/hung"); got != "Partial fix" {
		t.Errorf("pushed commit = %q, want Partial fix", got)
	}
}
