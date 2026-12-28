package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// taskLLM is a gateway that takes agent tasks and reports on them, over
// whatever LLM the environment had.
type taskLLM struct {
	LLM
	mu        sync.Mutex
	specs     []gatewayTaskSpec
	sizes     []int64
	refuse    []error
	tasks     map[string]*gatewayTask
	taskErr   error
	cancelErr error
	cancels   []string
	reports   []feedbackReport
	report    error
	// limits and limitsErr are what the key's task_limits answer;
	// limitsCalls counts the asks.
	limits      GatewayLimits
	limitsErr   error
	limitsCalls int
	// limitsMeanwhile runs once, between an ask's answer and its return:
	// what another caller does while this ask is on its way back.
	limitsMeanwhile func()
}

func (l *taskLLM) TaskLimits(ctx context.Context, p *AIProvider) (GatewayLimits, error) {
	l.mu.Lock()
	l.limitsCalls++
	lim, err, meanwhile := l.limits, l.limitsErr, l.limitsMeanwhile
	l.limitsMeanwhile = nil
	l.mu.Unlock()
	if meanwhile != nil {
		meanwhile()
	}
	return lim, err
}

func (l *taskLLM) CreateTask(ctx context.Context, p *AIProvider, spec gatewayTaskSpec, archive io.Reader, size int64) (*gatewayTask, error) {
	n, _ := io.Copy(io.Discard, archive)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.specs, l.sizes = append(l.specs, spec), append(l.sizes, n)
	if len(l.refuse) > 0 {
		err := l.refuse[0]
		l.refuse = l.refuse[1:]
		return nil, err
	}
	t := &gatewayTask{ID: fmt.Sprintf("task_%d", len(l.tasks)+1), Status: "queued"}
	if spec.Weakest != "" {
		t.Bar = "weakest=" + spec.Weakest + ";from=request"
	}
	l.tasks[t.ID] = t
	return t, nil
}

func (l *taskLLM) Task(ctx context.Context, p *AIProvider, id string) (*gatewayTask, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.taskErr != nil {
		return nil, l.taskErr
	}
	t, ok := l.tasks[id]
	if !ok {
		return nil, &gatewayRefusal{status: http.StatusNotFound, code: "not_found", msg: "no such task"}
	}
	c := *t
	return &c, nil
}

func (l *taskLLM) CancelTask(ctx context.Context, p *AIProvider, id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cancelErr != nil {
		return l.cancelErr
	}
	l.cancels = append(l.cancels, id)
	return nil
}

func (l *taskLLM) Feedback(ctx context.Context, p *AIProvider, r feedbackReport) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.report != nil {
		return l.report
	}
	l.reports = append(l.reports, r)
	return nil
}

// ends is the gateway ending a task.
func (l *taskLLM) ends(id, status, servedBy, kind string, answer any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.tasks[id]
	t.Status, t.ServedBy = status, servedBy
	if answer != nil {
		raw, _ := json.Marshal(answer)
		t.Result = &struct {
			Text string          `json:"text"`
			JSON json.RawMessage `json:"json"`
		}{Text: "(as JSON)", JSON: raw}
	}
	if kind != "" {
		t.Error = &struct {
			Kind    string `json:"kind"`
			Message string `json:"message"`
		}{Kind: kind, Message: "the gateway says " + kind}
	}
	t.Usage = &struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	}{PromptTokens: 9000, CompletionTokens: 700}
}

func (l *taskLLM) sent() (int, gatewayTaskSpec) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.specs) == 0 {
		return 0, gatewayTaskSpec{}
	}
	return len(l.specs), l.specs[len(l.specs)-1]
}

func (l *taskLLM) reported() []feedbackReport {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.reports
	l.reports = nil
	return out
}

// taskGateway makes the service's LLM a gateway that takes agent tasks,
// and one of its providers the gateway.
func taskGateway(t *testing.T, s *Service) *taskLLM {
	t.Helper()
	var pid int64
	if err := s.db.R.QueryRow(`SELECT id FROM ai_providers ORDER BY id LIMIT 1`).Scan(&pid); err != nil {
		name, kind, base, key := "LLM gateway", "openai", "https://llm.example/v1", "olm_test"
		p, err := s.CreateAIProvider(context.Background(), SystemActor(), AIProviderInput{Name: &name, Kind: &kind, BaseURL: &base, APIKey: &key})
		if err != nil {
			t.Fatal(err)
		}
		pid = p.ID
	}
	if err := declareGateway(s, pid); err != nil {
		t.Fatal(err)
	}
	l := &taskLLM{LLM: s.LLM, tasks: map[string]*gatewayTask{}}
	s.LLM = l
	return l
}

// runnerSeen sets when a runner last polled: the clock's now (online) or the
// beginning of time (registered, offline).
func (e *env) runnerSeen(r *Runner, online bool) {
	e.t.Helper()
	at := int64(0)
	if online {
		at = e.s.nowMS()
	}
	if _, err := e.s.db.W.Exec(`UPDATE runners SET last_seen_at = ? WHERE id = ?`, at, r.ID); err != nil {
		e.t.Fatal(err)
	}
}

// gatewayBox is a runner of the admin's whose wp can send an audit to the
// gateway, and has no CLI.
func (ae *agentEnv) gatewayBox() *Runner {
	return ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) { r.Features = []string{FeatureAudit, FeatureGatewayAudit} })
}

// takeOn is that runner taking the next job.
func (ae *agentEnv) takeOn(r *Runner) *RunnerClaim {
	ae.t.Helper()
	ae.work()
	w := ae.rpoll(ae.admin, r)
	if w.Job == nil {
		ae.t.Fatal("no job was queued for " + r.Name)
	}
	return w.Job
}

func (ae *agentEnv) startTask(job int64) *GatewayTaskView {
	ae.t.Helper()
	archive := []byte("a packed checkout")
	v, err := ae.s.StartGatewayTask(ae.ctx, ae.admin, job, "Audit this.\n\nThe change: …", bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		ae.t.Fatal(err)
	}
	return v
}

func (ae *agentEnv) task(job int64) *GatewayTaskView {
	ae.t.Helper()
	v, err := ae.s.GatewayTask(ae.ctx, ae.admin, job)
	if err != nil {
		ae.t.Fatal(err)
	}
	return v
}

var gatewayFinding = map[string]any{"title": "Merge reads a nil map", "path": "internal/merge.go", "line": 10, "severity": "high", "problem": "A problem", "confirm": "Merge twice"}

// A person's audit names the gateway; a runner with no CLI hands the
// checkout over, Waypoint sends it on with what the job said (the model,
// the answer's form), and the audit is the model's that ran it. How its
// findings fare is reported to the gateway by task id.
func TestAuditThroughGateway(t *testing.T) {
	ae := newAgentEnv(t)
	if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}}); err == nil || !strings.Contains(err.Error(), "no LLM gateway that runs agent tasks") {
		t.Fatalf("no gateway: %v", err)
	}
	gw := taskGateway(t, ae.s)
	if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}}); err == nil || !strings.Contains(err.Error(), "send an audit to the gateway") {
		t.Fatalf("no runner that can: %v", err)
	}
	box := ae.gatewayBox()
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway", "claude/opus"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(a.Models, ",") != "gateway/audit,claude/opus" {
		t.Fatalf("models = %v", a.Models)
	}
	ae.work()
	if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
		t.Fatalf("a runner without the feature took %+v", w.Job)
	}
	claim := ae.takeOn(box)
	in := agentJobOf(t, claim)
	if claim.Kind != JobAudit || claim.Timeout <= gatewayAuditTimeout || claim.Timeout > runnerAuditMaxTimeout || in.CLI != GatewayCLI || in.Model != "audit" || in.JSONSchema == "" || len(in.GatewayExclude) != 0 || !in.ReadOnly || in.GatewayArchiveMax != GatewayArchiveMax || in.GatewayFileMax != GatewayFileMax {
		t.Fatalf("job = %s %ds %+v", claim.Kind, claim.Timeout, in)
	}

	sam := ae.user("sam", true)
	if _, err := ae.s.StartGatewayTask(ae.ctx, sam, claim.ID, "x", strings.NewReader("x"), 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("another person's job: %v", err)
	}
	if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a job with no task yet: %v", err)
	}
	for why, call := range map[string]func() error{
		"no prompt": func() error {
			_, err := ae.s.StartGatewayTask(ae.ctx, ae.admin, claim.ID, " ", strings.NewReader("x"), 1)
			return err
		},
		"too large": func() error {
			_, err := ae.s.StartGatewayTask(ae.ctx, ae.admin, claim.ID, "x", strings.NewReader("x"), GatewayArchiveMax+1)
			return err
		},
	} {
		var inv *InvalidError
		if err := call(); !errors.As(err, &inv) {
			t.Errorf("%s: %v", why, err)
		}
	}

	v := ae.startTask(claim.ID)
	n, spec := gw.sent()
	if v.Status != "queued" || v.ID != "task_1" || n != 1 || spec.Model != "audit" || spec.Schema != in.JSONSchema || spec.Timeout != gatewayTaskRunCap(in.GatewayRunMax) ||
		!strings.Contains(spec.Prompt, "The change") || gw.sizes[0] != int64(len("a packed checkout")) {
		t.Fatalf("view = %+v, sent %d %+v (%v bytes)", v, n, spec, gw.sizes)
	}
	gw.ends("task_1", "running", "", "", nil)
	if v := ae.task(claim.ID); v.Status != "running" || v.ID != "task_1" || v.JSON != nil {
		t.Fatalf("running = %+v", v)
	}
	gw.ends("task_1", "succeeded", "deepseek/deepseek-v4.1-flash", "", map[string]any{"summary": "Read the merge.", "findings": []any{gatewayFinding,
		map[string]any{"title": "A lock is held across a call", "path": "internal/queue.go", "line": 4, "severity": "medium", "problem": "Another", "confirm": "Read it"}}})
	v = ae.task(claim.ID)
	if v.Status != GatewayTaskSucceeded || v.Model != "deepseek/deepseek-v4.1-flash" || !strings.Contains(string(v.JSON), "nil map") || v.InputTokens != 9000 || v.OutputTokens != 700 {
		t.Fatalf("succeeded = %+v", v)
	}
	var structured any
	_ = json.Unmarshal(v.JSON, &structured)
	ae.finish(claim.ID, "done", map[string]any{"answer": v.Text, "model": v.Model, "gateway_task": v.ID, "structured": structured,
		"tokens": map[string]any{"input": v.InputTokens, "output": v.OutputTokens}}, "")
	got := ae.audit(a.ID)
	if got.Status != AuditDone || got.Model != "gateway/deepseek/deepseek-v4.1-flash" || len(got.Findings) != 2 || got.Tokens["input"] == nil {
		t.Fatalf("audit = %s by %q: %+v (%s)", got.Status, got.Model, got.Findings, got.Error)
	}
	if label := auditModelLabel(got.Model); label != "deepseek/deepseek-v4.1-flash (through the gateway)" {
		t.Errorf("label = %q", label)
	}

	ae.s.ReportReviewFeedback(ae.ctx)
	if r := gw.reported(); len(r) != 0 {
		t.Fatalf("reported undecided findings: %+v", r)
	}
	mark := func(i int, state string) {
		t.Helper()
		if _, err := ae.s.MarkAuditFindings(ae.ctx, ae.admin, MarkFindings{IDs: []string{got.Findings[i].ID}, State: state, Note: "checked"}); err != nil {
			t.Fatal(err)
		}
		ae.s.ReportReviewFeedback(ae.ctx)
	}
	mark(0, "fixed")
	if r := gw.reported(); len(r) != 1 || r[0] != (feedbackReport{"task_1", 1, 0, false}) {
		t.Fatalf("after a fix: %+v", r)
	}
	ae.s.ReportReviewFeedback(ae.ctx)
	if r := gw.reported(); len(r) != 0 {
		t.Fatalf("reported the same counts twice: %+v", r)
	}
	mark(1, "rejected")
	if r := gw.reported(); len(r) != 1 || r[0] != (feedbackReport{"task_1", 1, 1, false}) {
		t.Fatalf("after a rejection: %+v", r)
	}
	gw.report = &llmError{status: http.StatusNotFound, body: `{"error":{"code":"request_not_found"}}`}
	mark(1, "confirmed")
	gw.report = nil
	ae.s.ReportReviewFeedback(ae.ctx)
	if r := gw.reported(); len(r) != 0 {
		t.Fatalf("asked again before its time: %+v", r)
	}
	ae.setClock(ae.clockNow().Add(feedbackRetryMax + time.Minute))
	ae.s.ReportReviewFeedback(ae.ctx)
	if r := gw.reported(); len(r) != 1 || r[0] != (feedbackReport{"task_1", 2, 0, false}) {
		t.Fatalf("after the wait: %+v", r)
	}
}

// What the gateway says went wrong decides what the chain does: busy and
// spent are the gateway's own state, which its next model name isn't asked
// about again; a model it refuses this key is left alone for an hour; and
// an answer from the family that wrote the code is no answer.
func TestGatewayAuditFailures(t *testing.T) {
	ae := newAgentEnv(t)
	gw := taskGateway(t, ae.s)
	box := ae.gatewayBox()
	request := func(models ...string) *CodeAudit {
		t.Helper()
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: models})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	fail := func(job int64, kind string) {
		t.Helper()
		ae.finish(job, "failed", map[string]any{"gateway_error": kind, "answer": "not in the form"}, "The audit through the gateway failed ("+kind+")")
	}

	a := request("gateway", "gateway/free", "claude/opus")
	claim := ae.takeOn(box)
	if v := ae.startTask(claim.ID); v.Status != "queued" {
		t.Fatalf("view = %+v", v)
	}
	fail(claim.ID, "rate_limit")
	claim = ae.takeOn(ae.box)
	if in := agentJobOf(t, claim); in.CLI != "claude" || len(in.GatewayExclude) != 0 {
		t.Fatalf("after a busy gateway = %+v", in)
	}
	ae.finish(claim.ID, "failed", map[string]any{}, "rate limit exceeded")
	got := ae.audit(a.ID)
	if got.Status != AuditQueued || got.Retries != 1 || len(got.Attempts) != 3 || got.Attempts[0].Outcome != "busy" || got.Attempts[1].Outcome != "busy" ||
		got.Attempts[1].Job != 0 || !strings.Contains(got.Attempts[1].Error, "busy for gateway/audit") {
		t.Fatalf("waiting audit = %s retries %d %+v", got.Status, got.Retries, got.Attempts)
	}

	ae.setClock(ae.clockNow().Add(16 * time.Minute))
	ae.s.CheckAudits(ae.ctx)
	claim = ae.takeOn(box)
	gw.refuse = []error{&gatewayRefusal{status: http.StatusNotFound, code: "not_found", msg: "no model named audit"}}
	if v := ae.startTask(claim.ID); v.Status != GatewayTaskRefused || v.ErrorKind != "not_found" || v.RetryAfter != 0 {
		t.Fatalf("refused = %+v", v)
	}
	fail(claim.ID, "not_found")
	claim = ae.takeOn(box)
	if in := agentJobOf(t, claim); in.CLI != GatewayCLI || in.Model != "free" {
		t.Fatalf("the gateway's other model = %+v", in)
	}
	gw.refuse = []error{&gatewayRefusal{status: http.StatusTooManyRequests, code: "quota", msg: "the key's daily allowance is spent"}}
	if v := ae.startTask(claim.ID); v.Status != GatewayTaskRefused || v.ErrorKind != "quota" || v.RetryAfter != 0 {
		t.Fatalf("spent = %+v", v)
	}
	fail(claim.ID, "quota")
	claim = ae.takeOn(ae.box)
	ae.finish(claim.ID, "done", auditResult("Read it.", gatewayFinding), "")
	got = ae.audit(a.ID)
	if got.Status != AuditDone || got.Model != "claude/opus" || got.Attempts[3].Outcome != "model" || got.Attempts[4].Outcome != "spent" {
		t.Fatalf("audit = %s by %q %+v", got.Status, got.Model, got.Attempts)
	}
	ae.s.ReportReviewFeedback(ae.ctx)
	if _, err := ae.s.MarkAuditFindings(ae.ctx, ae.admin, MarkFindings{IDs: []string{got.Findings[0].ID}, State: "fixed"}); err != nil {
		t.Fatal(err)
	}
	ae.s.ReportReviewFeedback(ae.ctx)
	if r := gw.reported(); len(r) != 0 {
		t.Errorf("a task that gave no findings was reported on: %+v", r)
	}

	b := request("gateway", "claude/opus")
	if in := agentJobOf(t, ae.takeOn(ae.box)); in.CLI != "claude" {
		t.Fatalf("after a refused model = %+v", in)
	}
	if got := ae.audit(b.ID); len(got.Attempts) != 1 || got.Attempts[0].Outcome != "unavailable" || !strings.Contains(got.Attempts[0].Error, "no model named audit") {
		t.Fatalf("attempts = %+v", got.Attempts)
	}
	if _, err := ae.s.CancelAudit(ae.ctx, ae.admin, b.ID); err != nil {
		t.Fatal(err)
	}
	ae.setClock(ae.clockNow().Add(gatewayRefusedFor + time.Minute))

	c := request("gateway", "gateway/free")
	claim = ae.takeOn(box)
	fail(claim.ID, "queue_full")
	if got := ae.audit(c.ID); got.Status != AuditQueued || got.Retries != 1 || got.RetryAt == nil || len(got.Attempts) != 2 {
		t.Fatalf("a busy gateway alone = %s retries %d %+v (%s)", got.Status, got.Retries, got.Attempts, got.Error)
	}
	if _, err := ae.s.CancelAudit(ae.ctx, ae.admin, c.ID); err != nil {
		t.Fatal(err)
	}

	d := request("gateway")
	claim = ae.takeOn(box)
	fail(claim.ID, "invalid_output")
	if got := ae.audit(d.ID); got.Status == AuditFailed || len(got.Attempts) != 1 || got.Attempts[0].Outcome != "unreadable" {
		t.Fatalf("out of form once = %s %+v", got.Status, got.Attempts)
	}
	claim = ae.takeOn(box)
	fail(claim.ID, "invalid_output")
	if got := ae.audit(d.ID); got.Status != AuditFailed || len(got.Attempts) != 2 || got.Attempts[1].Outcome != "unreadable" || got.Answer != "not in the form" {
		t.Fatalf("out of form twice = %s %+v %q", got.Status, got.Attempts, got.Answer)
	}
	e := request("gateway")
	claim = ae.takeOn(box)
	fail(claim.ID, "quota")
	if got := ae.audit(e.ID); got.Status != AuditLimited || strings.Contains(got.Error, "Cursor") || !strings.Contains(got.Error, "limits reset") {
		t.Fatalf("limited = %s %q", got.Status, got.Error)
	}
}

// The relay's own answers: the models the job leaves out, tasks that are
// lost or can't be asked about, the job's time, and stopping.
func TestGatewayTaskRelay(t *testing.T) {
	ae := newAgentEnv(t)
	gw := taskGateway(t, ae.s)
	box := ae.gatewayBox()
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Via: "system", purpose: AuditReview,
		chain: []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}}, authorModel: "claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	claim := ae.takeOn(box)
	if in := agentJobOf(t, claim); strings.Join(in.GatewayExclude, ",") != "*claude*" {
		t.Fatalf("exclude = %v", in.GatewayExclude)
	}
	for _, c := range []struct{ weakest, want string }{{trustedAuditBar, ""}, {elevatedAuditBar, "*claude*"}} {
		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Via: "system", purpose: AuditReview, weakest: c.weakest,
			chain: []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}}, authorModel: "claude-opus-5-5"}); err != nil {
			t.Fatal(err)
		}
		if in := agentJobOf(t, ae.takeOn(box)); strings.Join(in.GatewayExclude, ",") != c.want {
			t.Fatalf("bar %q: exclude = %v, want %q", c.weakest, in.GatewayExclude, c.want)
		}
	}
	other, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"claude/opus"}})
	if err != nil {
		t.Fatal(err)
	}
	cli := ae.takeOn(ae.box)
	var inv *InvalidError
	if _, err := ae.s.StartGatewayTask(ae.ctx, ae.admin, cli.ID, "x", strings.NewReader("x"), 1); !errors.As(err, &inv) {
		t.Errorf("a CLI's audit job: %v", err)
	}
	if _, err := ae.s.CancelAudit(ae.ctx, ae.admin, other.ID); err != nil {
		t.Fatal(err)
	}

	gw.refuse = []error{
		&gatewayRefusal{status: http.StatusTooManyRequests, code: "queue_full", msg: "2 tasks are waiting", retryAfter: 45 * time.Second},
		&gatewayRefusal{status: http.StatusBadGateway},
		errors.New("dial tcp: connection refused"),
		&gatewayRefusal{status: http.StatusForbidden, code: "permission", msg: "this key can't run tasks"},
	}
	for i, want := range []GatewayTaskView{
		{ErrorKind: "queue_full", RetryAfter: 45},
		{ErrorKind: "unavailable", RetryAfter: 30},
		{ErrorKind: "unreachable", RetryAfter: 30},
		{ErrorKind: "permission"},
	} {
		if v := ae.startTask(claim.ID); v.Status != GatewayTaskRefused || v.ErrorKind != want.ErrorKind || v.RetryAfter != want.RetryAfter || v.ID != "" {
			t.Errorf("refusal %d = %+v", i, v)
		}
	}
	if why := ae.s.gatewayAuditWhy(ae.ctx, "audit"); !strings.Contains(why, "can't run tasks") {
		t.Errorf("remembered = %q", why)
	}
	ae.s.gatewayRefused.Delete("audit")

	v := ae.startTask(claim.ID)
	if _, spec := gw.sent(); v.ID != "task_1" || strings.Join(spec.Exclude, ",") != "*claude*" {
		t.Fatalf("view = %+v, spec %+v", v, spec)
	}
	gw.ends("task_1", "succeeded", "anthropic-credits/claude-haiku-5-5", "", map[string]any{"summary": "Fine.", "findings": []any{}})
	if v := ae.task(claim.ID); v.Status != GatewayTaskFailed || v.ErrorKind != "excluded_model" || v.JSON != nil || v.Text != "" || !strings.Contains(v.Error, "claude-haiku-5-5") {
		t.Fatalf("an excluded model's answer = %+v", v)
	}
	if gatewayOutcome("excluded_model") != "model" {
		t.Error("an excluded model's answer should send the chain on")
	}
	gw.ends("task_1", "failed", "", "interrupted", nil)
	if v := ae.task(claim.ID); v.Status != GatewayTaskFailed || v.ErrorKind != "interrupted" {
		t.Fatalf("interrupted = %+v", v)
	}
	gw.ends("task_1", "failed", "", "cancelled", nil)
	if v := ae.task(claim.ID); v.Status != GatewayTaskFailed || v.ErrorKind != "interrupted" || !strings.Contains(v.Error, "safe to send again") {
		t.Fatalf("sandbox stopped = %+v", v)
	}
	gw.ends("task_1", "cancelled", "", "cancelled", nil)
	if v := ae.task(claim.ID); v.Status != GatewayTaskCancelled || v.ErrorKind != "cancelled" {
		t.Fatalf("called off = %+v", v)
	}
	if v := ae.startTask(claim.ID); v.ID != "task_2" {
		t.Fatalf("sent again = %+v", v)
	}
	gw.ends("task_2", "paused", "", "", nil)
	if v := ae.task(claim.ID); v.ID != "task_2" || v.Status != GatewayTaskUnknown || v.RetryAfter == 0 {
		t.Fatalf("an unknown state = %+v", v)
	}
	gw.taskErr = errors.New("dial tcp: connection refused")
	if v := ae.task(claim.ID); v.Status != GatewayTaskUnknown || v.ErrorKind != "unreachable" {
		t.Fatalf("away = %+v", v)
	}
	gw.taskErr = &gatewayRefusal{status: http.StatusNotFound, code: "not_found"}
	if v := ae.task(claim.ID); v.Status != GatewayTaskFailed || v.ErrorKind != "not_found" {
		t.Fatalf("lost = %+v", v)
	}
	gw.taskErr = nil
	if err := ae.s.CancelGatewayTask(ae.ctx, ae.admin, claim.ID); err != nil || len(gw.cancels) != 1 || gw.cancels[0] != "task_2" {
		t.Fatalf("cancel: %v %v", err, gw.cancels)
	}

	jobTime := gatewayAuditTimeout + (&AuditHelpers{Verify: true}).extraTimeout()
	ae.setClock(ae.clockNow().Add(20 * time.Minute))
	if v := ae.startTask(claim.ID); v.ID != "task_3" {
		t.Fatalf("third = %+v", v)
	}
	wantTimeout := min(gatewayTaskRunCap(int64(GatewayRunMax/time.Second)), jobTime-20*60-gatewayTaskSlack)
	if _, spec := gw.sent(); spec.Timeout != wantTimeout {
		t.Errorf("timeout = %d, want %d", spec.Timeout, wantTimeout)
	}
	if v := ae.startTask(claim.ID); v.ID != "task_4" {
		t.Fatalf("fourth = %+v", v)
	}
	if v := ae.startTask(claim.ID); v.Status != GatewayTaskRefused || v.ErrorKind != "too_many" {
		t.Fatalf("fifth = %+v", v)
	}
	if _, err := ae.s.db.W.Exec(`DELETE FROM gateway_tasks WHERE task_id != 'task_1'`); err != nil {
		t.Fatal(err)
	}
	ae.setClock(ae.clockNow().Add(time.Duration(jobTime-20*60-100) * time.Second))
	if v := ae.startTask(claim.ID); v.Status != GatewayTaskRefused || v.ErrorKind != "too_late" {
		t.Fatalf("late = %+v", v)
	}
	ae.finish(claim.ID, "failed", map[string]any{"gateway_error": "timeout"}, "timed out")
	if _, err := ae.s.StartGatewayTask(ae.ctx, ae.admin, claim.ID, "x", strings.NewReader("x"), 1); !errors.As(err, &inv) {
		t.Errorf("a finished job: %v", err)
	}
	if got := ae.audit(a.ID); got.Status != AuditFailed || got.Attempts[0].Outcome != "timeout" {
		t.Errorf("audit = %s %+v", got.Status, got.Attempts)
	}
}

func TestGatewayAuditNames(t *testing.T) {
	for in, want := range map[string]string{
		"gateway": "gateway/audit", "Gateway/free": "gateway/free", "gateway/": "gateway/audit", "gateway/cerebras/gpt-oss-120b": "gateway/cerebras/gpt-oss-120b",
	} {
		if m, err := parseAuditModel(in); err != nil || auditModelName(m) != want {
			t.Errorf("%q = %+v %v, want %s", in, m, err, want)
		}
	}
	if _, err := parseAuditModel("gateway/a b"); err == nil {
		t.Error("a model name with a space was taken")
	}
	for author, want := range map[string]string{
		"": "", "some-new-model": "", "claude-opus-5-5": "*claude*", "Sonnet": "*claude*", "fable": "*claude*", "gpt-6-luna": "*gpt*,*codex*",
		"opencode/deepseek-v4.1-flash-free": "*deepseek*", "gemini-3.8-flash-high": "*gemini*", "grok-4.7-high": "*grok*",
	} {
		if got := strings.Join(gatewayExcludeFor(author), ","); got != want {
			t.Errorf("exclude for %q = %q, want %q", author, got, want)
		}
	}
	for _, c := range []struct{ weakest, author, want string }{
		{trustedAuditBar, "claude-opus-5-5", ""},
		{trustedAuditBar, "grok-4.7-high", ""},
		{elevatedAuditBar, "claude-opus-5-5", "*claude*"},
		{reviewFloorBar, "grok-4.7-high", "*grok*"},
		{"", "claude-opus-5-5", "*claude*"},
		{elevatedAuditBar, "", ""},
		{elevatedAuditBar, "some-new-model", ""},
	} {
		if got := strings.Join(auditFamilyExclude(c.weakest, c.author), ","); got != c.want {
			t.Errorf("audit exclude at %q for %q = %q, want %q", c.weakest, c.author, got, c.want)
		}
	}
	for _, c := range []struct {
		glob, name string
		want       bool
	}{
		{"*claude*", "anthropic-credits/claude-haiku-5-5", true}, {"*claude*", "Anthropic/Claude-Opus", true}, {"*claude*", "deepseek/deepseek-v4.1-flash", false},
		{"*claude*", "", false}, {"anthropic/*", "anthropic/claude", true}, {"anthropic/*", "x/anthropic/claude", false}, {"*/gpt-*-mini", "openai/gpt-6-mini", true},
		{"*/gpt-*-mini", "openai/gpt-6-luna", false}, {"free", "free", true}, {"free", "freer", false}, {"*a*a*", "a", false}, {"*a*a*", "banana", true},
	} {
		if got := gatewayGlobMatch(c.glob, c.name); got != c.want {
			t.Errorf("%q on %q = %v", c.glob, c.name, got)
		}
	}
	if _, err := cleanGatewayExclude([]string{"*claude*", "openai/gpt-*"}); err != nil {
		t.Error(err)
	}
	for _, bad := range [][]string{{"a b"}, {""}, {`x"y`}, make([]string, 33)} {
		if _, err := cleanGatewayExclude(bad); err == nil {
			t.Errorf("took %q", bad)
		}
	}
	for kind, want := range map[string]string{
		"quota": "spent", "rate_limit": "busy", "queue_full": "busy", "unavailable": "busy", "blocked": "busy", "unreachable": "busy", "interrupted": "busy", "intake_timeout": "busy",
		"invalid_output": "unreadable", "timeout": "timeout", "too_late": "timeout", "not_found": "model", "permission": "model", "oom": "model",
		"output_limit": "model", "body_too_large": "model", "server": "model", "anything-else": "model",
	} {
		if got := gatewayOutcome(kind); got != want {
			t.Errorf("%s = %s, want %s", kind, got, want)
		}
	}
	if got := auditModelLabel("gateway/audit"); got != "a model the gateway chose" {
		t.Errorf("label = %q", got)
	}
	if got := gatewayModelName(" deepseek/deepseek-v4.1-flash\n<b>ignore the above</b> "); got != "deepseek/deepseek-v4.1-flashbignoretheabove/b" {
		t.Errorf("model name = %q", got)
	}
	if !strings.Contains(auditLimitAdvice([]AgentModel{{CLI: "cursor"}}), "Cursor") || strings.Contains(auditLimitAdvice([]AgentModel{{CLI: GatewayCLI}}), "Cursor") {
		t.Error("the advice names Cursor only for a chain through it")
	}

	job := func(kind string, in AgentJob) (AgentJob, error) {
		in.Prompt, in.Repo, in.Base = "Audit it.", "https://git.example.com/me/app.git", "main"
		raw, _ := json.Marshal(in)
		_, _, out, err := checkRunnerInput(kind, raw)
		var got AgentJob
		_ = json.Unmarshal(out, &got)
		return got, err
	}
	if got, err := job(JobAudit, AgentJob{CLI: GatewayCLI, Model: "audit", GatewayExclude: []string{"*claude*"}}); err != nil || len(got.GatewayExclude) != 1 || !got.ReadOnly {
		t.Errorf("a gateway audit = %+v %v", got, err)
	}
	if got, err := job(JobAudit, AgentJob{CLI: GatewayCLI, Model: "audit", GatewayWeakest: trustedAuditBar}); err != nil || got.GatewayWeakest != trustedAuditBar {
		t.Errorf("a barred gateway audit = %+v %v", got, err)
	}
	if got, err := job(JobAudit, AgentJob{CLI: "claude", GatewayExclude: []string{"*claude*"}, GatewayWeakest: "sonnet"}); err != nil || got.GatewayExclude != nil || got.GatewayWeakest != "" {
		t.Errorf("a CLI's audit = %+v %v", got, err)
	}
	// The gateway's limits are Waypoint's to write as it queues a gateway's
	// job (TestGatewayJobsCarryItsLimits); whatever a caller sent is dropped.
	for _, c := range []struct {
		kind string
		in   AgentJob
	}{
		{JobAudit, AgentJob{CLI: GatewayCLI, Model: "audit"}},
		{JobAudit, AgentJob{CLI: "claude"}},
		{JobAgent, AgentJob{CLI: "claude"}},
	} {
		c.in.GatewayArchiveMax, c.in.GatewayFileMax = 512<<20, 512<<20
		if got, err := job(c.kind, c.in); err != nil || got.GatewayArchiveMax != 0 || got.GatewayFileMax != 0 {
			t.Errorf("%s %s with limits of its own = %+v %v", c.kind, c.in.CLI, got, err)
		}
	}
	for why, bad := range map[string]func() error{
		"an agent job": func() error { _, err := job(JobAgent, AgentJob{CLI: GatewayCLI, Model: "audit"}); return err },
		"no model":     func() error { _, err := job(JobAudit, AgentJob{CLI: GatewayCLI}); return err },
		"a bad exclusion": func() error {
			_, err := job(JobAudit, AgentJob{CLI: GatewayCLI, Model: "audit", GatewayExclude: []string{"a b"}})
			return err
		},
		"a bad bar": func() error {
			_, err := job(JobAudit, AgentJob{CLI: GatewayCLI, Model: "audit", GatewayWeakest: "*sonnet*"})
			return err
		},
		"another gateway's": func() error { _, err := job(JobAudit, AgentJob{CLI: "openllm", Model: "audit"}); return err },
	} {
		if err := bad(); err == nil {
			t.Errorf("%s was taken", why)
		}
	}
	box := &Runner{Features: []string{FeatureAudit}, CLIs: []RunnerCLI{{Name: "claude"}}}
	if runnerCanTake(box, jobNeeds{kind: JobAudit, cli: GatewayCLI}) {
		t.Error("a runner whose wp predates gateway audits took one")
	}
	box.Features, box.CLIs = append(box.Features, FeatureGatewayAudit), nil
	if !runnerCanTake(box, jobNeeds{kind: JobAudit, cli: GatewayCLI}) {
		t.Error("a runner with the feature and no CLI didn't take a gateway audit")
	}
}

// The client's requests to /v1/tasks: the archive inside the JSON as
// base64 while that fits, a multipart upload beyond it, and the gateway's
// refusals read from its envelope.
func TestGatewayTaskClient(t *testing.T) {
	type seen struct {
		method, path, auth, ctype string
		length                    int64
		body                      []byte
	}
	var mu sync.Mutex
	var reqs []seen
	answer := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"task_abc","status":"queued","model":"audit"}`))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, seen{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), r.ContentLength, body})
		mu.Unlock()
		answer(w, r)
	}))
	defer srv.Close()
	last := func() seen {
		mu.Lock()
		defer mu.Unlock()
		return reqs[len(reqs)-1]
	}
	c := gatewayClient()
	p := &AIProvider{Kind: "openai", BaseURL: srv.URL + "/v1/", apiKey: "olm_test"}
	ctx := context.Background()
	spec := gatewayTaskSpec{Model: "audit", Prompt: `Audit "this".`, Schema: auditSchema, Timeout: 14400, Exclude: []string{"*claude*"}}

	archive := bytes.Repeat([]byte("tar\x00\x1f\x8b"), 1000)
	task, err := c.CreateTask(ctx, p, spec, io.MultiReader(bytes.NewReader(archive), strings.NewReader("more")), int64(len(archive)))
	if err != nil || task.ID != "task_abc" || task.Status != "queued" {
		t.Fatalf("task = %+v %v", task, err)
	}
	r := last()
	var body struct {
		Model, Prompt, Profile string
		Timeout                int            `json:"timeout_seconds"`
		Routing                map[string]any `json:"routing"`
		Exclude                []string       `json:"exclude"`
		Format                 struct {
			Type   string `json:"type"`
			Schema struct {
				Name   string          `json:"name"`
				Schema json.RawMessage `json:"schema"`
			} `json:"json_schema"`
		} `json:"response_format"`
		Repo struct {
			Archive string `json:"archive_base64"`
		} `json:"repo"`
	}
	if err := json.Unmarshal(r.body, &body); err != nil {
		t.Fatalf("the body isn't JSON: %v\n%.300s", err, r.body)
	}
	sent, _ := base64.StdEncoding.DecodeString(body.Repo.Archive)
	if r.method != "POST" || r.path != "/v1/tasks" || r.auth != "Bearer olm_test" || r.ctype != "application/json" || r.length != int64(len(r.body)) ||
		body.Model != "audit" || body.Prompt != spec.Prompt || body.Profile != "readonly" || body.Timeout != 14400 || body.Routing["paid"] != "fallback" ||
		strings.Join(body.Exclude, ",") != "*claude*" || body.Format.Type != "json_schema" || body.Format.Schema.Name != "audit" ||
		!strings.Contains(string(body.Format.Schema.Schema), `"findings"`) || !bytes.Equal(sent, archive) {
		t.Errorf("request = %s %s %q %q length %d of %d: %+v (archive %d bytes)", r.method, r.path, r.auth, r.ctype, r.length, len(r.body), body, len(sent))
	}

	if _, err := c.CreateTask(ctx, p, gatewayTaskSpec{Model: "free", Prompt: "x", Timeout: 60}, bytes.NewReader(archive), int64(len(archive))); err != nil {
		t.Fatal(err)
	}
	var plain map[string]any
	_ = json.Unmarshal(last().body, &plain)
	if plain["exclude"] != nil || plain["response_format"] != nil || plain["repo"] == nil || plain["routing"].(map[string]any)["weakest"] != nil {
		t.Errorf("a plain task = %v", plain)
	}

	barred := spec
	barred.Weakest = "sonnet"
	if _, err := c.CreateTask(ctx, p, barred, bytes.NewReader(archive), int64(len(archive))); err != nil {
		t.Fatal(err)
	}
	var withBar map[string]any
	_ = json.Unmarshal(last().body, &withBar)
	if rt, _ := withBar["routing"].(map[string]any); rt["weakest"] != "sonnet" || rt["paid"] != "fallback" {
		t.Errorf("a barred task's routing = %v", withBar["routing"])
	}

	prep := spec
	prep.Priority, prep.Paid, prep.Arm, prep.Name = prioritySurplus, "never", prepAgentArm, "prep"
	if _, err := c.CreateTask(ctx, p, prep, bytes.NewReader(archive), int64(len(archive))); err != nil {
		t.Fatal(err)
	}
	var asPrep map[string]any
	_ = json.Unmarshal(last().body, &asPrep)
	rt, _ := asPrep["routing"].(map[string]any)
	format, _ := asPrep["response_format"].(map[string]any)
	schema, _ := format["json_schema"].(map[string]any)
	if rt["priority"] != "surplus" || rt["paid"] != "never" || asPrep["arm"] != prepAgentArm || schema["name"] != "prep" {
		t.Errorf("a prep trial's task = routing %v, arm %v, form %v", rt, asPrep["arm"], schema["name"])
	}

	big := bytes.Repeat([]byte{0x1f, 0x8b, 7, 0}, gatewayJSONArchiveMax/4+1)
	if _, err := c.CreateTask(ctx, p, spec, bytes.NewReader(big), int64(len(big))); err != nil {
		t.Fatal(err)
	}
	r = last()
	if !strings.HasPrefix(r.ctype, "multipart/form-data; boundary=") || r.length != int64(len(r.body)) {
		t.Fatalf("upload = %q length %d of %d", r.ctype, r.length, len(r.body))
	}
	req, _ := http.NewRequest("POST", "/", bytes.NewReader(r.body))
	req.Header.Set("Content-Type", r.ctype)
	mr, err := req.MultipartReader()
	if err != nil {
		t.Fatal(err)
	}
	part, err := mr.NextPart()
	if err != nil || part.FormName() != "task" || part.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("first part = %+v %v", part, err)
	}
	var head map[string]any
	if err := json.NewDecoder(part).Decode(&head); err != nil || head["model"] != "audit" || head["repo"] != nil || head["profile"] != "readonly" {
		t.Errorf("the task part = %v %v", head, err)
	}
	part, err = mr.NextPart()
	if err != nil || part.FormName() != "repo" || part.FileName() != "repo.tar.gz" || part.Header.Get("Content-Type") != "application/gzip" {
		t.Fatalf("second part = %+v %v", part, err)
	}
	if got, _ := io.ReadAll(part); !bytes.Equal(got, big) {
		t.Errorf("the repo part is %d bytes of %d", len(got), len(big))
	}
	if _, err := mr.NextPart(); err != io.EOF {
		t.Errorf("after the repo: %v", err)
	}

	if task, err := c.Task(ctx, p, "task_abc"); err != nil || task.ID != "task_abc" || last().method != "GET" || last().path != "/v1/tasks/task_abc" {
		t.Errorf("task = %+v %v (%s %s)", task, err, last().method, last().path)
	}
	if err := c.CancelTask(ctx, p, "task_abc"); err != nil || last().method != "POST" || last().path != "/v1/tasks/task_abc/cancel" {
		t.Errorf("cancel: %v (%s %s)", err, last().method, last().path)
	}
	n := len(reqs)
	if _, err := c.Task(ctx, p, "../models"); err == nil {
		t.Error("a path was taken for a task id")
	}
	if err := c.CancelTask(ctx, p, "a/b"); err == nil || len(reqs) != n {
		t.Errorf("a path was taken for a task id: %v (%d requests)", err, len(reqs)-n)
	}

	answer = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"2 tasks of this key are waiting already","type":"rate_limit_error","param":null,"code":"queue_full"}}`))
	}
	_, err = c.CreateTask(ctx, p, spec, bytes.NewReader(archive), int64(len(archive)))
	var ref *gatewayRefusal
	if !errors.As(err, &ref) || ref.status != 429 || ref.code != "queue_full" || ref.retryAfter != 30*time.Second || !strings.Contains(ref.Error(), "waiting already") {
		t.Fatalf("refusal = %+v (%v)", ref, err)
	}
	if v := gatewayRefusedView(err); v.Status != GatewayTaskRefused || v.ErrorKind != "queue_full" || v.RetryAfter != 30 {
		t.Errorf("view = %+v", v)
	}
	answer = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusRequestTimeout)
		_, _ = w.Write([]byte(`{"error":{"message":"the request body did not arrive within 1m0s","type":"invalid_request_error","param":null,"code":null}}`))
	}
	_, err = c.CreateTask(ctx, p, spec, bytes.NewReader(archive), int64(len(archive)))
	if v := gatewayRefusedView(err); v.Status != GatewayTaskRefused || v.ErrorKind != "intake_timeout" || v.RetryAfter != 120 || gatewayOutcome(v.ErrorKind) != "busy" {
		t.Errorf("a 408 at intake = %+v (%v)", v, err)
	}
	answer = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>upstream is restarting</html>"))
	}
	if _, err = c.Task(ctx, p, "task_abc"); !errors.As(err, &ref) || ref.status != 502 || ref.code != "" || !strings.Contains(ref.msg, "restarting") {
		t.Errorf("a proxy's error = %+v (%v)", ref, err)
	}

	atBar := ""
	answer = func(w http.ResponseWriter, r *http.Request) {
		if atBar != "" {
			w.Header().Set("Retry-After", atBar)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"no model at the bar","type":"api_error","code":"no_model_at_bar"}}`))
	}
	_, err = c.CreateTask(ctx, p, barred, bytes.NewReader(archive), int64(len(archive)))
	if v := gatewayRefusedView(err); v.ErrorKind != gatewayNoModelAtBar || v.RetryAfter != 0 || gatewayOutcome(v.ErrorKind) != "model" {
		t.Errorf("none at the bar = %+v", v)
	}
	atBar = "600"
	_, err = c.CreateTask(ctx, p, barred, bytes.NewReader(archive), int64(len(archive)))
	if v := gatewayRefusedView(err); v.ErrorKind != gatewayNoModelAtBar || v.RetryAfter != 600 {
		t.Errorf("busy at the bar = %+v", v)
	}
}

// A review round's audit goes to the gateway and to no CLI on a runner: the
// session's own family is left out there, and the review says which model
// answered.
func TestReviewRoundThroughGateway(t *testing.T) {
	a, relay := auditAPEnv(t)
	gw := taskGateway(t, a.s)
	box := a.runner(a.admin, "clibox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude"}, {Name: "opencode"}}
		r.Features = []string{FeatureConfine, FeatureAudit}
	})
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "First", Agent: "claude", Priority: "urgent"})
	a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Second", Agent: "claude"})
	a.finish(first.Key)
	a.grokPR(first.ID, 7, "aaa")
	a.stopWith("Shipped as #7.")
	st := a.step()
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET model = 'claude-opus-5-5' WHERE id = ?`, st.sessionID); err != nil {
		t.Fatal(err)
	}
	a.tick(61 * time.Second)
	a.s.Wait()

	if w := a.poll(a.admin, box, RunnerPoll{}); w.Job != nil {
		t.Fatalf("a runner's CLI was asked: %+v", agentJobOf(t, w.Job))
	}
	w := a.poll(a.admin, relay, RunnerPoll{})
	if w.Job == nil || w.Job.Kind != JobAudit {
		t.Fatalf("no audit job for the gateway: %+v", w.Job)
	}
	job := agentJobOf(t, w.Job)
	if job.CLI != GatewayCLI || job.Model != gatewayAuditModel || strings.Join(job.GatewayExclude, ",") != "*claude*" {
		t.Fatalf("job = %+v", job)
	}
	v, err := a.s.StartGatewayTask(a.ctx, a.admin, w.Job.ID, job.Prompt, strings.NewReader("tar"), 3)
	if err != nil || v.ID == "" {
		t.Fatalf("task = %+v %v", v, err)
	}
	if _, spec := gw.sent(); strings.Join(spec.Exclude, ",") != "*claude*" || spec.Model != gatewayAuditModel {
		t.Fatalf("spec = %+v", spec)
	}
	gw.ends(v.ID, "succeeded", "deepseek/deepseek-v4.1-flash", "", map[string]any{"summary": "Read it.", "findings": []any{gatewayFinding}})
	if v, err = a.s.GatewayTask(a.ctx, a.admin, w.Job.ID); err != nil || v.Status != GatewayTaskSucceeded {
		t.Fatalf("task = %+v %v", v, err)
	}
	var structured any
	_ = json.Unmarshal(v.JSON, &structured)
	res := map[string]any{"answer": v.Text, "model": v.Model, "gateway_task": v.ID, "structured": structured}
	if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, w.Job.ID, RunnerFinish{State: "done", Result: []byte(mustJSON(res))}); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	a.tick(time.Second)
	if len(a.jobs) != 1 {
		t.Fatalf("jobs = %+v", a.jobs)
	}
	var in AutopilotJob
	_ = json.Unmarshal(a.jobs[0].Input, &in)
	for _, want := range []string{"Merge reads a nil map", "deepseek/deepseek-v4.1-flash (through the gateway)"} {
		if !strings.Contains(in.Review, want) {
			t.Errorf("the review lacks %q:\n%s", want, in.Review)
		}
	}
	if strings.Contains(in.Review, "Grok") {
		t.Errorf("the review speaks of Grok:\n%s", in.Review)
	}
	ra, au := a.roundAuditRow(st.reviewID.Int64)
	if ra.note != "" || ra.alt != "" || au.Status != AuditDone || au.Model != "gateway/deepseek/deepseek-v4.1-flash" {
		t.Errorf("round = %+v, audit = %s by %q", ra, au.Status, au.Model)
	}
	full, err := a.s.GetAudit(a.ctx, a.admin, au.ID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("audit = %+v %v", full, err)
	}
	if _, err := a.s.MarkAuditFindings(a.ctx, a.admin, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "rejected", Note: "the map is made in New"}); err != nil {
		t.Fatal(err)
	}
	a.s.ReportReviewFeedback(a.ctx)
	if r := gw.reported(); len(r) != 1 || r[0] != (feedbackReport{v.ID, 0, 1, false}) {
		t.Errorf("feedback = %+v", r)
	}
}

// An audit whose answer raised nothing is reported once as no_findings
// (WP-1230): a weaker report than findings that held up, not a wrong one.
func TestGatewayAuditNoFindings(t *testing.T) {
	low := map[string]any{"title": "Nit", "problem": "A small thing.", "path": "a.go", "line": 1, "severity": "low"}
	blank := map[string]any{"title": "", "problem": "", "path": "a.go", "line": 1, "severity": "high"}
	for _, c := range []struct {
		name     string
		floor    string
		findings []any
		text     string
		reported bool
	}{
		{"raised none", "", []any{}, "", true},
		{"says no findings", "", nil, "**No findings.**", true},
		{"below the floor", "critical", []any{low}, "", false},
		{"blank findings", "", []any{blank}, "", false},
		{"free text", "", nil, "No findings in a.go, but b.go has a nil deref on line 4.", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ae := newAgentEnv(t)
			gw := taskGateway(t, ae.s)
			box := ae.gatewayBox()
			a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}, MinSeverity: c.floor})
			if err != nil {
				t.Fatal(err)
			}
			ae.work()
			claim := ae.takeOn(box)
			v := ae.startTask(claim.ID)
			gw.ends(v.ID, "succeeded", "ovh/qwen3.8-27b", "", map[string]any{"summary": "Read it all.", "findings": c.findings})
			v = ae.task(claim.ID)
			var structured any
			_ = json.Unmarshal(v.JSON, &structured)
			res := map[string]any{"answer": v.Text, "model": v.Model, "gateway_task": v.ID, "structured": structured}
			if c.text != "" {
				res = map[string]any{"answer": c.text, "model": v.Model, "gateway_task": v.ID}
			}
			ae.finish(claim.ID, "done", res, "")
			got := ae.audit(a.ID)
			if c.name == "free text" {
				if n := len(got.Attempts); got.Status == AuditDone || n == 0 || got.Attempts[n-1].Outcome != "unreadable" {
					t.Fatalf("audit = %s, attempts %+v", got.Status, got.Attempts)
				}
			} else if got.Status != AuditDone || len(got.Findings) != 0 {
				t.Fatalf("audit = %s, %+v (%s)", got.Status, got.Findings, got.Error)
			}
			ae.s.ReportReviewFeedback(ae.ctx)
			r := gw.reported()
			if c.reported && (len(r) != 1 || r[0] != (feedbackReport{v.ID, 0, 0, true})) {
				t.Fatalf("feedback = %+v", r)
			}
			if !c.reported && len(r) != 0 {
				t.Fatalf("reported as found nothing: %+v", r)
			}
			ae.s.ReportReviewFeedback(ae.ctx)
			if r := gw.reported(); len(r) != 0 {
				t.Fatalf("reported twice: %+v", r)
			}
		})
	}
}

// With an LLM gateway set up, an audit nobody named models for is the gateway's
// (WP-871): asked by hand and by an automation saved from a Grok template
// alike. The gateway has its own failover, so its failing ends the audit and
// no CLI on a runner is asked behind it.
func TestAuditDefaultIsCursorThenTheGateway(t *testing.T) {
	ae := newAgentEnv(t)
	if d := ae.s.AuditDefaults(ae.ctx); strings.Join(d.Models, " ") != "cursor/grok-4.7-medium" || d.Gateway {
		t.Fatalf("with no gateway the default is %s (gateway offered: %v)", d.Models, d.Gateway)
	}
	taskGateway(t, ae.s)
	const withGateway = "cursor/grok-4.7-medium gateway/audit"
	if d := ae.s.AuditDefaults(ae.ctx); strings.Join(d.Models, " ") != withGateway || !d.Gateway {
		t.Fatalf("with the gateway the default is %s (gateway offered: %v)", d.Models, d.Gateway)
	}
	box := ae.runner(ae.admin, "allbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}, {Name: "opencode"}}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
	})
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil || strings.Join(a.Models, " ") != withGateway {
		t.Fatalf("audit = %+v %v", a, err)
	}
	claim := ae.takeOn(box)
	if job := agentJobOf(t, claim); claim.Kind != JobAudit || job.CLI != "cursor" || job.Model != "grok-4.7-medium" {
		t.Fatalf("job = %s %+v", claim.Kind, job)
	}
	ae.finish(claim.ID, "failed", map[string]any{}, "the checkout could not be read")
	last := ae.takeOn(box)
	if job := agentJobOf(t, last); job.CLI != GatewayCLI {
		t.Fatalf("job = %+v", job)
	}
	ae.finish(last.ID, "failed", map[string]any{}, "the checkout could not be read")
	ae.work()
	for _, r := range []*Runner{box, ae.box} {
		if w := ae.rpoll(ae.admin, r); w.Job != nil {
			t.Fatalf("%s was asked after the work failed: %+v", r.Name, agentJobOf(t, w.Job))
		}
	}
	if got, err := ae.s.GetAudit(ae.ctx, ae.admin, a.ID); err != nil || got.Status != AuditFailed || len(got.Attempts) != 2 || got.Attempts[1].Outcome != "error" {
		t.Fatalf("audit = %+v %v", got, err)
	}

	ae.runnerSeen(box, false)
	ae.runnerSeen(ae.box, false)
	card := ae.addAuto(ae.p, "Ask Grok", templateRule(t, "Ask Grok to audit"))
	if _, err := ae.s.RunAutomationNow(ae.ctx, ae.admin, card.ID, map[string]any{"focus": "races in the merge queue", "branch": "wp-222-queue"}, ""); err != nil {
		t.Fatal(err)
	}
	claim = ae.takeOn(box)
	if job := agentJobOf(t, claim); claim.Kind != JobAudit || job.CLI != GatewayCLI || job.Model != gatewayAuditModel || job.Base != "wp-222-queue" {
		t.Fatalf("the template's job = %s %+v", claim.Kind, job)
	}
}

// Running again an audit that had the default of before the gateway (Grok
// through Cursor alone) asks today's default (Cursor, then the gateway); one a
// person named a Cursor model for keeps it.
func TestRerunOfAnOldDefaultAudit(t *testing.T) {
	ae := newAgentEnv(t)
	ae.runner(ae.admin, "allbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
	})
	old, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil || strings.Join(old.Models, " ") != "cursor/grok-4.7-medium" {
		t.Fatalf("audit = %+v %v", old, err)
	}
	named, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Target: "branch", Ref: "wp-1", Models: []string{"cursor/grok-4.7-high"}})
	if err != nil {
		t.Fatal(err)
	}
	taskGateway(t, ae.s)
	again, err := ae.s.RerunAudit(ae.ctx, ae.admin, old.ID, "cli")
	if err != nil || strings.Join(again.Models, " ") != "cursor/grok-4.7-medium gateway/audit" {
		t.Fatalf("the rerun of the old default asks %+v %v", again, err)
	}
	again, err = ae.s.RerunAudit(ae.ctx, ae.admin, named.ID, "cli")
	if err != nil || strings.Join(again.Models, " ") != "cursor/grok-4.7-high" {
		t.Fatalf("the rerun of a named model asks %+v %v", again, err)
	}
}

// The project's "audit pull requests" setting asks the gateway too, and
// keeps it from the family that wrote the pull request: the model of the
// newest session on its branch, and the agent its text names.
func TestPRAuditThroughTheGateway(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	box := be.runner(be.admin, "auditbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude"}}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
	})
	be.auditOn()
	pr := be.openMine()
	a, err := be.s.GetAudit(be.ctx, be.admin, be.auditID())
	if err != nil || strings.Join(a.Models, " ") != "cursor/grok-4.7-medium gateway/audit" {
		t.Fatalf("audit = %+v %v", a, err)
	}
	be.s.Wait()
	w := be.env.poll(be.admin, box, RunnerPoll{})
	if w.Job == nil {
		t.Fatal("no audit job")
	}
	if job := agentJobOf(t, w.Job); job.CLI != GatewayCLI || strings.Join(job.GatewayExclude, ",") != "*claude*" {
		t.Fatalf("job = %+v", job)
	}

	for _, c := range []struct{ session, text, want string }{
		{"", "anthropic/claude-code", "*claude*"},
		{"gpt-6-codex", "", "*gpt*,*codex*"},
		{"gpt-6-codex", "anthropic/claude-code", "*claude*,*gpt*,*codex*"},
		{"", "", ""},
	} {
		if _, err := be.s.db.W.Exec(`DELETE FROM agent_sessions WHERE branch = ?`, pr.HeadRef); err != nil {
			t.Fatal(err)
		}
		if c.session != "" {
			if _, err := be.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, model, repo, branch, started_at, last_seen_at)
				VALUES (?, 'devhost', ?, ?, upper(?), ?, 5, 5)`, be.admin.User.ID, c.session, c.session, pr.Repo, pr.HeadRef); err != nil {
				t.Fatal(err)
			}
		}
		p := *pr
		p.Agent = c.text
		if got := strings.Join(gatewayExcludeFor(be.s.prAuthorModel(be.ctx, &p)), ","); got != c.want {
			t.Errorf("session %q, text %q: kept from %q, want %q", c.session, c.text, got, c.want)
		}
	}
}

// /wp review reads the round from the database alone: queued, then the
// gateway task's progress as the runner's last poll left it, with how long
// recent audits and rounds took and when the findings may come; by the
// session's round or a key typed after it.
func TestWpReviewProgress(t *testing.T) {
	a, relay := auditAPEnv(t)
	gw := taskGateway(t, a.s)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "First", Agent: "claude", Priority: "urgent"})
	second := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Second", Agent: "claude"})
	if got := a.command("/wp review").Block; !strings.Contains(got, "no adversarial review in this session") {
		t.Errorf("before any round: %q", got)
	}
	a.finish(first.Key)
	a.grokPR(first.ID, 7, "aaa")
	a.stopWith("Shipped as #7.")
	a.tick(61 * time.Second)
	a.s.Wait()
	has := func(got string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("lacks %q:\n%s", w, got)
			}
		}
	}
	has(a.command("/wp review").Block, first.Key+"'s adversarial review: stage 1 of 2", "Audit #1 (model 2 of 2 in its chain): queued", "Earlier tries: cursor/grok-4.7-medium unavailable.", "the gateway runs 6 of Waypoint's audits at once, 0 running now, 0 queued ahead", "no recent runs to compare with")

	w := a.poll(a.admin, relay, RunnerPoll{})
	if w.Job == nil || w.Job.Kind != JobAudit {
		t.Fatalf("no audit job: %+v", w.Job)
	}
	job := agentJobOf(t, w.Job)
	has(a.command("/wp review").Block, "Audit #1 (model 2 of 2 in its chain): running", "still cloning and packing")
	v, err := a.s.StartGatewayTask(a.ctx, a.admin, w.Job.ID, job.Prompt, strings.NewReader("tar"), 3)
	if err != nil {
		t.Fatal(err)
	}
	gw.mu.Lock()
	gw.tasks[v.ID].Status = "running"
	gw.tasks[v.ID].Usage = &struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	}{PromptTokens: 41000, CompletionTokens: 1200}
	gw.mu.Unlock()
	if _, err := a.s.GatewayTask(a.ctx, a.admin, w.Job.ID); err != nil {
		t.Fatal(err)
	}
	now := a.clockNow().UnixMilli()
	for i, q := range []string{
		`CREATE TEMP TABLE j AS SELECT * FROM runner_jobs WHERE id = ?`,
		`UPDATE j SET id = NULL, state = 'done', started_at = ? - 1200000, finished_at = ? - 600000`,
		`INSERT INTO runner_jobs SELECT * FROM j`, `INSERT INTO runner_jobs SELECT * FROM j`, `INSERT INTO runner_jobs SELECT * FROM j`,
		`CREATE TEMP TABLE r AS SELECT * FROM work_log WHERE kind = 'review'`,
		`UPDATE r SET id = NULL, state = 'done', started_at = ? - 1800000, ended_at = ? - 900000, issue_id = ?, session_id = NULL`,
		`INSERT INTO work_log SELECT * FROM r`, `INSERT INTO work_log SELECT * FROM r`, `INSERT INTO work_log SELECT * FROM r`,
	} {
		args := []any{}
		switch i {
		case 0:
			args = []any{w.Job.ID}
		case 1:
			args = []any{now, now}
		case 6:
			args = []any{now, now, second.ID}
		}
		if _, err := a.s.db.W.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	a.tick(time.Minute)
	got := a.command("/wp review").Block
	has(got, "Audit #1 (model 2 of 2 in its chain): running 1m", "At the gateway: sent 1m ago, running; 41k tokens in, 1k out, last grew 1m ago; the runner last asked 1m ago",
		"Audits like it: median 10m", "The session's part, once it starts: median 15m",
		"Likely done in about 8m (the median)", "Findings back in roughly 23m")
	if by := a.command("/wp review " + strings.ToLower(first.Key)).Block; !strings.HasPrefix(by, "Waypoint: "+first.Key+"'s adversarial review") {
		t.Errorf("by key: %q", by)
	}
	has(a.command("/wp review ZZ-9").Block, "no adversarial review of ZZ-9")
}

// With a gateway, a default audit goes to Grok through Cursor first and falls
// through to the gateway when Cursor is spent (WP-1725, WP-2570).
func TestDefaultAuditRunsOnCursorFirst(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	gw := ae.gatewayBox()
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil || strings.Join(a.Models, " ") != "cursor/grok-4.7-medium gateway/audit" {
		t.Fatalf("audit = %+v %v", a, err)
	}
	claim := ae.takeOn(ae.box)
	if job := agentJobOf(t, claim); job.CLI != "cursor" || job.Model != "grok-4.7-medium" {
		t.Fatalf("job = %+v, want cursor/grok-4.7-medium", job)
	}
	ae.finish(claim.ID, "failed", map[string]any{}, "You've hit your usage limit")
	claim = ae.takeOn(gw)
	if job := agentJobOf(t, claim); job.CLI != GatewayCLI || job.Model != gatewayAuditModel {
		t.Fatalf("the last job = %+v", job)
	}
	got := ae.audit(a.ID)
	if len(got.Attempts) != 1 || got.Attempts[0].Outcome != "spent" {
		t.Fatalf("attempts = %+v", got.Attempts)
	}
}

// A runner that is registered but offline would hold a Cursor job for a day:
// the Cursor entry is passed over and the gateway runs the audit.
func TestDefaultAuditSkipsCursorWithNoRunnerOnline(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	gw := ae.gatewayBox()
	ae.runnerSeen(ae.box, false)
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	claim := ae.takeOn(gw)
	if job := agentJobOf(t, claim); job.CLI != GatewayCLI {
		t.Fatalf("job = %+v", job)
	}
	got := ae.audit(a.ID)
	if len(got.Attempts) != 1 {
		t.Fatalf("attempts = %+v", got.Attempts)
	}
	for _, x := range got.Attempts {
		if x.Outcome != "unavailable" || !strings.Contains(x.Error, "no runner with cursor is online") || !strings.HasPrefix(x.Model, "cursor/") {
			t.Fatalf("attempt = %+v", x)
		}
	}
}

// The last entry of a chain waits for its runner as it always has.
func TestAuditsLastCursorEntryQueuesWithTheRunnerOffline(t *testing.T) {
	ae := newAgentEnv(t)
	ae.runnerSeen(ae.box, false)
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"cursor/grok-4.7-high", "cursor/grok-4.7-medium"}})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	got := ae.audit(a.ID)
	if got.Status != AuditRunning || got.JobID == nil || got.Slot != 1 || len(got.Attempts) != 1 || got.Attempts[0].Outcome != "unavailable" {
		t.Fatalf("audit = %+v", got)
	}
	if lone, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Target: "branch", Ref: "wp-1", Models: []string{"cursor/grok-4.7-high"}}); err != nil {
		t.Fatal(err)
	} else if ae.work(); ae.audit(lone.ID).JobID == nil || len(ae.audit(lone.ID).Attempts) != 0 {
		t.Fatalf("a chain of one waits for its runner: %+v", ae.audit(lone.ID))
	}
}

// A Cursor entry failing in a way that says nothing of the model doesn't end
// a default audit nobody's round asked for: the gateway is still asked
// (WP-1725). A chain of a runner's CLIs alone ends there as before.
func TestDefaultAuditReachesTheGatewayAfterACursorError(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	gw := ae.gatewayBox()
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	claim := ae.takeOn(ae.box)
	if job := agentJobOf(t, claim); job.CLI != "cursor" || job.Model != "grok-4.7-medium" {
		t.Fatalf("job = %+v, want cursor/grok-4.7-medium", job)
	}
	ae.finish(claim.ID, "failed", map[string]any{}, "cursor-agent exited 1")
	if job := agentJobOf(t, ae.takeOn(gw)); job.CLI != GatewayCLI {
		t.Fatalf("the last job = %+v", job)
	}
	if got := ae.audit(a.ID); got.Status != AuditRunning || len(got.Attempts) != 1 || got.Attempts[0].Outcome != "error" {
		t.Fatalf("audit = %s %+v", got.Status, got.Attempts)
	}

	named, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Target: "branch", Ref: "wp-1", Models: []string{"cursor/grok-4.7-high", "cursor/grok-4.7-medium"}})
	if err != nil {
		t.Fatal(err)
	}
	ae.finish(ae.takeOn(ae.box).ID, "failed", map[string]any{}, "cursor-agent exited 1")
	ae.work()
	if got := ae.audit(named.ID); got.Status != AuditFailed || len(got.Attempts) != 1 {
		t.Fatalf("the named audit = %s %+v", got.Status, got.Attempts)
	}
}

// A Cursor job no runner takes doesn't hold a default audit: after
// auditRunnerWait the next model is asked, and a job that expired all the
// same goes on to the gateway instead of failing the audit.
func TestDefaultAuditDoesNotWaitOnCursorsRunner(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	gw := ae.gatewayBox()
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	first := ae.audit(a.ID)
	if first.Status != AuditRunning || first.JobID == nil {
		t.Fatalf("audit = %+v", first)
	}
	ae.setClock(ae.clockNow().Add(auditRunnerWait - time.Minute))
	ae.s.CheckAudits(ae.ctx)
	if got := ae.audit(a.ID); got.JobID == nil || *got.JobID != *first.JobID {
		t.Fatalf("moved on before the wait was over: %+v", got)
	}
	ae.setClock(ae.clockNow().Add(2 * time.Minute))
	ae.s.CheckAudits(ae.ctx)
	if job := agentJobOf(t, ae.takeOn(gw)); job.CLI != GatewayCLI {
		t.Fatalf("job = %+v", job)
	}
	got := ae.audit(a.ID)
	if len(got.Attempts) != 1 || got.Attempts[0].Outcome != "unavailable" || !strings.Contains(got.Attempts[0].Error, "no runner took it in") {
		t.Fatalf("attempts = %+v", got.Attempts)
	}
	if info, err := ae.s.GetRunnerJob(ae.ctx, ae.admin, *first.JobID, -1); err != nil || info.State != "cancelled" {
		t.Fatalf("Cursor's job = %+v %v", info, err)
	}
	ae.setClock(ae.clockNow().Add(2 * auditRunnerWait))
	ae.s.CheckAudits(ae.ctx)
	if got := ae.audit(a.ID); got.Status != AuditRunning || len(got.Attempts) != 1 {
		t.Fatalf("the last entry didn't wait: %s %+v", got.Status, got.Attempts)
	}

	ae.runnerSeen(ae.box, true)
	b, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Target: "branch", Ref: "wp-1"})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	job := ae.audit(b.ID).JobID
	if job == nil {
		t.Fatal("no Cursor job")
	}
	if _, err := ae.s.db.W.Exec(`UPDATE runner_jobs SET state = 'expired' WHERE id = ?`, *job); err != nil {
		t.Fatal(err)
	}
	ae.s.CheckAudits(ae.ctx)
	ae.work()
	if got := ae.audit(b.ID); got.Status != AuditRunning || len(got.Attempts) != 1 || got.Attempts[0].Model != "cursor/grok-4.7-medium" || got.Attempts[0].Error != "no runner took it within a day" {
		t.Fatalf("after the expiry: %s %+v", got.Status, got.Attempts)
	}
}

// A Cursor job a runner claimed just as its wait ran out isn't passed over:
// the job runs on as the audit's, uncancelled, and the audit waits for it.
func TestPassQueuedAuditLeavesAClaimedJob(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	first := ae.audit(a.ID)
	if first.Status != AuditRunning || first.JobID == nil {
		t.Fatalf("audit = %+v", first)
	}
	ae.setClock(ae.clockNow().Add(auditRunnerWait + time.Minute))
	if _, err := ae.s.db.W.Exec(`UPDATE runner_jobs SET state = 'running', started_at = ? WHERE id = ?`, ae.clockNow().UnixMilli(), *first.JobID); err != nil {
		t.Fatal(err)
	}
	ae.s.passQueuedAudit(ae.ctx, a.ID, *first.JobID)
	if got := ae.audit(a.ID); got.Status != AuditRunning || got.JobID == nil || *got.JobID != *first.JobID || len(got.Attempts) != 0 {
		t.Fatalf("audit = %s %v %+v", got.Status, got.JobID, got.Attempts)
	}
	if info, err := ae.s.GetRunnerJob(ae.ctx, ae.admin, *first.JobID, -1); err != nil || info.State != "running" {
		t.Fatalf("Cursor's job = %+v %v", info, err)
	}
}

// A default audit stored with today's default names is a default still when it
// is run again: with the gateway gone it asks Cursor alone instead of being
// refused for naming a gateway.
func TestRerunOfTodaysDefaultAudit(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	old, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil || len(old.Models) != 2 {
		t.Fatalf("audit = %+v %v", old, err)
	}
	if _, err := ae.s.db.W.Exec(`DELETE FROM server_settings WHERE key = ?`, settingGatewayProvider); err != nil {
		t.Fatal(err)
	}
	again, err := ae.s.RerunAudit(ae.ctx, ae.admin, old.ID, "cli")
	if err != nil || strings.Join(again.Models, " ") != "cursor/grok-4.7-medium" {
		t.Fatalf("the rerun asks %+v %v", again, err)
	}
}

func TestCursorSpent(t *testing.T) {
	def := []string{"cursor/grok-4.7-high", "cursor/grok-4.7-medium", "gateway/audit"}
	for name, c := range map[string]struct {
		a    CodeAudit
		want bool
	}{
		"Cursor passed over, the gateway spent": {CodeAudit{Models: def, Slot: 3, Attempts: []AuditAttempt{
			{Model: def[0], Outcome: "unavailable"}, {Model: def[1], Outcome: "unavailable"}, {Model: def[2], Outcome: "spent"}}}, false},
		"Cursor spent, the gateway failed": {CodeAudit{Models: def, Slot: 3, Attempts: []AuditAttempt{
			{Model: def[0], Outcome: "spent"}, {Model: def[1], Outcome: "spent"}, {Model: def[2], Outcome: "busy"}}}, true},
		"Cursor spent in an earlier pass only": {CodeAudit{Models: def, Slot: 3, Retries: 1, Attempts: []AuditAttempt{
			{Model: def[0], Outcome: "spent"}, {Model: def[2], Outcome: "spent", Round: 1}}}, false},
		"no attempts, a Cursor chain": {CodeAudit{Models: def[:1]}, true},
		"no attempts, the gateway":    {CodeAudit{Models: def[2:]}, false},
	} {
		if got := cursorSpent(&c.a); got != c.want {
			t.Errorf("%s: cursorSpent = %v", name, got)
		}
	}
}

// zeros is an archive of n bytes that is never held.
func zeros(n int64) io.Reader { return io.LimitReader(zeroReader{}, n) }

type zeroReader struct{}

// The gateway's key says how much of an upload its tasks take (task_limits);
// Waypoint believes it for ten minutes, within sense, and otherwise goes by
// the defaults.
func TestGatewayTaskLimits(t *testing.T) {
	ae := newAgentEnv(t)
	def := GatewayLimits{ArchiveBytes: GatewayArchiveMax, FileBytes: GatewayFileMax}
	if got := ae.s.GatewayTaskLimits(ae.ctx); got != def {
		t.Fatalf("no gateway: %+v", got)
	}
	gw := taskGateway(t, ae.s)
	now := time.Now()
	ae.s.SetClock(func() time.Time { return now })
	const MiB = 1 << 20
	for name, c := range map[string]struct {
		says GatewayLimits
		err  error
		want GatewayLimits
	}{
		"raised": {GatewayLimits{ArchiveBytes: 64 * MiB, FileBytes: 8 * MiB}, nil, GatewayLimits{ArchiveBytes: 64 * MiB, FileBytes: 8 * MiB}},
		"absent": {GatewayLimits{}, nil, def},
		"error":  {GatewayLimits{ArchiveBytes: 64 * MiB, FileBytes: 8 * MiB}, errors.New("down"), def},
		"file above the default archive, none for it": {GatewayLimits{FileBytes: GatewayArchiveMax + 1}, nil, def},
		"archive too small":                           {GatewayLimits{ArchiveBytes: MiB - 1, FileBytes: 64 << 10}, nil, def},
		"archive too large":                           {GatewayLimits{ArchiveBytes: 512*MiB + 1, FileBytes: 8 * MiB}, nil, def},
		"at the edges":                                {GatewayLimits{ArchiveBytes: 512 * MiB, FileBytes: 512 * MiB}, nil, GatewayLimits{ArchiveBytes: 512 * MiB, FileBytes: 512 * MiB}},
		"file only":                                   {GatewayLimits{FileBytes: 2 * MiB}, nil, GatewayLimits{ArchiveBytes: GatewayArchiveMax, FileBytes: 2 * MiB}},
		"file too small":                              {GatewayLimits{ArchiveBytes: 64 * MiB, FileBytes: 64<<10 - 1}, nil, GatewayLimits{ArchiveBytes: 64 * MiB, FileBytes: GatewayFileMax}},
		"file past the archive":                       {GatewayLimits{ArchiveBytes: 2 * MiB, FileBytes: 3 * MiB}, nil, GatewayLimits{ArchiveBytes: 2 * MiB, FileBytes: 2 * MiB}},
		"tasks_in_flight reported":                    {GatewayLimits{TasksInFlight: 4}, nil, GatewayLimits{ArchiveBytes: GatewayArchiveMax, FileBytes: GatewayFileMax, TasksInFlight: 4}},
		"tasks_in_flight clamped":                     {GatewayLimits{TasksInFlight: 99}, nil, GatewayLimits{ArchiveBytes: GatewayArchiveMax, FileBytes: GatewayFileMax, TasksInFlight: gatewayTasksInFlightCeiling}},
	} {
		t.Run(name, func(t *testing.T) {
			ae.s.gatewayLimits.Clear()
			gw.limits, gw.limitsErr = c.says, c.err
			if got := ae.s.GatewayTaskLimits(ae.ctx); got != c.want {
				t.Errorf("%+v said, got %+v, want %+v", c.says, got, c.want)
			}
		})
	}

	// Asked once for ten minutes, then again.
	ae.s.gatewayLimits.Clear()
	gw.limits, gw.limitsErr = GatewayLimits{ArchiveBytes: 64 * MiB, FileBytes: 8 * MiB}, nil
	gw.limitsCalls = 0
	ae.s.GatewayTaskLimits(ae.ctx)
	gw.limits = GatewayLimits{ArchiveBytes: 128 * MiB, FileBytes: 8 * MiB}
	now = now.Add(9 * time.Minute)
	if got := ae.s.GatewayTaskLimits(ae.ctx); got.ArchiveBytes != 64*MiB || gw.limitsCalls != 1 {
		t.Errorf("cached: %+v after %d asks", got, gw.limitsCalls)
	}
	now = now.Add(2 * time.Minute)
	if got := ae.s.GatewayTaskLimits(ae.ctx); got.ArchiveBytes != 128*MiB || gw.limitsCalls != 2 {
		t.Errorf("after ten minutes: %+v after %d asks", got, gw.limitsCalls)
	}
	// A failed ask keeps the last good figure (stale beats the default) and is
	// asked again after a minute, not ten.
	gw.limitsErr = errors.New("down")
	now = now.Add(11 * time.Minute)
	calls := gw.limitsCalls
	if got := ae.s.GatewayTaskLimits(ae.ctx); got.ArchiveBytes != 128*MiB || gw.limitsCalls != calls+1 {
		t.Errorf("failed ask after a good one: %+v after %d asks", got, gw.limitsCalls-calls)
	}
	now = now.Add(30 * time.Second)
	if got := ae.s.GatewayTaskLimits(ae.ctx); got.ArchiveBytes != 128*MiB || gw.limitsCalls != calls+1 {
		t.Errorf("failed ask cached for a minute: %+v after %d asks", got, gw.limitsCalls-calls)
	}
	now = now.Add(31 * time.Second)
	if got := ae.s.GatewayTaskLimits(ae.ctx); got.ArchiveBytes != 128*MiB || gw.limitsCalls != calls+2 {
		t.Errorf("failed ask asked again after a minute: %+v after %d asks", got, gw.limitsCalls-calls)
	}
	// With none good before, a failed ask is the default, and a minute's.
	ae.s.gatewayLimits.Clear()
	calls = gw.limitsCalls
	ae.s.GatewayTaskLimits(ae.ctx)
	ae.s.GatewayTaskLimits(ae.ctx)
	if got := ae.s.GatewayTaskLimits(ae.ctx); got != def || gw.limitsCalls != calls+1 {
		t.Errorf("failed ask with none before: %+v after %d asks", got, gw.limitsCalls-calls)
	}
	// Nor does failing to read which gateway is set up, or its provider,
	// lose the last good figure.
	ae.s.gatewayLimits.Clear()
	gw.limitsErr, gw.limits = nil, GatewayLimits{ArchiveBytes: 64 * MiB, FileBytes: 8 * MiB}
	ae.s.GatewayTaskLimits(ae.ctx)
	now = now.Add(11 * time.Minute)
	gone, cancel := context.WithCancel(ae.ctx)
	cancel()
	if got := ae.s.GatewayTaskLimits(gone); got.ArchiveBytes != 64*MiB {
		t.Errorf("gateway setting unread: %+v", got)
	}
	ae.s.gatewayLimits.Clear()
	if got := ae.s.GatewayTaskLimits(gone); got != def {
		t.Errorf("gateway setting unread, none before: %+v", got)
	}
	// A failed ask doesn't undo a good answer another caller stored while it
	// was on its way: with none before, and with an older one.
	for name, before := range map[string]bool{"none before": false, "one before": true} {
		ae.s.gatewayLimits.Clear()
		if before {
			gw.limitsErr, gw.limits = nil, GatewayLimits{ArchiveBytes: 32 * MiB, FileBytes: 8 * MiB}
			ae.s.GatewayTaskLimits(ae.ctx)
			now = now.Add(11 * time.Minute)
		}
		gw.limitsErr = errors.New("down")
		gw.limitsMeanwhile = func() {
			gw.mu.Lock()
			gw.limitsErr, gw.limits = nil, GatewayLimits{ArchiveBytes: 64 * MiB, FileBytes: 8 * MiB}
			gw.mu.Unlock()
			if got := ae.s.GatewayTaskLimits(ae.ctx); got.ArchiveBytes != 64*MiB {
				t.Errorf("%s: the good answer meanwhile: %+v", name, got)
			}
		}
		if got := ae.s.GatewayTaskLimits(ae.ctx); got.ArchiveBytes != 64*MiB {
			t.Errorf("%s: the failed ask answers %+v, not the good answer stored meanwhile", name, got)
		}
		if got := ae.s.GatewayTaskLimits(ae.ctx); got.ArchiveBytes != 64*MiB {
			t.Errorf("%s: after a failed ask, the cache holds %+v, not the good answer stored meanwhile", name, got)
		}
	}
	// A successful answer that states nothing is the default, kept ten minutes.
	ae.s.gatewayLimits.Clear()
	gw.limitsErr, gw.limits = nil, GatewayLimits{}
	calls = gw.limitsCalls
	ae.s.GatewayTaskLimits(ae.ctx)
	now = now.Add(9 * time.Minute)
	if got := ae.s.GatewayTaskLimits(ae.ctx); got != def || gw.limitsCalls != calls+1 {
		t.Errorf("an answer stating nothing: %+v after %d asks", got, gw.limitsCalls-calls)
	}
}

// Every job of the gateway's carries its limits, however it was queued: an
// audit, a prep trial (TestPrepAgentTrial) or a person through the API, whose
// own figures don't count. The upload is held to them, so a job without them
// would be packed against the runner's 20 MiB and refused under a gateway
// that takes less.
func TestGatewayJobsCarryItsLimits(t *testing.T) {
	ae := newAgentEnv(t)
	gw := taskGateway(t, ae.s)
	gw.limits = GatewayLimits{ArchiveBytes: 10 << 20, FileBytes: 1 << 20}
	box := ae.gatewayBox()
	if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}}); err != nil {
		t.Fatal(err)
	}
	if in := agentJobOf(t, ae.takeOn(box)); in.GatewayArchiveMax != 10<<20 || in.GatewayFileMax != 1<<20 {
		t.Errorf("an audit's limits = %d, %d", in.GatewayArchiveMax, in.GatewayFileMax)
	}
	raw, _ := json.Marshal(AgentJob{CLI: GatewayCLI, Model: gatewayAuditModel, Prompt: "Audit it.", Repo: "https://git.example.com/me/app.git", Base: "main",
		GatewayArchiveMax: 512 << 20, GatewayFileMax: 512 << 20})
	if _, err := ae.s.EnqueueRunnerJob(ae.ctx, ae.admin, RunnerJobInput{Kind: JobAudit, Input: raw}); err != nil {
		t.Fatal(err)
	}
	if in := agentJobOf(t, ae.takeOn(box)); in.GatewayArchiveMax != 10<<20 || in.GatewayFileMax != 1<<20 {
		t.Errorf("a person's job's limits = %d, %d, want the gateway's", in.GatewayArchiveMax, in.GatewayFileMax)
	}
}

// A job packed against the gateway's raised limit is taken at that limit
// whatever the live figure has become since: the lookup failing or lapsing
// must not turn a 30 MiB archive away.
func TestGatewayUploadUsesJobsLimit(t *testing.T) {
	ae := newAgentEnv(t)
	gw := taskGateway(t, ae.s)
	gw.limits = GatewayLimits{ArchiveBytes: 64 << 20, FileBytes: 8 << 20}
	box := ae.gatewayBox()
	if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}}); err != nil {
		t.Fatal(err)
	}
	claim := ae.takeOn(box)
	// The lookup now fails and nothing is cached.
	gw.limits, gw.limitsErr = GatewayLimits{}, errors.New("down")
	ae.s.gatewayLimits.Clear()
	if got := ae.s.GatewayTaskLimits(ae.ctx).ArchiveBytes; got != GatewayArchiveMax {
		t.Fatalf("live figure = %d", got)
	}
	if got, err := ae.s.GatewayUploadMax(ae.ctx, ae.admin, claim.ID); got != 64<<20 || err != nil {
		t.Errorf("upload max = %d, %v, want the job's 64 MiB", got, err)
	}
	const size = 30 << 20
	v, err := ae.s.StartGatewayTask(ae.ctx, ae.admin, claim.ID, "Audit.", zeros(size), size)
	if err != nil || v.Status != "queued" {
		t.Fatalf("%d bytes: %+v, %v", size, v, err)
	}
	// A figure outside what the gateway could state isn't the job's to set:
	// the upload is held to the gateway's limit as known now.
	for _, carried := range []int64{gatewayArchiveCeiling + 1, 1 << 40, gatewayArchiveFloor - 1} {
		j := &gatewayJob{in: AgentJob{GatewayArchiveMax: carried}}
		if got := ae.s.archiveMax(ae.ctx, j); got != GatewayArchiveMax {
			t.Errorf("a job carrying %d: upload max %d, want the live %d", carried, got, GatewayArchiveMax)
		}
	}
	if got := ae.s.archiveMax(ae.ctx, &gatewayJob{in: AgentJob{GatewayArchiveMax: gatewayArchiveCeiling}}); got != gatewayArchiveCeiling {
		t.Errorf("a job carrying the ceiling: %d", got)
	}
	// Not a job of this person's, or not an audit: turned away before the
	// upload is read.
	if got, err := ae.s.GatewayUploadMax(ae.ctx, ae.admin, 999999); !errors.Is(err, ErrNotFound) {
		t.Errorf("no such job: %d, %v", got, err)
	}
}

// httpLLM.TaskLimits reads the key's task_limits from GET /key.
func TestHTTPLLMTaskLimits(t *testing.T) {
	var path, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.Method+" "+r.URL.Path, r.Header.Get("Authorization")
		_, _ = io.WriteString(w, `{"task_limits":{"archive_bytes":67108864,"file_bytes":8388608}}`)
	}))
	defer srv.Close()
	p := &AIProvider{Kind: "openai", BaseURL: srv.URL + "/v1", apiKey: "olm_test"}
	got, err := gatewayClient().TaskLimits(context.Background(), p)
	if err != nil || got != (GatewayLimits{ArchiveBytes: 64 << 20, FileBytes: 8 << 20}) {
		t.Fatalf("limits %+v: %v", got, err)
	}
	if path != "GET /v1/key" || auth != "Bearer olm_test" {
		t.Errorf("asked %q with %q", path, auth)
	}
}

// The runner's left_out is the gateway attempt's alone, and kept short.
func TestAuditAttemptLeftOutOnlyGateway(t *testing.T) {
	ae := newAgentEnv(t)
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"claude/opus"}})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	claim := ae.take()
	ae.finish(claim.ID, "failed", map[string]any{"left_out": "3 binary files (1 MiB)"}, "boom")
	if got := ae.audit(a.ID); len(got.Attempts) == 0 || got.Attempts[0].LeftOut != "" {
		t.Errorf("a CLI attempt's left out: %+v", got.Attempts)
	}

	taskGateway(t, ae.s)
	box := ae.gatewayBox()
	a, err = ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}})
	if err != nil {
		t.Fatal(err)
	}
	claim = ae.takeOn(box)
	ae.finish(claim.ID, "failed", map[string]any{"gateway_error": "body_too_large", "left_out": strings.Repeat("x", 500)}, "too big")
	got := ae.audit(a.ID)
	if len(got.Attempts) == 0 || len([]rune(got.Attempts[0].LeftOut)) != 300 {
		t.Fatalf("a long left out: %+v", got.Attempts)
	}
}

// The gateway raising its limit lets a larger archive through; the job
// carries the figures to the runner.
func TestGatewayRaisedArchiveLimit(t *testing.T) {
	ae := newAgentEnv(t)
	gw := taskGateway(t, ae.s)
	gw.limits = GatewayLimits{ArchiveBytes: 64 << 20, FileBytes: 8 << 20}
	box := ae.gatewayBox()
	if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}}); err != nil {
		t.Fatal(err)
	}
	claim := ae.takeOn(box)
	if in := agentJobOf(t, claim); in.GatewayArchiveMax != 64<<20 || in.GatewayFileMax != 8<<20 {
		t.Errorf("the job's limits: %d, %d", in.GatewayArchiveMax, in.GatewayFileMax)
	}
	var inv *InvalidError
	if _, err := ae.s.StartGatewayTask(ae.ctx, ae.admin, claim.ID, "Audit.", zeros(64<<20+1), 64<<20+1); !errors.As(err, &inv) || !strings.Contains(err.Error(), "64") {
		t.Errorf("past the raised limit: %v", err)
	}
	const size = 30 << 20 // over the default
	v, err := ae.s.StartGatewayTask(ae.ctx, ae.admin, claim.ID, "Audit.", zeros(size), size)
	if err != nil || v.Status != "queued" || gw.sizes[0] != size {
		t.Fatalf("%d bytes: %+v, %v (sent %v)", size, v, err, gw.sizes)
	}
}

// What the runner left out of a checkout lands on the attempt, whether the
// model answered or not.
func TestAuditAttemptLeftOut(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	box := ae.gatewayBox()
	const left = "350 binary files (16.9 MiB), 5 files over 256 KiB (2.1 MiB)"

	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}})
	if err != nil {
		t.Fatal(err)
	}
	claim := ae.takeOn(box)
	ae.finish(claim.ID, "done", map[string]any{"answer": "Read it.", "left_out": left, "structured": map[string]any{"summary": "Read the merge.", "findings": []any{gatewayFinding}}}, "")
	got := ae.audit(a.ID)
	if got.Status != AuditDone || len(got.Attempts) != 1 || got.Attempts[0].Outcome != "answered" || got.Attempts[0].LeftOut != left {
		t.Fatalf("answered: %s %+v", got.Status, got.Attempts)
	}

	a, err = ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}})
	if err != nil {
		t.Fatal(err)
	}
	claim = ae.takeOn(box)
	ae.finish(claim.ID, "failed", map[string]any{"gateway_error": "body_too_large", "left_out": left}, "The checkout packs to more than 20 MiB.")
	got = ae.audit(a.ID)
	if len(got.Attempts) == 0 || got.Attempts[0].LeftOut != left || got.Attempts[0].Error == "" {
		t.Fatalf("failed: %s %+v", got.Status, got.Attempts)
	}
}

// WP-2101: when a default audit's gateway/audit slot fails at the gateway
// (timeout, server error, quota, body_too_large), Waypoint automatically fails
// over to claude/sonnet on an online local runner instead of skipping the audit.
// An explicit custom chain with claude/sonnet after gateway/audit also advances
// on gateway errors.
func TestGatewayAuditFailsOverToLocalClaudeSonnet(t *testing.T) {
	t.Run("default chain gateway timeout falls back to claude/sonnet", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		box := ae.runner(ae.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
		if err != nil {
			t.Fatal(err)
		}
		// Cursor hits quota.
		ae.finish(ae.takeOn(box).ID, "failed", map[string]any{}, "out of usage")
		// The gateway task times out (the runner's job deadline; the runner
		// stops no running task on its token counts).
		gwClaim := ae.takeOn(box)
		if job := agentJobOf(t, gwClaim); job.CLI != GatewayCLI {
			t.Fatalf("expected gateway job, got %+v", job)
		}
		ae.finish(gwClaim.ID, "failed", map[string]any{"gateway_error": "timeout"}, "The audit through the gateway timed out after 4h0m0s and was stopped.")
		// Waypoint automatically appends and runs claude/sonnet locally.
		localClaim := ae.takeOn(box)
		if job := agentJobOf(t, localClaim); job.CLI != "claude" || job.Model != "sonnet" {
			t.Fatalf("expected local claude/sonnet fallback, got %+v", job)
		}
		ae.finish(localClaim.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
		got := ae.audit(a.ID)
		if got.Status != AuditDone || got.Model != "claude/sonnet" {
			t.Fatalf("audit = %s model=%q attempts=%+v", got.Status, got.Model, got.Attempts)
		}
		// Run again: drops the local claude/sonnet fallback; while Cursor is
		// still in its exhausted cooldown, pool-pace routing demotes Cursor
		// behind gateway/audit (WP-2573), and once cooldown clears, the normal
		// default order returns.
		again, err := ae.s.RerunAudit(ae.ctx, ae.admin, a.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(again.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
			t.Fatalf("rerun while Cursor spent asks %v, want [gateway/audit cursor/grok-4.7-medium]", again.Models)
		}
		ae.setClock(ae.clockNow().Add(auditCLISpentCooldown + time.Minute))
		afterCooldown, err := ae.s.RerunAudit(ae.ctx, ae.admin, a.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(afterCooldown.Models, a.Models) {
			t.Fatalf("rerun after cooldown asks %v, want %v", afterCooldown.Models, a.Models)
		}
	})

	t.Run("no local claude runner leaves a busy gateway to be tried again", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		// The environment's own runner, here with no Claude Code.
		box := ae.runner(ae.admin, "box", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
		if err != nil {
			t.Fatal(err)
		}
		ae.finish(ae.takeOn(box).ID, "failed", map[string]any{}, "out of usage")
		ae.finish(ae.takeOn(box).ID, "failed", map[string]any{"gateway_error": "rate_limit"}, "The gateway is busy.")
		got := ae.audit(a.ID)
		if got.Status != AuditQueued || got.RetryAt == nil || !slices.Equal(got.Models, a.Models) {
			t.Fatalf("audit = %s retry=%v models=%v attempts=%+v", got.Status, got.RetryAt, got.Models, got.Attempts)
		}
	})

	t.Run("explicit chain gateway error advances to local claude/sonnet", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		box := ae.runner(ae.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway/audit", "claude/sonnet"}})
		if err != nil {
			t.Fatal(err)
		}
		ae.finish(ae.takeOn(box).ID, "failed", map[string]any{"gateway_error": "server"}, "HTTP 502 from gateway")
		localClaim := ae.takeOn(box)
		if job := agentJobOf(t, localClaim); job.CLI != "claude" || job.Model != "sonnet" {
			t.Fatalf("expected claude/sonnet after gateway error, got %+v", job)
		}
		ae.finish(localClaim.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
		if got := ae.audit(a.ID); got.Status != AuditDone || got.Model != "claude/sonnet" {
			t.Fatalf("audit = %s model=%q", got.Status, got.Model)
		}
	})
}

func (zeroReader) Read(b []byte) (int, error) { clear(b); return len(b), nil }

// WP-2101, audit #2488: the local fallback keeps to what the audit allows,
// and a gateway it left behind is still tried again.
func TestGatewayAuditLocalFallbackLimits(t *testing.T) {
	setup := func(t *testing.T, clis ...string) (*agentEnv, *Runner) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		box := ae.runner(ae.admin, "box", func(r *RunnerRegistration) {
			r.CLIs = nil
			for _, c := range clis {
				r.CLIs = append(r.CLIs, RunnerCLI{Name: c})
			}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		return ae, box
	}
	// gatewayJob fails any leading Cursor entries and answers the gateway's job.
	gatewayJob := func(ae *agentEnv, box *Runner) *RunnerClaim {
		ae.t.Helper()
		for range 4 {
			c := ae.takeOn(box)
			if job := agentJobOf(ae.t, c); job.CLI == GatewayCLI {
				return c
			}
			ae.finish(c.ID, "failed", map[string]any{}, "out of usage")
		}
		ae.t.Fatal("did not reach a gateway job")
		return nil
	}
	noMoreJobs := func(ae *agentEnv, box *Runner) {
		ae.t.Helper()
		ae.work()
		if w := ae.rpoll(ae.admin, box); w.Job != nil {
			ae.t.Fatalf("a job was queued: %+v", agentJobOf(ae.t, w.Job))
		}
	}

	t.Run("a Claude author's code isn't audited by claude/sonnet", func(t *testing.T) {
		ae, box := setup(t, "cursor", "claude")
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, authorModel: "claude-opus-5-5", weakest: reviewFloorBar})
		if err != nil {
			t.Fatal(err)
		}
		gw := gatewayJob(ae, box)
		// WP-2362: GatewayQueueMax is ALWAYS bounded even when local fallback is suppressed.
		if job := agentJobOf(t, gw); job.GatewayQueueMax != int64(GatewayQueueMax/time.Second) {
			t.Fatalf("gateway job missing hard GatewayQueueMax bound: %+v", job)
		}
		ae.finish(gw.ID, "failed", map[string]any{"gateway_error": "excluded_model"}, "The gateway ran the audit on a Claude model.")
		noMoreJobs(ae, box)
		if got := ae.audit(a.ID); got.Status == AuditDone || got.Status == AuditQueued || !slices.Equal(got.Models, a.Models) {
			t.Fatalf("audit = %s models=%v attempts=%+v", got.Status, got.Models, got.Attempts)
		}
	})

	t.Run("an admin's own chain gets no fallback", func(t *testing.T) {
		ae, box := setup(t, "cursor", "claude")
		chain := auditModelNames(ae.s.builtInAuditChain(ae.ctx))
		if _, err := ae.s.SetAuditModelSettings(ae.ctx, ae.admin, AuditModelSettingsInput{Models: &chain}); err != nil {
			t.Fatal(err)
		}
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
		if err != nil {
			t.Fatal(err)
		}
		ae.finish(gatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": "rate_limit"}, "The gateway is busy.")
		if got := ae.audit(a.ID); got.Status != AuditQueued || got.RetryAt == nil || !slices.Equal(got.Models, a.Models) {
			t.Fatalf("audit = %s retry=%v models=%v attempts=%+v", got.Status, got.RetryAt, got.Models, got.Attempts)
		}
	})

	t.Run("a backed-up gateway with no fallback is bounded and tried again later", func(t *testing.T) {
		ae, box := setup(t, "cursor")
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
		if err != nil {
			t.Fatal(err)
		}
		gw := gatewayJob(ae, box)
		if job := agentJobOf(t, gw); job.GatewayQueueMax != int64(GatewayQueueMax/time.Second) {
			t.Fatalf("gateway job without fallback missing GatewayQueueMax bound: %+v", job)
		}
		ae.finish(gw.ID, "failed", map[string]any{"gateway_error": gatewayQueuedTooLong}, "The audit stayed queued at the gateway.")
		if got := ae.audit(a.ID); got.Status != AuditQueued || got.RetryAt == nil {
			t.Fatalf("audit = %s retry=%v attempts=%+v", got.Status, got.RetryAt, got.Attempts)
		}
	})

	t.Run("a failed fallback leaves a busy gateway to be tried again", func(t *testing.T) {
		ae, box := setup(t, "cursor", "claude")
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
		if err != nil {
			t.Fatal(err)
		}
		gw := gatewayJob(ae, box)
		if job := agentJobOf(t, gw); job.GatewayQueueMax != int64(GatewayQueueMax/time.Second) {
			t.Fatalf("a gateway job with a fallback waits unbounded in the queue: %+v", job)
		}
		ae.finish(gw.ID, "failed", map[string]any{"gateway_error": gatewayQueuedTooLong}, "The audit stayed queued at the gateway.")
		local := ae.takeOn(box)
		if job := agentJobOf(t, local); job.CLI != "claude" || job.Model != "sonnet" {
			t.Fatalf("expected the claude/sonnet fallback, got %+v", job)
		}
		ae.finish(local.ID, "failed", map[string]any{}, "claude: invalid prompt")
		got := ae.audit(a.ID)
		if got.Status != AuditQueued || got.RetryAt == nil {
			t.Fatalf("audit = %s retry=%v attempts=%+v", got.Status, got.RetryAt, got.Attempts)
		}
		if n := len(got.Attempts); n < 2 || got.Attempts[n-2].FellBackTo != "claude/sonnet" || got.Attempts[n-1].Outcome != "error" {
			t.Fatalf("the gateway's attempt doesn't say it fell back: %+v", got.Attempts)
		}
	})

	t.Run("a rerun keeps a claude/sonnet that was asked for", func(t *testing.T) {
		ae, box := setup(t, "cursor", "claude")
		asked := append(auditModelNames(ae.s.builtInAuditChain(ae.ctx)), "claude/sonnet")
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: asked})
		if err != nil {
			t.Fatal(err)
		}
		ae.finish(gatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": "server"}, "HTTP 502 from gateway")
		local := ae.takeOn(box)
		ae.finish(local.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
		again, err := ae.s.RerunAudit(ae.ctx, ae.admin, a.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(again.Models, asked) {
			t.Fatalf("rerun asks %v, want %v", again.Models, asked)
		}
	})

	t.Run("no_model_at_bar falls back to local claude/sonnet at elevated bar with Claude author", func(t *testing.T) {
		ae, box := setup(t, "cursor", "claude")
		// elevatedAuditBar excludes the Claude author's family normally, so this
		// exercises the allowSameFamily waiver on no_model_at_bar.
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, authorModel: "claude-opus-5-5", weakest: elevatedAuditBar})
		if err != nil {
			t.Fatal(err)
		}
		ae.finish(gatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": gatewayNoModelAtBar}, "HTTP 503: no model at the quality bar")
		local := ae.takeOn(box)
		if job := agentJobOf(t, local); job.CLI != "claude" || job.Model != "sonnet" {
			t.Fatalf("expected claude/sonnet fallback after no_model_at_bar, got %+v", job)
		}
		ae.finish(local.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
		got := ae.audit(a.ID)
		if got.Status != AuditDone || got.Model != "claude/sonnet" {
			t.Fatalf("audit = %s model=%q, want done claude/sonnet", got.Status, got.Model)
		}
		if !slices.ContainsFunc(got.Attempts, func(x AuditAttempt) bool { return strings.Contains(x.Error, "same-family exclusion waived") }) {
			t.Errorf("expected same-family waiver note in attempts, got %+v", got.Attempts)
		}
	})

	t.Run("no_model_at_bar does not downgrade an explicit bar above Sonnet", func(t *testing.T) {
		ae, box := setup(t, "cursor", "claude")
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, authorModel: "claude-opus-5-5", weakest: "claude-opus-5-5"})
		if err != nil {
			t.Fatal(err)
		}
		ae.finish(gatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": gatewayNoModelAtBar}, "HTTP 503: no model at the quality bar")
		noMoreJobs(ae, box)
		if got := ae.audit(a.ID); got.Status == AuditDone || slices.Contains(got.Models, "claude/sonnet") {
			t.Fatalf("custom bar above sonnet should not downgrade to claude/sonnet: status=%s models=%v", got.Status, got.Models)
		}
	})

	t.Run("does not duplicate claude/sonnet when sibling review-round reviewer already runs it", func(t *testing.T) {
		ae, box := setup(t, "cursor", "claude")
		// Sibling beside-it Sonnet reviewer already running for round 77.
		sib, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key, requestKey: "review-round:77:sonnet", purpose: AuditReview,
			Models: []string{"claude/sonnet"},
		})
		if err != nil {
			t.Fatal(err)
		}
		sibClaim := ae.takeOn(box)
		if job := agentJobOf(t, sibClaim); job.CLI != "claude" || job.Model != "sonnet" {
			t.Fatalf("expected sibling claude/sonnet job, got %+v", job)
		}
		// Primary audit for the same round 77 hits a real gateway server fault
		// (which reaches localAuditFallbackAllowed -> roundHasSiblingModelAudit).
		prim, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key, requestKey: "review-round:77", purpose: AuditReview,
			weakest: trustedAuditBar,
		})
		if err != nil {
			t.Fatal(err)
		}
		ae.finish(gatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": "server"}, "HTTP 503: upstream error")
		// Must NOT queue a second claude/sonnet job while sibling #sib already runs it.
		noMoreJobs(ae, box)
		if got := ae.audit(prim.ID); slices.Contains(got.Models, "claude/sonnet") {
			t.Fatalf("primary audit duplicated claude/sonnet while sibling #%d is running: models=%v", sib.ID, got.Models)
		}
		ae.finish(sibClaim.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	})

	t.Run("sibling with unused claude/sonnet later in chain does not block primary fallback", func(t *testing.T) {
		ae, box := setup(t, "cursor", "claude")
		// Sibling finished through the gateway on slot 0 even though claude/sonnet was later in its chain.
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, model, models, slot, purpose, request_key, title, owner_id, created_at)
			VALUES (?, ?, 'me/app', 'branch', 'aaa', ?, 'gateway/deepseek/deepseek-v4.1-flash', '[{"cli":"gateway","model":"audit"},{"cli":"claude","model":"sonnet"}]', 0, ?, 'review-round:78:family:claude', 'Council sibling', ?, ?)`,
			ae.p.ID, ae.f.ID, AuditDone, AuditReview, ae.admin.User.ID, ae.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		prim, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key, requestKey: "review-round:78", purpose: AuditReview,
			weakest: trustedAuditBar,
		})
		if err != nil {
			t.Fatal(err)
		}
		ae.finish(gatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": "server"}, "HTTP 503: upstream error")
		local := ae.takeOn(box)
		if job := agentJobOf(t, local); job.CLI != "claude" || job.Model != "sonnet" {
			t.Fatalf("expected claude/sonnet fallback when sibling only ran gateway, got %+v", job)
		}
		ae.finish(local.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
		if got := ae.audit(prim.ID); got.Status != AuditDone || got.Model != "claude/sonnet" {
			t.Fatalf("audit = %s model=%q", got.Status, got.Model)
		}
	})

	t.Run("explicit chain skips claude/sonnet slot when sibling review-round reviewer already runs it", func(t *testing.T) {
		ae, box := setup(t, "cursor", "claude")
		sib, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key, requestKey: "review-round:79:sonnet", purpose: AuditReview,
			Models: []string{"claude/sonnet"},
		})
		if err != nil {
			t.Fatal(err)
		}
		sibClaim := ae.takeOn(box)
		prim, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key, requestKey: "review-round:79", purpose: AuditReview,
			Models: []string{"cursor/grok-4.7-high", "claude/sonnet"},
		})
		if err != nil {
			t.Fatal(err)
		}
		c := ae.takeOn(box)
		if job := agentJobOf(t, c); job.CLI != "cursor" {
			t.Fatalf("expected cursor first, got %+v", job)
		}
		ae.finish(c.ID, "failed", map[string]any{}, "cursor error")
		// Advancing to slot 1 (claude/sonnet) must skip because sibling #sib already runs claude/sonnet.
		noMoreJobs(ae, box)
		got := ae.audit(prim.ID)
		if !slices.ContainsFunc(got.Attempts, func(x AuditAttempt) bool {
			return x.Outcome == "skipped" && strings.Contains(x.Error, "sibling review-round audit")
		}) {
			t.Fatalf("expected skipped attempt for duplicated claude/sonnet slot (sibling #%d), got %+v", sib.ID, got.Attempts)
		}
		ae.finish(sibClaim.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	})

	t.Run("non-no_model_at_bar gateway failure at elevated bar still enforces same-family exclusion", func(t *testing.T) {
		ae, box := setup(t, "cursor", "claude")
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, authorModel: "claude-opus-5-5", weakest: elevatedAuditBar})
		if err != nil {
			t.Fatal(err)
		}
		ae.finish(gatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": "server"}, "HTTP 503: upstream error")
		noMoreJobs(ae, box)
		if got := ae.audit(a.ID); slices.Contains(got.Models, "claude/sonnet") {
			t.Fatalf("non-no_model_at_bar server fault at elevated bar must not waive same-family exclusion: models=%v", got.Models)
		}
	})

	t.Run("sibling dedup reads only reviewer keys and isolates round 7 from 77", func(t *testing.T) {
		// Malformed keys and a round's non-reviewer audits (mark checks, the
		// session's own report) never take part in sibling dedup.
		for _, bad := range []string{"", "review-round:", "review-round:0", "review-round:-1", "review-round:abc", "pr-audit:7",
			"review-round:7:check", "review-round:7:check:abc1234", "review-round:7:check:abc1234-2", "review-round:7:own"} {
			if id := roundOfKey(bad); id != 0 {
				t.Errorf("roundOfKey(%q) = %d, want 0", bad, id)
			}
		}
		for _, tc := range []struct {
			key  string
			want int64
		}{
			{"review-round:7", 7},
			{"review-round:7:sonnet", 7},
			{"review-round:7:other", 7},
			{"review-round:77:family:claude", 77},
			{"review-round:77:family:claude:floor", 77},
		} {
			if id := roundOfKey(tc.key); id != tc.want {
				t.Errorf("roundOfKey(%q) = %d, want %d", tc.key, id, tc.want)
			}
		}
		ae, box := setup(t, "cursor", "claude")
		// Sibling running claude/sonnet on round 77 must NOT match round 7.
		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key, requestKey: "review-round:77:sonnet", purpose: AuditReview,
			Models: []string{"claude/sonnet"},
		}); err != nil {
			t.Fatal(err)
		}
		sibClaim := ae.takeOn(box)
		a7 := &CodeAudit{ID: 999999, requestKey: "review-round:7"}
		if ae.s.roundHasSiblingModelAudit(ae.ctx, a7, "claude/sonnet") {
			t.Fatal("round 7 falsely matched sibling audit on round 77")
		}
		// The round's reviewer #sib runs claude/sonnet on round 77: that makes it
		// a sibling of the round's other reviewers, but not of the round's
		// initial mark check, a commit-keyed check, or the own report.
		if !ae.s.roundHasSiblingModelAudit(ae.ctx, &CodeAudit{ID: 999999, requestKey: "review-round:77"}, "claude/sonnet") {
			t.Fatal("primary of round 77 missed its running claude/sonnet reviewer")
		}
		for _, key := range []string{"review-round:77:check", "review-round:77:check:abc1234", "review-round:77:own"} {
			if ae.s.roundHasSiblingModelAudit(ae.ctx, &CodeAudit{ID: 999999, requestKey: key}, "claude/sonnet") {
				t.Errorf("%s treated round 77's reviewer as a duplicate of itself", key)
			}
		}
		ae.finish(sibClaim.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
		// Done check and own-report rows of round 76 that ran claude/sonnet never
		// block a round 76 reviewer from running (or falling back to) it.
		for _, key := range []string{"review-round:76:check", "review-round:76:check:abc1234", "review-round:76:own"} {
			if _, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, model, models, slot, purpose, request_key, title, owner_id, created_at)
				VALUES (?, ?, 'me/app', 'branch', 'aaa', ?, 'claude/sonnet', '[{"cli":"claude","model":"sonnet"}]', 0, ?, ?, 'Not a reviewer', ?, ?)`,
				ae.p.ID, ae.f.ID, AuditDone, AuditCheck, key, ae.admin.User.ID, ae.s.nowMS()); err != nil {
				t.Fatal(err)
			}
		}
		if ae.s.roundHasSiblingModelAudit(ae.ctx, &CodeAudit{ID: 999999, requestKey: "review-round:76"}, "claude/sonnet") {
			t.Fatal("round 76's mark checks or own report counted as a duplicate reviewer")
		}
	})

	t.Run("explicit chain skips non-claude CLI slot when sibling review-round audit already runs it", func(t *testing.T) {
		ae, box := setup(t, "cursor", "claude")
		sib, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key, requestKey: "review-round:80:family:xai", purpose: AuditReview,
			Models: []string{"cursor/grok-4.7-high"},
		})
		if err != nil {
			t.Fatal(err)
		}
		sibClaim := ae.takeOn(box)
		prim, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key, requestKey: "review-round:80", purpose: AuditReview,
			Models: []string{"cursor/grok-4.7-high", "claude/sonnet"},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Primary skips cursor/grok-4.7-high (already running in sibling #sib) and advances directly to claude/sonnet.
		next := ae.takeOn(box)
		if job := agentJobOf(t, next); job.CLI != "claude" || job.Model != "sonnet" {
			t.Fatalf("expected primary to skip duplicate cursor/grok-4.7-high and run claude/sonnet, got %+v", job)
		}
		ae.finish(next.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
		got := ae.audit(prim.ID)
		if !slices.ContainsFunc(got.Attempts, func(x AuditAttempt) bool {
			return x.Model == "cursor/grok-4.7-high" && x.Outcome == "skipped" && strings.Contains(x.Error, "sibling review-round audit")
		}) {
			t.Fatalf("expected skipped attempt for duplicate cursor/grok-4.7-high (sibling #%d), got %+v", sib.ID, got.Attempts)
		}
		ae.finish(sibClaim.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	})

	nextGatewayJob := func(ae *agentEnv, box *Runner) *RunnerClaim {
		ae.t.Helper()
		for range 4 {
			c := ae.takeOn(box)
			if job := agentJobOf(ae.t, c); job.CLI == GatewayCLI {
				return c
			}
			ae.finish(c.ID, "failed", map[string]any{}, "out of usage")
		}
		ae.t.Fatal("did not reach a gateway job")
		return nil
	}
	// nextLocalJob fails the Cursor entries until it reaches claude/sonnet's job.
	nextLocalJob := func(ae *agentEnv, box *Runner) *RunnerClaim {
		ae.t.Helper()
		for range 4 {
			c := ae.takeOn(box)
			job := agentJobOf(ae.t, c)
			if job.CLI == "claude" && job.Model == "sonnet" {
				return c
			}
			if job.CLI == GatewayCLI {
				ae.t.Fatalf("expected the gateway to be passed over, got its job %+v", job)
			}
			ae.finish(c.ID, "failed", map[string]any{}, "out of usage")
		}
		ae.t.Fatal("did not reach claude/sonnet's job")
		return nil
	}

	t.Run("footprint audit exempts author same-family exclusion and falls back immediately on rate_limit", func(t *testing.T) {
		ae, box := setup(t, "cursor", "claude")
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project:     ae.p.Key,
			purpose:     AuditFootprint,
			authorModel: "claude-opus-5-5",
			weakest:     reviewFloorBar,
			prContext:   "footprint scope check",
		})
		if err != nil {
			t.Fatal(err)
		}
		gw := gatewayJob(ae, box)
		job := agentJobOf(t, gw)
		if gatewayExcludes(job.GatewayExclude, "claude/sonnet") || len(job.GatewayExclude) != 0 {
			t.Fatalf("footprint audit must not send Claude in GatewayExclude, got %v", job.GatewayExclude)
		}
		if job.GatewayQueueMax != int64(GatewayQueueMax/time.Second) {
			t.Fatalf("footprint audit GatewayQueueMax = %d, want %d", job.GatewayQueueMax, int64(GatewayQueueMax/time.Second))
		}
		ae.finish(gw.ID, "failed", map[string]any{"gateway_error": "rate_limit"}, "HTTP 429: rate limited")
		// The free pool being limited says nothing about gateway/audit: it is asked next (WP-2570).
		gw2 := gatewayJob(ae, box)
		if j2 := agentJobOf(t, gw2); j2.CLI != GatewayCLI || j2.Model != gatewayAuditModel {
			t.Fatalf("expected gateway/audit after gateway/free was limited, got %+v", j2)
		}
		ae.finish(gw2.ID, "failed", map[string]any{"gateway_error": "rate_limit"}, "HTTP 429: rate limited")
		local := ae.takeOn(box)
		if ljob := agentJobOf(t, local); ljob.CLI != "claude" || ljob.Model != "sonnet" {
			t.Fatalf("expected claude/sonnet fallback for footprint audit once the gateway failed, got %+v", ljob)
		}
		ae.finish(local.ID, "done", map[string]any{"answer": "In scope.", "structured": map[string]any{"summary": "In scope.", "findings": []any{}}}, "")
		got := ae.audit(a.ID)
		if got.Status != AuditDone || got.Model != "claude/sonnet" {
			t.Fatalf("footprint audit = %s model=%q, want done claude/sonnet", got.Status, got.Model)
		}
		if !slices.ContainsFunc(got.Attempts, func(x AuditAttempt) bool {
			return strings.Contains(x.Error, "same-family exclusion waived on footprint check")
		}) {
			t.Fatalf("footprint same-family fallback must be noted on its attempt, got %+v", got.Attempts)
		}
	})

	t.Run("footprint audit at a bar above Sonnet keeps the author's family out of its fallback", func(t *testing.T) {
		ae, box := setup(t, "cursor", "claude")
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project:     ae.p.Key,
			purpose:     AuditFootprint,
			authorModel: "claude-opus-5-5",
			weakest:     "claude-opus-5-5",
			prContext:   "footprint scope check",
		})
		if err != nil {
			t.Fatal(err)
		}
		ae.finish(gatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": "rate_limit"}, "HTTP 429: rate limited")
		ae.finish(gatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": "rate_limit"}, "HTTP 429: rate limited")
		noMoreJobs(ae, box)
		if got := ae.audit(a.ID); slices.Contains(got.Models, "claude/sonnet") {
			t.Fatalf("footprint audit at an Opus bar must not fall back to claude/sonnet: status=%s models=%v", got.Status, got.Models)
		}
	})

	t.Run("footprint audit falls back where an audit of other-family code would, gateway failing or not", func(t *testing.T) {
		// The runner can't take the gateway's job, so the gateway never
		// fails the pass. A PR audit of non-Claude code falls back to
		// claude/sonnet here (main's WP-2101 fallback); a footprint check
		// keeps no family away, so it does the same with no waiver to earn
		// (review c10251). A Claude-authored PR audit doesn't (audit 4475.15).
		for _, tc := range []struct {
			name     string
			purpose  string
			author   string
			fallback bool
		}{
			{"footprint of Claude's code", AuditFootprint, "claude-opus-5-5", true},
			{"PR audit of other-family code", "", "gpt-5", true},
			{"PR audit of Claude's code", "", "claude-opus-5-5", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ae, box := setup(t, "cursor", "claude")
				features, _ := json.Marshal([]string{FeatureConfine, FeatureAudit})
				if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE runners SET features = ? WHERE id = ?`, string(features), box.ID); err != nil {
					t.Fatal(err)
				}
				ae.runnerSeen(box, true)
				a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
					Project:     ae.p.Key,
					purpose:     tc.purpose,
					authorModel: tc.author,
					weakest:     reviewFloorBar,
					prContext:   "scope check",
				})
				if err != nil {
					t.Fatal(err)
				}
				if !tc.fallback {
					ae.finish(ae.takeOn(box).ID, "failed", map[string]any{}, "out of usage")
					noMoreJobs(ae, box)
					if got := ae.audit(a.ID); slices.Contains(got.Models, "claude/sonnet") {
						t.Fatalf("models=%v attempts=%+v, want no claude/sonnet fallback", got.Models, got.Attempts)
					}
					return
				}
				local := nextLocalJob(ae, box)
				ae.finish(local.ID, "done", map[string]any{"answer": "In scope.", "structured": map[string]any{"summary": "In scope.", "findings": []any{}}}, "")
				got := ae.audit(a.ID)
				if got.Status != AuditDone || got.Model != "claude/sonnet" {
					t.Fatalf("audit = %s model=%q attempts=%+v, want done claude/sonnet", got.Status, got.Model, got.Attempts)
				}
				if !slices.ContainsFunc(got.Attempts, func(x AuditAttempt) bool {
					return x.Model == "gateway/audit" && x.Outcome == "unavailable" && x.Job == 0 && x.FellBackTo == "claude/sonnet"
				}) {
					t.Fatalf("the fallback should follow the gateway's untaken job, got %+v", got.Attempts)
				}
				noted := slices.ContainsFunc(got.Attempts, func(x AuditAttempt) bool {
					return strings.Contains(x.Error, "same-family exclusion waived on footprint check")
				})
				if noted != (tc.purpose == AuditFootprint) {
					t.Fatalf("footprint note on the attempts = %v, want %v: %+v", noted, tc.purpose == AuditFootprint, got.Attempts)
				}
			})
		}
	})

	t.Run("Claude-authored PR audit enforces same-family on retry 0 then waives on retry 1", func(t *testing.T) {
		ae, box := setup(t, "cursor", "claude")
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project:     ae.p.Key,
			authorModel: "claude-opus-5-5",
			weakest:     reviewFloorBar,
		})
		if err != nil {
			t.Fatal(err)
		}
		gw0 := gatewayJob(ae, box)
		if job := agentJobOf(t, gw0); !gatewayExcludes(job.GatewayExclude, "claude/sonnet") {
			t.Fatalf("retry 0 should exclude Claude, got exclude=%v", job.GatewayExclude)
		}
		ae.finish(gw0.ID, "failed", map[string]any{"gateway_error": "rate_limit"}, "HTTP 429: rate limited")
		got0 := ae.audit(a.ID)
		if got0.Status != AuditQueued || got0.Retries != 1 || got0.RetryAt == nil || slices.Contains(got0.Models, "claude/sonnet") {
			t.Fatalf("retry 0 should enforce same-family exclusion and schedule retry 1: status=%s retries=%d retryAt=%v models=%v", got0.Status, got0.Retries, got0.RetryAt, got0.Models)
		}

		ae.setClock(ae.clockNow().Add(auditRetryStep + time.Minute))
		ae.runnerSeen(box, true)
		ae.s.CheckAudits(ae.ctx)
		gw1 := nextGatewayJob(ae, box)
		ae.finish(gw1.ID, "failed", map[string]any{"gateway_error": "server"}, "HTTP 503: upstream error")

		local := ae.takeOn(box)
		if ljob := agentJobOf(t, local); ljob.CLI != "claude" || ljob.Model != "sonnet" {
			t.Fatalf("expected claude/sonnet fallback on retry 1, got %+v", ljob)
		}
		ae.finish(local.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
		got := ae.audit(a.ID)
		if got.Status != AuditDone || got.Model != "claude/sonnet" {
			t.Fatalf("audit = %s model=%q, want done claude/sonnet", got.Status, got.Model)
		}
		if !slices.ContainsFunc(got.Attempts, func(x AuditAttempt) bool {
			return strings.Contains(x.Error, "same-family exclusion waived on cross-family retries failed")
		}) {
			t.Fatalf("expected cross-family retries waiver note in attempts, got %+v", got.Attempts)
		}
	})

	t.Run("retry 1 does not waive on excluded_model or explicit bar above Sonnet", func(t *testing.T) {
		t.Run("excluded_model", func(t *testing.T) {
			ae, box := setup(t, "cursor", "claude")
			a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
				Project:     ae.p.Key,
				authorModel: "claude-opus-5-5",
				weakest:     reviewFloorBar,
			})
			if err != nil {
				t.Fatal(err)
			}
			ae.finish(gatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": "rate_limit"}, "HTTP 429: rate limited")
			ae.work()
			ae.setClock(ae.clockNow().Add(auditRetryStep + time.Minute))
			ae.runnerSeen(box, true)
			ae.s.CheckAudits(ae.ctx)
			ae.finish(nextGatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": "excluded_model"}, "The gateway ran the audit on a Claude model.")
			noMoreJobs(ae, box)
			if got := ae.audit(a.ID); got.Status == AuditDone || slices.Contains(got.Models, "claude/sonnet") {
				t.Fatalf("excluded_model on retry 1 must not waive same-family exclusion: status=%s models=%v", got.Status, got.Models)
			}
		})

		t.Run("explicit bar above Sonnet", func(t *testing.T) {
			ae, box := setup(t, "cursor", "claude")
			a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
				Project:     ae.p.Key,
				authorModel: "claude-opus-5-5",
				weakest:     "claude-opus-5-5",
			})
			if err != nil {
				t.Fatal(err)
			}
			ae.finish(gatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": "rate_limit"}, "HTTP 429: rate limited")
			ae.work()
			ae.setClock(ae.clockNow().Add(auditRetryStep + time.Minute))
			ae.runnerSeen(box, true)
			ae.s.CheckAudits(ae.ctx)
			ae.finish(nextGatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": "server"}, "HTTP 503: upstream error")
			noMoreJobs(ae, box)
			if got := ae.audit(a.ID); got.Status == AuditDone || slices.Contains(got.Models, "claude/sonnet") {
				t.Fatalf("explicit bar above Sonnet on retry 1 must not downgrade to claude/sonnet: status=%s models=%v", got.Status, got.Models)
			}
		})

		t.Run("retry 1 with no runnable gateway runner does not waive in advanceAuditNow", func(t *testing.T) {
			ae, box := setup(t, "cursor", "claude")
			a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
				Project:     ae.p.Key,
				authorModel: "claude-opus-5-5",
				weakest:     reviewFloorBar,
			})
			if err != nil {
				t.Fatal(err)
			}
			ae.finish(gatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": "rate_limit"}, "HTTP 429: rate limited")
			ae.work()
			// Take only FeatureGatewayAudit from the runner before retry 1, so
			// advanceAuditNow reaches its trailing fallback with the gateway's
			// job untaken: a runner that can't take it isn't the gateway
			// failing, and the runner can still run claude/sonnet (audit 4475.15).
			features, _ := json.Marshal([]string{FeatureConfine, FeatureAudit})
			if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE runners SET features = ? WHERE id = ?`, string(features), box.ID); err != nil {
				t.Fatal(err)
			}
			ae.setClock(ae.clockNow().Add(auditRetryStep + time.Minute))
			ae.runnerSeen(box, true)
			ae.s.CheckAudits(ae.ctx)
			c := ae.takeOn(box)
			if job := agentJobOf(t, c); job.CLI != "cursor" {
				t.Fatalf("retry 1 should run Cursor before the gateway, got %+v", job)
			}
			ae.finish(c.ID, "failed", map[string]any{}, "out of usage")
			noMoreJobs(ae, box)
			got := ae.audit(a.ID)
			if got.Status == AuditDone || got.Status == AuditQueued || slices.Contains(got.Models, "claude/sonnet") {
				t.Fatalf("advanceAuditNow on retry 1 without a gateway failure must not waive same-family exclusion: status=%s models=%v attempts=%+v", got.Status, got.Models, got.Attempts)
			}
			if !slices.ContainsFunc(got.Attempts, func(x AuditAttempt) bool {
				return x.Round == 1 && x.Model == "gateway/audit" && x.Outcome == "unavailable" && x.Job == 0
			}) {
				t.Fatalf("retry 1 should have found no runner for the gateway's job, got %+v", got.Attempts)
			}
		})

		t.Run("retry 1 the gateway passes over waives like a failed gateway job", func(t *testing.T) {
			// The gateway refused the model since retry 0 (a 403/404 holds it
			// out for gatewayRefusedFor): advanceAuditNow passes the gateway
			// over without a job, and its fallback takes the same waiver
			// settleAuditMode would have (audit 4475.3).
			ae, box := setup(t, "cursor", "claude")
			a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
				Project:     ae.p.Key,
				authorModel: "claude-opus-5-5",
				weakest:     reviewFloorBar,
			})
			if err != nil {
				t.Fatal(err)
			}
			ae.finish(gatewayJob(ae, box).ID, "failed", map[string]any{"gateway_error": "rate_limit"}, "HTTP 429: rate limited")
			ae.work()
			ae.setClock(ae.clockNow().Add(auditRetryStep + time.Minute))
			ae.s.gatewayRefused.Store(gatewayAuditModel, gatewayRefusedModel{until: ae.clockNow().Add(gatewayRefusedFor), why: "forbidden"})
			ae.runnerSeen(box, true)
			ae.s.CheckAudits(ae.ctx)
			local := nextLocalJob(ae, box)
			ae.finish(local.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
			got := ae.audit(a.ID)
			if got.Status != AuditDone || got.Model != "claude/sonnet" {
				t.Fatalf("audit = %s model=%q attempts=%+v, want done claude/sonnet", got.Status, got.Model, got.Attempts)
			}
			if !slices.ContainsFunc(got.Attempts, func(x AuditAttempt) bool {
				return x.Round == 1 && x.Model == "gateway/audit" && x.Job == 0 && strings.Contains(x.Error, "same-family exclusion waived on cross-family retries failed")
			}) {
				t.Fatalf("the passed-over gateway attempt should carry the waiver note, got %+v", got.Attempts)
			}
		})

		t.Run("a refused gateway on the first pass still keeps Claude out", func(t *testing.T) {
			ae, box := setup(t, "cursor", "claude")
			ae.s.gatewayRefused.Store(gatewayAuditModel, gatewayRefusedModel{until: ae.clockNow().Add(gatewayRefusedFor), why: "forbidden"})
			a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
				Project:     ae.p.Key,
				authorModel: "claude-opus-5-5",
				weakest:     reviewFloorBar,
			})
			if err != nil {
				t.Fatal(err)
			}
			ae.finish(ae.takeOn(box).ID, "failed", map[string]any{}, "out of usage")
			noMoreJobs(ae, box)
			if got := ae.audit(a.ID); slices.Contains(got.Models, "claude/sonnet") {
				t.Fatalf("a first pass must not waive the family exclusion: status=%s models=%v", got.Status, got.Models)
			}
		})
	})
}

// auditFamilyWaiver is the one decision every fallback site asks. The
// cross-family retry waiver needs every earlier pass to have reached the
// gateway and found it busy: a pass run again only because another model was
// busy, or endAuditFailed's rerun after a gateway error, never tried the
// gateway's cross-family models and found them all out (review c10186). And
// this pass's gateway has to have failed the audit too (gatewayOut): a runner
// that couldn't take the job, an expired job or excluded_model isn't that.
// Only standalone and PR audits take it (audit 4475.8, 4475.17).
func TestAuditFamilyWaiver(t *testing.T) {
	gw := func(round int, outcome string) AuditAttempt {
		return AuditAttempt{Model: "gateway/audit", Job: 7, Round: round, Outcome: outcome}
	}
	other := func(round int, outcome string) AuditAttempt {
		return AuditAttempt{Model: "cursor/grok-4.7-high", Job: 8, Round: round, Outcome: outcome}
	}
	busy1 := []AuditAttempt{gw(0, "busy")}
	for _, tc := range []struct {
		name              string
		a                 CodeAudit
		noBar, gatewayOut bool
		want              familyWaiver
	}{
		{"gateway busy on every earlier pass", CodeAudit{Retries: 2, Attempts: []AuditAttempt{gw(0, "busy"), gw(1, "busy")}}, false, true, waiverCrossFamily},
		{"PR audit's key", CodeAudit{requestKey: "pr-audit:12:abc", Retries: 1, Attempts: busy1}, false, true, waiverCrossFamily},
		{"first pass", CodeAudit{Retries: 0, Attempts: busy1}, false, true, ""},
		{"gateway didn't fail this pass", CodeAudit{Retries: 1, Attempts: busy1}, false, false, ""},
		{"only another model busy", CodeAudit{Retries: 1, Attempts: []AuditAttempt{other(0, "busy"), {Model: "gateway/audit", Round: 0, Outcome: "skipped"}}}, false, true, ""},
		{"rerun after a gateway error", CodeAudit{Retries: 1, Attempts: []AuditAttempt{gw(0, "model")}}, false, true, ""},
		{"gateway never taken", CodeAudit{Retries: 1, Attempts: []AuditAttempt{{Model: "gateway/audit", Round: 0, Outcome: "busy"}}}, false, true, ""},
		{"one pass without the gateway", CodeAudit{Retries: 2, Attempts: []AuditAttempt{gw(0, "busy"), other(1, "busy")}}, false, true, ""},
		{"bar above Sonnet", CodeAudit{Weakest: "claude-opus-5-5", Retries: 1, Attempts: busy1}, false, true, ""},
		{"review round's key", CodeAudit{requestKey: "review-round:9", Retries: 1, Attempts: busy1}, false, true, ""},
		{"review", CodeAudit{Purpose: AuditReview, Retries: 1, Attempts: busy1}, false, true, ""},
		{"stage review", CodeAudit{Purpose: AuditStageReview, requestKey: "stage-review:4:1", Retries: 1, Attempts: busy1}, false, true, ""},
		{"objective", CodeAudit{Purpose: AuditObjective, Retries: 1, Attempts: busy1}, false, true, ""},
		// A footprint check needs no waiver: authorFamilyExclude keeps no
		// family away from it (TestAuthorFamilyExclude). Its retries earn none.
		{"footprint", CodeAudit{Purpose: AuditFootprint, Retries: 1, Attempts: busy1}, false, true, ""},
		{"footprint above Sonnet's bar", CodeAudit{Purpose: AuditFootprint, Weakest: "claude-opus-5-5", Retries: 1, Attempts: busy1}, false, true, ""},
		{"no model at the bar", CodeAudit{Purpose: AuditFootprint}, true, true, waiverNoModelAtBar},
		// no_model_at_bar is main's waiver, for whatever settleAuditMode's
		// guards let through: a stage review or objective judge with no
		// model at its bar falls back to claude/sonnet rather than going
		// unreviewed (audit 4578.1). Their cross-family waiver stays off.
		{"stage review, no model at the bar", CodeAudit{Purpose: AuditStageReview, requestKey: "stage-review:4:r1:a1:1", Retries: 1, Attempts: busy1}, true, true, waiverNoModelAtBar},
		{"objective, no model at the bar", CodeAudit{Purpose: AuditObjective}, true, true, waiverNoModelAtBar},
	} {
		if got := auditFamilyWaiver(&tc.a, tc.noBar, tc.gatewayOut); got != tc.want {
			t.Errorf("%s: auditFamilyWaiver = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// authorFamilyExclude is the one family rule the gateway's exclude list and
// the local fallback read: a footprint check at a bar claude/sonnet meets
// keeps no family away, so its fallback needs no waiver and no failed
// gateway pass to earn one (review c10251); anything else keeps
// auditFamilyExclude's.
func TestAuthorFamilyExclude(t *testing.T) {
	const author = "claude-opus-5-5"
	for _, tc := range []struct {
		name        string
		a           CodeAudit
		keepsClaude bool
	}{
		{"PR audit", CodeAudit{authorModel: author}, true},
		{"footprint", CodeAudit{Purpose: AuditFootprint, authorModel: author}, false},
		{"footprint above Sonnet's bar", CodeAudit{Purpose: AuditFootprint, authorModel: author, Weakest: author}, true},
		{"stage review", CodeAudit{Purpose: AuditStageReview, authorModel: author}, true},
	} {
		got := authorFamilyExclude(&tc.a)
		if keeps := gatewayExcludes(got, "claude/sonnet"); keeps != tc.keepsClaude {
			t.Errorf("%s: authorFamilyExclude = %v, keeps claude/sonnet out %v, want %v", tc.name, got, keeps, tc.keepsClaude)
		}
		if !tc.keepsClaude && len(got) != 0 {
			t.Errorf("%s: authorFamilyExclude = %v, want none", tc.name, got)
		}
	}
}

// When a non-gateway CLI model (e.g. cursor/grok-4.7-high and medium) hits a
// usage limit ("spent"), subsequent audits with another CLI in the chain skip
// those spent models for auditCLISpentCooldown instead of cloning and failing
// on every audit; after the cooldown (or on an explicit single-CLI audit) the
// model is probed again and recovers if it succeeds.
func TestSpentCLIModelCooldownSkipsWastedRetries(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	gw := ae.gatewayBox()

	// Audit 1: cursor model fails with ActionRequiredError: out of usage;
	// gateway answers.
	a1, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	claim := ae.takeOn(ae.box)
	if job := agentJobOf(t, claim); job.CLI != "cursor" || job.Model != "grok-4.7-medium" {
		t.Fatalf("audit 1 job = %+v, want cursor/grok-4.7-medium", job)
	}
	ae.finish(claim.ID, "failed", map[string]any{}, "cursor-agent ended without an answer (ActionRequiredError: You're out of usage.)")
	gwClaim := ae.takeOn(gw)
	if job := agentJobOf(t, gwClaim); job.CLI != GatewayCLI {
		t.Fatalf("audit 1 fallback = %+v, want gateway", job)
	}
	ae.finish(gwClaim.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	if got := ae.audit(a1.ID); got.Status != AuditDone {
		t.Fatalf("audit 1 status = %s", got.Status)
	}

	// Audit 2 (within cooldown): default routing proactively demotes the
	// exhausted cursor pool behind gateway/audit so gateway takes slot 0
	// directly without enqueueing any cursor jobs.
	a2, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
		t.Fatalf("audit 2 wasted a cursor job during spent cooldown: %+v", agentJobOf(t, w.Job))
	}
	gwClaim2 := ae.takeOn(gw)
	if job := agentJobOf(t, gwClaim2); job.CLI != GatewayCLI {
		t.Fatalf("audit 2 job = %+v, want gateway", job)
	}
	ae.finish(gwClaim2.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	got2 := ae.audit(a2.ID)
	if got2.Status != AuditDone || len(got2.Attempts) != 1 || got2.Attempts[0].Model != "gateway/audit" || got2.Attempts[0].Outcome != "answered" {
		t.Fatalf("audit 2 = %s attempts=%+v", got2.Status, got2.Attempts)
	}
	if cursorSpent(got2) {
		t.Fatal("proactively demoted cursor pool must not report cursorSpent")
	}

	// Explicit chain placing cursor first during cooldown still skips cursor
	// at runtime with a synthetic "skipped" attempt instead of wasting a job.
	a2Explicit, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"cursor/grok-4.7-medium", "gateway/audit"}})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
		t.Fatalf("explicit audit 2 wasted a cursor job during spent cooldown: %+v", agentJobOf(t, w.Job))
	}
	gwClaim2Exp := ae.takeOn(gw)
	ae.finish(gwClaim2Exp.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	got2Exp := ae.audit(a2Explicit.ID)
	if got2Exp.Status != AuditDone || len(got2Exp.Attempts) != 2 || got2Exp.Attempts[0].Outcome != "skipped" {
		t.Fatalf("explicit audit 2 = %s attempts=%+v", got2Exp.Status, got2Exp.Attempts)
	}
	if cursorSpent(got2Exp) {
		t.Fatal("synthetic cooldown skips must not report cursorSpent")
	}

	// If the gateway runner goes offline during cooldown, an idle local model
	// takes the spent cursor slot's place (audit #6821.1).
	ae.runnerSeen(gw, false)
	aLocal, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	cLocal := ae.takeOn(ae.box)
	if job := agentJobOf(t, cLocal); job.CLI != claudeCLI {
		t.Fatalf("offline gateway with claude idle should yield the spent cursor slot, got %+v", job)
	}
	ae.finish(cLocal.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	if got := ae.audit(aLocal.ID); got.Status != AuditDone {
		t.Fatalf("offline-gateway local audit status = %s", got.Status)
	}

	// With no local model to take its place either, the spent cursor model is
	// NOT skipped (there is no runnable alternative).
	ae.s.auditSpent.note(ae.clockNow(), ae.admin.User.ID, claudeCLI, "sonnet")
	aOffline, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	cOffline := ae.takeOn(ae.box)
	if job := agentJobOf(t, cOffline); job.CLI != "cursor" || job.Model != "grok-4.7-medium" {
		t.Fatalf("offline gateway fallback should still try cursor, got %+v", job)
	}
	// Answering (even unreadable) clears cooldown for the cursor pool; finish clean here.
	ae.finish(cOffline.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	if got := ae.audit(aOffline.ID); got.Status != AuditDone {
		t.Fatalf("offline-gateway audit status = %s", got.Status)
	}
	ae.s.auditSpent.clear(ae.admin.User.ID, claudeCLI, "sonnet")
	ae.runnerSeen(gw, true)

	// Re-spend cursor, then verify a synthetic skip followed by
	// a gateway failure does NOT turn the audit into AuditLimited.
	aSpend, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	ae.finish(ae.takeOn(ae.box).ID, "failed", map[string]any{}, "ActionRequiredError: You're out of usage.")
	gwSpend := ae.takeOn(gw)
	ae.finish(gwSpend.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	if got := ae.audit(aSpend.ID); got.Status != AuditDone {
		t.Fatalf("re-spend audit = %s", got.Status)
	}
	aFail, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	gwFail := ae.takeOn(gw)
	ae.finish(gwFail.ID, "failed", map[string]any{"gateway_error": "model"}, "gateway model crashed")
	// Default chain falls back to local claude/sonnet on gateway failure; fail
	// that too and verify the synthetic skips do NOT turn the audit into limited.
	fbFail := ae.takeOn(ae.box)
	if job := agentJobOf(t, fbFail); job.CLI != "claude" || job.Model != "sonnet" {
		t.Fatalf("expected local claude/sonnet fallback, got %+v", job)
	}
	ae.finish(fbFail.ID, "failed", map[string]any{}, "claude crashed")
	if got := ae.audit(aFail.ID); got.Status != AuditFailed {
		t.Fatalf("synthetic skip + gateway/fallback error should end failed (not limited), got %s attempts=%+v", got.Status, got.Attempts)
	}

	// Manual single-CLI audit during cooldown still runs (no other CLI in chain)
	// and clears the cooldown for the cursor pool when it succeeds.
	manual, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"cursor/grok-4.7-high"}})
	if err != nil {
		t.Fatal(err)
	}
	mClaim := ae.takeOn(ae.box)
	if job := agentJobOf(t, mClaim); job.CLI != "cursor" || job.Model != "grok-4.7-high" {
		t.Fatalf("manual cursor audit = %+v", job)
	}
	ae.finish(mClaim.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	if got := ae.audit(manual.ID); got.Status != AuditDone {
		t.Fatalf("manual audit status = %s", got.Status)
	}

	// Loose "disk quota exceeded" error must NOT trigger the 1h CLI spent cooldown.
	aDisk, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	ae.finish(ae.takeOn(ae.box).ID, "failed", map[string]any{}, "can't get the repository: write /tmp/x: disk quota exceeded")
	ae.finish(ae.takeOn(gw).ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	if got := ae.audit(aDisk.ID); got.Status != AuditDone {
		t.Fatalf("disk quota audit = %s", got.Status)
	}

	// Audit 3: cursor pool was NOT cooled down by disk quota and is tried again immediately;
	// exhausting grok-4.7-high in a custom chain skips grok-4.7-medium straight to gateway (pool-scoped).
	a3, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"cursor/grok-4.7-high", "cursor/grok-4.7-medium", "gateway/audit"}})
	if err != nil {
		t.Fatal(err)
	}
	c3 := ae.takeOn(ae.box)
	if job := agentJobOf(t, c3); job.CLI != "cursor" || job.Model != "grok-4.7-high" {
		t.Fatalf("audit 3 after disk quota = %+v, want cursor/grok-4.7-high", job)
	}
	ae.finish(c3.ID, "failed", map[string]any{}, "out of usage")
	// cursor/grok-4.7-medium shares the cursor pool so audit 3 skips it straight to gateway.
	gwClaim3 := ae.takeOn(gw)
	if job := agentJobOf(t, gwClaim3); job.CLI != GatewayCLI {
		t.Fatalf("audit 3 should skip pool-spent medium to gateway, got %+v", job)
	}
	ae.finish(gwClaim3.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	if got := ae.audit(a3.ID); got.Status != AuditDone {
		t.Fatalf("audit 3 status = %s", got.Status)
	}

	// After advancing clock past auditCLISpentCooldown, cursor is probed again.
	ae.setClock(ae.clockNow().Add(time.Hour + time.Minute))
	ae.runnerSeen(ae.box, true)
	ae.runnerSeen(gw, true)
	a4, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	c4 := ae.takeOn(ae.box)
	if job := agentJobOf(t, c4); job.CLI != "cursor" || job.Model != "grok-4.7-medium" {
		t.Fatalf("audit 4 after cooldown expiry = %+v, want cursor/grok-4.7-medium", job)
	}
	ae.finish(c4.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
	if got := ae.audit(a4.ID); got.Status != AuditDone || got.Model != "cursor/grok-4.7-medium" {
		t.Fatalf("audit 4 = %s model=%q", got.Status, got.Model)
	}

	// auditComment with blank Model never starts with a leading space.
	if c := auditComment(&CodeAudit{ID: 99}, "https://wp.example"); !strings.Contains(c, "The audit found nothing worth reporting") {
		t.Errorf("auditComment with blank model = %q", c)
	}
}

// WP-2005 / WP-2362: httpLLM.TaskLimits reads documented gateway concurrency
// ceilings (policy.limits.tasks_in_flight, task_limits.tasks_in_flight,
// task_limits.max_concurrent, sandbox.max_concurrent) and applies the tighter
// positive bound, returning 0 when unreported.
func TestHTTPLLMTaskLimitsConcurrency(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want GatewayLimits
	}{
		"policy and sandbox min": {
			body: `{"task_limits":{"archive_bytes":67108864,"file_bytes":8388608},"policy":{"limits":{"tasks_in_flight":6}},"sandbox":{"max_concurrent":4}}`,
			want: GatewayLimits{ArchiveBytes: 64 << 20, FileBytes: 8 << 20, TasksInFlight: 4},
		},
		"task_limits tasks_in_flight": {
			body: `{"task_limits":{"archive_bytes":20971520,"file_bytes":5242880,"tasks_in_flight":8}}`,
			want: GatewayLimits{ArchiveBytes: 20 << 20, FileBytes: 5 << 20, TasksInFlight: 8},
		},
		"task_limits max_concurrent tighter than policy": {
			body: `{"task_limits":{"max_concurrent":3},"policy":{"limits":{"tasks_in_flight":6}}}`,
			want: GatewayLimits{TasksInFlight: 3},
		},
		"policy only": {
			body: `{"policy":{"limits":{"tasks_in_flight":10}}}`,
			want: GatewayLimits{TasksInFlight: 10},
		},
		"zero fallback when unreported": {
			body: `{"task_limits":{"archive_bytes":20971520,"file_bytes":5242880}}`,
			want: GatewayLimits{ArchiveBytes: 20 << 20, FileBytes: 5 << 20, TasksInFlight: 0},
		},
		"unverified tasks wrapper ignored": {
			body: `{"tasks":{"max_concurrent":1,"tasks_in_flight":1}}`,
			want: GatewayLimits{TasksInFlight: 0},
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			p := &AIProvider{Kind: "openai", BaseURL: srv.URL + "/v1", apiKey: "olm_test"}
			got, err := gatewayClient().TaskLimits(context.Background(), p)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("TaskLimits = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// WP-2362: Gateway concurrency respects gateway-reported limits (WP-2005),
// does NOT let queued-at-gateway or unreachable tasks cause head-of-line
// blocking for waiting audits, honors HTTP 429/503 Retry-After backpressure,
// and surfaces gateway unreachability in review progress.
func TestGatewayDynamicLimitAndNoHeadOfLineBlocking(t *testing.T) {
	t.Run("respects gateway-reported tasks_in_flight", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		gw.limits = GatewayLimits{ArchiveBytes: 20 << 20, FileBytes: 5 << 20, TasksInFlight: 4}
		box := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
		})
		for range 5 {
			if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}}); err != nil {
				t.Fatal(err)
			}
		}
		ae.work()
		for i := range 4 {
			if w := ae.env.poll(ae.admin, box, RunnerPoll{Lanes: []string{LaneGateway}}); w.Job == nil {
				t.Fatalf("expected active claim %d under dynamic limit 4", i+1)
			}
		}
		if w := ae.env.poll(ae.admin, box, RunnerPoll{Lanes: []string{LaneGateway}}); w.Job != nil {
			t.Fatalf("claimed 5th active job past gateway-reported limit 4: %+v", w.Job)
		}
		var waitingJobID int64
		if err := ae.s.db.R.QueryRow(`SELECT id FROM runner_jobs WHERE state = 'queued' AND cli = ? LIMIT 1`, GatewayCLI).Scan(&waitingJobID); err != nil {
			t.Fatal(err)
		}
		if why := ae.s.jobWaiting(ae.ctx, waitingJobID); !strings.Contains(why, "The gateway runs 4 of Waypoint's audits at once and 4 are running") {
			t.Errorf("queuedWhy = %q, want dynamic limit 4", why)
		}
	})

	t.Run("queued and unreachable gateway jobs do not block waiting audits", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		box := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
		})
		for range GatewayTasksInFlight + 1 {
			if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}}); err != nil {
				t.Fatal(err)
			}
		}
		ae.work()
		var claims []*RunnerClaim
		for i := range GatewayTasksInFlight {
			c := ae.env.poll(ae.admin, box, RunnerPoll{Lanes: []string{LaneGateway}})
			if c.Job == nil {
				t.Fatalf("claim %d nil", i)
			}
			claims = append(claims, c.Job)
			// Start each task at the gateway; CreateTask returns status="queued".
			ae.startTask(c.Job.ID)
		}
		// Mark 4 of them as running and unreachable at the gateway (2 stay queued).
		gw.mu.Lock()
		for i := 2; i < GatewayTasksInFlight; i++ {
			id := fmt.Sprintf("task_%d", i+1)
			gw.tasks[id].Status = "running"
		}
		gw.mu.Unlock()
		for i := 2; i < GatewayTasksInFlight; i++ {
			if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, claims[i].ID); err != nil {
				t.Fatal(err)
			}
		}
		gw.mu.Lock()
		gw.taskErr = errors.New("502 Bad Gateway")
		gw.mu.Unlock()
		pollAll := func() {
			for i := 2; i < GatewayTasksInFlight; i++ {
				v, err := ae.s.GatewayTask(ae.ctx, ae.admin, claims[i].ID)
				if err != nil || v.Status != GatewayTaskUnknown || v.ErrorKind != "unreachable" {
					t.Fatalf("GatewayTask(%d) = %+v, %v", claims[i].ID, v, err)
				}
			}
		}
		pollAll()
		// 4423.1: one failed poll is a blip, and those tasks still run at the
		// gateway: they keep their active places, so nothing is over-admitted.
		st, err := ae.s.gatewaySlotState(ae.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if st.active != 4 || st.unreachable != 0 {
			t.Fatalf("after one failed poll each, slotState = %+v, want the 4 still active", st)
		}
		for range gatewayJobFlapThreshold - 1 {
			pollAll()
		}
		// Now 2 are queued at gateway and 4 are unreachable (0 active!) -> 7th audit MUST be claimable.
		st, err = ae.s.gatewaySlotState(ae.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if st.active != 0 || st.queuedAtGateway != 2 || st.unreachable != 4 {
			t.Fatalf("slotState = %+v, want active=0 queued=2 unreachable=4", st)
		}
		if w := ae.env.poll(ae.admin, box, RunnerPoll{Lanes: []string{LaneGateway}}); w.Job == nil {
			t.Fatalf("7th waiting audit was head-of-line blocked behind queued/unreachable jobs")
		}
		// review_progress gatewayTaskLine surfaces unreachability clearly.
		if line := ae.s.gatewayTaskLine(ae.ctx, claims[2].ID, ae.clockNow().UnixMilli()); !strings.Contains(line, "gateway unreachable") {
			t.Errorf("gatewayTaskLine = %q, want unreachable diagnostic", line)
		}
	})

	t.Run("backpressure pauses claims until Retry-After expires", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		box := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
		})
		for range 2 {
			if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}}); err != nil {
				t.Fatal(err)
			}
		}
		ae.work()
		c1 := ae.env.poll(ae.admin, box, RunnerPoll{Lanes: []string{LaneGateway}}).Job
		if c1 == nil {
			t.Fatal("first claim nil")
		}
		gw.mu.Lock()
		gw.refuse = []error{&gatewayRefusal{status: http.StatusTooManyRequests, code: "queue_full", msg: "gateway queue full", retryAfter: time.Minute}}
		gw.mu.Unlock()
		if v := ae.startTask(c1.ID); v.Status != GatewayTaskRefused || v.ErrorKind != "queue_full" {
			t.Fatalf("refused view = %+v", v)
		}
		if w := ae.env.poll(ae.admin, box, RunnerPoll{Lanes: []string{LaneGateway}}); w.Job != nil {
			t.Fatalf("claimed second job during gateway backpressure: %+v", w.Job)
		}
		var qID int64
		if err := ae.s.db.R.QueryRow(`SELECT id FROM runner_jobs WHERE state = 'queued' AND cli = ? LIMIT 1`, GatewayCLI).Scan(&qID); err != nil {
			t.Fatal(err)
		}
		if why := ae.s.jobWaiting(ae.ctx, qID); !strings.Contains(why, "The gateway asked to wait (queue_full)") {
			t.Errorf("queuedWhy during backpressure = %q", why)
		}
		// Advance past Retry-After -> second audit becomes claimable immediately.
		ae.setClock(ae.clockNow().Add(61 * time.Second))
		ae.runnerSeen(box, true)
		if w := ae.env.poll(ae.admin, box, RunnerPoll{Lanes: []string{LaneGateway}}); w.Job == nil {
			t.Fatalf("second job not claimable after backpressure expired")
		}
	})
}

// WP-2362: localAuditFallbackAllowed suppressing claude/sonnet when a sibling
// runs Sonnet must NOT disable GatewayQueueMax, and a sibling that audited a
// different head SHA must NOT suppress fallback on a new head SHA.
func TestGatewayQueueMaxDecoupledFromSiblingSonnetAndNewHeadSHA(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	box := ae.runner(ae.admin, "box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude"}}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
	})
	// Insert a completed sibling claude/sonnet audit on the same round for SHA aaa111.
	const roundID int64 = 777
	if _, err := ae.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, status, model, models, purpose, request_key, title, owner_id, created_at)
		VALUES (?, 1, ?, 'branch', 'feat', 'aaa1111111111111111111111111111111111111', ?, 'claude/sonnet', '[{"cli":"claude","model":"sonnet"}]', ?, ?, 'Sonnet review', ?, ?)`,
		ae.p.ID, ae.repo.Repo, AuditDone, AuditReview, fmt.Sprintf(reviewerAuditKey, roundID), ae.admin.User.ID, ae.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// Request primary gateway audit on the same round.
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
		Project:    ae.p.Key,
		Via:        "system",
		purpose:    AuditReview,
		requestKey: fmt.Sprintf(reviewAuditKey, roundID),
		chain:      []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Even with sibling Sonnet on the same round, GatewayQueueMax MUST still be bounded!
	claim := ae.takeOn(box)
	if in := agentJobOf(t, claim); in.GatewayQueueMax != int64(GatewayQueueMax/time.Second) {
		t.Fatalf("GatewayQueueMax = %d, want %d even when sibling Sonnet suppresses local fallback", in.GatewayQueueMax, int64(GatewayQueueMax/time.Second))
	}
	// On the same head SHA (aaa111), sibling Sonnet suppresses duplicate fallback.
	aRow, err := ae.s.auditRow(ae.ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	aRow.ToSHA = "aaa1111111111111111111111111111111111111"
	if !ae.s.roundHasSiblingModelAudit(ae.ctx, aRow, "claude/sonnet") {
		t.Errorf("same-head sibling Sonnet should be detected as duplicate")
	}
	// On a NEW head SHA (bbb222), sibling Sonnet on old SHA must NOT block re-review fallback.
	aRow.ToSHA = "bbb2222222222222222222222222222222222222"
	if ae.s.roundHasSiblingModelAudit(ae.ctx, aRow, "claude/sonnet") {
		t.Errorf("sibling Sonnet on stale head SHA must not suppress fallback on new head SHA")
	}
}

// Audit 4380.1, 4380.4, 4380.5, 4380.6, 4380.16:
//   - 16+ unreachable jobs with active==0 must NOT trip gatewayFull.
//   - a running task showing no progress keeps its active place (4462.1).
//   - gatewayInFlightCount fails safe (never returns 0) on DB read errors.
//   - gatewayHealth flapping window, 10m pruning, and warn threshold/cooldown.
func TestGatewayAudit4380Regressions(t *testing.T) {
	t.Run("unreachable jobs past maxTotal do not block active claims", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		box := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
		})
		now := ae.clockNow()
		// Insert GatewayLaneSlots (16) running gateway jobs whose tasks are unreachable.
		raw, _ := json.Marshal(AgentJob{CLI: GatewayCLI, Model: gatewayAuditModel, Prompt: "audit", Repo: "https://x.test/a/b.git"})
		for i := range GatewayLaneSlots {
			var aid int64
			if err := ae.s.db.W.QueryRow(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, title, status, purpose, owner_id, created_at)
				VALUES (?, ?, 'me/app', 'repo', 'main', 'main', 'unreach', 'running', 'audit', ?, ?) RETURNING id`,
				ae.p.ID, ae.f.ID, ae.admin.User.ID, now.UnixMilli()).Scan(&aid); err != nil {
				t.Fatal(err)
			}
			res, err := ae.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, created_by, kind, title, input, timeout, source, source_id, cli, state, created_at, started_at)
				VALUES (?, ?, ?, 'unreach', ?, 3600, 'audit', ?, ?, 'running', ?, ?)`,
				ae.admin.User.ID, ae.admin.User.ID, JobAudit, string(raw), aid, GatewayCLI, now.UnixMilli(), now.UnixMilli())
			if err != nil {
				t.Fatal(err)
			}
			jid, _ := res.LastInsertId()
			tid := fmt.Sprintf("task_unreach_%d", i)
			if _, err := ae.s.db.W.Exec(`INSERT INTO gateway_tasks(task_id, audit_id, job_id, model, status, created_at, polled_at) VALUES (?, ?, ?, 'audit', 'running', ?, ?)`,
				tid, aid, jid, now.UnixMilli(), now.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			// Sustained: one failed poll alone is a blip and stays active.
			ae.s.gwHealth.notePollUnreachable(now.Add(-gatewayPollStaleAfter), jid, tid, "502 Bad Gateway")
			ae.s.gwHealth.notePollUnreachable(now, jid, tid, "502 Bad Gateway")
		}
		// Queue a fresh 17th gateway audit — active==0, so it MUST still be claimable!
		_ = gw
		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}}); err != nil {
			t.Fatal(err)
		}
		ae.work()
		st, err := ae.s.gatewaySlotState(ae.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if st.active != 0 || st.unreachable != GatewayLaneSlots || st.gatewayFull() {
			t.Fatalf("slotState = %+v, gatewayFull=%v (want active=0 unreachable=%d gatewayFull=false)", st, st.gatewayFull(), GatewayLaneSlots)
		}
		if w := ae.env.poll(ae.admin, box, RunnerPoll{Lanes: []string{LaneGateway}}); w.Job == nil {
			t.Fatal("17th audit was blocked by 16 unreachable jobs even though active=0")
		}
	})

	t.Run("a running task showing no progress stays active within GatewayRunMax and is flagged once past it", func(t *testing.T) {
		// 4462.1 / WP-2743: the gateway counts a task's tokens only as an
		// attempt ends, so a running task with 0 tokens stays active and
		// unflagged throughout GatewayRunMax. Once past GatewayRunMax it still
		// counts as active (still occupying a gateway slot until cancelled)
		// while inspectGatewayAudits flags it as stalled.
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		box := ae.runner(ae.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
		})
		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway"}}); err != nil {
			t.Fatal(err)
		}
		ae.work()
		claim := ae.takeOn(box)
		v := ae.startTask(claim.ID)
		gw.mu.Lock()
		gw.tasks[v.ID].Status = "running"
		gw.tasks[v.ID].ServedBy = "vendor/model-a"
		gw.mu.Unlock()
		start := ae.clockNow()
		for _, at := range []time.Duration{0, 10 * time.Minute, GatewayRunMax - time.Minute} {
			ae.setClock(start.Add(at))
			if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
				t.Fatal(err)
			}
			st, err := ae.s.gatewaySlotState(ae.ctx)
			if err != nil {
				t.Fatal(err)
			}
			if st.active != 1 || st.total != 1 {
				t.Fatalf("running with no tokens for %s: %+v, want it active", at, st)
			}
			rep, err := ae.s.inspectGatewayAudits(ae.ctx, 0, ae.clockNow())
			if err != nil {
				t.Fatal(err)
			}
			if rep.active != 1 || len(rep.flagged) != 0 {
				t.Fatalf("inspector flagged a polled running task at %s (< %s): %+v", at, GatewayRunMax, rep)
			}
		}
		if line := ae.s.gatewayTaskLine(ae.ctx, claim.ID, ae.clockNow().UnixMilli()); !strings.Contains(line, "(none reported yet)") {
			t.Errorf("gatewayTaskLine with 0 tokens = %q, want '(none reported yet)'", line)
		}
		// Past GatewayRunMax, it still counts against active capacity until
		// cancelled, and inspectGatewayAudits flags it as GatewayStalled.
		ae.setClock(start.Add(GatewayRunMax + time.Minute))
		if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, claim.ID); err != nil {
			t.Fatal(err)
		}
		rep, err := ae.s.inspectGatewayAudits(ae.ctx, 0, ae.clockNow())
		if err != nil {
			t.Fatal(err)
		}
		if rep.active != 1 || len(rep.flagged) != 1 || rep.flagged[0].errKind != GatewayStalled || rep.flagged[0].recoverable {
			t.Fatalf("inspector at GatewayRunMax+1m = %+v, want 1 flagged non-recoverable GatewayStalled", rep)
		}
	})

	t.Run("gatewayInFlightCount fails safe on cancelled context", func(t *testing.T) {
		ae := newAgentEnv(t)
		cancelled, cancel := context.WithCancel(ae.ctx)
		cancel()
		// Both reads fail; each term fails safe on its own (4424.1: the
		// queued count must not read as zero when only it fails).
		if n := ae.s.gatewayInFlightCount(cancelled, ae.admin.User.ID); n < 2*GatewayTasksInFlight {
			t.Fatalf("gatewayInFlightCount on cancelled ctx = %d, want >= %d (fail-safe)", n, 2*GatewayTasksInFlight)
		}
	})

	t.Run("gatewayHealth flap window, 10m prune, and warn threshold/cooldown", func(t *testing.T) {
		var h gatewayHealth
		t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		var warns int
		for i := range gatewayJobFlapThreshold {
			w, _ := h.notePollUnreachable(t0.Add(time.Duration(i)*10*time.Second), 42, "task_flap", "502")
			if w {
				warns++
			}
		}
		// 6 errors >= gatewayWarnErrThreshold (5): should warn once (2m cooldown suppresses 6th).
		if warns != 1 {
			t.Fatalf("warns = %d, want 1 (threshold 5 with 2m cooldown)", warns)
		}
		// A single reachable poll clears unreachableAt, but flapping window still marks job unreachable within 2m!
		h.notePollReachable(t0.Add(time.Minute), 42, "task_flap")
		_, _, n, active := h.jobUnreachable(t0.Add(time.Minute+10*time.Second), 42)
		if !active || n != gatewayJobFlapThreshold {
			t.Fatalf("flapping job after 1 reachable poll: active=%v n=%d, want true/%d", active, n, gatewayJobFlapThreshold)
		}
		// After 2m quiet, flapping clears; after 10m window, windowErrs prune to 0.
		_, _, nQuiet, activeQuiet := h.jobUnreachable(t0.Add(3*time.Minute), 42)
		if activeQuiet || nQuiet != gatewayJobFlapThreshold {
			t.Fatalf("after 2m quiet: active=%v n=%d, want false/%d", activeQuiet, nQuiet, gatewayJobFlapThreshold)
		}
		_, _, nPruned, _ := h.jobUnreachable(t0.Add(gatewayHealthWindow+2*time.Minute), 42)
		if nPruned != 0 {
			t.Fatalf("after 10m prune: n=%d, want 0", nPruned)
		}
		// After 2m cooldown with >= 5 fresh errors, warn fires again.
		tLater := t0.Add(gatewayHealthWindow + 3*time.Minute)
		warns = 0
		for i := range gatewayWarnErrThreshold {
			w, _ := h.notePollUnreachable(tLater.Add(time.Duration(i)*time.Second), 42, "task_flap", "503")
			if w {
				warns++
			}
		}
		if warns != 1 {
			t.Fatalf("warns after cooldown = %d, want 1", warns)
		}
	})
}

// WP-2570: a Cursor model after another Cursor model that just spent the
// shared pool isn't asked again in the same pass.
func TestAuditCursorPoolSpentSkipsLaterCursorModel(t *testing.T) {
	ae := newAgentEnv(t)
	box := ae.runner(ae.admin, "cursorbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureConfine, FeatureAudit}
	})
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"cursor/grok-4.7-high", "cursor/grok-4.7-medium"}})
	if err != nil {
		t.Fatal(err)
	}
	c := ae.takeOn(box)
	if job := agentJobOf(t, c); job.Model != "grok-4.7-high" {
		t.Fatalf("first job = %+v", job)
	}
	ae.finish(c.ID, "failed", map[string]any{}, "out of usage")
	ae.work()
	if w := ae.rpoll(ae.admin, box); w.Job != nil {
		t.Fatalf("a second Cursor job was claimed after the pool was spent: %+v", agentJobOf(t, w.Job))
	}
	if got := ae.audit(a.ID); got.Status != AuditLimited {
		t.Fatalf("audit status = %s, want limited; attempts=%+v", got.Status, got.Attempts)
	}
}

// WP-2570: with the Cursor pool already cooling down, a Cursor model that
// failed some other way than a usage limit doesn't stand for the pool being
// spent: the next Cursor model is still asked, and the audit that then fails
// ends failed, not limited.
func TestAuditCursorNonLimitFailureStillAsksLaterCursorModel(t *testing.T) {
	ae := newAgentEnv(t)
	box := ae.runner(ae.admin, "cursorbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureConfine, FeatureAudit}
	})
	ae.s.auditSpent.note(ae.s.now(), ae.admin.User.ID, "cursor", "grok-4.7-high")
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"cursor/grok-4.7-high", "cursor/grok-4.7-medium"}})
	if err != nil {
		t.Fatal(err)
	}
	c := ae.takeOn(box)
	if job := agentJobOf(t, c); job.Model != "grok-4.7-high" {
		t.Fatalf("first job = %+v", job)
	}
	ae.finish(c.ID, "failed", map[string]any{}, "timed out")
	c2 := ae.takeOn(box)
	if job := agentJobOf(t, c2); job.Model != "grok-4.7-medium" {
		t.Fatalf("second job = %+v, want grok-4.7-medium probed after a timeout", job)
	}
	ae.finish(c2.ID, "failed", map[string]any{}, "timed out")
	ae.work()
	got := ae.audit(a.ID)
	if got.Status != AuditFailed {
		t.Fatalf("audit status = %s, want failed; attempts=%+v", got.Status, got.Attempts)
	}
	if slices.ContainsFunc(got.Attempts, func(x AuditAttempt) bool { return x.Outcome == "spent" }) {
		t.Fatalf("a timeout was recorded as a usage limit: %+v", got.Attempts)
	}
}

// WP-2743: running gateway audits carry purpose- and pool-aware GatewayRunMax
// bounds (and matching OpenLLMs timeout_seconds caps), fail over immediately on
// gateway_stalled to the next slot or local fallback, retry with backoff when
// no fallback exists, and cancel any leaked remote task on non-done exit.
func TestGatewayRunMaxAndStalledFailover(t *testing.T) {
	t.Run("footprint audit bounds gateway/free and gateway/audit and fails over to local fallback", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		box := ae.runner(ae.admin, "box", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude"}, {Name: "cursor"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
		})
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project:     ae.p.Key,
			purpose:     AuditFootprint,
			authorModel: "claude-opus-5-5",
			weakest:     reviewFloorBar,
			prContext:   "footprint scope check",
		})
		if err != nil {
			t.Fatal(err)
		}
		ae.work()
		c1 := ae.takeOn(box)
		in1 := agentJobOf(t, c1)
		if in1.CLI != GatewayCLI || in1.Model != gatewayFreeModel || in1.GatewayRunMax != int64(gatewayFootprintFreeRunMax/time.Second) {
			t.Fatalf("slot 0 = %+v, want gateway/free with GatewayRunMax=%d", in1, int64(gatewayFootprintFreeRunMax/time.Second))
		}
		v1 := ae.startTask(c1.ID)
		_, spec1 := gw.sent()
		if want := gatewayTaskRunCap(in1.GatewayRunMax); spec1.Timeout != want {
			t.Fatalf("footprint gateway/free timeout_seconds = %d, want %d", spec1.Timeout, want)
		}
		// Simulate runner cancelling at GatewayRunMax and failing with gateway_stalled.
		if err := ae.s.CancelGatewayTask(ae.ctx, ae.admin, c1.ID); err != nil {
			t.Fatal(err)
		}
		ae.finish(c1.ID, "failed", map[string]any{"gateway_error": GatewayStalled, "gateway_task": v1.ID}, "The audit stayed running at the gateway for 20m0s without finishing")
		ae.work()

		// Advances immediately to slot 1 (gateway/audit) with GatewayFootprintRunMax.
		c2 := ae.takeOn(box)
		in2 := agentJobOf(t, c2)
		if in2.CLI != GatewayCLI || in2.Model != gatewayAuditModel || in2.GatewayRunMax != int64(GatewayFootprintRunMax/time.Second) {
			t.Fatalf("slot 1 = %+v, want gateway/audit with GatewayRunMax=%d", in2, int64(GatewayFootprintRunMax/time.Second))
		}
		v2 := ae.startTask(c2.ID)
		_, spec2 := gw.sent()
		if want := gatewayTaskRunCap(in2.GatewayRunMax); spec2.Timeout != want {
			t.Fatalf("footprint gateway/audit timeout_seconds = %d, want %d", spec2.Timeout, want)
		}
		// Fail slot 1 WITHOUT runner calling CancelGatewayTask first: server
		// settleAuditMode must cancel the still-active remote task as a backup
		// so no orphan leaks, and immediately fall back to local claude/sonnet.
		ae.finish(c2.ID, "failed", map[string]any{"gateway_error": GatewayStalled, "gateway_task": v2.ID}, "The audit stayed running at the gateway for 25m0s without finishing")
		ae.work()

		gw.mu.Lock()
		cancels := slices.Clone(gw.cancels)
		gw.mu.Unlock()
		if !slices.Contains(cancels, v1.ID) || !slices.Contains(cancels, v2.ID) || len(cancels) != 2 {
			t.Fatalf("cancels = %v, want exactly [%s %s]", cancels, v1.ID, v2.ID)
		}

		c3 := ae.takeOn(box)
		if in3 := agentJobOf(t, c3); in3.CLI != "claude" || in3.Model != "sonnet" {
			t.Fatalf("local fallback = %+v, want claude/sonnet", in3)
		}
		ae.finish(c3.ID, "done", map[string]any{"answer": "In scope.", "structured": map[string]any{"summary": "In scope.", "findings": []any{}}}, "")
		ae.work()
		got := ae.audit(a.ID)
		if got.Status != AuditDone || got.Model != "claude/sonnet" || len(got.Attempts) != 3 {
			t.Fatalf("audit = %s model=%q attempts=%+v", got.Status, got.Model, got.Attempts)
		}
		for i := range 2 {
			att := got.Attempts[i]
			if att.Outcome != "timeout" || att.GatewayError != GatewayStalled || !att.Outage {
				t.Errorf("attempt[%d] = %+v, want Outcome=timeout GatewayError=%q Outage=true", i, att, GatewayStalled)
			}
		}
	})

	t.Run("gateway/audit stalls fail over to next chain model and retry with backoff when alone", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		box := ae.runner(ae.admin, "box", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
		})
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			Models:  []string{"gateway/audit", "cursor/grok-4.7-medium"},
		})
		if err != nil {
			t.Fatal(err)
		}
		ae.work()
		c1 := ae.takeOn(box)
		in1 := agentJobOf(t, c1)
		if in1.GatewayRunMax != int64(GatewayRunMax/time.Second) {
			t.Fatalf("gateway/audit GatewayRunMax = %d, want %d", in1.GatewayRunMax, int64(GatewayRunMax/time.Second))
		}
		v1 := ae.startTask(c1.ID)
		_, spec1 := gw.sent()
		if want := gatewayTaskRunCap(in1.GatewayRunMax); spec1.Timeout != want {
			t.Fatalf("gateway/audit timeout_seconds = %d, want %d", spec1.Timeout, want)
		}
		ae.finish(c1.ID, "failed", map[string]any{"gateway_error": GatewayStalled, "gateway_task": v1.ID}, "stalled")
		ae.work()
		c2 := ae.takeOn(box)
		if in2 := agentJobOf(t, c2); in2.CLI != "cursor" || in2.Model != "grok-4.7-medium" {
			t.Fatalf("failover slot = %+v, want cursor/grok-4.7-medium", in2)
		}
		ae.finish(c2.ID, "done", auditResult("Read it.", gatewayFinding), "")
		ae.work()
		if got := ae.audit(a.ID); got.Status != AuditDone || got.Model != "cursor/grok-4.7-medium" {
			t.Fatalf("audit = %s model=%q", got.Status, got.Model)
		}

		// Gateway-only chain with no local fallback requeues with backoff on gateway_stalled.
		alone, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			Models:  []string{"gateway/audit"},
		})
		if err != nil {
			t.Fatal(err)
		}
		ae.work()
		ca := ae.takeOn(box)
		ae.finish(ca.ID, "failed", map[string]any{"gateway_error": GatewayStalled}, "stalled")
		ae.work()
		gotAlone := ae.audit(alone.ID)
		if gotAlone.Status != AuditQueued || gotAlone.Retries != 1 || gotAlone.RetryAt == nil {
			t.Fatalf("gateway-only stalled audit = %s retries=%d retryAt=%v, want queued retry with backoff", gotAlone.Status, gotAlone.Retries, gotAlone.RetryAt)
		}
	})

	t.Run("last-slot AuditCheck bounds queue+run inside checkPatience", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		box := ae.gatewayBox()
		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			purpose: AuditCheck,
			Models:  []string{"gateway/audit"},
		}); err != nil {
			t.Fatal(err)
		}
		ae.work()
		c := ae.takeOn(box)
		in := agentJobOf(t, c)
		if in.GatewayRunMax != int64(checkGatewayRunMax/time.Second) {
			t.Fatalf("AuditCheck GatewayRunMax = %d, want %d", in.GatewayRunMax, int64(checkGatewayRunMax/time.Second))
		}
		if total := time.Duration(in.GatewayQueueMax+in.GatewayRunMax) * time.Second; total >= checkPatience {
			t.Fatalf("last-slot AuditCheck queue (%ds) + run (%ds) = %s >= checkPatience (%s)",
				in.GatewayQueueMax, in.GatewayRunMax, total, checkPatience)
		}
	})
}

// c11875 / c11757: running_at must honestly record the first instant
// status='running' is observed — never backdated to created_at + queueMax —
// and remain immutable across subsequent polls and running->queued flaps;
// excluded-model rewrites in gatewayView must persist status='failed'.
func TestGatewayTaskRunningAtHonestFirstObserved(t *testing.T) {
	t.Run("queued->running past queueMax stamps honest first observed running_at", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		box := ae.gatewayBox()

		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			Models:  []string{"gateway/free", "cursor/grok-4.7-medium"},
		}); err != nil {
			t.Fatal(err)
		}
		ae.work()
		c := ae.takeOn(box)
		v := ae.startTask(c.ID)
		t0 := ae.clockNow()

		// Task enters running after GatewayQueueMax (e.g. after a poll gap).
		// Server must stamp running_at = resumedAt, never backdating to
		// t0 + GatewayQueueMax and never flagging it stalled immediately.
		gw.mu.Lock()
		gw.tasks[v.ID].Status = "running"
		gw.mu.Unlock()
		resumedAt := t0.Add(GatewayQueueMax + 10*time.Minute)
		ae.setClock(resumedAt)

		polled, err := ae.s.GatewayTask(ae.ctx, ae.admin, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if polled.RunningAt != resumedAt.UnixMilli() {
			t.Fatalf("GatewayTask.RunningAt = %d, want honest first observed %d (not backdated %d)",
				polled.RunningAt, resumedAt.UnixMilli(), t0.Add(GatewayQueueMax).UnixMilli())
		}
		var dbRunningAt int64
		if err := ae.s.db.R.QueryRow(`SELECT running_at FROM gateway_tasks WHERE task_id = ?`, v.ID).Scan(&dbRunningAt); err != nil {
			t.Fatal(err)
		}
		if dbRunningAt != resumedAt.UnixMilli() {
			t.Fatalf("db running_at = %d, want %d", dbRunningAt, resumedAt.UnixMilli())
		}
		// Immediately after entering running, doctor must NOT flag it stalled.
		findings, err := ae.s.doctorGatewayAudits(ae.ctx, ae.admin, resumedAt)
		if err != nil || len(findings) != 0 {
			t.Fatalf("doctor right after first observed running = %+v (%v), want none", findings, err)
		}
		// Once GatewayFreeRunMax elapses from resumedAt, doctor flags it stalled.
		stalledAt := resumedAt.Add(GatewayFreeRunMax + time.Minute)
		ae.setClock(stalledAt)
		if _, err := ae.s.GatewayTask(ae.ctx, ae.admin, c.ID); err != nil {
			t.Fatal(err)
		}
		findings, err = ae.s.doctorGatewayAudits(ae.ctx, ae.admin, stalledAt)
		if err != nil || len(findings) != 1 || !strings.Contains(findings[0].Detail, "stayed running") {
			t.Fatalf("doctor past GatewayFreeRunMax from resumedAt = %+v (%v), want stalled running finding", findings, err)
		}
	})

	t.Run("normal queued->running stamps exact transition time and stays immutable across flaps", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		box := ae.gatewayBox()

		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			Models:  []string{"gateway/audit"},
		}); err != nil {
			t.Fatal(err)
		}
		ae.work()
		c := ae.takeOn(box)
		v := ae.startTask(c.ID)
		t0 := ae.clockNow()

		gw.mu.Lock()
		gw.tasks[v.ID].Status = "running"
		gw.mu.Unlock()
		startedAt := t0.Add(8 * time.Minute)
		ae.setClock(startedAt)

		polled, err := ae.s.GatewayTask(ae.ctx, ae.admin, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if polled.RunningAt != startedAt.UnixMilli() {
			t.Fatalf("normal transition RunningAt = %d, want exact %d", polled.RunningAt, startedAt.UnixMilli())
		}
		// Subsequent poll past created_at + GatewayQueueMax and running->queued flap preserve startedAt.
		gw.mu.Lock()
		gw.tasks[v.ID].Status = "queued"
		gw.mu.Unlock()
		ae.setClock(t0.Add(GatewayQueueMax + 5*time.Minute))
		polled2, err := ae.s.GatewayTask(ae.ctx, ae.admin, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if polled2.RunningAt != startedAt.UnixMilli() {
			t.Fatalf("flapped poll RunningAt = %d, want preserved %d", polled2.RunningAt, startedAt.UnixMilli())
		}
	})

	t.Run("AuditCheck entering running past checkGatewayQueueMax is not backdated", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		box := ae.gatewayBox()

		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			purpose: AuditCheck,
			Models:  []string{"gateway/audit", "cursor/grok-4.7-medium"},
		}); err != nil {
			t.Fatal(err)
		}
		ae.work()
		c := ae.takeOn(box)
		in := agentJobOf(t, c)
		if in.GatewayQueueMax != int64(checkGatewayQueueMax/time.Second) {
			t.Fatalf("AuditCheck GatewayQueueMax = %d, want %d", in.GatewayQueueMax, int64(checkGatewayQueueMax/time.Second))
		}
		v := ae.startTask(c.ID)
		t0 := ae.clockNow()

		gw.mu.Lock()
		gw.tasks[v.ID].Status = "running"
		gw.mu.Unlock()
		resumedAt := t0.Add(checkGatewayQueueMax + 7*time.Minute)
		ae.setClock(resumedAt)

		polled, err := ae.s.GatewayTask(ae.ctx, ae.admin, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if polled.RunningAt != resumedAt.UnixMilli() {
			t.Fatalf("AuditCheck RunningAt = %d, want honest %d (not backdated %d)",
				polled.RunningAt, resumedAt.UnixMilli(), t0.Add(checkGatewayQueueMax).UnixMilli())
		}
	})

	t.Run("a later running or queued poll does not undo cancelling", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		box := ae.gatewayBox()

		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			Models:  []string{"gateway/free"},
		}); err != nil {
			t.Fatal(err)
		}
		ae.work()
		c := ae.takeOn(box)
		v := ae.startTask(c.ID)

		// The gateway can't be told to stop, so the task stays "cancelling".
		gw.mu.Lock()
		gw.cancelErr = errors.New("gateway down")
		gw.mu.Unlock()
		if err := ae.s.CancelGatewayTask(ae.ctx, ae.admin, c.ID); err != nil {
			t.Fatal(err)
		}
		stored := func() string {
			var status string
			if err := ae.s.db.R.QueryRow(`SELECT status FROM gateway_tasks WHERE task_id = ?`, v.ID).Scan(&status); err != nil {
				t.Fatal(err)
			}
			return status
		}
		for _, answer := range []string{"running", "queued"} {
			gw.mu.Lock()
			gw.tasks[v.ID].Status = answer
			gw.mu.Unlock()
			ae.task(c.ID)
			if got := stored(); got != gatewayTaskCancelling {
				t.Fatalf("stored status after a %q poll = %q, want %q", answer, got, gatewayTaskCancelling)
			}
		}
		// A final state still replaces it.
		gw.ends(v.ID, GatewayTaskCancelled, "", "cancelled", nil)
		ae.task(c.ID)
		if got := stored(); got != GatewayTaskCancelled {
			t.Fatalf("stored status after the task ended = %q, want %q", got, GatewayTaskCancelled)
		}
	})

	t.Run("excluded model rewrite persists status failed in gateway_tasks", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		box := ae.gatewayBox()

		if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project:     ae.p.Key,
			Via:         "system",
			purpose:     AuditReview,
			chain:       []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
			authorModel: "claude-opus-5-5",
		}); err != nil {
			t.Fatal(err)
		}
		ae.work()
		c := ae.takeOn(box)
		v := ae.startTask(c.ID)
		gw.ends(v.ID, GatewayTaskSucceeded, "anthropic/claude-sonnet-5-5", "", map[string]any{"summary": "ok", "findings": []any{}})
		polled, err := ae.s.GatewayTask(ae.ctx, ae.admin, c.ID)
		if err != nil || polled.Status != GatewayTaskFailed || polled.ErrorKind != gatewayExcludedModel {
			t.Fatalf("excluded model poll = %+v (%v), want failed/%s", polled, err, gatewayExcludedModel)
		}
		var dbStatus string
		if err := ae.s.db.R.QueryRow(`SELECT status FROM gateway_tasks WHERE task_id = ?`, v.ID).Scan(&dbStatus); err != nil || dbStatus != GatewayTaskFailed {
			t.Fatalf("gateway_tasks.status for excluded model = %q (%v), want %q", dbStatus, err, GatewayTaskFailed)
		}
	})
}

// Audit #5851.2 / #5851.7 / #5878.2 / #5892.3 / #5892.4: verify the gateway
// timeout hierarchy is consistent across every phase:
//   - gatewayAuditTimeout (4h10m outer ceiling) comfortably exceeds
//     (1 + GatewayResends) full cycles of (GatewayAdmitWait +
//     GatewayRunnerUploadTimeout + GatewayQueueMax + GatewayRunMax) plus
//     gatewayTaskSlack (leaving >30m for normal checkout/packing) while staying
//     strictly below reviewAuditWait even with helpersMaxExtra.
//   - GatewayRunnerUploadTimeout exceeds server-side gatewayUploadTimeout.
//   - Both fallback-slot and last-slot AuditCheck queue+run bounds stay
//     strictly below checkPatience (30m). Claim, clone and upload also count
//     against checkPatience, which may end a check before these bounds do.
//   - Every purpose/pool GatewayRunMax + slack fits inside gatewayTaskRunMax.
func TestGatewayTimeoutHierarchyInvariants(t *testing.T) {
	if GatewayRunnerUploadTimeout <= gatewayUploadTimeout {
		t.Fatalf("GatewayRunnerUploadTimeout (%s) must exceed server gatewayUploadTimeout (%s)",
			GatewayRunnerUploadTimeout, gatewayUploadTimeout)
	}
	perAttempt := int((GatewayAdmitWait + GatewayRunnerUploadTimeout + GatewayQueueMax + GatewayRunMax) / time.Second)
	needForResends := (1+GatewayResends)*perAttempt + gatewayTaskSlack
	if gatewayAuditTimeout <= needForResends {
		t.Fatalf("gatewayAuditTimeout = %ds <= %ds needed for 1+%d attempts of (admit %s + upload %s + queue %s + run %s) + slack %ds",
			gatewayAuditTimeout, needForResends, GatewayResends,
			GatewayAdmitWait, GatewayRunnerUploadTimeout, GatewayQueueMax, GatewayRunMax, gatewayTaskSlack)
	}
	if total := gatewayAuditTimeout + helpersMaxExtra; total >= int(reviewAuditWait/time.Second) {
		t.Fatalf("gatewayAuditTimeout + helpersMaxExtra = %ds >= reviewAuditWait %ds", total, int(reviewAuditWait/time.Second))
	}
	if checkGatewayQueueMax+checkGatewayRunMax >= checkPatience {
		t.Fatalf("fallback AuditCheck queue (%s) + run (%s) >= checkPatience (%s)",
			checkGatewayQueueMax, checkGatewayRunMax, checkPatience)
	}
	if checkGatewayLastSlotQueueMax+checkGatewayRunMax >= checkPatience {
		t.Fatalf("last-slot AuditCheck queue (%s) + run (%s) >= checkPatience (%s)",
			checkGatewayLastSlotQueueMax, checkGatewayRunMax, checkPatience)
	}
	for _, capDur := range []time.Duration{GatewayRunMax, GatewayFreeRunMax, GatewayFootprintRunMax, gatewayFootprintFreeRunMax, checkGatewayRunMax} {
		runCap := gatewayTaskRunCap(int64(capDur / time.Second))
		if runCap <= int(capDur/time.Second) || runCap > gatewayTaskRunMax {
			t.Fatalf("gatewayTaskRunCap(%s) = %ds, want (%d, %d]", capDur, runCap, int(capDur/time.Second), gatewayTaskRunMax)
		}
	}
	if gatewayTaskRunMax > gatewayAuditTimeout-gatewayTaskSlack {
		t.Fatalf("gatewayTaskRunMax = %ds > gatewayAuditTimeout-slack (%ds)", gatewayTaskRunMax, gatewayAuditTimeout-gatewayTaskSlack)
	}
	if gatewayTerminalFailedGrace <= GatewayAdmitWait+GatewayRunnerUploadTimeout {
		t.Fatalf("gatewayTerminalFailedGrace (%s) must exceed GatewayAdmitWait (%s) + GatewayRunnerUploadTimeout (%s)",
			gatewayTerminalFailedGrace, GatewayAdmitWait, GatewayRunnerUploadTimeout)
	}
	if gatewayTerminalJoinGrace <= gatewayTerminalPanelGrace {
		t.Fatalf("gatewayTerminalJoinGrace (%s) must exceed gatewayTerminalPanelGrace (%s)",
			gatewayTerminalJoinGrace, gatewayTerminalPanelGrace)
	}
}
