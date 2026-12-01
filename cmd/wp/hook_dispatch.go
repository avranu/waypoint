package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// harnessInstalledFn reports whether a given non-Claude harness appears
// installed on this machine (tests swap it so PATH binaries don't leak into
// setup/doctor assertions).
var harnessInstalledFn = func(a harness.Adapter) bool {
	if a.Name() == "claude" {
		return claudeInstalled()
	}
	if a.Name() == "antigravity" {
		return antigravityInstalled()
	}
	home, _ := os.UserHomeDir()
	return a.Installed(home, os.Getenv, exec.LookPath)
}

// writeClaudeReply encodes a canonical Reply with Claude Code's adapter and
// writes it to stdout. Returns true when bytes were written without error.
func writeClaudeReply(stdout io.Writer, r harness.Reply) bool {
	out := harness.ByName("claude").Encode(r)
	if len(out) == 0 {
		return false
	}
	_, err := stdout.Write(out)
	return err == nil
}

func hookEventInputFrom(ev harness.Event) hookEventInput {
	return hookEventInput{
		Harness:         ev.Harness,
		RawEvent:        ev.RawEvent,
		SessionID:       ev.SessionID,
		TranscriptPath:  ev.TranscriptPath,
		Cwd:             ev.Cwd,
		HookEventName:   ev.Event,
		Source:          ev.Source,
		Model:           ev.Model,
		Prompt:          ev.Prompt,
		SessionTitle:    ev.SessionTitle,
		NotifType:       ev.NotifType,
		Message:         ev.Message,
		StopHookActive:  ev.StopHookActive,
		LastMessage:     ev.LastMessage,
		ToolName:        ev.ToolName,
		ToolInput:       ev.ToolInput,
		ToolUseID:       ev.ToolUseID,
		ToolResponse:    ev.ToolResponse,
		Reason:          ev.Reason,
		AgentID:         ev.AgentID,
		AgentType:       ev.AgentType,
		AgentTranscript: ev.AgentTranscript,
		PermissionMode:  ev.PermissionMode,
		EffortRaw:       ev.EffortRaw,
		Trigger:         ev.Trigger,
		FilePath:        ev.FilePath,
		MemoryType:      ev.MemoryType,
		LoadReason:      ev.LoadReason,
		FromModel:       ev.FromModel,
		ToModel:         ev.ToModel,
		RequestedModel:  ev.RequestedModel,
		BackgroundTasks: ev.BackgroundTasks,
		SessionCrons:    ev.SessionCrons,
	}
}

func runPostWrite(fns ...func()) {
	for _, fn := range fns {
		if fn != nil {
			fn()
		}
	}
}

func promptDigest(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

// hookRunCmd is `wp hook run --harness NAME --kind KIND [--no-prompts]`.
func hookRunCmd(c *cli, args []string) error {
	fs := c.flags()
	hName := fs.String("harness", "", "harness name")
	kind := fs.String("kind", "", "hook kind")
	noPrompts := fs.Bool("no-prompts", false, "")
	if _, err := c.parse(fs, args); err != nil {
		return nil
	}
	adapter := harness.ByName(*hName)
	if adapter == nil {
		return nil
	}
	hookRun(c, adapter, *kind, os.Stdin, c.out, *noPrompts)
	return nil
}

// hookRun decodes one wire hook payload using adapter, executes Waypoint's
// harness-agnostic policy handlers for kind, routes advisory context according
// to adapter.Caps(), and encodes the resulting Reply back to stdout.
func hookRun(c *cli, adapter harness.Adapter, kind string, stdin io.Reader, stdout io.Writer, noPrompts bool) {
	maxBytes := int64(4 << 20)
	if kind == harness.KindPreTool {
		maxBytes = guardInputMax
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, maxBytes+1))
	if err != nil || int64(len(raw)) > maxBytes {
		if kind == harness.KindPreTool {
			why := err
			if why == nil {
				why = fmt.Errorf("it is over %d MB", maxBytes>>20)
			}
			if os.Getenv(runnerReadOnlyEnv) != "" {
				writeAdapterReply(stdout, adapter, harness.Reply{
					Event:    harness.EventPreToolUse,
					Decision: "deny",
					Reason:   "This is a read-only job, and this call couldn't be read (" + why.Error() + ").",
				})
				return
			}
			rep, post := c.evalGuardUnreadable(why)
			writeAdapterReply(stdout, adapter, rep)
			runPostWrite(post)
		}
		return
	}
	ev, err := adapter.Decode(raw)
	if err != nil {
		if kind == harness.KindPreTool {
			why := fmt.Errorf("it isn't JSON: %w", err)
			if os.Getenv(runnerReadOnlyEnv) != "" {
				writeAdapterReply(stdout, adapter, harness.Reply{
					Event:    harness.EventPreToolUse,
					Decision: "deny",
					Reason:   "This is a read-only job, and this call couldn't be read (" + why.Error() + ").",
				})
				return
			}
			rep, post := c.evalGuardUnreadable(why)
			writeAdapterReply(stdout, adapter, rep)
			runPostWrite(post)
		}
		return
	}
	harness.FillEventFromKind(adapter, &ev, kind)
	in := hookEventInputFrom(ev)
	// Keep one canonical transcript file per Antigravity conversation so read
	// offsets, burn metering, task usage reports, and usage sync never diverge.
	if adapter.Name() == "antigravity" && in.TranscriptPath != "" {
		in.TranscriptPath = canonicalAntigravityUsagePath(in.TranscriptPath)
	}
	caps := adapter.Caps()
	if c.agent == "" {
		if _, set := c.explicitAgent(); !set {
			c.agent = adapter.AgentIdentity()
		}
	}

	switch kind {
	case harness.KindEvent:
		var slashRep harness.Reply
		if in.HookEventName == harness.EventUserPromptSubmit {
			// Do not mistake a Stop-hook continuation prompt (re-injected by
			// Gemini CLI or Codex) for a human typing a new prompt.
			if c.consumeMatchingContinuation(in.SessionID, promptDigest(in.Prompt)) {
				writeAdapterReply(stdout, adapter, harness.Reply{Event: harness.EventUserPromptSubmit, RawEvent: in.RawEvent})
				return
			}
			slashRep = evalHookSlash(c, in)
			if slashRep.StopTurn {
				writeAdapterReply(stdout, adapter, slashRep)
				return
			}
			c.resumeTaskClock(in.SessionID, in.Cwd, in.Prompt)
		}
		rep, post := evalHookEvent(c, in, noPrompts)
		if in.HookEventName == harness.EventUserPromptSubmit && !rep.StopTurn {
			deferred := c.takeDeferredHookNotes(in.SessionID)
			combined := joinParts(slashRep.Context, joinParts(rep.Context, deferred))
			if combined != "" {
				rep.Event, rep.RawEvent, rep.Context = harness.EventUserPromptSubmit, in.RawEvent, combined
			}
		}
		writeAdapterReply(stdout, adapter, rep)
		runPostWrite(post)

	case harness.KindPreInvocation:
		// Antigravity fires PreInvocation before every model call in a turn.
		// Report UserPromptSubmit once per distinct turn using (initialNumSteps,
		// sha256(lastUserInput)) — never storing raw prompt text — and suppress
		// Stop-hook continuations so they never clear unattended state or rerun
		// /wp commands.
		var parts []string
		var postFns []func()
		pHash := promptDigest(in.Prompt)
		promptKey := ""
		if pHash != "" {
			promptKey = fmt.Sprintf("%d|%s", ev.InitialNumSteps, pHash)
		}
		isContinuation := false
		if in.SessionID != "" && pHash != "" {
			prevKey := c.lastHarnessPrompt(in.SessionID)
			_, prevHash, _ := strings.Cut(prevKey, "|")
			if (ev.StopHookActive || c.hasHarnessContinuation(in.SessionID)) && prevHash == pHash {
				isContinuation = true
				c.clearHarnessContinuation(in.SessionID)
				if promptKey != prevKey {
					c.rememberHarnessPrompt(in.SessionID, promptKey)
				}
			}
		}
		isNewPrompt := !isContinuation && in.SessionID != "" && promptKey != "" && c.isNewHarnessPrompt(in.SessionID, promptKey)
		// A pending turn stop (wp ship's, from PostToolUse) ends the turn it
		// was set in; a person's new prompt starts another, which it doesn't.
		if stopReason := c.takeDeferredStop(in.SessionID); stopReason != "" && !isNewPrompt {
			writeAdapterReply(stdout, adapter, harness.Reply{
				Event:      harness.EventPreInvocation,
				RawEvent:   in.RawEvent,
				StopTurn:   true,
				StopReason: stopReason,
			})
			return
		}
		// A subagent's first prompt was written by the model that started it:
		// no /wp command in it runs, and it isn't a person's prompt.
		if isNewPrompt && c.isSubagentPrompt(pHash) {
			c.clearHarnessContinuation(in.SessionID)
			c.rememberHarnessPrompt(in.SessionID, promptKey)
			isNewPrompt = false
		}
		if isNewPrompt {
			c.clearHarnessContinuation(in.SessionID)
			c.rememberHarnessPrompt(in.SessionID, promptKey)
			promptIn := in
			promptIn.HookEventName = harness.EventUserPromptSubmit
			slashRep := evalHookSlash(c, promptIn)
			if slashRep.StopTurn {
				slashRep.Event = harness.EventPreInvocation
				writeAdapterReply(stdout, adapter, slashRep)
				return
			}
			if slashRep.Context != "" {
				parts = append(parts, slashRep.Context)
			}
			c.resumeTaskClock(in.SessionID, in.Cwd, in.Prompt)
			evRep, evPost := evalHookEvent(c, promptIn, noPrompts)
			if evPost != nil {
				postFns = append(postFns, evPost)
			}
			if evRep.StopTurn {
				evRep.Event = harness.EventPreInvocation
				writeAdapterReply(stdout, adapter, evRep)
				runPostWrite(postFns...)
				return
			}
			if evRep.Context != "" {
				parts = append(parts, evRep.Context)
			}
		}
		if deferred := c.takeDeferredHookNotes(in.SessionID); deferred != "" {
			parts = append(parts, deferred)
		}
		if note := c.takeNotes(in.SessionID, in.TranscriptPath); note != "" {
			parts = append(parts, note)
		}
		rep := harness.Reply{
			Event:    harness.EventPreInvocation,
			RawEvent: in.RawEvent,
			Context:  strings.Join(parts, "\n\n"),
		}
		writeAdapterReply(stdout, adapter, rep)
		runPostWrite(postFns...)

	case harness.KindPreTool:
		rep := harness.Reply{Event: harness.EventPreToolUse, RawEvent: in.RawEvent}
		if os.Getenv(runnerReadOnlyEnv) != "" {
			if in.ToolName == "" {
				rep.Decision = "deny"
				rep.Reason = "This is a read-only job, and this call names no tool."
				writeAdapterReply(stdout, adapter, rep)
				return
			}
			if !readJobTool(in.ToolName) {
				rep.Decision = "deny"
				rep.Reason = "This is a read-only job: only reading and searching files is allowed, not " + cmpStr(ev.RawToolName, in.ToolName) + "."
				writeAdapterReply(stdout, adapter, rep)
				return
			}
		}
		// PreToolUse matches "*" on Antigravity so read-only jobs reach every
		// tool; in normal sessions, unwatched tools fast-path to silence.
		if in.ToolName == "" || !preToolWatched(in.ToolName) {
			writeAdapterReply(stdout, adapter, rep)
			return
		}
		var notes []string
		var postFns []func()

		if adapter.Name() == "antigravity" && ev.RawToolName == "invoke_subagent" {
			c.noteSubagentPrompts(harness.AntigravitySubagentPrompts(ev.RawToolInput))
		}
		guardRep, guardPost := evalHookGuard(c, in)
		if guardPost != nil {
			postFns = append(postFns, guardPost)
		}
		if guardRep.Decision == "deny" {
			guardRep.RawEvent = in.RawEvent
			writeAdapterReply(stdout, adapter, guardRep)
			runPostWrite(postFns...)
			return
		}
		if guardRep.Context != "" {
			notes = append(notes, guardRep.Context)
		}

		if in.ToolName == harness.ToolAgent || in.ToolName == harness.ToolTask {
			gateRep := evalHookGate(c, in)
			if gateRep.Decision == "deny" {
				gateRep.RawEvent = in.RawEvent
				writeAdapterReply(stdout, adapter, gateRep)
				runPostWrite(postFns...)
				return
			}
			if gateRep.Context != "" {
				notes = append(notes, gateRep.Context)
			}
		}

		if in.ToolName == harness.ToolBash || in.ToolName == harness.ToolRead || in.ToolName == harness.ToolMonitor {
			nudgeRep, nudgePost := evalHookNudge(c, in)
			if nudgePost != nil {
				postFns = append(postFns, nudgePost)
			}
			if nudgeRep.Decision == "allow" {
				rep.Decision, rep.Reason = nudgeRep.Decision, nudgeRep.Reason
			}
			if nudgeRep.Context != "" {
				notes = append(notes, nudgeRep.Context)
			}
		}

		if in.ToolName == harness.ToolAskUserQuestion {
			_, evPost := evalHookEvent(c, in, noPrompts)
			if evPost != nil {
				postFns = append(postFns, evPost)
			}
		}

		if len(notes) > 0 {
			combined := strings.Join(notes, "\n\n")
			if caps.PreToolContext {
				rep.Context = combined
			} else if caps.DeferredContextHook {
				c.addDeferredHookNote(in.SessionID, combined)
			}
		}
		writeAdapterReply(stdout, adapter, rep)
		runPostWrite(postFns...)

	case harness.KindPostTool:
		var postFns []func()
		if in.ToolName == harness.ToolRead {
			c.keepScreenshot(in)
		}
		if in.ToolName == harness.ToolAskUserQuestion {
			_, evPost := evalHookEvent(c, in, noPrompts)
			if evPost != nil {
				postFns = append(postFns, evPost)
			}
		}

		var notes []string
		burnRep, burnPost := evalHookBurn(c, in)
		if burnPost != nil {
			postFns = append(postFns, burnPost)
		}
		if burnRep.StopTurn {
			if caps.PostToolContext {
				burnRep.RawEvent = in.RawEvent
				writeAdapterReply(stdout, adapter, burnRep)
				runPostWrite(postFns...)
				return
			}
			if caps.DeferredContextHook && burnRep.StopReason != "" {
				c.setDeferredStop(in.SessionID, burnRep.StopReason)
			}
		}
		if burnRep.Context != "" {
			notes = append(notes, burnRep.Context)
		}

		waitRep, waitAck := evalHookWait(c, in)
		if waitRep.Context != "" {
			notes = append(notes, waitRep.Context)
		}

		if !caps.AsyncHooks {
			c.detachPausePullIfDue()
		}

		rep := harness.Reply{Event: harness.EventPostToolUse, RawEvent: in.RawEvent}
		// Harnesses whose PreToolUse cannot emit context but PostToolUse can
		// (Gemini CLI) flush PreToolUse deferred notes here.
		if caps.PostToolContext {
			if deferred := c.takeDeferredHookNotes(in.SessionID); deferred != "" {
				notes = append([]string{deferred}, notes...)
			}
		}
		deferredSaved := false
		if len(notes) > 0 {
			combined := strings.Join(notes, "\n\n")
			if caps.PostToolContext {
				rep.Context = combined
			} else if caps.DeferredContextHook {
				deferredSaved = c.addDeferredHookNote(in.SessionID, combined)
			}
		}
		written := writeAdapterReply(stdout, adapter, rep)
		if waitAck != nil && ((caps.PostToolContext && written) || deferredSaved) {
			waitAck()
		}
		runPostWrite(postFns...)

	case harness.KindStop:
		// The event and the reply come first, the usage report after: it
		// makes requests of its own, and a slow server must not cost the
		// turn's end or its continuation (Audit 2460.13, 2501.6).
		rep, post := evalHookEvent(c, in, noPrompts)
		// The turn is over: a stop wp ship left for it has nothing to end.
		_ = c.takeDeferredStop(in.SessionID)
		switch {
		case rep.Decision == "continue" && rep.Reason != "":
			c.setHarnessContinuation(in.SessionID, promptDigest(rep.Reason))
		case ev.FullyIdle != nil && !*ev.FullyIdle:
			// Background work still runs: Antigravity calls the model again
			// when it ends, with the same last prompt, which is no new one.
			if _, h, ok := strings.Cut(c.lastHarnessPrompt(in.SessionID), "|"); ok {
				c.setHarnessContinuation(in.SessionID, h)
			}
		default:
			c.clearHarnessPrompt(in.SessionID)
		}
		c.carryStopMessage(caps, &rep, in.SessionID)
		writeAdapterReply(stdout, adapter, rep)
		c.reportTaskUsageAfter(in, caps)
		if !caps.AsyncHooks {
			c.detachUsageSync(in.SessionID, in.TranscriptPath)
		}
		runPostWrite(post)
		c.refreshHarnessHooks(adapter)

	case harness.KindSessionEnd:
		// As at Stop: SessionEnd has 2 s, so it is sent before the usage
		// report's requests, which run on in a process of their own.
		rep, post := evalHookEvent(c, in, noPrompts)
		writeAdapterReply(stdout, adapter, rep)
		c.reportTaskUsageAfter(in, caps)
		if !caps.AsyncHooks {
			c.detachUsageSync(in.SessionID, in.TranscriptPath)
		}
		runPostWrite(post)
	}
}

// carryStopMessage: a Stop reply's message for the person (a server note,
// the quota guard's stop) that the harness's Stop can't show goes to the next
// turn's context instead, so the model can pass it on (Audit 2501.12).
func (c *cli) carryStopMessage(caps harness.Capabilities, rep *harness.Reply, sessionID string) {
	if caps.StopMessage || rep.SystemMessage == "" {
		return
	}
	if caps.DeferredContextHook {
		c.addDeferredHookNote(sessionID, "Waypoint's message when the last turn ended, for the person: "+rep.SystemMessage)
	}
	rep.SystemMessage = ""
}

func preToolWatched(name string) bool {
	switch name {
	case harness.ToolBash, harness.ToolRead, harness.ToolEdit, harness.ToolWrite,
		harness.ToolMultiEdit, harness.ToolNotebookEdit, harness.ToolAgent,
		harness.ToolTask, harness.ToolAskUserQuestion, harness.ToolMonitor:
		return true
	}
	return false
}

// reportTaskUsage reports incremental transcript usage to any task claimed in
// cwd and pauses its clock (or simply pauses the clock when no transcript path
// is available).
func (c *cli) reportTaskUsage(sessionID, transcriptPath, cwd string) {
	if transcriptPath != "" && sessionID != "" {
		inBytes, _ := json.Marshal(map[string]string{
			"session_id":      sessionID,
			"transcript_path": transcriptPath,
			"cwd":             cwd,
		})
		hookClaudeReport(c, bytes.NewReader(inBytes))
		return
	}
	c.pauseTaskClock(sessionID, cwd)
}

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

func writeAdapterReply(stdout io.Writer, adapter harness.Adapter, r harness.Reply) bool {
	out := adapter.Encode(r)
	if len(out) == 0 {
		return false
	}
	_, err := stdout.Write(out)
	return err == nil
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
	exe, err := selfExe()
	if err != nil || throwawayBuild(exe) {
		return
	}
	backgroundStart(exe, "hook", "claude-pause")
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

func (c *cli) recordHarnessHooks(name, path string, res harness.InstallResult, exe string, uninstall bool) {
	_ = c.updateState(func(s *State) {
		if uninstall {
			if s.HarnessHooks != nil {
				delete(s.HarnessHooks, name)
			}
			return
		}
		if s.HarnessHooks == nil {
			s.HarnessHooks = map[string]*hooksInstalled{}
		}
		a := harness.ByName(name)
		schema := 1
		if a != nil {
			schema = a.SchemaVersion()
		}
		s.HarnessHooks[name] = &hooksInstalled{Schema: schema, Exe: exe, Settings: path, NoPrompts: res.NoPrompts}
	})
}

func (c *cli) refreshHarnessHooks(adapter harness.Adapter) {
	defer func() { _ = recover() }()
	if adapter == nil || adapter.Name() == "claude" {
		c.refreshHooks()
		return
	}
	// Never silently rewrite hooks for harnesses that require explicit user
	// trust (e.g. Codex /hooks), as modifying commands would disable them.
	if adapter.Caps().RequiresHookTrust {
		return
	}
	exe := hookExe()
	if exe == "wp" || throwawayBuild(exe) || os.Getenv("WAYPOINT_NO_HOOK_REFRESH") != "" {
		return
	}
	name := adapter.Name()
	wantSchema := adapter.SchemaVersion()
	due := func(h *hooksInstalled) bool {
		stale := h == nil || h.Schema < wantSchema || (h.Schema == wantSchema && h.Exe != exe)
		return stale && (h == nil || time.Since(h.Tried) >= hookRefreshEvery)
	}
	if !due(c.state.HarnessHooks[name]) {
		return
	}
	var path string
	claimed := false
	_ = c.updateState(func(s *State) {
		if s.HarnessHooks == nil {
			s.HarnessHooks = map[string]*hooksInstalled{}
		}
		if !due(s.HarnessHooks[name]) {
			return
		}
		if s.HarnessHooks[name] == nil {
			s.HarnessHooks[name] = &hooksInstalled{}
		}
		s.HarnessHooks[name].Tried = time.Now()
		path, claimed = s.HarnessHooks[name].Settings, true
	})
	if !claimed {
		return
	}
	if path == "" {
		home, _ := os.UserHomeDir()
		path = adapter.ConfigPath(home, os.Getenv)
	}
	if path == "" {
		return
	}
	res, err := adapter.Install(path, harness.InstallOpts{Exe: exe, KeepNoPrompts: true, OnlyIfInstalled: true})
	if err != nil || !res.Present {
		return
	}
	c.recordHarnessHooks(name, path, res, exe, false)
}

func hookInstallHarnessCmd(c *cli, harnessName string, args []string) error {
	fs := c.flags()
	uninstall := fs.Bool("uninstall", false, "remove the hooks")
	noPrompts := fs.Bool("no-prompts", false, "leave prompt text out of the reports")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	adapter := harness.ByName(harnessName)
	if adapter == nil {
		return fmt.Errorf("unknown harness %q", harnessName)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path := adapter.ConfigPath(home, os.Getenv)
	if path == "" {
		return fmt.Errorf("could not determine hook config path for %s", adapter.Label())
	}
	exe := hookExe()
	res, err := adapter.Install(path, harness.InstallOpts{Exe: exe, NoPrompts: *noPrompts, Uninstall: *uninstall})
	if err != nil {
		return err
	}
	c.recordHarnessHooks(adapter.Name(), path, res, exe, *uninstall)
	if !res.Changed {
		if *uninstall {
			c.println(adapter.Label() + " hooks weren't installed.")
		} else {
			c.println(adapter.Label() + " hooks are already installed in " + res.Path + ".")
		}
		return nil
	}
	if res.Backup != "" {
		c.println("Backed up", res.Path, "to", res.Backup)
	}
	if *uninstall {
		c.println("Removed the Waypoint hooks from", res.Path)
	} else {
		c.println("Installed " + adapter.Label() + " hooks in " + res.Path + ".")
		if adapter.Caps().RequiresHookTrust {
			c.println("Run /hooks in " + adapter.Label() + " to approve the new or updated hooks before they run.")
		}
		if res.NoPrompts {
			c.println("Prompts are not sent.")
		}
	}
	return nil
}

func hookAllCmd(c *cli, args []string) error {
	fs := c.flags()
	uninstall := fs.Bool("uninstall", false, "remove the hooks")
	noPrompts := fs.Bool("no-prompts", false, "leave prompt text out of the reports")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	var pass []string
	if *uninstall {
		pass = append(pass, "--uninstall")
	}
	if *noPrompts {
		pass = append(pass, "--no-prompts")
	}
	found := 0
	var errs []error
	for _, a := range harness.All() {
		if !harnessInstalledFn(a) {
			continue
		}
		found++
		var err error
		if a.Name() == "claude" {
			err = hookClaude(c, pass)
		} else {
			err = hookInstallHarnessCmd(c, a.Name(), pass)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.Label(), err))
		}
	}
	if found == 0 {
		c.println("No supported coding-agent harnesses found on this machine.")
	}
	return errors.Join(errs...)
}
