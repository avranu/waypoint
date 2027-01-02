package wire

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestClaudeBlockLevelSeparation(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"user","uuid":"u1","timestamp":"2026-12-25T10:00:00Z","cwd":"/repo","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tc1","content":"secret stdout output","is_error":true},{"type":"text","text":"please fix the build"}]}}`,
		`{"type":"assistant","uuid":"a1","timestamp":"2026-12-25T10:00:02Z","message":{"id":"msg_1","model":"claude-opus-5-5","stop_reason":"tool_use","usage":{"input_tokens":100,"output_tokens":40,"cache_read_input_tokens":50},"content":[{"type":"thinking","thinking":"let me inspect"},{"type":"text","text":"Checking now."},{"type":"tool_use","id":"tc2","name":"Bash","input":{"command":"go test ./..."}}]}}`,
		`{"type":"assistant","uuid":"a2","timestamp":"2026-12-25T10:00:03Z","message":{"id":"msg_syn","model":"<synthetic>","content":[{"type":"tool_use","id":"tc3","name":"Edit","input":{"file_path":"foo.go"}}]}}`,
	}, "\n") + "\n"

	blocks, st, err := DecodeAll(strings.NewReader(input), Options{File: "main", RawSession: "s1"})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	if st.Harness != HarnessClaude {
		t.Fatalf("harness = %q, want claude", st.Harness)
	}

	var userProse, assistProse, thinking []string
	var toolUses []*ToolUseBlock
	var toolResults []*ToolResultBlock
	var usages []*UsageBlock
	for _, b := range blocks {
		switch b.Kind {
		case BlockUserProse:
			if b.Role != RoleUser {
				t.Errorf("UserProse role = %q, want user", b.Role)
			}
			userProse = append(userProse, b.Text)
		case BlockAssistantProse:
			if b.Role != RoleAssistant {
				t.Errorf("AssistantProse role = %q, want assistant", b.Role)
			}
			assistProse = append(assistProse, b.Text)
		case BlockThinking:
			thinking = append(thinking, b.Text)
		case BlockToolUse:
			if b.Role != RoleTool {
				t.Errorf("ToolUse role = %q, want tool", b.Role)
			}
			toolUses = append(toolUses, b.Tool)
		case BlockToolResult:
			if b.Role != RoleTool {
				t.Errorf("ToolResult role = %q, want tool", b.Role)
			}
			toolResults = append(toolResults, b.Result)
		case BlockUsage:
			usages = append(usages, b.Usage)
		}
	}

	if len(userProse) != 1 || userProse[0] != "please fix the build" {
		t.Fatalf("userProse = %v, tool_result must never bleed into UserProse", userProse)
	}
	if len(toolResults) != 1 || toolResults[0].ToolUseID != "tc1" || toolResults[0].Output != "secret stdout output" {
		t.Fatalf("toolResults = %+v", toolResults)
	}
	if len(assistProse) != 1 || assistProse[0] != "Checking now." {
		t.Fatalf("assistProse = %v", assistProse)
	}
	if len(thinking) != 1 || thinking[0] != "let me inspect" {
		t.Fatalf("thinking = %v", thinking)
	}
	if len(toolUses) != 2 || toolUses[0].Name != "Bash" || toolUses[0].ByScript || toolUses[1].Name != "Edit" || !toolUses[1].ByScript {
		t.Fatalf("toolUses = %+v", toolUses)
	}
	if len(usages) != 1 || usages[0].Input == nil || *usages[0].Input != 100 {
		t.Fatalf("usages = %+v", usages)
	}
}

func TestAntigravityStepIndexDeltaAndLastRecordWins(t *testing.T) {
	input := strings.Join([]string{
		`{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-25T10:00:00Z","content":"run tests"}`,
		// Step 1, initial partial emit: 1 tool call, partial thinking & tokens.
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:01Z","model":"gemini-4-neon-high","thinking":"partial thought","input_tokens":500,"output_tokens":10,"tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go test ./...\""}}]}`,
		// Step 1, rewritten with tool_calls[0] repeated + new tool_calls[1] (reading SKILL.md), updated thinking/response/tokens.
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:02Z","model":"gemini-4-neon-high","thinking":"final thought","response":"Running tests now.","input_tokens":1000,"cache_read_tokens":400,"output_tokens":120,"thinking_tokens":30,"tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go test ./...\""}},{"name":"read_file","args":{"Path":"\"/home/user/.gemini/config/skills/pr-workflow/SKILL.md\""}}]}`,
		`{"step_index":2,"type":"COMMAND_STATUS","status":"DONE","created_at":"2026-12-25T10:00:05Z","exit_code":0,"output":"ok\tpkg\t0.1s"}`,
	}, "\n") + "\n"

	blocks, st, err := DecodeAll(strings.NewReader(input), Options{
		File:       "antigravity/transcript_full.jsonl",
		Kind:       "antigravity",
		RawSession: "agy-conv-42",
	})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	if st.Harness != HarnessAntigravity {
		t.Fatalf("harness = %q", st.Harness)
	}

	var tools []*ToolUseBlock
	var results []*ToolResultBlock
	var thinkings, responses []string
	var usages []*UsageBlock
	for _, b := range blocks {
		switch b.Kind {
		case BlockToolUse:
			tools = append(tools, b.Tool)
		case BlockToolResult:
			results = append(results, b.Result)
		case BlockThinking:
			thinkings = append(thinkings, b.Text)
		case BlockAssistantProse:
			responses = append(responses, b.Text)
		case BlockUsage:
			usages = append(usages, b.Usage)
		}
	}

	if len(tools) != 2 {
		t.Fatalf("got %d tool calls, want 2 (delta only, no duplication): %+v", len(tools), tools)
	}
	if tools[0].Name != "Bash" || tools[0].Command != "go test ./..." || tools[0].ID != "agy-step-1-tc-0" {
		t.Fatalf("tools[0] = %+v", tools[0])
	}
	if tools[1].Name != "Read" || tools[1].SkillName != "pr-workflow" || tools[1].ID != "agy-step-1-tc-1" {
		t.Fatalf("tools[1] = %+v", tools[1])
	}
	if len(thinkings) != 1 || thinkings[0] != "final thought" {
		t.Fatalf("thinkings = %v, want last-record-wins [final thought]", thinkings)
	}
	if len(responses) != 1 || responses[0] != "Running tests now." {
		t.Fatalf("responses = %v", responses)
	}
	if len(usages) != 1 || *usages[0].Input != 1000 || *usages[0].Output != 150 || *usages[0].CacheRead != 400 {
		t.Fatalf("usages = %+v", usages)
	}
	if len(results) != 1 || results[0].ToolUseID != "agy-step-1-tc-0" || results[0].ExitCode == nil || *results[0].ExitCode != 0 {
		t.Fatalf("results = %+v", results)
	}
}

func TestCodexUUIDAndSessionMetaSubagentFork(t *testing.T) {
	rawSess := "codex-rollout-2026-11-28T12-00-00-019d792c-3d21-7a91-b3c1-445566778899"
	if got := ExtractCodexUUID(rawSess); got != "019d792c-3d21-7a91-b3c1-445566778899" {
		t.Fatalf("ExtractCodexUUID = %q", got)
	}
	if got := CanonicalSession(HarnessCodex, rawSess); got != "019d792c-3d21-7a91-b3c1-445566778899" {
		t.Fatalf("CanonicalSession = %q", got)
	}

	input := strings.Join([]string{
		`{"type":"session_meta","timestamp":"2026-12-25T10:00:00Z","payload":{"id":"019d792c-3d21-7a91-b3c1-445566778899","cwd":"/work/repo","cli_version":"0.22.0","forked_from_id":"parent-fork-1","source":{"subagent":{"thread_spawn":{"parent_thread_id":"parent-main-1"}}},"git":{"branch":"feat/x"}}}`,
		`{"type":"turn_context","timestamp":"2026-12-25T10:00:01Z","payload":{"cwd":"/work/repo","model":"gpt-5.4"}}`,
		`{"type":"response_item","timestamp":"2026-12-25T10:00:02Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"apply the fix"}]}}`,
		`{"type":"response_item","timestamp":"2026-12-25T10:00:03Z","payload":{"type":"function_call","call_id":"call_1","name":"exec_command","arguments":"{\"cmd\":\"go test ./...\"}"}}`,
		`{"type":"response_item","timestamp":"2026-12-25T10:00:04Z","payload":{"type":"function_call_output","call_id":"call_1","output":"Process exited with code 0\nOutput:\nok"}}`,
		`{"type":"response_item","timestamp":"2026-12-25T10:00:05Z","payload":{"type":"custom_tool_call","call_id":"call_2","name":"apply_patch","input":"*** Begin Patch\n*** Update File: main.go\n*** End Patch"}}`,
		`{"type":"event_msg","timestamp":"2026-12-25T10:00:06Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":800,"cached_input_tokens":200,"output_tokens":90,"reasoning_output_tokens":20}}}}`,
	}, "\n") + "\n"

	blocks, _, err := DecodeAll(strings.NewReader(input), Options{File: "codex/main.jsonl", Kind: "codex", RawSession: rawSess})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	var meta *SessionMetaBlock
	var tools []*ToolUseBlock
	var usage *UsageBlock
	for _, b := range blocks {
		switch b.Kind {
		case BlockSessionMeta:
			meta = b.Meta
		case BlockToolUse:
			tools = append(tools, b.Tool)
		case BlockUsage:
			usage = b.Usage
		}
	}
	if meta == nil || !meta.IsSubagent || !meta.IsFork || meta.ParentSession != "parent-main-1" || meta.CanonicalSession != "019d792c-3d21-7a91-b3c1-445566778899" {
		t.Fatalf("meta = %+v", meta)
	}
	if len(tools) != 2 || tools[0].Name != "Bash" || tools[0].Command != "go test ./..." || tools[1].Name != "Edit" || len(tools[1].FilePaths) != 1 || tools[1].FilePaths[0] != "main.go" {
		t.Fatalf("tools = %+v", tools)
	}
	if usage == nil || *usage.Input != 600 || *usage.Output != 90 || *usage.CacheRead != 200 {
		t.Fatalf("usage = %+v (want uncached Input=600, Output=90, CacheRead=200)", usage)
	}
}

func TestOpenCodeLegacyAndAppendOnlyDeltaDecodeIdentically(t *testing.T) {
	legacy := strings.Join([]string{
		`{"type":"opencode_session","id":"ses_1","parent_id":"ses_parent","directory":"/repo","title":"fix","version":"1.2","model":"gpt-5","time_created":1000,"time_updated":2000}`,
		`{"type":"opencode_message","id":"msg_1","session_id":"ses_1","time_created":1000,"time_updated":1000,"data":{"role":"user"}}`,
		`{"type":"opencode_part","id":"prt_1","message_id":"msg_1","session_id":"ses_1","time_created":1000,"time_updated":1000,"data":{"type":"text","text":"check tests"}}`,
		`{"type":"opencode_message","id":"msg_2","session_id":"ses_1","time_created":1500,"time_updated":2000,"data":{"role":"assistant","modelID":"gpt-5","tokens":{"input":300,"output":50,"reasoning":10,"cache":{"read":100,"write":20}}}}`,
		`{"type":"opencode_part","id":"prt_2","message_id":"msg_2","session_id":"ses_1","time_created":1500,"time_updated":2000,"data":{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"go test ./..."},"output":"PASS","metadata":{"exit":0}}}}`,
	}, "\n") + "\n"

	// Append-only delta: line-1 opencode_session_init + initial pending part_2 + later completed part_2.
	delta := strings.Join([]string{
		`{"type":"opencode_session_init","id":"ses_1","parent_id":"ses_parent","directory":"/repo","time_created":1000}`,
		`{"type":"opencode_message","id":"msg_1","session_id":"ses_1","time_created":1000,"time_updated":1000,"data":{"role":"user"}}`,
		`{"type":"opencode_part","id":"prt_1","message_id":"msg_1","session_id":"ses_1","time_created":1000,"time_updated":1000,"data":{"type":"text","text":"check tests"}}`,
		`{"type":"opencode_message","id":"msg_2","session_id":"ses_1","time_created":1500,"time_updated":1600,"data":{"role":"assistant","modelID":"gpt-5"}}`,
		`{"type":"opencode_part","id":"prt_2","message_id":"msg_2","session_id":"ses_1","time_created":1500,"time_updated":1600,"data":{"type":"tool","tool":"bash","state":{"status":"running","input":{"command":"go test ./..."}}}}`,
		// Later delta append updates msg_2 tokens and settles prt_2 to completed.
		`{"type":"opencode_message","id":"msg_2","session_id":"ses_1","time_created":1500,"time_updated":2000,"data":{"role":"assistant","modelID":"gpt-5","tokens":{"input":300,"output":50,"reasoning":10,"cache":{"read":100,"write":20}}}}`,
		`{"type":"opencode_part","id":"prt_2","message_id":"msg_2","session_id":"ses_1","time_created":1500,"time_updated":2000,"data":{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"go test ./..."},"output":"PASS","metadata":{"exit":0}}}}`,
	}, "\n") + "\n"

	opts := Options{File: "opencode/session.jsonl", Kind: "opencode_subagent", RawSession: "opencode-ses_1"}
	bLegacy, _, err := DecodeAll(strings.NewReader(legacy), opts)
	if err != nil {
		t.Fatalf("legacy DecodeAll: %v", err)
	}
	bDelta, _, err := DecodeAll(strings.NewReader(delta), opts)
	if err != nil {
		t.Fatalf("delta DecodeAll: %v", err)
	}
	if len(bLegacy) != len(bDelta) {
		t.Fatalf("block count mismatch: legacy=%d delta=%d", len(bLegacy), len(bDelta))
	}
	for i := range bLegacy {
		a, b := bLegacy[i], bDelta[i]
		if a.Kind != b.Kind || a.Role != b.Role || a.UID != b.UID || a.Text != b.Text {
			t.Fatalf("block[%d] mismatch:\n legacy=%+v\n  delta=%+v", i, a, b)
		}
		if a.Meta != nil && (a.Meta.CanonicalSession != b.Meta.CanonicalSession || !a.Meta.IsSubagent || !b.Meta.IsSubagent || a.Meta.ParentSession != "ses_parent") {
			t.Fatalf("meta mismatch: legacy=%+v delta=%+v", a.Meta, b.Meta)
		}
		if a.Tool != nil && (a.Tool.Name != "Bash" || b.Tool.Name != "Bash" || a.Tool.Command != b.Tool.Command) {
			t.Fatalf("tool mismatch: legacy=%+v delta=%+v", a.Tool, b.Tool)
		}
		if a.Result != nil && (a.Result.Output != "PASS" || b.Result.Output != "PASS" || *a.Result.ExitCode != 0 || *b.Result.ExitCode != 0) {
			t.Fatalf("result mismatch: legacy=%+v delta=%+v", a.Result, b.Result)
		}
	}
}

func TestOpenCodeV2SchemaDecoding(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"opencode_session_init","id":"ses_v2","directory":"/repo","time_created":1798207627000}`,
		// v2 user message: role on envelope, prompt text in data.text, 0 session_part rows
		`{"type":"opencode_message","id":"msg_u1","session_id":"ses_v2","role":"user","msg_type":"user","time_created":1798207627000,"time_updated":1798207627000,"data":{"time":{"created":1798207627000},"text":"Review this diff carefully"}}`,
		// v2 assistant message: model is an OBJECT (not string!)
		`{"type":"opencode_message","id":"msg_a1","session_id":"ses_v2","role":"assistant","msg_type":"assistant","time_created":1798207627018,"time_updated":1798207637001,"data":{"agent":"plan","model":{"id":"subq-savant-1.4","providerID":"opencode-go"},"tokens":{"input":15544,"output":420,"reasoning":80,"cache":{"read":1000,"write":200}}}}`,
		// v2 shell tool part: "name":"shell", state.content array, synthesized msg:ordinal id
		`{"type":"opencode_part","id":"msg_a1:1","ordinal":1,"part_type":"tool","call_id":"call_1","message_id":"msg_a1","session_id":"ses_v2","time_created":1798207636330,"time_updated":1798207636865,"data":{"type":"tool","id":"call_1","name":"shell","state":{"status":"completed","input":{"command":"go test ./..."},"content":[{"type":"text","text":"ok\tpkg\t0.1s"}]}}}`,
		// v2 tool error part: state.error is an OBJECT (not string!)
		`{"type":"opencode_part","id":"msg_a1:2","ordinal":2,"part_type":"tool","call_id":"call_2","message_id":"msg_a1","session_id":"ses_v2","time_created":1798207637000,"time_updated":1798207637100,"data":{"type":"tool","id":"call_2","name":"read","state":{"status":"error","input":{"path":"missing.go"},"error":{"type":"tool.execution","message":"File not found: missing.go"}}}}`,
	}, "\n") + "\n"

	blocks, st, err := DecodeAll(strings.NewReader(input), Options{File: "opencode/session.jsonl", Kind: "opencode", RawSession: "opencode-ses_v2"})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	if st.Ignored["undecoded/opencode_part"] > 0 || st.Ignored["undecoded/opencode_message"] > 0 {
		t.Fatalf("unexpected undecoded counts: %+v", st.Ignored)
	}

	var userProse []string
	var usage *UsageBlock
	var tools []*ToolUseBlock
	var results []*ToolResultBlock
	for _, b := range blocks {
		switch b.Kind {
		case BlockUserProse:
			userProse = append(userProse, b.Text)
		case BlockUsage:
			usage = b.Usage
		case BlockToolUse:
			tools = append(tools, b.Tool)
		case BlockToolResult:
			results = append(results, b.Result)
		}
	}
	if len(userProse) != 1 || userProse[0] != "Review this diff carefully" {
		t.Fatalf("v2 user prompt from data.text missed: %v", userProse)
	}
	if usage == nil || usage.Model != "subq-savant-1.4" || usage.Input == nil || *usage.Input != 15544 {
		t.Fatalf("v2 assistant usage/model object failed: %+v", usage)
	}
	if len(tools) != 2 || tools[0].Name != "Bash" || tools[0].Command != "go test ./..." || tools[1].Name != "Read" {
		t.Fatalf("v2 tools = %+v", tools)
	}
	if len(results) != 2 || results[0].Output != "ok\tpkg\t0.1s" || results[1].IsError == nil || !*results[1].IsError || results[1].Error != "File not found: missing.go" {
		t.Fatalf("v2 results = %+v", results)
	}
}

func TestAntigravityACPProseGenericToolResultsAndCompactArgs(t *testing.T) {
	input := strings.Join([]string{
		// Live ACP PLANNER_RESPONSE stores assistant prose in "content" + response_id,
		// plus compact JSON-stringified WaitMsBeforeAsync and send_message Recipient.
		`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-25T10:00:01Z","model":"gemini-4-neon-high","response_id":"resp_xyz","content":"Investigating the test failure now.","tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go test ./...\"","WaitMsBeforeAsync":"500"}},{"name":"send_message","args":{"Recipient":"\"conv-peer-1\"","Message":"\"done\""}}]}`,
		// GENERIC carries real tool output, exit_code, error, media, and single-L CANCELED — MUST emit as BlockToolResult (RoleTool), NEVER BlockSystem!
		`{"step_index":2,"type":"GENERIC","status":"CANCELED","created_at":"2026-12-25T10:00:05Z","exit_code":130,"error":"user canceled","content":"secret command stdout","media":[{"uri":"file:///tmp/shot.png","mime_type":"image/png"}]}`,
	}, "\n") + "\n"

	blocks, _, err := DecodeAll(strings.NewReader(input), Options{File: "antigravity/transcript_full.jsonl", Kind: "antigravity", RawSession: "agy-acp-1"})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	var prose, reqID string
	var tools []*ToolUseBlock
	var results []*ToolResultBlock
	for _, b := range blocks {
		if b.RawType == "GENERIC" && (b.Kind != BlockToolResult || b.Role != RoleTool) {
			t.Fatalf("GENERIC leaked outside RoleTool: kind=%s role=%s", b.Kind, b.Role)
		}
		switch b.Kind {
		case BlockAssistantProse:
			prose = b.Text
			reqID = b.RequestID
		case BlockToolUse:
			tools = append(tools, b.Tool)
		case BlockToolResult:
			results = append(results, b.Result)
		}
	}
	if prose != "Investigating the test failure now." || reqID != "resp_xyz" {
		t.Fatalf("ACP content prose or response_id missed: prose=%q reqID=%q", prose, reqID)
	}
	if len(tools) != 2 {
		t.Fatalf("tools = %+v", tools)
	}
	if tools[0].Name != "Bash" || tools[0].Background == nil || !*tools[0].Background {
		t.Fatalf("compact WaitMsBeforeAsync='500' did not decode to run_in_background=true: %+v", tools[0])
	}
	if tools[1].Name != "SendMessage" || tools[1].Recipient != "conv-peer-1" {
		t.Fatalf("send_message Recipient not normalized: %+v", tools[1])
	}
	if len(results) != 1 || results[0].ToolUseID != "agy-step-1-tc-0" || results[0].ExitCode == nil || *results[0].ExitCode != 130 ||
		results[0].IsError == nil || !*results[0].IsError || results[0].Interrupted == nil || !*results[0].Interrupted || len(results[0].Media) == 0 {
		t.Fatalf("GENERIC tool result = %+v", results)
	}

	// Verify Input, Url, NotebookPath, Description stay strings in compact args.
	unq := unquoteAgyArgs(json.RawMessage(`{"Input":"12345","Url":"true","NotebookPath":"42","Description":"false","WaitMsBeforeAsync":"500"}`))
	var m map[string]any
	if err := json.Unmarshal(unq, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"Input", "Url", "NotebookPath", "Description"} {
		if _, ok := m[k].(string); !ok {
			t.Fatalf("agyStringKeys key %q coerced to %T (%v)", k, m[k], m[k])
		}
	}
	if _, ok := m["WaitMsBeforeAsync"].(float64); !ok {
		t.Fatalf("WaitMsBeforeAsync should decode to number, got %T (%v)", m["WaitMsBeforeAsync"], m["WaitMsBeforeAsync"])
	}

	// Verify SearchDirectory and DirectoryPath stay strings so Grep/Glob
	// pattern fallback never drops numeric/bool-looking values (c12428).
	globBlocks, _, err := DecodeAll(strings.NewReader(strings.Join([]string{
		`{"step_index":1,"type":"PLANNER_RESPONSE","model":"gemini-4-neon","tool_calls":[{"name":"find_by_name","args":{"SearchDirectory":"123"}},{"name":"list_dir","args":{"DirectoryPath":"true"}}]}`,
	}, "\n")+"\n"), Options{File: "antigravity/transcript.jsonl", Kind: "antigravity_compact"})
	if err != nil {
		t.Fatalf("DecodeAll glob compact: %v", err)
	}
	var patterns []string
	for _, b := range globBlocks {
		if b.Kind == BlockToolUse && b.Tool != nil {
			patterns = append(patterns, b.Tool.Pattern)
		}
	}
	if len(patterns) != 2 || patterns[0] != "123" || patterns[1] != "true" {
		t.Fatalf("glob SearchDirectory/DirectoryPath patterns = %v, want [123 true]", patterns)
	}

	// Verify >2^53 integers round-trip losslessly through both unquoteAgyArgs
	// and full Antigravity DecodeAll (direct numbers and stringified containers) (c12427).
	bigInt := "9007199254740993"
	rawCompact := json.RawMessage(`{"id":` + bigInt + `,"nested":"{\"big\":` + bigInt + `}","arr":"[` + bigInt + `]","CommandLine":"\"echo ok\""}`)
	unqBig := string(unquoteAgyArgs(rawCompact))
	if strings.Count(unqBig, bigInt) != 3 {
		t.Fatalf("unquoteAgyArgs lost >2^53 integer precision: %s", unqBig)
	}
	agyBigLine := `{"step_index":1,"type":"PLANNER_RESPONSE","model":"gemini-4-neon","tool_calls":[{"name":"custom_tool","args":{"id":` + bigInt + `,"nested":"{\"big\":` + bigInt + `}"}}]}` + "\n"
	bigBlocks, _, err := DecodeAll(strings.NewReader(agyBigLine), Options{File: "antigravity/transcript_full.jsonl", Kind: "antigravity"})
	if err != nil {
		t.Fatalf("DecodeAll bigInt: %v", err)
	}
	var sawBigTool bool
	for _, b := range bigBlocks {
		if b.Kind == BlockToolUse && b.Tool != nil {
			sawBigTool = true
			if !strings.Contains(string(b.Tool.RawInput), bigInt) || strings.Count(string(b.Tool.Input), bigInt) != 2 {
				t.Fatalf("Antigravity tool args lost >2^53 precision: raw=%s input=%s", b.Tool.RawInput, b.Tool.Input)
			}
		}
	}
	if !sawBigTool {
		t.Fatalf("expected BlockToolUse for bigInt test")
	}

	// Verify a later partial PLANNER_RESPONSE with model but no token counts
	// never zeroes out earlier usage for the same step, and a model-only step
	// without token counts emits no bogus all-zero usage block (c12422).
	partialInput := strings.Join([]string{
		`{"step_index":1,"type":"PLANNER_RESPONSE","model":"gemini-4-neon","input_tokens":500,"cache_read_tokens":100,"output_tokens":75,"thinking_tokens":25}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","model":"gemini-4-neon","content":"final answer"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","model":"gemini-4-neon","content":"model only without usage"}`,
	}, "\n") + "\n"
	partialBlocks, _, err := DecodeAll(strings.NewReader(partialInput), Options{File: "antigravity/transcript_full.jsonl", Kind: "antigravity"})
	if err != nil {
		t.Fatalf("DecodeAll partial usage: %v", err)
	}
	var partialUsages []*UsageBlock
	for _, b := range partialBlocks {
		if b.Kind == BlockUsage && b.Usage != nil {
			partialUsages = append(partialUsages, b.Usage)
		}
	}
	if len(partialUsages) != 1 {
		t.Fatalf("expected exactly 1 UsageBlock (model-only step 2 skipped), got %d: %+v", len(partialUsages), partialUsages)
	}
	if *partialUsages[0].Input != 500 || *partialUsages[0].CacheRead != 100 || *partialUsages[0].Output != 100 || partialUsages[0].Thinking == nil || *partialUsages[0].Thinking != 25 {
		t.Fatalf("partial model-only record clobbered earlier usage: %+v", partialUsages[0])
	}
}

func TestCodexRawInputValidityExitCodeHeaderAndBoolSubagent(t *testing.T) {
	input := strings.Join([]string{
		// source.subagent == false must NOT mark the session as a subagent.
		`{"type":"session_meta","timestamp":"2026-12-25T10:00:00Z","payload":{"id":"019d792c-3d21-7a91-b3c1-445566778899","source":{"subagent":false}}}`,
		// custom_tool_call with raw non-JSON apply_patch text must yield valid JSON RawInput.
		`{"type":"response_item","timestamp":"2026-12-25T10:00:01Z","payload":{"type":"custom_tool_call","call_id":"call_patch","name":"apply_patch","input":"*** Begin Patch\n*** Update File: a.go\n@@\n-old\n+new\n*** End Patch"}}`,
		// Tool output whose stdout contains "Exit code: 1" in a diff must NOT forge an error.
		`{"type":"response_item","timestamp":"2026-12-25T10:00:02Z","payload":{"type":"function_call_output","call_id":"call_diff","output":"diff --git a/test.go b/test.go\nExit code: 1\n"}}`,
		// Real Codex multi-line preamble header before Output: MUST extract exit code 2.
		`{"type":"response_item","timestamp":"2026-12-25T10:00:03Z","payload":{"type":"function_call_output","call_id":"call_fail","output":"Chunk ID: c1\nWall time: 0.1 seconds\nProcess exited with code 2\nOutput:\nok"}}`,
	}, "\n") + "\n"

	blocks, _, err := DecodeAll(strings.NewReader(input), Options{File: "codex/main.jsonl", Kind: "codex", RawSession: "codex-019d792c-3d21-7a91-b3c1-445566778899"})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	var sawMeta, sawPatch, sawDiff, sawFail bool
	for _, b := range blocks {
		if _, merr := json.Marshal(b); merr != nil {
			t.Fatalf("json.Marshal(block %s) failed (invalid json.RawMessage): %v", b.UID, merr)
		}
		switch b.Kind {
		case BlockSessionMeta:
			sawMeta = true
			if b.Meta.IsSubagent {
				t.Fatalf("source.subagent=false misclassified as subagent: %+v", b.Meta)
			}
		case BlockToolUse:
			sawPatch = true
			if !json.Valid(b.Tool.RawInput) {
				t.Fatalf("custom_tool_call RawInput is not valid JSON: %q", b.Tool.RawInput)
			}
			if b.Tool.Name != "Edit" || len(b.Tool.FilePaths) != 1 || b.Tool.FilePaths[0] != "a.go" {
				t.Fatalf("apply_patch normalization = %+v", b.Tool)
			}
		case BlockToolResult:
			switch b.Result.ToolUseID {
			case "call_diff":
				sawDiff = true
				if b.Result.ExitCode != nil || (b.Result.IsError != nil && *b.Result.IsError) {
					t.Fatalf("stdout diff forged exit code / error: %+v", b.Result)
				}
			case "call_fail":
				sawFail = true
				if b.Result.ExitCode == nil || *b.Result.ExitCode != 2 || b.Result.IsError == nil || !*b.Result.IsError {
					t.Fatalf("real Codex header exit code not parsed: %+v", b.Result)
				}
			}
		}
	}
	if !sawMeta || !sawPatch || !sawDiff || !sawFail {
		t.Fatalf("missing blocks: meta=%v patch=%v diff=%v fail=%v", sawMeta, sawPatch, sawDiff, sawFail)
	}
}

func TestOpenCodeV2IdleSyntheticAndUndecodedMessageAndUnknownHarness(t *testing.T) {
	ocInput := strings.Join([]string{
		`{"type":"opencode_session_init","id":"ses_sys","directory":"/repo","version":"2.6.7"}`,
		`{"type":"opencode_message","id":"m_bad","session_id":"ses_sys","role":"assistant","time_created":1766656800000,"data":"not-an-object"}`,
		`{"type":"opencode_message","id":"m_idle","session_id":"ses_sys","role":"idle","time_created":1766656801000,"data":{"error":{"type":"rate_limit","message":"quota exceeded"}}}`,
		`{"type":"opencode_message","id":"m_syn","session_id":"ses_sys","role":"synthetic","time_created":1766656802000,"data":{"text":"<background-result>build green</background-result>"}}`,
	}, "\n") + "\n"

	blocks, st, err := DecodeAll(strings.NewReader(ocInput), Options{File: "opencode/session.jsonl", Kind: "opencode", RawSession: "opencode-ses_sys"})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	if st.Ignored["undecoded/opencode_message"] != 1 {
		t.Fatalf("expected undecoded/opencode_message=1, got %+v", st.Ignored)
	}
	var sawIdle, sawSyn bool
	for _, b := range blocks {
		if b.Role == RoleUser {
			t.Fatalf("idle/synthetic must NEVER emit as RoleUser: %+v", b)
		}
		if b.Kind == BlockSystem && b.System != nil {
			if b.System.Subtype == "idle" && b.System.Level == "error" && b.Text == "quota exceeded" {
				sawIdle = true
			}
			if b.System.Subtype == "synthetic" && strings.Contains(b.Text, "<background-result>") {
				sawSyn = true
			}
		}
	}
	if !sawIdle || !sawSyn {
		t.Fatalf("expected idle error and synthetic BlockSystem: idle=%v syn=%v blocks=%+v", sawIdle, sawSyn, blocks)
	}

	// Unknown harness must NOT silently default to Claude.
	unkBlocks, unkSt, err := DecodeAll(strings.NewReader(`{"type":"mystery_event","payload":1}`+"\n"), Options{Harness: "mystery-cli"})
	if err != nil {
		t.Fatalf("DecodeAll(unknown): %v", err)
	}
	if len(unkBlocks) != 0 || unkSt.Harness != "mystery-cli" || unkSt.Unknown["unsupported_harness/mystery-cli"] != 1 {
		t.Fatalf("unknown harness fell back to Claude or missed count: blocks=%d st=%+v", len(unkBlocks), unkSt)
	}
}

func TestCodexSingleSessionMetaOrdering(t *testing.T) {
	// 1. response_item BEFORE session_meta must emit exactly 1 BlockSessionMeta
	//    carrying the real session_meta fields (no duplicate "codex-meta").
	t.Run("response_item_before_session_meta", func(t *testing.T) {
		input := strings.Join([]string{
			`{"type":"response_item","timestamp":"2026-12-25T10:00:00Z","payload":{"type":"message","role":"user","content":"early msg"}}`,
			`{"type":"session_meta","timestamp":"2026-12-25T10:00:01Z","payload":{"id":"019d792c-3d21-7a91-b3c1-445566778899","cwd":"/work/repo","cli_version":"0.22.0","git":{"branch":"feat/y"}}}`,
			`{"type":"session_meta","timestamp":"2026-12-25T10:00:02Z","payload":{"id":"019d792c-3d21-7a91-b3c1-445566778899","cwd":"/work/repo"}}`,
		}, "\n") + "\n"
		blocks, _, err := DecodeAll(strings.NewReader(input), Options{File: "codex/main.jsonl", Kind: "codex", RawSession: "codex-019d792c-3d21-7a91-b3c1-445566778899"})
		if err != nil {
			t.Fatalf("DecodeAll: %v", err)
		}
		var metas []Block
		for _, b := range blocks {
			if b.Kind == BlockSessionMeta {
				metas = append(metas, b)
			}
		}
		if len(metas) != 1 {
			t.Fatalf("expected exactly 1 BlockSessionMeta, got %d: %+v", len(metas), metas)
		}
		if metas[0].Meta == nil || metas[0].Meta.Cwd != "/work/repo" || metas[0].Meta.GitBranch != "feat/y" || metas[0].Meta.HarnessVersion != "0.22.0" {
			t.Fatalf("real session_meta fields lost: %+v", metas[0].Meta)
		}
	})

	// 2. response_item with NO session_meta emits exactly 1 fallback BlockSessionMeta on finish.
	t.Run("response_item_without_session_meta", func(t *testing.T) {
		input := strings.Join([]string{
			`{"type":"turn_context","timestamp":"2026-12-25T10:00:00Z","payload":{"cwd":"/work/fallback","model":"gpt-5.4"}}`,
			`{"type":"response_item","timestamp":"2026-12-25T10:00:01Z","payload":{"type":"message","role":"user","content":"no meta"}}`,
		}, "\n") + "\n"
		blocks, _, err := DecodeAll(strings.NewReader(input), Options{File: "codex/main.jsonl", Kind: "codex", RawSession: "codex-rollout-2026-12-25-019d792c-3d21-7a91-b3c1-445566778899"})
		if err != nil {
			t.Fatalf("DecodeAll: %v", err)
		}
		var metas []Block
		for _, b := range blocks {
			if b.Kind == BlockSessionMeta {
				metas = append(metas, b)
			}
		}
		if len(metas) != 1 || metas[0].Meta == nil || metas[0].Meta.CanonicalSession != "019d792c-3d21-7a91-b3c1-445566778899" || metas[0].Meta.Cwd != "/work/fallback" {
			t.Fatalf("expected 1 fallback BlockSessionMeta with cwd, got %+v", metas)
		}
	})
}

func TestAntigravityPartialUsageMergeAndNilAbsent(t *testing.T) {
	// 1. A later partial PLANNER_RESPONSE record carrying only output_tokens
	//    must preserve input_tokens, cache_read_tokens, thinking_tokens, and
	//    total_tokens from an earlier record of the same step (c12448).
	input := strings.Join([]string{
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:01Z","model":"gemini-4-neon-high","input_tokens":1000,"cache_read_tokens":400,"output_tokens":20,"thinking_tokens":15,"total_tokens":1435}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:02Z","model":"gemini-4-neon-high","output_tokens":120}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:03Z","model":"gemini-4-neon-high","content":"model-only no tokens"}`,
		`{"step_index":3,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:04Z","model":"gemini-4-neon-high","output_tokens":50}`,
	}, "\n") + "\n"
	blocks, _, err := DecodeAll(strings.NewReader(input), Options{File: "antigravity/transcript_full.jsonl", Kind: "antigravity", RawSession: "agy-usage-merge"})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	var usages []Block
	for _, b := range blocks {
		if b.Kind == BlockUsage {
			usages = append(usages, b)
		}
	}
	if len(usages) != 2 {
		t.Fatalf("expected 2 usage blocks (step 1 and step 3; step 2 has no tokens), got %d: %+v", len(usages), usages)
	}
	u1 := usages[0].Usage
	if u1.Input == nil || *u1.Input != 1000 || u1.CacheRead == nil || *u1.CacheRead != 400 || u1.Thinking == nil || *u1.Thinking != 15 || u1.Total == nil || *u1.Total != 1435 {
		t.Fatalf("step 1 earlier usage fields clobbered: %+v", u1)
	}
	if u1.Output == nil || *u1.Output != 135 {
		t.Fatalf("step 1 output = %v, want 135 (120 + 15 thinking)", u1.Output)
	}
	u3 := usages[1].Usage
	if u3.Input != nil || u3.CacheRead != nil {
		t.Fatalf("step 3 absent input/cache_read should be nil, got input=%v cache_read=%v", u3.Input, u3.CacheRead)
	}
	if u3.Output == nil || *u3.Output != 50 {
		t.Fatalf("step 3 output = %v, want 50", u3.Output)
	}
}

func TestCodexEmptySubagentObjectAndNonShellExitCode(t *testing.T) {
	// Empty "subagent": {} must NOT classify the session as a subagent (c12452),
	// and non-shell tool output starting with "Exit code: 1" must NOT fabricate
	// ExitCode / IsError (6229.10).
	input := strings.Join([]string{
		`{"type":"session_meta","timestamp":"2026-12-25T10:00:00Z","payload":{"id":"019d792c-3d21-7a91-b3c1-445566770001","source":{"subagent":{}},"subagent":{}}}`,
		`{"type":"response_item","timestamp":"2026-12-25T10:00:01Z","payload":{"type":"message","role":"user","content":"hello"}}`,
		`{"type":"response_item","timestamp":"2026-12-25T10:00:02Z","payload":{"type":"function_call","call_id":"read-1","name":"read_file","arguments":"{\"path\":\"notes.txt\"}"}}`,
		`{"type":"response_item","timestamp":"2026-12-25T10:00:03Z","payload":{"type":"function_call_output","call_id":"read-1","output":"Exit code: 1\nsome file line"}}`,
	}, "\n") + "\n"
	blocks, _, err := DecodeAll(strings.NewReader(input), Options{File: "codex/main.jsonl", Kind: "codex", RawSession: "codex-019d792c-3d21-7a91-b3c1-445566770001"})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	for _, b := range blocks {
		if b.Sidechain || b.Thread != MainThread {
			t.Fatalf("empty subagent object wrongly marked block as sidechain/subagent: %+v", b)
		}
		if b.Kind == BlockSessionMeta && b.Meta != nil && b.Meta.IsSubagent {
			t.Fatalf("empty subagent object wrongly set Meta.IsSubagent=true: %+v", b.Meta)
		}
		if b.Kind == BlockToolResult && b.Result != nil && (b.Result.ExitCode != nil || b.Result.IsError != nil) {
			t.Fatalf("non-shell tool output fabricated ExitCode/IsError: %+v", b.Result)
		}
	}
}

func TestOpenCodeCreationOrderSorting(t *testing.T) {
	// Parts/messages arriving out of creation order due to later time_updated
	// must be emitted in chronological time_created order (6229.9).
	input := strings.Join([]string{
		`{"type":"opencode_session_init","id":"ses_order","directory":"/work/app","time_created":1000}`,
		`{"type":"opencode_message","id":"m2","session_id":"ses_order","time_created":2000,"time_updated":2100,"data":{"role":"assistant"}}`,
		`{"type":"opencode_message","id":"m1","session_id":"ses_order","time_created":1000,"time_updated":5000,"data":{"role":"user"}}`,
		`{"type":"opencode_part","id":"p2","message_id":"m2","session_id":"ses_order","time_created":2500,"time_updated":2600,"data":{"type":"tool","tool":"read","state":{"status":"completed","input":{"filePath":"b.go"},"output":"ok"}}}`,
		`{"type":"opencode_part","id":"p1","message_id":"m2","session_id":"ses_order","time_created":2100,"time_updated":4000,"data":{"type":"tool","tool":"read","state":{"status":"completed","input":{"filePath":"a.go"},"output":"ok"}}}`,
		`{"type":"opencode_part","id":"pu","message_id":"m1","session_id":"ses_order","time_created":1000,"time_updated":5000,"data":{"type":"text","text":"first prompt"}}`,
	}, "\n") + "\n"
	blocks, _, err := DecodeAll(strings.NewReader(input), Options{File: "opencode/session.jsonl", Kind: "opencode", RawSession: "opencode-ses_order"})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	var order []string
	for _, b := range blocks {
		switch b.Kind {
		case BlockUserProse:
			order = append(order, "user:"+b.UID)
		case BlockToolUse:
			order = append(order, "tool:"+b.UID)
		}
	}
	want := []string{"user:pu", "tool:p1", "tool:p2"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("opencode creation order = %v, want %v", order, want)
	}
}

func TestCodexTokenAccountingDedupeDeltaInjectedContextAndArrayOutput(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"session_meta","timestamp":"2026-12-25T10:00:00Z","payload":{"id":"019d792c-3d21-7a91-b3c1-445566770099","cwd":"/repo"}}`,
		`{"type":"turn_context","timestamp":"2026-12-25T10:00:01Z","payload":{"cwd":"/repo","model":"gpt-5.4"}}`,
		// Injected user context blocks must emit BlockSystem, not BlockUserProse (c12552).
		`{"type":"response_item","timestamp":"2026-12-25T10:00:02Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>\n<cwd>/repo</cwd>\n</environment_context>"}]}}`,
		`{"type":"response_item","timestamp":"2026-12-25T10:00:03Z","payload":{"type":"message","role":"user","content":"# AGENTS.md instructions for /repo\n\n<INSTRUCTIONS>\nbe careful\n</INSTRUCTIONS>"}}`,
		`{"type":"response_item","timestamp":"2026-12-25T10:00:04Z","payload":{"type":"message","role":"user","content":"real human question"}}`,
		// Tool with array output (c12553) and failed apply_patch with structured JSON exit_code (c12554).
		`{"type":"response_item","timestamp":"2026-12-25T10:00:05Z","payload":{"type":"function_call","call_id":"arr_1","name":"view_image","arguments":"{\"path\":\"a.png\"}"}}`,
		`{"type":"response_item","timestamp":"2026-12-25T10:00:06Z","payload":{"type":"function_call_output","call_id":"arr_1","output":[{"type":"input_text","text":"image loaded"}]}}`,
		`{"type":"response_item","timestamp":"2026-12-25T10:00:07Z","payload":{"type":"custom_tool_call","call_id":"patch_1","name":"apply_patch","input":"*** Begin Patch\n*** Update File: a.go\n*** End Patch"}}`,
		`{"type":"response_item","timestamp":"2026-12-25T10:00:08Z","payload":{"type":"custom_tool_call_output","call_id":"patch_1","output":"{\"output\":\"apply_patch verification failed\",\"metadata\":{\"exit_code\":1}}"}}`,
		// Token count #1 + duplicate UI refresh with identical total_token_usage (c12541, c12543) + total-only delta (c12551).
		`{"type":"event_msg","timestamp":"2026-12-25T10:00:09Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":800,"cached_input_tokens":200,"output_tokens":90},"total_token_usage":{"input_tokens":800,"cached_input_tokens":200,"output_tokens":90}}}}`,
		`{"type":"event_msg","timestamp":"2026-12-25T10:00:10Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":800,"cached_input_tokens":200,"output_tokens":90},"total_token_usage":{"input_tokens":800,"cached_input_tokens":200,"output_tokens":90}}}}`,
		`{"type":"event_msg","timestamp":"2026-12-25T10:00:11Z","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1300,"cached_input_tokens":300,"output_tokens":140}}}}`,
	}, "\n") + "\n"

	blocks, st, err := DecodeAll(strings.NewReader(input), Options{File: "codex/main.jsonl", Kind: "codex"})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	if st.Ignored["undecoded/response_item"] != 0 {
		t.Fatalf("array output caused undecoded/response_item: %+v", st.Ignored)
	}
	var userMsgs []string
	var usages []*UsageBlock
	results := map[string]*ToolResultBlock{}
	for _, b := range blocks {
		switch b.Kind {
		case BlockUserProse:
			userMsgs = append(userMsgs, b.Text)
		case BlockUsage:
			usages = append(usages, b.Usage)
		case BlockToolResult:
			results[b.Result.ToolUseID] = b.Result
		}
	}
	if len(userMsgs) != 1 || userMsgs[0] != "real human question" {
		t.Fatalf("injected user context leaked into BlockUserProse: %v", userMsgs)
	}
	if r := results["arr_1"]; r == nil || r.Output != "image loaded" {
		t.Fatalf("array output not decoded: %+v", r)
	}
	if r := results["patch_1"]; r == nil || r.ExitCode == nil || *r.ExitCode != 1 || r.IsError == nil || !*r.IsError || r.Output != "apply_patch verification failed" {
		t.Fatalf("apply_patch structured JSON exit not decoded: %+v", r)
	}
	if len(usages) != 2 {
		t.Fatalf("expected 2 usage blocks (deduped refresh + total-only delta), got %d: %+v", len(usages), usages)
	}
	// Call 1: 800 - 200 = 600 uncached input, 200 cache read, 90 output.
	if *usages[0].Input != 600 || *usages[0].CacheRead != 200 || *usages[0].Output != 90 {
		t.Fatalf("usage[0] = %+v", usages[0])
	}
	// Call 2 (total-only delta): delta in=500, delta cached=100 -> uncached=400, cached=100, output=50.
	if *usages[1].Input != 400 || *usages[1].CacheRead != 100 || *usages[1].Output != 50 {
		t.Fatalf("usage[1] = %+v", usages[1])
	}
}

func TestAntigravityGenericNonTerminalStepIndexAndCrossFlushThinking(t *testing.T) {
	input := strings.Join([]string{
		// Step 1 emits 2 tool calls; tc-0 never receives a result (interrupted),
		// tc-1 receives a non-terminal RUNNING GENERIC then a terminal DONE GENERIC at step_index 3 (1+1+1).
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:01Z","model":"gemini-4-neon","input_tokens":500,"output_tokens":20,"thinking_tokens":15,"tool_calls":[{"name":"run_command","args":{"CommandLine":"\"sleep 99\""}},{"name":"read_file","args":{"Path":"\"a.go\""}}]}`,
		`{"step_index":3,"type":"GENERIC","status":"RUNNING","created_at":"2026-12-25T10:00:02Z","content":"reading..."}`,
		`{"step_index":3,"type":"GENERIC","status":"DONE","created_at":"2026-12-25T10:00:03Z","exit_code":0,"content":"package main"}`,
		// New planner step 5 emits tc-0; its GENERIC at step 6 must pair with agy-step-5-tc-0, never stale agy-step-1-tc-0.
		`{"step_index":5,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:04Z","model":"gemini-4-neon","tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go test\""}}]}`,
		`{"step_index":6,"type":"GENERIC","status":"ERROR","created_at":"2026-12-25T10:00:05Z","exit_code":1,"error":"test failed"}`,
		// Step 1 rewritten after flush without thinking_tokens: Output must retain preserved thinking (80+15=95).
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:06Z","model":"gemini-4-neon","input_tokens":1000,"output_tokens":80}`,
	}, "\n") + "\n"

	blocks, _, err := DecodeAll(strings.NewReader(input), Options{File: "antigravity/transcript_full.jsonl", Kind: "antigravity"})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	var step3Results []*ToolResultBlock
	var step6Result *ToolResultBlock
	var lastStep1Usage *UsageBlock
	for _, b := range blocks {
		if b.Kind == BlockToolResult && b.Result != nil {
			switch b.Result.ToolUseID {
			case "agy-step-1-tc-1":
				step3Results = append(step3Results, b.Result)
			case "agy-step-5-tc-0":
				step6Result = b.Result
			case "agy-step-1-tc-0":
				t.Fatalf("unmatched step-1-tc-0 stole another call's result: %+v", b.Result)
			}
		}
		if b.Kind == BlockUsage && b.UID == "agy-step-1" {
			lastStep1Usage = b.Usage
		}
	}
	if len(step3Results) != 2 || step3Results[0].IsError != nil || step3Results[1].ExitCode == nil || *step3Results[1].ExitCode != 0 {
		t.Fatalf("non-terminal + terminal GENERIC pairing wrong: %+v", step3Results)
	}
	if step6Result == nil || step6Result.ExitCode == nil || *step6Result.ExitCode != 1 || step6Result.IsError == nil || !*step6Result.IsError {
		t.Fatalf("step 5 result pairing wrong: %+v", step6Result)
	}
	if lastStep1Usage == nil || lastStep1Usage.Output == nil || *lastStep1Usage.Output != 95 || lastStep1Usage.Thinking == nil || *lastStep1Usage.Thinking != 15 {
		t.Fatalf("step 1 rewritten after flush lost thinking in Output: %+v", lastStep1Usage)
	}
}

func TestOpenCodeReasoningOutputSyntheticUserPartsAndAssistantError(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"opencode_session_init","id":"ses_oc_fix","directory":"/repo","time_created":1000}`,
		`{"type":"opencode_session_meta","id":"ses_oc_fix","title":"Updated Title","version":"2.6.1","model":"gpt-5","time_updated":2500}`,
		`{"type":"opencode_message","id":"m_user","session_id":"ses_oc_fix","time_created":1000,"data":{"role":"user"}}`,
		`{"type":"opencode_part","id":"p_real","message_id":"m_user","session_id":"ses_oc_fix","time_created":1000,"data":{"type":"text","text":"please inspect main.go"}}`,
		`{"type":"opencode_part","id":"p_syn","message_id":"m_user","session_id":"ses_oc_fix","time_created":1001,"data":{"type":"text","synthetic":true,"text":"Called the Read tool with file contents: SECRET"}}`,
		`{"type":"opencode_message","id":"m_asst","session_id":"ses_oc_fix","time_created":1500,"data":{"role":"assistant","modelID":"gpt-5","tokens":{"input":100,"output":94,"reasoning":2744}}}`,
		`{"type":"opencode_message","id":"m_err","session_id":"ses_oc_fix","time_created":2000,"data":{"role":"assistant","modelID":"gpt-5","error":{"name":"APIError","data":{"message":"rate limit exceeded"}}}}`,
	}, "\n") + "\n"

	blocks, _, err := DecodeAll(strings.NewReader(input), Options{File: "opencode/session.jsonl", Kind: "opencode"})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	var userTexts []string
	var sawSyntheticTool, sawAsstErr bool
	var meta *SessionMetaBlock
	var usage *UsageBlock
	for _, b := range blocks {
		switch b.Kind {
		case BlockSessionMeta:
			meta = b.Meta
		case BlockUserProse:
			userTexts = append(userTexts, b.Text)
		case BlockUsage:
			usage = b.Usage
		case BlockSystem:
			if b.RawType == "opencode_part/text/synthetic" {
				if b.Role != RoleTool {
					t.Fatalf("synthetic part role = %q, want %q", b.Role, RoleTool)
				}
				sawSyntheticTool = true
			}
			if b.RawType == "opencode_message/assistant_error" && strings.Contains(b.Text, "rate limit exceeded") {
				sawAsstErr = true
			}
		}
	}
	if meta == nil || meta.Title != "Updated Title" || meta.HarnessVersion != "2.6.1" {
		t.Fatalf("opencode_session_meta not merged: %+v", meta)
	}
	if len(userTexts) != 1 || userTexts[0] != "please inspect main.go" {
		t.Fatalf("synthetic part leaked into BlockUserProse: %v", userTexts)
	}
	if !sawSyntheticTool {
		t.Fatalf("expected synthetic part to emit BlockSystem with RoleTool")
	}
	if usage == nil || usage.Output == nil || *usage.Output != 2838 || usage.Thinking == nil || *usage.Thinking != 2744 {
		t.Fatalf("opencode usage = %+v, want Output=2838 (94+2744) Thinking=2744", usage)
	}
	if !sawAsstErr {
		t.Fatalf("assistant error-only message was dropped")
	}
}

func TestClaudeMultiRecordMessageUIDsAndDeferredSessionMeta(t *testing.T) {
	// Leading metadata-less records must NOT prematurely lock in empty
	// BlockSessionMeta, and multi-record assistant blocks sharing message.id
	// must get distinct UIDs (c12550, c12558).
	input := strings.Join([]string{
		`{"type":"file-history-snapshot","timestamp":"2026-12-25T10:00:00Z"}`,
		`{"type":"assistant","uuid":"u1","timestamp":"2026-12-25T10:00:01Z","cwd":"/work/app","gitBranch":"feat/y","version":"2.1.0","message":{"id":"msg_shared","model":"claude-sonnet","content":[{"type":"thinking","thinking":"first thought"}]}}`,
		`{"type":"assistant","uuid":"u2","timestamp":"2026-12-25T10:00:02Z","cwd":"/work/app","message":{"id":"msg_shared","model":"claude-sonnet","content":[{"type":"text","text":"first prose"}]}}`,
		`{"type":"assistant","uuid":"u3","timestamp":"2026-12-25T10:00:03Z","cwd":"/work/app","message":{"id":"msg_shared","model":"claude-sonnet","content":[{"type":"tool_use","id":"tu_1","name":"Read","input":{"file_path":"a.go"}}]}}`,
		`{"type":"assistant","uuid":"u4","timestamp":"2026-12-25T10:00:04Z","cwd":"/work/app","message":{"id":"msg_shared","model":"claude-sonnet","content":[{"type":"thinking","thinking":"second thought"}]}}`,
		`{"type":"assistant","uuid":"u5","timestamp":"2026-12-25T10:00:05Z","cwd":"/work/app","message":{"id":"msg_shared","model":"claude-sonnet","content":[{"type":"text","text":"second prose"}]}}`,
	}, "\n") + "\n"

	blocks, _, err := DecodeAll(strings.NewReader(input), Options{File: "main", Kind: "main", RawSession: "sess-claude-1"})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	var meta *SessionMetaBlock
	seenUID := map[string]bool{}
	var txtUIDs, thinkUIDs []string
	for _, b := range blocks {
		if b.Kind == BlockSessionMeta {
			meta = b.Meta
			continue
		}
		if seenUID[b.UID] {
			t.Fatalf("duplicate block UID %q in multi-record assistant message", b.UID)
		}
		seenUID[b.UID] = true
		if b.Kind == BlockAssistantProse {
			txtUIDs = append(txtUIDs, b.UID)
		}
		if b.Kind == BlockThinking {
			thinkUIDs = append(thinkUIDs, b.UID)
		}
	}
	if meta == nil || meta.Cwd != "/work/app" || meta.GitBranch != "feat/y" || meta.HarnessVersion != "2.1.0" {
		t.Fatalf("meta = %+v, want cwd/branch/version populated past leading snapshot line", meta)
	}
	if len(txtUIDs) != 2 || len(thinkUIDs) != 2 {
		t.Fatalf("txtUIDs=%v thinkUIDs=%v, want 2 each", txtUIDs, thinkUIDs)
	}

	// Stream with ONLY metadata-less records still emits fallback meta at EOF.
	onlySnap := `{"type":"file-history-snapshot","timestamp":"2026-12-25T10:00:00Z"}` + "\n"
	snapBlocks, _, err := DecodeAll(strings.NewReader(onlySnap), Options{File: "main", Kind: "main", RawSession: "sess-fallback"})
	if err != nil {
		t.Fatalf("DecodeAll fallback: %v", err)
	}
	if len(snapBlocks) != 1 || snapBlocks[0].Kind != BlockSessionMeta || snapBlocks[0].Meta.CanonicalSession != "sess-fallback" {
		t.Fatalf("fallback meta blocks = %+v", snapBlocks)
	}
}

func TestDetectHarnessSubagentsPrecedence(t *testing.T) {
	// Claude subagents under subagents/ always belong to Claude even if their
	// agentType/kind is named after another harness (c12556).
	for _, kind := range []string{"codex", "opencode", "antigravity", "antigravity_subagent", "codex_subagent", "opencode_subagent"} {
		if got := DetectHarness("subagents/agent-1.jsonl", kind, nil); got != HarnessClaude {
			t.Fatalf("DetectHarness(subagents/agent-1.jsonl, %q) = %q, want claude", kind, got)
		}
		if got := detectHarnessStrict("subagents/agent-1.jsonl", kind, nil); got != HarnessClaude {
			t.Fatalf("detectHarnessStrict(subagents/agent-1.jsonl, %q) = %q, want claude", kind, got)
		}
	}
	if got := DetectHarness("custom-codex.jsonl", "codex", nil); got != HarnessCodex {
		t.Fatalf("DetectHarness(custom-codex.jsonl, codex) = %q, want codex", got)
	}
}

func TestClaudeSidechainSystemAttachmentBranchAndMultiBlockResultBytes(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"system","subtype":"compact_boundary","uuid":"sys-1","isSidechain":true,"agentId":"sub-1","timestamp":"2026-12-25T10:00:00Z"}`,
		`{"type":"attachment","uuid":"att-1","isSidechain":true,"agentId":"sub-1","timestamp":"2026-12-25T10:00:01Z","attachment":{"type":"invoked_skills","skills":[{"name":"tdd","content":"hello"}]}}`,
		`{"type":"attachment","uuid":"att-2","isSidechain":true,"agentId":"sub-1","timestamp":"2026-12-25T10:00:02Z","attachment":{"type":"file","filename":"notes.md"}}`,
		`{"type":"user","uuid":"u-res","timestamp":"2026-12-25T10:00:03Z","cwd":"/work/app","gitBranch":"feat/wire","message":{"content":[{"type":"tool_result","tool_use_id":"tu-multi","content":[{"type":"text","text":"line1"},{"type":"text","text":"line2"}]}]}}`,
	}, "\n") + "\n"

	blocks, _, err := DecodeAll(strings.NewReader(input), Options{File: "main", Kind: "main", RawSession: "sess-claude-side"})
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	var sysCount int
	var gotResult *Block
	for i := range blocks {
		b := &blocks[i]
		if b.Kind == BlockSystem {
			sysCount++
			if !b.Sidechain {
				t.Fatalf("system/attachment block %q (%s) has Sidechain=false, want true", b.UID, b.RawType)
			}
		}
		if b.Kind == BlockToolResult {
			gotResult = b
		}
	}
	if sysCount != 3 {
		t.Fatalf("system/attachment blocks = %d, want 3", sysCount)
	}
	if gotResult == nil || gotResult.Result == nil {
		t.Fatalf("missing BlockToolResult")
	}
	if gotResult.GitBranch != "feat/wire" {
		t.Fatalf("tool_result GitBranch = %q, want feat/wire", gotResult.GitBranch)
	}
	const wantText = "line1\nline2"
	if gotResult.Result.Output != wantText {
		t.Fatalf("tool_result Output = %q, want %q", gotResult.Result.Output, wantText)
	}
	if gotResult.Result.OutputBytes == nil || *gotResult.Result.OutputBytes != int64(len(wantText)) {
		t.Fatalf("tool_result OutputBytes = %v, want %d", gotResult.Result.OutputBytes, len(wantText))
	}
}
