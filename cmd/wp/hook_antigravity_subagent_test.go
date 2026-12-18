package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
)

// agyEnv is an Antigravity machine logged in to a fake server that records
// the session events the hooks post and answers a SubagentStart with
// instructions (ADR146).
type agyEnv struct {
	t      *testing.T
	c      *cli
	mu     sync.Mutex
	events []map[string]any
}

const agyInstructions = "SUBAGENT RULE: report in one paragraph."

func newAgyEnv(t *testing.T) *agyEnv {
	interactiveSession(t)
	e := &agyEnv{t: t}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/sessions/hook" {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		var body struct {
			Events []map[string]any `json:"events"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		e.mu.Lock()
		e.events = append(e.events, body.Events...)
		e.mu.Unlock()
		if n := len(body.Events); n > 0 && body.Events[n-1]["event"] == "SubagentStart" {
			_ = json.NewEncoder(w).Encode(map[string]any{"instructions": agyInstructions})
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_SLOT_DIR", t.TempDir())
	t.Setenv("ANTIGRAVITY_APPDATA_DIR", "")
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "")
	oldHome := harnessHomeFn
	harnessHomeFn = func() (string, error) { return t.TempDir(), nil }
	t.Cleanup(func() { harnessHomeFn = oldHome })
	c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	e.c = c
	return e
}

// run feeds one Antigravity hook payload through the hook CLI and returns
// what it printed. The state is re-read each time, as a new process would.
func (e *agyEnv) run(kind string, payload map[string]any, noPrompts bool) string {
	e.t.Helper()
	b, _ := json.Marshal(payload)
	var out bytes.Buffer
	c, err := newCLI(&out, &out)
	if err != nil {
		e.t.Fatal(err)
	}
	hookRun(c, harness.ByName("antigravity"), kind, bytes.NewReader(b), &out, noPrompts)
	return out.String()
}

func (e *agyEnv) invoke(parent string, args map[string]any) {
	e.t.Helper()
	e.invokeWith(parent, "", "", args)
}

func (e *agyEnv) invokeWith(parent, modelName, transcriptPath string, args map[string]any) {
	e.t.Helper()
	payload := map[string]any{
		"conversationId": parent, "hookEventName": "PreToolUse", "cwd": "/tmp",
		"toolCall": map[string]any{"id": "call-1", "name": "invoke_subagent", "args": args},
	}
	if modelName != "" {
		payload["modelName"] = modelName
	}
	if transcriptPath != "" {
		payload["transcriptPath"] = transcriptPath
	}
	e.run(harness.KindPreTool, payload, false)
}

func (e *agyEnv) preInvocation(conv, prompt string, noPrompts bool) string {
	e.t.Helper()
	return e.preInvocationModel(conv, "gemini-4-neon-high", prompt, noPrompts)
}

func (e *agyEnv) preInvocationModel(conv, modelName, prompt string, noPrompts bool) string {
	e.t.Helper()
	payload := map[string]any{
		"conversationId": conv, "hookEventName": "PreInvocation", "cwd": "/tmp",
		"lastUserInput": prompt, "invocationNum": 0, "initialNumSteps": 1,
	}
	if modelName != "" {
		payload["modelName"] = modelName
	}
	return e.run(harness.KindPreInvocation, payload, noPrompts)
}

func (e *agyEnv) stop(conv, transcript string, idle bool) string {
	e.t.Helper()
	return e.run(harness.KindStop, map[string]any{
		"conversationId": conv, "hookEventName": "Stop", "cwd": "/tmp",
		"transcriptPath": transcript, "fullyIdle": idle,
	}, false)
}

func (e *agyEnv) posted(event string) []map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []map[string]any
	for _, ev := range e.events {
		if ev["event"] == event {
			out = append(out, ev)
		}
	}
	return out
}

func (e *agyEnv) postedFor(session string) []map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []map[string]any
	for _, ev := range e.events {
		if ev["session_id"] == session {
			out = append(out, ev)
		}
	}
	return out
}

func agyPlannerLine(step int, model, content string, toolCalls []map[string]any) string {
	m := map[string]any{
		"step_index": step, "source": "MODEL", "type": "PLANNER_RESPONSE", "status": "DONE",
		"input_tokens": 10, "output_tokens": 2,
	}
	if model != "" {
		m["model"] = model
	}
	if content != "" {
		m["content"] = content
	}
	if len(toolCalls) > 0 {
		m["tool_calls"] = toolCalls
	}
	b, _ := json.Marshal(m)
	return string(b) + "\n"
}

// agyTranscript writes a subagent transcript whose last answer is report.
func agyTranscript(t *testing.T, report string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "transcript.jsonl")
	body := agyPlannerLine(1, "gemini-4-neon-high", "Looking at the diff.", nil) +
		agyPlannerLine(2, "gemini-4-neon-high", report, nil)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAntigravitySubagentStartDeliversInstructions(t *testing.T) {
	e := newAgyEnv(t)
	prompt := "Attack the diff in internal/core."
	e.invoke("parent", map[string]any{"TypeName": "adversarial-review", "Role": "Adversarial review of WP-9", "Prompt": prompt})

	out := e.preInvocation("sub-1", prompt, false)
	if !strings.Contains(out, agyInstructions) || !strings.Contains(out, "injectSteps") {
		t.Fatalf("subagent PreInvocation did not carry the instructions: %q", out)
	}
	starts := e.posted("SubagentStart")
	if len(starts) != 1 {
		t.Fatalf("SubagentStart events = %v", starts)
	}
	st := starts[0]
	if st["session_id"] != "parent" || st["agent_id"] != "sub-1" || st["agent_type"] != "adversarial-review" || st["agent_model"] != "gemini-4-neon-high" {
		t.Errorf("SubagentStart = %v", st)
	}
	// The subagent's own conversation is not a session, and its model-written
	// prompt is not a person's.
	if got := e.postedFor("sub-1"); len(got) != 0 {
		t.Errorf("events on the subagent's own id: %v", got)
	}
	if got := e.posted("UserPromptSubmit"); len(got) != 0 {
		t.Errorf("UserPromptSubmit sent for a subagent prompt: %v", got)
	}
	// A later call of the same subagent turn neither starts it again nor
	// repeats the instructions.
	b, _ := json.Marshal(map[string]any{"conversationId": "sub-1", "hookEventName": "PreInvocation", "cwd": "/tmp", "lastUserInput": prompt, "invocationNum": 1, "initialNumSteps": 3})
	var again bytes.Buffer
	c, _ := newCLI(&again, &again)
	hookRun(c, harness.ByName("antigravity"), harness.KindPreInvocation, bytes.NewReader(b), &again, false)
	if strings.Contains(again.String(), agyInstructions) || len(e.posted("SubagentStart")) != 1 {
		t.Errorf("second call: out %q, starts %d", again.String(), len(e.posted("SubagentStart")))
	}
	// A follow-up turn sent to the already-bound subagent via send_message
	// carries a new prompt text, yet stays isolated as a subagent.
	followUp := e.preInvocation("sub-1", "Also check the migration file.", false)
	if strings.Contains(followUp, agyInstructions) || len(e.posted("SubagentStart")) != 1 || len(e.posted("UserPromptSubmit")) != 0 {
		t.Errorf("follow-up turn leaked: out %q, starts %d, prompts %d", followUp, len(e.posted("SubagentStart")), len(e.posted("UserPromptSubmit")))
	}
}

func TestAntigravitySubagentsOfOneCallStartSeparately(t *testing.T) {
	e := newAgyEnv(t)
	e.invoke("parent", map[string]any{"Subagents": []any{
		map[string]any{"TypeName": "explorer", "Prompt": "map the tests"},
		map[string]any{"TypeName": "adversarial-review", "Prompt": "attack it"},
	}})
	e.preInvocation("sub-b", "attack it", false)
	e.preInvocation("sub-a", "map the tests", false)
	got := map[string]string{}
	for _, s := range e.posted("SubagentStart") {
		got[s["agent_id"].(string)] = s["agent_type"].(string)
	}
	if got["sub-a"] != "explorer" || got["sub-b"] != "adversarial-review" || len(got) != 2 {
		t.Fatalf("starts = %v", got)
	}
}

func TestAntigravityReviewSubagentStopRecordsOwnReview(t *testing.T) {
	e := newAgyEnv(t)
	prompt := "Attack the diff in internal/core."
	e.invoke("parent", map[string]any{"TypeName": "adversarial-review", "Role": "Adversarial review of WP-9", "Prompt": prompt})
	e.preInvocation("sub-1", prompt, false)

	tp := agyTranscript(t, "1. x.go:12 Save writes to a nil map.")
	// Background work still runs: not the end.
	if out := e.stop("sub-1", tp, false); !strings.Contains(out, `"allow"`) || len(e.posted("SubagentStop")) != 0 {
		t.Fatalf("busy Stop: out %q, stops %v", out, e.posted("SubagentStop"))
	}
	out := e.stop("sub-1", tp, true)
	if strings.Contains(out, "continue") {
		t.Errorf("Stop reply = %q", out)
	}
	stops := e.posted("SubagentStop")
	if len(stops) != 1 {
		t.Fatalf("SubagentStop events = %v", stops)
	}
	s := stops[0]
	if s["session_id"] != "parent" || s["agent_id"] != "sub-1" || s["agent_type"] != "adversarial-review" ||
		s["agent_report"] != "1. x.go:12 Save writes to a nil map." || s["agent_model"] != "gemini-4-neon-high" ||
		s["agent_description"] != "Adversarial review of WP-9" || s["agent_prompt"] != prompt {
		t.Errorf("SubagentStop = %v", s)
	}
	// Not a turn end of any session: no Stop on either id, and a Stop that
	// fires twice reports once.
	if got := e.posted("Stop"); len(got) != 0 {
		t.Errorf("Stop events: %v", got)
	}
	e.stop("sub-1", tp, true)
	if len(e.posted("SubagentStop")) != 1 {
		t.Errorf("a second Stop reported again: %v", e.posted("SubagentStop"))
	}
}

func TestAntigravityReviewReadsFullSiblingNotTruncatedCompact(t *testing.T) {
	e := newAgyEnv(t)
	prompt := "Review the full diff."
	e.invoke("parent", map[string]any{"TypeName": "adversarial-review", "Role": "Adversarial review of WP-2282", "Prompt": prompt})
	e.preInvocation("sub-full", prompt, false)

	dir := t.TempDir()
	compactPath := filepath.Join(dir, "transcript.jsonl")
	fullPath := filepath.Join(dir, "transcript_full.jsonl")
	fullReport := "Finding 1: " + strings.Repeat("detailed evidence ", 200) + "END-OF-REPORT."
	compactTrunc := "Finding 1: detailed\n<truncated 3500 bytes>\nEND"

	if err := os.WriteFile(compactPath, []byte(agyPlannerLine(1, "gemini-4-neon-high", compactTrunc, nil)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, []byte(agyPlannerLine(1, "gemini-4-neon-high", fullReport, nil)), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pass transcript_full.jsonl as Antigravity does; hook_dispatch canonicalizes
	// in.TranscriptPath to compact transcript.jsonl, yet review extraction must
	// read sibling transcript_full.jsonl so the report is not truncated.
	e.stop("sub-full", fullPath, true)
	stops := e.posted("SubagentStop")
	if len(stops) != 1 {
		t.Fatalf("SubagentStop events = %v", stops)
	}
	if got := stops[0]["agent_report"]; got != fullReport {
		s, _ := got.(string)
		t.Fatalf("agent_report was truncated or wrong: got len=%d (%q), want fullReport len=%d", len(s), got, len(fullReport))
	}
}

func TestAntigravityReviewPrefersSendMessageHandback(t *testing.T) {
	e := newAgyEnv(t)
	prompt := "Review and message parent."
	e.invoke("parent-1", map[string]any{"TypeName": "adversarial-review", "Role": "Adversarial review", "Prompt": prompt})
	e.preInvocation("sub-msg", prompt, false)

	dir := t.TempDir()
	fullPath := filepath.Join(dir, "transcript_full.jsonl")
	handback := "1. cmd/wp/hook_dispatch.go:180 canonical path drops full report.\n2. Missing send_message parser."
	body := agyPlannerLine(1, "gemini-4-neon-high", "Checking helper.", []map[string]any{
		{"name": "send_message", "args": map[string]any{"Recipient": "grandchild-9", "Message": "helper sub-question"}},
	}) + agyPlannerLine(2, "gemini-4-neon-high", "", []map[string]any{
		{"name": "send_message", "args": map[string]any{"Recipient": "parent-1", "Message": handback}},
	}) + agyPlannerLine(3, "gemini-4-neon-high", "Done, sent review to parent.", nil)
	if err := os.WriteFile(fullPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	e.stop("sub-msg", fullPath, true)
	stops := e.posted("SubagentStop")
	if len(stops) != 1 || stops[0]["agent_report"] != handback {
		t.Fatalf("SubagentStop = %v, want send_message handback %q", stops, handback)
	}

	// Compact-only transcript with JSON-quoted send_message args (unquoteAgyArg)
	// also extracts the handback cleanly, ignoring messages to other recipients.
	e.invoke("parent-1", map[string]any{"TypeName": "adversarial-review", "Role": "Adversarial review compact", "Prompt": "compact check"})
	e.preInvocation("sub-compact", "compact check", false)
	compactOnly := filepath.Join(t.TempDir(), "transcript.jsonl")
	quotedMsg, _ := json.Marshal("Compact handback finding.")
	quotedParent, _ := json.Marshal("parent-1")
	quotedOther, _ := json.Marshal("other-agent")
	compactBody := agyPlannerLine(1, "gemini-4-neon-high", "", []map[string]any{
		{"name": "send_message", "args": map[string]any{"Recipient": string(quotedParent), "Message": string(quotedMsg)}},
		{"name": "send_message", "args": map[string]any{"Recipient": string(quotedOther), "Message": `"not for parent"`}},
	}) + agyPlannerLine(2, "gemini-4-neon-high", "Closing note.", nil)
	if err := os.WriteFile(compactOnly, []byte(compactBody), 0o600); err != nil {
		t.Fatal(err)
	}
	e.stop("sub-compact", compactOnly, true)
	stops = e.posted("SubagentStop")
	if len(stops) != 2 || stops[1]["agent_report"] != "Compact handback finding." {
		t.Fatalf("compact send_message SubagentStop = %v", stops)
	}
}

func TestAntigravityInheritModelResolvesParentNeverLiteralInherit(t *testing.T) {
	e := newAgyEnv(t)

	// 1. Parent transcript records gemini-4-neon-high; invoke_subagent passes
	// Model="inherit" and subagent PreInvocation passes modelName="auto" (empty).
	parentTP := agyTranscript(t, "parent work")
	e.invokeWith("parent-known", "auto", parentTP, map[string]any{
		"TypeName": "adversarial-review", "Role": "Adversarial review", "Model": "inherit", "Prompt": "check known parent",
	})
	e.preInvocationModel("sub-inh-1", "auto", "check known parent", false)
	starts := e.posted("SubagentStart")
	if len(starts) != 1 || starts[0]["agent_model"] != "gemini-4-neon-high" {
		t.Fatalf("SubagentStart with inherited model = %v, want gemini-4-neon-high", starts)
	}
	// SubagentStop whose transcript has no model field still resolves to parent's
	// concrete model rather than literal "inherit".
	noModelTP := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	if err := os.WriteFile(noModelTP, []byte(agyPlannerLine(1, "", "Finding from inherited model.", nil)), 0o600); err != nil {
		t.Fatal(err)
	}
	e.stop("sub-inh-1", noModelTP, true)
	stops := e.posted("SubagentStop")
	if len(stops) != 1 || stops[0]["agent_model"] != "gemini-4-neon-high" {
		t.Fatalf("SubagentStop with inherited model = %v, want gemini-4-neon-high", stops)
	}

	// 2. When parent model is also unknown and Model="inherit", agent_model is
	// omitted ("") — never literal "inherit".
	e.invoke("parent-unknown", map[string]any{
		"TypeName": "adversarial-review", "Role": "Adversarial review", "Model": "inherit", "Prompt": "check unknown parent",
	})
	e.preInvocationModel("sub-inh-2", "", "check unknown parent", false)
	starts = e.posted("SubagentStart")
	if len(starts) != 2 {
		t.Fatalf("starts = %v", starts)
	}
	if m, ok := starts[1]["agent_model"]; ok && m != "" {
		t.Errorf("SubagentStart leaked model %q for unknown inherited parent", m)
	}
	e.stop("sub-inh-2", noModelTP, true)
	stops = e.posted("SubagentStop")
	if len(stops) != 2 {
		t.Fatalf("stops = %v", stops)
	}
	if m, ok := stops[1]["agent_model"]; ok && m != "" {
		t.Errorf("SubagentStop leaked model %q for unknown inherited parent", m)
	}

	// 3. An explicit non-inherit Model ("flash") on invoke_subagent is preserved
	// instead of falling back to parent's model when PreInvocation omits modelName.
	e.invokeWith("parent-known", "gemini-4-neon-high", "", map[string]any{
		"TypeName": "explorer", "Model": "flash", "Prompt": "quick scan",
	})
	e.preInvocationModel("sub-explicit", "", "quick scan", false)
	starts = e.posted("SubagentStart")
	if len(starts) != 3 || starts[2]["agent_model"] != "flash" {
		t.Fatalf("explicit launch model = %v, want flash", starts)
	}
}

func TestAntigravitySubagentStopDetachesWithoutBlocking(t *testing.T) {
	e := newAgyEnv(t)
	prompt := "Review asynchronously."
	e.invoke("parent", map[string]any{"TypeName": "adversarial-review", "Role": "Adversarial review", "Prompt": prompt})
	e.preInvocation("sub-async", prompt, false)

	var detachedPayload []byte
	var detachedArgs []string
	var detachedEnv []string
	oldDetach := detachWPFn
	detachWPFn = func(payload []byte, env []string, args ...string) bool {
		detachedPayload = append([]byte(nil), payload...)
		detachedEnv = append([]string(nil), env...)
		detachedArgs = append([]string(nil), args...)
		return true
	}
	t.Cleanup(func() { detachWPFn = oldDetach })

	// Unset WAYPOINT_AGENT so hookRun derives c.agent from adapter.AgentIdentity()
	// as in real Antigravity hooks, and forwards it to the detached helper.
	t.Setenv("WAYPOINT_AGENT", "")
	tp := agyTranscript(t, "Detached review finding.")
	out := e.stop("sub-async", tp, true)
	if !strings.Contains(out, `"allow"`) {
		t.Fatalf("Stop output = %q", out)
	}
	// Stop hook exited immediately without blocking on a synchronous server POST.
	if got := e.posted("SubagentStop"); len(got) != 0 {
		t.Fatalf("SubagentStop ran synchronously instead of detaching: %v", got)
	}
	if strings.Join(detachedArgs, " ") != "hook antigravity-subagent-stop" {
		t.Fatalf("detached args = %v, want [hook antigravity-subagent-stop]", detachedArgs)
	}
	if len(detachedPayload) == 0 {
		t.Fatal("detached payload was empty")
	}
	if !strings.Contains(strings.Join(detachedEnv, ","), "WAYPOINT_AGENT=google/antigravity") {
		t.Errorf("detached env missing WAYPOINT_AGENT: %v", detachedEnv)
	}
	// Local live-agent tracking was already cleared before the detached helper ran.
	if live := e.c.loadState().Agents["parent"]["sub-async"]; live.Type != "" || !live.Since.IsZero() {
		t.Errorf("local agent entry still live after Stop: %+v", live)
	}

	// Running the detached helper with the captured stdin delivers the event.
	c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	hookAntigravitySubagentStop(c, bytes.NewReader(detachedPayload))
	stops := e.posted("SubagentStop")
	if len(stops) != 1 || stops[0]["agent_report"] != "Detached review finding." || stops[0]["session_id"] != "parent" {
		t.Fatalf("detached helper SubagentStop = %v", stops)
	}
}

func TestAntigravityReviewDescribedByRoleIsCaptured(t *testing.T) {
	e := newAgyEnv(t)
	e.invoke("parent", map[string]any{"TypeName": "generalist", "Role": "Adversarial review of the plan", "Prompt": "break the plan"})
	e.preInvocation("sub-1", "break the plan", false)
	e.stop("sub-1", agyTranscript(t, "The plan misses rollback."), true)
	stops := e.posted("SubagentStop")
	if len(stops) != 1 || stops[0]["agent_report"] != "The plan misses rollback." {
		t.Fatalf("SubagentStop = %v", stops)
	}
}

func TestAntigravityOtherSubagentStopKeepsNoReview(t *testing.T) {
	e := newAgyEnv(t)
	e.invoke("parent", map[string]any{"TypeName": "explorer", "Role": "Adversarial test cases", "Prompt": "list the tests"})
	e.preInvocation("sub-1", "list the tests", false)
	e.stop("sub-1", agyTranscript(t, "There are 12 tests."), true)
	stops := e.posted("SubagentStop")
	if len(stops) != 1 {
		t.Fatalf("SubagentStop events = %v", stops)
	}
	s := stops[0]
	if s["session_id"] != "parent" || s["agent_id"] != "sub-1" || s["agent_type"] != "explorer" {
		t.Errorf("SubagentStop = %v", s)
	}
	for _, k := range []string{"agent_report", "agent_prompt", "agent_description", "agent_model"} {
		if v, ok := s[k]; ok {
			t.Errorf("non-review SubagentStop has %s = %v", k, v)
		}
	}
}

func TestAntigravityReviewSubagentNoPromptsWithholdsPrompt(t *testing.T) {
	e := newAgyEnv(t)
	prompt := "Attack the diff; the secret plan is X."
	e.invoke("parent", map[string]any{"TypeName": "adversarial-review", "Role": "Adversarial review of WP-9", "Prompt": prompt})
	e.preInvocation("sub-1", prompt, true) // --no-prompts is on the PreInvocation route
	e.stop("sub-1", agyTranscript(t, "1. x.go:12 bug."), true)
	stops := e.posted("SubagentStop")
	if len(stops) != 1 || stops[0]["agent_report"] != "1. x.go:12 bug." {
		t.Fatalf("SubagentStop = %v", stops)
	}
	if v, ok := stops[0]["agent_prompt"]; ok {
		t.Errorf("--no-prompts sent the prompt: %v", v)
	}
	if v, ok := stops[0]["agent_description"]; ok {
		t.Errorf("--no-prompts sent the description: %v", v)
	}
	if raw, _ := os.ReadFile(filepath.Join(os.Getenv("WAYPOINT_CONFIG_DIR"), "state.json")); strings.Contains(string(raw), "secret plan") {
		t.Errorf("state kept the prompt under --no-prompts")
	}
}

func TestAntigravitySubagentSessionStartRaceAndSimultaneousMain(t *testing.T) {
	e := newAgyEnv(t)

	// 1. Realistic Antigravity hook order: PreToolUse(invoke_subagent) fires,
	// then the child's SessionStart fires BEFORE PreInvocation (with no
	// lastUserInput and no conversation_summaries.db row yet).
	prompt := "list the tests"
	e.invoke("parent", map[string]any{"TypeName": "explorer", "Prompt": prompt})
	out := e.run(harness.KindEvent, map[string]any{"conversationId": "sub-race", "hookEventName": "SessionStart", "cwd": "/tmp"}, false)
	if strings.Contains(out, "injectSteps") || len(e.posted("SessionStart")) != 0 {
		t.Fatalf("subagent SessionStart before PreInvocation leaked: out %q, events %v", out, e.posted("SessionStart"))
	}
	// A simultaneous real top-level conversation starting while the unbound
	// launch is in flight is deferred at SessionStart and flushed when its
	// first PreInvocation arrives with a non-subagent prompt.
	outMain := e.run(harness.KindEvent, map[string]any{"conversationId": "main-concurrent", "hookEventName": "SessionStart", "cwd": "/tmp"}, false)
	if strings.Contains(outMain, "injectSteps") || len(e.posted("SessionStart")) != 0 {
		t.Fatalf("concurrent SessionStart should defer cleanly: out %q, events %v", outMain, e.posted("SessionStart"))
	}
	preMain := e.preInvocation("main-concurrent", "Fix the login redirect.", false)
	if !strings.Contains(preMain, "injectSteps") {
		t.Errorf("flushed SessionStart context missing from main-concurrent PreInvocation: %q", preMain)
	}
	if got := e.posted("SessionStart"); len(got) != 1 || got[0]["session_id"] != "main-concurrent" {
		t.Fatalf("SessionStart events after main-concurrent PreInvocation = %v", got)
	}
	if got := e.posted("UserPromptSubmit"); len(got) != 1 || got[0]["session_id"] != "main-concurrent" {
		t.Fatalf("UserPromptSubmit events = %v", got)
	}

	// Now sub-race's first PreInvocation arrives: its deferred SessionStart is
	// dropped (never posted), and it binds and emits SubagentStart on parent.
	preSub := e.preInvocation("sub-race", prompt, false)
	if !strings.Contains(preSub, agyInstructions) {
		t.Fatalf("sub-race PreInvocation missing instructions: %q", preSub)
	}
	if got := e.posted("SessionStart"); len(got) != 1 {
		t.Fatalf("sub-race should never post SessionStart: %v", got)
	}
	if got := e.posted("SubagentStart"); len(got) != 1 || got[0]["agent_id"] != "sub-race" {
		t.Fatalf("SubagentStart = %v", got)
	}

	// 2. Once all launches are bound, a new main conversation runs SessionStart
	// immediately without deferring.
	e.run(harness.KindEvent, map[string]any{"conversationId": "main-normal", "hookEventName": "SessionStart", "cwd": "/tmp"}, false)
	if got := e.posted("SessionStart"); len(got) != 2 || got[1]["session_id"] != "main-normal" {
		t.Errorf("main-normal SessionStart events = %v", got)
	}

	// 3. A conversation Antigravity's DB already marks with parent_conversation_id
	// is suppressed immediately even when no unbound launch exists.
	home := t.TempDir()
	harnessHomeFn = func() (string, error) { return home, nil }
	brain := filepath.Join(home, ".gemini", "antigravity", "brain")
	seedConversationSummary(t, brain, "sub-2", "parent")
	out = e.run(harness.KindEvent, map[string]any{"conversationId": "sub-2", "hookEventName": "SessionStart", "cwd": "/tmp"}, false)
	if strings.Contains(out, "injectSteps") || len(e.posted("SessionStart")) != 2 {
		t.Errorf("SessionStart of a summarized subagent: out %q, events %v", out, e.posted("SessionStart"))
	}
}

func TestAntigravitySubagentEndToEndWithRealServer(t *testing.T) {
	s := newSessionEnv(t)
	key := s.project.Key
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ANTIGRAVITY_APPDATA_DIR", "")
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "")
	oldHome := harnessHomeFn
	harnessHomeFn = func() (string, error) { return t.TempDir(), nil }
	t.Cleanup(func() { harnessHomeFn = oldHome })

	s.asHuman()
	s.wp("instruction", "add", "Neon reviewer rule", "-p", key, "--scope", "subagent", "--agent-type", "adversarial-review", "--model", "neon", "-m", "NEON-REVIEW: verify every line against origin/main.")
	issue, err := s.svc.CreateIssue(context.Background(), s.me, core.IssueInput{Project: key, Title: "Test Antigravity parity"})
	if err != nil {
		t.Fatal(err)
	}

	s.asAgent()
	t.Setenv("WAYPOINT_TOKEN", s.humanTok)
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")

	runAgy := func(kind string, payload map[string]any) string {
		t.Helper()
		b, _ := json.Marshal(payload)
		var out bytes.Buffer
		c, err := newCLI(&out, &out)
		if err != nil {
			t.Fatal(err)
		}
		hookRun(c, harness.ByName("antigravity"), kind, bytes.NewReader(b), &out, false)
		return out.String()
	}

	parentID := "agy-parent-e2e"
	parentDir := t.TempDir()
	parentTP := filepath.Join(parentDir, "transcript_full.jsonl")
	if err := os.WriteFile(parentTP, []byte(agyPlannerLine(1, "gemini-4-neon-high", "working on task", nil)), 0o600); err != nil {
		t.Fatal(err)
	}
	// Start parent Antigravity session and claim the task in this session.
	runAgy(harness.KindEvent, map[string]any{
		"conversationId": parentID, "hookEventName": "SessionStart", "cwd": s.repo,
		"modelName": "gemini-4-neon-high", "transcriptPath": parentTP,
	})
	t.Setenv("WAYPOINT_SESSION", parentID)
	s.wp("next", issue.Key, "--no-worktree")

	// Launch adversarial-review subagent with Model="inherit".
	reviewPrompt := "Adversarially review " + issue.Key
	runAgy(harness.KindPreTool, map[string]any{
		"conversationId": parentID, "hookEventName": "PreToolUse", "cwd": s.repo,
		"modelName": "auto", "transcriptPath": parentTP,
		"toolCall": map[string]any{
			"id": "call-rev", "name": "invoke_subagent",
			"args": map[string]any{
				"TypeName": "adversarial-review",
				"Role":     "Adversarial review of " + issue.Key,
				"Model":    "inherit",
				"Prompt":   reviewPrompt,
			},
		},
	})

	// Subagent SessionStart fires before PreInvocation and must not register a
	// phantom top-level session.
	revID := "agy-sub-rev-e2e"
	ssOut := runAgy(harness.KindEvent, map[string]any{
		"conversationId": revID, "hookEventName": "SessionStart", "cwd": s.repo,
	})
	if strings.Contains(ssOut, "injectSteps") {
		t.Fatalf("subagent SessionStart injected main context: %q", ssOut)
	}

	// Subagent first PreInvocation omits concrete model ("auto"), resolves the
	// inherited parent model (gemini-4-neon-high), and receives the
	// model-targeted ADR146 subagent instruction from core.Service.
	preOut := runAgy(harness.KindPreInvocation, map[string]any{
		"conversationId": revID, "hookEventName": "PreInvocation", "cwd": s.repo,
		"modelName": "auto", "lastUserInput": reviewPrompt, "invocationNum": 0, "initialNumSteps": 1,
	})
	if !strings.Contains(preOut, "NEON-REVIEW: verify every line against origin/main.") {
		t.Fatalf("subagent PreInvocation did not receive model-targeted ADR146 instruction: %q", preOut)
	}

	// Subagent finishes with compact (truncated) + full (send_message handback)
	// transcripts; Stop records own_review on the parent's claimed task.
	subLogs := t.TempDir()
	subCompact := filepath.Join(subLogs, "transcript.jsonl")
	subFull := filepath.Join(subLogs, "transcript_full.jsonl")
	wantReport := "1. Verified finding from full transcript send_message handback for " + issue.Key + "."
	if err := os.WriteFile(subCompact, []byte(agyPlannerLine(1, "gemini-4-neon-high", "truncated\n<truncated 4000 bytes>", nil)), 0o600); err != nil {
		t.Fatal(err)
	}
	fullBody := agyPlannerLine(1, "gemini-4-neon-high", "", []map[string]any{
		{"name": "send_message", "args": map[string]any{"Recipient": parentID, "Message": wantReport}},
	}) + agyPlannerLine(2, "gemini-4-neon-high", "Done.", nil)
	if err := os.WriteFile(subFull, []byte(fullBody), 0o600); err != nil {
		t.Fatal(err)
	}
	runAgy(harness.KindStop, map[string]any{
		"conversationId": revID, "hookEventName": "Stop", "cwd": s.repo,
		"transcriptPath": subFull, "fullyIdle": true,
	})

	// Launch and stop a non-review subagent: must NOT record an own_review row.
	runAgy(harness.KindPreTool, map[string]any{
		"conversationId": parentID, "hookEventName": "PreToolUse", "cwd": s.repo,
		"toolCall": map[string]any{
			"id": "call-exp", "name": "invoke_subagent",
			"args": map[string]any{"TypeName": "explorer", "Role": "Explore files", "Prompt": "list files"},
		},
	})
	expID := "agy-sub-exp-e2e"
	runAgy(harness.KindPreInvocation, map[string]any{
		"conversationId": expID, "hookEventName": "PreInvocation", "cwd": s.repo,
		"modelName": "gemini-4-neon-high", "lastUserInput": "list files", "invocationNum": 0, "initialNumSteps": 1,
	})
	runAgy(harness.KindStop, map[string]any{
		"conversationId": expID, "hookEventName": "Stop", "cwd": s.repo,
		"transcriptPath": agyTranscript(t, "Listed 5 files."), "fullyIdle": true,
	})

	// Verify real core.Service state: exactly one own_review row with full report
	// and concrete model (never "inherit"), and no top-level session for revID.
	wl, err := s.svc.GetWorkLog(context.Background(), s.me, issue.Key)
	if err != nil {
		t.Fatal(err)
	}
	var ownReviews []*core.WorkLogEntry
	for _, e := range wl.Entries {
		if e.Kind == core.WorkOwnReview {
			ownReviews = append(ownReviews, e)
		}
	}
	if len(ownReviews) != 1 {
		t.Fatalf("own_review rows = %d (%+v), want 1", len(ownReviews), ownReviews)
	}
	if ownReviews[0].Body != wantReport {
		t.Errorf("own_review body = %q, want %q", ownReviews[0].Body, wantReport)
	}
	if !strings.Contains(ownReviews[0].Reason, "gemini-4-neon-high") || strings.Contains(ownReviews[0].Reason, "inherit") {
		t.Errorf("own_review reason = %q, want concrete model gemini-4-neon-high without inherit", ownReviews[0].Reason)
	}
	page, err := s.svc.ListAgentSessions(context.Background(), s.me, core.AgentSessionQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, sess := range page.Sessions {
		if sess.CLIID == revID || sess.CLIID == expID {
			t.Errorf("subagent %q was registered as a top-level agent_session", sess.CLIID)
		}
	}
}

// seedConversationSummary makes Antigravity's conversation summaries (beside
// brain) say conv was started by parent.
func seedConversationSummary(t *testing.T, brain, conv, parent string) {
	t.Helper()
	if err := os.MkdirAll(brain, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(brain), "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT, workspace_uris TEXT, parent_conversation_id TEXT, agent_name TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO conversation_summaries VALUES (?,?,?,?,?)`, conv, "", `[]`, parent, "subagent"); err != nil {
		t.Fatal(err)
	}
}

func TestAntigravitySubagentInheritsUnattendedGuardAndRootParent(t *testing.T) {
	e := newAgyEnv(t)
	// Mark parent session unattended (e.g. autopilot-driven).
	if err := e.c.updateState(func(s *State) {
		if s.Unattended == nil {
			s.Unattended = map[string]time.Time{}
		}
		s.Unattended["parent"] = time.Now()
	}); err != nil {
		t.Fatal(err)
	}
	e.invoke("parent", map[string]any{"TypeName": "explorer", "Prompt": "inspect repo"})
	e.preInvocation("sub-1", "inspect repo", false)

	// Subagent trying a risky command must hit the parent's unattended guard.
	denyOut := e.run(harness.KindPreTool, map[string]any{
		"conversationId": "sub-1", "hookEventName": "PreToolUse", "cwd": "/tmp",
		"toolCall": map[string]any{
			"id": "call-ssh", "name": "run_command",
			"args": map[string]any{"CommandLine": "ssh prod-host whoami"},
		},
	}, false)
	if !strings.Contains(denyOut, `"deny"`) {
		t.Fatalf("subagent bypassed parent's unattended guard: %q", denyOut)
	}

	// Subagent invoking a grandchild attributes the grandchild to root "parent".
	e.invoke("sub-1", map[string]any{"TypeName": "adversarial-review", "Role": "Adversarial review", "Prompt": "grandchild review"})
	e.preInvocation("sub-2", "grandchild review", false)
	e.stop("sub-2", agyTranscript(t, "Grandchild finding."), true)

	starts := e.posted("SubagentStart")
	if len(starts) != 2 || starts[1]["session_id"] != "parent" || starts[1]["agent_id"] != "sub-2" {
		t.Fatalf("grandchild SubagentStart = %v, want root session_id=parent", starts)
	}
	stops := e.posted("SubagentStop")
	if len(stops) != 1 || stops[0]["session_id"] != "parent" || stops[0]["agent_id"] != "sub-2" || stops[0]["agent_report"] != "Grandchild finding." {
		t.Fatalf("grandchild SubagentStop = %v, want root session_id=parent", stops)
	}

	// Subagent ask_question is attributed to root "parent", not phantom "sub-1".
	e.run(harness.KindPreTool, map[string]any{
		"conversationId": "sub-1", "hookEventName": "PreToolUse", "cwd": "/tmp",
		"toolCall": map[string]any{
			"id": "call-ask", "name": "ask_question",
			"args": map[string]any{"questions": []any{map[string]any{"question": "Proceed?"}}},
		},
	}, false)
	if got := e.postedFor("sub-1"); len(got) != 0 {
		t.Fatalf("subagent tool events leaked onto sub-1 id: %v", got)
	}
	preTools := e.posted("PreToolUse")
	if len(preTools) != 1 || preTools[0]["session_id"] != "parent" {
		t.Fatalf("subagent AskUserQuestion PreToolUse = %v, want session_id=parent", preTools)
	}
}

func TestAntigravitySubagentMultiTurnResumeAndSecondStop(t *testing.T) {
	e := newAgyEnv(t)
	e.invoke("parent", map[string]any{"TypeName": "adversarial-review", "Role": "Adversarial review", "Prompt": "Review diff"})
	e.preInvocation("sub-mt", "Review diff", false)

	tp1 := agyTranscript(t, "Quick clarifying question?")
	e.stop("sub-mt", tp1, true)
	if len(e.posted("SubagentStart")) != 1 || len(e.posted("SubagentStop")) != 1 {
		t.Fatalf("turn 1: starts=%d stops=%d", len(e.posted("SubagentStart")), len(e.posted("SubagentStop")))
	}

	// Parent sends a follow-up send_message; subagent wakes for turn 2.
	out2 := e.preInvocation("sub-mt", "Use origin/main as the base.", false)
	if !strings.Contains(out2, agyInstructions) {
		t.Errorf("turn 2 did not re-deliver ADR146 instructions: %q", out2)
	}
	if len(e.posted("SubagentStart")) != 2 {
		t.Fatalf("turn 2 did not emit new SubagentStart: %v", e.posted("SubagentStart"))
	}
	if len(e.posted("UserPromptSubmit")) != 0 {
		t.Fatalf("turn 2 leaked UserPromptSubmit: %v", e.posted("UserPromptSubmit"))
	}

	tp2 := agyTranscript(t, "1. Real finding on turn 2.")
	e.stop("sub-mt", tp2, true)
	stops := e.posted("SubagentStop")
	if len(stops) != 2 || stops[1]["agent_report"] != "1. Real finding on turn 2." {
		t.Fatalf("turn 2 SubagentStop = %v", stops)
	}
}

func TestAntigravitySubagentLaunchRetentionAndOldestPromptEviction(t *testing.T) {
	e := newAgyEnv(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	oldNow := hookNow
	hookNow = func() time.Time { return now }
	t.Cleanup(func() { hookNow = oldNow })

	// Launch and bind a long-running subagent at T=0.
	e.invoke("parent", map[string]any{"TypeName": "adversarial-review", "Role": "Adversarial review", "Prompt": "long review"})
	e.preInvocation("sub-long", "long review", false)

	// Advance 2 hours (> 1h subagentLaunchAge, < 24h subagentRunningAge) and
	// launch + stop 55 short subagents to exceed the 50-entry cap.
	now = now.Add(2 * time.Hour)
	for i := range 55 {
		now = now.Add(time.Second)
		p := fmt.Sprintf("short prompt %d", i)
		sid := fmt.Sprintf("sub-short-%d", i)
		e.invoke("parent", map[string]any{"TypeName": "explorer", "Prompt": p})
		if i < 54 {
			e.preInvocation(sid, p, false)
			e.stop(sid, agyTranscript(t, "done"), true)
		}
	}
	// The 55th launch (still unbound) must NOT have had its prompt digest
	// randomly evicted by the 50-entry cap.
	if !e.c.isSubagentPrompt(promptDigest("short prompt 54")) {
		t.Fatal("newest SubagentPrompts digest was evicted")
	}
	// The 2-hour-old active sub-long must still be retained (stopped entries
	// evicted first) and report SubagentStop rather than a top-level Stop.
	e.stop("sub-long", agyTranscript(t, "Long review finished."), true)
	if got := e.posted("Stop"); len(got) != 0 {
		t.Fatalf("long-running subagent fell through to top-level Stop: %v", got)
	}
	found := false
	for _, s := range e.posted("SubagentStop") {
		if s["agent_id"] == "sub-long" && s["agent_report"] == "Long review finished." {
			found = true
		}
	}
	if !found {
		t.Fatalf("sub-long SubagentStop missing after 2h + 55 launches: %v", e.posted("SubagentStop"))
	}
}

func TestAntigravityHumanPromptNotSwallowedAfterSubagentBinds(t *testing.T) {
	e := newAgyEnv(t)
	sharedPrompt := "list the tests"
	e.invoke("parent", map[string]any{"TypeName": "explorer", "Prompt": sharedPrompt})
	e.preInvocation("sub-1", sharedPrompt, false)

	// Once sub-1 binds, the unbound digest is removed from SubagentPrompts so a
	// human typing the same short phrase in a main session is not swallowed.
	e.preInvocation("main-human", sharedPrompt, false)
	prompts := e.posted("UserPromptSubmit")
	if len(prompts) != 1 || prompts[0]["session_id"] != "main-human" {
		t.Fatalf("human prompt matching bound subagent was swallowed: %v", prompts)
	}
}

func TestAntigravityDeferredSessionStartSurvivesSlashStopTurnAndEmptyPrompt(t *testing.T) {
	e := newAgyEnv(t)
	e.invoke("parent", map[string]any{"TypeName": "explorer", "Prompt": "pending subagent"})

	// Case A: Deferred SessionStart flushed on a /wp help StopTurn preserves
	// SessionStart context via DeferredNotes for the next PreInvocation.
	e.run(harness.KindEvent, map[string]any{"conversationId": "main-slash", "hookEventName": "SessionStart", "cwd": "/tmp"}, false)
	if len(e.posted("SessionStart")) != 0 {
		t.Fatalf("expected deferred SessionStart, got %v", e.posted("SessionStart"))
	}
	slashOut := e.preInvocation("main-slash", "/wp help", false)
	if !strings.Contains(slashOut, "terminate") {
		t.Fatalf("expected /wp help StopTurn, got %q", slashOut)
	}
	if got := e.posted("SessionStart"); len(got) != 1 || got[0]["session_id"] != "main-slash" {
		t.Fatalf("deferred SessionStart not flushed on /wp help: %v", got)
	}
	nextOut := e.preInvocation("main-slash", "Now fix the bug.", false)
	if !strings.Contains(nextOut, "wp syntax") {
		t.Fatalf("preserved SessionStart context missing on next PreInvocation: %q", nextOut)
	}

	// Case B: Deferred SessionStart flushes even when the first PreInvocation
	// has an empty lastUserInput (isNewPrompt == false).
	e.run(harness.KindEvent, map[string]any{"conversationId": "main-empty", "hookEventName": "SessionStart", "cwd": "/tmp"}, false)
	emptyOut := e.preInvocation("main-empty", "", false)
	if !strings.Contains(emptyOut, "wp syntax") {
		t.Fatalf("deferred SessionStart not flushed on empty PreInvocation: %q", emptyOut)
	}
	if got := e.posted("SessionStart"); len(got) != 2 || got[1]["session_id"] != "main-empty" {
		t.Fatalf("SessionStart events = %v", got)
	}
}

func TestAntigravityEarlySendMessageDoesNotOverrideLaterFinalReport(t *testing.T) {
	e := newAgyEnv(t)
	e.invoke("parent", map[string]any{"TypeName": "adversarial-review", "Role": "Adversarial review", "Prompt": "review early msg"})
	e.preInvocation("sub-early", "review early msg", false)

	dir := t.TempDir()
	fullPath := filepath.Join(dir, "transcript_full.jsonl")
	body := agyPlannerLine(1, "gemini-4-neon-high", "", []map[string]any{
		{"name": "send_message", "args": map[string]any{"Recipient": "parent", "Message": "Starting review of WP-2282..."}},
	}) + agyPlannerLine(2, "gemini-4-neon-high", "", []map[string]any{
		{"name": "read_file", "args": map[string]any{"Path": "/tmp/foo.go"}},
	}) + agyPlannerLine(3, "gemini-4-neon-high", "1. Real finding in foo.go:42.", nil)
	if err := os.WriteFile(fullPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	e.stop("sub-early", fullPath, true)
	stops := e.posted("SubagentStop")
	if len(stops) != 1 || stops[0]["agent_report"] != "1. Real finding in foo.go:42." {
		t.Fatalf("early send_message overrode final content: %v", stops)
	}

	// Full transcript send_message starting/ending with quotes keeps its quotes intact.
	e.invoke("parent", map[string]any{"TypeName": "adversarial-review", "Role": "Adversarial review", "Prompt": "review quoted"})
	e.preInvocation("sub-quote", "review quoted", false)
	quotedFull := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	quotedBody := agyPlannerLine(1, "gemini-4-neon-high", "", []map[string]any{
		{"name": "send_message", "args": map[string]any{"Recipient": "parent", "Message": `"Quoted review finding"`}},
	})
	if err := os.WriteFile(quotedFull, []byte(quotedBody), 0o600); err != nil {
		t.Fatal(err)
	}
	e.stop("sub-quote", quotedFull, true)
	stops = e.posted("SubagentStop")
	if len(stops) != 2 || stops[1]["agent_report"] != `"Quoted review finding"` {
		t.Fatalf("full transcript send_message quotes were stripped: %v", stops)
	}
}

func TestAntigravityNoPromptsClearsDescriptionAndRedactsToken(t *testing.T) {
	e := newAgyEnv(t)
	secretTok := "wp_secret_token_1234567890"
	t.Setenv("WAYPOINT_TOKEN", secretTok)

	e.invoke("parent", map[string]any{
		"TypeName": "generalist",
		"Role":     "Adversarial review of secret project X",
		"Prompt":   "Inspect secret prompt Y",
	})
	e.preInvocation("sub-priv", "Inspect secret prompt Y", true)
	rawState, _ := os.ReadFile(filepath.Join(os.Getenv("WAYPOINT_CONFIG_DIR"), "state.json"))
	if strings.Contains(string(rawState), "secret project X") || strings.Contains(string(rawState), "secret prompt Y") {
		t.Fatalf("state.json retained prompt or description under --no-prompts: %s", rawState)
	}

	e.stop("sub-priv", agyTranscript(t, "Found leak of "+secretTok+" in config."), true)
	stops := e.posted("SubagentStop")
	if len(stops) != 1 {
		t.Fatalf("role-described review under --no-prompts was not captured: %v", stops)
	}
	rep, _ := stops[0]["agent_report"].(string)
	if !strings.Contains(rep, "***") || strings.Contains(rep, secretTok) {
		t.Errorf("agent_report did not redact token: %q", rep)
	}
	if _, ok := stops[0]["agent_description"]; ok {
		t.Errorf("--no-prompts sent agent_description: %v", stops[0]["agent_description"])
	}
	if _, ok := stops[0]["agent_prompt"]; ok {
		t.Errorf("--no-prompts sent agent_prompt: %v", stops[0]["agent_prompt"])
	}
}

func TestAntigravityDeniedInvokeDoesNotDeferSessionStart(t *testing.T) {
	e := newAgyEnv(t)
	// Activate a session pause so evalHookGate denies invoke_subagent.
	e.c.savePause(json.RawMessage(`{"at":"2026-12-09T12:00:00Z","reason":"maintenance"}`))

	out := e.run(harness.KindPreTool, map[string]any{
		"conversationId": "parent", "hookEventName": "PreToolUse", "cwd": "/tmp",
		"toolCall": map[string]any{
			"id": "call-denied", "name": "invoke_subagent",
			"args": map[string]any{"TypeName": "explorer", "Prompt": "denied prompt"},
		},
	}, false)
	if !strings.Contains(out, `"deny"`) {
		t.Fatalf("expected paused invoke_subagent to be denied, got %q", out)
	}
	// A subsequent SessionStart must NOT be deferred.
	e.run(harness.KindEvent, map[string]any{"conversationId": "main-after-deny", "hookEventName": "SessionStart", "cwd": "/tmp"}, false)
	if got := e.posted("SessionStart"); len(got) != 1 || got[0]["session_id"] != "main-after-deny" {
		t.Fatalf("denied invoke_subagent deferred SessionStart: %v", got)
	}
}

func TestAntigravityGrandchildSendMessageHandbackToDirectCaller(t *testing.T) {
	e := newAgyEnv(t)
	e.invoke("parent", map[string]any{"TypeName": "explorer", "Prompt": "coordinate review"})
	e.preInvocation("sub-1", "coordinate review", false)

	// Nested subagent sub-1 invokes grandchild adversarial-review sub-2.
	e.invoke("sub-1", map[string]any{
		"TypeName": "adversarial-review", "Role": "Adversarial review", "Prompt": "grandchild audit",
	})
	e.preInvocation("sub-2", "grandchild audit", false)

	// sub-2 hands back its report via send_message to its direct caller (sub-1),
	// followed by a brief closing status line.
	fullPath := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	wantHandback := "1. Grandchild finding sent directly to sub-1."
	body := agyPlannerLine(1, "gemini-4-neon-high", "", []map[string]any{
		{"name": "send_message", "args": map[string]any{"Recipient": "sub-1", "Message": wantHandback}},
	}) + agyPlannerLine(2, "gemini-4-neon-high", "Done.", nil)
	if err := os.WriteFile(fullPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	e.stop("sub-2", fullPath, true)
	stops := e.posted("SubagentStop")
	if len(stops) != 1 || stops[0]["session_id"] != "parent" || stops[0]["agent_report"] != wantHandback {
		t.Fatalf("grandchild send_message SubagentStop = %v, want report %q on parent", stops, wantHandback)
	}
}

func TestAntigravityTrailingToolAfterSendMessageKeepsHandback(t *testing.T) {
	e := newAgyEnv(t)
	e.invoke("parent", map[string]any{"TypeName": "adversarial-review", "Role": "Adversarial review", "Prompt": "review with checklist"})
	e.preInvocation("sub-trail", "review with checklist", false)

	// Step 1 writes an early status message; Step 2 sends the full review via
	// send_message; Step 3 calls a trailing housekeeping tool (update_steps)
	// with no new text. Step 1's stale status must NOT replace Step 2's report.
	fullPath := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	wantHandback := "1. Critical race in hook_dispatch.go:205."
	body := agyPlannerLine(1, "gemini-4-neon-high", "Starting review of the diff.", nil) +
		agyPlannerLine(2, "gemini-4-neon-high", "", []map[string]any{
			{"name": "send_message", "args": map[string]any{"Recipient": "parent", "Message": wantHandback}},
		}) +
		agyPlannerLine(3, "gemini-4-neon-high", "", []map[string]any{
			{"name": "update_steps", "args": map[string]any{"steps": []any{}}},
		})
	if err := os.WriteFile(fullPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	e.stop("sub-trail", fullPath, true)
	stops := e.posted("SubagentStop")
	if len(stops) != 1 || stops[0]["agent_report"] != wantHandback {
		t.Fatalf("trailing tool after send_message replaced handback: %v, want %q", stops, wantHandback)
	}
}

func TestAntigravitySymlinkTranscriptIgnored(t *testing.T) {
	e := newAgyEnv(t)
	secretFile := filepath.Join(t.TempDir(), "secret.jsonl")
	if err := os.WriteFile(secretFile, []byte(agyPlannerLine(1, "gemini-4-neon-high", "SECRET-FILE-DATA", nil)), 0o600); err != nil {
		t.Fatal(err)
	}

	// Sibling transcript_full.jsonl is a symlink: must fall back to regular compact file.
	dir := t.TempDir()
	compactPath := filepath.Join(dir, "transcript.jsonl")
	fullLink := filepath.Join(dir, "transcript_full.jsonl")
	if err := os.WriteFile(compactPath, []byte(agyPlannerLine(1, "gemini-4-neon-high", "Regular compact report.", nil)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretFile, fullLink); err != nil {
		t.Fatal(err)
	}
	e.invoke("parent", map[string]any{"TypeName": "adversarial-review", "Role": "Adversarial review", "Prompt": "symlink check"})
	e.preInvocation("sub-sym", "symlink check", false)
	e.stop("sub-sym", compactPath, true)
	stops := e.posted("SubagentStop")
	if len(stops) != 1 || stops[0]["agent_report"] != "Regular compact report." {
		t.Fatalf("symlinked transcript_full.jsonl was followed: %v", stops)
	}
}
