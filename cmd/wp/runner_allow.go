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
	"time"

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

// maxRunnerAllowDirs is the most directories the server takes in a registration.
const maxRunnerAllowDirs = 50

// errNoInstalledRunner is what wp runner allow and disallow say when this
// machine has no installed runner: a runner started in a terminal keeps the
// --allow flags it was given, which only a restart can change.
var errNoInstalledRunner = errors.New("this machine has no installed runner (wp runner install) whose settings could change; for a runner started in a terminal, stop it and start it again with the --allow flags you want")

// cmdRunnerAllow adds one or more directories to the installed runner's allow
// list without dropping existing roots or restarting running jobs (WP-904).
// A running runner notices the saved change by itself.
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
	saved, err := applyRunnerAllowState(c, resolved, nil)
	if err != nil {
		return err
	}
	if !saved.installed {
		return errNoInstalledRunner
	}
	c.println("Allowed directories (" + fmt.Sprint(len(saved.all)) + "):")
	for _, d := range saved.all {
		c.println("  " + d)
	}
	saved.report(c)
	return nil
}

// cmdRunnerDisallow removes one or more directories from the installed
// runner's allow list without restarting running jobs (WP-904).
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
	saved, err := applyRunnerAllowState(c, nil, remove)
	if err != nil {
		return err
	}
	if !saved.installed {
		return errNoInstalledRunner
	}
	if len(saved.all) == 0 {
		c.println("Allowed directories: none (only checkout jobs will run).")
	} else {
		c.println("Allowed directories (" + fmt.Sprint(len(saved.all)) + "):")
		for _, d := range saved.all {
			c.println("  " + d)
		}
	}
	saved.report(c)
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

// allowSaved is what applyRunnerAllowState did.
type allowSaved struct {
	all       []string
	installed bool  // a runner's settings (state or unit) exist to change
	unit      bool  // the service file now says the same
	unitErr   error // writing the service file failed
}

// report tells the person what the change reached.
func (a allowSaved) report(c *cli) {
	if a.unitErr != nil {
		c.println("Warning: couldn't update the runner service configuration (" + a.unitErr.Error() + "); the saved settings are right, but a service start may use its old directories until you run: wp runner install")
	} else if a.unit {
		c.println("Updated the runner service configuration.")
	}
	c.println("Saved. A running runner (this wp release or newer) picks it up within a few seconds without restarting; an older one needs: wp runner restart")
}

// applyRunnerAllowState persists updated allowed directories to state.json and
// rewrites the installed systemd unit / launchd plist on disk (without
// restarting the running service) so changes survive restarts. Nothing is
// written when no runner is installed (installed is false).
func applyRunnerAllowState(c *cli, add, remove []string) (allowSaved, error) {
	svc := installedService()
	var saved *runnerInstalled
	if err := c.updateState(func(s *State) {
		cur := s.Runner
		if cur == nil && svc != nil {
			cur = svc
		}
		if cur == nil {
			return
		}
		cp := *cur
		cp.Allow = mergeAllowedDirs(cur.Allow, add, remove)
		s.Runner = &cp
		saved = &cp
	}); err != nil {
		return allowSaved{}, err
	}
	if saved == nil {
		return allowSaved{}, nil
	}
	res := allowSaved{installed: true, all: slices.Clone(saved.Allow)}
	res.unit, res.unitErr = rewriteInstalledServiceAllow(c, saved)
	return res, nil
}

// rewriteInstalledServiceAllow rewrites the ExecStart (systemd) or the whole
// plist (launchd) of an already-installed service with saved.Allow, and runs
// daemon-reload on Linux, without restarting the running runner. Other lines
// of a systemd unit, such as Environment= added by hand, stay as they are.
// No installed service file is (false, nil).
func rewriteInstalledServiceAllow(c *cli, saved *runnerInstalled) (bool, error) {
	if saved == nil {
		return false, nil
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
			return false, nil
		}
		raw, err := os.ReadFile(path) // #nosec G304 -- our own unit file
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, err
		}
		lines := strings.Split(string(raw), "\n")
		at := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "ExecStart=") })
		if at < 0 {
			return false, errors.New("no ExecStart= line in " + path)
		}
		exe := ""
		if words := systemdWords(strings.TrimPrefix(lines[at], "ExecStart=")); len(words) > 0 {
			exe = words[0]
		}
		if exe == "" {
			if exe, err = serviceExe(); err != nil {
				return false, err
			}
		}
		fresh := strings.Split(systemdUnit(exe, runnerArgs(o), nil, c.server()), "\n")
		freshAt := slices.IndexFunc(fresh, func(l string) bool { return strings.HasPrefix(l, "ExecStart=") })
		if lines[at] == fresh[freshAt] {
			return true, nil
		}
		lines[at] = fresh[freshAt]
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o644); err != nil { // #nosec G306 -- unit file holds no secret
			return false, err
		}
		if _, err := lookPath("systemctl"); err == nil {
			ensureUserBus()
			_, _ = sysRun("systemctl", "--user", "daemon-reload")
		}
		return true, nil
	case "darwin":
		path, err := plistPath()
		if err != nil {
			return false, nil
		}
		if _, err := os.Stat(path); err != nil {
			return false, nil
		}
		exe, err := serviceExe()
		if err != nil {
			return false, err
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return false, err
		}
		env := map[string]string{"PATH": os.Getenv("PATH"), "WAYPOINT_CONFIG_DIR": os.Getenv("WAYPOINT_CONFIG_DIR")}
		logPath := filepath.Join(home, "Library", "Logs", "waypoint-runner.log")
		plist := launchdPlist(exe, runnerArgs(o), env, logPath)
		if err := os.WriteFile(path, []byte(plist), 0o644); err != nil { // #nosec G306 -- plist holds no secret
			return false, err
		}
		return true, nil
	}
	return false, nil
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

// allowWatchEvery is how often a running runner looks for allow/disallow
// changes saved on this machine. It looks at the file; no signal is sent, as
// a runner from before this one would die of it.
var allowWatchEvery = 5 * time.Second

// savedAllow is the allow list in the saved runner settings; ok is false when
// there are none to read.
func (p *runnerProc) savedAllow() (dirs []string, ok bool, err error) {
	if p.c == nil || p.c.dir == "" {
		return nil, false, nil
	}
	err = p.c.readStateErr(func(s *State) {
		if s.Runner != nil {
			dirs, ok = slices.Clone(s.Runner.Allow), true
		}
	})
	return dirs, ok, err
}

// watchAllowState applies, until ctx ends, what wp runner allow and disallow
// save. It notes the saved list at start, so a runner whose flags differ from
// the saved settings keeps its flags until a change is saved.
func (p *runnerProc) watchAllowState(ctx context.Context) {
	p.allowMu.Lock()
	if dirs, ok, _ := p.savedAllow(); ok {
		p.allowSeen = dirs
	}
	p.allowMu.Unlock()
	t := time.NewTicker(allowWatchEvery)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			p.reloadAllowedFromState(ctx)
		case <-ctx.Done():
			return
		}
	}
}

// reloadAllowedFromState applies what changed in the saved allow list since
// it was last looked at: directories added are added, directories removed are
// removed, and every other directory the runner has stays (a runner started in
// a terminal keeps its --allow flags). A changed list is announced to
// Waypoint.
func (p *runnerProc) reloadAllowedFromState(ctx context.Context) {
	p.allowMu.Lock()
	defer p.allowMu.Unlock()
	now, ok, err := p.savedAllow()
	if err != nil {
		if msg := err.Error(); msg != p.allowReadErr {
			p.allowReadErr = msg
			p.logf("Reload allowed dirs: couldn't read the saved settings (%v)", err)
		}
		return
	}
	p.allowReadErr = ""
	if !ok {
		return
	}
	seen := map[string]bool{}
	for _, d := range p.allowSeen {
		seen[normalizeDirForMatch(d)] = true
	}
	var added, removed []string
	for _, d := range now {
		n := normalizeDirForMatch(d)
		if !seen[n] {
			added = append(added, n)
		}
		delete(seen, n)
	}
	for d := range seen {
		removed = append(removed, d)
	}
	p.allowSeen = now
	if len(added) == 0 && len(removed) == 0 {
		return
	}
	cur := p.allowedDirs()
	var good []string
	for _, d := range added {
		resolved, err := parseAllowed([]string{d})
		if err != nil {
			p.logf("Reload allowed dirs: not adding %s: %v", d, err)
			continue
		}
		if isRunnerWorkPath(resolved[0], p.cacheDir()) {
			p.logf("Reload allowed dirs: not adding %s: a temporary runner job worktree", d)
			continue
		}
		good = append(good, resolved[0])
	}
	next := mergeAllowedDirs(cur, good, removed)
	if slices.Equal(next, mergeAllowedDirs(cur, nil, nil)) {
		return
	}
	p.setAllowedDirs(next)
	p.logf("Reloaded allowed directories (%d): %s", len(next), orDash(strings.Join(next, ", ")))
	if err := p.reannounce(ctx); err != nil {
		p.logf("Re-register after allow reload failed: %v", err)
	}
}

// restartArgs are the arguments the runner starts again with after an update:
// those it started with, but with --allow flags for the directories it allows
// now, so a live allow or disallow isn't undone by the update.
func restartArgs(args, allowed []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		name := strings.TrimLeft(a, "-")
		if len(a)-len(name) > 0 && len(a)-len(name) <= 2 {
			if name == "allow" {
				i++ // its value
				continue
			}
			if strings.HasPrefix(name, "allow=") {
				continue
			}
		}
		out = append(out, a)
	}
	for _, d := range allowed {
		out = append(out, "--allow", d)
	}
	return out
}

// runAllowOps applies owner-initiated live allow-dir operations delivered on
// poll. Host-side invariants are enforced locally: a runner started with zero
// --allow directories refuses remote additions, temporary job worktrees are
// refused, each path must exist and pass parseAllowed, and the change must be
// saved (when a runner is installed) before it is reported done.
func (p *runnerProc) runAllowOps(ctx context.Context, ops []core.RunnerAllowOp) {
	p.allowMu.Lock()
	var results []core.RunnerAllowResult
	changed := false
	for _, op := range ops {
		res := core.RunnerAllowResult{ID: op.ID}
		refuse := func(msg string) {
			res.Error = msg
			p.logf("Refused to allow %s: %s", op.Dir, msg)
			results = append(results, res)
		}
		cur := p.allowedDirs()
		if len(cur) == 0 {
			refuse("this runner has no local --allow directories; add the first one on this machine with wp runner allow")
			continue
		}
		resolved, err := parseAllowed([]string{op.Dir})
		if err != nil {
			refuse(err.Error())
			continue
		}
		if isRunnerWorkPath(resolved[0], p.cacheDir()) {
			refuse("refusing to allow a temporary runner job worktree")
			continue
		}
		merged := mergeAllowedDirs(cur, resolved, nil)
		if len(merged) > maxRunnerAllowDirs {
			refuse(fmt.Sprintf("a runner can allow at most %d directories", maxRunnerAllowDirs))
			continue
		}
		if p.c != nil && p.c.dir != "" {
			saved, err := applyRunnerAllowState(p.c, resolved, nil)
			if err != nil {
				refuse("couldn't save it to this runner's settings, so it would be lost at the next restart: " + err.Error())
				continue
			}
			if saved.unitErr != nil {
				p.logf("Allowed %s: couldn't update the service configuration (%v)", resolved[0], saved.unitErr)
			}
			if !saved.installed {
				p.logf("Allowed %s until this runner restarts: no installed runner settings to save it to", resolved[0])
			}
		}
		p.setAllowedDirs(merged)
		changed = true
		p.logf("Allowed %s (now %d allowed %s)", resolved[0], len(merged), pluralWord(len(merged), "directory", "directories"))
		results = append(results, res)
	}
	if changed {
		if err := p.reannounce(ctx); err != nil {
			p.logf("Re-register after live allow failed: %v", err)
		}
	}
	p.allowMu.Unlock()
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
