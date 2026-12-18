package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// adaptiveCursorWindow is the rolling lookback over which finished direct
	// Cursor Grok audits are scored for yield-per-weighted-token (WP-2573, WP-ADR178).
	adaptiveCursorWindow = 30 * 24 * time.Hour
	// adaptiveCursorMinSamples is the minimum number of finished audits with
	// non-zero token accounting required per effort variant before deviating
	// from cursorAuditChain[0].
	adaptiveCursorMinSamples = 5
)

type auditWarmLease struct {
	auditID     int64
	model       AgentModel
	warmSession string
	warmUntil   int64
}

type auditPriorState struct {
	priorFamilies []string
	warmLeases    []auditWarmLease
}

type auditRoutingContext struct {
	ownerID        int64
	projectID      int64
	repo           string
	target         string
	ref            string
	prID           int64
	issueID        int64
	requestKey     string
	purpose        string
	weakest        string
	overRef        string
	authorModel    string
	targetFamily   string
	excludeAuditID int64
	explicitChain  bool
}

func warmAuditCLISupportedCore(cli string) bool {
	c := strings.ToLower(strings.TrimSpace(cli))
	return c == "cursor" || c == claudeCLI
}

func isTrustedCursorModel(m AgentModel) bool {
	return slices.ContainsFunc(trustedCursorAuditModels, func(c AgentModel) bool {
		return strings.EqualFold(c.CLI, m.CLI) && strings.EqualFold(c.Model, m.Model)
	})
}

func isPrimaryOrReviewAuditPurpose(purpose string) bool {
	return purpose == "" || purpose == AuditReview
}

func auditGatewayPurpose(a *CodeAudit) string {
	if a == nil || strings.TrimSpace(a.Purpose) == "" {
		return "audit"
	}
	p := strings.ToLower(strings.TrimSpace(a.Purpose))
	if !gatewayPurposeRE.MatchString(p) {
		return "audit"
	}
	return p
}

// sanitizeWarmKey normalizes raw into a key accepted by warmKeyRE, returning
// "" if nothing valid remains.
func sanitizeWarmKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(raw), 200))
	for _, r := range raw {
		if b.Len() >= 200 {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("._:/@-", r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	s := strings.TrimLeftFunc(b.String(), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	})
	if len(s) > 200 {
		s = s[:200]
	}
	if !warmKeyRE.MatchString(s) {
		return ""
	}
	return s
}

// auditWarmKeyFor builds a stable warm-cache reuse key for PR audits
// ("pr:<prID>"), review-round audits ("round:<issueID>"), or branch audits
// ("branch:<projectID>:<branch>"). Auxiliary checks return "".
func auditWarmKeyFor(prID, issueID, projectID int64, target, ref, purpose string) string {
	if !isPrimaryOrReviewAuditPurpose(purpose) {
		return ""
	}
	switch {
	case prID > 0:
		return fmt.Sprintf("pr:%d", prID)
	case issueID > 0:
		return fmt.Sprintf("round:%d", issueID)
	case target == "branch" && projectID > 0 && strings.TrimSpace(ref) != "":
		return sanitizeWarmKey(fmt.Sprintf("branch:%d:%s", projectID, strings.TrimSpace(ref)))
	default:
		return ""
	}
}

func (s *Service) auditIssueID(ctx context.Context, a *CodeAudit) int64 {
	if a == nil {
		return 0
	}
	roundID := roundOfKey(a.requestKey)
	if roundID == 0 {
		return 0
	}
	var issueID int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(issue_id, 0) FROM work_log WHERE id = ?`, roundID).Scan(&issueID); err != nil {
		if readFault(err) && !errors.Is(err, sql.ErrNoRows) {
			s.log.WarnContext(ctx, "audit routing: read round issue id", "audit", a.ID, "round", roundID, "err", err)
		}
		return 0
	}
	return issueID
}

// loadAuditPriorState loads earlier finished primary/review audits for the
// same PR, review issue, or branch, returning their unique canonical model
// families and any unexpired warm session leases (newest first).
func (s *Service) loadAuditPriorState(ctx context.Context, rc auditRoutingContext, nowMS int64) auditPriorState {
	if !isPrimaryOrReviewAuditPurpose(rc.purpose) {
		return auditPriorState{}
	}
	var rows *sql.Rows
	var err error
	switch {
	case rc.prID > 0 && rc.issueID > 0:
		rows, err = s.db.R.QueryContext(ctx, `SELECT a.id, a.model, a.warm_session, a.warm_until
			FROM code_audits a
			WHERE a.status = ? AND a.purpose IN ('', ?) AND a.model != '' AND a.id != ?
			  AND (
				a.pr_id = ?
				OR EXISTS (
					SELECT 1 FROM work_log w
					WHERE w.kind = 'review' AND w.issue_id = ?
					  AND (a.id = w.audit_id
						OR a.request_key = printf('review-round:%d', w.id)
						OR a.request_key = printf('review-round:%d:other', w.id)
						OR a.request_key = printf('review-round:%d:sonnet', w.id)
						OR a.request_key LIKE printf('review-round:%d:family:%%', w.id))
				)
			  )
			ORDER BY coalesce(a.finished_at, a.created_at) DESC, a.id DESC
			LIMIT 32`, AuditDone, AuditReview, rc.excludeAuditID, rc.prID, rc.issueID)
	case rc.prID > 0:
		rows, err = s.db.R.QueryContext(ctx, `SELECT id, model, warm_session, warm_until
			FROM code_audits
			WHERE pr_id = ? AND status = ? AND purpose IN ('', ?) AND model != '' AND id != ?
			ORDER BY coalesce(finished_at, created_at) DESC, id DESC
			LIMIT 32`, rc.prID, AuditDone, AuditReview, rc.excludeAuditID)
	case rc.issueID > 0:
		rows, err = s.db.R.QueryContext(ctx, `SELECT DISTINCT a.id, a.model, a.warm_session, a.warm_until, coalesce(a.finished_at, a.created_at) AS at
			FROM code_audits a
			JOIN work_log w ON w.kind = 'review' AND w.issue_id = ?
			  AND (a.id = w.audit_id
				OR a.request_key = printf('review-round:%d', w.id)
				OR a.request_key = printf('review-round:%d:other', w.id)
				OR a.request_key = printf('review-round:%d:sonnet', w.id)
				OR a.request_key LIKE printf('review-round:%d:family:%%', w.id))
			WHERE a.status = ? AND a.purpose IN ('', ?) AND a.model != '' AND a.id != ?
			ORDER BY at DESC, a.id DESC
			LIMIT 32`, rc.issueID, AuditDone, AuditReview, rc.excludeAuditID)
	case rc.target == "branch" && rc.projectID > 0 && rc.repo != "" && rc.ref != "":
		rows, err = s.db.R.QueryContext(ctx, `SELECT id, model, warm_session, warm_until
			FROM code_audits
			WHERE project_id = ? AND repo = ? COLLATE NOCASE AND target = 'branch' AND ref = ?
			  AND status = ? AND purpose IN ('', ?) AND model != '' AND id != ?
			ORDER BY coalesce(finished_at, created_at) DESC, id DESC
			LIMIT 32`, rc.projectID, rc.repo, rc.ref, AuditDone, AuditReview, rc.excludeAuditID)
	default:
		return auditPriorState{}
	}
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "audit routing: load prior audits", "pr", rc.prID, "issue", rc.issueID, "err", err)
		}
		return auditPriorState{}
	}
	defer rows.Close()

	var out auditPriorState
	hasAtCol := rc.prID == 0 && rc.issueID > 0
	for rows.Next() {
		var id, warmUntil, ignoredAt int64
		var model, warmSession string
		var scanErr error
		if hasAtCol {
			scanErr = rows.Scan(&id, &model, &warmSession, &warmUntil, &ignoredAt)
		} else {
			scanErr = rows.Scan(&id, &model, &warmSession, &warmUntil)
		}
		if scanErr != nil {
			continue
		}
		if fam := modelFamilyOf(model); fam != "" && !slices.Contains(out.priorFamilies, fam) {
			out.priorFamilies = append(out.priorFamilies, fam)
		}
		warmSession = strings.TrimSpace(warmSession)
		if warmSession != "" && warmUntil > nowMS && warmSessionRE.MatchString(warmSession) {
			if m, perr := parseAuditModel(model); perr == nil && warmAuditCLISupportedCore(m.CLI) {
				out.warmLeases = append(out.warmLeases, auditWarmLease{
					auditID:     id,
					model:       m,
					warmSession: warmSession,
					warmUntil:   warmUntil,
				})
			}
		}
	}
	return out
}

// selectAdaptiveCursorModel chooses ONE direct-Cursor Grok effort variant from
// trustedCursorAuditModels based on rolling measured effective yield per
// weighted token: (confirmed + fixed findings) / weightedCursorTokens over the
// last 30 days (WP-2573, WP-ADR178).
//
// Requires at least adaptiveCursorMinSamples finished audits with non-zero
// token accounting for both the default (cursorAuditChain[0]) and a challenger
// before switching away from default. Never cascades high -> medium.
func (s *Service) selectAdaptiveCursorModel(ctx context.Context, ownerID int64, now time.Time) AgentModel {
	def := cursorAuditChain[0]
	if now.IsZero() {
		now = s.now()
	}
	sinceMS := now.Add(-adaptiveCursorWindow).UnixMilli()
	nowMS := now.UnixMilli()

	rows, err := s.db.R.QueryContext(ctx, `SELECT a.id, lower(a.model), a.tokens,
			coalesce(sum(CASE WHEN f.state IN ('confirmed', 'fixed') THEN 1 ELSE 0 END), 0)
		FROM code_audits a
		LEFT JOIN code_audit_findings f ON f.audit_id = a.id
			AND (f.origin_audit_id IS NULL OR f.origin_audit_id = a.id)
		WHERE a.status = ?
		  AND lower(a.model) LIKE 'cursor/grok-4.7-%'
		  AND coalesce(a.finished_at, a.created_at) >= ?
		  AND coalesce(a.finished_at, a.created_at) <= ?
		  AND (? = 0 OR a.owner_id = ?)
		GROUP BY a.id`,
		AuditDone, sinceMS, nowMS, ownerID, ownerID)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "audit routing: read adaptive cursor metrics", "owner", ownerID, "err", err)
		}
		return def
	}
	defer rows.Close()

	type stat struct {
		model          AgentModel
		audits         int
		effective      int
		weightedTokens float64
	}
	stats := make(map[string]*stat, len(trustedCursorAuditModels))
	for _, cand := range trustedCursorAuditModels {
		key := strings.ToLower(auditModelName(cand))
		stats[key] = &stat{model: cand}
	}

	for rows.Next() {
		var id int64
		var model, tokensStr string
		var effective int
		if rows.Scan(&id, &model, &tokensStr, &effective) != nil {
			continue
		}
		st := stats[model]
		if st == nil {
			continue
		}
		w := weightedCursorTokens(tokensStr)
		if w <= 0 {
			continue
		}
		st.audits++
		st.effective += effective
		st.weightedTokens += w
	}

	defKey := strings.ToLower(auditModelName(def))
	defStat := stats[defKey]
	if defStat == nil || defStat.audits < adaptiveCursorMinSamples || defStat.weightedTokens <= 0 {
		return def
	}
	best := def
	bestYield := float64(defStat.effective) / defStat.weightedTokens
	for _, cand := range trustedCursorAuditModels {
		key := strings.ToLower(auditModelName(cand))
		if key == defKey {
			continue
		}
		st := stats[key]
		if st == nil || st.audits < adaptiveCursorMinSamples || st.weightedTokens <= 0 {
			continue
		}
		yield := float64(st.effective) / st.weightedTokens
		if yield > bestYield {
			best = cand
			bestYield = yield
		}
	}
	return best
}

// adaptiveDefaultAuditChain returns defaultAuditChain(ctx) with the single
// built-in Cursor slot substituted by selectAdaptiveCursorModel when no custom
// admin st.Models chain is configured.
func (s *Service) adaptiveDefaultAuditChain(ctx context.Context, ownerID int64) []AgentModel {
	chain := s.defaultAuditChain(ctx)
	st, err := readAuditModelSettings(ctx, s.db.R)
	if err != nil || len(st.Models) > 0 {
		return chain
	}
	return s.applyAdaptiveCursorToChain(ctx, chain, ownerID, s.now())
}

func (s *Service) applyAdaptiveCursorToChain(ctx context.Context, chain []AgentModel, ownerID int64, now time.Time) []AgentModel {
	cursorCount := 0
	defaultIdx := -1
	for i, m := range chain {
		if m.CLI == "cursor" {
			cursorCount++
			if strings.EqualFold(m.Model, cursorAuditChain[0].Model) {
				defaultIdx = i
			}
		}
	}
	if cursorCount != 1 || defaultIdx < 0 {
		return chain
	}
	best := s.selectAdaptiveCursorModel(ctx, ownerID, now)
	if strings.EqualFold(best.Model, chain[defaultIdx].Model) {
		return chain
	}
	out := slices.Clone(chain)
	out[defaultIdx] = best
	return out
}

func modelInChain(chain []AgentModel, m AgentModel) bool {
	return slices.ContainsFunc(chain, func(x AgentModel) bool {
		return strings.EqualFold(x.CLI, m.CLI) && strings.EqualFold(x.Model, m.Model)
	})
}

func chainHasCLI(chain []AgentModel, cli string) bool {
	return slices.ContainsFunc(chain, func(x AgentModel) bool {
		return strings.EqualFold(x.CLI, cli)
	})
}

// warmLeaseEligible reports whether a prior warm CLI lease may be prioritized
// and resumed for this audit pass.
func (s *Service) warmLeaseEligible(ctx context.Context, wl auditWarmLease, chain []AgentModel, rc auditRoutingContext, cursorPace PoolPace, now time.Time) bool {
	inChain := modelInChain(chain, wl.model)
	equivCursor := wl.model.CLI == "cursor" && isTrustedCursorModel(wl.model) && chainHasCLI(chain, "cursor")
	if !inChain && !equivCursor {
		return false
	}
	if !nonGatewayModelMeetsBar(wl.model, rc.weakest) {
		return false
	}
	if gatewayExcludes(auditFamilyExclude(rc.weakest, rc.authorModel), auditModelName(wl.model)) {
		return false
	}
	if s.auditModelSpent(ctx, rc.ownerID, wl.model, now) {
		return false
	}
	if wl.model.CLI == "cursor" {
		if cursorPace.Kind == PoolPaceAhead || cursorPace.Kind == PoolPaceExhausted {
			return false
		}
	}
	if strings.EqualFold(wl.model.CLI, claudeCLI) && rc.ownerID != 0 {
		if hold, err := s.claudeQuotaHoldFor(ctx, s.db.R, rc.ownerID, rc.projectID); err == nil && hold != nil {
			return false
		}
	}
	if rc.ownerID != 0 && s.auditRunnersWhy(ctx, rc.ownerID, []AgentModel{wl.model}) != "" {
		return false
	}
	return true
}

// promoteWarmModel places wm at the front of chain without duplicating wm or
// leaving a second direct-Cursor effort entry in the chain (no effort cascade).
func promoteWarmModel(chain []AgentModel, wm AgentModel) []AgentModel {
	out := make([]AgentModel, 0, len(chain)+1)
	out = append(out, wm)
	for _, m := range chain {
		if strings.EqualFold(m.CLI, wm.CLI) && strings.EqualFold(m.Model, wm.Model) {
			continue
		}
		if wm.CLI == "cursor" && strings.EqualFold(m.CLI, "cursor") {
			continue
		}
		out = append(out, m)
	}
	return out
}

func modelMeetsCompetenceBar(m AgentModel, weakest string) bool {
	if m.CLI == GatewayCLI {
		return true
	}
	return nonGatewayModelMeetsBar(m, weakest)
}

func (s *Service) hasOnlineAuditRunnerForModel(ctx context.Context, ownerID int64, m AgentModel) bool {
	if ownerID == 0 {
		return true
	}
	all, err := s.ownerRunners(ctx, ownerID)
	if err != nil || len(all) == 0 {
		return true
	}
	needs := jobNeeds{kind: JobAudit, cli: m.CLI}
	if m.CLI == GatewayCLI {
		needs = jobNeeds{kind: JobAudit, feature: FeatureGatewayAudit}
	}
	return slices.ContainsFunc(all, func(r *Runner) bool {
		return r.Online && runnerCanTake(r, needs)
	})
}

// demoteCursorModels stably moves direct-Cursor entries behind any other
// competent, runnable entries in chain. Never empties chain.
func demoteCursorModels(chain []AgentModel, weakest string, canPromote func(AgentModel) bool) []AgentModel {
	var other, cursor []AgentModel
	for _, m := range chain {
		if strings.EqualFold(m.CLI, "cursor") {
			cursor = append(cursor, m)
		} else if modelMeetsCompetenceBar(m, weakest) && (canPromote == nil || canPromote(m)) {
			other = append(other, m)
		} else {
			cursor = append(cursor, m)
		}
	}
	if len(other) == 0 || len(cursor) == 0 {
		return chain
	}
	return append(other, cursor...)
}

// promoteCursorModels stably moves direct-Cursor entries ahead of other models
// (used during PoolPaceEndOfPeriodSurplus when Cursor is not spent).
func promoteCursorModels(chain []AgentModel) []AgentModel {
	var cursor, other []AgentModel
	for _, m := range chain {
		if strings.EqualFold(m.CLI, "cursor") {
			cursor = append(cursor, m)
		} else {
			other = append(other, m)
		}
	}
	if len(cursor) == 0 || len(other) == 0 {
		return chain
	}
	return append(cursor, other...)
}

// rotateColdFamilies stably demotes models whose canonical family already
// reviewed earlier heads of this PR/issue/branch behind fresh families (and
// untargeted gateway/audit). Never leaves the chain empty.
func rotateColdFamilies(chain []AgentModel, priorFamilies []string, keepCursorFirst bool) []AgentModel {
	if len(priorFamilies) == 0 || len(chain) <= 1 {
		return chain
	}
	var fresh, seen []AgentModel
	for _, m := range chain {
		if keepCursorFirst && strings.EqualFold(m.CLI, "cursor") {
			fresh = append(fresh, m)
			continue
		}
		fam := ""
		if m.CLI != GatewayCLI || !isGatewayRouteModel(m) {
			fam = modelFamilyOf(auditModelName(m))
		}
		if fam != "" && slices.Contains(priorFamilies, fam) {
			seen = append(seen, m)
		} else {
			fresh = append(fresh, m)
		}
	}
	if len(fresh) == 0 || len(seen) == 0 {
		return chain
	}
	return append(fresh, seen...)
}

// routeAuditChain applies WP-2573 / WP-ADR178 routing to a default (non-explicit)
// audit chain:
//  1. Adaptive Cursor effort selection from measured yield-per-weighted-token.
//  2. Warm-cache affinity on repeat passes when a prior reviewer's session is
//     warm, competent, not spent, and not ahead-of-pace/exhausted.
//  3. Cold-cache cross-family rotation on repeat passes when no warm session is
//     eligible (demoting priorFamilies behind fresh competent families).
//  4. Pool-pace throttling via CursorQuotaPace (PoolPaceExhausted always demotes
//     Cursor; PoolPaceAhead demotes Cursor on routine/follow-up/non-high-stakes
//     passes; PoolPaceEndOfPeriodSurplus keeps Cursor prioritized).
//
// Explicit user --model chains, explicit admin st.Models chains, targeted
// council chains, and auxiliary checks (AuditFootprint, AuditCheck, etc.) are
// never overridden.
func (s *Service) routeAuditChain(ctx context.Context, chain []AgentModel, rc auditRoutingContext) []AgentModel {
	if len(chain) == 0 || rc.explicitChain || rc.targetFamily != "" || !isPrimaryOrReviewAuditPurpose(rc.purpose) {
		return chain
	}
	now := s.now()
	nowMS := now.UnixMilli()

	out := s.applyAdaptiveCursorToChain(ctx, slices.Clone(chain), rc.ownerID, now)

	var cursorPace PoolPace
	if chainHasCLI(out, "cursor") {
		cursorPace = s.CursorQuotaPace(ctx, rc.ownerID, now)
	}

	prior := s.loadAuditPriorState(ctx, rc, nowMS)
	isRepeat := rc.overRef != "" || len(prior.priorFamilies) > 0 || len(prior.warmLeases) > 0

	// Warm-cache affinity on repeat passes: prioritize and resume the newest
	// eligible warm session before cold rotation or demotion.
	if isRepeat && len(prior.warmLeases) > 0 {
		for _, wl := range prior.warmLeases {
			if s.warmLeaseEligible(ctx, wl, out, rc, cursorPace, now) {
				return promoteWarmModel(out, wl.model)
			}
		}
	}

	cursorSurplus := cursorPace.Kind == PoolPaceEndOfPeriodSurplus &&
		!s.auditModelSpent(ctx, rc.ownerID, AgentModel{CLI: "cursor"}, now) &&
		!gatewayExcludes(auditFamilyExclude(rc.weakest, rc.authorModel), auditModelName(cursorAuditChain[0]))

	// Cold-cache cross-family rotation on repeat passes when no warm session is
	// eligible.
	if isRepeat && len(prior.priorFamilies) > 0 {
		out = rotateColdFamilies(out, prior.priorFamilies, cursorSurplus)
	}

	// Pool-pace integration for direct-Cursor pools.
	if chainHasCLI(out, "cursor") {
		highStakesFirst := rc.weakest == trustedAuditBar && !isRepeat
		canPromote := func(m AgentModel) bool {
			return s.hasOnlineAuditRunnerForModel(ctx, rc.ownerID, m)
		}
		switch cursorPace.Kind {
		case PoolPaceExhausted:
			out = demoteCursorModels(out, rc.weakest, canPromote)
		case PoolPaceAhead:
			if !highStakesFirst {
				out = demoteCursorModels(out, rc.weakest, canPromote)
			}
		case PoolPaceEndOfPeriodSurplus:
			if cursorSurplus {
				out = promoteCursorModels(out)
			}
		}
	}

	return out
}

func (s *Service) hasCustomAdminAuditModels(ctx context.Context) (bool, error) {
	st, err := readAuditModelSettings(ctx, s.db.R)
	if err != nil {
		return false, err
	}
	return len(st.Models) > 0, nil
}

func auditModelFailedBefore(a *CodeAudit, m AgentModel) bool {
	if a == nil {
		return false
	}
	want := auditModelName(m)
	for _, att := range a.Attempts {
		if strings.EqualFold(att.Model, want) && att.Outcome != "" && att.Outcome != "skipped" {
			return true
		}
	}
	return false
}

// mergeGatewayExcludeKeepingKnownFamily merges family exclude globs into
// exclude (up to the gateway's 32-glob cap) only if at least one canonical
// family in gatewayFamilies remains unexcluded.
func mergeGatewayExcludeKeepingKnownFamily(exclude []string, families []string) []string {
	globs := gatewayExcludeForFamilies(families)
	if len(globs) == 0 {
		return exclude
	}
	merged := slices.Clone(exclude)
	for _, g := range globs {
		if !slices.Contains(merged, g) && len(merged) < 32 {
			merged = append(merged, g)
		}
	}
	hasRemainingKnown := false
	for _, f := range gatewayFamilies {
		if !gatewayExcludes(merged, f.name) {
			hasRemainingKnown = true
			break
		}
	}
	if !hasRemainingKnown {
		return exclude
	}
	return merged
}

// applyAuditJobRouting enriches an audit's AgentJob right before enqueue in
// advanceAuditNow:
//   - Non-gateway CLIs receive WarmKey on 1st and repeat passes, plus
//     ResumeSession when an active, eligible warm lease matches m.
//   - Gateway jobs receive GatewayPurpose, GatewayWarmKey, GatewayPriorFamilies,
//     and (on cold untargeted gateway/audit below trustedAuditBar on the first
//     retry pass) prior-family exclusion when it still leaves a known family.
func (s *Service) applyAuditJobRouting(ctx context.Context, a *CodeAudit, m AgentModel, in *AgentJob, exclude *[]string) {
	if a == nil || in == nil {
		return
	}
	now := s.now()
	nowMS := now.UnixMilli()
	var prID int64
	if a.PRID != nil {
		prID = *a.PRID
	}
	issueID := s.auditIssueID(ctx, a)
	warmKey := auditWarmKeyFor(prID, issueID, a.projectID, a.Target, a.Ref, a.Purpose)
	rc := auditRoutingContext{
		ownerID:        a.ownerID,
		projectID:      a.projectID,
		repo:           a.Repo,
		target:         a.Target,
		ref:            a.Ref,
		prID:           prID,
		issueID:        issueID,
		requestKey:     a.requestKey,
		purpose:        a.Purpose,
		weakest:        a.Weakest,
		overRef:        a.overRef,
		authorModel:    a.authorModel,
		targetFamily:   a.targetFamily,
		excludeAuditID: a.ID,
	}

	if m.CLI == GatewayCLI {
		in.GatewayPurpose = auditGatewayPurpose(a)
		in.GatewayWarmKey = warmKey
		if isPrimaryOrReviewAuditPurpose(a.Purpose) {
			prior := s.loadAuditPriorState(ctx, rc, nowMS)
			if len(prior.priorFamilies) > 0 {
				in.GatewayPriorFamilies = prior.priorFamilies
				if exclude != nil && a.targetFamily == "" && a.Weakest != trustedAuditBar && m.Model == gatewayAuditModel && a.Retries == 0 {
					*exclude = mergeGatewayExcludeKeepingKnownFamily(*exclude, prior.priorFamilies)
				}
			}
		}
		return
	}

	if warmKey == "" {
		return
	}
	in.WarmKey = warmKey
	if !warmAuditCLISupportedCore(m.CLI) || auditModelFailedBefore(a, m) {
		return
	}
	prior := s.loadAuditPriorState(ctx, rc, nowMS)
	if len(prior.warmLeases) == 0 {
		return
	}
	if s.auditModelSpent(ctx, a.ownerID, m, now) {
		return
	}
	if m.CLI == "cursor" {
		pace := s.CursorQuotaPace(ctx, a.ownerID, now)
		if pace.Kind == PoolPaceAhead || pace.Kind == PoolPaceExhausted {
			return
		}
	}
	if strings.EqualFold(m.CLI, claudeCLI) && a.ownerID != 0 {
		if hold, err := s.claudeQuotaHoldFor(ctx, s.db.R, a.ownerID, a.projectID); err == nil && hold != nil {
			return
		}
	}
	for _, wl := range prior.warmLeases {
		if strings.EqualFold(wl.model.CLI, m.CLI) && strings.EqualFold(wl.model.Model, m.Model) {
			in.ResumeSession = wl.warmSession
			return
		}
	}
}
