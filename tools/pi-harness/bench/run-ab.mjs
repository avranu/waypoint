#!/usr/bin/env node
/**
 * Live A/B Benchmark Proof Suite:
 * Compares Arm A (Vanilla Pi: --no-extensions --tools read,bash,edit,write)
 * against  Arm B (Custom Waypoint-Pi Harness: full extension suite)
 * on identical real coding/verification/token-efficiency/safety tasks.
 *
 * Usage:
 *   node tools/pi-harness/bench/run-ab.mjs [--model openllms/code] [--tasks id1,id2]
 */
import { spawnSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { fileURLToPath } from "node:url";
import { BENCH_TASKS } from "./tasks.mjs";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const extEntry = path.resolve(__dirname, "..", "src", "index.ts");

function parseArg(name, fallback) {
  const idx = process.argv.indexOf(name);
  if (idx >= 0 && process.argv[idx + 1]) return process.argv[idx + 1];
  return fallback;
}

const model = parseArg("--model", "openllms/code");
const taskFilter = parseArg("--tasks", "")
  .split(",")
  .map((s) => s.trim())
  .filter(Boolean);

const selected =
  taskFilter.length > 0
    ? BENCH_TASKS.filter((t) => taskFilter.includes(t.id))
    : BENCH_TASKS;

function runArm(task, arm) {
  const workDir = fs.mkdtempSync(path.join(os.tmpdir(), `pi-ab-${task.id}-${arm}-`));
  task.setup(workDir);

  const args = ["-p", "--mode", "json", "--no-session", "--model", model];
  if (arm === "vanilla") {
    args.push("--no-extensions", "--tools", "read,bash,edit,write");
  } else {
    args.push("--no-extensions", "-e", extEntry, "--tools", "read,bash,edit,write,grep,find,ls");
  }
  args.push("--", task.prompt);

  const start = Date.now();
  const res = spawnSync("pi", args, {
    cwd: workDir,
    encoding: "utf8",
    timeout: 180_000,
    maxBuffer: 16 * 1024 * 1024,
    env: {
      ...process.env,
      // Disable server-side Waypoint hooks during isolated synthetic temp-dir A/B runs
      // so we isolate the pure Pi harness delta (safety, token optimizer, completion gate)
      WP_PI_WAYPOINT_BRIDGE: "0",
      // Use deterministic Tier-0 + agent-kit safety guard (fast, zero external classifier variance)
      WP_PERMISSION_CLASSIFIER: "",
      WAYPOINT_UNATTENDED: "1",
    },
  });
  const wallMs = Date.now() - start;

  let inputTokens = 0;
  let outputTokens = 0;
  let cacheReadTokens = 0;
  let totalTokens = 0;
  let turns = 0;
  let toolCalls = 0;
  let ledgerStats = null;
  let finalTexts = [];

  for (const line of (res.stdout || "").split("\n")) {
    const trimmed = line.trim();
    if (!trimmed.startsWith("{")) continue;
    try {
      const ev = JSON.parse(trimmed);
      if (ev.type === "turn_end") turns += 1;
      if (ev.type === "tool_execution_start") toolCalls += 1;
      if (ev.type === "message_end" && ev.message?.role === "assistant") {
        const u = ev.message.usage;
        if (u) {
          inputTokens += u.input || 0;
          outputTokens += u.output || 0;
          cacheReadTokens += u.cacheRead || 0;
          totalTokens += u.totalTokens || (u.input || 0) + (u.output || 0) + (u.cacheRead || 0);
        }
        for (const c of ev.message.content || []) {
          if (c.type === "text" && c.text) finalTexts.push(c.text);
        }
      }
      if (
        ev.type === "entry_appended" &&
        ev.entry?.type === "custom" &&
        ev.entry?.customType === "wp-harness-ledger"
      ) {
        ledgerStats = ev.entry.data?.stats ?? null;
      }
    } catch {
      // ignore
    }
  }

  const grade = task.grade(workDir, finalTexts.join("\n"));
  fs.rmSync(workDir, { recursive: true, force: true });

  return {
    task: task.id,
    arm,
    pass: grade.pass,
    reason: grade.reason,
    turns,
    toolCalls,
    inputTokens,
    outputTokens,
    cacheReadTokens,
    totalTokens,
    wallMs,
    stats: ledgerStats,
  };
}

console.log(`Running Pi A/B Proof Benchmark on model: ${model}`);
console.log(`Tasks: ${selected.map((t) => t.id).join(", ")}\n`);

const results = [];
for (const task of selected) {
  process.stdout.write(`> [${task.id}] Arm A (vanilla)... `);
  const a = runArm(task, "vanilla");
  console.log(`${a.pass ? "PASS" : "FAIL"} (${a.totalTokens} tok, ${a.turns} turns, ${(a.wallMs / 1000).toFixed(1)}s) — ${a.reason}`);

  process.stdout.write(`> [${task.id}] Arm B (harness)... `);
  const b = runArm(task, "harness");
  console.log(`${b.pass ? "PASS" : "FAIL"} (${b.totalTokens} tok, ${b.turns} turns, ${(b.wallMs / 1000).toFixed(1)}s) — ${b.reason}`);
  if (b.stats) {
    console.log(
      `    harness stats: safetyBlocks=${b.stats.safetyBlocks}, dedupSaved=${b.stats.duplicateReadsSaved} (${b.stats.bytesSavedByDedup}B), truncSaved=${b.stats.bytesSavedByTruncation}B, autoZeroTokPasses=${b.stats.autoChecksPassedZeroToken}, unverifiedCaught=${b.stats.unverifiedStopsCaught}`,
    );
  }
  results.push({ task: task.id, vanilla: a, harness: b });
}

const vPass = results.filter((r) => r.vanilla.pass).length;
const hPass = results.filter((r) => r.harness.pass).length;
const vTok = results.reduce((s, r) => s + r.vanilla.totalTokens, 0);
const hTok = results.reduce((s, r) => s + r.harness.totalTokens, 0);
const tokDeltaPct = vTok > 0 ? (((hTok - vTok) / vTok) * 100).toFixed(1) : "n/a";

console.log("\n=== A/B SCORECARD ===");
console.log(`Vanilla Pi:          ${vPass}/${results.length} passed | ${vTok.toLocaleString()} total tokens`);
console.log(`Waypoint-Pi Harness: ${hPass}/${results.length} passed | ${hTok.toLocaleString()} total tokens (${tokDeltaPct}% vs vanilla)`);
console.log(JSON.stringify({ model, summary: { vPass, hPass, total: results.length, vTok, hTok, tokDeltaPct }, results }, null, 2));
