import { spawnSync } from "node:child_process";
import * as crypto from "node:crypto";
import * as fs from "node:fs";
import * as path from "node:path";
import type { EvidenceLedger } from "./evidence-ledger.ts";
import { smartTruncateOutput } from "./token-optimizer.ts";
import type { HarnessConfig, VerificationReceipt } from "./types.ts";

export interface ScopedCheck {
  name: string;
  command: string;
  cwd: string;
  timeoutMs: number;
}

export interface VerifyWorkResult {
  passed: boolean;
  treeFingerprint: string;
  checksRun: Array<{
    name: string;
    command: string;
    exitCode: number;
    output: string;
  }>;
  hygieneIssues: string[];
  summary: string;
}

const CLAIM_PASSED_RE =
  /\b(all tests pass(?:ed|ing)?|tests? pass(?:ed|ing)?|verified(?:\s+all)?|checks? pass(?:ed|ing)?|build(?:s)? cleanly|everything (?:works|passes|is fixed)|task (?:is )?complete)\b/i;

const MERGE_CONFLICT_RE = /^\+(<{7}\s|={7}$|>{7}\s)/m;

export function runShellQuick(
  command: string,
  cwd: string,
  timeoutMs = 15_000,
): { exitCode: number; stdout: string; stderr: string } {
  const env = { ...process.env };
  // Chromium / unix-socket workaround when TMPDIR is overly long
  if ((env.TMPDIR ?? "").length >= 40) {
    env.TMPDIR = "/tmp";
  }
  const res = spawnSync("bash", ["-lc", command], {
    cwd,
    encoding: "utf8",
    timeout: timeoutMs,
    maxBuffer: 8 * 1024 * 1024,
    env,
  });
  return {
    exitCode: res.status ?? (res.error ? 1 : 0),
    stdout: res.stdout ?? "",
    stderr: res.stderr ?? "",
  };
}

export function isGitRepo(cwd: string): boolean {
  const res = spawnSync("git", ["rev-parse", "--is-inside-work-tree"], {
    cwd,
    encoding: "utf8",
    timeout: 3000,
  });
  return res.status === 0 && res.stdout.trim() === "true";
}

export function isWaypointRepo(cwd: string): boolean {
  if (!isGitRepo(cwd)) return false;
  return (
    fs.existsSync(path.join(cwd, ".waypoint")) ||
    fs.existsSync(path.join(cwd, "AGENTS.md"))
  );
}

/**
 * Deterministic cryptographic fingerprint of current HEAD + working tree state.
 * Any edit to any tracked or untracked file changes this fingerprint immediately.
 */
export function computeTreeFingerprint(cwd: string): string {
  if (!isGitRepo(cwd)) {
    return "";
  }
  const head = spawnSync("git", ["rev-parse", "HEAD"], {
    cwd,
    encoding: "utf8",
    timeout: 3000,
  });
  const status = spawnSync("git", ["status", "--porcelain=v1"], {
    cwd,
    encoding: "utf8",
    timeout: 3000,
  });
  const diff = spawnSync("git", ["diff", "--no-color"], {
    cwd,
    encoding: "utf8",
    timeout: 5000,
    maxBuffer: 8 * 1024 * 1024,
  });
  const h = crypto.createHash("sha256");
  h.update(head.stdout ?? "");
  h.update("\0");
  h.update(status.stdout ?? "");
  h.update("\0");
  h.update(diff.stdout ?? "");
  // Also hash untracked file contents (bounded) so edits to new files invalidate verification!
  for (const line of (status.stdout ?? "").split("\n")) {
    if (!line.startsWith("?? ")) continue;
    const rel = line.slice(3).trim();
    const full = path.join(cwd, rel);
    try {
      const st = fs.statSync(full);
      if (st.isFile() && st.size <= 512 * 1024) {
        h.update(`\0untracked:${rel}:${st.size}:${st.mtimeMs}:`);
        h.update(fs.readFileSync(full));
      }
    } catch {
      // ignore disappeared temp files
    }
  }
  return h.digest("hex").slice(0, 16);
}

export function getChangedFilesFromGit(cwd: string): string[] {
  if (!isGitRepo(cwd)) return [];
  const res = spawnSync("git", ["status", "--porcelain=v1"], {
    cwd,
    encoding: "utf8",
    timeout: 3000,
  });
  if (res.status !== 0) return [];
  const files: string[] = [];
  for (const line of (res.stdout ?? "").split("\n")) {
    if (line.length < 4) continue;
    const rel = line.slice(3).trim().replace(/^.* -> /, "");
    if (rel) files.push(rel);
  }
  return files;
}

export function scanDiffHygiene(cwd: string): string[] {
  if (!isGitRepo(cwd)) return [];
  const issues: string[] = [];
  const diff = spawnSync("git", ["diff", "--no-color", "-U0"], {
    cwd,
    encoding: "utf8",
    timeout: 5000,
    maxBuffer: 8 * 1024 * 1024,
  });
  const text = diff.stdout ?? "";
  if (MERGE_CONFLICT_RE.test(text)) {
    issues.push("Unresolved git merge conflict markers found in diff.");
  }
  // Check for added debugger statements in JS/TS files
  const lines = text.split("\n");
  let currentFile = "";
  for (const line of lines) {
    if (line.startsWith("+++ b/")) {
      currentFile = line.slice(6);
      continue;
    }
    if (
      line.startsWith("+") &&
      !line.startsWith("+++") &&
      /\.(ts|tsx|js|jsx|mjs)$/.test(currentFile) &&
      /^\+\s*debugger\s*;?\s*$/.test(line)
    ) {
      issues.push(`Stray \`debugger;\` statement added in ${currentFile}.`);
    }
  }
  return issues;
}

export function discoverScopedChecks(
  cwd: string,
  modifiedFiles: string[],
  wpBin: string,
): ScopedCheck[] {
  const checks: ScopedCheck[] = [];

  // 1. Explicit reality probe (.waypoint/verify or .waypoint/verify.sh)
  for (const candidate of [".waypoint/verify", ".waypoint/verify.sh"]) {
    const full = path.join(cwd, candidate);
    try {
      const st = fs.statSync(full);
      if (st.isFile() && (st.mode & 0o111) !== 0) {
        checks.push({
          name: candidate,
          command: full,
          cwd,
          timeoutMs: 120_000,
        });
        return checks;
      }
    } catch {
      // absent
    }
  }

  const relFiles = modifiedFiles
    .map((f) => (path.isAbsolute(f) ? path.relative(cwd, f) : f))
    .map((f) => f.replace(/\\/g, "/"))
    .filter((f) => f && !f.startsWith(".."));

  const hasWp =
    wpBin.includes("/") ? fs.existsSync(wpBin) : false;

  // 2. Go scoped tests
  const goDirs = new Set<string>();
  for (const f of relFiles) {
    if (f.endsWith(".go")) {
      const dir = path.dirname(f);
      goDirs.add(dir === "." ? "./." : `./${dir}`);
    }
  }
  if (goDirs.size > 0 && fs.existsSync(path.join(cwd, "go.mod"))) {
    const pkgs = [...goDirs].sort().join(" ");
    const cmd = hasWp
      ? `${wpBin} testsum -- go test ${pkgs}`
      : `go test ${pkgs}`;
    checks.push({
      name: `go test (${goDirs.size} pkg)`,
      command: cmd,
      cwd,
      timeoutMs: 120_000,
    });
  }

  // 3. Node / TypeScript scoped checks (find nearest package.json for modified TS/JS files)
  const pkgRoots = new Set<string>();
  for (const f of relFiles) {
    if (/\.(ts|tsx|js|jsx|mjs|cjs)$/.test(f)) {
      let cur = path.dirname(path.join(cwd, f));
      while (cur.startsWith(path.resolve(cwd))) {
        if (fs.existsSync(path.join(cur, "package.json"))) {
          pkgRoots.add(cur);
          break;
        }
        const parent = path.dirname(cur);
        if (parent === cur) break;
        cur = parent;
      }
    }
  }
  for (const root of pkgRoots) {
    try {
      const pkg = JSON.parse(
        fs.readFileSync(path.join(root, "package.json"), "utf8"),
      ) as { scripts?: Record<string, string> };
      const scripts = pkg.scripts ?? {};
      const label = path.relative(cwd, root) || ".";
      if (scripts.typecheck) {
        checks.push({
          name: `typecheck (${label})`,
          command: "npm run typecheck",
          cwd: root,
          timeoutMs: 90_000,
        });
      }
      if (scripts.test && !scripts.test.includes("no test specified")) {
        checks.push({
          name: `npm test (${label})`,
          command: "npm test",
          cwd: root,
          timeoutMs: 120_000,
        });
      }
    } catch {
      // ignore malformed package.json
    }
  }

  // 4. Python scoped checks
  const pyFiles = relFiles.filter((f) => f.endsWith(".py"));
  if (pyFiles.length > 0) {
    const testFiles = pyFiles.filter(
      (f) => path.basename(f).startsWith("test_") || f.endsWith("_test.py"),
    );
    const hasPytest =
      fs.existsSync(path.join(cwd, "pytest.ini")) ||
      fs.existsSync(path.join(cwd, "pyproject.toml")) ||
      fs.existsSync(path.join(cwd, "tests"));
    if (testFiles.length > 0) {
      checks.push({
        name: "python tests",
        command: `python3 -m pytest -q ${testFiles.join(" ")} || python3 -m unittest ${testFiles.join(" ")}`,
        cwd,
        timeoutMs: 90_000,
      });
    } else if (hasPytest) {
      checks.push({
        name: "pytest",
        command: "python3 -m pytest -q",
        cwd,
        timeoutMs: 90_000,
      });
    }
  }

  // 5. Rust scoped checks
  if (
    relFiles.some((f) => f.endsWith(".rs")) &&
    fs.existsSync(path.join(cwd, "Cargo.toml"))
  ) {
    checks.push({
      name: "cargo test",
      command: "cargo test --quiet",
      cwd,
      timeoutMs: 120_000,
    });
  }

  return checks;
}

export function runVerifyWork(params: {
  cwd: string;
  config: HarnessConfig;
  ledger: EvidenceLedger;
  customCommand?: string;
  assumptionsChecked?: string[];
}): VerifyWorkResult {
  const { cwd, config, ledger } = params;
  const treeFingerprint = computeTreeFingerprint(cwd);
  const gitChanged = getChangedFilesFromGit(cwd);
  const modifiedFiles =
    gitChanged.length > 0 ? gitChanged : ledger.getModifiedFiles();

  const checks: ScopedCheck[] = params.customCommand
    ? [
        {
          name: "custom check",
          command: params.customCommand,
          cwd,
          timeoutMs: 120_000,
        },
      ]
    : discoverScopedChecks(cwd, modifiedFiles, config.wpBin);

  const checksRun: VerifyWorkResult["checksRun"] = [];
  let allPassed = true;

  for (const chk of checks) {
    const res = runShellQuick(chk.command, chk.cwd, chk.timeoutMs);
    const combined = [res.stdout, res.stderr].filter(Boolean).join("\n").trim();
    const compact = smartTruncateOutput(
      combined,
      Math.min(config.maxToolOutputBytes, 12_000),
      120,
      config.spillDir,
      `verify-${chk.name}`,
    );
    if (compact.truncated) {
      ledger.stats.bytesSavedByTruncation += compact.savedBytes;
    }
    checksRun.push({
      name: chk.name,
      command: chk.command,
      exitCode: res.exitCode,
      output: compact.text,
    });
    if (res.exitCode !== 0) {
      allPassed = false;
    }
  }

  const hygieneIssues = scanDiffHygiene(cwd);
  if (hygieneIssues.length > 0) {
    allPassed = false;
  }

  const summary = allPassed
    ? checksRun.length > 0
      ? `PASS: ${checksRun.map((c) => c.name).join(", ")} passed; diff hygiene clean.`
      : "PASS: diff hygiene clean (no automated test suite detected for modified files)."
    : `FAIL: ${[
        ...checksRun
          .filter((c) => c.exitCode !== 0)
          .map((c) => `${c.name} (exit ${c.exitCode})`),
        ...hygieneIssues,
      ].join("; ")}`;

  const receipt: VerificationReceipt = {
    kind: "verify_work",
    passed: allPassed,
    treeFingerprint,
    turn: ledger.turnIndex,
    timestamp: Date.now(),
    checksRun: checksRun.map((c) => c.name),
    summary,
    assumptionsChecked: params.assumptionsChecked,
  };
  ledger.recordVerification(receipt);

  return {
    passed: allPassed,
    treeFingerprint,
    checksRun,
    hygieneIssues,
    summary,
  };
}

export function runIndependentVerifier(params: {
  cwd: string;
  goal: string;
  config: HarnessConfig;
  ledger: EvidenceLedger;
  model?: string;
}): {
  passed: boolean;
  verdict: "PASS" | "FAIL" | "ERROR";
  assumptionsChecked: string[];
  gaps: string[];
  rawSummary: string;
  model: string;
} {
  const { cwd, goal, config, ledger } = params;
  const treeFingerprint = computeTreeFingerprint(cwd);
  const model =
    params.model || config.independentVerifyModel || "openllms/review";

  const diffRes = spawnSync("git", ["diff", "--no-color", "--stat"], {
    cwd,
    encoding: "utf8",
    timeout: 5000,
  });
  const diffBodyRes = spawnSync("git", ["diff", "--no-color"], {
    cwd,
    encoding: "utf8",
    timeout: 5000,
    maxBuffer: 4 * 1024 * 1024,
  });
  const diffStat = (diffRes.stdout ?? "").trim();
  const diffBody = (diffBodyRes.stdout ?? "").slice(0, 24_000);

  const prompt = [
    "You are a blind, read-only independent verifier checking another agent's work.",
    "Inspect ONLY the actual files, tests, and diff—never trust claims without verifying in code.",
    "",
    "## Original Task / Goal",
    goal || "(No explicit goal recorded; verify diff correctness, assumptions, and edge cases.)",
    "",
    "## Changed Files (git diff --stat)",
    diffStat || "(no tracked diff)",
    "",
    "## Diff Excerpt",
    "```diff",
    diffBody || "(empty)",
    "```",
    "",
    "Verify every literal requirement, check hidden assumptions (doc vs code, edge cases, error handling), and return ONLY a single JSON object:",
    '{"verdict":"PASS"|"FAIL","assumptions_checked":["..."],"gaps":["..."],"summary":"..."}',
  ].join("\n");

  const args = [
    "-p",
    "--mode",
    "json",
    "--no-session",
    "--no-extensions",
    "--tools",
    "read,grep,find,ls",
    "--model",
    model,
    prompt,
  ];

  const res = spawnSync("pi", args, {
    cwd,
    encoding: "utf8",
    timeout: 120_000,
    maxBuffer: 8 * 1024 * 1024,
    env: {
      ...process.env,
      WAYPOINT_RUNNER_READ_ONLY: "1",
      WAYPOINT_UNATTENDED: "1",
      WP_PI_COMPLETION_GATE: "0",
    },
  });

  // Extract final assistant text from Pi JSONL stream
  let finalText = "";
  for (const line of (res.stdout ?? "").split("\n")) {
    const trimmed = line.trim();
    if (!trimmed.startsWith("{")) continue;
    try {
      const ev = JSON.parse(trimmed) as {
        type?: string;
        message?: { role?: string; content?: Array<{ type?: string; text?: string }> };
      };
      if (ev.type === "message_end" && ev.message?.role === "assistant") {
        const parts = ev.message.content ?? [];
        const txt = parts
          .filter((p) => p.type === "text" && typeof p.text === "string")
          .map((p) => p.text!)
          .join("\n");
        if (txt.trim()) finalText = txt.trim();
      }
    } catch {
      // ignore non-JSON diagnostic lines
    }
  }

  let verdict: "PASS" | "FAIL" | "ERROR" = "ERROR";
  let assumptionsChecked: string[] = [];
  let gaps: string[] = [];
  let summary = finalText || (res.stderr ?? "").trim() || "Verifier returned no output.";

  const jsonMatch = finalText.match(/\{[\s\S]*\}/);
  if (jsonMatch) {
    try {
      const parsed = JSON.parse(jsonMatch[0]) as {
        verdict?: string;
        assumptions_checked?: string[];
        gaps?: string[];
        summary?: string;
      };
      if (parsed.verdict === "PASS" || parsed.verdict === "FAIL") {
        verdict = parsed.verdict;
      }
      if (Array.isArray(parsed.assumptions_checked)) {
        assumptionsChecked = parsed.assumptions_checked.map(String);
      }
      if (Array.isArray(parsed.gaps)) {
        gaps = parsed.gaps.map(String);
      }
      if (typeof parsed.summary === "string" && parsed.summary.trim()) {
        summary = parsed.summary.trim();
      }
    } catch {
      // keep ERROR
    }
  }

  const passed = verdict === "PASS" && gaps.length === 0;
  ledger.recordVerification({
    kind: "independent_verify",
    passed,
    treeFingerprint,
    turn: ledger.turnIndex,
    timestamp: Date.now(),
    checksRun: [`independent_verify(${model})`],
    summary,
    model,
    gaps,
    assumptionsChecked,
  });

  return {
    passed,
    verdict,
    assumptionsChecked,
    gaps,
    rawSummary: summary,
    model,
  };
}

export class CompletionGate {
  private retriesByFingerprint = new Map<string, number>();
  private config: HarnessConfig;
  private ledger: EvidenceLedger;
  private enabled: boolean;

  constructor(
    config: HarnessConfig,
    ledger: EvidenceLedger,
  ) {
    this.config = config;
    this.ledger = ledger;
    this.enabled = config.completionGateEnabled;
  }

  setEnabled(enabled: boolean): void {
    this.enabled = enabled;
  }

  isEnabled(): boolean {
    return this.enabled;
  }

  /**
   * Evaluates right before the agent settles (`agent_before_settle`).
   * Guarantees:
   * 1. Zero overhead on read-only / unmodified turns.
   * 2. Catches unresolved failing checks or hallucinated "tests pass" claims.
   * 3. Runs deterministic project checks in TypeScript FIRST (zero LLM tokens when passing!).
   * 4. Wakes the agent WITH exact failure output if checks fail or edits remain unverified.
   * 5. Bounded retries per tree fingerprint so it NEVER infinite-loops.
   */
  evaluateBeforeSettle(params: {
    cwd: string;
    outcome: "completed" | "aborted" | "error";
    lastAssistantText: string;
  }): { continue: boolean; message?: string } {
    if (!this.enabled || params.outcome !== "completed") {
      return { continue: false };
    }

    const { cwd, lastAssistantText } = params;
    const gitChanged = getChangedFilesFromGit(cwd);
    const hasEdits = this.ledger.hasModifiedFiles() || gitChanged.length > 0;

    // Pure Q&A / no files modified -> never waste tokens!
    if (!hasEdits) {
      return { continue: false };
    }

    const treeFingerprint = computeTreeFingerprint(cwd);
    const key = treeFingerprint || `turn:${this.ledger.lastEditTurn}`;
    const priorRetries = this.retriesByFingerprint.get(key) ?? 0;

    // Already verified on this exact tree state AND no unresolved failure
    if (this.ledger.isVerifiedForTree(treeFingerprint)) {
      const hygiene = scanDiffHygiene(cwd);
      if (hygiene.length === 0) {
        return { continue: false };
      }
      if (priorRetries >= this.config.completionMaxGateRetries) {
        return { continue: false };
      }
      this.retriesByFingerprint.set(key, priorRetries + 1);
      this.ledger.stats.unverifiedStopsCaught += 1;
      return {
        continue: true,
        message: `[Completion Gate] Diff hygiene issues detected before sign-off:\n- ${hygiene.join("\n- ")}\nFix these issues and re-verify before finishing.`,
      };
    }

    if (priorRetries >= this.config.completionMaxGateRetries) {
      return { continue: false };
    }

    // 1. Catch unresolved failing check or rationalized "all tests pass" claim
    if (
      this.ledger.lastFailingCheck &&
      this.ledger.lastFailingCheck.turn >= this.ledger.lastPassingCheckTurn
    ) {
      const fail = this.ledger.lastFailingCheck;
      this.retriesByFingerprint.set(key, priorRetries + 1);
      this.ledger.stats.unverifiedStopsCaught += 1;
      const falseClaimNote = CLAIM_PASSED_RE.test(lastAssistantText)
        ? " Your reply claimed checks passed, which contradicts the recorded non-zero exit code."
        : "";
      return {
        continue: true,
        message: `[Completion Gate] Cannot sign off while the latest verification check failed (exit ${fail.exitCode} on \`${fail.command}\`).${falseClaimNote}\nFailure summary: ${fail.summary}\nFix the root cause and run \`verify_work\` (or the test command) until it exits 0 on the final diff.`,
      };
    }

    // 2. Zero-token deterministic auto-probe (WP-2983: run deterministic checks FOR the agent!)
    if (this.config.autoRunVerifyProbe) {
      const modifiedFiles =
        gitChanged.length > 0 ? gitChanged : this.ledger.getModifiedFiles();
      const checks = discoverScopedChecks(cwd, modifiedFiles, this.config.wpBin);
      if (checks.length > 0) {
        const result = runVerifyWork({
          cwd,
          config: this.config,
          ledger: this.ledger,
        });
        if (result.passed) {
          this.ledger.stats.autoChecksPassedZeroToken += 1;
          return { continue: false };
        }
        // Check failed! Wake the agent WITH the exact output so it doesn't waste a turn re-running!
        this.retriesByFingerprint.set(key, priorRetries + 1);
        this.ledger.stats.unverifiedStopsCaught += 1;
        const details = result.checksRun
          .filter((c) => c.exitCode !== 0)
          .map(
            (c) =>
              `### ${c.name} (exit ${c.exitCode}): \`${c.command}\`\n${c.output}`,
          )
          .join("\n\n");
        const hygiene =
          result.hygieneIssues.length > 0
            ? `\n### Diff Hygiene\n- ${result.hygieneIssues.join("\n- ")}`
            : "";
        return {
          continue: true,
          message: `[Completion Gate] Ran scoped verification automatically on your final tree and found failures. Fix them and verify cleanly before signing off:\n\n${details}${hygiene}`,
        };
      }
    }

    // 3. No auto-discoverable test suite, but agent claimed passing checks or made unverified code edits
    const modifiedCodeFiles = (
      gitChanged.length > 0 ? gitChanged : this.ledger.getModifiedFiles()
    ).filter((f) => /\.(go|ts|tsx|js|jsx|mjs|py|rs|java|rb|c|cpp|h|sh)$/.test(f));

    if (modifiedCodeFiles.length > 0) {
      this.retriesByFingerprint.set(key, priorRetries + 1);
      this.ledger.stats.unverifiedStopsCaught += 1;
      return {
        continue: true,
        message: `[Completion Gate] Code files were modified (${modifiedCodeFiles.slice(0, 6).join(", ")}) after the last passing check. Run \`verify_work\` (with a test/build command if needed) to verify your final edits and assumptions before signing off.`,
      };
    }

    return { continue: false };
  }
}
