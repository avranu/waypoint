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

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/prchurn"
)

// EvPRChurnDiagnosed is emitted when an architectural diagnosis verdict is
// recorded to clear a PR churn hold (WP-2232, WP-ADR170).
const EvPRChurnDiagnosed = "pr.churn_diagnosed"

const (
	// maxPushDiffBytes caps stored per-push commit diffs for deterministic
	// heuristic-churn analysis.
	maxPushDiffBytes = 128 << 10
	// pushDiffTimeout bounds background commit-diff reads from the forge.
	pushDiffTimeout = 20 * time.Second
)

// Valid architectural diagnosis verdicts for `wp pr diagnose`.
var validDiagnosisVerdicts = []string{"rearchitect", "simplify", "narrow", "defer", "proceed"}

// PRChurnStatus is the deterministic churn report, active hold state, latest
// diagnosis verdict, and rendered banner for a pull request.
type PRChurnStatus struct {
	PRID            int64              `json:"pr_id"`
	Repo            string             `json:"repo"`
	Number          int                `json:"number"`
	HeadSHA         string             `json:"head_sha,omitempty"`
	HoldActive      bool               `json:"hold_active"`
	Report          prchurn.Report     `json:"report"`
	LatestDiagnosis *prchurn.Diagnosis `json:"latest_diagnosis,omitempty"`
	Banner          string             `json:"banner,omitempty"`
}

// PRDiagnosisInput records an architectural diagnosis verdict for a PR.
type PRDiagnosisInput struct {
	Verdict string `json:"verdict"`
	Summary string `json:"summary"`
}

// prChurnData bundles the deterministic inputs and computed status for a PR so
// callers needing the chronological finding timeline (assessor prompt) avoid
// querying the database twice.
type prChurnData struct {
	status   *PRChurnStatus
	findings []prchurn.Finding
}

// PRChurn returns the deterministic churn status for a pull request.
func (s *Service) PRChurn(ctx context.Context, actor *Actor, prID int64) (*PRChurnStatus, error) {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	if _, err := s.prAuthority(ctx, actor, pr, RoleViewer); err != nil {
		return nil, err
	}
	data, err := s.loadPRChurnData(ctx, pr)
	if err != nil {
		return nil, err
	}
	return data.status, nil
}

// prChurnStatus computes a PR's deterministic churn status from the database
// alone (zero forge calls, zero LLM calls). Errors are logged and treated as
// nil so non-critical display paths stay resilient.
func (s *Service) prChurnStatus(ctx context.Context, pr *PullRequest) *PRChurnStatus {
	if pr == nil {
		return nil
	}
	data, err := s.loadPRChurnData(ctx, pr)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "compute PR churn status", "pr", pr.ID, "repo", pr.Repo, "number", pr.Number, "err", err)
		}
		return nil
	}
	return data.status
}

// loadPRChurnData gathers all review comments, bot findings, code audit
// findings, push events, stored push diffs, babysit round diffs, and the latest
// diagnosis verdict for pr, then runs prchurn.Analyze.
func (s *Service) loadPRChurnData(ctx context.Context, pr *PullRequest) (*prChurnData, error) {
	var findings []prchurn.Finding
	seenBotFinding := map[int64]bool{}
	seenAuditFinding := map[int64]bool{}

	// 1. Review comments (all non-gone review comments on this PR).
	rcRows, err := s.db.R.QueryContext(ctx, `SELECT c.id, c.kind, coalesce(c.finding_id, 0), coalesce(c.audit_finding_id, 0),
		c.author, c.path, coalesce(c.line, 0), c.sha, c.body, c.verdict, c.created_at, coalesce(bf.severity, '')
		FROM review_comments c
		LEFT JOIN bot_findings bf ON bf.id = c.finding_id
		WHERE c.pr_id = ? AND c.gone_at IS NULL
		ORDER BY c.created_at, c.id`, pr.ID)
	if err != nil {
		return nil, err
	}
	for rcRows.Next() {
		var id, findingID, auditFindingID, at int64
		var kind, author, filePath, sha, body, verdict, sev string
		var line int
		if err := rcRows.Scan(&id, &kind, &findingID, &auditFindingID, &author, &filePath, &line, &sha, &body, &verdict, &at, &sev); err != nil {
			_ = rcRows.Close()
			return nil, err
		}
		if findingID != 0 {
			seenBotFinding[findingID] = true
		}
		if auditFindingID != 0 {
			seenAuditFinding[auditFindingID] = true
		}
		findings = append(findings, prchurn.Finding{
			ID:       "c" + strconv.FormatInt(id, 10),
			Source:   "review_comment",
			RoundKey: sha,
			Path:     filePath,
			Line:     line,
			Severity: sev,
			Body:     body,
			State:    verdict,
			Author:   author,
			At:       kernel.MillisToTime(at),
		})
	}
	if err := rcRows.Err(); err != nil {
		_ = rcRows.Close()
		return nil, err
	}
	_ = rcRows.Close()

	// 2. Bot findings (Waypoint's automated PR review bot), excluding dropped
	// findings and those already represented by a review_comments row.
	bfRows, err := s.db.R.QueryContext(ctx, `SELECT f.id, coalesce(nullif(f.head_sha, ''), coalesce(r.head_sha, '')),
		f.path, coalesce(f.line, 0), f.severity, f.claim, f.state, f.model, f.created_at
		FROM bot_findings f
		LEFT JOIN bot_runs r ON r.id = f.run_id
		WHERE f.pr_id = ? AND f.state != 'dropped'
		ORDER BY f.created_at, f.id`, pr.ID)
	if err != nil {
		return nil, err
	}
	for bfRows.Next() {
		var id, at int64
		var sha, filePath, sev, claim, state, model string
		var line int
		if err := bfRows.Scan(&id, &sha, &filePath, &line, &sev, &claim, &state, &model, &at); err != nil {
			_ = bfRows.Close()
			return nil, err
		}
		if seenBotFinding[id] {
			continue
		}
		findings = append(findings, prchurn.Finding{
			ID:       "bf" + strconv.FormatInt(id, 10),
			Source:   "bot_finding",
			RoundKey: sha,
			Path:     filePath,
			Line:     line,
			Severity: sev,
			Title:    claim,
			Body:     claim,
			State:    state,
			Author:   model,
			At:       kernel.MillisToTime(at),
		})
	}
	if err := bfRows.Err(); err != nil {
		_ = bfRows.Close()
		return nil, err
	}
	_ = bfRows.Close()

	// 3. Code audit findings for this PR (regular PR audits, not footprint/objective).
	afRows, err := s.db.R.QueryContext(ctx, `SELECT f.id, a.id, f.ordinal, a.ref, f.path, f.line, f.severity, f.title, f.problem, f.state, a.model, coalesce(a.finished_at, a.created_at)
		FROM code_audit_findings f
		JOIN code_audits a ON a.id = f.audit_id
		WHERE a.pr_id = ? AND a.purpose = '' AND a.status = ?
		ORDER BY coalesce(a.finished_at, a.created_at), f.id`, pr.ID, AuditDone)
	if err != nil {
		return nil, err
	}
	for afRows.Next() {
		var id, auditID, at int64
		var ordinal, line int
		var ref, filePath, sev, title, problem, state, model string
		if err := afRows.Scan(&id, &auditID, &ordinal, &ref, &filePath, &line, &sev, &title, &problem, &state, &model, &at); err != nil {
			_ = afRows.Close()
			return nil, err
		}
		if seenAuditFinding[id] {
			continue
		}
		findings = append(findings, prchurn.Finding{
			ID:       fmt.Sprintf("%d.%d", auditID, ordinal),
			Source:   "audit_finding",
			RoundKey: ref,
			Path:     filePath,
			Line:     line,
			Severity: sev,
			Title:    title,
			Body:     problem,
			State:    state,
			Author:   model,
			At:       kernel.MillisToTime(at),
		})
	}
	if err := afRows.Err(); err != nil {
		_ = afRows.Close()
		return nil, err
	}
	_ = afRows.Close()

	// 4. Push history and diffs (external pushes from pr_events + pr_push_diffs,
	// plus babysitter round diffs from babysits.rounds).
	pushes, err := s.loadPRChurnPushes(ctx, pr.ID)
	if err != nil {
		return nil, err
	}

	in := prchurn.Input{
		Findings: findings,
		Pushes:   pushes,
	}
	rep := prchurn.Analyze(in)

	diag, err := s.latestPRDiagnosis(ctx, s.db.R, pr.ID)
	if err != nil {
		return nil, err
	}

	live := pr.State == "open" || pr.State == "draft"
	holdActive := live && rep.Tripped
	if holdActive && diag != nil {
		// Diagnosis clears the hold for all findings/pushes up to its timestamp.
		// If post-diagnosis commits/findings trip churn all over again, re-hold.
		var postFindings []prchurn.Finding
		for _, f := range findings {
			if f.At.After(diag.CreatedAt) {
				postFindings = append(postFindings, f)
			}
		}
		var postPushes []prchurn.Push
		for _, p := range pushes {
			if p.At.After(diag.CreatedAt) {
				postPushes = append(postPushes, p)
			}
		}
		if len(postFindings) == 0 && len(postPushes) == 0 {
			holdActive = false
		} else {
			postRep := prchurn.Analyze(prchurn.Input{Findings: postFindings, Pushes: postPushes})
			holdActive = postRep.Tripped
		}
	}

	st := &PRChurnStatus{
		PRID:            pr.ID,
		Repo:            pr.Repo,
		Number:          pr.Number,
		HeadSHA:         pr.HeadSHA,
		HoldActive:      holdActive,
		Report:          rep,
		LatestDiagnosis: diag,
		Banner:          prchurn.RenderBanner(pr.Repo, pr.Number, rep, holdActive),
	}
	return &prChurnData{status: st, findings: findings}, nil
}

// loadPRChurnPushes merges pr_events (opened/pushed), stored pr_push_diffs,
// and babysit rounds (carrying runner-captured diffs) into a chronological push list.
func (s *Service) loadPRChurnPushes(ctx context.Context, prID int64) ([]prchurn.Push, error) {
	type pushEntry struct {
		push prchurn.Push
	}
	var ordered []*pushEntry
	bySHA := map[string]*pushEntry{}

	ensure := func(sha string, at time.Time) *pushEntry {
		key := strings.ToLower(strings.TrimSpace(sha))
		if key != "" {
			for k, existing := range bySHA {
				if kernel.SameSHA(k, key) {
					if len(key) > len(k) {
						delete(bySHA, k)
						bySHA[key] = existing
						existing.push.SHA = key
					}
					if existing.push.At.IsZero() && !at.IsZero() {
						existing.push.At = at
					}
					return existing
				}
			}
		}
		e := &pushEntry{push: prchurn.Push{SHA: key, Source: "external", At: at}}
		ordered = append(ordered, e)
		if key != "" {
			bySHA[key] = e
		}
		return e
	}

	// A. pr_events (opened / pushed)
	evRows, err := s.db.R.QueryContext(ctx, `SELECT kind, actor, sha, created_at FROM pr_events
		WHERE pr_id = ? AND kind IN ('opened', 'pushed') AND sha != ''
		ORDER BY created_at, id`, prID)
	if err != nil {
		return nil, err
	}
	prevSHA := ""
	for evRows.Next() {
		var kind, actor, sha string
		var at int64
		if err := evRows.Scan(&kind, &actor, &sha, &at); err != nil {
			_ = evRows.Close()
			return nil, err
		}
		e := ensure(sha, kernel.MillisToTime(at))
		if e.push.Actor == "" {
			e.push.Actor = actor
		}
		if kind == "pushed" && prevSHA != "" && e.push.PrevSHA == "" {
			e.push.PrevSHA = prevSHA
		}
		prevSHA = strings.ToLower(strings.TrimSpace(sha))
	}
	if err := evRows.Err(); err != nil {
		_ = evRows.Close()
		return nil, err
	}
	_ = evRows.Close()

	// B. Stored per-push diffs from pr_push_diffs
	diffRows, err := s.db.R.QueryContext(ctx, `SELECT sha, prev_sha, diff, created_at FROM pr_push_diffs
		WHERE pr_id = ? ORDER BY created_at, id`, prID)
	if err != nil {
		return nil, err
	}
	for diffRows.Next() {
		var sha, psha, diff string
		var at int64
		if err := diffRows.Scan(&sha, &psha, &diff, &at); err != nil {
			_ = diffRows.Close()
			return nil, err
		}
		e := ensure(sha, kernel.MillisToTime(at))
		if psha != "" && e.push.PrevSHA == "" {
			e.push.PrevSHA = strings.ToLower(strings.TrimSpace(psha))
		}
		if diff != "" && e.push.Diff == "" {
			e.push.Diff = diff
		}
	}
	if err := diffRows.Err(); err != nil {
		_ = diffRows.Close()
		return nil, err
	}
	_ = diffRows.Close()

	// C. Babysit rounds (covers babysitter pushes and their diffs directly).
	bRows, err := s.db.R.QueryContext(ctx, `SELECT rounds FROM babysits WHERE pr_id = ? ORDER BY id`, prID)
	if err != nil {
		return nil, err
	}
	for bRows.Next() {
		var raw string
		if err := bRows.Scan(&raw); err != nil {
			_ = bRows.Close()
			return nil, err
		}
		var rounds []BabysitRound
		if json.Unmarshal([]byte(raw), &rounds) != nil {
			continue
		}
		for _, r := range rounds {
			if !r.Pushed && r.Diff == "" {
				continue
			}
			sha := kernel.FirstNonEmpty(r.PushSHA, fmt.Sprintf("babysit-round-%d", r.N))
			at := r.EndedAt
			if at.IsZero() {
				at = r.At
			}
			e := ensure(sha, at)
			e.push.Source = "babysit"
			if r.SHA != "" && e.push.PrevSHA == "" {
				e.push.PrevSHA = strings.ToLower(strings.TrimSpace(r.SHA))
			}
			if r.Diff != "" {
				e.push.Diff = r.Diff
			}
		}
	}
	if err := bRows.Err(); err != nil {
		_ = bRows.Close()
		return nil, err
	}
	_ = bRows.Close()

	out := make([]prchurn.Push, 0, len(ordered))
	for _, e := range ordered {
		out = append(out, e.push)
	}
	slices.SortStableFunc(out, func(a, b prchurn.Push) int {
		return a.At.Compare(b.At)
	})
	return out, nil
}

func (s *Service) latestPRDiagnosis(ctx context.Context, q queryer, prID int64) (*prchurn.Diagnosis, error) {
	var d prchurn.Diagnosis
	var at int64
	err := q.QueryRowContext(ctx, `SELECT id, head_sha, verdict, summary, by_kind, by_name, tripped_rounds, max_file_rounds, created_at
		FROM pr_churn_diagnoses WHERE pr_id = ? ORDER BY id DESC LIMIT 1`, prID).
		Scan(&d.ID, &d.HeadSHA, &d.Verdict, &d.Summary, &d.ByKind, &d.ByName, &d.TrippedRounds, &d.MaxFileRounds, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d.CreatedAt = kernel.MillisToTime(at)
	return &d, nil
}

// RecordPRDiagnosis persists an architectural diagnosis verdict for a PR via
// Service.write + t.Emit, clearing the active churn hold so the diagnosed
// redesign can ship.
func (s *Service) RecordPRDiagnosis(ctx context.Context, actor *Actor, prID int64, in PRDiagnosisInput) (*PRChurnStatus, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := actor.Need(PermPullsWrite); err != nil {
		return nil, err
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	projectID, err := s.prAuthority(ctx, actor, pr, RoleEditor)
	if err != nil {
		return nil, err
	}
	verdict := strings.ToLower(strings.TrimSpace(in.Verdict))
	if !slices.Contains(validDiagnosisVerdicts, verdict) {
		return nil, kernel.Invalid("verdict must be one of %s", strings.Join(validDiagnosisVerdicts, ", "))
	}
	summary := strings.TrimSpace(in.Summary)
	if summary == "" {
		return nil, kernel.Invalid("provide an architectural diagnosis summary (-m or -f)")
	}
	if len(summary) > maxCommentLen {
		return nil, kernel.Invalid("diagnosis summary is too long (%d bytes; at most %d)", len(summary), maxCommentLen)
	}

	// Capture deterministic churn snapshot before writing.
	curData, err := s.loadPRChurnData(ctx, pr)
	if err != nil {
		return nil, err
	}
	signalsJSON, _ := json.Marshal(curData.status.Report.Signals)
	hotFilesJSON, _ := json.Marshal(curData.status.Report.HotFiles)

	byKind := "person"
	byName := kernel.FirstNonEmpty(actor.User.DisplayName, actor.User.Username)
	agentName := actor.AgentName()
	if agentName != "" {
		byKind = "agent"
		byName = agentName
	}

	err = s.write(ctx, actor, func(t *tx) error {
		now := s.nowMS()
		var userID any
		if actor.User.ID != 0 {
			userID = actor.User.ID
		}
		sessID, sessTask := t.sessionStamp(ctx)
		if _, err := t.ExecContext(ctx, `INSERT INTO pr_churn_diagnoses(
			pr_id, head_sha, verdict, summary, signals, hot_files, tripped_rounds, max_file_rounds,
			by_kind, by_name, user_id, agent, created_at, session_id, session_issue_id)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			pr.ID, pr.HeadSHA, verdict, summary, string(signalsJSON), string(hotFilesJSON),
			curData.status.Report.PushesWithFindings, curData.status.Report.MaxFileRounds,
			byKind, byName, userID, agentName, now, sessID, sessTask); err != nil {
			return err
		}
		target := fmt.Sprintf("%s#%d", pr.Repo, pr.Number)
		t.Audit(AuditEntry{
			Action:     "pr.churn_diagnosed",
			Category:   kernel.AuditControl,
			ProjectID:  projectID,
			TargetType: "pr",
			TargetID:   pr.ID,
			Target:     target,
			URL:        pr.URL,
			Detail:     fmt.Sprintf("recorded architectural diagnosis (%s): %s", verdict, kernel.Excerpt(strings.Join(strings.Fields(summary), " "), 200)),
		})
		t.Emit(&Event{
			Kind:      EvPRChurnDiagnosed,
			ProjectID: projectID,
			New:       verdict,
			Data: map[string]any{
				"pr_id":    pr.ID,
				"repo":     pr.Repo,
				"number":   pr.Number,
				"head_sha": pr.HeadSHA,
				"verdict":  verdict,
				"by_name":  byName,
			},
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.PRChurn(ctx, actor, pr.ID)
}

// RecordPRPushDiff stores a bounded unified diff for a PR push so offline
// heuristic-churn analysis works across external pushes as well as babysitter
// rounds.
func (s *Service) RecordPRPushDiff(ctx context.Context, prID int64, prevSHA, sha, diff string) error {
	sha = strings.TrimSpace(sha)
	if prID == 0 || sha == "" || strings.TrimSpace(diff) == "" {
		return nil
	}
	diff = kernel.TruncateBytes(diff, maxPushDiffBytes)
	return s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO pr_push_diffs(pr_id, sha, prev_sha, diff, created_at) VALUES (?,?,?,?,?)`,
			prID, sha, strings.TrimSpace(prevSHA), diff, s.nowMS())
		return err
	})
}

// onPRChurnEvent reacts in dispatch to PR pushes by capturing the commit diff
// between the previous head SHA and the new head SHA into pr_push_diffs, to a
// recorded diagnosis by looking at the pull request's merge and babysit again,
// to completed automatic diagnosis jobs by waking the PR's babysit and merge,
// and to churn-producing review/audit/push events on armed unbabysat PRs.
func (s *Service) onPRChurnEvent(ctx context.Context, e *Event) {
	if e.Kind == EvRunnerJobFinished {
		if src, _ := e.Data["source"].(string); src == prChurnDiagnoseSource {
			if prID, _ := e.Data["source_id"].(int64); prID != 0 {
				s.goBG(func() {
					bg := withoutLineLocks(context.WithoutCancel(ctx))
					s.maybeAutoMerge(bg, prID)
					s.nudgeBabysit(prID, false)
				})
			}
		}
		return
	}
	prID := eventPRID(e)
	if prID == 0 {
		return
	}
	if e.Kind == EvPRChurnDiagnosed {
		s.goBG(func() {
			s.maybeAutoMerge(withoutLineLocks(context.WithoutCancel(ctx)), prID)
			s.nudgeBabysit(prID, false)
		})
		return
	}
	if e.Kind == EvPRActivity && e.New == "pushed" {
		s.goBG(func() {
			bg := withoutLineLocks(context.WithoutCancel(ctx))
			s.capturePRPushDiff(bg, prID)
			s.maybeDispatchChurnDiagnosisIfUnbabysat(bg, prID)
		})
		return
	}
	if e.Kind == EvPRComment || e.Kind == EvPRReview || e.Kind == EvBotRun || e.Kind == EvCodeAudit {
		s.goBG(func() {
			s.maybeDispatchChurnDiagnosisIfUnbabysat(withoutLineLocks(context.WithoutCancel(ctx)), prID)
		})
	}
}

func (s *Service) capturePRPushDiff(ctx context.Context, prID int64) {
	cd, ok := s.Forges.(ForgeCommitDiff)
	if !ok {
		return
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || pr.HeadSHA == "" || pr.Outside || (pr.State != "open" && pr.State != "draft") {
		return
	}
	var exists int
	if s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM pr_push_diffs WHERE pr_id = ? AND sha = ?`, pr.ID, pr.HeadSHA).Scan(&exists) == nil && exists > 0 {
		return
	}
	var prevSHA string
	_ = s.db.R.QueryRowContext(ctx, `SELECT sha FROM pr_events WHERE pr_id = ? AND kind IN ('opened', 'pushed') AND sha != '' AND sha != ? ORDER BY created_at DESC, id DESC LIMIT 1`,
		pr.ID, pr.HeadSHA).Scan(&prevSHA)
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, pushDiffTimeout)
	defer cancel()
	diff, err := cd.CompareDiff(rctx, f, pr.Repo, prevSHA, pr.HeadSHA)
	if err != nil {
		// the push is left out of heuristic-churn analysis, and the log says so
		s.log.WarnContext(ctx, "read a PR push's diff for churn analysis", "repo", pr.Repo, "number", pr.Number, "sha", kernel.ShortSHA(pr.HeadSHA), "err", err)
		return
	}
	if strings.TrimSpace(diff) == "" {
		return
	}
	if err := s.RecordPRPushDiff(ctx, pr.ID, prevSHA, pr.HeadSHA, diff); err != nil {
		s.log.WarnContext(ctx, "record PR push diff", "pr", pr.ID, "sha", kernel.ShortSHA(pr.HeadSHA), "err", err)
	}
}

// refuseChurnShip refuses a ship to an already-open PR under an active
// deterministic churn hold, mirroring refuseDiagnoseShip (WP-2232, WP-ADR170).
func (s *Service) refuseChurnShip(ctx context.Context, prID int64) error {
	if prID == 0 {
		return nil
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	data, err := s.loadPRChurnData(ctx, pr)
	if err != nil {
		return err
	}
	if !data.status.HoldActive {
		return nil
	}
	return kernel.Invalid("%s on %s#%d: %s. Stop routine symptom-patching and record an architectural diagnosis first (wp pr diagnose %d --verdict rearchitect|simplify|narrow|defer|proceed -m \"root cause and plan\"), then ship the structural fix",
		prchurn.BannerHeading, pr.Repo, pr.Number, strings.Join(data.status.Report.Reasons, "; "), pr.Number)
}

// churnHoldPrefix starts the readiness reason of an armed pull request held
// for review churn.
const churnHoldPrefix = "review churn holds it until an architectural diagnosis is recorded"

// churnHoldReason is the readiness reason an armed merge waits on under a
// churn hold. It stays the same while the hold lasts (the hot files and
// counts may change), so merge_holds keeps one hold, and it quotes nothing
// from the forge.
func churnHoldReason(number int) string {
	return fmt.Sprintf("%s (wp pr diagnose %d)", churnHoldPrefix, number)
}

// churnHeld says whether pr is under an active churn hold.
func (s *Service) churnHeld(ctx context.Context, pr *PullRequest) (bool, error) {
	if pr == nil {
		return false, nil
	}
	data, err := s.loadPRChurnData(ctx, pr)
	if err != nil {
		return false, err
	}
	return data.status.HoldActive, nil
}

// refuseChurnMerge refuses an agent merge of a PR under an active churn hold;
// a person may still merge directly (mirroring refuseDiagnoseMerge). An
// armed merge is held by the same hold through readiness (reviewHolds),
// whoever armed it.
func (s *Service) refuseChurnMerge(ctx context.Context, actor *Actor, pr *PullRequest) error {
	if actor == nil || actor.AgentName() == "" || pr == nil {
		return nil
	}
	data, err := s.loadPRChurnData(ctx, pr)
	if err != nil {
		return err
	}
	if !data.status.HoldActive {
		return nil
	}
	return kernel.Invalid("%s on %s#%d: %s. Record an architectural diagnosis first (wp pr diagnose %d --verdict rearchitect|simplify|narrow|defer|proceed -m \"...\"); a person can still merge this pull request directly",
		prchurn.BannerHeading, pr.Repo, pr.Number, strings.Join(data.status.Report.Reasons, "; "), pr.Number)
}
