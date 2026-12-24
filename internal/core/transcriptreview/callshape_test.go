package transcriptreview

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func codexLine(sec int, payload string) string {
	return fmt.Sprintf(`{"timestamp":"2026-12-09T08:00:%02dZ","type":"response_item","payload":%s}`, sec, payload) + "\n"
}

func codexFnCall(sec int, id, name, args string) string {
	return codexLine(sec, `{"type":"function_call","call_id":"`+id+`","name":"`+name+`","arguments":`+jsonString(args)+`}`)
}

func codexFnOut(sec int, id, out string) string {
	return codexLine(sec, `{"type":"function_call_output","call_id":"`+id+`","output":`+jsonString(out)+`}`)
}

const (
	codexExit1 = "Chunk ID: a\nWall time: 0.2 seconds\nProcess exited with code 1\nOriginal token count: 4\nOutput:\n--- FAIL: TestAuth\n"
	codexExit0 = "Chunk ID: b\nWall time: 0.2 seconds\nProcess exited with code 0\nOriginal token count: 4\nOutput:\nok\tinternal/core\n"
)

// Audit 4078.1, PR #756 c9629: a tool call is read through the shared
// per-harness normalizer, so every shape a harness writes it in counts,
// Codex's argv commands and apply_patch run as a command included.
func TestCodexArgvCallsAreRead(t *testing.T) {
	patch := func(file string) string {
		return "*** Begin Patch\n*** Update File: " + file + "\n@@\n-a\n+b\n*** End Patch"
	}
	argv := func(words ...string) string {
		b := strings.Builder{}
		b.WriteString(`{"command":[`)
		for i, w := range words {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(jsonString(w))
		}
		b.WriteString(`]}`)
		return b.String()
	}
	jsonl := codexFnCall(0, "p1", "shell", argv("apply_patch", patch("internal/core/auth_test.go"))) + codexFnOut(1, "p1", "Success.") +
		codexFnCall(2, "c1", "shell", argv("bash", "-lc", "go test ./internal/core")) + codexFnOut(3, "c1", codexExit1) +
		codexFnCall(4, "p2", "shell", argv("apply_patch", patch("internal/core/auth.go"))) + codexFnOut(5, "p2", "Success.") +
		codexFnCall(6, "c2", "shell", argv("go", "test", "./internal/core")) + codexFnOut(7, "c2", codexExit0)
	res := analyze(t, jsonl, ParseOptions{})
	if res.Status != StatusVerifiedTDD || res.TestRuns != 2 || res.TestEdits != 1 || res.CodeEdits != 1 {
		t.Fatalf("argv commands and argv patches must be read; got %+v", res)
	}
}

// Audit 4078.5, PR #756 c9631: a Codex exec command still running when its
// call yields ends in a later write_stdin call's output, which settles it.
func TestCodexRunningSessionSettlesFromWriteStdin(t *testing.T) {
	running := "Chunk ID: r\nWall time: 10.0 seconds\nProcess running with session ID 7\nOriginal token count: 0\nOutput:\n"
	edit := func(sec int, id, file string) string {
		return codexLine(sec, `{"type":"custom_tool_call","call_id":"`+id+`","name":"apply_patch","input":`+jsonString("*** Begin Patch\n*** Update File: "+file+"\n*** End Patch")+`}`)
	}
	for name, c := range map[string]struct {
		polls []string // outputs of successive write_stdin polls
		want  string
	}{
		"red ends in the first poll":  {[]string{codexExit1}, StatusVerifiedTDD},
		"red ends in the second poll": {[]string{strings.Replace(running, "Wall time: 10.0", "Wall time: 20.0", 1), codexExit1}, StatusVerifiedTDD},
		"never ends":                  {[]string{running}, StatusUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			jsonl := edit(0, "p1", "internal/core/auth_test.go") +
				codexFnCall(1, "c1", "exec_command", `{"cmd":"go test ./internal/core","yield_time_ms":10000}`) + codexFnOut(2, "c1", running)
			for i, out := range c.polls {
				id := fmt.Sprintf("w%d", i)
				jsonl += codexFnCall(3+2*i, id, "write_stdin", `{"session_id":7,"chars":"","yield_time_ms":30000}`) + codexFnOut(4+2*i, id, out)
			}
			jsonl += edit(20, "p2", "internal/core/auth.go") +
				codexFnCall(21, "c2", "exec_command", `{"cmd":"go test ./internal/core"}`) + codexFnOut(22, "c2", codexExit0)
			res := analyze(t, jsonl, ParseOptions{})
			if res.Status != c.want {
				t.Fatalf("want %s; got %+v", c.want, res)
			}
			if res.TestRuns != 2 {
				t.Fatalf("a write_stdin poll is no test run of its own; got %+v", res)
			}
		})
	}
}

// Audit 4078.6, PR #756 c9630: a re-emitted Antigravity step's added tool
// calls are read; the calls it lists again are not read twice.
func TestAntigravityRewrittenStepAddsItsNewCalls(t *testing.T) {
	step := func(i, sec int, rest string) string {
		return fmt.Sprintf(`{"step_index":%d,"created_at":"2026-12-09T08:00:%02dZ",%s}`, i, sec, rest)
	}
	jsonl := strings.Join([]string{
		step(1, 0, `"type":"PLANNER_RESPONSE","tool_calls":[{"name":"write_to_file","args":{"TargetFile":"internal/core/auth_test.go"}}]`),
		step(2, 1, `"type":"PLANNER_RESPONSE","tool_calls":[{"name":"view_file","args":{"AbsolutePath":"internal/core/auth.go"}}]`),
		step(2, 2, `"type":"PLANNER_RESPONSE","tool_calls":[{"name":"view_file","args":{"AbsolutePath":"internal/core/auth.go"}},{"name":"run_command","args":{"CommandLine":"go test ./internal/core"}}]`),
		step(3, 3, `"type":"COMMAND_STATUS","status":"DONE","output":"--- FAIL: TestAuth","exit_code":1`),
		step(4, 4, `"type":"PLANNER_RESPONSE","tool_calls":[{"name":"replace_file_content","args":{"TargetFile":"internal/core/auth.go"}}]`),
		step(4, 5, `"type":"PLANNER_RESPONSE","tool_calls":[{"name":"replace_file_content","args":{"TargetFile":"internal/core/auth.go"}}]`),
		step(5, 6, `"type":"PLANNER_RESPONSE","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./internal/core"}}]`),
		step(6, 7, `"type":"COMMAND_STATUS","status":"DONE","output":"ok","exit_code":0`),
	}, "\n")
	res := analyze(t, jsonl, ParseOptions{SourceHint: "antigravity"})
	if res.Status != StatusVerifiedTDD || res.TestRuns != 2 || res.CodeEdits != 1 {
		t.Fatalf("the rewritten step's added run is the red phase, and a call listed again is one call; got %+v", res)
	}
}

// Audit 4078.7, PR #756 c9633: a repository-relative path stays whole, from
// the reviewer and from the session; only an absolute path is cut, at the
// session's working directory when its records say it.
func TestRelativePathsStayWhole(t *testing.T) {
	res := NormalizeReview(ReviewResult{Findings: []Finding{{Category: CatTDD, Title: "t", Problem: "p", Path: "./services/api/internal/x.go"}}})
	if len(res.Findings) != 1 || res.Findings[0].Path != "services/api/internal/x.go" {
		t.Fatalf("reviewer path: got %+v", res.Findings)
	}
	jsonl := `{"type":"assistant","cwd":"/home/u/mono","timestamp":"2026-12-09T08:00:00Z","message":{"content":[{"type":"tool_use","id":"e1","name":"Edit","input":{"file_path":"/home/u/mono/services/api/internal/auth.go"}}]}}` + "\n" +
		`{"type":"user","timestamp":"2026-12-09T08:00:01Z","message":{"content":[{"type":"tool_result","tool_use_id":"e1","is_error":false,"content":"ok"}]}}` + "\n" +
		claudeCall("e2", 2, "Edit", `{"file_path":"web/e2e/a.spec.ts"}`, false, "ok")
	got := analyze(t, jsonl, ParseOptions{})
	if len(got.CodeFiles) != 1 || got.CodeFiles[0] != "services/api/internal/auth.go" || len(got.TestFiles) != 1 || got.TestFiles[0] != "web/e2e/a.spec.ts" {
		t.Fatalf("session paths: code=%q test=%q", got.CodeFiles, got.TestFiles)
	}
}

// Audit 4078.9, PR #756 c9635: the fallback finding's evidence keeps the
// timeline's late entries and the considered_failure_mode line however long
// the entries are.
func TestFallbackEvidenceKeepsItsEnd(t *testing.T) {
	var timeline []string
	for i := range 10 {
		timeline = append(timeline, fmt.Sprintf("[%d] Test: %s -> PASS", i, strings.Repeat("go test ./... ", 21)))
	}
	f := DeterministicTDDFinding(TDDAnalysis{Status: StatusNoRedPhase, HasTranscript: true, ConsideredFailureMode: true,
		Summary: "No red phase.", Timeline: timeline})
	if f == nil || !strings.Contains(f.Evidence, "[9] Test:") || !strings.HasSuffix(f.Evidence, "considered_failure_mode=true") {
		t.Fatalf("the last entry and the considered line are kept; got %q", f.Evidence)
	}
	if n := utf8.RuneCountInString(f.Evidence); n > maxEvidenceRunes {
		t.Fatalf("evidence is %d runes, over %d", n, maxEvidenceRunes)
	}
}

// A failed run's excerpt keeps both ends of a long output: a build error at
// its head, the runner's verdict at its tail.
func TestRunExcerptKeepsBothEnds(t *testing.T) {
	out := "auth_test.go:9:2: undefined: CheckAuth\n" + strings.Repeat("noise line\n", 500) + "FAIL\tinternal/core [build failed]\n"
	got := runExcerpt(out)
	if !strings.HasPrefix(got, "auth_test.go:9:2: undefined: CheckAuth") || !strings.HasSuffix(got, "FAIL\tinternal/core [build failed]") {
		t.Fatalf("got %q", got)
	}
	markerSlack := utf8.RuneCountInString(fmt.Sprintf("\n… %d line(s) …\n", 500))
	if n := utf8.RuneCountInString(got); n > maxRunHeadRunes+maxRunTailRunes+markerSlack {
		t.Fatalf("excerpt is %d runes", n)
	}
	if short := "--- FAIL: TestX\nFAIL"; runExcerpt(short) != short {
		t.Fatalf("a short output is kept whole")
	}
}

// Audit 4091.2: paths are cut at the session's root, not at the directory
// it has since cd'd to, for an Edit and for a shell write alike.
func TestPathsAreCutAtTheSessionRoot(t *testing.T) {
	rec := func(cwd, id, tool, input string) string {
		return `{"type":"assistant","cwd":"` + cwd + `","timestamp":"2026-12-09T08:00:00Z","message":{"content":[{"type":"tool_use","id":"` + id + `","name":"` + tool + `","input":` + input + `}]}}` + "\n" +
			`{"type":"user","cwd":"` + cwd + `","timestamp":"2026-12-09T08:00:01Z","message":{"content":[{"type":"tool_result","tool_use_id":"` + id + `","is_error":false,"content":"ok"}]}}` + "\n"
	}
	jsonl := rec("/home/u/repo", "r1", "Bash", bashInput("ls")) +
		rec("/home/u/repo/web/e2e", "e1", "Edit", `{"file_path":"/home/u/repo/web/e2e/login.spec.ts"}`) +
		rec("/home/u/repo/internal/core", "e2", "Bash", bashInput("cat > auth.go <<'EOF'\npackage core\nEOF"))
	got := analyze(t, jsonl, ParseOptions{})
	if len(got.TestFiles) != 1 || got.TestFiles[0] != "web/e2e/login.spec.ts" || len(got.CodeFiles) != 1 || got.CodeFiles[0] != "internal/core/auth.go" {
		t.Fatalf("paths cut at the cd'd directory: code=%q test=%q", got.CodeFiles, got.TestFiles)
	}
}

// Audit 4091.7, PR #756 c9684: a scratch file written with the Write or
// Edit tool is no edit of the work, as a shell write to it is not.
func TestScratchToolWritesAreNoEdits(t *testing.T) {
	for _, f := range []string{"/tmp/repro.py", "/var/folders/x/T/probe.go"} {
		res := analyze(t, claudeCall("w1", 0, "Write", `{"file_path":`+jsonString(f)+`,"content":"x"}`, false, "ok"), ParseOptions{})
		if res.CodeEdits != 0 || res.TestEdits != 0 {
			t.Fatalf("%s: a scratch write counted as an edit; got %+v", f, res)
		}
	}
}

// Audit 4091.1: a Codex command given in chunks is judged on all it
// printed, not only its last chunk: a failure shown early and an exit code
// shown late are one run's.
func TestCodexChunkedOutputIsOneRun(t *testing.T) {
	running := "Chunk ID: r\nWall time: 10.0 seconds\nProcess running with session ID 7\nOriginal token count: 9\nOutput:\n--- FAIL: TestAuth (0.00s)\n"
	ended := func(code int) string {
		return fmt.Sprintf("Chunk ID: e\nWall time: 12.0 seconds\nProcess exited with code %d\nOriginal token count: 1\nOutput:\ndone\n", code)
	}
	for name, code := range map[string]int{"exits non-zero": 1, "exits zero after an earlier FAIL": 0} {
		t.Run(name, func(t *testing.T) {
			jsonl := codexLine(0, `{"type":"custom_tool_call","call_id":"p1","name":"apply_patch","input":`+jsonString("*** Begin Patch\n*** Update File: internal/core/auth_test.go\n*** End Patch")+`}`) +
				codexFnCall(1, "c1", "exec_command", `{"cmd":"go test ./internal/core"}`) + codexFnOut(2, "c1", running) +
				codexFnCall(3, "w1", "write_stdin", `{"session_id":7,"chars":""}`) + codexFnOut(4, "w1", ended(code)) +
				codexLine(5, `{"type":"custom_tool_call","call_id":"p2","name":"apply_patch","input":`+jsonString("*** Begin Patch\n*** Update File: internal/core/auth.go\n*** End Patch")+`}`) +
				codexFnCall(6, "c2", "exec_command", `{"cmd":"go test ./internal/core"}`) + codexFnOut(7, "c2", codexExit0)
			res := analyze(t, jsonl, ParseOptions{})
			if res.Status != StatusVerifiedTDD || res.FailedTestRuns != 1 || len(res.RedRuns) != 1 {
				t.Fatalf("the chunked run is one failed run; got %+v", res)
			}
			if r := res.RedRuns[0]; !strings.Contains(r.FailedBy+r.Output, "TestAuth") {
				t.Fatalf("the early chunk's failure is the run's; got %+v", r)
			}
		})
	}
}

// Audit 4091.3, PR #756 c9685: input sent to a running Antigravity command
// is no command of its own; the next COMMAND_STATUS is still the running
// command's.
func TestAntigravityCommandInputLeavesTheRunWaiting(t *testing.T) {
	step := func(i int, rest string) string {
		return fmt.Sprintf(`{"step_index":%d,"created_at":"2026-12-09T08:00:%02dZ",%s}`, i, i, rest)
	}
	for name, input := range map[string]string{
		"send_command_input": `{"name":"send_command_input","args":{"CommandId":"c1","Input":"y\n"}}`,
		"manage_task":        `{"name":"manage_task","args":{"Action":"send_input","TaskId":"c1","Input":"y\n"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			jsonl := strings.Join([]string{
				step(1, `"type":"PLANNER_RESPONSE","tool_calls":[{"name":"write_to_file","args":{"TargetFile":"internal/core/auth_test.go"}}]`),
				step(2, `"type":"PLANNER_RESPONSE","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./internal/core"}}]`),
				step(3, `"type":"COMMAND_STATUS","status":"RUNNING","output":"building..."`),
				step(4, `"type":"PLANNER_RESPONSE","tool_calls":[`+input+`]`),
				step(5, `"type":"COMMAND_STATUS","status":"DONE","output":"--- FAIL: TestAuth","exit_code":1`),
			}, "\n")
			res := analyze(t, jsonl, ParseOptions{SourceHint: "antigravity"})
			if res.FailedTestRuns != 1 || res.TestRuns != 1 {
				t.Fatalf("the status is the test run's; got %+v", res)
			}
		})
	}
}
