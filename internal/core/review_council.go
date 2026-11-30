package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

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

// roundIndexInRun returns the 1-based review round index for this run/issue.
func (s *Service) roundIndexInRun(ctx context.Context, review *roundRow) int {
	if review == nil {
		return 1
	}
	var n int
	var err error
	if review.runID.Valid {
		err = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM work_log WHERE kind = 'review' AND run_id = ? AND id <= ?`, review.runID.Int64, review.id).Scan(&n)
	} else {
		err = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ? AND run_id IS NULL AND id <= ?`, review.issueID, review.id).Scan(&n)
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

// councilPrimarySettings returns the targetFamily (when the primary audit runs
// on gateway/audit so it claims a deterministic family without duplicating
// siblings) and noFeedback flag for the primary audit of a council round.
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
	if len(chain) > 0 && chain[0].CLI == GatewayCLI && chain[0].Model == gatewayAuditModel {
		authorFam := modelFamilyOf(authorModel)
		for _, fam := range mm.Families {
			f := strings.ToLower(strings.TrimSpace(fam))
			if f == "" || (authorFam != "" && f == authorFam) {
				continue
			}
			// Only assign a family that routes through the gateway (not one explicitly pinned to a non-gateway CLI).
			if t := strings.TrimSpace(mm.FamilyTargets[f]); t != "" {
				cli, _, _ := strings.Cut(t, "/")
				if cli != GatewayCLI {
					continue
				}
			}
			return f, noFeedback
		}
	}
	return "", noFeedback
}

// ensureCouncilSiblings launches missing multi-model council sibling audits for
// a review round, relaunches any previously deferred siblings once gateway
// slots open up, and performs one floor-bar retry for an elevated-stakes
// sibling that hit no_model_at_bar (WP-2067, H11).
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
	_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(model, ''), coalesce(models, ''), coalesce(target_family, '') FROM code_audits WHERE id = ?`, primaryID).
		Scan(&primaryModel, &primaryModels, &primaryTargetFamily)
	primaryFamily := cmp(primaryTargetFamily, modelFamilyOf(primaryModel))
	if primaryFamily == "" && primaryModels != "" {
		var pChain []AgentModel
		if json.Unmarshal([]byte(primaryModels), &pChain) == nil && len(pChain) > 0 {
			primaryFamily = modelFamilyOf(auditModelName(pChain[0]))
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
	gwInFlight := s.gatewayInFlightCount(ctx)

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
			// Check whether an elevated-stakes sibling failed for no_model_at_bar
			// and deserves one floor-bar retry (matching primary's reviewOtherAuditKey).
			lowErr := strings.ToLower(exErr)
			if exStatus == AuditFailed && tier == StakesElevated && exWeakest != "" && exWeakest != reviewFloorBar &&
				(strings.Contains(lowErr, "no model at the bar") || strings.Contains(lowErr, gatewayNoModelAtBar)) {
				var floorID int64
				if s.db.R.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ?`, floorKey).Scan(&floorID) == nil && floorID > 0 {
					continue
				}
				chain, usesGW := s.councilChainForFamily(ctx, fam, mm.FamilyTargets[fam])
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

		chain, usesGW := s.councilChainForFamily(ctx, fam, mm.FamilyTargets[fam])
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
// family: explicit FamilyTargets override wins; otherwise grok tries Cursor
// then gateway, claude tries local Claude Sonnet then gateway, and
// gemini/mistral/deepseek/etc. route through gateway/audit isolated by
// target_family (WP-2067).
func (s *Service) councilChainForFamily(ctx context.Context, fam, explicitTarget string) (chain []AgentModel, usesGateway bool) {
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
		out := slices.Clone(cursorAuditChain)
		if hasGW {
			out = append(out, gwAudit)
		}
		return out, false
	case "claude":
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

// settleCouncilSiblings coordinates completion of multi-model council sibling
// audits for a review round. While siblings are still queued/running or
// deferred within patience, it returns a wait message. Once settled (or past
// patience), it atomically marks work_log.council_settled_at, deduplicates
// findings across distinct audits (never linking within one audit: C4),
// upgrades primary severity when a sibling raised a worse severity (H11),
// preserves all primary and critical/high findings, records cross-audit
// code_audit_finding_links for bidirectional verdict & OpenLLMs /feedback
// propagation, and records per-family quality_check_runs telemetry once (H12).
func (s *Service) settleCouncilSiblings(ctx context.Context, st *stepRow, review *roundRow, b *beforePR, primary *CodeAudit, now int64) (waitMsg string, err error) {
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

	patience := review.createdAt + reviewAuditPatience.Milliseconds()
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
			if si.status == AuditQueued || si.status == AuditRunning {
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
	if len(sibs) == 0 && len(deferred) == 0 {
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

	primaryFam := cmp(cmp(primary.targetFamily, modelFamilyOf(primary.Model)), "grok")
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
	}
	var telemetry []sibTelemetry
	telemetry = append(telemetry, sibTelemetry{
		auditID:       primary.ID,
		family:        primaryFam,
		model:         primary.Model,
		status:        primary.Status,
		findingsCount: len(primary.Findings),
	})

	for _, si := range sibs {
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
		if aerr != nil || sa == nil {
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
			if f.Verdict == VerdictRefuted {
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
				Verdict:   f.Verdict,
				Evidence:  f.VerdictNote,
			})
		}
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
				if cl.Severity != orig.Severity || cl.Consensus > 1 || strings.TrimSpace(cl.Problem) != strings.TrimSpace(orig.Problem) {
					if _, perr := t.ExecContext(ctx, `UPDATE code_audit_findings SET severity = ?, title = ?, problem = ? WHERE id = ?`,
						cl.Severity, excerpt(newTitle, 200), excerpt(cl.Problem, 4000), canonID); perr != nil {
						return perr
					}
				}
			} else {
				maxOrd++
				title := formatCouncilTitle(cl.Title, cl.Families, cl.Consensus, false)
				ires, ierr := t.ExecContext(ctx, `INSERT INTO code_audit_findings(
					audit_id, ordinal, title, path, line, severity, problem, state, verdict, verdict_note, origin_audit_id
				) VALUES (?, ?, ?, ?, ?, ?, ?, 'open', ?, ?, ?)`,
					primary.ID, maxOrd, excerpt(title, 200), cl.Path, cl.Line, cl.Severity, excerpt(cl.Problem, 4000), cl.Verdict, cl.Evidence, nullID(cl.OriginAuditID))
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

		if len(dropped) > 0 {
			var auditRefs []string
			for _, d := range dropped {
				for _, m := range d.Members {
					tag := fmt.Sprintf("#%d", m.AuditID)
					if !slices.Contains(auditRefs, tag) {
						auditRefs = append(auditRefs, tag)
					}
				}
			}
			note := fmt.Sprintf(" (%d lower-priority council finding(s) capped by aggregator; see sibling audits %s)", len(dropped), strings.Join(auditRefs, ", "))
			if _, serr := t.ExecContext(ctx, `UPDATE code_audits SET summary = trim(summary || ?) WHERE id = ?`, note, primary.ID); serr != nil {
				return serr
			}
		}

		if s.pipelines != nil && primary.projectID > 0 {
			iid := review.issueID
			for _, tm := range telemetry {
				aid := tm.auditID
				verdict := pipeline.VerdictPass
				summary := fmt.Sprintf("%s council audit (%d findings)", tm.family, tm.findingsCount)
				switch {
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
					AuditID:       &aid,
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
