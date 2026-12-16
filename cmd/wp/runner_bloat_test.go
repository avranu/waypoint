package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// WP-2486: headless `claude -p` runner jobs strip interactive scaffolding
// (personal skills/slash commands, custom agent listings, persistent file-based
// auto-memory, and unused interactive tools) while keeping `--setting-sources
// user` so OAuth/subscription sign-ins, user auth/env settings, and Waypoint's
// safety hooks continue to work.
func TestClaudeDriverStripsInteractiveBloat(t *testing.T) {
	// claudeRunnerSettings must be valid JSON, disable auto-memory, and retain
	// all unattendedSettings deny rules without altering unattendedSettings for
	// interactive autopilot / --bg sessions.
	var runnerCfg, unattendedCfg struct {
		AutoMemoryEnabled *bool `json:"autoMemoryEnabled"`
		Permissions       struct {
			Deny []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(claudeRunnerSettings), &runnerCfg); err != nil {
		t.Fatalf("claudeRunnerSettings invalid JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(unattendedSettings), &unattendedCfg); err != nil {
		t.Fatalf("unattendedSettings invalid JSON: %v", err)
	}
	if runnerCfg.AutoMemoryEnabled == nil || *runnerCfg.AutoMemoryEnabled {
		t.Errorf("claudeRunnerSettings autoMemoryEnabled = %v, want false", runnerCfg.AutoMemoryEnabled)
	}
	if unattendedCfg.AutoMemoryEnabled != nil {
		t.Errorf("unattendedSettings unexpectedly sets autoMemoryEnabled = %v", *unattendedCfg.AutoMemoryEnabled)
	}
	for _, denied := range unattendedCfg.Permissions.Deny {
		if !slices.Contains(runnerCfg.Permissions.Deny, denied) {
			t.Errorf("claudeRunnerSettings missing unattended deny %q: %v", denied, runnerCfg.Permissions.Deny)
		}
	}

	work := t.TempDir()
	cases := []struct {
		name       string
		job        agentJob
		wantTools  string
		wantRead   bool
		wantAllow  string
		forbidArgs []string
	}{
		{
			name:       "read",
			job:        agentJob{CLI: "claude", Model: "sonnet", ReadOnly: true, Permission: "read"},
			wantTools:  "Read,Grep,Glob",
			wantRead:   true,
			forbidArgs: []string{"--bare", "acceptEdits", "Bash", "Edit", "Write"},
		},
		{
			name:       "edit",
			job:        agentJob{CLI: "claude", Model: "sonnet", Permission: "edit"},
			wantTools:  claudeEditTools,
			forbidArgs: []string{"--bare", "dontAsk", "Bash"},
		},
		{
			name:       "edit_run",
			job:        agentJob{CLI: "claude", Model: "sonnet", Permission: "edit_run"},
			wantTools:  claudeEditRunTools,
			wantAllow:  claudeEditRunTools,
			forbidArgs: []string{"--bare", "dontAsk"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			drv, err := claudeDriver(tc.job, "do work", work)
			if err != nil {
				t.Fatalf("claudeDriver: %v", err)
			}
			if i := slices.Index(drv.args, "--setting-sources"); i < 0 || i+1 >= len(drv.args) || drv.args[i+1] != "user" {
				t.Errorf("args missing --setting-sources user: %v", drv.args)
			}
			if !slices.Contains(drv.args, "--strict-mcp-config") {
				t.Errorf("args missing --strict-mcp-config: %v", drv.args)
			}
			if !slices.Contains(drv.args, "--disable-slash-commands") {
				t.Errorf("args missing --disable-slash-commands: %v", drv.args)
			}
			if i := slices.Index(drv.args, "--settings"); i < 0 || i+1 >= len(drv.args) || drv.args[i+1] != claudeRunnerSettings {
				t.Errorf("args missing --settings claudeRunnerSettings: %v", drv.args)
			}
			if i := slices.Index(drv.args, "--tools"); i < 0 || i+1 >= len(drv.args) || drv.args[i+1] != tc.wantTools {
				t.Errorf("--tools = %v, want %q", drv.args, tc.wantTools)
			}
			if tc.wantAllow != "" {
				if i := slices.Index(drv.args, "--allowedTools"); i < 0 || i+1 >= len(drv.args) || drv.args[i+1] != tc.wantAllow {
					t.Errorf("--allowedTools = %v, want %q", drv.args, tc.wantAllow)
				}
			}
			joined := strings.Join(drv.args, " ")
			for _, bad := range tc.forbidArgs {
				if strings.Contains(joined, bad) {
					t.Errorf("args unexpectedly contain %q: %s", bad, joined)
				}
			}
			if drv.env[runnerJobEnv] != "1" {
				t.Errorf("%s = %q, want 1", runnerJobEnv, drv.env[runnerJobEnv])
			}
			if drv.env[claudeDisableAutoMemoryEnv] != "1" {
				t.Errorf("%s = %q, want 1", claudeDisableAutoMemoryEnv, drv.env[claudeDisableAutoMemoryEnv])
			}
			if tc.wantRead && drv.env[runnerReadJobEnv] != "1" {
				t.Errorf("%s = %q, want 1", runnerReadJobEnv, drv.env[runnerReadJobEnv])
			}
			if !tc.wantRead && drv.env[runnerReadJobEnv] != "" {
				t.Errorf("%s = %q, want empty", runnerReadJobEnv, drv.env[runnerReadJobEnv])
			}
		})
	}

	// Verify jobEnv overrides any parent CLAUDE_CODE_DISABLE_AUTO_MEMORY=0.
	drv, err := claudeDriver(agentJob{CLI: "claude", Permission: "edit_run"}, "code", work)
	if err != nil {
		t.Fatal(err)
	}
	prevPass := runnerEnvPass[claudeDisableAutoMemoryEnv]
	runnerEnvPass[claudeDisableAutoMemoryEnv] = true
	t.Cleanup(func() { runnerEnvPass[claudeDisableAutoMemoryEnv] = prevPass })
	cmd := procCommand(context.Background(), "env")
	cmd.Env = jobEnv([]string{claudeDisableAutoMemoryEnv + "=0", "PATH=/bin"}, drv.env, false)
	var hits []string
	for _, kv := range cmd.Environ() {
		if strings.HasPrefix(kv, claudeDisableAutoMemoryEnv+"=") {
			hits = append(hits, kv)
		}
	}
	if !slices.Equal(hits, []string{claudeDisableAutoMemoryEnv + "=1"}) {
		t.Errorf("jobEnv %s entries = %v, want [1]", claudeDisableAutoMemoryEnv, hits)
	}
}

// WP-2486: SessionStart suppresses interactive bloat (askHint, wp CLI syntax
// cheat-sheet, kit sync/notes, tidy scan) on headless runner jobs while keeping
// SessionStart telemetry flowing and preserving full startup context for
// interactive sessions.
func TestSessionStartSuppressesBloatOnRunnerJobs(t *testing.T) {
	k := newKitTestEnv(t)
	var started [][]string
	oldBG := backgroundStart
	backgroundStart = func(exe string, args ...string) bool { started = append(started, args); return true }
	t.Cleanup(func() { backgroundStart = oldBG })

	var hookCalls atomic.Int64
	var replyBody atomic.Value
	replyBody.Store(`{}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/sessions/hook" {
			hookCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(replyBody.Load().(string)))
			return
		}
		k.srv.ServeHTTP(w, r)
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WAYPOINT_SESSION", "")
	t.Setenv(runnerJobEnv, "")
	t.Setenv(runnerReadJobEnv, "")
	t.Setenv(runnerReadOnlyEnv, "")

	runSessionStart := func(c *cli, sid, source string) string {
		t.Helper()
		in, _ := json.Marshal(map[string]string{
			"session_id":      sid,
			"hook_event_name": "SessionStart",
			"source":          source,
			"cwd":             k.dir,
		})
		var out bytes.Buffer
		hookClaudeEvent(c, bytes.NewReader(in), &out, false)
		return out.String()
	}

	// 1. Read-only runner job (WAYPOINT_RUNNER_JOB=1 + WAYPOINT_RUNNER_READ_JOB=1):
	// emits zero additionalContext even when the server returns instructions/text,
	// never triggers kit sync, and still posts SessionStart telemetry.
	t.Setenv(runnerJobEnv, "1")
	t.Setenv(runnerReadJobEnv, "1")
	replyBody.Store(`{"instructions":"Project coding rule","text":"Server note"}`)
	before := hookCalls.Load()
	if got := runSessionStart(k.c, "sess-ro-1", "startup"); got != "" {
		t.Errorf("read-only runner SessionStart emitted context: %q", got)
	}
	if hookCalls.Load() != before+1 {
		t.Errorf("read-only runner SessionStart did not send telemetry event")
	}
	if len(started) != 0 {
		t.Errorf("read-only runner SessionStart spawned background kit sync: %v", started)
	}

	// Read-only via WAYPOINT_RUNNER_READ_ONLY=1 alone also suppresses all context.
	t.Setenv(runnerJobEnv, "")
	t.Setenv(runnerReadJobEnv, "")
	t.Setenv(runnerReadOnlyEnv, "1")
	if got := runSessionStart(k.c, "sess-ro-2", "startup"); got != "" {
		t.Errorf("WAYPOINT_RUNNER_READ_ONLY SessionStart emitted context: %q", got)
	}
	if len(started) != 0 {
		t.Errorf("WAYPOINT_RUNNER_READ_ONLY SessionStart spawned background kit sync: %v", started)
	}
	t.Setenv(runnerReadOnlyEnv, "")

	// 2. Writable runner job (WAYPOINT_RUNNER_JOB=1):
	// omits askHint, wp syntax, kit notes, and background kit sync.
	// Emits empty output when server has no dynamic text/instructions.
	t.Setenv(runnerJobEnv, "1")
	replyBody.Store(`{}`)
	if got := runSessionStart(k.c, "sess-edit-1", "startup"); got != "" {
		t.Errorf("writable runner SessionStart with empty reply emitted context: %q", got)
	}
	if len(started) != 0 {
		t.Errorf("writable runner SessionStart spawned background kit sync: %v", started)
	}

	// Writable runner job still forwards explicit dynamic server instructions/text
	// without attaching sessionHint or kit notes.
	replyBody.Store(`{"instructions":"Use go test -race","text":"Paused note"}`)
	got := sessionStartContext(t, runSessionStart(k.c, "sess-edit-2", "startup"))
	if !strings.Contains(got, "Use go test -race") || !strings.Contains(got, "Paused note") {
		t.Errorf("writable runner SessionStart dropped dynamic text: %q", got)
	}
	for _, bad := range []string{askHint, "wp syntax", "From the agent kit", "Agent kit updated"} {
		if strings.Contains(got, bad) {
			t.Errorf("writable runner SessionStart leaked interactive bloat %q: %q", bad, got)
		}
	}
	if len(started) != 0 {
		t.Errorf("writable runner SessionStart spawned background kit sync: %v", started)
	}

	// 3. Unreachable server (res == nil) on runner job still emits empty output.
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	down.Close()
	t.Setenv("WAYPOINT_SERVER", down.URL)
	if got := runSessionStart(k.c, "sess-edit-down", "startup"); got != "" {
		t.Errorf("runner SessionStart with unreachable server emitted context: %q", got)
	}

	// 4. Interactive session (no runner env) retains full SessionStart context and kit sync.
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv(runnerJobEnv, "")
	replyBody.Store(`{}`)
	interactive := sessionStartContext(t, runSessionStart(k.c, "sess-human-1", "startup"))
	for _, want := range []string{askHint, "wp syntax", "From the agent kit", "Agent kit updated"} {
		if !strings.Contains(interactive, want) {
			t.Errorf("interactive SessionStart missing %q: %q", want, interactive)
		}
	}
	if len(started) != 1 {
		t.Errorf("interactive SessionStart background kit sync calls = %v, want 1", started)
	}
}
