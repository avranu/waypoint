package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/decide"
)

// jevModel is the decision model asked for; the gateway resolves it.
const jevModel = "jev-latest"

// jevTimeout bounds one decision; Jev answers in under a second.
const jevTimeout = 30 * time.Second

// decisionChatTimeout bounds one chat-model decision fallback call (free-reasoning
// or review_again chat fallback). Fast flash-lite models answer in 4–7s, while
// giving 60s avoids false 30.0s timeouts on slower free models (WP-2889).
const decisionChatTimeout = 60 * time.Second

// jevUnavailableMaxWait caps the escalating cooldown when /v1/systemone
// persistently reports jevModelUnavailable or 5xx outages (WP-2714, WP-2889).
const jevUnavailableMaxWait = 6 * time.Hour

const (
	// jevFailThreshold is how many consecutive non-cancelled /v1/systemone
	// failures trip a temporary cooldown so outages don't hammer /systemone
	// for 30s on every decision call.
	jevFailThreshold = 3
	// jevFailCooldown is the initial cooldown duration after tripping the
	// consecutive-failure circuit breaker; persistent outages escalate via
	// jevOutageWait up to jevUnavailableMaxWait (WP-2889).
	jevFailCooldown = 10 * time.Minute
)

// jevOutageWait returns the escalating cooldown for repeated /v1/systemone
// 5xx/timeout outage trips: 10m -> 30m -> 1h -> 2h -> 6h (WP-2889).
func jevOutageWait(streak int) time.Duration {
	switch {
	case streak <= 1:
		return jevFailCooldown
	case streak == 2:
		return 30 * time.Minute
	case streak == 3:
		return time.Hour
	case streak == 4:
		return 2 * time.Hour
	default:
		return jevUnavailableMaxWait
	}
}

// jevRetryAfterWait computes the cooldown when /v1/systemone returns a 5xx/429
// with an explicit Retry-After header. Streak 1 caps at maxBusyWait (1h) so
// transient outages recover promptly (WP-2159); consecutive failures escalate
// both cap and floor up to jevUnavailableMaxWait (6h) so persistent multi-hour
// outages stop probing every hour forever.
func jevRetryAfterWait(streak int, ra time.Duration) time.Duration {
	var capDur, floorDur time.Duration
	switch {
	case streak <= 1:
		capDur = maxBusyWait
	case streak == 2:
		capDur = 2 * time.Hour
		floorDur = jevOutageWait(streak)
	default:
		capDur = jevUnavailableMaxWait
		floorDur = jevOutageWait(streak)
	}
	wait := ra
	if wait < floorDur {
		wait = floorDur
	}
	if wait > capDur {
		wait = capDur
	}
	return wait
}

// jevDegraded reports whether the gateway's jev-latest decision endpoint has
// an active outage/unavailable streak (and no local WAYPOINT_DECIDE_URL
// override), so multi-sample callers like decideAgain probe with a single
// request before fanning out parallel samples.
func (s *Service) jevDegraded(ctx context.Context) bool {
	if strings.TrimSpace(s.cfg.DecideURL) != "" {
		return false
	}
	id := s.gatewayWith(ctx, GatewayDecide)
	return id != 0 && s.modelUnavailableStreak(id, jevModel) > 0
}

// jevUnavailableWait returns the cooldown duration for the nth consecutive
// jevModelUnavailable response from /v1/systemone: 15m on the first failure
// for fast recovery on transient blips, escalating 1h -> 2h -> 6h when the
// endpoint stays broken (WP-2714).
func jevUnavailableWait(streak int) time.Duration {
	switch {
	case streak <= 1:
		return stockQuotaWait
	case streak == 2:
		return time.Hour
	case streak == 3:
		return 2 * time.Hour
	default:
		return jevUnavailableMaxWait
	}
}

// decideNeedsChatFallback reports whether task needs Service.decide to fall
// back to the generic free-reasoning chat classifier when fast decision
// backends (local WAYPOINT_DECIDE_URL or gateway /v1/systemone) fail or are
// parked. Callers that already run their own structured chat classifier or
// chat fallback behind Service.decide ("task_safety" for issue/request/drift
// screening, and "review_again") return false so a broken or parked jev-latest
// fails fast instead of burning an extra chat call (WP-2714).
func decideNeedsChatFallback(task string) bool {
	switch task {
	case "review_again", "task_safety":
		return false
	default:
		return true
	}
}

// jevQuestion is one typed question: "noul" (yes or no) with instructions,
// or "choice" among criteria (a name for each answer, and what it means).
type jevQuestion struct {
	Type         string             `json:"type"`
	Instructions string             `json:"instructions,omitempty"`
	Criteria     map[string]*string `json:"criteria,omitempty"`
}

// jevAnswer is Jev's answer to one question. Noul is the probability of yes.
type jevAnswer struct {
	Type          string             `json:"type"`
	Noul          float64            `json:"noul"`
	Choice        string             `json:"choice"`
	Confidence    float64            `json:"confidence"`
	Probabilities map[string]float64 `json:"probabilities"`
}

// deciderLLM is an LLM client that can reach a gateway's decision model.
type deciderLLM interface {
	Decide(ctx context.Context, p *AIProvider, model, state string, questions map[string]jevQuestion) (map[string]jevAnswer, string, error)
}

// errNoDecider: no decision model is set up.
var errNoDecider = decide.ErrNoDecider

// Decide asks the gateway's decision model questions about state, and
// returns the answers and the versioned model that gave them.
func (c *httpLLM) Decide(ctx context.Context, p *AIProvider, model, state string, questions map[string]jevQuestion) (map[string]jevAnswer, string, error) {
	var out struct {
		Model   string               `json:"model"`
		Answers map[string]jevAnswer `json:"answers"`
		Usage   struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			InputTokens      int64 `json:"input_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			OutputTokens     int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	body := map[string]any{"model": model, "state": state, "questions": questions}
	if err := c.call(ctx, p, http.MethodPost, "/systemone", body, &out); err != nil {
		return nil, "", err
	}
	inTok := out.Usage.PromptTokens
	if inTok == 0 {
		inTok = out.Usage.InputTokens
	}
	outTok := out.Usage.CompletionTokens
	if outTok == 0 {
		outTok = out.Usage.OutputTokens
	}
	usageSinkOf(ctx).addTokens(inTok, outTok)
	for q := range questions {
		if _, ok := out.Answers[q]; !ok {
			return nil, "", fmt.Errorf("the decision model left %q unanswered", q)
		}
	}
	if out.Model == "" {
		out.Model = model
	}
	return out.Answers, out.Model, nil
}

// checkProbabilities refuses answers whose probabilities aren't probabilities.
// Every caller weighs by them (an expected score, a mean over several
// asks, a threshold), so one out of range moves a decision by more than
// any answer could: a 5 where 0.5 was meant outvotes eight other asks. The
// ask failed, as any other malformed reply; nothing is clamped into a
// number the model didn't give.
func checkProbabilities(ans map[string]jevAnswer) error {
	ok := func(p float64) bool { return p >= 0 && p <= 1+1e-9 }
	for q, a := range ans {
		if !ok(a.Noul) || !ok(a.Confidence) {
			return fmt.Errorf("the decision model answered %q with a probability out of range", q)
		}
		for k, p := range a.Probabilities {
			if !ok(p) {
				return fmt.Errorf("the decision model gave %q's answer %q a probability of %v", q, k, p)
			}
		}
	}
	return nil
}

// decisionSuffix marks a task's decision-model requests apart from its chat
// requests, in metrics and in the gateway's waits.
const decisionSuffix = "/decision"

// decide asks the configured decision chain (WP-ADR171) questions about state
// for task: local WAYPOINT_DECIDE_URL first, then the gateway's /v1/systemone
// (jev-latest), and — for decision-only callers without their own chat
// fallback (decideNeedsChatFallback, e.g. nitpicks) — the free reasoning
// classifier fallback (WP-2714). Callers with their own structured chat
// classifier behind decide (task_safety and review_again) skip free-reasoning
// so a broken or cooled-down jev-latest fails fast into the caller's single
// chat screen. The model is named as runAI names one ("LLM gateway · jev-1.14.0").
// errNoDecider when no backend is set up.
func (s *Service) decide(ctx context.Context, task, state string, questions map[string]jevQuestion) (map[string]jevAnswer, string, error) {
	dqs := make(map[string]decide.Question, len(questions))
	for k, q := range questions {
		dqs[k] = decide.Question{
			Type:         decide.QuestionType(q.Type),
			Instructions: q.Instructions,
			Criteria:     q.Criteria,
		}
	}

	var backends []decide.Decider
	if strings.TrimSpace(s.cfg.DecideURL) != "" {
		local, err := s.configuredDecider()
		if err != nil {
			s.log.WarnContext(ctx, "configure decision endpoint", "task", task, "err", err)
		} else if local != nil {
			backends = append(backends, local)
		}
	}

	var reasoning decide.Decider
	needChatFallback := decideNeedsChatFallback(task)
	if needChatFallback && s.LLM != nil {
		if freeChain, err := s.decisionFreeChain(ctx); err != nil {
			s.log.WarnContext(ctx, "resolve free decision chain", "task", task, "err", err)
		} else if len(freeChain) > 0 {
			reasoning = decide.NewReasoningClassifierAdapter("free-reasoning", false, func(rctx context.Context, system, prompt string, _ map[string]any, out any) (string, int64, int64, error) {
				rctx, sink := withUsageSink(withGatewayRouting(aiContext(rctx, task+decisionSuffix), alignmentFreeRouting()))
				loadAlignmentSchemas()
				used, _, err := s.runDecisionChatChain(rctx, freeChain, system, prompt, alignmentClassifierSchema, out, decisionChatTimeout)
				tin, tout := sink.tokens()
				usageSinkOf(ctx).addTokens(tin, tout)
				if err != nil {
					return "", tin, tout, err
				}
				return used.Model, tin, tout, nil
			})
		}
	}

	if _, ok := s.LLM.(deciderLLM); ok && s.gatewayWith(ctx, GatewayDecide) != 0 {
		backends = append(backends, &gatewayJevDecider{s: s, task: task, hasChainFallback: reasoning != nil})
	}
	if reasoning != nil {
		backends = append(backends, reasoning)
	}

	chain := decide.NewChainDecider(decide.ChainConfig{AllowPaid: true}, backends...)
	resp, err := chain.Decide(aiContext(ctx, task+decisionSuffix), decide.Request{
		State:     state,
		Questions: dqs,
	})
	if err != nil {
		return nil, "", err
	}
	ans := make(map[string]jevAnswer, len(resp.Answers))
	for k, a := range resp.Answers {
		ans[k] = jevAnswer{
			Type:          a.Type,
			Noul:          a.Noul,
			Choice:        a.Choice,
			Confidence:    a.Confidence,
			Probabilities: a.Probabilities,
		}
	}
	model := resp.Model
	if model == "" {
		model = resp.Backend
	} else if resp.Backend != "" && resp.Backend != "gateway-jev" && !strings.Contains(model, " · ") {
		model = resp.Backend + " · " + model
	}
	return ans, model, nil
}

// gatewayJevDecider adapts Service.decideGateway (the gateway's /v1/systemone)
// to decide.Decider for Service.decide's ChainDecider.
type gatewayJevDecider struct {
	s                *Service
	task             string
	hasChainFallback bool
}

func (g *gatewayJevDecider) Name() string { return "gateway-jev" }
func (g *gatewayJevDecider) Paid() bool   { return true }

func (g *gatewayJevDecider) Decide(ctx context.Context, req decide.Request) (*decide.Response, error) {
	jqs := make(map[string]jevQuestion, len(req.Questions))
	for k, q := range req.Questions {
		jqs[k] = jevQuestion{
			Type:         string(q.Type),
			Instructions: q.Instructions,
			Criteria:     q.Criteria,
		}
	}
	cctx, sink := withUsageSink(ctx)
	start := time.Now()
	ans, model, err := g.s.decideGateway(cctx, g.task, req.State, jqs, g.hasChainFallback)
	tin, tout := sink.tokens()
	if err != nil {
		return nil, err
	}
	out := make(map[string]decide.Answer, len(ans))
	for k, a := range ans {
		out[k] = decide.Answer{
			Type:          a.Type,
			Noul:          a.Noul,
			Choice:        a.Choice,
			Confidence:    a.Confidence,
			Probabilities: a.Probabilities,
		}
	}
	return &decide.Response{
		Model:      model,
		Backend:    g.Name(),
		Paid:       true,
		Answers:    out,
		TokensIn:   tin,
		TokensOut:  tout,
		DurationMS: time.Since(start).Milliseconds(),
		Chunks:     1,
	}, nil
}

type jevBurstKey struct{}

// jevBurst deduplicates failures from a single parallel sampling wave (such as
// decideAgain's concurrent samples) even if one goroutine fails fast before
// siblings finish gatewayWith/aiProvider and snapshot jevFailureEpoch (5747.2).
type jevBurst struct{ counted atomic.Bool }

func withJevBurst(ctx context.Context) context.Context {
	return context.WithValue(ctx, jevBurstKey{}, &jevBurst{})
}

// decideGateway asks the gateway's /v1/systemone decision model directly.
// Callers should use Service.decide (which chains configured local, gateway,
// and free-reasoning fallbacks via decide.ChainDecider).
func (s *Service) decideGateway(ctx context.Context, task, state string, questions map[string]jevQuestion, hasChainFallback bool) (map[string]jevAnswer, string, error) {
	callerHasChat := !decideNeedsChatFallback(task)
	d, ok := s.LLM.(deciderLLM)
	id := s.gatewayWith(ctx, GatewayDecide)
	if !ok || id == 0 {
		return nil, "", errNoDecider
	}
	failEpoch := s.jevFailureEpoch(id)
	p, err := s.aiProvider(ctx, id)
	if err != nil {
		return nil, "", err
	}
	ctx = aiContext(ctx, task+decisionSuffix)
	if w := s.aiWait(ctx, id, jevModel); w != nil {
		return nil, "", w
	}
	cctx, cancel := context.WithTimeout(ctx, jevTimeout)
	defer cancel()
	cctx, usage := withUsageSink(cctx)
	start := time.Now()
	ans, model, err := d.Decide(cctx, p, jevModel, state, questions)
	tin, tout := usage.tokens()
	usageSinkOf(ctx).addTokens(tin, tout)
	if err == nil {
		err = checkProbabilities(ans)
	}
	aiRequests.WithLabelValues(task+decisionSuffix, resultLabel(err)).Inc()
	call := aiCall{task: task + decisionSuffix, pid: id, model: model, outcome: "ok", err: err, ms: time.Since(start).Milliseconds(),
		sent: usage.sent.Load(), status: int(usage.status.Load()), tokensIn: tin, tokensOut: tout}
	if call.model == "" {
		call.model = jevModel
	}
	if err != nil {
		call.outcome = classifyModelError(err)
		if ctx.Err() != nil {
			call.outcome = "cancelled"
		}
	}
	s.recordAICall(ctx, call)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", err
		}
		var le *llmError
		if errors.As(err, &le) && !le.dailyQuota() && le.retryAfter > 0 && le.retryAfter <= maxGatewayWait &&
			(le.status == http.StatusTooManyRequests || le.status >= 500) {
			s.resetJevFailures(id)
			until, wait, streak, parked := s.parkModelUnavailable(id, jevModel, "", task+decisionSuffix, func(streak int) time.Duration {
				return jevRetryAfterWait(streak, le.retryAfter)
			})
			s.parkAsk(id, jevModel, prioritySurplus, task+decisionSuffix, until)
			if parked {
				if le.retryAfter > wait {
					s.log.InfoContext(ctx, "capped long gateway Retry-After", "task", task+decisionSuffix, "models", jevModel, "requested", le.retryAfter, "capped", wait, "streak", streak)
				}
				s.log.InfoContext(ctx, "the AI gateway asked to wait", "task", task+decisionSuffix, "models", jevModel, "priority", "", "streak", streak, "until", until.UTC().Format(time.RFC3339))
			}
			return nil, "", &aiWaitError{until: until, why: "busy"}
		}
		if w := s.noteWait(ctx, id, jevModel, err); w != nil {
			s.resetJevFailures(id)
			return nil, "", w
		}
		if errors.As(err, &le) && jevModelUnavailable(le) {
			s.resetJevFailures(id)
			until, wait, streak, parked := s.parkModelUnavailable(id, jevModel, "", task+decisionSuffix, jevUnavailableWait)
			s.parkAsk(id, jevModel, prioritySurplus, task+decisionSuffix, until)
			if parked {
				switch {
				case hasChainFallback:
					s.log.InfoContext(ctx, "decision model unavailable; cooling down and failing over", "task", task, "model", jevModel, "streak", streak, "wait", wait.String(), "until", until.UTC().Format(time.RFC3339), "err", err)
				case callerHasChat:
					s.log.InfoContext(ctx, "decision model unavailable; cooling down (caller uses its own chat fallback)", "task", task, "model", jevModel, "streak", streak, "wait", wait.String(), "until", until.UTC().Format(time.RFC3339), "err", err)
				default:
					s.log.WarnContext(ctx, "decision model unavailable; cooling down", "task", task, "model", jevModel, "streak", streak, "wait", wait.String(), "until", until.UTC().Format(time.RFC3339), "err", err)
				}
			}
			return nil, "", &aiWaitError{until: until, why: "busy"}
		}
		if !isJevOutageError(err) {
			// A non-outage error (e.g. malformed answer or 400 validation) broke
			// the consecutive outage streak; reset so non-consecutive outages
			// never trip the breaker (Audit #5630.8).
			s.resetJevFailures(id)
			return nil, "", err
		}
		if s.modelUnavailableStreak(id, jevModel) > 0 || s.noteJevFailure(ctx, id, failEpoch) >= jevFailThreshold {
			s.resetJevFailures(id)
			until, wait, streak, parked := s.parkModelUnavailable(id, jevModel, "", task+decisionSuffix, jevOutageWait)
			// Park both normal and surplus priorities so background surplus
			// decisions do not keep hammering a tripped /v1/systemone endpoint
			// (Audit #5629.4).
			s.parkAsk(id, jevModel, prioritySurplus, task+decisionSuffix, until)
			if parked {
				switch {
				case hasChainFallback:
					s.log.InfoContext(ctx, "decision model failing repeatedly; cooling down and failing over", "task", task, "model", jevModel, "streak", streak, "wait", wait.String(), "until", until.UTC().Format(time.RFC3339), "err", err)
				case callerHasChat:
					s.log.InfoContext(ctx, "decision model failing repeatedly; cooling down (caller uses its own chat fallback)", "task", task, "model", jevModel, "streak", streak, "wait", wait.String(), "until", until.UTC().Format(time.RFC3339), "err", err)
				default:
					s.log.WarnContext(ctx, "decision model failing repeatedly; cooling down", "task", task, "model", jevModel, "streak", streak, "wait", wait.String(), "until", until.UTC().Format(time.RFC3339), "err", err)
				}
			}
			return nil, "", &aiWaitError{until: until, why: "busy"}
		}
		return nil, "", err
	}
	s.resetModelUnavailable(id, jevModel)
	s.resetJevFailures(id)
	s.log.Info("AI decision", "task", task, "model", model, "ms", time.Since(start).Milliseconds())
	return ans, p.Name + " · " + model, nil
}

// isJevOutageError reports transient gateway/transport outage errors from
// /v1/systemone (timeouts, HTTP 5xx/408/429, or network errors). Auth/route
// failures (401/403/404) and prompt/answer validation errors (400/422) are
// excluded so misconfiguration errors surface directly instead of parking
// jev-latest as a transient outage (Audit #5629.3).
func isJevOutageError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var le *llmError
	if errors.As(err, &le) {
		return le.status >= 500 ||
			le.status == http.StatusTooManyRequests ||
			le.status == http.StatusRequestTimeout
	}
	var ne net.Error
	return errors.As(err, &ne)
}

func (s *Service) jevFailureEpoch(pid int64) uint64 {
	b := &s.aib
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.jevFails[pid].epoch
}

// noteJevFailure records a transient /v1/systemone outage for pid and returns
// the current consecutive failure streak. Concurrent in-flight calls that
// started before an earlier failure or reset already bumped the epoch — or
// siblings sharing a jevBurst wave context even if one failed fast before
// another snapshotted the epoch (5747.2) — belong to one burst and do not
// double-count toward jevFailThreshold.
func (s *Service) noteJevFailure(ctx context.Context, pid int64, startEpoch uint64) int {
	b := &s.aib
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.jevFails == nil {
		b.jevFails = map[int64]jevFailState{}
	}
	st := b.jevFails[pid]
	if burst, ok := ctx.Value(jevBurstKey{}).(*jevBurst); ok && burst.counted.Swap(true) {
		return st.count
	}
	if startEpoch < st.epoch {
		return st.count
	}
	st.count++
	st.epoch++
	b.jevFails[pid] = st
	return st.count
}

func (s *Service) resetJevFailures(pid int64) {
	b := &s.aib
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.jevFails == nil {
		b.jevFails = map[int64]jevFailState{}
	}
	st := b.jevFails[pid]
	st.count = 0
	st.epoch++
	b.jevFails[pid] = st
}

// jevModelUnavailable reports an error from /v1/systemone that will keep
// failing on every decision call until upstream billing or routing recovers:
// an upstream provider quota 429 without Retry-After (when the gateway key
// itself still has daily room, so noteWait left it unparked) or a 400 saying
// the decision model itself is unsupported or unknown.
func jevModelUnavailable(le *llmError) bool {
	if le.dailyQuota() {
		return true
	}
	b := strings.ToLower(le.body)
	if le.status == http.StatusForbidden {
		if strings.Contains(b, jevModel) || strings.Contains(b, "may not use") {
			return true
		}
		typ, code, ok := le.envelope()
		return ok && (typ == "permission_error" || code == "permission") &&
			(strings.Contains(b, "model") || strings.Contains(b, "jev"))
	}
	if le.status != http.StatusBadRequest {
		return false
	}
	if !strings.Contains(b, "model") {
		return false
	}
	return strings.Contains(b, "does not support") || strings.Contains(b, "not supported") ||
		strings.Contains(b, "unknown model") || strings.Contains(b, "not found")
}

// decisionFreeChain resolves the free chat fallback chain for decision-only
// callers (e.g. nitpicks). When the chain relies on the gateway's generic
// "free" route and the gateway supports GatewayRoutes, it prepends the faster
// extract/judge purpose so short-deadline decisions route to fast flash-lite
// models instead of slow 397B models that time out (WP-2889).
func (s *Service) decisionFreeChain(ctx context.Context) ([]ChainModel, error) {
	chain, err := s.alignmentFreeChain(ctx)
	if err != nil || len(chain) == 0 {
		return chain, err
	}
	routeGW := s.gatewayWith(ctx, GatewayRoutes)
	if routeGW == 0 {
		return chain, nil
	}
	judge := ChainModel{ProviderID: routeGW, Model: gatewayJudgePurpose}
	if slices.Contains(chain, judge) {
		return chain, nil
	}
	for i, cm := range chain {
		if cm.CLI == "" && cm.ProviderID == routeGW && strings.EqualFold(strings.TrimSpace(cm.Model), gatewayFreeRoute) {
			out := make([]ChainModel, 0, len(chain)+1)
			out = append(out, chain[:i]...)
			out = append(out, judge)
			out = append(out, chain[i:]...)
			return out, nil
		}
	}
	return chain, nil
}

// runDecisionChatChain runs a decision chat fallback chain with WP_JUDGE_EXCLUDE
// applied and route-level cooldown for stalling or repeatedly failing models
// (e.g. slow 397B models timing out on decision calls). If excluding cooling
// models leaves no model at the bar or 400, it re-asks cleanly without the
// cooled list (WP-2889).
func (s *Service) runDecisionChatChain(ctx context.Context, chain []ChainModel, system, prompt string, schema map[string]any, out any, perCall time.Duration) (ChainModel, []ModelAttempt, error) {
	ctx = mergeGatewayExclude(ctx, gatewayJudgeExclude())
	exGW := s.gatewayWith(ctx, GatewayExclude)
	asksRoute := exGW != 0 && slices.ContainsFunc(chain, func(cm ChainModel) bool {
		return cm.CLI == "" && cm.ProviderID == exGW && (cm.Model == gatewayJudgePurpose || cm.Model == gatewaySafetyPurpose || cm.Model == gatewayFreeRoute)
	})
	plain := ctx
	var cooled []string
	if asksRoute {
		ctx, cooled = s.withCooling(ctx, exGW, gatewayJudgePurpose)
	}
	used, attempts, err := s.runChain(ctx, chain, system, prompt, schema, out, perCall)
	if asksRoute {
		s.coolStalls(ctx, exGW, gatewayJudgePurpose, chain, attempts)
		if len(cooled) > 0 && err != nil && ctx.Err() == nil && leftNoModel(exGW, chain, attempts) {
			u2, more, err2 := s.runChain(asReask(plain), chain, system, prompt, schema, out, perCall)
			attempts = append(attempts, more...)
			s.coolStalls(plain, exGW, gatewayJudgePurpose, chain, more)
			if err2 == nil {
				return u2, attempts, nil
			}
			return u2, attempts, err2
		}
	}
	return used, attempts, err
}
