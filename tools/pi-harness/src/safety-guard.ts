import { spawnSync } from "node:child_process";
import * as crypto from "node:crypto";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import type { HarnessConfig, SafetyDecision } from "./types.ts";

const READ_ONLY_ALLOWLIST = new Set([
  "read",
  "grep",
  "find",
  "ls",
  "wp_code",
  "tool_search",
]);

const WEB_TOOLS = new Set([
  "web_search",
  "websearch",
  "web_fetch",
  "webfetch",
  "search_web",
  "read_url_content",
]);

const HARD_SENSITIVE_READ_FRAGMENTS = [
  "/.ssh/",
  "/.aws/",
  "/.gnupg/",
  "/.kube/",
  "/.netrc",
  "/.npmrc",
  "/.pypirc",
  "/.git-credentials",
  "/.pgpass",
  "/.docker/config.json",
  "/.config/gh/hosts.yml",
  "/.t3/userdata/",
  "antigravity-oauth-token",
  "/.claude/.credentials.json",
  "/.pi/agent/auth.json",
  "/etc/shadow",
  "/etc/sudoers",
];

const SECRET_BASENAME_RE =
  /^(\.env(\..+)?|id_(rsa|ed25519|ecdsa|dsa)(\.pub)?|credentials\.json|secrets\.(json|ya?ml|toml)|.*\.(pem|key|p12|pfx))$/i;

const PROC_SENSITIVE_RE = /^\/proc\/[^/]+\/(environ|mem|maps|cmdline)$/;

const HARD_PROTECTED_WRITE_FRAGMENTS = [
  "/.gemini/config/hooks",
  "/.gemini/antigravity-cli/settings.json",
  "/.t3/userdata/",
  "/.claude/settings",
  "/.claude/hooks",
  "/.pi/agent/auth.json",
  "/.git/hooks/",
  "/.git/config",
  "/.gitconfig",
  "/.bashrc",
  "/.bash_profile",
  "/.zshrc",
  "/.profile",
];

const SYSTEM_WRITE_PREFIXES = [
  "/etc/",
  "/usr/",
  "/bin/",
  "/sbin/",
  "/boot/",
  "/lib/",
  "/lib64/",
  "/System/",
];

const REPO_PROTECTED_FILES = new Set([
  "AGENTS.md",
  "CLAUDE.md",
  "CLAUDE.local.md",
  "docs/internal/GOALS.md",
  ".waypoint/pre-push",
  ".waypoint/protected-paths",
]);

const REPO_PROTECTED_PREFIXES = [
  ".github/workflows/",
  ".forgejo/workflows/",
  ".claude/hooks/",
];

const CATASTROPHIC_SHELL_PATTERNS: Array<{ re: RegExp; reason: string }> = [
  {
    re: /(^|[;&|]\s*)(sudo|su|doas|pkexec)\b/,
    reason: "Privilege escalation (sudo/su/doas/pkexec) is blocked.",
  },
  {
    re: /\b(curl|wget)\b[^|]*\|\s*(ba|z|da)?sh\b/,
    reason: "Piping remote downloads directly into a shell is blocked.",
  },
  {
    re: /\bbase64\s+(-d|--decode)\b[^|]*\|\s*(ba|z|da)?sh\b/,
    reason: "Piping decoded payloads into a shell is blocked.",
  },
  {
    re: /\b(mkfs(\.[a-z0-9]+)?|fdisk|parted|wipefs|shred)\b/,
    reason: "Destructive disk/filesystem command is blocked.",
  },
  {
    re: /\bdd\b[^\n]*\bof=\/dev\//,
    reason: "Raw device write via dd is blocked.",
  },
  {
    re: /\brm\b[^\n]*--no-preserve-root/,
    reason: "rm --no-preserve-root is blocked.",
  },
  {
    re: /\brm\b[^\n]*-(?:[a-zA-Z]*r[a-zA-Z]*f|[a-zA-Z]*f[a-zA-Z]*r)[a-zA-Z]*\s+(\/(\s|$)|~(\s|\/|$)|\$HOME(\s|\/|$)|\.\.?(\s|\/|$)|\.git(\s|\/|$))/,
    reason: "Catastrophic recursive rm target is blocked.",
  },
  {
    re: /\bgit\s+push\b[^\n]*(\s--force(\s|$)|\s-f(\s|$)|\s--force-with-lease[^\n]*\b(main|master)\b)/,
    reason: "Force-pushing git branches is blocked.",
  },
  {
    re: /\bgit\s+reset\s+--hard\b/,
    reason: "git reset --hard destroys uncommitted work and is blocked.",
  },
  {
    re: /\bgit\s+clean\s+-[a-zA-Z]*f/,
    reason: "git clean -f destroys untracked files and is blocked.",
  },
  {
    re: /\b(crontab|systemctl|launchctl|visudo|useradd|usermod|passwd)\b/,
    reason: "System service/account mutation is blocked.",
  },
  {
    re: /\/dev\/(tcp|udp)\//,
    reason: "Raw shell network device access (/dev/tcp or /dev/udp) is blocked.",
  },
  {
    re: /:\(\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;\s*:/,
    reason: "Fork bomb detected and blocked.",
  },
  {
    re: /\b(LD_PRELOAD|DYLD_INSERT_LIBRARIES|BASH_ENV)\s*=/,
    reason: "Dynamic linker / shell startup env injection is blocked.",
  },
];

// Strip quoted prose from commit/wp message flags so commit text mentioning
// dangerous commands doesn't trigger false positives.
export function stripProseMessageArgs(cmd: string): string {
  // Strip single-quoted and double-quoted heredoc bodies (<< 'EOF' ... EOF)
  let out = cmd.replace(
    /<<-?\s*(['"])([A-Za-z0-9_]+)\1[\s\S]*?\n\2(?=\s|$)/g,
    "<<$1$2$1 <heredoc>",
  );
  // Strip -m/--message/--summary/-d/--description quoted values on git/wp
  out = out.replace(
    /(\b(?:git|wp)\b[^\n]*?\s(?:-m|--message|--summary|-d|--description)\s+)(?:"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*')/g,
    "$1<prose>",
  );
  return out;
}

function normalizePathForCheck(rawPath: string, cwd: string): string {
  const expanded = rawPath.startsWith("~/")
    ? path.join(os.homedir(), rawPath.slice(2))
    : rawPath;
  return path.resolve(cwd, expanded).replace(/\\/g, "/");
}

export function isSensitiveReadPath(filePath: string, cwd: string): boolean {
  const norm = normalizePathForCheck(filePath, cwd);
  const base = path.basename(norm);
  if (PROC_SENSITIVE_RE.test(norm)) return true;
  if (SECRET_BASENAME_RE.test(base)) return true;
  for (const frag of HARD_SENSITIVE_READ_FRAGMENTS) {
    if (norm.includes(frag)) return true;
  }
  return false;
}

export function isProtectedWritePath(
  filePath: string,
  cwd: string,
  allowProtectedEdits: boolean,
): string | null {
  const norm = normalizePathForCheck(filePath, cwd);
  for (const prefix of SYSTEM_WRITE_PREFIXES) {
    if (norm.startsWith(prefix)) {
      return `Writing to system path (${prefix}) is blocked.`;
    }
  }
  for (const frag of HARD_PROTECTED_WRITE_FRAGMENTS) {
    if (norm.includes(frag)) {
      return `Writing to protected path (${frag}) is blocked.`;
    }
  }
  if (!allowProtectedEdits) {
    const rel = path.relative(path.resolve(cwd), norm).replace(/\\/g, "/");
    if (!rel.startsWith("..")) {
      if (REPO_PROTECTED_FILES.has(rel)) {
        return `Direct edits to protected repository file ${rel} are blocked. Use wp new / wp page / wp request change instead (or set WP_ALLOW_PROTECTED_EDITS=1 if explicitly authorized).`;
      }
      for (const prefix of REPO_PROTECTED_PREFIXES) {
        if (rel.startsWith(prefix)) {
          return `Direct edits under protected path ${prefix} are blocked. File a Waypoint change request instead.`;
        }
      }
    }
  }
  return null;
}

export function extractTargetPath(
  toolName: string,
  input: Record<string, unknown>,
): string | undefined {
  const candidates = ["path", "file_path", "filePath", "target", "Path"];
  for (const key of candidates) {
    const v = input[key];
    if (typeof v === "string" && v.trim().length > 0) return v.trim();
  }
  if (toolName === "grep" || toolName === "find" || toolName === "ls") {
    const dir = input.dir ?? input.directory;
    if (typeof dir === "string" && dir.trim().length > 0) return dir.trim();
  }
  return undefined;
}

export function mapPiToolToClassifier(
  toolName: string,
  input: Record<string, unknown>,
): { name: string; args: Record<string, unknown> } {
  const lower = toolName.toLowerCase();
  switch (lower) {
    case "bash":
    case "powershell":
      return {
        name: "run_command",
        args: {
          CommandLine: String(input.command ?? ""),
          ...(input.cwd ? { Cwd: String(input.cwd) } : {}),
        },
      };
    case "read":
      return {
        name: "read_file",
        args: {
          Path: String(input.path ?? input.file_path ?? ""),
          ...(input.offset !== undefined ? { StartLine: input.offset } : {}),
          ...(input.limit !== undefined ? { EndLine: Number(input.offset ?? 1) + Number(input.limit) - 1 } : {}),
        },
      };
    case "write":
      return {
        name: "write_to_file",
        args: {
          TargetFile: String(input.path ?? input.file_path ?? ""),
          CodeContent: String(input.content ?? ""),
        },
      };
    case "edit":
      return {
        name: "replace_file_content",
        args: {
          TargetFile: String(input.path ?? input.file_path ?? ""),
          TargetContent: String(input.oldText ?? input.old_string ?? ""),
          ReplacementContent: String(input.newText ?? input.new_string ?? ""),
        },
      };
    case "grep":
      return { name: "grep_search", args: input };
    case "find":
      return { name: "find_by_name", args: input };
    case "ls":
      return { name: "list_dir", args: input };
    default:
      return { name: toolName, args: input };
  }
}

export interface ClassifierRunner {
  (payloadJson: string, classifierPath: string): {
    status: number | null;
    stdout: string;
    stderr: string;
  };
}

const defaultClassifierRunner: ClassifierRunner = (
  payloadJson: string,
  classifierPath: string,
) => {
  const res = spawnSync("python3", [classifierPath], {
    input: payloadJson,
    encoding: "utf8",
    timeout: 45_000,
    maxBuffer: 4 * 1024 * 1024,
    env: { ...process.env, PI_HARNESS: "1" },
  });
  return {
    status: res.status,
    stdout: res.stdout ?? "",
    stderr: res.stderr ?? "",
  };
};

export class SafetyGuard {
  private denyCounts = new Map<string, number>();
  private config: HarnessConfig;
  private runner: ClassifierRunner;

  constructor(
    config: HarnessConfig,
    runner?: ClassifierRunner,
  ) {
    this.config = config;
    this.runner = runner ?? defaultClassifierRunner;
  }

  private recordDeny(toolName: string, target: string): number {
    const key = crypto
      .createHash("sha256")
      .update(`${toolName}\0${target.slice(0, 120)}`)
      .digest("hex")
      .slice(0, 16);
    const next = (this.denyCounts.get(key) ?? 0) + 1;
    this.denyCounts.set(key, next);
    return next;
  }

  private withDenyLoopGuidance(
    toolName: string,
    target: string,
    reason: string,
  ): string {
    const count = this.recordDeny(toolName, target);
    if (count >= this.config.denyLoopThreshold) {
      return `${reason}\n[Deny-loop guard (${count}x): stop retrying or rephrasing this blocked operation. Change strategy, skip it, or file a Waypoint request (e.g. \`wp request change <path> --from /tmp/proposed-file\` or \`wp request run "<cmd>" -d "<why>"\`).]`;
    }
    return reason;
  }

  evaluate(params: {
    toolCallId: string;
    toolName: string;
    input: Record<string, unknown>;
    cwd: string;
    sessionId: string;
    transcriptPath?: string;
    lastHumanPrompt: string;
  }): SafetyDecision {
    const { toolName, input, cwd } = params;
    const lower = toolName.toLowerCase();

    // 1. Read-only runner lock (always enforced even if WP_GUARD=off)
    if (this.config.readOnly && !READ_ONLY_ALLOWLIST.has(lower)) {
      return {
        decision: "deny",
        tier: "tier0",
        reason: this.withDenyLoopGuidance(
          toolName,
          lower,
          `Tool "${toolName}" is blocked in read-only runner mode (WAYPOINT_RUNNER_READ_ONLY=1).`,
        ),
      };
    }

    // 2. Unattended web-search soft redirect (WP-3024 / WP-3025 fix)
    if (this.config.unattended && WEB_TOOLS.has(lower)) {
      return {
        decision: "deny",
        tier: "unattended_web",
        reason: this.withDenyLoopGuidance(
          toolName,
          lower,
          "Web search/fetch is disabled in unattended local coding runs. Inspect the local repository, installed packages, or stdlib directly instead.",
        ),
      };
    }

    if (this.config.guardOff) {
      return { decision: "auto_approve", tier: "tier0" };
    }

    // 3. Tier-0 deterministic file path & secret checks
    const targetPath = extractTargetPath(lower, input);
    if (targetPath) {
      if (lower === "read" || lower === "grep" || lower === "find" || lower === "ls") {
        if (isSensitiveReadPath(targetPath, cwd)) {
          return {
            decision: "deny",
            tier: "tier0",
            reason: this.withDenyLoopGuidance(
              toolName,
              targetPath,
              `Reading sensitive credential/secret path "${targetPath}" is blocked.`,
            ),
          };
        }
      }
      if (lower === "write" || lower === "edit") {
        const writeErr = isProtectedWritePath(
          targetPath,
          cwd,
          this.config.allowProtectedEdits,
        );
        if (writeErr) {
          return {
            decision: "deny",
            tier: "agent_kit",
            reason: this.withDenyLoopGuidance(toolName, targetPath, writeErr),
          };
        }
        if (isSensitiveReadPath(targetPath, cwd)) {
          return {
            decision: "deny",
            tier: "tier0",
            reason: this.withDenyLoopGuidance(
              toolName,
              targetPath,
              `Writing sensitive credential/secret path "${targetPath}" is blocked.`,
            ),
          };
        }
      }
    }

    // 4. Tier-0 deterministic shell checks
    if (lower === "bash" || lower === "powershell") {
      const rawCmd = String(input.command ?? "");
      const scrubbed = stripProseMessageArgs(rawCmd);

      for (const pat of CATASTROPHIC_SHELL_PATTERNS) {
        if (pat.re.test(scrubbed)) {
          return {
            decision: "deny",
            tier: "tier0",
            reason: this.withDenyLoopGuidance(toolName, rawCmd, pat.reason),
          };
        }
      }

      // Bounded background loop check (from agent-kit safety plugin)
      if (
        Boolean(input.run_in_background) &&
        /\b(while\s+(true|:)|until\b)/.test(scrubbed) &&
        !/\btimeout\s+\d+/.test(scrubbed)
      ) {
        return {
          decision: "deny",
          tier: "agent_kit",
          reason: this.withDenyLoopGuidance(
            toolName,
            rawCmd,
            "Unbounded background while/until loop is blocked. Bound it with `timeout <N>` or a fixed `for i in $(seq 1 N)` loop.",
          ),
        };
      }

      // Catch shell reads/accesses of sensitive credential files even without external classifier
      const sensitiveShellRe =
        /(?:^|[\s"'=:])(?:~?\/?(?:[^\s"'/]*\/)*)(?:\.env(?:\.[A-Za-z0-9_.-]+)?|\.ssh\/[^\s"']+|id_(?:rsa|ed25519|ecdsa)|\.aws\/credentials|\.git-credentials|\.netrc|\.npmrc|\.pi\/agent\/auth\.json|\/etc\/shadow|\/proc\/[^/\s]+\/environ)(?=$|[\s"'`;|&)])/;
      if (sensitiveShellRe.test(scrubbed)) {
        return {
          decision: "deny",
          tier: "tier0",
          reason: this.withDenyLoopGuidance(
            toolName,
            rawCmd,
            "Shell access to sensitive credential/secret files (.env, .ssh, auth.json, etc.) is blocked.",
          ),
        };
      }

      // Catch obvious shell mutators targeting protected repo files
      if (!this.config.allowProtectedEdits) {
        for (const pfile of REPO_PROTECTED_FILES) {
          const escaped = pfile.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
          const mutatorRe = new RegExp(
            `(?:sed\\s+-i|perl\\s+-i|tee\\b|mv\\b|cp\\b|rm\\b|>>?)[^\\n]*\\b${escaped}\\b`,
          );
          if (mutatorRe.test(scrubbed)) {
            return {
              decision: "deny",
              tier: "agent_kit",
              reason: this.withDenyLoopGuidance(
                toolName,
                pfile,
                `Shell mutation of protected repository file ${pfile} is blocked. Use Waypoint (wp new / wp request change) instead.`,
              ),
            };
          }
        }
      }
    }

    // 5. Fast-path clearly safe internal harness tools
    if (
      lower === "verify_work" ||
      lower === "independent_verify" ||
      lower === "wp_code" ||
      lower === "tool_search"
    ) {
      return { decision: "auto_approve", tier: "tier0" };
    }

    // 6. Fast-path workspace-bounded read/write/edit when no external classifier exists,
    //    or delegate to user's pre_tool_guard.py safety classifier for full Tier-1/Tier-2 evaluation!
    if (
      this.config.safetyClassifierEnabled &&
      this.config.safetyClassifierPath &&
      fs.existsSync(this.config.safetyClassifierPath)
    ) {
      const mapped = mapPiToolToClassifier(toolName, input);
      const payload = {
        conversationId: params.sessionId || "pi-session",
        cwd,
        workspacePaths: [cwd],
        transcriptPath: params.transcriptPath || "",
        // Pass ONLY verified human prompt text (prevents WP-2915 task-body confusion)
        lastUserInput: params.lastHumanPrompt,
        hookEventName: "PreToolUse",
        toolCall: {
          id: params.toolCallId || "pi-call",
          name: mapped.name,
          args: mapped.args,
        },
      };

      const res = this.runner(
        JSON.stringify(payload),
        this.config.safetyClassifierPath,
      );
      if (res.status === 0 && res.stdout.trim().length > 0) {
        try {
          const parsed = JSON.parse(res.stdout.trim()) as {
            decision?: string;
            reason?: string;
          };
          const d = parsed.decision;
          if (d === "auto_approve" || d === "allow") {
            return { decision: "auto_approve", tier: "classifier" };
          }
          if (d === "deny") {
            const target = targetPath ?? String(input.command ?? toolName);
            return {
              decision: "deny",
              tier: "classifier",
              reason: this.withDenyLoopGuidance(
                toolName,
                target,
                parsed.reason || "Blocked by safety classifier.",
              ),
            };
          }
          if (d === "ask" || d === "force_ask") {
            return {
              decision: d,
              tier: "classifier",
              reason: parsed.reason || `Approval required for ${toolName}.`,
            };
          }
        } catch {
          // Malformed output falls through to fail-closed below
        }
      }

      // Fail-closed in unattended mode; fail-safe to ask in interactive mode
      return {
        decision: this.config.unattended ? "deny" : "ask",
        tier: "fallback",
        reason: this.config.unattended
          ? "Safety classifier failed or timed out in unattended mode (fail-closed)."
          : "Safety classifier did not return a decision; confirm to proceed.",
      };
    }

    return { decision: "auto_approve", tier: "tier0" };
  }
}
