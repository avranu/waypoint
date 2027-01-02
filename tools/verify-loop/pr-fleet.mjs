#!/usr/bin/env node
/**
 * Zero-friction entrypoint for local Qwen4 / T3 sessions to run the verified,
 * zero-Claude/Gemini-quota PR fleet & merge-line assessment loop (`WP-3121`).
 *
 * Usage:
 *   node tools/verify-loop/pr-fleet.mjs --stage0-only               # 0 tokens (~15s): full deterministic fleet + stacking + merge-tree dossier
 *   node tools/verify-loop/pr-fleet.mjs --run --limit 8             # Multi-stage verified Qwen4 x2 + DeepSeek Free (Docker :ro sandbox) on top 8 PRs
 *   node tools/verify-loop/pr-fleet.mjs --run --all --detach        # Full multi-repo sweep in background with atomic resumable state
 *   node tools/verify-loop/pr-fleet.mjs --status                    # Live progress JSON
 *   node tools/verify-loop/pr-fleet.mjs --report                    # Regenerate REPORT.md & fleet-summary.json
 */
import { spawnSync } from 'node:child_process';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { detectCurrentRepoSlug } from './adapters/pr-fleet.mjs';

export function resolveSpawnExit(res, { cliPath = 'cli.mjs', stderr = process.stderr } = {}) {
  if (res?.error) {
    stderr?.write?.(`pr-fleet: failed to launch ${cliPath}: ${res.error.message || res.error}\n`);
    return 1;
  }
  if (res?.signal) {
    stderr?.write?.(`pr-fleet: child process terminated by signal ${res.signal}\n`);
    const sigNum = os.constants?.signals?.[res.signal];
    return Number.isInteger(sigNum) ? 128 + sigNum : 1;
  }
  if (typeof res?.status === 'number') {
    return res.status;
  }
  stderr?.write?.(`pr-fleet: child process exited abnormally without status or signal\n`);
  return 1;
}

export function buildPrFleetCliArgs(rawArgs = [], { cwd = process.cwd(), detectRepo = detectCurrentRepoSlug } = {}) {
  const args = [...rawArgs];
  const hasHelp = args.includes('-h') || args.includes('--help');
  const hasAdapter = args.includes('--adapter');
  const EXPLICIT_MODES = ['--run', '--stage0-only', '--cross-verify-only', '--status', '--report', '--dashboard-only'];
  const READ_ONLY_MODES = new Set(['--status', '--report', '--dashboard-only']);
  const explicitMode = args.find((a) => EXPLICIT_MODES.includes(a)) || '';
  const standaloneDashboard = !explicitMode && args.includes('--dashboard');

  const effectiveMode = explicitMode || (standaloneDashboard ? '--dashboard-only' : '--stage0-only');
  const forwardedArgs = standaloneDashboard
    ? args.map((a) => (a === '--dashboard' ? '--dashboard-only' : a))
    : args;

  const hasExplicitScope = args.includes('--repo') || args.includes('--project') || args.includes('--all');
  const skipDefaultScope = hasExplicitScope || (READ_ONLY_MODES.has(effectiveMode) && args.includes('--state-dir'));

  const out = [];
  if (!hasAdapter) out.push('--adapter', 'pr-fleet');
  if (!hasHelp && !explicitMode && !standaloneDashboard) out.push('--stage0-only');
  if (!hasHelp && !skipDefaultScope) {
    const repo = detectRepo(cwd);
    if (repo) {
      out.push('--repo', repo);
    } else {
      out.push('--all');
    }
  }
  out.push(...forwardedArgs);
  return out;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const dir = path.dirname(fileURLToPath(import.meta.url));
  const cliPath = path.join(dir, 'cli.mjs');
  const forwarded = buildPrFleetCliArgs(process.argv.slice(2));
  const res = spawnSync(process.execPath, [cliPath, ...forwarded], {
    stdio: 'inherit',
    env: process.env,
  });
  process.exit(resolveSpawnExit(res, { cliPath }));
}
