import { spawnSync } from "node:child_process";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";
import {
  CompletionGate,
  computeTreeFingerprint,
  isWaypointRepo,
  runIndependentVerifier,
  runVerifyWork,
} from "./completion-verifier.ts";
import { loadHarnessConfig } from "./config.ts";
import { EvidenceLedger } from "./evidence-ledger.ts";
import { getModelProfile } from "./model-profiles.ts";
import { SafetyGuard } from "./safety-guard.ts";
import { buildCompactionEvidenceSummary } from "./smart-compaction.ts";
import { TokenOptimizer, smartTruncateOutput } from "./token-optimizer.ts";
import type { EvidenceLedgerSnapshot } from "./types.ts";
import {
  WAYPOINT_BRIDGE_GLOBAL_KEY,
  WaypointBridge,
  isWaypointSlashCommand,
} from "./waypoint-bridge.ts";

function modelLabel(ctx: Pick<ExtensionContext, "model">): string {
  if (!ctx.model) return "";
  const p = (ctx.model as { provider?: string }).provider ?? "";
  const id = (ctx.model as { id?: string }).id ?? "";
  return p && id ? `${p}/${id}` : id || p;
}

function extractTextContent(
  content: ReadonlyArray<{ type?: string; text?: string }> | string | undefined,
): string {
  if (!content) return "";
  if (typeof content === "string") return content;
  return content
    .filter((c) => c && c.type === "text" && typeof c.text === "string")
    .map((c) => c.text!)
    .join("\n");
}

function extractLastAssistantText(ctx: ExtensionContext): string {
  try {
    const branch = ctx.sessionManager.getBranch();
    for (let i = branch.length - 1; i >= 0; i--) {
      const entry = branch[i] as {
        type?: string;
        message?: {
          role?: string;
          content?: Array<{ type?: string; text?: string }>;
        };
      };
      if (entry.type === "message" && entry.message?.role === "assistant") {
        const text = extractTextContent(entry.message.content);
        if (text.trim()) return text.trim();
      }
    }
  } catch {
    // ignore if sessionManager has no branch yet
  }
  return "";
}

function restoreLedgerFromSession(
  ctx: ExtensionContext,
  ledger: EvidenceLedger,
): void {
  try {
    const entries = ctx.sessionManager.getEntries();
    for (let i = entries.length - 1; i >= 0; i--) {
      const e = entries[i] as {
        type?: string;
        customType?: string;
        data?: Partial<EvidenceLedgerSnapshot>;
      };
      if (e.type === "custom" && e.customType === "wp-harness-ledger" && e.data) {
        ledger.restore(e.data);
        return;
      }
    }
  } catch {
    // fresh session
  }
}

export default function waypointPiHarness(pi: ExtensionAPI): void {
  // Mark global singleton so a standalone `wp hook pi` shim won't double-fire hooks.
  (globalThis as Record<symbol, boolean>)[WAYPOINT_BRIDGE_GLOBAL_KEY] = true;

  let config = loadHarnessConfig(process.cwd());
  const ledger = new EvidenceLedger();
  let safetyGuard = new SafetyGuard(config);
  let tokenOptimizer = new TokenOptimizer(config, ledger);
  let completionGate = new CompletionGate(config, ledger);
  let waypointBridge = new WaypointBridge(config, ledger);

  let lastHumanPrompt = "";
  let cachedWaypointInstructions = "";
  let wpRepoCache: { cwd: string; value: boolean } | null = null;
  let turnToolTargets = new Map<string, string>();
  let turnToolBytes = new Map<string, number>();

  const checkWaypointRepo = (cwd: string): boolean => {
    if (wpRepoCache && wpRepoCache.cwd === cwd) return wpRepoCache.value;
    const value = isWaypointRepo(cwd);
    wpRepoCache = { cwd, value };
    return value;
  };

  const reinitForCwd = (cwd: string) => {
    config = loadHarnessConfig(cwd);
    safetyGuard = new SafetyGuard(config);
    tokenOptimizer = new TokenOptimizer(config, ledger);
    completionGate = new CompletionGate(config, ledger);
    waypointBridge = new WaypointBridge(config, ledger);
  };

  // =========================================================================
  // 1. Custom High-Leverage Tools
  // =========================================================================

  pi.registerTool({
    name: "verify_work",
    label: "Verify Work",
    description:
      "Run deterministic scoped verification checks (tests, typecheck, .waypoint/verify, diff hygiene) on the current git tree and record a tree-hashed verification receipt. Call after finishing edits and before signing off.",
    promptSnippet:
      "Run deterministic scoped checks + diff hygiene and record a verification receipt on the current tree.",
    parameters: Type.Object({
      command: Type.Optional(
        Type.String({
          description:
            "Optional explicit check/test command to run instead of auto-discovered scoped checks.",
        }),
      ),
      assumptions_checked: Type.Optional(
        Type.Array(Type.String(), {
          description:
            "Concrete assumptions or requirements you verified directly against code/tests.",
        }),
      ),
    }),
    async execute(_toolCallId, params, _signal, _onUpdate, ctx) {
      const args = params as {
        command?: string;
        assumptions_checked?: string[];
      };
      const res = runVerifyWork({
        cwd: ctx.cwd,
        config,
        ledger,
        customCommand: args.command,
        assumptionsChecked: args.assumptions_checked,
      });

      const lines: string[] = [
        res.summary,
        `Tree fingerprint: ${res.treeFingerprint || "(non-git)"}`,
      ];
      for (const chk of res.checksRun) {
        lines.push(
          `\n### ${chk.name} (exit ${chk.exitCode}): \`${chk.command}\``,
        );
        if (chk.output) lines.push(chk.output);
      }
      if (res.hygieneIssues.length > 0) {
        lines.push(
          `\n### Diff Hygiene Issues\n- ${res.hygieneIssues.join("\n- ")}`,
        );
      }
      return {
        content: [{ type: "text", text: lines.join("\n") }],
        details: {
          passed: res.passed,
          treeFingerprint: res.treeFingerprint,
          checksCount: res.checksRun.length,
        },
        isError: !res.passed,
      };
    },
  });

  pi.registerTool({
    name: "independent_verify",
    label: "Independent Verify",
    description:
      "Spawn a fresh, blind, read-only verifier subprocess to audit your final diff against the original task goal, checking literal requirements, edge cases, and hidden assumptions without confirmation bias.",
    promptSnippet:
      "Spawn a blind read-only verifier to audit the final diff against the literal task requirements and assumptions.",
    parameters: Type.Object({
      goal: Type.Optional(
        Type.String({
          description:
            "Optional task goal override; defaults to the session's recorded original user goal.",
        }),
      ),
      model: Type.Optional(
        Type.String({
          description:
            "Optional verifier model (e.g. openllms/review, openllms/free, basalt-eshu/qwen4-35b-a3b-abliterated).",
        }),
      ),
    }),
    async execute(_toolCallId, params, _signal, _onUpdate, ctx) {
      const args = params as { goal?: string; model?: string };
      const goal = args.goal || ledger.goal || lastHumanPrompt;
      const res = runIndependentVerifier({
        cwd: ctx.cwd,
        goal,
        config,
        ledger,
        model: args.model,
      });

      const lines = [
        `Independent Verification (${res.model}): ${res.verdict}`,
        `Summary: ${res.rawSummary}`,
      ];
      if (res.assumptionsChecked.length > 0) {
        lines.push(
          `\nAssumptions checked:\n- ${res.assumptionsChecked.join("\n- ")}`,
        );
      }
      if (res.gaps.length > 0) {
        lines.push(`\nGaps / Defects Found:\n- ${res.gaps.join("\n- ")}`);
      }
      return {
        content: [{ type: "text", text: lines.join("\n") }],
        details: {
          passed: res.passed,
          verdict: res.verdict,
          model: res.model,
          gapsCount: res.gaps.length,
        },
        isError: !res.passed,
      };
    },
  });

  pi.registerTool({
    name: "wp_code",
    label: "Waypoint Code",
    description:
      "Token-efficient symbol-level code search and reader via `wp code find|show|why` (falls back to bounded ripgrep outside Waypoint repos). Use instead of dumping whole files or long grep/sed chains.",
    promptSnippet:
      "Fast symbol search/read (`find`, `show FILE:SYMBOL`, `why`) saving tokens over raw grep/cat.",
    parameters: Type.Object({
      action: Type.Union([
        Type.Literal("find"),
        Type.Literal("show"),
        Type.Literal("why"),
      ]),
      query: Type.String({
        description:
          "Search words for `find`/`why`, or `FILE:SYMBOL` reference(s) for `show`.",
      }),
    }),
    async execute(_toolCallId, params, _signal, _onUpdate, ctx) {
      const args = params as { action: "find" | "show" | "why"; query: string };
      const wpArgs = ["code", args.action, ...args.query.trim().split(/\s+/)];
      const res = spawnSync(config.wpBin, wpArgs, {
        cwd: ctx.cwd,
        encoding: "utf8",
        timeout: 15_000,
        maxBuffer: 4 * 1024 * 1024,
      });

      if (res.status === 0 && (res.stdout ?? "").trim().length > 0) {
        const trunc = smartTruncateOutput(
          res.stdout.trim(),
          config.maxToolOutputBytes,
          config.maxToolOutputLines,
          config.spillDir,
          "wp_code",
        );
        return {
          content: [{ type: "text", text: trunc.text }],
          details: { action: args.action, source: "wp-code" },
        };
      }

      // Graceful fallback to bounded rg if wp code index isn't available in this directory
      if (args.action === "find") {
        const rg = spawnSync("rg", ["-n", "--max-count", "80", args.query], {
          cwd: ctx.cwd,
          encoding: "utf8",
          timeout: 10_000,
        });
        const out = (rg.stdout ?? "").trim() || "(no matches)";
        const trunc = smartTruncateOutput(
          out,
          config.maxToolOutputBytes,
          config.maxToolOutputLines,
          config.spillDir,
          "wp_code_rg",
        );
        return {
          content: [{ type: "text", text: trunc.text }],
          details: { action: args.action, source: "rg-fallback" },
        };
      }

      return {
        content: [
          {
            type: "text",
            text:
              (res.stderr ?? res.stdout ?? "").trim() ||
              `wp code ${args.action} returned no results for "${args.query}".`,
          },
        ],
        details: { action: args.action, source: "wp-code" },
        isError: res.status !== 0,
      };
    },
  });

  // =========================================================================
  // 2. Interactive /harness Control Command
  // =========================================================================

  pi.registerCommand("harness", {
    description:
      "Inspect or control Waypoint-Pi harness (status | stats | verify | gate on|off)",
    async handler(args, ctx) {
      const parts = args.trim().split(/\s+/).filter(Boolean);
      const sub = (parts[0] ?? "status").toLowerCase();
      if (sub === "gate") {
        const mode = (parts[1] ?? "").toLowerCase();
        if (mode === "on" || mode === "off") {
          completionGate.setEnabled(mode === "on");
          ctx.ui.notify(
            `Completion gate ${mode === "on" ? "enabled" : "disabled"}.`,
            "info",
          );
          return;
        }
      }
      if (sub === "verify") {
        const res = runVerifyWork({ cwd: ctx.cwd, config, ledger });
        ctx.ui.notify(res.summary, res.passed ? "info" : "warning");
        return;
      }
      const snap = ledger.snapshot();
      const profile = getModelProfile(
        (ctx.model as { provider?: string } | undefined)?.provider,
        (ctx.model as { id?: string } | undefined)?.id,
      );
      const summary = [
        `Waypoint-Pi Harness (${profile.family} profile) | Gate: ${completionGate.isEnabled() ? "ON" : "OFF"} | Safety: ${config.safetyClassifierEnabled ? "ON" : "OFF"}`,
        `Modified files: ${snap.modifiedFiles.length} | Dedup reads saved: ${snap.stats.duplicateReadsSaved} (${(snap.stats.bytesSavedByDedup / 1024).toFixed(1)} KB) | Truncation saved: ${(snap.stats.bytesSavedByTruncation / 1024).toFixed(1)} KB`,
        `Context edits pruned: ${snap.stats.contextEditsPruned} | Safety blocks: ${snap.stats.safetyBlocks} | Unverified stops caught: ${snap.stats.unverifiedStopsCaught} | Zero-token auto-passes: ${snap.stats.autoChecksPassedZeroToken}`,
      ].join("\n");
      ctx.ui.notify(summary, "info");
    },
  });

  // =========================================================================
  // 3. Lifecycle Hooks
  // =========================================================================

  pi.on("session_start", async (event, ctx) => {
    reinitForCwd(ctx.cwd);
    if (event.reason === "resume" || event.reason === "fork") {
      restoreLedgerFromSession(ctx, ledger);
    }
    waypointBridge.onSessionStart({
      sessionId: ctx.sessionManager.getSessionId(),
      transcriptPath: ctx.sessionManager.getSessionFile(),
      cwd: ctx.cwd,
      source: event.reason,
      model: modelLabel(ctx),
    });
    const pending = waypointBridge.consumePendingInstructions();
    if (pending) cachedWaypointInstructions = pending;
  });

  pi.on("model_select", async (event, ctx) => {
    const prev = event.previousModel
      ? `${(event.previousModel as { provider?: string }).provider ?? ""}/${(event.previousModel as { id?: string }).id ?? ""}`
      : "";
    const next = `${(event.model as { provider?: string }).provider ?? ""}/${(event.model as { id?: string }).id ?? ""}`;
    waypointBridge.onModelSwitch({
      sessionId: ctx.sessionManager.getSessionId(),
      transcriptPath: ctx.sessionManager.getSessionFile(),
      cwd: ctx.cwd,
      fromModel: prev,
      toModel: next,
    });
    const pending = waypointBridge.consumePendingInstructions();
    if (pending) {
      cachedWaypointInstructions = cachedWaypointInstructions
        ? `${cachedWaypointInstructions}\n\n${pending}`
        : pending;
    }
  });

  pi.on("input", async (event, ctx) => {
    if (event.source === "interactive" || event.source === "rpc") {
      lastHumanPrompt = event.text;
      if (!isWaypointSlashCommand(event.text)) {
        ledger.setGoalIfEmpty(event.text);
      }
      const rep = waypointBridge.onUserPrompt({
        sessionId: ctx.sessionManager.getSessionId(),
        transcriptPath: ctx.sessionManager.getSessionFile(),
        cwd: ctx.cwd,
        prompt: event.text,
        model: modelLabel(ctx),
      });
      const pending = waypointBridge.consumePendingInstructions();
      if (pending) {
        cachedWaypointInstructions = cachedWaypointInstructions
          ? `${cachedWaypointInstructions}\n\n${pending}`
          : pending;
      }
      if (rep.stop) {
        if (rep.stopReason) {
          ctx.ui.notify(rep.stopReason, "info");
        }
        return { action: "handled" as const };
      }
    }
    return { action: "continue" as const };
  });

  pi.on("before_agent_start", async (event, ctx) => {
    if (event.messageType === "user" && !lastHumanPrompt) {
      lastHumanPrompt = event.prompt;
      ledger.setGoalIfEmpty(event.prompt);
    }

    const pending = waypointBridge.consumePendingInstructions();
    if (pending) {
      cachedWaypointInstructions = cachedWaypointInstructions
        ? `${cachedWaypointInstructions}\n\n${pending}`
        : pending;
    }

    const profile = getModelProfile(
      (ctx.model as { provider?: string } | undefined)?.provider,
      (ctx.model as { id?: string } | undefined)?.id,
    );

    // Cache-preserving section mutation (Pi diffs sections and appends incremental
    // mid-conversation system patches without invalidating the leading cached prefix!)
    const sections = event.systemPromptOptions?.sections;
    if (
      sections &&
      typeof sections === "object" &&
      event.systemPromptOptions?.forceSystemPrompt === undefined
    ) {
      sections.waypoint_harness = profile.guidance;
      if (cachedWaypointInstructions) {
        sections.waypoint_instructions = cachedWaypointInstructions;
      }
      return undefined;
    }

    const extra = [profile.guidance, cachedWaypointInstructions]
      .filter(Boolean)
      .join("\n\n");
    return { systemPrompt: `${event.systemPrompt}\n\n${extra}` };
  });

  // Cap local Qwen output tokens so single-turn <think> loops cannot hang for 400s (WP-3021)
  pi.on("before_provider_request", (event, ctx) => {
    const profile = getModelProfile(
      (ctx.model as { provider?: string } | undefined)?.provider,
      (ctx.model as { id?: string } | undefined)?.id,
    );
    if (!profile.maxOutputTokensCap) return undefined;
    const payload = event.payload;
    if (!payload || typeof payload !== "object") return undefined;
    const rec = payload as Record<string, unknown>;
    const cap = profile.maxOutputTokensCap;
    let changed = false;
    const next = { ...rec };
    if (typeof next.max_tokens === "number" && next.max_tokens > cap) {
      next.max_tokens = cap;
      changed = true;
    }
    if (
      typeof next.max_completion_tokens === "number" &&
      next.max_completion_tokens > cap
    ) {
      next.max_completion_tokens = cap;
      changed = true;
    }
    return changed ? next : undefined;
  });

  pi.on("turn_start", (event) => {
    ledger.onTurnStart(event.turnIndex);
    turnToolTargets.clear();
    turnToolBytes.clear();
  });

  pi.on("tool_call", async (event, ctx) => {
    const input = (event.input ?? {}) as Record<string, unknown>;
    const target = String(
      input.path ?? input.file_path ?? input.command ?? event.toolName,
    );
    turnToolTargets.set(event.toolCallId, target);

    // 1. Local Tier-0 + Safety Classifier evaluation
    const decision = safetyGuard.evaluate({
      toolCallId: event.toolCallId,
      toolName: event.toolName,
      input,
      cwd: ctx.cwd,
      sessionId: ctx.sessionManager.getSessionId(),
      transcriptPath: ctx.sessionManager.getSessionFile(),
      lastHumanPrompt,
    });

    if (decision.decision === "deny") {
      ledger.stats.safetyBlocks += 1;
      return {
        block: true,
        reason: decision.reason || "Blocked by Waypoint-Pi safety guard.",
      };
    }

    if (decision.decision === "ask" || decision.decision === "force_ask") {
      if (!ctx.hasUI || config.unattended) {
        ledger.stats.safetyBlocks += 1;
        return {
          block: true,
          reason:
            decision.reason ||
            `Approval required for ${event.toolName}, blocked in non-interactive mode.`,
        };
      }
      const ok = await ctx.ui.confirm(
        `Allow ${event.toolName}?`,
        `${decision.reason ?? "Requires confirmation"}\n\n${JSON.stringify(input, null, 2).slice(0, 1200)}`,
      );
      if (!ok) {
        ledger.stats.safetyBlocks += 1;
        return { block: true, reason: "Denied by user confirmation prompt." };
      }
    }

    // 2. Waypoint PreToolUse policy hook
    const wpRep = waypointBridge.onPreTool({
      sessionId: ctx.sessionManager.getSessionId(),
      transcriptPath: ctx.sessionManager.getSessionFile(),
      cwd: ctx.cwd,
      toolCallId: event.toolCallId,
      toolName: event.toolName,
      toolInput: input,
      model: modelLabel(ctx),
    });

    if (wpRep.decision === "deny" || wpRep.stop) {
      ledger.stats.safetyBlocks += 1;
      return {
        block: true,
        reason: wpRep.reason || wpRep.stopReason || "Blocked by Waypoint policy hook.",
      };
    }

    return undefined;
  });

  pi.on("tool_result", async (event, ctx) => {
    const input = (event.input ?? {}) as Record<string, unknown>;
    const lower = event.toolName.toLowerCase();
    const rawText = extractTextContent(event.content);

    // 1. Update deterministic Evidence Ledger
    if (!event.isError && (lower === "edit" || lower === "write")) {
      const target = String(input.path ?? input.file_path ?? "");
      if (target) {
        ledger.recordFileModification(target, lower);
      }
    } else if (lower === "bash" || lower === "powershell") {
      const cmd = String(input.command ?? "");
      const details = (event.details ?? {}) as { exitCode?: number };
      const exitCode =
        typeof details.exitCode === "number"
          ? details.exitCode
          : event.isError
            ? 1
            : 0;
      const fp = computeTreeFingerprint(ctx.cwd);
      ledger.recordCommand(cmd, exitCode, rawText.slice(0, 500), fp);
    }

    // 2. Token optimization (duplicate-read dedup, smart truncation, progressive nudges)
    const profile = getModelProfile(
      (ctx.model as { provider?: string } | undefined)?.provider,
      (ctx.model as { id?: string } | undefined)?.id,
    );
    const opt = tokenOptimizer.processToolResult({
      toolName: event.toolName,
      input,
      text: rawText,
      isError: event.isError,
      cwd: ctx.cwd,
      profile,
      isWaypointRepo: checkWaypointRepo(ctx.cwd),
      treeFingerprint: computeTreeFingerprint(ctx.cwd),
    });

    let finalText = opt.text;
    let modified = opt.modified;

    // 3. Waypoint PostToolUse hook (bundle delivery, burn check, protected-diff)
    const wpRep = waypointBridge.onPostTool({
      sessionId: ctx.sessionManager.getSessionId(),
      transcriptPath: ctx.sessionManager.getSessionFile(),
      cwd: ctx.cwd,
      toolCallId: event.toolCallId,
      toolName: event.toolName,
      toolInput: input,
      toolResponse: finalText,
      isError: event.isError,
      model: modelLabel(ctx),
    });

    if (wpRep.additionalContext) {
      finalText = `${finalText}\n\n<system-reminder>\n${wpRep.additionalContext}\n</system-reminder>`;
      modified = true;
    }

    turnToolBytes.set(event.toolCallId, Buffer.byteLength(finalText, "utf8"));

    if (!modified) return undefined;

    // Preserve any non-text (e.g. image) content blocks & structuredContent
    const nonText = event.content.filter((c) => c.type !== "text");
    return {
      content: [{ type: "text" as const, text: finalText }, ...nonText],
      ...(event.structuredContent !== undefined
        ? { structuredContent: event.structuredContent }
        : {}),
    };
  });

  pi.on("turn_end", (event, ctx) => {
    const toolNames = event.toolResults.map((r) => r.toolName.toLowerCase());
    const toolBytes = event.toolResults.map(
      (r) =>
        turnToolBytes.get(r.toolCallId) ??
        Buffer.byteLength(extractTextContent(r.content), "utf8"),
    );
    const toolTargets = event.toolResults.map(
      (r) => turnToolTargets.get(r.toolCallId) ?? r.toolName,
    );

    const usage = ctx.getContextUsage();
    const profile = getModelProfile(
      (ctx.model as { provider?: string } | undefined)?.provider,
      (ctx.model as { id?: string } | undefined)?.id,
    );

    const res = tokenOptimizer.onTurnEnd({
      turnIndex: event.turnIndex,
      toolNames,
      toolResultEntryIds: event.toolResultEntryIds,
      toolResultBytes: toolBytes,
      toolResultTargets: toolTargets,
      contextPercent: usage?.percent ?? null,
      profile,
      treeFingerprint: computeTreeFingerprint(ctx.cwd),
    });

    // Persist deterministic ledger checkpoint into session JSONL
    pi.appendEntry("wp-harness-ledger", ledger.snapshot());

    if (res.contextEdits.length === 0 && !res.nudge) {
      return undefined;
    }

    const nextEntries = [...event.entries, ...res.contextEdits];
    if (res.nudge) {
      nextEntries.push({
        type: "custom_message",
        customType: "wp-harness-nudge",
        content: `[harness] ${res.nudge}`,
        display: false,
      });
    }
    return { entries: nextEntries };
  });

  pi.on("session_compact", async (_event, ctx) => {
    ledger.onCompaction();
    tokenOptimizer.onCompaction();

    waypointBridge.onPostCompact({
      sessionId: ctx.sessionManager.getSessionId(),
      transcriptPath: ctx.sessionManager.getSessionFile(),
      cwd: ctx.cwd,
      model: modelLabel(ctx),
    });
    const pending = waypointBridge.consumePendingInstructions();
    if (pending) cachedWaypointInstructions = pending;

    if (config.smartCompactionEnabled && (ledger.goal || ledger.hasModifiedFiles())) {
      const evidenceSummary = buildCompactionEvidenceSummary(ledger);
      pi.sendMessage(
        {
          customType: "wp-harness-compaction-ledger",
          content: evidenceSummary,
          display: false,
        },
        { deliverAs: "nextTurn" },
      );
    }
  });

  // Actionable Stop-hook boundary (after retries & overflow compaction, before idle!)
  pi.on("agent_before_settle", async (event, ctx) => {
    if (event.outcome !== "completed") return undefined;

    const lastAssistantText = extractLastAssistantText(ctx);

    // 1. Completion & Assumption Verification Gate (runs zero-token scoped checks first!)
    const gateRes = completionGate.evaluateBeforeSettle({
      cwd: ctx.cwd,
      outcome: event.outcome,
      lastAssistantText,
    });
    if (gateRes.continue && gateRes.message) {
      return {
        entries: [
          ...event.entries,
          {
            type: "custom_message",
            customType: "wp-completion-gate",
            content: gateRes.message,
            display: true,
          },
        ],
        continue: true,
      };
    }

    // 2. Waypoint Stop hook (wp loop / /ralph / /do / server continuations / protected-diff)
    const wpStop = waypointBridge.onStop({
      sessionId: ctx.sessionManager.getSessionId(),
      transcriptPath: ctx.sessionManager.getSessionFile(),
      cwd: ctx.cwd,
      lastAssistantMessage: lastAssistantText,
      model: modelLabel(ctx),
    });

    if (wpStop.decision === "continue" && wpStop.reason) {
      return {
        entries: [
          ...event.entries,
          {
            type: "custom_message",
            customType: "wp-stop-continue",
            content: wpStop.reason,
            display: true,
          },
        ],
        continue: true,
      };
    }

    if (wpStop.systemMessage && ctx.hasUI) {
      ctx.ui.notify(wpStop.systemMessage, "info");
    }

    return undefined;
  });

  pi.on("session_shutdown", (event, ctx) => {
    waypointBridge.onSessionEnd({
      sessionId: ctx.sessionManager.getSessionId(),
      transcriptPath: ctx.sessionManager.getSessionFile(),
      cwd: ctx.cwd,
      reason: event.reason,
      model: modelLabel(ctx),
    });
  });
}
