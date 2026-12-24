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
//   - Pre-reset Neon window [tempNeonStart, s.neonUntil) (WP-2500): while
//     Claude Code weekly quota is nearly exhausted before the Saturday 18:00
//     Europe/Madrid reset (2026-12-19T17:00:00Z), complex Claude runner jobs
//     escalate to Antigravity Gemini 4 Neon (never Fable). Controlled
//     independently by WAYPOINT_NEON_ESCALATE_UNTIL (default tempFableStart,
//     overridable or turned off at runtime without affecting Fable).
//   - Temporary Fable window [tempFableStart, s.fableUntil) (WP-2405): until
//     s.fableUntil (default tempFableDefaultUntil, overridable or turned off
//     via WAYPOINT_FABLE_ESCALATE_UNTIL), complex Claude runner jobs run on
//     Fable instead of Sonnet or Opus. Remove after that (WP-2433).
//
// Both windows flow through one claim-time pipeline (activeEscalation ->
// escalateClaim) so kill switches, runner readiness, confinement, refusal
// backoff, and sibling deduplication stay uniform. It is decided once, as a
// runner claims the job, and written in the job's input: what the job runs on
// (model), what it replaced (escalated_from) and why (escalated_reason).
// Everything stored before that (an audit's chain, a babysit round's model)
// names the model the job was asked for, so nothing that plans or compares by
// model knows of the window, and a job still queued when it ends runs on that
// model.
const (
	tempFableModel = "claude-fable-5-2"
	// fableModelPrefix is every Fable version's id: escalation launches the
	// newest one seen, so refusals and siblings are matched on the family.
	fableModelPrefix = "claude-fable"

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

// fableEscalationUntil is when the temporary Fable escalation ends, read once
// at start: the zero time when it is off.
func (s *Service) fableEscalationUntil(raw string) time.Time {
	t, err := parseEscalationUntil(raw, tempFableDefaultUntil)
	if err != nil {
		s.log.Warn("WAYPOINT_FABLE_ESCALATE_UNTIL isn't an RFC 3339 time or off; the temporary Fable escalation is off", "value", strings.TrimSpace(raw), "err", err)
		return time.Time{}
	}
	return t
}

// neonEscalationUntil is when the pre-reset Neon escalation ends, read once at
// start: the zero time when it is off (default tempFableStart).
func (s *Service) neonEscalationUntil(raw string) time.Time {
	t, err := parseEscalationUntil(raw, tempFableStart)
	if err != nil {
		s.log.Warn("WAYPOINT_NEON_ESCALATE_UNTIL isn't an RFC 3339 time or off; the temporary Neon escalation is off", "value", strings.TrimSpace(raw), "err", err)
		return time.Time{}
	}
	return t
}

// parseEscalationUntil parses an escalation window's cutoff env var once at
// start: empty uses fallback, "off" (and synonyms) returns the zero time, and
// an unparseable value returns an error so callers fail safe to off.
func parseEscalationUntil(raw string, fallback time.Time) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	switch strings.ToLower(raw) {
	case "":
		return fallback, nil
	case "off", "0", "false", "disable", "disabled", "none":
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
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

// modelGone are an agent CLI's words for a model the plan can't use.
var modelGone = lazyre.New(`(?i)issue with the selected model|may not exist|not have access|model[_ ]not[_ ]found|model\s+\S+\s+not found|invalid model|unknown model`)

// fableRefused: the error of an escalated job is its agent's, and says Fable
// couldn't be had: a limit, or the plan has no such model. A runner's own
// failure (a push, a clone) isn't one, whatever it names.
func fableRefused(msg string) bool {
	return escalationRefused(msg, claudeCLI, fableModelPrefix)
}

// escalationRefused reports whether an escalated job's failure means the
// target CLI/model couldn't be had: a usage/rate limit, a missing model from
// the agent, or Antigravity's runner-side read-only guard rejecting a job
// whose hooks aren't installed. A runner's own git/checkout failure isn't one,
// whatever it names.
func escalationRefused(msg, cli, model string) bool {
	if cli == assessorCLI && strings.HasPrefix(msg, assessorCLI+" can't run a read-only job here:") {
		return true
	}
	said, ok := agentSaid(msg)
	return ok && (limitText(said) || (strings.Contains(said, model) && modelGone.MatchString(said)))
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
	return strings.Contains(strings.ToLower(said), fableModelPrefix) && modelGone.MatchString(said)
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
	Confine bool   `json:"confine"`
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

// escalationTarget describes one active temporary escalation window for complex
// Claude runner jobs: either the pre-reset Antigravity Neon window (WP-2500) or
// the post-reset Fable window (WP-2405). Both go through one claim-time
// pipeline with independent runtime kill switches (WAYPOINT_NEON_ESCALATE_UNTIL
// and WAYPOINT_FABLE_ESCALATE_UNTIL).
type escalationTarget struct {
	name   string    // "neon" or "fable" (for logs)
	cli    string    // target CLI ("antigravity" or "claude")
	model  string    // target model
	effort string    // target effort ("" keeps the job's own)
	family string    // sibling-audit dedup family ("gemini" or "fable")
	until  time.Time // active window end (for logs)
}

// activeEscalation returns the temporary escalation window active at now, if
// any. The pre-reset Neon window [tempNeonStart, s.neonUntil) takes precedence
// when enabled; the Fable window [tempFableStart, s.fableUntil) applies once
// tempFableStart is reached and Neon is inactive.
func (s *Service) activeEscalation(now time.Time) (escalationTarget, bool) {
	if !s.neonUntil.IsZero() && !now.Before(tempNeonStart) && now.Before(s.neonUntil) {
		return escalationTarget{
			name:   "neon",
			cli:    assessorCLI,
			model:  assessorModel,
			effort: assessorEffort,
			family: "gemini",
			until:  s.neonUntil,
		}, true
	}
	if !s.fableUntil.IsZero() && !now.Before(tempFableStart) && now.Before(s.fableUntil) {
		return escalationTarget{
			name:   "fable",
			cli:    claudeCLI,
			model:  tempFableModel,
			family: "fable",
			until:  s.fableUntil,
		}, true
	}
	return escalationTarget{}, false
}

// escalateClaim raises a claimed complex Claude job under the active temporary
// escalation window (activeEscalation) and returns the input and CLI it runs
// with. Cross-CLI targets require the claiming runner to have the target CLI
// ready and leave non-audit confined jobs on Claude; both targets check recent
// refusals and sibling-audit family deduplication before rewriting the job.
func (s *Service) escalateClaim(ctx context.Context, t *tx, r *Runner, j *claimedJob) (string, string, error) {
	now := s.now()
	target, ok := s.activeEscalation(now)
	if !ok || j.cli != claudeCLI || !slices.Contains(r.Features, FeatureEscalatedModel) {
		return j.input, j.cli, nil
	}
	if target.name == "fable" {
		if latest := s.CurrentModelAlias(ctx, "fable"); latest != "" {
			target.model = latest
		}
	}
	var in jobEscalation
	if json.Unmarshal([]byte(j.input), &in) != nil || in.Complex == "" {
		return j.input, j.cli, nil
	}
	if f := modelFamily(in.Model); f != "sonnet" && f != "opus" {
		return j.input, j.cli, nil
	}
	if target.cli != j.cli {
		if !slices.Contains(reviewCLIs, target.cli) && j.kind != JobAudit && (j.kind == JobReview || in.Confine) {
			// Non-audit confined jobs (such as JobReview) require checkout
			// confinement, which only reviewCLIs support (runner_jobs.go:198-204).
			return j.input, j.cli, nil
		}
		if !runnerCLIReady(r, target.cli) {
			s.log.InfoContext(ctx, "temporary escalation skipped: runner lacks target cli", "target", target.name, "cli", target.cli, "job", j.id, "runner", r.ID, "model", in.Model)
			return j.input, j.cli, nil
		}
	}
	until, err := s.escalationRefusedUntil(ctx, t, r.Owner.ID, target.cli, target.model)
	if err != nil {
		return "", j.cli, err
	}
	if now.Before(until) {
		s.log.InfoContext(ctx, "temporary escalation skipped: target refused a job", "target", target.name, "job", j.id, "model", in.Model, "until", until)
		return j.input, j.cli, nil
	}
	if j.source == auditSource {
		taken, err := s.roundHasEscalatedOrFamily(ctx, t, j.sourceID, target.family)
		if err != nil || taken {
			return j.input, j.cli, err
		}
	}
	out, cli, err := s.applyEscalation(ctx, t, j, target, in)
	if err != nil {
		return "", j.cli, err
	}
	if cli == j.cli && target.cli != j.cli {
		return out, cli, nil
	}
	s.log.InfoContext(ctx, "temporary escalation", "target", target.name, "job", j.id, "from", in.Model, "to", target.model, "reason", in.Complex, "until", target.until)
	return out, cli, nil
}

// applyEscalation persists the escalated CLI/model/markers on runner_jobs and
// returns the updated input JSON and CLI. Confinement support is derived
// directly from reviewCLIs (matching runner_jobs.go:198-204): non-audit
// confined jobs never move to a non-confined CLI, and moving to a non-confined
// CLI clears $.confine so runner_drivers.go never rejects the job.
func (s *Service) applyEscalation(ctx context.Context, t *tx, j *claimedJob, target escalationTarget, in jobEscalation) (string, string, error) {
	var out string
	if target.cli != j.cli {
		if !slices.Contains(reviewCLIs, target.cli) {
			if j.kind != JobAudit && (j.kind == JobReview || in.Confine) {
				return j.input, j.cli, nil
			}
			// Clear $.confine to match runner_jobs.go:204 (JobAudit sets Confine
			// only for reviewCLIs; runner_drivers.go refuses Confine=true on non-confined CLIs).
			err := t.QueryRowContext(ctx, `UPDATE runner_jobs SET cli = ?, input = json_remove(json_set(input, '$.cli', ?, '$.model', ?, '$.effort', ?, '$.escalated_from', ?, '$.escalated_reason', ?), '$.confine') WHERE id = ? RETURNING input`,
				target.cli, target.cli, target.model, target.effort, in.Model, in.Complex, j.id).Scan(&out)
			return out, target.cli, err
		}
		err := t.QueryRowContext(ctx, `UPDATE runner_jobs SET cli = ?, input = json_set(input, '$.cli', ?, '$.model', ?, '$.effort', ?, '$.escalated_from', ?, '$.escalated_reason', ?) WHERE id = ? RETURNING input`,
			target.cli, target.cli, target.model, target.effort, in.Model, in.Complex, j.id).Scan(&out)
		return out, target.cli, err
	}
	err := t.QueryRowContext(ctx, `UPDATE runner_jobs SET input = json_set(input, '$.model', ?, '$.escalated_from', ?, '$.escalated_reason', ?) WHERE id = ? RETURNING input`,
		target.model, in.Model, in.Complex, j.id).Scan(&out)
	return out, target.cli, err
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
			(? = 'fable' AND j.cli = 'claude' AND json_valid(j.input) AND coalesce(json_extract(j.input, '$.escalated_from'), '') != '' AND coalesce(json_extract(j.input, '$.model'), '') LIKE ?)
			OR (? = 'gemini' AND (j.cli = ? OR lower(coalesce(a.model, '')) LIKE '%gemini%' OR lower(coalesce(a.target_family, '')) = 'gemini' OR (json_valid(j.input) AND lower(coalesce(json_extract(j.input, '$.model'), '')) LIKE '%gemini%')))
		))`,
		auditSource, audit, k1, k2, k3, roundFamilyPrefix(round), family, fableModelPrefix+"%", family, assessorCLI).Scan(&taken)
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
	return s.escalationRefusedUntil(ctx, q, owner, claudeCLI, fableModelPrefix)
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
		if !escalationRefused(msg, cli, model) {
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
