package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// PromptOriginInteractiveHook identifies a prompt captured on the server from
// a trusted interactive session UserPromptSubmit hook.
const PromptOriginInteractiveHook = "interactive_hook"

// T3DelegatedTaskMark is the canonical harness prefix for T3 Code's
// delegated-task wakeup notifications (WP-2536).
const T3DelegatedTaskMark = "Delegated task node:delegated-task:"

// HumanPrompt is a server-verified, verbatim human prompt captured from an
// interactive coding session and linked to an item an agent wrote during that
// turn (WP-2352). It is attached strictly on the server from the calling
// session's verified prompt record and never accepted from client input.
type HumanPrompt struct {
	ID          int64     `json:"id"`
	SessionID   int64     `json:"session_id"`
	By          *UserRef  `json:"by,omitempty"`
	Harness     string    `json:"harness,omitempty"`
	Origin      string    `json:"origin"`
	Text        string    `json:"text,omitempty"`
	TextSHA256  string    `json:"text_sha256,omitempty"`
	Truncated   bool      `json:"truncated,omitempty"`
	OriginalLen int       `json:"original_len,omitempty"`
	TextHidden  bool      `json:"text_hidden,omitempty"`
	At          time.Time `json:"at"`
}

var (
	// t3SystemPromptRE matches T3 Code's system/agent/automated prompt headers
	// at the start of a turn (optionally preceded by <t3_code_instructions>
	// and <user_request>). T3 Code injects [T3 Code: ...] headers for
	// delegated agent messages, scheduled runs, webhooks, workflow/swarm
	// prompts, and system notifications — never for direct human-typed input.
	t3SystemPromptRE = lazyre.New(`(?is)^(?:<t3_code_instructions>.*?</t3_code_instructions>\s*)?(?:<user_request>\s*)?\[T3 Code:`)

	// t3UserRequestWrapRE unwraps Antigravity/ACP's T3 Code wrapper around a
	// verified human prompt once non-human headers have already been ruled out.
	t3UserRequestWrapRE = lazyre.New(`(?s)^(?:<t3_code_instructions>.*?</t3_code_instructions>\s*)?<user_request>\s*(.*?)\s*</user_request>(?:\s*<runtime_info>.*?</runtime_info>)?\s*$`)

	// t3DelegatedTaskWakeupRE matches the header T3 Code's parent-thread wakeup
	// prompt starts with when an async delegate_task child completes or fails
	// (WP-2536). It reads text whose lines are kept apart (promptLines), and
	// the header is one line: the task's id, its title in brackets (which may
	// hold one more pair, "(Review (v2): details)"), the child thread and a
	// status. A person's prompt that starts "Delegated task #12 (auth) failed."
	// and quotes ") in child thread thr-1 [failed]" paragraphs later is theirs,
	// not a wakeup (audit 5223.3).
	t3DelegatedTaskWakeupRE = lazyre.New(`^(?:<t3_code_instructions>(?s:.*?)</t3_code_instructions>\s*)?(?:<user_request>\s*)?(?:Delegated task node:delegated-task:|Delegated task \S+(?: \((?:[^()\n]|\([^()\n]*\))*\))? in child thread \S+ \[[a-zA-Z0-9_-]+\])`)

	// extraNonHumanPromptPrefixes are harness/agent-to-agent/automation
	// prompt prefixes beyond HarnessPromptMarks that must never be treated as
	// authentic interactive human prompts.
	extraNonHumanPromptPrefixes = []string{
		"<teammate-message",
		"<subagent-message",
		"<agent-notification>",
		"<SYSTEM_MESSAGE>",
		"[SYSTEM_MESSAGE]",
		"[Message] timestamp=",
		"Waypoint babysitter:",
		"Waypoint's babysitter:",
	}
)

// UnwrapT3UserRequest strips any pasted_content wrapper and T3 Code's
// optional <t3_code_instructions>/<user_request>/<runtime_info> envelope.
func UnwrapT3UserRequest(text string) string {
	p := strings.TrimSpace(pasteText(text))
	if p == "" {
		return ""
	}
	if m := t3UserRequestWrapRE.FindStringSubmatch(p); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return p
}

func unwrapT3UserRequest(text string) string { return UnwrapT3UserRequest(text) }

// promptLines normalises text a line at a time (NormalisePrompt) and joins the
// lines that aren't empty with "\n", so a pattern can tell what one line of a
// prompt says from what a later paragraph says.
func promptLines(text string) string {
	lines := strings.Split(text, "\n")
	out := lines[:0:0]
	for _, l := range lines {
		if l = NormalisePrompt(l); l != "" {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// isDelegatedTaskWakeup reports whether text is a T3 Code delegated-task
// wakeup notification delivered back to the parent thread when an async
// delegate_task child completes or fails (WP-2536).
func isDelegatedTaskWakeup(text string) bool {
	p := promptLines(pasteText(text))
	if p == "" {
		return false
	}
	if t3DelegatedTaskWakeupRE.MatchString(p) {
		return true
	}
	if inner := promptLines(unwrapT3UserRequest(text)); inner != "" && inner != p {
		return t3DelegatedTaskWakeupRE.MatchString(inner)
	}
	return false
}

// isTransientBackgroundNotification reports whether prompt is a background
// shell/task completion notification within the current turn rather than a
// brand-new prompt from another agent or automation.
func isTransientBackgroundNotification(text string) bool {
	p := NormalisePrompt(unwrapT3UserRequest(text))
	return strings.HasPrefix(p, "<task-notification>")
}

// IsNonHumanPrompt reports whether prompt text carries a known harness,
// delegated-agent, subagent, teammate, autopilot, or Waypoint automation
// marker indicating it was not interactively typed by a human user.
// Callers must run this on the raw/unwrapped prompt BEFORE any display
// extraction. Fails closed on any matching non-human marker.
func IsNonHumanPrompt(text string) bool {
	p := strings.TrimSpace(pasteText(text))
	if p == "" {
		return false
	}
	if IsDelegatedPrompt(p) || t3SystemPromptRE.MatchString(p) || isDelegatedTaskWakeup(p) {
		return true
	}
	norm := NormalisePrompt(p)
	if norm == "" {
		return false
	}
	if IsKeepWarmPing(norm) || strings.HasPrefix(norm, AutopilotPromptMark) || isHarnessPrompt(p) {
		return true
	}
	// Strip leading <t3_code_instructions> / <user_request> wrapper to also
	// catch autopilot/harness/agent markers delivered through T3 Code / ACP.
	inner := unwrapT3UserRequest(p)
	if inner != p {
		innerNorm := NormalisePrompt(inner)
		if IsKeepWarmPing(innerNorm) || strings.HasPrefix(innerNorm, AutopilotPromptMark) || isHarnessPrompt(inner) {
			return true
		}
	}
	for _, pref := range extraNonHumanPromptPrefixes {
		if strings.HasPrefix(p, pref) || strings.HasPrefix(inner, pref) || strings.HasPrefix(norm, pref) {
			return true
		}
	}
	return false
}

// isNonHumanHookPrompt is the single source of truth shared by attendance
// (warmPromptStarted) and verified human-prompt provenance so prompt_typed and
// active_human_prompt_id never disagree on whether a hook prompt came from an
// agent, subagent, runner, or automation. It does not judge whether the words
// were recorded: a withheld (--no-prompts) prompt a person typed still counts
// as theirs for attendance, while provenance, which needs the verbatim text,
// rejects it separately (prompt_withheld).
func isNonHumanHookPrompt(actor *Actor, ev *HookEvent) bool {
	if ev == nil {
		return true
	}
	if actor != nil && (actor.RunnerJob != 0 || actor.Automation != nil || actor.Prestart || actor.MCP) {
		return true
	}
	if ev.NonHumanPrompt || ev.Task != "" || ev.SpawnedBy != "" || ev.AgentID != "" ||
		isReviewAgentType(ev.AgentType) || ev.ReadOnly {
		return true
	}
	return IsNonHumanPrompt(ev.Prompt)
}

// isSlashControlPrompt reports whether prompt is a bare session control
// command (/compact, /exit, /keep, /wp ...) rather than a substantive human
// instruction.
func isSlashControlPrompt(text string) bool {
	p := unwrapT3UserRequest(text)
	if p == "" {
		return false
	}
	low := strings.ToLower(p)
	return low == "/compact" || low == "/exit" || low == "/keep" || strings.HasPrefix(low, "/wp ") || SessionCommand(p) != ""
}

// extractVerbatimHumanPrompt returns the stored prompt text, its full-text
// SHA-256 hex digest (computed BEFORE any clipping), whether it was clipped to
// sessionPromptMax runes, and its original rune length. If the harness wrapped
// the human's text in T3 Code's <t3_code_instructions>/<user_request> envelope,
// it extracts the verbatim inner <user_request> text.
func extractVerbatimHumanPrompt(raw string) (body, fullSHA string, truncated bool, origLen int) {
	p := unwrapT3UserRequest(raw)
	if p == "" {
		return "", "", false, 0
	}
	origLen = utf8.RuneCountInString(p)
	fullSHA = promptBodySHA256(p)
	if origLen > sessionPromptMax {
		return clipRunes(p, sessionPromptMax), fullSHA, true, origLen
	}
	return p, fullSHA, false, origLen
}

func promptBodySHA256(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// FormatHumanPromptMeta returns the canonical one-line attribution header for
// a verified human prompt, shared by core comment formatting and API text
// renderers so limits and formatting stay aligned.
func FormatHumanPromptMeta(hp *HumanPrompt) string {
	if hp == nil {
		return ""
	}
	asker := "a person"
	if hp.By != nil {
		asker = cmp(hp.By.DisplayName, hp.By.Username)
	}
	suffix := ""
	if hp.Truncated {
		suffix = fmt.Sprintf(", truncated from %d chars", hp.OriginalLen)
	}
	if hp.SessionID != 0 {
		return fmt.Sprintf("Verified human prompt (by %s in session #%d on %s%s)", asker, hp.SessionID, hp.At.Format("2006-01-02 15:04"), suffix)
	}
	return fmt.Sprintf("Verified human prompt (by %s on %s%s)", asker, hp.At.Format("2006-01-02 15:04"), suffix)
}

// recordSessionPromptProvenance classifies a UserPromptSubmit event strictly
// on the server and either records an immutable verified human prompt (setting
// agent_sessions.active_human_prompt_id), leaves the active prompt intact for
// transient in-turn notifications, or clears active_human_prompt_id = NULL so
// non-human turns fail closed (WP-2352).
func (s *Service) recordSessionPromptProvenance(ctx context.Context, t *tx, actor *Actor, x *AgentSession, ev *HookEvent, at int64, posted sql.NullInt64) error {
	clearActive := func(reason string) error {
		if s.log != nil {
			var sessID int64
			if x != nil {
				sessID = x.ID
			}
			s.log.DebugContext(ctx, "human prompt provenance rejected", "session", sessID, "reason", reason)
		}
		if x == nil {
			return nil
		}
		_, err := t.ExecContext(ctx, `UPDATE agent_sessions SET active_human_prompt_id = NULL, delegation_human_prompt_id = NULL WHERE id = ?`, x.ID)
		return err
	}
	if ev == nil {
		return clearActive("nil_event")
	}
	// Quiet housekeeping commands (/compact, keep-warm) happen inside or
	// beside a turn without starting a new human or non-human turn.
	if ev.typed == TypedCompact || ev.typed == TypedKeepWarm || IsKeepWarmPing(ev.Prompt) {
		return nil
	}
	pTrim := unwrapT3UserRequest(ev.Prompt)
	if strings.EqualFold(pTrim, "/compact") || strings.EqualFold(pTrim, "/keep") {
		return nil
	}
	// Transient background-task notifications (<task-notification>) preserve
	// the active human prompt ONLY while the human's turn is still open; if
	// the turn already stopped (idle/ended or active_human_prompt_id cleared),
	// fail closed and clear.
	if isTransientBackgroundNotification(ev.Prompt) {
		if x == nil || x.State == SessionEnded || x.stored == SessionIdle || x.stored == SessionEnded || x.EndedAt != nil {
			return clearActive("post_stop_task_notification")
		}
		var activeID sql.NullInt64
		if err := t.QueryRowContext(ctx, `SELECT active_human_prompt_id FROM agent_sessions WHERE id = ?`, x.ID).Scan(&activeID); err != nil {
			return err
		}
		if !activeID.Valid {
			return clearActive("post_stop_task_notification")
		}
		return nil
	}
	if strings.EqualFold(pTrim, "/exit") || ev.typed == TypedExit {
		return clearActive("exit_command")
	}
	// T3 Code delegated-task wakeups arrive when an async delegate_task child
	// completes or fails (WP-2536). Never record them in session_human_prompts;
	// instead preserve (mid-turn) or restore (post-Stop) the session's
	// uninterrupted verified human prompt after re-verifying all bindings.
	if isDelegatedTaskWakeup(ev.Prompt) {
		if actor == nil || actor.User == nil || actor.User.ID == 0 ||
			actor.TokenAgent != "" || actor.Restricted() || actor.RunnerJob != 0 ||
			actor.MCP || actor.Automation != nil || actor.Prestart ||
			x == nil || x.Kind == SessionTask || x.State == SessionEnded || x.stored == SessionEnded || x.EndedAt != nil ||
			sessionState(x.stored, x.LastSeenAt.UnixMilli(), s.nowMS()) == SessionEnded ||
			ev.PromptWithheld || ev.typed != "" ||
			(posted.Valid && at-posted.Int64 <= postedEcho.Milliseconds()) ||
			ev.Task != "" || ev.SpawnedBy != "" || ev.AgentID != "" ||
			isReviewAgentType(ev.AgentType) || ev.ReadOnly {
			return clearActive("delegated_task_wakeup_ineligible")
		}
		var spawnedBy string
		var activeID, delegID sql.NullInt64
		if err := t.QueryRowContext(ctx, `SELECT spawned_by, active_human_prompt_id, delegation_human_prompt_id FROM agent_sessions WHERE id = ?`, x.ID).
			Scan(&spawnedBy, &activeID, &delegID); err != nil {
			return err
		}
		if spawnedBy != "" {
			return clearActive("spawned_session")
		}
		verifyPrompt := func(promptID int64) (bool, error) {
			var hpSessionID, hpUserID, hpCreatedAt sql.NullInt64
			var hpTokenID int64
			err := t.QueryRowContext(ctx, `SELECT session_id, user_id, token_id, created_at FROM session_human_prompts WHERE id = ?`, promptID).
				Scan(&hpSessionID, &hpUserID, &hpTokenID, &hpCreatedAt)
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			if !hpSessionID.Valid || hpSessionID.Int64 != x.ID || !hpUserID.Valid || hpUserID.Int64 != actor.User.ID || hpTokenID != actor.TokenID {
				return false, nil
			}
			var autoPrompted sql.NullInt64
			if err := t.QueryRowContext(ctx, `SELECT max(created_at) FROM session_events WHERE session_id = ? AND kind = 'prompt' AND typed_kind != '' AND typed_kind NOT IN (?, ?)`,
				x.ID, TypedCompact, TypedKeepWarm).Scan(&autoPrompted); err != nil {
				return false, err
			}
			if autoPrompted.Valid && (!hpCreatedAt.Valid || autoPrompted.Int64 >= hpCreatedAt.Int64) {
				return false, nil
			}
			var endedAt sql.NullInt64
			if err := t.QueryRowContext(ctx, `SELECT max(created_at) FROM session_events WHERE session_id = ? AND kind = 'ended'`,
				x.ID).Scan(&endedAt); err != nil {
				return false, err
			}
			if endedAt.Valid && (!hpCreatedAt.Valid || endedAt.Int64 > hpCreatedAt.Int64) {
				return false, nil
			}
			return true, nil
		}
		if activeID.Valid {
			ok, err := verifyPrompt(activeID.Int64)
			if err != nil {
				return err
			}
			if !ok {
				return clearActive("delegated_task_wakeup_mismatch")
			}
			return nil
		}
		if !delegID.Valid {
			return nil
		}
		ok, err := verifyPrompt(delegID.Int64)
		if err != nil {
			return err
		}
		if !ok {
			return clearActive("delegated_task_wakeup_mismatch")
		}
		if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET active_human_prompt_id = ? WHERE id = ?`, delegID.Int64, x.ID); err != nil {
			return err
		}
		if s.log != nil {
			s.log.DebugContext(ctx, "human prompt provenance restored for delegated task wakeup", "session", x.ID, "prompt_id", delegID.Int64)
		}
		return nil
	}

	// Fail closed whenever authentic interactive human origin cannot be proven.
	// Agent-bound API tokens (TokenAgent != ""), permission tokens (Restricted),
	// runner job tokens, MCP clients, and automations must never attest human
	// prompts on /sessions/hook: workstation hooks run under the person's own
	// unrestricted personal token (WP-2352).
	rejectReason := ""
	switch {
	case actor == nil || actor.User == nil || actor.User.ID == 0:
		rejectReason = "no_actor"
	case actor.TokenAgent != "":
		rejectReason = "agent_bound_token"
	case actor.Restricted():
		rejectReason = "permission_token"
	case actor.RunnerJob != 0:
		rejectReason = "runner_job_token"
	case actor.MCP:
		rejectReason = "mcp_actor"
	case actor.Automation != nil:
		rejectReason = "automation_actor"
	case actor.Prestart:
		rejectReason = "prestart_actor"
	case x == nil || x.Kind == SessionTask:
		rejectReason = "task_session"
	case ev.PromptWithheld:
		rejectReason = "prompt_withheld"
	case ev.typed != "":
		rejectReason = "waypoint_typed_prompt"
	case posted.Valid && at-posted.Int64 <= postedEcho.Milliseconds():
		rejectReason = "posted_echo_window"
	case isNonHumanHookPrompt(actor, ev):
		rejectReason = "non_human_hook_prompt"
	case isSlashControlPrompt(ev.Prompt):
		rejectReason = "slash_control_prompt"
	}
	if rejectReason != "" {
		return clearActive(rejectReason)
	}

	// Check persistent session-level non-human markers (spawned by runner or
	// follow-up job). Sessions spawned by a runner follow-up job
	// (spawned_by != '') or task sessions (kind == 'task') are always
	// unattended/non-human.
	var spawnedBy string
	if err := t.QueryRowContext(ctx, `SELECT spawned_by FROM agent_sessions WHERE id = ?`, x.ID).Scan(&spawnedBy); err != nil {
		return err
	}
	if spawnedBy != "" {
		return clearActive("spawned_session")
	}

	body, sum, truncated, origLen := extractVerbatimHumanPrompt(ev.Prompt)
	if body == "" {
		return clearActive("empty_prompt")
	}
	harnessName := strings.TrimSpace(cmp(ev.CLI, x.CLI))

	var promptID int64
	if key := strings.TrimSpace(ev.Key); key != "" {
		err := t.QueryRowContext(ctx, `SELECT id FROM session_human_prompts WHERE session_id = ? AND hook_key = ?`, x.ID, key).Scan(&promptID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if promptID == 0 {
		res, err := t.ExecContext(ctx, `INSERT INTO session_human_prompts(session_id, user_id, token_id, hook_key, harness, body, body_sha256, truncated, original_len, origin, created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			x.ID, x.userID, actor.TokenID, strings.TrimSpace(ev.Key), harnessName, body, sum, boolInt(truncated), origLen, PromptOriginInteractiveHook, at)
		if err != nil {
			return err
		}
		if promptID, err = res.LastInsertId(); err != nil {
			return err
		}
	}
	if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET active_human_prompt_id = ?, delegation_human_prompt_id = ? WHERE id = ?`, promptID, promptID, x.ID); err != nil {
		return err
	}
	if s.log != nil {
		s.log.DebugContext(ctx, "human prompt provenance recorded", "session", x.ID, "prompt_id", promptID, "harness", harnessName, "truncated", truncated)
	}
	return nil
}

// forgetPromptBeforePost drops the prompt a session remembers for its
// delegated-task wakeups once Waypoint has posted to it through the runner (a
// queued message, a decided request). What was posted starts a turn that is
// Waypoint's, as what a hook hands over at a Stop does (settleStop,
// takeMessages), so a wakeup after it must not bring back the prompt from
// before (WP-2536, audit 4990.3). The prompt hook of the post drops it too,
// but only when it comes inside postedEcho, and a busy T3 thread reads the
// post when its turn ends. The turn still open keeps its own prompt until it
// stops, and a prompt recorded after posted is a person's later one: it stays.
func forgetPromptBeforePost(ctx context.Context, t *tx, sessionID, posted int64) error {
	_, err := t.ExecContext(ctx, `UPDATE agent_sessions SET delegation_human_prompt_id = NULL
		WHERE id = ? AND delegation_human_prompt_id IS NOT NULL AND NOT EXISTS (
			SELECT 1 FROM session_human_prompts hp WHERE hp.id = agent_sessions.delegation_human_prompt_id AND hp.created_at > ?)`, sessionID, posted)
	return err
}

// activeHumanPrompt returns the verified session_human_prompts.id bound to the
// authenticated calling session for an agent write, or an invalid NullInt64
// (failing closed) whenever verified interactive human origin cannot be proven.
func (s *Service) activeHumanPrompt(ctx context.Context, q queryer, actor *Actor) (sql.NullInt64, error) {
	var none sql.NullInt64
	reject := func(reason string) (sql.NullInt64, error) {
		if s.log != nil && actor != nil && actor.Session != 0 {
			s.log.DebugContext(ctx, "human prompt carryover skipped", "session", actor.Session, "reason", reason)
		}
		return none, nil
	}
	if actor == nil || actor.User == nil || actor.User.ID == 0 || actor.Session == 0 {
		return none, nil
	}
	if actor.Automation != nil || actor.Prestart || actor.RunnerJob != 0 || actor.TokenAgent != "" || actor.Restricted() || actor.MCP {
		return reject("non_interactive_actor")
	}
	var promptID, sessUserID, hpTokenID int64
	var hpSessionID, hpUserID sql.NullInt64
	var kind, spawnedBy, state, sessMachine string
	var endedAt, hpCreatedAt sql.NullInt64
	var lastSeen int64
	err := q.QueryRowContext(ctx, `SELECT s.active_human_prompt_id, s.user_id, s.kind, s.spawned_by, s.state, s.machine, s.ended_at, s.last_seen_at,
		hp.session_id, hp.user_id, hp.token_id, hp.created_at
		FROM agent_sessions s
		JOIN session_human_prompts hp ON hp.id = s.active_human_prompt_id
		WHERE s.id = ? AND s.active_human_prompt_id IS NOT NULL`, actor.Session).
		Scan(&promptID, &sessUserID, &kind, &spawnedBy, &state, &sessMachine, &endedAt, &lastSeen, &hpSessionID, &hpUserID, &hpTokenID, &hpCreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	// Enforce strict session, user, token, and machine binding so another
	// token, machine, or user cannot hijack this session's verified prompt.
	if sessUserID != actor.User.ID || !hpSessionID.Valid || hpSessionID.Int64 != actor.Session || !hpUserID.Valid || hpUserID.Int64 != actor.User.ID {
		return reject("session_user_mismatch")
	}
	if hpTokenID != actor.TokenID {
		return reject("token_mismatch")
	}
	if sessMachine != "" && ((actor.SessionMachine != "" && actor.SessionMachine != sessMachine) || (actor.TokenID != 0 && actor.SessionMachine == "")) {
		return reject("machine_mismatch")
	}
	// A session not heard from in 24 hours has ended (sessionState) whatever
	// its row still says, as recordSessionPromptProvenance and seenSets hold.
	if kind == SessionTask || spawnedBy != "" || state == SessionIdle || endedAt.Valid || sessionState(state, lastSeen, s.nowMS()) == SessionEnded {
		return reject("session_not_active_turn")
	}
	// Fail closed if any non-housekeeping Waypoint-typed prompt arrived at or
	// after this human prompt (defense in depth alongside clearing on
	// UserPromptSubmit).
	var autoPrompted sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT max(created_at) FROM session_events WHERE session_id = ? AND kind = 'prompt' AND typed_kind != '' AND typed_kind NOT IN (?, ?)`,
		actor.Session, TypedCompact, TypedKeepWarm).Scan(&autoPrompted); err != nil {
		return none, err
	}
	if autoPrompted.Valid && (!hpCreatedAt.Valid || autoPrompted.Int64 >= hpCreatedAt.Int64) {
		return reject("typed_prompt_after_human")
	}
	return sql.NullInt64{Int64: promptID, Valid: true}, nil
}

// humanPromptByID loads a server-verified human prompt with its full verbatim
// text for internal server consumers (such as the safety screen).
func (s *Service) humanPromptByID(ctx context.Context, q queryer, id int64) (*HumanPrompt, int64, error) {
	if id == 0 {
		return nil, 0, nil
	}
	var hp HumanPrompt
	var sessID, userID sql.NullInt64
	var truncated int
	var at int64
	err := q.QueryRowContext(ctx, `SELECT id, session_id, user_id, harness, origin, body, body_sha256, truncated, original_len, created_at
		FROM session_human_prompts WHERE id = ?`, id).
		Scan(&hp.ID, &sessID, &userID, &hp.Harness, &hp.Origin, &hp.Text, &hp.TextSHA256, &truncated, &hp.OriginalLen, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	hp.SessionID = sessID.Int64
	hp.Truncated = truncated != 0
	hp.At = msTime(at)
	hp.By = s.userRefByID(ctx, q, userID)
	return &hp, userID.Int64, nil
}

// humanPromptFor loads a verified human prompt for a viewer who has already
// passed read-access checks on the parent item (issue, comment, design note
// or page) in projectID (nil for a global item). The verbatim text is shown
// only to viewers promptTextVisible lets see it; everyone else gets the
// provenance (who, when, session, hash) with TextHidden set.
func (s *Service) humanPromptFor(ctx context.Context, q queryer, actor *Actor, projectID *int64, id sql.NullInt64) (*HumanPrompt, error) {
	if !id.Valid || id.Int64 == 0 {
		return nil, nil
	}
	hp, author, err := s.humanPromptByID(ctx, q, id.Int64)
	if err != nil || hp == nil {
		return nil, err
	}
	vis := promptVisibility{s: s, q: q, actor: actor, projectID: projectID}
	ok, err := vis.sees(ctx, author)
	if err != nil {
		return nil, err
	}
	if !ok {
		hp.Text = ""
		hp.TextHidden = true
	}
	return hp, nil
}

// promptVisibility decides who may read a verified prompt's verbatim text.
// A prompt is what a person typed into their own session, so it can hold
// pasted secrets or context unrelated to the item; reading the item is not
// enough (WP-2352). The text is shown to:
//   - the person who typed it, and their own tokens and agents;
//   - to anyone else only acting as themselves (not an agent, not a coding
//     agent's shell, session or automation, whosever account it runs on,
//     an admin's included: what an agent reads lands in its context, 4434.1):
//     admins, and people with editor role or better in the item's project,
//     those who can release its safety hold, so they can check the item
//     against the exact words (4327.3).
//
// Restricted tokens also need sessions.read, as session prompts do.
// Viewers, other people's agents and nil actors get it hidden. Every reader
// of a verified prompt's text on an item goes through this (humanPromptFor,
// humanPromptsForBatch); the page's asking prompt keeps its narrower rule
// (pagePromptReader). The safety
// screen reads the text through humanPromptByID, not through this.
type promptVisibility struct {
	s         *Service
	q         queryer
	actor     *Actor
	projectID *int64
	role      int
	roleDone  bool
}

func (v *promptVisibility) sees(ctx context.Context, author int64) (bool, error) {
	a := v.actor
	if a == nil || a.User == nil || a.User.ID == 0 || !a.Allows(PermSessionsRead) {
		return false, nil
	}
	if author != 0 && a.User.ID == author {
		return true, nil
	}
	if !a.ActsAsPerson() {
		return false, nil
	}
	if a.IsAdmin() {
		return true, nil
	}
	if v.projectID == nil {
		return false, nil
	}
	if !v.roleDone {
		r, err := v.s.projectRole(ctx, v.q, a, *v.projectID)
		if err != nil {
			return false, err
		}
		v.role, v.roleDone = r, true
	}
	return v.role >= RoleEditor, nil
}

// humanPromptsForBatch loads verified human prompts for a set of ids on items
// in projectID, hiding text as humanPromptFor does.
func (s *Service) humanPromptsForBatch(ctx context.Context, q queryer, actor *Actor, projectID *int64, ids []int64) (map[int64]*HumanPrompt, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	uniq := make([]int64, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id != 0 && !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	if len(uniq) == 0 {
		return nil, nil
	}
	// #nosec G202 -- only ? placeholders are joined in
	rows, err := q.QueryContext(ctx, `SELECT id, session_id, user_id, harness, origin, body, body_sha256, truncated, original_len, created_at
		FROM session_human_prompts WHERE id IN (`+placeholders(len(uniq))+`)`, int64Args(uniq)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]*HumanPrompt, len(uniq))
	users := map[int64]*UserRef{}
	authors := make(map[int64]int64, len(uniq))
	for rows.Next() {
		var hp HumanPrompt
		var sessID, userID sql.NullInt64
		var truncated int
		var at int64
		if err := rows.Scan(&hp.ID, &sessID, &userID, &hp.Harness, &hp.Origin, &hp.Text, &hp.TextSHA256, &truncated, &hp.OriginalLen, &at); err != nil {
			return nil, err
		}
		hp.SessionID = sessID.Int64
		hp.Truncated = truncated != 0
		hp.At = msTime(at)
		hp.By = s.cachedUser(ctx, users, userID)
		authors[hp.ID] = userID.Int64
		cp := hp
		out[hp.ID] = &cp
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	// Decided after the rows close: the role lookup is a query of its own.
	vis := promptVisibility{s: s, q: q, actor: actor, projectID: projectID}
	for id, hp := range out {
		ok, err := vis.sees(ctx, authors[id])
		if err != nil {
			return nil, err
		}
		if !ok {
			hp.Text = ""
			hp.TextHidden = true
		}
	}
	return out, nil
}
