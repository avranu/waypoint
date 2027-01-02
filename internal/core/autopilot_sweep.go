package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// autopilotOwnAgent is who a session of autopilot's own takes tasks as
	// when the person has no earlier session in the project to go by.
	autopilotOwnAgent = "anthropic/claude-code"
	// A failed start isn't tried again for this long, doubling up to the most.
	ownStartBackoff    = 5 * time.Minute
	ownStartBackoffMax = time.Hour
)

// sweepAutopilot starts what each project with autopilot on has room for.
func (s *Service) sweepAutopilot(ctx context.Context) {
	if err := s.reconcileActiveDispatches(ctx, s.nowMS()); err != nil {
		s.log.WarnContext(ctx, "autopilot sweep: reconcile active dispatches", "err", err)
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT user_id, project_id FROM autopilot_settings WHERE enabled = 1 AND project_id IS NOT NULL`)
	if err != nil {
		s.log.WarnContext(ctx, "autopilot sweep", "err", err)
		return
	}
	type on struct{ user, project int64 }
	var list []on
	for rows.Next() {
		var o on
		if rows.Scan(&o.user, &o.project) == nil {
			list = append(list, o)
		}
	}
	_ = rows.Close()
	// The plan reads one quota pool, the one the project's model draws on, so
	// it is shared only by a person's projects on the same pool.
	type planKey struct {
		user int64
		pool string
	}
	plans := map[planKey]*SpendPlan{}
	for _, o := range list {
		pool := QuotaPoolClaude
		if _, lim, err := s.autopilotFor(ctx, s.db.R, o.user, o.project); err == nil {
			pool = lim.autopilotModelSpec().QuotaPool
		}
		k := planKey{o.user, pool}
		plan, ok := plans[k]
		if !ok {
			var err error
			if plan, err = s.sweepSpendPlanForPool(ctx, o.user, pool); err != nil {
				s.log.WarnContext(ctx, "autopilot sweep: the week's-end plan", "user", o.user, "err", err)
			}
			plans[k] = plan
		}
		spent, err := s.sweepProject(ctx, o.user, o.project, plan)
		if err != nil {
			s.log.WarnContext(ctx, "autopilot sweep", "user", o.user, "project", o.project, "err", err)
		}
		if spent && plan != nil {
			plan.Start = false
		}
	}
}

// sweepSpendPlan is the person's week's-end plan for this sweep, nil when
// they haven't turned it on (WP-262).
func (s *Service) sweepSpendPlan(ctx context.Context, userID int64) (*SpendPlan, error) {
	lim, err := s.spendLimits(ctx, s.db.R, userID)
	if err != nil || !valueOf(lim.SpendLeft) {
		return nil, err
	}
	return s.sweepSpendPlanForPool(ctx, userID, lim.autopilotModelSpec().QuotaPool)
}

func (s *Service) sweepSpendPlanForPool(ctx context.Context, userID int64, pool string) (*SpendPlan, error) {
	lim, err := s.spendLimits(ctx, s.db.R, userID)
	if err != nil || !valueOf(lim.SpendLeft) {
		return nil, err
	}
	m, err := s.autopilotMeterForPool(ctx, userID, pool)
	if err != nil {
		return nil, err
	}
	return s.spendPlanForPool(ctx, userID, pool, lim, m, s.now())
}

// ownStartAgent is the identity a session of autopilot's own takes its task
// as: what the person's latest session in the project worked as, since a
// claim holds only for that exact identity, else Claude Code's own name.
func (s *Service) ownStartAgent(ctx context.Context, userID, projectID int64) string {
	var agent string
	_ = s.db.R.QueryRowContext(ctx, `SELECT r.agent FROM agent_runs r JOIN agent_sessions x ON x.id = r.session_id JOIN issues i ON i.id = r.issue_id
		WHERE x.user_id = ? AND i.project_id = ? AND r.agent != '' ORDER BY r.started_at DESC, r.id DESC LIMIT 1`, userID, projectID).Scan(&agent)
	return cmp(agent, autopilotOwnAgent)
}

// releaseOwnTask gives back the task reserved for a start (a step with no
// session) that didn't happen, unless a session has taken it up or the
// reservation lapsed and someone else holds the task now. Also closes any
// unbound prestart run opened for that failed start (WP-1075) and clears
// active_issue so the task is freed at once. None of it touches the task
// while another step holds it (active_issue): the open prestart run and
// claim are that dispatch's then, and the step's own lock goes only while it
// hasn't started a session (c10226).
func releaseOwnTask(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, stepID, now int64) error {
	if _, err := q.ExecContext(ctx, `UPDATE agent_runs SET ended_at = ?, outcome = 'released'
		WHERE issue_id = (SELECT next_issue FROM autopilot_steps WHERE id = ? AND next_session IS NULL)
		  AND session_id IS NULL AND ended_at IS NULL
		  AND started_at >= (SELECT created_at FROM autopilot_steps WHERE id = ?)
		  AND NOT EXISTS (SELECT 1 FROM autopilot_steps o WHERE o.active_issue = agent_runs.issue_id AND o.id != ?)`,
		now, stepID, stepID, stepID); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `UPDATE issues SET claimed_by = '', claimed_until = NULL, claimed_at = NULL
		WHERE id = (SELECT next_issue FROM autopilot_steps WHERE id = ?)
		  AND claimed_by != '' AND claimed_by = (SELECT agent FROM autopilot_steps WHERE id = ?)
		  AND NOT EXISTS (SELECT 1 FROM agent_runs r WHERE r.issue_id = issues.id AND r.ended_at IS NULL)
		  AND NOT EXISTS (SELECT 1 FROM autopilot_steps o WHERE o.active_issue = issues.id AND o.id != ?)`, stepID, stepID, stepID); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `UPDATE autopilot_steps SET active_issue = NULL WHERE id = ? AND state != ?`, stepID, StepStarted)
	return err
}

// bindT3ThreadSQL binds a T3 start to the open session in the T3 thread its
// runner launched (startSessionFitSQL, the rule the hook bind and an explicit
// take use too), for a start whose session the hook couldn't bind (it ran
// before the job reported the thread). Args: skewMS, user, project,
// StepStarted, since.
const bindT3ThreadSQL = `UPDATE autopilot_steps SET next_session = (
			SELECT x.id FROM agent_sessions x
			WHERE ` + startSessionFitSQL + `
			ORDER BY x.id LIMIT 1),
			next_session_at = coalesce(next_session_at, updated_at)
		WHERE user_id = ? AND project_id = ? AND session_id IS NULL AND state = ? AND next_session IS NULL AND next_thread_id != '' AND next_issue IS NOT NULL AND updated_at > ?`

// bindPrestartedSQL binds the step of a prestarted T3 session (see bindOwnSessions).
const bindPrestartedSQL = `UPDATE autopilot_steps SET next_session = (
			SELECT x.id FROM agent_sessions x
			JOIN typed_prompts tp ON tp.session_id = x.id AND tp.kind = ? AND tp.consumed_at >= autopilot_steps.created_at
			WHERE x.user_id = autopilot_steps.user_id AND x.worktree = 1 AND x.started_at >= autopilot_steps.created_at
			  AND (x.project_id = autopilot_steps.project_id OR (x.project_id IS NULL AND EXISTS (SELECT 1 FROM agent_runs pr WHERE pr.issue_id = autopilot_steps.next_issue
			    AND pr.user_id = autopilot_steps.user_id AND pr.session_id IS NULL AND pr.ended_at IS NULL)))
			  AND (x.issue_id IS NULL OR x.issue_id = autopilot_steps.next_issue)
			  AND NOT EXISTS (SELECT 1 FROM autopilot_steps other WHERE other.next_session = x.id)
			ORDER BY tp.consumed_at, x.id LIMIT 1),
			next_session_at = coalesce(next_session_at, updated_at)
		WHERE user_id = ? AND project_id = ? AND session_id IS NULL AND state = ? AND next_session IS NULL AND next_issue IS NOT NULL AND updated_at > ?`

// bindOwnSessions fills in the session of a start whose session Waypoint
// hadn't heard of when its job finished: the first run on its task since,
// the session that consumed its step-tagged kickoff prompt, the open session
// in the T3 thread its runner launched, or (for prestarted T3 sessions) the
// first worktree session that consumed an autopilot kickoff prompt in the
// project since the step began.
func (s *Service) bindOwnSessions(ctx context.Context, userID, projectID, now int64) error {
	since := now - (24 * time.Hour).Milliseconds()
	skew := t3BindClockSkew.Milliseconds()
	if _, err := s.db.W.ExecContext(ctx, `UPDATE autopilot_steps SET next_session = (SELECT r.session_id FROM agent_runs r JOIN agent_sessions x ON x.id = r.session_id
			WHERE r.issue_id = autopilot_steps.next_issue AND x.user_id = autopilot_steps.user_id AND x.worktree = 1
			  AND x.started_at >= autopilot_steps.created_at - ? AND r.started_at >= autopilot_steps.created_at - ? ORDER BY r.started_at, r.id LIMIT 1),
			next_session_at = coalesce(next_session_at, updated_at)
		WHERE user_id = ? AND project_id = ? AND session_id IS NULL AND state = ? AND next_session IS NULL AND next_issue IS NOT NULL AND updated_at > ?`,
		skew, skew, userID, projectID, StepStarted, since); err != nil {
		return err
	}
	// Exact step_id bind from a consumed TypedKickoff record (zero clock/branch ambiguity).
	if _, err := s.db.W.ExecContext(ctx, `UPDATE autopilot_steps SET next_session = (
			SELECT tp.session_id FROM typed_prompts tp
			WHERE tp.step_id = autopilot_steps.id AND tp.kind = ? AND tp.session_id IS NOT NULL
			  AND NOT EXISTS (SELECT 1 FROM autopilot_steps other WHERE other.next_session = tp.session_id)
			ORDER BY tp.consumed_at, tp.id LIMIT 1),
			next_session_at = coalesce(next_session_at, updated_at)
		WHERE user_id = ? AND project_id = ? AND session_id IS NULL AND state = ? AND next_session IS NULL AND next_issue IS NOT NULL AND updated_at > ?`,
		TypedKickoff, userID, projectID, StepStarted, since); err != nil {
		return err
	}
	// Prestarted T3 sessions claim the task before the session exists (so
	// agent_runs.session_id starts NULL) and consume an unbound TypedKickoff
	// record on their first hook; bind the step, session, and open run together.
	if _, err := s.db.W.ExecContext(ctx, bindPrestartedSQL,
		TypedKickoff, userID, projectID, StepStarted, since); err != nil {
		return err
	}
	// T3 thread bind (indexed, O(log N) under the write lock).
	if _, err := s.db.W.ExecContext(ctx, bindT3ThreadSQL,
		skew, userID, projectID, StepStarted, since); err != nil {
		return err
	}
	if _, err := s.db.W.ExecContext(ctx, `UPDATE agent_runs SET session_id = (
			SELECT st.next_session FROM autopilot_steps st
			WHERE st.user_id = ? AND st.project_id = ? AND st.session_id IS NULL AND st.state = ?
			  AND st.next_session IS NOT NULL AND st.next_issue = agent_runs.issue_id AND st.updated_at > ?
			ORDER BY st.id DESC LIMIT 1)
		WHERE session_id IS NULL AND ended_at IS NULL AND user_id = ? AND issue_id IN (
			SELECT next_issue FROM autopilot_steps
			WHERE user_id = ? AND project_id = ? AND session_id IS NULL AND state = ? AND next_session IS NOT NULL AND next_issue IS NOT NULL AND updated_at > ?)`,
		userID, projectID, StepStarted, since, userID, userID, projectID, StepStarted, since); err != nil {
		return err
	}
	if _, err := s.db.W.ExecContext(ctx, `UPDATE agent_sessions SET issue_id = (
			SELECT st.next_issue FROM autopilot_steps st
			WHERE st.next_session = agent_sessions.id AND st.next_issue IS NOT NULL ORDER BY st.id DESC LIMIT 1)
		WHERE issue_id IS NULL AND id IN (
			SELECT next_session FROM autopilot_steps
			WHERE user_id = ? AND project_id = ? AND session_id IS NULL AND state = ? AND next_session IS NOT NULL AND next_issue IS NOT NULL AND updated_at > ?)`,
		userID, projectID, StepStarted, since); err != nil {
		return err
	}
	// Promote owned 0 -> 1 on any live step whose session was just late-bound
	// while still untouched, so a later human follow-up prompt does not drop
	// autopilot's runaway guard (WP-2850, audit #6565.2).
	_, err := s.db.W.ExecContext(ctx, `UPDATE autopilot_steps
		SET owned = 1
		WHERE state IN (?, ?, ?)
		  AND coalesce(owned, 0) = 0
		  AND session_id IN (
			SELECT next_session FROM autopilot_steps
			WHERE user_id = ? AND project_id = ? AND session_id IS NULL AND state = ? AND next_session IS NOT NULL AND updated_at > ?
		  )
		  AND EXISTS (
			SELECT 1
			FROM autopilot_steps born
			JOIN agent_sessions x ON x.id = born.next_session
			WHERE born.next_session = autopilot_steps.session_id
			  AND (x.typed_at IS NULL OR x.typed_at < born.next_session_at)
		  )`,
		StepDue, StepWaiting, StepStarting, userID, projectID, StepStarted, since)
	return err
}

// lastOwnStart is the project's latest step with no session, or nil.
func (s *Service) lastOwnStart(ctx context.Context, userID, projectID int64) (*stepRow, error) {
	st, err := scanStep(s.db.R.QueryRowContext(ctx, `SELECT `+stepCols+` FROM autopilot_steps WHERE user_id = ? AND project_id = ? AND session_id IS NULL ORDER BY id DESC LIMIT 1`, userID, projectID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return st, err
}

// ownStartHeldOff: the last start failed, or a person stopped it, recently
// enough that the sweep leaves the project alone for now.
func ownStartHeldOff(last *stepRow, now int64) bool {
	since := time.Duration(now-last.updatedAt) * time.Millisecond
	switch {
	case last.state == StepFailed:
		wait := ownStartBackoff
		for i := 1; i < last.attempts && wait < ownStartBackoffMax; i++ {
			wait *= 2
		}
		return since < min(wait, ownStartBackoffMax)
	case last.state == StepStopped && last.reason == "stopped":
		return since < ownStartBackoffMax
	}
	return false
}

// sweepProject starts one session of autopilot's own in the project if it
// may, at most one per sweep. spend is the person's week's-end plan (nil:
// off): while it says start, a start may go past the project's at_once and
// its pace (WP-262). spent: such a start was claimed.
func (s *Service) sweepProject(ctx context.Context, userID, projectID int64, spend *SpendPlan) (spent bool, err error) {
	now := s.nowMS()
	on, lim, err := s.autopilotFor(ctx, s.db.R, userID, projectID)
	if err != nil || !on {
		return false, err
	}
	last, err := s.lastOwnStart(ctx, userID, projectID)
	if err != nil {
		return false, err
	}
	limit := valueOf(lim.AtOnce)
	if limit == 0 {
		return false, s.dropOwnWaiting(ctx, last)
	}
	if err := s.bindOwnSessions(ctx, userID, projectID, now); err != nil {
		return false, err
	}
	if err := s.reconcileActiveDispatches(ctx, now); err != nil {
		return false, err
	}
	if last != nil && (last.state == StepStarting || ownStartHeldOff(last, now)) {
		return false, nil
	}
	spec := lim.autopilotModelSpec()
	m, err := s.autopilotMeterForPool(ctx, userID, spec.QuotaPool)
	if err != nil {
		return false, err
	}
	nowTime := s.now()
	if why, _ := autopilotPaused(m, lim, nowTime); why != "" {
		return false, nil
	}
	extra := spend != nil && spend.Start
	if extra && m.WeekResetsAt != nil {
		// Respect a project-level week_end_hours override: never allow a
		// spend-left start before this project's own week-end window opens.
		if end := valueOf(lim.WeekEndHours); end <= 0 || m.WeekResetsAt.Sub(nowTime).Hours() > end {
			extra = false
		}
	}
	paceWait, _, _, err := s.autopilotPace(ctx, s.db.R, userID, projectID, lim, now, false)
	if err != nil || paceWait != "" && !extra {
		return false, err
	}
	running, err := s.atOnceCount(ctx, s.db.R, userID, projectID, 0, true, now)
	if err != nil || len(running) >= limit && !extra {
		return false, err
	}
	var spendStart *SpendPlan
	if paceWait != "" || len(running) >= limit {
		spendStart = spend
	}
	user, err := s.userByID(ctx, s.db.R, userID)
	if err != nil || user.Disabled {
		return false, err
	}
	agent := spec.AgentIdentity
	if spec.CLI == "claude" {
		agent = s.ownStartAgent(ctx, userID, projectID)
	}
	actor := &Actor{User: user, Agent: agent}
	if p, err := s.pauseFor(ctx, actor, agent); err != nil || p != nil {
		return false, err
	}
	key := s.projectKeyOf(ctx, projectID)
	ready, _, err := s.agentWork(ctx, actor, []string{agent}, AgentQuery{Agent: agent, Project: key, Query: lim.criteriaQuery(), Peek: true})
	if err != nil {
		return false, err
	}
	if len(s.withoutFinished(ctx, ready)) == 0 {
		return false, s.dropOwnWaiting(ctx, last)
	}
	st := &stepRow{userID: userID, projectID: projectID}
	if trip, wait, _, err := s.autopilotLoop(ctx, st, lim, now); err != nil {
		return false, err
	} else if trip != "" {
		return false, s.autopilotTrip(ctx, st, trip)
	} else if wait != "" {
		return false, nil
	}
	need := jobNeeds{kind: JobAutopilotStart, cli: spec.CLI}
	if spec.Surface == "t3" {
		need.feature = FeatureAutopilotT3
	}
	places, err := s.sessionPlaces(ctx, userID, need)
	if err != nil {
		return false, err
	}
	var place *TaskSessionPlace
	for _, p := range places {
		if p.ProjectKey == key && p.Online {
			place = p
		}
	}
	if place == nil {
		return false, s.ownStartNeedsRunner(ctx, userID, projectID, key, spec, last, now)
	}
	claimed, err := s.claimOwnStart(ctx, userID, projectID, last, now, spendStart)
	if err != nil || claimed == nil {
		return false, err
	}
	s.log.InfoContext(ctx, "autopilot sweep starting session",
		"user", userID, "project", key, "step", claimed.id, "pool", spec.QuotaPool, "model", spec.Raw,
		"spend", claimed.spend, "week_pct", valueOf(m.WeekPercent), "week_even", valueOf(m.WeekEven), "quota_unknown", m.QuotaUnknown)
	return claimed.spend, s.startOwnSession(ctx, claimed, actor, user, place, lim, now)
}

// claimOwnStart is the cap (WP-ADR72): autopilot still on, the quota and pace
// still allowing a start, nothing of its own starting, room under the limit, and
// the row that holds the place, all in one transaction, so two checks at once
// can't both see room. nil: no room after all. With spend, the start is one
// to use what's left of the week (WP-262): the cap across the person's
// projects and the spacing between such starts replace the project's
// at_once and pace.
func (s *Service) claimOwnStart(ctx context.Context, userID, projectID int64, last *stepRow, now int64, spend *SpendPlan) (*stepRow, error) {
	var st *stepRow
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		on, lim, err := s.autopilotFor(ctx, t, userID, projectID)
		if err != nil || !on || valueOf(lim.AtOnce) == 0 {
			return err
		}
		if why, err := s.autopilotPausedInTx(ctx, t, userID, lim.autopilotModelSpec().QuotaPool, lim, msTime(now)); err != nil || why != "" {
			return err
		}
		if spend == nil {
			if wait, _, _, err := s.autopilotPace(ctx, t, userID, projectID, lim, now, false); err != nil || wait != "" {
				return err
			}
		}
		var starting int
		if err := t.QueryRowContext(ctx, `SELECT count(*) FROM autopilot_steps WHERE user_id = ? AND project_id = ? AND session_id IS NULL AND state = ?`,
			userID, projectID, StepStarting).Scan(&starting); err != nil || starting > 0 {
			return err
		}
		if spend == nil {
			running, err := s.atOnceCount(ctx, t, userID, projectID, 0, true, now)
			if err != nil || len(running) >= valueOf(lim.AtOnce) {
				return err
			}
		} else if room, err := s.spendRoom(ctx, t, userID, spend.Cap, now); err != nil || !room {
			return err
		}
		claim := &stepRow{userID: userID, projectID: projectID, state: StepStarting, stopAt: now, dueAt: now, createdAt: now, updatedAt: now, spend: spend != nil}
		if last != nil && (last.state == StepFailed || last.state == StepWaiting) {
			claim.attempts, claim.notified = last.attempts, last.notified
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM autopilot_steps WHERE user_id = ? AND project_id = ? AND session_id IS NULL AND state = ?`, userID, projectID, StepWaiting); err != nil {
			return err
		}
		res, err := t.ExecContext(ctx, `INSERT INTO autopilot_steps (user_id, project_id, session_id, stop_at, state, detail, due_at, attempts, notified, created_at, updated_at, spend)
			VALUES (?, ?, NULL, ?, ?, 'picking the next task', ?, ?, ?, ?, ?, ?)`, userID, projectID, now, StepStarting, now, claim.attempts, claim.notified, now, now, boolInt(claim.spend))
		if err != nil {
			return err
		}
		claim.id, err = res.LastInsertId()
		st = claim
		return err
	})
	return st, err
}

// startOwnSession picks the task for a claimed start and queues its job.
func (s *Service) startOwnSession(ctx context.Context, st *stepRow, actor *Actor, user *User, place *TaskSessionPlace, lim AutopilotLimits, now int64) error {
	x := &AgentSession{Machine: place.machine, userID: st.userID}
	next, _, err := s.pickAutopilotTask(ctx, actor, st, x, lim)
	if err != nil || next == nil {
		if _, derr := s.db.W.ExecContext(ctx, `DELETE FROM autopilot_steps WHERE id = ? AND state = ? AND job_id IS NULL`, st.id, StepStarting); derr != nil && err == nil {
			err = derr
		}
		return err
	}
	prompt := s.kickoffTemplate(ctx, st.projectID, next.ID)
	held, heldErr := s.autopilotHeld(ctx, x)
	if heldErr != nil {
		s.log.WarnContext(ctx, "autopilot: what other sessions hold", "step", st.id, "err", heldErr)
	}
	spec := lim.autopilotModelSpec()
	raw, _ := json.Marshal(AutopilotJob{Dir: place.Dir, Key: next.Key, Title: excerpt(next.Title, 200), Agent: actor.Agent, Model: spec.Raw, Step: st.id, Prompt: prompt, Held: held, HeldUnknown: heldErr != nil})
	job, err := enqueueRunnerJob(ctx, s, &Actor{User: user}, RunnerJobInput{Kind: JobAutopilotStart, OwnerID: st.userID, RunnerID: place.RunnerID, Input: raw,
		Source: autopilotSource, SourceID: st.id, ProjectID: st.projectID})
	if err != nil {
		// Nothing was queued: ownStartFailed's stepUpdate drops the step's
		// lock while it is still starting.
		s.releaseReserved(ctx, next.ID, actor.Agent)
		s.ownStartFailed(ctx, st, WaitRunner, next.Key, "couldn't queue the runner job: "+err.Error())
		return nil
	}
	res, err := s.db.W.ExecContext(ctx, `UPDATE autopilot_steps SET reason = '', detail = ?, next_issue = ?, active_issue = ?, job_id = ?, agent = ?, updated_at = ? WHERE id = ? AND state = ?`,
		"starting a session of its own for "+next.Key+spendWords(st.spend), next.ID, next.ID, job.ID, actor.Agent, now, st.id, StepStarting)
	if err != nil {
		// The queued job isn't the step's, so it finds the step unwanted
		// before it claims anything; ownStartFailed's stepUpdate drops the
		// lock while the step is still starting.
		s.releaseReserved(ctx, next.ID, actor.Agent)
		s.ownStartFailed(ctx, st, WaitRunner, next.Key, "couldn't record the runner job: "+err.Error())
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 && s.dropDeadStepLock(ctx, next.ID) {
		s.releaseReserved(ctx, next.ID, actor.Agent)
	}
	return nil
}

// ownStartFailed ends a start that didn't happen: the sweep tries again
// after a wait that grows (ownStartHeldOff), and the person hears once.
func (s *Service) ownStartFailed(ctx context.Context, st *stepRow, reason, key, why string) {
	_, _ = s.db.W.ExecContext(ctx, `UPDATE autopilot_steps SET attempts = attempts + 1 WHERE id = ?`, st.id)
	if err := s.stepUpdate(ctx, st.id, StepFailed, reason, why, 0); err != nil {
		s.log.WarnContext(ctx, "autopilot: ending a failed start", "step", st.id, "err", err)
	}
	s.tellOnce(ctx, st, reason, "Autopilot couldn't start a session", fmt.Sprintf("Autopilot couldn't start a session in %s for %s: %s. It tries again by itself, less often each time.", s.projectKeyOf(ctx, st.projectID), key, why))
}

// ownStartFinished records how the job of a start went.
func (s *Service) ownStartFinished(ctx context.Context, st *stepRow, job *RunnerJob, res AutopilotJobResult, now int64) {
	nextKey := "the next task"
	if i, err := s.issueByID(ctx, s.db.R, st.nextIssue.Int64, false); err == nil {
		nextKey = i.Key
	}
	switch {
	case job.State == "done" && res.Outcome == "started":
		var next sql.NullInt64
		var t3Warning string
		if res.NewCLI != "" {
			_ = s.db.R.QueryRowContext(ctx, `SELECT id FROM agent_sessions WHERE user_id = ? AND cli_id = ? AND worktree = 1 AND started_at >= (SELECT created_at FROM autopilot_steps WHERE id = ?) AND (issue_id = ? OR EXISTS (SELECT 1 FROM agent_runs r WHERE r.session_id = agent_sessions.id AND r.issue_id = ?)) ORDER BY id DESC LIMIT 1`, st.userID, res.NewCLI, st.id, st.nextIssue.Int64, st.nextIssue.Int64).Scan(&next)
		}
		if res.Via == "t3" {
			if tid := cleanT3ThreadID(res.T3ThreadID); tid != "" {
				if !next.Valid {
					// Only the name of the runner that ran the job is the
					// machine its sessions report (a job's label names a
					// runner group, not a machine): with no runner, match by
					// the thread alone, never by cwd on any machine (4389.8).
					wt := strings.TrimSpace(res.Worktree)
					var mach string
					if job.RunnerID != nil && *job.RunnerID != 0 {
						if err := s.db.R.QueryRowContext(ctx, `SELECT name FROM runners WHERE id = ?`, *job.RunnerID).Scan(&mach); err != nil && !errors.Is(err, sql.ErrNoRows) {
							s.log.WarnContext(ctx, "autopilot: the machine of a T3 start", "step", st.id, "err", err)
						}
					}
					// A session already in another T3 thread is not this one.
					// One in no thread is only when it came in by CLI header
					// (via_header): a harness with no hooks has no other way
					// to say which thread it runs in. A session with hooks
					// reports its thread itself (T3CODE_THREAD_ID), so one
					// that reported none runs outside T3, a person's own in
					// the start's worktree included (startSessionHostSQL).
					if err := s.db.R.QueryRowContext(ctx, `SELECT id FROM agent_sessions
						WHERE user_id = ? AND started_at >= (SELECT created_at FROM autopilot_steps WHERE id = ?)
						  AND (t3_thread_id = ? OR (t3_thread_id = '' AND via_header = 1 AND ? != '' AND ? != '' AND cwd = ? AND machine = ?))
						ORDER BY (t3_thread_id = ?) DESC, id DESC LIMIT 1`,
						st.userID, st.id, tid, wt, mach, wt, mach, tid).Scan(&next); err != nil && !errors.Is(err, sql.ErrNoRows) {
						s.log.WarnContext(ctx, "autopilot: the session of a T3 start", "step", st.id, "err", err)
					}
				}
				if next.Valid {
					// The thread the runner just started the session in is
					// where it runs now: it replaces whatever host was
					// recorded before, as a SessionStart does.
					if _, err := s.db.W.ExecContext(ctx, `UPDATE agent_sessions SET t3_thread_id = ?, tmux_pane = '' WHERE id = ?`, tid, next.Int64); err != nil {
						s.log.WarnContext(ctx, "autopilot: record a T3 start's thread", "step", st.id, "session", next.Int64, "err", err)
						t3Warning = "its T3 thread couldn't be recorded, so review findings reach it only when it runs wp"
					}
				} else {
					s.log.InfoContext(ctx, "autopilot: no session yet for a T3 start's thread; its hooks record it", "step", st.id, "thread", tid)
				}
			}
		}
		detail := nextKey + " started in a session of its own" + spendWords(st.spend)
		if res.Via == "t3" {
			detail = nextKey + " started in T3" + spendWords(st.spend)
			if res.Detail != "" {
				detail += " (" + res.Detail + ")"
			}
		}
		if res.Warning != "" {
			detail += " (" + res.Warning + ")"
		}
		if t3Warning != "" {
			detail += " (" + t3Warning + ")"
		}
		_, _ = s.db.W.ExecContext(ctx, `UPDATE autopilot_steps SET state = ?, reason = '', notified = '', detail = ?, next_session = coalesce(?, next_session), next_session_at = coalesce(next_session_at, ?), next_branch = ?, next_thread_id = ?, next_worktree = ?, active_issue = coalesce(active_issue, next_issue), attempts = 0, updated_at = ? WHERE id = ? AND state = ?`,
			StepStarted, excerpt(detail, 300), next, now, res.Branch, res.T3ThreadID, res.Worktree, now, st.id, StepStarting)
		if next.Valid {
			if _, lerr := latchOwnedSteps(ctx, s.db.W, next.Int64); lerr != nil {
				s.log.WarnContext(ctx, "autopilot: latch step ownership on own start finish", "step", st.id, "session", next.Int64, "err", lerr)
			}
			project := sql.NullInt64{Int64: st.projectID, Valid: true}
			if err := s.write(ctx, SystemActor(), func(t *tx) error {
				return s.sessionTimeline(ctx, t, next.Int64, now, "autopilot", "", 0, "started", "", "autopilot started "+nextKey, project, map[string]any{"next": nextKey})
			}); err != nil {
				if readFault(err) {
					s.log.WarnContext(ctx, "record the next autopilot session started", "session", st.sessionID, "step", st.id, "err", err)
				}
			}
		}
	case job.State == "done" && res.Outcome == "unwanted":
		// Only reached for the step's own job while it is starting: the
		// runner may already have claimed the task with its prestart take
		// when it found the step unwanted, so give that back too (c10225).
		_ = releaseOwnTask(ctx, s.db.W, st.id, now)
	default:
		_ = releaseOwnTask(ctx, s.db.W, st.id, now)
		reason := WaitJob
		if res.Outcome == "held" && res.Reason != "" {
			reason = res.Reason
		}
		s.ownStartFailed(ctx, st, reason, nextKey, cmp(cmp(job.Error, res.Detail), "the runner job "+job.State))
	}
}

// ownStartLanded: the start was stopped too late and its job reports a
// session all the same. It is running and took its task with wp next, so the
// step points at it and it counts against the limit; the step stays stopped.
// A job that started nothing gives back what it may have claimed.
func (s *Service) ownStartLanded(ctx context.Context, st *stepRow, jobID int64) {
	if st.sessionID != 0 || st.state != StepStopped {
		return
	}
	job, err := lookupRunnerJob(ctx, s, jobID)
	if err != nil {
		return
	}
	var res AutopilotJobResult
	if job.State != "done" || json.Unmarshal(job.Result, &res) != nil || res.Outcome != "started" {
		// stopOwnStart gave back what the start held when it stopped it, but
		// the job may have claimed the task with its prestart take after
		// that and then found the step unwanted, or failed: give that back
		// too, or it stays claimed with nothing at work on it (c10225).
		if job.State == "done" || job.State == "failed" || job.State == "cancelled" {
			_ = releaseOwnTask(ctx, s.db.W, st.id, s.nowMS())
		}
		return
	}
	if res.Branch != "" || res.T3ThreadID != "" || res.Worktree != "" {
		_, _ = s.db.W.ExecContext(ctx, `UPDATE autopilot_steps SET next_branch = coalesce(NULLIF(?, ''), next_branch), next_thread_id = coalesce(NULLIF(?, ''), next_thread_id), next_worktree = coalesce(NULLIF(?, ''), next_worktree) WHERE id = ?`,
			res.Branch, res.T3ThreadID, res.Worktree, st.id)
	}
	if res.NewCLI == "" {
		if res.Via == "t3" && st.nextIssue.Valid {
			// A T3 start has no session to point at yet: the step goes back to
			// started, holding its task like any other T3 start (thread bind,
			// liveness, the unbound-start ceiling). Left stopped it held
			// nothing, and once the claim's lease lapsed the sweep started the
			// task again (WP-2334, audit 4660.1). Another step holding the
			// task (active_issue's unique index) keeps it: nothing changes.
			_, _ = s.db.W.ExecContext(ctx, `UPDATE autopilot_steps SET state = ?, active_issue = coalesce(active_issue, next_issue), updated_at = ? WHERE id = ? AND state = ?`,
				StepStarted, s.nowMS(), st.id, StepStopped)
		}
		return
	}
	_, _ = s.db.W.ExecContext(ctx, `UPDATE autopilot_steps SET next_session = (SELECT id FROM agent_sessions WHERE user_id = ? AND cli_id = ? AND worktree = 1 AND started_at >= autopilot_steps.created_at AND (issue_id = autopilot_steps.next_issue OR EXISTS (SELECT 1 FROM agent_runs r WHERE r.session_id = agent_sessions.id AND r.issue_id = autopilot_steps.next_issue)) ORDER BY id DESC LIMIT 1), next_session_at = coalesce(next_session_at, updated_at) WHERE id = ? AND next_issue IS NOT NULL`, st.userID, res.NewCLI, st.id)
	_, _ = s.db.W.ExecContext(ctx, `UPDATE autopilot_steps
		SET owned = 1
		WHERE state IN (?, ?, ?)
		  AND coalesce(owned, 0) = 0
		  AND session_id = (SELECT next_session FROM autopilot_steps WHERE id = ?)
		  AND EXISTS (
			SELECT 1
			FROM autopilot_steps born
			JOIN agent_sessions x ON x.id = born.next_session
			WHERE born.next_session = autopilot_steps.session_id
			  AND (x.typed_at IS NULL OR x.typed_at < born.next_session_at)
		  )`, StepDue, StepWaiting, StepStarting, st.id)
}

// ownStartNeedsRunner keeps one waiting step that says why a ready task isn't
// being started, for the Autopilot tab, and tells the person once.
func (s *Service) ownStartNeedsRunner(ctx context.Context, userID, projectID int64, key string, spec AutopilotModelSpec, last *stepRow, now int64) error {
	need := "tmux"
	if spec.Surface == "t3" {
		need = "t3 and " + spec.CLI
	}
	detail := fmt.Sprintf("a task is ready in %s, but no runner of yours can start %s for it: run an up-to-date wp runner, with %s and --allow for the checkout, on a machine where you work on %s", key, spec.Label, need, key)
	st := last
	if last == nil || last.state != StepWaiting {
		res, err := s.db.W.ExecContext(ctx, `INSERT INTO autopilot_steps (user_id, project_id, session_id, stop_at, state, reason, detail, due_at, created_at, updated_at)
			VALUES (?, ?, NULL, ?, ?, ?, ?, ?, ?, ?)`, userID, projectID, now, StepWaiting, WaitRunner, detail, now, now, now)
		if err != nil {
			return err
		}
		st = &stepRow{userID: userID, projectID: projectID}
		if st.id, err = res.LastInsertId(); err != nil {
			return err
		}
	}
	s.tellOnce(ctx, st, WaitRunner, "Autopilot needs a runner", "Autopilot can't start a session of its own: "+detail+".")
	return nil
}

// dropOwnWaiting removes the waiting step of a project that no longer has
// anything to start.
func (s *Service) dropOwnWaiting(ctx context.Context, last *stepRow) error {
	if last == nil || last.state != StepWaiting {
		return nil
	}
	_, err := s.db.W.ExecContext(ctx, `DELETE FROM autopilot_steps WHERE id = ? AND state = ?`, last.id, StepWaiting)
	return err
}

// stopOwnStart ends a step with no session, and gives back a task reserved
// for it. A job already out asks whether it is still wanted before it starts
// anything (AutopilotStepWanted).
func (s *Service) stopOwnStart(ctx context.Context, t *tx, id int64, reason, detail string) error {
	var next sql.NullInt64
	var state string
	err := t.QueryRowContext(ctx, `SELECT next_issue, state FROM autopilot_steps WHERE id = ? AND session_id IS NULL AND state IN (?, ?)`, id, StepWaiting, StepStarting).Scan(&next, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	now := s.nowMS()
	if state == StepStarting && next.Valid {
		if err := releaseOwnTask(ctx, t, id, now); err != nil {
			return err
		}
	}
	_, err = t.ExecContext(ctx, `UPDATE autopilot_steps SET state = ?, reason = ?, detail = ?, active_issue = NULL, updated_at = ? WHERE id = ?`, StepStopped, reason, detail, now, id)
	return err
}

// stopOwnStarts ends every live step with no session in a project.
func (s *Service) stopOwnStarts(ctx context.Context, t *tx, userID, projectID int64, reason, detail string) error {
	ids, err := queryIDs(ctx, t, `SELECT id FROM autopilot_steps WHERE user_id = ? AND project_id = ? AND session_id IS NULL AND state IN (?, ?)`,
		userID, projectID, StepWaiting, StepStarting)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.stopOwnStart(ctx, t, id, reason, detail); err != nil {
			return err
		}
	}
	return nil
}

// spendWords says a start was made to use what's left of the week.
func spendWords(spend bool) string {
	if spend {
		return ", to use what's left of the week's quota"
	}
	return ""
}
