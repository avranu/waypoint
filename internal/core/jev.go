package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// jevModel is the decision model asked for; the gateway resolves it.
const jevModel = "jev-latest"

// jevTimeout bounds one decision; Jev answers in under a second.
const jevTimeout = 30 * time.Second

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
var errNoDecider = errors.New("no decision model")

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

// decide asks the gateway's decision model questions about state for task. The
// model is named as runAI names one ("LLM gateway · jev-1.14.0"). errNoDecider
// when there is no LLM gateway.
func (s *Service) decide(ctx context.Context, task, state string, questions map[string]jevQuestion) (map[string]jevAnswer, string, error) {
	d, ok := s.LLM.(deciderLLM)
	id := s.gatewayWith(ctx, GatewayDecide)
	if !ok || id == 0 {
		return nil, "", errNoDecider
	}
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
		if w := s.noteWait(ctx, id, jevModel, err); w != nil {
			return nil, "", w
		}
		var le *llmError
		if errors.As(err, &le) && jevModelUnavailable(le) {
			until := s.now().Add(stockQuotaWait)
			s.log.WarnContext(ctx, "decision model unavailable; cooling down", "task", task, "model", jevModel, "until", until.UTC().Format(time.RFC3339), "err", err)
			s.parkAsk(id, jevModel, priorityOf(ctx), task+decisionSuffix, until)
			return nil, "", &aiWaitError{until: until, why: "busy"}
		}
		return nil, "", err
	}
	s.log.Info("AI decision", "task", task, "model", model, "ms", time.Since(start).Milliseconds())
	return ans, p.Name + " · " + model, nil
}

// jevModelUnavailable reports an error from /v1/systemone that will keep
// failing on every decision call until upstream billing or routing recovers:
// an upstream provider quota 429 without Retry-After (when the gateway key
// itself still has daily room, so noteWait left it unparked), a 503 service
// unavailable that noteWait left unparked (e.g. missing or >24h faulty
// Retry-After) whose body reports decision candidates resting/unavailable, or
// a 400 saying the decision model itself is unsupported or unknown.
func jevModelUnavailable(le *llmError) bool {
	if le.dailyQuota() {
		return true
	}
	b := strings.ToLower(le.body)
	if le.status == http.StatusServiceUnavailable {
		return strings.Contains(b, "resting") || (strings.Contains(b, "decision") && strings.Contains(b, "unavailable"))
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
