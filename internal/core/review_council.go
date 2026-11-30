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
	// familyRoundSQL extracts the round ID from review-round:<id>:family:<fam>[:floor].
	familyRoundSQL = `CAST(substr(a.request_key, 14, instr(substr(a.request_key, 14), ':') - 1) AS INTEGER)`
)

// roundFamilyPrefix returns the SQL LIKE pattern matching every council sibling
// audit of roundID.
func roundFamilyPrefix(roundID int64) string {
	return fmt.Sprintf("review-round:%d:family:%%", roundID)
}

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
	rows, err := s.db.R.QueryContext(ctx,
		`SELECT request_key FROM code_audits WHERE request_key LIKE ? AND status NOT IN (?, ?)`,
		roundFamilyPrefix(roundID), AuditCancelled, AuditFailed)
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
// for (userID, projectID, repo).
func (s *Service) councilConfigFor(ctx context.Context, userID, projectID int64, repo string) (pipeline.MultiModelConfig, pipeline.AggregatorConfig, bool) {
	if s.pipelines == nil || projectID <= 0 {
		return pipeline.MultiModelConfig{}, pipeline.AggregatorConfig{}, false
	}
	resolved, err := s.pipelines.Resolve(ctx, userID, projectID, repo)
	if err != nil || resolved == nil {
		return pipeline.MultiModelConfig{}, pipeline.AggregatorConfig{}, false
	}
	return resolved.Effective.MultiModel, resolved.Effective.Aggregator, true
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

// councilPrimarySettings returns the targetFamily (when the primary audit will
// run on gateway/audit so it claims a deterministic gateway-capable family
// without duplicating siblings) and noFeedback flag for the primary audit of a
// council round (WP-2067, Audit #2459.8 & #2459.10).
func (s *Service) councilPrimarySettings(ctx context.Context, st *stepRow, review *roundRow, repo, authorModel string, chain []AgentModel) (targetFamily string, noFeedback bool) {
	if st == nil || review == nil {
		return "", false
	}
	mm, _, ok := s.councilConfigFor(ctx, st.userID, st.projectID, repo)
	if !ok {
		return "", false
	}
	tier, err := s.roundRisk(ctx, review.id)
	if err != nil {
		return "", false
	}
	if !mm.ShouldRunMultiModel(tier, s.roundIndexInRun(ctx, review)) {
		return "", false
	}
	noFeedback = !mm.ReportOpenLLMs
	if s.primaryChainLandsOnGateway(ctx, st.userID, chain) {
		authorFam := modelFamilyOf(authorModel)
		for _, fam := range mm.Families {
			f := strings.ToLower(strings.TrimSpace(fam))
			if f == "" || (authorFam != "" && f == authorFam) {
				continue
			}
			// Only assign a family that routes through the gateway.
			if t := strings.TrimSpace(mm.FamilyTargets[f]); t != "" {
				cli, _, _ := strings.Cut(t, "/")
				if cli != GatewayCLI {
					continue
				}
			} else if f == "grok" {
				// OpenLLMs serves Grok as text-only until OPEN-153, so never
				// pin a gateway/audit primary to grok unless explicitly configured (Audit #2459.10).
				continue
			}
			return f, noFeedback
		}
	}
	return "", noFeedback
}

// ensureCouncilSiblings launches missing multi-model council sibling audits for
// a review round, relaunches any previously deferred siblings once gateway
// slots open up, and performs one floor-bar retry for an elevated- or
// high-stakes sibling that hit no_model_at_bar (WP-2067, H11, Audit #2459.2).
//
// Returns the names of families still deferred due to gateway concurrency cap.
func (s *Service) ensureCouncilSiblings(ctx context.Context, st *stepRow, review *roundRow, b *beforePR, primaryID, now int64) (deferred []string) {
	if s.pipelines == nil || st == nil || review == nil || primaryID == 0 {
		return nil
	}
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
		return nil
	}
	tier, err := s.roundRisk(ctx, review.id)
	if err != nil {
		return nil
	}
	roundIdx := s.roundIndexInRun(ctx, review)
	if !mm.ShouldRunMultiModel(tier, roundIdx) {
		return nil
	}

	var authorModel string
	_ = s.db.R.QueryRowContext(ctx, `SELECT model FROM agent_sessions WHERE id = ?`, st.sessionID).Scan(&authorModel)
	authorFamily := modelFamilyOf(authorModel)

	var primaryModel, primaryModels, primaryTargetFamily string
	var primarySlot int
	_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(model, ''), coalesce(models, ''), coalesce(target_family, ''), slot FROM code_audits WHERE id = ?`, primaryID).
		Scan(&primaryModel, &primaryModels, &primaryTargetFamily, &primarySlot)
	primaryFamily := cmp(primaryTargetFamily, modelFamilyOf(primaryModel))
	if primaryFamily == "" && primaryModels != "" {
		var pChain []AgentModel
		if json.Unmarshal([]byte(primaryModels), &pChain) == nil && len(pChain) > 0 {
			idx := primarySlot
			if idx < 0 {
				idx = 0
			}
			if idx >= len(pChain) {
				idx = len(pChain) - 1
			}
			primaryFamily = modelFamilyOf(auditModelName(pChain[idx]))
		}
	}

	stakes, err := s.roundStakes(ctx, review.id)
	if err != nil {
		s.log.WarnContext(ctx, "multi-model council: read round stakes", "round", review.id, "err", err)
		return nil
	}
	_, lim, err := s.autopilotFor(ctx, s.db.R, st.userID, st.projectID)
	if err != nil {
		return nil
	}
	roundCtx := s.roundContext(ctx, review)

	maxGW := mm.MaxConcurrentGateway
	if maxGW <= 0 {
		maxGW = pipeline.DefaultMultiModelMaxConcurrentGateway
	}
	if maxGW > GatewayTasksInFlight {
		maxGW = GatewayTasksInFlight
	}
	gwInFlight := s.gatewayInFlightCount(ctx, st.userID)

	off := false
	for _, rawFam := range mm.Families {
		fam := strings.ToLower(strings.TrimSpace(rawFam))
		if fam == "" || fam == primaryFamily || (authorFamily != "" && fam == authorFamily) {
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
			if exStatus == AuditFailed && (tier == StakesElevated || tier == StakesHigh) && exWeakest != "" && exWeakest != reviewFloorBar &&
				(strings.Contains(lowErr, "no model at the bar") || strings.Contains(lowErr, gatewayNoModelAtBar)) {
				var floorID int64
				if s.db.R.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ?`, floorKey).Scan(&floorID) == nil && floorID > 0 {
					continue
				}
				chain, usesGW := s.councilChainForFamily(ctx, fam, mm.FamilyTargets[fam], mm.ReportOpenLLMs)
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

		chain, usesGW := s.councilChainForFamily(ctx, fam, mm.FamilyTargets[fam], mm.ReportOpenLLMs)
		if len(chain) == 0 {
			continue
		}
		if usesGW {
			if why := s.gatewayAuditWhyFor(ctx, chain[0].Model, fam); why != "" {
				s.log.Info("multi-model council: skipping refused gateway family", "round", review.id, "family", fam, "why", why)
				continue
			}
			if gwInFlight >= maxGW {
				deferred = append(deferred, fam)
				s.log.Info("multi-model council: deferring gateway family due to concurrency cap", "round", review.id, "family", fam, "in_flight", gwInFlight, "max", maxGW)
				continue
			}
		}

		bar := ""
		if usesGW {
			bar = stakes.barFor(reviewAuditKey)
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

// deferredCouncilFamiliesAtPatience returns configured gateway-routed families
// that still have no audit row at settlement time past patience because of the
// gateway concurrency cap, so settlement records VerdictSkipped telemetry
// instead of dropping them silently (Audit #2459.11).
func (s *Service) deferredCouncilFamiliesAtPatience(ctx context.Context, st *stepRow, review *roundRow, b *beforePR, primary *CodeAudit) []string {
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
	if err != nil || !mm.ShouldRunMultiModel(tier, s.roundIndexInRun(ctx, review)) {
		return nil
	}
	var authorModel string
	if st.sessionID > 0 {
		_ = s.db.R.QueryRowContext(ctx, `SELECT model FROM agent_sessions WHERE id = ?`, st.sessionID).Scan(&authorModel)
	}
	authorFamily := modelFamilyOf(authorModel)
	primaryFamily := cmp(primary.targetFamily, modelFamilyOf(primary.Model))

	var skipped []string
	for _, rawFam := range mm.Families {
		fam := strings.ToLower(strings.TrimSpace(rawFam))
		if fam == "" || fam == primaryFamily || (authorFamily != "" && fam == authorFamily) {
			continue
		}
		var exID int64
		key := fmt.Sprintf(familyAuditKey, review.id, fam)
		if s.db.R.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ?`, key).Scan(&exID) == nil && exID > 0 {
			continue
		}
		chain, usesGW := s.councilChainForFamily(ctx, fam, mm.FamilyTargets[fam], mm.ReportOpenLLMs)
		if len(chain) == 0 || !usesGW {
			continue
		}
		if s.gatewayAuditWhyFor(ctx, chain[0].Model, fam) != "" {
			continue
		}
		skipped = append(skipped, fam)
	}
	return skipped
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
//   - grok uses Cursor only (OpenLLMs serves Grok as text-only until OPEN-153);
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
		// OpenLLMs serves Grok as text-only until OPEN-153, so do not fall back
		// to gateway/audit for a grok-targeted sibling (Audit #2459.10).
		return slices.Clone(cursorAuditChain), false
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

// promoteFinishedCouncilSibling rescues finished (or still-running within
// patience) council sibling audits whenever a round's primary audit and
// fallback Claude reviewer both failed, were outwaited without a reviewer, or
// read nothing, so council findings are never silently discarded (Audit #2459.1).
func (s *Service) promoteFinishedCouncilSibling(ctx context.Context, st *stepRow, review *roundRow, b *beforePR, roundAuditAt, now int64) (promoted *CodeAudit, waitMsg string, err error) {
	if review == nil {
		return nil, "", nil
	}
	rows, err := s.db.R.QueryContext(ctx,
		`SELECT id, request_key, status FROM code_audits WHERE request_key LIKE ? ORDER BY id`,
		roundFamilyPrefix(review.id))
	if err != nil {
		return nil, "", err
	}
	var doneIDs []int64
	var waitingNames []string
	for rows.Next() {
		var id int64
		var key, status string
		if rows.Scan(&id, &key, &status) == nil {
			switch status {
			case AuditDone:
				doneIDs = append(doneIDs, id)
			case AuditQueued, AuditRunning:
				if fam := roundFamilyOfKey(key); fam != "" && !slices.Contains(waitingNames, fam) {
					waitingNames = append(waitingNames, fam)
				}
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
		if lerr := s.loadFindings(ctx, sa); lerr != nil {
			return nil, "", lerr
		}
		if sa.readNothing() && len(sa.Findings) == 0 {
			continue
		}
		if chosen == nil || (len(chosen.Findings) == 0 && len(sa.Findings) > 0) {
			chosen = sa
		}
	}
	if chosen == nil {
		if len(waitingNames) > 0 && now < councilPatience(review.createdAt, roundAuditAt) {
			return nil, fmt.Sprintf("waiting for multi-model council families (%s) on %s", strings.Join(waitingNames, ", "), review.key), nil
		}
		return nil, "", nil
	}

	// Promote the finished sibling to be the round's canonical audit and clear
	// audit_note so ship/mark/reopen flows all track it cleanly.
	if _, err := s.writeRows(ctx, `UPDATE work_log SET audit_id = ?, audit_note = '', updated_at = ? WHERE id = ?`, chosen.ID, now, review.id); err != nil {
		return nil, "", err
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
// preserves all primary and critical/high findings, marks refuted sibling
// findings rejected so OpenLLMs receives false-positive feedback (Audit #2459.6),
// records cross-audit code_audit_finding_links for bidirectional verdict &
// OpenLLMs /feedback propagation, and records per-family quality_check_runs
// telemetry once (H12).
func (s *Service) settleCouncilSiblings(ctx context.Context, st *stepRow, review *roundRow, b *beforePR, primary *CodeAudit, roundAuditAt, now int64) (waitMsg string, err error) {
	if review == nil || primary == nil {
		return "", nil
	}
	var settled sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT council_settled_at FROM work_log WHERE id = ?`, review.id).Scan(&settled); err != nil {
		return "", err
	}
	if settled.Valid {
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

	rows, err := s.db.R.QueryContext(ctx, `SELECT id, request_key, status, model FROM code_audits WHERE request_key LIKE ? ORDER BY id`, roundFamilyPrefix(review.id))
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
	var runningIDs []int64
	var waitingNames []string
	for rows.Next() {
		var si sibInfo
		var key string
		if rows.Scan(&si.id, &key, &si.status, &si.model) == nil {
			si.family = roundFamilyOfKey(key)
			sibs = append(sibs, si)
			if si.id != primary.ID && (si.status == AuditQueued || si.status == AuditRunning) {
				runningIDs = append(runningIDs, si.id)
				if !slices.Contains(waitingNames, si.family) {
					waitingNames = append(waitingNames, si.family)
				}
			}
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	var deferredPastPatience []string
	if now >= patience {
		deferredPastPatience = s.deferredCouncilFamiliesAtPatience(ctx, st, review, b, primary)
	}
	if len(sibs) == 0 && len(deferred) == 0 && len(deferredPastPatience) == 0 {
		return "", nil
	}

	for _, d := range deferred {
		if !slices.Contains(waitingNames, d) {
			waitingNames = append(waitingNames, d)
		}
	}
	if len(waitingNames) > 0 && now < patience {
		return fmt.Sprintf("waiting for multi-model council families (%s) on %s before aggregating findings", strings.Join(waitingNames, ", "), review.key), nil
	}

	// Past patience: cancel any still-queued/running siblings so they don't
	// linger as orphans after the council settles.
	if len(runningIDs) > 0 {
		for _, id := range runningIDs {
			if _, cerr := s.CancelAudit(ctx, SystemActor(), id); cerr != nil {
				s.log.Info("multi-model council: cancel timed-out sibling", "round", review.id, "audit", id, "err", cerr)
			}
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
		if f.Verdict == VerdictRefuted {
			continue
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

	type refutedSib struct {
		findingID int64
		auditID   int64
	}
	var refutedSibs []refutedSib
	findingRefByID := make(map[int64]string)

	for _, si := range sibs {
		if si.id == primary.ID {
			// Primary is itself a promoted council sibling; already counted above.
			continue
		}
		fam := cmp(cmp(si.family, modelFamilyOf(si.model)), "unknown")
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
		fam = cmp(cmp(cmp(si.family, sa.targetFamily), modelFamilyOf(sa.Model)), "unknown")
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
			if f.Verdict == VerdictRefuted {
				if f.State == "open" && f.rowID > 0 {
					refutedSibs = append(refutedSibs, refutedSib{findingID: f.rowID, auditID: sa.ID})
				}
				continue
			}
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

	for _, fam := range deferredPastPatience {
		telemetry = append(telemetry, sibTelemetry{
			family:      fam,
			status:      pipeline.VerdictSkipped,
			skippedNote: fmt.Sprintf("%s council audit deferred past patience by gateway concurrency cap", fam),
		})
	}

	maxFindings := pipeline.DefaultAggregatorMaxFindings
	if st != nil && primary.projectID > 0 {
		if _, aggCfg, ok := s.councilConfigFor(ctx, st.userID, primary.projectID, primary.Repo); ok && aggCfg.MaxFindings > 0 {
			maxFindings = aggCfg.MaxFindings
		}
	}
	kept, dropped := pipeline.AggregateCouncilFindings(rawInputs, maxFindings)

	settledByUs := false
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
		settledByUs = true

		for _, cl := range kept {
			var canonID int64
			if cl.PrimaryFindingID > 0 {
				canonID = cl.PrimaryFindingID
				orig := primaryByID[canonID]
				newTitle := formatCouncilTitle(cl.Title, cl.Families, cl.Consensus, true)
				newConfirm := cmp(strings.TrimSpace(orig.Confirm), strings.TrimSpace(cl.Confirm))
				newRefers := cmp(strings.TrimSpace(orig.RefersTo), strings.TrimSpace(cl.RefersTo))
				if cl.Severity != orig.Severity || cl.Consensus > 1 ||
					strings.TrimSpace(cl.Problem) != strings.TrimSpace(orig.Problem) ||
					newConfirm != strings.TrimSpace(orig.Confirm) ||
					newRefers != strings.TrimSpace(orig.RefersTo) {
					if _, perr := t.ExecContext(ctx, `UPDATE code_audit_findings SET severity = ?, title = ?, problem = ?, confirm = ?, refers_to = ? WHERE id = ?`,
						cl.Severity, excerpt(newTitle, 200), excerpt(cl.Problem, 4000), excerpt(newConfirm, 2000), excerpt(newRefers, 200), canonID); perr != nil {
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
			}
		}

		// Auto-mark verifier-refuted sibling findings as rejected so OpenLLMs
		// /feedback reports them as false_positives and quality_check_runs
		// reflects them accurately (Audit #2459.6).
		var refutedAuditIDs []int64
		for _, rf := range refutedSibs {
			rres, rerr := t.ExecContext(ctx,
				`UPDATE code_audit_findings
				 SET state = 'rejected', decided_agent = 'waypoint/verifier', decided_at = ?,
				     note = CASE WHEN coalesce(note, '') = '' THEN 'refuted by verifier' ELSE note END
				 WHERE id = ? AND state = 'open'`,
				now, rf.findingID)
			if rerr != nil {
				return rerr
			}
			if n, _ := rres.RowsAffected(); n > 0 && !slices.Contains(refutedAuditIDs, rf.auditID) {
				refutedAuditIDs = append(refutedAuditIDs, rf.auditID)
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

		for _, aid := range refutedAuditIDs {
			if serr := s.syncAuditCheckRunMarks(ctx, t, aid); serr != nil {
				return serr
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if settledByUs {
		if err := s.loadFindings(ctx, primary); err != nil {
			return "", err
		}
		_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(summary, '') FROM code_audits WHERE id = ?`, primary.ID).Scan(&primary.Summary)
	}
	return "", nil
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
