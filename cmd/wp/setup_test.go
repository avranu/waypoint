//go:build !windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/api"
	"git.jmann.me/claude/waypoint/internal/harness"
)

// The hook set has a version (hookSchema) that hooks compare to bring an
// older install up to date. Changing the hooks without bumping it would
// leave every machine on the old set: this pins the set to the version.
func TestHookSchemaFollowsTheHooks(t *testing.T) {
	var b strings.Builder
	for _, h := range claudeHooks {
		fmt.Fprintf(&b, "%s|%s|%+v|%v\n", h.event, h.command, h.opts, h.prompts)
	}
	fmt.Fprintf(&b, "%v|%s|statusline\n", usageHookEvents, hookUsageSync)
	if hookSchema >= 8 {
		b.WriteString(keepCommand)
	}
	if hookSchema >= 13 {
		b.WriteString(wpCommand)
	}
	if hookSchema >= 22 {
		b.WriteString(ralphCommand)
		b.WriteString(doCommand)
	}
	sum := sha256.Sum256([]byte(b.String()))
	got := hex.EncodeToString(sum[:8])
	pinned := map[int]string{1: "a73d2ceaa79a8f01", 2: "038da532b966d4bd", 3: "3e9d0008ec58eba8", 4: "7b8454b5327011ba", 5: "ef507a9b170b7aa3", 6: "05bd711d08d0dd98", 7: "05a51fa134326b6b", 8: "674cd320a2292fb2", 9: "c498858a7d602aaa", 10: "32c58ea4d401f6d7", 11: "ce86eb2f2fda25d8", 12: "58e6c0e01b516fa2", 13: "9a2ec57a8529f0a5", 14: "a6079908bfc1108d", 15: "db80b000d9ce370b", 16: "d946321be14a4944", 17: "14c91a25271b28e1", 18: "ea018f273918a683", 19: "e55b34af7abc96aa", 20: "ee0836432ecd790d", 21: "e0d490c634b2ddf4", 22: "fa850894d7b35bd1", 23: "a4c3491b924add60"}
	if pinned[hookSchema] != got {
		t.Errorf("the hooks changed (fingerprint %s): bump hookSchema to %d and pin %q to it here", got, hookSchema+1, got)
	}
	if claudeSchema := harness.ByName("claude").SchemaVersion(); claudeSchema != hookSchema {
		t.Errorf("claudeAdapter.SchemaVersion() = %d, want hookSchema (%d)", claudeSchema, hookSchema)
	}
}

func TestInstallClaudeHooksCleansLegacyProtectFilesAndUninstallsHookRun(t *testing.T) {
	path := writeSettings(t, map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				map[string]any{
					"matcher": "Edit|Write|Bash",
					"hooks": []any{
						map[string]any{"type": "command", "command": "python3 ~/.claude/hooks/protect_files.py"},
						map[string]any{"type": "command", "command": "my-user-hook"},
					},
				},
			},
		},
	})
	dry, err := installClaudeHooks(path, hookInstallOpts{exe: "/opt/wp/bin/wp", dryRun: true})
	if err != nil || !dry.changed || !dry.legacyDrift {
		t.Fatalf("dry run = %+v (%v), want changed=true legacyDrift=true", dry, err)
	}
	res, err := installClaudeHooks(path, hookInstallOpts{exe: "/opt/wp/bin/wp"})
	if err != nil || !res.changed || !res.legacyDrift {
		t.Fatalf("install = %+v (%v)", res, err)
	}
	got := readSettings(t, path)
	if strings.Contains(got, "protect_files.py") || !strings.Contains(got, "my-user-hook") || !strings.Contains(got, "hook run --harness claude --kind protected-diff") {
		t.Fatalf("after install:\n%s", got)
	}
	// Uninstall removes both `hook claude-*` and `hook run --harness claude` entries.
	un, err := installClaudeHooks(path, hookInstallOpts{exe: "/opt/wp/bin/wp", uninstall: true})
	if err != nil || !un.changed {
		t.Fatalf("uninstall = %+v (%v)", un, err)
	}
	after := readSettings(t, path)
	if strings.Contains(after, "hook claude-") || strings.Contains(after, "hook run --harness claude") || !strings.Contains(after, "my-user-hook") {
		t.Fatalf("after uninstall:\n%s", after)
	}
}

// writeSettings writes a Claude Code settings file and points wp at it.
func writeSettings(t *testing.T, v any) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.json")
	b, _ := json.Marshal(v)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WP_CLAUDE_SETTINGS", path)
	return path
}

func readSettings(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Hooks an older wp installed bring themselves up to date the next time
// one runs: every hook of the current set, the binary that runs now, and
// --no-prompts kept. Once a day at most, never in a file without our
// hooks, never back to an older set, never for a test binary.
func TestHooksRefreshThemselves(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "")
	old := map[string]any{"model": "opus", "hooks": map[string]any{
		"Stop":             []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "/old/wp hook claude-report", "timeout": 30}}}},
		"UserPromptSubmit": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "/old/wp hook claude-event --no-prompts", "timeout": 30}}}},
		"PreToolUse":       []any{map[string]any{"matcher": "Bash", "hooks": []any{map[string]any{"type": "command", "command": "guard"}}}},
	}}
	path := writeSettings(t, old)
	swapHookExe(t, "/opt/wp/bin/wp")
	newCLIq := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	newCLIq().refreshHooks()
	got := readSettings(t, path)
	for _, want := range []string{"/opt/wp/bin/wp hook claude-event --no-prompts", "SessionStart", "SubagentStop", "/opt/wp/bin/wp usage sync --hook", `"guard"`, `"opus"`} {
		if !strings.Contains(got, want) {
			t.Errorf("after the refresh the settings lack %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "/old/wp") {
		t.Errorf("the old binary is still in the settings:\n%s", got)
	}
	if backups, _ := filepath.Glob(path + ".bak-*"); len(backups) != 1 {
		t.Errorf("backups: %v", backups)
	}
	h := newCLIq().state.Hooks
	if h == nil || h.Schema != hookSchema || h.Exe != "/opt/wp/bin/wp" || !h.NoPrompts || h.Settings != path {
		t.Fatalf("recorded %+v", h)
	}

	_ = os.WriteFile(path, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/x/wp hook claude-report"}]}]}}`), 0o600)
	newCLIq().refreshHooks()
	if got := readSettings(t, path); !strings.Contains(got, "/x/wp") {
		t.Errorf("current hooks were rewritten: %s", got)
	}

	c := newCLIq()
	_ = c.updateState(func(s *State) { s.Hooks.Schema, s.Hooks.Tried = hookSchema-1, time.Now() })
	newCLIq().refreshHooks()
	if got := readSettings(t, path); !strings.Contains(got, "/x/wp") {
		t.Errorf("refreshed twice in a day: %s", got)
	}
	_ = c.updateState(func(s *State) { s.Hooks.Tried = time.Now().Add(-25 * time.Hour) })
	newCLIq().refreshHooks()
	if got := readSettings(t, path); strings.Contains(got, "/x/wp") || !strings.Contains(got, "/opt/wp/bin/wp hook claude-report") {
		t.Errorf("not refreshed a day later: %s", got)
	}

	_ = os.WriteFile(path, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/x/wp hook claude-report"}]}]}}`), 0o600)
	_ = c.updateState(func(s *State) { s.Hooks.Schema, s.Hooks.Tried = hookSchema+1, time.Time{} })
	newCLIq().refreshHooks()
	if got := readSettings(t, path); !strings.Contains(got, "/x/wp") {
		t.Errorf("went back to an older set: %s", got)
	}

	_ = c.updateState(func(s *State) { s.Hooks = nil })
	_ = os.WriteFile(path, []byte(`{"model":"opus"}`), 0o600)
	newCLIq().refreshHooks()
	if got := readSettings(t, path); got != `{"model":"opus"}` {
		t.Errorf("hooks were added to a file that had none: %s", got)
	}

	_ = c.updateState(func(s *State) { s.Hooks = nil })
	_ = os.WriteFile(path, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/x/wp hook claude-report"}]}]}}`), 0o600)
	// Narrow guardTempDirs so `path` (inside t.TempDir()) acts as lasting user
	// settings while temp/worktree/symlinked ephemeral binaries are refused.
	tmpTargetDir := t.TempDir()
	oldGuardTempDirs := guardTempDirs
	guardTempDirs = func() []string { return []string{"/tmp/mw-repro-123", "/var/tmp", tmpTargetDir} }
	t.Cleanup(func() { guardTempDirs = oldGuardTempDirs })
	for _, ephemeral := range []string{
		"/tmp/go-build123/b001/wp.test",
		"/tmp/mw-repro-123/wp",
		"/var/tmp/dev-wp/wp",
		"/private/var/folders/xx/abc/T/mw-repro/wp",
		"/home/claude/.t3/userdata/antigravity-tmp/ac0a3dfd6ddd/run-oM3fDX/mw-r6-repro-y8cu5bb8/wp",
		"/home/claude/.t3/worktrees/waypoint/t3-abc/wp",
		"/home/claude/.claude/worktrees/agent-1/wp",
		"/home/claude/repo/.worktrees/wt-1/wp",
		"/home/claude/.cache/waypoint/runner/work/job1-abc/wp",
		"/Users/u/Library/Caches/waypoint/runner/work/job1-abc/wp",
		"/home/claude/.cache/waypoint/runner-work/job1/wp",
	} {
		swapHookExe(t, ephemeral)
		newCLIq().refreshHooks()
		if got := readSettings(t, path); !strings.Contains(got, "/x/wp") || strings.Contains(got, ephemeral) {
			t.Errorf("ephemeral binary %q refreshed the hooks: %s", ephemeral, got)
		}
	}

	// Custom WAYPOINT_RUNNER_CACHE worktree builds are also ephemeral.
	customRunnerCache := "/srv/custom-runner-cache"
	t.Setenv("WAYPOINT_RUNNER_CACHE", customRunnerCache)
	if !ephemeralHookExe(filepath.Join(customRunnerCache, "work", "job9-xyz", "wp")) {
		t.Errorf("ephemeralHookExe missed WAYPOINT_RUNNER_CACHE worktree path")
	}

	// Bare PATH-resolved "wp" is not an ephemeral filesystem path, though
	// refreshHooks still refuses to replace an absolute binary with fallback "wp".
	if ephemeralHookExe("wp") {
		t.Errorf("ephemeralHookExe(\"wp\") = true, want false for bare PATH lookup")
	}
	swapHookExe(t, "wp")
	newCLIq().refreshHooks()
	if got := readSettings(t, path); !strings.Contains(got, "/x/wp") {
		t.Errorf("fallback \"wp\" refreshed the hooks: %s", got)
	}

	// Relative non-symlink "./wp" inside a temp directory must be detected as
	// ephemeral via filepath.Abs (WP-2795).
	relTmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(relTmpDir, "wp"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(relTmpDir)
	if !ephemeralHookExe("./wp") {
		t.Errorf("ephemeralHookExe missed relative non-symlink ./wp inside %q", relTmpDir)
	}

	// Symlink whose own absolute path is NOT ephemeral ("/opt/wp/bin/wp-link")
	// but whose target lives in a temp directory must be detected via
	// hookEvalSymlinks / filepath.EvalSymlinks (WP-2795, 6143.9, 6174.3).
	targetBin := filepath.Join(tmpTargetDir, "wp")
	if err := os.WriteFile(targetBin, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	realLink := filepath.Join(t.TempDir(), "wp-link")
	if err := os.Symlink(targetBin, realLink); err != nil {
		t.Fatal(err)
	}
	const nonEphemeralLink = "/opt/wp/bin/wp-link"
	const nonEphemeralReal = "/opt/wp/bin/wp-real"
	oldEvalSymlinks := hookEvalSymlinks
	hookEvalSymlinks = func(p string) (string, error) {
		if p == nonEphemeralLink {
			return filepath.EvalSymlinks(realLink)
		}
		return filepath.EvalSymlinks(p)
	}
	t.Cleanup(func() { hookEvalSymlinks = oldEvalSymlinks })

	if ephemeralHookExe(nonEphemeralReal) {
		t.Errorf("ephemeralHookExe(%q) = true, want false for non-ephemeral path", nonEphemeralReal)
	}
	if !ephemeralHookExe(nonEphemeralLink) {
		t.Errorf("ephemeralHookExe missed non-ephemeral symlink %q -> %q", nonEphemeralLink, targetBin)
	}
	swapHookExe(t, nonEphemeralLink)
	newCLIq().refreshHooks()
	if got := readSettings(t, path); !strings.Contains(got, "/x/wp") || strings.Contains(got, "wp-link") {
		t.Errorf("symlinked temp binary refreshed the hooks: %s", got)
	}
}

// WP-2795: explicit `wp hook claude`, `wp hook antigravity`, and `wp setup`
// refuse/skip writing an ephemeral/worktree binary path even when WP_*_SETTINGS
// overrides are set; refreshHooks respects 24h backoff on failed ephemeral
// recovery; refreshHarnessHooks skips disabled Antigravity skills and syncs
// Codex slash files without modifying hooks.json.
func TestHookInstallAndRefreshRefuseEphemeralBinary(t *testing.T) {
	oldGuardTempDirs := guardTempDirs
	guardTempDirs = func() []string { return nil }
	t.Cleanup(func() { guardTempDirs = oldGuardTempDirs })
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "")
	claudePath := filepath.Join(home, ".claude", "settings.json")
	agyPath := filepath.Join(home, ".gemini", "config", "hooks.json")
	codexPath := filepath.Join(home, ".codex", "hooks.json")
	// Even with explicit WP_* path overrides set (common in dotfiles setups),
	// ephemeral binaries must still be refused without --force.
	t.Setenv("WP_CLAUDE_SETTINGS", claudePath)
	t.Setenv("WP_ANTIGRAVITY_HOOKS", agyPath)
	t.Setenv("WP_GEMINI_SETTINGS", filepath.Join(home, ".gemini", "settings.json"))
	t.Setenv("WP_CODEX_HOOKS", codexPath)

	badExe := "/home/claude/.t3/userdata/antigravity-tmp/ac0a3dfd6ddd/run-oM3fDX/mw-r6-repro-y8cu5bb8/wp"
	swapHookExe(t, badExe)

	c, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := hookClaude(c, nil); err == nil || !strings.Contains(err.Error(), "temporary/worktree binary") {
		t.Fatalf("hookClaude with ephemeral exe = %v, want refusal", err)
	}
	if err := hookInstallHarnessCmd(c, "antigravity", nil); err == nil || !strings.Contains(err.Error(), "temporary/worktree binary") {
		t.Fatalf("hook antigravity with ephemeral exe = %v, want refusal", err)
	}

	// wp setup --yes --no-runner skips hook writes when running from an ephemeral binary.
	oldClaude, oldHarness, oldCLIs, oldSvc := claudeInstalled, harnessInstalledFn, detectCLIsFn, runnerServiceFn
	claudeInstalled = func() bool { return true }
	harnessInstalledFn = func(a harness.Adapter) bool { return a.Name() == "antigravity" }
	detectCLIsFn = func(context.Context) []runnerCLI { return nil }
	runnerServiceFn = func() (bool, bool, string) { return false, false, "" }
	t.Cleanup(func() {
		claudeInstalled, harnessInstalledFn, detectCLIsFn, runnerServiceFn = oldClaude, oldHarness, oldCLIs, oldSvc
	})
	e := newEnv(t)
	e.login()
	setupOut := e.wp("setup", "--yes", "--no-runner")
	if !strings.Contains(setupOut, "temporary/worktree binary") {
		t.Fatalf("wp setup with ephemeral exe should report skip:\n%s", setupOut)
	}
	if _, err := os.Stat(claudePath); !os.IsNotExist(err) {
		t.Fatalf("wp setup unexpectedly wrote %s with ephemeral exe", claudePath)
	}
	if _, err := os.Stat(agyPath); !os.IsNotExist(err) {
		t.Fatalf("wp setup unexpectedly wrote %s with ephemeral exe", agyPath)
	}

	// Install valid Antigravity hooks, then verify refreshHarnessHooks ignores ephemeral exe.
	swapHookExe(t, "/opt/wp/bin/wp")
	c2, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := hookInstallHarnessCmd(c2, "antigravity", nil); err != nil {
		t.Fatalf("hook antigravity with real exe: %v", err)
	}
	_ = c2.updateState(func(s *State) {
		s.HarnessHooks["antigravity"].Tried = time.Now().Add(-25 * time.Hour)
	})
	swapHookExe(t, badExe)
	c2.refreshHarnessHooks(harness.ByName("antigravity"))
	if got := readSettings(t, agyPath); !strings.Contains(got, "/opt/wp/bin/wp") || strings.Contains(got, badExe) {
		t.Fatalf("refreshHarnessHooks poisoned antigravity hooks.json:\n%s", got)
	}

	// Disabled Antigravity hooks do not get skills recreated on refresh.
	agySkillsDir := filepath.Join(home, ".gemini", "config", "skills")
	_ = os.RemoveAll(agySkillsDir)
	_ = os.WriteFile(agyPath, []byte(`{"waypoint":{"enabled":false,"PreInvocation":[{"type":"command","command":"/old/wp hook run --harness antigravity --kind pre-invocation"}]}}`), 0o600)
	swapHookExe(t, "/opt/wp/bin/wp")
	_ = c2.updateState(func(s *State) {
		s.HarnessHooks["antigravity"].Schema = 1
		s.HarnessHooks["antigravity"].Tried = time.Time{}
	})
	c2.refreshHarnessHooks(harness.ByName("antigravity"))
	if _, err := os.Stat(filepath.Join(agySkillsDir, "do", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("refreshHarnessHooks created skills while Antigravity hooks were disabled")
	}

	// Existing Codex install receives prompt/skill files via refreshHarnessHooks
	// without rewriting hooks.json (preserving /hooks trust).
	if err := os.MkdirAll(filepath.Dir(codexPath), 0o700); err != nil {
		t.Fatal(err)
	}
	origCodex := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"/old/wp hook run --harness codex --kind event"}]}]}}`
	if err := os.WriteFile(codexPath, []byte(origCodex), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyCodexDoSkill := filepath.Join(home, ".codex", "skills", "do", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(legacyCodexDoSkill), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyCodexDoSkill, []byte("<!-- installed by wp hook codex -->\nold do stub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = c2.updateState(func(s *State) {
		s.HarnessHooks["codex"] = &hooksInstalled{Schema: 3, Exe: "/old/wp", Settings: codexPath}
	})
	c2.refreshHarnessHooks(harness.ByName("codex"))
	if got := readSettings(t, codexPath); got != origCodex {
		t.Fatalf("refreshHarnessHooks modified Codex hooks.json:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "prompts", "wp.md")); err != nil {
		t.Fatalf("refreshHarnessHooks did not install Codex prompts/wp.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "prompts", "do.md")); err != nil {
		t.Fatalf("refreshHarnessHooks did not install Codex prompts/do.md: %v", err)
	}
	if _, err := os.Stat(legacyCodexDoSkill); !os.IsNotExist(err) {
		t.Fatalf("refreshHarnessHooks did not prune retired Codex skills/do/SKILL.md: %v", err)
	}

	// Codex slash sync errors do not advance Codex schema in state; once
	// unblocked with current hooks.json, refreshHarnessHooks advances schema.
	codexErrHome := t.TempDir()
	codexErrHooks := filepath.Join(codexErrHome, ".codex", "hooks.json")
	t.Setenv("WP_CODEX_HOOKS", codexErrHooks)
	if _, err := harness.ByName("codex").Install(codexErrHooks, harness.InstallOpts{Exe: "/opt/wp/bin/wp"}); err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(filepath.Join(codexErrHome, ".codex", "prompts"))
	if err := os.WriteFile(filepath.Join(codexErrHome, ".codex", "prompts"), []byte("blocker"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = c2.updateState(func(s *State) {
		s.HarnessHooks["codex"] = &hooksInstalled{Schema: 3, Exe: "/opt/wp/bin/wp", Settings: codexErrHooks}
	})
	c2.refreshHarnessHooks(harness.ByName("codex"))
	if got := c2.loadState().HarnessHooks["codex"].Schema; got != 3 {
		t.Fatalf("Codex schema advanced to %d despite SyncCodexSlashFiles failure", got)
	}
	_ = os.Remove(filepath.Join(codexErrHome, ".codex", "prompts"))
	_ = c2.updateState(func(s *State) {
		s.HarnessHooks["codex"].Tried = time.Now().Add(-25 * time.Hour)
	})
	c2.refreshHarnessHooks(harness.ByName("codex"))
	if got := c2.loadState().HarnessHooks["codex"].Schema; got != harness.ByName("codex").SchemaVersion() {
		t.Fatalf("Codex schema = %d after successful slash-only refresh, want %d", got, harness.ByName("codex").SchemaVersion())
	}

	// Pre-PR wp setup persisted symlink-resolved dotfiles targets in
	// State.HarnessHooks[*].Settings / State.Hooks.Settings. Refresh must
	// prefer the canonical harness symlink path so slash files are written in
	// ~/.codex, ~/.gemini, and ~/.claude instead of ~/dotfiles.
	dotHome := t.TempDir()
	t.Setenv("HOME", dotHome)
	t.Setenv("WP_CODEX_HOOKS", "")
	t.Setenv("WP_GEMINI_SETTINGS", "")
	t.Setenv("WP_CLAUDE_SETTINGS", "")
	dotCodexDir := filepath.Join(dotHome, "dotfiles", "codex")
	dotGeminiDir := filepath.Join(dotHome, "dotfiles", "gemini")
	dotClaudeDir := filepath.Join(dotHome, "dotfiles", "claude")
	for _, d := range []string{
		dotCodexDir, dotGeminiDir, dotClaudeDir,
		filepath.Join(dotHome, ".codex"),
		filepath.Join(dotHome, ".gemini"),
		filepath.Join(dotHome, ".claude"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dotCodexTarget := filepath.Join(dotCodexDir, "hooks.json")
	dotGeminiTarget := filepath.Join(dotGeminiDir, "settings.json")
	dotClaudeTarget := filepath.Join(dotClaudeDir, "settings.json")
	if err := os.WriteFile(dotCodexTarget, []byte(origCodex), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dotGeminiTarget, []byte(`{"hooks":{"BeforeAgent":[{"hooks":[{"type":"command","command":"/old/wp hook run --harness gemini-cli --kind event"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dotClaudeTarget, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/old/wp hook claude-report"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	canonCodex := filepath.Join(dotHome, ".codex", "hooks.json")
	canonGemini := filepath.Join(dotHome, ".gemini", "settings.json")
	canonClaude := filepath.Join(dotHome, ".claude", "settings.json")
	if err := os.Symlink(dotCodexTarget, canonCodex); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dotGeminiTarget, canonGemini); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dotClaudeTarget, canonClaude); err != nil {
		t.Fatal(err)
	}
	_ = c2.updateState(func(s *State) {
		s.HarnessHooks["codex"] = &hooksInstalled{Schema: 3, Exe: "/old/wp", Settings: dotCodexTarget}
		s.HarnessHooks["gemini-cli"] = &hooksInstalled{Schema: 3, Exe: "/old/wp", Settings: dotGeminiTarget}
		s.Hooks = &hooksInstalled{Schema: hookSchema - 1, Exe: "/old/wp", Settings: dotClaudeTarget}
	})
	c2.refreshHarnessHooks(harness.ByName("codex"))
	c2.refreshHarnessHooks(harness.ByName("gemini-cli"))
	c2.refreshHooks()
	for _, want := range []string{
		filepath.Join(dotHome, ".codex", "prompts", "wp.md"),
		filepath.Join(dotHome, ".codex", "prompts", "do.md"),
		filepath.Join(dotHome, ".gemini", "commands", "wp.toml"),
		filepath.Join(dotHome, ".claude", "commands", "wp.md"),
		filepath.Join(dotHome, ".claude", "commands", "ralph.md"),
		filepath.Join(dotHome, ".claude", "commands", "do.md"),
	} {
		if _, err := os.Stat(want); err != nil {
			t.Errorf("symlink refresh missing %s: %v", want, err)
		}
	}
	for _, cmdFile := range []string{"ralph.md", "do.md"} {
		body, err := os.ReadFile(filepath.Join(dotHome, ".claude", "commands", cmdFile))
		if err != nil {
			t.Fatalf("read %s: %v", cmdFile, err)
		}
		if !strings.Contains(string(body), "disable-model-invocation: true") || strings.Contains(string(body), "wp loop start") {
			t.Errorf("claude %s should disable model invocation and omit loop prose, got:\n%s", cmdFile, body)
		}
	}
	for _, unwanted := range []string{
		filepath.Join(dotHome, ".codex", "skills", "do", "SKILL.md"),
		filepath.Join(dotCodexDir, "prompts", "wp.md"),
		filepath.Join(dotCodexDir, "skills", "do", "SKILL.md"),
		filepath.Join(dotGeminiDir, "commands", "wp.toml"),
		filepath.Join(dotClaudeDir, "commands", "wp.md"),
	} {
		if _, err := os.Stat(unwanted); !os.IsNotExist(err) {
			t.Errorf("symlink refresh polluted or left retired file %s", unwanted)
		}
	}
	stAfter := c2.loadState()
	if stAfter.HarnessHooks["codex"].Settings != canonCodex {
		t.Errorf("codex state Settings = %q, want canonical %q", stAfter.HarnessHooks["codex"].Settings, canonCodex)
	}
	if stAfter.HarnessHooks["gemini-cli"].Settings != canonGemini {
		t.Errorf("gemini state Settings = %q, want canonical %q", stAfter.HarnessHooks["gemini-cli"].Settings, canonGemini)
	}
	if stAfter.Hooks.Settings != canonClaude {
		t.Errorf("claude state Settings = %q, want canonical %q", stAfter.Hooks.Settings, canonClaude)
	}
	// Restore env for remaining assertions in this test.
	t.Setenv("HOME", home)
	t.Setenv("WP_CLAUDE_SETTINGS", claudePath)
	t.Setenv("WP_GEMINI_SETTINGS", filepath.Join(home, ".gemini", "settings.json"))
	t.Setenv("WP_CODEX_HOOKS", codexPath)

	// Ephemeral h.Exe heals immediately once when Tried is zero, and respects
	// 24h backoff if the target settings file cannot be parsed.
	if err := os.MkdirAll(filepath.Dir(claudePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudePath, []byte(`{invalid json`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = c2.updateState(func(s *State) {
		s.Hooks = &hooksInstalled{Schema: hookSchema, Exe: badExe, Settings: claudePath}
	})
	c3, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	c3.refreshHooks()
	firstTried := c3.loadState().Hooks.Tried
	if firstTried.IsZero() {
		t.Fatalf("expected failed ephemeral refresh to stamp Tried")
	}
	c3.refreshHooks()
	if secondTried := c3.loadState().Hooks.Tried; !secondTried.Equal(firstTried) {
		t.Fatalf("failed ephemeral refresh ignored 24h backoff: first=%v second=%v", firstTried, secondTried)
	}

	// --force explicitly overrides the guard when intentional.
	_ = os.Remove(claudePath)
	swapHookExe(t, badExe)
	if err := hookClaude(c3, []string{"--force"}); err != nil {
		t.Fatalf("hookClaude --force: %v", err)
	}
}

func TestWorkRoot(t *testing.T) {
	home := "/home/me"
	for cwd, want := range map[string]string{
		"/projects/management/waypoint":         "/projects",
		"/projects/x/.claude/worktrees/agent-1": "/projects",
		"/home/me/code/app":                     "/home/me/code",
		"/home/me/code":                         "/home/me/code",
		"/home/me":                              "",
		"/home/me/.config/waypoint":             "",
		"/home/me/Downloads/x":                  "",
		"/":                                     "",
		"/etc/nginx":                            "",
		"/usr/local/src/x":                      "",
		"/mnt/data/repos/x":                     "/mnt/data",
		"/mnt":                                  "",
		"/home/other/code":                      "",
		"relative/path":                         "",
		"/srv/ci/build":                         "/srv",
		filepath.Join(os.TempDir(), "claude-xyz", "a"): "",
	} {
		if got := workRoot(cwd, home); got != want {
			t.Errorf("workRoot(%s) = %q, want %q", cwd, got, want)
		}
	}
	if got := workRoot("/data/other", "/data/me"); got != "" {
		t.Errorf("a root above home: %q", got)
	}
}

func TestDecodeProjectDir(t *testing.T) {
	base := t.TempDir()
	want := filepath.Join(base, "my-app", ".hidden", "sub_dir")
	if err := os.MkdirAll(want, 0o700); err != nil {
		t.Fatal(err)
	}
	enc := strings.NewReplacer("/", "-", ".", "-", "_", "-").Replace(want)
	if got := decodeProjectDir(enc); got != want {
		t.Errorf("decodeProjectDir(%s) = %q, want %q", enc, got, want)
	}
	gone := strings.NewReplacer("/", "-", ".", "-", "_", "-").Replace(filepath.Join(base, "my-app", "deleted"))
	if got := decodeProjectDir(gone); got != filepath.Join(base, "my-app") {
		t.Errorf("decodeProjectDir(%s) = %q", gone, got)
	}
}

// Session folders under ~/.claude/projects give the runner's default
// folders: from a transcript's cwd, or else from the folder's name.
func TestClaudeWorkRoots(t *testing.T) {
	home := t.TempDir()
	code, work := filepath.Join(home, "code"), filepath.Join(home, "my-work")
	claude := filepath.Join(home, ".claude")
	cwds := map[string]bool{
		filepath.Join(code, "app"):          true,
		filepath.Join(code, "lib"):          true,
		filepath.Join(work, "x-y"):          false,
		home:                                true,
		filepath.Join(home, ".config", "x"): true,
	}
	for cwd, transcript := range cwds {
		_ = os.MkdirAll(cwd, 0o700)
		dir := filepath.Join(claude, "projects", strings.NewReplacer("/", "-", ".", "-").Replace(cwd))
		_ = os.MkdirAll(dir, 0o700)
		if transcript {
			_ = os.WriteFile(filepath.Join(dir, "s.jsonl"), []byte(`{"type":"summary"}`+"\n"+`{"cwd":"`+cwd+`"}`+"\n"), 0o600)
		}
	}
	got := claudeWorkRoots(claude, home)
	if strings.Join(got, ",") != code+","+work {
		t.Errorf("roots = %v, want %s (most used first) and %s", got, code, work)
	}
	if got := claudeWorkRoots(filepath.Join(home, "nothing"), home); len(got) != 0 {
		t.Errorf("no Claude Code: %v", got)
	}
}

// setupEnv points wp setup at temporary everything: settings, units,
// Claude Code's folder, the binaries it installs, and the answers.
type setupEnv struct {
	*env
	home, settings, units string
	calls                 []string
	active                bool
	answers               string
	noTTY                 bool
}

func newSetupEnv(t *testing.T) *setupEnv {
	if runtime.GOOS != "linux" {
		t.Skip("the runner service here is systemd")
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("no systemctl")
	}
	e := newEnv(t)
	e.runnerUser("robin")
	s := &setupEnv{env: e}
	s.home = t.TempDir()
	t.Setenv("HOME", s.home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(s.home, ".claude"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(s.home, ".config"))
	s.units = filepath.Join(s.home, ".config", "systemd", "user")
	s.settings = filepath.Join(s.home, ".claude", "settings.json")
	t.Setenv("WP_CLAUDE_SETTINGS", s.settings)
	app := filepath.Join(s.home, "code", "app")
	_ = os.MkdirAll(app, 0o700)
	proj := filepath.Join(s.home, ".claude", "projects", strings.NewReplacer("/", "-", ".", "-").Replace(app))
	_ = os.MkdirAll(proj, 0o700)
	_ = os.WriteFile(filepath.Join(proj, "s.jsonl"), []byte(`{"cwd":"`+app+`"}`+"\n"), 0o600)

	swapHookExe(t, "/usr/local/bin/wp")
	oldSvc, oldClaude, oldAgy, oldAnswers, oldRun, oldWait := serviceExe, claudeInstalled, antigravityInstalled, openAnswers, sysRun, onlineWait
	serviceExe = func() (string, error) { return "/usr/local/bin/wp", nil }
	claudeInstalled = func() bool { return true }
	antigravityInstalled = func() bool { return false }
	openAnswers = func() io.ReadCloser {
		if s.noTTY {
			return nil
		}
		return io.NopCloser(strings.NewReader(s.answers))
	}
	sysRun = func(name string, args ...string) (string, error) {
		call := name + " " + strings.Join(args, " ")
		s.calls = append(s.calls, call)
		if strings.HasSuffix(call, "is-active "+unitName) && s.active {
			return "active", nil
		}
		return "", nil
	}
	onlineWait = 0
	t.Cleanup(func() {
		serviceExe, claudeInstalled, antigravityInstalled, openAnswers, sysRun, onlineWait = oldSvc, oldClaude, oldAgy, oldAnswers, oldRun, oldWait
	})
	return s
}

func TestSetupSetsTheMachineUpAndIsSafeToRunAgain(t *testing.T) {
	s := newSetupEnv(t)
	code := filepath.Join(s.home, "code")

	s.noTTY = true
	out, exit := s.run("setup")
	if exit != 2 || !strings.Contains(out, "--yes") {
		t.Errorf("no terminal: exit %d\n%s", exit, out)
	}
	if _, err := os.Stat(s.settings); err == nil {
		t.Error("settings written without consent")
	}
	s.noTTY, s.answers = false, "n\n"
	if out := s.wp("setup"); !strings.Contains(out, "Nothing changed") {
		t.Errorf("answered no:\n%s", out)
	}

	s.answers = "\n"
	out = s.wp("setup")
	t.Log(out)
	for _, want := range []string{
		"already signed in as @robin",
		"install the hooks in ~/.claude/settings.json",
		"where Claude Code has worked on this computer",
		"~/code\n",
		"Go ahead? [Y/n]",
		"Done.",
		"Runner: a systemd user service; allowed: ~/code.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("setup output lacks %q:\n%s", want, out)
		}
	}
	if got := readSettings(t, s.settings); !strings.Contains(got, "/usr/local/bin/wp hook claude-event") || strings.Contains(got, "--no-prompts") {
		t.Errorf("hooks: %s", got)
	}
	unit, err := os.ReadFile(filepath.Join(s.units, unitName))
	if err != nil || !strings.Contains(string(unit), "ExecStart=/usr/local/bin/wp runner --allow "+code+"\n") {
		t.Errorf("unit = %s (%v)", unit, err)
	}
	st := (&cli{dir: s.dir}).loadState()
	if st.Hooks == nil || st.Hooks.Schema != hookSchema || st.Runner == nil || strings.Join(st.Runner.Allow, ",") != code {
		t.Errorf("state: hooks %+v runner %+v", st.Hooks, st.Runner)
	}

	s.active, s.calls = true, nil
	out = s.wp("setup", "--yes")
	if !strings.Contains(out, "are up to date") || !strings.Contains(out, "installed and running already") || strings.Contains(out, "Go ahead") {
		t.Errorf("second run:\n%s", out)
	}
	for _, c := range s.calls {
		if strings.Contains(c, "restart") || strings.Contains(c, "enable") {
			t.Errorf("the second run touched the service: %v", s.calls)
		}
	}

	other := filepath.Join(s.home, "work")
	_ = os.MkdirAll(other, 0o700)
	s.wp("setup", "--yes", "--no-prompts", "--allow", other, "--name", "box", "--no-hooks")
	unit, _ = os.ReadFile(filepath.Join(s.units, unitName))
	if !strings.Contains(string(unit), "runner --name box --allow "+other+"\n") {
		t.Errorf("unit after --allow = %s", unit)
	}
	if got := readSettings(t, s.settings); strings.Contains(got, "--no-prompts") {
		t.Errorf("--no-hooks changed the hooks: %s", got)
	}
	s.wp("setup", "--yes", "--no-prompts", "--no-runner")
	s.wp("setup", "--yes", "--no-runner")
	if got := readSettings(t, s.settings); !strings.Contains(got, "claude-event --no-prompts") {
		t.Errorf("--no-prompts wasn't kept: %s", got)
	}
	unit, _ = os.ReadFile(filepath.Join(s.units, unitName))
	if !strings.Contains(string(unit), "--name box") {
		t.Errorf("--no-runner changed the runner: %s", unit)
	}
}

// cliServer serves wp binaries (shell scripts that print a version) and
// says it runs version.
func cliServer(t *testing.T, version, binVersion string, badSum bool) *env {
	t.Helper()
	dir := t.TempDir()
	bin := cliBin(binVersion)
	if err := os.WriteFile(filepath.Join(dir, cliAsset()), []byte(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(bin))
	if badSum {
		sum[0] ^= 0xff
	}
	sums := hex.EncodeToString(sum[:]) + "  " + cliAsset() + "\n" + strings.Repeat("0", 64) + "  wp-other-os\n"
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums), 0o644); err != nil {
		t.Fatal(err)
	}
	return newEnvWith(t, func(cfg *api.Config, url string) {
		cfg.Version, cfg.CLIDir, cfg.BaseURL = version, dir, url
	})
}

// cliBin is the wp release v that cliServer serves.
func cliBin(v string) string {
	return "#!/bin/sh\nif [ \"$1\" = version ]; then echo \"wp " + v + "\"; exit 0; fi\necho \"$@\" >> \"$WP_FAKE_LOG\"\n"
}

// installedWP makes the "installed" wp an update replaces.
func installedWP(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "bin", "wp")
	_ = os.MkdirAll(filepath.Dir(exe), 0o755)
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := selfExe
	selfExe = func() (string, error) { return exe, nil }
	t.Cleanup(func() { selfExe = old })
	return exe
}

func setVersion(t *testing.T, v string) {
	old := version
	version = v
	t.Cleanup(func() { version = old })
}

func TestUpdate(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	exe := installedWP(t)
	setVersion(t, "v1.1.0")

	if out := e.wp("upgrade", "--check"); !strings.Contains(out, "v1.1.0") || !strings.Contains(out, "wp upgrade installs v1.2.0") {
		t.Errorf("--check:\n%s", out)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Fatal("--check changed the binary")
	}
	out := e.wp("upgrade")
	if b, _ := os.ReadFile(exe); !strings.Contains(string(b), "wp v1.2.0") || !strings.Contains(out, "from v1.1.0 to v1.2.0") {
		t.Errorf("update: %s\nbinary %s", out, b)
	}
	if fi, _ := os.Stat(exe); fi.Mode()&0o111 == 0 {
		t.Error("the new wp isn't executable")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".wp-update-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	setVersion(t, "v1.2.0")
	if out := e.wp("upgrade"); !strings.Contains(out, "serves already") {
		t.Errorf("same version: %s", out)
	}
}

func TestUpdateRefusesABadDownload(t *testing.T) {
	setVersion(t, "v1.1.0")
	for name, e := range map[string]*env{
		"checksum": cliServer(t, "v1.2.0", "v1.2.0", true),
		"version":  cliServer(t, "v1.2.0", "v1.1.9", false),
	} {
		exe := installedWP(t)
		t.Setenv("WAYPOINT_SERVER", e.url)
		out, code := e.run("upgrade")
		if code == 0 || !strings.Contains(out, "not installing") {
			t.Errorf("%s: exit %d: %s", name, code, out)
		}
		if b, _ := os.ReadFile(exe); string(b) != "old" {
			t.Errorf("%s: the binary was replaced", name)
		}
	}
}

// The SessionStart hook starts `wp upgrade --auto` in the background once a
// day, for release builds only; --auto updates and records what happened.
func TestAutoUpdateFromTheHook(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	exe := installedWP(t)
	var mu sync.Mutex
	var started []string
	old := backgroundStart
	backgroundStart = func(bin string, args ...string) bool {
		mu.Lock()
		started = append(started, bin+" "+strings.Join(args, " "))
		mu.Unlock()
		return true
	}
	t.Cleanup(func() { backgroundStart = old })
	cl := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	setVersion(t, "dev")
	cl().autoUpdateInBackground()
	if len(started) != 0 {
		t.Fatalf("a dev build looked for updates: %v", started)
	}
	setVersion(t, "v1.1.0")
	t.Setenv("WAYPOINT_NO_AUTO_UPDATE", "1")
	cl().autoUpdateInBackground()
	if len(started) != 0 {
		t.Fatalf("WAYPOINT_NO_AUTO_UPDATE was ignored: %v", started)
	}
	t.Setenv("WAYPOINT_NO_AUTO_UPDATE", "")
	cl().autoUpdateInBackground()
	cl().autoUpdateInBackground()
	if len(started) != 1 || started[0] != exe+" upgrade --auto" {
		t.Fatalf("started %v", started)
	}

	e.wp("upgrade", "--auto")
	if b, _ := os.ReadFile(exe); !strings.Contains(string(b), "wp v1.2.0") {
		t.Error("--auto didn't update")
	}
	if u := cl().state.Update; u == nil || u.Server != "v1.2.0" || !strings.Contains(u.Result, "updated from v1.1.0 to v1.2.0") {
		t.Errorf("recorded %+v", u)
	}
	_ = os.WriteFile(exe, []byte("old"), 0o755)
	setVersion(t, "v1.1.0-dirty")
	e.wp("upgrade", "--auto")
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Error("--auto updated a -dirty build")
	}
}

// A runner on a release build updates itself to the server's version
// before it takes work, and asks to be restarted on the new wp.
func TestRunnerUpdatesItself(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	e.runnerUser("robin")
	exe := installedWP(t)
	setVersion(t, "v1.1.0")
	var out syncBuffer
	c := &cli{dir: e.dir, out: &out, err: &out}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := runRunner(ctx, c, runnerOpts{Name: "box", MaxJobs: 1, PollWait: 0, NoUsageSync: true})
	var re *restartError
	if !errors.As(err, &re) || re.exe != exe {
		t.Fatalf("runner ended with %v\n%s", err, out.String())
	}
	if b, _ := os.ReadFile(exe); !strings.Contains(string(b), "wp v1.2.0") {
		t.Errorf("binary not replaced:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Updated "+exe+" to wp v1.2.0.") || !strings.Contains(out.String(), "Restarting on wp v1.2.0 at "+exe) {
		t.Errorf("log:\n%s", out.String())
	}

	_ = os.WriteFile(exe, []byte("old"), 0o755)
	out = syncBuffer{}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel2()
	if err := runRunner(ctx2, c, runnerOpts{Name: "box", MaxJobs: 1, PollWait: 0.2, NoUsageSync: true, NoAutoUpdate: true}); err != nil {
		t.Fatalf("runner: %v", err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Error("--no-auto-update updated")
	}
}

// The installer, piped to sh, installs wp and goes on to wp setup with the
// arguments given: /setup always, /cli after "setup".
func TestInstallScriptRunsSetup(t *testing.T) {
	for _, tool := range []string{"sh", "curl", "uname", "mktemp"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("no " + tool)
		}
	}
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	for _, tc := range []struct{ path, args, want string }{
		{"/setup", "--yes --allow /x", "setup --yes --allow /x"},
		{"/setup", "", "setup"},
		{"/cli", "setup --no-runner", "setup --no-runner"},
		{"/cli", "", ""},
	} {
		dir := t.TempDir()
		log := filepath.Join(dir, "log")
		script := filepath.Join(dir, "install.sh")
		out, err := exec.Command("curl", "-fsSL", "-o", script, e.url+tc.path).CombinedOutput() // #nosec G204 -- the test server
		if err != nil {
			t.Fatalf("curl: %v %s", err, out)
		}
		cmd := exec.Command("sh", append([]string{script}, strings.Fields(tc.args)...)...) // #nosec G204 -- the script just served
		cmd.Env = append(os.Environ(), "WP_INSTALL_DIR="+filepath.Join(dir, "bin"), "WP_FAKE_LOG="+log)
		cmd.Stdin = bytes.NewReader(nil)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %s: %v\n%s", tc.path, tc.args, err, out)
		}
		b, _ := os.ReadFile(log)
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		if lines[0] != "config server "+e.url {
			t.Errorf("%s %s: first ran %q", tc.path, tc.args, lines[0])
		}
		got := ""
		if len(lines) > 1 {
			got = lines[1]
		}
		if got != tc.want {
			t.Errorf("%s %s: ran %q, want %q", tc.path, tc.args, got, tc.want)
		}
	}
}

func TestAgentCLISummary(t *testing.T) {
	got := strings.Join(agentCLISummary([]runnerCLI{
		{Name: "claude", SignedIn: boolp(true), Detail: "claude.ai"},
		{Name: "cursor", SignedIn: boolp(false), Detail: "Not logged in"},
	}), "\n")
	if !strings.Contains(got, "Coding agents here: Claude Code (claude.ai), Cursor (signed out).") ||
		!strings.Contains(got, "To do: sign Cursor in: cursor-agent login.") || strings.Contains(got, "cursor.com/install") {
		t.Errorf("summary =\n%s", got)
	}
	if got := strings.Join(agentCLISummary(nil), "\n"); !strings.Contains(got, "none found") || !strings.Contains(got, "cursor.com/install") {
		t.Errorf("nothing found =\n%s", got)
	}
}

func TestSetupGoesOnPastABadAntigravityHooksFile(t *testing.T) {
	s := newSetupEnv(t)
	antigravityInstalled = func() bool { return true }
	agy := filepath.Join(s.home, ".gemini", "config", "hooks.json")
	if err := os.MkdirAll(filepath.Dir(agy), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agy, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.answers = "\n"
	out := s.wp("setup")
	if !strings.Contains(out, "Antigravity      skipped:") || !strings.Contains(out, "install the hooks in ~/.claude/settings.json") || !strings.Contains(out, "Done.") {
		t.Errorf("setup output:\n%s", out)
	}
	if got, _ := os.ReadFile(agy); string(got) != "{not json" {
		t.Errorf("agy's file changed: %s", got)
	}
}
