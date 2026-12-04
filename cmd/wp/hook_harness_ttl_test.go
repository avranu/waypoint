//go:build !windows

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// WP-2166: idle prompt digest TTL expires without Stop when invocationNum is
// absent, but never overrides an advancing invocationNum or active PostToolUse.
func TestAntigravityPreInvocationPromptTTL(t *testing.T) {
	var mu sync.Mutex
	var prompts int
	var stopReplyText string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/sessions/hook" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Events []struct {
				Event string `json:"event"`
			} `json:"events"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		isStop := false
		for _, ev := range req.Events {
			if ev.Event == harness.EventUserPromptSubmit {
				prompts++
			}
			if ev.Event == harness.EventStop {
				isStop = true
			}
		}
		text := ""
		if isStop && stopReplyText != "" {
			text = stopReplyText
			stopReplyText = ""
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"text": text})
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "test-token")
	t.Setenv("WAYPOINT_MACHINE", "agy-box")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	cwd := t.TempDir()

	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return prompts
	}

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	prevNow := hookNow
	hookNow = func() time.Time { return now }
	t.Cleanup(func() { hookNow = prevNow })

	// PostToolUse refreshes UpdatedAt across a long turn; idle past TTL expires
	// even when invocationNum and initialNumSteps match identically.
	const sidTTL = "conv-agy-ttl"
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidTTL, "cwd": cwd, "hookEventName": "PreInvocation",
		"initialNumSteps": 1, "lastUserInput": "continue",
	}, false)
	now = now.Add(20 * time.Minute)
	runHarnessHook(t, newC(), "antigravity", harness.KindPostTool, map[string]any{
		"conversationId": sidTTL, "cwd": cwd, "hookEventName": "PostToolUse",
		"toolCall": map[string]any{"id": "tc-1", "name": "run_command", "args": map[string]any{"CommandLine": "go test ./..."}},
	}, false)
	now = now.Add(20 * time.Minute) // 40m since PreInvocation, 20m since PostToolUse
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidTTL, "cwd": cwd, "hookEventName": "PreInvocation",
		"initialNumSteps": 1, "lastUserInput": "continue",
	}, false)
	if got := count(); got != 1 {
		t.Fatalf("long active turn with PostToolUse should not expire: prompts = %d, want 1", got)
	}
	now = now.Add(harnessPromptTTL + time.Minute)
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidTTL, "cwd": cwd, "hookEventName": "PreInvocation",
		"initialNumSteps": 1, "lastUserInput": "continue",
	}, false)
	if got := count(); got != 2 {
		t.Fatalf("expired digest after crash without Stop: prompts = %d, want 2", got)
	}

	// An advancing invocationNum proves same turn even across a gap > TTL.
	const sidLongModel = "conv-agy-long-model"
	before := count()
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidLongModel, "cwd": cwd, "hookEventName": "PreInvocation",
		"invocationNum": 0, "initialNumSteps": 1, "lastUserInput": "continue",
	}, false)
	now = now.Add(harnessPromptTTL + 5*time.Minute)
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidLongModel, "cwd": cwd, "hookEventName": "PreInvocation",
		"invocationNum": 1, "initialNumSteps": 3, "lastUserInput": "continue",
	}, false)
	if got := count() - before; got != 1 {
		t.Fatalf("advancing invocationNum after >TTL gap should stay same turn: prompts = %d, want 1", got)
	}

	// Exact TTL boundary: equal to harnessPromptTTL does not expire; +1ns does (2776.9).
	const sidBoundary = "conv-agy-ttl-boundary"
	before = count()
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidBoundary, "cwd": cwd, "hookEventName": "PreInvocation",
		"initialNumSteps": 1, "lastUserInput": "continue",
	}, false)
	now = now.Add(harnessPromptTTL)
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidBoundary, "cwd": cwd, "hookEventName": "PreInvocation",
		"initialNumSteps": 1, "lastUserInput": "continue",
	}, false)
	if got := count() - before; got != 1 {
		t.Fatalf("exact TTL boundary should not expire: prompts = %d, want 1", got)
	}
	now = now.Add(harnessPromptTTL + time.Nanosecond)
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidBoundary, "cwd": cwd, "hookEventName": "PreInvocation",
		"initialNumSteps": 1, "lastUserInput": "continue",
	}, false)
	if got := count() - before; got != 2 {
		t.Fatalf("TTL + 1ns should expire: prompts = %d, want 2", got)
	}

	// Background work (Stop with fullyIdle=false) can legitimately run longer
	// than harnessPromptTTL: resuming with the same last prompt must stay a
	// continuation and keep the session's Unattended guard intact (2784.1).
	const sidContBG = "conv-agy-cont-bg-long"
	before = count()
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidContBG, "cwd": cwd, "hookEventName": "PreInvocation",
		"initialNumSteps": 1, "lastUserInput": "continue",
	}, false)
	markSessionUnattended(t, newC(), sidContBG)
	runHarnessHook(t, newC(), "antigravity", harness.KindStop, map[string]any{
		"conversationId": sidContBG, "cwd": cwd, "hookEventName": "Stop", "fullyIdle": false,
	}, false)
	now = now.Add(harnessPromptTTL + 30*time.Minute)
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidContBG, "cwd": cwd, "hookEventName": "PreInvocation",
		"initialNumSteps": 5, "lastUserInput": "continue",
	}, false)
	if got := count() - before; got != 1 {
		t.Fatalf("long background-work resume after >TTL should remain a continuation: prompts = %d, want 1", got)
	}
	if newC().loadState().Unattended[sidContBG].IsZero() {
		t.Fatalf("long background-work resume after >TTL cleared unattended flag")
	}

	// Same guarantee when Stop(fullyIdle=false) also receives non-empty server
	// reply text (which produces Decision="continue"): must still store a
	// background continuation (harnessBackgroundTTL) so >TTL resumes keep
	// Unattended (2785.1).
	const sidContBGText = "conv-agy-cont-bg-text"
	before = count()
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidContBGText, "cwd": cwd, "hookEventName": "PreInvocation",
		"initialNumSteps": 1, "lastUserInput": "continue",
	}, false)
	markSessionUnattended(t, newC(), sidContBGText)
	mu.Lock()
	stopReplyText = "queued review finding while background runs"
	mu.Unlock()
	runHarnessHook(t, newC(), "antigravity", harness.KindStop, map[string]any{
		"conversationId": sidContBGText, "cwd": cwd, "hookEventName": "Stop", "fullyIdle": false,
	}, false)
	now = now.Add(harnessPromptTTL + 30*time.Minute)
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidContBGText, "cwd": cwd, "hookEventName": "PreInvocation",
		"initialNumSteps": 5, "lastUserInput": "continue",
	}, false)
	if got := count() - before; got != 1 {
		t.Fatalf("Stop(fullyIdle=false) with server text resumed after >TTL should remain a continuation: prompts = %d, want 1", got)
	}
	if newC().loadState().Unattended[sidContBGText].IsZero() {
		t.Fatalf("Stop(fullyIdle=false) with server text resumed after >TTL cleared unattended flag")
	}

	// A Stop(decision=continue) continuation (immediate continuation, not
	// background work) expires after harnessPromptTTL if never resumed (2776.1).
	const sidContReasonTTL = "conv-agy-cont-reason-ttl"
	before = count()
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidContReasonTTL, "cwd": cwd, "hookEventName": "PreInvocation",
		"initialNumSteps": 1, "lastUserInput": "continue",
	}, false)
	newC().setHarnessContinuation(sidContReasonTTL, promptDigest("please keep going"))
	now = now.Add(harnessPromptTTL + time.Minute)
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidContReasonTTL, "cwd": cwd, "hookEventName": "PreInvocation",
		"initialNumSteps": 3, "lastUserInput": "continue",
	}, false)
	if got := count() - before; got != 2 {
		t.Fatalf("expired Stop(continue) continuation should not swallow prompt: prompts = %d, want 2", got)
	}

	// A clearing Stop(fullyIdle=true) clears any armed background continuation.
	const sidClearBG = "conv-agy-clear-bg"
	before = count()
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidClearBG, "cwd": cwd, "hookEventName": "PreInvocation",
		"initialNumSteps": 1, "lastUserInput": "continue",
	}, false)
	runHarnessHook(t, newC(), "antigravity", harness.KindStop, map[string]any{
		"conversationId": sidClearBG, "cwd": cwd, "hookEventName": "Stop", "fullyIdle": false,
	}, false)
	runHarnessHook(t, newC(), "antigravity", harness.KindStop, map[string]any{
		"conversationId": sidClearBG, "cwd": cwd, "hookEventName": "Stop", "fullyIdle": true,
	}, false)
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": sidClearBG, "cwd": cwd, "hookEventName": "PreInvocation",
		"initialNumSteps": 1, "lastUserInput": "continue",
	}, false)
	if got := count() - before; got != 2 {
		t.Fatalf("same prompt after Stop(fullyIdle=true) should fire: prompts = %d, want 2", got)
	}
}
