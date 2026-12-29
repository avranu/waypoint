package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	opencodeVerMu    sync.Mutex
	opencodeVerPath  string
	opencodeVerMtime int64
	opencodeVerCache string
)

// OpenCodeVersionFn reports the installed OpenCode CLI version string (or ""
// when unavailable). Overridden in tests so Install never depends on a
// machine-specific binary.
var OpenCodeVersionFn = detectOpenCodeVersion

func detectOpenCodeVersion() string {
	bin, err := DefaultLookPath("opencode")
	if err != nil || bin == "" {
		return ""
	}
	var mtime int64
	if fi, serr := os.Stat(bin); serr == nil {
		mtime = fi.ModTime().UnixNano()
	}
	opencodeVerMu.Lock()
	if opencodeVerPath == bin && opencodeVerMtime == mtime {
		v := opencodeVerCache
		opencodeVerMu.Unlock()
		return v
	}
	opencodeVerMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output() // #nosec G204 -- looked-up opencode binary
	if err != nil {
		return ""
	}
	ver := strings.TrimSpace(string(out))
	opencodeVerMu.Lock()
	opencodeVerPath, opencodeVerMtime, opencodeVerCache = bin, mtime, ver
	opencodeVerMu.Unlock()
	return ver
}

// parseOpenCodeMajor extracts the major semver number from `opencode --version`
// output (e.g. "opencode v2.6.7", "1.18.32", "v1.2.0"). Returns (0, false) if
// unparseable.
func parseOpenCodeMajor(raw string) (int, bool) {
	for _, tok := range strings.Fields(raw) {
		tok = strings.TrimPrefix(strings.TrimSpace(tok), "v")
		head, _, ok := strings.Cut(tok, ".")
		if !ok || head == "" {
			continue
		}
		if n, err := strconv.Atoi(head); err == nil && n >= 0 {
			return n, true
		}
	}
	return 0, false
}

// OpenCode hooks run through a generated v2 directory plugin
// (~/.config/opencode/plugins/waypoint/index.js), not a hooks.json file:
// OpenCode has no settings-file hook table. The plugin bridges OpenCode's
// imperative v2 hooks (shell.create.before, session.prompt/context/experimental.idle,
// tool.execute.before/after, permission.evaluate, and session.created/deleted/
// model.selected/agent.selected/compaction.ended events) into
// `wp hook run --harness opencode --kind ...` with a canonical JSON payload.
// OpenCode 1.x is unsupported (incompatible default-export & loader contracts).
const (
	opencodeHookSchema = 5
	opencodeHookMarker = "waypoint-opencode-hooks"
)

type opencodeAdapter struct{}

func (opencodeAdapter) Name() string          { return "opencode" }
func (opencodeAdapter) Aliases() []string     { return []string{"open-code"} }
func (opencodeAdapter) Label() string         { return "OpenCode" }
func (opencodeAdapter) AgentIdentity() string { return "opencode" }
func (opencodeAdapter) SchemaVersion() int    { return opencodeHookSchema }

func (opencodeAdapter) Caps() Capabilities {
	return Capabilities{
		Hooks:               true,
		AsyncHooks:          false,
		PreToolContext:      false, // tool.execute.before can deny (throw), not inject context
		PostToolContext:     true,  // tool.execute.after injects into result.output/content or queues for next context
		DeferredContextHook: false, // PreTool/Stop notes defer via PostTool/prompt additionalContext
		SubagentHooks:       true,  // plugin reports child sessions as SubagentStart/Stop on the root session
		StopSystemMessage:   false, // non-continuing Stop SystemMessage is deferred by hook_dispatch.go
	}
}

func opencodeConfigDir(home string, getenv func(string) string) string {
	if getenv != nil {
		if d := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); d != "" {
			return filepath.Join(d, "opencode")
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "opencode")
}

func (opencodeAdapter) ConfigPath(home string, getenv func(string) string) string {
	if getenv != nil {
		if p := strings.TrimSpace(getenv("WP_OPENCODE_PLUGIN")); p != "" {
			return p
		}
	}
	dir := opencodeConfigDir(home, getenv)
	if dir == "" {
		return ""
	}
	// OpenCode v2 auto-discovers plugin directories under plugins/<name>/ and
	// resolves index.js (loose plugins/*.js files are ignored by v2's scanner).
	return filepath.Join(dir, "plugins", "waypoint", "index.js")
}

func (opencodeAdapter) Installed(home string, getenv func(string) string, lookPath func(string) (string, error)) bool {
	if getenv != nil {
		if strings.TrimSpace(getenv("WP_OPENCODE_PLUGIN")) != "" ||
			strings.TrimSpace(getenv("OPENCODE")) != "" ||
			strings.TrimSpace(getenv("OPENCODE_SESSION_ID")) != "" {
			return true
		}
	}
	if lookPath != nil {
		if _, err := lookPath("opencode"); err == nil {
			return true
		}
	}
	dir := opencodeConfigDir(home, getenv)
	return dir != "" && dirExists(dir)
}

// opencodeWire is the plugin's canonical payload to `wp hook run`.
type opencodeWire struct {
	SessionID           string          `json:"session_id"`
	TranscriptPath      string          `json:"transcript_path"`
	Cwd                 string          `json:"cwd"`
	HookEventName       string          `json:"hook_event_name"`
	Source              string          `json:"source"`
	Model               string          `json:"model"`
	FromModel           string          `json:"from_model"`
	ToModel             string          `json:"to_model"`
	EffortRaw           json.RawMessage `json:"effort"`
	Prompt              string          `json:"prompt"`
	ToolName            string          `json:"tool_name"`
	ToolInput           json.RawMessage `json:"tool_input"`
	ToolUseID           string          `json:"tool_use_id"`
	ToolResponse        json.RawMessage `json:"tool_response"`
	AgentID             string          `json:"agent_id"`
	AgentType           string          `json:"agent_type"`
	Reason              string          `json:"reason"`
	StopHookActive      bool            `json:"stop_hook_active"`
	PermissionAction    string          `json:"permission_action"`
	PermissionResources []string        `json:"permission_resources"`
	PermissionEffect    string          `json:"permission_effect"`
	WPDecision          string          `json:"wp_decision"`
	FromCache           bool            `json:"from_cache"`
}

func (opencodeAdapter) Decode(raw []byte) (Event, error) {
	var w opencodeWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return Event{}, err
	}
	sid := strings.TrimSpace(w.SessionID)
	if sid != "" {
		sid = SanitizeSessionID(sid)
	}
	ev := Event{
		Harness:             "opencode",
		Event:               w.HookEventName,
		RawEvent:            w.HookEventName,
		SessionID:           sid,
		TranscriptPath:      w.TranscriptPath,
		Cwd:                 w.Cwd,
		Source:              w.Source,
		Model:               w.Model,
		FromModel:           w.FromModel,
		ToModel:             w.ToModel,
		EffortRaw:           w.EffortRaw,
		Prompt:              w.Prompt,
		ToolUseID:           w.ToolUseID,
		ToolResponse:        w.ToolResponse,
		AgentID:             w.AgentID,
		AgentType:           w.AgentType,
		Reason:              w.Reason,
		StopHookActive:      w.StopHookActive,
		PermissionAction:    w.PermissionAction,
		PermissionResources: w.PermissionResources,
		PermissionEffect:    w.PermissionEffect,
		WPDecision:          w.WPDecision,
		FromCache:           w.FromCache,
	}
	if w.PermissionAction != "" {
		permTool, permInput := NormalizeOpenCodePermission(w.PermissionAction, w.PermissionResources)
		if w.ToolName != "" {
			cachedTool, cachedInput := NormalizeTool("opencode", w.ToolName, w.ToolInput)
			if openCodePermissionMatchesTool(permTool, cachedTool) {
				ev.RawToolName = w.ToolName
				ev.RawToolInput = w.ToolInput
				ev.ToolName, ev.ToolInput = cachedTool, cachedInput
				return ev, nil
			}
		}
		// Permission action is either a non-tool scope (e.g. external_directory,
		// doom_loop, mcp_*) or does not match the cached tool call: judge the
		// actual permission action/resources rather than reusing cached tool args
		// or cached WPDecision.
		ev.FromCache = false
		if ev.WPDecision != "deny" {
			ev.WPDecision = ""
		}
		ev.RawToolName = w.PermissionAction
		ev.ToolName, ev.ToolInput = permTool, permInput
		return ev, nil
	}
	if w.ToolName != "" {
		ev.RawToolName = w.ToolName
		ev.RawToolInput = w.ToolInput
		ev.ToolName, ev.ToolInput = NormalizeTool("opencode", w.ToolName, w.ToolInput)
	}
	return ev, nil
}

// openCodePermissionMatchesTool reports whether an OpenCode permission.evaluate
// action corresponds to the cached tool call from tool.execute.before. Unknown
// or non-tool permissions (external_directory, doom_loop, MCP scopes) return
// false so they are never silently approved under the underlying tool's args.
func openCodePermissionMatchesTool(permTool, cachedTool string) bool {
	if permTool == "" || cachedTool == "" {
		return false
	}
	if permTool == cachedTool {
		return true
	}
	// OpenCode groups file-mutation tools (write, edit, multiedit, patch) under
	// the "edit" permission action.
	if permTool == ToolEdit && (cachedTool == ToolWrite || cachedTool == ToolMultiEdit || cachedTool == ToolNotebookEdit) {
		return true
	}
	return false
}

func (opencodeAdapter) EventForKind(kind string) string {
	switch kind {
	case KindPreTool:
		return EventPreToolUse
	case KindPostTool:
		return EventPostToolUse
	case KindPermission:
		return EventPermission
	case KindStop:
		return EventStop
	case KindSessionEnd:
		return EventSessionEnd
	default:
		return ""
	}
}

// Encode always answers with one JSON object: the plugin parses stdout and
// treats a missing decision as "leave OpenCode's own defaults alone".
func (opencodeAdapter) Encode(r Reply) []byte {
	if r.Empty() && !r.ServerOK {
		return []byte("{}\n")
	}
	out := map[string]any{}
	if r.ServerOK {
		out["serverOk"] = true
	}
	if r.StopTurn {
		out["stop"] = true
		if r.StopReason != "" {
			out["stopReason"] = r.StopReason
		}
		if (r.Event == EventPreToolUse || r.Event == EventPermission) && r.Decision == "deny" {
			out["decision"] = "deny"
			if r.Reason != "" {
				out["reason"] = r.Reason
			}
		}
		b, _ := json.Marshal(out)
		return append(b, '\n')
	}
	switch r.Event {
	case EventPreToolUse:
		if r.Decision == "deny" || r.Decision == "allow" {
			out["decision"] = r.Decision
			if r.Reason != "" {
				out["reason"] = r.Reason
			}
		}
	case EventPermission:
		if r.Decision == "deny" || r.Decision == "allow" || r.Decision == "ask" {
			out["decision"] = r.Decision
			if r.Reason != "" {
				out["reason"] = r.Reason
			}
		}
	case EventStop:
		if r.Decision == "continue" && r.Reason != "" {
			out["decision"] = "continue"
			out["reason"] = r.Reason
		}
	}
	if r.Context != "" {
		out["additionalContext"] = r.Context
	}
	// OpenCode has StopSystemMessage=false, so hook_dispatch.go persists any
	// non-continuing Stop SystemMessage as a durable deferred hook note and
	// delivers it once via additionalContext on the next prompt/tool hook.
	// Omit systemMessage on non-continuing Stop replies to avoid double delivery.
	if r.SystemMessage != "" && (r.Event != EventStop || r.Decision == "continue") {
		out["systemMessage"] = r.SystemMessage
	}
	b, _ := json.Marshal(out)
	return append(b, '\n')
}

func opencodePluginSource(exe string, noPrompts bool) string {
	exeJSON, _ := json.Marshal(exe)
	noPromptsStr := strconv.FormatBool(noPrompts)
	return fmt.Sprintf(`// %s schema=%d no_prompts=%s
// Generated by wp hook opencode. Do not edit by hand; rerun "wp hook opencode" to update.
// Targets OpenCode v2+: directory plugin (~/.config/opencode/plugins/waypoint/index.js)
// using default { id, setup(ctx) } with async child_process.execFile and
// ctx.shell/session/tool/permission/event imperative hooks.
import { execFile } from "node:child_process";
import { statSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";

const WP_EXE = %s;
const NO_PROMPTS = %s;

function envNonEmpty(name) {
  const v = process.env[name];
  return v !== undefined && v !== "";
}

function hasPermissionClassifier() {
  if (Object.prototype.hasOwnProperty.call(process.env, "WP_PERMISSION_CLASSIFIER")) {
    return String(process.env.WP_PERMISSION_CLASSIFIER || "").trim() !== "";
  }
  try {
    const home = homedir();
    return Boolean(home) && !statSync(join(home, ".gemini", "config", "hooks", "pre_tool_guard.py")).isDirectory();
  } catch (_) {
    return false;
  }
}

const HOOK_OK = Symbol("waypoint_hook_ok");
const MAX_SESSIONS = 512;

function boundedSet(map, key, val) {
  map.delete(key);
  map.set(key, val);
  if (map.size > MAX_SESSIONS) {
    map.delete(map.keys().next().value);
  }
}

function boundedAdd(set, key) {
  set.delete(key);
  set.add(key);
  if (set.size > MAX_SESSIONS) {
    set.delete(set.values().next().value);
  }
}

const pendingSystem = new Map();
const toolCallCache = new Map();
const stopActive = new Set();
const pendingStopReason = new Map();
const sessionParents = new Map();
const sessionAgentTypes = new Map();
const sessionCwd = new Map();
const subagentStopped = new Set();
const sessionModels = new Map();
const sessionPrevModel = new Map();
const sessionEfforts = new Map();
const sessionInstrState = new Map();
const sessionPendingWork = new Map();
const pendingCleanups = new Set();
const deletedSessions = new Set();

function isPlaceholderModel(s) {
  if (!s) return true;
  const low = s.toLowerCase();
  return low === "auto" || low === "inherit" || s.startsWith("<");
}

function hasPlaceholderModel(s) {
  const trimmed = String(s || "").trim();
  if (isPlaceholderModel(trimmed)) return true;
  for (const seg of trimmed.split("/")) {
    if (isPlaceholderModel(seg.trim())) return true;
  }
  return false;
}

function formatOpenCodeModel(m) {
  if (!m) return "";
  let out = "";
  if (typeof m === "string") {
    out = m.trim();
  } else if (typeof m === "object") {
    const id = typeof m.id === "string" ? m.id.trim() : (typeof m.modelID === "string" ? m.modelID.trim() : "");
    if (hasPlaceholderModel(id)) return "";
    const providerID = typeof m.providerID === "string" ? m.providerID.trim() : "";
    out = (providerID && !id.startsWith(providerID + "/")) ? (providerID + "/" + id) : id;
  }
  if (hasPlaceholderModel(out)) return "";
  return out;
}

function extractOpenCodeEffort(m) {
  if (!m || typeof m !== "object") return undefined;
  const v = typeof m.variant === "string" ? m.variant.trim().toLowerCase() : "";
  if (v === "minimal" || v === "low" || v === "medium" || v === "high" || v === "xhigh" || v === "max") {
    return { level: v };
  }
  return undefined;
}

function rememberSessionModel(sessionID, rawModel) {
  if (!sessionID || deletedSessions.has(sessionID)) return "";
  const model = formatOpenCodeModel(rawModel);
  if (model) {
    const old = sessionModels.get(sessionID) || "";
    if (old && old !== model && !sessionPrevModel.has(sessionID)) {
      boundedSet(sessionPrevModel, sessionID, old);
    }
    boundedSet(sessionModels, sessionID, model);
    const eff = extractOpenCodeEffort(rawModel);
    if (eff) boundedSet(sessionEfforts, sessionID, eff);
    else sessionEfforts.delete(sessionID);
  }
  return model || sessionModels.get(sessionID) || "";
}

function syncedModel(sessionID) {
  return sessionInstrState.get(sessionID)?.model || "";
}

function instrStateMatches(sessionID, model, agentType, isChild) {
  const st = sessionInstrState.get(sessionID);
  if (!st || !model || st.model !== model) return false;
  if (isChild) return st.agentType === (agentType || "subagent");
  return true;
}

function markInstrSynced(sessionID, model, agentType, isChild) {
  if (!sessionID || !model || deletedSessions.has(sessionID)) return;
  boundedSet(sessionInstrState, sessionID, {
    model,
    agentType: isChild ? (agentType || "subagent") : "",
  });
  sessionPrevModel.delete(sessionID);
}

function modelFields(sessionID) {
  const out = {};
  const m = sessionID ? sessionModels.get(sessionID) : "";
  if (m) out.model = m;
  const eff = sessionID ? sessionEfforts.get(sessionID) : undefined;
  if (eff) out.effort = eff;
  return out;
}

function trackSessionWork(sessionID, fn) {
  if (!sessionID) return fn();
  const prev = sessionPendingWork.get(sessionID) || Promise.resolve();
  const next = prev.catch(() => {}).then(fn);
  const settled = next.catch(() => {});
  sessionPendingWork.set(sessionID, settled);
  settled.finally(() => {
    if (sessionPendingWork.get(sessionID) === settled) {
      sessionPendingWork.delete(sessionID);
    }
  });
  return next;
}

async function waitSessionWork(sessionID) {
  while (sessionID && sessionPendingWork.has(sessionID)) {
    const p = sessionPendingWork.get(sessionID);
    try {
      await p;
    } catch (_) {
      // Ignore errors from prior background session work.
    }
  }
}

function resolveCwd(ctx, fallback, sessionID, rootSessionID) {
  const candidates = [
    fallback,
    sessionID ? sessionCwd.get(sessionID) : "",
    rootSessionID ? sessionCwd.get(rootSessionID) : "",
    typeof ctx?.location?.directory === "string" ? ctx.location.directory : "",
    typeof ctx?.directory === "string" ? ctx.directory : "",
    typeof process?.cwd === "function" ? process.cwd() : "",
  ];
  for (const c of candidates) {
    if (typeof c === "string" && c.trim() !== "") return c;
  }
  return "";
}

function runWaypointHook(kind, payload, timeoutMs) {
  const args = ["hook", "run", "--harness", "opencode", "--kind", kind];
  if (NO_PROMPTS && kind === "event") args.push("--no-prompts");
  const failClosed = () => {
    // Keep pre-tool strictly gated on WAYPOINT_RUNNER_READ_ONLY (never
    // WAYPOINT_RUNNER_READ_JOB) per cmd/wp/read_pictures.go; permission
    // enforces read-only on both runner read-job env vars.
    if (
      (kind === "pre-tool" && envNonEmpty("WAYPOINT_RUNNER_READ_ONLY")) ||
      (kind === "permission" && (envNonEmpty("WAYPOINT_RUNNER_READ_ONLY") || envNonEmpty("WAYPOINT_RUNNER_READ_JOB")))
    ) {
      return { decision: "deny", reason: "Waypoint read-only guard hook failed closed." };
    }
    // Never fail open in --auto / allow-default mode when a custom classifier
    // is configured: downgrade to ask if wp crashes, times out, or emits
    // empty/unparseable output.
    if (kind === "permission" && payload?.permission_effect === "allow" && hasPermissionClassifier()) {
      return { decision: "ask" };
    }
    return {};
  };
  return new Promise((resolve) => {
    let settled = false;
    const done = (val) => {
      if (settled) return;
      settled = true;
      resolve(val);
    };
    try {
      const child = execFile(WP_EXE, args, {
        encoding: "utf8",
        timeout: timeoutMs,
        maxBuffer: 4 * 1024 * 1024,
        env: { ...process.env, OPENCODE: "1" },
      }, (err, stdout) => {
        if (err) { done(failClosed()); return; }
        const trimmed = String(stdout || "").trim();
        if (!trimmed) { done(failClosed()); return; }
        try {
          const parsed = JSON.parse(trimmed);
          if (parsed && typeof parsed === "object" && parsed.serverOk === true) {
            Object.defineProperty(parsed, HOOK_OK, { value: true });
          }
          done(parsed);
        } catch (_) { done(failClosed()); }
      });
      if (child.stdin) {
        child.stdin.on("error", () => {});
        child.stdin.end(JSON.stringify(payload));
      }
    } catch (_) {
      done(failClosed());
    }
  });
}

function queueSystemContext(sessionID, text) {
  if (!sessionID || !text || deletedSessions.has(sessionID)) return;
  const prev = pendingSystem.get(sessionID);
  boundedSet(pendingSystem, sessionID, prev ? prev + "\n\n" + text : text);
}

async function fetchSessionParent(ctx, sessionID, allowDeleted = false) {
  if (!sessionID) return "";
  if (sessionParents.has(sessionID)) return sessionParents.get(sessionID) || "";
  if (!allowDeleted && deletedSessions.has(sessionID)) return "";
  if (typeof ctx?.session?.get !== "function") return "";
  try {
    const info = await ctx.session.get({ sessionID });
    if (!info || typeof info !== "object") return "";
    const parentID = typeof info.parentID === "string" ? info.parentID.trim() : "";
    if (!deletedSessions.has(sessionID)) {
      const dir = info.location?.directory;
      if (typeof dir === "string" && dir.trim() !== "") boundedSet(sessionCwd, sessionID, dir);
      if (typeof info.agent === "string" && info.agent.trim() !== "") {
        boundedSet(sessionAgentTypes, sessionID, info.agent.trim());
      }
      if (info.model && !sessionModels.has(sessionID)) {
        rememberSessionModel(sessionID, info.model);
      }
      boundedSet(sessionParents, sessionID, parentID);
    }
    return parentID;
  } catch (_) {}
  return "";
}

async function resolveSessionIdentity(ctx, sessionID, allowDeleted = false) {
  if (!sessionID) return { rootSessionID: "", isChild: false, agentType: "" };
  const firstParent = await fetchSessionParent(ctx, sessionID, allowDeleted);
  if (!firstParent) return { rootSessionID: sessionID, isChild: false, agentType: "" };
  let cur = firstParent;
  const seen = new Set([sessionID, cur]);
  for (let depth = 0; depth < 16; depth++) {
    const next = await fetchSessionParent(ctx, cur, allowDeleted);
    if (!next || seen.has(next)) break;
    seen.add(next);
    cur = next;
  }
  return {
    rootSessionID: cur,
    isChild: true,
    agentType: sessionAgentTypes.get(sessionID) || "subagent",
  };
}

function agentFields(id, sessionID) {
  return id.isChild ? { agent_id: sessionID, agent_type: id.agentType || "subagent" } : {};
}

async function continueSession(ctx, sessionID, reason) {
  if (!sessionID || !reason) return;
  try {
    if (typeof ctx?.session?.synthetic === "function") {
      await ctx.session.synthetic({ sessionID, text: reason, metadata: { source: "waypoint" } });
      return;
    }
    if (typeof ctx?.session?.prompt === "function") {
      await ctx.session.prompt({ sessionID, text: reason });
      return;
    }
  } catch (_) {}
  queueSystemContext(sessionID, reason);
}

async function handleStop(ctx, sessionID, cwd) {
  if (!sessionID || deletedSessions.has(sessionID)) return;
  let continueReason = "";
  await trackSessionWork(sessionID, async () => {
    if (deletedSessions.has(sessionID)) return;
    const id = await resolveSessionIdentity(ctx, sessionID);
    if (deletedSessions.has(sessionID)) return;
    if (id.isChild) {
      if (!subagentStopped.has(sessionID)) {
        boundedAdd(subagentStopped, sessionID);
        await runWaypointHook("event", {
          session_id: id.rootSessionID,
          cwd: resolveCwd(ctx, cwd, sessionID, id.rootSessionID),
          hook_event_name: "SubagentStop",
          ...modelFields(sessionID),
          ...agentFields(id, sessionID),
        }, 5000);
      }
      return;
    }
    const rep = await runWaypointHook("stop", {
      session_id: sessionID,
      cwd: resolveCwd(ctx, cwd, sessionID, sessionID),
      hook_event_name: "Stop",
      stop_hook_active: stopActive.has(sessionID),
      ...modelFields(sessionID),
    }, 20000);
    if (deletedSessions.has(sessionID)) return;
    if (rep.decision === "continue" && rep.reason) {
      boundedAdd(stopActive, sessionID);
      boundedSet(pendingStopReason, sessionID, rep.reason);
      if (rep.systemMessage) queueSystemContext(sessionID, rep.systemMessage);
      continueReason = rep.reason;
    } else {
      stopActive.delete(sessionID);
      pendingStopReason.delete(sessionID);
    }
  });
  if (continueReason && !deletedSessions.has(sessionID)) {
    await continueSession(ctx, sessionID, continueReason);
  }
}

async function cleanupDeletedSession(ctx, sessionID, dir) {
  await waitSessionWork(sessionID);
  if (!deletedSessions.has(sessionID)) return;
  const id = await resolveSessionIdentity(ctx, sessionID, true);
  const cwd = resolveCwd(ctx, dir, sessionID, id.rootSessionID);
  const alreadyStopped = subagentStopped.has(sessionID);
  const mf = modelFields(sessionID);
  pendingSystem.delete(sessionID);
  stopActive.delete(sessionID);
  pendingStopReason.delete(sessionID);
  subagentStopped.delete(sessionID);
  sessionParents.delete(sessionID);
  sessionAgentTypes.delete(sessionID);
  sessionCwd.delete(sessionID);
  sessionModels.delete(sessionID);
  sessionPrevModel.delete(sessionID);
  sessionEfforts.delete(sessionID);
  sessionInstrState.delete(sessionID);
  sessionPendingWork.delete(sessionID);
  if (id.isChild) {
    if (!alreadyStopped) {
      await runWaypointHook("event", {
        session_id: id.rootSessionID,
        cwd,
        hook_event_name: "SubagentStop",
        ...mf,
        ...agentFields(id, sessionID),
      }, 2000);
    }
    return;
  }
  await runWaypointHook("session-end", {
    session_id: sessionID,
    cwd,
    hook_event_name: "SessionEnd",
    ...mf,
  }, 2000);
}

async function handleSessionEvent(ctx, event) {
  if (!event || !event.type) return;
  const data = event.data || event.properties || {};
  const sessionID = String(data.sessionID || event.sessionID || "");
  if (!sessionID) return;
  const dir = data.location?.directory || event.location?.directory || "";
  if (event.type === "session.created") {
    deletedSessions.delete(sessionID);
    await trackSessionWork(sessionID, async () => {
      if (deletedSessions.has(sessionID)) return;
      if (typeof dir === "string" && dir.trim() !== "") boundedSet(sessionCwd, sessionID, dir);
      if (typeof data.agent === "string" && data.agent.trim() !== "") {
        boundedSet(sessionAgentTypes, sessionID, data.agent.trim());
      }
      rememberSessionModel(sessionID, data.model);
      if (Object.prototype.hasOwnProperty.call(data, "parentID") &&
          (data.parentID === null || typeof data.parentID === "string")) {
        boundedSet(sessionParents, sessionID, typeof data.parentID === "string" ? data.parentID.trim() : "");
      }
      const id = await resolveSessionIdentity(ctx, sessionID);
      if (deletedSessions.has(sessionID)) return;
      const model = sessionModels.get(sessionID) || "";
      if (id.isChild) {
        subagentStopped.delete(sessionID);
        const rep = await runWaypointHook("event", {
          session_id: id.rootSessionID,
          cwd: resolveCwd(ctx, dir, sessionID, id.rootSessionID),
          hook_event_name: "SubagentStart",
          ...modelFields(sessionID),
          ...agentFields(id, sessionID),
        }, 10000);
        if (deletedSessions.has(sessionID)) return;
        if (model && rep[HOOK_OK]) markInstrSynced(sessionID, model, id.agentType, true);
        if (rep.additionalContext) queueSystemContext(sessionID, rep.additionalContext);
        return;
      }
      const rep = await runWaypointHook("event", {
        session_id: sessionID,
        cwd: resolveCwd(ctx, dir, sessionID, sessionID),
        hook_event_name: "SessionStart",
        ...modelFields(sessionID),
      }, 10000);
      if (deletedSessions.has(sessionID)) return;
      if (model && rep[HOOK_OK]) markInstrSynced(sessionID, model, "", false);
      if (rep.additionalContext) queueSystemContext(sessionID, rep.additionalContext);
    });
  } else if (event.type === "session.model.selected") {
    rememberSessionModel(sessionID, data.model);
  } else if (event.type === "session.agent.selected") {
    if (!deletedSessions.has(sessionID) && typeof data.agent === "string" && data.agent.trim() !== "") {
      boundedSet(sessionAgentTypes, sessionID, data.agent.trim());
    }
  } else if (event.type === "session.compaction.ended") {
    await trackSessionWork(sessionID, async () => {
      if (deletedSessions.has(sessionID)) return;
      rememberSessionModel(sessionID, data.model);
      const id = await resolveSessionIdentity(ctx, sessionID);
      if (deletedSessions.has(sessionID) || id.isChild) return;
      const model = sessionModels.get(sessionID) || "";
      const rep = await runWaypointHook("event", {
        session_id: sessionID,
        cwd: resolveCwd(ctx, dir, sessionID, sessionID),
        hook_event_name: "SessionStart",
        source: "compact",
        ...modelFields(sessionID),
      }, 10000);
      if (deletedSessions.has(sessionID)) return;
      if (model && rep[HOOK_OK]) markInstrSynced(sessionID, model, "", false);
      else sessionInstrState.delete(sessionID);
      if (rep.additionalContext) queueSystemContext(sessionID, rep.additionalContext);
    });
  } else if (event.type === "session.deleted") {
    // Mark deleted synchronously, then run per-session drain/cleanup detached
    // from the shared event-subscription loop so an in-flight prompt hook on
    // this deleted session cannot stall events for other sessions.
    boundedAdd(deletedSessions, sessionID);
    const p = cleanupDeletedSession(ctx, sessionID, dir).catch(() => {});
    pendingCleanups.add(p);
    p.finally(() => pendingCleanups.delete(p));
  }
}

export default {
  id: "waypoint",
  setup: async (ctx) => {
    const disposers = [];
    const track = (handle) => {
      if (handle && typeof handle.dispose === "function") disposers.push(handle);
    };

    if (typeof ctx?.shell?.hook === "function") {
      try {
        track(await ctx.shell.hook("create.before", async (ev) => {
          if (ev && ev.env) ev.env.OPENCODE = "1";
        }));
      } catch (e) { console.error("waypoint: shell hook registration failed: " + e); }
    }

    if (typeof ctx?.session?.hook === "function") {
      try {
        track(await ctx.session.hook("prompt", async (ev) => {
          const sessionID = String(ev?.sessionID || "");
          if (!sessionID || deletedSessions.has(sessionID)) return;
          await trackSessionWork(sessionID, async () => {
            if (deletedSessions.has(sessionID)) return;
            const prevModel = syncedModel(sessionID) || sessionPrevModel.get(sessionID) || sessionModels.get(sessionID) || "";
            if (ev?.model) rememberSessionModel(sessionID, ev.model);
            const id = await resolveSessionIdentity(ctx, sessionID);
            if (deletedSessions.has(sessionID)) return;
            if (id.isChild) {
              if (subagentStopped.delete(sessionID)) {
                const model = sessionModels.get(sessionID) || "";
                const rep = await runWaypointHook("event", {
                  session_id: id.rootSessionID,
                  cwd: resolveCwd(ctx, "", sessionID, id.rootSessionID),
                  hook_event_name: "SubagentStart",
                  ...modelFields(sessionID),
                  ...agentFields(id, sessionID),
                }, 10000);
                if (deletedSessions.has(sessionID)) return;
                if (model && rep[HOOK_OK]) markInstrSynced(sessionID, model, id.agentType, true);
                if (rep.additionalContext) queueSystemContext(sessionID, rep.additionalContext);
              }
              return;
            }
            const prompt = typeof ev?.prompt?.text === "string" ? ev.prompt.text
              : (typeof ev?.prompt === "string" ? ev.prompt : "");
            if (ev?.metadata?.source === "waypoint" ||
                (pendingStopReason.has(sessionID) && pendingStopReason.get(sessionID) === prompt)) {
              pendingStopReason.delete(sessionID);
              return;
            }
            stopActive.delete(sessionID);
            pendingStopReason.delete(sessionID);
            const model = sessionModels.get(sessionID) || "";
            const switchFields = (prevModel && model && prevModel !== model) ? { from_model: prevModel } : {};
            const rep = await runWaypointHook("event", {
              session_id: sessionID,
              cwd: resolveCwd(ctx, "", sessionID, sessionID),
              hook_event_name: "UserPromptSubmit",
              prompt,
              ...switchFields,
              ...modelFields(sessionID),
            }, 300000);
            if (rep.stop) throw new Error(rep.stopReason || "Stopped by Waypoint");
            if (deletedSessions.has(sessionID)) return;
            if (model && rep[HOOK_OK]) markInstrSynced(sessionID, model, "", false);
            if (rep.additionalContext) queueSystemContext(sessionID, rep.additionalContext);
          });
        }));

        track(await ctx.session.hook("context", async (ev) => {
          const sessionID = String(ev?.sessionID || "");
          if (!sessionID || deletedSessions.has(sessionID)) return;
          let contextStopReason = "";
          await trackSessionWork(sessionID, async () => {
            if (deletedSessions.has(sessionID)) return;
            const evAgent = typeof ev?.agent === "string"
              ? ev.agent.trim()
              : (typeof ev?.agent?.name === "string" ? ev.agent.name.trim() : "");
            if (evAgent) {
              boundedSet(sessionAgentTypes, sessionID, evAgent);
            }
            const prevModel = syncedModel(sessionID) || sessionPrevModel.get(sessionID) || sessionModels.get(sessionID) || "";
            if (ev?.model) rememberSessionModel(sessionID, ev.model);
            const ctxModel = formatOpenCodeModel(ev?.model) || sessionModels.get(sessionID) || "";
            if (!ctxModel) return;
            const id = await resolveSessionIdentity(ctx, sessionID);
            if (deletedSessions.has(sessionID)) return;
            if (instrStateMatches(sessionID, ctxModel, id.agentType, id.isChild)) return;
            const cwd = resolveCwd(ctx, "", sessionID, id.rootSessionID);
            const rep = id.isChild
              ? await runWaypointHook("event", {
                  session_id: id.rootSessionID,
                  cwd,
                  hook_event_name: "SubagentStart",
                  source: "context",
                  ...modelFields(sessionID),
                  ...agentFields(id, sessionID),
                }, 10000)
              : await runWaypointHook("event", {
                  session_id: sessionID,
                  cwd,
                  hook_event_name: "PostModelSwitch",
                  source: "context",
                  from_model: prevModel,
                  to_model: ctxModel,
                  ...modelFields(sessionID),
                }, 10000);
            if (deletedSessions.has(sessionID)) return;
            if (rep.stop) {
              contextStopReason = String(rep.stopReason || "Stopped by Waypoint");
              return;
            }
            if (rep[HOOK_OK]) markInstrSynced(sessionID, ctxModel, id.agentType, id.isChild);
            if (rep.additionalContext) queueSystemContext(sessionID, rep.additionalContext);
          });
          if (contextStopReason) {
            throw new Error(contextStopReason);
          }
          if (deletedSessions.has(sessionID) || !Array.isArray(ev?.system)) return;
          const text = pendingSystem.get(sessionID);
          if (!text) return;
          pendingSystem.delete(sessionID);
          ev.system.push({ type: "text", text });
        }));

        track(await ctx.session.hook("experimental.idle", async (ev) => {
          const sessionID = String(ev?.sessionID || "");
          if (!sessionID) return;
          await handleStop(ctx, sessionID, "");
        }));
      } catch (e) { console.error("waypoint: session hook registration failed: " + e); }
    }

    if (typeof ctx?.tool?.hook === "function") {
      try {
        track(await ctx.tool.hook("execute.before", async (ev) => {
          const sessionID = String(ev?.sessionID || "");
          const id = await resolveSessionIdentity(ctx, sessionID);
          const resolvedCwd = resolveCwd(ctx, "", sessionID, id.rootSessionID);
          const rep = await runWaypointHook("pre-tool", {
            session_id: id.rootSessionID || sessionID,
            cwd: resolvedCwd,
            hook_event_name: "PreToolUse",
            tool_name: String(ev?.tool || ""),
            tool_input: ev?.input ?? {},
            tool_use_id: String(ev?.id || ""),
            ...agentFields(id, sessionID),
          }, 300000);
          if (rep.decision === "deny" || rep.stop) {
            throw new Error(rep.reason || rep.stopReason || "Blocked by Waypoint hook");
          }
          const callID = String(ev?.id || "");
          if (callID && !deletedSessions.has(sessionID)) {
            boundedSet(toolCallCache, callID, {
              tool: String(ev?.tool || ""),
              input: ev?.input ?? {},
              cwd: resolvedCwd,
              wpDecision: rep.decision || "",
              rootSessionID: id.rootSessionID || sessionID,
              isChild: id.isChild,
              agentID: sessionID,
              agentType: id.agentType || "subagent",
            });
          }
        }));

        track(await ctx.tool.hook("execute.after", async (ev) => {
          const callID = String(ev?.id || "");
          const cached = callID ? toolCallCache.get(callID) : undefined;
          if (callID) toolCallCache.delete(callID);
          const sessionID = String(ev?.sessionID || "");
          const id = await resolveSessionIdentity(ctx, sessionID);
          const toolResp = ev?.status === "completed"
            ? (ev?.result?.output ?? ev?.result?.content ?? "")
            : (ev?.error ? String(ev.error?.message || ev.error) : "");
          const rep = await runWaypointHook("post-tool", {
            session_id: (cached && cached.rootSessionID) || id.rootSessionID || sessionID,
            cwd: (cached && cached.cwd) || resolveCwd(ctx, "", sessionID, id.rootSessionID),
            hook_event_name: "PostToolUse",
            tool_name: String(ev?.tool || (cached && cached.tool) || ""),
            tool_input: ev?.input ?? (cached && cached.input) ?? {},
            tool_use_id: callID,
            tool_response: toolResp,
            ...(cached && cached.isChild ? { agent_id: cached.agentID, agent_type: cached.agentType || "subagent" } : agentFields(id, sessionID)),
          }, 25000);
          if (rep.additionalContext) {
            const reminder = "<system-reminder>\n" + rep.additionalContext + "\n</system-reminder>";
            if (ev?.status === "completed" && ev?.result && typeof ev.result.output === "string") {
              ev.result.output = ev.result.output + "\n\n" + reminder;
            } else if (ev?.status === "completed" && ev?.result && Array.isArray(ev.result.content)) {
              ev.result.content.push({ type: "text", text: reminder });
            } else {
              queueSystemContext(sessionID, rep.additionalContext);
            }
          }
          if (rep.stop) {
            if (rep.stopReason) queueSystemContext(sessionID, rep.stopReason);
            if (typeof ctx?.session?.interrupt === "function" && sessionID) {
              try { await ctx.session.interrupt({ sessionID }); } catch (_) {}
            }
          }
        }));
      } catch (e) { console.error("waypoint: tool hook registration failed: " + e); }
    }

    if (typeof ctx?.permission?.hook === "function") {
      try {
        track(await ctx.permission.hook("evaluate", async (ev) => {
          if (!ev || ev.effect === "deny") return;
          const sessionID = String(ev.sessionID || "");
          const callID = String(ev.source?.id || "");
          const cached = callID ? toolCallCache.get(callID) : undefined;
          let rootSessionID = sessionID;
          let cwd = "";
          let agentPayload = {};
          if (cached) {
            rootSessionID = cached.rootSessionID || sessionID;
            cwd = cached.cwd || resolveCwd(ctx, "", sessionID, rootSessionID);
            if (cached.isChild) {
              agentPayload = { agent_id: cached.agentID, agent_type: cached.agentType || "subagent" };
            }
          } else {
            const id = await resolveSessionIdentity(ctx, sessionID);
            rootSessionID = id.rootSessionID || sessionID;
            cwd = resolveCwd(ctx, "", sessionID, rootSessionID);
            agentPayload = agentFields(id, sessionID);
          }
          const payload = {
            session_id: rootSessionID,
            cwd,
            hook_event_name: "PermissionEvaluate",
            tool_use_id: callID,
            permission_action: String(ev.action || ""),
            permission_resources: Array.isArray(ev.resources) ? ev.resources.map((r) => String(r ?? "")) : [],
            permission_effect: String(ev.effect || ""),
            from_cache: Boolean(cached),
            ...agentPayload,
          };
          if (cached) {
            payload.tool_name = cached.tool;
            payload.tool_input = cached.input;
            payload.wp_decision = cached.wpDecision;
          }
          const rep = await runWaypointHook("permission", payload, 120000);
          if (rep.decision === "deny" || rep.stop) {
            ev.effect = "deny";
            ev.message = rep.reason || rep.stopReason || "Blocked by Waypoint hook";
          } else if (rep.decision === "allow") {
            ev.effect = "allow";
          } else if (rep.decision === "ask") {
            ev.effect = "ask";
          }
        }));
      } catch (e) { console.error("waypoint: permission hook registration failed: " + e); }
    }

    let disposed = false;
    if (typeof ctx?.event?.subscribe === "function") {
      try {
        const sub = await ctx.event.subscribe({
          types: [
            "session.created",
            "session.deleted",
            "session.model.selected",
            "session.agent.selected",
            "session.compaction.ended",
          ],
        });
        if (sub && typeof sub[Symbol.asyncIterator] === "function") {
          (async () => {
            try {
              for await (const ev of sub) {
                if (disposed) break;
                await handleSessionEvent(ctx, ev);
              }
            } catch (_) {}
          })();
        }
      } catch (e) { console.error("waypoint: event subscription failed: " + e); }
    }

    return async () => {
      disposed = true;
      for (const h of disposers) {
        try { await h.dispose(); } catch (_) {}
      }
      if (pendingCleanups.size > 0) {
        await Promise.allSettled([...pendingCleanups]);
      }
    };
  },
};
`, opencodeHookMarker, opencodeHookSchema, noPromptsStr, string(exeJSON), noPromptsStr)
}

func (opencodeAdapter) Install(path string, opts InstallOpts) (InstallResult, error) {
	if path == "" {
		return InstallResult{}, errors.New("opencode plugin path is empty")
	}
	path = configTarget(path)
	res := InstallResult{Path: path}
	old, err := os.ReadFile(path) // #nosec G304 -- user's opencode plugin path
	existed := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, err
	}
	ours := existed && bytes.Contains(old, []byte(opencodeHookMarker))
	// Locate any legacy loose plugins/waypoint.js written by older schemas so
	// both install (migration) and uninstall handle it cleanly.
	var legacyPath string
	if filepath.Base(path) == "index.js" && filepath.Base(filepath.Dir(path)) == "waypoint" {
		cand := configTarget(filepath.Join(filepath.Dir(filepath.Dir(path)), "waypoint.js"))
		if lb, lerr := os.ReadFile(cand); lerr == nil && bytes.Contains(lb, []byte(opencodeHookMarker)) { // #nosec G304 -- legacy waypoint opencode plugin
			legacyPath = cand
		}
	}
	res.Present = ours
	if existed && !ours {
		return res, fmt.Errorf("%s already exists and is not managed by Waypoint; move or remove it before running wp hook opencode", path)
	}
	if opts.OnlyIfInstalled && !ours && legacyPath == "" {
		return res, nil
	}
	if opts.Uninstall {
		if !ours && legacyPath == "" {
			return res, nil
		}
		res.Changed = true
		if opts.DryRun {
			return res, nil
		}
		if ours {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return res, err
			}
			// Drop the plugin directory too when Waypoint created it and it is empty.
			if filepath.Base(path) == "index.js" && filepath.Base(filepath.Dir(path)) == "waypoint" {
				_ = os.Remove(filepath.Dir(path))
			}
		}
		if legacyPath != "" {
			if err := os.Remove(legacyPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return res, err
			}
			res.Notes = append(res.Notes, "removed legacy loose waypoint.js plugin")
		}
		return res, nil
	}
	// Refuse explicitly if OpenCode 1.x is installed: schema 4 targets OpenCode
	// v2+ (plugins/waypoint/index.js) and must not silently delete a working 1.x
	// plugin or leave hooks silently inactive.
	ver := strings.TrimSpace(OpenCodeVersionFn())
	if major, ok := parseOpenCodeMajor(ver); ok && major < 2 {
		return res, fmt.Errorf("OpenCode %s detected: Waypoint's OpenCode hooks require OpenCode v2+ (plugins/waypoint/index.js); upgrade OpenCode to v2+ before running wp hook opencode", ver)
	}
	noPrompts := opts.NoPrompts
	if opts.KeepNoPrompts && ours {
		noPrompts = bytes.Contains(old, []byte("no_prompts=true"))
	}
	res.NoPrompts = noPrompts
	exe := opts.Exe
	if exe == "" {
		exe = "wp"
	}
	want := []byte(opencodePluginSource(exe, noPrompts))
	if existed && bytes.Equal(old, want) && legacyPath == "" {
		return res, nil
	}
	res.Changed = true
	if opts.DryRun {
		return res, nil
	}
	if !existed || !bytes.Equal(old, want) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return res, err
		}
		if existed {
			bak, berr := writeBackupFile(path, old)
			if berr == nil {
				res.Backup = bak
			}
		}
		tmp, err := os.CreateTemp(filepath.Dir(path), ".waypoint-opencode-*")
		if err != nil {
			return res, err
		}
		tmpPath := tmp.Name()
		fail := func(err error) (InstallResult, error) {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			return res, err
		}
		if _, err := tmp.Write(want); err != nil {
			return fail(err)
		}
		if err := tmp.Chmod(0o600); err != nil {
			return fail(err)
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return res, err
		}
		if err := os.Rename(tmpPath, path); err != nil { // #nosec G703 -- atomic replace of the plugin Install just wrote
			_ = os.Remove(tmpPath)
			return res, err
		}
	}
	if legacyPath != "" {
		_ = os.Remove(legacyPath)
		res.Notes = append(res.Notes, "removed legacy loose waypoint.js plugin (replaced by waypoint/index.js for OpenCode v2)")
	}
	return res, nil
}
