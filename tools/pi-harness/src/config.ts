import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import type { HarnessConfig } from "./types.ts";

function parseBool(val: string | undefined, fallback: boolean): boolean {
  if (val === undefined || val === "") return fallback;
  const v = val.trim().toLowerCase();
  if (v === "1" || v === "true" || v === "yes" || v === "on") return true;
  if (v === "0" || v === "false" || v === "no" || v === "off") return false;
  return fallback;
}

function parseIntOr(val: string | undefined, fallback: number, min = 0): number {
  if (!val) return fallback;
  const n = Number.parseInt(val, 10);
  if (!Number.isFinite(n) || n < min) return fallback;
  return n;
}

function resolveDefaultWpBin(home: string): string {
  const localWp = path.join(home, ".local", "bin", "wp");
  if (fs.existsSync(localWp)) return localWp;
  return "wp";
}

function resolveDefaultClassifierPath(home: string): string {
  return path.join(home, ".gemini", "config", "hooks", "pre_tool_guard.py");
}

function readJsonOverrides(filePath: string): Partial<HarnessConfig> {
  try {
    if (!fs.existsSync(filePath)) return {};
    const parsed = JSON.parse(fs.readFileSync(filePath, "utf8"));
    return parsed && typeof parsed === "object" ? (parsed as Partial<HarnessConfig>) : {};
  } catch {
    return {};
  }
}

export function loadHarnessConfig(
  cwd: string,
  env: NodeJS.ProcessEnv = process.env,
): HarnessConfig {
  const home = env.HOME || os.homedir();
  const agentDir = env.PI_CODING_AGENT_DIR || path.join(home, ".pi", "agent");
  const globalOverrides = readJsonOverrides(path.join(agentDir, "harness.json"));
  const projectOverrides = readJsonOverrides(path.join(cwd, ".pi", "harness.json"));
  const merged = { ...globalOverrides, ...projectOverrides };

  const classifierPath =
    env.WP_PERMISSION_CLASSIFIER ||
    merged.safetyClassifierPath ||
    resolveDefaultClassifierPath(home);

  const wpBin = env.WP_BIN || merged.wpBin || resolveDefaultWpBin(home);
  const unattended =
    parseBool(env.WAYPOINT_UNATTENDED, false) ||
    parseBool(env.WAYPOINT_RUNNER_JOB, false) ||
    Boolean(env.WAYPOINT_FOLLOWUP) ||
    Boolean(env.WP_TASK);
  const readOnly =
    parseBool(env.WAYPOINT_RUNNER_READ_ONLY, false) ||
    parseBool(env.WAYPOINT_RUNNER_READ_JOB, false);
  const guardOff = (env.WP_GUARD || "").trim().toLowerCase() === "off";

  return {
    wpBin,
    safetyClassifierPath: classifierPath,
    safetyClassifierEnabled: parseBool(
      env.WP_PI_SAFETY,
      merged.safetyClassifierEnabled ?? true,
    ),
    waypointBridgeEnabled: parseBool(
      env.WP_PI_WAYPOINT_BRIDGE,
      merged.waypointBridgeEnabled ?? true,
    ),
    tokenOptimizerEnabled: parseBool(
      env.WP_PI_TOKEN_OPTIMIZER,
      merged.tokenOptimizerEnabled ?? true,
    ),
    completionGateEnabled: parseBool(
      env.WP_PI_COMPLETION_GATE,
      merged.completionGateEnabled ?? true,
    ),
    smartCompactionEnabled: parseBool(
      env.WP_PI_SMART_COMPACTION,
      merged.smartCompactionEnabled ?? true,
    ),
    autoRunVerifyProbe: parseBool(
      env.WP_PI_AUTO_PROBE,
      merged.autoRunVerifyProbe ?? true,
    ),
    independentVerifyModel:
      env.WP_PI_VERIFIER_MODEL || merged.independentVerifyModel || undefined,
    unattended,
    readOnly,
    runnerJob: parseBool(env.WAYPOINT_RUNNER_JOB, false),
    guardOff,
    allowProtectedEdits:
      parseBool(env.WP_ALLOW_PROTECTED_EDITS, false) ||
      parseBool(env.CLAUDE_ALLOW_PROTECTED_EDITS, false),
    dedupMinBytes: parseIntOr(
      env.WP_PI_DEDUP_MIN_BYTES,
      merged.dedupMinBytes ?? 1200,
      200,
    ),
    maxToolOutputBytes: parseIntOr(
      env.WP_PI_MAX_OUTPUT_BYTES,
      merged.maxToolOutputBytes ?? 24000,
      4000,
    ),
    maxToolOutputLines: parseIntOr(
      env.WP_PI_MAX_OUTPUT_LINES,
      merged.maxToolOutputLines ?? 350,
      40,
    ),
    contextPruneAfterTurns: parseIntOr(
      env.WP_PI_PRUNE_AFTER_TURNS,
      merged.contextPruneAfterTurns ?? 6,
      2,
    ),
    contextPruneMinBytes: parseIntOr(
      env.WP_PI_PRUNE_MIN_BYTES,
      merged.contextPruneMinBytes ?? 6000,
      1000,
    ),
    completionMaxGateRetries: parseIntOr(
      env.WP_PI_COMPLETION_MAX_RETRIES,
      merged.completionMaxGateRetries ?? 3,
      1,
    ),
    denyLoopThreshold: parseIntOr(
      env.WP_PI_DENY_LOOP_THRESHOLD,
      merged.denyLoopThreshold ?? 3,
      2,
    ),
    spillDir:
      env.WP_PI_SPILL_DIR ||
      merged.spillDir ||
      path.join(os.tmpdir(), "pi-harness-out"),
  };
}
