package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Audit 3281.1, 3281.2, 3480.3, 3480.7: in memory mode (c.dir == ""),
// concurrent state mutations and readers (pasted/posted, gate queue,
// addSessionHeaders, claimAutoUpdate) must neither race nor lose writes.
func TestCLIStateConcurrentInMemory(t *testing.T) {
	t.Setenv("WAYPOINT_SESSION", "")
	c := &cli{agent: "test/model"}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Seed state before launching concurrent readers so even fast non-race runs
	// always observe populated state while the writer continuously mutates it.
	writeOnce := func() {
		c.notePastedPrompt("s1", "WP-1", "hello world")
		_ = c.noteRunnerMessage("s1", "msg body")
		_ = c.updateState(func(s *State) {
			if s.Agents == nil {
				s.Agents = map[string]map[string]liveAgent{}
			}
			if s.Agents["s1"] == nil {
				s.Agents["s1"] = map[string]liveAgent{}
			}
			s.Agents["s1"]["a1"] = liveAgent{Since: time.Now()}
			if s.Reserved == nil {
				s.Reserved = map[string][]reservation{}
			}
			s.Reserved["s1"] = []reservation{{At: time.Now()}}
			if s.Cwds == nil {
				s.Cwds = map[string]*cwdSession{}
			}
			s.Cwds[cwd] = &cwdSession{Session: "sess-in-mem", At: time.Now(), Pid: os.Getpid()}
			s.Update = &updateCheck{Server: "v1.2.0", Checked: time.Now(), Result: "started"}
		})
	}
	writeOnce()

	var seenPasted, seenLive, seenSession, seenDue atomic.Int32
	var writerWG, readersWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for ctx.Err() == nil {
			writeOnce()
		}
	}()
	readersWG.Add(3)
	go func() {
		defer readersWG.Done()
		for i := 0; i < 100; i++ {
			if c.isPastedPrompt("s1", "hello world") {
				seenPasted.Add(1)
			}
			_, _ = c.pastedPromptKey("s1", "hello world")
			_ = c.takeRunnerMessage("s1", "msg body")
		}
	}()
	go func() {
		defer readersWG.Done()
		for i := 0; i < 100; i++ {
			now := time.Now()
			if n, ok := c.liveCount("s1", now); ok && n > 0 {
				seenLive.Add(1)
			}
			_ = c.chainBlocked("s1", "a1", now)
		}
	}()
	go func() {
		defer readersWG.Done()
		for i := 0; i < 100; i++ {
			req, _ := http.NewRequest("GET", "http://example.invalid/api/v1/me", nil)
			req.Header.Set("Authorization", "Bearer wp_test")
			c.addSessionHeaders(req)
			if got := req.Header.Get("X-Waypoint-Session"); got != "sess-in-mem" {
				t.Errorf("X-Waypoint-Session = %q, want sess-in-mem", got)
			} else {
				seenSession.Add(1)
			}
			c.claimAutoUpdate("v1.2.0", func(u *updateCheck) bool {
				if u != nil && u.Server == "v1.2.0" {
					seenDue.Add(1)
				}
				return false
			})
		}
	}()
	readersWG.Wait()
	cancel()
	writerWG.Wait()

	// Verify state was preserved and readers observed live mutations.
	st, err := c.cloneState()
	if err != nil {
		t.Fatalf("cloneState: %v", err)
	}
	if _, ok := st.Agents["s1"]["a1"]; !ok {
		t.Fatalf("expected agent a1 in final state, got %+v", st.Agents)
	}
	if len(st.Reserved["s1"]) != 1 {
		t.Fatalf("expected reservation in final state, got %+v", st.Reserved)
	}
	if st.Update == nil || st.Update.Server != "v1.2.0" {
		t.Fatalf("expected Update record in final state, got %+v", st.Update)
	}
	if seenLive.Load() == 0 {
		t.Errorf("liveCount never observed active agents during concurrent writes")
	}
	if seenDue.Load() == 0 {
		t.Errorf("claimAutoUpdate never observed Update state during concurrent writes")
	}
	// Trigger one final deterministic check for pasted/session headers.
	c.notePastedPrompt("s1", "WP-1", "hello world")
	if !c.isPastedPrompt("s1", "hello world") {
		t.Errorf("isPastedPrompt = false after notePastedPrompt")
	}
	if seenPasted.Load() == 0 {
		t.Errorf("isPastedPrompt never observed the pasted prompt during concurrent writes")
	}
	if seenSession.Load() != 100 {
		t.Errorf("session header seen %d times, want 100", seenSession.Load())
	}
}

// Audit 3480.1 & 3480.8: settleStarts in-memory branch (c.dir == "") uses
// cloneState safely under concurrent updates and returns an independent copy.
func TestSettleStartsInMemoryAndCloneState(t *testing.T) {
	oldPoll := agentsWaitPoll
	agentsWaitPoll = 10 * time.Millisecond
	t.Cleanup(func() { agentsWaitPoll = oldPoll })
	c := &cli{}
	now := time.Now()
	if err := c.updateState(func(s *State) {
		s.Reserved = map[string][]reservation{"s1": {{Parent: "boss", At: now}}}
	}); err != nil {
		t.Fatal(err)
	}
	initial, err := c.cloneState()
	if err != nil {
		t.Fatalf("cloneState: %v", err)
	}
	// Mutating the clone must not affect c.state.
	initial.Reserved["s1"] = append(initial.Reserved["s1"], reservation{Parent: "other", At: now})
	if again, err := c.cloneState(); err != nil || len(again.Reserved["s1"]) != 1 {
		t.Fatalf("cloneState shared backing state: %+v (%v)", again.Reserved, err)
	}

	// While settleStarts polls, clear the reservation and register the child.
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(agentsWaitPoll / 2)
		_ = c.updateState(func(s *State) {
			s.Reserved = nil
			s.Agents = map[string]map[string]liveAgent{
				"s1": {"child1": {Type: "research", Since: time.Now()}},
			}
		})
	}()

	settled := c.settleStarts("s1", "boss", initial, 2*time.Second)
	<-done
	if _, ok := settled.Agents["s1"]["child1"]; !ok {
		t.Fatalf("settleStarts did not observe spawned child in memory mode: %+v", settled.Agents)
	}
}

// Audit 3480.12: liveCount and chainBlocked fail closed on unreadable state.json.
func TestGateQueueFailClosedOnUnreadableState(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &cli{dir: dir}
	now := time.Now()
	if n, ok := c.liveCount("s1", now); ok || n != 0 {
		t.Fatalf("liveCount on corrupt state.json = (%d, %v), want (0, false)", n, ok)
	}
	if c.chainBlocked("s1", "caller", now) {
		t.Fatalf("chainBlocked on corrupt state.json = true, want false")
	}
}

func TestQueueTimedOutTextUnreadableState(t *testing.T) {
	got := queueTimedOutText(queueResult{waited: 4 * time.Minute, unknown: true}, 20)
	known := queueTimedOutText(queueResult{waited: 4 * time.Minute, unknown: false}, 20)
	if got == known || strings.Contains(got, "20") {
		t.Fatalf("text = %q (known = %q)", got, known)
	}
	q := slotQueue{limit: 20, bound: time.Second, poll: time.Second,
		w: gateWaits{now: func() func() time.Time {
			t0 := time.Now()
			return func() time.Time { t0 = t0.Add(time.Second); return t0 }
		}(), sleep: func(time.Duration) {}, gone: func() bool { return false }},
		count: func() (int, bool) { return 0, false }}
	if r := q.run(); !r.timedOut || !r.unknown {
		t.Fatalf("run = %+v, want timedOut and unknown", r)
	}
}
