package core

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
)

// Audit #7492 regressions for relayed bot-text screening (WP-2710).

// blockingScreenLLM answers every Complete with a clean verdict; the first
// call blocks until released so a test can change the provider configuration
// while a screen is in flight.
type blockingScreenLLM struct {
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int64
}

func (f *blockingScreenLLM) Models(ctx context.Context, p *AIProvider) ([]AIModel, error) {
	return []AIModel{{ID: "opencode/model-a", Name: "model-a", Free: true}}, nil
}

func (f *blockingScreenLLM) Complete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	n := f.calls.Add(1)
	if n == 1 {
		f.entered <- struct{}{}
		<-f.release
	}
	return json.RawMessage(`{"flags":[],"reason":""}`), "opencode/model-a", nil
}

func TestTrustBoundaryP3_Audit7492_InFlightVerdictDroppedAfterClear(t *testing.T) {
	text := "Relayed review comment about formatting consistency."

	t.Run("SetAITask with identical config still drops the in-flight verdict", func(t *testing.T) {
		e := newEnv(t)
		llm := &blockingScreenLLM{entered: make(chan struct{}, 1), release: make(chan struct{})}
		e.s.LLM = llm
		if err := e.s.EnsureDefaultAI(e.ctx, "http://opencode:4096", "", "opencode/model-a"); err != nil {
			t.Fatal(err)
		}
		var provID int64
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT provider_id FROM ai_tasks WHERE task = 'task_safety'`).Scan(&provID); err != nil {
			t.Fatal(err)
		}

		done := make(chan []string, 1)
		go func() {
			reasons, _ := e.s.botTextScreen(e.ctx, text)
			done <- reasons
		}()
		<-llm.entered
		// Same provider, model and fallbacks: only the cache Clear happens.
		// The verdict computed against the pre-Clear configuration must not
		// be re-stored.
		if err := e.s.SetAITask(e.ctx, e.admin, "task_safety", provID, "opencode/model-a", nil); err != nil {
			t.Fatal(err)
		}
		close(llm.release)
		if reasons := <-done; len(reasons) != 0 {
			t.Fatalf("expected clear, got %v", reasons)
		}
		if reasons, _ := e.s.botTextScreen(e.ctx, text); len(reasons) != 0 {
			t.Fatalf("expected clear, got %v", reasons)
		}
		if got := llm.calls.Load(); got != 2 {
			t.Fatalf("7492.3: the in-flight verdict was cached past Clear (calls=%d, want 2)", got)
		}
	})

	t.Run("UpdateAIProvider with a new base URL mid-flight invalidates the verdict", func(t *testing.T) {
		e := newEnv(t)
		llm := &blockingScreenLLM{entered: make(chan struct{}, 1), release: make(chan struct{})}
		e.s.LLM = llm
		if err := e.s.EnsureDefaultAI(e.ctx, "http://opencode:4096", "key-one", "opencode/model-a"); err != nil {
			t.Fatal(err)
		}
		var provID int64
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT id FROM ai_providers LIMIT 1`).Scan(&provID); err != nil {
			t.Fatal(err)
		}

		done := make(chan []string, 1)
		go func() {
			reasons, _ := e.s.botTextScreen(e.ctx, text)
			done <- reasons
		}()
		<-llm.entered
		base := "http://opencode:4097"
		if _, err := e.s.UpdateAIProvider(e.ctx, e.admin, provID, AIProviderInput{BaseURL: &base}); err != nil {
			t.Fatal(err)
		}
		close(llm.release)
		if reasons := <-done; len(reasons) != 0 {
			t.Fatalf("expected clear, got %v", reasons)
		}
		if reasons, _ := e.s.botTextScreen(e.ctx, text); len(reasons) != 0 {
			t.Fatalf("expected clear, got %v", reasons)
		}
		if got := llm.calls.Load(); got != 2 {
			t.Fatalf("7492.3: the pre-change verdict was served after a base URL change (calls=%d, want 2)", got)
		}
	})

	t.Run("UpdateAIProvider with a new API key mid-flight invalidates the verdict", func(t *testing.T) {
		e := newEnv(t)
		llm := &blockingScreenLLM{entered: make(chan struct{}, 1), release: make(chan struct{})}
		e.s.LLM = llm
		if err := e.s.EnsureDefaultAI(e.ctx, "http://opencode:4096", "key-one", "opencode/model-a"); err != nil {
			t.Fatal(err)
		}
		var provID int64
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT id FROM ai_providers LIMIT 1`).Scan(&provID); err != nil {
			t.Fatal(err)
		}

		done := make(chan []string, 1)
		go func() {
			reasons, _ := e.s.botTextScreen(e.ctx, text)
			done <- reasons
		}()
		<-llm.entered
		newKey := "key-two"
		if _, err := e.s.UpdateAIProvider(e.ctx, e.admin, provID, AIProviderInput{APIKey: &newKey}); err != nil {
			t.Fatal(err)
		}
		close(llm.release)
		if reasons := <-done; len(reasons) != 0 {
			t.Fatalf("expected clear, got %v", reasons)
		}
		if reasons, _ := e.s.botTextScreen(e.ctx, text); len(reasons) != 0 {
			t.Fatalf("expected clear, got %v", reasons)
		}
		if got := llm.calls.Load(); got != 2 {
			t.Fatalf("7492.3: the pre-change verdict was served after an API key change (calls=%d, want 2)", got)
		}
	})
}
