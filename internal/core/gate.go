package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// Gate states, the words forges use for a commit status.
const (
	GatePending = "pending"
	GateSuccess = "success"
	GateFailure = "failure"
)

const (
	gateRecheck         = 2 * time.Minute
	gateNoteLimit       = 140
	diffTooLargeSummary = "the diff is too large to review"
)

// PRGate is a pull request's review gate as last posted.
type PRGate struct {
	Enabled  bool   `json:"enabled"`
	Severity string `json:"severity"` // findings at or above block: critical, high, medium, low
	State    string `json:"state"`    // pending, success, failure; "" before the first post
	Note     string `json:"note"`
	SHA      string `json:"sha"`
	Open     int    `json:"open"`  // blocking findings
	Below    int    `json:"below"` // open findings below the gate
}

// gateConfigErr says whether a repo has the review gate on and at what
// severity (the strictest, when several projects attach the repo). A failed
// read of the setting is an error, never "gate off": callers hold or retry.
func (s *Service) gateConfigErr(ctx context.Context, forgeID int64, repo string) (bool, string, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT gate_severity FROM project_repos WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND review_gate = 1`, forgeID, repo)
	if err != nil {
		return false, "", err
	}
	defer rows.Close()
	on, sev := false, "critical"
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return false, "", err
		}
		if v, ok := parseSeverity(v); ok && (!on || severityRank(v) > severityRank(sev)) {
			sev = v
		}
		on = true
	}
	if err := rows.Err(); err != nil {
		return false, "", err
	}
	if !on {
		return false, "", nil
	}
	return true, sev, nil
}

// shortClaim is the start of a finding's claim, for a status line.
func shortClaim(claim string, max int) string {
	c := strings.Join(strings.Fields(claim), " ")
	if i := strings.IndexAny(c, ".:;"); i > 8 && i < max {
		c = c[:i]
	}
	if r := []rune(c); len(r) > max {
		c = strings.TrimSpace(string(r[:max-1])) + "…"
	}
	return c
}

// computeGate decides a pull request's gate from its runs and findings.
func (s *Service) computeGate(ctx context.Context, pr *PullRequest, sev string) (state, note string, open, below int, err error) {
	findings, err := s.prFindings(ctx, s.db.R, pr.ID)
	if err != nil {
		return
	}
	var blocking []*findingRow
	total := 0
	for _, f := range findings {
		total++
		if f.State != FindingOpen {
			continue
		}
		if blocksGate(f.Severity, sev) {
			blocking = append(blocking, f)
		} else {
			below++
		}
	}
	open = len(blocking)
	var running, queued, waiting int
	if err = s.db.R.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'queued' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'queued' AND error != '' AND instr(error, ?) = 0 THEN 1 ELSE 0 END), 0)
		FROM bot_runs WHERE pr_id = ? AND kind = 'review' AND head_sha = ? AND status IN ('queued','running')`, dailyLimitWaitText, pr.ID, pr.HeadSHA).Scan(&running, &queued, &waiting); err != nil {
		return
	}
	// The review wait lets go of a review nobody has started (or one parked
	// until the daily quota reset), not of one that ran, found models down or
	// cooling down, and waits to run again: the gate must not pass a head whose
	// review hasn't completed (WP-1916, WP-2137).
	if queued > 0 && s.reviewWaitOver(ctx, pr) {
		queued = waiting
	}
	running += queued
	// Look at the latest finished review run for this head so an expired or
	// queued retry never masks an earlier failed or incomplete review.
	var last, lastErr, lastSummary string
	var lastDropped, lastCut int
	if rerr := s.db.R.QueryRowContext(ctx, `SELECT status, error, summary, dropped_files, diff_cut FROM bot_runs WHERE pr_id = ? AND kind = 'review' AND head_sha = ? AND status IN ('done', 'failed', 'skipped') ORDER BY id DESC LIMIT 1`, pr.ID, pr.HeadSHA).Scan(&last, &lastErr, &lastSummary, &lastDropped, &lastCut); rerr != nil && !errors.Is(rerr, sql.ErrNoRows) {
		return state, note, open, below, rerr
	}
	switch {
	case running > 0:
		return GatePending, "Review in progress", open, below, nil
	case last == "failed":
		const tail = "; comment @waypoint review to try again"
		reason := "The review didn't run (every model failed)"
		if lastErr != "" {
			reason = clipRunes("The review didn't run: "+lastErr, gateNoteLimit-utf8.RuneCountInString(tail))
		}
		return GateFailure, reason + tail, open, below, nil
	case open > 0:
		items := make([]string, 0, open)
		for _, f := range blocking {
			if f.private {
				items = append(items, priority(f.Severity)+" (a private file)")
			} else {
				items = append(items, priority(f.Severity)+" "+shortClaim(f.Claim, 32))
			}
		}
		head := fmt.Sprintf("%d open finding%s: ", open, plural(open))
		return GateFailure, clipRunes(head+strings.Join(items, ", "), gateNoteLimit), open, below, nil
	case last == "done" && (lastDropped > 0 || lastCut != 0):
		const tail = "; comment @waypoint full review to retry or merge by hand"
		var reason string
		switch {
		case lastDropped > 0 && lastCut != 0:
			reason = fmt.Sprintf("Incomplete review: %d file%s left unreviewed and diff truncated", lastDropped, plural(lastDropped))
		case lastDropped > 0:
			reason = fmt.Sprintf("Incomplete review: %d file%s left unreviewed", lastDropped, plural(lastDropped))
		default:
			reason = "Incomplete review: a file diff was truncated to fit"
		}
		return GateFailure, clipRunes(reason, gateNoteLimit-utf8.RuneCountInString(tail)) + tail, open, below, nil
	case last == "skipped" && lastSummary == diffTooLargeSummary:
		return GateFailure, "Incomplete review: the diff is too large to review; merge by hand", open, below, nil
	case below > 0:
		return GateSuccess, fmt.Sprintf("No blocking findings (%d below %s)", below, priority(sev)), open, below, nil
	case total > 0:
		return GateSuccess, fmt.Sprintf("All %d finding%s resolved", total, plural(total)), open, below, nil
	case last == "done" && strings.HasPrefix(lastSummary, signedOffSummary), last == "skipped" && carriedSignedOff(lastSummary):
		return GateSuccess, "Reviewed: no issues found", open, below, nil
	}
	return GateSuccess, "No open findings", open, below, nil
}

// evalGate works out a pull request's gate and posts the status when it
// changed (or the head did).
func (s *Service) evalGate(ctx context.Context, prID int64) error {
	defer forgeLocks.lock(fmt.Sprintf("gate:%d", prID))()
	pr, err := s.prByID(ctx, s.db.R, prID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if (pr.State != "open" && pr.State != "draft") || pr.HeadSHA == "" || pr.Outside {
		return nil
	}
	enabled, sev, err := s.gateConfigErr(ctx, pr.ForgeID, pr.Repo)
	if err != nil {
		return err
	}
	if !enabled {
		return s.gateOff(ctx, pr)
	}
	state, note, open, below, err := s.computeGate(ctx, pr, sev)
	if err != nil {
		return err
	}
	now := s.nowMS()
	if pr.GateState == state && pr.gateNote == note && pr.gateSHA == pr.HeadSHA && pr.gateOpen == open {
		_, err = s.db.W.ExecContext(ctx, `UPDATE pull_requests SET gate_checked_at = ? WHERE id = ?`, now, pr.ID)
		return err
	}
	projects, err := s.projectsOfRepo(ctx, pr.ForgeID, pr.Repo)
	if err != nil {
		return fmt.Errorf("read the projects of %s: %w", pr.Repo, err)
	}
	// Re-check outside right before posting to close the window against a
	// concurrent screenPull re-hold (which does not hold the gate lock).
	var stillOutside bool
	if err := s.db.R.QueryRowContext(ctx, `SELECT outside FROM pull_requests WHERE id = ?`, pr.ID).Scan(&stillOutside); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if stillOutside {
		return nil
	}
	if err := s.postGateStatus(ctx, pr, state, note); err != nil {
		return err
	}
	changed := pr.GateState != state || pr.gateSHA != pr.HeadSHA || pr.gateOpen != open
	stored := false
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE pull_requests SET gate_state = ?, gate_note = ?, gate_sha = ?, gate_open = ?, gate_checked_at = ? WHERE id = ? AND outside = 0`,
			state, note, pr.HeadSHA, open, now, pr.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		stored = true
		if !changed {
			return nil
		}
		for _, pid := range projects {
			t.emit(&Event{Kind: EvPRReviewGate, ProjectID: pid, New: state, Data: prEventData(pr, map[string]any{
				"pr": pr.ID, "sha": pr.HeadSHA, "state": state, "open": open, "below": below, "note": note})})
		}
		return nil
	})
	if err == nil && !stored && state != GatePending {
		// The pull request became outside=1 while we posted status; revoke the
		// non-pending status under the gate lock so branch protection doesn't
		// keep it, and mark gate_checked_at=0 for CheckGates retry if posting fails.
		var nowOutside bool
		var curHead string
		if qerr := s.db.R.QueryRowContext(ctx, `SELECT outside, head_sha FROM pull_requests WHERE id = ?`, pr.ID).Scan(&nowOutside, &curHead); qerr == nil && nowOutside && curHead == pr.HeadSHA {
			if rerr := s.postGateStatus(ctx, pr, GatePending, outsideGateNote); rerr != nil {
				_, _ = s.db.W.ExecContext(ctx, `UPDATE pull_requests SET gate_state = ?, gate_note = '', gate_sha = ?, gate_open = 0, gate_checked_at = 0 WHERE id = ? AND outside = 1 AND head_sha = ?`,
					GatePending, pr.HeadSHA, pr.ID, pr.HeadSHA)
			} else {
				_, _ = s.db.W.ExecContext(ctx, `UPDATE pull_requests SET gate_state = ?, gate_note = ?, gate_sha = ?, gate_open = 0, gate_checked_at = ? WHERE id = ? AND outside = 1 AND head_sha = ?`,
					GatePending, outsideGateNote, pr.HeadSHA, s.nowMS(), pr.ID, pr.HeadSHA)
			}
		}
	}
	if err == nil && stored && state == GateSuccess {
		s.goBG(func() { s.maybeAutoMerge(withoutLineLocks(context.WithoutCancel(ctx)), pr.ID) })
	}
	return err
}

// revokeOutsideGate overwrites a stale gate status on a re-held outside pull
// request with pending under the per-PR gate lock, and records gate_note =
// outsideGateNote only once the forge accepts it (so CheckGates retries on
// transient forge failures).
func (s *Service) revokeOutsideGate(ctx context.Context, prID int64) error {
	defer forgeLocks.lock(fmt.Sprintf("gate:%d", prID))()
	pr, err := s.prByID(ctx, s.db.R, prID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !pr.Outside || (pr.State != "open" && pr.State != "draft") || pr.HeadSHA == "" {
		return nil
	}
	if pr.gateSHA != pr.HeadSHA || pr.GateState == "" || pr.gateNote == outsideGateNote {
		return nil
	}
	on, _, err := s.gateConfigErr(ctx, pr.ForgeID, pr.Repo)
	if err != nil {
		return err
	}
	if !on {
		_, err = s.db.W.ExecContext(ctx, `UPDATE pull_requests SET gate_state = '', gate_note = '', gate_sha = '', gate_open = 0 WHERE id = ? AND outside = 1`, pr.ID)
		return err
	}
	if err := s.postGateStatus(ctx, pr, GatePending, outsideGateNote); err != nil {
		return err
	}
	_, err = s.db.W.ExecContext(ctx, `UPDATE pull_requests SET gate_state = ?, gate_note = ?, gate_sha = ?, gate_open = 0, gate_checked_at = ?
		WHERE id = ? AND outside = 1 AND head_sha = ?`, GatePending, outsideGateNote, pr.HeadSHA, s.nowMS(), pr.ID, pr.HeadSHA)
	return err
}

// cleanupOutsidePR disarms any lingering arm/queue state and revokes any
// unrevoked gate status on an outside=1 PR (including rows that predated this
// deploy, audit #2806.3).
func (s *Service) cleanupOutsidePR(ctx context.Context, prID int64) error {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil || !pr.Outside || (pr.State != "open" && pr.State != "draft") {
		return err
	}
	if pr.ArmedAt != nil || pr.QueuedAt != nil {
		wasArmed := pr.ArmedAt != nil
		wasQueued := pr.QueuedAt != nil
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			res, err := t.ExecContext(ctx, `UPDATE pull_requests SET
				armed_at = NULL, armed_by = NULL, armed_agent = '', armed_style = '', armed_note = '',
				armed_label = CASE WHEN armed_label = 1 THEN 0 ELSE armed_label END,
				merge_wake_at = NULL, merge_retry_n = 0, queued_at = NULL
				WHERE id = ? AND outside = 1 AND (armed_at IS NOT NULL OR queued_at IS NOT NULL)`, pr.ID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return nil
			}
			if err := closeLineSpan(ctx, t, pr.ID, s.now(), "disarmed"); err != nil {
				return err
			}
			if wasArmed {
				if projectID, perr := s.attachedProject(ctx, t, pr.ForgeID, pr.Repo); perr == nil && projectID != 0 {
					t.audit(AuditEntry{Action: "pr.disarm", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
						Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL,
						Detail: "took merge when ready off “" + cmp(pr.Title, fmt.Sprintf("#%d", pr.Number)) + "”: pull request is from outside and waits for approval", Actor: "Waypoint"})
					t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "disarmed", Data: map[string]any{"pr_id": pr.ID}})
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if wasQueued {
			s.goBG(func() { s.nudgeLine(withoutLineLocks(context.WithoutCancel(ctx)), pr) })
		}
	}
	if err := s.revokeOutsideGate(ctx, prID); err != nil {
		// Record backoff when CheckGates fails to post the pending revoke so
		// permanently failing outside rows don't crowd out other PRs (audit #2827.2).
		if pr.HeadSHA != "" {
			if _, berr := s.db.W.ExecContext(ctx, `UPDATE pull_requests SET gate_state = ?, gate_note = '', gate_open = 0, gate_checked_at = ?
				WHERE id = ? AND outside = 1 AND head_sha = ? AND gate_sha = head_sha AND gate_note != ?`,
				GatePending, s.nowMS(), pr.ID, pr.HeadSHA, outsideGateNote); berr != nil && readFault(berr) {
				s.log.WarnContext(ctx, "record outside gate revoke backoff", "pull request", pr.ID, "err", berr)
			}
		}
		return err
	}
	return nil
}

// gateOff takes down a gate that was switched off: a failing status must
// not stay on a pull request the gate no longer applies to.
func (s *Service) gateOff(ctx context.Context, pr *PullRequest) error {
	if pr.GateState == "" {
		return nil
	}
	if pr.GateState != GateSuccess || pr.gateSHA != pr.HeadSHA {
		if err := s.postGateStatus(ctx, pr, GateSuccess, "The review gate is off for this repo"); err != nil {
			return err
		}
	}
	_, err := s.db.W.ExecContext(ctx, `UPDATE pull_requests SET gate_state = '', gate_note = '', gate_sha = '', gate_open = 0 WHERE id = ?`, pr.ID)
	return err
}

func (s *Service) postGateStatus(ctx context.Context, pr *PullRequest, state, note string) error {
	cl, ok := s.Forges.(ForgeChecks)
	if !ok {
		return nil
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the forge to post the %s status: %w", gateContext, err)
	}
	if f.token == "" {
		return nil
	}
	target := ""
	if base := s.BaseURL(); base != "" {
		target = fmt.Sprintf("%s/agents?tab=pulls&pr=%d", base, pr.ID)
	}
	err = cl.SetCommitStatus(ctx, f, pr.Repo, pr.HeadSHA, CommitStatusPost{Context: gateContext, State: state, Description: note, TargetURL: target})
	if err != nil {
		return fmt.Errorf("post the %s status: %w", gateContext, err)
	}
	return nil
}

// checkPR re-reads a pull request's threads and re-evaluates its gate:
// after review and comment webhooks, a person's action in Waypoint, an
// "@waypoint check", and every few minutes while the gate fails.
func (s *Service) checkPR(ctx context.Context, prID int64, why string) {
	if err := s.checkPRErr(ctx, prID, why); readFault(err) && !errors.Is(err, ErrNotFound) && !isStatus(err, http.StatusNotFound) {
		s.log.WarnContext(ctx, "check a pull request", "pr", prID, "why", why, "err", err)
	}
}

// checkPRErr is checkPR that also returns why the gate could not be
// evaluated, for callers (the final merge check) that must not go on then.
func (s *Service) checkPRErr(ctx context.Context, prID int64, why string) error {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return err
	}
	if (pr.State != "open" && pr.State != "draft") || pr.Outside {
		return nil
	}
	var findings int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM bot_findings WHERE pr_id = ? AND state != 'dropped'`, pr.ID).Scan(&findings); err != nil {
		return err
	}
	if findings > 0 {
		f, err := s.forgeByID(ctx, pr.ForgeID)
		if err == nil {
			_, err = s.syncFindings(ctx, f, pr, true)
		}
		if err != nil {
			s.log.WarnContext(ctx, "sync review threads", "repo", pr.Repo, "number", pr.Number, "why", why, "err", err)
			if gerr := s.evalGate(ctx, pr.ID); gerr != nil {
				return gerr
			}
			return fmt.Errorf("sync review threads: %w", err)
		}
	}
	if err := s.evalGate(ctx, pr.ID); err != nil {
		s.log.WarnContext(ctx, "review gate", "repo", pr.Repo, "number", pr.Number, "why", why, "err", err)
		return err
	}
	return nil
}

// CheckGates looks again at pull requests whose gate is failing (Forgejo
// sends no event when a thread is resolved) and at pending ones whose
// review may have stopped.
func (s *Service) CheckGates(ctx context.Context) {
	cut := s.nowMS() - gateRecheck.Milliseconds() + 5000
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, gate_state, outside FROM pull_requests
		WHERE state IN ('open','draft')
			AND (
				(outside = 0 AND gate_state IN ('failure','pending') AND gate_checked_at < ?)
				OR (outside = 1 AND (
					armed_at IS NOT NULL
					OR queued_at IS NOT NULL
					OR (gate_state != '' AND gate_sha = head_sha AND head_sha != '' AND gate_note != ? AND (gate_state != 'pending' OR gate_checked_at < ?))
				))
			)
		ORDER BY gate_checked_at ASC, id ASC LIMIT 100`, cut, outsideGateNote, cut)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "list the pull requests whose gate is due", "err", err)
		}
		return
	}
	type item struct {
		id      int64
		state   string
		outside bool
	}
	var list []item
	for rows.Next() {
		var x item
		if rows.Scan(&x.id, &x.state, &x.outside) == nil {
			list = append(list, x)
		}
	}
	rows.Close()
	for _, x := range list {
		if ctx.Err() != nil {
			return
		}
		switch {
		case x.outside:
			if err := s.cleanupOutsidePR(ctx, x.id); err != nil {
				s.log.WarnContext(ctx, "clean up outside pull request gate/arm", "pull request", x.id, "err", err)
			}
		case x.state == GateFailure:
			s.checkPR(ctx, x.id, "periodic")
		default:
			if err := s.evalGate(ctx, x.id); err != nil {
				s.log.WarnContext(ctx, "review gate", "pull request", x.id, "err", err)
			}
		}
	}
}

// SetRepoGate turns a repo's review gate on or off and sets the severity
// it blocks at (P0..P3 or critical..low); nil leaves a setting alone.
func (s *Service) SetRepoGate(ctx context.Context, actor *Actor, projectRef string, id int64, on *bool, severity *string) error {
	p, err := s.projectByRef(ctx, s.db.R, projectRef)
	if err != nil {
		return err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleOwner); err != nil {
		return err
	}
	sev := ""
	if severity != nil {
		v, ok := parseSeverity(*severity)
		if !ok {
			return invalid("gate severity must be P0, P1, P2 or P3 (critical, high, medium, low)")
		}
		sev = v
	}
	var forgeID int64
	var repo string
	err = s.write(ctx, actor, func(t *tx) error {
		if err := t.QueryRowContext(ctx, `SELECT forge_id, repo FROM project_repos WHERE id = ? AND project_id = ?`, id, p.ID).Scan(&forgeID, &repo); err != nil {
			return notFound("project repo")
		}
		if on != nil {
			if _, err := t.ExecContext(ctx, `UPDATE project_repos SET review_gate = ? WHERE id = ?`, boolInt(*on), id); err != nil {
				return err
			}
		}
		if severity != nil {
			if _, err := t.ExecContext(ctx, `UPDATE project_repos SET gate_severity = ? WHERE id = ?`, sev, id); err != nil {
				return err
			}
		}
		t.audit(AuditEntry{Action: "repo.review_gate", Category: AuditSettings, ProjectID: p.ID, TargetType: "repo", TargetID: id, Target: repo,
			Detail: "changed the review gate on " + repo})
		return nil
	})
	if err != nil {
		return err
	}
	s.goBG(func() { s.regate(withoutLineLocks(context.WithoutCancel(ctx)), forgeID, repo) })
	return nil
}

// regate evaluates the gate of every open pull request of a repo, after
// its settings changed.
func (s *Service) regate(ctx context.Context, forgeID int64, repo string) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM pull_requests WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND state IN ('open','draft') AND outside = 0`, forgeID, repo)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if err := s.evalGate(ctx, id); readFault(err) && !errors.Is(err, ErrNotFound) && !isStatus(err, http.StatusNotFound) {
			s.log.WarnContext(ctx, "evaluate a pull request's review gate", "pr", id, "repo", repo, "err", err)
		}
	}
}

// markGatePending stops a stored green gate from standing for a head whose
// gate couldn't be re-evaluated: readiness then waits, and CheckGates looks
// again (WP-428). A failing or unset gate is left alone.
func (s *Service) markGatePending(ctx context.Context, prID int64) {
	if _, err := s.db.W.ExecContext(ctx, `UPDATE pull_requests SET gate_state = ?, gate_checked_at = 0 WHERE id = ? AND gate_state = ?`, GatePending, prID, GateSuccess); err != nil {
		s.log.WarnContext(ctx, "best-effort write failed", "err", err)
	}
}
