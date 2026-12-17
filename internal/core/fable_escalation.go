package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Temporary escalation of complex Claude runner jobs:
//   - Pre-reset Neon window [tempNeonStart, tempFableStart) (WP-2500): while
//     Claude Code weekly quota is nearly exhausted before the Saturday 18:00
//     Europe/Madrid reset (2026-12-19T17:00:00Z), complex Claude runner jobs
//     escalate to Antigravity Gemini 4 Neon (never Fable). Independent of
//     WAYPOINT_FABLE_ESCALATE_UNTIL so turning Fable off does not stop Neon.
//   - Temporary Fable window [tempFableStart, s.fableUntil) (WP-2405): until
//     s.fableUntil (default tempFableDefaultUntil, overridable or turned off
//     via WAYPOINT_FABLE_ESCALATE_UNTIL), complex Claude runner jobs run on
//     Fable instead of Sonnet or Opus. Remove after that (WP-2433).
//
// It is decided once, as a runner claims the job (escalateClaim), and written
// in the job's input: what the job runs on (model), what it replaced
// (escalated_from) and why (escalated_reason). Everything stored before that
// (an audit's chain, a babysit round's model) names the model the job was
// asked for, so nothing that plans or compares by model knows of the window,
// and a job still queued when it ends runs on that model.
const (
	tempFableModel = "claude-fable-5-2"

	complexStrongRound = "babysit strong rung"
	complexReviewer    = "high-stakes Claude reviewer"
	complexAudit       = "high-stakes Claude audit"
)

var (
	// Pre-reset Neon escalation window (WP-2500): while Claude Code weekly
	// quota is nearly exhausted before the Saturday 18:00 Europe/Madrid reset
	// (2026-12-19T17:00:00Z), escalate complex Claude runner jobs to
	// Antigravity Gemini 4 Neon instead of Fable.
	tempNeonStart         = time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	tempFableStart        = time.Date(2026, 12, 19, 17, 0, 0, 0, time.UTC)
	tempFableDefaultUntil = time.Date(2027, 1, 14, 18, 0, 0, 0, time.UTC)
)

// fableEscalationUntil is when the escalation ends, read once at start: the
// zero time when it is off. A value that can't be read turns it off, so a
// mistyped one never keeps the spending on.
func (s *Service) fableEscalationUntil(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	switch strings.ToLower(raw) {
	case "":
		return tempFableDefaultUntil
	case "off", "0", "false", "disable", "disabled", "none":
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		s.log.Warn("WAYPOINT_FABLE_ESCALATE_UNTIL isn't an RFC 3339 time or off; the temporary Fable escalation is off", "value", raw, "err", err)
		return time.Time{}
	}
	return t.UTC()
}

// complexRound is why a babysit round on rung r counts as complex, or "". A
// babysit its owner put on Haiku asked for the cheapest model, so none of
// its rounds are raised to the dearest. The assessor runs on Antigravity
// (WP-2394), so only the strong rung is a complex Claude round.
func complexRound(r rung, babysitOn string) string {
	if modelFamily(babysitOn) == "haiku" {
		return ""
	}
	if r == rungStrong {
		return complexStrongRound
	}
	return ""
}

// complexAuditJob is why the job of a's model m counts as complex, or "": the
// audit's bar is the one for high stakes, or it is the Claude reviewer of a
// high-stakes round. Once Fable refused a pass of the chain, the pass goes
// on without it; and once another slot of the pass ran on it, this slot runs
// on its own model, which the chain names to give a different review.
func (s *Service) complexAuditJob(ctx context.Context, a *CodeAudit, m AgentModel) string {
	if m.CLI != "claude" || a.Purpose == AuditFootprint || a.Purpose == AuditCheck || a.Purpose == AuditObjective {
		return ""
	}
	name := auditModelName(m)
	if slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool {
		return x.Round == a.Retries && x.Ran != "" && (refusedEscalation(x) || x.Model != name)
	}) {
		return ""
	}
	if a.Weakest == trustedAuditBar {
		return complexAudit
	}
	round := roundOfKey(a.requestKey)
	if _, reviewer, _ := roundAuditKeys(round); round == 0 || a.requestKey != reviewer {
		return ""
	}
	stakes, err := s.roundStakes(ctx, round)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read a round's stakes for its reviewer's job", "audit", a.ID, "round", round, "err", err)
		}
		return ""
	}
	if stakes.tier != StakesHigh {
		return ""
	}
	return complexReviewer
}

// refusedEscalation: the attempt ran on Fable, and Fable couldn't be had.
func refusedEscalation(x AuditAttempt) bool {
	return x.Ran != "" && (x.Outcome == "spent" || x.Outcome == "busy" || x.Outcome == "model")
}

// fableGone are Claude Code's words for a model the plan can't use.
var fableGone = lazyre.New(`(?i)issue with the selected model|may not exist|not have access|model[_ ]not[_ ]found|invalid model|unknown model`)

// fableRefused: the error of an escalated job is its agent's, and says Fable
// couldn't be had: a limit, or the plan has no such model. A runner's own
// failure (a push, a clone) isn't one, whatever it names.
func fableRefused(msg string) bool {
	return escalationRefused(msg, tempFableModel)
}

func escalationRefused(msg, model string) bool {
	said, ok := agentSaid(msg)
	return ok && (limitText(said) || (strings.Contains(said, model) && fableGone.MatchString(said)))
}

// fableMissing: the error of an escalated job is its agent's, and says the
// plan has no Fable. That says nothing of the owner's quota, however full it
// reads.
func fableMissing(msg string) bool {
	said, ok := agentSaid(msg)
	return ok && fableUnavailable(said)
}

// fableUnavailable: what the agent said names Fable as a model it can't use.
func fableUnavailable(said string) bool {
	return strings.Contains(said, tempFableModel) && fableGone.MatchString(said)
}

// agentSaid is the part of msg its agent's CLI wrote, and whether msg is an
// agent's error (agentFailure) at all.
func agentSaid(msg string) (string, bool) {
	at := agentFailure.FindStringIndex(msg)
	if at == nil {
		return "", false
	}
	return msg[at[1]:], true
}

// withComplex writes why a job is complex in its input, as checkRunnerInput
// left it.
func withComplex(input json.RawMessage, why string) (json.RawMessage, error) {
	var in AgentJob
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, err
	}
	in.Complex = why
	return json.Marshal(in)
}

// jobEscalation is what a runner job's input says of its model.
type jobEscalation struct {
	CLI     string `json:"cli"`
	Model   string `json:"model"`
	Complex string `json:"complex"`
	From    string `json:"escalated_from"`
	Reason  string `json:"escalated_reason"`
}

// escalationOf is the escalation a claimed job's input records; ok is false
// for a job that ran on the model it was asked for.
func escalationOf(input json.RawMessage) (e jobEscalation, ok bool) {
	return e, json.Unmarshal(input, &e) == nil && e.From != "" && e.Model != ""
}

// auditEscalation is the model an audit's job was raised to, named as an
// audit names one, or "".
func (s *Service) auditEscalation(ctx context.Context, job int64) (string, error) {
	var input string
	err := s.db.R.QueryRowContext(ctx, `SELECT input FROM runner_jobs WHERE id = ?`, job).Scan(&input)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	e, ok := escalationOf(json.RawMessage(input))
	if !ok {
		return "", nil
	}
	return auditModelName(AgentModel{CLI: cmp(e.CLI, "claude"), Model: e.Model}), nil
}

// claimedJob is the job a runner is claiming, for escalateClaim.
type claimedJob struct {
	id, sourceID             int64
	kind, cli, input, source string
}

// escalateClaim raises a claimed complex Claude job and returns the input and
// CLI it runs with. During [tempNeonStart, tempFableStart) (before Saturday's
// Claude weekly quota reset, WP-2500), it escalates to Antigravity Gemini 4
// Neon when the claiming runner has Antigravity ready and no sibling Gemini
// audit already ran on the round (falling back to Sonnet, never Fable).
// Independent of WAYPOINT_FABLE_ESCALATE_UNTIL. During
// [tempFableStart, s.fableUntil), it escalates to Fable (WP-2405).
func (s *Service) escalateClaim(ctx context.Context, t *tx, r *Runner, j *claimedJob) (string, string, error) {
	now := s.now()
	if j.cli != "claude" || !slices.Contains(r.Features, FeatureEscalatedModel) {
		return j.input, j.cli, nil
	}
	var in jobEscalation
	if json.Unmarshal([]byte(j.input), &in) != nil || in.Complex == "" {
		return j.input, j.cli, nil
	}
	if f := modelFamily(in.Model); f != "sonnet" && f != "opus" {
		return j.input, j.cli, nil
	}

	// Pre-reset window: escalate to Antigravity Gemini 4 Neon (never Fable).
	if !now.Before(tempNeonStart) && now.Before(tempFableStart) {
		if j.kind == JobReview {
			// JobReview requires checkout confinement, which only claude/opencode support.
			return j.input, j.cli, nil
		}
		if !runnerCLIReady(r, assessorCLI) {
			s.log.InfoContext(ctx, "temporary neon escalation skipped: runner lacks antigravity", "job", j.id, "runner", r.ID, "model", in.Model)
			return j.input, j.cli, nil
		}
		until, err := s.escalationRefusedUntil(ctx, t, r.Owner.ID, assessorCLI, assessorModel)
		if err != nil {
			return "", j.cli, err
		}
		if now.Before(until) {
			s.log.InfoContext(ctx, "temporary neon escalation skipped: Neon refused a job", "job", j.id, "model", in.Model, "until", until)
			return j.input, j.cli, nil
		}
		if j.source == auditSource {
			taken, err := s.roundHasEscalatedOrFamily(ctx, t, j.sourceID, "gemini")
			if err != nil || taken {
				return j.input, j.cli, err
			}
		}
		// Clear $.confine to match runner_jobs.go:204 (JobAudit sets Confine only for
		// reviewCLIs; runner_drivers.go refuses Confine=true on antigravity).
		var out string
		if err := t.QueryRowContext(ctx, `UPDATE runner_jobs SET cli = ?, input = json_remove(json_set(input, '$.cli', ?, '$.model', ?, '$.effort', ?, '$.escalated_from', ?, '$.escalated_reason', ?), '$.confine') WHERE id = ? RETURNING input`,
			assessorCLI, assessorCLI, assessorModel, assessorEffort, in.Model, in.Complex, j.id).Scan(&out); err != nil {
			return "", j.cli, err
		}
		s.log.InfoContext(ctx, "temporary neon escalation", "job", j.id, "from", in.Model, "to", assessorModel, "reason", in.Complex, "until", tempFableStart)
		return out, assessorCLI, nil
	}

	if s.fableUntil.IsZero() || now.Before(tempFableStart) || !now.Before(s.fableUntil) {
		return j.input, j.cli, nil
	}
	until, err := s.fableRefusedUntil(ctx, t, r.Owner.ID)
	if err != nil {
		return "", j.cli, err
	}
	if now.Before(until) {
		s.log.InfoContext(ctx, "temporary fable escalation skipped: Fable refused a job", "job", j.id, "model", in.Model, "until", until)
		return j.input, j.cli, nil
	}
	if j.source == auditSource {
		taken, err := s.roundHasFable(ctx, t, j.sourceID)
		if err != nil || taken {
			return j.input, j.cli, err
		}
	}
	var out string
	if err := t.QueryRowContext(ctx, `UPDATE runner_jobs SET input = json_set(input, '$.model', ?, '$.escalated_from', ?, '$.escalated_reason', ?) WHERE id = ? RETURNING input`,
		tempFableModel, in.Model, in.Complex, j.id).Scan(&out); err != nil {
		return "", j.cli, err
	}
	s.log.InfoContext(ctx, "temporary fable escalation", "job", j.id, "from", in.Model, "to", tempFableModel, "reason", in.Complex, "until", s.fableUntil)
	return out, j.cli, nil
}

// roundHasFable: another audit of audit's review round runs on Fable, or ran.
func (s *Service) roundHasFable(ctx context.Context, t *tx, audit int64) (bool, error) {
	return s.roundHasEscalatedOrFamily(ctx, t, audit, "fable")
}

// roundHasEscalatedOrFamily reports whether another audit of audit's review
// round already ran or is running on the target model family ("fable" for
// Fable-escalated Claude jobs, or "gemini" for any Gemini/Antigravity audit so
// Neon escalation never duplicates a Gemini audit in the same review round).
func (s *Service) roundHasEscalatedOrFamily(ctx context.Context, t *tx, audit int64, family string) (bool, error) {
	var key string
	if err := t.QueryRowContext(ctx, `SELECT coalesce(request_key, '') FROM code_audits WHERE id = ?`, audit).Scan(&key); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	round := roundOfKey(key)
	if round == 0 {
		return false, nil
	}
	k1, k2, k3 := roundAuditKeys(round)
	var taken bool
	err := t.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM code_audits a JOIN runner_jobs j ON j.source = ? AND j.source_id = a.id
		WHERE a.id != ? AND (a.request_key IN (?, ?, ?) OR a.request_key LIKE ?)
		AND j.state IN ('running', 'done') AND (
			(? = 'fable' AND j.cli = 'claude' AND json_valid(j.input) AND coalesce(json_extract(j.input, '$.escalated_from'), '') != '' AND coalesce(json_extract(j.input, '$.model'), '') = ?)
			OR (? = 'gemini' AND (j.cli = ? OR lower(coalesce(a.model, '')) LIKE '%gemini%' OR (json_valid(j.input) AND lower(coalesce(json_extract(j.input, '$.model'), '')) LIKE '%gemini%')))
		))`,
		auditSource, audit, k1, k2, k3, roundFamilyPrefix(round), family, tempFableModel, family, assessorCLI).Scan(&taken)
	return taken, err
}

// sqlEscalationRefusedQuery reads recent failed jobs for owner+cli using
// runner_jobs_prune(finished_at) via +owner_id and +state. For Antigravity, any
// failed job (including assessor rounds) counts; for Claude (Fable), only
// escalated jobs count so ordinary Sonnet/Haiku failures do not suppress Fable.
const sqlEscalationRefusedQuery = `SELECT finished_at, error FROM runner_jobs
	WHERE ` + sqlGuardFinishedRunnerJob + ` AND finished_at >= ?
	AND +owner_id = ? AND cli = ? AND +state = 'failed'
	AND (cli = '` + assessorCLI + `' OR (json_valid(input) AND coalesce(json_extract(input, '$.escalated_from'), '') != ''))`

// fableRefusedUntil is when Fable is worth trying for owner again after the
// jobs it refused: when the error says the limit lifts, and at least
// limitRetry after the job, as an escalated round it refused isn't counted.
func (s *Service) fableRefusedUntil(ctx context.Context, q rowQueryer, owner int64) (time.Time, error) {
	return s.escalationRefusedUntil(ctx, q, owner, claudeCLI, tempFableModel)
}

func (s *Service) escalationRefusedUntil(ctx context.Context, q rowQueryer, owner int64, cli, model string) (time.Time, error) {
	const longest = 8 * 24 * time.Hour
	var until time.Time
	rows, err := q.QueryContext(ctx, sqlEscalationRefusedQuery,
		s.now().Add(-longest).UnixMilli(), owner, cli)
	if err != nil {
		return until, err
	}
	defer rows.Close()
	for rows.Next() {
		var at int64
		var msg string
		if err := rows.Scan(&at, &msg); err != nil {
			return until, err
		}
		if !escalationRefused(msg, model) {
			continue
		}
		ended := msTime(at)
		lifts := ended.Add(limitRetry)
		if t, ok := limitResetIn(msg, ended); ok && t.After(lifts) && t.Sub(ended) <= longest {
			lifts = t
		}
		if lifts.After(until) {
			until = lifts
		}
	}
	return until, rows.Err()
}
