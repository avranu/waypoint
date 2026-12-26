package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Watch kinds.
const (
	WatchPRMerged  = "pr-merged"
	WatchIssueDone = "issue-done"
	WatchURLOK     = "url-ok"
	WatchCmdOK     = "cmd-ok"
)

// WatchKinds in the order help lists them.
var WatchKinds = []string{WatchPRMerged, WatchIssueDone, WatchURLOK, WatchCmdOK}

const (
	maxWatches       = 5
	watchURLEvery    = 5 * time.Minute
	watchCmdEvery    = 10 * time.Minute
	watchMinURLEvery = time.Minute
	watchMinCmdEvery = 5 * time.Minute
	watchMaxEvery    = 24 * time.Hour
)

// WatchInput is a condition to close a request when it holds.
type WatchInput struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
	Every  int    `json:"every,omitempty"` // seconds between polls of url-ok and cmd-ok
}

// RequestWatch is a condition as people read it: what it watches and its
// last check.
type RequestWatch struct {
	ID          int64      `json:"id"`
	Kind        string     `json:"kind"`
	Target      string     `json:"target"`
	Summary     string     `json:"summary"`
	State       string     `json:"state"` // watching, satisfied
	Every       int        `json:"every,omitempty"`
	CheckedAt   *time.Time `json:"checked_at,omitempty"`
	Note        string     `json:"note,omitempty"` // what the last check found
	SatisfiedAt *time.Time `json:"satisfied_at,omitempty"`
}

func watchSummary(kind, target string) string {
	switch kind {
	case WatchPRMerged:
		return "closes when pull request " + target + " merges"
	case WatchIssueDone:
		return "closes when " + target + " is done"
	case WatchURLOK:
		return "closes when " + target + " answers 2xx"
	case WatchCmdOK:
		return "closes when `" + excerpt(target, 80) + "` succeeds"
	}
	return kind + " " + target
}

var prTargetRE = lazyre.New(`^(?:([\w.-]+(?:/[\w.-]+)+))?#?(\d+)$`)
var prURLRE = lazyre.New(`^/(.+?)/(?:-/)?(?:pulls?|merge_requests)/(\d+)`)

// parsePRTarget turns "owner/repo#15", "#15", "15" or a pull request's URL
// into owner/repo#15; repo is the session's repo for a bare number.
func parsePRTarget(target, repo string) (string, error) {
	target = strings.TrimSpace(target)
	if strings.Contains(target, "://") {
		u, err := url.Parse(target)
		if err != nil {
			return "", invalid("%q isn't a pull request address", target)
		}
		if m := prURLRE.FindStringSubmatch(u.Path); m != nil {
			return m[1] + "#" + m[2], nil
		}
		return "", invalid("%q isn't a pull request address", target)
	}
	m := prTargetRE.FindStringSubmatch(target)
	if m == nil {
		return "", invalid("a pull request is owner/repo#15, #15 or its URL, not %q", target)
	}
	if m[1] != "" {
		return m[1] + "#" + m[2], nil
	}
	if repo == "" {
		return "", invalid("name the repository: owner/repo#%s", m[2])
	}
	return repo + "#" + m[2], nil
}

// checkWatch validates a condition and resolves what it points at. sess is
// the request's session (nil for a personal request).
func (s *Service) checkWatch(ctx context.Context, t *tx, actor *Actor, sess *AgentSession, in WatchInput) (*watchRow, error) {
	w := &watchRow{kind: strings.ToLower(strings.TrimSpace(in.Kind)), target: strings.TrimSpace(in.Target)}
	if w.target == "" {
		return nil, invalid("a condition needs a target: %s=…", w.kind)
	}
	if len(w.target) > 2000 {
		return nil, invalid("a condition's target can be at most 2000 characters")
	}
	every := time.Duration(in.Every) * time.Second
	switch w.kind {
	case WatchPRMerged:
		repo := ""
		if sess != nil {
			repo = sess.Repo
		}
		target, err := parsePRTarget(w.target, repo)
		if err != nil {
			return nil, err
		}
		w.target = target
	case WatchIssueDone:
		i, _, err := s.getIssueFor(ctx, t, actor, w.target, RoleViewer, false)
		if err != nil {
			return nil, err
		}
		w.target, w.refID = i.Key, i.ID
	case WatchURLOK:
		u, err := url.Parse(w.target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			return nil, invalid("url-ok needs an http or https URL without credentials")
		}
		w.every = clampEvery(every, watchURLEvery, watchMinURLEvery)
	case WatchCmdOK:
		if actor.IsAgent() {
			return nil, invalid("a command poll runs on your person's machine, so only a person can set one; use pr-merged, issue-done or url-ok, or ask them")
		}
		if sess == nil || sess.Machine == "" || sess.Cwd == "" {
			return nil, invalid("cmd-ok runs on the machine of the request's session; this request has none")
		}
		dir, err := s.commandDir(ctx, actor.ID(), sess.Machine, sess.Cwd, sess.Repo)
		if errors.Is(err, ErrNoRunner) {
			return nil, invalid("%s", noRunnerMessage(sess.Machine, false))
		} else if err != nil {
			return nil, err
		}
		w.every = clampEvery(every, watchCmdEvery, watchMinCmdEvery)
		w.machine, w.dir, w.runBy = sess.Machine, dir, actor.ID()
	default:
		return nil, invalid("a condition is one of %s", strings.Join(WatchKinds, ", "))
	}
	return w, nil
}

func clampEvery(d, def, lo time.Duration) int {
	if d == 0 {
		d = def
	}
	return int(min(max(d, lo), watchMaxEvery) / time.Second)
}

type watchRow struct {
	id, requestID, refID, runBy, jobID int64
	kind, target, machine, dir         string
	every                              int
	nextAt                             int64
}

func (s *Service) insertWatch(ctx context.Context, t *tx, requestID int64, w *watchRow, at int64) error {
	var runBy any
	if w.runBy != 0 {
		runBy = w.runBy
	}
	_, err := t.ExecContext(ctx, `INSERT INTO request_watches(request_id, kind, target, ref_id, every_sec, machine, dir, run_by, next_at, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		requestID, w.kind, w.target, w.refID, w.every, w.machine, w.dir, runBy, at, at)
	return err
}

// AddRequestWatch adds a condition to an open request: its owner (the agent
// that filed it) or someone who may decide it.
func (s *Service) AddRequestWatch(ctx context.Context, actor *Actor, ref string, in WatchInput) (*Request, error) {
	id, err := s.resolveRequestID(ctx, s.db.R, actor, ref)
	if err != nil {
		return nil, err
	}
	err = s.write(ctx, actor, func(t *tx) error {
		r, err := s.loadRequestsTx(ctx, t, actor, id)
		if err != nil {
			return err
		}
		if r.userID != actor.ID() && !s.canDecide(ctx, actor, r, map[int64]int{}) {
			return fmt.Errorf("only %s or an editor of the project can change this: %w", userName(r.User), ErrForbidden)
		}
		if r.State != RequestOpen {
			return invalid("%s is already %s", r.Code, r.State)
		}
		var n int
		if err := t.QueryRowContext(ctx, `SELECT count(*) FROM request_watches WHERE request_id = ?`, id).Scan(&n); err != nil {
			return err
		}
		if n >= maxWatches {
			return invalid("a request can watch at most %d conditions", maxWatches)
		}
		var sess *AgentSession
		if r.sessionID.Valid {
			var err error
			if sess, err = scanSession(t.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, r.sessionID.Int64), s.nowMS()); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		w, err := s.checkWatch(ctx, t, actor, sess, in)
		if err != nil {
			return err
		}
		now := s.nowMS()
		if err := s.insertWatch(ctx, t, id, w, now); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE requests SET updated_at = ? WHERE id = ?`, now, id); err != nil {
			return err
		}
		t.emit(requestEvent(EvRequestUpdated, r.ID, r.Ref, r.Number, r.Kind, RequestOpen, r.userID, r.projectID, r.sessionID, r.Title, r.Agent))
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.nudgeRequestWatches()
	return s.GetRequest(ctx, actor, strconv.FormatInt(id, 10), 0)
}

// fillWatches adds each request's conditions.
func (s *Service) fillWatches(ctx context.Context, ids []int64, byID map[int64]*Request) error {
	// #nosec G202 -- only ? placeholders are joined in
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, request_id, kind, target, every_sec, checked_at, note, satisfied_at FROM request_watches WHERE request_id IN (`+placeholders(len(ids))+`) ORDER BY id`, int64Args(ids)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var w RequestWatch
		var rid int64
		var checked, satisfied sql.NullInt64
		if err := rows.Scan(&w.ID, &rid, &w.Kind, &w.Target, &w.Every, &checked, &w.Note, &satisfied); err != nil {
			return err
		}
		w.Summary, w.State = watchSummary(w.Kind, w.Target), "watching"
		w.CheckedAt, w.SatisfiedAt = ptrTime(checked), ptrTime(satisfied)
		if satisfied.Valid {
			w.State = "satisfied"
		}
		byID[rid].Watches = append(byID[rid].Watches, &w)
	}
	return rows.Err()
}

// Why a request was closed by Waypoint (decision "auto" or "session").
const (
	closedByWatch   = "auto"
	closedInSession = "session"
)

// autoClosed: the state a request closes in, by what it asked.
func autoClosedState(kind string) string {
	switch kind {
	case RequestPermission:
		return RequestApproved
	case RequestCommand, RequestAction:
		return RequestDone
	}
	return RequestDismissed
}

// closeRequestTx closes an open request: decided by Waypoint, with the note.
// told says the agent already knows (it ran the command itself); otherwise
// its next prompt carries the closing. It reports whether it closed.
func (s *Service) closeRequestTx(ctx context.Context, t *tx, id int64, how, note string, told bool) (bool, error) {
	return s.finishAutoCloseTx(ctx, t, id, "", how, note, told, false)
}

// closeStaleRequestTx dismisses an open request that is no longer relevant
// (PR merged/closed, issue done/cancelled, or superseded by a newer request,
// WP-2209). It always sets state = dismissed and delivered_at = now so agents
// are never woken or re-prompted, and marks stale=true on the event so
// request_decided automations and onHeldAnswered ignore silent stale closures.
func (s *Service) closeStaleRequestTx(ctx context.Context, t *tx, id int64, note string) (bool, error) {
	return s.finishAutoCloseTx(ctx, t, id, RequestDismissed, closedByWatch, note, true, true)
}

func (s *Service) finishAutoCloseTx(ctx context.Context, t *tx, id int64, forceState, how, note string, told, stale bool) (bool, error) {
	var number int
	var kind, title, agent, key string
	var user int64
	var project, session sql.NullInt64
	err := t.QueryRowContext(ctx, `SELECT r.number, r.kind, r.title, r.agent, r.user_id, r.project_id, r.session_id, coalesce(p.key, '') FROM requests r LEFT JOIN projects p ON p.id = r.project_id
		WHERE r.id = ? AND r.state = 'open'`, id).Scan(&number, &kind, &title, &agent, &user, &project, &session, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	state := forceState
	if state == "" {
		state = autoClosedState(kind)
	}
	now := s.nowMS()
	var delivered any
	if told {
		delivered = now
	}
	res, err := t.ExecContext(ctx, `UPDATE requests SET state = ?, decision = ?, note = ?, decided_at = ?, delivered_at = ?, snoozed_until = NULL, updated_at = ? WHERE id = ? AND state = 'open'`,
		state, how, note, now, delivered, now, id)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	ref := requestRef(key, number)
	e := requestEvent(EvRequestUpdated, id, ref, number, kind, state, user, project, session, title, agent)
	e.Data["decision"] = how
	e.Data["note"] = note
	entry := AuditEntry{Action: "request." + how, Category: AuditApproval, ProjectID: derefInt(ptrInt(project)), TargetType: "request", TargetID: id,
		Target: ref + " " + title, URL: "/requests/" + ref, Detail: kernel.Excerpt(note, 200), About: agent}
	if stale {
		e.Data["stale"] = true
		// Its own action, so the audit log tells stale closures (WP-2209)
		// from other watch-driven ones without parsing the note; and Waypoint
		// as the actor, so the periodic sweep (the system actor) is audited
		// at all.
		entry.Action = "request.stale"
		entry.Actor = "Waypoint"
	}
	t.emit(e)
	t.audit(entry)
	return true, nil
}

func (s *Service) closeStaleRequest(ctx context.Context, id int64, note string) bool {
	var closed bool
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		var err error
		closed, err = s.closeStaleRequestTx(ctx, t, id, note)
		return err
	})
	if err != nil {
		s.log.WarnContext(ctx, "close a stale request", "request", id, "err", err)
		return false
	}
	return closed
}

// toolDedupe identifies a tool call: a refused call's request and a later run
// of the same call have the same key.
func toolDedupe(tool string, input json.RawMessage) string {
	sum := sha256.Sum256([]byte(tool + "\x00" + canonicalJSON(input)))
	return hex.EncodeToString(sum[:8])
}

// closeRanInSession closes the session's open requests for a tool call that
// has now run there (PostToolUse): a person approves the command in the
// agent's own terminal, the agent runs it, and the request in Waypoint is
// satisfied. A permission request matches the same tool call; a command
// request matches a single command that is exactly the Bash call.
func (s *Service) closeRanInSession(ctx context.Context, t *tx, x *AgentSession, ev *HookEvent) error {
	if ev.Tool == "" || len(ev.ToolInput) == 0 {
		return nil
	}
	key := toolDedupe(ev.Tool, ev.ToolInput)
	if err := markRefusalRan(ctx, t, x.ID, key, s.nowMS()); err != nil {
		return err
	}
	var cmd string
	if ev.Tool == "Bash" {
		var in struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(ev.ToolInput, &in)
		cmd = strings.TrimSpace(in.Command)
	}
	rows, err := t.QueryContext(ctx, `SELECT r.id, r.kind, r.title FROM requests r
		WHERE r.session_id = ? AND r.state = 'open' AND ((r.kind = 'permission' AND r.dedupe_key = ?) OR (r.kind = 'command' AND ? != '')) ORDER BY r.id`, x.ID, key, cmd)
	if err != nil {
		return err
	}
	type cand struct {
		id    int64
		kind  string
		title string
	}
	var list []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.kind, &c.title); err != nil {
			rows.Close()
			return err
		}
		list = append(list, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range list {
		if c.kind == RequestCommand {
			var n int
			var only string
			if err := t.QueryRowContext(ctx, `SELECT count(*), coalesce(min(command), '') FROM request_cells WHERE request_id = ?`, c.id).Scan(&n, &only); err != nil {
				return err
			}
			if n != 1 || strings.TrimSpace(only) != cmd {
				continue
			}
		}
		if _, err := s.closeRequestTx(ctx, t, c.id, closedInSession, "Approved and run in the agent's own session.", true); err != nil {
			return err
		}
	}
	return nil
}

// bgCoalescer serializes background sweep nudges so a burst of events never
// spawns overlapping full scans: at most one run is in flight, and any nudge
// arriving while it runs collapses into a single follow-up pass.
type bgCoalescer struct {
	mu    sync.Mutex
	busy  bool
	again bool
}

func (c *bgCoalescer) trigger(spawn func(func()), fn func()) {
	c.mu.Lock()
	if c.busy {
		c.again = true
		c.mu.Unlock()
		return
	}
	c.busy = true
	c.mu.Unlock()
	spawn(func() {
		for {
			fn()
			c.mu.Lock()
			if !c.again {
				c.busy = false
				c.mu.Unlock()
				return
			}
			c.again = false
			c.mu.Unlock()
		}
	})
}

// nudgeRequestWatches checks the conditions that need no network (a pull
// request merged or closed, an issue done or cancelled, a babysit or line
// request superseded) soon, after something changed.
func (s *Service) nudgeRequestWatches() {
	s.watchSweep.trigger(s.goBG, func() {
		ctx := context.Background()
		s.checkRequestWatches(ctx, false)
		s.closeStaleRequests(ctx)
	})
}

// CheckRequestWatches is the minute sweep: every condition of an open
// request that is due, polled ones included.
func (s *Service) CheckRequestWatches(ctx context.Context) {
	s.checkRequestWatches(ctx, true)
	if n := s.closeStaleRequests(ctx); n > 0 {
		s.log.InfoContext(ctx, "closed stale requests", "count", n)
	}
}

func (s *Service) checkRequestWatches(ctx context.Context, polls bool) {
	const pageSize = 500
	now := s.nowMS()
	q := `SELECT w.id, w.request_id, w.kind, w.target, w.ref_id, w.every_sec, w.machine, w.dir, coalesce(w.run_by, 0), w.job_id, w.next_at
		FROM request_watches w JOIN requests r ON r.id = w.request_id
		WHERE w.id > ? AND w.satisfied_at IS NULL AND r.state = 'open' AND (w.kind IN ('pr-merged', 'issue-done') OR (? AND w.next_at <= ?)) ORDER BY w.id LIMIT ?`
	var after int64
	for {
		if ctx.Err() != nil {
			return
		}
		rows, err := s.db.R.QueryContext(ctx, q, after, polls, now, pageSize)
		if err != nil {
			s.log.WarnContext(ctx, "list request conditions", "err", err)
			return
		}
		var list []*watchRow
		for rows.Next() {
			w := &watchRow{}
			if err := rows.Scan(&w.id, &w.requestID, &w.kind, &w.target, &w.refID, &w.every, &w.machine, &w.dir, &w.runBy, &w.jobID, &w.nextAt); err != nil {
				rows.Close()
				s.log.WarnContext(ctx, "read a request condition", "err", err)
				return
			}
			list = append(list, w)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			s.log.WarnContext(ctx, "read request conditions", "err", err)
			return
		}
		rows.Close()
		for _, w := range list {
			after = w.id
			ok, note := s.evalWatch(ctx, w)
			if note == "" && !ok {
				continue
			}
			s.recordCheck(ctx, w, ok, note)
		}
		if len(list) < pageSize {
			return
		}
	}
}

// evalWatch checks one condition. An empty note with false: nothing to
// record yet.
func (s *Service) evalWatch(ctx context.Context, w *watchRow) (bool, string) {
	switch w.kind {
	case WatchPRMerged:
		repo, num, _ := strings.Cut(w.target, "#")
		var state string
		err := s.db.R.QueryRowContext(ctx, `SELECT state FROM pull_requests WHERE lower(repo) = lower(?) AND number = ? ORDER BY (state = 'merged') DESC LIMIT 1`, repo, num).Scan(&state)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return false, "Waypoint has not seen " + w.target + " yet."
		case err != nil:
			return false, "could not read the pull request: " + err.Error()
		case state == "merged":
			return true, "Pull request " + w.target + " merged."
		case state == "closed":
			return false, w.target + " is closed without merging; still watching."
		}
		return false, w.target + " is " + state + "."
	case WatchIssueDone:
		var name, cat string
		err := s.db.R.QueryRowContext(ctx, `SELECT st.name, st.category FROM issues i JOIN statuses st ON st.id = i.status_id WHERE i.id = ?`, w.refID).Scan(&name, &cat)
		switch {
		case err != nil:
			return false, "could not read " + w.target + "."
		case cat == "done" || cat == "canceled":
			return true, w.target + " is " + name + "."
		}
		return false, w.target + " is " + name + "."
	case WatchURLOK:
		code, _, _, err := s.envGet(ctx, w.target)
		switch {
		case err != nil && code == 0:
			return false, "no answer: " + envErrText(err)
		case code >= 200 && code < 300:
			return true, fmt.Sprintf("%s answered %d.", w.target, code)
		}
		return false, fmt.Sprintf("%s answered %d.", w.target, code)
	case WatchCmdOK:
		return s.pollCommand(ctx, w)
	}
	return false, "unknown condition " + w.kind
}

// pollCommand starts the command on the person's runner; the job's end
// decides (watchJobFinished).
func (s *Service) pollCommand(ctx context.Context, w *watchRow) (bool, string) {
	if w.jobID != 0 {
		var state string
		if err := s.db.R.QueryRowContext(ctx, `SELECT state FROM runner_jobs WHERE id = ?`, w.jobID).Scan(&state); err == nil && (state == "queued" || state == "running" || state == "claimed") {
			return false, ""
		}
	}
	raw, _ := json.Marshal(CommandJob{Command: w.target, Dir: w.dir})
	job, err := enqueueRunnerJob(ctx, s, &Actor{User: &User{ID: w.runBy}}, RunnerJobInput{Kind: JobCommand, OwnerID: w.runBy, Label: w.machine, Input: raw,
		Source: "request_watch", SourceID: w.id, Timeout: 120})
	if err != nil {
		return false, "could not start the check: " + err.Error()
	}
	_, _ = s.db.W.ExecContext(ctx, `UPDATE request_watches SET job_id = ?, next_at = ? WHERE id = ?`, job.ID, s.nowMS()+int64(max(w.every, 60))*1000, w.id)
	return false, ""
}

// watchJobFinished records a command poll's result.
func (s *Service) watchJobFinished(ctx context.Context, e *Event) {
	if src, _ := e.Data["source"].(string); src != "request_watch" {
		return
	}
	id := dataInt(e, "source_id")
	jobID := dataInt(e, "job")
	state, _ := e.Data["state"].(string)
	var w watchRow
	if err := s.db.R.QueryRowContext(ctx, `SELECT id, request_id, every_sec FROM request_watches WHERE id = ? AND satisfied_at IS NULL`, id).Scan(&w.id, &w.requestID, &w.every); err != nil {
		return
	}
	job := &RunnerJob{ID: jobID, State: state}
	if lookupRunnerJob != nil && jobID != 0 {
		if j, err := lookupRunnerJob(ctx, s, jobID); err == nil && j != nil {
			job = j
		}
	}
	if _, ok := e.Data["exit_code"]; ok && job.ExitCode == nil {
		c := int(dataInt(e, "exit_code"))
		job.ExitCode = &c
	}
	switch {
	case job.ExitCode != nil && *job.ExitCode == 0:
		s.recordCheck(ctx, &w, true, "The command succeeded.")
	case job.ExitCode != nil:
		s.recordCheck(ctx, &w, false, fmt.Sprintf("The command exited %d.", *job.ExitCode))
	default:
		s.recordCheck(ctx, &w, false, "The command did not run: "+cmp(job.Error, state)+".")
	}
}

// recordCheck keeps the last check and, when the condition holds, closes the
// request.
func (s *Service) recordCheck(ctx context.Context, w *watchRow, ok bool, note string) {
	now := s.nowMS()
	next := now + int64(max(w.every, 60))*1000
	if _, err := s.db.W.ExecContext(ctx, `UPDATE request_watches SET checked_at = ?, note = ?, next_at = ?, job_id = 0 WHERE id = ? AND satisfied_at IS NULL`, now, note, next, w.id); err != nil {
		s.log.WarnContext(ctx, "record a request check", "watch", w.id, "err", err)
		return
	}
	if !ok {
		return
	}
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		if _, err := t.ExecContext(ctx, `UPDATE request_watches SET satisfied_at = ? WHERE id = ?`, now, w.id); err != nil {
			return err
		}
		_, err := s.closeRequestTx(ctx, t, w.requestID, closedByWatch, "Closed automatically: "+note, false)
		return err
	})
	if err != nil {
		s.log.WarnContext(ctx, "close a request whose condition holds", "request", w.requestID, "err", err)
	}
}

// requestPRScopeSQL ensures a linked-issue PR match stays within the request's
// project when project-scoped (preventing private-project PRs from leaking
// into shared-project request notes/audit logs), and within projects visible to
// the request's owner (on a single unambiguous forge) for personal me requests.
// Spliced into queries that alias requests as r and pull_requests as pr.
const requestPRScopeSQL = `(
		(r.project_id IS NOT NULL AND EXISTS (
			SELECT 1 FROM project_repos rr
			WHERE rr.project_id = r.project_id
			  AND rr.forge_id = pr.forge_id
			  AND rr.repo = pr.repo COLLATE NOCASE
		))
		OR (
			r.project_id IS NULL
			AND EXISTS (
				SELECT 1 FROM project_repos vr
				WHERE vr.forge_id = pr.forge_id
				  AND vr.repo = pr.repo COLLATE NOCASE
				  AND (EXISTS (SELECT 1 FROM users u WHERE u.id = r.user_id AND u.is_admin = 1)
				       OR EXISTS (SELECT 1 FROM project_members pm WHERE pm.project_id = vr.project_id AND pm.user_id = r.user_id))
			)
			AND NOT EXISTS (
				SELECT 1 FROM project_repos orr
				WHERE orr.repo = pr.repo COLLATE NOCASE AND orr.forge_id != pr.forge_id
			)
			AND NOT EXISTS (
				SELECT 1 FROM pull_requests ofp
				WHERE ofp.repo = pr.repo COLLATE NOCASE AND ofp.forge_id != pr.forge_id
			)
		)
	)`

// sessionBranchForgeMatchSQL ensures a session-branch PR match stays on the
// request's project when project-scoped (so private-project PRs never leak
// into shared-project notes/MootProof/audit logs), and on a forge/project
// visible to the request's owner for personal me requests. It is spliced into
// queries that alias requests as r, agent_sessions as x and pull_requests as pr.
const sessionBranchForgeMatchSQL = `(
		(r.project_id IS NOT NULL AND EXISTS (
			SELECT 1 FROM project_repos rr
			WHERE rr.project_id = r.project_id
			  AND rr.forge_id = pr.forge_id
			  AND rr.repo = pr.repo COLLATE NOCASE
		))
		OR (
			r.project_id IS NULL
			AND EXISTS (
				SELECT 1 FROM project_repos vr
				WHERE vr.forge_id = pr.forge_id
				  AND vr.repo = pr.repo COLLATE NOCASE
				  AND (EXISTS (SELECT 1 FROM users u WHERE u.id = r.user_id AND u.is_admin = 1)
				       OR EXISTS (SELECT 1 FROM project_members pm WHERE pm.project_id = vr.project_id AND pm.user_id = r.user_id))
			)
			AND (
				(x.project_id IS NOT NULL AND EXISTS (
					SELECT 1 FROM project_repos rr
					WHERE rr.project_id = x.project_id
					  AND rr.forge_id = pr.forge_id
					  AND rr.repo = pr.repo COLLATE NOCASE
				))
				OR (
					(x.project_id IS NULL OR NOT EXISTS (
						SELECT 1 FROM project_repos rr
						WHERE rr.project_id = x.project_id
						  AND rr.repo = pr.repo COLLATE NOCASE
					))
					AND NOT EXISTS (
						SELECT 1 FROM project_repos orr
						WHERE orr.repo = pr.repo COLLATE NOCASE AND orr.forge_id != pr.forge_id
					)
					AND NOT EXISTS (
						SELECT 1 FROM pull_requests ofp
						WHERE ofp.repo = pr.repo COLLATE NOCASE AND ofp.forge_id != pr.forge_id
					)
				)
			)
		)
	)`

// staleSweepBatch is how many candidates one stale-sweep query reads. The
// sweeps page by request id (id > cursor) until a short page, so the batch
// bounds memory per query, not how many requests a sweep reaches.
const staleSweepBatch = 200

// closeStaleMergedPRsSQL finds open requests whose pull request merged after
// they were asked: the PR linked to the request's issue, or the PR for the
// session branch the agent asked from. Parameters: cursor id, batch size.
const closeStaleMergedPRsSQL = `SELECT id, repo, number, title FROM (
		SELECT r.id, pr.repo, pr.number, r.title
		FROM requests r
		JOIN external_links l ON l.issue_id = r.issue_id AND l.kind = 'pull'
		JOIN pull_requests pr ON pr.repo = l.repo COLLATE NOCASE AND pr.number = l.number
		WHERE r.state = 'open' AND r.kind IN ('question', 'permission', 'change') AND r.issue_id IS NOT NULL
		  AND pr.state = 'merged' AND pr.merged_at IS NOT NULL AND pr.merged_at > r.created_at
		  AND pr.outside = 0
		  AND ` + requestPRScopeSQL + `
		UNION
		SELECT r.id, pr.repo, pr.number, r.title
		FROM requests r
		JOIN agent_sessions x ON x.id = r.session_id
		JOIN pull_requests pr ON pr.repo = x.repo COLLATE NOCASE AND pr.head_ref = x.branch
		WHERE r.state = 'open' AND r.kind IN ('question', 'permission', 'change') AND r.session_id IS NOT NULL
		  AND pr.state = 'merged' AND pr.merged_at IS NOT NULL AND pr.merged_at > r.created_at
		  AND x.branch != pr.base_ref
		  AND (pr.head_repo = '' OR pr.head_repo = pr.repo COLLATE NOCASE)
		  AND pr.outside = 0
		  AND ` + sessionBranchForgeMatchSQL + `
	) WHERE id > ? ORDER BY id LIMIT ?`

// closeStaleClosedBranchPRsSQL finds open requests from a session branch
// whose pull request closed unmerged after they were asked, with no other
// open PR for that branch. Parameters: cursor id, batch size.
const closeStaleClosedBranchPRsSQL = `SELECT r.id, pr.repo, pr.number, r.title
	FROM requests r
	JOIN agent_sessions x ON x.id = r.session_id
	JOIN pull_requests pr ON pr.repo = x.repo COLLATE NOCASE AND pr.head_ref = x.branch
	WHERE r.state = 'open' AND r.kind IN ('question', 'permission', 'change') AND r.session_id IS NOT NULL
	  AND x.branch != '' AND pr.state = 'closed' AND pr.closed_at IS NOT NULL AND pr.closed_at >= r.created_at
	  AND x.branch != pr.base_ref
	  AND (pr.head_repo = '' OR pr.head_repo = pr.repo COLLATE NOCASE)
	  AND pr.outside = 0
	  AND ` + sessionBranchForgeMatchSQL + `
	  AND NOT EXISTS (
	    SELECT 1 FROM pull_requests op
	    WHERE op.forge_id = pr.forge_id AND op.repo = pr.repo COLLATE NOCASE AND op.head_ref = pr.head_ref AND op.state IN ('open', 'draft')
	      AND (op.head_repo = '' OR op.head_repo = op.repo COLLATE NOCASE) AND op.outside = 0
	  )
	  AND r.id > ?
	ORDER BY r.id LIMIT ?`

// closeStaleIssuesSQL finds open requests whose issue was resolved after
// they were asked: any kind on a cancelled issue, and questions, permissions
// and changes on a done one. Parameters: cursor id, batch size.
const closeStaleIssuesSQL = `SELECT r.id, p.key || '-' || i.number, st.name, st.category, r.title
	FROM requests r
	JOIN issues i ON i.id = r.issue_id
	JOIN projects p ON p.id = i.project_id
	JOIN statuses st ON st.id = i.status_id
	WHERE r.state = 'open' AND r.issue_id IS NOT NULL
	  AND st.category IN ('done', 'canceled')
	  AND i.resolved_at IS NOT NULL AND i.resolved_at >= r.created_at
	  AND (st.category = 'canceled' OR r.kind IN ('question', 'permission', 'change'))
	  AND r.id > ?
	ORDER BY r.id LIMIT ?`

// closeStaleRequests is the periodic stale-request sweep (WP-126, WP-2209).
// It dismisses open requests whose subject has resolved since they were
// asked: the pull request for their issue or session branch merged, or the
// session branch's PR closed unmerged; their issue is done or cancelled; a
// babysit request is superseded or its babysit ended; a "Nothing is merging"
// line has no armed pull request left, or one merged since it was filed (not
// when it merely works again). On a merge or a done issue only questions,
// permissions and file changes go moot: an action or a command is something a person does
// outside the code, and a merge says nothing about whether it's done.
// Requests asked after the subject resolved are left alone: they are about
// the resolved state (say, what to do now that it merged), not stale.
func (s *Service) closeStaleRequests(ctx context.Context) int {
	n := 0
	n += s.sweepStale(ctx, "merged-PR", closeStaleMergedPRsSQL, prStaleNote("Closed automatically: pull request %s#%d merged since this was asked, so it is moot."))
	n += s.sweepStale(ctx, "closed-PR", closeStaleClosedBranchPRsSQL, prStaleNote("Closed automatically: pull request %s#%d was closed without merging, so it is moot."))
	n += s.sweepStale(ctx, "issue", closeStaleIssuesSQL, func(rows *sql.Rows) (int64, string, error) {
		var id int64
		var key, status, cat, title string
		if err := rows.Scan(&id, &key, &status, &cat, &title); err != nil {
			return id, "", err
		}
		// Prerequisite-gated and post-merge/post-deploy requests become
		// actionable when the prerequisite reaches Done rather than moot.
		if cat == "done" && isPostCompletionOrPrereqTitle(title) {
			return id, "", nil
		}
		return id, fmt.Sprintf("Closed automatically: %s is %s, so this request is no longer relevant.", key, status), nil
	})
	n += s.closeStaleSucceededCommands(ctx)
	n += s.closeStaleMootOpenRequests(ctx)
	n += s.closeStaleBabysitRequests(ctx)
	n += s.expireClearedLines(ctx)
	return n
}

// closeStaleSucceededCommands closes historical open command requests whose
// cells all already ran with state='done', exit_code=0, and exact command
// (WP-2856). Uses RequestDone + stale=true + told=true so old sessions are not
// woken while recording the command as done.
func (s *Service) closeStaleSucceededCommands(ctx context.Context) int {
	total := 0
	var cursor int64
	for {
		rows, err := s.db.R.QueryContext(ctx, `SELECT r.id FROM requests r
			WHERE r.state = 'open' AND r.kind = 'command' AND r.id > ?
			  AND EXISTS (SELECT 1 FROM request_cells c WHERE c.request_id = r.id)
			ORDER BY r.id LIMIT ?`, cursor, staleSweepBatch)
		if err != nil {
			s.log.WarnContext(ctx, "find already-succeeded command requests", "err", err)
			return total
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return total
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return total
		}
		for _, id := range ids {
			cursor = id
			ok, err := s.allCommandCellsSucceededTx(ctx, s.db.R, id)
			if err != nil || !ok {
				continue
			}
			var closed bool
			err = s.write(ctx, SystemActor(), func(t *tx) error {
				stillOK, err := s.allCommandCellsSucceededTx(ctx, t, id)
				if err != nil || !stillOK {
					return err
				}
				closed, err = s.finishAutoCloseTx(ctx, t, id, RequestDone, closedByWatch, "Closed automatically: every requested command already ran and exited 0.", true, true)
				return err
			})
			if err != nil {
				s.log.WarnContext(ctx, "close already-succeeded command request", "request", id, "err", err)
				continue
			}
			if closed {
				total++
			}
		}
		if len(ids) < staleSweepBatch {
			return total
		}
	}
}

// closeStaleMootOpenRequests sweeps open manual requests for deterministic
// mootness conditions not covered by the simple SQL joins above (WP-2856, WP-504):
//   - referenced audit findings are all decided
//   - linked or title-named issue is cancelled, superseded by a Done issue, or
//     duplicate of a resolved issue
//   - title-named PR merged/closed since asked, or pre-ship action/command on a
//     Done issue / merged PR
//   - command filed in an ephemeral runner job worktree after its asking session
//     ended with an embedded job path, no runnable checkout, or a resolved PR/issue.
func (s *Service) closeStaleMootOpenRequests(ctx context.Context) int {
	total := 0
	var cursor int64
	now := s.nowMS()
	for {
		rows, err := s.db.R.QueryContext(ctx, `SELECT r.id, r.user_id, r.project_id, r.session_id, r.issue_id, r.kind, r.title, r.agent, r.created_at
			FROM requests r
			WHERE r.state = 'open' AND r.tool_use_id = '' AND r.source != 'auto'
			  AND r.agent != '' AND lower(r.agent) NOT LIKE 'waypoint/%' AND lower(r.agent) NOT LIKE 'automation/%'
			  AND r.id > ?
			ORDER BY r.id LIMIT ?`, cursor, staleSweepBatch)
		if err != nil {
			s.log.WarnContext(ctx, "scan open requests for moot sweep", "err", err)
			return total
		}
		type row struct {
			id, userID, createdAt int64
			projectID, sessionID  sql.NullInt64
			issueID               sql.NullInt64
			kind, title, agent    string
		}
		var list []row
		for rows.Next() {
			var x row
			if err := rows.Scan(&x.id, &x.userID, &x.projectID, &x.sessionID, &x.issueID, &x.kind, &x.title, &x.agent, &x.createdAt); err != nil {
				rows.Close()
				return total
			}
			list = append(list, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return total
		}
		for _, x := range list {
			cursor = x.id
			if s.staleMootNote(ctx, s.db.R, x.id, x.userID, x.projectID, x.sessionID, x.issueID, x.kind, x.title, x.agent, x.createdAt, now) == "" {
				continue
			}
			// Re-verify inside the write transaction before closing so a finding
			// reopened, issue un-cancelled, or PR reopened concurrently never
			// causes a stale-evidence TOCTOU dismissal.
			var closed bool
			err := s.write(ctx, SystemActor(), func(t *tx) error {
				var curUserID, curCreatedAt int64
				var curProjectID, curSessionID, curIssueID sql.NullInt64
				var curKind, curTitle, curAgent, curState string
				if err := t.QueryRowContext(ctx, `SELECT user_id, project_id, session_id, issue_id, kind, title, agent, state, created_at FROM requests WHERE id = ?`, x.id).
					Scan(&curUserID, &curProjectID, &curSessionID, &curIssueID, &curKind, &curTitle, &curAgent, &curState, &curCreatedAt); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return nil
					}
					return err
				}
				if curState != RequestOpen || curAgent == "" || isServerAgent(curAgent) {
					return nil
				}
				note := s.staleMootNote(ctx, t, x.id, curUserID, curProjectID, curSessionID, curIssueID, curKind, curTitle, curAgent, curCreatedAt, s.nowMS())
				if note == "" {
					return nil
				}
				var cerr error
				closed, cerr = s.closeStaleRequestTx(ctx, t, x.id, note)
				return cerr
			})
			if err != nil {
				s.log.WarnContext(ctx, "close stale moot request", "request", x.id, "err", err)
				continue
			}
			if closed {
				total++
			}
		}
		if len(list) < staleSweepBatch {
			return total
		}
	}
}

func (s *Service) staleMootNote(ctx context.Context, q queryer, reqID, userID int64, projectID, sessionID, issueID sql.NullInt64, kind, title, agent string, createdAt, now int64) string {
	var isAdmin bool
	if err := q.QueryRowContext(ctx, `SELECT is_admin FROM users WHERE id = ?`, userID).Scan(&isAdmin); err != nil {
		return ""
	}
	// Scope all issue, relation, and PR lookups to the request's owning agent
	// (Agent != "" => HidesDrafts() == true) so private-project and draft state
	// never leaks into closing notes or triggers unauthorized auto-dismissal.
	ownerActor := &Actor{User: &User{ID: userID, IsAdmin: isAdmin}, Agent: agent}

	cells, machine, err := loadRequestCellsTx(ctx, q, reqID)
	if err != nil {
		return ""
	}
	reqStub := &Request{ID: reqID, userID: userID, projectID: projectID, sessionID: sessionID, issueID: issueID, Kind: kind, Title: title}
	sessEnded, sess, err := s.askingSessionEndedTx(ctx, q, reqStub, now)
	if err != nil {
		return ""
	}

	// 1. Audit findings explicitly targeted by an audit-marking/fixing action
	// or command are all settled (fixed/rejected) at or after the request was
	// created so forced --new follow-up requests stay open.
	if projectID.Valid && (kind == RequestAction || kind == RequestCommand) {
		if refs, actionIntent := extractAuditFindingRefs(title, cells); actionIntent && len(refs) > 0 {
			if decided, maxDecided, summary, err := s.auditFindingsDecidedTx(ctx, q, projectID.Int64, refs); err == nil && decided && maxDecided >= createdAt {
				return "Closed automatically: " + summary + ", so this request is moot."
			}
		}
	}

	// 2. Resolve linked issue (explicit issue_id or single unambiguous title key
	// within the request's project visible to ownerActor, excluding drafts).
	targetIssueID := issueID
	titleResolved := false
	if !targetIssueID.Valid && projectID.Valid {
		if iss, err := s.resolveSingleTitleIssueTx(ctx, q, ownerActor, projectID, true, title); err == nil && iss != nil {
			targetIssueID = sql.NullInt64{Int64: iss.ID, Valid: true}
			titleResolved = true
		}
	}
	if targetIssueID.Valid {
		var key, stName, stCat string
		var resolvedAt sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT p.key || '-' || i.number, st.name, st.category, i.resolved_at
			FROM issues i JOIN projects p ON p.id = i.project_id JOIN statuses st ON st.id = i.status_id
			WHERE i.id = ? AND i.draft = 0`, targetIssueID.Int64).Scan(&key, &stName, &stCat, &resolvedAt); err == nil {
			resolvedAfterAsk := resolvedAt.Valid && resolvedAt.Int64 >= createdAt
			// Cancelled issue (including historical requests with issue_id IS NULL)
			// that was cancelled after the request was filed.
			if stCat == "canceled" && resolvedAfterAsk {
				return fmt.Sprintf("Closed automatically: %s is %s, so this request is no longer relevant.", key, stName)
			}
			// Superseded by a visible non-draft Done issue, or marked duplicate
			// of a visible non-draft resolved issue (since the request was filed).
			if relKind, relKey, relStatus, found, err := s.lookupIssueSupersededOrDupTx(ctx, q, ownerActor, projectID, targetIssueID.Int64, createdAt, true); err == nil && found {
				if relKind == "duplicates" {
					return fmt.Sprintf("Closed automatically: %s duplicates %s (%s), so this request is moot.", key, relKey, relStatus)
				}
				return fmt.Sprintf("Closed automatically: %s was superseded by %s (%s), so this request is moot.", key, relKey, relStatus)
			}
			// Done issue: close pre-ship workflow actions/commands, or title-linked
			// question/permission/change requests resolved since asked (excluding
			// prerequisite-gated and post-merge/post-deploy titles).
			if stCat == "done" && resolvedAfterAsk {
				if isPreShipWorkflowRequest(kind, title, cells) || (titleResolved && !isPostCompletionOrPrereqTitle(title) && (kind == RequestQuestion || kind == RequestPermission || kind == RequestChange)) {
					return fmt.Sprintf("Closed automatically: %s is %s, so this request is no longer relevant.", key, stName)
				}
			}
		}
	}

	// 3. Title explicitly names a single PR (code-scoped or pre-ship, not a
	// post-merge rollout/backport or external ops action/command) that merged
	// or closed since the request was filed. Scope PR visibility to the
	// request's user so private-project PR state never leaks into closing notes.
	defRepo := s.defaultRepoForRequestTx(ctx, q, projectID, sessionID)
	if isCodeScopedOrPreShip(kind, title, cells) {
		if prRepo, prNum, ok := extractSingleTitlePRRef(title, defRepo); ok {
			if prState, doneAt, found, err := s.lookupSinglePRStateTx(ctx, q, ownerActor, projectID, prRepo, prNum); err == nil && found && doneAt >= createdAt {
				return fmt.Sprintf("Closed automatically: pull request %s#%d is %s since this was asked, so it is moot.", prRepo, prNum, prState)
			}
		}
	}

	// 4. Pre-ship workflow action/command whose linked issue PR or session branch PR merged.
	if isPreShipWorkflowRequest(kind, title, cells) {
		if targetIssueID.Valid {
			if prRepo, prNum, prState, found, err := s.lookupIssueTerminalPRTx(ctx, q, ownerActor, projectID, targetIssueID.Int64, createdAt); err == nil && found && prState == "merged" {
				return fmt.Sprintf("Closed automatically: pull request %s#%d merged since this was asked, so this pre-ship request is moot.", prRepo, prNum)
			}
		}
		if sess != nil && sess.Repo != "" && sess.Branch != "" {
			var prRepo string
			var prNum int
			if err := q.QueryRowContext(ctx, `SELECT pr.repo, pr.number
				FROM requests r
				JOIN agent_sessions x ON x.id = r.session_id
				JOIN pull_requests pr ON pr.repo = x.repo COLLATE NOCASE AND pr.head_ref = x.branch
				WHERE r.id = ? AND pr.state = 'merged' AND pr.merged_at IS NOT NULL AND pr.merged_at > r.created_at
				  AND x.branch != pr.base_ref
				  AND (pr.head_repo = '' OR pr.head_repo = pr.repo COLLATE NOCASE)
				  AND pr.outside = 0
				  AND `+sessionBranchForgeMatchSQL+`
				LIMIT 1`, reqID).Scan(&prRepo, &prNum); err == nil {
				return fmt.Sprintf("Closed automatically: pull request %s#%d merged since this was asked, so this pre-ship request is moot.", prRepo, prNum)
			}
		}
	}

	// 5. Ended ephemeral runner job worktree command (WP-504, WP-2856).
	if kind == RequestCommand && sessEnded && sess != nil {
		rn := s.runnerOnMachine(ctx, userID, cmp(machine, sess.Machine))
		var workDirs []string
		if rn != nil && rn.WorkDir != "" {
			workDirs = append(workDirs, rn.WorkDir)
		}
		inJobWorktree := false
		for _, c := range cells {
			if bad := findEmbeddedJobWorktree(c.Command, workDirs...); bad != "" {
				return fmt.Sprintf("Closed automatically: command targets deleted runner job worktree %s and its asking session has ended.", bad)
			}
			dir := cmp(c.Dir, sess.Cwd)
			if clean, isJob := isJobWorktree(dir, rn); isJob {
				inJobWorktree = true
				if _, derr := s.commandDirOn(ctx, userID, rn, dir, sess.Repo); derr != nil {
					return fmt.Sprintf("Closed automatically: filed in deleted runner job worktree %s with no runnable checkout after the session ended.", clean)
				}
			}
		}
		if inJobWorktree && isCodeScopedOrPreShip(kind, title, cells) {
			// Runnable code-scoped/pre-ship command from an ended ephemeral runner
			// job: close only if its branch PR merged/closed or its linked issue
			// resolved at/after the request was filed (leaving runnable post-deploy
			// / ops commands and --new follow-ups intact).
			if sess.Repo != "" && sess.Branch != "" {
				var prRepo, prState string
				var prNum int
				if err := q.QueryRowContext(ctx, `SELECT pr.repo, pr.number, pr.state
					FROM requests r
					JOIN agent_sessions x ON x.id = r.session_id
					JOIN pull_requests pr ON pr.repo = x.repo COLLATE NOCASE AND pr.head_ref = x.branch
					WHERE r.id = ? AND pr.state IN ('merged', 'closed')
					  AND COALESCE(pr.merged_at, pr.closed_at) >= r.created_at
					  AND x.branch != pr.base_ref
					  AND (pr.head_repo = '' OR pr.head_repo = pr.repo COLLATE NOCASE)
					  AND pr.outside = 0
					  AND `+sessionBranchForgeMatchSQL+`
					  AND (pr.state = 'merged' OR NOT EXISTS (
					    SELECT 1 FROM pull_requests op
					    WHERE op.forge_id = pr.forge_id AND op.repo = pr.repo COLLATE NOCASE AND op.head_ref = pr.head_ref AND op.state IN ('open', 'draft')
					      AND (op.head_repo = '' OR op.head_repo = op.repo COLLATE NOCASE) AND op.outside = 0
					  ))
					ORDER BY (pr.state = 'merged') DESC, pr.id DESC LIMIT 1`, reqID).Scan(&prRepo, &prNum, &prState); err == nil {
					return fmt.Sprintf("Closed automatically: ephemeral runner job ended and pull request %s#%d is %s.", prRepo, prNum, prState)
				}
			}
			if targetIssueID.Valid {
				var key, stName string
				if err := q.QueryRowContext(ctx, `SELECT p.key || '-' || i.number, st.name
					FROM issues i JOIN projects p ON p.id = i.project_id JOIN statuses st ON st.id = i.status_id
					WHERE i.id = ? AND i.draft = 0 AND st.category IN ('done', 'canceled')
					  AND i.resolved_at IS NOT NULL AND i.resolved_at >= ?`, targetIssueID.Int64, createdAt).Scan(&key, &stName); err == nil {
					return fmt.Sprintf("Closed automatically: ephemeral runner job ended and %s is %s.", key, stName)
				}
			}
		}
	}

	return ""
}

// prStaleNote scans a (request id, repo, number, title) row into the closing
// note, skipping prerequisite-gated and post-merge/post-deploy requests which
// become actionable (not moot) when the PR finishes.
func prStaleNote(noteFmt string) func(*sql.Rows) (int64, string, error) {
	return func(rows *sql.Rows) (int64, string, error) {
		var id int64
		var repo, title string
		var number int
		err := rows.Scan(&id, &repo, &number, &title)
		if err != nil {
			return id, "", err
		}
		if isPostCompletionOrPrereqTitle(title) {
			return id, "", nil
		}
		return id, fmt.Sprintf(noteFmt, repo, number), nil
	}
}

// sweepStale pages through query (parameters: cursor id, batch size; its
// first column is the request id, ascending) and closes each request it
// finds as stale with the note scan builds. Paging by id, not re-reading the
// first batch, means a request that fails to close never hides those after
// it. It returns how many it closed.
func (s *Service) sweepStale(ctx context.Context, what, query string, scan func(*sql.Rows) (int64, string, error)) int {
	type stale struct {
		id   int64
		note string
	}
	total := 0
	var cursor int64
	for {
		rows, err := s.db.R.QueryContext(ctx, query, cursor, staleSweepBatch)
		if err != nil {
			s.log.WarnContext(ctx, "find stale requests", "sweep", what, "err", err)
			return total
		}
		var list []stale
		for rows.Next() {
			id, note, err := scan(rows)
			if err != nil {
				rows.Close()
				s.log.WarnContext(ctx, "read stale requests", "sweep", what, "err", err)
				return total
			}
			list = append(list, stale{id, note})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			s.log.WarnContext(ctx, "read stale requests", "sweep", what, "err", err)
			return total
		}
		for _, x := range list {
			cursor = x.id
			if x.note == "" {
				continue
			}
			if s.closeStaleRequest(ctx, x.id, x.note) {
				total++
			}
		}
		if len(list) < staleSweepBatch {
			return total
		}
	}
}
