package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// A write that names a session the server has not registered is counted; a
// read, and the hook's own call (which registers sessions), are not (WP-1470).
func TestUnregisteredSessionWriteIsCountedByTheAPI(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: "robin", Email: "robin@example.com", Password: "correct-horse-battery", IsAdmin: true})
	if err != nil {
		t.Fatal(err)
	}
	robin := &core.Actor{User: u}
	tok, _, _ := svc.CreateAPIToken(ctx, robin, "robin", false, 0)
	c := &client{t: t, base: ts.URL, http: &http.Client{Transport: headerTransport{"X-Waypoint-Machine": "box", "X-Waypoint-Session": "ghost"}}, token: tok}
	if code, b := c.do("POST", "/api/v1/projects", map[string]any{"name": "Widgets", "key": "WID"}); code != 200 {
		t.Fatalf("project: %d %s", code, b)
	}
	counted := func() int64 {
		ds, err := svc.HookDrops(ctx, robin)
		if err != nil {
			t.Fatal(err)
		}
		var n int64
		for _, d := range ds {
			if d.Reason == core.DropUnregisteredWrite {
				n += d.Dropped
			}
		}
		return n
	}
	if n := counted(); n != 1 {
		t.Fatalf("after one write naming an unknown session: counted %d", n)
	}
	if code, b := c.do("GET", "/api/v1/projects", nil); code != 200 {
		t.Fatalf("list: %d %s", code, b)
	}
	if code, _ := c.do("POST", "/api/v1/projects", map[string]any{"name": "Widgets", "key": "WID"}); code < 400 {
		t.Fatalf("a duplicate project was taken: %d", code)
	}
	if code, b := c.do("POST", "/api/v1/sessions/outstanding", map[string]any{}); code != 200 {
		t.Fatalf("outstanding: %d %s", code, b)
	}
	if code, b := c.do("POST", "/api/v1/sessions/outstanding/told", map[string]any{"requests": []int64{1}}); code != 204 {
		t.Fatalf("told: %d %s", code, b)
	}
	many := make([]int64, 51)
	if code, _ := c.do("POST", "/api/v1/sessions/outstanding/told", map[string]any{"requests": many}); code != 400 {
		t.Errorf("told with 51 requests: %d, want 400", code)
	}
	if code := c.json("POST", "/api/v1/sessions/hook", map[string]any{"events": []map[string]any{
		{"event": "SessionStart", "session_id": "ghost", "machine": "box", "cwd": "/work/app"},
	}}, nil); code != 200 {
		t.Fatalf("hook: %d", code)
	}
	if n := counted(); n != 1 {
		t.Errorf("a read, a refused write, the wait hook's ask or word, or the hook's own call was counted: %d", n)
	}
}

func TestServerStatusTextSaysHowManyAgentEventsCarryASession(t *testing.T) {
	out := serverStatusText(&core.ServerStatus{Version: "x", Started: time.Now(), AgentEvents: core.AgentEventSessions{Sampled: 20000, Agent: 40, WithSession: 10}}, time.Now())
	if !strings.Contains(out, "10 of 40") || !strings.Contains(out, "25%") {
		t.Errorf("status text:\n%s", out)
	}
}

// WP-2242: non-Claude hook posts to /api/v1/sessions/hook must not let
// EnsureCLISession clobber SessionStart metadata (model) or outbox-delayed
// Stop state transitions into idle, and stopped sessions must not trigger
// unregistered_session/api drops on subsequent sessions.
func TestNonClaudeHookTransitionsToIdleAndDoesNotTriggerUnregisteredDrops(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: "dev", Email: "dev@example.com", Password: "correct-horse-battery", IsAdmin: true})
	if err != nil {
		t.Fatal(err)
	}
	dev := &core.Actor{User: u}
	tok, _, err := svc.CreateAPIToken(ctx, dev, "agent", false, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Send 70 short-lived Antigravity sessions via /api/v1/sessions/hook
	// carrying X-Waypoint-Session-CLI: antigravity, with slightly delayed Stop
	// timestamps (like an outbox flush). Each must record its model and end up
	// in state='idle', never blocking session #71's API write.
	past := time.Now().Add(-5 * time.Second).UnixMilli()
	for i := range 70 {
		sid := fmt.Sprintf("ag-hook-%d", i)
		hc := &client{
			t:    t,
			base: ts.URL,
			http: &http.Client{Transport: headerTransport{
				"X-Waypoint-Agent":       "google/antigravity",
				"X-Waypoint-Machine":     "runner1",
				"X-Waypoint-Session":     sid,
				"X-Waypoint-Session-CLI": "antigravity",
				"X-Waypoint-Cwd":         "/work/app",
			}},
			token: tok,
		}
		if code := hc.json("POST", "/api/v1/sessions/hook", map[string]any{"events": []map[string]any{
			{"event": "SessionStart", "session_id": sid, "machine": "runner1", "cli": "antigravity", "cwd": "/work/app", "model": "gemini-4-neon", "at": past - 1000},
		}}, nil); code != 200 {
			t.Fatalf("SessionStart #%d: %d", i, code)
		}
		if code := hc.json("POST", "/api/v1/sessions/hook", map[string]any{"events": []map[string]any{
			{"event": "Stop", "session_id": sid, "machine": "runner1", "cli": "antigravity", "cwd": "/work/app", "at": past},
		}}, nil); code != 200 {
			t.Fatalf("Stop #%d: %d", i, code)
		}
		if i == 0 {
			page, err := svc.ListAgentSessions(ctx, dev, core.AgentSessionQuery{Machine: "runner1", Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Sessions) != 1 {
				t.Fatalf("sessions = %d, want 1", len(page.Sessions))
			}
			if page.Sessions[0].Model != "gemini-4-neon" {
				t.Fatalf("SessionStart model = %q, want gemini-4-neon (EnsureCLISession pre-inserted row)", page.Sessions[0].Model)
			}
			if page.Sessions[0].State != core.SessionIdle {
				t.Fatalf("after Stop hook, state = %q, want idle", page.Sessions[0].State)
			}
		}
	}

	// Session #71 makes a regular API write without a prior SessionStart hook:
	// EnsureCLISession must register it cleanly with zero unregistered_session/api drops.
	writeClient := &client{
		t:    t,
		base: ts.URL,
		http: &http.Client{Transport: headerTransport{
			"X-Waypoint-Agent":       "google/antigravity",
			"X-Waypoint-Machine":     "runner1",
			"X-Waypoint-Session":     "ag-fresh-write-71",
			"X-Waypoint-Session-CLI": "antigravity",
			"X-Waypoint-Cwd":         "/work/app",
		}},
		token: tok,
	}
	if code, b := writeClient.do("POST", "/api/v1/projects", map[string]any{"name": "CapCheck", "key": "CAP"}); code != 200 {
		t.Fatalf("project write after 70 stopped sessions: %d %s", code, b)
	}
	ds, err := svc.HookDrops(ctx, dev)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		if d.Reason == core.DropUnregisteredWrite {
			t.Fatalf("unexpected unregistered_session drop after 70 stopped sessions: %+v", d)
		}
	}
}
