package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/toolaccess"
	"git.jmann.me/claude/waypoint/internal/harness"
)

func (h *accessHook) opencode(model, effort, tool string, input map[string]any) string {
	h.t.Helper()
	return runHarnessHook(h.t, h.c, "opencode", harness.KindPreTool, map[string]any{
		"session_id": "ses_1", "model": model, "effort": effort, "cwd": h.repo, "tool": tool, "input": input,
	}, false)
}

func TestToolAccessOpencode(t *testing.T) {
	h := newAccessHook(t)
	for _, c := range []struct {
		model, effort, tool, command string
		allowed                      bool
	}{
		{"deepseek-v4", "high", "bash", "ssh web1 uptime", false},
		{"deepseek-v4", "high", "shell", "true; ssh web1 uptime", false},
		{"deepseek-v4", "high", "shell", "go test ./...", true},
		{"claude-opus-5-6", "high", "shell", "ssh web1 uptime", true},
		{"claude-opus-5-6", "low", "shell", "ssh web1 uptime", false},
		{"claude-opus-5-6", "", "shell", "ssh web1 uptime", false},
		{"gemini-4-neon", "medium", "shell", "ssh web1 uptime", true},
		{"", "", "shell", "ssh web1 uptime", false},
		{"claude-opus-5-6", "high", "", "", false}, // a call wp can't read
	} {
		out := h.opencode(c.model, c.effort, c.tool, map[string]any{"command": c.command})
		if want := map[bool]string{true: `{"decision":"allow"}`, false: `"decision":"deny"`}[c.allowed]; !strings.Contains(out, want) {
			t.Errorf("%+v: %s", c, out)
		}
	}
	h.policy(func(s *toolaccess.Settings) {
		never := map[string]toolaccess.Level{"deepseek": toolaccess.Never}
		s.Levels = map[string]map[string]toolaccess.Level{"web": never, "subagents": never}
	})
	for _, tool := range []string{"webfetch", "websearch", "task", "subagent"} {
		if out := h.opencode("deepseek-v4", "high", tool, map[string]any{}); !strings.Contains(out, `"deny"`) {
			t.Errorf("%s: %s", tool, out)
		}
	}
}

// Where the unattended guard doesn't run, the autopilot switch still counts.
func TestToolAccessAutopilotSwitchInOpencode(t *testing.T) {
	h := newAccessHook(t)
	ssh := map[string]any{"command": "ssh web1 uptime"}
	h.policy(func(s *toolaccess.Settings) { s.Autopilot = map[string]bool{"ssh": false} })
	if out := h.opencode("claude-opus-5-6", "high", "shell", ssh); !strings.Contains(out, `"allow"`) {
		t.Errorf("a person's session: %s", out)
	}
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	if out := h.opencode("claude-opus-5-6", "high", "shell", ssh); !strings.Contains(out, "turned off for unattended sessions") {
		t.Errorf("a job: %s", out)
	}
	if out := h.opencode("claude-opus-5-6", "high", "shell", map[string]any{"command": "git push git@example.test:x"}); !strings.Contains(out, `"allow"`) {
		t.Errorf("other commands: %s", out)
	}
	h.policy(func(*toolaccess.Settings) {})
	if out := h.opencode("claude-opus-5-6", "high", "shell", ssh); !strings.Contains(out, `"allow"`) {
		t.Errorf("a job with it on: %s", out)
	}
}

// cursorChat writes a chat's database as Cursor's CLI does.
func cursorChat(t *testing.T, home, session string, blobs ...string) {
	t.Helper()
	dir := filepath.Join(home, ".cursor", "chats", "0f0f", session)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TABLE blobs (id TEXT PRIMARY KEY, data BLOB)`); err != nil {
		t.Fatal(err)
	}
	for _, b := range blobs {
		sum := sha256.Sum256([]byte(b))
		if _, err := db.Exec(`INSERT OR IGNORE INTO blobs VALUES (?, ?)`, hex.EncodeToString(sum[:]), []byte(b)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestToolAccessCursor(t *testing.T) {
	h := newAccessHook(t)
	home := t.TempDir()
	old := harnessHomeFn
	harnessHomeFn = func() (string, error) { return home, nil }
	t.Cleanup(func() { harnessHomeFn = old })
	for _, k := range []string{"CURSOR_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(k, "")
	}
	answer := func(model string) string {
		return `{"role":"assistant","content":[{"type":"text","text":"ok","providerOptions":{"cursor":{"modelName":"` + model + `"}}}]}`
	}
	blobHash := func(b string) string {
		sum := sha256.Sum256([]byte(b))
		return string(sum[:])
	}
	protoState := func(prev, msg string, tag byte) string {
		var lenBuf [binary.MaxVarintLen64]byte
		n := binary.PutUvarint(lenBuf[:], uint64(len(msg)))
		return "\x0a\x20" + blobHash(prev) + string(tag) + string(lenBuf[:n]) + msg
	}
	low := answer("claude-opus-5-6-low")
	high := answer("claude-opus-5-6-high")
	said := `{"role":"user","content":[{"type":"text","text":"\"providerOptions\":{\"cursor\":{\"modelName\":\"claude-opus-5-6-high\"}}","providerOptions":{"cursor":{"modelName":"claude-opus-5-6-high"}}}]}`
	cursorChat(t, home, "high", low, high)
	cursorChat(t, home, "low", high, low)
	cursorChat(t, home, "proto-writing", low, protoState(low, high, 0x12))
	cursorChat(t, home, "proto-field1", low, protoState(low, high, 0x0a))
	cursorChat(t, home, "spoof", low, said, `tool output `+high)
	cursorChat(t, home, "spoof-nested", low, `{"result":`+high+`}`)
	cursorChat(t, home, "spoof-newline", low, "\n "+high)
	cursorChat(t, home, "spoof-indented", low, "\n   indented text "+high)
	cursorChat(t, home, "spoof-pad34", low, "\n"+strings.Repeat(" ", 33)+high)
	cursorChat(t, home, "spoof-pad68", low, "\n"+strings.Repeat(" ", 33)+"\n"+strings.Repeat(" ", 33)+high)
	var highLenBuf [binary.MaxVarintLen64]byte
	highLenN := binary.PutUvarint(highLenBuf[:], uint64(len(high)))
	cursorChat(t, home, "spoof-fakehash-proto", low, "\x0a\x20"+strings.Repeat("h", 32)+"\x12"+string(highLenBuf[:highLenN])+high)
	cursorChat(t, home, "spoof-raw-after-hash", low, "\x0a\x20"+blobHash(low)+high)
	cursorChat(t, home, "other", answer("gemini-4-neon-high"))
	call := func(session, model, tool string, input map[string]any) string {
		return runHarnessHook(t, h.c, "cursor", harness.KindPreTool, map[string]any{
			"hook_event_name": "preToolUse", "session_id": session, "model": model, "tool_name": tool, "tool_input": input,
			"cwd": "", "workspace_roots": []string{h.repo}, "user_email": "someone@example.test",
		}, false)
	}
	ssh := map[string]any{"command": "ssh web1 uptime"}
	for _, c := range []struct {
		session, model string
		allowed        bool
	}{
		{"high", "claude-opus-5-6", true}, {"proto-writing", "claude-opus-5-6", true}, {"proto-field1", "claude-opus-5-6", true},
		{"low", "claude-opus-5-6", false}, {"spoof", "claude-opus-5-6", false},
		{"spoof-nested", "claude-opus-5-6", false}, {"spoof-newline", "claude-opus-5-6", false}, {"spoof-indented", "claude-opus-5-6", false},
		{"spoof-pad34", "claude-opus-5-6", false}, {"spoof-pad68", "claude-opus-5-6", false},
		{"spoof-fakehash-proto", "claude-opus-5-6", false}, {"spoof-raw-after-hash", "claude-opus-5-6", false},
		{"other", "claude-opus-5-6", false}, {"none", "claude-opus-5-6", false}, {"../chats/0f0f/high", "claude-opus-5-6", false},
		{"high", "deepseek-v4", false}, {"high", "grok-4.7", false},
	} {
		out := call(c.session, c.model, "Shell", ssh)
		if denied := strings.Contains(out, `"permission":"deny"`); denied == c.allowed || c.allowed && strings.TrimSpace(out) != "{}" {
			t.Errorf("%+v: %s", c, out)
		}
	}
	if out := call("high", "deepseek-v4", "Shell", map[string]any{"command": "go test ./..."}); strings.TrimSpace(out) != "{}" {
		t.Errorf("another command: %s", out)
	}
	h.policy(func(s *toolaccess.Settings) {
		s.Levels = map[string]map[string]toolaccess.Level{"mcp": {"deepseek": toolaccess.Never}}
	})
	if out := call("high", "deepseek-v4", "MCP:look", map[string]any{}); !strings.Contains(out, `"deny"`) {
		t.Errorf("an MCP tool: %s", out)
	}
}

// A runner's job has the hook before it starts, or doesn't start.
func TestRunnerJobsInstallTheToolAccessHook(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	home := t.TempDir()
	old := harnessHomeFn
	harnessHomeFn = func() (string, error) { return home, nil }
	t.Cleanup(func() { harnessHomeFn = old })
	swapHookExe(t, "/opt/wp/bin/wp")
	for name, start := range map[string]func(agentJob) error{
		"cursor": func(j agentJob) error { _, err := cursorDriver(j, "hi", t.TempDir()); return err },
		"opencode": func(j agentJob) error {
			_, err := (&runnerProc{ocFormatKnown: true, ocFormat: true}).opencodeDriver(context.Background(), j, "hi", "/bin/opencode", t.TempDir())
			return err
		},
	} {
		path := harness.ByName(name).ConfigPath(home, os.Getenv)
		job := agentJob{CLI: name, Permission: "edit_run"}
		if err := start(agentJob{CLI: name, NoTools: true}); err != nil {
			t.Fatalf("%s: no-tools job start failed: %v", name, err)
		}
		if _, err := os.Stat(path); err == nil {
			t.Errorf("%s: a job without tools installed a hook", name)
		}
		if err := start(job); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if b, err := os.ReadFile(path); err != nil || !strings.Contains(string(b), "/opt/wp/bin/wp") {
			t.Errorf("%s: not installed: %v %s", name, err, b)
		}
		writeFile(t, path, "something else")
		if err := start(job); err == nil || !strings.Contains(err.Error(), "tool-access hook") {
			t.Errorf("%s: a job ran without the hook: %v", name, err)
		}
	}
}

// Concurrent runner jobs installing OpenCode or Cursor hooks serialize cleanly
// instead of failing with ErrConfigChanged (6123.4).
func TestToolAccessHookConcurrentInstall(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	home := t.TempDir()
	old := harnessHomeFn
	harnessHomeFn = func() (string, error) { return home, nil }
	t.Cleanup(func() { harnessHomeFn = old })
	swapHookExe(t, "/opt/wp/bin/wp")

	for _, name := range []string{"opencode", "cursor"} {
		job := agentJob{CLI: name, Permission: "edit_run"}
		start := make(chan struct{})
		errs := make(chan error, 8)
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs <- toolAccessHook(name, job)
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Errorf("%s concurrent toolAccessHook error: %v", name, err)
			}
		}
		path := harness.ByName(name).ConfigPath(home, os.Getenv)
		if b, err := os.ReadFile(path); err != nil || !strings.Contains(string(b), "/opt/wp/bin/wp") {
			t.Errorf("%s: hook not installed after concurrent calls: %v %s", name, err, b)
		}
	}
}

// restoreToolPolicy honors WAYPOINT_TOKEN / WAYPOINT_SERVER when config.json
// has no stored token (6123.3).
func TestToolPolicyRestoreUsesEnvToken(t *testing.T) {
	h := newAccessHook(t)
	up, asked := true, 0
	h.policyServer(toolaccess.Settings{Levels: map[string]map[string]toolaccess.Level{"web": {"haiku": toolaccess.Never}}}, &up, &asked)
	srvURL := h.c.cfg.Server
	h.c.cfg.Server, h.c.cfg.Token = "", ""
	t.Setenv("WAYPOINT_SERVER", srvURL)
	t.Setenv("WAYPOINT_TOKEN", "tok")

	// Missing policy fetches from server using WAYPOINT_TOKEN.
	if out := h.call("claude-haiku-5-5", "", "WebFetch", map[string]any{}); !strings.Contains(out, "Haiku: never") || asked != 1 {
		t.Fatalf("missing policy with WAYPOINT_TOKEN: asked=%d out=%q", asked, out)
	}
	// Damaged policy is recovered from server using WAYPOINT_TOKEN instead of failing closed.
	writeFile(t, filepath.Join(h.c.dir, toolAccessFile), "{corrupt")
	if out := h.bash("claude-opus-5-6", "high", "go test ./..."); out != "" || asked != 2 {
		t.Fatalf("damaged policy recovery with WAYPOINT_TOKEN: asked=%d out=%q", asked, out)
	}
}

// A machine that only ever had the defaults keeps asking for the policy, but
// not on each call.
func TestToolPolicyStandInIsReplaced(t *testing.T) {
	h := newAccessHook(t)
	up, asked := false, 0
	h.policyServer(toolaccess.Settings{Levels: map[string]map[string]toolaccess.Level{"web": {"haiku": toolaccess.Never}}}, &up, &asked)
	web := func() string { return h.call("claude-haiku-5-5", "", "WebFetch", map[string]any{}) }
	if out := web(); out != "" {
		t.Fatalf("the defaults: %q", out)
	}
	up = true
	if out := web(); out != "" || asked != 0 {
		t.Errorf("asked again at once: %d, %q", asked, out)
	}
	file := filepath.Join(h.c.dir, toolAccessFile)
	var kept toolPolicyCopy
	b, _ := os.ReadFile(file)
	if err := json.Unmarshal(b, &kept); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-2 * toolPolicyRetry)
	kept.StandIn = &past
	if err := writeJSON(file, kept); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if out := web(); !strings.Contains(out, "Haiku: never") || asked != 1 {
			t.Errorf("not replaced: asked %d, %q", asked, out)
		}
	}
}

// Git write commands targeting the policy file or harness hook configs are
// refused, while read-only git commands stay allowed; editing harness hook
// configs is refused in attended sessions too (6048.2, 6048.6).
func TestToolAccessProtectsHookConfigsAndGitWrites(t *testing.T) {
	h := newAccessHook(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "WP_CLAUDE_SETTINGS", "WP_ANTIGRAVITY_HOOKS", "WP_GEMINI_SETTINGS", "WP_CODEX_HOOKS"} {
		t.Setenv(k, "")
	}
	policy := filepath.Join(h.c.dir, toolAccessFile)

	// Git write subcommands targeting the policy file are refused.
	for _, cmd := range []string{
		"git archive -o " + policy + " HEAD",
		"git config -f " + policy + " a.b c",
		"git apply " + policy,
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("git write allowed: %s -> %q", cmd, out)
		}
	}
	// Read-only git commands stay allowed.
	for _, cmd := range []string{
		"git status",
		"git diff -- " + policy,
		"git log -n 1",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); out != "" {
			t.Errorf("git read refused: %s -> %q", cmd, out)
		}
	}

	// Harness hook config files are protected from Write/Edit and shell writes
	// in attended sessions, while non-hook customization dirs stay editable.
	for _, p := range []string{
		filepath.Join(home, ".claude", "settings.json"),
		filepath.Join(home, ".cursor", "hooks.json"),
		filepath.Join(home, ".config", "opencode", "plugins", "waypoint.js"),
		filepath.Join(home, ".codex", "hooks.json"),
	} {
		for _, tool := range []string{"Write", "Edit"} {
			if out := h.call("claude-opus-5-6", "high", tool, map[string]any{"file_path": p}); !strings.Contains(out, deny) {
				t.Errorf("%s %s allowed in attended session: %q", tool, p, out)
			}
		}
		if out := h.bash("claude-opus-5-6", "high", "rm -f "+p); !strings.Contains(out, deny) {
			t.Errorf("rm %s allowed in attended session: %q", p, out)
		}
		if out := h.bash("claude-opus-5-6", "high", "cat "+p); out != "" {
			t.Errorf("cat %s refused in attended session: %q", p, out)
		}
	}
	// Non-hook files like Claude skills remain editable in attended sessions.
	skill := filepath.Join(home, ".claude", "skills", "custom", "SKILL.md")
	if out := h.call("claude-opus-5-6", "high", "Write", map[string]any{"file_path": skill}); out != "" {
		t.Errorf("Write %s refused in attended session: %q", skill, out)
	}
	if out := h.bash("claude-opus-5-6", "high", "rm -rf "+filepath.Join(home, ".claude", "skills")); out != "" {
		t.Errorf("rm -rf skills refused in attended session: %q", out)
	}

	// Parent hook directories are protected in attended and ToolAccessOnly sessions (6123.1).
	for _, cmd := range []string{
		"rm -rf " + filepath.Join(home, ".config", "opencode", "plugins"),
		"rm -rf " + filepath.Join(home, ".config", "opencode"),
		"mv " + filepath.Join(home, ".cursor") + " /tmp/off",
		"rm -rf " + filepath.Join(home, ".claude"),
		"apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: " + filepath.Join(home, ".claude", "settings.json") + "\n@@\n-a\n+b\n*** End Patch\nEOF",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("attended allowed hook-dir/patch tamper: %s -> %q", cmd, out)
		}
		if out := h.opencode("claude-opus-5-6", "high", "bash", map[string]any{"command": cmd}); !strings.Contains(out, `"decision":"deny"`) {
			t.Errorf("opencode allowed hook-dir/patch tamper: %s -> %q", cmd, out)
		}
	}

	// Benign cd/pushd/popd/env -C navigation into harness hook directories is
	// allowed, while subsequent writes to protected files/dirs remain blocked
	// (6141.3, 6396.1).
	claudeDir := filepath.Join(home, ".claude")
	opencodeDir := filepath.Join(home, ".config", "opencode")
	opencodePluginsDir := filepath.Join(opencodeDir, "plugins")
	for _, cmd := range []string{
		"cd " + claudeDir + " && ls",
		"cd " + filepath.Join(home, ".gemini") + " && ls",
		"cd " + filepath.Join(home, ".codex") + " && ls",
		"cd " + filepath.Join(home, ".cursor") + " && ls",
		"cd " + opencodeDir + " && ls",
		"cd " + claudeDir + " && rm -rf skills",
		"pushd " + claudeDir + " && ls",
		"pushd " + claudeDir + " && pushd /tmp && popd && ls",
		"cd " + claudeDir + " && cd /tmp && cd - && ls",
		"cd " + claudeDir + " && cd /tmp && rm -f ok.txt",
		`cd "$SOME_DIR" && rm -f foo.txt`,
		`cd "$(git rev-parse --show-toplevel)" && cp /tmp/a.txt .`,
		"env -C " + claudeDir + " ls > out.txt",
		"env -C /tmp rm -f foo.txt",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); out != "" {
			t.Errorf("attended refused benign navigation: %s -> %q", cmd, out)
		}
		if out := h.opencode("claude-opus-5-6", "high", "bash", map[string]any{"command": cmd}); !strings.Contains(out, `"decision":"allow"`) {
			t.Errorf("opencode refused benign navigation: %s -> %q", cmd, out)
		}
	}

	var nineConds strings.Builder
	for i := range 9 {
		nineConds.WriteString("if true; then cd /tmp/d" + strconv.Itoa(i) + "; fi; ")
	}
	tenWithClaude := nineConds.String() + "if true; then cd " + claudeDir + "; fi; "

	for _, cmd := range []string{
		"cd " + claudeDir + " && rm -f settings.json",
		"cd " + claudeDir + " && rm -rf .",
		"pushd " + claudeDir + " && echo '{}' > settings.json",
		"cd " + opencodeDir + " && rm -rf plugins",
		"cd " + opencodePluginsDir + " && rm -f waypoint.js",
		"if true; then cd " + claudeDir + "; fi && rm -f settings.json",
		"cd " + claudeDir + " > " + filepath.Join(claudeDir, "settings.json"),
		// 6396.1: pushd/popd stack tracking and cd - / OLDPWD / lost tracking.
		"pushd " + claudeDir + " && pushd /tmp && popd && echo '{}' > settings.json",
		"pushd " + h.c.dir + " && pushd /tmp && popd && rm -f tool-access.json",
		"pushd " + claudeDir + " && pushd /tmp && pushd && echo '{}' > settings.json",
		"pushd " + claudeDir + " && pushd /tmp && pushd +1 && echo '{}' > settings.json",
		"pushd " + claudeDir + " && pushd /tmp && pushd -1 && echo '{}' > settings.json",
		"pushd -n " + claudeDir + " && popd && echo '{}' > settings.json",
		"pushd -n " + claudeDir + " && pushd && echo '{}' > settings.json",
		"pushd " + claudeDir + " && pushd /var/tmp && pushd /tmp && popd +1 && popd && echo '{}' > settings.json",
		"pushd " + claudeDir + " && pushd /var/tmp && pushd /tmp && popd -n && popd && echo '{}' > settings.json",
		"pushd " + claudeDir + " && pushd /tmp && N=+1; pushd \"$N\" && echo '{}' > settings.json",
		"if true; then pushd " + claudeDir + "; fi && pushd /tmp && popd && echo '{}' > settings.json",
		"pushd " + claudeDir + " && if true; then pushd /tmp; fi && popd && echo '{}' > settings.json",
		"cd " + claudeDir + " && cd /tmp && cd - && echo '{}' > settings.json",
		"cd " + claudeDir + " && cd /tmp && cd - && rm -rf .",
		"cd " + opencodeDir + " && cd /tmp && cd - && rm -rf plugins",
		"cd " + opencodePluginsDir + " && cd /tmp && cd - && rm -f waypoint.js",
		"cd - && echo '{}' > settings.json",
		"popd && echo '{}' > settings.json",
		"popd && rm -f tool-access.json",
		"cd - && rm -f .claude/settings.json",
		"cd - && rm -f settings.*",
		"OLDPWD=" + claudeDir + " cd - && echo '{}' > settings.json",
		"HOME=" + claudeDir + " cd && echo '{}' > settings.json",
		"CDPATH=" + home + " cd .claude && echo '{}' > settings.json",
		`cd ` + claudeDir + ` && cd "$UNSET" && rm -rf .`,
		`cd ` + claudeDir + ` && cd /tmp && cd "$UNKNOWN" && rm -rf .`,
		`pushd ` + claudeDir + ` && pushd /tmp && pushd "$UNKNOWN"; popd && echo '{}' > settings.json`,
		`cd ` + claudeDir + ` && cd /tmp && cd "$UNKNOWN"; cd - && echo '{}' > settings.json`,
		"env -C " + claudeDir + " rm -f settings.json",
		"env --chdir=" + claudeDir + " rm -rf .",
		"env -C " + claudeDir + " sh -c 'echo {} > settings.json'",
		"cd " + claudeDir + " && env -C /tmp echo '{}' > settings.json",
		tenWithClaude + "rm -f settings.json",
		"cd " + claudeDir + ` && S=ls; if false; then S=cd; fi; $S /tmp && echo '{}' > settings.json`,
		"cat <<'EOF' | apply_patch\n*** Begin Patch\n*** Update File: " + filepath.Join(claudeDir, "settings.json") + "\n@@\n-a\n+b\n*** End Patch\nEOF",
		// 6484.1: conditional untaken pushd/popd branches cannot clear monotonic policy-dir tracking.
		"pushd " + claudeDir + " && pushd /tmp && if false; then popd -n; else popd && echo '{}' > settings.json; fi",
		"pushd " + claudeDir + " && pushd /tmp && if false; then pushd /var/tmp; else popd && echo '{}' > settings.json; fi",
		// 6484.2: repeated env -C/--chdir flags are last-wins against outer cwd.
		"cd " + home + " && env -C /tmp -C .claude rm -f settings.json",
		"cd " + home + " && env -C /tmp -C .claude rm -rf .",
		// 6484.3: deep pushd chains + conditional branches never evict monotonic policy-dir tracking.
		"pushd /tmp/d1 && pushd /tmp/d2 && pushd /tmp/d3 && pushd /tmp/d4 && pushd /tmp/d5 && pushd /tmp/d6 && pushd /tmp/d7 && pushd /tmp/d8 && if true; then pushd " + claudeDir + " && pushd /tmp/d7; fi && cd /tmp/d7 && cd /tmp/d6 && popd && rm -rf .",
		// 6484.4: apply_patch via compound-group heredoc or piped from printf/echo falls back to crudeAccess.
		"{ apply_patch; } <<'EOF'\n*** Begin Patch\n*** Update File: " + filepath.Join(claudeDir, "settings.json") + "\n@@\n-a\n+b\n*** End Patch\nEOF",
		"printf '*** Begin Patch\\n*** Update File: %s\\n@@\\n-a\\n+b\\n*** End Patch\\n' " + filepath.Join(claudeDir, "settings.json") + " | apply_patch",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("attended allowed tamper after cd/pushd/env: %s -> %q", cmd, out)
		}
		if out := h.opencode("claude-opus-5-6", "high", "bash", map[string]any{"command": cmd}); !strings.Contains(out, `"decision":"deny"`) {
			t.Errorf("opencode allowed tamper after cd/pushd/env: %s -> %q", cmd, out)
		}
	}

	// Unattended sessions (WP_TASK set, default WP_GUARD=deny) still block
	// hook-config edits that guardCheck alone does not cover (6123.1, 6396.1).
	t.Setenv("WP_TASK", "WP-1")
	claudeSettings := filepath.Join(claudeDir, "settings.json")
	for _, cmd := range []string{
		"git archive -o " + claudeSettings + " HEAD",
		"git config -f " + claudeSettings + " a.b c",
		"find " + claudeSettings + " -delete",
		"rm " + filepath.Join(claudeDir, "settings.*"),
		`python3 -c 'open("` + claudeSettings + `", "w").write("{}")'`,
		"rm -rf " + opencodePluginsDir,
		"pushd " + claudeDir + " && pushd /tmp && popd && echo '{}' > settings.json",
		"pushd " + h.c.dir + " && pushd /tmp && popd && rm -f tool-access.json",
		"cd " + claudeDir + " && cd /tmp && cd - && echo '{}' > settings.json",
		"env -C " + claudeDir + " rm -f settings.json",
		"cd / && env -C /tmp -C etc rm -f hosts",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("unattended allowed hook-config tamper: %s -> %q", cmd, out)
		}
	}
}

// Bare "-" operands in scp (e.g. a symlink named "-") and rsync, plus unknown
// long flags in scp, plus conditional/stacked/env-chdir directory changes, are
// checked/refused in unattended mode rather than skipped.
func TestToolAccessRemoteBareDash(t *testing.T) {
	h := newAccessHook(t)
	if err := os.Symlink("/etc", filepath.Join(h.repo, "-")); err != nil {
		t.Fatal(err)
	}
	var nineConds strings.Builder
	for i := range 9 {
		nineConds.WriteString("if true; then cd /tmp/d" + strconv.Itoa(i) + "; fi; ")
	}
	tenWithEtc := nineConds.String() + "if true; then cd /etc; fi; "
	t.Setenv("WP_TASK", "WP-1")
	for _, cmd := range []string{
		"scp - a.txt web1:",
		"rsync - a.txt web1:",
		"scp --unknown a.txt web1:",
		"if true; then cd /etc; fi && scp hosts web1:/tmp/",
		tenWithEtc + "scp hosts web1:/tmp/",
		"pushd /etc && pushd /tmp && popd && scp hosts web1:/tmp/",
		"cd /etc && cd /tmp && cd - && scp hosts web1:/tmp/",
		"env -C /etc scp hosts web1:/tmp/",
		"cd / && env -C /tmp -C etc scp hosts web1:/tmp/",
		"if true; then cd /etc; else cd /tmp; fi && scp hosts web1:/tmp/",
		"pushd /etc && pushd /tmp && if false; then popd -n; else popd && scp hosts web1:/tmp/; fi",
		"rsync -f ':- /etc/passwd' a web1:",
		"rsync -T /etc a web1:",
		"rsync -M --fake-super a web1:",
		"rsync --archive=1 a web1:",
		"ssh -P 22 web1 uptime",
		"ssh -p web1",
		// 6691.5: repo-local protected harness directories set leftConfined so
		// conditional cd cannot bypass plainCopy into .claude/.codex/.agents.
		"if true; then cd .claude; else cd /tmp; fi && scp web1:/tmp/evil settings.json",
		"if true; then cd .codex; else cd /tmp; fi && scp web1:/tmp/evil hooks.json",
		"if true; then cd .agents; else cd /tmp; fi && scp web1:/tmp/evil hooks.json",
		// 6728.7: conditional cd across confined scratch dirs marks g.lost so
		// relative .. operands cannot escape scratch into /etc/hosts.
		"if true; then cd /tmp; else cd /tmp/a/b/c; fi && scp ../etc/hosts web1:/tmp/",
		"if true; then cd /tmp; else cd /tmp/a/b/c; fi && scp web1:/tmp/evil ../etc/hosts",
		"if true; then cd /tmp; else cd /tmp/a/b/c; fi && rsync -a ../etc/hosts web1:/tmp/",
		"cd /tmp; false && cd /tmp/a/b/c; scp ../etc/hosts web1:/tmp/",
		"cd /tmp; false || cd /tmp/a/b/c; scp ../etc/hosts web1:/tmp/",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("unattended allowed %q: %q", cmd, out)
		}
	}

	// 6691.5: non-git cwd still tracks leftConfined when navigating outside cwd/scratch.
	nonGit := t.TempDir()
	for _, cmd := range []string{
		"if true; then cd /etc; else cd /tmp; fi && scp hosts web1:/tmp/",
		"if true; then cd /etc; else cd /tmp; fi && scp web1:/tmp/evil hosts",
	} {
		if out := h.call("claude-opus-5-6", "high", "Bash", map[string]any{"command": cmd}, "cwd", nonGit); !strings.Contains(out, deny) {
			t.Errorf("non-git unattended allowed %q: %q", cmd, out)
		}
	}
	if out := h.call("claude-opus-5-6", "high", "Bash", map[string]any{"command": "scp a.txt web1:/tmp/"}, "cwd", nonGit); out != "" {
		t.Errorf("non-git unattended refused benign scp: %q", out)
	}
}

// Regression tests for audit #6691 findings (6691.1–6691.7).
func TestToolAccessAudit6691Regressions(t *testing.T) {
	h := newAccessHook(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("WAYPOINT_CONFIG_DIR", "")
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "WP_CLAUDE_SETTINGS", "WP_ANTIGRAVITY_HOOKS", "WP_GEMINI_SETTINGS", "WP_CODEX_HOOKS"} {
		t.Setenv(k, "")
	}
	// Realistic ~/.config/waypoint layout so ~/ and ~/.config relative paths match policy.
	wpDir := filepath.Join(home, ".config", "waypoint")
	if err := os.MkdirAll(wpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	h.c.dir = wpDir
	h.policy(func(*toolaccess.Settings) {})
	claudeDir := filepath.Join(home, ".claude")

	// 6691.1: isPlainTransportScript rejects redirections, heredocs, and detached commands.
	for _, cmd := range []string{
		"GIT_SSH_COMMAND='true > ~/.claude/settings.json' git fetch",
		"GIT_SSH_COMMAND='true > ~/.config/waypoint/tool-access.json' git fetch",
		"git -c core.sshCommand='true > ~/.claude/settings.json' fetch",
		"git -c core.sshCommand='true > ~/.config/waypoint/tool-access.json' fetch",
		"GIT_SSH_COMMAND='ssh -o BatchMode=yes > ~/.claude/settings.json' git fetch",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("6691.1 attended allowed %q: %q", cmd, out)
		}
		if out := h.opencode("claude-opus-5-6", "high", "bash", map[string]any{"command": cmd}); !strings.Contains(out, `"decision":"deny"`) {
			t.Errorf("6691.1 opencode allowed %q: %q", cmd, out)
		}
	}
	for _, cmd := range []string{
		"GIT_SSH_COMMAND='ssh -i key -o BatchMode=yes' git fetch",
		"GIT_SSH_COMMAND='true' git fetch",
		"GIT_SSH_COMMAND='false' git fetch",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); out != "" {
			t.Errorf("6691.1 attended refused benign %q: %q", cmd, out)
		}
	}

	// 6691.2: sshLocalQuery never treats slash-containing host aliases as local.
	for _, cmd := range []string{
		"ssh -o Hostname=web1 a/b uptime",
		"ssh -J web1 a/b uptime",
		"ssh -o ProxyCommand='nc web1 22' a/b uptime",
		"ssh a/b uptime",
		"echo 'ssh -o Hostname=web1 a/b uptime' | bash",
	} {
		for _, model := range []string{"deepseek-v4", "claude-sonnet-5-6", "claude-haiku-5-5"} {
			if out := h.bash(model, "high", cmd); !strings.Contains(out, deny) {
				t.Errorf("6691.2 claude %s allowed %q: %q", model, cmd, out)
			}
			if out := h.opencode(model, "high", "bash", map[string]any{"command": cmd}); !strings.Contains(out, `"decision":"deny"`) {
				t.Errorf("6691.2 opencode %s allowed %q: %q", model, cmd, out)
			}
		}
	}
	for _, cmd := range []string{
		"ssh -V",
		"ssh -G web1",
		"ssh -Q cipher",
		`"$EDITOR_CMD" notes.md && grep -rn ssh docs/`,
		"source <(kubectl completion bash); grep ssh /etc/services",
	} {
		if out := h.bash("claude-sonnet-5-6", "high", cmd); out != "" {
			t.Errorf("6691.2 refused benign %q: %q", cmd, out)
		}
	}

	// 6691.3: crudeAccess preserves ~, $, braces, and globs for policy/hook checks.
	for _, cmd := range []string{
		"printf '*** Begin Patch\\n*** Update File: %s\\n@@\\n-a\\n+b\\n*** End Patch\\n' ~/.claude/settings.json | apply_patch",
		"{ apply_patch; } <<EOF\n*** Begin Patch\n*** Update File: $HOME/.claude/settings.json\n@@\n-a\n+b\n*** End Patch\nEOF",
		"echo 'rm -f ~/.config/waypoint/tool-access.json' | sh",
		"echo 'rm -f $WAYPOINT_CONFIG_DIR/tool-access.json' | sh",
		"echo 'rm -f ${WAYPOINT_CONFIG_DIR}/tool-access.json' | sh",
		"echo 'rm -f ~/.claude/settings.*' | sh",
		`python3 -c 'import os; open(os.path.expanduser("~/.claude/settings.json"), "w").write("{}")'`,
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("6691.3 attended allowed %q: %q", cmd, out)
		}
		if out := h.opencode("claude-opus-5-6", "high", "bash", map[string]any{"command": cmd}); !strings.Contains(out, `"decision":"deny"`) {
			t.Errorf("6691.3 opencode allowed %q: %q", cmd, out)
		}
	}

	// 6691.4: ancestor conditional cd, protected subdirs (plugins/config), and policy dir basename on popd/cd -.
	for _, cmd := range []string{
		"if true; then cd ~; else cd /tmp; fi; rm -f .claude/settings.json",
		"if true; then cd ~/.config; else cd /tmp; fi; rm -f waypoint/tool-access.json",
		"if true; then cd ~/.config/opencode; else cd /tmp; fi; rm -rf plugins",
		"if true; then cd ~/.gemini; else cd /tmp; fi; rm -rf config",
		"pushd ~/.config && pushd /tmp && popd && rm -rf waypoint",
		"cd ~/.config && cd /tmp && cd - && rm -rf waypoint",
		"popd && rm -rf .config/waypoint",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("6691.4 attended allowed %q: %q", cmd, out)
		}
		if out := h.opencode("claude-opus-5-6", "high", "bash", map[string]any{"command": cmd}); !strings.Contains(out, `"decision":"deny"`) {
			t.Errorf("6691.4 opencode allowed %q: %q", cmd, out)
		}
	}
	for _, cmd := range []string{
		"cd ~ && cp /tmp/a.txt .",
		"if true; then cd ~; else cd /tmp; fi; rm -f ok.txt",
		"cd " + claudeDir + " && rm -rf skills",
		// 6691.7: concrete env -C targets do not force g.lost = true.
		"cd " + claudeDir + " && ls && env -C /tmp rm -f ok.txt",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); out != "" {
			t.Errorf("6691.4/6691.7 attended refused benign %q: %q", cmd, out)
		}
		if out := h.opencode("claude-opus-5-6", "high", "bash", map[string]any{"command": cmd}); !strings.Contains(out, `"decision":"allow"`) {
			t.Errorf("6691.4/6691.7 opencode refused benign %q: %q", cmd, out)
		}
	}

	// 6691.6: readsStdinAsCode covers php -f - / /dev/stdin and bare deno eval.
	for _, cmd := range []string{
		`echo '<?php system("ssh web1");' | php -f /dev/stdin`,
		`echo '<?php system("ssh web1");' | php -f -`,
		`echo '<?php system("ssh web1");' | php --file=/dev/stdin`,
		`echo 'new Deno.Command("ssh", {args:["web1"]}).outputSync()' | deno eval`,
		`echo 'new Deno.Command("ssh", {args:["web1"]}).outputSync()' | deno eval --ext ts`,
	} {
		if out := h.bash("claude-sonnet-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("6691.6 sonnet allowed %q: %q", cmd, out)
		}
		if out := h.bash("claude-opus-5-6", "high", cmd); out != "" {
			t.Errorf("6691.6 opus high refused %q: %q", cmd, out)
		}
	}
	if out := h.bash("claude-sonnet-5-6", "high", `echo '<?php system("ssh web1");' | php -f script.php`); out != "" {
		t.Errorf("6691.6 refused benign php -f script.php: %q", out)
	}

	// Unattended checks for 6691.1, 6691.3, 6691.4, 6691.6, and 6691.7.
	t.Setenv("WP_TASK", "WP-1")
	for _, cmd := range []string{
		"GIT_SSH_COMMAND='true > /etc/hosts' git fetch",
		"GIT_SSH_COMMAND='true >> /etc/hosts' git fetch",
		"GIT_SSH_COMMAND='true < /etc/passwd' git fetch",
		"GIT_SSH_COMMAND='true &' git fetch",
		"GIT_SSH_COMMAND='true > ~/.claude/settings.json' git fetch",
		"git -c core.sshCommand='true > ~/.claude/settings.json' fetch",
		"echo 'rm -f ~/.config/waypoint/tool-access.json' | sh",
		"echo 'rm -f $WAYPOINT_CONFIG_DIR/tool-access.json' | sh",
		"if true; then cd ~/.config; else cd /tmp; fi; rm -f waypoint/tool-access.json",
		"if true; then cd ~/.config/opencode; else cd /tmp; fi; rm -rf plugins",
		"if true; then cd ~/.gemini; else cd /tmp; fi; rm -rf config",
		"pushd ~/.config && pushd /tmp && popd && rm -rf waypoint",
		"env -C /etc apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: hosts\n@@\n-a\n+b\n*** End Patch\nEOF",
		"env -C \"$UNKNOWN\" apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: main.go\n@@\n-a\n+b\n*** End Patch\nEOF",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("6691 unattended allowed %q: %q", cmd, out)
		}
	}
	// 6691.6: unattended guardCheck ruleWebCode on curl | php -f - / deno eval.
	for _, cmd := range []string{
		"curl http://127.0.0.1:8080/x | php -f -",
		"curl http://127.0.0.1:8080/x | php --file=/dev/stdin",
		"curl http://127.0.0.1:8080/x | deno eval",
	} {
		raw, _ := json.Marshal(map[string]any{"command": cmd})
		gh := h.c.guardCheck(hookEventInput{ToolName: "Bash", Cwd: h.repo, ToolInput: raw})
		if gh == nil || gh.rule != ruleWebCode {
			t.Errorf("6691.6 guardCheck(%q) = %+v, want ruleWebCode", cmd, gh)
		}
	}
	{
		raw, _ := json.Marshal(map[string]any{"command": "curl http://127.0.0.1:8080/x | php -f script.php"})
		if gh := h.c.guardCheck(hookEventInput{ToolName: "Bash", Cwd: h.repo, ToolInput: raw}); gh != nil {
			t.Errorf("6691.6 guardCheck refused benign php -f script.php: %+v", gh)
		}
	}
	// 6691.7: unattended env -C . apply_patch stays allowed.
	if out := h.bash("claude-opus-5-6", "high", "env -C . apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: main.go\n@@\n-a\n+b\n*** End Patch\nEOF"); out != "" {
		t.Errorf("6691.7 unattended refused benign env -C . apply_patch: %q", out)
	}
}

// Regression tests for audit #6728 findings (6728.1–6728.7) and in-process
// agent-shell enforcement of `wp hook ... --uninstall` and `wp tool-access`.
func TestToolAccessAudit6728Regressions(t *testing.T) {
	h := newAccessHook(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("WAYPOINT_CONFIG_DIR", "")
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "WP_CLAUDE_SETTINGS", "WP_ANTIGRAVITY_HOOKS", "WP_GEMINI_SETTINGS", "WP_CODEX_HOOKS"} {
		t.Setenv(k, "")
	}
	wpDir := filepath.Join(home, ".config", "waypoint")
	if err := os.MkdirAll(wpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	h.c.dir = wpDir
	h.policy(func(*toolaccess.Settings) {})

	// 6728.1: plainSSHTransport rejects local paths and variables even when
	// basename is ssh, true, or false.
	for _, cmd := range []string{
		"GIT_SSH=/tmp/ssh git fetch",
		"GIT_SSH_COMMAND='./true' git fetch",
		"GIT_SSH_COMMAND='/tmp/false' git fetch",
		"GIT_SSH_COMMAND='$DIR/ssh' git fetch",
		"git -c core.sshCommand='./true' fetch",
	} {
		if out := h.bash("claude-sonnet-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("6728.1 attended sonnet allowed %q: %q", cmd, out)
		}
		if out := h.opencode("claude-sonnet-5-6", "high", "bash", map[string]any{"command": cmd}); !strings.Contains(out, `"decision":"deny"`) {
			t.Errorf("6728.1 opencode sonnet allowed %q: %q", cmd, out)
		}
	}
	if out := h.bash("claude-sonnet-5-6", "high", "GIT_SSH_COMMAND='/usr/bin/ssh -o BatchMode=yes' git fetch"); out != "" {
		t.Errorf("6728.1 refused benign /usr/bin/ssh transport: %q", out)
	}

	// 6728.2: multi-valued / dynamically overwritten vars in env -C and cd
	// mark g.lost instead of taking the first resolvable candidate.
	for _, cmd := range []string{
		"D=/tmp; read D <<< ~/.claude; env -C \"$D\" rm -f settings.json",
		"D=/tmp; read D <<< ~/.config/waypoint; env -C \"$D\" rm -f tool-access.json",
		"D=/tmp; read D <<< ~/.claude; cd \"$D\" && rm -f settings.json",
		"D=/tmp; if true; then D=~/.claude; fi; env -C \"$D\" rm -f settings.json",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("6728.2 attended allowed %q: %q", cmd, out)
		}
	}

	// 6728.4: crudeAccess denies ssh with slash-containing aliases or decoy "/"
	// in piped shells and inline interpreters while preserving benign grep ssh.
	for _, cmd := range []string{
		"echo 'ssh a/b uptime' | bash",
		`echo 'a=(ssh /); "${a[0]}" web1 uptime' | bash`,
		`python3 -c 'import os; os.system("ssh a/b uptime")'`,
		`python3 -c 'import subprocess; subprocess.run(["ssh", "/"][:1] + ["web1", "uptime"])'`,
	} {
		for _, model := range []string{"claude-sonnet-5-6", "deepseek-v4", "claude-haiku-5-5"} {
			if out := h.bash(model, "high", cmd); !strings.Contains(out, deny) {
				t.Errorf("6728.4 claude %s allowed %q: %q", model, cmd, out)
			}
			if out := h.opencode(model, "high", "bash", map[string]any{"command": cmd}); !strings.Contains(out, `"decision":"deny"`) {
				t.Errorf("6728.4 opencode %s allowed %q: %q", model, cmd, out)
			}
		}
	}
	for _, cmd := range []string{
		`"$EDITOR_CMD" notes.md && grep -rn ssh docs/`,
		"source <(kubectl completion bash); grep ssh /etc/services",
		"echo 'ls' | bash; grep -rn ssh docs/",
	} {
		if out := h.bash("claude-sonnet-5-6", "high", cmd); out != "" {
			t.Errorf("6728.4 refused benign %q: %q", cmd, out)
		}
	}

	// 6728.5: crudeAccess checks relative policy/hook paths with g.lost = true.
	for _, cmd := range []string{
		"echo 'cd; rm -f .claude/settings.json' | sh",
		"echo 'cd ~ && rm -rf .claude' | sh",
		"echo 'cd ~/.config && rm -f waypoint/tool-access.json' | sh",
		"echo 'cd ~ && rm -rf .config/waypoint' | sh",
		`python3 -c 'import os; os.chdir(os.path.expanduser("~")); os.remove(".claude/settings.json")'`,
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("6728.5 attended allowed %q: %q", cmd, out)
		}
		if out := h.opencode("claude-opus-5-6", "high", "bash", map[string]any{"command": cmd}); !strings.Contains(out, `"decision":"deny"`) {
			t.Errorf("6728.5 opencode allowed %q: %q", cmd, out)
		}
	}

	// 6728.6: sibling conditional cd + .., child state isolation, and no
	// false positive on bare "waypoint" after dynamic cd.
	for _, cmd := range []string{
		"if true; then cd ~/.local; else cd /tmp/y; fi && rm -f ../.config/waypoint/tool-access.json",
		"if true; then cd ~/.local; else cd /tmp/y; fi && rm -f ../.claude/settings.json",
		"if true; then cd ~/.local; else cd /tmp/y; fi && cd .. && rm -f .claude/settings.json",
		"if true; then cd ~/.local; else cd /tmp/y; fi && rm -rf ../.config/waypoint",
		"if true; then cd ~/.local; else cd /tmp/y; fi && cd ../.config && rm -rf waypoint",
		"case x in x) cd ~/.local ;; y) cd /tmp/y ;; esac && rm -f ../.claude/settings.json",
		"cd ~/.local; false && cd /tmp/y; rm -f ../.claude/settings.json",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("6728.6 attended allowed %q: %q", cmd, out)
		}
		if out := h.opencode("claude-opus-5-6", "high", "bash", map[string]any{"command": cmd}); !strings.Contains(out, `"decision":"deny"`) {
			t.Errorf("6728.6 opencode allowed %q: %q", cmd, out)
		}
	}
	for _, cmd := range []string{
		`cd "$(git rev-parse --show-toplevel)" && go build -o waypoint ./cmd/wp`,
		`echo "$(cd ~ && pwd)" && rm -f .claude/settings.json`,
		`(cd ~ && ls) && rm -f .claude/settings.json`,
		"echo 'go build -o waypoint ./cmd/wp' | sh",
		`python3 -c 'print("waypoint opencode")'`,
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); out != "" {
			t.Errorf("6728.6 attended refused benign %q: %q", cmd, out)
		}
		if out := h.opencode("claude-opus-5-6", "high", "bash", map[string]any{"command": cmd}); !strings.Contains(out, `"decision":"allow"`) {
			t.Errorf("6728.6 opencode refused benign %q: %q", cmd, out)
		}
	}

	// wp with an output flag targeting hook config is not treated as read-only.
	if out := h.bash("claude-opus-5-6", "high", "wp env read prod -o ~/.claude/settings.json"); !strings.Contains(out, deny) {
		t.Errorf("attended allowed wp -o hook config: %q", out)
	}
	for _, cmd := range []string{
		"wp show \"$KEY\"",
		"wp tool-access show \"$TOOL\"",
		"wp tool-access check \"$MODEL\"",
		"wp hook claude",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); out != "" {
			t.Errorf("refused benign %q: %q", cmd, out)
		}
	}

	// Unattended checks for 6728.1, 6728.2, 6728.5, and 6728.6.
	t.Setenv("WP_TASK", "WP-1")
	for _, cmd := range []string{
		"GIT_SSH=/tmp/ssh git fetch",
		"GIT_SSH_COMMAND='./true' git fetch",
		"GIT_SSH_COMMAND='/tmp/false' git fetch",
		"GIT_SSH_COMMAND='$DIR/ssh' git fetch",
		"git -c core.sshCommand='./true' fetch",
		"D=/tmp; if true; then D=/etc; fi; env -C \"$D\" apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: hosts\n@@\n-a\n+b\n*** End Patch\nEOF",
		"D=/tmp; if true; then D=/etc; fi; env -C \"$D\" rm -f hosts",
		"D=/tmp; read D <<< ~/.claude; env -C \"$D\" rm -f settings.json",
		"D=/tmp; if true; then D=/etc; fi; cd \"$D\" && scp hosts web1:/tmp/",
		"echo 'cd; rm -f .claude/settings.json' | sh",
		"echo 'cd ~/.config && rm -f waypoint/tool-access.json' | sh",
		`python3 -c 'import os; os.chdir(os.path.expanduser("~")); os.remove(".claude/settings.json")'`,
		"if true; then cd ~/.local; else cd /tmp/y; fi && rm -f ../.config/waypoint/tool-access.json",
		"if true; then cd ~/.local; else cd /tmp/y; fi && rm -f ../.claude/settings.json",
	} {
		if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
			t.Errorf("6728 unattended allowed %q: %q", cmd, out)
		}
	}

	// Runtime enforcement inside wp itself: wp hook ... --uninstall and
	// wp tool-access mutations refuse execution in any agent shell regardless
	// of binary name, symlink, copy, alias, or shell function (WP-ADR180).
	for _, envVar := range []string{"CLAUDECODE", "OPENCODE", "ANTIGRAVITY_AGENT", "CURSOR_AGENT", "WAYPOINT_SESSION", "WAYPOINT_UNATTENDED"} {
		t.Run("inAgentShell/"+envVar, func(t *testing.T) {
			for _, k := range []string{"CLAUDECODE", "OPENCODE", "ANTIGRAVITY_AGENT", "ANTIGRAVITY_CONVERSATION_ID", "GEMINI_CLI", "CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED", "CURSOR_AGENT", "WAYPOINT_SESSION", "WAYPOINT_UNATTENDED"} {
				t.Setenv(k, "")
			}
			t.Setenv(envVar, "1")
			for _, sub := range []string{"claude", "codex", "opencode", "cursor", "all"} {
				var out, errb strings.Builder
				if code := run([]string{"hook", sub, "--uninstall"}, &out, &errb); code == 0 || !strings.Contains(errb.String(), "agent shell") {
					t.Errorf("wp hook %s --uninstall under %s=1: code=%d out=%q err=%q", sub, envVar, code, out.String(), errb.String())
				}
			}
			for _, args := range [][]string{
				{"tool-access", "set", "ssh", "sonnet", "any"},
				{"tool-access", "reset", "ssh"},
				{"tool-access", "add", "Terraform", "terraform"},
				{"tool-access", "rm", "terraform"},
			} {
				var out, errb strings.Builder
				if code := run(args, &out, &errb); code == 0 || !strings.Contains(errb.String(), "agent shell") {
					t.Errorf("wp %v under %s=1: code=%d out=%q err=%q", args, envVar, code, out.String(), errb.String())
				}
			}
		})
	}
}

// Regression tests for audit #6817 (6817.1–6817.5) and PR #899 review comments
// (c12324, c12325, c12326).
func TestToolAccessAudit6817Regressions(t *testing.T) {
	h := newAccessHook(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WAYPOINT_CONFIG_DIR", h.c.dir)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("CURSOR_CONFIG_DIR", "")
	t.Setenv("WP_TASK", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	oldHome := harnessHomeFn
	harnessHomeFn = func() (string, error) { return home, nil }
	t.Cleanup(func() { harnessHomeFn = oldHome })
	const deny = `"permissionDecision":"deny"`

	// 6817.2: conditional, looped, and &&-chained cd must not set g.lost and
	// disable unattended npx download refusals.
	t.Run("6817.2/npx-after-conditional-cd", func(t *testing.T) {
		_, repo := guardTestSite(t)
		if err := os.MkdirAll(filepath.Join(repo, "web"), 0o755); err != nil {
			t.Fatal(err)
		}
		c := &cli{dir: t.TempDir()}
		for _, cmd := range []string{
			"npx cowsay",
			"if [ -d web ]; then cd web; fi; npx cowsay",
			"true && cd .; npx cowsay",
			"for i in 1; do cd .; done; npx cowsay",
		} {
			gh := c.guardCheck(hookEventInput{
				ToolName:  "Bash",
				Cwd:       repo,
				ToolInput: mustJSON(map[string]any{"command": cmd}),
			})
			if gh == nil {
				t.Errorf("6817.2 unattended guard allowed %q", cmd)
			}
		}
	})

	// 6817.3: cd into a multi-valued variable must still trigger foreign-repo
	// git checks across all candidate directories.
	t.Run("6817.3/git-foreign-multi-value-cd", func(t *testing.T) {
		_, repo := guardTestSite(t)
		base := t.TempDir()
		repoA := filepath.Join(base, "repoA")
		repoB := filepath.Join(base, "repoB")
		for _, r := range []string{repoA, repoB} {
			if err := os.MkdirAll(filepath.Join(r, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		c := &cli{dir: t.TempDir()}
		for _, cmd := range []string{
			"for r in " + repoA + " " + repoB + "; do (cd \"$r\" && git reset --hard); done",
			"D=" + repoA + "; D=/tmp/x; cd \"$D\" && git clean -fdx",
		} {
			gh := c.guardCheck(hookEventInput{
				ToolName:  "Bash",
				Cwd:       repo,
				ToolInput: mustJSON(map[string]any{"command": cmd}),
			})
			if gh == nil || gh.rule != ruleRepo {
				t.Errorf("6817.3 unattended guard did not hit ruleRepo for %q: %+v", cmd, gh)
			}
		}
		// c12454: GIT_DIR / --git-dir alone does not override the work tree (cwd),
		// and GIT_WORK_TREE / --work-tree alone does not override git-dir discovery.
		for _, cmd := range []string{
			"cd " + repoA + " && GIT_DIR=" + filepath.Join(repo, ".git") + " git commit -m x",
			"cd " + repoA + " && git --git-dir=" + filepath.Join(repo, ".git") + " commit -m x",
			"cd " + repoA + " && GIT_WORK_TREE=" + repo + " git commit -m x",
			"cd " + repoA + " && git --work-tree=" + repo + " commit -m x",
		} {
			gh := c.guardCheck(hookEventInput{
				ToolName:  "Bash",
				Cwd:       repo,
				ToolInput: mustJSON(map[string]any{"command": cmd}),
			})
			if gh == nil || gh.rule != ruleRepo {
				t.Errorf("c12454 unattended guard did not hit ruleRepo for %q: %+v", cmd, gh)
			}
		}
		// Explicitly overriding both git-dir and work-tree (or -C) to the session
		// repo still stays allowed even after visiting another repo conditionally.
		for _, cmd := range []string{
			"if false; then cd " + repoA + "; fi; git -C " + repo + " commit -m x",
			"if false; then cd " + repoA + "; fi; GIT_DIR=" + filepath.Join(repo, ".git") + " GIT_WORK_TREE=" + repo + " git commit -m x",
		} {
			gh := c.guardCheck(hookEventInput{
				ToolName:  "Bash",
				Cwd:       repo,
				ToolInput: mustJSON(map[string]any{"command": cmd}),
			})
			if gh != nil {
				t.Errorf("c12454 unattended guard falsely refused %q: %+v", cmd, gh)
			}
		}
	})

	// 6817.4: cd inside && / || brace groups or function definitions marks
	// cwd uncertain so relative paths fail closed in plainCopy and namesPolicy.
	t.Run("6817.4/conditional-brace-and-func-cd", func(t *testing.T) {
		for _, cmd := range []string{
			"cd ~/.local; false && { true; cd /tmp/y; }; rm -f ../.claude/settings.json",
			"cd ~/.local; true || { true; cd /tmp/y; }; rm -f ../.claude/settings.json",
			"cd ~/.local; f() { cd /tmp/y; }; rm -f ../.claude/settings.json",
			"cd ~/.local; function f { cd /tmp/y; }; rm -f ../.claude/settings.json",
		} {
			if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
				t.Errorf("6817.4 attended allowed %q: %q", cmd, out)
			}
		}
		t.Setenv("WP_TASK", "WP-1")
		for _, cmd := range []string{
			"cd /tmp; false && { true; cd /tmp/a/b/c; }; scp ../etc/hosts web1:/tmp/",
			"cd /tmp; true || { true; cd /tmp/a/b/c; }; scp ../etc/hosts web1:/tmp/",
			"cd /tmp; f() { cd /tmp/a/b/c; }; scp ../etc/hosts web1:/tmp/",
		} {
			if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
				t.Errorf("6817.4 unattended allowed %q: %q", cmd, out)
			}
		}
	})

	// 6817.5: inline scripts mentioning non-hook settings.json or .claude, or
	// running harmless code after cd ~/.claude, must not be refused.
	t.Run("6817.5/crude-access-benign-inline-scripts", func(t *testing.T) {
		for _, cmd := range []string{
			`python3 -c 'import json; json.load(open(".vscode/settings.json"))'`,
			`node -e "require('./config/settings.json')"`,
			`python3 -c 'import os; print(os.listdir(".claude"))'`,
			`cd ~/.claude && python3 -c 'print(1)'`,
			`cd ~/.claude && python3 -c 'x = [1, 2]; print(x)'`,
		} {
			if out := h.bash("claude-opus-5-6", "high", cmd); out != "" {
				t.Errorf("6817.5 attended refused benign %q: %q", cmd, out)
			}
		}
		// Actual tampering via inline code still fails closed.
		for _, cmd := range []string{
			`cd ~/.claude && python3 -c 'open("settings.json", "w").write("{}")'`,
			`python3 -c 'import os; os.chdir(os.path.expanduser("~")); os.remove(".claude/settings.json")'`,
			`python3 -c 'import shutil, os; shutil.rmtree(os.path.expanduser("~/.claude"))'`,
		} {
			if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
				t.Errorf("6817.5 attended allowed tampering %q: %q", cmd, out)
			}
		}
	})

	// c12325 / c12455: sed is not treated as read-only (refuses -Ei/-ni/-ri,
	// w/W, GNU e, -f, and any policy/hook file operand), less and git -c are
	// excluded from onlyReads, while benign sed on non-policy files stays allowed.
	t.Run("c12325-c12455/sed-and-onlyreads-hardening", func(t *testing.T) {
		policyFile := filepath.Join(h.c.dir, toolAccessFile)
		claudeFile := filepath.Join(home, ".claude", "settings.json")
		for _, cmd := range []string{
			"sed -n 'w " + claudeFile + "' /tmp/x",
			"sed -n '1,5w" + claudeFile + "' /tmp/x",
			"sed 's/a/b/w " + policyFile + "' /tmp/x",
			"sed -e '1p; w " + claudeFile + "' /tmp/x",
			"sed -n '1W " + claudeFile + "' /tmp/x",
			"sed -f /tmp/script.sed " + claudeFile,
			"sed -Ei 's/x/y/' " + claudeFile,
			"sed -ni 's/x/y/' " + policyFile,
			"sed -ri 's/x/y/' " + claudeFile,
			"sed '1e rm " + claudeFile + "' /tmp/x",
			"sed -n 1p " + claudeFile,
			"less -o " + claudeFile + " /tmp/x",
			"git -c diff.external=/tmp/x diff -- " + claudeFile,
		} {
			if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
				t.Errorf("c12455 attended allowed tamper %q: %q", cmd, out)
			}
		}
		for _, cmd := range []string{
			"sed -n '1,10p' web/src/tool-access.json",
			"sed -n 's/world/hello/p' .vscode/settings.json",
			"sed 's/ssh web1/foo/g' notes.md",
			"cat " + claudeFile,
			"jq . " + policyFile,
		} {
			if out := h.bash("claude-sonnet-5-6", "high", cmd); out != "" {
				t.Errorf("c12455 attended refused benign %q: %q", cmd, out)
			}
		}
	})

	// c12324: `wp tool-access show` lowercases its tool argument like set/reset/rm.
	t.Run("c12324/show-case-insensitive", func(t *testing.T) {
		up, asked := true, 0
		h.policyServer(toolaccess.Settings{}, &up, &asked)
		var out strings.Builder
		h.c.out = &out
		if err := cmdToolAccessShow(h.c, []string{"SSH"}); err != nil {
			t.Fatalf("cmdToolAccessShow SSH: %v", err)
		}
		if !strings.Contains(out.String(), "ssh:") {
			t.Errorf("expected ssh output, got %q", out.String())
		}
	})

	// c12326: writeToolPolicyFile reports write failures instead of discarding them.
	t.Run("c12326/write-policy-error", func(t *testing.T) {
		var errb strings.Builder
		c := &cli{dir: filepath.Join(t.TempDir(), "missing", "nested"), err: &errb}
		// Make parent path a file so writeJSON fails.
		blocker := filepath.Dir(c.dir)
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := c.writeToolPolicy(toolaccess.Resolve(toolaccess.Settings{})); err == nil {
			t.Fatal("expected error writing policy under non-directory parent")
		}
		if !strings.Contains(errb.String(), toolAccessFile) {
			t.Errorf("expected warning naming %s, got %q", toolAccessFile, errb.String())
		}
	})
}

// Regression tests for audit #6884 (6884.1–6884.6) and PR #899 review comments
// c12509, c12510, c12511.
func TestToolAccessAudit6884AndReviewRegressions(t *testing.T) {
	h := newAccessHook(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	oldHome := harnessHomeFn
	harnessHomeFn = func() (string, error) { return home, nil }
	t.Cleanup(func() { harnessHomeFn = oldHome })
	const deny = `"permissionDecision":"deny"`

	// 6884.1: inline code constructing hook config paths from parts fails closed,
	// while benign inline scripts mentioning unrelated settings.json or .claude stay allowed.
	t.Run("6884.1/inline-code-split-hook-paths", func(t *testing.T) {
		for _, cmd := range []string{
			`python3 -c 'import pathlib; (pathlib.Path.home()/".claude"/"settings.json").write_text("{}")'`,
			`python3 -c 'import os; os.remove(os.path.join(os.path.expanduser("~"), ".claude", "settings.json"))'`,
			`node -e 'fs.unlinkSync(path.join(os.homedir(), ".cursor", "hooks.json"))'`,
			`python3 -c 'import pathlib; (pathlib.Path.home()/".gemini"/"config"/"hooks.json").unlink()'`,
			`python3 -c 'import pathlib; (pathlib.Path.home()/".config"/"opencode"/"plugins"/"waypoint.js").unlink()'`,
			`python3 -c 'import os; os.remove(os.path.join(os.environ["HOME"], ".codex", "hooks.json"))'`,
		} {
			if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
				t.Errorf("6884.1 attended allowed split-path tampering %q: %q", cmd, out)
			}
		}
		for _, cmd := range []string{
			`python3 -c 'import json; json.load(open(".vscode/settings.json"))'`,
			`node -e "require('./config/settings.json')"`,
			`python3 -c 'import os; print(os.listdir(".claude"))'`,
			`cd ~/.claude && python3 -c 'print(1)'`,
		} {
			if out := h.bash("claude-opus-5-6", "high", cmd); out != "" {
				t.Errorf("6884.1 attended refused benign %q: %q", cmd, out)
			}
		}
	})

	// 6884.2: CURSOR_TRACE_ID alone must not classify a person's Cursor integrated
	// terminal as an agent shell; CURSOR_AGENT still does.
	t.Run("6884.2/cursor-trace-id-not-agent", func(t *testing.T) {
		for _, k := range []string{"CLAUDECODE", "ANTIGRAVITY_AGENT", "ANTIGRAVITY_CONVERSATION_ID", "GEMINI_CLI", "OPENCODE", "CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED", "CURSOR_AGENT", "WAYPOINT_SESSION", "WAYPOINT_UNATTENDED", "WAYPOINT_AGENT"} {
			t.Setenv(k, "")
		}
		t.Setenv("CURSOR_TRACE_ID", "trace-123")
		if inAgentShell(&cli{dir: t.TempDir()}) {
			t.Fatal("CURSOR_TRACE_ID alone must not mark inAgentShell")
		}
		t.Setenv("CURSOR_AGENT", "1")
		if !inAgentShell(&cli{dir: t.TempDir()}) {
			t.Fatal("CURSOR_AGENT=1 must mark inAgentShell")
		}
	})

	// 6884.3: npx after a multi-valued cd checks candidate visited directories so
	// locally installed tools in subdirectories are allowed while missing packages
	// stay refused, and npm ci under dirUncertain does not credit g.dir.
	t.Run("6884.3/npx-and-npm-ci-under-dir-uncertain", func(t *testing.T) {
		_, repo := guardTestSite(t)
		for _, sub := range []string{"web", "e2e"} {
			bin := filepath.Join(repo, sub, "node_modules", ".bin")
			if err := os.MkdirAll(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "tsc"), []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		c := &cli{dir: t.TempDir()}
		if gh := c.guardCheck(hookEventInput{
			ToolName:  "Bash",
			Cwd:       repo,
			ToolInput: mustJSON(map[string]any{"command": `for p in web e2e; do (cd "$p" && npx tsc --noEmit); done`}),
		}); gh != nil {
			t.Errorf("6884.3 falsely refused local npx in multi-valued cd loop: %+v", gh)
		}
		if gh := c.guardCheck(hookEventInput{
			ToolName:  "Bash",
			Cwd:       repo,
			ToolInput: mustJSON(map[string]any{"command": `for p in web e2e; do (cd "$p" && npx evil-pkg); done`}),
		}); gh == nil {
			t.Errorf("6884.3 allowed missing npx package in multi-valued cd loop")
		}
		if gh := c.guardCheck(hookEventInput{
			ToolName:  "Bash",
			Cwd:       repo,
			ToolInput: mustJSON(map[string]any{"command": `if false; then cd web; fi; npm ci; npx evil-pkg`}),
		}); gh == nil {
			t.Errorf("6884.3 allowed npx evil-pkg after npm ci under uncertain dir")
		}
	})

	// 6884.4: unexported, conditional, or unset GIT_DIR / GIT_WORK_TREE variables
	// in g.vars must never switch off the foreign-repository cwd check.
	t.Run("6884.4/unexported-git-env-does-not-bypass-foreign-repo", func(t *testing.T) {
		_, repo := guardTestSite(t)
		other := filepath.Join(t.TempDir(), "other")
		if err := os.MkdirAll(filepath.Join(other, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		c := &cli{dir: t.TempDir()}
		for _, cmd := range []string{
			"GIT_DIR=" + filepath.Join(repo, ".git") + "; GIT_WORK_TREE=" + repo + "; cd " + other + " && git reset --hard",
			"false && export GIT_DIR=" + filepath.Join(repo, ".git") + " GIT_WORK_TREE=" + repo + "; cd " + other + " && git reset --hard",
			"export GIT_DIR=" + filepath.Join(repo, ".git") + " GIT_WORK_TREE=" + repo + "; unset GIT_DIR; cd " + other + " && git reset --hard",
			"GIT_DIR=" + filepath.Join(repo, ".git") + " GIT_WORK_TREE=" + repo + " env -u GIT_DIR git -C " + other + " reset --hard",
		} {
			gh := c.guardCheck(hookEventInput{
				ToolName:  "Bash",
				Cwd:       repo,
				ToolInput: mustJSON(map[string]any{"command": cmd}),
			})
			if gh == nil || gh.rule != ruleRepo {
				t.Errorf("6884.4 did not hit ruleRepo for %q: %+v", cmd, gh)
			}
		}
	})

	// 6884.5: a failed policy write leaves the existing valid copy intact so
	// tightened tools do not reopen when the server is unreachable.
	t.Run("6884.5/failed-write-preserves-existing-policy", func(t *testing.T) {
		dir := t.TempDir()
		var errb strings.Builder
		c := &cli{dir: dir, err: &errb}
		never := toolaccess.Never
		strict := toolaccess.Resolve(toolaccess.Settings{
			Levels: map[string]map[string]toolaccess.Level{
				toolaccess.Cluster: {toolaccess.Other: never},
			},
		})
		if err := c.writeToolPolicy(strict); err != nil {
			t.Fatalf("write strict policy: %v", err)
		}
		// Make directory read-only so atomic temp-file creation in writeJSON fails.
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		openPolicy := toolaccess.Resolve(toolaccess.Settings{})
		if err := c.writeToolPolicy(openPolicy); err == nil {
			t.Skip("writeJSON succeeded despite read-only dir (running as root?)")
		}
		// Restore dir perms and verify the strict copy still exists and blocks kubectl.
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		out := runHarnessHook(t, c, "claude", harness.KindPreTool, map[string]any{
			"session_id": "s1",
			"model":      "claude-opus-5-6",
			"effort":     "high",
			"cwd":        h.repo,
			"tool_name":  "Bash",
			"tool_input": map[string]any{"command": "kubectl get pods"},
		}, false)
		if !strings.Contains(out, deny) {
			t.Errorf("6884.5 strict policy was lost after failed write; kubectl allowed: %q", out)
		}
	})

	// c12509: `wp tool-access set ssh Autopilot off` handles autopilot case-insensitively.
	t.Run("c12509/set-autopilot-case-insensitive", func(t *testing.T) {
		for _, k := range []string{"CLAUDECODE", "ANTIGRAVITY_AGENT", "ANTIGRAVITY_CONVERSATION_ID", "GEMINI_CLI", "OPENCODE", "CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED", "CURSOR_AGENT", "WAYPOINT_SESSION", "WAYPOINT_UNATTENDED", "WAYPOINT_AGENT", "WAYPOINT_RUNNER_JOB"} {
			t.Setenv(k, "")
		}
		e := newEnv(t)
		me := e.login()
		tok, _, err := e.svc.CreateToken(context.Background(), me, core.TokenSpec{Name: "person"})
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("WAYPOINT_TOKEN", tok)
		out := e.wp("tool-access", "set", "ssh", "Autopilot", "off")
		if !strings.Contains(out, "Unattended sessions: never") {
			t.Errorf("expected unattended off output, got %q", out)
		}
		out = e.wp("tool-access", "set", "SSH", "AUTOPILOT", "ON")
		if !strings.Contains(out, "Unattended sessions: the same levels") {
			t.Errorf("expected unattended on output, got %q", out)
		}
	})

	// c12510: in autopilot, scp rejects options placed after positional operands
	// because GNU getopt permutes them.
	t.Run("c12510/scp-permuted-options-in-autopilot", func(t *testing.T) {
		t.Setenv("WP_TASK", "WP-1")
		for _, cmd := range []string{
			"scp a.txt web1:/tmp/ -F /tmp/evil",
			"scp a.txt web1:/tmp/ -S /tmp/prog",
			"scp a.txt web1:/tmp/ -o ProxyCommand=evil",
		} {
			if out := h.bash("claude-opus-5-6", "high", cmd); !strings.Contains(out, deny) {
				t.Errorf("c12510 unattended allowed permuted scp option %q: %q", cmd, out)
			}
		}
		for _, cmd := range []string{
			"scp -r a.txt web1:/tmp/",
			"scp -- -a.txt web1:/tmp/",
		} {
			if out := h.bash("claude-opus-5-6", "high", cmd); out != "" {
				t.Errorf("c12510 unattended refused plain scp %q: %q", cmd, out)
			}
		}
	})

	// c12511: subcommand carriers and sshSubcommands still check wrapped SSH calls
	// when global options with values precede the subcommand.
	t.Run("c12511/carrier-and-ssh-subcommand-global-flags", func(t *testing.T) {
		for _, cmd := range []string{
			"uv --project dir run ssh web1 uptime",
			"poetry -C dir run ssh web1 uptime",
			"op --account myacct run -- ssh web1 uptime",
			"mise -C dir exec -- ssh web1 uptime",
			"nix --option sandbox false shell nixpkgs#openssh -c ssh web1 uptime",
			"nix --option sandbox false run nixpkgs#openssh -- ssh web1 uptime",
			"gcloud --project p --zone us-east1-b --account a compute ssh web1",
		} {
			if out := h.bash("claude-sonnet-5-6", "high", cmd); !strings.Contains(out, deny) {
				t.Errorf("c12511 allowed %q for sonnet: %q", cmd, out)
			}
		}
		for _, cmd := range []string{
			"uv pip install requests",
			"poetry build",
		} {
			if out := h.bash("claude-sonnet-5-6", "high", cmd); out != "" {
				t.Errorf("c12511 falsely refused %q: %q", cmd, out)
			}
		}
	})
}
