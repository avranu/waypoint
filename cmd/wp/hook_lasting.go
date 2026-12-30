package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// Hooks outlive the wp that installs them. A build someone made to try
// something (a bug reproduction, a branch check) must not end up in the
// user's settings: once it is deleted no hook can start, so none can put
// the right path back.

// disposableBuild says why the wp binary at exe won't last, or "": it is a
// go run / go test binary, or lives in a scratch directory, cache directory,
// linked git worktree, or known temporary/runner build path.
func disposableBuild(exe string) string {
	cand := strings.TrimSpace(exe)
	if cand == "" {
		return "a temporary/worktree binary"
	}
	if strings.ContainsAny(cand, `/\`) && !filepath.IsAbs(cand) {
		if abs, err := filepath.Abs(cand); err == nil {
			cand = abs
		}
	}
	p := realPath(cand)
	if resolved, err := hookEvalSymlinks(cand); err == nil && resolved != cand {
		p = realPath(resolved)
	}
	if throwawayBuild(exe) || throwawayBuild(cand) || throwawayBuild(p) {
		return "a go run or go test build"
	}
	if scratchDir(p) != "" {
		return "in a temporary directory"
	}
	if cache, err := os.UserCacheDir(); err == nil && cache != "" && inside(p, realPath(cache)) {
		return "in a cache directory"
	}
	if inLinkedWorktree(p) {
		return "in a linked git worktree"
	}
	if ephemeralBuildPattern(cand) || ephemeralBuildPattern(p) {
		return "a temporary/worktree binary"
	}
	return ""
}

// ephemeralBuildPattern recognizes known temporary, worktree, and runner build
// locations even when the path does not exist on disk (WP-2795).
func ephemeralBuildPattern(p string) bool {
	s := strings.ToLower(filepath.ToSlash(filepath.Clean(p)))
	for _, seg := range []string{
		"/go-build",
		"/antigravity-tmp/",
		"/.t3/worktrees/",
		"/.claude/worktrees/",
		"/.worktrees/",
		"/waypoint/runner/work/",
		"/waypoint/runner-work/",
	} {
		if strings.Contains(s, seg) {
			return true
		}
	}
	for _, pref := range []string{
		"/var/folders/",
		"/private/var/folders/",
	} {
		if strings.HasPrefix(s, pref) {
			return true
		}
	}
	if rc := strings.TrimSpace(os.Getenv("WAYPOINT_RUNNER_CACHE")); rc != "" {
		work := strings.ToLower(strings.TrimRight(filepath.ToSlash(filepath.Clean(filepath.Join(rc, "work"))), "/"))
		if work != "" && (s == work || strings.HasPrefix(s, work+"/")) {
			return true
		}
	}
	return false
}

// ephemeralSettings reports whether settingsPath itself lives in a scratch /
// temporary directory (such as a test fixture under t.TempDir()). Cache
// directories and linked worktrees are not ephemeral settings locations.
func ephemeralSettings(settingsPath string) bool {
	return scratchDir(realPath(settingsPath)) != ""
}

// inLinkedWorktree reports whether p lies inside a linked git worktree.
// Main checkouts (.git directory), git submodules (gitdir without commondir),
// and stray .git files without a gitdir: header return false unless enclosed
// by a linked worktree above them.
func inLinkedWorktree(p string) bool {
	for dir := filepath.Dir(p); ; dir = filepath.Dir(dir) {
		g := filepath.Join(dir, ".git")
		if fi, err := os.Lstat(g); err == nil {
			if fi.IsDir() {
				return false
			}
			if fi.Mode().IsRegular() && isLinkedWorktreeGitFile(dir, g) {
				return true
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
	}
}

func isLinkedWorktreeGitFile(dir, gitFile string) bool {
	b, err := os.ReadFile(gitFile) // #nosec G304 -- .git file found walking up from the wp binary path
	if err != nil {
		return false
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	target, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return false
	}
	gitdir := strings.TrimSpace(target)
	if gitdir == "" {
		return false
	}
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(dir, gitdir)
	}
	gitdir = filepath.Clean(gitdir)
	if cfi, err := os.Stat(filepath.Join(gitdir, "commondir")); err == nil && cfi.Mode().IsRegular() { // #nosec G703 -- inside the gitdir pointer from the wp binary's own .git file
		return true
	}
	// If gitdir exists without commondir, it is a submodule or standalone
	// --separate-git-dir checkout, not a linked worktree.
	if _, err := os.Stat(gitdir); err == nil { // #nosec G703 -- gitdir pointer from the wp binary's own .git file
		return false
	}
	// Dangling gitdir (e.g. a moved/pruned main repo): recognize git's
	// standard <common>/worktrees/<name> layout.
	return filepath.Base(filepath.Dir(gitdir)) == "worktrees"
}

// lastingInstall refuses to put a wp that won't last into hooks that will.
func lastingInstall(exe, settingsPath string) error {
	if !filepath.IsAbs(exe) && !strings.ContainsAny(exe, `/\`) {
		return nil
	}
	why := disposableBuild(exe)
	if why == "" || ephemeralSettings(settingsPath) {
		return nil
	}
	return fmt.Errorf("won't install hooks that run %s: it is %s, while %s is meant to last. Run the installed wp instead (or pass --force)", exe, why, settingsPath)
}

// works reports whether there is a program to run at path.
func works(fi os.FileInfo) bool {
	return fi.Mode().IsRegular() && fi.Size() > 0 && (runtime.GOOS == "windows" || fi.Mode()&0o111 != 0)
}

// wpCommandExe returns the wp executable a Waypoint hook, usage-sync, or
// status-line command invokes, or "" for any other command. Leading VAR=value
// environment assignments are skipped.
func wpCommandExe(cmd string) string {
	rest := dropEnvAssignments(cmd)
	if rest == "" {
		return ""
	}
	w := shellFields(rest, 3)
	if len(w) < 2 || programName(w[0]) != "wp" {
		return ""
	}
	switch w[1] {
	case "hook", "statusline":
		return w[0]
	case "usage":
		if len(w) >= 3 && w[2] == "sync" {
			return w[0]
		}
	}
	return ""
}

// runsAnotherWp reports whether the hooks or status line at path run a wp
// other than exe that can still be run. An automatic refresh leaves such
// settings alone: only `wp hook` or `wp setup` moves them off a binary that
// works.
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
				if other := wpCommandExe(cmd); other != "" && other != exe {
					// A bare "wp" is whichever one PATH finds.
					if found, err := exec.LookPath(other); err == nil {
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

// claimHookRefresh decides whether an automatic hook refresh should run for
// the tracked install and, if so, claims today's refresh slot under the state
// lock and returns the resolved settings path. It returns ("", false) when
// exe is a throwaway or disposable build for those settings, when the settings
// already run another working wp, or when a refresh is not due.
func (c *cli) claimHookRefresh(
	exe string,
	wantSchema int,
	defaultPath func() string,
	get func(*State) *hooksInstalled,
	ensure func(*State) *hooksInstalled,
) (string, bool) {
	if exe == "wp" || throwawayBuild(exe) || os.Getenv("WAYPOINT_NO_HOOK_REFRESH") != "" {
		return "", false
	}
	due := func(h *hooksInstalled) bool {
		stale := h == nil || (h.Exe != "" && ephemeralHookExe(h.Exe)) || h.Schema < wantSchema || (h.Schema == wantSchema && h.Exe != exe)
		return stale && (h == nil || time.Since(h.Tried) >= hookRefreshEvery)
	}
	resolvePath := func(h *hooksInstalled) string {
		saved := ""
		if h != nil {
			saved = h.Settings
		}
		return preferCanonicalConfigPath(saved, defaultPath())
	}
	// Fast path on fresh state: skip locking or writing state.json when no
	// refresh is due or our guards refuse the target settings.
	cur := c.freshState()
	if !due(get(&cur)) {
		return "", false
	}
	path := resolvePath(get(&cur))
	if path == "" || lastingInstall(exe, path) != nil || runsAnotherWp(path, exe) {
		return "", false
	}
	claimed := false
	_ = c.updateState(func(s *State) {
		if !due(get(s)) {
			return
		}
		freshPath := resolvePath(get(s))
		if freshPath == "" {
			return
		}
		if freshPath != path {
			if lastingInstall(exe, freshPath) != nil || runsAnotherWp(freshPath, exe) {
				return
			}
			path = freshPath
		}
		ensure(s).Tried = time.Now()
		claimed = true
	})
	if !claimed {
		return "", false
	}
	return path, true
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
