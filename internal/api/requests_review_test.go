package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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

	// When nothing is held, /api/v1/waiting returns an empty array (not null or omitted)
	// for flagged_requests, matching requests and hooks (c12899).
	if code, raw := e.person.do("GET", "/api/v1/waiting", nil); code != http.StatusOK {
		t.Fatalf("waiting (no held) status = %d", code)
	} else if !strings.Contains(string(raw), `"flagged_requests":[]`) || !strings.Contains(string(raw), `"flagged_count":0`) {
		t.Fatalf("waiting (no held) JSON missing empty flagged_requests/flagged_count: %s", string(raw))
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

	// /api/v1/waiting holds concerns/misdirected requests out of primary Requests/Total
	// and exposes them in FlaggedRequests so humans can still inspect or override (WP-2857).
	var waiting core.Waiting
	if code := e.person.json("GET", "/api/v1/waiting", nil, &waiting); code != http.StatusOK {
		t.Fatalf("waiting status = %d", code)
	}
	if len(waiting.Requests) != 0 || waiting.Total != 0 {
		t.Fatalf("flagged request leaked into primary waiting inbox: requests=%d total=%d", len(waiting.Requests), waiting.Total)
	}
	if len(waiting.FlaggedRequests) != 1 || waiting.FlaggedCount != 1 || waiting.FlaggedRequests[0].AdversarialReview == nil || waiting.FlaggedRequests[0].AdversarialReview.Verdict != core.RequestVerdictConcerns {
		t.Fatalf("waiting flagged requests missing review: %+v", waiting.FlaggedRequests)
	}

	// /api/v1/requests?review=clear|flagged|unheld|held.
	var clearPage, flaggedPage, unheldPage, heldPage core.RequestPage
	if code := e.person.json("GET", "/api/v1/requests?state=open&review=clear", nil, &clearPage); code != http.StatusOK || len(clearPage.Requests) != 0 {
		t.Fatalf("review=clear status=%d len=%d, want 200/0", code, len(clearPage.Requests))
	}
	if code := e.person.json("GET", "/api/v1/requests?state=open&review=flagged", nil, &flaggedPage); code != http.StatusOK || len(flaggedPage.Requests) != 1 {
		t.Fatalf("review=flagged status=%d len=%d, want 200/1", code, len(flaggedPage.Requests))
	}
	if code := e.person.json("GET", "/api/v1/requests?state=open&review=unheld", nil, &unheldPage); code != http.StatusOK || len(unheldPage.Requests) != 0 {
		t.Fatalf("review=unheld status=%d len=%d, want 200/0", code, len(unheldPage.Requests))
	}
	if code := e.person.json("GET", "/api/v1/requests?state=open&review=held", nil, &heldPage); code != http.StatusOK || len(heldPage.Requests) != 1 {
		t.Fatalf("review=held status=%d len=%d, want 200/1", code, len(heldPage.Requests))
	}

	// MCP requestLine / requestText surface adversarial review verdict & findings so
	// asking agents reading via MCP see why their request was flagged.
	line := requestLine(&after)
	if !strings.Contains(line, "[review: concerns]") {
		t.Errorf("requestLine missing flagged verdict: %q", line)
	}
	txt := requestText(&after)
	for _, want := range []string{
		"Adversarial review: concerns",
		"No backup before destructive command",
		"Run wp backup first",
	} {
		if !strings.Contains(txt, want) {
			t.Errorf("requestText missing %q:\n%s", want, txt)
		}
	}
}
