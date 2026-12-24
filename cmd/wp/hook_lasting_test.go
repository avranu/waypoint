package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/harness"
)

func fakeWp(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "wp")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return exe
}

// Hooks that run a wp which is still there stay on it when another wp's
// hook runs, even with no record of the install (a separate config
// directory beside the user's real settings). Once it is gone they move.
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

// A wp in a temporary directory doesn't go into settings kept outside one.
func TestHookInstallRefusesATemporaryWp(t *testing.T) {
	e := newEnv(t)
	exe := fakeWp(t)
	swapHookExe(t, exe)
	old := guardTempDirs
	guardTempDirs = func() []string { return []string{filepath.Dir(exe)} }
	t.Cleanup(func() { guardTempDirs = old })
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, harness := range []string{"claude", "gemini"} {
		out, code := e.run("hook", harness)
		if code == 0 || !strings.Contains(out, "temporary directory") {
			t.Errorf("wp hook %s: exit %d\n%s", harness, code, out)
		}
	}
	for _, f := range []string{".claude/settings.json", ".gemini/settings.json"} {
		if _, err := os.Stat(filepath.Join(home, f)); !os.IsNotExist(err) {
			t.Errorf("%s was written (%v)", f, err)
		}
	}
}

// The same for the other harnesses.
func TestHarnessRefreshKeepsAWorkingWp(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "")
	installed, other := fakeWp(t), fakeWp(t)
	path := filepath.Join(t.TempDir(), "settings.json")
	t.Setenv("WP_GEMINI_SETTINGS", path)
	gemini := harness.ByName("gemini")
	if _, err := gemini.Install(path, harness.InstallOpts{Exe: installed}); err != nil {
		t.Fatal(err)
	}
	swapHookExe(t, other)
	c, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	c.refreshHarnessHooks(gemini)
	if got := readSettings(t, path); !strings.Contains(got, installed) || strings.Contains(got, other) {
		t.Fatalf("moved off a working wp:\n%s", got)
	}
	// A file that can't be run is no wp to stay on.
	if err := os.Chmod(installed, 0o600); err != nil {
		t.Fatal(err)
	}
	c.refreshHarnessHooks(gemini)
	if got := readSettings(t, path); !strings.Contains(got, other) {
		t.Fatalf("stayed on a wp that can't be run:\n%s", got)
	}
}

// A build in a linked worktree or Claude's scratch directory goes away too,
// and neither an explicit install, a refresh nor setup puts it in the
// settings.
func TestHookInstallRefusesADisposableWp(t *testing.T) {
	for name, place := range map[string]func(t *testing.T, dir string){
		"linked worktree": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /x\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"claude scratch": func(t *testing.T, dir string) { t.Setenv("CLAUDE_CODE_TMPDIR", dir) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.login()
			t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "")
			exe := fakeWp(t)
			place(t, filepath.Dir(exe))
			swapHookExe(t, exe)
			old := guardTempDirs
			guardTempDirs = func() []string { return nil }
			t.Cleanup(func() { guardTempDirs = old })
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			gone := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/nonexistent/wp hook claude-report"}]}]}}`
			path := filepath.Join(t.TempDir(), "settings.json")
			if err := os.WriteFile(path, []byte(gone), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("WP_CLAUDE_SETTINGS", path)
			oldInstalled, oldHarness := claudeInstalled, harnessInstalledFn
			claudeInstalled = func() bool { return true }
			harnessInstalledFn = func(harness.Adapter) bool { return false }
			t.Cleanup(func() { claudeInstalled, harnessInstalledFn = oldInstalled, oldHarness })

			if out, code := e.run("hook", "claude"); code == 0 || !strings.Contains(out, "won't install hooks") {
				t.Errorf("wp hook claude: exit %d\n%s", code, out)
			}
			c, err := newCLI(io.Discard, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			c.refreshHooks()
			if out := e.wp("setup", "--yes", "--no-runner"); !strings.Contains(out, "won't install hooks") || !strings.Contains(out, "Done.") {
				t.Errorf("setup:\n%s", out)
			}
			if got := readSettings(t, path); got != gone {
				t.Errorf("the settings were rewritten:\n%s", got)
			}
		})
	}
}
