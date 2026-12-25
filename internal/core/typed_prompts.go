package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// Kinds of text Waypoint types into a session (re-exported from kernel).
const (
	TypedReview   = kernel.TypedReview
	TypedCompact  = kernel.TypedCompact
	TypedKeepWarm = kernel.TypedKeepWarm
	TypedMessage  = kernel.TypedMessage
	TypedInbox    = kernel.TypedInbox
	TypedKickoff  = kernel.TypedKickoff
	TypedStart    = kernel.TypedStart
	TypedExit     = kernel.TypedExit
)

// typedSlack is how long after its job's own timeout a typed prompt may
// still arrive: the hook reports it when Claude Code takes it, and a runner
// waits for a busy session before it types (runnerTimeouts).
const typedSlack = 5 * time.Minute

// typedKickoffTTL is how long a kickoff the runner reports stays good: long
// enough to cover a slow or queued T3 thread startup (up to ClaimLease) so the
// first prompt still binds to its step instead of being misclassified as a
// human prompt.
const typedKickoffTTL = 2 * time.Hour

// TypedCarriesPerson: Waypoint typed it, but the words are a person's.
func TypedCarriesPerson(kind string) bool { return kernel.TypedCarriesPerson(kind) }

// TypedWaypointAlone: Waypoint typed it and no person's words are in it.
func TypedWaypointAlone(kind string) bool { return kernel.TypedWaypointAlone(kind) }

// NormalisePrompt delegates to kernel.NormalisePrompt (WP-2845).
func NormalisePrompt(text string) string { return kernel.NormalisePrompt(text) }

// PromptSum delegates to kernel.PromptSum (WP-2845).
func PromptSum(text string) string { return kernel.PromptSum(text) }

// PromptSums delegates to kernel.PromptSums (WP-2845).
func PromptSums(text string) []string { return kernel.PromptSums(text) }

// recordTyped notes that text is being handed to a runner to type into
// session, good until now+ttl. Call it in the write that hands it over.
func recordTyped(ctx context.Context, q queryer, sessionID int64, kind, text string, now int64, ttl time.Duration) error {
	sum := PromptSum(text)
	if sum == "" {
		return nil
	}
	_, err := q.ExecContext(ctx, `INSERT INTO typed_prompts(session_id, hash, kind, created_at, expires_at) VALUES (?,?,?,?,?)`,
		sessionID, sum, kind, now, now+ttl.Milliseconds())
	return err
}

// recordTypedUnbound is recordTyped for a session that doesn't exist yet: the
// text is held for the user, and the first prompt of one of their new
// sessions that is exactly this text binds it (recogniseTyped).
func recordTypedUnbound(ctx context.Context, q queryer, userID int64, kind, text string, now int64, ttl time.Duration) error {
	return recordTypedUnboundForStep(ctx, q, userID, 0, kind, text, now, ttl)
}

func recordTypedUnboundForStep(ctx context.Context, q queryer, userID, stepID int64, kind, text string, now int64, ttl time.Duration) error {
	sum := PromptSum(text)
	if sum == "" {
		return nil
	}
	var step any
	if stepID != 0 {
		step = stepID
	}
	_, err := q.ExecContext(ctx, `INSERT INTO typed_prompts(session_id, user_id, step_id, hash, kind, created_at, expires_at) VALUES (NULL,?,?,?,?,?,?)`,
		userID, step, sum, kind, now, now+ttl.Milliseconds())
	return err
}

// RecordTypedStart records the text a session is about to be started with on
// the command line, for the actor's user, before the session exists (WP-1370).
func (s *Service) RecordTypedStart(ctx context.Context, a *Actor, text string) error {
	if err := a.Need(PermSessionsReport); err != nil {
		return err
	}
	if PromptSum(text) == "" {
		return invalid("nothing to record")
	}
	return s.write(ctx, a, func(t *tx) error {
		return recordTypedUnbound(ctx, t, a.ID(), TypedStart, text, s.nowMS(), typedKickoffTTL)
	})
}

// sessionByCLI is the id of a user's session by the CLI's own id (0: none).
func sessionByCLI(ctx context.Context, q queryer, userID int64, cliID string) (int64, error) {
	var id int64
	err := q.QueryRowContext(ctx, `SELECT id FROM agent_sessions WHERE user_id = ? AND cli_id = ? ORDER BY id DESC LIMIT 1`, userID, cliID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// recordHandedOver records what a claimed runner job will type into its
// session, in the claim's own write: nothing is typed that isn't recorded.
// A job claimed again (a retry) records again.
func (s *Service) recordHandedOver(ctx context.Context, q queryer, kind string, input []byte, source string, timeoutSec int, ownerID int64) error {
	type typed struct{ kind, text string }
	var cli string
	var texts []typed
	switch kind {
	case JobMessage:
		var m MessageJob
		if json.Unmarshal(input, &m) != nil {
			return nil
		}
		cli = m.CLIID
		switch {
		case m.Compact:
			texts = append(texts, typed{TypedCompact, "/compact"})
		case m.Type:
			kind := TypedMessage
			if source == cacheWarmSource {
				kind = TypedKeepWarm
			}
			texts = append(texts, typed{kind, m.Body})
		default:
			texts = append(texts, typed{TypedInbox, m.Body})
		}
	case JobSession:
		var j SessionJob
		if json.Unmarshal(input, &j) != nil || j.Prompt == "" {
			return nil
		}
		return recordTypedUnbound(ctx, q, ownerID, TypedStart, j.Prompt, s.nowMS(), time.Duration(timeoutSec)*time.Second+typedKickoffTTL)
	case JobAutopilot:
		var a AutopilotJob
		if json.Unmarshal(input, &a) != nil {
			return nil
		}
		cli = a.CLIID
		if a.ReviewOf == "" {
			if cli == "" {
				return nil
			}
			sid, err := sessionByCLI(ctx, q, ownerID, cli)
			if err != nil || sid == 0 {
				return err
			}
			return recordTyped(ctx, q, sid, TypedExit, "/exit", s.nowMS(), time.Duration(timeoutSec)*time.Second+typedSlack)
		}
		texts = append(texts, typed{TypedCompact, "/compact"}, typed{TypedReview, a.Review})
	}
	if cli == "" || len(texts) == 0 {
		return nil
	}
	sid, err := sessionByCLI(ctx, q, ownerID, cli)
	if err != nil || sid == 0 {
		return err
	}
	timeout := time.Duration(timeoutSec)*time.Second + typedSlack
	now := s.nowMS()
	for _, x := range texts {
		if err := recordTyped(ctx, q, sid, x.kind, x.text, now, timeout); err != nil {
			return err
		}
	}
	return nil
}

// AutopilotTyped records a prompt the runner made itself (the kickoff, from
// wp next's answer) just before it types it into session cliID (WP-1370).
// The step must be waiting for this job, as AutopilotStepWanted asks.
func (s *Service) AutopilotTyped(ctx context.Context, a *Actor, step, job int64, cliID, text string) error {
	if err := a.Need(PermRunnersHost); err != nil {
		return err
	}
	return s.write(ctx, a, func(t *tx) error {
		var n int
		if err := t.QueryRowContext(ctx, `SELECT count(*) FROM autopilot_steps WHERE id = ? AND user_id = ? AND state = ? AND job_id = ?`, step, a.ID(), StepStarting, job).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return ErrForbidden
		}
		if strings.TrimSpace(cliID) == "" {
			return recordTypedUnboundForStep(ctx, t, a.ID(), step, TypedKickoff, text, s.nowMS(), typedKickoffTTL)
		}
		sid, err := sessionByCLI(ctx, t, a.ID(), cliID)
		if err != nil {
			return err
		}
		if sid == 0 {
			return ErrNotFound
		}
		return recordTyped(ctx, t, sid, TypedKickoff, text, s.nowMS(), typedKickoffTTL)
	})
}

// recogniseTyped says whether the prompt a hook reports is one Waypoint
// typed into the session, and which kind. The prompt's sum is the hook's own
// (the client digests the whole prompt, so a --no-prompts hook needs to send
// no text) or the text's. The match uses its record up in the same write:
// UPDATE ... WHERE consumed_at IS NULL, so of two hooks for one record only
// one wins. Everything else is the person's. A prompt that starts with the
// autopilot mark but matches nothing is the person's too, and logged, so a
// Waypoint prompt wrongly turned away shows.
//
// Upgrade: a prompt the previous server typed just before this one started
// has no record, so it reads as the person's, once, and is logged if it
// carried the mark.
func (s *Service) recogniseTyped(ctx context.Context, t *tx, sessionID int64, ev *HookEvent) (kind string, err error) {
	kind, _, err = s.recogniseTypedWithStep(ctx, t, sessionID, ev)
	return kind, err
}

func (s *Service) recogniseTypedWithStep(ctx context.Context, t *tx, sessionID int64, ev *HookEvent) (kind string, stepID int64, err error) {
	var sums []string
	if ev.PromptSum != "" {
		sums = append(sums, ev.PromptSum)
	}
	for _, x := range PromptSums(ev.Prompt) {
		if !slices.Contains(sums, x) {
			sums = append(sums, x)
		}
	}
	sum := ""
	if len(sums) > 0 {
		sum = sums[0]
	}
	if len(sums) == 0 && ev.TypedID == 0 {
		return "", 0, nil
	}
	at := min(s.hookTime(ev), s.nowMS())
	var step sql.NullInt64
	if ev.Key != "" {
		q, args := `SELECT kind, step_id FROM typed_prompts WHERE session_id = ? AND consumed_key = ?`, []any{sessionID, ev.Key}
		if len(sums) > 0 {
			q += ` AND hash IN (?` + strings.Repeat(`,?`, len(sums)-1) + `)`
			for _, x := range sums {
				args = append(args, x)
			}
		}
		err = t.QueryRowContext(ctx, q+` ORDER BY id LIMIT 1`, args...).Scan(&kind, &step)
		if err == nil {
			return kind, step.Int64, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", 0, err
		}
	}
	var pending, held int
	if err := t.QueryRowContext(ctx, `SELECT coalesce(sum(session_id IS NOT NULL), 0), coalesce(sum(session_id IS NULL), 0) FROM typed_prompts
		WHERE consumed_at IS NULL AND expires_at > ? AND (session_id = ? OR (session_id IS NULL AND user_id = (SELECT user_id FROM agent_sessions WHERE id = ?)))`,
		at, sessionID, sessionID).Scan(&pending, &held); err != nil {
		return "", 0, err
	}
	err = sql.ErrNoRows
	if pending+held == 0 {
		sums = nil
	} else if ev.TypedID != 0 {
		err = t.QueryRowContext(ctx, `UPDATE typed_prompts SET consumed_at = ?, consumed_key = ?, session_id = ? WHERE consumed_at IS NULL AND id = ? AND expires_at > ? AND (
			session_id = ? OR (session_id IS NULL AND user_id = (SELECT user_id FROM agent_sessions WHERE id = ?)
			  AND NOT EXISTS (SELECT 1 FROM session_events WHERE session_id = ? AND kind = 'prompt'))) RETURNING kind, step_id`,
			s.nowMS(), ev.Key, sessionID, ev.TypedID, at, sessionID, sessionID, sessionID).Scan(&kind, &step)
	}
	for _, sm := range sums {
		if !errors.Is(err, sql.ErrNoRows) {
			break
		}
		err = t.QueryRowContext(ctx, `UPDATE typed_prompts SET consumed_at = ?, consumed_key = ? WHERE consumed_at IS NULL AND id = (
		SELECT id FROM typed_prompts WHERE session_id = ? AND hash = ? AND consumed_at IS NULL AND expires_at > ? ORDER BY id LIMIT 1) RETURNING kind, step_id`,
			s.nowMS(), ev.Key, sessionID, sm, at).Scan(&kind, &step)
		if errors.Is(err, sql.ErrNoRows) {
			err = t.QueryRowContext(ctx, `UPDATE typed_prompts SET consumed_at = ?, consumed_key = ?, session_id = ? WHERE consumed_at IS NULL AND id = (
			SELECT id FROM typed_prompts WHERE session_id IS NULL AND hash = ? AND consumed_at IS NULL AND expires_at > ?
			  AND user_id = (SELECT user_id FROM agent_sessions WHERE id = ?)
			  AND NOT EXISTS (SELECT 1 FROM session_events WHERE session_id = ? AND kind = 'prompt') ORDER BY id LIMIT 1) RETURNING kind, step_id`,
				s.nowMS(), ev.Key, sessionID, sm, at, sessionID, sessionID).Scan(&kind, &step)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		n := NormalisePrompt(ev.Prompt)
		if strings.HasPrefix(n, AutopilotPromptMark) || pending > 0 {
			s.log.WarnContext(ctx, "a prompt with Waypoint's mark matches nothing Waypoint typed: read as the person's",
				"session", sessionID, "kind_guess", markKindGuess(n), "pending", pending, "typed_id", ev.TypedID, "length", len(n), "raw_length", len(ev.Prompt),
				"sum", sum, "client_sum", ev.PromptSum, "text_sum", PromptSum(ev.Prompt))
		}
		if ev.Key != "" {
			now := s.nowMS()
			if _, err := t.ExecContext(ctx, `INSERT INTO typed_prompts(session_id, hash, kind, created_at, expires_at, consumed_at, consumed_key) VALUES (?,?,'',?,?,?,?)`,
				sessionID, sum, now, now, now, ev.Key); err != nil {
				return "", 0, err
			}
		}
		return "", 0, nil
	}
	return kind, step.Int64, err
}

// PendingTyped is a record a hook may match itself: the digest to compare
// with core.PromptSum of what it was given, and the kind.
type PendingTyped struct {
	ID   int64  `json:"id"`
	Sum  string `json:"sum"`
	Kind string `json:"kind"`
}

// PendingTypedPrompts lists the unused, unexpired records the session's next
// prompt may be: its own, and the texts held for the user's sessions not
// started yet, the newest 200. A hook that sends no prompt text
// (--no-prompts) compares them locally and reports only the id it matched, or none.
func (s *Service) PendingTypedPrompts(ctx context.Context, a *Actor, cliID string) ([]PendingTyped, error) {
	if err := a.Need(PermSessionsReport); err != nil {
		return nil, err
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, hash, kind FROM typed_prompts
		WHERE consumed_at IS NULL AND expires_at > ? AND hash != '' AND (
		  session_id = (SELECT id FROM agent_sessions WHERE user_id = ? AND cli_id = ? ORDER BY id DESC LIMIT 1)
		  OR (session_id IS NULL AND user_id = ?)) ORDER BY id DESC LIMIT 200`, s.nowMS(), a.ID(), cliID, a.ID())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PendingTyped{}
	for rows.Next() {
		var p PendingTyped
		if err := rows.Scan(&p.ID, &p.Sum, &p.Kind); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// markKindGuess says what a mark-carrying prompt claims to be, for the log.
func markKindGuess(n string) string {
	if strings.HasPrefix(n, AutopilotReviewMark) {
		return TypedReview
	}
	return TypedKickoff
}

// HookOutboxMaxAge is how long the CLI keeps a hook event it couldn't send
// to resend it. A record a prompt used up stays that long, so a resend of
// the event is still answered as the first was (recogniseTyped).
const HookOutboxMaxAge = 24 * time.Hour

// sweepTypedPrompts removes records that expired unused, and those used up
// longer ago than a hook's resend window.
func (s *Service) sweepTypedPrompts(ctx context.Context) {
	now := s.nowMS()
	if _, err := s.writeRows(ctx, `DELETE FROM typed_prompts WHERE (consumed_at IS NULL AND expires_at <= ?) OR consumed_at <= ?`, now, now-HookOutboxMaxAge.Milliseconds()); err != nil {
		s.log.WarnContext(ctx, "typed prompts sweep", "err", err)
	}
}

// typedAuto: automation's prompt, which a person's turn follows (a review
// or kickoff), as against a ping or compaction, which keep whoever was in
// charge.
func typedAuto(kind string) bool { return kind == TypedReview || kind == TypedKickoff }

// typedCarriesPerson: Waypoint typed it, but the words are a person's (a
// message relayed for someone). Who typed it and whether a person took over
// are separate answers (WP-1370): this kind is Waypoint's typing, and still
// a person's turn to whatever reads the session's timeline for takeover,
// ownership and activity, as a body typed into the pane was before records
// told who typed it. A review, compact, keep-warm or kickoff is nobody's turn.
func typedCarriesPerson(kind string) bool { return TypedCarriesPerson(kind) }

// typedByWaypointAlone: Waypoint typed it and no person's words are in it.
func typedByWaypointAlone(kind string) bool { return TypedWaypointAlone(kind) }

// IsKeepWarmPing: text is the whole keep-warm ping Waypoint sends, up to the
// whitespace a terminal changes. The mark alone is not enough: a person can
// start a prompt with it (WP-1370). The CLI's local guard uses this where it
// must treat the ping as no person's.
func IsKeepWarmPing(text string) bool { return PromptSum(text) == PromptSum(keepWarmBody) }

// KeepWarmPing is the ping's whole text (tests of the CLI's guard type it).
func KeepWarmPing() string { return keepWarmBody }
