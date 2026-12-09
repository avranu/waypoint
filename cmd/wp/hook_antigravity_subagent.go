package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// Antigravity has no SubagentStart or SubagentStop hook, so wp makes them from
// what it does see (WP-2282): PreToolUse(invoke_subagent) records each launch
// (noteSubagentLaunches), the subagent conversation's first PreInvocation
// binds to it and reports a SubagentStart on the parent session, and that
// conversation's last Stop reports a SubagentStop on the parent. The server
// then treats the subagent as it does one of Claude Code's: it delivers the
// agent instructions (ADR146), puts the start and stop on the timeline and
// keeps an adversarial review's report as the session's own review.

// subagentStarted reports the synthetic SubagentStart of the Antigravity
// subagent conversation in (its first PreInvocation) to the parent session and
// returns the agent instructions the server answered with ("" when none).
func subagentStarted(c *cli, in hookEventInput, l *subagentLaunch, noPrompts bool) string {
	model := in.Model
	if model == "" && !strings.EqualFold(strings.TrimSpace(l.Model), "auto") {
		model = strings.TrimSpace(l.Model)
	}
	rep, _ := evalHookEvent(c, hookEventInput{
		Harness:       in.Harness,
		RawEvent:      harness.EventSubagentStart,
		SessionID:     l.Parent,
		Cwd:           in.Cwd,
		HookEventName: harness.EventSubagentStart,
		AgentID:       in.SessionID,
		AgentType:     l.Type,
		Model:         model,
	}, noPrompts)
	return rep.Context
}

// subagentStopped answers the Stop of an Antigravity subagent conversation
// and reports its synthetic SubagentStop to the parent session. The Stop is
// the subagent's, not a session's: it is no turn end for wp (no idle state,
// continuation, quota stop or task usage on the subagent's own id, which would
// also pause the parent's task clock), only a SubagentStop, once. A Stop that
// leaves background work running is not the end.
func subagentStopped(c *cli, adapter harness.Adapter, in hookEventInput, ev harness.Event, stdout io.Writer, noPrompts bool) {
	rep := harness.Reply{Event: harness.EventStop, RawEvent: in.RawEvent}
	if ev.FullyIdle != nil && !*ev.FullyIdle {
		writeAdapterReply(stdout, adapter, rep)
		return
	}
	c.clearHarnessPrompt(in.SessionID)
	c.clearHarnessContinuation(in.SessionID)
	writeAdapterReply(stdout, adapter, rep)
	if l := c.finishSubagent(in.SessionID); l != nil {
		_, post := evalHookEvent(c, hookEventInput{
			Harness:         in.Harness,
			RawEvent:        harness.EventSubagentStop,
			SessionID:       l.Parent,
			Cwd:             in.Cwd,
			HookEventName:   harness.EventSubagentStop,
			AgentID:         in.SessionID,
			AgentType:       l.Type,
			AgentTranscript: in.TranscriptPath,
			LastMessage:     in.LastMessage,
			Model:           in.Model,
			SubagentDesc:    l.Description,
			SubagentPrompt:  l.Prompt,
			SubagentModel:   l.Model,
		}, noPrompts || l.NoPrompts)
		runPostWrite(post)
	}
	c.detachUsageSync(in.SessionID, in.TranscriptPath)
}

// antigravityOwnReview is ownReview for an Antigravity subagent: what it was
// started as is in the launch (in.Subagent*), what it answered and ran on is
// in its transcript.
func antigravityOwnReview(in hookEventInput, ev *sessionEvent, noPrompts bool) {
	kind := firstNonEmpty(in.AgentType)
	if kind != "adversarial-review" && !ownReviewDescribed.MatchString(in.SubagentDesc) {
		return
	}
	var t subagentRead
	if in.AgentTranscript != "" {
		t = readAntigravitySubagent(in.AgentTranscript)
	}
	report := firstNonEmpty(t.lastText, in.LastMessage)
	if report == "" {
		return
	}
	ev.AgentType = kind
	ev.AgentModel = firstNonEmpty(t.model, in.Model, in.SubagentModel)
	ev.AgentReport = truncateUTF8(report, ownReviewReportBytes)
	if !noPrompts {
		ev.AgentDescription = in.SubagentDesc
		ev.AgentPrompt = truncateUTF8(in.SubagentPrompt, ownReviewPromptBytes)
	}
}

// readAntigravitySubagent reads an Antigravity subagent's transcript: the
// model that ran it and its last text, the last PLANNER_RESPONSE step that
// has any.
func readAntigravitySubagent(path string) subagentRead {
	var out subagentRead
	f, err := os.Open(path) // #nosec G304 -- Antigravity's transcript of this session's subagent
	if err != nil {
		return out
	}
	defer func() { _ = f.Close() }()
	rd := bufio.NewReader(f)
	for {
		raw, rerr := rd.ReadBytes('\n')
		if len(bytes.TrimSpace(raw)) > 0 && isAntigravityTranscriptLine(raw) {
			var l struct {
				Type     string          `json:"type"`
				Model    string          `json:"model"`
				Content  json.RawMessage `json:"content"`
				Text     json.RawMessage `json:"text"`
				Response json.RawMessage `json:"response"`
				Message  json.RawMessage `json:"message"`
			}
			if json.Unmarshal(raw, &l) == nil && l.Type == "PLANNER_RESPONSE" {
				if l.Model != "" {
					out.model = l.Model
				}
				for _, m := range []json.RawMessage{l.Content, l.Text, l.Response, l.Message} {
					if t := strings.TrimSpace(agyText(m)); t != "" {
						out.lastText = t
						break
					}
				}
			}
		}
		if rerr != nil {
			return out
		}
	}
}

// agyText is the text of a transcript field: a string, or the text of an
// object ({"text": ...}, {"content": ...}) or of the parts of an array.
func agyText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Text    json.RawMessage `json:"text"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &obj) == nil && (len(obj.Text) > 0 || len(obj.Content) > 0) {
		return firstNonEmpty(agyText(obj.Text), agyText(obj.Content))
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) == nil {
		var b []string
		for _, p := range parts {
			if t := strings.TrimSpace(agyText(p)); t != "" {
				b = append(b, t)
			}
		}
		return strings.Join(b, "\n")
	}
	return ""
}

// antigravityParentOf is the conversation that started conversation id as its
// subagent, from Antigravity's conversation summaries; "" for a main one or
// when they say nothing.
func antigravityParentOf(id string) string {
	if id == "" || !reSafeID.MatchString(id) {
		return ""
	}
	home, _ := harnessHomeFn()
	if home == "" {
		return ""
	}
	for _, brainDir := range antigravityBrainRoots(home) {
		if m, ok := loadAntigravityConvMeta(brainDir)[id]; ok {
			return m.ParentID
		}
	}
	return ""
}
