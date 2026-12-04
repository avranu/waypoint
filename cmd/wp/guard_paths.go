package main

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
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

// isProtectedGuardDir reports whether a dynamic write directly under dir
// (e.g. ~/.claude/$F or .claude/$F) could land on a protected harness config,
// hook, or skill file (WP-2182). Dedicated harness directories only — never
// $HOME itself, so ~/backup-$(date).log stays allowed.
func isProtectedGuardDir(dir string) bool {
	if loosensGuard(dir) {
		return true
	}
	for _, probe := range []string{"settings.json", "hooks.json", "config.toml", "cli.json", "mcp_config.json"} {
		if loosensGuard(filepath.Join(dir, probe)) {
			return true
		}
	}
	return false
}

// isWaypointStateDir reports whether a dynamic write under dir could land on
// Waypoint's local state files (WP-2182).
func isWaypointStateDir(dir string) bool {
	return isWaypointState(filepath.Join(dir, "state.json"))
}

// Limits on tracked shell variables and expansion work so adversarial
// doubling assignments or unmatched ${ cannot push the guard toward its hook
// timeout (WP-2182).
const (
	maxGuardVarVal      = 4096
	maxGuardVars        = 64
	maxGuardVarValues   = 32
	maxGuardExpandPaths = 64
	maxGuardExpandSteps = 4096
)

// guardUnknownVal is the tracked value of a variable overwritten with
// something the guard can't read. No shell word can hold a NUL.
const guardUnknownVal = "\x00unknown"

// isKnownPathEnvName lists environment variables whose values guard paths
// resolve against when expanding shell write targets.
func isKnownPathEnvName(name string) bool {
	switch name {
	case "HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME",
		"WP_CLAUDE_SETTINGS", "WP_ANTIGRAVITY_HOOKS", "WP_GEMINI_SETTINGS", "WP_CODEX_HOOKS",
		"WAYPOINT_CONFIG_DIR", "XDG_CONFIG_HOME",
		"ANTIGRAVITY_APP_DATA_DIR", "ANTIGRAVITY_APPDATA_DIR",
		"TMPDIR", "CLAUDE_CODE_TMPDIR", "GIT_DIR", "GIT_WORK_TREE":
		return true
	}
	return false
}

func lookupPathVars(name, home string, vars map[string][]string) ([]string, bool) {
	if vars != nil {
		if vs, ok := vars[name]; ok {
			return slices.DeleteFunc(slices.Clone(vs), func(v string) bool { return v == guardUnknownVal }), true
		}
	}
	if name == "HOME" {
		if home != "" {
			return []string{home}, true
		}
		return nil, false
	}
	if isKnownPathEnvName(name) {
		v := strings.TrimSpace(os.Getenv(name))
		if v != "" {
			return []string{v}, true
		}
	}
	return nil, false
}

func isShellVarStart(c byte) bool {
	return c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func isShellVarChar(c byte) bool {
	return isShellVarStart(c) || (c >= '0' && c <= '9')
}

func isShellSpecialVar(c byte) bool {
	return (c >= '0' && c <= '9') || strings.IndexByte("@*?#-$!", c) >= 0
}

// expandShellVarsOne expands raw once with a single value per tracked variable.
// When stripUnknown is true, unresolved $VAR, positional/special params ($9),
// command substitutions, and operator defaults/alternates are reduced to what
// bash can produce when unknown variables are unset or empty (WP-2182).
func expandShellVarsOne(raw, home string, vars map[string]string, stripUnknown bool, depth int, steps *int) (string, bool) {
	if depth > 4 || raw == "" || len(raw) > maxGuardVarVal {
		return raw, len(raw) <= maxGuardVarVal
	}
	if home != "" && (raw == "~" || strings.HasPrefix(raw, "~/")) {
		raw = home + raw[1:]
	}
	if stripUnknown {
		raw = strings.ReplaceAll(raw, subPlaceholder, "")
	}
	if !strings.Contains(raw, "$") {
		return raw, len(raw) <= maxGuardVarVal
	}
	lookup := func(name string) (string, bool) {
		if vars != nil {
			if v, ok := vars[name]; ok {
				return v, true
			}
		}
		if name == "HOME" {
			return home, home != ""
		}
		if isKnownPathEnvName(name) {
			v := strings.TrimSpace(os.Getenv(name))
			return v, v != ""
		}
		return "", false
	}
	lastClose := strings.LastIndexByte(raw, '}')
	var b strings.Builder
	writeStr := func(s string) bool {
		if b.Len()+len(s) > maxGuardVarVal {
			return false
		}
		b.WriteString(s)
		return true
	}
	for i := 0; i < len(raw); {
		*steps++
		if *steps > maxGuardExpandSteps {
			return raw, false
		}
		if raw[i] != '$' {
			if b.Len()+1 > maxGuardVarVal {
				return raw, false
			}
			b.WriteByte(raw[i])
			i++
			continue
		}
		if i+1 < len(raw) && raw[i+1] == '{' {
			end := -1
			if i+2 <= lastClose {
				nest := 1
				for j := i + 2; j <= lastClose; j++ {
					*steps++
					if *steps > maxGuardExpandSteps {
						return raw, false
					}
					switch {
					case raw[j] == '$' && j+1 <= lastClose && raw[j+1] == '{':
						nest++
						j++
					case raw[j] == '}':
						nest--
						if nest == 0 {
							end = j
						}
					}
					if end >= 0 {
						break
					}
				}
			}
			if end < 0 {
				if b.Len()+1 > maxGuardVarVal {
					return raw, false
				}
				b.WriteByte('$')
				i++
				continue
			}
			inner := raw[i+2 : end]
			k := 0
			if k < len(inner) && isShellVarStart(inner[k]) {
				k++
				for k < len(inner) && isShellVarChar(inner[k]) {
					k++
				}
			} else if k < len(inner) && isShellSpecialVar(inner[k]) {
				k = 1
			}
			name, rest := inner[:k], inner[k:]
			if name != "" {
				val, ok := lookup(name)
				switch {
				case rest == "":
					if ok {
						if !writeStr(val) {
							return raw, false
						}
						i = end + 1
						continue
					}
					if stripUnknown {
						i = end + 1
						continue
					}
				case strings.HasPrefix(rest, ":-") || strings.HasPrefix(rest, "-") ||
					strings.HasPrefix(rest, ":=") || strings.HasPrefix(rest, "="):
					colon := rest[0] == ':'
					def := rest[1:]
					if colon {
						def = rest[2:]
					}
					if ok && (!colon || val != "") {
						if !writeStr(val) {
							return raw, false
						}
						i = end + 1
						continue
					}
					if ok || isKnownPathEnvName(name) || stripUnknown {
						expDef, fit := expandShellVarsOne(def, home, vars, stripUnknown, depth+1, steps)
						if !fit || !writeStr(expDef) {
							return raw, false
						}
						i = end + 1
						continue
					}
				case strings.HasPrefix(rest, ":+") || strings.HasPrefix(rest, "+"):
					colon := rest[0] == ':'
					alt := rest[1:]
					if colon {
						alt = rest[2:]
					}
					if ok && (!colon || val != "") {
						expAlt, fit := expandShellVarsOne(alt, home, vars, stripUnknown, depth+1, steps)
						if !fit || !writeStr(expAlt) {
							return raw, false
						}
						i = end + 1
						continue
					}
					if ok {
						i = end + 1
						continue
					}
					if stripUnknown {
						expAlt, fit := expandShellVarsOne(alt, home, vars, stripUnknown, depth+1, steps)
						if !fit || !writeStr(expAlt) {
							return raw, false
						}
						i = end + 1
						continue
					}
				case strings.HasPrefix(rest, ":?") || strings.HasPrefix(rest, "?"):
					colon := rest[0] == ':'
					if ok && (!colon || val != "") {
						if !writeStr(val) {
							return raw, false
						}
						i = end + 1
						continue
					}
					if stripUnknown {
						i = end + 1
						continue
					}
				case strings.HasPrefix(rest, "%%") || strings.HasPrefix(rest, "%"):
					pat := strings.TrimLeft(rest, "%")
					if ok && !strings.ContainsAny(pat, "*?[") {
						trimmed := val
						if pat != "" {
							trimmed = strings.TrimSuffix(val, pat)
						}
						if !writeStr(trimmed) {
							return raw, false
						}
						i = end + 1
						continue
					}
					if stripUnknown {
						i = end + 1
						continue
					}
				case strings.HasPrefix(rest, "##") || strings.HasPrefix(rest, "#"):
					pat := strings.TrimLeft(rest, "#")
					if ok && !strings.ContainsAny(pat, "*?[") {
						trimmed := val
						if pat != "" {
							trimmed = strings.TrimPrefix(val, pat)
						}
						if !writeStr(trimmed) {
							return raw, false
						}
						i = end + 1
						continue
					}
					if stripUnknown {
						i = end + 1
						continue
					}
				}
			}
			if !writeStr(raw[i : end+1]) {
				return raw, false
			}
			i = end + 1
			continue
		}
		if i+1 < len(raw) && isShellVarStart(raw[i+1]) {
			j := i + 2
			for j < len(raw) && isShellVarChar(raw[j]) {
				j++
			}
			name := raw[i+1 : j]
			if val, ok := lookup(name); ok {
				if !writeStr(val) {
					return raw, false
				}
				i = j
				continue
			}
			if stripUnknown {
				i = j
				continue
			}
			if !writeStr(raw[i:j]) {
				return raw, false
			}
			i = j
			continue
		}
		if i+1 < len(raw) && isShellSpecialVar(raw[i+1]) {
			if stripUnknown {
				i += 2
				continue
			}
			if !writeStr(raw[i : i+2]) {
				return raw, false
			}
			i += 2
			continue
		}
		if b.Len()+1 > maxGuardVarVal {
			return raw, false
		}
		b.WriteByte('$')
		i++
	}
	return b.String(), true
}

// refersToVar reports whether raw expands name: $name or ${name…}.
func refersToVar(raw, name string) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '$' {
			continue
		}
		rest, braced := strings.CutPrefix(raw[i+1:], "{")
		if braced {
			rest = strings.TrimLeft(rest, "!#")
		}
		if after, ok := strings.CutPrefix(rest, name); ok && (after == "" || !isShellVarChar(after[0])) {
			return true
		}
	}
	return false
}

// tooManyCandidates reports whether the variables raw refers to combine into
// more values than expandShellVars returns.
func tooManyCandidates(raw string, vars map[string][]string) bool {
	n := 1
	for name, vs := range vars {
		if len(vs) > 1 && refersToVar(raw, name) {
			if n *= len(vs); n > maxGuardExpandPaths {
				return true
			}
		}
	}
	return false
}

// expandShellVars returns up to maxGuardExpandPaths candidate expansions of
// raw across multi-valued tracked variables in vars (from conditionals or for
// loops). It reports false when a candidate was left out or not fully
// expanded within the limits.
func expandShellVars(raw, home string, vars map[string][]string, stripUnknown bool) ([]string, bool) {
	if raw == "" || len(raw) > maxGuardVarVal {
		return []string{raw}, len(raw) <= maxGuardVarVal
	}
	// An unknown value is left out of the candidate's variables, so it
	// expands like any variable never assigned.
	set := func(m map[string]string, name, v string) {
		if v != guardUnknownVal {
			m[name] = v
		}
	}
	// Combine the values of the multi-valued variables raw refers to, in name
	// order so the same command always gets the same candidates.
	envs := []map[string]string{{}}
	allFit := true
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		vs := vars[name]
		if len(vs) == 0 {
			continue
		}
		if len(vs) == 1 || !refersToVar(raw, name) {
			for _, m := range envs {
				set(m, name, vs[0])
			}
			continue
		}
		var next []map[string]string
		for _, m := range envs {
			for _, v := range vs {
				if len(next) >= maxGuardExpandPaths {
					allFit = false
					break
				}
				cp := maps.Clone(m)
				set(cp, name, v)
				next = append(next, cp)
			}
		}
		envs = next
	}
	seen := make(map[string]bool, len(envs))
	var out []string
	for _, m := range envs {
		steps := 0
		exp, fit := expandShellVarsOne(raw, home, m, stripUnknown, 0, &steps)
		if !fit {
			allFit = false
		}
		if !seen[exp] {
			seen[exp] = true
			out = append(out, exp)
		}
	}
	return out, allFit
}

// protectedPathEnvVar checks whether an unexpanded write target still names a
// protected harness config or Waypoint state environment variable (WP-2182).
func protectedPathEnvVar(raw string) (string, string) {
	check := func(name string) (string, string) {
		switch name {
		case "CLAUDE_CONFIG_DIR", "CODEX_HOME",
			"WP_CLAUDE_SETTINGS", "WP_ANTIGRAVITY_HOOKS", "WP_GEMINI_SETTINGS", "WP_CODEX_HOOKS":
			return ruleGuard, "changing agent settings, hooks or skills"
		case "WAYPOINT_CONFIG_DIR":
			return ruleGuard, stateWhy
		}
		return "", ""
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '$' || i+1 >= len(raw) {
			continue
		}
		j := i + 1
		if raw[j] == '{' {
			j++
		}
		if j >= len(raw) || !isShellVarStart(raw[j]) {
			continue
		}
		k := j + 1
		for k < len(raw) && isShellVarChar(raw[k]) {
			k++
		}
		if rule, reason := check(raw[j:k]); rule != "" {
			return rule, reason
		}
	}
	return "", ""
}

// startsWithUnknownPrefixSlash reports whether exp begins with a plain
// unresolved expansion ($VAR/, ${VAR}/, or $(…)/) followed directly by '/'.
// Stripping such a prefix would falsely turn staged paths like "$STAGE/usr/bin"
// or "$(mktemp -d)/etc/app.conf" into absolute host paths.
func startsWithUnknownPrefixSlash(exp string) bool {
	if strings.HasPrefix(exp, subPlaceholder+"/") {
		return true
	}
	if !strings.HasPrefix(exp, "$") || len(exp) < 2 {
		return false
	}
	if exp[1] == '{' {
		closeIdx := strings.IndexByte(exp, '}')
		if closeIdx <= 2 || closeIdx+1 >= len(exp) || exp[closeIdx+1] != '/' {
			return false
		}
		name := exp[2:closeIdx]
		if !isShellVarStart(name[0]) {
			return false
		}
		for i := 1; i < len(name); i++ {
			if !isShellVarChar(name[i]) {
				return false
			}
		}
		return true
	}
	if isShellVarStart(exp[1]) {
		j := 2
		for j < len(exp) && isShellVarChar(exp[j]) {
			j++
		}
		return j < len(exp) && exp[j] == '/'
	}
	return false
}

// concreteDirPrefix resolves the leading path directory of raw before the
// first segment containing a shell expansion ($ or subPlaceholder).
func concreteDirPrefix(baseDir, raw string) string {
	slash := filepath.ToSlash(raw)
	abs := strings.HasPrefix(slash, "/")
	parts := strings.Split(slash, "/")
	var kept []string
	for _, seg := range parts {
		if strings.Contains(seg, "$") || strings.Contains(seg, subPlaceholder) {
			break
		}
		kept = append(kept, seg)
	}
	if abs {
		joined := "/" + strings.Join(kept, "/")
		return realPath(filepath.FromSlash(joined))
	}
	if len(kept) == 0 {
		return realPath(baseDir)
	}
	return realPath(filepath.Join(baseDir, filepath.FromSlash(strings.Join(kept, "/"))))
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
