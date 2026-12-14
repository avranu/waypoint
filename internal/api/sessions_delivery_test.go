package api

import (
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestSessionDeliveryHeadersRecordedOnWrites(t *testing.T) {
	e, d, claudeSessID := newBundleAPIEnv(t)

	// 1. Existing Claude session records X-Waypoint-T3-Thread on write (T3 takes
	// precedence over tmux_pane; both are mutually exclusive).
	e.agent.headers["X-Waypoint-T3-Thread"] = "t3-claude-thread-1"
	e.agent.headers["X-Waypoint-Tmux-Pane"] = "%5"
	var created core.Issue
	if code := e.agent.json("POST", "/api/v1/issues", map[string]any{"project": e.project.Key, "title": "From T3 Claude"}, &created); code != 200 && code != 201 {
		t.Fatalf("create issue as Claude-in-T3: %d", code)
	}
	var gotT3, gotPane string
	if err := d.R.QueryRow(`SELECT t3_thread_id, tmux_pane FROM agent_sessions WHERE id = ?`, claudeSessID).Scan(&gotT3, &gotPane); err != nil {
		t.Fatal(err)
	}
	if gotT3 != "t3-claude-thread-1" || gotPane != "" {
		t.Fatalf("claude session delivery = (%q, %q), want (t3-claude-thread-1, '')", gotT3, gotPane)
	}

	// 2. Non-Claude T3 agent write registers session via EnsureCLISessionWithDelivery with headers.
	agyTok, _, err := e.svc.CreateToken(t.Context(), e.robin, core.TokenSpec{Name: "agy", Agent: "google/antigravity"})
	if err != nil {
		t.Fatal(err)
	}
	agy := &reqClient{
		t:     t,
		base:  e.ts,
		token: agyTok,
		headers: map[string]string{
			"X-Waypoint-Machine":     "box",
			"X-Waypoint-Session":     "agy-conv-99",
			"X-Waypoint-Session-CLI": "antigravity",
			"X-Waypoint-Cwd":         "/work/app",
			"X-Waypoint-T3-Thread":   "7b424380-c7b9-4d46-94e6-d3001db8f88b",
		},
	}
	var created2 core.Issue
	if code := agy.json("POST", "/api/v1/issues", map[string]any{"project": e.project.Key, "title": "From Antigravity"}, &created2); code != 200 && code != 201 {
		t.Fatalf("create issue as Antigravity: %d", code)
	}
	if err := d.R.QueryRow(`SELECT t3_thread_id, tmux_pane FROM agent_sessions WHERE cli_id = 'agy-conv-99'`).Scan(&gotT3, &gotPane); err != nil {
		t.Fatal(err)
	}
	if gotT3 != "7b424380-c7b9-4d46-94e6-d3001db8f88b" || gotPane != "" {
		t.Fatalf("antigravity session delivery = (%q, %q), want (7b424380-c7b9-4d46-94e6-d3001db8f88b, '')", gotT3, gotPane)
	}

	// 3. Standalone tmux non-Claude session records tmux_pane when no T3 header is set.
	codex := &reqClient{
		t:     t,
		base:  e.ts,
		token: agyTok,
		headers: map[string]string{
			"X-Waypoint-Machine":     "box",
			"X-Waypoint-Session":     "codex-tmux-1",
			"X-Waypoint-Session-CLI": "codex",
			"X-Waypoint-Cwd":         "/work/app",
			"X-Waypoint-Tmux-Pane":   "%22",
		},
	}
	var created3 core.Issue
	if code := codex.json("POST", "/api/v1/issues", map[string]any{"project": e.project.Key, "title": "From Codex tmux"}, &created3); code != 200 && code != 201 {
		t.Fatalf("create issue as Codex: %d", code)
	}
	if err := d.R.QueryRow(`SELECT t3_thread_id, tmux_pane FROM agent_sessions WHERE cli_id = 'codex-tmux-1'`).Scan(&gotT3, &gotPane); err != nil {
		t.Fatal(err)
	}
	if gotT3 != "" || gotPane != "%22" {
		t.Fatalf("codex session delivery = (%q, %q), want ('', %%22)", gotT3, gotPane)
	}

	// 4. POST /api/v1/sessions/hook captures delivery targets from HTTP headers
	// without needing new JSON fields, and only applies them to the current
	// session (the last event), never tainting replayed outbox events from another session.
	hookClient := &reqClient{
		t:     t,
		base:  e.ts,
		token: agyTok,
		headers: map[string]string{
			"X-Waypoint-T3-Thread": "thr-hook-current",
		},
	}
	var hookResp map[string]any
	if code := hookClient.json("POST", "/api/v1/sessions/hook", map[string]any{
		"events": []map[string]any{
			{"event": "SessionStart", "session_id": "replayed-other-sess", "machine": "box", "cli": "codex", "cwd": "/work/other"},
			{"event": "SessionStart", "session_id": "current-hook-sess", "machine": "box", "cli": "antigravity", "cwd": "/work/cur"},
		},
	}, &hookResp); code != 200 {
		t.Fatalf("hook post: %d", code)
	}
	if err := d.R.QueryRow(`SELECT t3_thread_id FROM agent_sessions WHERE cli_id = 'current-hook-sess'`).Scan(&gotT3); err != nil {
		t.Fatal(err)
	}
	if gotT3 != "thr-hook-current" {
		t.Fatalf("current hook session t3_thread_id = %q, want thr-hook-current", gotT3)
	}
	if err := d.R.QueryRow(`SELECT t3_thread_id FROM agent_sessions WHERE cli_id = 'replayed-other-sess'`).Scan(&gotT3); err != nil {
		t.Fatal(err)
	}
	if gotT3 != "" {
		t.Fatalf("replayed outbox session inherited current hook t3_thread_id = %q, want empty", gotT3)
	}
}
