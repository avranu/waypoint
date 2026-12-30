package transcript

import (
	"strings"
	"testing"
)

func TestParseForHarnessMultiHarnessFacts(t *testing.T) {
	t.Run("antigravity", func(t *testing.T) {
		raw := strings.Join([]string{
			`{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-25T10:00:00Z","content":"fix bug"}`,
			`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:01Z","model":"gemini-4-neon-high","input_tokens":500,"output_tokens":20,"tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go test ./...\""}}]}`,
			`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:02Z","model":"gemini-4-neon-high","input_tokens":1000,"cache_read_tokens":200,"output_tokens":80,"thinking_tokens":20,"tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go test ./...\""}},{"name":"read_file","args":{"Path":"\"/home/u/.gemini/config/skills/pr-workflow/SKILL.md\""}},{"name":"edit_file","args":{"Path":"\"/repo/foo_test.go\""}}]}`,
			`{"step_index":2,"type":"COMMAND_STATUS","status":"DONE","created_at":"2026-12-25T10:00:05Z","exit_code":0,"output":"ok"}`,
		}, "\n") + "\n"
		res, err := ParseForHarness(strings.NewReader(raw), "antigravity/transcript_full.jsonl", "antigravity", "agy-conv1")
		if err != nil {
			t.Fatalf("ParseForHarness: %v", err)
		}
		if res.Meta == nil || res.Meta.Harness != "antigravity" || res.Meta.CanonicalSession != "conv1" {
			t.Fatalf("meta = %+v", res.Meta)
		}
		if len(res.Turns) != 1 || len(res.ModelCalls) != 1 || len(res.ToolCalls) != 3 || len(res.Injected) != 1 {
			t.Fatalf("counts: turns=%d models=%d tools=%d injected=%d", len(res.Turns), len(res.ModelCalls), len(res.ToolCalls), len(res.Injected))
		}
		if res.ToolCalls[0].Tool != "Bash" || res.ToolCalls[0].ExitCode == nil || *res.ToolCalls[0].ExitCode != 0 {
			t.Fatalf("tool[0] = %+v", res.ToolCalls[0])
		}
		if res.ToolCalls[2].Tool != "Edit" || res.ToolCalls[2].IsTest == nil || !*res.ToolCalls[2].IsTest {
			t.Fatalf("tool[2] = %+v", res.ToolCalls[2])
		}
		if res.Injected[0].Kind != "skill" || res.Injected[0].Name == nil || *res.Injected[0].Name != "pr-workflow" {
			t.Fatalf("injected[0] = %+v", res.Injected[0])
		}
	})

	t.Run("codex", func(t *testing.T) {
		raw := strings.Join([]string{
			`{"type":"session_meta","timestamp":"2026-12-25T10:00:00Z","payload":{"id":"019d792c-3d21-7a91-b3c1-445566778899","cwd":"/repo","source":{"subagent":{"parent_thread_id":"p1"}}}}`,
			`{"type":"turn_context","timestamp":"2026-12-25T10:00:01Z","payload":{"cwd":"/repo","model":"gpt-5.4"}}`,
			`{"type":"response_item","timestamp":"2026-12-25T10:00:02Z","payload":{"type":"message","role":"user","content":"check repo"}}`,
			`{"type":"response_item","timestamp":"2026-12-25T10:00:03Z","payload":{"type":"function_call","call_id":"c1","name":"exec_command","arguments":"{\"cmd\":\"echo hi > out.txt\"}"}}`,
			`{"type":"response_item","timestamp":"2026-12-25T10:00:04Z","payload":{"type":"function_call_output","call_id":"c1","output":"Process exited with code 0\nOutput:\n"}}`,
			`{"type":"event_msg","timestamp":"2026-12-25T10:00:05Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":400,"output_tokens":50}}}}`,
		}, "\n") + "\n"
		res, err := ParseForHarness(strings.NewReader(raw), "codex/main.jsonl", "codex", "codex-rollout-2026-12-25-019d792c-3d21-7a91-b3c1-445566778899")
		if err != nil {
			t.Fatalf("ParseForHarness: %v", err)
		}
		if res.Meta == nil || !res.Meta.IsSubagent || res.Meta.CanonicalSession != "019d792c-3d21-7a91-b3c1-445566778899" {
			t.Fatalf("meta = %+v", res.Meta)
		}
		if len(res.ModelCalls) != 1 || len(res.ToolCalls) != 1 || res.ToolCalls[0].Tool != "Bash" || res.ToolCalls[0].ShellWrite == nil || !*res.ToolCalls[0].ShellWrite {
			t.Fatalf("codex facts: models=%+v tools=%+v", res.ModelCalls, res.ToolCalls)
		}
	})

	t.Run("opencode_delta", func(t *testing.T) {
		raw := strings.Join([]string{
			`{"type":"opencode_session_init","id":"ses_9","parent_id":"ses_0","directory":"/repo","time_created":1000}`,
			`{"type":"opencode_message","id":"m1","session_id":"ses_9","time_created":1000,"time_updated":1000,"data":{"role":"user"}}`,
			`{"type":"opencode_part","id":"p1","message_id":"m1","session_id":"ses_9","time_created":1000,"time_updated":1000,"data":{"type":"text","text":"load skill"}}`,
			`{"type":"opencode_message","id":"m2","session_id":"ses_9","time_created":1100,"time_updated":1200,"data":{"role":"assistant","modelID":"gpt-5","tokens":{"input":200,"output":30}}}`,
			`{"type":"opencode_part","id":"p2","message_id":"m2","session_id":"ses_9","time_created":1100,"time_updated":1150,"data":{"type":"tool","tool":"skill","state":{"status":"running","input":{"name":"run-tests"}}}}`,
			`{"type":"opencode_part","id":"p2","message_id":"m2","session_id":"ses_9","time_created":1100,"time_updated":1200,"data":{"type":"tool","tool":"skill","state":{"status":"completed","input":{"name":"run-tests"},"output":"loaded"}}}`,
		}, "\n") + "\n"
		res, err := ParseForHarness(strings.NewReader(raw), "opencode/session.jsonl", "opencode_subagent", "opencode-ses_9")
		if err != nil {
			t.Fatalf("ParseForHarness: %v", err)
		}
		if res.Meta == nil || !res.Meta.IsSubagent || res.Meta.CanonicalSession != "ses_9" {
			t.Fatalf("meta = %+v", res.Meta)
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0].Tool != "Skill" || len(res.Injected) != 1 || *res.Injected[0].Name != "run-tests" {
			t.Fatalf("opencode facts: tools=%+v injected=%+v", res.ToolCalls, res.Injected)
		}
	})

	t.Run("duplicate_usage_preserves_fields_and_recomputes_context", func(t *testing.T) {
		// Step 1 flushes when step 2 arrives, then another record for step 1 arrives
		// (emitting a duplicate BlockUsage with the same UID "agy-usage-1"):
		// non-nil fields update, omitted/nil fields (thinking_tokens) are preserved,
		// and Context is recomputed from merged Input + CacheRead + CacheWrite (c12355).
		raw := strings.Join([]string{
			`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:01Z","model":"gemini-4-neon-high","input_tokens":500,"cache_read_tokens":100,"output_tokens":20,"thinking_tokens":15}`,
			`{"step_index":2,"type":"USER_INPUT","created_at":"2026-12-25T10:00:02Z","content":"continue"}`,
			`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:03Z","model":"gemini-4-neon-high","input_tokens":1000,"cache_read_tokens":250,"output_tokens":80}`,
		}, "\n") + "\n"
		res, err := ParseForHarness(strings.NewReader(raw), "antigravity/transcript_full.jsonl", "antigravity", "agy-dup-usage")
		if err != nil {
			t.Fatalf("ParseForHarness: %v", err)
		}
		if len(res.ModelCalls) != 1 {
			t.Fatalf("expected 1 deduplicated model call, got %d: %+v", len(res.ModelCalls), res.ModelCalls)
		}
		mc := res.ModelCalls[0]
		if mc.Input == nil || *mc.Input != 1000 || mc.CacheRead == nil || *mc.CacheRead != 250 || mc.Output == nil || *mc.Output != 95 {
			t.Fatalf("merged token fields wrong: %+v (want Input=1000, CacheRead=250, Output=95=80+15)", mc)
		}
		if mc.Thinking == nil || *mc.Thinking != 15 {
			t.Fatalf("earlier Thinking was clobbered by nil duplicate field: %+v", mc)
		}
		if mc.Context == nil || *mc.Context != 1250 {
			t.Fatalf("Context = %v, want 1250 (1000 input + 250 cache_read)", mc.Context)
		}
	})

	t.Run("duplicate_tool_use_id_dedupes_and_attaches_result", func(t *testing.T) {
		raw := strings.Join([]string{
			`{"type":"response_item","timestamp":"2026-12-25T10:00:01Z","payload":{"type":"function_call","call_id":"dup-call-1","name":"exec_command","arguments":"{\"cmd\":\"echo one\"}"}}`,
			`{"type":"response_item","timestamp":"2026-12-25T10:00:02Z","payload":{"type":"function_call","call_id":"dup-call-1","name":"exec_command","arguments":"{\"cmd\":\"echo one\"}"}}`,
			`{"type":"response_item","timestamp":"2026-12-25T10:00:03Z","payload":{"type":"function_call_output","call_id":"dup-call-1","output":"Process exited with code 0\nOutput:\none"}}`,
		}, "\n") + "\n"
		res, err := ParseForHarness(strings.NewReader(raw), "codex/main.jsonl", "codex", "codex-dup-tool")
		if err != nil {
			t.Fatalf("ParseForHarness: %v", err)
		}
		if len(res.ToolCalls) != 1 {
			t.Fatalf("expected 1 deduplicated tool call, got %d: %+v", len(res.ToolCalls), res.ToolCalls)
		}
		if res.ToolCalls[0].ExitCode == nil || *res.ToolCalls[0].ExitCode != 0 {
			t.Fatalf("result not attached to deduplicated tool call: %+v", res.ToolCalls[0])
		}
	})

	t.Run("subagent_prompts_excluded_from_fact_turns", func(t *testing.T) {
		// Non-Claude subagent user prompts must NOT be recorded as 'human' turns
		// in res.Turns (matching Claude Code's user/sidechain_prompt; 6229.12).
		agySub := `{"step_index":1,"type":"USER_INPUT","created_at":"2026-12-25T10:00:01Z","content":"subagent brief"}` + "\n"
		resAgy, err := ParseForHarness(strings.NewReader(agySub), "antigravity/transcript_full.jsonl", "antigravity_subagent", "agy-sub-turn")
		if err != nil {
			t.Fatalf("ParseForHarness(agy subagent): %v", err)
		}
		if len(resAgy.Turns) != 0 || resAgy.Ignored["user/sidechain_prompt"] != 1 {
			t.Fatalf("agy subagent turns=%d ignored=%+v, want 0 turns and 1 sidechain_prompt", len(resAgy.Turns), resAgy.Ignored)
		}

		codexSub := strings.Join([]string{
			`{"type":"session_meta","timestamp":"2026-12-25T10:00:00Z","payload":{"id":"019d792c-3d21-7a91-b3c1-445566770002","source":{"subagent":{"thread_spawn":{"parent_thread_id":"p1"}}}}}`,
			`{"type":"response_item","timestamp":"2026-12-25T10:00:01Z","payload":{"type":"message","role":"user","content":"subagent task"}}`,
		}, "\n") + "\n"
		resCodex, err := ParseForHarness(strings.NewReader(codexSub), "codex/main.jsonl", "codex", "codex-019d792c-3d21-7a91-b3c1-445566770002")
		if err != nil {
			t.Fatalf("ParseForHarness(codex subagent): %v", err)
		}
		if len(resCodex.Turns) != 0 || resCodex.Ignored["user/sidechain_prompt"] != 1 {
			t.Fatalf("codex subagent turns=%d ignored=%+v, want 0 turns and 1 sidechain_prompt", len(resCodex.Turns), resCodex.Ignored)
		}

		ocSub := strings.Join([]string{
			`{"type":"opencode_session_init","id":"ses_sub_t","parent_id":"ses_root_t","time_created":1000}`,
			`{"type":"opencode_message","id":"m1","session_id":"ses_sub_t","time_created":1000,"data":{"role":"user","text":"subagent prompt"}}`,
		}, "\n") + "\n"
		resOC, err := ParseForHarness(strings.NewReader(ocSub), "opencode/session.jsonl", "opencode", "opencode-ses_sub_t")
		if err != nil {
			t.Fatalf("ParseForHarness(opencode subagent): %v", err)
		}
		if len(resOC.Turns) != 0 || resOC.Ignored["user/sidechain_prompt"] != 1 {
			t.Fatalf("opencode subagent turns=%d ignored=%+v, want 0 turns and 1 sidechain_prompt", len(resOC.Turns), resOC.Ignored)
		}
	})

	t.Run("codex_cached_input_dedupe_and_synthetic_turns", func(t *testing.T) {
		// Proves Codex cached_input_tokens is not double-counted in Context,
		// duplicate token_count refreshes do not create extra ModelCalls, and
		// Codex injected user context / OpenCode synthetic user parts do not
		// inflate fact_turns (c12540, c12541, c12552, c12555).
		codexRaw := strings.Join([]string{
			`{"type":"session_meta","timestamp":"2026-12-25T10:00:00Z","payload":{"id":"019d792c-3d21-7a91-b3c1-445566770055","cwd":"/repo"}}`,
			`{"type":"turn_context","timestamp":"2026-12-25T10:00:01Z","payload":{"model":"gpt-5.4"}}`,
			`{"type":"response_item","timestamp":"2026-12-25T10:00:02Z","payload":{"type":"message","role":"user","content":"<environment_context><cwd>/repo</cwd></environment_context>"}}`,
			`{"type":"response_item","timestamp":"2026-12-25T10:00:03Z","payload":{"type":"message","role":"user","content":"fix the bug"}}`,
			`{"type":"event_msg","timestamp":"2026-12-25T10:00:04Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":800,"cached_input_tokens":200,"output_tokens":50},"total_token_usage":{"input_tokens":800,"cached_input_tokens":200,"output_tokens":50}}}}`,
			`{"type":"event_msg","timestamp":"2026-12-25T10:00:05Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":800,"cached_input_tokens":200,"output_tokens":50},"total_token_usage":{"input_tokens":800,"cached_input_tokens":200,"output_tokens":50}}}}`,
		}, "\n") + "\n"
		res, err := ParseForHarness(strings.NewReader(codexRaw), "codex/main.jsonl", "codex", "codex-019d792c-3d21-7a91-b3c1-445566770055")
		if err != nil {
			t.Fatalf("ParseForHarness(codex): %v", err)
		}
		if len(res.Turns) != 1 {
			t.Fatalf("codex turns = %d, want 1 (injected context excluded)", len(res.Turns))
		}
		if len(res.ModelCalls) != 1 {
			t.Fatalf("codex model calls = %d, want 1 (duplicate token_count skipped)", len(res.ModelCalls))
		}
		mc := res.ModelCalls[0]
		if *mc.Input != 600 || *mc.CacheRead != 200 || *mc.Context != 800 {
			t.Fatalf("codex call = (in=%d cr=%d ctx=%d), want (600, 200, 800)", *mc.Input, *mc.CacheRead, *mc.Context)
		}

		ocRaw := strings.Join([]string{
			`{"type":"opencode_session_init","id":"ses_syn_turn","time_created":1000}`,
			`{"type":"opencode_message","id":"m1","session_id":"ses_syn_turn","time_created":1000,"data":{"role":"user"}}`,
			`{"type":"opencode_part","id":"p1","message_id":"m1","session_id":"ses_syn_turn","time_created":1000,"data":{"type":"text","synthetic":true,"text":"Called the Read tool"}}`,
			`{"type":"opencode_part","id":"p2","message_id":"m1","session_id":"ses_syn_turn","time_created":1001,"data":{"type":"text","text":"human prompt"}}`,
		}, "\n") + "\n"
		resOC, err := ParseForHarness(strings.NewReader(ocRaw), "opencode/session.jsonl", "opencode", "opencode-ses_syn_turn")
		if err != nil {
			t.Fatalf("ParseForHarness(opencode): %v", err)
		}
		if len(resOC.Turns) != 1 {
			t.Fatalf("opencode turns = %d, want 1 (synthetic part excluded)", len(resOC.Turns))
		}
	})
}
