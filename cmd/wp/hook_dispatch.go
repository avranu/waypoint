package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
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
		FullyIdle:       ev.FullyIdle,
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

// handleUnreadableHookInput handles oversized, unreadable, or invalid-JSON
// hook payloads for KindPreTool and KindPermission:
//  1. Read-only runner jobs fail closed with "deny" (KindPreTool strictly on
//     WAYPOINT_RUNNER_READ_ONLY per cmd/wp/read_pictures.go; KindPermission on
//     both WAYPOINT_RUNNER_READ_ONLY and WAYPOINT_RUNNER_READ_JOB).
//  2. Unattended sessions run evalGuardUnreadable ("deny" + guard.log/metrics).
//  3. Interactive KindPermission payloads always fail safe with explicit "ask"
//     (never an empty decision that could leave an auto-allow effect untouched).
func handleUnreadableHookInput(c *cli, adapter harness.Adapter, kind string, stdout io.Writer, why error) {
	evName := harness.EventPreToolUse
	roBlocked := os.Getenv(runnerReadOnlyEnv) != ""
	if kind == harness.KindPermission {
		evName = harness.EventPermission
		roBlocked = isReadOnlyRunnerJob()
	}
	if roBlocked {
		writeAdapterReply(stdout, adapter, harness.Reply{
			Event:    evName,
			Decision: "deny",
			Reason:   "This is a read-only job, and this call couldn't be read (" + why.Error() + ").",
		})
		return
	}
	rep, post := c.evalGuardUnreadable(why)
	rep.Event = evName
	if kind == harness.KindPermission && rep.Decision == "" {
		rep.Decision = "ask"
	}
	writeAdapterReply(stdout, adapter, rep)
	runPostWrite(post)
}

// hookRun decodes one wire hook payload using adapter, executes Waypoint's
// harness-agnostic policy handlers for kind, routes advisory context according
// to adapter.Caps(), and encodes the resulting Reply back to stdout.
func hookRun(c *cli, adapter harness.Adapter, kind string, stdin io.Reader, stdout io.Writer, noPrompts bool) {
	maxBytes := int64(4 << 20)
	if kind == harness.KindPreTool || kind == harness.KindPermission {
		maxBytes = guardInputMax
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, maxBytes+1))
	if err != nil || int64(len(raw)) > maxBytes {
		if kind == harness.KindPreTool || kind == harness.KindPermission {
			why := err
			if why == nil {
				why = fmt.Errorf("it is over %d MB", maxBytes>>20)
			}
			handleUnreadableHookInput(c, adapter, kind, stdout, why)
			return
		}
		var emptyEv harness.Event
		harness.FillEventFromKind(adapter, &emptyEv, kind)
		writeAdapterReply(stdout, adapter, harness.Reply{Event: emptyEv.Event, RawEvent: emptyEv.RawEvent})
		return
	}
	ev, err := adapter.Decode(raw)
	if err != nil {
		if kind == harness.KindPreTool || kind == harness.KindPermission {
			handleUnreadableHookInput(c, adapter, kind, stdout, fmt.Errorf("it isn't JSON: %w", err))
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
		// resumeCtx: the handoff the server answers a real restart of the
		// task's clock with (WP-2522); "" on every other prompt.
		var resumeCtx string
		var modelPost func()
		if in.HookEventName == harness.EventSessionStart {
			// A subagent is never a separate top-level session on any harness:
			// ignore SessionStart when AgentID is set so child lifecycles never
			// create phantom sessions or clobber the parent session's metadata.
			if in.AgentID != "" {
				writeAdapterReply(stdout, adapter, harness.Reply{Event: harness.EventSessionStart, RawEvent: in.RawEvent})
				return
			}
			// A subagent's conversation is no session of its own: it is reported on
			// its parent's (WP-2282), and its instructions come with that SubagentStart.
			// Because Antigravity fires SessionStart before the subagent's first
			// PreInvocation can bind it, defer SessionStart while an unbound
			// invoke_subagent launch is in flight and flush it on PreInvocation if
			// the conversation turns out to be a new top-level session.
			if adapter.Name() == "antigravity" {
				if c.isKnownAntigravitySubagent(in) {
					writeAdapterReply(stdout, adapter, harness.Reply{Event: harness.EventSessionStart, RawEvent: in.RawEvent})
					return
				}
				if c.hasPendingSubagentLaunch() {
					c.clearHarnessPrompt(in.SessionID)
					c.clearHarnessContinuation(in.SessionID)
					c.savePendingSessionStart(in)
					writeAdapterReply(stdout, adapter, harness.Reply{Event: harness.EventSessionStart, RawEvent: in.RawEvent})
					return
				}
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
			modelPost = func() {
				c.baselineHarnessHookModel(adapter, in)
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
			modelPost = c.deferHarnessModelObservation(adapter, in, caps, true, noPrompts)
			// Do not mistake a Stop-hook continuation prompt (re-injected by
			// Gemini CLI or Codex) for a human typing a new prompt.
			if c.consumeMatchingContinuation(in.SessionID, promptDigest(in.Prompt)) {
				writeAdapterReply(stdout, adapter, harness.Reply{Event: harness.EventUserPromptSubmit, RawEvent: in.RawEvent})
				runPostWrite(modelPost)
				return
			}
			slashRep = evalHookSlash(c, in)
			if slashRep.StopTurn {
				writeAdapterReply(stdout, adapter, slashRep)
				runPostWrite(modelPost)
				return
			}
			resumeCtx = c.cutHookContext(harness.EventUserPromptSubmit, c.resumeTaskClock(in.SessionID, in.Cwd, in.Prompt))
		}
		rep, post := evalHookEvent(c, in, noPrompts)
		if in.HookEventName == harness.EventUserPromptSubmit && rep.StopTurn && resumeCtx != "" {
			// The prompt is stopped, but the clock did restart and the
			// server answers a restart with its handoff once: keep it for
			// the prompt that does start a turn.
			c.addDeferredHookNote(in.SessionID, resumeCtx)
		}
		if in.HookEventName == harness.EventUserPromptSubmit && !rep.StopTurn {
			deferred := c.takeDeferredHookNotes(in.SessionID)
			combined := joinParts(slashRep.Context, resumeCtx, rep.Context, deferred)
			if combined != "" {
				rep.Event, rep.RawEvent, rep.Context = harness.EventUserPromptSubmit, in.RawEvent, combined
			}
		}
		writeAdapterReply(stdout, adapter, rep)
		runPostWrite(post, modelPost)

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
		// invocations in the same subagent turn (or follow-up turns sent via
		// send_message) must not fetch the parent's bundle or register a
		// top-level session either.
		var subLaunch *subagentLaunch
		if adapter.Name() == "antigravity" {
			subLaunch = c.subagentOf(in.SessionID)
		}
		isSubagent := (pHash != "" && c.isSubagentPrompt(pHash)) || subLaunch != nil
		// Fall back to conversation_summaries.db once on a new turn's first
		// invocation so a subagent not tracked in state (e.g. spawned outside
		// invoke_subagent or after a lock timeout) never creates a phantom
		// top-level session.
		if !isSubagent && adapter.Name() == "antigravity" && isNewPrompt && ev.InvocationNum == 0 {
			if antigravityParentOf(in.SessionID, in.TranscriptPath) != "" {
				isSubagent = true
			}
		}
		if isSubagent {
			c.clearPendingSessionStart(in.SessionID)
			c.clearHarnessModel(in.SessionID)
		}
		if isSubagent && (isNewPrompt || (subLaunch == nil && pHash != "")) {
			if isNewPrompt {
				c.clearHarnessContinuation(in.SessionID)
				c.rememberHarnessTurn(in.SessionID, pHash, ev)
				isNewPrompt = false
			}
			// Antigravity has no SubagentStart hook: this first call (or a
			// resumed turn after Stop, or a retry after a lock timeout) is it.
			// The parent session gets the event, and the subagent the agent
			// instructions the server answers with (ADR146).
			if l := c.bindSubagent(in.SessionID, pHash, in.Prompt, in.TranscriptPath, noPrompts); l != nil {
				if text := subagentStarted(c, in, l, noPrompts); text != "" {
					parts = append(parts, c.cutHookContext(harness.EventSubagentStart, text))
				}
			}
		}
		// Flush any deferred SessionStart on any non-subagent PreInvocation
		// (even when isNewPrompt is false) so startup registration and context
		// are never lost.
		var flushedSessionCtx string
		if !isSubagent && adapter.Name() == "antigravity" {
			if pending := c.takePendingSessionStart(in.SessionID); pending != nil {
				if pending.Cwd == "" {
					pending.Cwd = in.Cwd
				}
				if pending.Model == "" {
					pending.Model = in.Model
				}
				if pending.TranscriptPath == "" {
					pending.TranscriptPath = in.TranscriptPath
				}
				if filepath.IsAbs(pending.Cwd) {
					c.rememberSessionRoot(pending.SessionID, pending.Cwd)
				}
				flushedPending := *pending
				postFns = append(postFns, func() {
					c.baselineHarnessHookModel(adapter, flushedPending)
				})
				ssRep, ssPost := evalHookEvent(c, *pending, noPrompts)
				if ssPost != nil {
					postFns = append(postFns, ssPost)
				}
				flushedSessionCtx = ssRep.Context
			}
		}
		if !isSubagent {
			if modelPost := c.deferHarnessModelObservation(adapter, in, caps, true, noPrompts); modelPost != nil {
				postFns = append(postFns, modelPost)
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
				if flushedSessionCtx != "" {
					c.addDeferredHookNote(in.SessionID, flushedSessionCtx)
				}
				c.markHarnessTurnEnded(in.SessionID)
				slashRep.Event = harness.EventPreInvocation
				writeAdapterReply(stdout, adapter, slashRep)
				runPostWrite(postFns...)
				return
			}
			// The handoff the server answers a real restart with (WP-2522).
			resumeCtx := c.cutHookContext(harness.EventPreInvocation, c.resumeTaskClock(in.SessionID, in.Cwd, in.Prompt))
			evRep, evPost := evalHookEvent(c, promptIn, noPrompts)
			if evPost != nil {
				postFns = append(postFns, evPost)
			}
			if evRep.StopTurn {
				// Preserve any flushed SessionStart context, /wp btw/exe
				// note consumed by evalHookSlash and resume handoff when
				// evalHookEvent stops the turn.
				if keep := joinParts(flushedSessionCtx, slashRep.Context, resumeCtx); keep != "" {
					c.addDeferredHookNote(in.SessionID, keep)
				}
				c.markHarnessTurnEnded(in.SessionID)
				evRep.Event = harness.EventPreInvocation
				writeAdapterReply(stdout, adapter, evRep)
				runPostWrite(postFns...)
				return
			}
			c.clearHarnessContinuation(in.SessionID)
			c.rememberHarnessTurn(in.SessionID, pHash, ev)
			if flushedSessionCtx != "" {
				parts = append(parts, flushedSessionCtx)
			}
			if slashRep.Context != "" {
				parts = append(parts, slashRep.Context)
			}
			if resumeCtx != "" {
				parts = append(parts, resumeCtx)
			}
			if evRep.Context != "" {
				parts = append(parts, evRep.Context)
			}
		} else {
			if flushedSessionCtx != "" {
				parts = append(parts, flushedSessionCtx)
			}
			if !isContinuation && in.SessionID != "" && pHash != "" {
				c.advanceHarnessTurn(in.SessionID, ev)
			}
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
		// Keep KindPreTool strictly gated on WAYPOINT_RUNNER_READ_ONLY (never
		// WAYPOINT_RUNNER_READ_JOB): per cmd/wp/read_pictures.go, Codex read-only
		// jobs set WAYPOINT_RUNNER_READ_JOB=1 and rely on shell reads.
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
		// PreToolUse matches "*" on Antigravity/Codex/Gemini so read-only jobs
		// and PreToolClassifier harnesses reach every tool. Unwatched tools
		// fast-path to silence only when no PreToolClassifier is configured.
		classifierPath := ""
		if caps.PreToolClassifier {
			classifierPath = resolvePermissionClassifier()
		}
		if in.ToolName == "" || (!preToolWatched(in.ToolName) && classifierPath == "") {
			writeAdapterReply(stdout, adapter, rep)
			return
		}
		var notes []string
		var postFns []func()
		// Attribute an Antigravity subagent's tool calls to its root parent
		// session (with AgentID = subagent conversation ID), matching Claude
		// Code's contract so unattended guards, AskUserQuestion, and nested
		// invoke_subagent calls inherit the top-level session boundary.
		toolIn := in
		var callerLaunch *subagentLaunch
		if adapter.Name() == "antigravity" {
			if l := c.subagentOf(in.SessionID); l != nil && l.Parent != "" {
				callerLaunch = l
				toolIn.SessionID = c.subagentRootParent(l.Parent)
				toolIn.AgentID = in.SessionID
			}
		}
		if preToolWatched(in.ToolName) {
			if modelPost := c.deferHarnessModelObservation(adapter, toolIn, caps, false, noPrompts); modelPost != nil {
				postFns = append(postFns, modelPost)
			}

			guardRep, guardPost := evalHookGuard(c, toolIn)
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
				gateRep := evalHookGate(c, toolIn)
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

			// Record invoke_subagent launches only after guard and gate allow the
			// tool call, so a denied launch never leaks unbound entries or defers
			// subsequent top-level SessionStarts.
			if adapter.Name() == "antigravity" && strings.EqualFold(strings.TrimSpace(ev.RawToolName), "invoke_subagent") {
				parentModel := concreteSubagentModel(in.Model)
				if parentModel == "" {
					parentModel, _ = harnessSessionModel("antigravity", in.SessionID, in.TranscriptPath)
				}
				if parentModel == "" && callerLaunch != nil {
					parentModel = resolveAntigravitySubagentModel("", callerLaunch.Model, callerLaunch.ParentModel, callerLaunch.Parent)
				}
				c.noteSubagentLaunches(toolIn.SessionID, in.SessionID, parentModel, harness.AntigravitySubagentLaunches(ev.RawToolInput))
			}

			if in.ToolName == harness.ToolBash || in.ToolName == harness.ToolRead || in.ToolName == harness.ToolMonitor {
				nudgeRep, nudgePost := evalHookNudge(c, toolIn)
				if nudgePost != nil {
					postFns = append(postFns, nudgePost)
				}
				if nudgeRep.Decision == "deny" {
					nudgeRep.Event = harness.EventPreToolUse
					nudgeRep.RawEvent = in.RawEvent
					writeAdapterReply(stdout, adapter, nudgeRep)
					runPostWrite(postFns...)
					return
				}
				if nudgeRep.Decision == "allow" {
					rep.Decision, rep.Reason = nudgeRep.Decision, nudgeRep.Reason
				}
				if nudgeRep.Context != "" {
					notes = append(notes, nudgeRep.Context)
				}
			}

			if in.ToolName == harness.ToolAskUserQuestion {
				_, evPost := evalHookEvent(c, toolIn, noPrompts)
				if evPost != nil {
					postFns = append(postFns, evPost)
				}
			}
		}

		if classifierPath != "" {
			calls := canonicalClassifierCalls(ev)
			if len(calls) > 0 {
				dec, reason, _ := evalPermissionClassifier(context.Background(), classifierPath, toolIn.SessionID, toolIn.Cwd, toolIn.ToolUseID, calls)
				switch dec {
				case "deny":
					rep.Decision = "deny"
					rep.Reason = reason
					writeAdapterReply(stdout, adapter, rep)
					runPostWrite(postFns...)
					return
				case "auto_approve":
					if rep.Decision == "" {
						rep.Decision = "allow"
					}
				}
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
		toolIn := in
		if adapter.Name() == "antigravity" {
			if l := c.subagentOf(in.SessionID); l != nil && l.Parent != "" {
				toolIn.SessionID = c.subagentRootParent(l.Parent)
				toolIn.AgentID = in.SessionID
			}
		}
		var postFns []func()
		if modelPost := c.deferHarnessModelObservation(adapter, toolIn, caps, false, noPrompts); modelPost != nil {
			postFns = append(postFns, modelPost)
		}
		if in.ToolName == harness.ToolRead {
			c.keepScreenshot(toolIn)
		}
		if in.ToolName == harness.ToolAskUserQuestion || (in.ToolName == harness.ToolBash && c.watching(toolIn.SessionID)) {
			_, evPost := evalHookEvent(c, toolIn, noPrompts)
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
		burnRep, burnPost, burnAck := evalHookBurnOpts(c, toolIn, burnHookOpts{bundle: caps.PostToolContext, extraContextLen: extraLen})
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
		waitExisting := extraLen
		if len(notes) > 0 {
			waitExisting = hookContextTotal(extraLen, len(strings.Join(notes, "\n\n")))
		}

		waitRep, waitAck := evalHookWaitOpts(c, toolIn, caps.PostToolContext, waitExisting)
		if waitRep.Context != "" {
			notes = append(notes, waitRep.Context)
		}

		if diffNote := evalProtectedDiffPostTool(toolIn); diffNote != "" {
			notes = append(notes, diffNote)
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
		if adapter.Name() == "antigravity" && (c.subagentOf(in.SessionID) != nil || antigravityParentOf(in.SessionID, in.TranscriptPath) != "") {
			subagentStopped(c, adapter, in, ev, stdout, noPrompts)
			return
		}
		if adapter.Name() == "antigravity" {
			c.clearPendingSessionStart(in.SessionID)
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
		modelPost := c.deferHarnessModelObservation(adapter, in, caps, true, noPrompts)
		rep, post := evalHookEvent(c, in, noPrompts)
		// The turn is over: a stop wp ship left for it has nothing to end.
		_ = c.takeDeferredStop(in.SessionID)
		// Run the stateless protected-path git-diff backstop unless the session
		// is already stopped by quota/budget guardrails (WP-2517 / WP-ADR175).
		if c.guardStopped(in.SessionID) == "" {
			if over, _ := c.fanoutSessionOver(in.SessionID); !over {
				applyProtectedDiffStop(c, &rep, in)
			}
		}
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
		// On harnesses whose Stop wire contract lacks a passive systemMessage
		// field (e.g. Antigravity, OpenCode), defer any non-continuing Stop
		// SystemMessage (such as an interactive protected-diff warning) to the
		// next PreInvocation / PostTool / prompt hook so it is never silently
		// dropped.
		if !caps.StopSystemMessage && rep.Decision != "continue" && rep.SystemMessage != "" && (caps.DeferredContextHook || caps.PostToolContext) {
			if !c.addDeferredHookNote(in.SessionID, rep.SystemMessage) {
				c.countDrop("deferred_stop_note", harness.EventStop, 1)
			}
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
		runPostWrite(post, modelPost)
		c.refreshHarnessHooks(adapter)

	case harness.KindSessionEnd:
		// A subagent ending is never a top-level SessionEnd on any harness.
		if in.AgentID != "" || (adapter.Name() == "antigravity" && c.isKnownAntigravitySubagent(in)) {
			writeAdapterReply(stdout, adapter, harness.Reply{Event: harness.EventSessionEnd, RawEvent: in.RawEvent})
			return
		}
		// As at Stop: SessionEnd has 2 s, so it is sent before the usage
		// report's requests, which run on in a process of their own.
		c.clearHarnessPrompt(in.SessionID)
		c.clearHarnessContinuation(in.SessionID)
		rep, post := evalHookEvent(c, in, noPrompts)
		writeAdapterReply(stdout, adapter, rep)
		c.clearHarnessModel(in.SessionID)
		c.reportTaskUsageAfter(in, caps)
		if !caps.AsyncHooks {
			c.detachUsageSync(in.SessionID, in.TranscriptPath)
		}
		runPostWrite(post)
	case harness.KindPermission:
		rep := harness.Reply{Event: harness.EventPermission, RawEvent: in.RawEvent}
		if isReadOnlyRunnerJob() {
			if in.ToolName == "" || !readJobTool(in.ToolName) {
				rep.Decision = "deny"
				rep.Reason = "This is a read-only job: only reading and searching files is allowed, not " + cmpStr(ev.RawToolName, cmpStr(in.ToolName, "this action")) + "."
				writeAdapterReply(stdout, adapter, rep)
				return
			}
		}
		wpDecision := ev.WPDecision
		if wpDecision == "deny" {
			rep.Decision, rep.Reason = "deny", "Blocked by Waypoint's guard hook."
			writeAdapterReply(stdout, adapter, rep)
			return
		}
		if wpDecision == "ask" {
			rep.Decision = "ask"
			writeAdapterReply(stdout, adapter, rep)
			return
		}
		var postFns []func()
		// On a cache miss (permission.evaluate fired without a prior
		// tool.execute.before), run Waypoint's canonical pre-tool checks here
		// so Waypoint deny and allow verdicts still act with full subagent
		// attribution. On a cache hit, execute.before already ran them.
		if !ev.FromCache && in.ToolName != "" && preToolWatched(in.ToolName) {
			guardRep, guardPost := evalHookGuard(c, in)
			if guardPost != nil {
				postFns = append(postFns, guardPost)
			}
			if guardRep.Decision == "deny" {
				guardRep.Event = harness.EventPermission
				guardRep.RawEvent = in.RawEvent
				writeAdapterReply(stdout, adapter, guardRep)
				runPostWrite(postFns...)
				return
			}
			if in.ToolName == harness.ToolAgent || in.ToolName == harness.ToolTask {
				gateRep := evalHookGate(c, in)
				if gateRep.Decision == "deny" {
					gateRep.Event = harness.EventPermission
					gateRep.RawEvent = in.RawEvent
					writeAdapterReply(stdout, adapter, gateRep)
					runPostWrite(postFns...)
					return
				}
			}
			if in.ToolName == harness.ToolBash || in.ToolName == harness.ToolRead || in.ToolName == harness.ToolMonitor {
				nudgeRep, nudgePost := evalHookNudge(c, in)
				if nudgePost != nil {
					postFns = append(postFns, nudgePost)
				}
				if nudgeRep.Decision == "deny" {
					nudgeRep.Event = harness.EventPermission
					nudgeRep.RawEvent = in.RawEvent
					writeAdapterReply(stdout, adapter, nudgeRep)
					runPostWrite(postFns...)
					return
				}
				if nudgeRep.Decision == "allow" {
					wpDecision = "allow"
				}
			}
		}
		if classifierPath := resolvePermissionClassifier(); classifierPath != "" {
			calls := canonicalClassifierCalls(ev)
			if len(calls) == 0 {
				// Non-translatable scopes: keep doom_loop, malformed/unseen
				// file mutations, sensitive external_directory paths (e.g. /etc),
				// and unknown MCP actions failing safe to "ask". Only preserve
				// OpenCode's full-access "allow" for explicitly routine safe
				// scopes (scratch /tmp, workspace /projects or .t3/worktrees,
				// and T3 Code's own orchestration tools).
				if ev.PermissionEffect != "allow" || !isSafeFullAccessOpenCodeScope(ev) {
					rep.Decision = "ask"
				}
			} else {
				dec, reason, failed := evalPermissionClassifier(context.Background(), classifierPath, in.SessionID, in.Cwd, in.ToolUseID, calls)
				switch dec {
				case "deny":
					rep.Decision = "deny"
					rep.Reason = reason
					writeAdapterReply(stdout, adapter, rep)
					runPostWrite(postFns...)
					return
				case "auto_approve":
					rep.Decision = "allow"
				case "allow":
					// Explicit classifier pass-through "allow" (e.g. safe dev bash
					// commands in pre_tool_guard.py): preserve OpenCode's full-access
					// allow, while still asking when OpenCode itself asked.
					if failed {
						rep.Decision = "ask"
					} else if ev.PermissionEffect == "allow" {
						// Preserve OpenCode's full-access allow (empty decision keeps ev.effect).
					} else if wpDecision == "allow" {
						rep.Decision = "allow"
					} else {
						rep.Decision = "ask"
					}
				default:
					// Explicit classifier "ask", empty decision, or failure ALWAYS
					// fails safe to "ask", even in full-access sessions (Audit 7098.1).
					rep.Decision = "ask"
				}
			}
		} else if wpDecision == "allow" {
			rep.Decision = "allow"
		}
		writeAdapterReply(stdout, adapter, rep)
		runPostWrite(postFns...)

	case harness.KindProtectedDiff:
		rep := evalProtectedDiffHook(c, in)
		writeAdapterReply(stdout, adapter, rep)
	default:
		writeAdapterReply(stdout, adapter, harness.Reply{Event: ev.Event, RawEvent: ev.RawEvent})
	}
}

// isSafeFullAccessOpenCodeScope reports whether a non-translatable OpenCode
// permission action is a routine safe scope that may preserve OpenCode's own
// full-access "allow" (scratch /tmp, workspace /projects or .t3/worktrees, or
// T3 Code's own orchestration MCP tools). Sensitive paths (/etc, /root, /proc,
// .ssh, .config, .docker, .env, etc., including through symlinks or globs),
// doom_loop, execute, malformed grep/glob, unseen-content writes, webfetch,
// and arbitrary MCP tools return false so they fail safe to "ask".
func isSafeFullAccessOpenCodeScope(ev harness.Event) bool {
	act := strings.ToLower(strings.TrimSpace(ev.PermissionAction))
	home := resolvedUserHome()
	if suffix, ok := stripT3CodeServerPrefix(act); ok && suffix == "tool_call" {
		return isSafeT3CodeToolCall(ev, home)
	}
	if isKnownT3CodeOrchestrationAction(act) {
		return true
	}
	switch act {
	case "skill", "todowrite", "todoread", "question":
		// Non-path scopes may carry wildcard "*" in PermissionResources; only
		// verify ev.Cwd and any explicit path/URI fields in tool_input.
		return !hasUnsafeToolInputPaths(ev, false, home)
	case "lsp":
		// Inspect both ToolInput/RawToolInput paths/URIs and non-wildcard
		// PermissionResources (cache-miss LSP calls carry URIs in resources);
		// fail closed on malformed/deep ToolInput or empty ev.Cwd (Audit 7132.2).
		paths, ok := collectToolInputPathCandidates(ev)
		if !ok {
			return false
		}
		for _, r := range ev.PermissionResources {
			if t := strings.TrimSpace(r); t != "" && t != "*" {
				paths = append(paths, t)
			}
		}
		if len(paths) == 0 {
			return ev.Cwd != "" && isSafeFullAccessPath(ev.Cwd, "", home)
		}
		for _, p := range paths {
			if !isSafeFullAccessPath(p, ev.Cwd, home) {
				return false
			}
		}
		return true
	case "codesearch":
		// PermissionResources for codesearch can be query strings or "*";
		// validate all nested ToolInput/RawToolInput paths/URIs against the same
		// safe-directory boundary as external_directory, failing closed on empty ev.Cwd.
		paths, ok := collectToolInputPathCandidates(ev)
		if !ok {
			return false
		}
		if len(paths) == 0 {
			return ev.Cwd != "" && isSafeFullAccessPath(ev.Cwd, "", home)
		}
		for _, p := range paths {
			if !isSafeFullAccessPath(p, ev.Cwd, home) {
				return false
			}
		}
		return true
	case "list":
		paths, ok := collectToolInputPathCandidates(ev)
		if !ok {
			return false
		}
		for _, r := range ev.PermissionResources {
			if t := strings.TrimSpace(r); t != "" && t != "*" {
				paths = append(paths, t)
			}
		}
		if len(paths) == 0 {
			return ev.Cwd != "" && isSafeFullAccessPath(ev.Cwd, "", home)
		}
		for _, p := range paths {
			if !isSafeFullAccessPath(p, ev.Cwd, home) {
				return false
			}
		}
		return true
	case "external_directory":
		if len(ev.PermissionResources) == 0 {
			return false
		}
		for _, raw := range ev.PermissionResources {
			if !isSafeFullAccessPath(raw, ev.Cwd, home) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func resolvedUserHome() string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return ""
	}
	if rh, ok := resolvePathForSafety(h); ok && rh != "" {
		return strings.TrimRight(rh, "/")
	}
	return strings.TrimRight(filepath.ToSlash(filepath.Clean(h)), "/")
}

// isSafeFullAccessPath enforces the unified safe-directory boundary for
// external_directory, list, lsp, and codesearch (Audit 7123.5, 7144.10/25/26):
// allows only /tmp, /projects/*, $HOME/.t3/worktrees/*, or paths inside the
// session's own non-sensitive baseDir (ev.Cwd), rejecting /, $HOME, arbitrary
// $HOME/* subdirs (e.g. ~/Library), hidden dotfiles, sensitive dirs, relative
// paths with empty baseDir, glob-obfuscated segments, and symlink/file:// escapes.
func isSafeFullAccessPath(raw, baseDir, home string) bool {
	normRaw, ok := normalizePermissionPathCandidate(raw)
	if !ok {
		return false
	}
	baseRaw, ok := stripSingleTrailingGlob(normRaw)
	if !ok || hasGlobMeta(baseRaw) {
		return false
	}
	// Never resolve relative paths against wp's own process cwd when ev.Cwd is empty (Audit 7144.25).
	if strings.TrimSpace(baseDir) == "" && !strings.HasPrefix(baseRaw, "/") {
		return false
	}
	if isSensitivePath(filepath.ToSlash(filepath.Clean(filepath.FromSlash(baseRaw)))) {
		return false
	}
	p, ok := resolvePathForSafetyInDir(baseRaw, baseDir)
	if !ok || p == "" || hasGlobMeta(p) || isSensitivePath(p) {
		return false
	}
	if home != "" && (p == home || strings.HasPrefix(p, home+"/")) {
		if p == home {
			return false
		}
		if strings.HasPrefix(p, home+"/.t3/worktrees/") {
			return true
		}
		// Allow paths strictly within the session's own non-sensitive cwd (Audit 7144.10/26).
		if strings.TrimSpace(baseDir) != "" {
			if rb, ok := resolvePathForSafety(baseDir); ok && rb != "" && rb != home && !isSensitivePath(rb) {
				if p == rb || strings.HasPrefix(p, rb+"/") {
					return true
				}
			}
		}
		return false
	}
	return strings.HasPrefix(p, "/tmp/") || p == "/tmp" || strings.HasPrefix(p, "/projects/")
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[]")
}

// stripSingleTrailingGlob trims whitespace and removes at most one trailing
// "/*" directory wildcard emitted by OpenCode external_directory permissions.
func stripSingleTrailingGlob(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	slash := filepath.ToSlash(trimmed)
	if strings.HasSuffix(slash, "/*") {
		slash = strings.TrimSuffix(slash, "/*")
		if slash == "" {
			return "/", true
		}
	}
	return slash, true
}

// isSafeT3CodeToolCall inspects T3 Code's generic `tool_call` wrapper so
// destructive/gated inner tools (e.g. pull_request_merge, device_exec,
// t3_mcp_server_delete, nested tool_call) fail closed to "ask" (Audit 7144.5).
func isSafeT3CodeToolCall(ev harness.Event, home string) bool {
	inner := ""
	for _, rawJSON := range []json.RawMessage{ev.ToolInput, ev.RawToolInput} {
		if len(rawJSON) == 0 {
			continue
		}
		var obj map[string]any
		if json.Unmarshal(rawJSON, &obj) != nil {
			return false
		}
		for _, k := range []string{"name", "tool"} {
			if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
				inner = strings.ToLower(strings.TrimSpace(s))
				break
			}
		}
		if inner != "" {
			break
		}
	}
	if inner == "" || inner == "tool_call" {
		return false
	}
	if !isKnownT3CodeOrchestrationSuffix(inner) {
		if suf, ok := stripT3CodeServerPrefix(inner); !ok || suf == "tool_call" || !isKnownT3CodeOrchestrationSuffix(suf) {
			return false
		}
	}
	return !hasUnsafeToolInputPaths(ev, false, home)
}

// isKnownT3CodeOrchestrationAction enforces a CLOSED allowlist of known safe,
// non-destructive T3 Code built-in MCP tools (no open prefix wildcards so
// destructive/config-mutating tools like t3_mcp_server_delete,
// t3_environment_unlink, pull_request_merge, or device_exec always fail safe
// to "ask"; Audit 7123.3, 7144.5).
func isKnownT3CodeOrchestrationAction(act string) bool {
	suffix, ok := stripT3CodeServerPrefix(act)
	if !ok || suffix == "" {
		return false
	}
	return isKnownT3CodeOrchestrationSuffix(suffix)
}

func isKnownT3CodeOrchestrationSuffix(suffix string) bool {
	switch suffix {
	case "delegate_task", "task_status", "task_cancel", "orchestrator_capabilities",
		"tool_search", "create_threads",
		"t3_thread_read", "t3_thread_list", "t3_thread_launch", "t3_thread_send",
		"t3_thread_wait", "t3_thread_interrupt", "t3_thread_organize", "t3_thread_handoff",
		"t3_project_list", "t3_project_read",
		"t3_worktree_status", "t3_worktree_handoff",
		"t3_environment_links", "t3_mcp_servers_read", "t3_workflow_stop",
		"read_issue", "link_issue", "unlink_issue", "search_issues", "list_issues",
		"list_thread_issues", "list_thread_pull_requests", "list_pull_requests", "get_pull_request",
		"link_pull_request", "link_pull_requests",
		"unlink_pull_request", "unlink_pull_requests",
		"watch_pull_request", "unwatch_pull_request",
		"pull_request_read", "pull_request_list", "pull_request_status",
		"pull_request_diff", "pull_request_checks", "pull_request_comments", "pull_request_reviews",
		"ci_logs", "ci_status", "ci_rerun",
		"list_scheduled_tasks",
		"html_preview", "html_render",
		"preview_status", "preview_open", "preview_snapshot", "preview_screenshot", "preview_console":
		return true
	}
	return false
}

// stripT3CodeServerPrefix strips T3 Code's MCP server name prefixes, including
// per-session instance-hashed names emitted by OpenCode v2 such as
// "t3-code-e165b71e062ac931_read_issue" or "mcp__t3-code-abc123__delegate_task".
func stripT3CodeServerPrefix(act string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(act))
	if strings.HasPrefix(s, "mcp__") {
		s = strings.TrimPrefix(s, "mcp__")
	} else if strings.HasPrefix(s, "mcp_") {
		s = strings.TrimPrefix(s, "mcp_")
	}
	if !strings.HasPrefix(s, "t3-code") {
		return "", false
	}
	rest := strings.TrimPrefix(s, "t3-code")
	if rest == "" {
		return "", false
	}
	// Optional instance hash: "-<hex>" followed by separator ("__", "_", ":", "-").
	if strings.HasPrefix(rest, "-") {
		afterDash := rest[1:]
		hexEnd := 0
		for hexEnd < len(afterDash) {
			ch := afterDash[hexEnd]
			if (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') {
				hexEnd++
			} else {
				break
			}
		}
		if hexEnd >= 6 && hexEnd < len(afterDash) {
			sep := afterDash[hexEnd]
			if sep == '_' || sep == ':' || sep == '-' {
				rest = afterDash[hexEnd:]
			}
		}
	}
	switch {
	case strings.HasPrefix(rest, "__"):
		return strings.TrimPrefix(rest, "__"), true
	case strings.HasPrefix(rest, "_"), strings.HasPrefix(rest, ":"), strings.HasPrefix(rest, "-"):
		return rest[1:], true
	default:
		return "", false
	}
}

func resolvePathForSafety(raw string) (string, bool) {
	return resolvePathForSafetyInDir(raw, "")
}

// resolvePathForSafetyInDir resolves symlinks component-by-component using
// os.Lstat and os.Readlink, anchoring relative paths to baseDir (ev.Cwd) so
// relative symlinks are never evaluated against wp's own process CWD. Dangling
// symlinks expand to their real target path, and unreadable targets or symlink
// loops fail closed (ok == false).
func resolvePathForSafetyInDir(raw, baseDir string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	const maxSymlinkHops = 40
	slash := filepath.ToSlash(trimmed)
	if !strings.HasPrefix(slash, "/") {
		if b := strings.TrimSpace(baseDir); b != "" {
			cleanBase := filepath.ToSlash(filepath.Clean(b))
			if cleanBase == "/" {
				slash = "/" + slash
			} else if trimmedBase := strings.TrimRight(cleanBase, "/"); trimmedBase != "" {
				slash = trimmedBase + "/" + slash
			}
		}
	}
	var cur string
	var parts []string
	if strings.HasPrefix(slash, "/") {
		cur = "/"
		parts = splitNonEmptySlash(slash[1:])
	} else {
		cur = "."
		parts = splitNonEmptySlash(slash)
	}
	hops := 0
	nonDir := false
	for len(parts) > 0 {
		seg := parts[0]
		parts = parts[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			nonDir = false
			switch {
			case cur == "/":
				// stay at root
			case cur == "." || cur == ".." || strings.HasPrefix(cur, "../"):
				if cur == "." {
					cur = ".."
				} else {
					cur = cur + "/.."
				}
			default:
				cur = filepath.ToSlash(filepath.Dir(filepath.FromSlash(cur)))
			}
			continue
		}
		var next string
		switch cur {
		case "/":
			next = "/" + seg
		case ".":
			next = seg
		default:
			next = cur + "/" + seg
		}
		if nonDir {
			cur = next
			continue
		}
		fi, err := os.Lstat(filepath.FromSlash(next))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// Non-existent path component: cannot be a symlink, advance and
				// keep walking remaining parts so dangling targets preserve full path.
				cur = next
				nonDir = true
				continue
			}
			// EACCES, EPERM, ELOOP, ENAMETOOLONG, etc. — fail closed.
			return "", false
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return "", false
			}
			target, rerr := os.Readlink(filepath.FromSlash(next))
			if rerr != nil {
				return "", false
			}
			tSlash := filepath.ToSlash(target)
			var tParts []string
			if strings.HasPrefix(tSlash, "/") {
				cur = "/"
				tParts = splitNonEmptySlash(tSlash[1:])
			} else {
				tParts = splitNonEmptySlash(tSlash)
			}
			parts = append(tParts, parts...)
			continue
		}
		cur = next
		if !fi.IsDir() {
			nonDir = true
		}
	}
	return filepath.ToSlash(filepath.Clean(filepath.FromSlash(cur))), true
}

func splitNonEmptySlash(s string) []string {
	var out []string
	for _, p := range strings.Split(s, "/") {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func isSensitivePath(slashPath string) bool {
	if slashPath == "" {
		return false
	}
	low := strings.ToLower(slashPath)
	if low == "/etc" || strings.HasPrefix(low, "/etc/") ||
		low == "/root" || strings.HasPrefix(low, "/root/") ||
		low == "/proc" || strings.HasPrefix(low, "/proc/") ||
		strings.HasPrefix(low, "/var/run/secrets") ||
		strings.Contains(low, "/.local/share/opencode") {
		return true
	}
	for _, seg := range strings.Split(low, "/") {
		switch seg {
		case "..", ".ssh", ".gnupg", ".aws", ".kube", ".config", ".docker", ".gemini", ".claude", ".netrc", ".npmrc", ".git-credentials", "library", "keychains":
			return true
		}
		if seg == ".env" || strings.HasPrefix(seg, ".env.") {
			return true
		}
	}
	return false
}

// hasUnsafeToolInputPaths reports whether ev.Cwd is sensitive or any extracted
// ToolInput / RawToolInput (or optional resource) path lies outside the safe
// full-access directory roots (Audit 7144.21).
func hasUnsafeToolInputPaths(ev harness.Event, includeResources bool, home string) bool {
	if cwd := strings.TrimSpace(ev.Cwd); cwd != "" {
		if isSensitivePath(filepath.ToSlash(filepath.Clean(cwd))) {
			return true
		}
		if resolvedCwd, ok := resolvePathForSafety(cwd); !ok || isSensitivePath(resolvedCwd) {
			return true
		}
	}
	candidates, ok := collectToolInputPathCandidates(ev)
	if !ok {
		return true
	}
	if includeResources {
		candidates = append(candidates, ev.PermissionResources...)
	}
	for _, raw := range candidates {
		if !isSafeFullAccessPath(raw, ev.Cwd, home) {
			return true
		}
	}
	return false
}

// collectToolInputPathCandidates recursively extracts filesystem paths and
// file:// URIs from nested ToolInput / RawToolInput payloads (e.g. LSP
// {"textDocument":{"uri":"file:///etc/passwd"}}, fileUri, rootUri, paths).
// Returns ok=false on malformed JSON or excessively deep nesting so callers
// fail closed (Audit 7132.2).
func collectToolInputPathCandidates(ev harness.Event) ([]string, bool) {
	var out []string
	for _, rawJSON := range []json.RawMessage{ev.ToolInput, ev.RawToolInput} {
		if len(rawJSON) == 0 {
			continue
		}
		var v any
		if json.Unmarshal(rawJSON, &v) != nil {
			return nil, false
		}
		if !extractPathValues(v, "", 0, &out) {
			return nil, false
		}
	}
	return out, true
}

func isPathLikeInputKey(k string) bool {
	switch strings.ToLower(k) {
	case "path", "paths", "file_path", "filepath", "file", "files",
		"dir", "dirs", "directory", "directories", "root", "cwd", "target",
		"uri", "uris", "fileuri", "file_uri", "documenturi", "document_uri",
		"rooturi", "root_uri", "workspaceuri", "workspace_uri":
		return true
	}
	return false
}

func extractPathValues(v any, key string, depth int, out *[]string) bool {
	if depth > 8 {
		return false
	}
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return true
		}
		if isPathLikeInputKey(key) || strings.HasPrefix(strings.ToLower(s), "file:") {
			*out = append(*out, s)
		}
	case []any:
		for _, elem := range x {
			if !extractPathValues(elem, key, depth+1, out) {
				return false
			}
		}
	case map[string]any:
		for k, val := range x {
			if !extractPathValues(val, k, depth+1, out) {
				return false
			}
		}
	}
	return true
}

// normalizePermissionPathCandidate unwraps file:// URIs (e.g. LSP tool_input
// {"uri":"file:///etc/passwd"}) without double-unescaping u.Path (url.Parse
// already percent-decodes u.Path; Audit 7123.6). Malformed or remote file://
// URIs fail closed (ok == false).
func normalizePermissionPathCandidate(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", true
	}
	if !strings.HasPrefix(strings.ToLower(trimmed), "file:") {
		return trimmed, true
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", false
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return "", false
	}
	if u.Path == "" {
		return "", false
	}
	return u.Path, true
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
