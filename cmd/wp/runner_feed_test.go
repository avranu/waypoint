package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

const untilLoop = "until gh pr checks 7; do sleep 5; done"

// streamCall prints one tool call as a CLI's stream does, from its start to
// its end: shell runs command, edit changes a file.
type streamCall struct {
	driver func(t *testing.T) *cliDriver
	shell  func(id int, command, output string, code int) []string
	edit   func(id int) []string
}

func jsonLine(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// streamCalls are the CLIs' own event shapes: cursor-agent 2026.12.10's
// tool_call messages and agy 1.5.31's step_update with its tool_info.
func streamCalls(t *testing.T) map[string]streamCall {
	must := func(d *cliDriver, err error) *cliDriver {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	job := agentJob{Permission: "edit_run"}
	cursor := func(subtype string, id int, call map[string]any) string {
		call["toolCallId"], call["startedAtMs"], call["hookAdditionalContexts"] = fmt.Sprint(id), "17", []any{}
		return jsonLine(t, map[string]any{"type": "tool_call", "subtype": subtype, "call_id": fmt.Sprint("c", id), "tool_call": call, "session_id": "s"})
	}
	agy := func(state string, id int, name string, info map[string]any) string {
		u := map[string]any{"conversation_id": "v", "step_index": id, "state": state, "step_type": "tool", "tool_name": name}
		if info != nil {
			info["name"] = name
			u["tool_info"] = info
		}
		return jsonLine(t, map[string]any{"event": "step_update", "step_update": u})
	}
	return map[string]streamCall{
		"cursor": {
			driver: func(t *testing.T) *cliDriver { return must(cursorDriver(job, "fix", t.TempDir())) },
			shell: func(id int, command, output string, code int) []string {
				args := map[string]any{"command": command, "toolCallId": fmt.Sprint(id), "timeout": 30000}
				outcome := map[bool]string{true: "success", false: "failure"}[code == 0]
				return []string{
					cursor("started", id, map[string]any{"shellToolCall": map[string]any{"args": args}}),
					cursor("completed", id, map[string]any{"shellToolCall": map[string]any{"args": args, "result": map[string]any{
						outcome: map[string]any{"exitCode": code, "stdout": output, "stderr": "", "executionTime": 100 + id}, "isBackground": false}}}),
				}
			},
			edit: func(id int) []string {
				call := map[string]any{"editToolCall": map[string]any{"args": map[string]any{"path": "a.go"}}}
				return []string{cursor("started", id, call), cursor("completed", id, call)}
			},
		},
		"antigravity": {
			driver: func(t *testing.T) *cliDriver { return must(antigravityDriver(job, "fix", t.TempDir())) },
			shell: func(id int, command, output string, code int) []string {
				args := map[string]any{"CommandLine": command, "WaitMsBeforeAsync": 5000}
				done := map[string]any{"parameters": args, "output": output}
				if code != 0 {
					done["error"] = map[string]any{"type": "tool", "message": output}
				}
				return []string{
					agy("ACTIVE", id, "run_command", nil),
					agy("ACTIVE", id, "run_command", map[string]any{"parameters": args}),
					agy("ACTIVE", id, "run_command", map[string]any{"parameters": args}),
					agy("DONE", id, "run_command", done),
				}
			},
			edit: func(id int) []string {
				info := map[string]any{"parameters": map[string]any{"TargetFile": "a.go"}}
				return []string{agy("ACTIVE", id, "write_to_file", info), agy("DONE", id, "write_to_file", info)}
			},
		},
		"codex": {
			driver: func(t *testing.T) *cliDriver { return must(codexDriver(job, "fix", t.TempDir())) },
			shell: func(_ int, command, output string, code int) []string {
				return []string{jsonLine(t, map[string]any{"type": "item.completed", "item": map[string]any{
					"type": "command_execution", "command": "/bin/bash -lc '" + command + "'", "aggregated_output": output, "exit_code": code}})}
			},
			edit: func(int) []string {
				return []string{`{"type":"item.completed","item":{"type":"file_change","changes":[{"path":"a.go"}]}}`}
			},
		},
		"opencode": {
			driver: func(t *testing.T) *cliDriver {
				p := newTestProc(t)
				p.ocFormatKnown, p.ocFormat = true, true
				return must(p.opencodeDriver(t.Context(), job, "fix", "", t.TempDir()))
			},
			shell: func(_ int, command, output string, code int) []string {
				state := map[string]any{"status": "completed", "input": map[string]any{"command": command}, "output": output}
				if code != 0 {
					state = map[string]any{"status": "error", "input": map[string]any{"command": command}, "error": output}
				}
				return []string{jsonLine(t, map[string]any{"type": "tool_use", "part": map[string]any{"tool": "bash", "state": state}})}
			},
			edit: func(int) []string {
				return []string{`{"type":"tool_use","part":{"tool":"edit","state":{"status":"completed","input":{"filePath":"a.go"}}}}`}
			},
		},
	}
}

// Every CLI's stream feeds the breaker the commands it runs, once for each
// call however often the stream reports it (audits 4697.7, 4791.1).
func TestEveryDriverFeedsThePollBreaker(t *testing.T) {
	for cli, sc := range streamCalls(t) {
		t.Run(cli, func(t *testing.T) {
			d, out := sc.driver(t), newLogSink()
			if !d.isStream || d.calls == nil {
				t.Fatalf("isStream = %v, calls = %v: the breaker can't see this CLI's calls", d.isStream, d.calls)
			}
			id := 0
			feed := func(lines []string) {
				id++
				for _, l := range lines {
					d.line([]byte(l), out)
				}
			}
			for range pollShellLoopLimit - 1 {
				feed(sc.shell(id, untilLoop, "pending", 1))
			}
			if got, want := d.calls.TotalPollCalls(), pollShellLoopLimit-1; got != want {
				t.Fatalf("counted %d polls, want %d", got, want)
			}
			if d.calls.Total() != id || d.calls.openCount() != 0 {
				t.Errorf("counted %d calls with %d still open, want %d and 0", d.calls.Total(), d.calls.openCount(), id)
			}
			feed(sc.edit(id))
			if d.calls.pollActive() {
				t.Error("an edit didn't end the polling streak")
			}
			for range pollShellLoopLimit {
				if why, _ := d.calls.pollTripped(); why != "" {
					t.Fatalf("tripped early: %s", why)
				}
				feed(sc.shell(id, untilLoop, "pending", 1))
			}
			if why, kind := d.calls.pollTripped(); kind != pollShellLoop || !strings.Contains(why, "until gh pr checks") {
				t.Errorf("tripped = %q (%v), want the shell loop named", why, kind)
			}
			if _, text, _, _ := out.chunk(); strings.Count(text, untilLoop) != 2*pollShellLoopLimit-1 {
				t.Errorf("the log doesn't name each command once:\n%s", text)
			}
		})
	}
}

// The same failing command again and again is a spin loop on every CLI; one
// whose output changes isn't.
func TestEveryDriverFeedsTheSpinBreaker(t *testing.T) {
	for cli, sc := range streamCalls(t) {
		for _, same := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s same=%v", cli, same), func(t *testing.T) {
				d, out := sc.driver(t), newLogSink()
				for id := range spinLoopLimit {
					output := "boom"
					if !same {
						output = fmt.Sprint("boom ", id)
					}
					for _, l := range sc.shell(id, "make check", output, 2) {
						d.line([]byte(l), out)
					}
				}
				if got := d.calls.spun(); (got != "") != same {
					t.Errorf("spun = %q", got)
				}
			})
		}
	}
}

// A call whose input comes only with its end is still judged, and a call
// reported again after it ended isn't counted twice.
func TestCallFeedJudgesLateInputOnce(t *testing.T) {
	c := &callClock{}
	f := callFeed{clock: c}
	in := map[string]any{"command": untilLoop}
	if f.see("1", "Bash", nil, false) || f.see("1", "Bash", map[string]any{"cwd": "/w"}, false) {
		t.Error("judged a shell call before its command was known")
	}
	if c.openCount() != 1 || c.TotalPollCalls() != 0 {
		t.Errorf("open = %d, polls = %d, want the call open and not judged", c.openCount(), c.TotalPollCalls())
	}
	if !f.see("1", "Bash", in, true) {
		t.Error("a finished call wasn't judged")
	}
	c.end("1")
	if f.see("1", "Bash", in, true) || c.Total() != 1 || c.TotalPollCalls() != 1 || c.openCount() != 0 {
		t.Errorf("total = %d, polls = %d, open = %d, want 1, 1, 0", c.Total(), c.TotalPollCalls(), c.openCount())
	}
}

// The waits Cursor and Antigravity have tools of their own for.
func TestToolPollKindKnowsCursorAndAntigravityWaits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input map[string]any
		want  pollKind
	}{
		{"await", map[string]any{"taskId": "1"}, pollWaitTool},
		{"command_status", nil, pollWaitTool},
		{"manage_task", map[string]any{"Action": "status"}, pollWaitTool},
		{"manage_task", map[string]any{"Action": "kill"}, pollNone},
	} {
		if got := toolPollKind(tc.name, tc.input); got != tc.want {
			t.Errorf("%s %v = %v, want %v", tc.name, tc.input, got, tc.want)
		}
	}
}

// A Cursor job that only polls is stopped, not left to its time limit.
func TestPollLoopStopsACursorJob(t *testing.T) {
	old := clockEvery
	clockEvery = 20 * time.Millisecond
	t.Cleanup(func() { clockEvery = old })
	var script strings.Builder
	script.WriteString("#!/bin/sh\n")
	for id := range pollShellLoopLimit {
		for _, l := range streamCalls(t)["cursor"].shell(id, untilLoop, "pending", 1) {
			fmt.Fprintf(&script, "cat <<'EOF'\n%s\nEOF\n", l)
		}
	}
	script.WriteString("sleep 60\n")
	fakeCLI(t, "cursor-agent", script.String())
	remote := newGitRepo(t)
	p := newTestProc(t)
	start := time.Now()
	o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{CLI: "cursor", Prompt: "x", Repo: remote, Permission: "edit_run"})
	res, _ := o.Result.(map[string]any)
	if o.State != "failed" || res["stop_reason"] != stopReasonPollLoop || res["poll_loop_kind"] != "shell_loop" {
		t.Fatalf("outcome = %+v", o)
	}
	if time.Since(start) > 45*time.Second {
		t.Error("the job ran to its time limit")
	}
}
