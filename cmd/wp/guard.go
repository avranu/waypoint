package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
	"git.jmann.me/claude/waypoint/internal/sandbox"
)

const ruleProtected = "protected"

// guardMode is "deny", "warn" or "off".
func guardMode() string {
	switch m := strings.ToLower(os.Getenv("WP_GUARD")); m {
	case "deny", "warn", "off":
		return m
	}
	return "deny"
}

// guardActive: the session was launched for unattended/automated work or
// autopilot pasted its last prompt — a task session (WP_TASK), a follow-up
// session (WAYPOINT_FOLLOWUP), a runner job and whatever it launches
// (WAYPOINT_UNATTENDED=1), or a person's own session that autopilot is
// driving (WP-277). Gates the PreToolUse command guard and tells the quota
// guard whether automation limits apply when Guard.Person is false (see
// personCanType for whether a person can type to take the session back).
func (c *cli) guardActive(session string) bool {
	return os.Getenv("WP_TASK") != "" || os.Getenv("WAYPOINT_FOLLOWUP") != "" || os.Getenv("WAYPOINT_UNATTENDED") == "1" ||
		c.state.autopilotDriven(session)
}

// unattendedMaxAge is how long a session autopilot marked stays marked
// with no new autopilot prompt; each one marks it afresh.
const unattendedMaxAge = 7 * 24 * time.Hour

// autopilotDriven: autopilot pasted this session's last prompt and no person
// has typed one since (WP-277).
func (s *State) autopilotDriven(session string) bool {
	at, ok := s.Unattended[session]
	return session != "" && ok && time.Since(at) < unattendedMaxAge
}

// noteAttendanceKind runs on every UserPromptSubmit, before anything that needs
// the server: a prompt autopilot pasted (it starts with autopilotPromptMark,
// its review prompt too) marks the session unattended; the next prompt a
// person types clears the mark. Waypoint's other prompts (a keep-warm ping,
// a bare /compact) and Claude Code's own (a background task reporting back)
// leave it as it is. A session autopilot clears or
// restarts gets a new id, marked by the prompt pasted into it.
//
// The quota guard (WP-932) counts from the same prompts: refusal is set
// when automation's prompt reaches a session the guard stopped.
//
// typedKind is set for a prompt the hook already matched to a text Waypoint
// typed (its kind, "" if none or not asked): one of
// Waypoint's own words, with no person's in it (core.TypedWaypointAlone), is
// no person's turn, whatever it says. answered says the lookup got an answer:
// for exactly /compact or /exit, an answer with no match means a person typed
// it, and no answer (or no lookup) means Waypoint did.
func (c *cli) noteAttendanceKind(in hookEventInput, typedKind string, answered bool) (refusal string) {
	id := in.SessionID
	if id == "" {
		return ""
	}
	p := strings.TrimSpace(in.Prompt)
	switch {
	case strings.HasPrefix(p, autopilotPromptMark) || c.isPastedPrompt(id, p):
		if refusal = c.guardPrompt(id, true); refusal != "" {
			if !strings.HasPrefix(p, autopilotPromptMark) {
				refusal = guardMatchRefusal(refusal)
			}
			return refusal
		}
		_ = c.updateState(func(s *State) {
			if s.Unattended == nil {
				s.Unattended = map[string]time.Time{}
			}
			s.Unattended[id] = time.Now()
			for old, at := range s.Unattended {
				if time.Since(at) >= unattendedMaxAge {
					delete(s.Unattended, old)
				}
			}
		})
	case (p == "/compact" || p == "/exit") && (!answered || typedKind != ""):
	case core.IsKeepWarmPing(p) || harnessPromptMark(p) != "" || core.TypedWaypointAlone(typedKind):
	case c.takeRunnerMessage(id, p):
		if c.guardActive(id) || c.guardStopped(id) != "" {
			if refusal = c.guardPrompt(id, true); refusal != "" {
				return guardMatchRefusal(refusal)
			}
		}
	case core.IsNonHumanPrompt(p):
		if c.guardActive(id) || c.guardStopped(id) != "" || !personCanType() {
			if refusal = c.guardPrompt(id, true); refusal != "" {
				return refusal
			}
		}
	default:
		var byAuto bool
		if refusal, byAuto = c.guardUserPrompt(id, p); refusal != "" {
			return refusal
		}
		if !byAuto {
			if _, ok := c.state.Unattended[id]; ok {
				_ = c.updateState(func(s *State) { delete(s.Unattended, id) })
			}
		}
	}
	return ""
}

// guardMessage is what the agent is told: what was refused, and what to do
// instead.
func (h guardHit) message() string {
	way := "File `wp request run \"<the command>\" -d \"why\"` for a person to run it"
	if h.ask {
		way = "File `wp request ask \"<what you need>\" -d \"why\"` (or do it in a session a person drives)"
	}
	what := h.reason
	if h.what != "" {
		what += " (`" + h.what + "`)"
	}
	if h.way != "" {
		return fmt.Sprintf("Waypoint guard (unattended session, WP-ADR10): %s needs a person. %s.", what, h.way)
	}
	return fmt.Sprintf("Waypoint guard (unattended session, WP-ADR10): %s needs a person. %s; `wp release` the task if it can't go on without it.", what, way)
}

// guardOutput is the PreToolUse reply for a refused call in mode.
func guardOutput(mode string, h *guardHit) []byte {
	if h == nil || mode == "off" {
		return nil
	}
	if mode == "deny" {
		return preToolReply("deny", h.message(), "")
	}
	return preToolReply("", "", h.message())
}

// contained: the session runs inside a Contained sandbox (WP-473), so the
// guard leaves to the sandbox's walls what they enforce (walled). Tests set
// sandboxed to say so.
func (c *cli) contained() bool {
	if c.sandboxed != nil {
		return *c.sandboxed
	}
	return sandbox.InContained()
}

// guardCheck judges one tool call; nil lets it through.
func (c *cli) guardCheck(in hookEventInput) *guardHit {
	var ti struct {
		Command      string   `json:"command"`
		Cwd          string   `json:"cwd"`
		FilePath     string   `json:"file_path"`
		FilePaths    []string `json:"file_paths"`
		NotebookPath string   `json:"notebook_path"`
	}
	// Another harness's call is normalized into these keys: when they can't be
	// read, the guard doesn't know what the call does, so it refuses it.
	foreign := in.Harness != "" && in.Harness != "claude"
	if len(in.ToolInput) > 0 && json.Unmarshal(in.ToolInput, &ti) != nil {
		switch in.ToolName {
		case "Bash", "Write", "Edit", "MultiEdit", "NotebookEdit":
			if foreign {
				return hit(ruleGuard, "a call whose arguments the guard can't read", in.ToolName)
			}
		}
		return nil
	}
	cwd := in.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	siteCwd := cwd
	// Codex puts per-call workdir into PreToolUse cwd; pin guardSite to the
	// session's initial directory when recorded so a tool call cannot move
	// its own repository boundary.
	if in.Harness == "codex" && in.SessionID != "" {
		if root := c.sessionRoot(in.SessionID); root != "" {
			siteCwd = root
		}
	}
	origin := sync.OnceValue(func() string { return originURLOf(siteCwd) })
	g := &guard{site: newGuardSite(siteCwd), origin: func() string { return remoteHost(origin()) },
		envHosts:  func() []string { return c.state.envHostsFor(origin()) },
		contained: c.contained()}
	g.dir = realPath(cwd)
	if u, err := url.Parse(c.server()); err == nil {
		g.server = strings.ToLower(u.Hostname())
	}
	switch in.ToolName {
	case "Bash":
		if ti.Command == "" {
			if foreign {
				return hit(ruleGuard, "a shell call whose command the guard can't read", in.ToolName)
			}
			return nil
		}
		if ti.Cwd != "" {
			if p := g.site.resolve(g.dir, ti.Cwd); p != "" {
				g.dir = p
			} else {
				g.lost = true
				if foreign {
					return hit(ruleGuard, "a shell call whose directory the guard can't read", ti.Cwd)
				}
			}
		}
		return g.bashHit(ti.Command)
	case "Write", "Edit", "MultiEdit", "NotebookEdit":
		var paths []string
		raw := ti.FilePath
		if in.ToolName == "NotebookEdit" {
			raw = ti.NotebookPath
		}
		if raw != "" {
			paths = append(paths, raw)
		}
		for _, p := range ti.FilePaths {
			if p != "" && p != raw {
				paths = append(paths, p)
			}
		}
		if len(paths) == 0 {
			if foreign {
				return hit(ruleGuard, "an edit or write whose file path the guard can't read", in.ToolName)
			}
			return nil
		}
		for _, p := range paths {
			// A path that starts with a variable names a place the guard
			// can't see; a $ further on is part of a name (posts.$id.tsx).
			if foreign && strings.HasPrefix(p, "$") && g.site.resolve(g.site.cwd, p) == "" {
				return hit(ruleGuard, "an edit or write whose file path the guard can't read", p)
			}
			if h := g.pathHit(p); h != nil {
				return h
			}
		}
		return nil
	}
	return nil
}

// pathHit checks a file the Write, Edit or NotebookEdit tool is asked to
// write. No shell expands its path, so a $ in it is part of the name; it is
// judged literally from g.dir, and also with a leading ~/ or $HOME/ expanded
// in case a tool expands home prefixes (keeping any remaining $ literal).
func (g *guard) pathHit(raw string) *guardHit {
	if p := g.site.resolveLiteral(g.dir, raw); p != "" {
		if h := g.keep(g.fileHit(p)); h != nil {
			return h
		}
	}
	if exp, ok := g.site.expandHomePrefix(raw); ok {
		if p := g.site.resolveLiteral(g.dir, exp); p != "" {
			if h := g.keep(g.fileHit(p)); h != nil {
				return h
			}
		}
	}
	return nil
}

// fileHit judges a path the file tools write.
func (g *guard) fileHit(p string) *guardHit {
	switch {
	case loosensGuard(p):
		return hit(ruleGuard, "changing agent settings, hooks or skills", p)
	case isWaypointState(p):
		return hit(ruleGuard, stateWhy, p)
	case isHostPath(p):
		return hit(ruleHost, "writing into the host's system directories", p)
	case !g.site.confined(p):
		h := hit(ruleRepo, "writing outside this session's repository", p)
		h.ask = true
		return h
	}
	return nil
}

// evalHookGuard evaluates one canonical PreToolUse event for nudge refusals
// and unattended-session guard rules, returning a canonical harness.Reply
// plus a postWrite callback for guard/nudge logging so stdout is written first.
func evalHookGuard(c *cli, in hookEventInput) (harness.Reply, func()) {
	mode := guardMode()
	if kind, text := c.hookRefusalFor(in); kind != "" {
		var h *guardHit
		if mode != "off" && c.guardActive(in.SessionID) {
			h = c.guardCheck(in)
		}
		problems := []string{text}
		if h != nil {
			problems = append(problems, h.message())
		}
		return harness.Reply{Event: harness.EventPreToolUse, Decision: "deny", Reason: strings.Join(problems, " ")}, func() {
			if h != nil {
				c.logGuard(in, mode, h, hookCountWait(hookGuardTimeout))
			}
			c.countNudge(kind, hookCountWait(hookGuardTimeout))
		}
	}
	if protRep, ok := evalProtectedPreTool(in); ok {
		protHit := protectedGuardHit(in, protRep)
		if protRep.Decision == "deny" {
			return protRep, func() {
				c.logGuard(in, mode, protHit, hookCountWait(hookGuardTimeout))
			}
		}
		// Warn mode: still run unattended guardCheck below so hard guard
		// refusals aren't masked, and combine any advisory context. Log both
		// distinct rule hits when both protected-file and unattended rules fire.
		if mode != "off" && c.guardActive(in.SessionID) {
			if h := c.guardCheck(in); h != nil {
				post := func() {
					c.logGuard(in, mode, protHit, hookCountWait(hookGuardTimeout))
					c.logGuard(in, mode, h, hookCountWait(hookGuardTimeout))
				}
				c.claimWait(in)
				return harness.Reply{Event: harness.EventPreToolUse, Context: joinParts(protRep.Context, h.message())}, post
			}
		}
		c.claimWait(in)
		return protRep, func() {
			c.logGuard(in, mode, protHit, hookCountWait(hookGuardTimeout))
		}
	}
	if mode == "off" || !c.guardActive(in.SessionID) {
		c.claimWait(in)
		return harness.Reply{}, nil
	}
	h := c.guardCheck(in)
	if h == nil {
		c.claimWait(in)
		return harness.Reply{}, nil
	}
	if mode != "deny" {
		c.claimWait(in)
	}
	post := func() { c.logGuard(in, mode, h, hookCountWait(hookGuardTimeout)) }
	if mode == "deny" {
		return harness.Reply{Event: harness.EventPreToolUse, Decision: "deny", Reason: h.message()}, post
	}
	return harness.Reply{Event: harness.EventPreToolUse, Context: h.message()}, post
}

// evalGuardUnreadable returns a refusal Reply and postWrite callback when a
// PreToolUse payload could not be decoded and an unattended session is active.
func (c *cli) evalGuardUnreadable(why error) (harness.Reply, func()) {
	mode := guardMode()
	if mode == "off" {
		return harness.Reply{}, nil
	}
	active := c.guardActive("")
	for id := range c.state.Unattended {
		active = active || c.state.autopilotDriven(id)
	}
	if !active {
		return harness.Reply{}, nil
	}
	h := hit(ruleGuard, "a call the guard can't read ("+why.Error()+")", "")
	post := func() {
		c.logGuard(hookEventInput{}, mode, h, hookCountWait(hookGuardTimeout))
		c.countNudge("guard_unreadable", hookCountWait(hookGuardTimeout))
	}
	if mode == "deny" {
		return harness.Reply{Event: harness.EventPreToolUse, Decision: "deny", Reason: h.message()}, post
	}
	return harness.Reply{Event: harness.EventPreToolUse, Context: h.message()}, post
}

// hookClaudeGuard handles one PreToolUse event; never fails. First the
// nudge refusals (hookRefusal, WP-1411), in every session whatever the guard
// mode: they live here because this hook's timeout is 10 s and the nudge's
// is 2 s, and Claude Code lets the call through when a hook is cancelled.
// Then, silent unless the session is unattended (and the mode isn't off), the
// guard's own refusals.
func hookClaudeGuard(c *cli, stdin io.Reader, stdout io.Writer) {
	var in hookEventInput
	if err := decodeGuardInput(stdin, &in); err != nil {
		rep, post := c.evalGuardUnreadable(err)
		writeClaudeReply(stdout, rep)
		if post != nil {
			post()
		}
		return
	}
	rep, post := evalHookGuard(c, in)
	writeClaudeReply(stdout, rep)
	if post != nil {
		post()
	}
}

// guardInputMax is the most of a call the guard reads: a Write of a whole
// file is that large.
const guardInputMax = 4 << 20

// decodeGuardInput reads one PreToolUse call. A call over guardInputMax or
// that isn't JSON is an error the caller must answer, not skip: it is exactly
// what a guard that fails open lets through (a 4.2 MB Write to
// .claude/settings.json was allowed).
func decodeGuardInput(stdin io.Reader, in *hookEventInput) error {
	b, err := io.ReadAll(io.LimitReader(stdin, guardInputMax+1))
	if err != nil {
		return fmt.Errorf("it couldn't be read: %w", err)
	}
	if len(b) > guardInputMax {
		return fmt.Errorf("it is over %d MB", guardInputMax>>20)
	}
	if err := json.Unmarshal(b, in); err != nil {
		return fmt.Errorf("it isn't JSON: %w", err)
	}
	return nil
}

const (
	// guardLogMax: past this size guard.log moves to guard.log.1 (replacing
	// the one before) and a new one starts, so between 4 and 8 MB of
	// refusals are kept. Each line holds the whole call (WP-860).
	guardLogMax = 4 << 20
	// guardLogWhatMax bounds one call's text: a heredoc can carry a whole
	// file. Past it the line says how long the call was.
	guardLogWhatMax = 64 << 10
)

// protectedGuardHit builds a guardHit for a PreToolUse protected-file refusal
// or warning so it is logged to guard.log with a stable rule, reason, and
// matched relative path.
func protectedGuardHit(in hookEventInput, protRep harness.Reply) *guardHit {
	msg := protRep.Reason
	if msg == "" {
		msg = protRep.Context
	}
	reason := "editing a protected file"
	matched := ""
	switch {
	case strings.Contains(msg, "could not verify repo protected paths"):
		reason = "could not verify repo protected paths"
	case strings.Contains(msg, "could not verify protected paths"):
		reason = "could not verify protected paths"
	default:
		if after, ok := strings.CutPrefix(msg, "Waypoint protected-file guard: "); ok {
			for _, suffix := range []string{
				" is read by every session and protected from direct agent edits.",
				" is a protected CI/governance path and cannot be edited directly by agents.",
			} {
				if rel, _, ok := strings.Cut(after, suffix); ok {
					matched = strings.TrimSpace(rel)
					break
				}
			}
		}
	}
	if matched == "" {
		matched = strings.Join(extractEditTargets(in.ToolName, in.ToolInput), ", ")
	}
	return hit(ruleProtected, reason, matched)
}

const (
	// guardRedactNamePat matches secret-bearing key or flag suffixes (e.g.
	// API_KEY, DB_PASSWORD, client-secret, pass, pwd, auth, passphrase,
	// oauth2-bearer, invite_token) without matching benign counters/metadata
	// like token_count or bypass.
	guardRedactNamePat         = `(?:[\w-]*?(?:token|secret(?:[_-]?key)?|passw(?:or)?d|passphrase|api[_-]?key|apikey|access[_-]?key|private[_-]?key|(?:signing|encryption|master|auth|session|client|app|webhook|service)[_-]?key|authorization|credential|cookie|invite[_-]?(?:token|code))|(?:[\w-]*[_-])?(?:pass|pwd|auth|bearer))`
	guardRedactNameOrInvitePat = `(?:` + guardRedactNamePat + `|\binvite)`

	// guardDoubleQuotedBody matches the interior of a shell or JSON double-
	// quoted string, keeping backslash escapes such as \" and \\ intact.
	guardDoubleQuotedBody = `(?:\\[^\r\n]|[^"\\\r\n])*`

	// guardQuotedVal matches a single- or double-quoted value.
	guardQuotedVal = `(?:'[^']*'|"` + guardDoubleQuotedBody + `")`

	// guardUnquotedWord matches one unquoted shell word, keeping backslash-
	// escaped characters (including `\ ` spaces, `\;`, `\"`, `\'`, `\\`) as
	// part of the value while stopping at unescaped whitespace or shell/query
	// separators.
	guardUnquotedWord = `(?:\\[^\r\n]|[^\s"'&;|\)\\])+\\?`

	// guardEscapedJSONBody matches the interior of a JSON string nested inside
	// a bash double-quoted argument (`\"...\"`). Inside bash double quotes,
	// `\\\\` is an escaped JSON backslash, `\\\"` is an escaped JSON quote,
	// `\\x`/`\x` are other escapes, and a lone `\"` (4m+1 backslashes) ends
	// the JSON string.
	guardEscapedJSONBody = `(?:\\\\\\\\|\\\\\\"|\\\\[^"\\\r\n]|\\[^"\\\r\n]|[^"\\\r\n])*`

	// guardCookiePairUnquot matches an unquoted cookie value and any following
	// semicolon-separated `name=value` cookie pairs (including `\ ` / `\;`
	// escapes) without swallowing a following shell command like `; sudo ...`
	// or a following URL argument.
	guardCookiePairUnquot = `(?:\\[^;\r\n]|[^\s\r\n'"&;|)\\])+(?:\\?;(?:\\?\s)*(?:\\[^;\r\n]|[^\s\r\n'"&;|=)\\])+=(?:\\[^;\r\n]|[^\s\r\n'"&;|)\\])*)*`
)

var (
	guardEscapedJSONRE   = lazyre.New(`(?i)(\\"` + guardRedactNameOrInvitePat + `\\"\s*:\s*\\")(` + guardEscapedJSONBody + `)(\\")`)
	guardQuotedAssignRE  = lazyre.New(`(?i)((?:["']` + guardRedactNameOrInvitePat + `["']\s*:\s*|` + guardRedactNamePat + `(?:\s*=\s*|:\s*)|\binvite\s*=\s*))` + guardQuotedVal)
	guardQuotedFlagRE    = lazyre.New(`(?i)(--` + guardRedactNameOrInvitePat + `(?:\s+|=))` + guardQuotedVal)
	guardQuotedLitRE     = lazyre.New(`'[^']*'|"` + guardDoubleQuotedBody + `"`)
	guardSingleFormKVRE  = lazyre.New(`(?i)(^|[&;?]\s*)(` + guardRedactNameOrInvitePat + `\s*=)([^&;]+)`)
	guardDoubleFormKVRE  = lazyre.New(`(?i)(^|[&;?]\s*)(` + guardRedactNameOrInvitePat + `\s*=)((?:\\[^\r\n]|[^&;\\])+)`)
	guardAuthHeaderRE    = lazyre.New(`(?i)(\bauthorization["']?\s*[=:]\s*["']?(?:bearer|basic|token|negotiate|ntlm|apikey)\s+)` + guardUnquotedWord)
	guardBearerRE        = lazyre.New(`(?i)(\bbearer\s+)(` + guardUnquotedWord + `)`)
	guardBasicCredRE     = lazyre.New(`(?i)(\bbasic\s+)([A-Za-z0-9+/]{8,}={0,2})`)
	guardCookieEscapedRE = lazyre.New(`(?i)(\\"\s*(?:set-)?cookie\s*:\s*)(` + guardEscapedJSONBody + `)(\\")`)
	guardCookieSingleRE  = lazyre.New(`(?i)(^|[^\\])('\s*(?:set-)?cookie\s*:\s*)[^'\r\n]+(')`)
	guardCookieDoubleRE  = lazyre.New(`(?i)(^|[^\\])("\s*(?:set-)?cookie\s*:\s*)(?:\\[^\r\n]|[^"\\\r\n])+(")`)
	guardCookieUnquotRE  = lazyre.New(`(?i)(\b(?:set-)?cookie["']?\s*:(?:\\?\s)*)(` + guardCookiePairUnquot + `)`)
	guardCookieContRE    = lazyre.New(`^(?:\\?;(?:\\?\s)*(?:\\[^;\r\n]|[^\s\r\n'"&;|=)\\])+=(?:\\[^;\r\n]|[^\s\r\n'"&;|)\\])*)+`)
	guardCookieAfterEsc  = lazyre.New(`^(?:\s*(?:\\[^;\r\n]|[^\s\r\n'"&;|=)\\])+=(?:\\[^;\r\n]|[^\s\r\n'"&;|)\\])*(?:\\?;(?:\\?\s)*(?:\\[^;\r\n]|[^\s\r\n'"&;|=)\\])+=(?:\\[^;\r\n]|[^\s\r\n'"&;|)\\])*)*)`)
	guardInvitePathRE    = lazyre.New(`(?i)(/(?:auth/)?(?:invite|invites|reset)/)[^\s"'?&#/]{6,}`)
	guardUnquotedSecRE   = lazyre.New(`(?i)(` + guardRedactNamePat + `\s*[=:]\s*|(?:^|[?&\s])invite\s*=\s*|--` + guardRedactNameOrInvitePat + `(?:\s+|=))(?:(?:bearer|basic|token|negotiate|ntlm)\s+)?(` + guardUnquotedWord + `)`)
	guardWPTokenRE       = lazyre.New(`\bwp[tsda]_[A-Za-z0-9_-]{8,}`)
	guardTruncURLPassRE  = lazyre.New("(://[^\\s/:@]+:)([^\\s/@]*[^\\s/@0-9][^\\s/@]*|[0-9]{6,})\u2026")
	guardTruncJWTRE      = lazyre.New("\\beyJ[A-Za-z0-9_-]{10,}\\.[A-Za-z0-9_-]{5,}(?:\\.[A-Za-z0-9_-]*)?\u2026")
	guardPortLikeRE      = lazyre.New(`^(?:\d+(?::\d+)?(?:/(?:tcp|udp))?|\d{1,3}(?:\.\d{1,3}){3}:\d+:\d+)$`)
)

var (
	guardPassPTools = map[string]bool{
		"mysql": true, "mariadb": true, "mysqldump": true, "mysqladmin": true,
		"mysqlimport": true, "mysqlshow": true, "sshpass": true,
		"mongo": true, "mongosh": true, "mongodump": true, "mongorestore": true,
		"mongoexport": true, "mongoimport": true, "cqlsh": true,
		"mosquitto_pub": true, "mosquitto_sub": true, "rabbitmqadmin": true,
		"7z": true, "7za": true, "7zr": true, "psexec": true, "evil-winrm": true,
	}
	guardPassUpperPTools = map[string]bool{
		"sqlcmd": true, "ipmitool": true, "unzip": true, "zip": true,
		"mosquitto_pub": true, "mosquitto_sub": true,
	}
	guardPassWTools = map[string]bool{
		"ldapsearch": true, "ldapmodify": true, "ldapadd": true,
		"ldapdelete": true, "ldappasswd": true, "ldapwhoami": true,
	}
	guardNonPassPTools = map[string]bool{
		"curl": true, "wget": true, "psql": true, "pg_dump": true, "pg_restore": true,
		"pg_basebackup": true, "docker": true, "podman": true, "nerdctl": true,
		"ssh": true, "scp": true, "sftp": true, "rsync": true, "git": true,
		"mkdir": true, "cp": true, "mv": true, "rm": true, "tar": true,
		"nc": true, "ncat": true, "socat": true, "lsof": true, "kill": true,
		"ps": true, "npx": true, "npm": true, "pnpm": true, "yarn": true, "bun": true,
		"tsc": true, "vitest": true, "playwright": true, "pytest": true, "go": true,
		"echo": true, "printf": true, "grep": true, "rg": true, "sed": true, "awk": true, "cat": true,
	}
	guardDockerNonLoginSubcmds = map[string]bool{
		"run": true, "exec": true, "create": true, "compose": true, "build": true,
		"ps": true, "logs": true, "inspect": true, "cp": true, "rm": true,
		"pull": true, "push": true, "images": true, "volume": true, "network": true,
	}
	guardShellCmds = map[string]bool{
		"bash": true, "sh": true, "zsh": true, "dash": true, "ksh": true, "ash": true, "su": true,
	}
)

type guardShellWord struct {
	start, end int
	val        string
}

type guardRedactionSpan struct {
	start, end int
	repl       string
}

func isGuardEnvAssign(word string) bool {
	eq := strings.IndexByte(word, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := word[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' || (i > 0 && c >= '0' && c <= '9')
		if !ok {
			return false
		}
	}
	return true
}

func isGuardShellSep(c byte) bool {
	switch c {
	case ';', '&', '|', '\n', '\r', '(', ')', '`':
		return true
	}
	return false
}

func scanGuardWord(s string, i int) guardShellWord {
	start := i
	var val strings.Builder
	for i < len(s) {
		c := s[i]
		switch {
		case c == '\'':
			i++
			for i < len(s) && s[i] != '\'' {
				val.WriteByte(s[i])
				i++
			}
			if i < len(s) {
				i++
			}
		case c == '"':
			i++
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) && s[i+1] != '\n' && s[i+1] != '\r' {
					val.WriteByte(s[i+1])
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					break
				}
				val.WriteByte(s[i])
				i++
			}
		case c == '\\':
			if i+1 < len(s) && s[i+1] != '\n' && s[i+1] != '\r' {
				val.WriteByte(s[i+1])
				i += 2
			} else {
				val.WriteByte(c)
				i++
			}
		case c == ' ' || c == '\t' || isGuardShellSep(c):
			return guardShellWord{start: start, end: i, val: val.String()}
		case c == '$' && i+1 < len(s) && s[i+1] == '(':
			return guardShellWord{start: start, end: i, val: val.String()}
		default:
			val.WriteByte(c)
			i++
		}
	}
	return guardShellWord{start: start, end: i, val: val.String()}
}

func redactValueSpan(s string, valStart, valEnd int, keepUserPrefix, allowBareToken bool) (guardRedactionSpan, bool) {
	if valStart >= valEnd {
		return guardRedactionSpan{}, false
	}
	raw := s[valStart:valEnd]
	inStart, inEnd := valStart, valEnd
	if raw[0] == '\'' || raw[0] == '"' {
		inStart++
		if len(raw) >= 2 && raw[len(raw)-1] == raw[0] {
			inEnd--
		}
	}
	if inStart >= inEnd {
		return guardRedactionSpan{}, false
	}
	if keepUserPrefix {
		inner := s[inStart:inEnd]
		colon := strings.IndexByte(inner, ':')
		if colon < 0 {
			if !allowBareToken {
				return guardRedactionSpan{}, false
			}
			return guardRedactionSpan{start: inStart, end: inEnd, repl: "***"}, true
		}
		if colon+1 >= len(inner) {
			return guardRedactionSpan{}, false
		}
		return guardRedactionSpan{start: inStart + colon + 1, end: inEnd, repl: "***"}, true
	}
	return guardRedactionSpan{start: inStart, end: inEnd, repl: "***"}, true
}

func extendUnquotedCookieEnd(s string, valStart, valEnd int) int {
	if valStart >= valEnd || valEnd >= len(s) {
		return valEnd
	}
	raw := s[valStart:valEnd]
	if raw[0] == '\'' || raw[0] == '"' {
		return valEnd
	}
	end := valEnd
	if strings.HasSuffix(raw, `\;`) {
		if loc := guardCookieAfterEsc.FindStringIndex(s[end:]); loc != nil && loc[1] > 0 {
			end += loc[1]
		}
	}
	if loc := guardCookieContRE.FindStringIndex(s[end:]); loc != nil && loc[1] > 0 {
		end += loc[1]
	}
	return end
}

// matchShortFlag checks whether single-dash token raw (at byte offset wordStart
// in s) invokes flag (either alone, attached as -fVAL / -f=VAL, or at the end
// of a short-flag bundle like -sSu / -sSb when allowBundle is true). Returns
// matched, separate (value is in the next word), and valStart (for attached
// values).
func matchShortFlag(raw string, wordStart int, flag byte, allowBundle bool, bundleChars string) (matched, separate bool, valStart int) {
	if len(raw) < 2 || raw[0] != '-' || raw[1] == '-' {
		return false, false, 0
	}
	if raw[1] == flag {
		if len(raw) == 2 {
			return true, true, 0
		}
		if raw[2] == '=' {
			return true, false, wordStart + 3
		}
		return true, false, wordStart + 2
	}
	if !allowBundle {
		return false, false, 0
	}
	for k := 1; k < len(raw); k++ {
		if raw[k] == flag {
			if k == len(raw)-1 {
				return true, true, 0
			}
			if raw[k+1] == '=' {
				return true, false, wordStart + k + 2
			}
			return true, false, wordStart + k + 1
		}
		if !strings.ContainsRune(bundleChars, rune(raw[k])) {
			return false, false, 0
		}
	}
	return false, false, 0
}

func looksLikeNonPasswordFlagVal(val string) bool {
	if val == "" || strings.HasPrefix(val, "-") {
		return true
	}
	if guardPortLikeRE.MatchString(val) {
		return true
	}
	low := strings.ToLower(val)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		return true
	}
	return strings.HasPrefix(val, "/") || strings.HasPrefix(val, "./") || strings.HasPrefix(val, "../") || strings.HasPrefix(val, "~/")
}

func isUnquotedFlagWord(s string, w guardShellWord) bool {
	if w.start >= w.end {
		return false
	}
	return s[w.start] == '-'
}

func unescapeDoubleQuotedWithMap(s string, start, end int) (string, []int) {
	var b strings.Builder
	pos := make([]int, 0, end-start+1)
	for i := start; i < end; {
		if s[i] == '\\' && i+1 < end {
			switch s[i+1] {
			case '"', '\\', '$', '`':
				pos = append(pos, i)
				b.WriteByte(s[i+1])
				i += 2
				continue
			}
		}
		pos = append(pos, i)
		b.WriteByte(s[i])
		i++
	}
	pos = append(pos, end)
	return b.String(), pos
}

func collectGuardShellFlagSpans(s string, spans *[]guardRedactionSpan, depth int) {
	if depth > 4 {
		return
	}
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || isGuardShellSep(s[i])) {
			i++
		}
		if i < len(s) && s[i] == '$' && i+1 < len(s) && s[i+1] == '(' {
			i += 2
			continue
		}
		if i >= len(s) {
			break
		}
		var words []guardShellWord
		for i < len(s) {
			for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
				i++
			}
			if i >= len(s) || isGuardShellSep(s[i]) {
				break
			}
			if s[i] == '$' && i+1 < len(s) && s[i+1] == '(' {
				break
			}
			w := scanGuardWord(s, i)
			if w.end == i {
				i++
				break
			}
			words = append(words, w)
			i = w.end
		}
		if len(words) > 0 {
			if jump := redactGuardCommand(s, words, spans, depth); jump > i {
				i = jump
			}
		}
	}
}

func redactGuardCommand(s string, words []guardShellWord, spans *[]guardRedactionSpan, depth int) int {
	idx := 0
	for idx < len(words) {
		if isGuardEnvAssign(words[idx].val) {
			idx++
			continue
		}
		if isUnquotedFlagWord(s, words[idx]) {
			break
		}
		base := strings.ToLower(filepath.Base(words[idx].val))
		switch base {
		case "sudo", "doas", "pkexec", "run0":
			idx++
			for idx < len(words) {
				v := words[idx].val
				if v == "--" {
					idx++
					break
				}
				if isGuardEnvAssign(v) {
					idx++
					continue
				}
				if !isUnquotedFlagWord(s, words[idx]) {
					break
				}
				switch v {
				case "-u", "-g", "-C", "-D", "-R", "-T", "-h", "-p", "-r", "-t", "--user", "--group", "--chdir", "--host", "--prompt":
					idx += 2
				default:
					idx++
				}
			}
		case "env":
			idx++
			for idx < len(words) {
				v := words[idx].val
				if v == "--" {
					idx++
					break
				}
				if isGuardEnvAssign(v) {
					idx++
					continue
				}
				if !isUnquotedFlagWord(s, words[idx]) {
					break
				}
				switch v {
				case "-u", "-C", "-S", "--unset", "--chdir", "--split-string":
					idx += 2
				default:
					idx++
				}
			}
		case "nohup", "command", "exec", "time":
			idx++
			for idx < len(words) && isUnquotedFlagWord(s, words[idx]) {
				v := words[idx].val
				if v == "--" {
					idx++
					break
				}
				if base == "exec" && v == "-a" {
					idx += 2
					continue
				}
				idx++
			}
		case "timeout":
			idx++
			for idx < len(words) && isUnquotedFlagWord(s, words[idx]) {
				v := words[idx].val
				if v == "--" {
					idx++
					break
				}
				switch v {
				case "-k", "-s", "--kill-after", "--signal":
					idx += 2
				default:
					idx++
				}
			}
			if idx < len(words) {
				idx++ // duration
			}
		case "nice", "ionice", "stdbuf", "xargs":
			idx++
			for idx < len(words) && isUnquotedFlagWord(s, words[idx]) {
				v := words[idx].val
				if v == "--" {
					idx++
					break
				}
				switch v {
				case "-n", "-c", "-i", "-o", "-e", "-I", "-L", "-P", "-d", "-E", "-s", "-a":
					idx += 2
				default:
					idx++
				}
			}
		case "sshpass":
			idx++
			for idx < len(words) && isUnquotedFlagWord(s, words[idx]) {
				w := words[idx]
				raw := s[w.start:w.end]
				if raw == "--" {
					idx++
					break
				}
				if matched, sep, vStart := matchShortFlag(raw, w.start, 'p', false, ""); matched {
					if sep {
						if idx+1 < len(words) && !isUnquotedFlagWord(s, words[idx+1]) {
							if sp, ok := redactValueSpan(s, words[idx+1].start, words[idx+1].end, false, false); ok {
								*spans = append(*spans, sp)
							}
							idx += 2
							continue
						}
						idx++
						continue
					}
					if sp, ok := redactValueSpan(s, vStart, w.end, false, false); ok {
						*spans = append(*spans, sp)
					}
					idx++
					continue
				}
				switch raw {
				case "-f", "-d":
					idx += 2
				default:
					idx++
				}
			}
		default:
			goto doneWrappers
		}
	}
doneWrappers:
	if idx >= len(words) {
		return 0
	}
	cmd := ""
	args := words[idx:]
	if !isUnquotedFlagWord(s, words[idx]) {
		cmd = strings.ToLower(filepath.Base(words[idx].val))
		args = words[idx+1:]
	}

	// Recurse into shell -c '...' / -c "..." arguments (e.g. bash -c "curl -u ...").
	if guardShellCmds[cmd] {
		for j := 0; j < len(args); j++ {
			raw := s[args[j].start:args[j].end]
			if raw == "--" {
				break
			}
			if matched, sep, _ := matchShortFlag(raw, args[j].start, 'c', true, "abefhiklmnpuvxBCHPT"); matched && sep && j+1 < len(args) {
				scriptW := args[j+1]
				scriptRaw := s[scriptW.start:scriptW.end]
				if len(scriptRaw) >= 2 && scriptRaw[0] == '\'' && scriptRaw[len(scriptRaw)-1] == '\'' {
					var inner []guardRedactionSpan
					collectGuardShellFlagSpans(s[scriptW.start+1:scriptW.end-1], &inner, depth+1)
					for _, sp := range inner {
						*spans = append(*spans, guardRedactionSpan{
							start: scriptW.start + 1 + sp.start,
							end:   scriptW.start + 1 + sp.end,
							repl:  sp.repl,
						})
					}
				} else if len(scriptRaw) >= 2 && scriptRaw[0] == '"' && scriptRaw[len(scriptRaw)-1] == '"' {
					unesc, posMap := unescapeDoubleQuotedWithMap(s, scriptW.start+1, scriptW.end-1)
					var inner []guardRedactionSpan
					collectGuardShellFlagSpans(unesc, &inner, depth+1)
					for _, sp := range inner {
						if sp.start >= 0 && sp.end <= len(posMap)-1 {
							*spans = append(*spans, guardRedactionSpan{
								start: posMap[sp.start],
								end:   posMap[sp.end],
								repl:  sp.repl,
							})
						}
					}
				}
				break
			}
		}
		return 0
	}

	isLoginSubcmd := false
	hasUserFlag := false
	firstPositional := ""
	for _, w := range args {
		v := w.val
		if v == "--" {
			break
		}
		if isUnquotedFlagWord(s, w) {
			if v == "-u" || v == "-U" || v == "--user" || v == "--username" ||
				strings.HasPrefix(v, "--user=") || strings.HasPrefix(v, "--username=") {
				hasUserFlag = true
			}
			continue
		}
		low := strings.ToLower(v)
		if firstPositional == "" {
			firstPositional = low
		}
		if low == "login" || low == "auth" {
			isLoginSubcmd = true
		}
	}
	if (cmd == "docker" || cmd == "podman" || cmd == "nerdctl") && guardDockerNonLoginSubcmds[firstPositional] {
		isLoginSubcmd = false
	}
	if guardNonPassPTools[cmd] && cmd != "docker" && cmd != "podman" && cmd != "nerdctl" {
		isLoginSubcmd = false
	}
	pIsPassword := guardPassPTools[cmd] || isLoginSubcmd
	pIsFallback := !pIsPassword && hasUserFlag && cmd != "" && !guardNonPassPTools[cmd]
	seenLoginOrAuth := false
	maxJump := 0

	for j := 0; j < len(args); j++ {
		w := args[j]
		raw := s[w.start:w.end]
		val := w.val
		if raw == "--" {
			break
		}
		if !isUnquotedFlagWord(s, w) {
			low := strings.ToLower(val)
			if low == "login" || low == "auth" {
				seenLoginOrAuth = true
			}
			continue
		}

		// Long flags recognized on any command: --user, --proxy-user, --cookie.
		if val == "--user" || val == "--proxy-user" {
			if j+1 < len(args) {
				if sp, ok := redactValueSpan(s, args[j+1].start, args[j+1].end, true, false); ok {
					*spans = append(*spans, sp)
				}
				j++
			}
			continue
		}
		if strings.HasPrefix(val, "--user=") || strings.HasPrefix(val, "--proxy-user=") {
			if eq := strings.IndexByte(raw, '='); eq >= 0 {
				if sp, ok := redactValueSpan(s, w.start+eq+1, w.end, true, false); ok {
					*spans = append(*spans, sp)
				}
			}
			continue
		}
		if val == "--cookie" {
			if j+1 < len(args) {
				next := args[j+1]
				if strings.Contains(next.val, "=") {
					end := extendUnquotedCookieEnd(s, next.start, next.end)
					if end > maxJump {
						maxJump = end
					}
					if sp, ok := redactValueSpan(s, next.start, end, false, false); ok {
						*spans = append(*spans, sp)
					}
				}
				j++
			}
			continue
		}
		if strings.HasPrefix(val, "--cookie=") {
			if eq := strings.IndexByte(raw, '='); eq >= 0 {
				vStart := w.start + eq + 1
				if strings.Contains(s[vStart:w.end], "=") {
					end := extendUnquotedCookieEnd(s, vStart, w.end)
					if end > maxJump {
						maxJump = end
					}
					if sp, ok := redactValueSpan(s, vStart, end, false, false); ok {
						*spans = append(*spans, sp)
					}
				}
			}
			continue
		}

		// curl short credential & cookie flags: -u, -U (--proxy-user), -b (--cookie).
		if cmd == "curl" {
			const curlBoolFlags = "sSfLkiIvgNOJRq460123G#:"
			if matched, sep, vStart := matchShortFlag(raw, w.start, 'u', true, curlBoolFlags); matched {
				if sep {
					if j+1 < len(args) {
						if sp, ok := redactValueSpan(s, args[j+1].start, args[j+1].end, true, false); ok {
							*spans = append(*spans, sp)
						}
						j++
					}
				} else if sp, ok := redactValueSpan(s, vStart, w.end, true, false); ok {
					*spans = append(*spans, sp)
				}
				continue
			}
			if matched, sep, vStart := matchShortFlag(raw, w.start, 'U', true, curlBoolFlags); matched {
				if sep {
					if j+1 < len(args) {
						if sp, ok := redactValueSpan(s, args[j+1].start, args[j+1].end, true, false); ok {
							*spans = append(*spans, sp)
						}
						j++
					}
				} else if sp, ok := redactValueSpan(s, vStart, w.end, true, false); ok {
					*spans = append(*spans, sp)
				}
				continue
			}
			if matched, sep, vStart := matchShortFlag(raw, w.start, 'b', true, curlBoolFlags); matched {
				if sep {
					if j+1 < len(args) {
						next := args[j+1]
						if strings.Contains(next.val, "=") {
							end := extendUnquotedCookieEnd(s, next.start, next.end)
							if end > maxJump {
								maxJump = end
							}
							if sp, ok := redactValueSpan(s, next.start, end, false, false); ok {
								*spans = append(*spans, sp)
							}
						}
						j++
					}
				} else if strings.Contains(s[vStart:w.end], "=") {
					end := extendUnquotedCookieEnd(s, vStart, w.end)
					if end > maxJump {
						maxJump = end
					}
					if sp, ok := redactValueSpan(s, vStart, end, false, false); ok {
						*spans = append(*spans, sp)
					}
				}
				continue
			}
		}

		// HTTPie / xh short auth flags: -a (user:pass or bare token) and -u (user:pass).
		if cmd == "http" || cmd == "https" || cmd == "httpie" || cmd == "xh" {
			const httpieBoolFlags = "bhvfjFIdcSq"
			if matched, sep, vStart := matchShortFlag(raw, w.start, 'a', true, httpieBoolFlags); matched {
				if sep {
					if j+1 < len(args) && !isUnquotedFlagWord(s, args[j+1]) {
						if sp, ok := redactValueSpan(s, args[j+1].start, args[j+1].end, true, true); ok {
							*spans = append(*spans, sp)
						}
						j++
					}
				} else if sp, ok := redactValueSpan(s, vStart, w.end, true, true); ok {
					*spans = append(*spans, sp)
				}
				continue
			}
			if matched, sep, vStart := matchShortFlag(raw, w.start, 'u', true, httpieBoolFlags); matched {
				if sep {
					if j+1 < len(args) {
						if sp, ok := redactValueSpan(s, args[j+1].start, args[j+1].end, true, false); ok {
							*spans = append(*spans, sp)
						}
						j++
					}
				} else if sp, ok := redactValueSpan(s, vStart, w.end, true, false); ok {
					*spans = append(*spans, sp)
				}
				continue
			}
		}

		// Short password flags: -p, -P, -a (redis-cli/valkey-cli), -w (ldap*).
		activePassP := guardPassPTools[cmd] || (isLoginSubcmd && seenLoginOrAuth)
		if activePassP || pIsFallback {
			if matched, sep, vStart := matchShortFlag(raw, w.start, 'p', false, ""); matched {
				if sep {
					if j+1 < len(args) && !isUnquotedFlagWord(s, args[j+1]) {
						if activePassP || !looksLikeNonPasswordFlagVal(args[j+1].val) {
							if sp, ok := redactValueSpan(s, args[j+1].start, args[j+1].end, false, false); ok {
								*spans = append(*spans, sp)
							}
						}
						j++
					}
				} else if activePassP || !looksLikeNonPasswordFlagVal(s[vStart:w.end]) {
					if sp, ok := redactValueSpan(s, vStart, w.end, false, false); ok {
						*spans = append(*spans, sp)
					}
				}
				continue
			}
		}
		if guardPassUpperPTools[cmd] {
			if matched, sep, vStart := matchShortFlag(raw, w.start, 'P', false, ""); matched {
				if sep {
					if j+1 < len(args) && !isUnquotedFlagWord(s, args[j+1]) {
						if sp, ok := redactValueSpan(s, args[j+1].start, args[j+1].end, false, false); ok {
							*spans = append(*spans, sp)
						}
						j++
					}
				} else if sp, ok := redactValueSpan(s, vStart, w.end, false, false); ok {
					*spans = append(*spans, sp)
				}
				continue
			}
		}
		if cmd == "redis-cli" || cmd == "valkey-cli" {
			if matched, sep, vStart := matchShortFlag(raw, w.start, 'a', false, ""); matched {
				if sep {
					if j+1 < len(args) && !isUnquotedFlagWord(s, args[j+1]) {
						if sp, ok := redactValueSpan(s, args[j+1].start, args[j+1].end, false, false); ok {
							*spans = append(*spans, sp)
						}
						j++
					}
				} else if sp, ok := redactValueSpan(s, vStart, w.end, false, false); ok {
					*spans = append(*spans, sp)
				}
				continue
			}
		}
		if guardPassWTools[cmd] {
			if matched, sep, vStart := matchShortFlag(raw, w.start, 'w', false, ""); matched {
				if sep {
					if j+1 < len(args) && !isUnquotedFlagWord(s, args[j+1]) {
						if sp, ok := redactValueSpan(s, args[j+1].start, args[j+1].end, false, false); ok {
							*spans = append(*spans, sp)
						}
						j++
					}
				} else if sp, ok := redactValueSpan(s, vStart, w.end, false, false); ok {
					*spans = append(*spans, sp)
				}
				continue
			}
		}
	}
	return maxJump
}

func redactGuardShellFlags(s string) string {
	var spans []guardRedactionSpan
	collectGuardShellFlagSpans(s, &spans, 0)
	if len(spans) == 0 {
		return s
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end > spans[j].end
	})
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for _, sp := range spans {
		if sp.start < last || sp.start > sp.end || sp.end > len(s) {
			continue
		}
		b.WriteString(s[last:sp.start])
		b.WriteString(sp.repl)
		last = sp.end
	}
	b.WriteString(s[last:])
	return b.String()
}

func redactQuotedFormArgs(s string) string {
	return guardQuotedLitRE.ReplaceAllStringFunc(s, func(lit string) string {
		if len(lit) <= 2 || !strings.ContainsRune(lit, '=') {
			return lit
		}
		q := lit[:1]
		inner := lit[1 : len(lit)-1]
		var out string
		if q == "'" {
			out = guardSingleFormKVRE.ReplaceAllString(inner, "${1}${2}***")
		} else {
			out = guardDoubleFormKVRE.ReplaceAllString(inner, "${1}${2}***")
		}
		if out == inner {
			return lit
		}
		return q + out + q
	})
}

func redactKeepingEscapedClose(re *lazyre.Regexp, s string) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		sub := re.FindStringSubmatch(m)
		if len(sub) < 3 {
			return m
		}
		if strings.HasSuffix(sub[2], `\"`) {
			return sub[1] + `***\"`
		}
		return sub[1] + "***"
	})
}

func redactQuotedSecretMatch(re *lazyre.Regexp, s string) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		sub := re.FindStringSubmatch(m)
		if len(sub) < 2 {
			return m
		}
		prefix := sub[1]
		quoted := m[len(prefix):]
		if len(quoted) <= 2 {
			return m
		}
		q := quoted[:1]
		return prefix + q + "***" + q
	})
}

func looksLikeBase64Cred(s string) bool {
	if strings.ContainsAny(s, "=+/") {
		return true
	}
	var hasUpperAfterFirst, hasLower, hasDigit bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			if i > 0 {
				hasUpperAfterFirst = true
			}
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= '0' && c <= '9':
			hasDigit = true
		}
	}
	return (hasUpperAfterFirst && hasLower) || (hasDigit && (hasUpperAfterFirst || hasLower))
}

func looksLikeBearerToken(s string) bool {
	if strings.HasPrefix(s, "-") && (len(s) <= 3 || strings.HasPrefix(s, "--")) {
		return false
	}
	if len(s) >= 12 {
		return true
	}
	if strings.ContainsAny(s, "-_.+/=:") {
		return true
	}
	var hasDigit, hasUpperAfterFirst bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
		} else if i > 0 && c >= 'A' && c <= 'Z' {
			hasUpperAfterFirst = true
		}
	}
	return hasDigit || hasUpperAfterFirst
}

// redactGuardLogText scrubs credentials from command/argument/reason text
// before writing it to guard.log while preserving command structure, rule, and
// reason clarity.
func redactGuardLogText(s string, known ...string) string {
	if s == "" {
		return s
	}
	for _, k := range known {
		if len(k) >= 8 && strings.Contains(s, k) {
			s = strings.ReplaceAll(s, k, "***")
		}
	}
	s = pemKeyRE.ReplaceAllString(s, pemKeyRepl)
	s = replaceStep(s, redactStep{urlPasswordRE, func(sub []string) string { return sub[1] + "***@" }}, nil)
	s = guardTruncURLPassRE.ReplaceAllString(s, "${1}***\u2026")
	s = replaceStep(s, redactStep{urlUserRE, func(sub []string) string { return blankURLUser(sub[0]) }}, nil)
	s = replaceStep(s, redactStep{digestAuthRE, func(sub []string) string { return sub[1] + "***" }}, nil)
	s = guardEscapedJSONRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := guardEscapedJSONRE.FindStringSubmatch(m)
		if len(sub) < 4 || sub[2] == "" {
			return m
		}
		return sub[1] + "***" + sub[3]
	})
	s = guardCookieEscapedRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := guardCookieEscapedRE.FindStringSubmatch(m)
		if len(sub) < 4 || sub[2] == "" {
			return m
		}
		return sub[1] + "***" + sub[3]
	})
	s = guardCookieSingleRE.ReplaceAllString(s, "${1}${2}***${3}")
	s = guardCookieDoubleRE.ReplaceAllString(s, "${1}${2}***${3}")
	s = redactGuardShellFlags(s)
	s = redactQuotedSecretMatch(guardQuotedAssignRE, s)
	s = redactQuotedSecretMatch(guardQuotedFlagRE, s)
	s = redactQuotedFormArgs(s)
	s = guardAuthHeaderRE.ReplaceAllString(s, "${1}***")
	s = replaceStep(s, redactStep{schemeAuthRE, func(sub []string) string { return sub[1] + "***" }}, nil)
	s = guardBearerRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := guardBearerRE.FindStringSubmatch(m)
		if len(sub) < 3 || !looksLikeBearerToken(sub[2]) {
			return m
		}
		return sub[1] + "***"
	})
	s = guardBasicCredRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := guardBasicCredRE.FindStringSubmatch(m)
		if len(sub) < 3 || !looksLikeBase64Cred(sub[2]) {
			return m
		}
		return sub[1] + "***"
	})
	s = redactKeepingEscapedClose(guardCookieUnquotRE, s)
	s = guardInvitePathRE.ReplaceAllString(s, "${1}***")
	s = redactKeepingEscapedClose(guardUnquotedSecRE, s)
	s = guardWPTokenRE.ReplaceAllString(s, "***")
	s = guardTruncJWTRE.ReplaceAllString(s, "***\u2026")
	return replaceStep(s, redactStep{tokenLikeRE, func([]string) string { return "***" }}, nil)
}

// logGuard appends one line to guard.log in the config directory: when,
// which session, task and directory, which rule, the part that matched, and
// the whole call that was refused (WP-860: a log that kept only the start of
// the command couldn't say why most refusals happened). Local only.
func (c *cli) logGuard(in hookEventInput, mode string, h *guardHit, wait time.Duration) {
	if c.dir == "" {
		return
	}
	what := h.what
	var ti struct {
		Command      string   `json:"command"`
		FilePath     string   `json:"file_path"`
		FilePaths    []string `json:"file_paths"`
		NotebookPath string   `json:"notebook_path"`
		URL          string   `json:"url"`
	}
	_ = json.Unmarshal(in.ToolInput, &ti)
	switch {
	case ti.Command != "":
		what = ti.Command
	case ti.FilePath != "":
		what = ti.FilePath
	case ti.NotebookPath != "":
		what = ti.NotebookPath
	case len(ti.FilePaths) > 0:
		what = strings.Join(ti.FilePaths, ", ")
	case ti.URL != "":
		what = ti.URL
	}
	tok := c.token()
	what = redactGuardLogText(what, tok)
	matched := redactGuardLogText(h.what, tok)
	reason := redactGuardLogText(h.reason, tok)
	e := map[string]any{"time": time.Now().UTC().Format(time.RFC3339), "session_id": in.SessionID,
		"tool": in.ToolName, "mode": mode, "rule": h.rule, "reason": reason, "matched": matched, "what": what}
	if len(what) > guardLogWhatMax {
		e["what"], e["what_bytes"] = strings.ToValidUTF8(what[:guardLogWhatMax], ""), len(what)
	}
	if len(matched) > guardLogWhatMax {
		e["matched"] = strings.ToValidUTF8(matched[:guardLogWhatMax], "")
	}
	if in.Cwd != "" {
		e["cwd"] = in.Cwd
	}
	if task := os.Getenv("WP_TASK"); task != "" {
		e["task"] = task
	}
	line, err := json.Marshal(e)
	if err != nil {
		return
	}
	path := filepath.Join(c.dir, "guard.log")
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return
	}
	locked := false
	if lf, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600); err == nil { // #nosec G304 -- our own state directory
		defer func() { _ = lf.Close() }()
		for deadline := time.Now().Add(wait); ; time.Sleep(10 * time.Millisecond) {
			if ok, err := slotTryLock(lf); ok {
				locked = true
				break
			} else if err != nil {
				locked = true
				break
			} else if time.Now().After(deadline) {
				break
			}
		}
	}
	if locked {
		rotateGuardLog(path, len(line)+1, guardLogMax)
	} else {
		rotateGuardLog(path, len(line)+1, 2*guardLogMax)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- our own state directory
	if err != nil {
		return
	}
	_, _ = f.Write(append(line, '\n'))
	_ = f.Close()
}

// rotateGuardLog moves guard.log to guard.log.1 when adding n bytes would
// take it past limit. Lines are never cut.
func rotateGuardLog(path string, n int, limit int64) {
	st, err := os.Stat(path)
	if err != nil || st.Size()+int64(n) <= limit {
		return
	}
	_ = os.Rename(path, path+".1")
}
