package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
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
	var toldMu sync.Mutex
	var toldMessages []int64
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
			var in struct {
				Messages []int64 `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Errorf("decode /told: %v", err)
			}
			toldMu.Lock()
			toldMessages = in.Messages
			toldMu.Unlock()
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

	// Main thread background Bash sends with_messages:true, uses the Updates heading,
	// and sends messages:[42] to /outstanding/told.
	mainBytes, _ := json.Marshal(bashCall("make check", true))
	var mainOut bytes.Buffer
	hookClaudeWait(c, bytes.NewReader(mainBytes), &mainOut)
	if !sawWithMessages.Load() || toldCalls.Load() != 1 {
		t.Fatalf("main wait with_messages=%v told=%d", sawWithMessages.Load(), toldCalls.Load())
	}
	toldMu.Lock()
	gotToldMsgs := slices.Clone(toldMessages)
	toldMu.Unlock()
	if !slices.Equal(gotToldMsgs, []int64{42}) {
		t.Fatalf("/outstanding/told messages = %v, want [42]", gotToldMsgs)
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

func TestHookWaitAntigravitySkipsServerOutstanding(t *testing.T) {
	var serverHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_SLOT_DIR", t.TempDir())

	c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	adapter := harness.ByName("antigravity")
	postIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-bg",
		"hookEventName":  "PostToolUse",
		"cwd":            "/tmp",
		"toolCall": map[string]any{
			"id":   "t1",
			"name": "run_command",
			"args": map[string]any{"CommandLine": "make check", "WaitMsBeforeAsync": 500},
		},
		"toolResponse": map[string]any{"backgroundTaskId": "bg-1"},
	})
	var out bytes.Buffer
	hookRun(c, adapter, harness.KindPostTool, bytes.NewReader(postIn), &out, false)
	if serverHits.Load() != 0 {
		t.Fatalf("antigravity PostToolUse hit server %d times, want 0 (must wait for PreInvocation)", serverHits.Load())
	}
	if notes := c.loadState().DeferredNotes["conv-bg"]; len(notes) != 0 {
		t.Fatalf("antigravity wait hook queued server notes into DeferredNotes: %v", notes)
	}
}

func TestHookEventBundlePendingArmsImmediateNextToolFetch(t *testing.T) {
	now := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	var hookPending atomic.Bool
	var bundleCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/hook":
			if hookPending.Load() {
				_, _ = w.Write([]byte(`{"session":1,"bundle_pending":true}`))
			} else {
				_, _ = w.Write([]byte(`{"session":1}`))
			}
		case "/api/v1/sessions/bundle":
			bundleCalls.Add(1)
			_, _ = w.Write([]byte(`{"message_ids":[8],"text":"Standalone audit #8 finished."}`))
		case "/api/v1/sessions/bundle/ack":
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

	// 1. UserPromptSubmit with bundle_pending:false marks checked, so an immediate tool call skips fetch.
	hookPending.Store(false)
	evalHookEvent(c, hookEventInput{SessionID: "sess-1", HookEventName: harness.EventUserPromptSubmit, Cwd: "/tmp", Prompt: "go"}, false)
	var out1 bytes.Buffer
	toolIn, _ := json.Marshal(map[string]any{"session_id": "sess-1", "hook_event_name": "PostToolUse", "tool_name": "Read", "cwd": "/tmp"})
	hookClaudeBurn(c, bytes.NewReader(toolIn), &out1)
	if bundleCalls.Load() != 0 {
		t.Fatalf("clean prompt did not suppress immediate bundle fetch: calls=%d", bundleCalls.Load())
	}

	// 2. UserPromptSubmit with bundle_pending:true arms Pending so the immediate tool call fetches right away.
	hookPending.Store(true)
	evalHookEvent(c, hookEventInput{SessionID: "sess-1", HookEventName: harness.EventUserPromptSubmit, Cwd: "/tmp", Prompt: "go 2"}, false)
	var out2 bytes.Buffer
	hookClaudeBurn(c, bytes.NewReader(toolIn), &out2)
	if bundleCalls.Load() != 1 || !strings.Contains(out2.String(), "Standalone audit #8 finished.") {
		t.Fatalf("bundle_pending=true did not trigger immediate fetch: calls=%d out=%q", bundleCalls.Load(), out2.String())
	}
}

func TestHookBundleTransientErrorRearmsShortRetryAndCountsDrops(t *testing.T) {
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	var bundleStatus atomic.Int32
	var bundleBody atomic.Value
	var ackStatus atomic.Int32
	var bundleCalls atomic.Int32
	var toldCalls atomic.Int32
	bundleStatus.Store(http.StatusInternalServerError)
	bundleBody.Store(`{"message_ids":[5],"text":"Recovered bundle"}`)
	ackStatus.Store(http.StatusInternalServerError)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/bundle":
			bundleCalls.Add(1)
			st := int(bundleStatus.Load())
			w.WriteHeader(st)
			if st == http.StatusOK {
				_, _ = w.Write([]byte(bundleBody.Load().(string)))
			}
		case "/api/v1/sessions/bundle/ack":
			w.WriteHeader(int(ackStatus.Load()))
		case "/api/v1/sessions/outstanding":
			_, _ = w.Write([]byte(`{"request_ids":[7],"lines":"Decision ready"}`))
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
	in := hookEventInput{SessionID: "sess-1", HookEventName: harness.EventPostToolUse, ToolName: harness.ToolRead}

	// Arm Pending, then hit transient 500: records bundle_error and schedules short retry (bundleRetryAfter).
	c.markBundlePending("sess-1")
	if txt, _ := evalHookBundle(c, in, 0); txt != "" {
		t.Fatalf("500 returned text: %q", txt)
	}
	if bundleCalls.Load() != 1 {
		t.Fatalf("calls after 500 = %d, want 1", bundleCalls.Load())
	}

	// Still inside bundleRetryAfter: does not hammer server.
	now = now.Add(bundleRetryAfter - time.Second)
	if txt, _ := evalHookBundle(c, in, 0); txt != "" || bundleCalls.Load() != 1 {
		t.Fatalf("retried before bundleRetryAfter: calls=%d", bundleCalls.Load())
	}

	// Past bundleRetryAfter (still well under bundlePollEvery): retries and succeeds; ack 500 counts bundle_ack_error.
	bundleStatus.Store(http.StatusOK)
	now = now.Add(time.Second + time.Millisecond)
	txt, ack := evalHookBundle(c, in, 0)
	if txt != "Recovered bundle" || ack == nil {
		t.Fatalf("expected recovery after bundleRetryAfter, got txt=%q ack=%v", txt, ack != nil)
	}
	ack()

	// Invalid JSON counts bundle_decode.
	bundleBody.Store(`{bad-json`)
	now = now.Add(bundlePollEvery + time.Second)
	_, _ = evalHookBundle(c, in, 0)

	// Oversized reply counts bundle_oversize.
	bundleBody.Store(`{"request_ids":[1],"text":"` + strings.Repeat("x", maxSessionContext+50) + `"}`)
	now = now.Add(bundlePollEvery + time.Second)
	_, _ = evalHookBundle(c, in, 0)

	drops := c.loadState().Drops
	for _, reason := range []string{"bundle_error", "bundle_ack_error", "bundle_decode", "bundle_oversize"} {
		key := reason + "/PostToolUse"
		if drops[key] < 1 {
			t.Errorf("expected hook drop %q >= 1, got drops=%+v", key, drops)
		}
	}

	// Wait hook with remaining budget below waitToldMin emits lines but skips /told.
	prevMin := waitToldMin
	waitToldMin = time.Duration(hookWaitTimeout) * time.Second
	t.Cleanup(func() { waitToldMin = prevMin })
	now = now.Add(bundlePollEvery + time.Second)
	bgBytes, _ := json.Marshal(bashCall("make check", true))
	var waitOut bytes.Buffer
	hookClaudeWait(c, bytes.NewReader(bgBytes), &waitOut)
	if !strings.Contains(waitOut.String(), "Decision ready") {
		t.Fatalf("wait hook missed lines: %q", waitOut.String())
	}
	if toldCalls.Load() != 0 {
		t.Fatalf("wait hook called /told with elapsed budget: calls=%d", toldCalls.Load())
	}
}

func TestHookWaitParallelWithBurnSendsFindingsOnly(t *testing.T) {
	now := time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	ackEntered := make(chan struct{})
	releaseAck := make(chan struct{})
	var sawFindingsOnly atomic.Bool
	var sawWithMessages atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/bundle":
			_, _ = w.Write([]byte(`{"request_ids":[7],"text":"Decision for R-7"}`))
		case "/api/v1/sessions/bundle/ack":
			close(ackEntered)
			<-releaseAck
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/sessions/outstanding":
			var in struct {
				WithMessages bool `json:"with_messages"`
				FindingsOnly bool `json:"findings_only"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.FindingsOnly {
				sawFindingsOnly.Store(true)
				_, _ = w.Write([]byte(`{}`))
			} else {
				sawWithMessages.Store(in.WithMessages)
				_, _ = w.Write([]byte(`{"request_ids":[7],"lines":"Decision for R-7"}`))
			}
		case "/api/v1/sessions/outstanding/told":
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_AGENT", "anthropic/claude-opus-5-5")
	t.Setenv("WAYPOINT_SLOT_DIR", t.TempDir())

	cBurn, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	cWait, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}

	var burnOut bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		readIn, _ := json.Marshal(map[string]any{
			"session_id":      "sess-1",
			"hook_event_name": "PostToolUse",
			"tool_name":       "Read",
			"cwd":             "/tmp",
		})
		hookClaudeBurn(cBurn, bytes.NewReader(readIn), &burnOut)
	}()

	// Wait until claude-burn has claimed and printed, while /bundle/ack is still in flight.
	<-ackEntered
	var waitOut bytes.Buffer
	bgIn, _ := json.Marshal(bashCall("make check", true))
	hookClaudeWait(cWait, bytes.NewReader(bgIn), &waitOut)
	close(releaseAck)
	wg.Wait()

	if !strings.Contains(burnOut.String(), "Decision for R-7") {
		t.Fatalf("burn hook missed decision: %q", burnOut.String())
	}
	if !sawFindingsOnly.Load() || sawWithMessages.Load() {
		t.Fatalf("parallel wait hook findings_only=%v with_messages=%v, want true/false", sawFindingsOnly.Load(), sawWithMessages.Load())
	}
	if strings.Contains(waitOut.String(), "Decision for R-7") {
		t.Fatalf("parallel wait hook duplicated decision already claimed by burn hook: %q", waitOut.String())
	}
}

func TestHookBundleCacheConcurrentClaimAndPulse(t *testing.T) {
	now := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	dir := t.TempDir()
	t.Setenv("WAYPOINT_CONFIG_DIR", dir)

	// 16 concurrent hooks racing to claim an unclaimed session: exactly 1 must win.
	const workers = 16
	var claimed atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := &cli{dir: dir}
			<-start
			if ok, _, _ := c.claimBundleCheck("sess-race"); ok {
				claimed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := claimed.Load(); got != 1 {
		t.Fatalf("concurrent initial claims = %d, want 1", got)
	}

	// Interleave noteBundlePulse and claimBundleCheck concurrently under -race.
	var wg2 sync.WaitGroup
	for i := range workers {
		wg2.Add(1)
		go func(i int) {
			defer wg2.Done()
			c := &cli{dir: dir}
			if i%2 == 0 {
				c.noteBundlePulse([]string{"sess-race"}, []string{"sess-race"}, now)
			} else {
				_, _, _ = c.claimBundleCheck("sess-race")
			}
		}(i)
	}
	wg2.Wait()

	// Cache file must decode cleanly with a valid entry, and subsequent deterministic
	// state transitions (pending pulse -> claim) must reflect exact values.
	var cache bundleCache
	if err := readJSON((&cli{dir: dir}).bundlePath(), &cache); err != nil {
		t.Fatalf("corrupted bundle cache after concurrent access: %v", err)
	}
	e := cache.Sessions["sess-race"]
	if e == nil || e.Updated.IsZero() {
		t.Fatalf("expected populated bundle entry after race, got %+v", e)
	}
	c := &cli{dir: dir}
	c.noteBundlePulse([]string{"sess-race"}, []string{"sess-race"}, now)
	if ok, wasPending, _ := c.claimBundleCheck("sess-race"); !ok || !wasPending {
		t.Fatalf("post-race claim after pending pulse = (%v, %v), want (true, true)", ok, wasPending)
	}
}

func TestHookBundleCachePruningAndExactBoundary(t *testing.T) {
	now := time.Date(2026, 12, 5, 19, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	c := &cli{dir: t.TempDir()}
	staleTime := now.Add(-(bundleEntryMaxAge + time.Minute))
	raw, _ := json.Marshal(map[string]any{
		"sessions": map[string]any{
			"nil-entry":     nil,
			"stale-pending": map[string]any{"updated": staleTime, "pending": true},
			"fresh-sess":    map[string]any{"checked": now, "updated": now, "pending": false},
		},
	})
	if err := os.WriteFile(c.bundlePath(), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Exact boundary: bundlePollEvery - 1ns must NOT claim; exact bundlePollEvery MUST claim.
	now = now.Add(bundlePollEvery - time.Nanosecond)
	if ok, _, _ := c.claimBundleCheck("fresh-sess"); ok {
		t.Fatalf("claimed 1ns before bundlePollEvery")
	}
	var cache bundleCache
	if err := readJSON(c.bundlePath(), &cache); err != nil {
		t.Fatal(err)
	}
	if _, exists := cache.Sessions["nil-entry"]; exists {
		t.Errorf("nil entry was not pruned")
	}
	if _, exists := cache.Sessions["stale-pending"]; exists {
		t.Errorf("expired pending entry was not pruned")
	}

	now = now.Add(time.Nanosecond)
	if ok, _, _ := c.claimBundleCheck("fresh-sess"); !ok {
		t.Fatalf("did not claim at exact bundlePollEvery boundary")
	}
}

func TestHookBundleAntigravityPreInvocationSkipsSubagent(t *testing.T) {
	now := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	var bundleCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/sessions/bundle" {
			bundleCalls.Add(1)
			_, _ = w.Write([]byte(`{"request_ids":[1],"text":"Parent secret"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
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
	subPrompt := "Research internal/core/requests.go for WP-1869"
	c.noteSubagentPrompts([]string{subPrompt})

	for _, inv := range []int{1, 2} {
		pre, _ := json.Marshal(map[string]any{
			"conversationId":  "sub-conv",
			"hookEventName":   "PreInvocation",
			"cwd":             "/tmp",
			"lastUserInput":   subPrompt,
			"invocationNum":   inv,
			"initialNumSteps": 1,
		})
		var out bytes.Buffer
		hookRun(c, adapter, harness.KindPreInvocation, bytes.NewReader(pre), &out, false)
		if strings.Contains(out.String(), "Parent secret") {
			t.Fatalf("subagent PreInvocation #%d leaked parent bundle: %q", inv, out.String())
		}
	}
	if bundleCalls.Load() != 0 {
		t.Fatalf("subagent PreInvocation fetched parent bundle %d times, want 0", bundleCalls.Load())
	}
}

func TestGuardStoppedStopPreservesDecisionsAndPassiveNews(t *testing.T) {
	s := newSessionEnv(t)
	s.hook(in("sess-1", "SessionStart", s.repo, map[string]any{"source": "startup"}))
	s.hook(in("sess-1", "UserPromptSubmit", s.repo, map[string]any{"prompt": "start work"}))

	s.asAgent()
	if out := s.wp("request", "todo", "Waking approval"); !strings.Contains(out, "R-1") {
		t.Fatalf("create waking request: %s", out)
	}
	if out := s.wp("request", "todo", "Non-waking FYI", "--followup", "never"); !strings.Contains(out, "R-2") {
		t.Fatalf("create non-waking request: %s", out)
	}
	page, err := s.svc.ListRequests(context.Background(), s.me, core.RequestQuery{})
	if err != nil || len(page.Requests) != 2 {
		t.Fatalf("list requests: %+v %v", page, err)
	}
	for _, req := range page.Requests {
		if _, err := s.svc.DecideRequest(context.Background(), s.me, req.Ref, core.RequestDecision{Decision: "done", Note: "done"}); err != nil {
			t.Fatal(err)
		}
	}

	// Arm a local quota-guard stop on sess-1 so Stop holds the session stopped.
	c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c.withBurnState("sess-1", func(st *burnState) bool {
		st.Guard = &guardLocal{Stopped: "hours", AutoAt: now.Add(-20 * time.Hour), Told: map[string]float64{"hours": 0}}
		return true
	})
	if c.guardStopped("sess-1") != "hours" {
		t.Fatalf("guard stop was not armed")
	}

	// Stop hook sees guardStopped: emits only the quota-guard SystemMessage, does NOT continue,
	// and sends guard_stopped:true so the server leaves BOTH waking and non-waking decisions undelivered.
	stopRep, _ := evalHookEvent(c, hookEventInput{
		SessionID:     "sess-1",
		HookEventName: harness.EventStop,
		Cwd:           s.repo,
		LastMessage:   "done",
	}, false)
	if stopRep.Decision != "" || !strings.Contains(stopRep.SystemMessage, "Quota guard:") {
		t.Fatalf("unexpected guard-stopped Stop reply: %+v", stopRep)
	}

	// Next typed UserPromptSubmit lifts the guard stop and receives BOTH decisions intact.
	promptRep, _ := evalHookEvent(c, hookEventInput{
		SessionID:     "sess-1",
		HookEventName: harness.EventUserPromptSubmit,
		Cwd:           s.repo,
		Prompt:        "carrying on",
	}, false)
	for _, want := range []string{"Waking approval", "Non-waking FYI"} {
		if !strings.Contains(promptRep.Context, want) {
			t.Errorf("UserPromptSubmit after guard-stopped Stop missed %q:\n%s", want, promptRep.Context)
		}
	}
}

func TestHookWaitDeliversDecisionsWithinPollWindowUnlessBurnInFlight(t *testing.T) {
	now := time.Date(2026, 12, 5, 21, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	var sawWithMessages atomic.Bool
	var sawFindingsOnly atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/bundle":
			_, _ = w.Write([]byte(`{}`))
		case "/api/v1/sessions/outstanding":
			var in struct {
				WithMessages bool `json:"with_messages"`
				FindingsOnly bool `json:"findings_only"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			sawWithMessages.Store(in.WithMessages)
			sawFindingsOnly.Store(in.FindingsOnly)
			_, _ = w.Write([]byte(`{"request_ids":[11],"lines":"Decision for R-11 ready."}`))
		case "/api/v1/sessions/outstanding/told":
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

	// 1. A foreground Read finishes (claims bundle and clears InFlight).
	readIn, _ := json.Marshal(map[string]any{"session_id": "sess-1", "hook_event_name": "PostToolUse", "tool_name": "Read", "cwd": "/tmp"})
	var readOut bytes.Buffer
	hookClaudeBurn(c, bytes.NewReader(readIn), &readOut)

	// 2. Five seconds later (inside bundlePollEvery), a background Bash starts:
	// because no foreground bundle is currently in flight, wait hook must ask for
	// with_messages:true (not findings_only) and deliver the newly decided request.
	now = now.Add(5 * time.Second)
	bgIn, _ := json.Marshal(bashCall("make check", true))
	var waitOut bytes.Buffer
	hookClaudeWait(c, bytes.NewReader(bgIn), &waitOut)
	if !sawWithMessages.Load() || sawFindingsOnly.Load() {
		t.Fatalf("sequential wait within 15s: with_messages=%v findings_only=%v, want true/false", sawWithMessages.Load(), sawFindingsOnly.Load())
	}
	if !strings.Contains(waitOut.String(), "Decision for R-11 ready.") {
		t.Fatalf("wait hook missed decision within 15s window: %q", waitOut.String())
	}
}

func TestHookWaitAntigravityDeliversFindingsOnNextPreInvocation(t *testing.T) {
	now := time.Date(2026, 12, 5, 22, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	var postToolHits atomic.Int32
	var outstandingHits atomic.Int32
	var toldMu sync.Mutex
	var toldFindings []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/hook":
			_, _ = w.Write([]byte(`{"session":1}`))
		case "/api/v1/sessions/outstanding":
			outstandingHits.Add(1)
			_, _ = w.Write([]byte(`{"audit":12,"findings":["12.1"],"lines":"- 1 finding still to do in audit #12\n### 12.1 [high] Fix race"}`))
		case "/api/v1/sessions/outstanding/told":
			var in struct {
				Findings []string `json:"findings"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			toldMu.Lock()
			toldFindings = in.Findings
			toldMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			postToolHits.Add(1)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_SLOT_DIR", t.TempDir())

	c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	adapter := harness.ByName("antigravity")

	// Start turn (marks bundle checked).
	pre1, _ := json.Marshal(map[string]any{
		"conversationId": "conv-ag", "hookEventName": "PreInvocation", "cwd": "/tmp",
		"lastUserInput": "ship it", "invocationNum": 1, "initialNumSteps": 1,
	})
	hookRun(c, adapter, harness.KindPreInvocation, bytes.NewReader(pre1), &bytes.Buffer{}, false)

	// Background run_command PostToolUse: zero server calls on PostToolUse, arms WantFindings.
	postIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-ag", "hookEventName": "PostToolUse", "cwd": "/tmp",
		"toolCall":     map[string]any{"id": "t1", "name": "run_command", "args": map[string]any{"CommandLine": "make check", "WaitMsBeforeAsync": 500}},
		"toolResponse": map[string]any{"backgroundTaskId": "bg-1"},
	})
	hookRun(c, adapter, harness.KindPostTool, bytes.NewReader(postIn), &bytes.Buffer{}, false)
	if outstandingHits.Load() != 0 {
		t.Fatalf("antigravity PostToolUse should not hit /outstanding, got %d", outstandingHits.Load())
	}

	// Immediate next PreInvocation (0s elapsed, inside 15s throttle) fetches /outstanding,
	// injects findings via injectSteps, and acks /outstanding/told with findings:["12.1"].
	pre2, _ := json.Marshal(map[string]any{
		"conversationId": "conv-ag", "hookEventName": "PreInvocation", "cwd": "/tmp",
		"lastUserInput": "ship it", "invocationNum": 2, "initialNumSteps": 1,
	})
	var out2 bytes.Buffer
	hookRun(c, adapter, harness.KindPreInvocation, bytes.NewReader(pre2), &out2, false)
	if outstandingHits.Load() != 1 || !strings.Contains(out2.String(), "12.1 [high] Fix race") {
		t.Fatalf("antigravity PreInvocation missed findings: hits=%d out=%q", outstandingHits.Load(), out2.String())
	}
	toldMu.Lock()
	gotFindings := slices.Clone(toldFindings)
	toldMu.Unlock()
	if !slices.Equal(gotFindings, []string{"12.1"}) {
		t.Fatalf("/outstanding/told findings = %v, want [12.1]", gotFindings)
	}
}

func TestHookBundleAndWaitSkipWhenGuardStopped(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"request_ids":[1],"text":"Should not deliver","lines":"Should not deliver"}`))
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
	now := time.Now()
	c.withBurnState("sess-1", func(st *burnState) bool {
		st.Guard = &guardLocal{Stopped: "hours", AutoAt: now.Add(-20 * time.Hour), Told: map[string]float64{"hours": 0}}
		return true
	})

	if txt, ack := evalHookBundle(c, hookEventInput{SessionID: "sess-1", HookEventName: harness.EventPostToolUse, ToolName: harness.ToolRead}, 0); txt != "" || ack != nil {
		t.Fatalf("guard-stopped evalHookBundle returned %q", txt)
	}
	bgIn, _ := json.Marshal(bashCall("make check", true))
	var waitOut bytes.Buffer
	hookClaudeWait(c, bytes.NewReader(bgIn), &waitOut)
	if waitOut.Len() != 0 || hits.Load() != 0 {
		t.Fatalf("guard-stopped hooks hit server: hits=%d out=%q", hits.Load(), waitOut.String())
	}
}

func TestHookBundlePulsePreservesInFlightPendingAndClearsStalePending(t *testing.T) {
	now := time.Date(2026, 12, 5, 23, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	c := &cli{dir: t.TempDir()}

	// 1. Clean pulse started AFTER markBundlePending clears the stale Pending hint.
	c.markBundlePending("sess-1")
	now = now.Add(time.Second)
	pulseStart := now
	c.noteBundlePulse([]string{"sess-1"}, []string{}, pulseStart)
	if claimed, _, _ := c.claimBundleCheck("sess-1"); claimed {
		t.Fatalf("clean pulse did not clear stale Pending hint")
	}

	// 2. Clean pulse started BEFORE markBundlePending (in-flight pulse) must preserve Pending.
	inFlightStart := now
	now = now.Add(500 * time.Millisecond)
	c.markBundlePending("sess-1")
	now = now.Add(500 * time.Millisecond)
	c.noteBundlePulse([]string{"sess-1"}, []string{}, inFlightStart)
	if claimed, wasPending, _ := c.claimBundleCheck("sess-1"); !claimed || !wasPending {
		t.Fatalf("in-flight clean pulse clobbered Pending armed during call: claimed=%v wasPending=%v", claimed, wasPending)
	}
}

// A WantFindings retry survives consecutive /outstanding failures: the first
// (Pending) failure retries soon, later ones keep the hint at normal cadence.
func TestHookBundleOutstandingFailuresKeepWantFindings(t *testing.T) {
	now := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	var fail atomic.Bool
	fail.Store(true)
	var outstanding, bundle atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/outstanding":
			outstanding.Add(1)
			if fail.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"audit":12,"findings":["12.1"],"lines":"### 12.1 [high] Fix race"}`))
		case "/api/v1/sessions/bundle":
			bundle.Add(1)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_SLOT_DIR", t.TempDir())
	c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	in := hookEventInput{SessionID: "conv-ag", HookEventName: harness.EventPreInvocation}
	c.markBundleWaitFindings("conv-ag")

	// 1st failure (Pending): short retry, findings kept.
	if txt, _ := evalHookBundle(c, in, 0); txt != "" {
		t.Fatalf("failed fetch returned %q", txt)
	}
	now = now.Add(bundleRetryAfter + time.Millisecond)
	// 2nd failure (no longer Pending): findings must still be kept.
	if txt, _ := evalHookBundle(c, in, 0); txt != "" || outstanding.Load() != 2 {
		t.Fatalf("short retry did not refetch /outstanding: hits=%d txt=%q", outstanding.Load(), txt)
	}
	// Not Pending, so the next try waits the normal cadence.
	now = now.Add(bundleRetryAfter + time.Millisecond)
	if txt, _ := evalHookBundle(c, in, 0); txt != "" || outstanding.Load() != 2 {
		t.Fatalf("non-pending failure retried early: hits=%d", outstanding.Load())
	}
	fail.Store(false)
	now = now.Add(bundlePollEvery)
	txt, ack := evalHookBundle(c, in, 0)
	if !strings.Contains(txt, "12.1 [high] Fix race") || bundle.Load() != 0 {
		t.Fatalf("findings hint lost after second failure: txt=%q bundle=%d", txt, bundle.Load())
	}
	ack()
}

func TestHookWaitFailedFetchRearmsShortRetry(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	var bundleCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/outstanding":
			w.WriteHeader(http.StatusInternalServerError)
		case "/api/v1/sessions/bundle":
			bundleCalls.Add(1)
			_, _ = w.Write([]byte(`{"request_ids":[9],"text":"Recovered after wait error"}`))
		case "/api/v1/sessions/bundle/ack":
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
	c.markBundlePending("sess-1")

	// Wait hook fails with 500 -> counts wait_error and schedules short retry (bundleRetryAfter).
	bgIn, _ := json.Marshal(bashCall("make check", true))
	hookClaudeWait(c, bytes.NewReader(bgIn), &bytes.Buffer{})
	if c.loadState().Drops["wait_error/PostToolUse"] < 1 {
		t.Fatalf("expected wait_error drop, got %+v", c.loadState().Drops)
	}

	// After bundleRetryAfter (well under 15s bundlePollEvery), next foreground tool recovers immediately.
	now = now.Add(bundleRetryAfter + time.Millisecond)
	readIn, _ := json.Marshal(map[string]any{"session_id": "sess-1", "hook_event_name": "PostToolUse", "tool_name": "Read", "cwd": "/tmp"})
	var out bytes.Buffer
	hookClaudeBurn(c, bytes.NewReader(readIn), &out)
	if bundleCalls.Load() != 1 || !strings.Contains(out.String(), "Recovered after wait error") {
		t.Fatalf("wait error did not rearm short retry: calls=%d out=%q", bundleCalls.Load(), out.String())
	}
}

func TestHookBundleOutstandingPassesRoomAndRearmsWantFindingsOnOversize(t *testing.T) {
	now := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
	prevNow := bundleNow
	bundleNow = func() time.Time { return now }
	t.Cleanup(func() { bundleNow = prevNow })

	var outstandingCalls atomic.Int32
	var bundleCalls atomic.Int32
	var ackCalls atomic.Int32
	var gotRoom atomic.Int64
	var replyBody atomic.Value
	// Oversized reply (> maxSessionContext when combined with existingLen=4000),
	// simulating an older server that ignores room.
	replyBody.Store(`{"audit":12,"findings":["12.1"],"lines":"` + strings.Repeat("f", 7000) + `"}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/outstanding":
			outstandingCalls.Add(1)
			var in struct {
				WithMessages bool `json:"with_messages"`
				Room         int  `json:"room"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			gotRoom.Store(int64(in.Room))
			_, _ = w.Write([]byte(replyBody.Load().(string)))
		case "/api/v1/sessions/outstanding/told":
			ackCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/sessions/bundle":
			bundleCalls.Add(1)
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
	in := hookEventInput{SessionID: "conv-oversize", HookEventName: harness.EventPreInvocation}

	// 1. existingLen=4000 leaves room = 9000 - 4000 - 2 = 4998. Client sends room=4998;
	// an oversized 7000-byte reply is dropped without acking AND re-arms WantFindings
	// with short retry backoff (bundleRetryAfter) since existingLen is draining.
	c.markBundleWaitFindings("conv-oversize")
	txt, ack := evalHookBundle(c, in, 4000)
	if txt != "" || ack != nil || ackCalls.Load() != 0 {
		t.Fatalf("oversized /outstanding reply should be dropped unacked, got len=%d ack=%v acks=%d", len(txt), ack != nil, ackCalls.Load())
	}
	if gotRoom.Load() != 4998 {
		t.Fatalf("/outstanding requested room = %d, want 4998", gotRoom.Load())
	}
	if c.loadState().Drops["bundle_oversize/PreInvocation"] < 1 {
		t.Fatalf("expected bundle_oversize drop, got %+v", c.loadState().Drops)
	}

	// 2. After bundleRetryAfter with existingLen=0 (deferred notes drained), the next
	// PreInvocation retries /outstanding (not /bundle) and delivers the findings.
	now = now.Add(bundleRetryAfter + time.Millisecond)
	txt2, ack2 := evalHookBundle(c, in, 0)
	if outstandingCalls.Load() != 2 || bundleCalls.Load() != 0 {
		t.Fatalf("expected /outstanding retry (not /bundle), got outstanding=%d bundle=%d", outstandingCalls.Load(), bundleCalls.Load())
	}
	if !strings.Contains(txt2, strings.Repeat("f", 100)) || ack2 == nil {
		t.Fatalf("retried /outstanding did not deliver findings: len=%d ack=%v", len(txt2), ack2 != nil)
	}
	ack2()
	if ackCalls.Load() != 1 {
		t.Fatalf("expected 1 /outstanding/told ack, got %d", ackCalls.Load())
	}

	// 3. When existingLen=0 and server still returns > maxSessionContext, WantFindings
	// is re-armed on the normal bundlePollEvery cadence (not tight 3s retry).
	replyBody.Store(`{"audit":12,"findings":["12.2"],"lines":"` + strings.Repeat("g", maxSessionContext+50) + `"}`)
	c.markBundleWaitFindings("conv-oversize")
	if txt3, ack3 := evalHookBundle(c, in, 0); txt3 != "" || ack3 != nil {
		t.Fatalf("expected drop when reply > maxSessionContext with existingLen=0")
	}
	now = now.Add(bundleRetryAfter + time.Millisecond)
	if txt4, _ := evalHookBundle(c, in, 0); txt4 != "" || outstandingCalls.Load() != 3 {
		t.Fatalf("existingLen=0 oversize retried early before bundlePollEvery: calls=%d", outstandingCalls.Load())
	}
	replyBody.Store(`{"audit":12,"findings":["12.2"],"lines":"- 1 finding still to do"}`)
	now = now.Add(bundlePollEvery)
	txt5, ack5 := evalHookBundle(c, in, 0)
	if outstandingCalls.Load() != 4 || bundleCalls.Load() != 0 || !strings.Contains(txt5, "1 finding still to do") || ack5 == nil {
		t.Fatalf("WantFindings lost after existingLen=0 oversize: calls=%d bundle=%d txt=%q", outstandingCalls.Load(), bundleCalls.Load(), txt5)
	}
	ack5()
}

func TestEvalHookWaitRespectsExistingContextRoomAndDropsOversizeUnacked(t *testing.T) {
	oldETA := waitETAFor
	waitETAFor = func(string, string, string) string { return "" }
	t.Cleanup(func() { waitETAFor = oldETA })

	var gotRoom atomic.Int64
	var ackCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/outstanding":
			var req struct {
				Room int `json:"room"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotRoom.Store(int64(req.Room))
			// Return an oversized reply (simulating an older server ignoring room).
			_, _ = w.Write([]byte(`{"audit":15,"findings":["15.1"],"lines":"` + strings.Repeat("z", 7000) + `"}`))
		case "/api/v1/sessions/outstanding/told":
			ackCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}

	in := hookEventInput{
		SessionID:     "wait-oversize-sess",
		HookEventName: "PostToolUse",
		ToolName:      "Bash",
		ToolInput:     json.RawMessage(`{"command":"sleep 5","run_in_background":true}`),
	}
	// With 4000 bytes of existing context (e.g., burn/deferred notes), room is 4998
	// and a 7000-byte reply would push total past maxSessionContext: must drop unacked.
	rep, ack := evalHookWaitOpts(c, in, true, 4000)
	if !rep.Empty() || ack != nil {
		t.Fatalf("oversized wait reply should be dropped unacked, got len=%d ack=%v", len(rep.Context), ack != nil)
	}
	if gotRoom.Load() != 4998 {
		t.Fatalf("wait /outstanding room = %d, want 4998", gotRoom.Load())
	}
	if ackCalls.Load() != 0 {
		t.Fatalf("oversized wait reply was acked %d times", ackCalls.Load())
	}
	if c.loadState().Drops["wait_oversize/PostToolUse"] < 1 {
		t.Fatalf("expected wait_oversize drop, got %+v", c.loadState().Drops)
	}

	// ETA-only reply that overflows maxSessionContext alongside existingLen must
	// also be dropped AND counted in wait_oversize.
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	waitETAFor = func(string, string, string) string { return strings.Repeat("e", 400) }
	cETA, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	inNoSrv := hookEventInput{
		SessionID:     "wait-eta-oversize",
		AgentID:       "sub-1", // skips server fetch so lines == ""
		HookEventName: "PostToolUse",
		ToolName:      "Bash",
		ToolInput:     json.RawMessage(`{"command":"sleep 5","run_in_background":true}`),
	}
	repETA, ackETA := evalHookWaitOpts(cETA, inNoSrv, true, maxSessionContext-200)
	if !repETA.Empty() || ackETA != nil {
		t.Fatalf("overflowing ETA-only wait reply should be dropped, got len=%d", len(repETA.Context))
	}
	if cETA.loadState().Drops["wait_oversize/PostToolUse"] < 1 {
		t.Fatalf("overflowing ETA-only wait drop was not counted: %+v", cETA.loadState().Drops)
	}

	// Fitting reply with existingLen > 0 is delivered AND acked.
	waitETAFor = func(string, string, string) string { return "" }
	srvFit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/outstanding":
			_, _ = w.Write([]byte(`{"audit":16,"findings":["16.1"],"lines":"- fix 16.1"}`))
		case "/api/v1/sessions/outstanding/told":
			ackCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srvFit.Close()
	t.Setenv("WAYPOINT_SERVER", srvFit.URL)
	cFit, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	repFit, ackFit := evalHookWaitOpts(cFit, in, true, 1000)
	if repFit.Empty() || !strings.Contains(repFit.Context, "fix 16.1") || ackFit == nil {
		t.Fatalf("fitting wait reply with existingLen=1000 should be delivered and ackable: rep=%+v ack=%v", repFit, ackFit != nil)
	}
	ackFit()
	if ackCalls.Load() != 1 {
		t.Fatalf("fitting wait reply ack count = %d, want 1", ackCalls.Load())
	}
}
