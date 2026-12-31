package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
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
			choices := make([]requestsafety.ChoiceInput, len(q.Choices))
			for j, ch := range q.Choices {
				choices[j] = requestsafety.ChoiceInput{
					Label:       ch.Label,
					Description: ch.Description,
				}
			}
			in.Questions[i] = requestsafety.QuestionInput{
				Header:   q.Header,
				Question: q.Question,
				Default:  q.Default,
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
	if len(r.Watches) > 0 {
		in.Watches = make([]requestsafety.WatchInput, len(r.Watches))
		for i, w := range r.Watches {
			in.Watches[i] = requestsafety.WatchInput{
				Kind:   w.Kind,
				Target: w.Target,
			}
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

const reqClearRuleCacheMax = 4096

func (s *Service) isRequestRulesClear(hash string) bool {
	if hash == "" {
		return false
	}
	s.aiMu.Lock()
	_, ok := s.reqClearRuleChecked[hash]
	s.aiMu.Unlock()
	return ok
}

func (s *Service) markRequestRulesClear(hash string) {
	if hash == "" {
		return
	}
	s.aiMu.Lock()
	if s.reqClearRuleChecked == nil || len(s.reqClearRuleChecked) >= reqClearRuleCacheMax {
		s.reqClearRuleChecked = make(map[string]struct{}, 64)
	}
	s.reqClearRuleChecked[hash] = struct{}{}
	s.aiMu.Unlock()
}

func (s *Service) requestScreenQueueFull() bool {
	s.aiMu.Lock()
	full := len(s.reqScreening) >= maxQueuedEstimates
	s.aiMu.Unlock()
	return full
}

// queueRequestScreen schedules a background safety screen for requestID,
// coalescing concurrent requests for the same ID and bounding total queued work.
// It reports whether requestID was accepted (newly queued or already in flight).
func (s *Service) queueRequestScreen(requestID int64) bool {
	return s.queueRequestScreenReserve(requestID, 0)
}

func (s *Service) queueRequestScreenReserve(requestID int64, reserve int) bool {
	s.aiMu.Lock()
	if s.reqScreening[requestID] {
		s.reqRescreen[requestID] = true
		s.aiMu.Unlock()
		return true
	}
	if len(s.reqScreening) >= maxQueuedEstimates-reserve {
		s.aiMu.Unlock()
		return false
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
	return true
}

// decideRequestClear asks the gateway's Jev decision model each risk flag's
// question and returns the model name when it is sure none applies. Returning
// "" leaves classification to the chat model. Truncated prompts never take the
// Jev fast-path so the chat model always reviews them.
func (s *Service) decideRequestClear(ctx context.Context, in requestsafety.Input) string {
	state, rawQs, truncated := requestsafety.DecideStateAndQuestions(in)
	if truncated {
		return ""
	}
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

// whileRequestOpen keeps a screen that finishes after the decision from
// replacing what the decider saw.
const whileRequestOpen = ` AND EXISTS (SELECT 1 FROM requests WHERE id = request_safety.request_id AND state = 'open')`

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
	// SystemActor().HidesDrafts() is false, so strip linked draft issues before
	// building classifier input; fail closed if the draft lookup errors.
	if r.issueID.Valid {
		var draft int
		if qerr := s.db.R.QueryRowContext(ctx, `SELECT draft FROM issues WHERE id = ?`, r.issueID.Int64).Scan(&draft); qerr != nil || draft != 0 {
			r.Issue = nil
		}
	}
	in := requestSafetyInput(r)
	hash := requestsafety.ContentHash(in)
	now := s.nowMS()

	var cur struct {
		hash, verdict, errMsg string
		attempts              int
		at                    int64
	}
	err = s.db.R.QueryRowContext(ctx, `SELECT content_hash, verdict, error, attempts, updated_at FROM request_safety WHERE request_id = ?`, requestID).
		Scan(&cur.hash, &cur.verdict, &cur.errMsg, &cur.attempts, &cur.at)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Rules run before the reuse check: a clear stored before a rule existed
	// must not stand on an open request.
	rules := requestsafety.MatchRules(in)
	if len(rules) == 0 {
		s.markRequestRulesClear(hash)
	}
	if cur.hash == hash && ((cur.verdict == RequestSafetyClear && len(rules) == 0) || (cur.verdict == RequestSafetyFlagged && cur.errMsg == "")) {
		if cur.at < r.UpdatedAt.UnixMilli() {
			_, uerr := s.db.W.ExecContext(ctx, `UPDATE request_safety SET updated_at = ? WHERE request_id = ? AND content_hash = ?`, now, requestID, hash)
			return uerr
		}
		return nil
	}
	if cur.hash == hash &&
		(cur.verdict == RequestSafetyPending || cur.verdict == RequestSafetyError || (cur.verdict == RequestSafetyFlagged && cur.errMsg != "")) &&
		cur.attempts > 0 &&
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
			_, uerr := t.ExecContext(ctx, `INSERT INTO request_safety(request_id, content_hash, verdict, flags, rules, reason, model, llm_request_id, error, attempts, truncated, created_at, updated_at)
				VALUES (?, ?, ?, '[]', '[]', '', '', '', '', 0, 0, ?, ?)
				ON CONFLICT(request_id) DO UPDATE SET content_hash = excluded.content_hash, verdict = excluded.verdict, flags = '[]', rules = '[]',
					reason = '', model = '', llm_request_id = '', error = '', attempts = 0, truncated = 0, updated_at = excluded.updated_at`,
				requestID, hash, RequestSafetyPending, now, now)
			return uerr
		})
		if err != nil {
			return err
		}
		if skip {
			return nil
		}
		cur.attempts = 0
	}

	prompt, truncated := requestsafety.UserPrompt(in)
	configured, cerr := s.screenConfigured(ctx)
	if cerr != nil {
		if errors.Is(cerr, context.Canceled) || ctx.Err() != nil {
			return cerr
		}
		_, werr := s.recordRequestSafetyError(ctx, r, hash, rules, truncated, cur.attempts, cerr)
		return errors.Join(cerr, werr)
	}

	var ans requestsafety.ModelAnswer
	model, llmRequestID := "", ""
	if configured {
		if w := s.screenAIWait(ctx); w != nil {
			if len(rules) > 0 {
				werr := s.recordRequestSafetyWait(ctx, r, hash, rules, truncated, w)
				return errors.Join(w, werr)
			}
			return w
		}
		clearedByJev := false
		if len(rules) == 0 && !truncated {
			if jm := s.decideRequestClear(ctx, in); jm != "" {
				model = jm
				clearedByJev = true
			}
		}
		if !clearedByJev {
			model, llmRequestID, err = s.runSafetyAI(ctx, "req", requestsafety.SystemPrompt(), prompt, requestSafetySchema, &ans)
			if err != nil {
				var wait *aiWaitError
				if errors.As(err, &wait) {
					if len(rules) > 0 {
						werr := s.recordRequestSafetyWait(ctx, r, hash, rules, truncated, wait)
						return errors.Join(err, werr)
					}
					return err
				}
				if errors.Is(err, context.Canceled) || ctx.Err() != nil {
					return err
				}
				updated, werr := s.recordRequestSafetyError(ctx, r, hash, rules, truncated, cur.attempts, err)
				if werr == nil && updated && llmRequestID != "" {
					errAt := s.nowMS()
					histID := s.recordSafetyHistory(ctx, safetyHistoryInput{
						SubjectType: "request",
						SubjectID:   requestID,
						SubjectRef:  r.Ref,
						ContentHash: hash,
						RequestID:   llmRequestID,
						Model:       model,
						Verdict:     RequestSafetyError,
						Rules:       rules,
						Reason:      clipRunes(err.Error(), 300),
						CreatedAt:   errAt,
					})
					s.queueSafetyFeedback(ctx, safetyFeedbackInput{
						RequestID:      llmRequestID,
						HistoryID:      histID,
						SubjectType:    "request",
						AskedAt:        errAt,
						Verified:       0,
						FalsePositives: 1,
						Source:         safetyFeedbackDeterministic,
						Detail:         "bad_output",
					})
				}
				return errors.Join(err, werr)
			}
		}
	}

	var qc requestsafety.QualityCheck
	if llmRequestID != "" {
		qc = requestsafety.AssessAnswer(in, prompt, ans)
	}

	nowTime := s.now()
	nowMS := nowTime.UnixMilli()
	a := requestsafety.Decide(rules, ans, model, nowTime, hash)
	a.Truncated = truncated
	res, err := s.db.W.ExecContext(ctx, `UPDATE request_safety SET verdict = ?, flags = ?, rules = ?, reason = ?, model = ?, llm_request_id = ?, error = '', truncated = ?, attempts = 0, updated_at = ?
		WHERE request_id = ? AND content_hash = ?`+whileRequestOpen,
		a.Verdict, marshalStringSlice(a.Flags), marshalStringSlice(a.Rules), a.Reason, a.Model, llmRequestID, boolInt(truncated), nowMS, requestID, hash)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	histID := s.recordSafetyHistory(ctx, safetyHistoryInput{
		SubjectType: "request",
		SubjectID:   requestID,
		SubjectRef:  r.Ref,
		ContentHash: hash,
		RequestID:   llmRequestID,
		Model:       a.Model,
		Verdict:     a.Verdict,
		Flags:       a.Flags,
		Rules:       a.Rules,
		Reason:      a.Reason,
		CreatedAt:   nowMS,
	})
	if llmRequestID != "" {
		s.queueDeterministicSafetyFeedback(ctx, "request", llmRequestID, histID, nowMS, qc)
	}
	s.publishRequestSafety(ctx, r, a.Verdict)
	if a.Verdict == RequestSafetyFlagged {
		s.log.Info("request safety notice flagged", "request", r.Ref, "flags", a.Flags, "rules", len(a.Rules))
	}
	return nil
}

// recordRequestSafetyWait preserves deterministic rule hits immediately during a
// gateway/quota wait without incrementing attempts, so the next sweep after the
// wait ends retries the model immediately.
func (s *Service) recordRequestSafetyWait(ctx context.Context, r *Request, hash string, rules []string, truncated bool, wait error) error {
	nowTime := s.now()
	nowMS := nowTime.UnixMilli()
	errMsg := kernel.TruncateBytes(wait.Error(), 500)
	a := requestsafety.Decide(rules, requestsafety.ModelAnswer{}, "", nowTime, hash)
	a.Truncated = truncated
	res, werr := s.db.W.ExecContext(ctx, `UPDATE request_safety SET verdict = ?, flags = '[]', rules = ?, reason = ?, model = '', llm_request_id = '', error = ?, truncated = ?, attempts = 0, updated_at = ?
		WHERE request_id = ? AND content_hash = ?`+whileRequestOpen,
		a.Verdict, marshalStringSlice(a.Rules), a.Reason, errMsg, boolInt(truncated), nowMS, r.ID, hash)
	if werr != nil {
		return werr
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.publishRequestSafety(ctx, r, a.Verdict)
	}
	return nil
}

// recordRequestSafetyError saves a model/lookup failure. When deterministic
// rules already matched, it gracefully degrades by saving VerdictFlagged with
// those rule hits alongside the model error so the human still gets a warning.
func (s *Service) recordRequestSafetyError(ctx context.Context, r *Request, hash string, rules []string, truncated bool, prevAttempts int, cause error) (bool, error) {
	nowTime := s.now()
	nowMS := nowTime.UnixMilli()
	errMsg := kernel.TruncateBytes(cause.Error(), 500)
	attempts := prevAttempts + 1
	if attempts >= 2 {
		s.log.WarnContext(ctx, "request safety screen failed", "request", r.Ref, "attempts", attempts, "err", cause)
	}
	if len(rules) > 0 {
		a := requestsafety.Decide(rules, requestsafety.ModelAnswer{}, "", nowTime, hash)
		a.Truncated = truncated
		res, werr := s.db.W.ExecContext(ctx, `UPDATE request_safety SET verdict = ?, flags = '[]', rules = ?, reason = ?, model = '', llm_request_id = '', error = ?, truncated = ?, attempts = attempts + 1, updated_at = ?
			WHERE request_id = ? AND content_hash = ?`+whileRequestOpen,
			a.Verdict, marshalStringSlice(a.Rules), a.Reason, errMsg, boolInt(truncated), nowMS, r.ID, hash)
		if werr != nil {
			return false, werr
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			s.publishRequestSafety(ctx, r, a.Verdict)
		}
		return n > 0, nil
	}
	res, werr := s.db.W.ExecContext(ctx, `UPDATE request_safety SET verdict = ?, error = ?, truncated = ?, attempts = attempts + 1, updated_at = ?
		WHERE request_id = ? AND content_hash = ?`+whileRequestOpen,
		RequestSafetyError, errMsg, boolInt(truncated), nowMS, r.ID, hash)
	if werr != nil {
		return false, werr
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		s.publishRequestSafety(ctx, r, RequestSafetyError)
	}
	return n > 0, nil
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
// stale verdict is never shown as current after content changes; closed
// requests hide pending rows. Because safety notices are strictly advisory,
// non-cancellation load errors are logged and isolated so they never block
// inbox or request views.
func (s *Service) fillRequestSafety(ctx context.Context, list []*Request) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]int64, len(list))
	for i, r := range list {
		ids[i] = r.ID
	}
	// #nosec G202 -- only ? placeholders are joined in
	rows, err := s.db.R.QueryContext(ctx, `SELECT request_id, content_hash, verdict, flags, rules, reason, model, error, attempts, truncated, updated_at
		FROM request_safety WHERE request_id IN (`+placeholders(len(ids))+`)`, int64Args(ids)...)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		s.log.WarnContext(ctx, "request safety: load batch failed; continuing without safety notices", "err", err)
		return nil
	}
	byID := make(map[int64]RequestSafety, len(ids))
	for rows.Next() {
		var rid, at int64
		var flagsJSON, rulesJSON string
		var truncated int
		var a RequestSafety
		if err := rows.Scan(&rid, &a.ContentHash, &a.Verdict, &flagsJSON, &rulesJSON, &a.Reason, &a.Model, &a.Error, &a.Attempts, &truncated, &at); err != nil {
			rows.Close()
			if ctx.Err() != nil {
				return err
			}
			s.log.WarnContext(ctx, "request safety: scan batch failed; continuing without safety notices", "err", err)
			return nil
		}
		_ = json.Unmarshal([]byte(flagsJSON), &a.Flags)
		_ = json.Unmarshal([]byte(rulesJSON), &a.Rules)
		a.Truncated = truncated != 0
		a.At = msTime(at)
		byID[rid] = a
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		if ctx.Err() != nil {
			return err
		}
		s.log.WarnContext(ctx, "request safety: iterate batch failed; continuing without safety notices", "err", err)
		return nil
	}
	for _, r := range list {
		in := requestSafetyInput(r)
		hash := requestsafety.ContentHash(in)
		if a, ok := byID[r.ID]; ok {
			a.Current = a.ContentHash == hash
			if r.State == RequestOpen && !a.Current {
				r.Safety = &RequestSafety{Verdict: RequestSafetyPending, ContentHash: hash, Current: false}
			} else if r.State != RequestOpen && a.Verdict == RequestSafetyPending {
				r.Safety = nil
			} else {
				r.Safety = &a
				// A current clear may predate a deterministic rule; decided
				// requests keep what their decider saw. Cache clean hashes so
				// hot list/inbox reads do not rescan confirmed-clean clears.
				if r.State == RequestOpen && a.Verdict == RequestSafetyClear && !s.isRequestRulesClear(hash) {
					if rules := requestsafety.MatchRules(in); len(rules) > 0 {
						upgraded := requestsafety.Decide(rules, requestsafety.ModelAnswer{}, a.Model, a.At, hash)
						upgraded.Truncated = a.Truncated
						r.Safety = &upgraded
					} else {
						s.markRequestRulesClear(hash)
					}
				}
			}
		} else if r.State == RequestOpen {
			r.Safety = &RequestSafety{Verdict: RequestSafetyPending, ContentHash: hash, Current: false}
		}
	}
	return nil
}

// freezeRequestSafetyOnDecideTx persists the read-time upgraded assessment when
// an open request with a stored clear matching current deterministic rules is
// decided before the background sweep re-screens it, so the decided view keeps
// the exact flagged notice shown to the decider. Requests decided before a rule
// existed are never touched.
func (s *Service) freezeRequestSafetyOnDecideTx(ctx context.Context, t *tx, r *Request) error {
	if r == nil || r.State != RequestOpen {
		return nil
	}
	var curHash, curVerdict, curModel string
	var curAt int64
	err := t.QueryRowContext(ctx,
		`SELECT content_hash, verdict, model, updated_at FROM request_safety WHERE request_id = ?`, r.ID,
	).Scan(&curHash, &curVerdict, &curModel, &curAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if curVerdict != RequestSafetyClear || s.isRequestRulesClear(curHash) {
		return nil
	}
	// loadRequestsTx only scans requests.payload; load cells and watches inside
	// t so ContentHash and MatchRules match fillRequestSafety's view exactly.
	snapshot := *r
	if len(snapshot.Cells) == 0 {
		crows, cerr := t.QueryContext(ctx, `SELECT n, command, dir, machine FROM request_cells WHERE request_id = ? ORDER BY n`, r.ID)
		if cerr != nil {
			return cerr
		}
		for crows.Next() {
			var c RequestCell
			if serr := crows.Scan(&c.N, &c.Command, &c.Dir, &c.Machine); serr != nil {
				crows.Close()
				return serr
			}
			snapshot.Cells = append(snapshot.Cells, &c)
		}
		crows.Close()
		if err := crows.Err(); err != nil {
			return err
		}
	}
	if len(snapshot.Watches) == 0 {
		wrows, werr := t.QueryContext(ctx, `SELECT kind, target FROM request_watches WHERE request_id = ? ORDER BY id`, r.ID)
		if werr != nil {
			return werr
		}
		for wrows.Next() {
			var w RequestWatch
			if serr := wrows.Scan(&w.Kind, &w.Target); serr != nil {
				wrows.Close()
				return serr
			}
			snapshot.Watches = append(snapshot.Watches, &w)
		}
		wrows.Close()
		if err := wrows.Err(); err != nil {
			return err
		}
	}
	in := requestSafetyInput(&snapshot)
	hash := requestsafety.ContentHash(in)
	if curHash != hash {
		return nil
	}
	rules := requestsafety.MatchRules(in)
	if len(rules) == 0 {
		s.markRequestRulesClear(hash)
		return nil
	}
	upgraded := requestsafety.Decide(rules, requestsafety.ModelAnswer{}, curModel, msTime(curAt), hash)
	_, err = t.ExecContext(ctx,
		`UPDATE request_safety SET verdict = ?, rules = ?, reason = ? WHERE request_id = ? AND content_hash = ? AND verdict = 'clear'`,
		upgraded.Verdict, marshalStringSlice(upgraded.Rules), upgraded.Reason, r.ID, hash)
	return err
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
		_, uerr := t.ExecContext(ctx, `INSERT INTO request_safety(request_id, content_hash, verdict, flags, rules, reason, model, llm_request_id, error, attempts, truncated, created_at, updated_at)
			VALUES (?, ?, ?, '[]', '[]', '', '', '', '', 0, 0, ?, ?)
			ON CONFLICT(request_id) DO UPDATE SET content_hash = excluded.content_hash, verdict = excluded.verdict, flags = '[]', rules = '[]',
				reason = '', model = '', llm_request_id = '', error = '', attempts = 0, truncated = 0, updated_at = excluded.updated_at`,
			r.ID, hash, RequestSafetyPending, now, now)
		return uerr
	})
	if err != nil {
		return nil, err
	}
	s.queueRequestScreen(r.ID)
	return &RequestSafety{Verdict: RequestSafetyPending, ContentHash: hash, Current: false}, nil
}

// requestSafetyQueue reports the open human requests that still lack a
// completed (clear or error-free flagged) safety screen alongside in-flight
// screens running in this process.
func (s *Service) requestSafetyQueue(ctx context.Context) (QueueDepth, error) {
	d := QueueDepth{Name: "request safety screens"}
	ids, err := queryIDs(ctx, s.db.R, `SELECT r.id FROM requests r
		WHERE r.state = 'open'
		AND NOT EXISTS (
			SELECT 1 FROM request_safety rs
			WHERE rs.request_id = r.id
				AND rs.updated_at >= r.updated_at
				AND (rs.verdict = 'clear' OR (rs.verdict = 'flagged' AND rs.error = ''))
		)`)
	if err != nil {
		return d, err
	}
	s.aiMu.Lock()
	defer s.aiMu.Unlock()
	d.Running = len(s.reqScreening)
	for _, id := range ids {
		if !s.reqScreening[id] {
			d.Waiting++
		}
	}
	return d, nil
}

// sweepRequestScreens finds open requests that have no safety row yet, are
// stuck in pending past screenLost, degraded during a gateway wait, failed
// past retry backoff, or changed since their last screen, and queues each for
// background screening.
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
					rs.verdict = 'clear'
					OR (rs.verdict = 'flagged' AND rs.error = '')
					OR (rs.verdict = 'pending' AND rs.updated_at > ? - ?)
					OR ((rs.verdict = 'error' OR (rs.verdict = 'flagged' AND rs.error != '' AND rs.attempts > 0))
						AND rs.updated_at > ? - (min((1 << min(max(rs.attempts, 1) - 1, 20)) * ?, ?) + (r.id % 5) * 60000))
				)
		)
		ORDER BY r.id DESC LIMIT ?`,
		now, screenLost.Milliseconds(), now, requestsafety.RetryBase.Milliseconds(), requestsafety.RetryCap.Milliseconds(), batch)
	if err != nil {
		s.log.WarnContext(ctx, "request safety screen sweep", "err", err)
		return
	}
	var queued, held []int64
	for _, id := range ids {
		// Reserve one queue slot so a near-full queue cannot starve stale-clear
		// rechecks behind ordinary requests.
		if s.queueRequestScreenReserve(id, 1) {
			queued = append(queued, id)
		} else {
			held = append(held, id)
		}
	}
	// Stale clears get at least one slot, so a steady full batch of unscreened
	// requests cannot starve them.
	if s.sweepStaleRequestClears(ctx, max(batch-len(queued), 1), queued) == 0 {
		for _, id := range held {
			if !s.queueRequestScreen(id) {
				break
			}
		}
	}
}

// sweepRequestClearScan is how many stored clears the sweep fetches per page,
// and sweepRequestClearMaxLoad caps how many uncached clears one tick loads.
var (
	sweepRequestClearScan    = 100
	sweepRequestClearMaxLoad = 500
)

// sweepStaleRequestClears queues up to limit open requests stored as clear that
// a deterministic rule now matches, so the stored verdict catches up with rules
// added after the screen. Confirmed-clean content hashes are cached per binary
// lifetime so steady-state ticks load zero request payloads. It returns how
// many stale clears were queued.
func (s *Service) sweepStaleRequestClears(ctx context.Context, limit int, queued []int64) int {
	if limit <= 0 || s.requestScreenQueueFull() {
		return 0
	}
	before := int64(math.MaxInt64)
	loaded := 0
	accepted := 0
	for limit > 0 && loaded < sweepRequestClearMaxLoad {
		rows, err := s.db.R.QueryContext(ctx, `SELECT r.id, rs.content_hash FROM requests r
			JOIN request_safety rs ON rs.request_id = r.id
			WHERE r.state = 'open' AND rs.verdict = 'clear' AND r.id < ?
			ORDER BY r.id DESC LIMIT ?`, before, sweepRequestClearScan)
		if err != nil {
			s.log.WarnContext(ctx, "request safety clear re-check", "err", err)
			return accepted
		}
		var pageCount int
		var need []int64
		for rows.Next() {
			var id int64
			var hash string
			if serr := rows.Scan(&id, &hash); serr != nil {
				rows.Close()
				s.log.WarnContext(ctx, "request safety clear re-check", "err", serr)
				return accepted
			}
			pageCount++
			before = id
			if !slices.Contains(queued, id) && !s.isRequestRulesClear(hash) {
				need = append(need, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.log.WarnContext(ctx, "request safety clear re-check", "err", err)
			return accepted
		}
		if pageCount == 0 {
			return accepted
		}
		if len(need) == 0 {
			continue
		}
		if remain := sweepRequestClearMaxLoad - loaded; len(need) > remain {
			need = need[:remain]
		}
		loaded += len(need)
		list, err := s.loadRequests(ctx, kernel.SystemActor(), false, `r.id IN (`+placeholders(len(need))+`)`, int64Args(need)...)
		if err != nil {
			s.log.WarnContext(ctx, "request safety clear re-check", "err", err)
			return accepted
		}
		// loadRequests orders for display; spend the limit newest first.
		slices.SortFunc(list, func(a, b *Request) int { return int(b.ID - a.ID) })
		for _, r := range list {
			if limit <= 0 {
				break
			}
			in := requestSafetyInput(r)
			if len(requestsafety.MatchRules(in)) > 0 {
				if !s.queueRequestScreen(r.ID) {
					return accepted
				}
				accepted++
				limit--
			} else {
				s.markRequestRulesClear(requestsafety.ContentHash(in))
			}
		}
	}
	return accepted
}
