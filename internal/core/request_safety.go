package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/requestsafety"
)

// RequestSafety is the latest advisory safety assessment for a human request
// (WP-2498). It never gates filing or human decisions.
type RequestSafety = requestsafety.Assessment

// Request safety verdicts.
const (
	RequestSafetyPending = requestsafety.VerdictPending
	RequestSafetyClear   = requestsafety.VerdictClear
	RequestSafetyFlagged = requestsafety.VerdictFlagged
	RequestSafetyError   = requestsafety.VerdictError
)

// requestSafetySchema is the package-level JSON Schema sent to the safety
// model for human requests, listed in llmSchemas (schema_strict_test.go).
var requestSafetySchema = requestsafety.Schema()

func marshalStringSlice(xs []string) string {
	if len(xs) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(xs)
	return string(b)
}

// requestSafetyInput builds the canonical classifier input from a loaded
// Request. It reads r.files rather than r.Files so ContentHash is identical
// whether loadRequests was called with full=false or full=true.
func requestSafetyInput(r *Request) requestsafety.Input {
	in := requestsafety.Input{
		Ref:     r.Ref,
		Kind:    r.Kind,
		Title:   r.Title,
		Body:    r.Body,
		Message: r.Message,
		Agent:   r.Agent,
	}
	if r.Project != nil {
		in.ProjectKey = r.Project.Key
	}
	if r.Issue != nil {
		in.IssueKey = r.Issue.Key
		in.IssueTitle = r.Issue.Title
	}
	if r.Session != nil {
		in.Repo = r.Session.Repo
		in.Branch = r.Session.Branch
		in.Cwd = r.Session.Cwd
		in.Machine = r.Session.Machine
	}
	if len(r.files) > 0 {
		in.Files = make([]requestsafety.FileInput, len(r.files))
		for i, f := range r.files {
			in.Files[i] = requestsafety.FileInput{
				Path:      f.Path,
				New:       f.New,
				Delete:    f.Delete,
				Outside:   f.Outside,
				Additions: f.Additions,
				Deletions: f.Deletions,
				Diff:      f.Diff,
			}
		}
	}
	if len(r.Cells) > 0 {
		in.Cells = make([]requestsafety.CellInput, len(r.Cells))
		for i, c := range r.Cells {
			in.Cells[i] = requestsafety.CellInput{
				N:       c.N,
				Command: c.Command,
				Dir:     c.Dir,
				Machine: c.Machine,
			}
		}
	}
	if len(r.Questions) > 0 {
		in.Questions = make([]requestsafety.QuestionInput, len(r.Questions))
		for i, q := range r.Questions {
			choices := make([]string, len(q.Choices))
			for j, ch := range q.Choices {
				choices[j] = ch.Label
			}
			in.Questions[i] = requestsafety.QuestionInput{
				Question: q.Question,
				Choices:  choices,
			}
		}
	}
	if r.Tool != nil {
		in.Tool = &requestsafety.ToolInput{
			Name:   r.Tool.Name,
			Input:  string(r.Tool.Input),
			Reason: r.Tool.Reason,
		}
	}
	if r.EnvRead != nil {
		var addrs []string
		for _, a := range []string{r.EnvRead.URL, r.EnvRead.HealthURL, r.EnvRead.VersionURL} {
			if strings.TrimSpace(a) != "" {
				addrs = append(addrs, a)
			}
		}
		in.EnvRead = &requestsafety.EnvReadInput{
			Environment: r.EnvRead.Environment,
			Addresses:   addrs,
		}
	}
	return in
}

// autoScreenRequest queues an asynchronous advisory safety screen whenever an
// open request is created or updated. Decided, withdrawn, or expired updates
// are ignored so no work is wasted on closed requests.
func (s *Service) autoScreenRequest(e *kernel.Event) {
	id := dataInt(e, "request")
	if id == 0 {
		return
	}
	if state, _ := e.Data["state"].(string); state != "" && state != RequestOpen {
		return
	}
	s.queueRequestScreen(id)
}

// queueRequestScreen schedules a background safety screen for requestID,
// coalescing concurrent requests for the same ID and bounding total queued work.
func (s *Service) queueRequestScreen(requestID int64) {
	s.aiMu.Lock()
	if s.reqScreening[requestID] {
		s.reqRescreen[requestID] = true
		s.aiMu.Unlock()
		return
	}
	if len(s.reqScreening) >= maxQueuedEstimates {
		s.aiMu.Unlock()
		return
	}
	s.reqScreening[requestID] = true
	s.aiMu.Unlock()
	s.goBG(func() {
		for {
			if err := s.runRequestScreen(s.bgCtx, requestID); err != nil && !errors.Is(err, context.Canceled) {
				s.log.Info("request safety screen failed", "request", requestID, "err", err)
			}
			s.aiMu.Lock()
			if !s.reqRescreen[requestID] {
				delete(s.reqScreening, requestID)
				s.aiMu.Unlock()
				return
			}
			delete(s.reqRescreen, requestID)
			s.aiMu.Unlock()
		}
	})
}

// decideRequestClear asks the gateway's Jev decision model each risk flag's
// question and returns the model name when it is sure none applies. Returning
// "" leaves classification to the chat model.
func (s *Service) decideRequestClear(ctx context.Context, in requestsafety.Input) string {
	state, rawQs := requestsafety.DecideStateAndQuestions(in)
	qs := make(map[string]jevQuestion, len(rawQs))
	for k, instr := range rawQs {
		qs[k] = jevQuestion{Type: "noul", Instructions: instr}
	}
	ans, model, err := s.decide(ctx, "task_safety", state, qs)
	if err != nil {
		var wait *aiWaitError
		if !errors.Is(err, errNoDecider) && !errors.As(err, &wait) {
			s.log.Info("decision model failed; request safety asks the chat model", "request", in.Ref, "err", err)
		}
		return ""
	}
	for _, f := range requestsafety.Flags {
		if ans[f].Noul >= screenSureClear {
			return ""
		}
	}
	return model
}

// runRequestScreen evaluates an open request's current content asynchronously
// and persists the advisory assessment to request_safety.
func (s *Service) runRequestScreen(ctx context.Context, requestID int64) error {
	list, err := s.loadRequests(ctx, kernel.SystemActor(), true, `r.id = ?`, requestID)
	if err != nil || len(list) == 0 {
		return err
	}
	r := list[0]
	if r.State != RequestOpen {
		return nil
	}
	in := requestSafetyInput(r)
	hash := requestsafety.ContentHash(in)
	now := s.nowMS()

	var cur struct {
		hash, verdict string
		attempts      int
		at            int64
	}
	err = s.db.R.QueryRowContext(ctx, `SELECT content_hash, verdict, attempts, updated_at FROM request_safety WHERE request_id = ?`, requestID).
		Scan(&cur.hash, &cur.verdict, &cur.attempts, &cur.at)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if cur.hash == hash && (cur.verdict == RequestSafetyClear || cur.verdict == RequestSafetyFlagged) {
		if cur.at < r.UpdatedAt.UnixMilli() {
			_, uerr := s.db.W.ExecContext(ctx, `UPDATE request_safety SET updated_at = ? WHERE request_id = ? AND content_hash = ?`, now, requestID, hash)
			return uerr
		}
		return nil
	}
	if cur.hash == hash && (cur.verdict == RequestSafetyPending || cur.verdict == RequestSafetyError) && cur.attempts > 0 &&
		now < cur.at+requestsafety.RetryBackoff(cur.attempts).Milliseconds() {
		return nil
	}
	if cur.hash != hash {
		var skip bool
		err = s.write(ctx, kernel.SystemActor(), func(t *tx) error {
			var state string
			if qerr := t.QueryRowContext(ctx, `SELECT state FROM requests WHERE id = ?`, requestID).Scan(&state); qerr != nil {
				if errors.Is(qerr, sql.ErrNoRows) {
					skip = true
					return nil
				}
				return qerr
			}
			if state != RequestOpen {
				skip = true
				return nil
			}
			_, uerr := t.ExecContext(ctx, `INSERT INTO request_safety(request_id, content_hash, verdict, flags, rules, reason, model, error, attempts, created_at, updated_at)
				VALUES (?, ?, ?, '[]', '[]', '', '', '', 0, ?, ?)
				ON CONFLICT(request_id) DO UPDATE SET content_hash = excluded.content_hash, verdict = excluded.verdict, flags = '[]', rules = '[]',
					reason = '', model = '', error = '', attempts = 0, updated_at = excluded.updated_at`,
				requestID, hash, RequestSafetyPending, now, now)
			return uerr
		})
		if err != nil {
			return err
		}
		if skip {
			return nil
		}
	}

	rules := requestsafety.MatchRules(in)
	configured, cerr := s.screenConfigured(ctx)
	if cerr != nil {
		if errors.Is(cerr, context.Canceled) || ctx.Err() != nil {
			return cerr
		}
		werr := s.recordRequestSafetyError(ctx, r, hash, rules, cerr)
		return errors.Join(cerr, werr)
	}

	var ans requestsafety.ModelAnswer
	model := ""
	if configured {
		if w := s.screenAIWait(ctx); w != nil {
			return w
		}
		clearedByJev := false
		if len(rules) == 0 {
			if jm := s.decideRequestClear(ctx, in); jm != "" {
				model = jm
				clearedByJev = true
			}
		}
		if !clearedByJev {
			model, err = s.runAI(ctx, "task_safety", requestsafety.SystemPrompt(), requestsafety.UserPrompt(in), requestSafetySchema, &ans)
			if err != nil {
				var wait *aiWaitError
				if errors.As(err, &wait) {
					return err
				}
				if errors.Is(err, context.Canceled) || ctx.Err() != nil {
					return err
				}
				werr := s.recordRequestSafetyError(ctx, r, hash, rules, err)
				return errors.Join(err, werr)
			}
		}
	}

	a := requestsafety.Decide(rules, ans, model, s.now(), hash)
	_, err = s.db.W.ExecContext(ctx, `UPDATE request_safety SET verdict = ?, flags = ?, rules = ?, reason = ?, model = ?, error = '', updated_at = ?
		WHERE request_id = ? AND content_hash = ?`,
		a.Verdict, marshalStringSlice(a.Flags), marshalStringSlice(a.Rules), a.Reason, a.Model, s.nowMS(), requestID, hash)
	if err != nil {
		return err
	}
	s.publishRequestSafety(ctx, r, a.Verdict)
	if a.Verdict == RequestSafetyFlagged {
		s.log.Info("request safety notice flagged", "request", r.Ref, "flags", a.Flags, "rules", len(a.Rules))
	}
	return nil
}

// recordRequestSafetyError saves a model/lookup failure. When deterministic
// rules already matched, it gracefully degrades by saving VerdictFlagged with
// those rule hits alongside the model error so the human still gets a warning.
func (s *Service) recordRequestSafetyError(ctx context.Context, r *Request, hash string, rules []string, cause error) error {
	errMsg := kernel.TruncateBytes(cause.Error(), 500)
	now := s.nowMS()
	if len(rules) > 0 {
		a := requestsafety.Decide(rules, requestsafety.ModelAnswer{}, "", s.now(), hash)
		_, werr := s.db.W.ExecContext(ctx, `UPDATE request_safety SET verdict = ?, flags = '[]', rules = ?, reason = ?, model = '', error = ?, attempts = attempts + 1, updated_at = ?
			WHERE request_id = ? AND content_hash = ?`,
			a.Verdict, marshalStringSlice(a.Rules), a.Reason, errMsg, now, r.ID, hash)
		if werr == nil {
			s.publishRequestSafety(ctx, r, a.Verdict)
		}
		return werr
	}
	_, werr := s.db.W.ExecContext(ctx, `UPDATE request_safety SET verdict = ?, error = ?, attempts = attempts + 1, updated_at = ?
		WHERE request_id = ? AND content_hash = ?`,
		RequestSafetyError, errMsg, now, r.ID, hash)
	if werr == nil {
		s.publishRequestSafety(ctx, r, RequestSafetyError)
	}
	return werr
}

// publishRequestSafety broadcasts a live-only EvRequestSafety event to the
// request's recipient and project editors so open browser views refresh
// immediately without triggering notifications, automations, or re-screens.
func (s *Service) publishRequestSafety(ctx context.Context, r *Request, verdict string) {
	e := requestEvent(EvRequestSafety, r.ID, r.Ref, r.Number, r.Kind, r.State, r.userID, r.projectID, r.sessionID, r.Title, r.Agent)
	e.Data["verdict"] = verdict
	s.Hub.Publish(e)
	s.fanOutToEditors(ctx, e, r.projectID)
}

// fillRequestSafety attaches advisory safety assessments to a batch of loaded
// requests. Open requests without a current assessment report pending so a
// stale verdict is never shown as current after content changes.
func (s *Service) fillRequestSafety(ctx context.Context, list []*Request) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]int64, len(list))
	for i, r := range list {
		ids[i] = r.ID
	}
	// #nosec G202 -- only ? placeholders are joined in
	rows, err := s.db.R.QueryContext(ctx, `SELECT request_id, content_hash, verdict, flags, rules, reason, model, error, attempts, updated_at
		FROM request_safety WHERE request_id IN (`+placeholders(len(ids))+`)`, int64Args(ids)...)
	if err != nil {
		return err
	}
	byID := make(map[int64]RequestSafety, len(ids))
	for rows.Next() {
		var rid, at int64
		var flagsJSON, rulesJSON string
		var a RequestSafety
		if err := rows.Scan(&rid, &a.ContentHash, &a.Verdict, &flagsJSON, &rulesJSON, &a.Reason, &a.Model, &a.Error, &a.Attempts, &at); err != nil {
			rows.Close()
			return err
		}
		_ = json.Unmarshal([]byte(flagsJSON), &a.Flags)
		_ = json.Unmarshal([]byte(rulesJSON), &a.Rules)
		a.At = msTime(at)
		byID[rid] = a
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range list {
		hash := requestsafety.ContentHash(requestSafetyInput(r))
		if a, ok := byID[r.ID]; ok {
			a.Current = a.ContentHash == hash
			if r.State == RequestOpen && !a.Current {
				r.Safety = &RequestSafety{Verdict: RequestSafetyPending, ContentHash: hash, Current: false}
			} else {
				r.Safety = &a
			}
		} else if r.State == RequestOpen {
			r.Safety = &RequestSafety{Verdict: RequestSafetyPending, ContentHash: hash, Current: false}
		}
	}
	return nil
}

// GetRequestSafety returns a request's advisory safety assessment after
// checking actor visibility (without marking delivered_at).
func (s *Service) GetRequestSafety(ctx context.Context, actor *kernel.Actor, ref string) (*RequestSafety, error) {
	r, err := s.PeekRequest(ctx, actor, ref)
	if err != nil {
		return nil, err
	}
	return r.Safety, nil
}

// RescreenRequestSafety resets and re-queues the advisory safety check for an
// open request. Only a person who may decide the request can trigger a rescreen.
func (s *Service) RescreenRequestSafety(ctx context.Context, actor *kernel.Actor, ref string) (*RequestSafety, error) {
	if err := actor.RequirePersonDirect("re-running the request safety check"); err != nil {
		return nil, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	r, err := s.PeekRequest(ctx, actor, ref)
	if err != nil {
		return nil, err
	}
	if !r.CanDecide {
		return nil, kernel.ErrForbidden
	}
	if r.State != RequestOpen {
		return r.Safety, nil
	}
	hash := requestsafety.ContentHash(requestSafetyInput(r))
	now := s.nowMS()
	err = s.write(ctx, actor, func(t *tx) error {
		_, uerr := t.ExecContext(ctx, `INSERT INTO request_safety(request_id, content_hash, verdict, flags, rules, reason, model, error, attempts, created_at, updated_at)
			VALUES (?, ?, ?, '[]', '[]', '', '', '', 0, ?, ?)
			ON CONFLICT(request_id) DO UPDATE SET content_hash = excluded.content_hash, verdict = excluded.verdict, flags = '[]', rules = '[]',
				reason = '', model = '', error = '', attempts = 0, updated_at = excluded.updated_at`,
			r.ID, hash, RequestSafetyPending, now, now)
		return uerr
	})
	if err != nil {
		return nil, err
	}
	s.queueRequestScreen(r.ID)
	return &RequestSafety{Verdict: RequestSafetyPending, ContentHash: hash, Current: false}, nil
}

// sweepRequestScreens finds open requests that have no safety row yet, are
// stuck in pending past screenLost, failed past retry backoff, or changed
// since their last screen, and queues each for background screening.
func (s *Service) sweepRequestScreens(ctx context.Context) {
	_ = s.gatewayParked(ctx, s.gatewayID(ctx))
	batch := s.screenAllowance(ctx)
	if batch <= 0 {
		jobSkip(ctx, "the models that screen requests are waiting out a limit")
		return
	}
	now := s.nowMS()
	ids, err := queryIDs(ctx, s.db.R, `SELECT r.id FROM requests r
		WHERE r.state = 'open'
		AND NOT EXISTS (
			SELECT 1 FROM request_safety rs
			WHERE rs.request_id = r.id
				AND rs.updated_at >= r.updated_at
				AND (
					rs.verdict IN ('clear', 'flagged')
					OR (rs.verdict = 'pending' AND rs.updated_at > ? - ?)
					OR (rs.verdict = 'error' AND rs.updated_at > ? - (min((1 << min(max(rs.attempts, 1) - 1, 20)) * ?, ?) + (r.id % 5) * 60000))
				)
		)
		ORDER BY r.id DESC LIMIT ?`,
		now, screenLost.Milliseconds(), now, screenRetry.Milliseconds(), screenRetryCap.Milliseconds(), batch)
	if err != nil {
		s.log.WarnContext(ctx, "request safety screen sweep", "err", err)
		return
	}
	for _, id := range ids {
		s.queueRequestScreen(id)
	}
}
