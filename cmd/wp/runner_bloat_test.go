package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/scout"
)

// WP-2486: headless `claude -p` runner jobs strip interactive scaffolding
// (personal skills/slash commands via --disable-slash-commands, personal
// agent_listing_delta and deferred interactive tools via explicit --tools lists
// omitting Agent/Skill/Monitor, and persistent file-based auto-memory via
// autoMemoryEnabled:false + CLAUDE_CODE_DISABLE_AUTO_MEMORY=1) while keeping
// `--setting-sources user` so OAuth/subscription sign-ins, user auth/env
// settings, and Waypoint's safety hooks continue to work.
func TestClaudeDriverStripsInteractiveBloat(t *testing.T) {
	// claudeRunnerBaseSettings must be valid JSON, disable auto-memory, and match
	// unattendedSettings's deny rules exactly without altering unattendedSettings
	// for interactive autopilot / --bg sessions.
	var runnerCfg, unattendedCfg struct {
		AutoMemoryEnabled *bool `json:"autoMemoryEnabled"`
		Permissions       struct {
			Deny []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(claudeRunnerBaseSettings), &runnerCfg); err != nil {
		t.Fatalf("claudeRunnerBaseSettings invalid JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(unattendedSettings), &unattendedCfg); err != nil {
		t.Fatalf("unattendedSettings invalid JSON: %v", err)
	}
	if runnerCfg.AutoMemoryEnabled == nil || *runnerCfg.AutoMemoryEnabled {
		t.Errorf("claudeRunnerBaseSettings autoMemoryEnabled = %v, want false", runnerCfg.AutoMemoryEnabled)
	}
	if unattendedCfg.AutoMemoryEnabled != nil {
		t.Errorf("unattendedSettings unexpectedly sets autoMemoryEnabled = %v", *unattendedCfg.AutoMemoryEnabled)
	}
	if !slices.Equal(runnerCfg.Permissions.Deny, unattendedCfg.Permissions.Deny) {
		t.Errorf("claudeRunnerBaseSettings deny = %v, want %v", runnerCfg.Permissions.Deny, unattendedCfg.Permissions.Deny)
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
			wantTools:  claudeReadTools,
			wantRead:   true,
			forbidArgs: []string{"--bare", "acceptEdits", "Bash", "Edit", "Write"},
		},
		{
			name:       "edit",
			job:        agentJob{CLI: "claude", Model: "sonnet", Permission: "edit"},
			wantTools:  claudeEditTools,
			forbidArgs: []string{"--bare", "dontAsk", "Bash", "--allowedTools"},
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
			wantSettings := claudeRunnerSettings(tc.job)
			if i := slices.Index(drv.args, "--settings"); i < 0 || i+1 >= len(drv.args) || drv.args[i+1] != wantSettings {
				t.Errorf("args missing --settings claudeRunnerSettings(job): %v", drv.args)
			} else {
				var jobCfg struct {
					AutoMemoryEnabled *bool `json:"autoMemoryEnabled"`
					Permissions       struct {
						Deny []string `json:"deny"`
					} `json:"permissions"`
				}
				if err := json.Unmarshal([]byte(drv.args[i+1]), &jobCfg); err != nil {
					t.Errorf("claudeRunnerSettings(job) invalid JSON: %v", err)
				} else {
					if jobCfg.AutoMemoryEnabled == nil || *jobCfg.AutoMemoryEnabled {
						t.Errorf("claudeRunnerSettings(job) autoMemoryEnabled = %v, want false", jobCfg.AutoMemoryEnabled)
					}
					if !slices.Equal(jobCfg.Permissions.Deny, unattendedCfg.Permissions.Deny) {
						t.Errorf("claudeRunnerSettings(job) deny = %v, want %v", jobCfg.Permissions.Deny, unattendedCfg.Permissions.Deny)
					}
				}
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

	// Verify jobEnv sets CLAUDE_CODE_DISABLE_AUTO_MEMORY=1 both under the
	// default production allowlist (where parent value is dropped) and when
	// explicitly passed via runnerEnvPass (--env).
	drv, err := claudeDriver(agentJob{CLI: "claude", Permission: "edit_run"}, "code", work)
	if err != nil {
		t.Fatal(err)
	}
	checkAutoMemEnv := func(label string) {
		t.Helper()
		cmd := procCommand(context.Background(), "env")
		cmd.Env = jobEnv([]string{claudeDisableAutoMemoryEnv + "=0", "PATH=/bin"}, drv.env, false)
		var hits []string
		for _, kv := range cmd.Environ() {
			if strings.HasPrefix(kv, claudeDisableAutoMemoryEnv+"=") {
				hits = append(hits, kv)
			}
		}
		if !slices.Equal(hits, []string{claudeDisableAutoMemoryEnv + "=1"}) {
			t.Errorf("%s: jobEnv %s entries = %v, want [1]", label, claudeDisableAutoMemoryEnv, hits)
		}
	}
	checkAutoMemEnv("default allowlist")
	prevPass := runnerEnvPass[claudeDisableAutoMemoryEnv]
	runnerEnvPass[claudeDisableAutoMemoryEnv] = true
	t.Cleanup(func() { runnerEnvPass[claudeDisableAutoMemoryEnv] = prevPass })
	checkAutoMemEnv("runnerEnvPass enabled")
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
	interactiveSession(t)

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
	// emits zero additionalContext when server has no dynamic notices, never
	// triggers kit sync, and still posts SessionStart telemetry.
	t.Setenv(runnerJobEnv, "1")
	t.Setenv(runnerReadJobEnv, "1")
	replyBody.Store(`{}`)
	before := hookCalls.Load()
	if got := runSessionStart(k.c, "sess-ro-1", "startup"); got != "" {
		t.Errorf("read-only runner SessionStart with empty reply emitted context: %q", got)
	}
	if hookCalls.Load() != before+1 {
		t.Errorf("read-only runner SessionStart did not send telemetry event")
	}
	if len(started) != 0 {
		t.Errorf("read-only runner SessionStart spawned background kit sync: %v", started)
	}

	// Read-only runner job still forwards server-recorded instructions/text
	// (which the server already recorded as InstrSent) without leaking
	// sessionHint or kit notes (audit 4836.1, 4836.7).
	replyBody.Store(`{"instructions":"Project coding rule","text":"Server note"}`)
	roDynamic := sessionStartContext(t, runSessionStart(k.c, "sess-ro-inst", "startup"))
	if !strings.Contains(roDynamic, "Project coding rule") || !strings.Contains(roDynamic, "Server note") {
		t.Errorf("read-only runner SessionStart dropped server instructions/text: %q", roDynamic)
	}
	for _, bad := range []string{askHint, "wp syntax", "From the agent kit", "Agent kit updated"} {
		if strings.Contains(roDynamic, bad) {
			t.Errorf("read-only runner SessionStart leaked interactive bloat %q: %q", bad, roDynamic)
		}
	}
	if len(started) != 0 {
		t.Errorf("read-only runner SessionStart spawned background kit sync: %v", started)
	}

	// Read-only via WAYPOINT_RUNNER_READ_ONLY=1 alone also suppresses interactive bloat.
	t.Setenv(runnerJobEnv, "")
	t.Setenv(runnerReadJobEnv, "")
	t.Setenv(runnerReadOnlyEnv, "1")
	replyBody.Store(`{}`)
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

	// A resumed runner session takes the same path: server instructions it
	// hasn't had yet go through, an empty reply stays empty (audit 4835.5).
	replyBody.Store(`{"instructions":"Resumed rule"}`)
	if got := sessionStartContext(t, runSessionStart(k.c, "sess-edit-resume", "resume")); !strings.Contains(got, "Resumed rule") {
		t.Errorf("writable runner resume dropped server instructions: %q", got)
	}
	replyBody.Store(`{}`)
	if got := runSessionStart(k.c, "sess-edit-resume-empty", "resume"); got != "" {
		t.Errorf("writable runner resume with empty reply emitted context: %q", got)
	}

	// A recorded pause is still told to a runner session, once.
	k.c.savePause(json.RawMessage(testPause))
	paused := sessionStartContext(t, runSessionStart(k.c, "sess-edit-pause", "startup"))
	if strings.TrimSpace(paused) == "" {
		t.Error("writable runner SessionStart dropped the pause notice")
	}
	for _, bad := range []string{askHint, "wp syntax"} {
		if strings.Contains(paused, bad) {
			t.Errorf("runner pause notice leaked interactive bloat %q: %q", bad, paused)
		}
	}
	if got := runSessionStart(k.c, "sess-edit-pause", "startup"); got != "" {
		t.Errorf("runner pause notice told twice: %q", got)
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

func TestDriversRelaxNullableRequiredSchemas(t *testing.T) {
	work := filepath.Join(t.TempDir(), "job-work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Real core.AuditSchema: Claude driver removes nullable refers_to from required
	// while keeping it in properties, and marks the read-only no-Bash env var.
	cdrv, err := claudeDriver(agentJob{CLI: "claude", Permission: "read", JSONSchema: core.AuditSchema}, "audit", work)
	if err != nil {
		t.Fatalf("claudeDriver: %v", err)
	}
	if cdrv.env[runnerReadJobEnv] != "1" || cdrv.env[runnerNoBashEnv] != "1" {
		t.Errorf("claude read driver env: %s=%q %s=%q, want both 1", runnerReadJobEnv, cdrv.env[runnerReadJobEnv], runnerNoBashEnv, cdrv.env[runnerNoBashEnv])
	}
	idx := slices.Index(cdrv.args, "--json-schema")
	if idx < 0 || idx+1 >= len(cdrv.args) {
		t.Fatalf("claudeDriver missing --json-schema: %v", cdrv.args)
	}
	var parsed struct {
		Required   []string `json:"required"`
		Properties struct {
			Findings struct {
				Items struct {
					Required   []string       `json:"required"`
					Properties map[string]any `json:"properties"`
				} `json:"items"`
			} `json:"findings"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(cdrv.args[idx+1]), &parsed); err != nil {
		t.Fatalf("claudeDriver schema invalid JSON: %v", err)
	}
	if !slices.Equal(parsed.Required, []string{"summary", "findings"}) {
		t.Errorf("top-level required = %v", parsed.Required)
	}
	items := parsed.Properties.Findings.Items
	if slices.Contains(items.Required, "refers_to") {
		t.Errorf("claudeDriver kept nullable refers_to in required: %v", items.Required)
	}
	for _, wantReq := range []string{"title", "path", "line", "severity", "problem", "confirm"} {
		if !slices.Contains(items.Required, wantReq) {
			t.Errorf("claudeDriver dropped non-nullable %q from required: %v", wantReq, items.Required)
		}
	}
	if _, ok := items.Properties["refers_to"]; !ok {
		t.Errorf("claudeDriver dropped refers_to from properties")
	}

	// 2. Real core.AuditSchema: Antigravity driver also relaxes refers_to out of required.
	oldGuard := agyReadGuard
	t.Cleanup(func() { agyReadGuard = oldGuard })
	agyReadGuard = func() error { return nil }
	agySchemaFile := filepath.Join(t.TempDir(), "agy.schema.json")
	adrv, err := antigravityDriver(agentJob{CLI: "antigravity", Permission: "read", JSONSchema: core.AuditSchema, SchemaFile: agySchemaFile}, "audit", work)
	if err != nil {
		t.Fatalf("antigravityDriver: %v", err)
	}
	if adrv.env[runnerReadOnlyEnv] != "1" {
		t.Errorf("antigravity read driver %s = %q, want 1", runnerReadOnlyEnv, adrv.env[runnerReadOnlyEnv])
	}
	rawAgy, err := os.ReadFile(agySchemaFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawAgy, &parsed); err != nil {
		t.Fatalf("antigravity schema invalid JSON: %v", err)
	}
	if slices.Contains(parsed.Properties.Findings.Items.Required, "refers_to") {
		t.Errorf("antigravityDriver kept nullable refers_to in required: %v", parsed.Properties.Findings.Items.Required)
	}

	// 3. Real core.AuditSchema: Codex driver preserves OpenAI strict mode verbatim
	// (refers_to stays in required) and does NOT set runnerNoBashEnv.
	codexSchemaFile := filepath.Join(t.TempDir(), "codex.schema.json")
	xdrv, err := codexDriver(agentJob{CLI: "codex", ReadOnly: true, JSONSchema: core.AuditSchema, SchemaFile: codexSchemaFile}, "audit", work)
	if err != nil {
		t.Fatalf("codexDriver: %v", err)
	}
	if xdrv.env[runnerNoBashEnv] != "" || xdrv.env[runnerReadOnlyEnv] != "" {
		t.Errorf("codex read driver must not set no-bash env markers: %v", xdrv.env)
	}
	rawCodex, err := os.ReadFile(codexSchemaFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawCodex) != core.AuditSchema {
		t.Errorf("codexDriver mutated strict AuditSchema:\ngot:  %s\nwant: %s", rawCodex, core.AuditSchema)
	}

	// 4. Scout schemas (LeafSchemaJSON, DedupSchemaJSON) MUST NOT be relaxed by
	// claudeDriver or antigravityDriver because scout's decodeStrictObject requires
	// every declared key even when null (Audit #5661.1).
	for name, raw := range map[string]string{
		"leaf":  scout.CompactSchema(scout.LeafSchemaJSON),
		"dedup": scout.CompactSchema(scout.DedupSchemaJSON),
	} {
		t.Run("scout_"+name, func(t *testing.T) {
			cd, err := claudeDriver(agentJob{CLI: "claude", Permission: "read", JSONSchema: raw}, "scout", work)
			if err != nil {
				t.Fatalf("claudeDriver: %v", err)
			}
			i := slices.Index(cd.args, "--json-schema")
			if i < 0 || i+1 >= len(cd.args) || cd.args[i+1] != raw {
				t.Errorf("claudeDriver mutated scout %s schema", name)
			}
			f := filepath.Join(t.TempDir(), "scout-"+name+".schema.json")
			if _, err := antigravityDriver(agentJob{CLI: "antigravity", Permission: "read", JSONSchema: raw, SchemaFile: f}, "scout", work); err != nil {
				t.Fatalf("antigravityDriver: %v", err)
			}
			gotAgy, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotAgy) != raw {
				t.Errorf("antigravityDriver mutated scout %s schema", name)
			}
		})
	}

	// 5. relaxNullableRequired edge branches: all-nullable required deletion,
	// combinator recursion (anyOf/oneOf/allOf), zero-properties guard, invalid JSON,
	// and non-nullable passthrough.
	allNullable := `{"type":"object","required":["opt"],"properties":{"opt":{"type":["string","null"]}}}`
	var outAll map[string]any
	if err := json.Unmarshal([]byte(relaxNullableRequired(allNullable)), &outAll); err != nil {
		t.Fatalf("allNullable unmarshal: %v", err)
	}
	if _, hasReq := outAll["required"]; hasReq {
		t.Errorf("all-nullable object retained empty required key: %v", outAll)
	}

	combinators := `{"anyOf":[{"type":"object","required":["a","b"],"properties":{"a":{"type":"string"},"b":{"type":["string","null"]}}}],` +
		`"oneOf":[{"type":"object","required":["c"],"properties":{"c":{"type":["integer","null"]}}}],` +
		`"allOf":[{"type":"object","required":["x"]}]}`
	var outComb map[string]any
	if err := json.Unmarshal([]byte(relaxNullableRequired(combinators)), &outComb); err != nil {
		t.Fatalf("combinators unmarshal: %v", err)
	}
	anyObj := outComb["anyOf"].([]any)[0].(map[string]any)
	if !slices.Equal(anyObj["required"].([]any), []any{"a"}) {
		t.Errorf("anyOf required = %v, want [a]", anyObj["required"])
	}
	oneObj := outComb["oneOf"].([]any)[0].(map[string]any)
	if _, hasReq := oneObj["required"]; hasReq {
		t.Errorf("oneOf all-nullable retained required: %v", oneObj)
	}
	allObj := outComb["allOf"].([]any)[0].(map[string]any)
	if !slices.Equal(allObj["required"].([]any), []any{"x"}) {
		t.Errorf("allOf zero-properties guard broke required: %v", allObj["required"])
	}

	if bad := "{not-json"; relaxNullableRequired(bad) != bad {
		t.Errorf("invalid JSON was mutated")
	}
	plain := `{"type":"object","required":["ok"],"properties":{"ok":{"type":"boolean"}}}`
	if got := relaxNullableRequired(plain); got != plain {
		t.Errorf("relaxNullableRequired mutated plain schema: %s", got)
	}
}
