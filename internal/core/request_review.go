package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/requestreview"
)

// Request adversarial review types and constants re-exported from
// internal/core/requestreview so internal/api and cmd/wp import only
// internal/core (WP-ADR151, WP-2499).
type (
	RequestAdversarialReview  = requestreview.Review
	RequestAdversarialFinding = requestreview.Finding
)

const (
	RequestReviewPending = requestreview.StatusPending
	RequestReviewRunning = requestreview.StatusRunning
	RequestReviewDone    = requestreview.StatusDone
	RequestReviewSkipped = requestreview.StatusSkipped
	RequestReviewError   = requestreview.StatusError

	RequestVerdictAppropriate = requestreview.VerdictAppropriate
	RequestVerdictConcerns    = requestreview.VerdictConcerns
	RequestVerdictMisdirected = requestreview.VerdictMisdirected
)

const (
	requestReviewAITask = "request_review"
	// requestReviewFloorBar pins the minimum OpenLLMs quality floor to the
	// same competent free-tier baseline used by code reviews (reviewFloorBar).
	requestReviewFloorBar = reviewFloorBar
	// requestReviewTimeout matches runAI's 2-minute per-attempt timeout in ai.go
	// (extended up to 12m by runChainAt when multi-turn repo tools are active).
	requestReviewTimeout = 2 * time.Minute
	// requestReviewMaxInFlight bounds queued background workers (matching
	// task_safety.go's maxQueuedEstimates) so bursts never exhaust goroutines.
	requestReviewMaxInFlight = 32
	// requestReviewMaxAttempts bounds non-quota retries before leaving an error
	// state for manual retry (quota/busy *aiWaitError waits do not count).
	requestReviewMaxAttempts = 3
	// requestReviewStaleAfter exceeds runChainAt's 12-minute multi-turn tool
	// ceiling so legitimate long reviews are never reclaimed mid-flight, while
	// requestReviewRetryAfter backs off failed gateway tries by 5 minutes.
	requestReviewStaleAfter = 15 * time.Minute
	requestReviewRetryAfter = 5 * time.Minute
	// requestReviewSweepLimit bounds how many open requests one 1-minute sweep
	// tick queues at once.
	requestReviewSweepLimit = 10
)

var requestReviewSchema map[string]any

var loadRequestReviewSchema = sync.OnceFunc(func() {
	requestReviewSchema = requestreview.ResponseSchema()
})

func requestReviewRouting(requestID int64) *gatewayRouting {
	return &gatewayRouting{
		prefix:  fmt.Sprintf("wp-reqrev-%d", requestID),
		paid:    "never",
		weakest: requestReviewFloorBar,
	}
}

// fillRequestReviews hydrates AdversarialReview on each loaded Request in one
// batched read (WP-2499). Because adversarial reviews are strictly advisory,
// non-cancellation load errors are logged and isolated so they never block
// inbox or request views.
func (s *Service) fillRequestReviews(ctx context.Context, ids []int64, byID map[int64]*Request) error {
	if s.reqReviews == nil || len(ids) == 0 {
		return nil
	}
	revs, err := s.reqReviews.ByRequestIDs(ctx, ids)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		s.log.WarnContext(ctx, "request review: load batch failed; continuing without reviews", "err", err)
		return nil
	}
	for id, rev := range revs {
		if r := byID[id]; r != nil {
			r.AdversarialReview = rev
		}
	}
	return nil
}

// onRequestReviewEvent reacts to request lifecycle events:
//   - EvRequestCreated: asynchronously queues an adversarial review off the
//     filing hot path so CreateRequest returns immediately (audit #4907.24).
//   - EvRequestUpdated: if the request settled (decided, withdrawn, expired,
//     etc.), cancels any in-flight review and marks pending/running rows skipped.
func (s *Service) onRequestReviewEvent(ctx context.Context, e *Event) {
	if s.reqReviews == nil || e == nil || e.Data == nil {
		return
	}
	reqID, ok := e.Data["request"].(int64)
	if !ok || reqID <= 0 {
		return
	}
	state, _ := e.Data["state"].(string)
	switch e.Kind {
	case EvRequestCreated:
		if s.LLM != nil {
			s.goBG(func() { s.maybeQueueRequestReview(s.bgCtx, reqID) })
		}
	case EvRequestUpdated:
		if state != "" && state != RequestOpen {
			s.cancelRequestReview(ctx, reqID, state)
		}
	}
}

// ReviewRequest manually queues (or retries) an asynchronous adversarial review
// for an open human request. Only a human who can decide the request may
// trigger it. Never blocks waiting for the model call.
func (s *Service) ReviewRequest(ctx context.Context, actor *Actor, ref string) (*Request, error) {
	if err := actor.RequireHuman("trigger an adversarial review on a request"); err != nil {
		return nil, err
	}
	r, err := s.PeekRequest(ctx, actor, ref)
	if err != nil {
		return nil, err
	}
	if !r.CanDecide {
		return nil, ErrForbidden
	}
	if r.State != RequestOpen {
		return nil, invalid("only open requests can be reviewed (this one is %s)", r.State)
	}
	in := s.buildRequestReviewInput(ctx, r)
	if ok, reason := requestreview.Eligible(in); !ok {
		return nil, invalid("request is not eligible for adversarial review: %s", reason)
	}
	chain, err := s.requestReviewChain(ctx)
	if err != nil {
		return nil, err
	}
	if len(chain) == 0 {
		return nil, invalid("no OpenLLMs gateway or request_review model is set up; configure LLM_GATEWAY_URL or Admin -> AI")
	}
	if _, err := s.reqReviews.Enqueue(ctx, r.ID, true); err != nil {
		return nil, err
	}
	s.queueRequestReview(r.ID)
	return s.PeekRequest(ctx, actor, ref)
}

func (s *Service) maybeQueueRequestReview(ctx context.Context, requestID int64) {
	if s.LLM == nil || ctx.Err() != nil {
		return
	}
	chain, err := s.requestReviewChain(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "request review: resolve chain", "request", requestID, "err", err)
		return
	}
	if len(chain) == 0 {
		s.log.InfoContext(ctx, "request review skipped: no OpenLLMs model configured", "request", requestID)
		return
	}
	r, err := s.loadRequestForReview(ctx, requestID)
	if err != nil || r == nil || r.State != RequestOpen {
		return
	}
	in := s.buildRequestReviewInput(ctx, r)
	if ok, reason := requestreview.Eligible(in); !ok {
		if serr := s.reqReviews.MarkSkipped(ctx, requestID, reason); serr != nil {
			s.log.WarnContext(ctx, "request review: mark ineligible skipped", "request", requestID, "err", serr)
		} else {
			s.log.InfoContext(ctx, "request review skipped", "request", requestID, "reason", reason)
		}
		return
	}
	if _, err := s.reqReviews.Enqueue(ctx, requestID, false); err != nil {
		s.log.WarnContext(ctx, "request review: enqueue", "request", requestID, "err", err)
		return
	}
	s.queueRequestReview(requestID)
}

func (s *Service) queueRequestReview(requestID int64) {
	s.reqReviewMu.Lock()
	if _, busy := s.reqReviewing[requestID]; busy {
		s.reqReviewMu.Unlock()
		return
	}
	if len(s.reqReviewing) >= requestReviewMaxInFlight {
		s.reqReviewMu.Unlock()
		return
	}
	rctx, cancel := context.WithCancel(s.bgCtx)
	s.reqReviewing[requestID] = cancel
	s.reqReviewMu.Unlock()

	s.goBG(func() {
		defer func() {
			cancel()
			s.reqReviewMu.Lock()
			delete(s.reqReviewing, requestID)
			s.reqReviewMu.Unlock()
		}()
		s.runRequestReview(rctx, requestID)
	})
}

func (s *Service) cancelRequestReview(ctx context.Context, requestID int64, state string) {
	s.reqReviewMu.Lock()
	cancel := s.reqReviewing[requestID]
	s.reqReviewMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.skipSettledRequestReview(ctx, requestID, state, "cancel")
}

func (s *Service) skipSettledRequestReview(ctx context.Context, requestID int64, state, stage string) {
	if s.reqReviews == nil {
		return
	}
	changed, err := s.reqReviews.SkipIfSettled(ctx, requestID, state)
	if err != nil {
		s.log.WarnContext(ctx, "request review: skip settled", "stage", stage, "request", requestID, "err", err)
		return
	}
	if changed {
		s.emitRequestReviewUpdate(ctx, requestID, RequestReviewSkipped, "")
	}
}

// sweepRequestReviews periodically picks up unreviewed open requests, pending
// rows, stale running rows left by a restart, and retryable gateway errors.
func (s *Service) sweepRequestReviews(ctx context.Context) {
	if s.reqReviews == nil || s.LLM == nil {
		return
	}
	chain, err := s.requestReviewChain(ctx)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "request review: resolve chain during sweep", "err", err)
		}
		return
	}
	if len(chain) == 0 {
		return
	}
	if s.requestReviewAIWait(ctx, chain) != nil {
		return
	}
	ids, err := s.reqReviews.PendingSweepIDs(ctx, requestReviewStaleAfter, requestReviewRetryAfter, requestReviewMaxAttempts, requestReviewSweepLimit)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "request review: sweep pending", "err", err)
		}
		return
	}
	for _, id := range ids {
		s.queueRequestReview(id)
	}
}

// requestReviewAIWait reports whether every provider in chain is currently
// parked on daily quota or busy (mirroring screenAIWait in ai_budget.go so
// quota parks wait cleanly without burning attempts; audit #4907.2).
func (s *Service) requestReviewAIWait(_ context.Context, chain []ChainModel) *aiWaitError {
	if len(chain) == 0 {
		return nil
	}
	pids := map[int64]bool{}
	for _, cm := range chain {
		if cm.CLI != "" {
			return nil
		}
		pids[cm.ProviderID] = true
	}
	now := s.now()
	b := &s.aib
	b.mu.Lock()
	defer b.mu.Unlock()
	var first *aiWaitError
	for pid := range pids {
		w := &aiWaitError{why: "quota"}
		if pk, ok := b.parked[pid]; ok && now.Before(pk.until) {
			w.until = pk.until
		} else {
			w.why = "busy"
			for k, bp := range b.busy {
				if k.pid == pid && k.priority == "" && bp.task == requestReviewAITask && now.Before(bp.until) && bp.until.After(w.until) {
					w.until = bp.until
				}
			}
		}
		if w.until.IsZero() {
			return nil
		}
		if first == nil || w.until.Before(first.until) {
			first = w
		}
	}
	return first
}

// requestReviewChain resolves the competent free/low-cost OpenLLMs model chain
// for request adversarial reviews. Direct OpenCode Zen providers (kind=opencode),
// runner CLI entries, paid direct models, and non-gateway direct providers when
// an OpenLLMs gateway is configured are never used (audit #4907.7).
func (s *Service) requestReviewChain(ctx context.Context) ([]ChainModel, error) {
	gwID := s.gatewayID(ctx)
	providers := map[int64]*AIProvider{}
	providerOf := func(pid int64) *AIProvider {
		if p, ok := providers[pid]; ok {
			return p
		}
		p, err := s.aiProvider(ctx, pid)
		if err != nil {
			providers[pid] = nil
			return nil
		}
		providers[pid] = p
		return p
	}
	filterAllowed := func(chain []ChainModel) []ChainModel {
		var out []ChainModel
		for _, m := range chain {
			if m.Paid || m.CLI != "" || m.ProviderID == 0 || strings.TrimSpace(m.Model) == "" {
				continue
			}
			p := providerOf(m.ProviderID)
			if p == nil || p.Kind == "opencode" {
				continue
			}
			// When an OpenLLMs gateway is configured, keep request reviews on
			// the gateway (or local ollama) so gateway exclusion and routing
			// are never bypassed by a direct provider.
			if gwID != 0 && p.ID != gwID && p.Kind != "ollama" {
				continue
			}
			out = append(out, m)
		}
		return out
	}

	if explicit, err := s.taskChain(ctx, requestReviewAITask); err != nil {
		return nil, err
	} else if out := filterAllowed(explicit); len(out) > 0 {
		return out, nil
	}

	if gwID == 0 {
		return nil, nil
	}
	p := providerOf(gwID)
	if p == nil || p.Kind == "opencode" {
		return nil, nil
	}
	if s.gatewayWith(ctx, GatewayRoutes) != 0 {
		models := gatewayModels(requestReviewAITask)
		out := make([]ChainModel, 0, len(models))
		for _, m := range models {
			out = append(out, ChainModel{ProviderID: gwID, Model: m})
		}
		return out, nil
	}
	var gwModel string
	_ = s.db.R.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, settingGatewayModel).Scan(&gwModel)
	if gwModel = strings.TrimSpace(gwModel); gwModel != "" {
		return []ChainModel{{ProviderID: gwID, Model: gwModel}}, nil
	}
	return nil, nil
}

func (s *Service) runRequestReview(ctx context.Context, requestID int64) {
	if ctx.Err() != nil {
		return
	}
	r, err := s.loadRequestForReview(ctx, requestID)
	if err != nil {
		s.log.WarnContext(ctx, "request review: load request", "request", requestID, "err", err)
		return
	}
	if r == nil {
		return
	}
	if r.State != RequestOpen {
		s.skipSettledRequestReview(ctx, requestID, r.State, "start")
		return
	}
	in := s.buildRequestReviewInput(ctx, r)
	if ok, reason := requestreview.Eligible(in); !ok {
		if serr := s.reqReviews.MarkSkipped(ctx, requestID, reason); serr != nil {
			s.log.WarnContext(ctx, "request review: mark ineligible skipped", "request", requestID, "err", serr)
		} else {
			s.log.InfoContext(ctx, "request review skipped", "request", requestID, "reason", reason)
		}
		return
	}
	chain, err := s.requestReviewChain(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "request review: resolve chain", "request", requestID, "err", err)
		return
	}
	if len(chain) == 0 {
		reason := "no OpenLLMs review model configured"
		if serr := s.reqReviews.MarkSkipped(ctx, requestID, reason); serr != nil {
			s.log.WarnContext(ctx, "request review: mark unconfigured skipped", "request", requestID, "err", serr)
		} else {
			s.log.InfoContext(ctx, "request review skipped", "request", requestID, "reason", reason)
		}
		return
	}
	if s.requestReviewAIWait(ctx, chain) != nil {
		return
	}
	started, err := s.reqReviews.MarkRunning(ctx, requestID)
	if err != nil {
		s.log.WarnContext(ctx, "request review: mark running", "request", requestID, "err", err)
		return
	}
	if !started {
		return
	}

	// Acquire a dedicated request-review slot so multi-turn background reviews
	// never block interactive AI features on s.aiSlots (audit #4907.3).
	slots := s.reqReviewSlots
	if slots != nil {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-ctx.Done():
			return
		}
	}

	// Re-check state after waiting for a slot so we never spend an LLM call on
	// a request that settled while queued.
	if st, serr := s.requestState(ctx, requestID); serr == nil && st != RequestOpen {
		s.skipSettledRequestReview(ctx, requestID, st, "slot_wait")
		return
	}

	prompt, truncated := requestreview.BuildPrompt(in)
	loadRequestReviewSchema()
	sysNoTools := requestreview.SystemPrompt(false, "")

	baseCtx := withGatewayRouting(aiContext(ctx, requestReviewAITask), requestReviewRouting(requestID))
	if tc := s.requestReviewTools(ctx, r); tc != nil {
		baseCtx = withNoToolSystem(withLLMTools(baseCtx, tc), sysNoTools)
	}

	filingFam := requestFilingFamily(in.FilingModel, in.Agent)
	exclude := requestReviewExclude(filingFam)
	callChain := chain
	callCtx := baseCtx
	if len(exclude) > 0 {
		callCtx = withGatewayExclude(baseCtx, exclude)
		if filtered := filterCrossFamilyChain(chain, filingFam); len(filtered) > 0 {
			callChain = filtered
		}
	}

	var ans requestreview.Answer
	used, _, callErr := s.runChain(callCtx, callChain, sysNoTools, prompt, requestReviewSchema, &ans, requestReviewTimeout)

	// Prefer cross-family independence when available; if exclusion left no
	// eligible model (never on schema 400s, rate limits, quota wait, timeout,
	// or cancel; audit #4907.8, #5099.4) and the request is still open, fall
	// back once without exclusion (using asReask so a no_model_at_bar park from
	// the excluded call does not block the unexcluded chain) and record
	// SameFamily if the served model matches the filer.
	if callErr != nil && len(exclude) > 0 && ctx.Err() == nil && shouldFallbackWithoutExclude(callErr) {
		if st, serr := s.requestState(ctx, requestID); serr == nil && st == RequestOpen {
			ans = requestreview.Answer{}
			used, _, callErr = s.runChain(asReask(baseCtx), chain, sysNoTools, prompt, requestReviewSchema, &ans, requestReviewTimeout)
		}
	}

	if ctx.Err() != nil {
		cleanupCtx := context.WithoutCancel(ctx)
		if st, serr := s.requestState(cleanupCtx, requestID); serr == nil && st != RequestOpen {
			s.skipSettledRequestReview(cleanupCtx, requestID, st, "canceled")
		}
		return
	}

	if callErr != nil {
		var waitErr *aiWaitError
		var le *llmError
		freeBarWait := errors.As(callErr, &le) && le.noModelAtBar() && le.retryAfter > 0 && le.retryAfter <= maxGatewayWait
		if errors.As(callErr, &waitErr) || freeBarWait {
			// Quota/busy wait is not a failed try (ai_budget.go, audit #4907.2):
			// revert to pending without burning attempts so the sweep retries
			// once the park lifts. For a free-only no_model_at_bar with
			// Retry-After (which skips global askPark in runChainAt to avoid
			// blocking paid-allowed reviews), record a task-scoped floorMiss
			// park so requestReviewAIWait backs off cleanly without poisoning
			// review,free or normalWaits (WP-2870).
			if freeBarWait {
				wait := min(le.retryAfter, maxBusyWait)
				if gwID := s.gatewayID(ctx); gwID != 0 {
					s.park(gwID, "free-bar:"+requestReviewAITask, "", requestReviewAITask, s.now().Add(wait), true)
				}
			}
			if rerr := s.reqReviews.RequeueWait(ctx, requestID); rerr != nil {
				s.log.WarnContext(ctx, "request review: requeue on wait", "request", requestID, "err", rerr)
			}
			return
		}
		msg := aiPublicError(callErr)
		recorded, attempts, merr := s.reqReviews.MarkError(ctx, requestID, msg)
		if merr != nil {
			s.log.WarnContext(ctx, "request review: record error", "request", requestID, "err", merr)
		} else {
			if attempts >= requestReviewMaxAttempts {
				s.log.WarnContext(ctx, "request review failed permanently after max attempts", "request", requestID, "attempts", attempts, "err", callErr)
			} else {
				s.log.InfoContext(ctx, "request review failed", "request", requestID, "attempts", attempts, "err", callErr)
			}
			if recorded {
				s.emitRequestReviewUpdate(ctx, requestID, RequestReviewError, "")
			}
		}
		return
	}

	rev, normErr := requestreview.Normalize(ans, used.Model)
	if normErr != nil {
		msg := normErr.Error()
		recorded, attempts, merr := s.reqReviews.MarkError(ctx, requestID, msg)
		if merr != nil {
			s.log.WarnContext(ctx, "request review: record invalid answer", "request", requestID, "err", merr)
		} else {
			if attempts >= requestReviewMaxAttempts {
				s.log.WarnContext(ctx, "request review answer invalid permanently after max attempts", "request", requestID, "model", used.Model, "attempts", attempts, "err", normErr)
			} else {
				s.log.InfoContext(ctx, "request review answer invalid", "request", requestID, "model", used.Model, "attempts", attempts, "err", normErr)
			}
			if recorded {
				s.emitRequestReviewUpdate(ctx, requestID, RequestReviewError, "")
			}
		}
		return
	}
	rev.Truncated = truncated
	if filingFam != "" && modelFamilyOf(used.Model) == filingFam {
		rev.SameFamily = true
	}

	saved, cerr := s.reqReviews.Complete(ctx, requestID, rev)
	if cerr != nil {
		s.log.WarnContext(ctx, "request review: persist verdict", "request", requestID, "err", cerr)
		return
	}
	if saved {
		s.log.InfoContext(ctx, "request review complete", "request", requestID, "verdict", rev.Verdict, "findings", len(rev.Findings), "model", rev.Model, "same_family", rev.SameFamily, "truncated", rev.Truncated)
		s.emitRequestReviewUpdate(ctx, requestID, RequestReviewDone, rev.Verdict)
	}
}

// shouldFallbackWithoutExclude reports whether a cross-family failure indicates
// that exclusion left no eligible model at the bar — never falling back on
// schema/parameter 400s, rate limits, quota parks, timeouts, cancels, auth
// errors, or generic 5xx responses (audits #4907.8, #5099.4).
func shouldFallbackWithoutExclude(err error) bool {
	if err == nil {
		return false
	}
	var waitErr *aiWaitError
	if errors.As(err, &waitErr) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	var le *llmError
	if errors.As(err, &le) {
		if le.noModelAtBar() {
			return true
		}
		if le.status == http.StatusNotFound {
			return true
		}
		if le.status == http.StatusBadRequest {
			low := strings.ToLower(le.body)
			return strings.Contains(low, "exclude") || strings.Contains(low, "no model")
		}
		return false
	}
	var me *modelError
	if errors.As(err, &me) {
		return classifyModelError(err) == "unavailable"
	}
	return false
}

func (s *Service) requestState(ctx context.Context, requestID int64) (string, error) {
	var state string
	err := s.db.R.QueryRowContext(ctx, `SELECT state FROM requests WHERE id = ?`, requestID).Scan(&state)
	return state, err
}

// loadRequestForReview loads a request with full diffs, cells, watches, and
// refusals without marking any decided request as delivered.
func (s *Service) loadRequestForReview(ctx context.Context, requestID int64) (*Request, error) {
	list, err := s.loadRequests(ctx, SystemActor(), true, `r.id = ?`, requestID)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return list[0], nil
}

func (s *Service) buildRequestReviewInput(ctx context.Context, r *Request) requestreview.Input {
	in := requestreview.Input{
		RequestID: r.ID,
		Ref:       r.Ref,
		Kind:      r.Kind,
		Title:     r.Title,
		Body:      r.Body,
		Agent:     r.Agent,
		Message:   r.Message,
		RuleRepo:  r.RuleRepo,
	}
	if r.Project != nil {
		in.ProjectKey = r.Project.Key
	}
	if r.Session != nil {
		in.Machine = r.Session.Machine
		in.Repo = r.Session.Repo
		in.Branch = r.Session.Branch
		in.Cwd = r.Session.Cwd
		var model string
		_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(model, '') FROM agent_sessions WHERE id = ?`, r.Session.ID).Scan(&model)
		in.FilingModel = strings.TrimSpace(model)
	}
	if r.Issue != nil {
		in.IssueKey = r.Issue.Key
		in.IssueTitle = r.Issue.Title
		var desc, stName string
		if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(i.description, ''), coalesce(st.name, '')
			FROM issues i LEFT JOIN statuses st ON st.id = i.status_id WHERE i.id = ?`, r.Issue.ID).Scan(&desc, &stName); err == nil {
			in.IssueDescription = desc
			in.IssueStatus = stName
		}
		if crows, err := s.db.R.QueryContext(ctx, `SELECT coalesce(u.display_name, c.agent, 'agent'), c.body
			FROM comments c LEFT JOIN users u ON u.id = c.author_id
			WHERE c.issue_id = ? ORDER BY c.id DESC LIMIT 5`, r.Issue.ID); err == nil {
			var comments []requestreview.IssueComment
			for crows.Next() {
				var c requestreview.IssueComment
				if crows.Scan(&c.Author, &c.Body) == nil {
					comments = append(comments, c)
				}
			}
			crows.Close()
			slices.Reverse(comments)
			in.IssueComments = comments
		}
	}
	for _, f := range r.Files {
		in.Files = append(in.Files, requestreview.FileChange{
			Path:      f.Path,
			New:       f.New,
			Delete:    f.Delete,
			Additions: f.Additions,
			Deletions: f.Deletions,
			Diff:      f.Diff,
		})
	}
	for _, c := range r.Cells {
		in.Cells = append(in.Cells, requestreview.CommandCell{
			N:         c.N,
			Command:   c.Command,
			Dir:       c.Dir,
			RunsIn:    c.RunsIn,
			CantRunIn: c.CantRunIn,
			Machine:   c.Machine,
		})
	}
	if r.Tool != nil {
		var rawInput string
		if len(r.Tool.Input) > 0 {
			if pretty, err := json.MarshalIndent(r.Tool.Input, "", "  "); err == nil {
				rawInput = string(pretty)
			} else {
				rawInput = string(r.Tool.Input)
			}
		}
		in.Tool = &requestreview.ToolInput{
			Name:   r.Tool.Name,
			Input:  rawInput,
			Reason: r.Tool.Reason,
		}
	}
	for _, ru := range r.Rules {
		in.Rules = append(in.Rules, requestreview.RuleOption{Rule: ru.Rule, Covers: ru.Covers})
	}
	for _, q := range r.Questions {
		qi := requestreview.QuestionInput{Question: q.Question}
		for _, ch := range q.Choices {
			qi.Choices = append(qi.Choices, requestreview.ChoiceInput{Label: ch.Label, Description: ch.Description})
		}
		in.Questions = append(in.Questions, qi)
	}
	for _, w := range r.Watches {
		in.Watches = append(in.Watches, w.Summary)
	}
	for _, rf := range r.Refused {
		in.Refusals = append(in.Refusals, requestreview.RefusalInput{
			Tool:    rf.Tool,
			Command: rf.Command,
			Reason:  rf.Reason,
			Repeats: rf.Repeats,
		})
	}
	return in
}

// requestFilingFamily maps the filing session's model or agent name to a
// canonical gatewayFamilies name, or "" when unknown (audit #4907.13).
func requestFilingFamily(filingModel, agent string) string {
	if fam := modelFamilyOf(filingModel); fam != "" {
		return fam
	}
	if fam := modelFamilyOf(agent); fam != "" {
		return fam
	}
	low := strings.ToLower(agent)
	switch {
	case strings.Contains(low, "antigravity"), strings.Contains(low, "google"):
		return "gemini"
	case strings.Contains(low, "anthropic"):
		return "claude"
	case strings.Contains(low, "openai"):
		return "gpt"
	}
	return ""
}

func requestReviewExclude(filingFam string) []string {
	if filingFam == "" {
		return nil
	}
	return gatewayExcludeForFamilies([]string{filingFam})
}

func filterCrossFamilyChain(chain []ChainModel, filingFam string) []ChainModel {
	if filingFam == "" {
		return nil
	}
	var out []ChainModel
	for _, m := range chain {
		// Gateway route names ("review", "free") have no model family of their
		// own — the gateway enforces exclude globs on them.
		if mf := modelFamilyOf(m.Model); mf != "" && mf == filingFam {
			continue
		}
		out = append(out, m)
	}
	return out
}

// requestReviewTools attaches read-only repository tools pinned to a ref that
// is verified to exist on the forge (preferring the session branch when pushed,
// otherwise falling back to the repository's default branch so unpushed local
// branches never cause false "file not found" tool results; audit #4907.1).
func (s *Service) requestReviewTools(ctx context.Context, r *Request) *llmToolConfig {
	if _, ok := s.LLM.(ToolLLM); !ok {
		return nil
	}
	if r.Session == nil || strings.TrimSpace(r.Session.Repo) == "" || !r.projectID.Valid {
		return nil
	}
	cl, ok := s.Forges.(ForgePRs)
	if !ok {
		return nil
	}
	proj, err := s.projectByID(ctx, s.db.R, r.projectID.Int64)
	if err != nil || proj == nil {
		return nil
	}
	sr, err := s.auditRepo(ctx, proj, AuditInput{Repo: r.Session.Repo}, "branch", nil)
	if err != nil || sr == nil || sr.Forge == nil {
		return nil
	}
	f := botForge(sr.Forge)
	baseRef, derr := s.stageRepoDefaultBranch(ctx, proj, r.Session.Repo)
	if derr != nil {
		s.log.WarnContext(ctx, "request review: repo default branch lookup failed", "repo", r.Session.Repo, "err", derr)
		return nil
	}
	ref, label := resolveRequestReviewRef(ctx, cl, f, sr.Repo, strings.TrimSpace(r.Session.Branch), baseRef)
	if ref == "" {
		return nil
	}
	private, err := s.privatePaths(ctx, cl, f, sr.Repo, ref, baseRef)
	if err != nil {
		return nil
	}
	var files []fileDiff
	for _, rf := range r.Files {
		if rf.Diff != "" {
			files = append(files, fileDiff{path: rf.Path, text: rf.Diff})
		}
	}
	rt := newRepoTools(newHeadFiles(ctx, cl, f, sr.Repo, ref), cl, f, sr.Repo, ref, files, private)
	return &llmToolConfig{
		tools:      rt.defs(),
		exec:       rt.exec,
		toolSystem: requestreview.SystemPrompt(true, label),
	}
}

// resolveRequestReviewRef verifies that the candidate ref exists on the forge
// before pinning repoTools to it, falling back from an unpushed local session
// branch to baseRef (audit #4907.1). Returns ("", "") if no verified ref can be
// read on the forge.
func resolveRequestReviewRef(ctx context.Context, cl ForgePRs, f *Forge, repo, sessionBranch, baseRef string) (ref, label string) {
	candidates := make([]string, 0, 2)
	if sessionBranch != "" {
		candidates = append(candidates, sessionBranch)
	}
	if baseRef != "" && baseRef != sessionBranch {
		candidates = append(candidates, baseRef)
	}
	if len(candidates) == 0 {
		return "", ""
	}
	type branchHeader interface {
		BranchHead(ctx context.Context, f *Forge, repo, branch string) (string, error)
	}
	if bh, ok := cl.(branchHeader); ok {
		for _, cand := range candidates {
			if sha, err := bh.BranchHead(ctx, f, repo, cand); err == nil && strings.TrimSpace(sha) != "" {
				return sha, cand
			}
		}
		return "", ""
	}
	type dirLister interface {
		DirEntriesAt(ctx context.Context, f *Forge, repo, path, ref string) (files, dirs []string, err error)
	}
	if dl, ok := cl.(dirLister); ok {
		for _, cand := range candidates {
			if files, dirs, err := dl.DirEntriesAt(ctx, f, repo, "", cand); err == nil && (len(files) > 0 || len(dirs) > 0) {
				return cand, cand
			}
		}
		return "", ""
	}
	// If the client exposes neither BranchHead nor DirEntriesAt, only trust
	// baseRef (never an unverified local session branch).
	if baseRef != "" {
		return baseRef, baseRef
	}
	return "", ""
}

// emitRequestReviewUpdate publishes a quiet EvRequestUpdated to the request's
// owner and all project editors so connected web clients refresh live via SSE
// without firing push notifications or automations (audit #4907.12).
func (s *Service) emitRequestReviewUpdate(ctx context.Context, requestID int64, status, verdict string) {
	var (
		number    int
		userID    int64
		kind      string
		state     string
		title     string
		agent     string
		projectID sql.NullInt64
		sessionID sql.NullInt64
		pkey      sql.NullString
	)
	err := s.db.R.QueryRowContext(ctx, `SELECT r.number, r.user_id, r.kind, r.state, r.title, r.agent, r.project_id, r.session_id, p.key
		FROM requests r LEFT JOIN projects p ON p.id = r.project_id WHERE r.id = ?`, requestID).Scan(
		&number, &userID, &kind, &state, &title, &agent, &projectID, &sessionID, &pkey,
	)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.log.WarnContext(ctx, "request review: read request for event", "request", requestID, "err", err)
		}
		return
	}
	e := requestEvent(EvRequestUpdated, requestID, requestRef(pkey.String, number), number, kind, state, userID, projectID, sessionID, title, agent)
	e.Quiet = true
	e.Data["review_status"] = status
	if verdict != "" {
		e.Data["review_verdict"] = verdict
	}
	s.Hub.Publish(e)
	s.fanOutToEditors(ctx, e, projectID)
}
