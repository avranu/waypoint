package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// The prompt hook resumes the directory's task as the prompt's own session
// and asks the server to resume it only if that session was working on it:
// the claim may be one another session in the directory took (WP-720).
func TestHookResumeAsksOnlyOwn(t *testing.T) {
	t.Setenv("WAYPOINT_SESSION", "")
	type call struct {
		path, session string
		body          map[string]any
	}
	var got []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		got = append(got, call{r.URL.Path, r.Header.Get("X-Waypoint-Session"), body})
		_, _ = w.Write([]byte("ok\n"))
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	dir := t.TempDir()
	c := &cli{dir: t.TempDir()}
	c.state.Claims = map[string]*claim{dir: {Key: "WP-688", Session: "old-session", Checked: true}}
	c.state.Cwds = map[string]*cwdSession{dir: {Session: "old-session"}}
	in, _ := json.Marshal(map[string]string{"session_id": "new-session", "cwd": dir, "prompt": "Handle the next task"})
	hookClaudeResume(c, strings.NewReader(string(in)), io.Discard)
	if len(got) != 1 || got[0].path != "/api/v1/agent/resume/WP-688" || got[0].session != "new-session" || got[0].body["only_own"] != true {
		t.Fatalf("calls = %+v", got)
	}
}

// resumeStub answers the resume route with *reply (a status of 409 when it
// is empty) and everything else with {}; it counts the resume calls.
func resumeStub(t *testing.T, reply *string) (calls *int) {
	t.Helper()
	calls = new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/agent/resume/") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{}"))
			return
		}
		*calls++
		if *reply == "" {
			http.Error(w, `{"error":"WP-688 was last worked on in another session"}`, http.StatusConflict)
			return
		}
		_, _ = w.Write([]byte(*reply))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	return calls
}

const (
	testResumeHandoff = "Session handoff (WP-688, resume):\nTask: WP-688 \"Handoff\" [In Progress]\n\nOpen findings:\n- 12.1 [high] Fix race"
	testResumed       = "WP-688 resumed.\n\n" + testResumeHandoff + "\n"
	testResumedSilent = "WP-688 resumed.\n"
)

// A prompt that really restarts the task's clock is answered with the
// session handoff (core.AgentResume), and the prompt hook passes it to the
// agent; on every other prompt the server sends none and the hook prints
// nothing (audit #5181.1: the handoff was built, saved and thrown away).
func TestHookResumeDeliversHandoff(t *testing.T) {
	t.Setenv("WAYPOINT_SESSION", "")
	reply := testResumed
	resumeStub(t, &reply)
	dir := t.TempDir()
	c := &cli{dir: t.TempDir()}
	c.state.Claims = map[string]*claim{dir: {Key: "WP-688", Session: "s1", Checked: true}}
	call := func() string {
		in, _ := json.Marshal(map[string]string{"session_id": "s1", "cwd": dir, "prompt": "Carry on"})
		var out bytes.Buffer
		hookClaudeResume(c, bytes.NewReader(in), &out)
		return out.String()
	}
	var parsed struct {
		H struct {
			Event string `json:"hookEventName"`
			Ctx   string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	got := call()
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("a real resume printed %q: %v", got, err)
	}
	if parsed.H.Event != "UserPromptSubmit" || parsed.H.Ctx != testResumeHandoff {
		t.Fatalf("a real resume's context = %+v, want the handoff", parsed.H)
	}
	reply = testResumedSilent
	if got := call(); got != "" {
		t.Fatalf("a prompt that restarted nothing printed %q", got)
	}
	reply = ""
	if got := call(); got != "" {
		t.Fatalf("a refused resume printed %q", got)
	}
}

// The other harnesses' prompt hooks resume through the same call: each owes
// the agent the handoff too, in the reply its harness reads.
func TestHarnessPromptHooksDeliverResumeHandoff(t *testing.T) {
	interactiveSession(t)
	t.Setenv("WAYPOINT_SESSION", "")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	t.Setenv("WAYPOINT_SLOT_DIR", t.TempDir())
	reply := testResumed
	calls := resumeStub(t, &reply)
	dir := t.TempDir()
	newC := func(t *testing.T, session string) *cli {
		t.Helper()
		t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.updateState(func(s *State) {
			s.Claims = map[string]*claim{dir: {Key: "WP-688", Session: session, Checked: true}}
		}); err != nil {
			t.Fatal(err)
		}
		return c
	}
	// The harnesses escape the text their own way: compare it decoded.
	has := func(out, want string) bool {
		var v any
		if json.Unmarshal([]byte(out), &v) != nil {
			return false
		}
		var walk func(any) bool
		walk = func(v any) bool {
			switch x := v.(type) {
			case string:
				return strings.Contains(x, want)
			case map[string]any:
				for _, e := range x {
					if walk(e) {
						return true
					}
				}
			case []any:
				for _, e := range x {
					if walk(e) {
						return true
					}
				}
			}
			return false
		}
		return walk(v)
	}

	t.Run("codex UserPromptSubmit", func(t *testing.T) {
		reply, *calls = testResumed, 0
		c := newC(t, "cdx-1")
		prompt := map[string]any{"session_id": "cdx-1", "cwd": dir, "hook_event_name": "UserPromptSubmit", "prompt": "Carry on"}
		out := runHarnessHook(t, c, "codex", harness.KindEvent, prompt, false)
		if *calls != 1 || !has(out, testResumeHandoff) {
			t.Fatalf("a real resume: %d calls, reply %q", *calls, out)
		}
		reply = testResumedSilent
		prompt["prompt"] = "And the next thing"
		if out := runHarnessHook(t, c, "codex", harness.KindEvent, prompt, false); has(out, "Session handoff") {
			t.Fatalf("a prompt that restarted nothing got a handoff: %q", out)
		}
	})

	t.Run("antigravity PreInvocation", func(t *testing.T) {
		reply, *calls = testResumed, 0
		c := newC(t, "conv-ag")
		pre := map[string]any{
			"conversationId": "conv-ag", "hookEventName": "PreInvocation", "cwd": dir,
			"lastUserInput": "Carry on", "invocationNum": 0, "initialNumSteps": 1,
		}
		out := runHarnessHook(t, c, "antigravity", harness.KindPreInvocation, pre, false)
		if *calls != 1 || !has(out, testResumeHandoff) {
			t.Fatalf("a real resume: %d calls, reply %q", *calls, out)
		}
	})

	// The legacy shim's reply carries nothing: the next PreInvocation does.
	t.Run("antigravity legacy resume shim", func(t *testing.T) {
		reply, *calls = testResumed, 0
		c := newC(t, "conv-old")
		in, _ := json.Marshal(map[string]any{"conversationId": "conv-old", "cwd": dir, "lastUserInput": "Carry on"})
		var out bytes.Buffer
		hookAntigravityResume(c, bytes.NewReader(in), &out)
		if *calls != 1 || strings.TrimSpace(out.String()) != "{}" {
			t.Fatalf("legacy shim: %d calls, reply %q", *calls, out.String())
		}
		if got := c.takeDeferredHookNotes("conv-old"); got != testResumeHandoff {
			t.Fatalf("legacy shim left %q for the next PreInvocation, want the handoff", got)
		}
	})
}

func TestSessionStartResumeSkipsDuplicateHint(t *testing.T) {
	interactiveSession(t)
	t.Setenv("WAYPOINT_SESSION", "")
	var reply string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	dir := t.TempDir()
	c := &cli{dir: t.TempDir()}

	call := func(source string) string {
		in, _ := json.Marshal(map[string]string{
			"session_id":      "sess-resume",
			"hook_event_name": "SessionStart",
			"source":          source,
			"cwd":             dir,
		})
		var out bytes.Buffer
		hookClaudeEvent(c, bytes.NewReader(in), &out, false)
		return out.String()
	}

	reply = `{}`
	if got := call("startup"); !strings.Contains(got, "wp syntax") {
		t.Fatalf("startup should include sessionHint, got %q", got)
	}
	if got := call("resume"); got != "" {
		t.Fatalf("resume with no dynamic text should not duplicate sessionHint, got %q", got)
	}
	reply = `{"text":"Decision arrived"}`
	got := call("resume")
	if !strings.Contains(got, "Decision arrived") || strings.Contains(got, "wp syntax") {
		t.Fatalf("resume should emit dynamic text only without duplicating sessionHint, got %q", got)
	}
	// The server sends a resumed session only instructions it hasn't had
	// and records them as delivered, so the hook must pass them on.
	reply = `{"instructions":"New standing rule"}`
	if got := call("resume"); !strings.Contains(got, "New standing rule") || strings.Contains(got, "wp syntax") {
		t.Fatalf("resume should pass on new instructions without the kit, got %q", got)
	}

	// Oversized resume/SubagentStart context must be truncated inside maxSessionContext
	// with an explicit truncation marker rather than silently cut.
	big := strings.Repeat("é", 6000) // 12,000 UTF-8 bytes
	b, _ := json.Marshal(map[string]string{"instructions": big})
	reply = string(b)
	for _, ev := range []map[string]string{
		{"session_id": "sess-resume", "hook_event_name": "SessionStart", "source": "resume", "cwd": dir},
		{"session_id": "sess-resume", "hook_event_name": "SubagentStart", "agent_id": "sub-1", "cwd": dir},
	} {
		in, _ := json.Marshal(ev)
		var out bytes.Buffer
		hookClaudeEvent(c, bytes.NewReader(in), &out, false)
		var parsed struct {
			H struct {
				Ctx string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("%s unmarshal: %v (%q)", ev["hook_event_name"], err, out.String())
		}
		if len(parsed.H.Ctx) > maxSessionContext {
			t.Errorf("%s context len = %d, want <= %d", ev["hook_event_name"], len(parsed.H.Ctx), maxSessionContext)
		}
		if !strings.HasSuffix(parsed.H.Ctx, contextCutNote) {
			t.Errorf("%s truncated context lacks cut marker", ev["hook_event_name"])
		}
		if c.loadState().Drops["context_cut/"+ev["hook_event_name"]] < 1 {
			t.Errorf("%s truncated context was not counted in Drops: %+v", ev["hook_event_name"], c.loadState().Drops)
		}
	}
}
