import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

export const DEFAULT_HARD_TIMEOUT_MS = 45 * 60_000; // 45m egregious-stall backstop
export const DEFAULT_STEP_TIMEOUT_MS = 35 * 60_000; // 35m per-attempt default
export const DEFAULT_STALL_PROBE_IDLE_MS = 10 * 60_000;
export const DEFAULT_LONG_RUN_PROBE_MS = 15 * 60_000;
export const DEFAULT_STALL_PROBE_INTERVAL_MS = 5 * 60_000;
export const DEFAULT_FORCE_LLM_STALL_AFTER_MS = 25 * 60_000;
export const DEFAULT_DASHBOARD_PORT = 21580;

export const DEFAULT_MODELS = Object.freeze({
  investigator: Object.freeze({
    runner: 'opencode',
    model: 'basalt-eshu/qwen4-35b-a3b-abliterated',
    label: 'Qwen4 35B-A3B (Basalt eshu)',
  }),
  reviewer: Object.freeze({
    runner: 'opencode',
    model: 'basalt-eshu/qwen4-35b-a3b-abliterated',
    label: 'Qwen4 35B-A3B Adversarial Reviewer (Basalt eshu)',
  }),
  crossVerifier: Object.freeze({
    runner: 'opencode',
    model: 'opencode/deepseek-v4.1-flash-free',
    freeFallbacks: Object.freeze(['opencode/muse-ember-1.1-free']),
    paidFallbacks: Object.freeze([
      'opencode-go/deepseek-v4.1-flash',
      'opencode-go/muse-ember-1.1',
    ]),
    label: 'DeepSeek V4.1 Flash 1214 Free (Cross-Family Verifier)',
  }),
  stallInvestigator: Object.freeze({
    runner: 'opencode',
    model: 'opencode/deepseek-v4.1-flash-free',
    freeFallbacks: Object.freeze(['basalt-eshu/qwen4-35b-a3b-abliterated']),
    paidFallbacks: Object.freeze([]),
    label: 'Stall Investigator (Free/Local)',
  }),
});

export function resolveBin(name, fallbacks = []) {
  for (const cand of fallbacks) {
    if (cand && fs.existsSync(cand)) return cand;
  }
  return name;
}

export function defaultStateDirForAdapter(hostHome, adapterName, adapterOpts = {}) {
  const base = path.join(hostHome, '.cache', 'wp-verify-loop', adapterName);
  if (adapterName === 'pr-fleet') {
    const repos = Array.isArray(adapterOpts?.repos)
      ? [...new Set(adapterOpts.repos.map((r) => String(r).trim().toLowerCase()).filter(Boolean))].sort()
      : [];
    let scopeSlug = 'all';
    if (repos.length === 1 && /^[a-z0-9_.-]+\/[a-z0-9_.-]+$/.test(repos[0])) {
      scopeSlug = repos[0].replace('/', '_');
    } else if (repos.length > 0) {
      const h = crypto.createHash('sha256').update(JSON.stringify(repos)).digest('hex').slice(0, 8);
      const lead = repos[0].replace(/[^a-z0-9_.-]+/g, '_').slice(0, 32);
      scopeSlug = `${lead}_n${repos.length}_${h}`;
    } else if (adapterOpts?.project && !adapterOpts?.allRepos) {
      const proj = String(adapterOpts.project).trim().toLowerCase();
      scopeSlug = `project_${proj.replace(/[^a-z0-9_.-]+/g, '_')}`;
    }
    return path.join(base, scopeSlug);
  }
  return base;
}

export function buildConfig(overrides = {}) {
  const hostHome = path.resolve(overrides.hostHome || os.homedir());
  const adapterName = overrides.adapter || 'waypoint-requests';
  const adapterOpts =
    overrides.adapterOpts && typeof overrides.adapterOpts === 'object'
      ? { ...overrides.adapterOpts }
      : {};
  const stateDir = path.resolve(
    overrides.stateDir || defaultStateDirForAdapter(hostHome, adapterName, adapterOpts)
  );

  const allowGoFallback = Boolean(overrides.allowGoFallback);

  const mergedModels = {};
  for (const [role, spec] of Object.entries(DEFAULT_MODELS)) {
    mergedModels[role] = { ...spec, ...(overrides.models?.[role] || {}) };
  }
  // Preserve any custom adapter-defined model roles without hardcoding a 4-role ceiling.
  for (const [role, spec] of Object.entries(overrides.models || {})) {
    if (!mergedModels[role] && spec && typeof spec === 'object') {
      mergedModels[role] = { ...spec };
    }
  }

  return {
    adapter: adapterName,
    adapterOpts,
    stateDir,
    rubricExtensionsFile: path.resolve(
      overrides.rubricExtensionsFile || path.join(stateDir, 'rubric-extensions.md')
    ),
    workspaceAccess: overrides.workspaceAccess || 'ro',
    hostHome,
    projectsRoot: path.resolve(overrides.projectsRoot || '/projects'),
    opencodeBin:
      overrides.opencodeBin ||
      resolveBin('opencode', [
        path.join(hostHome, '.bun', 'bin', 'opencode'),
        path.join(hostHome, '.local', 'bin', 'opencode'),
        '/usr/local/bin/opencode',
      ]),
    wpBin:
      overrides.wpBin ||
      resolveBin('wp', [
        path.join(hostHome, '.local', 'bin', 'wp'),
        '/usr/local/bin/wp',
      ]),
    dockerBin: overrides.dockerBin || 'docker',
    dockerImage: overrides.dockerImage || '',
    dockerMemory: overrides.dockerMemory || '4g',
    dockerCpus: overrides.dockerCpus || '2',
    sandboxMode: overrides.sandboxMode || 'docker', // fail-closed default: 'docker' | 'host'
    // '' = unset (runner resolves per-model: bridge for cloud, host only for local basalt-*).
    networkMode: overrides.networkMode || '',
    localModelNetworkMode: overrides.localModelNetworkMode || 'host',
    allowUnsafeHost: Boolean(overrides.allowUnsafeHost),
    allowGoFallback,
    dryRun: overrides.dryRun !== false,
    limit: Number.isFinite(overrides.limit) && overrides.limit > 0 ? overrides.limit : 0,
    concurrency:
      Number.isFinite(overrides.concurrency) && overrides.concurrency > 0
        ? Math.min(overrides.concurrency, 8)
        : 1,
    dashboardPort:
      Number.isFinite(overrides.dashboardPort) && overrides.dashboardPort > 0
        ? overrides.dashboardPort
        : DEFAULT_DASHBOARD_PORT,
    dashboardHost: overrides.dashboardHost || '127.0.0.1',
    maxStageRetries: overrides.maxStageRetries ?? 2,
    maxOuterPasses: overrides.maxOuterPasses ?? 3,
    timeouts: {
      hardTimeoutMs: overrides.hardTimeoutMs ?? DEFAULT_HARD_TIMEOUT_MS,
      stepTimeoutMs: overrides.stepTimeoutMs ?? DEFAULT_STEP_TIMEOUT_MS,
      stallProbeIdleMs: overrides.stallProbeIdleMs ?? DEFAULT_STALL_PROBE_IDLE_MS,
      longRunProbeMs: overrides.longRunProbeMs ?? DEFAULT_LONG_RUN_PROBE_MS,
      stallProbeIntervalMs: overrides.stallProbeIntervalMs ?? DEFAULT_STALL_PROBE_INTERVAL_MS,
      forceLlmStallAfterMs: overrides.forceLlmStallAfterMs ?? DEFAULT_FORCE_LLM_STALL_AFTER_MS,
    },
    models: mergedModels,
  };
}