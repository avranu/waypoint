package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"git.jmann.me/claude/waypoint/internal/core/toolaccess"
	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Which models may use which tools (WP-2808). The person's policy is judged on
// every tool call, in every session: one they started, one Waypoint did, and
// each sub-agent by its own model. The unattended guard (guard.go) is separate
// and comes after; WP_GUARD doesn't turn this off.
//
// It is a rule at the hook, not a sandbox: a shell command is read the way the
// guard reads it, so what a script or a program does inside isn't seen.

// toolAccessFile is this machine's copy of the policy. It doesn't expire: with
// the server away the last answer stands, and before the first one Waypoint's
// defaults do.
const toolAccessFile = "tool-access.json"

// loadToolPolicy reads this machine's copy of the policy. Before the first
// sync (file absent), Waypoint's built-in defaults apply. If the copy exists
// but cannot be read, isn't valid JSON, or has no tools, it returns an error
// so hooks fail closed instead of silently reopening tightened tools.
func (c *cli) loadToolPolicy() (toolaccess.Policy, error) {
	if c.dir == "" {
		return toolaccess.Resolve(toolaccess.Settings{}), nil
	}
	b, err := os.ReadFile(filepath.Join(c.dir, toolAccessFile))
	if errors.Is(err, os.ErrNotExist) {
		return toolaccess.Resolve(toolaccess.Settings{}), nil
	}
	if err != nil {
		return toolaccess.Policy{}, fmt.Errorf("cannot read %s: %w", toolAccessFile, err)
	}
	var p toolaccess.Policy
	if err := json.Unmarshal(b, &p); err != nil {
		return toolaccess.Policy{}, fmt.Errorf("%s is not valid JSON: %w", toolAccessFile, err)
	}
	if len(p.Tools) == 0 {
		return toolaccess.Policy{}, fmt.Errorf("%s has no tools", toolAccessFile)
	}
	return p, nil
}

// saveToolPolicy keeps the policy the server sent. Absent or null leaves the
// copy: an older server, or one that couldn't read it.
func (c *cli) saveToolPolicy(raw json.RawMessage) {
	if c.dir == "" || len(raw) == 0 || string(raw) == "null" {
		return
	}
	var p toolaccess.Policy
	if json.Unmarshal(raw, &p) != nil || len(p.Tools) == 0 {
		return
	}
	file := filepath.Join(c.dir, toolAccessFile)
	var cur json.RawMessage
	if readJSON(file, &cur) == nil && sameJSON(cur, p) {
		return
	}
	_ = writeJSON(file, p)
}

// sameJSON: raw already says what p would be written as.
func sameJSON(raw json.RawMessage, p toolaccess.Policy) bool {
	var old toolaccess.Policy
	if json.Unmarshal(raw, &old) != nil {
		return false
	}
	a, errA := json.Marshal(old)
	b, errB := json.Marshal(p)
	return errA == nil && errB == nil && string(a) == string(b)
}

// toolAccess judges one session's calls.
type toolAccess struct {
	policy    toolaccess.Policy
	policyErr error
	file      string // this machine's copy of it
	caller    func() (model, effort string)
}

func (c *cli) toolAccessFor(in hookEventInput) *toolAccess {
	file := ""
	if c.dir != "" {
		file = filepath.Join(c.dir, toolAccessFile)
	}
	p, err := c.loadToolPolicy()
	return &toolAccess{policy: p, policyErr: err, file: file, caller: sync.OnceValues(func() (string, string) { return c.callingModel(in) })}
}

// callingModel is the model and effort making this call. Claude Code says
// both on every call, a sub-agent's own for a sub-agent; for the others, and
// older versions, they come from what the harness recorded.
func (c *cli) callingModel(in hookEventInput) (model, effort string) {
	cliName := cmpStr(in.Harness, "claude")
	if in.AgentID == "" {
		model, effort = resolveHarnessHookModel(cliName, in, true)
		effort = cmpStr(in.effortLevel(), effort)
		if model == "" {
			if s := c.loadState().SessionModels[in.SessionID]; s != nil {
				model = s.Model
			}
		}
		if model == "" || effort == "" {
			// Claude Code says both in every call; versions that don't leave them
			// in the transcript, where the weakest model seen is what counts.
			read := harnessLatestModel
			if cliName == "claude" {
				read = harnessSessionModel
			}
			if m, e := read(cliName, in.SessionID, in.TranscriptPath); model == "" || m == model {
				model, effort = m, cmpStr(effort, e)
			}
		}
		return model, effort
	}
	// The session's transcript and state are the parent's: never read a
	// sub-agent's model from them.
	if model = normalizeObservedModel(in.Model); model != "" {
		return model, in.effortLevel()
	}
	if cliName == "antigravity" {
		if model, effort = harnessLatestModel(cliName, in.AgentID, in.TranscriptPath); model != "" {
			return model, effort
		}
		if l := c.subagentOf(in.AgentID); l != nil {
			return resolveAntigravitySubagentModel("", l.Model, l.ParentModel, l.Parent), ""
		}
		return "", ""
	}
	return normalizeObservedModel(c.subagentModel(in)), in.effortLevel()
}

// use is a refusal if the caller may not use t.
func (a *toolAccess) use(t *toolaccess.ToolPolicy, what string) *guardHit {
	if t == nil || !t.Limited() {
		return nil
	}
	model, effort := a.caller()
	d := t.Decide(model, effort)
	if d.Allowed {
		return nil
	}
	h := hit(ruleAccess, "using "+t.ID, what)
	h.text = accessRefusal(t, d, model, what)
	return h
}

// accessRefusal is what a refused agent is told.
func accessRefusal(t *toolaccess.ToolPolicy, d toolaccess.Decision, model, what string) string {
	who := model
	if who == "" {
		who = "a model Waypoint can't identify"
	}
	set := toolaccess.ModelLabel(d.Key)
	var why string
	switch {
	case d.Level == toolaccess.Never || !d.Level.Valid():
		why = fmt.Sprintf("%s may not use it (%s: never)", who, set)
	case d.Effort == "":
		why = fmt.Sprintf("%s needs %s reasoning or higher for it (%s), and this call's reasoning effort isn't known", who, d.Level, set)
	default:
		why = fmt.Sprintf("%s needs %s reasoning or higher for it (%s), and is on %s", who, d.Level, set, d.Effort)
	}
	return fmt.Sprintf("Waypoint tool access: %s (`%s`) is limited by model, and %s. This is the person's setting, so don't look for another way to do it: "+
		"file `wp request run \"<the command>\" -d \"why\"` for a person to run it, or go on without it. They can change it in Waypoint under Settings → Tool access.",
		t.Label, cut(what, 120), why)
}

// watches: a call to this tool of the agent's own can be refused.
func (a *toolAccess) watches(name string) bool {
	return a.policyErr != nil || slices.ContainsFunc(a.policy.ByName(name), (*toolaccess.ToolPolicy).Limited)
}

// evalToolAccess refuses a call its model may not make.
func evalToolAccess(c *cli, in hookEventInput) (harness.Reply, func(), bool) {
	h := c.toolAccessHit(in)
	if h == nil {
		return harness.Reply{}, nil, false
	}
	return harness.Reply{Event: harness.EventPreToolUse, Decision: "deny", Reason: h.message()},
		func() { c.logGuard(in, "deny", h, hookCountWait(hookGuardTimeout)) }, true
}

func (c *cli) toolAccessHit(in hookEventInput) *guardHit {
	a := c.toolAccessFor(in)
	if a.policyErr != nil {
		h := hit(ruleAccess, "unreadable tool-access policy", a.file)
		h.text = fmt.Sprintf("Waypoint tool access: this machine's policy copy (`%s`) is unreadable or damaged (%s), so tool calls are refused until it is restored. Run `wp tool-access show` in your terminal to refresh it.", toolAccessFile, a.policyErr)
		return h
	}
	for _, t := range a.policy.ByName(in.ToolName) {
		if h := a.use(t, in.ToolName); h != nil {
			return h
		}
	}
	switch in.ToolName {
	case harness.ToolWrite, harness.ToolEdit, harness.ToolMultiEdit, harness.ToolNotebookEdit:
		var ti struct {
			FilePath     string   `json:"file_path"`
			FilePaths    []string `json:"file_paths"`
			NotebookPath string   `json:"notebook_path"`
		}
		_ = json.Unmarshal(in.ToolInput, &ti)
		g := c.newGuard(in)
		g.access = a
		for _, p := range append(ti.FilePaths, ti.FilePath, ti.NotebookPath) {
			if p != "" && g.isPolicyPath(p) {
				return accessTamper(p)
			}
		}
	case harness.ToolBash, harness.ToolMonitor:
		var ti struct {
			Command string `json:"command"`
			Cwd     string `json:"cwd"`
		}
		err := json.Unmarshal(in.ToolInput, &ti)
		g := c.newGuard(in)
		g.access = a
		if err != nil {
			return g.crudeAccess(string(in.ToolInput))
		}
		if ti.Cwd != "" {
			if p := g.site.resolve(g.dir, ti.Cwd); p != "" {
				g.dir = p
			} else {
				g.lost = true
			}
		}
		h := g.bashHit(ti.Command)
		if h != nil && h.rule != ruleAccess || h == nil && g.accessLost {
			// Part of it couldn't be read: go by the words alone.
			h = g.crudeAccess(ti.Command)
		}
		return h
	}
	return nil
}

func accessTamper(what string) *guardHit {
	h := hit(ruleAccess, "changing tool access", what)
	h.text = fmt.Sprintf("Waypoint tool access: only a person changes which models may use which tools (`%s`). They can in Waypoint under Settings → Tool access, or with `wp tool-access` in their own terminal.", cut(what, 120))
	return h
}

var reCrudeWord = lazyre.New(`[A-Za-z0-9_./:@-]+`)

// proseFlags are the options of git, gh and wp whose value is only written down.
var proseFlags = map[string]bool{"-m": true, "--message": true, "-b": true, "--body": true, "-t": true, "--title": true, "-d": true}

// withoutProse is a command without the sentences it only searches for or
// writes down. One that also stands elsewhere in the command stays, and all do
// when a function or alias could give the names another meaning.
func withoutProse(text string) string {
	if strings.Contains(text, "()") || strings.Contains(text, "function") || strings.Contains(text, "alias") {
		return text
	}
	for _, c := range parseShell(text) {
		if len(c.Words) == 0 {
			continue
		}
		name := c.Words[0]
		for i, w := range c.Words[1:] {
			prose := name == "grep" || (name == "git" || name == "gh" || name == "wp") && proseFlags[c.Words[i]]
			if prose && strings.Contains(w, " ") && !strings.ContainsAny(w, "$`") && strings.Count(text, w) == 1 {
				text = strings.Replace(text, w, " ", 1)
			}
		}
	}
	return text
}

// crudeAccess judges every word of a command that can't be read as if it were
// one being run, but for the prose given to commands that only take text.
func (g *guard) crudeAccess(text string) *guardHit {
	text = withoutProse(text)

	text = strings.ReplaceAll(text, ":-", " ") // ${SSH:-ssh}
	words := reCrudeWord.FindAllString(text, -1)
	for i, w := range words {
		if g.isPolicyTarget(w, false) || g.isExactPolicyDir(w) {
			return accessTamper(w)
		}
		if h := g.accessHit(path.Base(w), words[i+1:min(len(words), i+20)]); h != nil {
			return h
		}
	}
	return nil
}

// carrier runs the command its arguments name, or a shell line given as one
// argument. The guard refuses most of them outright; here what they run counts.
type carrier struct {
	flags string // its options that take no value, so the next word is the command
	skip  int    // words before the command
	all   bool   // the command can stand anywhere
	sub   string // its subcommands that run one; its others don't
}

var carriers = map[string]carrier{
	"sudo": {flags: "AbEeHKklnPSsiV"}, "doas": {flags: "Lns"}, "pkexec": {}, "run0": {}, "busybox": {}, "coproc": {}, "caffeinate": {flags: "dimsu"},
	"torsocks": {flags: "diq"}, "torify": {}, "proxychains": {flags: "q"}, "proxychains4": {flags: "q"}, "unshare": {flags: "cfimnprTuUC"},
	"nsenter": {flags: "aFZ"}, "strace": {flags: "cCdfhiknqrtTvVwxyYzZ"}, "ltrace": {flags: "cCfhiLrStTV"}, "systemd-run": {flags: "dGPqrSt"},
	"dbus-run-session": {}, "xvfb-run": {flags: "al"}, "fakeroot": {flags: "uhv"}, "ssh-agent": {flags: "cDdks"}, "numactl": {flags: "Hls"},
	"prlimit": {}, "setarch": {skip: 1, flags: "3BFILRSTXZv"}, "watch": {flags: "bcdeghprtvwx"}, "entr": {flags: "acdnprsxz"},
	"taskset": {skip: 1, flags: "acp"}, "chrt": {skip: 1, flags: "abdfimoprRv"}, "chroot": {skip: 1}, "flock": {skip: 1, flags: "enosux"},
	"unbuffer": {flags: "p"}, "chronic": {flags: "ev"}, "setpriv": {}, "gosu": {skip: 1}, "retry": {all: true}, "runuser": {all: true},
	"nix-shell": {all: true}, "nix": {all: true, sub: "develop shell run"}, "direnv": {skip: 1, sub: "exec"},
	"uv": {sub: "run"}, "poetry": {sub: "run"}, "pipenv": {sub: "run"}, "pdm": {sub: "run"}, "hatch": {sub: "run"}, "mise": {sub: "exec x"}, "asdf": {sub: "exec"},
	"op": {sub: "run"}, "doppler": {sub: "run"}, "bundle": {sub: "exec"},
	"su": {all: true}, "tmux": {all: true}, "screen": {all: true}, "script": {all: true}, "parallel": {all: true}, "sshpass": {all: true}, "autossh": {all: true},
}

// maxCarried bounds what carriers inside carriers can add up to.
const maxCarried = 400

// carried judges what a carrier runs.
func (g *guard) carried(k carrier, args []string, depth int) *guardHit {
	open := g.open
	if k.sub != "" {
		i := slices.IndexFunc(args, func(a string) bool { return !strings.HasPrefix(a, "-") })
		if i < 0 || !slices.Contains(strings.Fields(k.sub), args[i]) {
			return nil
		}
		args, open = args[i+1:], sliceOpen(open, i+1)
	}
	skip := k.skip
	maybeValue := false // the word before is an option that may take this one
	for i, a := range args {
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			// An option isn't known to take no value: its value is judged too.
			maybeValue = a != "--" && (strings.HasPrefix(a, "--") && !strings.Contains(a, "=") ||
				!strings.HasPrefix(a, "--") && strings.Trim(a[1:], k.flags) != "")
			continue
		}
		if isAssignment(a) && !k.all {
			if h := g.assignHit(a); h != nil {
				return h
			}
			continue
		}
		if g.carries++; g.carries > maxCarried {
			g.accessLost = true
			return nil
		}
		cmds := []*guardCmd{{Words: args[i:]}}
		if strings.ContainsAny(a, " \t\n") {
			cmds = parseShell(a)
		} else if len(open) == len(args) {
			cmds[0].Open = open[i:]
		}
		if h := g.child(cmds, depth+1); h != nil {
			return h
		}
		switch {
		case k.all || maybeValue:
			maybeValue = false
		case skip > 0:
			skip--
		default:
			return nil
		}
	}
	return nil
}

// accessSimple is what simple does first when judging tool access.
func (g *guard) accessSimple(c *guardCmd, name string, args []string, depth int) *guardHit {
	for _, r := range c.Redirs {
		if g.isPolicyTarget(r, false) {
			return accessTamper("> " + r)
		}
	}
	if name == "" {
		return nil
	}
	g.fed = g.fed || slices.ContainsFunc(c.Words, func(w string) bool { return path.Base(w) == "xargs" || path.Base(w) == "parallel" })
	if h, done := g.accessNamed(name, args, depth); done {
		return h
	}
	if h := g.accessHit(name, args); h != nil {
		return h
	}
	stdin := c.PipeIn || c.RedirIn
	switch name {
	case "export", "declare", "typeset", "readonly", "local":
		for _, a := range args {
			if isAssignment(a) {
				if h := g.assignHit(a); h != nil {
					return h
				}
			}
			if reShellAssign.MatchString(a) {
				g.recordAssigns([]string{a}, true)
			}
		}
	case "trap":
		if len(args) > 1 {
			return g.child(parseShell(args[0]), depth+1)
		}
	case "source", ".":
		if len(args) > 0 && (strings.Contains(args[0], subPlaceholder) || strings.HasPrefix(args[0], "/dev/") || strings.HasPrefix(args[0], "/proc/")) {
			g.accessLost = true
		}
	case "git":
		return g.gitRuns(args, depth)
	case "patch":
		if h := g.accessGNUPatchHit(c, args); h != nil {
			return h
		}
	case "parallel":
		g.accessLost = g.accessLost || stdin
	}
	if isCodeInterpreter(name) {
		if (stdin || c.Heredoc != "") && readsStdinAsCode(name, args) {
			g.accessLost = true // a script that isn't in the command as one
			if c.Heredoc != "" {
				if h := g.crudeAccess(c.Heredoc); h != nil {
					return h
				}
			}
		}
		if len(args) > 0 && strings.Contains(args[0], subPlaceholder) {
			g.accessLost = true
		}
		for _, code := range inlineCodeArgs(name, args) {
			if h := g.crudeAccess(code); h != nil {
				return h
			}
		}
	}
	if k, ok := carriers[name]; ok {
		return g.carried(k, args, depth)
	}
	return nil
}

// isCodeInterpreter reports whether name is a shell or scripting interpreter
// that executes code from stdin or inline flags.
func isCodeInterpreter(name string) bool {
	return shellNames[name] || rePython.MatchString(name) ||
		name == "node" || name == "deno" || name == "perl" || name == "ruby" || name == "php"
}

// inlineCodeArgs extracts code strings passed inline to scripting interpreters
// (e.g. python -c, node -e/-p/--eval/--print, perl -e/-E, ruby -e, php -r, deno eval).
func inlineCodeArgs(name string, args []string) []string {
	var out []string
	switch {
	case rePython.MatchString(name):
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" || !strings.HasPrefix(a, "-") || a == "-" {
				break
			}
			if a == "-c" && i+1 < len(args) {
				return append(out, args[i+1])
			}
			if strings.HasPrefix(a, "-c") && len(a) > 2 {
				return append(out, a[2:])
			}
			if a == "-m" {
				break
			}
		}
	case name == "node":
		sc := scanArgs(args, "ep", "--eval", "--print")
		out = append(out, sc.values("-e", "-p", "--eval", "--print")...)
	case name == "deno":
		sc := scanArgs(args, "")
		if len(sc.pos) >= 2 && sc.pos[0] == "eval" {
			out = append(out, sc.pos[1])
		}
	case name == "perl":
		sc := scanArgs(args, "eE")
		out = append(out, sc.values("-e", "-E")...)
	case name == "ruby":
		sc := scanArgs(args, "e")
		out = append(out, sc.values("-e")...)
	case name == "php":
		sc := scanArgs(args, "r")
		out = append(out, sc.values("-r")...)
	}
	return out
}

// accessNamed judges a command whose name the shell makes up: S=ssh; $S host.
// done: name is no name to judge as it stands. One that can't be worked out
// has the whole command judged by its words.
func (g *guard) accessNamed(name string, args []string, depth int) (h *guardHit, done bool) {
	switch {
	case name == "[" || name == "[[":
		return nil, false
	case strings.ContainsAny(name, "$`"):
		exps := g.expandPaths(name, false)
		if len(exps) == 0 {
			g.accessLost = true
		}
		for _, exp := range exps {
			words := strings.Fields(exp)
			if len(words) == 0 || strings.ContainsAny(words[0], "$`") {
				g.accessLost = true
				continue
			}
			if h := g.simple(&guardCmd{}, path.Base(words[0]), append(slices.Clone(words[1:]), args...), depth); h != nil {
				return h, true
			}
		}
		return nil, true
	case strings.Contains(name, "{"):
		g.accessLost = true
		return nil, true
	case strings.ContainsAny(name, "*?["):
		// Bare "*" with no arguments is a case-arm default pattern (`*) ... ;;`).
		if strings.Trim(name, "*") == "" && len(args) == 0 && !g.fed {
			return nil, false
		}
		for _, cand := range g.accessGlobCandidates() {
			if ok, _ := path.Match(name, cand); ok {
				if h := g.accessHit(cand, args); h != nil {
					return h, true
				}
			}
		}
		for _, cand := range globIndirectCommands {
			if ok, _ := path.Match(name, cand); ok {
				g.accessLost = true
				break
			}
		}
	}
	return nil, false
}

// builtinAccessCommands lists the command names covered by Waypoint's built-in
// tools (derived alongside sshPrograms/sshSubcommands/shellTools), used when
// matching globbed command names instead of a narrow hardcoded shortlist.
var builtinAccessCommands = func() []string {
	seen := map[string]bool{}
	var out []string
	add := func(names ...string) {
		for _, n := range names {
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	add("ssh", "scp", "rsync", "telnet", "nc", "ncat", "netcat", "nmap", "socat")
	for k := range sshPrograms {
		add(k)
	}
	for k := range sshSubcommands {
		add(k)
	}
	add("kubectl", "helm", "k9s", "talosctl", "docker", "podman", "docker-compose")
	add("sudo", "su", "doas", "pkexec", "run0", "sudoedit")
	add("curl", "wget", "fetch", "aria2c", "http", "https", "xh", "lftp")
	add("apt", "apt-get", "aptitude", "dnf", "dnf5", "microdnf", "yum", "zypper", "brew", "snap", "flatpak", "port",
		"dpkg", "rpm", "apk", "pacman", "yay", "paru", "nix-env", "nix", "pipx", "uvx", "bunx", "uv", "poetry", "pdm", "rye",
		"conda", "mamba", "micromamba", "npm", "pnpm", "yarn", "bun", "npx", "go", "cargo", "gem", "composer", "bundle", "pip", "pip3")
	add("claude", "codex", "cursor-agent", "gemini", "aider", "goose", "opencode")
	return out
}()

// globIndirectCommands are shells, interpreters, carriers, and file mutators:
// a globbed command name matching any of these falls back to crudeAccess.
var globIndirectCommands = func() []string {
	seen := map[string]bool{}
	var out []string
	add := func(names ...string) {
		for _, n := range names {
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	for k := range shellNames {
		add(k)
	}
	for k := range carriers {
		add(k)
	}
	add("python", "python3", "node", "deno", "perl", "ruby", "php", "eval", "exec", "env", "xargs", "find",
		"rm", "rmdir", "mv", "cp", "sed", "tee", "patch", "apply_patch")
	return out
}()

func (g *guard) accessGlobCandidates() []string {
	out := builtinAccessCommands
	if g.access == nil {
		return out
	}
	var extra []string
	for _, t := range g.access.policy.Tools {
		for _, cmd := range t.Commands {
			if f := strings.Fields(cmd); len(f) > 0 {
				extra = append(extra, f[0])
			}
		}
	}
	if len(extra) == 0 {
		return out
	}
	combined := make([]string, 0, len(out)+len(extra))
	combined = append(combined, out...)
	combined = append(combined, extra...)
	return combined
}

// gitRuns judges the commands git is given to run: a ! alias, submodule
// foreach, bisect run, rebase --exec, and what it connects with.
func (g *guard) gitRuns(args []string, depth int) *guardHit {
	for i, a := range args {
		script := ""
		key, val, _ := strings.Cut(a, "=")
		switch {
		case strings.HasPrefix(a, "!"):
			script = a[1:]
		case strings.HasPrefix(strings.ToLower(key), "alias.") && strings.HasPrefix(val, "!"):
			script = val[1:]
		case strings.EqualFold(key, "core.sshCommand"):
			if val == "" && i+1 < len(args) {
				val = args[i+1]
			}
			if h := g.connectsWith(val, depth); h != nil {
				return h
			}
		case key == "--exec" && val != "":
			script = val
		case (a == "--exec" || a == "-x") && i+1 < len(args):
			script = args[i+1]
		case a == "foreach" || a == "run" && i > 0 && args[i-1] == "bisect":
			script = strings.Join(dropFlags(args[i+1:]), " ")
		}
		if script != "" {
			if h := g.child(parseShell(script), depth+1); h != nil {
				return h
			}
		}
	}
	return nil
}

// connectsWith judges the command git or rsync connects with. Plain ssh with
// only options (or false/true) is how git configures its transport; ssh to a
// machine named there, or a wrapper/other program, is judged as SSH.
func (g *guard) connectsWith(script string, depth int) *guardHit {
	if strings.TrimSpace(script) == "" {
		return nil
	}
	cmds := parseShell(script)
	if len(cmds) == 1 && len(cmds[0].Subs) == 0 && len(cmds[0].Words) > 0 {
		base := path.Base(cmds[0].Words[0])
		if base == "false" || base == "true" {
			return nil
		}
		if base == "ssh" {
			if at, _, _ := sshDestination(cmds[0].Words[1:]); at < 0 {
				return nil
			}
		}
	}
	if h := g.child(cmds, depth+1); h != nil {
		return h
	}
	return g.access.use(g.access.policy.Tool(toolaccess.SSH), script)
}

// accessAssign judges NAME=value: some variables make a program reach out.
func (g *guard) accessAssign(name, val string) *guardHit {
	switch name {
	case "DOCKER_HOST":
		if val != "" && !strings.HasPrefix(val, "unix://") {
			return g.accessHit("docker", []string{"--host", val})
		}
	case "GIT_SSH", "GIT_SSH_COMMAND", "RSYNC_RSH":
		return g.connectsWith(val, 0)
	}
	return nil
}

func (g *guard) policyReal() string {
	if g.access == nil || g.access.file == "" {
		return ""
	}
	return realPath(g.access.file)
}

// isPolicyPath reports whether a literal file-tool or patch path resolves to
// this machine's tool-access policy file.
func (g *guard) isPolicyPath(raw string) bool {
	policy := g.policyReal()
	if policy == "" || raw == "" {
		return false
	}
	if !path.IsAbs(raw) && !strings.HasPrefix(raw, "~") && g.lost {
		return path.Base(raw) == toolAccessFile
	}
	if p := g.site.resolveLiteral(g.dir, raw); p != "" && realPath(p) == policy {
		return true
	}
	if exp, ok := g.site.expandHomePrefix(raw); ok {
		if p := g.site.resolveLiteral(g.dir, exp); p != "" && realPath(p) == policy {
			return true
		}
	}
	return false
}

// isExactPolicyDir reports whether raw resolves specifically to the directory
// holding tool-access.json (used in crudeAccess for inline scripts like rmtree).
func (g *guard) isExactPolicyDir(raw string) bool {
	policy := g.policyReal()
	if policy == "" || raw == "" {
		return false
	}
	policyDir := filepath.Dir(policy)
	if p := g.site.resolveLiteral(g.dir, raw); p != "" && realPath(p) == policyDir {
		return true
	}
	if exp, ok := g.site.expandHomePrefix(raw); ok {
		if p := g.site.resolveLiteral(g.dir, exp); p != "" && realPath(p) == policyDir {
			return true
		}
	}
	return false
}

// isPolicyTarget reports whether a shell path operand (which may contain
// variables, globs, or parent directories when recursive is true) could touch
// this machine's tool-access policy file.
func (g *guard) isPolicyTarget(raw string, recursive bool) bool {
	policy := g.policyReal()
	if policy == "" || raw == "" {
		return false
	}
	policyDir := filepath.Dir(policy)
	exps := g.expandPaths(raw, false)
	if len(exps) == 0 {
		exps = []string{raw}
	}
	for _, exp := range exps {
		if h, ok := g.site.expandHomePrefix(exp); ok {
			exp = h
		}
		if strings.Contains(exp, "$") || strings.Contains(exp, subPlaceholder) {
			slash := filepath.ToSlash(exp)
			firstSeg, _, _ := strings.Cut(strings.TrimPrefix(slash, "/"), "/")
			base := path.Base(slash)
			if !strings.HasPrefix(slash, "/") && (strings.Contains(firstSeg, "$") || strings.Contains(firstSeg, subPlaceholder)) {
				if base == toolAccessFile || globMatchesName(base, toolAccessFile) {
					return true
				}
				continue
			}
			if dir := concreteDirPrefix(g.dir, exp); dir != "" {
				if dir == policyDir {
					return true
				}
				if within(dir, policy) && (recursive || base == toolAccessFile || globMatchesName(base, toolAccessFile)) {
					return true
				}
			}
			continue
		}
		if strings.ContainsAny(exp, "*?[") {
			if g.lost && !path.IsAbs(exp) {
				if globMatchesName(path.Base(exp), toolAccessFile) {
					return true
				}
			}
			if g.globTouchesPolicy(exp, policy, policyDir, recursive) {
				return true
			}
			continue
		}
		p := g.site.resolveLiteral(g.dir, exp)
		if p == "" || (g.lost && !path.IsAbs(exp)) {
			if path.Base(exp) == toolAccessFile {
				return true
			}
			continue
		}
		rp := realPath(p)
		if rp == policy || (recursive && within(rp, policy)) {
			return true
		}
	}
	return false
}

func globMatchesName(pattern, name string) bool {
	ok, err := path.Match(pattern, name)
	return err == nil && ok
}

func (g *guard) globTouchesPolicy(exp, policy, policyDir string, recursive bool) bool {
	slash := filepath.ToSlash(exp)
	abs := strings.HasPrefix(slash, "/")
	parts := strings.Split(strings.TrimPrefix(slash, "/"), "/")
	splitAt := 0
	for splitAt < len(parts) && !strings.ContainsAny(parts[splitAt], "*?[") {
		splitAt++
	}
	var prefix string
	if abs {
		prefix = "/" + strings.Join(parts[:splitAt], "/")
	} else if splitAt == 0 {
		prefix = g.dir
	} else {
		prefix = filepath.Join(g.dir, filepath.FromSlash(strings.Join(parts[:splitAt], "/")))
	}
	baseDir := realPath(prefix)
	if !within(baseDir, policy) {
		return false
	}
	patSegs := parts[splitAt:]
	if baseDir == policyDir {
		return len(patSegs) > 0 && globMatchesName(patSegs[0], toolAccessFile)
	}
	rel, err := filepath.Rel(baseDir, policy)
	if err != nil {
		return false
	}
	relSegs := strings.Split(filepath.ToSlash(rel), "/")
	return matchPathSegments(patSegs, relSegs, recursive)
}

func matchPathSegments(pat, target []string, prefixOK bool) bool {
	if len(pat) == 0 {
		return len(target) == 0 || prefixOK
	}
	if pat[0] == "**" {
		for i := 0; i <= len(target); i++ {
			if matchPathSegments(pat[1:], target[i:], prefixOK) {
				return true
			}
		}
		return false
	}
	if len(target) == 0 {
		return false
	}
	if !globMatchesName(pat[0], target[0]) {
		return false
	}
	return matchPathSegments(pat[1:], target[1:], prefixOK)
}

// findIsReader reports whether a find invocation only lists/tests files and
// performs no deletion, command execution, or file writing.
func findIsReader(args []string) bool {
	for _, a := range args {
		switch a {
		case "-delete", "-exec", "-execdir", "-ok", "-okdir", "-fprint", "-fprint0", "-fprintf", "-fls":
			return false
		}
	}
	return true
}

func isRecursiveOp(name string, args []string) bool {
	switch name {
	case "mv", "rmdir", "find":
		return true
	case "rm":
		for _, a := range args {
			if a == "--recursive" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a[1:], "rR")) {
				return true
			}
		}
	}
	return false
}

// accessPatchHit checks Codex's apply_patch in tool-access mode so it cannot
// modify this machine's tool-access.json.
func (g *guard) accessPatchHit(c *guardCmd, name string, args []string) *guardHit {
	if g.policyReal() == "" {
		return nil
	}
	patch := ""
	switch {
	case len(args) > 0:
		patch = args[0]
	case !c.RedirIn && !c.PipeIn:
		patch = c.Heredoc
	}
	if c.PipeIn {
		g.accessLost = true
	}
	if patch != "" {
		for _, raw := range harness.ExtractPatchPaths(patch) {
			if g.isPolicyPath(raw) || g.isPolicyTarget(raw, false) {
				return accessTamper(raw)
			}
		}
		if strings.Contains(patch, toolAccessFile) {
			return accessTamper(name + " " + toolAccessFile)
		}
	}
	for _, in := range c.Ins {
		if g.patchFileTouchesPolicy(in) {
			return accessTamper(name + " < " + in)
		}
	}
	return nil
}

// accessGNUPatchHit checks GNU patch for edits targeting tool-access.json via
// working directory, -d, heredoc, piped input, or input diff file (-i / <).
func (g *guard) accessGNUPatchHit(c *guardCmd, args []string) *guardHit {
	policy := g.policyReal()
	if policy == "" {
		return nil
	}
	sc := scanArgs(args, "dipsFBVYZb", "--directory", "--input", "--strip")
	dirs := sc.values("-d", "--directory")
	if len(dirs) == 0 {
		if within(realPath(g.dir), policy) {
			return accessTamper("patch in " + g.dir)
		}
	}
	for _, d := range dirs {
		if g.isPolicyTarget(d, true) {
			return accessTamper("patch -d " + d)
		}
	}
	if c.PipeIn {
		g.accessLost = true
	}
	if c.Heredoc != "" && g.diffTextTouchesPolicy(c.Heredoc) {
		return accessTamper("patch " + toolAccessFile)
	}
	for _, in := range append(sc.values("-i", "--input"), c.Ins...) {
		if g.patchFileTouchesPolicy(in) {
			return accessTamper("patch " + in)
		}
	}
	return nil
}

func (g *guard) patchFileTouchesPolicy(raw string) bool {
	p := g.site.resolveLiteral(g.dir, raw)
	if p == "" {
		if exp, ok := g.site.expandHomePrefix(raw); ok {
			p = g.site.resolveLiteral(g.dir, exp)
		}
	}
	if p == "" {
		return false
	}
	f, err := os.Open(p) // #nosec G304 -- read-only inspection of patch input file for diff target paths
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 1<<20 {
		return false
	}
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return false
	}
	return g.diffTextTouchesPolicy(string(b))
}

func (g *guard) diffTextTouchesPolicy(diff string) bool {
	for _, raw := range harness.ExtractPatchPaths(diff) {
		if g.isPolicyPath(raw) || g.isPolicyTarget(raw, false) {
			return true
		}
	}
	for line := range strings.Lines(diff) {
		line = strings.TrimSpace(line)
		var rest string
		switch {
		case strings.HasPrefix(line, "+++ "):
			rest = strings.TrimSpace(line[4:])
		case strings.HasPrefix(line, "--- "):
			rest = strings.TrimSpace(line[4:])
		case strings.HasPrefix(line, "*** "):
			rest = strings.TrimSpace(line[4:])
		default:
			continue
		}
		if i := strings.IndexByte(rest, '\t'); i >= 0 {
			rest = rest[:i]
		}
		rest = strings.Trim(rest, `"`)
		if rest == "" || rest == "/dev/null" {
			continue
		}
		candidates := []string{rest}
		if strings.HasPrefix(rest, "a/") || strings.HasPrefix(rest, "b/") {
			trimmed := rest[2:]
			candidates = append(candidates, trimmed, "/"+trimmed)
		} else if !strings.HasPrefix(rest, "/") {
			candidates = append(candidates, "/"+rest)
		}
		for _, cand := range candidates {
			if g.isPolicyPath(cand) || g.isPolicyTarget(cand, false) {
				return true
			}
		}
	}
	return false
}

// accessReaders may name the policy file: they don't write it.
// Note: find is handled dynamically via findIsReader because -delete/-exec mutate.
var accessReaders = map[string]bool{"cat": true, "less": true, "head": true, "tail": true, "jq": true, "grep": true, "rg": true, "ls": true,
	"stat": true, "wc": true, "diff": true, "cmp": true, "file": true, "git": true, "echo": true, "printf": true, "wp": true,
	"sha256sum": true, "md5sum": true, "nl": true, "bat": true, "test": true, "[": true, "[[": true}

// accessHit judges running name with args.
func (g *guard) accessHit(name string, args []string) *guardHit {
	if name == "wp" {
		if words, _ := commandWords(args); len(words) > 1 && findCommand(words[0]) == toolAccessCmd {
			if s := toolAccessCmd.sub(words[1]); s != nil && s.name != "show" && s.name != "check" {
				return accessTamper("wp " + firstWords(words, 3))
			}
		}
	}
	reads := accessReaders[name] || name == "find" && findIsReader(args) || name == "sed" && !slices.ContainsFunc(args, func(a string) bool {
		return strings.HasPrefix(a, "--in-place") || strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "i")
	})
	if !reads {
		rec := isRecursiveOp(name, args)
		if name == "find" {
			hasRoot := len(args) > 0 && !strings.HasPrefix(args[0], "-") && args[0] != "(" && args[0] != "!"
			if !hasRoot && g.isPolicyTarget(".", true) {
				return accessTamper("find .")
			}
		}
		for _, a := range args {
			if g.isPolicyTarget(strings.TrimPrefix(a, "of="), rec) {
				return accessTamper(name + " " + a)
			}
		}
	}
	what := strings.TrimSpace(name + " " + firstWords(args, 3))
	for _, id := range g.shellTools(name, args) {
		if h := g.access.use(g.access.policy.Tool(id), what); h != nil {
			return h
		}
	}
	for _, t := range g.access.policy.ByCommand(name, args) {
		if h := g.access.use(t, what); h != nil {
			return h
		}
	}
	return nil
}

// shellTools are Waypoint's own tools that running name with args uses.
func (g *guard) shellTools(name string, args []string) []string {
	var ids []string
	if g.reachesOut(name, args) {
		ids = append(ids, toolaccess.SSH)
	}
	switch name {
	case "kubectl", "helm", "k9s", "talosctl":
		ids = append(ids, toolaccess.Cluster)
	case "docker", "podman", "docker-compose":
		if remoteHit(name, args) != nil {
			ids = append(ids, toolaccess.Cluster)
		}
	case "claude", "codex", "cursor-agent", "gemini", "aider", "goose", "opencode":
		if !agentCLIReadOnly(name, args) {
			ids = append(ids, toolaccess.Subagents)
		}
	}
	if rootHit(name, args) != nil {
		ids = append(ids, toolaccess.Root)
	}
	if g.installHit(name, args) != nil {
		ids = append(ids, toolaccess.Install)
	}
	if g.downloadHit(name, args) != nil {
		ids = append(ids, toolaccess.Web)
	}
	return ids
}
