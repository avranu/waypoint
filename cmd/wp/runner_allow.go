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

const maxRunnerAllowedDirs = 50

// allowStatePollInterval is how often a running runner checks state.json for
// allow/disallow updates made by `wp runner allow` / `wp runner disallow`
// (tests shorten it).
var allowStatePollInterval = 2 * time.Second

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

// isRunnerWorkPath reports whether resolved dir is inside this runner's
// ephemeral work directory (<cache>/work). Checked authoritatively against the
// runner's actual cache directory rather than a path-shape heuristic (WP-904).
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
	return inside(dir, workRoot)
}

// parseAllowedLenient resolves each directory in list like parseAllowed, but
// skips missing or non-directory entries with a warning instead of failing the
// whole list. Used when reloading or reconciling saved state so a deleted
// folder never blocks `wp runner disallow` or startup (WP-904).
func parseAllowedLenient(list []string, logf func(string, ...any)) []string {
	var out []string
	seen := map[string]bool{}
	for _, d := range list {
		got, err := parseAllowed([]string{d})
		if err != nil {
			if logf != nil {
				logf("Skipping invalid allowed directory %q: %v", d, err)
			}
			continue
		}
		if !seen[got[0]] {
			seen[got[0]] = true
			out = append(out, got[0])
		}
	}
	return out
}

func readRunnerState(c *cli) *runnerInstalled {
	if c == nil {
		return nil
	}
	var out *runnerInstalled
	c.readState(func(s *State) {
		if s.Runner != nil {
			cp := *s.Runner
			cp.Allow = slices.Clone(s.Runner.Allow)
			cp.AllowAdded = slices.Clone(s.Runner.AllowAdded)
			cp.AllowRemoved = slices.Clone(s.Runner.AllowRemoved)
			out = &cp
		}
	})
	return out
}

// effectiveAllowedFromState reconciles the runner's startup CLI --allow flags
// with persisted allow/disallow edits in state.json so changes survive
// auto-update self-restarts (syscall.Exec with original os.Args) and work for
// foreground terminal runners without dropping CLI roots (WP-904).
func effectiveAllowedFromState(cliAllow []string, name string, st *runnerInstalled, logf func(string, ...any)) []string {
	if st == nil {
		return slices.Clone(cliAllow)
	}
	if st.Name != "" && name != "" && !strings.EqualFold(st.Name, name) {
		return slices.Clone(cliAllow)
	}
	var out []string
	if st.AllowManaged {
		out = parseAllowedLenient(st.Allow, logf)
	} else if len(st.AllowAdded) > 0 || len(st.AllowRemoved) > 0 {
		merged := mergeAllowedDirs(cliAllow, st.AllowAdded, st.AllowRemoved)
		out = parseAllowedLenient(merged, logf)
	} else {
		out = slices.Clone(cliAllow)
	}
	if len(out) > maxRunnerAllowedDirs {
		if logf != nil {
			logf("Effective allowed directories (%d) exceed the maximum of %d; keeping the first %d (remove extras with wp runner disallow)", len(out), maxRunnerAllowedDirs, maxRunnerAllowedDirs)
		}
		out = out[:maxRunnerAllowedDirs]
	}
	return out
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
	all, updatedUnit, managed, err := applyRunnerAllowState(c, resolved, nil)
	if err != nil {
		return err
	}
	if managed {
		c.println("Allowed directories (" + fmt.Sprint(len(all)) + "):")
		for _, d := range all {
			c.println("  " + d)
		}
	} else {
		c.println("Added allowed directories (" + fmt.Sprint(len(resolved)) + "):")
		for _, d := range resolved {
			c.println("  " + d)
		}
	}
	if updatedUnit {
		c.println("Updated the runner service configuration. A running runner picks this up automatically within a few seconds (older runners need: wp runner restart).")
	} else {
		c.println("Saved to Waypoint runner settings. A running runner picks this up automatically within a few seconds.")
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
	all, updatedUnit, managed, err := applyRunnerAllowState(c, nil, remove)
	if err != nil {
		return err
	}
	if managed {
		if len(all) == 0 {
			c.println("Allowed directories: none (only checkout jobs will run).")
		} else {
			c.println("Allowed directories (" + fmt.Sprint(len(all)) + "):")
			for _, d := range all {
				c.println("  " + d)
			}
		}
	} else {
		c.println("Removed allowed directories (" + fmt.Sprint(len(remove)) + "):")
		for _, d := range remove {
			c.println("  " + d)
		}
	}
	if updatedUnit {
		c.println("Updated the runner service configuration. A running runner picks this up automatically within a few seconds (older runners need: wp runner restart).")
	} else {
		c.println("Saved to Waypoint runner settings. A running runner picks this up automatically within a few seconds.")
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

// applyRunnerAllowState persists updated allowed directories to state.json and,
// when a runner service is installed, updates its ExecStart --allow flags on
// disk in-place (preserving every other line in the unit file) without
// restarting the running runner (WP-904).
func applyRunnerAllowState(c *cli, add, remove []string) (all []string, updatedUnit, managed bool, err error) {
	svc := installedService()
	var saved *runnerInstalled
	var limitErr error
	if err := c.updateState(func(s *State) {
		isManaged := svc != nil || (s.Runner != nil && (s.Runner.AllowManaged || s.Runner.Name != "" || len(s.Runner.Allow) > 0))
		if isManaged {
			cur := s.Runner
			if cur == nil && svc != nil {
				cp := *svc
				cur = &cp
			} else if cur != nil {
				cp := *cur
				cur = &cp
			}
			var base []string
			switch {
			case cur.AllowManaged:
				base = cur.Allow
			case len(cur.Allow) > 0:
				base = cur.Allow
			case svc != nil:
				base = svc.Allow
			}
			next := mergeAllowedDirs(base, add, remove)
			if len(next) > maxRunnerAllowedDirs {
				limitErr = fmt.Errorf("a runner can allow at most %d directories (would have %d); remove one with wp runner disallow DIR first", maxRunnerAllowedDirs, len(next))
				return
			}
			cur.Allow = next
			cur.AllowManaged = true
			cur.AllowAdded = nil
			cur.AllowRemoved = nil
			s.Runner = cur
			cp := *cur
			saved = &cp
			managed = true
			return
		}
		// Foreground terminal runner with no installed service: record deltas so
		// the runner's startup --allow flags are never dropped.
		cur := &runnerInstalled{MaxJobs: 1}
		if s.Runner != nil {
			cp := *s.Runner
			cur = &cp
		}
		nextAdded := mergeAllowedDirs(cur.AllowAdded, add, remove)
		if len(nextAdded) > maxRunnerAllowedDirs {
			limitErr = fmt.Errorf("a runner can allow at most %d directories", maxRunnerAllowedDirs)
			return
		}
		cur.AllowAdded = nextAdded
		cur.AllowRemoved = mergeAllowedDirs(cur.AllowRemoved, remove, add)
		s.Runner = cur
		cp := *cur
		saved = &cp
	}); err != nil {
		return nil, false, false, err
	}
	if limitErr != nil {
		return nil, false, false, limitErr
	}
	if saved != nil && managed {
		all = slices.Clone(saved.Allow)
		updatedUnit, err = rewriteInstalledServiceAllow(c, saved)
		if err != nil {
			return all, false, managed, err
		}
	}
	return all, updatedUnit, managed, nil
}

// replaceExecStartAllow replaces only --allow flags in a systemd ExecStart line,
// preserving the binary path and all other flags intact.
func replaceExecStartAllow(execStart string, allow []string) string {
	words := systemdWords(execStart)
	if len(words) < 2 {
		return execStart
	}
	out := make([]string, 0, len(words)+len(allow)*2)
	for i := 0; i < len(words); i++ {
		w := words[i]
		if w == "--allow" || w == "-allow" {
			i++
			continue
		}
		if strings.HasPrefix(w, "--allow=") || strings.HasPrefix(w, "-allow=") {
			continue
		}
		out = append(out, w)
	}
	for _, d := range allow {
		out = append(out, "--allow", d)
	}
	quoted := make([]string, len(out))
	for i, w := range out {
		quoted[i] = systemdQuote(w)
	}
	return strings.Join(quoted, " ")
}

// replacePlistAllow replaces only --allow entries inside ProgramArguments'
// <array>...</array> in an existing launchd plist, preserving EnvironmentVariables
// and all other keys verbatim (WP-904).
func replacePlistAllow(plist string, allow []string) (string, bool) {
	keyIdx := strings.Index(plist, "<key>ProgramArguments</key>")
	if keyIdx < 0 {
		return "", false
	}
	arrStart := strings.Index(plist[keyIdx:], "<array>")
	if arrStart < 0 {
		return "", false
	}
	arrStart += keyIdx + len("<array>")
	arrEnd := strings.Index(plist[arrStart:], "</array>")
	if arrEnd < 0 {
		return "", false
	}
	arrEnd += arrStart

	var args []string
	body := plist[arrStart:arrEnd]
	for {
		s := strings.Index(body, "<string>")
		if s < 0 {
			break
		}
		body = body[s+len("<string>"):]
		e := strings.Index(body, "</string>")
		if e < 0 {
			break
		}
		args = append(args, body[:e])
		body = body[e+len("</string>"):]
	}
	if len(args) < 2 {
		return "", false
	}
	var kept []string
	for i := 0; i < len(args); i++ {
		w := args[i]
		if w == "--allow" || w == "-allow" {
			i++
			continue
		}
		if strings.HasPrefix(w, "--allow=") || strings.HasPrefix(w, "-allow=") {
			continue
		}
		kept = append(kept, w)
	}
	for _, d := range allow {
		kept = append(kept, "--allow", xmlEsc(d))
	}
	var b strings.Builder
	b.WriteString("\n")
	for _, a := range kept {
		b.WriteString("\t\t<string>" + a + "</string>\n")
	}
	b.WriteString("\t")
	return plist[:arrStart] + b.String() + plist[arrEnd:], true
}

// rewriteInstalledServiceAllow updates an already-installed unit/plist file
// with saved.Allow without restarting the running runner. On Linux it edits
// only the ExecStart= line in-place so custom Environment=, EnvironmentFile=,
// MemoryMax=, and other unit settings are preserved verbatim (WP-904).
func rewriteInstalledServiceAllow(c *cli, saved *runnerInstalled) (bool, error) {
	if saved == nil {
		return false, nil
	}
	switch runtime.GOOS {
	case "linux":
		path, err := unitPath()
		if err != nil {
			return false, err
		}
		raw, err := os.ReadFile(path) // #nosec G304 -- our own unit file
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("reading %s: %w", path, err)
		}
		lines := strings.Split(string(raw), "\n")
		found := false
		for i, line := range lines {
			if rest, ok := strings.CutPrefix(line, "ExecStart="); ok {
				lines[i] = "ExecStart=" + replaceExecStartAllow(rest, saved.Allow)
				found = true
				break
			}
		}
		if !found {
			return false, fmt.Errorf("no ExecStart= line in %s", path)
		}
		next := strings.Join(lines, "\n")
		if next == string(raw) {
			return true, nil
		}
		if err := os.WriteFile(path, []byte(next), 0o644); err != nil { // #nosec G306,G703 -- our own systemd user unit path from unitPath()
			return false, fmt.Errorf("writing %s: %w", path, err)
		}
		if _, err := lookPath("systemctl"); err == nil {
			ensureUserBus()
			if out, err := sysRun("systemctl", "--user", "daemon-reload"); err != nil {
				return true, systemdBusErr("daemon-reload", err, out)
			}
		}
		return true, nil
	case "darwin":
		path, err := plistPath()
		if err != nil {
			return false, err
		}
		raw, err := os.ReadFile(path) // #nosec G304 -- our own launchd plist file
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("reading %s: %w", path, err)
		}
		next, ok := replacePlistAllow(string(raw), saved.Allow)
		if !ok {
			return false, fmt.Errorf("no ProgramArguments array in %s", path)
		}
		if next == string(raw) {
			return true, nil
		}
		if err := os.WriteFile(path, []byte(next), 0o644); err != nil { // #nosec G306,G703 -- our own launchd plist path from plistPath()
			return false, fmt.Errorf("writing %s: %w", path, err)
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

// watchAllowedState polls state.json's mtime so `wp runner allow` / `disallow`
// takes effect live on every platform without sending OS signals (never killing
// older runners, child git processes, or breaking terminal SIGHUP close) (WP-904).
func (p *runnerProc) watchAllowedState(ctx context.Context) {
	if p.c == nil || p.c.dir == "" || p.opts.Once {
		return
	}
	stateFile := filepath.Join(p.c.dir, "state.json")
	var lastMod time.Time
	var lastSize int64
	if fi, err := os.Stat(stateFile); err == nil {
		lastMod, lastSize = fi.ModTime(), fi.Size()
	}
	t := time.NewTicker(allowStatePollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fi, err := os.Stat(stateFile)
			if err != nil {
				continue
			}
			if fi.ModTime().Equal(lastMod) && fi.Size() == lastSize {
				continue
			}
			lastMod, lastSize = fi.ModTime(), fi.Size()
			p.syncAllowedFromState(ctx)
		}
	}
}

// syncAllowedFromState reconciles p.allowed with state.json and re-registers
// with Waypoint if the resolved allowed list changed.
func (p *runnerProc) syncAllowedFromState(ctx context.Context) {
	if p.c == nil {
		return
	}
	p.allowOpMu.Lock()
	defer p.allowOpMu.Unlock()
	st := readRunnerState(p.c)
	if st == nil {
		return
	}
	cliBase := p.cliAllowed
	if cliBase == nil {
		cliBase = p.allowedDirs()
	}
	next := effectiveAllowedFromState(cliBase, p.opts.Name, st, p.logf)
	cur := p.allowedDirs()
	if slices.Equal(cur, next) {
		return
	}
	p.setAllowedDirs(next)
	p.logf("Reloaded allowed directories (%d): %s", len(next), orDash(strings.Join(next, ", ")))
	if err := p.announceAllowed(ctx); err != nil {
		p.logf("Re-register after allow reload failed: %v", err)
	}
}

// runAllowOps applies owner-initiated live allow-dir operations delivered on
// poll. Host-side invariants are enforced locally: a runner started with zero
// --allow directories refuses remote additions, temporary job worktrees are
// refused, each path must exist and pass parseAllowed, the 50-dir cap is
// enforced, and registration must succeed before reporting success (WP-904).
func (p *runnerProc) runAllowOps(ctx context.Context, ops []core.RunnerAllowOp) {
	p.allowOpMu.Lock()
	defer p.allowOpMu.Unlock()
	var results []core.RunnerAllowResult
	for _, op := range ops {
		res := core.RunnerAllowResult{ID: op.ID}
		cur := p.allowedDirs()
		if len(cur) == 0 {
			res.Error = "this runner has no local --allow directories; add the first one on this machine with wp runner allow"
			p.logf("Refused live allow %s: %s", op.Dir, res.Error)
			results = append(results, res)
			continue
		}
		resolved, err := parseAllowed([]string{op.Dir})
		if err != nil {
			res.Error = err.Error()
			p.logf("Refused live allow %s: %s", op.Dir, res.Error)
			results = append(results, res)
			continue
		}
		if isRunnerWorkPath(resolved[0], p.cacheDir()) {
			res.Error = "refusing to allow a temporary runner job worktree"
			p.logf("Refused live allow %s: %s", op.Dir, res.Error)
			results = append(results, res)
			continue
		}
		res.Resolved = filepath.ToSlash(resolved[0])
		merged := mergeAllowedDirs(cur, resolved, nil)
		if slices.Equal(cur, merged) {
			results = append(results, res)
			continue
		}
		if len(merged) > maxRunnerAllowedDirs {
			res.Error = fmt.Sprintf("a runner can allow at most %d directories", maxRunnerAllowedDirs)
			p.logf("Refused live allow %s: %s", op.Dir, res.Error)
			results = append(results, res)
			continue
		}
		p.setAllowedDirs(merged)
		if err := p.announceAllowed(ctx); err != nil {
			p.setAllowedDirs(cur)
			res.Error = fmt.Sprintf("re-registering runner failed: %v", err)
			p.logf("Refused live allow %s: %s", op.Dir, res.Error)
			results = append(results, res)
			continue
		}
		if p.c != nil && p.c.dir != "" {
			if _, _, _, err := applyRunnerAllowState(p.c, resolved, nil); err != nil {
				p.setAllowedDirs(cur)
				_ = p.announceAllowed(ctx)
				res.Error = fmt.Sprintf("saving allowed directory failed: %v", err)
				p.logf("Refused live allow %s: %s", op.Dir, res.Error)
				results = append(results, res)
				continue
			}
		}
		p.logf("Allowed %s (now %d allowed %s)", resolved[0], len(merged), pluralWord(len(merged), "directory", "directories"))
		results = append(results, res)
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
