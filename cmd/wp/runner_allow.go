package main

import (
	"bytes"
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
	saved, err := applyRunnerAllowState(c, resolved, nil)
	if err != nil {
		return err
	}
	if saved.managed {
		c.println("Allowed directories (" + fmt.Sprint(len(saved.all)) + "):")
		for _, d := range saved.all {
			c.println("  " + d)
		}
	} else {
		c.println("Added allowed directories (" + fmt.Sprint(len(resolved)) + "):")
		for _, d := range resolved {
			c.println("  " + d)
		}
	}
	if saved.updatedUnit {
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
	saved, err := applyRunnerAllowState(c, nil, remove)
	if err != nil {
		return err
	}
	if saved.managed {
		if len(saved.all) == 0 {
			c.println("Allowed directories: none (only checkout jobs will run).")
		} else {
			c.println("Allowed directories (" + fmt.Sprint(len(saved.all)) + "):")
			for _, d := range saved.all {
				c.println("  " + d)
			}
		}
	} else {
		c.println("Removed allowed directories (" + fmt.Sprint(len(remove)) + "):")
		for _, d := range remove {
			c.println("  " + d)
		}
	}
	if saved.updatedUnit {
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

// allowSaved is what applyRunnerAllowState saved.
type allowSaved struct {
	all         []string // the whole list, when managed
	updatedUnit bool     // the installed service file says the same
	managed     bool     // the saved list is the runner's whole list, not a change to its flags
	// undo takes the change back (state.json and the service file) when
	// nothing else changed them since, for a caller whose own next step failed.
	undo func() error
}

// sameRunnerAllow reports whether a and b save the same allowed directories.
func sameRunnerAllow(a, b *runnerInstalled) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.AllowManaged == b.AllowManaged && slices.Equal(a.Allow, b.Allow) &&
		slices.Equal(a.AllowAdded, b.AllowAdded) && slices.Equal(a.AllowRemoved, b.AllowRemoved)
}

func cloneRunnerInstalled(r *runnerInstalled) *runnerInstalled {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Allow = slices.Clone(r.Allow)
	cp.AllowAdded = slices.Clone(r.AllowAdded)
	cp.AllowRemoved = slices.Clone(r.AllowRemoved)
	return &cp
}

// setRunnerAllow copies from's saved allowed directories onto to.
func setRunnerAllow(to, from *runnerInstalled) {
	to.Allow = slices.Clone(from.Allow)
	to.AllowManaged = from.AllowManaged
	to.AllowAdded = slices.Clone(from.AllowAdded)
	to.AllowRemoved = slices.Clone(from.AllowRemoved)
}

// nextRunnerAllow is the saved runner settings cur after adding and removing
// directories. managed says the result holds the runner's whole list (an
// installed or already managed runner) rather than changes to the --allow
// flags of one started in a terminal.
func nextRunnerAllow(cur, svc *runnerInstalled, add, remove []string) (next *runnerInstalled, managed bool, err error) {
	if svc != nil || (cur != nil && (cur.AllowManaged || cur.Name != "" || len(cur.Allow) > 0)) {
		next = cloneRunnerInstalled(cur)
		if next == nil {
			next = cloneRunnerInstalled(svc)
		}
		var base []string
		switch {
		case next.AllowManaged:
			base = next.Allow
		case len(next.Allow) > 0:
			base = next.Allow
		case svc != nil:
			base = svc.Allow
		}
		merged := mergeAllowedDirs(base, add, remove)
		if len(merged) > maxRunnerAllowedDirs {
			return nil, false, fmt.Errorf("a runner can allow at most %d directories (would have %d); remove one with wp runner disallow DIR first", maxRunnerAllowedDirs, len(merged))
		}
		next.Allow = merged
		next.AllowManaged = true
		next.AllowAdded = nil
		next.AllowRemoved = nil
		return next, true, nil
	}
	// Foreground terminal runner with no installed service: record deltas so
	// the runner's startup --allow flags are never dropped.
	next = &runnerInstalled{MaxJobs: 1}
	if cur != nil {
		next = cloneRunnerInstalled(cur)
	}
	added := mergeAllowedDirs(next.AllowAdded, add, remove)
	if len(added) > maxRunnerAllowedDirs {
		return nil, false, fmt.Errorf("a runner can allow at most %d directories", maxRunnerAllowedDirs)
	}
	next.AllowAdded = added
	next.AllowRemoved = mergeAllowedDirs(next.AllowRemoved, remove, add)
	return next, false, nil
}

// applyRunnerAllowState persists updated allowed directories to state.json and,
// when a runner service is installed, updates its ExecStart --allow flags on
// disk in-place (preserving every other line in the unit file) without
// restarting the running runner (WP-904).
//
// It saves all of the change or none of it. state.json, which a running
// runner watches, is written last, once the service file is rewritten and
// reloaded, so a runner never picks up a change its caller is told failed;
// the service file is put back when a later step fails.
func applyRunnerAllowState(c *cli, add, remove []string) (allowSaved, error) {
	for try := 0; ; try++ {
		saved, raced, err := applyRunnerAllowOnce(c, add, remove)
		if err != nil || !raced {
			return saved, err
		}
		if try == 2 {
			return allowSaved{}, errors.New("the runner's saved settings kept changing meanwhile; nothing was saved, run this again")
		}
	}
}

// applyRunnerAllowOnce is one try of applyRunnerAllowState. raced says the
// saved settings changed between reading and writing them, and nothing was
// saved.
func applyRunnerAllowOnce(c *cli, add, remove []string) (res allowSaved, raced bool, err error) {
	prev := readRunnerState(c)
	next, managed, err := nextRunnerAllow(prev, installedService(), add, remove)
	if err != nil {
		return allowSaved{}, false, err
	}
	var edit *serviceAllowEdit
	if managed {
		res.managed, res.all = true, slices.Clone(next.Allow)
		if res.updatedUnit, edit, err = rewriteInstalledServiceAllow(next); err != nil {
			return allowSaved{}, false, err
		}
		if err := edit.reload(); err != nil {
			return allowSaved{}, false, edit.takeBack(err, false)
		}
	}
	err = c.updateState(func(s *State) {
		if !sameRunnerAllow(s.Runner, prev) {
			raced = true
			return
		}
		cur := cloneRunnerInstalled(s.Runner)
		if cur == nil {
			cur = cloneRunnerInstalled(next)
		}
		setRunnerAllow(cur, next)
		s.Runner = cur
	})
	if err != nil {
		return allowSaved{}, false, edit.takeBack(err, true)
	}
	if raced {
		return allowSaved{}, true, edit.takeBack(nil, true)
	}
	res.undo = func() error {
		conflict := false
		if err := c.updateState(func(s *State) {
			if !sameRunnerAllow(s.Runner, next) {
				conflict = true
				return
			}
			if prev == nil {
				s.Runner = nil
				return
			}
			cur := cloneRunnerInstalled(s.Runner)
			setRunnerAllow(cur, prev)
			s.Runner = cur
		}); err != nil {
			return fmt.Errorf("it stays in the runner's saved settings, so a running runner will allow it: %w", err)
		}
		if conflict {
			return errors.New("the runner's saved settings changed again meanwhile and were left as they are")
		}
		if err := edit.takeBack(nil, true); err != nil {
			return fmt.Errorf("the saved settings are back as they were, but the runner service configuration is not (wp runner install writes it again): %w", err)
		}
		return nil
	}
	return res, false, nil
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

// replaceUnitAllow replaces only the --allow flags of a systemd unit's
// ExecStart= line, leaving every other line as it is. ok is false when the
// unit has no such line.
func replaceUnitAllow(unit string, allow []string) (string, bool) {
	lines := strings.Split(unit, "\n")
	for i, line := range lines {
		if rest, ok := strings.CutPrefix(line, "ExecStart="); ok {
			lines[i] = "ExecStart=" + replaceExecStartAllow(rest, allow)
			return strings.Join(lines, "\n"), true
		}
	}
	return "", false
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

// serviceAllowEdit is one rewrite of the installed service file's --allow
// flags, which restore takes back.
type serviceAllowEdit struct {
	path          string
	before, after []byte
	systemd       bool
}

// writeServiceFile replaces the service file at path whole or not at all,
// through a temporary file beside it, so a failed write never leaves a
// truncated unit. A symlinked unit stays a symlink and the file keeps its mode.
func writeServiceFile(path string, data []byte) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	return writeFileAtomic(path, data, mode)
}

// restore puts the service file back as it was before the edit. A file that
// something else changed since is left alone and is an error.
func (e *serviceAllowEdit) restore() error {
	cur, err := os.ReadFile(e.path) // #nosec G304 -- our own unit or plist file
	if err != nil {
		return fmt.Errorf("reading %s: %w", e.path, err)
	}
	if bytes.Equal(cur, e.before) {
		return nil
	}
	if !bytes.Equal(cur, e.after) {
		return fmt.Errorf("%s changed again meanwhile", e.path)
	}
	if err := writeServiceFile(e.path, e.before); err != nil {
		return fmt.Errorf("writing %s: %w", e.path, err)
	}
	return nil
}

// takeBack restores the service file after a later step of the change failed
// with cause (nil when there is none to report), and has systemd read it
// again when reload is set. It returns cause, saying so when the file
// couldn't be put back. A nil edit wrote nothing and has nothing to restore.
func (e *serviceAllowEdit) takeBack(cause error, reload bool) error {
	if e == nil {
		return cause
	}
	err := e.restore()
	if err == nil && reload {
		err = e.reload()
	}
	switch {
	case err == nil:
		return cause
	case cause == nil:
		return err
	}
	return fmt.Errorf("%w (and restoring the runner service configuration failed: %v)", cause, err)
}

// reload has systemd read the unit file again (launchd reads its plist when
// the service loads, so there is nothing to tell it).
func (e *serviceAllowEdit) reload() error {
	if e == nil || !e.systemd {
		return nil
	}
	if _, err := lookPath("systemctl"); err != nil {
		return nil
	}
	ensureUserBus()
	if out, err := sysRun("systemctl", "--user", "daemon-reload"); err != nil {
		return systemdBusErr("daemon-reload", err, out)
	}
	return nil
}

// rewriteInstalledServiceAllow updates an already-installed unit/plist file
// with saved.Allow without restarting the running runner. On Linux it edits
// only the ExecStart= line in-place so custom Environment=, EnvironmentFile=,
// MemoryMax=, and other unit settings are preserved verbatim (WP-904).
//
// updated says the file now holds saved.Allow. edit is what it wrote, nil when
// the file already said so or there is none; the caller reloads it, or
// restores it when the rest of the change fails. An error leaves the file as
// it was.
func rewriteInstalledServiceAllow(saved *runnerInstalled) (updated bool, edit *serviceAllowEdit, err error) {
	if saved == nil {
		return false, nil, nil
	}
	// Each step is called by name, never through a function value: gosec's
	// taint analysis takes a call through one to reach every function of
	// that type, and reports the file's content as a path all over cmd/wp.
	var path string
	switch runtime.GOOS {
	case "linux":
		path, err = unitPath()
	case "darwin":
		path, err = plistPath()
	default:
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- our own unit or plist file
	if errors.Is(err, os.ErrNotExist) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("reading %s: %w", path, err)
	}
	var next string
	if runtime.GOOS == "linux" {
		var ok bool
		if next, ok = replaceUnitAllow(string(raw), saved.Allow); !ok {
			return false, nil, fmt.Errorf("no ExecStart= line in %s", path)
		}
	} else {
		var ok bool
		if next, ok = replacePlistAllow(string(raw), saved.Allow); !ok {
			return false, nil, fmt.Errorf("no ProgramArguments array in %s", path)
		}
	}
	if next == string(raw) {
		return true, nil, nil
	}
	if err := writeServiceFile(path, []byte(next)); err != nil {
		return false, nil, fmt.Errorf("writing %s: %w", path, err)
	}
	return true, &serviceAllowEdit{path: path, before: raw, after: []byte(next), systemd: runtime.GOOS == "linux"}, nil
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
			p.retryAnnounceAllowed(ctx)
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
		p.allowAnnounceDue.Store(true)
		p.logf("Re-register after allow reload failed (trying again in %s): %v", allowStatePollInterval, err)
	}
}

// retryAnnounceAllowed tells the server the allowed directories again after a
// registration of them failed, so its copy never stays behind the runner's.
func (p *runnerProc) retryAnnounceAllowed(ctx context.Context) {
	if !p.allowAnnounceDue.Load() {
		return
	}
	p.allowOpMu.Lock()
	defer p.allowOpMu.Unlock()
	if err := p.announceAllowed(ctx); err != nil {
		return
	}
	p.allowAnnounceDue.Store(false)
	p.logf("Re-registered allowed directories (%d)", len(p.allowedDirs()))
}

// runAllowOps applies owner-initiated live allow-dir operations delivered on
// poll. Host-side invariants are enforced locally: a runner started with zero
// --allow directories refuses remote additions, temporary job worktrees are
// refused, each path must exist and pass parseAllowed, the 50-dir cap is
// enforced, and the directory must be saved and registered before reporting
// success; an op that reports an error leaves the runner as it was (WP-904).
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
		// Saved first, and taken back when the server can't be told: a live
		// allow that reports an error must leave nothing behind for the
		// watcher to apply later (c10761).
		var saved allowSaved
		if p.c != nil && p.c.dir != "" {
			if saved, err = applyRunnerAllowState(p.c, resolved, nil); err != nil {
				res.Error = fmt.Sprintf("saving allowed directory failed: %v", err)
				p.logf("Refused live allow %s: %s", op.Dir, res.Error)
				results = append(results, res)
				continue
			}
		}
		p.setAllowedDirs(merged)
		if err := p.announceAllowed(ctx); err != nil {
			p.setAllowedDirs(cur)
			// The server may have taken the registration all the same: tell
			// it the list again once it can be reached.
			p.allowAnnounceDue.Store(true)
			res.Error = fmt.Sprintf("re-registering runner failed: %v", err)
			if saved.undo != nil {
				if uerr := saved.undo(); uerr != nil {
					res.Error += fmt.Sprintf("; taking the saved change back failed too: %v", uerr)
				}
			}
			p.logf("Refused live allow %s: %s", op.Dir, res.Error)
			results = append(results, res)
			continue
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
