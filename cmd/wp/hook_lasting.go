package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// Hooks outlive the wp that installs them. A build someone made to try
// something (a bug reproduction, a branch check) must not end up in the
// user's settings: once it is deleted no hook can start, so none can put
// the right path back.

// inTempDir reports whether path, with symlinks resolved, is in a temporary
// directory.
func inTempDir(path string) bool {
	resolve := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	// The settings file may not be there yet; its closest folder is.
	for {
		if _, err := os.Stat(path); err == nil || filepath.Dir(path) == path {
			break
		}
		path = filepath.Dir(path)
	}
	path = resolve(path)
	for _, dir := range guardTempDirs() {
		if inside(path, resolve(dir)) {
			return true
		}
	}
	return false
}

// lastingInstall refuses to put a wp from a temporary directory into hooks
// kept outside one.
func lastingInstall(exe, settingsPath string) error {
	if filepath.IsAbs(exe) && inTempDir(exe) && !inTempDir(settingsPath) {
		return fmt.Errorf("won't install hooks that run %s: it is in a temporary directory and %s is not. Run the installed wp instead", exe, settingsPath)
	}
	return nil
}

// runsAnotherWp reports whether the hooks at path run a wp other than exe
// that is still there. An automatic refresh leaves such hooks alone: only
// `wp hook` or `wp setup` moves them off a binary that works.
func runsAnotherWp(path, exe string) bool {
	raw, err := os.ReadFile(path) // #nosec G304 -- the user's own hook settings
	var settings any
	if err != nil || json.Unmarshal(raw, &settings) != nil {
		return false
	}
	self, selfErr := os.Stat(exe)
	var walk func(v any) bool
	walk = func(v any) bool {
		switch v := v.(type) {
		case map[string]any:
			if cmd, ok := v["command"].(string); ok {
				w := shellFields(cmd, 3)
				if len(w) > 1 && w[1] == "hook" && programName(w[0]) == "wp" && filepath.IsAbs(w[0]) && w[0] != exe {
					if there, err := os.Stat(w[0]); err == nil && (selfErr != nil || !os.SameFile(there, self)) {
						return true
					}
				}
			}
			for _, child := range v {
				if walk(child) {
					return true
				}
			}
		case []any:
			for _, child := range v {
				if walk(child) {
					return true
				}
			}
		}
		return false
	}
	return walk(settings)
}

// installHarnessHooks is adapter.Install for an install that is meant to
// last.
func installHarnessHooks(adapter harness.Adapter, path string, o harness.InstallOpts) (harness.InstallResult, error) {
	if !o.Uninstall {
		if err := lastingInstall(o.Exe, path); err != nil {
			return harness.InstallResult{Path: path}, err
		}
	}
	return adapter.Install(path, o)
}
