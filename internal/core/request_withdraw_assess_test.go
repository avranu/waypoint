package core

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// WP-3014: cross-family withdrawal assessor routing & under-bar retry behavior.
// Covers the live production failures where OpenLLMs returned
// antigravity-claude/claude-sonnet-5-5-medium for sonnet 5.6 (high), sonnet 5.5
// (high), gemini-4-neon (high), and server-filed waypoint/ requests.
func TestWithdrawAssessorUnderBarRetryAndRoutingWP3014(t *testing.T) {
	const approveJSON = `{"approve_withdrawal":true,"reason_solid":true,"safe_to_withdraw":true,"assessment":"Concrete superseding PR verified; safe to withdraw."}`
	const rejectJSON = `{"approve_withdrawal":false,"reason_solid":false,"safe_to_withdraw":false,"assessment":"Action is still required."}`

	type gwReq struct {
		weakest  string
		excludes []string
	}

	makeSession := func(t *testing.T, r *reqEnv, cliID, agentName, model, effort string) *Actor {
		t.Helper()
		ag := agentActor(r.ana, agentName)
		res, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", cliID, "SessionStart", func(h *HookEvent) {
			h.Model = model
		})})
		if err != nil {
			t.Fatal(err)
		}
		if effort != "" {
			if _, err := r.s.db.W.Exec(`INSERT INTO session_observed(session_id, kind, value, source, at) VALUES (?, 'effort', ?, 'transcript', ?)`, res.Session, effort, r.s.nowMS()); err != nil {
				t.Fatal(err)
			}
		}
		a := *ag
		a.Session = res.Session
		return &a
	}

	parseGWReq := func(req *http.Request) gwReq {
		var body struct {
			Routing struct {
				Weakest string `json:"weakest"`
			} `json:"routing"`
			Exclude []string `json:"exclude"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		return gwReq{weakest: body.Routing.Weakest, excludes: body.Exclude}
	}

	writeChatResp := func(w http.ResponseWriter, model, content string) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(servedModelHeader, model)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-wp3014",
			"model": model,
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": content},
			}},
		})
	}

	t.Run("sonnet_5_6_high_preserves_effort_and_retries_past_sonnet_5_5_medium", func(t *testing.T) {
		r := newReqEnv(t)
		var mu sync.Mutex
		var seen []gwReq
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.Header.Get("X-Request-ID"), "wp-req-withdraw-") {
				http.Error(w, "ignored background task", http.StatusServiceUnavailable)
				return
			}
			gr := parseGWReq(req)
			mu.Lock()
			seen = append(seen, gr)
			attempt := len(seen)
			mu.Unlock()
			if attempt == 1 {
				writeChatResp(w, "antigravity-claude/claude-sonnet-5-5-medium", approveJSON)
				return
			}
			writeChatResp(w, "claude-opus-5-5", approveJSON)
		}))
		t.Cleanup(func() { r.s.Wait(); gw.Close() })
		r.s.LLM = gatewayClient()
		if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid := r.s.gatewayID(r.ctx)
		if err := r.s.SetAITask(r.ctx, r.admin, "review", pid, "review", nil); err != nil {
			t.Fatal(err)
		}

		sonnet56High := makeSession(t, r, "s-sonnet56-hi", "anthropic/claude-code", "claude-sonnet-5-6[1m]", "high")
		neonHigh := makeSession(t, r, "s-neon-hi", "google/antigravity", "gemini-4-neon", "high")
		reqItem, _, err := r.s.CreateRequest(r.ctx, sonnet56High, RequestInput{
			Kind:  RequestCommand,
			Title: "Run gitleaks 8.30.1 on PR 943's narrowed allowlist",
			Cells: []CellInput{{Command: "gitleaks detect"}},
		})
		if err != nil {
			t.Fatal(err)
		}

		got, err := r.s.WithdrawRequest(r.ctx, neonHigh, reqItem.Ref, "PR #943 was closed and superseded by #960; allowlist no longer exists.")
		if err != nil {
			t.Fatalf("WithdrawRequest failed after under-bar first gateway reply: %v", err)
		}
		if got.State != RequestWithdrawn || got.Result.WithdrawalAssessor != "claude-opus-5-5" {
			t.Fatalf("got state=%s assessor=%q, want withdrawn by claude-opus-5-5", got.State, got.Result.WithdrawalAssessor)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 2 {
			t.Fatalf("gateway attempts = %d, want 2", len(seen))
		}
		if seen[0].weakest != "claude-sonnet-5-6-high" {
			t.Fatalf("attempt 1 weakest = %q, want claude-sonnet-5-6-high", seen[0].weakest)
		}
		if !slices.Contains(seen[0].excludes, "*gemini*") || !slices.Contains(seen[0].excludes, "*haiku*") || !slices.Contains(seen[0].excludes, "*deepseek*flash*") {
			t.Fatalf("attempt 1 excludes = %v, want *gemini*, *haiku*, and *deepseek*flash*", seen[0].excludes)
		}
		if slices.Contains(seen[0].excludes, "*flash*") {
			t.Fatalf("attempt 1 excludes = %v, must use family-scoped flash globs instead of broad *flash*", seen[0].excludes)
		}
		if slices.Contains(seen[0].excludes, "*sonnet*") {
			t.Fatalf("attempt 1 excludes = %v, must not pre-exclude *sonnet* for Tier-2 sonnet 5.6 filer", seen[0].excludes)
		}
		if !slices.Contains(seen[1].excludes, "antigravity-claude/claude-sonnet-5-5-medium") || !slices.Contains(seen[1].excludes, "*sonnet-5-5*") {
			t.Fatalf("attempt 2 excludes = %v, want rejected sonnet-5-5-medium and *sonnet-5-5*", seen[1].excludes)
		}
	})

	t.Run("sonnet_5_5_high_retries_without_excluding_sonnet_5_5_high", func(t *testing.T) {
		r := newReqEnv(t)
		var mu sync.Mutex
		var seen []gwReq
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.Header.Get("X-Request-ID"), "wp-req-withdraw-") {
				http.Error(w, "ignored background task", http.StatusServiceUnavailable)
				return
			}
			gr := parseGWReq(req)
			mu.Lock()
			seen = append(seen, gr)
			attempt := len(seen)
			mu.Unlock()
			if attempt == 1 {
				writeChatResp(w, "antigravity-claude/claude-sonnet-5-5-medium", approveJSON)
				return
			}
			writeChatResp(w, "anthropic/claude-sonnet-5-5-high", approveJSON)
		}))
		t.Cleanup(func() { r.s.Wait(); gw.Close() })
		r.s.LLM = gatewayClient()
		if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid := r.s.gatewayID(r.ctx)
		if err := r.s.SetAITask(r.ctx, r.admin, "review", pid, "review", nil); err != nil {
			t.Fatal(err)
		}

		sonnet55High := makeSession(t, r, "s-sonnet55-hi", "anthropic/claude-code", "claude-sonnet-5-5", "high")
		neonHigh := makeSession(t, r, "s-neon-hi-2", "google/antigravity", "gemini-4-neon", "high")
		reqItem, _, err := r.s.CreateRequest(r.ctx, sonnet55High, RequestInput{
			Kind:  RequestAction,
			Title: "Restart legacy staging sync",
		})
		if err != nil {
			t.Fatal(err)
		}

		got, err := r.s.WithdrawRequest(r.ctx, neonHigh, reqItem.Ref, "Legacy staging sync was retired in PR #560.")
		if err != nil {
			t.Fatalf("WithdrawRequest failed: %v", err)
		}
		if got.State != RequestWithdrawn || got.Result.WithdrawalAssessor != "anthropic/claude-sonnet-5-5-high" {
			t.Fatalf("got state=%s assessor=%q", got.State, got.Result.WithdrawalAssessor)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 2 {
			t.Fatalf("gateway attempts = %d, want 2", len(seen))
		}
		if seen[0].weakest != "claude-sonnet-5-5-high" {
			t.Fatalf("attempt 1 weakest = %q, want claude-sonnet-5-5-high", seen[0].weakest)
		}
		if !slices.Contains(seen[1].excludes, "antigravity-claude/claude-sonnet-5-5-medium") {
			t.Fatalf("attempt 2 excludes = %v, want exact medium model excluded", seen[1].excludes)
		}
		if slices.Contains(seen[1].excludes, "*sonnet-5-5*") {
			t.Fatalf("attempt 2 excludes = %v, must NOT exclude *sonnet-5-5* when only effort failed", seen[1].excludes)
		}
	})

	t.Run("flagship_filers_preexclude_subtier_and_retry_underbar_or_same_family", func(t *testing.T) {
		r := newReqEnv(t)
		var mu sync.Mutex
		var seen []gwReq
		var replySeq []string
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.Header.Get("X-Request-ID"), "wp-req-withdraw-") {
				http.Error(w, "ignored background task", http.StatusServiceUnavailable)
				return
			}
			gr := parseGWReq(req)
			mu.Lock()
			seen = append(seen, gr)
			idx := len(seen) - 1
			mod := "claude-opus-5-5"
			if idx < len(replySeq) {
				mod = replySeq[idx]
			}
			mu.Unlock()
			writeChatResp(w, mod, approveJSON)
		}))
		t.Cleanup(func() { r.s.Wait(); gw.Close() })
		r.s.LLM = gatewayClient()
		if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid := r.s.gatewayID(r.ctx)
		if err := r.s.SetAITask(r.ctx, r.admin, "review", pid, "review", nil); err != nil {
			t.Fatal(err)
		}

		neonHigh := makeSession(t, r, "s-neon-flag", "google/antigravity", "gemini-4-neon", "high")
		wpReq, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, RequestInput{
			Kind:      RequestQuestion,
			Project:   r.p.Key,
			Title:     "Server-filed hold on closed PR",
			Questions: choiceQ(),
			ToolUseID: "auto:babysit-held:3014:1",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Simulate gateway returning an unglobbed same-family alias then an
		// unranked model (neither covered by initial excludes), then qualifying opus.
		replySeq = []string{"antigravity/neon-4-high", "nvidia/qwen/qwen4-35b-a3b", "claude-opus-5-5"}
		got, err := r.s.WithdrawRequest(r.ctx, neonHigh, wpReq.Ref, "Held PR was closed and replaced by PR #970.")
		if err != nil {
			t.Fatalf("WithdrawRequest failed on flagship retry sequence: %v", err)
		}
		if got.State != RequestWithdrawn || got.Result.WithdrawalAssessor != "claude-opus-5-5" {
			t.Fatalf("got state=%s assessor=%q", got.State, got.Result.WithdrawalAssessor)
		}
		mu.Lock()
		gotSeen := slices.Clone(seen)
		mu.Unlock()
		if len(gotSeen) != 3 {
			t.Fatalf("gateway attempts = %d, want 3", len(gotSeen))
		}
		if gotSeen[0].weakest != "gemini-4-neon" {
			t.Fatalf("attempt 1 weakest = %q, want gemini-4-neon", gotSeen[0].weakest)
		}
		for _, wantEx := range []string{"*gemini*", "*sonnet*", "*grok*", "*gpt-4*", "*haiku*", "*deepseek*flash*", "*grok*mini*"} {
			if !slices.Contains(gotSeen[0].excludes, wantEx) {
				t.Fatalf("attempt 1 excludes = %v, missing flagship sub-tier exclude %q", gotSeen[0].excludes, wantEx)
			}
		}
		if !slices.Contains(gotSeen[1].excludes, "antigravity/neon-4-high") || !slices.Contains(gotSeen[1].excludes, "*/neon-4-high") || !slices.Contains(gotSeen[1].excludes, "*gemini*") {
			t.Fatalf("attempt 2 excludes = %v, missing unglobbed same-family alias or family glob", gotSeen[1].excludes)
		}
		if !slices.Contains(gotSeen[2].excludes, "nvidia/qwen/qwen4-35b-a3b") || !slices.Contains(gotSeen[2].excludes, "*qwen*") {
			t.Fatalf("attempt 3 excludes = %v, missing unranked qwen excludes", gotSeen[2].excludes)
		}
	})

	t.Run("gateway_underbar_then_no_model_falls_through_to_non_gateway_fallback", func(t *testing.T) {
		r := newReqEnv(t)
		gwCalls := 0
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.Header.Get("X-Request-ID"), "wp-req-withdraw-") {
				http.Error(w, "ignored background task", http.StatusServiceUnavailable)
				return
			}
			gwCalls++
			if gwCalls == 1 {
				writeChatResp(w, "nvidia/qwen/qwen4-35b-a3b", approveJSON)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"type":"no_model_at_bar","code":"no_model_at_bar","message":"no model at the quality bar"}}`))
		}))
		t.Cleanup(func() { r.s.Wait(); gw.Close() })
		directCalls := 0
		direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			directCalls++
			writeChatResp(w, "gpt-5.2", approveJSON)
		}))
		t.Cleanup(func() { r.s.Wait(); direct.Close() })

		r.s.LLM = gatewayClient()
		if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		gwID := r.s.gatewayID(r.ctx)
		directProv, err := r.s.CreateAIProvider(r.ctx, r.admin, AIProviderInput{
			Name:    ptr("direct-openai"),
			Kind:    ptr("openai"),
			BaseURL: ptr(direct.URL),
			APIKey:  ptr("sk-direct"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.s.SetAITask(r.ctx, r.admin, "review", gwID, "review", []ChainModel{
			{ProviderID: gwID, Model: "grok-4.7-medium"}, // weak concrete gateway entry: skipped for flagship filer
			{ProviderID: directProv.ID, Model: "gpt-5.2"},
		}); err != nil {
			t.Fatal(err)
		}

		neonHigh := makeSession(t, r, "s-neon-fb", "google/antigravity", "gemini-4-neon", "high")
		wpReq, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, RequestInput{
			Kind:      RequestAction,
			Project:   r.p.Key,
			Title:     "Server-filed task needing fallback assessor",
			ToolUseID: "auto:babysit-held:3014:2",
		})
		if err != nil {
			t.Fatal(err)
		}

		got, err := r.s.WithdrawRequest(r.ctx, neonHigh, wpReq.Ref, "Superseded by merged PR #980.")
		if err != nil {
			t.Fatalf("WithdrawRequest failed to fall through to direct provider: %v", err)
		}
		if got.State != RequestWithdrawn || got.Result.WithdrawalAssessor != "gpt-5.2" {
			t.Fatalf("got state=%s assessor=%q, want gpt-5.2", got.State, got.Result.WithdrawalAssessor)
		}
		if gwCalls != 2 || directCalls != 1 {
			t.Fatalf("calls gw=%d direct=%d, want gw=2 direct=1", gwCalls, directCalls)
		}
	})

	// Audit #7331.2: a direct (non-gateway) provider returning an under-bar
	// served model is pruned cleanly and falls through to the next chain entry.
	t.Run("direct_provider_underbar_prunes_and_falls_through_to_next_entry", func(t *testing.T) {
		r := newReqEnv(t)
		var direct1Calls, direct2Calls atomic.Int32
		direct1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			direct1Calls.Add(1)
			// Configured as gpt-5.2 in chain, but answers as under-bar sonnet 5.5 medium.
			writeChatResp(w, "claude-sonnet-5-5-medium", approveJSON)
		}))
		t.Cleanup(func() { r.s.Wait(); direct1.Close() })
		direct2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			direct2Calls.Add(1)
			writeChatResp(w, "claude-opus-5-5", approveJSON)
		}))
		t.Cleanup(func() { r.s.Wait(); direct2.Close() })

		r.s.LLM = gatewayClient()
		p1, err := r.s.CreateAIProvider(r.ctx, r.admin, AIProviderInput{
			Name:    ptr("direct-underbar"),
			Kind:    ptr("openai"),
			BaseURL: ptr(direct1.URL),
			APIKey:  ptr("sk-1"),
		})
		if err != nil {
			t.Fatal(err)
		}
		p2, err := r.s.CreateAIProvider(r.ctx, r.admin, AIProviderInput{
			Name:    ptr("direct-flagship"),
			Kind:    ptr("openai"),
			BaseURL: ptr(direct2.URL),
			APIKey:  ptr("sk-2"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.s.SetAITask(r.ctx, r.admin, "review", p1.ID, "gpt-5.2", []ChainModel{
			{ProviderID: p2.ID, Model: "claude-opus-5-5"},
		}); err != nil {
			t.Fatal(err)
		}

		neonHigh := makeSession(t, r, "s-neon-direct", "google/antigravity", "gemini-4-neon", "high")
		wpReq, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, RequestInput{
			Kind:      RequestAction,
			Project:   r.p.Key,
			Title:     "Server-filed task testing direct prune",
			ToolUseID: "auto:babysit-held:3014:3",
		})
		if err != nil {
			t.Fatal(err)
		}

		got, err := r.s.WithdrawRequest(r.ctx, neonHigh, wpReq.Ref, "Superseded by PR #985.")
		if err != nil {
			t.Fatalf("WithdrawRequest failed after pruning direct under-bar entry: %v", err)
		}
		if got.State != RequestWithdrawn || got.Result.WithdrawalAssessor != "claude-opus-5-5" {
			t.Fatalf("got state=%s assessor=%q, want claude-opus-5-5", got.State, got.Result.WithdrawalAssessor)
		}
		if direct1Calls.Load() != 1 || direct2Calls.Load() != 1 {
			t.Fatalf("calls direct1=%d direct2=%d, want 1 and 1", direct1Calls.Load(), direct2Calls.Load())
		}
	})

	// Audit #7331.3: exhausting maxCrossFamilyQualifyAttempts on distinct
	// under-bar answers fails closed with ErrForbidden, leaves the request
	// open, and does not park the shared gateway route.
	t.Run("retry_exhaustion_fails_closed_without_parking_gateway", func(t *testing.T) {
		r := newReqEnv(t)
		var mode atomic.Int32
		var calls atomic.Int32
		underBarModels := []string{
			"nvidia/qwen/qwen4-35b-a3b",
			"vendor/kimi-k2-5",
			"vendor/glm-5-3",
			"vendor/minimax-m3",
		}
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.Header.Get("X-Request-ID"), "wp-req-withdraw-") {
				http.Error(w, "ignored background task", http.StatusServiceUnavailable)
				return
			}
			n := int(calls.Add(1))
			if mode.Load() == 1 {
				writeChatResp(w, "claude-opus-5-5", approveJSON)
				return
			}
			mod := underBarModels[(n-1)%len(underBarModels)]
			writeChatResp(w, mod, approveJSON)
		}))
		t.Cleanup(func() { r.s.Wait(); gw.Close() })
		r.s.LLM = gatewayClient()
		if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid := r.s.gatewayID(r.ctx)
		if err := r.s.SetAITask(r.ctx, r.admin, "review", pid, "review", nil); err != nil {
			t.Fatal(err)
		}

		neonHigh := makeSession(t, r, "s-neon-exhaust", "google/antigravity", "gemini-4-neon", "high")
		wpReq, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, RequestInput{
			Kind:      RequestAction,
			Project:   r.p.Key,
			Title:     "Server-filed task testing retry exhaustion",
			ToolUseID: "auto:babysit-held:3014:4",
		})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := r.s.WithdrawRequest(r.ctx, neonHigh, wpReq.Ref, "Superseded by PR #988."); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "isn't ranked") {
			t.Fatalf("exhaustion err = %v, want ErrForbidden naming unranked model", err)
		}
		if got := calls.Load(); got != maxCrossFamilyQualifyAttempts {
			t.Fatalf("exhaustion calls = %d, want %d", got, maxCrossFamilyQualifyAttempts)
		}
		if cur, err := r.s.GetRequest(r.ctx, r.ana, wpReq.Ref, 0); err != nil || cur.State != RequestOpen {
			t.Fatalf("request mutated on retry exhaustion: state=%v err=%v", cur, err)
		}

		// Gateway route must remain unparked so a subsequent call succeeds.
		mode.Store(1)
		got, err := r.s.WithdrawRequest(r.ctx, neonHigh, wpReq.Ref, "Superseded by PR #988.")
		if err != nil || got.State != RequestWithdrawn {
			t.Fatalf("subsequent call after exhaustion failed: err=%v got=%+v", err, got)
		}
	})

	// Audit #7331.9: when a gateway ignores exclude and returns a model already
	// matched by the sent exclude list, the loop must NOT burn extra retries on
	// that gateway — it stops after 1 call and fails closed cleanly.
	t.Run("already_excluded_gateway_reply_does_not_retry_spin", func(t *testing.T) {
		r := newReqEnv(t)
		var calls atomic.Int32
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.Header.Get("X-Request-ID"), "wp-req-withdraw-") {
				http.Error(w, "ignored background task", http.StatusServiceUnavailable)
				return
			}
			calls.Add(1)
			// *sonnet* is already in the flagship pre-exclude list sent on attempt 1.
			writeChatResp(w, "antigravity-claude/claude-sonnet-5-5-medium", approveJSON)
		}))
		t.Cleanup(func() { r.s.Wait(); gw.Close() })
		r.s.LLM = gatewayClient()
		if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid := r.s.gatewayID(r.ctx)
		if err := r.s.SetAITask(r.ctx, r.admin, "review", pid, "review", nil); err != nil {
			t.Fatal(err)
		}

		neonHigh := makeSession(t, r, "s-neon-alrex", "google/antigravity", "gemini-4-neon", "high")
		wpReq, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, RequestInput{
			Kind:      RequestAction,
			Project:   r.p.Key,
			Title:     "Server-filed task testing already-excluded guard",
			ToolUseID: "auto:babysit-held:3014:5",
		})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := r.s.WithdrawRequest(r.ctx, neonHigh, wpReq.Ref, "Superseded by PR #989."); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "below flagship tier") {
			t.Fatalf("already-excluded reply err = %v, want ErrForbidden below flagship tier", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("gateway calls on already-excluded reply = %d, want 1 (no retry spin)", got)
		}
	})

	t.Run("eligible_assessor_rejection_never_retries_and_no_model_at_bar_does_not_park_gateway", func(t *testing.T) {
		r := newReqEnv(t)
		var mode atomic.Int32
		var calls atomic.Int32
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.Header.Get("X-Request-ID"), "wp-req-withdraw-") {
				http.Error(w, "ignored background task", http.StatusServiceUnavailable)
				return
			}
			calls.Add(1)
			switch mode.Load() {
			case 0:
				writeChatResp(w, "claude-opus-5-5", rejectJSON)
			case 1:
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "600")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"type":"no_model_at_bar","code":"no_model_at_bar","message":"no model at the quality bar"}}`))
			case 2:
				writeChatResp(w, "claude-opus-5-5", approveJSON)
			}
		}))
		t.Cleanup(func() { r.s.Wait(); gw.Close() })
		r.s.LLM = gatewayClient()
		if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid := r.s.gatewayID(r.ctx)
		if err := r.s.SetAITask(r.ctx, r.admin, "review", pid, "review", nil); err != nil {
			t.Fatal(err)
		}

		neonHigh := makeSession(t, r, "s-neon-nopark", "google/antigravity", "gemini-4-neon", "high")
		sonnetHigh := makeSession(t, r, "s-sonnet-nopark", "anthropic/claude-code", "claude-sonnet-5-5", "high")
		reqItem, _, err := r.s.CreateRequest(r.ctx, sonnetHigh, RequestInput{
			Kind:  RequestAction,
			Title: "Rotate prod signing key",
		})
		if err != nil {
			t.Fatal(err)
		}

		// 1. Eligible assessor disagrees -> fail closed immediately with 1 call (no verdict shopping).
		mode.Store(0)
		if _, err := r.s.WithdrawRequest(r.ctx, neonHigh, reqItem.Ref, "Claiming key rotation is unnecessary."); !errors.Is(err, ErrForbidden) {
			t.Fatalf("rejected withdrawal err = %v, want ErrForbidden", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("assessor calls on eligible rejection = %d, want 1", got)
		}

		// 2. Per-request no_model_at_bar fails closed AND must NOT park the shared gateway route.
		mode.Store(1)
		if _, err := r.s.WithdrawRequest(r.ctx, neonHigh, reqItem.Ref, "Superseded by automated rotation."); !errors.Is(err, ErrForbidden) {
			t.Fatalf("no_model_at_bar err = %v, want ErrForbidden", err)
		}
		mode.Store(2)
		got, err := r.s.WithdrawRequest(r.ctx, neonHigh, reqItem.Ref, "Superseded by automated rotation in PR #990.")
		if err != nil {
			t.Fatalf("subsequent withdrawal blocked by parked gateway route: %v", err)
		}
		if got.State != RequestWithdrawn {
			t.Fatalf("state = %s, want withdrawn", got.State)
		}
	})
}
