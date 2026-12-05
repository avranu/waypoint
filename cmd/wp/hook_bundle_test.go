package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
)

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// TestHookBundleDeliversMidTurnAndEliminatesStopReprompt reproduces the
// concrete WP-1869 bug end-to-end against a real Waypoint server: while a
// session is active, a request is decided; the agent's next PostToolUse hook
// bundles the full decision context into additionalContext and acks it, so the
// subsequent Stop hook does NOT re-prompt the session.
func TestHookBundleDeliversMidTurnAndEliminatesStopReprompt(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	s := newSessionEnv(t)
	s.hook(in("sess-1", "SessionStart", s.repo, map[string]any{"source": "startup"}))
	s.hook(in("sess-1", "UserPromptSubmit", s.repo, map[string]any{"prompt": "run the backend tests"}))

	s.asAgent()
	out := s.wp("request", "todo", "Allow the edit: Cloudflare tick", "-d", "Add step kind 'check' in stepgate.py so Cloudflare clicks never wait.")
	if !strings.Contains(out, "R-1") {
		t.Fatalf("create request: %s", out)
	}
	page, err := s.svc.ListRequests(context.Background(), s.me, core.RequestQuery{})
	if err != nil || len(page.Requests) != 1 {
		t.Fatalf("list requests: %+v %v", page, err)
	}
	if _, err := s.svc.DecideRequest(context.Background(), s.me, page.Requests[0].Ref, core.RequestDecision{
		Decision: "done",
		Note:     "yes, approved.",
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate a quiet period (e.g., waiting for a background command > bundlePollEvery)
	// before the agent runs a single command in the active turn.
	now = now.Add(bundlePollEvery + time.Second)

	c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	var hookOut bytes.Buffer
	payload, _ := json.Marshal(map[string]any{
		"session_id":      "sess-1",
		"hook_event_name": "PostToolUse",
		"tool_name":       "Bash",
		"cwd":             s.repo,
		"tool_input":      map[string]any{"command": "pytest -q"},
	})
	hookClaudeBurn(c, bytes.NewReader(payload), &hookOut)

	var resp struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(hookOut.Bytes(), &resp); err != nil {
		t.Fatalf("PostToolUse output invalid JSON: %q (%v)", hookOut.String(), err)
	}
	ctxText := resp.HookSpecificOutput.AdditionalContext
	for _, want := range []string{
		"Allow the edit: Cloudflare tick",
		"yes, approved.",
		"Details: Add step kind 'check' in stepgate.py",
	} {
		if !strings.Contains(ctxText, want) {
			t.Errorf("PostToolUse additionalContext missing %q:\n%s", want, ctxText)
		}
	}

	// Because the decision was bundled and acked mid-turn, Stop must NOT re-prompt.
	stopOut := s.hook(in("sess-1", "Stop", s.repo, map[string]any{
		"last_assistant_message": "Tests finished; moving on.",
	}))
	if stopOut != "" {
		t.Fatalf("Stop re-prompted after mid-turn bundle delivery: %q", stopOut)
	}
}

func TestHookBundlePulseHintAndRateLimiting(t *testing.T) {
	now := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	var calls atomic.Int32
	var acks atomic.Int32
	var body atomic.Value
	body.Store(`{}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/bundle":
			calls.Add(1)
			_, _ = w.Write([]byte(body.Load().(string)))
		case "/api/v1/sessions/bundle/ack":
			acks.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/sessions/pulse":
			_, _ = w.Write([]byte(`{"pause":null,"guard":null,"pending":["sess-1"]}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_AGENT", "anthropic/claude-opus-5-5")

	c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	runTool := func() string {
		var out bytes.Buffer
		b, _ := json.Marshal(map[string]any{
			"session_id":      "sess-1",
			"hook_event_name": "PostToolUse",
			"tool_name":       "Read",
			"cwd":             "/tmp",
		})
		hookClaudeBurn(c, bytes.NewReader(b), &out)
		return out.String()
	}

	// First call checks once; rapid subsequent calls within bundlePollEvery make 0 HTTP calls.
	_ = runTool()
	_ = runTool()
	_ = runTool()
	if got := calls.Load(); got != 1 {
		t.Fatalf("rapid tool calls made %d bundle fetches, want 1", got)
	}

	// A pulse returning pending:["sess-1"] forces an immediate fetch on the very
	// next tool call, even inside bundlePollEvery.
	body.Store(`{"request_ids":[7],"text":"Waypoint: a request you filed was decided."}`)
	if !c.pulse() {
		t.Fatal("pulse failed")
	}
	gotOut := runTool()
	if !strings.Contains(gotOut, "a request you filed was decided") {
		t.Fatalf("pulse-hinted tool call missed bundle: %q", gotOut)
	}
	if calls.Load() != 2 || acks.Load() != 1 {
		t.Fatalf("calls=%d acks=%d, want 2 and 1", calls.Load(), acks.Load())
	}
}

func TestHookBundleSkipsSubagentsBackgroundBashAndRespectsWriteFailure(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	var calls atomic.Int32
	var acks atomic.Int32
	var status atomic.Int32
	status.Store(http.StatusOK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/bundle":
			calls.Add(1)
			w.WriteHeader(int(status.Load()))
			if status.Load() == http.StatusOK {
				_, _ = w.Write([]byte(`{"request_ids":[9],"text":"Bundled answer"}`))
			}
		case "/api/v1/sessions/bundle/ack":
			acks.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_AGENT", "anthropic/claude-opus-5-5")

	c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Subagent PostToolUse must not touch parent's bundle.
	subIn, _ := json.Marshal(map[string]any{
		"session_id":      "sess-1",
		"agent_id":        "sub-1",
		"hook_event_name": "PostToolUse",
		"tool_name":       "Read",
		"cwd":             "/tmp",
	})
	var out bytes.Buffer
	hookClaudeBurn(c, bytes.NewReader(subIn), &out)
	if calls.Load() != 0 || out.Len() != 0 {
		t.Fatalf("subagent fetched bundle: calls=%d out=%q", calls.Load(), out.String())
	}

	// 2. Backgrounded Bash must delegate to evalHookWait (avoiding parallel double-delivery).
	bgIn, _ := json.Marshal(bashCall("make check", true))
	hookClaudeBurn(c, bytes.NewReader(bgIn), &out)
	if calls.Load() != 0 || out.Len() != 0 {
		t.Fatalf("background Bash fetched bundle in burn hook: calls=%d out=%q", calls.Load(), out.String())
	}

	// 3. Stdout write failure must NOT ack (at-least-once delivery).
	fgIn, _ := json.Marshal(bashCall("echo hi", false))
	hookClaudeBurn(c, bytes.NewReader(fgIn), failingWriter{})
	if calls.Load() != 1 || acks.Load() != 0 {
		t.Fatalf("failed stdout write acked bundle: calls=%d acks=%d", calls.Load(), acks.Load())
	}

	// 4. Older server returning 404 fails open silently.
	now = now.Add(bundlePollEvery + time.Second)
	status.Store(http.StatusNotFound)
	hookClaudeBurn(c, bytes.NewReader(fgIn), &out)
	if out.Len() != 0 || acks.Load() != 0 {
		t.Fatalf("404 did not fail open: out=%q acks=%d", out.String(), acks.Load())
	}
}

func TestHookBundleAntigravityPostToolAndPreInvocation(t *testing.T) {
	now := time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	var acks atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/bundle":
			_, _ = w.Write([]byte(`{"message_ids":[5],"text":"Waypoint's babysitter: PR #5 merged."}`))
		case "/api/v1/sessions/bundle/ack":
			acks.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/sessions/hook":
			_, _ = w.Write([]byte(`{"session":1}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")

	c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	adapter := harness.ByName("antigravity")

	// Start turn with PreInvocation (marks bundle checked).
	pre1, _ := json.Marshal(map[string]any{
		"conversationId":  "conv-1",
		"hookEventName":   "PreInvocation",
		"cwd":             "/tmp",
		"lastUserInput":   "check status",
		"invocationNum":   1,
		"initialNumSteps": 1,
	})
	var out1 bytes.Buffer
	hookRun(c, adapter, harness.KindPreInvocation, bytes.NewReader(pre1), &out1, false)

	// After bundlePollEvery, Antigravity PostToolUse does NOT prematurely ack
	// into DeferredNotes (avoiding eviction/DeferredStop drops); instead the
	// very next PreInvocation fetches directly, emits injectSteps, and acks
	// only once stdout write succeeds.
	now = now.Add(bundlePollEvery + time.Second)
	postIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-1",
		"hookEventName":  "PostToolUse",
		"cwd":            "/tmp",
		"toolCall":       map[string]any{"id": "t1", "name": "read_file", "args": map[string]any{}},
	})
	var postOut bytes.Buffer
	hookRun(c, adapter, harness.KindPostTool, bytes.NewReader(postIn), &postOut, false)
	if strings.TrimSpace(postOut.String()) != "{}" {
		t.Fatalf("antigravity PostToolUse must output {}, got %q", postOut.String())
	}
	if acks.Load() != 0 {
		t.Fatalf("antigravity PostToolUse should not ack prematurely, got %d", acks.Load())
	}

	// Next PreInvocation fetches, injects via injectSteps, and acks after write.
	pre2, _ := json.Marshal(map[string]any{
		"conversationId":  "conv-1",
		"hookEventName":   "PreInvocation",
		"cwd":             "/tmp",
		"lastUserInput":   "check status",
		"invocationNum":   2,
		"initialNumSteps": 1,
	})
	var out2 bytes.Buffer
	hookRun(c, adapter, harness.KindPreInvocation, bytes.NewReader(pre2), &out2, false)
	if !strings.Contains(out2.String(), "PR #5 merged.") {
		t.Fatalf("antigravity PreInvocation missed bundle: %q", out2.String())
	}
	if acks.Load() != 1 {
		t.Fatalf("antigravity PreInvocation ack = %d, want 1", acks.Load())
	}
}

func TestHookWaitSubagentDoesNotStealParentBundleAndSendsWithMessages(t *testing.T) {
	var outstandingCalls atomic.Int32
	var toldCalls atomic.Int32
	var sawWithMessages atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/outstanding":
			outstandingCalls.Add(1)
			var in struct {
				WithMessages bool `json:"with_messages"`
			}
			if json.NewDecoder(r.Body).Decode(&in) == nil && in.WithMessages {
				sawWithMessages.Store(true)
			}
			_, _ = w.Write([]byte(`{"message_ids":[42],"lines":"Waypoint's babysitter (for your information): PR #42 merged."}`))
		case "/api/v1/sessions/outstanding/told":
			toldCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_AGENT", "anthropic/claude-opus-5-5")
	t.Setenv("WAYPOINT_SLOT_DIR", t.TempDir())

	c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}

	// Subagent background Bash must NOT call /outstanding or steal parent messages.
	subCall := bashCall("make check", true)
	subCall["agent_id"] = "sub-1"
	subBytes, _ := json.Marshal(subCall)
	var subOut bytes.Buffer
	hookClaudeWait(c, bytes.NewReader(subBytes), &subOut)
	if outstandingCalls.Load() != 0 || toldCalls.Load() != 0 || subOut.Len() != 0 {
		t.Fatalf("subagent wait stole parent items: calls=%d told=%d out=%q", outstandingCalls.Load(), toldCalls.Load(), subOut.String())
	}

	// Main thread background Bash sends with_messages:true and uses the Updates heading for message-only bundles.
	mainBytes, _ := json.Marshal(bashCall("make check", true))
	var mainOut bytes.Buffer
	hookClaudeWait(c, bytes.NewReader(mainBytes), &mainOut)
	if !sawWithMessages.Load() || toldCalls.Load() != 1 {
		t.Fatalf("main wait with_messages=%v told=%d", sawWithMessages.Load(), toldCalls.Load())
	}
	if !strings.Contains(mainOut.String(), "Updates from Waypoint while it runs:") {
		t.Fatalf("expected neutral Updates heading for message-only wait, got %q", mainOut.String())
	}
}

func TestHookBundleRespectsCombinedContextBudget(t *testing.T) {
	now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	var gotRoom atomic.Int64
	var acks atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/bundle":
			var in struct {
				Room int `json:"room"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			gotRoom.Store(int64(in.Room))
			// Return a response exceeding remaining maxSessionContext to verify defensive drop.
			_, _ = w.Write([]byte(`{"request_ids":[3],"text":"` + strings.Repeat("z", 5000) + `"}`))
		case "/api/v1/sessions/bundle/ack":
			acks.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_AGENT", "anthropic/claude-opus-5-5")

	c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	in := hookEventInput{SessionID: "sess-1", HookEventName: harness.EventPostToolUse, ToolName: harness.ToolRead}

	// Existing 6000 bytes leaves room = 9000 - 6000 - 2 = 2998; oversized 5000-byte reply must NOT be returned or acked.
	txt, ack := evalHookBundle(c, in, 6000)
	if gotRoom.Load() != 2998 {
		t.Fatalf("requested room = %d, want 2998", gotRoom.Load())
	}
	if txt != "" || ack != nil || acks.Load() != 0 {
		t.Fatalf("oversized combined context was not dropped: len=%d ack=%v acks=%d", len(txt), ack != nil, acks.Load())
	}

	// Existing 8900 bytes leaves < bundleMinRoom, so no HTTP call is made at all.
	now = now.Add(bundlePollEvery + time.Second)
	gotRoom.Store(0)
	txt2, ack2 := evalHookBundle(c, in, 8900)
	if gotRoom.Load() != 0 || txt2 != "" || ack2 != nil {
		t.Fatalf("expected skip when remaining room < bundleMinRoom, got room=%d len=%d", gotRoom.Load(), len(txt2))
	}
}
