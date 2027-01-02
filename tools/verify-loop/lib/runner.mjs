import { spawn } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import {
  buildJsonRecoveryPrompt,
  clearStaleOutput,
  detectRateOrQuotaLimit,
  readOrExtractJsonObject,
} from './contracts.mjs';
import {
  SANDBOX_MODES,
  WORKSPACE_ACCESS,
  buildSanitizedWaypointEnv,
  buildSandboxInvocation,
  cleanupSandboxHome,
  isDockerAvailable,
  prepareSandboxHome,
  sanitizeContainerName,
  resolveNetworkModeForModel,
  selectDockerImage,
  stopDockerContainerSafe,
  validateSandboxMode,
} from './sandbox.mjs';

export { resolveNetworkModeForModel };
import {
  buildStallInvestigationPrompt,
  evaluateDeterministicStallProbe,
  inspectWorkerHealth,
  normalizeStallVerdict,
  readLogTail,
} from './stall-investigator.mjs';

const activeContainers = new Set();
let signalHandlersInstalled = false;

function installSignalCleanup(dockerBin) {
  if (signalHandlersInstalled) return;
  signalHandlersInstalled = true;
  const cleanup = () => {
    for (const name of [...activeContainers]) {
      stopDockerContainerSafe(name, dockerBin);
      activeContainers.delete(name);
    }
  };
  process.once('SIGINT', () => {
    cleanup();
    process.exit(130);
  });
  process.once('SIGTERM', () => {
    cleanup();
    process.exit(143);
  });
}

function killPidSafe(pid) {
  if (!pid || !Number.isInteger(pid) || pid <= 1) return;
  try {
    process.kill(-pid, 'SIGTERM');
  } catch {
    try {
      process.kill(pid, 'SIGTERM');
    } catch {
      return;
    }
  }
  setTimeout(() => {
    try {
      process.kill(-pid, 'SIGKILL');
    } catch {
      try {
        process.kill(pid, 'SIGKILL');
      } catch {
        // already dead
      }
    }
  }, 5000).unref();
}

export function buildOpenCodeInvocation(config, model, prompt, { title = 'verify' } = {}) {
  return {
    cmd: config.opencodeBin,
    args: [
      'run',
      '--standalone',
      '--auto',
      '--archived',
      '--title',
      title,
      '--model',
      model,
      prompt,
    ],
  };
}

/**
 * Splits a model spec into free/local models vs opt-in paid models so paid fallbacks
 * are ONLY ever used after ALL free models fail with confirmed quota/rate-limit exhaustion
 * (never after a schema error, crash, or timeout).
 */
export function resolveModelTiers(modelSpec, { allowGoFallback = false } = {}) {
  const freeModels = [];
  if (modelSpec?.model) freeModels.push(modelSpec.model);
  for (const m of modelSpec?.freeFallbacks || []) {
    if (m && !freeModels.includes(m)) freeModels.push(m);
  }
  const paidModels = [];
  if (allowGoFallback) {
    for (const m of modelSpec?.paidFallbacks || []) {
      if (m && !freeModels.includes(m) && !paidModels.includes(m)) paidModels.push(m);
    }
  }
  return { freeModels, paidModels };
}

export function resolveModelChain(modelSpec, { allowGoFallback = false } = {}) {
  const { freeModels, paidModels } = resolveModelTiers(modelSpec, { allowGoFallback });
  return [...freeModels, ...paidModels];
}

const STALL_PROBE_FALLBACK_MODEL = 'basalt-eshu/qwen4-35b-a3b-abliterated';

/**
 * Full stall-investigator chain: every free model in order, always ending
 * with the local basalt Qwen4 fallback (which needs no free-tier quota), so a
 * rate-limited `opencode/deepseek-v4.1-flash-free` probe still gets a verdict.
 */
export function buildStallProbeChain(modelSpec) {
  const { freeModels } = resolveModelTiers(modelSpec || {}, { allowGoFallback: false });
  const chain = [...freeModels];
  if (!chain.includes(STALL_PROBE_FALLBACK_MODEL)) chain.push(STALL_PROBE_FALLBACK_MODEL);
  return chain;
}

function appendRollingTail(chunks, buf, maxBytes) {
  chunks.push(buf);
  let total = chunks.reduce((s, b) => s + b.length, 0);
  while (total > maxBytes && chunks.length > 1) {
    const removed = chunks.shift();
    total -= removed.length;
  }
  if (total > maxBytes && chunks.length === 1) {
    chunks[0] = chunks[0].subarray(chunks[0].length - maxBytes);
  }
}

export async function runSingleAttempt({
  config,
  model,
  prompt,
  stepDir,
  writableRepos = [],
  readOnlyRepos = [],
  readOnlyFiles = [],
  workspaceAccess = WORKSPACE_ACCESS.RO,
  rubricExtensionsFile = '',
  rubricWritable = false,
  logPath,
  title,
  hardTimeoutMs,
  onHeartbeat = () => {},
  enableStallInvestigation = true,
  signal = null,
}) {
  // 7528.5: a parent-aborted signal (e.g. stall-probe cancel on worker exit)
  // must never spawn a new attempt.
  if (signal?.aborted) {
    return {
      ok: false,
      exitCode: 143,
      timedOut: true,
      timeoutReason: 'aborted_by_parent',
      rateLimited: false,
      rateLimitMatch: null,
      durationMs: 0,
      model,
      logPath,
      outputTail: '',
    };
  }
  fs.mkdirSync(path.dirname(logPath), { recursive: true });
  fs.mkdirSync(stepDir, { recursive: true });

  const mode = validateSandboxMode(config.sandboxMode || SANDBOX_MODES.DOCKER);
  const baseInv = buildOpenCodeInvocation(config, model, prompt, { title });
  let cmd = baseInv.cmd;
  let args = baseInv.args;
  let containerName = '';
  let sandboxTag = 'host';
  let ephemeralSb = null;
  let spawnEnv = process.env;

  if (mode === SANDBOX_MODES.DOCKER) {
    const dockerOk = isDockerAvailable(config.dockerBin);
    const img = dockerOk
      ? selectDockerImage({ preferredImage: config.dockerImage, dockerBin: config.dockerBin })
      : '';
    if (!dockerOk || !img) {
      throw new Error(
        `Fail-closed sandbox error: sandboxMode=docker requires Docker and a cached image (dockerOk=${dockerOk}, image=${img || 'none'}). Pass --sandbox host --allow-unsafe-host explicitly to override.`
      );
    }
    installSignalCleanup(config.dockerBin);
    containerName = sanitizeContainerName('wp-verify', title);
    const wrapped = buildSandboxInvocation({
      image: img,
      containerName,
      innerCmd: baseInv.cmd,
      innerArgs: baseInv.args,
      stepDir,
      stateDir: config.stateDir,
      workspaceAccess,
      writableRepos,
      readOnlyRepos,
      readOnlyFiles,
      rubricExtensionsFile: rubricExtensionsFile || config.rubricExtensionsFile || '',
      rubricWritable,
      memoryLimit: config.dockerMemory || '4g',
      cpuLimit: config.dockerCpus || '2',
      hostHome: config.hostHome,
      dockerBin: config.dockerBin,
      // Per-model networking: explicit config wins; local basalt-* loopback
      // models may use host networking, ALL cloud models get isolated bridge.
      // Local basalt models NEVER receive opencode auth.json at all.
      networkMode: resolveNetworkModeForModel(config, model),
      includeOpencodeAuth: !String(model || '').startsWith('basalt-'),
    });
    cmd = wrapped.cmd;
    args = wrapped.args;
    ephemeralSb = wrapped.sandboxHome;
    sandboxTag = `docker:${img}:${workspaceAccess}(rw=${wrapped.writableRepos.length},ro=${wrapped.readOnlyRepos.length})`;
  } else {
    // Explicit host mode: refuse read-only/none unless allowUnsafeHost is explicitly acknowledged.
    if (workspaceAccess !== WORKSPACE_ACCESS.RW && !config.allowUnsafeHost) {
      throw new Error(
        `Fail-closed sandbox error: sandboxMode=host cannot enforce workspaceAccess=${workspaceAccess}. Use --sandbox docker or explicitly pass --allow-unsafe-host.`
      );
    }
    ephemeralSb = prepareSandboxHome(path.join(config.stateDir, '.sandbox-homes'), config.hostHome, {
      includeOpencodeAuth: !String(model || '').startsWith('basalt-'),
      forHostMode: true,
    });
    spawnEnv = {
      ...process.env,
      ...buildSanitizedWaypointEnv(ephemeralSb),
    };
  }

  const startedAt = Date.now();
  let lastOutputAt = startedAt;
  let lastProbeAt = startedAt;
  let lastProbeBytes = 0;
  let totalBytes = 0;
  let probeInFlight = false;
  let timedOut = false;
  let timeoutReason = '';
  let workerExited = false;
  let activeProbeCancel = null;

  // The step directory is bind-mounted rw into the worker, so a compromised
  // worker could replace the log with a symlink to a host path. O_NOFOLLOW
  // makes the host-side open fail instead of writing through the link.
  const logStream = fs.createWriteStream(logPath, {
    flags: fs.constants.O_WRONLY | fs.constants.O_APPEND | fs.constants.O_CREAT | fs.constants.O_NOFOLLOW,
  });
  logStream.on('error', () => {});
  logStream.write(
    `\n=== VERIFY WORKER START title=${title} model=${model} sandbox=${sandboxTag} stepDir=${stepDir} at ${new Date(startedAt).toISOString()} ===\n`
  );

  if (containerName) activeContainers.add(containerName);
  const child = spawn(cmd, args, {
    cwd: stepDir,
    env: spawnEnv,
    detached: true,
    stdio: ['ignore', 'pipe', 'pipe'],
  });

  const tailChunks = [];
  const stderrChunks = [];
  const MAX_TAIL_BYTES = 512 * 1024;
  const onStdout = (buf) => {
    lastOutputAt = Date.now();
    totalBytes += buf.length;
    logStream.write(buf);
    appendRollingTail(tailChunks, buf, MAX_TAIL_BYTES);
  };
  const onStderr = (buf) => {
    lastOutputAt = Date.now();
    totalBytes += buf.length;
    logStream.write(buf);
    appendRollingTail(tailChunks, buf, MAX_TAIL_BYTES);
    appendRollingTail(stderrChunks, buf, 64 * 1024);
  };
  child.stdout?.on('data', onStdout);
  child.stderr?.on('data', onStderr);

  const terminate = (reason) => {
    if (workerExited) return;
    timedOut = true;
    timeoutReason = reason;
    logStream.write(`\n=== WORKER KILLED (${reason}) ===\n`);
    if (containerName) {
      stopDockerContainerSafe(containerName, config.dockerBin);
      activeContainers.delete(containerName);
    }
    killPidSafe(child.pid);
  };

  // 7528.5: parent abort (e.g. activeProbeCancel on worker exit) actively
  // terminates the in-flight container/child instead of orphaning it.
  let onAbort = null;
  if (signal) {
    onAbort = () => terminate('aborted_by_parent');
    signal.addEventListener('abort', onAbort, { once: true });
    if (signal.aborted) terminate('aborted_by_parent');
  }
  const detachAbortListener = () => {
    if (signal && onAbort) {
      try {
        signal.removeEventListener('abort', onAbort);
      } catch {
        // Listener already removed/fired.
      }
      onAbort = null;
    }
  };

  const emitBeat = () =>
    onHeartbeat({
      pid: child.pid,
      containerName: containerName || undefined,
      model,
      title,
      logPath,
      startedAt: new Date(startedAt).toISOString(),
      lastOutputAt: new Date(lastOutputAt).toISOString(),
    });
  emitBeat();

  const interval = setInterval(() => {
    const now = Date.now();
    const elapsedMs = now - startedAt;
    const idleMs = now - lastOutputAt;
    emitBeat();

    if (elapsedMs > hardTimeoutMs) {
      terminate(`hard_timeout_${Math.round(hardTimeoutMs / 1000)}s`);
      return;
    }

    if (
      enableStallInvestigation &&
      !probeInFlight &&
      now - lastProbeAt >= config.timeouts.stallProbeIntervalMs &&
      (idleMs >= config.timeouts.stallProbeIdleMs || elapsedMs >= config.timeouts.longRunProbeMs)
    ) {
      probeInFlight = true;
      lastProbeAt = now;
      const logGrew = totalBytes > lastProbeBytes;
      lastProbeBytes = totalBytes;
      const health = inspectWorkerHealth({
        pid: child.pid,
        containerName,
        dockerBin: config.dockerBin,
      });
      const stage1 = evaluateDeterministicStallProbe({
        idleMs,
        elapsedMs,
        logGrew,
        cpuPercent: health.cpuPercent,
        probeIdleMs: config.timeouts.stallProbeIdleMs,
        forceLlmAfterMs: config.timeouts.forceLlmStallAfterMs,
      });
      logStream.write(
        `\n=== STALL PROBE stage1=${stage1.decision} reason=${stage1.reason} elapsed=${Math.round(elapsedMs / 60_000)}m idle=${Math.round(idleMs / 60_000)}m cpu=${health.cpuPercent.toFixed(1)}% ===\n`
      );
      if (stage1.decision !== 'investigate_llm') {
        probeInFlight = false;
        return;
      }
      // Walk the FULL stall-investigator chain: if the free-tier probe model
      // (e.g. opencode/deepseek-v4.1-flash-free) is rate-limited, fall through
      // the freeFallbacks to the local basalt Qwen4 probe instead of giving up.
      const invChain = buildStallProbeChain(config.models.stallInvestigator);
      if (invChain.length === 0) {
        probeInFlight = false;
        return;
      }
      const stallPrompt = buildStallInvestigationPrompt({
        title,
        modelLabel: model,
        elapsedMinutes: Math.round(elapsedMs / 60_000),
        idleMinutes: Math.round(idleMs / 60_000),
        cpuPercent: health.cpuPercent,
        procs: health.procs,
        logTail: readLogTail(logPath, 6000),
      });
      const probeController = new AbortController();
      const cancelProbe = () => {
        try {
          probeController.abort();
        } catch {
          // Already aborted.
        }
      };
      activeProbeCancel = cancelProbe;
      const tryProbeModel = (idx) => {
        if (workerExited || probeController.signal.aborted) return Promise.resolve();
        const invModel = invChain[idx];
        if (!invModel) return Promise.resolve();
        return runSingleAttempt({
          config,
          model: invModel,
          prompt: stallPrompt,
          stepDir: path.join(path.dirname(logPath), 'work', `${path.basename(logPath, '.log')}-stall-probe`),
          workspaceAccess: WORKSPACE_ACCESS.NONE,
          logPath: logPath.replace(/\.log$/, '.stall-probe.log'),
          title: `probe-${title}`,
          hardTimeoutMs: 2 * 60_000,
          enableStallInvestigation: false,
          // 7528.5: activeProbeCancel() on worker exit now actively kills
          // the in-flight probe container/child via this signal.
          signal: probeController.signal,
        })
          .then((probeRes) => {
            if (workerExited) return;
            if (probeRes.rateLimited && idx < invChain.length - 1) return tryProbeModel(idx + 1);
            const parsed = readOrExtractJsonObject('', probeRes.outputTail);
            const verdict = normalizeStallVerdict(parsed.ok ? parsed.value : null);
            logStream.write(
              `\n=== STALL PROBE stage2=${verdict.action} diagnosis=${JSON.stringify(verdict.diagnosis)} ===\n`
            );
            if (verdict.action === 'kill_and_retry' && !timedOut) {
              terminate(`stall_diagnosed:${verdict.diagnosis.slice(0, 120)}`);
            }
          })
          .catch(() => {
            if (workerExited) return;
            if (idx < invChain.length - 1) return tryProbeModel(idx + 1);
            // Fail open to continue.
          });
      };
      tryProbeModel(0)
        .catch(() => {
          if (workerExited) return;
          // Fail open to continue.
        })
        .finally(() => {
          probeInFlight = false;
          if (activeProbeCancel === cancelProbe) activeProbeCancel = null;
        });
    }
  }, 15_000);

  const exitCode = await new Promise((resolve) => {
    child.on('error', (err) => {
      workerExited = true;
      detachAbortListener();
      if (activeProbeCancel) activeProbeCancel();
      logStream.write(`\n=== WORKER SPAWN ERROR: ${err.message} ===\n`);
      resolve(127);
    });
    child.on('close', (code, signal) => {
      // Cancel any in-flight stall probe BEFORE the log stream is ended, so a
      // late probe verdict can never write to a closed stream or terminate()
      // an already-exited worker.
      workerExited = true;
      detachAbortListener();
      if (activeProbeCancel) activeProbeCancel();
      logStream.write(
        `\n=== WORKER EXIT code=${code} signal=${signal} duration=${Math.round((Date.now() - startedAt) / 1000)}s ===\n`
      );
      resolve(code ?? (signal ? 143 : 1));
    });
  });

  clearInterval(interval);
  detachAbortListener();
  await new Promise((resolve) => logStream.end(resolve));
  if (containerName) {
    stopDockerContainerSafe(containerName, config.dockerBin);
    activeContainers.delete(containerName);
  }
  killPidSafe(child.pid);
  cleanupSandboxHome(ephemeralSb);

  const outputTail = Buffer.concat(tailChunks).toString('utf8');
  const stderrTail = Buffer.concat(stderrChunks).toString('utf8');
  const limitCheck = detectRateOrQuotaLimit(stderrTail).limited
    ? detectRateOrQuotaLimit(stderrTail)
    : detectRateOrQuotaLimit(outputTail);

  return {
    ok: !timedOut && exitCode === 0,
    exitCode,
    timedOut,
    timeoutReason,
    // Timed-out attempts never count as confirmed quota exhaustion (even if
    // stdout/stderr mentioned HTTP 429 before timing out).
    rateLimited: !timedOut && limitCheck.limited,
    rateLimitMatch: timedOut ? null : limitCheck.match,
    durationMs: Date.now() - startedAt,
    model,
    logPath,
    outputTail,
  };
}

/**
 * Runs a fail-closed validated LLM stage with:
 *  - Stale output clearing before every attempt,
 *  - Strict exitCode === 0 check before accepting JSON output,
 *  - Output extraction BEFORE rate-limit classification so valid JSON about rate limits is never discarded,
 *  - Paid opencode-go/* fallback ONLY when ALL free models fail due to confirmed quota/rate-limit exhaustion,
 *  - Full sandbox option parity (workspaceAccess, writableRepos, rubricWritable) on recovery turns.
 */
export async function runValidatedStage({
  config,
  modelSpec,
  prompt,
  outputFile,
  validate,
  validateGrounding = null,
  stepDir,
  writableRepos = [],
  readOnlyRepos = [],
  readOnlyFiles = [],
  workspaceAccess = WORKSPACE_ACCESS.RO,
  rubricExtensionsFile = '',
  rubricWritable = false,
  logPath,
  title,
  onHeartbeat = () => {},
  attemptRunner = runSingleAttempt,
}) {
  const { freeModels, paidModels } = resolveModelTiers(modelSpec, {
    allowGoFallback: config.allowGoFallback,
  });
  if (freeModels.length === 0) {
    return { ok: false, error: 'No models configured in model chain', rateLimited: false, transient: false };
  }

  const runTier = async (models) => {
    let rateLimitedCount = 0;
    let lastError = '';
    let lastAttempt = null;
    let lastTransient = false;

    for (const model of models) {
      if (!clearStaleOutput(outputFile)) {
        // Never launch a worker (or validate any file) while a stale prior
        // result may remain on disk.
        lastError = `Refusing to run ${model}: could not remove stale output file ${outputFile}`;
        lastTransient = false;
        continue;
      }
      const attempt = await attemptRunner({
        config,
        model,
        prompt,
        stepDir,
        writableRepos,
        readOnlyRepos,
        readOnlyFiles,
        workspaceAccess,
        rubricExtensionsFile,
        rubricWritable,
        logPath,
        title,
        // Honor the hard backstop always: an explicitly shorter step timeout
        // wins, but hardTimeoutMs caps even an over-long step timeout.
        hardTimeoutMs: Math.min(
          config.timeouts.stepTimeoutMs ?? config.timeouts.hardTimeoutMs,
          config.timeouts.hardTimeoutMs ?? config.timeouts.stepTimeoutMs
        ),
        onHeartbeat,
      });
      lastAttempt = attempt;

      const checkExtracted = (att) => {
        if (!att.ok) {
          return {
            ok: false,
            error: att.timedOut
              ? `Worker timed out (${att.timeoutReason})`
              : `Worker exited with code ${att.exitCode}`,
            transient: true,
          };
        }
        const extracted = readOrExtractJsonObject(outputFile, att.outputTail);
        if (!extracted.ok) return { ok: false, error: extracted.error, transient: false };
        const checked = validate(extracted.value);
        if (!checked.ok) return { ok: false, error: checked.error, transient: false };
        if (typeof validateGrounding === 'function') {
          const grounded = validateGrounding(checked.value);
          if (!grounded.ok) return { ok: false, error: grounded.error, transient: false };
        }
        return { ok: true, value: checked.value, source: extracted.source };
      };

      const first = checkExtracted(attempt);
      if (first.ok) {
        return {
          ok: true,
          value: first.value,
          model,
          durationMs: attempt.durationMs,
          source: first.source,
          logPath,
        };
      }

      // Only treat as rate-limited AFTER failing to produce valid final JSON!
      // A worker that merely *discusses* a 429 and then timed out is NOT a
      // confirmed quota exhaustion — never count timeouts toward the paid fallback.
      if (attempt.rateLimited && !attempt.timedOut) {
        rateLimitedCount++;
        lastError = `Rate/quota limit on ${model}: ${attempt.rateLimitMatch}`;
        lastTransient = true;
        continue;
      }

      lastError = first.error;
      lastTransient = Boolean(first.transient);

      // One constrained JSON-only recovery turn (only if the worker exited cleanly with bad/missing JSON).
      if (attempt.ok && !attempt.timedOut) {
        if (!clearStaleOutput(outputFile)) {
          lastError = `Refusing recovery turn on ${model}: could not remove stale output file ${outputFile}`;
          lastTransient = false;
          continue;
        }
        const recoveryPrompt = [
          prompt,
          '',
          '---',
          buildJsonRecoveryPrompt(outputFile, lastError, {
            readOnly: workspaceAccess !== WORKSPACE_ACCESS.RW,
          }),
        ].join('\n');
        const recAttempt = await attemptRunner({
          config,
          model,
          prompt: recoveryPrompt,
          stepDir,
          writableRepos,
          readOnlyRepos,
          readOnlyFiles,
          workspaceAccess,
          rubricExtensionsFile,
          rubricWritable,
          logPath,
          title: `${title}-recover`,
          hardTimeoutMs: Math.min(
            config.timeouts.stepTimeoutMs ?? 5 * 60_000,
            config.timeouts.hardTimeoutMs ?? 5 * 60_000,
            5 * 60_000
          ),
          onHeartbeat,
          enableStallInvestigation: false,
        });
        lastAttempt = recAttempt;
        const rec = checkExtracted(recAttempt);
        if (rec.ok) {
          return {
            ok: true,
            value: rec.value,
            model,
            durationMs: attempt.durationMs + recAttempt.durationMs,
            source: rec.source,
            recovered: true,
            logPath,
          };
        }
        if (recAttempt.rateLimited && !recAttempt.timedOut) {
          rateLimitedCount++;
          lastError = `Rate/quota limit on ${model} recovery: ${recAttempt.rateLimitMatch}`;
          lastTransient = true;
          continue;
        }
        lastError = rec.error;
        lastTransient = Boolean(rec.transient);
      }
    }

    return {
      ok: false,
      error: lastError || 'Worker failed without valid JSON output',
      rateLimited: rateLimitedCount > 0 && rateLimitedCount === models.length,
      transient: lastTransient,
      model: lastAttempt?.model || models[0],
      durationMs: lastAttempt?.durationMs || 0,
      logPath,
    };
  };

  const freeRes = await runTier(freeModels);
  if (freeRes.ok) return freeRes;

  // Paid fallback is strictly gated on ALL free models failing with confirmed quota/rate-limit exhaustion.
  if (freeRes.rateLimited && paidModels.length > 0) {
    return runTier(paidModels);
  }
  return freeRes;
}
