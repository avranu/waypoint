package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	requestReviewAITask      = "request_review"
	requestReviewTimeout     = 2 * time.Minute
	requestReviewMaxInFlight = 32
	requestReviewMaxAttempts = 3
	requestReviewStaleAfter  = 5 * time.Minute
	requestReviewRetryAfter  = 5 * time.Minute
	requestReviewSweepLimit  = 10
)

var requestReviewSchema map[string]any

var loadRequestReviewSchema = sync.OnceFunc(func() {
	requestReviewSchema = requestreview.ResponseSchema()
})

func requestReviewRouting(requestID int64) *gatewayRouting {
	return &gatewayRouting{
		prefix:  fmt.Sprintf("wp-reqrev-%d", requestID),
		paid:    "fallback",
		weakest: reviewFloorBar,
	}
}

// fillRequestReviews hydrates AdversarialReview on each loaded Request in one
// batched read (WP-2499).
func (s *Service) fillRequestReviews(ctx context.Context, ids []int64, byID map[int64]*Request) error {
	if s.reqReviews == nil || len(ids) == 0 {
		return nil
	}
	revs, err := s.reqReviews.ByRequestIDs(ctx, ids)
	if err != nil {
		return err
	}
	for id, rev := range revs {
		if r := byID[id]; r != nil {
			r.AdversarialReview = rev
		}
	}
	return nil
}

// onRequestReviewEvent reacts to request lifecycle events:
//   - EvRequestCreated: asynchronously queues an adversarial review when the
//     request is eligible and a non-OpenCode OpenLLMs/AI route is configured.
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
		s.maybeQueueRequestReview(ctx, reqID)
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
	if s.LLM == nil {
		return
	}
	chain, err := s.requestReviewChain(ctx)
	if err != nil || len(chain) == 0 {
		return
	}
	r, err := s.loadRequestForReview(ctx, requestID)
	if err != nil || r == nil || r.State != RequestOpen {
		return
	}
	in := s.buildRequestReviewInput(ctx, r)
	if ok, _ := requestreview.Eligible(in); !ok {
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
	if s.reqReviews != nil {
		if changed, err := s.reqReviews.SkipIfSettled(ctx, requestID, state); err != nil {
			s.log.WarnContext(ctx, "request review: skip settled", "request", requestID, "err", err)
		} else if changed {
			s.emitRequestReviewUpdate(ctx, requestID, RequestReviewSkipped, "")
		}
	}
}

// sweepRequestReviews periodically recovers pending reviews, stale running rows
// left by a restart, and retryable gateway errors on still-open requests.
func (s *Service) sweepRequestReviews(ctx context.Context) {
	if s.reqReviews == nil || s.LLM == nil {
		return
	}
	chain, err := s.requestReviewChain(ctx)
	if err != nil || len(chain) == 0 {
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

// requestReviewChain resolves the competent free/low-cost OpenLLMs model chain
// for request adversarial reviews. Direct OpenCode Zen providers (kind=opencode)
// and runner CLI entries are never used.
func (s *Service) requestReviewChain(ctx context.Context) ([]ChainModel, error) {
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
			if m.CLI != "" || m.ProviderID == 0 || strings.TrimSpace(m.Model) == "" {
				continue
			}
			p := providerOf(m.ProviderID)
			if p == nil || p.Kind == "opencode" {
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

	gwID := s.gatewayID(ctx)
	if gwID == 0 {
		return nil, nil
	}
	p := providerOf(gwID)
	if p == nil || p.Kind == "opencode" {
		return nil, nil
	}
	if s.gatewayWith(ctx, GatewayRoutes) != 0 {
		return []ChainModel{
			{ProviderID: gwID, Model: gatewayReviewRoute},
			{ProviderID: gwID, Model: gatewayFreeRoute},
		}, nil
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
		if _, serr := s.reqReviews.SkipIfSettled(ctx, requestID, r.State); serr != nil {
			s.log.WarnContext(ctx, "request review: skip settled request", "request", requestID, "err", serr)
		}
		return
	}
	in := s.buildRequestReviewInput(ctx, r)
	if ok, reason := requestreview.Eligible(in); !ok {
		if serr := s.reqReviews.MarkSkipped(ctx, requestID, reason); serr != nil {
			s.log.WarnContext(ctx, "request review: mark ineligible skipped", "request", requestID, "err", serr)
		}
		return
	}
	chain, err := s.requestReviewChain(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "request review: resolve chain", "request", requestID, "err", err)
		return
	}
	if len(chain) == 0 {
		if serr := s.reqReviews.MarkSkipped(ctx, requestID, "no OpenLLMs review model configured"); serr != nil {
			s.log.WarnContext(ctx, "request review: mark unconfigured skipped", "request", requestID, "err", serr)
		}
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

	// Acquire a shared AI slot so request reviews never stampede the gateway.
	select {
	case s.aiSlots <- struct{}{}:
		defer func() { <-s.aiSlots }()
	case <-ctx.Done():
		return
	}

	// Re-check state after waiting for a slot so we never spend an LLM call on
	// a request that settled while queued.
	if st, serr := s.requestState(ctx, requestID); serr == nil && st != RequestOpen {
		if changed, skipErr := s.reqReviews.SkipIfSettled(ctx, requestID, st); skipErr != nil {
			s.log.WarnContext(ctx, "request review: skip settled after slot wait", "request", requestID, "err", skipErr)
		} else if changed {
			s.emitRequestReviewUpdate(ctx, requestID, RequestReviewSkipped, "")
		}
		return
	}

	prompt := requestreview.BuildPrompt(in)
	loadRequestReviewSchema()
	sysNoTools := requestreview.SystemPrompt(false)

	baseCtx := withGatewayRouting(aiContext(ctx, requestReviewAITask), requestReviewRouting(requestID))
	if tc := s.requestReviewTools(ctx, r); tc != nil {
		baseCtx = withNoToolSystem(withLLMTools(baseCtx, tc), sysNoTools)
	}

	exclude := requestReviewExclude(in.FilingModel, in.Agent)
	callChain := chain
	callCtx := baseCtx
	if len(exclude) > 0 {
		callCtx = withGatewayExclude(baseCtx, exclude)
		if filtered := filterCrossFamilyChain(chain, in.FilingModel, in.Agent); len(filtered) > 0 {
			callChain = filtered
		}
	}

	var ans requestreview.Answer
	used, _, callErr := s.runChain(callCtx, callChain, sysNoTools, prompt, requestReviewSchema, &ans, requestReviewTimeout)

	// Prefer cross-family independence when available; if exclusion caused a
	// refusal/failure and the request is still open, fall back once without
	// exclusion so the human still receives a review.
	if callErr != nil && len(exclude) > 0 && ctx.Err() == nil {
		if st, serr := s.requestState(ctx, requestID); serr == nil && st == RequestOpen {
			ans = requestreview.Answer{}
			used, _, callErr = s.runChain(baseCtx, chain, sysNoTools, prompt, requestReviewSchema, &ans, requestReviewTimeout)
		}
	}

	if ctx.Err() != nil {
		if st, serr := s.requestState(ctx, requestID); serr == nil && st != RequestOpen {
			if _, skipErr := s.reqReviews.SkipIfSettled(ctx, requestID, st); skipErr != nil {
				s.log.WarnContext(ctx, "request review: skip settled after cancel", "request", requestID, "err", skipErr)
			}
		}
		return
	}

	if callErr != nil {
		msg := aiPublicError(callErr)
		s.log.InfoContext(ctx, "request review failed", "request", requestID, "err", callErr)
		if recorded, merr := s.reqReviews.MarkError(ctx, requestID, msg); merr != nil {
			s.log.WarnContext(ctx, "request review: record error", "request", requestID, "err", merr)
		} else if recorded {
			s.emitRequestReviewUpdate(ctx, requestID, RequestReviewError, "")
		}
		return
	}

	rev, normErr := requestreview.Normalize(ans, used.Model)
	if normErr != nil {
		msg := normErr.Error()
		s.log.InfoContext(ctx, "request review answer invalid", "request", requestID, "model", used.Model, "err", normErr)
		if recorded, merr := s.reqReviews.MarkError(ctx, requestID, msg); merr != nil {
			s.log.WarnContext(ctx, "request review: record invalid answer", "request", requestID, "err", merr)
		} else if recorded {
			s.emitRequestReviewUpdate(ctx, requestID, RequestReviewError, "")
		}
		return
	}

	saved, cerr := s.reqReviews.Complete(ctx, requestID, rev)
	if cerr != nil {
		s.log.WarnContext(ctx, "request review: persist verdict", "request", requestID, "err", cerr)
		return
	}
	if saved {
		s.log.InfoContext(ctx, "request review complete", "request", requestID, "verdict", rev.Verdict, "findings", len(rev.Findings), "model", rev.Model)
		s.emitRequestReviewUpdate(ctx, requestID, RequestReviewDone, rev.Verdict)
	}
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

// requestReviewExclude derives OpenLLMs exclude globs for the filing model or
// agent so the adversarial reviewer comes from an independent model family when
// available.
func requestReviewExclude(filingModel, agent string) []string {
	var globs []string
	add := func(more []string) {
		for _, g := range more {
			if !slices.Contains(globs, g) {
				globs = append(globs, g)
			}
		}
	}
	if filingModel != "" {
		add(gatewayExcludeFor(filingModel))
	}
	if len(globs) == 0 && agent != "" {
		add(gatewayExcludeFor(agent))
		low := strings.ToLower(agent)
		switch {
		case strings.Contains(low, "antigravity"), strings.Contains(low, "google"):
			add(gatewayExcludeForFamilies([]string{"gemini"}))
		case strings.Contains(low, "anthropic"):
			add(gatewayExcludeForFamilies([]string{"claude"}))
		case strings.Contains(low, "openai"):
			add(gatewayExcludeForFamilies([]string{"gpt"}))
		}
	}
	return globs
}

func filterCrossFamilyChain(chain []ChainModel, filingModel, agent string) []ChainModel {
	fam := modelFamilyOf(filingModel)
	if fam == "" {
		fam = modelFamilyOf(agent)
	}
	if fam == "" {
		low := strings.ToLower(agent)
		switch {
		case strings.Contains(low, "antigravity"), strings.Contains(low, "google"):
			fam = "gemini"
		case strings.Contains(low, "anthropic"):
			fam = "claude"
		case strings.Contains(low, "openai"):
			fam = "gpt"
		}
	}
	if fam == "" {
		return nil
	}
	var out []ChainModel
	for _, m := range chain {
		// Gateway route names ("review", "free") have no model family of their
		// own — the gateway enforces exclude globs on them.
		if mf := modelFamilyOf(m.Model); mf != "" && mf == fam {
			continue
		}
		out = append(out, m)
	}
	return out
}

// requestReviewTools attaches read-only repository tools pinned to the
// request's repo/branch when the configured forge and LLM support them.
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
	ref := strings.TrimSpace(r.Session.Branch)
	if ref == "" {
		ref = baseRef
	}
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
		toolSystem: requestreview.SystemPrompt(true),
	}
}

// emitRequestReviewUpdate publishes a quiet EvRequestUpdated so connected web
// clients refresh live via SSE without firing push notifications or automations.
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
}
