package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

const (
	// familyAuditKey identifies a multi-model council sibling audit for a review
	// round and canonical model family (WP-2067).
	familyAuditKey      = "review-round:%d:family:%s"
	familyFloorAuditKey = "review-round:%d:family:%s:floor"
	familyKeyLike       = "review-round:%:family:%"
	// crossFamilyCompanionTag identifies the parallel OpenLLMs cross-family
	// companion audit launched alongside an off-Claude Gemini frontier fallback
	// (e.g. Helium/Neon + Muse Ember 1.1 / DeepSeek 1214 / Qwen4 via OpenLLMs;
	// WP-3004).
	crossFamilyCompanionTag = "cross"
	// familyRoundSQL extracts the round ID from review-round:<id>:family:<fam>[:floor].
	familyRoundSQL = `CAST(substr(a.request_key, 14, instr(substr(a.request_key, 14), ':') - 1) AS INTEGER)`
)

// roundFamilyRange returns the inclusive-start, exclusive-end BINARY range
// matching every council sibling audit of roundID ("review-round:<id>:family:*").
// Because code_audits_request_key uses BINARY collation, a half-open range
// (`request_key >= ? AND request_key < ?`) seeks the index instead of forcing
// a full table SCAN like `request_key LIKE ?` (WP-2874).
func roundFamilyRange(roundID int64) (lo, hi string) {
	n := strconv.FormatInt(roundID, 10)
	return "review-round:" + n + ":family:", "review-round:" + n + ":family;"
}

const (
	launchedCouncilFamiliesSQL       = `SELECT request_key FROM code_audits WHERE request_key >= ? AND request_key < ? AND status NOT IN (?, ?)`
	promoteFinishedCouncilSiblingSQL = `SELECT id, request_key, status FROM code_audits WHERE request_key >= ? AND request_key < ? ORDER BY id`
	settleCouncilSiblingsSQL         = `SELECT id, request_key, status, model FROM code_audits WHERE request_key >= ? AND request_key < ? ORDER BY id`
)

// isFamilyAuditKey reports whether key is a multi-model council sibling key
// (review-round:<id>:family:<fam> or review-round:<id>:family:<fam>:floor).
func isFamilyAuditKey(key string) bool {
	return roundFamilyOfKey(key) != ""
}

// roundFamilyOfKey extracts the canonical family name from a council sibling
// request key, or "" if key is not a council sibling key.
func roundFamilyOfKey(key string) string {
	rest, ok := strings.CutPrefix(key, "review-round:")
	if !ok {
		return ""
	}
	num, kind, ok := strings.Cut(rest, ":")
	if !ok {
		return ""
	}
	if round, err := strconv.ParseInt(num, 10, 64); err != nil || round <= 0 {
		return ""
	}
	famRest, ok := strings.CutPrefix(kind, "family:")
	if !ok || famRest == "" {
		return ""
	}
	fam, extra, hasExtra := strings.Cut(famRest, ":")
	if fam == "" {
		return ""
	}
	if hasExtra && extra != "floor" {
		return ""
	}
	return strings.ToLower(fam)
}

// councilSettleGrace is the bounded grace window granted after a round's
// primary audit finishes so a late-finishing primary (e.g. >1h after request)
// never immediately cancels already-running siblings or drops deferred
// families before they can finish (Audit #2459.9, #2479.3).
const councilSettleGrace = 15 * time.Minute

// councilPatience returns the deadline up to which multi-model council siblings
// are launched, relaunched, and waited on. Anchoring to max(reviewCreatedAt,
// roundAuditAt) keeps initial launch, relaunch, and settlement consistent even
// when a round sat paused before its primary audit actually started (WP-2067,
// Audit #2459.9).
func councilPatience(reviewCreatedAt, roundAuditAt int64) int64 {
	return max(reviewCreatedAt, roundAuditAt) + reviewAuditPatience.Milliseconds()
}

// councilSettlePatience extends councilPatience with a bounded post-primary
// grace window so a primary that ran past an hour still lets active or
// deferred council siblings finish instead of cancelling them at once
// (Audit #2479.3).
func councilSettlePatience(reviewCreatedAt, roundAuditAt, primaryFinishedAt int64) int64 {
	p := councilPatience(reviewCreatedAt, roundAuditAt)
	if primaryFinishedAt > 0 {
		if grace := primaryFinishedAt + councilSettleGrace.Milliseconds(); grace > p {
			return grace
		}
	}
	return p
}

// launchedCouncilFamilies returns the distinct canonical family names of
// non-failed, non-cancelled council sibling audits already created for roundID.
// Used by advanceAudit when a primary audit falls back from Cursor to untargeted
// gateway/audit so it excludes families already covered by siblings (Audit #2459.8).
func (s *Service) launchedCouncilFamilies(ctx context.Context, roundID int64) []string {
	famLo, famHi := roundFamilyRange(roundID)
	rows, err := s.db.R.QueryContext(ctx, launchedCouncilFamiliesSQL,
		famLo, famHi, AuditCancelled, AuditFailed)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var fams []string
	for rows.Next() {
		var key string
		if rows.Scan(&key) == nil {
			if fam := roundFamilyOfKey(key); fam != "" && !slices.Contains(fams, fam) {
				fams = append(fams, fam)
			}
		}
	}
	return fams
}

// roundIndexInRun returns the 1-based effective review round index for this
// run/issue, excluding skipped, interrupted, and failed rounds so a restarted
// or post-triage-skip round still receives its first-round council (Audit #2459.5).
func (s *Service) roundIndexInRun(ctx context.Context, review *roundRow) int {
	if review == nil {
		return 1
	}
	var n int
	var err error
	if review.runID.Valid {
		err = s.db.R.QueryRowContext(ctx,
			`SELECT count(*) FROM work_log WHERE kind = 'review' AND run_id = ? AND id <= ? AND (id = ? OR state NOT IN (?, ?, ?))`,
			review.runID.Int64, review.id, review.id, RoundSkipped, RoundInterrupted, RoundFailed).Scan(&n)
	} else {
		err = s.db.R.QueryRowContext(ctx,
			`SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ? AND run_id IS NULL AND id <= ? AND (id = ? OR state NOT IN (?, ?, ?))`,
			review.issueID, review.id, review.id, RoundSkipped, RoundInterrupted, RoundFailed).Scan(&n)
	}
	if err != nil || n <= 0 {
		return 1
	}
	return n
}

// councilConfigFor resolves the effective MultiModel and Aggregator settings
// for (userID, projectID, repo), logging any lookup failure (Audit #2493.13).
func (s *Service) councilConfigFor(ctx context.Context, userID, projectID int64, repo string) (pipeline.MultiModelConfig, pipeline.AggregatorConfig, bool) {
	if s.pipelines == nil || projectID <= 0 {
		return pipeline.MultiModelConfig{}, pipeline.AggregatorConfig{}, false
	}
	resolved, err := s.pipelines.Resolve(ctx, userID, projectID, repo)
	if err != nil {
		s.log.WarnContext(ctx, "multi-model council: resolve pipeline config", "user", userID, "project", projectID, "repo", repo, "err", err)
		return pipeline.MultiModelConfig{}, pipeline.AggregatorConfig{}, false
	}
	if resolved == nil {
		return pipeline.MultiModelConfig{}, pipeline.AggregatorConfig{}, false
	}
	return resolved.Effective.MultiModel, resolved.Effective.Aggregator, true
}

// chainHasOnlineRunner reports whether at least one slot in chain can be taken
// by an online runner of ownerID (or uses the gateway). Prevents queueing
// non-gateway siblings for offline runners that would stall settlement until
// patience (Audit #2493.11).
func (s *Service) chainHasOnlineRunner(ctx context.Context, ownerID int64, chain []AgentModel) bool {
	for _, m := range chain {
		if m.CLI == GatewayCLI {
			return true
		}
		raw, _ := json.Marshal(AgentJob{
			CLI:        m.CLI,
			Model:      m.Model,
			Prompt:     "probe",
			Repo:       "https://example.invalid/probe.git",
			Base:       "main",
			ReadOnly:   true,
			Permission: AgentRead,
		})
		if s.hasOnlineRunner(ctx, ownerID, JobAudit, raw) {
			return true
		}
	}
	return false
}

// primaryChainLandsOnGateway reports whether the first runnable slot of chain
// for ownerID is gateway/audit (either slot 0 itself is gateway/audit, or every
// preceding non-gateway slot has no online runner and will be skipped by
// advanceAudit).
func (s *Service) primaryChainLandsOnGateway(ctx context.Context, ownerID int64, chain []AgentModel) bool {
	for i, m := range chain {
		if m.CLI == GatewayCLI {
			return m.Model == gatewayAuditModel
		}
		if i == len(chain)-1 {
			return false
		}
		raw, _ := json.Marshal(AgentJob{
			CLI:        m.CLI,
			Model:      m.Model,
			Prompt:     "probe",
			Repo:       "https://example.invalid/probe.git",
			Base:       "main",
			ReadOnly:   true,
			Permission: AgentRead,
		})
		if s.hasOnlineRunner(ctx, ownerID, JobAudit, raw) {
			return false
		}
	}
	return false
}

// councilPrimarySettings returns the targetFamily, optional replacement chain
// (when the primary should route through OpenLLMs gateway first for feedback
// ranking or an explicit gateway/<model> family_targets override), and
// noFeedback flag for the primary audit of a council round (WP-2067, Audit
// #2459.8, #2459.10, #2493.10, #2545.7).
//
// Prefers a non-author model family first in configured mm.Families order,
// falling back to the author's own family only if no other gateway-capable
// family is eligible (never excluding the author's family).
func (s *Service) councilPrimarySettings(ctx context.Context, st *stepRow, review *roundRow, repo, authorModel string, chain []AgentModel) (targetFamily string, overrideChain []AgentModel, noFeedback bool) {
	if st == nil || review == nil {
		return "", nil, false
	}
	mm, _, ok := s.councilConfigFor(ctx, st.userID, st.projectID, repo)
	if !ok {
		return "", nil, false
	}
	// The person's report_openllms=false holds on every round, with a council
	// or without (Audit #2544.3).
	noFeedback = !mm.ReportOpenLLMs
	tier, err := s.roundRisk(ctx, review.id)
	if err != nil {
		s.log.WarnContext(ctx, "multi-model council: read round risk for primary", "round", review.id, "err", err)
		return "", nil, noFeedback
	}
	if !mm.ShouldRunMultiModel(tier, s.roundIndexInRun(ctx, review)) {
		return "", nil, noFeedback
	}
	if len(chain) == 0 {
		return "", nil, noFeedback
	}
	_, _, gwWhy := s.gatewayTasksLLM(ctx)
	hasGW := gwWhy == ""
	// Use a gateway-targeted primary whenever the chain already lands on
	// gateway/audit, OR when the built-in default chain is in use with OpenLLMs
	// feedback enabled (so Grok routes gateway-first after OPEN-153 without
	// overriding custom admin audit chains or ClaudeSonnetFirst settings).
	isBuiltIn := slices.Equal(chain, s.builtInAuditChain(ctx))
	if s.primaryChainLandsOnGateway(ctx, st.userID, chain) || (hasGW && mm.ReportOpenLLMs && isBuiltIn) {
		authorFam := modelFamilyOf(authorModel)
		var preferred, authorFallback []string
		for _, fam := range mm.Families {
			f := strings.ToLower(strings.TrimSpace(fam))
			if f == "" {
				continue
			}
			if authorFam != "" && f == authorFam {
				authorFallback = append(authorFallback, f)
			} else {
				preferred = append(preferred, f)
			}
		}
		candidates := append(preferred, authorFallback...)
		for _, f := range candidates {
			fChain, usesGW := s.councilChainForFamily(ctx, f, mm.FamilyTargets[f], mm.ReportOpenLLMs)
			if len(fChain) == 0 || !usesGW {
				continue
			}
			// Skip families currently cooled down on the gateway (Audit #2493.10).
			if s.gatewayAuditWhyFor(ctx, fChain[0].Model, f) != "" {
				continue
			}
			return f, fChain, noFeedback
		}
	}
	return "", nil, noFeedback
}

// councilRunsForRound reports whether a multi-model council should run for a
// review round at stakes tier and 1-based roundIdx. Beyond normal
// MultiModelConfig.ShouldRunMultiModel, an escalated pre-PR loop (WP-2392)
// triggers periodic cross-family council checkpoints (its first escalated
// round, then rounds 4, 8, 12, ... of the loop) when multi-model is enabled
// for this stakes tier, avoiding runaway multi-family spend on every single
// intermediate round. roundIdx counts the run's rounds; the checkpoints go by
// the loop's own (councilCheckpoint), which differs once a run has had
// another loop before this one.
func councilRunsForRound(mm pipeline.MultiModelConfig, tier string, roundIdx int, b *beforePR) bool {
	if mm.ShouldRunMultiModel(tier, roundIdx) {
		return true
	}
	return b != nil && mm.ShouldRunMultiModel(tier, 1) && b.LoopEscalation.councilCheckpoint(roundIdx)
}

// ensureCouncilSiblings launches missing multi-model council sibling audits for
// a review round, relaunches any previously deferred siblings once gateway
// slots open up, and performs one floor-bar retry for an elevated- or
// high-stakes sibling that hit no_model_at_bar (WP-2067, H11, Audit #2459.2).
//
// Returns the names of families still deferred due to gateway concurrency cap,
// or, on a pass let through a quota pause only to skip (quotaSkipOnly), every
// family it would have launched: that pass starts no sibling from any caller,
// and the deferral keeps the council's settlement waiting for them rather than
// settling without them (audit 3960.2, c9416).
func (s *Service) ensureCouncilSiblings(ctx context.Context, st *stepRow, review *roundRow, b *beforePR, primaryID, now int64) (deferred []string) {
	if s.pipelines == nil || st == nil || review == nil || primaryID == 0 {
		return nil
	}
	skipOnly := quotaSkipOnly(ctx)
	var settled sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT council_settled_at FROM work_log WHERE id = ?`, review.id).Scan(&settled); err != nil || settled.Valid {
		return nil
	}

	repo := ""
	var pr *PullRequest
	if b != nil {
		repo = b.Repo
	} else {
		var perr error
		pr, perr = s.roundOpenPR(ctx, review.issueID)
		if perr != nil || pr == nil {
			return nil
		}
		repo = pr.Repo
	}

	mm, _, ok := s.councilConfigFor(ctx, st.userID, st.projectID, repo)
	if !ok {
		return s.ensureOffClaudeCrossFamilyCompanion(ctx, st, review, b, pr, primaryID, pipeline.MultiModelConfig{ReportOpenLLMs: true}, now)
	}
	tier, err := s.roundRisk(ctx, review.id)
	if err != nil {
		s.log.WarnContext(ctx, "multi-model council: read round risk", "round", review.id, "err", err)
		return nil
	}
	roundIdx := s.roundIndexInRun(ctx, review)
	if !councilRunsForRound(mm, tier, roundIdx, b) {
		return s.ensureOffClaudeCrossFamilyCompanion(ctx, st, review, b, pr, primaryID, mm, now)
	}

	var authorModel string
	_ = s.db.R.QueryRowContext(ctx, `SELECT model FROM agent_sessions WHERE id = ?`, st.sessionID).Scan(&authorModel)

	var primaryModel, primaryModels, primaryTargetFamily string
	var primarySlot int
	_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(model, ''), coalesce(models, ''), coalesce(target_family, ''), slot FROM code_audits WHERE id = ?`, primaryID).
		Scan(&primaryModel, &primaryModels, &primaryTargetFamily, &primarySlot)
	primaryFamily := councilPrimaryFamily(primaryTargetFamily, primaryModel, primaryModels, primarySlot)

	stakes, err := s.roundStakes(ctx, review.id)
	if err != nil {
		s.log.WarnContext(ctx, "multi-model council: read round stakes", "round", review.id, "err", err)
		return nil
	}
	_, lim, err := s.autopilotFor(ctx, s.db.R, st.userID, st.projectID)
	if err != nil {
		s.log.WarnContext(ctx, "multi-model council: read autopilot config", "round", review.id, "err", err)
		return nil
	}
	roundCtx := s.roundContext(ctx, review)

	maxGW := mm.MaxConcurrentGateway
	if maxGW <= 0 {
		maxGW = pipeline.DefaultMultiModelMaxConcurrentGateway
	}
	if gwLim := s.gatewayTaskLimit(ctx); maxGW > gwLim {
		maxGW = gwLim
	}
	gwInFlight := s.gatewayInFlightCount(ctx, st.userID)

	// A sibling is beside the round's own audit, never its last resort, so
	// it draws on no paused or near-exhaustion Claude pool (WP-2393).
	gate, _, preferOffClaude := s.preferOffClaudeFor(ctx, st, review, b)
	filterCouncilChain := func(chain []AgentModel) ([]AgentModel, bool) {
		if preferOffClaude {
			chain = withoutClaudeModels(chain)
		} else {
			chain = gate.beside(chain)
		}
		if len(chain) == 0 {
			return nil, false
		}
		return chain, chain[0].CLI == GatewayCLI
	}

	off := false
	for _, rawFam := range mm.Families {
		fam := strings.ToLower(strings.TrimSpace(rawFam))
		// Never exclude the author's own family: primary prefers a different
		// family first, and remaining configured families run in mm.Families
		// order (e.g. grok, gemini, claude, mistral, deepseek — WP-2067).
		if fam == "" || fam == primaryFamily {
			continue
		}

		key := fmt.Sprintf(familyAuditKey, review.id, fam)
		floorKey := fmt.Sprintf(familyFloorAuditKey, review.id, fam)

		var exID int64
		var exStatus, exWeakest, exErr string
		err := s.db.R.QueryRowContext(ctx, `SELECT id, status, coalesce(weakest, ''), coalesce(error, '') FROM code_audits WHERE request_key = ?`, key).
			Scan(&exID, &exStatus, &exWeakest, &exErr)
		if err == nil && exID > 0 {
			// Check whether an elevated- or high-stakes gateway sibling failed
			// for no_model_at_bar and deserves one floor-bar retry (Audit #2459.2).
			lowErr := strings.ToLower(exErr)
			if exStatus == AuditFailed && (tier == StakesElevated || tier == StakesHigh) && exWeakest != "" && !isReviewFloorBar(exWeakest) &&
				(strings.Contains(lowErr, "no model at the bar") || strings.Contains(lowErr, gatewayNoModelAtBar)) {
				var floorID int64
				if s.db.R.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ?`, floorKey).Scan(&floorID) == nil && floorID > 0 {
					continue
				}
				rawChain, _ := s.councilChainForFamily(ctx, fam, mm.FamilyTargets[fam], mm.ReportOpenLLMs)
				chain, usesGW := filterCouncilChain(rawChain)
				if len(chain) == 0 {
					continue
				}
				if usesGW {
					if s.gatewayAuditWhyFor(ctx, chain[0].Model, fam) != "" {
						continue
					}
					if gwInFlight >= maxGW {
						deferred = append(deferred, fam)
						continue
					}
				}
				if skipOnly {
					deferred = append(deferred, fam)
					continue
				}
				in := s.buildCouncilInput(st, b, pr, floorKey, fam, chain, authorModel, reviewFloorBar, lim.reviewText(), roundCtx, !mm.ReportOpenLLMs, &off)
				if _, rerr := s.requestRoundAudit(ctx, review, in); rerr != nil {
					s.log.Info("multi-model council: floor retry unavailable", "round", review.id, "family", fam, "err", rerr)
					continue
				}
				if usesGW {
					gwInFlight++
				}
			}
			continue
		}

		rawChain, _ := s.councilChainForFamily(ctx, fam, mm.FamilyTargets[fam], mm.ReportOpenLLMs)
		chain, usesGW := filterCouncilChain(rawChain)
		if len(chain) == 0 {
			continue
		}
		if usesGW {
			if why := s.gatewayAuditWhyFor(ctx, chain[0].Model, fam); why != "" {
				// If a gateway-first chain (e.g. claude: [gateway/audit, claude/sonnet])
				// has a non-gateway fallback, fall back to it instead of dropping the
				// family during a gateway cooldown (Audit #2493.12).
				if len(chain) > 1 && chain[1].CLI != GatewayCLI {
					chain = chain[1:]
					usesGW = false
				} else {
					s.log.Info("multi-model council: skipping refused gateway family", "round", review.id, "family", fam, "why", why)
					continue
				}
			} else if gwInFlight >= maxGW {
				deferred = append(deferred, fam)
				s.log.Info("multi-model council: deferring gateway family due to concurrency cap", "round", review.id, "family", fam, "in_flight", gwInFlight, "max", maxGW)
				continue
			}
		}
		if !usesGW && !s.chainHasOnlineRunner(ctx, st.userID, chain) {
			s.log.Info("multi-model council: skipping sibling family with no online runner", "round", review.id, "family", fam)
			continue
		}

		bar := ""
		if usesGW {
			bar = stakes.barFor(reviewAuditKey)
		}
		if skipOnly {
			deferred = append(deferred, fam)
			continue
		}
		in := s.buildCouncilInput(st, b, pr, key, fam, chain, authorModel, bar, lim.reviewText(), roundCtx, !mm.ReportOpenLLMs, &off)
		if _, rerr := s.requestRoundAudit(ctx, review, in); rerr != nil {
			s.log.Info("multi-model council: sibling family unavailable", "round", review.id, "family", fam, "err", rerr)
			continue
		}
		if usesGW {
			gwInFlight++
		}
	}
	return deferred
}

// ensureOffClaudeCrossFamilyCompanion launches ONE parallel OpenLLMs
// cross-family companion audit alongside an off-Claude Gemini frontier
// fallback (e.g., Gemini Helium/Neon + OpenLLMs Muse Ember 1.1 / DeepSeek 1214
// / Qwen4) when full multi-model council is not active (WP-3004).
//
// Rather than hardcoding which non-Claude model has quota or tracking
// availability in Waypoint, it asks OpenLLMs (`gateway/audit`,
// `weakest=reviewFloorBar`, `exclude_families=["claude", primaryFamily, ...]`,
// `paid="fallback"`) so OpenLLMs picks the strongest available cross-family
// model right now. The companion launches only while the primary audit is
// actively queued or running (true parallel execution; never serializing a new
// audit after the primary already finished).
func (s *Service) ensureOffClaudeCrossFamilyCompanion(ctx context.Context, st *stepRow, review *roundRow, b *beforePR, pr *PullRequest, primaryID int64, mm pipeline.MultiModelConfig, now int64) (deferred []string) {
	if st == nil || review == nil || primaryID == 0 || quotaSkipOnly(ctx) {
		return nil
	}
	_, _, preferOffClaude := s.preferOffClaudeFor(ctx, st, review, b)
	if !preferOffClaude {
		return nil
	}
	var primaryStatus, primaryModel, primaryModels, primaryTargetFamily string
	var primarySlot int
	if err := s.db.R.QueryRowContext(ctx, `SELECT status, coalesce(model, ''), coalesce(models, ''), coalesce(target_family, ''), slot FROM code_audits WHERE id = ?`, primaryID).
		Scan(&primaryStatus, &primaryModel, &primaryModels, &primaryTargetFamily, &primarySlot); err != nil {
		return nil
	}
	if primaryStatus != AuditQueued && primaryStatus != AuditRunning {
		return nil
	}
	if primaryModel == "" {
		var servedBy string
		if s.db.R.QueryRowContext(ctx, `SELECT coalesce(served_by, '') FROM gateway_tasks WHERE audit_id = ? AND served_by != '' ORDER BY created_at DESC LIMIT 1`, primaryID).Scan(&servedBy) == nil && servedBy != "" {
			primaryModel = servedBy
		}
	}
	primaryFamily := councilPrimaryFamily(primaryTargetFamily, primaryModel, primaryModels, primarySlot)
	if primaryFamily != "gemini" {
		return nil
	}

	key := fmt.Sprintf(familyAuditKey, review.id, crossFamilyCompanionTag)
	var exID int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ?`, key).Scan(&exID); err == nil && exID > 0 {
		return nil
	}
	gwModel := AgentModel{CLI: GatewayCLI, Model: gatewayAuditModel}
	if !s.offClaudeRunnableFor(ctx, st.userID, st.projectID, reviewFloorBar, "")(gwModel) {
		return nil
	}
	gwChain := []AgentModel{gwModel}
	maxGW := mm.MaxConcurrentGateway
	if maxGW <= 0 {
		maxGW = pipeline.DefaultMultiModelMaxConcurrentGateway
	}
	if gwLim := s.gatewayTaskLimit(ctx); maxGW > gwLim {
		maxGW = gwLim
	}
	if s.gatewayInFlightCount(ctx, st.userID) >= maxGW {
		return []string{crossFamilyCompanionTag}
	}

	var authorModel string
	_ = s.db.R.QueryRowContext(ctx, `SELECT model FROM agent_sessions WHERE id = ?`, st.sessionID).Scan(&authorModel)
	_, lim, err := s.autopilotFor(ctx, s.db.R, st.userID, st.projectID)
	if err != nil {
		s.log.WarnContext(ctx, "off-claude cross-family companion: read autopilot config", "round", review.id, "err", err)
		return nil
	}
	excludeFams := []string{"claude", primaryFamily}
	if authorFam := modelFamilyOf(authorModel); authorFam != "" && !slices.Contains(excludeFams, authorFam) {
		excludeFams = append(excludeFams, authorFam)
	}
	off := false
	in := s.buildCouncilInput(st, b, pr, key, "", gwChain, authorModel, reviewFloorBar, lim.reviewText(), s.roundContext(ctx, review), !mm.ReportOpenLLMs, &off)
	in.excludeFamilies = excludeFams
	in.gatewayPaid = "fallback"
	if _, rerr := s.requestRoundAudit(ctx, review, in); rerr != nil {
		s.log.Info("off-claude cross-family companion: unavailable", "round", review.id, "primary_family", primaryFamily, "err", rerr)
		return nil
	}
	s.log.Info("off-claude cross-family companion: launched parallel OpenLLMs review", "round", review.id, "primary_family", primaryFamily, "exclude_families", excludeFams)
	return nil
}

type missingCouncilFamily struct {
	family string
	reason string
}

// missingCouncilFamilies identifies configured non-primary families that have
// no audit row at settlement time and returns an accurate skip reason for each
// so quality_check_runs records why the family did not run instead of dropping
// it silently or mislabeling failures as concurrency-cap deferrals (Audit
// #2459.11, #2493.12, #2493.14, #2493.34).
func (s *Service) missingCouncilFamilies(ctx context.Context, st *stepRow, review *roundRow, b *beforePR, primary *CodeAudit, pastPatience bool) []missingCouncilFamily {
	if s.pipelines == nil || st == nil || review == nil || primary == nil {
		return nil
	}
	repo := primary.Repo
	if repo == "" && b != nil {
		repo = b.Repo
	}
	mm, _, ok := s.councilConfigFor(ctx, st.userID, st.projectID, repo)
	if !ok {
		return nil
	}
	tier, err := s.roundRisk(ctx, review.id)
	if err != nil || !councilRunsForRound(mm, tier, s.roundIndexInRun(ctx, review), b) {
		return nil
	}
	primaryFamily := primary.targetFamily
	if primaryFamily == "" {
		primaryFamily = modelFamilyOf(primary.Model)
	}
	if primaryFamily == "" && len(primary.chain) > 0 {
		primaryFamily = modelFamilyOf(auditModelName(primary.chain[min(max(primary.Slot, 0), len(primary.chain)-1)]))
	}

	maxGW := mm.MaxConcurrentGateway
	if maxGW <= 0 {
		maxGW = pipeline.DefaultMultiModelMaxConcurrentGateway
	}
	if gwLim := s.gatewayTaskLimit(ctx); maxGW > gwLim {
		maxGW = gwLim
	}
	gwInFlight := s.gatewayInFlightCount(ctx, st.userID)
	gate, _, preferOffClaude := s.preferOffClaudeFor(ctx, st, review, b)

	var out []missingCouncilFamily
	for _, rawFam := range mm.Families {
		fam := strings.ToLower(strings.TrimSpace(rawFam))
		if fam == "" || fam == primaryFamily {
			continue
		}
		var exID int64
		key := fmt.Sprintf(familyAuditKey, review.id, fam)
		if s.db.R.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ?`, key).Scan(&exID) == nil && exID > 0 {
			continue
		}
		rawChain, usesGW := s.councilChainForFamily(ctx, fam, mm.FamilyTargets[fam], mm.ReportOpenLLMs)
		var chain []AgentModel
		if preferOffClaude {
			chain = withoutClaudeModels(rawChain)
		} else {
			chain = gate.beside(rawChain)
		}
		claudeFiltered := len(rawChain) > 0 && len(chain) == 0
		if len(chain) != len(rawChain) {
			usesGW = len(chain) > 0 && chain[0].CLI == GatewayCLI
		}
		var reason string
		switch {
		case claudeFiltered:
			reason = fmt.Sprintf("%s council audit skipped: claude quota low/paused (%s)", fam, cmp(gate.why, "near exhaustion"))
		case len(chain) == 0:
			reason = fmt.Sprintf("%s council audit skipped: no runnable model target", fam)
		case usesGW:
			if why := s.gatewayAuditWhyFor(ctx, chain[0].Model, fam); why != "" {
				reason = fmt.Sprintf("%s council audit skipped: %s", fam, excerpt(why, 180))
			} else if pastPatience && gwInFlight >= maxGW {
				reason = fmt.Sprintf("%s council audit deferred past patience by gateway concurrency cap", fam)
			} else {
				reason = fmt.Sprintf("%s council audit skipped: launch unavailable", fam)
			}
		case !s.chainHasOnlineRunner(ctx, st.userID, chain):
			reason = fmt.Sprintf("%s council audit skipped: no online runner", fam)
		default:
			reason = fmt.Sprintf("%s council audit skipped: launch unavailable", fam)
		}
		out = append(out, missingCouncilFamily{family: fam, reason: reason})
	}
	return out
}

func (s *Service) buildCouncilInput(st *stepRow, b *beforePR, pr *PullRequest, key, fam string, chain []AgentModel, authorModel, weakest, reviewText, roundCtx string, noFeedback bool, commentOff *bool) AuditInput {
	in := AuditInput{
		Via:                "system",
		owner:              st.userID,
		Comment:            commentOff,
		requestKey:         key,
		purpose:            AuditReview,
		chain:              chain,
		authorModel:        authorModel,
		weakest:            weakest,
		targetFamily:       fam,
		noOpenLLMsFeedback: noFeedback,
		reviewText:         reviewText,
		roundContext:       roundCtx,
		// Siblings verify their own findings but NEVER duplicate the Haiku panel.
		helpers: &AuditHelpers{Verify: true, CLI: helperCLI, Model: helperModel},
	}
	if b != nil {
		in.Project, in.Repo, in.Target, in.Ref, in.Base = b.Project, b.Repo, "branch", b.Branch, b.Base
	} else if pr != nil {
		in.PRID = pr.ID
	}
	return in
}

// councilChainForFamily resolves the execution model chain for a council
// family: explicit FamilyTargets override wins; otherwise:
//   - grok routes through gateway/audit first when gateway is configured and
//     reportOpenLLMs is enabled (OPEN-153 shipped, so OpenLLMs ranks Grok via
//     /feedback, with Cursor Grok as fallback), or Cursor Grok first with
//     gateway/audit fallback otherwise (WP-2067);
//   - claude routes through gateway/audit first when gateway is configured and
//     reportOpenLLMs is enabled so OpenLLMs ranks Claude via /feedback (with
//     local claude/sonnet as fallback), or local claude/sonnet first otherwise
//     (Audit #2459.4);
//   - gemini/mistral/deepseek/etc. route through gateway/audit isolated by
//     target_family (WP-2067).
func (s *Service) councilChainForFamily(ctx context.Context, fam, explicitTarget string, reportOpenLLMs bool) (chain []AgentModel, usesGateway bool) {
	_, _, gwWhy := s.gatewayTasksLLM(ctx)
	hasGW := gwWhy == ""

	if target := strings.TrimSpace(explicitTarget); target != "" {
		m, err := parseAuditModel(target)
		if err != nil {
			return nil, false
		}
		if m.CLI == GatewayCLI {
			if !hasGW {
				return nil, false
			}
			return []AgentModel{m}, true
		}
		return []AgentModel{m}, false
	}

	gwAudit := AgentModel{CLI: GatewayCLI, Model: gatewayAuditModel}
	switch fam {
	case "grok":
		if hasGW && reportOpenLLMs {
			out := make([]AgentModel, 0, 1+len(cursorAuditChain))
			out = append(out, gwAudit)
			out = append(out, cursorAuditChain...)
			return out, true
		}
		out := slices.Clone(cursorAuditChain)
		if hasGW {
			out = append(out, gwAudit)
		}
		return out, false
	case "claude":
		if hasGW && reportOpenLLMs {
			return []AgentModel{gwAudit, claudeSonnetAuditModel}, true
		}
		out := []AgentModel{claudeSonnetAuditModel}
		if hasGW {
			out = append(out, gwAudit)
		}
		return out, false
	default:
		if !hasGW {
			return nil, false
		}
		return []AgentModel{gwAudit}, true
	}
}

// promoteFinishedCouncilSibling rescues finished council sibling audits that
// raised findings (or still-running siblings within patience) whenever a round's
// primary audit and fallback Claude reviewer both failed, were outwaited without
// a reviewer, or read nothing, so real council findings are never silently
// discarded (Audit #2459.1). It intentionally NEVER promotes a zero-finding
// sibling (such as a floor-bar retry with no findings) to clear a round,
// preserving the session's own review and confirmed Haiku panel leads
// (Audit #2493.6).
func (s *Service) promoteFinishedCouncilSibling(ctx context.Context, st *stepRow, review *roundRow, b *beforePR, roundAuditAt, now int64) (promoted *CodeAudit, waitMsg string, err error) {
	if review == nil {
		return nil, "", nil
	}
	famLo, famHi := roundFamilyRange(review.id)
	rows, err := s.db.R.QueryContext(ctx, promoteFinishedCouncilSiblingSQL, famLo, famHi)
	if err != nil {
		return nil, "", err
	}
	var doneIDs []int64
	var waitingNames []string
	for rows.Next() {
		var id int64
		var key, status string
		if serr := rows.Scan(&id, &key, &status); serr != nil {
			_ = rows.Close()
			return nil, "", serr
		}
		switch status {
		case AuditDone:
			doneIDs = append(doneIDs, id)
		case AuditQueued, AuditRunning:
			if fam := roundFamilyOfKey(key); fam != "" && !slices.Contains(waitingNames, fam) {
				waitingNames = append(waitingNames, fam)
			}
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if len(doneIDs) == 0 {
		if len(waitingNames) > 0 && now < councilPatience(review.createdAt, roundAuditAt) {
			return nil, fmt.Sprintf("waiting for multi-model council families (%s) on %s", strings.Join(waitingNames, ", "), review.key), nil
		}
		return nil, "", nil
	}

	stakes, err := s.roundStakes(ctx, review.id)
	if err != nil {
		return nil, "", err
	}
	var chosen *CodeAudit
	for _, id := range doneIDs {
		sa, aerr := s.auditRow(ctx, id)
		if aerr != nil {
			if errors.Is(aerr, ErrNotFound) {
				continue
			}
			return nil, "", aerr
		}
		if sa == nil {
			continue
		}
		// Never let a floor-bar sibling or cross-family companion substitute
		// for a failed high-stakes (trustedAuditBar) frontier primary audit
		// (WP-3004: never reduce code quality standards on quota exhaustion).
		if isTrustedAuditBar(stakes.bar) && sa.Weakest != "" && !isTrustedAuditBar(sa.Weakest) {
			continue
		}
		if lerr := s.loadFindings(ctx, sa); lerr != nil {
			return nil, "", lerr
		}
		// Never promote a zero-finding sibling to silence a failed round (Audit #2493.6).
		if len(sa.Findings) == 0 {
			continue
		}
		chosen = sa
		break
	}
	if chosen == nil {
		if len(waitingNames) > 0 && now < councilPatience(review.createdAt, roundAuditAt) {
			return nil, fmt.Sprintf("waiting for multi-model council families (%s) on %s", strings.Join(waitingNames, ", "), review.key), nil
		}
		return nil, "", nil
	}

	// Promote the finished sibling with findings to be the round's canonical
	// audit and clear audit_note so ship/mark/reopen flows track it cleanly.
	// Any still-running primary audit is picked up by handOverRoundAudits /
	// cancelOrphanReviewAudits via its review-round:<id> request_key (Audit #2493.2).
	// Only a pending round takes it: wp ship may have ended the round since the
	// siblings were read (Audit #2558.2).
	n, err := s.writeRows(ctx, `UPDATE work_log SET audit_id = ?, audit_note = '', updated_at = ? WHERE id = ? AND kind = 'review' AND state = 'pending'`, chosen.ID, now, review.id)
	if err != nil {
		return nil, "", err
	}
	if n == 0 {
		return nil, "", fmt.Errorf("round %d ended while a council audit was promoted: %w", review.id, ErrConflict)
	}
	waitMsg, err = s.settleCouncilSiblings(ctx, st, review, b, chosen, roundAuditAt, now)
	if err != nil {
		return nil, "", err
	}
	if waitMsg != "" {
		return nil, waitMsg, nil
	}
	return chosen, "", nil
}

// settleCouncilSiblings coordinates completion of multi-model council sibling
// audits for a review round. While siblings are still queued/running or
// deferred within patience, it returns a wait message. Once settled (or past
// patience), it atomically marks work_log.council_settled_at, deduplicates
// findings across distinct audits (never linking within one audit: C4),
// upgrades primary severity when a sibling raised a worse severity (H11),
// preserves all primary and critical/high findings (including verifier-refuted
// sibling findings so the session decides them symmetrically with primary:
// Audit #2493.1), records cross-audit code_audit_finding_links for bidirectional
// verdict & OpenLLMs /feedback propagation, and records per-family
// quality_check_runs telemetry once (H12).
func (s *Service) settleCouncilSiblings(ctx context.Context, st *stepRow, review *roundRow, b *beforePR, primary *CodeAudit, roundAuditAt, now int64) (waitMsg string, err error) {
	if review == nil || primary == nil {
		return "", nil
	}
	var settled sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT council_settled_at FROM work_log WHERE id = ?`, review.id).Scan(&settled); err != nil {
		return "", err
	}
	if settled.Valid {
		// Another caller already committed settlement: reload primary so this
		// caller sees any promoted/reopened findings and summary (Audit #2533.3).
		if err := s.loadFindings(ctx, primary); err != nil {
			return "", err
		}
		_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(summary, '') FROM code_audits WHERE id = ?`, primary.ID).Scan(&primary.Summary)
		return "", nil
	}

	var primaryFinishedAt int64
	if primary.FinishedAt != nil {
		primaryFinishedAt = primary.FinishedAt.UnixMilli()
	}
	patience := councilSettlePatience(review.createdAt, roundAuditAt, primaryFinishedAt)
	var deferred []string
	if now < patience {
		deferred = s.ensureCouncilSiblings(ctx, st, review, b, primary.ID, now)
	}

	famLo, famHi := roundFamilyRange(review.id)
	rows, err := s.db.R.QueryContext(ctx, settleCouncilSiblingsSQL, famLo, famHi)
	if err != nil {
		return "", err
	}
	type sibInfo struct {
		id     int64
		family string
		status string
		model  string
	}
	var sibs []sibInfo
	for rows.Next() {
		var si sibInfo
		var key string
		if serr := rows.Scan(&si.id, &key, &si.status, &si.model); serr != nil {
			_ = rows.Close()
			return "", serr
		}
		si.family = roundFamilyOfKey(key)
		sibs = append(sibs, si)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}

	var runningIdx []int
	var waitingNames []string
	for i := range sibs {
		si := &sibs[i]
		if si.id == primary.ID || (si.status != AuditQueued && si.status != AuditRunning) {
			continue
		}
		// Detect stalled/unrunnable queued siblings (e.g. offline runner past
		// auditRunnerWait) so they don't block a finished review until patience
		// (Audit #2493.11).
		if sa, aerr := s.auditRow(ctx, si.id); aerr == nil && sa != nil {
			if sa.Status != si.status {
				si.status = sa.Status
				if sa.Model != "" {
					si.model = sa.Model
				}
				if si.status != AuditQueued && si.status != AuditRunning {
					continue
				}
			}
			if job, jerr := s.auditJobInfo(ctx, sa); jerr == nil && (sa.Status != AuditRunning || sa.JobState != "running") {
				if why := s.auditQueueFault(ctx, sa, job, sa.CreatedAt.UnixMilli(), now, si.family); why != "" {
					s.log.Info("multi-model council: cancelling stalled queued sibling", "round", review.id, "audit", si.id, "family", si.family, "why", why)
					if _, cerr := s.CancelAudit(ctx, SystemActor(), si.id); cerr != nil {
						s.log.Info("multi-model council: cancel stalled sibling", "round", review.id, "audit", si.id, "err", cerr)
						// Re-read live status: if the sibling finished concurrently
						// before CancelAudit acquired the lock, preserve AuditDone so
						// its findings are merged instead of dropped (Audit #2545.5).
						if cur, rerr := s.auditRow(ctx, si.id); rerr == nil && cur != nil {
							si.status = cur.Status
							if cur.Model != "" {
								si.model = cur.Model
							}
						}
					} else {
						si.status = AuditCancelled
					}
					continue
				}
			}
		}
		runningIdx = append(runningIdx, i)
		if !slices.Contains(waitingNames, si.family) {
			waitingNames = append(waitingNames, si.family)
		}
	}

	for _, d := range deferred {
		if !slices.Contains(waitingNames, d) {
			waitingNames = append(waitingNames, d)
		}
	}
	if len(waitingNames) > 0 && now < patience {
		return fmt.Sprintf("waiting for multi-model council families (%s) on %s before aggregating findings", strings.Join(waitingNames, ", "), review.key), nil
	}

	missing := s.missingCouncilFamilies(ctx, st, review, b, primary, now >= patience)
	if len(sibs) == 0 && len(deferred) == 0 && len(missing) == 0 {
		return "", nil
	}

	// Past patience: cancel any still-queued/running siblings so they don't
	// linger as orphans after the council settles. If CancelAudit fails because
	// a sibling finished concurrently ("has ended"), re-read its status/model
	// so its completed findings are merged instead of dropped (Audit #2545.5).
	for _, idx := range runningIdx {
		si := &sibs[idx]
		if _, cerr := s.CancelAudit(ctx, SystemActor(), si.id); cerr != nil {
			s.log.Info("multi-model council: cancel timed-out sibling", "round", review.id, "audit", si.id, "err", cerr)
			if cur, rerr := s.auditRow(ctx, si.id); rerr == nil && cur != nil {
				si.status = cur.Status
				if cur.Model != "" {
					si.model = cur.Model
				}
			}
		} else {
			si.status = AuditCancelled
		}
	}

	primaryFam := cmp(cmp(primary.targetFamily, modelFamilyOf(primary.Model)), "unknown")
	var rawInputs []pipeline.CouncilFinding
	primaryByID := make(map[int64]CodeAuditFinding, len(primary.Findings))
	maxOrd := 0
	for _, f := range primary.Findings {
		primaryByID[f.rowID] = f
		if f.Ordinal > maxOrd {
			maxOrd = f.Ordinal
		}
		rawInputs = append(rawInputs, pipeline.CouncilFinding{
			FindingID: f.rowID,
			AuditID:   primary.ID,
			IsPrimary: true,
			Family:    primaryFam,
			Model:     primary.Model,
			Title:     f.Title,
			Path:      f.Path,
			Line:      f.Line,
			Severity:  f.Severity,
			Problem:   f.Problem,
			Confirm:   f.Confirm,
			RefersTo:  f.RefersTo,
			Verdict:   f.Verdict,
			Evidence:  f.VerdictNote,
		})
	}

	type sibTelemetry struct {
		auditID       int64
		family        string
		model         string
		status        string
		findingsCount int
		skippedNote   string
	}
	var telemetry []sibTelemetry
	telemetry = append(telemetry, sibTelemetry{
		auditID:       primary.ID,
		family:        primaryFam,
		model:         primary.Model,
		status:        primary.Status,
		findingsCount: len(primary.Findings),
	})

	findingRefByID := make(map[int64]string)

	for _, si := range sibs {
		if si.id == primary.ID {
			// Primary is itself a promoted council sibling; already counted above.
			continue
		}
		fam := cmp(modelFamilyOf(si.model), si.family)
		if si.family != "" && si.family != crossFamilyCompanionTag {
			fam = cmp(si.family, modelFamilyOf(si.model))
		}
		fam = cmp(fam, "unknown")
		if si.status != AuditDone {
			telemetry = append(telemetry, sibTelemetry{
				auditID: si.id,
				family:  fam,
				model:   si.model,
				status:  si.status,
			})
			continue
		}
		sa, aerr := s.auditRow(ctx, si.id)
		if aerr != nil {
			if errors.Is(aerr, ErrNotFound) {
				continue
			}
			// Never swallow transient DB read errors and mark the council settled (Audit #2459.15).
			return "", aerr
		}
		if sa == nil {
			continue
		}
		if lerr := s.loadFindings(ctx, sa); lerr != nil {
			return "", lerr
		}
		if si.family == crossFamilyCompanionTag {
			fam = cmp(cmp(sa.targetFamily, modelFamilyOf(sa.Model)), crossFamilyCompanionTag)
		} else {
			fam = cmp(cmp(cmp(si.family, sa.targetFamily), modelFamilyOf(sa.Model)), "unknown")
		}
		telemetry = append(telemetry, sibTelemetry{
			auditID:       sa.ID,
			family:        fam,
			model:         sa.Model,
			status:        sa.Status,
			findingsCount: len(sa.Findings),
		})
		if sa.readNothing() {
			continue
		}
		for _, f := range sa.Findings {
			findingRefByID[f.rowID] = fmt.Sprintf("#%d.%d", sa.ID, f.Ordinal)
			// Include verifier-refuted sibling findings too (carrying Verdict &
			// VerdictNote) so the session decides them on equal footing with
			// primary's refuted findings rather than auto-rejecting them
			// (Audit #2493.1).
			rawInputs = append(rawInputs, pipeline.CouncilFinding{
				FindingID: f.rowID,
				AuditID:   sa.ID,
				IsPrimary: false,
				Family:    fam,
				Model:     sa.Model,
				Title:     f.Title,
				Path:      f.Path,
				Line:      f.Line,
				Severity:  f.Severity,
				Problem:   f.Problem,
				Confirm:   f.Confirm,
				RefersTo:  f.RefersTo,
				Verdict:   f.Verdict,
				Evidence:  f.VerdictNote,
			})
		}
	}

	for _, mf := range missing {
		telemetry = append(telemetry, sibTelemetry{
			family:      mf.family,
			status:      pipeline.VerdictSkipped,
			skippedNote: mf.reason,
		})
	}

	maxFindings := pipeline.DefaultAggregatorMaxFindings
	if st != nil && primary.projectID > 0 {
		if _, aggCfg, ok := s.councilConfigFor(ctx, st.userID, primary.projectID, primary.Repo); ok && aggCfg.MaxFindings > 0 {
			maxFindings = aggCfg.MaxFindings
		}
	}
	kept, dropped := pipeline.AggregateCouncilFindings(rawInputs, maxFindings)

	err = s.write(ctx, SystemActor(), func(t *tx) error {
		// Atomic idempotency guard: guarantees merge + telemetry run once even
		// when siblings produced 0 findings (WP-2067 H12).
		res, uerr := t.ExecContext(ctx, `UPDATE work_log SET council_settled_at = ?, updated_at = ? WHERE id = ? AND council_settled_at IS NULL`, now, now, review.id)
		if uerr != nil {
			return uerr
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}

		// Re-read primary finding states inside the settlement write lock so any
		// mark committed between loadFindings and this transaction is seen
		// atomically for both escalation reopen and sibling propagation
		// (Audit #2545.8).
		// A failed read fails the settlement: the pre-transaction states could
		// reopen a finding the session has marked since (Audit #2558.1).
		livePrimaryState := make(map[int64]string, len(primaryByID))
		pRows, perr := t.QueryContext(ctx, `SELECT id, state FROM code_audit_findings WHERE audit_id = ?`, primary.ID)
		if perr != nil {
			return perr
		}
		defer pRows.Close()
		for pRows.Next() {
			var fid int64
			var fstate string
			if serr := pRows.Scan(&fid, &fstate); serr != nil {
				return serr
			}
			livePrimaryState[fid] = fstate
		}
		if rerr := pRows.Err(); rerr != nil {
			return rerr
		}
		if cerr := pRows.Close(); cerr != nil {
			return cerr
		}

		syncedSibAudits := []int64{primary.ID}
		for _, cl := range kept {
			var canonID int64
			var propagateFromPrimary bool
			if cl.PrimaryFindingID > 0 {
				canonID = cl.PrimaryFindingID
				orig := primaryByID[canonID]
				liveState := orig.State
				if ls, ok := livePrimaryState[canonID]; ok {
					liveState = ls
				}
				newTitle := formatCouncilTitle(cl.Title, cl.Families, cl.Consensus, true)
				newConfirm := cmp(strings.TrimSpace(orig.Confirm), strings.TrimSpace(cl.Confirm))
				newRefers := cmp(strings.TrimSpace(orig.RefersTo), strings.TrimSpace(cl.RefersTo))
				sevEscalated := cl.Severity != orig.Severity && councilSeverityRank(cl.Severity) < councilSeverityRank(orig.Severity)
				if liveState != "open" && sevEscalated {
					// A sibling escalated an already-marked primary finding to a
					// worse severity: reopen it while preserving the session's prior
					// note so it can re-evaluate the escalated claim (Audit #2518.3, #2545.8).
					if _, rerr := t.ExecContext(ctx, `UPDATE code_audit_findings SET state = 'open', decided_by = NULL, decided_agent = '', decided_model = '', decided_effort = '', decided_strength = '', decided_at = NULL WHERE id = ?`, canonID); rerr != nil {
						return rerr
					}
					if !slices.Contains(syncedSibAudits, primary.ID) {
						syncedSibAudits = append(syncedSibAudits, primary.ID)
					}
				} else if liveState != "open" {
					// Primary was already marked before settlement with no severity
					// escalation: propagate its verdict onto newly linked sibling
					// rows so OpenLLMs /feedback stays accurate (Audit #2518.3, #2545.8).
					propagateFromPrimary = true
				}
				if cl.Severity != orig.Severity || cl.Consensus > 1 ||
					strings.TrimSpace(cl.Problem) != strings.TrimSpace(orig.Problem) ||
					newConfirm != strings.TrimSpace(orig.Confirm) ||
					newRefers != strings.TrimSpace(orig.RefersTo) ||
					strings.TrimSpace(cl.Verdict) != strings.TrimSpace(orig.Verdict) ||
					strings.TrimSpace(cl.Evidence) != strings.TrimSpace(orig.VerdictNote) {
					if _, perr := t.ExecContext(ctx, `UPDATE code_audit_findings SET severity = ?, title = ?, problem = ?, confirm = ?, refers_to = ?, verdict = ?, verdict_note = ? WHERE id = ?`,
						cl.Severity, excerpt(newTitle, 200), excerpt(cl.Problem, 4000), excerpt(newConfirm, 2000), excerpt(newRefers, 200), cl.Verdict, cl.Evidence, canonID); perr != nil {
						return perr
					}
				}
			} else {
				maxOrd++
				title := formatCouncilTitle(cl.Title, cl.Families, cl.Consensus, false)
				ires, ierr := t.ExecContext(ctx, `INSERT INTO code_audit_findings(
					audit_id, ordinal, title, path, line, severity, problem, confirm, refers_to, state, verdict, verdict_note, origin_audit_id
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'open', ?, ?, ?)`,
					primary.ID, maxOrd, excerpt(title, 200), cl.Path, cl.Line, cl.Severity, excerpt(cl.Problem, 4000),
					excerpt(cl.Confirm, 2000), excerpt(cl.RefersTo, 200), cl.Verdict, cl.Evidence, nullID(cl.OriginAuditID))
				if ierr != nil {
					return ierr
				}
				canonID, _ = ires.LastInsertId()
			}
			for _, m := range cl.Members {
				// C4 invariant: never link a finding to itself or to another finding in the same audit.
				if m.FindingID == 0 || m.FindingID == canonID || m.AuditID == primary.ID {
					continue
				}
				if _, lerr := t.ExecContext(ctx, `INSERT OR IGNORE INTO code_audit_finding_links(
					canonical_finding_id, sibling_finding_id, canonical_audit_id, sibling_audit_id, family, created_at
				) VALUES (?, ?, ?, ?, ?, ?)`,
					canonID, m.FindingID, primary.ID, m.AuditID, m.Family, now); lerr != nil {
					return lerr
				}
				if propagateFromPrimary {
					if _, uerr := t.ExecContext(ctx, `UPDATE code_audit_findings
						SET state = (SELECT state FROM code_audit_findings WHERE id = ?),
						    note = (SELECT note FROM code_audit_findings WHERE id = ?),
						    evidence = (SELECT evidence FROM code_audit_findings WHERE id = ?),
						    issue_id = (SELECT issue_id FROM code_audit_findings WHERE id = ?),
						    decided_by = (SELECT decided_by FROM code_audit_findings WHERE id = ?),
						    decided_agent = (SELECT decided_agent FROM code_audit_findings WHERE id = ?),
						    decided_model = (SELECT decided_model FROM code_audit_findings WHERE id = ?),
						    decided_effort = (SELECT decided_effort FROM code_audit_findings WHERE id = ?),
						    decided_strength = (SELECT decided_strength FROM code_audit_findings WHERE id = ?),
						    decided_at = (SELECT decided_at FROM code_audit_findings WHERE id = ?)
						WHERE id = ? AND state = 'open'`,
						canonID, canonID, canonID, canonID, canonID, canonID, canonID, canonID, canonID, canonID, m.FindingID); uerr != nil {
						return uerr
					}
					if !slices.Contains(syncedSibAudits, m.AuditID) {
						syncedSibAudits = append(syncedSibAudits, m.AuditID)
					}
				}
			}
		}

		if len(dropped) > 0 {
			var findingRefs []string
			for _, d := range dropped {
				for _, m := range d.Members {
					tag := findingRefByID[m.FindingID]
					if tag == "" {
						tag = fmt.Sprintf("#%d", m.AuditID)
					}
					if !slices.Contains(findingRefs, tag) {
						findingRefs = append(findingRefs, tag)
					}
				}
			}
			note := fmt.Sprintf(" (%d lower-priority council finding(s) capped by aggregator; see sibling findings %s)", len(dropped), strings.Join(findingRefs, ", "))
			if _, serr := t.ExecContext(ctx, `UPDATE code_audits SET summary = trim(summary || ?) WHERE id = ?`, note, primary.ID); serr != nil {
				return serr
			}
		}

		if s.pipelines != nil && primary.projectID > 0 {
			iid := review.issueID
			for _, tm := range telemetry {
				var aidPtr *int64
				if tm.auditID > 0 {
					aid := tm.auditID
					aidPtr = &aid
				}
				verdict := pipeline.VerdictPass
				summary := fmt.Sprintf("%s council audit (%d findings)", tm.family, tm.findingsCount)
				switch {
				case tm.skippedNote != "":
					verdict = pipeline.VerdictSkipped
					summary = tm.skippedNote
				case tm.status != AuditDone:
					verdict = pipeline.VerdictError
					summary = fmt.Sprintf("%s council audit ended %s", tm.family, tm.status)
				case tm.findingsCount > 0:
					verdict = pipeline.VerdictWarn
				}
				if rerr := s.pipelines.RecordCheckRunTx(ctx, t, pipeline.CheckRunRecord{
					ProjectID:     primary.projectID,
					Repo:          primary.Repo,
					IssueID:       &iid,
					AuditID:       aidPtr,
					Phase:         pipeline.PhasePreShip,
					Category:      pipeline.CategoryMultiModel,
					CheckName:     "council_" + tm.family,
					Model:         tm.model,
					Verdict:       verdict,
					FindingsCount: tm.findingsCount,
					Summary:       summary,
				}); rerr != nil {
					return rerr
				}
			}
		}
		for _, aid := range syncedSibAudits {
			if serr := s.syncAuditCheckRunMarks(ctx, t, aid); serr != nil {
				return serr
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	// Reload primary findings and summary whether we committed settlement or
	// lost a concurrent race so callers never inspect pre-merge state (Audit #2533.3).
	if err := s.loadFindings(ctx, primary); err != nil {
		return "", err
	}
	_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(summary, '') FROM code_audits WHERE id = ?`, primary.ID).Scan(&primary.Summary)
	return "", nil
}

func councilSeverityRank(sev string) int {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case "critical":
		return 0
	case "high":
		return 1
	case "medium":
		return 2
	case "low":
		return 3
	default:
		return 4
	}
}

func formatCouncilTitle(title string, families []string, consensus int, isPrimary bool) string {
	t := strings.TrimSpace(title)
	if consensus > 1 && len(families) > 1 {
		prefix := fmt.Sprintf("[%dx consensus: %s] ", consensus, strings.Join(families, "+"))
		if !strings.HasPrefix(t, "[") {
			return prefix + t
		}
		return t
	}
	if !isPrimary && len(families) == 1 && families[0] != "" {
		prefix := fmt.Sprintf("[%s] ", families[0])
		if !strings.HasPrefix(t, prefix) {
			return prefix + t
		}
	}
	return t
}

// councilPrimaryFamily derives a round's primary family: the audit's target
// family, else its model's family, else the family of the models-chain entry at
// its slot. ensureCouncilSiblings uses it; missingCouncilFamilies applies the
// same order to the loaded audit so the two never disagree.
func councilPrimaryFamily(targetFamily, model, modelsJSON string, slot int) string {
	if fam := cmp(targetFamily, modelFamilyOf(model)); fam != "" {
		return fam
	}
	var chain []AgentModel
	if modelsJSON == "" || json.Unmarshal([]byte(modelsJSON), &chain) != nil || len(chain) == 0 {
		return ""
	}
	return modelFamilyOf(auditModelName(chain[min(max(slot, 0), len(chain)-1)]))
}
