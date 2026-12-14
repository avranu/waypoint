package core

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

const (
	// MaxTaskSessions is how many task sessions a person has at once from
	// hand-offs (WP-53's per-person setting replaces it).
	MaxTaskSessions = 1
	// HandoffReserve is how long a reserved task waits for its session to
	// take it (wp next KEY) before the lease lapses.
	HandoffReserve = 10 * time.Minute
)

// Hand-off statuses.
const (
	HandoffReserved = "reserved"
	HandoffNone     = "none"
	HandoffLimit    = "limit"
	HandoffBusy     = "busy"
)

// Outcomes a task session's wp done reports (RecordHandoff).
const (
	OutcomeStarted = "started"
	OutcomeNone    = "none"
	OutcomeFailed  = "failed"
	OutcomeSkipped = "skipped"
)

// HandoffResult is Handoff's answer.
type HandoffResult struct {
	Status    string   `json:"status"`
	Task      *Issue   `json:"task,omitempty"`
	Related   []*Issue `json:"related,omitempty"`
	Live      int      `json:"live,omitempty"`
	Remaining []string `json:"remaining,omitempty"`
}

// liveTaskSessions counts a person's task sessions that are still going
// (other than except) plus tasks reserved for sessions that haven't started
// (leased by the agent with no run yet).
func (s *Service) liveTaskSessions(ctx context.Context, q queryer, userID, except int64, agent string) (int, error) {
	now := s.nowMS()
	var n, pending int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM agent_sessions WHERE user_id = ? AND kind = 'task' AND finished_at IS NULL AND ended_at IS NULL AND id != ?
		AND last_seen_at > ?`, userID, except, now-sessionIdleAfter.Milliseconds()).Scan(&n); err != nil {
		return 0, err
	}
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM issues i WHERE i.claimed_by = ? AND i.claimed_until > ?
		AND NOT EXISTS (SELECT 1 FROM agent_runs r WHERE r.issue_id = i.id AND r.ended_at IS NULL)`, agent, now).Scan(&pending); err != nil {
		return 0, err
	}
	return n + pending, nil
}

// Handoff picks the next ready task for the agent, ignoring any task that is
// leased (by this agent's other sessions too), and reserves it, plus with
// batch the related ones wp batch would take, for a session about to start.
func (s *Service) Handoff(ctx context.Context, actor *Actor, q AgentQuery, batch bool) (*HandoffResult, error) {
	if err := actor.Need(PermSessionsStart); err != nil {
		return nil, err
	}
	id, err := agentIdentity(actor, q.Agent)
	if err != nil {
		return nil, err
	}
	if actor.ReadOnly {
		return nil, invalid("a read-only token can't hand off")
	}
	if p, err := s.pauseFor(ctx, actor, id); err != nil {
		return nil, err
	} else if p != nil {
		return nil, &ErrAgentsPaused{Pause: p, Agent: id}
	}
	if actor.Session != 0 {
		if rem, err := s.boundRemaining(ctx, s.db.R, actor.Session); err != nil {
			return nil, err
		} else if len(rem) > 0 {
			return &HandoffResult{Status: HandoffBusy, Remaining: rem}, nil
		}
	}
	q.Peek, q.Agent = true, id
	ready, _, err := s.agentWork(ctx, actor, []string{id}, q)
	if err != nil {
		return nil, err
	}
	res := &HandoffResult{Status: HandoffNone}
	err = s.write(ctx, actor, func(t *tx) error {
		res = &HandoffResult{Status: HandoffNone}
		live, err := s.liveTaskSessions(ctx, t, actor.ID(), actor.Session, id)
		if err != nil {
			return err
		}
		if live >= MaxTaskSessions {
			res.Status, res.Live = HandoffLimit, live
			return nil
		}
		for _, qi := range ready {
			ok, err := s.reserve(ctx, t, qi.issue.ID, id)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			i, err := s.issueByID(ctx, t, qi.issue.ID, false)
			if err != nil {
				return err
			}
			res.Status, res.Task = HandoffReserved, i
			if batch {
				res.Related, err = s.reserveRelated(ctx, t, actor, i, id)
			}
			return err
		}
		return nil
	})
	return res, err
}

// reserve leases an unclaimed, takeable issue to the agent for HandoffReserve,
// with no run and no status change: the new session's wp next KEY adopts it.
func (s *Service) reserve(ctx context.Context, t *tx, issueID int64, agent string) (bool, error) {
	return s.reserveWithStep(ctx, t, issueID, agent, 0, 0)
}

// reserveForStep atomically reserves issueID AND claims autopilot_steps.active_issue
// for stepID inside the same write transaction, so SQLite's partial unique index
// (autopilot_steps_one_active_issue) prevents two concurrent autopilot dispatches
// for the same issue by construction. When transferFromSession is nonzero (e.g. a
// structured-stage fresh handoff from the session already holding the issue), an
// existing active_issue held by that same session is transferred atomically.
func (s *Service) reserveForStep(ctx context.Context, t *tx, issueID int64, agent string, stepID, transferFromSession int64) (bool, error) {
	return s.reserveWithStep(ctx, t, issueID, agent, stepID, transferFromSession)
}

func (s *Service) reserveWithStep(ctx context.Context, t *tx, issueID int64, agent string, stepID, transferFromSession int64) (bool, error) {
	now := s.nowMS()
	if err := s.reconcileActiveIssueTx(ctx, t, issueID, now); err != nil {
		return false, err
	}
	i, err := s.issueByID(ctx, t, issueID, false)
	if err != nil {
		return false, err
	}
	if i.ClaimedBy != "" && i.ClaimedUntil != nil && i.ClaimedUntil.UnixMilli() > now {
		return false, nil
	}
	if !s.agentCanTake(ctx, i, agent, now) {
		return false, nil
	}
	if held, err := s.activeDispatchHeld(ctx, t, issueID, transferFromSession, now); err != nil || held {
		return false, err
	}
	if done, err := finishedUnreturned(ctx, t, i); err != nil || done {
		return false, err
	}
	if stepID != 0 {
		if _, err := t.ExecContext(ctx, `SAVEPOINT reserve_step`); err != nil {
			return false, err
		}
		rollback := func() {
			_, _ = t.ExecContext(ctx, `ROLLBACK TO SAVEPOINT reserve_step`)
			_, _ = t.ExecContext(ctx, `RELEASE SAVEPOINT reserve_step`)
		}
		if transferFromSession != 0 {
			if _, err := t.ExecContext(ctx, `UPDATE autopilot_steps SET active_issue = NULL WHERE active_issue = ? AND next_session = ?`,
				issueID, transferFromSession); err != nil {
				rollback()
				return false, err
			}
		}
		res, err := t.ExecContext(ctx, `UPDATE autopilot_steps SET next_issue = ?, active_issue = ?, agent = CASE WHEN session_id IS NULL THEN ? ELSE agent END, updated_at = ?
			WHERE id = ? AND state = ?`, issueID, issueID, agent, now, stepID, StepStarting)
		if err != nil {
			rollback()
			if isUniqueConstraintErr(err) {
				return false, nil
			}
			return false, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			rollback()
			return false, nil
		}
		res, err = t.ExecContext(ctx, `UPDATE issues SET claimed_by = ?, claimed_until = ?, claimed_at = ?
			WHERE id = ? AND (claimed_by = '' OR claimed_until IS NULL OR claimed_until < ?)`, agent, now+HandoffReserve.Milliseconds(), now, issueID, now)
		if err != nil {
			rollback()
			return false, err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			rollback()
			return false, nil
		}
		if _, err := t.ExecContext(ctx, `RELEASE SAVEPOINT reserve_step`); err != nil {
			return false, err
		}
		return true, nil
	}
	res, err := t.ExecContext(ctx, `UPDATE issues SET claimed_by = ?, claimed_until = ?, claimed_at = ?
		WHERE id = ? AND (claimed_by = '' OR claimed_until IS NULL OR claimed_until < ?)`, agent, now+HandoffReserve.Milliseconds(), now, issueID, now)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// finishedUnreturned: an agent already finished the issue at its current
// workflow step, and nobody has sent it back since: moved it to Backlog or
// To Do, reopened it, or moved its step. Automatic starts (autopilot, a
// hand-off) never reserve such a task (WP-ADR12): a queue that kept offering
// finished work would otherwise start one session after another on it.
func finishedUnreturned(ctx context.Context, q queryer, i *Issue) (bool, error) {
	var done bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_runs r WHERE r.issue_id = ? AND r.step = ? AND r.outcome = 'done' AND r.ended_at IS NOT NULL
		AND NOT EXISTS(SELECT 1 FROM events e WHERE e.issue_id = r.issue_id AND e.created_at > r.ended_at AND (e.kind = ?
			OR (e.kind = ? AND (json_extract(e.data, '$.new_category') IN (?, ?) OR json_extract(e.data, '$.old_category') IN (?, ?))))))`,
		i.ID, i.Step, EvIssueStep, EvIssueStatus, CatBacklog, CatTodo, CatDone, CatCanceled).Scan(&done)
	return done, err
}

// reserveRelated reserves what wp batch would add to the task (up to 10).
func (s *Service) reserveRelated(ctx context.Context, t *tx, actor *Actor, i *Issue, agent string) ([]*Issue, error) {
	var ids []int64
	task, err := s.agentTaskWith(ctx, actor, i.ID, false, "")
	if err != nil || task == nil {
		return nil, err
	}
	for _, r := range task.Issue.Relations {
		if r.Kind != "blocks" && !r.Named && r.State != CatDone && r.State != CatCanceled {
			ids = append(ids, r.Issue.ID)
		}
	}
	for _, c := range task.Issue.Children {
		if !c.Closed() {
			ids = append(ids, c.ID)
		}
	}
	var out []*Issue
	for _, rid := range ids {
		if len(out) >= 10 {
			break
		}
		if _, _, err := s.getIssueFor(ctx, t, actor, itoa64(rid), RoleEditor, false); err != nil {
			continue
		}
		if ok, err := s.reserve(ctx, t, rid, agent); err != nil {
			return nil, err
		} else if ok {
			r, err := s.issueByID(ctx, t, rid, false)
			if err != nil {
				return nil, err
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// ReleaseHandoff gives back tasks reserved by Handoff whose session could
// not be started: only those still without a run.
func (s *Service) ReleaseHandoff(ctx context.Context, actor *Actor, keys []string) error {
	id, err := agentIdentity(actor, "")
	if err != nil {
		return err
	}
	return s.write(ctx, actor, func(t *tx) error {
		for _, k := range keys {
			iid, err := s.resolveIssueID(ctx, t, k)
			if err != nil {
				continue
			}
			if _, err := t.ExecContext(ctx, `UPDATE issues SET claimed_by = '', claimed_until = NULL, claimed_at = NULL WHERE id = ? AND claimed_by = ?
				AND NOT EXISTS (SELECT 1 FROM agent_runs r WHERE r.issue_id = issues.id AND r.ended_at IS NULL)`, iid, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// RecordHandoff notes on the calling task session what its wp done did about
// the next task. Only started and none let the session end; a task that was
// ready and not started (failed), or --no-next (skipped), leaves it open, and
// failed also tells the person.
func (s *Service) RecordHandoff(ctx context.Context, actor *Actor, outcome, detail string) error {
	switch outcome {
	case OutcomeStarted, OutcomeNone, OutcomeFailed, OutcomeSkipped:
	default:
		return invalid("unknown hand-off outcome %q", outcome)
	}
	if actor == nil || actor.Session == 0 {
		return nil
	}
	var title string
	var project sql.NullInt64
	err := s.write(ctx, actor, func(t *tx) error {
		if err := t.QueryRowContext(ctx, `SELECT title, project_id FROM agent_sessions WHERE id = ? AND user_id = ?`, actor.Session, actor.ID()).Scan(&title, &project); err != nil {
			return err
		}
		return s.sessionTimeline(ctx, t, actor.Session, s.nowMS(), "handoff", "", 0, outcome, "", detail, project, map[string]any{"outcome": outcome})
	})
	if err != nil {
		return err
	}
	if outcome == OutcomeFailed {
		s.notify(ctx, actor.ID(), nil, NotifyAutomated, "A task session couldn't start the next task", fmt.Sprintf("%s: %s. The session stays open; start the next task with wp start KEY --bg.", strings.TrimSpace(title), detail))
	}
	s.publishSession(ctx, actor.Session)
	return nil
}

// boundRemaining lists the keys a task session was bound to that it hasn't
// finished: not closed, and no wp done in this session.
func (s *Service) boundRemaining(ctx context.Context, q queryer, sessionID int64) ([]string, error) {
	var keys string
	if err := q.QueryRowContext(ctx, `SELECT task_keys FROM agent_sessions WHERE id = ?`, sessionID).Scan(&keys); err != nil {
		return nil, err
	}
	var rem []string
	for _, k := range splitTaskKeys(keys) {
		iid, err := s.resolveIssueID(ctx, q, k)
		if err != nil {
			continue
		}
		i, err := s.issueByID(ctx, q, iid, false)
		if err != nil {
			continue
		}
		if i.Closed() {
			continue
		}
		var done bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_runs WHERE session_id = ? AND issue_id = ? AND outcome = 'done')`, sessionID, iid).Scan(&done); err != nil {
			return nil, err
		}
		if !done {
			rem = append(rem, k)
		}
	}
	return rem, nil
}

const (
	// UnboundStartHold is the fallback ceiling for a start whose session has
	// never been heard from and has no death signal (e.g. an older runner that
	// reported no branch, or a T3 thread slow to emit its first hook). Once a
	// session binds, its real liveness decides instead of any timer.
	UnboundStartHold = 6 * time.Hour
	// t3BindClockSkew tolerates minor clock skew between a hook machine and the
	// Waypoint server when matching a unique per-start branch/worktree.
	t3BindClockSkew = 5 * time.Minute
)

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "unique constraint") || strings.Contains(low, "constraint failed: autopilot_steps.active_issue")
}

type activeDispatchRow struct {
	stepID       int64
	userID       int64
	projectID    int64
	issueID      int64
	state        string
	createdAt    int64
	updatedAt    int64
	nextSession  sql.NullInt64
	nextBranch   string
	nextWorktree string
}

// activeDispatchLive is the single source of truth for whether an autopilot_steps
// row carrying active_issue still holds its task. Returning false means the
// dispatch is provably over (or an unbound start reached UnboundStartHold) and
// its active_issue lock should be cleared.
func (s *Service) activeDispatchLive(ctx context.Context, q queryer, d activeDispatchRow, now int64) (bool, error) {
	live, _, err := s.activeDispatchLiveReason(ctx, q, d, now)
	return live, err
}

func (s *Service) activeDispatchLiveReason(ctx context.Context, q queryer, d activeDispatchRow, now int64) (bool, string, error) {
	switch d.state {
	case StepStarting:
		// While starting, reserve() has not changed the issue's status yet (it is
		// still To Do until the runner's prestart wp next moves it to In Progress),
		// so the job owns the task until unstickSteps or job finish unless closed.
		var cat string
		if err := q.QueryRowContext(ctx, `SELECT st.category FROM issues i JOIN statuses st ON st.id = i.status_id WHERE i.id = ?`, d.issueID).Scan(&cat); err != nil {
			if err == sql.ErrNoRows {
				return false, "issue_deleted", nil
			}
			return false, "", err
		}
		if cat == CatDone || cat == CatCanceled {
			return false, "issue_closed", nil
		}
		return true, "", nil
	case StepStarted:
	default:
		return false, "step_inactive", nil
	}
	// Once started, moving the issue out of In Progress (person sent it back to
	// To Do/Backlog or closed it) ends the dispatch immediately.
	var cat string
	if err := q.QueryRowContext(ctx, `SELECT st.category FROM issues i JOIN statuses st ON st.id = i.status_id WHERE i.id = ?`, d.issueID).Scan(&cat); err != nil {
		if err == sql.ErrNoRows {
			return false, "issue_deleted", nil
		}
		return false, "", err
	}
	if cat != CatInProgress {
		return false, "issue_left_in_progress", nil
	}
	// A run belonging to this dispatch that ended terminally (done/released — NOT
	// expired, paused, or timeout) since the step began ends the dispatch immediately.
	// When next_session is bound, ignore unrelated sessions' runs so another agent's
	// release never drops a live bound session's lock.
	var terminal bool
	if d.nextSession.Valid {
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_runs r
			WHERE r.issue_id = ? AND r.ended_at IS NOT NULL AND r.ended_at >= ?
			  AND r.outcome NOT IN ('expired', 'paused', 'timeout')
			  AND (r.session_id = ? OR r.session_id IS NULL))`,
			d.issueID, d.createdAt, d.nextSession.Int64).Scan(&terminal); err != nil {
			return false, "", err
		}
	} else {
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_runs r
			WHERE r.issue_id = ? AND r.ended_at IS NOT NULL AND r.ended_at >= ?
			  AND r.outcome NOT IN ('expired', 'paused', 'timeout'))`,
			d.issueID, d.createdAt).Scan(&terminal); err != nil {
			return false, "", err
		}
	}
	if terminal {
		return false, "terminal_run", nil
	}
	// Bound session: its real liveness decides (no fixed timer).
	if d.nextSession.Valid {
		var state string
		var seen int64
		var ended, sessIssue sql.NullInt64
		err := q.QueryRowContext(ctx, `SELECT state, last_seen_at, ended_at, issue_id FROM agent_sessions WHERE id = ?`, d.nextSession.Int64).
			Scan(&state, &seen, &ended, &sessIssue)
		if err == sql.ErrNoRows {
			return false, "session_missing", nil
		}
		if err != nil {
			return false, "", err
		}
		if ended.Valid || sessionState(state, seen, now) == SessionEnded {
			return false, "session_ended", nil
		}
		var hasOpenRun bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_runs WHERE issue_id = ? AND session_id = ? AND ended_at IS NULL)`,
			d.issueID, d.nextSession.Int64).Scan(&hasOpenRun); err != nil {
			return false, "", err
		}
		if sessIssue.Valid && sessIssue.Int64 != d.issueID && !hasOpenRun {
			return false, "session_moved_on", nil
		}
		if !hasOpenRun && !sessionStillAbout(state, seen, now) {
			return false, "session_idle", nil
		}
		return true, "", nil
	}
	// Unbound start: a live session that fits it (startSessionFitSQL on its
	// unique branch or worktree, the sessions the sweep and hook would bind)
	// holds it. Otherwise, if autopilot's session on its branch/worktree
	// (startSessionHostSQL: not a person's) already ran and ended (or went
	// silent past sessionEndedAfter without SessionEnd), the dispatch is dead
	// immediately.
	skewSince := d.createdAt - t3BindClockSkew.Milliseconds()
	aliveCutoff := now - sessionEndedAfter.Milliseconds()
	if d.nextBranch != "" || d.nextWorktree != "" {
		var open bool
		if err := q.QueryRowContext(ctx, liveStartSessionSQL, liveStartSessionArgs(d.stepID, aliveCutoff)...).Scan(&open); err != nil {
			return false, "", err
		}
		if open {
			return true, "", nil
		}
	}
	if d.nextBranch != "" {
		var endedOnBranch bool
		if err := q.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM agent_sessions x WHERE x.user_id = ? AND (x.start_branch = ? OR x.branch = ?) AND (x.ended_at IS NOT NULL OR x.last_seen_at <= ?) AND x.started_at >= ?
			  AND `+startSessionHostSQL+`)
			FROM autopilot_steps WHERE autopilot_steps.id = ?`,
			d.userID, d.nextBranch, d.nextBranch, aliveCutoff, skewSince, d.stepID).Scan(&endedOnBranch); err != nil {
			return false, "", err
		}
		if endedOnBranch {
			return false, "branch_session_ended", nil
		}
	}
	if d.nextWorktree != "" {
		var endedOnWT bool
		if err := q.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM agent_sessions x WHERE x.user_id = ? AND x.cwd = ? AND (x.ended_at IS NOT NULL OR x.last_seen_at <= ?) AND x.started_at >= ?
			  AND `+startSessionHostSQL+`)
			FROM autopilot_steps WHERE autopilot_steps.id = ?`,
			d.userID, d.nextWorktree, aliveCutoff, skewSince, d.stepID).Scan(&endedOnWT); err != nil {
			return false, "", err
		}
		if endedOnWT {
			return false, "worktree_session_ended", nil
		}
	}
	// If any live session holds an open run on this issue, it stays held.
	var liveRun bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_runs r JOIN agent_sessions x ON x.id = r.session_id
		WHERE r.issue_id = ? AND r.ended_at IS NULL AND x.ended_at IS NULL AND x.last_seen_at > ?)`,
		d.issueID, aliveCutoff).Scan(&liveRun); err != nil {
		return false, "", err
	}
	if liveRun {
		return true, "", nil
	}
	// Fallback ceiling for truly silent/unbound starts.
	if d.updatedAt > now-UnboundStartHold.Milliseconds() {
		return true, "", nil
	}
	return false, "unbound_hold_lapsed", nil
}

// reconcileActiveIssueTx clears active_issue on issueID if its holding step is
// no longer live. Safe and O(1) inside any write transaction via the unique index.
func (s *Service) reconcileActiveIssueTx(ctx context.Context, t *tx, issueID, now int64) error {
	var d activeDispatchRow
	err := t.QueryRowContext(ctx, `SELECT id, user_id, project_id, active_issue, state, created_at, updated_at, next_session, next_branch, next_worktree
		FROM autopilot_steps WHERE active_issue = ?`, issueID).
		Scan(&d.stepID, &d.userID, &d.projectID, &d.issueID, &d.state, &d.createdAt, &d.updatedAt, &d.nextSession, &d.nextBranch, &d.nextWorktree)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	live, reason, err := s.activeDispatchLiveReason(ctx, t, d, now)
	if err != nil || live {
		return err
	}
	res, err := t.ExecContext(ctx, `UPDATE autopilot_steps SET active_issue = NULL WHERE id = ?`, d.stepID)
	if err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			s.log.InfoContext(ctx, "autopilot: released active dispatch lock", "step", d.stepID, "issue", d.issueID, "reason", reason)
		}
	}
	return err
}

// reconcileActiveDispatches sweeps all active_issue locks (a small set via the
// partial index) and clears any whose dispatch is provably over.
func (s *Service) reconcileActiveDispatches(ctx context.Context, now int64) error {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, user_id, project_id, active_issue, state, created_at, updated_at, next_session, next_branch, next_worktree
		FROM autopilot_steps WHERE active_issue IS NOT NULL`)
	if err != nil {
		return err
	}
	var list []activeDispatchRow
	for rows.Next() {
		var d activeDispatchRow
		if err := rows.Scan(&d.stepID, &d.userID, &d.projectID, &d.issueID, &d.state, &d.createdAt, &d.updatedAt, &d.nextSession, &d.nextBranch, &d.nextWorktree); err != nil {
			_ = rows.Close()
			return err
		}
		list = append(list, d)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var dead []int64
	for _, d := range list {
		live, err := s.activeDispatchLive(ctx, s.db.R, d, now)
		if err != nil {
			return err
		}
		if !live {
			dead = append(dead, d.issueID)
		}
	}
	if len(dead) == 0 {
		return nil
	}
	return s.write(ctx, SystemActor(), func(t *tx) error {
		for _, issueID := range dead {
			if err := s.reconcileActiveIssueTx(ctx, t, issueID, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// activeDispatchHeld reports whether issueID has a live active autopilot
// dispatch belonging to a session other than notSession.
func (s *Service) activeDispatchHeld(ctx context.Context, q queryer, issueID, notSession, now int64) (bool, error) {
	var d activeDispatchRow
	err := q.QueryRowContext(ctx, `SELECT id, user_id, project_id, active_issue, state, created_at, updated_at, next_session, next_branch, next_worktree
		FROM autopilot_steps WHERE active_issue = ?`, issueID).
		Scan(&d.stepID, &d.userID, &d.projectID, &d.issueID, &d.state, &d.createdAt, &d.updatedAt, &d.nextSession, &d.nextBranch, &d.nextWorktree)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if notSession != 0 && d.nextSession.Valid && d.nextSession.Int64 == notSession {
		return false, nil
	}
	return s.activeDispatchLive(ctx, q, d, now)
}

// activeDispatchHolds lists live active autopilot dispatches keyed by issue ID,
// excluding dispatches bound to notSession, for agentWorkAuto (fixes WP-2340).
func (s *Service) activeDispatchHolds(ctx context.Context, notSession int64) (map[int64]string, error) {
	now := s.nowMS()
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, user_id, project_id, active_issue, state, created_at, updated_at, next_session, next_branch, next_worktree
		FROM autopilot_steps WHERE active_issue IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	var list []activeDispatchRow
	for rows.Next() {
		var d activeDispatchRow
		if err := rows.Scan(&d.stepID, &d.userID, &d.projectID, &d.issueID, &d.state, &d.createdAt, &d.updatedAt, &d.nextSession, &d.nextBranch, &d.nextWorktree); err != nil {
			_ = rows.Close()
			return nil, err
		}
		list = append(list, d)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[int64]string{}
	for _, d := range list {
		if notSession != 0 && d.nextSession.Valid && d.nextSession.Int64 == notSession {
			continue
		}
		live, err := s.activeDispatchLive(ctx, s.db.R, d, now)
		if err != nil {
			return nil, err
		}
		if live {
			if d.state == StepStarting {
				out[d.issueID] = "Autopilot is starting a session for it."
			} else {
				out[d.issueID] = "Autopilot already started a session for it."
			}
		}
	}
	return out, nil
}

// clearActiveDispatchTx releases active_issue on any started step holding
// issueID (called when an issue leaves In Progress).
func clearActiveDispatchTx(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, issueID int64) error {
	_, err := q.ExecContext(ctx, `UPDATE autopilot_steps SET active_issue = NULL WHERE active_issue = ? AND state = ?`, issueID, StepStarted)
	return err
}

// clearActiveDispatchForRunTx releases active_issue only when the ended run
// belongs to the active dispatch (or the dispatch is unbound), preventing a
// different session's released run from clearing a live bound session's lock.
func clearActiveDispatchForRunTx(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, issueID, runSessionID int64) error {
	if runSessionID != 0 {
		_, err := q.ExecContext(ctx, `UPDATE autopilot_steps SET active_issue = NULL
			WHERE active_issue = ? AND state = ? AND (next_session IS NULL OR next_session = ?)`,
			issueID, StepStarted, runSessionID)
		return err
	}
	_, err := q.ExecContext(ctx, `UPDATE autopilot_steps SET active_issue = NULL
		WHERE active_issue = ? AND state = ? AND next_session IS NULL`,
		issueID, StepStarted)
	return err
}

// startSessionFitSQL is the one rule for whether session x may be the session
// autopilot launched for the unbound start autopilot_steps (WP-2334, PR #777):
// the same person's, still open, started for this dispatch (not before it,
// within t3BindClockSkew), not about another task, not already bound to
// another step, and autopilot's rather than a person's (startSessionHostSQL).
// Every path that binds a session to a start, lets a session adopt one, or
// counts a session as holding one uses it: the hook bind
// (bindSessionToStepTx), an explicit wp next KEY
// (activeDispatchAllowsExplicitTake), the minute sweep (bindT3*SQL) and an
// unbound start's liveness (liveStartSessionSQL), so they cannot drift apart.
// Each adds what ties the session to the start: its kickoff, or its branch or
// worktree (startSessionBy*). Args: skewMS.
const startSessionFitSQL = `x.user_id = autopilot_steps.user_id AND x.ended_at IS NULL
			  AND x.started_at >= autopilot_steps.created_at - ?
			  AND (x.issue_id IS NULL OR x.issue_id = autopilot_steps.next_issue)
			  AND NOT EXISTS (SELECT 1 FROM autopilot_steps other WHERE other.next_session = x.id AND other.id != autopilot_steps.id)
			  AND ` + startSessionHostSQL

// startSessionHostSQL: whose session x is, by the one thing autopilot itself
// made for it, the T3 thread the runner started it in (next_thread_id, which
// the session's hooks report as t3_thread_id). A session in that thread is
// the start's even if it counts as typed: a kickoff Waypoint didn't recognise
// (its record lapsed, T3 wrapped it differently) or a person answering in
// autopilot's own thread (PR #777 audit 4427.1). A session in another T3
// thread is not, even untyped: a person opened it, if only to look. Where
// the thread can't settle it (not reported yet, or a host that doesn't
// report one), a session a person has typed into is theirs (typed_at,
// WP-644; audits 4346.2, 4451.1): a person's own session in the start's
// worktree or on its branch never becomes autopilot's.
const startSessionHostSQL = `(CASE WHEN autopilot_steps.next_thread_id != '' AND x.t3_thread_id != ''
			    THEN x.t3_thread_id = autopilot_steps.next_thread_id
			    ELSE x.typed_at IS NULL END)`

// What ties session x to the start autopilot_steps: the branch it began on
// (start_branch, kept when it checks out another), the branch it is on now
// (sessions from before start_branch existed), or the worktree it runs in.
const (
	startSessionByStartBranch = `autopilot_steps.next_branch != '' AND x.start_branch = autopilot_steps.next_branch`
	startSessionByBranch      = `autopilot_steps.next_branch != '' AND x.branch = autopilot_steps.next_branch`
	startSessionByWorktree    = `autopilot_steps.next_worktree != '' AND x.cwd = autopilot_steps.next_worktree`
)

// startSessionMatchSQL: x is tied to the start by its branch or worktree. A
// start that has recorded neither (still starting, or an older runner) has
// no such evidence, so any session fits it that startSessionFitSQL lets
// through (with no thread recorded either, one no person has typed into).
const startSessionMatchSQL = `((autopilot_steps.next_branch = '' AND autopilot_steps.next_worktree = '')
			  OR (` + startSessionByStartBranch + `) OR (` + startSessionByBranch + `) OR (` + startSessionByWorktree + `))`

// liveStartSessionSQL: an unbound start has a session the sweep would bind
// (startSessionFitSQL on its branch or worktree) that was heard from since
// the cutoff. One EXISTS per tie so each uses its index. Args from
// liveStartSessionArgs.
const liveStartSessionSQL = `SELECT
	EXISTS(SELECT 1 FROM agent_sessions x WHERE ` + startSessionByStartBranch + ` AND ` + startSessionFitSQL + ` AND x.last_seen_at > ?)
	OR EXISTS(SELECT 1 FROM agent_sessions x WHERE ` + startSessionByBranch + ` AND ` + startSessionFitSQL + ` AND x.last_seen_at > ?)
	OR EXISTS(SELECT 1 FROM agent_sessions x WHERE ` + startSessionByWorktree + ` AND ` + startSessionFitSQL + ` AND x.last_seen_at > ?)
	FROM autopilot_steps WHERE autopilot_steps.id = ?`

func liveStartSessionArgs(stepID, aliveCutoff int64) []any {
	skew := t3BindClockSkew.Milliseconds()
	return []any{skew, aliveCutoff, skew, aliveCutoff, skew, aliveCutoff, stepID}
}

// sessionFitsStart applies startSessionFitSQL and startSessionMatchSQL to one
// session and one step.
func sessionFitsStart(ctx context.Context, q queryer, stepID, sessionID int64) (bool, error) {
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM autopilot_steps JOIN agent_sessions x ON x.id = ?
		WHERE autopilot_steps.id = ? AND `+startSessionFitSQL+` AND `+startSessionMatchSQL+`)`,
		sessionID, stepID, t3BindClockSkew.Milliseconds()).Scan(&ok)
	return ok, err
}

// activeDispatchAllowsExplicitTake reports whether an explicit `wp next KEY`
// (AgentTake) by agent from (userID, sessionID), made with runner job
// runnerJob's token if any, may claim issueID while an active autopilot
// dispatch holds it, and whether it may bind to an unbound step.
//
// The dispatch's active_issue lock, not the issue's claim lease, is what keeps
// other starts off the task, so a starting dispatch does not lapse with its
// 10-minute reservation (HandoffReserve): a runner that waited for a slot or a
// slow worktree still takes its own task (PR #777 audit 4346.1). What lets
// that take through is the job it runs in, not the agent name it shares
// with a person's CLI or a task session (audit 4427.2): the step records
// its launch job (job_id), and the runner's prestart wp next runs with that
// job's own token.
//
//   - Bound live dispatch: allowed ONLY for the bound session itself.
//   - Starting step, its own in-session step's session: allowed.
//   - Starting step, no session (T3's prestart take): allowed only from the
//     step's own launch job.
//   - Starting step, a new session taking it (a tmux start's): allowed (and
//     bound) from that job or as the step's agent, only if sessionFitsStart.
//   - Started step, a session adopting it: allowed (and bound) only if
//     sessionFitsStart; with no branch/worktree to match, the take's claim
//     must also still be held by this agent.
func (s *Service) activeDispatchAllowsExplicitTake(ctx context.Context, q queryer, issueID, userID, sessionID, runnerJob int64, agent string, claimActive bool, now int64) (allowed, mayBind bool, err error) {
	var d activeDispatchRow
	var stepSession, stepJob sql.NullInt64
	var stepAgent string
	err = q.QueryRowContext(ctx, `SELECT id, user_id, project_id, active_issue, state, created_at, updated_at, session_id, job_id, agent, next_session, next_branch, next_worktree
		FROM autopilot_steps WHERE active_issue = ?`, issueID).
		Scan(&d.stepID, &d.userID, &d.projectID, &d.issueID, &d.state, &d.createdAt, &d.updatedAt, &stepSession, &stepJob, &stepAgent, &d.nextSession, &d.nextBranch, &d.nextWorktree)
	if err == sql.ErrNoRows {
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	live, err := s.activeDispatchLive(ctx, q, d, now)
	if err != nil || !live {
		return true, false, err
	}
	if d.nextSession.Valid {
		return sessionID != 0 && d.nextSession.Int64 == sessionID, false, nil
	}
	if d.userID != userID {
		return false, false, nil
	}
	if d.state == StepStarting {
		if sessionID != 0 && stepSession.Valid && stepSession.Int64 == sessionID {
			return true, false, nil
		}
		ownJob := runnerJob != 0 && stepJob.Valid && stepJob.Int64 == runnerJob
		if sessionID == 0 {
			return ownJob, false, nil
		}
		if !ownJob && (stepAgent == "" || normalizeAgent(agent) != normalizeAgent(stepAgent)) {
			return false, false, nil
		}
	} else if sessionID == 0 || (d.nextBranch == "" && d.nextWorktree == "" && !claimActive) {
		return false, false, nil
	}
	fits, err := sessionFitsStart(ctx, q, d.stepID, sessionID)
	return fits, fits, err
}

// bindSessionToStepTx binds session x immediately inside a hook transaction to
// its autopilot step (by explicit stepID from typed_prompts, or by matching
// next_branch / next_worktree on an unbound active step under the same
// startSessionFitSQL rule the sweep uses), along with its open prestart run and
// session issue_id. A prompt a person typed (personPrompt) sets typed_at only
// after this, so it binds by branch or worktree only in the start's own T3
// thread (startSessionHostSQL); anywhere else the session is the person's.
func (s *Service) bindSessionToStepTx(ctx context.Context, t *tx, x *AgentSession, stepID int64, personPrompt bool, now int64) error {
	if x == nil || x.ID == 0 || x.userID == 0 {
		return nil
	}
	var matchedStep, matchedIssue int64
	if stepID != 0 {
		err := t.QueryRowContext(ctx, `SELECT id, coalesce(next_issue, 0) FROM autopilot_steps
			WHERE id = ? AND user_id = ? AND state IN (?, ?) AND next_session IS NULL`,
			stepID, x.userID, StepStarting, StepStarted).Scan(&matchedStep, &matchedIssue)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
	}
	skew := t3BindClockSkew.Milliseconds()
	thread := ""
	if personPrompt {
		thread = x.T3ThreadID
	}
	tie := !personPrompt || thread != ""
	byStart := func(col, val string) error {
		err := t.QueryRowContext(ctx, `SELECT autopilot_steps.id, coalesce(autopilot_steps.next_issue, 0) FROM autopilot_steps JOIN agent_sessions x ON x.id = ?
			WHERE autopilot_steps.user_id = ? AND autopilot_steps.session_id IS NULL AND autopilot_steps.state IN (?, ?) AND autopilot_steps.next_session IS NULL
			  AND autopilot_steps.`+col+` = ? AND autopilot_steps.next_issue IS NOT NULL
			  AND autopilot_steps.created_at <= ?
			  AND (? = '' OR autopilot_steps.next_thread_id = ?)
			  AND `+startSessionFitSQL+`
			ORDER BY autopilot_steps.id DESC LIMIT 1`,
			x.ID, x.userID, StepStarting, StepStarted, val, now+skew, thread, thread, skew).Scan(&matchedStep, &matchedIssue)
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}
	if matchedStep == 0 && tie && x.Branch != "" {
		if err := byStart("next_branch", x.Branch); err != nil {
			return err
		}
	}
	if matchedStep == 0 && tie && x.Cwd != "" {
		if err := byStart("next_worktree", x.Cwd); err != nil {
			return err
		}
	}
	if matchedStep == 0 {
		return nil
	}
	res, err := t.ExecContext(ctx, `UPDATE autopilot_steps SET next_session = ?, next_session_at = coalesce(next_session_at, ?)
		WHERE id = ? AND next_session IS NULL
		  AND NOT EXISTS (SELECT 1 FROM autopilot_steps other WHERE other.next_session = ?)`,
		x.ID, now, matchedStep, x.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	if matchedIssue != 0 {
		if _, err := t.ExecContext(ctx, `UPDATE agent_runs SET session_id = ?
			WHERE issue_id = ? AND user_id = ? AND session_id IS NULL AND ended_at IS NULL`,
			x.ID, matchedIssue, x.userID); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE agent_sessions SET issue_id = ? WHERE id = ? AND issue_id IS NULL`,
			matchedIssue, x.ID); err != nil {
			return err
		}
		if !x.issueID.Valid {
			x.issueID = sql.NullInt64{Int64: matchedIssue, Valid: true}
		}
	}
	return nil
}
