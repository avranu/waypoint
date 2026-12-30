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

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/quota"
	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

const (
	// EvReviewQuotaSkipped is emitted when a review round skips its Claude
	// fallback review due to low Claude quota and queues a retrospective review
	// task for after quota resets (WP-1081).
	EvReviewQuotaSkipped = "review.quota_skipped"
	// EvQuotaExhaustedMidTurn is emitted when Claude quota is exhausted mid-turn
	// where the low-quota skip strategy was not employed (WP-1081).
	EvQuotaExhaustedMidTurn = "review.quota_exhausted_mid_turn"

	// quotaSkippedNote marks work_log.audit_note for rounds skipped/deferred
	// under WP-1081/WP-2393 so decideRound, roundBehind, shipRound, and
	// review_stakes recognize them without spending tokens.
	quotaSkippedNote = "skipped for low Claude quota"

	// QuotaTriggerSessionHeld marks review_quota_events when a held pre-PR
	// round could not reach its session due to a long quota pause and was
	// deferred to a follow-up task instead of opening an unarmed PR (WP-2393).
	QuotaTriggerSessionHeld = "session_quota_held"

	// review_quota_events.strategy values.
	QuotaStrategySkipped          = "skipped_low_quota"
	quotaFollowupTitlePrefix      = "Resume review and ship:"
	QuotaStrategyNotEmployed      = "not_employed_repo_off"
	QuotaStrategyMidTurnExhausted = "mid_turn_exhausted"

	// review_quota_events.trigger_source values.
	QuotaTriggerOpenLLMsFailed  = "openllms_failed"
	QuotaTriggerOpenLLMsRefused = "openllms_refused"
	QuotaTriggerOpenLLMsTimeout = "openllms_timeout"
	QuotaTriggerOpenLLMsEmpty   = "openllms_empty"
	QuotaTriggerReviewAudit     = "review_audit"
	QuotaTriggerBabysitRound    = "babysit_round"
	QuotaTriggerSessionTurn     = "session_turn"
)

// SetRepoLowQuotaReviewSkip turns skipping Claude fallback adversarial reviews
// when Claude quota is nearing exhaustion on or off for an attached repository
// (WP-1081).
func (s *Service) SetRepoLowQuotaReviewSkip(ctx context.Context, actor *Actor, projectRef string, id int64, on bool) error {
	p, err := s.projectByRef(ctx, s.db.R, projectRef)
	if err != nil {
		return err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleOwner); err != nil {
		return err
	}
	if err := actor.RequireHuman("changing low-quota review skip settings"); err != nil {
		return err
	}
	if err := actor.CanWrite(); err != nil {
		return err
	}
	return s.write(ctx, actor, func(t *tx) error {
		var repo string
		if err := t.QueryRowContext(ctx, `SELECT repo FROM project_repos WHERE id = ? AND project_id = ?`, id, p.ID).Scan(&repo); err != nil {
			return notFound("project repo")
		}
		if _, err := t.ExecContext(ctx, `UPDATE project_repos SET skip_review_on_low_quota = ? WHERE id = ?`, boolInt(on), id); err != nil {
			return err
		}
		t.audit(AuditEntry{
			Action:     "repo.low_quota_review_skip",
			Category:   AuditSettings,
			ProjectID:  p.ID,
			TargetType: "repo",
			TargetID:   id,
			Target:     repo,
			Detail:     map[bool]string{true: "turned on", false: "turned off"}[on] + " skipping Claude fallback reviews on low quota for " + repo,
		})
		return nil
	})
}

// repoAllowsLowQuotaReviewSkip reports whether the repo allows skipping a
// Claude fallback review when Claude quota is nearing exhaustion. Defaults to
// true when no repo row exists; if any matching attachment toggled it off,
// returns false. Fails closed (false) on database errors.
func (s *Service) repoAllowsLowQuotaReviewSkip(ctx context.Context, projectID int64, repo string) (bool, error) {
	var minVal int
	var err error
	switch {
	case repo != "" && projectID != 0:
		err = s.db.R.QueryRowContext(ctx, `SELECT coalesce(min(skip_review_on_low_quota), 1) FROM project_repos WHERE project_id = ? AND repo = ? COLLATE NOCASE`, projectID, repo).Scan(&minVal)
	case repo != "":
		err = s.db.R.QueryRowContext(ctx, `SELECT coalesce(min(skip_review_on_low_quota), 1) FROM project_repos WHERE repo = ? COLLATE NOCASE`, repo).Scan(&minVal)
	case projectID != 0:
		err = s.db.R.QueryRowContext(ctx, `SELECT coalesce(min(skip_review_on_low_quota), 1) FROM project_repos WHERE project_id = ?`, projectID).Scan(&minVal)
	default:
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return minVal != 0, nil
}

// roundQuotaDecision evaluates (with zero tokens) whether the user's Claude
// quota is nearing exhaustion for a review round.
func (s *Service) roundQuotaDecision(ctx context.Context, uid, projectID int64) (quota.ExhaustionDecision, *AutopilotMeter, error) {
	_, lim, err := s.autopilotFor(ctx, s.db.R, uid, projectID)
	if err != nil {
		return quota.ExhaustionDecision{}, nil, err
	}
	m, err := s.autopilotMeter(ctx, uid)
	if err != nil {
		return quota.ExhaustionDecision{}, nil, err
	}
	return lowQuotaDecision(m, lim, s.now()), m, nil
}

// lowQuotaDecision is quota.NearExhaustion for the meter, except that it is
// never low while the person has turned the quota limits off: they asked
// that quota not hold work back, as autopilotPaused does.
func lowQuotaDecision(m *AutopilotMeter, lim AutopilotLimits, now time.Time) quota.ExhaustionDecision {
	if m.QuotaOffUntil != nil && m.QuotaOffUntil.After(now) {
		return quota.ExhaustionDecision{}
	}
	return quota.NearExhaustion(quota.ExhaustionInput{
		Now:          now,
		FiveHourPct:  m.FiveHour,
		FiveResetsAt: m.FiveResetsAt,
		WeekPct:      m.WeekPercent,
		WeekResetsAt: m.WeekResetsAt,
		FiveHourMax:  valueOf(lim.FiveHourMax),
		WeekMax:      valueOf(lim.WeekMax),
		WeekEndHours: valueOf(lim.WeekEndHours),
	})
}

// roundRepoContext resolves the repository, branch, head SHA, and open PR (if
// any) associated with a review round without making external calls.
func (s *Service) roundRepoContext(ctx context.Context, review *roundRow, first *beforePR) (repo, branch, headSHA string, pr *PullRequest, err error) {
	if first != nil {
		return first.Repo, first.Branch, first.HeadSHA, nil, nil
	}
	if review.issueID != 0 {
		pr, err = s.roundOpenPR(ctx, review.issueID)
		if err != nil {
			return "", "", "", nil, err
		}
		if pr != nil {
			return pr.Repo, pr.HeadRef, pr.HeadSHA, pr, nil
		}
	}
	return "", review.branch, "", nil, nil
}

// quotaSkipOnlyKey marks a planReview run that may only skip for low quota
// under a five-hour or week-max pause: it must not start an audit, a council sibling or a Claude reviewer (WP-1363).
type quotaSkipOnlyKey struct{}

// quotaSkipOnlyWait is the plan of a quota-skip-only run that did not skip;
// reviewWorkFirst drops it and the step stays paused.
const quotaSkipOnlyWait = "paused for quota; the round waits for it to come back"

func withQuotaSkipOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, quotaSkipOnlyKey{}, true)
}

func quotaSkipOnly(ctx context.Context) bool {
	on, _ := ctx.Value(quotaSkipOnlyKey{}).(bool)
	return on
}

// lowQuotaSkipOn reports whether a low-quota skip is on for the round now:
// Claude quota is low, and the round's repo, in a project Waypoint can file
// the retrospective task in, allows it. It records nothing (the skip itself,
// maybeQuotaSkipReviewAfter, records a repo's turning it down).
func (s *Service) lowQuotaSkipOn(ctx context.Context, st *stepRow, review *roundRow, first *beforePR) (bool, error) {
	dec, _, err := s.roundQuotaDecision(ctx, st.userID, st.projectID)
	if err != nil || !dec.Low {
		return false, err
	}
	repo, _, _, _, err := s.roundRepoContext(ctx, review, first)
	if err != nil {
		return false, err
	}
	projectID := s.resolveQuotaProjectID(ctx, st.projectID, review.issueID, repo)
	if projectID == 0 {
		return false, nil
	}
	return s.repoAllowsLowQuotaReviewSkip(ctx, projectID, repo)
}

// sessionReviewsOnClaude reports whether the session's own review of a
// change spends Claude quota: a Claude Code session, or a harness running a
// Claude model on the Claude pool (sessionQuotaPool). A session not found
// counts as Claude's, as the skip assumed before (audit 4123.5).
func (s *Service) sessionReviewsOnClaude(ctx context.Context, sessionID int64) (bool, error) {
	var x AgentSession
	err := s.db.R.QueryRowContext(ctx, `SELECT cli, model FROM agent_sessions WHERE id = ?`, sessionID).Scan(&x.CLI, &x.Model)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return sessionQuotaPool(&x) == QuotaPoolClaude, nil
}

func (s *Service) resolveQuotaProjectID(ctx context.Context, projectID, issueID int64, repo string) int64 {
	if projectID != 0 {
		return projectID
	}
	if issueID != 0 {
		if err := s.db.R.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE id = ?`, issueID).Scan(&projectID); err == nil && projectID != 0 {
			return projectID
		}
	}
	if repo != "" {
		if err := s.db.R.QueryRowContext(ctx, `SELECT project_id FROM project_repos WHERE repo = ? COLLATE NOCASE ORDER BY id LIMIT 1`, repo).Scan(&projectID); err == nil && projectID != 0 {
			return projectID
		}
	}
	return 0
}

// preferOffClaudeFor computes the shared Claude quota gate and off-Claude
// routing decision for a review round (WP-2393), so planReview, auditForRound,
// and council sibling checks never drift apart. A failed read of the low-quota
// decision is logged and counts as not low: the gate alone decides, as before
// WP-2393, rather than abort the round's planning (audit 4638.3).
func (s *Service) preferOffClaudeFor(ctx context.Context, st *stepRow, review *roundRow, b *beforePR) (gate claudeGate, lowQuota, preferOffClaude bool) {
	gate = s.claudeGateFor(ctx, st)
	lowQuota, err := s.lowQuotaSkipOn(ctx, st, review, b)
	if err != nil {
		s.log.WarnContext(ctx, "review round: check low Claude quota; the quota gate alone decides", "round", review.id, "err", err)
		lowQuota = false
	}
	return gate, lowQuota, gate.paused() || lowQuota
}

// roundOtherBar is the bar a round's :other audit is held to (stakes.barFor),
// lowered to the floor under a Claude quota pause only for a round after its
// pull request, as before WP-2393 (the pull request is open; an off-Claude
// floor audit stands in for a Claude reviewer the pause refuses). A pre-PR
// round keeps its bar, a high-stakes one trustedAuditBar, and defers when
// nothing meets it (WP-2393, audit 4629.1). planReview and auditForRound both
// read it here so what tried compares with is what the audit asks.
func roundOtherBar(bar string, gate claudeGate, first *beforePR) string {
	if bar != "" && gate.paused() && first == nil {
		return reviewFloorBar
	}
	return bar
}

// trustedCursorAuditModels are direct Cursor models recognized as meeting
// trustedAuditBar for high-stakes reviews (WP-2393, WP-2570, WP-ADR178): both
// grok-4.7-high and grok-4.7-medium qualify even though cursorAuditChain no
// longer cascades high -> medium.
var trustedCursorAuditModels = []AgentModel{
	{CLI: "cursor", Model: "grok-4.7-high"},
	{CLI: "cursor", Model: "grok-4.7-medium"},
}

// auditAskedModel reports whether an audit whose chain named the models in ran
// has asked m already: it named m, or m is a trusted direct-Cursor effort
// variant and it named another. Those variants are the same reviewer on the
// same pool at another effort, of which a chain only ever runs the one the
// router chose (selectAdaptiveCursorModel; never high -> medium), so a second
// audit that differs only in the variant would ask nothing new (Audit
// #5381.1).
func auditAskedModel(ran []string, m AgentModel) bool {
	names := []string{auditModelName(m)}
	if isTrustedCursorModel(m) {
		names = auditModelNames(trustedCursorAuditModels)
	}
	return slices.ContainsFunc(ran, func(r string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(r, n) })
	})
}

// nonGatewayModelMeetsBar reports whether a non-gateway CLI audit model meets
// the round's quality bar (WP-2393, WP-3004). Gateway models enforce bar via
// GatewayWeakest (gatewayMeetsBar says whether one is there to meet it); for
// non-gateway CLIs at trustedAuditBar (high-stakes), trusted Cursor models
// (Grok 4.7 high/medium) and ranked non-free mid/flagship models (e.g.
// Antigravity Gemini Neon/Helium at medium+ effort, Opus, Sonnet, GPT-5+) are
// accepted, while Tier 1 (Haiku, Gemini Flash, mini/oss) and unranked/free CLI
// models are rejected so a high-stakes change is never audited below its bar.
func nonGatewayModelMeetsBar(m AgentModel, bar string) bool {
	if m.CLI == GatewayCLI || bar == "" || bar != trustedAuditBar {
		return true
	}
	if slices.ContainsFunc(trustedCursorAuditModels, func(c AgentModel) bool {
		return strings.EqualFold(c.CLI, m.CLI) && strings.EqualFold(c.Model, m.Model)
	}) {
		return true
	}
	if strength.IsFreeModel(m.Model) {
		return false
	}
	p := strength.Parse(m.Model, "")
	if !p.Known() || p.Effort == "minimal" || p.Effort == "low" {
		return false
	}
	v, _ := strength.Compare(p, strength.Parse(bar, ""))
	return v == strength.AtLeast
}

// gatewayBarKey is the gatewayRefused key under which a gateway audit's
// no_model_at_bar answer parks its bar, for the one family it was aimed at or,
// with family "", for any (parkGatewayBar).
func gatewayBarKey(bar, family string) string {
	return gatewayRefusalKey("bar:"+canonicalWeakestKey(bar), family)
}

// parkGatewayBar keeps low-quota routing from counting the gateway as
// competent at a's bar (gatewayMeetsBar) after it answered a's job jobID
// no_model_at_bar. The answer speaks only for the models the job let it choose
// from: an audit aimed at a family parks that family, and a job kept off
// families beyond the author's (council siblings, a pull request audit's pair)
// parks nothing, since the next round may be answered by one of those (review
// c10464).
func (s *Service) parkGatewayBar(ctx context.Context, a *CodeAudit, jobID int64) {
	if a.Weakest == "" {
		return
	}
	if a.targetFamily == "" {
		var input []byte
		var job AgentJob
		err := s.db.R.QueryRowContext(ctx, `SELECT input FROM runner_jobs WHERE id = ?`, jobID).Scan(&input)
		if err == nil {
			err = json.Unmarshal(input, &job)
		}
		if err != nil {
			s.log.WarnContext(ctx, "gateway has no model at the bar: read what its job excluded", "audit", a.ID, "job", jobID, "err", err)
			return
		}
		own := authorFamilyExclude(a)
		if len(job.GatewayFamilies) > 0 || slices.ContainsFunc(job.GatewayExclude, func(g string) bool { return !slices.Contains(own, g) }) {
			return
		}
		var ownFams []string
		if len(own) > 0 {
			if f := modelFamilyOf(a.authorModel); f != "" {
				ownFams = []string{f}
			}
		}
		if slices.ContainsFunc(job.GatewayExcludeFamilies, func(f string) bool { return !slices.Contains(ownFams, f) }) {
			return
		}
	}
	ttl := gatewayRefusedFor
	if isReviewFloorBar(a.Weakest) {
		ttl = floorBarParkDuration
	}
	s.gatewayRefused.Store(gatewayBarKey(a.Weakest, a.targetFamily), gatewayRefusedModel{until: s.now().Add(ttl), why: gatewayNoModelAtBar})
}

// gatewayMeetsBar says whether the gateway may have a model at bar, of family
// when the audit is aimed at one: false for gatewayRefusedFor (or
// floorBarParkDuration for reviewFloorBar) after it answered no_model_at_bar
// for any model at bar, or for family's (parkGatewayBar).
func (s *Service) gatewayMeetsBar(bar, family string) bool {
	if bar == "" {
		return true
	}
	for _, key := range []string{gatewayBarKey(bar, ""), gatewayBarKey(bar, family)} {
		v, ok := s.gatewayRefused.Load(key)
		if !ok {
			continue
		}
		if r, _ := v.(gatewayRefusedModel); s.now().Before(r.until) {
			return false
		}
		s.gatewayRefused.Delete(key)
	}
	return true
}

// offClaudeRunnable is the test every off-Claude audit model is held to
// under low or paused Claude quota (WP-2393): not Claude, meets bar
// (nonGatewayModelMeetsBar, gatewayMeetsBar), and can run right now — a
// gateway entry with the gateway taking tasks, the model not refused and a
// gateway-capable runner online; any other CLI with an online runner that
// takes its audit jobs. family is the one the audit is aimed at ("" for any):
// the gateway must be able to run that family.
func (s *Service) offClaudeRunnable(ctx context.Context, userID int64, bar, family string) func(AgentModel) bool {
	return s.offClaudeRunnableFor(ctx, userID, 0, bar, family)
}

func (s *Service) offClaudeRunnableFor(ctx context.Context, userID, projectID int64, bar, family string) func(AgentModel) bool {
	if userID == 0 {
		return func(AgentModel) bool { return false }
	}
	runners, err := s.ownerRunners(ctx, userID)
	if err != nil {
		s.log.WarnContext(ctx, "review round: read runners for off-Claude models", "user", userID, "err", err)
		return func(AgentModel) bool { return false }
	}
	hasOnlineFor := func(cli, model string) bool {
		n := jobNeeds{kind: JobAudit, cli: cli}
		if cli == "opencode" && opencode.IsOpenLLMs(model) {
			n.feature = FeatureOpenLLMs
		}
		return slices.ContainsFunc(runners, func(r *Runner) bool {
			return r.Online && runnerCanTake(r, n)
		})
	}
	_, _, gwWhy := s.gatewayTasksLLM(ctx)
	hasGW := gwWhy == "" && hasOnlineFor(GatewayCLI, "") && s.gatewayMeetsBar(bar, family)
	now := s.now()
	return func(m AgentModel) bool {
		if m.CLI == "" || strings.EqualFold(m.CLI, "claude") || modelFamilyOf(m.Model) == "claude" || !nonGatewayModelMeetsBar(m, bar) {
			return false
		}
		if m.CLI == GatewayCLI {
			return hasGW && s.gatewayAuditWhyFor(ctx, m.Model, family) == ""
		}
		if !hasOnlineFor(m.CLI, m.Model) {
			return false
		}
		if s.auditModelSpent(ctx, userID, m, now) {
			return false
		}
		if pool := auditQuotaPool(m); pool != "" {
			if hold, qerr := s.poolQuotaHoldFor(ctx, s.db.R, userID, projectID, pool); qerr != nil {
				if readFault(qerr) {
					s.log.WarnContext(ctx, "review round: read quota pool for off-Claude model", "user", userID, "pool", pool, "err", qerr)
				}
			} else if hold != nil {
				return false
			}
		}
		return true
	}
}

// offClaudeAntigravityGeminiModels returns the healthy non-Claude Antigravity
// Gemini frontier models available for fallback when Claude quota is low or
// paused and OpenLLMs/Cursor cannot serve the review (WP-3004): latest
// discovered Neon (flagship) first, then latest discovered Helium (frontier
// worker, paired with an OpenLLMs cross-family companion in review_council.go).
func (s *Service) offClaudeAntigravityGeminiModels(ctx context.Context, userID int64) []AgentModel {
	neonDisc := s.latestDiscoveredModelForProvider(ctx, userID, "cli", assessorCLI, "gemini-neon")
	if neonDisc == "" {
		neonDisc = s.latestDiscoveredModelForProvider(ctx, userID, "t3", assessorCLI, "gemini-neon")
	}
	heliumDisc := s.latestDiscoveredModelForProvider(ctx, userID, "cli", assessorCLI, "gemini-helium")
	if heliumDisc == "" {
		heliumDisc = s.latestDiscoveredModelForProvider(ctx, userID, "t3", assessorCLI, "gemini-helium")
	}
	neon := antigravityAuditModel
	if neonDisc != "" {
		neon = AgentModel{CLI: assessorCLI, Model: neonDisc + "-high"}
	}
	helium := AgentModel{CLI: assessorCLI, Model: "gemini-helium-high"}
	if heliumDisc != "" {
		helium = AgentModel{CLI: assessorCLI, Model: heliumDisc + "-high"}
	}
	// Prefer actually-discovered models first: Neon (Tier 3 flagship) ahead of
	// Helium (Tier 2 frontier) when both or neither are discovered, and Helium
	// first when only Helium is discovered on online runners.
	if neonDisc == "" && heliumDisc != "" {
		return []AgentModel{helium, neon}
	}
	if strings.EqualFold(helium.Model, neon.Model) {
		return []AgentModel{neon}
	}
	return []AgentModel{neon, helium}
}

// offClaudeOfFor is chain's models that pass offClaudeRunnableFor at bar for
// an audit aimed at family ("" for any), in its order and each once. It only
// narrows: with none it is empty, and what stands in for them is the caller's
// choice (offClaudeChainFrom's, for an audit aimed at no family).
func (s *Service) offClaudeOfFor(ctx context.Context, userID, projectID int64, bar, family string, chain []AgentModel) []AgentModel {
	if len(chain) == 0 {
		return nil
	}
	ok := s.offClaudeRunnableFor(ctx, userID, projectID, bar, family)
	var out []AgentModel
	seen := map[string]bool{}
	for _, m := range chain {
		if name := strings.ToLower(auditModelName(m)); !seen[name] && ok(m) {
			seen[name] = true
			out = append(out, m)
		}
	}
	return out
}

// offClaudeChainFrom is what an audit asked with chain, aimed at no family,
// may run under low or paused Claude quota (WP-2393, WP-3004): chain's models
// that pass offClaudeRunnable, in its order; with none, competentOffClaudeChain.
// auditForRound asks it for the round's own audits and planReview reads it for
// what a :other audit would ask, so the two never disagree on what was tried
// (reviews c10338, c10340).
func (s *Service) offClaudeChainFrom(ctx context.Context, userID, projectID int64, repo, bar string, chain []AgentModel) []AgentModel {
	if out := s.offClaudeOfFor(ctx, userID, projectID, bar, "", chain); len(out) > 0 {
		return out
	}
	all := slices.Concat(s.defaultAuditChain(ctx), s.builtInAuditChain(ctx))
	if projectID != 0 && userID != 0 {
		if mm, _, found := s.councilConfigFor(ctx, userID, projectID, repo); found {
			for _, rawFam := range mm.Families {
				fam := strings.ToLower(strings.TrimSpace(rawFam))
				if fam == "" || fam == "claude" {
					continue
				}
				if target := strings.TrimSpace(mm.FamilyTargets[fam]); target != "" {
					if m, err := parseAuditModel(target); err == nil {
						all = append(all, m)
					}
				}
			}
		}
	}
	all = append(all, s.offClaudeAntigravityGeminiModels(ctx, userID)...)
	return s.offClaudeOfFor(ctx, userID, projectID, bar, "", all)
}

// offClaudeOtherChain is what a round's :other audit asks under low or paused
// Claude quota (WP-2393): chain's models that pass offClaudeRunnable, then
// the other competent ones (competentOffClaudeChain), those the round's
// audit hasn't run (ran) first. planReview's tried is whether it holds
// anything ran doesn't, and auditForRound asks it for the :other audit, so
// "tried" means exactly that every competent model was asked (review c10340).
// Both read ran through auditAskedModel: a Cursor effort variant other than
// the one the round's audit ran is not a model it hasn't run.
func (s *Service) offClaudeOtherChain(ctx context.Context, userID, projectID int64, repo, bar string, chain []AgentModel, ran []string) []AgentModel {
	all := s.offClaudeChainFrom(ctx, userID, projectID, repo, bar, chain)
	seen := map[string]bool{}
	for _, m := range all {
		seen[strings.ToLower(auditModelName(m))] = true
	}
	for _, m := range s.competentOffClaudeChain(ctx, userID, projectID, repo, bar) {
		if name := strings.ToLower(auditModelName(m)); !seen[name] {
			seen[name] = true
			all = append(all, m)
		}
	}
	isRan := func(m AgentModel) bool { return auditAskedModel(ran, m) }
	out := make([]AgentModel, 0, len(all))
	for _, m := range all {
		if !isRan(m) {
			out = append(out, m)
		}
	}
	for _, m := range all {
		if isRan(m) {
			out = append(out, m)
		}
	}
	return out
}

// competentOffClaudeChain returns the ordered, deduplicated list of configured
// competent non-Claude audit models meeting bar that can currently run for
// (userID, projectID, repo) when Claude quota is nearing exhaustion or paused
// (WP-2393):
//  1. Non-Claude models from the configured defaultAuditChain (admin overrides).
//  2. Non-Claude models from builtInAuditChain (Cursor/Grok + OpenLLMs gateway)
//     in case a custom chain only named Claude models.
//  3. Non-Claude explicit family_targets from the multi-model council pipeline
//     (e.g. gateway/gemini-..., cursor/grok-..., opencode/...).
//
// Only models that pass offClaudeRunnable are returned.
func (s *Service) competentOffClaudeChain(ctx context.Context, userID, projectID int64, repo, bar string) []AgentModel {
	return s.offClaudeChainFrom(ctx, userID, projectID, repo, bar, nil)
}

// maybeQuotaSkipReview checks (with zero tokens) whether a review round that
// would otherwise fall back to Claude Code quota should defer pre-PR shipping
// with a follow-up task (never opening an unreviewed unarmed PR, WP-2393) or,
// for a post-PR round, queue a retrospective adversarial review task held until
// Claude quota resets (WP-1081).
//
// If Claude quota is nearing exhaustion and the repo has disabled this setting,
// it records a not_employed_repo_off telemetry row and returns handled=false so
// the normal Claude fallback proceeds and its exhaustion impact can be tracked.
func (s *Service) maybeQuotaSkipReview(ctx context.Context, st *stepRow, review *roundRow, first *beforePR, trigger, openllmsErr string, now int64) (reviewPlan, bool, error) {
	return s.maybeQuotaSkipReviewAfter(ctx, st, review, first, trigger, openllmsErr, now, nil)
}

// maybeQuotaSkipReviewAfter is maybeQuotaSkipReview with beforeSkip, which runs
// only once the round is certain to be deferred/skipped and can hand back
// another plan (handled=true) in its place, so a caller's non-Claude
// alternative is always tried before giving up on the review.
func (s *Service) maybeQuotaSkipReviewAfter(ctx context.Context, st *stepRow, review *roundRow, first *beforePR, trigger, openllmsErr string, now int64, beforeSkip func() (reviewPlan, bool, error)) (reviewPlan, bool, error) {
	dec, meter, err := s.roundQuotaDecision(ctx, st.userID, st.projectID)
	if err != nil || !dec.Low {
		return reviewPlan{}, false, err
	}
	if meter == nil {
		meter = &AutopilotMeter{}
	}
	// The skip stands in for the Claude review a round turns to when no other
	// competent model can do it. A round the person set to review itself never
	// asked an audit (reviewBySession) unless quota blocked the session (handled
	// by planReview / deferQuotaHeldRound, audit 4029.1).
	var auditNote string
	if err := s.db.R.QueryRowContext(ctx, `SELECT audit_note FROM work_log WHERE id = ?`, review.id).Scan(&auditNote); err != nil {
		return reviewPlan{}, false, err
	}
	if auditNote == reviewBySession {
		return reviewPlan{}, false, nil
	}
	// The skip stands in for a Claude review that would have to start or go
	// on. One a runner is running, or done with something read, is the
	// round's review: its quota is spent and the caller goes on to it
	// (audit 3960.1). One no runner has taken yet has spent nothing: the
	// skip takes its place and cancels it (audit 3976.1). Every caller
	// reaches this check here, so none can skip past a standing reviewer.
	rv, err := s.roundReviewer(ctx, review.id)
	if err != nil {
		return reviewPlan{}, false, err
	}
	if stands, err := s.reviewerStands(ctx, rv); err != nil || stands {
		return reviewPlan{}, false, err
	}
	repo, branch, headSHA, pr, err := s.roundRepoContext(ctx, review, first)
	if err != nil {
		return reviewPlan{}, false, err
	}
	projectID := s.resolveQuotaProjectID(ctx, st.projectID, review.issueID, repo)
	stakesTier := s.storedRoundTier(ctx, review.id)
	allowed, err := s.repoAllowsLowQuotaReviewSkip(ctx, projectID, repo)
	if err != nil {
		return reviewPlan{}, false, err
	}
	if !allowed {
		reason := dec.Reason + " (per-repo low-quota skip disabled; continuing with Claude fallback)"
		if rerr := s.recordQuotaReviewEvent(ctx, quotaReviewEventIn{
			projectID:     projectID,
			issueID:       review.issueID,
			roundID:       review.id,
			prID:          prIDOf(pr),
			sessionID:     review.sessionID.Int64,
			userID:        st.userID,
			repo:          repo,
			branch:        branch,
			headSHA:       headSHA,
			stakesTier:    stakesTier,
			strategy:      QuotaStrategyNotEmployed,
			triggerSource: trigger,
			reason:        reason,
			openllmsErr:   openllmsErr,
			dec:           dec,
			meter:         meter,
			createdAt:     now,
		}); rerr != nil {
			s.log.WarnContext(ctx, "review quota skip: record disabled-repo event", "round", review.id, "err", rerr)
		}
		return reviewPlan{}, false, nil
	}
	if beforeSkip != nil {
		if plan, handled, err := beforeSkip(); err != nil || handled {
			return plan, handled, err
		}
	}

	// Short reset window (<= maxReviewQuotaWait, e.g. 8 minutes before a 5h
	// reset): wait in-place instead of tearing down active sessions and filing
	// deferred "Resume review and ship" tasks (WP-2999).
	if first != nil && !dec.ResetAt.IsZero() && dec.ResetAt.After(msTime(now)) && dec.ResetAt.Sub(msTime(now)) <= maxReviewQuotaWait {
		return reviewPlan{
			wait: fmt.Sprintf("waiting for Claude quota reset at %s before continuing pre-PR review", formatQuotaWait(dec.ResetAt, msTime(now))),
		}, true, nil
	}

	// Pre-PR round (WP-2393): never open an unreviewed unarmed PR. Keep the
	// branch pushed, file (or reuse) an idempotent follow-up task held until
	// quota resets, stop the ship, and notify the session and user clearly.
	if first != nil {
		return s.deferPrePRRoundForQuota(ctx, st, review, rv, first, projectID, repo, branch, headSHA, stakesTier, trigger, openllmsErr, QuotaPoolClaude, dec, meter, 0, 0, now)
	}

	if projectID == 0 {
		s.log.WarnContext(ctx, "review quota skip: cannot queue retrospective task without project", "round", review.id, "repo", repo)
		return reviewPlan{}, false, nil
	}

	// Post-PR round (PR already open on forge): queue/reuse an idempotent
	// retrospective adversarial review task held until quota resets and close
	// the round without spending Claude quota (WP-1081).
	dedupeKey := quota.FollowupDedupeKey(review.key, repo, branch, headSHA)
	writer, in, err := s.retroReviewTaskInput(ctx, projectID, st.userID, review, repo, branch, headSHA, pr, stakesTier, trigger, dec, meter, dedupeKey)
	if err != nil {
		s.log.WarnContext(ctx, "review quota skip: cannot queue retrospective review task; using Claude fallback", "round", review.id, "err", err)
		return reviewPlan{}, false, nil
	}
	var resetMS *int64
	if !dec.ResetAt.IsZero() {
		ms := dec.ResetAt.UnixMilli()
		resetMS = &ms
	}
	noteText := clipText(fmt.Sprintf("%s: %s; %s", quotaSkippedNote, dec.Reason, openllmsErr), 300)

	var retroID int64
	var retroKey string
	// The write's actor is the retro task's writer, so EvIssueCreated carries
	// an actor without PermAIUse and spends no tokens.
	err = s.write(ctx, writer, func(t *tx) error {
		var pending bool
		if err := t.QueryRowContext(ctx, `SELECT state = 'pending' FROM work_log WHERE id = ?`, review.id).Scan(&pending); err != nil {
			return err
		}
		if !pending {
			return errRoundSettled
		}
		var err error
		if retroID, retroKey, err = s.findOpenQuotaFollowup(ctx, t, projectID, review.id, review.issueID, repo, branch, headSHA, dedupeKey); err != nil {
			return fmt.Errorf("check existing follow-up task: %w", err)
		}
		if retroID == 0 {
			if retroID, retroKey, err = s.createIssueIn(ctx, t, writer, in); err != nil {
				return fmt.Errorf("file retrospective review task: %w", err)
			}
		} else if err := s.refreshQuotaFollowupHold(ctx, t, writer, retroKey, in.Hold, false); err != nil {
			// A reused retro task is held until this quota resets too, or
			// it could be taken while quota is still low (review c10295).
			return fmt.Errorf("refresh retrospective task hold: %w", err)
		}
		if review.key != "" {
			if err := s.relateRetroTask(ctx, t, writer, retroKey, review.key); err != nil {
				return err
			}
		}
		res, err := t.ExecContext(ctx, `UPDATE work_log SET audit_note = ?, state = 'done', body = ?, started_at = ?, ended_at = ?,
				found = 0, fixed = 0, rejected = 0, items = '[]', read_state = ?, read_by = ?, read_at = ?, updated_at = ?
			WHERE id = ? AND state = 'pending'`,
			noteText, quotaSkipRoundBody(trigger, openllmsErr, dec, retroKey), now, now, readDone, readByRules, now, now, review.id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return errRoundSettled
		}
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO review_quota_events(
				project_id, issue_id, round_id, pr_id, retro_issue_id, session_id, user_id,
				repo, branch, head_sha, stakes_tier, strategy, trigger_source, reason, openllms_error,
				quota_window, five_hour_pct, five_hour_resets, week_pct, week_even_pct, week_resets,
				reset_at, created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			nullZero(projectID), nullZero(review.issueID), review.id, nullZero(prIDOf(pr)), retroID,
			nullZero(review.sessionID.Int64), st.userID,
			repo, branch, headSHA, stakesTier, QuotaStrategySkipped, trigger, dec.Reason, clipText(openllmsErr, 500),
			dec.Window, nullFloatPtr(meter.FiveHour), nullTimePtrMS(meter.FiveResetsAt),
			nullFloatPtr(meter.WeekPercent), nullFloatPtr(meter.WeekEven), nullTimePtrMS(meter.WeekResetsAt),
			nullInt(resetMS), now); err != nil {
			return err
		}
		s.emitWorkLog(ctx, t, review.issueID, review.id, RoundDone)
		t.emit(&Event{
			Kind:      EvReviewQuotaSkipped,
			ProjectID: projectID,
			IssueID:   review.issueID,
			IssueKey:  review.key,
			New:       retroKey,
			Data: map[string]any{
				"round_id":        review.id,
				"retro_issue_id":  retroID,
				"retro_issue_key": retroKey,
				"window":          dec.Window,
				"reason":          dec.Reason,
				"trigger":         trigger,
			},
		})
		return nil
	})
	switch {
	case errors.Is(err, errRoundSettled):
		// Another path settled the round after planReview read it as pending.
		// Nothing was written; what the round is now is for the step to read.
		return reviewPlan{settled: true}, true, nil
	case err != nil:
		s.log.WarnContext(ctx, "review quota skip: cannot record the skip with its retrospective task; using Claude fallback", "round", review.id, "err", err)
		return reviewPlan{}, false, nil
	}
	// The round is done: a reviewer still waiting for a runner would only
	// spend the quota the skip saves (the orphan sweep would cancel it later).
	s.dropReviewer(ctx, rv)
	s.log.Info("review round: skipped Claude fallback for low quota and queued retro review",
		"round", review.id, "task", review.label(), "retro", retroKey, "window", dec.Window, "reset_at", dec.ResetAt)
	return reviewPlan{done: true}, true, nil
}

// errRoundSettled rolls back a low-quota skip/deferral whose round is no longer
// pending.
var errRoundSettled = errors.New("review round is no longer pending")

// deferredHeadPR is the pull request open from bp's branch (nil: none). A
// failed read is an error, not "none": the deferral couldn't tell whether an
// armed pull request on the deferred head must be disarmed, so the round stays
// pending for the next look (review c10296).
func (s *Service) deferredHeadPR(ctx context.Context, bp *beforePR) (*PullRequest, error) {
	id, err := s.openPROfBranchErr(ctx, bp)
	if err != nil || id == 0 {
		return nil, err
	}
	pr, err := s.prByID(ctx, s.db.R, id)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return pr, err
}

// stopDeferredRoundSteps stops every live autopilot step carrying roundID,
// whichever session it is in: a deferred round is over, and advanceStep
// doesn't ship it, so a step left live would only be picked up again
// (audit 4638.5). The round's own session needn't be known.
func (s *Service) stopDeferredRoundSteps(ctx context.Context, t *tx, roundID int64, detail string) error {
	rows, err := t.QueryContext(ctx, `SELECT DISTINCT session_id FROM autopilot_steps WHERE review_id = ? AND state IN (?, ?, ?)`,
		roundID, StepDue, StepWaiting, StepStarting)
	if err != nil {
		return err
	}
	var sessions []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		sessions = append(sessions, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range sessions {
		if err := s.stopStep(ctx, t, id, "working", detail); err != nil {
			return err
		}
	}
	return nil
}

// quotaFollowupShipRecordLine is the placeholder line in quotaFollowupTaskInput
// when roundID is not yet created (deferSessionOnlyForQuota replaces it once
// the new review round is inserted in the transaction).
const quotaFollowupShipRecordLine = "- Ship intent and summary: preserved on the original task's ship record\n"

// quotaFollowupMarker tags a follow-up task with its deduplication key.
func quotaFollowupMarker(dedupeKey string) string {
	return fmt.Sprintf("<!-- wp-quota-followup:%s -->", dedupeKey)
}

// carryDeferredBeforePR fills in any omitted ship intent/metadata on bp from
// the quota-deferred pre-PR round this ship resumes (WP-2393), so resuming
// with a bare `wp ship` preserves the original message, summary, title, base
// and flags. It resumes one only if it is the newest pre-PR round on (repo,
// branch) of the same task (issueID, or the follow-up task the deferral
// filed; a taskless ship, of the branch's taskless rounds) and no pull request
// from the branch was opened, merged or closed since: another task's ship, a
// later ship that went on, or a pull request since is not this ship's to
// inherit from (audit 4647.2).
func (s *Service) carryDeferredBeforePR(ctx context.Context, bp *beforePR, existing bool, issueID int64) {
	if bp == nil || bp.Repo == "" || bp.Branch == "" {
		return
	}
	var (
		raw, state string
		at         int64
	)
	key := s.issueKeyByID(ctx, issueID)
	err := s.db.R.QueryRowContext(ctx, `SELECT w.state, w.before_pr, w.created_at
		FROM work_log w
		WHERE w.kind = 'review' AND w.before_pr != '' AND json_valid(w.before_pr)
			AND lower(coalesce(json_extract(w.before_pr, '$.repo'), '')) = lower(?)
			AND coalesce(json_extract(w.before_pr, '$.branch'), '') = ?
			AND CASE WHEN ? = 0 THEN w.issue_id IS NULL
				ELSE w.issue_id = ? OR (? != '' AND coalesce(json_extract(w.before_pr, '$.quota_followup'), '') = ?) END
		ORDER BY w.id DESC LIMIT 1`, bp.Repo, bp.Branch, issueID, issueID, key, key).Scan(&state, &raw, &at)
	if err != nil || raw == "" || state != RoundSkipped {
		return
	}
	var since bool
	if err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pull_requests p
		WHERE p.repo = ? COLLATE NOCASE AND p.head_ref = ?
			AND (p.created_at >= ? OR (p.state IN ('merged', 'closed') AND p.updated_at >= ?)))`,
		bp.Repo, bp.Branch, at, at).Scan(&since); err != nil || since {
		return
	}
	var prev beforePR
	if json.Unmarshal([]byte(raw), &prev) != nil || (!prev.QuotaDeferred && prev.QuotaFollowup == "") {
		return
	}
	if bp.Message == "" {
		bp.Message = prev.Message
	}
	if bp.Summary == "" {
		bp.Summary = prev.Summary
	}
	if bp.Title == "" {
		bp.Title = prev.Title
	}
	if bp.Asked == "" {
		bp.Asked = prev.Asked
	}
	if bp.Stacked == "" {
		bp.Stacked = prev.Stacked
	}
	if len(bp.Also) == 0 && len(prev.Also) > 0 {
		bp.Also = prev.Also
	}
	if !bp.Draft && !bp.Ready {
		bp.Draft = prev.Draft
		bp.Ready = prev.Ready
	}
	if !bp.Urgent && !existing {
		bp.Urgent = prev.Urgent
	}
	if !bp.NoArm && prev.NoArm {
		bp.NoArm = true
	}
}

// quotaDeferredRound reports whether review round id was deferred for low or
// paused quota (WP-2393) rather than completed or explicitly skipped by the
// user/agent. A repeat wp ship must re-evaluate it instead of opening an
// unreviewed pull request.
func (s *Service) quotaDeferredRound(ctx context.Context, roundID int64) (bool, error) {
	if roundID == 0 {
		return false, nil
	}
	if bp := roundBeforePR(ctx, s.db.R, roundID); bp != nil && (bp.QuotaDeferred || bp.QuotaFollowup != "") {
		return true, nil
	}
	var deferred bool
	err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM review_quota_events
		WHERE round_id = ? AND strategy = ?
	)`, roundID, QuotaStrategySkipped).Scan(&deferred)
	return deferred, err
}

// quotaPoolPhrase returns a human-readable quota label ("Claude quota" or
// "<pool label> quota") for notices and descriptions.
func quotaPoolPhrase(pool string) string {
	p := normalizeQuotaPool(pool)
	if p == "" || p == QuotaPoolClaude {
		return "Claude quota"
	}
	return quotaPoolLabel(p) + " quota"
}

// plainInline collapses whitespace/control characters onto one line and clips
// text for user notices, comments, and round notes.
func plainInline(s string, maxLen int) string {
	clean := strings.Join(strings.Fields(strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(s)), " ")
	return clipText(clean, maxLen)
}

// findOpenQuotaFollowup looks up an existing open (non-done, non-canceled)
// Waypoint-filed quota follow-up task for roundID, (repo, branch, headSHA), or
// dedupeKey inside projectID so repeated checks/retries never file duplicate
// follow-up tasks (WP-2393). It excludes excludeIssueID (the currently shipping
// issue) and requires a review_quota_events provenance row so arbitrary
// user-created issues cannot hijack deduplication, while still matching an
// active/claimed follow-up (without yanking its claim) or one whose description
// marker was edited out.
func (s *Service) findOpenQuotaFollowup(ctx context.Context, q queryer, projectID, roundID, excludeIssueID int64, repo, branch, headSHA, dedupeKey string) (int64, string, error) {
	if roundID != 0 {
		var id int64
		var key string
		err := q.QueryRowContext(ctx, `SELECT i.id, p.key || '-' || i.number
			FROM review_quota_events e
			JOIN issues i ON i.id = e.retro_issue_id
			JOIN projects p ON p.id = i.project_id
			JOIN statuses st ON st.id = i.status_id
			WHERE e.round_id = ? AND e.retro_issue_id IS NOT NULL
				AND (? = 0 OR i.id != ?)
				AND st.category NOT IN (?, ?)
			ORDER BY e.id DESC LIMIT 1`, roundID, excludeIssueID, excludeIssueID, CatDone, CatCanceled).Scan(&id, &key)
		if err == nil && id != 0 {
			return id, key, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, "", err
		}
	}
	if projectID != 0 && strings.TrimSpace(repo) != "" && strings.TrimSpace(branch) != "" {
		var id int64
		var key string
		var err error
		if strings.TrimSpace(headSHA) != "" {
			err = q.QueryRowContext(ctx, `SELECT i.id, p.key || '-' || i.number
				FROM review_quota_events e
				JOIN issues i ON i.id = e.retro_issue_id
				JOIN projects p ON p.id = i.project_id
				JOIN statuses st ON st.id = i.status_id
				WHERE i.project_id = ?
					AND e.retro_issue_id IS NOT NULL
					AND (? = 0 OR i.id != ?)
					AND st.category NOT IN (?, ?)
					AND lower(e.repo) = lower(?)
					AND e.branch = ?
					AND lower(e.head_sha) = lower(?)
				ORDER BY e.id DESC LIMIT 1`, projectID, excludeIssueID, excludeIssueID, CatDone, CatCanceled, strings.TrimSpace(repo), strings.TrimSpace(branch), strings.TrimSpace(headSHA)).Scan(&id, &key)
		} else {
			err = q.QueryRowContext(ctx, `SELECT i.id, p.key || '-' || i.number
				FROM review_quota_events e
				JOIN issues i ON i.id = e.retro_issue_id
				JOIN projects p ON p.id = i.project_id
				JOIN statuses st ON st.id = i.status_id
				WHERE i.project_id = ?
					AND e.retro_issue_id IS NOT NULL
					AND (? = 0 OR i.id != ?)
					AND st.category NOT IN (?, ?)
					AND lower(e.repo) = lower(?)
					AND e.branch = ?
					AND e.head_sha = ''
				ORDER BY e.id DESC LIMIT 1`, projectID, excludeIssueID, excludeIssueID, CatDone, CatCanceled, strings.TrimSpace(repo), strings.TrimSpace(branch)).Scan(&id, &key)
		}
		if err == nil && id != 0 {
			return id, key, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, "", err
		}
		// Branch-level deduplication: if an open pre-PR follow-up already exists
		// for (project_id, repo, branch) from an earlier commit on the same
		// branch, reuse it instead of filing a duplicate task (WP-2999). Never
		// conflate with post-PR WP-1081 retrospective review tasks.
		if strings.TrimSpace(headSHA) != "" {
			err = q.QueryRowContext(ctx, `SELECT i.id, p.key || '-' || i.number
				FROM review_quota_events e
				JOIN issues i ON i.id = e.retro_issue_id
				JOIN projects p ON p.id = i.project_id
				JOIN statuses st ON st.id = i.status_id
				WHERE i.project_id = ?
					AND e.retro_issue_id IS NOT NULL
					AND i.title LIKE ?
					AND (? = 0 OR i.id != ?)
					AND st.category NOT IN (?, ?)
					AND lower(e.repo) = lower(?)
					AND e.branch = ?
				ORDER BY e.id DESC LIMIT 1`, projectID, quotaFollowupTitlePrefix+"%", excludeIssueID, excludeIssueID, CatDone, CatCanceled, strings.TrimSpace(repo), strings.TrimSpace(branch)).Scan(&id, &key)
			if err == nil && id != 0 {
				return id, key, nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return 0, "", err
			}
		}
	}
	if projectID == 0 || dedupeKey == "" {
		return 0, "", nil
	}
	var id int64
	var key string
	marker := quotaFollowupMarker(dedupeKey)
	roundMark := ""
	if roundID != 0 {
		roundMark = retroRoundMarker(roundID)
	}
	err := q.QueryRowContext(ctx, `SELECT i.id, p.key || '-' || i.number
		FROM issues i
		JOIN projects p ON p.id = i.project_id
		JOIN statuses st ON st.id = i.status_id
		WHERE i.project_id = ?
			AND (? = 0 OR i.id != ?)
			AND st.category NOT IN (?, ?)
			AND EXISTS (SELECT 1 FROM review_quota_events e WHERE e.retro_issue_id = i.id)
			AND (instr(i.description, ?) > 0 OR (? != '' AND instr(i.description, ?) > 0))
		ORDER BY i.id DESC LIMIT 1`, projectID, excludeIssueID, excludeIssueID, CatDone, CatCanceled, marker, roundMark, roundMark).Scan(&id, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	return id, key, err
}

// isQuotaFollowupIssue reports whether issueID was originally filed by Waypoint
// as a quota follow-up/retrospective review task.
func (s *Service) isQuotaFollowupIssue(ctx context.Context, q queryer, issueID int64) (bool, error) {
	if issueID == 0 {
		return false, nil
	}
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_quota_events WHERE retro_issue_id = ?)`, issueID).Scan(&ok)
	return ok, err
}

// refreshQuotaFollowupHold ensures a reused (or self-re-deferred) follow-up
// task is held until hold.Until (extending an earlier agent hold, without
// overwriting a person's hold) and, when reopenToTodo is true, moves an
// in-progress follow-up task back to To Do so autopilot claims it again after
// quota resets (WP-2393). When reopenToTodo is false and another agent is
// already actively working on the follow-up task, it leaves the active claim
// untouched.
func (s *Service) refreshQuotaFollowupHold(ctx context.Context, t *tx, writer *Actor, issueKey string, hold *HoldInput, reopenToTodo bool) error {
	if issueKey == "" {
		return nil
	}
	iss, _, err := s.getIssueFor(ctx, t, writer, issueKey, RoleEditor, false)
	if missingOrDenied(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !reopenToTodo && (iss.Status.Category == CatInProgress || iss.ClaimedBy != "") {
		return nil
	}
	if reopenToTodo && iss.Status.Category == CatInProgress {
		// Through setStatus, as any status change: its status event (and so
		// the task's history, feeds and webhooks) records the move back
		// (audit 4638.4).
		var todoID int64
		if err := t.QueryRowContext(ctx, `SELECT id FROM statuses WHERE project_id = ? AND category = ? ORDER BY position, id LIMIT 1`, iss.ProjectID, CatTodo).Scan(&todoID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if todoID != 0 {
			todo, err := s.statusByID(ctx, t, todoID)
			if err != nil {
				return err
			}
			var sets []string
			var args []any
			if err := s.setStatus(ctx, t, iss, todo, &sets, &args); err != nil {
				return err
			}
			sets, args = append(sets, "updated_at = ?"), append(args, s.nowMS(), iss.ID)
			if _, err := t.ExecContext(ctx, `UPDATE issues SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...); err != nil {
				return err
			}
		}
	}
	if hold == nil || strings.TrimSpace(hold.Until) == "" {
		return nil
	}
	until, err := time.Parse(time.RFC3339, strings.TrimSpace(hold.Until))
	if err != nil {
		return err
	}
	now := s.now()
	if iss.Hold.on(now) && iss.Hold.byPerson {
		return nil
	}
	if iss.Hold.on(now) && iss.Hold.Until != nil && !iss.Hold.Until.Before(until) {
		return nil
	}
	ms := until.UnixMilli()
	return s.placeHold(ctx, t, writer, iss, &ms, nil, hold.Note)
}

// quotaFollowupWriter builds the zero-token actor that files quota follow-up
// tasks and posts status comments without PermAIUse (strictly zero tokens).
func (s *Service) quotaFollowupWriter(ctx context.Context, userID int64) (*Actor, error) {
	owner, err := s.userByID(ctx, s.db.R, userID)
	if err != nil {
		return nil, err
	}
	return &Actor{
		User:      owner,
		TextAgent: "waypoint",
		Permissions: kernel.PermissionSet{
			kernel.PermIssuesRead:    true,
			kernel.PermIssuesCreate:  true,
			kernel.PermIssuesEdit:    true,
			kernel.PermIssuesComment: true,
			kernel.PermAgentsManage:  true,
		},
	}, nil
}

// quotaFollowupTaskInput builds the pre-PR follow-up task filed when Claude
// quota is near exhaustion/paused and no competent non-Claude model can review
// the pushed branch right now (WP-2393). It preserves the branch, head SHA,
// base, ship flags, completed audit (if any), and round pointer (whose
// before_pr JSON retains full ship intent/title/message/summary), is held until
// quota resets, and spends strictly zero LLM tokens (template: true with only
// Waypoint-controlled and allPlain-verified fields).
func (s *Service) quotaFollowupTaskInput(ctx context.Context, projectID, userID int64, review *roundRow, bp *beforePR, repo, branch, headSHA string, pr *PullRequest, stakesTier, trigger, pool string, dec quota.ExhaustionDecision, meter *AutopilotMeter, dedupeKey string, auditID int64, undecided int) (*Actor, IssueInput, error) {
	if projectID == 0 {
		return nil, IssueInput{}, invalid("quota follow-up task requires a project")
	}
	writer, err := s.quotaFollowupWriter(ctx, userID)
	if err != nil {
		return nil, IssueInput{}, err
	}
	titleTarget := fmt.Sprintf("round #%d", review.id)
	if review.key != "" && allPlain([]string{review.key}) {
		titleTarget = review.key
	} else if branch != "" && allPlain([]string{branch}) {
		titleTarget = branch
	}
	title := clipText(quotaFollowupTitlePrefix+" "+titleTarget, 70)

	prio := "medium"
	if stakesTier == StakesHigh {
		prio = "high"
	} else if review.issueID != 0 {
		var p int
		if s.db.R.QueryRowContext(ctx, `SELECT priority FROM issues WHERE id = ?`, review.issueID).Scan(&p) == nil {
			switch p {
			case 1, 2:
				prio = "high"
			case 3:
				prio = "medium"
			case 4:
				prio = "low"
			}
		}
	}

	poolText := quotaPoolPhrase(pool)
	var b strings.Builder
	fmt.Fprintf(&b, "Pre-PR adversarial review was deferred because %s while %s was nearing exhaustion (WP-2393). The branch stays pushed on the remote and no unreviewed pull request was opened.\n\n", quotaSkipTriggerPhrase(trigger), poolText)
	if review.id != 0 {
		b.WriteString(retroRoundMarker(review.id) + "\n")
	}
	if dedupeKey != "" {
		b.WriteString(quotaFollowupMarker(dedupeKey) + "\n")
	}
	if review.key != "" && allPlain([]string{review.key}) {
		fmt.Fprintf(&b, "- Original task: %s\n", review.key)
	}
	if repo != "" && allPlain([]string{repo}) {
		fmt.Fprintf(&b, "- Repository: `%s`\n", repo)
	}
	if branch != "" && allPlain([]string{branch}) {
		fmt.Fprintf(&b, "- Pushed branch: `%s`\n", branch)
	}
	if bp != nil {
		base := cmp(bp.Asked, bp.Base)
		if base != "" && allPlain([]string{base}) {
			fmt.Fprintf(&b, "- Base branch: `%s`\n", base)
		}
		if bp.Stacked != "" && allPlain([]string{bp.Stacked}) {
			fmt.Fprintf(&b, "- Stacked on: `%s`\n", bp.Stacked)
		}
	}
	if headSHA != "" && allPlain([]string{headSHA}) {
		fmt.Fprintf(&b, "- Head commit: `%s`\n", short(headSHA))
	}
	if pr != nil && pr.Number > 0 && allPlain([]string{pr.Repo}) {
		fmt.Fprintf(&b, "- Existing pull request: `%s#%d`\n", pr.Repo, pr.Number)
	}
	if stakesTier != "" && allPlain([]string{stakesTier}) {
		fmt.Fprintf(&b, "- Stakes tier: `%s`\n", stakesTier)
	}
	if bp != nil {
		var flags []string
		if bp.Draft {
			flags = append(flags, "draft")
		}
		if bp.Ready {
			flags = append(flags, "ready")
		}
		if bp.Urgent {
			flags = append(flags, "urgent")
		}
		if len(bp.Also) > 0 && allPlain(bp.Also) {
			flags = append(flags, "also="+strings.Join(bp.Also, ","))
		}
		if len(flags) > 0 {
			fmt.Fprintf(&b, "- Ship options: `%s`\n", strings.Join(flags, " "))
		}
		if bp.Message != "" || bp.Summary != "" || bp.Title != "" {
			if review.id != 0 {
				fmt.Fprintf(&b, "- Ship intent and summary: preserved on review round #%d (`work_log.before_pr`)\n", review.id)
			} else {
				b.WriteString(quotaFollowupShipRecordLine)
			}
		}
	}
	if auditID != 0 {
		if undecided > 0 {
			fmt.Fprintf(&b, "- Completed audit: `#%d` (%s still to address; inspect with `wp audit show %d`)\n", auditID, plural1(undecided, "finding"), auditID)
		} else {
			fmt.Fprintf(&b, "- Completed audit: `#%d` (inspect with `wp audit show %d`)\n", auditID, auditID)
		}
	}
	if dec.Window != "" && allPlain([]string{dec.Window}) {
		fmt.Fprintf(&b, "- Triggering quota window: `%s`", dec.Window)
		if meter != nil {
			var parts []string
			if meter.FiveHour != nil {
				parts = append(parts, fmt.Sprintf("5h %.0f%%", *meter.FiveHour))
			}
			if meter.WeekPercent != nil {
				parts = append(parts, fmt.Sprintf("7d %.0f%%", *meter.WeekPercent))
			}
			if len(parts) > 0 {
				fmt.Fprintf(&b, " (%s)", strings.Join(parts, ", "))
			}
		}
		b.WriteByte('\n')
	}
	if !dec.ResetAt.IsZero() {
		fmt.Fprintf(&b, "- Quota resets at: %s\n", dec.ResetAt.UTC().Format(time.RFC3339))
	}
	b.WriteString("\nWhat to do once quota resets:\n\n")
	b.WriteString("1. Check out the pushed branch at the recorded head commit and verify it is up to date.\n")
	if auditID != 0 && undecided > 0 {
		fmt.Fprintf(&b, "2. Review and address the undecided findings from audit #%d (`wp audit show %d` and `wp audit mark`).\n", auditID, auditID)
	} else {
		b.WriteString("2. Run the pre-PR adversarial review on the pushed branch and fix any legitimate findings.\n")
	}
	b.WriteString("3. Run `wp ship` for the original task (preserving its ship intent/summary) so Waypoint opens and arms the pull request cleanly.\n")

	var hold *HoldInput
	if until := retroHoldUntil(dec, s.now()); !until.IsZero() {
		hold = &HoldInput{
			Until: until.UTC().Format(time.RFC3339),
			Note:  fmt.Sprintf("Waiting for %s reset before resuming pre-PR adversarial review and shipping (WP-2393)", poolText),
		}
	}

	return writer, IssueInput{
		Project:     itoa64(projectID),
		Type:        "task",
		Agent:       "any",
		Priority:    prio,
		Title:       title,
		Description: b.String(),
		Hold:        hold,
		template:    true,
	}, nil
}

// deferPrePRRoundForQuota defers a pre-PR review round when Claude quota is near
// exhaustion/paused and no competent non-Claude model can complete the review
// right now (WP-2393). It never opens an unreviewed unarmed PR: the branch stays
// pushed, an idempotent follow-up task linked via `follows` is held until quota
// resets, the round and held run end cleanly with ship_stop set, and both the
// session and the user are notified clearly with the pushed branch and follow-up
// task key.
func (s *Service) deferPrePRRoundForQuota(ctx context.Context, st *stepRow, review *roundRow, rv *CodeAudit, first *beforePR, projectID int64, repo, branch, headSHA, stakesTier, trigger, openllmsErr, pool string, dec quota.ExhaustionDecision, meter *AutopilotMeter, auditID int64, undecided int, now int64) (reviewPlan, bool, error) {
	if meter == nil {
		meter = &AutopilotMeter{}
	}
	openPR, err := s.deferredHeadPR(ctx, first)
	if err != nil {
		return reviewPlan{}, false, err
	}
	dedupeKey := quota.FollowupDedupeKey(review.key, repo, branch, headSHA)
	poolText := quotaPoolPhrase(pool)
	var writer *Actor
	var in IssueInput
	if projectID != 0 {
		writer, in, err = s.quotaFollowupTaskInput(ctx, projectID, st.userID, review, first, repo, branch, headSHA, openPR, stakesTier, trigger, pool, dec, meter, dedupeKey, auditID, undecided)
	} else {
		writer, err = s.quotaFollowupWriter(ctx, st.userID)
	}
	if err != nil {
		s.log.WarnContext(ctx, "review quota defer: cannot prepare follow-up task", "round", review.id, "err", err)
		return reviewPlan{}, false, err
	}
	var resetMS *int64
	if !dec.ResetAt.IsZero() {
		ms := dec.ResetAt.UnixMilli()
		resetMS = &ms
	}
	noteText := clipText(fmt.Sprintf("%s: %s; %s", quotaSkippedNote, dec.Reason, openllmsErr), 300)
	sessionID := review.sessionID.Int64
	if sessionID == 0 && st != nil {
		sessionID = st.sessionID
	}
	agent := s.shipAgent(ctx, review, "", sessionID)

	var followupID int64
	var followupKey string
	var newlyFiled bool
	var stopMsg string
	err = s.write(ctx, writer, func(t *tx) error {
		var pending bool
		if err := t.QueryRowContext(ctx, `SELECT state = 'pending' FROM work_log WHERE id = ?`, review.id).Scan(&pending); err != nil {
			return err
		}
		if !pending {
			return errRoundSettled
		}
		if projectID != 0 {
			var err error
			if followupID, followupKey, err = s.findOpenQuotaFollowup(ctx, t, projectID, review.id, review.issueID, repo, branch, headSHA, dedupeKey); err != nil {
				return fmt.Errorf("check existing follow-up task: %w", err)
			}
			switch {
			case followupID != 0:
				if err := s.refreshQuotaFollowupHold(ctx, t, writer, followupKey, in.Hold, false); err != nil {
					return fmt.Errorf("refresh follow-up hold: %w", err)
				}
			case review.issueID != 0:
				selfFollowup, serr := s.isQuotaFollowupIssue(ctx, t, review.issueID)
				if serr != nil {
					return fmt.Errorf("check self follow-up task: %w", serr)
				}
				if selfFollowup && review.key != "" {
					followupID, followupKey = review.issueID, review.key
					if err := s.refreshQuotaFollowupHold(ctx, t, writer, followupKey, in.Hold, true); err != nil {
						return fmt.Errorf("re-hold self follow-up task: %w", err)
					}
				}
			}
			if followupID == 0 {
				if followupID, followupKey, err = s.createIssueIn(ctx, t, writer, in); err != nil {
					return fmt.Errorf("file quota follow-up task: %w", err)
				}
				newlyFiled = true
			}
			if review.key != "" && !strings.EqualFold(followupKey, review.key) {
				if err := s.relateRetroTask(ctx, t, writer, followupKey, review.key); err != nil {
					return err
				}
			}
		}
		stopMsg = quotaDeferredShipStop(branch, headSHA, followupKey, pool, dec, openPR, s.now())
		safeBranch := "the branch"
		if branch != "" && allPlain([]string{branch}) {
			safeBranch = branch
		} else if review.label() != "" && allPlain([]string{review.label()}) {
			safeBranch = review.label()
		}
		var reason string
		if followupKey != "" {
			reason = fmt.Sprintf("deferred until %s resets (%s); follow-up task %s filed for pushed branch %s", poolText, plainInline(dec.Reason, 160), followupKey, safeBranch)
		} else {
			reason = fmt.Sprintf("deferred until %s resets (%s) for pushed branch %s", poolText, plainInline(dec.Reason, 160), safeBranch)
		}
		res, err := t.ExecContext(ctx, `UPDATE work_log SET audit_note = ?, state = ?, reason = ?, body = ?,
				started_at = coalesce(started_at, ?), ended_at = ?,
				found = 0, fixed = 0, rejected = 0, items = '[]',
				read_state = ?, read_by = ?, read_at = ?, updated_at = ?,
				before_pr = CASE WHEN before_pr != '' AND json_valid(before_pr)
					THEN json_set(before_pr, '$.ship_stop', ?, '$.quota_followup', ?, '$.quota_deferred', json('true'))
					ELSE before_pr END
			WHERE id = ? AND state = 'pending'`,
			noteText, RoundSkipped, reason, quotaDeferredRoundBody(trigger, openllmsErr, pool, dec, branch, followupKey),
			now, now, readDone, readByRules, now, now, stopMsg, followupKey, review.id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return errRoundSettled
		}
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO review_quota_events(
				project_id, issue_id, round_id, pr_id, retro_issue_id, session_id, user_id,
				repo, branch, head_sha, stakes_tier, strategy, trigger_source, reason, openllms_error,
				quota_window, five_hour_pct, five_hour_resets, week_pct, week_even_pct, week_resets,
				reset_at, created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			nullZero(projectID), nullZero(review.issueID), review.id, nullZero(prIDOf(openPR)), nullZero(followupID),
			nullZero(sessionID), st.userID,
			repo, branch, headSHA, stakesTier, QuotaStrategySkipped, trigger, dec.Reason, clipText(openllmsErr, 500),
			dec.Window, nullFloatPtr(meter.FiveHour), nullTimePtrMS(meter.FiveResetsAt),
			nullFloatPtr(meter.WeekPercent), nullFloatPtr(meter.WeekEven), nullTimePtrMS(meter.WeekResetsAt),
			nullInt(resetMS), now); err != nil {
			return err
		}
		stepWhy := fmt.Sprintf("deferred until %s resets", poolText)
		if followupKey != "" {
			stepWhy += "; follow-up " + followupKey
		}
		if err := s.stopDeferredRoundSteps(ctx, t, review.id, stepWhy); err != nil {
			return err
		}
		if review.issueID != 0 {
			var open int
			if err := t.QueryRowContext(ctx, `SELECT count(*) FROM agent_runs WHERE issue_id = ? AND agent = ? AND ended_at IS NULL`, review.issueID, agent).Scan(&open); err != nil {
				return err
			}
			if open > 0 {
				if err := s.endRun(ctx, t, review.issueID, agent, "released", nil); err != nil {
					return err
				}
			}
			if _, err := t.ExecContext(ctx, `UPDATE issues SET claimed_by = '', claimed_until = NULL, claimed_at = NULL WHERE id = ? AND claimed_by = ?`, review.issueID, agent); err != nil {
				return err
			}
		}
		if st.userID != 0 {
			title := fmt.Sprintf("%s: review deferred for low %s", review.label(), poolText)
			link := ""
			if followupKey != "" {
				title = fmt.Sprintf("%s: review deferred for low %s (%s)", review.label(), poolText, followupKey)
				link = "/issue/" + followupKey
			}
			if _, err := t.storeNotice(ctx, st.userID, NotifyAutopilot, title, stopMsg, link); err != nil {
				return err
			}
		}
		if openPR != nil {
			if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET arm_declined = 1 WHERE id = ? AND armed_at IS NULL`, openPR.ID); err != nil {
				return err
			}
		}
		if newlyFiled && review.key != "" {
			if orig, _, oerr := s.getIssueFor(ctx, t, writer, review.key, RoleViewer, false); oerr == nil {
				if _, cerr := s.addComment(ctx, t, writer, orig, stopMsg); cerr != nil {
					return cerr
				}
			} else if !missingOrDenied(oerr) {
				return oerr
			}
		}
		if sessionID != 0 {
			var endedAt sql.NullInt64
			if err := t.QueryRowContext(ctx, `SELECT ended_at FROM agent_sessions WHERE id = ?`, sessionID).Scan(&endedAt); err == nil && !endedAt.Valid {
				if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO session_messages(session_id, body, step_key, created_by, created_at, passive, agent, automation_id) VALUES (?,?,?,?,?,?,?,?)`,
					sessionID, stopMsg, fmt.Sprintf("quota-deferred:%d", review.id), nil, now, true, "", nil); err != nil {
					return err
				}
			} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		s.emitWorkLog(ctx, t, review.issueID, review.id, RoundSkipped)
		t.emit(&Event{
			Kind:      EvReviewQuotaSkipped,
			ProjectID: projectID,
			IssueID:   review.issueID,
			IssueKey:  review.key,
			New:       followupKey,
			Data: map[string]any{
				"round_id":        review.id,
				"retro_issue_id":  followupID,
				"retro_issue_key": followupKey,
				"window":          dec.Window,
				"reason":          dec.Reason,
				"trigger":         trigger,
				"deferred":        true,
			},
		})
		return nil
	})
	switch {
	case errors.Is(err, errRoundSettled):
		return reviewPlan{settled: true}, true, nil
	case err != nil:
		s.log.WarnContext(ctx, "review quota defer: cannot record deferral with follow-up task", "round", review.id, "err", err)
		return reviewPlan{}, false, err
	}

	s.dropReviewer(ctx, rv)
	if user, uerr := s.userByID(ctx, s.db.R, st.userID); uerr == nil {
		s.dropReviewCompact(ctx, user, review.id)
	}
	if sessionID != 0 {
		s.unwarmReview(ctx, sessionID)
		s.stopWaits.wakeShip(sessionID)
	}
	s.cancelEndedRoundNews(ctx, review.id, review)
	if openPR != nil && openPR.ArmedAt != nil {
		if derr := s.declineAutoArmAfter(ctx, SystemActor(), openPR.ID, 0); derr != nil {
			s.log.WarnContext(ctx, "review quota defer: disarm existing PR on deferred head", "pr", openPR.ID, "err", derr)
		}
	}
	s.log.Info("review round: deferred pre-PR ship for low Claude quota without opening PR",
		"round", review.id, "task", review.label(), "branch", branch, "followup", followupKey, "newly_filed", newlyFiled, "window", dec.Window, "reset_at", dec.ResetAt)
	return reviewPlan{done: true}, true, nil
}

// deferUnreviewedShip marks a round shipOpen won't open for quota (one an
// older build skipped or released unreviewed for quota) as deferred, and
// files or reuses its follow-up task when it has none (key ""), as
// deferPrePRRoundForQuota does for a new deferral: held until Claude quota
// resets, linked via follows, with a review_quota_events row as its
// provenance so a later deferral of the same head finds it. It returns the
// follow-up's key ("": no project or owner to file one in). An error leaves
// the round as it was, and the ship is tried again.
func (s *Service) deferUnreviewedShip(ctx context.Context, r *roundRow, bp *beforePR, in shipRoundIn, key, why string) (string, error) {
	userID := in.userID
	if in.user != nil {
		userID = in.user.ID
	}
	if userID == 0 && r.sessionID.Int64 != 0 {
		if err := s.db.R.QueryRowContext(ctx, `SELECT user_id FROM agent_sessions WHERE id = ?`, r.sessionID.Int64).Scan(&userID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	projectID := s.resolveQuotaProjectID(ctx, r.projectID, r.issueID, bp.Repo)
	mark := func(t *tx, followup string) error {
		_, err := t.ExecContext(ctx, `UPDATE work_log SET before_pr = json_set(before_pr, '$.quota_deferred', json('true'), '$.quota_followup', ?)
			WHERE id = ? AND before_pr != '' AND json_valid(before_pr)`, followup, r.id)
		return err
	}
	if key != "" || projectID == 0 || userID == 0 {
		return key, s.write(ctx, SystemActor(), func(t *tx) error { return mark(t, key) })
	}
	dec, meter, err := s.roundQuotaDecision(ctx, userID, projectID)
	if err != nil {
		return "", err
	}
	if meter == nil {
		meter = &AutopilotMeter{}
	}
	if !dec.Low {
		dec.Reason = why
	}
	var auditID int64
	var undecided int
	if aid, aerr := s.effectiveRoundAuditID(ctx, s.db.R, r.id); aerr != nil {
		return "", aerr
	} else if aid != 0 {
		auditID = aid
		if todo, terr := s.findingsToDo(ctx, aid, false); terr == nil {
			undecided = len(todo)
		}
	}
	stakesTier := s.storedRoundTier(ctx, r.id)
	dedupeKey := quota.FollowupDedupeKey(r.key, bp.Repo, bp.Branch, bp.HeadSHA)
	writer, issueIn, err := s.quotaFollowupTaskInput(ctx, projectID, userID, r, bp, bp.Repo, bp.Branch, bp.HeadSHA, nil, stakesTier, QuotaTriggerSessionHeld, QuotaPoolClaude, dec, meter, dedupeKey, auditID, undecided)
	if err != nil {
		return "", err
	}
	var resetMS *int64
	if !dec.ResetAt.IsZero() {
		ms := dec.ResetAt.UnixMilli()
		resetMS = &ms
	}
	now := s.nowMS()
	err = s.write(ctx, writer, func(t *tx) error {
		id, k, err := s.findOpenQuotaFollowup(ctx, t, projectID, r.id, r.issueID, bp.Repo, bp.Branch, bp.HeadSHA, dedupeKey)
		if err != nil {
			return fmt.Errorf("check existing follow-up task: %w", err)
		}
		if id == 0 {
			if id, k, err = s.createIssueIn(ctx, t, writer, issueIn); err != nil {
				return fmt.Errorf("file quota follow-up task: %w", err)
			}
		} else if err := s.refreshQuotaFollowupHold(ctx, t, writer, k, issueIn.Hold, false); err != nil {
			return fmt.Errorf("refresh follow-up hold: %w", err)
		}
		if r.key != "" && !strings.EqualFold(k, r.key) {
			if err := s.relateRetroTask(ctx, t, writer, k, r.key); err != nil {
				return err
			}
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO review_quota_events(
				project_id, issue_id, round_id, pr_id, retro_issue_id, session_id, user_id,
				repo, branch, head_sha, stakes_tier, strategy, trigger_source, reason, openllms_error,
				quota_window, five_hour_pct, five_hour_resets, week_pct, week_even_pct, week_resets,
				reset_at, created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(round_id, strategy) WHERE round_id IS NOT NULL
				DO UPDATE SET retro_issue_id = coalesce(review_quota_events.retro_issue_id, excluded.retro_issue_id)`,
			nullZero(projectID), nullZero(r.issueID), r.id, nil, id,
			nullZero(r.sessionID.Int64), userID,
			bp.Repo, bp.Branch, bp.HeadSHA, stakesTier, QuotaStrategySkipped, QuotaTriggerSessionHeld, dec.Reason, "",
			dec.Window, nullFloatPtr(meter.FiveHour), nullTimePtrMS(meter.FiveResetsAt),
			nullFloatPtr(meter.WeekPercent), nullFloatPtr(meter.WeekEven), nullTimePtrMS(meter.WeekResetsAt),
			nullInt(resetMS), now); err != nil {
			return err
		}
		key = k
		return mark(t, k)
	})
	if err != nil {
		return "", err
	}
	s.log.Info("review round: deferred an older build's quota-unreviewed ship with a follow-up task", "round", r.id, "task", r.label(), "followup", key)
	return key, nil
}

// deferQuotaHeldRound defers a pending pre-PR round whose session cannot be
// reached due to a long quota pause (>maxReviewQuotaWait) instead of releasing
// it to open an unreviewed unarmed PR (WP-2393). It keeps the branch pushed,
// files or reuses an idempotent follow-up task held until quota resets (noting
// any completed audit findings so work resumes cleanly), and notifies the
// session and user.
func (s *Service) deferQuotaHeldRound(ctx context.Context, st *stepRow, x *AgentSession, review *roundRow, m *AutopilotMeter, why string, recheck time.Time) (bool, error) {
	first := roundBeforePR(ctx, s.db.R, review.id)
	if first == nil {
		return false, nil
	}
	rv, err := s.roundReviewer(ctx, review.id)
	if err != nil {
		return false, err
	}
	// Never cancel an in-flight Claude reviewer and discard its work (Audit #4629.10):
	// let it finish so its findings are decided or preserved on the follow-up task.
	if rv != nil && (rv.Status == AuditQueued || rv.Status == AuditRunning) {
		return false, nil
	}
	repo, branch, headSHA, _, err := s.roundRepoContext(ctx, review, first)
	if err != nil {
		return false, err
	}
	projectID := s.resolveQuotaProjectID(ctx, st.projectID, review.issueID, repo)
	var auditID int64
	var undecided int
	if aid, aerr := s.effectiveRoundAuditID(ctx, s.db.R, review.id); aerr != nil {
		s.log.WarnContext(ctx, "read round audit on quota deferral", "round", review.id, "err", aerr)
	} else if aid != 0 {
		auditID = aid
		if todo, terr := s.findingsToDo(ctx, aid, false); terr == nil {
			undecided = len(todo)
		}
	}
	dec := quota.ExhaustionDecision{
		Low:     true,
		Window:  pauseReason(why),
		Reason:  why,
		ResetAt: recheck,
	}
	stakesTier := s.storedRoundTier(ctx, review.id)
	pool := sessionQuotaPool(x)
	_, handled, err := s.deferPrePRRoundForQuota(ctx, st, review, rv, first, projectID, repo, branch, headSHA, stakesTier, QuotaTriggerSessionHeld, why, pool, dec, m, auditID, undecided, s.nowMS())
	return handled, err
}

// deferSessionOnlyForQuota defers a review_model=session wp ship when a quota
// limit holds the session and no competent off-Claude model can run right now
// (WP-2393). Unlike the old sessionOnlyQuotaSkip, it never opens an unreviewed
// unarmed PR: it keeps the branch pushed, records the deferred round with
// before_pr preserved, files or reuses an idempotent follow-up task held until
// quota resets, and returns the held notice naming the pushed branch and
// follow-up task key.
func (s *Service) deferSessionOnlyForQuota(ctx context.Context, actor *Actor, g *reviewGate, bp beforePR, seen int64, tr *triageRow, why string, until time.Time, meter *AutopilotMeter) (held string, err error) {
	projectID := s.resolveQuotaProjectID(ctx, g.pid, g.issueID, bp.Repo)
	pool := sessionQuotaPool(g.x)
	poolText := quotaPoolPhrase(pool)
	dec := quota.ExhaustionDecision{
		Low:     true,
		Window:  pauseReason(why),
		Reason:  why,
		ResetAt: until,
	}
	if meter == nil {
		meter = &AutopilotMeter{}
	}
	openPR, err := s.deferredHeadPR(ctx, &bp)
	if err != nil {
		return "", err
	}
	dedupeKey := quota.FollowupDedupeKey(g.key, bp.Repo, bp.Branch, bp.HeadSHA)
	stubRound := &roundRow{issueID: g.issueID, key: g.key, branch: bp.Branch}
	var writer *Actor
	var in IssueInput
	if projectID != 0 {
		writer, in, err = s.quotaFollowupTaskInput(ctx, projectID, g.x.userID, stubRound, &bp, bp.Repo, bp.Branch, bp.HeadSHA, openPR, "", QuotaTriggerSessionHeld, pool, dec, meter, dedupeKey, 0, 0)
	} else {
		writer, err = s.quotaFollowupWriter(ctx, g.x.userID)
	}
	if err != nil {
		return "", err
	}
	var resetMS *int64
	if !dec.ResetAt.IsZero() {
		ms := dec.ResetAt.UnixMilli()
		resetMS = &ms
	}
	at := s.nowMS()
	agent := s.shipAgent(ctx, stubRound, actor.AgentName(), g.x.ID)
	noteText := clipText(fmt.Sprintf("%s: %s", quotaSkippedNote, why), 300)

	var roundID, followupID int64
	var followupKey, stopMsg string
	var newlyFiled bool
	err = s.write(ctx, writer, func(t *tx) error {
		latest, err := s.latestRoundID(ctx, t, g)
		if err != nil {
			return err
		}
		if latest != seen {
			return fmt.Errorf("another wp ship of %s was handling its adversarial review at the same moment and went first; end your turn, it carries the round on: %w", g.label(), ErrConflict)
		}
		roundID, err = s.newReviewRoundIn(ctx, t, g.x, g.run, g.issueID, g.taskPID, g.lim.reviewPrompt(), at)
		if err != nil {
			return err
		}
		if projectID != 0 {
			if followupID, followupKey, err = s.findOpenQuotaFollowup(ctx, t, projectID, roundID, g.issueID, bp.Repo, bp.Branch, bp.HeadSHA, dedupeKey); err != nil {
				return fmt.Errorf("check existing follow-up task: %w", err)
			}
			switch {
			case followupID != 0:
				if err := s.refreshQuotaFollowupHold(ctx, t, writer, followupKey, in.Hold, false); err != nil {
					return fmt.Errorf("refresh follow-up hold: %w", err)
				}
			case g.issueID != 0:
				selfFollowup, serr := s.isQuotaFollowupIssue(ctx, t, g.issueID)
				if serr != nil {
					return fmt.Errorf("check self follow-up task: %w", serr)
				}
				if selfFollowup && g.key != "" {
					followupID, followupKey = g.issueID, g.key
					if err := s.refreshQuotaFollowupHold(ctx, t, writer, followupKey, in.Hold, true); err != nil {
						return fmt.Errorf("re-hold self follow-up task: %w", err)
					}
				}
			}
			if followupID == 0 {
				// Embed the newly created round ID into the task description so the
				// resuming agent can inspect its preserved ship intent/summary.
				in.Description = strings.Replace(in.Description,
					quotaFollowupShipRecordLine,
					fmt.Sprintf("- Ship intent and summary: preserved on review round #%d (`work_log.before_pr`)\n", roundID), 1)
				in.Description = retroRoundMarker(roundID) + "\n" + in.Description
				if followupID, followupKey, err = s.createIssueIn(ctx, t, writer, in); err != nil {
					return fmt.Errorf("file quota follow-up task: %w", err)
				}
				newlyFiled = true
			}
			if g.key != "" && !strings.EqualFold(followupKey, g.key) {
				if err := s.relateRetroTask(ctx, t, writer, followupKey, g.key); err != nil {
					return err
				}
			}
		}
		stopMsg = quotaDeferredShipStop(bp.Branch, bp.HeadSHA, followupKey, pool, dec, openPR, s.now())
		bp.ShipStop = stopMsg
		bp.QuotaFollowup = followupKey
		bp.QuotaDeferred = true
		raw, _ := json.Marshal(bp)
		safeBranch := "the branch"
		if bp.Branch != "" && allPlain([]string{bp.Branch}) {
			safeBranch = bp.Branch
		} else if g.label() != "" && allPlain([]string{g.label()}) {
			safeBranch = g.label()
		}
		var reason string
		if followupKey != "" {
			reason = fmt.Sprintf("deferred until %s resets (%s); follow-up task %s filed for pushed branch %s", poolText, plainInline(why, 160), followupKey, safeBranch)
		} else {
			reason = fmt.Sprintf("deferred until %s resets (%s) for pushed branch %s", poolText, plainInline(why, 160), safeBranch)
		}
		if _, err := t.ExecContext(ctx, `UPDATE work_log SET before_pr = ?, audit_note = ?, state = ?, reason = ?, body = ?,
				started_at = ?, ended_at = ?, found = 0, fixed = 0, rejected = 0, items = '[]',
				read_state = ?, read_by = ?, read_at = ?, updated_at = ?
			WHERE id = ?`,
			string(raw), noteText, RoundSkipped, reason, quotaDeferredRoundBody(QuotaTriggerSessionHeld, why, pool, dec, bp.Branch, followupKey),
			at, at, readDone, readByRules, at, at, roundID); err != nil {
			return err
		}
		if tr != nil {
			if err := tr.supersede(ctx, t, seen); err != nil {
				return err
			}
			if err := tr.insert(ctx, t, roundID); err != nil {
				return err
			}
		}
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO review_quota_events(
				project_id, issue_id, round_id, pr_id, retro_issue_id, session_id, user_id,
				repo, branch, head_sha, stakes_tier, strategy, trigger_source, reason, openllms_error,
				quota_window, five_hour_pct, five_hour_resets, week_pct, week_even_pct, week_resets,
				reset_at, created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			nullZero(projectID), nullZero(g.issueID), roundID, nullZero(prIDOf(openPR)), nullZero(followupID),
			nullZero(g.x.ID), g.x.userID,
			bp.Repo, bp.Branch, bp.HeadSHA, "", QuotaStrategySkipped, QuotaTriggerSessionHeld, why, "",
			dec.Window, nullFloatPtr(meter.FiveHour), nullTimePtrMS(meter.FiveResetsAt),
			nullFloatPtr(meter.WeekPercent), nullFloatPtr(meter.WeekEven), nullTimePtrMS(meter.WeekResetsAt),
			nullInt(resetMS), at); err != nil {
			return err
		}
		if g.issueID != 0 {
			var open int
			if err := t.QueryRowContext(ctx, `SELECT count(*) FROM agent_runs WHERE issue_id = ? AND agent = ? AND ended_at IS NULL`, g.issueID, agent).Scan(&open); err != nil {
				return err
			}
			if open > 0 {
				if err := s.endRun(ctx, t, g.issueID, agent, "released", nil); err != nil {
					return err
				}
			}
			if _, err := t.ExecContext(ctx, `UPDATE issues SET claimed_by = '', claimed_until = NULL, claimed_at = NULL WHERE id = ? AND claimed_by = ?`, g.issueID, agent); err != nil {
				return err
			}
		}
		if g.x.userID != 0 {
			title := fmt.Sprintf("%s: review deferred for low %s", g.label(), poolText)
			link := ""
			if followupKey != "" {
				title = fmt.Sprintf("%s: review deferred for low %s (%s)", g.label(), poolText, followupKey)
				link = "/issue/" + followupKey
			}
			if _, err := t.storeNotice(ctx, g.x.userID, NotifyAutopilot, title, stopMsg, link); err != nil {
				return err
			}
		}
		if openPR != nil {
			if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET arm_declined = 1 WHERE id = ? AND armed_at IS NULL`, openPR.ID); err != nil {
				return err
			}
		}
		if newlyFiled && g.key != "" {
			if orig, _, oerr := s.getIssueFor(ctx, t, writer, g.key, RoleViewer, false); oerr == nil {
				if _, cerr := s.addComment(ctx, t, writer, orig, stopMsg); cerr != nil {
					return cerr
				}
			} else if !missingOrDenied(oerr) {
				return oerr
			}
		}
		s.emitWorkLog(ctx, t, g.issueID, roundID, RoundSkipped)
		t.emit(&Event{
			Kind:      EvReviewQuotaSkipped,
			ProjectID: projectID,
			IssueID:   g.issueID,
			IssueKey:  g.key,
			New:       followupKey,
			Data: map[string]any{
				"round_id":        roundID,
				"retro_issue_id":  followupID,
				"retro_issue_key": followupKey,
				"window":          dec.Window,
				"reason":          why,
				"trigger":         QuotaTriggerSessionHeld,
				"deferred":        true,
			},
		})
		return nil
	})
	if err != nil {
		return "", err
	}
	if openPR != nil && openPR.ArmedAt != nil {
		if derr := s.declineAutoArmAfter(ctx, SystemActor(), openPR.ID, 0); derr != nil {
			s.log.WarnContext(ctx, "review quota defer: disarm existing PR on deferred session-only head", "pr", openPR.ID, "err", derr)
		}
	}
	return stopMsg, nil
}

func quotaDeferredShipStop(branch, headSHA, followupKey, pool string, dec quota.ExhaustionDecision, openPR *PullRequest, now time.Time) string {
	ref := "the branch"
	if branch != "" && allPlain([]string{branch}) {
		ref = branch
	}
	if headSHA != "" && allPlain([]string{headSHA}) {
		ref = fmt.Sprintf("%s (%s)", ref, short(headSHA))
	}
	poolText := quotaPoolPhrase(pool)
	why := plainInline(dec.Reason, 160)
	resetPart := ""
	if !dec.ResetAt.IsZero() {
		resetPart = fmt.Sprintf(" (held until quota resets at %s)", formatClearAt(now, dec.ResetAt))
	}
	followupSentence := "No project was linked to file a follow-up task; re-run `wp ship` once quota resets."
	if followupKey != "" {
		if openPR != nil {
			followupSentence = fmt.Sprintf("Follow-up task %s%s will resume review once quota resets.", followupKey, resetPart)
		} else {
			followupSentence = fmt.Sprintf("Follow-up task %s%s will pick up where we left off once quota resets, run the review, and ship an armed pull request.", followupKey, resetPart)
		}
	}
	if openPR != nil {
		prRef := fmt.Sprintf("#%d", openPR.Number)
		if openPR.Repo != "" && allPlain([]string{openPR.Repo}) {
			prRef = fmt.Sprintf("%s#%d", openPR.Repo, openPR.Number)
		}
		return fmt.Sprintf("Code stays pushed on %s; no new pull request was opened and %s was left unarmed because pre-PR adversarial review could not run while %s is low (%s) and no other competent model was available. %s",
			ref, prRef, poolText, why, followupSentence)
	}
	return fmt.Sprintf("Code stays pushed on %s; no pull request was opened because pre-PR adversarial review could not run while %s is low (%s) and no other competent model was available. %s",
		ref, poolText, why, followupSentence)
}

func quotaDeferredRoundBody(trigger, openllmsErr, pool string, dec quota.ExhaustionDecision, branch, followupKey string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Deferred pre-PR ship without opening a pull request because %s (%s) after %s", plainInline(dec.Reason, 160), quotaPoolPhrase(pool), quotaSkipTriggerPhrase(trigger))
	if openllmsErr != "" {
		fmt.Fprintf(&b, " (%s)", plainInline(openllmsErr, 200))
	}
	b.WriteByte('.')
	if branch != "" && allPlain([]string{branch}) {
		fmt.Fprintf(&b, " Branch %s stays pushed.", branch)
	}
	if followupKey != "" {
		fmt.Fprintf(&b, " Follow-up task %s", followupKey)
		if !dec.ResetAt.IsZero() {
			fmt.Fprintf(&b, " (held until quota resets at %s)", dec.ResetAt.UTC().Format("2006-01-02 15:04 UTC"))
		}
		b.WriteString(" will resume review and ship once quota resets.")
	}
	return b.String()
}

// retroReviewTaskInput builds the retrospective adversarial review task, held
// until Claude quota resets, and the actor that files it, using strictly zero
// LLM tokens:
//   - PermAIUse is withheld from the writer actor (no auto-estimate/auto-title).
//   - Title and description contain only Waypoint-controlled fields (no external
//     model/runner error text or unvalidated branch names), so template: true is
//     unconditionally safe and skips LLM safety screening.
//   - Hold is passed in IssueInput.Hold so it is placed in the same transaction
//     as issue creation (no unheld claim race).
//   - The original PR is NOT attached via AddLink so default PR automations
//     never move or close the retro task when the original PR opens or merges.
func (s *Service) retroReviewTaskInput(ctx context.Context, projectID, userID int64, review *roundRow, repo, branch, headSHA string, pr *PullRequest, stakesTier, trigger string, dec quota.ExhaustionDecision, meter *AutopilotMeter, dedupeKey string) (*Actor, IssueInput, error) {
	if projectID == 0 {
		return nil, IssueInput{}, invalid("retrospective review task requires a project")
	}
	writer, err := s.quotaFollowupWriter(ctx, userID)
	if err != nil {
		return nil, IssueInput{}, err
	}
	titleTarget := fmt.Sprintf("round #%d", review.id)
	if review.key != "" && allPlain([]string{review.key}) {
		titleTarget = review.key
	}
	title := clipText("Retrospective adversarial review: "+titleTarget, 70)

	prio := "medium"
	if stakesTier == StakesHigh {
		prio = "high"
	} else if review.issueID != 0 {
		var p int
		if s.db.R.QueryRowContext(ctx, `SELECT priority FROM issues WHERE id = ?`, review.issueID).Scan(&p) == nil {
			switch p {
			case 1, 2:
				prio = "high"
			case 3:
				prio = "medium"
			case 4:
				prio = "low"
			}
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Pre-ship adversarial review was skipped automatically because %s while Claude Code quota was nearing exhaustion (WP-1081).\n\n", quotaSkipTriggerPhrase(trigger))
	b.WriteString(retroRoundMarker(review.id) + "\n")
	if dedupeKey != "" {
		b.WriteString(quotaFollowupMarker(dedupeKey) + "\n")
	}
	if review.key != "" && allPlain([]string{review.key}) {
		fmt.Fprintf(&b, "- Original task: %s\n", review.key)
	}
	if repo != "" && allPlain([]string{repo}) {
		fmt.Fprintf(&b, "- Repository: `%s`\n", repo)
	}
	if branch != "" && allPlain([]string{branch}) {
		fmt.Fprintf(&b, "- Branch: `%s`\n", branch)
	}
	if headSHA != "" && allPlain([]string{headSHA}) {
		fmt.Fprintf(&b, "- Commit: `%s`\n", short(headSHA))
	}
	if pr != nil && pr.Number > 0 && allPlain([]string{pr.Repo}) {
		fmt.Fprintf(&b, "- Pull request: `%s#%d`\n", pr.Repo, pr.Number)
	}
	if stakesTier != "" && allPlain([]string{stakesTier}) {
		fmt.Fprintf(&b, "- Stakes tier: `%s`\n", stakesTier)
	}
	if dec.Window != "" {
		fmt.Fprintf(&b, "- Triggering quota window: `%s`", dec.Window)
		if meter != nil {
			var parts []string
			if meter.FiveHour != nil {
				parts = append(parts, fmt.Sprintf("5h %.0f%%", *meter.FiveHour))
			}
			if meter.WeekPercent != nil {
				parts = append(parts, fmt.Sprintf("7d %.0f%%", *meter.WeekPercent))
			}
			if len(parts) > 0 {
				fmt.Fprintf(&b, " (%s)", strings.Join(parts, ", "))
			}
		}
		b.WriteByte('\n')
	}
	if !dec.ResetAt.IsZero() {
		fmt.Fprintf(&b, "- Quota resets at: %s\n", dec.ResetAt.UTC().Format(time.RFC3339))
	}
	b.WriteString("\nWhat to do after quota resets:\n\n")
	b.WriteString("1. Run a thorough retrospective adversarial review of the shipped diff (check the referenced PR or commit).\n")
	b.WriteString("2. Fix any legitimate bugs, regressions, security issues, or missed edge cases found, or file follow-up tasks if scoped separately.\n")
	b.WriteString("3. Summarize the issues identified and fixed when shipping or closing this task.\n")

	var hold *HoldInput
	if until := retroHoldUntil(dec, s.now()); !until.IsZero() {
		hold = &HoldInput{
			Until: until.UTC().Format(time.RFC3339),
			Note:  "Waiting for Claude quota reset before running retrospective adversarial review (WP-1081)",
		}
	}

	return writer, IssueInput{
		Project:     itoa64(projectID),
		Type:        "task",
		Agent:       "claude",
		Priority:    prio,
		Title:       title,
		Description: b.String(),
		Hold:        hold,
		template:    true,
	}, nil
}

// retroHoldUntil is when the retrospective task of a skip decided by dec may
// start: the quota's reset, or, when no reading said when that is, as long as
// the window can last (five hours) or, for the week's, quotaSkipAuditHold, the
// bound prHeadQuotaSkipped also uses (c9541). An unheld task would run on the
// quota the skip saved. Zero when the decision is not low.
func retroHoldUntil(dec quota.ExhaustionDecision, now time.Time) time.Time {
	switch {
	case !dec.Low:
		return time.Time{}
	case dec.ResetAt.After(now):
		return dec.ResetAt
	case !dec.ResetAt.IsZero():
		// Reset already past: nothing to wait for.
		return time.Time{}
	case dec.Window == "five_hour":
		return now.Add(5 * time.Hour)
	}
	return now.Add(quotaSkipAuditHold)
}

// relateRetroTask records that the retrospective task follows the task whose
// round was skipped, in the skip's transaction. An original that is gone or
// out of the owner's sight is left unrelated.
func (s *Service) relateRetroTask(ctx context.Context, t *tx, actor *Actor, retroKey, origKey string) error {
	if retroKey == "" || origKey == "" || strings.EqualFold(retroKey, origKey) {
		return nil
	}
	retro, _, err := s.getIssueFor(ctx, t, actor, retroKey, RoleEditor, false)
	if err != nil {
		return err
	}
	orig, _, err := s.getIssueFor(ctx, t, actor, origKey, RoleViewer, false)
	if missingOrDenied(err) {
		s.log.WarnContext(ctx, "review quota skip: original task gone; retro task left unrelated", "retro", retroKey, "orig", origKey)
		return nil
	} else if err != nil {
		return err
	}
	_, err = s.relate(ctx, t, actor, retro, orig, "follows", "", nil)
	return err
}

// retroRoundMarker tags a retrospective review task with the review round it
// was filed for.
func retroRoundMarker(roundID int64) string {
	return fmt.Sprintf("<!-- wp-quota-skip-round:%d -->", roundID)
}

// linkQuotaSkipPR records the newly opened PR on any review_quota_events row
// for roundID and notes the PR reference in a comment on the retrospective
// adversarial review task (without attaching a pull external_link, which would
// cause default PR automations to move or close the retro task before quota
// resets).
func (s *Service) linkQuotaSkipPR(ctx context.Context, actor *Actor, roundID int64, pr *PRDetail) {
	if roundID == 0 || pr == nil || pr.ID == 0 {
		return
	}
	var retroID int64
	var userID int64
	err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(retro_issue_id, 0), user_id FROM review_quota_events
		WHERE round_id = ? ORDER BY strategy = ? DESC, id DESC LIMIT 1`, roundID, QuotaStrategySkipped).Scan(&retroID, &userID)
	if err != nil {
		return
	}
	newlyLinked := false
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE review_quota_events
			SET pr_id = ?, head_sha = CASE WHEN head_sha = '' THEN ? ELSE head_sha END
			WHERE round_id = ? AND pr_id IS NULL`, pr.ID, pr.HeadSHA, roundID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			newlyLinked = true
		}
		if !newlyLinked && pr.HeadSHA != "" {
			if _, err := t.ExecContext(ctx, `UPDATE review_quota_events SET head_sha = ? WHERE round_id = ? AND head_sha = ''`, pr.HeadSHA, roundID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "review quota skip: link opened PR to telemetry", "round", roundID, "pr", pr.ID, "err", err)
		return
	}
	if !newlyLinked || retroID == 0 || pr.URL == "" {
		return
	}
	retroKey := s.issueKeyByID(ctx, retroID)
	if retroKey == "" {
		return
	}
	commentActor := actor
	if owner, uerr := s.userByID(ctx, s.db.R, userID); uerr == nil {
		commentActor = &Actor{
			User:      owner,
			TextAgent: "waypoint",
			Permissions: kernel.PermissionSet{
				kernel.PermIssuesRead:    true,
				kernel.PermIssuesComment: true,
			},
		}
	}
	note := fmt.Sprintf("Pull request opened for retrospective review: `%s#%d` (%s).", pr.Repo, pr.Number, pr.URL)
	if _, cerr := s.AddComment(ctx, commentActor, retroKey, note); cerr != nil {
		s.log.WarnContext(ctx, "review quota skip: comment PR on retro task", "retro", retroKey, "pr", pr.URL, "err", cerr)
	}
}

// roundQuotaSkipInfo returns whether roundID was skipped for low Claude quota,
// the key of the retrospective review task created for it (if any), and its
// trigger source. A failed read is an error, never "not skipped": the ship
// would arm auto-merge on an unreviewed pull request.
func (s *Service) roundQuotaSkipInfo(ctx context.Context, roundID int64) (skipped bool, retroKey, trigger string, err error) {
	if roundID == 0 {
		return false, "", "", nil
	}
	var retroID sql.NullInt64
	err = s.db.R.QueryRowContext(ctx, `SELECT retro_issue_id, trigger_source FROM review_quota_events
		WHERE round_id = ? AND strategy = ?`, roundID, QuotaStrategySkipped).Scan(&retroID, &trigger)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", "", nil
	}
	if err != nil {
		return false, "", "", fmt.Errorf("read whether the review was skipped for low quota: %w", err)
	}
	if retroID.Valid && retroID.Int64 != 0 {
		retroKey = s.issueKeyByID(ctx, retroID.Int64)
	}
	return true, retroKey, trigger, nil
}

// prHeadQuotaSkipped reports whether pr's current head was intentionally
// skipped under WP-1081 while Claude quota has not yet reset, so opening the PR
// does not immediately trigger another PR audit (potentially spending Claude
// quota) before the reset. A skip whose reset time was not known holds the
// audit back for quotaSkipAuditHold at most.
func (s *Service) prHeadQuotaSkipped(ctx context.Context, pr *PullRequest) (bool, error) {
	if pr == nil || pr.HeadSHA == "" {
		return false, nil
	}
	now := s.nowMS()
	var found bool
	err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM review_quota_events
		WHERE strategy = ?
			AND coalesce(reset_at, created_at + ?) > ?
			AND (head_sha = '' OR lower(head_sha) = lower(?))
			AND (pr_id = ? OR (repo = ? COLLATE NOCASE AND branch = ? AND created_at >= ?))
	)`, QuotaStrategySkipped, quotaSkipAuditHold.Milliseconds(), now, pr.HeadSHA,
		pr.ID, pr.Repo, pr.HeadRef, now-quotaSkipAuditHold.Milliseconds()).Scan(&found)
	return found, err
}

// quotaSkipAuditHold bounds how long a low-quota skip holds back the PR audit
// of its head when the quota's reset time is unknown, and how far back a skip
// recorded before its PR existed is matched by repository and branch.
const quotaSkipAuditHold = 24 * time.Hour

type quotaReviewEventIn struct {
	projectID        int64
	issueID          int64
	roundID          int64
	prID             int64
	retroIssueID     int64
	sessionID        int64
	userID           int64
	repo             string
	branch           string
	headSHA          string
	stakesTier       string
	strategy         string
	triggerSource    string
	reason           string
	openllmsErr      string
	dec              quota.ExhaustionDecision
	meter            *AutopilotMeter
	exhaustedMidTurn bool
	exhaustedAt      int64
	exhaustedDetail  string
	resetAt          int64
	createdAt        int64
}

func (s *Service) recordQuotaReviewEvent(ctx context.Context, in quotaReviewEventIn) error {
	if in.userID == 0 {
		return nil
	}
	if in.createdAt == 0 {
		in.createdAt = s.nowMS()
	}
	resetAt := in.resetAt
	if resetAt == 0 && !in.dec.ResetAt.IsZero() {
		resetAt = in.dec.ResetAt.UnixMilli()
	}
	var fivePct, weekPct, weekEven any
	var fiveResets, weekResets any
	if in.meter != nil {
		fivePct = nullFloatPtr(in.meter.FiveHour)
		fiveResets = nullTimePtrMS(in.meter.FiveResetsAt)
		weekPct = nullFloatPtr(in.meter.WeekPercent)
		weekEven = nullFloatPtr(in.meter.WeekEven)
		weekResets = nullTimePtrMS(in.meter.WeekResetsAt)
	}
	return s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO review_quota_events(
				project_id, issue_id, round_id, pr_id, retro_issue_id, session_id, user_id,
				repo, branch, head_sha, stakes_tier, strategy, trigger_source, reason, openllms_error,
				quota_window, five_hour_pct, five_hour_resets, week_pct, week_even_pct, week_resets,
				reset_at, exhausted_mid_turn, exhausted_at, exhausted_detail, created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			nullZero(in.projectID), nullZero(in.issueID), nullZero(in.roundID), nullZero(in.prID), nullZero(in.retroIssueID),
			nullZero(in.sessionID), in.userID,
			in.repo, in.branch, in.headSHA, in.stakesTier, in.strategy, in.triggerSource,
			clipText(in.reason, 500), clipText(in.openllmsErr, 500),
			in.dec.Window, fivePct, fiveResets, weekPct, weekEven, weekResets,
			nullZero(resetAt), boolInt(in.exhaustedMidTurn), nullZero(in.exhaustedAt), clipText(in.exhaustedDetail, 500), in.createdAt)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 && in.exhaustedMidTurn {
			t.emit(&Event{
				Kind:      EvQuotaExhaustedMidTurn,
				ProjectID: in.projectID,
				IssueID:   in.issueID,
				UserID:    in.userID,
				New:       in.triggerSource,
				Data: map[string]any{
					"round_id":   in.roundID,
					"pr_id":      in.prID,
					"session_id": in.sessionID,
					"reset_at":   resetAt,
					"detail":     clipText(in.exhaustedDetail, 200),
				},
			})
		}
		return nil
	})
}

const quotaResetDedupeWindowMS = int64(time.Hour / time.Millisecond)

// recordMidTurnQuotaExhaustion records a mid-turn Claude quota exhaustion event
// (WP-1081) where the low-quota skip strategy was not employed, so post-reset
// token usage and review/comment efficacy can be tracked. Deduplicates repeated
// readings before reading the meter and again atomically inside the write
// transaction.
func (s *Service) recordMidTurnQuotaExhaustion(ctx context.Context, userID, projectID, issueID, roundID, prID, sessionID int64, repo, branch, headSHA, trigger, window, detail string, resetAt int64) {
	s.recordMidTurnQuotaExhaustionAt(ctx, userID, projectID, issueID, roundID, prID, sessionID, repo, branch, headSHA, trigger, window, detail, resetAt, s.nowMS())
}

func (s *Service) recordMidTurnQuotaExhaustionAt(ctx context.Context, userID, projectID, issueID, roundID, prID, sessionID int64, repo, branch, headSHA, trigger, window, detail string, resetAt, at int64) {
	if userID == 0 {
		return
	}
	now := at
	if now == 0 {
		now = s.nowMS()
	}

	// Fast-path dedupe before computing autopilotMeter.
	if s.midTurnExhaustionExists(ctx, s.db.R, userID, roundID, prID, sessionID, trigger, resetAt, now) {
		return
	}

	meter, err := s.autopilotMeter(ctx, userID)
	if err != nil {
		s.log.WarnContext(ctx, "quota exhaustion: read meter", "user", userID, "err", err)
		meter = &AutopilotMeter{}
	}
	if resetAt == 0 {
		if meter.FiveResetsAt != nil && meter.FiveResetsAt.UnixMilli() > now && meter.FiveHour != nil && *meter.FiveHour >= quota.ExhaustedPct {
			resetAt = meter.FiveResetsAt.UnixMilli()
			if window == "" {
				window = "five_hour"
			}
		}
		if meter.WeekResetsAt != nil && meter.WeekResetsAt.UnixMilli() > now && meter.WeekPercent != nil && *meter.WeekPercent >= quota.ExhaustedPct {
			if meter.WeekResetsAt.UnixMilli() > resetAt {
				resetAt = meter.WeekResetsAt.UnixMilli()
			}
			switch window {
			case "five_hour":
				window = "both"
			case "":
				window = "seven_day"
			}
		}
	}
	if projectID == 0 && issueID != 0 {
		_ = s.db.R.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE id = ?`, issueID).Scan(&projectID)
	}
	if projectID == 0 && prID != 0 {
		_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(project_id, 0) FROM pull_requests WHERE id = ?`, prID).Scan(&projectID)
		if projectID == 0 {
			var fID int64
			var rName string
			if s.db.R.QueryRowContext(ctx, `SELECT forge_id, repo FROM pull_requests WHERE id = ?`, prID).Scan(&fID, &rName) == nil {
				pid, perr := s.attachedProject(ctx, s.db.R, fID, rName)
				if perr != nil {
					s.log.WarnContext(ctx, "quota exhaustion: read attached project for PR", "pr", prID, "err", perr)
				} else {
					projectID = pid
				}
			}
		}
	}

	stakesTier := s.storedRoundTier(ctx, roundID)
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		// If a not_employed_repo_off row already exists for this round, update
		// it atomically with the mid-turn exhaustion details (emitting only on
		// the 0 -> 1 transition).
		if roundID != 0 {
			var existingID int64
			if t.QueryRowContext(ctx, `SELECT id FROM review_quota_events WHERE round_id = ? AND strategy = ? LIMIT 1`,
				roundID, QuotaStrategyNotEmployed).Scan(&existingID) == nil && existingID != 0 {
				res, err := t.ExecContext(ctx, `UPDATE review_quota_events
					SET exhausted_mid_turn = 1, exhausted_at = coalesce(exhausted_at, ?),
						exhausted_detail = CASE WHEN exhausted_detail = '' THEN ? ELSE exhausted_detail END,
						reset_at = coalesce(reset_at, ?)
					WHERE id = ? AND exhausted_mid_turn = 0`, now, clipText(detail, 500), nullZero(resetAt), existingID)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					t.emit(&Event{
						Kind:      EvQuotaExhaustedMidTurn,
						ProjectID: projectID,
						IssueID:   issueID,
						UserID:    userID,
						New:       trigger,
						Data:      map[string]any{"round_id": roundID, "pr_id": prID, "session_id": sessionID, "reset_at": resetAt},
					})
				}
				return nil
			}
		}
		if s.midTurnExhaustionExists(ctx, t, userID, roundID, prID, sessionID, trigger, resetAt, now) {
			return nil
		}
		res, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO review_quota_events(
				project_id, issue_id, round_id, pr_id, retro_issue_id, session_id, user_id,
				repo, branch, head_sha, stakes_tier, strategy, trigger_source, reason, openllms_error,
				quota_window, five_hour_pct, five_hour_resets, week_pct, week_even_pct, week_resets,
				reset_at, exhausted_mid_turn, exhausted_at, exhausted_detail, created_at)
			VALUES (?,?,?,?,NULL,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			nullZero(projectID), nullZero(issueID), nullZero(roundID), nullZero(prID),
			nullZero(sessionID), userID,
			repo, branch, headSHA, stakesTier, QuotaStrategyMidTurnExhausted, trigger,
			clipText(detail, 500), "",
			window, nullFloatPtr(meter.FiveHour), nullTimePtrMS(meter.FiveResetsAt),
			nullFloatPtr(meter.WeekPercent), nullFloatPtr(meter.WeekEven), nullTimePtrMS(meter.WeekResetsAt),
			nullZero(resetAt), 1, now, clipText(detail, 500), now)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			t.emit(&Event{
				Kind:      EvQuotaExhaustedMidTurn,
				ProjectID: projectID,
				IssueID:   issueID,
				UserID:    userID,
				New:       trigger,
				Data: map[string]any{
					"round_id":   roundID,
					"pr_id":      prID,
					"session_id": sessionID,
					"reset_at":   resetAt,
					"detail":     clipText(detail, 200),
				},
			})
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "quota exhaustion: record mid-turn event", "user", userID, "trigger", trigger, "err", err)
	}
}

func (s *Service) midTurnExhaustionExists(ctx context.Context, q queryer, userID, roundID, prID, sessionID int64, trigger string, resetAt, now int64) bool {
	var exists int
	if roundID != 0 {
		if q.QueryRowContext(ctx, `SELECT count(*) FROM review_quota_events
			WHERE round_id = ? AND (strategy = ? OR (strategy = ? AND exhausted_mid_turn = 1))`,
			roundID, QuotaStrategyMidTurnExhausted, QuotaStrategyNotEmployed).Scan(&exists) == nil && exists > 0 {
			return true
		}
		return false
	}
	if q.QueryRowContext(ctx, `SELECT count(*) FROM review_quota_events
		WHERE user_id = ? AND strategy = ? AND trigger_source = ?
			AND coalesce(session_id, 0) = ? AND coalesce(pr_id, 0) = ?
			AND (
				(? != 0 AND reset_at IS NOT NULL AND abs(reset_at - ?) <= ?)
				OR (? = 0 AND created_at > ?)
			)`,
		userID, QuotaStrategyMidTurnExhausted, trigger, sessionID, prID,
		resetAt, resetAt, quotaResetDedupeWindowMS, resetAt, now-quotaResetDedupeWindowMS).Scan(&exists) == nil && exists > 0 {
		return true
	}
	return false
}

// noteSessionMidTurnQuotaExhaustion checks if a status-line quota sample at
// >= ExhaustedPct occurred while a Claude session was actively working
// mid-turn (or running a review round), and records the exhaustion event.
func (s *Service) noteSessionMidTurnQuotaExhaustion(ctx context.Context, uid int64, span string, pct float64, resetsAt, at int64, machine, cliSession string) {
	if pct < quota.ExhaustedPct || cliSession == "" {
		return
	}
	var sessID int64
	var projectID, issueID sql.NullInt64
	var cli, state, repo, branch string
	err := s.db.R.QueryRowContext(ctx, `SELECT id, coalesce(cli, ''), state, project_id, issue_id, repo, branch
		FROM agent_sessions WHERE user_id = ? AND machine = ? AND cli_id = ? AND ended_at IS NULL ORDER BY id DESC LIMIT 1`,
		uid, machine, cliSession).Scan(&sessID, &cli, &state, &projectID, &issueID, &repo, &branch)
	if err != nil {
		return
	}
	if cli != "" && cli != "claude" {
		return
	}
	var roundID int64
	_ = s.db.R.QueryRowContext(ctx, `SELECT id FROM work_log WHERE session_id = ? AND kind = 'review' AND state = 'running' ORDER BY id DESC LIMIT 1`, sessID).Scan(&roundID)
	if state != SessionWorking && roundID == 0 {
		return
	}
	detail := fmt.Sprintf("Claude %s quota reached %.0f%% mid-turn during active session", span, pct)
	if roundID != 0 {
		detail = fmt.Sprintf("Claude %s quota reached %.0f%% mid-turn during adversarial review round #%d", span, pct, roundID)
	}
	s.recordMidTurnQuotaExhaustionAt(ctx, uid, projectID.Int64, issueID.Int64, roundID, 0, sessID, repo, branch, "", QuotaTriggerSessionTurn, span, detail, resetsAt, at)
}

func (s *Service) storedRoundTier(ctx context.Context, roundID int64) string {
	if roundID == 0 {
		return ""
	}
	var tier string
	_ = s.db.R.QueryRowContext(ctx, `SELECT tier FROM review_stakes WHERE round_id = ?`, roundID).Scan(&tier)
	return tier
}

func (s *Service) issueKeyByID(ctx context.Context, id int64) string {
	if id == 0 {
		return ""
	}
	var key string
	_ = s.db.R.QueryRowContext(ctx, `SELECT p.key || '-' || i.number FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.id = ?`, id).Scan(&key)
	return key
}

func quotaSkipTriggerPhrase(trigger string) string {
	switch trigger {
	case QuotaTriggerOpenLLMsTimeout:
		return "the OpenLLMs audit timed out"
	case QuotaTriggerOpenLLMsRefused:
		return "no other competent model could audit the change"
	case QuotaTriggerOpenLLMsEmpty:
		return "the audit returned no reviewable diff"
	case QuotaTriggerReviewAudit:
		return "the pre-PR reviewer could not complete"
	case QuotaTriggerSessionHeld:
		return "a usage limit held the session"
	default:
		return "no other competent model could complete the review"
	}
}

func quotaSkipRoundBody(trigger, openllmsErr string, dec quota.ExhaustionDecision, retroKey string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Skipped Claude fallback adversarial review because %s after %s", dec.Reason, quotaSkipTriggerPhrase(trigger))
	if openllmsErr != "" {
		fmt.Fprintf(&b, " (%s)", clipText(openllmsErr, 200))
	}
	b.WriteByte('.')
	if retroKey != "" {
		fmt.Fprintf(&b, " Queued retrospective adversarial review task %s", retroKey)
		if !dec.ResetAt.IsZero() {
			fmt.Fprintf(&b, " (held until quota resets at %s)", dec.ResetAt.UTC().Format("2006-01-02 15:04 UTC"))
		}
		b.WriteString(".")
	}
	return b.String()
}

func prIDOf(pr *PullRequest) int64 {
	if pr == nil {
		return 0
	}
	return pr.ID
}

func nullZero(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func nullFloatPtr(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullTimePtrMS(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

// prMatchesDeferredFollowup reports whether a pull request on the same
// (repo, branch) actually supersedes a deferred "Resume review and ship:"
// follow-up. Open/draft PRs match unless the deferral was created against that
// exact already-open PR; merged PRs match ONLY if they match eventPRID, match
// headSHA, or were updated/merged at or after the deferral was created, so an
// old merged PR on a reused branch name never closes a newer deferral as Done
// (Audit 7213.2).
func prMatchesDeferredFollowup(prID int64, prState, prHeadSHA string, prUpdatedMS, eventPRID int64, eventHeadSHA string, eventCreatedMS int64) bool {
	if prID == 0 {
		return false
	}
	if prState == "merged" {
		if eventPRID != 0 && eventPRID == prID {
			return true
		}
		if eventHeadSHA != "" && prHeadSHA != "" && sameSHA(prHeadSHA, eventHeadSHA) {
			return true
		}
		return eventCreatedMS > 0 && prUpdatedMS >= eventCreatedMS
	}
	return eventPRID == 0 || eventPRID != prID
}

// reconcileQuotaFollowupsOnPR closes and links any open WP-2393 "Resume review
// and ship" follow-up tasks when a pull request opens or merges on the same
// (repo, branch) so duplicate follow-ups never stay stranded in To Do (WP-2999).
func (s *Service) reconcileQuotaFollowupsOnPR(ctx context.Context, prID int64) int {
	if prID == 0 {
		return 0
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || pr == nil || pr.Outside || pr.HeadRef == "" {
		return 0
	}
	if pr.State != "open" && pr.State != "draft" && pr.State != "merged" {
		return 0
	}
	return s.reconcileQuotaFollowupsForBranch(ctx, pr)
}

func (s *Service) reconcileQuotaFollowupsForBranch(ctx context.Context, pr *PullRequest) int {
	if pr == nil || pr.Repo == "" || pr.HeadRef == "" {
		return 0
	}
	// Only reconcile pre-PR WP-2393 "Resume review and ship:" follow-up tasks;
	// never auto-close post-PR WP-1081 "Retrospective adversarial review:" tasks.
	// For merged PRs, only close follow-ups that actually match this PR (by
	// pr_id, head_sha, or created_at <= pr.UpdatedAt) so an old merged PR on a
	// reused branch name never closes a newer deferral as Done (Audit 7213.2).
	rows, err := s.db.R.QueryContext(ctx, `SELECT i.id, i.project_id, p.key || '-' || i.number,
			coalesce(e.pr_id, 0), coalesce(e.head_sha, ''), coalesce(e.created_at, 0)
		FROM review_quota_events e
		JOIN issues i ON i.id = e.retro_issue_id
		JOIN projects p ON p.id = i.project_id
		JOIN statuses st ON st.id = i.status_id
		WHERE e.retro_issue_id IS NOT NULL
			AND e.id = (SELECT MAX(e2.id) FROM review_quota_events e2 WHERE e2.retro_issue_id = e.retro_issue_id)
			AND i.title LIKE ?
			AND st.category NOT IN (?, ?)
			AND lower(e.repo) = lower(?)
			AND e.branch = ?`,
		quotaFollowupTitlePrefix+"%",
		CatDone, CatCanceled, strings.TrimSpace(pr.Repo), strings.TrimSpace(pr.HeadRef))
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "list quota follow-ups to reconcile on PR", "pr", pr.ID, "repo", pr.Repo, "branch", pr.HeadRef, "err", err)
		}
		return 0
	}
	type item struct {
		issueID   int64
		projectID int64
		key       string
	}
	prUpdatedMS := pr.UpdatedAt.UnixMilli()
	if pr.State == "merged" && pr.MergedAt != nil {
		prUpdatedMS = pr.MergedAt.UnixMilli()
	}
	seen := map[int64]bool{}
	var todo []item
	for rows.Next() {
		var it item
		var eventPRID, eventCreatedMS int64
		var eventHeadSHA string
		if rows.Scan(&it.issueID, &it.projectID, &it.key, &eventPRID, &eventHeadSHA, &eventCreatedMS) == nil {
			if seen[it.issueID] {
				continue
			}
			if !prMatchesDeferredFollowup(pr.ID, pr.State, pr.HeadSHA, prUpdatedMS, eventPRID, eventHeadSHA, eventCreatedMS) {
				continue
			}
			seen[it.issueID] = true
			todo = append(todo, it)
		}
	}
	_ = rows.Close()
	reconciled := 0
	for _, it := range todo {
		doneStatusID, err := s.categoryStatusID(ctx, it.projectID, CatDone)
		if err != nil || doneStatusID == 0 {
			continue
		}
		verb := "opened"
		if pr.State == "merged" {
			verb = "merged"
		}
		body := fmt.Sprintf("Closing deferred quota follow-up automatically: pull request %s#%d (%s) is already %s for branch `%s`.",
			pr.Repo, pr.Number, pr.URL, verb, pr.HeadRef)
		err = s.write(ctx, SystemActor(), func(t *tx) error {
			iss, _, err := s.getIssueFor(ctx, t, SystemActor(), it.key, RoleEditor, false)
			if err != nil {
				return err
			}
			if iss.Status.Category == CatDone || iss.Status.Category == CatCanceled {
				return nil
			}
			doneStatus, err := s.statusByID(ctx, t, doneStatusID)
			if err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `UPDATE review_quota_events SET pr_id = ? WHERE retro_issue_id = ? AND (pr_id IS NULL OR pr_id = 0)`, pr.ID, it.issueID); err != nil {
				return err
			}
			var sets []string
			var args []any
			if err := s.setStatus(ctx, t, iss, doneStatus, &sets, &args); err != nil {
				return err
			}
			sets = append(sets, "hold_at = NULL", "hold_until = NULL", "hold_note = ''", "hold_when = ''", "updated_at = ?")
			args = append(args, s.nowMS(), it.issueID)
			if _, err := t.ExecContext(ctx, `UPDATE issues SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...); err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO comments (issue_id, author_id, body, created_at, updated_at) VALUES (?, NULL, ?, ?, ?)`, it.issueID, body, s.nowMS(), s.nowMS()); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			s.log.WarnContext(ctx, "reconcile quota follow-up on PR", "issue", it.key, "pr", pr.ID, "err", err)
			continue
		}
		reconciled++
	}
	return reconciled
}

func (s *Service) categoryStatusID(ctx context.Context, projectID int64, cat string) (int64, error) {
	var id int64
	err := s.db.R.QueryRowContext(ctx, `SELECT id FROM statuses WHERE project_id = ? AND category = ? ORDER BY position ASC, id ASC LIMIT 1`, projectID, cat).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// onQuotaFollowupPREvent reconciles open deferred "Resume review and ship"
// tasks whenever a pull request is opened, updated, or merged (WP-2999).
func (s *Service) onQuotaFollowupPREvent(ctx context.Context, e *Event) {
	if e == nil {
		return
	}
	if ref := hint[*pullRef](e); ref != nil && ref.repo != "" && ref.number != 0 {
		var prID int64
		if err := s.db.R.QueryRowContext(ctx, `SELECT id FROM pull_requests WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND number = ? LIMIT 1`,
			ref.forgeID, ref.repo, ref.number).Scan(&prID); err == nil && prID != 0 {
			s.reconcileQuotaFollowupsOnPR(ctx, prID)
			return
		}
	}
	if id, ok := e.Data["pr_id"].(int64); ok && id != 0 {
		s.reconcileQuotaFollowupsOnPR(ctx, id)
	} else if id, ok := e.Data["pull_id"].(int64); ok && id != 0 {
		s.reconcileQuotaFollowupsOnPR(ctx, id)
	}
}
