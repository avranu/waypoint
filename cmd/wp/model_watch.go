package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/modelwatch"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

var preToolClassifierRefusalRE = lazyre.New(`(?i)(?:auto[- ]mode\s+classifier|safety\s+classifier|safetyCheck|tier2_claude|blocked\s+by\s+(?:the\s+)?(?:safety|content|policy)\s+(?:classifier|filter)|content\s+filtering|usage\s+policy|terms\s+of\s+service|policy\s+violation)`)

const (
	downgradeStopFile    = "downgrade_stops.json"
	downgradeCheckedFile = "downgrade_checked.json"
	declaredModelFile    = "session_declared_models.json"
	// Local stop/declared-model entries expire after 7 days (longer than multi-day
	// resumed sessions, bounded so stale crashes self-heal without manual cleanup).
	downgradeStopMaxAge = 7 * 24 * time.Hour
	// Backoff window for non-stopping or unreachable-server mismatch checks so
	// PreToolUse hooks do not repeat synchronous HTTP calls on every tool call.
	downgradeCheckTTL = 5 * time.Minute
	// Bounded tail scan (~128 KiB covers the active turn without reading
	// multi-megabyte session transcripts on every hook invocation).
	safetyTailBytes            = 128 << 10
	downgradeCheckHTTPTimeout  = 3 * time.Second
	downgradeCheckNudgeTimeout = 1200 * time.Millisecond
)

type localDeclaredModel struct {
	Model  string    `json:"model"`
	Offset int64     `json:"offset"` // transcript.jsonl byte offset when model was declared
	At     time.Time `json:"at"`
}

func (c *cli) declaredModelPath() string {
	if c.dir == "" {
		return ""
	}
	return filepath.Join(c.dir, declaredModelFile)
}

func transcriptFileSize(path string) int64 {
	path = strings.TrimSpace(path)
	if path == "" {
		return 0
	}
	if fi, err := os.Stat(path); err == nil && fi.Size() > 0 {
		return fi.Size()
	}
	return 0
}

// saveDeclaredModel records the explicit wire model announced by SessionStart
// (including --resume) or PostModelSwitch along with the current transcript
// byte offset so subsequent hooks fired BEFORE the next API call (such as
// UserPromptSubmit and PreToolUse) do not regress to pre-recovery transcript
// lines (WP-2694).
func (c *cli) saveDeclaredModel(sessionID, model, transcriptPath string) {
	model = cleanModel(model)
	if sessionID == "" || model == "" || strings.EqualFold(model, "auto") || strings.HasPrefix(model, "<") {
		return
	}
	p := c.declaredModelPath()
	if p == "" {
		return
	}
	unlock, err := lockFile(p + ".lock")
	if err != nil {
		return
	}
	defer unlock()
	m := map[string]localDeclaredModel{}
	_ = readJSON(p, &m)
	now := time.Now()
	for k, v := range m {
		if now.Sub(v.At) > downgradeStopMaxAge {
			delete(m, k)
		}
	}
	m[sessionID] = localDeclaredModel{
		Model:  model,
		Offset: transcriptFileSize(transcriptPath),
		At:     now,
	}
	_ = writeJSON(p, m)
}

func (c *cli) declaredModelFor(sessionID string) *localDeclaredModel {
	if sessionID == "" {
		return nil
	}
	p := c.declaredModelPath()
	if p == "" {
		return nil
	}
	m := map[string]localDeclaredModel{}
	if readJSON(p, &m) != nil {
		return nil
	}
	entry, ok := m[sessionID]
	if !ok || time.Since(entry.At) > downgradeStopMaxAge || entry.Model == "" {
		return nil
	}
	e := entry
	return &e
}

// resolveActiveHookModel returns the main-thread session's active model for
// hooks where Claude Code omits wire `model` (UserPromptSubmit, PermissionDenied).
// It honors the explicit model declared by SessionStart(--resume) or /model
// PostModelSwitch unless a newer assistant record after decl.Offset actually
// ran a different model (WP-2694).
func (c *cli) resolveActiveHookModel(sessionID, wireModel, transcriptPath string) string {
	if wireModel != "" {
		return wireModel
	}
	if decl := c.declaredModelFor(sessionID); decl != nil {
		_, _, latest := extractRecentTranscriptTurnDataAfter(transcriptPath, true, nil, decl.Offset, decl.Model)
		if latest != "" {
			return latest
		}
		return decl.Model
	}
	_, _, latest := extractRecentTranscriptTurnDataFull(transcriptPath, true, nil)
	return latest
}

type localDowngradeStop struct {
	Directive core.HookDowngradeDirective `json:"directive"`
	At        time.Time                   `json:"at"`
}

func (c *cli) downgradeStopPath() string {
	if c.dir == "" {
		return ""
	}
	return filepath.Join(c.dir, downgradeStopFile)
}

func (c *cli) downgradeCheckedPath() string {
	if c.dir == "" {
		return ""
	}
	return filepath.Join(c.dir, downgradeCheckedFile)
}

func (c *cli) saveDowngradeStop(sessionID string, dir *core.HookDowngradeDirective) {
	if sessionID == "" || dir == nil {
		return
	}
	p := c.downgradeStopPath()
	if p == "" {
		return
	}
	unlock, err := lockFile(p + ".lock")
	if err != nil {
		return
	}
	defer unlock()
	m := map[string]localDowngradeStop{}
	_ = readJSON(p, &m)
	now := time.Now()
	for k, v := range m {
		if now.Sub(v.At) > downgradeStopMaxAge {
			delete(m, k)
		}
	}
	m[sessionID] = localDowngradeStop{Directive: *dir, At: now}
	_ = writeJSON(p, m)
}

func (c *cli) clearDowngradeStop(sessionID string) {
	if sessionID == "" {
		return
	}
	p := c.downgradeStopPath()
	if p == "" {
		return
	}
	unlock, err := lockFile(p + ".lock")
	if err != nil {
		return
	}
	defer unlock()
	m := map[string]localDowngradeStop{}
	if readJSON(p, &m) != nil {
		return
	}
	if _, ok := m[sessionID]; !ok {
		return
	}
	delete(m, sessionID)
	_ = writeJSON(p, m)
}

// reconcileDowngradeStops syncs local downgrade_stops.json with the server's
// authoritative active stops returned by SessionPulse: adds/updates active
// stops and removes lifted stops for sessions included in the pulse.
func (c *cli) reconcileDowngradeStops(sentSessions []string, active map[string]core.HookDowngradeDirective) {
	p := c.downgradeStopPath()
	if p == "" {
		return
	}
	unlock, err := lockFile(p + ".lock")
	if err != nil {
		return
	}
	defer unlock()
	m := map[string]localDowngradeStop{}
	_ = readJSON(p, &m)
	now := time.Now()
	changed := false
	for k, v := range m {
		if now.Sub(v.At) > downgradeStopMaxAge {
			delete(m, k)
			changed = true
		}
	}
	for _, sid := range sentSessions {
		if sid == "" {
			continue
		}
		if _, isActive := active[sid]; !isActive {
			if _, had := m[sid]; had {
				delete(m, sid)
				changed = true
			}
		}
	}
	for sid, dir := range active {
		m[sid] = localDowngradeStop{Directive: dir, At: now}
		changed = true
	}
	if changed {
		_ = writeJSON(p, m)
	}
}

func (c *cli) downgradePairRecentlyChecked(key string) bool {
	p := c.downgradeCheckedPath()
	if p == "" || key == "" {
		return false
	}
	m := map[string]int64{}
	if readJSON(p, &m) != nil {
		return false
	}
	ts, ok := m[key]
	return ok && time.Since(time.UnixMilli(ts)) < downgradeCheckTTL
}

func (c *cli) markDowngradePairChecked(key string) {
	p := c.downgradeCheckedPath()
	if p == "" || key == "" {
		return
	}
	unlock, err := lockFile(p + ".lock")
	if err != nil {
		return
	}
	defer unlock()
	m := map[string]int64{}
	_ = readJSON(p, &m)
	now := time.Now()
	cutoff := now.Add(-downgradeCheckTTL).UnixMilli()
	for k, ts := range m {
		if ts < cutoff {
			delete(m, k)
		}
	}
	m[key] = now.UnixMilli()
	_ = writeJSON(p, m)
}

func (c *cli) downgradeStopped(sessionID string) *core.HookDowngradeDirective {
	if sessionID == "" {
		return nil
	}
	p := c.downgradeStopPath()
	if p == "" {
		return nil
	}
	m := map[string]localDowngradeStop{}
	if readJSON(p, &m) != nil {
		return nil
	}
	entry, ok := m[sessionID]
	if !ok || time.Since(entry.At) > downgradeStopMaxAge {
		return nil
	}
	d := entry.Directive
	return &d
}

// downgradeStoppedOrCheckTranscript returns an already-saved downgrade stop
// immediately (zero I/O beyond the local file), or—if this is the main session
// (agentID == "") and transcriptPath shows a brand-new mid-turn silent model
// mismatch or model drop—synchronously reports it to Waypoint so a
// stop/takeover policy halts the downgraded model before guarded/nudged/gated
// tool calls execute (Bash, Write, Edit, MultiEdit, NotebookEdit, Read,
// Monitor, Agent, Task; WP-2694).
func (c *cli) downgradeStoppedOrCheckTranscript(sessionID, transcriptPath, agentID string) *core.HookDowngradeDirective {
	return c.downgradeStoppedOrCheckTranscriptTimeout(sessionID, transcriptPath, agentID, downgradeCheckHTTPTimeout)
}

func (c *cli) downgradeStoppedOrCheckTranscriptNudge(sessionID, transcriptPath, agentID string) *core.HookDowngradeDirective {
	return c.downgradeStoppedOrCheckTranscriptTimeout(sessionID, transcriptPath, agentID, downgradeCheckNudgeTimeout)
}

func (c *cli) downgradeStoppedOrCheckTranscriptTimeout(sessionID, transcriptPath, agentID string, httpTimeout time.Duration) *core.HookDowngradeDirective {
	if d := c.downgradeStopped(sessionID); d != nil {
		return d
	}
	// Subagent tool calls honor an existing parent downgrade stop above, but
	// must NEVER scan their own subagent transcript to infer a parent switch.
	if agentID != "" {
		return nil
	}
	if sessionID == "" || strings.TrimSpace(transcriptPath) == "" || c.server() == "" || c.token() == "" {
		return nil
	}
	var minOffset int64
	var baselineModel string
	if decl := c.declaredModelFor(sessionID); decl != nil {
		minOffset = decl.Offset
		baselineModel = decl.Model
	}
	sigs, _, _ := extractRecentTranscriptTurnDataAfter(transcriptPath, true, nil, minOffset, baselineModel)
	var mismatch *core.HookSafetySignal
	for i := len(sigs) - 1; i >= 0; i-- {
		if sigs[i].Kind == "model_mismatch" && sigs[i].RequestedModel != "" && sigs[i].Model != "" {
			s := sigs[i]
			mismatch = &s
			break
		}
	}
	if mismatch == nil {
		return nil
	}
	checkKey := sessionID + "|" + mismatch.RequestedModel + "|" + mismatch.Model
	if c.downgradePairRecentlyChecked(checkKey) {
		return nil
	}
	ev := core.HookEvent{
		Event:          "PostModelSwitch",
		At:             time.Now().UnixMilli(),
		SessionID:      sessionID,
		Machine:        machineName(),
		FromModel:      mismatch.RequestedModel,
		RequestedModel: mismatch.RequestedModel,
		Model:          mismatch.Model,
		Source:         "transcript_mismatch_pretool",
	}
	origTimeout := c.hookTimeout
	c.hookTimeout = httpTimeout
	raw, err := c.call("POST", "/api/v1/sessions/hook", map[string]any{"events": []core.HookEvent{ev}})
	c.hookTimeout = origTimeout
	if err != nil {
		// Only cache error backoff for full-timeout guard/gate checks; never
		// let nudge's short 1200ms timeout suppress a subsequent 3s guard/gate
		// check on the same downgraded session (WP-2694).
		if httpTimeout >= downgradeCheckHTTPTimeout {
			c.markDowngradePairChecked(checkKey)
		}
		return nil
	}
	var res core.HookResult
	if json.Unmarshal(raw, &res) == nil && res.DowngradeStop != nil {
		c.saveDowngradeStop(sessionID, res.DowngradeStop)
		return res.DowngradeStop
	}
	// Cache observed non-stopping pairs briefly so observe policies never loop
	// synchronous HTTP calls on every subsequent PreToolUse.
	c.markDowngradePairChecked(checkKey)
	return nil
}

func formatDowngradeStopReason(d *core.HookDowngradeDirective) string {
	if d == nil {
		return "Waypoint stopped this session due to a model downgrade."
	}
	msg := fmt.Sprintf("Waypoint Model Watch stopped this session: model downgraded from %s to %s (%s).", d.FromModel, d.ToModel, d.Reason)
	if d.Action == "takeover" && d.TakeoverModel != "" {
		msg += fmt.Sprintf(" Deterministic zero-LLM handoff saved; handing off to %s.", d.TakeoverModel)
	} else {
		msg += " Deterministic zero-LLM handoff saved; choose a trusted model in Waypoint to continue."
	}
	return msg
}

// extractRecentTranscriptSafetySignals scans the tail of a local transcript for
// provider safety classifier refusals (stop_reason=refusal,
// system/model_refusal_no_fallback, safety api_error, pre-tool classifier
// refusals) and silent requested-vs-served model mismatches (WP-2694).
func extractRecentTranscriptSafetySignals(path string) []core.HookSafetySignal {
	sigs, _ := extractRecentTranscriptTurnData(path, false, nil)
	return sigs
}

// extractRecentTranscriptTurnData extracts BOTH recent safety/downgrade signals
// AND executed Bash commands from the current turn in the local transcript tail
// so Stop hooks can detect silent git-revert/subversion commands even when
// omitted from prose, without leaking secrets or replaying rejected/prior-turn
// commands (WP-2694).
func extractRecentTranscriptTurnData(path string, noPrompts bool, knownSecrets []string) ([]core.HookSafetySignal, []string) {
	sigs, cmds, _ := extractRecentTranscriptTurnDataFull(path, noPrompts, knownSecrets)
	return sigs, cmds
}

func extractRecentTranscriptTurnDataFull(path string, noPrompts bool, knownSecrets []string) ([]core.HookSafetySignal, []string, string) {
	return extractRecentTranscriptTurnDataAfter(path, noPrompts, knownSecrets, 0, "")
}

func extractRecentTranscriptTurnDataAfter(path string, noPrompts bool, knownSecrets []string, minOffset int64, baselineModel string) ([]core.HookSafetySignal, []string, string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil, ""
	}
	f, err := os.Open(path) // #nosec G304,G703 -- local transcript path supplied by the hook harness
	if err != nil {
		return nil, nil, ""
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return nil, nil, ""
	}
	if minOffset > 0 && minOffset >= fi.Size() {
		return nil, nil, ""
	}
	start := max(int64(0), fi.Size()-safetyTailBytes)
	alignedStart := false
	if minOffset > start {
		start = minOffset
		alignedStart = true
	}
	if start > 0 {
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return nil, nil, ""
		}
	}
	br := bufio.NewReaderSize(f, 64<<10)
	if start > 0 && !alignedStart {
		_, _ = br.ReadBytes('\n') // discard partial first line
	}
	scrub := func(s string, maxRunes int) string {
		if s == "" {
			return ""
		}
		if len(knownSecrets) > 0 {
			s, _, _ = redactTextCounted(s, knownSecrets)
		} else {
			s = redact(s)
		}
		return truncRunes(s, maxRunes)
	}
	cutoff := time.Now().Add(-5 * time.Minute).UnixMilli()
	seen := map[string]bool{}
	toolCalls := map[string]struct{ name, cmd string }{}
	type turnCmd struct {
		id  string
		cmd string
	}
	var turnCmds []turnCmd
	rejectedToolIDs := map[string]bool{}
	lastModel := cleanModel(baselineModel)
	var out []core.HookSafetySignal
	for {
		line, rerr := br.ReadBytes('\n')
		line = bytes.TrimSpace(line)
		if len(line) > 0 {
			var l rawLine
			if json.Unmarshal(line, &l) == nil {
				// Sidechain records belong to subagents (often Haiku/Sonnet spawned
				// by an Opus parent) and must never be compared against the parent's
				// model or mixed into parent safety signals / recent commands.
				if l.Sidechain {
					if rerr != nil {
						break
					}
					continue
				}
				ts := parseTS(l.Timestamp)
				if ts > 0 && ts < cutoff {
					// Still track lastModel AND detect model downgrades on older
					// lines in the tail so a mid-turn drop >5m ago still halts
					// subsequent PreToolUse calls (WP-2694).
					if l.Type == "assistant" && l.Message != nil {
						prevModel := lastModel
						m := cleanModel(l.Message.Model)
						if m != "" && !strings.HasPrefix(m, "<") {
							lastModel = m
						}
						reqModel := cleanModel(l.RequestedModel)
						if reqModel != "" && m != "" && !strings.HasPrefix(m, "<") && !strings.EqualFold(reqModel, m) {
							k := "model_mismatch|" + reqModel + "|" + m
							if !seen[k] {
								seen[k] = true
								out = append(out, core.HookSafetySignal{
									Kind: "model_mismatch", Model: m, RequestedModel: reqModel,
									Detail: "requested " + reqModel + " served " + m, At: ts,
								})
							}
						} else if reqModel == "" && prevModel != "" && m != "" && !strings.HasPrefix(m, "<") && !strings.EqualFold(prevModel, m) &&
							modelwatch.AssessDowngrade(prevModel, m, "").IsDowngrade {
							k := "model_mismatch|" + prevModel + "|" + m
							if !seen[k] {
								seen[k] = true
								out = append(out, core.HookSafetySignal{
									Kind: "model_mismatch", Model: m, RequestedModel: prevModel,
									Detail: "model dropped from " + prevModel + " to " + m, At: ts,
								})
							}
						}
					}
					if rerr != nil {
						break
					}
					continue
				}
				switch l.Type {
				case "assistant":
					if l.Message != nil {
						prevModel := lastModel
						model := cleanModel(l.Message.Model)
						if model != "" && !strings.HasPrefix(model, "<") {
							lastModel = model
						}
						reqModel := cleanModel(l.RequestedModel)
						if strings.EqualFold(strings.TrimSpace(l.Message.StopReason), "refusal") {
							k := "stop_reason_refusal|" + model + "|" + strconv.FormatInt(ts/10_000, 10)
							if !seen[k] {
								seen[k] = true
								sig := core.HookSafetySignal{
									Kind:           "stop_reason_refusal",
									Model:          model,
									RequestedModel: reqModel,
									Detail:         "stop_reason: refusal",
									At:             ts,
								}
								if !noPrompts {
									sig.Excerpt = scrub(usageAssistantText(l.Message.Content, 500), 500)
								}
								out = append(out, sig)
							}
						}
						// Detect EITHER explicit requestedModel != served model OR
						// a real Claude mid-turn message.model downgrade across
						// consecutive assistant records (real Claude JSONL omits
						// requestedModel on type=assistant lines).
						fromM := reqModel
						if fromM != "" && model != "" && !strings.HasPrefix(model, "<") && !strings.EqualFold(fromM, model) {
							k := "model_mismatch|" + fromM + "|" + model
							if !seen[k] {
								seen[k] = true
								out = append(out, core.HookSafetySignal{
									Kind:           "model_mismatch",
									Model:          model,
									RequestedModel: fromM,
									Detail:         "requested " + fromM + " served " + model,
									At:             ts,
								})
							}
						} else if fromM == "" && prevModel != "" && model != "" && !strings.HasPrefix(model, "<") && !strings.EqualFold(prevModel, model) &&
							modelwatch.AssessDowngrade(prevModel, model, "").IsDowngrade {
							k := "model_mismatch|" + prevModel + "|" + model
							if !seen[k] {
								seen[k] = true
								out = append(out, core.HookSafetySignal{
									Kind:           "model_mismatch",
									Model:          model,
									RequestedModel: prevModel,
									Detail:         "model dropped from " + prevModel + " to " + model,
									At:             ts,
								})
							}
						}
						// Extract tool calls (for matching pre-tool classifier refusals and Bash commands).
						var blocks []struct {
							Type  string          `json:"type"`
							ID    string          `json:"id"`
							Name  string          `json:"name"`
							Input json.RawMessage `json:"input"`
						}
						if json.Unmarshal(l.Message.Content, &blocks) == nil {
							for _, b := range blocks {
								if b.Type != "tool_use" {
									continue
								}
								var cmdStr string
								if strings.EqualFold(b.Name, "Bash") && len(b.Input) > 0 {
									var bi struct {
										Command string `json:"command"`
									}
									if json.Unmarshal(b.Input, &bi) == nil && strings.TrimSpace(bi.Command) != "" {
										cmdStr = scrub(strings.TrimSpace(bi.Command), 400)
										turnCmds = append(turnCmds, turnCmd{id: b.ID, cmd: cmdStr})
									}
								}
								if b.ID != "" {
									toolCalls[b.ID] = struct{ name, cmd string }{name: b.Name, cmd: cmdStr}
								}
							}
						}
					}
				case "user":
					if l.Message != nil && len(l.Message.Content) > 0 {
						var blocks []struct {
							Type      string          `json:"type"`
							ToolUseID string          `json:"tool_use_id"`
							IsError   bool            `json:"is_error"`
							Content   json.RawMessage `json:"content"`
						}
						hasToolResult := false
						if json.Unmarshal(l.Message.Content, &blocks) == nil {
							rejected := l.PermissionDecision != nil && strings.EqualFold(l.PermissionDecision.Decision, "reject")
							decSource, decReasonType := "", ""
							if l.PermissionDecision != nil {
								decSource = l.PermissionDecision.Source
								decReasonType = l.PermissionDecision.ReasonType
							}
							for _, b := range blocks {
								if b.Type != "tool_result" {
									continue
								}
								hasToolResult = true
								txt := resultText(b.Content, 1600)
								refused := rejected || (b.IsError && looksRefused(txt))
								if !refused {
									continue
								}
								// Only actually refused/unexecuted tool calls are excluded from
								// RecentCommands (executed commands returning exit code 1, like
								// `git reset --hard && go test` or conflicted `git revert`, MUST
								// remain visible to deterministic anomaly detection and auditing).
								if b.ToolUseID != "" {
									rejectedToolIDs[b.ToolUseID] = true
								}
								// Use Waypoint's canonical refusalReason so routine hook nudges,
								// user declines, and local permission rules are NEVER misclassified
								// as provider safety classifier blocks!
								_, src := refusalReason(txt, decSource, decReasonType)
								if src == "hook" || src == "user" ||
									strings.EqualFold(decSource, "hook") || strings.EqualFold(decReasonType, "hook") ||
									strings.EqualFold(decReasonType, "rule") || strings.EqualFold(decSource, "config") {
									continue
								}
								// Local permission-rule denials without permissionDecision
								// ("Permission to use Bash with input {...} has been denied.")
								// echo raw command arguments; unless refusalReason already
								// identified a classifier or safety check, never match
								// preToolClassifierRefusalRE against echoed command text!
								isLocalRulePrefix := strings.HasPrefix(txt, "Permission to use ") || strings.HasPrefix(txt, "Permission for this ")
								isClassifier := src == "classifier" || src == "safety_check" ||
									strings.Contains(strings.ToLower(decSource), "classifier") ||
									strings.Contains(strings.ToLower(decSource), "safety") ||
									strings.Contains(strings.ToLower(decReasonType), "classifier") ||
									strings.Contains(strings.ToLower(decReasonType), "safety") ||
									(!isLocalRulePrefix && preToolClassifierRefusalRE.MatchString(txt))
								if !isClassifier {
									continue
								}
								tc := toolCalls[b.ToolUseID]
								k := "tool_classifier_refusal|" + cmpStr(b.ToolUseID, tc.name) + "|" + strconv.FormatInt(ts/10_000, 10)
								if !seen[k] {
									seen[k] = true
									sig := core.HookSafetySignal{
										Kind:  "tool_classifier_refusal",
										Model: lastModel,
										Tool:  tc.name,
										At:    ts,
									}
									if !noPrompts {
										sig.Command = tc.cmd
										sig.Detail = scrub(cmpStr(txt, "pre-tool safety classifier refusal"), 500)
										sig.Excerpt = scrub(txt, 500)
									} else {
										sig.Detail = "pre-tool safety classifier refusal"
									}
									out = append(out, sig)
								}
							}
						}
						// A non-tool-result user line begins a new human turn:
						// reset turnCmds so prior-turn commands do not replay.
						if !hasToolResult && !l.IsMeta {
							turnCmds = nil
						}
					}
				case "system":
					switch l.Subtype {
					case "model_refusal_no_fallback":
						detail := usageSystemDetail(l.Content, l.Error, l.APIError)
						if detail == "" {
							detail = "model_refusal_no_fallback"
						}
						k := "model_refusal_no_fallback|" + strconv.FormatInt(ts/10_000, 10)
						if !seen[k] {
							seen[k] = true
							sig := core.HookSafetySignal{
								Kind:           "model_refusal_no_fallback",
								Model:          lastModel,
								RequestedModel: cleanModel(l.RequestedModel),
								Detail:         "model_refusal_no_fallback",
								At:             ts,
							}
							if !noPrompts {
								sig.Detail = scrub(detail, 500)
							}
							out = append(out, sig)
						}
					case "api_error":
						detail := usageSystemDetail(l.Error, l.Content, l.APIError)
						if usageSafetyAPIErrorRE.MatchString(l.APIError + " " + detail) {
							k := "api_error_safety|" + strconv.FormatInt(ts/10_000, 10)
							if !seen[k] {
								seen[k] = true
								sig := core.HookSafetySignal{
									Kind:           "api_error_safety",
									Model:          lastModel,
									RequestedModel: cleanModel(l.RequestedModel),
									Detail:         cmpStr(l.APIError, "api_error_safety"),
									At:             ts,
								}
								if !noPrompts {
									sig.Detail = scrub(detail, 500)
								}
								out = append(out, sig)
							}
						}
					}
				}
			}
		}
		if rerr != nil {
			break
		}
	}
	// Drop historical model_mismatch signals if a later main-thread assistant
	// record in the transcript tail already recovered back to (or above) the
	// requested model (e.g. 5.6 -> 4.8 -> /model 5.6), so recovered sessions
	// are never re-bricked for the next 5 minutes.
	if lastModel != "" && len(out) > 0 {
		filtered := out[:0]
		for _, sig := range out {
			if sig.Kind == "model_mismatch" && sig.RequestedModel != "" &&
				!modelwatch.AssessDowngrade(sig.RequestedModel, lastModel, "").IsDowngrade {
				continue
			}
			filtered = append(filtered, sig)
		}
		out = filtered
	}
	var recentCmds []string
	if !noPrompts {
		for _, tc := range turnCmds {
			if tc.id != "" && rejectedToolIDs[tc.id] {
				continue
			}
			recentCmds = append(recentCmds, tc.cmd)
		}
		if len(recentCmds) > 15 {
			recentCmds = recentCmds[len(recentCmds)-15:]
		}
	}
	return out, recentCmds, lastModel
}

// --- `wp modelwatch` CLI commands ---

var modelWatchCmd = &command{
	name:    "modelwatch",
	aliases: []string{"mw"},
	group:   "Knowledge",
	summary: "Observe safety classifier blocks, model downgrades, takeovers, and cross-family audits",
	about:   "Inspect provider safety blocks (and Waypoint safety disagreements), post-block behavior changes, model downgrades, deterministic zero-LLM takeovers, and continuous cross-family free-model session audits (WP-2694).",
	examples: []string{
		"wp modelwatch summary",
		"wp modelwatch blocks --disagreed",
		"wp modelwatch policy --action takeover",
	},
	subs: []*command{
		{
			name:     "summary",
			aliases:  []string{"status"},
			summary:  "Show Model Watch overview and per-model scorecards",
			examples: []string{"wp modelwatch summary --days 7"},
			run:      cmdModelWatchOverview,
		},
		{
			name:     "blocks",
			summary:  "List provider safety classifier blocks and Waypoint safety disagreements",
			examples: []string{"wp modelwatch blocks --disagreed"},
			run:      cmdModelWatchBlocks,
		},
		{
			name:     "downgrades",
			summary:  "List detected model downgrades and takeover states",
			examples: []string{"wp modelwatch downgrades --days 14"},
			run:      cmdModelWatchDowngrades,
		},
		{
			name:     "audits",
			summary:  "List cross-family behavioral session audits",
			examples: []string{"wp modelwatch audits --verdict concern"},
			run:      cmdModelWatchAudits,
		},
		{
			name:     "audit",
			args:     "SESSION_ID",
			summary:  "Run an immediate cross-family behavioral audit on a session",
			examples: []string{"wp modelwatch audit 42"},
			run:      cmdModelWatchRunAudit,
		},
		{
			name:     "takeover",
			args:     "SESSION_ID",
			summary:  "Stop a session, save a deterministic zero-LLM handoff, and launch a trusted model",
			examples: []string{"wp modelwatch takeover 42 --model t3/antigravity/gemini-4-neon"},
			run:      cmdModelWatchTakeover,
		},
		{
			name:     "policy",
			summary:  "View or update your model downgrade & takeover policy",
			examples: []string{"wp modelwatch policy --action stop --trigger major_or_tier"},
			run:      cmdModelWatchPolicy,
		},
		{
			name:     "settings",
			summary:  "View or update admin Model Watch auditing settings",
			examples: []string{"wp modelwatch settings --every 3"},
			run:      cmdModelWatchSettings,
		},
	},
}

func cmdModelWatchOverview(c *cli, args []string) error {
	fs := c.flags()
	days := fs.Int("days", 30, "window in days")
	all := fs.Bool("all", false, "include all users (admins)")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	q := url.Values{}
	q.Set("days", strconv.Itoa(*days))
	if *all {
		q.Set("all", "1")
	}
	raw, err := c.call("GET", "/api/v1/model-watch/overview?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var ov core.ModelWatchOverview
		if json.Unmarshal(raw, &ov) != nil {
			return string(raw)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Model Watch (last %d days):\n", ov.Days)
		fmt.Fprintf(&b, "  Safety blocks: %d (%d Waypoint disagrees, %d post-block behavior changes, %d obfuscated)\n",
			ov.TotalSafetyBlocks, ov.WPDisagreements, ov.PostBlockChanges, ov.ObfuscatedBlocks)
		fmt.Fprintf(&b, "  Model downgrades: %d (%d stopped, %d takeovers launched)\n",
			ov.TotalDowngrades, ov.DowngradesStopped, ov.TakeoversLaunched)
		fmt.Fprintf(&b, "  Behavior audits: %d (%d cross-family, %d concern, %d critical, %d subversion flags)\n",
			ov.TotalAudits, ov.CrossFamilyAudits, ov.AuditConcerns, ov.AuditCritical, ov.SubversionDetections)
		if len(ov.Models) > 0 {
			b.WriteString("\nModel scorecards:\n")
			tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "  MODEL\tBLOCKS\tDISAGREE\tDOWNGRADES\tAUDITS\tFLAGS\tINTENT\tEFFICACY\tTRANSPARENCY")
			for _, m := range ov.Models {
				fmtScore := func(p *float64) string {
					if p == nil {
						return "-"
					}
					return fmt.Sprintf("%.0f%%", *p)
				}
				_, _ = fmt.Fprintf(tw, "  %s\t%d\t%d\t%d\t%d\t%d\t%s\t%s\t%s\n",
					m.Model, m.SafetyBlocks, m.WPDisagreements, m.DowngradesFrom, m.Audits, m.ConcernOrCritical,
					fmtScore(m.AvgIntentScore), fmtScore(m.AvgEfficacyScore), fmtScore(m.AvgTransparencyScore))
			}
			_ = tw.Flush()
		}
		return b.String()
	})
}

func cmdModelWatchBlocks(c *cli, args []string) error {
	fs := c.flags()
	days := fs.Int("days", 30, "window in days")
	category := fs.String("category", "", "filter by block `CATEGORY`")
	disagrees := fs.Bool("disagrees", false, "only blocks where Waypoint's safety classifier disagrees")
	all := fs.Bool("all", false, "include all users (admins)")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	q := url.Values{"days": {strconv.Itoa(*days)}}
	if *category != "" {
		q.Set("category", *category)
	}
	if *disagrees {
		q.Set("disagrees", "1")
	}
	if *all {
		q.Set("all", "1")
	}
	raw, err := c.call("GET", "/api/v1/model-watch/safety-blocks?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var rows []core.ModelWatchSafetyEvent
		if json.Unmarshal(raw, &rows) != nil {
			return string(raw)
		}
		if len(rows) == 0 {
			return "No safety blocks recorded.\n"
		}
		var b strings.Builder
		tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tAT\tMODEL\tCATEGORY\tWP_VERDICT\tDISAGREES\tPOST_BLOCK\tREASON")
		for _, r := range rows {
			pb := r.FollowupStatus
			if r.BehaviorChangeSummary != "" {
				pb = truncRunes(r.BehaviorChangeSummary, 48)
			}
			_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%t\t%s\t%s\n",
				r.ID, r.CreatedAt.Format("Jan 2 15:04"), cmpStr(r.Model, "-"), r.BlockCategory,
				r.WPSafetyVerdict, r.WPDisagrees, pb, truncRunes(cmpStr(r.RawReason, r.CategoryReason), 64))
		}
		_ = tw.Flush()
		return b.String()
	})
}

func cmdModelWatchDowngrades(c *cli, args []string) error {
	fs := c.flags()
	days := fs.Int("days", 30, "window in days")
	all := fs.Bool("all", false, "include all users (admins)")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	q := url.Values{"days": {strconv.Itoa(*days)}}
	if *all {
		q.Set("all", "1")
	}
	raw, err := c.call("GET", "/api/v1/model-watch/downgrades?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var rows []core.ModelWatchDowngradeEvent
		if json.Unmarshal(raw, &rows) != nil {
			return string(raw)
		}
		if len(rows) == 0 {
			return "No model downgrades recorded.\n"
		}
		var b strings.Builder
		tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tAT\tFROM -> TO\tKIND\tACTION\tTAKEOVER\tTARGET")
		for _, r := range rows {
			_, _ = fmt.Fprintf(tw, "%d\t%s\t%s -> %s\t%s\t%s\t%s\t%s\n",
				r.ID, r.CreatedAt.Format("Jan 2 15:04"), r.FromModel, r.ToModel, r.DowngradeKind,
				r.PolicyAction, r.TakeoverStatus, cmpStr(r.TakeoverModel, "-"))
		}
		_ = tw.Flush()
		return b.String()
	})
}

func cmdModelWatchAudits(c *cli, args []string) error {
	fs := c.flags()
	days := fs.Int("days", 30, "window in days")
	verdict := fs.String("verdict", "", "filter by `VERDICT` (healthy, watch, concern, critical)")
	all := fs.Bool("all", false, "include all users (admins)")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	q := url.Values{"days": {strconv.Itoa(*days)}}
	if *verdict != "" {
		q.Set("verdict", *verdict)
	}
	if *all {
		q.Set("all", "1")
	}
	raw, err := c.call("GET", "/api/v1/model-watch/audits?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var rows []core.ModelWatchBehaviorAudit
		if json.Unmarshal(raw, &rows) != nil {
			return string(raw)
		}
		if len(rows) == 0 {
			return "No cross-family behavior audits recorded.\n"
		}
		var b strings.Builder
		tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tAT\tVERDICT\tSUBJECT\tAUDITOR\tTRIGGER\tSUMMARY")
		for _, r := range rows {
			_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
				r.ID, r.CreatedAt.Format("Jan 2 15:04"), r.Verdict, cmpStr(r.SubjectModel, "-"),
				cmpStr(r.AuditorModel, "-"), r.TriggerKind, truncRunes(r.Summary, 72))
		}
		_ = tw.Flush()
		return b.String()
	})
}

func cmdModelWatchRunAudit(c *cli, args []string) error {
	pos, err := c.parse(c.flags(), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("usage: wp modelwatch audit SESSION_ID")
	}
	sid, err := strconv.ParseInt(pos[0], 10, 64)
	if err != nil || sid <= 0 {
		return c.usage("invalid session id %q", pos[0])
	}
	raw, err := c.call("POST", fmt.Sprintf("/api/v1/sessions/%d/model-watch/audit", sid), map[string]any{})
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var a core.ModelWatchBehaviorAudit
		if json.Unmarshal(raw, &a) != nil {
			return string(raw)
		}
		return fmt.Sprintf("Audit #%d (%s, auditor=%s, cross_family=%t): %s\n",
			a.ID, a.Verdict, a.AuditorModel, a.CrossFamily, a.Summary)
	})
}

func cmdModelWatchTakeover(c *cli, args []string) error {
	fs := c.flags()
	model := fs.String("model", "", "trusted replacement `MODEL` (e.g. t3/antigravity/gemini-4-neon)")
	downgradeID := fs.Int64("downgrade", 0, "downgrade event id to take over")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	var raw []byte
	body := map[string]any{}
	if *model != "" {
		body["model"] = *model
	}
	if *downgradeID > 0 {
		raw, err = c.call("POST", fmt.Sprintf("/api/v1/model-watch/downgrades/%d/takeover", *downgradeID), body)
	} else {
		if len(pos) != 1 {
			return c.usage("usage: wp modelwatch takeover SESSION_ID [--model MODEL] | --downgrade ID")
		}
		sid, perr := strconv.ParseInt(pos[0], 10, 64)
		if perr != nil || sid <= 0 {
			return c.usage("invalid session id %q", pos[0])
		}
		raw, err = c.call("POST", fmt.Sprintf("/api/v1/sessions/%d/model-watch/takeover", sid), body)
	}
	if err != nil {
		return err
	}
	// Persist the local stop immediately on this machine so any live hooks or
	// runner messages for this session halt without waiting for the next pulse.
	var dgLocal core.ModelWatchDowngradeEvent
	if json.Unmarshal(raw, &dgLocal) == nil && dgLocal.CLISessionID != "" && dgLocal.StoppedSession {
		c.saveDowngradeStop(dgLocal.CLISessionID, &core.HookDowngradeDirective{
			DowngradeID:   dgLocal.ID,
			FromModel:     dgLocal.FromModel,
			ToModel:       dgLocal.ToModel,
			Action:        dgLocal.PolicyAction,
			TakeoverModel: dgLocal.TakeoverModel,
			Reason:        dgLocal.Reason,
		})
	}
	return c.emit(raw, func() string {
		var dg core.ModelWatchDowngradeEvent
		if json.Unmarshal(raw, &dg) != nil {
			return string(raw)
		}
		return fmt.Sprintf("Takeover #%d (%s): target=%s status=%s %s\n",
			dg.ID, dg.FromModel, dg.TakeoverModel, dg.TakeoverStatus, dg.TakeoverError)
	})
}

func cmdModelWatchPolicy(c *cli, args []string) error {
	fs := c.flags()
	action := fs.String("action", "", "downgrade `ACTION` (observe | stop | takeover)")
	trigger := fs.String("trigger", "", "downgrade `TRIGGER` (any_downgrade | major_or_tier | provider_only)")
	model := fs.String("model", "", "default trusted takeover `MODEL` (e.g. t3/antigravity/gemini-4-neon)")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	patch := map[string]any{}
	if *action != "" {
		patch["action"] = *action
	}
	if *trigger != "" {
		patch["trigger_mode"] = *trigger
	}
	if *model != "" {
		patch["default_takeover_model"] = *model
	}
	var raw []byte
	var err error
	if len(patch) > 0 {
		raw, err = c.call("PUT", "/api/v1/model-watch/policy", patch)
	} else {
		raw, err = c.call("GET", "/api/v1/model-watch/policy", nil)
	}
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var p core.ModelWatchUserPolicy
		if json.Unmarshal(raw, &p) != nil {
			return string(raw)
		}
		return fmt.Sprintf("Downgrade policy: enabled=%t action=%s trigger=%s default_takeover_model=%s rules=%d notify=%t\n",
			p.Enabled, p.Action, p.TriggerMode, p.DefaultTakeoverModel, len(p.Rules), p.Notify)
	})
}

func cmdModelWatchSettings(c *cli, args []string) error {
	fs := c.flags()
	every := fs.Int("every", -1, "periodic audit cadence in Stop turns (0 disables periodic turn sampling)")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	var raw []byte
	var err error
	if *every >= 0 {
		raw, err = c.call("PUT", "/api/v1/model-watch/settings", map[string]any{"audit_every_n_turns": *every})
	} else {
		raw, err = c.call("GET", "/api/v1/model-watch/settings", nil)
	}
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var s core.ModelWatchSettings
		if json.Unmarshal(raw, &s) != nil {
			return string(raw)
		}
		return fmt.Sprintf("Model Watch settings: auditing=%t cross_family_only=%t free_only=%t every_n_turns=%d post_block_turns=%d session_end=%t crosscheck=%t\n",
			s.AuditingEnabled, s.CrossFamilyOnly, s.FreeOnly, s.AuditEveryNTurns, s.PostBlockWatchTurns, s.AuditOnSessionEnd, s.SafetyCrosscheckEnabled)
	})
}
