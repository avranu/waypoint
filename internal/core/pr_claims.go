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

// isSharedHarnessAgent reports whether agent is a multi-model coding harness
// identity (such as "anthropic/claude-code") rather than a specific model
// identity (such as "anthropic/claude-opus-5-5"). Multiple distinct models
// (Opus, Fable, Sonnet, Haiku, etc.) share the same harness identity, so bare
// harness-string equality cannot distinguish which model or session owns a PR
// or task claim (WP-2519).
func isSharedHarnessAgent(agent string) bool {
	switch normalizeAgent(agent) {
	case "anthropic/claudecode", "claudecode",
		"google/antigravity", "antigravity",
		"google/geminicli", "geminicli",
		"opencode",
		"openai/codex", "codex",
		"cursor", "cursor/cursoragent", "cursoragent",
		"github/copilot", "copilot":
		return true
	default:
		return false
	}
}

// stripModelBracket removes a trailing context-window bracket such as "[1m]"
// from a recorded session model name before exact comparison.
func stripModelBracket(model string) string {
	if i := strings.IndexByte(model, '['); i > 0 {
		return strings.TrimSpace(model[:i])
	}
	return model
}

// modelMatchesAgent reports whether a session's recorded model (e.g.
// "claude-opus-5-5") matches an agent identity (e.g.
// "anthropic/claude-opus-5-5") exactly on the full model name, never by
// model-family prefix and never on a shared harness identity.
func modelMatchesAgent(model, agent string) bool {
	m := normalizeAgent(stripModelBracket(model))
	a := normalizeAgent(stripModelBracket(agent))
	if m == "" || a == "" || isSharedHarnessAgent(m) || isSharedHarnessAgent(a) {
		return false
	}
	if m == a {
		return true
	}
	if _, rest, ok := strings.Cut(a, "/"); ok && !strings.Contains(m, "/") && m == rest {
		return true
	}
	if _, rest, ok := strings.Cut(m, "/"); ok && !strings.Contains(a, "/") && rest == a {
		return true
	}
	return false
}

// liveSessionModel returns the recorded model of actor.Session when that
// session exists, belongs to actor (matching user and agent identity), and is
// still live at now. Database read errors are returned so callers fail closed.
func (s *Service) liveSessionModel(ctx context.Context, actor *Actor, now int64) (model string, live bool, err error) {
	if actor == nil || actor.Session == 0 {
		return "", false, nil
	}
	var sessUserID, sessSeen int64
	var sessAgent, sessModel, sessState string
	err = s.db.R.QueryRowContext(ctx, `SELECT user_id, agent, model, state, last_seen_at
		FROM agent_sessions WHERE id = ?`, actor.Session).Scan(&sessUserID, &sessAgent, &sessModel, &sessState, &sessSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if (actor.ID() != 0 && sessUserID != actor.ID()) ||
		sessionState(sessState, sessSeen, now) == SessionEnded ||
		!actorMatchesAgent(actor, sessAgent) {
		return "", false, nil
	}
	return strings.TrimSpace(sessModel), true, nil
}

// latestClaimRunModel returns the model recorded on claimedBy's latest run for
// issueID (preferring agent_runs.model, falling back to its session's model),
// or "" if no run or model is recorded.
func (s *Service) latestClaimRunModel(ctx context.Context, issueID int64, claimedBy string) (string, error) {
	var runModel, sessModel string
	err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(r.model, ''), coalesce(x.model, '')
		FROM agent_runs r LEFT JOIN agent_sessions x ON x.id = r.session_id
		WHERE r.issue_id = ? AND r.agent = ?
		ORDER BY r.id DESC LIMIT 1`, issueID, claimedBy).Scan(&runModel, &sessModel)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if m := strings.TrimSpace(runModel); m != "" {
		return m, nil
	}
	return strings.TrimSpace(sessModel), nil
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
// (WP-2519): by holding its live pr_claims lease, by holding a live session run
// or active claim on a linked issue, or — when no other session/agent holds the
// PR or a linked issue — by exact non-harness model identity match (against
// pull_requests.agent or Waypoint's pr.open audit record) or by a live session
// whose recorded model matches pull_requests.agent. Shared harness identities
// (such as "anthropic/claude-code") never grant fallback or sessionless claim
// ownership on bare string equality alone.
func (s *Service) agentOwnsPR(ctx context.Context, actor *Actor, pr *PullRequest) (bool, error) {
	if actor == nil || pr == nil {
		return false, nil
	}
	now := s.nowMS()
	leaseMS := ClaimLease.Milliseconds()

	// Step 1: pr_claims.
	prHeldByOther := false
	var claimSession, claimExpires, claimUserID, claimSeen int64
	var claimAgent, claimState string
	err := s.db.R.QueryRowContext(ctx, `SELECT c.session_id, c.expires_at, x.user_id, x.agent, x.state, x.last_seen_at
		FROM pr_claims c JOIN agent_sessions x ON x.id = c.session_id
		WHERE c.pull_id = ?`, pr.ID).Scan(&claimSession, &claimExpires, &claimUserID, &claimAgent, &claimState, &claimSeen)
	switch {
	case err == nil:
		if max(claimExpires, claimSeen+leaseMS) > now && sessionState(claimState, claimSeen, now) != SessionEnded {
			if actor.Session != 0 && claimSession == actor.Session &&
				(actor.ID() == 0 || claimUserID == actor.ID()) &&
				actorMatchesAgent(actor, claimAgent) {
				return true, nil
			}
			prHeldByOther = true
		}
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}

	var (
		sessLoaded bool
		sessModel  string
		sessLive   bool
	)
	loadSessionModel := func() (string, bool, error) {
		if sessLoaded {
			return sessModel, sessLive, nil
		}
		m, live, lerr := s.liveSessionModel(ctx, actor, now)
		if lerr != nil {
			return "", false, lerr
		}
		sessModel, sessLive, sessLoaded = m, live, true
		return sessModel, sessLive, nil
	}

	// Step 2: linked issues via external_links.
	type linkedIssue struct {
		id           int64
		claimedBy    string
		claimedUntil int64
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT i.id, i.claimed_by, coalesce(i.claimed_until, 0)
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
		if err := rows.Scan(&li.id, &li.claimedBy, &li.claimedUntil); err != nil {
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
		var runAgent, outcome, xAgent, xState string
		var runUserID, xSeen int64
		err := s.db.R.QueryRowContext(ctx, `SELECT r.session_id, r.agent, r.ended_at, coalesce(r.outcome, ''),
				coalesce(x.user_id, 0), coalesce(x.agent, ''), coalesce(x.state, ''), coalesce(x.last_seen_at, 0)
			FROM agent_runs r
			LEFT JOIN agent_sessions x ON x.id = r.session_id
			WHERE r.issue_id = ?
			ORDER BY r.id DESC LIMIT 1`, li.id).Scan(&runSess, &runAgent, &endedAt, &outcome, &runUserID, &xAgent, &xState, &xSeen)
		switch {
		case err == nil:
			if !endedAt.Valid || outcome == "paused" {
				runSessLive := runSess.Valid && runSess.Int64 != 0 && sessionState(xState, xSeen, now) != SessionEnded
				if runSessLive {
					ownedByActor := actor.Session != 0 && runSess.Int64 == actor.Session &&
						(actor.ID() == 0 || runUserID == 0 || runUserID == actor.ID()) &&
						actorMatchesAgent(actor, runAgent) &&
						actorMatchesAgent(actor, xAgent) &&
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
		if activeClaim {
			if actorNorm != "" && actorMatchesAgent(actor, li.claimedBy) && !runHeldByOtherSession {
				held, err := s.issueRunHeldElsewhere(ctx, actor, li.id, li.claimedBy)
				if err != nil {
					return false, err
				}
				if !held {
					m, live, err := loadSessionModel()
					if err != nil {
						return false, err
					}
					if !isSharedHarnessAgent(li.claimedBy) {
						if !live || m == "" || modelMatchesAgent(m, li.claimedBy) {
							return true, nil
						}
					} else if live && pr.Agent != "" && !isSharedHarnessAgent(pr.Agent) && modelMatchesAgent(m, pr.Agent) {
						runModel, err := s.latestClaimRunModel(ctx, li.id, li.claimedBy)
						if err != nil {
							return false, err
						}
						if runModel == "" || modelMatchesAgent(m, runModel) {
							return true, nil
						}
					}
				}
			}
			linkedHeldByOther = true
		}
	}

	// Step 3: exact model/identity fallback when no other live claim holds the PR or linked issues.
	if prHeldByOther || linkedHeldByOther {
		return false, nil
	}
	m, live, err := loadSessionModel()
	if err != nil {
		return false, err
	}
	if actorNorm != "" && pr.Agent != "" && !isSharedHarnessAgent(pr.Agent) && actorMatchesAgent(actor, pr.Agent) {
		if !live || m == "" || modelMatchesAgent(m, pr.Agent) {
			return true, nil
		}
	}
	if actorNorm != "" {
		var openedBy string
		err := s.db.R.QueryRowContext(ctx, `SELECT about_agent FROM audit_log
			WHERE action = 'pr.open' AND target_type = 'pr' AND target_id = ? AND about_agent != ''
			ORDER BY id DESC LIMIT 1`, pr.ID).Scan(&openedBy)
		switch {
		case err == nil:
			if !isSharedHarnessAgent(openedBy) && actorMatchesAgent(actor, openedBy) {
				if pr.Agent == "" || isSharedHarnessAgent(pr.Agent) || !live || m == "" || modelMatchesAgent(m, pr.Agent) {
					return true, nil
				}
			}
		case !errors.Is(err, sql.ErrNoRows):
			return false, err
		}
	}
	if live && pr.Agent != "" && !isSharedHarnessAgent(pr.Agent) && modelMatchesAgent(m, pr.Agent) {
		return true, nil
	}
	return false, nil
}
