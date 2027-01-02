package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/opencode"
)

type alternatingSeqLLM struct {
	*scriptLLM
	onComplete func(model string) (string, bool)
}

func (l *alternatingSeqLLM) Complete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	if l.onComplete != nil {
		if reply, ok := l.onComplete(model); ok {
			l.mu.Lock()
			l.answers[model] = reply
			l.mu.Unlock()
		}
	}
	return l.scriptLLM.Complete(ctx, p, model, system, prompt, schema)
}

func botRunCoverage(t *testing.T, s *Service, runID int64) (dropped int, diffCut bool) {
	t.Helper()
	var cut int
	if err := s.db.R.QueryRow(`SELECT dropped_files, diff_cut FROM bot_runs WHERE id = ?`, runID).Scan(&dropped, &cut); err != nil {
		t.Fatal(err)
	}
	return dropped, cut != 0
}

func pollRunnerNoFatal(ctx context.Context, s *Service, actor *Actor, r *Runner) (*RunnerWork, error) {
	zero := 0.0
	return s.RunnerPoll(ctx, actor, RunnerPoll{Runner: r.ID, Wait: &zero})
}

func finishRunnerNoFatal(ctx context.Context, s *Service, actor *Actor, id int64, state string, result map[string]any, errText string) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = s.FinishRunnerJob(ctx, actor, id, RunnerFinish{State: state, Result: raw, Error: errText})
	return err
}

func drainNoFatal(ctx context.Context, s *Service) ([]*BotRun, error) {
	var done []*BotRun
	for range 20 {
		r, err := s.claimRun(ctx)
		if err != nil {
			return nil, err
		}
		if r == nil {
			break
		}
		s.carryOut(ctx, r)
		got, err := s.botRun(ctx, r.ID)
		if err != nil {
			return nil, fmt.Errorf("botRun(%d): %w", r.ID, err)
		}
		if got == nil {
			return nil, fmt.Errorf("botRun(%d): not found", r.ID)
		}
		done = append(done, got)
	}
	return done, nil
}

// makeMultiFileDiff generates n distinct Go files in one unified diff, each
// roughly bodyBytes large so chunkDiff (35 KB target) splits them into n
// separate chunks.
func makeMultiFileDiff(n, bodyBytes int) (string, map[string]string) {
	var diff strings.Builder
	files := make(map[string]string, n)
	pad := strings.Repeat("a", max(1, bodyBytes-120))
	for i := 0; i < n; i++ {
		path := fmt.Sprintf("pkg/mod%02d/handler.go", i)
		line2 := fmt.Sprintf("var payload%02d = %q", i, pad)
		line3 := fmt.Sprintf("func Handle%02d() int { return %d }", i, i)
		head := "package mod\n" + line2 + "\n" + line3 + "\n"
		files[path] = head
		fmt.Fprintf(&diff, "diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1,3 @@\n+package mod\n+%s\n+%s\n",
			path, path, path, line2, line3)
	}
	return diff.String(), files
}

// WP-2862: an explicit agentic runner reviewer (opencode/claude) reviews a
// multi-chunk PR in a single unified job without chunkDiff splitting or
// filesSection duplication, while a fork PR falling through to an HTTP model
// still uses chunkDiff.
func TestReviewPRUnchunkedForExplicitRunnerWithinInlineBudget(t *testing.T) {
	ae, _ := runnerChainEnv(t)
	list, err := ae.s.ListAutomations(ae.ctx, ae.admin, ae.p.Key)
	if err != nil {
		t.Fatal(err)
	}
	var rule *Automation
	for _, a := range list {
		if a.Name == "Review pull requests" {
			rule = a
			break
		}
	}
	if rule == nil {
		t.Fatal("no review rule")
	}
	r := rule.Rule
	r.Actions[0].Models = []ChainModel{{CLI: "claude", Model: "sonnet"}, {ProviderID: ae.providerID(), Model: museModel}}
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r}); err != nil {
		t.Fatal(err)
	}

	diff, headFiles := makeMultiFileDiff(4, 28_000)
	if chunks, dropped := chunkDiff(splitDiff(diff)); len(chunks) != 4 || len(dropped) != 0 {
		t.Fatalf("precondition failed: chunkDiff produced %d chunks, %d dropped (want 4, 0)", len(chunks), len(dropped))
	}
	ae.fg.mu.Lock()
	for k, v := range headFiles {
		ae.fg.files[k] = v
	}
	ae.fg.mu.Unlock()
	ae.diffs = map[string]string{
		"1111111aaaa": diff,
		"2222222bbbb": diff,
	}

	// 1. Member non-fork PR -> 1 single runner job covering all 4 files.
	memberPR := ForgePR{Number: 41, Title: "Big refactor", Author: "robin", HeadRef: "big", HeadSHA: "1111111aaaa", State: "open", HeadRepo: "me/app"}
	ae.pullHook("opened", memberPR)
	done := make(chan []*BotRun, 1)
	go func() {
		runs, err := drainNoFatal(ae.ctx, ae.s)
		if err != nil {
			t.Errorf("drain: %v", err)
		}
		done <- runs
	}()

	claim := ae.takeSoon()
	in := agentJobOf(t, claim)
	if claim.Kind != JobReview || in.CLI != "claude" {
		t.Fatalf("claim = %s %+v", claim.Kind, in)
	}
	if len(in.Prompt) > 200<<10 {
		t.Fatalf("runner prompt exceeded 200 KB: %d bytes", len(in.Prompt))
	}
	if len(in.ReviewDiff) != 0 {
		t.Errorf("expected inline diff with empty ReviewDiff for 112 KB PR, got %d files", len(in.ReviewDiff))
	}
	if strings.Contains(in.Prompt, "This is part ") {
		t.Errorf("single-session runner prompt must not contain chunk part marker")
	}
	if strings.Contains(in.Prompt, "The changed files as they are at the head") {
		t.Errorf("checkout-backed runner prompt must omit redundant filesSection")
	}
	for i := 0; i < 4; i++ {
		want := fmt.Sprintf("pkg/mod%02d/handler.go", i)
		if !strings.Contains(in.Prompt, want) {
			t.Errorf("runner prompt missing file %s", want)
		}
	}

	ae.finish(claim.ID, "done", map[string]any{"structured": map[string]any{"findings": []any{
		map[string]any{"file": "pkg/mod00/handler.go", "line": 3, "severity": "high", "claim": "Bug in first file.", "suggestion": "", "evidence": "func Handle00() int { return 0 }"},
		map[string]any{"file": "pkg/mod03/handler.go", "line": 3, "severity": "high", "claim": "Bug in last file.", "suggestion": "", "evidence": "func Handle03() int { return 3 }"},
	}}}, "")
	runs := <-done
	if len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("member PR runs = %+v", runs)
	}
	if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
		t.Fatalf("expected exactly 1 runner job, found extra queued job %+v", w.Job)
	}
	var jobCount int
	if err := ae.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs WHERE source = 'bot_run' AND source_id = ?`, runs[0].ID).Scan(&jobCount); err != nil {
		t.Fatal(err)
	}
	if jobCount != 1 {
		t.Fatalf("runner_jobs count = %d, want 1", jobCount)
	}
	if dropped, diffCut := botRunCoverage(t, ae.s, runs[0].ID); dropped != 0 || diffCut {
		t.Fatalf("coverage = dropped:%d cut:%v, want 0 and false", dropped, diffCut)
	}

	// 2. Fork PR with the same 4-file diff falls back to HTTP museModel, which
	// still receives 4 separate chunkDiff calls.
	ae.llm.answers[museModel] = `{"findings":[]}`
	ae.llm.calls = nil
	ae.llm.prompts = nil
	forkPR := ForgePR{Number: 42, Title: "Fork refactor", Author: "robin", HeadRef: "fork-big", HeadSHA: "2222222bbbb", State: "open", HeadRepo: "stranger/app"}
	ae.pullHook("opened", forkPR)
	forkRuns := ae.drain()
	if len(forkRuns) != 1 || forkRuns[0].Status != "done" {
		t.Fatalf("fork PR runs = %+v", forkRuns)
	}
	if len(ae.llm.calls) != 4 {
		t.Fatalf("HTTP fallback got %d calls, want 4 chunked calls", len(ae.llm.calls))
	}
	for i, p := range ae.llm.prompts {
		wantPart := fmt.Sprintf("This is part %d of 4 of the diff.", i+1)
		if !strings.Contains(p, wantPart) {
			t.Errorf("HTTP chunk %d prompt missing %q", i+1, wantPart)
		}
	}
}

// WP-2862: a 12-chunk (~360 KB) PR failing over from the HTTP gateway to a
// local confined runner (opencode) with FeatureReviewDiff runs ONE single
// unified runner job with a complete file manifest and AgentJob.ReviewDiff,
// instead of spawning 12 cold-started chunk jobs.
func TestReviewPROversizedDiffUsesSingleRunnerJobWithCheckoutDiff(t *testing.T) {
	clearModelLists(t)
	oldPoll := runnerPollEvery
	runnerPollEvery = 5 * time.Millisecond
	t.Cleanup(func() { runnerPollEvery = oldPoll })

	pe := newPREnv(t, "forgejo")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "review", "free": true}, {"id": "free", "free": true}}})
		case "/v1/key":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "k", "policy": map[string]any{"limits": map[string]any{"rpd": 20000}}, "usage": map[string]any{"day_requests": 100}})
		default:
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"nothing at the quality bar","type":"api_error","code":"no_model_at_bar"}}`))
		}
	}))
	t.Cleanup(srv.Close)

	pe.s.LLM = gatewayClient()
	if err := pe.s.EnsureLLMGateway(pe.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "review", pe.s.gatewayID(pe.ctx), "review", []ChainModel{{ProviderID: pe.s.gatewayID(pe.ctx), Model: "free"}}); err != nil {
		t.Fatal(err)
	}

	box, err := pe.s.RegisterRunner(pe.ctx, pe.admin, RunnerRegistration{
		Name:     "eshu-opencode",
		CLIs:     []RunnerCLI{{Name: "opencode"}},
		Features: []string{FeatureConfine, FeatureOpenLLMs, FeatureReviewDiff},
	})
	if err != nil {
		t.Fatal(err)
	}

	diff, headFiles := makeMultiFileDiff(12, 30_000)
	if chunks, _ := chunkDiff(splitDiff(diff)); len(chunks) != 12 {
		t.Fatalf("precondition failed: want 12 HTTP chunks, got %d", len(chunks))
	}
	pe.fg.mu.Lock()
	for k, v := range headFiles {
		pe.fg.files[k] = v
	}
	pe.fg.mu.Unlock()
	pe.diffs = map[string]string{"1212121aaaa": diff}

	stop := make(chan struct{})
	claimsCh := make(chan []*RunnerClaim, 1)
	go func() {
		var claims []*RunnerClaim
		defer func() { claimsCh <- claims }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			zero := 0.0
			w, err := pe.s.RunnerPoll(pe.ctx, pe.admin, RunnerPoll{Runner: box.ID, Wait: &zero})
			if err == nil && w != nil && w.Job != nil {
				claims = append(claims, w.Job)
				resJSON, _ := json.Marshal(map[string]any{"structured": map[string]any{"findings": []any{
					map[string]any{
						"file":       "pkg/mod11/handler.go",
						"line":       3,
						"severity":   "high",
						"claim":      "Defect in final overflow file.",
						"suggestion": "",
						"evidence":   "func Handle11() int { return 11 }",
					},
				}}})
				_, _ = pe.s.FinishRunnerJob(pe.ctx, pe.admin, w.Job.ID, RunnerFinish{State: "done", Result: resJSON})
				continue
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	pe.pullHook("opened", ForgePR{
		Number:   112,
		Title:    "12-part feature PR",
		Author:   pe.admin.User.Username,
		HeadRef:  "twelve-part",
		HeadRepo: "me/app",
		HeadSHA:  "1212121aaaa",
		State:    "open",
	})
	runs := pe.drain()
	close(stop)
	claims := <-claimsCh

	if len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("runs = %+v, want 1 done run", runs)
	}
	if len(claims) != 1 {
		t.Fatalf("enqueued %d runner jobs for 12-chunk PR, want 1 unified job", len(claims))
	}
	var aj AgentJob
	if err := json.Unmarshal(claims[0].Input, &aj); err != nil {
		t.Fatal(err)
	}
	if aj.CLI != "opencode" {
		t.Fatalf("CLI = %q, want opencode", aj.CLI)
	}
	if len(aj.Prompt) > 200<<10 {
		t.Fatalf("prompt exceeded 200 KB: %d bytes", len(aj.Prompt))
	}
	if strings.Contains(aj.Prompt, "This is part ") {
		t.Errorf("unified runner prompt should not contain part marker")
	}
	if !strings.Contains(aj.Prompt, ".waypoint-review/diff/pkg/mod11/handler.go.diff") {
		t.Errorf("manifest missing overflow diff path for pkg/mod11/handler.go")
	}
	if len(aj.ReviewDiff) != 12 {
		t.Fatalf("ReviewDiff has %d files, want all 12 files", len(aj.ReviewDiff))
	}
	if !strings.Contains(aj.ReviewDiff[11].Diff, "+ 3| func Handle11() int { return 11 }") {
		t.Errorf("ReviewDiff[11] missing annotated diff lines: %q", aj.ReviewDiff[11].Diff[:min(200, len(aj.ReviewDiff[11].Diff))])
	}
	if dropped, diffCut := botRunCoverage(t, pe.s, runs[0].ID); dropped != 0 || diffCut {
		t.Fatalf("coverage = dropped:%d cut:%v, want 0 and false", dropped, diffCut)
	}
	reviews := pe.fg.reviewsOn(pe.f, "me/app", 112)
	if len(reviews) != 1 || !strings.Contains(reviews[0], "1 finding inline") {
		t.Fatalf("reviews = %q, want 1 inline finding from overflow file", reviews)
	}
}

// WP-2862: when an online runner predates FeatureReviewDiff (only FeatureConfine),
// a 12-chunk (~360 KB) PR packs into ~150 KB runner-sized chunks (3 jobs instead
// of 12) while staying safely under checkRunnerInput's 200 KB cap.
func TestReviewPROversizedDiffBackwardCompatWithoutFeatureReviewDiff(t *testing.T) {
	ae, _ := runnerChainEnv(t) // box registers with FeatureConfine only
	list, _ := ae.s.ListAutomations(ae.ctx, ae.admin, ae.p.Key)
	var rule *Automation
	for _, a := range list {
		if a.Name == "Review pull requests" {
			rule = a
			break
		}
	}
	r := rule.Rule
	r.Actions[0].Models = []ChainModel{{CLI: "claude", Model: "sonnet"}}
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r}); err != nil {
		t.Fatal(err)
	}

	diff, headFiles := makeMultiFileDiff(12, 30_000)
	ae.fg.mu.Lock()
	for k, v := range headFiles {
		ae.fg.files[k] = v
	}
	ae.fg.mu.Unlock()
	ae.diffs = map[string]string{"3434343cccc": diff}

	stop := make(chan struct{})
	claimsCh := make(chan []*RunnerClaim, 1)
	go func() {
		var claims []*RunnerClaim
		defer func() { claimsCh <- claims }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			w, err := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, ae.box)
			if err != nil {
				t.Errorf("poll runner: %v", err)
				return
			}
			if w != nil && w.Job != nil {
				claims = append(claims, w.Job)
				if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, w.Job.ID, "done", map[string]any{"structured": map[string]any{"findings": []any{}}}, ""); err != nil {
					t.Errorf("finish runner job: %v", err)
					return
				}
				continue
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	ae.pullHook("opened", ForgePR{Number: 43, Title: "Old runner big PR", Author: "robin", HeadRef: "old-runner", HeadSHA: "3434343cccc", State: "open", HeadRepo: "me/app"})
	runs := ae.drain()
	close(stop)
	claims := <-claimsCh

	if len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("runs = %+v", runs)
	}
	if len(claims) < 2 || len(claims) > 4 {
		t.Fatalf("pre-FeatureReviewDiff runner got %d jobs for 360 KB PR, want 2-4 (far fewer than 12)", len(claims))
	}
	for i, c := range claims {
		in := agentJobOf(t, c)
		if len(in.Prompt) > 200<<10 {
			t.Errorf("job %d prompt exceeded 200 KB: %d", i, len(in.Prompt))
		}
		if len(in.ReviewDiff) != 0 {
			t.Errorf("job %d sent ReviewDiff to runner without FeatureReviewDiff", i)
		}
	}
	if dropped, diffCut := botRunCoverage(t, ae.s, runs[0].ID); dropped != 0 || diffCut {
		t.Fatalf("coverage = dropped:%d cut:%v, want 0 and false", dropped, diffCut)
	}
}

// WP-2862: when HTTP succeeds on chunk 0 and fails on chunk 1, localReviewFallback
// reviews ALL remaining files in ONE runner job instead of spawning one job per
// remaining chunk.
func TestReviewPRMidStreamFallbackReviewsRemainingFilesInOneJob(t *testing.T) {
	clearModelLists(t)
	oldPoll := runnerPollEvery
	runnerPollEvery = 5 * time.Millisecond
	t.Cleanup(func() { runnerPollEvery = oldPoll })

	pe := newPREnv(t, "forgejo")
	var mu sync.Mutex
	chatCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "review", "free": true}}})
		case "/v1/key":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "k", "policy": map[string]any{"limits": map[string]any{"rpd": 20000}}, "usage": map[string]any{"day_requests": 100}})
		default:
			mu.Lock()
			chatCalls++
			n := chatCalls
			mu.Unlock()
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model":   "review-model",
					"choices": []map[string]any{{"message": map[string]any{"content": `{"findings":[]}`}}},
				})
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"nothing at the quality bar","type":"api_error","code":"no_model_at_bar"}}`))
		}
	}))
	t.Cleanup(srv.Close)

	pe.s.LLM = gatewayClient()
	if err := pe.s.EnsureLLMGateway(pe.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "review", pe.s.gatewayID(pe.ctx), "review", nil); err != nil {
		t.Fatal(err)
	}
	box, err := pe.s.RegisterRunner(pe.ctx, pe.admin, RunnerRegistration{
		Name:     "midstream-box",
		CLIs:     []RunnerCLI{{Name: "opencode"}},
		Features: []string{FeatureConfine, FeatureOpenLLMs, FeatureReviewDiff},
	})
	if err != nil {
		t.Fatal(err)
	}

	diff, headFiles := makeMultiFileDiff(5, 28_000)
	pe.fg.mu.Lock()
	for k, v := range headFiles {
		pe.fg.files[k] = v
	}
	pe.fg.mu.Unlock()
	pe.diffs = map[string]string{"5555555eeee": diff}

	stop := make(chan struct{})
	claimsCh := make(chan []*RunnerClaim, 1)
	go func() {
		var claims []*RunnerClaim
		defer func() { claimsCh <- claims }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			zero := 0.0
			w, err := pe.s.RunnerPoll(pe.ctx, pe.admin, RunnerPoll{Runner: box.ID, Wait: &zero})
			if err == nil && w != nil && w.Job != nil {
				claims = append(claims, w.Job)
				resJSON, _ := json.Marshal(map[string]any{"structured": map[string]any{"findings": []any{}}})
				_, _ = pe.s.FinishRunnerJob(pe.ctx, pe.admin, w.Job.ID, RunnerFinish{State: "done", Result: resJSON})
				continue
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	pe.pullHook("opened", ForgePR{
		Number:   56,
		Title:    "Midstream failover",
		Author:   pe.admin.User.Username,
		HeadRef:  "midstream",
		HeadRepo: "me/app",
		HeadSHA:  "5555555eeee",
		State:    "open",
	})
	runs := pe.drain()
	close(stop)
	claims := <-claimsCh

	if len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("runs = %+v", runs)
	}
	if len(claims) != 1 {
		t.Fatalf("midstream failover enqueued %d runner jobs, want 1 covering remaining 4 files", len(claims))
	}
	var aj AgentJob
	if err := json.Unmarshal(claims[0].Input, &aj); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(aj.Prompt, "pkg/mod00/handler.go") {
		t.Errorf("midstream failover re-sent already-reviewed chunk 0 file pkg/mod00/handler.go")
	}
	for i := 1; i < 5; i++ {
		want := fmt.Sprintf("pkg/mod%02d/handler.go", i)
		if !strings.Contains(aj.Prompt, want) {
			t.Errorf("midstream failover prompt missing remaining file %s", want)
		}
	}
	if dropped, diffCut := botRunCoverage(t, pe.s, runs[0].ID); dropped != 0 || diffCut {
		t.Fatalf("coverage = dropped:%d cut:%v, want 0 and false", dropped, diffCut)
	}
}

// WP-2862: a mixed HTTP-first, runner-second chain ([HTTP, opencode]) runs the
// runner fallback ONCE on the whole PR instead of once per chunk, and when a
// second reviewer slot is a runner that already succeeded, an HTTP failure on
// slot 0 does not abort the run.
func TestReviewPRTrailingRunnerAndMixedSlots(t *testing.T) {
	ae, _ := runnerChainEnv(t)
	list, _ := ae.s.ListAutomations(ae.ctx, ae.admin, ae.p.Key)
	var rule *Automation
	for _, a := range list {
		if a.Name == "Review pull requests" {
			rule = a
			break
		}
	}
	diff, headFiles := makeMultiFileDiff(4, 28_000)
	ae.fg.mu.Lock()
	for k, v := range headFiles {
		ae.fg.files[k] = v
	}
	ae.fg.mu.Unlock()
	ae.diffs = map[string]string{
		"6666666ffff": diff,
		"7777777aaaa": diff,
	}

	// Subcase 1: [HTTP (fails), claude (runner)] -> 1 runner job for 4-chunk PR.
	r := rule.Rule
	r.Actions[0].Models = []ChainModel{{ProviderID: ae.providerID(), Model: museModel}, {CLI: "claude", Model: "sonnet"}}
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r}); err != nil {
		t.Fatal(err)
	}
	ae.llm.answers[museModel] = "!429"

	ae.pullHook("opened", ForgePR{Number: 61, Title: "Trailing runner", Author: "robin", HeadRef: "trail", HeadSHA: "6666666ffff", State: "open", HeadRepo: "me/app"})
	done := make(chan []*BotRun, 1)
	go func() {
		runs, err := drainNoFatal(ae.ctx, ae.s)
		if err != nil {
			t.Errorf("drain: %v", err)
		}
		done <- runs
	}()
	claim := ae.takeSoon()
	in := agentJobOf(t, claim)
	for i := 0; i < 4; i++ {
		if !strings.Contains(in.Prompt, fmt.Sprintf("pkg/mod%02d/handler.go", i)) {
			t.Errorf("trailing runner prompt missing pkg/mod%02d/handler.go", i)
		}
	}
	ae.finish(claim.ID, "done", map[string]any{"structured": map[string]any{"findings": []any{}}}, "")
	runs := <-done
	if len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("trailing runner runs = %+v", runs)
	}
	if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
		t.Fatalf("trailing runner spawned extra job: %+v", w.Job)
	}

	// Subcase 2: slot 0 = HTTP (fails with 503), slot 1 = claude runner (succeeds).
	// Run must finish done with claude's finding, not fail with errProvidersDown.
	r2 := rule.Rule
	r2.Actions[0].Models = []ChainModel{{ProviderID: ae.providerID(), Model: museModel}}
	r2.Actions[0].Extra = map[string]any{
		"second_models": []any{map[string]any{"cli": "claude", "model": "sonnet"}},
	}
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r2}); err != nil {
		t.Fatal(err)
	}
	ae.pullHook("opened", ForgePR{Number: 62, Title: "Mixed slots", Author: "robin", HeadRef: "mixed", HeadSHA: "7777777aaaa", State: "open", HeadRepo: "me/app"})
	done2 := make(chan []*BotRun, 1)
	go func() {
		runs, err := drainNoFatal(ae.ctx, ae.s)
		if err != nil {
			t.Errorf("drain: %v", err)
		}
		done2 <- runs
	}()
	claim2 := ae.takeSoon()
	ae.finish(claim2.ID, "done", map[string]any{"structured": map[string]any{"findings": []any{
		map[string]any{"file": "pkg/mod02/handler.go", "line": 3, "severity": "high", "claim": "Mixed slot bug.", "suggestion": "", "evidence": "func Handle02() int { return 2 }"},
	}}}, "")
	runs2 := <-done2
	if len(runs2) != 1 || runs2[0].Status != "done" {
		t.Fatalf("mixed slots runs = %+v, want done", runs2)
	}
	if dropped, diffCut := botRunCoverage(t, ae.s, runs2[0].ID); dropped != 0 || diffCut {
		t.Fatalf("mixed slots coverage = dropped:%d cut:%v, want 0 and false", dropped, diffCut)
	}
}

// WP-2862: checkRunnerInput validates AgentJob.ReviewDiff paths/size, requires
// FeatureReviewDiff on JobReview, and strips ReviewDiff on non-review kinds.
func TestCheckRunnerInputValidatesReviewDiff(t *testing.T) {
	mk := func(files []ReviewDiffFile) json.RawMessage {
		b, _ := json.Marshal(AgentJob{
			CLI:        "opencode",
			Prompt:     "review",
			Repo:       "https://git.example.com/me/app.git",
			ReviewDiff: files,
		})
		return b
	}
	needs, _, _, err := checkRunnerInput(JobReview, mk([]ReviewDiffFile{{Path: "pkg/a.go", Diff: "+ 1| a\n"}}))
	if err != nil {
		t.Fatalf("valid ReviewDiff rejected: %v", err)
	}
	if !strings.Contains(needs.feature, FeatureReviewDiff) {
		t.Fatalf("needs.feature = %q, want %q", needs.feature, FeatureReviewDiff)
	}
	for name, bad := range map[string][]ReviewDiffFile{
		"traversal": {{Path: "../secret.txt", Diff: "x"}},
		"git dir":   {{Path: ".git/config", Diff: "x"}},
		"newline":   {{Path: "a.go\nb.go", Diff: "x"}},
		"cr":        {{Path: "a.go\rb.go", Diff: "x"}},
		"duplicate": {{Path: "a.go", Diff: "1"}, {Path: "a.go", Diff: "2"}},
		"oversized": {{Path: "big.go", Diff: strings.Repeat("x", runnerReviewDiffMax+1)}},
	} {
		if _, _, _, err := checkRunnerInput(JobReview, mk(bad)); err == nil {
			t.Errorf("%s: expected error, got nil", name)
		}
	}
	needsAgent, _, stored, err := checkRunnerInput(JobAgent, mk([]ReviewDiffFile{{Path: "pkg/a.go", Diff: "+ 1| a\n"}}))
	if err != nil {
		t.Fatalf("JobAgent with ReviewDiff returned error: %v", err)
	}
	if strings.Contains(needsAgent.feature, FeatureReviewDiff) {
		t.Errorf("JobAgent wrongly required %q", FeatureReviewDiff)
	}
	var out AgentJob
	if err := json.Unmarshal(stored, &out); err != nil || len(out.ReviewDiff) != 0 {
		t.Errorf("JobAgent did not strip ReviewDiff: %+v %v", out.ReviewDiff, err)
	}
}

// WP-2862: a JobReview with ReviewDiff must only be claimed by runners that
// advertise FeatureReviewDiff (enforced by jobFeatureCol at claim time), and a
// mixed fleet where a fallback CLI lacks FeatureReviewDiff avoids emitting
// ReviewDiff so transient primary failures can still fall over cleanly.
func TestReviewDiffFeatureRequiredAtClaimTime(t *testing.T) {
	ae, _ := runnerChainEnv(t) // ae.box has FeatureConfine only (no FeatureReviewDiff)
	newBox, err := ae.s.RegisterRunner(ae.ctx, ae.admin, RunnerRegistration{
		Name:     "upgraded-box",
		CLIs:     []RunnerCLI{{Name: "claude"}, {Name: "opencode"}},
		Features: []string{FeatureConfine, FeatureReviewDiff},
	})
	if err != nil {
		t.Fatal(err)
	}

	raw, _ := json.Marshal(AgentJob{
		CLI:        "opencode",
		Prompt:     "review whole PR",
		Repo:       "https://git.example.com/me/app.git",
		ReviewDiff: []ReviewDiffFile{{Path: "pkg/a.go", Diff: "+ 1| a\n"}},
	})
	job, err := ae.s.EnqueueRunnerJob(ae.ctx, ae.admin, RunnerJobInput{Kind: JobReview, Input: raw})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob: %v", err)
	}

	// Old runner (FeatureConfine only) MUST NOT claim the job.
	if w := ae.rpoll(ae.admin, ae.box); w != nil && w.Job != nil {
		t.Fatalf("pre-FeatureReviewDiff runner wrongly claimed ReviewDiff job #%d", w.Job.ID)
	}
	// Upgraded runner (FeatureConfine + FeatureReviewDiff) claims it cleanly.
	w := ae.rpoll(ae.admin, newBox)
	if w == nil || w.Job == nil || w.Job.ID != job.ID {
		t.Fatalf("upgraded runner poll = %+v, want job #%d", w, job.ID)
	}

	// Mixed fleet: claude has FeatureReviewDiff (only on claudeBox), opencode
	// only has FeatureConfine (only on oldOpencodeBox). runnerSupportsReviewDiff
	// must return false for [claude, opencode] so a transient claude failure can
	// still fail over to opencode cleanly.
	bob := ae.user("bob", false)
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "bob", "editor"); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.RegisterRunner(ae.ctx, bob, RunnerRegistration{
		Name:     "bob-claude-new",
		CLIs:     []RunnerCLI{{Name: "claude"}},
		Features: []string{FeatureConfine, FeatureReviewDiff},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.RegisterRunner(ae.ctx, bob, RunnerRegistration{
		Name:     "bob-opencode-old",
		CLIs:     []RunnerCLI{{Name: "opencode"}},
		Features: []string{FeatureConfine},
	}); err != nil {
		t.Fatal(err)
	}
	bobCtx := withRunnerScope(ae.ctx, &runnerScope{owner: bob.User.ID, projectID: ae.p.ID})
	if ae.s.runnerSupportsReviewDiff(bobCtx, []ChainModel{{CLI: "claude", Model: "sonnet"}, {CLI: "opencode"}}) {
		t.Fatalf("runnerSupportsReviewDiff returned true when fallback CLI opencode lacks FeatureReviewDiff")
	}
	if !ae.s.runnerSupportsReviewDiff(bobCtx, []ChainModel{{CLI: "claude", Model: "sonnet"}}) {
		t.Fatalf("runnerSupportsReviewDiff returned false when sole runnable CLI claude has FeatureReviewDiff")
	}

	// oldRunnerWhy reports only the missing feature on multi-feature jobs, and
	// EnqueueRunnerJob reaches oldRunnerWhy for a sole OpenLLMs-only opencode
	// runner (SignedIn: false) missing FeatureReviewDiff.
	why := oldRunnerWhy([]*Runner{{Name: "partial", CLIs: []RunnerCLI{{Name: "opencode"}}, Features: []string{FeatureConfine, FeatureOpenLLMs}}},
		jobNeeds{kind: JobReview, cli: "opencode", feature: FeatureReviewDiff + "," + FeatureOpenLLMs})
	if !strings.Contains(why, FeatureReviewDiff) || strings.Contains(why, FeatureOpenLLMs) {
		t.Fatalf("oldRunnerWhy = %q, want only missing feature %q", why, FeatureReviewDiff)
	}
	carol := ae.user("carol", false)
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "carol", "editor"); err != nil {
		t.Fatal(err)
	}
	signedOut := false
	if _, err := ae.s.RegisterRunner(ae.ctx, carol, RunnerRegistration{
		Name:     "carol-openllms-only",
		CLIs:     []RunnerCLI{{Name: "opencode", SignedIn: &signedOut}},
		Features: []string{FeatureConfine, FeatureOpenLLMs},
	}); err != nil {
		t.Fatal(err)
	}
	openLLMsRaw, _ := json.Marshal(AgentJob{
		CLI:            "opencode",
		Model:          "openllms/review",
		GatewayWeakest: "deepseek-v4.1-flash",
		Prompt:         "review whole PR",
		Repo:           "https://git.example.com/me/app.git",
		ReviewDiff:     []ReviewDiffFile{{Path: "pkg/a.go", Diff: "+ 1| a\n"}},
	})
	if _, err := ae.s.EnqueueRunnerJob(ae.ctx, carol, RunnerJobInput{Kind: JobReview, Input: openLLMsRaw}); err == nil || !strings.Contains(err.Error(), FeatureReviewDiff) {
		t.Fatalf("EnqueueRunnerJob(openllms-only missing review_diff) err = %v, want oldRunnerWhy naming %q", err, FeatureReviewDiff)
	}
	// runnerSupportsReviewDiff must include FeatureOpenLLMs for openllms/* models:
	// a signed-in non-OpenLLMs runner with FeatureReviewDiff must not mask an
	// OpenLLMs-only runner lacking FeatureReviewDiff, and an OpenLLMs-only runner
	// (SignedIn: false) with FeatureReviewDiff must be recognized.
	carolCtx := withRunnerScope(ae.ctx, &runnerScope{owner: carol.User.ID, projectID: ae.p.ID})
	signedIn := true
	if _, err := ae.s.RegisterRunner(ae.ctx, carol, RunnerRegistration{
		Name:     "carol-non-openllms-new",
		CLIs:     []RunnerCLI{{Name: "opencode", SignedIn: &signedIn}},
		Features: []string{FeatureConfine, FeatureReviewDiff},
	}); err != nil {
		t.Fatal(err)
	}
	openLLMsChain := []ChainModel{{CLI: "opencode", Model: "openllms/free"}}
	if ae.s.runnerSupportsReviewDiff(carolCtx, openLLMsChain) {
		t.Fatalf("runnerSupportsReviewDiff returned true when OpenLLMs runner lacks FeatureReviewDiff (masked by non-OpenLLMs runner)")
	}
	if _, err := ae.s.RegisterRunner(ae.ctx, carol, RunnerRegistration{
		Name:     "carol-openllms-new",
		CLIs:     []RunnerCLI{{Name: "opencode", SignedIn: &signedOut}},
		Features: []string{FeatureConfine, FeatureOpenLLMs, FeatureReviewDiff},
	}); err != nil {
		t.Fatal(err)
	}
	if !ae.s.runnerSupportsReviewDiff(carolCtx, openLLMsChain) {
		t.Fatalf("runnerSupportsReviewDiff returned false when OpenLLMs-only (SignedIn: false) runner advertises FeatureReviewDiff")
	}
	// oldRunnerWhy names an OpenLLMs-only (SignedIn: false) runner that lacks FeatureConfine.
	confineWhy := oldRunnerWhy([]*Runner{{Name: "old-openllms", CLIs: []RunnerCLI{{Name: "opencode", SignedIn: &signedOut}}, Features: []string{FeatureOpenLLMs}}},
		jobNeeds{kind: JobReview, cli: "opencode", feature: FeatureOpenLLMs})
	if !strings.Contains(confineWhy, "old-openllms") || !strings.Contains(confineWhy, "confine") {
		t.Fatalf("oldRunnerWhy(openllms-only missing confine) = %q, want runner name and confine message", confineWhy)
	}
}

// WP-2862: multibyte UTF-8 metadata, huge hygiene hits, >2 MB single-file diffs,
// and JSON-escaping expansion never exceed checkRunnerInput's 200 KB prompt cap
// or 4 MB encoded input cap, and always keep the `.waypoint-review/` manifest.
func TestRunnerPromptCapAndOversizedSingleFileFallback(t *testing.T) {
	emoji := "🔥" // 4 UTF-8 bytes per rune
	pr := &ForgePR{Title: strings.Repeat(emoji, 500), Body: strings.Repeat(emoji, 4000)}
	hugeRules := strings.Repeat(emoji, 5000)
	hugeFocus := strings.Repeat(emoji, 10_000)
	hugeConv := strings.Repeat(emoji, 10_000)
	hugeIntent := strings.Repeat(emoji, 10_000)
	hugeHistory := strings.Repeat(emoji, 10_000)
	hugeChurn := strings.Repeat(emoji, 10_000)
	hits := make([]Finding, 200)
	for i := range hits {
		hits[i] = Finding{Severity: "high", Claim: fmt.Sprintf("rule hit %d %s", i, strings.Repeat(emoji, 60))}
	}

	budget := runnerInlineBudget(pr, hugeRules, hugeFocus, hugeConv, hugeIntent, hugeHistory, hugeChurn, hits)
	if budget <= 50_000 {
		t.Fatalf("runnerInlineBudget = %d with multibyte UTF-8 + 200 hits, want > 50000", budget)
	}

	// Overflow diff with checkoutDiff=true always includes the manifest and stays < 200 KB.
	bigDiff, _ := makeMultiFileDiff(12, 30_000)
	planBig := planRunnerReview(splitDiff(bigDiff), budget, true)
	if len(planBig.chunks) != 1 || len(planBig.reviewDiff) != 12 || planBig.manifest == "" {
		t.Fatalf("big UTF-8 plan = chunks:%d rd:%d manifestLen:%d", len(planBig.chunks), len(planBig.reviewDiff), len(planBig.manifest))
	}
	planBig.chunks[0].hits = hits
	promptBig := reviewPromptForRunner(pr, hugeRules, hugeFocus, hugeConv, hugeIntent, hugeHistory, hugeChurn, planBig.manifest, planBig.chunks[0], 1, 1)
	fullBig := strings.TrimSpace(reviewSystemRunner + "\n\n" + promptBig)
	if len(fullBig) > 200<<10 {
		t.Fatalf("multibyte UTF-8 runner prompt exceeded 200 KB: %d bytes", len(fullBig))
	}
	if !strings.Contains(fullBig, ".waypoint-review/diff/") {
		t.Fatalf("runner prompt dropped .waypoint-review/ manifest under large multibyte metadata")
	}

	// Single >2 MB file falls back to a cut chunk cleanly (never 0 chunks).
	hugeFile := fileDiff{
		path: "pkg/giant.go",
		text: "diff --git a/pkg/giant.go b/pkg/giant.go\n@@ -1,1 +1,1 @@\n+" + strings.Repeat("x", runnerReviewDiffMax+1024) + "\n",
	}
	plan := planRunnerReview([]fileDiff{hugeFile}, budget, true)
	if len(plan.chunks) != 1 || !plan.cut {
		t.Fatalf("plan for >2MB single file = chunks:%d cut:%v, want 1 cut chunk", len(plan.chunks), plan.cut)
	}
	prompt := reviewPromptForRunner(pr, hugeRules, hugeFocus, hugeConv, hugeIntent, hugeHistory, hugeChurn, plan.manifest, plan.chunks[0], 1, len(plan.chunks))
	full := strings.TrimSpace(reviewSystemRunner + "\n\n" + prompt)
	if len(full) > 200<<10 {
		t.Fatalf("full runner prompt exceeded 200 KB: %d bytes", len(full))
	}

	// jsonStringEncodedLen must match encoding/json exactly across ASCII, HTML
	// escapes, control bytes, U+2028/U+2029, valid UTF-8, and invalid UTF-8 bytes.
	samples := []string{
		"plain ascii",
		`<div class="a">&"b\c` + "\n\r\t\x00\x08\x0c\x1b",
		"line\u2028para\u2029🔥",
		string([]byte{0xff, 0xfe, 'a', 0x80, '<', 0xc0, 0xaf}),
	}
	for _, s := range samples {
		b, _ := json.Marshal(s)
		if got := jsonStringEncodedLen(s); got != len(b) {
			t.Errorf("jsonStringEncodedLen(%q) = %d, want %d (json.Marshal)", s, got, len(b))
		}
	}

	// JSON-escaping expansion: invalid UTF-8 + '<' in BOTH Prompt and ReviewDiff
	// must stay within checkRunnerInput's 4 MB encoded input cap.
	escaped := strings.Repeat("<", 900<<10)
	rawEsc, _ := json.Marshal(AgentJob{
		CLI:        "opencode",
		Prompt:     "review",
		Repo:       "https://git.example.com/me/app.git",
		ReviewDiff: []ReviewDiffFile{{Path: "pkg/escaped.go", Diff: escaped}},
	})
	if _, _, _, err := checkRunnerInput(JobReview, rawEsc); err == nil {
		t.Fatalf("checkRunnerInput accepted >4 MB JSON-expanded ReviewDiff")
	}
	invalidUTF8 := strings.Repeat(string([]byte{0xff}), 350<<10)
	escFiles := []fileDiff{
		{index: 0, path: "pkg/a.go", text: "diff --git a/pkg/a.go b/pkg/a.go\n@@ -1,1 +1,1 @@\n+" + strings.Repeat("<", 100<<10) + "\n"},
		{index: 1, path: "pkg/b.go", text: "diff --git a/pkg/b.go b/pkg/b.go\n@@ -1,1 +1,1 @@\n+" + invalidUTF8 + "\n"},
		{index: 2, path: "pkg/c.go", text: "diff --git a/pkg/c.go b/pkg/c.go\n@@ -1,1 +1,1 @@\n+" + invalidUTF8 + "\n"},
	}
	escPlan := planRunnerReview(escFiles, budget, true)
	if len(escPlan.reviewDiff) == 0 || len(escPlan.dropped) == 0 {
		t.Fatalf("JSON-bounded plan = rd:%d dropped:%d, want partial rd and dropped", len(escPlan.reviewDiff), len(escPlan.dropped))
	}
	escPrompt := reviewPromptForRunner(pr, hugeRules, hugeFocus, hugeConv, hugeIntent, hugeHistory, hugeChurn, escPlan.manifest, escPlan.chunks[0], 1, 1)
	encCheck, _ := json.Marshal(AgentJob{
		CLI:        "opencode",
		Prompt:     strings.TrimSpace(reviewSystemRunner + "\n\n" + escPrompt),
		Repo:       "https://git.example.com/me/app.git",
		ReviewDiff: escPlan.reviewDiff,
	})
	if _, _, _, err := checkRunnerInput(JobReview, encCheck); err != nil {
		t.Fatalf("planRunnerReview produced ReviewDiff+Prompt rejected by checkRunnerInput (encoded=%d): %v", len(encCheck), err)
	}

	// Duplicate fd.path sections are tracked by section index so uncoveredFiles
	// never drops a second section with the same path.
	dupFiles := []fileDiff{
		{index: 0, path: "pkg/same.go", text: "diff --git a/pkg/same.go b/pkg/same.go\n@@ -1,1 +1,1 @@\n-a\n"},
		{index: 1, path: "pkg/same.go", text: "diff --git a/pkg/same.go b/pkg/same.go\n@@ -1,1 +1,1 @@\n+b\n"},
	}
	rem := uncoveredFiles(dupFiles, []bool{true, false})
	if len(rem) != 1 || rem[0].index != 1 {
		t.Fatalf("uncoveredFiles(dup) = %+v, want only index 1", rem)
	}
}

// WP-2862 (audit #6719.1): when a multi-chunk pre-FeatureReviewDiff runner
// succeeds on chunk 0 and fails on chunk 1:
//   - with an HTTP fallback ([claude, http]), Phase B invokes HTTP only on the
//     uncovered files (without re-reviewing chunk 0) and finishes with 0 dropped.
//   - without an HTTP fallback ([claude]), a provider-down failure on chunk 1
//     defers/retries the run instead of posting a degraded review with dropped files.
func TestReviewPRPartialMultiChunkRunnerFailure(t *testing.T) {
	ae, _ := runnerChainEnv(t) // ae.box lacks FeatureReviewDiff -> multi-chunk runner plan
	list, err := ae.s.ListAutomations(ae.ctx, ae.admin, ae.p.Key)
	if err != nil {
		t.Fatal(err)
	}
	var rule *Automation
	for _, a := range list {
		if a.Name == "Review pull requests" {
			rule = a
			break
		}
	}
	if rule == nil {
		t.Fatal("no review rule")
	}

	diff, headFiles := makeMultiFileDiff(12, 30_000)
	ae.fg.mu.Lock()
	for k, v := range headFiles {
		ae.fg.files[k] = v
	}
	ae.fg.mu.Unlock()
	ae.diffs = map[string]string{
		"aaaa1111000": diff,
		"bbbb2222000": diff,
	}

	// Subcase 1: [claude/sonnet, HTTP] -> chunk 0 succeeds on runner, chunk 1
	// fails with rate_limit -> Phase B HTTP covers the remaining uncovered files.
	r := rule.Rule
	r.Actions[0].Models = []ChainModel{{CLI: "claude", Model: "sonnet"}, {ProviderID: ae.providerID(), Model: museModel}}
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r}); err != nil {
		t.Fatal(err)
	}
	ae.llm.answers[museModel] = `{"findings":[]}`
	ae.llm.calls = nil
	ae.llm.prompts = nil

	stop1 := make(chan struct{})
	poller1Done := make(chan struct{})
	go func() {
		defer close(poller1Done)
		jobN := 0
		for {
			select {
			case <-stop1:
				return
			default:
			}
			w, err := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, ae.box)
			if err != nil {
				t.Errorf("poll runner: %v", err)
				return
			}
			if w != nil && w.Job != nil {
				jobN++
				if jobN == 1 {
					if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, w.Job.ID, "done", map[string]any{"structured": map[string]any{"findings": []any{}}}, ""); err != nil {
						t.Errorf("finish runner job: %v", err)
						return
					}
				} else {
					if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, w.Job.ID, "failed", nil, "429 rate limit"); err != nil {
						t.Errorf("finish runner job: %v", err)
						return
					}
				}
				continue
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	ae.pullHook("opened", ForgePR{Number: 71, Title: "Partial runner + HTTP fallback", Author: "robin", HeadRef: "partial-fb", HeadSHA: "aaaa1111000", State: "open", HeadRepo: "me/app"})
	runs := ae.drain()
	close(stop1)
	<-poller1Done

	if len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("partial runner + HTTP runs = %+v, want done", runs)
	}
	if len(ae.llm.calls) == 0 || len(ae.llm.calls) >= 12 {
		t.Fatalf("HTTP fallback calls = %d, want >0 (for uncovered chunks) and <12 (skipping chunk 0 files)", len(ae.llm.calls))
	}
	for _, p := range ae.llm.prompts {
		if strings.Contains(p, "pkg/mod00/handler.go") {
			t.Errorf("HTTP fallback re-sent pkg/mod00/handler.go already covered by runner chunk 0")
		}
	}
	if dropped, diffCut := botRunCoverage(t, ae.s, runs[0].ID); dropped != 0 || diffCut {
		t.Fatalf("partial runner + HTTP coverage = dropped:%d cut:%v, want 0 and false", dropped, diffCut)
	}

	// Subcase 2: [claude/sonnet] only (no HTTP fallback) -> chunk 0 succeeds,
	// chunk 1 fails with 429 rate_limit -> run must defer/retry (errProvidersDown)
	// rather than completing with dropped files.
	r2 := rule.Rule
	r2.Actions[0].Models = []ChainModel{{CLI: "claude", Model: "sonnet"}}
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r2}); err != nil {
		t.Fatal(err)
	}

	stop2 := make(chan struct{})
	poller2Done := make(chan struct{})
	go func() {
		defer close(poller2Done)
		jobN := 0
		for {
			select {
			case <-stop2:
				return
			default:
			}
			w, err := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, ae.box)
			if err != nil {
				t.Errorf("poll runner: %v", err)
				return
			}
			if w != nil && w.Job != nil {
				jobN++
				if jobN == 1 {
					if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, w.Job.ID, "done", map[string]any{"structured": map[string]any{"findings": []any{}}}, ""); err != nil {
						t.Errorf("finish runner job: %v", err)
						return
					}
				} else {
					if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, w.Job.ID, "failed", nil, "429 rate limit"); err != nil {
						t.Errorf("finish runner job: %v", err)
						return
					}
				}
				continue
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	ae.pullHook("opened", ForgePR{Number: 72, Title: "Partial runner no fallback", Author: "robin", HeadRef: "partial-nofb", HeadSHA: "bbbb2222000", State: "open", HeadRepo: "me/app"})
	runs2 := ae.drain()
	close(stop2)
	<-poller2Done

	if len(runs2) != 1 || runs2[0].Status == "done" {
		t.Fatalf("partial runner without fallback runs = %+v, want retry/deferred/error (not done with dropped files)", runs2)
	}
	if reviews := ae.fg.reviewsOn(ae.f, "me/app", 72); len(reviews) != 0 {
		t.Fatalf("partial runner without fallback posted degraded review: %v", reviews)
	}
}

// WP-2862 (audit #6719.2): an alternating chain [HTTP1, Runner1, HTTP2, Runner2]
// must walk all segments on a failed chunk (reaching Runner2 when HTTP1, Runner1,
// and HTTP2 all fail) and must preserve HTTP1 as the primary segment for later
// chunks after a single-chunk failure.
func TestReviewPRAlternatingChainFailover(t *testing.T) {
	ae, _ := runnerChainEnv(t)
	list, _ := ae.s.ListAutomations(ae.ctx, ae.admin, ae.p.Key)
	var rule *Automation
	for _, a := range list {
		if a.Name == "Review pull requests" {
			rule = a
			break
		}
	}
	r := rule.Rule
	r.Actions[0].Models = []ChainModel{
		{ProviderID: ae.providerID(), Model: "http-one"},
		{CLI: "claude", Model: "sonnet"},
		{ProviderID: ae.providerID(), Model: "http-two"},
		{CLI: "opencode"},
	}
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r}); err != nil {
		t.Fatal(err)
	}

	diff, headFiles := makeMultiFileDiff(2, 28_000)
	ae.fg.mu.Lock()
	for k, v := range headFiles {
		ae.fg.files[k] = v
	}
	ae.fg.mu.Unlock()
	ae.diffs = map[string]string{
		"cccc3333000": diff,
		"dddd4444000": diff,
	}

	// Subcase 1: HTTP1, Runner1 (claude), and HTTP2 all fail on chunk 0;
	// Runner2 (opencode) must be invoked on chunk 0 and review the whole PR.
	ae.llm.answers["http-one"] = "!429"
	ae.llm.answers["http-two"] = "!429"
	ae.llm.calls = nil

	stop1 := make(chan struct{})
	poller1Done := make(chan struct{})
	var ocClaims int
	var mu sync.Mutex
	go func() {
		defer close(poller1Done)
		for {
			select {
			case <-stop1:
				return
			default:
			}
			w, err := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, ae.box)
			if err != nil {
				t.Errorf("poll runner: %v", err)
				return
			}
			if w != nil && w.Job != nil {
				var in AgentJob
				if err := json.Unmarshal(w.Job.Input, &in); err != nil {
					t.Errorf("unmarshal agent job: %v", err)
					return
				}
				if in.CLI == "opencode" {
					mu.Lock()
					ocClaims++
					mu.Unlock()
					if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, w.Job.ID, "done", map[string]any{"structured": map[string]any{"findings": []any{}}}, ""); err != nil {
						t.Errorf("finish runner job: %v", err)
						return
					}
				} else {
					if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, w.Job.ID, "failed", nil, "429 rate limit"); err != nil {
						t.Errorf("finish runner job: %v", err)
						return
					}
				}
				continue
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	ae.pullHook("opened", ForgePR{Number: 81, Title: "Alternating reaches Runner2", Author: "robin", HeadRef: "alt-r2", HeadSHA: "cccc3333000", State: "open", HeadRepo: "me/app"})
	runs := ae.drain()
	close(stop1)
	<-poller1Done

	if len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("alternating Runner2 runs = %+v, want done", runs)
	}
	mu.Lock()
	gotOC := ocClaims
	mu.Unlock()
	if gotOC != 1 {
		t.Fatalf("Runner2 (opencode) claims = %d, want 1", gotOC)
	}
	if dropped, diffCut := botRunCoverage(t, ae.s, runs[0].ID); dropped != 0 || diffCut {
		t.Fatalf("alternating Runner2 coverage = dropped:%d cut:%v, want 0 and false", dropped, diffCut)
	}

	// Subcase 2: on chunk 0, HTTP1 fails once and Runner1 fails, HTTP2 succeeds;
	// on chunk 1, HTTP1 must still be tried first (not dropped after chunk 0).
	var httpOneCalls int
	origLLM := ae.s.LLM
	ae.s.LLM = &alternatingSeqLLM{
		scriptLLM: ae.llm,
		onComplete: func(model string) (string, bool) {
			if model == "http-one" {
				httpOneCalls++
				if httpOneCalls == 1 {
					return "!429", true
				}
				return `{"findings":[]}`, true
			}
			if model == "http-two" {
				return `{"findings":[]}`, true
			}
			return "!429", true
		},
	}
	t.Cleanup(func() { ae.s.LLM = origLLM })

	stop2 := make(chan struct{})
	poller2Done := make(chan struct{})
	var claudeClaims int
	go func() {
		defer close(poller2Done)
		for {
			select {
			case <-stop2:
				return
			default:
			}
			w, err := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, ae.box)
			if err != nil {
				t.Errorf("poll runner: %v", err)
				return
			}
			if w != nil && w.Job != nil {
				mu.Lock()
				claudeClaims++
				mu.Unlock()
				if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, w.Job.ID, "failed", nil, "429 rate limit"); err != nil {
					t.Errorf("finish runner job: %v", err)
					return
				}
				continue
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	ae.pullHook("opened", ForgePR{Number: 82, Title: "Alternating keeps HTTP1", Author: "robin", HeadRef: "alt-http1", HeadSHA: "dddd4444000", State: "open", HeadRepo: "me/app"})
	runs2 := ae.drain()
	close(stop2)
	<-poller2Done

	if len(runs2) != 1 || runs2[0].Status != "done" {
		t.Fatalf("alternating HTTP1 recovery runs = %+v, want done", runs2)
	}
	if httpOneCalls != 2 {
		t.Fatalf("HTTP1 calls = %d, want 2 (tried on chunk 0 and again on chunk 1)", httpOneCalls)
	}
	mu.Lock()
	gotClaude := claudeClaims
	mu.Unlock()
	if gotClaude != 1 {
		t.Fatalf("Runner1 (claude) claims = %d, want 1", gotClaude)
	}
	if dropped, diffCut := botRunCoverage(t, ae.s, runs2[0].ID); dropped != 0 || diffCut {
		t.Fatalf("alternating HTTP1 recovery coverage = dropped:%d cut:%v, want 0 and false", dropped, diffCut)
	}
}

// WP-2862 (audit #6719.3): when an earlier HTTP chunk fails (leaving its files
// uncovered) and a later chunk triggers localReviewFallback, the runner must
// receive the uncovered files from the earlier failed chunk too.
func TestReviewPRMidStreamFallbackIncludesEarlierUncoveredFailedChunk(t *testing.T) {
	clearModelLists(t)
	oldPoll := runnerPollEvery
	runnerPollEvery = 5 * time.Millisecond
	t.Cleanup(func() { runnerPollEvery = oldPoll })

	pe := newPREnv(t, "forgejo")
	var mu sync.Mutex
	chatCalls := 0
	var boxID int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "review", "free": true}}})
		case "/v1/key":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "k", "policy": map[string]any{"limits": map[string]any{"rpd": 20000}}, "usage": map[string]any{"day_requests": 100}})
		default:
			mu.Lock()
			chatCalls++
			n := chatCalls
			mu.Unlock()
			if n <= 2 {
				// Chunk 0 (and its failedMidStream retry) fail with bad_output
				// while no runner is online yet, leaving chunk 0 uncovered so
				// reviewPR advances to chunk 1 with covered[0] == false.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model":   "review-model",
					"choices": []map[string]any{{"message": map[string]any{"content": "not valid json"}}},
				})
				return
			}
			// Register an online runner before chunk 1 fails with 503 so
			// localReviewFallback activates mid-stream on chunk 1.
			mu.Lock()
			if boxID == 0 {
				if box, rerr := pe.s.RegisterRunner(pe.ctx, pe.admin, RunnerRegistration{
					Name:     "uncovered-box",
					CLIs:     []RunnerCLI{{Name: "opencode"}},
					Features: []string{FeatureConfine, FeatureOpenLLMs, FeatureReviewDiff},
				}); rerr == nil {
					boxID = box.ID
				}
			}
			mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"nothing at the quality bar","type":"api_error","code":"no_model_at_bar"}}`))
		}
	}))
	t.Cleanup(srv.Close)

	pe.s.LLM = gatewayClient()
	if err := pe.s.EnsureLLMGateway(pe.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "review", pe.s.gatewayID(pe.ctx), "review", nil); err != nil {
		t.Fatal(err)
	}

	diff, headFiles := makeMultiFileDiff(2, 28_000)
	pe.fg.mu.Lock()
	for k, v := range headFiles {
		pe.fg.files[k] = v
	}
	pe.fg.mu.Unlock()
	pe.diffs = map[string]string{"eeee5555000": diff}

	stop := make(chan struct{})
	claimsCh := make(chan []*RunnerClaim, 1)
	go func() {
		var claims []*RunnerClaim
		defer func() { claimsCh <- claims }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			mu.Lock()
			bid := boxID
			mu.Unlock()
			if bid == 0 {
				time.Sleep(5 * time.Millisecond)
				continue
			}
			zero := 0.0
			w, err := pe.s.RunnerPoll(pe.ctx, pe.admin, RunnerPoll{Runner: bid, Wait: &zero})
			if err == nil && w != nil && w.Job != nil {
				claims = append(claims, w.Job)
				resJSON, _ := json.Marshal(map[string]any{"structured": map[string]any{"findings": []any{}}})
				_, _ = pe.s.FinishRunnerJob(pe.ctx, pe.admin, w.Job.ID, RunnerFinish{State: "done", Result: resJSON})
				continue
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	pe.pullHook("opened", ForgePR{
		Number:   83,
		Title:    "Uncovered chunk 0 recovery",
		Author:   pe.admin.User.Username,
		HeadRef:  "uncovered-ch0",
		HeadRepo: "me/app",
		HeadSHA:  "eeee5555000",
		State:    "open",
	})
	runs := pe.drain()
	close(stop)
	claims := <-claimsCh

	if len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("runs = %+v, want done", runs)
	}
	mu.Lock()
	gotChatCalls := chatCalls
	mu.Unlock()
	if gotChatCalls < 3 {
		t.Fatalf("chatCalls = %d, want >= 3 (chunk 0 failed + chunk 1 triggered failover)", gotChatCalls)
	}
	if len(claims) != 1 {
		t.Fatalf("claims = %d, want 1 unified fallback job", len(claims))
	}
	var aj AgentJob
	if err := json.Unmarshal(claims[0].Input, &aj); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		want := fmt.Sprintf("pkg/mod%02d/handler.go", i)
		if !strings.Contains(aj.Prompt, want) {
			t.Errorf("fallback runner prompt omitted uncovered file %s", want)
		}
	}
	if dropped, diffCut := botRunCoverage(t, pe.s, runs[0].ID); dropped != 0 || diffCut {
		t.Fatalf("coverage = dropped:%d cut:%v, want 0 and false", dropped, diffCut)
	}
}

// WP-2862 (audit #6719.4): reviewPrompt must preserve newlines and bullet lists
// in focus, intent, history, and churn for HTTP reviewers (not flatten them via
// excerpt()), and reviewPromptForRunner must preserve newlines while keeping
// closing </untrusted> tags on their own line even when truncated.
func TestReviewPromptPreservesMultilineSections(t *testing.T) {
	pr := &ForgePR{Title: "Multiline test", Body: "Line 1\nLine 2"}
	focus := "- Check auth\n- Check error paths"
	intent := "Task WP-1:\n- item A\n- item B\n"
	history := "- internal/core/pulls.go: hotspot\n- internal/core/review.go: co-changes\n"
	churn := "Round 1:\n- finding A\nRound 2:\n- finding B\n"
	ch := reviewChunk{text: "+ 1| ok\n"}

	httpPrompt := reviewPrompt(pr, "", focus, "", intent, history, churn, ch, 1, 1, strategyDiff, nil, 0)
	for name, want := range map[string]string{
		"focus":   focus,
		"intent":  intent + "</untrusted>\n",
		"history": history,
		"churn":   churn + "</untrusted>\n",
	} {
		if !strings.Contains(httpPrompt, want) {
			t.Errorf("reviewPrompt flattened or corrupted %s; missing %q", name, want)
		}
	}

	runnerPrompt := reviewPromptForRunner(pr, "", focus, "", intent, history, churn, "", ch, 1, 1)
	for name, want := range map[string]string{
		"focus":   focus,
		"intent":  intent + "</untrusted>\n",
		"history": history,
		"churn":   churn + "</untrusted>\n",
	} {
		if !strings.Contains(runnerPrompt, want) {
			t.Errorf("reviewPromptForRunner flattened or corrupted %s; missing %q", name, want)
		}
	}

	longIntent := strings.Repeat("- bullet line\n", 1000)
	truncPrompt := reviewPromptForRunner(pr, "", "", "", longIntent, "", "", "", ch, 1, 1)
	if !strings.Contains(truncPrompt, "…\n</untrusted>\n") {
		t.Errorf("truncated runner intent did not keep </untrusted> on its own line")
	}
}

// WP-2862 (audit #6805.1): a failed runner-only extra reviewer must not discard
// another reviewer's HTTP review when chunkDiff deterministically drops files
// past reviewMaxChunks (16), nor turn a non-outage HTTP chunk failure into
// errProvidersDown.
func TestReviewPRFailedRunnerSlotDoesNotDiscardLargeHTTPReview(t *testing.T) {
	ae, _ := runnerChainEnv(t)
	// Register a FeatureReviewDiff-capable runner so Phase A plans all 18 files
	// into a single runner chunk (including files past chunkDiff's 16-chunk cap).
	rdBox, err := ae.s.RegisterRunner(ae.ctx, ae.admin, RunnerRegistration{
		Name:     "claude-reviewdiff",
		CLIs:     []RunnerCLI{{Name: "claude"}},
		Features: []string{FeatureConfine, FeatureReviewDiff},
	})
	if err != nil {
		t.Fatal(err)
	}
	list, err := ae.s.ListAutomations(ae.ctx, ae.admin, ae.p.Key)
	if err != nil {
		t.Fatal(err)
	}
	var rule *Automation
	for _, a := range list {
		if a.Name == "Review pull requests" {
			rule = a
			break
		}
	}
	if rule == nil {
		t.Fatal("no review rule")
	}
	r := rule.Rule
	r.Actions[0].Models = []ChainModel{{ProviderID: ae.providerID(), Model: museModel}}
	r.Actions[0].Extra = map[string]any{
		"second_models": []any{map[string]any{"cli": "claude", "model": "sonnet"}},
	}
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r}); err != nil {
		t.Fatal(err)
	}

	largeDiff, largeHead := makeMultiFileDiff(18, 28_000)
	if chunks, dropped := chunkDiff(splitDiff(largeDiff)); len(chunks) != reviewMaxChunks || len(dropped) != 2 {
		t.Fatalf("precondition failed: chunkDiff produced %d chunks, %d dropped (want %d, 2)", len(chunks), len(dropped), reviewMaxChunks)
	}
	smallDiff, smallHead := makeMultiFileDiff(2, 28_000)
	if chunks, dropped := chunkDiff(splitDiff(smallDiff)); len(chunks) != 2 || len(dropped) != 0 {
		t.Fatalf("precondition failed: small chunkDiff produced %d chunks, %d dropped (want 2, 0)", len(chunks), len(dropped))
	}
	ae.fg.mu.Lock()
	for k, v := range largeHead {
		ae.fg.files[k] = v
	}
	for k, v := range smallHead {
		ae.fg.files[k] = v
	}
	ae.fg.mu.Unlock()
	ae.diffs = map[string]string{
		"aaaa1818181": largeDiff,
		"bbbb1818181": largeDiff,
		"cccc0202020": smallDiff,
	}

	// Subcase 1: Fork PR -> extra runner-only slot is unavailable via fork gate
	// across all 18 files; primary HTTP reviewer succeeds on all 16 chunks.
	ae.llm.answers[museModel] = `{"findings":[]}`
	ae.pullHook("opened", ForgePR{
		Number:   91,
		Title:    "Large fork PR with runner extra reviewer",
		Author:   "robin",
		HeadRef:  "fork-large",
		HeadSHA:  "aaaa1818181",
		State:    "open",
		HeadRepo: "stranger/app",
	})
	runs := ae.drain()
	if len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("fork PR runs = %+v, want single done run", runs)
	}
	if dropped, diffCut := botRunCoverage(t, ae.s, runs[0].ID); dropped != 2 || diffCut {
		t.Fatalf("fork PR coverage = dropped:%d cut:%v, want 2 and false", dropped, diffCut)
	}
	if reviews := ae.fg.reviewsOn(ae.f, "me/app", 91); len(reviews) != 1 {
		t.Fatalf("fork PR reviews = %d, want 1 posted HTTP review", len(reviews))
	}
	var carryCount int
	if err := ae.s.db.R.QueryRow(`SELECT count(*) FROM reviewed_heads WHERE head_sha = 'aaaa1818181'`).Scan(&carryCount); err != nil {
		t.Fatal(err)
	}
	if carryCount != 1 {
		t.Fatalf("fork PR reviewed_heads count = %d, want 1 (cap-dropped files carry with failedChunks=0)", carryCount)
	}

	// Subcase 2: Member PR -> extra runner-only slot fails with 429 rate limit
	// across all 18 files; primary HTTP reviewer succeeds on all 16 chunks.
	stop := make(chan struct{})
	pollerDone := make(chan struct{})
	go func() {
		defer close(pollerDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, box := range []*Runner{rdBox, ae.box} {
				w, err := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, box)
				if err != nil {
					t.Errorf("poll runner: %v", err)
					return
				}
				if w != nil && w.Job != nil {
					if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, w.Job.ID, "failed", nil, "429 rate limit"); err != nil {
						t.Errorf("finish runner job: %v", err)
						return
					}
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	ae.pullHook("opened", ForgePR{
		Number:   92,
		Title:    "Large member PR with rate-limited runner extra reviewer",
		Author:   "robin",
		HeadRef:  "member-large",
		HeadSHA:  "bbbb1818181",
		State:    "open",
		HeadRepo: "me/app",
	})
	runs2 := ae.drain()
	close(stop)
	<-pollerDone
	if len(runs2) != 1 || runs2[0].Status != "done" {
		t.Fatalf("rate-limited runner runs = %+v, want single done run", runs2)
	}
	if dropped, diffCut := botRunCoverage(t, ae.s, runs2[0].ID); dropped != 2 || diffCut {
		t.Fatalf("rate-limited runner coverage = dropped:%d cut:%v, want 2 and false", dropped, diffCut)
	}
	if reviews := ae.fg.reviewsOn(ae.f, "me/app", 92); len(reviews) != 1 {
		t.Fatalf("rate-limited runner reviews = %d, want 1 posted HTTP review", len(reviews))
	}

	// Subcase 3: Small 2-chunk fork PR -> extra runner-only slot is unavailable
	// (providersDown), primary HTTP answers chunk 0 and returns invalid JSON on
	// chunk 1 (not providersDown). Must finish done with 1 dropped file rather
	// than deferring as errProvidersDown.
	var chunkCalls int
	ae.s.LLM = &alternatingSeqLLM{
		scriptLLM: ae.llm,
		onComplete: func(model string) (string, bool) {
			chunkCalls++
			if chunkCalls == 1 {
				return `{"findings":[]}`, true
			}
			return `not json`, true
		},
	}
	ae.pullHook("opened", ForgePR{
		Number:   93,
		Title:    "Small fork PR with HTTP parse error on chunk 2",
		Author:   "robin",
		HeadRef:  "fork-small-bad-json",
		HeadSHA:  "cccc0202020",
		State:    "open",
		HeadRepo: "stranger/app",
	})
	runs3 := ae.drain()
	if len(runs3) != 1 || runs3[0].Status != "done" {
		t.Fatalf("partial HTTP parse error runs = %+v, want single done run", runs3)
	}
	if dropped, diffCut := botRunCoverage(t, ae.s, runs3[0].ID); dropped != 1 || diffCut {
		t.Fatalf("partial HTTP parse error coverage = dropped:%d cut:%v, want 1 and false", dropped, diffCut)
	}
	var badCarryCount int
	if err := ae.s.db.R.QueryRow(`SELECT count(*) FROM reviewed_heads WHERE head_sha = 'cccc0202020'`).Scan(&badCarryCount); err != nil {
		t.Fatal(err)
	}
	if badCarryCount != 0 {
		t.Fatalf("partial HTTP parse error reviewed_heads count = %d, want 0 (failed chunk must not carry)", badCarryCount)
	}
}

func makeSizedFilesDiff(sizes []int) (string, map[string]string) {
	var diff strings.Builder
	files := make(map[string]string, len(sizes))
	for i, bodyBytes := range sizes {
		pad := strings.Repeat("a", max(1, bodyBytes-120))
		path := fmt.Sprintf("pkg/mod%02d/handler.go", i)
		line2 := fmt.Sprintf("var payload%02d = %q", i, pad)
		line3 := fmt.Sprintf("func Handle%02d() int { return %d }", i, i)
		head := "package mod\n" + line2 + "\n" + line3 + "\n"
		files[path] = head
		fmt.Fprintf(&diff, "diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1,3 @@\n+package mod\n+%s\n+%s\n",
			path, path, path, line2, line3)
	}
	return diff.String(), files
}

// WP-2862 (c12353 + sibling cap-drop early exits): a file cap-dropped by a
// runner plan (e.g. >runnerReviewDiffMax) must NOT cause Phase B or chain
// fallback to break early or clear remaining HTTP segments while HTTP can still
// review that file.
func TestReviewPRRunnerCapDropStillTriesHTTPChunks(t *testing.T) {
	ae, _ := runnerChainEnv(t)
	rdBox, err := ae.s.RegisterRunner(ae.ctx, ae.admin, RunnerRegistration{
		Name:     "claude-reviewdiff-cap",
		CLIs:     []RunnerCLI{{Name: "claude"}},
		Features: []string{FeatureConfine, FeatureReviewDiff},
	})
	if err != nil {
		t.Fatal(err)
	}
	list, err := ae.s.ListAutomations(ae.ctx, ae.admin, ae.p.Key)
	if err != nil {
		t.Fatal(err)
	}
	var rule *Automation
	for _, a := range list {
		if a.Name == "Review pull requests" {
			rule = a
			break
		}
	}
	if rule == nil {
		t.Fatal("no review rule")
	}

	// 3 files: mod00 (28 KB), mod01 (2.1 MB -> exceeds runnerReviewDiffMax so
	// planRunnerReview cap-drops it while chunkDiff includes it truncated),
	// mod02 (28 KB).
	diff3, head3 := makeSizedFilesDiff([]int{28_000, runnerReviewDiffMax + 100_000, 28_000})
	if chs, dr := chunkDiff(splitDiff(diff3)); len(chs) != 3 || len(dr) != 0 {
		t.Fatalf("precondition failed: diff3 chunkDiff = %d chunks, %d dropped (want 3, 0)", len(chs), len(dr))
	}
	if pl := planRunnerReview(splitDiff(diff3), 160<<10, true); len(pl.dropped) != 1 || pl.dropped[0] != "pkg/mod01/handler.go" {
		t.Fatalf("precondition failed: diff3 planRunnerReview dropped = %v, want [pkg/mod01/handler.go]", pl.dropped)
	}

	// 2 files: mod00 (2.1 MB -> cap-dropped by runner), mod01 (28 KB -> planned).
	diff2, head2 := makeSizedFilesDiff([]int{runnerReviewDiffMax + 100_000, 28_000})
	if chs, dr := chunkDiff(splitDiff(diff2)); len(chs) != 2 || len(dr) != 0 {
		t.Fatalf("precondition failed: diff2 chunkDiff = %d chunks, %d dropped (want 2, 0)", len(chs), len(dr))
	}
	if pl := planRunnerReview(splitDiff(diff2), 160<<10, true); len(pl.dropped) != 1 || pl.dropped[0] != "pkg/mod00/handler.go" {
		t.Fatalf("precondition failed: diff2 planRunnerReview dropped = %v, want [pkg/mod00/handler.go]", pl.dropped)
	}

	ae.fg.mu.Lock()
	for k, v := range head3 {
		ae.fg.files[k] = v
	}
	for k, v := range head2 {
		ae.fg.files[k] = v
	}
	ae.fg.mu.Unlock()
	ae.diffs = map[string]string{
		"cap11111111": diff3,
		"cap22222222": diff3,
		"cap33333333": diff2,
	}

	startRunnerPoller := func() (stop func()) {
		stopCh := make(chan struct{})
		doneCh := make(chan struct{})
		go func() {
			defer close(doneCh)
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				for _, box := range []*Runner{rdBox, ae.box} {
					w, err := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, box)
					if err != nil {
						t.Errorf("poll runner: %v", err)
						return
					}
					if w != nil && w.Job != nil {
						if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, w.Job.ID, "done", map[string]any{"structured": map[string]any{"findings": []any{}}}, ""); err != nil {
							t.Errorf("finish runner job: %v", err)
							return
						}
					}
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		return func() {
			close(stopCh)
			<-doneCh
		}
	}

	// Subcase 1 (c12353): Phase A runner slot covers mod00+mod02 and cap-drops
	// mod01; Phase B HTTP slot fails on chunk 0 (mod00) and succeeds on chunk 1
	// (mod01). Must not break out of Phase B on chunk 0.
	r1 := rule.Rule
	r1.Actions[0].Models = []ChainModel{{ProviderID: ae.providerID(), Model: museModel}}
	r1.Actions[0].Extra = map[string]any{
		"second_models": []any{map[string]any{"cli": "claude", "model": "sonnet"}},
	}
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r1}); err != nil {
		t.Fatal(err)
	}
	var sub1Calls int
	origLLM := ae.s.LLM
	ae.s.LLM = &alternatingSeqLLM{
		scriptLLM: ae.llm,
		onComplete: func(model string) (string, bool) {
			sub1Calls++
			if sub1Calls == 1 {
				return "!429", true
			}
			return `{"findings":[]}`, true
		},
	}
	t.Cleanup(func() { ae.s.LLM = origLLM })

	stop1 := startRunnerPoller()
	ae.pullHook("opened", ForgePR{Number: 101, Title: "Phase B continues after chunk 0 fail", Author: "robin", HeadRef: "cap-sub1", HeadSHA: "cap11111111", State: "open", HeadRepo: "me/app"})
	runs1 := ae.drain()
	stop1()
	if len(runs1) != 1 || runs1[0].Status != "done" {
		t.Fatalf("subcase 1 runs = %+v, want done", runs1)
	}
	if sub1Calls < 2 {
		t.Fatalf("subcase 1 HTTP calls = %d, want >= 2 (must not break after chunk 0)", sub1Calls)
	}
	if dropped, _ := botRunCoverage(t, ae.s, runs1[0].ID); dropped != 0 {
		t.Fatalf("subcase 1 dropped = %d, want 0 (HTTP chunk 1 should cover runner-cap-dropped mod01)", dropped)
	}

	// Subcase 2: Single slot [claude/sonnet, HTTP] -> Phase A runner covers
	// mod00+mod02 and cap-drops mod01. Must advance to Phase B HTTP fallback to
	// cover mod01 instead of wiping slotSegs[0].
	r2 := rule.Rule
	r2.Actions[0].Models = []ChainModel{{CLI: "claude", Model: "sonnet"}, {ProviderID: ae.providerID(), Model: museModel}}
	r2.Actions[0].Extra = nil
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r2}); err != nil {
		t.Fatal(err)
	}
	var sub2Calls int
	ae.s.LLM = &alternatingSeqLLM{
		scriptLLM: ae.llm,
		onComplete: func(model string) (string, bool) {
			sub2Calls++
			return `{"findings":[]}`, true
		},
	}

	stop2 := startRunnerPoller()
	ae.pullHook("opened", ForgePR{Number: 102, Title: "Lead runner cap-drop advances to HTTP", Author: "robin", HeadRef: "cap-sub2", HeadSHA: "cap22222222", State: "open", HeadRepo: "me/app"})
	runs2 := ae.drain()
	stop2()
	if len(runs2) != 1 || runs2[0].Status != "done" {
		t.Fatalf("subcase 2 runs = %+v, want done", runs2)
	}
	if sub2Calls != 1 {
		t.Fatalf("subcase 2 HTTP calls = %d, want 1 (only uncovered mod01 chunk)", sub2Calls)
	}
	if dropped, _ := botRunCoverage(t, ae.s, runs2[0].ID); dropped != 0 {
		t.Fatalf("subcase 2 dropped = %d, want 0", dropped)
	}

	// Subcase 3: Alternating slot [http-one, claude/sonnet, http-two] on diff2
	// (mod00 > 2 MB cap-dropped by runner, mod01 28 KB covered by runner).
	// On chunk 0 (mod00), http-one fails, claude/sonnet covers mod01 and
	// cap-drops mod00 -> must continue fallback loop to http-two for mod00.
	r3 := rule.Rule
	r3.Actions[0].Models = []ChainModel{
		{ProviderID: ae.providerID(), Model: "http-one"},
		{CLI: "claude", Model: "sonnet"},
		{ProviderID: ae.providerID(), Model: "http-two"},
	}
	r3.Actions[0].Extra = nil
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r3}); err != nil {
		t.Fatal(err)
	}
	var httpTwoCalls int
	ae.s.LLM = &alternatingSeqLLM{
		scriptLLM: ae.llm,
		onComplete: func(model string) (string, bool) {
			if model == "http-two" {
				httpTwoCalls++
				return `{"findings":[]}`, true
			}
			return "!429", true
		},
	}

	stop3 := startRunnerPoller()
	ae.pullHook("opened", ForgePR{Number: 103, Title: "Trailing runner cap-drop reaches HTTP2", Author: "robin", HeadRef: "cap-sub3", HeadSHA: "cap33333333", State: "open", HeadRepo: "me/app"})
	runs3 := ae.drain()
	stop3()
	if len(runs3) != 1 || runs3[0].Status != "done" {
		t.Fatalf("subcase 3 runs = %+v, want done", runs3)
	}
	if httpTwoCalls != 1 {
		t.Fatalf("subcase 3 http-two calls = %d, want 1 (must review runner-cap-dropped mod00)", httpTwoCalls)
	}
	if dropped, _ := botRunCoverage(t, ae.s, runs3[0].ID); dropped != 0 {
		t.Fatalf("subcase 3 dropped = %d, want 0", dropped)
	}
}

// WP-2862: localReviewFallback cap-dropping a file (>runnerReviewDiffMax) must
// not break out of the Phase B loop when HTTP can still review that file on a
// later chunk.
func TestReviewPRLocalFallbackCapDropStillTriesLaterHTTPChunk(t *testing.T) {
	clearModelLists(t)
	oldPoll := runnerPollEvery
	runnerPollEvery = 5 * time.Millisecond
	t.Cleanup(func() { runnerPollEvery = oldPoll })

	pe := newPREnv(t, "forgejo")
	var mu sync.Mutex
	chatCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "review", "free": true}}})
		case "/v1/key":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "k", "policy": map[string]any{"limits": map[string]any{"rpd": 20000}}, "usage": map[string]any{"day_requests": 100}})
		default:
			mu.Lock()
			chatCalls++
			n := chatCalls
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"transient","type":"api_error","code":"server"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model":   "review-model",
				"choices": []map[string]any{{"message": map[string]any{"content": `{"findings":[]}`}}},
			})
		}
	}))
	t.Cleanup(srv.Close)

	pe.s.LLM = gatewayClient()
	if err := pe.s.EnsureLLMGateway(pe.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "review", pe.s.gatewayID(pe.ctx), "review", nil); err != nil {
		t.Fatal(err)
	}
	box, err := pe.s.RegisterRunner(pe.ctx, pe.admin, RunnerRegistration{
		Name:     "fb-cap-box",
		CLIs:     []RunnerCLI{{Name: "opencode"}},
		Features: []string{FeatureConfine, FeatureOpenLLMs, FeatureReviewDiff},
	})
	if err != nil {
		t.Fatal(err)
	}

	diff3, head3 := makeSizedFilesDiff([]int{28_000, runnerReviewDiffMax + 100_000, 28_000})
	pe.fg.mu.Lock()
	for k, v := range head3 {
		pe.fg.files[k] = v
	}
	pe.fg.mu.Unlock()
	pe.diffs = map[string]string{"cap44444444": diff3}

	stop := make(chan struct{})
	pollerDone := make(chan struct{})
	go func() {
		defer close(pollerDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			w, err := pollRunnerNoFatal(pe.ctx, pe.s, pe.admin, box)
			if err != nil {
				t.Errorf("poll runner: %v", err)
				return
			}
			if w != nil && w.Job != nil {
				if err := finishRunnerNoFatal(pe.ctx, pe.s, pe.admin, w.Job.ID, "done", map[string]any{"structured": map[string]any{"findings": []any{}}}, ""); err != nil {
					t.Errorf("finish runner job: %v", err)
					return
				}
				continue
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	pe.pullHook("opened", ForgePR{
		Number:   104,
		Title:    "Local fallback cap-drop continues to HTTP chunk 1",
		Author:   pe.admin.User.Username,
		HeadRef:  "cap-fb",
		HeadRepo: "me/app",
		HeadSHA:  "cap44444444",
		State:    "open",
	})
	runs := pe.drain()
	close(stop)
	<-pollerDone

	if len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("runs = %+v, want done", runs)
	}
	mu.Lock()
	gotCalls := chatCalls
	mu.Unlock()
	if gotCalls < 2 {
		t.Fatalf("chatCalls = %d, want >= 2 (chunk 0 failed + chunk 1 covered mod01)", gotCalls)
	}
	if dropped, _ := botRunCoverage(t, pe.s, runs[0].ID); dropped != 0 {
		t.Fatalf("coverage dropped = %d, want 0", dropped)
	}
}

// WP-2862: an HTTP slot that answers zero chunks in Phase B must not mark
// files past reviewMaxChunks as capDropped and swallow a runner slot's 429
// failure on those tail files.
func TestReviewPRUnansweredHTTPSlotDoesNotCapDropTailFiles(t *testing.T) {
	ae, _ := runnerChainEnv(t) // pre-FeatureReviewDiff runner
	list, err := ae.s.ListAutomations(ae.ctx, ae.admin, ae.p.Key)
	if err != nil {
		t.Fatal(err)
	}
	var rule *Automation
	for _, a := range list {
		if a.Name == "Review pull requests" {
			rule = a
			break
		}
	}
	if rule == nil {
		t.Fatal("no review rule")
	}

	// 18 files of 33 KB each:
	// - chunkDiff (35 KB target, max 16 chunks) puts files 0..15 in 16 chunks
	//   and drops files 16..17.
	// - pre-FeatureReviewDiff planRunnerReview (~160 KB inlineBudget) puts
	//   4 files per chunk: chunks 0..3 cover 0..15, chunk 4 covers ONLY 16..17.
	diff, headFiles := makeMultiFileDiff(18, 33_000)
	if chs, dr := chunkDiff(splitDiff(diff)); len(chs) != reviewMaxChunks || len(dr) != 2 {
		t.Fatalf("precondition failed: chunkDiff = %d chunks, %d dropped (want %d, 2)", len(chs), len(dr), reviewMaxChunks)
	}
	ae.fg.mu.Lock()
	for k, v := range headFiles {
		ae.fg.files[k] = v
	}
	ae.fg.mu.Unlock()
	ae.diffs = map[string]string{"cap55555555": diff}

	r := rule.Rule
	r.Actions[0].Models = []ChainModel{{ProviderID: ae.providerID(), Model: museModel}}
	r.Actions[0].Extra = map[string]any{
		"second_models": []any{map[string]any{"cli": "claude", "model": "sonnet"}},
	}
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r}); err != nil {
		t.Fatal(err)
	}
	// HTTP slot fails every chunk with 429 (0 HTTP answers).
	ae.llm.answers[museModel] = "!429"

	stop := make(chan struct{})
	pollerDone := make(chan struct{})
	go func() {
		defer close(pollerDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			w, err := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, ae.box)
			if err != nil {
				t.Errorf("poll runner: %v", err)
				return
			}
			if w != nil && w.Job != nil {
				var in AgentJob
				if err := json.Unmarshal(w.Job.Input, &in); err != nil {
					t.Errorf("unmarshal agent job: %v", err)
					return
				}
				// Fail only the tail chunk containing files 16..17 (not in HTTP chunks).
				if strings.Contains(in.Prompt, "pkg/mod16/handler.go") || strings.Contains(in.Prompt, "pkg/mod17/handler.go") {
					if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, w.Job.ID, "failed", nil, "429 rate limit"); err != nil {
						t.Errorf("finish runner job: %v", err)
						return
					}
				} else {
					if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, w.Job.ID, "done", map[string]any{"structured": map[string]any{"findings": []any{}}}, ""); err != nil {
						t.Errorf("finish runner job: %v", err)
						return
					}
				}
				continue
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	ae.pullHook("opened", ForgePR{
		Number:   105,
		Title:    "Unanswered HTTP must not cap-drop tail runner 429",
		Author:   "robin",
		HeadRef:  "cap-no-http",
		HeadSHA:  "cap55555555",
		State:    "open",
		HeadRepo: "me/app",
	})
	runs := ae.drain()
	close(stop)
	<-pollerDone

	if len(runs) != 1 || runs[0].Status == "done" {
		t.Fatalf("runs = %+v, want deferred/retry (not done with silently dropped tail files)", runs)
	}
	if reviews := ae.fg.reviewsOn(ae.f, "me/app", 105); len(reviews) != 0 {
		t.Fatalf("posted degraded review despite 0 HTTP answers and runner 429 on tail files: %v", reviews)
	}
}

// WP-2862 (audit #6896.1 + sibling partial-HTTP/early-break paths): answering
// only a subset of Phase B HTTP chunks must NOT mark files past reviewMaxChunks
// as capDropped and swallow a runner's 429 on those tail files.
func TestReviewPRPartialHTTPDoesNotCapDropTailFiles(t *testing.T) {
	ae, _ := runnerChainEnv(t) // pre-FeatureReviewDiff runner (ae.box)
	list, err := ae.s.ListAutomations(ae.ctx, ae.admin, ae.p.Key)
	if err != nil {
		t.Fatal(err)
	}
	var rule *Automation
	for _, a := range list {
		if a.Name == "Review pull requests" {
			rule = a
			break
		}
	}
	if rule == nil {
		t.Fatal("no review rule")
	}

	// 18 files of 33 KB each:
	// - chunkDiff plans files 0..15 (16 chunks) and drops files 16..17.
	// - pre-FeatureReviewDiff planRunnerReview packs 4 files per chunk:
	//   chunks 0..3 cover 0..15, chunk 4 covers 16..17.
	diff, headFiles := makeMultiFileDiff(18, 33_000)
	if chs, dr := chunkDiff(splitDiff(diff)); len(chs) != reviewMaxChunks || len(dr) != 2 {
		t.Fatalf("precondition failed: chunkDiff = %d chunks, %d dropped (want %d, 2)", len(chs), len(dr), reviewMaxChunks)
	}
	ae.fg.mu.Lock()
	for k, v := range headFiles {
		ae.fg.files[k] = v
	}
	ae.fg.mu.Unlock()
	ae.diffs = map[string]string{
		"part1111111": diff,
		"part2222222": diff,
		"part3333333": diff,
		"part4444444": diff,
		"part5555555": diff,
	}

	origLLM := ae.s.LLM
	t.Cleanup(func() { ae.s.LLM = origLLM })

	// Subcase 1 (6896.1 exact repro): pre-FeatureReviewDiff runner covers
	// chunks 0..3 (0..15) and fails chunk 4 (16..17) with 429; HTTP answers
	// chunk 0 and fails chunks 1..15 with 429. Neither slot completed its plan,
	// so the run must defer/retry instead of finishing done with capDropped tail.
	r1 := rule.Rule
	r1.Actions[0].Models = []ChainModel{{ProviderID: ae.providerID(), Model: museModel}}
	r1.Actions[0].Extra = map[string]any{
		"second_models": []any{map[string]any{"cli": "claude", "model": "sonnet"}},
	}
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r1}); err != nil {
		t.Fatal(err)
	}
	var sub1Calls int
	ae.s.LLM = &alternatingSeqLLM{
		scriptLLM: ae.llm,
		onComplete: func(model string) (string, bool) {
			sub1Calls++
			if sub1Calls == 1 {
				return `{"findings":[]}`, true
			}
			return "!429", true
		},
	}
	runWithPoller := func(boxes []*Runner, handle func(in AgentJob) (string, map[string]any, string), pr ForgePR) []*BotRun {
		stop := make(chan struct{})
		pollerDone := make(chan struct{})
		go func() {
			defer close(pollerDone)
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, box := range boxes {
					w, err := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, box)
					if err != nil {
						t.Errorf("poll runner: %v", err)
						return
					}
					if w != nil && w.Job != nil {
						var in AgentJob
						if err := json.Unmarshal(w.Job.Input, &in); err != nil {
							t.Errorf("unmarshal agent job: %v", err)
							return
						}
						state, res, errText := handle(in)
						if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, w.Job.ID, state, res, errText); err != nil {
							t.Errorf("finish runner job: %v", err)
							return
						}
					}
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		ae.pullHook("opened", pr)
		runs := ae.drain()
		close(stop)
		<-pollerDone
		return runs
	}

	runs1 := runWithPoller([]*Runner{ae.box}, func(in AgentJob) (string, map[string]any, string) {
		if strings.Contains(in.Prompt, "pkg/mod16/handler.go") || strings.Contains(in.Prompt, "pkg/mod17/handler.go") {
			return "failed", nil, "429 rate limit"
		}
		return "done", map[string]any{"structured": map[string]any{"findings": []any{}}}, ""
	}, ForgePR{Number: 106, Title: "Partial HTTP 429 must not cap-drop tail runner 429", Author: "robin", HeadRef: "part-1", HeadSHA: "part1111111", State: "open", HeadRepo: "me/app"})
	if len(runs1) != 1 || runs1[0].Status == "done" {
		t.Fatalf("subcase 1 runs = %+v, want deferred/retry (not done)", runs1)
	}
	if reviews := ae.fg.reviewsOn(ae.f, "me/app", 106); len(reviews) != 0 {
		t.Fatalf("subcase 1 posted degraded review: %v", reviews)
	}
	var carry1 int
	if err := ae.s.db.R.QueryRow(`SELECT count(*) FROM reviewed_heads WHERE head_sha = 'part1111111'`).Scan(&carry1); err != nil {
		t.Fatal(err)
	}
	if carry1 != 0 {
		t.Fatalf("subcase 1 reviewed_heads = %d, want 0", carry1)
	}

	// Subcase 2 (trailing runner after partial HTTP): single slot [HTTP, claude]
	// where HTTP answers chunk 0, fails chunk 1 with 429, trailing runner covers
	// 1..15 and fails 16..17 with 429. Neither HTTP nor runner completed cleanly
	// -> must defer/retry rather than marking 16..17 capDropped.
	r3 := rule.Rule
	r3.Actions[0].Models = []ChainModel{
		{ProviderID: ae.providerID(), Model: museModel},
		{CLI: "claude", Model: "sonnet"},
	}
	r3.Actions[0].Extra = nil
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r3}); err != nil {
		t.Fatal(err)
	}
	var sub3Calls int
	ae.s.LLM = &alternatingSeqLLM{
		scriptLLM: ae.llm,
		onComplete: func(model string) (string, bool) {
			sub3Calls++
			if sub3Calls == 1 {
				return `{"findings":[]}`, true
			}
			return "!429", true
		},
	}
	runs3 := runWithPoller([]*Runner{ae.box}, func(in AgentJob) (string, map[string]any, string) {
		if strings.Contains(in.Prompt, "pkg/mod16/handler.go") || strings.Contains(in.Prompt, "pkg/mod17/handler.go") {
			return "failed", nil, "429 rate limit"
		}
		return "done", map[string]any{"structured": map[string]any{"findings": []any{}}}, ""
	}, ForgePR{Number: 108, Title: "Partial HTTP + failed trailing runner tail must defer", Author: "robin", HeadRef: "part-3", HeadSHA: "part3333333", State: "open", HeadRepo: "me/app"})
	if len(runs3) != 1 || runs3[0].Status == "done" {
		t.Fatalf("subcase 2 runs = %+v, want deferred/retry (not done)", runs3)
	}

	// Subcase 3 (early-break multi-chunk runner + partial HTTP bad_output):
	// pre-FeatureReviewDiff runner covers chunk 0 (0..3), fails chunk 1 (4..7)
	// with 429 and breaks early before chunks 2..4 (8..17); HTTP covers 0..7 and
	// fails 8..15 with bad_output. The runner's 429 abort must still propagate
	// to skipped tail files 16..17 -> defer/retry.
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r1}); err != nil {
		t.Fatal(err)
	}
	var sub4Calls int
	ae.s.LLM = &alternatingSeqLLM{
		scriptLLM: ae.llm,
		onComplete: func(model string) (string, bool) {
			sub4Calls++
			if sub4Calls <= 8 {
				return `{"findings":[]}`, true
			}
			return `not json`, true
		},
	}
	runs4 := runWithPoller([]*Runner{ae.box}, func(in AgentJob) (string, map[string]any, string) {
		if strings.Contains(in.Prompt, "pkg/mod00/handler.go") {
			return "done", map[string]any{"structured": map[string]any{"findings": []any{}}}, ""
		}
		return "failed", nil, "429 rate limit"
	}, ForgePR{Number: 109, Title: "Early-break runner 429 propagates to skipped tail files", Author: "robin", HeadRef: "part-4", HeadSHA: "part4444444", State: "open", HeadRepo: "me/app"})
	if len(runs4) != 1 || runs4[0].Status == "done" {
		t.Fatalf("subcase 3 runs = %+v, want deferred/retry (not done)", runs4)
	}

	// Subcase 4 (positive hybrid completion): single slot [pre-FeatureReviewDiff
	// runner, HTTP] where runner covers 0..11 and fails 12..15 with 429, then
	// HTTP fallback cleanly covers remaining chunks 12..15 with zero HTTP
	// failures. That slot completed its HTTP-capped fallback cleanly, so tail
	// files 16..17 ARE cap-dropped and the review finishes done + carries.
	r5 := rule.Rule
	r5.Actions[0].Models = []ChainModel{
		{CLI: "claude", Model: "sonnet"},
		{ProviderID: ae.providerID(), Model: museModel},
	}
	r5.Actions[0].Extra = nil
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r5}); err != nil {
		t.Fatal(err)
	}
	var sub5Calls int
	ae.s.LLM = &alternatingSeqLLM{
		scriptLLM: ae.llm,
		onComplete: func(model string) (string, bool) {
			sub5Calls++
			return `{"findings":[]}`, true
		},
	}
	runs5 := runWithPoller([]*Runner{ae.box}, func(in AgentJob) (string, map[string]any, string) {
		if strings.Contains(in.Prompt, "pkg/mod12/handler.go") || strings.Contains(in.Prompt, "pkg/mod16/handler.go") {
			return "failed", nil, "429 rate limit"
		}
		return "done", map[string]any{"structured": map[string]any{"findings": []any{}}}, ""
	}, ForgePR{Number: 110, Title: "Hybrid runner+HTTP fallback completes cleanly", Author: "robin", HeadRef: "part-5", HeadSHA: "part5555555", State: "open", HeadRepo: "me/app"})
	if len(runs5) != 1 || runs5[0].Status != "done" {
		t.Fatalf("subcase 4 runs = %+v, want done", runs5)
	}
	if sub5Calls != 4 {
		t.Fatalf("subcase 4 HTTP calls = %d, want 4 (only uncovered chunks 12..15)", sub5Calls)
	}
	if dropped, diffCut := botRunCoverage(t, ae.s, runs5[0].ID); dropped != 2 || diffCut {
		t.Fatalf("subcase 4 coverage = dropped:%d cut:%v, want 2 and false", dropped, diffCut)
	}
	var carry5 int
	if err := ae.s.db.R.QueryRow(`SELECT count(*) FROM reviewed_heads WHERE head_sha = 'part5555555'`).Scan(&carry5); err != nil {
		t.Fatal(err)
	}
	if carry5 != 1 {
		t.Fatalf("subcase 4 reviewed_heads = %d, want 1", carry5)
	}

	// Subcase 5 (6896.1 FeatureReviewDiff + HTTP bad_output): FeatureReviewDiff
	// runner fails all 18 files with 429; HTTP answers chunk 0 and fails chunks
	// 1..15 with invalid JSON (not providersDown). Tail files 16..17 still have
	// the runner's 429 and HTTP never completed its plan -> must defer/retry.
	if err := ae.s.DeleteRunner(ae.ctx, ae.admin, ae.box.ID); err != nil {
		t.Fatal(err)
	}
	rdBox, err := ae.s.RegisterRunner(ae.ctx, ae.admin, RunnerRegistration{
		Name:     "claude-reviewdiff-part",
		CLIs:     []RunnerCLI{{Name: "claude"}},
		Features: []string{FeatureConfine, FeatureReviewDiff},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r1}); err != nil {
		t.Fatal(err)
	}
	var sub2Calls int
	ae.s.LLM = &alternatingSeqLLM{
		scriptLLM: ae.llm,
		onComplete: func(model string) (string, bool) {
			sub2Calls++
			if sub2Calls == 1 {
				return `{"findings":[]}`, true
			}
			return `not json`, true
		},
	}
	runs2 := runWithPoller([]*Runner{rdBox}, func(in AgentJob) (string, map[string]any, string) {
		return "failed", nil, "429 rate limit"
	}, ForgePR{Number: 107, Title: "Partial HTTP bad_output must not cap-drop FeatureReviewDiff runner 429", Author: "robin", HeadRef: "part-2", HeadSHA: "part2222222", State: "open", HeadRepo: "me/app"})
	if len(runs2) != 1 || runs2[0].Status == "done" {
		t.Fatalf("subcase 5 runs = %+v, want deferred/retry (not done)", runs2)
	}
}

// c12782 & Audit 7523.1:
//   - Phase A attaches reviewRouting via withGatewayRouting so openllms/*
//     runner jobs receive GatewayWeakest, and when a later lead slot uses
//     opencode/openllms/*, lead 0 runs first and passes its served_model as
//     GatewayExclude to enforce WP-365 model diversity.
//   - When lead slots beyond slot 0 do not use opencode/openllms/* (e.g.
//     claude + codex), Phase A launches all lead slots concurrently without
//     serializing on lead 0.
func TestReviewPRPhaseALeadOpenLLMsDiversityAndNonOpenLLMsConcurrency(t *testing.T) {
	t.Run("openllms_leads_serialize_for_diversity_and_carry_gateway_routing", func(t *testing.T) {
		ae, _ := runnerChainEnv(t)
		ocBox, err := ae.s.RegisterRunner(ae.ctx, ae.admin, RunnerRegistration{
			Name:     "oc-openllms-lead",
			CLIs:     []RunnerCLI{{Name: "opencode"}},
			Features: []string{FeatureConfine, FeatureOpenLLMs, FeatureReviewDiff},
		})
		if err != nil {
			t.Fatal(err)
		}
		list, err := ae.s.ListAutomations(ae.ctx, ae.admin, ae.p.Key)
		if err != nil {
			t.Fatal(err)
		}
		var rule *Automation
		for _, a := range list {
			if a.Name == "Review pull requests" {
				rule = a
				break
			}
		}
		if rule == nil {
			t.Fatal("no review rule")
		}
		r := rule.Rule
		r.Actions[0].Models = []ChainModel{{CLI: "opencode", Model: opencode.OpenLLMsReview}}
		r.Actions[0].Extra = map[string]any{
			"second_models": []any{map[string]any{"cli": "opencode", "model": opencode.OpenLLMsReview}},
		}
		if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r}); err != nil {
			t.Fatal(err)
		}

		diff, headFiles := makeMultiFileDiff(1, 200)
		ae.fg.mu.Lock()
		for k, v := range headFiles {
			ae.fg.files[k] = v
		}
		ae.fg.mu.Unlock()
		ae.diffs = map[string]string{"div1111aaaa": diff}
		ae.pullHook("opened", ForgePR{Number: 121, Title: "Two OpenLLMs runner leads", Author: "robin", HeadRef: "div-1", HeadSHA: "div1111aaaa", State: "open", HeadRepo: "me/app"})

		done := make(chan []*BotRun, 1)
		go func() {
			runs, derr := drainNoFatal(ae.ctx, ae.s)
			if derr != nil {
				t.Errorf("drain: %v", derr)
			}
			done <- runs
		}()

		// Claim slot 0.
		var job1 *RunnerClaim
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			w, perr := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, ocBox)
			if perr != nil {
				t.Fatal(perr)
			}
			if w.Job != nil {
				job1 = w.Job
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if job1 == nil {
			t.Fatal("timed out waiting for slot 0 openllms job")
		}
		in1 := agentJobOf(t, job1)
		if in1.GatewayWeakest != ReviewFloorBar {
			t.Errorf("slot 0 GatewayWeakest = %q, want %q", in1.GatewayWeakest, ReviewFloorBar)
		}
		if len(in1.GatewayExclude) != 0 {
			t.Errorf("slot 0 GatewayExclude = %v, want empty", in1.GatewayExclude)
		}
		// Slot 1 must NOT be queued yet while slot 0 is still running.
		if w, perr := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, ocBox); perr != nil {
			t.Fatal(perr)
		} else if w.Job != nil {
			t.Fatalf("slot 1 enqueued before slot 0 finished: %+v", w.Job)
		}

		// Finish slot 0 reporting served_model.
		if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, job1.ID, "done", map[string]any{
			"served_model": "deepseek/deepseek-v4.1-flash",
			"structured":   map[string]any{"findings": []any{}},
		}, ""); err != nil {
			t.Fatal(err)
		}

		// Now slot 1 should be enqueued with slot 0's model excluded.
		var job2 *RunnerClaim
		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			w, perr := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, ocBox)
			if perr != nil {
				t.Fatal(perr)
			}
			if w.Job != nil {
				job2 = w.Job
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if job2 == nil {
			t.Fatal("timed out waiting for slot 1 openllms job")
		}
		in2 := agentJobOf(t, job2)
		if in2.GatewayWeakest != ReviewFloorBar {
			t.Errorf("slot 1 GatewayWeakest = %q, want %q", in2.GatewayWeakest, ReviewFloorBar)
		}
		if !slices.ContainsFunc(in2.GatewayExclude, func(p string) bool {
			return strings.Contains(p, "deepseek")
		}) {
			t.Errorf("slot 1 GatewayExclude = %v, want exclusion covering deepseek/deepseek-v4.1-flash", in2.GatewayExclude)
		}

		if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, job2.ID, "done", map[string]any{
			"served_model": "qwen/qwen3-coder",
			"structured":   map[string]any{"findings": []any{}},
		}, ""); err != nil {
			t.Fatal(err)
		}

		runs := <-done
		if len(runs) != 1 || runs[0].Status != "done" {
			t.Fatalf("runs = %+v, want done", runs)
		}
	})

	t.Run("non_openllms_leads_run_concurrently", func(t *testing.T) {
		ae, _ := runnerChainEnv(t)
		claudeBox2, err := ae.s.RegisterRunner(ae.ctx, ae.admin, RunnerRegistration{
			Name:     "claude-lead-2",
			CLIs:     []RunnerCLI{{Name: "claude"}},
			Features: []string{FeatureConfine, FeatureReviewDiff},
		})
		if err != nil {
			t.Fatal(err)
		}
		list, err := ae.s.ListAutomations(ae.ctx, ae.admin, ae.p.Key)
		if err != nil {
			t.Fatal(err)
		}
		var rule *Automation
		for _, a := range list {
			if a.Name == "Review pull requests" {
				rule = a
				break
			}
		}
		if rule == nil {
			t.Fatal("no review rule")
		}
		r := rule.Rule
		r.Actions[0].Models = []ChainModel{{CLI: "claude", Model: "sonnet"}}
		r.Actions[0].Extra = map[string]any{
			"second_models": []any{map[string]any{"cli": "claude", "model": "opus"}},
		}
		if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r}); err != nil {
			t.Fatal(err)
		}

		diff, headFiles := makeMultiFileDiff(1, 200)
		ae.fg.mu.Lock()
		for k, v := range headFiles {
			ae.fg.files[k] = v
		}
		ae.fg.mu.Unlock()
		ae.diffs = map[string]string{"par1111aaaa": diff}
		ae.pullHook("opened", ForgePR{Number: 122, Title: "Concurrent non-OpenLLMs runner leads", Author: "robin", HeadRef: "par-1", HeadSHA: "par1111aaaa", State: "open", HeadRepo: "me/app"})

		done := make(chan []*BotRun, 1)
		go func() {
			runs, derr := drainNoFatal(ae.ctx, ae.s)
			if derr != nil {
				t.Errorf("drain: %v", derr)
			}
			done <- runs
		}()

		// Both non-OpenLLMs runner leads (sonnet + opus) must be claimable
		// concurrently before either one finishes.
		var jobA, jobB *RunnerClaim
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && (jobA == nil || jobB == nil) {
			if jobA == nil {
				if w, perr := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, ae.box); perr != nil {
					t.Fatal(perr)
				} else if w.Job != nil {
					jobA = w.Job
				}
			}
			if jobB == nil {
				if w, perr := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, claudeBox2); perr != nil {
					t.Fatal(perr)
				} else if w.Job != nil {
					jobB = w.Job
				}
			}
			if jobA == nil || jobB == nil {
				time.Sleep(10 * time.Millisecond)
			}
		}
		if jobA == nil || jobB == nil {
			t.Fatalf("expected both non-OpenLLMs leads concurrently: box1=%v box2=%v", jobA != nil, jobB != nil)
		}

		for _, j := range []*RunnerClaim{jobA, jobB} {
			if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, j.ID, "done", map[string]any{
				"structured": map[string]any{"findings": []any{}},
			}, ""); err != nil {
				t.Fatal(err)
			}
		}
		runs := <-done
		if len(runs) != 1 || runs[0].Status != "done" {
			t.Fatalf("runs = %+v, want done", runs)
		}
	})

	// Audit 7638.1(1): mixed Phase A (runner) + Phase B (HTTP gateway) reviews
	// propagate Phase A's served_model as a gateway exclude into Phase B in
	// both slot orders (runner-first and HTTP-first).
	for _, tc := range []struct {
		name        string
		runnerFirst bool
		prNum       int
		sha         string
	}{
		{"mixed_phase_a_then_phase_b_excludes_phase_a_model", true, 123, "mix1111aaaa"},
		{"mixed_phase_b_slot0_phase_a_slot1_excludes_phase_a_model", false, 124, "mix2222bbbb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ae, _ := runnerChainEnv(t)
			ocBox, err := ae.s.RegisterRunner(ae.ctx, ae.admin, RunnerRegistration{
				Name:     "oc-mixed-lead",
				CLIs:     []RunnerCLI{{Name: "opencode"}},
				Features: []string{FeatureConfine, FeatureOpenLLMs, FeatureReviewDiff},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := ae.s.EnsureLLMGateway(ae.ctx, GatewaySetup{
				BaseURL:    "https://gw.example.test/v1",
				APIKey:     "k",
				Extensions: []string{GatewayRoutes, GatewayRouting, GatewayExclude},
			}); err != nil {
				t.Fatalf("EnsureLLMGateway: %v", err)
			}
			gwID := ae.s.gatewayID(ae.ctx)
			list, err := ae.s.ListAutomations(ae.ctx, ae.admin, ae.p.Key)
			if err != nil {
				t.Fatal(err)
			}
			var rule *Automation
			for _, a := range list {
				if a.Name == "Review pull requests" {
					rule = a
					break
				}
			}
			if rule == nil {
				t.Fatal("no review rule")
			}
			r := rule.Rule
			if tc.runnerFirst {
				r.Actions[0].Models = []ChainModel{{CLI: "opencode", Model: opencode.OpenLLMsReview}}
				r.Actions[0].Extra = map[string]any{
					"second_models": []any{map[string]any{"provider_id": float64(gwID), "model": "review"}},
				}
			} else {
				r.Actions[0].Models = []ChainModel{{ProviderID: gwID, Model: "review"}}
				r.Actions[0].Extra = map[string]any{
					"second_models": []any{map[string]any{"cli": "opencode", "model": opencode.OpenLLMsReview}},
				}
			}
			if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r}); err != nil {
				t.Fatal(err)
			}

			ae.llm.answers["review"] = `{"findings":[]}`
			diff, headFiles := makeMultiFileDiff(1, 200)
			ae.fg.mu.Lock()
			for k, v := range headFiles {
				ae.fg.files[k] = v
			}
			ae.fg.mu.Unlock()
			ae.diffs = map[string]string{tc.sha: diff}
			ae.pullHook("opened", ForgePR{Number: tc.prNum, Title: tc.name, Author: "robin", HeadRef: tc.name, HeadSHA: tc.sha, State: "open", HeadRepo: "me/app"})

			done := make(chan []*BotRun, 1)
			go func() {
				runs, derr := drainNoFatal(ae.ctx, ae.s)
				if derr != nil {
					t.Errorf("drain: %v", derr)
				}
				done <- runs
			}()

			var job *RunnerClaim
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				w, perr := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, ocBox)
				if perr != nil {
					t.Fatal(perr)
				}
				if w.Job != nil {
					job = w.Job
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if job == nil {
				t.Fatal("timed out waiting for Phase A openllms runner job")
			}
			if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, job.ID, "done", map[string]any{
				"served_model": "deepseek/deepseek-v4.1-flash",
				"structured":   map[string]any{"findings": []any{}},
			}, ""); err != nil {
				t.Fatal(err)
			}
			runs := <-done
			if len(runs) != 1 || runs[0].Status != "done" {
				t.Fatalf("runs = %+v, want done", runs)
			}
			ae.llm.mu.Lock()
			excludes := slices.Clone(ae.llm.exclude)
			ae.llm.mu.Unlock()
			if len(excludes) == 0 || !slices.ContainsFunc(excludes[0], func(p string) bool {
				return strings.Contains(p, "deepseek-v4.1-flash")
			}) {
				t.Fatalf("Phase B gateway request excludes = %v, want exclusion covering deepseek/deepseek-v4.1-flash", excludes)
			}
		})
	}

	// Audit 7638.1(2): 3-slot Phase A ([claude/sonnet, openllms, openllms])
	// serializes the OpenLLMs slots so slot 2 excludes BOTH slot 0's model and
	// slot 1's served_model.
	t.Run("three_slot_phase_a_openllms_slots_exclude_each_other", func(t *testing.T) {
		ae, _ := runnerChainEnv(t)
		ocBox, err := ae.s.RegisterRunner(ae.ctx, ae.admin, RunnerRegistration{
			Name:     "oc-3slot-lead",
			CLIs:     []RunnerCLI{{Name: "opencode"}},
			Features: []string{FeatureConfine, FeatureOpenLLMs, FeatureReviewDiff},
		})
		if err != nil {
			t.Fatal(err)
		}
		list, err := ae.s.ListAutomations(ae.ctx, ae.admin, ae.p.Key)
		if err != nil {
			t.Fatal(err)
		}
		var rule *Automation
		for _, a := range list {
			if a.Name == "Review pull requests" {
				rule = a
				break
			}
		}
		if rule == nil {
			t.Fatal("no review rule")
		}
		r := rule.Rule
		r.Actions[0].Models = []ChainModel{{CLI: "claude", Model: "sonnet"}}
		r.Actions[0].Extra = map[string]any{
			"second_models": []any{map[string]any{"cli": "opencode", "model": opencode.OpenLLMsReview}},
			"third_models":  []any{map[string]any{"cli": "opencode", "model": opencode.OpenLLMsReview}},
		}
		if _, err := ae.s.UpdateAutomation(ae.ctx, ae.admin, rule.ID, AutomationInput{Rule: &r}); err != nil {
			t.Fatal(err)
		}

		diff, headFiles := makeMultiFileDiff(1, 200)
		ae.fg.mu.Lock()
		for k, v := range headFiles {
			ae.fg.files[k] = v
		}
		ae.fg.mu.Unlock()
		ae.diffs = map[string]string{"tri1111aaaa": diff}
		ae.pullHook("opened", ForgePR{Number: 125, Title: "Three-slot Phase A diversity", Author: "robin", HeadRef: "tri-1", HeadSHA: "tri1111aaaa", State: "open", HeadRepo: "me/app"})

		done := make(chan []*BotRun, 1)
		go func() {
			runs, derr := drainNoFatal(ae.ctx, ae.s)
			if derr != nil {
				t.Errorf("drain: %v", derr)
			}
			done <- runs
		}()

		claimFrom := func(box *Runner, label string) *RunnerClaim {
			t.Helper()
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				w, perr := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, box)
				if perr != nil {
					t.Fatal(perr)
				}
				if w.Job != nil {
					return w.Job
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("timed out waiting for %s", label)
			return nil
		}

		// Slot 0 (claude/sonnet) runs first; neither OpenLLMs slot is queued yet.
		job0 := claimFrom(ae.box, "slot 0 claude/sonnet")
		if w, perr := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, ocBox); perr != nil {
			t.Fatal(perr)
		} else if w.Job != nil {
			t.Fatalf("openllms slot enqueued before non-OpenLLMs lead finished: %+v", w.Job)
		}
		if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, job0.ID, "done", map[string]any{
			"structured": map[string]any{"findings": []any{}},
		}, ""); err != nil {
			t.Fatal(err)
		}

		// Slot 1 (opencode/openllms/review) runs next with claude/sonnet excluded
		// (expanded to the *claude* family pattern); slot 2 must NOT be queued
		// until slot 1 finishes.
		job1 := claimFrom(ocBox, "slot 1 openllms")
		in1 := agentJobOf(t, job1)
		if !slices.ContainsFunc(in1.GatewayExclude, func(p string) bool { return strings.Contains(p, "claude") }) {
			t.Errorf("slot 1 GatewayExclude = %v, want exclusion covering claude/sonnet", in1.GatewayExclude)
		}
		if w, perr := pollRunnerNoFatal(ae.ctx, ae.s, ae.admin, ocBox); perr != nil {
			t.Fatal(perr)
		} else if w.Job != nil {
			t.Fatalf("slot 2 enqueued concurrently with slot 1 before slot 1 reported served_model: %+v", w.Job)
		}
		if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, job1.ID, "done", map[string]any{
			"served_model": "deepseek/deepseek-v4.1-flash",
			"structured":   map[string]any{"findings": []any{}},
		}, ""); err != nil {
			t.Fatal(err)
		}

		// Slot 2 (opencode/openllms/review) must exclude BOTH Claude (*claude*)
		// and slot 1's served_model (deepseek/deepseek-v4.1-flash).
		job2 := claimFrom(ocBox, "slot 2 openllms")
		in2 := agentJobOf(t, job2)
		hasClaude := slices.ContainsFunc(in2.GatewayExclude, func(p string) bool { return strings.Contains(p, "claude") })
		hasDeepSeek := slices.ContainsFunc(in2.GatewayExclude, func(p string) bool { return strings.Contains(p, "deepseek-v4.1-flash") })
		if !hasClaude || !hasDeepSeek {
			t.Errorf("slot 2 GatewayExclude = %v, want both claude and deepseek/deepseek-v4.1-flash excluded", in2.GatewayExclude)
		}
		if err := finishRunnerNoFatal(ae.ctx, ae.s, ae.admin, job2.ID, "done", map[string]any{
			"served_model": "qwen/qwen3-coder",
			"structured":   map[string]any{"findings": []any{}},
		}, ""); err != nil {
			t.Fatal(err)
		}

		runs := <-done
		if len(runs) != 1 || runs[0].Status != "done" {
			t.Fatalf("runs = %+v, want done", runs)
		}
	})
}
