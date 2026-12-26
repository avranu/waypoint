package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/harness"
)

func fakeWp(t *testing.T) string {
	t.Helper()
	return fakeWpIn(t, t.TempDir())
}

func fakeWpIn(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "wp")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return exe
}

func makeLinkedWorktree(t *testing.T, base, name string) string {
	t.Helper()
	gitCommon := filepath.Join(base, "repo", ".git")
	wtGitDir := filepath.Join(gitCommon, "worktrees", name)
	if err := os.MkdirAll(wtGitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wtDir := filepath.Join(base, name)
	if err := os.MkdirAll(wtDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return wtDir
}

// Hooks that run a wp which is still there stay on it when another wp's
// hook runs, even with no record of the install (a separate config
// directory beside the user's real settings). Once it is gone they move
// immediately because the skip did not consume the day's refresh slot.
func TestHooksRefreshKeepsAWorkingWp(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "")
	installed, other := fakeWp(t), fakeWp(t)
	path := writeSettings(t, map[string]any{"hooks": map[string]any{
		"Stop": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": installed + " hook claude-report"}}}},
	}})
	swapHookExe(t, other)
	refresh := func() string {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		c.refreshHooks()
		return readSettings(t, path)
	}
	if got := refresh(); !strings.Contains(got, installed) || strings.Contains(got, other) {
		t.Fatalf("moved off a working wp:\n%s", got)
	}
	if err := os.Remove(installed); err != nil {
		t.Fatal(err)
	}
	if got := refresh(); !strings.Contains(got, other+" hook claude-report") {
		t.Fatalf("not moved off a deleted wp:\n%s", got)
	}
}

// The same for the other harnesses (Gemini CLI and Antigravity).
func TestHarnessRefreshKeepsAWorkingWp(t *testing.T) {
	for _, tc := range []struct {
		name, envVar string
	}{
		{"gemini-cli", "WP_GEMINI_SETTINGS"},
		{"antigravity", "WP_ANTIGRAVITY_HOOKS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
			t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "")
			installed, other := fakeWp(t), fakeWp(t)
			path := filepath.Join(t.TempDir(), "hooks.json")
			t.Setenv(tc.envVar, path)
			adapter := harness.ByName(tc.name)
			if _, err := adapter.Install(path, harness.InstallOpts{Exe: installed}); err != nil {
				t.Fatal(err)
			}
			swapHookExe(t, other)
			c, err := newCLI(io.Discard, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			c.refreshHarnessHooks(adapter)
			if got := readSettings(t, path); !strings.Contains(got, installed) || strings.Contains(got, other) {
				t.Fatalf("moved off a working wp:\n%s", got)
			}
			// A skip must not consume the day's refresh slot.
			if h := c.freshState().HarnessHooks[tc.name]; h != nil && !h.Tried.IsZero() {
				t.Fatalf("skip stamped Tried: %+v", h)
			}
			// A file that can't be run is no wp to stay on.
			if err := os.Chmod(installed, 0o600); err != nil {
				t.Fatal(err)
			}
			c.refreshHarnessHooks(adapter)
			if got := readSettings(t, path); !strings.Contains(got, other) {
				t.Fatalf("stayed on a wp that can't be run:\n%s", got)
			}
		})
	}
}

// A wp in a temporary directory doesn't go into settings kept outside one,
// whether the settings file does not exist yet or already has content.
// Dry-run and uninstall remain allowed.
func TestHookInstallRefusesATemporaryWp(t *testing.T) {
	e := newEnv(t)
	exe := fakeWp(t)
	swapHookExe(t, exe)
	old := guardTempDirs
	guardTempDirs = func() []string { return []string{filepath.Dir(exe)} }
	t.Cleanup(func() { guardTempDirs = old })
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, h := range []string{"claude", "gemini", "antigravity"} {
		out, code := e.run("hook", h)
		if code == 0 || !strings.Contains(out, "temporary directory") {
			t.Errorf("wp hook %s (fresh): exit %d\n%s", h, code, out)
		}
	}
	for _, f := range []string{".claude/settings.json", ".gemini/settings.json", ".gemini/config/hooks.json"} {
		if _, err := os.Stat(filepath.Join(home, f)); !os.IsNotExist(err) {
			t.Errorf("%s was written (%v)", f, err)
		}
	}

	// Pre-existing settings files must not be overwritten either.
	existing := `{"existing":true}`
	claudePath := filepath.Join(home, ".claude", "settings.json")
	geminiPath := filepath.Join(home, ".gemini", "settings.json")
	agyPath := filepath.Join(home, ".gemini", "config", "hooks.json")
	for _, p := range []string{claudePath, geminiPath, agyPath} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(existing), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, h := range []string{"claude", "gemini", "antigravity"} {
		out, code := e.run("hook", h)
		if code == 0 || !strings.Contains(out, "temporary directory") {
			t.Errorf("wp hook %s (existing): exit %d\n%s", h, code, out)
		}
	}
	for _, p := range []string{claudePath, geminiPath, agyPath} {
		if got := readSettings(t, p); got != existing {
			t.Errorf("%s was rewritten: %s", p, got)
		}
	}

	// Dry-run and uninstall are exempt on both Claude and harness wrappers.
	if _, err := installClaudeHooks(claudePath, hookInstallOpts{exe: exe, dryRun: true}); err != nil {
		t.Errorf("installClaudeHooks dryRun refused temp exe: %v", err)
	}
	if _, err := installClaudeHooks(claudePath, hookInstallOpts{exe: exe, uninstall: true}); err != nil {
		t.Errorf("installClaudeHooks uninstall refused temp exe: %v", err)
	}
	gemini := harness.ByName("gemini-cli")
	if _, err := installHarnessHooks(gemini, geminiPath, harness.InstallOpts{Exe: exe, DryRun: true}); err != nil {
		t.Errorf("installHarnessHooks dryRun refused temp exe: %v", err)
	}
	if _, err := installHarnessHooks(gemini, geminiPath, harness.InstallOpts{Exe: exe, Uninstall: true}); err != nil {
		t.Errorf("installHarnessHooks uninstall refused temp exe: %v", err)
	}
}

// A build in a temp dir, cache dir, linked worktree, or Claude's scratch dir
// goes away too, and neither an explicit install, an automatic refresh (without
// stamping Tried), nor wp setup puts it in lasting settings.
func TestHookInstallRefusesADisposableWp(t *testing.T) {
	for name, setupExe := range map[string]func(t *testing.T) string{
		"temp dir": func(t *testing.T) string {
			dir := t.TempDir()
			old := guardTempDirs
			guardTempDirs = func() []string { return []string{dir} }
			t.Cleanup(func() { guardTempDirs = old })
			return fakeWpIn(t, dir)
		},
		"cache dir": func(t *testing.T) string {
			old := guardTempDirs
			guardTempDirs = func() []string { return nil }
			t.Cleanup(func() { guardTempDirs = old })
			cache := t.TempDir()
			t.Setenv("XDG_CACHE_HOME", cache)
			return fakeWpIn(t, filepath.Join(cache, "build"))
		},
		"linked worktree": func(t *testing.T) string {
			old := guardTempDirs
			guardTempDirs = func() []string { return nil }
			t.Cleanup(func() { guardTempDirs = old })
			wt := makeLinkedWorktree(t, t.TempDir(), "wt-1")
			return fakeWpIn(t, wt)
		},
		"claude scratch": func(t *testing.T) string {
			old := guardTempDirs
			guardTempDirs = func() []string { return nil }
			t.Cleanup(func() { guardTempDirs = old })
			dir := t.TempDir()
			t.Setenv("CLAUDE_CODE_TMPDIR", dir)
			return fakeWpIn(t, dir)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			e := newEnv(t)
			e.login()
			t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "")
			exe := setupExe(t)
			swapHookExe(t, exe)

			home := t.TempDir()
			t.Setenv("HOME", home)
			claudePath := filepath.Join(home, ".claude", "settings.json")
			geminiPath := filepath.Join(home, ".gemini", "settings.json")
			agyPath := filepath.Join(home, ".gemini", "config", "hooks.json")
			t.Setenv("WP_CLAUDE_SETTINGS", claudePath)
			t.Setenv("WP_GEMINI_SETTINGS", geminiPath)
			t.Setenv("WP_ANTIGRAVITY_HOOKS", agyPath)

			goneClaude := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/nonexistent/wp hook claude-report"}]}]}}`
			if err := os.MkdirAll(filepath.Dir(claudePath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(claudePath, []byte(goneClaude), 0o600); err != nil {
				t.Fatal(err)
			}
			gemini := harness.ByName("gemini-cli")
			agy := harness.ByName("antigravity")
			if _, err := gemini.Install(geminiPath, harness.InstallOpts{Exe: "/nonexistent/wp"}); err != nil {
				t.Fatal(err)
			}
			if _, err := agy.Install(agyPath, harness.InstallOpts{Exe: "/nonexistent/wp"}); err != nil {
				t.Fatal(err)
			}
			goneGemini := readSettings(t, geminiPath)
			goneAgy := readSettings(t, agyPath)

			oldInstalled, oldHarness, oldCLIs := claudeInstalled, harnessInstalledFn, detectCLIsFn
			claudeInstalled = func() bool { return true }
			harnessInstalledFn = func(a harness.Adapter) bool {
				return a.Name() == "gemini-cli" || a.Name() == "antigravity"
			}
			detectCLIsFn = func(context.Context) []runnerCLI { return nil }
			t.Cleanup(func() { claudeInstalled, harnessInstalledFn, detectCLIsFn = oldInstalled, oldHarness, oldCLIs })

			if out, code := e.run("hook", "claude"); code == 0 || !strings.Contains(out, "won't install hooks") {
				t.Errorf("wp hook claude: exit %d\n%s", code, out)
			}
			c, err := newCLI(io.Discard, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			c.refreshHooks()
			c.refreshHarnessHooks(gemini)
			c.refreshHarnessHooks(agy)
			st := c.freshState()
			if st.Hooks != nil && !st.Hooks.Tried.IsZero() {
				t.Errorf("refused Claude refresh stamped Tried: %+v", st.Hooks)
			}
			for _, hname := range []string{"gemini-cli", "antigravity"} {
				if h := st.HarnessHooks[hname]; h != nil && !h.Tried.IsZero() {
					t.Errorf("refused %s refresh stamped Tried: %+v", hname, h)
				}
			}

			out := e.wp("setup", "--yes", "--no-runner")
			for _, want := range []string{"Claude Code hooks: skipped", "Gemini CLI hooks: skipped", "Antigravity hooks: skipped", "won't install hooks", "Done."} {
				if !strings.Contains(out, want) {
					t.Errorf("setup output lacks %q:\n%s", want, out)
				}
			}
			if got := readSettings(t, claudePath); got != goneClaude {
				t.Errorf("Claude settings were rewritten:\n%s", got)
			}
			if got := readSettings(t, geminiPath); got != goneGemini {
				t.Errorf("Gemini settings were rewritten:\n%s", got)
			}
			if got := readSettings(t, agyPath); got != goneAgy {
				t.Errorf("Antigravity hooks were rewritten:\n%s", got)
			}
		})
	}
}

// Even when lasting settings already point at this disposable wp (so dry-run
// reports no changes), wp setup skips hooks instead of aborting in runSetup.
func TestSetupSkipsAlreadyCurrentDisposableHooks(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	e := newEnv(t)
	e.login()

	// First install hooks using exe while guardTempDirs allows it (simulating
	// settings that already point at the disposable binary).
	exeDir := t.TempDir()
	exe := fakeWpIn(t, exeDir)
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudePath := filepath.Join(home, ".claude", "settings.json")
	geminiPath := filepath.Join(home, ".gemini", "settings.json")
	t.Setenv("WP_CLAUDE_SETTINGS", claudePath)
	t.Setenv("WP_GEMINI_SETTINGS", geminiPath)

	old := guardTempDirs
	guardTempDirs = func() []string { return nil }
	t.Cleanup(func() { guardTempDirs = old })
	if _, err := installClaudeHooks(claudePath, hookInstallOpts{exe: exe}); err != nil {
		t.Fatal(err)
	}
	if _, err := harness.ByName("gemini-cli").Install(geminiPath, harness.InstallOpts{Exe: exe}); err != nil {
		t.Fatal(err)
	}

	// Now treat exeDir as temporary while home is lasting.
	guardTempDirs = func() []string { return []string{exeDir} }
	swapHookExe(t, exe)
	oldInstalled, oldHarness, oldCLIs := claudeInstalled, harnessInstalledFn, detectCLIsFn
	claudeInstalled = func() bool { return true }
	harnessInstalledFn = func(a harness.Adapter) bool { return a.Name() == "gemini-cli" }
	detectCLIsFn = func(context.Context) []runnerCLI { return nil }
	t.Cleanup(func() { claudeInstalled, harnessInstalledFn, detectCLIsFn = oldInstalled, oldHarness, oldCLIs })

	out := e.wp("setup", "--yes", "--no-runner")
	for _, want := range []string{"Claude Code hooks: skipped", "Gemini CLI hooks: skipped", "won't install hooks", "Done."} {
		if !strings.Contains(out, want) {
			t.Errorf("setup output lacks %q:\n%s", want, out)
		}
	}
}

func TestLastingInstallAndDisposableBuild(t *testing.T) {
	// Real default guardTempDirs (os.TempDir()) refuses a temp exe against a
	// lasting settings path (including one whose parent does not exist yet).
	tempExe := fakeWp(t)
	if err := lastingInstall(tempExe, "/nonexistent-lasting-home/.claude/settings.json"); err == nil || !strings.Contains(err.Error(), "temporary directory") {
		t.Errorf("default temp dir guard: got %v, want temporary directory error", err)
	}

	// Bare fallback "wp" is allowed (resolves via PATH, not a pinned temp path).
	if err := lastingInstall("wp", "/nonexistent-lasting-home/.claude/settings.json"); err != nil {
		t.Errorf("relative fallback wp: %v", err)
	}

	// Controlled roots for symlink, prefix, cache, worktree, submodule, and stray .git tests.
	base := t.TempDir()
	tmpRoot := filepath.Join(base, "tmp")
	tmpSibling := filepath.Join(base, "tmp2")
	cacheRoot := filepath.Join(base, "cache")
	homeRoot := filepath.Join(base, "home")
	for _, d := range []string{tmpRoot, tmpSibling, cacheRoot, homeRoot} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := guardTempDirs
	guardTempDirs = func() []string { return []string{tmpRoot} }
	t.Cleanup(func() { guardTempDirs = old })
	t.Setenv("XDG_CACHE_HOME", cacheRoot)
	t.Setenv("CLAUDE_CODE_TMPDIR", "")

	lastingSettings := filepath.Join(homeRoot, ".claude", "settings.json")

	// Sibling directory sharing a prefix with tmpRoot is NOT temp.
	siblingExe := fakeWpIn(t, tmpSibling)
	if err := lastingInstall(siblingExe, lastingSettings); err != nil {
		t.Errorf("sibling prefix dir falsely refused: %v", err)
	}

	// Symlink outside tmpRoot pointing to a binary inside tmpRoot IS refused.
	realTmpExe := fakeWpIn(t, tmpRoot)
	symExe := filepath.Join(homeRoot, "wp-link")
	if err := os.Symlink(realTmpExe, symExe); err != nil {
		t.Fatal(err)
	}
	if err := lastingInstall(symExe, lastingSettings); err == nil {
		t.Errorf("symlink to temp exe should be refused")
	}

	// Settings inside a symlink to tmpRoot are ephemeral (allowed).
	symHome := filepath.Join(homeRoot, "tmp-link")
	if err := os.Symlink(tmpRoot, symHome); err != nil {
		t.Fatal(err)
	}
	if err := lastingInstall(realTmpExe, filepath.Join(symHome, "settings.json")); err != nil {
		t.Errorf("settings symlinked into temp dir: %v", err)
	}

	// Settings inside a cache dir or linked worktree are NOT ephemeral: a
	// disposable exe must still be refused for them.
	wtDir := makeLinkedWorktree(t, base, "wt-settings")
	if err := lastingInstall(realTmpExe, filepath.Join(cacheRoot, "claude", "settings.json")); err == nil {
		t.Errorf("expected refusal for settings inside cache dir")
	}
	if err := lastingInstall(realTmpExe, filepath.Join(wtDir, ".claude", "settings.json")); err == nil {
		t.Errorf("expected refusal for settings inside linked worktree")
	}

	// Linked git worktree exe is refused; dangling worktree layout is refused.
	wtExe := fakeWpIn(t, wtDir)
	if err := lastingInstall(wtExe, lastingSettings); err == nil || !strings.Contains(err.Error(), "linked git worktree") {
		t.Errorf("linked worktree exe: got %v", err)
	}
	danglingWT := filepath.Join(base, "dangling-wt")
	if err := os.MkdirAll(danglingWT, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(danglingWT, ".git"), []byte("gitdir: /nonexistent/repo/.git/worktrees/wt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := lastingInstall(fakeWpIn(t, danglingWT), lastingSettings); err == nil {
		t.Errorf("dangling worktree exe should be refused")
	}

	// Git submodule inside a main repo is NOT a linked worktree (allowed).
	mainRepo := filepath.Join(base, "main-repo")
	modGitDir := filepath.Join(mainRepo, ".git", "modules", "sub")
	subDir := filepath.Join(mainRepo, "sub")
	for _, d := range []string{modGitDir, subDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(subDir, ".git"), []byte("gitdir: ../.git/modules/sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := lastingInstall(fakeWpIn(t, subDir), lastingSettings); err != nil {
		t.Errorf("git submodule inside main repo falsely refused: %v", err)
	}

	// Git submodule nested inside a linked worktree IS refused.
	wtSub := filepath.Join(wtDir, "sub")
	if err := os.MkdirAll(wtSub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtSub, ".git"), []byte("gitdir: "+modGitDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := lastingInstall(fakeWpIn(t, wtSub), lastingSettings); err == nil {
		t.Errorf("submodule inside linked worktree should be refused")
	}

	// Stray .git file (no gitdir: header) is NOT a linked worktree (allowed).
	strayDir := filepath.Join(base, "stray")
	if err := os.MkdirAll(strayDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(strayDir, ".git"), []byte("not a gitdir pointer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := lastingInstall(fakeWpIn(t, strayDir), lastingSettings); err != nil {
		t.Errorf("stray .git file falsely refused: %v", err)
	}
}

func TestRunsAnotherWp(t *testing.T) {
	other := fakeWp(t)
	self := fakeWp(t)
	spaced := fakeWpIn(t, filepath.Join(t.TempDir(), "dir with spaces"))

	writeJSONFile := func(t *testing.T, v any) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "settings.json")
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	hookDoc := func(cmd string) map[string]any {
		return map[string]any{"hooks": map[string]any{
			"Stop": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": cmd}}}},
		}}
	}

	// Env-prefixed hook command.
	if p := writeJSONFile(t, hookDoc("API_TOKEN=secret123 "+other+" hook antigravity-event")); !runsAnotherWp(p, self) {
		t.Errorf("env-prefixed wp hook command should be recognized as another wp")
	}
	// Usage-sync hook command only.
	if p := writeJSONFile(t, hookDoc(other+" usage sync --hook")); !runsAnotherWp(p, self) {
		t.Errorf("usage sync hook command should be recognized as another wp")
	}
	// Status-line command only.
	if p := writeJSONFile(t, map[string]any{"statusLine": map[string]any{"type": "command", "command": other + " statusline"}}); !runsAnotherWp(p, self) {
		t.Errorf("statusline command should be recognized as another wp")
	}
	// Path with spaces.
	if p := writeJSONFile(t, hookDoc(quoteArg(spaced)+" hook claude-event")); !runsAnotherWp(p, self) {
		t.Errorf("quoted path with spaces should be recognized as another wp")
	}
	// Non-hook wp subcommand does not count.
	if p := writeJSONFile(t, hookDoc(other+" ls")); runsAnotherWp(p, self) {
		t.Errorf("non-hook wp subcommand should not count as another wp")
	}
	// Symlink to self is the same binary (os.SameFile).
	selfLink := filepath.Join(t.TempDir(), "wp")
	if err := os.Symlink(self, selfLink); err != nil {
		t.Fatal(err)
	}
	if p := writeJSONFile(t, hookDoc(selfLink+" hook claude-event")); runsAnotherWp(p, self) {
		t.Errorf("symlink to self should not count as another wp")
	}
	// selfErr != nil (nonexistent self exe): another working wp counts, exact same string does not.
	missingSelf := filepath.Join(t.TempDir(), "gone-wp")
	if p := writeJSONFile(t, hookDoc(other+" hook claude-event")); !runsAnotherWp(p, missingSelf) {
		t.Errorf("working other wp should count when self does not exist on disk")
	}
	if p := writeJSONFile(t, hookDoc(missingSelf+" hook claude-event")); runsAnotherWp(p, missingSelf) {
		t.Errorf("identical missing path should not count as another wp")
	}
	// Bare "wp" resolves via PATH.
	t.Setenv("PATH", filepath.Dir(other))
	if p := writeJSONFile(t, hookDoc("wp hook claude-event")); !runsAnotherWp(p, self) {
		t.Errorf("bare wp on PATH pointing to another binary should count")
	}
	if p := writeJSONFile(t, hookDoc("wp hook claude-event")); runsAnotherWp(p, other) {
		t.Errorf("bare wp on PATH pointing to self should not count")
	}
	// Empty (0-byte) executable does not count as working.
	emptyWp := filepath.Join(t.TempDir(), "wp")
	if err := os.WriteFile(emptyWp, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	if p := writeJSONFile(t, hookDoc(emptyWp+" hook claude-event")); runsAnotherWp(p, self) {
		t.Errorf("0-byte wp should not count as working")
	}
	// Malformed JSON and missing file return false.
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if runsAnotherWp(bad, self) {
		t.Errorf("malformed JSON should return false")
	}
	if runsAnotherWp(filepath.Join(t.TempDir(), "missing.json"), self) {
		t.Errorf("missing file should return false")
	}
}

// If state.json on disk is updated to point at a different settings file after
// cli startup, refresh uses the reloaded path and leaves the stale file alone.
func TestRefreshUsesReloadedStateSettingsPath(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "")
	exe := fakeWp(t)
	swapHookExe(t, exe)

	pathA := filepath.Join(t.TempDir(), "claude-a.json")
	pathB := filepath.Join(t.TempDir(), "claude-b.json")
	staleHook := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/nonexistent/old/wp hook claude-report"}]}]}}`
	for _, p := range []string{pathA, pathB} {
		if err := os.WriteFile(p, []byte(staleHook), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	gPathA := filepath.Join(t.TempDir(), "gemini-a.json")
	gPathB := filepath.Join(t.TempDir(), "gemini-b.json")
	gemini := harness.ByName("gemini-cli")
	for _, p := range []string{gPathA, gPathB} {
		if _, err := gemini.Install(p, harness.InstallOpts{Exe: "/nonexistent/old/wp"}); err != nil {
			t.Fatal(err)
		}
	}
	gOrigA := readSettings(t, gPathA)

	// Seed state with pathA / gPathA, then load c so its in-memory state holds A.
	seed, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.updateState(func(s *State) {
		s.Hooks = &hooksInstalled{Schema: 1, Exe: "/nonexistent/old/wp", Settings: pathA}
		s.HarnessHooks = map[string]*hooksInstalled{
			"gemini-cli": {Schema: 0, Exe: "/nonexistent/old/wp", Settings: gPathA},
		}
	}); err != nil {
		t.Fatal(err)
	}
	c, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	// Concurrently update state.json on disk to point at pathB / gPathB.
	updater, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := updater.updateState(func(s *State) {
		s.Hooks.Settings = pathB
		s.HarnessHooks["gemini-cli"].Settings = gPathB
	}); err != nil {
		t.Fatal(err)
	}

	c.refreshHooks()
	c.refreshHarnessHooks(gemini)

	if got := readSettings(t, pathA); got != staleHook {
		t.Errorf("stale Claude pathA was rewritten:\n%s", got)
	}
	if got := readSettings(t, pathB); !strings.Contains(got, exe) {
		t.Errorf("reloaded Claude pathB was not refreshed:\n%s", got)
	}
	if got := readSettings(t, gPathA); got != gOrigA {
		t.Errorf("stale Gemini gPathA was rewritten:\n%s", got)
	}
	if got := readSettings(t, gPathB); !strings.Contains(got, exe) {
		t.Errorf("reloaded Gemini gPathB was not refreshed:\n%s", got)
	}
}
