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
	"git.jmann.me/claude/waypoint/internal/core/stages"
)

const (
	// doctorStrandedAuditIdle is how long a finished pre-PR / branch audit with
	// unresolved findings may sit without owning session activity or polling
	// before wp ci doctor surfaces it as a read-only info finding (WP-2255).
	doctorStrandedAuditIdle = 30 * time.Minute

	// doctorStrandedAuditWindow bounds how far back doctorStrandedAudits scans
	// finished audits so ancient abandoned branches do not accumulate forever.
	doctorStrandedAuditWindow = strandedShowDays * 24 * time.Hour
)

// anyHeld reports whether session currently has an open or lingering ship wait
// (AwaitShipNews / AwaitShipChecks) at now. Read-only.
func (w *shipWaits) anyHeld(session int64, now time.Time) bool {
	if session == 0 {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range w.by[session] {
		if e.open > 0 || now.Before(e.until) {
			return true
		}
	}
	return false
}

// auditRoundID returns the review round ID referenced by requestKey (reviewer,
// council sibling, or mark-check audit), or 0 for any other key.
func auditRoundID(requestKey string) int64 {
	if r := roundOfKey(requestKey); r > 0 {
		return r
	}
	if r, _, ok := parseCheckAuditKey(requestKey); ok && r > 0 {
		return r
	}
	return 0
}

// auditStageID returns the structured_stage_runs ID referenced by a
// stage-review:<id>:... request key, or 0 for any other key.
func auditStageID(requestKey string) int64 {
	rest, ok := strings.CutPrefix(requestKey, "stage-review:")
	if !ok {
		return 0
	}
	num, _, _ := strings.Cut(rest, ":")
	id, err := strconv.ParseInt(num, 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

type strandedAuditRow struct {
	id         int64
	projectID  int64
	forgeID    int64
	repo       string
	target     string
	ref        string
	base       string
	prID       int64
	prNumber   int
	title      string
	purpose    string
	requestKey string
	sessionID  int64
	toSHA      string
	createdAt  int64
	finishedAt int64
	todo       int
	total      int
}

// doctorStrandedAudits returns strictly read-only info-level `stranded_audit`
// findings for finished (`status = 'done'`) pre-PR / branch audits that still
// have unresolved (`to_do > 0`) findings, have had no owning session activity
// or poll for at least doctorStrandedAuditIdle (>= 30m), and are not already
// merged/closed, resolved, or superseded by a newer audit (WP-2255).
//
// Strictly read-only: never wakes sessions, spawns runner jobs, injects
// prompts, or escalates to notifications/ciNotifyKinds.
func (s *Service) doctorStrandedAudits(ctx context.Context, actor *Actor, now time.Time) (out []CIFinding, _ error) {
	// cands is ordered by audit id, so stable-sorting by repo keeps numeric audit
	// id order within each repo. Deferred so partial results (timeout, error
	// returns) are ordered too.
	defer func() {
		slices.SortStableFunc(out, func(a, b CIFinding) int {
			return strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo))
		})
	}()
	sinceMS := now.Add(-doctorStrandedAuditWindow).UnixMilli()
	cutoffMS := now.Add(-doctorStrandedAuditIdle).UnixMilli()

	// #nosec G202 -- findingToDoSQL is a package constant; values are bound.
	rows, err := s.db.R.QueryContext(ctx, `SELECT a.id, a.project_id, a.forge_id, a.repo, a.target, a.ref, a.base,
		  coalesce(a.pr_id, 0), a.pr_number, a.title, a.purpose, a.request_key,
		  coalesce(a.session_id, 0), a.to_sha, a.created_at, coalesce(a.finished_at, a.created_at),
		  (SELECT count(*) FROM code_audit_findings f WHERE f.audit_id = a.id AND `+findingToDoSQL+`),
		  (SELECT count(*) FROM code_audit_findings f WHERE f.audit_id = a.id)
		FROM code_audits a
		WHERE a.status = 'done'
		  AND a.requeued_as IS NULL
		  AND a.pr_id IS NULL
		  AND a.purpose NOT IN (?, ?)
		  AND (a.target = 'branch' OR (a.purpose IN (?, ?, ?) AND a.pr_id IS NULL))
		  AND coalesce(a.finished_at, a.created_at) >= ?
		  AND coalesce(a.finished_at, a.created_at) <= ?
		  AND EXISTS (SELECT 1 FROM code_audit_findings f WHERE f.audit_id = a.id AND `+findingToDoSQL+`)
		ORDER BY a.id`,
		AuditFootprint, AuditObjective, AuditReview, AuditCheck, AuditStageReview, sinceMS, cutoffMS)
	if err != nil {
		return nil, err
	}
	var cands []strandedAuditRow
	for rows.Next() {
		var r strandedAuditRow
		if err := rows.Scan(&r.id, &r.projectID, &r.forgeID, &r.repo, &r.target, &r.ref, &r.base,
			&r.prID, &r.prNumber, &r.title, &r.purpose, &r.requestKey,
			&r.sessionID, &r.toSHA, &r.createdAt, &r.finishedAt, &r.todo, &r.total); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if r.todo > 0 {
			cands = append(cands, r)
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}

	projVis := map[int64]bool{}
	for _, a := range cands {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		ok, cached := projVis[a.projectID]
		if !cached {
			err := s.requireProjectRole(ctx, s.db.R, actor, a.projectID, RoleViewer)
			if err == nil {
				ok = true
			} else if kernel.MissingOrDenied(err) {
				ok = false
			} else {
				return out, err
			}
			projVis[a.projectID] = ok
		}
		if !ok {
			continue
		}

		// Collect linked work_log / structured stage context, owning sessions,
		// and task resolution state.
		var sessionIDs []int64
		addSession := func(id int64) {
			if id > 0 && !slices.Contains(sessionIDs, id) {
				sessionIDs = append(sessionIDs, id)
			}
		}
		addSession(a.sessionID)

		roundID := auditRoundID(a.requestKey)
		stageID := auditStageID(a.requestKey)
		var issueID int64
		var issueKey string
		branch := strings.TrimSpace(a.ref)

		// Check linked review round (by request_key or work_log.audit_id).
		if rInfo, found, err := s.strandedAuditRound(ctx, a.id, roundID); err != nil {
			return out, err
		} else if found {
			if roundID == 0 {
				roundID = rInfo.id
			}
			if rInfo.state == RoundSkipped || strings.HasPrefix(rInfo.reason, roundCancelledBy) {
				continue
			}
			if rInfo.issueResolved {
				continue
			}
			addSession(rInfo.sessionID)
			if rInfo.issueID != 0 {
				issueID = rInfo.issueID
				issueKey = rInfo.issueKey
			}
		}

		// Check linked structured stage run (when stage_review or referenced by audit_id).
		if a.purpose == AuditStageReview || stageID > 0 {
			if stInfo, found, err := s.strandedAuditStage(ctx, a.id, stageID); err != nil {
				return out, err
			} else if found {
				if stageID == 0 {
					stageID = stInfo.id
				}
				if !stages.IsActiveState(stInfo.state) || stInfo.issueResolved {
					continue
				}
				addSession(stInfo.sessionID)
				if issueID == 0 && stInfo.issueID != 0 {
					issueID = stInfo.issueID
					issueKey = stInfo.issueKey
				}
				if branch == "" && stInfo.branch != "" {
					branch = stInfo.branch
				}
			}
		}

		// Exclude merged, closed, superseded, or actively babysat PRs.
		if donePR, err := s.strandedAuditPRDoneOrActive(ctx, a, branch); err != nil {
			return out, err
		} else if donePR {
			continue
		}

		// Exclude audits superseded by a newer audit on the same branch/PR/stage/task.
		if sup, err := s.strandedAuditSuperseded(ctx, a, branch, roundID, stageID, issueID); err != nil {
			return out, err
		} else if sup {
			continue
		}

		// Check owning session activity and live polls (< 30m excludes).
		finishedAt := kernel.MillisToTime(a.finishedAt)
		idleSince, active, sessionNote, err := s.strandedAuditSessionIdle(ctx, a, branch, issueID, sessionIDs, finishedAt, now)
		if err != nil {
			return out, err
		}
		if active {
			continue
		}
		idle := now.Sub(idleSince)
		if idle < doctorStrandedAuditIdle {
			continue
		}

		label := kernel.FirstNonEmpty(branch, issueKey)
		title := fmt.Sprintf("%s audit #%d has %d unresolved finding%s (idle %s)",
			a.repo, a.id, a.todo, kernel.PluralS(a.todo), ShortDuration(idle))
		if label != "" {
			title = fmt.Sprintf("%s audit #%d (%s) has %d unresolved finding%s (idle %s)",
				a.repo, a.id, label, a.todo, kernel.PluralS(a.todo), ShortDuration(idle))
		}

		var subject []string
		if branch != "" {
			subject = append(subject, "branch "+branch)
		}
		if issueKey != "" {
			subject = append(subject, issueKey)
		}
		detailHead := fmt.Sprintf("Audit #%d", a.id)
		if len(subject) > 0 {
			detailHead += " (" + strings.Join(subject, ", ") + ")"
		}
		detail := fmt.Sprintf("%s: %d of %d finding%s still to do; finished %s ago, %s.",
			detailHead, a.todo, a.total, kernel.PluralS(a.total), ShortDuration(now.Sub(finishedAt)), sessionNote)

		var url string
		if base := s.BaseURL(); base != "" {
			url = fmt.Sprintf("%s/audits/%d", base, a.id)
		}
		out = append(out, CIFinding{
			Level:  "info",
			Kind:   "stranded_audit",
			Repo:   a.repo,
			PR:     a.prNumber,
			Title:  title,
			Detail: detail,
			Next:   fmt.Sprintf("wp audit show %d", a.id),
			URL:    url,
			key:    fmt.Sprintf("stranded_audit:%d", a.id),
		})
	}

	return out, nil
}

type auditRoundMeta struct {
	id            int64
	state         string
	reason        string
	sessionID     int64
	issueID       int64
	issueKey      string
	issueResolved bool
}

func (s *Service) strandedAuditRound(ctx context.Context, auditID, roundID int64) (auditRoundMeta, bool, error) {
	var m auditRoundMeta
	var resolved sql.NullInt64
	var err error
	if roundID > 0 {
		err = s.db.R.QueryRowContext(ctx, `SELECT w.id, w.state, w.reason, coalesce(w.session_id, 0), coalesce(w.issue_id, 0),
			  coalesce(p.key || '-' || i.number, ''), i.resolved_at
			FROM work_log w
			LEFT JOIN issues i ON i.id = w.issue_id
			LEFT JOIN projects p ON p.id = i.project_id
			WHERE w.id = ? AND w.kind = 'review'`, roundID).
			Scan(&m.id, &m.state, &m.reason, &m.sessionID, &m.issueID, &m.issueKey, &resolved)
	} else {
		err = s.db.R.QueryRowContext(ctx, `SELECT w.id, w.state, w.reason, coalesce(w.session_id, 0), coalesce(w.issue_id, 0),
			  coalesce(p.key || '-' || i.number, ''), i.resolved_at
			FROM work_log w
			LEFT JOIN issues i ON i.id = w.issue_id
			LEFT JOIN projects p ON p.id = i.project_id
			WHERE w.audit_id = ? AND w.kind = 'review'
			ORDER BY w.id DESC LIMIT 1`, auditID).
			Scan(&m.id, &m.state, &m.reason, &m.sessionID, &m.issueID, &m.issueKey, &resolved)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return auditRoundMeta{}, false, nil
	}
	if err != nil {
		return auditRoundMeta{}, false, err
	}
	m.issueResolved = resolved.Valid
	return m, true, nil
}

type auditStageMeta struct {
	id            int64
	state         string
	sessionID     int64
	issueID       int64
	issueKey      string
	issueResolved bool
	branch        string
}

func (s *Service) strandedAuditStage(ctx context.Context, auditID, stageID int64) (auditStageMeta, bool, error) {
	var m auditStageMeta
	var resolved sql.NullInt64
	var err error
	if stageID > 0 {
		err = s.db.R.QueryRowContext(ctx, `SELECT sr.id, sr.state, coalesce(sr.session_id, 0), coalesce(sr.issue_id, 0),
			  coalesce(p.key || '-' || i.number, ''), i.resolved_at, sr.branch
			FROM structured_stage_runs sr
			LEFT JOIN issues i ON i.id = sr.issue_id
			LEFT JOIN projects p ON p.id = i.project_id
			WHERE sr.id = ?`, stageID).
			Scan(&m.id, &m.state, &m.sessionID, &m.issueID, &m.issueKey, &resolved, &m.branch)
	} else {
		err = s.db.R.QueryRowContext(ctx, `SELECT sr.id, sr.state, coalesce(sr.session_id, 0), coalesce(sr.issue_id, 0),
			  coalesce(p.key || '-' || i.number, ''), i.resolved_at, sr.branch
			FROM structured_stage_runs sr
			LEFT JOIN issues i ON i.id = sr.issue_id
			LEFT JOIN projects p ON p.id = i.project_id
			WHERE sr.audit_id = ?
			ORDER BY sr.id DESC LIMIT 1`, auditID).
			Scan(&m.id, &m.state, &m.sessionID, &m.issueID, &m.issueKey, &resolved, &m.branch)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return auditStageMeta{}, false, nil
	}
	if err != nil {
		return auditStageMeta{}, false, err
	}
	m.issueResolved = resolved.Valid
	return m, true, nil
}

// strandedAuditPRDoneOrActive reports whether the audit's associated PR (by
// pr_id or matching branch head_ref) is already merged, closed, superseded, or
// actively being moved by a babysit.
func (s *Service) strandedAuditPRDoneOrActive(ctx context.Context, a strandedAuditRow, branch string) (bool, error) {
	if a.prID != 0 {
		var state string
		var supersededAt sql.NullInt64
		err := s.db.R.QueryRowContext(ctx, `SELECT state, superseded_at FROM pull_requests WHERE id = ?`, a.prID).Scan(&state, &supersededAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if err == nil {
			if state == "merged" || state == "closed" || supersededAt.Valid {
				return true, nil
			}
			b, berr := s.activeBabysit(ctx, s.db.R, a.prID)
			if berr != nil {
				return false, berr
			}
			if b != nil && slices.Contains(queueStates, b.State) {
				return true, nil
			}
		}
		return false, nil
	}
	if branch == "" {
		return false, nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, state, superseded_at, head_sha, coalesce(merged_at, closed_at, 0)
		FROM pull_requests
		WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND head_ref = ?
		ORDER BY id DESC`, a.forgeID, a.repo, branch)
	if err != nil {
		return false, err
	}
	type prMatch struct {
		id         int64
		state      string
		superseded bool
		headSHA    string
		endedMS    int64
	}
	var matches []prMatch
	for rows.Next() {
		var m prMatch
		var sup sql.NullInt64
		if err := rows.Scan(&m.id, &m.state, &sup, &m.headSHA, &m.endedMS); err != nil {
			_ = rows.Close()
			return false, err
		}
		m.superseded = sup.Valid
		matches = append(matches, m)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return false, err
	}
	hasOpen := false
	hasClosedOrMerged := false
	for _, m := range matches {
		if (m.state == "open" || m.state == "draft") && !m.superseded {
			hasOpen = true
			b, berr := s.activeBabysit(ctx, s.db.R, m.id)
			if berr != nil {
				return false, berr
			}
			if b != nil && slices.Contains(queueStates, b.State) {
				return true, nil
			}
			continue
		}
		if m.state == "merged" || m.state == "closed" || m.superseded {
			// Skip an older closed/merged PR from a prior reuse of the same
			// branch name when the audit clearly ran later on a different commit.
			if m.endedMS > 0 && m.endedMS < a.createdAt && (a.toSHA == "" || m.headSHA == "" || !kernel.SameSHA(m.headSHA, a.toSHA)) {
				continue
			}
			hasClosedOrMerged = true
		}
	}
	return !hasOpen && hasClosedOrMerged, nil
}

// strandedAuditSuperseded reports whether a newer queued, running, or finished
// audit supersedes a (on the same stage, PR, branch, or newer review round of
// the same issue), while preserving sibling multi-model audits of the same
// review round.
func (s *Service) strandedAuditSuperseded(ctx context.Context, a strandedAuditRow, branch string, roundID, stageID, issueID int64) (bool, error) {
	isSameRoundSibling := func(newerKey, newerPurpose string) bool {
		if roundID <= 0 {
			return false
		}
		if auditRoundID(newerKey) != roundID {
			return false
		}
		// A newer mark-check audit in the same round supersedes an older mark-check audit.
		if a.purpose == AuditCheck && newerPurpose == AuditCheck {
			return false
		}
		return true
	}

	if stageID > 0 {
		var n int
		err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM code_audits
			WHERE id > ? AND status IN (?, ?, ?) AND purpose = ?
			  AND (request_key LIKE ? OR id IN (SELECT audit_id FROM structured_stage_runs WHERE id = ? AND audit_id IS NOT NULL))`,
			a.id, AuditQueued, AuditRunning, AuditDone, AuditStageReview, fmt.Sprintf("stage-review:%d:%%", stageID), stageID).Scan(&n)
		if err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
	}

	if a.prID != 0 {
		rows, err := s.db.R.QueryContext(ctx, `SELECT request_key, purpose FROM code_audits
			WHERE id > ? AND pr_id = ? AND status IN (?, ?, ?) AND purpose NOT IN (?, ?)`,
			a.id, a.prID, AuditQueued, AuditRunning, AuditDone, AuditFootprint, AuditObjective)
		if err != nil {
			return false, err
		}
		sup := false
		for rows.Next() {
			var rk, purp string
			if err := rows.Scan(&rk, &purp); err != nil {
				_ = rows.Close()
				return false, err
			}
			if !isSameRoundSibling(rk, purp) {
				sup = true
				break
			}
		}
		rerr := rows.Err()
		_ = rows.Close()
		if rerr != nil {
			return false, rerr
		}
		if sup {
			return true, nil
		}
	}

	if branch != "" {
		checkSuperseded := func(query string, args ...any) (bool, error) {
			rows, err := s.db.R.QueryContext(ctx, query, args...)
			if err != nil {
				return false, err
			}
			sup := false
			for rows.Next() {
				var rk, purp string
				if err := rows.Scan(&rk, &purp); err != nil {
					_ = rows.Close()
					return false, err
				}
				if !isSameRoundSibling(rk, purp) {
					sup = true
					break
				}
			}
			rerr := rows.Err()
			_ = rows.Close()
			if rerr != nil {
				return false, rerr
			}
			return sup, nil
		}
		if sup, err := checkSuperseded(`SELECT n.request_key, n.purpose FROM code_audits n
			WHERE n.target = 'branch' AND n.forge_id = ? AND n.repo = ? COLLATE NOCASE AND n.ref = ? AND n.id > ?
			  AND n.status IN (?, ?, ?) AND n.purpose NOT IN (?, ?)`,
			a.forgeID, a.repo, branch, a.id, AuditQueued, AuditRunning, AuditDone, AuditFootprint, AuditObjective); err != nil {
			return false, err
		} else if sup {
			return true, nil
		}
		if sup, err := checkSuperseded(`SELECT n.request_key, n.purpose FROM pull_requests pr
			JOIN code_audits n ON n.pr_id = pr.id
			WHERE pr.forge_id = ? AND pr.repo = ? COLLATE NOCASE AND pr.head_ref = ?
			  AND n.id > ? AND n.target = 'pr'
			  AND n.forge_id = ? AND n.repo = ? COLLATE NOCASE
			  AND n.status IN (?, ?, ?) AND n.purpose NOT IN (?, ?)`,
			a.forgeID, a.repo, branch, a.id, a.forgeID, a.repo, AuditQueued, AuditRunning, AuditDone, AuditFootprint, AuditObjective); err != nil {
			return false, err
		} else if sup {
			return true, nil
		}
	}

	if roundID > 0 && issueID != 0 {
		var n int
		err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM work_log w
			JOIN code_audits ca ON (ca.id = w.audit_id OR ca.request_key = 'review-round:' || w.id OR ca.request_key LIKE 'review-round:' || w.id || ':%')
			WHERE w.kind = 'review' AND w.issue_id = ? AND w.id > ?
			  AND w.state != ? AND w.reason NOT LIKE ?
			  AND ca.id > ? AND ca.status IN (?, ?, ?) AND ca.purpose NOT IN (?, ?)`,
			issueID, roundID, RoundSkipped, roundCancelledBy+"%", a.id, AuditQueued, AuditRunning, AuditDone, AuditFootprint, AuditObjective).Scan(&n)
		if err != nil {
			return false, err
		}
		if n > 0 {
			return true, nil
		}
	}

	return false, nil
}

// strandedAuditSessionIdle checks owning sessions (plus any live session on the
// same branch or issue) and returns the timestamp from which the audit has sat
// idle, whether an owning session is currently active (< 30m or polling), and a
// human-readable note for Detail.
func (s *Service) strandedAuditSessionIdle(ctx context.Context, a strandedAuditRow, branch string, issueID int64, sessionIDs []int64, finishedAt, now time.Time) (time.Time, bool, string, error) {
	idleSince := finishedAt
	anySession := false
	allEnded := len(sessionIDs) > 0
	var lastSeen time.Time

	for _, sid := range sessionIDs {
		if s.shipWaits.anyHeld(sid, now) {
			return time.Time{}, true, "", nil
		}
		var endedAt sql.NullInt64
		var state string
		var seenMS int64
		err := s.db.R.QueryRowContext(ctx, `SELECT ended_at, state, last_seen_at FROM agent_sessions WHERE id = ?`, sid).
			Scan(&endedAt, &state, &seenMS)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return time.Time{}, false, "", err
		}
		anySession = true
		if !endedAt.Valid && state != SessionEnded {
			allEnded = false
		}
		// Include latest delivered session_messages timestamp (e.g., AckShipNews
		// poll delivery, which updates delivered_at without touching last_seen_at).
		var deliveredMS sql.NullInt64
		if derr := s.db.R.QueryRowContext(ctx, `SELECT max(delivered_at) FROM session_messages WHERE session_id = ? AND delivered_at IS NOT NULL`, sid).Scan(&deliveredMS); derr != nil {
			return time.Time{}, false, "", derr
		}
		activityMS := seenMS
		if deliveredMS.Valid && deliveredMS.Int64 > activityMS {
			activityMS = deliveredMS.Int64
		}
		if activityMS > 0 {
			at := kernel.MillisToTime(activityMS)
			if at.After(lastSeen) {
				lastSeen = at
			}
			if at.After(idleSince) {
				idleSince = at
			}
			if now.Sub(at) < doctorStrandedAuditIdle {
				return time.Time{}, true, "", nil
			}
		}
	}

	// Also exclude if another live session has picked up the same branch or issue
	// within the idle threshold (last_seen, delivered ship news, or held ship wait).
	if branch != "" {
		live, err := s.strandedAuditLiveSession(ctx, `SELECT id, last_seen_at FROM agent_sessions
			WHERE ended_at IS NULL AND state != ? AND repo = ? COLLATE NOCASE AND branch = ?`, now,
			SessionEnded, a.repo, branch)
		if err != nil {
			return time.Time{}, false, "", err
		}
		if live {
			return time.Time{}, true, "", nil
		}
	}
	if issueID != 0 {
		live, err := s.strandedAuditLiveSession(ctx, `SELECT x.id, x.last_seen_at FROM agent_sessions x
			WHERE x.ended_at IS NULL AND x.state != ? AND x.issue_id = ?
			UNION
			SELECT x.id, x.last_seen_at FROM agent_runs r
			JOIN agent_sessions x ON x.id = r.session_id
			WHERE r.issue_id = ? AND r.ended_at IS NULL AND x.ended_at IS NULL AND x.state != ?`, now,
			SessionEnded, issueID, issueID, SessionEnded)
		if err != nil {
			return time.Time{}, false, "", err
		}
		if live {
			return time.Time{}, true, "", nil
		}
	}

	switch {
	case !anySession:
		return idleSince, false, "no owning session recorded", nil
	case allEnded && !lastSeen.IsZero():
		return idleSince, false, fmt.Sprintf("owning session ended (last active %s ago)", ShortDuration(now.Sub(lastSeen))), nil
	case !lastSeen.IsZero():
		return idleSince, false, fmt.Sprintf("no owning session activity for %s", ShortDuration(now.Sub(lastSeen))), nil
	default:
		return idleSince, false, "no owning session activity recorded", nil
	}
}

// strandedAuditLiveSession runs a query returning (session id, last_seen_at) and
// reports whether any session is polling (held ship wait) or was active or
// delivered ship news within doctorStrandedAuditIdle.
func (s *Service) strandedAuditLiveSession(ctx context.Context, query string, now time.Time, args ...any) (bool, error) {
	rows, err := s.db.R.QueryContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	type sess struct{ id, seen int64 }
	var list []sess
	for rows.Next() {
		var x sess
		if err := rows.Scan(&x.id, &x.seen); err != nil {
			_ = rows.Close()
			return false, err
		}
		list = append(list, x)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return false, err
	}
	cutoffMS := now.Add(-doctorStrandedAuditIdle).UnixMilli()
	for _, x := range list {
		if x.seen > cutoffMS || s.shipWaits.anyHeld(x.id, now) {
			return true, nil
		}
		var delivered sql.NullInt64
		if err := s.db.R.QueryRowContext(ctx, `SELECT max(delivered_at) FROM session_messages WHERE session_id = ? AND delivered_at IS NOT NULL`, x.id).Scan(&delivered); err != nil {
			return false, err
		}
		if delivered.Valid && delivered.Int64 > cutoffMS {
			return true, nil
		}
	}
	return false, nil
}

const (
	// Server-side gateway audit stall detection and auto-recovery bounds (WP-2362).
	// Recovery bounds include grace past the runner's own timeouts so healthy
	// runners always cancel cleanly first; the server steps in when a runner
	// is wedged, flapping, or running an older binary.
	gatewayDoctorQueuedStall       = GatewayQueueMax
	gatewayDoctorWaitStall         = 20 * time.Minute
	gatewayServerQueuedRecover     = GatewayQueueMax + 5*time.Minute
	gatewayServerRunRecoverGrace   = 5 * time.Minute
	gatewayServerUnreachRecover    = 10 * time.Minute
	gatewayServerSilentPollRecover = 15 * time.Minute
	gatewayServerNoTaskRecover     = 45 * time.Minute
)

// wedgedGatewayJob is what inspectGatewayAudits saw. It is shared by the
// read-only doctor and the recovery sweep, so why states only the observed
// condition; each caller adds what it did or will do about it (doctorNote,
// recoveredNote), never the inspector.
type wedgedGatewayJob struct {
	jobID       int64
	auditID     int64
	taskID      string
	errKind     string
	why         string
	recoverable bool
}

// doctorNote is the read-only doctor's account: it has changed nothing, so it
// says where the job stands against the server's recovery threshold.
func (w wedgedGatewayJob) doctorNote() string {
	if w.recoverable {
		return w.why + " It is past the server's recovery threshold, so the next recovery sweep stops it."
	}
	return w.why + " The server stops it if it lasts past the recovery threshold."
}

// recoveredNote is the recovery sweep's account, written with the job's
// failure only by the write that fails it.
func (w wedgedGatewayJob) recoveredNote() string {
	return w.why + " The server stopped it."
}

type gatewayAuditHealthReport struct {
	limit        int
	active       int
	totalRunning int
	waiting      int
	oldestWait   time.Duration
	flagged      []wedgedGatewayJob
	recoverable  []wedgedGatewayJob
	globalErrs   int
	lastErr      string
	bpUntil      time.Time
	bpKind       string
}

func (s *Service) inspectGatewayAudits(ctx context.Context, ownerFilter int64, now time.Time) (gatewayAuditHealthReport, error) {
	nowMS := now.UnixMilli()
	rep := gatewayAuditHealthReport{limit: s.gatewayTaskLimit(ctx)}
	rep.globalErrs, rep.lastErr, rep.bpUntil, rep.bpKind = s.gwHealth.globalSummary(now)

	// #nosec G202 -- gatewayJobInputColsSQL is a fixed SQL constant.
	runQuery := `SELECT j.id, CASE WHEN j.source = ? THEN j.source_id ELSE 0 END,
		coalesce(j.started_at, j.created_at),
		coalesce(gt.task_id, ''), coalesce(gt.status, ''),
		coalesce(gt.created_at, 0), coalesce(gt.running_at, 0), coalesce(gt.polled_at, 0),` + gatewayJobInputColsSQL + `
		FROM runner_jobs j
		LEFT JOIN gateway_tasks gt ON gt.rowid = (
			SELECT g2.rowid FROM gateway_tasks g2
			WHERE g2.job_id = j.id
			ORDER BY g2.created_at DESC, g2.rowid DESC
			LIMIT 1
		)
		WHERE j.state = 'running' AND j.kind = ? AND j.cli = ?`
	runArgs := []any{auditSource, JobAudit, GatewayCLI}
	if ownerFilter > 0 {
		runQuery += ` AND j.owner_id = ?`
		runArgs = append(runArgs, ownerFilter)
	}
	runQuery += ` ORDER BY j.id`

	rows, err := s.db.R.QueryContext(ctx, runQuery, runArgs...)
	if err != nil {
		return rep, err
	}
	for rows.Next() {
		var auditID int64
		var snap gatewayJobSnapshot
		var hasPanel, hasPost int
		if serr := rows.Scan(&snap.jobID, &auditID, &snap.startedAt, &snap.taskID, &snap.status, &snap.createdAt, &snap.runningAt, &snap.polledAt, &snap.queueMaxSecs, &snap.runMaxSecs, &hasPanel, &hasPost); serr != nil {
			_ = rows.Close()
			return rep, serr
		}
		snap.hasHelperPanel = hasPanel != 0
		snap.hasHelperPost = hasPost != 0
		rep.totalRunning++
		cl := s.classifyGatewayJob(now, snap)
		var w wedgedGatewayJob
		flagged := false
		switch cl.class {
		case gwJobUnreachable:
			w = wedgedGatewayJob{
				jobID:       snap.jobID,
				auditID:     auditID,
				taskID:      snap.taskID,
				errKind:     "unreachable",
				why:         fmt.Sprintf("The gateway stayed unreachable for task %s (%s, %d errors; last: %s).", cmp(snap.taskID, "unknown"), ShortDuration(cl.dur), cl.unreachCount, cmp(cl.unreachErr, "unreachable")),
				recoverable: cl.dur >= gatewayServerUnreachRecover,
			}
			flagged = true
		case gwJobSilentPoll:
			recoverAfter := cl.recoverAfter
			if recoverAfter <= 0 {
				recoverAfter = gatewayServerSilentPollRecover
			}
			why := fmt.Sprintf("Gateway task %s had no successful status poll for %s.", snap.taskID, ShortDuration(cl.dur))
			if isGatewayRunnerDoneStatus(snap.status) {
				why = fmt.Sprintf("Gateway task %s ended (%s) %s ago without the runner finishing the job.", snap.taskID, snap.status, ShortDuration(cl.dur))
			}
			w = wedgedGatewayJob{
				jobID:       snap.jobID,
				auditID:     auditID,
				taskID:      snap.taskID,
				errKind:     "unreachable",
				why:         why,
				recoverable: cl.dur >= recoverAfter,
			}
			flagged = true
		case gwJobQueued:
			qMax := cl.queueMax
			if qMax <= 0 {
				qMax = gatewayDoctorQueuedStall
			}
			qRecover := qMax + (gatewayServerQueuedRecover - gatewayDoctorQueuedStall)
			if cl.dur >= qMax {
				w = wedgedGatewayJob{
					jobID:       snap.jobID,
					auditID:     auditID,
					taskID:      snap.taskID,
					errKind:     gatewayQueuedTooLong,
					why:         fmt.Sprintf("Gateway task %s stayed queued for %s without starting.", snap.taskID, ShortDuration(cl.dur)),
					recoverable: cl.dur >= qRecover,
				}
				flagged = true
			}
		case gwJobRunningStalled:
			rep.active++
			w = wedgedGatewayJob{
				jobID:       snap.jobID,
				auditID:     auditID,
				taskID:      snap.taskID,
				errKind:     GatewayStalled,
				why:         fmt.Sprintf("Gateway task %s stayed %s for %s without finishing (limit %s).", snap.taskID, cmp(snap.status, "running"), ShortDuration(cl.dur), ShortDuration(cl.runMax)),
				recoverable: cl.dur >= cl.runMax+gatewayServerRunRecoverGrace,
			}
			flagged = true
		case gwJobNoTask:
			w = wedgedGatewayJob{
				jobID:       snap.jobID,
				auditID:     auditID,
				taskID:      "",
				errKind:     "unreachable",
				why:         fmt.Sprintf("Gateway audit job #%d ran for %s without creating a gateway task.", snap.jobID, ShortDuration(cl.dur)),
				recoverable: true,
			}
			flagged = true
		case gwJobFinishing:
			// Gateway task already ended (or runner requested cancel); runner
			// is finishing local post-task work or reporting finish within
			// budget, and no longer holds an active OpenLLMs slot.
		case gwJobActive:
			rep.active++
		}
		if flagged {
			rep.flagged = append(rep.flagged, w)
			if w.recoverable {
				rep.recoverable = append(rep.recoverable, w)
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return rep, err
	}
	_ = rows.Close()

	waitQuery := `SELECT count(*), coalesce(min(created_at), 0) FROM runner_jobs WHERE state = 'queued' AND kind = ? AND cli = ?`
	waitArgs := []any{JobAudit, GatewayCLI}
	if ownerFilter > 0 {
		waitQuery += ` AND owner_id = ?`
		waitArgs = append(waitArgs, ownerFilter)
	}
	var oldestMS int64
	if err := s.db.R.QueryRowContext(ctx, waitQuery, waitArgs...).Scan(&rep.waiting, &oldestMS); err != nil {
		return rep, err
	}
	if rep.waiting > 0 && oldestMS > 0 && nowMS > oldestMS {
		rep.oldestWait = time.Duration(nowMS-oldestMS) * time.Millisecond
	}
	return rep, nil
}

// doctorGatewayAudits is a strictly read-only CI doctor check that surfaces
// wedged gateway audit slots, sustained gateway unreachability, and stalled
// gateway audit backlogs (WP-2362).
func (s *Service) doctorGatewayAudits(ctx context.Context, actor *Actor, now time.Time) ([]CIFinding, error) {
	if actor == nil || actor.User == nil {
		return nil, nil
	}
	ownerFilter := actor.User.ID
	if actor.IsAdmin() {
		ownerFilter = 0
	}
	rep, err := s.inspectGatewayAudits(ctx, ownerFilter, now)
	if err != nil {
		return nil, err
	}
	stalledBacklog := rep.waiting > 0 && rep.oldestWait >= gatewayDoctorWaitStall && (rep.active == 0 || !rep.bpUntil.IsZero() || len(rep.flagged) > 0)
	sustainedErrs := rep.globalErrs >= gatewayWarnErrThreshold
	if len(rep.flagged) == 0 && !stalledBacklog && !sustainedErrs {
		return nil, nil
	}
	level := "warn"
	if (rep.waiting > 0 && (len(rep.flagged) > 0 || stalledBacklog)) || sustainedErrs {
		level = "problem"
	}
	var titleParts []string
	if len(rep.flagged) > 0 {
		titleParts = append(titleParts, fmt.Sprintf("%d wedged gateway audit job%s", len(rep.flagged), kernel.PluralS(len(rep.flagged))))
	}
	if sustainedErrs {
		titleParts = append(titleParts, fmt.Sprintf("%d gateway errors in 10m", rep.globalErrs))
	}
	if rep.waiting > 0 {
		titleParts = append(titleParts, fmt.Sprintf("%d waiting (oldest %s)", rep.waiting, ShortDuration(rep.oldestWait)))
	}
	title := "Gateway audit queue unhealthy: " + strings.Join(titleParts, ", ")

	var details []string
	details = append(details, fmt.Sprintf("Active gateway slots: %d/%d (%d total running, %d queued).", rep.active, rep.limit, rep.totalRunning, rep.waiting))
	for i, w := range rep.flagged {
		if i >= 5 {
			details = append(details, fmt.Sprintf("...and %d more wedged gateway job(s).", len(rep.flagged)-i))
			break
		}
		if w.auditID > 0 {
			details = append(details, fmt.Sprintf("Audit #%d (job #%d): %s", w.auditID, w.jobID, w.doctorNote()))
		} else {
			details = append(details, fmt.Sprintf("Job #%d: %s", w.jobID, w.doctorNote()))
		}
	}
	if sustainedErrs {
		details = append(details, fmt.Sprintf("Gateway reachability: %d errors in the last 10m (last: %s).", rep.globalErrs, cmp(rep.lastErr, "unknown")))
	}
	if !rep.bpUntil.IsZero() {
		details = append(details, fmt.Sprintf("Gateway backpressure (%s) active until %s.", cmp(rep.bpKind, "busy"), rep.bpUntil.UTC().Format("15:04 UTC")))
	}
	return []CIFinding{{
		Level:  level,
		Kind:   "gateway_audit_stalled",
		Title:  title,
		Detail: strings.Join(details, " "),
		Next:   "wp server problems; wp audit ls",
		key:    "gateway_audit_stalled",
	}}, nil
}

// checkGatewayAuditHealth runs on CheckAudits's minute clock: detects wedged
// gateway audit slots and sustained gateway unreachability, logs structured
// WARN records so Waypoint surfaces a visible server Problem, and self-heals
// genuinely wedged jobs by cancelling their remote gateway task and failing
// the runner job so settleAudit fails over or requeues cleanly (WP-2362).
func (s *Service) checkGatewayAuditHealth(ctx context.Context) {
	now := s.now()
	if s.gwHealth.takeExpiredBackpressure(now) {
		s.kickRunners()
	}
	rep, err := s.inspectGatewayAudits(ctx, 0, now)
	if err != nil {
		s.log.WarnContext(ctx, "gateway audit health check failed", "err", err)
		return
	}
	if rep.globalErrs >= gatewayWarnErrThreshold {
		s.log.WarnContext(ctx, "gateway audit: sustained gateway errors",
			"errors_10m", rep.globalErrs,
			"last_err", rep.lastErr,
			"waiting", rep.waiting,
			"backpressure_kind", rep.bpKind)
	}
	stalledQueue := len(rep.recoverable) > 0 || (rep.waiting > 0 && (len(rep.flagged) > 0 || (rep.oldestWait >= gatewayDoctorWaitStall && rep.active == 0)))
	if stalledQueue {
		sample := make([]string, 0, min(len(rep.flagged), 5))
		for i, w := range rep.flagged {
			if i >= 5 {
				break
			}
			if w.auditID > 0 {
				sample = append(sample, fmt.Sprintf("#%d(%s)", w.auditID, w.errKind))
			} else {
				sample = append(sample, fmt.Sprintf("job:%d(%s)", w.jobID, w.errKind))
			}
		}
		s.log.WarnContext(ctx, "gateway audit queue stalled",
			"active", rep.active,
			"limit", rep.limit,
			"total_running", rep.totalRunning,
			"wedged", len(rep.flagged),
			"recoverable", len(rep.recoverable),
			"waiting", rep.waiting,
			"oldest_wait", ShortDuration(rep.oldestWait),
			"sample", strings.Join(sample, ","))
	}
	if s.recoverWedgedGatewayJobs(ctx, rep.recoverable) > 0 {
		s.kickRunners()
	}
}

// recoverWedgedGatewayJobs fails each job the inspection found past its
// recovery threshold and cancels its gateway task, and says how many it
// ended.
func (s *Service) recoverWedgedGatewayJobs(ctx context.Context, wedged []wedgedGatewayJob) int {
	recovered := 0
	for _, w := range wedged {
		resMap := map[string]any{
			"cli":           GatewayCLI,
			"gateway_error": w.errKind,
			"recovered_by":  "server",
		}
		if w.taskID != "" {
			resMap["gateway_task"] = w.taskID
		}
		resJSON, _ := json.Marshal(resMap)
		// The job may have ended since the inspection (its runner reported,
		// or a person cancelled it): then nothing was recovered, and its task
		// is not this sweep's to cancel.
		var ended bool
		if err := s.write(ctx, SystemActor(), func(t *tx) (err error) {
			ended, err = t.endRunnerJob(ctx, w.jobID, "failed", nil, resJSON, w.recoveredNote())
			return err
		}); err != nil {
			s.log.WarnContext(ctx, "gateway audit: recover wedged job", "job", w.jobID, "audit", w.auditID, "err", err)
			continue
		}
		if !ended {
			continue
		}
		s.cancelGatewayTaskForJob(ctx, w.jobID)
		recovered++
		s.log.WarnContext(ctx, "gateway audit: recovered wedged job",
			"job", w.jobID,
			"audit", w.auditID,
			"task", w.taskID,
			"kind", w.errKind,
			"why", w.why)
	}
	return recovered
}
