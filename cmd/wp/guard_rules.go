package main

import (
	"net/netip"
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
)

// guardHit is a refused call.
type guardHit struct {
	rule   string
	reason string
	what   string
	ask    bool
	way    string
}

func hit(rule, reason string, words ...string) *guardHit {
	return &guardHit{rule: rule, reason: reason, what: strings.Join(words, " ")}
}

// guard is one call's check. dir follows `cd` through the command; lost is
// set once a `cd` goes where the guard can't tell ($DIR, -).
type guard struct {
	site                  guardSite
	dir                   string
	server                string
	origin                func() string
	orig                  *string
	lost                  bool
	installedDirs         map[string]bool
	inherit               bool
	contained             bool
	pipeFetch             bool
	detached              bool
	envHosts              func() []string
	open                  []bool
	vars                  map[string][]string // may-be over-approximation for deny checks (write targets, git dirs/env)
	safeVars              map[string]string   // strictly sound single-value bindings for allow-listing fetch URLs/configs
	safeVarsCond          map[string]bool     // safeVars keys bound in the current && chain (cleared on ; / \n / ||)
	safeVarsPoisoned      bool                // sticky: dynamic/metaprogramming construct ran; do not trust new bindings
	serverVarMayBeTainted bool                // WAYPOINT_SERVER / WP_SERVER may have been mutated in this command
	ifsTouched            bool                // IFS was assigned/unset; unquoted fetch expansions must fail closed
	expandSteps           int
}

func cloneDirSet(src map[string]bool) map[string]bool {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]bool, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func (g *guard) wipeSafeVars() {
	g.safeVars = nil
	g.safeVarsCond = nil
	g.serverVarMayBeTainted = true
}

func (g *guard) poisonSafeVars() {
	g.safeVars = nil
	g.safeVarsCond = nil
	g.safeVarsPoisoned = true
	g.serverVarMayBeTainted = true
}

func (g *guard) hasInstalledDir(dir string) bool {
	if dir == "" || len(g.installedDirs) == 0 {
		return false
	}
	for d := dir; ; d = filepath.Dir(d) {
		if g.installedDirs[d] {
			return true
		}
		if d == filepath.Dir(d) {
			return false
		}
	}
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
	case host == "localhost", host == "::1", host == "0.0.0.0", strings.HasSuffix(host, ".localhost"), isLoopbackIP(host):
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
	return g.script(parseShell(command), 0)
}

const guardMaxDepth = 5

// script checks a list of simple commands.
func (g *guard) script(cmds []*guardCmd, depth int) *guardHit {
	if depth > guardMaxDepth {
		return hit(ruleGuard, "command nesting too deep for the guard to read")
	}
	type groupFrame struct {
		group                 *guardGroup
		dir                   string
		lost                  bool
		vars                  map[string][]string
		safeVars              map[string]string
		safeVarsCond          map[string]bool
		safeVarsPoisoned      bool
		serverVarMayBeTainted bool
		ifsTouched            bool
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
	syncGroup := func(target *guardGroup) {
		for len(stack) > 0 && !inGroup(target, stack[len(stack)-1].group) {
			f := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			// A ( ... ) subshell isolates dir and vars, but a lockfile install
			// inside it persists on disk, so installedDirs carries out (WP-2689).
			g.dir, g.lost, g.vars = f.dir, f.lost, f.vars
			g.safeVars, g.safeVarsCond = f.safeVars, f.safeVarsCond
			g.safeVarsPoisoned, g.serverVarMayBeTainted, g.ifsTouched = f.safeVarsPoisoned, f.serverVarMayBeTainted, f.ifsTouched
		}
		var top *guardGroup
		if len(stack) > 0 {
			top = stack[len(stack)-1].group
		}
		if target == top {
			return
		}
		var push []*guardGroup
		for p := target; p != nil && p != top; p = p.Parent {
			push = append(push, p)
		}
		for j := len(push) - 1; j >= 0; j-- {
			stack = append(stack, groupFrame{
				group:                 push[j],
				dir:                   g.dir,
				lost:                  g.lost,
				vars:                  cloneVars(g.vars),
				safeVars:              cloneStringMap(g.safeVars),
				safeVarsCond:          cloneDirSet(g.safeVarsCond),
				safeVarsPoisoned:      g.safeVarsPoisoned,
				serverVarMayBeTainted: g.serverVarMayBeTainted,
				ifsTouched:            g.ifsTouched,
			})
		}
	}
	defer syncGroup(nil)

	fetch := false
	var pipeInstalledDirs map[string]bool
	for i, c := range cmds {
		syncGroup(c.Group)
		first := i == 0
		prevFeedsPipe := i > 0 && cmds[i-1].FeedsPipe
		if !c.PipeIn {
			if !prevFeedsPipe || !c.FeedsPipe {
				fetch = false
			}
			if !c.AndIn && len(g.safeVarsCond) > 0 {
				for k := range g.safeVarsCond {
					delete(g.safeVars, k)
				}
				g.safeVarsCond = nil
			}
			if c.AndIn && len(pipeInstalledDirs) > 0 {
				g.installedDirs = pipeInstalledDirs
			} else if !c.AndIn && (!g.inherit || !first) {
				g.installedDirs = nil
			}
			pipeInstalledDirs = nil
		} else {
			if len(g.installedDirs) > 0 {
				pipeInstalledDirs = g.installedDirs
			}
			g.installedDirs = nil
		}
		if c.FuncDef {
			g.poisonSafeVars()
		}
		if c.MathBefore || cmdHasBracedAssign(c) {
			g.wipeSafeVars()
		}
		for _, sub := range c.Subs {
			if h := g.child(sub, depth+1); h != nil {
				return h
			}
		}
		// Subshell commands (pipelines or background &) cannot mutate the
		// outer shell's variables.
		inSubshell := c.Detached || c.PipeIn || (i+1 < len(cmds) && cmds[i+1].PipeIn)
		// Pure shell assignments (including NAME+=val) apply after evaluating
		// redirects on the same command, and union with prior values so
		// conditional/branch overwrites never hide an earlier target (WP-2182).
		if len(c.Words) > 0 && allShellAssigns(c.Words) {
			if h := g.writes(c, "", nil); h != nil {
				return h
			}
			for _, w := range c.Words {
				if isAssignment(w) {
					if h := g.keep(g.assignHit(w)); h != nil {
						return h
					}
				}
			}
			if !inSubshell {
				g.recordAssigns(c.Words, true)
				g.recordSafeAssigns(c.Words, c.Conditional, c.AndIn)
			}
			if h := g.writes(c, "", nil); h != nil {
				return h
			}
			continue
		}
		dirBefore, lostBefore := g.dir, g.lost
		rest, restOpen, assigns, extraScripts, inChild, h := g.unwrap(c.Words, c.Open)
		if h != nil {
			return h
		}
		var name string
		var args []string
		if len(rest) > 0 {
			name, args = path.Base(rest[0]), rest[1:]
		}
		if isFetcher(name) {
			for _, w := range assigns {
				if h := fetchHomeHit(w); h != nil {
					return h
				}
			}
		}
		// In bash, a command's own redirects and arguments expand with the
		// outer shell's variables before per-command prefix assignments take
		// effect in the child environment (e.g. D=/etc; D=/tmp cp a $D/hosts
		// expands $D to /etc, while D=/etc bash -c 'echo x > $D/hosts' sees
		// D=/etc inside the child shell).
		if len(assigns) > 0 {
			if h := g.writes(c, name, args); h != nil {
				return h
			}
		}
		var savedVars map[string][]string
		var prefixVars map[string][]string
		scopedAssigns := len(rest) > 0 && len(assigns) > 0
		if scopedAssigns {
			savedVars = cloneVars(g.vars)
			g.recordAssigns(assigns, false)
			if name == "eval" && !inChild && !inSubshell {
				prefixVars = cloneVars(g.vars)
			}
			// In POSIX sh, prefix assignments on special builtins persist in
			// the outer shell; drop those keys from safeVars and propagate
			// IFS/server-var taint so no stale binding survives.
			if !inChild && !inSubshell && posixSpecialBuiltins[name] {
				for _, w := range assigns {
					if k, _, ok := strings.Cut(w, "="); ok {
						k = strings.TrimSuffix(k, "+")
						delete(g.safeVars, k)
						delete(g.safeVarsCond, k)
						if k == "IFS" {
							g.ifsTouched = true
						}
						if k == "WAYPOINT_SERVER" || k == "WP_SERVER" {
							g.serverVarMayBeTainted = true
						}
					}
				}
			}
		} else if len(rest) == 0 && len(assigns) > 0 && !inSubshell {
			g.recordAssigns(assigns, true)
			if !inChild {
				g.recordSafeAssigns(assigns, c.Conditional, c.AndIn)
			}
		}
		prev := g.open
		if len(args) > 0 && len(restOpen) == len(rest) {
			g.open = restOpen[1:]
		} else {
			g.open = nil
		}
		prevPipeFetch, prevDetached := g.pipeFetch, g.detached
		g.pipeFetch, g.detached = fetch && c.PipeIn, c.Detached
		for _, sh := range extraScripts {
			if h = g.wpShellHit(c, "wp", sh, depth); h != nil {
				break
			}
		}
		if h == nil {
			h = g.simple(c, name, args, depth)
		}
		g.pipeFetch, g.detached = prevPipeFetch, prevDetached
		g.open = prev
		if inChild {
			g.dir, g.lost = dirBefore, lostBefore
		}
		if scopedAssigns {
			if name == "eval" && !inChild && !inSubshell {
				// Preserve variable writes that eval made to g.vars (including
				// POSIX-persisted writes to prefix-assigned names) while
				// restoring untouched prefix-assigned names to savedVars.
				evalVars := g.vars
				g.vars = savedVars
				for k, vs := range evalVars {
					if !slices.Equal(vs, prefixVars[k]) {
						g.setVarValues(k, vs, true)
					}
				}
			} else {
				g.vars = savedVars
			}
		}
		// After the restore: track outer-shell dynamic writers and update safeVars.
		if !inChild && !inSubshell {
			if name == "read" {
				g.recordRead(args)
			}
			g.updateSafeVarsAfterCmd(c, rest, name, args)
		}
		if h != nil {
			return h
		}
		if g.expandSteps > maxGuardTotalSteps {
			return hit(ruleGuard, "too much shell expansion for the guard to read", name)
		}
		switch {
		case isFetcher(name):
			if !c.PipeOutCut || (i+1 < len(cmds) && cmds[i+1].PipeIn) {
				fetch = true
			}
		case fetch && c.PipeIn && readsStdinAsCode(name, args):
			if h := g.keep(hit(ruleWebCode, "running code downloaded from the web", "… |", name)); h != nil {
				return h
			}
		}
	}
	return nil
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
	return g.childScope(cmds, depth, true)
}

func (g *guard) childScope(cmds []*guardCmd, depth int, inheritSafeVars bool) *guardHit {
	dir, lost := g.dir, g.lost
	installedDirs := cloneDirSet(g.installedDirs)
	inherit, pipeFetch, detached := g.inherit, g.pipeFetch, g.detached
	savedVars := cloneVars(g.vars)
	savedSafeVars := cloneStringMap(g.safeVars)
	savedSafeCond := cloneDirSet(g.safeVarsCond)
	savedPoisoned, savedSrvTaint, savedIFS := g.safeVarsPoisoned, g.serverVarMayBeTainted, g.ifsTouched
	g.inherit = true
	g.pipeFetch = false
	g.detached = false
	if !inheritSafeVars {
		g.safeVars = nil
		g.safeVarsCond = nil
		g.safeVarsPoisoned = false
		g.ifsTouched = false
	}
	defer func() {
		g.dir, g.lost, g.installedDirs, g.inherit, g.pipeFetch, g.detached = dir, lost, installedDirs, inherit, pipeFetch, detached
		g.vars = savedVars
		g.safeVars, g.safeVarsCond = savedSafeVars, savedSafeCond
		g.safeVarsPoisoned, g.serverVarMayBeTainted, g.ifsTouched = savedPoisoned, savedSrvTaint, savedIFS
	}()
	return g.script(cmds, depth)
}

func (g *guard) expandPaths(raw string, stripUnknown bool) []string {
	exps, _ := expandShellVars(raw, g.site.home, g.vars, stripUnknown, &g.expandSteps)
	return exps
}

func (g *guard) resolve(dir, raw string) string {
	for _, exp := range g.expandPaths(raw, false) {
		if p := g.site.resolve(dir, exp); p != "" {
			return p
		}
	}
	return ""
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
	overflow := false
	for _, v := range vals {
		if len(v) > maxGuardVarVal {
			overflow = true
			continue
		}
		if !slices.Contains(next, v) {
			if len(next) >= maxGuardVarValues {
				overflow = true
				break
			}
			next = append(next, v)
		}
	}
	if overflow && !slices.Contains(next, guardUnknownVal) {
		next = append(next, guardUnknownVal)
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

// markAllVarsUnknown marks every tracked variable in g.vars as potentially
// overwritten when a dynamic builtin writes an unresolvable/indirect target.
func (g *guard) markAllVarsUnknown() {
	for k := range g.vars {
		g.markUnknown(k)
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
		var resolved []string
		for _, exp := range exps {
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
	}
}

var (
	fetchers      = map[string]bool{"curl": true, "wget": true, "fetch": true, "aria2c": true, "http": true, "https": true, "xh": true, "lwp-request": true, "lwp-download": true}
	codeRunners   = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "ash": true, "eval": true, "source": true, ".": true, "node": true, "perl": true, "ruby": true, "php": true}
	shellNames    = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "ash": true}
	rePython      = lazyre.New(`^python[0-9.]*$`)
	rePip         = lazyre.New(`^pip[0-9.]*$`)
	reAssign      = lazyre.New(`^[A-Za-z_][A-Za-z0-9_]*=`)
	reShellAssign = lazyre.New(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)
	reVersioned   = lazyre.New(`^(@[A-Za-z0-9._-]+/)?[A-Za-z0-9._-]+@[A-Za-z0-9._^~<>=*+-]+$`)
	reDaemonJSON  = lazyre.New(`(^|/)daemon\.json$`)
	guardMarkers  = map[string]bool{"WP_TASK": true, "WAYPOINT_FOLLOWUP": true, "WAYPOINT_UNATTENDED": true, "WP_GUARD": true, runnerJobEnv: true, slotWaitsEnv: true, headlessJobEnv: true, startPromptSumEnv: true, escalatedModelEnv: true}
)

func isFetcher(name string) bool { return fetchers[name] }

// hasFetcher: a command of cmds, or of the substitutions in them, downloads.
func (g *guard) hasFetcher(cmds []*guardCmd) bool {
	for _, c := range cmds {
		rest, _, _, _, _, _ := g.unwrap(c.Words, c.Open)
		if len(rest) > 0 && isFetcher(path.Base(rest[0])) {
			return true
		}
		for _, sub := range c.Subs {
			if g.hasFetcher(sub) {
				return true
			}
		}
	}
	return false
}

// runsSub: the code a command runs is a substitution: sh -c "$(…)", bash <(…),
// eval "$(…)", source <(…).
func runsSub(name string, args []string) bool {
	if name == "eval" {
		return strings.Contains(strings.Join(args, " "), subPlaceholder)
	}
	pos := scanArgs(args, "").pos
	return len(pos) > 0 && strings.Contains(pos[0], subPlaceholder)
}

// readsStdinAsCode: the interpreter would run what is piped into it (no
// script, no -c): `curl … | sh`, not `curl … | python3 -m json.tool`.
func readsStdinAsCode(name string, args []string) bool {
	inline := ""
	switch {
	case shellNames[name]:
		inline = "c"
	case rePython.MatchString(name):
		inline = "cm"
	case name == "node" || name == "deno":
		inline = "ep"
	case name == "perl":
		inline = "eEnp"
	case name == "ruby":
		inline = "e"
	case name == "php":
		inline = "r"
	default:
		return false
	}
	sc := scanArgs(args, "")
	for _, l := range inline {
		if sc.flags["-"+string(l)] {
			return false
		}
	}
	if sc.flags["--eval"] || sc.flags["--print"] {
		return false
	}
	for _, p := range sc.pos {
		if p != "-" {
			return false
		}
	}
	return true
}

func isAssignment(w string) bool { return reAssign.MatchString(w) }

// assignHit checks NAME=value given to a command or exported.
func (g *guard) assignHit(w string) *guardHit {
	name, val, _ := strings.Cut(w, "=")
	switch {
	case name == "DOCKER_HOST" && val != "" && !strings.HasPrefix(val, "unix://"):
		return hit(ruleRemote, "pointing Docker at another machine", w)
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
// wp bench --setup), and whether an external child-process wrapper was stripped.
func (g *guard) unwrap(words []string, open []bool) ([]string, []bool, []string, []string, bool, *guardHit) {
	if len(open) != len(words) {
		open = nil
	}
	var assigns []string
	var scripts []string
	inChild := false
	for range 16 {
		for len(words) > 0 && isAssignment(words[0]) {
			if h := g.keep(g.assignHit(words[0])); h != nil {
				return nil, nil, nil, nil, false, h
			}
			assigns = append(assigns, words[0])
			words = words[1:]
			open = sliceOpen(open, 1)
		}
		if len(words) == 0 {
			return nil, nil, assigns, scripts, inChild, nil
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
				return nil, nil, assigns, scripts, inChild, nil
			}
			words, open = dropFlagsOpen(args, argsOpen)
		case "nice":
			inChild = true
			words, open = dropFlagsOpen(args, argsOpen, "-n")
		case "ionice":
			inChild = true
			words, open = dropFlagsOpen(args, argsOpen, "-c", "-n", "-p")
		case "stdbuf":
			inChild = true
			words, open = dropFlagsOpen(args, argsOpen, "-i", "-o", "-e")
		case "timeout":
			inChild = true
			words, open = dropFlagsOpen(args, argsOpen, "-s", "-k", "--signal", "--kill-after")
			if len(words) > 0 {
				words = words[1:]
				open = sliceOpen(open, 1)
			}
		case "xargs":
			inChild = true
			words, open = dropFlagsOpen(args, argsOpen, "-n", "-I", "-L", "-P", "-s", "-d", "-E", "-a", "--max-args", "--max-procs", "--delimiter", "--arg-file")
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
			rest, restOpen, envAssigns, h := g.unwrapEnv(args, argsOpen)
			if h != nil {
				return nil, nil, nil, nil, false, h
			}
			assigns = append(assigns, envAssigns...)
			words, open = rest, restOpen
		case "wp":
			rest, restOpen, extra, ok := unwrapWP(args, argsOpen)
			if !ok {
				return words, open, assigns, scripts, inChild, nil
			}
			inChild = true
			scripts = append(scripts, extra...)
			words, open = rest, restOpen
		default:
			return words, open, assigns, scripts, inChild, nil
		}
	}
	if len(words) == 0 {
		return nil, nil, assigns, scripts, inChild, nil
	}
	return nil, nil, nil, nil, false, hit(ruleGuard, "too many command wrappers for the guard to read", words[0])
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

// dropFlags removes leading flags (and the values of those named in valued).
func dropFlags(args []string, valued ...string) []string {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") && args[i] != "-" {
		w := args[i]
		i++
		if w == "--" {
			break
		}
		for _, v := range valued {
			if w == v && i < len(args) {
				i++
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
// or `flock [opts] <file> -c <cmd>`.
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
// a marker are refused, and -S / --split-string payloads are split and
// inspected while preserving shell-expansion marks (WP-2177).
func (g *guard) unwrapEnv(args []string, open []bool) ([]string, []bool, []string, *guardHit) {
	if len(open) != len(args) {
		open = nil
	}
	var assigns []string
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
				return nil, nil, nil, hit(ruleGuard, "clearing what marks the session as unattended", "env", w)
			case strings.HasPrefix(w, "--"):
				optName, optVal, hasVal := strings.Cut(strings.TrimPrefix(w, "--"), "=")
				canon, ok := resolveEnvLongOpt(optName)
				if !ok {
					return nil, nil, nil, hit(ruleGuard, "running env with an option the guard can't read", "env", w)
				}
				switch canon {
				case "ignore-environment":
					return nil, nil, nil, hit(ruleGuard, "clearing what marks the session as unattended", "env", w)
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
					if guardMarkers[name] {
						return nil, nil, nil, hit(ruleGuard, "unsetting what marks the session as unattended", "env -u", name)
					}
					continue
				case "chdir":
					// env -C moves the command's directory; mark lost so relative
					// apply_patch paths fail closed instead of resolving under the old dir.
					g.lost = true
					if hasVal {
						i++
					} else {
						i += 2
					}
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
							return nil, nil, assigns, nil
						}
						payload = args[i+1]
						payloadOpen = openAt(open, i+1)
						next = i + 2
					}
					if h := splice(payload, payloadOpen, next); h != nil {
						return nil, nil, nil, h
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
						return nil, nil, nil, hit(ruleGuard, "clearing what marks the session as unattended", "env", w)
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
						if guardMarkers[name] {
							return nil, nil, nil, hit(ruleGuard, "unsetting what marks the session as unattended", "env -u", name)
						}
						j = len(w)
					case 'C':
						g.lost = true
						if j+1 == len(w) && next < len(args) {
							next++
						}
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
								return nil, nil, assigns, nil
							}
							payload = args[next]
							payloadOpen = openAt(open, next)
							next++
						}
						if h := splice(payload, payloadOpen, next); h != nil {
							return nil, nil, nil, h
						}
						i = 0
						respliced = true
						j = len(w)
					default:
						return nil, nil, nil, hit(ruleGuard, "running env with an option the guard can't read", "env", w)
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
			return nil, nil, nil, hit(ruleGuard, "clearing what marks the session as unattended", "env", w)
		}
		// GNU env treats any operand containing '=' as an environment assignment
		// (even non-POSIX names like a.b=1 or 1=1) and stops option parsing at
		// the first non-option operand.
		if strings.Contains(w, "=") {
			if h := g.keep(g.assignHit(w)); h != nil {
				return nil, nil, nil, h
			}
			assigns = append(assigns, w)
			seenAssign = true
			endOpts = true
			i++
			continue
		}
		return args[i:], sliceOpen(open, i), assigns, nil
	}
	return nil, nil, assigns, nil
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

// simple checks one simple command whose name and arguments are given.
func (g *guard) simple(c *guardCmd, name string, args []string, depth int) *guardHit {
	if h := g.writes(c, name, args); h != nil {
		return h
	}
	if name == "" {
		return nil
	}
	if harness.IsApplyPatch(name) {
		if h := g.patchHit(c, name, args); h != nil {
			return h
		}
	}
	if shellNames[name] && c.Heredoc != "" {
		if h := g.child(parseShell(c.Heredoc), depth+1); h != nil {
			return h
		}
	}
	if (codeRunners[name] || rePython.MatchString(name)) && runsSub(name, args) {
		for _, sub := range c.Subs {
			if g.hasFetcher(sub) {
				if h := g.keep(hit(ruleWebCode, "running code downloaded from the web", name, "$(curl …)")); h != nil {
					return h
				}
			}
		}
	}
	if name == "wp" {
		if h := g.keep(wpHit(args)); h != nil {
			return h
		}
		return g.wpCheckHit(c, args, depth)
	}
	for _, rule := range []func(string, []string) *guardHit{rootHit, g.installHit, remoteHit, hostHit, g.looseHit, g.downloadHit} {
		if h := g.keep(rule(name, args)); h != nil {
			return h
		}
	}
	switch {
	case shellNames[name]:
		return g.shellBody(args, depth)
	case name == "eval":
		g.poisonSafeVars()
		return g.script(parseShell(strings.Join(args, " ")), depth+1)
	case name == "find":
		return g.findExec(args, depth)
	case name == "tar":
		return g.tarExecHit(args, depth)
	case name == "cd" || name == "pushd":
		g.chdir(args)
	case name == "for":
		g.recordFor(args)
	case name == "git":
		return g.keep(g.gitHit(args))
	}
	return nil
}

func (g *guard) recordFor(args []string) {
	if len(args) < 3 || args[1] != "in" || args[0] == "" || !isShellVarStart(args[0][0]) {
		return
	}
	var vals []string
	unknown := false
	for _, raw := range args[2:] {
		exps, fit := expandShellVars(raw, g.site.home, g.vars, false, &g.expandSteps)
		unknown = unknown || !fit
		for _, e := range exps {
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
}

// recordRead marks the variables read fills from input as unknown.
// Indirect/dynamic target names (e.g. `read "$N"`) fail closed across all
// tracked variables in g.vars as well.
func (g *guard) recordRead(args []string) {
	named := false
	mark := func(name string) {
		if name == "" {
			return
		}
		if isShellIdent(name) {
			named = true
			g.markUnknown(name)
			return
		}
		if strings.Contains(name, "$") || strings.Contains(name, subPlaceholder) {
			named = true
			g.markAllVarsUnknown()
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if len(a) < 2 || a[0] != '-' {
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
	}
}

func isShellIdent(s string) bool {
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

func hasBracedAssign(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '$' && i+1 < len(s) && s[i+1] == '{' {
			depth := 1
			for j := i + 2; j < len(s) && depth > 0; j++ {
				switch s[j] {
				case '{':
					depth++
				case '}':
					depth--
				case '=':
					return true
				}
			}
		}
		if s[i] == '$' && i+2 < len(s) && s[i+1] == '(' && s[i+2] == '(' {
			return true
		}
	}
	return false
}

func cmdHasBracedAssign(c *guardCmd) bool {
	for _, list := range [][]string{c.Words, c.Redirs, c.Ins, c.NotOut} {
		for _, w := range list {
			if hasBracedAssign(w) {
				return true
			}
		}
	}
	return false
}

// expandSafeVars performs linear single-pass expansion of plain $NAME and
// ${NAME} references against g.safeVars. When allowUnknown is false, any
// unknown variable, parameter-expansion operator, substitution placeholder,
// empty result, or overflow fails closed. When allowUnknown is true (for
// quoted arguments where bash cannot word-split), unknown variables stay
// literal so downstream host/resolve/config parsers fail closed if the host
// or option itself is unreadable while still allowing e.g. "http://localhost:$PORT/health".
func expandSafeVars(raw string, vars map[string]string, allowUnknown bool) (string, bool) {
	if raw == "" || len(raw) > maxGuardVarVal {
		return "", false
	}
	var b strings.Builder
	for i := 0; i < len(raw); {
		if strings.HasPrefix(raw[i:], subPlaceholder) {
			if !allowUnknown {
				return "", false
			}
			b.WriteString(subPlaceholder)
			i += len(subPlaceholder)
			continue
		}
		if raw[i] != '$' {
			b.WriteByte(raw[i])
			i++
			continue
		}
		if i+1 >= len(raw) {
			if !allowUnknown {
				return "", false
			}
			b.WriteByte('$')
			i++
			continue
		}
		var name string
		next := i
		if raw[i+1] == '{' {
			if end := strings.IndexByte(raw[i+2:], '}'); end > 0 && isShellIdent(raw[i+2:i+2+end]) {
				name = raw[i+2 : i+2+end]
				next = i + 3 + end
			}
		} else if isShellVarStart(raw[i+1]) {
			j := i + 2
			for j < len(raw) && isShellVarChar(raw[j]) {
				j++
			}
			name = raw[i+1 : j]
			next = j
		}
		if name == "" {
			if !allowUnknown {
				return "", false
			}
			b.WriteByte('$')
			i++
			continue
		}
		val, ok := vars[name]
		if !ok {
			if !allowUnknown {
				return "", false
			}
			b.WriteString(raw[i:next])
			i = next
			continue
		}
		if b.Len()+len(val) > maxGuardVarVal {
			return "", false
		}
		b.WriteString(val)
		i = next
	}
	out := b.String()
	if out == "" || len(out) > maxGuardVarVal {
		return "", false
	}
	return out, true
}

// recordSafeAssigns updates the strictly-sound safeVars map from plain shell
// assignments. Conditional assignments, append-with-empty (array literal),
// values with whitespace or unresolved expansions delete any prior binding so
// stale values never authorize later fetches or git configs.
func (g *guard) recordSafeAssigns(assigns []string, conditional, andIn bool) {
	for _, w := range assigns {
		name, val, ok := strings.Cut(w, "=")
		if !ok || name == "" {
			continue
		}
		appendOp := strings.HasSuffix(name, "+")
		if appendOp {
			name = strings.TrimSuffix(name, "+")
		}
		if !isShellIdent(name) {
			g.wipeSafeVars()
			continue
		}
		if name == "IFS" {
			g.ifsTouched = true
		}
		if name == "WAYPOINT_SERVER" || name == "WP_SERVER" {
			g.serverVarMayBeTainted = true
		}
		if g.safeVarsPoisoned {
			continue
		}
		if conditional || val == "" {
			delete(g.safeVars, name)
			delete(g.safeVarsCond, name)
			continue
		}
		resolved, ok := expandSafeVars(val, g.safeVars, false)
		if ok && appendOp {
			if prev, exists := g.safeVars[name]; exists && len(prev)+len(resolved) <= maxGuardVarVal {
				resolved = prev + resolved
			} else {
				ok = false
			}
		}
		if !ok || resolved == "" || strings.ContainsAny(resolved, " \t\n\r$") || strings.Contains(resolved, subPlaceholder) {
			delete(g.safeVars, name)
			delete(g.safeVarsCond, name)
			continue
		}
		if g.safeVars == nil {
			g.safeVars = map[string]string{}
		}
		if _, exists := g.safeVars[name]; !exists && len(g.safeVars) >= maxGuardVars {
			continue
		}
		g.safeVars[name] = resolved
		if andIn {
			if g.safeVarsCond == nil {
				g.safeVarsCond = map[string]bool{}
			}
			g.safeVarsCond[name] = true
		} else {
			delete(g.safeVarsCond, name)
		}
	}
}

// posixSpecialBuiltins persist command-prefix assignments in POSIX sh.
var posixSpecialBuiltins = map[string]bool{
	":": true, ".": true, "source": true, "break": true, "continue": true,
	"eval": true, "exec": true, "export": true, "readonly": true,
	"return": true, "set": true, "shift": true, "times": true,
	"trap": true, "unset": true,
}

// safeVarsPoisonBuiltins can run arbitrary shell code, change variable
// attributes (readonly/nameref/local), or alter command dispatch in the
// current shell, so seeing one permanently poisons safeVars for the shell.
var safeVarsPoisonBuiltins = map[string]bool{
	"eval": true, "source": true, ".": true,
	"declare": true, "typeset": true, "local": true, "readonly": true,
	"alias": true, "unalias": true, "shopt": true, "enable": true,
	"builtin": true, "command": true, "exec": true, "trap": true,
	"function": true, "fc": true,
}

// safeVarsWipeBuiltins can mutate shell variables dynamically in the current
// shell (indirect targets, arrays, positional params, loops).
var safeVarsWipeBuiltins = map[string]bool{
	"read": true, "unset": true, "mapfile": true, "readarray": true,
	"getopts": true, "let": true, "set": true, "shift": true,
	"wait": true, "coproc": true, "for": true, "select": true, "[[": true,
}

func (g *guard) updateSafeVarsAfterCmd(c *guardCmd, rest []string, name string, args []string) {
	if len(rest) == 0 {
		return
	}
	if strings.Contains(rest[0], "$") || strings.Contains(rest[0], subPlaceholder) {
		g.poisonSafeVars()
		return
	}
	if strings.Contains(rest[0], "=") {
		g.wipeSafeVars()
		return
	}
	switch {
	case safeVarsPoisonBuiltins[name]:
		g.poisonSafeVars()
		if name == "source" || name == "." ||
			(name == "eval" && slices.ContainsFunc(args, func(a string) bool {
				return strings.Contains(a, "$") || strings.Contains(a, subPlaceholder)
			})) {
			g.markAllVarsUnknown()
		}
	case safeVarsWipeBuiltins[name]:
		if name == "unset" && slices.Contains(args, "IFS") {
			g.ifsTouched = true
		}
		g.wipeSafeVars()
		switch name {
		case "mapfile", "readarray", "getopts":
			g.markAllVarsUnknown()
		case "unset":
			for _, a := range args {
				if strings.HasPrefix(a, "-") {
					continue
				}
				if strings.Contains(a, "$") || strings.Contains(a, subPlaceholder) {
					g.markAllVarsUnknown()
					break
				}
			}
		}
	case name == "printf":
		// Bash printf accepts -v varname only before the format string.
		if len(args) > 0 && (strings.HasPrefix(args[0], "-") || strings.Contains(args[0], "$") || strings.Contains(args[0], subPlaceholder)) {
			g.wipeSafeVars()
			if args[0] == "-v" && len(args) > 1 && isShellIdent(args[1]) {
				g.markUnknown(args[1])
			} else if strings.HasPrefix(args[0], "-v") && len(args[0]) > 2 && isShellIdent(args[0][2:]) {
				g.markUnknown(args[0][2:])
			} else if args[0] != "--" {
				g.markAllVarsUnknown()
			}
		}
	case name == "export":
		var assigns []string
		for _, a := range args {
			switch {
			case reShellAssign.MatchString(a):
				assigns = append(assigns, a)
			case isShellIdent(a):
			default:
				g.poisonSafeVars()
				return
			}
		}
		if len(assigns) > 0 {
			g.recordSafeAssigns(assigns, c.Conditional, c.AndIn)
		}
	}
}

// pipedScriptHit reports a ruleWebCode hit when a command receiving piped
// fetcher output executes a script whose non-piped command reads stdin as code
// (for example `curl ... | sh -c 'sh -s'` or `curl ... | wp ship --check sh`).
func (g *guard) pipedScriptHit(cmds []*guardCmd, what string) *guardHit {
	if !g.pipeFetch {
		return nil
	}
	for _, ic := range cmds {
		if ic.PipeIn {
			continue
		}
		rest, _, _, _, _, _ := g.unwrap(ic.Words, ic.Open)
		if len(rest) > 0 && readsStdinAsCode(path.Base(rest[0]), rest[1:]) {
			if h := g.keep(hit(ruleWebCode, "running code downloaded from the web", "… |", what)); h != nil {
				return h
			}
		}
	}
	return nil
}

// shellBody checks the script given to `bash -c`.
func (g *guard) shellBody(args []string, depth int) *guardHit {
	for i, a := range args {
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "c") && i+1 < len(args) {
			cmds := parseShell(args[i+1])
			if h := g.pipedScriptHit(cmds, "sh -c"); h != nil {
				return h
			}
			return g.childScope(cmds, depth+1, false)
		}
	}
	return nil
}

// findExec checks the commands find -exec runs.
func (g *guard) findExec(args []string, depth int) *guardHit {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-exec", "-execdir", "-ok", "-okdir":
			j := i + 1
			for j < len(args) && args[j] != ";" && args[j] != "+" {
				j++
			}
			c := &guardCmd{Words: args[i+1 : j]}
			if len(g.open) == len(args) {
				c.Open = g.open[i+1 : j]
			}
			if h := g.childScope([]*guardCmd{c}, depth+1, false); h != nil {
				return h
			}
			i = j
		}
	}
	return nil
}

// tarExecHit checks GNU tar options that execute external commands or shell
// scripts (--checkpoint-action=exec=, -I/--use-compress-program, --to-command,
// -F/--info-script/--new-volume-script, --rsh-command, --rmt-command).
func (g *guard) tarExecHit(args []string, depth int) *guardHit {
	checkCmd := func(opt, cmd string, disallowStdinCode bool) *guardHit {
		if cmd == "" || strings.Contains(cmd, "$") || strings.Contains(cmd, subPlaceholder) {
			return hit(ruleGuard, "running a command via tar option the guard can't read", "tar", opt)
		}
		cmds := parseShell(cmd)
		if len(cmds) == 0 {
			return hit(ruleGuard, "running a command via tar option the guard can't read", "tar", opt)
		}
		if disallowStdinCode {
			for _, ic := range cmds {
				rest, _, _, _, _, _ := g.unwrap(ic.Words, ic.Open)
				if len(rest) > 0 && readsStdinAsCode(path.Base(rest[0]), rest[1:]) {
					return hit(ruleGuard, "running an interpreter via tar option", "tar", opt)
				}
			}
		}
		return g.childScope(cmds, depth+1, false)
	}
	start := 0
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cluster := args[0]
		argIdx := 1
		for i := 0; i < len(cluster) && argIdx < len(args); i++ {
			switch cluster[i] {
			case 'I', 'F':
				if h := checkCmd("-"+string(cluster[i]), args[argIdx], true); h != nil {
					return h
				}
				argIdx++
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
		case a == "--checkpoint-action" && i+1 < len(args):
			i++
			v := args[i]
			if strings.Contains(v, "$") || strings.Contains(v, subPlaceholder) {
				return hit(ruleGuard, "running a command via tar option the guard can't read", "tar", a)
			}
			if cmd, ok := strings.CutPrefix(v, "exec="); ok {
				if h := checkCmd("--checkpoint-action=exec", cmd, false); h != nil {
					return h
				}
			}
		case strings.HasPrefix(a, "--checkpoint-action="):
			_, v, _ := strings.Cut(a, "=")
			if strings.Contains(v, "$") || strings.Contains(v, subPlaceholder) {
				return hit(ruleGuard, "running a command via tar option the guard can't read", "tar", "--checkpoint-action")
			}
			if cmd, ok := strings.CutPrefix(v, "exec="); ok {
				if h := checkCmd("--checkpoint-action=exec", cmd, false); h != nil {
					return h
				}
			}
		case a == "-I" || a == "--use-compress-program" || a == "--to-command" ||
			a == "-F" || a == "--info-script" || a == "--new-volume-script" ||
			a == "--rsh-command" || a == "--rmt-command":
			if i+1 >= len(args) {
				return hit(ruleGuard, "running a command via tar option the guard can't read", "tar", a)
			}
			i++
			if h := checkCmd(a, args[i], true); h != nil {
				return h
			}
		case strings.HasPrefix(a, "--use-compress-program="),
			strings.HasPrefix(a, "--to-command="),
			strings.HasPrefix(a, "--info-script="),
			strings.HasPrefix(a, "--new-volume-script="),
			strings.HasPrefix(a, "--rsh-command="),
			strings.HasPrefix(a, "--rmt-command="):
			opt, v, _ := strings.Cut(a, "=")
			if h := checkCmd(opt, v, true); h != nil {
				return h
			}
		case (a == "-C" || a == "--directory" || a == "-f" || a == "--file" || a == "-b" || a == "-T" || a == "--files-from" || a == "-X" || a == "--add-file") && i+1 < len(args):
			i++
		default:
			if !strings.HasPrefix(a, "--") {
				for j := 1; j < len(a); j++ {
					switch a[j] {
					case 'I', 'F':
						opt := "-" + string(a[j])
						var v string
						if j+1 < len(a) {
							v = a[j+1:]
						} else if i+1 < len(args) {
							i++
							v = args[i]
						}
						if h := checkCmd(opt, v, true); h != nil {
							return h
						}
						j = len(a)
					case 'C', 'f', 'b', 'T', 'X':
						if j+1 == len(a) && i+1 < len(args) {
							i++
						}
						j = len(a)
					}
				}
			}
		}
	}
	return nil
}

func (g *guard) chdir(args []string) {
	sc := scanArgs(args, "")
	target := g.site.home
	if len(sc.pos) > 0 {
		target = sc.pos[0]
	}
	if target == "-" {
		g.lost = true
		return
	}
	if p := g.resolve(g.dir, target); p != "" {
		g.dir = p
	} else {
		g.lost = true
	}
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
func (g *guard) wpShellHit(c *guardCmd, what, script string, depth int) *guardHit {
	if strings.Contains(script, subPlaceholder) {
		for _, sub := range c.Subs {
			if g.hasFetcher(sub) {
				if h := g.keep(hit(ruleWebCode, "running code downloaded from the web", what, "$(curl …)")); h != nil {
					return h
				}
			}
		}
	}
	cmds := parseShell(script)
	if h := g.pipedScriptHit(cmds, what); h != nil {
		return h
	}
	return g.child(cmds, depth+1)
}

// wpCheckHit checks commands run by `wp ship --check CMD` (and its aliases).
func (g *guard) wpCheckHit(c *guardCmd, args []string, depth int) *guardHit {
	wpWords, _ := commandWords(args)
	if len(wpWords) == 0 || findCommand(wpWords[0]) != shipCmd {
		return nil
	}
	for _, cmd := range wpFlagValues(wpWords[1:], shipValuedFlags, "check") {
		if h := g.wpShellHit(c, "wp ship --check", cmd, depth); h != nil {
			return h
		}
	}
	return nil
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
		if lockfileInstall(name, args) && !g.lost && !g.detached && g.dir != "" {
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
	dir := g.dir
	if prefix != "" {
		if dir = g.site.resolve(g.dir, prefix); dir == "" {
			return nil
		}
	}
	if g.hasInstalledDir(dir) || npmLocal(dir, cmd) {
		return nil
	}
	for _, w := range workspaces {
		wd := g.site.resolve(dir, w)
		if fi, err := os.Stat(wd); wd == "" || err != nil || !fi.IsDir() || g.hasInstalledDir(wd) || npmLocal(wd, cmd) {
			return nil
		}
	}
	h.way = "There is no node_modules/.bin/" + cmd + " here, so " + name + " would download a package named `" + cmd +
		"` from the registry. Install the repository's own packages first (`npm ci` runs unattended), then run it again"
	return h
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
		"helm", "k9s", "ansible", "ansible-playbook", "talosctl", "virsh", "ipmitool":
		return h(firstWords(args, 3))
	case "rsync":
		sc := scanArgs(args, "e", "--rsh", "--exclude", "--include", "--filter", "--port")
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
			if m := reSocatHost.FindStringSubmatch(a); m != nil && !localHost(m[2]) {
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

var reSocatHost = lazyre.New(`(?i)^(tcp|udp|sctp|openssl|ssl)[46]?(-connect)?:([^:,]+)`)

func localHost(h string) bool {
	h = strings.ToLower(strings.Trim(h, "[]"))
	return h == "localhost" || h == "::1" || h == "0.0.0.0" || isLoopbackIP(h)
}

// kubectlLocalOnly reports whether kubectl is running a strictly client-only
// read operation (`kubectl version --client`). `kubectl kustomize` can fetch
// remote bases/resources/Helm charts declared in YAML and remains guarded by
// ruleRemote on the host (deferred to network-isolated execution in WP-2745).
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
	var out []string
	for _, v := range sc.val["-o"] {
		out = append(out, strings.TrimPrefix(v, "="))
	}
	return append(out, sc.val["--output"]...)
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
var hostReadOnly = map[string]bool{"status": true, "is-active": true, "is-enabled": true, "is-failed": true, "is-system-running": true, "show": true, "cat": true,
	"list-units": true, "list-timers": true, "list-unit-files": true, "list-sockets": true, "list-dependencies": true,
	"list": true, "print": true, "blame": true, "version": true, "--version": true, "--status-all": true}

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
	switch name {
	case "curl", "fetch":
		sc := scanArgs(args, curlValShort, curlValLong...)
		if h := g.curlRoutingHit(name, sc, argOpen); h != nil {
			return h
		}
		urls = append(sc.pos, sc.val["--url"]...)
		configFiles = filterNonNullPaths(sc.values("-K", "--config"))
	case "wget":
		sc := scanArgs(args, wgetValShort, wgetValLong...)
		if h := g.wgetExecuteHit(name, sc.values("-e", "--execute"), argOpen, true); h != nil {
			return h
		}
		urls = append(append([]string(nil), sc.pos...), sc.values("-B", "--base")...)
		configFiles = filterNonNullPaths(sc.val["--config"])
		inputFiles = sc.values("-i", "--input-file")
		deferCheckWgetExec = sc.values("-e", "--execute")
	case "aria2c":
		sc := scanArgs(args, aria2cValShort, aria2cValLong...)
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
	// An unquoted argument that expands to whitespace, empty string, an
	// unresolved variable/substitution, or under a custom IFS can word-split
	// in bash into extra URLs or injected flags such as -x/--config.
	if len(g.open) == len(args) {
		for i, a := range args {
			if !g.open[i] || (!strings.Contains(a, "$") && !strings.Contains(a, subPlaceholder)) {
				continue
			}
			if g.ifsTouched {
				return hit(ruleDownload, "fetching with an unquoted expansion under custom IFS ("+cut(a, 60)+")", name, cut(a, 80))
			}
			if exp, ok := expandSafeVars(a, g.safeVars, false); ok {
				if exp == "" || strings.ContainsAny(exp, " \t\n\r") {
					return hit(ruleDownload, "fetching with an unquoted expansion that splits into multiple arguments ("+cut(a, 60)+")", name, cut(a, 80))
				}
				continue
			}
			if !g.serverVarMayBeTainted && !strings.Contains(a, "://") {
				auth, tail := splitURLAuthority(a)
				if isServerVarAuthority(auth) {
					if !strings.Contains(tail, "$") && !strings.Contains(tail, subPlaceholder) {
						continue
					}
					if expTail, ok := expandSafeVars(tail, g.safeVars, false); ok && !strings.ContainsAny(expTail, " \t\n\r") {
						continue
					}
				}
			}
			return hit(ruleDownload, "fetching with an unquoted expansion the guard can't read ("+cut(a, 60)+")", name, cut(a, 80))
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

// expandFetchValues expands shell variables in a fetcher argument against the
// strictly-sound g.safeVars map (never the may-be g.vars map or command-prefix
// assignments). Fails closed on custom IFS (for unquoted arguments), empty or
// whitespace-containing expansions, or any unresolved non-server variable in
// unquoted arguments. Quoted arguments preserve unknown suffix vars (such as
// "http://localhost:$PORT/health") so downstream host checks still validate
// the literal host while rejecting unreadable hosts.
func (g *guard) expandFetchValues(raw string, allowEmptyLiteral, unquoted bool) ([]string, bool) {
	if !strings.Contains(raw, "$") && !strings.Contains(raw, subPlaceholder) {
		if raw == "" && !allowEmptyLiteral {
			return nil, false
		}
		return []string{raw}, true
	}
	if unquoted && g.ifsTouched {
		return nil, false
	}
	if exp, ok := expandSafeVars(raw, g.safeVars, !unquoted); ok {
		if exp == "" || strings.ContainsAny(exp, " \t\n\r") {
			return nil, false
		}
		return []string{exp}, true
	}
	if !g.serverVarMayBeTainted && !strings.Contains(raw, "://") {
		auth, tail := splitURLAuthority(raw)
		if isServerVarAuthority(auth) {
			if !strings.Contains(tail, "$") && !strings.Contains(tail, subPlaceholder) {
				if unquoted && strings.ContainsAny(tail, " \t\n\r") {
					return nil, false
				}
				return []string{raw}, true
			}
			if expTail, ok := expandSafeVars(tail, g.safeVars, false); ok && !strings.ContainsAny(expTail, " \t\n\r") {
				return []string{auth + expTail}, true
			}
		}
	}
	return nil, false
}

func (g *guard) expandGitConfigValues(raw string) ([]string, bool) {
	if !strings.Contains(raw, "$") && !strings.Contains(raw, subPlaceholder) {
		return []string{raw}, true
	}
	if exp, ok := expandSafeVars(raw, g.safeVars, false); ok {
		return []string{exp}, true
	}
	return nil, false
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
	wgetWriteExecuteKeys = map[string]bool{
		"outputdocument": true, "directoryprefix": true, "logfile": true,
		"outputfile": true, "appendoutput": true, "savecookies": true,
	}
)

func (g *guard) wgetExecuteHit(name string, vals []string, argOpen func(string) bool, proxyOnly bool) *guardHit {
	for _, raw := range vals {
		// Quoted directive with a literal safe key (e.g. `wget -e "header=$H"`):
		// whitespace or arbitrary values inside safe directives cannot set a
		// proxy or write target and cannot word-split when quoted.
		if !argOpen(raw) {
			if k, _, found := strings.Cut(raw, "="); found && !strings.Contains(k, "$") && !strings.Contains(k, subPlaceholder) {
				if norm, _, ok := parseWgetExecute(raw); ok && wgetSafeExecuteKeys[norm] {
					continue
				}
			}
		}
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
	curlValLong  = []string{"--output", "--url", "--header", "--data", "--data-raw", "--data-binary", "--data-urlencode", "--data-ascii", "--request", "--user",
		"--user-agent", "--referer", "--cookie", "--cookie-jar", "--form", "--upload-file", "--write-out", "--max-time", "--connect-timeout", "--proxy", "--preproxy",
		"--socks4", "--socks4a", "--socks5", "--socks5-hostname", "--config",
		"--range", "--cert", "--key", "--cacert", "--capath", "--retry", "--retry-delay", "--retry-max-time", "--json", "--limit-rate", "--max-filesize",
		"--oauth2-bearer", "--time-cond", "--dump-header", "--stderr", "--interface", "--url-query", "--resolve", "--connect-to", "--proxy-user", "--netrc-file",
		"--form-string", "--trace", "--trace-ascii", "--libcurl", "--etag-save", "--etag-compare", "--hsts", "--alt-svc", "--max-redirs"}
	aria2cValShort = "dosjxkUilTM"
	aria2cValLong  = []string{"--dir", "--out", "--header", "--input-file", "--torrent-file", "--metalink-file", "--conf-path", "--user-agent", "--max-connection-per-server", "--split",
		"--all-proxy", "--http-proxy", "--https-proxy", "--ftp-proxy", "--log"}
	wgetValShort = "oOaPeUTtwQiBlADIX"
	wgetValLong  = []string{"--output-document", "--output-file", "--append-output", "--directory-prefix", "--execute", "--config", "--user-agent", "--timeout",
		"--tries", "--wait", "--limit-rate", "--input-file", "--base", "--header", "--post-data", "--post-file", "--user", "--password", "--http-user", "--http-password",
		"--referer", "--load-cookies", "--save-cookies", "--bind-address", "--ca-certificate", "--certificate", "--private-key", "--accept", "--reject",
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
	r, _ := splitURLAuthority(raw)
	if isServerVarAuthority(r) && !g.serverVarMayBeTainted {
		return g.server
	}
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
// git config keys that never execute external programs, load external config
// files, reroute proxies/URLs, or weaken repository safety checks. Any key
// outside this allow-list (and the value-checked keys in gitDangerousConfigHit)
// fails closed.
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

// gitReadOnlyAliasVerbs are single git verbs that never mutate a repo even
// when given extra CLI arguments (--output= is checked globally in gitWriteTargets).
var gitReadOnlyAliasVerbs = map[string]bool{
	"status": true, "log": true, "diff": true, "show": true,
	"rev-parse": true, "describe": true, "shortlog": true,
	"ls-files": true, "ls-tree": true, "blame": true, "grep": true,
}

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
			trimmed := strings.TrimSpace(v)
			if v == guardUnknownVal || strings.Contains(v, "$") || strings.Contains(v, subPlaceholder) || strings.HasPrefix(trimmed, "!") {
				return hit(ruleGuard, "running a shell command via git alias", "git", what)
			}
			if !gitReadOnlyAliasVerbs[trimmed] {
				return hit(ruleGuard, "defining a git alias the guard can't verify", "git", what)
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
			var vals []string
			var found bool
			if v, ok := g.safeVars[envName]; ok {
				if cur, has := g.vars[envName]; has && len(cur) == 1 && cur[0] == v {
					vals, found = []string{v}, true
				}
			}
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
	if verb == "config" {
		return g.gitConfigSubcommandHit(args[subIdx:])
	}
	return nil
}

func (g *guard) gitConfigSubcommandHit(subArgs []string) *guardHit {
	if len(subArgs) == 0 {
		return nil
	}
	explicitWrite := false
	switch subArgs[0] {
	case "list", "get", "unset", "remove-section":
		return nil
	case "edit", "rename-section":
		return hit(ruleGuard, "modifying git config via "+subArgs[0], "git", "config "+subArgs[0])
	case "set":
		explicitWrite = true
		subArgs = subArgs[1:]
	}
	readAction := false
	deleteAction := false
	unknownFlag := ""
	var pos []string
	for i := 0; i < len(subArgs); i++ {
		a := subArgs[i]
		if a == "--" {
			pos = append(pos, subArgs[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			continue
		}
		name, _, hasVal := strings.Cut(a, "=")
		switch name {
		case "-l", "--list", "--get", "--get-all", "--get-regexp", "--get-urlmatch", "--get-color", "--get-colorbool":
			readAction = true
		case "--unset", "--unset-all", "--remove-section":
			deleteAction = true
		case "-e", "--edit", "--rename-section":
			return hit(ruleGuard, "modifying git config via "+name, "git", "config "+a)
		case "--add", "--replace-all", "--append":
			explicitWrite = true
		case "-f", "--file", "--blob", "--type", "--default", "--comment", "--value":
			if !hasVal {
				if i+1 >= len(subArgs) {
					return hit(ruleGuard, "configuring git with an incomplete flag ("+a+")", "git", "config "+a)
				}
				i++
			}
		case "--local", "--global", "--system", "--worktree", "--bool", "--int", "--bool-or-int", "--path",
			"--expiry-date", "--no-type", "-z", "--null", "--name-only", "--show-origin", "--show-scope",
			"--includes", "--no-includes", "--fixed-value", "--no-fixed-value", "--all", "--no-all",
			"--no-append", "--regexp", "--show-names", "-h", "--help":
		default:
			if strings.HasPrefix(a, "-f") && len(a) > 2 {
				continue
			}
			if unknownFlag == "" {
				unknownFlag = a
			}
		}
	}
	if !explicitWrite && (readAction || deleteAction) && unknownFlag == "" {
		return nil
	}
	if !explicitWrite && len(pos) < 2 && unknownFlag == "" {
		return nil
	}
	if unknownFlag != "" {
		return hit(ruleGuard, "configuring git with an option the guard can't verify ("+unknownFlag+")", "git", "config "+unknownFlag)
	}
	if len(pos) < 2 {
		return hit(ruleGuard, "configuring git with arguments the guard can't verify", "git", "config")
	}
	rawKey, rawVal := pos[0], pos[1]
	keys, keysOK := g.expandGitConfigValues(rawKey)
	if !keysOK {
		return gitDangerousConfigHit(rawKey, nil, false, "config "+rawKey)
	}
	vals, valsOK := g.expandGitConfigValues(rawVal)
	for _, k := range keys {
		if h := gitDangerousConfigHit(k, vals, valsOK, "config "+rawKey); h != nil {
			return h
		}
	}
	return nil
}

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
	workDir := g.dir
	var dirs []string
	resolveGitArg := func(base, raw string) []string {
		var out []string
		add := func(exp string) {
			if p := g.site.resolve(base, exp); p != "" {
				out = append(out, p)
			}
		}
		exps := g.expandPaths(raw, false)
		for _, exp := range exps {
			add(exp)
		}
		if strings.Contains(raw, "$") || strings.Contains(raw, subPlaceholder) {
			skipAbs := slices.ContainsFunc(exps, startsWithUnknownPrefixSlash)
			for _, stripped := range g.expandPaths(raw, true) {
				if stripped == "" || (skipAbs && strings.HasPrefix(stripped, "/")) {
					continue
				}
				add(stripped)
			}
		}
		return out
	}
	if gd, ok := lookupPathVars("GIT_DIR", g.site.home, g.vars); ok {
		for _, v := range gd {
			dirs = append(dirs, resolveGitArg(workDir, v)...)
		}
	}
	if wt, ok := lookupPathVars("GIT_WORK_TREE", g.site.home, g.vars); ok {
		for _, v := range wt {
			dirs = append(dirs, resolveGitArg(workDir, v)...)
		}
	}
	opts, verb, subIdx := parseGitGlobals(args)
	for _, opt := range opts {
		switch opt.kind {
		case "-C", "--work-tree":
			if ps := resolveGitArg(workDir, opt.val); len(ps) > 0 {
				workDir = ps[0]
				dirs = append(dirs, ps...)
			}
		case "--git-dir":
			if ps := resolveGitArg(workDir, opt.val); len(ps) > 0 {
				dirs = append(dirs, ps...)
			}
		}
	}
	if verb == "" || !gitVerbMutates(verb, args[subIdx:]) {
		return nil
	}
	dirs = append(dirs, workDir)
	for _, d := range dirs {
		if g.site.foreign(d) {
			h := hit(ruleRepo, "changing a repository other than this session's", "git", d, verb)
			h.ask = true
			return h
		}
	}
	return nil
}

// writes checks where a command writes: redirects and the files the usual
// writers name. Targets that still hold shell variables or substitutions after
// expanding known paths are checked literally, with empty/default reductions,
// and by their concrete parent directory so $ paths never silently skip guard
// checks (WP-2182).
func (g *guard) writes(c *guardCmd, name string, args []string) *guardHit {
	targets := append([]string(nil), c.Redirs...)
	targets = append(targets, writeTargets(name, args)...)
	if name == "tar" {
		tapeTargets, h := tarTapeTargets(args, g.vars)
		if h != nil {
			return g.keep(h)
		}
		targets = append(targets, tapeTargets...)
	}
	for _, t := range targets {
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
			dynamic := strings.Contains(exp, "$") || strings.Contains(exp, subPlaceholder)
			if dynamic {
				if rule, reason := protectedPathEnvVar(exp); rule != "" {
					if h := g.keep(hit(rule, reason, "write", t)); h != nil {
						return h
					}
				}
			}
			if p := g.site.resolveLiteral(g.dir, exp); p != "" && !strings.HasPrefix(p, "/dev/") {
				if h := g.keep(g.writeHit(p)); h != nil {
					return h
				}
			}
			if dynamic {
				if dir := concreteDirPrefix(g.dir, exp); dir != "" && !strings.HasPrefix(dir, "/dev/") {
					if h := g.dynamicWriteHit(dir, t); h != nil {
						return h
					}
				}
			}
		}
		if strings.Contains(t, "$") || strings.Contains(t, subPlaceholder) {
			for _, stripped := range g.expandPaths(t, true) {
				if stripped == "" || (skipStripAbs && strings.HasPrefix(stripped, "/")) {
					continue
				}
				if p := g.site.resolveLiteral(g.dir, stripped); p != "" && !strings.HasPrefix(p, "/dev/") {
					if h := g.keep(g.writeHit(p)); h != nil {
						return h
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
		patch, literal = c.Heredoc, !c.HeredocExpands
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
		if !path.IsAbs(raw) && g.lost {
			return unread
		}
		p := g.site.resolveLiteral(g.dir, raw)
		if p == "" {
			return unread
		}
		if h := g.keep(g.fileHit(p)); h != nil {
			return h
		}
	}
	return nil
}

// writeHit checks one path a command writes.
func (g *guard) writeHit(p string) *guardHit {
	switch {
	case reDaemonJSON.MatchString(p):
		return hit(ruleHost, "touching the Docker daemon's configuration", "write", p)
	case loosensGuard(p):
		return hit(ruleGuard, "changing agent settings, hooks or skills", "write", p)
	case isWaypointState(p):
		return hit(ruleGuard, stateWhy, "write", p)
	case isHostPath(p):
		return hit(ruleHost, "writing into the host's system directories", "write", p)
	case g.site.foreign(p):
		h := hit(ruleRepo, "writing into a repository other than this session's", "write", p)
		h.ask = true
		return h
	}
	return nil
}

// writeTargets are the paths a command writes, as far as its name and
// arguments say.
func writeTargets(name string, args []string) []string {
	switch name {
	case "tee":
		return scanArgs(args, "").pos
	case "cp", "install", "ln", "rsync", "mv":
		sc := scanArgs(args, "tSt", "--target-directory", "--suffix")
		if t := append(sc.val["-t"], sc.val["--target-directory"]...); len(t) > 0 {
			return t
		}
		if name == "mv" {
			return sc.pos
		}
		if len(sc.pos) >= 2 {
			return sc.pos[len(sc.pos)-1:]
		}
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
			return sc.pos[1:]
		}
		return sc.pos
	case "dd":
		var out []string
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "of="); ok {
				out = append(out, v)
			}
		}
		return out
	case "chmod", "chown", "chgrp":
		sc := scanArgs(args, "", "--reference")
		if len(sc.pos) > 1 {
			return sc.pos[1:]
		}
	case "touch", "mkdir", "rm", "rmdir", "unlink", "shred", "truncate", "patch":
		return scanArgs(args, "sr").pos
	case "curl":
		return scanArgs(args, curlValShort, curlValLong...).values("-o", "--output", "-D", "--dump-header", "-c", "--cookie-jar", "--stderr", "--trace",
			"--trace-ascii", "--libcurl", "--etag-save", "--hsts", "--alt-svc")
	case "wget":
		sc := scanArgs(args, wgetValShort, wgetValLong...)
		out := sc.values("-O", "--output-document", "-P", "--directory-prefix", "-o", "--output-file", "-a",
			"--append-output", "--save-cookies")
		for _, raw := range sc.values("-e", "--execute") {
			if norm, v, ok := parseWgetExecute(raw); ok && wgetWriteExecuteKeys[norm] && v != "" && v != "-" {
				out = append(out, v)
			}
		}
		return out
	case "http", "https", "xh":
		return scanArgs(args, httpValShort, httpValLong...).values("-o", "--output")
	case "wp":
		return wpWriteTargets(args)
	case "git":
		return gitWriteTargets(args)
	case "kubectl":
		return kubectlWriteTargets(args)
	case "tar":
		return tarWriteTargets(args)
	case "unzip":
		return scanArgs(args, "d").val["-d"]
	}
	return nil
}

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
		switch {
		case t == "" || filepath.IsAbs(t) || strings.HasPrefix(t, "~"):
			out = append(out, t)
		case strings.HasPrefix(t, "$"):
			out = append(out, t, filepath.Join(base, t))
		default:
			out = append(out, filepath.Join(base, t))
		}
	}
	return out
}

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

// tarTapeTargets returns write targets from the TAPE environment variable when
// tar creates or mutates an archive without an explicit -f/--file/legacy f
// archive path. Fails closed if TAPE holds an unreadable value.
func tarTapeTargets(args []string, vars map[string][]string) ([]string, *guardHit) {
	tapeVals, ok := vars["TAPE"]
	if !ok || len(tapeVals) == 0 {
		return nil, nil
	}
	sc := scanArgs(args, "Cf", "--directory", "--file")
	create := sc.flags["-c"] || sc.flags["--create"] ||
		sc.flags["-r"] || sc.flags["--append"] ||
		sc.flags["-u"] || sc.flags["--update"] ||
		sc.flags["-A"] || sc.flags["--catenate"] || sc.flags["--concatenate"] ||
		sc.flags["--delete"]
	extract := sc.flags["-x"] || sc.flags["--extract"] || sc.flags["--get"]
	hasExplicitFile := len(sc.values("-f", "--file")) > 0
	if !create && !extract && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cluster := args[0]
		create = strings.ContainsAny(cluster, "cruA")
		extract = strings.Contains(cluster, "x")
		if strings.ContainsRune(cluster, 'f') {
			hasExplicitFile = true
		}
	}
	if !create || extract || hasExplicitFile {
		return nil, nil
	}
	var out []string
	for _, v := range tapeVals {
		if v == guardUnknownVal {
			return nil, hit(ruleGuard, "writing a tar archive to a TAPE target the guard can't read", "tar", "TAPE")
		}
		if v != "" && v != "-" {
			out = append(out, v)
		}
	}
	return out, nil
}

// tarWriteTargets returns paths tar writes or deletes:
//   - Archive outputs (-f/--file and legacy f, excluding "-") on create/append/update/catenate/delete.
//   - Filesystem targets (-C/--directory and legacy C, or "." when omitted) on extract or unknown modes.
//   - Source paths (resolved under preceding -C) whenever --remove-files is set.
func tarWriteTargets(args []string) []string {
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
	var out []string
	if create && !extract {
		for _, f := range append(sc.values("-f", "--file"), legacyFiles...) {
			if f != "" && f != "-" {
				out = append(out, f)
			}
		}
	}
	joinTarDir := func(cur, d string) string {
		if cur == "" || filepath.IsAbs(d) || strings.HasPrefix(d, "~") {
			return d
		}
		return filepath.Join(cur, d)
	}
	if (extract || (!create && !list)) && !toStdout {
		var extractDirs []string
		curDir := ""
		for _, d := range legacyDirs {
			curDir = joinTarDir(curDir, d)
			extractDirs = append(extractDirs, curDir)
		}
		for i := legacyArgStart; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				break
			}
			if !strings.HasPrefix(a, "-") || a == "-" {
				continue
			}
			switch {
			case (a == "-C" || a == "--directory") && i+1 < len(args):
				i++
				curDir = joinTarDir(curDir, args[i])
				extractDirs = append(extractDirs, curDir)
			case strings.HasPrefix(a, "--directory="):
				_, d, _ := strings.Cut(a, "=")
				curDir = joinTarDir(curDir, d)
				extractDirs = append(extractDirs, curDir)
			case strings.HasPrefix(a, "-C") && len(a) > 2:
				curDir = joinTarDir(curDir, a[2:])
				extractDirs = append(extractDirs, curDir)
			case (a == "-f" || a == "--file" || a == "-b" || a == "-T" || a == "--files-from" || a == "-X") && i+1 < len(args):
				i++
			default:
				if !strings.HasPrefix(a, "--") {
					for j := 1; j < len(a); j++ {
						switch a[j] {
						case 'C':
							if j+1 < len(a) {
								curDir = joinTarDir(curDir, a[j+1:])
							} else if i+1 < len(args) {
								i++
								curDir = joinTarDir(curDir, args[i])
							}
							extractDirs = append(extractDirs, curDir)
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
		}
		if len(extractDirs) == 0 {
			out = append(out, ".")
		} else {
			out = append(out, extractDirs...)
		}
	}
	if removeFiles {
		curDir := ""
		for _, d := range legacyDirs {
			curDir = joinTarDir(curDir, d)
		}
		addTarget := func(p string) {
			if p == "" {
				return
			}
			switch {
			case curDir == "" || filepath.IsAbs(p) || strings.HasPrefix(p, "~"):
				out = append(out, p)
			case strings.HasPrefix(p, "$"):
				out = append(out, p, filepath.Join(curDir, p))
			default:
				out = append(out, filepath.Join(curDir, p))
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
					curDir = joinTarDir(curDir, args[i])
				case strings.HasPrefix(a, "--directory="):
					_, d, _ := strings.Cut(a, "=")
					curDir = joinTarDir(curDir, d)
				case strings.HasPrefix(a, "-C") && len(a) > 2:
					curDir = joinTarDir(curDir, a[2:])
				case a == "--add-file" && i+1 < len(args):
					i++
					addTarget(args[i])
				case strings.HasPrefix(a, "--add-file="):
					_, p, _ := strings.Cut(a, "=")
					addTarget(p)
				case (a == "-f" || a == "--file" || a == "-b" || a == "-T" || a == "--files-from" || a == "-X") && i+1 < len(args):
					i++
				default:
					if !strings.HasPrefix(a, "--") {
						for j := 1; j < len(a); j++ {
							switch a[j] {
							case 'C':
								if j+1 < len(a) {
									curDir = joinTarDir(curDir, a[j+1:])
								} else if i+1 < len(args) {
									i++
									curDir = joinTarDir(curDir, args[i])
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
