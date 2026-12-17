package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
	hookClaudeResume(c, strings.NewReader(string(in)))
	if len(got) != 1 || got[0].path != "/api/v1/agent/resume/WP-688" || got[0].session != "new-session" || got[0].body["only_own"] != true {
		t.Fatalf("calls = %+v", got)
	}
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
