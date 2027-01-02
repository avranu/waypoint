import assert from "node:assert/strict";
import * as os from "node:os";
import test from "node:test";
import { loadHarnessConfig } from "../src/config.ts";
import { EvidenceLedger } from "../src/evidence-ledger.ts";
import { detectModelFamily, getModelProfile } from "../src/model-profiles.ts";
import { buildCompactionEvidenceSummary } from "../src/smart-compaction.ts";
import { WaypointBridge, isWaypointSlashCommand } from "../src/waypoint-bridge.ts";

test("WaypointBridge delivers lifecycle hooks, slash stops, model switches, compaction epochs, and stop continuations", () => {
  const cwd = os.tmpdir();
  const cfg = loadHarnessConfig(cwd, { HOME: os.homedir() });
  const ledger = new EvidenceLedger();
  const calls: Array<{ kind: string; payload: Record<string, unknown> }> = [];

  const bridge = new WaypointBridge(cfg, ledger, (_bin, kind, payloadJson) => {
    const payload = JSON.parse(payloadJson) as Record<string, unknown>;
    calls.push({ kind, payload });
    if (payload.hook_event_name === "SessionStart") {
      return {
        status: 0,
        stdout: JSON.stringify({ additionalContext: "Project rule A" }),
        stderr: "",
      };
    }
    if (payload.hook_event_name === "UserPromptSubmit" && String(payload.prompt).startsWith("/wp")) {
      return {
        status: 0,
        stdout: JSON.stringify({ stop: true, stopReason: "Handled /wp status" }),
        stderr: "",
      };
    }
    if (kind === "stop") {
      return {
        status: 0,
        stdout: JSON.stringify({
          decision: "continue",
          reason: "Run wp loop verify-prompt before finishing.",
        }),
        stderr: "",
      };
    }
    return { status: 0, stdout: "{}", stderr: "" };
  });

  bridge.onSessionStart({
    sessionId: "pi-sess-1",
    cwd,
    source: "startup",
    model: "openllms/code",
  });
  assert.equal(bridge.consumePendingInstructions(), "Project rule A");

  assert.equal(isWaypointSlashCommand("/wp status"), true);
  assert.equal(isWaypointSlashCommand("/do WP-2033"), true);
  assert.equal(isWaypointSlashCommand("fix the bug"), false);

  const slashRep = bridge.onUserPrompt({
    sessionId: "pi-sess-1",
    cwd,
    prompt: "/wp status",
  });
  assert.equal(slashRep.stop, true);
  assert.equal(slashRep.stopReason, "Handled /wp status");

  bridge.onModelSwitch({
    sessionId: "pi-sess-1",
    cwd,
    toModel: "openllms-anthropic/claude-sonnet-5-5",
  });
  assert.ok(calls.some((c) => c.payload.hook_event_name === "PostModelSwitch"));

  bridge.onPostCompact({ sessionId: "pi-sess-1", cwd });
  assert.ok(calls.some((c) => c.payload.hook_event_name === "PostCompact"));
  assert.ok(
    calls.some(
      (c) =>
        c.payload.hook_event_name === "SessionStart" &&
        c.payload.source === "compact",
    ),
  );

  const stopRep = bridge.onStop({
    sessionId: "pi-sess-1",
    cwd,
    lastAssistantMessage: "Final summary text",
  });
  assert.equal(stopRep.decision, "continue");
  const stopCall = calls.find((c) => c.kind === "stop");
  assert.equal(stopCall?.payload.last_assistant_message, "Final summary text");
});

test("smart compaction preserves goal, task key, modified files, verified facts, and dead ends", () => {
  const ledger = new EvidenceLedger();
  ledger.setGoalIfEmpty("Implement WP-2033 Pi harness integration with verification");
  ledger.onTurnStart(1);
  ledger.recordFileModification("/repo/internal/harness/pi.go", "write");
  ledger.addVerifiedFact("Pi usage.output already includes reasoning tokens");
  ledger.addDeadEnd("Calling npm without --prefix tried writing /usr/local");

  const summary = buildCompactionEvidenceSummary(ledger);
  assert.match(summary, /WP-2033/);
  assert.match(summary, /internal\/harness\/pi\.go/);
  assert.match(summary, /already includes reasoning tokens/);
  assert.match(summary, /DO NOT REPEAT/);
  assert.match(summary, /writing \/usr\/local/);
});

test("model-profiles detects all target families and caps local Qwen max_tokens", () => {
  assert.equal(detectModelFamily("openllms-anthropic", "claude-sonnet-5-5"), "claude");
  assert.equal(detectModelFamily("antigravity", "gemini-4-neon"), "gemini");
  assert.equal(detectModelFamily("openllms", "opencode/deepseek-v4.1-flash-free"), "deepseek");
  assert.equal(detectModelFamily("opencode-go", "muse-ember-1.1"), "muse-ember");
  assert.equal(detectModelFamily("basalt-eshu", "qwen4-35b-a3b-abliterated"), "qwen");
  assert.equal(detectModelFamily("openai-codex", "gpt-5.3-codex"), "codex");

  const qwen = getModelProfile("basalt-eshu", "qwen4-35b-a3b-abliterated");
  assert.equal(qwen.maxOutputTokensCap, 6144);
  assert.equal(qwen.maxProbeStreak, 3);
});
