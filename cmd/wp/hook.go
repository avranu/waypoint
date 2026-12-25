package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
)

const (
	hookCommand       = "hook claude-report"
	hookResume        = "hook claude-resume"
	hookEvent         = "hook claude-event"
	hookNudge         = "hook claude-nudge"
	hookGate          = "hook claude-gate"
	hookBurn          = "hook claude-burn"
	hookGuard         = "hook claude-guard"
	hookPause         = "hook claude-pause"
	hookSlash         = "hook claude-slash"
	hookProtectedDiff = "hook run --harness claude --kind protected-diff"
)

// hookSlashTimeout is the slash hook's timeout: /wp exe waits up to exeWait
// for its command.
const hookSlashTimeout = 300

// The PreToolUse hooks' timeouts in seconds. Claude Code fails open when one
// is cancelled: the tool runs, no guard check, no note. The nudge is advisory
// so it stays short; the guard and the gate are refusals, so they wait longer
// rather than leave a gap (WP-1398). The nudge's own refusals (grok-cut-short,
// pgrep-self, worktree-place, task-wait) are emitted by the guard for that
// reason (WP-1411). hookLate measures a run against these. The gate's is long
// because it holds an Agent call while Claude Code's agent limit is reached:
// the longest wait (gateQueueBound) plus a minute (WP-1443).
const (
	hookNudgeTimeout = 2
	hookGateTimeout  = 300
	hookGuardTimeout = 10
)

// hookSessionStartTimeout is the SessionStart hook's timeout in seconds.
const hookSessionStartTimeout = 10

// hookSubagentStartTimeout is how long a sub-agent's start waits for its
// instructions (ADR146) before it starts without them.
const hookSubagentStartTimeout = 5

// hookOpts are the settings of a hook entry beyond its command.
type hookOpts struct {
	matcher string
	async   bool
	timeout int
}

// claudeHook is a hook wp installs.
type claudeHook struct {
	event, command string
	opts           hookOpts
	prompts        bool
}

// claudeHooks are the hooks wp installs. The first three report usage to the
// task taken and pause its clock; the rest tell Waypoint about the session
// (WP-D16): async wherever the event allows, so the agent never waits on
// Waypoint. SessionStart and Stop answer the agent, so they run in the
// foreground with a short timeout and fail open; SessionEnd has Claude
// Code's 1.5 s to finish.
var claudeHooks = []claudeHook{
	{event: "Stop", command: hookCommand},
	{event: "SessionEnd", command: hookCommand},
	{event: "UserPromptSubmit", command: hookResume},
	{event: "SessionStart", command: hookEvent, opts: hookOpts{timeout: hookSessionStartTimeout}},
	{event: "UserPromptSubmit", command: hookEvent, opts: hookOpts{timeout: 20}, prompts: true},
	{event: "UserPromptSubmit", command: hookSlash, opts: hookOpts{timeout: hookSlashTimeout}},
	{event: "Notification", command: hookEvent, opts: hookOpts{async: true}},
	{event: "PermissionDenied", command: hookEvent, opts: hookOpts{async: true}},
	{event: "PreToolUse", command: hookEvent, opts: hookOpts{matcher: "AskUserQuestion", async: true}},
	{event: "PostToolUse", command: hookEvent, opts: hookOpts{matcher: "AskUserQuestion|Bash|Read|Agent|Task", async: true}},
	{event: "Stop", command: hookEvent, opts: hookOpts{timeout: 20}},
	{event: "SubagentStart", command: hookEvent, opts: hookOpts{timeout: hookSubagentStartTimeout}},
	{event: "SubagentStop", command: hookEvent, opts: hookOpts{async: true}, prompts: true},
	{event: "SessionEnd", command: hookEvent, opts: hookOpts{timeout: 2}},
	{event: "PostCompact", command: hookEvent, opts: hookOpts{async: true}},
	{event: "ConfigChange", command: hookEvent, opts: hookOpts{async: true}},
	{event: "InstructionsLoaded", command: hookEvent, opts: hookOpts{async: true}},
	{event: "PostModelSwitch", command: hookEvent, opts: hookOpts{async: true}},
	{event: "PreToolUse", command: hookNudge, opts: hookOpts{matcher: "Bash|Read|Monitor", timeout: hookNudgeTimeout}},
	{event: "PreToolUse", command: hookGate, opts: hookOpts{matcher: "Agent|Task", timeout: hookGateTimeout}},
	{event: "PreToolUse", command: hookGuard, opts: hookOpts{matcher: "Bash|Write|Edit|MultiEdit|NotebookEdit", timeout: hookGuardTimeout}},
	{event: "PostToolUse", command: hookBurn, opts: hookOpts{timeout: 20}},
	{event: "PostToolUse", command: hookPause, opts: hookOpts{async: true}},
	{event: "PostToolUse", command: hookWait, opts: hookOpts{matcher: "Bash", timeout: hookWaitTimeout}},
	{event: "PostToolUse", command: hookProtectedDiff, opts: hookOpts{matcher: "Bash|Write|Edit|MultiEdit|NotebookEdit", timeout: 5}},
	{event: "Stop", command: hookProtectedDiff, opts: hookOpts{timeout: 5}},
}

// hookMarker and hookRunClaudeMarker find our entries when removing or
// scanning them, whichever of the Claude hooks.
const (
	hookMarker          = "hook claude-"
	hookRunClaudeMarker = "hook run --harness claude"
)

func isOurClaudeHookCommand(cmd string) bool {
	return strings.Contains(cmd, hookMarker) || strings.Contains(cmd, hookRunClaudeMarker)
}

var hookCmd = &command{
	name: "hook", group: "Hooks", args: "claude|antigravity|gemini|codex|all [--uninstall]",
	summary:  "install coding-agent hooks for Waypoint",
	examples: []string{"wp hook claude", "wp hook antigravity", "wp hook gemini", "wp hook codex", "wp hook all", "wp hook antigravity --uninstall"},
}

func init() {
	hookCmd.subs = []*command{
		{name: "claude", args: "[--uninstall] [--no-prompts]", summary: "install Claude Code hooks for sessions, requests and usage",
			about: `Adds hooks to ~/.claude/settings.json (a backup is kept) and upgrades an
older install; wp setup does this too. The hooks report each session to
Waypoint (start, prompts, notifications, final message, end), report token
usage to the task taken with wp next and pause its clock while the agent
waits, turn refused tool calls and questions into requests, and add short
guidance: better-tool hints, limits on Agent calls, and refusals of risky
calls in unattended sessions. They never fail a session, and transcripts are read
only for token counts, message times and model names, and for the report of an
adversarial-review subagent, kept in its task's work log (WP-1089).

--no-prompts leaves prompt text out of the reports: what a person typed, a
review's prompt, and the description of a review. No digest of a prompt is
sent either. To tell what Waypoint typed into a session from what a person
typed, the hook asks the server which texts it typed are still pending
(their SHA-256 digests), compares them on this machine, and reports only
the id of the one it matched, or that none did. What still goes is the
session's title (Claude Code's name for it, which may be drawn from the
first prompt), the event's time and kind, the marks of prompts Claude Code
itself submits (a background task reporting back), and the rest of each
report. Without a server answer a prompt reads as a person's. --uninstall removes every Waypoint hook.`,
			examples: []string{"wp hook claude", "wp hook claude --uninstall"}, run: hookClaude},
		{name: "claude-event", hidden: true, summary: "the session hooks (run by Claude Code)",
			run: func(c *cli, args []string) error {
				fs := c.flags()
				noPrompts := fs.Bool("no-prompts", false, "")
				if _, err := c.parse(fs, args); err != nil {
					return nil
				}
				hookClaudeEvent(c, os.Stdin, c.out, *noPrompts)
				c.refreshHooks()
				return nil
			}},
		{name: "claude-push", hidden: true, summary: "pushes an ended session's commits (its SessionEnd hook starts it, WP-843)",
			run: hookClaudePush},
		{name: "claude-nudge", hidden: true, summary: "the Bash and Read nudges (run by Claude Code): names the better tool in one line; lets a Read of the project's pictures through unasked",
			run: func(c *cli, args []string) error {
				hookClaudeNudge(c, os.Stdin, c.out)
				return nil
			}},
		{name: "claude-burn", hidden: true, summary: "the burn meter (run by Claude Code): silent unless the session tree burns irregularly fast (over $100/h)",
			run: func(c *cli, args []string) error {
				hookClaudeBurn(c, os.Stdin, c.out)
				return nil
			}},
		{name: "claude-gate", hidden: true, summary: "the Agent-call gate (run by Claude Code): forks and model",
			run: func(c *cli, args []string) error {
				hookClaudeGate(c, os.Stdin, c.out)
				return nil
			}},
		{name: "claude-guard", hidden: true, summary: "the unattended-session guard (run by Claude Code): refuses installs, other machines, host changes and writes to other repos",
			run: func(c *cli, args []string) error {
				hookClaudeGuard(c, os.Stdin, c.out)
				return nil
			}},
		{name: "claude-slash", hidden: true, summary: "the session commands (run by Claude Code): /wp help, btw and exe",
			run: func(c *cli, args []string) error {
				hookClaudeSlash(c, os.Stdin, c.out)
				return nil
			}},
		{name: "claude-wait", hidden: true, summary: "the wait hook (run by Claude Code): after a slow Bash call, names the work to do meanwhile",
			run: func(c *cli, args []string) error {
				hookClaudeWait(c, os.Stdin, c.out)
				return nil
			}},
		{name: "claude-pause", hidden: true, summary: "the pause pull (run by Claude Code): keeps a local copy of the person's session pause",
			run: func(c *cli, args []string) error {
				hookClaudePause(c, os.Stdin, slices.Contains(args, "--now"))
				return nil
			}},
		{name: "claude-report", hidden: true, summary: "the hook itself (run by Claude Code)",
			run: func(c *cli, args []string) error {
				hookClaudeReport(c, os.Stdin)
				c.refreshHooks()
				return nil
			}},
		{name: "claude-resume", hidden: true, summary: "the prompt hook (run by Claude Code): restarts the task's clock",
			run: func(c *cli, args []string) error {
				hookClaudeResume(c, os.Stdin, c.out)
				c.refreshHooks()
				return nil
			}},
		{name: "antigravity", aliases: []string{"agy", "t3", "t3code"}, args: "[--uninstall] [--no-prompts]",
			summary: "install Antigravity (Gemini / T3 Code) hooks in ~/.gemini/config/hooks.json",
			about: `Adds a "waypoint" hook group to ~/.gemini/config/hooks.json (preserving
your other hooks, with a backup) and upgrades an older install; wp setup
does this too. Hooks report sessions, deliver instructions and review
continuations, enforce unattended guards and read-only runner jobs, queue
nudges/wait hints for PreInvocation, handle /wp commands, report task usage,
and detach transcript syncing on Stop.`,
			examples: []string{"wp hook antigravity", "wp hook antigravity --uninstall"},
			run:      func(c *cli, args []string) error { return hookInstallHarnessCmd(c, "antigravity", args) }},
		{name: "gemini", aliases: []string{"gemini-cli"}, args: "[--uninstall] [--no-prompts]",
			summary: "install Gemini CLI hooks in ~/.gemini/settings.json",
			about: `Adds Waypoint hooks to ~/.gemini/settings.json (preserving your other
settings and hooks, with a backup) and upgrades an older install.`,
			examples: []string{"wp hook gemini", "wp hook gemini --uninstall"},
			run:      func(c *cli, args []string) error { return hookInstallHarnessCmd(c, "gemini-cli", args) }},
		{name: "codex", aliases: []string{"openai-codex"}, args: "[--uninstall] [--no-prompts]",
			summary: "install Codex hooks in ~/.codex/hooks.json",
			about: `Adds Waypoint hooks to ~/.codex/hooks.json (or $CODEX_HOME/hooks.json,
preserving your other hooks, with a backup). Codex requires you to approve
newly installed or updated hooks with /hooks before they run, so wp does not
rewrite Codex hooks automatically in the background.`,
			examples: []string{"wp hook codex", "wp hook codex --uninstall"},
			run:      func(c *cli, args []string) error { return hookInstallHarnessCmd(c, "codex", args) }},
		{name: "all", args: "[--uninstall] [--no-prompts]",
			summary:  "install (or uninstall) hooks for every coding-agent harness found on this machine",
			examples: []string{"wp hook all", "wp hook all --uninstall"},
			run:      hookAllCmd},
		{name: "run", hidden: true, summary: "unified hook runner (run by coding-agent harnesses)",
			run: hookRunCmd},
		{name: "model-switch", hidden: true, summary: "send an inferred PostModelSwitch for a non-Claude harness (WP-2283)",
			run: func(c *cli, _ []string) error {
				hookModelSwitch(c, os.Stdin)
				return nil
			}},
		// Legacy Antigravity hook subcommands kept as forwarding shims into the
		// unified hook runner until existing hooks.json files refresh.
		{name: "antigravity-event", hidden: true, summary: "legacy Antigravity session hook shim",
			run: func(c *cli, args []string) error {
				fs := c.flags()
				noPrompts := fs.Bool("no-prompts", false, "")
				if _, err := c.parse(fs, args); err != nil {
					_, _ = c.out.Write([]byte("{\"decision\":\"allow\"}\n")) // never a bare {}: agy denies PreToolUse on it
					return nil
				}
				hookAntigravityEvent(c, os.Stdin, c.out, *noPrompts)
				return nil
			}},
		{name: "antigravity-guard", hidden: true, summary: "legacy Antigravity guard hook shim",
			run: func(c *cli, args []string) error {
				hookAntigravityGuard(c, os.Stdin, c.out)
				return nil
			}},
		{name: "antigravity-nudge", hidden: true, summary: "legacy Antigravity nudge hook shim",
			run: func(c *cli, args []string) error {
				hookAntigravityNudge(c, os.Stdin, c.out)
				return nil
			}},
		{name: "antigravity-burn", hidden: true, summary: "legacy Antigravity burn hook shim",
			run: func(c *cli, args []string) error {
				hookAntigravityBurn(c, os.Stdin, c.out)
				return nil
			}},
		{name: "antigravity-report", hidden: true, summary: "legacy Antigravity usage report hook shim",
			run: func(c *cli, args []string) error {
				hookAntigravityReport(c, os.Stdin, c.out)
				return nil
			}},
		{name: "antigravity-resume", hidden: true, summary: "legacy Antigravity clock resume hook shim",
			run: func(c *cli, args []string) error {
				hookAntigravityResume(c, os.Stdin, c.out)
				return nil
			}},
		{name: "antigravity-sync", hidden: true, summary: "legacy Antigravity usage sync hook shim",
			run: func(c *cli, args []string) error {
				hookAntigravitySync(c, os.Stdin, c.out)
				return nil
			}},
		{name: "antigravity-subagent-stop", hidden: true, summary: "detached Antigravity synthetic SubagentStop reporter (WP-2282)",
			run: func(c *cli, args []string) error {
				hookAntigravitySubagentStop(c, os.Stdin)
				return nil
			}},
	}
}

func claudeSettingsPath() (string, error) {
	if p := os.Getenv("WP_CLAUDE_SETTINGS"); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude", "settings.json"), nil
}

func hookClaude(c *cli, args []string) error {
	fs := c.flags()
	uninstall := fs.Bool("uninstall", false, "remove the hooks")
	noPrompts := fs.Bool("no-prompts", false, "leave prompt text out of the reports (no digest of it either; the session title is still sent: wp hook claude -h)")
	force := fs.Bool("force", false, "allow installing hooks pointing at a temporary or worktree wp binary")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	path, err := claudeSettingsPath()
	if err != nil {
		return err
	}
	exe := hookExe()
	if !*uninstall && !*force && ephemeralHookExe(exe) {
		return fmt.Errorf("refusing to install Claude Code hooks pointing at temporary/worktree binary %s (install wp first or pass --force)", exe)
	}
	res, err := installClaudeHooks(path, hookInstallOpts{exe: exe, noPrompts: *noPrompts, uninstall: *uninstall})
	if err != nil {
		return err
	}
	c.recordHooks(path, res, exe, *uninstall)
	if !res.changed {
		if *uninstall {
			c.println("The hooks weren't installed.")
		} else {
			c.println("The hooks are already installed.")
		}
		return nil
	}
	if res.backup != "" {
		c.println("Backed up", res.path, "to", res.backup)
	}
	if *uninstall {
		c.println("Removed the Waypoint hooks from", res.path)
	} else {
		c.println("Installed hooks in", res.path, "that report sessions and requests to Waypoint, and token usage to\nthe task you took with wp next (pausing its clock while the session is idle).")
		if res.noPrompts {
			c.println("Prompts are not sent.")
		}
		for _, n := range res.notes {
			c.println("Also: " + n + ".")
		}
	}
	return nil
}

// hookSchema is the version of the hook set wp installs: claudeHooks, the
// usage hooks and the status line. Bump it whenever they change (the test
// TestHookSchemaFollowsTheHooks fails until it is): hooks that an older wp
// installed then bring themselves up to date the next time one runs.
const hookSchema = 22

// hookRefreshEvery is how often a hook may try to bring the hooks up to date.
const hookRefreshEvery = 24 * time.Hour

// hooksInstalled is the hook set installed on this machine, in the state file.
type hooksInstalled struct {
	Schema    int       `json:"schema"`
	Exe       string    `json:"exe,omitempty"`
	Settings  string    `json:"settings,omitempty"`
	NoPrompts bool      `json:"no_prompts,omitempty"`
	Tried     time.Time `json:"tried,omitzero"` // the last automatic refresh
}

// hookInstallOpts says how to install the hooks.
type hookInstallOpts struct {
	exe                            string
	noPrompts                      bool
	uninstall                      bool
	keepNoPrompts, onlyIfInstalled bool
	dryRun                         bool
}

// hookInstallResult says what installClaudeHooks did.
type hookInstallResult struct {
	path        string
	changed     bool
	present     bool
	legacyDrift bool
	noPrompts   bool
	backup      string
	notes       []string
}

// hookExe is the wp the hooks run: this one (tests swap it).
var hookExe = func() string {
	exe, err := os.Executable()
	if err != nil {
		return "wp"
	}
	return exe
}

// runningTests is set by TestMain in wp_test.go so isTestBinary also catches
// renamed test binaries (e.g. `go test -c -o /tmp/runner`) without importing
// package testing into the production binary.
var runningTests bool

// isTestBinary reports whether exe is a Go test binary (which ignores
// positional CLI arguments and runs the test suite instead).
func isTestBinary(exe string) bool {
	if strings.HasSuffix(strings.TrimSuffix(exe, ".exe"), ".test") {
		return true
	}
	if runningTests {
		if cur, err := os.Executable(); err == nil {
			if r, err := filepath.EvalSymlinks(cur); err == nil {
				cur = r
			}
			cand := exe
			if strings.ContainsAny(cand, `/\`) && !filepath.IsAbs(cand) {
				if abs, err := filepath.Abs(cand); err == nil {
					cand = abs
				}
			}
			if r, err := filepath.EvalSymlinks(cand); err == nil {
				cand = r
			}
			if cand == cur {
				return true
			}
		}
	}
	return false
}

// throwawayBuild is a binary that won't be there tomorrow: go run, go test.
func throwawayBuild(exe string) bool {
	return strings.Contains(exe, "go-build") || isTestBinary(exe)
}

// ephemeralHookExe reports whether exe lives in a temporary, test, build,
// worktree, or runner scratch location that must not be persisted into user
// harness hook configs (WP-2795). Unlike throwawayBuild (which only gates
// detached self-spawns where tests intentionally run scripts in t.TempDir()),
// this protects ~/.claude/settings.json and other harness hook configs from
// being poisoned by repro/dev binaries that get deleted shortly after.
func ephemeralHookExe(exe string) bool {
	exe = strings.TrimSpace(exe)
	if exe == "" || throwawayBuild(exe) {
		return true
	}
	// Bare PATH-resolved command names (e.g. "wp") have no path separator and
	// are not ephemeral build paths on disk; callers that resolve PATH or skip
	// fallback "wp" handle them explicitly.
	if !strings.ContainsAny(exe, `/\`) {
		return false
	}
	check := func(p string) bool {
		p = filepath.ToSlash(filepath.Clean(p))
		lower := strings.ToLower(p)
		for _, seg := range []string{
			"/go-build",
			"/antigravity-tmp/",
			"/.t3/worktrees/",
			"/.claude/worktrees/",
			"/.worktrees/",
			"/waypoint/runner/work/",
			"/waypoint/runner-work/",
		} {
			if strings.Contains(lower, seg) {
				return true
			}
		}
		for _, pref := range []string{
			"/tmp/",
			"/var/tmp/",
			"/private/tmp/",
			"/private/var/tmp/",
			"/var/folders/",
			"/private/var/folders/",
		} {
			if strings.HasPrefix(lower, pref) {
				return true
			}
		}
		roots := []string{os.TempDir(), os.Getenv("TMPDIR"), os.Getenv("TEMP"), os.Getenv("TMP")}
		if rc := strings.TrimSpace(os.Getenv("WAYPOINT_RUNNER_CACHE")); rc != "" {
			roots = append(roots, filepath.Join(rc, "work"))
		}
		for _, td := range roots {
			td = strings.TrimSpace(td)
			if td == "" {
				continue
			}
			if resolved, err := filepath.EvalSymlinks(td); err == nil && resolved != td {
				tdSlash := strings.ToLower(strings.TrimRight(filepath.ToSlash(filepath.Clean(resolved)), "/"))
				if tdSlash != "" && (lower == tdSlash || strings.HasPrefix(lower, tdSlash+"/")) {
					return true
				}
			}
			tdSlash := strings.ToLower(strings.TrimRight(filepath.ToSlash(filepath.Clean(td)), "/"))
			if tdSlash != "" && (lower == tdSlash || strings.HasPrefix(lower, tdSlash+"/")) {
				return true
			}
		}
		return false
	}
	if check(exe) {
		return true
	}
	cand := exe
	if !filepath.IsAbs(cand) {
		if abs, err := filepath.Abs(cand); err == nil {
			cand = abs
			if throwawayBuild(cand) || check(cand) {
				return true
			}
		}
	}
	if resolved, err := filepath.EvalSymlinks(cand); err == nil && resolved != cand {
		if throwawayBuild(resolved) || check(resolved) {
			return true
		}
	}
	return false
}

// startDetached starts cmd, a run of this wp's own binary, in a session of its
// own that outlives the caller. Every detached self-spawn goes through it, so
// none starts a throwaway build: one that is gone before the run ends, and a
// go test binary ignores the arguments and runs the whole test suite again,
// in the background, for good (WP-2413).
func startDetached(cmd *exec.Cmd) error {
	if throwawayBuild(cmd.Path) {
		return fmt.Errorf("won't start %s on its own: a go run or go test build", cmd.Path)
	}
	cmd.SysProcAttr = detachedProc()
	return cmd.Start()
}

// selfToRun is this wp's binary for a run of it that the caller waits for.
// A go run build is still there then; a go test binary would ignore the
// arguments and run the test suite instead (WP-2413).
func selfToRun() (string, error) {
	exe, err := selfExe()
	if err != nil {
		return "", err
	}
	if isTestBinary(exe) {
		return "", fmt.Errorf("won't run the test binary %s as wp", exe)
	}
	return exe, nil
}

// installClaudeHooks adds (or removes) the Claude Code hooks and the usage
// integration in the settings file at path, keeping a backup of what was
// there. Installing again brings an older install up to date.
func installClaudeHooks(path string, o hookInstallOpts) (hookInstallResult, error) {
	res := hookInstallResult{path: path, noPrompts: o.noPrompts}
	commandsDir := filepath.Join(filepath.Dir(path), "commands")
	if target, err := filepath.EvalSymlinks(path); err == nil {
		res.path = target
	}
	path = res.path
	settings := map[string]any{}
	raw, err := os.ReadFile(path) // #nosec G304 -- the user's Claude Code settings
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return res, err
	default:
		if err := json.Unmarshal(raw, &settings); err != nil {
			return res, fmt.Errorf("%s isn't valid JSON, so it was left alone: %w", path, err)
		}
	}
	res.present = hasOurHooks(settings)
	if o.onlyIfInstalled && !res.present {
		return res, nil
	}
	if o.keepNoPrompts && !o.uninstall && hooksSkipPrompts(settings) {
		res.noPrompts = true
	}
	for _, h := range claudeHooks {
		var ch bool
		if o.uninstall {
			ch = removeHookFunc(settings, h.event, isOurClaudeHookCommand)
		} else {
			cmd := quoteArg(o.exe) + " " + h.command
			if h.prompts && res.noPrompts {
				cmd += " --no-prompts"
			}
			if ch, err = addHookOpts(settings, h.event, cmd, h.command, h.opts); err != nil {
				return res, fmt.Errorf("%s: %w, so it was left alone", path, err)
			}
		}
		res.changed = res.changed || ch
	}
	if removeLegacyProtectFilesHooks(settings) {
		res.changed = true
		if o.uninstall {
			res.notes = append(res.notes, "removed retired protect_files.py hook entry")
		} else {
			res.legacyDrift = true
			res.notes = append(res.notes, "removed retired protect_files.py hook entry (replaced by wp hook run)")
		}
	}
	ch, notes, err := installUsageIntegration(settings, o.exe, o.uninstall)
	if err != nil {
		return res, fmt.Errorf("%s: %w, so it was left alone", path, err)
	}
	res.changed = res.changed || ch
	res.notes = append(res.notes, notes...)
	var keep bool
	for name, body := range slashCommands {
		ch, err := syncSlashCommand(filepath.Join(commandsDir, name), body, o.uninstall, o.dryRun)
		if err != nil {
			return res, err
		}
		keep = keep || ch
	}
	if !res.changed || o.dryRun {
		res.changed = res.changed || keep
		return res, nil
	}
	if raw != nil {
		res.backup = path + ".bak-" + time.Now().Format("20060102-150405")
		if err := os.WriteFile(res.backup, raw, 0o600); err != nil { // #nosec G703 -- next to the user's own settings file
			return res, err
		}
	}
	return res, writeJSON(path, settings)
}

// keepCommand is /keep (WP-ADR9). Claude Code answers a slash command it
// doesn't know with "Unknown command" and never shows it to a hook; with
// this file it reaches UserPromptSubmit, where Waypoint stops it before any
// model call. The body only runs when the hooks didn't answer.
const keepCommand = `---
description: Keep this session from Waypoint autopilot (installed by wp hook claude)
disable-model-invocation: true
---
Waypoint's hooks didn't answer /keep, so autopilot wasn't told. Reply with one line, "Nothing kept: Waypoint's hooks didn't answer /keep (run ` + "`wp doctor`" + ` or ` + "`wp hook claude`" + ` to repair).", and do nothing else.
`

// wpCommand is /wp (WP-562), the same way: its hooks answer every /wp
// command, the server's and the machine's.
const wpCommand = `---
description: Waypoint session commands, answered by its hooks (installed by wp hook claude)
argument-hint: next | stop | continue | status | review [KEY] | keep | btw MESSAGE | exe "COMMAND" | help
disable-model-invocation: true
---
Waypoint's hooks didn't answer this /wp command, so nothing was done. Reply with one line, "Nothing done: Waypoint's hooks didn't answer /wp (run ` + "`wp doctor`" + ` or ` + "`wp hook claude`" + ` to repair).", and do nothing else.
`

// ralphCommand is /ralph (WP-2537): arms a progressive-disclosure verification
// loop via UserPromptSubmit (or tells the agent to run `wp loop start` when
// hooks are inactive).
const ralphCommand = `---
description: Run a progressive-disclosure self-verifying loop until genuinely done (installed by wp hook claude)
argument-hint: "[--max-rounds N] [--check CMD] [--deploy-url URL] <PROMPT> | status | stop"
---
If hook context did not already confirm ` + "`Loop active`" + `, run ` + "`wp loop start`" + ` passing any leading flags from ` + "`$ARGUMENTS`" + ` and the remaining goal text (or ` + "`wp loop status`" + ` / ` + "`wp loop stop`" + ` for control subcommands).
Own the goal end-to-end: reproduce the real problem, fix root causes directly, verify the actual end-user journey (not just unit tests or synthetic mocks), and finish only when the requester would genuinely be satisfied.
`

// doCommand is /do (WP-2537): claims a Waypoint task and runs the
// progressive-disclosure verification loop through independent verification and
// shipping.
const doCommand = `---
description: Claim a Waypoint task, implement, independently verify, and ship end-to-end (installed by wp hook claude)
argument-hint: "TASK-KEY [extra guidance] | status | stop"
---
If ` + "`$ARGUMENTS`" + ` is ` + "`status`" + ` or ` + "`stop`" + `, run ` + "`wp loop status`" + ` or ` + "`wp loop stop`" + ` and stop.
Otherwise, the user explicitly instructed you to claim and complete the task named in ` + "`$ARGUMENTS`" + `:
1. Immediately run ` + "`wp next <TASK-KEY> --no-worktree`" + ` (if already in a worktree) or ` + "`wp next <TASK-KEY>`" + ` as your first action — do not stop to debate whether to claim it (if ` + "`wp next`" + ` refuses due to a safety hold, report the hold and stop).
2. If hook context did not already confirm ` + "`Loop active`" + `, arm the loop with ` + "`wp loop start --task <TASK-KEY> --require-ship`" + ` (plus any extra guidance from ` + "`$ARGUMENTS`" + `).
3. Own the full problem end-to-end, prove fixes with behavioral tests and real verification, and finish only when the task author would genuinely be satisfied.
`

// slashCommands are the command files wp installs beside the settings
// file, by name.
var slashCommands = map[string]string{
	"keep.md":  keepCommand,
	"wp.md":    wpCommand,
	"ralph.md": ralphCommand,
	"do.md":    doCommand,
}

// syncSlashCommand writes (or removes) the command body at path, leaving
// alone a file of that name that isn't ours.
func syncSlashCommand(path, body string, uninstall, dryRun bool) (bool, error) {
	old, err := os.ReadFile(path) // #nosec G304 -- beside the user's own Claude Code settings
	ours := err == nil && strings.Contains(string(old), "installed by wp hook claude")
	switch {
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return false, err
	case uninstall:
		if !ours {
			return false, nil
		}
		if dryRun {
			return true, nil
		}
		return true, os.Remove(path)
	case err == nil && (!ours || string(old) == body):
		return false, nil
	case dryRun:
		return true, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	return true, os.WriteFile(path, []byte(body), 0o600) // #nosec G703 -- beside the user's own settings file
}

// ourHookCommands calls f with the command of each hook of ours in settings.
func ourHookCommands(settings map[string]any, f func(cmd string)) {
	hooks, _ := settings["hooks"].(map[string]any)
	for _, groups := range hooks {
		list, _ := groups.([]any)
		for _, g := range list {
			gm, _ := g.(map[string]any)
			entries, _ := gm["hooks"].([]any)
			for _, h := range entries {
				hm, _ := h.(map[string]any)
				if cmd, ok := hm["command"].(string); ok && isOurClaudeHookCommand(cmd) {
					f(cmd)
				}
			}
		}
	}
}

func hasOurHooks(settings map[string]any) bool {
	found := false
	ourHookCommands(settings, func(string) { found = true })
	return found
}

// hooksSkipPrompts: the installed hooks were installed with --no-prompts.
func hooksSkipPrompts(settings map[string]any) bool {
	skip := false
	ourHookCommands(settings, func(cmd string) {
		if strings.Contains(cmd, hookEvent) && strings.Contains(cmd, "--no-prompts") {
			skip = true
		}
	})
	return skip
}

// recordHooks remembers which hook set is installed, and where.
func (c *cli) recordHooks(settingsPath string, res hookInstallResult, exe string, uninstall bool) {
	_ = c.updateState(func(s *State) {
		if uninstall {
			s.Hooks = nil
			return
		}
		s.Hooks = &hooksInstalled{Schema: hookSchema, Exe: exe, Settings: settingsPath, NoPrompts: res.noPrompts}
	})
}

// refreshHooks brings hooks that an older wp installed (or that run a wp
// at another path) up to date, from inside a hook: quietly, at most once a
// day, keeping --no-prompts, and only in a settings file that has our
// hooks. It never fails, and does nothing for a temporary build.
func (c *cli) refreshHooks() {
	defer func() { _ = recover() }()
	exe := hookExe()
	if exe == "wp" || ephemeralHookExe(exe) || os.Getenv("WAYPOINT_NO_HOOK_REFRESH") != "" {
		return
	}
	due := func(h *hooksInstalled) bool {
		stale := h == nil || ephemeralHookExe(h.Exe) || h.Schema < hookSchema || h.Schema == hookSchema && h.Exe != exe
		return stale && (h == nil || time.Since(h.Tried) >= hookRefreshEvery)
	}
	if !due(c.state.Hooks) {
		return
	}
	var savedPath string
	claimed := false
	_ = c.updateState(func(s *State) {
		if !due(s.Hooks) {
			return
		}
		if s.Hooks == nil {
			s.Hooks = &hooksInstalled{}
		}
		s.Hooks.Tried = time.Now()
		savedPath, claimed = s.Hooks.Settings, true
	})
	if !claimed {
		return
	}
	canonical, err := claudeSettingsPath()
	if err != nil && savedPath == "" {
		return
	}
	path := preferCanonicalConfigPath(savedPath, canonical)
	if path == "" {
		return
	}
	res, err := installClaudeHooks(path, hookInstallOpts{exe: exe, keepNoPrompts: true, onlyIfInstalled: true})
	if err != nil || !res.present {
		return
	}
	c.recordHooks(path, res, exe, false)
}

// quoteArg quotes a path for the shell that runs hook commands, so nothing
// in it ($, backticks, quotes) is ever expanded.
func quoteArg(s string) string {
	plain := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+:@%,=", r)
	}
	safe := s != "" && strings.IndexFunc(s, func(r rune) bool { return !plain(r) }) < 0
	if safe {
		return s
	}
	if runtime.GOOS == "windows" {
		return `"` + strings.ReplaceAll(s, `\`, "/") + `"`
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// addHook adds command under hooks.<event> unless one containing marker
// is there already; an entry of ours pointing at another binary (wp moved)
// is updated.
func addHook(settings map[string]any, event, command, marker string) (bool, error) {
	return addHookOpts(settings, event, command, marker, hookOpts{})
}

// addHookOpts is addHook with settings: an entry of ours that is there
// already is brought up to date (command, matcher, async, timeout).
func addHookOpts(settings map[string]any, event, command, marker string, o hookOpts) (bool, error) {
	hooks, ok := settings["hooks"].(map[string]any)
	if !ok && settings["hooks"] != nil {
		return false, errors.New(`"hooks" isn't an object`)
	}
	if hooks == nil {
		hooks = map[string]any{}
		settings["hooks"] = hooks
	}
	groups, ok := hooks[event].([]any)
	if !ok && hooks[event] != nil {
		return false, fmt.Errorf(`"hooks.%s" isn't a list`, event)
	}
	found, changed := false, false
	for _, g := range groups {
		gm, _ := g.(map[string]any)
		list, _ := gm["hooks"].([]any)
		for _, h := range list {
			if hm, ok := h.(map[string]any); ok && strings.Contains(fmt.Sprint(hm["command"]), marker) {
				found = true
				if hm["command"] != command {
					hm["command"], changed = command, true
				}
				if o.async != (hm["async"] == true) {
					if o.async {
						hm["async"] = true
					} else {
						delete(hm, "async")
					}
					changed = true
				}
				if o.timeout != 0 && fmt.Sprint(hm["timeout"]) != fmt.Sprint(o.timeout) {
					hm["timeout"], changed = o.timeout, true
				}
				if o.matcher != "" && gm["matcher"] != o.matcher {
					gm["matcher"], changed = o.matcher, true
				}
			}
		}
	}
	if found {
		return changed, nil
	}
	timeout := 30
	if o.timeout != 0 {
		timeout = o.timeout
	}
	entry := map[string]any{"type": "command", "command": command, "timeout": timeout}
	if o.async {
		entry["async"] = true
	}
	group := map[string]any{"hooks": []any{entry}}
	if o.matcher != "" {
		group["matcher"] = o.matcher
	}
	hooks[event] = append(groups, group)
	return true, nil
}

// removeHook drops our command from hooks.<event> (and groups it leaves
// empty). Anything it doesn't recognise is kept as it is.
func removeHook(settings map[string]any, event, marker string) bool {
	return removeHookFunc(settings, event, func(cmd string) bool {
		return strings.Contains(cmd, marker)
	})
}

func removeLegacyProtectFilesHooks(settings map[string]any) bool {
	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil {
		return false
	}
	events := make([]string, 0, len(hooks))
	for ev := range hooks {
		events = append(events, ev)
	}
	changed := false
	for _, ev := range events {
		if removeHookFunc(settings, ev, harness.IsLegacyProtectFilesCommand) {
			changed = true
		}
	}
	return changed
}

func removeHookFunc(settings map[string]any, event string, match func(string) bool) bool {
	hooks, _ := settings["hooks"].(map[string]any)
	groups, _ := hooks[event].([]any)
	if groups == nil {
		return false
	}
	changed := false
	var keep []any
	for _, g := range groups {
		gm, _ := g.(map[string]any)
		list, ok := gm["hooks"].([]any)
		if !ok {
			keep = append(keep, g)
			continue
		}
		var rest []any
		for _, h := range list {
			if hm, ok := h.(map[string]any); ok {
				if cmd, ok := hm["command"].(string); ok && match(cmd) {
					changed = true
					continue
				}
			}
			rest = append(rest, h)
		}
		if len(rest) > 0 {
			gm["hooks"] = rest
			keep = append(keep, gm)
		}
	}
	if !changed {
		return false
	}
	if len(keep) == 0 {
		delete(hooks, event)
	} else {
		hooks[event] = keep
	}
	if len(hooks) == 0 {
		delete(settings, "hooks")
	}
	return true
}

// transcriptUsage is what's new in a transcript since the last report.
type transcriptUsage struct {
	input, output int64
	model         string
	offset        int64
	seen          []string
	context       int64
	ttl           string
}

// readTranscriptUsage sums assistant usage from offset onwards, counting
// each message id once (a message is written as several lines) and only
// messages written at or after since (the claim), so work done before the
// task was taken isn't charged to it. Input is fresh plus cache-write
// tokens: cache reads are re-reads of the same context on every turn and
// would swamp the real cost.
func readTranscriptUsage(r io.ReadSeeker, offset int64, seen []string, since time.Time) (transcriptUsage, error) {
	// A file shorter than what was read was rewritten: read it again from the
	// start; seen keeps what was counted from counting twice.
	end, err := r.Seek(0, io.SeekEnd)
	if err != nil {
		return transcriptUsage{offset: offset}, err
	}
	if end < offset {
		offset = 0
	}
	u := transcriptUsage{offset: offset}
	known := map[string]bool{}
	for _, id := range seen {
		known[id] = true
	}
	if _, err := r.Seek(offset, io.SeekStart); err != nil {
		return u, err
	}
	type usage struct {
		Input         int64 `json:"input_tokens"`
		Output        int64 `json:"output_tokens"`
		CacheCreation int64 `json:"cache_creation_input_tokens"`
		CacheRead     int64 `json:"cache_read_input_tokens"`
		Tiers         *struct {
			Hour    int64 `json:"ephemeral_1h_input_tokens"`
			Minutes int64 `json:"ephemeral_5m_input_tokens"`
		} `json:"cache_creation"`
	}
	latest := map[string]usage{}
	var order []string
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 && line[len(line)-1] == '\n' {
			u.offset += int64(len(line))
			if isAntigravityTranscriptLine(line) {
				var agy agyTranscriptLine
				if json.Unmarshal(line, &agy) == nil && agy.Type == "PLANNER_RESPONSE" {
					ts, _ := time.Parse(time.RFC3339Nano, agy.CreatedAt)
					if n := agy.InputTokens + agy.CacheReadTokens; n > 0 {
						u.context = n
					}
					if (agy.InputTokens+agy.OutputTokens+agy.ThinkingTokens) > 0 && !ts.Before(since) {
						id := fmt.Sprintf("agy-step-%d", agy.StepIndex)
						if !known[id] {
							if _, ok := latest[id]; !ok {
								order = append(order, id)
							}
							latest[id] = usage{
								Input:     agy.InputTokens,
								Output:    agy.out(),
								CacheRead: agy.CacheReadTokens,
							}
						}
						if agy.Model != "" {
							u.model = agy.Model
						}
					}
					continue
				}
			}
			var entry struct {
				Type      string    `json:"type"`
				Timestamp time.Time `json:"timestamp"`
				Sidechain bool      `json:"isSidechain"`
				Message   struct {
					ID    string `json:"id"`
					Model string `json:"model"`
					Usage *usage `json:"usage"`
				} `json:"message"`
			}
			ok := json.Unmarshal(line, &entry) == nil && entry.Type == "assistant" && entry.Message.Usage != nil && entry.Message.ID != ""
			if ok && !entry.Sidechain {
				us := entry.Message.Usage
				if n := us.Input + us.CacheCreation + us.CacheRead; n > 0 {
					u.context = n
				}
				if t := us.Tiers; t != nil && t.Hour > 0 {
					u.ttl = "1h"
				} else if t != nil && t.Minutes > 0 {
					u.ttl = "5m"
				}
			}
			if ok && !entry.Timestamp.Before(since) {
				id := entry.Message.ID
				if !known[id] {
					if _, ok := latest[id]; !ok {
						order = append(order, id)
					}
					latest[id] = *entry.Message.Usage
				}
				if entry.Message.Model != "" && !strings.HasPrefix(entry.Message.Model, "<") {
					u.model = entry.Message.Model
				}
			}
		}
		if err != nil {
			break
		}
	}
	for _, id := range order {
		us := latest[id]
		u.input += us.Input + us.CacheCreation
		u.output += us.Output
		seen = append(seen, id)
	}
	if len(seen) > 500 {
		seen = seen[len(seen)-500:]
	}
	u.seen = seen
	return u, nil
}

// hookClaudeReport handles the Stop hook: silent, and never an error. It
// reports only for a session working in a directory (or below one) where
// a task was taken with wp next/batch, so other Claude sessions on the
// machine aren't charged to it.
func hookClaudeReport(c *cli, stdin io.Reader) {
	var in struct {
		SessionID      string `json:"session_id"`
		TranscriptPath string `json:"transcript_path"`
		Cwd            string `json:"cwd"`
	}
	if err := json.NewDecoder(io.LimitReader(stdin, 1<<20)).Decode(&in); err != nil ||
		in.SessionID == "" || !filepath.IsAbs(in.Cwd) {
		return
	}
	if in.TranscriptPath == "" {
		// Another harness's session with no transcript to read: only the
		// clock pauses (reportTaskUsage, run detached).
		c.pauseTaskClock(in.SessionID, in.Cwd)
		return
	}
	_, cl := c.state.claimFor(in.Cwd)
	if cl == nil || c.server() == "" || c.token() == "" {
		return
	}
	c.session = in.SessionID
	defer func() { _, _ = c.clock("pause", cl.Key) }()
	var sess sessionState
	if s := c.state.Sessions[in.SessionID]; s != nil {
		sess = *s
	}
	if p := sess.Pending; p != nil {
		if !c.sendUsage(p) {
			return
		}
		sess = sessionState{Offset: p.Offset, Seen: p.Seen}
		c.saveSession(in.SessionID, &sess)
	}
	f, err := os.Open(in.TranscriptPath) // #nosec G304 -- the path Claude Code gave the hook
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	u, err := readTranscriptUsage(f, sess.Offset, sess.Seen, cl.ClaimedAt)
	if err != nil {
		return
	}
	if u.input == 0 && u.output == 0 {
		c.saveSession(in.SessionID, &sessionState{Offset: u.offset, Seen: u.seen})
		return
	}
	body := map[string]any{"input_tokens": u.input, "output_tokens": u.output}
	agent := cl.Agent
	if c.agent != "" {
		agent = c.agent
	}
	if agent != "" {
		body["agent"] = agent
	}
	if u.model != "" {
		body["model"] = u.model
	}
	id := sha256.Sum256(fmt.Appendf(nil, "%s:%d-%d", in.SessionID, sess.Offset, u.offset))
	body["report_id"] = hex.EncodeToString(id[:16])
	p := &pendingReport{Path: "/api/v1/agent/usage/" + esc(cl.Key), Body: body, Model: u.model, Offset: u.offset, Seen: u.seen}
	c.saveSession(in.SessionID, &sessionState{Offset: sess.Offset, Seen: sess.Seen, Pending: p})
	if !c.sendUsage(p) {
		return
	}
	c.saveSession(in.SessionID, &sessionState{Offset: u.offset, Seen: u.seen})
}

// sendUsage posts a usage report and says whether the server took it.
func (c *cli) sendUsage(p *pendingReport) bool {
	_, err := c.call("POST", p.Path, p.Body)
	var ae *apiError
	if errors.As(err, &ae) && ae.status == 400 && p.Body["agent"] == nil && p.Model != "" {
		p.Body["agent"] = "anthropic/" + p.Model
		_, err = c.call("POST", p.Path, p.Body)
	}
	return err == nil
}

func (c *cli) saveSession(id string, sess *sessionState) {
	_ = c.updateState(func(s *State) {
		if s.Sessions == nil {
			s.Sessions = map[string]*sessionState{}
		}
		if old := s.Sessions[id]; old != nil {
			sess.TotOffset, sess.TotSeen, sess.TotIn, sess.TotOut, sess.TotCtx = old.TotOffset, old.TotSeen, old.TotIn, old.TotOut, old.TotCtx
		}
		s.Sessions[id] = sess
		for old := range s.Sessions {
			if len(s.Sessions) <= 50 {
				break
			}
			if old != id {
				delete(s.Sessions, old)
			}
		}
	})
}

// keepWarmMark starts Waypoint's keep-warm pings (core.KeepWarmMark).
const keepWarmMark = "Waypoint keep-warm"

// harnessPromptMark is the mark (core.HarnessPromptMarks, the list the server
// reads) the prompt starts with once normalised as the server normalises
// (core.NormalisePrompt), "" if none.
func harnessPromptMark(prompt string) string { return core.HarnessPromptMark(prompt) }

// pauseTaskClock pauses the clock of any task claimed in cwd for sessionID.
func (c *cli) pauseTaskClock(sessionID, cwd string) {
	if sessionID == "" || !filepath.IsAbs(cwd) || c.server() == "" || c.token() == "" {
		return
	}
	_, cl := c.state.claimFor(cwd)
	if cl == nil {
		return
	}
	c.session = sessionID
	_, _ = c.clock("pause", cl.Key)
}

// resumeTaskClock restarts the clock of any task claimed in cwd when a real
// user prompt starts a turn. It returns the session handoff the server
// answers with when the prompt really restarted the work (a paused clock, a
// lapsed claim, a run closed since): the caller owes it to the agent as
// context. The server sends none on a turn that changed nothing, so "" is the
// usual answer and a caller that passes the text on stays silent then (audit
// #5181.1).
func (c *cli) resumeTaskClock(sessionID, cwd, prompt string) string {
	if sessionID == "" || !filepath.IsAbs(cwd) || c.server() == "" || c.token() == "" {
		return ""
	}
	prompt = unwrapHookPrompt(prompt)
	if core.IsKeepWarmPing(prompt) || isSessionCommand(prompt) {
		return ""
	}
	_, cl := c.state.claimFor(cwd)
	if cl == nil {
		return ""
	}
	c.session = sessionID
	raw, err := c.clockWith("resume", cl.Key, map[string]any{"only_own": true})
	if err != nil {
		return ""
	}
	return resumeHandoff(raw)
}

// resumeHandoff is the session handoff in the server's answer to a resume
// ("KEY resumed.", a blank line, then the handoff: core.AgentResume), ""
// when it sent none.
func resumeHandoff(raw []byte) string {
	_, handoff, ok := strings.Cut(strings.TrimSpace(string(raw)), "\n\n")
	if !ok {
		return ""
	}
	return strings.TrimSpace(handoff)
}

// hookClaudeResume handles UserPromptSubmit: the session in a directory
// where a task was taken is working again, so the task's clock restarts.
// The directory's claim may be one another session there took and left:
// the server resumes it only if this session was working on it (WP-720).
// Never an error, and silent unless the prompt really restarted the work:
// the session handoff the server then answers with is printed as context for
// the agent, which is what a resumed session reads instead of rediscovering
// where it left off (WP-2522).
func hookClaudeResume(c *cli, stdin io.Reader, stdout io.Writer) {
	var in struct {
		SessionID string `json:"session_id"`
		Cwd       string `json:"cwd"`
		Prompt    string `json:"prompt"`
	}
	if err := json.NewDecoder(io.LimitReader(stdin, 1<<20)).Decode(&in); err != nil {
		return
	}
	if handoff := c.resumeTaskClock(in.SessionID, in.Cwd, in.Prompt); handoff != "" {
		_, _ = stdout.Write(hookContext("UserPromptSubmit", c.cutHookContext("UserPromptSubmit", handoff)))
	}
}
