export type ModelFamily =
  | "claude"
  | "gemini"
  | "deepseek"
  | "muse-ember"
  | "qwen"
  | "codex"
  | "generic";

export interface ModelProfile {
  family: ModelFamily;
  guidance: string;
  maxProbeStreak: number;
  maxSingleToolStreak: number;
  maxPostPassStreak: number;
  maxOutputTokensCap?: number;
  nudgeSingleToolTurns: boolean;
}

export interface HarnessConfig {
  wpBin: string;
  safetyClassifierPath: string;
  safetyClassifierEnabled: boolean;
  waypointBridgeEnabled: boolean;
  tokenOptimizerEnabled: boolean;
  completionGateEnabled: boolean;
  smartCompactionEnabled: boolean;
  autoRunVerifyProbe: boolean;
  independentVerifyModel?: string;
  unattended: boolean;
  readOnly: boolean;
  runnerJob: boolean;
  guardOff: boolean;
  allowProtectedEdits: boolean;
  dedupMinBytes: number;
  maxToolOutputBytes: number;
  maxToolOutputLines: number;
  contextPruneAfterTurns: number;
  contextPruneMinBytes: number;
  completionMaxGateRetries: number;
  denyLoopThreshold: number;
  spillDir: string;
}

export interface ReadRecord {
  key: string;
  path: string;
  offset?: number;
  limit?: number;
  turn: number;
  epoch: number;
  bytes: number;
  lines: number;
  hash: string;
  headLine: string;
  tailLine: string;
  invalidated: boolean;
}

export interface CommandReceipt {
  turn: number;
  command: string;
  exitCode: number;
  isCheck: boolean;
  isTest: boolean;
  isMutating: boolean;
  summary: string;
  treeFingerprint: string;
  timestamp: number;
}

export interface VerificationReceipt {
  kind: "verify_work" | "independent_verify" | "auto_probe";
  passed: boolean;
  treeFingerprint: string;
  turn: number;
  timestamp: number;
  checksRun: string[];
  summary: string;
  model?: string;
  gaps?: string[];
  assumptionsChecked?: string[];
}

export interface HarnessStats {
  duplicateReadsSaved: number;
  bytesSavedByDedup: number;
  bytesSavedByTruncation: number;
  contextEditsPruned: number;
  safetyBlocks: number;
  unverifiedStopsCaught: number;
  autoChecksPassedZeroToken: number;
  nudgesEmitted: number;
  waypointHooksRun: number;
}

export interface EvidenceLedgerSnapshot {
  goal: string;
  taskKey: string;
  turnIndex: number;
  compactionEpoch: number;
  lastEditTurn: number;
  lastPassingCheckTurn: number;
  lastPassingCheckFingerprint: string;
  modifiedFiles: string[];
  recentCommands: CommandReceipt[];
  verificationReceipts: VerificationReceipt[];
  deadEnds: string[];
  verifiedFacts: string[];
  stats: HarnessStats;
}

export interface SafetyDecision {
  decision: "auto_approve" | "allow" | "deny" | "ask" | "force_ask";
  reason?: string;
  tier: "tier0" | "agent_kit" | "classifier" | "unattended_web" | "fallback";
}

export interface WaypointHookReply {
  stop?: boolean;
  stopReason?: string;
  decision?: "allow" | "deny" | "ask" | "continue" | "";
  reason?: string;
  additionalContext?: string;
  systemMessage?: string;
  serverOk?: boolean;
}
