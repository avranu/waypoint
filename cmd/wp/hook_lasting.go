package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// Hooks outlive the wp that installs them. A build someone made to try
// something (a bug reproduction, a branch check) must not end up in the
// user's settings: once it is deleted no hook can start, so none can put
// the right path back.

// disposable says why the file at path won't last, or "": it is in a
// scratch or cache directory, or in a linked git worktree.
func disposable(path string) string {
	// The file may not be there yet; its closest folder is.
	for {
		if _, err := os.Stat(path); err == nil || filepath.Dir(path) == path {
			break
		}
		path = filepath.Dir(path)
	}
	path = realPath(path)
	if scratchDir(path) != "" {
		return "a temporary directory"
	}
	if cache, err := os.UserCacheDir(); err == nil && inside(path, realPath(cache)) {
		return "a cache directory"
	}
	// A linked worktree's .git is a file; a checkout's own is a directory.
	for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if fi, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			if fi.Mode().IsRegular() {
				return "a linked git worktree"
			}
			break
		}
	}
	return ""
}

// lastingInstall refuses to put a wp that won't last into hooks that will.
func lastingInstall(exe, settingsPath string) error {
	if !filepath.IsAbs(exe) {
		return nil
	}
	why := disposable(exe)
	if why == "" && throwawayBuild(exe) {
		why = "a go run or go test build"
	}
	if why == "" || disposable(settingsPath) != "" {
		return nil
	}
	return fmt.Errorf("won't install hooks that run %s: it is in %s and %s is not. Run the installed wp instead", exe, why, settingsPath)
}

// works reports whether there is a program to run at path.
func works(fi os.FileInfo) bool {
	return fi.Mode().IsRegular() && fi.Size() > 0 && (runtime.GOOS == "windows" || fi.Mode()&0o111 != 0)
}

// runsAnotherWp reports whether the hooks at path run a wp other than exe
// that can still be run. An automatic refresh leaves such hooks alone: only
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
				if len(w) > 1 && w[1] == "hook" && programName(w[0]) == "wp" && w[0] != exe {
					// A bare "wp" is whichever one PATH finds.
					if found, err := exec.LookPath(w[0]); err == nil {
						if there, err := os.Stat(found); err == nil && works(there) && (selfErr != nil || !os.SameFile(there, self)) {
							return true
						}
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
	if !o.Uninstall && !o.DryRun {
		if err := lastingInstall(o.Exe, path); err != nil {
			return harness.InstallResult{Path: path}, err
		}
	}
	return adapter.Install(path, o)
}
