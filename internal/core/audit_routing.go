package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/opencode"
)

const (
	// adaptiveCursorWindow is the rolling lookback over which finished direct
	// Cursor Grok audits are scored for yield-per-weighted-token (WP-2573, WP-ADR178).
	adaptiveCursorWindow = 30 * 24 * time.Hour
	// adaptiveCursorMinSamples is the minimum number of finished triaged audits
	// with non-zero token accounting required per effort variant before
	// comparing yield against the default.
	adaptiveCursorMinSamples = 5
	// adaptiveCursorExploreEvery bounds exploration to one audit in N: an
	// under-sampled trusted Cursor variant is probed only when none of the
	// N-1 audits most recently routed to a trusted Cursor variant went to an
	// under-sampled one, so challengers accumulate real samples and aged-out
	// defaults get re-measured (Audit #5295.2) without a probe repeating
	// while the last one is in flight or awaits triage (Audit #5371.1).
	adaptiveCursorExploreEvery = 10
	// adaptiveCursorSwitchMargin requires a non-default variant's yield to beat
	// the default by at least 10% before switching away, preventing flip-flops
	// on small-batch sampling noise (Audit #5295.21).
	adaptiveCursorSwitchMargin = 0.10
)

type auditWarmLease struct {
	auditID     int64
	model       AgentModel
	warmSession string
	warmUntil   int64
	runnerID    int64
}

// warmLeaseRunnerSQL is the runner holding a lease's warm session, from the
// audit's job rj: 0 when no job is on record, and removedRunnerID when the job
// is but its runner isn't (runner_jobs.runner_id is ON DELETE SET NULL).
const (
	removedRunnerID    = -1
	warmLeaseRunnerSQL = `iif(rj.id IS NULL, 0, coalesce(rj.runner_id, -1))`
)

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

func isTrustedCursorModel(m AgentModel) bool {
	return slices.ContainsFunc(trustedCursorAuditModels, func(c AgentModel) bool {
		return strings.EqualFold(c.CLI, m.CLI) && strings.EqualFold(c.Model, m.Model)
	})
}

func isPrimaryOrReviewAuditPurpose(purpose string) bool {
	return purpose == "" || purpose == AuditReview
}

// isReviewOtherAuditKey reports whether requestKey is a review round's :other
// fallback audit ("review-round:<id>:other"), which explicitly asks for a
// different reviewer than the round already tried.
func isReviewOtherAuditKey(key string) bool {
	id := roundOfKey(key)
	return id > 0 && key == fmt.Sprintf(reviewOtherAuditKey, id)
}

// isReviewerAuditKey reports whether requestKey is a review round's stakes-chosen
// Claude reviewer fallback ("review-round:<id>:reviewer").
func isReviewerAuditKey(key string) bool {
	id := roundOfKey(key)
	return id > 0 && key == fmt.Sprintf(reviewerAuditKey, id)
}

// auditAllowsRouting reports whether an audit participates in default
// warm-cache affinity, cold-cache rotation, and pool-pace reordering.
// Excluded: auxiliary checks, family-targeted audits (council siblings or
// targeted paired PR audits), review-round :other / :reviewer fallbacks, and
// paired second first-head PR audits (:2), each of which requires a specific
// or distinct reviewer rather than reusing or reordering against prior passes.
func auditAllowsRouting(purpose, requestKey, targetFamily string) bool {
	if !isPrimaryOrReviewAuditPurpose(purpose) || strings.TrimSpace(targetFamily) != "" {
		return false
	}
	if isReviewOtherAuditKey(requestKey) || isReviewerAuditKey(requestKey) || isPRAuditSecondKey(requestKey) {
		return false
	}
	return true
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

// branchWarmKey builds a collision-free, opaque warm-cache reuse key for a
// branch audit from the raw (prefix, projectID, repo, branch) tuple. Hashing
// the raw inputs directly (128-bit SHA-256) avoids both lossy character-mapping
// / truncation collisions (e.g. "feat/a b" vs "feat/a-b", long prefixes) and
// leaking private branch names or internal project IDs to external gateways.
func branchWarmKey(prefix string, projectID int64, repo, ref string) string {
	h := sha256.New()
	h.Write([]byte(prefix))
	h.Write([]byte{0})
	h.Write([]byte(strconv.FormatInt(projectID, 10)))
	h.Write([]byte{0})
	h.Write([]byte(strings.ToLower(strings.TrimSpace(repo))))
	h.Write([]byte{0})
	h.Write([]byte(ref))
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return prefix + hex.EncodeToString(sum[:16])
}

// auditWarmKeyFor builds a stable, collision-free, purpose-scoped warm-cache
// reuse key for PR audits ("pr:<prID>"), review-round audits ("round:<issueID>"
// or "pr-review:<prID>"), or branch audits ("branch:<digest>" /
// "branch-review:<digest>"). Scoping by purpose prevents a PR follow-up from
// resuming a review-round session with compactWarmFollowUpPrompt (Audit
// #5295.7). Every returned key is opaque and satisfies ValidWarmKey by
// construction. Auxiliary checks return "".
func auditWarmKeyFor(prID, issueID, projectID int64, repo, target, ref, purpose string) string {
	if !isPrimaryOrReviewAuditPurpose(purpose) {
		return ""
	}
	trimmedRef := strings.TrimSpace(ref)
	if purpose == AuditReview {
		switch {
		case issueID > 0:
			return fmt.Sprintf("round:%d", issueID)
		case prID > 0:
			return fmt.Sprintf("pr-review:%d", prID)
		case target == "branch" && projectID > 0 && trimmedRef != "":
			return branchWarmKey("branch-review:", projectID, repo, trimmedRef)
		default:
			return ""
		}
	}
	switch {
	case prID > 0:
		return fmt.Sprintf("pr:%d", prID)
	case issueID > 0:
		return fmt.Sprintf("round:%d", issueID)
	case target == "branch" && projectID > 0 && trimmedRef != "":
		return branchWarmKey("branch:", projectID, repo, trimmedRef)
	default:
		return ""
	}
}

// reviewRoundKeyMatchSQL matches all review-round audit request keys for
// work_log alias w, derived from the canonical key constants in review_audit.go
// (Audit #5295.16). Kept as a compile-time constant so SQL queries stay static.
const reviewRoundKeyMatchSQL = "(a.id = w.audit_id" +
	" OR a.request_key = printf('" + reviewAuditKey + "', w.id)" +
	" OR a.request_key = printf('" + reviewOtherAuditKey + "', w.id)" +
	" OR a.request_key = printf('" + reviewerAuditKey + "', w.id)" +
	" OR (a.request_key >= printf('" + reviewAuditKey + ":family:', w.id) AND a.request_key < printf('" + reviewAuditKey + ":family;', w.id)))"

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
// families (cross-purpose for cold-cache rotation) and any unexpired warm
// session leases matching rc.purpose (newest first; Audit #5295.7, #5295.16).
func (s *Service) loadAuditPriorState(ctx context.Context, rc auditRoutingContext, nowMS int64) auditPriorState {
	if !isPrimaryOrReviewAuditPurpose(rc.purpose) {
		return auditPriorState{}
	}
	var rows *sql.Rows
	var err error
	switch {
	case rc.prID > 0 && rc.issueID > 0:
		rows, err = s.db.R.QueryContext(ctx, `SELECT a.id, a.purpose, a.model, a.warm_session, a.warm_until, `+warmLeaseRunnerSQL+`
			FROM code_audits a
			LEFT JOIN runner_jobs rj ON rj.id = a.job_id
			WHERE a.status = ? AND a.purpose IN ('', ?) AND a.model != '' AND a.id != ?
			  AND (
				a.pr_id = ?
				OR EXISTS (
					SELECT 1 FROM work_log w
					WHERE w.kind = 'review' AND w.issue_id = ?
					  AND `+reviewRoundKeyMatchSQL+`
				)
			  )
			ORDER BY coalesce(a.finished_at, a.created_at) DESC, a.id DESC
			LIMIT 32`, AuditDone, AuditReview, rc.excludeAuditID, rc.prID, rc.issueID)
	case rc.prID > 0:
		rows, err = s.db.R.QueryContext(ctx, `SELECT a.id, a.purpose, a.model, a.warm_session, a.warm_until, `+warmLeaseRunnerSQL+`
			FROM code_audits a
			LEFT JOIN runner_jobs rj ON rj.id = a.job_id
			WHERE a.pr_id = ? AND a.status = ? AND a.purpose IN ('', ?) AND a.model != '' AND a.id != ?
			ORDER BY coalesce(a.finished_at, a.created_at) DESC, a.id DESC
			LIMIT 32`, rc.prID, AuditDone, AuditReview, rc.excludeAuditID)
	case rc.issueID > 0:
		rows, err = s.db.R.QueryContext(ctx, `SELECT DISTINCT a.id, a.purpose, a.model, a.warm_session, a.warm_until, `+warmLeaseRunnerSQL+`, coalesce(a.finished_at, a.created_at) AS at
			FROM code_audits a
			LEFT JOIN runner_jobs rj ON rj.id = a.job_id
			JOIN work_log w ON w.kind = 'review' AND w.issue_id = ?
			  AND `+reviewRoundKeyMatchSQL+`
			WHERE a.status = ? AND a.purpose IN ('', ?) AND a.model != '' AND a.id != ?
			ORDER BY at DESC, a.id DESC
			LIMIT 32`, rc.issueID, AuditDone, AuditReview, rc.excludeAuditID)
	case rc.target == "branch" && rc.projectID > 0 && rc.repo != "" && rc.ref != "":
		rows, err = s.db.R.QueryContext(ctx, `SELECT a.id, a.purpose, a.model, a.warm_session, a.warm_until, `+warmLeaseRunnerSQL+`
			FROM code_audits a
			LEFT JOIN runner_jobs rj ON rj.id = a.job_id
			WHERE a.project_id = ? AND a.repo = ? COLLATE NOCASE AND a.target = 'branch' AND a.ref = ?
			  AND a.status = ? AND a.purpose IN ('', ?) AND a.model != '' AND a.id != ?
			ORDER BY coalesce(a.finished_at, a.created_at) DESC, a.id DESC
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
		var id, warmUntil, runnerID, ignoredAt int64
		var rowPurpose, model, warmSession string
		var scanErr error
		if hasAtCol {
			scanErr = rows.Scan(&id, &rowPurpose, &model, &warmSession, &warmUntil, &runnerID, &ignoredAt)
		} else {
			scanErr = rows.Scan(&id, &rowPurpose, &model, &warmSession, &warmUntil, &runnerID)
		}
		if scanErr != nil {
			continue
		}
		if fam := modelFamilyOf(model); fam != "" && !slices.Contains(out.priorFamilies, fam) {
			out.priorFamilies = append(out.priorFamilies, fam)
		}
		warmSession = strings.TrimSpace(warmSession)
		if rowPurpose == rc.purpose && runnerID != removedRunnerID && warmSession != "" && warmUntil > nowMS && warmSessionRE.MatchString(warmSession) {
			if m, perr := parseAuditModel(model); perr == nil && WarmAuditCLISupported(m.CLI) {
				out.warmLeases = append(out.warmLeases, auditWarmLease{
					auditID:     id,
					model:       m,
					warmSession: warmSession,
					warmUntil:   warmUntil,
					runnerID:    runnerID,
				})
			}
		}
	}
	return out
}

// selectAdaptiveCursorModel chooses ONE direct-Cursor effort variant from
// trustedCursorAuditModels based on rolling measured effective yield per
// weighted token: (confirmed + fixed findings) / weightedCursorTokens over the
// last 30 days (WP-2573, WP-ADR178).
//
// Two things are measured, and kept apart (Audit #5371.1):
//   - Yield samples: finished audits whose findings are all triaged. Audits
//     with still-untriaged ('open') findings are left out until triaged so
//     pending triage does not depress yield (Audit #5295.6).
//   - Routing history: every audit that went to a trusted Cursor variant,
//     whatever became of it (queued, running, failed, finished, triaged or
//     not). adaptiveCursorProbeDue paces exploration on this, so a probe is
//     one audit in adaptiveCursorExploreEvery however long its answer or its
//     triage takes; the yield samples alone stand still meanwhile and cannot
//     pace anything.
//
// It returns two choices, which the caller keeps apart (Audit #5381.2):
//   - model: the variant audits run on by measured yield. Leaving the default
//     requires beating its yield by adaptiveCursorSwitchMargin (Audit
//     #5295.21); a default that aged out does not snap back blindly (Audit
//     #5295.2). It does not depend on what was routed lately, so it is the
//     same for an audit and for its fallback slots.
//   - probe: an under-sampled variant due an exploration probe, so challengers
//     accumulate real data and aged-out defaults get re-sampled (Audit
//     #5295.2); the zero AgentModel when none is due. A probe is for an audit
//     that runs Cursor first: placed in a slot the audit may never reach it
//     explores nothing (routeAuditChain).
//
// Never cascades high -> medium.
func (s *Service) selectAdaptiveCursorModel(ctx context.Context, ownerID int64, now time.Time) (model, probe AgentModel) {
	if len(cursorAuditChain) == 0 {
		return AgentModel{}, AgentModel{}
	}
	def := cursorAuditChain[0]
	if len(trustedCursorAuditModels) <= 1 {
		return def, AgentModel{}
	}
	if now.IsZero() {
		now = s.now()
	}
	sinceMS := now.Add(-adaptiveCursorWindow).UnixMilli()
	nowMS := now.UnixMilli()

	// Derive the SQL model filter directly from trustedCursorAuditModels via a
	// JSON parameter (json_each) so future trusted Cursor variants are counted
	// automatically without dynamic SQL string concatenation (Audit #5295.17).
	trustedNames := make([]string, len(trustedCursorAuditModels))
	for i, cand := range trustedCursorAuditModels {
		trustedNames[i] = strings.ToLower(auditModelName(cand))
	}
	modelsJSON, err := json.Marshal(trustedNames)
	if err != nil {
		return def, AgentModel{}
	}

	const query = `SELECT a.id, lower(a.model), a.tokens,
			coalesce(sum(CASE WHEN f.state IN ('confirmed', 'fixed') THEN 1 ELSE 0 END), 0)
		FROM code_audits a
		LEFT JOIN code_audit_findings f ON f.audit_id = a.id
			AND (f.origin_audit_id IS NULL OR f.origin_audit_id = a.id)
		WHERE a.status = ?
		  AND lower(a.model) IN (SELECT value FROM json_each(?))
		  AND coalesce(a.finished_at, a.created_at) >= ?
		  AND coalesce(a.finished_at, a.created_at) <= ?
		  AND (? = 0 OR a.owner_id = ?)
		GROUP BY a.id
		HAVING coalesce(sum(CASE WHEN f.state = 'open' THEN 1 ELSE 0 END), 0) = 0`

	rows, err := s.db.R.QueryContext(ctx, query, AuditDone, string(modelsJSON), sinceMS, nowMS, ownerID, ownerID)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "audit routing: read adaptive cursor metrics", "owner", ownerID, "err", err)
		} else {
			s.log.DebugContext(ctx, "audit routing: adaptive cursor metrics fallback to default", "owner", ownerID, "err", err)
		}
		return def, AgentModel{}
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
	// Close before the routing-history read below so the two never hold a
	// read connection each.
	rows.Close()

	// Periodic exploration: probe the least-sampled under-sampled variant so
	// challengers and aged-out defaults accumulate real samples (Audit
	// #5295.2), at most one audit in adaptiveCursorExploreEvery. Whether a
	// probe is due is read from what audits ran on, not from the yield
	// samples: those do not move while a probe is running or its findings
	// await triage, so pacing on them sent every audit to the probe until
	// triage landed (Audit #5371.1).
	var least *stat
	var underSampled []string
	for _, cand := range trustedCursorAuditModels {
		key := strings.ToLower(auditModelName(cand))
		st := stats[key]
		if st == nil || st.audits >= adaptiveCursorMinSamples {
			continue
		}
		underSampled = append(underSampled, key)
		if least == nil || st.audits < least.audits {
			least = st
		}
	}
	if least != nil && s.adaptiveCursorProbeDue(ctx, ownerID, sinceMS, nowMS, string(modelsJSON), underSampled) {
		s.log.DebugContext(ctx, "audit routing: under-sampled cursor variant due a probe", "owner", ownerID, "model", auditModelName(least.model), "samples", least.audits)
		probe = least.model
	}

	defKey := strings.ToLower(auditModelName(def))
	defStat := stats[defKey]
	if defStat == nil || defStat.audits < adaptiveCursorMinSamples || defStat.weightedTokens <= 0 {
		// If the default completely aged out (0 samples) while another variant
		// has an active winning sample set, keep the active winner instead of
		// snapping back blindly (Audit #5295.2); exploration above still
		// periodically re-samples the default.
		if defStat == nil || defStat.audits == 0 {
			best := def
			bestYield := 0.0
			for _, cand := range trustedCursorAuditModels {
				key := strings.ToLower(auditModelName(cand))
				if key == defKey {
					continue
				}
				st := stats[key]
				if st == nil || st.audits < adaptiveCursorMinSamples || st.weightedTokens <= 0 || st.effective <= 0 {
					continue
				}
				yield := float64(st.effective) / st.weightedTokens
				if yield > bestYield {
					best = cand
					bestYield = yield
				}
			}
			if best != def {
				s.log.DebugContext(ctx, "audit routing: keeping active adaptive cursor variant with aged-out default", "owner", ownerID, "model", auditModelName(best), "yield", bestYield)
				return best, probe
			}
		}
		return def, probe
	}
	defYield := float64(defStat.effective) / defStat.weightedTokens
	minChallengerYield := defYield * (1 + adaptiveCursorSwitchMargin)
	best := def
	bestYield := minChallengerYield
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
	if best != def {
		s.log.DebugContext(ctx, "audit routing: selected adaptive cursor variant", "owner", ownerID, "model", auditModelName(best), "yield", bestYield, "default_yield", defYield)
	}
	return best, probe
}

// adaptiveCursorRanOnSQL is true of a code_audits row a that went to one of
// the models in a JSON list of lower-case names (bound three times):
//   - one answered it;
//   - one is the chain entry it is at (slot): the entry a queued or running
//     audit is on, and the one a finished audit ended on;
//   - one has an attempt on it that a runner job was queued for (not one
//     passed over as spent, held or without a runner).
//
// A chain entry the audit never reached is none of these. A Cursor variant
// demoted behind gateway/audit, which then answers, was named by the chain
// and never ran (Audit #5381.2).
const adaptiveCursorRanOnSQL = `(lower(a.model) IN (SELECT value FROM json_each(?))
	OR EXISTS (
		SELECT 1 FROM json_each(CASE WHEN json_valid(a.models) THEN a.models ELSE '[]' END) e
		WHERE e.key = a.slot
		  AND lower(coalesce(json_extract(e.value, '$.cli'), '') || '/' || coalesce(json_extract(e.value, '$.model'), ''))
			IN (SELECT value FROM json_each(?)))
	OR EXISTS (
		SELECT 1 FROM json_each(CASE WHEN json_valid(a.attempts) THEN a.attempts ELSE '[]' END) t
		WHERE coalesce(json_extract(t.value, '$.job'), 0) > 0
		  AND lower(coalesce(json_extract(t.value, '$.model'), '')) IN (SELECT value FROM json_each(?))))`

// adaptiveCursorProbeDue reports whether the next audit that runs Cursor first
// may probe an under-sampled trusted Cursor variant: only when the
// adaptiveCursorExploreEvery-1 audits that most recently went to a trusted
// Cursor variant (in the window, for this owner) exist and none of them went
// to an under-sampled one.
//
// An audit goes to a variant from the moment it is requested with the variant
// first in its chain, or once it falls over to it, and stays counted whatever
// happens to it: still queued or running, failed over to another model,
// cancelled, or finished with findings nobody has triaged yet
// (adaptiveCursorRanOnSQL). A probe therefore holds the next one off for the
// following adaptiveCursorExploreEvery-1 such audits even though it has not
// produced a yield sample, and a probe that never produces one (the variant
// keeps failing, its findings are never triaged) is retried at that pace, not
// on every audit (Audit #5371.1). An audit whose chain names a variant only in
// a slot it never reached, or passed over without queuing a job for it (the
// pool spent or held, no runner for it), is not counted, as an audit or as a
// probe: it spent nothing of the pool and explored nothing (Audit #5381.2).
// While the variant audits normally run on is itself under-sampled, nothing is
// probed: there is no measured yield to compare a challenger with yet.
//
// trustedJSON is the JSON list of lower-case trusted Cursor model names;
// underSampled holds the under-sampled ones, named the same way.
func (s *Service) adaptiveCursorProbeDue(ctx context.Context, ownerID, sinceMS, nowMS int64, trustedJSON string, underSampled []string) bool {
	const need = adaptiveCursorExploreEvery - 1
	underJSON, err := json.Marshal(underSampled)
	if err != nil {
		return false
	}
	// Newest first by id: ids rise with the order audits were requested in.
	const query = `SELECT ` + adaptiveCursorRanOnSQL + `
		FROM code_audits a
		WHERE a.created_at >= ? AND a.created_at <= ?
		  AND (? = 0 OR a.owner_id = ?)
		  AND ` + adaptiveCursorRanOnSQL + `
		ORDER BY a.id DESC
		LIMIT ?`
	under := string(underJSON)
	rows, err := s.db.R.QueryContext(ctx, query, under, under, under, sinceMS, nowMS, ownerID, ownerID, trustedJSON, trustedJSON, trustedJSON, need)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "audit routing: read adaptive cursor routing history", "owner", ownerID, "err", err)
		}
		return false
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var onUnderSampled bool
		if rows.Scan(&onUnderSampled) != nil || onUnderSampled {
			return false
		}
		seen++
	}
	if rows.Err() != nil {
		return false
	}
	return seen >= need
}

// adaptiveCursorSlot is the index of chain's built-in Cursor slot, the one
// selectAdaptiveCursorModel chooses the effort variant of: its only direct
// Cursor entry, when that is a trusted variant. -1 when the chain has none, or
// names Cursor models of its own.
func adaptiveCursorSlot(chain []AgentModel) int {
	if len(cursorAuditChain) == 0 {
		return -1
	}
	cursorCount := 0
	slotIdx := -1
	for i, m := range chain {
		if strings.EqualFold(m.CLI, "cursor") {
			cursorCount++
			if isTrustedCursorModel(m) {
				slotIdx = i
			}
		}
	}
	if cursorCount != 1 {
		return -1
	}
	return slotIdx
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

// localPoolFiveHourTightPct marks a local metered pool's 5-hour window as tight
// once it comes within cursorBehindMarginPct (10 pts, cursor_quota.go) of
// DefaultAutopilotFiveHourMax (90%, autopilot.go), so routing avoids steering
// additional cold audits into a pool about to hit its 5-hour pause.
const localPoolFiveHourTightPct = DefaultAutopilotFiveHourMax - cursorBehindMarginPct

// localPoolPace summarizes a non-Cursor metered CLI pool's current pace
// relative to its rolling even-pace line (headroom = WeekEven - WeekPercent).
// The ±cursorBehindMarginPct (10 pts, defined in cursor_quota.go) soft band
// sits inside DefaultAutopilotWeekAhead (15 pts, autopilot.go) so routing
// treats a pool approaching its weekly ahead-of-pace pause as tight before it
// hits a hard hold.
type localPoolPace struct {
	known    bool
	ahead    bool
	behind   bool
	headroom float64
}

func (s *Service) localPoolPaceFor(ctx context.Context, ownerID int64, m AgentModel, now time.Time) localPoolPace {
	if ownerID == 0 || m.CLI == GatewayCLI {
		return localPoolPace{}
	}
	pool := auditQuotaPool(m)
	if pool == "" {
		return localPoolPace{}
	}
	p, err := s.readQuotaPoolQ(ctx, s.db.R, ownerID, pool, now)
	if err != nil || p == nil {
		return localPoolPace{}
	}
	fiveTight := p.FiveHour != nil && *p.FiveHour >= localPoolFiveHourTightPct
	if p.QuotaUnknown || p.WeekPercent == nil || p.WeekEven == nil {
		if fiveTight {
			return localPoolPace{known: true, ahead: true}
		}
		return localPoolPace{}
	}
	headroom := *p.WeekEven - *p.WeekPercent
	return localPoolPace{
		known:    true,
		ahead:    headroom < -cursorBehindMarginPct || fiveTight,
		behind:   headroom > cursorBehindMarginPct && !fiveTight,
		headroom: headroom,
	}
}

// warmLeasePoolAllowed reports whether m's provider pool is allowed to be
// promoted ahead of other models for warm-cache affinity (not spent, Cursor
// not ahead/exhausted, and no metered pool quota hold). Delegates shared
// spent/exhausted/hold checks to warmResumeAllowedForRun so both gates stay in
// sync.
func (s *Service) warmLeasePoolAllowed(ctx context.Context, ownerID, projectID int64, m AgentModel, cursorPace PoolPace, now time.Time) bool {
	if strings.EqualFold(m.CLI, "cursor") && cursorPace.Kind == PoolPaceAhead {
		return false
	}
	return s.warmResumeAllowedForRun(ctx, ownerID, projectID, m, cursorPace, now)
}

// warmResumeAllowedForRun reports whether an already-chosen non-gateway audit
// slot m may reuse its unexpired warm worktree/session when dispatching. Unlike
// warmLeasePoolAllowed (which decides whether to promote m ahead of gateway or
// other models), PoolPaceAhead must NOT strip ResumeSession from a Cursor job
// that is already going to run: forcing a cold run multiplies token burn instead
// of saving quota (WP-2839). Only an actually exhausted/spent or quota-held
// pool withholds resume.
func (s *Service) warmResumeAllowedForRun(ctx context.Context, ownerID, projectID int64, m AgentModel, cursorPace PoolPace, now time.Time) bool {
	if s.auditModelSpent(ctx, ownerID, m, now) {
		return false
	}
	if strings.EqualFold(m.CLI, "cursor") && cursorPace.Kind == PoolPaceExhausted {
		return false
	}
	if pool := auditQuotaPool(m); pool != "" && ownerID != 0 {
		if hold, err := s.poolQuotaHoldFor(ctx, s.db.R, ownerID, projectID, pool); err == nil && hold != nil {
			return false
		}
	}
	return true
}

// warmLeaseEligible reports whether a prior warm CLI lease may be prioritized
// and resumed for this audit pass.
func (s *Service) warmLeaseEligible(ctx context.Context, wl auditWarmLease, chain []AgentModel, rc auditRoutingContext, cursorPace PoolPace, now time.Time) bool {
	if !auditAllowsRouting(rc.purpose, rc.requestKey, rc.targetFamily) {
		return false
	}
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
	if !s.warmLeasePoolAllowed(ctx, rc.ownerID, rc.projectID, wl.model, cursorPace, now) {
		return false
	}
	if rc.ownerID != 0 && s.auditRunnersWhy(ctx, rc.ownerID, []AgentModel{wl.model}) != "" {
		return false
	}
	if rc.ownerID != 0 && wl.runnerID != 0 && !s.runnerCanTakeAuditModelOnline(ctx, rc.ownerID, wl.runnerID, wl.model) {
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
	if err != nil || len(all) == 0 || !slices.ContainsFunc(all, func(r *Runner) bool { return r.Online }) {
		return true
	}
	needs := jobNeeds{kind: JobAudit, cli: m.CLI}
	switch {
	case m.CLI == GatewayCLI:
		needs = jobNeeds{kind: JobAudit, feature: FeatureGatewayAudit}
	case m.CLI == "opencode" && opencode.IsOpenLLMs(m.Model):
		needs.feature = FeatureOpenLLMs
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
// reviewed earlier heads of this PR/issue/branch behind fresh, eligible
// families (and untargeted gateway/audit). A model that fails canPromote
// (author-family exclusion, competence bar, spent/held quota, or offline
// runner) is never promoted ahead of eligible models (Audit #5295.4). Never
// leaves the chain empty.
func rotateColdFamilies(chain []AgentModel, priorFamilies []string, keepCursorFirst bool, canPromote func(AgentModel) bool) []AgentModel {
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
		eligible := canPromote == nil || canPromote(m)
		if (fam != "" && slices.Contains(priorFamilies, fam)) || !eligible {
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
//  1. Adaptive Cursor effort selection from measured yield-per-weighted-token,
//     and, for an audit that ends up running Cursor first, the periodic probe
//     of an under-sampled effort variant.
//  2. Warm-cache affinity on repeat passes when a prior reviewer's session is
//     warm, competent, not spent, and not ahead-of-pace/exhausted.
//  3. Cold-cache cross-family rotation on repeat passes when no warm session is
//     eligible (demoting priorFamilies behind fresh competent eligible families).
//  4. Pool-pace throttling via CursorQuotaPace (PoolPaceExhausted always demotes
//     Cursor; PoolPaceAhead demotes Cursor on routine/follow-up/non-high-stakes
//     passes; PoolPaceEndOfPeriodSurplus keeps Cursor prioritized).
//
// Explicit user --model chains, explicit admin st.Models / ClaudeSonnetFirst
// chains, targeted council chains, and auxiliary checks (AuditFootprint,
// AuditCheck, etc.) are never overridden.
func (s *Service) routeAuditChain(ctx context.Context, chain []AgentModel, rc auditRoutingContext) []AgentModel {
	if len(chain) == 0 || rc.explicitChain || !auditAllowsRouting(rc.purpose, rc.requestKey, rc.targetFamily) {
		return chain
	}
	now := s.now()
	nowMS := now.UnixMilli()

	// The chain is routed with the variant audits run on by measured yield in
	// its Cursor slot. A probe of an under-sampled variant is put in only at
	// the end, and only if Cursor still runs first (probeCursorFirst).
	out := slices.Clone(chain)
	var probe AgentModel
	if slot := adaptiveCursorSlot(out); slot >= 0 {
		var best AgentModel
		if best, probe = s.selectAdaptiveCursorModel(ctx, rc.ownerID, now); best.CLI != "" {
			out[slot] = best
		}
	}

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
				res := promoteWarmModel(out, wl.model)
				s.log.DebugContext(ctx, "audit routing: warm-cache affinity", "pr", rc.prID, "issue", rc.issueID, "model", auditModelName(wl.model))
				return res
			}
		}
	}

	exclude := auditFamilyExclude(rc.weakest, rc.authorModel)
	canPromote := func(m AgentModel) bool {
		if !modelMeetsCompetenceBar(m, rc.weakest) {
			return false
		}
		if m.CLI != GatewayCLI {
			if gatewayExcludes(exclude, auditModelName(m)) {
				return false
			}
			if s.auditModelSpent(ctx, rc.ownerID, m, now) {
				return false
			}
			if pool := auditQuotaPool(m); pool != "" && rc.ownerID != 0 {
				if hold, err := s.poolQuotaHoldFor(ctx, s.db.R, rc.ownerID, rc.projectID, pool); err == nil && hold != nil {
					return false
				}
			}
		}
		return s.hasOnlineAuditRunnerForModel(ctx, rc.ownerID, m)
	}
	// For cold-cache rotation away from a behind-pace Cursor pool, do not
	// promote an ahead-of-pace metered CLI pool (e.g. Claude) ahead of Cursor
	// (WP-2839): free/gateway models can still rotate normally.
	canRotatePromote := func(m AgentModel) bool {
		if !canPromote(m) {
			return false
		}
		if cursorPace.Kind == PoolPaceBehind && m.CLI != GatewayCLI && auditQuotaPool(m) != "" {
			if s.localPoolPaceFor(ctx, rc.ownerID, m, now).ahead {
				return false
			}
		}
		return true
	}

	cursorSurplus := len(cursorAuditChain) > 0 &&
		cursorPace.Kind == PoolPaceEndOfPeriodSurplus &&
		!s.auditModelSpent(ctx, rc.ownerID, AgentModel{CLI: "cursor"}, now) &&
		!gatewayExcludes(exclude, auditModelName(cursorAuditChain[0]))

	// Cold-cache cross-family rotation on repeat passes when no warm session is
	// eligible.
	if isRepeat && len(prior.priorFamilies) > 0 {
		out = rotateColdFamilies(out, prior.priorFamilies, cursorSurplus, canRotatePromote)
		s.log.DebugContext(ctx, "audit routing: cold-cache rotation", "pr", rc.prID, "issue", rc.issueID, "prior_families", prior.priorFamilies)
	}

	// Pool-pace integration for direct-Cursor pools.
	if chainHasCLI(out, "cursor") {
		highStakesFirst := rc.weakest == trustedAuditBar && !isRepeat
		switch cursorPace.Kind {
		case PoolPaceExhausted:
			out = demoteCursorModels(out, rc.weakest, canPromote)
			s.log.DebugContext(ctx, "audit routing: cursor exhausted demotion", "pr", rc.prID, "issue", rc.issueID)
		case PoolPaceAhead:
			if !highStakesFirst {
				out = demoteCursorModels(out, rc.weakest, canPromote)
				s.log.DebugContext(ctx, "audit routing: cursor ahead-of-pace demotion", "pr", rc.prID, "issue", rc.issueID)
			}
		case PoolPaceEndOfPeriodSurplus:
			if cursorSurplus {
				out = promoteCursorModels(out)
				s.log.DebugContext(ctx, "audit routing: cursor end-of-period surplus promotion", "pr", rc.prID, "issue", rc.issueID)
			}
		}
	}

	return probeCursorFirst(out, probe)
}

// probeCursorFirst puts probe, the under-sampled Cursor variant due an
// exploration probe (selectAdaptiveCursorModel), in a routed chain's Cursor
// slot when that slot runs first. Behind another model (cold-cache rotation,
// an ahead-of-pace or exhausted pool) the slot keeps the variant audits
// normally run on: the audit most likely never reaches it, so a probe there
// would explore nothing, and it stays the right fallback if it is reached
// (Audit #5381.2). A warm session is resumed on its own model and is not
// probed either (routeAuditChain returns before this).
func probeCursorFirst(chain []AgentModel, probe AgentModel) []AgentModel {
	if probe.CLI == "" || adaptiveCursorSlot(chain) != 0 {
		return chain
	}
	out := slices.Clone(chain)
	out[0] = probe
	return out
}

// hasCustomAdminAuditModels reports whether an admin configured an explicit
// custom model list or pinned ClaudeSonnetFirst (which routing must not
// override; Audit #5295.4).
func (s *Service) hasCustomAdminAuditModels(ctx context.Context) (bool, error) {
	st, err := readAuditModelSettings(ctx, s.db.R)
	if err != nil {
		return false, err
	}
	return len(st.Models) > 0 || st.ClaudeSonnetFirst, nil
}

// hasGatewayAttemptInRound reports whether a already recorded a gateway
// attempt in its current retry round (used to drop soft prior-family gateway
// excludes on the immediate retry after no_model_at_bar/excluded_model;
// Audit #5295.3).
func hasGatewayAttemptInRound(a *CodeAudit) bool {
	if a == nil {
		return false
	}
	for _, x := range a.Attempts {
		if x.Round == a.Retries && isGatewayAttempt(x) {
			return true
		}
	}
	return false
}

// jobHadSoftPriorFamilyExclude reports whether jobID's runner_jobs.input
// carried at least one soft prior-family exclude glob beyond a's mandatory
// author-family exclude list (Audit #5295.3).
func (s *Service) jobHadSoftPriorFamilyExclude(ctx context.Context, jobID int64, a *CodeAudit) bool {
	if jobID == 0 || a == nil {
		return false
	}
	var raw string
	if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(input, '') FROM runner_jobs WHERE id = ?`, jobID).Scan(&raw); err != nil || raw == "" {
		return false
	}
	var in AgentJob
	if json.Unmarshal([]byte(raw), &in) != nil || len(in.GatewayPriorFamilies) == 0 || len(in.GatewayExclude) == 0 {
		return false
	}
	mandatory := authorFamilyExclude(a)
	for _, g := range gatewayExcludeForFamilies(in.GatewayPriorFamilies[:1]) {
		if slices.Contains(in.GatewayExclude, g) && !slices.Contains(mandatory, g) {
			return true
		}
	}
	return false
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

func (s *Service) auditRoutingContextFor(ctx context.Context, a *CodeAudit) auditRoutingContext {
	if a == nil {
		return auditRoutingContext{}
	}
	var prID int64
	if a.PRID != nil {
		prID = *a.PRID
	}
	return auditRoutingContext{
		ownerID:        a.ownerID,
		projectID:      a.projectID,
		repo:           a.Repo,
		target:         a.Target,
		ref:            a.Ref,
		prID:           prID,
		issueID:        s.auditIssueID(ctx, a),
		requestKey:     a.requestKey,
		purpose:        a.Purpose,
		weakest:        a.Weakest,
		overRef:        a.overRef,
		authorModel:    a.authorModel,
		targetFamily:   a.targetFamily,
		excludeAuditID: a.ID,
	}
}

// applyAuditJobRouting enriches an audit's AgentJob right before enqueue in
// advanceAuditNow:
//   - Non-gateway CLIs receive WarmKey on 1st and repeat passes, plus
//     ResumeSession (and preferred warmRunnerID) when an active, eligible warm
//     lease matches m.
//   - Gateway jobs receive GatewayPurpose, GatewayWarmKey, GatewayPriorFamilies,
//     and (on cold untargeted gateway/audit below trustedAuditBar on the first
//     retry pass) prior-family exclusion when it still leaves a known family.
func (s *Service) applyAuditJobRouting(ctx context.Context, a *CodeAudit, m AgentModel, in *AgentJob, exclude *[]string) int64 {
	if a == nil || in == nil {
		return 0
	}
	now := s.now()
	nowMS := now.UnixMilli()
	rc := s.auditRoutingContextFor(ctx, a)
	warmKey := auditWarmKeyFor(rc.prID, rc.issueID, a.projectID, a.Repo, a.Target, a.Ref, a.Purpose)

	allowWarm := auditAllowsRouting(a.Purpose, a.requestKey, a.targetFamily)

	if m.CLI == GatewayCLI {
		in.GatewayPurpose = auditGatewayPurpose(a)
		if !allowWarm {
			return 0
		}
		in.GatewayWarmKey = warmKey
		prior := s.loadAuditPriorState(ctx, rc, nowMS)
		// Forward a warm session only when the same eligibility gate the
		// non-gateway path applies still holds (pool not spent, Cursor
		// not ahead/exhausted, Claude not held, runner available), so the
		// gateway is never hinted to resume on a withheld model.
		var cursorPace PoolPace
		var cursorPaceLoaded bool
		for _, wl := range prior.warmLeases {
			if strings.EqualFold(wl.model.CLI, "cursor") && !cursorPaceLoaded {
				cursorPace = s.CursorQuotaPace(ctx, a.ownerID, now)
				cursorPaceLoaded = true
			}
			if s.warmLeaseEligible(ctx, wl, []AgentModel{wl.model}, rc, cursorPace, now) {
				in.GatewayWarmSession = wl.warmSession
				break
			}
		}
		if len(prior.priorFamilies) > 0 {
			in.GatewayPriorFamilies = prior.priorFamilies
			// Only soft-exclude the single most recent prior family on the
			// first gateway attempt in round 0 (never cumulatively across
			// all historical passes), and retry without it if the gateway
			// returns no_model_at_bar or excluded_model (Audit #5295.3).
			if exclude != nil && a.targetFamily == "" && a.Weakest != trustedAuditBar && m.Model == gatewayAuditModel && a.Retries == 0 && !hasGatewayAttemptInRound(a) {
				*exclude = mergeGatewayExcludeKeepingKnownFamily(*exclude, prior.priorFamilies[:1])
			}
		}
		return 0
	}

	if !allowWarm || warmKey == "" || !WarmAuditCLISupported(m.CLI) || auditModelFailedBefore(a, m) {
		return 0
	}
	prior := s.loadAuditPriorState(ctx, rc, nowMS)
	raw, _ := json.Marshal(*in)
	var matchingLease *auditWarmLease
	for i := range prior.warmLeases {
		wl := &prior.warmLeases[i]
		if !strings.EqualFold(wl.model.CLI, m.CLI) || !strings.EqualFold(wl.model.Model, m.Model) {
			continue
		}
		if wl.runnerID != 0 && !s.runnerCanTakeOnline(ctx, a.ownerID, wl.runnerID, JobAudit, raw) {
			continue
		}
		matchingLease = wl
		break
	}
	if matchingLease == nil {
		// No unexpired warm lease on record for this model (a first pass, or
		// the earlier one failed, was unreadable or has expired): pass WarmKey
		// and explicit WarmTTLSecs with no ResumeSession, so the runner runs
		// cold and retains a warm lease on success. It resumes nothing it
		// still holds under the key unless ResumeSession names it (Audit
		// #5381.3).
		in.WarmKey = warmKey
		in.WarmTTLSecs = WarmAuditDefaultTTLSecs(m.CLI)
		return 0
	}
	// A warm lease exists for this model: if the pool is actually spent,
	// exhausted, or quota-held, withhold ResumeSession and WarmKey. Note that
	// PoolPaceAhead does NOT withhold resume on an already-dispatched Cursor
	// job, because running cold multiplies Cursor token burn (WP-2839).
	var cursorPace PoolPace
	if strings.EqualFold(m.CLI, "cursor") {
		cursorPace = s.CursorQuotaPace(ctx, a.ownerID, now)
	}
	if !s.warmResumeAllowedForRun(ctx, a.ownerID, a.projectID, m, cursorPace, now) {
		return 0
	}
	in.WarmKey = warmKey
	in.ResumeSession = matchingLease.warmSession
	in.WarmTTLSecs = WarmAuditDefaultTTLSecs(m.CLI)
	return matchingLease.runnerID
}

const (
	// cursorYieldAttemptPrefix marks a Cursor slot skipped so a healthier or
	// fresher local fallback (or gateway retry) runs instead of burning
	// ahead-of-pace or repeated cold Cursor quota (WP-2839).
	cursorYieldAttemptPrefix = "cursor yielded: "
	// cursorCriticalUsedPct is the Cursor utilization level above which even a
	// warm Cursor session yields to an on-pace (not just behind-pace) healthy
	// local pool so remaining quota stays reserved for high-stakes first passes.
	cursorCriticalUsedPct = 85.0
)

type cursorYieldKind int

const (
	cursorYieldNone cursorYieldKind = iota
	cursorYieldNextSlot
	cursorYieldLocal
	cursorYieldEndChain
)

type cursorYieldDecision struct {
	kind       cursorYieldKind
	targetSlot int
	fallback   AgentModel
	waiver     familyWaiver
	reason     string
	outage     bool
}

// cursorYieldPolicy is whether, and on what terms, a direct-Cursor slot gives
// way to another model right now.
type cursorYieldPolicy struct {
	cursorPace         PoolPace
	priorFamilies      []string
	grokSeen           bool
	hasWarmCursor      bool
	requireFreshFamily bool
	requireBehindLocal bool
	acceptAheadLocal   bool
	whyLabel           string
	outage             bool
}

func (s *Service) cursorYieldPolicyFor(ctx context.Context, a *CodeAudit, repo *stepRepo, m AgentModel, now time.Time) (cursorYieldPolicy, bool) {
	var p cursorYieldPolicy
	if a == nil || !strings.EqualFold(m.CLI, "cursor") || a.explicitModels || !auditAllowsRouting(a.Purpose, a.requestKey, a.targetFamily) {
		return p, false
	}
	if adaptiveCursorSlot(a.chain) < 0 {
		return p, false
	}
	if custom, err := s.hasCustomAdminAuditModels(ctx); err != nil || custom {
		return p, false
	}
	p.cursorPace = s.CursorQuotaPace(ctx, a.ownerID, now)
	if p.cursorPace.Kind == PoolPaceEndOfPeriodSurplus {
		return p, false
	}

	rc := s.auditRoutingContextFor(ctx, a)
	prior := s.loadAuditPriorState(ctx, rc, now.UnixMilli())
	isRepeat := a.overRef != "" || len(prior.priorFamilies) > 0 || len(prior.warmLeases) > 0
	p.priorFamilies = prior.priorFamilies
	p.grokSeen = slices.Contains(prior.priorFamilies, "grok")
	if !auditModelFailedBefore(a, m) {
		raw, _ := json.Marshal(auditJobForSlot(a, repo, m))
		for _, wl := range prior.warmLeases {
			if strings.EqualFold(wl.model.CLI, m.CLI) && strings.EqualFold(wl.model.Model, m.Model) &&
				(wl.runnerID == 0 || s.runnerCanTakeOnline(ctx, a.ownerID, wl.runnerID, JobAudit, raw)) {
				p.hasWarmCursor = true
				break
			}
		}
	}
	highStakesFirst := a.Weakest == trustedAuditBar && !isRepeat

	switch p.cursorPace.Kind {
	case PoolPaceExhausted:
		p.acceptAheadLocal = true
		p.whyLabel = "pool exhausted"
		p.outage = true
	case PoolPaceAhead:
		if highStakesFirst {
			return p, false
		}
		if p.hasWarmCursor {
			if p.cursorPace.UsedPct < cursorCriticalUsedPct {
				p.requireBehindLocal = true
			}
			p.whyLabel = "ahead of pace"
		} else {
			if p.grokSeen && p.cursorPace.UsedPct >= cursorCriticalUsedPct {
				p.acceptAheadLocal = true
			}
			if p.grokSeen {
				p.whyLabel = "ahead of pace on cold repeat"
			} else {
				p.whyLabel = "ahead of pace"
			}
		}
	case PoolPaceBehind:
		if !p.grokSeen || p.hasWarmCursor {
			return p, false
		}
		p.requireFreshFamily = true
		p.whyLabel = "cold repeat rotation"
	default: // PoolPaceOnPace, PoolPaceUnknown
		if !p.grokSeen || p.hasWarmCursor {
			return p, false
		}
		p.requireFreshFamily = true
		p.whyLabel = "cold repeat rotation"
	}

	return p, true
}

// cursorSubstituteOK reports whether cand may take a Cursor slot's place under
// p, whether as the yield's own choice or as the fallback after that choice
// failed.
func (s *Service) cursorSubstituteOK(ctx context.Context, a *CodeAudit, p cursorYieldPolicy, cand AgentModel, now time.Time) bool {
	if auditModelFailedBefore(a, cand) {
		return false
	}
	if p.requireFreshFamily && slices.Contains(p.priorFamilies, modelFamilyOf(auditModelName(cand))) {
		return false
	}
	lp := s.localPoolPaceFor(ctx, a.ownerID, cand, now)
	if p.requireBehindLocal && !lp.behind {
		return false
	}
	return p.acceptAheadLocal || !lp.ahead
}

// cursorYieldAction decides whether an unspent direct-Cursor slot in
// advanceAuditNow should yield to a healthier or fresher alternative instead
// of burning Cursor quota (WP-2839):
//   - PoolPaceExhausted: skip whenever another runnable slot, local fallback,
//     or earlier gateway attempt exists.
//   - PoolPaceEndOfPeriodSurplus: never yield (use remaining quota before reset).
//   - PoolPaceAhead: preserve high-stakes first passes; on warm repeat passes,
//     keep the warm Cursor discount over scarce/on-pace cold local pools unless
//     a behind-pace local pool exists (or Cursor >= 85% used and an on-pace
//     local pool exists); on routine first passes and cold repeats, yield to
//     any eligible healthy local fallback, or wait to retry transient busy
//     gateway errors on early retry rounds of cold repeats.
//   - PoolPaceBehind: keep 1st passes and warm repeats; on cold repeats, only
//     yield to a fresh-family local pool that is not ahead of pace.
//   - PoolPaceOnPace / PoolPaceUnknown: keep 1st passes and warm repeats; on
//     cold repeats, yield to a fresh-family non-ahead-of-pace local pool so
//     follow-ups get multi-family diversity without burning Cursor quota.
func (s *Service) cursorYieldAction(ctx context.Context, a *CodeAudit, repo *stepRepo, m AgentModel, gatewayPassedOver bool, now time.Time) cursorYieldDecision {
	// An audit sent back to Cursor because nothing else answered stays there.
	if cursorRecalled(a) {
		return cursorYieldDecision{}
	}
	p, ok := s.cursorYieldPolicyFor(ctx, a, repo, m, now)
	if !ok {
		return cursorYieldDecision{}
	}
	candOK := func(cand AgentModel) bool { return s.cursorSubstituteOK(ctx, a, p, cand, now) }

	// Target A: another runnable slot already follows m in a.chain.
	if a.Slot < len(a.chain)-1 {
		curPool := auditSpentPoolKey(m.CLI, m.Model)
		exclude := authorFamilyExclude(a)
		for idx := a.Slot + 1; idx < len(a.chain); idx++ {
			next := a.chain[idx]
			if next.CLI != GatewayCLI {
				if auditSpentPoolKey(next.CLI, next.Model) == curPool {
					continue
				}
				nextName := auditModelName(next)
				if !nonGatewayModelMeetsBar(next, a.Weakest) {
					continue
				}
				if gatewayExcludes(exclude, nextName) {
					continue
				}
				if s.roundHasSiblingModelAudit(ctx, a, nextName) {
					continue
				}
				if a.Purpose == "" {
					peer := s.prAuditPeerState(ctx, a)
					if peer.fam == modelFamilyOf(nextName) ||
						(peer.deferWait && !gatewayExcludes(peer.peerJobExclude, nextName)) {
						continue
					}
				}
				if !candOK(next) {
					continue
				}
			}
			if s.slotModelRunnable(ctx, a, repo, next, now) {
				return cursorYieldDecision{
					kind:       cursorYieldNextSlot,
					targetSlot: idx,
					reason:     cursorYieldAttemptPrefix + p.whyLabel + "; trying " + auditModelName(next) + " instead",
					outage:     p.outage,
				}
			}
		}
	}

	// Target B: yield to an eligible healthy local fallback when no runnable
	// eligible slot follows m in a.chain.
	{
		var waiver familyWaiver
		if p.cursorPace.Kind == PoolPaceExhausted || p.cursorPace.Kind == PoolPaceAhead {
			waiver = auditFamilyWaiver(a, false, gatewayPassedOver)
			if waiver == "" {
				waiver = priorGatewayWaiver(a)
			}
		}
		if cand, ok := s.pickLocalAuditFallbackRanked(ctx, a, repo, waiver, p.priorFamilies, true, candOK, now); ok {
			return cursorYieldDecision{
				kind:     cursorYieldLocal,
				fallback: cand,
				waiver:   waiver,
				reason:   cursorYieldAttemptPrefix + p.whyLabel + "; yielding to " + auditModelName(cand),
				outage:   p.outage,
			}
		}
	}

	// Target C: no local fallback is ready right now, but gateway/audit failed
	// with a transient busy error on an early retry round. On a cold repeat
	// while Cursor is ahead of pace (or anytime Cursor is exhausted), defer to
	// gateway retry rather than burning scarce Cursor quota on a brief rate limit.
	hasBusyGateway := slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool {
		return x.Round == a.Retries && isGatewayAttempt(x) && (x.Outcome == "busy" || x.GatewayError == GatewayStalled)
	})
	if p.cursorPace.Kind == PoolPaceExhausted {
		hasEarlierGW := slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool {
			return x.Round == a.Retries && isGatewayAttempt(x) && x.Outcome != "unavailable" && x.Outcome != "skipped"
		})
		if hasEarlierGW {
			return cursorYieldDecision{
				kind:   cursorYieldEndChain,
				reason: cursorYieldAttemptPrefix + p.whyLabel + "; skipping after gateway attempt",
				outage: true,
			}
		}
	}
	if p.cursorPace.Kind == PoolPaceAhead && p.grokSeen && !p.hasWarmCursor && hasBusyGateway && a.Retries < auditMaxRetries {
		return cursorYieldDecision{
			kind:   cursorYieldEndChain,
			reason: cursorYieldAttemptPrefix + p.whyLabel + "; retrying gateway/audit before spending Cursor quota",
			outage: true,
		}
	}

	return cursorYieldDecision{}
}

// cursorRecallAttemptPrefix marks the attempt that sends an audit back to the
// Cursor slot it yielded, as no substitute answered (WP-2839).
const cursorRecallAttemptPrefix = "cursor recalled: "

func isCursorRecall(x AuditAttempt) bool {
	return x.Outcome == "skipped" && strings.HasPrefix(x.Error, cursorRecallAttemptPrefix)
}

func cursorRecalled(a *CodeAudit) bool {
	return a != nil && slices.ContainsFunc(a.Attempts, isCursorRecall)
}

// settledBeforeRecall reports whether name had its turn in this retry round
// before the audit went back to Cursor, so the chain doesn't run it again on
// its way past the recalled slot.
func settledBeforeRecall(a *CodeAudit, name string) bool {
	i := slices.IndexFunc(a.Attempts, isCursorRecall)
	return i >= 0 && slices.ContainsFunc(a.Attempts[:i], func(x AuditAttempt) bool {
		return x.Round == a.Retries && strings.EqualFold(x.Model, name) && x.Outcome != "" && x.Outcome != "skipped"
	})
}

// recallableCursorSlot is the index in a.chain of a Cursor model that yielded,
// has not been asked since, and can run now; -1 when there is none. A yield
// prefers another model, it doesn't drop Cursor: an audit goes back to this
// slot rather than end without an answer, once. *repo is a's, read into it
// when nil.
func (s *Service) recallableCursorSlot(ctx context.Context, a *CodeAudit, repo **stepRepo, now time.Time) int {
	if a == nil || cursorRecalled(a) {
		return -1
	}
	idx := slices.IndexFunc(a.chain, func(m AgentModel) bool {
		if !strings.EqualFold(m.CLI, "cursor") || auditModelFailedBefore(a, m) {
			return false
		}
		return slices.ContainsFunc(a.Attempts, func(x AuditAttempt) bool {
			return strings.EqualFold(x.Model, auditModelName(m)) && x.Outcome == "skipped" && strings.HasPrefix(x.Error, cursorYieldAttemptPrefix)
		})
	})
	if idx < 0 || s.CursorQuotaPace(ctx, a.ownerID, now).Kind == PoolPaceExhausted {
		return -1
	}
	if *repo == nil {
		f, err := s.forgeByID(ctx, a.forgeID)
		if err != nil {
			s.log.WarnContext(ctx, "read an audit's forge to return it to Cursor", "audit", a.ID, "repo", a.Repo, "err", err)
			return -1
		}
		*repo = &stepRepo{Forge: f, Repo: a.Repo}
	}
	if !s.slotModelRunnable(ctx, a, *repo, a.chain[idx], now) {
		return -1
	}
	return idx
}

// noteCursorRecall records that a goes back to its yielded Cursor slot idx.
func (s *Service) noteCursorRecall(ctx context.Context, a *CodeAudit, idx int) {
	name := auditModelName(a.chain[idx])
	a.Attempts = append(a.Attempts, AuditAttempt{Model: name, Round: a.Retries, Outcome: "skipped",
		Error: cursorRecallAttemptPrefix + "no substitute answered; asking " + name + " after all", At: s.nowMS()})
	s.log.InfoContext(ctx, "returning an audit to the Cursor slot it yielded", "audit", a.ID, "model", name)
}

// recallYieldedCursor queues a at the Cursor slot it yielded, if it has one to
// go back to, in place of ending it.
func (s *Service) recallYieldedCursor(ctx context.Context, a *CodeAudit) bool {
	var repo *stepRepo
	idx := s.recallableCursorSlot(ctx, a, &repo, s.now())
	if idx < 0 {
		return false
	}
	s.noteCursorRecall(ctx, a, idx)
	s.requeueAudit(ctx, a, idx, a.Retries, nil)
	return true
}
