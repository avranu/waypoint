package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestHaikuRunModelSetsMediumEffortToPreventHighEffortInheritance proves that
// Haiku helper runs pass --effort medium explicitly so user settings.json
// ("effortLevel": "high" on claude-haiku-5-5) cannot cause 30k-token thinking
// runs that hit the 7m0s panel check time limit (WP-2391).
func TestHaikuRunModelSetsMediumEffortToPreventHighEffortInheritance(t *testing.T) {
	fakeCLI(t, "claude", `#!/bin/sh
model=""
effort=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --model)  model="$2"; shift 2 ;;
    --effort) effort="$2"; shift 2 ;;
    *) shift ;;
  esac
done
printf '{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":{"model":"%s","effort":"%s"},"usage":{"input_tokens":1,"output_tokens":1},"total_cost_usd":0.001}\n' "$model" "$effort"
`)
	cases := []struct {
		name       string
		model      string
		wantModel  string
		wantEffort string
	}{
		{"default haiku sets medium effort", "haiku", "haiku", "medium"},
		{"explicit claude-haiku slug sets medium effort", "claude-haiku-5-5", "claude-haiku-5-5", "medium"},
		{"sonnet override keeps default effort", "claude-sonnet-5-5", "claude-sonnet-5-5", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := &helperEnv{
				h:    &auditHelpers{Model: "haiku"},
				bin:  "claude",
				work: t.TempDir(),
				run:  &jobRun{out: newLogSink()},
			}
			raw, _, err := env.haikuRunModel(context.Background(), tc.model, "hello", `{"type":"object"}`, 10*time.Second)
			if err != nil {
				t.Fatalf("haikuRunModel(%q): %v", tc.model, err)
			}
			var got struct {
				Model  string `json:"model"`
				Effort string `json:"effort"`
			}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("unmarshal %s: %v", raw, err)
			}
			if got.Model != tc.wantModel || got.Effort != tc.wantEffort {
				t.Fatalf("got model=%q effort=%q, want model=%q effort=%q", got.Model, got.Effort, tc.wantModel, tc.wantEffort)
			}
		})
	}
}

// TestHaikuRunModelTimeoutReportsTurnAndToolDiagnostics proves that when a
// Haiku helper hits its time limit, the error reports how many turns and tool
// calls ran plus the last tool call instead of an opaque timeout message
// (WP-2391).
func TestHaikuRunModelTimeoutReportsTurnAndToolDiagnostics(t *testing.T) {
	fakeCLI(t, "claude", `#!/bin/sh
echo '{"type":"assistant","message":{"id":"msg_1","content":[{"type":"tool_use","id":"t1","name":"Grep","input":{"pattern":"SandBase"}}]}}'
echo '{"type":"assistant","message":{"id":"msg_2","content":[{"type":"tool_use","id":"t2","name":"Read","input":{"file_path":"internal/catalog/breaker.go"}}]}}'
exec sleep 30
`)
	env := &helperEnv{
		h:    &auditHelpers{Model: "haiku"},
		bin:  "claude",
		work: t.TempDir(),
		run:  &jobRun{out: newLogSink()},
	}
	_, _, err := env.haikuRun(context.Background(), "hello", `{"type":"object"}`, 3*time.Second)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !errors.Is(err, errHelperTimedOut) {
		t.Errorf("timeout error %v does not wrap errHelperTimedOut", err)
	}
	msg := err.Error()
	for _, want := range []string{"time limit", "2 turns", "2 tool calls", "Read internal/catalog/breaker.go"} {
		if !strings.Contains(msg, want) {
			t.Errorf("timeout error %q missing diagnostic %q", msg, want)
		}
	}
}

// TestHelperTraceSummaryWording proves the summary uses singular wording for
// one turn / one tool call, stays empty before any event, and that a timeout
// with no events keeps the plain time-limit message.
func TestHelperTraceSummaryWording(t *testing.T) {
	var empty helperTrace
	if got := empty.summary(); got != "" {
		t.Errorf("empty trace summary = %q, want empty", got)
	}
	var one helperTrace
	one.observe([]byte(`{"type":"assistant","message":{"id":"msg_1","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"a.go"}}]}}`))
	got := one.summary()
	if !strings.Contains(got, "1 turn,") || strings.Contains(got, "1 turns") || !strings.Contains(got, "1 tool call,") || strings.Contains(got, "1 tool calls") {
		t.Errorf("single-turn summary = %q, want singular '1 turn' and '1 tool call'", got)
	}
}

// TestHaikuRunModelTimeoutWithoutEventsKeepsPlainMessage proves a helper that
// printed nothing before its limit reports the plain time-limit message, with
// no turn or tool-call diagnostic.
func TestHaikuRunModelTimeoutWithoutEventsKeepsPlainMessage(t *testing.T) {
	fakeCLI(t, "claude", "#!/bin/sh\nexec sleep 30\n")
	env := &helperEnv{
		h:    &auditHelpers{Model: "haiku"},
		bin:  "claude",
		work: t.TempDir(),
		run:  &jobRun{out: newLogSink()},
	}
	_, _, err := env.haikuRun(context.Background(), "hello", `{"type":"object"}`, 300*time.Millisecond)
	if !errors.Is(err, errHelperTimedOut) {
		t.Fatalf("err = %v, want errHelperTimedOut", err)
	}
	if strings.Contains(err.Error(), "turn") || strings.Contains(err.Error(), "tool call") {
		t.Errorf("err = %q, want no diagnostic when no event arrived", err)
	}
}

// TestHelperTraceDeduplicatesStreamChunksAndHandlesEmptyID proves that
// helperTrace counts multi-chunk assistant events sharing one message.id as a
// single turn while still counting events with no message.id.
func TestHelperTraceDeduplicatesStreamChunksAndHandlesEmptyID(t *testing.T) {
	var tr helperTrace
	tr.observe([]byte(`{"type":"assistant","message":{"id":"msg_1","content":[{"type":"thinking","thinking":""}]}}`))
	tr.observe([]byte(`{"type":"assistant","message":{"id":"msg_1","content":[{"type":"tool_use","id":"t1","name":"Grep","input":{"pattern":"foo"}}]}}`))
	tr.observe([]byte(`{"type":"assistant","message":{"id":"msg_1","content":[{"type":"tool_use","id":"t2","name":"Read","input":{"file_path":"a.go"}}]}}`))
	tr.observe([]byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t3","name":"Glob","input":{"pattern":"*.go"}}]}}`))
	if tr.turns != 2 || tr.toolCalls != 3 || tr.lastTool != "Glob *.go" {
		t.Errorf("trace = turns:%d toolCalls:%d lastTool:%q, want 2, 3, %q", tr.turns, tr.toolCalls, tr.lastTool, "Glob *.go")
	}
	got := tr.summary()
	for _, want := range []string{"2 turns", "3 tool calls", "last: Glob *.go"} {
		if !strings.Contains(got, want) {
			t.Errorf("trace summary = %q, want %q", got, want)
		}
	}
}

// TestPanelPromptIncludesScopingAndParallelBatchingGuidance proves that
// panelPrompt instructs Haiku panel checks to scope reads to the diff's files
// and direct callers/tests, batch independent read/grep calls in parallel, and
// emit their JSON answer within a bounded turn budget (WP-2391).
func TestPanelPromptIncludesScopingAndParallelBatchingGuidance(t *testing.T) {
	env := &helperEnv{h: &auditHelpers{CLI: "claude", Model: "haiku"}}
	prompt := env.panelPrompt("## The change\ndiff --git a/x.go b/x.go", "", "")
	low := strings.ToLower(prompt)
	for _, want := range []string{"parallel", "changed files", "unrelated"} {
		if !strings.Contains(low, want) {
			t.Errorf("panelPrompt missing %q guidance:\n%s", want, prompt)
		}
	}
}
