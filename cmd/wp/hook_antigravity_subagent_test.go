package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
	e.run(harness.KindPreTool, map[string]any{
		"conversationId": parent, "hookEventName": "PreToolUse", "cwd": "/tmp",
		"toolCall": map[string]any{"id": "call-1", "name": "invoke_subagent", "args": args},
	}, false)
}

func (e *agyEnv) preInvocation(conv, prompt string, noPrompts bool) string {
	e.t.Helper()
	return e.run(harness.KindPreInvocation, map[string]any{
		"conversationId": conv, "hookEventName": "PreInvocation", "cwd": "/tmp",
		"modelName": "gemini-4-neon-high", "lastUserInput": prompt, "invocationNum": 0, "initialNumSteps": 1,
	}, noPrompts)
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

// agyTranscript writes a subagent transcript whose last answer is report.
func agyTranscript(t *testing.T, report string) string {
	t.Helper()
	line := func(step int, text string) string {
		b, _ := json.Marshal(map[string]any{"step_index": step, "source": "MODEL", "type": "PLANNER_RESPONSE", "status": "DONE",
			"model": "gemini-4-neon-high", "input_tokens": 10, "output_tokens": 2, "content": text})
		return string(b) + "\n"
	}
	p := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(p, []byte(line(1, "Looking at the diff.")+line(2, report)), 0o600); err != nil {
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

func TestAntigravitySubagentSessionStartIsNotASession(t *testing.T) {
	e := newAgyEnv(t)
	e.invoke("parent", map[string]any{"TypeName": "explorer", "Prompt": "list the tests"})
	e.preInvocation("sub-1", "list the tests", false)
	out := e.run(harness.KindEvent, map[string]any{"conversationId": "sub-1", "hookEventName": "SessionStart", "cwd": "/tmp"}, false)
	if strings.Contains(out, "injectSteps") || len(e.posted("SessionStart")) != 0 {
		t.Errorf("SessionStart of a subagent: out %q, events %v", out, e.posted("SessionStart"))
	}
	// A conversation Antigravity says was started by another is one too, even
	// before its first PreInvocation binds it.
	home := t.TempDir()
	harnessHomeFn = func() (string, error) { return home, nil }
	brain := filepath.Join(home, ".gemini", "antigravity", "brain")
	seedConversationSummary(t, brain, "sub-2", "parent")
	out = e.run(harness.KindEvent, map[string]any{"conversationId": "sub-2", "hookEventName": "SessionStart", "cwd": "/tmp"}, false)
	if strings.Contains(out, "injectSteps") || len(e.posted("SessionStart")) != 0 {
		t.Errorf("SessionStart of a summarized subagent: out %q, events %v", out, e.posted("SessionStart"))
	}
	// A main conversation still starts a session.
	e.run(harness.KindEvent, map[string]any{"conversationId": "main-1", "hookEventName": "SessionStart", "cwd": "/tmp"}, false)
	if len(e.posted("SessionStart")) != 1 {
		t.Errorf("main SessionStart events = %v", e.posted("SessionStart"))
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
