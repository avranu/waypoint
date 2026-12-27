package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// What a wait returns (ShipNews.Outcome).
const (
	ShipNewsFindings = "findings"
	ShipNewsPull     = "pull"
	ShipNewsEnded    = "ended"
	ShipNewsWaiting  = "waiting"
	ShipNewsNone     = "none"
	// What a wait for a pull request's checks returns (AwaitShipChecks).
	ShipNewsChecksPassed = "checks_passed"
	ShipNewsChecksFailed = "checks_failed"
	ShipNewsChecksOver   = "checks_over"
)

const (
	// shipNewsMax is the longest one wait is held.
	shipNewsMax = prWaitMax
	// shipNewsRecheck is how often a wait reads the round's state again, for
	// what no message announces (the pull request opening).
	shipNewsRecheck = 25 * time.Second
)

var (
	// shipWaitLinger keeps a wait registered after its call returned, so the
	// client's reconnect gap doesn't lose the news it queued for.
	shipWaitLinger = 15 * time.Second
	// shipWaitLapseSlack is added after a linger window before the cleanup
	// timer fires so s.now() is past e.until.
	shipWaitLapseSlack = time.Second
)

// ShipPull is a pull request of a round's branch. On an ended round it also
// says the client may end the agent's turn.
type ShipPull struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	URL    string `json:"url"`
	State  string `json:"state"`
}

// ShipNews is what wp ship waited for.
type ShipNews struct {
	Outcome string    `json:"outcome"`
	Text    string    `json:"text,omitempty"`
	Pull    *ShipPull `json:"pull,omitempty"`
	// IDs are the messages of Text: still queued until AckShipNews.
	IDs []int64 `json:"ids,omitempty"`
	// Checks marks the answer of a wait for checks (AwaitShipChecks): a
	// server that predates it never sets it, which is how wp ship knows to
	// stop at "opened" (WP-1878).
	Checks bool `json:"checks,omitempty"`
}

// shipWaitKey identifies what a session's wp ship is waiting on: either a
// task (issue ID) or, for a taskless branch-only ship (WP-2158), a branch.
type shipWaitKey struct {
	task   int64
	branch string
}

func waitKey(task int64, branch string) shipWaitKey {
	if task != 0 {
		return shipWaitKey{task: task}
	}
	return shipWaitKey{branch: strings.TrimSpace(branch)}
}

// shipWaits is the registry of waits, by session and task (or branch).
type shipWaits struct {
	mu      sync.Mutex
	by      map[int64]map[shipWaitKey]*shipWaitEntry
	timers  map[uint64]*time.Timer
	nextID  uint64
	closed  bool
	lapsing int
	done    chan struct{}
	// onLapseWait, set only by tests, is called as waitLapsing is about to
	// block.
	onLapseWait func()
}

// waitLapsing blocks until all currently running lapse callbacks finish.
// Unlike sync.WaitGroup.Wait, it is safe to call concurrently while timer
// callbacks may start new lapses (WP-2639).
func (w *shipWaits) waitLapsing() {
	for {
		w.mu.Lock()
		if w.lapsing == 0 {
			w.mu.Unlock()
			return
		}
		ch, blocking := w.done, w.onLapseWait
		w.mu.Unlock()
		if blocking != nil {
			blocking()
		}
		<-ch
	}
}

// close stops pending lapse timers and waits for any in-flight lapse callback
// so nothing touches the service or DB after shutdown (WP-2639).
func (w *shipWaits) close() {
	w.mu.Lock()
	w.closed = true
	for id, t := range w.timers {
		t.Stop()
		delete(w.timers, id)
	}
	w.mu.Unlock()
	w.waitLapsing()
}

type shipWaitEntry struct {
	open        int
	until       time.Time
	reviewUntil time.Time
	// checks: a wait for the checks of the pull request pr is open or was
	// (AwaitShipChecks), and its news goes to the wait; only such a wait lets
	// the babysit hand a failed check to the session instead of a round.
	checks bool
	pr     int64
	// checksOpen counts the checks calls open now, and checksUntil is how
	// long the last one's hold lasts: the review wait of the same task
	// neither is a checks wait nor keeps one alive.
	checksOpen  int
	checksUntil time.Time
	// since is when the checks wait first opened: what the bound on a head
	// whose checks Waypoint can't read counts from.
	since time.Time
	head  string // the head the wait asked about last
}

func (e *shipWaitEntry) syncUntil() {
	e.until = e.reviewUntil
	if e.checksUntil.After(e.until) {
		e.until = e.checksUntil
	}
}

// holder says, for one session's messages, whether a wp ship waits for each
// (audit or check news of its task). An audit's or check's task is looked up
// once, however many of its messages are asked about.
func (w *shipWaits) holder(ctx context.Context, q queryer, now time.Time, session int64) func(m *SessionMessage) bool {
	w.mu.Lock()
	n := len(w.by[session])
	w.mu.Unlock()
	if n == 0 {
		return func(*SessionMessage) bool { return false }
	}
	type holdKeys struct {
		task   int64
		branch string
	}
	keys := map[string]holdKeys{}
	return func(m *SessionMessage) bool {
		if !shipNewsKey(m.stepKey) {
			return false
		}
		kind, id := stepKeySource(m.stepKey)
		if kind == "ci" {
			pr, _ := strconv.ParseInt(id, 10, 64)
			return w.checksHeld(session, pr, now)
		}
		k, ok := keys[kind+":"+id]
		if !ok {
			if t, bound := messageTask(ctx, q, m.stepKey); bound && t != 0 {
				k.task = t
			}
			if br, bound := messageBranch(ctx, q, m.stepKey); bound && br != "" {
				k.branch = br
			}
			keys[kind+":"+id] = k
		}
		return (k.task != 0 && w.held(session, shipWaitKey{task: k.task}, now)) ||
			(k.branch != "" && w.held(session, shipWaitKey{branch: k.branch}, now))
	}
}

// checksHeld says whether a wait for the checks of the pull request is open
// for the session, or ended within ciWaitWindow.
func (w *shipWaits) checksHeld(session, pr int64, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range w.by[session] {
		if e.checks && e.pr == pr && (e.checksOpen > 0 || now.Before(e.checksUntil)) {
			return true
		}
	}
	return false
}

// checksSince is when the session's wait for the pull request's checks began
// (the zero time when none is registered).
func (w *shipWaits) checksSince(session, pr int64) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range w.by[session] {
		if e.checks && e.pr == pr {
			return e.since
		}
	}
	return time.Time{}
}

// noteHead restarts the bound for a wait that now asks about another head:
// the new head's checks haven't had their time yet.
func (w *shipWaits) noteHead(session, pr int64, head string, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range w.by[session] {
		if e.checks && e.pr == pr && e.head != head {
			e.head, e.since = head, now
		}
	}
}

func (w *shipWaits) held(session int64, key shipWaitKey, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	e := w.by[session][key]
	return e != nil && (e.open > 0 || now.Before(e.until))
}

// reviewHeld reports whether a wp ship review wait (AwaitShipNewsFor) for key
// is open now (distinct from a checks wait). The reconnect linger doesn't
// count: once the call returned, the agent is no longer blocked on Waypoint,
// so a prompt then is a person's turn and keeps its WaitPrompted protection.
func (w *shipWaits) reviewHeld(session int64, key shipWaitKey) bool {
	if session == 0 || (key.task == 0 && key.branch == "") {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	e := w.by[session][key]
	return e != nil && (e.open > e.checksOpen)
}

// roundShipWaiting reports whether session is blocked in an open call of wp
// ship's AwaitShipNewsFor for review's task or branch.
func (s *Service) roundShipWaiting(sessionID int64, r *roundRow) bool {
	if sessionID == 0 || r == nil {
		return false
	}
	return s.shipWaits.reviewHeld(sessionID, waitKey(r.issueID, r.branch))
}

// cliShipWaiting reports whether a CLI-polled session is blocked in an open wp
// ship review wait (AwaitShipNewsFor) for review's task or branch (WP-2418).
func (s *Service) cliShipWaiting(x *AgentSession, r *roundRow) bool {
	return cliPolledSession(x) && s.roundShipWaiting(x.ID, r)
}

// openShipWait registers a wait of the session on the task's round; the
// returned func ends the call's hold, which lasts shipWaitLinger more.
func (s *Service) openShipWait(session, task int64) func() {
	return s.openShipWaitKey(session, shipWaitKey{task: task})
}

func (s *Service) openShipWaitKey(session int64, key shipWaitKey) func() {
	end := s.openWaitKey(session, key, 0)
	return func() { end(true) }
}

// ciWaitWindow is how long a wait for checks still counts as waiting after
// its call returned: the client asks again at once, and its retries back off
// by seconds (WP-1878).
const ciWaitWindow = time.Minute

// openWait registers a wait as openShipWait does; a pr other than 0 makes it
// a wait for that pull request's checks. The returned func ends the call's
// hold: it lingers (ciWaitWindow for checks) when the client is expected to
// ask again, and ends at once when the wait is over.
func (s *Service) openWait(session, task, pr int64) func(linger bool) {
	return s.openWaitKey(session, shipWaitKey{task: task}, pr)
}

func (s *Service) openWaitKey(session int64, key shipWaitKey, pr int64) func(linger bool) {
	w := &s.shipWaits
	w.mu.Lock()
	if w.by == nil {
		w.by = map[int64]map[shipWaitKey]*shipWaitEntry{}
	}
	if w.by[session] == nil {
		w.by[session] = map[shipWaitKey]*shipWaitEntry{}
	}
	e := w.by[session][key]
	if e == nil {
		e = &shipWaitEntry{}
		w.by[session][key] = e
	}
	e.open++
	if pr != 0 {
		if !e.checks || e.pr != pr {
			e.since = s.now()
		}
		e.checks, e.pr = true, pr
		e.checksOpen++
		if e.checksOpen == 1 {
			e.checksUntil = time.Time{}
		}
	} else if e.open-e.checksOpen == 1 {
		// Clear any previous review-wait linger when a fresh review waiter takes
		// ownership so an immediate disconnect (linger=false) releases the hold,
		// while preserving any active checks linger.
		e.reviewUntil = time.Time{}
	}
	e.syncUntil()
	w.mu.Unlock()
	var once sync.Once
	return func(linger bool) {
		once.Do(func() {
			hold := shipWaitLinger
			if pr != 0 {
				hold = ciWaitWindow
			}
			if !linger {
				hold = 0
			}
			w.mu.Lock()
			e.open--
			if pr != 0 {
				e.checksOpen--
				if hold > 0 {
					if until := s.now().Add(hold); until.After(e.checksUntil) {
						e.checksUntil = until
					}
				}
			} else if hold > 0 {
				if until := s.now().Add(hold); until.After(e.reviewUntil) {
					e.reviewUntil = until
				}
			}
			e.syncUntil()
			if hold == 0 {
				// No linger requested: drop the entry immediately if nothing
				// else holds it instead of arming a 1s AfterFunc that can race
				// with Service.Wait() (WP-2639). Calling s.goBG under w.mu
				// orders s.bg.Add(1) before shipWaits.close() returns.
				now := s.now()
				if e.open == 0 && !now.Before(e.until) && w.by[session][key] == e {
					delete(w.by[session], key)
					if len(w.by[session]) == 0 {
						delete(w.by, session)
					}
					if !w.closed && s.bgCtx != nil && s.bgCtx.Err() == nil {
						s.goBG(func() { s.releaseBatchWaiting(s.bgCtx, session, true) })
					}
				}
			} else if !w.closed {
				if w.timers == nil {
					w.timers = map[uint64]*time.Timer{}
				}
				w.nextID++
				tid := w.nextID
				w.timers[tid] = time.AfterFunc(hold+shipWaitLapseSlack, func() {
					s.runShipWaitLapsed(session, tid)
				})
			}
			w.mu.Unlock()
		})
	}
}

// runShipWaitLapsed runs the scheduled linger expiry under shipWaits.lapsing
// rather than calling s.goBG (s.bg.Add) from a timer goroutine, so it never
// races with Service.Wait() and drains cleanly on Service.Wait() and
// Service.Close() (WP-2639).
func (s *Service) runShipWaitLapsed(session int64, timerID uint64) {
	w := &s.shipWaits
	w.mu.Lock()
	delete(w.timers, timerID)
	if w.closed || s.bgCtx == nil || s.bgCtx.Err() != nil {
		w.mu.Unlock()
		return
	}
	w.lapsing++
	if w.done == nil {
		w.done = make(chan struct{})
	}
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.lapsing--
		if w.lapsing == 0 && w.done != nil {
			close(w.done)
			w.done = nil
		}
		w.mu.Unlock()
	}()
	s.shipWaitLapsed(s.bgCtx, session)
}

// shipWaitLapsed drops the session's registrations that ran out and, if any
// did, delivers what they kept queued the normal way, so nothing is stranded.
func (s *Service) shipWaitLapsed(ctx context.Context, session int64) {
	w := &s.shipWaits
	w.mu.Lock()
	lapsed := false
	now := s.now()
	for task, e := range w.by[session] {
		if e.open == 0 && !now.Before(e.until) {
			delete(w.by[session], task)
			lapsed = true
		}
	}
	if len(w.by[session]) == 0 {
		delete(w.by, session)
	}
	w.mu.Unlock()
	if lapsed {
		s.releaseBatchWaiting(ctx, session, true)
	}
}

func (w *stopWaits) wakeShip(id int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, ch := range w.ship[id] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (w *stopWaits) addShip(id int64) chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ship == nil {
		w.ship = map[int64][]chan struct{}{}
	}
	ch := make(chan struct{}, 1)
	w.ship[id] = append(w.ship[id], ch)
	return ch
}

func (w *stopWaits) removeShip(id int64, ch chan struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	list := w.ship[id]
	for n, c := range list {
		if c == ch {
			list = append(list[:n], list[n+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(w.ship, id)
	} else {
		w.ship[id] = list
	}
}

func (s *Service) logShipNews(ctx context.Context, session, task int64, got *ShipNews) {
	outcome := "error"
	if got != nil {
		outcome = got.Outcome
	}
	s.log.InfoContext(context.WithoutCancel(ctx), "ship news returned", "session", session, "task", task, "outcome", outcome)
}

// shipWaitTargetFor resolves the session and either task or branch (for
// taskless pre-PR reviews, WP-2158) of a wait and checks the actor may.
func (s *Service) shipWaitTargetFor(ctx context.Context, actor *Actor, cliID, machine, taskKey, branch string) (session, task int64, br string, err error) {
	if actor == nil || actor.User == nil || actor.User.ID == 0 {
		return 0, 0, "", ErrUnauthorized
	}
	session = s.SessionForHeader(ctx, actor.ID(), cliID, machine)
	if session == 0 {
		return 0, 0, "", notFound("session")
	}
	if _, err := s.sessionByID(ctx, s.db.R, actor, session); err != nil {
		return 0, 0, "", err
	}
	if strings.TrimSpace(taskKey) != "" {
		i, _, err := s.getIssueFor(ctx, s.db.R, actor, taskKey, RoleViewer, false)
		if err != nil {
			return 0, 0, "", err
		}
		return session, i.ID, "", nil
	}
	if br = strings.TrimSpace(branch); br != "" {
		return session, 0, br, nil
	}
	return 0, 0, "", notFound("issue")
}

// AwaitShipNews holds a wp ship that was held for its task's review round
// (up to wait, at most prWaitMax) until the round has something for the
// agent: its audit or check news (delivered once the client acks it:
// AckShipNews), the pull request Waypoint shipped, or the round's end. Neither in time: waiting.
func (s *Service) AwaitShipNews(ctx context.Context, actor *Actor, cliID, machine, taskKey string, wait time.Duration) (*ShipNews, error) {
	return s.AwaitShipNewsFor(ctx, actor, cliID, machine, taskKey, "", wait)
}

// AwaitShipNewsFor is AwaitShipNews with an optional branch fallback for
// taskless review rounds (WP-2158).
func (s *Service) AwaitShipNewsFor(ctx context.Context, actor *Actor, cliID, machine, taskKey, branch string, wait time.Duration) (*ShipNews, error) {
	session, task, br, err := s.shipWaitTargetFor(ctx, actor, cliID, machine, taskKey, branch)
	if err != nil {
		return nil, err
	}
	wait = min(max(wait, 0), shipNewsMax)
	end := s.openWaitKey(session, waitKey(task, br), 0)
	linger := true
	defer func() { end(linger) }()
	ch := s.stopWaits.addShip(session)
	defer s.stopWaits.removeShip(session, ch)
	s.wakeShipWaitingStep(ctx, session, task, br)
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	recheck := time.NewTicker(shipNewsRecheck)
	defer recheck.Stop()
	for {
		if got, err := s.shipNewsNowFor(ctx, session, task, br); err != nil || got != nil {
			if ctx.Err() != nil || (err == nil && (got.Outcome == ShipNewsPull || got.Outcome == ShipNewsEnded)) {
				linger = false
			}
			s.logShipNews(ctx, session, task, got)
			return got, err
		}
		select {
		case <-ch:
		case <-recheck.C:
		case <-deadline.C:
			s.logShipNews(ctx, session, task, &ShipNews{Outcome: ShipNewsWaiting})
			return &ShipNews{Outcome: ShipNewsWaiting}, nil
		case <-ctx.Done():
			// Caller disconnected or cancelled: release the hold immediately so
			// a prompt or stop hook can deliver findings without a 15s delay (WP-2139).
			linger = false
			s.logShipNews(ctx, session, task, &ShipNews{Outcome: ShipNewsWaiting})
			return &ShipNews{Outcome: ShipNewsWaiting}, nil
		}
	}
}

// wakeShipWaitingStep: a CLI-polled session entering AwaitShipNewsFor for its
// pending review round is blocked on that round's outcome, not in an
// interactive turn. If its autopilot step was parked in WaitPrompted before
// the wait opened (due when the prompt's idle hold ends, up to
// autopilotIdleHold away), it is made due now. Only that: the autopilot sweep
// advances it on its next pass, from a fresh reading, like any due step, and
// advanceStep skips WaitPrompted for the open wait, so the findings or the
// pull request reach this call within a sweep (WP-2418). Advancing it here
// as well would race the sweep on an older reading of the step. The update
// names the round and the reason it read, so a step that was stopped, moved
// on or advanced since is left as it is.
func (s *Service) wakeShipWaitingStep(ctx context.Context, session, task int64, branch string) {
	st, err := scanStep(s.db.R.QueryRowContext(ctx, `SELECT `+stepCols+` FROM autopilot_steps
		WHERE session_id = ? AND state IN (?, ?) AND reason = ? AND review_id IS NOT NULL`,
		session, StepDue, StepWaiting, WaitPrompted))
	if err != nil {
		return
	}
	now := s.nowMS()
	if st.dueAt <= now {
		return
	}
	r, err := roundByID(ctx, s.db.R, st.reviewID.Int64)
	if err != nil || r == nil || r.state != RoundPending || waitKey(r.issueID, r.branch) != waitKey(task, branch) {
		return
	}
	x, err := scanSession(s.db.R.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, session), now)
	if err != nil || !s.cliShipWaiting(x, r) {
		return
	}
	n, err := s.writeRows(ctx, `UPDATE autopilot_steps SET due_at = ?, updated_at = ?
		WHERE id = ? AND review_id = ? AND state IN (?, ?) AND reason = ? AND due_at > ?`,
		now, now, st.id, r.id, StepDue, StepWaiting, WaitPrompted, now)
	if err != nil {
		if readFault(err) && !missingOrDenied(err) {
			s.log.WarnContext(ctx, "autopilot: make a ship-waiting step due", "step", st.id, "err", err)
		}
		return
	}
	if n > 0 {
		s.log.InfoContext(ctx, "autopilot: WaitPrompted step made due for ship wait", "step", st.id, "round", r.id, "session", session)
	}
}

// shipNewsNow is the answer if there is one: the round's news first (read,
// not taken: AckShipNews delivers it once the client has it), then what the
// round's state says.
func (s *Service) shipNewsNow(ctx context.Context, session, task int64) (*ShipNews, error) {
	return s.shipNewsNowFor(ctx, session, task, "")
}

func (s *Service) shipNewsNowFor(ctx context.Context, session, task int64, branch string) (*ShipNews, error) {
	s.shipClaimMu.Lock()
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+messageCols+` FROM session_messages m LEFT JOIN users u ON u.id = m.created_by
		WHERE m.session_id = ? AND m.state = 'queued' AND `+shipReviewNewsSQL+` ORDER BY m.id`, session)
	if err != nil {
		s.shipClaimMu.Unlock()
		return nil, err
	}
	var mine []*SessionMessage
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			rows.Close()
			s.shipClaimMu.Unlock()
			return nil, err
		}
		mine = append(mine, m)
	}
	rows.Close()
	s.shipClaimMu.Unlock()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var found []*SessionMessage
	var ids []int64
	for _, m := range mine {
		if strings.HasPrefix(m.stepKey, "review:") || strings.HasPrefix(m.stepKey, "check:") {
			ended, err := roundNewsEnded(ctx, s.db.R, m.stepKey)
			if err != nil {
				return nil, err
			}
			if ended {
				continue
			}
		}
		if task != 0 {
			if n, bound := messageTask(ctx, s.db.R, m.stepKey); bound && n == task {
				found = append(found, m)
				ids = append(ids, m.ID)
			}
		} else if branch != "" {
			if br, bound := messageBranch(ctx, s.db.R, m.stepKey); bound && br == branch {
				found = append(found, m)
				ids = append(ids, m.ID)
			}
		}
	}
	if len(found) > 0 {
		return &ShipNews{Outcome: ShipNewsFindings, Text: MessagesText(found), IDs: ids}, nil
	}
	var r *roundRow
	if task != 0 {
		r, err = reviewRound(ctx, s.db.R, session, task)
	} else if branch != "" {
		r, err = reviewRoundBranch(ctx, s.db.R, session, branch)
	}
	if err != nil {
		return nil, err
	}
	if r == nil {
		return &ShipNews{Outcome: ShipNewsNone}, nil
	}
	bp := roundBeforePR(ctx, s.db.R, r.id)
	if bp == nil {
		return &ShipNews{Outcome: ShipNewsNone}, nil
	}
	what := "this task"
	if task == 0 {
		what = "this branch"
	}
	if bp.ShipDone {
		p, err := s.branchPull(ctx, bp)
		switch {
		case err != nil:
			return nil, err
		case p != nil:
			if p.live() {
				return &ShipNews{Outcome: ShipNewsPull, Pull: p, Text: fmt.Sprintf("The review ended and Waypoint shipped the pull request: PR %d (%s): %s", p.Number, p.State, p.URL)}, nil
			}
			text := fmt.Sprintf("Waypoint's review round for %s is over, and its pull request, PR %d, is %s: %s Nothing more is waiting on you here.", what, p.Number, p.State, p.URL)
			if p.State != "merged" {
				p = nil // closed without merging: the agent's to read
			}
			return &ShipNews{Outcome: ShipNewsEnded, Pull: p, Text: text}, nil
		default:
			return &ShipNews{Outcome: ShipNewsEnded, Text: fmt.Sprintf("Waypoint's review round for %s is over and it shipped the round, but no pull request from %s in %s is recorded. Nothing more is waiting on you here.", what, bp.Branch, bp.Repo)}, nil
		}
	}
	in, err := s.roundInOf(ctx, r.id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return &ShipNews{Outcome: ShipNewsNone}, nil
		}
		return nil, err
	}
	// The client ends the agent's turn on a Pull, so only a round whose branch
	// has a live pull request carries one: a merged or closed one may be an
	// earlier round's on a reused branch, and a ship Waypoint stopped
	// (bp.ShipStop) is the agent's to read. The text names it either way. A
	// pull request that can't be read leaves the news without one, so the
	// turn doesn't end on it, rather than failing the wait.
	ended := func(why string) (*ShipNews, error) {
		p, err := s.branchPull(ctx, bp)
		if err != nil {
			s.log.WarnContext(ctx, "ship news: reading the round's pull request", "round", r.id, "err", err)
			p = nil
		}
		line := ""
		if p != nil {
			line = fmt.Sprintf(" PR %d (%s): %s", p.Number, p.State, p.URL)
		}
		if bp.ShipStop != "" || (p != nil && !p.live()) {
			p = nil
		}
		return &ShipNews{Outcome: ShipNewsEnded, Pull: p, Text: fmt.Sprintf("Waypoint's review round for %s is over (%s)%s.%s Nothing more is waiting on you here.", what, in.State, colonIf(why), line)}, nil
	}
	if bp.ShipStop != "" {
		return ended(bp.ShipStop)
	}
	switch out := decideRound(in); {
	case out.Do == doSettle || out.Do == doHold:
		return ended(out.Why)
	case out.Do == doNothing && out.Settled == takenWhy:
		s.noteTaken(ctx, r.id)
		return &ShipNews{Outcome: ShipNewsEnded, Text: s.takenText(ctx, r)}, nil
	case out.Do == doNothing:
		return ended(out.Settled)
	case out.Do == doEnd && out.Told != "":
		return ended(out.Told)
	}
	return nil, nil
}

// live: the pull request is neither merged nor closed.
func (p *ShipPull) live() bool { return p.State == "open" || p.State == "draft" }

// branchPull is the newest pull request recorded for the round's branch (of
// its own repo, not a fork's); nil when there is none.
func (s *Service) branchPull(ctx context.Context, bp *beforePR) (*ShipPull, error) {
	p := &ShipPull{Repo: bp.Repo}
	err := s.db.R.QueryRowContext(ctx, `SELECT number, url, state FROM pull_requests WHERE repo = ? COLLATE NOCASE AND head_ref = ? AND (head_repo = '' OR head_repo = repo COLLATE NOCASE) ORDER BY id DESC LIMIT 1`, bp.Repo, bp.Branch).
		Scan(&p.Number, &p.URL, &p.State)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

// AckShipNews says the client has printed the findings AwaitShipNews returned:
// they are delivered (via 'ship') so nothing types them again. Only what a
// ship's wait returns can be acked (the task's queued audit and check news,
// and the session's failed-check news); any other id is left as it is.
func (s *Service) AckShipNews(ctx context.Context, actor *Actor, cliID, machine, taskKey string, ids []int64) error {
	return s.AckShipNewsFor(ctx, actor, cliID, machine, taskKey, "", ids)
}

// AckShipNewsFor is AckShipNews with an optional branch fallback for taskless
// review rounds (WP-2158).
func (s *Service) AckShipNewsFor(ctx context.Context, actor *Actor, cliID, machine, taskKey, branch string, ids []int64) error {
	session, task, br, err := s.shipWaitTargetFor(ctx, actor, cliID, machine, taskKey, branch)
	if err != nil {
		return err
	}
	defer s.openShipWaitKey(session, waitKey(task, br))()
	delivered := false
	err = s.write(ctx, actor, func(t *tx) error {
		x, err := scanSession(t.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, session), s.nowMS())
		if err != nil {
			return err
		}
		now := s.nowMS()
		for _, id := range ids {
			var key string
			if t.QueryRowContext(ctx, `SELECT step_key FROM session_messages WHERE id = ? AND session_id = ? AND state = 'queued'`, id, session).Scan(&key) != nil {
				continue
			}
			if !shipNewsKey(key) {
				continue
			}
			if !strings.HasPrefix(key, "ci:") {
				// A ci: key (AwaitShipChecks) is bound by this session and its
				// exact step key, not by task: a pull request may link to
				// several.
				if task != 0 {
					if of, bound := messageTask(ctx, t, key); !bound || of != task {
						continue
					}
				} else if b, bound := messageBranch(ctx, t, key); !bound || b != br {
					continue
				}
			}
			res, err := t.ExecContext(ctx, `UPDATE session_messages SET state = 'delivered', via = 'ship', delivered_at = ?, batch_until = NULL WHERE id = ? AND session_id = ? AND state = 'queued'`, now, id, session)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
			delivered = true
			s.log.InfoContext(ctx, "session message delivered to a waiting ship", "message", id, "session", session, "step_key", key)
			t.emit(sessionEvent(EvSessionMessage, x, map[string]any{"message": id, "via": "ship"}))
		}
		return nil
	})
	if err != nil {
		return err
	}
	if delivered {
		s.publishSession(ctx, session)
	}
	return nil
}

// shipNewsKey: the step key is news a wp ship's wait delivers (acked via
// AckShipNews, or marked delivered directly by takeMessages once unheld —
// with review: and check: also delivered on UserPromptSubmit for CLI-polled
// sessions, WP-2139): an audit's, a CLI-delivered adversarial review round's
// (WP-2021), the check of a session's marks (the review's wait), or the failed
// checks of its pull request (the checks' wait).
func shipNewsKey(key string) bool {
	return strings.HasPrefix(key, "audit:") || strings.HasPrefix(key, "check:") || strings.HasPrefix(key, "review:") || strings.HasPrefix(key, "ci:")
}

func colonIf(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return ": " + strings.TrimSpace(s)
}
