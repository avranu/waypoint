package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/lazyre"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

// Runtime-configurable claim-time escalation for complex Claude runner jobs
// (WP-2723, replacing the hardcoded Fable/Neon windows from WP-2405/WP-2500).
//
// Escalation is off by default and configured at runtime in server_settings
// under jobEscalationSettingKey (via Admin -> AI, GET/PUT
// /api/v1/admin/job-escalation, or `wp runner escalation`) with zero code
// changes or restarts. When enabled (and before any optional RFC 3339 cutoff),
// complex Claude runner jobs (babysit strong rungs and high-stakes Claude
// audits/reviewers) are rewritten once at claim time in runner_jobs.input:
// what the job runs on (cli/model/effort), what it replaced (escalated_from),
// and why (escalated_reason). Everything stored before claim time (an audit's
// chain, a babysit round's model) names the model the job was asked for, so a
// job still queued when escalation is turned off or expires runs on that model.
const (
	jobEscalationSettingKey = "job_escalation"

	complexStrongRound = "babysit strong rung"
	complexReviewer    = "high-stakes Claude reviewer"
	complexAudit       = "high-stakes Claude audit"
)

// JobEscalationSettings is the server-wide runtime configuration for
// claim-time escalation of complex Claude runner jobs.
type JobEscalationSettings struct {
	Enabled bool       `json:"enabled"`
	Active  bool       `json:"active"`
	CLI     string     `json:"cli,omitempty"`
	Model   string     `json:"model,omitempty"`
	Effort  string     `json:"effort,omitempty"`
	Until   *time.Time `json:"until,omitempty"`
	Expired bool       `json:"expired,omitempty"`
	Source  string     `json:"source"`
	// Presets are the Admin form's quick fills.
	Presets []JobEscalationPreset `json:"presets"`
}

// JobEscalationPreset is one suggested escalation target and effort.
type JobEscalationPreset struct {
	Label  string `json:"label"`
	Target string `json:"target"`
	Effort string `json:"effort"`
}

// jobEscalationPresets names the Antigravity models ownerID's online runners
// report, as the audit fallbacks read them: an offline runner's newer model, or
// Claude Code's newest Sonnet, may be one no Antigravity runner here has.
func (s *Service) jobEscalationPresets(ctx context.Context, ownerID int64) []JobEscalationPreset {
	neon := s.latestAntigravityModelFor(ctx, ownerID, "gemini-neon", antigravityAuditModel)
	sonnet := s.antigravitySonnetAuditModelFor(ctx, ownerID)
	return []JobEscalationPreset{
		{Label: "Antigravity Neon", Target: auditModelName(neon), Effort: "high"},
		{Label: "Antigravity Sonnet", Target: auditModelName(sonnet), Effort: "high"},
		{Label: "Claude Sonnet", Target: auditModelName(claudeSonnetAuditModel)},
	}
}

// JobEscalationSettingsInput updates JobEscalationSettings. Nil fields stay as
// they are; Reset clears everything back to the built-in default (off).
type JobEscalationSettingsInput struct {
	Enabled *bool   `json:"enabled,omitempty"`
	Target  *string `json:"target,omitempty"`
	CLI     *string `json:"cli,omitempty"`
	Model   *string `json:"model,omitempty"`
	Effort  *string `json:"effort,omitempty"`
	Until   *string `json:"until,omitempty"`
	Reset   bool    `json:"reset,omitempty"`
}

type storedJobEscalation struct {
	Enabled bool   `json:"enabled,omitempty"`
	CLI     string `json:"cli,omitempty"`
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Until   string `json:"until,omitempty"`
}

func readJobEscalationSettings(ctx context.Context, q queryer) (storedJobEscalation, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, jobEscalationSettingKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return storedJobEscalation{}, nil
	}
	if err != nil {
		return storedJobEscalation{}, err
	}
	var st storedJobEscalation
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return storedJobEscalation{}, fmt.Errorf("decode %s setting: %w", jobEscalationSettingKey, err)
	}
	return st, nil
}

func parseEscalationTarget(raw string) (cli, model string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", nil
	}
	left, right, ok := strings.Cut(raw, "/")
	if !ok {
		return "", "", invalid("escalation target %q must be cli/model (e.g. antigravity/gemini-4-neon-high)", raw)
	}
	cli = strings.ToLower(strings.TrimSpace(left))
	model = strings.TrimSpace(right)
	if err := validateEscalationTarget(cli, model); err != nil {
		return "", "", err
	}
	return cli, model, nil
}

func validateEscalationTarget(cli, model string) error {
	cli = strings.ToLower(strings.TrimSpace(cli))
	model = strings.TrimSpace(model)
	if cli == "" || model == "" {
		return invalid("escalation target needs both cli and model (e.g. antigravity/gemini-4-neon-high)")
	}
	if cli == GatewayCLI || cli == "openllms" {
		return invalid("claim-time escalation must target a runner CLI (%s), not %q", strings.Join(runnerCLIs, ", "), cli)
	}
	if !slices.Contains(runnerCLIs, cli) {
		return invalid("escalation cli %q must be one of %s", cli, strings.Join(runnerCLIs, ", "))
	}
	if cli == "opencode" && opencode.DirectZen(model) {
		return invalid("direct OpenCode Zen model %q isn't allowed; route through opencode/openllms/<model> instead", model)
	}
	if !modelRE.MatchString(model) {
		return invalid("escalation model %q isn't allowed", model)
	}
	return nil
}

func (s *Service) jobEscalationView(st storedJobEscalation) *JobEscalationSettings {
	now := s.now()
	out := &JobEscalationSettings{
		Enabled: st.Enabled,
		CLI:     st.CLI,
		Model:   st.Model,
		Effort:  st.Effort,
		Source:  "default",
	}
	if st != (storedJobEscalation{}) {
		out.Source = "settings"
	}
	var until time.Time
	hasUntil := false
	if st.Until != "" {
		if t, err := time.Parse(time.RFC3339, st.Until); err == nil {
			u := t.UTC()
			out.Until = &u
			until = u
			hasUntil = true
		}
	}
	if st.Enabled && st.CLI != "" && st.Model != "" {
		if hasUntil && !now.Before(until) {
			out.Expired = true
		} else {
			out.Active = true
		}
	}
	return out
}

// GetJobEscalationSettings returns the server-wide complex-job escalation
// settings to an admin.
func (s *Service) GetJobEscalationSettings(ctx context.Context, actor *Actor) (*JobEscalationSettings, error) {
	if !actor.IsAdmin() {
		return nil, forbidden("only admins can see complex job escalation settings")
	}
	st, err := readJobEscalationSettings(ctx, s.db.R)
	if err != nil {
		return nil, err
	}
	out := s.jobEscalationView(st)
	out.Presets = s.jobEscalationPresets(ctx, actor.ID())
	return out, nil
}

// SetJobEscalationSettings updates the server-wide complex-job escalation
// settings at runtime (admins, people only).
func (s *Service) SetJobEscalationSettings(ctx context.Context, actor *Actor, in JobEscalationSettingsInput) (*JobEscalationSettings, error) {
	if !actor.IsAdmin() {
		return nil, forbidden("only admins can change complex job escalation settings")
	}
	if err := actor.RequireHuman("changing complex job escalation settings"); err != nil {
		return nil, err
	}
	if in.Target != nil && (in.CLI != nil || in.Model != nil) {
		return nil, invalid("pass either target (cli/model) or cli+model, not both")
	}
	var parsedTargetCLI, parsedTargetModel string
	if !in.Reset && in.Target != nil {
		var err error
		if parsedTargetCLI, parsedTargetModel, err = parseEscalationTarget(*in.Target); err != nil {
			return nil, err
		}
	}
	var parsedEffort string
	if !in.Reset && in.Effort != nil {
		parsedEffort = strings.ToLower(strings.TrimSpace(*in.Effort))
		if !slices.Contains(sessionEfforts, parsedEffort) {
			return nil, invalid("effort must be one of %s (or empty)", strings.Join(sessionEfforts[1:], ", "))
		}
	}
	var parsedUntil string
	if !in.Reset && in.Until != nil {
		raw := strings.TrimSpace(*in.Until)
		switch strings.ToLower(raw) {
		case "", "none", "off", "forever":
			parsedUntil = ""
		default:
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return nil, invalid("until must be an RFC 3339 timestamp (e.g. 2026-12-31T17:00:00Z) or empty")
			}
			parsedUntil = t.UTC().Format(time.RFC3339)
		}
	}

	var next storedJobEscalation
	err := s.write(ctx, actor, func(t *tx) error {
		before, readErr := readJobEscalationSettings(ctx, t)
		if readErr != nil && !in.Reset {
			return readErr
		}
		if in.Reset {
			next = storedJobEscalation{}
		} else {
			next = before
			if in.Target != nil {
				next.CLI, next.Model = parsedTargetCLI, parsedTargetModel
			}
			if in.CLI != nil {
				next.CLI = strings.ToLower(strings.TrimSpace(*in.CLI))
			}
			if in.Model != nil {
				next.Model = strings.TrimSpace(*in.Model)
			}
			if in.Effort != nil {
				next.Effort = parsedEffort
			}
			if in.Until != nil {
				next.Until = parsedUntil
			}
			if in.Enabled != nil {
				next.Enabled = *in.Enabled
			}
			if next.CLI != "" || next.Model != "" {
				if err := validateEscalationTarget(next.CLI, next.Model); err != nil {
					return err
				}
			}
			if next.Enabled && (next.CLI == "" || next.Model == "") {
				return invalid("complex job escalation needs a target cli/model when enabled")
			}
		}
		isDefault := next == (storedJobEscalation{})
		var err error
		if isDefault {
			_, err = t.ExecContext(ctx, `DELETE FROM server_settings WHERE key = ?`, jobEscalationSettingKey)
		} else {
			var raw []byte
			if raw, err = json.Marshal(next); err != nil {
				return err
			}
			_, err = t.ExecContext(ctx, `INSERT INTO server_settings(key, value) VALUES (?, ?)
				ON CONFLICT(key) DO UPDATE SET value = excluded.value`, jobEscalationSettingKey, string(raw))
		}
		if err != nil {
			return err
		}
		if readErr != nil || before != next {
			detail := "turned off (default)"
			if next.Enabled {
				detail = "enabled -> " + next.CLI + "/" + next.Model
				if next.Effort != "" {
					detail += " (effort " + next.Effort + ")"
				}
				if next.Until != "" {
					detail += " until " + next.Until
				}
			} else if !isDefault {
				detail = "disabled (kept target " + next.CLI + "/" + next.Model + ")"
			}
			t.audit(AuditEntry{Action: "settings.job_escalation", Category: AuditSettings, TargetType: "setting",
				Target: "Complex job escalation", URL: "/admin?tab=ai", Detail: detail})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := s.jobEscalationView(next)
	out.Presets = s.jobEscalationPresets(ctx, actor.ID())
	return out, nil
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
// high-stakes round. Once an escalation target refused a pass of the chain,
// the pass goes on without it; and once another slot of the pass ran on an
// escalated model, this slot runs on its own model, which the chain names to
// give a different review.
func (s *Service) complexAuditJob(ctx context.Context, a *CodeAudit, m AgentModel) string {
	if m.CLI != "claude" || a.Purpose == AuditFootprint || a.Purpose == AuditCheck || a.Purpose == AuditObjective {
		return ""
	}
	name := auditModelName(m)
	if slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool {
		return x.Round == a.Retries && attemptEscalated(x) && (refusedEscalation(x) || x.Model != name)
	}) {
		return ""
	}
	if isTrustedAuditBar(a.Weakest) {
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

// attemptEscalated reports whether x was rewritten by claim-time escalation
// rather than merely recording an opencode/openllms served_model in Ran.
func attemptEscalated(x AuditAttempt) bool {
	if x.Escalated {
		return true
	}
	return x.Ran != "" && !strings.HasPrefix(x.Model, "opencode/openllms/") && !strings.HasPrefix(x.Ran, "opencode/openllms/")
}

// refusedEscalation: the attempt ran on an escalated model, and it couldn't be had.
func refusedEscalation(x AuditAttempt) bool {
	return attemptEscalated(x) && (x.Outcome == "spent" || x.Outcome == "busy" || x.Outcome == "model")
}

// modelGone are an agent CLI's words for a model the plan can't use.
var modelGone = lazyre.New(`(?i)issue with the selected model|may not exist|not have access|model[_ ]not[_ ]found|model\s+\S+\s+not found|invalid model|unknown model`)

// noModelAtBarText reports whether an agent error says OpenLLMs had no model
// meeting the job's capability bar.
func noModelAtBarText(text string) bool {
	low := strings.ToLower(text)
	return strings.Contains(low, gatewayNoModelAtBar) || strings.Contains(low, "nothing at the quality bar")
}

// escalationRefused reports whether an escalated job's failure means the
// target CLI/model couldn't be had: a usage/rate limit, a missing model from
// the agent, an OpenLLMs capability-bar refusal on opencode/openllms/*, or
// Antigravity's runner-side read-only guard rejecting a job whose hooks aren't
// installed. A runner's own git/checkout failure isn't one, whatever it names.
func escalationRefused(msg, cli, model string) bool {
	if cli == assessorCLI && strings.HasPrefix(msg, assessorCLI+" can't run a read-only job here:") {
		return true
	}
	said, ok := agentSaid(msg)
	if !ok {
		return false
	}
	if limitText(said) || modelUnavailable(said, model) {
		return true
	}
	return cli == "opencode" && opencode.IsOpenLLMs(model) && noModelAtBarText(said)
}

// escalatedModelMissing reports whether an escalated job's error is its
// agent's and says the plan has no such model. That says nothing of the
// owner's overall quota, however full it reads.
func escalatedModelMissing(msg, model string) bool {
	said, ok := agentSaid(msg)
	return ok && modelUnavailable(said, model)
}

func modelUnavailable(said, model string) bool {
	if !modelGone.MatchString(said) {
		return false
	}
	lowSaid := strings.ToLower(said)
	lowModel := strings.ToLower(strings.TrimSpace(model))
	if lowModel == "" {
		return false
	}
	if strings.Contains(lowSaid, lowModel) {
		return true
	}
	if fam := modelFamily(lowModel); fam != "" && fam != lowModel && strings.Contains(lowSaid, fam) {
		return true
	}
	return false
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
	Effort  string `json:"effort"`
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

// escalationTarget describes the active runtime-configured escalation target
// for complex Claude runner jobs.
type escalationTarget struct {
	cli    string    // target CLI (e.g. "antigravity", "claude")
	model  string    // target model
	effort string    // target effort ("" keeps the job's own)
	until  time.Time // optional window end (zero when no expiry)
}

func runnerReadyForEscalation(r *Runner, cli, model string) bool {
	if cli == "opencode" && opencode.IsOpenLLMs(model) {
		return opencodeOpenLLMsReady(r)
	}
	return runnerCLIReady(r, cli)
}

func canEscalateCLI(targetCLI, jobKind string, confine bool) bool {
	if slices.Contains(reviewCLIs, targetCLI) {
		return true
	}
	if jobKind == JobAudit {
		return true
	}
	// Non-audit confined jobs (such as JobReview or confined JobAgent) require
	// checkout confinement, which only reviewCLIs support (runner_jobs.go:263-270).
	return jobKind != JobReview && !confine
}

// activeEscalation reads the server_settings job_escalation config at now and
// returns the active target if enabled and not expired.
func (s *Service) activeEscalation(ctx context.Context, q queryer, now time.Time) (escalationTarget, bool, error) {
	st, err := readJobEscalationSettings(ctx, q)
	if err != nil {
		return escalationTarget{}, false, err
	}
	if !st.Enabled || st.CLI == "" || st.Model == "" {
		return escalationTarget{}, false, nil
	}
	if err := validateEscalationTarget(st.CLI, st.Model); err != nil {
		return escalationTarget{}, false, nil
	}
	var until time.Time
	if st.Until != "" {
		t, err := time.Parse(time.RFC3339, st.Until)
		if err != nil || !now.Before(t.UTC()) {
			return escalationTarget{}, false, nil
		}
		until = t.UTC()
	}
	return escalationTarget{
		cli:    st.CLI,
		model:  st.Model,
		effort: st.Effort,
		until:  until,
	}, true, nil
}

// resolveEscalationTargetModel resolves a bare non-native Claude family alias
// (e.g. "fable", "mythos", with optional bracket suffix like "fable[1m]") via
// the model registry at claim time so configuring claude/fable automatically
// tracks newly observed Fable versions with zero code changes (WP-2677,
// WP-2723). Native Claude CLI aliases ("sonnet", "opus", "haiku") stay bare so
// Claude Code resolves them natively.
func (s *Service) resolveEscalationTargetModel(ctx context.Context, cli, model string) string {
	if cli != claudeCLI {
		return model
	}
	base, rest, hasBracket := strings.Cut(strings.TrimSpace(model), "[")
	low := strings.ToLower(strings.TrimSpace(base))
	switch low {
	case "", "sonnet", "opus", "haiku":
		return model
	}
	if key := normalizeAliasKey(low); key != "" {
		if latest := s.CurrentModelAlias(ctx, key); latest != "" && strings.HasPrefix(latest, "claude-") {
			if hasBracket {
				return latest + "[" + rest
			}
			return latest
		}
	}
	return model
}

// escalateClaim raises a claimed complex Claude job under the active runtime
// escalation setting (activeEscalation) and returns the input and CLI it runs
// with. Cross-CLI targets require the claiming runner to have the target CLI
// ready and leave non-audit confined jobs on Claude; all targets check recent
// refusals and sibling-audit family deduplication before rewriting the job.
func (s *Service) escalateClaim(ctx context.Context, t *tx, r *Runner, j *claimedJob) (string, string, error) {
	now := s.now()
	target, ok, err := s.activeEscalation(ctx, t, now)
	if err != nil {
		s.log.WarnContext(ctx, "read complex job escalation settings", "job", j.id, "err", err)
		return j.input, j.cli, nil
	}
	if !ok || j.cli != claudeCLI || !slices.Contains(r.Features, FeatureEscalatedModel) {
		return j.input, j.cli, nil
	}
	target.model = s.resolveEscalationTargetModel(ctx, target.cli, target.model)
	var in jobEscalation
	if json.Unmarshal([]byte(j.input), &in) != nil || in.Complex == "" {
		return j.input, j.cli, nil
	}
	if f := modelFamily(in.Model); f != "sonnet" && f != "opus" {
		return j.input, j.cli, nil
	}
	if target.cli == j.cli && strings.EqualFold(target.model, in.Model) {
		return j.input, j.cli, nil
	}
	if target.cli != j.cli {
		if !canEscalateCLI(target.cli, j.kind, in.Confine) {
			return j.input, j.cli, nil
		}
		if !runnerReadyForEscalation(r, target.cli, target.model) {
			s.log.InfoContext(ctx, "job escalation skipped: runner lacks target cli", "cli", target.cli, "model", target.model, "job", j.id, "runner", r.ID, "from", in.Model)
			return j.input, j.cli, nil
		}
	}
	until, err := s.escalationRefusedUntil(ctx, t, r.Owner.ID, target.cli, target.model)
	if err != nil {
		return "", j.cli, err
	}
	if now.Before(until) {
		s.log.InfoContext(ctx, "job escalation skipped: target refused a job", "cli", target.cli, "model", target.model, "job", j.id, "from", in.Model, "until", until)
		return j.input, j.cli, nil
	}
	if j.source == auditSource {
		taken, err := s.roundHasEscalatedOrFamily(ctx, t, j.sourceID, target)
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
	s.log.InfoContext(ctx, "job escalation", "cli", target.cli, "job", j.id, "from", in.Model, "to", target.model, "reason", in.Complex, "until", target.until)
	return out, cli, nil
}

// applyEscalation persists the escalated CLI/model/markers on runner_jobs and
// returns the updated input JSON and CLI. Confinement support is derived
// directly from reviewCLIs (matching runner_jobs.go:263-270): non-audit
// confined jobs never move to a non-confined CLI, and moving an audit to a
// non-confined CLI clears $.confine so runner_drivers.go never rejects the job.
// Escalating an audit to opencode/openllms/* attaches the audit's OpenLLMs
// capability-bar and family-exclusion routing fields (openLLMsAuditRouting) so
// the runner starts the routing proxy just like a native OpenLLMs audit slot.
func (s *Service) applyEscalation(ctx context.Context, t *tx, j *claimedJob, target escalationTarget, in jobEscalation) (string, string, error) {
	if target.cli != j.cli && !canEscalateCLI(target.cli, j.kind, in.Confine) {
		return j.input, j.cli, nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(j.input), &obj); err != nil {
		return "", j.cli, err
	}
	obj["model"] = target.model
	obj["escalated_from"] = in.Model
	obj["escalated_reason"] = in.Complex
	// Never carry a prior model/CLI's warm resume_session across ANY escalation
	// (same-CLI model change or cross-CLI switch).
	delete(obj, "resume_session")
	if target.cli != j.cli {
		obj["cli"] = target.cli
		if wk, _ := obj["warm_key"].(string); strings.TrimSpace(wk) != "" {
			if WarmAuditCLISupported(target.cli) {
				obj["warm_ttl_secs"] = WarmAuditDefaultTTLSecs(target.cli)
			} else {
				delete(obj, "warm_key")
				delete(obj, "warm_ttl_secs")
			}
		} else {
			delete(obj, "warm_ttl_secs")
		}
		if effort := cmp(target.effort, in.Effort); effort != "" {
			obj["effort"] = effort
		}
		if !slices.Contains(reviewCLIs, target.cli) {
			// Clear $.confine to match runner_jobs.go:270 (JobAudit sets Confine
			// only for reviewCLIs; runner_drivers.go refuses Confine=true on non-confined CLIs).
			delete(obj, "confine")
		}
	} else if target.effort != "" {
		obj["effort"] = target.effort
	}
	if j.source == auditSource && target.cli == "opencode" && opencode.IsOpenLLMs(target.model) {
		var a CodeAudit
		var excludeFams string
		err := t.QueryRowContext(ctx, `SELECT purpose, weakest, coalesce(target_family, ''), coalesce(exclude_families, '[]'), coalesce(gateway_paid, ''), coalesce(author_model, '') FROM code_audits WHERE id = ?`, j.sourceID).
			Scan(&a.Purpose, &a.Weakest, &a.targetFamily, &excludeFams, &a.gatewayPaid, &a.authorModel)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", j.cli, err
		}
		if err == nil {
			a.excludeFamilies = listJSON(excludeFams)
			if targetFam := modelFamilyOf(target.model); targetFam != "" && a.targetFamily != "" && !strings.EqualFold(targetFam, a.targetFamily) {
				// Explicit non-virtual model target overrides an incompatible
				// target_family exclude list while keeping the weakest bar.
				a.targetFamily = ""
			}
			weakest, paid, exclude, families, exFams := openLLMsAuditRouting(&a)
			if weakest != "" {
				obj["gateway_weakest"] = weakest
			}
			if paid != "" {
				obj["gateway_paid"] = paid
			}
			if len(exclude) > 0 {
				if clean, cerr := cleanGatewayExclude(exclude); cerr == nil && len(clean) > 0 {
					obj["gateway_exclude"] = clean
				}
			}
			if len(families) > 0 {
				if clean, cerr := cleanGatewayFamilies(families); cerr == nil && len(clean) > 0 {
					obj["gateway_families"] = clean
				}
			}
			if len(exFams) > 0 {
				if clean, cerr := cleanGatewayFamilies(exFams); cerr == nil && len(clean) > 0 {
					obj["gateway_exclude_families"] = clean
				}
			}
		}
	} else if j.source == babysitSource && target.cli == "opencode" && opencode.IsOpenLLMs(target.model) {
		// Escalating a babysit strong rung to opencode/openllms/* must keep
		// free-only OpenLLMs routing (matching babysit.go; WP-2870).
		obj["gateway_paid"] = "never"
		if strings.EqualFold(target.model, opencode.OpenLLMsCode) {
			obj["gateway_weakest"] = babysitStrongBar
		}
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return "", j.cli, err
	}
	out := string(raw)
	if target.cli != j.cli {
		_, err = t.ExecContext(ctx, `UPDATE runner_jobs SET cli = ?, input = ? WHERE id = ?`, target.cli, out, j.id)
		return out, target.cli, err
	}
	_, err = t.ExecContext(ctx, `UPDATE runner_jobs SET input = ? WHERE id = ?`, out, j.id)
	return out, target.cli, err
}

// roundHasEscalatedOrFamily reports whether another audit of audit's review
// round already ran or is running on the escalation target's family/pool.
//
// Because claim-time escalation only rewrites Claude jobs, a Claude-family
// target (whether same-CLI like claude/fable or cross-CLI like
// antigravity/claude-sonnet-5-5-high) is NOT blocked by an ordinary
// non-escalated Claude CLI sibling; it is only blocked by another sibling
// already escalated to that CLI+sub-family or (for cross-CLI) already running
// on that target CLI in the Claude family. Non-Claude targets (e.g.
// antigravity/gemini-4-neon-high) deduplicate against any sibling already
// representing that non-Claude family in the round.
const roundHasEscalatedOrFamilySQL = `SELECT coalesce(j.cli, ''), coalesce(a.model, ''), coalesce(a.target_family, ''), coalesce(j.input, '')
	FROM code_audits a CROSS JOIN runner_jobs j ON j.source = ? AND j.source_id = a.id
	WHERE a.id != ? AND (a.request_key IN (?, ?, ?) OR (a.request_key >= ? AND a.request_key < ?))
	AND j.state IN ('running', 'done')`

func (s *Service) roundHasEscalatedOrFamily(ctx context.Context, t *tx, audit int64, target escalationTarget) (bool, error) {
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
	famLo, famHi := roundFamilyRange(round)
	rows, err := t.QueryContext(ctx, roundHasEscalatedOrFamilySQL,
		auditSource, audit, k1, k2, k3, famLo, famHi)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	targetFam := modelFamilyOf(target.model)
	claudeTarget := target.cli == claudeCLI || targetFam == "claude"
	targetSubFam := modelFamily(target.model)
	for rows.Next() {
		var sibCLI, sibAuditModel, sibTargetFamily, sibInput string
		if err := rows.Scan(&sibCLI, &sibAuditModel, &sibTargetFamily, &sibInput); err != nil {
			return false, err
		}
		var sibIn jobEscalation
		_ = json.Unmarshal([]byte(sibInput), &sibIn)
		sibFam := modelFamilyOf(sibIn.Model)
		if claudeTarget {
			if sibCLI == target.cli && sibIn.From != "" && modelFamily(sibIn.Model) == targetSubFam {
				return true, nil
			}
			if target.cli != claudeCLI && sibCLI == target.cli && (sibFam == "" || sibFam == "claude") {
				return true, nil
			}
			continue
		}
		if sibCLI == target.cli {
			// Match same-CLI siblings only when they share the same model family
			// (or neither carries a recognizable family), so e.g. Antigravity
			// Gemini deduplicates against Gemini without blocking unrelated pools.
			if sibFam == "" || targetFam == "" || sibFam == targetFam {
				return true, nil
			}
		}
		if targetFam != "" && (strings.EqualFold(sibTargetFamily, targetFam) ||
			modelFamilyOf(sibAuditModel) == targetFam ||
			sibFam == targetFam) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// sqlEscalationRefusedQuery reads recent failed jobs for owner+cli using
// runner_jobs_prune(finished_at) via +owner_id and +state. For non-Claude CLIs
// (e.g. Antigravity), any failed job (including assessor rounds) counts; for
// Claude, only escalated jobs count so ordinary Sonnet/Haiku failures do not
// suppress an escalation target.
const sqlEscalationRefusedQuery = `SELECT finished_at, error, coalesce(input, '') FROM runner_jobs
	WHERE ` + sqlGuardFinishedRunnerJob + ` AND finished_at >= ?
	AND +owner_id = ? AND cli = ? AND +state = 'failed'
	AND (cli != '` + claudeCLI + `' OR (json_valid(input) AND coalesce(json_extract(input, '$.escalated_from'), '') != ''))`

func escalationJobMatchesTarget(cli, jobModel, targetModel string) bool {
	if jobModel == "" || targetModel == "" {
		return true
	}
	if strings.EqualFold(jobModel, targetModel) {
		return true
	}
	if cli == claudeCLI {
		return modelFamily(jobModel) == modelFamily(targetModel)
	}
	if opencode.IsOpenLLMsVirtualRoute(jobModel) || opencode.IsOpenLLMsVirtualRoute(targetModel) {
		return false
	}
	jf, tf := modelFamilyOf(jobModel), modelFamilyOf(targetModel)
	if jf != "" && tf != "" {
		return jf == tf
	}
	return true
}

func (s *Service) escalationRefusedUntil(ctx context.Context, q queryer, owner int64, cli, model string) (time.Time, error) {
	const longest = 8 * 24 * time.Hour
	now := s.now()
	rows, err := q.QueryContext(ctx, sqlEscalationRefusedQuery,
		now.Add(-longest).UnixMilli(), owner, cli)
	if err != nil {
		return time.Time{}, err
	}
	type refusedCand struct {
		at          int64
		lifts       time.Time
		isLimitOnly bool
	}
	var cands []refusedCand
	for rows.Next() {
		var at int64
		var msg, rawInput string
		if err := rows.Scan(&at, &msg, &rawInput); err != nil {
			_ = rows.Close()
			return time.Time{}, err
		}
		var in jobEscalation
		_ = json.Unmarshal([]byte(rawInput), &in)
		if !escalationJobMatchesTarget(cli, in.Model, model) {
			continue
		}
		if !escalationRefused(msg, cli, model) {
			continue
		}
		ended := msTime(at)
		lifts := ended.Add(limitRetry)
		if t, ok := limitResetIn(msg, ended); ok && t.After(lifts) && t.Sub(ended) <= longest {
			lifts = t
		}
		said, isAgentErr := agentSaid(msg)
		cands = append(cands, refusedCand{
			at:          at,
			lifts:       lifts,
			isLimitOnly: isAgentErr && limitText(said) && !modelUnavailable(said, model),
		})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return time.Time{}, err
	}
	pool := quotaPoolForCLI(cli, model)
	var until time.Time
	for _, c := range cands {
		if c.isLimitOnly && c.lifts.After(now) && pool != "" &&
			s.limitWasResetForPool(ctx, q, owner, pool, cliLimit{At: c.at, Until: c.lifts.UnixMilli()}, now) {
			continue
		}
		if c.lifts.After(until) {
			until = c.lifts
		}
	}
	return until, nil
}
