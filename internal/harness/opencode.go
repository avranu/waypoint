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
// when unavailable). Overridden in tests so Install never shells out to a
// machine-dependent binary during unit tests.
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
// output (e.g. "opencode v2.4.2", "1.18.32", "v1.2.0"). Returns (0, false) if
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

const (
	// opencodeHookSchema is bumped whenever the generated plugin contract
	// changes. Schema 4 targets OpenCode v2.x (empirically verified against
	// opencode v2.4.2): directory plugin at ~/.config/opencode/plugins/waypoint/index.js
	// exporting default { id: "waypoint", setup(ctx) } with async child_process.execFile,
	// exact single-arg v2 hook signatures (shell.create.before, session.prompt,
	// session.context with {type:"text",text}, session.experimental.idle,
	// tool.execute.before, tool.execute.after mutating ev.result.output/content),
	// child-session detection via parentID / ctx.session.get, and stop_hook_active.
	// Schema 4 adds a permission.evaluate classifier bridge: when the user's
	// pre_tool_guard.py classifier script is present, its auto_approve/deny
	// decisions (and wp's own pre-tool allow) set the permission effect so
	// safe calls run without a prompt in "auto" mode.
	// Schema 5: Stop continuations keep stop_hook_active until the echoed
	// continuation prompt is recognized, context notes are only taken when a
	// system array is present to receive them, and the permission fallback
	// covers grep/glob/webfetch/question/task cache misses.
	// Schema 6: the permission fallback passes the resource as the subagent
	// prompt and covers apply_patch/patch/multiedit/websearch cache misses;
	// cached apply_patch mapping extracts the target path from patchText;
	// on a cache miss, evaluate runs wp pre-tool itself for shell/read/edit/
	// write so wp allow/deny still act.
	// OpenCode 1.x is unsupported (incompatible default-export & loader contracts).
	opencodeHookSchema = 6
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
		PreToolContext:      false, // tool.hook("execute.before") can deny by throwing, not inject context
		PostToolContext:     true,  // tool.hook("execute.after") injects into result.output/content or queues for next context
		DeferredContextHook: false, // PreTool/Stop notes defer via PostTool/prompt additionalContext
		SubagentHooks:       true,  // plugin emits SubagentStart/SubagentStop on root session for child sessions
		StopSystemMessage:   false, // non-continuing Stop SystemMessage is deferred by hook_dispatch.go (durable, no duplicate)
		StandaloneQuota:     true,  // usage syncs from opencode.db without a transcript path in the payload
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

type opencodeWire struct {
	SessionID      string          `json:"session_id"`
	TranscriptPath string          `json:"transcript_path"`
	Cwd            string          `json:"cwd"`
	HookEventName  string          `json:"hook_event_name"`
	Source         string          `json:"source"`
	Model          string          `json:"model"`
	Prompt         string          `json:"prompt"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	ToolUseID      string          `json:"tool_use_id"`
	ToolResponse   json.RawMessage `json:"tool_response"`
	AgentID        string          `json:"agent_id"`
	AgentType      string          `json:"agent_type"`
	Reason         string          `json:"reason"`
	StopHookActive bool            `json:"stop_hook_active"`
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
		Harness:        "opencode",
		Event:          w.HookEventName,
		RawEvent:       w.HookEventName,
		SessionID:      sid,
		TranscriptPath: w.TranscriptPath,
		Cwd:            w.Cwd,
		Source:         w.Source,
		Model:          w.Model,
		Prompt:         w.Prompt,
		ToolUseID:      w.ToolUseID,
		ToolResponse:   w.ToolResponse,
		AgentID:        w.AgentID,
		AgentType:      w.AgentType,
		Reason:         w.Reason,
		StopHookActive: w.StopHookActive,
	}
	if w.ToolName != "" {
		ev.RawToolName = w.ToolName
		ev.RawToolInput = w.ToolInput
		ev.ToolName, ev.ToolInput = NormalizeTool("opencode", w.ToolName, w.ToolInput)
	}
	return ev, nil
}

func (opencodeAdapter) Encode(r Reply) []byte {
	if r.Empty() {
		return []byte("{}\n")
	}
	out := map[string]any{}
	if r.StopTurn {
		out["stop"] = true
		if r.StopReason != "" {
			out["stopReason"] = r.StopReason
		}
		if r.Event == EventPreToolUse && r.Decision == "deny" {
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
// Generated by wp hook opencode. Do not edit by hand; rerun `+"`wp hook opencode`"+` to update.
// Targets OpenCode v2.x (verified on opencode v2.4.2): directory plugin
// (~/.config/opencode/plugins/waypoint/index.js) using async child_process.execFile
// and OpenCode v2's default { id, setup(ctx) } imperative hook API.
import { execFile } from "node:child_process";
import { existsSync } from "node:fs";
import { homedir } from "node:os";

const WP_EXE = %s;
const NO_PROMPTS = %s;

const pendingSystem = new Map();
const toolCallCache = new Map();
const stopActive = new Set();
const pendingStopReason = new Map();
const sessionParents = new Map();
const sessionAgentTypes = new Map();
const subagentStopped = new Set();
const sessionCwd = new Map();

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
  if (NO_PROMPTS && kind === "event") {
    args.push("--no-prompts");
  }
  const failClosed = () =>
    kind === "pre-tool" && process.env.WAYPOINT_RUNNER_READ_ONLY === "1"
      ? { decision: "deny", reason: "Waypoint read-only guard hook failed closed." }
      : {};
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
        if (err) {
          done(failClosed());
          return;
        }
        const trimmed = String(stdout || "").trim();
        if (!trimmed) {
          done({});
          return;
        }
        try {
          done(JSON.parse(trimmed));
        } catch (_) {
          done(failClosed());
        }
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

function resolveClassifier() {
  const fromEnv = process.env.WP_PERMISSION_CLASSIFIER;
  if (fromEnv !== undefined) {
    return fromEnv === "" ? null : fromEnv;
  }
  const home = homedir();
  const candidates = [
    home + "/.gemini/config/hooks/pre_tool_guard.py",
    home + "/.claude/hooks/pre_tool_guard.py",
  ];
  for (const c of candidates) {
    if (existsSync(c)) return c;
  }
  return null;
}

function runClassifier(scriptPath, payload) {
  return new Promise((resolve) => {
    let settled = false;
    const done = (val) => {
      if (settled) return;
      settled = true;
      resolve(val);
    };
    try {
      const child = execFile("python3", [scriptPath], {
        encoding: "utf8",
        timeout: 60000,
        maxBuffer: 4 * 1024 * 1024,
      }, (err, stdout) => {
        if (err) {
          done(null);
          return;
        }
        const first = String(stdout || "").split("\n")[0].trim();
        if (!first) {
          done(null);
          return;
        }
        try {
          done(JSON.parse(first));
        } catch (_) {
          done(null);
        }
      });
      if (child.stdin) {
        child.stdin.on("error", () => {});
        child.stdin.end(JSON.stringify(payload));
      }
    } catch (_) {
      done(null);
    }
  });
}

function mapToolToClassifier(tool, input) {
  const t = String(tool || "").toLowerCase();
  const inp = input && typeof input === "object" ? input : {};
  const p = inp.filePath || inp.file_path || inp.path || "";
  switch (t) {
    case "shell":
    case "bash":
      return { name: "run_command", args: { CommandLine: inp.command || "", Cwd: inp.workdir || inp.cwd || "" } };
    case "read":
      return { name: "read_file", args: { Path: p } };
    case "write":
      return { name: "write_to_file", args: { Path: p, Content: inp.content || "" } };
    case "edit":
    case "multiedit":
    case "patch":
    case "apply_patch": {
      let pp = p;
      if (!pp) {
        const text = [inp.patchText, inp.patch, inp.input].find((v) => typeof v === "string" && v) || "";
        const m = text.match(/\*\*\* (?:Add|Update|Delete) File: (.+)/) || text.match(/^\+\+\+ b\/(.+)$/m);
        if (m) pp = m[1].trim();
      }
      return { name: "replace_file_content", args: { Path: pp, TargetFile: pp } };
    }
    case "grep":
      return { name: "grep_search", args: { Pattern: inp.pattern || "" } };
    case "glob":
      return { name: "find_by_name", args: { Pattern: inp.pattern || "" } };
    case "subagent":
    case "task":
    case "agent":
      return { name: "invoke_subagent", args: { Prompt: inp.prompt || "" } };
    case "question":
      return { name: "ask_question", args: {} };
    case "webfetch":
      return { name: "read_url_content", args: { Url: inp.url || "" } };
    case "websearch":
    case "web_search":
      return { name: "search_web", args: { Query: inp.query || "" } };
    default:
      return { name: String(tool || ""), args: inp };
  }
}

function queueSystemContext(sessionID, text) {
  if (!sessionID || !text) return;
  const prev = pendingSystem.get(sessionID);
  pendingSystem.set(sessionID, prev ? prev + "\n\n" + text : text);
}

async function fetchSessionParent(ctx, sessionID) {
  if (!sessionID) return "";
  if (sessionParents.has(sessionID)) return sessionParents.get(sessionID) || "";
  if (typeof ctx?.session?.get !== "function") return "";
  try {
    const info = await ctx.session.get({ sessionID });
    if (info && typeof info === "object") {
      const dir = info.location?.directory;
      if (typeof dir === "string" && dir.trim() !== "") {
        sessionCwd.set(sessionID, dir);
      }
      if (typeof info.agent === "string" && info.agent.trim() !== "") {
        sessionAgentTypes.set(sessionID, info.agent.trim());
      }
      const parentID = typeof info.parentID === "string" ? info.parentID.trim() : "";
      sessionParents.set(sessionID, parentID);
      return parentID;
    }
  } catch (_) {
    // Do not cache transient lookup failures.
  }
  return "";
}

async function resolveSessionIdentity(ctx, sessionID) {
  if (!sessionID) {
    return { rootSessionID: "", isChild: false, agentType: "" };
  }
  const firstParent = await fetchSessionParent(ctx, sessionID);
  if (!firstParent) {
    return { rootSessionID: sessionID, isChild: false, agentType: "" };
  }
  let cur = firstParent;
  const seen = new Set([sessionID, cur]);
  for (let depth = 0; depth < 16; depth++) {
    const next = await fetchSessionParent(ctx, cur);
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

function agentFields(identity, sessionID) {
  return identity.isChild ? { agent_id: sessionID, agent_type: identity.agentType || "subagent" } : {};
}

async function continueSession(ctx, sessionID, reason) {
  if (!sessionID || !reason) return;
  try {
    if (typeof ctx?.session?.synthetic === "function") {
      await ctx.session.synthetic({
        sessionID,
        text: reason,
        metadata: { source: "waypoint" },
      });
      return;
    }
    if (typeof ctx?.session?.prompt === "function") {
      await ctx.session.prompt({ sessionID, text: reason });
      return;
    }
  } catch (_) {
    // Fall back to queued system context if the session cannot accept input right now.
  }
  queueSystemContext(sessionID, reason);
}

async function handleStop(ctx, sessionID, cwd) {
  if (!sessionID) return;
  const id = await resolveSessionIdentity(ctx, sessionID);
  if (id.isChild) {
    if (!subagentStopped.has(sessionID)) {
      subagentStopped.add(sessionID);
      await runWaypointHook("event", {
        session_id: id.rootSessionID,
        cwd: resolveCwd(ctx, cwd, sessionID, id.rootSessionID),
        hook_event_name: "SubagentStop",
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
  }, 20000);
  if (rep.decision === "continue" && rep.reason) {
    stopActive.add(sessionID);
    pendingStopReason.set(sessionID, rep.reason);
    if (rep.systemMessage) {
      queueSystemContext(sessionID, rep.systemMessage);
    }
    await continueSession(ctx, sessionID, rep.reason);
  } else {
    stopActive.delete(sessionID);
    pendingStopReason.delete(sessionID);
  }
}

async function handleSessionEvent(ctx, event) {
  if (!event || !event.type) return;
  const data = event.data || event.properties || {};
  const sessionID = String(data.sessionID || event.sessionID || "");
  if (!sessionID) return;
  const dir = data.location?.directory || event.location?.directory || "";
  if (event.type === "session.created") {
    if (typeof dir === "string" && dir.trim() !== "") {
      sessionCwd.set(sessionID, dir);
    }
    if (typeof data.agent === "string" && data.agent.trim() !== "") {
      sessionAgentTypes.set(sessionID, data.agent.trim());
    }
    const parentID = typeof data.parentID === "string" ? data.parentID.trim() : "";
    sessionParents.set(sessionID, parentID);
    const id = await resolveSessionIdentity(ctx, sessionID);
    if (id.isChild) {
      subagentStopped.delete(sessionID);
      const rep = await runWaypointHook("event", {
        session_id: id.rootSessionID,
        cwd: resolveCwd(ctx, dir, sessionID, id.rootSessionID),
        hook_event_name: "SubagentStart",
        ...agentFields(id, sessionID),
      }, 10000);
      if (rep.additionalContext) queueSystemContext(sessionID, rep.additionalContext);
      return;
    }
    const rep = await runWaypointHook("event", {
      session_id: sessionID,
      cwd: resolveCwd(ctx, dir, sessionID, sessionID),
      hook_event_name: "SessionStart",
    }, 10000);
    if (rep.additionalContext) queueSystemContext(sessionID, rep.additionalContext);
  } else if (event.type === "session.deleted") {
    const id = await resolveSessionIdentity(ctx, sessionID);
    const cwd = resolveCwd(ctx, dir, sessionID, id.rootSessionID);
    const alreadyStopped = subagentStopped.has(sessionID);
    pendingSystem.delete(sessionID);
    stopActive.delete(sessionID);
    pendingStopReason.delete(sessionID);
    subagentStopped.delete(sessionID);
    sessionParents.delete(sessionID);
    sessionAgentTypes.delete(sessionID);
    sessionCwd.delete(sessionID);
    if (id.isChild) {
      if (!alreadyStopped) {
        await runWaypointHook("event", {
          session_id: id.rootSessionID,
          cwd,
          hook_event_name: "SubagentStop",
          ...agentFields(id, sessionID),
        }, 2000);
      }
      return;
    }
    await runWaypointHook("session-end", {
      session_id: sessionID,
      cwd,
      hook_event_name: "SessionEnd",
    }, 2000);
  }
}

export default {
  id: "waypoint",
  setup: async (ctx) => {
    const disposers = [];
    const track = (handle) => {
      if (handle && typeof handle.dispose === "function") {
        disposers.push(handle);
      }
    };

    const classifierPath = resolveClassifier();

    if (typeof ctx?.shell?.hook === "function") {
      track(await ctx.shell.hook("create.before", async (ev) => {
        if (!ev || !ev.env) return;
        ev.env.OPENCODE = "1";
      }));
    }

    if (typeof ctx?.session?.hook === "function") {
      track(await ctx.session.hook("prompt", async (ev) => {
        const sessionID = String(ev?.sessionID || "");
        if (!sessionID) return;
        const id = await resolveSessionIdentity(ctx, sessionID);
        if (id.isChild) {
          // A child session's prompt is model-written (subagent task/resume),
          // never a human UserPromptSubmit. If this child was previously idle,
          // emit SubagentStart for the resumed turn so SubagentStart/Stop stay balanced.
          if (subagentStopped.delete(sessionID)) {
            const rep = await runWaypointHook("event", {
              session_id: id.rootSessionID,
              cwd: resolveCwd(ctx, "", sessionID, id.rootSessionID),
              hook_event_name: "SubagentStart",
              ...agentFields(id, sessionID),
            }, 10000);
            if (rep.additionalContext) {
              queueSystemContext(sessionID, rep.additionalContext);
            }
          }
          return;
        }
        const prompt = typeof ev?.prompt?.text === "string"
          ? ev.prompt.text
          : (typeof ev?.prompt === "string" ? ev.prompt : "");
        if (pendingStopReason.get(sessionID) === prompt) {
          // Our own Stop continuation coming back: keep stop_hook_active so
          // the next Stop does not continue the turn a second time.
          pendingStopReason.delete(sessionID);
        } else {
          stopActive.delete(sessionID);
          pendingStopReason.delete(sessionID);
        }
        const rep = await runWaypointHook("event", {
          session_id: sessionID,
          cwd: resolveCwd(ctx, "", sessionID, sessionID),
          hook_event_name: "UserPromptSubmit",
          prompt,
        }, 300000);
        if (rep.stop) {
          throw new Error(rep.stopReason || "Stopped by Waypoint");
        }
        if (rep.additionalContext) {
          queueSystemContext(sessionID, rep.additionalContext);
        }
      }));

      track(await ctx.session.hook("context", async (ev) => {
        const sessionID = String(ev?.sessionID || "");
        if (!sessionID) return;
        const ctxText = pendingSystem.get(sessionID);
        if (!ctxText) return;
        if (!Array.isArray(ev?.system)) return;
        pendingSystem.delete(sessionID);
        ev.system.push({ type: "text", text: ctxText });
      }));

      track(await ctx.session.hook("experimental.idle", async (ev) => {
        const sessionID = String(ev?.sessionID || "");
        if (!sessionID) return;
        await handleStop(ctx, sessionID, "");
      }));
    }

    if (typeof ctx?.tool?.hook === "function") {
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
        if (rep.decision === "deny") {
          throw new Error(rep.reason || "Blocked by Waypoint hook");
        }
        const callID = String(ev?.id || "");
        if (callID) {
          toolCallCache.set(callID, {
            tool: String(ev?.tool || ""),
            input: ev?.input ?? {},
            cwd: resolvedCwd,
            wpDecision: rep.decision || "",
            sessionID: id.rootSessionID || sessionID,
          });
          if (toolCallCache.size > 512) {
            toolCallCache.delete(toolCallCache.keys().next().value);
          }
        }
      }));

      track(await ctx.tool.hook("execute.after", async (ev) => {
        toolCallCache.delete(String(ev?.id || ""));
        const sessionID = String(ev?.sessionID || "");
        const id = await resolveSessionIdentity(ctx, sessionID);
        const toolResp = ev?.status === "completed"
          ? (ev?.result?.output ?? ev?.result?.content ?? "")
          : (ev?.error ? String(ev.error?.message || ev.error) : "");
        const rep = await runWaypointHook("post-tool", {
          session_id: id.rootSessionID || sessionID,
          cwd: resolveCwd(ctx, "", sessionID, id.rootSessionID),
          hook_event_name: "PostToolUse",
          tool_name: String(ev?.tool || ""),
          tool_input: ev?.input ?? {},
          tool_use_id: String(ev?.id || ""),
          tool_response: toolResp,
          ...agentFields(id, sessionID),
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
          if (rep.stopReason) {
            queueSystemContext(sessionID, rep.stopReason);
          }
          if (typeof ctx?.session?.interrupt === "function" && sessionID) {
            try {
              await ctx.session.interrupt({ sessionID });
            } catch (_) {
              // Best effort; stopReason is also queued for the next context.
            }
          }
        }
      }));
    }

    if (typeof ctx?.permission?.hook === "function") {
      try {
        track(await ctx.permission.hook("evaluate", async (ev) => {
          if (!ev || ev.effect === "deny") return;
          const action = String(ev.action || "").toLowerCase();
          if (process.env.WAYPOINT_RUNNER_READ_ONLY === "1") {
            const readable = new Set(["read", "grep", "glob", "external_directory"]);
            if (!readable.has(action)) {
              ev.effect = "deny";
              ev.message = "This is a read-only job: Waypoint's guard refused this " + action + " permission.";
              return;
            }
          }
          const callID = String(ev.source?.id || "");
          const cached = callID ? toolCallCache.get(callID) : undefined;
          let mapped = null;
          let conversationId = String(ev.sessionID || "");
          let cwd = "";
          if (cached) {
            mapped = mapToolToClassifier(cached.tool, cached.input);
            conversationId = cached.sessionID || conversationId;
            cwd = cached.cwd || "";
          } else {
            const resource = Array.isArray(ev.resources) && ev.resources.length > 0 ? String(ev.resources[0] || "") : "";
            switch (action) {
              case "shell":
              case "bash":
                mapped = { name: "run_command", args: { CommandLine: resource, Cwd: "" } };
                break;
              case "read":
                mapped = { name: "read_file", args: { Path: resource } };
                break;
              case "edit":
              case "write":
              case "patch":
              case "apply_patch":
              case "multiedit":
                mapped = { name: "replace_file_content", args: { Path: resource, TargetFile: resource } };
                break;
              case "external_directory":
                mapped = { name: "read_file", args: { Path: resource } };
                break;
              case "grep":
                mapped = { name: "grep_search", args: { Pattern: resource } };
                break;
              case "glob":
                mapped = { name: "find_by_name", args: { Pattern: resource } };
                break;
              case "webfetch":
                mapped = { name: "read_url_content", args: { Url: resource } };
                break;
              case "websearch":
              case "web_search":
                mapped = { name: "search_web", args: { Query: resource } };
                break;
              case "question":
                mapped = { name: "ask_question", args: {} };
                break;
              case "task":
              case "subagent":
              case "agent":
                mapped = { name: "invoke_subagent", args: { Prompt: resource } };
                break;
              default:
                return;
            }
            cwd = resolveCwd(ctx, "", String(ev.sessionID || ""), String(ev.sessionID || ""));
          }
          let wpDecision = cached ? cached.wpDecision : "";
          if (!cached && (action === "shell" || action === "bash" || action === "read" || action === "edit" || action === "write")) {
            // Cache miss only; execute.before normally runs first and wp has
            // already decided there.
            const resource = Array.isArray(ev.resources) && ev.resources.length > 0 ? String(ev.resources[0] || "") : "";
            let toolName = action;
            let toolInput = { file_path: resource };
            if (action === "shell" || action === "bash") {
              toolName = "bash";
              toolInput = { command: resource };
            } else if (action === "read") {
              toolName = "read";
            }
            const rootID = await resolveSessionIdentity(ctx, String(ev.sessionID || ""));
            const rep = await runWaypointHook("pre-tool", {
              session_id: rootID.rootSessionID || String(ev.sessionID || ""),
              cwd,
              hook_event_name: "PreToolUse",
              tool_name: toolName,
              tool_input: toolInput,
              tool_use_id: callID,
            }, 30000);
            if (rep.decision === "deny") {
              ev.effect = "deny";
              ev.message = rep.reason || "Blocked by Waypoint hook";
              return;
            }
            wpDecision = rep.decision || "";
          }
          const decision = classifierPath
            ? await runClassifier(classifierPath, {
                conversationId,
                cwd,
                workspacePaths: cwd ? [cwd] : [],
                artifactDirectoryPath: "",
                toolCall: { id: callID, name: mapped.name, args: mapped.args },
              })
            : null;
          if (decision && decision.decision === "deny") {
            ev.effect = "deny";
            ev.message = decision.reason || "Blocked by safety classifier.";
            return;
          }
          if ((decision && decision.decision === "auto_approve") || wpDecision === "allow") {
            ev.effect = "allow";
          }
        }));
      } catch (_) {
        // Permission bridging is best-effort; without it OpenCode keeps its
        // default ask behavior.
      }
    }

    let disposed = false;
    if (typeof ctx?.event?.subscribe === "function") {
      const sub = await ctx.event.subscribe({ types: ["session.created", "session.deleted"] });
      if (sub && typeof sub[Symbol.asyncIterator] === "function") {
        (async () => {
          try {
            for await (const ev of sub) {
              if (disposed) break;
              await handleSessionEvent(ctx, ev);
            }
          } catch (_) {
            // Event stream ended.
          }
        })();
      }
    }

    return async () => {
      disposed = true;
      for (const h of disposers) {
        try {
          await h.dispose();
        } catch (_) {
          // Ignore dispose errors during reload.
        }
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
			// Clean up the empty waypoint/ plugin directory if we created it.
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
	// plugin or leave hooks silently inactive (audit 5745.1; surfaces in wp doctor).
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
		if _, err := tmp.Write(want); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			return res, err
		}
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			return res, err
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return res, err
		}
		if err := os.Rename(tmpPath, path); err != nil {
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
