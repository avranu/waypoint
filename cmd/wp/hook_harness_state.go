package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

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
		for k := range s.HarnessPrompts {
			if len(s.HarnessPrompts) <= 50 {
				break
			}
			if k != sessionID {
				delete(s.HarnessPrompts, k)
				delete(s.HarnessPromptMeta, k)
			}
		}
		for k := range s.HarnessPromptMeta {
			if len(s.HarnessPromptMeta) <= 50 {
				break
			}
			if k != sessionID {
				delete(s.HarnessPromptMeta, k)
			}
		}
	})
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

func continuationExpired(st State, sessionID string) bool {
	at := st.HarnessContinuationAt[sessionID]
	// Only Stop(decision="continue") continuations carry a timestamp and
	// expire after harnessPromptTTL; Stop(fullyIdle=false) background-work
	// continuations intentionally have no timestamp so >30m background work
	// never drops the session's Unattended guard on resume (2784.1).
	return !at.IsZero() && hookNow().Sub(at) > harnessPromptTTL
}

func (c *cli) setHarnessContinuation(sessionID, digest string) {
	c.saveHarnessContinuation(sessionID, digest, true)
}

func (c *cli) setBackgroundContinuation(sessionID, digest string) {
	c.saveHarnessContinuation(sessionID, digest, false)
}

func (c *cli) saveHarnessContinuation(sessionID, digest string, expires bool) {
	if sessionID == "" || digest == "" || c.dir == "" {
		return
	}
	now := hookNow()
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.HarnessContinuation == nil {
			s.HarnessContinuation = map[string]string{}
		}
		s.HarnessContinuation[sessionID] = digest
		if expires {
			if s.HarnessContinuationAt == nil {
				s.HarnessContinuationAt = map[string]time.Time{}
			}
			s.HarnessContinuationAt[sessionID] = now
		} else {
			delete(s.HarnessContinuationAt, sessionID)
		}
		for k := range s.HarnessContinuation {
			if len(s.HarnessContinuation) <= 50 {
				break
			}
			if k != sessionID {
				delete(s.HarnessContinuation, k)
				delete(s.HarnessContinuationAt, k)
			}
		}
		for k := range s.HarnessContinuationAt {
			if len(s.HarnessContinuationAt) <= 50 {
				break
			}
			if k != sessionID {
				delete(s.HarnessContinuationAt, k)
			}
		}
	})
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
	if st.HarnessContinuation[sessionID] == "" && st.HarnessContinuationAt[sessionID].IsZero() {
		return
	}
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		delete(s.HarnessContinuation, sessionID)
		delete(s.HarnessContinuationAt, sessionID)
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
			delete(s.HarnessContinuationAt, sessionID)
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
