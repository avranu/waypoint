import type { ModelFamily, ModelProfile } from "./types.ts";

export function detectModelFamily(
  provider?: string,
  modelId?: string,
): ModelFamily {
  const combined = `${provider ?? ""}/${modelId ?? ""}`.toLowerCase();
  if (combined.includes("claude") || combined.includes("anthropic") || combined.includes("sonnet") || combined.includes("opus") || combined.includes("haiku") || combined.includes("fable")) {
    return "claude";
  }
  if (combined.includes("gemini") || combined.includes("antigravity") || combined.includes("neon") || combined.includes("helium") || combined.includes("hydrogen")) {
    return "gemini";
  }
  if (combined.includes("deepseek")) {
    return "deepseek";
  }
  if (combined.includes("muse-ember") || combined.includes("muse_ember") || combined.includes("muse")) {
    return "muse-ember";
  }
  if (combined.includes("qwen") || combined.includes("basalt")) {
    return "qwen";
  }
  if (combined.includes("codex") || combined.includes("gpt-") || combined.includes("openai") || combined.includes("o3") || combined.includes("o4")) {
    return "codex";
  }
  return "generic";
}

const CORE_HARNESS_CONTRACT = [
  "## Waypoint-Pi Harness Contract",
  "- Batch independent reads/searches in one turn; prefer `wp_code` (or `wp code find` / `wp code show FILE:SYMBOL`) over dumping whole files.",
  "- Verify assumptions directly against current code and runtime output—never trust stale docs, comments, or prior summaries over actual code/tests.",
  "- After editing code, run scoped tests/checks (via `verify_work` or `wp testsum -- <cmd>`) on the exact final state before finishing. Never claim passing checks you did not run after your last edit.",
  "- If a command or tool is blocked by safety rules, do not retry or work around it; adjust your approach or file a Waypoint request.",
].join("\n");

const FAMILY_PROFILES: Record<ModelFamily, ModelProfile> = {
  claude: {
    family: "claude",
    guidance: [
      CORE_HARNESS_CONTRACT,
      "- Claude profile: Keep edits tightly scoped; run `verify_work` once after edits instead of piecemeal verification turns.",
    ].join("\n"),
    maxProbeStreak: 6,
    maxSingleToolStreak: 4,
    maxPostPassStreak: 2,
    nudgeSingleToolTurns: false,
  },
  gemini: {
    family: "gemini",
    guidance: [
      CORE_HARNESS_CONTRACT,
      "- Gemini profile: Batch parallel reads and edits; confirm exact symbol definitions before editing and verify every literal requirement with `verify_work`.",
    ].join("\n"),
    maxProbeStreak: 6,
    maxSingleToolStreak: 4,
    maxPostPassStreak: 2,
    nudgeSingleToolTurns: false,
  },
  deepseek: {
    family: "deepseek",
    guidance: [
      CORE_HARNESS_CONTRACT,
      "- DeepSeek profile: Never call web search for local repo/stdlib behavior—inspect local files directly. When docs/comments conflict with code/tests, trust verified code/tests. Use `wp_code` or `read` with explicit line bounds rather than large `sed`/`cat` dumps.",
    ].join("\n"),
    maxProbeStreak: 5,
    maxSingleToolStreak: 3,
    maxPostPassStreak: 2,
    nudgeSingleToolTurns: true,
  },
  "muse-ember": {
    family: "muse-ember",
    guidance: [
      CORE_HARNESS_CONTRACT,
      "- Muse Ember profile: Combine related verification probes into a single command (`verify_work` or one `wp testsum -- <cmd>` call) instead of many sequential shell turns. Once checks pass on the final diff, stop—do not run redundant re-verification loops.",
    ].join("\n"),
    maxProbeStreak: 5,
    maxSingleToolStreak: 3,
    maxPostPassStreak: 1,
    nudgeSingleToolTurns: true,
  },
  qwen: {
    family: "qwen",
    guidance: [
      CORE_HARNESS_CONTRACT,
      "- Qwen local profile: Keep reasoning brief and concrete—make your first targeted edit within 2-3 turns instead of long unacted reasoning. Stay inside the repository, never rationalize away failing tests, and fix root causes before finishing.",
    ].join("\n"),
    maxProbeStreak: 3,
    maxSingleToolStreak: 3,
    maxPostPassStreak: 1,
    maxOutputTokensCap: 6144,
    nudgeSingleToolTurns: true,
  },
  codex: {
    family: "codex",
    guidance: [
      CORE_HARNESS_CONTRACT,
      "- Codex profile: Check all edge cases and doc-vs-code assumptions directly, then verify the final diff with `verify_work` before reporting done.",
    ].join("\n"),
    maxProbeStreak: 6,
    maxSingleToolStreak: 4,
    maxPostPassStreak: 2,
    nudgeSingleToolTurns: false,
  },
  generic: {
    family: "generic",
    guidance: CORE_HARNESS_CONTRACT,
    maxProbeStreak: 5,
    maxSingleToolStreak: 3,
    maxPostPassStreak: 2,
    nudgeSingleToolTurns: true,
  },
};

export function getModelProfile(
  provider?: string,
  modelId?: string,
): ModelProfile {
  const family = detectModelFamily(provider, modelId);
  return FAMILY_PROFILES[family];
}
