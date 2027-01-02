import * as crypto from "node:crypto";
import * as fs from "node:fs";
import * as path from "node:path";
import type { EvidenceLedger } from "./evidence-ledger.ts";
import type { HarnessConfig, ModelProfile } from "./types.ts";

interface TrackedOutput {
  entryId: string;
  toolName: string;
  turn: number;
  bytes: number;
  category: "test" | "read" | "search" | "other";
  target: string;
  summary: string;
  pruned: boolean;
}

const ERROR_LINE_RE =
  /(FAIL|ERROR|Error:|panic:|AssertionError|TypeError|SyntaxError|ReferenceError|Traceback|Exception|exit status [1-9]|^--- FAIL:|\.[a-z]{1,4}:\d+:\d*:)/;

const RAW_SEARCH_SHELL_RE =
  /(^|[;&|]\s*)(grep|rg|ag|find|cat|sed\s+-n|head|tail)\b/;

export function smartTruncateOutput(
  text: string,
  maxBytes: number,
  maxLines: number,
  spillDir: string,
  tag: string,
): { text: string; truncated: boolean; savedBytes: number; spillPath?: string } {
  const byteLen = Buffer.byteLength(text, "utf8");
  const lines = text.split("\n");
  if (byteLen <= maxBytes && lines.length <= maxLines) {
    return { text, truncated: false, savedBytes: 0 };
  }

  // Spill full untruncated output so the agent can inspect exact slices on demand
  let spillPath: string | undefined;
  try {
    fs.mkdirSync(spillDir, { recursive: true });
    const id = crypto
      .createHash("sha256")
      .update(`${tag}-${Date.now()}-${byteLen}`)
      .digest("hex")
      .slice(0, 10);
    spillPath = path.join(spillDir, `${tag.replace(/[^a-z0-9_-]/gi, "_")}-${id}.log`);
    fs.writeFileSync(spillPath, text, "utf8");
  } catch {
    spillPath = undefined;
  }

  const headBudget = Math.min(80, Math.floor(maxLines * 0.3));
  const tailBudget = Math.min(100, Math.floor(maxLines * 0.4));
  const errorBudget = Math.min(80, Math.floor(maxLines * 0.3));

  const headLines = lines.slice(0, headBudget);
  const tailStart = Math.max(headBudget, lines.length - tailBudget);
  const tailLines = lines.slice(tailStart);

  // Preserve diagnostic/error lines from the omitted middle!
  const middleErrors: string[] = [];
  for (let i = headBudget; i < tailStart && middleErrors.length < errorBudget; i++) {
    if (ERROR_LINE_RE.test(lines[i])) {
      middleErrors.push(`L${i + 1}: ${lines[i].slice(0, 220)}`);
    }
  }

  const parts: string[] = [];
  parts.push(headLines.join("\n"));
  const omittedCount = Math.max(0, tailStart - headBudget);
  parts.push(
    `\n... [${omittedCount} middle lines omitted; total ${lines.length} lines / ${(byteLen / 1024).toFixed(1)} KB${spillPath ? `; full log saved to ${spillPath}` : ""}] ...`,
  );
  if (middleErrors.length > 0) {
    parts.push(
      `\n[Extracted ${middleErrors.length} diagnostic/error lines from omitted section]:\n${middleErrors.join("\n")}`,
    );
  }
  if (tailLines.length > 0) {
    parts.push(`\n[Last ${tailLines.length} lines]:\n${tailLines.join("\n")}`);
  }

  let compact = parts.join("\n");
  if (Buffer.byteLength(compact, "utf8") > maxBytes) {
    compact =
      compact.slice(0, Math.max(1000, maxBytes - 200)) +
      `\n... [byte-capped at ${(maxBytes / 1024).toFixed(1)} KB${spillPath ? `; full log: ${spillPath}` : ""}]`;
  }

  const newBytes = Buffer.byteLength(compact, "utf8");
  return {
    text: compact,
    truncated: true,
    savedBytes: Math.max(0, byteLen - newBytes),
    spillPath,
  };
}

export class TokenOptimizer {
  private probeStreak = 0;
  private singleToolStreak = 0;
  private postPassStreak = 0;
  private rawSearchCount = 0;
  private usedWpCode = false;
  private nudgedWpCode = false;
  private nudgedBatching = false;
  private lastFailedCmdHash = "";
  private identicalFailStreak = 0;
  private trackedOutputs: TrackedOutput[] = [];
  private config: HarnessConfig;
  private ledger: EvidenceLedger;

  constructor(
    config: HarnessConfig,
    ledger: EvidenceLedger,
  ) {
    this.config = config;
    this.ledger = ledger;
  }

  onCompaction(): void {
    this.nudgedBatching = false;
    this.trackedOutputs = [];
  }

  /**
   * Processes a tool result:
   * 1. Deduplicates large unchanged repeated `read` calls (preserving short outputs verbatim).
   * 2. Smart-truncates oversized outputs while preserving error/diagnostic lines & spilling full log.
   * 3. Appends concise progressive-disclosure nudges only when concrete anti-patterns fire.
   */
  processToolResult(params: {
    toolName: string;
    input: Record<string, unknown>;
    text: string;
    isError: boolean;
    cwd: string;
    profile: ModelProfile;
    isWaypointRepo: boolean;
    treeFingerprint: string;
  }): { text: string; modified: boolean; nudge?: string } {
    if (!this.config.tokenOptimizerEnabled) {
      return { text: params.text, modified: false };
    }

    const lower = params.toolName.toLowerCase();
    let outText = params.text;
    let modified = false;
    const nudges: string[] = [];

    // 1. Track wp_code / wp code usage
    if (lower === "wp_code") {
      this.usedWpCode = true;
    } else if (lower === "bash") {
      const cmd = String(params.input.command ?? "");
      if (/\bwp\s+(code|brief)\b/.test(cmd)) {
        this.usedWpCode = true;
      } else if (RAW_SEARCH_SHELL_RE.test(cmd)) {
        this.rawSearchCount += 1;
      }
    } else if (lower === "grep" || lower === "find") {
      this.rawSearchCount += 1;
    }

    // 2. Smart duplicate-read deduplication (WP-2878 empirical design)
    if (lower === "read" && !params.isError) {
      const filePath = String(params.input.path ?? params.input.file_path ?? "");
      const offset =
        typeof params.input.offset === "number" ? params.input.offset : undefined;
      const limit =
        typeof params.input.limit === "number" ? params.input.limit : undefined;

      if (filePath) {
        const bytes = Buffer.byteLength(outText, "utf8");
        const existing = this.ledger.lookupValidRead(filePath, offset, limit);
        const currentHash = crypto
          .createHash("sha256")
          .update(outText)
          .digest("hex")
          .slice(0, 12);

        if (
          existing &&
          existing.hash === currentHash &&
          bytes >= this.config.dedupMinBytes
        ) {
          const rangeDesc =
            offset || limit
              ? `lines ${offset ?? 1}-${(offset ?? 1) + (limit ?? existing.lines) - 1}`
              : `${existing.lines} lines`;
          const stub = [
            `[Deduplicated read: ${filePath} (${rangeDesc}, ${bytes}B, sha256:${currentHash}) is UNCHANGED since turn ${existing.turn} and already in context.]`,
            existing.headLine ? `  head: ${existing.headLine}` : "",
            existing.tailLine ? `  tail: ${existing.tailLine}` : "",
            `Use existing context directly; no need to re-read until edited.`,
          ]
            .filter(Boolean)
            .join("\n");

          const saved = Math.max(0, bytes - Buffer.byteLength(stub, "utf8"));
          this.ledger.stats.duplicateReadsSaved += 1;
          this.ledger.stats.bytesSavedByDedup += saved;
          outText = stub;
          modified = true;
        } else {
          this.ledger.recordRead(filePath, outText, offset, limit);
        }
      }
    }

    // 3. Smart output budgeting for verbose tools (bash, grep, find, read > cap)
    if (lower === "bash" || lower === "grep" || lower === "find" || lower === "ls") {
      const trunc = smartTruncateOutput(
        outText,
        this.config.maxToolOutputBytes,
        this.config.maxToolOutputLines,
        this.config.spillDir,
        lower,
      );
      if (trunc.truncated) {
        outText = trunc.text;
        modified = true;
        this.ledger.stats.bytesSavedByTruncation += trunc.savedBytes;
      }
    }

    // 4. Progressive-disclosure wp code tip (fires once, only inside Waypoint repos)
    if (
      params.isWaypointRepo &&
      !this.usedWpCode &&
      !this.nudgedWpCode &&
      this.rawSearchCount >= 3
    ) {
      this.nudgedWpCode = true;
      nudges.push(
        "Tip: `wp_code` (or `wp code find QUERY` / `wp code show FILE:SYMBOL`) finds symbols in fewer tokens than raw grep/sed chains.",
      );
    }

    // 5. Identical failing bash retry detector
    if (lower === "bash" && params.isError) {
      const cmd = String(params.input.command ?? "").trim();
      const h = crypto.createHash("sha256").update(cmd).digest("hex").slice(0, 12);
      if (h === this.lastFailedCmdHash) {
        this.identicalFailStreak += 1;
        if (this.identicalFailStreak >= 2) {
          nudges.push(
            `Identical command failed ${this.identicalFailStreak + 1} times. Change strategy or inspect the root cause instead of repeating it.`,
          );
        }
      } else {
        this.lastFailedCmdHash = h;
        this.identicalFailStreak = 0;
      }
    } else if (lower === "bash" && !params.isError) {
      this.lastFailedCmdHash = "";
      this.identicalFailStreak = 0;
    }

    if (nudges.length > 0) {
      this.ledger.stats.nudgesEmitted += nudges.length;
      const note = `\n\n[harness] ${nudges.join(" ")}`;
      outText = `${outText}${note}`;
      modified = true;
      return { text: outText, modified, nudge: nudges.join(" ") };
    }

    return { text: outText, modified };
  }

  /**
   * Called at `turn_end` to evaluate turn-level efficiency patterns and
   * optionally produce durable `context_edit` entries that prune superseded
   * bloated tool outputs while preserving prompt cache warmth.
   */
  onTurnEnd(params: {
    turnIndex: number;
    toolNames: string[];
    toolResultEntryIds: string[];
    toolResultBytes: number[];
    toolResultTargets: string[];
    contextPercent: number | null;
    profile: ModelProfile;
    treeFingerprint: string;
  }): {
    contextEdits: Array<{
      type: "context_edit";
      targetId: string;
      replacement: { content: string };
    }>;
    nudge?: string;
  } {
    if (!this.config.tokenOptimizerEnabled) {
      return { contextEdits: [] };
    }

    const { toolNames, profile } = params;
    const hadEdit = toolNames.some(
      (n) => n === "edit" || n === "write",
    );
    const hadOnlyReadOrShell =
      toolNames.length > 0 &&
      toolNames.every(
        (n) =>
          n === "bash" ||
          n === "read" ||
          n === "grep" ||
          n === "find" ||
          n === "ls",
      );

    // Track probe streak (WP-3020 / WP-3024)
    if (hadEdit) {
      this.probeStreak = 0;
      this.postPassStreak = 0;
    } else if (hadOnlyReadOrShell) {
      this.probeStreak += 1;
      if (
        this.ledger.hasModifiedFiles() &&
        this.ledger.isVerifiedForTree(params.treeFingerprint)
      ) {
        this.postPassStreak += 1;
      }
    }

    // Track single-tool turn streak (WP-2878 / WP-3025)
    if (toolNames.length === 1 && (toolNames[0] === "read" || toolNames[0] === "grep" || toolNames[0] === "bash")) {
      this.singleToolStreak += 1;
    } else if (toolNames.length > 1) {
      this.singleToolStreak = 0;
    }

    // Record large tool results for future superseded pruning
    for (let i = 0; i < params.toolResultEntryIds.length; i++) {
      const entryId = params.toolResultEntryIds[i];
      const bytes = params.toolResultBytes[i] ?? 0;
      const toolName = toolNames[i] ?? "tool";
      const target = params.toolResultTargets[i] ?? "";
      if (entryId && bytes >= this.config.contextPruneMinBytes) {
        const category: TrackedOutput["category"] =
          toolName === "read"
            ? "read"
            : toolName === "grep" || toolName === "find"
              ? "search"
              : toolName === "bash" || toolName === "verify_work"
                ? "test"
                : "other";
        this.trackedOutputs.push({
          entryId,
          toolName,
          turn: params.turnIndex,
          bytes,
          category,
          target,
          summary: `${toolName}${target ? `(${target.slice(0, 60)})` : ""}`,
          pruned: false,
        });
      }
    }

    // Compute cache-aware superseded context_edits:
    // Only emit when context is getting warm (>45%) OR accumulated reclaimable bloat >= 16KB
    const candidates: TrackedOutput[] = [];
    let reclaimableBytes = 0;
    const latestByCategoryTarget = new Map<string, number>();
    for (const item of this.trackedOutputs) {
      const key = `${item.category}:${item.target}`;
      latestByCategoryTarget.set(
        key,
        Math.max(latestByCategoryTarget.get(key) ?? -1, item.turn),
      );
    }

    for (const item of this.trackedOutputs) {
      if (item.pruned) continue;
      const age = params.turnIndex - item.turn;
      const key = `${item.category}:${item.target}`;
      const isSuperseded = (latestByCategoryTarget.get(key) ?? item.turn) > item.turn;
      const isOldAndStale = age >= this.config.contextPruneAfterTurns;

      if (isSuperseded || (isOldAndStale && (params.contextPercent ?? 0) >= 45)) {
        candidates.push(item);
        reclaimableBytes += item.bytes;
      }
    }

    const contextEdits: Array<{
      type: "context_edit";
      targetId: string;
      replacement: { content: string };
    }> = [];

    if (
      candidates.length > 0 &&
      (reclaimableBytes >= 16_000 || (params.contextPercent ?? 0) >= 60)
    ) {
      for (const item of candidates) {
        item.pruned = true;
        this.ledger.stats.contextEditsPruned += 1;
        contextEdits.push({
          type: "context_edit",
          targetId: item.entryId,
          replacement: {
            content: `[Pruned superseded ${item.summary} output from turn ${item.turn} (${(item.bytes / 1024).toFixed(1)} KB) to conserve context tokens.]`,
          },
        });
      }
    }

    // Decide if a concise turn-level behavioral nudge should fire
    let nudge: string | undefined;
    if (this.postPassStreak >= profile.maxPostPassStreak && this.ledger.hasModifiedFiles() && this.ledger.isVerifiedForTree(params.treeFingerprint)) {
      nudge =
        "Checks already passed on the current unchanged tree. Summarize your verified result and stop unless a specific requirement remains unmet.";
      this.postPassStreak = 0;
    } else if (this.probeStreak >= profile.maxProbeStreak) {
      nudge =
        `You have spent ${this.probeStreak} consecutive turns probing without editing. Pause, summarize what you verified, and either make your targeted edit or conclude.`;
      this.probeStreak = 0;
    } else if (
      profile.nudgeSingleToolTurns &&
      !this.nudgedBatching &&
      this.singleToolStreak >= profile.maxSingleToolStreak
    ) {
      this.nudgedBatching = true;
      nudge =
        "Batch independent reads/searches into parallel tool calls in one turn to cut turn overhead and cached-input tokens.";
    }

    if (nudge) {
      this.ledger.stats.nudgesEmitted += 1;
    }

    return { contextEdits, nudge };
  }
}
