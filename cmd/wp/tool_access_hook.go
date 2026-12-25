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
	c.writeToolPolicy(p)
}

// syncToolPolicy writes the policy represented by a View (from `wp tool-access`
// show/set/reset/add/rm) to this machine's local copy, repairing a damaged copy.
func (c *cli) syncToolPolicy(v toolaccess.View) {
	p := v.Policy()
	if len(p.Tools) == 0 {
		return
	}
	c.writeToolPolicy(p)
}

func (c *cli) writeToolPolicy(p toolaccess.Policy) {
	if c.dir == "" || len(p.Tools) == 0 {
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
		if h := g.accessHit(path.Base(w), words[i+1:min(len(words), i+20)], false); h != nil {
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
	stdin := c.PipeIn || c.RedirIn || c.Heredoc != ""
	g.fed = g.fed || slices.ContainsFunc(c.Words, func(w string) bool { return path.Base(w) == "xargs" || path.Base(w) == "parallel" })
	if h, done := g.accessNamed(name, args, stdin, depth); done {
		return h
	}
	if h := g.accessHit(name, args, stdin); h != nil {
		return h
	}
	pipeOrRedir := c.PipeIn || c.RedirIn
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
		return g.gitRuns(c, args, depth)
	case "patch":
		if h := g.accessGNUPatchHit(c, args); h != nil {
			return h
		}
	case "parallel":
		g.accessLost = g.accessLost || pipeOrRedir
	}
	if isCodeInterpreter(name) {
		if (pipeOrRedir || c.Heredoc != "") && readsStdinAsCode(name, args) {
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

// parsePythonArgs scans Python CLI options, handling value-taking flags
// (-W, -X, -Q, --check-hash-based-pycs) and clustered short flags (-Bc),
// stopping at -c (returning the inline code), -m (module), --, -, or the
// first script operand.
func parsePythonArgs(args []string) (code string, hasCode, hasModule, hasScript bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			if i+1 < len(args) && args[i+1] != "-" {
				hasScript = true
			}
			return
		case a == "-":
			return
		case strings.HasPrefix(a, "--"):
			name, _, has := strings.Cut(a, "=")
			if !has && name == "--check-hash-based-pycs" && i+1 < len(args) {
				i++
			}
		case strings.HasPrefix(a, "-"):
			for j := 1; j < len(a); j++ {
				switch a[j] {
				case 'c':
					if j+1 < len(a) {
						code = a[j+1:]
					} else if i+1 < len(args) {
						code = args[i+1]
					}
					hasCode = true
					return
				case 'm':
					hasModule = true
					return
				case 'W', 'X', 'Q':
					if j+1 == len(a) && i+1 < len(args) {
						i++
					}
					j = len(a) // rest of token is the flag's argument
				}
			}
		default:
			hasScript = true
			return
		}
	}
	return
}

// inlineCodeArgs extracts code strings passed inline to scripting interpreters
// (e.g. python -c, node -e/-p/--eval/--print, perl -e/-E, ruby -e, php -r/-R/-B/-E, deno eval).
func inlineCodeArgs(name string, args []string) []string {
	var out []string
	switch {
	case rePython.MatchString(name):
		if code, ok, _, _ := parsePythonArgs(args); ok && code != "" {
			out = append(out, code)
		}
	case name == "node":
		sc := scanArgs(args, "eprC", "--eval", "--print", "--require", "--import", "--loader", "--conditions", "--experimental-loader", "--env-file", "--title", "--cpu-prof-dir", "--heap-prof-dir")
		out = append(out, sc.values("-e", "-p", "--eval", "--print")...)
	case name == "deno":
		sc := scanArgs(args, "")
		if len(sc.pos) >= 2 && sc.pos[0] == "eval" {
			out = append(out, sc.pos[1])
		}
	case name == "perl":
		sc := scanArgs(args, "eEIMmx")
		out = append(out, sc.values("-e", "-E")...)
	case name == "ruby":
		sc := scanArgs(args, "eIrCEKW")
		out = append(out, sc.values("-e")...)
	case name == "php":
		sc := scanArgs(args, "rRBEFdcz")
		out = append(out, sc.values("-r", "-R", "-B", "-E")...)
	}
	return out
}

// accessNamed judges a command whose name the shell makes up: S=ssh; $S host.
// done: name is no name to judge as it stands. One that can't be worked out
// has the whole command judged by its words.
func (g *guard) accessNamed(name string, args []string, stdin bool, depth int) (h *guardHit, done bool) {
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
				if h := g.accessHit(cand, args, stdin); h != nil {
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
// foreach, bisect run, rebase --exec, what it connects with, and git
// subcommands that can write files outside the repo (apply, config -f, archive -o).
func (g *guard) gitRuns(c *guardCmd, args []string, depth int) *guardHit {
	baseDir := g.dir
	verb := ""
	subIdx := len(args)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if verb == "" {
			switch {
			case a == "-C" && i+1 < len(args):
				if p := g.site.resolveLiteral(baseDir, args[i+1]); p != "" {
					baseDir = p
				}
				i++
				continue
			case strings.HasPrefix(a, "-C") && len(a) > 2:
				if p := g.site.resolveLiteral(baseDir, a[2:]); p != "" {
					baseDir = p
				}
				continue
			case a == "-c" && i+1 < len(args):
				i++
				a = args[i]
			case strings.HasPrefix(a, "-c") && len(a) > 2:
				a = a[2:]
			case !strings.HasPrefix(a, "-"):
				verb = a
				subIdx = i + 1
			}
		}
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
	subArgs := args[subIdx:]
	switch verb {
	case "apply":
		if h := g.accessGitApplyHit(c, baseDir, subArgs); h != nil {
			return h
		}
	case "config":
		sc := scanArgs(subArgs, "f", "--file")
		for _, f := range sc.values("-f", "--file") {
			if g.isPolicyTargetFrom(baseDir, f, false) {
				return accessTamper("git config -f " + f)
			}
		}
	case "archive":
		sc := scanArgs(subArgs, "o", "--output")
		for _, f := range sc.values("-o", "--output") {
			if g.isPolicyTargetFrom(baseDir, f, false) {
				return accessTamper("git archive -o " + f)
			}
		}
	}
	return nil
}

func (g *guard) accessGitApplyHit(c *guardCmd, baseDir string, args []string) *guardHit {
	policy := g.policyReal()
	if policy == "" {
		return nil
	}
	sc := scanArgs(args, "pC", "--directory")
	if within(realPath(baseDir), policy) {
		return accessTamper("git apply in " + baseDir)
	}
	for _, d := range sc.values("--directory") {
		if g.isPolicyTargetFrom(baseDir, d, true) {
			return accessTamper("git apply --directory " + d)
		}
	}
	if c.PipeIn {
		g.accessLost = true
	}
	if c.Heredoc != "" && g.diffTextTouchesPolicy(c.Heredoc) {
		return accessTamper("git apply " + toolAccessFile)
	}
	for _, in := range append(slices.Clone(sc.pos), c.Ins...) {
		if in == "-" {
			continue
		}
		touches, ok := g.patchFileTouchesPolicy(g.dir, in)
		if touches {
			return accessTamper("git apply " + in)
		}
		if !ok {
			g.accessLost = true
		}
	}
	return nil
}

// connectsWith judges the command git or rsync connects with. Plain ssh with
// only safe options (or false/true) is how git configures its transport; ssh
// with non-plain options (like ProxyCommand), a machine named there, or a
// wrapper/other program is judged as SSH (and any ProxyCommand/LocalCommand is
// judged too).
func (g *guard) connectsWith(script string, depth int) *guardHit {
	if strings.TrimSpace(script) == "" {
		return nil
	}
	if g.isPlainTransportScript(script) {
		return nil
	}
	cmds := parseShell(script)
	if h := g.child(cmds, depth+1); h != nil {
		return h
	}
	for _, c := range cmds {
		if len(c.Words) > 1 && path.Base(c.Words[0]) == "ssh" {
			sc := scanArgs(c.Words[1:], sshValShort)
			for _, o := range sc.val["-o"] {
				if i := strings.IndexAny(o, "= \t"); i > 0 {
					k := strings.ToLower(o[:i])
					v := strings.TrimSpace(o[i+1:])
					if (k == "proxycommand" || k == "localcommand") && v != "" {
						if h := g.child(parseShell(v), depth+1); h != nil {
							return h
						}
					}
				}
			}
		}
	}
	return g.access.use(g.access.policy.Tool(toolaccess.SSH), script)
}

// accessAssign judges NAME=value: some variables make a program reach out.
func (g *guard) accessAssign(name, val string) *guardHit {
	switch name {
	case "DOCKER_HOST":
		if val != "" && !strings.HasPrefix(val, "unix://") {
			return g.accessHit("docker", []string{"--host", val}, false)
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
// variables, globs, the policy directory itself, or parent directories when
// recursive is true) could touch this machine's tool-access policy file.
func (g *guard) isPolicyTarget(raw string, recursive bool) bool {
	return g.isPolicyTargetFrom(g.dir, raw, recursive)
}

func (g *guard) isPolicyTargetFrom(baseDir, raw string, recursive bool) bool {
	policy := g.policyReal()
	if policy == "" || raw == "" {
		return false
	}
	if baseDir == "" {
		baseDir = g.dir
	}
	policyDir := filepath.Dir(policy)
	policyDirBase := filepath.Base(policyDir)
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
			trimmed := strings.TrimRight(slash, "/")
			firstSeg, _, _ := strings.Cut(strings.TrimPrefix(trimmed, "/"), "/")
			base := path.Base(trimmed)
			if !strings.HasPrefix(slash, "/") && (strings.Contains(firstSeg, "$") || strings.Contains(firstSeg, subPlaceholder)) {
				if base == toolAccessFile || globMatchesName(base, toolAccessFile) {
					return true
				}
				continue
			}
			if dir := concreteDirPrefix(baseDir, exp); dir != "" {
				if dir == policyDir {
					return true
				}
				if within(dir, policy) && (recursive || base == toolAccessFile || globMatchesName(base, toolAccessFile) ||
					(filepath.Dir(policyDir) == dir && (base == policyDirBase || globMatchesName(base, policyDirBase)))) {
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
			if g.globTouchesPolicyFrom(baseDir, exp, policy, policyDir, recursive) {
				return true
			}
			continue
		}
		p := g.site.resolveLiteral(baseDir, exp)
		if p == "" || (g.lost && !path.IsAbs(exp)) {
			if path.Base(exp) == toolAccessFile {
				return true
			}
			continue
		}
		rp := realPath(p)
		if rp == policy || rp == policyDir || (recursive && within(rp, policy)) {
			return true
		}
	}
	return false
}

func globMatchesName(pattern, name string) bool {
	ok, err := path.Match(pattern, name)
	return err == nil && ok
}

func (g *guard) globTouchesPolicyFrom(cwd, exp, policy, policyDir string, recursive bool) bool {
	slash := strings.TrimRight(filepath.ToSlash(exp), "/")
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
		prefix = cwd
	} else {
		prefix = filepath.Join(cwd, filepath.FromSlash(strings.Join(parts[:splitAt], "/")))
	}
	baseDir := realPath(prefix)
	if !within(baseDir, policy) {
		return false
	}
	patSegs := parts[splitAt:]
	if baseDir == policyDir {
		return len(patSegs) == 0 || globMatchesName(patSegs[0], toolAccessFile)
	}
	rel, err := filepath.Rel(baseDir, policy)
	if err != nil {
		return false
	}
	relSegs := strings.Split(filepath.ToSlash(rel), "/")
	if matchPathSegments(patSegs, relSegs, recursive) {
		return true
	}
	// Also match globs naming policyDir itself (e.g. cp x ~/.config/waypoin*/).
	if len(relSegs) > 1 {
		return matchPathSegments(patSegs, relSegs[:len(relSegs)-1], false)
	}
	return false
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

// recordWritten remembers files redirected or written earlier in the same
// Bash command so patch/apply_patch fail closed when reading them.
func (g *guard) recordWritten(c *guardCmd, name string, args []string) {
	targets := append([]string(nil), c.Redirs...)
	if name != "" {
		targets = append(targets, writeTargets(name, args)...)
	}
	for _, raw := range targets {
		exps := g.expandPaths(raw, false)
		if len(exps) == 0 {
			exps = []string{raw}
		}
		for _, exp := range exps {
			if h, ok := g.site.expandHomePrefix(exp); ok {
				exp = h
			}
			if p := g.site.resolveLiteral(g.dir, exp); p != "" {
				if g.written == nil {
					g.written = map[string]bool{}
				}
				g.written[realPath(p)] = true
			}
		}
	}
}

// dirWriteTargets returns destination directories for commands that can write
// nested paths into a target directory (cp -r/-a, rsync, tar, unzip, cpio,
// pax, 7z, install) so ancestor directories of policyDir are refused without
// blocking source paths like `rsync -a ./ web1:/srv`.
func dirWriteTargets(name string, args []string) (targets []string, extractsToCwd bool) {
	switch name {
	case "cp":
		recursive := slices.ContainsFunc(args, func(a string) bool {
			return a == "--recursive" || a == "--archive" ||
				(strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a[1:], "rRa"))
		})
		if !recursive {
			return nil, false
		}
		return writeTargets(name, args), false
	case "rsync", "install":
		return writeTargets(name, args), false
	case "tar":
		sc := scanArgs(args, "Cf", "--directory", "--file")
		dirs := sc.values("-C", "--directory")
		return dirs, len(dirs) == 0
	case "unzip":
		sc := scanArgs(args, "d")
		dirs := sc.values("-d")
		return dirs, len(dirs) == 0
	case "7z", "7za", "7zz":
		var dirs []string
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "-o"); ok && v != "" {
				dirs = append(dirs, v)
			}
		}
		return dirs, len(dirs) == 0
	case "cpio", "pax":
		return nil, true
	}
	return nil, false
}

// argPathCandidates extracts potential filesystem paths from an argument,
// including --flag=PATH, of=PATH, and attached short flags like -C/path.
func argPathCandidates(a string) []string {
	out := []string{a}
	if _, v, ok := strings.Cut(a, "="); ok && v != "" {
		out = append(out, v)
	}
	if len(a) > 2 && a[0] == '-' && a[1] != '-' {
		rest := a[2:]
		if strings.HasPrefix(rest, "/") || strings.HasPrefix(rest, ".") || strings.HasPrefix(rest, "~") || strings.HasPrefix(rest, "$") {
			out = append(out, rest)
		}
	}
	return out
}

// sedWritesFile reports whether a sed invocation uses -i/--in-place or a w
// file-writing command.
func sedWritesFile(args []string) bool {
	sc := scanArgs(args, "ef", "--expression", "--file")
	for f := range sc.flags {
		if f == "-i" || strings.HasPrefix(f, "--in-place") {
			return true
		}
	}
	scripts := sc.values("-e", "--expression")
	if len(scripts) == 0 && len(sc.values("-f", "--file")) == 0 && len(sc.pos) > 0 {
		scripts = sc.pos[:1]
	}
	for _, s := range scripts {
		if strings.Contains(s, "w ") || strings.Contains(s, "W ") || strings.Contains(s, toolAccessFile) {
			return true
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
		touches, ok := g.patchFileTouchesPolicy(g.dir, in)
		if touches {
			return accessTamper(name + " < " + in)
		}
		if !ok {
			g.accessLost = true
		}
	}
	return nil
}

// accessGNUPatchHit checks GNU patch for edits targeting tool-access.json via
// working directory, -d, positional origfile/patchfile operands, -o/-r outputs,
// heredoc, piped input, or input diff file (-i / <). Unreadable or same-command
// written diff files fail closed via g.accessLost so crudeAccess inspects the
// full command.
func (g *guard) accessGNUPatchHit(c *guardCmd, args []string) *guardHit {
	policy := g.policyReal()
	if policy == "" {
		return nil
	}
	sc := scanArgs(args, "dipsFBVYZborD", "--directory", "--input", "--strip", "--output", "--reject-file")
	dirs := sc.values("-d", "--directory")
	baseDir := g.dir
	if len(dirs) == 0 {
		if within(realPath(g.dir), policy) {
			return accessTamper("patch in " + g.dir)
		}
	}
	for _, d := range dirs {
		if g.isPolicyTarget(d, true) {
			return accessTamper("patch -d " + d)
		}
		if p := g.site.resolveLiteral(baseDir, d); p != "" {
			baseDir = p
		}
	}
	for _, out := range sc.values("-o", "--output", "-r", "--reject-file") {
		if g.isPolicyTargetFrom(baseDir, out, false) || g.isPolicyTarget(out, false) {
			return accessTamper("patch " + out)
		}
	}
	// GNU patch accepts `patch [options] [origfile [patchfile]]`.
	if len(sc.pos) >= 1 {
		if g.isPolicyTargetFrom(baseDir, sc.pos[0], false) || g.isPolicyTarget(sc.pos[0], false) {
			return accessTamper("patch " + sc.pos[0])
		}
	}
	if c.PipeIn {
		g.accessLost = true
	}
	if c.Heredoc != "" && g.diffTextTouchesPolicy(c.Heredoc) {
		return accessTamper("patch " + toolAccessFile)
	}
	inputs := append(sc.values("-i", "--input"), c.Ins...)
	if len(sc.pos) >= 2 {
		inputs = append(inputs, sc.pos[1])
	}
	for _, in := range inputs {
		if in == "-" {
			g.accessLost = true
			continue
		}
		touches, ok := g.patchFileTouchesPolicy(g.dir, in)
		if !touches && baseDir != g.dir {
			t2, ok2 := g.patchFileTouchesPolicy(baseDir, in)
			touches = touches || t2
			ok = ok || ok2
		}
		if touches {
			return accessTamper("patch " + in)
		}
		if !ok {
			g.accessLost = true
		}
	}
	return nil
}

// patchFileTouchesPolicy inspects a diff file on disk for policy targets.
// readable is false when the file cannot be verified (missing, written earlier
// in the same command, non-regular, or oversized), so callers fail closed.
func (g *guard) patchFileTouchesPolicy(baseDir, raw string) (touches, readable bool) {
	if baseDir == "" {
		baseDir = g.dir
	}
	p := g.site.resolveLiteral(baseDir, raw)
	if p == "" {
		if exp, ok := g.site.expandHomePrefix(raw); ok {
			p = g.site.resolveLiteral(baseDir, exp)
		}
	}
	if p == "/dev/null" {
		return false, true
	}
	if p == "" || g.lost || g.written[realPath(p)] {
		return false, false
	}
	f, err := os.Open(p) // #nosec G304 -- read-only inspection of patch input file for diff target paths
	if err != nil {
		return false, false
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 1<<20 {
		return false, false
	}
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return false, false
	}
	return g.diffTextTouchesPolicy(string(b)), true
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
func (g *guard) accessHit(name string, args []string, stdin bool) *guardHit {
	if name == "wp" {
		if words, _ := commandWords(args); len(words) > 1 && findCommand(words[0]) == toolAccessCmd {
			if s := toolAccessCmd.sub(words[1]); s != nil && s.name != "show" && s.name != "check" {
				return accessTamper("wp " + firstWords(words, 3))
			}
		}
	}
	reads := accessReaders[name] || name == "find" && findIsReader(args) || name == "sed" && !sedWritesFile(args)
	if !reads {
		rec := isRecursiveOp(name, args)
		if name == "find" {
			hasRoot := len(args) > 0 && !strings.HasPrefix(args[0], "-") && args[0] != "(" && args[0] != "!"
			if !hasRoot && g.isPolicyTarget(".", true) {
				return accessTamper("find .")
			}
		}
		if name == "sed" {
			for _, a := range args {
				for _, w := range reCrudeWord.FindAllString(a, -1) {
					if g.isPolicyTarget(w, false) {
						return accessTamper(name + " " + w)
					}
				}
			}
		}
		for _, a := range args {
			for _, cand := range argPathCandidates(a) {
				if g.isPolicyTarget(cand, rec) {
					return accessTamper(name + " " + a)
				}
			}
		}
		destDirs, extractsToCwd := dirWriteTargets(name, args)
		for _, d := range destDirs {
			if g.isPolicyTarget(d, true) {
				return accessTamper(name + " " + d)
			}
		}
		if extractsToCwd && g.policyReal() != "" && within(realPath(g.dir), g.policyReal()) {
			return accessTamper(name + " in " + g.dir)
		}
	}
	what := strings.TrimSpace(name + " " + firstWords(args, 3))
	for _, id := range g.shellTools(name, args, stdin) {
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
func (g *guard) shellTools(name string, args []string, stdin bool) []string {
	var ids []string
	if g.reachesOut(name, args, stdin) {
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
