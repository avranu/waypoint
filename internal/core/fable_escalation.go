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

// The temporary Fable escalation (WP-2405): until tempFableDefaultUntil a
// complex Claude runner job runs on Fable instead of Sonnet or Opus. Remove
// it after that (WP-2433).
//
// It is decided once, as a runner claims the job (escalateClaim), and written
// in the job's input: what the job runs on (model), what it replaced
// (escalated_from) and why (escalated_reason). Everything stored before that
// (an audit's chain, a babysit round's model) names the model the job was
// asked for, so nothing that plans or compares by model knows of the window,
// and a job still queued when it ends runs on that model.
const (
	tempFableModel = "claude-fable-5-2"

	complexStrongRound   = "babysit strong rung"
	complexAssessorRound = "babysit assessor rung"
	complexReviewer      = "high-stakes Claude reviewer"
	complexAudit         = "high-stakes Claude audit"
)

var (
	tempFableStart        = time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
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
// its rounds are raised to the dearest.
func complexRound(r rung, babysitOn string) string {
	if modelFamily(babysitOn) == "haiku" {
		return ""
	}
	switch r {
	case rungStrong:
		return complexStrongRound
	case rungAssessor:
		return complexAssessorRound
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
	said, ok := agentSaid(msg)
	return ok && (limitText(said) || fableUnavailable(said))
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
	return auditModelName(AgentModel{CLI: "claude", Model: e.Model}), nil
}

// claimedJob is the job a runner is claiming, for escalateClaim.
type claimedJob struct {
	id, sourceID       int64
	cli, input, source string
}

// escalateClaim raises a claimed job to Fable and returns the input it runs
// with. It leaves the job on its own model unless Waypoint queued it as
// complex, the window is on, r's wp knows of raised jobs, Fable hasn't
// just refused the owner, and no other audit of the same review round has it
// (two reviews by one model are the same review twice).
func (s *Service) escalateClaim(ctx context.Context, t *tx, r *Runner, j *claimedJob) (string, error) {
	now := s.now()
	if j.cli != "claude" || now.Before(tempFableStart) || !now.Before(s.fableUntil) || !slices.Contains(r.Features, FeatureEscalatedModel) {
		return j.input, nil
	}
	var in jobEscalation
	if json.Unmarshal([]byte(j.input), &in) != nil || in.Complex == "" {
		return j.input, nil
	}
	if f := modelFamily(in.Model); f != "sonnet" && f != "opus" {
		return j.input, nil
	}
	until, err := s.fableRefusedUntil(ctx, t, r.Owner.ID)
	if err != nil {
		return "", err
	}
	if now.Before(until) {
		s.log.InfoContext(ctx, "temporary fable escalation skipped: Fable refused a job", "job", j.id, "model", in.Model, "until", until)
		return j.input, nil
	}
	if j.source == auditSource {
		taken, err := s.roundHasFable(ctx, t, j.sourceID)
		if err != nil || taken {
			return j.input, err
		}
	}
	var out string
	if err := t.QueryRowContext(ctx, `UPDATE runner_jobs SET input = json_set(input, '$.model', ?, '$.escalated_from', ?, '$.escalated_reason', ?) WHERE id = ? RETURNING input`,
		tempFableModel, in.Model, in.Complex, j.id).Scan(&out); err != nil {
		return "", err
	}
	s.log.InfoContext(ctx, "temporary fable escalation", "job", j.id, "from", in.Model, "to", tempFableModel, "reason", in.Complex, "until", s.fableUntil)
	return out, nil
}

// roundHasFable: another audit of audit's review round runs on Fable, or ran.
func (s *Service) roundHasFable(ctx context.Context, t *tx, audit int64) (bool, error) {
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
		AND j.state IN ('running', 'done') AND coalesce(json_extract(j.input, '$.escalated_from'), '') != '')`,
		auditSource, audit, k1, k2, k3, roundFamilyPrefix(round)).Scan(&taken)
	return taken, err
}

// fableRefusedUntil is when Fable is worth trying for owner again after the
// jobs it refused: when the error says the limit lifts, and at least
// limitRetry after the job, as an escalated round it refused isn't counted.
func (s *Service) fableRefusedUntil(ctx context.Context, q rowQueryer, owner int64) (time.Time, error) {
	const longest = 8 * 24 * time.Hour
	var until time.Time
	rows, err := q.QueryContext(ctx, `SELECT finished_at, error FROM runner_jobs
		WHERE owner_id = ? AND state = 'failed' AND finished_at >= ? AND coalesce(json_extract(input, '$.escalated_from'), '') != ''`,
		owner, s.now().Add(-longest).UnixMilli())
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
		if !fableRefused(msg) {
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
