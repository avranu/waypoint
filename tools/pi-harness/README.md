# Waypoint-Pi Custom Harness (`tools/pi-harness`)

A custom, token-efficient, verification-enforcing coding-agent harness built on **`@earendil-works/pi-coding-agent` 1.12+** that unifies Claude, Gemini, Codex, DeepSeek, Muse Ember, and local Qwen4 models behind a single consistent workflow integrated with Waypoint, `pre_tool_guard.py`, `agent-kit`, and `wp-chat` (T3 Code).

## Architecture

| Module | Responsibility |
| --- | --- |
| `src/safety-guard.ts` | Tier-0 deterministic guardrails (<1ms), `agent-kit` protected paths & bounded background loops, unattended web-search soft redirect, deny-loop recovery, and full `pre_tool_guard.py` Tier-1/Tier-2 classifier bridge (passing verified human-only prompts). |
| `src/token-optimizer.ts` | Smart duplicate-read deduplication (passes short outputs `<1.2 KB` verbatim; stubs unchanged repeated large reads with high-trust head/tail/hash anchors; auto-invalidates on edits), error-preserving head/tail output budgeting with `/tmp` full-log spill, cache-aware durable `context_edit` pruning of superseded outputs, and progressive-disclosure nudges (probe streak, raw search chain, single-tool batching, post-pass over-verification). |
| `src/evidence-ledger.ts` | Zero-token deterministic ledger persisted into Pi session JSONL tracking reads, edits, commands, exit codes, tree fingerprints, verified facts, dead ends, and verification receipts. |
| `src/completion-verifier.ts` | `agent_before_settle` completion gate: runs deterministic scoped checks (`.waypoint/verify`, Go/TS/Python/Rust) in TypeScript FIRST (0 LLM tokens when passing), wakes the agent WITH exact failure output when failing, catches false "tests pass" claims and diff hygiene issues, plus `verify_work`, `independent_verify` (blind read-only cross-verifier), and `wp_code` tools. |
| `src/waypoint-bridge.ts` | Full `wp hook run --harness pi` lifecycle bridge (`SessionStart`, `UserPromptSubmit`, `/wp`+`/do`+`/ralph`+`/keep` slash commands, `PreToolUse`, `PostToolUse`, `PostCompact`, `PostModelSwitch`, `Stop` with `last_assistant_message`, `SessionEnd`) with cache-preserving `systemPromptOptions.sections` injection. |
| `src/smart-compaction.ts` | Preserves original goal, task key, modified files, verified assumptions, and failed approaches/dead ends across compaction without extra LLM calls. |
| `src/model-profiles.ts` | Empirically tuned model-family profiles (`claude`, `gemini`, `deepseek`, `muse-ember`, `qwen`, `codex`) including `max_tokens` capping on local Qwen to prevent unbounded `<think>` timeouts. |

## Quick Start

```bash
# Install extension, model catalog, secret-free auth hooks, and settings into ~/.pi/agent/
node tools/pi-harness/scripts/install.mjs

# Run TypeScript typecheck & behavioral test suite
cd tools/pi-harness && npm run typecheck && npm test

# Run empirical A/B benchmark (Vanilla Pi vs Waypoint-Pi Harness)
node tools/pi-harness/bench/run-ab.mjs
```

## T3 Code (`wp-chat`) Compatibility

`tools/pi-harness` writes into `event.systemPromptOptions.sections.waypoint_harness` and `sections.waypoint_instructions`, composing cleanly alongside `wp-chat`'s `pi-t3-mcp-extension.ts` (`sections.wpc_orchestration`) with zero prompt-cache invalidation.
