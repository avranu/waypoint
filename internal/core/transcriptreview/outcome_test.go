package transcriptreview

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func analyze(t *testing.T, jsonl string, opts ParseOptions) TDDAnalysis {
	t.Helper()
	ev, err := ParseEvents(strings.NewReader(jsonl), opts)
	if err != nil {
		t.Fatalf("ParseEvents: %v", err)
	}
	return AnalyzeTDD(ev)
}

const (
	editTest = `{"file_path":"internal/core/auth_test.go"}`
	editCode = `{"file_path":"internal/core/auth.go"}`
)

// Audit 3949.2: a test run's reply is a test outcome only when the harness
// recorded how the command ended. A background start, a still-running Codex
// process, a call a hook or the user refused, one that timed out or was
// cancelled: none of these shows a test passing or failing.
func TestTestRunOutcomeNeedsTheHarnessToSayHowItEnded(t *testing.T) {
	red := claudeCall("e1", 0, "Edit", editTest, false, "ok") +
		claudeCall("t1", 1, "Bash", bashInput("go test ./internal/core"), true, "Exit code 1\n--- FAIL: TestAuth") +
		claudeCall("e2", 2, "Edit", editCode, false, "ok")
	green := claudeCall("t3", 4, "Bash", bashInput("go test ./internal/core"), false, "ok\tinternal/core\t0.1s")

	t.Run("claude background start is not a pass", func(t *testing.T) {
		res := analyze(t, red+claudeCall("t2", 3, "Bash", `{"command":"go test ./internal/core","run_in_background":true}`, false, "Command running in background with ID: b1"), ParseOptions{})
		if res.Status == StatusVerifiedTDD || res.PassedTestRuns != 0 || res.UnsettledTestRuns != 1 {
			t.Fatalf("a background start shows no outcome; got %+v", res)
		}
	})
	t.Run("claude stringified background flag", func(t *testing.T) {
		res := analyze(t, red+claudeCall("t2", 3, "Bash", `{"command":"go test ./internal/core","run_in_background":"true"}`, false, "Command running in background with ID: b1"), ParseOptions{})
		if res.Status == StatusVerifiedTDD || res.PassedTestRuns != 0 {
			t.Fatalf("a background start shows no outcome; got %+v", res)
		}
	})
	for name, refusal := range map[string]string{
		"hook denial":    "PreToolUse:Bash hook error: [wp] Blocked: run tests through wp testsum",
		"user refusal":   "The user doesn't want to proceed with this tool use. The tool use was rejected.",
		"permission":     "Permission to use Bash has been denied.",
		"timed out":      "Command timed out after 2m 0.0s",
		"user interrupt": "[Request interrupted by user for tool use]",
		// A refusal's own words can name an exit code or a failure count;
		// with no "Exit code N" first, the command never ran to an exit.
		"hook naming an exit code": "PreToolUse:Bash hook error: blocked, exit code 2",
		"refusal naming failures":  "Permission denied; the earlier run had 1 failed",
	} {
		t.Run("claude "+name+" is not a red phase", func(t *testing.T) {
			res := analyze(t, claudeCall("e1", 0, "Edit", editTest, false, "ok")+
				claudeCall("t1", 1, "Bash", bashInput("go test ./internal/core"), true, refusal)+
				claudeCall("e2", 2, "Edit", editCode, false, "ok")+green, ParseOptions{})
			if res.Status == StatusVerifiedTDD || res.FailedTestRuns != 0 || res.UnsettledTestRuns != 1 {
				t.Fatalf("a call that shows no test ran is no red phase; got %+v", res)
			}
		})
	}
	t.Run("claude exit code with a failure count is red", func(t *testing.T) {
		res := analyze(t, claudeCall("e1", 0, "Edit", editTest, false, "ok")+
			claudeCall("t1", 1, "Bash", bashInput("pytest"), true, "Exit code 1\n==== 1 failed, 3 passed in 0.2s ====")+
			claudeCall("e2", 2, "Edit", editCode, false, "ok")+green, ParseOptions{})
		if res.Status != StatusVerifiedTDD {
			t.Fatalf("a log's failure count shows the tests ran and failed; got %+v", res)
		}
	})

	codex := func(id, cmd, out string) string {
		return `{"timestamp":"2026-12-09T08:00:01Z","type":"response_item","payload":{"type":"function_call","call_id":"` + id + `","name":"shell","arguments":"{\"command\":\"` + cmd + `\"}"}}` + "\n" +
			`{"timestamp":"2026-12-09T08:00:02Z","type":"response_item","payload":{"type":"function_call_output","call_id":"` + id + `","output":` + jsonString(out) + `}}` + "\n"
	}
	codexEdit := func(id, file string) string {
		return `{"timestamp":"2026-12-09T08:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"` + id + `","name":"apply_patch","input":` + jsonString("*** Begin Patch\n*** Update File: "+file+"\n*** End Patch") + `}}` + "\n"
	}
	codexRed := codexEdit("p1", "internal/core/auth_test.go") +
		codex("c1", "go test ./internal/core", "Chunk ID: a1\nWall time: 0.2 seconds\nProcess exited with code 1\nOriginal token count: 4\nOutput:\n--- FAIL: TestAuth\n") +
		codexEdit("p2", "internal/core/auth.go")
	t.Run("codex still-running process is not a pass", func(t *testing.T) {
		res := analyze(t, codexRed+codex("c2", "go test ./internal/core", "Chunk ID: a2\nWall time: 10.0 seconds\nProcess running with session ID 3\nOriginal token count: 0\nOutput:\n"), ParseOptions{})
		if res.Status == StatusVerifiedTDD || res.PassedTestRuns != 0 || res.UnsettledTestRuns != 1 || res.FailedTestRuns != 1 {
			t.Fatalf("a process still running shows no outcome; got %+v", res)
		}
	})
	t.Run("codex exit code in the header block decides", func(t *testing.T) {
		res := analyze(t, codexRed+codex("c2", "go test ./internal/core", "Chunk ID: a2\nWall time: 1.0 seconds\nProcess exited with code 0\nOriginal token count: 3\nOutput:\nok\tinternal/core\n"), ParseOptions{})
		if res.Status != StatusVerifiedTDD {
			t.Fatalf("exit codes in Codex's header block decide the outcome; got %+v", res)
		}
	})

	agyOut := func(status, output, exit string) string {
		ex := ""
		if exit != "" {
			ex = `,"exit_code":` + exit
		}
		return strings.Join([]string{
			`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T08:00:00Z","tool_calls":[{"name":"write_to_file","args":{"TargetFile":"internal/core/auth_test.go"}}]}`,
			`{"step_index":2,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T08:00:01Z","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./internal/core"}}]}`,
			`{"step_index":3,"type":"COMMAND_STATUS","created_at":"2026-12-09T08:00:02Z","status":"` + status + `","output":` + jsonString(output) + ex + `}`,
			`{"step_index":4,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T08:00:03Z","tool_calls":[{"name":"replace_file_content","args":{"TargetFile":"internal/core/auth.go"}}]}`,
			`{"step_index":5,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T08:00:04Z","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./internal/core"}}]}`,
			`{"step_index":6,"type":"COMMAND_STATUS","created_at":"2026-12-09T08:00:05Z","status":"DONE","output":"ok","exit_code":0}`,
		}, "\n")
	}
	agy := func(status, exit string) string { return agyOut(status, "building...", exit) }
	t.Run("antigravity cancelled run is not red", func(t *testing.T) {
		res := analyze(t, agy("CANCELLED", ""), ParseOptions{SourceHint: "antigravity"})
		if res.Status == StatusVerifiedTDD || res.FailedTestRuns != 0 || res.UnsettledTestRuns != 1 {
			t.Fatalf("a cancelled run shows no outcome; got %+v", res)
		}
	})
	for _, exit := range []string{"", "130", "-1", "0"} {
		t.Run("antigravity cancelled run with exit code "+exit+" is not red", func(t *testing.T) {
			res := analyze(t, agy("CANCELLED", exit), ParseOptions{SourceHint: "antigravity"})
			if res.Status == StatusVerifiedTDD || res.FailedTestRuns != 0 || res.PassedTestRuns != 1 || res.UnsettledTestRuns != 1 {
				t.Fatalf("a cancelled run was killed, not run to its end; got %+v", res)
			}
		})
	}
	t.Run("antigravity DONE with no exit code reads the log's failure count", func(t *testing.T) {
		if res := analyze(t, agyOut("DONE", "==== 2 failed, 3 passed ====", ""), ParseOptions{SourceHint: "antigravity"}); res.Status != StatusVerifiedTDD {
			t.Fatalf("DONE says the command ended, not that it passed; got %+v", res)
		}
	})
	t.Run("antigravity error with an exit code is red", func(t *testing.T) {
		if res := analyze(t, agy("ERROR", "1"), ParseOptions{SourceHint: "antigravity"}); res.Status != StatusVerifiedTDD {
			t.Fatalf("a recorded non-zero exit is a red run; got %+v", res)
		}
	})

	oc := func(state string) string {
		return strings.Join([]string{
			`{"type":"opencode_part","time_created":1765267200000,"data":{"type":"tool","tool":"edit","state":{"status":"completed","input":{"filePath":"internal/core/auth_test.go"}}}}`,
			`{"type":"opencode_part","time_created":1765267201000,"data":{"type":"tool","tool":"bash","state":` + state + `}}`,
			`{"type":"opencode_part","time_created":1765267202000,"data":{"type":"tool","tool":"edit","state":{"status":"completed","input":{"filePath":"internal/core/auth.go"}}}}`,
			`{"type":"opencode_part","time_created":1765267203000,"data":{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"go test ./internal/core"},"output":"ok","metadata":{"exit":0}}}}`,
		}, "\n")
	}
	t.Run("opencode tool error with no outcome is not red", func(t *testing.T) {
		res := analyze(t, oc(`{"status":"error","input":{"command":"go test ./internal/core"},"error":"The user rejected permission to use this specific tool call."}`), ParseOptions{})
		if res.Status == StatusVerifiedTDD || res.FailedTestRuns != 0 || res.UnsettledTestRuns != 1 {
			t.Fatalf("a refused OpenCode call shows no outcome; got %+v", res)
		}
	})
	t.Run("opencode completed with no exit code reads the log's failure count", func(t *testing.T) {
		res := analyze(t, oc(`{"status":"completed","input":{"command":"pytest"},"output":"==== 2 failed, 3 passed ===="}`), ParseOptions{})
		if res.Status != StatusVerifiedTDD {
			t.Fatalf("completed says the command ended, not that it passed; got %+v", res)
		}
	})
	t.Run("opencode metadata exit code is red", func(t *testing.T) {
		res := analyze(t, oc(`{"status":"completed","input":{"command":"go test ./internal/core"},"output":"building\n","metadata":{"exit":1}}`), ParseOptions{})
		if res.Status != StatusVerifiedTDD {
			t.Fatalf("OpenCode's recorded exit code decides the outcome; got %+v", res)
		}
	})
	t.Run("opencode write in a failing test command stands", func(t *testing.T) {
		res := analyze(t, strings.Join([]string{
			`{"type":"opencode_part","time_created":1765267201000,"data":{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"cat > internal/core/auth_test.go <<'EOF'\npackage core\nEOF\ngo test ./internal/core"},"output":"--- FAIL: TestAuth\n"}}}`,
			`{"type":"opencode_part","time_created":1765267202000,"data":{"type":"tool","tool":"edit","state":{"status":"completed","input":{"filePath":"internal/core/auth.go"}}}}`,
			`{"type":"opencode_part","time_created":1765267203000,"data":{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"go test ./internal/core"},"output":"ok"}}}`,
		}, "\n"), ParseOptions{})
		if res.Status != StatusVerifiedTDD || res.TestEdits != 1 {
			t.Fatalf("a test written in a test command that fails was written, as on Claude; got %+v", res)
		}
	})
}

// Audit 3949.1: a run with no result only keeps TDD from being judged when
// it could be the missing red or green phase.
func TestUnsettledRunOnlyMattersWhenItCouldCompleteTheCycle(t *testing.T) {
	cases := []struct {
		name  string
		jsonl string
		want  string
	}{
		{
			// `wp ship` flushes the transcript while its own Bash call runs.
			name: "in-flight test-and-ship after a code edit, no test edit",
			jsonl: claudeCall("e1", 0, "Edit", editCode, false, "ok") +
				claudeUse("s1", 1, "Bash", bashInput("wp testsum -- go test ./... && wp ship")),
			want: StatusNoRedPhase,
		},
		{
			name: "orphaned run before any test edit",
			jsonl: claudeCall("e1", 0, "Edit", editCode, false, "ok") +
				claudeUse("t1", 1, "Bash", bashInput("go test ./internal/core")) +
				claudeCall("e2", 2, "Edit", editCode, false, "ok") +
				claudeCall("t2", 3, "Bash", bashInput("go test ./internal/core"), false, "ok"),
			want: StatusNoRedPhase,
		},
		{
			name: "code edited after every run, unknown or not",
			jsonl: claudeCall("e1", 0, "Edit", editTest, false, "ok") +
				claudeUse("t1", 1, "Bash", bashInput("go test ./internal/core")) +
				claudeCall("e2", 2, "Edit", editCode, false, "ok"),
			want: StatusNoRedPhase,
		},
		{
			name: "unknown run could be the red phase",
			jsonl: claudeCall("e1", 0, "Edit", editTest, false, "ok") +
				claudeUse("t1", 1, "Bash", bashInput("go test ./internal/core")) +
				claudeCall("e2", 2, "Edit", editCode, false, "ok") +
				claudeCall("t2", 3, "Bash", bashInput("go test ./internal/core"), false, "ok"),
			want: StatusUnavailable,
		},
		{
			name: "trailing in-flight ship after a proven cycle",
			jsonl: claudeCall("e1", 0, "Edit", editTest, false, "ok") +
				claudeCall("t1", 1, "Bash", bashInput("go test ./internal/core"), true, "Exit code 1\n--- FAIL: TestAuth") +
				claudeCall("e2", 2, "Edit", editCode, false, "ok") +
				claudeCall("t2", 3, "Bash", bashInput("go test ./internal/core"), false, "ok") +
				claudeUse("s1", 4, "Bash", bashInput("go test ./... && wp ship")),
			want: StatusVerifiedTDD,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := analyze(t, tc.jsonl, ParseOptions{})
			if res.Status != tc.want {
				t.Fatalf("status = %q, want %q; %+v", res.Status, tc.want, res)
			}
			if tc.want == StatusNoRedPhase && DeterministicTDDFinding(res) == nil {
				t.Fatalf("no TDD finding for a session that never could have had a red phase: %+v", res)
			}
		})
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// claudeCallWith is claudeCall with the record's toolUseResult, where Claude
// Code says a call timed out, was interrupted or went to the background.
func claudeCallWith(id string, sec int, tool, inputJSON string, isErr bool, result, toolUseResult string) string {
	call := claudeCall(id, sec, tool, inputJSON, isErr, result)
	use, res, _ := strings.Cut(call, "\n")
	return use + "\n" + strings.Replace(res, `{"type":"user",`, `{"type":"user","toolUseResult":`+toolUseResult+`,`, 1)
}

// Audit 3987.1, 3987.2: a run its harness never saw end is unknown whatever
// its text says, a test-runner failure line included, and Claude Code says a
// call didn't end in its toolUseResult as well as in is_error.
func TestTestRunWithNoRecordedEndIsUnknownWhateverItsText(t *testing.T) {
	const failText = "--- FAIL: TestAuth\nFAIL\tinternal/core\t0.1s"
	green := claudeCall("t3", 4, "Bash", bashInput("go test ./internal/core"), false, "ok\tinternal/core\t0.1s")
	claudeAround := func(run string) string {
		return claudeCall("e1", 0, "Edit", editTest, false, "ok") + run + claudeCall("e2", 2, "Edit", editCode, false, "ok") + green
	}
	unknown := func(t *testing.T, res TDDAnalysis) {
		t.Helper()
		if res.Status == StatusVerifiedTDD || res.FailedTestRuns != 0 || res.UnsettledTestRuns != 1 {
			t.Fatalf("a run with no recorded end is neither red nor green; got %+v", res)
		}
	}
	for name, text := range map[string]string{
		"hook denial": "PreToolUse:Bash hook error: blocked\n" + failText,
		"timed out":   "Command timed out after 2m 0.0s\n" + failText,
		"interrupt":   failText + "\n[Request interrupted by user for tool use]",
	} {
		t.Run("claude "+name+" with a failure line", func(t *testing.T) {
			unknown(t, analyze(t, claudeAround(claudeCall("t1", 1, "Bash", bashInput("go test ./internal/core"), true, text)), ParseOptions{}))
		})
	}
	t.Run("claude background start with a failure line", func(t *testing.T) {
		unknown(t, analyze(t, claudeAround(claudeCall("t1", 1, "Bash", `{"command":"go test ./internal/core","run_in_background":true}`, false, failText)), ParseOptions{}))
	})
	for name, tur := range map[string]string{
		"timed out":   `{"stdout":"ok","timedOutAfterMs":1000}`,
		"interrupted": `{"stdout":"ok","interrupted":true}`,
		"background":  `{"stdout":"","backgroundTaskId":"bg1"}`,
	} {
		t.Run("claude "+name+" by toolUseResult is not green", func(t *testing.T) {
			red := claudeCall("e1", 0, "Edit", editTest, false, "ok") +
				claudeCall("t1", 1, "Bash", bashInput("go test ./internal/core"), true, "Exit code 1\n"+failText) +
				claudeCall("e2", 2, "Edit", editCode, false, "ok")
			res := analyze(t, red+claudeCallWith("t2", 3, "Bash", bashInput("go test ./internal/core"), false, "ok\tinternal/core\t0.1s", tur), ParseOptions{})
			if res.Status == StatusVerifiedTDD || res.PassedTestRuns != 0 || res.UnsettledTestRuns != 1 {
				t.Fatalf("Claude Code recorded the run as not ended; got %+v", res)
			}
		})
	}
	t.Run("claude finished run's toolUseResult changes nothing", func(t *testing.T) {
		red := claudeCall("e1", 0, "Edit", editTest, false, "ok") +
			claudeCall("t1", 1, "Bash", bashInput("go test ./internal/core"), true, "Exit code 1\n"+failText) +
			claudeCall("e2", 2, "Edit", editCode, false, "ok")
		res := analyze(t, red+claudeCallWith("t2", 3, "Bash", bashInput("go test ./internal/core"), false, "ok", `{"stdout":"ok","interrupted":false}`), ParseOptions{})
		if res.Status != StatusVerifiedTDD {
			t.Fatalf("an ended run with interrupted=false is a pass; got %+v", res)
		}
	})

	codex := `{"timestamp":"2026-12-09T08:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"p1","name":"apply_patch","input":` + jsonString("*** Begin Patch\n*** Update File: internal/core/auth_test.go\n*** End Patch") + `}}` + "\n" +
		`{"timestamp":"2026-12-09T08:00:01Z","type":"response_item","payload":{"type":"function_call","call_id":"c1","name":"shell","arguments":"{\"command\":\"go test ./internal/core\"}"}}` + "\n" +
		`{"timestamp":"2026-12-09T08:00:02Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":` + jsonString("Chunk ID: a1\nWall time: 10.0 seconds\nProcess running with session ID 3\nOriginal token count: 9\nOutput:\n"+failText+"\n") + `}}` + "\n"
	t.Run("codex still running with a failure line", func(t *testing.T) {
		res := analyze(t, codex, ParseOptions{})
		if res.FailedTestRuns != 0 || res.UnsettledTestRuns != 1 {
			t.Fatalf("a process still running shows no outcome; got %+v", res)
		}
	})

	t.Run("antigravity cancelled with a failure line", func(t *testing.T) {
		jsonl := strings.Join([]string{
			`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T08:00:00Z","tool_calls":[{"name":"write_to_file","args":{"TargetFile":"internal/core/auth_test.go"}}]}`,
			`{"step_index":2,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T08:00:01Z","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./internal/core"}}]}`,
			`{"step_index":3,"type":"COMMAND_STATUS","created_at":"2026-12-09T08:00:02Z","status":"CANCELLED","output":` + jsonString(failText) + `}`,
		}, "\n")
		res := analyze(t, jsonl, ParseOptions{SourceHint: "antigravity"})
		if res.FailedTestRuns != 0 || res.UnsettledTestRuns != 1 {
			t.Fatalf("a cancelled run was killed, not run to its end; got %+v", res)
		}
	})

	t.Run("opencode tool error with a failure line", func(t *testing.T) {
		jsonl := strings.Join([]string{
			`{"type":"opencode_part","time_created":1765267200000,"data":{"type":"tool","tool":"edit","state":{"status":"completed","input":{"filePath":"internal/core/auth_test.go"}}}}`,
			`{"type":"opencode_part","time_created":1765267201000,"data":{"type":"tool","tool":"bash","state":{"status":"error","input":{"command":"go test ./internal/core"},"error":` + jsonString("aborted\n"+failText) + `}}}`,
		}, "\n")
		res := analyze(t, jsonl, ParseOptions{})
		if res.FailedTestRuns != 0 || res.UnsettledTestRuns != 1 {
			t.Fatalf("an OpenCode call that errored shows no outcome; got %+v", res)
		}
	})
}

// Audit 3780.7, 3987.4, 4018.1, 4036.1, 4051.2: the deterministic check
// reads how a run ended, never why it failed. Each failed run after a test
// edit is red, a syntax error or a load failure included, and the timeline
// names the line it failed on, and the digest gives the run's own output
// (audit 4078.3), so the cross-family reviewer, whose prompt asks it to, can
// judge whether that red phase was real. Guessing "no test
// ran" from each runner's prose flipped between a false red and a false
// "no red" through five rounds.
func TestFailedRunIsRedAndTheTimelineSaysWhy(t *testing.T) {
	for name, c := range map[string]struct{ failure, why string }{
		"go test file syntax error":   {"internal/core/auth_test.go:12:3: syntax error: unexpected }", "syntax error"},
		"go test text output":         {"# internal/core\ninternal/core/auth_test.go:12:3: syntax error: unexpected }\nFAIL\tinternal/core [build failed]\nFAIL", "syntax error"},
		"python collection error":     {"_____________ ERROR collecting tests/test_auth.py _____________\nE   SyntaxError: invalid syntax\n!!!!!!!!!! Interrupted: 1 error during collection !!!!!!!!!!", "SyntaxError"},
		"wp testsum unittest no load": {"FAIL: 1 failed, 0 passed, 0 skipped in 0.0s\n--- test_auth (didn't load)\n  at app/auth.py:3\n  SyntaxError: invalid syntax", "SyntaxError"},
		"jest suite failed to run":    {" FAIL  src/auth.test.js\n  \u25cf Test suite failed to run\n\n    SyntaxError: /repo/src/auth.js: Unexpected token (3:4)", "SyntaxError"},
		"go test on a sqlite error":   {"--- FAIL: TestRejectsBadQuery (0.00s)\n    q_test.go:12: near \"FROM\": syntax error\nFAIL\nFAIL\tinternal/core\t0.01s", "--- FAIL: TestRejectsBadQuery"},
		"wp testsum failing test":     {"FAIL: 1 failed, 0 passed, 0 skipped in 0.1s (1 packages)\n--- internal/core.TestRejectsBadQuery\n  at q_test.go:12\n  q_test.go:12: near \"FROM\": syntax error", "--- internal/core.TestRejectsBadQuery"},
		"an unread runner's failure":  {"Failures:\n  1) Parser rejects bad input\n     Failure/Error: expect(parse(\"x(\")).to raise_error(SyntaxError)\n1 example, 1 failure", "SyntaxError"},
		"a missing symbol":            {"# internal/core\ninternal/core/auth_test.go:9:2: undefined: CheckAuth\nFAIL\tinternal/core [build failed]", "FAIL\tinternal/core [build failed]"},
	} {
		t.Run(name, func(t *testing.T) {
			res := analyze(t, claudeCall("e1", 0, "Edit", editTest, false, "ok")+
				claudeCall("t1", 1, "Bash", bashInput("go test ./internal/core"), true, "Exit code 1\n"+c.failure)+
				claudeCall("e2", 2, "Edit", editCode, false, "ok")+
				claudeCall("t2", 3, "Bash", bashInput("go test ./internal/core"), false, "ok"), ParseOptions{})
			if res.Status != StatusVerifiedTDD || res.FailedTestRuns != 1 {
				t.Fatalf("a failed run after a test edit is red; got %+v", res)
			}
			if !slices.ContainsFunc(res.Timeline, func(l string) bool { return strings.Contains(l, "-> FAIL (") && strings.Contains(l, c.why) }) {
				t.Fatalf("the timeline must name why the run failed (%q) for the reviewer to judge; got %q", c.why, res.Timeline)
			}
			if len(res.RedRuns) != 1 || res.RedRuns[0].Output == "" {
				t.Fatalf("the red run is listed with its output; got %+v", res.RedRuns)
			}
			last := c.failure[strings.LastIndex(c.failure, "\n")+1:]
			for _, d := range []string{BuildDigest([]Event{{Seq: 1, Kind: KindEdit}}, res, 0).Text, BuildDigest([]Event{{Seq: 1, Kind: KindEdit}}, res, 0).AuditText} {
				if !strings.Contains(d, "Red-phase runs") || !strings.Contains(d, sanitizeText(strings.TrimSpace(last))) {
					t.Fatalf("the digest gives the red run's output, its last line %q included; got\n%s", last, d)
				}
			}
		})
	}
	t.Run("the reviewer is asked to tell a missing-symbol red from a test that never loaded", func(t *testing.T) {
		low := strings.ToLower(ReviewSystemPrompt)
		if !strings.Contains(ReviewSystemPrompt, "Red-phase runs") {
			t.Fatalf("the cross-family prompt must reference the Red-phase runs section")
		}
		if !strings.Contains(low, "compile") || !strings.Contains(low, "red phase") {
			t.Fatalf("the cross-family prompt must classify missing-symbol compile failures as a red phase")
		}
		if !strings.Contains(low, "syntax error") {
			t.Fatalf("the cross-family prompt must distinguish test syntax errors from real red phases")
		}
	})
}

// PR #756 c9567: a shell call that writes files and runs the tests waits for
// its result as one call, the way every other call does, and every harness
// settles it the same way: the write stands (a failure is the tests'), and
// the run takes the outcome the result shows.
func TestWriteAndTestInOneCallSettleTogether(t *testing.T) {
	const cmd = "cat > internal/core/auth_test.go <<'EOF'\npackage core\nEOF\ngo test ./internal/core"
	fix := claudeCall("e2", 2, "Edit", editCode, false, "ok") +
		claudeCall("t2", 3, "Bash", bashInput("go test ./internal/core"), false, "ok")
	for name, c := range map[string]struct {
		isErr          bool
		result         string
		want           string
		failed, unsure int
	}{
		"ran and failed": {true, "Exit code 1\n--- FAIL: TestAuth (0.00s)\nFAIL", StatusVerifiedTDD, 1, 0},
		"refused":        {true, "PreToolUse:Bash hook error: blocked", StatusUnavailable, 0, 1},
	} {
		t.Run("claude "+name, func(t *testing.T) {
			ev, err := ParseEvents(strings.NewReader(claudeCall("t1", 1, "Bash", bashInput(cmd), c.isErr, c.result)+fix), ParseOptions{})
			if err != nil {
				t.Fatal(err)
			}
			res := AnalyzeTDD(ev)
			if res.Status != c.want || res.TestEdits != 1 || res.FailedTestRuns != c.failed || res.UnsettledTestRuns != c.unsure {
				t.Fatalf("got %+v", res)
			}
		})
	}
	t.Run("opencode ran and failed", func(t *testing.T) {
		jsonl := strings.Join([]string{
			`{"type":"opencode_part","time_created":1765267201000,"data":{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":` + jsonString(cmd) + `},"output":"--- FAIL: TestAuth (0.00s)\nFAIL","metadata":{"exit":1}}}}`,
			`{"type":"opencode_part","time_created":1765267202000,"data":{"type":"tool","tool":"edit","state":{"status":"completed","input":{"filePath":"internal/core/auth.go"}}}}`,
			`{"type":"opencode_part","time_created":1765267203000,"data":{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"go test ./internal/core"},"output":"ok","metadata":{"exit":0}}}}`,
		}, "\n")
		if res := analyze(t, jsonl, ParseOptions{}); res.Status != StatusVerifiedTDD || res.TestEdits != 1 {
			t.Fatalf("got %+v", res)
		}
	})
}

// Audit 4051.1, PR #756 c9576: an Antigravity shell command that writes
// files and runs no test waits for its COMMAND_STATUS like any other shell
// command: a failed write is no edit, and its status never settles an
// earlier command.
func TestAntigravityShellWriteWaitsForItsOwnStatus(t *testing.T) {
	step := func(i int, rest string) string {
		return `{"step_index":` + strconv.Itoa(i) + `,"created_at":"2026-12-09T08:00:` + fmt.Sprintf("%02d", i) + `Z",` + rest + `}`
	}
	run := func(i int, cmd string) string {
		return step(i, `"type":"PLANNER_RESPONSE","tool_calls":[{"name":"run_command","args":{"CommandLine":`+jsonString(cmd)+`}}]`)
	}
	status := func(i int, st string, exit int) string {
		return step(i, `"type":"COMMAND_STATUS","status":"`+st+`","output":"","exit_code":`+strconv.Itoa(exit))
	}
	edit := func(i int, file string) string {
		return step(i, `"type":"PLANNER_RESPONSE","tool_calls":[{"name":"write_to_file","args":{"TargetFile":"`+file+`"}}]`)
	}
	t.Run("a write's status does not settle an earlier test run", func(t *testing.T) {
		jsonl := strings.Join([]string{
			edit(1, "internal/core/auth_test.go"),
			run(2, "go test ./internal/core"),
			run(3, "sed -i s/a/b/ internal/core/auth.go"),
			status(4, "DONE", 0),
		}, "\n")
		res := analyze(t, jsonl, ParseOptions{SourceHint: "antigravity"})
		if res.PassedTestRuns != 0 || res.UnsettledTestRuns != 1 || res.CodeEdits != 1 {
			t.Fatalf("the test run has no status of its own and the write took its own; got %+v", res)
		}
	})
	t.Run("a failed write is no fix", func(t *testing.T) {
		jsonl := strings.Join([]string{
			edit(1, "internal/core/auth_test.go"),
			run(2, "go test ./internal/core"),
			status(3, "DONE", 1),
			run(4, "sed -i s/a/b/ internal/core/auth.go"),
			status(5, "ERROR", 1),
			run(6, "go test ./internal/core"),
			status(7, "DONE", 0),
		}, "\n")
		res := analyze(t, jsonl, ParseOptions{SourceHint: "antigravity"})
		if res.Status == StatusVerifiedTDD || res.CodeEdits != 0 {
			t.Fatalf("a write that failed made no code fix; got %+v", res)
		}
	})
	t.Run("a write that succeeded is the fix", func(t *testing.T) {
		jsonl := strings.Join([]string{
			edit(1, "internal/core/auth_test.go"),
			run(2, "go test ./internal/core"),
			status(3, "DONE", 1),
			run(4, "sed -i s/a/b/ internal/core/auth.go"),
			status(5, "DONE", 0),
			run(6, "go test ./internal/core"),
			status(7, "DONE", 0),
		}, "\n")
		if res := analyze(t, jsonl, ParseOptions{SourceHint: "antigravity"}); res.Status != StatusVerifiedTDD {
			t.Fatalf("got %+v", res)
		}
	})
}
