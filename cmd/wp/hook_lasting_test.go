package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		_ = c.updateState(func(s *State) { s.Hooks = nil })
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
