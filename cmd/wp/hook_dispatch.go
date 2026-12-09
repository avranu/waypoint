package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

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
			if rep.Event == "" {
				rep.Event = harness.EventPreToolUse
			}
			writeAdapterReply(stdout, adapter, rep)
			runPostWrite(post)
			return
		}
		var emptyEv harness.Event
		harness.FillEventFromKind(adapter, &emptyEv, kind)
		writeAdapterReply(stdout, adapter, harness.Reply{Event: emptyEv.Event, RawEvent: emptyEv.RawEvent})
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
			if rep.Event == "" {
				rep.Event = harness.EventPreToolUse
			}
			writeAdapterReply(stdout, adapter, rep)
			runPostWrite(post)
			return
		}
		var emptyEv harness.Event
		harness.FillEventFromKind(adapter, &emptyEv, kind)
		writeAdapterReply(stdout, adapter, harness.Reply{Event: emptyEv.Event, RawEvent: emptyEv.RawEvent})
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
		if in.HookEventName == harness.EventSessionStart {
			// A subagent's conversation is no session of its own: it is reported on
			// its parent's (WP-2282), and its instructions come with that SubagentStart.
			if adapter.Name() == "antigravity" && (c.subagentOf(in.SessionID) != nil || antigravityParentOf(in.SessionID) != "") {
				writeAdapterReply(stdout, adapter, harness.Reply{Event: harness.EventSessionStart, RawEvent: in.RawEvent})
				return
			}
			if filepath.IsAbs(in.Cwd) {
				c.rememberSessionRoot(in.SessionID, in.Cwd)
			}
			// Only PreInvocation harnesses (Antigravity) track per-turn prompt
			// digests here; clear the continuation flag alongside it so an
			// empty prevHash cannot match a fresh prompt as a continuation.
			if caps.DeferredContextHook {
				c.clearHarnessPrompt(in.SessionID)
				c.clearHarnessContinuation(in.SessionID)
			}
		}
		if in.HookEventName == harness.EventUserPromptSubmit {
			// Codex fires UserPromptSubmit for spawned subagents with agent_id
			// set and the parent's session_id; never treat a model-written
			// subagent prompt as typed by a person (would clear unattended mode
			// or execute /wp commands).
			if in.AgentID != "" {
				writeAdapterReply(stdout, adapter, harness.Reply{Event: harness.EventUserPromptSubmit, RawEvent: in.RawEvent})
				return
			}
			if filepath.IsAbs(in.Cwd) {
				c.rememberSessionRoot(in.SessionID, in.Cwd)
			}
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
		// initialNumSteps grows with trajectory steps inside one turn, so key
		// turn deduplication on sha256(lastUserInput) (never storing raw prompt
		// text) plus per-turn invocationNum/step/ended metadata (WP-2166);
		// suppress Stop-hook continuations so they never clear unattended state
		// or rerun /wp commands.
		var parts []string
		var postFns []func()
		pHash := promptDigest(in.Prompt)
		isContinuation := false
		if in.SessionID != "" && pHash != "" {
			prevHash := c.lastHarnessPrompt(in.SessionID)
			// Only the harness's own continuation flag lets a prompt with no
			// recorded predecessor count as a continuation: a stored
			// continuation whose prompt entry is gone (evicted, or written by
			// an older wp) must not swallow whatever the person types next
			// (2786.2, 2786.3). A background continuation stores the prompt
			// itself, so consumeMatchingContinuation still matches its resume.
			if c.consumeMatchingContinuation(in.SessionID, pHash) ||
				(ev.StopHookActive && (prevHash == pHash || prevHash == "")) ||
				(prevHash == pHash && c.hasHarnessContinuation(in.SessionID)) {
				isContinuation = true
				c.clearHarnessContinuation(in.SessionID)
				c.rememberHarnessTurn(in.SessionID, pHash, ev)
			}
		}
		isNewPrompt := !isContinuation && in.SessionID != "" && pHash != "" && c.isNewHarnessTurn(in.SessionID, pHash, ev)
		// A pending turn stop (wp ship's, from PostToolUse) ends the turn it
		// was set in; a person's new prompt starts another, which it doesn't.
		if stopReason := c.takeDeferredStop(in.SessionID); stopReason != "" && !isNewPrompt {
			c.markHarnessTurnEnded(in.SessionID)
			writeAdapterReply(stdout, adapter, harness.Reply{
				Event:      harness.EventPreInvocation,
				RawEvent:   in.RawEvent,
				StopTurn:   true,
				StopReason: stopReason,
			})
			return
		}
		// A subagent's first prompt was written by the model that started it:
		// no /wp command in it runs, it isn't a person's prompt, and later
		// invocations in the same subagent turn must not fetch the parent's
		// bundle either.
		isSubagent := pHash != "" && c.isSubagentPrompt(pHash)
		if isNewPrompt && isSubagent {
			c.clearHarnessContinuation(in.SessionID)
			c.rememberHarnessTurn(in.SessionID, pHash, ev)
			isNewPrompt = false
			// Antigravity has no SubagentStart hook: this first call is it. The
			// parent session gets the event, and the subagent the agent
			// instructions the server answers with (ADR146).
			if l := c.bindSubagent(in.SessionID, pHash, in.Prompt, noPrompts); l != nil {
				if text := subagentStarted(c, in, l, noPrompts); text != "" {
					parts = append(parts, truncateUTF8(text, maxSessionContext))
				}
			}
		}
		if isNewPrompt {
			// The pending continuation is dropped only once this prompt
			// starts a turn: a /wp command or a prompt the server stops
			// starts none, and background work still resumes the old turn
			// (2786.4).
			promptIn := in
			promptIn.HookEventName = harness.EventUserPromptSubmit
			slashRep := evalHookSlash(c, promptIn)
			if slashRep.StopTurn {
				c.markHarnessTurnEnded(in.SessionID)
				slashRep.Event = harness.EventPreInvocation
				writeAdapterReply(stdout, adapter, slashRep)
				return
			}
			c.resumeTaskClock(in.SessionID, in.Cwd, in.Prompt)
			evRep, evPost := evalHookEvent(c, promptIn, noPrompts)
			if evPost != nil {
				postFns = append(postFns, evPost)
			}
			if evRep.StopTurn {
				// Preserve any /wp btw/exe note consumed by evalHookSlash so it
				// is not lost when evalHookEvent stops the turn.
				if slashRep.Context != "" {
					c.addDeferredHookNote(in.SessionID, slashRep.Context)
				}
				c.markHarnessTurnEnded(in.SessionID)
				evRep.Event = harness.EventPreInvocation
				writeAdapterReply(stdout, adapter, evRep)
				runPostWrite(postFns...)
				return
			}
			c.clearHarnessContinuation(in.SessionID)
			c.rememberHarnessTurn(in.SessionID, pHash, ev)
			if slashRep.Context != "" {
				parts = append(parts, slashRep.Context)
			}
			if evRep.Context != "" {
				parts = append(parts, evRep.Context)
			}
		} else if !isContinuation && in.SessionID != "" && pHash != "" {
			c.advanceHarnessTurn(in.SessionID, ev)
		}
		if deferred := c.takeDeferredHookNotes(in.SessionID); deferred != "" {
			parts = append(parts, deferred)
		}
		if note := c.takeNotes(in.SessionID, in.TranscriptPath); note != "" {
			parts = append(parts, note)
		}
		var bundleAck func()
		if !isNewPrompt && !isSubagent {
			existingLen := len(strings.Join(parts, "\n\n"))
			var bundled string
			bundled, bundleAck = evalHookBundle(c, in, existingLen)
			if bundled != "" {
				parts = append(parts, bundled)
			}
		}
		rep := harness.Reply{
			Event:    harness.EventPreInvocation,
			RawEvent: in.RawEvent,
			Context:  strings.Join(parts, "\n\n"),
		}
		if writeAdapterReply(stdout, adapter, rep) && bundleAck != nil {
			bundleAck()
		}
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
			c.noteSubagentLaunches(in.SessionID, harness.AntigravitySubagentLaunches(ev.RawToolInput))
		}
		guardRep, guardPost := evalHookGuard(c, in)
		if guardPost != nil {
			postFns = append(postFns, guardPost)
		}
		if guardRep.Decision == "deny" {
			guardRep.Event = harness.EventPreToolUse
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
				gateRep.Event = harness.EventPreToolUse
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
			} else if caps.DeferredContextHook || caps.PostToolContext {
				c.addDeferredHookNote(in.SessionID, combined)
			}
		}
		writeAdapterReply(stdout, adapter, rep)
		runPostWrite(postFns...)

	case harness.KindPostTool:
		if caps.DeferredContextHook {
			c.touchHarnessPrompt(in.SessionID)
		}
		var postFns []func()
		if in.ToolName == harness.ToolRead {
			c.keepScreenshot(in)
		}
		if in.ToolName == harness.ToolAskUserQuestion || (in.ToolName == harness.ToolBash && c.watching(in.SessionID)) {
			_, evPost := evalHookEvent(c, in, noPrompts)
			if evPost != nil {
				postFns = append(postFns, evPost)
			}
		}

		var notes []string
		extraLen := 0
		if caps.PostToolContext {
			extraLen = c.deferredNotesLen(in.SessionID)
		}
		// Only fetch mid-turn bundles on PostToolUse when this harness emits
		// PostToolContext directly; DeferredContextHook harnesses (Antigravity)
		// fetch and ack directly on PreInvocation right before the model call,
		// avoiding DeferredNotes eviction or DeferredStop drops.
		burnRep, burnPost, burnAck := evalHookBurnOpts(c, in, burnHookOpts{bundle: caps.PostToolContext, extraContextLen: extraLen})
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

		waitRep, waitAck := evalHookWaitOpts(c, in, caps.PostToolContext)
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
		if len(notes) > 0 {
			combined := strings.Join(notes, "\n\n")
			if caps.PostToolContext {
				rep.Context = combined
			} else if caps.DeferredContextHook {
				_ = c.addDeferredHookNote(in.SessionID, combined)
			}
		}
		written := writeAdapterReply(stdout, adapter, rep)
		if caps.PostToolContext && written {
			if burnAck != nil {
				burnAck()
			}
			if waitAck != nil {
				waitAck()
			}
		}
		runPostWrite(postFns...)

	case harness.KindStop:
		if adapter.Name() == "antigravity" && c.subagentOf(in.SessionID) != nil {
			subagentStopped(c, adapter, in, ev, stdout, noPrompts)
			return
		}
		// The event and the reply come first, the usage report after: it
		// makes requests of its own, and a slow server must not cost the
		// turn's end or its continuation (Audit 2460.13, 2501.6).
		// Background work still runs: Antigravity calls the model again when
		// it ends, with the same last prompt, which is no new one. Arm that
		// before the event's server requests, so a slow server or a Stop hook
		// cut off at its timeout cannot lose it (2786.5). It lasts
		// harnessBackgroundTTL, past the 30m prompt TTL (2784.1), but not
		// for ever (2786.1).
		bgRunning := ev.FullyIdle != nil && !*ev.FullyIdle
		bgArmed := false
		if bgRunning {
			if h := c.lastHarnessPrompt(in.SessionID); h != "" {
				bgArmed = c.setBackgroundContinuation(in.SessionID, h)
			}
		}
		rep, post := evalHookEvent(c, in, noPrompts)
		// The turn is over: a stop wp ship left for it has nothing to end.
		_ = c.takeDeferredStop(in.SessionID)
		switch {
		case rep.Decision == "continue" && rep.Reason != "":
			if bgRunning {
				// Even with a Stop continue reply, Antigravity may resume
				// with the last prompt only when the background work ends
				// (2785.1).
				c.setBackgroundContinuation(in.SessionID, promptDigest(rep.Reason))
			} else {
				c.setHarnessContinuation(in.SessionID, promptDigest(rep.Reason))
			}
		case bgRunning:
			if h := c.lastHarnessPrompt(in.SessionID); h != "" && !bgArmed {
				c.setBackgroundContinuation(in.SessionID, h)
			}
		default:
			c.clearHarnessPrompt(in.SessionID)
			c.clearHarnessContinuation(in.SessionID)
		}
		if rep.Event == "" {
			rep.Event = harness.EventStop
		}
		if rep.RawEvent == "" {
			rep.RawEvent = in.RawEvent
		}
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
		c.clearHarnessPrompt(in.SessionID)
		c.clearHarnessContinuation(in.SessionID)
		rep, post := evalHookEvent(c, in, noPrompts)
		writeAdapterReply(stdout, adapter, rep)
		c.reportTaskUsageAfter(in, caps)
		if !caps.AsyncHooks {
			c.detachUsageSync(in.SessionID, in.TranscriptPath)
		}
		runPostWrite(post)
	default:
		writeAdapterReply(stdout, adapter, harness.Reply{Event: ev.Event, RawEvent: ev.RawEvent})
	}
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

func writeAdapterReply(stdout io.Writer, adapter harness.Adapter, r harness.Reply) bool {
	out := adapter.Encode(r)
	if len(out) == 0 {
		return false
	}
	_, err := stdout.Write(out)
	return err == nil
}
