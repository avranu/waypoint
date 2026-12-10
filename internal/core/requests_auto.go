package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	requestAuto     = "auto"
	notAQuestion    = "not a question"
	autoQuestionFmt = "Filed automatically from the end of the agent's turn."
)

// autoQuestionDelay is how long an auto-filed question waits before it
// notifies. A variable so tests can shorten it.
var autoQuestionDelay = 3 * time.Minute

// restatedWithin: how long a similar question, open or decided, stops a new one.
const restatedWithin = 24 * time.Hour

// turnBoundary is when the agent's current turn began: its last recorded
// prompt (inclusive), else, when prompts aren't recorded (wp hook claude
// --no-prompts), its previous Stop (exclusive: what that Stop filed belongs
// to the turn before).
func turnBoundary(ctx context.Context, t *tx, sessionID, at int64) (start int64, exclusive bool, err error) {
	var prompts int
	if err = t.QueryRowContext(ctx, `SELECT coalesce(max(created_at), 0), count(*) FROM session_events WHERE session_id = ? AND kind = 'prompt'`, sessionID).Scan(&start, &prompts); err != nil || prompts > 0 {
		return start, false, err
	}
	err = t.QueryRowContext(ctx, `SELECT coalesce(max(created_at), 0) FROM session_events WHERE session_id = ? AND kind = 'update' AND created_at < ?`, sessionID, at).Scan(&start)
	return start, true, err
}

var (
	wordRE = lazyre.New(`[\p{L}\p{N}]+`)

	// reviewSessionTitleRE matches sessions titled specifically as a dedicated
	// adversarial/read-only review or reviewer (e.g. "Adversarial review WP-1936
	// (Claude Sonnet 5.5)", "WP-1936 Adversarial review", "Read-only audit of
	// WP-1936", "Code reviewer for WP-2280"), without matching implementation
	// sessions like "Code review findings fixes" or "WP-12: Code review of auth".
	reviewSessionTitleRE = lazyre.New(`(?i)^(?:\[?[A-Z][A-Z0-9]{0,9}-\d+\]?(?:\s*[:—–-]\s*|\s+))?(?:read[- ]?only\s+(?:(?:adversarial|code|pr|pull\s+request)\s+)?(?:review(?:er)?|audit(?:or)?)|adversarial\s+(?:(?:code|pr|pull\s+request)\s+)?(?:review(?:er)?|audit(?:or)?)|(?:code|pr|pull\s+request)\s+reviewer)\b`)

	// t3AgentPromptRE matches T3 Code's header for prompts sent by another
	// agent thread rather than a human user, either at prompt start or right
	// after an ACP <user_request> tag (including after excerpt collapses newlines).
	t3AgentPromptRE = lazyre.New(`(?m)(?:^|<user_request>\s*)\[T3 Code: the agent in T3 thread "[^"]+" sent this message, not the user\.\]`)

	// readOnlyRolePromptRE matches a prompt that opens with a read-only
	// reviewer/auditor/subagent persona brief (including
	// .claude/agents/adversarial-review.md's opening), without matching
	// interactive human instructions like "You are read-only for this session."
	// Only the opening counts: a person's prompt that quotes such a brief
	// further down is still the person's.
	readOnlyRolePromptRE = lazyre.New(`(?i)^(?:[-*+•]\s+)?\*{0,2}(?:break what you are given\.\s+you are read[- ]?only\b|you are (?:(?:an?|strictly|solely|purely|adversarial|independent|code|pr)\b[\s,]+){0,3}read[- ]?only\s+(?:(?:code|pr|pull\s+request|adversarial)\s+)?(?:review(?:er)?|audit(?:or)?|subagent)\b)`)

	// reviewAgentTypeRE matches dedicated read-only reviewer agent types
	// (e.g. `claude --agent adversarial-review`), without matching general
	// custom coding agents passed via `--agent <name>`.
	reviewAgentTypeRE = lazyre.New(`(?i)^(?:adversarial[- ]?(?:review(?:er)?|audit(?:or)?)|(?:read[- ]?only[- ]?)?(?:code|pr)[ -]?reviewer)$`)
)

func parsePromptEventData(detail, rawData string) (text string, nonHuman bool) {
	if rawData != "" && rawData != "{}" {
		var d struct {
			Text     string `json:"text"`
			NonHuman bool   `json:"non_human"`
		}
		if json.Unmarshal([]byte(rawData), &d) == nil {
			nonHuman = d.NonHuman
			if d.Text != "" {
				return d.Text, nonHuman
			}
		}
	}
	return detail, nonHuman
}

// IsDelegatedOrReadOnlyPrompt reports whether a prompt carries an agent-to-agent
// delegation header or a read-only reviewer persona brief rather than a human's
// interactive request. Shared with cmd/wp so --no-prompts can flag withheld
// prompts locally without sending prompt text.
func IsDelegatedOrReadOnlyPrompt(text string) bool {
	p := strings.TrimSpace(pasteText(text))
	if p == "" {
		return false
	}
	return t3AgentPromptRE.MatchString(p) || readOnlyRolePromptRE.MatchString(p)
}

func isReviewAgentType(agentType string) bool {
	return reviewAgentTypeRE.MatchString(strings.TrimSpace(agentType))
}

// nonHumanTurn reports whether this Stop belongs to a subagent, read-only
// runner job, dedicated review session, or delegated/read-only review turn
// whose closing text is not addressed to a human user. A runner job that may
// write is not one: nobody can type into it, so a request is how it asks.
func (s *Service) nonHumanTurn(ctx context.Context, t *tx, x *AgentSession, ev *HookEvent, at int64) (bool, error) {
	if ev != nil && (ev.AgentID != "" || isReviewAgentType(ev.AgentType) || ev.ReadOnly) {
		return true, nil
	}
	if reviewSessionTitleRE.MatchString(strings.TrimSpace(x.Title)) {
		return true, nil
	}
	rows, err := t.QueryContext(ctx, `SELECT detail, typed_kind, data FROM session_events WHERE session_id = ? AND kind = 'prompt' AND created_at <= ? ORDER BY created_at DESC, id DESC LIMIT 100`, x.ID, at)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	sawPrompt := false
	for rows.Next() {
		var detail, typed, rawData string
		if err := rows.Scan(&detail, &typed, &rawData); err != nil {
			return false, err
		}
		sawPrompt = true
		text, nonHuman := parsePromptEventData(detail, rawData)
		if typed == TypedKeepWarm || typed == TypedCompact || typed == TypedExit || isHarnessPrompt(pasteText(text)) {
			continue
		}
		if typed == TypedReview || nonHuman {
			return true, nil
		}
		return IsDelegatedOrReadOnlyPrompt(text), nil
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if !sawPrompt && x.LastPrompt != "" {
		return IsDelegatedOrReadOnlyPrompt(x.LastPrompt), nil
	}
	return false, nil
}

// similarTitles: the same question, restated (token Jaccard >= 0.6).
func similarTitles(a, b string) bool {
	set := func(s string) map[string]bool {
		m := map[string]bool{}
		for _, w := range wordRE.FindAllString(strings.ToLower(s), -1) {
			m[w] = true
		}
		return m
	}
	x, y := set(a), set(b)
	inter := 0
	for w := range x {
		if y[w] {
			inter++
		}
	}
	union := len(x) + len(y) - inter
	return union > 0 && float64(inter)/float64(union) >= 0.6
}

// autoFileQuestion files the question msg ends on, unless the turn belongs to
// a subagent, read-only runner job, or review session, the agent
// asked something in this turn already (a request of its own, or
// AskUserQuestion), an earlier Stop of the turn did, or the session has the
// same question open or decided (or expired) within a day: agents restate what
// is still open every turn.
func (s *Service) autoFileQuestion(ctx context.Context, t *tx, actor *Actor, x *AgentSession, ev *HookEvent, at int64) error {
	msg := ""
	if ev != nil {
		msg = ev.LastMessage
	}
	title, ok := trailingQuestion(msg)
	if !ok {
		return nil
	}
	skip, err := s.nonHumanTurn(ctx, t, x, ev, at)
	if err != nil || skip {
		return err
	}
	start, exclusive, err := turnBoundary(ctx, t, x.ID, at)
	if err != nil {
		return err
	}
	cmpOp := ">="
	if exclusive {
		cmpOp = ">"
	}
	var asked int
	// #nosec G202 -- cmpOp is one of two constants
	if err := t.QueryRowContext(ctx, `SELECT count(*) FROM requests WHERE session_id = ? AND created_at `+cmpOp+` ? AND kind != ?`, x.ID, start, RequestPermission).Scan(&asked); err != nil {
		return err
	}
	if asked > 0 {
		return nil
	}
	rows, err := t.QueryContext(ctx, `SELECT title FROM requests WHERE session_id = ? AND kind = ? AND (state = 'open' OR coalesce(decided_at, updated_at) > ?)`,
		x.ID, RequestQuestion, at-restatedWithin.Milliseconds())
	if err != nil {
		return err
	}
	seen := false
	for rows.Next() {
		var other string
		if err := rows.Scan(&other); err != nil {
			rows.Close()
			return err
		}
		seen = seen || similarTitles(title, other)
	}
	rows.Close()
	if err := rows.Err(); err != nil || seen {
		return err
	}
	_, _, err = s.createRequestTx(ctx, t, actor, x, RequestInput{
		Kind: RequestQuestion, Title: title, Source: requestAuto,
		Body:      messageTail(msg) + "\n\n_" + autoQuestionFmt + "_",
		Questions: []Question{{Question: title}},
	}, at)
	if IsInvalid(err) {
		s.log.WarnContext(ctx, "auto question refused", "session", x.ID, "err", err)
		return nil
	}
	return err
}

// NotifyAutoQuestions announces the auto-filed questions that are still open
// after their delay: request.created is emitted (so the person is notified
// and automations on new requests run). It is durable: the due time is
// stored, so a restart loses nothing. Those decided or expired meanwhile are
// dropped.
func (s *Service) NotifyAutoQuestions(ctx context.Context) {
	now := s.nowMS()
	if _, err := s.db.W.ExecContext(ctx, `UPDATE requests SET notify_at = NULL WHERE notify_at <= ? AND state != 'open'`, now); err != nil {
		s.log.WarnContext(ctx, "clear auto question notices", "err", err)
		return
	}
	rows, err := s.db.W.QueryContext(ctx, `SELECT r.id, r.user_id, r.number, r.title, r.agent, r.kind, r.project_id, r.session_id, coalesce(p.key, ''), r.filer_permissions
		FROM requests r LEFT JOIN projects p ON p.id = r.project_id WHERE r.notify_at IS NOT NULL AND r.notify_at <= ? AND r.state = 'open'`, now)
	if err != nil {
		s.log.WarnContext(ctx, "auto question notices", "err", err)
		return
	}
	type due struct {
		id, user         int64
		number           int
		title, agent     string
		kind, pkey       string
		project, session sql.NullInt64
		permissions      sql.NullString
	}
	var list []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.id, &d.user, &d.number, &d.title, &d.agent, &d.kind, &d.project, &d.session, &d.pkey, &d.permissions); err != nil {
			rows.Close()
			return
		}
		list = append(list, d)
	}
	rows.Close()
	for _, d := range list {
		// Automations on this request run as the session that filed it, with
		// its token's permissions, not as the system (WP-2190).
		filer, err := s.userByID(ctx, s.db.R, d.user)
		if err != nil {
			s.log.WarnContext(ctx, "read who an auto question was filed by", "request", d.id, "err", err)
			continue
		}
		as := automationAs{&Actor{User: filer, Agent: d.agent, Permissions: permissionSet(parsePermissions(d.permissions))}}
		err = s.write(ctx, SystemActor(), func(t *tx) error {
			res, err := t.ExecContext(ctx, `UPDATE requests SET notify_at = NULL WHERE id = ? AND notify_at IS NOT NULL AND state = 'open'`, d.id)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				e := requestEvent(EvRequestCreated, d.id, requestRef(d.pkey, d.number), d.number, d.kind, RequestOpen, d.user, d.project, d.session, d.title, d.agent)
				e.Data["auto"] = true
				kernel.Attach(e, as)
				t.emit(e)
			}
			return nil
		})
		if err != nil {
			s.log.WarnContext(ctx, "announce auto question", "request", d.id, "err", err)
		}
	}
}

// tellDecision hands a decision made in the web to the agent's session
// (WP-D22) by way of its batch (WP-209): when it sits idle and its person's
// runner on that machine can post to its inbox socket, the agent starts a
// turn with the answer, instead of finding it at its next prompt. An answer
// it is blocked on goes within minutes; others go with its next wake-up, or
// just before its prompt cache cools. The request counts as delivered while
// the job runs, so a prompt that arrives with it doesn't repeat it; if the
// job fails it is undelivered again, for the hooks.
func (s *Service) tellDecision(ctx context.Context, id int64) {
	list, err := s.loadRequests(ctx, SystemActor(), true, `r.id = ?`, id)
	if err != nil || len(list) == 0 {
		return
	}
	r := list[0]
	if !r.sessionID.Valid || r.DeliveredAt != nil || !slices.Contains(decidedStates, r.State) || r.Via != "" || !r.wakes() {
		return
	}
	s.batchOrTell(ctx, r.sessionID.Int64, 0, r.Blocking, func(until int64) error {
		_, err := s.db.W.ExecContext(ctx, `UPDATE requests SET batch_until = ? WHERE id = ? AND delivered_at IS NULL`, until, id)
		return err
	})
}

// decisionJobFinished (the request_decision jobs before WP-209): a
// decision's message job failed, so the agent hasn't read it; its next
// prompt or stop will carry it.
func (s *Service) decisionJobFinished(ctx context.Context, e *Event) {
	if state, _ := e.Data["state"].(string); state == "done" {
		return
	}
	if _, err := s.db.W.ExecContext(ctx, `UPDATE requests SET delivered_at = NULL WHERE id = ?`, dataInt(e, "source_id")); err != nil {
		s.log.WarnContext(ctx, "undeliver a decision", "err", err)
	}
}
