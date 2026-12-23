package main

import (
	"io"
	"maps"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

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
	site           guardSite
	dir            string
	server         string
	origin         func() string
	orig           *string
	lost           bool
	installedDirs  map[string]bool
	inherit        bool
	contained      bool
	pipeFetch      bool
	envHosts       func() []string
	open           []bool
	vars           map[string][]string
	argVars        map[string][]string
	hasArgVars     bool
	expandSteps    int
	wroteKustomize bool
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
	return g.script(parseShell(command), 0)
}

const guardMaxDepth = 5

// script checks a list of simple commands.
func (g *guard) script(cmds []*guardCmd, depth int) *guardHit {
	if depth > guardMaxDepth {
		return hit(ruleGuard, "shell nesting too deep for the guard to read", "…")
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
		dir           string
		lost          bool
		installedDirs map[string]bool
		vars          map[string][]string
		fetched       bool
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
	leaveGroups := func(target *guardGroup) {
		for len(stack) > 0 && !inGroup(target, stack[len(stack)-1].group) {
			f := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if f.group.Subshell {
				// A lockfile install inside ( ... ) changes the filesystem in that
				// directory, so its installedDirs carry out while dir, lost and vars stay scoped.
				g.dir, g.lost, g.vars = f.dir, f.lost, f.vars
				g.installedDirs = mergeDirSet(f.installedDirs, g.installedDirs)
			}
			// Any fetch inside a compound command writes to the group's stdout,
			// so a trailing command like `{ curl URL; true; } | sh` or
			// `(curl URL; true) | sh` still pipes fetched content.
			if f.fetched {
				fetch = true
				if len(stack) > 0 {
					stack[len(stack)-1].fetched = true
				}
			}
		}
	}
	enterGroups := func(target *guardGroup, pipedFetch bool) {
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
			frame := groupFrame{
				group:   push[j],
				fetched: pipedFetch,
			}
			if push[j].Subshell {
				frame.dir, frame.lost = g.dir, g.lost
				frame.installedDirs = cloneDirSet(g.installedDirs)
				frame.vars = cloneVars(g.vars)
			}
			stack = append(stack, frame)
		}
	}
	defer leaveGroups(nil)

	var pipeInstalledDirs map[string]bool
	for i, c := range cmds {
		// Leave finished groups before applying the `;`/`||`/`&&`/`|` boundary,
		// and enter new groups after it so `;`/`||` resets installedDirs before
		// the new group's frame snapshots it (preventing stale resurrection).
		leaveGroups(c.Group)
		first := i == 0
		if !c.PipeIn {
			fetch = false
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
		enterGroups(c.Group, fetch && c.PipeIn)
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
				g.vars = savedVars
				g.argVars, g.hasArgVars = prevArgVars, prevHasArgVars
				return h
			}
		}
		prev := g.open
		if len(args) > 0 && len(restOpen) == len(rest) {
			g.open = restOpen[1:]
		} else {
			g.open = nil
		}
		prevPipeFetch := g.pipeFetch
		g.pipeFetch = fetch && c.PipeIn
		for _, sh := range extraScripts {
			if h = g.wpShellHit(c, "wp", sh, depth); h != nil {
				break
			}
		}
		if h == nil {
			h = g.simple(c, name, args, depth)
		}
		g.pipeFetch = prevPipeFetch
		g.open = prev
		if inChild {
			g.dir, g.lost = dirBefore, lostBefore
		}
		if scopedAssigns {
			if !evalScoped || inChild || inSubshell {
				g.vars = savedVars
			}
			g.argVars, g.hasArgVars = prevArgVars, prevHasArgVars
		}
		// After the restore: builtins like `IFS= read -r D` and `printf -v B`
		// mutate outer shell variables without a tracked `NAME=val` assignment.
		if !inChild {
			g.recordVarMutations(name, args)
		}
		if h != nil {
			return h
		}
		if g.expandSteps > maxGuardTotalSteps {
			return hit(ruleGuard, "too much shell expansion for the guard to read", name)
		}
		switch {
		case isFetcher(name):
			fetch = true
			if len(stack) > 0 {
				stack[len(stack)-1].fetched = true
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
	dir, lost := g.dir, g.lost
	installedDirs := cloneDirSet(g.installedDirs)
	inherit, pipeFetch := g.inherit, g.pipeFetch
	savedVars := cloneVars(g.vars)
	argVars, hasArgVars := g.argVars, g.hasArgVars
	g.installedDirs = cloneDirSet(g.installedDirs)
	g.inherit = true
	g.pipeFetch = false
	g.argVars, g.hasArgVars = nil, false
	defer func() {
		g.dir, g.lost, g.installedDirs, g.inherit, g.pipeFetch = dir, lost, installedDirs, inherit, pipeFetch
		g.vars = savedVars
		g.argVars, g.hasArgVars = argVars, hasArgVars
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
	case name == "DOCKER_HOST" && val != "" && !strings.HasPrefix(strings.ToLower(val), "unix://"):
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
	for _, rule := range []func(string, []string) *guardHit{rootHit, g.installHit, g.remoteHit, hostHit, g.looseHit, g.downloadHit} {
		if h := g.keep(rule(name, args)); h != nil {
			return h
		}
	}
	switch {
	case shellNames[name]:
		return g.shellBody(args, depth)
	case name == "eval":
		return g.script(parseShell(strings.Join(args, " ")), depth+1)
	case name == "find":
		return g.findExec(args, depth)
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
func (g *guard) recordRead(args []string) {
	named := false
	mark := func(name string) {
		if name != "" && isShellVarStart(name[0]) {
			named = true
			g.markUnknown(name)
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

// recordVarMutations marks shell variables modified by builtins that assign
// without `NAME=val` syntax (read, printf -v, mapfile/readarray, getopts,
// unset, source/., eval, let) so stale safe values cannot survive into later
// expansions.
func (g *guard) recordVarMutations(name string, args []string) {
	markBase := func(raw string) {
		if base, _, _ := strings.Cut(raw, "["); base != "" && isShellVarStart(base[0]) {
			g.markUnknown(base)
		}
	}
	markAll := func() {
		for k := range g.vars {
			g.markUnknown(k)
		}
	}
	switch name {
	case "read":
		g.recordRead(args)
	case "printf":
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" || !strings.HasPrefix(a, "-") || a == "-" {
				break
			}
			if a == "-v" && i+1 < len(args) {
				i++
				markBase(args[i])
			} else if strings.HasPrefix(a, "-v") && len(a) > 2 {
				markBase(a[2:])
			}
		}
	case "mapfile", "readarray":
		sc := scanArgs(args, "dnOsuCc")
		if len(sc.pos) > 0 {
			markBase(sc.pos[0])
		} else {
			g.markUnknown("MAPFILE")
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
			return g.child(cmds, depth+1)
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
			if h := g.child([]*guardCmd{c}, depth+1); h != nil {
				return h
			}
			i = j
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
	return strings.Join(args, " ")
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
		if lockfileInstall(name, args) && !g.lost && g.dir != "" {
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
func (g *guard) remoteHit(name string, args []string) *guardHit {
	h := func(what string) *guardHit { return hit(ruleRemote, "reaching another machine", name, what) }
	switch name {
	case "kubectl":
		if g.kubectlLocalOnly(args) {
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
// without contacting a cluster, running plugins, or fetching remote bases.
// Uses a strict allow-list requiring the subcommand first (`version --client`
// or local `kustomize`) so unknown global flags (e.g. `--as kustomize`),
// plugin flags (`--enable-alpha-plugins`, `--enable-exec`, `--enable-helm`),
// remote kustomize CLI targets, and remote bases/resources inside on-disk
// kustomization files fail closed.
func (g *guard) kubectlLocalOnly(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "version":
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
	case "kustomize":
		target, _, help, ok := parseKubectlKustomize(args[1:])
		if !ok {
			return false
		}
		if help {
			return true
		}
		return g.kustomizeDirLocalOnly(target)
	}
	return false
}

// isLocalKustomizePath reports whether p is a strictly local filesystem path
// for `kubectl kustomize` on the CLI (no URL scheme, scp `user@host:repo`,
// `host:repo`, `git::`, `?ref=` query, `//` subdir/protocol-relative marker,
// `.git` suffix, shell expansion, or scheme-less host prefix like
// `github.com/org/repo`).
func isLocalKustomizePath(p string) bool {
	if p == "" || p == "-" || strings.ContainsAny(p, ":@?$") || strings.Contains(p, subPlaceholder) || strings.Contains(p, "//") {
		return false
	}
	lp := strings.ToLower(p)
	if strings.HasSuffix(lp, ".git") || strings.Contains(lp, ".git/") {
		return false
	}
	if p == "." || p == ".." || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../") {
		return true
	}
	first, _, _ := strings.Cut(p, "/")
	return !strings.Contains(first, ".")
}

// isLocalKustomizeRef reports whether a resource/base/patch reference inside a
// kustomization.yaml file is strictly local. Unlike CLI directory targets,
// local file entries frequently carry extensions without a slash (such as
// `deployment.yaml`), while remote host prefixes carry a slash after a dotted
// host (`github.com/org/repo`) or a URL/git/query marker (`:`, `@`, `?`, `//`, `.git`).
func isLocalKustomizeRef(p string) bool {
	if p == "" || p == "-" || strings.ContainsAny(p, ":@?$") || strings.Contains(p, subPlaceholder) || strings.Contains(p, "//") {
		return false
	}
	lp := strings.ToLower(p)
	if strings.HasSuffix(lp, ".git") || strings.Contains(lp, ".git/") {
		return false
	}
	if p == "." || p == ".." || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../") {
		return true
	}
	first, _, hasSlash := strings.Cut(p, "/")
	if hasSlash {
		return !strings.Contains(first, ".")
	}
	return true
}

// parseKubectlKustomize parses `kubectl kustomize` arguments using a strict
// allow-list of local, non-plugin flags, returning the target directory, any
// `-o`/`--output` write targets, whether `-h`/`--help` was passed, and whether
// the invocation is strictly local and safe at the CLI level.
func parseKubectlKustomize(args []string) (target string, outputs []string, help bool, ok bool) {
	var pos []string
	endOpts := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !endOpts && strings.HasPrefix(a, "-") && a != "-" {
			if a == "--" {
				endOpts = true
				continue
			}
			switch {
			case a == "-o" || a == "--output":
				if i+1 >= len(args) {
					return "", outputs, false, false
				}
				i++
				outputs = append(outputs, args[i])
			case strings.HasPrefix(a, "--output="):
				_, v, _ := strings.Cut(a, "=")
				outputs = append(outputs, v)
			case strings.HasPrefix(a, "-o") && len(a) > 2:
				outputs = append(outputs, a[2:])
			case a == "--reorder" || a == "--load-restrictor":
				if i+1 >= len(args) {
					return "", outputs, false, false
				}
				i++
			case strings.HasPrefix(a, "--reorder=") || strings.HasPrefix(a, "--load-restrictor="):
			case a == "-h" || a == "--help":
				help = true
			case a == "--as-current-user":
			case a == "--enable-helm=false" || a == "--enable-alpha-plugins=false" || a == "--enable-exec=false" || a == "--network=false":
			default:
				return "", outputs, false, false
			}
			continue
		}
		pos = append(pos, a)
	}
	if len(pos) > 1 {
		return "", outputs, false, false
	}
	target = "."
	if len(pos) == 1 {
		target = pos[0]
	}
	if !isLocalKustomizePath(target) {
		return "", outputs, false, false
	}
	return target, outputs, help, true
}

const (
	maxKustomizeDirs  = 64
	maxKustomizeBytes = 1 << 20
)

func isKustomizationFilename(p string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimRight(p, "/")))
	return base == "kustomization.yaml" || base == "kustomization.yml" || base == "kustomization"
}

func readBoundedFile(p string, limit int64) ([]byte, bool) {
	f, err := os.Open(p) // #nosec G304 -- path resolved from command target for read-only inspection
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, false
	}
	return data, true
}

func derefYAML(n *yaml.Node, depth int) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		if depth <= 0 {
			return nil
		}
		n = n.Alias
		depth--
	}
	return n
}

func kustomizeMappingPathLocal(m *yaml.Node) bool {
	if m == nil || m.Kind != yaml.MappingNode || len(m.Content)%2 != 0 {
		return false
	}
	for i := 0; i < len(m.Content); i += 2 {
		k := derefYAML(m.Content[i], 8)
		v := derefYAML(m.Content[i+1], 8)
		if k == nil || v == nil || k.Kind != yaml.ScalarNode {
			return false
		}
		if k.Value == "<<" {
			return false
		}
		if k.Value != "path" {
			continue
		}
		if v.Kind == yaml.ScalarNode && v.Tag == "!!null" {
			continue
		}
		if v.Kind != yaml.ScalarNode || !isLocalKustomizeRef(strings.TrimSpace(v.Value)) {
			return false
		}
	}
	return true
}

// kustomizeDirLocalOnly verifies that a local `kubectl kustomize` target
// directory (and every local base/component/resource sub-kustomization it
// references on disk) contains no remote URLs, git repositories, or Helm
// charts. Fails closed when a prior command in the same script could write a
// kustomization file, when cwd is lost, or when a file cannot be parsed.
func (g *guard) kustomizeDirLocalOnly(target string) bool {
	if g.wroteKustomize {
		return false
	}
	if !filepath.IsAbs(target) && g.lost {
		return false
	}
	rootDir := g.site.resolveLiteral(g.dir, target)
	if rootDir == "" {
		return false
	}
	return g.kustomizeWalk(rootDir, map[string]bool{})
}

func (g *guard) kustomizeWalk(dir string, visited map[string]bool) bool {
	info, err := os.Stat(dir)
	if err != nil {
		// Non-existent local directory causes kubectl kustomize to fail locally
		// without any network request; fail closed on any other stat error.
		return os.IsNotExist(err)
	}
	if !info.IsDir() {
		return false
	}
	canon := realPath(dir)
	if visited[canon] {
		return true
	}
	if len(visited) >= maxKustomizeDirs {
		return false
	}
	visited[canon] = true

	for _, name := range []string{"kustomization.yaml", "kustomization.yml", "Kustomization"} {
		cand := filepath.Join(dir, name)
		fi, err := os.Stat(cand)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return false
		}
		if fi.IsDir() {
			return false
		}
		if !g.kustomizeFileLocalOnly(dir, cand, visited) {
			return false
		}
	}
	return true
}

func (g *guard) kustomizeFileLocalOnly(dir, file string, visited map[string]bool) bool {
	data, ok := readBoundedFile(file, maxKustomizeBytes)
	if !ok {
		return false
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return false
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return true
	}
	root := derefYAML(doc.Content[0], 8)
	if root == nil {
		return false
	}
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		return true
	}
	if root.Kind != yaml.MappingNode || len(root.Content)%2 != 0 {
		return false
	}
	for i := 0; i < len(root.Content); i += 2 {
		kNode := derefYAML(root.Content[i], 8)
		vNode := derefYAML(root.Content[i+1], 8)
		if kNode == nil || vNode == nil || kNode.Kind != yaml.ScalarNode {
			return false
		}
		if vNode.Kind == yaml.ScalarNode && vNode.Tag == "!!null" {
			continue
		}
		switch kNode.Value {
		case "<<":
			return false
		case "helmCharts":
			if vNode.Kind != yaml.SequenceNode || len(vNode.Content) > 0 {
				return false
			}
		case "resources", "bases", "components", "crds", "configurations", "generators", "transformers", "validators":
			if vNode.Kind != yaml.SequenceNode {
				return false
			}
			for _, rawItem := range vNode.Content {
				item := derefYAML(rawItem, 8)
				if item == nil || item.Kind != yaml.ScalarNode {
					return false
				}
				ref := strings.TrimSpace(item.Value)
				if !isLocalKustomizeRef(ref) {
					return false
				}
				sub := g.site.resolveLiteral(dir, ref)
				if sub == "" {
					return false
				}
				fi, err := os.Stat(sub)
				if err != nil {
					if os.IsNotExist(err) {
						continue
					}
					return false
				}
				if fi.IsDir() && !g.kustomizeWalk(sub, visited) {
					return false
				}
			}
		case "patchesStrategicMerge":
			if vNode.Kind != yaml.SequenceNode {
				return false
			}
			for _, rawItem := range vNode.Content {
				item := derefYAML(rawItem, 8)
				if item == nil || item.Kind != yaml.ScalarNode {
					return false
				}
				if strings.Contains(item.Value, "\n") {
					continue
				}
				if !isLocalKustomizeRef(strings.TrimSpace(item.Value)) {
					return false
				}
			}
		case "patches":
			if vNode.Kind != yaml.SequenceNode {
				return false
			}
			for _, rawItem := range vNode.Content {
				item := derefYAML(rawItem, 8)
				if item == nil {
					return false
				}
				switch item.Kind {
				case yaml.ScalarNode:
					if !strings.Contains(item.Value, "\n") && !isLocalKustomizeRef(strings.TrimSpace(item.Value)) {
						return false
					}
				case yaml.MappingNode:
					if !kustomizeMappingPathLocal(item) {
						return false
					}
				default:
					return false
				}
			}
		case "patchesJson6902", "replacements":
			if vNode.Kind != yaml.SequenceNode {
				return false
			}
			for _, rawItem := range vNode.Content {
				if !kustomizeMappingPathLocal(derefYAML(rawItem, 8)) {
					return false
				}
			}
		case "openapi":
			if !kustomizeMappingPathLocal(vNode) {
				return false
			}
		}
	}
	return true
}

// kubectlWriteTargets extracts `-o`/`--output` file targets written by
// `kubectl kustomize` regardless of whether other flags pass allow-listing.
func kubectlWriteTargets(args []string) []string {
	if len(args) == 0 || args[0] != "kustomize" {
		return nil
	}
	sc := scanArgs(args[1:], "o", "--output", "--reorder", "--load-restrictor", "--network-name", "--helm-command")
	return sc.values("-o", "--output")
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
		urls = sc.pos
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
		urls = sc.pos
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
				if h := g.checkWriteTargets(targets); h != nil {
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

func wgetWriteTargets(args []string) []string {
	sc := scanArgs(args, wgetValShort, wgetValLong...)
	var out []string
	hasExplicitOutput := false
	for _, o := range sc.values("-O", "--output-document") {
		hasExplicitOutput = true
		if o != "" && o != "-" {
			out = append(out, o)
		}
	}
	dirs := sc.values("-P", "--directory-prefix")
	if len(dirs) > 0 {
		hasExplicitOutput = true
		out = append(out, dirs...)
	}
	out = append(out, sc.values(wgetAuxWriteFlags...)...)
	spider := sc.flags["--spider"]
	for _, raw := range sc.values("-e", "--execute") {
		if norm, v, ok := parseWgetExecute(raw); ok {
			switch {
			case norm == "spider" && (strings.EqualFold(v, "on") || strings.EqualFold(v, "true") || v == "1"):
				spider = true
			case norm == "outputdocument":
				hasExplicitOutput = true
				if v != "" && v != "-" {
					out = append(out, v)
				}
			case norm == "directoryprefix":
				hasExplicitOutput = true
				if v != "" && v != "-" {
					out = append(out, v)
				}
			case wgetWriteExecuteKeys[norm] && v != "" && v != "-":
				out = append(out, v)
			}
		}
	}
	help := sc.flags["-h"] || sc.flags["--help"] || sc.flags["-V"] || sc.flags["--version"]
	if !hasExplicitOutput && !spider && !help && len(sc.pos) > 0 {
		out = append(out, ".")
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
	if h := g.checkWriteTargets(targets); h != nil {
		return h
	}
	g.noteKustomizeWrites(name, targets)
	return nil
}

// noteKustomizeWrites records when an earlier command in the script may create
// or modify a kustomization file on disk so a subsequent `kubectl kustomize`
// in the same command cannot rely on pre-command on-disk contents.
func (g *guard) noteKustomizeWrites(name string, targets []string) {
	if g.wroteKustomize || len(targets) == 0 || name == "mkdir" {
		return
	}
	dirWriter := name != "kubectl" && (name == "cp" || name == "mv" || name == "install" || name == "ln" ||
		name == "rsync" || name == "tar" || name == "unzip" || isFetcher(name))
	for _, t := range targets {
		if t == "" || t == "/dev/null" {
			continue
		}
		if tooManyCandidates(t, g.vars) {
			if name != "kubectl" {
				g.wroteKustomize = true
				return
			}
			continue
		}
		for _, exp := range g.expandPaths(t, false) {
			if strings.Contains(exp, "$") || strings.Contains(exp, subPlaceholder) {
				if name != "kubectl" {
					g.wroteKustomize = true
					return
				}
				continue
			}
			if isKustomizationFilename(exp) {
				g.wroteKustomize = true
				return
			}
			if dirWriter {
				if strings.HasSuffix(exp, "/") || exp == "." || exp == ".." {
					g.wroteKustomize = true
					return
				}
				if p := g.site.resolveLiteral(g.dir, exp); p != "" {
					if fi, err := os.Stat(p); err == nil && fi.IsDir() {
						g.wroteKustomize = true
						return
					}
				}
			}
		}
	}
}

func (g *guard) checkWriteTargets(targets []string) *guardHit {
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
	case "kubectl":
		return kubectlWriteTargets(args)
	case "wp":
		return wpWriteTargets(args)
	case "git":
		return gitWriteTargets(args)
	case "tar":
		return tarWriteTargets(args)
	case "unzip":
		sc := scanArgs(args, "d")
		if sc.flags["-l"] || sc.flags["-t"] || sc.flags["-p"] || sc.flags["-v"] || sc.flags["-Z"] {
			return nil
		}
		if dirs := sc.val["-d"]; len(dirs) > 0 {
			return dirs
		}
		if len(sc.pos) > 0 {
			return []string{"."}
		}
	default:
		if targets, ok := fetcherWriteTargets(name, args); ok {
			return targets
		}
	}
	return nil
}

// fetcherWriteTargets returns filesystem write targets for every command in
// fetchers (plus ok=true so a structural test enforces that fetchers and
// writeTargets never drift apart).
func fetcherWriteTargets(name string, args []string) ([]string, bool) {
	switch name {
	case "curl":
		sc := scanArgs(args, curlValShort, curlValLong...)
		outDirs := sc.val["--output-dir"]
		baseDir := ""
		if len(outDirs) > 0 {
			baseDir = outDirs[len(outDirs)-1]
		}
		var out []string
		for _, o := range sc.values("-o", "--output") {
			if o == "" || o == "-" {
				continue
			}
			if baseDir != "" && !filepath.IsAbs(o) && !strings.HasPrefix(o, "~") && !strings.HasPrefix(o, "$") {
				out = append(out, filepath.Join(baseDir, o))
			} else {
				out = append(out, o)
			}
		}
		out = append(out, sc.values(curlAuxWriteFlags...)...)
		for _, w := range sc.values("-w", "--write-out") {
			targets, _, _ := parseCurlWriteOut(w)
			out = append(out, targets...)
		}
		remoteWrite := sc.flags["-O"] || sc.flags["--remote-name"] || sc.flags["--remote-name-all"] ||
			sc.flags["-J"] || sc.flags["--remote-header-name"]
		if len(outDirs) > 0 {
			out = append(out, outDirs...)
		} else if remoteWrite {
			out = append(out, ".")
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
		out := append([]string(nil), dirs...)
		outs := sc.values("-o", "--out")
		for _, o := range outs {
			if o == "" {
				continue
			}
			if baseDir != "" && !filepath.IsAbs(o) && !strings.HasPrefix(o, "~") && !strings.HasPrefix(o, "$") {
				out = append(out, filepath.Join(baseDir, o))
			} else {
				out = append(out, o)
			}
		}
		for _, l := range sc.values("-l", "--log") {
			if l != "" && l != "-" {
				out = append(out, l)
			}
		}
		out = append(out, sc.values(aria2cAuxWriteFlags...)...)
		for _, idxOut := range sc.val["--index-out"] {
			if _, p, ok := strings.Cut(idxOut, "="); ok && p != "" {
				if baseDir != "" && !filepath.IsAbs(p) && !strings.HasPrefix(p, "~") && !strings.HasPrefix(p, "$") {
					out = append(out, filepath.Join(baseDir, p))
				} else {
					out = append(out, p)
				}
			}
		}
		help := sc.flags["-h"] || sc.flags["--help"] || sc.flags["-v"] || sc.flags["--version"]
		if len(dirs) == 0 && len(outs) == 0 && !help && len(sc.pos) > 0 {
			out = append(out, ".")
		}
		return out, true
	case "fetch":
		sc := scanArgs(args, "oBSTwN", "--output")
		outs := sc.values("-o", "--output")
		var out []string
		for _, o := range outs {
			if o != "" && o != "-" {
				out = append(out, o)
			}
		}
		if len(outs) == 0 && !sc.flags["-s"] && !sc.flags["-h"] && !sc.flags["--help"] && len(sc.pos) > 0 {
			out = append(out, ".")
		}
		return out, true
	case "http", "https", "xh":
		sc := scanArgs(args, httpValShort, httpValLong...)
		var out []string
		outs := sc.values("-o", "--output")
		for _, o := range outs {
			if o != "" && o != "-" {
				out = append(out, o)
			}
		}
		out = append(out, sc.val["--session"]...)
		if (sc.flags["-d"] || sc.flags["--download"]) && len(outs) == 0 {
			out = append(out, ".")
		}
		return out, true
	case "lwp-download":
		sc := scanArgs(args, "")
		if len(sc.pos) >= 2 {
			return sc.pos[1:2], true
		}
		if len(sc.pos) == 1 {
			return []string{"."}, true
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
// subcommands (`diff`/`log`/`show` `--output`, `archive -o/--output`,
// `format-patch` `-o/--output-directory` or implicit cwd, and `bundle create`).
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
	switch verb {
	case "diff", "log", "show", "diff-tree", "diff-index", "diff-files":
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
	case "archive":
		for i := 0; i < len(subArgs); i++ {
			a := subArgs[i]
			if a == "--" {
				break
			}
			switch {
			case strings.HasPrefix(a, "--output="):
				_, v, _ := strings.Cut(a, "=")
				rawTargets = append(rawTargets, v)
			case (a == "-o" || a == "--output") && i+1 < len(subArgs):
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
	default:
		return nil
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

// tarWriteTargets returns paths tar writes or deletes:
//   - Archive outputs (-f/--file and legacy f, excluding "-") on create/append/update/catenate/delete.
//   - Filesystem targets (-C/--directory and legacy C, or "." when omitted) on extract or unknown modes.
//   - Source directories and paths (resolved under preceding -C) whenever --remove-files is set.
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
	allDirs := append(append(append([]string(nil), sc.val["-C"]...), sc.val["--directory"]...), legacyDirs...)
	if (extract || (!create && !list)) && !toStdout {
		if len(allDirs) == 0 {
			out = append(out, ".")
		} else {
			out = append(out, allDirs...)
		}
	}
	if removeFiles {
		// --remove-files deletes every archived source path after adding it.
		out = append(out, allDirs...)
		curDir := ""
		if len(legacyDirs) > 0 {
			curDir = legacyDirs[len(legacyDirs)-1]
		}
		addTarget := func(p string) {
			if p == "" {
				return
			}
			if curDir != "" && !filepath.IsAbs(p) && !strings.HasPrefix(p, "~") && !strings.HasPrefix(p, "$") {
				out = append(out, filepath.Join(curDir, p))
			} else {
				out = append(out, p)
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
