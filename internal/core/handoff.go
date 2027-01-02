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
	stepID      int64
	userID      int64
	projectID   int64
	issueID     int64
	state       string
	createdAt   int64
	updatedAt   int64
	nextSession sql.NullInt64
	// nextThread is the T3 thread the start's runner launched its session in
	// (next_thread_id): the one thing that says which session is the start's
	// before one is bound (startSessionHostSQL).
	nextThread string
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
	// Unbound start: a live session in the T3 thread its runner launched
	// (startSessionFitSQL, the session the hook and sweep would bind) holds
	// it. Otherwise, if the start's own session in that thread already ran
	// and ended (or went silent past sessionEndedAfter without SessionEnd),
	// the dispatch is dead immediately. Sessions elsewhere, in its worktree
	// or on its branch included, are not the start's: they never end it.
	aliveCutoff := now - sessionEndedAfter.Milliseconds()
	if d.nextThread != "" {
		var open, ended bool
		if err := q.QueryRowContext(ctx, liveStartSessionSQL, liveStartSessionArgs(d.stepID, aliveCutoff)...).Scan(&open, &ended); err != nil {
			return false, "", err
		}
		if open {
			return true, "", nil
		}
		if ended {
			return false, "thread_session_ended", nil
		}
	}
	// A session open in the worktree or on the branch the start made keeps
	// it held, whoever's it is (startPlaceSessionSQL): never past its thread
	// session's end above, and never by itself releasing anything.
	var placed bool
	if err := q.QueryRowContext(ctx, startPlaceSessionSQL, t3BindClockSkew.Milliseconds(), d.stepID, aliveCutoff).Scan(&placed); err != nil {
		return false, "", err
	}
	if placed {
		return true, "", nil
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
	err := t.QueryRowContext(ctx, `SELECT id, user_id, project_id, active_issue, state, created_at, updated_at, next_session, next_thread_id
		FROM autopilot_steps WHERE active_issue = ?`, issueID).
		Scan(&d.stepID, &d.userID, &d.projectID, &d.issueID, &d.state, &d.createdAt, &d.updatedAt, &d.nextSession, &d.nextThread)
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

// dropDeadStepLock is for a caller whose guarded update of a step's start
// matched nothing or failed: it no longer knows what the step is doing, so
// whatever the step is doing now decides its lock. The lock on issueID goes
// only when activeDispatchLive says that dispatch is over
// (reconcileActiveIssueTx), never by the step's id alone, which would free
// the task of a dispatch the step has since made live for a second one
// (c10226). Reports whether no step holds issueID afterwards, so the caller
// gives its reservation of the task back only then.
func (s *Service) dropDeadStepLock(ctx context.Context, issueID int64) bool {
	free := false
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		if err := s.reconcileActiveIssueTx(ctx, t, issueID, s.nowMS()); err != nil {
			return err
		}
		var held bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM autopilot_steps WHERE active_issue = ?)`, issueID).Scan(&held); err != nil {
			return err
		}
		free = !held
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "autopilot: drop a dead step's lock", "issue", issueID, "err", err)
		return false
	}
	return free
}

// reconcileActiveDispatches sweeps all active_issue locks (a small set via the
// partial index) and clears any whose dispatch is provably over.
func (s *Service) reconcileActiveDispatches(ctx context.Context, now int64) error {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, user_id, project_id, active_issue, state, created_at, updated_at, next_session, next_thread_id
		FROM autopilot_steps WHERE active_issue IS NOT NULL`)
	if err != nil {
		return err
	}
	var list []activeDispatchRow
	for rows.Next() {
		var d activeDispatchRow
		if err := rows.Scan(&d.stepID, &d.userID, &d.projectID, &d.issueID, &d.state, &d.createdAt, &d.updatedAt, &d.nextSession, &d.nextThread); err != nil {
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
	err := q.QueryRowContext(ctx, `SELECT id, user_id, project_id, active_issue, state, created_at, updated_at, next_session, next_thread_id
		FROM autopilot_steps WHERE active_issue = ?`, issueID).
		Scan(&d.stepID, &d.userID, &d.projectID, &d.issueID, &d.state, &d.createdAt, &d.updatedAt, &d.nextSession, &d.nextThread)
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
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, user_id, project_id, active_issue, state, created_at, updated_at, next_session, next_thread_id
		FROM autopilot_steps WHERE active_issue IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	var list []activeDispatchRow
	for rows.Next() {
		var d activeDispatchRow
		if err := rows.Scan(&d.stepID, &d.userID, &d.projectID, &d.issueID, &d.state, &d.createdAt, &d.updatedAt, &d.nextSession, &d.nextThread); err != nil {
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

// startSessionFitSQL is the one rule for whether session x is the session
// autopilot launched for the unbound start autopilot_steps (WP-2334, PR #777):
// the same person's, still open, started for this dispatch (not before it,
// within t3BindClockSkew), not about another task, not already bound to
// another step, and in the T3 thread the start's runner launched
// (startSessionHostSQL). Every path that binds a session to a start by
// where it runs, lets a session adopt one, or counts a session as holding
// one uses it: the hook bind (bindSessionToStepTx), an explicit wp next KEY
// (activeDispatchAllowsExplicitTake), the minute sweep (bindT3ThreadSQL)
// and an unbound start's liveness (liveStartSessionSQL), so they cannot
// drift apart. The other binds are exact too: the kickoff prompt the runner
// recorded for the step (typed_prompts.step_id), the session a tmux start's
// job names (NewCLI), and a take under the start's own job token.
// Args: skewMS.
const startSessionFitSQL = `x.ended_at IS NULL AND ` + startSessionOfSQL

// startSessionOfSQL is startSessionFitSQL open or not: session x was the
// start's (its person's, begun for this dispatch, about no other task, bound
// to no other step, in its T3 thread). An unbound start's liveness asks it of
// a session that has ended, so only the start's own session ending ends the
// start, never another in the same thread (audit 4576.3). Args: skewMS.
const startSessionOfSQL = `x.user_id = autopilot_steps.user_id
			  AND x.started_at >= autopilot_steps.created_at - ?
			  AND (x.issue_id IS NULL OR x.issue_id = autopilot_steps.next_issue)
			  AND NOT EXISTS (SELECT 1 FROM autopilot_steps other WHERE other.next_session = x.id AND other.id != autopilot_steps.id)
			  AND ` + startSessionHostSQL

// startSessionHostSQL: session x runs in the T3 thread the start's runner
// launched (next_thread_id, which a session's hooks and CLI calls report as
// t3_thread_id from T3CODE_THREAD_ID). That thread is the identity autopilot
// itself created for the session, so it settles whose session x is both
// ways: one in that thread is the start's even if Waypoint counts it as
// typed (a kickoff it didn't recognise, a person answering in autopilot's
// thread: audit 4427.1), and one anywhere else is not, typed or not, even
// in the start's worktree or on its branch (audits 4346.2, 4451.1, 4507.1).
// Branch, worktree and "nobody typed in it yet" are where a session is and
// what it has done, not who started it, so they never stand in for this.
// A start with no thread recorded (still starting, or T3 didn't report one)
// binds only by its exact records (see startSessionFitSQL); until then a
// session open where it runs (startPlaceSessionSQL), an open run or
// UnboundStartHold holds it.
const startSessionHostSQL = `(autopilot_steps.next_thread_id != '' AND x.t3_thread_id != '' AND x.t3_thread_id = autopilot_steps.next_thread_id)`

// liveStartSessionSQL: whether an unbound start has a session in its thread
// (startSessionFitSQL) heard from since the cutoff, and whether the start's
// own session there (startSessionOfSQL) has already ended or gone silent past
// it. Args from liveStartSessionArgs.
const liveStartSessionSQL = `SELECT
	EXISTS(SELECT 1 FROM agent_sessions x WHERE ` + startSessionFitSQL + ` AND x.last_seen_at > ?),
	EXISTS(SELECT 1 FROM agent_sessions x WHERE ` + startSessionOfSQL + ` AND (x.ended_at IS NOT NULL OR x.last_seen_at <= ?))
	FROM autopilot_steps WHERE autopilot_steps.id = ?`

// startPlaceSessionSQL: whether a session of the start's person, begun for
// this dispatch, is still open and heard from since the cutoff in the
// worktree or on the branch the start made (next_worktree, next_branch).
// That says nothing of whose session it is (startSessionHostSQL), so it
// never binds a start and never ends one: it only keeps the task held. A
// start with no thread recorded (a tmux start whose session wasn't found,
// an older runner, a host that doesn't report T3CODE_THREAD_ID) has nothing
// else to show its session is still at work once it holds no open run, and
// a person working in that worktree is at the task too; either way a
// second dispatch of it would be a duplicate (audits 4293.5, 4576.1).
// Through agent_sessions_worktree_started: a start's worktree is a linked
// git worktree. Args: stepID, skewMS, cutoff.
const startPlaceSessionSQL = `SELECT EXISTS(SELECT 1 FROM autopilot_steps st JOIN agent_sessions x
	  ON x.user_id = st.user_id AND x.worktree = 1 AND x.started_at >= st.created_at - ?
	WHERE st.id = ? AND x.ended_at IS NULL AND x.last_seen_at > ?
	  AND ((st.next_worktree != '' AND x.cwd = st.next_worktree) OR (st.next_branch != '' AND x.branch = st.next_branch)))`

func liveStartSessionArgs(stepID, aliveCutoff int64) []any {
	skew := t3BindClockSkew.Milliseconds()
	return []any{skew, aliveCutoff, skew, aliveCutoff, stepID}
}

// sessionFitsStart applies startSessionFitSQL to one session and one step.
func sessionFitsStart(ctx context.Context, q queryer, stepID, sessionID int64) (bool, error) {
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM autopilot_steps JOIN agent_sessions x ON x.id = ?
		WHERE autopilot_steps.id = ? AND `+startSessionFitSQL+`)`,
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
//   - Starting step, from the step's own launch job: allowed, and a session
//     the job names (a tmux start's new session) is bound.
//   - Otherwise a session adopting an unbound step: allowed (and bound) only
//     if sessionFitsStart, i.e. it runs in the start's T3 thread. The agent
//     name, branch, worktree or a claim the take shares with a person's
//     session never let it through.
func (s *Service) activeDispatchAllowsExplicitTake(ctx context.Context, q queryer, issueID, userID, sessionID, runnerJob int64, now int64) (allowed, mayBind bool, err error) {
	var d activeDispatchRow
	var stepSession, stepJob sql.NullInt64
	err = q.QueryRowContext(ctx, `SELECT id, user_id, project_id, active_issue, state, created_at, updated_at, session_id, job_id, next_session, next_thread_id
		FROM autopilot_steps WHERE active_issue = ?`, issueID).
		Scan(&d.stepID, &d.userID, &d.projectID, &d.issueID, &d.state, &d.createdAt, &d.updatedAt, &stepSession, &stepJob, &d.nextSession, &d.nextThread)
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
		if runnerJob != 0 && stepJob.Valid && stepJob.Int64 == runnerJob {
			return true, sessionID != 0, nil
		}
	}
	if sessionID == 0 {
		return false, false, nil
	}
	fits, err := sessionFitsStart(ctx, q, d.stepID, sessionID)
	return fits, fits, err
}

// bindSessionToStepTx binds session x immediately inside a hook transaction to
// its autopilot step, by what the start's runner made for it: the kickoff
// prompt it recorded for the step (stepID, from typed_prompts), or the T3
// thread it launched the session in (startSessionFitSQL), along with its open
// prestart run and session issue_id. A session in the start's worktree or on
// its branch, in no thread or another one, is not the start's.
func (s *Service) bindSessionToStepTx(ctx context.Context, t *tx, x *AgentSession, stepID int64, now int64) error {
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
	if matchedStep == 0 && x.T3ThreadID != "" {
		err := t.QueryRowContext(ctx, `SELECT autopilot_steps.id, coalesce(autopilot_steps.next_issue, 0) FROM autopilot_steps JOIN agent_sessions x ON x.id = ?
			WHERE autopilot_steps.user_id = ? AND autopilot_steps.session_id IS NULL AND autopilot_steps.state IN (?, ?) AND autopilot_steps.next_session IS NULL
			  AND autopilot_steps.next_thread_id = ? AND autopilot_steps.next_issue IS NOT NULL
			  AND `+startSessionFitSQL+`
			ORDER BY autopilot_steps.id DESC LIMIT 1`,
			x.ID, x.userID, StepStarting, StepStarted, x.T3ThreadID, t3BindClockSkew.Milliseconds()).Scan(&matchedStep, &matchedIssue)
		if err != nil && err != sql.ErrNoRows {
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
	if _, err := latchOwnedSteps(ctx, t, x.ID); err != nil {
		return err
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
