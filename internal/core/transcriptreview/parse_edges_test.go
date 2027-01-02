package transcriptreview

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// claudeCall is one Claude Code Bash or Edit call and its result, at second sec.
func claudeCall(id string, sec int, tool, inputJSON string, isErr bool, result string) string {
	ts := func(s int) string { return fmt.Sprintf("2026-12-09T08:%02d:%02dZ", s/60%60, s%60) }
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"cwd":"/repo","message":{"content":[{"type":"tool_use","id":%q,"name":%q,"input":%s}]}}`, ts(sec), id, tool, inputJSON) + "\n" +
		fmt.Sprintf(`{"type":"user","timestamp":%q,"cwd":"/repo","message":{"content":[{"type":"tool_result","tool_use_id":%q,"is_error":%t,"content":%q}]}}`, ts(sec), id, isErr, result) + "\n"
}

func bashInput(cmd string) string { return fmt.Sprintf(`{"command":%q}`, cmd) }

// PR #756 c9417: edit/test events past the cap are the session's end, where
// the red/green cycle and the final green run are; they must be kept.
func TestParseEvents_EditTestCapKeepsTheSessionEnd(t *testing.T) {
	var b strings.Builder
	for i := 0; i < maxEditTestEvents+500; i++ {
		b.WriteString(claudeCall(fmt.Sprintf("r%d", i), 0, "Bash", bashInput("go test ./internal/other"), false, "ok"))
	}
	b.WriteString(claudeCall("e1", 60, "Edit", `{"file_path":"internal/core/auth_test.go"}`, false, "ok"))
	b.WriteString(claudeCall("t1", 61, "Bash", bashInput("go test ./internal/core"), true, "Exit code 1\n--- FAIL: TestAuth"))
	b.WriteString(claudeCall("e2", 62, "Edit", `{"file_path":"internal/core/auth.go"}`, false, "ok"))
	b.WriteString(claudeCall("t2", 63, "Bash", bashInput("go test ./internal/core"), false, "ok"))

	ev, err := ParseEvents(strings.NewReader(b.String()), ParseOptions{})
	if err != nil {
		t.Fatalf("ParseEvents: %v", err)
	}
	res := AnalyzeTDD(ev)
	if res.Status != StatusVerifiedTDD || res.CodeEdits != 1 || res.TestEdits != 1 {
		t.Fatalf("the red/green cycle at the end of a long session must be kept; got %+v", res)
	}
	if res.OmittedEvents == 0 {
		t.Fatalf("events past the cap were dropped without saying so; got %+v", res)
	}
	if last := res.Timeline[len(res.Timeline)-1]; !strings.Contains(last, "PASS") || !strings.Contains(last, "internal/core") {
		t.Fatalf("timeline must end with the session's last run, got %q", last)
	}
}

// When the cycle may sit in the omitted middle, the analysis must not claim
// there was none.
func TestAnalyzeTDD_OmittedMiddleIsNotNoRedPhase(t *testing.T) {
	var b strings.Builder
	b.WriteString(claudeCall("e0", 0, "Edit", `{"file_path":"internal/core/auth.go"}`, false, "ok"))
	for i := 0; i < 2*maxEditTestEvents; i++ {
		b.WriteString(claudeCall(fmt.Sprintf("r%d", i), 1, "Bash", bashInput("go test ./internal/other"), false, "ok"))
	}
	ev, err := ParseEvents(strings.NewReader(b.String()), ParseOptions{})
	if err != nil {
		t.Fatalf("ParseEvents: %v", err)
	}
	res := AnalyzeTDD(ev)
	if res.Status != StatusUnavailable || res.OmittedEvents == 0 || !strings.Contains(res.Summary, "omitted") {
		t.Fatalf("an unverified analysis with omitted events must be unavailable, saying why; got %+v", res)
	}
	if DeterministicTDDFinding(res) != nil {
		t.Fatalf("no TDD finding may be raised from a partial timeline")
	}
}

// PR #756 c9418: a test written through Bash (heredoc, tee, cp) is a test
// edit, so its red run before the fix counts.
func TestAnalyzeTDD_TestWrittenThroughBashCounts(t *testing.T) {
	for name, write := range map[string]string{
		"heredoc":          "cat > internal/core/auth_test.go <<'EOF'\npackage core\nEOF",
		"absolute heredoc": "cat > /repo/internal/core/auth_test.go <<'EOF'\npackage core\nEOF",
		"tee":              "printf 'package core\\n' | tee internal/core/auth_test.go",
		"cp":               "cp /tmp/auth_test.go internal/core/auth_test.go",
	} {
		t.Run(name, func(t *testing.T) {
			jsonl := claudeCall("w", 0, "Bash", bashInput(write), false, "") +
				claudeCall("t1", 1, "Bash", bashInput("go test ./internal/core"), true, "Exit code 1\n--- FAIL: TestAuth") +
				claudeCall("e", 2, "Edit", `{"file_path":"internal/core/auth.go"}`, false, "ok") +
				claudeCall("t2", 3, "Bash", bashInput("go test ./internal/core"), false, "ok")
			ev, err := ParseEvents(strings.NewReader(jsonl), ParseOptions{})
			if err != nil {
				t.Fatalf("ParseEvents: %v", err)
			}
			res := AnalyzeTDD(ev)
			if res.Status != StatusVerifiedTDD || res.TestEdits != 1 {
				t.Fatalf("test written via Bash then red -> fix -> green must verify; got %+v", res)
			}
		})
	}
	// Writing the test and running it in one command: the write comes first.
	jsonl := claudeCall("w", 0, "Bash", bashInput("cat > internal/core/auth_test.go <<'EOF'\npackage core\nEOF\ngo test ./internal/core"), true, "Exit code 1\n--- FAIL: TestAuth") +
		claudeCall("e", 2, "Edit", `{"file_path":"internal/core/auth.go"}`, false, "ok") +
		claudeCall("t2", 3, "Bash", bashInput("go test ./internal/core"), false, "ok")
	ev, _ := ParseEvents(strings.NewReader(jsonl), ParseOptions{})
	if res := AnalyzeTDD(ev); res.Status != StatusVerifiedTDD || res.TestEdits != 1 || res.FailedTestRuns != 1 {
		t.Fatalf("write-and-run in one command must count the write then the red run; got %+v", res)
	}
	// A production fix through sed -i after the red run is the code edit.
	jsonl = claudeCall("e", 0, "Edit", `{"file_path":"internal/core/auth_test.go"}`, false, "ok") +
		claudeCall("t1", 1, "Bash", bashInput("go test ./internal/core"), true, "Exit code 1\n--- FAIL: TestAuth") +
		claudeCall("s", 2, "Bash", bashInput("sed -i 's/a/b/' internal/core/auth.go"), false, "") +
		claudeCall("t2", 3, "Bash", bashInput("go test ./internal/core"), false, "ok")
	ev, _ = ParseEvents(strings.NewReader(jsonl), ParseOptions{})
	if res := AnalyzeTDD(ev); res.Status != StatusVerifiedTDD || res.CodeEdits != 1 || res.CodeFiles[0] != "internal/core/auth.go" {
		t.Fatalf("sed -i fix after red must verify with its file; got %+v", res)
	}
	// Output redirected to scratch is not an edit.
	ev, _ = ParseEvents(strings.NewReader(claudeCall("x", 0, "Bash", bashInput("go vet ./... > /tmp/vet.txt 2>&1"), false, "")), ParseOptions{})
	for _, e := range ev {
		if e.Kind == KindEdit {
			t.Fatalf("a write to /tmp is not an edit of the work: %+v", e)
		}
	}
}

// PR #756 c9431: OpenCode's failed plain shell commands reach the errors tail.
func TestParseEvents_OpenCodeFailedPlainCommandIsRecorded(t *testing.T) {
	jsonl := `{"type":"opencode_part","message_id":"m1","time_created":1765267200000,"data":{"type":"tool","tool":"bash","state":{"status":"error","input":{"command":"make lint"},"error":"golangci-lint: 3 issues"}}}` + "\n" +
		`{"type":"opencode_part","message_id":"m1","time_created":1765267201000,"data":{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"ls"},"output":"a b"}}}` + "\n"
	ev, err := ParseEvents(strings.NewReader(jsonl), ParseOptions{})
	if err != nil {
		t.Fatalf("ParseEvents: %v", err)
	}
	var errs []Event
	for _, e := range ev {
		if e.Kind == KindToolError {
			errs = append(errs, e)
		}
	}
	if len(errs) != 1 || errs[0].Command != "make lint" || !strings.Contains(errs[0].Text, "3 issues") {
		t.Fatalf("want the failed make lint as the one tool error, got %+v (all %+v)", errs, ev)
	}
}

// PR #756 c9419: the harness's own exit-code header decides; an exit-code
// line printed later in the output neither hides nor invents a failure.
func TestOutputIndicatesFailure_HarnessExitHeaderDecides(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want bool
	}{
		{"codex exit 1, log says exit code 0", "Exit code: 1\nWall time: 0.2 seconds\nOutput:\nsubprocess: exit code 0\n", true},
		{"codex exit 0, log says exit status 1", "Exit code: 0\nWall time: 0.2 seconds\nOutput:\nhelper: exit status 1\nok\tpkg\t0.1s\n", false},
		{"process exited 2", "Process exited with code 2\nboom", true},
		{"process exited 0, later exit code 1 text", "Process exited with code 0\nlog: exit code 1\nok", false},
		{"json metadata exit 1", `{"output":"helper: exit code 0","metadata":{"exit_code":1,"duration_seconds":0.1}}`, true},
		{"json metadata exit 0, strict marker", `{"output":"--- FAIL: TestX","metadata":{"exit_code":0}}`, true},
		{"json metadata exit 0", `{"output":"helper: exit status 1","metadata":{"exit_code":0}}`, false},
		{"header exit 0, strict marker", "Exit code: 0\nOutput:\n--- FAIL: TestX (0.00s)\n", true},
		{"no header, earlier exit code 0, later exit status 1", "step: exit code 0\nmain: exit status 1\n", true},
	}
	for _, c := range cases {
		if got := outputIndicatesFailure(c.out, false); got != c.want {
			t.Errorf("%s: outputIndicatesFailure = %v, want %v", c.name, got, c.want)
		}
	}
	if got := failureSummary("Exit code: 0\nOutput:\nx: exit status 1\n--- FAIL: TestX (0.00s)", nil); !strings.HasPrefix(got, "--- FAIL: TestX") {
		t.Errorf("failureSummary must name the failure line, not a log's exit status; got %q", got)
	}
}

// Antigravity's explicit exit_code 0 must still read strict failure markers
// (the 3780.11 point on the Antigravity path).
func TestParseEvents_AntigravityExitZeroWithFailMarkerIsRed(t *testing.T) {
	jsonl := strings.Join([]string{
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T08:00:00Z","tool_calls":[{"name":"write_to_file","args":{"TargetFile":"internal/core/auth_test.go"}}]}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T08:00:01Z","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./internal/core | tee /tmp/out"}}]}`,
		`{"step_index":3,"type":"COMMAND_STATUS","created_at":"2026-12-09T08:00:02Z","status":"DONE","output":"--- FAIL: TestAuth (0.00s)\nFAIL\tinternal/core","exit_code":0}`,
		`{"step_index":4,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T08:00:03Z","tool_calls":[{"name":"replace_file_content","args":{"TargetFile":"internal/core/auth.go"}}]}`,
		`{"step_index":5,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T08:00:04Z","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./internal/core"}}]}`,
		`{"step_index":6,"type":"COMMAND_STATUS","created_at":"2026-12-09T08:00:05Z","status":"DONE","output":"ok\tinternal/core","exit_code":0}`,
	}, "\n")
	ev, err := ParseEvents(strings.NewReader(jsonl), ParseOptions{SourceHint: "antigravity"})
	if err != nil {
		t.Fatalf("ParseEvents: %v", err)
	}
	if res := AnalyzeTDD(ev); res.Status != StatusVerifiedTDD || res.FailedTestRuns != 1 {
		t.Fatalf("exit 0 with --- FAIL: must count as red; got %+v", res)
	}
}

// A Claude red run that is a test-file syntax error carries "Exit code 1"
// first; its timeline line must still name the syntax error, not the exit
// code, so the cross-family reviewer can tell it was no real red phase
// (3780.7's point, through failureSummary).
func TestAnalyzeTDD_ClaudeTestSyntaxErrorBehindExitCodeIsNamed(t *testing.T) {
	jsonl := claudeCall("e", 0, "Edit", `{"file_path":"internal/core/auth_test.go"}`, false, "ok") +
		claudeCall("t1", 1, "Bash", bashInput("go test ./internal/core"), true, "Exit code 1\n# internal/core\ninternal/core/auth_test.go:12:3: syntax error: unexpected }\nFAIL\tinternal/core [setup failed]") +
		claudeCall("e2", 2, "Edit", `{"file_path":"internal/core/auth.go"}`, false, "ok") +
		claudeCall("t2", 3, "Bash", bashInput("go test ./internal/core"), false, "ok")
	ev, _ := ParseEvents(strings.NewReader(jsonl), ParseOptions{})
	res := AnalyzeTDD(ev)
	if !slices.ContainsFunc(res.RedRuns, func(r RedRun) bool {
		return strings.Contains(r.FailedBy, "internal/core/auth_test.go:12:3: syntax error")
	}) {
		t.Fatalf("the failed run must name the syntax error; got %+v", res.RedRuns)
	}
	// The timeline is what a reader is shown, so it names the error too.
	if !slices.ContainsFunc(res.Timeline, func(l string) bool {
		return strings.Contains(l, "FAIL (internal/core/auth_test.go:12:3: syntax error")
	}) {
		t.Fatalf("the failed run's line must name the syntax error; got %q", res.Timeline)
	}
}

// The finding's timeline excerpt shows the session's end, where an edit after
// the last green run is, not only its first entries (PR #756, c9417).
func TestDeterministicTDDFinding_ExcerptShowsTheEnd(t *testing.T) {
	tdd := TDDAnalysis{Status: StatusNoRedPhase, HasTranscript: true, Summary: "no red phase", CodeFiles: []string{"internal/core/auth.go"}}
	for i := range 30 {
		tdd.Timeline = append(tdd.Timeline, fmt.Sprintf("[%d] Test: go test -> PASS", i))
	}
	tdd.Timeline = append(tdd.Timeline, "[99] Edit internal/core/auth.go (code)")
	f := DeterministicTDDFinding(tdd)
	if f == nil {
		t.Fatal("no finding for a no-red-phase analysis")
	}
	if !strings.Contains(f.Evidence, "[99] Edit internal/core/auth.go") || !strings.Contains(f.Evidence, "[0] Test") {
		t.Errorf("excerpt should keep the first and the last timeline entries; got %q", f.Evidence)
	}
}

// claudeUse is a Claude Code tool call with no result (yet).
func claudeUse(id string, sec int, tool, inputJSON string) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":"2026-12-09T08:%02d:%02dZ","cwd":"/repo","message":{"content":[{"type":"tool_use","id":%q,"name":%q,"input":%s}]}}`, sec/60%60, sec%60, id, tool, inputJSON) + "\n"
}

// claudeResult is the result of Claude Code tool call id.
func claudeResult(id string, sec int, isErr bool, result string) string {
	return fmt.Sprintf(`{"type":"user","timestamp":"2026-12-09T08:%02d:%02dZ","cwd":"/repo","message":{"content":[{"type":"tool_result","tool_use_id":%q,"is_error":%t,"content":%q}]}}`, sec/60%60, sec%60, id, isErr, result) + "\n"
}

// PR #756 c9443: a test run whose result never arrives is unknown, not a
// pass; read as a pass it makes a green phase nobody saw.
func TestAnalyzeTDD_TestRunWithNoResultIsNotGreen(t *testing.T) {
	var b strings.Builder
	b.WriteString(claudeCall("e1", 0, "Edit", `{"file_path":"internal/core/auth_test.go"}`, false, "ok"))
	b.WriteString(claudeCall("t1", 1, "Bash", bashInput("go test ./internal/core"), true, "Exit code 1\n--- FAIL: TestAuth"))
	b.WriteString(claudeCall("e2", 2, "Edit", `{"file_path":"internal/core/auth.go"}`, false, "ok"))
	b.WriteString(claudeUse("t2", 3, "Bash", bashInput("go test ./internal/core")))
	ev, err := ParseEvents(strings.NewReader(b.String()), ParseOptions{})
	if err != nil {
		t.Fatalf("ParseEvents: %v", err)
	}
	res := AnalyzeTDD(ev)
	if res.Status != StatusUnavailable || res.PassedTestRuns != 0 || res.UnsettledTestRuns != 1 || !strings.Contains(res.Summary, "no result") {
		t.Fatalf("a run with no result must be neither red nor green, and TDD can't be judged; got %+v", res)
	}
}

// An Antigravity test run the next command replaces before its
// COMMAND_STATUS arrives is unknown too, not a pass.
func TestAnalyzeTDD_AntigravityReplacedRunIsNotGreen(t *testing.T) {
	jsonl := strings.Join([]string{
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T08:00:00Z","tool_calls":[{"name":"write_to_file","args":{"TargetFile":"internal/core/auth_test.go"}}]}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T08:00:01Z","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./internal/core"}}]}`,
		`{"step_index":3,"type":"COMMAND_STATUS","created_at":"2026-12-09T08:00:02Z","status":"ERROR","output":"--- FAIL: TestAuth","exit_code":1}`,
		`{"step_index":4,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T08:00:03Z","tool_calls":[{"name":"replace_file_content","args":{"TargetFile":"internal/core/auth.go"}}]}`,
		`{"step_index":5,"type":"PLANNER_RESPONSE","created_at":"2026-12-09T08:00:04Z","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./internal/core"}},{"name":"run_command","args":{"CommandLine":"ls"}}]}`,
	}, "\n")
	ev, err := ParseEvents(strings.NewReader(jsonl), ParseOptions{SourceHint: "antigravity"})
	if err != nil {
		t.Fatalf("ParseEvents: %v", err)
	}
	if res := AnalyzeTDD(ev); res.Status != StatusUnavailable || res.PassedTestRuns != 0 || res.UnsettledTestRuns != 1 {
		t.Fatalf("a replaced run with no status must be neither red nor green; got %+v", res)
	}
}

// PR #756 c9443: when the pending-call table is full, only the oldest call
// gives way; a command still in flight keeps its failure.
func TestParseEvents_FullPendingTableKeepsInFlightFailure(t *testing.T) {
	var b strings.Builder
	for i := 0; i < maxPendingCalls-10; i++ {
		b.WriteString(claudeUse(fmt.Sprintf("leak%d", i), 0, "Bash", bashInput("ls")))
	}
	b.WriteString(claudeUse("lint", 1, "Bash", bashInput("make lint")))
	for i := 0; i < 20; i++ {
		b.WriteString(claudeUse(fmt.Sprintf("late%d", i), 2, "Bash", bashInput("ls")))
	}
	b.WriteString(claudeResult("lint", 3, true, "golangci-lint: 3 issues"))
	ev, err := ParseEvents(strings.NewReader(b.String()), ParseOptions{})
	if err != nil {
		t.Fatalf("ParseEvents: %v", err)
	}
	for _, e := range ev {
		if e.Kind == KindToolError && e.Command == "make lint" {
			return
		}
	}
	t.Fatalf("the in-flight make lint failure was lost when the pending table filled: %+v", ev)
}

// Test runs share the one bounded pending table: a run still in flight when
// many calls leak keeps its result.
func TestParseEvents_FullPendingTableKeepsInFlightTestRun(t *testing.T) {
	var b strings.Builder
	b.WriteString(claudeCall("e1", 0, "Edit", `{"file_path":"internal/core/auth_test.go"}`, false, "ok"))
	b.WriteString(claudeUse("t1", 1, "Bash", bashInput("go test ./internal/core")))
	for i := 0; i < 3*maxPendingCalls; i++ {
		b.WriteString(claudeUse(fmt.Sprintf("leak%d", i), 2, "Bash", bashInput("ls")))
	}
	ev, err := ParseEvents(strings.NewReader(b.String()), ParseOptions{})
	if err != nil {
		t.Fatalf("ParseEvents: %v", err)
	}
	if res := AnalyzeTDD(ev); res.UnsettledTestRuns != 1 || res.PassedTestRuns != 0 {
		t.Fatalf("an evicted run must be unsettled, not a pass; got %+v", res)
	}
}

func TestParseEvents_OpenCodeDeduplicatesStreamedTextAndReasoningParts(t *testing.T) {
	raw := strings.Join([]string{
		`{"type":"opencode_session_init","id":"ses_stream","time_created":1000}`,
		`{"type":"opencode_message","id":"m1","session_id":"ses_stream","time_created":1000,"data":{"role":"assistant"}}`,
		`{"type":"opencode_part","id":"p_reason","message_id":"m1","session_id":"ses_stream","time_created":1100,"data":{"type":"reasoning","text":"thinking part 1"}}`,
		`{"type":"opencode_part","id":"p_reason","message_id":"m1","session_id":"ses_stream","time_created":1200,"data":{"type":"reasoning","text":"thinking part 1 + final"}}`,
		`{"type":"opencode_part","id":"p_text","message_id":"m1","session_id":"ses_stream","time_created":1300,"data":{"type":"text","text":"draft reply"}}`,
		`{"type":"opencode_part","id":"p_text","message_id":"m1","session_id":"ses_stream","time_created":1400,"data":{"type":"text","text":"final reply"}}`,
	}, "\n") + "\n"
	ev, err := ParseEvents(strings.NewReader(raw), ParseOptions{})
	if err != nil {
		t.Fatalf("ParseEvents: %v", err)
	}
	var reasons []Event
	for _, e := range ev {
		if e.Kind == KindReasoning {
			reasons = append(reasons, e)
		}
	}
	if len(reasons) != 2 {
		t.Fatalf("expected 2 deduplicated reasoning events (1 reasoning + 1 text), got %d: %+v", len(reasons), reasons)
	}
	if reasons[0].Text != "thinking part 1 + final" || reasons[1].Text != "final reply" {
		t.Fatalf("last-wins text not preserved: %+v", reasons)
	}
}

func TestParseEvents_OpenCodeV2PartTypeRowIDAndPathKey(t *testing.T) {
	// Proves OpenCode v2 envelope part_type fallback (c12545), row-ID preference
	// over provider-reused data.id call IDs (c12546), and v2 "path" key on
	// edit/write/patch tools (c12547).
	raw := strings.Join([]string{
		`{"type":"opencode_session_init","id":"ses_v2","directory":"/repo","time_created":1000}`,
		`{"type":"opencode_session_meta","id":"ses_v2","title":"v2 test","time_updated":2000}`,
		`{"type":"opencode_message","id":"m1","session_id":"ses_v2","role":"assistant","time_created":1000,"data":{}}`,
		// No data.type (only envelope part_type="tool"), uses v2 "path" key and data.id="call_1".
		`{"type":"opencode_part","id":"m1:0","message_id":"m1","session_id":"ses_v2","part_type":"tool","time_created":1100,"data":{"id":"call_1","name":"edit","state":{"status":"completed","input":{"path":"internal/app/foo.go"}}}}`,
		// Second message reuses data.id="call_1" with a distinct row id "m2:0" and uses write with "path".
		`{"type":"opencode_message","id":"m2","session_id":"ses_v2","role":"assistant","time_created":1200,"data":{}}`,
		`{"type":"opencode_part","id":"m2:0","message_id":"m2","session_id":"ses_v2","part_type":"tool","time_created":1300,"data":{"id":"call_1","name":"write","state":{"status":"completed","input":{"path":"internal/app/foo_test.go"}}}}`,
		// Third part uses patch with "path".
		`{"type":"opencode_part","id":"m2:1","message_id":"m2","session_id":"ses_v2","part_type":"tool","time_created":1400,"data":{"id":"call_2","name":"patch","state":{"status":"completed","input":{"path":"internal/app/bar.go"}}}}`,
	}, "\n") + "\n"
	ev, err := ParseEvents(strings.NewReader(raw), ParseOptions{})
	if err != nil {
		t.Fatalf("ParseEvents: %v", err)
	}
	var edited []string
	for _, e := range ev {
		if e.Kind == KindEdit {
			edited = append(edited, e.File)
		}
	}
	want := []string{"internal/app/foo.go", "internal/app/foo_test.go", "internal/app/bar.go"}
	if !slices.Equal(edited, want) {
		t.Fatalf("v2 edited files = %v, want %v", edited, want)
	}
}
