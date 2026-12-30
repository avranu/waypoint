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
	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/core/withdrawassess"
)

// requestWithdrawAssessSchema is registered in schema_strict_test.go (wplint
// schemachain).
var requestWithdrawAssessSchema = withdrawassess.Schema

const withdrawAssessTimeout = 45 * time.Second

// withdrawGateApproval captures the authoritative provenance produced when a
// non-owner agent passes Waypoint's competence + safety/reason gates or
// server-verified objective mootness to withdraw an open request (WP-2858).
type withdrawGateApproval struct {
	moot             *mootProof
	endedAsk         bool
	withdrawerModel  string
	withdrawerEffort string
	strengthLabel    string
	assessorModel    string
	assessorStrength strength.Model
	assessment       string
}

// strongerFiler reports whether cand should replace cur as the filer's
// strongest observed model. Unlike audit finder ranking (where an unrecorded
// audit model implies TierApex unilaterally), session model histories often
// contain "unknown" or unranked observations alongside a known Opus/Fable
// model; unrecorded placeholders must never shadow a known model, and a known
// model beats an unranked model at the same effective tier so version and
// reasoning effort constraints are preserved.
func strongerFiler(cand, cur strength.Model) bool {
	if cand.Known() && cur.Known() {
		v, _ := strength.Compare(cur, cand)
		return v == strength.Weaker
	}
	if cand.Known() {
		return cand.Tier() >= cur.EffectiveFinderTier(strength.Model{})
	}
	if cur.Known() {
		if strength.IsUnrecorded(cand.Name) {
			return false
		}
		return cand.EffectiveFinderTier(strength.Model{}) > cur.Tier()
	}
	if strength.IsUnrecorded(cand.Name) && !strength.IsUnrecorded(cur.Name) {
		return false
	}
	return cand.EffectiveFinderTier(strength.Model{}) > cur.EffectiveFinderTier(strength.Model{})
}

// effectiveWithdrawalFiler raises the strength bar to at least Flagship+ for
// server-filed waypoint/ requests (even when linked to a lower-tier session),
// while preserving any stronger Flagship-high or Apex session model.
func effectiveWithdrawalFiler(filer strength.Model, isWaypointFiled bool) strength.Model {
	if isWaypointFiled && (!filer.Known() || filer.Tier() < strength.TierFlagship) {
		return strength.Model{}
	}
	return filer
}

// filerStrengthTx resolves the strongest model and reasoning effort recorded
// for the session that filed r (or from r.Agent when sessionless). Stronger
// wins on the filer side so a request cannot be downgraded by a weaker
// sub-observation (matching audit_rejection.go's anti-spoofing asymmetry).
func filerStrengthTx(ctx context.Context, q queryer, r *Request) (strength.Model, error) {
	if r == nil {
		return strength.Model{}, nil
	}
	createdMS := r.CreatedAt.UnixMilli()
	var best strength.Model
	hasModel := false
	bestEffortIdx := -1
	bestEffort := ""

	considerEffort := func(e string) {
		e = strings.ToLower(strings.TrimSpace(e))
		if idx := slices.Index(strength.Efforts, e); idx > bestEffortIdx {
			bestEffortIdx = idx
			bestEffort = e
		}
	}
	considerModel := func(raw string, atMS int64) {
		raw = strings.TrimSpace(raw)
		if raw == "" || strength.IsUnrecorded(raw) {
			return
		}
		if atMS == 0 {
			atMS = createdMS
		}
		cand := resolveStrengthAtQ(ctx, q, strength.Parse(raw, ""), atMS)
		if cand.Effort != "" {
			considerEffort(cand.Effort)
		}
		if !hasModel || strongerFiler(cand, best) {
			best = cand
			hasModel = true
		}
	}

	if r.sessionID.Valid {
		var sessModel string
		var spawnedBy sql.NullInt64
		var sessStarted int64
		err := q.QueryRowContext(ctx, `SELECT model, spawned_by_job, started_at FROM agent_sessions WHERE id = ?`, r.sessionID.Int64).
			Scan(&sessModel, &spawnedBy, &sessStarted)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return strength.Model{}, err
		}
		considerModel(sessModel, sessStarted)
		if spawnedBy.Valid && spawnedBy.Int64 != 0 {
			jm, je, jat, jerr := runnerJobModel(ctx, q, spawnedBy.Int64)
			if jerr != nil {
				return strength.Model{}, jerr
			}
			considerModel(jm, jat)
			considerEffort(je)
		}
		rows, err := q.QueryContext(ctx, `SELECT value, at FROM session_observed WHERE session_id = ? AND kind = 'model' AND value != ''
			UNION ALL
			SELECT model, at FROM session_snapshots WHERE session_id = ? AND model IS NOT NULL AND model != ''`,
			r.sessionID.Int64, r.sessionID.Int64)
		if err != nil {
			return strength.Model{}, err
		}
		for rows.Next() {
			var m string
			var at int64
			if err := rows.Scan(&m, &at); err != nil {
				_ = rows.Close()
				return strength.Model{}, err
			}
			considerModel(m, at)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return strength.Model{}, err
		}
		_ = rows.Close()

		erows, err := q.QueryContext(ctx, `SELECT value FROM session_observed WHERE session_id = ? AND kind = 'effort' AND value != ''
			UNION ALL
			SELECT effort FROM session_snapshots WHERE session_id = ? AND effort IS NOT NULL AND effort != ''`,
			r.sessionID.Int64, r.sessionID.Int64)
		if err != nil {
			return strength.Model{}, err
		}
		for erows.Next() {
			var e string
			if err := erows.Scan(&e); err != nil {
				_ = erows.Close()
				return strength.Model{}, err
			}
			considerEffort(e)
		}
		if err := erows.Err(); err != nil {
			_ = erows.Close()
			return strength.Model{}, err
		}
		_ = erows.Close()
	}

	if !hasModel && r.Agent != "" && !isServerAgent(r.Agent) {
		considerModel(r.Agent, createdMS)
	}
	if bestEffort != "" {
		best.Effort = bestEffort
	}
	return best, nil
}

// checkWithdrawerCompetence enforces Waypoint's model-strength and reasoning-level
// competence gate (WP:R-569, WP-1825, WP-2564, WP-2858 #7947):
//   - Unknown/unranked withdrawers fail closed.
//   - Tier 1 (fast/weak) models cannot unilaterally withdraw another agent's
//     live request.
//   - Server-filed (waypoint/) or unrecorded-model requests require a flagship+
//     model (Tier 3+, e.g. Opus / Gemini Neon / GPT-5+) not running on minimal
//     or low effort.
//   - Ranked filers require strength.Compare(withdrawer, filer) == AtLeast
//     (stronger or equal tier -> newer or equal same-lineage version -> higher
//     or equal reasoning effort); same-tier low/minimal effort cannot override
//     a peer whose effort was unrecorded.
func checkWithdrawerCompetence(withdrawer, filer strength.Model, isWaypointFiled bool) (bool, string, string) {
	if !withdrawer.Known() {
		if withdrawer.Name != "" {
			return false, "", fmt.Sprintf("your session's model (%s) isn't ranked by Waypoint", withdrawer.Name)
		}
		return false, "", "Waypoint doesn't know which model this session runs"
	}
	if withdrawer.Tier() < strength.TierMid {
		return false, "", fmt.Sprintf("%s is below the trusted tier required to withdraw another agent's request", withdrawer)
	}
	lowEffort := withdrawer.Effort == "minimal" || withdrawer.Effort == "low"
	barFiler := effectiveWithdrawalFiler(filer, isWaypointFiled)
	if !barFiler.Known() {
		if withdrawer.Tier() < strength.TierFlagship {
			return false, "", fmt.Sprintf("withdrawing a server-filed or unrecorded-model request requires a flagship model, not %s", withdrawer)
		}
		if lowEffort {
			return false, "", fmt.Sprintf("withdrawing a server-filed or unrecorded-model request requires medium+ reasoning effort, not %s", withdrawer)
		}
		return true, fmt.Sprintf("at_least: %s (flagship)", withdrawer), ""
	}
	v, reason := strength.Compare(withdrawer, barFiler)
	if v == strength.Weaker {
		return false, "", fmt.Sprintf("%s is weaker than the asking model %s (%s)", withdrawer, barFiler, reason)
	}
	if withdrawer.Tier() == barFiler.Tier() {
		if barFiler.Effort == "" && lowEffort {
			return false, "", fmt.Sprintf("%s (low reasoning) cannot override same-tier model %s with unrecorded effort", withdrawer, barFiler)
		}
		if withdrawer.Effort == "" && barFiler.Effort != "" && barFiler.Effort != "minimal" && barFiler.Effort != "low" {
			return false, "", fmt.Sprintf("%s has unrecorded reasoning effort and cannot override same-tier %s", withdrawer, barFiler)
		}
	}
	return true, fmt.Sprintf("at_least: %s >= %s", withdrawer, barFiler), ""
}

// crossFamilyWithdrawAssessChain returns a cross-family LLM chain for assessing
// cross-agent request withdrawals, preferring the configured "review" chain
// and falling back to "task_safety", excluding the withdrawer's own family and
// any non-gateway models that do not meet barFiler's strength bar.
func (s *Service) crossFamilyWithdrawAssessChain(ctx context.Context, withdrawerModel string, barFiler strength.Model) ([]ChainModel, int64, error) {
	gwID := s.gatewayID(ctx)
	for _, task := range []string{"review", "task_safety"} {
		rawChain, err := s.taskChain(ctx, task)
		if err != nil {
			return nil, 0, err
		}
		chain := make([]ChainModel, 0, len(rawChain))
		for _, m := range rawChain {
			isGateway := (gwID != 0 && m.ProviderID == gwID) || m.CLI == GatewayCLI
			if !isGateway && (m.CLI != "" || m.ProviderID == 0) {
				continue
			}
			if sameModelFamily(AgentModel{CLI: m.CLI, Model: m.Model}, withdrawerModel) {
				continue
			}
			if !isGateway && strength.IsFreeModel(m.Model) {
				continue
			}
			parsed := s.resolveStrengthAt(ctx, strength.Parse(m.Model, ""), time.Time{})
			if !isGateway || parsed.Known() {
				if ok, _ := withdrawassess.AssessorMeetsStrength(parsed, barFiler); !ok {
					continue
				}
			}
			chain = append(chain, m)
		}
		if len(chain) > 0 {
			return chain, gwID, nil
		}
	}
	return nil, gwID, nil
}

// assessAgentWithdrawal runs the independent cross-family prose-reason &
// safety assessment gate OUTSIDE any SQLite write transaction (wplint
// writeclosure). Fails closed when the assessor disagrees, is from the same
// family, is too weak, or is unavailable.
func (s *Service) assessAgentWithdrawal(ctx context.Context, actor *Actor, r *Request, reason string, withdrawer, filer strength.Model, strengthLabel string) (withdrawassess.Verdict, strength.Model, error) {
	barFiler := effectiveWithdrawalFiler(filer, isServerAgent(r.Agent))
	filtered, _, err := s.crossFamilyWithdrawAssessChain(ctx, withdrawer.Name, barFiler)
	if err != nil {
		return withdrawassess.Verdict{}, strength.Model{}, fmt.Errorf("cannot verify withdrawal reason (failed to load assessment chain: %s): %w", kernel.Excerpt(err.Error(), 120), ErrForbidden)
	}
	if len(filtered) == 0 {
		return withdrawassess.Verdict{}, strength.Model{}, fmt.Errorf("cannot withdraw %s: no independent cross-family safety/reason assessor is configured (and no server-verified objective mootness predicate holds): %w", r.Code, ErrForbidden)
	}

	ac := withdrawassess.Context{
		Ref:                r.Ref,
		Kind:               r.Kind,
		Title:              r.Title,
		Body:               r.Body,
		FilerAgent:         r.Agent,
		FilerModel:         filer.Name,
		FilerEffort:        filer.Effort,
		WithdrawerAgent:    actor.AgentName(),
		WithdrawerModel:    withdrawer.Name,
		WithdrawerEffort:   withdrawer.Effort,
		StrengthComparison: strengthLabel,
		WithdrawalReason:   reason,
	}
	if cells, _, cerr := loadRequestCellsTx(ctx, s.db.R, r.ID); cerr == nil {
		for _, c := range cells {
			ac.Commands = append(ac.Commands, c.Command)
		}
	}
	for _, f := range r.files {
		ac.Files = append(ac.Files, f.Path)
	}
	for _, q := range r.Questions {
		ac.Questions = append(ac.Questions, q.Question)
	}
	if r.Tool != nil {
		ac.ToolName = r.Tool.Name
		ac.ToolReason = r.Tool.Reason
	}
	if r.EnvRead != nil {
		ac.EnvReadSummary = fmt.Sprintf("environment=%s url=%s", r.EnvRead.Environment, r.EnvRead.URL)
	}
	if r.issueID.Valid {
		var key, stName string
		if err := s.db.R.QueryRowContext(ctx, `SELECT p.key || '-' || i.number, st.name FROM issues i JOIN projects p ON p.id = i.project_id JOIN statuses st ON st.id = i.status_id WHERE i.id = ?`, r.issueID.Int64).
			Scan(&key, &stName); err == nil {
			ac.IssueKey, ac.IssueStatus = key, stName
		}
	}
	// Include advisory safety screen and adversarial review context when present.
	var sVerdict, sFlags, sReason string
	if err := s.db.R.QueryRowContext(ctx, `SELECT verdict, flags, reason FROM request_safety WHERE request_id = ?`, r.ID).
		Scan(&sVerdict, &sFlags, &sReason); err == nil && sVerdict != "" {
		ac.SafetyVerdict = sVerdict
		ac.SafetyReason = sReason
		_ = json.Unmarshal([]byte(sFlags), &ac.SafetyFlags)
	}
	var rvVerdict, rvSummary string
	if err := s.db.R.QueryRowContext(ctx, `SELECT verdict, summary FROM request_reviews WHERE request_id = ?`, r.ID).
		Scan(&rvVerdict, &rvSummary); err == nil && rvVerdict != "" {
		ac.ReviewVerdict = rvVerdict
		ac.ReviewSummary = rvSummary
	}

	prompt := withdrawassess.BuildPrompt(ac)
	barName := strength.VerifierBar(barFiler, strength.Model{}, trustedAuditBar, trustedAuditBar, "gemini-4-neon", arbiterWeakestModelName)
	familyExcludes := rejectionGatewayExclude(withdrawer.Name)
	minTier := verifierMinTier(barFiler, strength.Model{})
	subTierExcludes := subTierGatewayExcludes(minTier, familyExcludes)
	exID := s.gatewayWith(ctx, GatewayExclude)

	// safetyFloor + perRequestExclude: weakest here is a hard floor an
	// assessor must meet to count, and a no_model_at_bar answer under these
	// per-request excludes must not park the shared gateway route (WP-3014).
	baseCtx := withGatewayRouting(aiContext(ctx, "request_withdraw_assess"), &gatewayRouting{
		prefix:            fmt.Sprintf("wp-req-withdraw-%d", r.ID),
		paid:              "allowed",
		weakest:           barName,
		safetyFloor:       true,
		perRequestExclude: true,
	})

	activeChain := slices.Clone(filtered)
	var retryExcludes []string
	var seenRejectedModels []string
	var lastRejectWhy string

	for attempt := 0; attempt < maxQualifyAssessorAttempts && len(activeChain) > 0; attempt++ {
		callCtx := withGatewayExclude(baseCtx, orderedGatewayExcludes(familyExcludes, retryExcludes, subTierExcludes))
		var ans withdrawassess.Answer
		used, end, attempts, err := s.runChainAt(callCtx, activeChain, withdrawassess.SystemPrompt, prompt, requestWithdrawAssessSchema, &ans, withdrawAssessTimeout)
		if err != nil {
			if lastRejectWhy != "" {
				return withdrawassess.Verdict{}, strength.Model{}, fmt.Errorf("cannot verify withdrawal of %s: %s (retry unavailable: %s): %w", r.Code, lastRejectWhy, kernel.Excerpt(err.Error(), 120), ErrForbidden)
			}
			return withdrawassess.Verdict{}, strength.Model{}, fmt.Errorf("cannot verify withdrawal of %s (assessment unavailable: %s): %w", r.Code, kernel.Excerpt(err.Error(), 160), ErrForbidden)
		}
		var rejectWhy string
		var familyViolation bool
		var assessorStrength strength.Model
		if sameModelFamily(AgentModel{CLI: used.CLI, Model: used.Model}, withdrawer.Name) {
			familyViolation = true
			rejectWhy = fmt.Sprintf("assessor answered from the withdrawing agent's own model family (%s)", used.Model)
		} else {
			assessorStrength = s.resolveStrengthAt(ctx, strength.Parse(used.Model, ""), time.Time{})
			if ok, why := withdrawassess.AssessorMeetsStrength(assessorStrength, barFiler); !ok {
				rejectWhy = why
			}
		}
		if rejectWhy == "" {
			verdict := ans.Settle(used.Model)
			if !verdict.Approved {
				return verdict, assessorStrength, fmt.Errorf("withdrawal of %s rejected by safety/reason assessor (%s): %s: %w", r.Code, used.Model, verdict.Assessment, ErrForbidden)
			}
			s.log.InfoContext(ctx, "cross-agent request withdrawal approved by assessor",
				"request", r.Ref, "kind", r.Kind, "withdrawer", withdrawer.String(), "filer", filer.String(), "assessor", used.Model)
			return verdict, assessorStrength, nil
		}

		lastRejectWhy = rejectWhy
		normUsed := strings.ToLower(strings.TrimSpace(used.Model))
		alreadyExcluded := slices.ContainsFunc(gatewayExcludeOf(callCtx), func(g string) bool {
			return gatewayGlobMatch(g, used.Model)
		})
		if exID != 0 && used.ProviderID == exID && normUsed != "" && !alreadyExcluded && !slices.Contains(seenRejectedModels, normUsed) {
			seenRejectedModels = append(seenRejectedModels, normUsed)
			for _, ex := range underBarRetryExcludes(used.Model, assessorStrength, barFiler, minTier, familyViolation) {
				if !slices.Contains(retryExcludes, ex) {
					retryExcludes = append(retryExcludes, ex)
				}
			}
			s.log.InfoContext(ctx, "cross-agent withdrawal assessor failed eligibility check; excluding and retrying",
				"request", r.Ref, "model", used.Model, "why", rejectWhy)
			continue
		}
		from := end - 1
		if len(attempts) > 0 {
			from = attempts[len(attempts)-1].chainFrom
		}
		activeChain = pruneWeakChainSpan(activeChain, from, end, used)
	}
	return withdrawassess.Verdict{}, strength.Model{}, fmt.Errorf("cannot verify withdrawal of %s: %s: %w", r.Code, kernel.FirstNonEmpty(lastRejectWhy, "no qualifying cross-family assessor model answered"), ErrForbidden)
}

// verifyWithdrawalAssessorInvariant re-checks cross-family independence and
// assessor strength against the latest withdrawer and filer models inside the
// write transaction (preventing TOCTOU while the LLM assessment was in flight).
func verifyWithdrawalAssessorInvariant(assessorModel string, assessorStrength, withdrawer, filer strength.Model) (bool, string) {
	if assessorModel == "" {
		return false, "missing independent withdrawal assessment"
	}
	if sameModelFamily(AgentModel{Model: assessorModel}, withdrawer.Name) {
		return false, fmt.Sprintf("assessor %s shares model family with withdrawer %s", assessorModel, withdrawer.Name)
	}
	return withdrawassess.AssessorMeetsStrength(assessorStrength, filer)
}
