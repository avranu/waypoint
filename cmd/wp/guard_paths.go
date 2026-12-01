package main

import (
	"os"
	"path/filepath"
	"strings"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// guardRepo is a repository found from a directory: its top-level and the git
// directory it shares with its worktrees.
type guardRepo struct {
	root   string
	common string
}

// findRepo is the repository dir is in, found by walking up to a .git.
func findRepo(dir string) (guardRepo, bool) {
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		g := filepath.Join(d, ".git")
		if fi, err := os.Lstat(g); err == nil {
			if r, ok := repoAt(d, g, fi.IsDir()); ok {
				return r, true
			}
		}
		if d == filepath.Dir(d) {
			return guardRepo{}, false
		}
	}
}

// repoAt reads the .git at g (a directory, or a file that points at a
// worktree's directory) without running git.
func repoAt(root, g string, isDir bool) (guardRepo, bool) {
	gitdir := g
	if !isDir {
		b, err := os.ReadFile(g) // #nosec G304 -- a .git file found by walking up from the hook's cwd
		if err != nil {
			return guardRepo{}, false
		}
		line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
		p, ok := strings.CutPrefix(line, "gitdir:")
		if !ok {
			return guardRepo{}, false
		}
		gitdir = strings.TrimSpace(p)
		if !filepath.IsAbs(gitdir) {
			gitdir = filepath.Join(root, gitdir)
		}
	}
	common := gitdir
	if b, err := os.ReadFile(filepath.Join(gitdir, "commondir")); err == nil { // #nosec G304 G703 -- inside the git directory just found
		c := strings.TrimSpace(string(b))
		if !filepath.IsAbs(c) {
			c = filepath.Join(gitdir, c)
		}
		common = c
	}
	return guardRepo{root: realPath(root), common: realPath(common)}, true
}

// realPath is p with symbolic links resolved as far as it exists; the rest
// (a file about to be created) is kept as written.
func realPath(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for d := p; ; d = filepath.Dir(d) {
		if r, err := filepath.EvalSymlinks(d); err == nil {
			return filepath.Join(r, rest)
		}
		if d == filepath.Dir(d) {
			return p
		}
		rest = filepath.Join(filepath.Base(d), rest)
	}
}

// within reports whether p is dir or below it.
func within(dir, p string) bool {
	if dir == "" {
		return false
	}
	return p == dir || strings.HasPrefix(p, strings.TrimRight(dir, "/")+"/")
}

// originHostOf is the host of the origin remote of the repository dir is in,
// read from its config; empty when there is none.
func originHostOf(dir string) string { return remoteHost(originURLOf(dir)) }

// originURLOf is the address of the origin remote of the repository dir is
// in, read from its config; empty when there is none.
func originURLOf(dir string) string {
	r, ok := findRepo(dir)
	if !ok {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(r.common, "config")) // #nosec G304 -- the repository's own config
	if err != nil {
		return ""
	}
	in := false
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "[") {
			in = strings.HasPrefix(l, `[remote "origin"]`)
			continue
		}
		if k, v, ok := strings.Cut(l, "="); ok && in && strings.TrimSpace(k) == "url" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// claudeHome is Claude Code's config directory.
func claudeHome() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return filepath.Clean(d)
	}
	if h, err := os.UserHomeDir(); err == nil {
		return filepath.Join(h, ".claude")
	}
	return ""
}

// loosensGuard: p is a file that would loosen the guard: any harness's
// settings, hooks, commands, agents, skills or plugins file.
func loosensGuard(p string) bool {
	home, _ := os.UserHomeDir()
	if harness.IsProtectedConfigPath(p, home, os.Getenv) {
		return true
	}
	// Resolve symlinks on $HOME and path env overrides so realPath(target)
	// matches on hosts with symlinked /home or macOS /var -> /private/var,
	// and check dotfiles-symlinked user hook/settings configs.
	resolvedHome := ""
	if home != "" {
		resolvedHome = realPath(home)
	}
	resolvedEnv := func(k string) string {
		v := os.Getenv(k)
		if v == "" {
			return ""
		}
		switch k {
		case "CLAUDE_CONFIG_DIR", "CODEX_HOME",
			"WP_CLAUDE_SETTINGS", "WP_ANTIGRAVITY_HOOKS", "WP_GEMINI_SETTINGS", "WP_CODEX_HOOKS":
			return realPath(v)
		}
		return v
	}
	if harness.IsProtectedConfigPath(p, resolvedHome, resolvedEnv) {
		return true
	}
	for _, a := range harness.All() {
		if cfg := a.ConfigPath(home, os.Getenv); cfg != "" && p == realPath(cfg) {
			return true
		}
	}
	return false
}

// isWaypointState: the CLI's state files: state.json holds the mark autopilot
// leaves on a session it drives (WP-277); wp itself writes it, never a
// command or the Write tool.
func isWaypointState(p string) bool {
	d, err := configDir()
	if err != nil || d == "" {
		return false
	}
	if abs, err := filepath.Abs(d); err == nil {
		d = abs
	}
	for _, f := range []string{"state.json", pauseFile, "guard_trips.json"} {
		if p == realPath(filepath.Join(d, f)) {
			return true
		}
	}
	return within(realPath(filepath.Join(d, "burn")), p)
}

// hostDirs are where an unattended session changes the host by writing.
var hostDirs = []string{"/etc", "/usr", "/opt", "/var/lib"}

func isHostPath(p string) bool {
	for _, d := range hostDirs {
		if within(d, p) {
			return true
		}
	}
	return false
}

// guardSite knows where a session may write: its repository, from the hook's
// cwd.
type guardSite struct {
	cwd  string
	home string
	repo guardRepo
	has  bool
}

func newGuardSite(cwd string) guardSite {
	s := guardSite{cwd: realPath(cwd)}
	s.home, _ = os.UserHomeDir()
	s.repo, s.has = findRepo(s.cwd)
	return s
}

// expandHomePrefix expands a leading ~, $HOME, or ${HOME} (at a path boundary)
// using s.home while leaving any later $ literal.
func (s guardSite) expandHomePrefix(raw string) (string, bool) {
	if s.home == "" {
		return raw, false
	}
	switch {
	case raw == "~" || strings.HasPrefix(raw, "~/"):
		return s.home + raw[1:], true
	case raw == "$HOME" || strings.HasPrefix(raw, "$HOME/"):
		return s.home + raw[len("$HOME"):], true
	case raw == "${HOME}" || strings.HasPrefix(raw, "${HOME}/"):
		return s.home + raw[len("${HOME}"):], true
	}
	return raw, false
}

// resolveLiteral is raw as a file name no shell expands, from dir.
func (s guardSite) resolveLiteral(dir, raw string) string {
	if raw == "" {
		return ""
	}
	if !filepath.IsAbs(raw) {
		raw = filepath.Join(dir, raw)
	}
	return realPath(raw)
}

// resolve is raw as an absolute, cleaned, link-resolved path, from dir; ""
// when it can't be known (it holds a substitution or an unknown variable).
func (s guardSite) resolve(dir, raw string) string {
	if strings.Contains(raw, subPlaceholder) {
		return ""
	}
	if exp, ok := s.expandHomePrefix(raw); ok {
		raw = exp
	}
	if raw == "" || strings.Contains(raw, "$") {
		return ""
	}
	if !filepath.IsAbs(raw) {
		raw = filepath.Join(dir, raw)
	}
	return realPath(raw)
}

// scratchDir is the scratch directory p is in, or "": $TMPDIR, /tmp,
// /var/tmp (guardTempDirs), $CLAUDE_CODE_TMPDIR, or a Claude Code job's own
// ~/.claude/jobs/ID/tmp.
func scratchDir(p string) string {
	dirs := guardTempDirs()
	if td := strings.TrimSpace(os.Getenv("CLAUDE_CODE_TMPDIR")); td != "" {
		dirs = append(dirs, td)
	}
	for _, t := range dirs {
		if rt := realPath(t); within(rt, p) {
			return rt
		}
	}
	if ch := claudeHome(); ch != "" {
		jobs := realPath(filepath.Join(ch, "jobs"))
		if rel, ok := strings.CutPrefix(p, jobs+"/"); ok {
			if parts := strings.SplitN(rel, "/", 3); len(parts) == 3 && parts[1] == "tmp" {
				return filepath.Join(jobs, parts[0], "tmp")
			}
		}
	}
	return ""
}

// scratch: p is scratch work, which any session may change, whether a
// command or the Write and Edit tools change it. That is a path in a scratch
// directory (scratchDir) outside any repository, or in a repository made
// there: one whose git directory is there too. A worktree there of a
// repository kept elsewhere is still that repository's, and so is all of a
// scratch directory that lies inside one (a repository at $HOME holds the
// jobs' tmp directories). When the scratch
// directory also holds the session's own repository (tests whose fixtures
// live under t.TempDir()), a repository beside it is not scratch either.
func (s guardSite) scratch(p string) bool {
	d := scratchDir(p)
	if d == "" {
		return false
	}
	r, ok := findRepo(p)
	if !ok {
		return true
	}
	return within(d, r.common) && (!s.has || !within(d, s.repo.root))
}

// foreign: p is inside a repository other than the session's.
func (s guardSite) foreign(p string) bool {
	if within(s.repo.root, p) || s.scratch(p) {
		return false
	}
	r, ok := findRepo(p)
	return ok && (!s.has || r.common != s.repo.common) && !within(s.cwd, p)
}

// guardTempDirs are the scratch directories any session may write to; a
// variable so a test, whose own fixtures live in one, can narrow it.
var guardTempDirs = func() []string { return []string{os.TempDir(), "/tmp", "/var/tmp"} }

// ownRepo: p is in the session's repository or another worktree of it.
func (s guardSite) ownRepo(p string) bool {
	if !s.has {
		return false
	}
	if within(s.repo.root, p) {
		return true
	}
	r, ok := findRepo(p)
	return ok && r.common == s.repo.common
}

// confined: a write to p stays where the session may write.
func (s guardSite) confined(p string) bool {
	if s.has {
		if s.ownRepo(p) {
			return true
		}
	} else if within(s.cwd, p) {
		return true
	}
	if s.scratch(p) {
		return true
	}
	if ch := claudeHome(); ch != "" {
		if rel, ok := strings.CutPrefix(p, realPath(filepath.Join(ch, "projects"))+"/"); ok {
			parts := strings.Split(rel, "/")
			if len(parts) >= 3 && parts[1] == "memory" {
				return true
			}
		}
	}
	// Antigravity agents write conversation plans/tasks under brain/ artifacts.
	agyRoots := []string{
		os.Getenv("ANTIGRAVITY_APP_DATA_DIR"),
		os.Getenv("ANTIGRAVITY_APPDATA_DIR"),
	}
	if s.home != "" {
		agyRoots = append(agyRoots, filepath.Join(s.home, ".gemini", "antigravity"))
	}
	for _, root := range agyRoots {
		if root == "" {
			continue
		}
		if within(realPath(filepath.Join(root, "brain")), p) {
			return true
		}
	}
	return false
}
