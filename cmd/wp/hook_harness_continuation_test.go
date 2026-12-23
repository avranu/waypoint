//go:build !windows

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// WP-2166, Audit #2786: a pending continuation (background work or a Stop
// continue reply) may suppress the resume it was armed for, but never the
// person's own prompt once it is stale, orphaned, or dropped too early.
func TestAntigravityContinuationBounds(t *testing.T) {
	var mu sync.Mutex
	prompts := map[string]int{}
	armedAtStop := map[string]bool{}
	var newC func() *cli
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/sessions/hook" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Events []struct {
				Event     string `json:"event"`
				SessionID string `json:"session_id"`
			} `json:"events"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, ev := range req.Events {
			switch ev.Event {
			case harness.EventUserPromptSubmit:
				mu.Lock()
				prompts[ev.SessionID]++
				mu.Unlock()
			case harness.EventStop:
				// 2786.5: the background continuation is in state before the
				// Stop hook makes its server requests.
				armed := newC().loadState().HarnessContinuation[ev.SessionID] != ""
				mu.Lock()
				armedAtStop[ev.SessionID] = armed
				mu.Unlock()
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "test-token")
	t.Setenv("WAYPOINT_MACHINE", "agy-box")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	cwd := t.TempDir()

	newC = func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	count := func(sid string) int {
		mu.Lock()
		defer mu.Unlock()
		return prompts[sid]
	}
	var nowMu sync.Mutex
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	prevNow := hookNow
	hookNow = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }
	t.Cleanup(func() { hookNow = prevNow })
	advance := func(d time.Duration) { nowMu.Lock(); now = now.Add(d); nowMu.Unlock() }

	pre := func(sid, prompt string, steps int) string {
		return runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
			"conversationId": sid, "cwd": cwd, "hookEventName": "PreInvocation",
			"invocationNum": 0, "initialNumSteps": steps, "lastUserInput": prompt,
		}, false)
	}
	stopBG := func(sid string) {
		runHarnessHook(t, newC(), "antigravity", harness.KindStop, map[string]any{
			"conversationId": sid, "cwd": cwd, "hookEventName": "Stop", "fullyIdle": false,
		}, false)
	}
	unattended := func(sid string) bool { return !newC().loadState().Unattended[sid].IsZero() }

	// 2786.1: background work that never resumes the model does not swallow
	// the person's repeated prompt past harnessBackgroundTTL...
	const sidStale = "conv-bg-stale"
	pre(sidStale, "continue", 1)
	markSessionUnattended(t, newC(), sidStale)
	stopBG(sidStale)
	advance(7 * 24 * time.Hour)
	pre(sidStale, "continue", 9)
	if got := count(sidStale); got != 2 {
		t.Fatalf("stale background continuation swallowed the repeated prompt: prompts = %d, want 2", got)
	}
	if unattended(sidStale) {
		t.Fatalf("stale background continuation kept the unattended mark")
	}

	// ...while a resume within it (well past the 30m prompt TTL) stays one.
	const sidLong = "conv-bg-long"
	pre(sidLong, "continue", 1)
	markSessionUnattended(t, newC(), sidLong)
	stopBG(sidLong)
	mu.Lock()
	armed := armedAtStop[sidLong]
	mu.Unlock()
	if !armed {
		t.Fatalf("background continuation was not armed before the Stop's server request (2786.5)")
	}
	advance(harnessBackgroundTTL - time.Minute)
	pre(sidLong, "continue", 5)
	if got := count(sidLong); got != 1 || !unattended(sidLong) {
		t.Fatalf("background resume within harnessBackgroundTTL: prompts = %d, unattended = %v; want 1, true", got, unattended(sidLong))
	}

	// 2786.2: a continuation written by an older wp has no deadline and
	// counts as expired, even with no prompt entry to compare against.
	const sidLegacy = "conv-legacy-cont"
	if err := newC().updateState(func(s *State) {
		if s.HarnessContinuation == nil {
			s.HarnessContinuation = map[string]string{}
		}
		s.HarnessContinuation[sidLegacy] = promptDigest("anything")
	}); err != nil {
		t.Fatal(err)
	}
	if out := pre(sidLegacy, "/wp btw legacy", 1); !strings.Contains(out, `"terminationBehavior":"terminate"`) {
		t.Fatalf("legacy timestampless continuation swallowed /wp btw: %s", out)
	}
	if notes := newC().loadState().Notes[sidLegacy]; len(notes) != 1 || notes[0].Text != "legacy" {
		t.Fatalf("legacy /wp btw note not stored: %+v", notes)
	}
	pre(sidLegacy, "anything", 1)
	if got := count(sidLegacy); got != 1 {
		t.Fatalf("legacy timestampless continuation swallowed a matching prompt: prompts = %d, want 1", got)
	}

	// 2786.3: a live continuation whose prompt entry is gone does not
	// swallow a different prompt.
	const sidOrphan = "conv-orphan-cont"
	pre(sidOrphan, "build it", 1)
	stopBG(sidOrphan)
	if err := newC().updateState(func(s *State) {
		delete(s.HarnessPrompts, sidOrphan)
		delete(s.HarnessPromptMeta, sidOrphan)
	}); err != nil {
		t.Fatal(err)
	}
	pre(sidOrphan, "something else", 3)
	if got := count(sidOrphan); got != 2 {
		t.Fatalf("orphaned continuation swallowed a different prompt: prompts = %d, want 2", got)
	}

	// 2786.4: a /wp command while background work is pending ends no turn
	// and keeps the continuation, so the background resume stays one.
	const sidSlash = "conv-bg-slash"
	pre(sidSlash, "build it", 1)
	markSessionUnattended(t, newC(), sidSlash)
	stopBG(sidSlash)
	if out := pre(sidSlash, "/wp btw x", 2); !strings.Contains(out, `"terminationBehavior":"terminate"`) {
		t.Fatalf("/wp btw did not stop the turn: %s", out)
	}
	pre(sidSlash, "build it", 4)
	if got := count(sidSlash); got != 1 || !unattended(sidSlash) {
		t.Fatalf("background resume after /wp btw: prompts = %d, unattended = %v; want 1, true", got, unattended(sidSlash))
	}

	// 2786.3: past the cap, the continuations nearest their deadline go
	// first, never a live session's newer one.
	c := newC()
	for i := range harnessStateCap + 5 {
		advance(time.Second)
		c.setBackgroundContinuation(fmt.Sprintf("conv-cap-%02d", i), promptDigest("p"))
	}
	st := newC().loadState()
	if len(st.HarnessContinuation) > harnessStateCap {
		t.Fatalf("continuations = %d, want <= %d", len(st.HarnessContinuation), harnessStateCap)
	}
	for i := range 5 {
		if _, ok := st.HarnessContinuation[fmt.Sprintf("conv-cap-%02d", harnessStateCap+i)]; !ok {
			t.Fatalf("newest continuation conv-cap-%02d was evicted", harnessStateCap+i)
		}
	}
	if _, ok := st.HarnessContinuation["conv-cap-00"]; ok {
		t.Fatalf("oldest continuation survived eviction")
	}
	for k := range st.HarnessContinuationUntil {
		if _, ok := st.HarnessContinuation[k]; !ok {
			t.Fatalf("deadline left for evicted continuation %s", k)
		}
	}
}
