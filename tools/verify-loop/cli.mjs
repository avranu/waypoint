#!/usr/bin/env node
import { createWaypointRequestsAdapter } from './adapters/waypoint-requests.mjs';
import { buildConfig } from './lib/config.mjs';
import { startDashboardServer } from './lib/dashboard.mjs';
import { applyVerifiedDismissals, runTriageLoop, writeReports } from './lib/orchestrator.mjs';
import { loadState, summarizeState } from './lib/state.mjs';

const ADAPTERS = {
  'waypoint-requests': createWaypointRequestsAdapter,
};

function parseArgs(argv) {
  const opts = {
    adapter: 'waypoint-requests',
    mode: 'status', // run | stage0-only | cross-verify-only | status | report | dashboard | apply-dismiss
    stateDir: '',
    limit: 0,
    sandboxMode: 'auto',
    allowGoFallback: false,
    dashboard: false,
    dashboardPort: 21580,
    dashboardHost: '0.0.0.0',
    includeDeterministic: true,
    includeVerified: true,
  };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === '--run') opts.mode = 'run';
    else if (a === '--stage0-only') opts.mode = 'stage0-only';
    else if (a === '--cross-verify-only') opts.mode = 'cross-verify-only';
    else if (a === '--status') opts.mode = 'status';
    else if (a === '--report') opts.mode = 'report';
    else if (a === '--dashboard-only') opts.mode = 'dashboard';
    else if (a === '--apply-dismiss') opts.mode = 'apply-dismiss';
    else if (a === '--dashboard') opts.dashboard = true;
    else if (a === '--allow-go-fallback') opts.allowGoFallback = true;
    else if (a === '--deterministic-only') {
      opts.includeDeterministic = true;
      opts.includeVerified = false;
    } else if (a === '--adapter' && argv[i + 1]) opts.adapter = argv[++i];
    else if (a === '--state-dir' && argv[i + 1]) opts.stateDir = argv[++i];
    else if (a === '--limit' && argv[i + 1]) opts.limit = Number.parseInt(argv[++i], 10) || 0;
    else if (a === '--sandbox' && argv[i + 1]) opts.sandboxMode = argv[++i];
    else if (a === '--port' && argv[i + 1]) opts.dashboardPort = Number.parseInt(argv[++i], 10) || 21580;
    else if (a === '--host' && argv[i + 1]) opts.dashboardHost = argv[++i];
    else if (a === '-h' || a === '--help') {
      console.log(`Usage: node tools/verify-loop/cli.mjs [mode] [options]

Modes:
  --run                  Run Stage 0 -> Stage 1 (Qwen4) -> Stage 2 (Qwen4 Adv) -> Stage 3 (DeepSeek/Muse free)
  --stage0-only          Run ONLY deterministic Stage 0 evidence collection + objective staleness checks (0 LLM tokens)
  --cross-verify-only    Resume ONLY Stage 3 cross-family verification for items in pending_cross_verify
  --status               Print live JSON summary from state.json
  --report               Regenerate REPORT.md & apply-dismissals.sh from state.json
  --dashboard-only       Serve the live HTML dashboard without running workers
  --apply-dismiss        Explicitly execute wp request dismiss on verified/deterministic dismissals (opt-in!)

Options:
  --adapter NAME         Adapter name (default: waypoint-requests)
  --state-dir DIR        Persistent resumable state directory
  --limit N              Process at most N items in this invocation
  --sandbox MODE         auto (default, uses hardened Docker :ro) | docker | host
  --allow-go-fallback    Allow paid opencode-go/* fallback if free DeepSeek/Muse hit daily limits (default: off)
  --dashboard            Also run the live HTML dashboard while --run executes
  --port PORT            Dashboard port (default: 21580)
  --deterministic-only   With --apply-dismiss, only apply Stage 0 deterministic dismissals`);
      process.exit(0);
    }
  }
  return opts;
}

async function main() {
  const opts = parseArgs(process.argv.slice(2));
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
    allowGoFallback: opts.allowGoFallback,
    dashboardPort: opts.dashboardPort,
    dashboardHost: opts.dashboardHost,
  });

  if (opts.mode === 'status') {
    const state = loadState(config.stateDir, adapter.name);
    console.log(JSON.stringify(summarizeState(state), null, 2));
    return;
  }

  if (opts.mode === 'report') {
    const state = loadState(config.stateDir, adapter.name);
    writeReports(config, adapter, state);
    console.log(`Wrote ${config.stateDir}/REPORT.md and apply-dismissals.sh`);
    return;
  }

  if (opts.mode === 'dashboard') {
    startDashboardServer({
      stateDir: config.stateDir,
      adapterName: adapter.name,
      host: config.dashboardHost,
      port: config.dashboardPort,
    });
    console.log(`Dashboard listening on http://${config.dashboardHost}:${config.dashboardPort}`);
    return;
  }

  if (opts.mode === 'apply-dismiss') {
    const res = await applyVerifiedDismissals({
      config,
      adapter,
      includeDeterministic: opts.includeDeterministic,
      includeVerified: opts.includeVerified,
      limit: config.limit,
    });
    console.log(JSON.stringify(res, null, 2));
    return;
  }

  let dashServer = null;
  if (opts.dashboard) {
    dashServer = startDashboardServer({
      stateDir: config.stateDir,
      adapterName: adapter.name,
      host: config.dashboardHost,
      port: config.dashboardPort,
    });
    console.log(`[dashboard] Listening on http://${config.dashboardHost}:${config.dashboardPort}`);
  }

  try {
    const { summary } = await runTriageLoop({
      config,
      adapter,
      stage0Only: opts.mode === 'stage0-only',
      crossVerifyOnly: opts.mode === 'cross-verify-only',
    });
    console.log(JSON.stringify(summary, null, 2));
  } finally {
    if (dashServer) dashServer.close();
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
