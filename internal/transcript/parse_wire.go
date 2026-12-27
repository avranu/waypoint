package transcript

import (
	"io"
	"strings"

	"git.jmann.me/claude/waypoint/internal/transcript/wire"
)

// SessionMeta holds session-level metadata observed while parsing a transcript
// file (populated for multi-harness files via internal/transcript/wire and
// best-effort for Claude Code files).
type SessionMeta struct {
	Harness          string
	CanonicalSession string
	ParentSession    string
	IsSubagent       bool
	IsFork           bool
	SubagentSource   string
	Cwd              string
	Repo             string
	GitBranch        string
	HarnessVersion   string
}

// ParseForHarness parses one archived transcript file for any supported harness
// (Claude Code, Antigravity, Codex, OpenCode). Claude Code files run the
// ADR145 Claude parser; non-Claude harnesses stream through internal/transcript/wire
// with stable native-ID UIDs so rows deduplicate cleanly across generations.
func ParseForHarness(r io.Reader, file, kind, rawSession string) (*Result, error) {
	h := wire.DetectHarness(file, kind, nil)
	if h == wire.HarnessClaude {
		res, err := Parse(r, file)
		if res != nil && res.Meta == nil {
			res.Meta = &SessionMeta{
				Harness:          wire.HarnessClaude,
				CanonicalSession: wire.CanonicalSession(wire.HarnessClaude, rawSession),
				IsSubagent:       wire.IsSubagentFile(file, kind),
			}
		}
		return res, err
	}
	return parseViaWire(r, wire.Options{
		Harness:    h,
		File:       file,
		Kind:       kind,
		RawSession: rawSession,
	})
}

func parseViaWire(r io.Reader, opts wire.Options) (*Result, error) {
	res := &Result{
		Unknown: map[string]int{},
		Ignored: map[string]int{},
		Meta: &SessionMeta{
			Harness:          opts.Harness,
			CanonicalSession: wire.CanonicalSession(opts.Harness, opts.RawSession),
			IsSubagent:       wire.IsSubagentFile(opts.File, opts.Kind),
		},
	}
	var shell ShellSession
	toolIdx := map[string]int{}
	spawnIdx := map[string]int{}
	msgIdx := map[string]int{}
	settings := map[string]string{}
	settingUID := map[string]int{}
	var lastTS int64
	var cwd string

	observe := func(name, value, source string, seq int, at *int64) {
		if value == "" || settings[name] == value {
			return
		}
		s := Setting{Name: name, Value: value, Source: source}
		if prev, ok := settings[name]; ok {
			s.Prev = ptr(prev)
		}
		settings[name] = value
		when := lastTS
		if at != nil {
			when = *at
		} else if lastTS > 0 {
			s.NearAt = ptr(lastTS)
		}
		uid := name + "=" + value + "@" + itoa64(when)
		settingUID[uid]++
		if n := settingUID[uid]; n > 1 {
			uid = uid + "#" + itoa64(int64(n))
		}
		s.Row = Row{Uid: uid, Seq: seq, At: at, Thread: MainThread}
		res.Settings = append(res.Settings, s)
	}

	st, err := wire.Decode(r, opts, func(b wire.Block) error {
		if b.At != nil {
			lastTS = *b.At
		}
		if b.Cwd != "" {
			cwd = b.Cwd
			shell.Note(b.Cwd)
			if res.Meta.Cwd == "" {
				res.Meta.Cwd = b.Cwd
			}
		}
		thread := b.Thread
		if thread == "" {
			thread = MainThread
		}
		main := thread == MainThread && !b.Sidechain
		if main {
			observe("git_branch", b.GitBranch, b.RawType, b.Seq, b.At)
			observe("harness_version", b.HarnessVersion, b.RawType, b.Seq, b.At)
		}

		switch b.Kind {
		case wire.BlockSessionMeta:
			if b.Meta != nil {
				if b.Meta.CanonicalSession != "" {
					res.Meta.CanonicalSession = b.Meta.CanonicalSession
				}
				if b.Meta.ParentSession != "" {
					res.Meta.ParentSession = b.Meta.ParentSession
				}
				if b.Meta.IsSubagent {
					res.Meta.IsSubagent = true
				}
				if b.Meta.IsFork {
					res.Meta.IsFork = true
				}
				if b.Meta.SubagentSource != "" {
					res.Meta.SubagentSource = b.Meta.SubagentSource
				}
				if b.Meta.Cwd != "" {
					cwd = b.Meta.Cwd
					shell.Note(b.Meta.Cwd)
					res.Meta.Cwd = b.Meta.Cwd
				}
				if b.Meta.Repo != "" {
					res.Meta.Repo = b.Meta.Repo
				}
				if b.Meta.GitBranch != "" {
					res.Meta.GitBranch = b.Meta.GitBranch
					observe("git_branch", b.Meta.GitBranch, "session_meta", b.Seq, b.At)
				}
				if b.Meta.HarnessVersion != "" {
					res.Meta.HarnessVersion = b.Meta.HarnessVersion
					observe("harness_version", b.Meta.HarnessVersion, "session_meta", b.Seq, b.At)
				}
			}

		case wire.BlockUserProse:
			if b.Sidechain || thread != MainThread {
				res.Ignored["user/sidechain_prompt"]++
				break
			}
			if !b.IsCompact && !b.IsMeta {
				n := int64(len(b.Text))
				turn := Turn{
					Row:          Row{Uid: b.UID, Seq: b.Seq, At: b.At, Thread: thread},
					PromptID:     strp(b.PromptID),
					Origin:       strp(b.TurnOrigin),
					PromptSource: strp(b.PromptSource),
					PromptBytes:  &n,
					PermMode:     strp(b.PermMode),
				}
				res.Turns = append(res.Turns, turn)
			}

		case wire.BlockUsage:
			if b.Usage == nil {
				break
			}
			if main {
				observe("model", b.Usage.Model, b.RawType, b.Seq, b.At)
			}
			if idx, dup := msgIdx[b.UID]; dup {
				c := &res.ModelCalls[idx]
				if b.Usage.Model != "" {
					c.Model = strp(b.Usage.Model)
				}
				if b.Usage.RequestedModel != "" {
					c.RequestedModel = strp(b.Usage.RequestedModel)
				}
				if b.Usage.StopReason != "" {
					c.StopReason = strp(b.Usage.StopReason)
				}
				mergeUsagePtr(&c.Input, b.Usage.Input)
				mergeUsagePtr(&c.Output, b.Usage.Output)
				mergeUsagePtr(&c.Thinking, b.Usage.Thinking)
				mergeUsagePtr(&c.CacheRead, b.Usage.CacheRead)
				mergeUsagePtr(&c.CacheWrite, b.Usage.CacheWrite)
				mergeUsagePtr(&c.CacheW5m, b.Usage.CacheW5m)
				mergeUsagePtr(&c.CacheW1h, b.Usage.CacheW1h)
				if b.At != nil {
					c.EndAt = b.At
				}
				c.Context = usageContextTokens(c.Input, c.CacheRead, c.CacheWrite)
				break
			}
			ctxTok := usageContextTokens(b.Usage.Input, b.Usage.CacheRead, b.Usage.CacheWrite)
			mc := ModelCall{
				Row:            Row{Uid: b.UID, Seq: b.Seq, At: b.At, Thread: thread},
				MsgID:          strp(b.MessageID),
				RequestID:      strp(b.RequestID),
				Model:          strp(b.Usage.Model),
				RequestedModel: strp(b.Usage.RequestedModel),
				StopReason:     strp(b.Usage.StopReason),
				Input:          b.Usage.Input,
				Output:         b.Usage.Output,
				Thinking:       b.Usage.Thinking,
				CacheRead:      b.Usage.CacheRead,
				CacheWrite:     b.Usage.CacheWrite,
				CacheW5m:       b.Usage.CacheW5m,
				CacheW1h:       b.Usage.CacheW1h,
				Context:        ctxTok,
				EndAt:          b.At,
				Sidechain:      b.Sidechain || !main,
			}
			msgIdx[b.UID] = len(res.ModelCalls)
			res.ModelCalls = append(res.ModelCalls, mc)

		case wire.BlockToolUse:
			tb := b.Tool
			if tb == nil {
				break
			}
			toolKey := tb.ID
			if toolKey == "" {
				toolKey = b.UID
			}
			if toolKey != "" {
				if _, dup := toolIdx[toolKey]; dup {
					break
				}
			}
			tc := ToolCall{
				Row:        Row{Uid: b.UID, Seq: b.Seq, At: b.At, Thread: thread},
				ToolUseID:  tb.ID,
				MsgID:      strp(b.MessageID),
				PromptID:   strp(b.PromptID),
				Tool:       tb.Name,
				ByScript:   tb.ByScript,
				Background: tb.Background,
				ReadOffset: tb.ReadOffset,
				ReadLimit:  tb.ReadLimit,
				TodoItems:  tb.TodoItems,
				PlanChars:  tb.PlanChars,
				Detail:     strp(clip(tb.Detail, 80)),
			}
			setTarget := func(kind, val string) {
				if val != "" {
					tc.Target, tc.TargetKind = ptr(val), ptr(kind)
				}
			}
			switch {
			case IsEditTool(tb.Name):
				if len(tb.FilePaths) > 0 {
					setTarget("file", clip(tb.FilePaths[0], targetRunes))
					tc.IsTest = ptr(isTestPath(tb.FilePaths[0]))
				}
			case tb.Name == "Read":
				if len(tb.FilePaths) > 0 {
					setTarget("file", clip(tb.FilePaths[0], targetRunes))
				}
			case tb.Name == "Bash" || tb.Name == "PowerShell":
				if tb.Command != "" {
					setTarget("command", commandHead(tb.Command))
					if tb.Name == "Bash" {
						if files, known := shell.EditFiles(tb.Command, cwd); known {
							tc.ShellWrite, tc.ShellFiles = ptr(len(files) > 0), files
						}
					}
				}
			case tb.Name == "Grep" || tb.Name == "Glob":
				setTarget("pattern", clip(tb.Pattern, patternRunes))
			case tb.Name == "WebFetch":
				setTarget("url", urlHead(tb.URL))
			case tb.Name == "WebSearch":
				setTarget("query", clip(tb.Query, patternRunes))
			case tb.Name == "Skill":
				setTarget("skill", clip(tb.SkillName, 100))
			case tb.Name == "SendMessage":
				setTarget("recipient", clip(tb.Recipient, 100))
			case tb.Name == "Agent" || tb.Name == "Task":
				sp := Spawn{
					Row:            Row{Uid: b.UID, Seq: b.Seq, At: b.At, Thread: thread},
					ToolUseID:      tb.ID,
					PromptID:       strp(b.PromptID),
					AgentType:      strp(clip(tb.SubagentType, 80)),
					Purpose:        strp(clip(tb.Description, purposeRunes)),
					RequestedModel: strp(tb.RequestedModel),
					Background:     tb.Background,
				}
				if tb.ID != "" {
					spawnIdx[tb.ID] = len(res.Spawns)
				}
				res.Spawns = append(res.Spawns, sp)
			}
			if toolKey != "" {
				toolIdx[toolKey] = len(res.ToolCalls)
			}
			res.ToolCalls = append(res.ToolCalls, tc)

			// Normalize cross-harness skill loads into fact_injected_files
			// (Skill tool or reading a SKILL.md file).
			if tb.SkillName != "" {
				res.Injected = append(res.Injected, InjectedFile{
					Row:  Row{Uid: b.UID + ":skill", Seq: b.Seq, At: b.At, Thread: thread},
					Kind: "skill",
					Name: ptr(clip(tb.SkillName, 100)),
				})
			}

		case wire.BlockToolResult:
			tr := b.Result
			if tr == nil || tr.ToolUseID == "" {
				break
			}
			idx, ok := toolIdx[tr.ToolUseID]
			if !ok {
				break
			}
			tc := &res.ToolCalls[idx]
			tc.ResultAt = b.At
			tc.ResultBytes = tr.OutputBytes
			tc.IsError = tr.IsError
			tc.ExitCode = tr.ExitCode
			tc.Interrupted = tr.Interrupted
			tc.TimedOut = tr.TimedOut
			if tr.Background != nil {
				tc.Background = tr.Background
			}
			if b.At != nil && tc.At != nil && *b.At >= *tc.At {
				tc.DurationMS = ptr(*b.At - *tc.At)
			}
			if tr.IsError != nil && *tr.IsError {
				errTxt := strings.TrimSpace(tr.Error)
				if errTxt == "" {
					errTxt = strings.TrimSpace(tr.Output)
				}
				tc.Error = strp(clip(errTxt, errorRunes))
			}
			if tc.Tool == "Bash" && (tr.Refused || (tr.IsError != nil && *tr.IsError && LooksRefused(tr.Output))) {
				tc.ShellWrite, tc.ShellFiles = ptr(false), nil
			}
			if si, ok := spawnIdx[tr.ToolUseID]; ok {
				sp := &res.Spawns[si]
				sp.ResultAt = b.At
				sp.Status = strp(tr.Status)
				sp.AgentID = strp(tr.AgentID)
				sp.ResolvedModel = strp(tr.ResolvedModel)
				sp.DurationMS = tr.TotalDurationMS
				sp.Tokens = tr.TotalTokens
				if sp.AgentType == nil {
					sp.AgentType = strp(tr.AgentType)
				}
			}

		case wire.BlockSystem:
			if b.System != nil && b.System.SkillName != "" {
				res.Injected = append(res.Injected, InjectedFile{
					Row:   Row{Uid: b.UID, Seq: b.Seq, At: b.At, Thread: thread},
					Kind:  "skill",
					Name:  ptr(clip(b.System.SkillName, 100)),
					Bytes: b.System.Bytes,
				})
			}
		}
		return nil
	})
	res.Lines = st.Lines
	res.Bytes = st.Bytes
	for k, n := range st.Unknown {
		res.Unknown[k] += n
	}
	for k, n := range st.Ignored {
		res.Ignored[k] += n
	}
	if res.Meta.Harness == "" {
		res.Meta.Harness = st.Harness
	}
	return res, err
}

func mergeUsagePtr(dst **int64, src *int64) {
	if src == nil {
		return
	}
	if *src > 0 || *dst == nil {
		v := *src
		*dst = &v
	}
}

func usageContextTokens(input, cacheRead, cacheWrite *int64) *int64 {
	if input == nil {
		return nil
	}
	sum := *input
	if cacheRead != nil {
		sum += *cacheRead
	}
	if cacheWrite != nil {
		sum += *cacheWrite
	}
	return &sum
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [24]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
