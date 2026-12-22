package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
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
	// API_KEY, DB_PASSWORD, client-secret, pass, pwd, auth, invite_token)
	// without matching benign counters/metadata like token_count or bypass.
	guardRedactNamePat         = `(?:[\w-]*?(?:token|secret(?:[_-]?key)?|passw(?:or)?d|api[_-]?key|apikey|access[_-]?key|private[_-]?key|authorization|credential|cookie|invite[_-]?(?:token|code))|(?:[\w-]*[_-])?(?:pass|pwd|auth))`
	guardRedactNameOrInvitePat = `(?:` + guardRedactNamePat + `|\binvite)`
)

var (
	guardEscapedJSONRE   = lazyre.New(`(?i)(\\"` + guardRedactNameOrInvitePat + `\\"\s*:\s*\\")((?:\\\\|\\[^"]|[^"\\])*)(\\")`)
	guardQuotedAssignRE  = lazyre.New(`(?i)((?:["']` + guardRedactNameOrInvitePat + `["']\s*:\s*|` + guardRedactNamePat + `(?:\s*=\s*|:\s+)|\binvite\s*=\s*))(?:'[^']*'|"(?:\\.|[^"\\])*")`)
	guardQuotedFlagRE    = lazyre.New(`(?i)(--` + guardRedactNameOrInvitePat + `(?:\s+|=))(?:'[^']*'|"(?:\\.|[^"\\])*")`)
	guardSingleFormArgRE = lazyre.New(`(?i)('(?:[^'&;]*&)*` + guardRedactNameOrInvitePat + `\s*=)([^'&;]+)`)
	guardDoubleFormArgRE = lazyre.New(`(?i)("(?:[^"&;]*&)*` + guardRedactNameOrInvitePat + `\s*=)([^"&;]+)`)
	guardAuthHeaderRE    = lazyre.New(`(?i)(\bauthorization["']?\s*[=:]\s*["']?(?:bearer|basic|token|negotiate|ntlm|apikey)\s+)[^\s"']+`)
	guardBearerRE        = lazyre.New(`(?i)(\bbearer\s+)([^\s"']+)`)
	guardBasicCredRE     = lazyre.New(`(?i)(\bbasic\s+)([A-Za-z0-9+/]{8,}={0,2})`)
	guardCurlUserQRE     = lazyre.New(`(?i)((?:^|\s)--user(?:=|\s+)|\b(?:curl|wget|http|httpie)\b[^;&|\n]*?\s-[a-zA-Z]*u\s*)(?:'([^':\s]+:)[^']+'|"([^":\s]+:)(?:\\.|[^"\\])+")`)
	guardCurlUserURE     = lazyre.New(`(?i)((?:^|\s)--user(?:=|\s+)|\b(?:curl|wget|http|httpie)\b[^;&|\n]*?\s-[a-zA-Z]*u\s*)([^:\s"']+:)\S+`)
	guardMysqlPassQRE    = lazyre.New(`(?i)(\b(?:mysql|mariadb|mysqldump)\b[^;&|\n]*?\s-p)(?:'[^']*'|"(?:\\.|[^"\\])*")`)
	guardMysqlPassURE    = lazyre.New(`(?i)(\b(?:mysql|mariadb|mysqldump)\b[^;&|\n]*?\s-p)([^\s"'&;|\)]+)`)
	guardSshpassQRE      = lazyre.New(`(?i)(\bsshpass\b[^;&|\n]*?\s-p\s*)(?:'[^']*'|"(?:\\.|[^"\\])*")`)
	guardSshpassURE      = lazyre.New(`(?i)(\bsshpass\b[^;&|\n]*?\s-p\s*)([^\s"'&;|\)]+)`)
	guardCookieSingleRE  = lazyre.New(`(?i)('[^'\r\n;&|]*\bcookie\s*:\s*)[^'\r\n]+(')`)
	guardCookieDoubleRE  = lazyre.New(`(?i)("[^"\r\n;&|]*\bcookie\s*:\s*)[^"\r\n]+(")`)
	guardCookieUnquotRE  = lazyre.New(`(?i)(\bcookie["']?\s*:\s*)[^\r\n'"&;|]+`)
	guardInvitePathRE    = lazyre.New(`(?i)(/(?:auth/)?(?:invite|invites|reset)/)[^\s"'?&#/]{6,}`)
	guardUnquotedSecRE   = lazyre.New(`(?i)(` + guardRedactNamePat + `\s*[=:]\s*|(?:^|[?&\s])invite\s*=\s*|--` + guardRedactNameOrInvitePat + `(?:\s+|=))(?:(?:bearer|basic|token|negotiate|ntlm)\s+)?([^\s"'&;|\)]+)`)
	guardWPTokenRE       = lazyre.New(`\bwp[tsda]_[A-Za-z0-9_-]{8,}`)
	guardTruncURLPassRE  = lazyre.New("(://[^\\s/:@]+:)([^\\s/@]*[^\\s/@0-9][^\\s/@]*|[0-9]{6,})\u2026")
	guardTruncJWTRE      = lazyre.New("\\beyJ[A-Za-z0-9_-]{10,}\\.[A-Za-z0-9_-]{5,}(?:\\.[A-Za-z0-9_-]*)?\u2026")
)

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
	s = redactQuotedSecretMatch(guardQuotedAssignRE, s)
	s = redactQuotedSecretMatch(guardQuotedFlagRE, s)
	s = guardSingleFormArgRE.ReplaceAllString(s, "${1}***")
	s = guardDoubleFormArgRE.ReplaceAllString(s, "${1}***")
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
	s = guardCurlUserQRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := guardCurlUserQRE.FindStringSubmatch(m)
		if len(sub) < 4 {
			return m
		}
		prefix := sub[1]
		quoted := m[len(prefix):]
		q := quoted[:1]
		user := sub[2]
		if user == "" {
			user = sub[3]
		}
		return prefix + q + user + "***" + q
	})
	s = guardCurlUserURE.ReplaceAllString(s, "${1}${2}***")
	s = redactQuotedSecretMatch(guardMysqlPassQRE, s)
	s = guardMysqlPassURE.ReplaceAllString(s, "${1}***")
	s = redactQuotedSecretMatch(guardSshpassQRE, s)
	s = guardSshpassURE.ReplaceAllString(s, "${1}***")
	s = guardCookieSingleRE.ReplaceAllString(s, "${1}***${2}")
	s = guardCookieDoubleRE.ReplaceAllString(s, "${1}***${2}")
	s = guardCookieUnquotRE.ReplaceAllString(s, "${1}***")
	s = guardInvitePathRE.ReplaceAllString(s, "${1}***")
	s = guardUnquotedSecRE.ReplaceAllString(s, "${1}***")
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
