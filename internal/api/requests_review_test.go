package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestRequestAdversarialReviewAPI(t *testing.T) {
	e := newReqEnv(t)
	var failGateway atomic.Bool
	failGateway.Store(true)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failGateway.Load() {
			http.Error(w, `{"error":{"message":"temporary upstream failure"}}`, http.StatusBadGateway)
			return
		}
		ans, _ := json.Marshal(map[string]any{
			"verdict": "concerns",
			"summary": "Command runs against production database without a backup step.",
			"findings": []map[string]any{
				{
					"severity": "high",
					"category": "risk",
					"title":    "No backup before destructive command",
					"detail":   "Take a snapshot before mutating production state.",
				},
			},
			"suggested_alternative": "Run wp backup first, then execute the migration.",
		})
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-OpenLLMs-Model", "deepseek/deepseek-v4.1-flash")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "deepseek/deepseek-v4.1-flash",
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": string(ans)}},
			},
		})
	}))
	t.Cleanup(ts.Close)
	if err := e.svc.EnsureLLMGateway(t.Context(), core.GatewaySetup{
		BaseURL:    ts.URL,
		APIKey:     "test-key",
		Extensions: slices.Clone(core.GatewayExtensions),
	}); err != nil {
		t.Fatal(err)
	}

	var created struct {
		*core.Request
		New bool `json:"new"`
	}
	if code := e.agent.json("POST", "/api/v1/requests", map[string]any{
		"project": e.project.Key,
		"kind":    "command",
		"title":   "Run prod migration",
		"cells":   []map[string]any{{"command": "sqlite3 /srv/wp.db 'DELETE FROM old_rows;'"}},
	}, &created); code != http.StatusOK {
		t.Fatalf("create status = %d", code)
	}
	e.svc.Wait()

	// First attempt errored gracefully; API exposes error state without blocking.
	var got core.Request
	if code := e.person.json("GET", "/api/v1/requests/"+created.Ref+"?peek=1", nil, &got); code != http.StatusOK {
		t.Fatalf("get status = %d", code)
	}
	if got.AdversarialReview == nil || got.AdversarialReview.Status != core.RequestReviewError {
		t.Fatalf("expected error review on first attempt, got %+v", got.AdversarialReview)
	}

	// Agents cannot trigger manual review retries.
	if code, _ := e.agent.do("POST", "/api/v1/requests/"+created.Ref+"/review", nil); code != http.StatusForbidden {
		t.Fatalf("agent POST /review status = %d, want 403", code)
	}

	// Person retries via POST /api/v1/requests/{ref}/review once the gateway recovers.
	failGateway.Store(false)
	var retried core.Request
	if code := e.person.json("POST", "/api/v1/requests/"+created.Ref+"/review", nil, &retried); code != http.StatusOK {
		t.Fatalf("person POST /review status = %d", code)
	}
	e.svc.Wait()

	var after core.Request
	if code := e.person.json("GET", "/api/v1/requests/"+created.Ref+"?peek=1", nil, &after); code != http.StatusOK {
		t.Fatalf("get after retry status = %d", code)
	}
	if after.AdversarialReview == nil || after.AdversarialReview.Status != core.RequestReviewDone || after.AdversarialReview.Verdict != core.RequestVerdictConcerns {
		t.Fatalf("after retry AdversarialReview = %+v, want done/concerns", after.AdversarialReview)
	}
	if len(after.AdversarialReview.Findings) != 1 || after.AdversarialReview.SuggestedAlternative == "" {
		t.Fatalf("missing findings/alternative: %+v", after.AdversarialReview)
	}

	// /api/v1/waiting also surfaces the review verdict.
	var waiting core.Waiting
	if code := e.person.json("GET", "/api/v1/waiting", nil, &waiting); code != http.StatusOK {
		t.Fatalf("waiting status = %d", code)
	}
	if len(waiting.Requests) != 1 || waiting.Requests[0].AdversarialReview == nil || waiting.Requests[0].AdversarialReview.Verdict != core.RequestVerdictConcerns {
		t.Fatalf("waiting request missing review: %+v", waiting.Requests)
	}
}
