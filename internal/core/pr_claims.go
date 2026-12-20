package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// maxCrossProjectReason keeps a pasted essay out of the task's history.
const maxCrossProjectReason = 500

// claimPR claims a pull request for the session that has just pushed to or
// armed it through wp pr, the way wp next claims a task (WP-117). It returns
// a warning when another live session holds it, and that session keeps it;
// the action has gone ahead. A claim is only ever a warning, so a failure
// here is logged and never gets in the way. Waypoint's own rounds and people
// outside a session (Actor.Session 0) neither claim nor contest one.
func (s *Service) claimPR(ctx context.Context, actor *Actor, prID int64) string {
	if actor == nil || actor.Session == 0 {
		return s.babysitActiveWarning(ctx, s.db.R, prID)
	}
	warning := ""
	err := s.write(ctx, actor, func(t *tx) error {
		var err error
		if warning, err = s.prHeldElsewhere(ctx, t, actor, prID); err != nil || warning != "" {
			return err
		}
		now := s.nowMS()
		_, err = t.ExecContext(ctx, `INSERT INTO pr_claims(pull_id, session_id, claimed_at, expires_at) VALUES (?,?,?,?)
			ON CONFLICT(pull_id) DO UPDATE SET
				claimed_at = CASE WHEN session_id = excluded.session_id THEN claimed_at ELSE excluded.claimed_at END,
				session_id = excluded.session_id, expires_at = excluded.expires_at`,
			prID, actor.Session, now, now+ClaimLease.Milliseconds())
		return err
	})
	if err != nil {
		s.log.WarnContext(ctx, "claim pull request", "pull", prID, "err", err)
		return s.babysitActiveWarning(ctx, s.db.R, prID)
	}
	return joinNotes(warning, s.babysitActiveWarning(ctx, s.db.R, prID))
}

// prClaimWarning is claimPR's warning without claiming, for an action that
// may yet fail or that ends the claim by succeeding.
func (s *Service) prClaimWarning(ctx context.Context, actor *Actor, prID int64) string {
	if actor == nil || actor.Session == 0 {
		return s.babysitActiveWarning(ctx, s.db.R, prID)
	}
	warning, err := s.prHeldElsewhere(ctx, s.db.R, actor, prID)
	if err != nil {
		s.log.WarnContext(ctx, "read pull request claim", "pull", prID, "err", err)
		return s.babysitActiveWarning(ctx, s.db.R, prID)
	}
	return joinNotes(warning, s.babysitActiveWarning(ctx, s.db.R, prID))
}

// babysitActiveWarning warns a session or caller when Waypoint's babysitter
// currently has a queued or running round on prID (WP-1982, WP-2021).
func (s *Service) babysitActiveWarning(ctx context.Context, q queryer, prID int64) string {
	var round, number int
	var jobID int64
	var state string
	err := q.QueryRowContext(ctx, `SELECT b.round, j.id, j.state, p.number
		FROM babysits b
		JOIN runner_jobs j ON j.id = b.job_id
		JOIN pull_requests p ON p.id = b.pr_id
		WHERE b.pr_id = ? AND b.ended_at IS NULL AND j.state IN ('queued', 'running')
		ORDER BY b.id DESC LIMIT 1`, prID).Scan(&round, &jobID, &state, &number)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("Waypoint's babysitter currently has round %d %s on this pull request (job #%d). Wait for it to finish or run `wp pr babysit stop %d` before pushing so you don't collide.", round, state, jobID, number)
}

// prHeldElsewhere is the warning for a pull request another live session
// holds, "" when none does. A claim lasts ClaimLease past its last renewal
// or its holder's last sign of life, whichever is later: a session still
// working keeps it, as reporting activity keeps a task's claim.
func (s *Service) prHeldElsewhere(ctx context.Context, q queryer, actor *Actor, prID int64) (string, error) {
	now := s.nowMS()
	var holder, until, seen int64
	var state, title, cwd, machine string
	err := q.QueryRowContext(ctx, `SELECT c.session_id, c.expires_at, x.state, x.last_seen_at, coalesce(x.title, ''), coalesce(x.cwd, ''), coalesce(x.machine, '')
		FROM pr_claims c JOIN agent_sessions x ON x.id = c.session_id WHERE c.pull_id = ?`, prID).
		Scan(&holder, &until, &state, &seen, &title, &cwd, &machine)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if holder == actor.Session || max(until, seen+ClaimLease.Milliseconds()) <= now || sessionState(state, seen, now) == SessionEnded {
		return "", nil
	}
	who := "another session"
	if title != "" {
		who = "session “" + title + "”"
	}
	return sessionHoldsText(who, cwd, machine, seen, now) + ". This went ahead anyway: check you aren't working over each other.", nil
}

// NoteCrossProject keeps on the task's history why it was taken from outside
// the taker's project (WP-117). The claim has already happened, so a failure
// is logged, not returned. Coming back to a task it already holds says
// nothing new.
func (s *Service) NoteCrossProject(ctx context.Context, actor *Actor, reason string, task *AgentTask) {
	reason = strings.TrimSpace(reason)
	if reason == "" || task == nil || task.Resumed {
		return
	}
	if utf8.RuneCountInString(reason) > maxCrossProjectReason {
		reason = string([]rune(reason)[:maxCrossProjectReason])
	}
	issues := append([]*Issue{task.Issue.Issue}, task.Related...)
	err := s.write(ctx, actor, func(t *tx) error {
		for _, i := range issues {
			t.emit(&Event{Kind: EvIssueUpdated, ProjectID: i.ProjectID, IssueID: i.ID, IssueKey: i.Key, Field: "cross-project reason", New: reason})
		}
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "record cross-project reason", "issue", task.Issue.Key, "err", err)
	}
}

// actorMatchesAgent reports whether actor's identity (and bound token identity,
// when present) matches holderAgent. Empty holderAgent imposes no restriction;
// non-empty holderAgent requires a matching non-empty actor.Agent so neither a
// personal-token X-Waypoint-Agent mismatch nor an unidentified actor can claim
// another agent's live session or PR.
func actorMatchesAgent(actor *Actor, holderAgent string) bool {
	holderNorm := normalizeAgent(holderAgent)
	if holderNorm == "" {
		return true
	}
	actorNorm := normalizeAgent(actor.Agent)
	if actorNorm == "" || actorNorm != holderNorm {
		return false
	}
	if actor.TokenAgent != "" && normalizeAgent(actor.TokenAgent) != holderNorm {
		return false
	}
	return true
}

// verifyLiveActorSession checks that actor.Session exists, belongs to actor
// (matching user and agent identity), and has not ended at now. Database read
// errors are returned so callers fail closed.
func (s *Service) verifyLiveActorSession(ctx context.Context, actor *Actor, now int64) (bool, error) {
	if actor == nil || actor.Session == 0 {
		return false, nil
	}
	var sessUserID, sessSeen int64
	var sessAgent, sessState string
	err := s.db.R.QueryRowContext(ctx, `SELECT user_id, agent, state, last_seen_at
		FROM agent_sessions WHERE id = ?`, actor.Session).Scan(&sessUserID, &sessAgent, &sessState, &sessSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if (actor.ID() != 0 && sessUserID != actor.ID()) ||
		sessionState(sessState, sessSeen, now) == SessionEnded ||
		!actorMatchesAgent(actor, sessAgent) {
		return false, nil
	}
	return true, nil
}

// latestClaimRunSession returns the session_id recorded on claimedBy's latest
// run for issueID belonging to the current claim (open/paused or started at or
// after claimedAt), or 0 if the claim has no session-bound run.
func (s *Service) latestClaimRunSession(ctx context.Context, issueID int64, claimedBy string, claimedAt int64) (int64, error) {
	var sessID int64
	err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(session_id, 0)
		FROM agent_runs
		WHERE issue_id = ? AND agent = ?
		  AND (ended_at IS NULL OR outcome = 'paused' OR started_at >= ?)
		ORDER BY id DESC LIMIT 1`, issueID, claimedBy, claimedAt).Scan(&sessID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return sessID, nil
}

// issueRunHeldElsewhere reports whether claimedBy's latest open/paused run on
// issueID is held by a live session that does not belong to actor. Unlike
// heldElsewhere (which is a best-effort warning helper), database read errors
// are returned so callers fail closed.
func (s *Service) issueRunHeldElsewhere(ctx context.Context, actor *Actor, issueID int64, claimedBy string) (bool, error) {
	var sess sql.NullInt64
	var userID, seen int64
	var sessAgent, state string
	err := s.db.R.QueryRowContext(ctx, `SELECT r.session_id, coalesce(x.user_id, 0), coalesce(x.agent, ''), coalesce(x.state, ''), coalesce(x.last_seen_at, 0)
		FROM agent_runs r LEFT JOIN agent_sessions x ON x.id = r.session_id
		WHERE r.id = (`+holdingRun+`)`, issueID, claimedBy).Scan(&sess, &userID, &sessAgent, &state, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	now := s.nowMS()
	if !sess.Valid || sess.Int64 == 0 || sessionState(state, seen, now) == SessionEnded {
		return false, nil
	}
	if actor.Session == 0 || sess.Int64 != actor.Session {
		return true, nil
	}
	if (actor.ID() != 0 && userID != 0 && userID != actor.ID()) || !actorMatchesAgent(actor, sessAgent) {
		return true, nil
	}
	return false, nil
}

// agentOwnsPR reports whether an agent actor owns pr for immediate merge
// (WP-2519):
//   - Session-backed actors (actor.Session != 0) must present a verified live
//     session owned by actor and own pr only by concrete session_id: a live
//     pr_claims lease, a live open/paused agent_runs or active session-bound
//     claim on a linked issue, or the durable opener pull_requests.session_id
//     when no other session/agent holds pr or a linked issue. An invalid,
//     ended, foreign, or agent-mismatched session never falls back to string
//     matching.
//   - Sessionless actors (actor.Session == 0) own pr when no live pr_claims
//     lease holds pr, either via an active sessionless claim on a linked issue
//     or — when pull_requests.session_id is unset and no linked issue is held
//     by another — by exact authenticated actor/PR agent identity match.
func (s *Service) agentOwnsPR(ctx context.Context, actor *Actor, pr *PullRequest) (bool, error) {
	if actor == nil || pr == nil {
		return false, nil
	}
	now := s.nowMS()
	leaseMS := ClaimLease.Milliseconds()

	// Step 0: validate actor.Session upfront; never fall back to sessionless
	// matching when an invalid, ended, foreign, or mismatched session is given.
	if actor.Session != 0 {
		ok, err := s.verifyLiveActorSession(ctx, actor, now)
		if err != nil || !ok {
			return false, err
		}
	}

	// Step 1: live pr_claims lease on pr.
	var claimSession, claimExpires, claimSeen int64
	var claimState string
	err := s.db.R.QueryRowContext(ctx, `SELECT c.session_id, c.expires_at, x.state, x.last_seen_at
		FROM pr_claims c JOIN agent_sessions x ON x.id = c.session_id
		WHERE c.pull_id = ?`, pr.ID).Scan(&claimSession, &claimExpires, &claimState, &claimSeen)
	switch {
	case err == nil:
		if max(claimExpires, claimSeen+leaseMS) > now && sessionState(claimState, claimSeen, now) != SessionEnded {
			return actor.Session != 0 && claimSession == actor.Session, nil
		}
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}

	// Step 2: linked issues via external_links.
	type linkedIssue struct {
		id           int64
		claimedBy    string
		claimedUntil int64
		claimedAt    int64
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT i.id, i.claimed_by, coalesce(i.claimed_until, 0), coalesce(i.claimed_at, 0)
		FROM external_links el
		JOIN issues i ON i.id = el.issue_id
		WHERE el.kind = 'pull'
		  AND ((el.url != '' AND el.url = ?) OR (el.repo != '' AND el.repo = ? COLLATE NOCASE AND el.number = ?))`,
		pr.URL, pr.Repo, pr.Number)
	if err != nil {
		return false, err
	}
	var linked []linkedIssue
	for rows.Next() {
		var li linkedIssue
		if err := rows.Scan(&li.id, &li.claimedBy, &li.claimedUntil, &li.claimedAt); err != nil {
			_ = rows.Close()
			return false, err
		}
		linked = append(linked, li)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()

	actorNorm := normalizeAgent(actor.Agent)
	linkedHeldByOther := false
	for _, li := range linked {
		activeClaim := li.claimedBy != "" && li.claimedUntil > now
		runHeldByOtherSession := false
		var runSess, endedAt sql.NullInt64
		var runAgent, outcome, xState string
		var xSeen int64
		err := s.db.R.QueryRowContext(ctx, `SELECT r.session_id, r.agent, r.ended_at, coalesce(r.outcome, ''),
				coalesce(x.state, ''), coalesce(x.last_seen_at, 0)
			FROM agent_runs r
			LEFT JOIN agent_sessions x ON x.id = r.session_id
			WHERE r.issue_id = ?
			ORDER BY r.id DESC LIMIT 1`, li.id).Scan(&runSess, &runAgent, &endedAt, &outcome, &xState, &xSeen)
		switch {
		case err == nil:
			if !endedAt.Valid || outcome == "paused" {
				if runSess.Valid && runSess.Int64 != 0 && sessionState(xState, xSeen, now) != SessionEnded {
					ownedByActor := actor.Session != 0 && runSess.Int64 == actor.Session &&
						actorMatchesAgent(actor, runAgent) &&
						(!activeClaim || (actorMatchesAgent(actor, li.claimedBy) && normalizeAgent(li.claimedBy) == normalizeAgent(runAgent)))
					if ownedByActor {
						return true, nil
					}
					runHeldByOtherSession = true
					linkedHeldByOther = true
				}
			}
		case !errors.Is(err, sql.ErrNoRows):
			return false, err
		}

		if !activeClaim {
			continue
		}
		if !runHeldByOtherSession && actorNorm != "" && actorMatchesAgent(actor, li.claimedBy) {
			held, err := s.issueRunHeldElsewhere(ctx, actor, li.id, li.claimedBy)
			if err != nil {
				return false, err
			}
			if !held {
				claimSess, err := s.latestClaimRunSession(ctx, li.id, li.claimedBy, li.claimedAt)
				if err != nil {
					return false, err
				}
				switch {
				case claimSess != 0:
					if actor.Session != 0 && actor.Session == claimSess {
						return true, nil
					}
				case actor.Session == 0:
					return true, nil
				}
			}
		}
		linkedHeldByOther = true
	}

	// Step 3: durable opener session or sessionless exact author fallback when
	// no linked issue is actively held by another session or agent.
	if linkedHeldByOther {
		return false, nil
	}
	if actor.Session != 0 {
		return pr.sessionID != 0 && pr.sessionID == actor.Session, nil
	}
	if pr.sessionID != 0 {
		return false, nil
	}
	return actorNorm != "" && pr.Agent != "" && actorMatchesAgent(actor, pr.Agent), nil
}
