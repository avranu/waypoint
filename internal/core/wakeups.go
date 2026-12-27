package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// Batched wake-ups (WP-209, WP-ADR6). A wake-up makes the agent read its
// whole context again, so one wake-up should carry as much news as it can.
// News the agent is blocked on (wp ship --blocking, wp request ask
// --blocking, a tell_agent step) goes at once, or waits only while the
// session's other babysits may still say something, and at most
// batchBlockingWait. Everything else that wakes it (CI gave up, a person
// is needed, an answered request, --notify news) can wait: until just
// before the session's prompt cache cools, or, when the cache is already
// cold, up to batchColdWait, and it goes earlier with any wake-up that
// happens anyway. Blocking news never waits past a warm cache either. A
// hook the agent runs anyway takes batched news at once. (Quiet news never
// wakes the agent at all.)
const (
	batchBlockingWait = 5 * time.Minute
	batchColdWait     = 24 * time.Hour
	// cacheWarm is how long after its last activity a session's prompt cache
	// is counted warm (Claude Code asks for Anthropic's 1-hour cache; the API
	// default is 5 minutes, and Claude Code falls back to it in usage
	// overage), and cacheMargin how long before that a batch goes.
	cacheWarm   = time.Hour
	cacheMargin = 45 * time.Second
)

// babysitMoving are the states in which a babysit is likely to say
// something soon; needs_person waits on a person, however long that takes.
var babysitMoving = []string{BabysitWatching, BabysitWorking, BabysitWaitingReview, BabysitReady}

// batchOrTell decides when news that wakes a session goes: hold puts it in
// the session's batch until a time (ms). Blocking news is held only while
// the session's babysits other than babysitID are still moving; other news
// is held unless it is already due. News that goes takes the whole batch
// with it.
func (s *Service) batchOrTell(ctx context.Context, sessionID, babysitID int64, blocking bool, hold func(until int64) error) {
	moving := len(s.movingSiblings(ctx, sessionID, babysitID)) > 0
	if !blocking || moving {
		if until := s.batchDeadline(ctx, sessionID, blocking); until.After(s.now()) {
			if err := hold(until.UnixMilli()); err == nil {
				if moving {
					return
				}
				blocking, herr := s.hasBlockingBatch(ctx, sessionID)
				if herr != nil {
					if readFault(herr) {
						s.log.WarnContext(ctx, "read whether a session's batch is blocking", "session", sessionID, "err", herr)
					}
					return
				}
				if !blocking {
					return
				}
			}
		}
	}
	s.releaseBatch(ctx, sessionID)
}

// hasBlockingBatch: news the agent is blocked on waits in a batch for the
// session. A failed read is an error, not "none".
func (s *Service) hasBlockingBatch(ctx context.Context, sessionID int64) (bool, error) {
	var held bool
	err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM session_messages WHERE session_id = ? AND state = 'queued' AND batch_until IS NOT NULL AND blocking = 1)
		OR EXISTS (SELECT 1 FROM requests WHERE session_id = ? AND delivered_at IS NULL AND batch_until IS NOT NULL AND blocking = 1)`, sessionID, sessionID).Scan(&held)
	return held, err
}

// babysitNotifiedNews: news the agent asked for with --notify (merged,
// closed, stopped, ready), which has nothing for it to act on.
func babysitNotifiedNews(key string) bool {
	k, _, _ := strings.Cut(key, "@")
	switch k {
	case "merged", "closed", "stopped", "ready":
		return true
	}
	return false
}

// heldToWait: m is --notify news waiting in a batch, which the agent isn't
// blocked on and has nothing to act on (or a cross-filed task's end, WP-378),
// so it doesn't continue a stop alone.
func heldToWait(ctx context.Context, t *tx, m *SessionMessage) bool {
	parts := strings.SplitN(m.stepKey, ":", 3)
	if len(parts) != 3 || (parts[0] != "crossrepo" && (parts[0] != "babysit" || !babysitNotifiedNews(parts[2]))) {
		return false
	}
	var held bool
	_ = t.QueryRowContext(ctx, `SELECT batch_until IS NOT NULL AND blocking = 0 FROM session_messages WHERE id = ?`, m.ID).Scan(&held)
	return held
}

// movingSiblings are the session's babysits but one still moving that have
// no news waiting in a batch.
func (s *Service) movingSiblings(ctx context.Context, sessionID, except int64) []int64 {
	rows, err := s.db.R.QueryContext(ctx, `SELECT b.id FROM babysits b WHERE b.session_id = ? AND b.id != ? AND b.ended_at IS NULL AND b.state IN (?,?,?,?)
		AND NOT EXISTS (SELECT 1 FROM session_messages m WHERE m.session_id = b.session_id AND m.state = 'queued' AND m.batch_until IS NOT NULL
			AND m.step_key LIKE 'babysit:' || b.id || ':%')`,
		sessionID, except, babysitMoving[0], babysitMoving[1], babysitMoving[2], babysitMoving[3])
	if err != nil {
		return []int64{except}
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}

// batchDeadline is when news batched for a session goes regardless.
func (s *Service) batchDeadline(ctx context.Context, sessionID int64, blocking bool) time.Time {
	var seen int64
	_ = s.db.R.QueryRowContext(ctx, `SELECT last_seen_at FROM agent_sessions WHERE id = ?`, sessionID).Scan(&seen)
	now := s.now()
	warmUntil := msTime(seen).Add(cacheWarm - cacheMargin)
	warm := now.Before(warmUntil)
	switch {
	case blocking && warm && warmUntil.Before(now.Add(batchBlockingWait)):
		return warmUntil
	case blocking:
		return now.Add(batchBlockingWait)
	case warm:
		return warmUntil
	}
	return now.Add(batchColdWait)
}

// releaseBatch tells a session its batched news and whatever else waits to
// wake it: to a Stop hook waiting for it, or posted to an idle agent's inbox
// socket in one message.
func (s *Service) releaseBatch(ctx context.Context, sessionID int64) {
	s.releaseBatchWaiting(ctx, sessionID, false)
}

// releaseBatchWaiting is releaseBatch; waiting posts as postToSession does, so
// a session stopped on background work is told too.
func (s *Service) releaseBatchWaiting(ctx context.Context, sessionID int64, waiting bool) {
	for _, q := range []string{
		`UPDATE session_messages SET batch_until = NULL WHERE session_id = ? AND state = 'queued' AND batch_until IS NOT NULL`,
		`UPDATE requests SET batch_until = NULL WHERE session_id = ? AND batch_until IS NOT NULL`,
	} {
		if _, err := s.db.W.ExecContext(ctx, q, sessionID); err != nil {
			s.log.WarnContext(ctx, "release batched news", "session", sessionID, "err", err)
		}
	}
	s.stopWaits.wake(sessionID)
	s.postToSession(ctx, sessionID, waiting)
}

// releaseDueBatches tells sessions their batched news once it is due, or
// once blocking news has no babysit left to wait for. It is the "batched
// news" job, each minute, whatever the babysit sweep takes.
func (s *Service) releaseDueBatches(ctx context.Context) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT session_id, min(until) FROM (
		SELECT session_id, batch_until AS until FROM session_messages WHERE state = 'queued' AND batch_until IS NOT NULL
		UNION ALL SELECT session_id, batch_until FROM requests WHERE delivered_at IS NULL AND batch_until IS NOT NULL AND session_id IS NOT NULL) GROUP BY session_id`)
	if err != nil {
		return
	}
	type due struct{ session, until int64 }
	var list []due
	for rows.Next() {
		var d due
		if rows.Scan(&d.session, &d.until) == nil {
			list = append(list, d)
		}
	}
	rows.Close()
	for _, d := range list {
		release := d.until <= s.nowMS()
		if !release && len(s.movingSiblings(ctx, d.session, 0)) == 0 {
			blocking, err := s.hasBlockingBatch(ctx, d.session)
			if err != nil {
				if readFault(err) {
					s.log.WarnContext(ctx, "read whether a session's batch is blocking", "session", d.session, "err", err)
				}
			}
			release = err == nil && blocking
		}
		if release {
			s.releaseBatch(ctx, d.session)
		}
	}
}

// takeBatched hands an agent asking after its babysits (wp pr babysit
// --status) the news batched for its session.
func (s *Service) takeBatched(ctx context.Context, sessionID int64) string {
	var delivered []*SessionMessage
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		rows, err := t.QueryContext(ctx, `SELECT `+messageCols+` FROM session_messages m LEFT JOIN users u ON u.id = m.created_by
			WHERE m.session_id = ? AND m.state = 'queued' AND m.batch_until IS NOT NULL ORDER BY m.id`, sessionID)
		if err != nil {
			return err
		}
		var list []*SessionMessage
		for rows.Next() {
			m, err := scanMessage(rows)
			if err != nil {
				rows.Close()
				return err
			}
			list = append(list, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, m := range list {
			if !m.passive && (strings.HasPrefix(m.stepKey, "review:") || strings.HasPrefix(m.stepKey, "check:")) {
				ended, err := roundNewsEnded(ctx, t, m.stepKey)
				if err != nil {
					s.log.WarnContext(ctx, "takeBatched: check round state", "session", sessionID, "message", m.ID, "step_key", m.stepKey, "err", err)
					continue
				}
				if ended {
					if _, err := t.ExecContext(ctx, `UPDATE session_messages SET state = 'cancelled' WHERE id = ? AND state = 'queued'`, m.ID); err != nil {
						return err
					}
					continue
				}
			}
			if !m.passive && isCurrencyCheckedWakeup(m.stepKey) {
				stale, err := s.queuedWakeupStale(ctx, t, sessionID, m.stepKey)
				if err != nil {
					s.log.WarnContext(ctx, "takeBatched: check wakeup currency", "session", sessionID, "message", m.ID, "step_key", m.stepKey, "err", err)
					continue
				}
				if stale {
					if _, err := t.ExecContext(ctx, `UPDATE session_messages SET state = 'cancelled' WHERE id = ? AND state = 'queued'`, m.ID); err != nil {
						return err
					}
					continue
				}
			}
			if _, err := t.ExecContext(ctx, `UPDATE session_messages SET state = 'delivered', via = 'pull', delivered_at = ?, batch_until = NULL WHERE id = ? AND state = 'queued'`, s.nowMS(), m.ID); err != nil {
				return err
			}
			delivered = append(delivered, m)
		}
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "hand over batched news", "session", sessionID, "err", err)
		return ""
	}
	return MessagesText(delivered)
}

// sessionMessageSource is the runner job that posted one queued session
// message to an idle agent's inbox socket (before WP-209), and
// sessionBatchSource the one that posts a batch (message_batches): queued
// messages and answered requests together.
const (
	sessionMessageSource = "session_message"
	sessionBatchSource   = "session_batch"
)

// postToIdleSession hands what waits to wake a session (queued messages,
// answered requests that wake it) to it straight away when it sits idle and
// its person's runner on that machine can post to its inbox socket: the
// agent starts one turn with them all. Messages count as being sent and
// answers as delivered while the job runs; if the job fails they wait again,
// for the hooks.
func (s *Service) postToIdleSession(ctx context.Context, sessionID int64) {
	s.postToSession(ctx, sessionID, false)
}

// maxPushFailuresPerHour caps repeated push delivery failures for a non-Claude
// session (e.g. deleted T3 thread or closed tmux pane) so repostQueuedNews
// doesn't loop forever every 2 minutes (WP-2361).
const (
	maxPushFailuresPerHour = 5
	pushFailureWindow      = time.Hour
)

// postToSession is postToIdleSession; waiting also posts to a session that
// stopped while its background work runs (stored as working, since that
// work's report starts its next turn), as news about that work must (WP-605).
// It reports whether a runner job was enqueued for the session.
func (s *Service) postToSession(ctx context.Context, sessionID int64, waiting bool) bool {
	skip := func(why string) {
		var n int
		if s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM session_messages WHERE session_id = ? AND state = 'queued' AND passive = 0 AND batch_until IS NULL`, sessionID).Scan(&n) == nil && n > 0 {
			s.log.InfoContext(ctx, "session message not posted", "session", sessionID, "queued", n, "why", why)
		}
	}
	var cli, cliName, machine, state, agent, cwd, rawT3, rawPane string
	var user, lastSeen int64
	var stopped, endedAt sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT cli_id, cli, machine, state, user_id, agent, cwd, stopped_at, ended_at, last_seen_at, t3_thread_id, tmux_pane FROM agent_sessions WHERE id = ?`, sessionID).
		Scan(&cli, &cliName, &machine, &state, &user, &agent, &cwd, &stopped, &endedAt, &lastSeen, &rawT3, &rawPane); err != nil {
		return false
	}
	nowMS := s.nowMS()
	cliName = strings.ToLower(strings.TrimSpace(cliName))
	isNonClaude := cliName != "" && cliName != "claude"
	t3Thread := cleanT3ThreadID(rawT3)
	tmuxPane := cleanTmuxPane(rawPane)
	useT3Fallback := false
	lapsed := !sessionWithinWakeupWindow(lastSeen, nowMS, t3Thread != "")
	effState := sessionState(state, lastSeen, nowMS)
	if endedAt.Valid || state == SessionEnded || lapsed {
		state = SessionEnded
	}
	if isNonClaude {
		if state == SessionEnded {
			skip("the session is ended")
			return false
		}
		switch {
		case t3Thread != "":
			useT3Fallback = true
			// T3 Code's `t3 thread send` queues without interrupting a busy
			// thread, so non-Claude T3 sessions don't need a Stop hook to
			// transition to idle first (active AwaitShipNews holds are still
			// respected below via shipWaits.holder; WP-2361).
		case tmuxPane != "":
			canPost := state == SessionIdle || effState == SessionIdle || (waiting && state == SessionWorking && stopped.Valid)
			if !canPost {
				skip("the tmux session is " + state + " (waits until idle)")
				return false
			}
			if cli == "" || !cliSessionRE.MatchString(cli) {
				skip("the tmux session has no valid cli_id")
				return false
			}
			if _, ok := cleanDir(cwd); !ok {
				skip("the tmux session has no valid cwd")
				return false
			}
		default:
			s.cancelSessionEndedRoundNews(ctx, sessionID)
			skip("non-Claude session has no T3 thread or tmux pane for push delivery")
			return false
		}
	} else {
		if state != SessionEnded && waiting && state == SessionWorking && stopped.Valid {
			state = SessionIdle
		}
		// T3-hosted Claude Code threads (Agent SDK / mcp:launch:*) terminate
		// their subprocess and emit SessionEnd when ending a turn to wait for
		// stage/audit processing; they remain wakeable via `t3 thread send`
		// until they lapse (WP-2671).
		if t3Thread != "" && !lapsed && (state == SessionEnded || (state == SessionIdle && (cli == "" || !cliSessionRE.MatchString(cli)))) {
			useT3Fallback = true
		} else if state != SessionIdle || cli == "" || !cliSessionRE.MatchString(cli) {
			skip("the session is " + state + " (a working agent reads it at its next stop; an ended one at its next start)")
			return false
		}
	}
	if p, err := s.sessionPause(ctx, user, agent); err != nil || p != nil {
		skip("the agent is paused")
		return false
	}
	if sessionLeftAlone(ctx, s.db.R, sessionID) {
		skip("its person stopped Waypoint in the session")
		return false
	}
	if t3Thread != "" {
		var headID int64
		err := s.db.R.QueryRowContext(ctx, `SELECT id FROM agent_sessions
			WHERE user_id = ? AND t3_thread_id = ? AND ended_at IS NULL AND state != ?
			ORDER BY last_seen_at DESC, id DESC LIMIT 1`, user, t3Thread, SessionEnded).Scan(&headID)
		if errors.Is(err, sql.ErrNoRows) && useT3Fallback && state == SessionEnded {
			var latestID int64
			if lerr := s.db.R.QueryRowContext(ctx, `SELECT id FROM agent_sessions
				WHERE user_id = ? AND t3_thread_id = ?
				ORDER BY last_seen_at DESC, id DESC LIMIT 1`, user, t3Thread).Scan(&latestID); lerr != nil || latestID != sessionID {
				skip("a newer session is active on this T3 thread")
				return false
			}
		} else if err != nil || (headID != 0 && headID != sessionID) {
			skip("a newer session is active on this T3 thread")
			return false
		}
	}
	if !runnerOnline(ctx, s, user, machine) {
		skip("no runner is online on " + machine)
		return false
	}
	if isNonClaude || useT3Fallback {
		// When a real runner row exists on this machine, verify it supports
		// the required push transport so an older runner doesn't fail-loop on
		// the batch (tests that replace runnerOnline without a DB runner row
		// leave r == nil and continue).
		if r := s.runnerOnMachine(ctx, user, machine); r != nil {
			need := FeatureTmuxMessage
			if t3Thread != "" {
				need = FeatureT3Message
			}
			if !r.Online || !slices.Contains(r.Features, need) {
				skip("the runner on " + machine + " lacks " + need)
				return false
			}
		}
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+messageCols+` FROM session_messages m LEFT JOIN users u ON u.id = m.created_by
		WHERE m.session_id = ? AND m.state = 'queued' AND m.passive = 0 AND m.batch_until IS NULL ORDER BY m.id`, sessionID)
	if err != nil {
		return false
	}
	var msgs []*SessionMessage
	for rows.Next() {
		if m, err := scanMessage(rows); err == nil {
			msgs = append(msgs, m)
		}
	}
	rows.Close()
	msgs = slices.DeleteFunc(msgs, s.shipWaits.holder(ctx, s.db.R, s.now(), sessionID))
	msgs = s.cancelEndedRoundMessages(ctx, sessionID, msgs)
	msgs = s.cancelStaleWakeupMessages(ctx, sessionID, msgs)
	reqs, err := s.loadRequests(ctx, SystemActor(), true, `r.session_id = ? AND r.user_id = ? AND r.delivered_at IS NULL AND r.batch_until IS NULL AND r.state IN ('`+strings.Join(decidedStates, "','")+`') ORDER BY r.id`, sessionID, user)
	if err != nil {
		return false
	}
	reqs = slices.DeleteFunc(reqs, func(r *Request) bool { return r.Via != "" || !r.wakes() })
	if len(msgs) == 0 && len(reqs) == 0 {
		return false
	}
	var personMsgs, autoMsgs []*SessionMessage
	for _, m := range msgs {
		if messageFromPerson(m) {
			personMsgs = append(personMsgs, m)
		} else {
			autoMsgs = append(autoMsgs, m)
		}
	}
	// Cap repeated push failures (e.g. deleted T3 thread or closed tmux pane)
	// for automated news AND swept request decisions so repostQueuedNews cannot
	// fail-loop forever, while still letting direct human messages try (WP-2361, c11784).
	// A job that ended done but delivered nothing is a failed push too: its
	// batch goes back to the queue just the same (sessionMessageJobFinished).
	// A decision handed to a successor session is a message from its decider
	// (request:), capped all the same: repostQueuedNews sweeps it.
	handedDecision := func(m *SessionMessage) bool {
		kind, _ := stepKeySource(m.stepKey)
		return kind == "request"
	}
	if (isNonClaude || useT3Fallback) && (len(autoMsgs) > 0 || len(reqs) > 0 || slices.ContainsFunc(personMsgs, handedDecision)) {
		var recentFails int
		if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM message_batches b
			JOIN runner_jobs j ON j.source = ? AND j.source_id = b.id
			WHERE b.session_id = ? AND b.created_at > ?
			  AND (j.state = 'failed' OR (j.state = 'done' AND CASE WHEN json_valid(j.result) THEN json_extract(j.result, '$.delivered') END = 0))`,
			sessionBatchSource, sessionID, nowMS-pushFailureWindow.Milliseconds()).Scan(&recentFails); err == nil && recentFails >= maxPushFailuresPerHour {
			s.log.WarnContext(ctx, "push delivery paused: failure cap reached for this hour",
				"session", sessionID, "cli", cliName, "recent_failures", recentFails, "queued_auto", len(autoMsgs), "queued_reqs", len(reqs))
			autoMsgs = nil
			reqs = nil
			personMsgs = slices.DeleteFunc(personMsgs, handedDecision)
		}
	}
	if useT3Fallback {
		// When falling back to T3 push delivery, never pass an invalid cli_id
		// into MessageJob (checkRunnerInput rejects malformed non-empty cli_id)
		// and ensure CLI is set so T3-only jobs always name a harness.
		if cli != "" && !cliSessionRE.MatchString(cli) {
			cli = ""
		}
		if cliName == "" {
			cliName = "claude"
		}
	}
	// Keep person words/decisions and automated news in separate batches so
	// automated news never piggybacks on FromPerson=true and cannot lift a
	// quota-guard stop or disarm the command guard (2902.1 / 2903.2).
	posted := false
	if len(reqs) > 0 || len(personMsgs) > 0 {
		posted = s.enqueueSessionBatch(ctx, sessionID, user, cli, cliName, machine, cwd, t3Thread, tmuxPane, personMsgs, reqs, true)
	}
	if len(autoMsgs) > 0 {
		posted = s.enqueueSessionBatch(ctx, sessionID, user, cli, cliName, machine, cwd, t3Thread, tmuxPane, autoMsgs, nil, false) || posted
	}
	return posted
}

func (s *Service) enqueueSessionBatch(ctx context.Context, sessionID, user int64, cli, cliName, machine, cwd, t3Thread, tmuxPane string, msgs []*SessionMessage, reqs []*Request, fromPerson bool) bool {
	res, err := s.db.W.ExecContext(ctx, `INSERT INTO message_batches(session_id, created_at) VALUES (?,?)`, sessionID, s.nowMS())
	if err != nil {
		return false
	}
	batch, err := res.LastInsertId()
	if err != nil {
		return false
	}
	var sentMsgs []*SessionMessage
	s.shipClaimMu.Lock()
	held := s.shipWaits.holder(ctx, s.db.R, s.now(), sessionID)
	for _, m := range msgs {
		if held(m) {
			continue
		}
		res, err := s.db.W.ExecContext(ctx, `UPDATE session_messages SET state = 'sending', sent_with = ? WHERE id = ? AND state = 'queued'`, batch, m.ID)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n > 0 {
			sentMsgs = append(sentMsgs, m)
		}
	}
	s.shipClaimMu.Unlock()
	var sentReqs []*Request
	for _, rq := range reqs {
		res, err := s.db.W.ExecContext(ctx, `UPDATE requests SET delivered_at = ?, sent_with = ? WHERE id = ? AND delivered_at IS NULL`, s.nowMS(), batch, rq.ID)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n > 0 {
			sentReqs = append(sentReqs, rq)
		}
	}
	if len(sentMsgs) == 0 && len(sentReqs) == 0 {
		return false
	}
	s.log.InfoContext(ctx, "session messages posted", "session", sessionID, "batch", batch, "messages", len(sentMsgs), "requests", len(sentReqs))
	isNonClaude := cliName != "" && cliName != "claude"
	msgJob := MessageJob{
		CLIID:      cli,
		CLI:        cliName,
		Body:       joinText(DecisionsText(sentReqs), MessagesText(sentMsgs)),
		FromPerson: fromPerson,
		T3ThreadID: t3Thread,
	}
	if isNonClaude && t3Thread == "" && tmuxPane != "" {
		msgJob.TmuxPane = tmuxPane
		msgJob.Type = true
		if d, ok := cleanDir(cwd); ok {
			msgJob.Cwd = d
		}
	}
	raw, _ := json.Marshal(msgJob)
	previousPostedAt, postedAt, marked := markPosted(ctx, s, sessionID)
	if _, err := enqueueRunnerJob(ctx, s, &Actor{User: &User{ID: user}}, RunnerJobInput{Kind: JobMessage, OwnerID: user, Label: machine, Input: raw,
		Source: sessionBatchSource, SourceID: batch}); err != nil {
		s.log.WarnContext(ctx, "post to an idle session", "session", sessionID, "err", err)
		s.unsendBatch(ctx, batch)
		if marked {
			restorePosted(ctx, s, sessionID, previousPostedAt, postedAt)
		}
		return false
	}
	return true
}

// messageFromPerson reports whether m carries a person's own words, sent by
// no automation (not Waypoint system news, not an agent-authored rule).
// Anything an automation step sent counts as automation, a person's own
// session follow-up too: it fires when the agent finishes, with no person
// present, and its rendered text can carry event data a stranger wrote
// (c8275), so it must not lift a quota-guard stop or disarm the command
// guard.
func messageFromPerson(m *SessionMessage) bool {
	return m != nil && m.From != "" && m.Agent == "" && m.AutomationID == 0
}

// cancelSessionEndedRoundNews cancels queued review:/check: messages on
// sessionID whose review round has already ended, even when the session has
// no push target (WP-2169, WP-2361).
func (s *Service) cancelSessionEndedRoundNews(ctx context.Context, sessionID int64) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+messageCols+` FROM session_messages m LEFT JOIN users u ON u.id = m.created_by
		WHERE m.session_id = ? AND m.state = 'queued' AND m.passive = 0 AND m.batch_until IS NULL
		AND (m.step_key LIKE 'review:%' OR m.step_key LIKE 'check:%') ORDER BY m.id`, sessionID)
	if err != nil {
		return
	}
	var msgs []*SessionMessage
	for rows.Next() {
		if m, err := scanMessage(rows); err == nil {
			msgs = append(msgs, m)
		}
	}
	rows.Close()
	s.cancelEndedRoundMessages(ctx, sessionID, msgs)
}

// cancelEndedBatchedNews cancels a session's batched review:/check: news
// whose round has ended and stale batched wakeups, so a keep-warm pass that
// releases batched news doesn't count rows postToSession would only cancel
// (audit 2746.2, c12243).
func (s *Service) cancelEndedBatchedNews(ctx context.Context, sessionID int64) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+messageCols+` FROM session_messages m LEFT JOIN users u ON u.id = m.created_by
		WHERE m.session_id = ? AND m.state = 'queued' AND m.passive = 0 AND m.batch_until IS NOT NULL
		AND (m.step_key LIKE 'review:%' OR m.step_key LIKE 'check:%' OR m.step_key LIKE 'safety_release:%' OR m.step_key LIKE 'request:%' OR m.step_key LIKE 'stage:%') ORDER BY m.id`, sessionID)
	if err != nil {
		return
	}
	var msgs []*SessionMessage
	for rows.Next() {
		if m, err := scanMessage(rows); err == nil {
			msgs = append(msgs, m)
		}
	}
	rows.Close()
	msgs = s.cancelEndedRoundMessages(ctx, sessionID, msgs)
	s.cancelStaleWakeupMessages(ctx, sessionID, msgs)
}

// cancelEndedRoundMessages cancels the review:/check: news in msgs whose round
// has ended (WP-2169) and returns the rest, which postToSession may post. A
// row whose round state can't be read is held back without being cancelled.
// Each cancel is a state = 'queued' CAS through writeRows, logged at Info.
func (s *Service) cancelEndedRoundMessages(ctx context.Context, sessionID int64, msgs []*SessionMessage) []*SessionMessage {
	keep := msgs[:0]
	for _, m := range msgs {
		if !strings.HasPrefix(m.stepKey, "review:") && !strings.HasPrefix(m.stepKey, "check:") {
			keep = append(keep, m)
			continue
		}
		ended, err := roundNewsEnded(ctx, s.db.R, m.stepKey)
		if err != nil {
			s.log.WarnContext(ctx, "postToSession: check round state", "session", sessionID, "message", m.ID, "step_key", m.stepKey, "err", err)
			continue
		}
		if !ended {
			keep = append(keep, m)
			continue
		}
		if n, err := s.writeRows(ctx, `UPDATE session_messages SET state = 'cancelled' WHERE id = ? AND state = 'queued'`, m.ID); err != nil {
			s.log.WarnContext(ctx, "postToSession: cancel ended round news", "session", sessionID, "message", m.ID, "step_key", m.stepKey, "err", err)
		} else if n > 0 {
			s.log.InfoContext(ctx, "session message cancelled: its review round ended", "session", sessionID, "message", m.ID, "step_key", m.stepKey)
		}
	}
	clear(msgs[len(keep):])
	return keep
}

// cancelStaleWakeupMessages cancels queued safety_release:, versioned
// request:<id>:decided:<ts>, and stage: wakeups that became obsolete while
// queued on sessionID (e.g. task safety-held again, command request reopened,
// or stage advanced / taken over; c12237, c12238, c12241, c12243). Transient
// read errors hold the message back without cancelling.
func (s *Service) cancelStaleWakeupMessages(ctx context.Context, sessionID int64, msgs []*SessionMessage) []*SessionMessage {
	keep := msgs[:0]
	for _, m := range msgs {
		if !isCurrencyCheckedWakeup(m.stepKey) {
			keep = append(keep, m)
			continue
		}
		stale, err := s.queuedWakeupStale(ctx, s.db.R, sessionID, m.stepKey)
		if err != nil {
			s.log.WarnContext(ctx, "postToSession: check wakeup currency", "session", sessionID, "message", m.ID, "step_key", m.stepKey, "err", err)
			continue
		}
		if !stale {
			keep = append(keep, m)
			continue
		}
		if n, err := s.writeRows(ctx, `UPDATE session_messages SET state = 'cancelled' WHERE id = ? AND state = 'queued'`, m.ID); err != nil {
			s.log.WarnContext(ctx, "postToSession: cancel stale wakeup", "session", sessionID, "message", m.ID, "step_key", m.stepKey, "err", err)
		} else if n > 0 {
			s.log.InfoContext(ctx, "session message cancelled: wakeup no longer current", "session", sessionID, "message", m.ID, "step_key", m.stepKey)
		}
	}
	clear(msgs[len(keep):])
	return keep
}

// unsendBatch puts what a batch's job didn't post back to wait for the
// agent's hooks.
func (s *Service) unsendBatch(ctx context.Context, batch int64) {
	_, _ = s.db.W.ExecContext(ctx, `UPDATE session_messages SET state = 'queued' WHERE sent_with = ? AND state = 'sending'`, batch)
	_, _ = s.db.W.ExecContext(ctx, `UPDATE requests SET delivered_at = NULL WHERE sent_with = ?`, batch)
	s.withdrawRequeuedAuditNews(ctx, batch)
}

// messageJobResult parses the runner's JobMessage result payload for delivery
// confirmation and transport ("t3", "tmux", or "socket").
func messageJobResult(raw json.RawMessage) (delivered bool, via string) {
	delivered, via = true, "socket"
	if len(raw) == 0 {
		return delivered, via
	}
	var res struct {
		Delivered *bool  `json:"delivered"`
		Via       string `json:"via"`
	}
	if json.Unmarshal(raw, &res) == nil {
		if res.Delivered != nil && !*res.Delivered {
			delivered = false
		}
		switch res.Via {
		case "t3", "tmux", "socket":
			via = res.Via
		}
	}
	return delivered, via
}

// sessionMessageJobFinished records how posting to an idle session went:
// delivered, or waiting again for the agent's next stop or start.
func (s *Service) sessionMessageJobFinished(ctx context.Context, e *Event) {
	src, _ := e.Data["source"].(string)
	id := dataInt(e, "source_id")
	done := e.Data["state"] == "done"
	switch {
	case src == sessionMessageSource && done:
		via := "socket"
		if jobID := dataInt(e, "job"); jobID != 0 {
			if job, err := lookupRunnerJob(ctx, s, jobID); err == nil && job != nil {
				delivered, v := messageJobResult(job.Result)
				if !delivered {
					_, _ = s.db.W.ExecContext(ctx, `UPDATE session_messages SET state = 'queued' WHERE id = ? AND state = 'sending'`, id)
					return
				}
				via = v
			}
		}
		_, _ = s.db.W.ExecContext(ctx, `UPDATE session_messages SET state = 'delivered', via = ?, delivered_at = ? WHERE id = ? AND state = 'sending'`, via, s.nowMS(), id)
	case src == sessionMessageSource:
		_, _ = s.db.W.ExecContext(ctx, `UPDATE session_messages SET state = 'queued' WHERE id = ? AND state = 'sending'`, id)
	case src == sessionBatchSource && done:
		var sessionID, posted int64
		via := "socket"
		_ = s.db.R.QueryRowContext(ctx, `SELECT session_id FROM message_batches WHERE id = ?`, id).Scan(&sessionID)
		if jobID := dataInt(e, "job"); jobID != 0 {
			if job, err := lookupRunnerJob(ctx, s, jobID); err == nil && job != nil {
				delivered, v := messageJobResult(job.Result)
				if !delivered {
					s.unsendBatch(ctx, id)
					return
				}
				via = v
			}
			_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(started_at, created_at) FROM runner_jobs WHERE id = ?`, jobID).Scan(&posted)
		}
		if posted == 0 {
			posted = s.nowMS()
		}
		err := s.write(ctx, SystemActor(), func(t *tx) error {
			x, err := s.sessionByID(ctx, t, SystemActor(), sessionID)
			if err != nil {
				return err
			}
			rows, err := t.QueryContext(ctx, `SELECT id FROM session_messages WHERE sent_with = ? AND state = 'sending'`, id)
			if err != nil {
				return err
			}
			var ids []int64
			for rows.Next() {
				var m int64
				if rows.Scan(&m) == nil {
					ids = append(ids, m)
				}
			}
			rows.Close()
			for _, m := range ids {
				if _, err := t.ExecContext(ctx, `UPDATE session_messages SET state = 'delivered', via = ?, delivered_at = ? WHERE id = ?`, via, posted, m); err != nil {
					return err
				}
				t.emit(sessionEvent(EvSessionMessage, x, map[string]any{"message": m, "via": via}))
			}
			if _, err = t.ExecContext(ctx, `UPDATE agent_sessions SET state = 'working', wait_reason = '', pending = '', finished_at = NULL
				WHERE id = ? AND (finished_at IS NULL OR finished_at < ?)`, x.ID, posted); err != nil {
				return err
			}
			return forgetPromptBeforePost(ctx, t, x.ID, posted)
		})
		if err != nil {
			s.log.WarnContext(ctx, "record a posted batch", "batch", id, "err", err)
		}
	case src == sessionBatchSource:
		s.unsendBatch(ctx, id)
	}
}

// repostNewsAfter is how long news about a round waits in a session's queue
// before the sweep posts it again: the post that was tried when it was
// queued found the session busy, paused, left alone, or without a runner,
// and nothing else comes back for it while the session stays idle.
const repostNewsAfter = 2 * time.Minute

// repostNewsBatchMax caps how many sessions one repostQueuedNews pass posts to.
const repostNewsBatchMax = 50

// repostNewsScanMax caps how many sessions one repostQueuedNews pass reads and
// tries, posted to or not.
const repostNewsScanMax = 200

// repostQueuedNews posts the review, audit, check and stage news still queued
// to the sessions that can take it now (WP-1370, WP-2361): the news a round
// waits on must not depend on the one try made when it was queued. Claude and
// standalone tmux sessions require a CLI id and an idle/stopped state; T3
// non-Claude sessions route by t3_thread_id (t3 thread send queues without
// interrupting). Sessions that are left alone, lack a push target, or timed
// out as ended are filtered out up front. Each pass then tries at most
// repostNewsScanMax sessions, resuming after the last session the previous
// pass tried (repostNewsAfterID) and wrapping at the end, and posts to at most
// repostNewsBatchMax: paused or offline sessions cannot make a pass's work
// grow without bound, nor keep live idle sessions after them from their news.
func (s *Service) repostQueuedNews(ctx context.Context) {
	s.retryPendingEventWakeups(ctx)
	s.retryPendingPRMergeSubscriptions(ctx)
	s.rehomeThreadWakeups(ctx)
	s.retryOrphanedDecisions(ctx)
	now := s.nowMS()
	endedCutoff := now - sessionEndedAfter.Milliseconds()
	t3Cutoff := now - t3WakeupAfter.Milliseconds()
	idleCutoff := now - sessionIdleAfter.Milliseconds()
	repostCutoff := now - repostNewsAfter.Milliseconds()
	afterID := s.repostNewsAfterID.Load()
	const eligibleSessionSQL = `x.left_alone_at IS NULL
		AND (
			(x.ended_at IS NULL AND x.state != ?
				AND ((x.t3_thread_id != '' AND x.last_seen_at > ?) OR x.last_seen_at > ?)
				AND ` + isCurrentT3ThreadHeadXSQL + `
				AND (
					((x.cli = '' OR x.cli = 'claude') AND x.cli_id != '' AND (x.state = ? OR (x.state = ? AND x.stopped_at IS NOT NULL)))
					OR (x.cli != '' AND x.cli != 'claude' AND x.t3_thread_id != '')
					OR (x.cli != '' AND x.cli != 'claude' AND x.t3_thread_id = '' AND x.tmux_pane != '' AND x.cli_id != '' AND (x.state = ? OR (x.state = ? AND x.stopped_at IS NOT NULL) OR x.last_seen_at <= ?))
				))
			OR (x.t3_thread_id != '' AND (x.cli = '' OR x.cli = 'claude') AND x.last_seen_at > ?
				AND (x.ended_at IS NOT NULL OR x.state IN (?, ?))
				AND (
					(x.ended_at IS NULL AND x.state != 'ended' AND ` + isCurrentT3ThreadHeadXSQL + `)
					OR ((x.ended_at IS NOT NULL OR x.state = 'ended')
						AND NOT EXISTS (SELECT 1 FROM agent_sessions h WHERE h.user_id = x.user_id AND h.t3_thread_id = x.t3_thread_id AND h.ended_at IS NULL AND h.state != 'ended')
						AND x.id = (SELECT h.id FROM agent_sessions h WHERE h.user_id = x.user_id AND h.t3_thread_id = x.t3_thread_id ORDER BY h.last_seen_at DESC, h.id DESC LIMIT 1))
				))
		)`
	// #nosec G202 -- decidedStates is a package constant of fixed request state names.
	query := `SELECT sid FROM (
		SELECT m.session_id AS sid FROM session_messages m JOIN agent_sessions x ON x.id = m.session_id
		WHERE m.state = 'queued' AND m.passive = 0 AND m.batch_until IS NULL
		AND ` + eligibleSessionSQL + `
		AND m.created_at < ?
		AND (m.step_key LIKE 'review:%' OR m.step_key LIKE 'check:%' OR m.step_key LIKE 'audit:%' OR m.step_key LIKE 'stage:%'
			OR m.step_key LIKE 'safety_release:%' OR m.step_key LIKE 'pr_merge:%' OR m.step_key LIKE 'request:%')
		AND m.session_id > ?
		UNION
		SELECT r.session_id AS sid FROM requests r JOIN agent_sessions x ON x.id = r.session_id
		WHERE r.delivered_at IS NULL AND r.batch_until IS NULL AND r.via = ''
		AND r.decided_at IS NOT NULL AND r.decided_at < ?
		AND r.followup != 'never'
		AND r.decision NOT IN ('auto', 'session')
		AND (r.kind != 'permission' OR r.blocking = 1)
		AND r.state IN ('` + strings.Join(decidedStates, "','") + `')
		AND ` + eligibleSessionSQL + `
		AND r.session_id > ?
	) ORDER BY sid ASC LIMIT ?`
	rows, err := s.db.R.QueryContext(ctx, query,
		SessionEnded, t3Cutoff, endedCutoff,
		SessionIdle, SessionWorking,
		SessionIdle, SessionWorking, idleCutoff,
		t3Cutoff, SessionEnded, SessionIdle,
		repostCutoff, afterID,
		repostCutoff,
		SessionEnded, t3Cutoff, endedCutoff,
		SessionIdle, SessionWorking,
		SessionIdle, SessionWorking, idleCutoff,
		t3Cutoff, SessionEnded, SessionIdle,
		afterID, repostNewsScanMax)
	if err != nil {
		s.log.WarnContext(ctx, "queued news to post again", "err", err)
		return
	}
	ids, err := scanIDs(rows)
	if err != nil {
		s.log.WarnContext(ctx, "queued news to post again: read them", "err", err)
		return
	}
	posted := 0
	var lastTried int64
	for i, id := range ids {
		if ctx.Err() != nil {
			if i > 0 {
				s.repostNewsAfterID.Store(lastTried)
			}
			return
		}
		if posted >= repostNewsBatchMax {
			// Resume after the last session this pass tried.
			s.repostNewsAfterID.Store(lastTried)
			return
		}
		if s.postToSession(ctx, id, true) {
			posted++
		}
		lastTried = id
	}
	if len(ids) < repostNewsScanMax {
		// The end of the list: the next pass starts again from the first session.
		s.repostNewsAfterID.Store(0)
	} else {
		s.repostNewsAfterID.Store(lastTried)
	}
}
