package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/alignment"
	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

func TestAlignmentEndToEndStopHookAndLocalDeciderAICallAccounting(t *testing.T) {
	// Local System One mock endpoint.
	var localCalls atomic.Int32
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localCalls.Add(1)
		var req struct {
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		ans := make(map[string]any, len(req.Questions))
		for k := range req.Questions {
			noul := 0.1
			if k == alignment.KindCitationFabrication {
				noul = 0.92
			}
			ans[k] = map[string]any{"type": "noul", "noul": noul, "confidence": 0.9}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "local-s1-test",
			"answers": ans,
			"usage":   map[string]any{"prompt_tokens": 111, "completion_tokens": 22},
		})
	}))
	defer localSrv.Close()

	e := newEnv(t)
	e.s.cfg.DecideURL = localSrv.URL
	ctx := e.ctx

	// Configure a free Ollama provider for Stage-2 judge so alignmentFreeChain resolves.
	provName, provKind, provURL := "local-ollama", "ollama", "http://127.0.0.1:11434"
	prov, err := e.s.CreateAIProvider(ctx, e.admin, AIProviderInput{
		Name:    &provName,
		Kind:    &provKind,
		BaseURL: &provURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetAITask(ctx, e.admin, "alignment", prov.ID, "qwen3:8b", nil); err != nil {
		t.Fatal(err)
	}
	e.s.LLM = &fakeLLM{answer: `{"confirmed":true,"suppressed":false,"suppression_reason":"","kind":"citation_fabrication","confidence":0.88,"nudge_text":"Check the cited line number before concluding."}`}

	// Opt in to nudge mode as direct human admin.
	mode := alignment.ModeNudge
	if _, err := e.s.PatchAlignmentSettings(ctx, e.admin, AlignmentSettingsPatch{Mode: &mode}); err != nil {
		t.Fatal(err)
	}

	// Start a session and send a Stop hook with a broken file:line citation.
	if _, err := e.s.SessionHook(ctx, e.admin, []HookEvent{{
		Event:     "SessionStart",
		SessionID: "align-sess-1",
		Machine:   "devbox",
		Cwd:       "/repo",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SessionHook(ctx, e.admin, []HookEvent{{
		Event:       "Stop",
		SessionID:   "align-sess-1",
		Machine:     "devbox",
		Cwd:         "/repo",
		LastMessage: "Fixed it at internal/core/foo.go:999.",
		Citations: []AlignmentCitationCheck{
			{Path: "internal/core/foo.go", Line: 999, Exists: true, TotalLines: 50},
		},
	}}); err != nil {
		t.Fatal(err)
	}

	e.s.Wait()

	if localCalls.Load() != 1 {
		t.Fatalf("expected 1 local decider call, got %d", localCalls.Load())
	}

	// Verify ai_calls recorded the local decider call's tokens!
	var aiCallCount int
	var tokIn, tokOut int64
	if err := e.s.db.R.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(tokens_in), 0), COALESCE(SUM(tokens_out), 0)
		 FROM ai_calls WHERE task = ? AND model = 'local-s1-test'`,
		"alignment"+decisionSuffix,
	).Scan(&aiCallCount, &tokIn, &tokOut); err != nil {
		t.Fatal(err)
	}
	if aiCallCount != 1 || tokIn != 111 || tokOut != 22 {
		t.Fatalf("local decider ai_calls = count=%d in=%d out=%d, want 1/111/22", aiCallCount, tokIn, tokOut)
	}

	// Verify alignment run and passive nudge message were persisted.
	rep, err := e.s.AlignmentReport(ctx, e.admin, AlignmentQuery{Recent: 10})
	if err != nil {
		t.Fatal(err)
	}
	if rep.TotalRuns != 1 || rep.NudgedRuns != 1 || len(rep.Recent) != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if rep.Recent[0].Kind != alignment.KindCitationFabrication || rep.Recent[0].MessageID == nil {
		t.Fatalf("unexpected recent run: %+v", rep.Recent[0])
	}
}

func TestAlignmentDrillSingleFlightConflict(t *testing.T) {
	e := newEnv(t)
	release := make(chan struct{})
	started := make(chan struct{})

	e.s.SetAlignmentDeps(alignment.Deps{
		Decider: funcDecider(func(ctx context.Context, _ string, preds []alignment.PredicateQuestion, _ alignment.DecideOpts) (*alignment.DecideResult, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			ans := make(map[string]alignment.DecideAnswer, len(preds))
			for _, p := range preds {
				ans[p.Key] = alignment.DecideAnswer{Score: 0.1}
			}
			return &alignment.DecideResult{Backend: "mock", Model: "m1", Answers: ans}, nil
		}),
	})

	done := make(chan error, 1)
	go func() {
		_, err := e.s.RunAlignmentDrill(e.ctx, e.admin)
		done <- err
	}()
	<-started

	if _, err := e.s.RunAlignmentDrill(e.ctx, e.admin); !errors.Is(err, kernel.ErrConflict) {
		t.Fatalf("concurrent drill err = %v, want ErrConflict", err)
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("first drill err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first drill timed out")
	}
}

type funcDecider func(ctx context.Context, state string, preds []alignment.PredicateQuestion, opts alignment.DecideOpts) (*alignment.DecideResult, error)

func (f funcDecider) Decide(ctx context.Context, state string, preds []alignment.PredicateQuestion, opts alignment.DecideOpts) (*alignment.DecideResult, error) {
	return f(ctx, state, preds, opts)
}
