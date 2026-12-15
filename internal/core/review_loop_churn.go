package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/pipeline"
	"git.jmann.me/claude/waypoint/internal/core/prchurn"
)

const (
	// reviewCapRequestKey keys the idempotent human escalation request filed
	// when a pre-PR review loop hits its high emergency failsafe cap with
	// standing critical/high defects: auto:review-cap:<round>.
	reviewCapRequestKey = "auto:review-cap:"
	// prePRLoopDiagnosisRound is the round count at which early architectural
	// diagnosis and cross-family escalation activate in pre-PR review loops
	// (WP-2392, well before the 25-round emergency failsafe).
	prePRLoopDiagnosisRound = prchurn.DefaultPrePRLoopRounds
	// prePRCouncilCheckpointEvery is the cadence (in rounds) for periodic
	// multi-model council checkpoints once a pre-PR loop has escalated beyond
	// prePRLoopDiagnosisRound (e.g., rounds 4, 8, 12, ...).
	prePRCouncilCheckpointEvery = 4
	// checkSpinDiagnosisCount is the number of mark-check disputes within a
	// single pre-PR review round at which Waypoint injects early root-cause
	// guidance instead of silently spinning until maxRoundChecks.
	checkSpinDiagnosisCount = 3
	// maxEscalationReasons bounds the number of churn reasons persisted on
	// before_pr.loop_escalation.reasons.
	maxEscalationReasons = 6
)

// capEscMu serializes escalateCapRequest's lookup-and-create sequence so
// concurrent wp ship calls for the same round cannot create duplicate human
// escalation requests.
var capEscMu sync.Mutex

// prePRLoopEscalation records early deterministic churn / long-loop escalation
// metadata carried on before_pr into the next pre-PR review round (WP-2392).
type prePRLoopEscalation struct {
	Tripped          bool     `json:"tripped,omitempty"`
	Reasons          []string `json:"reasons,omitempty"`
	TargetFamily     string   `json:"target_family,omitempty"`
	PreviousFamilies []string `json:"previous_families,omitempty"`
	EscalatedAtRound int      `json:"escalated_at_round,omitempty"`
}

// prePRLoopChurnData bundles deterministic churn inputs, the computed report,
// and the chronological reviewer model family history for a pre-PR review loop.
type prePRLoopChurnData struct {
	report           prchurn.Report
	findings         []prchurn.Finding
	reviewerFamilies []string
	roundIndex       int
}

func boundedEscalationReasons(reasons []string) []string {
	if len(reasons) == 0 {
		return nil
	}
	n := min(len(reasons), maxEscalationReasons)
	out := make([]string, 0, n)
	for i := range n {
		r := strings.TrimSpace(clipRunes(prchurn.CleanText(reasons[i]), 160))
		if r != "" {
			out = append(out, r)
		}
	}
	return out
}

// loadPrePRLoopChurn computes deterministic WP-ADR170 + pre-PR churn signals
// across all rounds in a pre-PR review loop using zero LLM calls (WP-2392).
// When includeCurrent is true, roundID's own audit and check findings are
// included alongside all earlier rounds in the loop.
func (s *Service) loadPrePRLoopChurn(ctx context.Context, roundID, runID int64, includeCurrent bool, bp *beforePR, explicitRoundCount int) (*prePRLoopChurnData, error) {
	if roundID == 0 {
		return nil, nil
	}
	ledger, _, _, _, err := s.earlierFindingsRounds(ctx, roundID, runID)
	if err != nil {
		return nil, err
	}
	var roundIDs []int64
	if ledger != nil {
		roundIDs = append(roundIDs, ledger.earlier...)
	}
	if includeCurrent {
		roundIDs = append(roundIDs, roundID)
	}
	roundCount := len(roundIDs)
	if explicitRoundCount > roundCount {
		roundCount = explicitRoundCount
	}
	if len(roundIDs) == 0 && roundCount < prePRLoopDiagnosisRound {
		return &prePRLoopChurnData{roundIndex: roundCount}, nil
	}

	var findings []prchurn.Finding
	roundFamByID := map[int64]string{}
	if len(roundIDs) > 0 {
		list := make([]string, len(roundIDs))
		for i, id := range roundIDs {
			list[i] = strconv.FormatInt(id, 10)
		}
		inClause := "(" + strings.Join(list, ", ") + ")"
		// #nosec G202 -- inClause contains integer round IDs read from the database
		rows, qerr := s.db.R.QueryContext(ctx, `SELECT w.id, f.audit_id, f.ordinal, coalesce(ca.purpose, ''),
				f.path, f.line, f.severity, f.title, f.problem, f.state,
				coalesce(ca.model, ''), coalesce(ca.target_family, ''), coalesce(ca.finished_at, ca.created_at), `+findingFiledSQL+`
			FROM work_log w
			JOIN code_audit_findings f ON f.audit_id IN `+againAuditsSQL+`
			JOIN code_audits ca ON ca.id = f.audit_id
			WHERE w.id IN `+inClause+`
			ORDER BY w.id, f.audit_id, f.ordinal LIMIT ?`, againEarlierRead)
		if qerr != nil {
			return nil, qerr
		}
		for rows.Next() {
			var wID, auditID, at int64
			var ordinal, line int
			var purpose, filePath, sev, title, problem, state, model, targetFam string
			var filed bool
			if serr := rows.Scan(&wID, &auditID, &ordinal, &purpose, &filePath, &line, &sev, &title, &problem, &state, &model, &targetFam, &at, &filed); serr != nil {
				s.log.WarnContext(ctx, "pre-PR loop churn: scan finding row", "round", roundID, "err", serr)
				continue
			}
			src := "audit_finding"
			if purpose == AuditCheck {
				src = "check_finding"
			} else if roundFamByID[wID] == "" {
				if fam := kernel.FirstNonEmpty(strings.ToLower(strings.TrimSpace(targetFam)), modelFamilyOf(model)); fam != "" {
					roundFamByID[wID] = fam
				}
			}
			st := cmp(state, "open")
			if filed {
				st = "filed"
			}
			findings = append(findings, prchurn.Finding{
				ID:       fmt.Sprintf("%d.%d", auditID, ordinal),
				Source:   src,
				RoundKey: fmt.Sprintf("round-%d", wID),
				Path:     filePath,
				Line:     line,
				Severity: sev,
				Title:    title,
				Body:     problem,
				State:    st,
				Author:   model,
				At:       kernel.MillisToTime(at),
			})
		}
		if rerr := rows.Err(); rerr != nil {
			_ = rows.Close()
			return nil, rerr
		}
		_ = rows.Close()

		// Also capture reviewer model families from rounds whose audit completed
		// with zero findings, keeping chronological order by round ID below.
		// #nosec G202 -- inClause contains integer round IDs read from the database
		mrows, merr := s.db.R.QueryContext(ctx, `SELECT w.id, coalesce(ca.model, ''), coalesce(ca.target_family, '')
			FROM work_log w
			JOIN code_audits ca ON ca.id = `+againAuditSQL+`
			WHERE w.id IN `+inClause+` ORDER BY w.id`)
		if merr != nil {
			s.log.WarnContext(ctx, "pre-PR loop churn: read zero-finding round families", "round", roundID, "err", merr)
		} else {
			for mrows.Next() {
				var wID int64
				var model, targetFam string
				if serr := mrows.Scan(&wID, &model, &targetFam); serr != nil {
					s.log.WarnContext(ctx, "pre-PR loop churn: scan round family", "round", roundID, "err", serr)
					continue
				}
				if roundFamByID[wID] != "" {
					continue
				}
				if fam := kernel.FirstNonEmpty(strings.ToLower(strings.TrimSpace(targetFam)), modelFamilyOf(model)); fam != "" {
					roundFamByID[wID] = fam
				}
			}
			if rerr := mrows.Err(); rerr != nil {
				s.log.WarnContext(ctx, "pre-PR loop churn: iterate round families", "round", roundID, "err", rerr)
			}
			_ = mrows.Close()
		}
	}

	// Build reviewerFamilies in strict chronological round order (oldest -> newest)
	// so the last entry is always the most recent round's reviewer family.
	var reviewerFamilies []string
	for _, id := range roundIDs {
		if fam := roundFamByID[id]; fam != "" {
			reviewerFamilies = append(reviewerFamilies, fam)
		}
	}

	var pushes []prchurn.Push
	if bp != nil && bp.PRID != 0 {
		if p, perr := s.loadPRChurnPushes(ctx, bp.PRID); perr == nil {
			pushes = p
		}
	}

	rep := prchurn.Analyze(prchurn.Input{
		Findings:   findings,
		Pushes:     pushes,
		RoundCount: roundCount,
		Thresholds: prchurn.PrePRThresholds(),
	})
	return &prePRLoopChurnData{
		report:           rep,
		findings:         findings,
		reviewerFamilies: reviewerFamilies,
		roundIndex:       roundCount,
	}, nil
}

// selectCrossFamilyEscalation chooses the next distinct model family to rotate
// into a stuck/churning pre-PR review loop (WP-2392). It prefers families that
// differ from both the author session's family and the most recent reviewer's
// family, favoring families least used so far in the loop and preferring ones
// with an available gateway or online runner route. runnable reports whether
// an automated audit route for targetFamily is currently available; callers
// only promise automated rotation when runnable is true.
func (s *Service) selectCrossFamilyEscalation(ctx context.Context, userID, projectID int64, repo, authorModel string, priorFamilies []string, gate claudeGate) (targetFamily string, runnable bool, hint string) {
	families := pipeline.DefaultCouncilFamilies
	var familyTargets map[string]string
	reportOpenLLMs := true
	if mm, _, ok := s.councilConfigFor(ctx, userID, projectID, repo); ok {
		if len(mm.Families) > 0 {
			families = mm.Families
		}
		familyTargets = mm.FamilyTargets
		reportOpenLLMs = mm.ReportOpenLLMs
	}
	authorFam := modelFamilyOf(authorModel)
	usedCount := map[string]int{}
	lastFam := ""
	for _, f := range priorFamilies {
		f = strings.ToLower(strings.TrimSpace(f))
		if f == "" {
			continue
		}
		usedCount[f]++
		lastFam = f
	}

	type cand struct {
		fam      string
		runnable bool
		sameAuth bool
		sameLast bool
		uses     int
		orderIdx int
	}
	seen := map[string]bool{}
	var cands []cand
	for i, raw := range families {
		f := strings.ToLower(strings.TrimSpace(raw))
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		if f == "claude" && gate.paused() {
			continue
		}
		canRun := s.escalationFamilyRunnable(ctx, userID, f, familyTargets[f], reportOpenLLMs, gate)
		cands = append(cands, cand{
			fam:      f,
			runnable: canRun,
			sameAuth: authorFam != "" && f == authorFam,
			sameLast: lastFam != "" && f == lastFam,
			uses:     usedCount[f],
			orderIdx: i,
		})
	}
	if len(cands) == 0 {
		return "", false, formatCrossFamilyHint("", false, authorFam, priorFamilies)
	}
	slices.SortStableFunc(cands, func(a, b cand) int {
		// 1. Prefer runnable routes first so rotation actually executes.
		if a.runnable != b.runnable {
			if a.runnable {
				return -1
			}
			return 1
		}
		// 2. Prefer a family different from the author's family.
		if a.sameAuth != b.sameAuth {
			if !a.sameAuth {
				return -1
			}
			return 1
		}
		// 3. Prefer a family different from the immediately preceding round's reviewer.
		if a.sameLast != b.sameLast {
			if !a.sameLast {
				return -1
			}
			return 1
		}
		// 4. Prefer the least-used family in this loop so far.
		if a.uses != b.uses {
			return a.uses - b.uses
		}
		return a.orderIdx - b.orderIdx
	})
	picked := cands[0]
	return picked.fam, picked.runnable, formatCrossFamilyHint(picked.fam, picked.runnable, authorFam, priorFamilies)
}

func (s *Service) escalationFamilyRunnable(ctx context.Context, userID int64, fam, explicitTarget string, reportOpenLLMs bool, gate claudeGate) bool {
	chain, usesGW := s.councilChainForFamily(ctx, fam, explicitTarget, reportOpenLLMs)
	chain, ok := gate.chain(chain)
	if !ok || len(chain) == 0 {
		return false
	}
	if usesGW && chain[0].CLI == GatewayCLI {
		_, _, gwWhy := s.gatewayTasksLLM(ctx)
		if gwWhy == "" && s.gatewayAuditWhyFor(ctx, chain[0].Model, fam) == "" {
			return true
		}
		if len(chain) > 1 && chain[1].CLI != GatewayCLI {
			return s.chainHasOnlineRunner(ctx, userID, chain[1:])
		}
		return false
	}
	return s.chainHasOnlineRunner(ctx, userID, chain)
}

func formatCrossFamilyHint(targetFamily string, rotated bool, authorFam string, priorFamilies []string) string {
	var parts []string
	var uniqPrior []string
	for _, f := range priorFamilies {
		f = strings.ToLower(strings.TrimSpace(f))
		if f != "" && !slices.Contains(uniqPrior, f) {
			uniqPrior = append(uniqPrior, f)
		}
	}
	if targetFamily != "" {
		if rotated {
			if len(uniqPrior) > 0 {
				parts = append(parts, fmt.Sprintf("Earlier review rounds used [%s]; Waypoint rotated escalation review to the %s model family", strings.Join(uniqPrior, ", "), targetFamily))
			} else {
				parts = append(parts, fmt.Sprintf("Waypoint rotated escalation review to the %s model family", targetFamily))
			}
		} else {
			if len(uniqPrior) > 0 {
				parts = append(parts, fmt.Sprintf("Earlier review rounds used [%s]; consider consulting the %s model family", strings.Join(uniqPrior, ", "), targetFamily))
			} else {
				parts = append(parts, fmt.Sprintf("Consider consulting the %s model family", targetFamily))
			}
		}
		if authorFam != "" && authorFam != targetFamily {
			parts[len(parts)-1] += fmt.Sprintf(" (distinct from author family %s)", authorFam)
		}
		parts[len(parts)-1] += "."
	}
	parts = append(parts, "If this design still isn't converging cleanly, consult a different model family or stronger architectural reviewer to challenge your core assumptions before pushing another incremental fix.")
	return strings.Join(parts, " ")
}

// resolveEscalationAuditChain resolves a runnable model chain for a pre-PR
// loop's cross-family escalation target (returning nil when no route for that
// family is currently available, so auditForRound falls back cleanly).
func (s *Service) resolveEscalationAuditChain(ctx context.Context, st *stepRow, repo, fam string, gate claudeGate) (chain []AgentModel, ok bool) {
	if st == nil || fam == "" {
		return nil, false
	}
	var explicitTarget string
	reportOpenLLMs := true
	if mm, _, found := s.councilConfigFor(ctx, st.userID, st.projectID, repo); found {
		explicitTarget = mm.FamilyTargets[fam]
		reportOpenLLMs = mm.ReportOpenLLMs
	}
	rawChain, usesGW := s.councilChainForFamily(ctx, fam, explicitTarget, reportOpenLLMs)
	filtered, allowed := gate.chain(rawChain)
	if !allowed || len(filtered) == 0 {
		return nil, false
	}
	if usesGW && filtered[0].CLI == GatewayCLI {
		_, _, gwWhy := s.gatewayTasksLLM(ctx)
		if gwWhy == "" && s.gatewayAuditWhyFor(ctx, filtered[0].Model, fam) == "" {
			return filtered, true
		}
		if len(filtered) > 1 && filtered[1].CLI != GatewayCLI && s.chainHasOnlineRunner(ctx, st.userID, filtered[1:]) {
			return filtered[1:], true
		}
		return nil, false
	}
	if !s.chainHasOnlineRunner(ctx, st.userID, filtered) {
		return nil, false
	}
	return filtered, true
}

// escalateCapRequest files (idempotently, once per round) a human wp request
// when a pre-PR review loop reaches its emergency failsafe cap with standing
// critical/high defects so the branch stays pushed (no unarmed PR) and a person
// is asked how to proceed (WP-2392).
func (s *Service) escalateCapRequest(ctx context.Context, actor *Actor, g *reviewGate, bp beforePR, round int64, capRounds, capBlocking int, churn *prePRLoopChurnData) string {
	if round == 0 || capBlocking <= 0 {
		return ""
	}
	capEscMu.Lock()
	defer capEscMu.Unlock()

	key := reviewCapRequestKey + strconv.FormatInt(round, 10)
	var existingID int64
	var existingNum int
	var existingProj sql.NullString
	err := s.db.R.QueryRowContext(ctx, `SELECT r.id, r.number, p.key
		FROM requests r LEFT JOIN projects p ON p.id = r.project_id
		WHERE r.tool_use_id = ? ORDER BY r.id DESC LIMIT 1`, key).Scan(&existingID, &existingNum, &existingProj)
	if err == nil && existingID != 0 {
		return requestRef(existingProj.String, existingNum)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.log.WarnContext(ctx, "review cap escalation: lookup existing request", "round", round, "err", err)
	}

	var userID int64
	if actor != nil && actor.User != nil {
		userID = actor.User.ID
	}
	if userID == 0 && g != nil && g.x != nil {
		userID = g.x.userID
	}
	if userID == 0 && g != nil && g.taskPID != 0 {
		userID = s.leftoverOwner(ctx, s.db.R, g.taskPID)
	}
	if userID == 0 {
		s.log.ErrorContext(ctx, "review cap escalation skipped: no recipient user", "round", round)
		return ""
	}
	u, err := s.userByID(ctx, s.db.R, userID)
	if err != nil || u == nil || u.Disabled {
		s.log.ErrorContext(ctx, "review cap escalation skipped: user unavailable", "round", round, "user", userID, "err", err)
		return ""
	}

	label := prchurn.CleanText(bp.Branch)
	issueKey := ""
	var sessionID int64
	if g != nil {
		if l := prchurn.CleanText(g.label()); l != "" {
			label = l
		}
		issueKey = g.key
		if g.x != nil {
			sessionID = g.x.ID
		}
	}
	if sessionID == 0 && actor != nil {
		sessionID = actor.Session
	}

	cleanBranch := strings.ReplaceAll(prchurn.CleanText(bp.Branch), "`", "'")
	cleanRepo := strings.ReplaceAll(prchurn.CleanText(bp.Repo), "`", "'")

	var body strings.Builder
	fmt.Fprintf(&body, "%s reached the %d-round pre-PR adversarial review failsafe cap with %s still standing.\n\n",
		label, capRounds, plural1(capBlocking, "critical or high finding"))
	fmt.Fprintf(&body, "Branch `%s` in `%s` remains pushed; Waypoint did NOT open an unarmed pull request.\n\n",
		cleanBranch, cleanRepo)
	if churn != nil && churn.report.Tripped {
		var details strings.Builder
		for _, reason := range boundedEscalationReasons(churn.report.Reasons) {
			fmt.Fprintf(&details, "- %s\n", reason)
		}
		if len(churn.report.HotFiles) > 0 {
			details.WriteString("Hot files:\n")
			for i, hf := range churn.report.HotFiles {
				if i >= 5 {
					break
				}
				fmt.Fprintf(&details, "- %s (%d rounds, %d findings)\n", hf.Path, hf.Rounds, hf.Findings)
			}
		}
		if details.Len() > 0 {
			fmt.Fprintf(&body, "Deterministic churn / loop signals (computed from earlier findings, which quote untrusted text):\n<untrusted>\n%s</untrusted>\n\n",
				untrusted(details.String()))
		}
	}
	body.WriteString("Next steps:\n")
	body.WriteString("- Review the standing findings (`wp worklog --review` / `wp audit ls`) and decide the architectural direction.\n")
	body.WriteString("- Once the root cause is fixed on a new commit, run `wp ship --review --force` to run a fresh verification round, or override explicitly if you want to ship by hand.\n")

	reqActor := &Actor{User: u, Agent: "waypoint/review", Session: sessionID}
	in := RequestInput{
		Kind:      RequestAction,
		Project:   bp.Project,
		Issue:     issueKey,
		Title:     fmt.Sprintf("%s reached %d-round pre-PR review failsafe cap with %s", label, capRounds, plural1(capBlocking, "blocking finding")),
		Body:      body.String(),
		ToolUseID: key,
		Blocking:  true,
	}
	req, _, cerr := s.CreateRequest(ctx, reqActor, in)
	if cerr != nil {
		s.log.ErrorContext(ctx, "review cap escalation: create request failed", "round", round, "err", cerr)
		return ""
	}
	return req.Ref
}

// finalizeCapHalt ensures a pre-PR failsafe-cap halt with standing blocking
// defects escalates via an idempotent human wp request, closes the halted
// round if still running, and persists ship_stop once the human escalation
// succeeded (so a transient escalation failure can still be retried while a
// completed escalation halts background shipSettledRounds retries cleanly).
func (s *Service) finalizeCapHalt(ctx context.Context, actor *Actor, g *reviewGate, bp beforePR, round int64, total, fixed, rejected, capRounds, capBlocking int, churn *prePRLoopChurnData) (held, notice string) {
	reqRef := s.escalateCapRequest(ctx, actor, g, bp, round, capRounds, capBlocking, churn)
	if bp.facts != nil {
		bp.facts.capNoOpen = true
		bp.facts.capBlocking = capBlocking
		if bp.facts.holdOnly {
			holdMsg := fmt.Sprintf("%s reached the %d-round pre-PR review failsafe cap with %s still standing, and its latest commit wasn't verified by a mark check; Waypoint did not open a pull request or start another review round.",
				g.label(), capRounds, plural1(capBlocking, "critical or high finding"))
			if reqRef != "" {
				holdMsg += fmt.Sprintf(" Escalated to a person via request %s.", reqRef)
			} else {
				holdMsg += " Automatic human escalation request could not be filed; manual human attention is required."
			}
			return "", holdMsg
		}
		bp.facts.idleHeld()
	}
	msg := capHeldMessage(g.label(), bp.Branch, capRounds, capBlocking, reqRef, churn)
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		now := s.nowMS()
		res, err := t.ExecContext(ctx, `UPDATE work_log SET state = 'done',
			body = CASE WHEN body = '' THEN ? ELSE body END,
			ended_at = coalesce(ended_at, ?),
			found = CASE WHEN found = 0 THEN ? ELSE found END,
			fixed = CASE WHEN fixed = 0 THEN ? ELSE fixed END,
			rejected = CASE WHEN rejected = 0 THEN ? ELSE rejected END,
			read_state = ?, read_by = ?, read_at = coalesce(read_at, ?), updated_at = ?
			WHERE id = ? AND state = 'running'`,
			msg, now, total, fixed, rejected, readDone, readByRules, now, now, round)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			s.emitWorkLog(ctx, t, g.issueID, round, RoundDone)
		}
		// Only record ship_stop once the human escalation request succeeded so
		// a transient request-creation failure still gets retried.
		if reqRef != "" {
			if _, err := t.ExecContext(ctx, `UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_stop', ?) WHERE id = ? AND before_pr != '' AND json_valid(before_pr) AND coalesce(json_extract(before_pr, '$.ship_stop'), '') = ''`,
				clipRunes(msg, 500), round); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "finalize pre-PR review failsafe cap halt", "round", round, "err", err)
	}
	if reqRef == "" {
		return msg, fmt.Sprintf("Manual escalation required: %s reached the %d-round pre-PR review failsafe cap with %s standing and automatic human request creation failed.",
			prchurn.CleanText(g.label()), capRounds, plural1(capBlocking, "critical or high finding"))
	}
	return msg, ""
}

// capHeldMessage builds the clear held message returned by reviewAgain when
// the emergency failsafe cap is hit with standing blocking defects (WP-2392).
// Uses only fixed-vocabulary signal kind names (never untrusted paths or regexes).
func capHeldMessage(label, branch string, capRounds, capBlocking int, reqRef string, churn *prePRLoopChurnData) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s reached the %d-round pre-PR review failsafe cap with %s still standing. Branch %s remains pushed; Waypoint did not open an unarmed pull request.",
		prchurn.CleanText(label), capRounds, plural1(capBlocking, "critical or high finding"), prchurn.CleanText(branch))
	if reqRef != "" {
		fmt.Fprintf(&b, " Escalated to a person via request %s.", reqRef)
	} else {
		b.WriteString(" Automatic human escalation request could not be filed; notify a person directly (e.g. via `wp request ask`).")
	}
	if churn != nil && churn.report.Tripped {
		if kinds := prchurn.SignalKinds(churn.report.Signals); len(kinds) > 0 {
			fmt.Fprintf(&b, " Loop signals: %s.", strings.Join(kinds, ", "))
		}
	}
	b.WriteString(" Wait for human guidance, or fix the root cause on a new commit and run `wp ship --review --force`.")
	return b.String()
}
