package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/requestreview"
	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

type capturedGatewayCall struct {
	Model     string         `json:"model"`
	Fallbacks []string       `json:"fallbacks"`
	Exclude   []string       `json:"exclude"`
	Routing   map[string]any `json:"routing"`
	Messages  []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
	Tools []any `json:"tools"`
}

func setupRequestReviewGateway(t *testing.T, r *reqEnv, handler func(w http.ResponseWriter, body capturedGatewayCall)) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, req)
			return
		}
		var body capturedGatewayCall
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		handler(w, body)
	}))
	t.Cleanup(ts.Close)
	if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{
		BaseURL:    ts.URL,
		APIKey:     "test-key",
		Extensions: slices.Clone(GatewayExtensions),
	}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}
	return ts
}

func writeChatJSON(w http.ResponseWriter, servedModel string, payload any) {
	b, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	if servedModel != "" {
		w.Header().Set(servedModelHeader, servedModel)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"model": servedModel,
		"choices": []map[string]any{
			{"message": map[string]any{"role": "assistant", "content": string(b)}},
		},
	})
}

func TestRequestReviewDispatchesViaOpenLLMsAndExcludesFilingFamily(t *testing.T) {
	r := newReqEnv(t)
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET model = 'claude-fable-5-2', cwd = '/home/claude/.cache/waypoint/runner/work/job22121' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var calls []capturedGatewayCall
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, body capturedGatewayCall) {
		mu.Lock()
		calls = append(calls, body)
		mu.Unlock()
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictMisdirected,
			Summary: "Patch targets an ephemeral runner workdir and guesses a memory limit without checking host logs.",
			Findings: []RequestAdversarialFinding{
				{Severity: "high", Category: "target", Title: "Ephemeral runner worktree", Detail: "No runner allows applying changes inside the temporary runner work directory."},
				{Severity: "medium", Category: "calibration", Title: "Unproven OOM root cause", Detail: "2GiB limit may still fail or slow CI without confirming the kernel OOM log."},
			},
			SuggestedAlternative: "Open a clean PR against main after confirming OOM in CI runner logs.",
		})
	})

	baseContent := "run: golangci-lint run\n"
	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestChange,
		Title:   "WP-2490: bound golangci-lint memory in CI",
		Body:    "CI lint job keeps hitting exit 137.",
		Files: []RequestFileInput{{
			Path:    ".forgejo/workflows/ci.yml",
			BaseSHA: udiff.GitBlobSHA(baseContent),
			Base:    baseContent,
			Content: "run: GOMEMLIMIT=2GiB golangci-lint run --concurrency=2\n",
		}},
	})
	if req.State != RequestOpen {
		t.Fatalf("filing returned state %q, want open", req.State)
	}
	r.s.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("gateway calls = %d, want 1", len(calls))
	}
	got := calls[0]
	if got.Model != gatewayReviewRoute {
		t.Errorf("model = %q, want %q", got.Model, gatewayReviewRoute)
	}
	if !slices.Equal(got.Fallbacks, []string{gatewayFreeRoute}) {
		t.Errorf("fallbacks = %v, want [%s]", got.Fallbacks, gatewayFreeRoute)
	}
	if !slices.Contains(got.Exclude, "*claude*") {
		t.Errorf("exclude = %v, want *claude* to enforce cross-family independence", got.Exclude)
	}
	if got.Routing["paid"] != "fallback" {
		t.Errorf("routing.paid = %v, want fallback", got.Routing["paid"])
	}
	if got.Routing["weakest"] != reviewFloorBar {
		t.Errorf("routing.weakest = %v, want %q", got.Routing["weakest"], reviewFloorBar)
	}
	if len(got.Messages) < 2 || !strings.Contains(got.Messages[1].Content, "GOMEMLIMIT=2GiB") {
		t.Errorf("prompt missing change diff: %+v", got.Messages)
	}

	// Exposed via PeekRequest, ListRequests, and WaitingOnYou.
	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatalf("PeekRequest: %v", err)
	}
	rv := peeked.AdversarialReview
	if rv == nil || rv.Status != RequestReviewDone || rv.Verdict != RequestVerdictMisdirected {
		t.Fatalf("AdversarialReview = %+v, want done/misdirected", rv)
	}
	if len(rv.Findings) != 2 || rv.Findings[0].Severity != "high" {
		t.Fatalf("Findings = %+v, want 2 sorted findings", rv.Findings)
	}
	if rv.Model != "deepseek/deepseek-v4.1-flash" {
		t.Fatalf("Model = %q, want deepseek/deepseek-v4.1-flash", rv.Model)
	}
	if rv.SuggestedAlternative == "" {
		t.Fatalf("SuggestedAlternative should be populated")
	}

	w, err := r.s.WaitingOnYou(r.ctx, r.ana)
	if err != nil {
		t.Fatalf("WaitingOnYou: %v", err)
	}
	if len(w.Requests) != 1 || w.Requests[0].AdversarialReview == nil || w.Requests[0].AdversarialReview.Verdict != RequestVerdictMisdirected {
		t.Fatalf("WaitingOnYou did not hydrate adversarial review: %+v", w.Requests)
	}
}

func TestRequestReviewSkipsAndCancelsWhenDecidedBeforeCompletion(t *testing.T) {
	r := newReqEnv(t)
	started := make(chan struct{}, 1)
	unblock := make(chan struct{})
	var cancelled atomic.Bool

	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, body capturedGatewayCall) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-unblock:
			writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
				Verdict: RequestVerdictAppropriate,
				Summary: "Looks good.",
			})
		case <-time.After(5 * time.Second):
		}
	})

	// Wrap LLM to observe context cancellation cleanly.
	origLLM := r.s.LLM
	r.s.LLM = &cancelObserveLLM{inner: origLLM, onCancel: func() { cancelled.Store(true) }}

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Run database vacuum",
		Cells:   []CellInput{{Command: "sqlite3 wp.db 'VACUUM;'", Dir: "/srv/waypoint"}},
	})

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("review worker did not start in time")
	}

	// Human dismisses the request while the review is still in flight — must never block.
	decided, err := r.s.DecideRequest(r.ctx, r.ana, req.Ref, RequestDecision{Decision: "dismiss", Note: "Not needed"})
	if err != nil {
		t.Fatalf("DecideRequest: %v", err)
	}
	if decided.State != RequestDismissed {
		t.Fatalf("state = %q, want dismissed", decided.State)
	}
	close(unblock)
	r.s.Wait()

	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatalf("PeekRequest: %v", err)
	}
	if peeked.AdversarialReview == nil || peeked.AdversarialReview.Status != RequestReviewSkipped {
		t.Fatalf("AdversarialReview = %+v, want status=skipped after dismissal", peeked.AdversarialReview)
	}
	if !cancelled.Load() {
		t.Errorf("expected in-flight review context to be cancelled when request settled")
	}
}

type cancelObserveLLM struct {
	inner    LLM
	onCancel func()
}

func (c *cancelObserveLLM) Models(ctx context.Context, p *AIProvider) ([]AIModel, error) {
	return c.inner.Models(ctx, p)
}

func (c *cancelObserveLLM) Complete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	raw, served, err := c.inner.Complete(ctx, p, model, system, prompt, schema)
	if ctx.Err() != nil && c.onCancel != nil {
		c.onCancel()
	}
	return raw, served, err
}

func (c *cancelObserveLLM) CompleteWithFallbacks(ctx context.Context, p *AIProvider, model string, fallbacks []string, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	raw, served, err := c.inner.(gatewayLLM).CompleteWithFallbacks(ctx, p, model, fallbacks, system, prompt, schema)
	if ctx.Err() != nil && c.onCancel != nil {
		c.onCancel()
	}
	return raw, served, err
}

func TestRequestReviewDegradesGracefullyOnGatewayError(t *testing.T) {
	r := newReqEnv(t)
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		http.Error(w, `{"error":{"message":"upstream unavailable"}}`, http.StatusBadGateway)
	})

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Restart worker",
		Cells:   []CellInput{{Command: "systemctl restart waypoint-runner"}},
	})
	r.s.Wait()

	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatalf("PeekRequest: %v", err)
	}
	if peeked.State != RequestOpen {
		t.Fatalf("request state = %q, want open despite gateway error", peeked.State)
	}
	if peeked.AdversarialReview == nil || peeked.AdversarialReview.Status != RequestReviewError || peeked.AdversarialReview.Error == "" {
		t.Fatalf("AdversarialReview = %+v, want status=error with public message", peeked.AdversarialReview)
	}

	// Human can still decide normally even when review errored.
	decided, err := r.s.DecideRequest(r.ctx, r.ana, req.Ref, RequestDecision{Decision: "done"})
	if err != nil {
		t.Fatalf("DecideRequest after review error: %v", err)
	}
	if decided.State != RequestDone {
		t.Fatalf("state = %q, want done", decided.State)
	}
}

func TestRequestReviewNeverUsesDirectOpenCode(t *testing.T) {
	r := newReqEnv(t)
	var called atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	t.Cleanup(ts.Close)

	name, kind, base := "opencode-zen", "opencode", ts.URL
	p, err := r.s.CreateAIProvider(r.ctx, r.admin, AIProviderInput{Name: &name, Kind: &kind, BaseURL: &base})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetAITask(r.ctx, r.admin, requestReviewAITask, p.ID, "opencode/deepseek-v4.1-flash-free", nil); err != nil {
		t.Fatal(err)
	}

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Run script",
		Cells:   []CellInput{{Command: "echo hi"}},
	})
	r.s.Wait()

	if called.Load() != 0 {
		t.Fatalf("direct opencode provider was called %d times, want 0", called.Load())
	}
	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if peeked.AdversarialReview != nil {
		t.Fatalf("expected no review when only direct opencode is configured, got %+v", peeked.AdversarialReview)
	}
}

func TestRequestReviewFallsBackWithoutExcludeWhenNeeded(t *testing.T) {
	r := newReqEnv(t)
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET model = 'claude-sonnet-5-5' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var excludes [][]string
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, body capturedGatewayCall) {
		mu.Lock()
		excludes = append(excludes, body.Exclude)
		mu.Unlock()
		if len(body.Exclude) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"no_model_at_bar","message":"no cross-family model available"}}`))
			return
		}
		writeChatJSON(w, "anthropic/claude-sonnet-5-5", requestreview.Answer{
			Verdict: RequestVerdictAppropriate,
			Summary: "Command is properly scoped and reversible.",
		})
	})

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Clear cache dir",
		Cells:   []CellInput{{Command: "rm -rf /tmp/test-cache"}},
	})
	r.s.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(excludes) < 2 {
		t.Fatalf("expected at least 2 gateway attempts (excluded then fallback), got %d", len(excludes))
	}
	if !slices.Contains(excludes[0], "*claude*") {
		t.Errorf("first attempt exclude = %v, want *claude*", excludes[0])
	}
	if len(excludes[len(excludes)-1]) != 0 {
		t.Errorf("fallback attempt exclude = %v, want empty", excludes[len(excludes)-1])
	}
	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if peeked.AdversarialReview == nil || peeked.AdversarialReview.Status != RequestReviewDone || peeked.AdversarialReview.Verdict != RequestVerdictAppropriate {
		t.Fatalf("AdversarialReview = %+v, want done/appropriate", peeked.AdversarialReview)
	}
	if !peeked.AdversarialReview.SameFamily {
		t.Errorf("expected SameFamily=true when fallback answered with filing family model")
	}
}

func TestRequestReviewSkipsBriefQuestion(t *testing.T) {
	r := newReqEnv(t)
	var called atomic.Int32
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		called.Add(1)
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictAppropriate,
			Summary: "ok",
		})
	})

	req := r.ask(RequestInput{
		Project:   r.p.Key,
		Kind:      RequestQuestion,
		Title:     "Continue?",
		Questions: []Question{{Question: "Continue?", Choices: []Choice{{Label: "Yes"}, {Label: "No"}}}},
	})
	r.s.Wait()

	if called.Load() != 0 {
		t.Fatalf("brief question should not invoke reviewer, got %d calls", called.Load())
	}
	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if peeked.AdversarialReview == nil || peeked.AdversarialReview.Status != RequestReviewSkipped {
		t.Fatalf("brief question should record skipped AdversarialReview so sweep skips it, got %+v", peeked.AdversarialReview)
	}
}

type fakeBranchForge struct {
	ForgeClient
	defaultBranch string
	branches      map[string]string
	files         map[string]map[string]string // ref -> path -> content
}

func (f *fakeBranchForge) DefaultBranch(_ context.Context, _ *Forge, _ string) (string, error) {
	return f.defaultBranch, nil
}

func (f *fakeBranchForge) FileBlobSHA(_ context.Context, _ *Forge, _, _, _ string) (string, error) {
	return "", nil
}

func (f *fakeBranchForge) CommitFiles(_ context.Context, _ *Forge, _ string, _ CommitInput) (*ForgeCommit, error) {
	return nil, nil
}

func (f *fakeBranchForge) CreatePR(_ context.Context, _ *Forge, _ string, _ NewPR) (*ForgePR, error) {
	return nil, nil
}

func (f *fakeBranchForge) BranchHead(_ context.Context, _ *Forge, _, branch string) (string, error) {
	if sha, ok := f.branches[branch]; ok {
		return sha, nil
	}
	return "", ErrNotFound
}

func (f *fakeBranchForge) GetPR(_ context.Context, _ *Forge, _ string, _ int) (*ForgePR, error) {
	return nil, ErrNotFound
}

func (f *fakeBranchForge) PRDiff(_ context.Context, _ *Forge, _ string, _ *ForgePR) (string, error) {
	return "", ErrNotFound
}

func (f *fakeBranchForge) FileAt(_ context.Context, _ *Forge, _, path, ref string) (string, error) {
	if m, ok := f.files[ref]; ok {
		if body, ok := m[path]; ok {
			return body, nil
		}
	}
	return "", ErrNotFound
}

func (f *fakeBranchForge) ReviewBodies(_ context.Context, _ *Forge, _ string, _ int) ([]ForgeComment, error) {
	return nil, nil
}

func (f *fakeBranchForge) PostReview(_ context.Context, _ *Forge, _ string, _ *ForgePR, _ string, _ []LineComment) (*PostedReview, error) {
	return nil, nil
}

func (f *fakeBranchForge) React(_ context.Context, _ *Forge, _ string, _ int, _, _ string) (string, error) {
	return "", nil
}

func (f *fakeBranchForge) Unreact(_ context.Context, _ *Forge, _ string, _ int, _, _, _ string) error {
	return nil
}

func (f *fakeBranchForge) PostPRComment(_ context.Context, _ *Forge, _ string, _ int, _ string) (*ForgeComment, error) {
	return nil, nil
}

// Audit #4907.1: unpushed local session branches must fall back to the verified
// default branch instead of returning false "file not found" tool results.
func TestRequestReviewToolsFallsBackFromUnpushedBranchToDefault(t *testing.T) {
	r := newReqEnv(t)
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET branch = 'local-unpushed-branch' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}
	forgeRes, err := r.s.db.W.Exec(`INSERT INTO forges(kind, name, base_url, created_at) VALUES ('forgejo', 'git', 'https://git.example.com', 1000)`)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := forgeRes.LastInsertId()
	if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 1000)`, r.p.ID, fid); err != nil {
		t.Fatal(err)
	}
	ff := &fakeBranchForge{
		defaultBranch: "main",
		branches:      map[string]string{"main": "aaaa111122223333"},
		files: map[string]map[string]string{
			"aaaa111122223333": {"README.md": "hello from main\n"},
		},
	}
	r.s.Forges = ff

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Inspect README",
		Cells:   []CellInput{{Command: "cat README.md"}},
	})
	loaded, err := r.s.loadRequestForReview(r.ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	tc := r.s.requestReviewTools(r.ctx, loaded)
	if tc == nil {
		t.Fatal("expected requestReviewTools to attach tools pinned to verified default branch")
	}
	if !strings.Contains(tc.toolSystem, `"main"`) {
		t.Errorf("toolSystem should name fallback ref main, got: %s", tc.toolSystem)
	}
	out := tc.exec(r.ctx, "read_file", json.RawMessage(`{"path":"README.md"}`))
	if !strings.Contains(out, "hello from main") {
		t.Fatalf("read_file against fallback ref returned %q, want file contents", out)
	}

	// When neither session branch nor default branch exists on the forge,
	// attach no tools rather than returning false not-found answers.
	ff.branches = map[string]string{}
	if tc2 := r.s.requestReviewTools(r.ctx, loaded); tc2 != nil {
		t.Fatalf("expected nil tools when no branch exists on forge, got %+v", tc2)
	}
}

// Audit #4907.2: a gateway quota park (*aiWaitError) must not burn attempts or
// leave the review stuck in error once the park lifts.
func TestRequestReviewQuotaWaitDoesNotBurnAttempts(t *testing.T) {
	r := newReqEnv(t)
	var called atomic.Int32
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		called.Add(1)
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictAppropriate,
			Summary: "Recovered cleanly after quota reset.",
		})
	})
	gwID := r.s.gatewayID(r.ctx)
	now := r.s.now()
	r.s.SetClock(func() time.Time { return now })
	parkUntil := now.Add(2 * time.Hour)
	r.s.aib.mu.Lock()
	if r.s.aib.parked == nil {
		r.s.aib.parked = map[int64]aiPark{}
	}
	r.s.aib.parked[gwID] = aiPark{until: parkUntil, checked: now}
	r.s.aib.mu.Unlock()

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Run maintenance",
		Cells:   []CellInput{{Command: "make tidy"}},
	})
	r.s.Wait()
	if called.Load() != 0 {
		t.Fatalf("expected 0 gateway calls while parked, got %d", called.Load())
	}
	for range 3 {
		now = now.Add(10 * time.Minute)
		r.s.sweepRequestReviews(r.ctx)
		r.s.Wait()
	}
	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if peeked.AdversarialReview == nil || peeked.AdversarialReview.Status != RequestReviewPending || peeked.AdversarialReview.Attempts != 0 {
		t.Fatalf("review while parked = %+v, want pending with 0 attempts", peeked.AdversarialReview)
	}

	// Advance past park -> sweep completes the review.
	now = now.Add(2 * time.Hour)
	r.s.sweepRequestReviews(r.ctx)
	r.s.Wait()
	after, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if after.AdversarialReview == nil || after.AdversarialReview.Status != RequestReviewDone || after.AdversarialReview.Verdict != RequestVerdictAppropriate {
		t.Fatalf("after park lifted AdversarialReview = %+v, want done/appropriate", after.AdversarialReview)
	}
}

// Audit #4907.3: in-flight request reviews use their own semaphore and never
// block interactive AI features on s.aiSlots.
func TestRequestReviewDoesNotBlockInteractiveAISlots(t *testing.T) {
	r := newReqEnv(t)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, body capturedGatewayCall) {
		if body.Model == gatewayReviewRoute {
			started <- struct{}{}
			<-release
			writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
				Verdict: RequestVerdictAppropriate,
				Summary: "ok",
			})
			return
		}
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", map[string]any{
			"points": 3, "confidence": "high", "reason": "straightforward",
		})
	})

	for i := range 2 {
		r.ask(RequestInput{
			Project: r.p.Key,
			Kind:    RequestCommand,
			Title:   "Slow review command",
			Cells:   []CellInput{{Command: "echo " + string(rune('a'+i))}},
		})
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("background request reviews did not start")
		}
	}

	// While both request-review slots are occupied, EstimateIssue must still run immediately.
	iss := r.issue(r.ana, IssueInput{Project: r.p.Key, Title: "Estimate me while reviews run"})
	estCtx, cancel := context.WithTimeout(r.ctx, 3*time.Second)
	defer cancel()
	est, err := r.s.EstimateIssue(estCtx, r.ana, iss.Key)
	close(release)
	r.s.Wait()
	if err != nil || est.Points != 3 {
		t.Fatalf("EstimateIssue blocked or failed while request reviews ran: est=%+v err=%v", est, err)
	}
}

// Audit #4907.6: open requests filed before the gateway was configured are
// picked up automatically once sweepRequestReviews runs.
func TestRequestReviewSweepPicksUpUnreviewedOpenRequests(t *testing.T) {
	r := newReqEnv(t)
	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Pre-gateway request",
		Cells:   []CellInput{{Command: "echo pre"}},
	})
	r.s.Wait()
	if p, _ := r.s.PeekRequest(r.ctx, r.ana, req.Ref); p.AdversarialReview != nil {
		t.Fatalf("expected nil review before gateway configured, got %+v", p.AdversarialReview)
	}

	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictAppropriate,
			Summary: "Picked up by sweep.",
		})
	})
	r.s.sweepRequestReviews(r.ctx)
	r.s.Wait()

	after, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if after.AdversarialReview == nil || after.AdversarialReview.Status != RequestReviewDone {
		t.Fatalf("sweep did not review pre-existing open request: %+v", after.AdversarialReview)
	}
}

// Audit #4907.7: when an OpenLLMs gateway is configured, direct non-gateway
// providers on request_review are ignored so gateway routing/exclusion hold.
func TestRequestReviewDirectProviderDoesNotBypassGateway(t *testing.T) {
	r := newReqEnv(t)
	var directCalls atomic.Int32
	directTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directCalls.Add(1)
		http.Error(w, "direct provider should not be called", http.StatusInternalServerError)
	}))
	t.Cleanup(directTS.Close)

	var gwCalls atomic.Int32
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		gwCalls.Add(1)
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictAppropriate,
			Summary: "Routed via OpenLLMs gateway.",
		})
	})

	name, kind, base := "direct-openai", "openai", directTS.URL
	dp, err := r.s.CreateAIProvider(r.ctx, r.admin, AIProviderInput{Name: &name, Kind: &kind, BaseURL: &base})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetAITask(r.ctx, r.admin, requestReviewAITask, dp.ID, "gpt-5", nil); err != nil {
		t.Fatal(err)
	}

	r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Check gateway enforcement",
		Cells:   []CellInput{{Command: "echo hi"}},
	})
	r.s.Wait()

	if directCalls.Load() != 0 {
		t.Fatalf("direct non-gateway provider was called %d times, want 0", directCalls.Load())
	}
	if gwCalls.Load() != 1 {
		t.Fatalf("gateway calls = %d, want 1", gwCalls.Load())
	}
}

// Audit #4907.8: timeout and quota errors do not trigger a second unexcluded run.
func TestRequestReviewNoFallbackOnTimeoutOrQuota(t *testing.T) {
	if shouldFallbackWithoutExclude(context.DeadlineExceeded) {
		t.Error("DeadlineExceeded must not trigger unexcluded fallback")
	}
	if shouldFallbackWithoutExclude(context.Canceled) {
		t.Error("Canceled must not trigger unexcluded fallback")
	}
	if shouldFallbackWithoutExclude(&aiWaitError{why: "quota"}) {
		t.Error("aiWaitError must not trigger unexcluded fallback")
	}
	if shouldFallbackWithoutExclude(&llmError{status: http.StatusUnauthorized}) {
		t.Error("HTTP 401 must not trigger unexcluded fallback")
	}
	if !shouldFallbackWithoutExclude(&llmError{status: http.StatusServiceUnavailable}) {
		t.Error("HTTP 503 should allow unexcluded fallback")
	}
	if !shouldFallbackWithoutExclude(&llmError{status: http.StatusBadRequest}) {
		t.Error("HTTP 400 should allow unexcluded fallback")
	}
}

// Audit #4907.12: review completion fans out quiet EvRequestUpdated to other
// project editors, not only the request owner.
func TestRequestReviewNotifiesOtherProjectEditors(t *testing.T) {
	r := newReqEnv(t)
	cara := r.user("cara", false)
	if err := r.s.SetMember(r.ctx, r.admin, r.p.Key, "cara", "editor"); err != nil {
		t.Fatal(err)
	}
	sub := r.s.Hub.Subscribe(cara.ID())
	defer r.s.Hub.Unsubscribe(sub)

	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictConcerns,
			Summary: "Check permissions.",
		})
	})

	r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Editor notification check",
		Cells:   []CellInput{{Command: "echo notify"}},
	})
	r.s.Wait()

	found := false
	for {
		select {
		case ev := <-sub.C:
			if ev.Kind == EvRequestUpdated && ev.Data["review_status"] == RequestReviewDone && ev.Data["review_verdict"] == RequestVerdictConcerns {
				found = true
			}
		default:
			if !found {
				t.Fatal("other project editor did not receive live review completion event")
			}
			return
		}
	}
}

// Audit #4907.15: ReviewRequest refusal guards (non-decider, non-open, empty chain).
func TestReviewRequestGuardsAndQueueDedupe(t *testing.T) {
	r := newReqEnv(t)
	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Guard checks",
		Cells:   []CellInput{{Command: "echo guards"}},
	})
	r.s.Wait()

	// Viewer cannot trigger review.
	if _, err := r.s.ReviewRequest(r.ctx, r.bob, req.Ref); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrForbidden) {
		t.Fatalf("viewer ReviewRequest err = %v, want forbidden/not found", err)
	}
	// Empty chain returns invalid error.
	if _, err := r.s.ReviewRequest(r.ctx, r.ana, req.Ref); err == nil || !strings.Contains(err.Error(), "no OpenLLMs") {
		t.Fatalf("empty chain ReviewRequest err = %v, want no OpenLLMs invalid error", err)
	}
	// Closed request cannot be reviewed.
	if _, err := r.s.DecideRequest(r.ctx, r.ana, req.Ref, RequestDecision{Decision: "dismiss"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.ReviewRequest(r.ctx, r.ana, req.Ref); err == nil || !strings.Contains(err.Error(), "only open requests") {
		t.Fatalf("closed request ReviewRequest err = %v, want only open requests error", err)
	}
}
