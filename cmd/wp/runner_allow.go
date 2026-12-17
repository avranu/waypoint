package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core"
)

func shellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	if strings.ContainsAny(s, " \t\n'\"\\$`!&|;()<>*?[]{}~#") {
		return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
	return s
}

func defaultRunnerCacheDir() string {
	if d := os.Getenv("WAYPOINT_RUNNER_CACHE"); d != "" {
		return d
	}
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.TempDir()
	}
	return filepath.Join(base, "waypoint", "runner")
}

// isRunnerWorkPath reports whether resolved dir is inside the runner's
// ephemeral work directory (<cache>/work) or looks like .../runner/work/job*.
func isRunnerWorkPath(dir, cacheDir string) bool {
	if cacheDir == "" {
		cacheDir = defaultRunnerCacheDir()
	}
	workRoot := filepath.Join(cacheDir, "work")
	if real, err := filepath.EvalSymlinks(workRoot); err == nil {
		workRoot = real
	} else if abs, err := filepath.Abs(workRoot); err == nil {
		workRoot = abs
	}
	if inside(dir, workRoot) {
		return true
	}
	parts := strings.Split(filepath.ToSlash(dir), "/")
	for i := 0; i+2 < len(parts); i++ {
		if strings.EqualFold(parts[i], "runner") && strings.EqualFold(parts[i+1], "work") && strings.HasPrefix(parts[i+2], "job") {
			rest := strings.TrimPrefix(parts[i+2], "job")
			id, tail, ok := strings.Cut(rest, "-")
			if ok && id != "" && strings.Trim(id, "0123456789") == "" {
				tail = strings.TrimPrefix(tail, "obj-")
				if tail != "" && strings.Trim(tail, "0123456789") == "" {
					return true
				}
			}
		}
	}
	return false
}

// cmdRunnerAllow adds one or more directories to this machine's runner allow
// list without dropping existing roots or restarting running jobs (WP-904).
func cmdRunnerAllow(c *cli, args []string) error {
	pos, err := c.parse(c.flags(), args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return c.usage("expected one or more directories: wp runner allow DIR [DIR...]")
	}
	if inAgentShell(c) {
		return errors.New("wp runner allow can only be run by a person, not from an agent shell")
	}
	resolved, err := parseAllowed(pos)
	if err != nil {
		return err
	}
	cache := defaultRunnerCacheDir()
	for _, d := range resolved {
		if isRunnerWorkPath(d, cache) {
			return fmt.Errorf("%s is inside the runner's temporary work directory, which is removed when jobs end and must not be added to --allow", d)
		}
	}
	all, updatedUnit, err := applyRunnerAllowState(c, resolved, nil)
	if err != nil {
		return err
	}
	signaled := signalRunnerReload()
	c.println("Allowed directories (" + fmt.Sprint(len(all)) + "):")
	for _, d := range all {
		c.println("  " + d)
	}
	switch {
	case signaled:
		c.println("Signaled the running runner to reload without restarting.")
	case updatedUnit:
		c.println("Updated the runner service configuration (start or restart with: wp runner restart).")
	default:
		c.println("Saved to Waypoint runner settings. If the runner is running in a terminal, send SIGHUP or restart it.")
	}
	return nil
}

// cmdRunnerDisallow removes one or more directories from this machine's runner
// allow list without restarting running jobs (WP-904).
func cmdRunnerDisallow(c *cli, args []string) error {
	pos, err := c.parse(c.flags(), args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return c.usage("expected one or more directories: wp runner disallow DIR [DIR...]")
	}
	if inAgentShell(c) {
		return errors.New("wp runner disallow can only be run by a person, not from an agent shell")
	}
	var remove []string
	for _, d := range pos {
		remove = append(remove, normalizeDirForMatch(d))
	}
	all, updatedUnit, err := applyRunnerAllowState(c, nil, remove)
	if err != nil {
		return err
	}
	signaled := signalRunnerReload()
	if len(all) == 0 {
		c.println("Allowed directories: none (only checkout jobs will run).")
	} else {
		c.println("Allowed directories (" + fmt.Sprint(len(all)) + "):")
		for _, d := range all {
			c.println("  " + d)
		}
	}
	switch {
	case signaled:
		c.println("Signaled the running runner to reload without restarting.")
	case updatedUnit:
		c.println("Updated the runner service configuration (start or restart with: wp runner restart).")
	default:
		c.println("Saved to Waypoint runner settings. If the runner is running in a terminal, send SIGHUP or restart it.")
	}
	return nil
}

func normalizeDirForMatch(d string) string {
	if d == "~" || strings.HasPrefix(d, "~/") || strings.HasPrefix(d, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			d = filepath.Join(home, d[1:])
		}
	}
	if abs, err := filepath.Abs(d); err == nil {
		d = abs
	}
	if real, err := filepath.EvalSymlinks(d); err == nil {
		return real
	}
	return filepath.Clean(d)
}

func mergeAllowedDirs(existing, add, remove []string) []string {
	rm := map[string]bool{}
	for _, d := range remove {
		rm[normalizeDirForMatch(d)] = true
	}
	seen := map[string]bool{}
	var out []string
	for _, d := range existing {
		norm := normalizeDirForMatch(d)
		if rm[norm] || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	for _, d := range add {
		norm := normalizeDirForMatch(d)
		if rm[norm] || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	return out
}

// applyRunnerAllowState persists updated allowed directories to state.json and
// rewrites the installed systemd unit / launchd plist on disk (without
// restarting the running service) so changes survive restarts and auto-updates.
func applyRunnerAllowState(c *cli, add, remove []string) (all []string, updatedUnit bool, err error) {
	svc := installedService()
	var saved *runnerInstalled
	if err := c.updateState(func(s *State) {
		cur := s.Runner
		if cur == nil && svc != nil {
			cp := *svc
			cur = &cp
		}
		if cur == nil {
			cur = &runnerInstalled{MaxJobs: 1}
		} else {
			cp := *cur
			cur = &cp
		}
		base := cur.Allow
		if len(base) == 0 && svc != nil && len(svc.Allow) > 0 && len(remove) == 0 {
			base = svc.Allow
		}
		cur.Allow = mergeAllowedDirs(base, add, remove)
		s.Runner = cur
		cp := *cur
		saved = &cp
	}); err != nil {
		return nil, false, err
	}
	if saved != nil {
		all = slices.Clone(saved.Allow)
		updatedUnit = rewriteInstalledServiceAllow(c, saved)
	}
	return all, updatedUnit, nil
}

// rewriteInstalledServiceAllow rewrites an already-installed unit/plist file
// with saved.Allow and runs daemon-reload on Linux without restarting the
// running runner process.
func rewriteInstalledServiceAllow(c *cli, saved *runnerInstalled) bool {
	if saved == nil {
		return false
	}
	o := runnerOpts{
		Name:              saved.Name,
		Labels:            saved.Labels,
		Allow:             saved.Allow,
		Env:               saved.Env,
		TrustPreTaskRepos: saved.TrustPreTaskRepos,
		MaxJobs:           max(saved.MaxJobs, 1),
		MaxAgents:         saved.MaxAgents,
		NoUsageSync:       saved.NoUsageSync,
		NoPrep:            saved.NoPrep,
		NoAutoUpdate:      saved.NoAutoUpdate,
	}
	switch runtime.GOOS {
	case "linux":
		path, err := unitPath()
		if err != nil {
			return false
		}
		raw, err := os.ReadFile(path) // #nosec G304 -- our own unit file
		if err != nil {
			return false
		}
		exe := ""
		for _, line := range strings.Split(string(raw), "\n") {
			if rest, ok := strings.CutPrefix(line, "ExecStart="); ok {
				if words := systemdWords(rest); len(words) > 0 {
					exe = words[0]
				}
				break
			}
		}
		if exe == "" {
			exe, err = serviceExe()
			if err != nil {
				return false
			}
		}
		env := map[string]string{"PATH": os.Getenv("PATH"), "WAYPOINT_CONFIG_DIR": os.Getenv("WAYPOINT_CONFIG_DIR")}
		for _, line := range strings.Split(string(raw), "\n") {
			if rest, ok := strings.CutPrefix(line, "Environment="); ok {
				if words := systemdWords(rest); len(words) > 0 {
					if k, v, ok := strings.Cut(words[0], "="); ok && v != "" {
						env[k] = v
					}
				}
			}
		}
		unit := systemdUnit(exe, runnerArgs(o), env, c.server())
		if string(raw) == unit {
			return true
		}
		if err := os.WriteFile(path, []byte(unit), 0o644); err != nil { // #nosec G306 -- unit file holds no secret
			return false
		}
		if _, err := lookPath("systemctl"); err == nil {
			ensureUserBus()
			_, _ = sysRun("systemctl", "--user", "daemon-reload")
		}
		return true
	case "darwin":
		path, err := plistPath()
		if err != nil {
			return false
		}
		if _, err := os.Stat(path); err != nil {
			return false
		}
		exe, err := serviceExe()
		if err != nil {
			return false
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return false
		}
		env := map[string]string{"PATH": os.Getenv("PATH"), "WAYPOINT_CONFIG_DIR": os.Getenv("WAYPOINT_CONFIG_DIR")}
		logPath := filepath.Join(home, "Library", "Logs", "waypoint-runner.log")
		plist := launchdPlist(exe, runnerArgs(o), env, logPath)
		return os.WriteFile(path, []byte(plist), 0o644) == nil // #nosec G306 -- plist holds no secret
	}
	return false
}

// signalRunnerReload sends SIGHUP to the active systemd user unit on Linux so
// the running runner picks up updated allowed directories without restarting.
func signalRunnerReload() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if _, err := lookPath("systemctl"); err != nil {
		return false
	}
	path, err := unitPath()
	if err != nil {
		return false
	}
	if _, err := os.Stat(path); err != nil {
		return false
	}
	ensureUserBus()
	if out, _ := sysRun("systemctl", "--user", "is-active", unitName); out != "active" {
		return false
	}
	_, err = sysRun("systemctl", "--user", "kill", "-s", "HUP", unitName)
	return err == nil
}

func (p *runnerProc) allowedDirs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.allowed)
}

func (p *runnerProc) setAllowedDirs(dirs []string) {
	p.mu.Lock()
	p.allowed = slices.Clone(dirs)
	p.mu.Unlock()
}

// reloadAllowedFromState refreshes p.allowed from state.json (e.g. on SIGHUP
// after wp runner allow/disallow) and re-registers with Waypoint.
func (p *runnerProc) reloadAllowedFromState(ctx context.Context) {
	if p.c == nil {
		return
	}
	var raw []string
	if err := p.c.updateState(func(s *State) {
		if s.Runner != nil {
			raw = slices.Clone(s.Runner.Allow)
		}
	}); err != nil {
		p.logf("Reload allowed dirs: couldn't read state (%v)", err)
		return
	}
	resolved, err := parseAllowed(raw)
	if err != nil {
		p.logf("Reload allowed dirs: %v", err)
		return
	}
	p.setAllowedDirs(resolved)
	p.logf("Reloaded allowed directories (%d): %s", len(resolved), orDash(strings.Join(resolved, ", ")))
	if err := p.register(ctx); err != nil {
		p.logf("Re-register after allow reload failed: %v", err)
	}
}

// runAllowOps applies owner-initiated live allow-dir operations delivered on
// poll. Host-side invariants are enforced locally: a runner started with zero
// --allow directories refuses remote additions, temporary job worktrees are
// refused, and each path must exist and pass parseAllowed.
func (p *runnerProc) runAllowOps(ctx context.Context, ops []core.RunnerAllowOp) {
	var results []core.RunnerAllowResult
	changed := false
	for _, op := range ops {
		res := core.RunnerAllowResult{ID: op.ID}
		cur := p.allowedDirs()
		if len(cur) == 0 {
			res.Error = "this runner has no local --allow directories; add the first one on this machine with wp runner allow"
			results = append(results, res)
			continue
		}
		resolved, err := parseAllowed([]string{op.Dir})
		if err != nil {
			res.Error = err.Error()
			results = append(results, res)
			continue
		}
		if isRunnerWorkPath(resolved[0], p.cacheDir()) {
			res.Error = "refusing to allow a temporary runner job worktree"
			results = append(results, res)
			continue
		}
		merged := mergeAllowedDirs(cur, resolved, nil)
		if p.c != nil && p.c.dir != "" {
			if _, _, err := applyRunnerAllowState(p.c, merged, nil); err != nil {
				p.logf("Persist allowed dir %s: %v", resolved[0], err)
			}
		}
		p.setAllowedDirs(merged)
		changed = true
		p.logf("Allowed %s (now %d allowed %s)", resolved[0], len(merged), pluralWord(len(merged), "directory", "directories"))
		results = append(results, res)
	}
	if changed {
		if err := p.register(ctx); err != nil {
			p.logf("Re-register after live allow failed: %v", err)
		}
	}
	p.mu.Lock()
	p.allowDone = append(p.allowDone, results...)
	p.mu.Unlock()
	select {
	case p.freed <- struct{}{}:
	default:
	}
}

func (p *runnerProc) takeAllowDone() ([]core.RunnerAllowResult, func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.allowDone) == 0 {
		return nil, func() {}
	}
	out := p.allowDone
	p.allowDone = nil
	return out, func() {
		p.mu.Lock()
		p.allowDone = append(out, p.allowDone...)
		p.mu.Unlock()
	}
}
