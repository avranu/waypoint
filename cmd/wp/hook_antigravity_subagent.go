package main

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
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

// detachWPFn starts a detached wp subprocess (swapped in tests to verify
// non-blocking Stop hook behavior without spawning a real binary).
var detachWPFn = detachWP

// concreteSubagentModel returns m normalized when it names a concrete model,
// and "" for placeholders ("auto", "inherit", "<synthetic>", empty).
func concreteSubagentModel(m string) string {
	m = cleanModel(m)
	if m == "" || strings.EqualFold(m, "auto") || strings.EqualFold(m, "inherit") || strings.HasPrefix(m, "<") {
		return ""
	}
	return m
}

// resolveAntigravitySubagentModel resolves the concrete model for an
// Antigravity subagent: preferring the subagent's own observed model (from its
// transcript or hook payload), then an explicit non-inherit launch model, then
// the inherited parent model (captured at PreToolUse or read from the parent's
// transcript). Returns "" when unknown; never returns "inherit" or "auto".
func resolveAntigravitySubagentModel(inModel, launchModel, parentModel, parentSession string) string {
	if m := concreteSubagentModel(inModel); m != "" {
		return m
	}
	if m := concreteSubagentModel(launchModel); m != "" {
		return m
	}
	if m := concreteSubagentModel(parentModel); m != "" {
		return m
	}
	if parentSession != "" {
		if m, _ := harnessSessionModel("antigravity", parentSession, ""); m != "" {
			return concreteSubagentModel(m)
		}
	}
	return ""
}

// isKnownAntigravitySubagent reports whether an incoming SessionStart payload
// already identifies a subagent conversation (bound launch, matching subagent
// prompt, or parent_conversation_id recorded in conversation_summaries.db).
func (c *cli) isKnownAntigravitySubagent(in hookEventInput) bool {
	if c.subagentOf(in.SessionID) != nil {
		return true
	}
	if pHash := promptDigest(in.Prompt); pHash != "" && c.isSubagentPrompt(pHash) {
		return true
	}
	return antigravityParentOf(in.SessionID, in.TranscriptPath) != ""
}

// subagentStarted reports the synthetic SubagentStart of the Antigravity
// subagent conversation in (its first PreInvocation) to the parent session and
// returns the agent instructions the server answered with ("" when none).
func subagentStarted(c *cli, in hookEventInput, l *subagentLaunch, noPrompts bool) string {
	model := resolveAntigravitySubagentModel(in.Model, l.Model, l.ParentModel, l.Parent)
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

// antigravitySubagentStopPayload is the stdin JSON passed to the detached
// `wp hook antigravity-subagent-stop` helper so Antigravity's synchronous Stop
// hook exits immediately without waiting on HTTP or transcript I/O.
type antigravitySubagentStopPayload struct {
	Parent         string `json:"parent"`
	Cwd            string `json:"cwd,omitempty"`
	AgentID        string `json:"agent_id"`
	AgentType      string `json:"agent_type,omitempty"`
	TranscriptPath string `json:"transcript_path,omitempty"`
	Model          string `json:"model,omitempty"`
	SubagentDesc   string `json:"subagent_desc,omitempty"`
	SubagentPrompt string `json:"subagent_prompt,omitempty"`
	SubagentModel  string `json:"subagent_model,omitempty"`
	ParentModel    string `json:"parent_model,omitempty"`
	IsReview       bool   `json:"is_review,omitempty"`
	NoPrompts      bool   `json:"no_prompts,omitempty"`
}

func (p antigravitySubagentStopPayload) hookEventInput() hookEventInput {
	return hookEventInput{
		Harness:             "antigravity",
		RawEvent:            harness.EventSubagentStop,
		SessionID:           p.Parent,
		Cwd:                 p.Cwd,
		HookEventName:       harness.EventSubagentStop,
		AgentID:             p.AgentID,
		AgentType:           p.AgentType,
		AgentTranscript:     p.TranscriptPath,
		Model:               p.Model,
		SubagentDesc:        p.SubagentDesc,
		SubagentPrompt:      p.SubagentPrompt,
		SubagentModel:       p.SubagentModel,
		SubagentParentModel: p.ParentModel,
		SubagentIsReview:    p.IsReview,
	}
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
	c.clearPendingSessionStart(in.SessionID)
	c.clearHarnessPrompt(in.SessionID)
	c.clearHarnessContinuation(in.SessionID)
	writeAdapterReply(stdout, adapter, rep)
	if l := c.finishSubagent(in.SessionID); l != nil {
		p := antigravitySubagentStopPayload{
			Parent:         l.Parent,
			Cwd:            in.Cwd,
			AgentID:        in.SessionID,
			AgentType:      l.Type,
			TranscriptPath: in.TranscriptPath,
			Model:          in.Model,
			SubagentDesc:   l.Description,
			SubagentPrompt: l.Prompt,
			SubagentModel:  l.Model,
			ParentModel:    l.ParentModel,
			IsReview:       l.IsReview,
			NoPrompts:      noPrompts || l.NoPrompts,
		}
		// Update local live-agent tracking immediately so wp agents wait does
		// not see a stale subagent while the detached helper sends to the server.
		c.trackAgentsLocally(p.hookEventInput())
		if c.server() != "" && c.token() != "" {
			if !c.detachAntigravitySubagentStop(p) {
				reportAntigravitySubagentStop(c, p)
			}
		}
	}
	c.detachUsageSync(in.SessionID, in.TranscriptPath)
}

// detachAntigravitySubagentStop spawns a detached `wp hook antigravity-subagent-stop`
// process so Antigravity's synchronous Stop hook never blocks on HTTP or full
// transcript parsing. Returns false when detaching is unavailable (e.g. test
// binaries), in which case the caller falls back to reporting in-process.
func (c *cli) detachAntigravitySubagentStop(p antigravitySubagentStopPayload) bool {
	payload, err := json.Marshal(p)
	if err != nil {
		return false
	}
	var env []string
	if c.agent != "" {
		env = append(env, "WAYPOINT_AGENT="+c.agent)
	}
	return detachWPFn(payload, env, "hook", "antigravity-subagent-stop")
}

// hookAntigravitySubagentStop is the detached `wp hook antigravity-subagent-stop`
// entry point: it decodes one antigravitySubagentStopPayload from stdin and
// posts the synthetic SubagentStop event to the server.
func hookAntigravitySubagentStop(c *cli, stdin io.Reader) {
	var p antigravitySubagentStopPayload
	if err := json.NewDecoder(io.LimitReader(stdin, 4<<20)).Decode(&p); err != nil {
		return
	}
	if p.Parent == "" || p.AgentID == "" {
		return
	}
	if c.agent == "" {
		if _, set := c.explicitAgent(); !set {
			if a := harness.ByName("antigravity"); a != nil {
				c.agent = a.AgentIdentity()
			}
		}
	}
	reportAntigravitySubagentStop(c, p)
}

func reportAntigravitySubagentStop(c *cli, p antigravitySubagentStopPayload) {
	_, post := evalHookEvent(c, p.hookEventInput(), p.NoPrompts)
	runPostWrite(post)
}

// antigravityFullTranscriptPath maps compact transcript.jsonl to its sibling
// transcript_full.jsonl when present so review reports and send_message
// handbacks are read untruncated (the inverse of canonicalAntigravityUsagePath).
func antigravityFullTranscriptPath(p string) string {
	if filepath.Base(p) == "transcript.jsonl" {
		full := filepath.Join(filepath.Dir(p), "transcript_full.jsonl")
		if fi, err := os.Lstat(full); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
			return full
		}
	}
	return p
}

// antigravityOwnReview is ownReview for an Antigravity subagent: what it was
// started as is in the launch (in.Subagent*), what it answered and ran on is
// in its full transcript (preferring a final send_message handback over final
// PLANNER_RESPONSE content).
func antigravityOwnReview(in hookEventInput, ev *sessionEvent, noPrompts bool) {
	kind := firstNonEmpty(in.AgentType)
	if !in.SubagentIsReview && kind != "adversarial-review" && !ownReviewDescribed.MatchString(in.SubagentDesc) {
		return
	}
	tp := in.AgentTranscript
	if tp == "" && in.AgentID != "" {
		tp = antigravityTranscriptOfSession(in.AgentID)
	}
	var t subagentRead
	if tp != "" {
		t = readAntigravitySubagent(tp, in.SessionID)
	}
	report := firstNonEmpty(t.handback, t.lastText)
	if report == "" {
		return
	}
	ev.AgentType = kind
	ev.AgentModel = resolveAntigravitySubagentModel(firstNonEmpty(t.model, in.Model), in.SubagentModel, in.SubagentParentModel, in.SessionID)
	ev.AgentReport = truncateUTF8(report, ownReviewReportBytes)
	if !noPrompts {
		ev.AgentDescription = in.SubagentDesc
		ev.AgentPrompt = truncateUTF8(in.SubagentPrompt, ownReviewPromptBytes)
	}
}

// readAntigravitySubagent reads an Antigravity subagent's transcript (preferring
// sibling transcript_full.jsonl over compact transcript.jsonl): the model that
// ran it, its final send_message handback to parentID, and its last
// PLANNER_RESPONSE content text.
func readAntigravitySubagent(path, parentID string) subagentRead {
	var out subagentRead
	if !filepath.IsAbs(path) {
		return out
	}
	path = antigravityFullTranscriptPath(path)
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return out
	}
	f, err := os.Open(path) // #nosec G304 -- validated regular file path of this subagent's transcript
	if err != nil {
		return out
	}
	defer func() { _ = f.Close() }()
	// transcript_full.jsonl stores native JSON strings in tool_calls[].args;
	// only compact transcript.jsonl wraps string args in an extra JSON string.
	compactQuoted := filepath.Base(path) != "transcript_full.jsonl"
	handbackFresh := false
	rd := bufio.NewReader(f)
	for {
		raw, rerr := rd.ReadBytes('\n')
		if len(bytes.TrimSpace(raw)) > 0 && isAntigravityTranscriptLine(raw) {
			var l struct {
				Type      string `json:"type"`
				Model     string `json:"model"`
				Content   string `json:"content"`
				ToolCalls []struct {
					Name string         `json:"name"`
					Args map[string]any `json:"args"`
				} `json:"tool_calls"`
			}
			if json.Unmarshal(raw, &l) == nil && l.Type == "PLANNER_RESPONSE" {
				if m := concreteSubagentModel(l.Model); m != "" {
					out.model = pickWeakerModel(out.model, m)
				}
				if text := strings.TrimSpace(l.Content); text != "" {
					out.lastText = text
				}
				if len(l.ToolCalls) > 0 {
					sentToParent := false
					for _, tc := range l.ToolCalls {
						if tc.Name != "send_message" {
							continue
						}
						msg := strings.TrimSpace(agyToolArg(tc.Args, compactQuoted, "Message", "message"))
						if msg == "" {
							continue
						}
						recip := strings.TrimSpace(agyToolArg(tc.Args, compactQuoted, "Recipient", "recipient"))
						if parentID != "" && recip != "" && harness.SanitizeSessionID(recip) != parentID && !strings.EqualFold(recip, "parent") {
							continue
						}
						out.handback = msg
						sentToParent = true
					}
					if sentToParent {
						handbackFresh = true
					} else {
						// Further tool work happened after an earlier send_message
						// (e.g., an early status update); prefer later final content
						// unless another send_message hands back the final report.
						handbackFresh = false
					}
				}
			}
		}
		if rerr != nil {
			if !handbackFresh && out.lastText != "" {
				out.handback = ""
			}
			return out
		}
	}
}

// agyToolArg extracts the first non-empty string argument among keys from an
// Antigravity transcript tool_calls[].args map, unquoting compact
// transcript.jsonl's JSON-quoted string args only when compactQuoted is true.
func agyToolArg(args map[string]any, compactQuoted bool, keys ...string) string {
	for _, k := range keys {
		if compactQuoted {
			if s := unquoteAgyArg(args[k]); s != "" {
				return s
			}
		} else if s, ok := args[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// antigravityParentOf is the conversation that started conversation id as its
// subagent, from Antigravity's conversation_summaries.db; "" for a main
// conversation or when the DB has no row for id.
func antigravityParentOf(id, transcriptPath string) string {
	if id == "" || !reSafeID.MatchString(id) {
		return ""
	}
	// When transcriptPath names a brain root, check only that instance's DB
	// instead of probing every Antigravity installation on the host.
	if transcriptPath != "" {
		if brainDir, _, ok := antigravityConvOfPath(transcriptPath); ok {
			return loadAntigravityParentID(filepath.Clean(brainDir), id)
		}
	}
	home, _ := harnessHomeFn()
	if home == "" {
		return ""
	}
	for _, brainDir := range antigravityBrainRoots(home) {
		if p := loadAntigravityParentID(brainDir, id); p != "" {
			return p
		}
	}
	return ""
}

// loadAntigravityParentID queries conversation_summaries.db beside brainDir
// for the parent_conversation_id of a single conversation id.
func loadAntigravityParentID(brainDir, id string) string {
	dbPath := filepath.Join(filepath.Dir(brainDir), "conversation_summaries.db")
	fi, err := os.Lstat(dbPath)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return ""
	}
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(filepath.ToSlash(dbPath))
	dsn := "file:" + esc + "?mode=ro&_pragma=busy_timeout(200)&_pragma=query_only(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return ""
	}
	defer func() { _ = db.Close() }()
	var parent string
	if err := db.QueryRow(`SELECT coalesce(parent_conversation_id,'') FROM conversation_summaries WHERE conversation_id = ? LIMIT 1`, id).Scan(&parent); err != nil {
		return ""
	}
	return strings.TrimSpace(parent)
}
