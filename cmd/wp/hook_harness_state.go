package main

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/harness"
)

// reportTaskUsageAfter reports usage and pauses the clock once the hook has
// answered. A harness that waits on its hooks gets it in a detached wp, so
// the hook's timeout never cuts it off, nor it the hook; a build that can't
// be run again (a test binary) does it here.
func (c *cli) reportTaskUsageAfter(in hookEventInput, caps harness.Capabilities) {
	if caps.AsyncHooks || !c.detachTaskUsage(in.SessionID, in.TranscriptPath, in.Cwd) {
		c.reportTaskUsage(in.SessionID, in.TranscriptPath, in.Cwd)
	}
}

// detachTaskUsage starts `wp hook claude-report` on its own for the session;
// false when it can't, or there is nothing to report to.
func (c *cli) detachTaskUsage(sessionID, transcriptPath, cwd string) bool {
	if sessionID == "" || !filepath.IsAbs(cwd) || c.server() == "" || c.token() == "" {
		return true // reportTaskUsage would do nothing either
	}
	if _, cl := c.state.claimFor(cwd); cl == nil {
		return true
	}
	payload, _ := json.Marshal(map[string]string{
		"session_id":      sessionID,
		"transcript_path": transcriptPath,
		"cwd":             cwd,
	})
	var env []string
	if c.agent != "" {
		// The usage is the harness's agent's, as it would be in this process.
		env = append(env, "WAYPOINT_AGENT="+c.agent)
	}
	return detachWP(payload, env, strings.Fields(hookCommand)...)
}

// detachWP starts this wp with args, payload on its stdin, in a session of
// its own that outlives the hook; false when it can't.
func detachWP(payload []byte, env []string, args ...string) bool {
	exe, err := selfExe()
	if err != nil || throwawayBuild(exe) {
		return false
	}
	cmd := exec.Command(exe, args...) // #nosec G204 -- our own binary
	cmd.SysProcAttr = detachedProc()
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	inPipe, err := cmd.StdinPipe()
	if err != nil {
		return false
	}
	if err := cmd.Start(); err != nil {
		return false
	}
	_, _ = inPipe.Write(payload)
	_ = inPipe.Close()
	_ = cmd.Process.Release()
	return true
}

// Deferred advisory notes for harnesses whose PreToolUse/PostToolUse hooks
// cannot inject model context directly (flushed on PreInvocation / AfterTool).
const maxDeferredNotesPerSession = 12

func (c *cli) addDeferredHookNote(sessionID, text string) bool {
	text = strings.TrimSpace(text)
	if sessionID == "" || text == "" || c.dir == "" {
		return false
	}
	saved := false
	err := c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.DeferredNotes == nil {
			s.DeferredNotes = map[string][]string{}
		}
		list := s.DeferredNotes[sessionID]
		// Avoid queueing identical duplicate notes back-to-back.
		if len(list) > 0 && list[len(list)-1] == text {
			saved = true
			return
		}
		list = append(list, text)
		if len(list) > maxDeferredNotesPerSession {
			list = list[len(list)-maxDeferredNotesPerSession:]
		}
		s.DeferredNotes[sessionID] = list
		saved = true
		for k := range s.DeferredNotes {
			if len(s.DeferredNotes) <= 50 {
				break
			}
			if k != sessionID {
				delete(s.DeferredNotes, k)
			}
		}
	})
	return err == nil && saved
}

func (c *cli) takeDeferredHookNotes(sessionID string) string {
	if sessionID == "" || c.dir == "" {
		return ""
	}
	if len(c.loadState().DeferredNotes[sessionID]) == 0 {
		return ""
	}
	var taken []string
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if len(s.DeferredNotes[sessionID]) == 0 {
			return
		}
		taken = s.DeferredNotes[sessionID]
		delete(s.DeferredNotes, sessionID)
	})
	return strings.Join(taken, "\n\n")
}

func (c *cli) setDeferredStop(sessionID, reason string) {
	reason = strings.TrimSpace(reason)
	if sessionID == "" || reason == "" || c.dir == "" {
		return
	}
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.DeferredStops == nil {
			s.DeferredStops = map[string]string{}
		}
		s.DeferredStops[sessionID] = reason
		for k := range s.DeferredStops {
			if len(s.DeferredStops) <= 50 {
				break
			}
			if k != sessionID {
				delete(s.DeferredStops, k)
			}
		}
	})
}

func (c *cli) takeDeferredStop(sessionID string) string {
	if sessionID == "" || c.dir == "" {
		return ""
	}
	if c.loadState().DeferredStops[sessionID] == "" {
		return ""
	}
	var reason string
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.DeferredStops[sessionID] == "" {
			return
		}
		reason = s.DeferredStops[sessionID]
		delete(s.DeferredStops, sessionID)
	})
	return reason
}

// noteSubagentPrompts keeps the digests of prompts handed to subagents, for
// an hour, at most 50.
func (c *cli) noteSubagentPrompts(prompts []string) {
	if len(prompts) == 0 || c.dir == "" {
		return
	}
	now := time.Now()
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.SubagentPrompts == nil {
			s.SubagentPrompts = map[string]time.Time{}
		}
		for k, at := range s.SubagentPrompts {
			if now.Sub(at) > time.Hour {
				delete(s.SubagentPrompts, k)
			}
		}
		for _, p := range prompts {
			if d := promptDigest(p); d != "" {
				s.SubagentPrompts[d] = now
			}
		}
		for k := range s.SubagentPrompts {
			if len(s.SubagentPrompts) <= 50 {
				break
			}
			delete(s.SubagentPrompts, k)
		}
	})
}

// isSubagentPrompt says whether digest is a prompt handed to a subagent in
// the last hour. It stays known for later calls in the subagent's own turns.
func (c *cli) isSubagentPrompt(digest string) bool {
	if digest == "" {
		return false
	}
	at, ok := c.loadState().SubagentPrompts[digest]
	return ok && time.Since(at) <= time.Hour
}

// storedPromptDigest extracts the sha256 digest from a HarnessPrompts entry,
// stripping the legacy "N|<sha256>" step prefix written by older wp versions.
func storedPromptDigest(raw string) string {
	if _, h, ok := strings.Cut(raw, "|"); ok {
		return h
	}
	return raw
}

func (c *cli) lastHarnessPrompt(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	return storedPromptDigest(c.loadState().HarnessPrompts[sessionID])
}

// rememberSessionRoot pins the initial repository/working directory of a
// session so per-call cwd overrides (e.g. Codex exec_command workdir) cannot
// shift the guard's session boundary.
func (c *cli) rememberSessionRoot(sessionID, cwd string) {
	if sessionID == "" || !filepath.IsAbs(cwd) || c.dir == "" {
		return
	}
	if c.loadState().SessionRoots[sessionID] != "" {
		return
	}
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.SessionRoots == nil {
			s.SessionRoots = map[string]string{}
		}
		if s.SessionRoots[sessionID] != "" {
			return
		}
		s.SessionRoots[sessionID] = cwd
		for k := range s.SessionRoots {
			if len(s.SessionRoots) <= 50 {
				break
			}
			if k != sessionID {
				delete(s.SessionRoots, k)
			}
		}
	})
}

func (c *cli) sessionRoot(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	return c.loadState().SessionRoots[sessionID]
}

const (
	// harnessPromptTTL bounds how long an idle equal-invocation/unchanged-step
	// PreInvocation digest or a pending HarnessContinuation suppresses a
	// repeated prompt before starting a fresh turn (WP-2166).
	harnessPromptTTL           = 30 * time.Minute
	harnessPromptTouchInterval = time.Minute
	// harnessBackgroundTTL bounds a Stop(fullyIdle=false) background-work
	// continuation: long enough for long builds and test runs to resume as
	// a continuation (2784.1), short enough that work that never resumes
	// (killed, hung, or a server that never ends) cannot swallow the person's
	// repeated prompt for days (2786.1).
	harnessBackgroundTTL = 4 * time.Hour
	// harnessStateCap bounds the per-session prompt and continuation maps.
	harnessStateCap = 50
)

var hookNow = time.Now

type harnessPromptMeta struct {
	InvocationNum   int       `json:"invocation_num,omitempty"`
	InitialNumSteps int       `json:"initial_num_steps,omitempty"`
	Ended           bool      `json:"ended,omitempty"`
	UpdatedAt       time.Time `json:"updated_at,omitzero"`
}

// isNewHarnessTurn reports whether a PreInvocation event starts a new turn
// rather than another model call inside the active turn (WP-2166).
func (c *cli) isNewHarnessTurn(sessionID, pHash string, ev harness.Event) bool {
	if sessionID == "" || pHash == "" {
		return false
	}
	st := c.loadState()
	if storedPromptDigest(st.HarnessPrompts[sessionID]) != pHash {
		return true
	}
	meta := st.HarnessPromptMeta[sessionID]
	if meta == nil {
		// Pre-upgrade state entries lack metadata: mid-turn calls
		// (invocationNum > 0) stay in the same turn, while call 0 starts a
		// new turn so a pre-upgrade crashed turn never suppresses a repeat.
		return ev.InvocationNum == 0
	}
	if meta.Ended {
		return true
	}
	// invocationNum is the 0-based model-call counter within a turn (proto3
	// omits 0 on call 0; mid-turn calls 1+ are always non-zero):
	// - advancing (> stored) proves this is a later call in the same turn,
	//   even across a gap longer than the idle TTL;
	// - going backward (< stored) means a new turn started after a crash/kill;
	// - equal (including 0 -> 0, explicit or omitted) means a new turn when
	//   initialNumSteps changed or is absent, or once the idle TTL elapses;
	//   identical invocationNum + identical non-zero initialNumSteps within
	//   the TTL is treated as a duplicate delivery of the same call.
	if ev.InvocationNum > meta.InvocationNum {
		return false
	}
	if ev.InvocationNum < meta.InvocationNum {
		return true
	}
	if ev.InitialNumSteps == 0 || ev.InitialNumSteps != meta.InitialNumSteps {
		return true
	}
	if !meta.UpdatedAt.IsZero() && hookNow().Sub(meta.UpdatedAt) > harnessPromptTTL {
		return true
	}
	return false
}

func (c *cli) rememberHarnessTurn(sessionID, pHash string, ev harness.Event) {
	if sessionID == "" || pHash == "" || c.dir == "" {
		return
	}
	now := hookNow()
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.HarnessPrompts == nil {
			s.HarnessPrompts = map[string]string{}
		}
		if s.HarnessPromptMeta == nil {
			s.HarnessPromptMeta = map[string]*harnessPromptMeta{}
		}
		s.HarnessPrompts[sessionID] = pHash
		s.HarnessPromptMeta[sessionID] = &harnessPromptMeta{
			InvocationNum:   ev.InvocationNum,
			InitialNumSteps: ev.InitialNumSteps,
			UpdatedAt:       now,
		}
		// Evict the least recently active sessions first, never at random:
		// a live session must not lose its entry to an abandoned one (2786.3).
		for len(s.HarnessPrompts) > harnessStateCap {
			delete(s.HarnessPrompts, oldestPromptSession(s, sessionID))
		}
		for k := range s.HarnessPromptMeta {
			if _, ok := s.HarnessPrompts[k]; !ok {
				delete(s.HarnessPromptMeta, k)
			}
		}
	})
}

// oldestPromptSession is the session other than keep whose prompt entry was
// last active longest ago; entries without metadata (older wp) go first.
func oldestPromptSession(s *State, keep string) string {
	var oldest string
	var oldestAt time.Time
	for k := range s.HarnessPrompts {
		if k == keep {
			continue
		}
		var at time.Time
		if m := s.HarnessPromptMeta[k]; m != nil {
			at = m.UpdatedAt
		}
		if oldest == "" || at.Before(oldestAt) || (at.Equal(oldestAt) && k < oldest) {
			oldest, oldestAt = k, at
		}
	}
	return oldest
}

func (c *cli) advanceHarnessTurn(sessionID string, ev harness.Event) {
	if sessionID == "" || c.dir == "" {
		return
	}
	st := c.loadState()
	if st.HarnessPrompts[sessionID] == "" {
		return
	}
	now := hookNow()
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.HarnessPrompts[sessionID] == "" {
			return
		}
		if s.HarnessPromptMeta == nil {
			s.HarnessPromptMeta = map[string]*harnessPromptMeta{}
		}
		meta := s.HarnessPromptMeta[sessionID]
		if meta == nil {
			meta = &harnessPromptMeta{}
			s.HarnessPromptMeta[sessionID] = meta
		}
		if ev.InvocationNum > meta.InvocationNum {
			meta.InvocationNum = ev.InvocationNum
		}
		if ev.InitialNumSteps > meta.InitialNumSteps {
			meta.InitialNumSteps = ev.InitialNumSteps
		}
		meta.UpdatedAt = now
	})
}

func (c *cli) touchHarnessPrompt(sessionID string) {
	if sessionID == "" || c.dir == "" {
		return
	}
	st := c.loadState()
	if st.HarnessPrompts[sessionID] == "" {
		return
	}
	now := hookNow()
	if meta := st.HarnessPromptMeta[sessionID]; meta != nil && !meta.UpdatedAt.IsZero() && now.Sub(meta.UpdatedAt) < harnessPromptTouchInterval {
		return
	}
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.HarnessPrompts[sessionID] == "" {
			return
		}
		if s.HarnessPromptMeta == nil {
			s.HarnessPromptMeta = map[string]*harnessPromptMeta{}
		}
		meta := s.HarnessPromptMeta[sessionID]
		if meta == nil {
			meta = &harnessPromptMeta{}
			s.HarnessPromptMeta[sessionID] = meta
		}
		meta.UpdatedAt = now
	})
}

// markHarnessTurnEnded records that the active turn ended via StopTurn while
// preserving the prompt digest so a subsequent Stop(fullyIdle=false) can still
// arm a background-work continuation, yet a repeated prompt counts as new.
func (c *cli) markHarnessTurnEnded(sessionID string) {
	if sessionID == "" || c.dir == "" {
		return
	}
	st := c.loadState()
	if st.HarnessPrompts[sessionID] == "" {
		return
	}
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.HarnessPrompts[sessionID] == "" {
			return
		}
		if s.HarnessPromptMeta == nil {
			s.HarnessPromptMeta = map[string]*harnessPromptMeta{}
		}
		meta := s.HarnessPromptMeta[sessionID]
		if meta == nil {
			meta = &harnessPromptMeta{}
			s.HarnessPromptMeta[sessionID] = meta
		}
		meta.Ended = true
	})
}

func (c *cli) clearHarnessPrompt(sessionID string) {
	if sessionID == "" || c.dir == "" {
		return
	}
	st := c.loadState()
	if st.HarnessPrompts[sessionID] == "" && st.HarnessPromptMeta[sessionID] == nil {
		return
	}
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		delete(s.HarnessPrompts, sessionID)
		delete(s.HarnessPromptMeta, sessionID)
	})
}

// continuationExpired reports whether a session's continuation is past its
// deadline. An entry without one was written by an older wp, which kept
// continuations for ever: it counts as expired, so a crashed turn from before
// the upgrade never swallows the person's next prompt (2786.2).
func continuationExpired(st State, sessionID string) bool {
	until := st.HarnessContinuationUntil[sessionID]
	return until.IsZero() || hookNow().After(until)
}

// setHarnessContinuation arms a Stop(decision=continue) continuation, which
// the harness resumes at once, so it lasts harnessPromptTTL (2776.1).
func (c *cli) setHarnessContinuation(sessionID, digest string) bool {
	return c.saveHarnessContinuation(sessionID, digest, harnessPromptTTL)
}

// setBackgroundContinuation arms a Stop(fullyIdle=false) continuation: the
// harness resumes it when its background work ends, which may be well past
// harnessPromptTTL (2784.1), but not never (2786.1).
func (c *cli) setBackgroundContinuation(sessionID, digest string) bool {
	return c.saveHarnessContinuation(sessionID, digest, harnessBackgroundTTL)
}

func (c *cli) saveHarnessContinuation(sessionID, digest string, ttl time.Duration) bool {
	if sessionID == "" || digest == "" || c.dir == "" {
		return false
	}
	until := hookNow().Add(ttl)
	// A Stop hook has 20 s; wait longer than the usual 500 ms for the lock,
	// since a lost continuation makes the resume count as a person's prompt.
	err := c.updateStateWithin(2*time.Second, func(s *State) {
		if s.HarnessContinuation == nil {
			s.HarnessContinuation = map[string]string{}
		}
		if s.HarnessContinuationUntil == nil {
			s.HarnessContinuationUntil = map[string]time.Time{}
		}
		s.HarnessContinuation[sessionID] = digest
		s.HarnessContinuationUntil[sessionID] = until
		for k := range s.HarnessContinuation {
			if continuationExpired(*s, k) {
				delete(s.HarnessContinuation, k)
			}
		}
		// Evict the entries nearest their deadline first, never at random,
		// so a live session's continuation outlasts abandoned ones (2786.3).
		for len(s.HarnessContinuation) > harnessStateCap {
			delete(s.HarnessContinuation, soonestContinuation(s, sessionID))
		}
		for k := range s.HarnessContinuationUntil {
			if _, ok := s.HarnessContinuation[k]; !ok {
				delete(s.HarnessContinuationUntil, k)
			}
		}
	})
	return err == nil
}

func soonestContinuation(s *State, keep string) string {
	var soonest string
	var soonestAt time.Time
	for k := range s.HarnessContinuation {
		if k == keep {
			continue
		}
		at := s.HarnessContinuationUntil[k]
		if soonest == "" || at.Before(soonestAt) || (at.Equal(soonestAt) && k < soonest) {
			soonest, soonestAt = k, at
		}
	}
	return soonest
}

func (c *cli) hasHarnessContinuation(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	st := c.loadState()
	return st.HarnessContinuation[sessionID] != "" && !continuationExpired(st, sessionID)
}

func (c *cli) clearHarnessContinuation(sessionID string) {
	if sessionID == "" || c.dir == "" {
		return
	}
	st := c.loadState()
	if st.HarnessContinuation[sessionID] == "" && st.HarnessContinuationUntil[sessionID].IsZero() {
		return
	}
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		delete(s.HarnessContinuation, sessionID)
		delete(s.HarnessContinuationUntil, sessionID)
	})
}

func (c *cli) consumeMatchingContinuation(sessionID, digest string) bool {
	if sessionID == "" || digest == "" || c.dir == "" {
		return false
	}
	st := c.loadState()
	if st.HarnessContinuation[sessionID] != digest {
		return false
	}
	if continuationExpired(st, sessionID) {
		c.clearHarnessContinuation(sessionID)
		return false
	}
	matched := false
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.HarnessContinuation[sessionID] == digest && !continuationExpired(*s, sessionID) {
			matched = true
		}
		if s.HarnessContinuation[sessionID] == digest {
			delete(s.HarnessContinuation, sessionID)
			delete(s.HarnessContinuationUntil, sessionID)
		}
	})
	return matched
}

// detachPausePullIfDue spawns a detached `wp hook claude-pause` when the local
// pause cache is due for a refresh, so synchronous-only harnesses never stall
// on HTTP inside PostToolUse.
func (c *cli) detachPausePullIfDue() {
	if c.server() == "" || c.token() == "" || c.dir == "" {
		return
	}
	cur := c.readPause()
	if time.Since(cur.Tried) < pausePullEvery {
		return
	}
	var env []string
	if c.agent != "" {
		env = append(env, "WAYPOINT_AGENT="+c.agent)
	}
	detachWP(nil, env, "hook", "claude-pause")
}

// detachUsageSync spawns a detached `wp usage sync --hook` for synchronous-only
// harnesses so Stop hooks archive transcripts without blocking the agent.
func (c *cli) detachUsageSync(sessionID, transcriptPath string) {
	if c.server() == "" || c.token() == "" || c.dir == "" {
		return
	}
	if transcriptPath == "" || !strings.HasSuffix(transcriptPath, ".jsonl") {
		return
	}
	payload, _ := json.Marshal(map[string]string{
		"session_id":      sessionID,
		"transcript_path": transcriptPath,
	})
	detachWP(payload, nil, "usage", "sync", "--hook")
}

// harnessModelState records the last observed model and recency timestamp for a
// non-Claude session in State.SessionModels (WP-2283).
type harnessModelState struct {
	Model     string    `json:"model"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

const (
	subagentSessionTTL = 4 * time.Hour
	// sessionModelTTL expires dormant SessionModels entries when a harness
	// (such as standalone Antigravity) never fires SessionEnd. Active sessions
	// stay fresh via modelTouchInterval refreshes.
	sessionModelTTL = 24 * time.Hour
	// modelTouchInterval throttles LRU timestamp refreshes for steady-state
	// sessions so active long-lived sessions are not evicted ahead of idle ones
	// without rewriting state.json on every hook call.
	modelTouchInterval = 10 * time.Minute
)

// sameObservedModel compares two normalized model strings to avoid spurious
// ping-pong switches when one source omits an effort suffix (e.g. Antigravity
// wire "gemini-4-neon" vs transcript "gemini-4-neon-high"). It returns
// same=true when the base model matches and at least one side omits effort
// (or both share the same effort), preferring the more specific effort-bearing
// string in keep. Genuine effort changes ("gemini-4-neon-high" -> "gemini-4-neon-low")
// and model/variant changes ("gpt-5.1-codex" -> "gpt-5.1-codex-max") return same=false.
func sameObservedModel(prev, next string) (same bool, keep string) {
	if prev == next {
		return true, prev
	}
	prevBase, prevEff := strength.SplitEffort(prev)
	nextBase, nextEff := strength.SplitEffort(next)
	if prevBase != nextBase {
		return false, next
	}
	if prevEff != "" && nextEff != "" && prevEff != nextEff {
		return false, next
	}
	if prevEff == "" && nextEff != "" {
		return true, next
	}
	return true, prev
}

// markSubagentSession records an Antigravity native subagent conversation ID
// (identified via SubagentPrompts on PreInvocation) and removes any SessionModels
// entry a preceding SessionStart may have recorded for it.
func (c *cli) markSubagentSession(sessionID string) {
	if sessionID == "" || c.dir == "" {
		return
	}
	now := hookNow()
	st := c.loadState()
	if at, ok := st.SubagentSessions[sessionID]; ok && now.Sub(at) < subagentSessionTTL/2 && st.SessionModels[sessionID] == nil {
		return
	}
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.SubagentSessions == nil {
			s.SubagentSessions = map[string]time.Time{}
		}
		for k, at := range s.SubagentSessions {
			if now.Sub(at) > subagentSessionTTL {
				delete(s.SubagentSessions, k)
			}
		}
		s.SubagentSessions[sessionID] = now
		delete(s.SessionModels, sessionID)
		for len(s.SubagentSessions) > harnessStateCap {
			delete(s.SubagentSessions, oldestTimeKey(s.SubagentSessions, sessionID))
		}
	})
}

func (c *cli) isSubagentSession(sessionID string) bool {
	if sessionID == "" || c.dir == "" {
		return false
	}
	at, ok := c.loadState().SubagentSessions[sessionID]
	return ok && hookNow().Sub(at) <= subagentSessionTTL
}

func oldestTimeKey(m map[string]time.Time, keep string) string {
	var oldest string
	var oldestAt time.Time
	for k, at := range m {
		if k == keep {
			continue
		}
		if oldest == "" || at.Before(oldestAt) || (at.Equal(oldestAt) && k < oldest) {
			oldest, oldestAt = k, at
		}
	}
	return oldest
}

func oldestModelSession(m map[string]*harnessModelState, keep string) string {
	var oldest string
	var oldestAt time.Time
	for k, v := range m {
		if k == keep {
			continue
		}
		var at time.Time
		if v != nil {
			at = v.UpdatedAt
		}
		if oldest == "" || at.Before(oldestAt) || (at.Equal(oldestAt) && k < oldest) {
			oldest, oldestAt = k, at
		}
	}
	return oldest
}

// observeHarnessModel records the resolved model for a non-Claude session.
// When reset is true (SessionStart), it establishes or replaces the baseline
// without emitting a switch (and clears any stale baseline when model is empty
// unless preserveOnEmpty is set, as on resume/compact). Otherwise, when a
// concrete model differs from the previously recorded baseline, it updates
// State.SessionModels atomically under the state lock and returns (prev, true)
// so two racing hooks emit a single PostModelSwitch (WP-2283).
func (c *cli) observeHarnessModel(sessionID, model string, reset, preserveOnEmpty bool) (from string, switched bool) {
	if sessionID == "" || c.dir == "" {
		return "", false
	}
	model = normalizeObservedModel(model)
	if model == "" {
		if reset && !preserveOnEmpty {
			c.clearHarnessModel(sessionID)
		}
		return "", false
	}
	now := hookNow()
	if !reset {
		if cur := c.loadState().SessionModels[sessionID]; cur != nil && (cur.UpdatedAt.IsZero() || now.Sub(cur.UpdatedAt) <= sessionModelTTL) {
			if same, keep := sameObservedModel(cur.Model, model); same && keep == cur.Model && !cur.UpdatedAt.IsZero() && now.Sub(cur.UpdatedAt) < modelTouchInterval {
				return "", false
			}
		}
	}
	err := c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.SessionModels == nil {
			s.SessionModels = map[string]*harnessModelState{}
		}
		for k, v := range s.SessionModels {
			if v == nil || (!v.UpdatedAt.IsZero() && now.Sub(v.UpdatedAt) > sessionModelTTL) {
				delete(s.SessionModels, k)
			}
		}
		cur := s.SessionModels[sessionID]
		var prev string
		if cur != nil {
			prev = cur.Model
		}
		if reset {
			if prev == model && cur != nil && !cur.UpdatedAt.IsZero() && now.Sub(cur.UpdatedAt) < modelTouchInterval {
				return
			}
			s.SessionModels[sessionID] = &harnessModelState{Model: model, UpdatedAt: now}
		} else if prev != "" {
			if same, keep := sameObservedModel(prev, model); same {
				if keep != prev || cur == nil || cur.UpdatedAt.IsZero() || now.Sub(cur.UpdatedAt) >= modelTouchInterval {
					s.SessionModels[sessionID] = &harnessModelState{Model: keep, UpdatedAt: now}
				}
				return
			}
			s.SessionModels[sessionID] = &harnessModelState{Model: model, UpdatedAt: now}
			from, switched = prev, true
		} else {
			s.SessionModels[sessionID] = &harnessModelState{Model: model, UpdatedAt: now}
		}
		for len(s.SessionModels) > harnessStateCap {
			delete(s.SessionModels, oldestModelSession(s.SessionModels, sessionID))
		}
	})
	if err != nil {
		return "", false
	}
	return from, switched
}

func (c *cli) clearHarnessModel(sessionID string) {
	if sessionID == "" || c.dir == "" {
		return
	}
	st := c.loadState()
	if st.SessionModels[sessionID] == nil && st.SubagentSessions[sessionID].IsZero() {
		return
	}
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		delete(s.SessionModels, sessionID)
		delete(s.SubagentSessions, sessionID)
	})
}

func resolveHarnessHookModel(cliName string, in hookEventInput, allowTranscript bool) (model, effort string) {
	if m := normalizeObservedModel(in.Model); m != "" {
		return m, cmpStr(in.effortLevel(), strength.Parse(m, "").Effort)
	}
	if !allowTranscript {
		return "", ""
	}
	return harnessLatestModel(cliName, in.SessionID, in.TranscriptPath)
}

func (c *cli) baselineHarnessHookModel(adapter harness.Adapter, in hookEventInput) {
	if adapter.Name() == "claude" || in.SessionID == "" || in.AgentID != "" {
		return
	}
	if adapter.Name() == "antigravity" && c.isSubagentSession(in.SessionID) {
		return
	}
	model, _ := resolveHarnessHookModel(adapter.Name(), in, true)
	preserveOnEmpty := in.Source == "resume" || in.Source == "compact"
	c.observeHarnessModel(in.SessionID, model, true, preserveOnEmpty)
}

// observeHarnessHookModel checks whether a non-Claude hook reports a different
// resolved model than the session's baseline and returns a postWrite callback
// that emits the synthetic PostModelSwitch after stdout is written (WP-2283).
func (c *cli) observeHarnessHookModel(adapter harness.Adapter, in hookEventInput, caps harness.Capabilities, allowTranscript, noPrompts bool) func() {
	if adapter.Name() == "claude" || in.SessionID == "" || in.AgentID != "" {
		return nil
	}
	if in.HookEventName == harness.EventSubagentStart || in.HookEventName == harness.EventSubagentStop {
		return nil
	}
	if adapter.Name() == "antigravity" && c.isSubagentSession(in.SessionID) {
		return nil
	}
	model, effort := resolveHarnessHookModel(adapter.Name(), in, allowTranscript)
	if model == "" {
		return nil
	}
	from, switched := c.observeHarnessModel(in.SessionID, model, false, false)
	if !switched {
		return nil
	}
	return func() {
		c.sendModelSwitchAfter(in, caps, from, model, effort, noPrompts)
	}
}

type modelSwitchPayload struct {
	Harness        string          `json:"harness"`
	SessionID      string          `json:"session_id"`
	Cwd            string          `json:"cwd,omitempty"`
	TranscriptPath string          `json:"transcript_path,omitempty"`
	FromModel      string          `json:"from_model"`
	ToModel        string          `json:"to_model"`
	PermissionMode string          `json:"permission_mode,omitempty"`
	EffortRaw      json.RawMessage `json:"effort,omitempty"`
	Effort         string          `json:"effort_level,omitempty"`
	Source         string          `json:"source,omitempty"`
	NoPrompts      bool            `json:"no_prompts,omitempty"`
}

func buildModelSwitchPayload(in hookEventInput, from, to, effort string, noPrompts bool) modelSwitchPayload {
	effRaw := in.EffortRaw
	if in.effortLevel() == "" && effort != "" {
		effRaw, _ = json.Marshal(map[string]string{"level": effort})
	}
	return modelSwitchPayload{
		Harness:        in.Harness,
		SessionID:      in.SessionID,
		Cwd:            in.Cwd,
		TranscriptPath: in.TranscriptPath,
		FromModel:      from,
		ToModel:        to,
		PermissionMode: in.PermissionMode,
		EffortRaw:      effRaw,
		Effort:         effort,
		Source:         "inferred",
		NoPrompts:      noPrompts,
	}
}

// detachModelSwitchWP swaps detachWP in tests to verify detached dispatch for
// synchronous harnesses without re-execing the test binary.
var detachModelSwitchWP = detachWP

func (c *cli) detachModelSwitch(p modelSwitchPayload) bool {
	if c.server() == "" || c.token() == "" {
		return true
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return false
	}
	var env []string
	if c.agent != "" {
		env = append(env, "WAYPOINT_AGENT="+c.agent)
	}
	return detachModelSwitchWP(payload, env, "hook", "model-switch")
}

// sendModelSwitchAfter sends the synthetic PostModelSwitch after the hook has
// written its reply. Synchronous harnesses (!caps.AsyncHooks) spawn a detached
// `wp hook model-switch` process so network latency or a downed server never
// stalls hook exit; throwaway test builds and async harnesses send inline.
func (c *cli) sendModelSwitchAfter(in hookEventInput, caps harness.Capabilities, from, to, effort string, noPrompts bool) {
	if c.server() == "" || c.token() == "" {
		return
	}
	p := buildModelSwitchPayload(in, from, to, effort, noPrompts)
	if !caps.AsyncHooks && c.detachModelSwitch(p) {
		return
	}
	c.sendModelSwitch(p)
}

func (c *cli) sendModelSwitch(p modelSwitchPayload) {
	if p.SessionID == "" || p.ToModel == "" {
		return
	}
	effRaw := p.EffortRaw
	if len(effRaw) == 0 && p.Effort != "" {
		effRaw, _ = json.Marshal(map[string]string{"level": p.Effort})
	}
	sw := hookEventInput{
		Harness:        p.Harness,
		SessionID:      p.SessionID,
		Cwd:            p.Cwd,
		TranscriptPath: p.TranscriptPath,
		HookEventName:  harness.EventPostModelSwitch,
		RawEvent:       harness.EventPostModelSwitch,
		Source:         cmpStr(p.Source, "inferred"),
		FromModel:      p.FromModel,
		ToModel:        p.ToModel,
		Model:          p.ToModel,
		PermissionMode: p.PermissionMode,
		EffortRaw:      effRaw,
	}
	evalHookEvent(c, sw, p.NoPrompts)
}

func hookModelSwitch(c *cli, stdin io.Reader) {
	var p modelSwitchPayload
	if err := json.NewDecoder(io.LimitReader(stdin, 64<<10)).Decode(&p); err != nil {
		return
	}
	if c.agent == "" && p.Harness != "" {
		if _, set := c.explicitAgent(); !set {
			if a := harness.ByName(p.Harness); a != nil {
				c.agent = a.AgentIdentity()
			}
		}
	}
	c.sendModelSwitch(p)
}
