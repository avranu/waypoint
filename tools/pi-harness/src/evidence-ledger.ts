import * as crypto from "node:crypto";
import * as path from "node:path";
import type {
  CommandReceipt,
  EvidenceLedgerSnapshot,
  HarnessStats,
  ReadRecord,
  VerificationReceipt,
} from "./types.ts";

const MAX_RECENT_COMMANDS = 40;
const MAX_DEAD_ENDS = 20;
const MAX_VERIFIED_FACTS = 30;
const MAX_RECEIPTS = 15;

export function makeReadKey(
  filePath: string,
  offset?: number,
  limit?: number,
): string {
  const norm = path.resolve(filePath);
  return `${norm}::${offset ?? 0}::${limit ?? 0}`;
}

export function shortHash(text: string): string {
  return crypto.createHash("sha256").update(text).digest("hex").slice(0, 12);
}

const CHECK_CMD_RE =
  /\b(go\s+(test|vet|build)|pytest|python3?\s+-m\s+(pytest|unittest|mypy|ruff)|npm\s+(test|run\s+(test|typecheck|check|lint|build|format:check))|pnpm\s+(test|run\s+(test|typecheck|check|lint|build))|vitest|jest|cargo\s+(test|check|clippy|build)|make\s+(check|test|check-all|lint|build)|tsc\b|wp\s+(test|testsum|loop\s+check)|\.waypoint\/verify|node\s+(--experimental-strip-types\s+)?--test)\b/i;

const TEST_CMD_RE =
  /\b(go\s+test|pytest|unittest|npm\s+(test|run\s+test)|vitest|jest|cargo\s+test|make\s+(check|test)|wp\s+(test|testsum|loop\s+check)|\.waypoint\/verify|node\s+(--experimental-strip-types\s+)?--test)\b/i;

const MUTATING_SHELL_RE =
  /(^|[;&|]\s*)(mv|cp|rm|chmod|chown|touch|mkdir|tee|sed\s+-i|perl\s+-i|git\s+(apply|checkout|restore|reset|merge|rebase|cherry-pick|stash\s+pop)|patch|truncate|dd|npm\s+install|pnpm\s+add|go\s+mod\s+tidy|gofmt\s+-w|ruff\s+check\s+--fix|prettier\s+--write)\b|[^0-9>&]>>?\s*[^&\s/]|[^0-9>&]>>?\s*\/(?!dev\/null\b)/i;

export function classifyShellCommand(command: string): {
  isCheck: boolean;
  isTest: boolean;
  isMutating: boolean;
} {
  const trimmed = command.trim();
  const isCheck = CHECK_CMD_RE.test(trimmed);
  const isTest = TEST_CMD_RE.test(trimmed);
  const isMutating = !isCheck && MUTATING_SHELL_RE.test(trimmed);
  return { isCheck, isTest, isMutating };
}

export class EvidenceLedger {
  goal = "";
  taskKey = "";
  turnIndex = 0;
  compactionEpoch = 0;
  lastEditTurn = 0;
  lastPassingCheckTurn = 0;
  lastPassingCheckFingerprint = "";
  lastFailingCheck: CommandReceipt | null = null;

  private reads = new Map<string, ReadRecord>();
  private modifiedFiles = new Map<
    string,
    { lastTurn: number; op: "edit" | "write" | "bash"; count: number }
  >();
  private recentCommands: CommandReceipt[] = [];
  private verificationReceipts: VerificationReceipt[] = [];
  private deadEnds: string[] = [];
  private verifiedFacts: string[] = [];

  stats: HarnessStats = {
    duplicateReadsSaved: 0,
    bytesSavedByDedup: 0,
    bytesSavedByTruncation: 0,
    contextEditsPruned: 0,
    safetyBlocks: 0,
    unverifiedStopsCaught: 0,
    autoChecksPassedZeroToken: 0,
    nudgesEmitted: 0,
    waypointHooksRun: 0,
  };

  setGoalIfEmpty(prompt: string): void {
    const clean = prompt.trim();
    if (!clean) return;
    if (!this.goal) {
      this.goal = clean.length > 2000 ? `${clean.slice(0, 2000)}…` : clean;
    }
    if (!this.taskKey) {
      const m = clean.match(/\b([A-Z]{2,6}-\d{1,6})\b/);
      if (m) this.taskKey = m[1];
    }
  }

  onTurnStart(turnIndex: number): void {
    this.turnIndex = Math.max(this.turnIndex + 1, turnIndex + 1);
  }

  onCompaction(): void {
    this.compactionEpoch += 1;
    // After compaction, prior file reads may no longer be verbatim in context,
    // so clear read dedup cache to avoid stubbing reads the model can no longer see.
    this.reads.clear();
  }

  lookupValidRead(
    filePath: string,
    offset?: number,
    limit?: number,
  ): ReadRecord | undefined {
    const key = makeReadKey(filePath, offset, limit);
    const rec = this.reads.get(key);
    if (!rec || rec.invalidated || rec.epoch !== this.compactionEpoch) {
      return undefined;
    }
    return rec;
  }

  recordRead(
    filePath: string,
    content: string,
    offset?: number,
    limit?: number,
  ): ReadRecord {
    const norm = path.resolve(filePath);
    const key = makeReadKey(norm, offset, limit);
    const lines = content.split("\n");
    const headLine = (lines.find((l) => l.trim().length > 0) ?? "").slice(0, 120);
    const tailLine = (
      [...lines].reverse().find((l) => l.trim().length > 0) ?? ""
    ).slice(0, 120);
    const rec: ReadRecord = {
      key,
      path: norm,
      offset,
      limit,
      turn: this.turnIndex,
      epoch: this.compactionEpoch,
      bytes: Buffer.byteLength(content, "utf8"),
      lines: lines.length,
      hash: shortHash(content),
      headLine,
      tailLine,
      invalidated: false,
    };
    this.reads.set(key, rec);
    return rec;
  }

  invalidateFile(filePath: string): void {
    const norm = path.resolve(filePath);
    for (const rec of this.reads.values()) {
      if (rec.path === norm) {
        rec.invalidated = true;
      }
    }
  }

  invalidateAllReads(): void {
    for (const rec of this.reads.values()) {
      rec.invalidated = true;
    }
  }

  recordFileModification(
    filePath: string,
    op: "edit" | "write" | "bash",
  ): void {
    const norm = path.resolve(filePath);
    const prev = this.modifiedFiles.get(norm);
    this.modifiedFiles.set(norm, {
      lastTurn: this.turnIndex,
      op,
      count: (prev?.count ?? 0) + 1,
    });
    this.lastEditTurn = this.turnIndex;
    this.invalidateFile(norm);
  }

  recordCommand(
    command: string,
    exitCode: number,
    outputSummary: string,
    treeFingerprint: string,
  ): CommandReceipt {
    const cls = classifyShellCommand(command);
    const receipt: CommandReceipt = {
      turn: this.turnIndex,
      command: command.slice(0, 300),
      exitCode,
      isCheck: cls.isCheck,
      isTest: cls.isTest,
      isMutating: cls.isMutating,
      summary: outputSummary.slice(0, 500),
      treeFingerprint,
      timestamp: Date.now(),
    };
    this.recentCommands.push(receipt);
    if (this.recentCommands.length > MAX_RECENT_COMMANDS) {
      this.recentCommands.shift();
    }

    if (cls.isMutating) {
      this.lastEditTurn = this.turnIndex;
      this.invalidateAllReads();
    }

    if (cls.isCheck) {
      if (exitCode === 0) {
        this.lastPassingCheckTurn = this.turnIndex;
        this.lastPassingCheckFingerprint = treeFingerprint;
        this.lastFailingCheck = null;
        this.addVerifiedFact(
          `Check passed (exit 0) at turn ${this.turnIndex}: \`${receipt.command.slice(0, 120)}\``,
        );
      } else {
        this.lastFailingCheck = receipt;
        this.addDeadEnd(
          `Failed check (exit ${exitCode}) at turn ${this.turnIndex}: \`${receipt.command.slice(0, 100)}\` -> ${outputSummary.slice(0, 160)}`,
        );
      }
    } else if (exitCode !== 0 && outputSummary.trim().length > 0) {
      this.addDeadEnd(
        `Command failed (exit ${exitCode}): \`${receipt.command.slice(0, 100)}\` -> ${outputSummary.slice(0, 140)}`,
      );
    }

    return receipt;
  }

  recordVerification(receipt: VerificationReceipt): void {
    this.verificationReceipts.push(receipt);
    if (this.verificationReceipts.length > MAX_RECEIPTS) {
      this.verificationReceipts.shift();
    }
    if (receipt.passed) {
      this.lastPassingCheckTurn = this.turnIndex;
      this.lastPassingCheckFingerprint = receipt.treeFingerprint;
      this.lastFailingCheck = null;
      this.addVerifiedFact(
        `${receipt.kind} PASSED (${receipt.checksRun.join(", ") || "checks"}) on tree ${receipt.treeFingerprint.slice(0, 8)}`,
      );
    } else {
      this.addDeadEnd(
        `${receipt.kind} FAILED on tree ${receipt.treeFingerprint.slice(0, 8)}: ${receipt.summary.slice(0, 180)}`,
      );
    }
    if (receipt.assumptionsChecked) {
      for (const a of receipt.assumptionsChecked) {
        this.addVerifiedFact(`Assumption verified: ${a}`);
      }
    }
  }

  addDeadEnd(note: string): void {
    const clean = note.trim();
    if (!clean) return;
    if (this.deadEnds[this.deadEnds.length - 1] === clean) return;
    this.deadEnds.push(clean);
    if (this.deadEnds.length > MAX_DEAD_ENDS) this.deadEnds.shift();
  }

  addVerifiedFact(fact: string): void {
    const clean = fact.trim();
    if (!clean) return;
    if (this.verifiedFacts.includes(clean)) return;
    this.verifiedFacts.push(clean);
    if (this.verifiedFacts.length > MAX_VERIFIED_FACTS) {
      this.verifiedFacts.shift();
    }
  }

  hasModifiedFiles(): boolean {
    return this.modifiedFiles.size > 0 || this.lastEditTurn > 0;
  }

  getModifiedFiles(): string[] {
    return [...this.modifiedFiles.keys()];
  }

  isVerifiedForTree(treeFingerprint: string): boolean {
    if (!this.hasModifiedFiles()) return true;
    if (this.lastFailingCheck && this.lastFailingCheck.turn >= this.lastPassingCheckTurn) {
      return false;
    }
    if (this.lastPassingCheckTurn >= this.lastEditTurn && this.lastPassingCheckTurn > 0) {
      if (!treeFingerprint || !this.lastPassingCheckFingerprint) return true;
      return this.lastPassingCheckFingerprint === treeFingerprint;
    }
    return false;
  }

  snapshot(): EvidenceLedgerSnapshot {
    return {
      goal: this.goal,
      taskKey: this.taskKey,
      turnIndex: this.turnIndex,
      compactionEpoch: this.compactionEpoch,
      lastEditTurn: this.lastEditTurn,
      lastPassingCheckTurn: this.lastPassingCheckTurn,
      lastPassingCheckFingerprint: this.lastPassingCheckFingerprint,
      modifiedFiles: this.getModifiedFiles(),
      recentCommands: [...this.recentCommands],
      verificationReceipts: [...this.verificationReceipts],
      deadEnds: [...this.deadEnds],
      verifiedFacts: [...this.verifiedFacts],
      stats: { ...this.stats },
    };
  }

  restore(snap: Partial<EvidenceLedgerSnapshot> | undefined): void {
    if (!snap || typeof snap !== "object") return;
    if (typeof snap.goal === "string") this.goal = snap.goal;
    if (typeof snap.taskKey === "string") this.taskKey = snap.taskKey;
    if (typeof snap.turnIndex === "number") this.turnIndex = snap.turnIndex;
    if (typeof snap.compactionEpoch === "number") {
      this.compactionEpoch = snap.compactionEpoch;
    }
    if (typeof snap.lastEditTurn === "number") {
      this.lastEditTurn = snap.lastEditTurn;
    }
    if (typeof snap.lastPassingCheckTurn === "number") {
      this.lastPassingCheckTurn = snap.lastPassingCheckTurn;
    }
    if (typeof snap.lastPassingCheckFingerprint === "string") {
      this.lastPassingCheckFingerprint = snap.lastPassingCheckFingerprint;
    }
    if (Array.isArray(snap.modifiedFiles)) {
      this.modifiedFiles.clear();
      for (const f of snap.modifiedFiles) {
        this.modifiedFiles.set(f, {
          lastTurn: this.lastEditTurn,
          op: "edit",
          count: 1,
        });
      }
    }
    if (Array.isArray(snap.recentCommands)) {
      this.recentCommands = snap.recentCommands.slice(-MAX_RECENT_COMMANDS);
    }
    if (Array.isArray(snap.verificationReceipts)) {
      this.verificationReceipts = snap.verificationReceipts.slice(-MAX_RECEIPTS);
    }
    if (Array.isArray(snap.deadEnds)) {
      this.deadEnds = snap.deadEnds.slice(-MAX_DEAD_ENDS);
    }
    if (Array.isArray(snap.verifiedFacts)) {
      this.verifiedFacts = snap.verifiedFacts.slice(-MAX_VERIFIED_FACTS);
    }
    if (snap.stats && typeof snap.stats === "object") {
      this.stats = { ...this.stats, ...snap.stats };
    }
  }
}
