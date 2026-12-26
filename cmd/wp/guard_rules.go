package main

import (
	"maps"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Rule ids, as they appear in guard.log.
const (
	ruleRoot     = "root"
	ruleInstall  = "install"
	ruleWebCode  = "web-code"
	ruleDownload = "download"
	ruleRemote   = "remote"
	ruleHost     = "host"
	ruleGuard    = "guard"
	ruleRepo     = "repo"
	// A change sent to one of the repo's environments (WP-749).
	ruleEnvChange = "env-change"
	// A tool the person keeps from this model (WP-2808), in any session.
	ruleAccess = "tool-access"
)

// guardHit is a refused call.
type guardHit struct {
	rule   string
	reason string
	what   string
	ask    bool
	way    string
	text   string // the whole message, when it isn't the unattended guard's
}

func hit(rule, reason string, words ...string) *guardHit {
	return &guardHit{rule: rule, reason: reason, what: strings.Join(words, " ")}
}

// guardDirState holds the shell's working-directory tracking state (current
// directory, conditional alternate directories, OLDPWD candidates, and the
// pushd/popd directory stack below the current directory).
type guardDirState struct {
	dir         string
	altDirs     []string   // alternate possible working dirs after conditional compound groups
	dirOverflow bool       // conditional cd branches exceeded maxGuardAltDirs; relative paths fail closed
	lost        bool       // current working directory could not be determined
	oldDirs     []string   // candidate OLDPWD values for `cd -`
	oldKnown    bool       // true when oldDirs is complete (false for inherited/unknown OLDPWD)
	dirStack    [][]string // directory stack entries below cwd (DIRSTACK[1:]); each slot holds candidate dirs
	stackLost   bool       // directory stack has unknown entries or divergent conditional depth
}

// guard is one call's check. dir follows `cd`/`pushd`/`popd` through the
// command; lost is set once a directory change goes where the guard can't tell
// ($DIR, unknown OLDPWD/DIRSTACK).
type guard struct {
	site guardSite
	guardDirState
	condDepth     int // nesting depth inside conditional compound groups (if/case/while/for)
	server        string
	origin        func() string
	orig          *string
	installedDirs map[string]bool
	inherit       bool
	contained     bool
	pipeFetch     bool
	envHosts      func() []string
	open          []bool
	vars          map[string][]string
	argVars       map[string][]string
	hasArgVars    bool
	expandSteps   int
	foundSources  []foundSource // indexed find sources (1-based IDs in guardFoundToken)
	argFoundID    int           // 1-based foundSource ID for positional params ($@, $1, `for f; do`)
	pipeFinds     []int         // incoming piped find source IDs for the current command
	pipeScripts   []stdinScript // incoming stdin heredoc/here-string scripts for the current command
	subFinds      []int         // find source IDs emitted by c.Subs for the current command
	subFetched    bool          // a substitution of the current command emitted fetched output
	foundDepth    int           // recursion guard for nested foundSource resolution
	evaluating    bool          // inside a script the shell evaluates from text
	dynamicCmd    bool          // that script has a command word the guard can't read
	// access: judge only which tools the command uses, by the person's policy
	// (WP-2808), not the guard's own rules. accessLost: part of it couldn't be
	// read. carries counts what carriers were found to run.
	access     *toolAccess
	accessLost bool
	carries    int
	// fed: a command there is given words from elsewhere (xargs, parallel).
	fed bool
	// unattended is that policy when the guard's rules are judged: it may let
	// a model use SSH where the guard would not (remoteOK), in a command
	// typed as such.
	unattended *toolAccess
	typed      map[*guardCmd]bool
}

const (
	maxGuardAltDirs  = 8
	maxGuardDirStack = 16
)

func cloneDirStack(src [][]string) [][]string {
	if len(src) == 0 {
		return nil
	}
	dst := make([][]string, len(src))
	for i, slot := range src {
		if len(slot) > 0 {
			dst[i] = append([]string(nil), slot...)
		}
	}
	return dst
}

func (g *guard) saveDirState() guardDirState {
	return guardDirState{
		dir:         g.dir,
		altDirs:     append([]string(nil), g.altDirs...),
		dirOverflow: g.dirOverflow,
		lost:        g.lost,
		oldDirs:     append([]string(nil), g.oldDirs...),
		oldKnown:    g.oldKnown,
		dirStack:    cloneDirStack(g.dirStack),
		stackLost:   g.stackLost,
	}
}

func (g *guard) restoreDirState(s guardDirState) {
	g.guardDirState = guardDirState{
		dir:         s.dir,
		altDirs:     append([]string(nil), s.altDirs...),
		dirOverflow: s.dirOverflow,
		lost:        s.lost,
		oldDirs:     append([]string(nil), s.oldDirs...),
		oldKnown:    s.oldKnown,
		dirStack:    cloneDirStack(s.dirStack),
		stackLost:   s.stackLost,
	}
}

// mergeCondDirState merges the directory state reached inside a conditional
// branch back into the pre-branch state before: every reachable cwd, OLDPWD,
// and stack directory stays represented monotonically.
func (g *guard) mergeCondDirState(before guardDirState) {
	innerDirs := g.candidateDirs()
	innerLost, innerOverflow := g.lost, g.dirOverflow
	innerOldDirs, innerOldKnown := g.oldDirs, g.oldKnown
	innerStack, innerStackLost := g.dirStack, g.stackLost

	g.dir = before.dir
	g.altDirs = append([]string(nil), before.altDirs...)
	var over bool
	g.altDirs, over = appendUniqueDirs(g.altDirs, g.dir, innerDirs...)
	g.lost = before.lost || innerLost
	g.dirOverflow = before.dirOverflow || innerOverflow || over

	var oldOver bool
	g.oldDirs, oldOver = appendUniqueDirs(append([]string(nil), before.oldDirs...), "", innerOldDirs...)
	g.oldKnown = before.oldKnown && innerOldKnown && !oldOver

	if !before.stackLost && !innerStackLost && len(before.dirStack) == len(innerStack) {
		merged := make([][]string, len(before.dirStack))
		stackLost := false
		for i := range before.dirStack {
			if len(before.dirStack[i]) == 0 || len(innerStack[i]) == 0 {
				stackLost = true
			}
			var slotOver bool
			slot, slotOver := appendUniqueDirs(append([]string(nil), before.dirStack[i]...), "", innerStack[i]...)
			if slotOver {
				stackLost = true
			}
			merged[i] = slot
		}
		g.dirStack = merged
		g.stackLost = stackLost
		return
	}
	// Stack heights diverged across conditional branches: mark stackLost and
	// preserve every known directory from both stacks so any later popd/pushd
	// still keeps them in candidateDirs().
	var combined []string
	for _, slot := range before.dirStack {
		combined, _ = appendUniqueDirs(combined, "", slot...)
	}
	for _, slot := range innerStack {
		combined, _ = appendUniqueDirs(combined, "", slot...)
	}
	if len(combined) > 0 {
		g.dirStack = [][]string{combined}
	} else {
		g.dirStack = nil
	}
	g.stackLost = true
}

// foldKnownDirsOnLost marks the current working directory lost while folding
// any known OLDPWD and directory-stack candidates into altDirs so previously
// visited protected directories are never forgotten when tracking loses sync.
func (g *guard) foldKnownDirsOnLost(includeStack bool) {
	g.lost = true
	var over bool
	g.altDirs, over = appendUniqueDirs(g.altDirs, g.dir, g.oldDirs...)
	if over {
		g.dirOverflow = true
	}
	if includeStack {
		for _, slot := range g.dirStack {
			g.altDirs, over = appendUniqueDirs(g.altDirs, g.dir, slot...)
			if over {
				g.dirOverflow = true
			}
		}
	}
}

// appendUniqueDirs appends distinct non-empty directories != exclude up to
// maxGuardAltDirs. It reports overflow=true if any candidate had to be dropped
// so callers can fail closed rather than silently losing a branch directory.
func appendUniqueDirs(dst []string, exclude string, src ...string) ([]string, bool) {
	overflow := false
	for _, d := range src {
		if d == "" || d == exclude || slices.Contains(dst, d) {
			continue
		}
		if len(dst) >= maxGuardAltDirs {
			overflow = true
			continue
		}
		dst = append(dst, d)
	}
	return dst, overflow
}

func (g *guard) candidateDirs() []string {
	if len(g.altDirs) == 0 {
		return []string{g.dir}
	}
	out := make([]string, 0, 1+len(g.altDirs))
	out = append(out, g.dir)
	for _, d := range g.altDirs {
		if d != "" && d != g.dir && !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

func cloneDirSet(src map[string]bool) map[string]bool {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]bool, len(src))
	maps.Copy(dst, src)
	return dst
}

func mergeDirSet(dst, src map[string]bool) map[string]bool {
	if len(src) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[string]bool, len(src))
	}
	maps.Copy(dst, src)
	return dst
}

func (g *guard) hasInstalledDir(dir string) bool {
	for d := range g.installedDirs {
		if within(d, dir) {
			return true
		}
	}
	return false
}

func (g *guard) cmdVars() map[string][]string {
	if g.hasArgVars {
		return g.argVars
	}
	return g.vars
}

// walled are the rules a Contained sandbox enforces itself (PL7 §3): it has
// no root (NoNewPrivileges, no capabilities), sees no other repository and
// none of the host's files, writes only its workspace and its own /tmp, and
// reaches the network only through the session broker's allowlist, so an
// install, a download or a fetch gets only what the project's policy allows
// and lands inside the unit. The guard rule stays: the session's own hooks
// and settings, and what marks it unattended, are what keep the guard on.
// WebSearch stays refused: it runs at Anthropic, outside the broker.
var walled = map[string]bool{
	ruleRoot: true, ruleInstall: true, ruleWebCode: true, ruleDownload: true,
	ruleRemote: true, ruleHost: true, ruleRepo: true,
}

// keep drops a hit the sandbox's walls make moot, so the check goes on to
// what they don't cover.
func (g *guard) keep(h *guardHit) *guardHit {
	if g.access != nil && h != nil && h.rule != ruleAccess {
		return nil
	}
	if h != nil && g.contained && walled[h.rule] {
		return nil
	}
	return h
}

func (g *guard) originHost() string {
	if g.orig == nil {
		h := ""
		if g.origin != nil {
			h = g.origin()
		}
		g.orig = &h
	}
	return *g.orig
}

func isLoopbackIP(host string) bool {
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

// hostOK: a download from host is fine: this machine, the Waypoint server,
// or the host of the repo's origin.
func (g *guard) hostOK(host string) bool {
	host = strings.ToLower(strings.Trim(host, "[]"))
	switch {
	case host == "localhost", host == "0.0.0.0", strings.HasSuffix(host, ".localhost"), isLoopbackIP(host):
		return true
	case host == "":
		return false
	case host == g.server:
		return true
	}
	return host == g.originHost()
}

// bashHit checks a Bash command; nil lets it through.
func (g *guard) bashHit(command string) *guardHit {
	cmds := parseShell(command)
	if g.unattended != nil {
		g.typed = typedCommands(cmds)
	}
	return g.script(cmds, 0)
}

const guardMaxDepth = 5

func appendUniqueInts(dst []int, src ...int) []int {
	for _, v := range src {
		if v > 0 && !slices.Contains(dst, v) {
			dst = append(dst, v)
		}
	}
	return dst
}

// stdinScript is literal script text fed via a heredoc or here-string on fd 0
// (either on a simple command or on a compound-command trailer).
type stdinScript struct {
	text      string
	expands   bool
	isHeredoc bool
	overflow  bool
}

const maxStdinScripts = 8

func appendUniqueScripts(dst []stdinScript, src ...stdinScript) []stdinScript {
	for _, s := range src {
		if (s.text == "" && !s.overflow) || slices.Contains(dst, s) {
			continue
		}
		if len(dst) >= maxStdinScripts {
			if !dst[len(dst)-1].overflow {
				dst[len(dst)-1] = stdinScript{overflow: true}
			}
			continue
		}
		dst = append(dst, s)
	}
	return dst
}

func cmdStdinScripts(c *guardCmd) []stdinScript {
	var out []stdinScript
	if c.HasHeredoc && c.Heredoc != "" {
		out = append(out, stdinScript{text: c.Heredoc, expands: c.HeredocExpands, isHeredoc: true})
	}
	if c.RedirIn && len(c.HereStrings) > 0 {
		for _, hs := range c.HereStrings {
			if hs != "" {
				out = appendUniqueScripts(out, stdinScript{text: hs, expands: true, isHeredoc: false})
			}
		}
	}
	return out
}

// scriptOutput summarizes tainted stdout emitted by a script or command:
// whether it may contain downloaded web content, which find sources' paths it
// may have printed, and any literal stdin scripts it forwarded to stdout.
type scriptOutput struct {
	fetched bool
	finds   []int
	scripts []stdinScript
}

func (o *scriptOutput) merge(other scriptOutput) {
	if other.fetched {
		o.fetched = true
	}
	if len(other.finds) > 0 {
		o.finds = appendUniqueInts(o.finds, other.finds...)
	}
	if len(other.scripts) > 0 {
		o.scripts = appendUniqueScripts(o.scripts, other.scripts...)
	}
}

func hasOwnStdin(c *guardCmd) bool {
	return c.RedirIn || c.HasHeredoc
}

// silentBuiltins are builtins that produce no stdout even when given arguments
// referencing tainted variables.
var silentBuiltins = map[string]bool{
	"true": true, "false": true, ":": true,
	"cd": true, "pushd": true, "popd": true, "export": true, "unset": true,
	"local": true, "declare": true, "typeset": true, "readonly": true,
	"shift": true, "test": true, "[": true, "[[": true,
}

// stdinIgnoringCmds are builtins and utilities that never read standard input
// and therefore do not forward an incoming pipe or inherited stdin to stdout.
var stdinIgnoringCmds = map[string]bool{
	"echo": true, "printf": true, "true": true, "false": true, ":": true,
	"date": true, "pwd": true, "id": true, "uname": true, "whoami": true,
	"hostname": true, "basename": true, "dirname": true, "realpath": true,
	"readlink": true, "seq": true, "mktemp": true, "ls": true,
	"cd": true, "pushd": true, "popd": true, "export": true, "unset": true,
	"local": true, "declare": true, "typeset": true, "readonly": true,
	"shift": true, "test": true, "[": true, "[[": true,
}

func ignoresStdin(name string) bool { return stdinIgnoringCmds[name] }

// guardFetchMark is a sentinel stored in g.vars when a shell variable may
// hold downloaded web content (analogous to guardFoundToken for find paths).
const guardFetchMark = "__wp_fetched__"

func (g *guard) markFetchedVar(name string) {
	if name == "" {
		return
	}
	vs, ok := g.vars[name]
	if !ok {
		g.setVarValues(name, []string{guardFetchMark}, true)
		return
	}
	if !slices.Contains(vs, guardFetchMark) {
		g.vars[name] = append(slices.Clip(vs), guardFetchMark)
	}
}

func extractFoundTokens(s string) []int {
	if !strings.Contains(s, guardFoundPrefix) {
		return nil
	}
	var ids []int
	rest := s
	for {
		i := strings.Index(rest, guardFoundPrefix)
		if i < 0 {
			break
		}
		rest = rest[i+len(guardFoundPrefix):]
		num, after, ok := strings.Cut(rest, "__")
		if !ok {
			break
		}
		if id, err := strconv.Atoi(num); err == nil && id > 0 {
			ids = appendUniqueInts(ids, id)
		}
		rest = after
	}
	return ids
}

func (g *guard) wordsTaint(words []string) scriptOutput {
	var out scriptOutput
	vars := g.cmdVars()
	if len(vars) == 0 {
		return out
	}
	for _, w := range words {
		if !strings.Contains(w, "$") {
			continue
		}
		exps, _ := expandShellVars(w, g.site.home, vars, false, &g.expandSteps)
		for _, exp := range exps {
			if strings.Contains(exp, guardFetchMark) {
				out.fetched = true
			}
			if ids := extractFoundTokens(exp); len(ids) > 0 {
				out.finds = appendUniqueInts(out.finds, ids...)
			}
		}
	}
	return out
}

func mergeVars(a, b map[string][]string) map[string][]string {
	if len(a) == 0 {
		return cloneVars(b)
	}
	if len(b) == 0 {
		return cloneVars(a)
	}
	dst := cloneVars(a)
	for k, vs := range b {
		cur, exists := dst[k]
		if !exists {
			if len(dst) >= maxGuardVars {
				continue
			}
			cp := make([]string, len(vs))
			copy(cp, vs)
			dst[k] = cp
			continue
		}
		for _, v := range vs {
			if slices.Contains(cur, v) {
				continue
			}
			isSentinel := v == guardUnknownVal || v == guardFetchMark || strings.HasPrefix(v, guardFoundPrefix)
			if !isSentinel && len(cur) >= maxGuardVarValues {
				continue
			}
			cur = append(cur, v)
		}
		dst[k] = cur
	}
	return dst
}

// script checks a list of simple commands.
func (g *guard) script(cmds []*guardCmd, depth int) *guardHit {
	h, _ := g.scriptOut(cmds, depth, false, nil, nil)
	return h
}

// scriptOut checks cmds with optional incoming stdin fetch/find/script state
// and returns any guard hit along with the tainted stdout summary.
func (g *guard) scriptOut(cmds []*guardCmd, depth int, inFetch bool, inFinds []int, inScripts []stdinScript) (*guardHit, scriptOutput) {
	if depth > guardMaxDepth {
		if g.access != nil {
			g.accessLost = true
			return nil, scriptOutput{}
		}
		return hit(ruleGuard, "shell nesting too deep for the guard to read", "…"), scriptOutput{}
	}
	// Never inherit a caller's per-command argVars snapshot into a nested
	// script (such as `eval` executing parsed commands in the current shell).
	outerArgVars, outerHasArgVars := g.argVars, g.hasArgVars
	g.argVars, g.hasArgVars = nil, false
	defer func() {
		g.argVars, g.hasArgVars = outerArgVars, outerHasArgVars
	}()
	type groupFrame struct {
		group         *guardGroup
		isolated      bool
		conditional   bool
		dirState      guardDirState
		installedDirs map[string]bool
		vars          map[string][]string
		inFetched     bool
		outFetched    bool
		inFinds       []int
		outFinds      []int
		inScripts     []stdinScript
		outScripts    []stdinScript
	}
	var stack []groupFrame
	inGroup := func(cur, anc *guardGroup) bool {
		for p := cur; p != nil; p = p.Parent {
			if p == anc {
				return true
			}
		}
		return false
	}
	fetch := false
	var pipeFinds []int
	var pipeScripts []stdinScript
	var allOut scriptOutput
	var checkedSubs map[int]bool
	leaveGroups := func(target *guardGroup) (leftFetch bool, leftFinds []int, leftScripts []stdinScript) {
		for len(stack) > 0 && !inGroup(target, stack[len(stack)-1].group) {
			f := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if f.conditional {
				g.condDepth--
			}
			switch {
			case f.isolated:
				// Subshell, piped, detached, or function-definition groups
				// cannot mutate the outer shell's dir or variables. A normal
				// `( ... )` subshell's lockfile install still changes the
				// filesystem, so installedDirs carries out for it (WP-2689).
				g.restoreDirState(f.dirState)
				g.vars = f.vars
				if f.group.Subshell && !f.group.Detached && !f.group.Func {
					g.installedDirs = mergeDirSet(f.installedDirs, g.installedDirs)
				} else {
					g.installedDirs = f.installedDirs
				}
			case f.conditional:
				// Conditional/loop bodies (if, while, for, case) may or may
				// not execute and may contain multiple branches: keep the
				// outer dir primary while unioning every reached directory
				// (setting dirOverflow if capped) and preserving lost state,
				// union vars so neither path hides the other, and do not
				// trust conditional installs.
				g.mergeCondDirState(f.dirState)
				g.vars = mergeVars(f.vars, g.vars)
				g.installedDirs = f.installedDirs
			}
			// Any fetch, find, or script output inside a compound command writes
			// to the group's stdout, so `{ curl URL; true; } | sh` still pipes it.
			if f.outFetched {
				fetch = true
				leftFetch = true
				allOut.fetched = true
				if len(stack) > 0 {
					stack[len(stack)-1].outFetched = true
				}
			}
			if len(f.outFinds) > 0 {
				pipeFinds = appendUniqueInts(pipeFinds, f.outFinds...)
				leftFinds = appendUniqueInts(leftFinds, f.outFinds...)
				allOut.finds = appendUniqueInts(allOut.finds, f.outFinds...)
				if len(stack) > 0 {
					stack[len(stack)-1].outFinds = appendUniqueInts(stack[len(stack)-1].outFinds, f.outFinds...)
				}
			}
			if len(f.outScripts) > 0 {
				pipeScripts = appendUniqueScripts(pipeScripts, f.outScripts...)
				leftScripts = appendUniqueScripts(leftScripts, f.outScripts...)
				allOut.scripts = appendUniqueScripts(allOut.scripts, f.outScripts...)
				if len(stack) > 0 {
					stack[len(stack)-1].outScripts = appendUniqueScripts(stack[len(stack)-1].outScripts, f.outScripts...)
				}
			}
		}
		return leftFetch, leftFinds, leftScripts
	}
	defer func() { _, _, _ = leaveGroups(nil) }()

	var pipeInstalledDirs map[string]bool
	for i, c := range cmds {
		// Leave finished groups before applying the `;`/`||`/`&&`/`|` boundary,
		// and enter new groups after it so `;`/`||` resets installedDirs before
		// the new group's frame snapshots it (preventing stale resurrection).
		leftFetch, leftFinds, leftScripts := leaveGroups(c.Group)
		var top *guardGroup
		if len(stack) > 0 {
			top = stack[len(stack)-1].group
		}
		var toPush []*guardGroup
		if c.Group != top {
			for p := c.Group; p != nil && p != top; p = p.Parent {
				toPush = append(toPush, p)
			}
		}
		// If the outermost newly-entered group has PipeIn, the pipe feeds the
		// whole group even if a leading (( )) cleared c.PipeIn on this command.
		enteredByPipe := c.PipeIn || (len(toPush) > 0 && toPush[len(toPush)-1].PipeIn)
		var incomingFetch bool
		var incomingFinds []int
		var incomingScripts []stdinScript
		if enteredByPipe {
			incomingFetch = fetch
			incomingFinds = append([]int(nil), pipeFinds...)
			incomingScripts = append([]stdinScript(nil), pipeScripts...)
		}
		first := i == 0
		if !c.PipeIn {
			fetch = false
			pipeFinds = nil
			pipeScripts = nil
			if c.AndIn && len(pipeInstalledDirs) > 0 {
				g.installedDirs = mergeDirSet(g.installedDirs, pipeInstalledDirs)
			} else if !c.AndIn && (!g.inherit || !first) {
				g.installedDirs = nil
			}
			pipeInstalledDirs = nil
		} else {
			if len(g.installedDirs) > 0 {
				pipeInstalledDirs = mergeDirSet(pipeInstalledDirs, g.installedDirs)
			}
			g.installedDirs = nil
		}
		for j := len(toPush) - 1; j >= 0; j-- {
			grp := toPush[j]
			// Exact POSIX fd-0 inheritance for compound groups: a trailing
			// redirect overrides; otherwise PipeIn takes the pipe; otherwise
			// inherit from the enclosing group or script.
			var grpInFetch bool
			var grpInFinds []int
			var grpInScripts []stdinScript
			switch {
			case grp.PipeIn:
				grpInFetch = incomingFetch
				grpInFinds = appendUniqueInts(nil, incomingFinds...)
				grpInScripts = appendUniqueScripts(nil, incomingScripts...)
			case len(stack) > 0:
				parent := stack[len(stack)-1]
				grpInFetch = parent.inFetched
				grpInFinds = appendUniqueInts(nil, parent.inFinds...)
				grpInScripts = appendUniqueScripts(nil, parent.inScripts...)
			default:
				grpInFetch = inFetch
				grpInFinds = appendUniqueInts(nil, inFinds...)
				grpInScripts = appendUniqueScripts(nil, inScripts...)
			}
			// Check for a trailing input redirect, heredoc, or here-string on
			// this compound command (e.g. `while read -r f; do ...; done < <(find ...)`,
			// `{ sh; } < <(curl ...)`, `{ sh; } <<EOF`, `{ sh; } <<< '...'`).
			k := i + 1
			for k < len(cmds) && inGroup(cmds[k].Group, grp) {
				k++
			}
			if k < len(cmds) && !checkedSubs[k] && len(cmds[k].Words) == 0 && cmds[k].Group == grp.Parent &&
				hasOwnStdin(cmds[k]) {
				if checkedSubs == nil {
					checkedSubs = map[int]bool{}
				}
				checkedSubs[k] = true
				grpInFetch = false
				grpInFinds = nil
				grpInScripts = cmdStdinScripts(cmds[k])
				for idx, sub := range cmds[k].Subs {
					if cmds[k].SubKind(idx) == subOut {
						continue
					}
					h, out := g.childOut(sub, depth+1)
					if h != nil {
						return h, scriptOutput{}
					}
					if out.fetched {
						grpInFetch = true
					}
					grpInFinds = appendUniqueInts(grpInFinds, out.finds...)
					grpInScripts = appendUniqueScripts(grpInScripts, out.scripts...)
				}
				hsTaint := g.wordsTaint(cmds[k].HereStrings)
				if cmds[k].HeredocExpands && cmds[k].Heredoc != "" {
					hsTaint.merge(g.wordsTaint([]string{cmds[k].Heredoc}))
				}
				if hsTaint.fetched {
					grpInFetch = true
				}
				grpInFinds = appendUniqueInts(grpInFinds, hsTaint.finds...)
			}
			frame := groupFrame{
				group:       grp,
				isolated:    grp.Subshell || grp.PipeIn || grp.PipeOut || grp.Detached || grp.Func,
				conditional: grp.Conditional,
				inFetched:   grpInFetch,
				inFinds:     grpInFinds,
				inScripts:   grpInScripts,
			}
			if frame.isolated || frame.conditional {
				frame.dirState = g.saveDirState()
				frame.installedDirs = cloneDirSet(g.installedDirs)
				frame.vars = cloneVars(g.vars)
			}
			if frame.conditional {
				g.condDepth++
			}
			stack = append(stack, frame)
		}
		// Exact POSIX fd-0 inheritance for this simple command: own stdin
		// redirect/heredoc overrides; else incoming pipe directly into this
		// command (not into a newly-entered enclosing group, whose frame
		// already accounted for the pipe and any trailing group redirect);
		// else enclosing group or script stdin.
		ownStdin := hasOwnStdin(c)
		var inheritedFetch bool
		var inheritedFinds []int
		var inheritedScripts []stdinScript
		switch {
		case c.PipeIn && len(toPush) == 0:
			inheritedFetch = fetch
			inheritedFinds = appendUniqueInts(nil, pipeFinds...)
			inheritedScripts = appendUniqueScripts(nil, pipeScripts...)
		case len(stack) > 0:
			inheritedFetch = stack[len(stack)-1].inFetched
			inheritedFinds = appendUniqueInts(nil, stack[len(stack)-1].inFinds...)
			inheritedScripts = appendUniqueScripts(nil, stack[len(stack)-1].inScripts...)
		default:
			inheritedFetch = inFetch
			inheritedFinds = appendUniqueInts(nil, inFinds...)
			inheritedScripts = appendUniqueScripts(nil, inScripts...)
		}
		var baseInFetch bool
		var baseInFinds []int
		var baseInScripts []stdinScript
		if !ownStdin {
			baseInFetch = inheritedFetch
			baseInFinds = inheritedFinds
			baseInScripts = inheritedScripts
		}
		var subFetched, heredocFetched bool
		var subFinds, heredocFinds []int
		var subScripts []stdinScript
		if !checkedSubs[i] {
			for idx, sub := range c.Subs {
				kind := c.SubKind(idx)
				if kind == subOut {
					continue
				}
				subInFetch, subInFinds, subInScripts := baseInFetch, baseInFinds, baseInScripts
				if kind == subHeredoc {
					subInFetch, subInFinds, subInScripts = inheritedFetch, inheritedFinds, inheritedScripts
				}
				h, out := g.childIn(sub, depth+1, subInFetch, subInFinds, subInScripts)
				if h != nil {
					return h, scriptOutput{}
				}
				if kind == subHeredoc {
					if out.fetched {
						heredocFetched = true
					}
					heredocFinds = appendUniqueInts(heredocFinds, out.finds...)
				} else {
					if out.fetched {
						subFetched = true
					}
					subFinds = appendUniqueInts(subFinds, out.finds...)
					subScripts = appendUniqueScripts(subScripts, out.scripts...)
				}
			}
		}
		// Tainted variables referenced in here-strings (<<< "$S") or expanding
		// heredocs (<<EOF\n$S\nEOF) also feed stdin.
		stdinVarTaint := g.wordsTaint(c.HereStrings)
		if c.HeredocExpands && c.Heredoc != "" {
			stdinVarTaint.merge(g.wordsTaint([]string{c.Heredoc}))
		}
		// A redirect or expanding heredoc may feed stdin a download:
		// sh < <(curl …), sh <<< "$(curl …)", sh <<< "$S", sh <<EOF\n$(curl …)\nEOF.
		stdinFetch := (c.RedirIn && subFetched) || heredocFetched || stdinVarTaint.fetched
		activeFetch := baseInFetch || stdinFetch
		allSubFinds := appendUniqueInts(append([]int(nil), subFinds...), heredocFinds...)
		allSubFinds = appendUniqueInts(allSubFinds, stdinVarTaint.finds...)
		activeFinds := append([]int(nil), baseInFinds...)
		if c.RedirIn && len(subFinds) > 0 {
			activeFinds = appendUniqueInts(activeFinds, subFinds...)
		}
		if len(heredocFinds) > 0 {
			activeFinds = appendUniqueInts(activeFinds, heredocFinds...)
		}
		if len(stdinVarTaint.finds) > 0 {
			activeFinds = appendUniqueInts(activeFinds, stdinVarTaint.finds...)
		}
		activeScripts := appendUniqueScripts(nil, baseInScripts...)
		if ownStdin {
			activeScripts = appendUniqueScripts(activeScripts, cmdStdinScripts(c)...)
			if c.RedirIn && len(subScripts) > 0 {
				activeScripts = appendUniqueScripts(activeScripts, subScripts...)
			}
		}
		// xargs -a <(find …) reads paths from its argument file.
		if len(subFinds) > 0 && slices.ContainsFunc(c.Words, func(w string) bool { return path.Base(w) == "xargs" }) {
			activeFinds = appendUniqueInts(activeFinds, subFinds...)
		}
		// Standalone piped or detached commands run in their own subshell and
		// cannot mutate the enclosing shell's variables. Piped compound groups
		// are already scoped by frame.isolated so assignments inside them stay
		// visible within the group and are restored when the group closes.
		inSubshell := c.Detached || (c.PipeIn && len(toPush) == 0) ||
			(i+1 < len(cmds) && cmds[i+1].PipeIn && (c.Group == nil || inGroup(cmds[i+1].Group, c.Group)))
		prevSubFinds, prevSubFetched := g.subFinds, g.subFetched
		g.subFinds = allSubFinds
		g.subFetched = subFetched || heredocFetched
		// Pure shell assignments (including NAME+=val) apply after evaluating
		// redirects on the same command, and union with prior values so
		// conditional/branch overwrites never hide an earlier target (WP-2182).
		if len(c.Words) > 0 && allShellAssigns(c.Words) {
			if h := g.writes(c, "", nil); h != nil {
				g.subFinds, g.subFetched = prevSubFinds, prevSubFetched
				return h, scriptOutput{}
			}
			for _, w := range c.Words {
				if isAssignment(w) {
					if h := g.keep(g.assignHit(w)); h != nil {
						g.subFinds, g.subFetched = prevSubFinds, prevSubFetched
						return h, scriptOutput{}
					}
				}
			}
			if !inSubshell {
				g.recordAssigns(c.Words, true)
			}
			if h := g.writes(c, "", nil); h != nil {
				g.subFinds, g.subFetched = prevSubFinds, prevSubFetched
				return h, scriptOutput{}
			}
			for idx, sub := range c.Subs {
				if c.SubKind(idx) != subOut {
					continue
				}
				if h, _ := g.childIn(sub, depth+1, subFetched || heredocFetched, allSubFinds, nil); h != nil {
					g.subFinds, g.subFetched = prevSubFinds, prevSubFetched
					return h, scriptOutput{}
				}
			}
			fetch = false
			pipeFinds = nil
			pipeScripts = nil
			g.subFinds, g.subFetched = prevSubFinds, prevSubFetched
			continue
		}
		dirBefore := g.saveDirState()
		rest, restOpen, assigns, extraScripts, envChdirs, inChild, h := g.unwrap(c.Words, c.Open)
		if h != nil {
			g.subFinds, g.subFetched = prevSubFinds, prevSubFetched
			return h, scriptOutput{}
		}
		var name string
		var args []string
		if len(rest) > 0 {
			name, args = path.Base(rest[0]), rest[1:]
		}
		// Capture variable-carried taint on the command name and arguments
		// using outer variables before prefix assignments take effect.
		var nameTaint, argTaint scriptOutput
		if len(rest) > 0 {
			nameTaint = g.wordsTaint(rest[:1])
			argTaint = g.wordsTaint(args)
		}
		if isFetcher(name) && g.access == nil {
			for _, w := range assigns {
				if h := fetchHomeHit(w); h != nil {
					g.subFinds, g.subFetched = prevSubFinds, prevSubFetched
					return h, scriptOutput{}
				}
			}
		}
		// POSIX shells open a command's own redirections in the outer shell's
		// working directory before any `env -C DIR` child wrapper changes
		// directory for the wrapped program. Check redirections in dirBefore,
		// then apply env -C targets for the wrapped command's arguments/body.
		cForSimple := c
		if len(envChdirs) > 0 {
			if len(c.Redirs) > 0 {
				if g.access != nil {
					for _, r := range c.Redirs {
						if g.namesPolicy(r) {
							g.subFinds, g.subFetched = prevSubFinds, prevSubFetched
							return accessTamper("> " + r), scriptOutput{}
						}
					}
				} else if h := g.checkWriteTargets(directTargets(c.Redirs)); h != nil {
					g.subFinds, g.subFetched = prevSubFinds, prevSubFetched
					return h, scriptOutput{}
				}
				cNoRedirs := *c
				cNoRedirs.Redirs = nil
				cForSimple = &cNoRedirs
			}
			for _, d := range envChdirs {
				g.chdirLiteral(d)
			}
		}
		// In bash, a command's own redirects and arguments expand with the
		// outer shell's variables before per-command prefix assignments take
		// effect in the child environment (e.g. D=/etc; D=/tmp cp a $D/hosts
		// expands $D to /etc, while D=/etc bash -c 'echo x > $D/hosts' sees
		// D=/etc inside the child shell).
		if len(assigns) > 0 {
			if h := g.writes(cForSimple, name, args); h != nil {
				g.restoreDirState(dirBefore)
				g.subFinds, g.subFetched = prevSubFinds, prevSubFetched
				return h, scriptOutput{}
			}
		}
		var savedVars map[string][]string
		prevArgVars, prevHasArgVars := g.argVars, g.hasArgVars
		scopedAssigns := len(rest) > 0 && len(assigns) > 0
		evalScoped := scopedAssigns && name == "eval"
		if scopedAssigns {
			savedVars = cloneVars(g.vars)
			if evalScoped {
				// eval runs in the current shell: double-quoted args expand
				// with outer vars while single-quoted args see the prefix
				// assignments, so union both sets and keep eval's mutations.
				g.recordAssigns(assigns, true)
			} else {
				g.argVars, g.hasArgVars = savedVars, true
				g.recordAssigns(assigns, false)
			}
		} else if len(rest) == 0 && len(assigns) > 0 && !inSubshell {
			g.recordAssigns(assigns, true)
		}
		if scopedAssigns {
			if h = g.keep(g.gitConfigEnvHit()); h != nil {
				g.restoreDirState(dirBefore)
				g.vars = savedVars
				g.argVars, g.hasArgVars = prevArgVars, prevHasArgVars
				g.subFinds, g.subFetched = prevSubFinds, prevSubFetched
				return h, scriptOutput{}
			}
		}
		prev := g.open
		if len(args) > 0 && len(restOpen) == len(rest) {
			g.open = restOpen[1:]
		} else {
			g.open = nil
		}
		prevPipeFetch := g.pipeFetch
		prevPipeFinds := g.pipeFinds
		prevPipeScripts := g.pipeScripts
		g.pipeFetch = activeFetch
		g.pipeFinds = activeFinds
		g.pipeScripts = activeScripts
		var simpleOut scriptOutput
		ranBody := false
		for _, sh := range extraScripts {
			var shOut scriptOutput
			h, shOut = g.wpShellHit("wp", sh, depth)
			simpleOut.merge(shOut)
			if h != nil {
				break
			}
		}
		if h == nil {
			var out scriptOutput
			h, out, ranBody = g.simple(cForSimple, name, args, depth)
			simpleOut.merge(out)
		}
		g.pipeFetch = prevPipeFetch
		g.pipeFinds = prevPipeFinds
		g.pipeScripts = prevPipeScripts
		g.open = prev
		g.subFinds, g.subFetched = prevSubFinds, prevSubFetched
		if inChild || inSubshell {
			g.restoreDirState(dirBefore)
		}
		if scopedAssigns {
			if !evalScoped || inChild || inSubshell {
				g.vars = savedVars
			}
			g.argVars, g.hasArgVars = prevArgVars, prevHasArgVars
		}
		// After the restore: builtins like `IFS= read -r D` and `printf -v B`
		// mutate outer shell variables without a tracked `NAME=val` assignment.
		if !inChild && !inSubshell {
			readFinds := activeFinds
			readFetched := activeFetch
			if ownStdin {
				readFinds = allSubFinds
				readFetched = stdinFetch
			}
			g.recordVarMutations(name, args, readFinds, readFetched, argTaint, subFetched || heredocFetched, allSubFinds)
		}
		// After the restores: this runs the whole command again, wrappers and
		// prefix assignments included, with the command word filled in.
		if h == nil {
			var out scriptOutput
			h, out = g.evaluatedCmd(c, rest, depth, inSubshell, activeFetch, activeFinds, activeScripts)
			simpleOut.merge(out)
		}
		if h != nil {
			return h, scriptOutput{}
		}
		if g.expandSteps > maxGuardTotalSteps {
			return hit(ruleGuard, "too much shell expansion for the guard to read", name), scriptOutput{}
		}
		if (strings.Contains(name, subPlaceholder) && (subFetched || heredocFetched)) || nameTaint.fetched {
			if h := g.keep(hit(ruleWebCode, "running code downloaded from the web", name)); h != nil {
				return h, scriptOutput{}
			}
		}
		if activeFetch && readsStdinAsCode(name, args) {
			if h := g.keep(hit(ruleWebCode, "running code downloaded from the web", "… |", name)); h != nil {
				return h, scriptOutput{}
			}
		}
		// The roots last the whole pipeline (and any piped compound group):
		// a command between find and xargs may hand the paths on. Checked
		// before this command's own roots join.
		if len(activeFinds) > 0 && usesXargs(c.Words, name) {
			for _, id := range activeFinds {
				if h := g.onFound(xargsWords(c.Words, rest, id), nil, id, depth+1); h != nil {
					return h, scriptOutput{}
				}
			}
		}
		// Compute what this command's stdout may carry: fetched content, find
		// paths, and/or forwarded stdin scripts. Trailing redirects after a
		// closed compound group (empty Words, e.g. `{ curl …; } > >(sh)`)
		// carry what the group emitted.
		var cmdOut scriptOutput
		if len(c.Words) == 0 {
			if checkedSubs[i] {
				cmdOut.fetched = leftFetch
				cmdOut.finds = append([]int(nil), leftFinds...)
				cmdOut.scripts = append([]stdinScript(nil), leftScripts...)
			} else {
				cmdOut.fetched = leftFetch || subFetched || heredocFetched || stdinVarTaint.fetched
				cmdOut.finds = appendUniqueInts(append([]int(nil), leftFinds...), allSubFinds...)
				cmdOut.scripts = appendUniqueScripts(append([]stdinScript(nil), leftScripts...), activeScripts...)
			}
		} else {
			readsPipe := !ranBody && (usesXargs(c.Words, name) || !ignoresStdin(name))
			cmdOut.fetched = isFetcher(name) || simpleOut.fetched || subFetched || heredocFetched || (activeFetch && readsPipe)
			cmdOut.merge(simpleOut)
			if !ranBody && !silentBuiltins[name] {
				cmdOut.merge(argTaint)
			}
			if len(allSubFinds) > 0 {
				cmdOut.finds = appendUniqueInts(cmdOut.finds, allSubFinds...)
			}
			if len(activeFinds) > 0 && readsPipe {
				cmdOut.finds = appendUniqueInts(cmdOut.finds, activeFinds...)
			}
			if len(activeScripts) > 0 && readsPipe {
				cmdOut.scripts = appendUniqueScripts(cmdOut.scripts, activeScripts...)
			}
			if name == "find" {
				roots, exprIdx := findRoots(args)
				if id := g.addFoundSource(roots, findHasFilter(args, exprIdx)); id > 0 {
					cmdOut.finds = appendUniqueInts(cmdOut.finds, id)
				}
			}
		}
		// Output process substitutions `>(cmd)` receive this command's output
		// on their stdin (e.g. `curl … | tee >(sh)`, `curl … > >(sh)`).
		for idx, sub := range c.Subs {
			if c.SubKind(idx) != subOut {
				continue
			}
			if h, _ := g.childIn(sub, depth+1, cmdOut.fetched, cmdOut.finds, cmdOut.scripts); h != nil {
				return h, scriptOutput{}
			}
		}
		if cmdOut.fetched {
			fetch = true
			allOut.fetched = true
			if len(stack) > 0 {
				stack[len(stack)-1].outFetched = true
			}
		} else {
			fetch = false
		}
		if len(cmdOut.finds) > 0 {
			pipeFinds = append([]int(nil), cmdOut.finds...)
			allOut.finds = appendUniqueInts(allOut.finds, cmdOut.finds...)
			if len(stack) > 0 {
				stack[len(stack)-1].outFinds = appendUniqueInts(stack[len(stack)-1].outFinds, cmdOut.finds...)
			}
		} else {
			pipeFinds = nil
		}
		if len(cmdOut.scripts) > 0 {
			pipeScripts = append([]stdinScript(nil), cmdOut.scripts...)
			allOut.scripts = appendUniqueScripts(allOut.scripts, cmdOut.scripts...)
			if len(stack) > 0 {
				stack[len(stack)-1].outScripts = appendUniqueScripts(stack[len(stack)-1].outScripts, cmdOut.scripts...)
			}
		} else {
			pipeScripts = nil
		}
	}
	return nil, allOut
}

func cloneVars(src map[string][]string) map[string][]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string][]string, len(src))
	for k, vs := range src {
		cp := make([]string, len(vs))
		copy(cp, vs)
		dst[k] = cp
	}
	return dst
}

// child checks commands a child shell runs ($( ), bash -c, a heredoc
// script, find -exec): its cd, variables and installs don't carry back to this one.
func (g *guard) child(cmds []*guardCmd, depth int) *guardHit {
	h, _ := g.childIn(cmds, depth, false, nil, nil)
	return h
}

func (g *guard) childOut(cmds []*guardCmd, depth int) (*guardHit, scriptOutput) {
	return g.childIn(cmds, depth, false, nil, nil)
}

func (g *guard) childIn(cmds []*guardCmd, depth int, inFetch bool, inFinds []int, inScripts []stdinScript) (*guardHit, scriptOutput) {
	dirState := g.saveDirState()
	condDepth := g.condDepth
	installedDirs := cloneDirSet(g.installedDirs)
	inherit, pipeFetch := g.inherit, g.pipeFetch
	pipeFinds, pipeScripts, subFinds, subFetched := g.pipeFinds, g.pipeScripts, g.subFinds, g.subFetched
	savedVars := cloneVars(g.vars)
	argVars, hasArgVars := g.argVars, g.hasArgVars
	g.restoreDirState(dirState)
	g.condDepth = 0
	g.installedDirs = cloneDirSet(g.installedDirs)
	g.inherit = true
	g.pipeFetch = false
	g.pipeFinds = nil
	g.pipeScripts = nil
	g.subFinds = nil
	g.subFetched = false
	g.argVars, g.hasArgVars = nil, false
	defer func() {
		g.restoreDirState(dirState)
		g.condDepth = condDepth
		g.installedDirs, g.inherit, g.pipeFetch = installedDirs, inherit, pipeFetch
		g.pipeFinds, g.pipeScripts, g.subFinds, g.subFetched = pipeFinds, pipeScripts, subFinds, subFetched
		g.vars = savedVars
		g.argVars, g.hasArgVars = argVars, hasArgVars
	}()
	return g.scriptOut(cmds, depth, inFetch, inFinds, inScripts)
}

func (g *guard) expandPaths(raw string, stripUnknown bool) []string {
	exps, _ := expandShellVars(raw, g.site.home, g.vars, stripUnknown, &g.expandSteps)
	return exps
}

func allShellAssigns(words []string) bool {
	for _, w := range words {
		if !reShellAssign.MatchString(w) {
			return false
		}
	}
	return len(words) > 0
}

func (g *guard) setVarValues(name string, vals []string, merge bool) {
	if name == "" {
		return
	}
	if len(vals) == 0 {
		if !merge {
			delete(g.vars, name)
		}
		return
	}
	if g.vars == nil {
		g.vars = map[string][]string{}
	}
	if _, exists := g.vars[name]; !exists && len(g.vars) >= maxGuardVars {
		return
	}
	var next []string
	if merge {
		next = append(next, g.vars[name]...)
	}
	for _, v := range vals {
		if len(v) > maxGuardVarVal {
			continue
		}
		if !slices.Contains(next, v) {
			if len(next) >= maxGuardVarValues {
				break
			}
			next = append(next, v)
		}
	}
	if len(next) == 0 {
		delete(g.vars, name)
		return
	}
	g.vars[name] = next
}

// markUnknown records that name may now hold a value the guard can't read.
// Earlier values stay, since the overwrite may be conditional (WP-2182).
func (g *guard) markUnknown(name string) {
	vs, ok := g.vars[name]
	if !ok {
		g.setVarValues(name, []string{guardUnknownVal}, true)
		return
	}
	// Added even to a full list, so it is never the value left out.
	if !slices.Contains(vs, guardUnknownVal) {
		g.vars[name] = append(slices.Clip(vs), guardUnknownVal)
	}
}

// markFoundVar records that name may hold a path emitted by find source id.
// Added even to a full value list so it can never be evicted by prior dummy
// assignments.
func (g *guard) markFoundVar(name string, id int) {
	if name == "" || id <= 0 {
		return
	}
	tok := guardFoundToken(id)
	vs, ok := g.vars[name]
	if !ok {
		g.setVarValues(name, []string{tok}, true)
		return
	}
	if !slices.Contains(vs, tok) {
		g.vars[name] = append(slices.Clip(vs), tok)
	}
}

func (g *guard) recordAssigns(assigns []string, merge bool) {
	for _, w := range assigns {
		name, val, ok := strings.Cut(w, "=")
		if !ok || name == "" {
			continue
		}
		appendOp := false
		if strings.HasSuffix(name, "+") {
			appendOp = true
			name = strings.TrimSuffix(name, "+")
		}
		if name == "" {
			continue
		}
		exps, fit := expandShellVars(val, g.site.home, g.vars, false, &g.expandSteps)
		unknown := !fit
		fetched := strings.Contains(val, subPlaceholder) && g.subFetched
		var foundIDs []int
		var resolved []string
		for _, exp := range exps {
			if strings.Contains(exp, guardFetchMark) {
				fetched = true
				unknown = true
				continue
			}
			if ids := extractFoundTokens(exp); len(ids) > 0 {
				foundIDs = appendUniqueInts(foundIDs, ids...)
			}
			if strings.Contains(exp, "$") || strings.Contains(exp, subPlaceholder) || len(exp) > maxGuardVarVal {
				unknown = true
				continue
			}
			if appendOp {
				prev := g.vars[name]
				if len(prev) == 0 {
					prev = []string{""}
				}
				for _, p := range prev {
					if p == guardFetchMark {
						fetched = true
						unknown = true
						continue
					}
					if p != guardUnknownVal && len(p)+len(exp) <= maxGuardVarVal {
						resolved = append(resolved, p+exp)
					} else {
						unknown = true
					}
				}
			} else {
				resolved = append(resolved, exp)
			}
		}
		g.setVarValues(name, resolved, merge)
		if unknown {
			g.markUnknown(name)
		}
		if fetched {
			g.markFetchedVar(name)
		}
		for _, id := range foundIDs {
			g.markFoundVar(name, id)
		}
		if strings.Contains(val, subPlaceholder) {
			for _, id := range g.subFinds {
				g.markFoundVar(name, id)
			}
		}
	}
}

var (
	fetchers      = map[string]bool{"curl": true, "wget": true, "fetch": true, "aria2c": true, "http": true, "https": true, "xh": true, "lwp-request": true, "lwp-download": true}
	shellNames    = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "ash": true}
	awkNames      = map[string]bool{"awk": true, "gawk": true, "mawk": true, "nawk": true}
	rePython      = lazyre.New(`^python[0-9.]*$`)
	rePip         = lazyre.New(`^pip[0-9.]*$`)
	reAssign      = lazyre.New(`^[A-Za-z_][A-Za-z0-9_]*=`)
	reShellAssign = lazyre.New(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)
	reVersioned   = lazyre.New(`^(@[A-Za-z0-9._-]+/)?[A-Za-z0-9._-]+@[A-Za-z0-9._^~<>=*+-]+$`)
	reDaemonJSON  = lazyre.New(`(^|/)daemon\.json$`)
	guardMarkers  = map[string]bool{"WP_TASK": true, "WAYPOINT_FOLLOWUP": true, "WAYPOINT_UNATTENDED": true, "WP_GUARD": true, runnerJobEnv: true, slotWaitsEnv: true, headlessJobEnv: true, startPromptSumEnv: true, escalatedModelEnv: true}
)

func isFetcher(name string) bool { return fetchers[name] }

// isStdinPath reports whether p names standard input.
func isStdinPath(p string) bool {
	if p == "-" {
		return true
	}
	switch path.Clean(p) {
	case "/dev/stdin", "/dev/fd/0", "/proc/self/fd/0", "/proc/thread-self/fd/0":
		return true
	}
	return false
}

// shellFlagScan parses shell invocation flags (skipping valued -o/+o/-O/+O/
// --rcfile/--init-file options) to find -c script, -s, and positional args.
func shellFlagScan(args []string) (cScript string, hasC, hasS bool, pos []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if a == "-" || a == "+" || (!strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "+")) {
			pos = append(pos, args[i:]...)
			break
		}
		if strings.HasPrefix(a, "--") {
			if a == "--rcfile" || a == "--init-file" {
				i++
			}
			continue
		}
		// Short option cluster (-euo pipefail, +o errexit, -c SCRIPT, -s).
		prefix := a[0]
		for j := 1; j < len(a); j++ {
			ch := a[j]
			switch ch {
			case 'o', 'O':
				if j+1 == len(a) && i+1 < len(args) {
					i++
				}
				j = len(a)
			case 'c':
				if prefix == '-' {
					hasC = true
				}
			case 's':
				if prefix == '-' {
					hasS = true
				}
			}
		}
		if hasC && cScript == "" && i+1 < len(args) {
			i++
			cScript = args[i]
			pos = append(pos, args[i+1:]...)
			break
		}
	}
	return cScript, hasC, hasS, pos
}

// runsCodeArg reports whether name would execute an argument matching match
// as code (either an inline script flag or a script/program file argument).
func runsCodeArg(name string, args []string, match func(string) bool) bool {
	switch {
	case name == "eval":
		return slices.ContainsFunc(args, match)
	case shellNames[name]:
		cScript, hasC, hasS, pos := shellFlagScan(args)
		if hasC {
			return match(cScript)
		}
		return !hasS && len(pos) > 0 && match(pos[0])
	case name == "source" || name == ".":
		pos := scanArgs(args, "").pos
		return len(pos) > 0 && match(pos[0])
	case rePython.MatchString(name):
		sc := scanArgs(args, "cmWX", "--check-hash-based-pycs")
		if slices.ContainsFunc(sc.val["-c"], match) {
			return true
		}
		if sc.flags["-c"] || sc.flags["-m"] {
			return false
		}
		return len(sc.pos) > 0 && match(sc.pos[0])
	case name == "node":
		sc := scanArgs(args, "ep", "--eval", "--print")
		if slices.ContainsFunc(sc.values("-e", "-p", "--eval", "--print"), match) {
			return true
		}
		if sc.flags["-e"] || sc.flags["-p"] || sc.flags["--eval"] || sc.flags["--print"] {
			return false
		}
		return len(sc.pos) > 0 && match(sc.pos[0])
	case name == "deno":
		sc := scanArgs(args, "")
		if len(sc.pos) == 0 {
			return false
		}
		switch sc.pos[0] {
		case "eval":
			return slices.ContainsFunc(sc.pos[1:], match)
		case "run":
			return len(sc.pos) >= 2 && match(sc.pos[1])
		default:
			return match(sc.pos[0])
		}
	case name == "perl":
		sc := scanArgs(args, "eE")
		if slices.ContainsFunc(sc.values("-e", "-E"), match) {
			return true
		}
		if sc.flags["-e"] || sc.flags["-E"] {
			return false
		}
		return len(sc.pos) > 0 && match(sc.pos[0])
	case name == "ruby":
		sc := scanArgs(args, "e")
		if slices.ContainsFunc(sc.val["-e"], match) {
			return true
		}
		if sc.flags["-e"] {
			return false
		}
		return len(sc.pos) > 0 && match(sc.pos[0])
	case name == "php":
		sc := scanArgs(args, "rf", "--file")
		if slices.ContainsFunc(sc.values("-r", "-f", "--file"), match) {
			return true
		}
		if sc.flags["-r"] || sc.flags["-f"] || sc.flags["--file"] {
			return false
		}
		return len(sc.pos) > 0 && match(sc.pos[0])
	case awkNames[name]:
		sc := scanArgs(args, "fFvi", "--file", "--field-separator", "--assign", "--source", "--include", "--load")
		if slices.ContainsFunc(sc.values("-f", "--file", "-i", "--include", "--source"), match) {
			return true
		}
		if sc.flags["-f"] || sc.flags["--file"] || sc.flags["--source"] {
			return false
		}
		return len(sc.pos) > 0 && match(sc.pos[0])
	case name == "sed":
		sc := scanArgs(args, "ef", "--expression", "--file")
		if slices.ContainsFunc(sc.values("-f", "--file", "-e", "--expression"), match) {
			return true
		}
		if sc.flags["-f"] || sc.flags["--file"] || sc.flags["-e"] || sc.flags["--expression"] {
			return false
		}
		return len(sc.pos) > 0 && match(sc.pos[0])
	}
	return false
}

// readsStdinAsCode: the interpreter would run what is piped into it (no
// script, no -c, or explicit stdin path like - / /dev/stdin / /dev/fd/0):
// `curl … | sh`, `curl … | sh /dev/stdin`, `curl … | awk -f -`, not
// `curl … | python3 -m json.tool`.
func readsStdinAsCode(name string, args []string) bool {
	switch {
	case shellNames[name]:
		_, hasC, hasS, pos := shellFlagScan(args)
		if hasC {
			return false
		}
		if hasS {
			return true
		}
		return len(pos) == 0 || isStdinPath(pos[0])
	case name == "source" || name == ".":
		sc := scanArgs(args, "")
		return len(sc.pos) > 0 && isStdinPath(sc.pos[0])
	case rePython.MatchString(name):
		_, hasCode, hasModule, hasScript := parsePythonArgs(args)
		return !hasCode && !hasModule && !hasScript
	case name == "node":
		sc := scanArgs(args, "eprC", "--eval", "--print", "--require", "--import", "--loader", "--conditions", "--experimental-loader", "--env-file", "--title", "--cpu-prof-dir", "--heap-prof-dir")
		if sc.flags["-e"] || sc.flags["-p"] || sc.flags["--eval"] || sc.flags["--print"] {
			return false
		}
		return len(sc.pos) == 0 || isStdinPath(sc.pos[0])
	case name == "deno":
		sc := scanArgs(args, "")
		if len(sc.pos) == 0 {
			return true
		}
		switch sc.pos[0] {
		case "eval":
			return len(sc.pos) == 1
		case "run":
			return len(sc.pos) >= 2 && isStdinPath(sc.pos[1])
		default:
			return isStdinPath(sc.pos[0])
		}
	case name == "perl":
		sc := scanArgs(args, "eEIMmx")
		if sc.flags["-e"] || sc.flags["-E"] {
			return false
		}
		return len(sc.pos) == 0 || isStdinPath(sc.pos[0])
	case name == "ruby":
		sc := scanArgs(args, "eIrCEKW")
		if sc.flags["-e"] {
			return false
		}
		return len(sc.pos) == 0 || isStdinPath(sc.pos[0])
	case name == "php":
		sc := scanArgs(args, "rRBEFdczf", "--file")
		if sc.flags["-r"] || sc.flags["-R"] || sc.flags["-B"] || sc.flags["-E"] || sc.flags["-F"] {
			return false
		}
		if slices.ContainsFunc(sc.values("-f", "--file"), isStdinPath) {
			return true
		}
		if sc.flags["-f"] || sc.flags["--file"] {
			return false
		}
		return len(sc.pos) == 0 || isStdinPath(sc.pos[0])
	case awkNames[name]:
		sc := scanArgs(args, "fFvi", "--file", "--field-separator", "--assign", "--source", "--include", "--load")
		return slices.ContainsFunc(sc.values("-f", "--file", "-i", "--include"), isStdinPath)
	case name == "sed":
		sc := scanArgs(args, "ef", "--expression", "--file")
		return slices.ContainsFunc(sc.values("-f", "--file"), isStdinPath)
	default:
		return false
	}
}

func isAssignment(w string) bool { return reAssign.MatchString(w) }

// assignHit checks NAME=value given to a command or exported.
func (g *guard) assignHit(w string) *guardHit {
	name, val, _ := strings.Cut(w, "=")
	if g.access != nil {
		return g.accessAssign(name, val)
	}
	switch {
	case name == "DOCKER_HOST" && val != "" && !strings.HasPrefix(strings.ToLower(val), "unix://"):
		return hit(ruleRemote, "pointing Docker at another machine", w)
	case name == "GIT_SSH" || name == "GIT_SSH_COMMAND" || name == "RSYNC_RSH":
		if !g.isPlainTransportScript(val) {
			return hit(ruleRemote, "pointing git or rsync at a custom remote transport", w)
		}
	case name == "WP_GUARD":
		return hit(ruleGuard, "changing the guard", w)
	case guardMarkers[name] && (val == "" || val == "0" || val == "false"):
		return hit(ruleGuard, "clearing what marks the session as unattended", w)
	case strings.EqualFold(name, "npm_config_package") || strings.EqualFold(name, "npm_config_yes") && val != "false":
		return hit(ruleInstall, "installing software", w)
	case fetchSettingsVar(name):
		return hit(ruleDownload, "pointing fetches at settings or a proxy the guard can't read", w)
	}
	return nil
}

// fetchSettingsVar: a variable that makes curl, wget, httpie or xh read
// settings from elsewhere (a body, a method, more addresses) or send
// everything through a proxy (WP-749 review), including a package manager's
// own proxy settings (npm_config_https_proxy, CARGO_HTTP_PROXY, YARN_PROXY).
// Other app-specific *_PROXY variables, like WAYPOINT_TRUST_PROXY, are not
// proxy settings for a fetch. no_proxy only narrows.
func fetchSettingsVar(name string) bool {
	l := strings.ToLower(name)
	switch l {
	case "curl_home", "wgetrc", "httpie_config_dir", "xh_config_dir":
		return true
	}
	if strings.HasSuffix(l, "no_proxy") || strings.HasSuffix(l, "noproxy") {
		return false
	}
	for _, s := range proxySchemeVars {
		if l == s || strings.HasSuffix(l, "_"+s) {
			return true
		}
	}
	for _, pre := range pkgProxyPrefixes {
		if strings.HasPrefix(l, pre) && strings.HasSuffix(l, "proxy") {
			return true
		}
	}
	return false
}

// proxySchemeVars are the proxy variables HTTP and download clients read,
// bare or behind a tool's prefix (GIT_HTTP_PROXY, CARGO_HTTP_PROXY).
var proxySchemeVars = []string{"http_proxy", "https_proxy", "all_proxy", "ftp_proxy", "socks_proxy", "socks5_proxy", "rsync_proxy", "grpc_proxy"}

// pkgProxyPrefixes are package managers whose settings come from
// environment variables, so their PROXY settings route installs.
var pkgProxyPrefixes = []string{"npm_config_", "yarn_", "pnpm_", "bun_", "pip_", "uv_", "poetry_", "cargo_", "bundle_", "gem_", "composer_"}

// fetchHomeHit: HOME or XDG_CONFIG_HOME set for a fetch, or exported, which
// moves where it reads its settings from (fetchSettingsVar).
func fetchHomeHit(w string) *guardHit {
	if !isAssignment(w) {
		return nil
	}
	if name, _, _ := strings.Cut(w, "="); name == "HOME" || name == "XDG_CONFIG_HOME" {
		return hit(ruleDownload, "pointing fetches at settings the guard can't read", w)
	}
	return nil
}

func sliceOpen(open []bool, start int) []bool {
	if len(open) == 0 || start >= len(open) {
		return nil
	}
	return open[start:]
}

func openAt(open []bool, i int) bool {
	return i >= 0 && i < len(open) && open[i]
}

// unwrap strips assignments and wrappers off a command's words and returns
// the command proper, aligned shell-expansion marks, stripped assignments,
// any side shell scripts a wrapper runs before the wrapped command (such as
// wp bench --setup), any `env -C` / `--chdir` directory changes in order, and
// whether an external child-process wrapper was stripped.
func (g *guard) unwrap(words []string, open []bool) ([]string, []bool, []string, []string, []string, bool, *guardHit) {
	if len(open) != len(words) {
		open = nil
	}
	var assigns []string
	var scripts []string
	var chdirs []string
	inChild := false
	for range 16 {
		for len(words) > 0 && isAssignment(words[0]) {
			if h := g.keep(g.assignHit(words[0])); h != nil {
				return nil, nil, nil, nil, nil, false, h
			}
			assigns = append(assigns, words[0])
			words = words[1:]
			open = sliceOpen(open, 1)
		}
		if len(words) == 0 {
			return nil, nil, assigns, scripts, chdirs, inChild, nil
		}
		args := words[1:]
		argsOpen := sliceOpen(open, 1)
		switch path.Base(words[0]) {
		case "builtin", "time":
			words, open = dropFlagsOpen(args, argsOpen)
		case "nohup", "setsid":
			inChild = true
			words, open = dropFlagsOpen(args, argsOpen)
		case "exec":
			words, open = dropFlagsOpen(args, argsOpen, "-a")
		case "command":
			if sc := scanArgs(args, ""); sc.flags["-v"] || sc.flags["-V"] {
				return nil, nil, assigns, scripts, chdirs, inChild, nil
			}
			words, open = dropFlagsOpen(args, argsOpen)
		case "nice":
			inChild = true
			words, open = dropFlagsOpen(args, argsOpen, "-n", "--adjustment")
		case "ionice":
			inChild = true
			words, open = dropFlagsOpen(args, argsOpen, "-c", "-n", "-p", "--class", "--classdata")
		case "stdbuf":
			inChild = true
			words, open = dropFlagsOpen(args, argsOpen, "-i", "-o", "-e", "--input", "--output", "--error")
		case "timeout":
			inChild = true
			words, open = dropFlagsOpen(args, argsOpen, "-s", "-k", "--signal", "--kill-after")
			if len(words) > 0 {
				words = words[1:]
				open = sliceOpen(open, 1)
			}
		case "xargs":
			inChild = true
			var h *guardHit
			words, open, _, h = unwrapXargs(args, argsOpen)
			if h != nil {
				return nil, nil, nil, nil, nil, false, g.keep(h)
			}
		case "flock":
			inChild = true
			words, open = unwrapFlock(args, argsOpen)
		case "watch":
			inChild = true
			words, open = unwrapWatch(args, argsOpen)
		case "taskset":
			inChild = true
			words, open = unwrapTaskset(args, argsOpen)
		case "env":
			inChild = true
			rest, restOpen, envAssigns, envChdirs, h := g.unwrapEnv(args, argsOpen)
			if h != nil {
				return nil, nil, nil, nil, nil, false, h
			}
			assigns = append(assigns, envAssigns...)
			chdirs = append(chdirs, envChdirs...)
			words, open = rest, restOpen
		case "wp":
			rest, restOpen, extra, ok := unwrapWP(args, argsOpen)
			if !ok {
				return words, open, assigns, scripts, chdirs, inChild, nil
			}
			inChild = true
			scripts = append(scripts, extra...)
			words, open = rest, restOpen
		default:
			return words, open, assigns, scripts, chdirs, inChild, nil
		}
	}
	if len(words) == 0 {
		return nil, nil, assigns, scripts, chdirs, inChild, nil
	}
	return nil, nil, nil, nil, nil, false, hit(ruleGuard, "too many command wrappers for the guard to read", words[0])
}

var (
	benchValuedFlags = map[string]bool{
		"n": true, "base": true, "setup": true, "target": true, "by": true, "agent": true,
	}
	shipValuedFlags = map[string]bool{
		"agent": true, "p": true, "project": true,
		"skip-review": true, "title": true, "body": true, "file": true, "f": true,
		"issue": true, "repo": true, "base": true, "checks": true,
		"wait-timeout": true, "summary": true,
		"message": true, "m": true, "check": true, "shot": true,
		"size": true, "wait-for": true, "delay": true, "timeout": true, "caption": true, "out": true,
		"tokens-in": true, "tokens-out": true, "cost": true, "model": true,
	}
)

// unwrapWP extracts the trailing command executed by wp subcommands that wrap
// user-supplied argv (wp slot run, wp testsum, wp statusline, wp bench), plus
// any side shell scripts (wp bench --setup) so every guard rule applies to them
// (WP-2142).
func unwrapWP(args []string, open []bool) (wrapped []string, wrappedOpen []bool, scripts []string, ok bool) {
	if len(args) == 0 {
		return nil, nil, nil, false
	}
	wpWords, route := commandWords(args)
	if len(wpWords) == 0 {
		return nil, nil, nil, false
	}
	var wpOpen []bool
	if route == nil && len(open) == len(args) {
		wpOpen = sliceOpen(open, len(args)-len(wpWords))
	}
	switch findCommand(wpWords[0]) {
	case slotCmd:
		if len(wpWords) > 1 {
			if sub := slotCmd.sub(wpWords[1]); sub != nil && sub.name == "run" {
				if dash := slices.Index(wpWords[2:], "--"); dash >= 0 && dash+1 < len(wpWords[2:]) {
					off := 2 + dash + 1
					return wpWords[off:], sliceOpen(wpOpen, off), nil, true
				}
			}
		}
	case testsumCmd:
		if off, found := wpTestsumCmdOffset(wpWords[1:]); found {
			return wpWords[1+off:], sliceOpen(wpOpen, 1+off), nil, true
		}
	case statuslineCmd:
		if dash := slices.Index(wpWords[1:], "--"); dash >= 0 && dash+1 < len(wpWords[1:]) {
			off := 1 + dash + 1
			rest := wpWords[off:]
			restOpen := sliceOpen(wpOpen, off)
			// A single argument after -- is run by the shell (sh -c / cmd /C);
			// unwrap a plain command name directly so pipe-to-shell checks still
			// see it reading stdin.
			if len(rest) == 1 && strings.ContainsAny(rest[0], " \t\n|&;<>()$`\\\"'*?[]{}~#=") {
				return []string{"sh", "-c", rest[0]}, []bool{false, false, openAt(restOpen, 0)}, nil, true
			}
			return rest, restOpen, nil, true
		}
	case benchCmd:
		before, argv, found := splitDashes(wpWords[1:])
		if found && len(argv) > 0 {
			setups := wpFlagValues(before, benchValuedFlags, "setup")
			off := 1 + len(before) + 1
			return argv, sliceOpen(wpOpen, off), setups, true
		}
	}
	return nil, nil, nil, false
}

// wpTestsumCmdOffset returns the starting index of CMD in `wp testsum ARGS`,
// following cmdTestsum's parseBeforeCommand Go-flag semantics (flags until --
// or the first non-flag word; "-" reads stdin and runs no command).
func wpTestsumCmdOffset(args []string) (int, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return i + 1, i+1 < len(args)
		}
		if a == "-" {
			return 0, false
		}
		if !strings.HasPrefix(a, "-") || strings.HasPrefix(a, "---") {
			return i, true
		}
		raw := strings.TrimPrefix(a[1:], "-")
		name, _, hasVal := strings.Cut(raw, "=")
		switch name {
		case "format", "repeat", "base", "keep-env", "agent":
			if !hasVal {
				i++
			}
		case "until-fail", "all", "json", "h", "help":
		default:
			if dash := slices.Index(args[i+1:], "--"); dash >= 0 && i+1+dash+1 < len(args) {
				return i + 1 + dash + 1, true
			}
			return 0, false
		}
	}
	return 0, false
}

// wpFlagValues returns every value passed to -target / --target in Go-style
// flags parsed via cli.parse, skipping values of other valued flags so a flag
// value like `-m --check` is never mistaken for the target flag. Mirrors
// cli.parse's `--` handling: `-- --` ends flags, while a single `--` only
// consumes the next token as a positional and resumes parsing flags.
func wpFlagValues(args []string, valued map[string]bool, target string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) && args[i+1] == "--" {
				break
			}
			i++
			continue
		}
		if !strings.HasPrefix(a, "-") || a == "-" || strings.HasPrefix(a, "---") {
			continue
		}
		raw := strings.TrimPrefix(a[1:], "-")
		name, val, hasVal := strings.Cut(raw, "=")
		if name == target {
			if hasVal {
				out = append(out, val)
			} else if i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
			continue
		}
		if valued[name] && !hasVal && i+1 < len(args) {
			i++
		}
	}
	return out
}

// dropFlags removes leading flags (and the values of those named in valued),
// including bundled short clusters whose final flag takes a value (`-vk 5`).
func dropFlags(args []string, valued ...string) []string {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") && args[i] != "-" {
		w := args[i]
		i++
		if w == "--" {
			break
		}
		if strings.HasPrefix(w, "--") {
			if slices.Contains(valued, w) && i < len(args) {
				i++
			}
			continue
		}
		for j := 1; j < len(w); j++ {
			if slices.Contains(valued, "-"+string(w[j])) {
				if j+1 == len(w) && i < len(args) {
					i++
				}
				break
			}
		}
	}
	return args[i:]
}

func dropFlagsOpen(args []string, open []bool, valued ...string) ([]string, []bool) {
	rest := dropFlags(args, valued...)
	return rest, sliceOpen(open, len(args)-len(rest))
}

// unwrapFlock extracts the wrapped command from `flock [opts] <file> <cmd...>`
// or `flock [opts] <file> -c <cmd>` (or `-c <cmd>` before `<file>`). A single
// positional (`flock 200`) locks an fd without running a command.
func unwrapFlock(args []string, open []bool) ([]string, []bool) {
	if len(open) != len(args) {
		open = nil
	}
	var cmdStr string
	var cmdOpen bool
	hasCmd := false
	endOpts := false
	seenLock := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !endOpts && strings.HasPrefix(a, "-") && a != "-" {
			if a == "--" {
				endOpts = true
				continue
			}
			if strings.HasPrefix(a, "--") {
				opt, val, hasVal := strings.Cut(a, "=")
				switch opt {
				case "--timeout", "--wait", "--conflict-exit-code":
					if !hasVal && i+1 < len(args) {
						i++
					}
				case "--command":
					if hasVal {
						cmdStr, cmdOpen, hasCmd = val, openAt(open, i), true
					} else if i+1 < len(args) {
						i++
						cmdStr, cmdOpen, hasCmd = args[i], openAt(open, i), true
					}
				}
				continue
			}
			for j := 1; j < len(a); j++ {
				switch a[j] {
				case 'w', 'E':
					if j+1 == len(a) && i+1 < len(args) {
						i++
					}
					j = len(a)
				case 'c':
					if j+1 < len(a) {
						cmdStr, cmdOpen, hasCmd = a[j+1:], openAt(open, i), true
					} else if i+1 < len(args) {
						i++
						cmdStr, cmdOpen, hasCmd = args[i], openAt(open, i), true
					}
					j = len(a)
				}
			}
			continue
		}
		if !seenLock {
			seenLock = true
			if hasCmd {
				return []string{"sh", "-c", cmdStr}, []bool{false, false, cmdOpen}
			}
			if !endOpts && i+1 < len(args) {
				next := args[i+1]
				switch {
				case next == "-c" || next == "--command":
					if i+2 < len(args) {
						return []string{"sh", "-c", args[i+2]}, []bool{false, false, openAt(open, i+2)}
					}
					return nil, nil
				case strings.HasPrefix(next, "--command="):
					_, val, _ := strings.Cut(next, "=")
					return []string{"sh", "-c", val}, []bool{false, false, openAt(open, i+1)}
				case strings.HasPrefix(next, "-c") && len(next) > 2:
					return []string{"sh", "-c", next[2:]}, []bool{false, false, openAt(open, i+1)}
				}
			}
			continue
		}
		return args[i:], sliceOpen(open, i)
	}
	if hasCmd {
		return []string{"sh", "-c", cmdStr}, []bool{false, false, cmdOpen}
	}
	return nil, nil
}

// unwrapWatch extracts the command from `watch [opts] cmd [args...]`. With
// -x/--exec watch executes argv directly; otherwise it joins the trailing
// words and passes them to `sh -c`.
func unwrapWatch(args []string, open []bool) ([]string, []bool) {
	if len(open) != len(args) {
		open = nil
	}
	execMode := false
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") && args[i] != "-" {
		a := args[i]
		i++
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "--") {
			opt, _, hasVal := strings.Cut(a, "=")
			switch opt {
			case "--interval", "--equexit":
				if !hasVal && i < len(args) {
					i++
				}
			case "--exec":
				execMode = true
			}
			continue
		}
		for j := 1; j < len(a); j++ {
			switch a[j] {
			case 'n', 'q':
				if j+1 == len(a) && i < len(args) {
					i++
				}
				j = len(a)
			case 'd':
				j = len(a)
			case 'x':
				execMode = true
			}
		}
	}
	if i >= len(args) {
		return nil, nil
	}
	rest, restOpen := args[i:], sliceOpen(open, i)
	if execMode {
		return rest, restOpen
	}
	return []string{"sh", "-c", strings.Join(rest, " ")}, []bool{false, false, slices.Contains(restOpen, true)}
}

// unwrapTaskset extracts the command from `taskset [opts] <mask|cpu-list> <cmd...>`.
// With -p/--pid taskset inspects or modifies an existing PID and runs no command.
func unwrapTaskset(args []string, open []bool) ([]string, []bool) {
	if len(open) != len(args) {
		open = nil
	}
	pidMode := false
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") && args[i] != "-" {
		a := args[i]
		i++
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "--") {
			if a == "--pid" {
				pidMode = true
			}
			continue
		}
		if strings.ContainsRune(a[1:], 'p') {
			pidMode = true
		}
	}
	if pidMode || i+1 >= len(args) {
		return nil, nil
	}
	return args[i+1:], sliceOpen(open, i+1)
}

var envLongOpts = []string{
	"ignore-environment",
	"null",
	"unset",
	"chdir",
	"default-signal",
	"ignore-signal",
	"block-signal",
	"list-signal-handling",
	"debug",
	"split-string",
	"argv0",
	"help",
	"version",
}

// resolveEnvLongOpt resolves GNU env's long options (including unambiguous
// prefixes). Returns "", false for unknown or ambiguous names.
func resolveEnvLongOpt(name string) (string, bool) {
	if name == "" {
		return "", false
	}
	match := ""
	for _, cand := range envLongOpts {
		if cand == name {
			return cand, true
		}
		if strings.HasPrefix(cand, name) {
			if match != "" {
				return "", false
			}
			match = cand
		}
	}
	return match, match != ""
}

// unwrapEnv reads env's options and assignments; env -i, env -, and env -u of
// a marker are refused, -C/--chdir targets are collected in order for the
// caller to apply after checking outer redirections, and -S / --split-string
// payloads are split and inspected while preserving shell-expansion marks
// (WP-2177).
func (g *guard) unwrapEnv(args []string, open []bool) ([]string, []bool, []string, []string, *guardHit) {
	if len(open) != len(args) {
		open = nil
	}
	var assigns []string
	var chdirs []string
	endOpts := false
	seenAssign := false
	splits := 0
	splice := func(payload string, payloadOpen bool, next int) *guardHit {
		splits++
		if splits > 8 {
			return hit(ruleGuard, "nested env -S that the guard can't read", "env -S", payload)
		}
		toks, ok := splitEnvString(payload)
		if !ok {
			return hit(ruleGuard, "running a command through env -S that the guard can't read", "env -S", payload)
		}
		remArgs := args[next:]
		args = append(toks, remArgs...)
		if open != nil || payloadOpen {
			newOpen := make([]bool, len(args))
			for k := range toks {
				newOpen[k] = payloadOpen
			}
			if open != nil {
				copy(newOpen[len(toks):], open[next:])
			}
			open = newOpen
		}
		return nil
	}
	i := 0
	for i < len(args) {
		w := args[i]
		if !endOpts {
			switch {
			case w == "--":
				endOpts = true
				i++
				continue
			case w == "-":
				if g.access != nil {
					i++
					continue
				}
				return nil, nil, nil, nil, hit(ruleGuard, "clearing what marks the session as unattended", "env", w)
			case strings.HasPrefix(w, "--"):
				optName, optVal, hasVal := strings.Cut(strings.TrimPrefix(w, "--"), "=")
				canon, ok := resolveEnvLongOpt(optName)
				if !ok {
					return nil, nil, nil, nil, hit(ruleGuard, "running env with an option the guard can't read", "env", w)
				}
				switch canon {
				case "ignore-environment":
					if g.access != nil {
						i++
						continue
					}
					return nil, nil, nil, nil, hit(ruleGuard, "clearing what marks the session as unattended", "env", w)
				case "unset":
					var name string
					if hasVal {
						name = optVal
						i++
					} else {
						if i+1 < len(args) {
							name = args[i+1]
						}
						i += 2
					}
					if g.access == nil && guardMarkers[name] {
						return nil, nil, nil, nil, hit(ruleGuard, "unsetting what marks the session as unattended", "env -u", name)
					}
					continue
				case "chdir":
					var dir string
					if hasVal {
						dir = optVal
						i++
					} else {
						if i+1 < len(args) {
							dir = args[i+1]
						}
						i += 2
					}
					chdirs = append(chdirs, dir)
					continue
				case "argv0":
					if hasVal {
						i++
					} else {
						i += 2
					}
					continue
				case "split-string":
					var payload string
					var payloadOpen bool
					next := i + 1
					if hasVal {
						payload = optVal
						payloadOpen = openAt(open, i)
					} else {
						if i+1 >= len(args) {
							return nil, nil, assigns, chdirs, nil
						}
						payload = args[i+1]
						payloadOpen = openAt(open, i+1)
						next = i + 2
					}
					if h := splice(payload, payloadOpen, next); h != nil {
						return nil, nil, nil, nil, h
					}
					i = 0
					continue
				default:
					i++
					continue
				}
			case strings.HasPrefix(w, "-") && len(w) > 1:
				// Parse bundled short flags (e.g. -vS, -S'cmd', -uWP_TASK, -C/tmp, -iS).
				next := i + 1
				respliced := false
				for j := 1; j < len(w); j++ {
					switch w[j] {
					case 'i':
						if g.access != nil {
							continue
						}
						return nil, nil, nil, nil, hit(ruleGuard, "clearing what marks the session as unattended", "env", w)
					case '0', 'v':
						continue
					case 'u':
						name := w[j+1:]
						if name == "" {
							if next < len(args) {
								name = args[next]
								next++
							}
						}
						if g.access == nil && guardMarkers[name] {
							return nil, nil, nil, nil, hit(ruleGuard, "unsetting what marks the session as unattended", "env -u", name)
						}
						j = len(w)
					case 'C':
						dir := w[j+1:]
						if dir == "" {
							if next < len(args) {
								dir = args[next]
								next++
							}
						}
						chdirs = append(chdirs, dir)
						j = len(w)
					case 'a':
						if j+1 == len(w) && next < len(args) {
							next++
						}
						j = len(w)
					case 'S':
						payload := w[j+1:]
						payloadOpen := openAt(open, i)
						if payload == "" {
							if next >= len(args) {
								return nil, nil, assigns, chdirs, nil
							}
							payload = args[next]
							payloadOpen = openAt(open, next)
							next++
						}
						if h := splice(payload, payloadOpen, next); h != nil {
							return nil, nil, nil, nil, h
						}
						i = 0
						respliced = true
						j = len(w)
					default:
						return nil, nil, nil, nil, hit(ruleGuard, "running env with an option the guard can't read", "env", w)
					}
				}
				if !respliced {
					i = next
				}
				continue
			}
		}
		// Even after `--`, GNU env treats a lone `-` before any assignment as -i.
		if !seenAssign && w == "-" {
			if g.access != nil {
				i++
				continue
			}
			return nil, nil, nil, nil, hit(ruleGuard, "clearing what marks the session as unattended", "env", w)
		}
		// GNU env treats any operand containing '=' as an environment assignment
		// (even non-POSIX names like a.b=1 or 1=1) and stops option parsing at
		// the first non-option operand.
		if strings.Contains(w, "=") {
			if h := g.keep(g.assignHit(w)); h != nil {
				return nil, nil, nil, nil, h
			}
			assigns = append(assigns, w)
			seenAssign = true
			endOpts = true
			i++
			continue
		}
		return args[i:], sliceOpen(open, i), assigns, chdirs, nil
	}
	return nil, nil, assigns, chdirs, nil
}

// splitEnvString splits a GNU env -S / --split-string argument into tokens.
// Returns ok=false on unclosed quotes, trailing backslashes, or variable
// expansion ($/${) so the caller fails closed.
func splitEnvString(s string) ([]string, bool) {
	var out []string
	var buf strings.Builder
	hasTok := false
	inSingle := false
	inDouble := false
	flush := func() {
		if hasTok {
			out = append(out, buf.String())
			buf.Reset()
			hasTok = false
		}
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case inSingle:
			if ch == '\'' {
				inSingle = false
				continue
			}
			if ch == '\\' {
				if i+1 >= len(s) {
					return nil, false
				}
				if s[i+1] == '\'' || s[i+1] == '\\' {
					i++
					buf.WriteByte(s[i])
					continue
				}
			}
			buf.WriteByte(ch)
		case inDouble:
			switch ch {
			case '"':
				inDouble = false
			case '$':
				return nil, false
			case '\\':
				if i+1 >= len(s) {
					return nil, false
				}
				i++
				switch s[i] {
				case 'c':
					flush()
					return out, true
				case '_':
					buf.WriteByte(' ')
				case 'f':
					buf.WriteByte('\f')
				case 'n':
					buf.WriteByte('\n')
				case 'r':
					buf.WriteByte('\r')
				case 't':
					buf.WriteByte('\t')
				case 'v':
					buf.WriteByte('\v')
				case '"', '\'', '\\', '#', '$':
					buf.WriteByte(s[i])
				default:
					return nil, false
				}
			default:
				buf.WriteByte(ch)
			}
		default:
			switch ch {
			case ' ', '\t', '\n', '\v', '\f', '\r':
				flush()
			case '#':
				if !hasTok {
					return out, true
				}
				buf.WriteByte(ch)
			case '\'':
				inSingle = true
				hasTok = true
			case '"':
				inDouble = true
				hasTok = true
			case '$':
				return nil, false
			case '\\':
				if i+1 >= len(s) {
					return nil, false
				}
				i++
				switch s[i] {
				case 'c':
					flush()
					return out, true
				case '_':
					flush()
				case 'f':
					buf.WriteByte('\f')
					hasTok = true
				case 'n':
					buf.WriteByte('\n')
					hasTok = true
				case 'r':
					buf.WriteByte('\r')
					hasTok = true
				case 't':
					buf.WriteByte('\t')
					hasTok = true
				case 'v':
					buf.WriteByte('\v')
					hasTok = true
				case '"', '\'', '\\', '#', '$':
					buf.WriteByte(s[i])
					hasTok = true
				default:
					return nil, false
				}
			default:
				buf.WriteByte(ch)
				hasTok = true
			}
		}
	}
	if inSingle || inDouble {
		return nil, false
	}
	flush()
	return out, true
}

// argScan is a command line split into positional words and flags.
type argScan struct {
	pos   []string
	flags map[string]bool
	val   map[string][]string
}

// values are the values given to any of the flags named.
func (sc argScan) values(flags ...string) []string {
	var out []string
	for _, f := range flags {
		out = append(out, sc.val[f]...)
	}
	return out
}

// scanArgs splits args. shortVal are the single-letter flags that take a
// value (their cluster may carry it: -XPOST), longVal the long ones.
func scanArgs(args []string, shortVal string, longVal ...string) argScan {
	sc := argScan{flags: map[string]bool{}, val: map[string][]string{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			sc.pos = append(sc.pos, args[i+1:]...)
			return sc
		case strings.HasPrefix(a, "--"):
			name, v, has := strings.Cut(a, "=")
			sc.flags[name] = true
			if has {
				sc.val[name] = append(sc.val[name], v)
				continue
			}
			for _, l := range longVal {
				if l == name && i+1 < len(args) {
					i++
					sc.val[name] = append(sc.val[name], args[i])
					break
				}
			}
		case strings.HasPrefix(a, "-") && len(a) > 1:
			for j := 1; j < len(a); j++ {
				f := "-" + string(a[j])
				sc.flags[f] = true
				if strings.IndexByte(shortVal, a[j]) >= 0 {
					if j+1 < len(a) {
						sc.val[f] = append(sc.val[f], a[j+1:])
					} else if i+1 < len(args) {
						i++
						sc.val[f] = append(sc.val[f], args[i])
					}
					break
				}
			}
		default:
			sc.pos = append(sc.pos, a)
		}
	}
	return sc
}

// unescapeHeredoc applies POSIX unquoted heredoc backslash unescaping
// (\$, \`, \\, and \<newline> line continuation) so the guard parses the exact
// script text the inner shell receives.
func unescapeHeredoc(body string) string {
	if !strings.ContainsRune(body, '\\') {
		return body
	}
	var b strings.Builder
	b.Grow(len(body))
	for i := 0; i < len(body); i++ {
		if body[i] == '\\' && i+1 < len(body) {
			switch body[i+1] {
			case '$', '`', '\\':
				b.WriteByte(body[i+1])
				i++
				continue
			case '\n':
				i++
				continue
			}
		}
		b.WriteByte(body[i])
	}
	return b.String()
}

func readsStdinShell(name string, args []string) bool {
	return (shellNames[name] || name == "source" || name == ".") && readsStdinAsCode(name, args)
}

func refersToUnknownVar(raw string, vars map[string][]string) bool {
	if !strings.Contains(raw, "$") || len(vars) == 0 {
		return false
	}
	for name, vs := range vars {
		if slices.Contains(vs, guardUnknownVal) && refersToVar(raw, name) {
			return true
		}
	}
	return false
}

// cmdWordValues returns what a command word built from shell variables (`$S`,
// `${S:+$T}`) may expand to. It reports false unless every variable named,
// operator operands included, holds only values the guard read.
func (g *guard) cmdWordValues(word string) ([]string, bool) {
	vars := g.cmdVars()
	for i := 0; i < len(word); i++ {
		if word[i] != '$' {
			continue
		}
		j := i + 1
		if j < len(word) && word[j] == '{' {
			j++
		}
		if j >= len(word) || !isShellVarStart(word[j]) {
			return nil, false
		}
		k := j + 1
		for k < len(word) && isShellVarChar(word[k]) {
			k++
		}
		name := word[j:k]
		vs, tracked := vars[name]
		if !tracked {
			if name == "HOME" && g.site.home != "" || isKnownPathEnvName(name) && strings.TrimSpace(os.Getenv(name)) != "" {
				continue
			}
			return nil, false
		}
		// A full list may have dropped a later value.
		if len(vs) == 0 || len(vs) >= maxGuardVarValues || slices.ContainsFunc(vs, func(v string) bool {
			return v == guardUnknownVal || v == guardFetchMark || strings.HasPrefix(v, guardFoundPrefix)
		}) {
			return nil, false
		}
	}
	exps, fit := expandShellVars(word, g.site.home, vars, false, &g.expandSteps)
	if !fit || slices.ContainsFunc(exps, func(e string) bool { return strings.Contains(e, "$") }) {
		return nil, false
	}
	return exps, true
}

// evaluatedCmd checks a command in an evaluated script whose command word is
// built from variables (after wrappers, in `rest`). For each value the word may
// hold it runs the command, value filled in, in the current shell, so a `cd`,
// `export` or `source` behind the variable carries on to later commands. It
// marks the script unreadable when the word can't be read.
func (g *guard) evaluatedCmd(c *guardCmd, rest []string, depth int, inSubshell, inFetch bool, inFinds []int, inScripts []stdinScript) (*guardHit, scriptOutput) {
	var out scriptOutput
	if !g.evaluating || len(rest) == 0 || !strings.Contains(rest[0], "$") {
		return nil, out
	}
	values, ok := g.cmdWordValues(rest[0])
	// A wrapper that rewrites its words (env -S) leaves nowhere to fill it in.
	at := len(c.Words) - len(rest)
	if !ok || at < 0 || !slices.Equal(c.Words[at:], rest) {
		g.dynamicCmd = true
		return nil, out
	}
	// Only one of several values runs, so treat them as branches: every
	// directory reached stays possible and their installs aren't trusted.
	if len(values) > 1 {
		dirBefore := g.saveDirState()
		installedDirs := cloneDirSet(g.installedDirs)
		g.condDepth++
		defer func() {
			g.condDepth--
			g.mergeCondDirState(dirBefore)
			g.installedDirs = installedDirs
		}()
	}
	for _, v := range values {
		// An unquoted expansion splits into words.
		fields := strings.Fields(v)
		run := *c
		run.Words = slices.Concat(c.Words[:at], fields, rest[1:])
		run.Open = nil
		if len(c.Open) == len(c.Words) {
			run.Open = slices.Concat(c.Open[:at], make([]bool, len(fields)), c.Open[at+1:])
		}
		// The caller has applied this command's boundary and group.
		run.Group, run.PipeIn, run.AndIn, run.Detached = nil, false, true, inSubshell
		h, o := g.scriptOut([]*guardCmd{&run}, depth+1, inFetch, inFinds, inScripts)
		out.merge(o)
		if h != nil {
			return h, out
		}
	}
	return nil, out
}

// runEvaluated runs a script the shell evaluates from text (sh -c, eval, a
// stdin script) and fails closed when one of its command words can't be read.
func (g *guard) runEvaluated(what, script string, run func() (*guardHit, scriptOutput)) (*guardHit, scriptOutput) {
	evaluating, dynamic := g.evaluating, g.dynamicCmd
	g.evaluating, g.dynamicCmd = true, false
	defer func() { g.evaluating, g.dynamicCmd = evaluating, dynamic }()
	h, out := run()
	if h == nil && g.dynamicCmd {
		h = g.keep(unreadableScriptHit(what, script))
	}
	return h, out
}

func unreadableScriptHit(what, script string) *guardHit {
	return hit(ruleGuard, "running a shell script the guard can't read", what, cut(script, 60))
}

// runExpandedScripts runs execFn on raw script and, when script references
// shell variables or substitutions, expands tracked variables against outerVars
// (and optionally extraVars) so `S='echo x > /etc/hosts'; bash -c "$S"`,
// `eval "$S"`, `wp --check "$S"`, `sh <<EOF\n$S\nEOF`, and `sh <<< "$S"` are
// checked. It fails closed with ruleGuard when the evaluated script depends on
// an unknown/overflow variable or an unreadable command word.
func (g *guard) runExpandedScripts(what, script string, outerVars, extraVars map[string][]string, execFn func(string) (*guardHit, scriptOutput)) (*guardHit, scriptOutput) {
	return g.runEvaluated(what, script, func() (*guardHit, scriptOutput) {
		return g.expandAndRun(what, script, outerVars, extraVars, execFn)
	})
}

func (g *guard) expandAndRun(what, script string, outerVars, extraVars map[string][]string, execFn func(string) (*guardHit, scriptOutput)) (*guardHit, scriptOutput) {
	// The script runs once, however many readings of it are checked. eval's
	// run in this shell, so each starts from the same directory: a relative
	// cd must not apply twice.
	before := g.saveDirState()
	h, out := execFn(script)
	if h != nil {
		return h, out
	}
	if !strings.Contains(script, "$") && !strings.Contains(script, subPlaceholder) {
		return nil, out
	}
	seenExec := map[string]bool{script: true}
	overflow := false
	tryVars := func(vars map[string][]string) *guardHit {
		exps, fit := expandShellVars(script, g.site.home, vars, false, &g.expandSteps)
		if !fit {
			overflow = true
		}
		for _, exp := range exps {
			if strings.Contains(exp, guardFetchMark) {
				if hit := g.keep(hit(ruleWebCode, "running code downloaded from the web", what, cut(script, 60))); hit != nil {
					return hit
				}
				continue
			}
			if seenExec[exp] {
				continue
			}
			seenExec[exp] = true
			acc := g.saveDirState()
			g.restoreDirState(before)
			eh, eOut := execFn(exp)
			out.merge(eOut)
			g.mergeCondDirState(acc)
			if eh != nil {
				return eh
			}
		}
		return nil
	}
	if h = tryVars(outerVars); h != nil {
		return h, out
	}
	if len(extraVars) > 0 {
		if h = tryVars(extraVars); h != nil {
			return h, out
		}
	}
	if overflow || refersToUnknownVar(script, outerVars) || refersToUnknownVar(script, extraVars) {
		if h = g.keep(unreadableScriptHit(what, script)); h != nil {
			return h, out
		}
	}
	return nil, out
}

// runStdinScripts checks all stdin heredoc and here-string scripts reaching a
// shell interpreter (bare, inside a compound group, or piped from cat/etc.).
func (g *guard) runStdinScripts(name string, scripts []stdinScript, depth int) (*guardHit, scriptOutput) {
	var out scriptOutput
	for _, sc := range scripts {
		if sc.overflow {
			if h := g.keep(hit(ruleGuard, "too many stdin scripts for the guard to read", name)); h != nil {
				return h, out
			}
			continue
		}
		body := sc.text
		if body == "" {
			continue
		}
		var h *guardHit
		var sOut scriptOutput
		what := name + " <<<"
		if sc.isHeredoc {
			what = name + " <<EOF"
		}
		run := func(s string) (*guardHit, scriptOutput) {
			return g.childIn(parseShell(s), depth+1, false, nil, nil)
		}
		if sc.expands {
			if sc.isHeredoc {
				body = unescapeHeredoc(body)
			}
			h, sOut = g.runExpandedScripts(what, body, g.cmdVars(), nil, run)
		} else {
			// Quoting only stops the outer shell expanding it; the inner
			// shell still evaluates the text.
			h, sOut = g.runEvaluated(what, body, func() (*guardHit, scriptOutput) { return run(body) })
		}
		out.merge(sOut)
		if h != nil {
			return h, out
		}
	}
	return nil, out
}

// simple checks one simple command whose name and arguments are given.
// ranBody reports whether simple executed an inline script body (shell -c,
// eval, or a shell stdin script) whose returned scriptOutput already reflects
// any stdin forwarding.
func (g *guard) simple(c *guardCmd, name string, args []string, depth int) (*guardHit, scriptOutput, bool) {
	if g.access != nil {
		if h := g.accessSimple(c, name, args, depth); h != nil {
			return h, scriptOutput{}, false
		}
	}
	if h := g.writes(c, name, args); h != nil {
		return h, scriptOutput{}, false
	}
	if name == "" {
		return nil, scriptOutput{}, false
	}
	if harness.IsApplyPatch(name) && g.access == nil {
		if h := g.patchHit(c, name, args); h != nil {
			return h, scriptOutput{}, false
		}
	}
	var out scriptOutput
	ranBody := false
	// Check downloaded-code-on-stdin before parsing literal stdin scripts so
	// `sh <<< "$(curl ...)"` and `S=$(curl ...); { sh; } <<< "$S"` report
	// ruleWebCode rather than ruleGuard on an unexpanded placeholder.
	if g.pipeFetch && readsStdinAsCode(name, args) {
		if h := g.keep(hit(ruleWebCode, "running code downloaded from the web", "… |", name)); h != nil {
			return h, out, ranBody
		}
	}
	if readsStdinShell(name, args) && len(g.pipeScripts) > 0 {
		h, sOut := g.runStdinScripts(name, g.pipeScripts, depth)
		out.merge(sOut)
		ranBody = true
		if h != nil {
			return h, out, true
		}
	}
	if g.subFetched && runsCodeArg(name, args, func(s string) bool { return strings.Contains(s, subPlaceholder) }) {
		if h := g.keep(hit(ruleWebCode, "running code downloaded from the web", name, "$(curl …)")); h != nil {
			return h, out, ranBody
		}
	}
	if runsCodeArg(name, args, func(s string) bool { return g.wordsTaint([]string{s}).fetched }) {
		if h := g.keep(hit(ruleWebCode, "running code downloaded from the web", name)); h != nil {
			return h, out, ranBody
		}
	}
	if name == "wp" {
		if h := g.keep(wpHit(args)); h != nil {
			return h, out, ranBody
		}
		h, wpOut := g.wpCheckHit(args, depth)
		out.merge(wpOut)
		return h, out, ranBody
	}
	remote := func(name string, args []string) *guardHit {
		h := remoteHit(name, args)
		if h != nil && g.remoteOK(c, name, args) {
			return nil
		}
		return h
	}
	rules := []func(string, []string) *guardHit{rootHit, g.installHit, remote, hostHit, g.looseHit, g.downloadHit}
	if g.access != nil {
		rules = nil // accessSimple judged it
	}
	for _, rule := range rules {
		if h := g.keep(rule(name, args)); h != nil {
			return h, out, ranBody
		}
	}
	switch {
	case shellNames[name]:
		h, shOut, ran := g.shellBody(args, depth)
		out.merge(shOut)
		return h, out, ranBody || ran
	case name == "eval":
		var extraVars map[string][]string
		if g.hasArgVars {
			extraVars = g.vars
		}
		h, evOut := g.runExpandedScripts("eval", strings.Join(args, " "), g.cmdVars(), extraVars, func(s string) (*guardHit, scriptOutput) {
			return g.scriptOut(parseShell(s), depth+1, g.pipeFetch, g.pipeFinds, g.pipeScripts)
		})
		out.merge(evOut)
		return h, out, true
	case name == "find":
		return g.findExec(args, depth), out, ranBody
	case name == "cd":
		g.chdir(args)
	case name == "pushd":
		g.pushd(args)
	case name == "popd":
		g.popd(args)
	case name == "for":
		g.recordFor(args)
	case name == "git":
		return g.keep(g.gitHit(args)), out, ranBody
	}
	return nil, out, ranBody
}

func (g *guard) recordFor(args []string) {
	// `for f; do` loops over the positional parameters.
	if len(args) == 1 && g.argFoundID > 0 {
		g.markFoundVar(args[0], g.argFoundID)
	}
	if len(args) < 3 || args[1] != "in" || args[0] == "" || !isShellVarStart(args[0][0]) {
		return
	}
	var vals []string
	unknown := false
	fetched := false
	for _, raw := range args[2:] {
		if strings.Contains(raw, subPlaceholder) {
			if g.subFetched {
				fetched = true
			}
			for _, id := range g.subFinds {
				g.markFoundVar(args[0], id)
			}
		}
		exps, fit := expandShellVars(raw, g.site.home, g.vars, false, &g.expandSteps)
		unknown = unknown || !fit
		for _, e := range exps {
			if strings.Contains(e, guardFetchMark) {
				fetched = true
				unknown = true
				continue
			}
			for _, id := range extractFoundTokens(e) {
				g.markFoundVar(args[0], id)
			}
			if !strings.Contains(e, "$") && !strings.Contains(e, subPlaceholder) && len(e) <= maxGuardVarVal {
				vals = append(vals, e)
			} else {
				unknown = true
			}
		}
	}
	g.setVarValues(args[0], vals, true)
	if unknown {
		g.markUnknown(args[0])
	}
	if fetched {
		g.markFetchedVar(args[0])
	}
}

// recordRead marks the variables read fills from input as unknown, and binds
// them to any find sources or fetched content feeding stdin.
func (g *guard) recordRead(args []string, foundIDs []int, fetched bool) {
	named := false
	mark := func(raw string) {
		base, _, _ := strings.Cut(raw, "[")
		if base != "" && isShellVarStart(base[0]) {
			named = true
			g.markUnknown(base)
			if fetched {
				g.markFetchedVar(base)
			}
			for _, id := range foundIDs {
				g.markFoundVar(base, id)
			}
		}
	}
	endOpts := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !endOpts && a == "--" {
			endOpts = true
			continue
		}
		if endOpts || len(a) < 2 || a[0] != '-' {
			mark(a)
			continue
		}
		// The first letter taking a value ends the cluster: -ra NAME, -rp TEXT.
		j := strings.IndexAny(a[1:], "adinNptu")
		if j < 0 {
			continue
		}
		letter, val := a[1+j], a[2+j:]
		if val == "" && i+1 < len(args) {
			i++
			val = args[i]
		}
		if letter == 'a' {
			mark(val)
		}
	}
	if !named {
		g.markUnknown("REPLY")
		if fetched {
			g.markFetchedVar("REPLY")
		}
		for _, id := range foundIDs {
			g.markFoundVar("REPLY", id)
		}
	}
}

// recordVarMutations marks shell variables modified by builtins that assign
// without `NAME=val` syntax (read, printf -v, mapfile/readarray, getopts,
// unset, source/., eval, let) so stale safe values cannot survive into later
// expansions. foundIDs and fetched describe stdin taint for read/mapfile/
// readarray; argTaint/subFetched/subFinds describe argument taint for printf -v.
func (g *guard) recordVarMutations(name string, args []string, foundIDs []int, fetched bool, argTaint scriptOutput, subFetched bool, subFinds []int) {
	markBase := func(raw string) {
		if base, _, _ := strings.Cut(raw, "["); base != "" && isShellVarStart(base[0]) {
			g.markUnknown(base)
		}
	}
	markTaintedBase := func(raw string, ids []int, isFetched bool) {
		if base, _, _ := strings.Cut(raw, "["); base != "" && isShellVarStart(base[0]) {
			g.markUnknown(base)
			if isFetched {
				g.markFetchedVar(base)
			}
			for _, id := range ids {
				g.markFoundVar(base, id)
			}
		}
	}
	markAll := func() {
		for k := range g.vars {
			g.markUnknown(k)
		}
	}
	switch name {
	case "read":
		g.recordRead(args, foundIDs, fetched)
	case "printf":
		pFetched := argTaint.fetched || subFetched
		pFinds := appendUniqueInts(append([]int(nil), argTaint.finds...), subFinds...)
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" || !strings.HasPrefix(a, "-") || a == "-" {
				break
			}
			if a == "-v" && i+1 < len(args) {
				i++
				markTaintedBase(args[i], pFinds, pFetched)
			} else if strings.HasPrefix(a, "-v") && len(a) > 2 {
				markTaintedBase(a[2:], pFinds, pFetched)
			}
		}
	case "mapfile", "readarray":
		sc := scanArgs(args, "dnOsuCc")
		if len(sc.pos) > 0 {
			markTaintedBase(sc.pos[0], foundIDs, fetched)
		} else {
			g.markUnknown("MAPFILE")
			if fetched {
				g.markFetchedVar("MAPFILE")
			}
			for _, id := range foundIDs {
				g.markFoundVar("MAPFILE", id)
			}
		}
	case "getopts":
		if len(args) >= 2 {
			markBase(args[1])
		}
		g.markUnknown("OPTARG")
		g.markUnknown("OPTIND")
	case "unset":
		sc := scanArgs(args, "")
		if sc.flags["-f"] && !sc.flags["-v"] {
			return
		}
		for _, p := range sc.pos {
			markBase(p)
		}
	case "source", ".":
		markAll()
	case "eval":
		for _, a := range args {
			if strings.Contains(a, "$") || strings.Contains(a, subPlaceholder) {
				markAll()
				return
			}
		}
	case "let":
		for _, a := range args {
			s := strings.TrimSpace(a)
			s = strings.TrimPrefix(strings.TrimPrefix(s, "++"), "--")
			j := 0
			for j < len(s) && (j == 0 && isShellVarStart(s[j]) || j > 0 && isShellVarChar(s[j])) {
				j++
			}
			if j > 0 {
				rest := strings.TrimSpace(s[j:])
				if strings.HasPrefix(rest, "=") || strings.HasPrefix(rest, "+=") || strings.HasPrefix(rest, "-=") ||
					strings.HasPrefix(rest, "*=") || strings.HasPrefix(rest, "/=") || strings.HasPrefix(rest, "%=") ||
					strings.HasPrefix(rest, "++") || strings.HasPrefix(rest, "--") ||
					strings.HasPrefix(strings.TrimSpace(a), "++") || strings.HasPrefix(strings.TrimSpace(a), "--") {
					g.markUnknown(s[:j])
				}
			}
		}
	}
}

// shellBody checks the script given to `bash -c`.
func (g *guard) shellBody(args []string, depth int) (*guardHit, scriptOutput, bool) {
	script, hasC, _, _ := shellFlagScan(args)
	if !hasC || script == "" {
		return nil, scriptOutput{}, false
	}
	if g.argFoundID > 0 {
		// Any positional parameter may hold a found path.
		script = rePositional.ReplaceAllLiteralString(script, guardFoundToken(g.argFoundID))
	}
	var extraVars map[string][]string
	if g.hasArgVars {
		extraVars = g.vars
	}
	// The script's commands share the caller's stdin, as eval's do.
	h, out := g.runExpandedScripts("sh -c", script, g.cmdVars(), extraVars, func(s string) (*guardHit, scriptOutput) {
		return g.childIn(parseShell(s), depth+1, g.pipeFetch, g.pipeFinds, g.pipeScripts)
	})
	return h, out, true
}

// guardFoundPrefix is the prefix of sentinel tokens standing for a path find
// hands a command (via -exec {}, xargs, read, mapfile, or $(find ...)). Each
// token encodes a 1-based index into g.foundSources so concurrent or nested
// finds never overwrite each other's roots.
const guardFoundPrefix = "__wp_found_"

func guardFoundToken(id int) string {
	return guardFoundPrefix + strconv.Itoa(id) + "__"
}

func parseFoundToken(cleaned string) (int, bool) {
	rest, ok := strings.CutPrefix(cleaned, guardFoundPrefix)
	if !ok {
		return 0, false
	}
	num, _, ok := strings.Cut(rest, "__")
	if !ok {
		return 0, false
	}
	id, err := strconv.Atoi(num)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

var rePositional = lazyre.New(`\$(\{[0-9@*][^}]*\}|[0-9@*])`)

// foundSource is one find invocation's starting roots, candidate working
// directories, and whether its expression narrowed the paths emitted.
type foundSource struct {
	roots       []string
	dirs        []string
	dirOverflow bool
	lost        bool
	filtered    bool
}

func (g *guard) addFoundSource(roots []string, filtered bool) int {
	if len(roots) == 0 {
		return 0
	}
	g.foundSources = append(g.foundSources, foundSource{
		roots:       append([]string(nil), roots...),
		dirs:        g.candidateDirs(),
		dirOverflow: g.dirOverflow,
		lost:        g.lost,
		filtered:    filtered,
	})
	return len(g.foundSources)
}

// onFound checks words as a command run on the paths find source id lists:
// writing one of them (as writeTargets and redirects tell) counts as a write
// anywhere under the source's roots.
func (g *guard) onFound(words []string, open []bool, id, depth int) *guardHit {
	if len(words) == 0 || id <= 0 {
		return nil
	}
	saved := g.argFoundID
	g.argFoundID = id
	defer func() { g.argFoundID = saved }()
	return g.child([]*guardCmd{{Words: words, Open: open}}, depth)
}

// foundWriteHit checks a write to a path emitted by find source id against its
// roots. Unfiltered finds yield every entry under their roots (so any mutation
// other than writeEmptyDir escalates to writeDestroyTree, matching unfiltered
// `find . -delete`); filtered finds check as writeSubtree.
func (g *guard) foundWriteHit(id int, mode writeMode) *guardHit {
	if id <= 0 || id > len(g.foundSources) {
		return nil
	}
	if g.foundDepth > guardMaxDepth {
		return hit(ruleGuard, "nested find too deep for the guard to read", "find")
	}
	src := g.foundSources[id-1]
	dir, altDirs, dirOverflow, lost := g.dir, g.altDirs, g.dirOverflow, g.lost
	if len(src.dirs) > 0 {
		g.dir = src.dirs[0]
		g.altDirs = src.dirs[1:]
	}
	g.dirOverflow = src.dirOverflow
	g.lost = src.lost
	g.foundDepth++
	defer func() {
		g.dir, g.altDirs, g.dirOverflow, g.lost = dir, altDirs, dirOverflow, lost
		g.foundDepth--
	}()
	if mode != writeEmptyDir {
		if !src.filtered {
			mode = writeDestroyTree
		} else {
			mode = writeSubtree
		}
	}
	return g.checkWriteTargets(modeTargets(mode, src.roots))
}

// findExec checks the commands find -exec runs.
func (g *guard) findExec(args []string, depth int) *guardHit {
	roots, exprIdx := findRoots(args)
	id := 0
	tok := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-exec", "-execdir", "-ok", "-okdir":
			if id == 0 {
				id = g.addFoundSource(roots, findHasFilter(args, exprIdx))
				if id == 0 {
					return nil
				}
				tok = guardFoundToken(id)
			}
			j := i + 1
			for j < len(args) && args[j] != ";" && args[j] != "+" {
				j++
			}
			words := make([]string, 0, j-i-1)
			for _, w := range args[i+1 : j] {
				words = append(words, strings.ReplaceAll(w, "{}", tok))
			}
			var open []bool
			if len(g.open) == len(args) {
				open = g.open[i+1 : j]
			}
			if h := g.onFound(words, open, id, depth+1); h != nil {
				return h
			}
			i = j
		}
	}
	return nil
}

func (g *guard) recordOldDirs(prev []string, prevLost bool) {
	if g.condDepth > 0 {
		var over bool
		g.oldDirs, over = appendUniqueDirs(g.oldDirs, "", prev...)
		if prevLost || over || len(prev) == 0 {
			g.oldKnown = false
		}
		return
	}
	var over bool
	g.oldDirs, over = appendUniqueDirs(nil, "", prev...)
	g.oldKnown = !prevLost && len(prev) > 0 && !over
	if g.vars != nil {
		delete(g.vars, "OLDPWD")
	}
}

func (g *guard) setCurrentDirs(resolved []string, clearLost bool) {
	if len(resolved) == 0 {
		g.foldKnownDirsOnLost(false)
		return
	}
	if g.condDepth > 0 {
		// Inside a conditional/branching group (if/elif/else, case, while, for),
		// accumulate directories monotonically so a later branch's `cd /tmp`
		// never erases an earlier branch's `cd /etc`, and relative `cd` in a
		// later branch resolves from every reachable directory (including the
		// group entry directory).
		prev := g.candidateDirs()
		g.dir = resolved[0]
		var over1, over2 bool
		g.altDirs, over1 = appendUniqueDirs(nil, g.dir, prev...)
		g.altDirs, over2 = appendUniqueDirs(g.altDirs, g.dir, resolved[1:]...)
		if over1 || over2 {
			g.dirOverflow = true
		}
		return
	}
	g.dir = resolved[0]
	var over bool
	g.altDirs, over = appendUniqueDirs(nil, g.dir, resolved[1:]...)
	if clearLost {
		g.dirOverflow = over
		g.lost = false
	} else if over {
		g.dirOverflow = true
	}
}

func (g *guard) cdpathEntries() ([]string, bool) {
	if g.vars != nil {
		if vs, ok := g.vars["CDPATH"]; ok {
			var out []string
			unknown := false
			for _, v := range vs {
				if v == guardUnknownVal || v == guardFetchMark || strings.Contains(v, "$") || strings.Contains(v, subPlaceholder) {
					unknown = true
					continue
				}
				if v == "" {
					continue
				}
				for _, entry := range filepath.SplitList(v) {
					if !slices.Contains(out, entry) {
						out = append(out, entry)
					}
				}
			}
			return out, unknown
		}
	}
	if env := os.Getenv("CDPATH"); env != "" {
		return filepath.SplitList(env), false
	}
	return nil, false
}

// resolveDirTarget expands raw and resolves it against candidateDirs (plus
// CDPATH entries when useCDPATH is true). allAbs reports whether every
// expansion was an absolute/home path (so an unconditional cd can clear lost).
func (g *guard) resolveDirTarget(raw string, useCDPATH bool) (resolved []string, allAbs bool, lost bool) {
	exps := g.expandPaths(raw, false)
	if len(exps) == 0 {
		return nil, false, true
	}
	prev := g.candidateDirs()
	var cdpaths []string
	var cdpathUnknown bool
	if useCDPATH {
		cdpaths, cdpathUnknown = g.cdpathEntries()
	}
	allAbs = true
	add := func(p string) {
		if p != "" && !slices.Contains(resolved, p) {
			resolved = append(resolved, p)
		}
	}
	for _, exp := range exps {
		if exp == "" {
			allAbs = false
			if useCDPATH {
				// In bash, `cd ""` is a no-op that stays in the current directory.
				for _, d := range prev {
					add(d)
				}
			} else {
				lost = true
			}
			continue
		}
		if strings.Contains(exp, "$") || strings.Contains(exp, subPlaceholder) {
			allAbs = false
			lost = true
			continue
		}
		if filepath.IsAbs(exp) || exp == "~" || strings.HasPrefix(exp, "~/") {
			if p := g.site.resolve(g.dir, exp); p != "" {
				add(p)
			} else {
				lost = true
			}
			continue
		}
		allAbs = false
		for _, d := range prev {
			if p := g.site.resolve(d, exp); p != "" {
				add(p)
			} else {
				lost = true
			}
		}
		if useCDPATH && exp != "." && exp != ".." && !strings.HasPrefix(exp, "./") && !strings.HasPrefix(exp, "../") {
			if cdpathUnknown {
				lost = true
			}
			for _, cpDir := range cdpaths {
				if cpDir == "" {
					continue // empty CDPATH entry means cwd, already resolved above
				}
				if filepath.IsAbs(cpDir) || cpDir == "~" || strings.HasPrefix(cpDir, "~/") {
					if base := g.site.resolve(g.dir, cpDir); base != "" {
						add(g.site.resolve(base, exp))
					}
					continue
				}
				for _, d := range prev {
					if base := g.site.resolve(d, cpDir); base != "" {
						add(g.site.resolve(base, exp))
					}
				}
			}
		}
	}
	if len(resolved) == 0 {
		lost = true
	}
	return resolved, allAbs, lost
}

// chdirOld handles `cd -` using tracked OLDPWD candidates (g.oldDirs and any
// explicit OLDPWD assignment in g.vars).
func (g *guard) chdirOld() {
	var targets []string
	add := func(p string) {
		if p != "" && !slices.Contains(targets, p) {
			targets = append(targets, p)
		}
	}
	lost := false
	hasExplicit := false
	if g.vars != nil {
		if vs, ok := g.vars["OLDPWD"]; ok {
			hasExplicit = true
			for _, v := range vs {
				if v == "" || v == guardUnknownVal || v == guardFetchMark || strings.Contains(v, "$") || strings.Contains(v, subPlaceholder) {
					lost = true
					continue
				}
				if p := g.site.resolve(g.dir, v); p != "" {
					add(p)
				} else {
					lost = true
				}
			}
		}
	}
	if !hasExplicit || g.condDepth > 0 {
		for _, d := range g.oldDirs {
			add(d)
		}
		if !g.oldKnown {
			lost = true
		}
	}
	prev := g.candidateDirs()
	prevLost := g.lost || g.dirOverflow
	if len(targets) == 0 {
		g.foldKnownDirsOnLost(false)
		return
	}
	g.recordOldDirs(prev, prevLost)
	g.setCurrentDirs(targets, !lost)
	if lost {
		g.foldKnownDirsOnLost(false)
	}
}

func (g *guard) chdir(args []string) {
	sc := scanArgs(args, "")
	if len(sc.pos) >= 2 {
		// Zsh two-argument `cd old new` substitutes inside $PWD.
		g.foldKnownDirsOnLost(false)
		return
	}
	target := "$HOME"
	if len(sc.pos) == 1 {
		target = sc.pos[0]
	}
	if target == "-" {
		g.chdirOld()
		return
	}
	if strings.Contains(target, "$") {
		exps := g.expandPaths(target, false)
		if len(exps) == 1 && exps[0] == "-" {
			g.chdirOld()
			return
		}
		if slices.Contains(exps, "-") {
			g.foldKnownDirsOnLost(false)
			return
		}
	}
	prev := g.candidateDirs()
	prevLost := g.lost || g.dirOverflow
	resolved, allAbs, lost := g.resolveDirTarget(target, true)
	if len(resolved) == 0 {
		g.oldKnown = false
		g.foldKnownDirsOnLost(false)
		return
	}
	if lost {
		// If the cd may have failed (unresolved expansion), OLDPWD may still
		// hold its prior value; union prev into oldDirs and mark oldKnown false.
		g.oldDirs, _ = appendUniqueDirs(g.oldDirs, "", prev...)
		g.oldKnown = false
	} else {
		g.recordOldDirs(prev, prevLost)
	}
	g.setCurrentDirs(resolved, allAbs && !lost)
	if lost {
		g.foldKnownDirsOnLost(false)
	}
}

// chdirLiteral moves g's working directory for `env -C DIR` / `env --chdir DIR`
// without touching OLDPWD, DIRSTACK, or CDPATH and without treating "-" as OLDPWD.
func (g *guard) chdirLiteral(target string) {
	if target == "" {
		g.foldKnownDirsOnLost(false)
		return
	}
	resolved, allAbs, lost := g.resolveDirTarget(target, false)
	if len(resolved) == 0 {
		g.foldKnownDirsOnLost(false)
		return
	}
	g.setCurrentDirs(resolved, allAbs && !lost)
	if lost {
		g.foldKnownDirsOnLost(false)
	}
}

func parseDirStackIndex(s string) (byte, int, bool) {
	if len(s) < 2 || (s[0] != '+' && s[0] != '-') {
		return 0, 0, false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, 0, false
		}
	}
	n, err := strconv.Atoi(s[1:])
	if err != nil {
		return 0, 0, false
	}
	return s[0], n, true
}

func parseDirStackArgs(args []string) (noChdir, afterDashDash bool, operands []string, badFlag bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !afterDashDash && a == "--" {
			afterDashDash = true
			continue
		}
		if !afterDashDash && strings.HasPrefix(a, "-") && len(a) > 1 {
			if _, _, ok := parseDirStackIndex(a); ok {
				operands = append(operands, a)
				continue
			}
			for j := 1; j < len(a); j++ {
				switch a[j] {
				case 'n':
					noChdir = true
				case 'q', 'L', 'P':
					// zsh pushd/popd flags that take no argument
				default:
					badFlag = true
				}
			}
			continue
		}
		operands = append(operands, a)
	}
	return noChdir, afterDashDash, operands, badFlag
}

func (g *guard) pushStackSlot(slot []string, unknown bool) {
	var cp []string
	if len(slot) > 0 {
		cp = append([]string(nil), slot...)
	}
	g.dirStack = append([][]string{cp}, g.dirStack...)
	if unknown || len(cp) == 0 {
		g.stackLost = true
	}
	if len(g.dirStack) > maxGuardDirStack {
		// Fold evicted entries into the bottom slot and mark stackLost so
		// protected directories pushed deep on the stack are never dropped.
		tail := g.dirStack[maxGuardDirStack-1]
		for _, dropped := range g.dirStack[maxGuardDirStack:] {
			tail, _ = appendUniqueDirs(tail, "", dropped...)
		}
		g.dirStack[maxGuardDirStack-1] = tail
		g.dirStack = g.dirStack[:maxGuardDirStack]
		g.stackLost = true
	}
}

func (g *guard) pushd(args []string) {
	noChdir, afterDashDash, operands, badFlag := parseDirStackArgs(args)
	if badFlag || len(operands) > 1 {
		if noChdir {
			g.stackLost = true
		} else {
			g.foldKnownDirsOnLost(true)
		}
		return
	}
	// Bare `pushd` swaps the top two stack entries (DIRSTACK[0] and DIRSTACK[1]).
	if len(operands) == 0 {
		if noChdir {
			return
		}
		if g.stackLost || len(g.dirStack) == 0 || len(g.dirStack[0]) == 0 {
			g.foldKnownDirsOnLost(true)
			return
		}
		cur := g.candidateDirs()
		prevLost := g.lost || g.dirOverflow
		top := g.dirStack[0]
		g.dirStack[0] = append([]string(nil), cur...)
		if prevLost {
			g.stackLost = true
		}
		g.recordOldDirs(cur, prevLost)
		g.setCurrentDirs(top, !g.stackLost)
		return
	}
	op := operands[0]
	// Check for +N / -N rotation (including when expanded from a tracked var).
	if !afterDashDash {
		rotOp := op
		if strings.Contains(op, "$") || strings.Contains(op, subPlaceholder) {
			exps := g.expandPaths(op, false)
			if len(exps) == 1 && !strings.Contains(exps[0], "$") && !strings.Contains(exps[0], subPlaceholder) {
				rotOp = exps[0]
			} else {
				for _, e := range exps {
					if _, _, ok := parseDirStackIndex(e); ok || e == "-" {
						if noChdir {
							g.stackLost = true
						} else {
							g.foldKnownDirsOnLost(true)
						}
						return
					}
				}
			}
		}
		if sign, idx, ok := parseDirStackIndex(rotOp); ok {
			n := 1 + len(g.dirStack)
			rotIdx := idx
			if sign == '-' {
				rotIdx = n - 1 - idx
			}
			if g.stackLost || rotIdx < 0 || rotIdx >= n {
				if noChdir {
					g.stackLost = true
				} else {
					g.foldKnownDirsOnLost(true)
				}
				return
			}
			full := make([][]string, 0, n)
			full = append(full, g.candidateDirs())
			full = append(full, g.dirStack...)
			rot := make([][]string, 0, n)
			rot = append(rot, full[rotIdx:]...)
			rot = append(rot, full[:rotIdx]...)
			if noChdir {
				g.dirStack = cloneDirStack(rot[1:])
				return
			}
			cur := g.candidateDirs()
			prevLost := g.lost || g.dirOverflow
			next := rot[0]
			g.dirStack = cloneDirStack(rot[1:])
			if prevLost {
				g.stackLost = true
			}
			if len(next) == 0 {
				g.foldKnownDirsOnLost(true)
				return
			}
			g.recordOldDirs(cur, prevLost)
			g.setCurrentDirs(next, !g.stackLost)
			return
		}
		if rotOp == "-" {
			// Zsh treats `pushd -` as OLDPWD; bash treats it as literal "-".
			if noChdir {
				g.pushStackSlot(g.oldDirs, !g.oldKnown)
			} else {
				g.pushStackSlot(g.candidateDirs(), g.lost || g.dirOverflow)
				g.chdirOld()
			}
			return
		}
	}
	if noChdir {
		resolved, _, lost := g.resolveDirTarget(op, true)
		g.pushStackSlot(resolved, lost)
		return
	}
	prev := g.candidateDirs()
	prevLost := g.lost || g.dirOverflow
	resolved, allAbs, lost := g.resolveDirTarget(op, true)
	g.pushStackSlot(prev, prevLost || lost || len(resolved) == 0)
	if len(resolved) == 0 {
		g.oldKnown = false
		g.foldKnownDirsOnLost(true)
		return
	}
	if lost {
		g.oldDirs, _ = appendUniqueDirs(g.oldDirs, "", prev...)
		g.oldKnown = false
	} else {
		g.recordOldDirs(prev, prevLost)
	}
	g.setCurrentDirs(resolved, allAbs && !lost)
	if lost {
		g.foldKnownDirsOnLost(true)
	}
}

func (g *guard) popd(args []string) {
	noChdir, afterDashDash, operands, badFlag := parseDirStackArgs(args)
	if badFlag || afterDashDash || len(operands) > 1 {
		if noChdir {
			g.stackLost = true
		} else {
			g.foldKnownDirsOnLost(true)
		}
		return
	}
	sign := byte('+')
	idx := 0
	if len(operands) == 1 {
		raw := operands[0]
		if strings.Contains(raw, "$") || strings.Contains(raw, subPlaceholder) {
			exps := g.expandPaths(raw, false)
			if len(exps) != 1 {
				if noChdir {
					g.stackLost = true
				} else {
					g.foldKnownDirsOnLost(true)
				}
				return
			}
			raw = exps[0]
		}
		var ok bool
		sign, idx, ok = parseDirStackIndex(raw)
		if !ok {
			if noChdir {
				g.stackLost = true
			} else {
				g.foldKnownDirsOnLost(true)
			}
			return
		}
	}
	n := 1 + len(g.dirStack)
	popIdx := idx
	if sign == '-' {
		popIdx = n - 1 - idx
	}
	if g.stackLost || len(g.dirStack) == 0 || popIdx < 0 || popIdx >= n {
		if noChdir {
			g.stackLost = true
		} else {
			g.foldKnownDirsOnLost(true)
		}
		return
	}
	if noChdir {
		// In bash, `popd -n` / `popd -n +0` removes DIRSTACK[1] without changing cwd.
		rm := 0
		if popIdx > 0 {
			rm = popIdx - 1
		}
		g.dirStack = append(g.dirStack[:rm], g.dirStack[rm+1:]...)
		return
	}
	if popIdx > 0 {
		rm := popIdx - 1
		g.dirStack = append(g.dirStack[:rm], g.dirStack[rm+1:]...)
		return
	}
	prev := g.candidateDirs()
	prevLost := g.lost || g.dirOverflow
	next := g.dirStack[0]
	g.dirStack = g.dirStack[1:]
	if len(next) == 0 {
		g.foldKnownDirsOnLost(true)
		return
	}
	g.recordOldDirs(prev, prevLost)
	g.setCurrentDirs(next, true)
}

// stateWhy is the refusal for writing the CLI's state file, or feeding its
// session hook a made-up prompt (WP-277).
const stateWhy = "changing Waypoint's local state, which marks a session autopilot drives as unattended and holds the quota guard's counts and stops"

// wpHit: the things wp's arguments can do to the guard: remove its hooks, or
// run any hidden hook handler by hand (which could clear autopilot's mark,
// reset burn/quota state, or execute /wp exe commands).
func wpHit(args []string) *guardHit {
	if len(args) == 0 {
		return nil
	}
	// Local consent to run server-defined commands is a person's to give
	// (audit 2540.1).
	runner := false
	for _, a := range args {
		runner = runner || a == "runner"
		flag, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if runner && (a == "trust-pretask" || strings.HasPrefix(a, "-") && flag == "trust-pretask-repo") {
			return hit(ruleGuard, "changing which custom pre-task commands this machine trusts", "wp runner", a)
		}
	}
	// The words wp runs: an alias, or a task or issue prefix, still runs hook.
	if words, _ := commandWords(args); len(words) > 0 && findCommand(words[0]) == hookCmd {
		if len(words) > 1 {
			if s := hookCmd.sub(words[1]); s != nil && s.hidden {
				return hit(ruleGuard, stateWhy, "wp hook", words[1])
			}
		}
		for _, a := range words[1:] {
			if setsBoolFlag(a, "uninstall") {
				return hit(ruleGuard, "removing Waypoint's hooks, which include the guard", "wp hook", a)
			}
		}
	}
	return nil
}

// wpShellHit judges a shell script executed by a wp flag (--setup, --check).
func (g *guard) wpShellHit(what, script string, depth int) (*guardHit, scriptOutput) {
	if strings.Contains(script, subPlaceholder) && g.subFetched {
		if h := g.keep(hit(ruleWebCode, "running code downloaded from the web", what, "$(curl …)")); h != nil {
			return h, scriptOutput{}
		}
	}
	return g.runExpandedScripts(what, script, g.cmdVars(), nil, func(s string) (*guardHit, scriptOutput) {
		return g.childIn(parseShell(s), depth+1, g.pipeFetch, g.pipeFinds, g.pipeScripts)
	})
}

// wpCheckHit checks commands run by `wp ship --check CMD` (and its aliases).
func (g *guard) wpCheckHit(args []string, depth int) (*guardHit, scriptOutput) {
	wpWords, _ := commandWords(args)
	if len(wpWords) == 0 || findCommand(wpWords[0]) != shipCmd {
		return nil, scriptOutput{}
	}
	var out scriptOutput
	for _, cmd := range wpFlagValues(wpWords[1:], shipValuedFlags, "check") {
		h, cOut := g.wpShellHit("wp ship --check", cmd, depth)
		out.merge(cOut)
		if h != nil {
			return h, out
		}
	}
	return nil, out
}

// setsBoolFlag: a is Go's boolean flag name, set (-name, --name) or given a
// value other than false (-name=true, --name=1).
func setsBoolFlag(a, name string) bool {
	f, ok := strings.CutPrefix(a, "--")
	if !ok {
		if f, ok = strings.CutPrefix(a, "-"); !ok {
			return false
		}
	}
	k, v, hasValue := strings.Cut(f, "=")
	if k != name {
		return false
	}
	if !hasValue {
		return true
	}
	b, err := strconv.ParseBool(v)
	return err != nil || b
}

// wpWriteTargets are the files a wp command writes where it's told to:
// wp env read|get -o FILE (Go flags: -o F, -o=F, --o F, --o=F), checked
// like curl -o's.
func wpWriteTargets(args []string) []string {
	i := -1
	for k := 0; k+1 < len(args); k++ {
		if args[k] == "env" && (args[k+1] == "read" || args[k+1] == "get") {
			i = k
			break
		}
	}
	if i < 0 {
		return nil
	}
	var out []string
	rest := args[i+2:]
	for j := 0; j < len(rest); j++ {
		a := rest[j]
		if a == "--" {
			break
		}
		switch {
		case a == "-o" || a == "--o":
			if j+1 < len(rest) {
				j++
				out = append(out, rest[j])
			}
		case strings.HasPrefix(a, "-o=") || strings.HasPrefix(a, "--o="):
			_, v, _ := strings.Cut(a, "=")
			out = append(out, v)
		}
	}
	return out
}

func rootHit(name string, args []string) *guardHit {
	switch name {
	case "sudo", "su", "doas", "pkexec", "run0", "sudoedit":
		return hit(ruleRoot, "running as root", name, firstWords(args, 3))
	}
	return nil
}

func firstWords(args []string, n int) string {
	if len(args) > n {
		args = args[:n]
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = quoteArg(a)
	}
	return strings.Join(quoted, " ")
}

// readOnlyVerbs are what a system package manager does without changing anything.
var readOnlyVerbs = map[string]bool{"list": true, "show": true, "search": true, "policy": true, "info": true, "depends": true, "rdepends": true,
	"version": true, "--version": true, "-v": true, "-h": true, "--help": true, "help": true, "outdated": true, "deps": true, "config": true, "--prefix": true}

// installHit: software installed from outside the repository.
func (g *guard) installHit(name string, args []string) *guardHit {
	const reason = "installing software"
	h := func() *guardHit { return hit(ruleInstall, reason, name, firstWords(args, 3)) }
	first := ""
	if sc := scanArgs(args, ""); len(sc.pos) > 0 {
		first = sc.pos[0]
	}
	switch name {
	case "apt", "apt-get", "aptitude", "dnf", "dnf5", "microdnf", "yum", "zypper", "brew", "snap", "flatpak", "port":
		if len(args) > 0 && !readOnlyVerbs[first] && !readOnlyVerbs[args[0]] {
			return h()
		}
	case "dpkg":
		for _, a := range args {
			if a == "-i" || a == "--install" || a == "-R" || a == "--unpack" || a == "--recursive" {
				return h()
			}
		}
	case "rpm":
		for _, a := range args {
			if (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && !strings.Contains(a, "q") && strings.ContainsAny(a, "iUF")) || a == "--install" || a == "--upgrade" {
				return h()
			}
		}
	case "apk":
		if first == "add" || first == "upgrade" || first == "fix" {
			return h()
		}
	case "pacman", "yay", "paru":
		for _, a := range args {
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 && strings.ContainsRune("SUR", rune(a[1])) {
				return h()
			}
		}
	case "nix-env":
		if sc := scanArgs(args, ""); !sc.flags["-q"] && !sc.flags["--query"] {
			return h()
		}
	case "nix":
		if first == "profile" && contains(args, "install") {
			return h()
		}
	case "pipx":
		if first != "" && first != "list" {
			return h()
		}
	case "uvx", "bunx":
		return h()
	case "uv":
		if len(args) >= 2 && (args[0] == "pip" && args[1] == "install" || args[0] == "tool" && (args[1] == "install" || args[1] == "run")) || first == "add" {
			return h()
		}
	case "poetry", "pdm", "rye":
		if first == "add" {
			return h()
		}
	case "conda", "mamba", "micromamba":
		if first == "install" || first == "create" || first == "update" {
			return h()
		}
	case "npm", "pnpm", "yarn", "bun":
		if pmInstalls(name, args) {
			return h()
		}
		if lockfileInstall(name, args) && !g.lost && !g.dirOverflow && len(g.altDirs) == 0 && g.dir != "" {
			if g.installedDirs == nil {
				g.installedDirs = map[string]bool{}
			}
			g.installedDirs[g.dir] = true
		}
		if rest, where, ok := pmExec(name, args); ok {
			verb := " exec"
			if name == "bun" {
				verb = " x"
			}
			return g.npxHit(name+verb, append(where, rest...))
		}
	case "npx":
		return g.npxHit(name, args)
	case "go":
		if first == "install" || first == "get" {
			return h()
		}
		if first == "run" || first == "tool" {
			for _, p := range scanArgs(args, "").pos[1:] {
				if strings.Contains(p, "@") {
					return h()
				}
			}
		}
	case "cargo":
		if first == "install" || first == "add" || first == "binstall" {
			return h()
		}
	case "gem":
		if first == "install" || first == "update" {
			return h()
		}
	case "composer":
		if first == "require" || first == "global" {
			return h()
		}
	case "bundle":
		if first == "add" {
			return h()
		}
	case "docker", "podman":
		sc := scanArgs(args, "")
		if len(sc.pos) > 0 && sc.pos[0] == "pull" {
			if !g.trustedImageRefs(sc.pos[1:]) {
				return h()
			}
		} else if len(sc.pos) > 1 && sc.pos[0] == "image" && sc.pos[1] == "pull" {
			if !g.trustedImageRefs(sc.pos[2:]) {
				return h()
			}
		} else if len(sc.pos) > 1 && sc.pos[0] == "compose" && sc.pos[1] == "pull" {
			return h()
		}
	default:
		if rePip.MatchString(name) && first == "install" && pipAddsPackages(args[1:]) {
			return h()
		}
		if rePython.MatchString(name) {
			for i, a := range args {
				if a == "-m" && i+2 < len(args) && args[i+1] == "pip" && args[i+2] == "install" && pipAddsPackages(args[i+3:]) || a == "-m" && i+1 < len(args) && args[i+1] == "uv" {
					return h()
				}
			}
		}
	}
	return nil
}

func (g *guard) trustedImageRefs(refs []string) bool {
	if len(refs) == 0 {
		return false
	}
	for _, ref := range refs {
		slash := strings.IndexByte(ref, '/')
		if slash <= 0 {
			return false
		}
		reg := ref[:slash]
		if !strings.ContainsAny(reg, ".:") && !strings.EqualFold(reg, "localhost") {
			return false
		}
		if !g.hostOK(g.urlHost("https://" + reg)) {
			return false
		}
	}
	return true
}

func agentCLIReadOnly(name string, args []string) bool {
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-v" || args[0] == "-h" || args[0] == "--help") {
		return true
	}
	if (name == "claude" || name == "opencode") && len(args) == 2 && !strings.HasPrefix(args[0], "-") && (args[1] == "--help" || args[1] == "-h") {
		return true
	}
	if name == "claude" {
		if len(args) == 2 && args[0] == "auto-mode" && args[1] == "defaults" {
			return true
		}
		if len(args) >= 2 && len(args) <= 3 && args[0] == "plugin" && args[1] == "validate" {
			if len(args) == 2 || !strings.HasPrefix(args[2], "-") || args[2] == "-h" || args[2] == "--help" {
				return true
			}
		}
	}
	return false
}

// pipAddsPackages: a pip install names packages, not only the repo's own
// requirement files and local checkouts (-r FILE, -c FILE, -e ., .), which
// are the project's own like a bare npm install.
func pipAddsPackages(args []string) bool {
	local := func(p string) bool { return p == "." || strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../") }
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-r" || a == "--requirement" || a == "-c" || a == "--constraint":
			i++
		case strings.HasPrefix(a, "--requirement=") || strings.HasPrefix(a, "--constraint=") || strings.HasPrefix(a, "-r") && len(a) > 2:
		case a == "-e" || a == "--editable":
			if i++; i < len(args) && !local(args[i]) {
				return true
			}
		case strings.HasPrefix(a, "-"):
		case !local(a):
			return true
		}
	}
	return false
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// pmInstalls: an npm-style install of a package, or a global one. A bare
// install (from the lockfile) is the project's own.
func pmInstalls(name string, args []string) bool {
	sc := scanArgs(args, "wC", "--prefix", "--workspace", "--cwd", "--filter", "--dir", "--registry", "--cache", "--userconfig", "--loglevel", "--tag")
	global := sc.flags["-g"] || sc.flags["--global"] || contains(sc.val["--location"], "global")
	verb, pkgs := "", []string(nil)
	if len(sc.pos) > 0 {
		verb, pkgs = sc.pos[0], sc.pos[1:]
	}
	switch verb {
	case "install", "i", "add", "isntall", "in", "ins":
		return len(pkgs) > 0 || global || verb == "add"
	case "update", "upgrade", "up", "uninstall", "remove", "rm", "link", "ln":
		return global
	case "dlx", "create":
		return true
	case "init", "innit":
		return name == "npm" && len(pkgs) > 0
	case "global":
		return name == "yarn"
	}
	return false
}

// pmValueFlags are a package manager's long options that take a value.
var pmValueFlags = []string{"--prefix", "--workspace", "--cwd", "--filter", "--dir", "--registry", "--cache", "--userconfig", "--loglevel", "--tag", "--call"}

// pmExec: the arguments after `npm exec` (npm x, bun x), which work like
// npx's, and the options before the verb that say where it looks (--prefix,
// -C, --workspace, -w) or what it fetches (--package, --yes), in any
// spelling npm takes (npmOpt). pnpm exec and yarn exec only run what is
// installed, so they never fetch (WP-856). A word after an option the guard
// doesn't know may be its value (npm --otp 123 exec X), so the verb is
// looked for past it; exec or x there is taken as the verb, which is the
// safe reading. bun's options before x are its runtime's, not npm's: of
// them bun x honors only --no-install (its -p is --print, and it ignores
// --cwd), so that is the one passed on.
func pmExec(name string, args []string) (rest, where []string, ok bool) {
	if name != "npm" && name != "bun" {
		return nil, nil, false
	}
	value := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		maybeValue := value
		value = false
		switch {
		case a == "--":
			return nil, nil, false
		case a == "exec" || a == "x":
			return args[i+1:], where, true
		case name == "bun" && strings.HasPrefix(a, "-") && a != "-":
			if a == "--no-install" {
				where = append(where, a)
			}
			value = !strings.Contains(a, "=")
		case strings.HasPrefix(a, "-") && a != "-":
			o := readNpmOpt(a, "npm")
			if o.follow {
				where = append(where, a)
			}
			switch {
			case o.takes && !o.hasVal && i+1 < len(args):
				i++
				if o.follow {
					where = append(where, args[i])
				}
			case o.known:
			case strings.HasPrefix(a, "--"):
				value = !o.hasVal && !npmSwitches[a] && !strings.HasPrefix(a, "--no-")
			}
		case !maybeValue:
			return nil, nil, false
		}
	}
	return nil, nil, false
}

// npmOptLetters are npm's one-letter options and the full names of those
// the guard follows; a trailing = marks one that takes a value.
var npmOptLetters = map[byte]string{'a': "", 'c': "call=", 'd': "", 'f': "", 'g': "", 'h': "", 'l': "", 'm': "message=", 'n': "no",
	'p': "parseable", 'q': "", 's': "", 'v': "", 'w': "workspace=", 'y': "yes", 'B': "", 'C': "prefix=", 'D': "", 'E': "",
	'H': "", 'L': "location=", 'O': "", 'P': "", 'S': "", '?': ""}

// npmOptNames are the spellings npm takes for the long options the guard
// follows: the name, a prefix no other option has (--ye, --prefi), and the
// shorthands of more than one letter that would otherwise read as letters
// run together (-ws is --workspaces, not -w -s).
var npmOptNames = map[string]string{"package": "package=", "yes": "yes", "ye": "yes", "no": "no", "no-y": "no", "no-ye": "no",
	"no-yes": "no", "prefix": "prefix=", "prefi": "prefix=", "workspace": "workspace=", "call": "call=",
	"ws": "", "dd": "", "ddd": "", "reg": "registry="}

// npmOpt is an option word as npm reads it.
type npmOpt struct {
	names  []string
	val    string
	hasVal bool
	takes  bool
	follow bool
	known  bool
	split  bool
}

// readNpmOpt reads an option word the way npm's parser does: one dash or
// two, a name in any spelling npmOptNames has, --no-NAME (for an option
// with a value, NAME itself), or one-letter options alone or run together
// (-yC DIR), the value going to the last. cli is whose reading: "npm",
// "npx" or "bunx". npx reads -p as --package; npm reads it as --parseable
// (npm -p evil exec tsc runs npm's command "evil", which doesn't exist).
// bun x knows only -p/--package and --no-install and skips every other
// option without a value (bun x --prefix aa bb runs aa), so for it every
// other option word is a switch.
func readNpmOpt(a string, cli string) npmOpt {
	var o npmOpt
	key := strings.TrimLeft(a, "-")
	key, o.val, o.hasVal = strings.Cut(key, "=")
	if cli == "bunx" {
		o.known = true
		switch key {
		case "p", "package":
			o.names, o.takes, o.follow = []string{"package"}, true, true
		case "no-install":
			o.names, o.follow = []string{"no"}, true
		}
		return o
	}
	npx := cli == "npx"
	name, ok := npmOptNames[key]
	if !ok && strings.HasPrefix(key, "no-") {
		if n, isOpt := npmOptNames[strings.TrimPrefix(key, "no-")]; isOpt && strings.HasSuffix(n, "=") {
			name, ok = n, true
		}
	}
	if npx && key == "no-install" {
		name, ok = "no", true
	}
	if npx && key == "n" {
		name, ok = "removed=", true
	}
	var parts []string
	switch {
	case ok:
		parts = []string{name}
	case key != "" && strings.Trim(key, "acdfghlmnpqsvwyBCDEHLOPS?") == "":
		for i := 0; i < len(key); i++ {
			l := npmOptLetters[key[i]]
			if npx && key[i] == 'p' {
				l = "package="
			}
			parts = append(parts, l)
		}
	default:
		return o
	}
	o.known = true
	for i, p := range parts {
		n, takes := strings.CutSuffix(p, "=")
		if i == len(parts)-1 {
			o.takes = takes
		} else if takes {
			o.split = true
		}
		switch n {
		case "package", "yes", "no", "prefix", "workspace", "call":
			o.names = append(o.names, n)
			o.follow = true
		}
	}
	return o
}

// npmSwitches are npm's common options that take no value.
var npmSwitches = map[string]bool{"--silent": true, "--quiet": true, "--offline": true, "--prefer-offline": true, "--prefer-online": true,
	"--json": true, "--verbose": true, "--global": true, "--ignore-scripts": true, "--workspaces": true, "--include-workspace-root": true,
	"--if-present": true, "--dry-run": true, "--force": true, "--yes": true, "--no": true, "--color": true}

// lockfileInstall: npm ci, a bare npm install or a bare yarn, which install
// the lockfile's packages here and nothing else.
func lockfileInstall(name string, args []string) bool {
	if name == "yarn" && len(args) == 0 {
		return true
	}
	if len(args) == 0 || args[0] != "ci" && args[0] != "install" && args[0] != "i" {
		return false
	}
	for _, a := range args[1:] {
		switch a {
		case "--frozen-lockfile", "--immutable", "--no-audit", "--no-fund", "--prefer-offline", "--silent", "--quiet", "--ignore-scripts":
		default:
			return false
		}
	}
	return true
}

// npxHit: npx (or npm exec) would download what it runs without asking.
// Its own options end at the command's name: what follows is the command's
// (tsc -p ., vitest -p 4), not npx's -p PACKAGE (WP-856). With no terminal
// npx assumes --yes, so a command no node_modules on the way up has is a
// package of that name fetched from the registry: npx tsc in a checkout with
// no node_modules runs the package "tsc", which is not TypeScript.
func (g *guard) npxHit(name string, args []string) *guardHit {
	h := hit(ruleInstall, "installing software", name, firstWords(args, 3))
	cmd, prefix, no := "", "", false
	var workspaces []string
	cli := map[string]string{"npm exec": "npm", "bun x": "bunx"}[name]
	if cli == "" {
		cli = "npx"
	}
	for i := 0; i < len(args) && cmd == ""; i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				cmd = args[i+1]
			}
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			cmd = a
			break
		}
		o := readNpmOpt(a, cli)
		val := o.val
		if o.takes && !o.hasVal && i+1 < len(args) {
			i++
			val = args[i]
		}
		if !o.known {
			flag, _, hasVal := strings.Cut(a, "=")
			switch {
			case contains(pmValueFlags, flag) && !hasVal:
				i++
			case !strings.HasPrefix(a, "--") && strings.ContainsAny(a[1:], "yp"):
				return h
			}
			continue
		}
		if o.split && o.follow {
			return h
		}
		for j, n := range o.names {
			last := j == len(o.names)-1
			off := last && o.hasVal && val == "false"
			switch {
			case n == "package", n == "yes" && !off, n == "no" && off:
				return h
			case n == "yes", n == "no":
				no = true
			case n == "prefix" && last:
				prefix = val
			case n == "workspace" && last:
				workspaces = append(workspaces, val)
			}
		}
	}
	switch {
	case cmd == "":
		return nil
	case reVersioned.MatchString(cmd):
		return h
	case no || g.lost || strings.ContainsAny(cmd, "$`") || strings.Contains(cmd, subPlaceholder) ||
		strings.HasPrefix(cmd, ".") || strings.HasPrefix(cmd, "~") || filepath.IsAbs(cmd):
		return nil
	}
	dirHasCmd := func(dir string) bool {
		if g.hasInstalledDir(dir) || npmLocal(dir, cmd) {
			return true
		}
		for _, w := range workspaces {
			wd := g.site.resolve(dir, w)
			if fi, err := os.Stat(wd); wd == "" || err != nil || !fi.IsDir() || g.hasInstalledDir(wd) || npmLocal(wd, cmd) {
				return true
			}
		}
		return false
	}
	h.way = "There is no node_modules/.bin/" + cmd + " here, so " + name + " would download a package named `" + cmd +
		"` from the registry. Install the repository's own packages first (`npm ci` runs unattended), then run it again"
	absPrefix := prefix != "" && (filepath.IsAbs(prefix) || prefix == "~" || strings.HasPrefix(prefix, "~/"))
	if absPrefix {
		dir := g.site.resolve(g.dir, prefix)
		if dir == "" || dirHasCmd(dir) {
			return nil
		}
		return h
	}
	if g.dirOverflow {
		return h
	}
	for _, baseDir := range g.candidateDirs() {
		dir := baseDir
		if prefix != "" {
			if dir = g.site.resolve(baseDir, prefix); dir == "" {
				continue
			}
		}
		if !dirHasCmd(dir) {
			return h
		}
	}
	return nil
}

// npmLocal: cmd is installed in a node_modules from dir up, where npx looks
// for it: a bin of that name, or a package (npx @scope/tool).
func npmLocal(dir, cmd string) bool {
	for d := dir; ; d = filepath.Dir(d) {
		nm := filepath.Join(d, "node_modules")
		if fi, err := os.Stat(filepath.Join(nm, ".bin", cmd)); err == nil && !fi.IsDir() {
			return true
		}
		if _, err := os.Stat(filepath.Join(nm, cmd, "package.json")); err == nil {
			return true
		}
		if d == filepath.Dir(d) {
			return false
		}
	}
}

// remoteHit: reaching another machine.
func remoteHit(name string, args []string) *guardHit {
	h := func(what string) *guardHit { return hit(ruleRemote, "reaching another machine", name, what) }
	switch name {
	case "kubectl":
		if kubectlLocalOnly(args) {
			return nil
		}
		return h(firstWords(args, 3))
	case "ssh", "scp", "sftp", "mosh", "mosh-client", "telnet", "ssh-copy-id", "ssh-keyscan", "sshpass",
		"helm", "k9s", "kustomize", "ansible", "ansible-playbook", "talosctl", "virsh", "ipmitool":
		return h(firstWords(args, 3))
	case "rsync":
		sc := scanArgs(args, rsyncValShort, rsyncValLong...)
		for _, p := range sc.pos {
			if strings.HasPrefix(p, "rsync://") || (!strings.HasPrefix(p, "/") && !strings.HasPrefix(p, ".") && strings.Contains(p, ":") && !strings.Contains(p[:strings.Index(p, ":")], "/")) {
				return h(p)
			}
		}
	case "nc", "ncat", "netcat", "nmap":
		sc := scanArgs(args, "psw")
		if sc.flags["-l"] {
			return nil
		}
		for _, p := range sc.pos {
			if !isDigits(p) && !localHost(p) {
				return h(p)
			}
		}
	case "socat":
		for _, a := range args {
			if m := reSocatHost.FindStringSubmatch(a); m != nil && !localHost(m[1]) {
				return h(a)
			}
		}
	case "docker", "podman", "docker-compose":
		sc := scanArgs(globalDockerArgs(args), "H", "--host", "--context", "--connection", "--url")
		if sc.flags["-H"] || sc.flags["--host"] || sc.flags["--context"] || sc.flags["-c"] || sc.flags["--connection"] || sc.flags["--remote"] || sc.flags["-r"] || sc.flags["--url"] {
			return h("-H/--host/--context")
		}
		if len(args) >= 2 && args[0] == "context" && args[1] == "use" {
			return h("context use")
		}
	}
	return nil
}

var reSocatHost = lazyre.New(`(?i)^(?:tcp|udp|sctp|openssl|ssl)[46]?(?:-connect)?:([^:,]+)`)

func localHost(h string) bool {
	h = strings.ToLower(strings.Trim(h, "[]"))
	return h == "localhost" || h == "0.0.0.0" || isLoopbackIP(h)
}

// globalDockerArgs are the options before docker's subcommand.
func globalDockerArgs(args []string) []string {
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "-") {
			return args[:i]
		}
		switch args[i] {
		case "-H", "--host", "--context", "-c", "--connection", "-l", "--log-level", "--config":
			i++
		}
	}
	return args
}

// hostReadOnly are what systemctl-like tools do without changing anything.
var hostReadOnly = map[string]bool{"status": true, "is-active": true, "is-enabled": true, "is-failed": true, "is-system-running": true,
	"show": true, "cat": true,
	"list-units": true, "list-timers": true, "list-unit-files": true, "list-sockets": true, "list-dependencies": true,
	"list": true, "print": true, "blame": true, "version": true, "--version": true, "--status-all": true}

// kubectlLocalOnly reports whether a kubectl invocation runs purely locally
// without contacting a cluster, reading manifest trees, or fetching remote
// resources. Uses a strict allow-list for `version --client` only.
// `kubectl kustomize` (and standalone `kustomize`) can fetch remote bases,
// resources, patches, and Helm charts declared in on-disk YAML files, so both
// remain guarded by ruleRemote (like helm; tracked for network-isolated
// rendering in WP-2745).
func kubectlLocalOnly(args []string) bool {
	if len(args) == 0 || args[0] != "version" {
		return false
	}
	client := false
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--client":
			client = true
		case strings.HasPrefix(a, "--client="):
			if !setsBoolFlag(a, "client") {
				return false
			}
			client = true
		case a == "--short" || strings.HasPrefix(a, "--short="):
		case a == "-h" || a == "--help":
		case a == "-o" || a == "--output":
			if i+1 >= len(args) {
				return false
			}
			i++
		case strings.HasPrefix(a, "--output=") || (strings.HasPrefix(a, "-o") && len(a) > 2):
		default:
			return false
		}
	}
	return client
}

// kubectlWriteTargets extracts `-o`/`--output` file targets written by
// `kubectl kustomize` (including inside a Contained sandbox where ruleRemote
// is walled, so `-o ~/.claude/settings.json` still hits ruleGuard).
func kubectlWriteTargets(args []string) []string {
	idx := slices.Index(args, "kustomize")
	if idx < 0 {
		return nil
	}
	sc := scanArgs(args[idx+1:], "o", "--output", "--reorder", "--load-restrictor", "--network-name", "--helm-command")
	return outputValues(sc)
}

// outputValues are the -o/--output values as pflag, argparse and clap read
// them: they drop the "=" of -o=FILE, which getopt keeps.
func outputValues(sc argScan) []string {
	var out []string
	for _, v := range sc.val["-o"] {
		out = append(out, strings.TrimPrefix(v, "="))
	}
	return append(out, sc.val["--output"]...)
}

// kustomizeWriteTargets extracts the paths standalone `kustomize` writes
// (including inside a Contained sandbox where ruleRemote is walled):
//   - build: `-o`/`--output` file or directory
//   - localize: the destination (second positional), or a new directory under
//     the current one when omitted
//   - edit, create: the kustomization file in the current directory
//   - cfg, fn: positional directories, which are rewritten in place, and the
//     `--dest` and `--results-dir` outputs
func kustomizeWriteTargets(args []string) []writeTarget {
	idx := slices.IndexFunc(args, func(a string) bool {
		switch a {
		case "build", "localize", "edit", "create", "cfg", "fn":
			return true
		}
		return false
	})
	if idx < 0 {
		return nil
	}
	rest := args[idx+1:]
	switch args[idx] {
	case "build":
		// kustomize build -o DIR writes multiple YAML files when DIR is an
		// existing directory (5883.6).
		return modeTargets(writeSubtree, outputValues(scanArgs(rest, "oe", "--output", "--reorder", "--load-restrictor", "--network-name", "--helm-command")))
	case "localize":
		// --scope is localize's only flag that takes a value; kustomize
		// refuses flags it doesn't know.
		sc := scanArgs(rest, "", "--scope")
		if len(sc.pos) >= 2 {
			return modeTargets(writeSubtree, sc.pos[1:2])
		}
		return []writeTarget{{path: ".", mode: writeSubtree}}
	case "edit", "create":
		return directTargets([]string{"kustomization.yaml", "kustomization.yml", "Kustomization"})
	default: // cfg, fn
		sc := scanArgs(rest, "e", "--dest", "--results-dir")
		paths := append(append([]string{"."}, sc.pos...), sc.values("--dest", "--results-dir")...)
		return modeTargets(writeSubtree, paths)
	}
}

// hostHit: changing the machine itself.
func hostHit(name string, args []string) *guardHit {
	h := func() *guardHit { return hit(ruleHost, "changing the host", name, firstWords(args, 3)) }
	sc := scanArgs(args, "HMnotp", "--host", "--machine", "--type", "--lines", "--output", "--property")
	switch name {
	case "systemctl", "launchctl":
		if sc.flags["--version"] && len(sc.pos) == 0 && !sc.flags["-H"] && !sc.flags["--host"] && !sc.flags["-M"] && !sc.flags["--machine"] {
			return nil
		}
		if len(sc.pos) == 0 || !hostReadOnly[sc.pos[0]] {
			return h()
		}
	case "service":
		if len(sc.pos) >= 2 && hostReadOnly[sc.pos[1]] || sc.flags["--status-all"] {
			return nil
		}
		return h()
	case "systemd-run":
		if len(args) == 1 && (args[0] == "--version" || args[0] == "--help" || args[0] == "-h") {
			return nil
		}
		return h()
	case "hostnamectl", "timedatectl", "localectl":
		if len(sc.pos) > 0 && strings.HasPrefix(sc.pos[0], "set") {
			return h()
		}
	case "crontab":
		cs := scanArgs(args, "u")
		if !cs.flags["-l"] || len(cs.pos) > 0 || cs.flags["-e"] || cs.flags["-r"] {
			return h()
		}
	case "useradd", "usermod", "userdel", "groupadd", "groupmod", "groupdel", "passwd", "chpasswd", "adduser", "deluser", "addgroup", "delgroup", "chage", "visudo", "vipw", "newusers":
		return h()
	case "iptables", "ip6tables", "iptables-restore", "ip6tables-restore", "nft", "ufw", "firewall-cmd":
		return h()
	case "mount":
		if len(args) > 0 {
			return h()
		}
	case "umount", "modprobe", "insmod", "rmmod", "reboot", "shutdown", "poweroff", "halt", "telinit", "swapon", "swapoff", "losetup", "fdisk", "parted", "mkfs", "update-grub", "grub-install":
		return h()
	case "sysctl":
		if sc.flags["-w"] || sc.flags["--write"] {
			return h()
		}
		for _, p := range sc.pos {
			if strings.Contains(p, "=") {
				return h()
			}
		}
	}
	if strings.HasPrefix(name, "mkfs.") {
		return h()
	}
	return nil
}

// looseHit: weakening the guard, or starting what it doesn't watch.
func (g *guard) looseHit(name string, args []string) *guardHit {
	switch name {
	case "unset":
		for _, a := range args {
			if guardMarkers[a] {
				return hit(ruleGuard, "unsetting what marks the session as unattended", "unset", a)
			}
		}
	case "export", "declare", "typeset", "readonly", "local":
		for _, a := range args {
			if reShellAssign.MatchString(a) {
				if isAssignment(a) {
					if h := g.assignHit(a); h != nil {
						return h
					}
					if h := fetchHomeHit(a); h != nil && name == "export" {
						return h
					}
				}
				g.recordAssigns([]string{a}, true)
			}
		}
		if h := g.gitConfigEnvHit(); h != nil {
			return h
		}
		for _, a := range args {
			if guardMarkers[a] && contains(args, "-n") {
				return hit(ruleGuard, "unexporting what marks the session as unattended", name, a)
			}
		}
	case "claude":
		if agentCLIReadOnly(name, args) {
			return nil
		}
		return hit(ruleGuard, "starting another agent, which the guard does not watch", name, firstWords(args, 3))
	case "codex", "cursor-agent", "gemini", "aider", "goose", "opencode":
		if agentCLIReadOnly(name, args) {
			return nil
		}
		return hit(ruleGuard, "starting another agent, which the guard does not watch (llm-task is fine)", name, firstWords(args, 3))
	case "git":
		for i, a := range args {
			if strings.HasPrefix(strings.ToLower(a), "core.hookspath") && (strings.Contains(a, "=") || i+1 < len(args)) {
				return hit(ruleGuard, "moving git's hooks", "git", a)
			}
		}
		if h := g.gitConfigFlagHit(args); h != nil {
			return h
		}
		if h := g.gitConfigEnvHit(); h != nil {
			return h
		}
	case "tar":
		if h := tarUnreadableDeleteHit(args); h != nil {
			return h
		}
	}
	switch name {
	case "grep", "rg", "egrep", "fgrep", "ag", "echo", "printf", "git", "sed", "awk", "cat":
	default:
		for _, a := range args {
			if strings.HasPrefix(a, "--dangerously-skip-permissions") || strings.HasPrefix(a, "--allow-dangerously-skip-permissions") {
				return hit(ruleGuard, "skipping permission checks", name, a)
			}
		}
	}
	for _, a := range args {
		if reDaemonJSON.MatchString(a) {
			return hit(ruleHost, "touching the Docker daemon's configuration", name, a)
		}
	}
	return nil
}

// downloadHit: fetching from a host that isn't this machine, the Waypoint
// server or the repo's forge; or sending a change to one of the repo's
// environments, whose hosts are otherwise fine to read from (WP-749).
func (g *guard) downloadHit(name string, args []string) *guardHit {
	if !isFetcher(name) {
		return nil
	}
	// An unquoted argument that expands to whitespace (or under a custom IFS)
	// word-splits in bash into extra URLs or extra flags such as -x/--config.
	if len(g.open) == len(args) {
		vars := g.cmdVars()
		for i, a := range args {
			if !g.open[i] || (!strings.Contains(a, "$") && !strings.Contains(a, subPlaceholder)) {
				continue
			}
			if _, hasIFS := vars["IFS"]; hasIFS {
				return hit(ruleDownload, "fetching with an unquoted expansion under custom IFS ("+cut(a, 60)+")", name, cut(a, 80))
			}
			if tooManyCandidates(a, vars) {
				return hit(ruleDownload, "fetching with an expansion the guard can't read ("+cut(a, 60)+")", name, cut(a, 80))
			}
			exps, fit := expandShellVars(a, g.site.home, vars, false, &g.expandSteps)
			if !fit || g.expandSteps > maxGuardTotalSteps {
				return hit(ruleDownload, "fetching with an expansion the guard can't read ("+cut(a, 60)+")", name, cut(a, 80))
			}
			for _, exp := range exps {
				if strings.ContainsAny(exp, " \t\n\r") {
					return hit(ruleDownload, "fetching with an unquoted expansion that splits into multiple arguments ("+cut(a, 60)+")", name, cut(a, 80))
				}
			}
		}
	}
	argOpen := func(raw string) bool {
		if len(g.open) != len(args) {
			return false
		}
		for i, a := range args {
			if g.open[i] && (a == raw || strings.HasSuffix(a, raw)) {
				return true
			}
		}
		return false
	}
	var urls []string
	var configFiles []string
	var inputFiles []string
	var deferCheckWgetExec []string
	var deferCheckCurlWriteOut []string
	var deferCheckCurlExpand string
	switch name {
	case "curl", "fetch":
		sc := scanArgs(args, curlValShort, curlValLong...)
		if h := g.curlRoutingHit(name, sc, argOpen); h != nil {
			return h
		}
		urls = append(sc.pos, sc.val["--url"]...)
		configFiles = filterNonNullPaths(sc.values("-K", "--config"))
		if name == "curl" {
			deferCheckCurlWriteOut = sc.values("-w", "--write-out")
			deferCheckCurlExpand = firstMatchingFlag(sc.flags, "--expand-")
		}
	case "wget":
		sc := scanArgs(args, wgetValShort, wgetValLong...)
		if sc.flags["--use-askpass"] {
			return hit(ruleGuard, "running a command via wget --use-askpass", name, "--use-askpass")
		}
		if h := g.wgetExecuteHit(name, sc.values("-e", "--execute"), argOpen, true); h != nil {
			return h
		}
		urls = append(append([]string(nil), sc.pos...), sc.values("-B", "--base")...)
		configFiles = filterNonNullPaths(sc.val["--config"])
		inputFiles = sc.values("-i", "--input-file")
		deferCheckWgetExec = sc.values("-e", "--execute")
	case "aria2c":
		sc := scanArgs(args, aria2cValShort, aria2cValLong...)
		if hookFlag := firstMatchingFlag(sc.flags, "--on-"); hookFlag != "" {
			return hit(ruleGuard, "running a command via aria2c event hook ("+hookFlag+")", name, hookFlag)
		}
		if sc.flags["--enable-rpc"] && !allValuesEqualFold(sc.val["--enable-rpc"], "false") {
			return hit(ruleGuard, "starting an aria2c RPC server", name, "--enable-rpc")
		}
		if h := g.proxyValuesHit(name, sc.values("--all-proxy", "--http-proxy", "--https-proxy", "--ftp-proxy"), false, argOpen); h != nil {
			return h
		}
		configFiles = filterNonNullPaths(sc.val["--conf-path"])
		inputFiles = sc.values("-i", "--input-file", "-T", "--torrent-file", "-M", "--metalink-file")
		for _, p := range sc.pos {
			if p == "" {
				continue
			}
			if !strings.Contains(p, "://") && !hostish(p) {
				// aria2c treats non-URI positional arguments as local .torrent/.metalink files.
				inputFiles = append(inputFiles, p)
				continue
			}
			urls = append(urls, p)
		}
	case "http", "https", "xh":
		sc := scanArgs(args, httpValShort, httpValLong...)
		if h := g.proxyValuesHit(name, sc.val["--proxy"], true, argOpen); h != nil {
			return h
		}
		pos := sc.pos
		if len(pos) > 1 && httpMethod(pos[0]) {
			pos = pos[1:]
		}
		if len(pos) > 0 {
			urls = pos[:1]
		}
	case "lwp-request":
		sc := scanArgs(args, "bticCpHmo")
		if h := g.proxyValuesHit(name, sc.val["-p"], false, argOpen); h != nil {
			return h
		}
		urls = append(append([]string(nil), sc.pos...), sc.val["-b"]...)
	case "lwp-download":
		sc := scanArgs(args, "")
		if len(sc.pos) > 0 {
			urls = sc.pos[:1]
		}
	default:
		// Any other registered fetcher checks every positional URL so
		// fetchers and downloadHit never diverge.
		urls = scanArgs(args, "").pos
	}
	for _, u := range urls {
		if u == "" || strings.HasPrefix(u, "file://") {
			continue
		}
		if !strings.Contains(u, "://") && !hostish(u) {
			continue
		}
		exps, ok := g.expandFetchValues(u, false, argOpen(u))
		if !ok {
			return hit(ruleDownload, "fetching from an address the guard can't read ("+cut(u, 60)+"), which is not "+allowedHostsText, name, cut(u, 80))
		}
		for _, exp := range exps {
			host := g.urlHost(exp)
			switch {
			case g.hostOK(host):
			case g.envHost(envHostPort(name, exp, host)):
				bad := envChange(name, args)
				switch {
				case bad != "":
				case !envScheme(name, exp):
					bad = "not http:// or https://"
				case slices.Contains(g.open, true):
					bad = "an argument the shell expands: " + args[slices.Index(g.open, true)]
				default:
					if f := fetchConfig(name); f != "" {
						bad = "settings in " + f
					}
				}
				if bad != "" {
					h := hit(ruleEnvChange, "sending more than a plain read ("+cut(bad, 60)+") to "+host+
						", one of the project's environments, which agents may only read from with GET, HEAD or OPTIONS", name, cut(exp, 80))
					if bad != "not http:// or https://" {
						h.way = envReadWay
					}
					return h
				}
			default:
				shown := host
				if host == "" {
					shown = "an address the guard can't read (" + cut(exp, 60) + ")"
				}
				h := hit(ruleDownload, "fetching from "+shown+", which is not "+allowedHostsText, name, cut(exp, 80))
				if o := envOrigin(name, exp); o != "" && host != "" {
					h.way = envVouchWay(host, o)
				}
				return h
			}
		}
	}
	if deferCheckCurlExpand != "" {
		return hit(ruleDownload, "fetching with curl variable expansion the guard can't read ("+deferCheckCurlExpand+")", name, deferCheckCurlExpand)
	}
	if len(deferCheckCurlWriteOut) > 0 {
		if h := g.curlWriteOutHit(name, deferCheckCurlWriteOut); h != nil {
			return h
		}
	}
	if len(deferCheckWgetExec) > 0 {
		if h := g.wgetExecuteHit(name, deferCheckWgetExec, argOpen, false); h != nil {
			return h
		}
	}
	if len(configFiles) > 0 {
		return hit(ruleDownload, "reading fetch options from a config file the guard can't read", name, cut(configFiles[0], 80))
	}
	if len(inputFiles) > 0 {
		return hit(ruleDownload, "reading fetch URLs from an input file the guard can't read", name, cut(inputFiles[0], 80))
	}
	return nil
}

func filterNonNullPaths(paths []string) []string {
	var out []string
	for _, p := range paths {
		if p != "" && p != "/dev/null" {
			out = append(out, p)
		}
	}
	return out
}

func firstMatchingFlag(flags map[string]bool, prefix string) string {
	match := ""
	for f := range flags {
		if strings.HasPrefix(f, prefix) && (match == "" || f < match) {
			match = f
		}
	}
	return match
}

func allValuesEqualFold(vals []string, want string) bool {
	if len(vals) == 0 {
		return false
	}
	for _, v := range vals {
		if !strings.EqualFold(v, want) {
			return false
		}
	}
	return true
}

// stripServerVarPrefix trims a leading $WAYPOINT_SERVER / $WP_SERVER reference
// (braced or unbraced, respecting variable-name boundaries) and reports whether
// it matched.
func stripServerVarPrefix(s string) (string, bool) {
	for _, v := range []string{"${WAYPOINT_SERVER}", "${WP_SERVER}"} {
		if rest, ok := strings.CutPrefix(s, v); ok {
			return rest, true
		}
	}
	for _, v := range []string{"$WAYPOINT_SERVER", "$WP_SERVER"} {
		if rest, ok := strings.CutPrefix(s, v); ok && (rest == "" || !isShellVarChar(rest[0])) {
			return rest, true
		}
	}
	return s, false
}

// splitURLAuthority strips an optional scheme ("scheme://") and splits raw at
// the first path/query/fragment delimiter ('/', '?', '#').
func splitURLAuthority(raw string) (auth, tail string) {
	r := raw
	if i := strings.Index(r, "://"); i >= 0 {
		r = r[i+3:]
	}
	if i := strings.IndexAny(r, "/?#"); i >= 0 {
		return r[:i], r[i:]
	}
	return r, ""
}

// isServerVarAuthority reports whether an authority component (before '/', '?',
// '#') consists solely of $WAYPOINT_SERVER / $WP_SERVER (braced or unbraced)
// with an optional numeric :port and no userinfo ('@') or extra host suffix.
func isServerVarAuthority(auth string) bool {
	if strings.Contains(auth, "@") {
		return false
	}
	rest, ok := stripServerVarPrefix(auth)
	if !ok {
		return false
	}
	return rest == "" || (len(rest) > 1 && rest[0] == ':' && isDigits(rest[1:]))
}

// hasUnresolvedNonServerVar reports whether exp still contains a shell variable
// or substitution other than a leading $WAYPOINT_SERVER / $WP_SERVER URL prefix.
func hasUnresolvedNonServerVar(exp string) bool {
	if !strings.Contains(exp, "://") {
		auth, tail := splitURLAuthority(exp)
		if isServerVarAuthority(auth) {
			return strings.Contains(tail, "$") || strings.Contains(tail, subPlaceholder)
		}
	}
	return strings.Contains(exp, "$") || strings.Contains(exp, subPlaceholder)
}

// expandFetchValues expands shell variables in a fetcher argument against the
// outer shell's tracked vars (matching bash's argument-expansion order before
// prefix assignments apply). Fails closed on overflow, truncation, custom IFS
// (on unquoted arguments that bash word-splits), empty expansion, whitespace in
// expanded values (word-splitting/flag injection), or unresolved non-server
// variables inside unquoted arguments.
func (g *guard) expandFetchValues(raw string, allowEmptyLiteral, unquoted bool) ([]string, bool) {
	if !strings.Contains(raw, "$") && !strings.Contains(raw, subPlaceholder) {
		if raw == "" && !allowEmptyLiteral {
			return nil, false
		}
		return []string{raw}, true
	}
	vars := g.cmdVars()
	if unquoted {
		if _, hasIFS := vars["IFS"]; hasIFS {
			return nil, false
		}
	}
	if tooManyCandidates(raw, vars) {
		return nil, false
	}
	exps, fit := expandShellVars(raw, g.site.home, vars, false, &g.expandSteps)
	if !fit || g.expandSteps > maxGuardTotalSteps || len(exps) == 0 {
		return nil, false
	}
	for _, exp := range exps {
		if exp == "" || strings.ContainsAny(exp, " \t\n\r") {
			return nil, false
		}
		if unquoted && hasUnresolvedNonServerVar(exp) {
			return nil, false
		}
	}
	return exps, true
}

// expandGitConfigValues expands shell variables in a git -c value against the
// outer shell's tracked vars without rejecting legitimate spaces (e.g. user.name).
func (g *guard) expandGitConfigValues(raw string) ([]string, bool) {
	if !strings.Contains(raw, "$") && !strings.Contains(raw, subPlaceholder) {
		return []string{raw}, true
	}
	vars := g.cmdVars()
	if tooManyCandidates(raw, vars) {
		return nil, false
	}
	exps, fit := expandShellVars(raw, g.site.home, vars, false, &g.expandSteps)
	if !fit || g.expandSteps > maxGuardTotalSteps || len(exps) == 0 {
		return nil, false
	}
	return exps, true
}

func (g *guard) proxyValuesHit(name string, vals []string, stripHTTPPrefix bool, argOpen func(string) bool) *guardHit {
	for _, raw := range vals {
		if raw == "" {
			continue
		}
		exps, ok := g.expandFetchValues(raw, false, argOpen(raw))
		if !ok {
			return hit(ruleDownload, "routing fetch through a proxy the guard can't read ("+cut(raw, 60)+")", name, cut(raw, 80))
		}
		for _, exp := range exps {
			v := exp
			if stripHTTPPrefix {
				if rest, ok := strings.CutPrefix(strings.ToLower(v), "http:"); ok && !strings.HasPrefix(rest, "//") {
					v = v[len("http:"):]
				} else if rest, ok := strings.CutPrefix(strings.ToLower(v), "https:"); ok && !strings.HasPrefix(rest, "//") {
					v = v[len("https:"):]
				}
			}
			if strings.HasPrefix(strings.ToLower(v), "unix://") {
				continue
			}
			host := g.urlHost(v)
			if !g.hostOK(host) {
				shown := host
				if shown == "" {
					shown = "a proxy the guard can't read (" + cut(exp, 60) + ")"
				}
				return hit(ruleDownload, "routing fetch through "+shown+", which is not "+allowedHostsText, name, cut(exp, 80))
			}
		}
	}
	return nil
}

func (g *guard) curlRoutingHit(name string, sc argScan, argOpen func(string) bool) *guardHit {
	if h := g.proxyValuesHit(name, sc.values("-x", "--proxy", "--preproxy", "--socks4", "--socks4a", "--socks5", "--socks5-hostname"), false, argOpen); h != nil {
		return h
	}
	for _, raw := range sc.val["--resolve"] {
		exps, ok := g.expandFetchValues(raw, false, argOpen(raw))
		if !ok {
			return hit(ruleDownload, "resolving a host to an address the guard can't read ("+cut(raw, 60)+")", name, cut(raw, 80))
		}
		for _, exp := range exps {
			addrs, ok := parseCurlResolveAddrs(exp)
			if !ok {
				return hit(ruleDownload, "resolving a host to an address the guard can't read ("+cut(exp, 60)+")", name, cut(exp, 80))
			}
			for _, addr := range addrs {
				if !g.hostOK(addr) {
					return hit(ruleDownload, "resolving a host to "+addr+", which is not "+allowedHostsText, name, cut(exp, 80))
				}
			}
		}
	}
	for _, raw := range sc.val["--connect-to"] {
		exps, ok := g.expandFetchValues(raw, false, argOpen(raw))
		if !ok {
			return hit(ruleDownload, "redirecting a connection to an address the guard can't read ("+cut(raw, 60)+")", name, cut(raw, 80))
		}
		for _, exp := range exps {
			host, ok := parseCurlConnectToHost(exp)
			if !ok {
				return hit(ruleDownload, "redirecting a connection to an address the guard can't read ("+cut(exp, 60)+")", name, cut(exp, 80))
			}
			if host != "" && !g.hostOK(host) {
				return hit(ruleDownload, "redirecting a connection to "+host+", which is not "+allowedHostsText, name, cut(exp, 80))
			}
		}
	}
	return nil
}

// hasASCIIPrefixFold reports whether s begins with ASCII prefix p,
// case-insensitively without changing byte offsets.
func hasASCIIPrefixFold(s, p string) bool {
	if len(s) < len(p) {
		return false
	}
	for i := 0; i < len(p); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != p[i] {
			return false
		}
	}
	return true
}

// parseCurlWriteOut parses a curl -w/--write-out format string, returning any
// %output{[>>]PATH} write targets, the format with %output{...} spans removed,
// and unreadable=true if the format is read from a file (@file / @-) or has a
// malformed/unclosed %output directive.
func parseCurlWriteOut(format string) (targets []string, rest string, unreadable bool) {
	if strings.HasPrefix(format, "@") {
		return nil, "", true
	}
	var b strings.Builder
	i := 0
	for i < len(format) {
		rel := strings.IndexByte(format[i:], '%')
		if rel < 0 {
			b.WriteString(format[i:])
			break
		}
		if !hasASCIIPrefixFold(format[i+rel:], "%output") {
			b.WriteString(format[i : i+rel+1])
			i += rel + 1
			continue
		}
		b.WriteString(format[i : i+rel])
		pos := i + rel + len("%output")
		if pos >= len(format) || format[pos] != '{' {
			unreadable = true
			i = pos
			continue
		}
		end := strings.IndexByte(format[pos+1:], '}')
		if end < 0 {
			unreadable = true
			if p := strings.TrimPrefix(format[pos+1:], ">>"); p != "" {
				targets = append(targets, p)
			}
			break
		}
		path := strings.TrimPrefix(format[pos+1:pos+1+end], ">>")
		if path == "" {
			unreadable = true
		} else {
			targets = append(targets, path)
		}
		i = pos + 1 + end + 1
	}
	return targets, b.String(), unreadable
}

func (g *guard) curlWriteOutHit(name string, vals []string) *guardHit {
	for _, raw := range vals {
		_, _, rawUnreadable := parseCurlWriteOut(raw)
		if rawUnreadable {
			if strings.HasPrefix(raw, "@") {
				return hit(ruleDownload, "reading curl write-out format from a file the guard can't read", name, cut(raw, 80))
			}
			return hit(ruleDownload, "writing curl output with a write-out format the guard can't read ("+cut(raw, 60)+")", name, cut(raw, 80))
		}
		if !strings.Contains(raw, "$") && !strings.Contains(raw, subPlaceholder) {
			continue
		}
		vars := g.cmdVars()
		if tooManyCandidates(raw, vars) {
			return hit(ruleDownload, "writing curl output with a write-out format the guard can't read ("+cut(raw, 60)+")", name, cut(raw, 80))
		}
		exps, fit := expandShellVars(raw, g.site.home, vars, false, &g.expandSteps)
		if !fit || g.expandSteps > maxGuardTotalSteps || len(exps) == 0 {
			return hit(ruleDownload, "writing curl output with a write-out format the guard can't read ("+cut(raw, 60)+")", name, cut(raw, 80))
		}
		for _, exp := range exps {
			targets, rest, unreadable := parseCurlWriteOut(exp)
			if unreadable {
				if strings.HasPrefix(exp, "@") {
					return hit(ruleDownload, "reading curl write-out format from a file the guard can't read", name, cut(raw, 80))
				}
				return hit(ruleDownload, "writing curl output with a write-out format the guard can't read ("+cut(exp, 60)+")", name, cut(raw, 80))
			}
			if len(targets) > 0 {
				if h := g.checkWriteTargets(directTargets(targets)); h != nil {
					return h
				}
			}
			if strings.Contains(rest, "$") || strings.Contains(rest, subPlaceholder) {
				return hit(ruleDownload, "writing curl output with a write-out format the guard can't read ("+cut(raw, 60)+")", name, cut(raw, 80))
			}
		}
	}
	return nil
}

// parseWgetExecute parses one `wget -e` / `--execute` directive and normalizes
// its command name the way GNU Wget does (case-insensitive, stripping all `-`
// and `_`).
func parseWgetExecute(exp string) (normKey, val string, ok bool) {
	k, v, found := strings.Cut(exp, "=")
	if !found {
		fields := strings.Fields(exp)
		if len(fields) < 2 {
			return "", "", false
		}
		k, v = fields[0], strings.Join(fields[1:], " ")
	}
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(k)) {
		if r != '-' && r != '_' && r != ' ' && r != '\t' {
			b.WriteRune(r)
		}
	}
	normKey = b.String()
	if normKey == "" {
		return "", "", false
	}
	return normKey, strings.TrimSpace(v), true
}

var (
	// wgetSafeExecuteKeys are normalized GNU Wget -e/--execute directives that
	// neither reroute traffic nor read external config/URL files nor write files.
	wgetSafeExecuteKeys = map[string]bool{
		"robots": true, "noproxy": true, "useproxy": true, "quiet": true, "verbose": true,
		"timeout": true, "readtimeout": true, "connecttimeout": true, "dnstimeout": true,
		"tries": true, "wait": true, "waitretry": true, "randomwait": true, "limitrate": true,
		"useragent": true, "header": true, "referer": true, "maxredirect": true,
		"contentdisposition": true, "serverresponse": true, "timestamping": true,
		"noclobber": true, "continue": true, "spider": true, "checkcertificate": true,
		"inet4only": true, "inet6only": true, "preferfamily": true, "retryconnrefused": true,
		"retryonhttperror": true, "compression": true, "adjustextension": true,
		"postdata": true, "bodydata": true, "method": true,
	}
	// wgetWriteExecuteKeys are normalized GNU Wget -e/--execute directives that
	// name output files or directories (checked by wgetWriteTargets).
	wgetWriteExecuteKeys = map[string]bool{
		"outputdocument": true, "directoryprefix": true, "logfile": true,
		"outputfile": true, "appendoutput": true, "savecookies": true,
		"hstsfile": true, "warcfile": true, "warctempdir": true, "rejectedlog": true,
	}
	// wgetAuxWriteFlags are wget flags (besides -O/--output-document and
	// -P/--directory-prefix) whose values are filesystem write targets.
	wgetAuxWriteFlags = []string{
		"-o", "--output-file", "-a", "--append-output", "--save-cookies",
		"--hsts-file", "--warc-file", "--warc-tempdir", "--rejected-log",
	}
	// curlAuxWriteFlags are curl flags (besides -o/--output, --output-dir, and
	// -w/--write-out %output{}) whose values are filesystem write targets.
	curlAuxWriteFlags = []string{
		"-D", "--dump-header", "-c", "--cookie-jar", "--stderr", "--trace",
		"--trace-ascii", "--libcurl", "--etag-save", "--hsts", "--alt-svc",
	}
	// aria2cAuxWriteFlags are aria2c flags (besides -d/--dir, -o/--out,
	// -l/--log, and --index-out) whose values are filesystem write targets.
	aria2cAuxWriteFlags = []string{
		"--save-session", "--save-cookies", "--server-stat-of",
		"--dht-file-path", "--dht-file-path6",
	}
)

func (g *guard) wgetExecuteHit(name string, vals []string, argOpen func(string) bool, proxyOnly bool) *guardHit {
	for _, raw := range vals {
		exps, ok := g.expandFetchValues(raw, true, argOpen(raw))
		if !ok {
			if proxyOnly {
				continue
			}
			return hit(ruleDownload, "configuring wget with an option the guard can't read ("+cut(raw, 60)+")", name, cut(raw, 80))
		}
		for _, exp := range exps {
			if strings.Contains(exp, "$") || strings.Contains(exp, subPlaceholder) {
				if proxyOnly {
					continue
				}
				return hit(ruleDownload, "configuring wget with an option the guard can't read ("+cut(exp, 60)+")", name, cut(exp, 80))
			}
			norm, v, ok := parseWgetExecute(exp)
			if !ok {
				if proxyOnly {
					continue
				}
				return hit(ruleDownload, "configuring wget with an option the guard can't read ("+cut(exp, 60)+")", name, cut(exp, 80))
			}
			if wgetSafeExecuteKeys[norm] {
				continue
			}
			if wgetWriteExecuteKeys[norm] {
				// If the directive key itself came from a variable (e.g.
				// OPT="output_document=/etc/passwd"; wget -e "$OPT"),
				// wgetWriteTargets could not see the write target before expansion.
				if origNorm, _, origOK := parseWgetExecute(raw); !origOK || !wgetWriteExecuteKeys[origNorm] {
					if !proxyOnly {
						return hit(ruleDownload, "configuring wget write target via variable the guard can't verify ("+cut(raw, 60)+")", name, cut(raw, 80))
					}
				}
				continue
			}
			if norm == "proxy" || strings.HasSuffix(norm, "proxy") {
				if v == "" {
					continue
				}
				host := g.urlHost(v)
				if !g.hostOK(host) {
					shown := host
					if shown == "" {
						shown = "a proxy the guard can't read (" + cut(exp, 60) + ")"
					}
					return hit(ruleDownload, "routing fetch through "+shown+", which is not "+allowedHostsText, name, cut(exp, 80))
				}
				continue
			}
			if !proxyOnly {
				return hit(ruleDownload, "configuring wget with an option the guard can't verify ("+cut(exp, 60)+")", name, cut(exp, 80))
			}
		}
	}
	return nil
}

func wgetWriteTargets(args []string) []writeTarget {
	sc := scanArgs(args, wgetValShort, wgetValLong...)
	dirMode := writeDirect
	if sc.flags["-r"] || sc.flags["--recursive"] || sc.flags["-m"] || sc.flags["--mirror"] ||
		sc.flags["-p"] || sc.flags["--page-requisites"] || sc.flags["-x"] || sc.flags["--force-directories"] ||
		sc.flags["--content-disposition"] {
		dirMode = writeSubtree
	}
	var out []writeTarget
	hasExplicitOutputDoc := false
	for _, o := range sc.values("-O", "--output-document") {
		hasExplicitOutputDoc = true
		if o != "" && o != "-" {
			out = append(out, writeTarget{path: o, mode: writeDirect})
		}
	}
	destDirs := append([]string(nil), sc.values("-P", "--directory-prefix")...)
	out = append(out, directTargets(sc.values(wgetAuxWriteFlags...))...)
	spider := sc.flags["--spider"]
	isOn := func(v string) bool {
		return strings.EqualFold(v, "on") || strings.EqualFold(v, "true") || v == "1"
	}
	for _, raw := range sc.values("-e", "--execute") {
		if norm, v, ok := parseWgetExecute(raw); ok {
			switch {
			case norm == "spider" && isOn(v):
				spider = true
			case (norm == "recursive" || norm == "mirror" || norm == "pagerequisites" ||
				norm == "forcedirectories" || norm == "contentdisposition") && isOn(v):
				dirMode = writeSubtree
			case norm == "outputdocument":
				hasExplicitOutputDoc = true
				if v != "" && v != "-" {
					out = append(out, writeTarget{path: v, mode: writeDirect})
				}
			case norm == "directoryprefix":
				if v != "" && v != "-" {
					destDirs = append(destDirs, v)
				}
			case wgetWriteExecuteKeys[norm] && v != "" && v != "-":
				out = append(out, writeTarget{path: v, mode: writeDirect})
			}
		}
	}
	help := sc.flags["-h"] || sc.flags["--help"] || sc.flags["-V"] || sc.flags["--version"]
	if !hasExplicitOutputDoc && !spider && !help && len(sc.pos) > 0 {
		if len(destDirs) == 0 {
			destDirs = []string{"."}
		}
		out = appendJoinedURLDest(out, destDirs, sc.pos, dirMode)
	} else if len(destDirs) > 0 {
		out = append(out, modeTargets(dirMode, destDirs)...)
	}
	return out
}

func consumeHostColon(s string) (host, rest string, ok bool) {
	if strings.HasPrefix(s, "[") {
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return "", "", false
		}
		after := s[end+1:]
		if !strings.HasPrefix(after, ":") {
			return "", "", false
		}
		return s[1:end], after[1:], true
	}
	return strings.Cut(s, ":")
}

// parseCurlResolveAddrs parses curl's --resolve value ([+]HOST:PORT:ADDR[,ADDR]...
// or -HOST:PORT) and returns all target addresses. Returns ok=false on malformed
// or dynamic values so the caller fails closed.
func parseCurlResolveAddrs(s string) ([]string, bool) {
	if s == "" {
		return nil, false
	}
	if strings.HasPrefix(s, "-") {
		_, rest, ok := consumeHostColon(s[1:])
		if !ok || strings.Contains(rest, ":") {
			return nil, false
		}
		return nil, true
	}
	s = strings.TrimPrefix(s, "+")
	_, rest, ok := consumeHostColon(s)
	if !ok {
		return nil, false
	}
	_, addrsRaw, ok := strings.Cut(rest, ":")
	if !ok || addrsRaw == "" {
		return nil, false
	}
	var addrs []string
	for _, part := range strings.Split(addrsRaw, ",") {
		a := strings.Trim(strings.TrimSpace(part), "[]")
		if a == "" || strings.Contains(a, "$") || strings.Contains(a, subPlaceholder) {
			return nil, false
		}
		addrs = append(addrs, a)
	}
	return addrs, len(addrs) > 0
}

// parseCurlConnectToHost parses curl's --connect-to value (HOST1:PORT1:HOST2:PORT2)
// and returns HOST2 (empty when only the port is overridden).
func parseCurlConnectToHost(s string) (string, bool) {
	_, rest, ok := consumeHostColon(s)
	if !ok {
		return "", false
	}
	_, rest, ok = strings.Cut(rest, ":")
	if !ok {
		return "", false
	}
	host2, _, ok := consumeHostColon(rest)
	if !ok || strings.Contains(host2, "$") || strings.Contains(host2, subPlaceholder) {
		return "", false
	}
	return host2, true
}

// The options of the fetch tools that take a value, so their values aren't
// read as addresses or other options.
var (
	curlValShort = "oHdXuAebcFTwmxKrEzYyUCDQ"
	curlValLong  = []string{"--output", "--output-dir", "--url", "--header", "--data", "--data-raw", "--data-binary", "--data-urlencode", "--data-ascii", "--request", "--user",
		"--user-agent", "--referer", "--cookie", "--cookie-jar", "--form", "--upload-file", "--write-out", "--max-time", "--connect-timeout", "--proxy", "--preproxy",
		"--socks4", "--socks4a", "--socks5", "--socks5-hostname", "--config",
		"--range", "--cert", "--key", "--cacert", "--capath", "--retry", "--retry-delay", "--retry-max-time", "--json", "--limit-rate", "--max-filesize",
		"--oauth2-bearer", "--time-cond", "--dump-header", "--stderr", "--interface", "--url-query", "--resolve", "--connect-to", "--proxy-user", "--netrc-file",
		"--form-string", "--trace", "--trace-ascii", "--libcurl", "--etag-save", "--etag-compare", "--hsts", "--alt-svc", "--max-redirs"}
	aria2cValShort = "dosjxkUilTM"
	aria2cValLong  = []string{"--dir", "--out", "--header", "--input-file", "--torrent-file", "--metalink-file", "--conf-path", "--user-agent", "--max-connection-per-server", "--split",
		"--all-proxy", "--http-proxy", "--https-proxy", "--ftp-proxy", "--log", "--save-session", "--save-cookies", "--load-cookies",
		"--server-stat-of", "--server-stat-if", "--dht-file-path", "--dht-file-path6", "--index-out",
		"--on-download-start", "--on-download-pause", "--on-download-stop", "--on-download-complete", "--on-download-error", "--on-bt-download-complete"}
	wgetValShort = "oOaPeUTtwQiBlADIX"
	wgetValLong  = []string{"--output-document", "--output-file", "--append-output", "--directory-prefix", "--execute", "--config", "--user-agent", "--timeout",
		"--tries", "--wait", "--limit-rate", "--input-file", "--base", "--header", "--post-data", "--post-file", "--user", "--password", "--http-user", "--http-password",
		"--referer", "--load-cookies", "--save-cookies", "--hsts-file", "--warc-file", "--warc-tempdir", "--warc-header", "--warc-max-size", "--warc-dedup",
		"--rejected-log", "--bind-address", "--ca-certificate", "--certificate", "--private-key", "--accept", "--reject",
		"--method", "--body-data", "--body-file", "--max-redirect"}
	httpValShort = "AaoHpsP"
	httpValLong  = []string{"--auth", "--auth-type", "--output", "--session", "--session-read-only", "--timeout", "--proxy", "--verify", "--cert", "--cert-key",
		"--pretty", "--style", "--print", "--history-print", "--max-redirects"}
)

// hostish: a bare argument that curl would take for an address.
func hostish(u string) bool {
	if strings.HasPrefix(u, "$") {
		return true
	}
	if strings.HasPrefix(u, "/") || strings.HasPrefix(u, ".") || strings.HasPrefix(u, "~") || strings.HasPrefix(u, "@") || strings.HasPrefix(u, "-") {
		return false
	}
	h := u
	if i := strings.IndexAny(h, "/?#"); i >= 0 {
		h = h[:i]
	}
	return strings.Contains(h, ".") || strings.Contains(h, ":") || h == "localhost"
}

// urlHost is the host of an address as written in a command; "" when it
// can't be known. $WAYPOINT_SERVER stands for the server's host.
func (g *guard) urlHost(raw string) string {
	auth, _ := splitURLAuthority(raw)
	if isServerVarAuthority(auth) {
		return g.server
	}
	r := auth
	if i := strings.LastIndex(r, "@"); i >= 0 {
		r = r[i+1:]
	}
	if strings.HasPrefix(r, "[") {
		if i := strings.Index(r, "]"); i > 0 {
			return strings.ToLower(r[1:i])
		}
	}
	if i := strings.Index(r, ":"); i >= 0 {
		r = r[:i]
	}
	if r == "" || strings.Contains(r, "$") || strings.Contains(r, subPlaceholder) {
		return ""
	}
	return strings.ToLower(r)
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// gitWriteVerbs always change a repository.
var gitWriteVerbs = map[string]bool{"commit": true, "push": true, "add": true, "reset": true, "checkout": true, "switch": true, "merge": true, "rebase": true,
	"cherry-pick": true, "revert": true, "stash": true, "rm": true, "mv": true, "restore": true, "clean": true, "am": true, "apply": true, "pull": true,
	"update-ref": true, "fetch": true}

// gitVerbMutates reports whether verb with subArgs mutates the repository.
// Conditional verbs (branch, tag, worktree, remote, config, symbolic-ref) fail
// closed: only explicitly recognized read-only queries are allowed (WP-2182).
func gitVerbMutates(verb string, subArgs []string) bool {
	if gitWriteVerbs[verb] {
		return true
	}
	switch verb {
	case "branch":
		return gitBranchMutates(subArgs)
	case "tag":
		return gitTagMutates(subArgs)
	case "worktree":
		return len(subArgs) == 0 || subArgs[0] != "list"
	case "remote":
		i := 0
		for i < len(subArgs) && (subArgs[i] == "-v" || subArgs[i] == "--verbose") {
			i++
		}
		if i == len(subArgs) {
			return false
		}
		return subArgs[i] != "show" && subArgs[i] != "get-url"
	case "config":
		return gitConfigMutates(subArgs)
	case "symbolic-ref":
		return gitSymbolicRefMutates(subArgs)
	}
	return false
}

func gitTagMutates(args []string) bool {
	if len(args) == 0 {
		return false
	}
	listMode := false
	pos := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos += len(args) - i - 1
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos++
			continue
		}
		name, _, hasVal := strings.Cut(a, "=")
		switch name {
		case "-l", "--list":
			if hasVal {
				return true
			}
			listMode = true
		case "-i", "--ignore-case", "--no-color", "--no-column", "--omit-empty", "-n":
			if hasVal {
				return true
			}
		case "--color", "--column":
		case "--merged", "--no-merged", "--contains", "--no-contains", "--points-at":
			if !hasVal && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
		case "--sort", "--format":
			if !hasVal {
				if i+1 >= len(args) {
					return true
				}
				i++
			}
		default:
			if strings.HasPrefix(a, "-n") && len(a) > 2 && isDigits(a[2:]) {
				continue
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 2 && onlyChars(a[1:], "li") {
				if strings.ContainsRune(a[1:], 'l') {
					listMode = true
				}
				continue
			}
			return true
		}
	}
	return pos > 0 && !listMode
}

// gitSafeConfigKeys is the strictly audited allow-list of pure data/formatting
// git config keys that never execute external programs (such as merge strategy
// binaries via pull.twohead), load external config files, reroute proxies/URLs,
// or weaken repository safety checks. Any key outside this allow-list (and the
// value-checked keys in gitDangerousConfigHit) fails closed.
var gitSafeConfigKeys = map[string]bool{
	"user.name": true, "user.email": true, "user.useconfigonly": true,
	"commit.gpgsign": true, "commit.verbose": true, "commit.cleanup": true, "commit.status": true,
	"tag.gpgsign": true, "tag.sort": true, "tag.forcesignannotated": true,
	"core.autocrlf": true, "core.safecrlf": true, "core.eol": true, "core.filemode": true,
	"core.quotepath": true, "core.ignorecase": true, "core.longpaths": true, "core.precomposeunicode": true,
	"core.abbrev": true, "core.commentchar": true, "core.whitespace": true, "core.compression": true,
	"core.preloadindex": true, "core.untrackedcache": true, "core.fscache": true,
	"diff.algorithm": true, "diff.renames": true, "diff.renamelimit": true, "diff.mnemonicprefix": true,
	"diff.noprefix": true, "diff.colormoved": true, "diff.colormovedws": true, "diff.context": true,
	"diff.interhunkcontext": true, "diff.submodule": true, "diff.wserrorhighlight": true,
	"diff.indentheuristic": true, "diff.suppressblankempty": true, "diff.srcprefix": true,
	"diff.dstprefix": true, "diff.relative": true,
	"log.date": true, "log.decorate": true, "log.abbrevcommit": true, "log.follow": true,
	"log.showsignature": true, "log.mailmap": true, "log.showroot": true, "log.graphcolors": true,
	"log.excludedecoration": true,
	"format.pretty":         true, "format.signoff": true, "format.numbered": true,
	"format.subjectprefix": true, "format.noprefix": true, "format.from": true, "format.notes": true,
	"merge.ff": true, "merge.conflictstyle": true, "merge.renormalize": true, "merge.renamelimit": true,
	"merge.autostash": true, "merge.stat": true, "merge.log": true, "merge.verbosity": true,
	"merge.directoryrenames": true,
	"rebase.autosquash":      true, "rebase.autostash": true, "rebase.missingcommitscheck": true,
	"rebase.updaterefs": true, "rebase.stat": true, "rebase.abbreviatecommands": true,
	"rebase.reschedulefailedexec": true, "rebase.forkpoint": true,
	"pull.rebase": true, "pull.ff": true,
	"push.default": true, "push.autosetupremote": true, "push.followtags": true, "push.useforceifincludes": true,
	"fetch.prune": true, "fetch.prunetags": true, "fetch.parallel": true, "fetch.output": true,
	"fetch.all": true, "fetch.showforcedupdates": true, "fetch.writecommitgraph": true,
	"checkout.defaultremote": true, "checkout.workers": true, "checkout.guess": true,
	"branch.sort": true, "branch.autosetupmerge": true, "branch.autosetuprebase": true,
	"status.short": true, "status.branch": true, "status.showuntrackedfiles": true, "status.relativepaths": true,
	"status.aheadbehind": true, "status.submodulesummary": true, "status.showstash": true,
	"status.renames": true, "status.renamelimit": true,
	"init.defaultbranch": true,
	"grep.linenumber":    true, "grep.extendedregexp": true, "grep.patterntype": true,
	"grep.fallbacktonoindex": true, "grep.column": true, "grep.fullname": true, "grep.threads": true,
	"rerere.enabled": true, "rerere.autoupdate": true,
	"blame.date": true, "blame.coloring": true, "blame.markunblamablelines": true, "blame.markignoredlines": true,
	"column.ui":       true,
	"stash.showpatch": true, "stash.showstat": true, "stash.showincludeuntracked": true,
	"i18n.commitencoding": true, "i18n.logoutputencoding": true,
}

// gitDangerousConfigHit reports a guard hit unless key/vals match the strict
// allow-list of harmless git settings (gitSafeConfigKeys, color.*, advice.*,
// pretty.*, and value-checked core.fsmonitor, core.pager/pager.*,
// core.editor/sequence.editor, empty credential.helper, and non-shell alias.*).
func gitDangerousConfigHit(key string, vals []string, known bool, what string) *guardHit {
	kl := strings.ToLower(strings.TrimSpace(key))
	if kl == "" || strings.Contains(kl, "$") || strings.Contains(kl, subPlaceholder) {
		return hit(ruleGuard, "configuring git with a key the guard can't read", "git", what)
	}
	if gitSafeConfigKeys[kl] || strings.HasPrefix(kl, "color.") || strings.HasPrefix(kl, "advice.") || strings.HasPrefix(kl, "pretty.") {
		return nil
	}
	switch {
	case kl == "core.hookspath":
		return hit(ruleGuard, "moving git's hooks", "git", what)
	case kl == "include.path" || (strings.HasPrefix(kl, "includeif.") && strings.HasSuffix(kl, ".path")):
		return hit(ruleGuard, "loading external git config via "+key, "git", what)
	case kl == "core.fsmonitor":
		if !known || len(vals) == 0 {
			return hit(ruleGuard, "running a command via git config "+key, "git", what)
		}
		for _, v := range vals {
			vl := strings.ToLower(strings.TrimSpace(v))
			// true enables git's built-in fsmonitor daemon without running a hook command.
			if v == guardUnknownVal || (vl != "" && vl != "false" && vl != "true") {
				return hit(ruleGuard, "running a command via git config "+key, "git", what)
			}
		}
		return nil
	case kl == "core.pager" || strings.HasPrefix(kl, "pager."):
		if !known || len(vals) == 0 {
			return hit(ruleGuard, "running a command via git config "+key, "git", what)
		}
		for _, v := range vals {
			vl := strings.ToLower(strings.TrimSpace(v))
			if v == guardUnknownVal {
				return hit(ruleGuard, "running a command via git config "+key, "git", what)
			}
			switch vl {
			case "", "cat", "true", "false", "less", "more":
			default:
				return hit(ruleGuard, "running a command via git config "+key, "git", what)
			}
		}
		return nil
	case kl == "core.editor" || kl == "sequence.editor":
		if !known || len(vals) == 0 {
			return hit(ruleGuard, "running a command via git config "+key, "git", what)
		}
		for _, v := range vals {
			vl := strings.ToLower(strings.TrimSpace(v))
			if v == guardUnknownVal {
				return hit(ruleGuard, "running a command via git config "+key, "git", what)
			}
			switch vl {
			case "", "true", ":":
			default:
				return hit(ruleGuard, "running a command via git config "+key, "git", what)
			}
		}
		return nil
	case kl == "credential.helper" || (strings.HasPrefix(kl, "credential.") && strings.HasSuffix(kl, ".helper")):
		if !known || len(vals) == 0 {
			return hit(ruleGuard, "configuring a git credential helper", "git", what)
		}
		for _, v := range vals {
			if v == guardUnknownVal || strings.TrimSpace(v) != "" {
				return hit(ruleGuard, "configuring a git credential helper", "git", what)
			}
		}
		return nil
	case strings.HasPrefix(kl, "alias."):
		if !known || len(vals) == 0 {
			return hit(ruleGuard, "defining a shell git alias the guard can't read", "git", what)
		}
		for _, v := range vals {
			if v == guardUnknownVal || strings.Contains(v, "$") || strings.Contains(v, subPlaceholder) || strings.HasPrefix(strings.TrimSpace(v), "!") {
				return hit(ruleGuard, "running a shell command via git alias", "git", what)
			}
		}
		return nil
	default:
		return hit(ruleGuard, "configuring git with a key the guard can't verify ("+key+")", "git", what)
	}
}

type gitGlobalOpt struct {
	kind string // "-C", "--git-dir", "--work-tree", "-c", "--config-env"
	val  string
}

// parseGitGlobals walks git global options before the subcommand verb,
// returning them in order along with the verb and the index of its subargs.
func parseGitGlobals(args []string) (opts []gitGlobalOpt, verb string, subIdx int) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-C" && i+1 < len(args):
			i++
			opts = append(opts, gitGlobalOpt{kind: "-C", val: args[i]})
		case strings.HasPrefix(a, "-C") && len(a) > 2:
			opts = append(opts, gitGlobalOpt{kind: "-C", val: a[2:]})
		case a == "-c" && i+1 < len(args):
			i++
			opts = append(opts, gitGlobalOpt{kind: "-c", val: args[i]})
		case strings.HasPrefix(a, "-c") && len(a) > 2:
			opts = append(opts, gitGlobalOpt{kind: "-c", val: a[2:]})
		case a == "--config-env" && i+1 < len(args):
			i++
			opts = append(opts, gitGlobalOpt{kind: "--config-env", val: args[i]})
		case strings.HasPrefix(a, "--config-env="):
			_, v, _ := strings.Cut(a, "=")
			opts = append(opts, gitGlobalOpt{kind: "--config-env", val: v})
		case (a == "--git-dir" || a == "--work-tree") && i+1 < len(args):
			i++
			opts = append(opts, gitGlobalOpt{kind: a, val: args[i]})
		case strings.HasPrefix(a, "--git-dir="):
			_, v, _ := strings.Cut(a, "=")
			opts = append(opts, gitGlobalOpt{kind: "--git-dir", val: v})
		case strings.HasPrefix(a, "--work-tree="):
			_, v, _ := strings.Cut(a, "=")
			opts = append(opts, gitGlobalOpt{kind: "--work-tree", val: v})
		case a == "--namespace" || a == "--super-prefix" || a == "--attr-source":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return opts, a, i + 1
		}
	}
	return opts, "", len(args)
}

// gitConfigFlagHit checks global git -c / --config-env options before the
// subcommand and `git clone -c/--config` options.
func (g *guard) gitConfigFlagHit(args []string) *guardHit {
	checkKV := func(raw, what string) *guardHit {
		key, val, hasVal := strings.Cut(raw, "=")
		if !hasVal {
			return gitDangerousConfigHit(key, []string{"true"}, true, what)
		}
		exps, ok := g.expandGitConfigValues(val)
		if !ok {
			return gitDangerousConfigHit(key, nil, false, what)
		}
		return gitDangerousConfigHit(key, exps, true, what)
	}
	opts, verb, subIdx := parseGitGlobals(args)
	for _, opt := range opts {
		switch opt.kind {
		case "-c":
			if h := checkKV(opt.val, "-c "+opt.val); h != nil {
				return h
			}
		case "--config-env":
			key, envName, ok := strings.Cut(opt.val, "=")
			if !ok || envName == "" {
				if h := gitDangerousConfigHit(key, nil, false, "--config-env="+opt.val); h != nil {
					return h
				}
				continue
			}
			vals, found := g.vars[envName]
			if h := gitDangerousConfigHit(key, vals, found, "--config-env="+opt.val); h != nil {
				return h
			}
		}
	}
	if verb == "clone" {
		subArgs := args[subIdx:]
		for i := 0; i < len(subArgs); i++ {
			a := subArgs[i]
			if a == "--" {
				break
			}
			switch {
			case (a == "-c" || a == "--config") && i+1 < len(subArgs):
				i++
				if h := checkKV(subArgs[i], "clone "+a+" "+subArgs[i]); h != nil {
					return h
				}
			case strings.HasPrefix(a, "--config="):
				_, v, _ := strings.Cut(a, "=")
				if h := checkKV(v, "clone "+a); h != nil {
					return h
				}
			case strings.HasPrefix(a, "-c") && len(a) > 2:
				if h := checkKV(a[2:], "clone "+a); h != nil {
					return h
				}
			}
		}
	}
	return nil
}

// parseGitConfigParameters parses git's GIT_CONFIG_PARAMETERS value (space-
// separated sq-quoted entries like `'alias.pwn'='!sudo id'` or `'k=v'`).
// Returns ok=false on unclosed quotes so callers fail closed.
func parseGitConfigParameters(s string) ([]string, bool) {
	var out []string
	var buf strings.Builder
	inToken := false
	inSingle := false
	flush := func() {
		if inToken {
			out = append(out, buf.String())
			buf.Reset()
			inToken = false
		}
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inSingle {
			if ch == '\'' {
				inSingle = false
				continue
			}
			buf.WriteByte(ch)
			continue
		}
		switch ch {
		case ' ', '\t', '\n', '\r':
			flush()
		case '\'':
			inSingle = true
			inToken = true
		case '\\':
			if i+1 >= len(s) {
				return nil, false
			}
			i++
			buf.WriteByte(s[i])
			inToken = true
		default:
			buf.WriteByte(ch)
			inToken = true
		}
	}
	if inSingle {
		return nil, false
	}
	flush()
	return out, true
}

// gitConfigEnvHit inspects tracked GIT_CONFIG_KEY_* / GIT_CONFIG_VALUE_* pairs
// and GIT_CONFIG_PARAMETERS in g.vars for dangerous config overrides.
func (g *guard) gitConfigEnvHit() *guardHit {
	for k, keys := range g.vars {
		idx, ok := strings.CutPrefix(k, "GIT_CONFIG_KEY_")
		if !ok || idx == "" || !isDigits(idx) {
			continue
		}
		vals, hasVals := g.vars["GIT_CONFIG_VALUE_"+idx]
		for _, key := range keys {
			if key == guardUnknownVal {
				return hit(ruleGuard, "configuring git with a key the guard can't read", "git", k)
			}
			if h := gitDangerousConfigHit(key, vals, hasVals, k+"="+key); h != nil {
				return h
			}
		}
	}
	if rawParams, ok := g.vars["GIT_CONFIG_PARAMETERS"]; ok {
		for _, raw := range rawParams {
			if raw == guardUnknownVal || strings.Contains(raw, "$") || strings.Contains(raw, subPlaceholder) {
				return hit(ruleGuard, "configuring git via GIT_CONFIG_PARAMETERS the guard can't read", "git", "GIT_CONFIG_PARAMETERS")
			}
			entries, ok := parseGitConfigParameters(raw)
			if !ok {
				return hit(ruleGuard, "configuring git via GIT_CONFIG_PARAMETERS the guard can't read", "git", "GIT_CONFIG_PARAMETERS")
			}
			for _, kv := range entries {
				key, val, hasVal := strings.Cut(kv, "=")
				if !hasVal {
					if h := gitDangerousConfigHit(key, []string{"true"}, true, "GIT_CONFIG_PARAMETERS="+kv); h != nil {
						return h
					}
					continue
				}
				if h := gitDangerousConfigHit(key, []string{val}, true, "GIT_CONFIG_PARAMETERS="+kv); h != nil {
					return h
				}
			}
		}
	}
	for _, cfgVar := range []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG"} {
		if vals, ok := g.vars[cfgVar]; ok {
			for _, v := range vals {
				if v == guardUnknownVal || (v != "" && v != "/dev/null") {
					return hit(ruleGuard, "loading external git config via "+cfgVar, "git", cfgVar)
				}
			}
		}
	}
	return nil
}

func gitBranchMutates(args []string) bool {
	if len(args) == 0 {
		return false
	}
	listMode := false
	showCurrent := false
	pos := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos += len(args) - i - 1
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos++
			continue
		}
		name, _, hasVal := strings.Cut(a, "=")
		switch name {
		case "--show-current":
			if hasVal {
				return true
			}
			showCurrent = true
		case "--list":
			if hasVal {
				return true
			}
			listMode = true
		case "-a", "--all", "-r", "--remotes", "-v", "-vv", "--verbose", "-i", "--ignore-case",
			"--no-color", "--no-abbrev", "--no-column", "--omit-empty":
			if hasVal {
				return true
			}
		case "--color", "--abbrev", "--column":
		case "--merged", "--no-merged", "--contains", "--no-contains", "--points-at":
			if !hasVal && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
		case "--sort", "--format":
			if !hasVal {
				if i+1 >= len(args) {
					return true
				}
				i++
			}
		default:
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 2 && onlyChars(a[1:], "arvi") {
				continue
			}
			return true
		}
	}
	if showCurrent {
		return pos > 0
	}
	return pos > 0 && !listMode
}

func onlyChars(s, allowed string) bool {
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(allowed, s[i]) < 0 {
			return false
		}
	}
	return len(s) > 0
}

func gitConfigMutates(args []string) bool {
	if len(args) == 0 {
		return true
	}
	if args[0] == "list" || args[0] == "get" {
		return false
	}
	readAction := false
	pos := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos += len(args) - i - 1
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos++
			continue
		}
		name, _, hasVal := strings.Cut(a, "=")
		switch name {
		case "-l", "--list", "--get", "--get-all", "--get-regexp", "--get-urlmatch", "--get-color", "--get-colorbool":
			readAction = true
		case "--local", "--global", "--system", "--worktree", "--bool", "--int", "--bool-or-int", "--path",
			"--expiry-date", "-z", "--null", "--name-only", "--show-origin", "--show-scope",
			"--includes", "--no-includes", "--fixed-value":
			if hasVal {
				return true
			}
		case "-f", "--file", "--blob", "--type", "--default":
			if !hasVal {
				if i+1 >= len(args) {
					return true
				}
				i++
			}
		default:
			return true
		}
	}
	if readAction {
		return false
	}
	return pos != 1
}

func gitSymbolicRefMutates(args []string) bool {
	pos := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos += len(args) - i - 1
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos++
			continue
		}
		switch a {
		case "-q", "--quiet", "--short", "--no-recurse", "--recurse":
		default:
			return true
		}
	}
	return pos != 1
}

// gitHit: a git command that changes a repository other than the session's,
// by cd, -C, --git-dir, GIT_DIR, GIT_WORK_TREE, or --work-tree.
func (g *guard) gitHit(args []string) *guardHit {
	workDirs := g.candidateDirs()
	absWorkDir := false
	var dirs []string
	resolveGitArg := func(bases []string, raw string) ([]string, bool) {
		var out []string
		allAbs := false
		add := func(base, exp string) {
			if p := g.site.resolve(base, exp); p != "" && !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
		exps := g.expandPaths(raw, false)
		if len(exps) > 0 {
			allAbs = true
			for _, exp := range exps {
				if !filepath.IsAbs(exp) && exp != "~" && !strings.HasPrefix(exp, "~/") {
					allAbs = false
				}
				for _, base := range bases {
					add(base, exp)
				}
			}
		}
		if strings.Contains(raw, "$") || strings.Contains(raw, subPlaceholder) {
			allAbs = false
			skipAbs := slices.ContainsFunc(exps, startsWithUnknownPrefixSlash)
			for _, stripped := range g.expandPaths(raw, true) {
				if stripped == "" || (skipAbs && strings.HasPrefix(stripped, "/")) {
					continue
				}
				for _, base := range bases {
					add(base, stripped)
				}
			}
		}
		return out, allAbs
	}
	if gd, ok := lookupPathVars("GIT_DIR", g.site.home, g.vars); ok {
		for _, v := range gd {
			ps, _ := resolveGitArg(workDirs, v)
			dirs = append(dirs, ps...)
		}
	}
	if wt, ok := lookupPathVars("GIT_WORK_TREE", g.site.home, g.vars); ok {
		for _, v := range wt {
			ps, _ := resolveGitArg(workDirs, v)
			dirs = append(dirs, ps...)
		}
	}
	opts, verb, subIdx := parseGitGlobals(args)
	for _, opt := range opts {
		switch opt.kind {
		case "-C", "--work-tree":
			if ps, isAbs := resolveGitArg(workDirs, opt.val); len(ps) > 0 {
				workDirs = ps
				if isAbs {
					absWorkDir = true
				}
				dirs = append(dirs, ps...)
			}
		case "--git-dir":
			if ps, _ := resolveGitArg(workDirs, opt.val); len(ps) > 0 {
				dirs = append(dirs, ps...)
			}
		}
	}
	if verb == "" || !gitVerbMutates(verb, args[subIdx:]) {
		return nil
	}
	dirs = append(dirs, workDirs...)
	for _, d := range dirs {
		if g.site.foreign(d) {
			h := hit(ruleRepo, "changing a repository other than this session's", "git", d, verb)
			h.ask = true
			return h
		}
	}
	if !absWorkDir && g.dirOverflow {
		return hit(ruleGuard, "working directory has more conditional branches than the guard checks", "git", verb)
	}
	return nil
}

type writeMode uint8

const (
	writeDirect      writeMode = iota // single file, redirect, or direct-entry write into a dir
	writeEmptyDir                     // mkdir / rmdir / install -d: only makes or removes an empty dir
	writeSubtree                      // recursive/archive write into a dir tree (cp -r, rsync, tar -x, unzip, kustomize localize/cfg/fn, chmod -R, patch -d)
	writeDestroyTree                  // recursive deletion or move of an entire directory tree (rm -r, mv sources, tar --remove-files)
)

type writeTarget struct {
	path string
	mode writeMode
}

func modeTargets(mode writeMode, paths []string) []writeTarget {
	if len(paths) == 0 {
		return nil
	}
	out := make([]writeTarget, 0, len(paths))
	for _, p := range paths {
		out = append(out, writeTarget{path: p, mode: mode})
	}
	return out
}

func directTargets(paths []string) []writeTarget {
	return modeTargets(writeDirect, paths)
}

// pathBaseLiteral returns the final path element of s when s is a concrete,
// non-variable file/dir name (not empty, ".", "..", or "/").
func pathBaseLiteral(s string) string {
	if s == "" || strings.Contains(s, "$") || strings.Contains(s, subPlaceholder) || strings.Contains(s, guardFoundPrefix) || strings.Contains(s, guardFetchMark) {
		return ""
	}
	b := filepath.Base(strings.TrimRight(s, "/"))
	if b == "" || b == "." || b == ".." || b == "/" {
		return ""
	}
	return b
}

// writes checks where a command writes: redirects and the files the usual
// writers name. Targets that still hold shell variables or substitutions after
// expanding known paths are checked literally, with empty/default reductions,
// and by their concrete parent directory so $ paths never silently skip guard
// checks (WP-2182).
func (g *guard) writes(c *guardCmd, name string, args []string) *guardHit {
	if g.access != nil {
		return nil // accessSimple judges what matters to tool access
	}
	targets := directTargets(c.Redirs)
	targets = append(targets, writeTargets(name, args)...)
	return g.checkWriteTargets(targets)
}

// checkWriteTargets checks each typed write target.
func (g *guard) checkWriteTargets(targets []writeTarget) *guardHit {
	baseDirs := g.candidateDirs()
	for _, wt := range targets {
		t := wt.path
		if tooManyCandidates(t, g.vars) {
			if h := g.keep(hit(ruleGuard, "a write target with more combinations of variable values than the guard checks", "write", t)); h != nil {
				return h
			}
		}
		exps := g.expandPaths(t, false)
		if g.expandSteps > maxGuardTotalSteps {
			return hit(ruleGuard, "too much shell expansion for the guard to read", "write", t)
		}
		// One candidate with an unknown leading directory is enough: stripping
		// it would turn a staged path into an absolute one.
		skipStripAbs := slices.ContainsFunc(exps, startsWithUnknownPrefixSlash)
		for _, exp := range exps {
			if strings.Contains(exp, guardFetchMark) {
				continue
			}
			cleaned := filepath.Clean(exp)
			if id, ok := parseFoundToken(cleaned); ok {
				if h := g.foundWriteHit(id, wt.mode); h != nil {
					return h
				}
				continue
			}
			if len(g.subFinds) > 0 && strings.HasPrefix(cleaned, subPlaceholder) {
				for _, id := range g.subFinds {
					if h := g.foundWriteHit(id, wt.mode); h != nil {
						return h
					}
				}
			}
			dynamic := strings.Contains(exp, "$") || strings.Contains(exp, subPlaceholder)
			if dynamic {
				if rule, reason := protectedPathEnvVar(exp); rule != "" {
					if h := g.keep(hit(rule, reason, "write", t)); h != nil {
						return h
					}
				}
			}
			for _, baseDir := range baseDirs {
				if p := g.site.resolveLiteral(baseDir, exp); p != "" && !strings.HasPrefix(p, "/dev/") {
					if h := g.keep(g.writeHit(p, wt.mode)); h != nil {
						return h
					}
				}
				if dynamic {
					if dir := concreteDirPrefix(baseDir, exp); dir != "" && !strings.HasPrefix(dir, "/dev/") {
						if h := g.dynamicWriteHit(dir, t); h != nil {
							return h
						}
					}
				}
			}
			if g.dirOverflow && !filepath.IsAbs(exp) && exp != "~" && !strings.HasPrefix(exp, "~/") && !strings.HasPrefix(exp, "/dev/") {
				if h := g.keep(hit(ruleGuard, "working directory has more conditional branches than the guard checks", "write", t)); h != nil {
					return h
				}
			}
		}
		if strings.Contains(t, "$") || strings.Contains(t, subPlaceholder) {
			for _, stripped := range g.expandPaths(t, true) {
				if stripped == "" || strings.Contains(stripped, guardFetchMark) || (skipStripAbs && strings.HasPrefix(stripped, "/")) {
					continue
				}
				for _, baseDir := range baseDirs {
					if p := g.site.resolveLiteral(baseDir, stripped); p != "" && !strings.HasPrefix(p, "/dev/") {
						if h := g.keep(g.writeHit(p, wt.mode)); h != nil {
							return h
						}
					}
				}
			}
		}
	}
	return nil
}

// dynamicWriteHit checks a write target with unresolved shell expansions
// against its concrete parent directory.
func (g *guard) dynamicWriteHit(dir, raw string) *guardHit {
	if isProtectedGuardDir(dir) {
		if h := g.keep(hit(ruleGuard, "changing agent settings, hooks or skills", "write", raw)); h != nil {
			return h
		}
	}
	if isWaypointStateDir(dir) {
		if h := g.keep(hit(ruleGuard, stateWhy, "write", raw)); h != nil {
			return h
		}
	}
	if isHostPath(dir) {
		if h := g.keep(hit(ruleHost, "writing into the host's system directories", "write", raw)); h != nil {
			return h
		}
	}
	if g.site.foreign(dir) {
		h := hit(ruleRepo, "writing into a repository other than this session's", "write", raw)
		h.ask = true
		if h = g.keep(h); h != nil {
			return h
		}
	}
	return nil
}

// patchHit checks the files a patch fed to apply_patch (Codex's patch
// command) names: the patch is its argument, or else a stdin heredoc. One the
// guard can't read (a file, a pipe, xargs-supplied args, shell expansions in
// an unquoted heredoc/argument) is refused, and so is a relative path after a
// cd or env -C the guard lost track of.
func (g *guard) patchHit(c *guardCmd, name string, args []string) *guardHit {
	unread := hit(ruleGuard, "a patch the guard can't read", name)
	// xargs supplies arguments from stdin or -a that patchHit cannot see.
	for _, w := range c.Words {
		if path.Base(w) == "xargs" {
			return unread
		}
		if path.Base(w) == name {
			break
		}
	}
	patch := ""
	literal := false // the shell expands nothing in the patch's text
	switch {
	case len(args) > 0:
		patch = args[0]
	case !c.RedirIn && !c.PipeIn:
		if c.Heredoc != "" {
			patch, literal = c.Heredoc, !c.HeredocExpands
		} else if len(g.pipeScripts) == 1 && g.pipeScripts[0].isHeredoc {
			patch, literal = g.pipeScripts[0].text, !g.pipeScripts[0].expands
		}
	}
	// An unquoted heredoc or shell-expanded argument can synthesize new
	// *** Add File headers or execute $(...) via $, backticks, or backslashes.
	if !literal && strings.ContainsAny(patch, "$`\\") {
		return unread
	}
	paths := harness.ExtractPatchPaths(patch)
	if len(paths) == 0 {
		return unread
	}
	for _, raw := range paths {
		if !path.IsAbs(raw) && (g.lost || g.dirOverflow) {
			return unread
		}
		for _, baseDir := range g.candidateDirs() {
			p := g.site.resolveLiteral(baseDir, raw)
			if p == "" {
				return unread
			}
			if h := g.keep(g.fileHit(p)); h != nil {
				return h
			}
		}
	}
	return nil
}

// containsSessionRoot reports whether p is equal to or an ancestor of the
// session's repository root or initial working directory, where project-level
// harness configs (.claude/settings.json, .agents/hooks.json, etc.) live.
func (g *guard) containsSessionRoot(p string) bool {
	if g.site.has && within(p, g.site.repo.root) {
		return true
	}
	return g.site.cwd != "" && within(p, g.site.cwd)
}

// writeHit checks one path a command writes. Directory-level writes check
// dedicated protected directories; subtree/recursive operations also check
// ancestors of user-global, Waypoint-state, and host protected paths, and
// recursive deletion/move also protects the session's repository root.
func (g *guard) writeHit(p string, mode writeMode) *guardHit {
	subtree := mode == writeSubtree || mode == writeDestroyTree
	switch {
	case reDaemonJSON.MatchString(p):
		return hit(ruleHost, "touching the Docker daemon's configuration", "write", p)
	case loosensGuard(p),
		mode != writeEmptyDir && isProtectedGuardDir(p),
		subtree && containsProtectedGuardPath(p),
		mode == writeDestroyTree && g.containsSessionRoot(p):
		return hit(ruleGuard, "changing agent settings, hooks or skills", "write", p)
	case isWaypointState(p),
		mode != writeEmptyDir && isWaypointStateDir(p),
		subtree && containsWaypointState(p):
		return hit(ruleGuard, stateWhy, "write", p)
	case isHostPath(p),
		subtree && containsHostPath(p):
		return hit(ruleHost, "writing into the host's system directories", "write", p)
	case g.site.foreign(p):
		h := hit(ruleRepo, "writing into a repository other than this session's", "write", p)
		h.ask = true
		return h
	}
	return nil
}

// appendJoinedDest emits each dest and, for every concrete source basename,
// filepath.Join(dest, base) so copying/moving a named protected file or dir
// into a parent directory (e.g. `cp /tmp/.claude.json ~` or `cp -r /tmp/.claude .`)
// is caught even when dest itself is not a protected directory.
func appendJoinedDest(out []writeTarget, dests, srcs []string, mode writeMode) []writeTarget {
	for _, d := range dests {
		out = append(out, writeTarget{path: d, mode: mode})
		for _, s := range srcs {
			if base := pathBaseLiteral(s); base != "" {
				out = append(out, writeTarget{path: filepath.Join(d, base), mode: mode})
			}
		}
	}
	return out
}

// writeTargets are the paths a command writes, with their mutation mode, as
// far as its name and arguments say.
func writeTargets(name string, args []string) []writeTarget {
	switch name {
	case "tee":
		return directTargets(scanArgs(args, "").pos)
	case "cp":
		sc := scanArgs(args, "tS", "--target-directory", "--suffix")
		mode := writeDirect
		if sc.flags["-r"] || sc.flags["-R"] || sc.flags["-a"] || sc.flags["--recursive"] || sc.flags["--archive"] {
			mode = writeSubtree
		}
		if t := sc.values("-t", "--target-directory"); len(t) > 0 {
			return appendJoinedDest(nil, t, sc.pos, mode)
		}
		if len(sc.pos) >= 2 {
			return appendJoinedDest(nil, sc.pos[len(sc.pos)-1:], sc.pos[:len(sc.pos)-1], mode)
		}
	case "mv":
		sc := scanArgs(args, "tS", "--target-directory", "--suffix")
		var srcs, dests []string
		if t := sc.values("-t", "--target-directory"); len(t) > 0 {
			dests = t
			srcs = sc.pos
		} else if len(sc.pos) >= 2 {
			dests = sc.pos[len(sc.pos)-1:]
			srcs = sc.pos[:len(sc.pos)-1]
		} else {
			srcs = sc.pos
		}
		out := modeTargets(writeDestroyTree, srcs)
		destMode := writeDirect
		if sc.flags["-T"] || sc.flags["--no-target-directory"] {
			destMode = writeSubtree
		}
		return appendJoinedDest(out, dests, srcs, destMode)
	case "install":
		sc := scanArgs(args, "tSmogZ", "--target-directory", "--suffix", "--mode", "--owner", "--group", "--context")
		if sc.flags["-d"] || sc.flags["--directory"] {
			return modeTargets(writeEmptyDir, sc.pos)
		}
		if t := sc.values("-t", "--target-directory"); len(t) > 0 {
			return appendJoinedDest(nil, t, sc.pos, writeDirect)
		}
		if len(sc.pos) >= 2 {
			return appendJoinedDest(nil, sc.pos[len(sc.pos)-1:], sc.pos[:len(sc.pos)-1], writeDirect)
		}
	case "ln":
		sc := scanArgs(args, "tS", "--target-directory", "--suffix")
		if t := sc.values("-t", "--target-directory"); len(t) > 0 {
			return appendJoinedDest(nil, t, sc.pos, writeDirect)
		}
		if len(sc.pos) >= 2 {
			return appendJoinedDest(nil, sc.pos[len(sc.pos)-1:], sc.pos[:len(sc.pos)-1], writeDirect)
		}
		if len(sc.pos) == 1 {
			return appendJoinedDest(nil, []string{"."}, sc.pos, writeDirect)
		}
	case "rsync":
		sc := scanArgs(args, "eT", "--rsh", "--exclude", "--include", "--filter", "--port",
			"--temp-dir", "--backup-dir", "--suffix", "--compare-dest", "--copy-dest",
			"--link-dest", "--files-from", "--exclude-from", "--include-from", "--log-file")
		var out []writeTarget
		if sc.flags["--remove-source-files"] && len(sc.pos) >= 2 {
			out = append(out, modeTargets(writeDestroyTree, sc.pos[:len(sc.pos)-1])...)
		}
		if len(sc.pos) >= 2 {
			srcs := sc.pos[:len(sc.pos)-1]
			destMode := writeDirect
			if sc.flags["-r"] || sc.flags["-a"] || sc.flags["-d"] || sc.flags["--recursive"] || sc.flags["--archive"] || sc.flags["--dirs"] {
				destMode = writeSubtree
			} else {
				for _, s := range srcs {
					if strings.HasSuffix(s, "/") {
						destMode = writeSubtree
						break
					}
				}
			}
			out = appendJoinedDest(out, sc.pos[len(sc.pos)-1:], srcs, destMode)
		}
		return out
	case "sed":
		sc := scanArgs(args, "ef", "--expression", "--file")
		inplace := sc.flags["--in-place"]
		for f := range sc.flags {
			if strings.HasPrefix(f, "--in-place") || f == "-i" {
				inplace = true
			}
		}
		if !inplace {
			return nil
		}
		if len(sc.val["-e"])+len(sc.val["-f"])+len(sc.val["--expression"])+len(sc.val["--file"]) == 0 && len(sc.pos) > 0 {
			return directTargets(sc.pos[1:])
		}
		return directTargets(sc.pos)
	case "dd":
		var out []writeTarget
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "of="); ok {
				out = append(out, writeTarget{path: v, mode: writeDirect})
			}
		}
		return out
	case "chmod", "chown", "chgrp":
		sc := scanArgs(args, "", "--reference")
		mode := writeDirect
		if sc.flags["-R"] || sc.flags["--recursive"] {
			mode = writeSubtree
		}
		if len(sc.val["--reference"]) > 0 {
			return modeTargets(mode, sc.pos)
		}
		if len(sc.pos) > 1 {
			return modeTargets(mode, sc.pos[1:])
		}
	case "rm":
		sc := scanArgs(args, "")
		mode := writeDirect
		if sc.flags["-r"] || sc.flags["-R"] || sc.flags["--recursive"] {
			mode = writeDestroyTree
		}
		return modeTargets(mode, sc.pos)
	case "mkdir":
		return modeTargets(writeEmptyDir, scanArgs(args, "mZ", "--mode", "--context").pos)
	case "rmdir":
		return modeTargets(writeEmptyDir, scanArgs(args, "").pos)
	case "unlink":
		return directTargets(scanArgs(args, "").pos)
	case "touch":
		return directTargets(scanArgs(args, "drt", "--date", "--reference", "--time").pos)
	case "shred":
		return directTargets(scanArgs(args, "ns", "--iterations", "--size", "--random-source").pos)
	case "truncate":
		return directTargets(scanArgs(args, "rs", "--reference", "--size").pos)
	case "patch":
		sc := scanArgs(args, "pFiorDdBYzVg", "--strip", "--fuzz", "--input", "--output", "--reject-file",
			"--directory", "--ifdef", "--prefix", "--basename-prefix", "--suffix", "--version-control", "--get")
		var out []writeTarget
		hasOutput := false
		for _, o := range sc.values("-o", "--output") {
			hasOutput = true
			if o != "" && o != "-" {
				out = append(out, writeTarget{path: o, mode: writeDirect})
			}
		}
		for _, r := range sc.values("-r", "--reject-file") {
			if r != "" && r != "-" {
				out = append(out, writeTarget{path: r, mode: writeDirect})
			}
		}
		dirs := sc.values("-d", "--directory")
		out = append(out, modeTargets(writeSubtree, dirs)...)
		if len(sc.pos) > 0 {
			p := sc.pos[0]
			if len(dirs) > 0 && !filepath.IsAbs(p) && !strings.HasPrefix(p, "~") && !strings.HasPrefix(p, "$") {
				p = filepath.Join(dirs[len(dirs)-1], p)
			}
			out = append(out, writeTarget{path: p, mode: writeDirect})
		} else if len(dirs) == 0 && !hasOutput {
			out = append(out, writeTarget{path: ".", mode: writeSubtree})
		}
		return out
	case "find":
		return findWriteTargets(args)
	case "kubectl":
		// kubectl kustomize -o DIR writes multiple YAML files into DIR (5883.6).
		return modeTargets(writeSubtree, kubectlWriteTargets(args))
	case "kustomize":
		return kustomizeWriteTargets(args)
	case "wp":
		return directTargets(wpWriteTargets(args))
	case "git":
		return directTargets(gitWriteTargets(args))
	case "tar":
		return tarWriteTargets(args)
	case "unzip":
		sc := scanArgs(args, "d")
		if sc.flags["-l"] || sc.flags["-t"] || sc.flags["-p"] || sc.flags["-v"] || sc.flags["-Z"] {
			return nil
		}
		if dirs := sc.val["-d"]; len(dirs) > 0 {
			return modeTargets(writeSubtree, dirs)
		}
		if len(sc.pos) > 0 {
			return []writeTarget{{path: ".", mode: writeSubtree}}
		}
	default:
		if targets, ok := fetcherWriteTargets(name, args); ok {
			return targets
		}
	}
	return nil
}

// urlBaseName extracts the filename segment a remote-name fetcher (`curl -O`,
// `wget`, `aria2c`, `fetch`, `http -d`, `lwp-download`) derives from raw.
// dynamic is true when the filename itself depends on an unexpanded shell
// variable or substitution.
func urlBaseName(raw string) (base string, dynamic bool) {
	s := raw
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	var pathPart string
	if i := strings.Index(s, "://"); i >= 0 {
		rest := s[i+3:]
		slash := strings.IndexByte(rest, '/')
		if slash < 0 {
			return "", strings.Contains(rest, "$") || strings.Contains(rest, subPlaceholder)
		}
		pathPart = rest[slash+1:]
	} else {
		slash := strings.IndexByte(s, '/')
		if slash < 0 {
			return "", strings.Contains(s, "$") || strings.Contains(s, subPlaceholder)
		}
		pathPart = s[slash+1:]
	}
	pathPart = strings.TrimRight(pathPart, "/")
	if pathPart == "" {
		return "", false
	}
	seg := pathPart
	if i := strings.LastIndexByte(seg, '/'); i >= 0 {
		seg = seg[i+1:]
	}
	if strings.Contains(seg, "$") || strings.Contains(seg, subPlaceholder) {
		return seg, true
	}
	if dec, err := url.PathUnescape(seg); err == nil {
		seg = dec
	}
	if strings.Contains(seg, "/") {
		seg = path.Base(seg)
	}
	if seg == "" || seg == "." || seg == ".." || seg == "/" {
		return "", false
	}
	return seg, false
}

// appendJoinedURLDest emits each destination directory and, for every URL with
// a remote filename, filepath.Join(dest, base) so saving a protected filename
// into a parent directory (e.g. `wget -P ~ http://127.0.0.1/.claude.json` or
// `cd ~ && curl -O http://127.0.0.1/.claude.json`) is caught (5883.2). When a
// URL's filename is dynamic (unexpanded shell variable), the destination is
// checked as writeSubtree so dynamic filenames cannot land in $HOME.
func appendJoinedURLDest(out []writeTarget, dests, urls []string, mode writeMode) []writeTarget {
	destMode := mode
	bases := make([]string, 0, len(urls))
	for _, u := range urls {
		base, dyn := urlBaseName(u)
		if dyn && destMode == writeDirect {
			destMode = writeSubtree
		}
		if base != "" {
			bases = append(bases, base)
		}
	}
	for _, d := range dests {
		out = append(out, writeTarget{path: d, mode: destMode})
		for _, base := range bases {
			out = append(out, writeTarget{path: filepath.Join(d, base), mode: writeDirect})
		}
	}
	return out
}

// findRoots splits find(1) arguments into its starting-point paths (defaulting
// to ["."]) and the index where the expression begins.
func findRoots(args []string) (roots []string, exprIdx int) {
	i := 0
	for i < len(args) {
		a := args[i]
		switch {
		case a == "-H" || a == "-L" || a == "-P" || (strings.HasPrefix(a, "-O") && len(a) > 2):
			i++
			continue
		case a == "-D":
			i += 2
			continue
		case a == "-f":
			if i+1 < len(args) {
				roots = append(roots, args[i+1])
			}
			i += 2
			continue
		case a == "--":
			i++
		}
		break
	}
	for i < len(args) {
		a := args[i]
		if a == "" || strings.HasPrefix(a, "-") || a == "(" || a == ")" || a == "!" || a == "," {
			break
		}
		roots = append(roots, a)
		i++
	}
	if len(roots) == 0 {
		roots = []string{"."}
	}
	return roots, i
}

var findOneArgPreds = map[string]bool{
	"-name": true, "-iname": true, "-path": true, "-ipath": true,
	"-wholename": true, "-iwholename": true, "-regex": true, "-iregex": true,
	"-regextype": true, "-type": true, "-xtype": true, "-size": true,
	"-mtime": true, "-mmin": true, "-atime": true, "-amin": true,
	"-ctime": true, "-cmin": true, "-newer": true, "-anewer": true,
	"-cnewer": true, "-perm": true, "-user": true, "-group": true,
	"-uid": true, "-gid": true, "-inum": true, "-links": true,
	"-samefile": true, "-maxdepth": true, "-mindepth": true, "-fstype": true,
	"-printf": true, "-lname": true, "-ilname": true, "-context": true,
	"-files0-from": true,
}

// findNonFilterOneArg are find primaries that take 1 argument but do not
// narrow which entries under the roots can be matched (depth bounds, file
// type, formatting, or output actions).
var findNonFilterOneArg = map[string]bool{
	"-maxdepth": true, "-mindepth": true, "-type": true, "-xtype": true,
	"-regextype": true, "-printf": true, "-fprint": true, "-fprint0": true,
	"-fls": true, "-files0-from": true,
}

// findZeroArgNonFilter are known zero-argument find primaries that do not
// narrow which entries are matched and are not destructive/emitting actions.
var findZeroArgNonFilter = map[string]bool{
	"-true": true, "-false": true, "-prune": true, "-quit": true,
	"-depth": true, "-d": true, "-mount": true, "-xdev": true,
	"-follow": true, "-daystart": true, "-noleaf": true,
	"-warn": true, "-nowarn": true,
	"-ignore_readdir_race": true, "-noignore_readdir_race": true,
	"-readable": true, "-writable": true, "-executable": true,
	"-nouser": true, "-nogroup": true,
}

// findZeroArgActions are zero-argument find actions that delete or emit paths.
var findZeroArgActions = map[string]bool{
	"-delete": true, "-print": true, "-print0": true, "-ls": true,
}

// findOneArgActions are one-argument find actions that emit paths.
var findOneArgActions = map[string]bool{
	"-printf": true, "-fprint": true, "-fprint0": true, "-fls": true,
}

type findEval struct {
	narrows         bool // expression is provably narrower than matching all entries
	unguardedAction bool // an action ran without a preceding narrowing filter
	ok              bool // expression parsed cleanly with only known primaries
}

type findExprParser struct {
	args  []string
	i     int
	depth int
}

func (p *findExprParser) peek() string {
	if p.i < len(p.args) {
		return p.args[p.i]
	}
	return ""
}

// parseOr evaluates disjunctions (`-o` / `-or`). A disjunction narrows only
// when EVERY branch narrows, and fails if any branch runs an unguarded action.
func (p *findExprParser) parseOr() findEval {
	res := p.parseAnd()
	if !res.ok {
		return findEval{}
	}
	for p.i < len(p.args) {
		tok := p.peek()
		if tok != "-o" && tok != "-or" {
			break
		}
		p.i++
		rhs := p.parseAnd()
		if !rhs.ok {
			return findEval{}
		}
		res.narrows = res.narrows && rhs.narrows
		res.unguardedAction = res.unguardedAction || rhs.unguardedAction
	}
	return res
}

// parseAnd evaluates left-to-right conjunctions (explicit `-a`/`-and` or
// implicit juxtaposition). An action on the right is guarded iff a preceding
// term in the conjunction already narrowed.
func (p *findExprParser) parseAnd() findEval {
	res := p.parseUnary()
	if !res.ok {
		return findEval{}
	}
	for p.i < len(p.args) {
		tok := p.peek()
		if tok == ")" || tok == "-o" || tok == "-or" || tok == "," {
			break
		}
		if tok == "-a" || tok == "-and" {
			p.i++
		}
		rhs := p.parseUnary()
		if !rhs.ok {
			return findEval{}
		}
		if !res.narrows && rhs.unguardedAction {
			res.unguardedAction = true
		}
		res.narrows = res.narrows || rhs.narrows
	}
	return res
}

// parseUnary evaluates negation (`!` / `-not`) and parenthesized sub-expressions.
// Negation never counts as narrowing and still propagates any unguarded action.
func (p *findExprParser) parseUnary() findEval {
	if p.i >= len(p.args) || p.depth > 64 {
		return findEval{}
	}
	tok := p.peek()
	if tok == "!" || tok == "-not" {
		p.i++
		p.depth++
		inner := p.parseUnary()
		p.depth--
		if !inner.ok {
			return findEval{}
		}
		return findEval{narrows: false, unguardedAction: inner.unguardedAction, ok: true}
	}
	if tok == "(" {
		p.i++
		p.depth++
		inner := p.parseOr()
		p.depth--
		if !inner.ok || p.peek() != ")" {
			return findEval{}
		}
		p.i++
		return inner
	}
	return p.parsePrimary()
}

func (p *findExprParser) parsePrimary() findEval {
	if p.i >= len(p.args) {
		return findEval{}
	}
	a := p.args[p.i]
	switch {
	case a == ")" || a == "-a" || a == "-and" || a == "-o" || a == "-or" || a == ",":
		return findEval{}
	case a == "-exec" || a == "-execdir" || a == "-ok" || a == "-okdir":
		p.i++
		for p.i < len(p.args) && p.args[p.i] != ";" && p.args[p.i] != "+" {
			p.i++
		}
		if p.i >= len(p.args) {
			return findEval{}
		}
		p.i++
		return findEval{unguardedAction: true, ok: true}
	case a == "-fprintf":
		if p.i+2 >= len(p.args) {
			return findEval{}
		}
		p.i += 3
		return findEval{unguardedAction: true, ok: true}
	case a == "-empty":
		p.i++
		return findEval{narrows: true, ok: true}
	case findZeroArgActions[a]:
		p.i++
		return findEval{unguardedAction: true, ok: true}
	case findZeroArgNonFilter[a]:
		p.i++
		return findEval{ok: true}
	case findOneArgActions[a]:
		if p.i+1 >= len(p.args) {
			return findEval{}
		}
		p.i += 2
		return findEval{unguardedAction: true, ok: true}
	case findNonFilterOneArg[a]:
		if p.i+1 >= len(p.args) {
			return findEval{}
		}
		p.i += 2
		return findEval{ok: true}
	case findOneArgPreds[a] || (strings.HasPrefix(a, "-newer") && len(a) == 8):
		if p.i+1 >= len(p.args) {
			return findEval{}
		}
		val := p.args[p.i+1]
		p.i += 2
		return findEval{narrows: findPrimaryNarrows(a, val), ok: true}
	default:
		// Fail closed on any unknown primary so its arity or semantics can
		// never mis-parse the expression or spoof a narrowing filter.
		return findEval{}
	}
}

// findHasFilter reports whether args[exprIdx:] is a provably narrowing find(1)
// expression with no unguarded destructive/emitting action. Fails closed on
// comma operators, disjunctions with an unfiltered branch, negations, unknown
// primaries, syntax errors, and tautological predicates (e.g. -name '*',
// -false -o -delete, -delete -name '*.tmp', -size +0).
func findHasFilter(args []string, exprIdx int) bool {
	if exprIdx >= len(args) {
		return false
	}
	p := findExprParser{args: args[exprIdx:]}
	res := p.parseOr()
	if !res.ok || p.i != len(p.args) {
		return false
	}
	return res.narrows && !res.unguardedAction
}

// findPrimaryNarrows is a strict positive allow-list of find primaries that
// provably restrict the matched set without matching the whole tree.
func findPrimaryNarrows(pred, val string) bool {
	if val == "" || strings.Contains(val, "$") || strings.Contains(val, subPlaceholder) {
		return false
	}
	switch pred {
	case "-name", "-iname":
		return hasLiteralAlnumGlob(val)
	case "-path", "-ipath", "-wholename", "-iwholename":
		v := val
		for strings.HasPrefix(v, "./") {
			v = v[2:]
		}
		return hasLiteralAlnumGlob(v)
	case "-size":
		rest, ok := strings.CutPrefix(val, "+")
		if !ok || rest == "" {
			return false
		}
		unit := rest[len(rest)-1]
		if strings.IndexByte("bcwkMG", unit) >= 0 {
			rest = rest[:len(rest)-1]
		}
		n, err := strconv.Atoi(rest)
		return err == nil && n > 0
	case "-mtime", "-atime", "-ctime", "-mmin", "-amin", "-cmin":
		rest, ok := strings.CutPrefix(val, "+")
		if !ok || rest == "" {
			return false
		}
		n, err := strconv.Atoi(rest)
		return err == nil && n > 0
	}
	return false
}

// hasLiteralAlnumGlob reports whether glob pattern s contains at least one
// literal ASCII letter or digit outside `[...]` character classes (and has no
// unclosed `[`), rejecting match-all patterns like `*`, `?*`, `*.*`, `[a-z]*`.
func hasLiteralAlnumGlob(s string) bool {
	hasAlnum := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if i+1 < len(s) {
				i++
				c := s[i]
				if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
					hasAlnum = true
				}
			}
		case '[':
			j := i + 1
			if j < len(s) && (s[j] == '!' || s[j] == '^') {
				j++
			}
			if j < len(s) && s[j] == ']' {
				j++
			}
			for j < len(s) && s[j] != ']' {
				j++
			}
			if j >= len(s) {
				return false
			}
			i = j
		case '*', '?':
		default:
			c := s[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
				hasAlnum = true
			}
		}
	}
	return hasAlnum
}

// findWriteTargets extracts write targets for find(1) actions: `-delete`
// (writeDestroyTree when unfiltered, writeSubtree when filtered so repo temp
// cleanup like `find . -name '*.tmp' -delete` stays allowed while
// `find ~/.claude -name settings.json -delete` and `find . -delete` are
// refused) and output-file actions `-fprint`, `-fprint0`, `-fprintf`, `-fls`.
func findWriteTargets(args []string) []writeTarget {
	roots, exprIdx := findRoots(args)
	var out []writeTarget
	hasDelete := false
	for i := exprIdx; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-delete":
			hasDelete = true
		case a == "-fprint" || a == "-fprint0" || a == "-fls":
			if i+1 < len(args) {
				out = append(out, writeTarget{path: args[i+1], mode: writeDirect})
				i++
			}
		case a == "-fprintf":
			if i+1 < len(args) {
				out = append(out, writeTarget{path: args[i+1], mode: writeDirect})
			}
			i += 2
		case a == "-exec" || a == "-execdir" || a == "-ok" || a == "-okdir":
			for i+1 < len(args) && args[i+1] != ";" && args[i+1] != "+" {
				i++
			}
			if i+1 < len(args) {
				i++
			}
		case findOneArgPreds[a] || (strings.HasPrefix(a, "-newer") && len(a) == 8):
			if i+1 < len(args) {
				i++
			}
		}
	}
	if hasDelete {
		mode := writeDestroyTree
		if findHasFilter(args, exprIdx) {
			mode = writeSubtree
		}
		out = append(out, modeTargets(mode, roots)...)
	}
	return out
}

func usesXargs(words []string, unwrappedName string) bool {
	for _, w := range words {
		b := path.Base(w)
		if b == "xargs" {
			return true
		}
		if b == unwrappedName {
			break
		}
	}
	return false
}

var xargsLongOpts = []string{
	"arg-file",
	"delimiter",
	"eof",
	"exit",
	"help",
	"interactive",
	"max-args",
	"max-chars",
	"max-lines",
	"max-procs",
	"no-run-if-empty",
	"null",
	"open-tty",
	"process-slot-var",
	"replace",
	"show-limits",
	"verbose",
	"version",
}

func resolveXargsLongOpt(name string) (string, bool) {
	if name == "" {
		return "", false
	}
	match := ""
	for _, cand := range xargsLongOpts {
		if cand == name {
			return cand, true
		}
		if strings.HasPrefix(cand, name) {
			if match != "" {
				return "", false
			}
			match = cand
		}
	}
	return match, match != ""
}

// unwrapXargs parses GNU and BSD xargs flags (including bundled short flags,
// long options with mandatory values, unambiguous GNU long-option prefixes,
// optional -i/--replace, and -l [N]) and returns the wrapped command words,
// aligned open marks, any -I/-i/-J/--replace placeholder, and any guard hit.
func unwrapXargs(args []string, open []bool) ([]string, []bool, string, *guardHit) {
	if len(open) != len(args) {
		open = nil
	}
	repl := ""
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") && args[i] != "-" {
		a := args[i]
		i++
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "--") {
			optName, optVal, hasVal := strings.Cut(strings.TrimPrefix(a, "--"), "=")
			canon, ok := resolveXargsLongOpt(optName)
			if !ok {
				continue
			}
			switch canon {
			case "arg-file", "delimiter", "max-args", "max-chars", "max-lines", "max-procs":
				if !hasVal && i < len(args) {
					i++
				}
			case "process-slot-var":
				var val string
				if hasVal {
					val = optVal
				} else if i < len(args) {
					val = args[i]
					i++
				}
				if guardMarkers[val] {
					return nil, nil, "", hit(ruleGuard, "clearing what marks the session as unattended", "xargs --process-slot-var", val)
				}
			case "replace":
				if hasVal {
					repl = optVal
				} else {
					repl = "{}"
				}
			}
			continue
		}
		for j := 1; j < len(a); j++ {
			switch a[j] {
			case 'I', 'J':
				if j+1 < len(a) {
					repl = a[j+1:]
				} else if i < len(args) {
					repl = args[i]
					i++
				}
				j = len(a)
			case 'i':
				if j+1 < len(a) {
					repl = a[j+1:]
				} else {
					repl = "{}"
				}
				j = len(a)
			case 'a', 'd', 'E', 'L', 'n', 'P', 's', 'R', 'S':
				if j+1 == len(a) && i < len(args) {
					i++
				}
				j = len(a)
			case 'e':
				j = len(a)
			case 'l':
				if j+1 == len(a) && i+1 < len(args) && isDigits(args[i]) {
					i++
				}
				j = len(a)
			}
		}
	}
	return args[i:], sliceOpen(open, i), repl, nil
}

// xargsWords is the command xargs runs, rest, with the paths find source id
// emits put where -I, -i, -J or --replace says, or else last.
func xargsWords(words, rest []string, id int) []string {
	idx := slices.IndexFunc(words, func(w string) bool { return path.Base(w) == "xargs" })
	repl := ""
	if idx >= 0 {
		_, _, repl, _ = unwrapXargs(words[idx+1:], nil)
	}
	tok := guardFoundToken(id)
	if repl == "" {
		return append(slices.Clip(rest), tok)
	}
	out := make([]string, len(rest))
	for i, w := range rest {
		out[i] = strings.ReplaceAll(w, repl, tok)
	}
	return out
}

// fetcherWriteTargets returns filesystem write targets for every command in
// fetchers (plus ok=true so a structural test enforces that fetchers and
// writeTargets never drift apart).
func fetcherWriteTargets(name string, args []string) ([]writeTarget, bool) {
	switch name {
	case "curl":
		sc := scanArgs(args, curlValShort, curlValLong...)
		outDirs := sc.val["--output-dir"]
		baseDir := ""
		if len(outDirs) > 0 {
			baseDir = outDirs[len(outDirs)-1]
		}
		var out []writeTarget
		for _, o := range sc.values("-o", "--output") {
			if o == "" || o == "-" {
				continue
			}
			if baseDir != "" && !filepath.IsAbs(o) && !strings.HasPrefix(o, "~") && !strings.HasPrefix(o, "$") {
				out = append(out, writeTarget{path: filepath.Join(baseDir, o), mode: writeDirect})
			} else {
				out = append(out, writeTarget{path: o, mode: writeDirect})
			}
		}
		out = append(out, directTargets(sc.values(curlAuxWriteFlags...))...)
		for _, w := range sc.values("-w", "--write-out") {
			targets, _, _ := parseCurlWriteOut(w)
			out = append(out, directTargets(targets)...)
		}
		remoteWrite := sc.flags["-O"] || sc.flags["--remote-name"] || sc.flags["--remote-name-all"] ||
			sc.flags["-J"] || sc.flags["--remote-header-name"]
		dirMode := writeDirect
		if sc.flags["-J"] || sc.flags["--remote-header-name"] {
			dirMode = writeSubtree
		}
		urls := append(append([]string(nil), sc.pos...), sc.val["--url"]...)
		if remoteWrite {
			dests := outDirs
			if len(dests) == 0 {
				dests = []string{"."}
			}
			out = appendJoinedURLDest(out, dests, urls, dirMode)
		} else if len(outDirs) > 0 {
			out = append(out, modeTargets(writeDirect, outDirs)...)
		}
		return out, true
	case "wget":
		return wgetWriteTargets(args), true
	case "aria2c":
		sc := scanArgs(args, aria2cValShort, aria2cValLong...)
		dirs := sc.values("-d", "--dir")
		baseDir := ""
		if len(dirs) > 0 {
			baseDir = dirs[len(dirs)-1]
		}
		var out []writeTarget
		outs := sc.values("-o", "--out")
		for _, o := range outs {
			if o == "" {
				continue
			}
			if baseDir != "" && !filepath.IsAbs(o) && !strings.HasPrefix(o, "~") && !strings.HasPrefix(o, "$") {
				out = append(out, writeTarget{path: filepath.Join(baseDir, o), mode: writeDirect})
			} else {
				out = append(out, writeTarget{path: o, mode: writeDirect})
			}
		}
		for _, l := range sc.values("-l", "--log") {
			if l != "" && l != "-" {
				out = append(out, writeTarget{path: l, mode: writeDirect})
			}
		}
		out = append(out, directTargets(sc.values(aria2cAuxWriteFlags...))...)
		for _, idxOut := range sc.val["--index-out"] {
			if _, p, ok := strings.Cut(idxOut, "="); ok && p != "" {
				if baseDir != "" && !filepath.IsAbs(p) && !strings.HasPrefix(p, "~") && !strings.HasPrefix(p, "$") {
					out = append(out, writeTarget{path: filepath.Join(baseDir, p), mode: writeDirect})
				} else {
					out = append(out, writeTarget{path: p, mode: writeDirect})
				}
			}
		}
		help := sc.flags["-h"] || sc.flags["--help"] || sc.flags["-v"] || sc.flags["--version"]
		if len(outs) == 0 && !help && len(sc.pos) > 0 {
			dests := dirs
			if len(dests) == 0 {
				dests = []string{"."}
			}
			out = appendJoinedURLDest(out, dests, sc.pos, writeDirect)
		} else if len(dirs) > 0 {
			out = append(out, directTargets(dirs)...)
		}
		return out, true
	case "fetch":
		sc := scanArgs(args, "oBSTwN", "--output")
		outs := sc.values("-o", "--output")
		var out []writeTarget
		for _, o := range outs {
			if o != "" && o != "-" {
				out = append(out, writeTarget{path: o, mode: writeDirect})
			}
		}
		if len(outs) == 0 && !sc.flags["-s"] && !sc.flags["-h"] && !sc.flags["--help"] && len(sc.pos) > 0 {
			out = appendJoinedURLDest(out, []string{"."}, sc.pos, writeDirect)
		}
		return out, true
	case "http", "https", "xh":
		sc := scanArgs(args, httpValShort, httpValLong...)
		var out []writeTarget
		outs := outputValues(sc)
		for _, o := range outs {
			if o != "" && o != "-" {
				out = append(out, writeTarget{path: o, mode: writeDirect})
			}
		}
		out = append(out, directTargets(sc.val["--session"])...)
		if (sc.flags["-d"] || sc.flags["--download"]) && len(outs) == 0 {
			out = appendJoinedURLDest(out, []string{"."}, sc.pos, writeDirect)
		}
		return out, true
	case "lwp-download":
		sc := scanArgs(args, "")
		if len(sc.pos) >= 2 {
			return appendJoinedURLDest(nil, sc.pos[1:2], sc.pos[:1], writeDirect), true
		}
		if len(sc.pos) == 1 {
			return appendJoinedURLDest(nil, []string{"."}, sc.pos[:1], writeDirect), true
		}
		return nil, true
	case "lwp-request":
		// lwp-request always writes responses to stdout; -o selects an HTML
		// output format (ps, text, html, links, dump), not an output file.
		return nil, true
	default:
		return nil, false
	}
}

// gitWriteTargets returns output files/directories written by read-style git
// subcommands (any subcommand accepting `--output`, `archive -o`,
// `format-patch -o/--output-directory` or implicit cwd, and `bundle create`).
func gitWriteTargets(args []string) []string {
	opts, verb, subIdx := parseGitGlobals(args)
	var chdirs []string
	for _, opt := range opts {
		if opt.kind == "-C" {
			chdirs = append(chdirs, opt.val)
		}
	}
	var rawTargets []string
	subArgs := args[subIdx:]
	// Extract --output / --output= uniformly across all git subcommands so
	// every diff-option command (diff, log, show, diff-tree, diff-index,
	// diff-files, format-patch, whatchanged, reflog, range-diff, stash show)
	// and archive is covered without subcommand-list drift.
	for i := 0; i < len(subArgs); i++ {
		a := subArgs[i]
		if a == "--" {
			break
		}
		if v, ok := strings.CutPrefix(a, "--output="); ok {
			rawTargets = append(rawTargets, v)
		} else if a == "--output" && i+1 < len(subArgs) {
			i++
			rawTargets = append(rawTargets, subArgs[i])
		}
	}
	switch verb {
	case "archive":
		for i := 0; i < len(subArgs); i++ {
			a := subArgs[i]
			if a == "--" {
				break
			}
			switch {
			case a == "-o" && i+1 < len(subArgs):
				i++
				rawTargets = append(rawTargets, subArgs[i])
			case strings.HasPrefix(a, "-o") && len(a) > 2:
				rawTargets = append(rawTargets, a[2:])
			}
		}
	case "format-patch":
		toStdout := false
		help := false
		for i := 0; i < len(subArgs); i++ {
			a := subArgs[i]
			if a == "--" {
				break
			}
			switch {
			case a == "--stdout":
				toStdout = true
			case a == "-h" || a == "--help":
				help = true
			case strings.HasPrefix(a, "--output-directory="):
				_, v, _ := strings.Cut(a, "=")
				rawTargets = append(rawTargets, v)
			case (a == "-o" || a == "--output-directory") && i+1 < len(subArgs):
				i++
				rawTargets = append(rawTargets, subArgs[i])
			case strings.HasPrefix(a, "-o") && len(a) > 2:
				rawTargets = append(rawTargets, a[2:])
			}
		}
		if len(rawTargets) == 0 && !toStdout && !help {
			rawTargets = append(rawTargets, ".")
		}
	case "bundle":
		if len(subArgs) >= 2 && subArgs[0] == "create" {
			sc := scanArgs(subArgs[1:], "", "--version")
			if len(sc.pos) > 0 && sc.pos[0] != "-" {
				rawTargets = append(rawTargets, sc.pos[0])
			}
		}
	}
	if len(rawTargets) == 0 || len(chdirs) == 0 {
		return rawTargets
	}
	base := ""
	for _, d := range chdirs {
		if base == "" || filepath.IsAbs(d) {
			base = d
		} else {
			base = filepath.Join(base, d)
		}
	}
	out := make([]string, 0, len(rawTargets))
	for _, t := range rawTargets {
		if t != "" && !filepath.IsAbs(t) && !strings.HasPrefix(t, "~") && !strings.HasPrefix(t, "$") {
			out = append(out, filepath.Join(base, t))
		} else {
			out = append(out, t)
		}
	}
	return out
}

// tarUnreadableDeleteHit fails closed when `tar --remove-files` reads paths to
// delete from `-T` / `--files-from` (or legacy cluster `T`), because the guard
// cannot read the file list.
func tarUnreadableDeleteHit(args []string) *guardHit {
	removeFiles := false
	hasFilesFrom := false
	start := 0
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cluster := args[0]
		if strings.ContainsRune(cluster, 'T') {
			hasFilesFrom = true
		}
		argIdx := 1
		for i := 0; i < len(cluster) && argIdx < len(args); i++ {
			switch cluster[i] {
			case 'f', 'C', 'b', 'T', 'X':
				argIdx++
			}
		}
		start = argIdx
	}
	for i := start; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		switch {
		case a == "--remove-files":
			removeFiles = true
		case a == "-T" || a == "--files-from":
			hasFilesFrom = true
			if i+1 < len(args) {
				i++
			}
		case strings.HasPrefix(a, "--files-from=") || (strings.HasPrefix(a, "-T") && len(a) > 2):
			hasFilesFrom = true
		case (a == "-C" || a == "--directory" || a == "-f" || a == "--file" || a == "-b" || a == "-X" || a == "--add-file") && i+1 < len(args):
			i++
		default:
			if !strings.HasPrefix(a, "--") {
				for j := 1; j < len(a); j++ {
					switch a[j] {
					case 'T':
						hasFilesFrom = true
						if j+1 == len(a) && i+1 < len(args) {
							i++
						}
						j = len(a)
					case 'C', 'f', 'b', 'X':
						if j+1 == len(a) && i+1 < len(args) {
							i++
						}
						j = len(a)
					}
				}
			}
		}
	}
	if removeFiles && hasFilesFrom {
		return hit(ruleGuard, "deleting files named in a list the guard can't read", "tar", "--remove-files -T")
	}
	return nil
}

// tarWriteTargets returns paths tar writes or deletes, tagged by mutation mode:
//   - Archive outputs (-f/--file and legacy f, excluding "-") on create/append/update/catenate/delete (writeDirect).
//   - Filesystem targets (-C/--directory and legacy C, or "." when omitted) on extract or unknown modes (writeSubtree).
//   - Source paths (resolved under preceding -C) whenever --remove-files is set (writeDestroyTree).
func tarWriteTargets(args []string) []writeTarget {
	sc := scanArgs(args, "Cf", "--directory", "--file")
	create := sc.flags["-c"] || sc.flags["--create"] ||
		sc.flags["-r"] || sc.flags["--append"] ||
		sc.flags["-u"] || sc.flags["--update"] ||
		sc.flags["-A"] || sc.flags["--catenate"] || sc.flags["--concatenate"] ||
		sc.flags["--delete"]
	list := sc.flags["-t"] || sc.flags["--list"] || sc.flags["-d"] || sc.flags["--diff"] || sc.flags["--compare"]
	extract := sc.flags["-x"] || sc.flags["--extract"] || sc.flags["--get"]
	removeFiles := sc.flags["--remove-files"]
	toStdout := sc.flags["-O"] || sc.flags["--to-stdout"]
	var legacyFiles []string
	var legacyDirs []string
	legacyArgStart := 0
	if !create && !list && !extract && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cluster := args[0]
		create = strings.ContainsAny(cluster, "cruA")
		list = strings.ContainsAny(cluster, "td")
		extract = strings.Contains(cluster, "x")
		toStdout = toStdout || strings.Contains(cluster, "O")
		argIdx := 1
		for i := 0; i < len(cluster) && argIdx < len(args); i++ {
			switch cluster[i] {
			case 'f':
				legacyFiles = append(legacyFiles, args[argIdx])
				argIdx++
			case 'C':
				legacyDirs = append(legacyDirs, args[argIdx])
				argIdx++
			case 'b', 'T', 'X':
				argIdx++
			}
		}
		legacyArgStart = argIdx
	}
	if !create && !list && !extract && !removeFiles && (sc.flags["--version"] || sc.flags["--help"] || sc.flags["-?"]) {
		return nil
	}
	var out []writeTarget
	if create && !extract {
		for _, f := range append(sc.values("-f", "--file"), legacyFiles...) {
			if f != "" && f != "-" {
				out = append(out, writeTarget{path: f, mode: writeDirect})
			}
		}
	}
	allDirs := append(append(append([]string(nil), sc.val["-C"]...), sc.val["--directory"]...), legacyDirs...)
	if (extract || (!create && !list)) && !toStdout {
		if len(allDirs) == 0 {
			out = append(out, writeTarget{path: ".", mode: writeSubtree})
		} else {
			out = append(out, modeTargets(writeSubtree, allDirs)...)
		}
	}
	if removeFiles {
		// --remove-files deletes every archived source path after adding it.
		curDir := ""
		if len(legacyDirs) > 0 {
			curDir = legacyDirs[len(legacyDirs)-1]
		}
		addTarget := func(p string) {
			if p == "" {
				return
			}
			if curDir != "" && !filepath.IsAbs(p) && !strings.HasPrefix(p, "~") && !strings.HasPrefix(p, "$") {
				out = append(out, writeTarget{path: filepath.Join(curDir, p), mode: writeDestroyTree})
			} else {
				out = append(out, writeTarget{path: p, mode: writeDestroyTree})
			}
		}
		endOpts := false
		for i := legacyArgStart; i < len(args); i++ {
			a := args[i]
			if !endOpts && strings.HasPrefix(a, "-") && a != "-" {
				if a == "--" {
					endOpts = true
					continue
				}
				switch {
				case (a == "-C" || a == "--directory") && i+1 < len(args):
					i++
					curDir = args[i]
				case strings.HasPrefix(a, "--directory="):
					_, curDir, _ = strings.Cut(a, "=")
				case strings.HasPrefix(a, "-C") && len(a) > 2:
					curDir = a[2:]
				case a == "--add-file" && i+1 < len(args):
					i++
					addTarget(args[i])
				case strings.HasPrefix(a, "--add-file="):
					_, p, _ := strings.Cut(a, "=")
					addTarget(p)
				case (a == "-f" || a == "--file" || a == "-b" || a == "-T" || a == "--files-from" || a == "-X") && i+1 < len(args):
					i++
				default:
					// Short cluster ending in valued flag (e.g. -cf FILE, -C DIR).
					if !strings.HasPrefix(a, "--") {
						for j := 1; j < len(a); j++ {
							switch a[j] {
							case 'C':
								if j+1 < len(a) {
									curDir = a[j+1:]
								} else if i+1 < len(args) {
									i++
									curDir = args[i]
								}
								j = len(a)
							case 'f', 'b', 'T', 'X':
								if j+1 == len(a) && i+1 < len(args) {
									i++
								}
								j = len(a)
							}
						}
					}
				}
				continue
			}
			addTarget(a)
		}
	}
	return out
}
