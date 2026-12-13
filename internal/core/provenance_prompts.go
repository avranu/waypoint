package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// PromptOriginInteractiveHook identifies a prompt captured on the server from
// a trusted interactive session UserPromptSubmit hook.
const PromptOriginInteractiveHook = "interactive_hook"

// HumanPrompt is a server-verified, verbatim human prompt captured from an
// interactive coding session and linked to an item an agent wrote during that
// turn (WP-2352). It is attached strictly on the server from the calling
// session's verified prompt record and never accepted from client input.
type HumanPrompt struct {
	ID         int64     `json:"id"`
	SessionID  int64     `json:"session_id"`
	By         *UserRef  `json:"by,omitempty"`
	Harness    string    `json:"harness,omitempty"`
	Origin     string    `json:"origin"`
	Text       string    `json:"text,omitempty"`
	TextSHA256 string    `json:"text_sha256,omitempty"`
	TextHidden bool      `json:"text_hidden,omitempty"`
	At         time.Time `json:"at"`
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
	t3UserRequestWrapRE = lazyre.New(`(?s)^<t3_code_instructions>.*?</t3_code_instructions>\s*<user_request>\s*(.*?)\s*</user_request>(?:\s*<runtime_info>.*?</runtime_info>)?\s*$`)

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

// isTransientBackgroundNotification reports whether prompt is a background
// shell/task completion notification within the current turn rather than a
// brand-new prompt from another agent or automation.
func isTransientBackgroundNotification(text string) bool {
	p := NormalisePrompt(pasteText(text))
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
	if IsDelegatedPrompt(p) || t3SystemPromptRE.MatchString(p) {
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
	inner := p
	if m := t3UserRequestWrapRE.FindStringSubmatch(p); len(m) == 2 {
		inner = strings.TrimSpace(m[1])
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

// isSlashControlPrompt reports whether prompt is a bare session control
// command (/compact, /exit, /keep, /wp ...) rather than a substantive human
// instruction.
func isSlashControlPrompt(text string) bool {
	p := strings.TrimSpace(pasteText(text))
	if p == "" {
		return false
	}
	if m := t3UserRequestWrapRE.FindStringSubmatch(p); len(m) == 2 {
		p = strings.TrimSpace(m[1])
	}
	low := strings.ToLower(p)
	return low == "/compact" || low == "/exit" || low == "/keep" || strings.HasPrefix(low, "/wp ") || SessionCommand(p) != ""
}

// extractVerbatimHumanPrompt returns the exact human-authored prompt text to
// store after IsNonHumanPrompt has already returned false. If the harness
// wrapped the human's text in T3 Code's <t3_code_instructions>/<user_request>
// envelope, it extracts the verbatim inner <user_request> text; otherwise it
// keeps the trimmed prompt verbatim.
func extractVerbatimHumanPrompt(raw string) string {
	p := strings.TrimSpace(pasteText(raw))
	if m := t3UserRequestWrapRE.FindStringSubmatch(p); len(m) == 2 {
		p = strings.TrimSpace(m[1])
	}
	return clipRunes(p, sessionPromptMax)
}

func promptBodySHA256(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// recordSessionPromptProvenance classifies a UserPromptSubmit event strictly
// on the server and either records an immutable verified human prompt (setting
// agent_sessions.active_human_prompt_id), leaves the active prompt intact for
// transient in-turn notifications, or clears active_human_prompt_id = NULL so
// non-human turns fail closed (WP-2352).
func (s *Service) recordSessionPromptProvenance(ctx context.Context, t *tx, actor *Actor, x *AgentSession, ev *HookEvent, at int64, posted sql.NullInt64) error {
	clearActive := func() error {
		_, err := t.ExecContext(ctx, `UPDATE agent_sessions SET active_human_prompt_id = NULL WHERE id = ?`, x.ID)
		return err
	}
	if ev == nil {
		return clearActive()
	}
	// Quiet housekeeping commands (/compact, keep-warm) and transient
	// background-task notifications (<task-notification>) happen inside an
	// ongoing turn and do not start a new human or non-human turn.
	if ev.typed == TypedCompact || ev.typed == TypedKeepWarm || IsKeepWarmPing(ev.Prompt) || isTransientBackgroundNotification(ev.Prompt) {
		return nil
	}
	pTrim := strings.TrimSpace(ev.Prompt)
	if strings.EqualFold(pTrim, "/compact") || strings.EqualFold(pTrim, "/keep") {
		return nil
	}
	if strings.EqualFold(pTrim, "/exit") || ev.typed == TypedExit {
		return clearActive()
	}

	// Fail closed whenever authentic interactive human origin cannot be proven.
	if actor == nil || actor.User == nil || actor.User.ID == 0 ||
		actor.Automation != nil || actor.Prestart || actor.RunnerJob != 0 ||
		x == nil || x.Kind == SessionTask ||
		ev.Task != "" || ev.SpawnedBy != "" || ev.AgentID != "" ||
		isReviewAgentType(ev.AgentType) || ev.ReadOnly ||
		ev.PromptWithheld || ev.NonHumanPrompt || ev.typed != "" ||
		(posted.Valid && at-posted.Int64 <= postedEcho.Milliseconds()) ||
		IsNonHumanPrompt(ev.Prompt) || isSlashControlPrompt(ev.Prompt) {
		return clearActive()
	}

	// Check persistent session-level non-human markers (spawned by runner or
	// follow-up job). Autopilot-started sessions stay non-human until a genuine
	// interactive human prompt arrives (which passed every check above), EXCEPT
	// sessions spawned by a runner follow-up job (spawned_by != '') or task
	// sessions (kind == 'task'), which are always unattended/non-human.
	var spawnedBy string
	if err := t.QueryRowContext(ctx, `SELECT spawned_by FROM agent_sessions WHERE id = ?`, x.ID).Scan(&spawnedBy); err != nil {
		return err
	}
	if spawnedBy != "" {
		return clearActive()
	}

	body := extractVerbatimHumanPrompt(ev.Prompt)
	if body == "" {
		return clearActive()
	}
	sum := promptBodySHA256(body)
	harnessName := strings.TrimSpace(cmp(ev.CLI, x.CLI))

	var promptID int64
	if key := strings.TrimSpace(ev.Key); key != "" {
		err := t.QueryRowContext(ctx, `SELECT id FROM session_human_prompts WHERE session_id = ? AND hook_key = ?`, x.ID, key).Scan(&promptID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if promptID == 0 {
		res, err := t.ExecContext(ctx, `INSERT INTO session_human_prompts(session_id, user_id, hook_key, harness, body, body_sha256, origin, created_at)
			VALUES (?,?,?,?,?,?,?,?)`,
			x.ID, x.userID, strings.TrimSpace(ev.Key), harnessName, body, sum, PromptOriginInteractiveHook, at)
		if err != nil {
			return err
		}
		if promptID, err = res.LastInsertId(); err != nil {
			return err
		}
	}
	_, err := t.ExecContext(ctx, `UPDATE agent_sessions SET active_human_prompt_id = ? WHERE id = ?`, promptID, x.ID)
	return err
}

// activeHumanPrompt returns the verified session_human_prompts.id bound to the
// authenticated calling session for an agent write, or an invalid NullInt64
// (failing closed) whenever verified interactive human origin cannot be proven.
func (s *Service) activeHumanPrompt(ctx context.Context, q queryer, actor *Actor) (sql.NullInt64, error) {
	var none sql.NullInt64
	if actor == nil || actor.User == nil || actor.User.ID == 0 || actor.Session == 0 {
		return none, nil
	}
	if actor.Automation != nil || actor.Prestart || actor.RunnerJob != 0 {
		return none, nil
	}
	var promptID, sessUserID, hpSessionID, hpUserID int64
	var kind, spawnedBy, state string
	var endedAt, hpCreatedAt sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT s.active_human_prompt_id, s.user_id, s.kind, s.spawned_by, s.state, s.ended_at,
		hp.session_id, hp.user_id, hp.created_at
		FROM agent_sessions s
		JOIN session_human_prompts hp ON hp.id = s.active_human_prompt_id
		WHERE s.id = ? AND s.active_human_prompt_id IS NOT NULL`, actor.Session).
		Scan(&promptID, &sessUserID, &kind, &spawnedBy, &state, &endedAt, &hpSessionID, &hpUserID, &hpCreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	// Enforce strict session & user binding and reject non-interactive sessions.
	if sessUserID != actor.User.ID || hpSessionID != actor.Session || hpUserID != actor.User.ID {
		return none, nil
	}
	if kind == SessionTask || spawnedBy != "" || state == SessionEnded || endedAt.Valid {
		return none, nil
	}
	// Fail closed if an autopilot kickoff/review prompt arrived at or after
	// this human prompt (defense in depth alongside clearing on UserPromptSubmit).
	var autoPrompted sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT max(created_at) FROM session_events WHERE session_id = ? AND kind = 'prompt' AND typed_kind IN (?, ?)`,
		actor.Session, TypedReview, TypedKickoff).Scan(&autoPrompted); err != nil {
		return none, err
	}
	if autoPrompted.Valid && (!hpCreatedAt.Valid || autoPrompted.Int64 >= hpCreatedAt.Int64) {
		return none, nil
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
	var userID, at int64
	err := q.QueryRowContext(ctx, `SELECT id, session_id, user_id, harness, origin, body, body_sha256, created_at
		FROM session_human_prompts WHERE id = ?`, id).
		Scan(&hp.ID, &hp.SessionID, &userID, &hp.Harness, &hp.Origin, &hp.Text, &hp.TextSHA256, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	hp.At = msTime(at)
	hp.By = s.userRefByID(ctx, q, sql.NullInt64{Int64: userID, Valid: true})
	return &hp, userID, nil
}

// humanPromptFor loads a verified human prompt for actor. Full verbatim prompt
// text is visible to the prompt's own author and admins (matching session and
// page prompt privacy); other project viewers see verified metadata with
// TextHidden set.
func (s *Service) humanPromptFor(ctx context.Context, q queryer, actor *Actor, id sql.NullInt64) (*HumanPrompt, error) {
	if !id.Valid || id.Int64 == 0 {
		return nil, nil
	}
	hp, userID, err := s.humanPromptByID(ctx, q, id.Int64)
	if err != nil || hp == nil {
		return nil, err
	}
	if actor == nil || (actor.ID() != userID && !actor.IsAdmin()) {
		hp.Text = ""
		hp.TextHidden = true
	}
	return hp, nil
}

// humanPromptsForBatch loads verified human prompts for a set of ids, applying
// viewer privacy consistently.
func (s *Service) humanPromptsForBatch(ctx context.Context, q queryer, actor *Actor, ids []int64) (map[int64]*HumanPrompt, error) {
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
	rows, err := q.QueryContext(ctx, `SELECT id, session_id, user_id, harness, origin, body, body_sha256, created_at
		FROM session_human_prompts WHERE id IN (`+placeholders(len(uniq))+`)`, int64Args(uniq)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]*HumanPrompt, len(uniq))
	users := map[int64]*UserRef{}
	for rows.Next() {
		var hp HumanPrompt
		var userID, at int64
		if err := rows.Scan(&hp.ID, &hp.SessionID, &userID, &hp.Harness, &hp.Origin, &hp.Text, &hp.TextSHA256, &at); err != nil {
			return nil, err
		}
		hp.At = msTime(at)
		hp.By = s.cachedUser(ctx, users, sql.NullInt64{Int64: userID, Valid: true})
		if actor == nil || (actor.ID() != userID && !actor.IsAdmin()) {
			hp.Text = ""
			hp.TextHidden = true
		}
		cp := hp
		out[hp.ID] = &cp
	}
	return out, rows.Err()
}
