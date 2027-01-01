#!/usr/bin/env node
import { pathToFileURL } from 'node:url';
import { createWaypointRequestsAdapter } from './adapters/waypoint-requests.mjs';
import { buildConfig } from './lib/config.mjs';
import { startDashboardServer } from './lib/dashboard.mjs';
import { applyAdapterActions, runVerifyLoop, writeReports } from './lib/orchestrator.mjs';
import { SANDBOX_MODES, validateSandboxMode } from './lib/sandbox.mjs';
import { loadHeartbeat, loadState, summarizeState } from './lib/state.mjs';

const ADAPTERS = {
  'waypoint-requests': createWaypointRequestsAdapter,
};

/**
 * Strict positive-integer flag parsing (7528.6): throws on a missing value,
 * a flag-like value (swallowed next flag), or anything not matching
 * `/^[1-9]\d*$/` — so `--limit five`, `--limit -1`, `--limit 0`, `--limit =5`
 * can never silently degrade to an unlimited `0`.
 */
export function parsePositiveIntFlag(flag, nextVal) {
  const v = nextVal === undefined || nextVal === null ? '' : String(nextVal);
  if (!v || v.startsWith('-') || !/^[1-9]\d*$/.test(v)) {
    throw new Error(`Invalid value for ${flag}: expected a positive integer, got "${v}"`);
  }
  return Number.parseInt(v, 10);
}

function parseStringFlagValue(flag, nextVal) {
  const v = nextVal === undefined || nextVal === null ? '' : String(nextVal);
  if (!v || v.startsWith('-')) {
    throw new Error(`Missing or invalid value for ${flag}: expected a value, got "${v}"`);
  }
  return v;
}

export function parseArgs(argv) {
  const opts = {
    adapter: 'waypoint-requests',
    mode: 'status', // run | stage0-only | cross-verify-only | status | report | dashboard | apply
    stateDir: '',
    limit: 0,
    sandboxMode: SANDBOX_MODES.DOCKER,
    allowUnsafeHost: false,
    allowGoFallback: false,
    dashboard: false,
    dashboardPort: 21580,
    dashboardHost: '127.0.0.1',
    includeDeterministic: true,
    includeVerified: true,
  };
  const MODE_FLAGS = {
    '--run': 'run',
    '--stage0-only': 'stage0-only',
    '--cross-verify-only': 'cross-verify-only',
    '--status': 'status',
    '--report': 'report',
    '--dashboard-only': 'dashboard',
    '--apply-dismiss': 'apply',
    '--apply-actions': 'apply',
  };
  let modeFlag = null;
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (Object.prototype.hasOwnProperty.call(MODE_FLAGS, a)) {
      // Conflicting mode flags must error instead of silently last-flag-wins
      // (e.g. `--apply-actions --run` would skip the apply with exit 0).
      if (modeFlag && opts.mode !== MODE_FLAGS[a]) {
        throw new Error(`Conflicting mode flags: ${modeFlag} and ${a}; choose exactly one mode`);
      }
      opts.mode = MODE_FLAGS[a];
      modeFlag = a;
    }
    else if (a === '--dashboard') opts.dashboard = true;
    else if (a === '--allow-go-fallback') opts.allowGoFallback = true;
    else if (a === '--allow-unsafe-host') opts.allowUnsafeHost = true;
    else if (a === '--deterministic-only') {
      opts.includeDeterministic = true;
      opts.includeVerified = false;
    } else if (a === '--adapter') opts.adapter = parseStringFlagValue('--adapter', argv[++i]);
    else if (a === '--state-dir') opts.stateDir = parseStringFlagValue('--state-dir', argv[++i]);
    else if (a === '--limit') opts.limit = parsePositiveIntFlag('--limit', argv[++i]);
    else if (a === '--sandbox') opts.sandboxMode = validateSandboxMode(parseStringFlagValue('--sandbox', argv[++i]));
    else if (a === '--port') opts.dashboardPort = parsePositiveIntFlag('--port', argv[++i]);
    else if (a === '--host') opts.dashboardHost = parseStringFlagValue('--host', argv[++i]);
    else if (a === '-h' || a === '--help') {
      console.log(`Usage: node tools/verify-loop/cli.mjs [mode] [options]

Modes:
  --run                  Run Stage 0 + adapter inner stages (and optional outer pass)
  --stage0-only          Run ONLY deterministic Stage 0 evidence collection (0 LLM tokens)
  --cross-verify-only    Resume ONLY deferred cross-family verification stages
  --status               Print live JSON summary from state.json + heartbeat.json
  --report               Regenerate REPORT.md & apply-actions.sh from state.json
  --dashboard-only       Serve the live HTML dashboard without running workers
  --apply-actions        Explicitly execute opt-in adapter actions (alias: --apply-dismiss)

Options:
  --adapter NAME         Adapter name (default: waypoint-requests)
  --state-dir DIR        Persistent resumable state directory
  --limit N              Process at most N items in this invocation
  --sandbox MODE         docker (default, fail-closed hardened container) | host
  --allow-unsafe-host    Explicit acknowledgement required if --sandbox host is used for ro/none stages
  --allow-go-fallback    Allow paid opencode-go/* fallback ONLY when ALL free models hit quota limits (default: off)
  --dashboard            Also run the live HTML dashboard while --run executes
  --host ADDR            Dashboard bind address (default: 127.0.0.1; pass 0.0.0.0 for LAN access)
  --port PORT            Dashboard port (default: 21580)
  --deterministic-only   With --apply-actions, only apply deterministic Stage 0 items`);
      process.exit(0);
    } else {
      console.error(`Unknown argument "${a}". Use --help for usage.`);
      process.exit(2);
    }
  }
  return opts;
}

async function main() {
  const opts = parseArgs(process.argv.slice(2));
  const RUN_MODES = new Set(['run', 'stage0-only', 'cross-verify-only']);
  if (opts.dashboard && !RUN_MODES.has(opts.mode)) {
    throw new Error(
      `--dashboard requires a running mode (--run, --stage0-only, or --cross-verify-only); use --dashboard-only to serve the dashboard without running`
    );
  }
  const factory = ADAPTERS[opts.adapter];
  if (!factory) {
    console.error(`Unknown adapter "${opts.adapter}". Available: ${Object.keys(ADAPTERS).join(', ')}`);
    process.exit(2);
  }
  const adapter = factory();
  const config = buildConfig({
    adapter: opts.adapter,
    stateDir: opts.stateDir || undefined,
    limit: opts.limit,
    sandboxMode: opts.sandboxMode,
    allowUnsafeHost: opts.allowUnsafeHost,
    allowGoFallback: opts.allowGoFallback,
    dryRun: opts.mode !== 'apply',
    dashboardPort: opts.dashboardPort,
    dashboardHost: opts.dashboardHost,
  });

  if (opts.mode === 'status') {
    const state = loadState(config.stateDir, adapter.name);
    const beat = loadHeartbeat(config.stateDir);
    if (beat) state.heartbeat = beat;
    console.log(
      JSON.stringify(
        summarizeState(state, {
          knownBuckets: adapter.knownBuckets,
          inProgressBuckets: adapter.inProgressBuckets,
        }),
        null,
        2
      )
    );
    return;
  }

  if (opts.mode === 'report') {
    const state = loadState(config.stateDir, adapter.name);
    writeReports(config, adapter, state);
    console.log(`Wrote ${config.stateDir}/REPORT.md and apply-actions.sh`);
    return;
  }

  if (opts.mode === 'dashboard') {
    // 7580.3: await the listen promise so EADDRINUSE fails cleanly (main's
    // catch prints + exits 1) instead of logging "listening" then crashing.
    await startDashboardServer({
      stateDir: config.stateDir,
      adapterName: adapter.name,
      knownBuckets: adapter.knownBuckets,
      inProgressBuckets: adapter.inProgressBuckets,
      stageIds: (adapter.stages || []).map((s) => s.id),
      summarizeStage0: adapter.summarizeStage0ForDashboard,
      bucketTones: adapter.bucketTones,
      host: config.dashboardHost,
      port: config.dashboardPort,
    });
    console.log(`Dashboard listening on http://${config.dashboardHost}:${config.dashboardPort}`);
    return;
  }

  if (opts.mode === 'apply') {
    const eligibleBuckets =
      typeof adapter.getApplyEligibleBuckets === 'function'
        ? adapter.getApplyEligibleBuckets({
            includeDeterministic: opts.includeDeterministic,
            includeVerified: opts.includeVerified,
          })
        : [];
    const res = await applyAdapterActions({
      config,
      adapter,
      eligibleBuckets,
      limit: config.limit,
    });
    console.log(JSON.stringify(res, null, 2));
    return;
  }

  let dashServer = null;
  if (opts.dashboard) {
    dashServer = await startDashboardServer({
      stateDir: config.stateDir,
      adapterName: adapter.name,
      knownBuckets: adapter.knownBuckets,
      inProgressBuckets: adapter.inProgressBuckets,
      stageIds: (adapter.stages || []).map((s) => s.id),
      summarizeStage0: adapter.summarizeStage0ForDashboard,
      bucketTones: adapter.bucketTones,
      host: config.dashboardHost,
      port: config.dashboardPort,
    });
    console.log(`[dashboard] Listening on http://${config.dashboardHost}:${config.dashboardPort}`);
  }

  try {
    const { summary } = await runVerifyLoop({
      config,
      adapter,
      stage0Only: opts.mode === 'stage0-only',
      onlyStageIds: opts.mode === 'cross-verify-only' ? adapter.resumeStageIds || null : null,
    });
    console.log(JSON.stringify(summary, null, 2));
  } finally {
    if (dashServer) dashServer.close();
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  main().catch((err) => {
    console.error(err);
    process.exit(1);
  });
}
