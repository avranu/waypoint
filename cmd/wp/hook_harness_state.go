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

func (c *cli) lastHarnessPrompt(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	return c.loadState().HarnessPrompts[sessionID]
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

func (c *cli) isNewHarnessPrompt(sessionID, promptKey string) bool {
	if sessionID == "" || promptKey == "" {
		return false
	}
	return c.loadState().HarnessPrompts[sessionID] != promptKey
}

func (c *cli) rememberHarnessPrompt(sessionID, promptKey string) {
	if sessionID == "" || promptKey == "" || c.dir == "" {
		return
	}
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.HarnessPrompts == nil {
			s.HarnessPrompts = map[string]string{}
		}
		s.HarnessPrompts[sessionID] = promptKey
		for k := range s.HarnessPrompts {
			if len(s.HarnessPrompts) <= 50 {
				break
			}
			if k != sessionID {
				delete(s.HarnessPrompts, k)
			}
		}
	})
}

func (c *cli) clearHarnessPrompt(sessionID string) {
	if sessionID == "" || c.dir == "" {
		return
	}
	if c.loadState().HarnessPrompts[sessionID] == "" {
		return
	}
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		delete(s.HarnessPrompts, sessionID)
	})
}

func (c *cli) setHarnessContinuation(sessionID, digest string) {
	if sessionID == "" || digest == "" || c.dir == "" {
		return
	}
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.HarnessContinuation == nil {
			s.HarnessContinuation = map[string]string{}
		}
		s.HarnessContinuation[sessionID] = digest
		for k := range s.HarnessContinuation {
			if len(s.HarnessContinuation) <= 50 {
				break
			}
			if k != sessionID {
				delete(s.HarnessContinuation, k)
			}
		}
	})
}

func (c *cli) hasHarnessContinuation(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	return c.loadState().HarnessContinuation[sessionID] != ""
}

func (c *cli) clearHarnessContinuation(sessionID string) {
	if sessionID == "" || c.dir == "" {
		return
	}
	if !c.hasHarnessContinuation(sessionID) {
		return
	}
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		delete(s.HarnessContinuation, sessionID)
	})
}

func (c *cli) consumeMatchingContinuation(sessionID, digest string) bool {
	if sessionID == "" || digest == "" || c.dir == "" {
		return false
	}
	if c.loadState().HarnessContinuation[sessionID] != digest {
		return false
	}
	matched := false
	_ = c.updateStateWithin(500*time.Millisecond, func(s *State) {
		if s.HarnessContinuation[sessionID] == digest {
			matched = true
			delete(s.HarnessContinuation, sessionID)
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
