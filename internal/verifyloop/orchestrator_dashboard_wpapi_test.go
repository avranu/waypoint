package verifyloop

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type stubAdapter struct {
	name          string
	items         []DiscoveredItem
	stage0Fn      func(ctx context.Context, item DiscoveredItem) (Stage0Result, error)
	stages        []StageSpec
	checkDetFn    func(ctx context.Context, item *ItemRecord, round int) (DeterministicCheckResult, error)
	buildPromptFn func(stage StageSpec, item *ItemRecord, state *LoopState) (string, error)
	validateFn    func(stage StageSpec, item *ItemRecord, env *StageEnvelope) (StageDecision, error)
	outerPassFn   func(ctx context.Context, state *LoopState, cfg *Config, outerIter int) (OuterPassResult, error)
	reportsWrote  int
}

func (a *stubAdapter) Name() string { return firstNonEmpty(a.name, "stub") }
func (a *stubAdapter) DiscoverItems(_ context.Context) ([]DiscoveredItem, error) {
	return a.items, nil
}
func (a *stubAdapter) CollectStage0(ctx context.Context, item DiscoveredItem) (Stage0Result, error) {
	if a.stage0Fn != nil {
		return a.stage0Fn(ctx, item)
	}
	return Stage0Result{
		Raw:  json.RawMessage(`{"item":"` + item.ID + `"}`),
		Info: Stage0Info{CollectedAt: time.Now().UTC()},
	}, nil
}
func (a *stubAdapter) Stages(_ *ItemRecord) []StageSpec { return a.stages }
func (a *stubAdapter) CheckDeterministic(ctx context.Context, item *ItemRecord, round int) (DeterministicCheckResult, error) {
	if a.checkDetFn != nil {
		return a.checkDetFn(ctx, item, round)
	}
	return DeterministicCheckResult{Passed: true, Summary: "ok"}, nil
}
func (a *stubAdapter) BuildPrompt(stage StageSpec, item *ItemRecord, state *LoopState) (string, error) {
	if a.buildPromptFn != nil {
		return a.buildPromptFn(stage, item, state)
	}
	return "Prompt for " + stage.ID + " on " + item.ID, nil
}
func (a *stubAdapter) ValidateStage(stage StageSpec, item *ItemRecord, env *StageEnvelope) (StageDecision, error) {
	if a.validateFn != nil {
		return a.validateFn(stage, item, env)
	}
	return StageDecision{NextStatus: "done", Done: true}, nil
}
func (a *stubAdapter) WriteReports(_ string, _ *LoopState) error {
	a.reportsWrote++
	return nil
}
func (a *stubAdapter) OuterPass(ctx context.Context, state *LoopState, cfg *Config, outerIter int) (OuterPassResult, error) {
	if a.outerPassFn != nil {
		return a.outerPassFn(ctx, state, cfg, outerIter)
	}
	return OuterPassResult{}, nil
}

func TestOrchestratorMaxRoundsCeiling(t *testing.T) {
	cfg := DefaultConfig("test", t.TempDir())
	cfg.MaxRounds = HardMaxRounds + 1
	if _, err := RunVerifyLoop(context.Background(), RunOptions{
		Config:  cfg,
		Adapter: &stubAdapter{},
	}); err == nil || !strings.Contains(err.Error(), "exceeds hard maximum") {
		t.Fatalf("expected fail-fast error for MaxRounds > 150, got %v", err)
	}
}

func TestOrchestratorPausedRoleContinuesToOtherRoles(t *testing.T) {
	// c13360: pausing roleA on stageA must `continue` (not `break`) so stageB (roleB) still runs!
	stateDir := t.TempDir()
	var executed []string
	adapter := &stubAdapter{
		name: "pause-test",
		items: []DiscoveredItem{
			{ID: "item-1", Title: "First"},
			{ID: "item-2", Title: "Second"},
		},
		stages: []StageSpec{
			{ID: "stageA", Kind: StageKindLLM, ModelRole: "roleA"},
			{ID: "stageB", Kind: StageKindLLM, ModelRole: "roleB"},
		},
		validateFn: func(stage StageSpec, _ *ItemRecord, env *StageEnvelope) (StageDecision, error) {
			if stage.ID == "stageA" && env == nil {
				return StageDecision{NextStatus: StatusDeferred, PauseModelRoleOnLimit: true}, nil
			}
			return StageDecision{NextStatus: "done", FinalVerdict: "PASS", Done: true}, nil
		},
	}

	cfg := DefaultConfig("pause-test", stateDir)
	cfg.Models["roleA"] = ModelSpec{Model: "opencode/free-a"}
	cfg.Models["roleB"] = ModelSpec{Model: "basalt-eshu/qwen4"}

	res, err := RunVerifyLoop(context.Background(), RunOptions{
		Config:  cfg,
		Adapter: adapter,
		StageRunner: func(_ context.Context, opts StageRunOptions) StageResult {
			executed = append(executed, opts.ItemID+":"+opts.StageID)
			if opts.StageID == "stageA" {
				return StageResult{OK: false, RateLimited: true, RateLimitMatch: "quota exceeded", Error: "quota exceeded"}
			}
			return StageResult{
				OK: true,
				Envelope: &StageEnvelope{
					Final:      true,
					Verdict:    "PASS",
					Confidence: ConfidenceHigh,
					Summary:    "Independent roleB stage succeeded cleanly.",
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("RunVerifyLoop: %v", err)
	}
	// item-1 runs stageA (pauses roleA) AND stageB (roleB); item-2 skips stageA and STILL runs stageB!
	want := []string{"item-1:stageA", "item-1:stageB", "item-2:stageB"}
	if strings.Join(executed, ",") != strings.Join(want, ",") {
		t.Fatalf("expected execution order %v, got %v", want, executed)
	}
	if res.State.Items["item-1"].Status != "done" || res.State.Items["item-2"].Status != "done" {
		t.Fatalf("expected both items completed via stageB, got %s and %s",
			res.State.Items["item-1"].Status, res.State.Items["item-2"].Status)
	}
}

func TestOrchestratorStopAndRethinkAndRubricInjection(t *testing.T) {
	stateDir := t.TempDir()
	rubricPath := filepath.Join(stateDir, "rubric-extensions.md")
	if err := os.WriteFile(rubricPath, []byte("- Always verify edge cases.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var seenPrompts []string
	detCalls := 0
	adapter := &stubAdapter{
		name:  "rethink-test",
		items: []DiscoveredItem{{ID: "item-1", Title: "Flaky fix"}},
		stages: []StageSpec{
			{ID: "gate", Kind: StageKindCommand},
			{ID: "fix", Kind: StageKindLLM, ModelRole: "investigator"},
		},
		checkDetFn: func(_ context.Context, _ *ItemRecord, round int) (DeterministicCheckResult, error) {
			detCalls++
			if round < 3 {
				return DeterministicCheckResult{Passed: false, DiffHash: "same-failure-hash", Error: "test failed identically"}, nil
			}
			return DeterministicCheckResult{Passed: true, Summary: "all tests green"}, nil
		},
		validateFn: func(stage StageSpec, _ *ItemRecord, env *StageEnvelope) (StageDecision, error) {
			if stage.ID == "gate" {
				if env != nil && env.Verdict == "PASS" {
					return StageDecision{NextStatus: "done", FinalVerdict: "PASS", Done: true}, nil
				}
				return StageDecision{NextStatus: StatusPending}, nil
			}
			return StageDecision{NextStatus: StatusPending, ContinueNextRound: true}, nil
		},
	}

	cfg := DefaultConfig("rethink-test", stateDir)
	cfg.RubricExtensionsFile = rubricPath
	cfg.MaxRounds = 5

	res, err := RunVerifyLoop(context.Background(), RunOptions{
		Config:  cfg,
		Adapter: adapter,
		StageRunner: func(_ context.Context, opts StageRunOptions) StageResult {
			seenPrompts = append(seenPrompts, opts.Prompt)
			return StageResult{
				OK: true,
				Envelope: &StageEnvelope{
					Final:      true,
					Verdict:    "FIXED",
					Confidence: ConfidenceHigh,
					Summary:    "Attempted fix for deterministic gate.",
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("RunVerifyLoop: %v", err)
	}
	if detCalls != 3 || len(seenPrompts) != 2 {
		t.Fatalf("expected 3 gate checks and 2 fix prompts, got detCalls=%d prompts=%d", detCalls, len(seenPrompts))
	}
	if !strings.Contains(seenPrompts[0], "Always verify edge cases.") {
		t.Fatalf("expected rubric-extensions.md injected into prompt 0: %s", seenPrompts[0])
	}
	if strings.Contains(seenPrompts[0], "STOP & RETHINK") {
		t.Fatalf("did not expect STOP & RETHINK on first failure: %s", seenPrompts[0])
	}
	if !strings.Contains(seenPrompts[1], "STOP & RETHINK (REPEAT FAILURE DETECTED)") {
		t.Fatalf("expected STOP & RETHINK injected on second identical failure: %s", seenPrompts[1])
	}
	if res.State.Items["item-1"].Status != "done" {
		t.Fatalf("expected item-1 done, got %q", res.State.Items["item-1"].Status)
	}
}

func TestOrchestratorContextCancellationAndReadOnlyVerify(t *testing.T) {
	// 1. Context cancellation at stage/item boundary (7680.3).
	stateDir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	adapter := &stubAdapter{
		name: "cancel-loop",
		items: []DiscoveredItem{
			{ID: "item-1"},
			{ID: "item-2"},
		},
		stages: []StageSpec{{ID: "s1", Kind: StageKindLLM, ModelRole: "investigator"}},
	}
	calls := 0
	_, err := RunVerifyLoop(ctx, RunOptions{
		Config:  DefaultConfig("cancel-loop", stateDir),
		Adapter: adapter,
		StageRunner: func(_ context.Context, _ StageRunOptions) StageResult {
			calls++
			cancel()
			return StageResult{OK: false, Transient: true, Error: "canceled"}
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected loop to stop after 1 stage on cancel, got %d calls", calls)
	}
	persisted, loadErr := LoadState(stateDir, "cancel-loop")
	if loadErr != nil || persisted.Status != LoopStatusCanceled {
		t.Fatalf("expected persisted status=canceled, got %+v err=%v", persisted, loadErr)
	}

	// 2. --read-only 0-diff verification hook fails closed when repo becomes dirty.
	repoDir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "test@example.invalid"},
		{"config", "user.name", "Test"},
	} {
		if out, gitErr := exec.Command("git", append([]string{"-C", repoDir}, args...)...).CombinedOutput(); gitErr != nil {
			t.Fatalf("git %v: %v (%s)", args, gitErr, string(out))
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("clean\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, gitErr := exec.Command("git", "-C", repoDir, "add", "a.txt").CombinedOutput(); gitErr != nil {
		t.Fatalf("git add: %v (%s)", gitErr, string(out))
	}
	if out, gitErr := exec.Command("git", "-C", repoDir, "commit", "-q", "-m", "init").CombinedOutput(); gitErr != nil {
		t.Fatalf("git commit: %v (%s)", gitErr, string(out))
	}

	if err := VerifyRepoClean(context.Background(), repoDir); err != nil {
		t.Fatalf("expected clean repo to pass VerifyRepoClean, got %v", err)
	}

	roCfg := DefaultConfig("ro-test", t.TempDir())
	roCfg.ReadOnly = true
	roCfg.RepoDir = repoDir
	_, roErr := RunVerifyLoop(context.Background(), RunOptions{
		Config:  roCfg,
		Adapter: &stubAdapter{name: "ro-test", items: []DiscoveredItem{{ID: "i1"}}, stages: []StageSpec{{ID: "s1", Kind: StageKindLLM, ModelRole: "investigator"}}},
		StageRunner: func(_ context.Context, _ StageRunOptions) StageResult {
			// Simulate a rogue edit during a --read-only run.
			if wErr := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("mutated\n"), 0o644); wErr != nil {
				t.Errorf("write rogue edit: %v", wErr)
			}
			return StageResult{OK: true, Envelope: &StageEnvelope{Final: true, Verdict: "PASS", Confidence: ConfidenceHigh, Summary: "Mutated repo illegally."}}
		},
	})
	if roErr == nil || !strings.Contains(roErr.Error(), "read-only invariant violated") {
		t.Fatalf("expected read-only invariant error on dirty repo, got %v", roErr)
	}
}

func TestDashboardXSSEscapingAndReadOnlyLoopback(t *testing.T) {
	stateDir := t.TempDir()
	xss := `<script>alert("xss")</script>`
	st := NewInitialState(xss)
	st.Order = []string{"id-1"}
	st.Items["id-1"] = &ItemRecord{
		ID:          "id-1",
		Title:       xss,
		Status:      "pending",
		FinalReason: `"><img src=x onerror=alert(1)>`,
		Stages: map[string]StageResult{
			"stage1": {OK: true, Envelope: &StageEnvelope{Final: true, Verdict: "PASS", Confidence: ConfidenceHigh, Summary: xss}},
		},
		UpdatedAt: time.Now().UTC(),
	}
	if err := SaveStateAtomic(stateDir, st); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv, err := StartDashboardServer(ctx, DashboardOptions{
		StateDir:    stateDir,
		AdapterName: xss,
		Host:        "127.0.0.1",
		Port:        0,
	})
	if err != nil {
		t.Fatalf("StartDashboardServer: %v", err)
	}
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer shutCancel()
		if closeErr := srv.Close(shutCtx); closeErr != nil {
			t.Errorf("dashboard Close: %v", closeErr)
		}
	}()

	if !strings.HasPrefix(srv.Addr(), "127.0.0.1:") {
		t.Fatalf("expected loopback bind address, got %s", srv.Addr())
	}

	// HTML response must auto-escape script tags.
	resp, err := http.Get("http://" + srv.Addr() + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status=%d err=%v", resp.StatusCode, err)
	}
	html := string(body)
	if strings.Contains(html, "<script>") || strings.Contains(html, "<img src=x") {
		t.Fatalf("raw unescaped XSS payload found in dashboard HTML:\n%s", html)
	}
	if !strings.Contains(html, "&lt;script&gt;") {
		t.Fatalf("expected escaped script tag in HTML:\n%s", html)
	}

	// /api/status returns typed JSON.
	apiResp, err := http.Get("http://" + srv.Addr() + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status: %v", err)
	}
	var payload DashboardStatusPayload
	decErr := json.NewDecoder(apiResp.Body).Decode(&payload)
	apiResp.Body.Close()
	if decErr != nil || apiResp.StatusCode != http.StatusOK || payload.Summary.Total != 1 {
		t.Fatalf("unexpected /api/status response: status=%d err=%v payload=%+v", apiResp.StatusCode, decErr, payload)
	}

	// Read-only enforcement: POST returns 405.
	postResp, err := http.Post("http://"+srv.Addr()+"/", "text/plain", strings.NewReader("nope"))
	if err != nil {
		t.Fatalf("POST /: %v", err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for POST, got %d", postResp.StatusCode)
	}
}

func TestWPClientRedirectHardeningAndIntegerIDs(t *testing.T) {
	// 1. Cross-host redirect strips Authorization header (c13241).
	var targetAuth string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		if _, wErr := w.Write([]byte(`{"requests":[{"id":1000000,"code":"R-1000000","ref":"WP:R-1000000","title":"Big ID"}],"total":1}`)); wErr != nil {
			t.Errorf("write response: %v", wErr)
		}
	}))
	defer targetSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/api/v1/requests", http.StatusFound)
	}))
	defer originSrv.Close()

	client, err := NewWPClient(WPConfig{
		Server: originSrv.URL,
		Token:  "test-tok",
	}, nil)
	if err != nil {
		t.Fatalf("NewWPClient: %v", err)
	}
	reqs, err := client.ListRequests(context.Background(), "open")
	if err != nil {
		t.Fatalf("ListRequests across redirect: %v", err)
	}
	if targetAuth != "" {
		t.Fatalf("expected Authorization header stripped on cross-host redirect, got %q", targetAuth)
	}
	if len(reqs) != 1 || reqs[0].IDString() != "1000000" {
		t.Fatalf("expected exact base-10 integer ID 1000000 (zero float64 scientific notation), got %+v", reqs)
	}

	// 2. HTTPS -> HTTP downgrade redirect is refused (c13241).
	plainTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer plainTarget.Close()

	tlsOrigin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plainTarget.URL+"/downgraded", http.StatusFound)
	}))
	defer tlsOrigin.Close()

	tlsClient, err := NewWPClient(WPConfig{
		Server: tlsOrigin.URL,
		Token:  "test-tok",
	}, tlsOrigin.Client().Transport)
	if err != nil {
		t.Fatalf("NewWPClient TLS: %v", err)
	}
	if err := tlsClient.DoJSON(context.Background(), http.MethodGet, "/api/requests", nil, nil); err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Fatalf("expected HTTPS->HTTP redirect downgrade refusal, got %v", err)
	}
}

func TestOrchestratorNestedOuterPassRequeue(t *testing.T) {
	stateDir := t.TempDir()
	var seenPrompts []string
	outerCalls := 0

	adapter := &stubAdapter{
		name:  "outer-test",
		items: []DiscoveredItem{{ID: "item-1", Title: "Needs second outer pass"}},
		stages: []StageSpec{
			{
				ID:        "audit",
				Kind:      StageKindLLM,
				ModelRole: "investigator",
				ShouldRun: func(rec *ItemRecord, _ *Config) bool {
					return rec.Status == StatusPending
				},
			},
		},
		validateFn: func(_ StageSpec, _ *ItemRecord, _ *StageEnvelope) (StageDecision, error) {
			return StageDecision{NextStatus: "done", FinalVerdict: "PASS", Done: true}, nil
		},
		outerPassFn: func(_ context.Context, _ *LoopState, cfg *Config, outerIter int) (OuterPassResult, error) {
			outerCalls++
			if outerIter == 1 {
				if err := os.WriteFile(cfg.RubricExtensionsFile, []byte("- Senior rubric rule #2\n"), 0o644); err != nil {
					return OuterPassResult{}, err
				}
				return OuterPassResult{
					Incremented:   true,
					UpdatedRubric: true,
					ContinueLoop:  true,
					RequeuedIDs:   []string{"item-1"},
				}, nil
			}
			return OuterPassResult{ContinueLoop: false}, nil
		},
	}

	cfg := DefaultConfig("outer-test", stateDir)
	cfg.MaxOuterPasses = 3
	res, err := RunVerifyLoop(context.Background(), RunOptions{
		Config:  cfg,
		Adapter: adapter,
		StageRunner: func(_ context.Context, opts StageRunOptions) StageResult {
			seenPrompts = append(seenPrompts, opts.Prompt)
			return StageResult{
				OK: true,
				Envelope: &StageEnvelope{
					Final:      true,
					Verdict:    "PASS",
					Confidence: ConfidenceHigh,
					Summary:    "Outer pass stage completed cleanly.",
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("RunVerifyLoop nested outer pass: %v", err)
	}
	if outerCalls != 2 || res.State.OuterPass != 1 {
		t.Fatalf("expected 2 outerPass calls and state.OuterPass=1, got calls=%d outerPass=%d", outerCalls, res.State.OuterPass)
	}
	if len(seenPrompts) != 2 {
		t.Fatalf("expected item-1 audited twice across outer passes, got %d prompts", len(seenPrompts))
	}
	if !strings.Contains(seenPrompts[1], "Senior rubric rule #2") {
		t.Fatalf("expected updated rubric-extensions.md in second outer pass prompt: %s", seenPrompts[1])
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWPClientMultiHopSubdomainRedirectAndDowngrade(t *testing.T) {
	// 1. Multi-hop subdomain redirect: https://example.com -> https://sub.example.com/hop1 -> https://sub.example.com/hop2.
	//    Authorization and Cookie MUST be stripped on BOTH hop1 AND hop2.
	var seenAuth []string
	var seenCookie []string
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		seenAuth = append(seenAuth, req.URL.String()+"|"+req.Header.Get("Authorization"))
		seenCookie = append(seenCookie, req.URL.String()+"|"+req.Header.Get("Cookie"))
		switch req.URL.String() {
		case "https://example.com/api/v1/requests":
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://sub.example.com/hop1"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		case "https://sub.example.com/hop1":
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://sub.example.com/hop2"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		case "https://sub.example.com/hop2":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"requests":[]}`)),
				Request:    req,
			}, nil
		default:
			t.Fatalf("unexpected URL %s", req.URL.String())
			return nil, nil
		}
	})

	client, err := NewWPClient(WPConfig{Server: "https://example.com", Token: "test-tok"}, tr)
	if err != nil {
		t.Fatalf("NewWPClient: %v", err)
	}
	if _, err := client.ListRequests(context.Background(), ""); err != nil {
		t.Fatalf("ListRequests multi-hop: %v", err)
	}
	if len(seenAuth) != 3 {
		t.Fatalf("expected 3 hops, got %v", seenAuth)
	}
	if !strings.HasSuffix(seenAuth[0], "|Bearer test-tok") {
		t.Fatalf("expected initial hop to carry auth, got %q", seenAuth[0])
	}
	if !strings.HasSuffix(seenAuth[1], "|") || !strings.HasSuffix(seenAuth[2], "|") {
		t.Fatalf("expected Authorization stripped on BOTH subdomain redirect hops, got %v", seenAuth)
	}
	if !strings.HasSuffix(seenCookie[1], "|") || !strings.HasSuffix(seenCookie[2], "|") {
		t.Fatalf("expected Cookie stripped on BOTH subdomain redirect hops, got %v", seenCookie)
	}

	// 2. Multi-hop HTTPS downgrade (http -> https -> http) is refused.
	downgradeTr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "http://example.com/api/requests":
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://example.com/secure"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		case "https://example.com/secure":
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"http://example.com/downgraded"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		default:
			t.Fatalf("should have refused downgrade before reaching %s", req.URL.String())
			return nil, nil
		}
	})
	downClient, err := NewWPClient(WPConfig{Server: "http://example.com", Token: "test-tok"}, downgradeTr)
	if err != nil {
		t.Fatalf("NewWPClient downgrade: %v", err)
	}
	if err := downClient.DoJSON(context.Background(), http.MethodGet, "/api/requests", nil, nil); err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Fatalf("expected HTTPS downgrade refusal across multi-hop chain, got %v", err)
	}

	// 3. Canonical default port (:443 == "") preserves Authorization on same origin.
	var canonAuth string
	canonTr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/api/v1/requests" {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://example.com/api/v2"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}
		canonAuth = req.Header.Get("Authorization")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"requests":[]}`)),
			Request:    req,
		}, nil
	})
	canonClient, err := NewWPClient(WPConfig{Server: "https://example.com:443", Token: "test-tok"}, canonTr)
	if err != nil {
		t.Fatalf("NewWPClient canonical: %v", err)
	}
	if _, err := canonClient.ListRequests(context.Background(), ""); err != nil {
		t.Fatalf("ListRequests canonical: %v", err)
	}
	if canonAuth != "Bearer test-tok" {
		t.Fatalf("expected canonical same-origin redirect to preserve Authorization, got %q", canonAuth)
	}
}

func TestDashboardRejectsNonLoopbackAndExitsWatcherOnClose(t *testing.T) {
	stateDir := t.TempDir()
	for _, host := range []string{"0.0.0.0", "::", "192.0.2.1", "example.com"} {
		if _, err := StartDashboardServer(context.Background(), DashboardOptions{
			StateDir:    stateDir,
			AdapterName: "test",
			Host:        host,
			Port:        0,
		}); err == nil || !strings.Contains(err.Error(), "non-loopback") {
			t.Fatalf("expected non-loopback rejection for host %q, got %v", host, err)
		}
	}

	// Start with uncanceled Background ctx and verify Close exits watcher cleanly.
	srv, err := StartDashboardServer(context.Background(), DashboardOptions{
		StateDir:    stateDir,
		AdapterName: "test",
		Host:        "localhost",
		Port:        0,
	})
	if err != nil {
		t.Fatalf("StartDashboardServer localhost: %v", err)
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Close(shutCtx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-srv.watchDone:
	default:
		t.Fatal("expected dashboard shutdown watcher goroutine to have exited on Close")
	}
}

func TestOrchestratorSingleRepeatTrackingReadOnlyAllReposAndRubricSymlink(t *testing.T) {
	// 1. Failed StageKindCommand with ContinueNextRound=true increments RepeatCount ONCE per round.
	var repeatCounts []int
	cmdAdapter := &stubAdapter{
		name:   "repeat-once",
		items:  []DiscoveredItem{{ID: "i1"}},
		stages: []StageSpec{{ID: "gate", Kind: StageKindCommand}},
		checkDetFn: func(_ context.Context, _ *ItemRecord, _ int) (DeterministicCheckResult, error) {
			return DeterministicCheckResult{Passed: false, DiffHash: "det-hash", Error: "failed"}, nil
		},
		validateFn: func(_ StageSpec, rec *ItemRecord, _ *StageEnvelope) (StageDecision, error) {
			repeatCounts = append(repeatCounts, rec.RepeatCount)
			return StageDecision{NextStatus: StatusPending, ContinueNextRound: true}, nil
		},
	}
	cfg := DefaultConfig("repeat-once", t.TempDir())
	cfg.MaxRounds = 3
	res, err := RunVerifyLoop(context.Background(), RunOptions{Config: cfg, Adapter: cmdAdapter})
	if err != nil {
		t.Fatalf("RunVerifyLoop repeat-once: %v", err)
	}
	rec := res.State.Items["i1"]
	if rec.RepeatCount != 3 || rec.LastDiffHash != "det-hash" {
		t.Fatalf("expected RepeatCount=3 (1 per round) and LastDiffHash=det-hash, got count=%d hash=%q (before-validate=%v)",
			rec.RepeatCount, rec.LastDiffHash, repeatCounts)
	}

	// 2. --read-only verifies ALL deduplicated repos from cfg.RepoDir + Stage0 WritableRepos + ReadOnlyRepos.
	var verifiedRepos []string
	roAdapter := &stubAdapter{
		name:  "ro-all",
		items: []DiscoveredItem{{ID: "i1"}},
		stage0Fn: func(_ context.Context, _ DiscoveredItem) (Stage0Result, error) {
			return Stage0Result{
				Raw: json.RawMessage(`{}`),
				Info: Stage0Info{
					WritableRepos: []string{"/repo/shared", "/repo/stage0-rw"},
					ReadOnlyRepos: []string{"/repo/stage0-ro", "/repo/shared", ""},
					CollectedAt:   time.Now().UTC(),
				},
			}, nil
		},
		stages: []StageSpec{{ID: "s1", Kind: StageKindLLM, ModelRole: "investigator"}},
	}
	roCfg := DefaultConfig("ro-all", t.TempDir())
	roCfg.ReadOnly = true
	roCfg.RepoDir = "/repo/shared"
	if _, err := RunVerifyLoop(context.Background(), RunOptions{
		Config:  roCfg,
		Adapter: roAdapter,
		StageRunner: func(_ context.Context, _ StageRunOptions) StageResult {
			return StageResult{OK: true, Envelope: &StageEnvelope{Final: true, Verdict: "PASS", Confidence: ConfidenceHigh, Summary: "Read-only check passed across all repositories."}}
		},
		ReadOnlyVerifyFn: func(_ context.Context, repoDir string) error {
			verifiedRepos = append(verifiedRepos, repoDir)
			return nil
		},
	}); err != nil {
		t.Fatalf("RunVerifyLoop ro-all: %v", err)
	}
	wantRepos := []string{"/repo/shared", "/repo/stage0-rw", "/repo/stage0-ro"}
	if strings.Join(verifiedRepos, ",") != strings.Join(wantRepos, ",") {
		t.Fatalf("expected roVerify called on deduplicated %v, got %v", wantRepos, verifiedRepos)
	}

	// 3. Symlinked RubricExtensionsFile is rejected via ReadRegularFileNoFollow and never injected.
	symDir := t.TempDir()
	secretFile := filepath.Join(symDir, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("TOP-SECRET-CONTENT"), 0o600); err != nil {
		t.Fatal(err)
	}
	rubricLink := filepath.Join(symDir, "rubric.md")
	if err := os.Symlink(secretFile, rubricLink); err != nil {
		t.Fatal(err)
	}
	symCfg := DefaultConfig("rubric-sym", t.TempDir())
	symCfg.RubricExtensionsFile = rubricLink
	if _, err := RunVerifyLoop(context.Background(), RunOptions{
		Config:  symCfg,
		Adapter: &stubAdapter{name: "rubric-sym", items: []DiscoveredItem{{ID: "i1"}}, stages: []StageSpec{{ID: "s1", Kind: StageKindLLM, ModelRole: "investigator"}}},
		StageRunner: func(_ context.Context, opts StageRunOptions) StageResult {
			t.Fatalf("stage runner must not be invoked when RubricExtensionsFile is a symlink (prompt=%q)", opts.Prompt)
			return StageResult{}
		},
	}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "symlink") {
		t.Fatalf("expected symlink rubric rejection in RunVerifyLoop, got %v", err)
	}
}
