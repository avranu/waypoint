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

// promptLoopChurn is promptChurn for a review round before the pull request.
const promptLoopChurn = "\nThis change's review churn, in the rounds before its pull request (data computed by Waypoint from earlier findings, which quote untrusted text; its policy lines are Waypoint's own):\n<untrusted>\n%s</untrusted>\n"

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
	// EscalatedAtRound is the loop round this record was made for;
	// FirstAtRound the loop's first escalated round, carried from round to
	// round (0 on records written before it was kept).
	EscalatedAtRound int `json:"escalated_at_round,omitempty"`
	FirstAtRound     int `json:"first_at_round,omitempty"`
}

// councilCheckpoint says whether a multi-model council checkpoint is due in
// the loop round the record was made for: the loop's first escalated
// round, whichever it is, and every prePRCouncilCheckpointEvery-th round.
// runRound, the round's number in its run, stands in on a record that names
// no round.
func (e *prePRLoopEscalation) councilCheckpoint(runRound int) bool {
	if e == nil || !e.Tripped {
		return false
	}
	round, first := e.EscalatedAtRound, e.firstRound()
	if round == 0 {
		round = runRound
	}
	return first == 0 || round == first || round%prePRCouncilCheckpointEvery == 0
}

// firstRound is the loop's first escalated round, as far as the record says:
// its own on one that doesn't name another, 0 on one that names neither.
func (e *prePRLoopEscalation) firstRound() int {
	if e.FirstAtRound != 0 {
		return e.FirstAtRound
	}
	return e.EscalatedAtRound
}

// capLimit is the failsafe cap a loop hit: so many review rounds before a
// pull request, or so many checks of one round's marks.
type capLimit struct {
	n      int
	checks bool
}

func (c capLimit) String() string {
	if c.checks {
		return fmt.Sprintf("%d-check failsafe cap on checks of one review round's marks", c.n)
	}
	return fmt.Sprintf("%d-round pre-PR review failsafe cap", c.n)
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
	// The round's number comes from the loop, not from the rounds whose
	// findings are read: those include interrupted and restarted ones, which
	// the loop doesn't count (earlierFindingsRounds).
	loop, err := s.againLoopOf(ctx, roundID, runID)
	if err != nil {
		return nil, err
	}
	roundCount := max(1, explicitRoundCount)
	if loop != nil {
		roundCount = max(roundCount, len(loop.earlier)+1)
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
		if pushes, err = s.loadPRChurnPushes(ctx, bp.PRID); err != nil {
			s.log.WarnContext(ctx, "pre-PR loop churn: read the pull request's pushes", "round", roundID, "pr", bp.PRID, "err", err)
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
// into a stuck/churning pre-PR review loop (WP-2392): one that is neither the
// author session's nor the most recent reviewer's, with an available gateway
// or online runner route first, then the least used so far in the loop. With
// no such family there is nothing to rotate to, and targetFamily is "".
// runnable reports whether an automated audit route for targetFamily is
// currently available; callers only promise automated rotation when it is.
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
		if f == authorFam || f == lastFam || f == "claude" && gate.paused() {
			continue
		}
		canRun := s.escalationFamilyRunnable(ctx, userID, f, familyTargets[f], reportOpenLLMs, gate)
		cands = append(cands, cand{
			fam:      f,
			runnable: canRun,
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
		// 2. Prefer the least-used family in this loop so far.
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
func (s *Service) escalateCapRequest(ctx context.Context, actor *Actor, g *reviewGate, bp beforePR, round int64, limit capLimit, capBlocking int, churn *prePRLoopChurnData) string {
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
	fmt.Fprintf(&body, "%s reached the %s with %s still standing.\n\n",
		label, limit, plural1(capBlocking, "critical or high finding"))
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
		Title:     fmt.Sprintf("%s reached %s with %s", label, limit, plural1(capBlocking, "blocking finding")),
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
func (s *Service) finalizeCapHalt(ctx context.Context, actor *Actor, g *reviewGate, bp beforePR, round int64, total, fixed, rejected int, limit capLimit, capBlocking int, churn *prePRLoopChurnData) (held, notice string) {
	reqRef := s.escalateCapRequest(ctx, actor, g, bp, round, limit, capBlocking, churn)
	if bp.facts != nil {
		bp.facts.capNoOpen = true
		bp.facts.capBlocking = capBlocking
		if bp.facts.holdOnly {
			holdMsg := fmt.Sprintf("%s reached the %s with %s still standing, and its latest commit wasn't verified by a mark check; Waypoint did not open a pull request or start another review round.",
				g.label(), limit, plural1(capBlocking, "critical or high finding"))
			if reqRef != "" {
				holdMsg += fmt.Sprintf(" Escalated to a person via request %s.", reqRef)
			} else {
				holdMsg += " Automatic human escalation request could not be filed; manual human attention is required."
			}
			return "", holdMsg
		}
		bp.facts.idleHeld()
	}
	msg := capHeldMessage(g.label(), bp.Branch, limit, capBlocking, reqRef, churn)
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
		return msg, fmt.Sprintf("Manual escalation required: %s reached the %s with %s standing and automatic human request creation failed.",
			prchurn.CleanText(g.label()), limit, plural1(capBlocking, "critical or high finding"))
	}
	return msg, ""
}

// capHeldMessage builds the clear held message returned by reviewAgain when
// the emergency failsafe cap is hit with standing blocking defects (WP-2392).
// Uses only fixed-vocabulary signal kind names (never untrusted paths or regexes).
func capHeldMessage(label, branch string, limit capLimit, capBlocking int, reqRef string, churn *prePRLoopChurnData) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s reached the %s with %s still standing. Branch %s remains pushed; Waypoint did not open an unarmed pull request.",
		prchurn.CleanText(label), limit, plural1(capBlocking, "critical or high finding"), prchurn.CleanText(branch))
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
	if reqRef != "" {
		b.WriteString(" Wait for their guidance, or fix the root cause on a new commit and run `wp ship --review --force`.")
	} else {
		b.WriteString(" No one was asked yet, so don't wait for an answer: tell a person, or fix the root cause on a new commit and run `wp ship --review --force`.")
	}
	return b.String()
}

// agentShip reports whether a ship is an agent's, which a review loop's cap
// holds: a person may ship what they like by hand.
func agentShip(actor *Actor) bool {
	return actor != nil && (actor.Session != 0 || actor.SessionErr != "" || actor.AgentName() != "")
}

// capHold is why an agent's ship of branch can't open its pull request,
// whatever the ship says of the review (--skip-review, or no runner to
// review it): its review loop is at a failsafe cap with critical or high
// findings standing (WP-2392). That is so when the cap was decided and no
// clean review came since (branchReviewHold), or when the newest round is at
// the cap and its findings were never decided, as when the first ship there
// skips the review. Either way a person is asked, once a round. "" lets the
// ship go on.
func (s *Service) capHold(ctx context.Context, actor *Actor, p *Project, task, repo, branch string) (string, error) {
	g := &reviewGate{key: task, branch: branch, taskPID: p.ID}
	policy, err := s.againPolicyFor(ctx, actor.User.ID, p.ID, repo)
	if err != nil {
		return "", err
	}
	round, blocking, limit, err := s.undecidedCapRound(ctx, repo, branch, policy.cap)
	if err != nil {
		return "", err
	}
	if blocking == 0 {
		if round, blocking, _, err = s.branchReviewHold(ctx, repo, branch, 0); err != nil || blocking == 0 {
			return "", err
		}
		// The branch name is used again: its pull request from after the cap
		// was merged by a person, findings and all.
		var merged bool
		var index int
		if err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pull_requests p WHERE p.repo = w.repo AND p.head_ref = ? AND p.state = 'merged' AND p.created_at >= w.created_at),
				coalesce((SELECT d.round_index FROM review_again_decisions d WHERE d.round_id = w.id), 0)
			FROM (SELECT id, created_at, ? AS repo FROM work_log WHERE id = ?) w`, branch, repo, round).Scan(&merged, &index); err != nil || merged {
			return "", err
		}
		limit = decidedCapLimit(index, policy.cap)
	}
	bp := roundBeforePR(ctx, s.db.R, round)
	if bp == nil {
		return "", nil
	}
	ref := s.escalateCapRequest(ctx, actor, g, *bp, round, limit, blocking, nil)
	return capHeldMessage(g.label(), branch, limit, blocking, ref, nil), nil
}

// decidedCapLimit is the cap a round decided as AgainCap hit: it is the
// checks' when the loop hadn't come to its last round.
func decidedCapLimit(index, rounds int) capLimit {
	if index < rounds {
		return capLimit{n: maxRoundChecks, checks: true}
	}
	return capLimit{n: rounds}
}

// undecidedCapRound is the branch's newest review round when it ran to a
// failsafe cap and no ship decided it yet, with how many critical or high
// findings stand in it; blocking is 0 when there is nothing of the kind.
func (s *Service) undecidedCapRound(ctx context.Context, repo, branch string, rounds int) (round int64, blocking int, limit capLimit, err error) {
	var run int64
	err = s.db.R.QueryRowContext(ctx, `SELECT w.id, coalesce(w.run_id, 0) FROM work_log w
		WHERE w.kind = 'review' AND w.before_pr != '' AND json_valid(w.before_pr)
			AND lower(coalesce(json_extract(w.before_pr, '$.repo'), '')) = lower(?)
			AND coalesce(json_extract(w.before_pr, '$.branch'), '') = ?
		ORDER BY w.id DESC LIMIT 1`, repo, branch).Scan(&round, &run)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, limit, nil
	}
	if err != nil {
		return 0, 0, limit, err
	}
	in, err := s.roundInOf(ctx, round)
	if err != nil || in.Decisions > 0 || in.AuditID == 0 || !roundDecidable(in.State, in.Started) {
		return 0, 0, limit, err
	}
	loop, err := s.againLoopOf(ctx, round, run)
	if err != nil || loop == nil {
		return 0, 0, limit, err
	}
	checks, err := s.allRoundCheckIDs(ctx, s.db.R, round, true)
	if err != nil {
		return 0, 0, limit, err
	}
	switch {
	case len(loop.earlier)+1 >= rounds:
		limit.n = rounds
	case len(checks) >= maxRoundChecks:
		limit = capLimit{n: maxRoundChecks, checks: true}
	default:
		return 0, 0, limit, nil
	}
	findings, err := s.againFindings(ctx, in.AuditID, checks...)
	if err != nil {
		return 0, 0, limit, err
	}
	return round, capBlockingCount(findings, in.AuditID, len(checks) == 0), limit, nil
}
