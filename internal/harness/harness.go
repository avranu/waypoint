// Package harness defines the abstraction layer between coding-agent harnesses
// (Claude Code, Antigravity, Gemini CLI, Codex, OpenCode, Cursor) and
// Waypoint's hook, setup, and guard logic.
//
// Each harness differs in how it detects itself, names tools, formats hook
// payloads/responses, and stores hook configuration on disk. Policy code in
// cmd/wp and internal/core operates on canonical Event, Reply, and tool names;
// each harness adapter translates at the boundary.
package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Canonical Waypoint hook event names (matching internal/core.HookEvent.Event).
const (
	EventSessionStart       = "SessionStart"
	EventUserPromptSubmit   = "UserPromptSubmit"
	EventPreInvocation      = "PreInvocation"
	EventPreToolUse         = "PreToolUse"
	EventPostToolUse        = "PostToolUse"
	EventStop               = "Stop"
	EventSessionEnd         = "SessionEnd"
	EventNotification       = "Notification"
	EventPermissionDenied   = "PermissionDenied"
	EventSubagentStart      = "SubagentStart"
	EventSubagentStop       = "SubagentStop"
	EventPostCompact        = "PostCompact"
	EventConfigChange       = "ConfigChange"
	EventInstructionsLoaded = "InstructionsLoaded"
	EventPostModelSwitch    = "PostModelSwitch"
	EventPermission         = "PermissionEvaluate"
)

// Canonical tool names used by Waypoint's guard, nudge, gate, and event rules.
const (
	ToolBash             = "Bash"
	ToolRead             = "Read"
	ToolGrep             = "Grep"
	ToolGlob             = "Glob"
	ToolEdit             = "Edit"
	ToolWrite            = "Write"
	ToolMultiEdit        = "MultiEdit"
	ToolNotebookEdit     = "NotebookEdit"
	ToolAgent            = "Agent"
	ToolTask             = "Task"
	ToolAskUserQuestion  = "AskUserQuestion"
	ToolMonitor          = "Monitor"
	ToolStructuredOutput = "StructuredOutput"
	ToolWebFetch         = "WebFetch"
	ToolWebSearch        = "WebSearch"
)

// HookKind names the logical Waypoint hook handler invoked by `wp hook run`.
const (
	KindEvent         = "event"
	KindPreInvocation = "pre-invocation"
	KindPreTool       = "pre-tool"
	KindPostTool      = "post-tool"
	KindPermission    = "permission"
	KindStop          = "stop"
	KindSessionEnd    = "session-end"
	KindProtectedDiff = "protected-diff"
)

// Capabilities describes what a harness's hook runtime natively supports so
// Waypoint's dispatcher adapts cleanly without harness-name conditionals.
type Capabilities struct {
	// Hooks reports whether Waypoint can install lifecycle hooks for this harness.
	Hooks bool
	// AsyncHooks reports whether the harness natively runs hooks with async: true.
	// When false, background work (usage sync, pause pull) is detached by wp.
	AsyncHooks bool
	// PreToolContext reports whether PreToolUse stdout can inject advisory
	// context for the model without overriding permission decisions.
	PreToolContext bool
	// PostToolContext reports whether PostToolUse stdout can inject context
	// for the model directly.
	PostToolContext bool
	// DeferredContextHook reports whether the harness has a PreInvocation hook
	// that flushes deferred advisory notes before the next model call.
	DeferredContextHook bool
	// StatusLine reports whether the harness has a statusLine command hook.
	StatusLine bool
	// SlashCommandFiles reports whether custom slash commands need command
	// markdown files installed beside the settings file.
	SlashCommandFiles bool
	// RequiresHookTrust reports whether the harness requires explicit user
	// approval (e.g. Codex /hooks) when hook commands are added or modified,
	// meaning Waypoint must not silently rewrite hooks on background refresh.
	RequiresHookTrust bool
	// SubagentHooks reports whether the harness fires SubagentStart/SubagentStop
	// lifecycle hooks so Waypoint's concurrency queue reservations are reclaimed.
	SubagentHooks bool
	// NativeModelSwitch reports whether the harness natively emits
	// PostModelSwitch lifecycle hooks (so wp skips synthetic model-switch
	// baseline tracking for it).
	NativeModelSwitch bool
	// StopSystemMessage reports whether the harness's Stop hook wire schema
	// supports displaying a passive systemMessage while allowing the turn to
	// stop. Harnesses without it (Antigravity) only support decision+reason
	// when continuing, and receive tool-time warnings via DeferredContextHook.
	StopSystemMessage bool
	// StandaloneQuota reports whether this harness has a local quota-pool sync
	// that should be triggered on Stop/SessionEnd even when no .jsonl
	// transcript path is present in the hook payload (e.g. Antigravity).
	StandaloneQuota bool
	// StandaloneArchive reports whether this harness stores transcripts in a
	// non-.jsonl local store (e.g. OpenCode's opencode.db) whose named session
	// should be archived on Stop/SessionEnd even without a .jsonl transcript path.
	StandaloneArchive bool
	// PreToolClassifier reports whether `wp hook run --kind pre-tool` should
	// invoke the user's configured permission classifier (WP_PERMISSION_CLASSIFIER /
	// ~/.gemini/config/hooks/pre_tool_guard.py) to auto-allow safe calls or deny
	// unsafe ones. True for Codex and Gemini CLI (Claude Code uses native autoMode,
	// Antigravity runs its own PreToolUse classifier hook, and OpenCode runs the
	// classifier via KindPermission from permission.evaluate).
	PreToolClassifier bool
}

// Event is a canonical hook invocation decoded from a harness's stdin JSON.
type Event struct {
	Harness         string // canonical harness name: claude, antigravity, gemini-cli, codex
	Event           string // canonical event name (EventSessionStart, ...)
	RawEvent        string // wire event name as sent by the harness
	SessionID       string
	TranscriptPath  string
	Cwd             string
	Source          string
	Model           string
	Prompt          string
	SessionTitle    string
	NotifType       string
	Message         string
	StopHookActive  bool
	LastMessage     string
	ToolName        string          // canonical tool name (ToolBash, ToolRead, ...)
	RawToolName     string          // original harness tool name
	RawToolInput    json.RawMessage // the tool's arguments as the harness sent them
	ToolInput       json.RawMessage // canonicalized tool_input JSON
	ToolUseID       string
	ToolResponse    json.RawMessage
	ToolError       string
	Reason          string
	AgentID         string
	AgentType       string
	AgentTranscript string
	PermissionMode  string
	EffortRaw       json.RawMessage
	Trigger         string
	FilePath        string
	MemoryType      string
	LoadReason      string
	FromModel       string
	ToModel         string
	RequestedModel  string
	BackgroundTasks json.RawMessage
	SessionCrons    json.RawMessage

	// Harness-specific lifecycle metadata used by the dispatcher.
	InvocationNum   int   // Antigravity PreInvocation: step counter within turn
	InitialNumSteps int   // Antigravity PreInvocation: step count at start of turn
	FullyIdle       *bool // Antigravity Stop: false while background tasks run

	// Permission-evaluation bridge fields (e.g. OpenCode permission.evaluate).
	PermissionAction    string
	PermissionResources []string
	PermissionEffect    string
	WPDecision          string
	FromCache           bool
}

// EffortLevel extracts effort.level from EffortRaw when present.
func (e Event) EffortLevel() string {
	var v struct {
		Level string `json:"level"`
	}
	if json.Unmarshal(e.EffortRaw, &v) != nil {
		return ""
	}
	return v.Level
}

// EffortPresent reports whether EffortRaw carries a non-null JSON value.
func (e Event) EffortPresent() bool {
	raw := strings.TrimSpace(string(e.EffortRaw))
	return raw != "" && raw != "null"
}

// Reply is a canonical hook response produced by Waypoint's policy handlers
// and encoded into the harness's wire format by an Adapter.
type Reply struct {
	Event         string // canonical event being answered
	RawEvent      string // original wire event name (optional; used by Gemini CLI)
	Decision      string // "", "allow", "deny", "continue" (for Stop: keep going)
	Reason        string // explanation for deny/allow/continue
	Context       string // additional context injected for the model
	SystemMessage string // banner/note shown to the user
	StopTurn      bool   // stop the turn before calling the model (/wp, quota guard)
	StopReason    string // message shown to the user when StopTurn is true
	// ServerOK is true when the hook settled without a transient server failure
	// (either the Waypoint server answered, or the hook intentionally skipped
	// server reporting because the machine is logged out or running an
	// unreported runner job). Encoded for OpenCode so the plugin distinguishes
	// settled empty replies from server outages/timeouts without re-running
	// per-turn context hooks indefinitely.
	ServerOK bool
}

// Empty reports whether Reply carries no directive or output.
func (r Reply) Empty() bool {
	return r.Decision == "" && r.Reason == "" && r.Context == "" && r.SystemMessage == "" && !r.StopTurn && r.StopReason == ""
}

// InstallOpts configures installing, updating, or uninstalling a harness's hooks.
type InstallOpts struct {
	Exe             string
	NoPrompts       bool
	Uninstall       bool
	KeepNoPrompts   bool
	OnlyIfInstalled bool
	DryRun          bool
}

// InstallResult reports what a hook install/check operation did.
type InstallResult struct {
	Path        string
	Changed     bool
	Present     bool
	Disabled    bool
	LegacyDrift bool
	NoPrompts   bool
	Backup      string
	Notes       []string
}

// IsLegacyProtectFilesCommand reports whether a hook command invokes the
// retired legacy Python protect_files.py script (WP-2517 / WP-ADR175).
// Commands that merely mention protect_files.py as data (e.g. grep or echo)
// return false.
func IsLegacyProtectFilesCommand(cmd string) bool {
	if !strings.Contains(cmd, "protect_files.py") {
		return false
	}
	return legacyCommandInvokesProtectFiles(cmd, 0)
}

func legacyCommandInvokesProtectFiles(cmd string, depth int) bool {
	if depth > 3 || !strings.Contains(cmd, "protect_files.py") {
		return false
	}
	for _, seg := range splitLegacyShellSegments(cmd) {
		if segmentInvokesProtectFiles(seg, depth) {
			return true
		}
	}
	return false
}

// splitLegacyShellSegments splits a shell command into segments separated by
// command/subshell delimiters and tokenizes each segment while respecting
// single/double quotes, backslash escapes, and redirections.
func splitLegacyShellSegments(cmd string) [][]string {
	var segs [][]string
	var cur []string
	var tok strings.Builder
	inTok := false
	skipRedirTarget := false
	flushTok := func() {
		if !inTok {
			return
		}
		if skipRedirTarget {
			skipRedirTarget = false
		} else {
			cur = append(cur, tok.String())
		}
		tok.Reset()
		inTok = false
	}
	flushSeg := func() {
		flushTok()
		skipRedirTarget = false
		if len(cur) > 0 {
			segs = append(segs, cur)
			cur = nil
		}
	}
	var quote byte
	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if quote != 0 {
			if quote == '\'' {
				if ch == '\'' {
					quote = 0
					continue
				}
				tok.WriteByte(ch)
				inTok = true
				continue
			}
			// Double quote.
			if ch == '"' {
				quote = 0
				continue
			}
			if ch == '\\' && i+1 < len(cmd) {
				i++
				tok.WriteByte(cmd[i])
				inTok = true
				continue
			}
			tok.WriteByte(ch)
			inTok = true
			continue
		}
		switch ch {
		case '\'', '"':
			quote = ch
			inTok = true
		case '\\':
			if i+1 < len(cmd) {
				i++
				tok.WriteByte(cmd[i])
				inTok = true
			}
		case ' ', '\t', '\r':
			flushTok()
		case ';', '&', '|', '\n', '(', ')', '{', '}':
			flushSeg()
		case '>', '<':
			// Treat leading digits (e.g. 2>/dev/null) as part of the redirection, not a command token.
			if inTok && isAllDigits(tok.String()) {
				tok.Reset()
				inTok = false
			} else {
				flushTok()
			}
			if i+1 < len(cmd) && (cmd[i+1] == '>' || cmd[i+1] == '<' || cmd[i+1] == '&') {
				i++
			}
			skipRedirTarget = true
		default:
			tok.WriteByte(ch)
			inTok = true
		}
	}
	flushSeg()
	return segs
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isShellEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		b := tok[i]
		ok := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || (i > 0 && b >= '0' && b <= '9')
		if !ok {
			return false
		}
	}
	return true
}

func legacyCmdBase(tok string) string {
	s := strings.TrimSpace(tok)
	if i := strings.LastIndexAny(s, `/\`); i >= 0 {
		s = s[i+1:]
	}
	return s
}

func isPythonInterpreter(base string) bool {
	b := strings.ToLower(strings.TrimSuffix(base, ".exe"))
	if b == "py" || b == "python" || b == "pypy" || b == "pypy3" {
		return true
	}
	for _, prefix := range []string{"python", "pypy"} {
		if rest, ok := strings.CutPrefix(b, prefix); ok && len(rest) > 0 {
			allVer := true
			for i := 0; i < len(rest); i++ {
				if (rest[i] < '0' || rest[i] > '9') && rest[i] != '.' {
					allVer = false
					break
				}
			}
			if allVer {
				return true
			}
		}
	}
	return false
}

func segmentInvokesProtectFiles(toks []string, depth int) bool {
	i := 0
	for i < len(toks) {
		for i < len(toks) && isShellEnvAssignment(toks[i]) {
			i++
		}
		if i >= len(toks) {
			return false
		}
		base := legacyCmdBase(toks[i])
		if base == "protect_files.py" {
			return true
		}
		low := strings.ToLower(strings.TrimSuffix(base, ".exe"))
		switch low {
		case "env":
			i++
			for i < len(toks) && strings.HasPrefix(toks[i], "-") {
				flag := toks[i]
				i++
				if (flag == "-u" || flag == "-C" || flag == "--unset" || flag == "--chdir") && i < len(toks) {
					i++
				}
			}
			continue
		case "exec", "nohup", "command", "time":
			i++
			for i < len(toks) && strings.HasPrefix(toks[i], "-") {
				i++
			}
			continue
		case "nice":
			i++
			for i < len(toks) && strings.HasPrefix(toks[i], "-") {
				flag := toks[i]
				i++
				if flag == "-n" && i < len(toks) {
					i++
				}
			}
			continue
		case "timeout":
			i++
			for i < len(toks) && strings.HasPrefix(toks[i], "-") {
				flag := toks[i]
				i++
				if (flag == "-k" || flag == "-s" || flag == "--kill-after" || flag == "--signal") && i < len(toks) {
					i++
				}
			}
			if i < len(toks) {
				i++ // skip duration argument
			}
			continue
		case "uv", "poetry", "pipenv":
			if i+1 < len(toks) && toks[i+1] == "run" {
				i += 2
				for i < len(toks) && strings.HasPrefix(toks[i], "-") {
					flag := toks[i]
					i++
					if (flag == "-p" || flag == "--python" || flag == "--with" || flag == "--directory") && i < len(toks) {
						i++
					}
				}
				continue
			}
			return false
		case "sh", "bash", "zsh", "dash", "ksh":
			i++
			for i < len(toks) && strings.HasPrefix(toks[i], "-") {
				flag := toks[i]
				i++
				if flag == "--" {
					break
				}
				if !strings.HasPrefix(flag, "--") && strings.ContainsRune(flag, 'c') && i < len(toks) {
					return legacyCommandInvokesProtectFiles(toks[i], depth+1)
				}
			}
			return false
		}
		if isPythonInterpreter(base) {
			i++
			for i < len(toks) {
				tok := toks[i]
				if tok == "--" {
					i++
					break
				}
				if tok == "-c" || tok == "-m" || strings.HasPrefix(tok, "-c") || strings.HasPrefix(tok, "-m") {
					return false
				}
				if tok == "-W" || tok == "-X" || tok == "-Q" {
					i += 2
					continue
				}
				if strings.HasPrefix(tok, "-") {
					i++
					continue
				}
				break
			}
			return i < len(toks) && legacyCmdBase(toks[i]) == "protect_files.py"
		}
		return false
	}
	return false
}

// Adapter translates between one coding-agent harness's wire/config protocol
// and Waypoint's canonical hook model.
type Adapter interface {
	// Name is the short CLI harness identifier (e.g. "claude", "antigravity", "gemini-cli", "codex").
	Name() string
	// Aliases are accepted CLI spellings for this harness (e.g. "gemini" for "gemini-cli").
	Aliases() []string
	// Label is the human-facing name shown in setup/doctor output.
	Label() string
	// AgentIdentity is the provider/harness string for X-Waypoint-Agent (e.g. "google/antigravity").
	AgentIdentity() string
	// Caps reports the harness's hook runtime capabilities.
	Caps() Capabilities
	// SchemaVersion bumps whenever this harness's installed hook definition changes.
	SchemaVersion() int
	// ConfigPath returns the user-level hook config file path.
	ConfigPath(home string, getenv func(string) string) string
	// Installed reports whether this harness appears installed on the machine.
	Installed(home string, getenv func(string) string, lookPath func(string) (string, error)) bool
	// Decode parses one wire hook payload from stdin into a canonical Event.
	Decode(raw []byte) (Event, error)
	// Encode serializes a canonical Reply into the harness's stdout JSON (nil for silence).
	Encode(reply Reply) []byte
	// Install adds, updates, or removes Waypoint's hooks in the config file at path.
	Install(path string, opts InstallOpts) (InstallResult, error)
}

// kindEventer is an Adapter whose installed routes each carry one event, so
// the event can be told from --kind when a payload omits its name.
type kindEventer interface {
	EventForKind(kind string) string
}

// FillEventFromKind names ev's event from the hook's --kind when the payload
// left it out and the adapter routes one event per kind.
func FillEventFromKind(a Adapter, ev *Event, kind string) {
	if ev.Event != "" {
		return
	}
	if ke, ok := a.(kindEventer); ok {
		ev.Event = ke.EventForKind(kind)
		if ev.RawEvent == "" {
			ev.RawEvent = ev.Event
		}
	}
}

// EnvSpec describes a harness recognized from shell environment variables,
// even when it does not yet have a full hook Adapter (e.g. OpenCode, Cursor).
type EnvSpec struct {
	Name          string
	Label         string
	AgentIdentity string
	Detect        func(getenv func(string) string) bool
}

var (
	adapters = []Adapter{
		claudeAdapter{},
		antigravityAdapter{},
		geminiAdapter{},
		codexAdapter{},
		opencodeAdapter{},
	}

	envSpecs = []EnvSpec{
		{
			Name:          "claude",
			Label:         "Claude Code",
			AgentIdentity: "anthropic/claude-code",
			Detect:        func(g func(string) string) bool { return g("CLAUDECODE") != "" },
		},
		{
			Name:          "antigravity",
			Label:         "Antigravity",
			AgentIdentity: "google/antigravity",
			Detect: func(g func(string) string) bool {
				return g("ANTIGRAVITY_AGENT") != "" || g("ANTIGRAVITY_CONVERSATION_ID") != ""
			},
		},
		{
			Name:          "gemini-cli",
			Label:         "Gemini CLI",
			AgentIdentity: "google/gemini-cli",
			Detect: func(g func(string) string) bool {
				return g("GEMINI_CLI") != "" || g("GEMINI_SESSION_ID") != ""
			},
		},
		{
			Name:          "opencode",
			Label:         "opencode",
			AgentIdentity: "opencode",
			Detect: func(g func(string) string) bool {
				return g("OPENCODE") != "" || g("OPENCODE_SESSION_ID") != ""
			},
		},
		{
			Name:          "codex",
			Label:         "Codex",
			AgentIdentity: "openai/codex",
			Detect: func(g func(string) string) bool {
				return g("CODEX_SANDBOX") != "" || g("CODEX_SANDBOX_NETWORK_DISABLED") != "" || g("CODEX_THREAD_ID") != ""
			},
		},
	}

	agentByCLI = map[string]string{
		"claude":      "anthropic/claude-code",
		"antigravity": "google/antigravity",
		"gemini":      "google/gemini-cli",
		"gemini-cli":  "google/gemini-cli",
		"codex":       "openai/codex",
		"opencode":    "opencode",
		"cursor":      "cursor",
	}
)

// All returns every registered hook Adapter in display order.
func All() []Adapter {
	out := make([]Adapter, len(adapters))
	copy(out, adapters)
	return out
}

// NonClaude returns every registered hook Adapter other than Claude Code.
func NonClaude() []Adapter {
	var out []Adapter
	for _, a := range adapters {
		if a.Name() != "claude" {
			out = append(out, a)
		}
	}
	return out
}

// ByName looks up a hook Adapter by canonical name or alias (case-insensitive).
func ByName(name string) Adapter {
	n := strings.ToLower(strings.TrimSpace(name))
	for _, a := range adapters {
		if a.Name() == n {
			return a
		}
		for _, al := range a.Aliases() {
			if al == n {
				return a
			}
		}
	}
	return nil
}

// Detect identifies the coding-agent harness running the current shell from
// environment variables. Returns nil when not inside a recognized agent shell.
func Detect(getenv func(string) string) *EnvSpec {
	if getenv == nil {
		return nil
	}
	for i := range envSpecs {
		if envSpecs[i].Detect(getenv) {
			s := envSpecs[i]
			return &s
		}
	}
	return nil
}

// DetectAgent returns the X-Waypoint-Agent identity for the current shell, or "".
func DetectAgent(getenv func(string) string) string {
	if s := Detect(getenv); s != nil {
		return s.AgentIdentity
	}
	return ""
}

// DetectCLI returns the short harness CLI name for the current shell, or "".
func DetectCLI(getenv func(string) string) string {
	if s := Detect(getenv); s != nil {
		return s.Name
	}
	return ""
}

// AgentForCLI maps a short harness CLI name (e.g. "claude", "antigravity",
// "gemini-cli", "gemini", "codex", "opencode") to its agent identity string.
func AgentForCLI(cli string) string {
	return agentByCLI[strings.ToLower(strings.TrimSpace(cli))]
}

// DetectEnvSessionID extracts a native or wrapper session ID from environment
// variables for non-Claude harnesses. When a harness exports its own native
// session/conversation ID that matches what its hooks send (such as
// ANTIGRAVITY_CONVERSATION_ID), that ID is returned verbatim so CLI commands
// and hook events share the exact same agent_sessions row.
func DetectEnvSessionID(getenv func(string) string) (id, cliName string) {
	cliName = DetectCLI(getenv)
	if cliName == "" || cliName == "claude" {
		return "", ""
	}
	// Prefer native IDs that match what the harness passes to hooks on stdin.
	if cliName == "antigravity" {
		if raw := strings.TrimSpace(getenv("ANTIGRAVITY_CONVERSATION_ID")); raw != "" {
			return SanitizeSessionID(raw), cliName
		}
	}
	if cliName == "gemini-cli" {
		if raw := strings.TrimSpace(getenv("GEMINI_SESSION_ID")); raw != "" {
			return SanitizeSessionID(raw), cliName
		}
	}
	if cliName == "codex" {
		if raw := strings.TrimSpace(getenv("CODEX_THREAD_ID")); raw != "" {
			return SanitizeSessionID(raw), cliName
		}
	}
	if cliName == "opencode" {
		if raw := strings.TrimSpace(getenv("OPENCODE_SESSION_ID")); raw != "" {
			return SanitizeSessionID(raw), cliName
		}
	}
	for _, k := range []string{"T3CODE_THREAD_ID", "OPENCODE_SESSION_ID", "CODEX_THREAD_ID", "GEMINI_SESSION_ID"} {
		if s := sanitizeSessionToken(getenv(k)); s != "" {
			out := cliName + "-" + s
			if len(out) > 96 {
				out = out[:96]
			}
			return out, cliName
		}
	}
	return "", cliName
}

// SanitizeSessionID normalizes an external harness session ID so it always
// satisfies Waypoint's transcript/session identifier rule (`^[A-Za-z0-9._-]{1,128}$`)
// and agrees identically across hooks, CLI commands, and usage archiving.
func SanitizeSessionID(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	s := strings.Trim(b.String(), "._-")
	if s == "" {
		sum := sha256.Sum256([]byte(raw))
		return "s-" + hex.EncodeToString(sum[:8])
	}
	if len(s) > 128 {
		sum := sha256.Sum256([]byte(raw))
		s = s[:111] + "-" + hex.EncodeToString(sum[:8])
	}
	return s
}

func sanitizeSessionToken(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if len(s) > 96 {
		s = s[:96]
	}
	return s
}

// SessionEnvVars lists every environment variable that carries an active
// harness session identifier across all supported harnesses. Shared by
// explicitEnvSessionID (wp loop), nestedSession (quota/human-typing guards),
// and AgentEnvVars (StripAgentEnv) so the lists cannot drift.
var SessionEnvVars = []string{
	"WAYPOINT_SESSION",
	"ANTIGRAVITY_CONVERSATION_ID",
	"CLAUDE_CODE_SESSION_ID",
	"CLAUDE_SESSION_ID",
	"CODEX_THREAD_ID",
	"GEMINI_SESSION_ID",
	"OPENCODE_SESSION_ID",
}

// AgentEnvVars lists every environment variable that identifies an agent shell,
// agent session binding, or unattended/runner execution context across all
// supported harnesses. StripAgentEnv removes all of them so human-typed /wp exe
// commands run with clean human identity instead of inheriting agent headers.
var AgentEnvVars = append(append([]string(nil), SessionEnvVars...),
	"CLAUDECODE",
	"CLAUDE_ENV_FILE",
	"ANTIGRAVITY_AGENT",
	"GEMINI_CLI",
	"OPENCODE",
	"CODEX_SANDBOX",
	"CODEX_SANDBOX_NETWORK_DISABLED",
	"WAYPOINT_AGENT",
	"WAYPOINT_PRESTART",
	"WP_TASK",
	"WAYPOINT_FOLLOWUP",
	"WAYPOINT_UNATTENDED",
	"WAYPOINT_RUNNER_JOB",
	"WAYPOINT_RUNNER_READ_ONLY",
	"WAYPOINT_RUNNER_UNREPORTED",
	"WAYPOINT_HEADLESS",
	"WAYPOINT_SLOT_WAITS",
	"WAYPOINT_START_PROMPT_SUM",
)

// StripAgentEnv returns a copy of environ with all harness-detection,
// agent-session, and unattended-runner variables removed.
func StripAgentEnv(environ []string) []string {
	drop := make(map[string]struct{}, len(AgentEnvVars))
	for _, k := range AgentEnvVars {
		drop[k] = struct{}{}
	}
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, rm := drop[k]; rm {
				continue
			}
		}
		out = append(out, kv)
	}
	return out
}

// IsProtectedConfigPath reports whether p is a settings, hook, skill, agent,
// or plugin file belonging to any supported harness whose modification would
// loosen Waypoint's unattended-session guard.
func IsProtectedConfigPath(p, home string, getenv func(string) string) bool {
	if p == "" {
		return false
	}
	p = filepath.Clean(p)
	base := filepath.Base(p)
	dir := filepath.Dir(p)
	dirBase := filepath.Base(dir)

	// Claude Code: project or user settings*.json and user customization dirs.
	claudeDir := ""
	if getenv != nil {
		if d := strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")); d != "" {
			claudeDir = filepath.Clean(d)
		}
	}
	if claudeDir == "" && home != "" {
		claudeDir = filepath.Join(home, ".claude")
	}
	if strings.HasPrefix(base, "settings") && strings.HasSuffix(base, ".json") {
		if dirBase == ".claude" || (claudeDir != "" && dir == claudeDir) {
			return true
		}
	}
	if getenv != nil {
		for _, envKey := range []string{"WP_CLAUDE_SETTINGS", "WP_ANTIGRAVITY_HOOKS", "WP_GEMINI_SETTINGS", "WP_CODEX_HOOKS", "WP_OPENCODE_PLUGIN"} {
			if s := strings.TrimSpace(getenv(envKey)); s != "" && p == filepath.Clean(s) {
				return true
			}
		}
		if d := strings.TrimSpace(getenv("GEMINI_CLI_HOME")); d != "" {
			gdir := filepath.Join(filepath.Clean(d), ".gemini")
			if (dir == gdir && strings.HasPrefix(base, "settings") && strings.HasSuffix(base, ".json")) ||
				withinDir(filepath.Join(gdir, "hooks"), p) ||
				withinDir(filepath.Join(gdir, "plugins"), p) ||
				withinDir(filepath.Join(gdir, "extensions"), p) ||
				withinDir(filepath.Join(gdir, "policies"), p) {
				return true
			}
		}
		if d := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); d != "" {
			if withinDir(filepath.Join(filepath.Clean(d), "opencode"), p) {
				return true
			}
		}
	}
	if home != "" && p == filepath.Join(home, ".claude.json") {
		return true
	}
	if claudeDir != "" {
		for _, d := range []string{"hooks", "commands", "agents", "skills", "plugins"} {
			if withinDir(filepath.Join(claudeDir, d), p) {
				return true
			}
		}
	}

	// Antigravity, Gemini CLI & Codex project-level configs:
	// .agents/hooks.json, .agents/plugins/*/hooks.json, .agent/hooks.json,
	// .codex/hooks.json, .codex/config.toml, .cursor/hooks.json, .gemini/settings*.json.
	if base == "hooks.json" && (dirBase == ".agents" || dirBase == ".agent" || dirBase == ".codex" || dirBase == ".cursor") {
		return true
	}
	if base == "hooks.json" && strings.Contains(filepath.ToSlash(p), "/.agents/plugins/") {
		return true
	}
	if base == "config.toml" && dirBase == ".codex" {
		return true
	}
	if strings.HasPrefix(base, "settings") && strings.HasSuffix(base, ".json") && dirBase == ".gemini" {
		return true
	}
	if base == "cli.json" && dirBase == ".cursor" {
		return true
	}
	if base == "opencode.json" || base == "opencode.jsonc" || dirBase == ".opencode" || strings.Contains(filepath.ToSlash(p), "/.opencode/") {
		return true
	}
	if home != "" {
		geminiDir := filepath.Join(home, ".gemini")
		if p == filepath.Join(geminiDir, "config", "hooks.json") ||
			p == filepath.Join(geminiDir, "mcp_config.json") ||
			withinDir(filepath.Join(geminiDir, "config", "hooks"), p) ||
			withinDir(filepath.Join(geminiDir, "hooks"), p) ||
			withinDir(filepath.Join(geminiDir, "plugins"), p) ||
			withinDir(filepath.Join(geminiDir, "extensions"), p) ||
			withinDir(filepath.Join(geminiDir, "policies"), p) ||
			// Antigravity's settings, skills and workflows, but not brain/,
			// where each conversation's agent writes its task and plan.
			withinDir(filepath.Join(geminiDir, "antigravity"), p) && !withinDir(filepath.Join(geminiDir, "antigravity", "brain"), p) ||
			(dir == geminiDir && strings.HasPrefix(base, "settings") && strings.HasSuffix(base, ".json")) ||
			(dir == filepath.Join(geminiDir, "config") && strings.HasPrefix(base, "settings") && strings.HasSuffix(base, ".json")) {
			return true
		}
		codexDir := filepath.Join(home, ".codex")
		if getenv != nil {
			if d := strings.TrimSpace(getenv("CODEX_HOME")); d != "" {
				codexDir = filepath.Clean(d)
			}
		}
		if p == filepath.Join(codexDir, "hooks.json") ||
			p == filepath.Join(codexDir, "config.toml") ||
			withinDir(filepath.Join(codexDir, "hooks"), p) {
			return true
		}
		if p == filepath.Join(home, ".cursor", "hooks.json") {
			return true
		}
		if withinDir(filepath.Join(home, ".config", "opencode"), p) {
			return true
		}
	}
	return false
}

func withinDir(dir, p string) bool {
	if dir == "" {
		return false
	}
	dir = filepath.Clean(dir)
	p = filepath.Clean(p)
	if p == dir {
		return true
	}
	sep := string(filepath.Separator)
	return strings.HasPrefix(p, strings.TrimRight(dir, sep)+sep)
}

// QuoteArg quotes a binary path for shell hook command strings so special
// characters ($, spaces, quotes) are never expanded.
func QuoteArg(s string) string {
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

// DefaultLookPath wraps exec.LookPath for Adapter.Installed callers.
var DefaultLookPath = exec.LookPath

func dirExists(p string) bool {
	if p == "" {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// configTarget is the file path names once its links are followed, so an
// update lands where a dotfiles link points and the link stays; a link
// whose target doesn't exist yet names the file to create there.
func configTarget(path string) string {
	for range 40 {
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			break
		}
		next, err := os.Readlink(path)
		if err != nil {
			break
		}
		if !filepath.IsAbs(next) {
			next = filepath.Join(filepath.Dir(path), next)
		}
		path = next
	}
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	return filepath.Clean(path)
}

// errConfigChanged: the config file changed between Install reading it and
// writing the update, so the update was not written.
var errConfigChanged = errors.New("changed while wp was updating it, so it was left alone; run the command again")

// writeJSONFile replaces path with v, atomically. prev is the content Install
// read (nil when the file did not exist); if the file no longer holds it, a
// concurrent save would be lost, so nothing is written. The check runs just
// before the rename, with the new content already on disk, but it isn't a
// lock: the harnesses save these files without taking one, so a save that
// lands between the check and the rename is still replaced.
func writeJSONFile(path string, v any, prev []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	f, err := os.CreateTemp(dir, ".wp-hook-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp) // #nosec G703 -- temp file just created
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp) // #nosec G703 -- temp file just created
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp) // #nosec G703 -- temp file just created
		return err
	}
	if !fileHolds(path, prev) {
		_ = os.Remove(tmp) // #nosec G703 -- temp file just created
		return fmt.Errorf("%s %w", path, errConfigChanged)
	}
	if err := os.Rename(tmp, path); err != nil { // #nosec G703 -- atomic replace of user's harness config
		_ = os.Remove(tmp) // #nosec G703 -- temp file just created
		return err
	}
	return nil
}

// hasNoPromptsOption: cmd, a hook command wp wrote, ends with the
// --no-prompts option it appends; an executable path holding the text
// doesn't count.
func hasNoPromptsOption(cmd string) bool {
	return strings.HasSuffix(strings.TrimSpace(cmd), " --no-prompts")
}

// fileHolds: path's content is exactly prev, or path is missing and prev is nil.
func fileHolds(path string, prev []byte) bool {
	cur, err := os.ReadFile(path) // #nosec G304 -- the harness config Install just read
	if errors.Is(err, os.ErrNotExist) {
		return prev == nil
	}
	return err == nil && prev != nil && bytes.Equal(cur, prev)
}

func writeBackupFile(path string, raw []byte) (string, error) {
	base := path + ".bak-" + time.Now().Format("20060102-150405")
	backup := base
	for i := 1; i < 100; i++ {
		f, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304,G703 -- backup beside harness config
		if err == nil {
			_, werr := f.Write(raw)
			cerr := f.Close()
			if werr != nil {
				return "", werr
			}
			return backup, cerr
		}
		if !os.IsExist(err) {
			return "", err
		}
		backup = fmt.Sprintf("%s-%d", base, i)
	}
	return "", fmt.Errorf("could not create unique backup beside %s", path)
}
