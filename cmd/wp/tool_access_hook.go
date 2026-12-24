package main

import (
	"encoding/json"
	"fmt"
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

func (c *cli) toolPolicy() toolaccess.Policy {
	var p toolaccess.Policy
	if c.dir != "" && readJSON(filepath.Join(c.dir, toolAccessFile), &p) == nil && len(p.Tools) > 0 {
		return p
	}
	return toolaccess.Resolve(toolaccess.Settings{})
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
	policy toolaccess.Policy
	file   string // this machine's copy of it
	caller func() (model, effort string)
}

func (c *cli) toolAccessFor(in hookEventInput) *toolAccess {
	file := ""
	if c.dir != "" {
		file = filepath.Join(c.dir, toolAccessFile)
	}
	return &toolAccess{policy: c.toolPolicy(), file: file, caller: sync.OnceValues(func() (string, string) { return c.callingModel(in) })}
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
	return slices.ContainsFunc(a.policy.ByName(name), (*toolaccess.ToolPolicy).Limited)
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
	for _, t := range a.policy.ByName(in.ToolName) {
		if h := a.use(t, in.ToolName); h != nil {
			return h
		}
	}
	switch in.ToolName {
	case harness.ToolWrite, harness.ToolEdit, harness.ToolMultiEdit:
		var ti struct {
			FilePath  string   `json:"file_path"`
			FilePaths []string `json:"file_paths"`
		}
		_ = json.Unmarshal(in.ToolInput, &ti)
		for _, p := range append(ti.FilePaths, ti.FilePath) {
			if c.dir != "" && path.Base(p) == toolAccessFile && sameFilePath(filepath.Dir(p), c.dir) {
				return accessTamper(p)
			}
		}
	case harness.ToolBash, harness.ToolMonitor:
		var ti struct {
			Command string `json:"command"`
		}
		err := json.Unmarshal(in.ToolInput, &ti)
		g := c.newGuard(in)
		g.access = a
		if err != nil {
			return g.crudeAccess(string(in.ToolInput))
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

func sameFilePath(a, b string) bool { return realPath(a) == realPath(b) }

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
		if g.isPolicyFile(r) {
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
	case "parallel":
		g.accessLost = g.accessLost || stdin
	}
	if shellNames[name] && (stdin && readsStdinAsCode(name, args) || len(args) > 0 && strings.Contains(args[0], subPlaceholder)) {
		g.accessLost = true // a script that isn't in the command as one
	}
	if k, ok := carriers[name]; ok {
		return g.carried(k, args, depth)
	}
	return nil
}

// accessNamed judges a command whose name the shell makes up: S=ssh; $S host.
// done: name is no name to judge as it stands. One that can't be worked out
// has the whole command judged by its words.
func (g *guard) accessNamed(name string, args []string, depth int) (h *guardHit, done bool) {
	switch {
	case name == "[" || name == "[[" || len(name) == 1:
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
		for _, known := range []string{"ssh", "scp", "sftp", "rsync", "mosh", "kubectl", "sudo", "curl", "wget"} {
			if ok, _ := path.Match(name, known); ok && strings.Trim(name, "*") != "" {
				if h := g.accessHit(known, args); h != nil {
					return h, true
				}
			}
		}
	}
	return nil, false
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

// connectsWith judges the command git or rsync connects with. ssh with only
// options is how they do that; ssh to a machine named there is a command run.
func (g *guard) connectsWith(script string, depth int) *guardHit {
	cmds := parseShell(script)
	if len(cmds) == 1 && len(cmds[0].Subs) == 0 && len(cmds[0].Words) > 0 && path.Base(cmds[0].Words[0]) == "ssh" {
		if at, _, _ := sshDestination(cmds[0].Words[1:]); at < 0 {
			return nil
		}
	}
	return g.child(cmds, depth+1)
}

// accessAssign judges NAME=value: some variables make a program reach out.
func (g *guard) accessAssign(name, val string) *guardHit {
	switch name {
	case "DOCKER_HOST":
		if val != "" && !strings.HasPrefix(val, "unix://") {
			return g.accessHit("docker", []string{"--host", val})
		}
	case "GIT_SSH_COMMAND", "RSYNC_RSH":
		return g.connectsWith(val, 0)
	}
	return nil
}

// isPolicyFile: raw is, or can't be told not to be, this machine's copy of
// the policy.
func (g *guard) isPolicyFile(raw string) bool {
	if path.Base(raw) != toolAccessFile || g.access.file == "" {
		return false
	}
	p := g.resolve(g.dir, raw)
	return p == "" || g.lost && !path.IsAbs(raw) || p == realPath(g.access.file)
}

// accessReaders may name the policy file: they don't write it.
var accessReaders = map[string]bool{"cat": true, "less": true, "head": true, "tail": true, "jq": true, "grep": true, "rg": true, "ls": true,
	"stat": true, "wc": true, "diff": true, "cmp": true, "file": true, "git": true, "find": true, "echo": true, "printf": true, "wp": true,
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
	reads := accessReaders[name] || name == "sed" && !slices.ContainsFunc(args, func(a string) bool {
		return strings.HasPrefix(a, "--in-place") || strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "i")
	})
	if !reads {
		for _, a := range args {
			if g.isPolicyFile(strings.TrimPrefix(a, "of=")) {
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
	switch {
	case rootHit(name, args) != nil:
		ids = append(ids, toolaccess.Root)
	case g.installHit(name, args) != nil:
		ids = append(ids, toolaccess.Install)
	case g.downloadHit(name, args) != nil:
		ids = append(ids, toolaccess.Web)
	}
	return ids
}
