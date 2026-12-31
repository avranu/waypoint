import fs from 'node:fs';
import path from 'node:path';
import { runValidatedStage } from './runner.mjs';
import { WORKSPACE_ACCESS } from './sandbox.mjs';
import { CORE_BUCKETS, loadState, saveStateAtomic, summarizeState, upsertItems } from './state.mjs';

export function itemStepDir(stateDir, itemKey) {
  const safe = String(itemKey).replace(/[^a-zA-Z0-9_.-]+/g, '_');
  return path.join(stateDir, 'items', safe);
}

export function writeReports(config, adapter, state) {
  fs.mkdirSync(config.stateDir, { recursive: true });
  const summary = summarizeState(state, {
    knownBuckets: adapter.knownBuckets || [],
    inProgressBuckets: adapter.inProgressBuckets || [CORE_BUCKETS.PENDING, CORE_BUCKETS.DEFERRED],
  });
  fs.writeFileSync(
    path.join(config.stateDir, 'verify-summary.json'),
    JSON.stringify(summary, null, 2) + '\n',
    'utf8'
  );
  if (typeof adapter.formatReport === 'function') {
    const md = adapter.formatReport(state, summary);
    fs.writeFileSync(path.join(config.stateDir, 'REPORT.md'), md, 'utf8');
  }
  if (typeof adapter.formatApplyScript === 'function') {
    const sh = adapter.formatApplyScript(state);
    const shPath = path.join(config.stateDir, 'apply-actions.sh');
    fs.writeFileSync(shPath, sh, { encoding: 'utf8', mode: 0o755 });
  }
  return summary;
}

/**
 * Generalized, adapter-agnostic multi-stage verification / audit / UAT loop runner.
 *
 * Every adapter supplies:
 *  - name, knownBuckets, inProgressBuckets, externalCloseBucket
 *  - listItems(config)
 *  - collectEvidence(item, config) -> Stage 0 deterministic evidence (0 LLM tokens);
 *      may return `{ shortCircuit: true, bucket, finalReason, meta }`
 *  - stages: ordered array of stage descriptors:
 *      {
 *        id: string,
 *        modelRole: string,            // key in config.models
 *        workspaceAccess?: 'none'|'ro'|'rw',
 *        rubricWritable?: boolean,
 *        isDeferredResume?: boolean,   // e.g. cross-family Stage 3 resume pass
 *        shouldRun(rec, opts): boolean,
 *        buildPrompt(rec, ctx): string,
 *        validate(raw): { ok, value?, error? },
 *        resolve(rec, stageResult): { bucket?, finalReason?, meta?, done?: boolean, pauseModelRoleOnRateLimit?: boolean }
 *      }
 *  - optional outerPass(state, config, ctx) for nested inner/outer Ralph/UAT loops
 *  - optional applyAction(rec, config) (NEVER called during --run; opt-in only)
 */
export async function runVerifyLoop({
  config,
  adapter,
  stage0Only = false,
  onlyStageIds = null,
  runStageFn = runValidatedStage,
  log = (msg) => process.stdout.write(`${msg}\n`),
}) {
  const state = loadState(config.stateDir, adapter.name);
  state.status = 'running';
  if (!state.startedAt) state.startedAt = new Date().toISOString();

  log(`[verify-loop] Listing items via adapter=${adapter.name}...`);
  const listed = await adapter.listItems(config);
  upsertItems(state, listed, {
    externalCloseBucket: adapter.externalCloseBucket || CORE_BUCKETS.CLOSED_EXTERNAL,
  });
  saveStateAtomic(config.stateDir, state);
  log(`[verify-loop] Loaded ${state.order.length} items.`);

  const stages = Array.isArray(adapter.stages) ? adapter.stages : [];
  const stageFilter = Array.isArray(onlyStageIds) && onlyStageIds.length > 0 ? new Set(onlyStageIds) : null;
  const pausedModelRoles = new Set();

  let processed = 0;

  for (const key of state.order) {
    if (config.limit > 0 && processed >= config.limit) break;
    const rec = state.items[key];
    if (!rec) continue;
    if (!rec.stages) rec.stages = {};
    if (!rec.meta) rec.meta = {};

    const needsStage0 = !rec.stage0 && !stageFilter;
    const eligibleStage =
      !stage0Only &&
      stages.some((st) => {
        if (stageFilter && !stageFilter.has(st.id)) return false;
        if (pausedModelRoles.has(st.modelRole)) return false;
        return st.shouldRun(rec, { stageFilter });
      });

    if (!needsStage0 && !eligibleStage) continue;

    const stepDir = itemStepDir(config.stateDir, rec.key);
    fs.mkdirSync(stepDir, { recursive: true });
    const evidenceFile = path.join(stepDir, 'evidence.json');

    // --- STAGE 0: Deterministic evidence collection (0 LLM tokens) ---
    if (!rec.stage0) {
      log(`[stage0] Collecting deterministic evidence for ${rec.key}...`);
      const stage0 = await adapter.collectEvidence(rec.raw, config);
      rec.stage0 = stage0;
      fs.writeFileSync(evidenceFile, JSON.stringify(stage0, null, 2) + '\n', 'utf8');

      if (stage0.shortCircuit) {
        rec.bucket = stage0.bucket;
        rec.finalReason = stage0.finalReason || 'Deterministic Stage 0 resolution';
        if (stage0.meta && typeof stage0.meta === 'object') {
          rec.meta = { ...rec.meta, ...stage0.meta };
        }
        rec.updatedAt = new Date().toISOString();
        saveStateAtomic(config.stateDir, state);
        writeReports(config, adapter, state);
        log(`[stage0] ${rec.key} -> ${rec.bucket} (${rec.finalReason})`);
        processed++;
        continue;
      }
      saveStateAtomic(config.stateDir, state);
    }

    if (stage0Only) {
      processed++;
      continue;
    }

    const repos = Array.isArray(rec.stage0?.repos)
      ? rec.stage0.repos
      : Array.isArray(rec.stage0?.readOnlyRepos)
        ? rec.stage0.readOnlyRepos
        : [];
    const onHeartbeat = (hb) => {
      state.heartbeat = { itemKey: rec.key, ...hb };
      saveStateAtomic(config.stateDir, state);
    };

    const rubricText =
      config.rubricExtensionsFile && fs.existsSync(config.rubricExtensionsFile)
        ? fs.readFileSync(config.rubricExtensionsFile, 'utf8').trim()
        : '';

    let ranAnyStage = false;
    for (const st of stages) {
      if (stageFilter && !stageFilter.has(st.id)) continue;
      if (!st.shouldRun(rec, { stageFilter })) continue;
      if (pausedModelRoles.has(st.modelRole)) {
        log(`[${st.id}] ${rec.key} deferred (model role ${st.modelRole} rate-limited in this pass)`);
        break;
      }

      const outFile = path.join(stepDir, `${st.id}-output.json`);
      const logFile = path.join(stepDir, `${st.id}.log`);
      const modelSpec = config.models[st.modelRole];
      const prompt = st.buildPrompt(rec, {
        evidenceFile,
        outputFile: outFile,
        stepDir,
        rubricExtensionsFile: config.rubricExtensionsFile,
        rubricText,
        config,
      });

      log(`[${st.id}:${st.modelRole}] Running on ${rec.key}...`);
      const result = await runStageFn({
        config,
        modelSpec,
        prompt,
        outputFile: outFile,
        validate: st.validate,
        stepDir,
        readOnlyRepos: repos,
        workspaceAccess: st.workspaceAccess || config.workspaceAccess || WORKSPACE_ACCESS.RO,
        rubricExtensionsFile: config.rubricExtensionsFile,
        rubricWritable: Boolean(st.rubricWritable),
        logPath: logFile,
        title: `${st.id}-${rec.key}`,
        onHeartbeat,
      });
      ranAnyStage = true;
      rec.stages[st.id] = result;

      const decision = st.resolve(rec, result);
      if (decision.bucket) rec.bucket = decision.bucket;
      if (decision.finalReason !== undefined && decision.finalReason !== '') {
        rec.finalReason = decision.finalReason;
      }
      if (decision.meta && typeof decision.meta === 'object') {
        rec.meta = { ...rec.meta, ...decision.meta };
      }
      if (decision.pauseModelRoleOnRateLimit && !result.ok && result.rateLimited) {
        pausedModelRoles.add(st.modelRole);
        log(
          `[${st.id}] Free-tier rate limit hit on ${st.modelRole} (${result.error}); deferring remaining ${st.id} checks without spending paid quota.`
        );
      }
      rec.updatedAt = new Date().toISOString();
      saveStateAtomic(config.stateDir, state);
      writeReports(config, adapter, state);
      if (decision.done) {
        log(`[${st.id}] ${rec.key} -> ${rec.bucket}`);
        break;
      }
    }

    if (ranAnyStage) processed++;
  }

  // Optional outer-loop senior pass hook (e.g. for nested Ralph/UAT loops updating rubric-extensions.md).
  if (!stage0Only && !stageFilter && typeof adapter.outerPass === 'function') {
    const outerRes = await adapter.outerPass(state, config, { runStageFn, log });
    if (outerRes?.incremented) {
      state.outerPass = (state.outerPass || 0) + 1;
      saveStateAtomic(config.stateDir, state);
    }
  }

  state.heartbeat = null;
  const summary = writeReports(config, adapter, state);
  const inProgress = adapter.inProgressBuckets || [CORE_BUCKETS.PENDING, CORE_BUCKETS.DEFERRED];
  const remaining = inProgress.reduce((acc, b) => acc + (summary.counts[b] || 0), 0);
  if (remaining === 0) {
    state.status = 'completed';
    state.completedAt = new Date().toISOString();
  } else if (pausedModelRoles.size > 0) {
    state.status = 'paused_rate_limit';
  } else {
    state.status = 'idle';
  }
  saveStateAtomic(config.stateDir, state);
  const finalSummary = writeReports(config, adapter, state);
  return { state, summary: finalSummary };
}

/**
 * Explicit opt-in execution of adapter side effects (NEVER called automatically in default dry-run mode).
 */
export async function applyAdapterActions({
  config,
  adapter,
  eligibleBuckets = [],
  limit = 0,
  log = (msg) => process.stdout.write(`${msg}\n`),
}) {
  if (typeof adapter.applyAction !== 'function') {
    throw new Error(`Adapter "${adapter.name}" does not support applyAction`);
  }
  const state = loadState(config.stateDir, adapter.name);
  const allowed = new Set(eligibleBuckets);
  let applied = 0;
  let skipped = 0;
  let failed = 0;

  for (const key of state.order) {
    if (limit > 0 && applied >= limit) break;
    const rec = state.items[key];
    if (!rec || !allowed.has(rec.bucket)) continue;
    const res = await adapter.applyAction(rec, config);
    if (res.ok) {
      rec.bucket = res.nextBucket || adapter.appliedBucket || 'applied';
      rec.appliedAt = new Date().toISOString();
      rec.applyError = '';
      applied++;
      log(`[apply] ${rec.key} -> ${rec.bucket}: ${res.note || ''}`);
    } else if (res.skipped) {
      skipped++;
      rec.applyError = res.error || 'Skipped by freshness guard';
      log(`[apply] Skipped ${rec.key}: ${rec.applyError}`);
    } else {
      failed++;
      rec.applyError = res.error || 'unknown error';
      log(`[apply] Failed ${rec.key}: ${rec.applyError}`);
    }
    rec.updatedAt = new Date().toISOString();
    saveStateAtomic(config.stateDir, state);
  }
  const summary = writeReports(config, adapter, state);
  return { applied, skipped, failed, summary };
}
