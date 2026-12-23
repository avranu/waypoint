package main

import (
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// guardRepo is a repository found from a directory: its top-level and the git
// directory it shares with its worktrees.
type guardRepo struct {
	root   string
	common string
}

// findRepo is the repository dir is in, found by walking up to a .git or a
// bare/standalone git directory.
func findRepo(dir string) (guardRepo, bool) {
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		g := filepath.Join(d, ".git")
		if fi, err := os.Lstat(g); err == nil {
			if r, ok := repoAt(d, g, fi.IsDir()); ok {
				return r, true
			}
		}
		if filepath.Base(d) != ".git" {
			if r, ok := gitDirRepo(d); ok {
				return r, true
			}
		}
		if d == filepath.Dir(d) {
			return guardRepo{}, false
		}
	}
}

// gitDirRepo reports whether dir is itself a git directory (a bare repository,
// detached gitdir, or linked worktree gitdir) and returns its repository.
func gitDirRepo(dir string) (guardRepo, bool) {
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return guardRepo{}, false
	}
	head, err := os.Stat(filepath.Join(dir, "HEAD"))
	if err != nil || !head.Mode().IsRegular() {
		return guardRepo{}, false
	}
	hasCommon := false
	if obj, err := os.Stat(filepath.Join(dir, "objects")); err == nil && obj.IsDir() {
		hasCommon = true
	} else if cd, err := os.Stat(filepath.Join(dir, "commondir")); err == nil && cd.Mode().IsRegular() {
		hasCommon = true
	}
	if !hasCommon {
		return guardRepo{}, false
	}
	return repoAt(dir, dir, true)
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
	for _, f := range []string{"state.json", pauseFile, "guard_trips.json", "guard.log", "guard.log.1", "config.json"} {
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

// containsProtectedGuardPath reports whether p is equal to or an ancestor of
// any user-global protected harness config file or directory (such as $HOME,
// ~/.config, ~/.claude, ~/.gemini, ~/.codex, ~/.cursor, or /). Used for
// recursive/subtree directory operations (rm -r, cp -r, tar -x, unzip, mv,
// kustomize localize/cfg/fn) that can delete or overwrite nested protected
// paths beneath p without blocking single-file writes in $HOME.
func containsProtectedGuardPath(p string) bool {
	if p == "" {
		return false
	}
	p = filepath.Clean(p)
	contains := func(target string) bool {
		if target == "" {
			return false
		}
		c := filepath.Clean(target)
		if within(p, c) {
			return true
		}
		if r := realPath(c); r != c && within(p, r) {
			return true
		}
		return false
	}
	home, _ := os.UserHomeDir()
	addHome := func(h string) bool {
		if h == "" {
			return false
		}
		if contains(filepath.Join(h, ".claude.json")) ||
			contains(filepath.Join(h, ".claude")) ||
			contains(filepath.Join(h, ".cursor", "hooks.json")) ||
			contains(filepath.Join(h, ".config", "opencode")) {
			return true
		}
		geminiDir := filepath.Join(h, ".gemini")
		for _, sub := range []string{
			"settings.json", "mcp_config.json", "hooks", "plugins", "extensions", "policies",
			"antigravity", filepath.Join("config", "hooks.json"), filepath.Join("config", "settings.json"),
			filepath.Join("config", "hooks"),
		} {
			if contains(filepath.Join(geminiDir, sub)) {
				return true
			}
		}
		codexDir := filepath.Join(h, ".codex")
		if d := strings.TrimSpace(os.Getenv("CODEX_HOME")); d != "" {
			codexDir = filepath.Clean(d)
		}
		if contains(codexDir) {
			return true
		}
		return false
	}
	if home != "" {
		if addHome(home) {
			return true
		}
		if rh := realPath(home); rh != home && addHome(rh) {
			return true
		}
	}
	for _, envKey := range []string{
		"CLAUDE_CONFIG_DIR", "CODEX_HOME",
		"WP_CLAUDE_SETTINGS", "WP_ANTIGRAVITY_HOOKS", "WP_GEMINI_SETTINGS", "WP_CODEX_HOOKS",
	} {
		if v := strings.TrimSpace(os.Getenv(envKey)); v != "" && contains(v) {
			return true
		}
	}
	for _, a := range harness.All() {
		if cfg := a.ConfigPath(home, os.Getenv); cfg != "" && contains(cfg) {
			return true
		}
	}
	return false
}

// containsWaypointState reports whether p is equal to or an ancestor of
// Waypoint's config/state directory (e.g. ~/.config/waypoint, ~/.config, ~, /).
func containsWaypointState(p string) bool {
	if p == "" {
		return false
	}
	p = filepath.Clean(p)
	d, err := configDir()
	if err != nil || d == "" {
		return false
	}
	if abs, err := filepath.Abs(d); err == nil {
		d = abs
	}
	return within(p, filepath.Clean(d)) || within(p, realPath(d))
}

// containsHostPath reports whether p is equal to or an ancestor of a protected
// host system directory (e.g. /, /var, /etc, /usr, /opt, /var/lib).
func containsHostPath(p string) bool {
	if p == "" {
		return false
	}
	p = filepath.Clean(p)
	for _, d := range hostDirs {
		if within(p, d) {
			return true
		}
	}
	return false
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
	maxGuardTotalSteps  = 65536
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
			// Indirect expansion: ${!VAR} reads the variable named by VAR's value.
			if strings.HasPrefix(inner, "!") && isShellVarName(inner[1:]) {
				refName, refOK := lookup(inner[1:])
				if refOK && isShellVarName(refName) {
					if targetVal, targetOK := lookup(refName); targetOK {
						if !writeStr(targetVal) {
							return raw, false
						}
						i = end + 1
						continue
					}
					if stripUnknown {
						i = end + 1
						continue
					}
				} else if stripUnknown {
					i = end + 1
					continue
				}
			}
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
					longest := strings.HasPrefix(rest, "%%")
					rawPat := rest[1:]
					if longest {
						rawPat = rest[2:]
					}
					if ok {
						expPat, fit := expandShellVarsOne(rawPat, home, vars, stripUnknown, depth+1, steps)
						if !fit {
							return raw, false
						}
						trimmed, stepOK := shellStripSuffix(val, expPat, longest, steps)
						if !stepOK || !writeStr(trimmed) {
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
					longest := strings.HasPrefix(rest, "##")
					rawPat := rest[1:]
					if longest {
						rawPat = rest[2:]
					}
					if ok {
						expPat, fit := expandShellVarsOne(rawPat, home, vars, stripUnknown, depth+1, steps)
						if !fit {
							return raw, false
						}
						trimmed, stepOK := shellStripPrefix(val, expPat, longest, steps)
						if !stepOK || !writeStr(trimmed) {
							return raw, false
						}
						i = end + 1
						continue
					}
					if stripUnknown {
						i = end + 1
						continue
					}
				case strings.HasPrefix(rest, "/"):
					if ok {
						mode := shellReplaceFirst
						body := rest[1:]
						switch {
						case strings.HasPrefix(body, "/"):
							mode = shellReplaceAll
							body = body[1:]
						case strings.HasPrefix(body, "#"):
							mode = shellReplacePrefix
							body = body[1:]
						case strings.HasPrefix(body, "%"):
							mode = shellReplaceSuffix
							body = body[1:]
						}
						rawPat, rawRep := splitShellReplace(body)
						expPat, fit := expandShellVarsOne(rawPat, home, vars, stripUnknown, depth+1, steps)
						if !fit {
							return raw, false
						}
						expRep, fit := expandShellVarsOne(rawRep, home, vars, stripUnknown, depth+1, steps)
						if !fit {
							return raw, false
						}
						replaced, stepOK := shellReplace(val, expPat, expRep, mode, steps)
						if !stepOK || !writeStr(replaced) {
							return raw, false
						}
						i = end + 1
						continue
					}
					if stripUnknown {
						i = end + 1
						continue
					}
				case strings.HasPrefix(rest, ":") && len(rest) > 1 && strings.IndexByte("-=+?", rest[1]) < 0:
					if ok {
						offRaw, lenRaw, hasLen := splitShellColon(rest[1:])
						offExp, fit := expandShellVarsOne(offRaw, home, vars, stripUnknown, depth+1, steps)
						if !fit {
							return raw, false
						}
						off, offOK := parseShellSliceInt(offExp)
						ln, lenOK := 0, true
						if hasLen {
							lenExp, fit := expandShellVarsOne(lenRaw, home, vars, stripUnknown, depth+1, steps)
							if !fit {
								return raw, false
							}
							if strings.TrimSpace(lenExp) == "" {
								ln, lenOK = 0, true
							} else {
								ln, lenOK = parseShellSliceInt(lenExp)
							}
						}
						if offOK && lenOK {
							if !writeStr(shellSlice(val, off, ln, hasLen)) {
								return raw, false
							}
							i = end + 1
							continue
						}
						if stripUnknown {
							if !writeStr(val) {
								return raw, false
							}
							i = end + 1
							continue
						}
					} else if stripUnknown {
						i = end + 1
						continue
					}
				case strings.HasPrefix(rest, "^") || strings.HasPrefix(rest, ","):
					if ok {
						upper := rest[0] == '^'
						all := len(rest) > 1 && rest[1] == rest[0]
						rawPat := rest[1:]
						if all {
							rawPat = rest[2:]
						}
						expPat, fit := expandShellVarsOne(rawPat, home, vars, stripUnknown, depth+1, steps)
						if !fit {
							return raw, false
						}
						mod, stepOK := shellCaseMod(val, expPat, upper, all, steps)
						if !stepOK || !writeStr(mod) {
							return raw, false
						}
						i = end + 1
						continue
					}
					if stripUnknown {
						i = end + 1
						continue
					}
				case strings.HasPrefix(rest, "@") && len(rest) == 2:
					if ok {
						if out, handled := shellTransform(val, rest[1]); handled {
							if !writeStr(out) {
								return raw, false
							}
							i = end + 1
							continue
						}
						if stripUnknown {
							if !writeStr(val) {
								return raw, false
							}
							i = end + 1
							continue
						}
					} else if stripUnknown {
						i = end + 1
						continue
					}
				default:
					if stripUnknown {
						if ok {
							if !writeStr(val) {
								return raw, false
							}
						}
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

func isShellVarName(s string) bool {
	if s == "" || !isShellVarStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isShellVarChar(s[i]) {
			return false
		}
	}
	return true
}

type shellReplaceMode int

const (
	shellReplaceFirst shellReplaceMode = iota
	shellReplaceAll
	shellReplacePrefix
	shellReplaceSuffix
)

// splitShellReplace splits the body of ${VAR/pat/rep} at the first unescaped,
// unquoted '/' outside nested ${...}.
func splitShellReplace(body string) (pat, rep string) {
	nest := 0
	var quote byte
	for i := 0; i < len(body); i++ {
		c := body[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < len(body) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch {
		case c == '\\' && i+1 < len(body):
			i++
		case (c == '\'' || c == '"') && nest == 0:
			quote = c
		case c == '$' && i+1 < len(body) && body[i+1] == '{':
			nest++
			i++
		case c == '}' && nest > 0:
			nest--
		case c == '/' && nest == 0:
			return body[:i], body[i+1:]
		}
	}
	return body, ""
}

// splitShellColon splits the body of ${VAR:offset[:length]} at the first ':'
// outside nested ${...} and (...).
func splitShellColon(body string) (off, length string, hasLen bool) {
	brace, paren := 0, 0
	for i := 0; i < len(body); i++ {
		switch {
		case body[i] == '$' && i+1 < len(body) && body[i+1] == '{':
			brace++
			i++
		case body[i] == '}' && brace > 0:
			brace--
		case body[i] == '(':
			paren++
		case body[i] == ')' && paren > 0:
			paren--
		case body[i] == ':' && brace == 0 && paren == 0:
			return body[:i], body[i+1:], true
		}
	}
	return body, "", false
}

// parseShellSliceInt evaluates a constant bash integer arithmetic expression
// (decimal, 0-octal, 0x-hex, base#num, parentheses, unary +/-, and +-*/%).
func parseShellSliceInt(s string) (int, bool) {
	p := shellArithParser{s: s}
	v, ok := p.expr(0)
	if !ok {
		return 0, false
	}
	p.skipSpace()
	if p.i != len(p.s) {
		return 0, false
	}
	if v > math.MaxInt {
		v = math.MaxInt
	} else if v < math.MinInt {
		v = math.MinInt
	}
	return int(v), true
}

type shellArithParser struct {
	s string
	i int
}

func (p *shellArithParser) skipSpace() {
	for p.i < len(p.s) && (p.s[p.i] == ' ' || p.s[p.i] == '\t') {
		p.i++
	}
}

func (p *shellArithParser) expr(depth int) (int64, bool) {
	if depth > 16 {
		return 0, false
	}
	v, ok := p.term(depth)
	if !ok {
		return 0, false
	}
	for {
		p.skipSpace()
		if p.i >= len(p.s) || (p.s[p.i] != '+' && p.s[p.i] != '-') {
			return v, true
		}
		op := p.s[p.i]
		p.i++
		r, ok := p.term(depth)
		if !ok {
			return 0, false
		}
		if op == '+' {
			if (r > 0 && v > math.MaxInt64-r) || (r < 0 && v < math.MinInt64-r) {
				return 0, false
			}
			v += r
		} else {
			if (r < 0 && v > math.MaxInt64+r) || (r > 0 && v < math.MinInt64+r) {
				return 0, false
			}
			v -= r
		}
	}
}

func (p *shellArithParser) term(depth int) (int64, bool) {
	v, ok := p.unary(depth)
	if !ok {
		return 0, false
	}
	for {
		p.skipSpace()
		if p.i >= len(p.s) || (p.s[p.i] != '*' && p.s[p.i] != '/' && p.s[p.i] != '%') {
			return v, true
		}
		op := p.s[p.i]
		p.i++
		r, ok := p.unary(depth)
		if !ok {
			return 0, false
		}
		switch op {
		case '*':
			if v != 0 && r != 0 {
				if (v == math.MinInt64 && r == -1) || (r == math.MinInt64 && v == -1) {
					return 0, false
				}
				prod := v * r
				if prod/r != v {
					return 0, false
				}
				v = prod
			} else {
				v = 0
			}
		case '/':
			if r == 0 || (v == math.MinInt64 && r == -1) {
				return 0, false
			}
			v /= r
		case '%':
			if r == 0 || (v == math.MinInt64 && r == -1) {
				return 0, false
			}
			v %= r
		}
	}
}

func (p *shellArithParser) unary(depth int) (int64, bool) {
	if depth > 16 {
		return 0, false
	}
	p.skipSpace()
	if p.i >= len(p.s) {
		return 0, false
	}
	if p.s[p.i] == '+' {
		p.i++
		return p.unary(depth + 1)
	}
	if p.s[p.i] == '-' {
		p.i++
		v, ok := p.unary(depth + 1)
		if !ok || v == math.MinInt64 {
			return 0, false
		}
		return -v, true
	}
	if p.s[p.i] == '(' {
		p.i++
		v, ok := p.expr(depth + 1)
		if !ok {
			return 0, false
		}
		p.skipSpace()
		if p.i >= len(p.s) || p.s[p.i] != ')' {
			return 0, false
		}
		p.i++
		return v, true
	}
	start := p.i
	for p.i < len(p.s) && (isShellVarChar(p.s[p.i]) || p.s[p.i] == '#') {
		p.i++
	}
	tok := p.s[start:p.i]
	if tok == "" {
		return 0, false
	}
	if baseStr, digits, hasBase := strings.Cut(tok, "#"); hasBase {
		base, err := strconv.Atoi(baseStr)
		if err != nil || base < 2 || base > 36 || digits == "" {
			return 0, false
		}
		v, err := strconv.ParseInt(digits, base, 64)
		return v, err == nil
	}
	v, err := strconv.ParseInt(tok, 0, 64)
	return v, err == nil
}

func shellSlice(val string, off, length int, hasLen bool) string {
	runes := []rune(val)
	n := len(runes)
	if off < 0 {
		off = n + off
	}
	if off < 0 || off >= n {
		return ""
	}
	if !hasLen {
		return string(runes[off:])
	}
	var end int
	if length < 0 {
		end = n + length
	} else if length > n-off {
		end = n
	} else {
		end = off + length
	}
	if end <= off {
		return ""
	}
	return string(runes[off:end])
}

type shellGlobKind uint8

const (
	globLit shellGlobKind = iota
	globAny
	globStar
	globClass
)

type shellGlobTok struct {
	kind    shellGlobKind
	lit     rune
	neg     bool
	ranges  [][2]rune
	classes []string
}

func (t shellGlobTok) matches(r rune) bool {
	switch t.kind {
	case globAny:
		return true
	case globLit:
		return r == t.lit
	case globClass:
		hit := false
		for _, rg := range t.ranges {
			if r >= rg[0] && r <= rg[1] {
				hit = true
				break
			}
		}
		if !hit {
			for _, cls := range t.classes {
				if matchPOSIXClass(cls, r) {
					hit = true
					break
				}
			}
		}
		if t.neg {
			return !hit
		}
		return hit
	}
	return false
}

func matchPOSIXClass(name string, r rune) bool {
	switch name {
	case "alnum":
		return unicode.IsLetter(r) || unicode.IsDigit(r)
	case "alpha":
		return unicode.IsLetter(r)
	case "ascii":
		return r >= 0 && r <= 0x7f
	case "blank":
		return r == ' ' || r == '\t'
	case "cntrl":
		return unicode.IsControl(r)
	case "digit":
		return unicode.IsDigit(r)
	case "graph":
		return unicode.IsGraphic(r) && !unicode.IsSpace(r)
	case "lower":
		return unicode.IsLower(r)
	case "print":
		return unicode.IsPrint(r)
	case "punct":
		return unicode.IsPunct(r) || unicode.IsSymbol(r)
	case "space":
		return unicode.IsSpace(r)
	case "upper":
		return unicode.IsUpper(r)
	case "word":
		return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
	case "xdigit":
		return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
	}
	return false
}

func shellUnescapeLiteral(pat string) string {
	if !strings.ContainsAny(pat, `\'\"`) {
		return pat
	}
	var b strings.Builder
	b.Grow(len(pat))
	var quote byte
	for i := 0; i < len(pat); {
		c := pat[i]
		if quote != 0 {
			if c == '\\' && quote == '"' && i+1 < len(pat) {
				i++
				r, sz := utf8.DecodeRuneInString(pat[i:])
				b.WriteRune(r)
				i += sz
				continue
			}
			if c == quote {
				quote = 0
				i++
				continue
			}
			r, sz := utf8.DecodeRuneInString(pat[i:])
			b.WriteRune(r)
			i += sz
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			i++
			continue
		}
		if c == '\\' && i+1 < len(pat) {
			i++
		}
		r, sz := utf8.DecodeRuneInString(pat[i:])
		b.WriteRune(r)
		i += sz
	}
	return b.String()
}

func parseShellGlob(pat string, steps *int) ([]shellGlobTok, bool) {
	rs := []rune(pat)
	*steps += len(rs)
	if *steps > maxGuardExpandSteps {
		return nil, false
	}
	var toks []shellGlobTok
	var quote rune
	noClose := false
	for i := 0; i < len(rs); i++ {
		if quote != 0 {
			if rs[i] == '\\' && quote == '"' && i+1 < len(rs) {
				i++
				toks = append(toks, shellGlobTok{kind: globLit, lit: rs[i]})
				continue
			}
			if rs[i] == quote {
				quote = 0
				continue
			}
			toks = append(toks, shellGlobTok{kind: globLit, lit: rs[i]})
			continue
		}
		switch rs[i] {
		case '\'', '"':
			quote = rs[i]
		case '\\':
			if i+1 < len(rs) {
				i++
			}
			toks = append(toks, shellGlobTok{kind: globLit, lit: rs[i]})
		case '*':
			if len(toks) == 0 || toks[len(toks)-1].kind != globStar {
				toks = append(toks, shellGlobTok{kind: globStar})
			}
		case '?':
			toks = append(toks, shellGlobTok{kind: globAny})
		case '[':
			if noClose {
				toks = append(toks, shellGlobTok{kind: globLit, lit: '['})
				continue
			}
			j := i + 1
			neg := false
			if j < len(rs) && (rs[j] == '!' || rs[j] == '^') {
				neg = true
				j++
			}
			start := j
			var ranges [][2]rune
			var classes []string
			closed := false
			for j < len(rs) {
				*steps++
				if *steps > maxGuardExpandSteps {
					return nil, false
				}
				if rs[j] == ']' && j > start {
					closed = true
					break
				}
				if rs[j] == '[' && j+1 < len(rs) && rs[j+1] == ':' {
					k := j + 2
					for k+1 < len(rs) && (rs[k] != ':' || rs[k+1] != ']') {
						k++
					}
					if k+1 < len(rs) && rs[k] == ':' && rs[k+1] == ']' {
						classes = append(classes, string(rs[j+2:k]))
						j = k + 2
						continue
					}
				}
				lo := rs[j]
				if lo == '\\' && j+1 < len(rs) {
					j++
					lo = rs[j]
				}
				if j+2 < len(rs) && rs[j+1] == '-' && rs[j+2] != ']' {
					j += 2
					hi := rs[j]
					if hi == '\\' && j+1 < len(rs) {
						j++
						hi = rs[j]
					}
					ranges = append(ranges, [2]rune{lo, hi})
				} else {
					ranges = append(ranges, [2]rune{lo, lo})
				}
				j++
			}
			if closed {
				toks = append(toks, shellGlobTok{kind: globClass, neg: neg, ranges: ranges, classes: classes})
				i = j
			} else {
				// No closing ']' exists anywhere in rs[i+1:], so no later '[' can close either.
				noClose = true
				toks = append(toks, shellGlobTok{kind: globLit, lit: '['})
			}
		default:
			toks = append(toks, shellGlobTok{kind: globLit, lit: rs[i]})
		}
	}
	return toks, true
}

func globMatchPrefix(toks []shellGlobTok, s []rune, longest bool, steps *int) (int, bool, bool) {
	n := len(toks)
	cur := make([]bool, n+1)
	next := make([]bool, n+1)
	closeStars := func(st []bool) {
		for ti := 0; ti < n; ti++ {
			if st[ti] && toks[ti].kind == globStar {
				st[ti+1] = true
			}
		}
	}
	cur[0] = true
	closeStars(cur)
	best, matched := 0, cur[n]
	if matched && !longest {
		return 0, true, true
	}
	for k, r := range s {
		*steps++
		if *steps > maxGuardExpandSteps {
			return 0, false, false
		}
		clear(next)
		anyActive := false
		for ti := 0; ti < n; ti++ {
			if !cur[ti] {
				continue
			}
			if toks[ti].kind == globStar {
				next[ti] = true
				anyActive = true
			} else if toks[ti].matches(r) {
				next[ti+1] = true
				anyActive = true
			}
		}
		if !anyActive {
			break
		}
		closeStars(next)
		cur, next = next, cur
		if cur[n] {
			best, matched = k+1, true
			if !longest {
				return best, true, true
			}
		}
	}
	return best, matched, true
}

func reverseSlice[T any](in []T) []T {
	out := make([]T, len(in))
	for i, v := range in {
		out[len(in)-1-i] = v
	}
	return out
}

func shellGlobMatch(toks []shellGlobTok, s []rune, steps *int) (bool, bool) {
	ti, si := 0, 0
	starT, starS := -1, 0
	for si < len(s) {
		*steps++
		if *steps > maxGuardExpandSteps {
			return false, false
		}
		if ti < len(toks) && toks[ti].kind == globStar {
			starT = ti
			starS = si
			ti++
		} else if ti < len(toks) && toks[ti].matches(s[si]) {
			ti++
			si++
		} else if starT >= 0 {
			starS++
			si = starS
			ti = starT + 1
		} else {
			return false, true
		}
	}
	for ti < len(toks) && toks[ti].kind == globStar {
		ti++
	}
	return ti == len(toks), true
}

func shellStripPrefix(val, pat string, longest bool, steps *int) (string, bool) {
	if pat == "" {
		return val, true
	}
	if !strings.ContainsAny(pat, "*?[") {
		return strings.TrimPrefix(val, shellUnescapeLiteral(pat)), true
	}
	toks, ok := parseShellGlob(pat, steps)
	if !ok {
		return val, false
	}
	s := []rune(val)
	end, m, ok := globMatchPrefix(toks, s, longest, steps)
	if !ok {
		return val, false
	}
	if m {
		return string(s[end:]), true
	}
	return val, true
}

func shellStripSuffix(val, pat string, longest bool, steps *int) (string, bool) {
	if pat == "" {
		return val, true
	}
	if !strings.ContainsAny(pat, "*?[") {
		return strings.TrimSuffix(val, shellUnescapeLiteral(pat)), true
	}
	toks, ok := parseShellGlob(pat, steps)
	if !ok {
		return val, false
	}
	toks = reverseSlice(toks)
	s := []rune(val)
	revS := reverseSlice(s)
	n, m, ok := globMatchPrefix(toks, revS, longest, steps)
	if !ok {
		return val, false
	}
	if m {
		return string(s[:len(s)-n]), true
	}
	return val, true
}

// expandReplaceAmp expands unescaped '&' in a bash 5.2+ replacement string
// (patsub_replacement) to the matched text, honoring '\&' as a literal '&'.
func expandReplaceAmp(rep, matched string) (string, bool) {
	if !strings.Contains(rep, "&") {
		return rep, len(rep) <= maxGuardVarVal
	}
	var b strings.Builder
	for i := 0; i < len(rep); i++ {
		if rep[i] == '\\' && i+1 < len(rep) && (rep[i+1] == '&' || rep[i+1] == '\\') {
			i++
			if b.Len()+1 > maxGuardVarVal {
				return rep, false
			}
			b.WriteByte(rep[i])
			continue
		}
		if rep[i] == '&' {
			if b.Len()+len(matched) > maxGuardVarVal {
				return rep, false
			}
			b.WriteString(matched)
			continue
		}
		if b.Len()+1 > maxGuardVarVal {
			return rep, false
		}
		b.WriteByte(rep[i])
	}
	return b.String(), true
}

func shellReplace(val, pat, rep string, mode shellReplaceMode, steps *int) (string, bool) {
	if pat == "" {
		expRep, ok := expandReplaceAmp(rep, "")
		if !ok {
			return val, false
		}
		switch mode {
		case shellReplacePrefix:
			if len(expRep)+len(val) > maxGuardVarVal {
				return val, false
			}
			return expRep + val, true
		case shellReplaceSuffix:
			if len(val)+len(expRep) > maxGuardVarVal {
				return val, false
			}
			return val + expRep, true
		default:
			return val, true
		}
	}
	if !strings.ContainsAny(pat, "*?[") {
		lit := shellUnescapeLiteral(pat)
		if lit == "" {
			return val, true
		}
		expRep, ok := expandReplaceAmp(rep, lit)
		if !ok {
			return val, false
		}
		var out string
		switch mode {
		case shellReplacePrefix:
			if rest, ok := strings.CutPrefix(val, lit); ok {
				out = expRep + rest
			} else {
				return val, true
			}
		case shellReplaceSuffix:
			if rest, ok := strings.CutSuffix(val, lit); ok {
				out = rest + expRep
			} else {
				return val, true
			}
		case shellReplaceAll:
			if len(expRep) > len(lit) {
				cnt := strings.Count(val, lit)
				if len(val)+cnt*(len(expRep)-len(lit)) > maxGuardVarVal {
					return val, false
				}
			}
			out = strings.ReplaceAll(val, lit, expRep)
		default:
			out = strings.Replace(val, lit, expRep, 1)
		}
		return out, len(out) <= maxGuardVarVal
	}
	toks, ok := parseShellGlob(pat, steps)
	if !ok {
		return val, false
	}
	s := []rune(val)
	switch mode {
	case shellReplacePrefix:
		end, m, ok := globMatchPrefix(toks, s, true, steps)
		if !ok {
			return val, false
		}
		if m {
			expRep, ok := expandReplaceAmp(rep, string(s[:end]))
			if !ok {
				return val, false
			}
			out := expRep + string(s[end:])
			return out, len(out) <= maxGuardVarVal
		}
		return val, true
	case shellReplaceSuffix:
		revToks := reverseSlice(toks)
		revS := reverseSlice(s)
		n, m, ok := globMatchPrefix(revToks, revS, true, steps)
		if !ok {
			return val, false
		}
		if m {
			expRep, ok := expandReplaceAmp(rep, string(s[len(s)-n:]))
			if !ok {
				return val, false
			}
			out := string(s[:len(s)-n]) + expRep
			return out, len(out) <= maxGuardVarVal
		}
		return val, true
	}
	var b strings.Builder
	for pos := 0; pos <= len(s); {
		n, m, ok := globMatchPrefix(toks, s[pos:], true, steps)
		if !ok {
			return val, false
		}
		if m && (n > 0 || mode == shellReplaceFirst) {
			expRep, ok := expandReplaceAmp(rep, string(s[pos:pos+n]))
			if !ok || b.Len()+len(expRep) > maxGuardVarVal {
				return val, false
			}
			b.WriteString(expRep)
			if mode == shellReplaceFirst {
				rem := string(s[pos+n:])
				if b.Len()+len(rem) > maxGuardVarVal {
					return val, false
				}
				b.WriteString(rem)
				return b.String(), true
			}
			pos += n
			continue
		}
		// If the pattern starts with '*' and did not match at pos, it cannot
		// match any later suffix either.
		if !m && len(toks) > 0 && toks[0].kind == globStar {
			rem := string(s[pos:])
			if b.Len()+len(rem) > maxGuardVarVal {
				return val, false
			}
			b.WriteString(rem)
			return b.String(), true
		}
		if pos == len(s) {
			break
		}
		r := s[pos]
		if b.Len()+utf8.RuneLen(r) > maxGuardVarVal {
			return val, false
		}
		b.WriteRune(r)
		pos++
	}
	return b.String(), true
}

func shellCaseMod(val, pat string, upper, all bool, steps *int) (string, bool) {
	if val == "" {
		return "", true
	}
	conv := unicode.ToLower
	if upper {
		conv = unicode.ToUpper
	}
	if pat == "" {
		if all {
			if upper {
				return strings.ToUpper(val), true
			}
			return strings.ToLower(val), true
		}
		r, sz := utf8.DecodeRuneInString(val)
		return string(conv(r)) + val[sz:], true
	}
	toks, ok := parseShellGlob(pat, steps)
	if !ok {
		return val, false
	}
	var b strings.Builder
	b.Grow(len(val))
	for idx, r := range val {
		if all || idx == 0 {
			m, ok := shellGlobMatch(toks, []rune{r}, steps)
			if !ok {
				return val, false
			}
			if m {
				r = conv(r)
			}
		}
		b.WriteRune(r)
	}
	return b.String(), true
}

func shellTransform(val string, op byte) (string, bool) {
	switch op {
	case 'L':
		return strings.ToLower(val), true
	case 'U':
		return strings.ToUpper(val), true
	case 'u':
		if val == "" {
			return "", true
		}
		r, sz := utf8.DecodeRuneInString(val)
		return string(unicode.ToUpper(r)) + val[sz:], true
	case 'E':
		return decodeShellEscapes(val), true
	}
	return "", false
}

func decodeShellEscapes(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'e', 'E':
			b.WriteByte(0x1b)
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'v':
			b.WriteByte('\v')
		case '\\', '\'', '"', '?':
			b.WriteByte(s[i])
		case 'c':
			if i+1 < len(s) {
				i++
				ctrl := s[i] & 0x1f
				if ctrl == 0 {
					return b.String()
				}
				b.WriteByte(ctrl)
			} else {
				b.WriteString(`\c`)
			}
		case 'u', 'U':
			maxDigits := 4
			if s[i] == 'U' {
				maxDigits = 8
			}
			j := i + 1
			for j < len(s) && j < i+1+maxDigits && isHexDigit(s[j]) {
				j++
			}
			if j > i+1 {
				v, _ := strconv.ParseUint(s[i+1:j], 16, 32)
				if v == 0 {
					return b.String()
				}
				if v <= utf8.MaxRune {
					b.WriteRune(rune(v))
				}
				i = j - 1
			} else {
				b.WriteByte('\\')
				b.WriteByte(s[i])
			}
		case 'x':
			j := i + 1
			for j < len(s) && j < i+3 && isHexDigit(s[j]) {
				j++
			}
			if j > i+1 {
				v, _ := strconv.ParseUint(s[i+1:j], 16, 8)
				if v == 0 {
					return b.String()
				}
				b.WriteByte(byte(v))
				i = j - 1
			} else {
				b.WriteString(`\x`)
			}
		case '0', '1', '2', '3', '4', '5', '6', '7':
			j := i
			for j < len(s) && j < i+3 && s[j] >= '0' && s[j] <= '7' {
				j++
			}
			v, _ := strconv.ParseUint(s[i:j], 8, 8)
			if v == 0 {
				return b.String()
			}
			b.WriteByte(byte(v))
			i = j - 1
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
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
// loops), charging work against total when non-nil. It reports false when a
// candidate was left out or not fully expanded within the limits.
func expandShellVars(raw, home string, vars map[string][]string, stripUnknown bool, total *int) ([]string, bool) {
	if raw == "" || len(raw) > maxGuardVarVal {
		return []string{raw}, len(raw) <= maxGuardVarVal
	}
	if total != nil && *total > maxGuardTotalSteps {
		return []string{raw}, false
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
		if total != nil && *total > maxGuardTotalSteps {
			allFit = false
			break
		}
		steps := 0
		exp, fit := expandShellVarsOne(raw, home, m, stripUnknown, 0, &steps)
		if total != nil {
			*total += steps
			if *total > maxGuardTotalSteps {
				allFit = false
			}
		}
		if !fit {
			allFit = false
		}
		if !seen[exp] {
			seen[exp] = true
			out = append(out, exp)
		}
	}
	if len(out) == 0 {
		out = []string{raw}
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

// startsWithUnknownPrefixSlash reports whether exp begins with an unresolved
// expansion ($VAR/, ${VAR}/, ${VAR<transform>}/, ${!VAR}/, or $(…)/) followed
// directly by '/'. Stripping such a prefix would falsely turn staged paths like
// "$STAGE/usr/bin", "${DESTDIR%/}/etc/app.conf", or "$(mktemp -d)/etc/app.conf"
// into absolute host paths. Default/alternate operators (:-, -, :=, =, :+, +,
// :?, ?) stay excluded so "${X:-/etc}/hosts" is still checked.
func startsWithUnknownPrefixSlash(exp string) bool {
	if strings.HasPrefix(exp, subPlaceholder+"/") {
		return true
	}
	if !strings.HasPrefix(exp, "$") || len(exp) < 2 {
		return false
	}
	if exp[1] == '{' {
		closeIdx := -1
		nest := 1
		for j := 2; j < len(exp); j++ {
			switch {
			case exp[j] == '$' && j+1 < len(exp) && exp[j+1] == '{':
				nest++
				j++
			case exp[j] == '}':
				nest--
				if nest == 0 {
					closeIdx = j
				}
			}
			if closeIdx >= 0 {
				break
			}
		}
		if closeIdx <= 2 || closeIdx+1 >= len(exp) || exp[closeIdx+1] != '/' {
			return false
		}
		inner := exp[2:closeIdx]
		if strings.HasPrefix(inner, "!") {
			return isShellVarName(inner[1:])
		}
		if !isShellVarStart(inner[0]) {
			return false
		}
		k := 1
		for k < len(inner) && isShellVarChar(inner[k]) {
			k++
		}
		rest := inner[k:]
		if rest == "" {
			return true
		}
		switch rest[0] {
		case '%', '#', '/', '^', ',', '@':
			return true
		case ':':
			return len(rest) > 1 && strings.IndexByte("-=+?", rest[1]) < 0
		}
		return false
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
	// Antigravity agents write conversation plans/tasks/scratch under brain/ artifacts.
	agyRoots := []string{
		strings.TrimSpace(os.Getenv("ANTIGRAVITY_APP_DATA_DIR")),
		strings.TrimSpace(os.Getenv("ANTIGRAVITY_APPDATA_DIR")),
	}
	if s.home != "" {
		for _, sub := range []string{"antigravity", "antigravity-cli", "antigravity-ide"} {
			agyRoots = append(agyRoots, filepath.Join(s.home, ".gemini", sub))
		}
		// T3 Code hosts Antigravity ACP artifacts under ~/.t3/userdata/providers/antigravity/<id>/antigravity-acp/brain/.
		if rel, ok := strings.CutPrefix(p, realPath(filepath.Join(s.home, ".t3", "userdata", "providers", "antigravity"))+"/"); ok {
			parts := strings.Split(rel, "/")
			if len(parts) >= 4 && parts[0] != "" && parts[1] == "antigravity-acp" && parts[2] == "brain" {
				return true
			}
		}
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
