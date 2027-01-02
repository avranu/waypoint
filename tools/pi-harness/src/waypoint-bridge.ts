import { spawnSync } from "node:child_process";
import type { EvidenceLedger } from "./evidence-ledger.ts";
import type { HarnessConfig, WaypointHookReply } from "./types.ts";

export type WaypointHookRunner = (
  wpBin: string,
  kind: string,
  payloadJson: string,
  timeoutMs: number,
  cwd: string,
) => { status: number | null; stdout: string; stderr: string };

const defaultWaypointHookRunner: WaypointHookRunner = (
  wpBin,
  kind,
  payloadJson,
  timeoutMs,
  cwd,
) => {
  const res = spawnSync(wpBin, ["hook", "run", "--harness", "pi", "--kind", kind], {
    cwd,
    input: payloadJson,
    encoding: "utf8",
    timeout: timeoutMs,
    maxBuffer: 4 * 1024 * 1024,
    env: {
      ...process.env,
      PI_CODING_AGENT: "1",
      PI_HARNESS: "1",
    },
  });
  return {
    status: res.status,
    stdout: res.stdout ?? "",
    stderr: res.stderr ?? "",
  };
};

export const WAYPOINT_BRIDGE_GLOBAL_KEY = Symbol.for("waypoint.pi.bridge.v1");

export function isWaypointSlashCommand(text: string): boolean {
  const trimmed = text.trim();
  return /^(\/wp(\s|$)|\/do(\s|$)|\/ralph(\s|$)|\/keep(\s|$)|\/waypoint:(ralph|do)(\s|$))/.test(
    trimmed,
  );
}

export class WaypointBridge {
  private runner: WaypointHookRunner;
  private pendingInstructions: string[] = [];
  private syncedModel = "";
  private sessionStarted = false;
  private stopActive = false;
  private config: HarnessConfig;
  private ledger: EvidenceLedger;

  constructor(
    config: HarnessConfig,
    ledger: EvidenceLedger,
    runner?: WaypointHookRunner,
  ) {
    this.config = config;
    this.ledger = ledger;
    this.runner = runner ?? defaultWaypointHookRunner;
  }

  private invoke(
    kind: "event" | "pre-tool" | "post-tool" | "stop" | "session-end",
    payload: Record<string, unknown>,
    cwd: string,
    timeoutMs: number,
  ): WaypointHookReply {
    if (!this.config.waypointBridgeEnabled) return {};
    this.ledger.stats.waypointHooksRun += 1;
    const res = this.runner(
      this.config.wpBin,
      kind,
      JSON.stringify(payload),
      timeoutMs,
      cwd,
    );
    if (res.status !== 0 || !res.stdout.trim()) {
      // Fail-closed on pre-tool only in read-only runner mode; fail-open otherwise
      if (kind === "pre-tool" && this.config.readOnly) {
        return {
          decision: "deny",
          reason: "Waypoint pre-tool hook unavailable in read-only runner mode.",
        };
      }
      return {};
    }
    try {
      const parsed = JSON.parse(res.stdout.trim()) as WaypointHookReply;
      return { ...parsed, serverOk: true };
    } catch {
      return {};
    }
  }

  consumePendingInstructions(): string {
    if (this.pendingInstructions.length === 0) return "";
    const joined = this.pendingInstructions.join("\n\n").trim();
    this.pendingInstructions = [];
    return joined;
  }

  onSessionStart(params: {
    sessionId: string;
    transcriptPath?: string;
    cwd: string;
    source: string;
    model?: string;
  }): WaypointHookReply {
    this.sessionStarted = true;
    if (params.model) this.syncedModel = params.model;
    const rep = this.invoke(
      "event",
      {
        session_id: params.sessionId,
        transcript_path: params.transcriptPath ?? "",
        cwd: params.cwd,
        hook_event_name: "SessionStart",
        source: params.source,
        model: params.model ?? "",
      },
      params.cwd,
      10_000,
    );
    if (rep.additionalContext) {
      this.pendingInstructions.push(rep.additionalContext);
    }
    return rep;
  }

  onModelSwitch(params: {
    sessionId: string;
    transcriptPath?: string;
    cwd: string;
    fromModel?: string;
    toModel: string;
  }): WaypointHookReply {
    if (!params.toModel || params.toModel === this.syncedModel) return {};
    const fromModel = params.fromModel || this.syncedModel;
    this.syncedModel = params.toModel;
    const rep = this.invoke(
      "event",
      {
        session_id: params.sessionId,
        transcript_path: params.transcriptPath ?? "",
        cwd: params.cwd,
        hook_event_name: "PostModelSwitch",
        source: "context",
        model: params.toModel,
        from_model: fromModel,
        to_model: params.toModel,
      },
      params.cwd,
      8_000,
    );
    if (rep.additionalContext) {
      this.pendingInstructions.push(rep.additionalContext);
    }
    return rep;
  }

  onUserPrompt(params: {
    sessionId: string;
    transcriptPath?: string;
    cwd: string;
    prompt: string;
    model?: string;
  }): WaypointHookReply {
    this.stopActive = false;
    if (!this.sessionStarted) {
      this.onSessionStart({
        sessionId: params.sessionId,
        transcriptPath: params.transcriptPath,
        cwd: params.cwd,
        source: "startup",
        model: params.model,
      });
    }
    const rep = this.invoke(
      "event",
      {
        session_id: params.sessionId,
        transcript_path: params.transcriptPath ?? "",
        cwd: params.cwd,
        hook_event_name: "UserPromptSubmit",
        prompt: params.prompt,
        model: params.model ?? this.syncedModel,
      },
      params.cwd,
      30_000,
    );
    if (rep.additionalContext) {
      this.pendingInstructions.push(rep.additionalContext);
    }
    return rep;
  }

  onPreTool(params: {
    sessionId: string;
    transcriptPath?: string;
    cwd: string;
    toolCallId: string;
    toolName: string;
    toolInput: Record<string, unknown>;
    model?: string;
  }): WaypointHookReply {
    const rep = this.invoke(
      "pre-tool",
      {
        session_id: params.sessionId,
        transcript_path: params.transcriptPath ?? "",
        cwd: params.cwd,
        hook_event_name: "PreToolUse",
        tool_use_id: params.toolCallId,
        tool_name: params.toolName,
        tool_input: params.toolInput,
        model: params.model ?? this.syncedModel,
      },
      params.cwd,
      30_000,
    );
    if (rep.additionalContext) {
      this.pendingInstructions.push(rep.additionalContext);
    }
    return rep;
  }

  onPostTool(params: {
    sessionId: string;
    transcriptPath?: string;
    cwd: string;
    toolCallId: string;
    toolName: string;
    toolInput: Record<string, unknown>;
    toolResponse: string;
    isError: boolean;
    model?: string;
  }): WaypointHookReply {
    return this.invoke(
      "post-tool",
      {
        session_id: params.sessionId,
        transcript_path: params.transcriptPath ?? "",
        cwd: params.cwd,
        hook_event_name: "PostToolUse",
        tool_use_id: params.toolCallId,
        tool_name: params.toolName,
        tool_input: params.toolInput,
        tool_response: {
          output: params.toolResponse.slice(0, 4000),
          is_error: params.isError,
        },
        model: params.model ?? this.syncedModel,
      },
      params.cwd,
      15_000,
    );
  }

  onPostCompact(params: {
    sessionId: string;
    transcriptPath?: string;
    cwd: string;
    model?: string;
  }): WaypointHookReply {
    this.invoke(
      "event",
      {
        session_id: params.sessionId,
        transcript_path: params.transcriptPath ?? "",
        cwd: params.cwd,
        hook_event_name: "PostCompact",
        model: params.model ?? this.syncedModel,
      },
      params.cwd,
      8_000,
    );
    // Start a fresh instruction delivery epoch just like Claude/OpenCode (Design #552)
    return this.onSessionStart({
      sessionId: params.sessionId,
      transcriptPath: params.transcriptPath,
      cwd: params.cwd,
      source: "compact",
      model: params.model ?? this.syncedModel,
    });
  }

  onStop(params: {
    sessionId: string;
    transcriptPath?: string;
    cwd: string;
    lastAssistantMessage: string;
    model?: string;
  }): WaypointHookReply {
    const rep = this.invoke(
      "stop",
      {
        session_id: params.sessionId,
        transcript_path: params.transcriptPath ?? "",
        cwd: params.cwd,
        hook_event_name: "Stop",
        stop_hook_active: this.stopActive,
        last_assistant_message: params.lastAssistantMessage,
        model: params.model ?? this.syncedModel,
      },
      params.cwd,
      20_000,
    );
    if (rep.decision === "continue") {
      this.stopActive = true;
    }
    return rep;
  }

  onSessionEnd(params: {
    sessionId: string;
    transcriptPath?: string;
    cwd: string;
    reason?: string;
    model?: string;
  }): void {
    this.invoke(
      "session-end",
      {
        session_id: params.sessionId,
        transcript_path: params.transcriptPath ?? "",
        cwd: params.cwd,
        hook_event_name: "SessionEnd",
        reason: params.reason ?? "quit",
        model: params.model ?? this.syncedModel,
      },
      params.cwd,
      5_000,
    );
  }
}
