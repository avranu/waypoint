import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { runValidatedStage } from './runner.mjs';
import {
  SANDBOX_MODES,
  WORKSPACE_ACCESS,
  buildSandboxInvocation,
  cleanupSandboxHome,
  sanitizeContainerName,
  selectDockerImage,
  validateSandboxMode,
} from './sandbox.mjs';
import {
  CORE_BUCKETS,
  acquireStateLock,
  loadState,
  resetItemForNewRound,
  saveHeartbeatAtomic,
  saveStateAtomic,
  stage0NeedsRefresh,
  summarizeState,
  upsertItems,
} from './state.mjs';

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
    const md = adapter.formatReport(state, summary, config);
    fs.writeFileSync(path.join(config.stateDir, 'REPORT.md'), md, 'utf8');
  }
  if (typeof adapter.formatApplyScript === 'function') {
    const sh = adapter.formatApplyScript(state, config);
    const shPath = path.join(config.stateDir, 'apply-actions.sh');
    fs.writeFileSync(shPath, sh, { encoding: 'utf8', mode: 0o755 });
  }
  return summary;
}

/**
 * Built-in deterministic command-gate runner for `stage.kind === 'command'` stages
 * (e.g., `go vet`, `npm test`, `wp test`, `git diff --stat` / beforeSha !== afterSha checks)
 * so Ralph/UAT/audit adapters run deterministic gates BEFORE LLM verifiers at 0 tokens.
 */
/**
 * Builds the zero-egress Docker invocation for a deterministic command gate.
 * Split out from runDeterministicCommandStage so the exact docker args
 * (networkMode:'none', repo mounts, includeOpencodeAuth:false) are testable
 * without a running daemon.
 */
export function buildDeterministicCommandInvocation(stage, rec, ctx = {}) {
  const spec = stage.buildCommand(rec, ctx);
  const config = ctx.config || {};
  const stepDir = ctx.stepDir || spec.cwd || config.stateDir;
  if (!stepDir) throw new Error('buildDeterministicCommandInvocation requires ctx.stepDir');
  const workspaceAccess =
    ctx.workspaceAccess || stage.workspaceAccess || config.workspaceAccess || WORKSPACE_ACCESS.RO;
  const writableRepos = ctx.writableRepos || rec?.stage0?.writableRepos || [];
  const readOnlyRepos = ctx.readOnlyRepos || rec?.stage0?.readOnlyRepos || [];
  const dockerBin = config.dockerBin || 'docker';
  // An explicitly configured image is trusted as-is; only auto-select (which
  // probes the daemon for a cached image) when none was configured.
  const image =
    ctx.dockerImage ||
    config.dockerImage ||
    selectDockerImage({ preferredImage: config.dockerImage || '', dockerBin });
  if (!image) {
    throw new Error(
      'Fail-closed sandbox error: deterministic command stage in docker mode requires a Docker image'
    );
  }
  return {
    ...buildSandboxInvocation({
      image,
      containerName: sanitizeContainerName('wp-verify-cmd', stage.id || 'command'),
      innerCmd: spec.cmd,
      innerArgs: spec.args || [],
      stepDir,
      stateDir: config.stateDir,
      workspaceAccess,
      writableRepos,
      readOnlyRepos,
      repos: ctx.repos || spec.repos || [],
      networkMode: 'none',
      includeOpencodeAuth: false,
      memoryLimit: config.dockerMemory || '4g',
      cpuLimit: config.dockerCpus || '2',
      hostHome: config.hostHome,
      dockerBin,
    }),
    spec,
  };
}

export function runDeterministicCommandStage(stage, rec, ctx = {}) {
  const config = ctx.config || {};
  const startedAt = Date.now();
  const mode = ctx.sandboxMode || config.sandboxMode || SANDBOX_MODES.HOST;
  const failResult = (err) => ({
    ok: false,
    exitCode: typeof err?.status === 'number' ? err.status : 1,
    durationMs: Date.now() - startedAt,
    error: String(err?.stderr || err?.message || err || '').slice(-4000),
    value: {
      final: true,
      verdict: 'FAIL',
      stdoutTail: String(err?.stdout || '').slice(-2000),
      stderrTail: String(err?.stderr || err?.message || '').slice(-2000),
    },
  });

  if (validateSandboxMode(mode) === SANDBOX_MODES.DOCKER) {
    // Zero-egress Docker sandbox for deterministic gates — never fall back to
    // a direct host exec in docker mode (fail closed instead).
    let built;
    let specTimeoutMs = 10 * 60_000;
    try {
      built = buildDeterministicCommandInvocation(stage, rec, ctx);
      specTimeoutMs = built.spec.timeoutMs || specTimeoutMs;
      const out = execFileSync(built.cmd, built.args, {
        cwd: ctx.stepDir,
        encoding: 'utf8',
        stdio: ['ignore', 'pipe', 'pipe'],
        timeout: specTimeoutMs,
      });
      return {
        ok: true,
        exitCode: 0,
        durationMs: Date.now() - startedAt,
        value: {
          final: true,
          verdict: 'PASS',
          stdoutTail: String(out || '').slice(-4000),
        },
      };
    } catch (err) {
      return failResult(err);
    } finally {
      if (built) cleanupSandboxHome(built.sandboxHome);
    }
  }

  const spec = stage.buildCommand(rec, ctx);
  try {
    const out = execFileSync(spec.cmd, spec.args || [], {
      cwd: spec.cwd || ctx.stepDir,
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
      timeout: spec.timeoutMs || 10 * 60_000,
    });
    return {
      ok: true,
      exitCode: 0,
      durationMs: Date.now() - startedAt,
      value: {
        final: true,
        verdict: 'PASS',
        stdoutTail: String(out || '').slice(-4000),
      },
    };
  } catch (err) {
    return failResult(err);
  }
}

/**
 * Generalized, adapter-agnostic multi-stage + nested inner/outer verification/audit/UAT loop engine.
 *
 * Supported stage kinds:
 *  - `kind: 'command'`: deterministic host/worktree gate (0 LLM tokens, fail-closed on exit code)
 *  - `kind: 'llm'` (default): sandboxed LLM worker with fail-closed JSON contract + optional grounding validator
 *
 * Supports nested inner/outer loops:
 *  - `adapter.outerPass(state, config, ctx)` can update `rubric-extensions.md`, re-queue items, and
 *    return `{ continueLoop: true }` to trigger another inner pass (bounded by `config.maxOuterPasses`).
 */
export async function runVerifyLoop({
  config,
  adapter,
  stage0Only = false,
  onlyStageIds = null,
  runStageFn = runValidatedStage,
  runCommandStageFn = runDeterministicCommandStage,
  log = (msg) => process.stdout.write(`${msg}\n`),
}) {
  const unlock = acquireStateLock(config.stateDir);
  const state = loadState(config.stateDir, adapter.name);
  let pausedModelRoles = new Set();

  try {
    state.status = 'running';
    if (!state.startedAt) state.startedAt = new Date().toISOString();

    log(`[verify-loop] Listing items via adapter=${adapter.name}...`);
    const listed = await adapter.listItems(config);
    // Full listed items (incl. bodies) live ONLY in this in-memory map;
    // state.json persists compact metadata via upsertItems' compact raw.
    const listedByKey = new Map((listed || []).map((it) => [it.key, it]));
    upsertItems(state, listed, {
      externalCloseBucket: adapter.externalCloseBucket || CORE_BUCKETS.CLOSED_EXTERNAL,
      terminalAppliedBucket: adapter.appliedBucket || '',
      getSourceVersion: adapter.getSourceVersion,
    });
    saveStateAtomic(config.stateDir, state);
    log(`[verify-loop] Loaded ${state.order.length} items.`);

    const stages = Array.isArray(adapter.stages) ? adapter.stages : [];
    const stageFilter = Array.isArray(onlyStageIds) && onlyStageIds.length > 0 ? new Set(onlyStageIds) : null;
    const maxOuter = Math.max(1, config.maxOuterPasses || 1);

    let totalProcessed = 0;
    let outerIter = 0;

    while (outerIter < maxOuter) {
      outerIter++;
      pausedModelRoles = new Set();
      let passProcessed = 0;
      let hitLimit = false;

      for (const key of state.order) {
        if (config.limit > 0 && totalProcessed >= config.limit) {
          hitLimit = true;
          break;
        }
        const rec = state.items[key];
        if (!rec) continue;
        if (!rec.stages) rec.stages = {};
        if (!rec.meta) rec.meta = {};
        if (!rec.stageRetries || typeof rec.stageRetries !== 'object') rec.stageRetries = {};
        if (!Array.isArray(rec.attempts)) rec.attempts = [];

        // Evidence-schema refresh: a still-pending item whose stored stage0
        // predates adapter.evidenceSchemaVersion re-collects stage0 (fresh
        // evidence.json) without touching completed items or their outcomes.
        const staleStage0 = stage0NeedsRefresh(
          rec,
          adapter.evidenceSchemaVersion,
          adapter.inProgressBuckets || null
        );
        const needsStage0 = (!rec.stage0 && !stageFilter) || staleStage0;
        const eligibleStage =
          !stage0Only &&
          stages.some((st) => {
            if (stageFilter && !stageFilter.has(st.id)) return false;
            if (st.modelRole && pausedModelRoles.has(st.modelRole)) return false;
            return st.shouldRun(rec, { stageFilter, config });
          });

        if (!needsStage0 && !eligibleStage) continue;

        const stepDir = itemStepDir(config.stateDir, rec.key);
        fs.mkdirSync(stepDir, { recursive: true });
        const evidenceFile = path.join(stepDir, 'evidence.json');

        // --- STAGE 0: Deterministic evidence collection (0 LLM tokens) ---
        if (!rec.stage0 || staleStage0) {
          log(`[stage0] Collecting deterministic evidence for ${rec.key}...`);
          const stage0 = await adapter.collectEvidence(listedByKey.get(rec.key) || rec, config);
          rec.stage0 = stage0;
          fs.writeFileSync(evidenceFile, JSON.stringify(stage0, null, 2) + '\n', 'utf8');

          if (stage0.shortCircuit) {
            rec.attempts.push({
              round: rec.round || 1,
              stageId: 'stage0',
              ok: true,
              verdict: stage0.bucket || null,
              confidence: null,
              originalVerdict: null,
              downgraded: false,
              ruleId: stage0.ruleId || null,
              model: 'deterministic',
              durationMs: 0,
              error: '',
              at: new Date().toISOString(),
            });
            rec.bucket = stage0.bucket;
            rec.finalReason = stage0.finalReason || 'Deterministic Stage 0 resolution';
            if (stage0.meta && typeof stage0.meta === 'object') {
              rec.meta = { ...rec.meta, ...stage0.meta };
            }
            rec.updatedAt = new Date().toISOString();
            saveStateAtomic(config.stateDir, state);
            log(`[stage0] ${rec.key} -> ${rec.bucket} (${rec.finalReason})`);
            totalProcessed++;
            passProcessed++;
            continue;
          }
          saveStateAtomic(config.stateDir, state);
        }

        if (stage0Only) {
          totalProcessed++;
          passProcessed++;
          continue;
        }

        const writableRepos = Array.isArray(rec.stage0?.writableRepos) ? rec.stage0.writableRepos : [];
        const readOnlyRepos = Array.isArray(rec.stage0?.readOnlyRepos) ? rec.stage0.readOnlyRepos : [];

        // Lightweight heartbeat file avoids rewriting multi-MB state.json every 15s.
        const onHeartbeat = (hb) => {
          const beat = { itemKey: rec.key, ...hb };
          state.heartbeat = beat;
          saveHeartbeatAtomic(config.stateDir, beat);
        };

        const rubricText =
          config.rubricExtensionsFile && fs.existsSync(config.rubricExtensionsFile)
            ? fs.readFileSync(config.rubricExtensionsFile, 'utf8').trim()
            : '';

        let ranAnyStage = false;
        for (const st of stages) {
          if (stageFilter && !stageFilter.has(st.id)) continue;
          if (!st.shouldRun(rec, { stageFilter, config })) continue;
          if (st.modelRole && pausedModelRoles.has(st.modelRole)) {
            log(`[${st.id}] ${rec.key} deferred (model role ${st.modelRole} rate-limited in this pass)`);
            break;
          }

          const outFile = path.join(stepDir, `${st.id}-output.json`);
          const logFile = path.join(stepDir, `${st.id}.log`);
          const stageCtx = {
            evidenceFile,
            outputFile: outFile,
            stepDir,
            rubricExtensionsFile: config.rubricExtensionsFile,
            rubricText,
            config,
            writableRepos,
            readOnlyRepos,
            workspaceAccess: st.workspaceAccess || config.workspaceAccess || WORKSPACE_ACCESS.RO,
          };

          let result;
          if (st.kind === 'command') {
            log(`[${st.id}:command] Running deterministic gate on ${rec.key}...`);
            result = await runCommandStageFn(st, rec, stageCtx);
          } else {
            const modelSpec = config.models[st.modelRole];
            const prompt = st.buildPrompt(rec, stageCtx);
            const validateGrounding =
              typeof st.validateGrounding === 'function' ? (val) => st.validateGrounding(val, rec) : null;
            log(`[${st.id}:${st.modelRole}] Running on ${rec.key}...`);
            result = await runStageFn({
              config,
              modelSpec,
              prompt,
              outputFile: outFile,
              validate: st.validate,
              validateGrounding,
              stepDir,
              writableRepos,
              readOnlyRepos,
              workspaceAccess: st.workspaceAccess || config.workspaceAccess || WORKSPACE_ACCESS.RO,
              rubricExtensionsFile: config.rubricExtensionsFile,
              rubricWritable: Boolean(st.rubricWritable),
              logPath: logFile,
              title: `${st.id}-${rec.key}`,
              onHeartbeat,
            });
          }

          ranAnyStage = true;
          rec.stages[st.id] = result;
          rec.attempts.push({
            round: rec.round || 1,
            stageId: st.id,
            ok: Boolean(result.ok),
            verdict: result.value?.verdict || null,
            confidence: result.value?.confidence || null,
            originalVerdict:
              result.value?.original_verdict ?? result.value?.originalVerdict ?? result.value?.verdict ?? null,
            downgraded: Boolean(
              result.value?.downgraded_from_low_confidence ?? result.value?.downgraded ?? false
            ),
            usage: result.value?.usage ?? result.usage ?? null,
            model: result.model || st.kind || null,
            durationMs: result.durationMs || 0,
            error: result.ok ? '' : String(result.error || '').slice(0, 240),
            at: new Date().toISOString(),
          });

          const decision = st.resolve(rec, result, { config });
          if (decision.bucket) rec.bucket = decision.bucket;
          if (decision.finalReason !== undefined && decision.finalReason !== '') {
            rec.finalReason = decision.finalReason;
          }
          if (decision.meta && typeof decision.meta === 'object') {
            rec.meta = { ...rec.meta, ...decision.meta };
          }
          if (decision.incrementStageRetry) {
            if (!rec.stageRetries || typeof rec.stageRetries !== 'object') rec.stageRetries = {};
            const sid = String(decision.incrementStageRetry);
            rec.stageRetries[sid] = (rec.stageRetries[sid] || 0) + 1;
          } else if (decision.incrementRetry) {
            rec.retryCount = (rec.retryCount || 0) + 1;
          }
          if (decision.stageRetries && typeof decision.stageRetries === 'object') {
            if (!rec.stageRetries || typeof rec.stageRetries !== 'object') rec.stageRetries = {};
            rec.stageRetries = { ...rec.stageRetries, ...decision.stageRetries };
          }
          if (decision.resetStageIds && Array.isArray(decision.resetStageIds)) {
            for (const rid of decision.resetStageIds) delete rec.stages[rid];
          }
          if (decision.pauseModelRoleOnRateLimit && !result.ok && result.rateLimited && st.modelRole) {
            pausedModelRoles.add(st.modelRole);
            log(
              `[${st.id}] Free-tier rate limit hit on ${st.modelRole} (${result.error}); deferring remaining ${st.id} checks without spending paid quota.`
            );
          }
          rec.updatedAt = new Date().toISOString();
          saveStateAtomic(config.stateDir, state);
          if (decision.done) {
            log(`[${st.id}] ${rec.key} -> ${rec.bucket}`);
            break;
          }
        }

        if (ranAnyStage) {
          totalProcessed++;
          passProcessed++;
          if (passProcessed % 5 === 0) writeReports(config, adapter, state);
        }
      }

      // Optional nested outer-loop pass (e.g. senior audit updating rubric-extensions.md and re-queuing items).
      let continueOuter = false;
      if (!stage0Only && !stageFilter && !hitLimit && typeof adapter.outerPass === 'function') {
        const outerRes = await adapter.outerPass(state, config, {
          runStageFn,
          log,
          pausedModelRoles,
          outerIter,
        });
        if (outerRes?.incremented || outerRes?.updatedRubric || outerRes?.continueLoop) {
          state.outerPass = (state.outerPass || 0) + 1;
        }
        if (Array.isArray(outerRes?.requeuedKeys)) {
          for (const rk of outerRes.requeuedKeys) {
            const rec = state.items[rk];
            if (!rec) continue;
            resetItemForNewRound(rec, { reason: 'outer_pass_requeue', resetStage0: false });
          }
        }
        saveStateAtomic(config.stateDir, state);
        continueOuter = Boolean(outerRes?.continueLoop);
      }

      if (!continueOuter) break;
    }

    state.heartbeat = null;
    saveHeartbeatAtomic(config.stateDir, null);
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
  } catch (err) {
    state.status = 'error';
    state.heartbeat = null;
    saveHeartbeatAtomic(config.stateDir, null);
    try {
      saveStateAtomic(config.stateDir, state);
    } catch {
      // Ignore secondary save failure.
    }
    throw err;
  } finally {
    unlock();
  }
}

/**
 * Explicit opt-in execution of adapter side effects (NEVER called automatically in default dry-run mode).
 * Enforces `config.dryRun === false` and counts `--limit` by attempted items.
 */
export async function applyAdapterActions({
  config,
  adapter,
  eligibleBuckets = [],
  limit = 0,
  log = (msg) => process.stdout.write(`${msg}\n`),
}) {
  if (config.dryRun !== false) {
    throw new Error('Refusing to apply actions while config.dryRun is true; pass dryRun: false explicitly.');
  }
  if (typeof adapter.applyAction !== 'function') {
    throw new Error(`Adapter "${adapter.name}" does not support applyAction`);
  }

  const unlock = acquireStateLock(config.stateDir);
  try {
    if (typeof adapter.preflightApply === 'function') {
      const pre = await adapter.preflightApply(config, { log });
      if (pre && pre.ok === false) {
        throw new Error(`Apply preflight failed: ${pre.error}`);
      }
    }

    const state = loadState(config.stateDir, adapter.name);
    const allowed = new Set(eligibleBuckets);
    let attempted = 0;
    let applied = 0;
    let skipped = 0;
    let failed = 0;

    for (const key of state.order) {
      if (limit > 0 && attempted >= limit) break;
      const rec = state.items[key];
      if (!rec || !allowed.has(rec.bucket)) continue;
      attempted++;
      const res = await adapter.applyAction(rec, config);
      if (res.ok) {
        const nextBucket = res.nextBucket || adapter.appliedBucket || 'applied';
        if (Array.isArray(adapter.knownBuckets) && adapter.knownBuckets.length > 0 && !adapter.knownBuckets.includes(nextBucket)) {
          throw new Error(
            `applyAction for ${rec.key} returned unknown bucket "${nextBucket}" not in adapter.knownBuckets (${adapter.knownBuckets.join(', ')})`
          );
        }
        rec.bucket = nextBucket;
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
    return { attempted, applied, skipped, failed, summary };
  } finally {
    unlock();
  }
}
