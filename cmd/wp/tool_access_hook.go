package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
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
	"time"

	"git.jmann.me/claude/waypoint/internal/core/toolaccess"
	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Which models may use which tools (WP-2808). The person's policy is judged on
// every tool call, in every session: one they started, one Waypoint did, and
// each sub-agent by its own model. The unattended guard (guard.go) is separate
// and comes after; WP_GUARD doesn't turn this off.
//
// It is a guardrail at the hook, not a same-UID kernel sandbox: a shell
// command is read the way the guard reads it, so what a script or program does
// inside isn't seen (for a hard boundary, keep keys off the machine or run in
// a Contained sandbox). The same goes for this machine's copy of the policy:
// plain writes to it or to harness hook configs are refused with a reason, and
// its SHA-256 checksum catches corruption or naive edits (triggering a server
// re-fetch, or failing closed while offline), though it is not a cryptographic
// signature against a hostile same-UID process.

// toolAccessFile is this machine's copy of the policy. It doesn't expire: with
// the server away the last answer stands, and before the first one Waypoint's
// defaults do.
const toolAccessFile = "tool-access.json"

// toolPolicyCopy is what the file holds. Sum is over the policy's own bytes,
// so versions of wp that know different fields agree on it.
type toolPolicyCopy struct {
	Sum    string          `json:"sum"`
	Policy json.RawMessage `json:"policy"`
	// StandIn is when the defaults were saved because the server gave no
	// answer. Such a copy is asked for again every toolPolicyRetry.
	StandIn *time.Time `json:"stand_in,omitempty"`
}

func toolPolicySum(raw json.RawMessage) string {
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return ""
	}
	sum := sha256.Sum256(b.Bytes())
	return hex.EncodeToString(sum[:])
}

// errToolPolicyStandIn is a copy that is only the defaults, due to be asked for.
var errToolPolicyStandIn = errors.New("it is only the defaults")

// loadToolPolicy reads this machine's copy of the policy. The error is
// os.ErrNotExist when there is none, errToolPolicyStandIn when it is time to
// ask the server for the real one, and another when it isn't as wp wrote it.
func (c *cli) loadToolPolicy() (toolaccess.Policy, error) {
	var p toolaccess.Policy
	b, err := os.ReadFile(filepath.Join(c.dir, toolAccessFile))
	if err != nil {
		return p, err
	}
	var file toolPolicyCopy
	if err := json.Unmarshal(b, &file); err != nil {
		return p, fmt.Errorf("it is not valid JSON: %w", err)
	}
	if file.Sum == "" || file.Sum != toolPolicySum(file.Policy) {
		return p, errors.New("something other than wp changed it")
	}
	if err := json.Unmarshal(file.Policy, &p); err != nil {
		return p, fmt.Errorf("it can't be read: %w", err)
	}
	if len(p.Tools) == 0 {
		return p, errors.New("it has no tools")
	}
	if file.StandIn != nil {
		if age := time.Since(*file.StandIn); age < 0 || age >= toolPolicyRetry {
			return p, errToolPolicyStandIn
		}
	}
	return p, nil
}

// toolPolicyWait is how long a call waits for the server when this machine's
// copy of the policy can't be used.
const toolPolicyWait = 3 * time.Second

// toolPolicyRetry is how often a call asks for the policy while this machine
// has only ever had the defaults.
const toolPolicyRetry = time.Minute

// restoreToolPolicy replaces a copy that is missing or damaged with the
// server's policy. With the server away, a missing one becomes the defaults
// until an answer brings the policy; a damaged one stays an error, so
// tightened tools don't reopen.
func (c *cli) restoreToolPolicy(bad error) (toolaccess.Policy, error) {
	if c.server() != "" && c.token() != "" {
		if raw, err := c.callTimeout(toolPolicyWait, "GET", toolAccessPath, nil); err == nil {
			var v toolaccess.View
			if json.Unmarshal(raw, &v) == nil && len(v.Tools) > 0 {
				c.syncToolPolicy(v)
				return v.Policy(), nil
			}
		}
	}
	if !errors.Is(bad, os.ErrNotExist) && !errors.Is(bad, errToolPolicyStandIn) {
		return toolaccess.Policy{}, bad
	}
	p := toolaccess.Resolve(toolaccess.Settings{})
	now := time.Now()
	c.writeToolPolicyFile(p, &now)
	return p, nil
}

// saveToolPolicy keeps the policy the server sent. Absent or null leaves the
// copy: an older server, or one that couldn't read it.
func (c *cli) saveToolPolicy(raw json.RawMessage) {
	var p toolaccess.Policy
	if len(raw) == 0 || json.Unmarshal(raw, &p) != nil {
		return
	}
	c.writeToolPolicy(p)
}

// syncToolPolicy keeps the policy that a View, the answer to `wp tool-access`,
// stands for.
func (c *cli) syncToolPolicy(v toolaccess.View) { c.writeToolPolicy(v.Policy()) }

func (c *cli) writeToolPolicy(p toolaccess.Policy) { c.writeToolPolicyFile(p, nil) }

func (c *cli) writeToolPolicyFile(p toolaccess.Policy, standIn *time.Time) {
	if c.dir == "" || len(p.Tools) == 0 {
		return
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return
	}
	next := toolPolicyCopy{Sum: toolPolicySum(raw), Policy: raw, StandIn: standIn}
	if b, err := os.ReadFile(filepath.Join(c.dir, toolAccessFile)); err == nil && standIn == nil {
		var cur toolPolicyCopy
		if json.Unmarshal(b, &cur) == nil && cur.StandIn == nil && cur.Sum == next.Sum && toolPolicySum(cur.Policy) == next.Sum {
			return
		}
	}
	_ = writeJSON(filepath.Join(c.dir, toolAccessFile), next)
}

// toolAccess judges one session's calls.
type toolAccess struct {
	policy    toolaccess.Policy
	policyErr error
	file      string // this machine's copy of it
	caller    func() (model, effort string)
	// unguarded: an unattended session in a harness where the guard doesn't
	// run, so the policy's autopilot switch is judged here.
	unguarded bool
}

func (c *cli) toolAccessFor(in hookEventInput) *toolAccess {
	a := &toolAccess{caller: sync.OnceValues(func() (string, string) { return c.callingModel(in) })}
	h := harness.ByName(in.Harness)
	if h != nil && h.Caps().ToolAccessOnly {
		a.unguarded = c.guardActive(in.SessionID)
	}
	if c.dir == "" {
		a.policy = toolaccess.Resolve(toolaccess.Settings{})
		return a
	}
	a.file = filepath.Join(c.dir, toolAccessFile)
	a.policy, a.policyErr = c.loadToolPolicy()
	return a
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
			m, e := read(cliName, in.SessionID, in.TranscriptPath)
			model, effort = withRecorded(model, effort, m, e)
		}
		return model, effort
	}
	// The session's transcript and state are the parent's: never read a
	// sub-agent's model from them.
	model, effort = normalizeObservedModel(in.Model), in.effortLevel()
	if cliName == "antigravity" {
		if model == "" || effort == "" {
			// Its sub-agents' calls come with their own transcript.
			m, e := harnessLatestModel(cliName, in.AgentID, in.TranscriptPath)
			model, effort = withRecorded(model, effort, m, e)
		}
		if model == "" {
			if l := c.subagentOf(in.AgentID); l != nil {
				model = resolveAntigravitySubagentModel("", l.Model, l.ParentModel, l.Parent)
			}
		}
		return model, effort
	}
	if model == "" {
		model = normalizeObservedModel(c.subagentModel(in))
	}
	return model, effort
}

// withRecorded fills in what a call didn't say about its model from what the
// harness recorded, m and e. Antigravity's calls can name the model without
// its effort ("gemini-4-neon") when its transcript has both. A record of
// another model says nothing about this call.
func withRecorded(model, effort, m, e string) (string, string) {
	if same, full := sameObservedModel(model, m); same || model == "" {
		return full, cmpStr(effort, e)
	}
	return model, effort
}

// use is a refusal if the caller may not use t.
func (a *toolAccess) use(t *toolaccess.ToolPolicy, what string) *guardHit {
	if t != nil && a.unguarded && t.Unattended && !t.Autopilot {
		h := hit(ruleAccess, "using "+t.ID+" in autopilot", what)
		h.text = fmt.Sprintf("Waypoint tool access: %s (`%s`) is turned off for unattended sessions. This is the person's setting, so don't look for another way to do it: "+
			"file `wp request run \"<the command>\" -d \"why\"` for a person to run it, or go on without it.", t.Label, cut(what, 120))
		return h
	}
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
		a.policy, a.policyErr = c.restoreToolPolicy(a.policyErr)
	}
	if a.policyErr != nil {
		h := hit(ruleAccess, "unreadable tool-access policy", a.file)
		h.text = fmt.Sprintf("Waypoint tool access: this machine's copy of the policy (`%s`) can't be trusted (%s) and Waypoint can't be reached for a new one, so tool calls are refused until it can. `wp tool-access show` in a terminal tries again.", toolAccessFile, a.policyErr)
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
			if p != "" && g.namesPolicy(p) {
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
			return g.crudeAccess(string(in.ToolInput), false)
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
			h = g.crudeAccess(ti.Command, true)
		}
		return h
	}
	return nil
}

const accessTamperWhy = "changing tool access"

func accessTamper(what string) *guardHit {
	h := hit(ruleAccess, accessTamperWhy, what)
	h.text = fmt.Sprintf("Waypoint tool access: only a person changes which models may use which tools (`%s`). They can in Waypoint under Settings → Tool access, or with `wp tool-access` in their own terminal.", cut(what, 120))
	return h
}

var (
	reCrudeWord = lazyre.New(`[A-Za-z0-9_./:@-]+`)
	// reCrudePath preserves ~, $, braces, and glob metacharacters so
	// crudeAccess catches ~/.claude/settings.json, $HOME/..., $WAYPOINT_CONFIG_DIR/...,
	// and settings.* in piped shells, apply_patch fallbacks, and inline code.
	reCrudePath = lazyre.New(`[A-Za-z0-9_./:@~$*?[\]{}-]+`)
)

func cleanCrudePath(tok string) string {
	for strings.HasPrefix(tok, "{") {
		tok = tok[1:]
	}
	for strings.HasSuffix(tok, "}") && strings.Count(tok, "{") < strings.Count(tok, "}") {
		tok = tok[:len(tok)-1]
	}
	if strings.Trim(tok, "{}[]") == "" {
		return ""
	}
	return tok
}

// proseFlags are the options of git, gh and wp whose value is only written down.
var proseFlags = map[string]bool{"-m": true, "--message": true, "-b": true, "--body": true, "-t": true, "--title": true, "-d": true}

// withoutProse is a shell command without the sentences it only searches for or
// writes down. One that also stands elsewhere in the command stays, and all do
// when a function, alias, eval, exec, or $_ could give the words another use.
func (g *guard) withoutProse(text string) string {
	if strings.Contains(text, "()") || strings.Contains(text, "function") || strings.Contains(text, "alias") ||
		strings.Contains(text, "exec") || strings.Contains(text, "eval") || strings.Contains(text, "$_") {
		return text
	}
	cmds := parseShell(text)
	for idx, c := range cmds {
		if len(c.Words) == 0 || len(c.Subs) > 0 || len(c.Redirs) > 0 || c.Heredoc != "" || c.Detached {
			continue
		}
		if idx+1 < len(cmds) && cmds[idx+1].PipeIn {
			continue
		}
		name := c.Words[0]
		for i, w := range c.Words[1:] {
			prose := name == "grep" || (name == "git" || name == "gh" || name == "wp") && proseFlags[c.Words[i]]
			if !prose || strings.ContainsAny(w, "$`") || strings.Count(text, w) != 1 || g.namesPolicy(w) {
				continue
			}
			if strings.Contains(w, " ") || (name == "grep" && !strings.HasPrefix(w, "-")) {
				text = strings.Replace(text, w, " ", 1)
			}
		}
	}
	return text
}

// crudeAccess judges every word of a command or inline code that can't be read
// as if it were one being run, stripping top-level prose only for shell lines.
// Because unparsed code may change directory (e.g. cd ~ / os.chdir), policy
// path checks run with g.lost = true.
func (g *guard) crudeAccess(text string, shell bool) *guardHit {
	savedLost := g.lost
	g.lost = true
	defer func() { g.lost = savedLost }()

	if shell {
		text = g.withoutProse(text)
	}

	// Scan path-like tokens (with ~, $, braces, globs intact) both before and
	// after splitting ":-" defaults so ${WAYPOINT_CONFIG_DIR:-/tmp}/... and
	// ${X:-~/.claude/settings.json} are both checked against namesPolicy.
	for _, src := range []string{text, strings.ReplaceAll(text, ":-", " ")} {
		for _, raw := range reCrudePath.FindAllString(src, -1) {
			if tok := cleanCrudePath(raw); tok != "" && g.namesPolicy(tok) {
				return accessTamper(tok)
			}
		}
	}

	text = strings.ReplaceAll(text, ":-", " ") // ${SSH:-ssh}
	words := reCrudeWord.FindAllString(text, -1)
	var checkedWP, hasWP bool
	hasAnyWPWord := func() bool {
		if !checkedWP {
			checkedWP = true
			hasWP = slices.ContainsFunc(words, func(w string) bool {
				return path.Base(w) == "wp" || g.isWPBinaryRaw(w, path.Base(w))
			})
		}
		return hasWP
	}
	prevRaw := g.rawCmd
	defer func() { g.rawCmd = prevRaw }()
	for i, w := range words {
		if g.namesPolicy(w) {
			return accessTamper(w)
		}
		rest := words[i+1 : min(len(words), i+20)]
		g.rawCmd = w
		if h := g.accessHit(path.Base(w), rest, false); h != nil {
			return h
		}
		if h := wpAccessTamper(words[i:min(len(words), i+20)]); h != nil && hasAnyWPWord() {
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
		if g.namesPolicy(r) {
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
	if harness.IsApplyPatch(name) {
		patch := ""
		literal := false
		switch {
		case len(args) > 0:
			patch = args[0]
		case c.Heredoc != "" && !c.RedirIn && !c.PipeIn:
			patch, literal = c.Heredoc, !c.HeredocExpands
		}
		paths := harness.ExtractPatchPaths(patch)
		if len(paths) == 0 || (!literal && strings.ContainsAny(patch, "$`\\")) {
			// Patch came from a pipe, input redirect, compound-group heredoc,
			// or shell-expanded text: fall back to crudeAccess over the full command.
			g.accessLost = true
		}
		for _, p := range paths {
			if g.namesPolicy(p) {
				return accessTamper(name + " " + p)
			}
		}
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
		return g.gitRuns(args, depth)
	case "parallel":
		g.accessLost = g.accessLost || pipeOrRedir
	}
	if isCodeInterpreter(name) {
		if (pipeOrRedir || c.Heredoc != "") && readsStdinAsCode(name, args) {
			g.accessLost = true // a script that isn't in the command as one
			if c.Heredoc != "" {
				if h := g.crudeAccess(c.Heredoc, false); h != nil {
					return h
				}
			}
		}
		if len(args) > 0 && strings.Contains(args[0], subPlaceholder) {
			g.accessLost = true
		}
		for _, code := range inlineCodeArgs(name, args) {
			if h := g.crudeAccess(code, false); h != nil {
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
			if i+1 < len(args) && !isStdinPath(args[i+1]) {
				hasScript = true
			}
			return
		case isStdinPath(a):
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
		sc := scanArgs(args, "c", "--config", "--ext", "--import-map", "--lock", "--env-file", "--location", "--seed", "--v8-flags", "--log-level")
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
		sc := scanArgs(args, "rRBEFdczf", "--file")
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
		// Multiple possible command names behave like conditional branches:
		// a cd/pushd/popd in one branch must not overwrite g.dir from another
		// branch where the command was not a directory change.
		dirBefore := g.dir
		for _, exp := range exps {
			words := strings.Fields(exp)
			if len(words) == 0 || strings.ContainsAny(words[0], "$`") {
				g.accessLost = true
				continue
			}
			prevRaw := g.rawCmd
			g.rawCmd = words[0]
			h := g.simple(&guardCmd{}, path.Base(words[0]), append(slices.Clone(words[1:]), args...), depth)
			g.rawCmd = prevRaw
			if h != nil {
				return h, true
			}
			if len(exps) > 1 && g.dir != dirBefore {
				g.lost = true
				g.dir = dirBefore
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

// globIndirectCommands are shells, interpreters and carriers:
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
	add("python", "python3", "node", "deno", "perl", "ruby", "php", "eval", "exec", "env", "xargs", "find")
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
		a = strings.TrimPrefix(a, "-c") // -calias.x=…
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
		if val != "" && !strings.HasPrefix(strings.ToLower(val), "unix://") {
			return g.accessHit("docker", []string{"--host", val}, false)
		}
	case "GIT_SSH", "GIT_SSH_COMMAND", "RSYNC_RSH":
		return g.connectsWith(val, 0)
	}
	return nil
}

var hookConfigSuffixes = []string{
	"/.claude/settings.json",
	"/.cursor/hooks.json",
	"/.codex/hooks.json",
	"/.gemini/settings.json",
	"/.gemini/config/hooks.json",
	"/opencode/plugins/waypoint.js",
}

var hookConfigDirSuffixes = []string{
	"/.claude",
	"/.cursor",
	"/.codex",
	"/.gemini",
	"/.gemini/config",
	"/.config/opencode",
	"/opencode/plugins",
}

func matchPolicyBase(pat, target string) bool {
	if pat == target {
		return true
	}
	if !strings.ContainsAny(pat, "*?[") {
		return false
	}
	// Reject generic wildcards like "*" or "*.json" so benign relative globs
	// after an unrelated dynamic `cd "$DIR"` are not blocked when no protected
	// directory was visited; targeted globs (e.g. "settings.*", "[s]ettings.json")
	// still match.
	trimmed := strings.Trim(pat, "*?")
	if trimmed == "" || strings.HasPrefix(trimmed, ".") {
		return false
	}
	ok, _ := path.Match(pat, target)
	return ok
}

func matchPathSuffixGlob(rooted, suf string) bool {
	if !strings.ContainsAny(rooted, "*?[") {
		return false
	}
	sufParts := strings.Split(strings.TrimPrefix(suf, "/"), "/")
	rootParts := strings.Split(strings.TrimPrefix(rooted, "/"), "/")
	if len(rootParts) < len(sufParts) {
		return false
	}
	tail := rootParts[len(rootParts)-len(sufParts):]
	for i := range sufParts {
		if ok, _ := path.Match(tail[i], sufParts[i]); !ok {
			return false
		}
	}
	return true
}

func namesUnknownPolicyPath(exp, policy string, hookFiles []string) bool {
	if rule, _ := protectedPathEnvVar(exp); rule != "" {
		return true
	}
	slash := filepath.ToSlash(strings.TrimRight(exp, "/"))
	if slash == "" {
		return false
	}
	rooted := "/" + strings.TrimPrefix(slash, "/")
	base := path.Base(slash)
	if policy != "" {
		if matchPolicyBase(base, toolAccessFile) {
			return true
		}
		policyDir := filepath.ToSlash(filepath.Dir(policy))
		policyDirBase := path.Base(policyDir)
		if policyDirBase != "" && policyDirBase != "." && policyDirBase != "/" {
			if strings.HasPrefix(policyDirBase, ".") {
				if matchPolicyBase(base, policyDirBase) {
					return true
				}
			} else if parent := path.Base(path.Dir(policyDir)); parent != "" && parent != "." && parent != "/" {
				suf := "/" + parent + "/" + policyDirBase
				if strings.HasSuffix(rooted, suf) || matchPathSuffixGlob(rooted, suf) {
					return true
				}
			}
		}
	}
	for _, hf := range hookFiles {
		if matchPolicyBase(base, path.Base(hf)) {
			return true
		}
	}
	for _, suf := range hookConfigSuffixes {
		if strings.HasSuffix(rooted, suf) || matchPathSuffixGlob(rooted, suf) {
			return true
		}
	}
	for _, suf := range hookConfigDirSuffixes {
		if strings.HasSuffix(rooted, suf) {
			return true
		}
	}
	return false
}

// notePolicyDir records whether concrete directory rp is a policy/hook
// directory (setting policyDirTouched).
func (g *guard) notePolicyDir(rp string) {
	if g.access == nil || rp == "" {
		return
	}
	policy := ""
	if g.access.file != "" {
		policy = realPath(g.access.file)
	}
	hookFiles := harnessHookConfigFiles()
	hookDirs := harnessHookConfigDirs(hookFiles, g.site.repo.root)
	if (policy != "" && rp == filepath.Dir(policy)) || slices.Contains(hookDirs, rp) {
		g.policyDirTouched = true
	}
}

// namesPolicy: raw, a path as the shell or a tool has it, is this machine's
// copy of the policy, the directory it is in, or a harness hook config file or
// its hook directory (editing or removing hook settings would disable tool
// access without running `wp hook ... --uninstall`).
func (g *guard) namesPolicy(raw string) bool {
	if g.access == nil || raw == "" {
		return false
	}
	policy := ""
	if g.access.file != "" {
		policy = realPath(g.access.file)
	}
	hookFiles := harnessHookConfigFiles()
	hookDirs := harnessHookConfigDirs(hookFiles, g.site.repo.root)
	matchesConcreteIn := func(baseDir, exp string) bool {
		p := g.site.resolveLiteral(baseDir, exp)
		if p == "" {
			return false
		}
		if policy != "" {
			policyDir := filepath.Dir(policy)
			if ok, _ := path.Match(p, policy); ok || p == policy {
				return true
			}
			if ok, _ := path.Match(p, policyDir); ok || p == policyDir {
				return true
			}
		}
		for _, hf := range hookFiles {
			if ok, _ := path.Match(p, hf); ok || p == hf {
				return true
			}
		}
		for _, hd := range hookDirs {
			if ok, _ := path.Match(p, hd); ok || p == hd {
				return true
			}
		}
		return false
	}
	matchesConcrete := func(exp string) bool {
		if matchesConcreteIn(g.dir, exp) {
			return true
		}
		if g.lost && !filepath.IsAbs(exp) {
			for _, vd := range g.visitedDirs {
				if vd != g.dir && matchesConcreteIn(vd, exp) {
					return true
				}
			}
		}
		return false
	}
	exps := g.expandPaths(raw, false)
	if len(exps) == 0 {
		exps = []string{raw}
	}
	skipStripAbs := slices.ContainsFunc(exps, startsWithUnknownPrefixSlash)
	for _, exp := range exps {
		if h, ok := g.site.expandHomePrefix(exp); ok {
			exp = h
		}
		dynamic := strings.Contains(exp, "$") || strings.Contains(exp, subPlaceholder)
		isAbs := filepath.IsAbs(exp)
		if !isAbs && g.policyDirTouched {
			// Once the command started in or navigated to a protected directory,
			// any relative target fails closed when cwd tracking is lost (popd,
			// cd -, env -C, dynamic cd) and protected basenames / "." / globs
			// stay refused even across conditional branches.
			clean := strings.TrimRight(filepath.ToSlash(exp), "/")
			if g.lost || clean == "." || clean == ".." || strings.ContainsAny(exp, "*?[") || namesUnknownPolicyPath(exp, policy, hookFiles) {
				return true
			}
		}
		if dynamic || (g.lost && !isAbs) {
			if namesUnknownPolicyPath(exp, policy, hookFiles) {
				return true
			}
			if dynamic {
				continue
			}
		}
		if matchesConcrete(exp) {
			return true
		}
	}
	if strings.Contains(raw, "$") || strings.Contains(raw, subPlaceholder) {
		for _, stripped := range g.expandPaths(raw, true) {
			if stripped == "" || (skipStripAbs && strings.HasPrefix(stripped, "/")) {
				continue
			}
			if h, ok := g.site.expandHomePrefix(stripped); ok {
				stripped = h
			}
			if matchesConcrete(stripped) {
				return true
			}
		}
	}
	return false
}

// harnessHookConfigFiles returns the resolved hook config file paths for all
// supported harnesses (e.g. ~/.claude/settings.json, ~/.cursor/hooks.json,
// ~/.config/opencode/plugins/waypoint.js), excluding project-local dirs and
// non-hook customization folders like skills or commands.
func harnessHookConfigFiles() []string {
	home, _ := harnessHomeFn()
	var out []string
	for _, a := range harness.All() {
		if cfg := a.ConfigPath(home, os.Getenv); cfg != "" {
			r := realPath(cfg)
			if !slices.Contains(out, r) {
				out = append(out, r)
			}
		}
	}
	return out
}

// harnessHookConfigDirs returns the protected harness directories holding
// hookFiles (e.g. ~/.claude, ~/.cursor, ~/.config/opencode/plugins,
// ~/.config/opencode), excluding broad directories like /, $HOME, ~/.config,
// temp dirs, or the current repository.
func harnessHookConfigDirs(hookFiles []string, repo string) []string {
	home, _ := harnessHomeFn()
	broad := map[string]bool{"": true, "/": true, ".": true}
	addBroad := func(p string) {
		if p != "" {
			broad[realPath(p)] = true
		}
	}
	addBroad(home)
	if home != "" {
		addBroad(filepath.Join(home, ".config"))
	}
	addBroad(os.TempDir())
	addBroad(os.Getenv("XDG_CONFIG_HOME"))
	addBroad(repo)

	var out []string
	add := func(d string) {
		if d != "" && !broad[d] && !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	for _, hf := range hookFiles {
		d := filepath.Dir(hf)
		add(d)
		if b := path.Base(d); b == "plugins" || b == "config" {
			add(filepath.Dir(d))
		}
	}
	return out
}

// accessReaders may name the policy or hook config files/dirs: they don't write
// them (cd/pushd change working directory; redirections are checked first and
// subsequent writes resolve through g.dir and monotonic g.policyDirTouched).
var accessReaders = map[string]bool{"cat": true, "less": true, "head": true, "tail": true, "jq": true, "grep": true, "rg": true, "ls": true,
	"stat": true, "wc": true, "diff": true, "cmp": true, "file": true, "echo": true, "printf": true, "wp": true,
	"sha256sum": true, "md5sum": true, "nl": true, "bat": true, "test": true, "[": true, "[[": true, "cd": true, "pushd": true}

// gitReadOnlySubcommands are git subcommands that never write arbitrary paths
// named in their arguments (unlike apply, archive -o, config -f, checkout, rm).
var gitReadOnlySubcommands = map[string]bool{
	"status": true, "diff": true, "log": true, "show": true, "blame": true, "grep": true,
	"rev-parse": true, "ls-files": true, "branch": true, "tag": true, "describe": true,
	"shortlog": true, "reflog": true, "cat-file": true, "for-each-ref": true,
}

// onlyReads: name with args changes no file it names.
func onlyReads(name string, args []string) bool {
	writes := func(flags ...string) bool {
		return slices.ContainsFunc(args, func(a string) bool {
			return slices.ContainsFunc(flags, func(f string) bool { return strings.HasPrefix(a, f) })
		})
	}
	switch name {
	case "sed":
		return !writes("-i", "--in-place")
	case "find":
		return !writes("-delete", "-exec", "-ok", "-fprint", "-fls")
	case "git":
		sub := gitSubcommand(args)
		return sub != "" && gitReadOnlySubcommands[sub] && !writes("-o", "--output")
	case "wp":
		return !writes("-o", "--o", "--output", "--out")
	}
	return accessReaders[name]
}

// gitSubcommand finds the git subcommand name, skipping leading global flags.
func gitSubcommand(args []string) string {
	valFlags := map[string]bool{
		"-C": true, "-c": true, "--git-dir": true, "--work-tree": true,
		"--namespace": true, "--super-prefix": true, "--config-env": true,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return ""
		}
		if strings.HasPrefix(a, "-") {
			if valFlags[a] {
				i++
			}
			continue
		}
		return a
	}
	return ""
}

type fileDigest struct {
	sum [32]byte
	ok  bool
}

func exeSHA256(p string) ([32]byte, bool) {
	f, err := os.Open(p)
	if err != nil {
		return [32]byte{}, false
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return [32]byte{}, false
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum, true
}

var ownExeInfo = sync.OnceValue(func() os.FileInfo {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	fi, err := os.Stat(exe)
	if err != nil {
		return nil
	}
	return fi
})

var ownExeDigest = sync.OnceValue(func() fileDigest {
	exe, err := os.Executable()
	if err != nil {
		return fileDigest{}
	}
	sum, ok := exeSHA256(exe)
	return fileDigest{sum: sum, ok: ok}
})

func isSameWPExe(p string) bool {
	own := ownExeInfo()
	if own == nil || p == "" {
		return false
	}
	fi, err := os.Stat(p)
	if err != nil {
		return false
	}
	if os.SameFile(own, fi) {
		return true
	}
	if !fi.Mode().IsRegular() || !own.Mode().IsRegular() || own.Size() <= 0 || fi.Size() != own.Size() {
		return false
	}
	want := ownExeDigest()
	if !want.ok {
		return false
	}
	got, ok := exeSHA256(p)
	return ok && got == want.sum
}

const maxGuardPathDirs = 32

func (g *guard) recordPathDirs(val string) {
	for _, seg := range strings.Split(val, ":") {
		if seg == "" || strings.Contains(seg, "$") || strings.Contains(seg, subPlaceholder) {
			continue
		}
		if p := g.site.resolve(g.dir, seg); p != "" && !slices.Contains(g.pathDirs, p) && len(g.pathDirs) < maxGuardPathDirs {
			g.pathDirs = append(g.pathDirs, p)
		}
	}
}

func (g *guard) lookupPathBin(name string) string {
	if name == "" || strings.Contains(name, "/") {
		return ""
	}
	checkDir := func(dir string) string {
		if dir == "" {
			return ""
		}
		cand := filepath.Join(dir, name)
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return cand
		}
		return ""
	}
	for _, d := range g.pathDirs {
		if p := checkDir(d); p != "" {
			return p
		}
	}
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if p := checkDir(d); p != "" {
			return p
		}
	}
	return ""
}

func (g *guard) isSameWPFile(p string) bool {
	if p == "" {
		return false
	}
	if isSameWPExe(p) {
		return true
	}
	wpPath := g.lookupPathBin("wp")
	if wpPath == "" {
		return false
	}
	fi, err := os.Stat(p)
	if err != nil {
		return false
	}
	wpFI, err := os.Stat(wpPath)
	if err != nil {
		return false
	}
	if os.SameFile(wpFI, fi) {
		return true
	}
	if !fi.Mode().IsRegular() || !wpFI.Mode().IsRegular() || wpFI.Size() <= 0 || fi.Size() != wpFI.Size() {
		return false
	}
	want, ok1 := exeSHA256(wpPath)
	if !ok1 {
		return false
	}
	got, ok2 := exeSHA256(p)
	return ok2 && got == want
}

// isWPBinary reports whether the current command invokes wp, either directly
// ("wp"), via a symlink/hardlink/copy of wp (by path or via PATH), or via a
// path created from wp earlier in the same shell command.
func (g *guard) isWPBinary(name string) bool {
	return g.isWPBinaryRaw(g.rawCmd, name)
}

func (g *guard) isWPBinaryRaw(raw, name string) bool {
	if name == "wp" {
		return true
	}
	if g.wpAliases[name] || (raw != "" && g.wpAliases[raw]) {
		return true
	}
	checkPath := func(p string) bool {
		rp := realPath(p)
		return path.Base(rp) == "wp" || g.wpAliases[rp] || g.isSameWPFile(rp)
	}
	if raw != "" && strings.Contains(raw, "/") {
		exps := g.expandPaths(raw, false)
		if len(exps) == 0 {
			exps = []string{raw}
		}
		for _, exp := range exps {
			if p := g.site.resolve(g.dir, exp); p != "" && checkPath(p) {
				return true
			}
			if g.lost && !filepath.IsAbs(exp) {
				for _, vd := range g.visitedDirs {
					if vd != g.dir {
						if p := g.site.resolve(vd, exp); p != "" && checkPath(p) {
							return true
						}
					}
				}
			}
		}
		return false
	}
	if p := g.lookupPathBin(name); p != "" && checkPath(p) {
		return true
	}
	return false
}

// expandAlias expands shell aliases defined earlier in the command (including
// POSIX trailing-whitespace alias chains), preserving pipes, redirects,
// heredocs, and substitutions from the invoking command.
func (g *guard) expandAlias(c *guardCmd, name string, args []string, depth int) (*guardHit, bool) {
	if name == "" || (g.rawCmd != "" && g.rawCmd != name) {
		return nil, false
	}
	val, ok := g.aliases[name]
	if !ok {
		return nil, false
	}
	var popped []struct{ k, v string }
	pop := func(k, v string) {
		delete(g.aliases, k)
		popped = append(popped, struct{ k, v string }{k, v})
	}
	pop(name, val)
	defer func() {
		if g.aliases == nil {
			return
		}
		for i := len(popped) - 1; i >= 0; i-- {
			g.aliases[popped[i].k] = popped[i].v
		}
	}()
	expanded := val
	remArgs, remOpen := args, g.open
	for range 16 {
		if len(expanded) == 0 || (expanded[len(expanded)-1] != ' ' && expanded[len(expanded)-1] != '\t') || len(remArgs) == 0 {
			break
		}
		nextVal, ok := g.aliases[remArgs[0]]
		if !ok {
			break
		}
		pop(remArgs[0], nextVal)
		expanded += nextVal
		remArgs = remArgs[1:]
		remOpen = sliceOpen(remOpen, 1)
	}
	cmds := parseShell(expanded)
	if len(cmds) > 0 {
		cmds[0].PipeIn = cmds[0].PipeIn || c.PipeIn
		last := cmds[len(cmds)-1]
		last.Words = append(last.Words, remArgs...)
		if len(remOpen) == len(remArgs) {
			for len(last.Open) < len(last.Words)-len(remArgs) {
				last.Open = append(last.Open, false)
			}
			last.Open = append(last.Open, remOpen...)
		}
		last.Redirs = append(last.Redirs, c.Redirs...)
		last.Appends = append(last.Appends, c.Appends...)
		last.NotOut = append(last.NotOut, c.NotOut...)
		last.Ins = append(last.Ins, c.Ins...)
		last.RedirIn = last.RedirIn || c.RedirIn
		if last.Heredoc == "" && c.Heredoc != "" {
			last.Heredoc = c.Heredoc
			last.HeredocExpands = c.HeredocExpands
		}
		last.Subs = append(last.Subs, c.Subs...)
	} else {
		cmds = []*guardCmd{{
			Words:          remArgs,
			Open:           slices.Clone(remOpen),
			PipeIn:         c.PipeIn,
			Redirs:         slices.Clone(c.Redirs),
			Appends:        slices.Clone(c.Appends),
			NotOut:         slices.Clone(c.NotOut),
			Ins:            slices.Clone(c.Ins),
			RedirIn:        c.RedirIn,
			Heredoc:        c.Heredoc,
			HeredocExpands: c.HeredocExpands,
			Subs:           slices.Clone(c.Subs),
		}}
	}
	return g.script(cmds, depth+1), true
}

func (g *guard) recordShellAliases(c *guardCmd, name string, args []string) {
	switch name {
	case "alias":
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			if k, v, ok := strings.Cut(a, "="); ok && k != "" {
				if g.aliases == nil {
					g.aliases = map[string]string{}
				}
				stored := v
				dynamic := strings.ContainsAny(v, "$`") || strings.Contains(v, subPlaceholder)
				if dynamic {
					if exps := g.expandPaths(v, false); len(exps) == 1 && !strings.ContainsAny(exps[0], "$`") && !strings.Contains(exps[0], subPlaceholder) {
						stored = exps[0]
						dynamic = false
					}
				}
				g.aliases[k] = stored
				if dynamic && g.access != nil {
					g.accessLost = true
				}
			} else if g.access != nil && (strings.ContainsAny(a, "$`") || strings.Contains(a, subPlaceholder)) {
				g.accessLost = true
			}
		}
	case "unalias":
		for _, a := range args {
			if a == "-a" {
				clear(g.aliases)
			} else if !strings.HasPrefix(a, "-") {
				delete(g.aliases, a)
			}
		}
	case "ln", "cp", "mv", "install", "cat", "dd", "rsync":
		g.recordWPAlias(c, name, args)
	}
}

func (g *guard) markWPAliasDest(dest string) {
	if dest == "" {
		return
	}
	if g.wpAliases == nil {
		g.wpAliases = map[string]bool{}
	}
	exps := g.expandPaths(dest, false)
	if len(exps) == 0 {
		exps = []string{dest}
	}
	for _, exp := range exps {
		if exp == "" {
			continue
		}
		g.wpAliases[exp] = true
		if base := path.Base(exp); base != "" && base != "." && base != "/" {
			g.wpAliases[base] = true
		}
		if p := g.site.resolve(g.dir, exp); p != "" {
			g.wpAliases[p] = true
		}
	}
}

// recordWPAlias tracks destinations created by ln/cp/mv/install/cat/dd/rsync
// when a source operand names wp, a link/copy of wp, or a $(which wp) substitution.
func (g *guard) recordWPAlias(c *guardCmd, name string, args []string) {
	subMentionsWP := false
	for _, sub := range c.Subs {
		for _, sc := range sub {
			if slices.ContainsFunc(sc.Words, func(w string) bool { return path.Base(w) == "wp" }) {
				subMentionsWP = true
			}
		}
	}
	isWPSrc := func(src string) bool {
		if src == "" {
			return false
		}
		if path.Base(src) == "wp" || g.wpAliases[src] || g.wpAliases[path.Base(src)] {
			return true
		}
		if subMentionsWP && strings.Contains(src, subPlaceholder) {
			return true
		}
		for _, exp := range g.expandPaths(src, false) {
			if path.Base(exp) == "wp" || g.wpAliases[exp] || g.wpAliases[path.Base(exp)] {
				return true
			}
			if strings.Contains(exp, "/") {
				if p := g.site.resolve(g.dir, exp); p != "" && (path.Base(p) == "wp" || g.wpAliases[p] || g.isSameWPFile(p)) {
					return true
				}
			}
		}
		return false
	}

	switch name {
	case "cat":
		if len(c.Redirs) == 0 {
			return
		}
		var srcs []string
		for _, a := range args {
			if !strings.HasPrefix(a, "-") {
				srcs = append(srcs, a)
			}
		}
		srcs = append(srcs, c.Ins...)
		if slices.ContainsFunc(srcs, isWPSrc) {
			for _, r := range c.Redirs {
				g.markWPAliasDest(r)
			}
		}
		return
	case "dd":
		var inFile, outFile string
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "if="); ok {
				inFile = v
			} else if v, ok := strings.CutPrefix(a, "of="); ok {
				outFile = v
			}
		}
		if isWPSrc(inFile) && outFile != "" {
			g.markWPAliasDest(outFile)
		}
		return
	}

	var pos []string
	var targetDir string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if v, ok := strings.CutPrefix(a, "--target-directory="); ok {
			targetDir = v
			continue
		}
		if a == "-t" || a == "--target-directory" {
			if i+1 < len(args) {
				i++
				targetDir = args[i]
			}
			continue
		}
		if strings.HasPrefix(a, "-t") && len(a) > 2 {
			targetDir = a[2:]
			continue
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			if a == "-S" || a == "--suffix" || a == "-m" || a == "-o" || a == "-g" || a == "--backup-dir" {
				i++
			}
			continue
		}
		pos = append(pos, a)
	}
	if targetDir != "" {
		for _, src := range pos {
			if isWPSrc(src) {
				g.markWPAliasDest(filepath.Join(targetDir, path.Base(src)))
			}
		}
		return
	}
	if len(pos) < 2 {
		return
	}
	srcs, dest := pos[:len(pos)-1], pos[len(pos)-1]
	var wpSrcs []string
	for _, src := range srcs {
		if isWPSrc(src) {
			wpSrcs = append(wpSrcs, src)
		}
	}
	if len(wpSrcs) == 0 {
		return
	}
	destIsDir := strings.HasSuffix(dest, "/")
	if !destIsDir {
		if p := g.site.resolve(g.dir, dest); p != "" {
			if fi, err := os.Stat(p); err == nil && fi.IsDir() {
				destIsDir = true
			}
		}
	}
	if destIsDir {
		for _, src := range wpSrcs {
			g.markWPAliasDest(filepath.Join(dest, path.Base(src)))
		}
		return
	}
	g.markWPAliasDest(dest)
}

func wpHasCheckFlag(args []string) bool {
	wpWords, _ := commandWords(args)
	return len(wpWords) > 0 && findCommand(wpWords[0]) == shipCmd && len(wpFlagValues(wpWords[1:], shipValuedFlags, "check")) > 0
}

func isDynamicWord(w string) bool {
	return strings.ContainsAny(w, "$`") || strings.Contains(w, subPlaceholder)
}

func (g *guard) expandWPArgs(args []string) (expanded []string, hasDynamic bool) {
	for _, a := range args {
		if !isDynamicWord(a) {
			expanded = append(expanded, a)
			continue
		}
		exps := g.expandPaths(a, false)
		if len(exps) == 0 {
			hasDynamic = true
			expanded = append(expanded, a)
			continue
		}
		allConcrete := true
		for _, exp := range exps {
			if isDynamicWord(exp) {
				allConcrete = false
				hasDynamic = true
			}
		}
		if allConcrete && len(exps) == 1 {
			if fields := strings.Fields(exps[0]); len(fields) > 0 {
				expanded = append(expanded, fields...)
			} else {
				expanded = append(expanded, exps[0])
			}
		} else {
			expanded = append(expanded, exps...)
		}
	}
	return expanded, hasDynamic
}

func (g *guard) wpHitExpanded(args []string) *guardHit {
	if h := wpHit(args); h != nil {
		return h
	}
	if !slices.ContainsFunc(args, isDynamicWord) {
		return nil
	}
	expanded, _ := g.expandWPArgs(args)
	if h := wpHit(expanded); h != nil {
		return h
	}
	words, _ := commandWords(args)
	if len(words) == 0 {
		return nil
	}
	for _, w0 := range g.expandPaths(words[0], false) {
		fields := strings.Fields(w0)
		if len(fields) == 0 {
			continue
		}
		if findCommand(fields[0]) == hookCmd {
			rest := append(fields[1:], words[1:]...)
			for _, a := range rest {
				if isDynamicWord(a) {
					exps := g.expandPaths(a, false)
					for _, ea := range exps {
						if isDynamicWord(ea) {
							return hit(ruleGuard, stateWhy, "wp hook", a)
						}
						if s := hookCmd.sub(ea); s != nil && s.hidden {
							return hit(ruleGuard, stateWhy, "wp hook", ea)
						}
						if setsBoolFlag(ea, "uninstall") {
							return hit(ruleGuard, "removing Waypoint's hooks, which include the guard", "wp hook", ea)
						}
					}
				}
			}
		}
	}
	return nil
}

func wpAccessTamper(args []string) *guardHit {
	words, _ := commandWords(args)
	if len(words) > 1 && findCommand(words[0]) == toolAccessCmd {
		if s := toolAccessCmd.sub(words[1]); s != nil && s.name != "show" && s.name != "check" {
			return accessTamper("wp " + firstWords(words, 3))
		}
	} else if len(words) > 1 && findCommand(words[0]) == hookCmd && slices.ContainsFunc(words[1:], func(a string) bool { return setsBoolFlag(a, "uninstall") }) {
		// Without the hooks nothing applies the policy.
		return accessTamper("wp " + firstWords(words, 3))
	}
	return nil
}

func (g *guard) wpAccessTamperHit(name string, args []string) *guardHit {
	if h := wpAccessTamper(args); h != nil && g.isWPBinary(name) {
		return h
	}
	if !slices.ContainsFunc(args, isDynamicWord) {
		return nil
	}
	expanded, _ := g.expandWPArgs(args)
	if h := wpAccessTamper(expanded); h != nil && g.isWPBinary(name) {
		return h
	}
	words, _ := commandWords(args)
	if len(words) == 0 {
		return nil
	}
	var checkedWP, isWP bool
	confirmWP := func() bool {
		if !checkedWP {
			checkedWP = true
			isWP = g.isWPBinary(name)
		}
		return isWP
	}
	w0Exps := g.expandPaths(words[0], false)
	if len(w0Exps) == 0 {
		w0Exps = []string{words[0]}
	}
	for _, w0 := range w0Exps {
		if isDynamicWord(w0) {
			// Unknown wp subcommand (e.g. `f() { wp "$@"; }` or `wp $(...)`):
			// let crudeAccess inspect the whole command for tampering.
			if confirmWP() {
				g.accessLost = true
			}
			continue
		}
		fields := strings.Fields(w0)
		if len(fields) == 0 {
			continue
		}
		rest := append(fields[1:], words[1:]...)
		switch findCommand(fields[0]) {
		case toolAccessCmd:
			if len(rest) == 0 {
				continue
			}
			w1Exps := g.expandPaths(rest[0], false)
			if len(w1Exps) == 0 {
				w1Exps = []string{rest[0]}
			}
			for _, w1 := range w1Exps {
				if isDynamicWord(w1) {
					if confirmWP() {
						return accessTamper("wp tool-access " + rest[0])
					}
					continue
				}
				if s := toolAccessCmd.sub(w1); s != nil && s.name != "show" && s.name != "check" {
					if confirmWP() {
						return accessTamper("wp tool-access " + w1)
					}
				}
			}
		case hookCmd:
			for _, a := range rest {
				if !isDynamicWord(a) {
					continue
				}
				exps := g.expandPaths(a, false)
				if len(exps) == 0 {
					exps = []string{a}
				}
				for _, ea := range exps {
					if isDynamicWord(ea) || setsBoolFlag(ea, "uninstall") {
						if confirmWP() {
							return accessTamper("wp hook " + a)
						}
					}
				}
			}
		}
	}
	return nil
}

// accessHit judges running name with args.
func (g *guard) accessHit(name string, args []string, stdin bool) *guardHit {
	if h := g.wpAccessTamperHit(name, args); h != nil {
		return h
	}
	if !onlyReads(name, args) {
		for _, a := range args {
			_, val, _ := strings.Cut(a, "=")
			if g.namesPolicy(a) || g.namesPolicy(val) || len(a) > 2 && a[0] == '-' && g.namesPolicy(a[2:]) {
				return accessTamper(name + " " + a)
			}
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
