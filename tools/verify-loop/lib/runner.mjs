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
  buildSandboxInvocation,
  isDockerAvailable,
  sanitizeContainerName,
  selectDockerImage,
  stopDockerContainerSafe,
} from './sandbox.mjs';
import {
  buildStallInvestigationPrompt,
  evaluateDeterministicStallProbe,
  inspectWorkerHealth,
  normalizeStallVerdict,
  readLogTail,
} from './stall-investigator.mjs';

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

export function buildOpenCodeInvocation(config, model, prompt, { title = 'triage' } = {}) {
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
 * Expands a model spec into the ordered list of allowed models respecting
 * allowGoFallback (paid opencode-go models are NEVER used unless explicitly enabled).
 */
export function resolveModelChain(modelSpec, { allowGoFallback = false } = {}) {
  const chain = [];
  if (modelSpec?.model) chain.push(modelSpec.model);
  for (const m of modelSpec?.freeFallbacks || []) {
    if (m && !chain.includes(m)) chain.push(m);
  }
  if (allowGoFallback) {
    for (const m of modelSpec?.paidFallbacks || []) {
      if (m && !chain.includes(m)) chain.push(m);
    }
  }
  return chain;
}

async function runSingleAttempt({
  config,
  model,
  prompt,
  stepDir,
  readOnlyRepos = [],
  workspaceAccess = WORKSPACE_ACCESS.RO,
  rubricExtensionsFile = '',
  rubricWritable = false,
  logPath,
  title,
  hardTimeoutMs,
  onHeartbeat = () => {},
  enableStallInvestigation = true,
}) {
  fs.mkdirSync(path.dirname(logPath), { recursive: true });
  fs.mkdirSync(stepDir, { recursive: true });

  const baseInv = buildOpenCodeInvocation(config, model, prompt, { title });
  let cmd = baseInv.cmd;
  let args = baseInv.args;
  let containerName = '';
  let sandboxTag = 'host';

  const mode = config.sandboxMode || SANDBOX_MODES.AUTO;
  const wantDocker = mode === SANDBOX_MODES.DOCKER || mode === SANDBOX_MODES.AUTO;
  if (wantDocker) {
    const dockerOk = isDockerAvailable(config.dockerBin);
    const img = dockerOk
      ? selectDockerImage({ preferredImage: config.dockerImage, dockerBin: config.dockerBin })
      : '';
    if (dockerOk && img) {
      containerName = sanitizeContainerName('wp-verify', title);
      const wrapped = buildSandboxInvocation({
        image: img,
        containerName,
        innerCmd: baseInv.cmd,
        innerArgs: baseInv.args,
        stepDir,
        stateDir: config.stateDir,
        workspaceAccess,
        readOnlyRepos,
        rubricExtensionsFile: rubricExtensionsFile || config.rubricExtensionsFile || '',
        rubricWritable,
        hostHome: config.hostHome,
        dockerBin: config.dockerBin,
      });
      cmd = wrapped.cmd;
      args = wrapped.args;
      sandboxTag = `docker:${img}:${workspaceAccess}(${wrapped.mountedRepos.length})`;
    } else if (mode === SANDBOX_MODES.DOCKER) {
      throw new Error('sandboxMode=docker requested, but Docker or a cached image is unavailable.');
    }
  }

  const startedAt = Date.now();
  let lastOutputAt = startedAt;
  let lastProbeAt = startedAt;
  let lastProbeBytes = 0;
  let totalBytes = 0;
  let probeInFlight = false;
  let timedOut = false;
  let timeoutReason = '';

  const logStream = fs.createWriteStream(logPath, { flags: 'a' });
  logStream.write(
    `\n=== VERIFY WORKER START title=${title} model=${model} sandbox=${sandboxTag} stepDir=${stepDir} at ${new Date(startedAt).toISOString()} ===\n`
  );

  const child = spawn(cmd, args, {
    cwd: stepDir,
    env: containerName
      ? process.env
      : {
          ...process.env,
          WP_TOKEN: '',
          WAYPOINT_TOKEN: '',
        },
    detached: true,
    stdio: ['ignore', 'pipe', 'pipe'],
  });

  const chunks = [];
  let capturedBytes = 0;
  const MAX_CAPTURE_BYTES = 512 * 1024;
  const onChunk = (buf) => {
    lastOutputAt = Date.now();
    totalBytes += buf.length;
    logStream.write(buf);
    if (capturedBytes < MAX_CAPTURE_BYTES) {
      chunks.push(buf);
      capturedBytes += buf.length;
    }
  };
  child.stdout?.on('data', onChunk);
  child.stderr?.on('data', onChunk);

  const terminate = (reason) => {
    timedOut = true;
    timeoutReason = reason;
    logStream.write(`\n=== WORKER KILLED (${reason}) ===\n`);
    if (containerName) stopDockerContainerSafe(containerName, config.dockerBin);
    killPidSafe(child.pid);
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
      const invChain = resolveModelChain(config.models.stallInvestigator, { allowGoFallback: false });
      const invModel = invChain[0];
      if (!invModel) {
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
      runSingleAttempt({
        config,
        model: invModel,
        prompt: stallPrompt,
        stepDir: path.join(stepDir, 'stall-probe'),
        readOnlyRepos: [],
        logPath: logPath.replace(/\.log$/, '.stall-probe.log'),
        title: `probe-${title}`,
        hardTimeoutMs: 2 * 60_000,
        enableStallInvestigation: false,
      })
        .then((probeRes) => {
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
          // Fail open to continue.
        })
        .finally(() => {
          probeInFlight = false;
        });
    }
  }, 15_000);

  const exitCode = await new Promise((resolve) => {
    child.on('error', (err) => {
      logStream.write(`\n=== WORKER SPAWN ERROR: ${err.message} ===\n`);
      resolve(127);
    });
    child.on('close', (code, signal) => {
      logStream.write(
        `\n=== WORKER EXIT code=${code} signal=${signal} duration=${Math.round((Date.now() - startedAt) / 1000)}s ===\n`
      );
      resolve(code ?? (signal ? 143 : 1));
    });
  });

  clearInterval(interval);
  await new Promise((resolve) => logStream.end(resolve));
  if (containerName) stopDockerContainerSafe(containerName, config.dockerBin);
  killPidSafe(child.pid);

  const outputTail = Buffer.concat(chunks).toString('utf8');
  const limitCheck = detectRateOrQuotaLimit(outputTail);

  return {
    ok: !timedOut && exitCode === 0,
    exitCode,
    timedOut,
    timeoutReason,
    rateLimited: limitCheck.limited,
    rateLimitMatch: limitCheck.match,
    durationMs: Date.now() - startedAt,
    model,
    logPath,
    outputTail,
  };
}

/**
 * Runs a fail-closed validated read-only triage stage with:
 *  - Stale output clearing before every attempt,
 *  - Model fallback across free/allowed models on rate limits,
 *  - One constrained JSON recovery turn if output fails validation,
 *  - Clean `rateLimited: true` return when all free models are throttled.
 */
export async function runValidatedStage({
  config,
  modelSpec,
  prompt,
  outputFile,
  validate,
  stepDir,
  readOnlyRepos = [],
  workspaceAccess = WORKSPACE_ACCESS.RO,
  rubricExtensionsFile = '',
  rubricWritable = false,
  logPath,
  title,
  onHeartbeat = () => {},
}) {
  const chain = resolveModelChain(modelSpec, { allowGoFallback: config.allowGoFallback });
  if (chain.length === 0) {
    return { ok: false, error: 'No models configured in model chain', rateLimited: false };
  }

  let sawRateLimit = false;
  let lastError = '';
  let lastAttempt = null;

  for (const model of chain) {
    clearStaleOutput(outputFile);
    const attempt = await runSingleAttempt({
      config,
      model,
      prompt,
      stepDir,
      readOnlyRepos,
      workspaceAccess,
      rubricExtensionsFile,
      rubricWritable,
      logPath,
      title,
      hardTimeoutMs: config.timeouts.stepTimeoutMs,
      onHeartbeat,
    });
    lastAttempt = attempt;

    if (attempt.rateLimited) {
      sawRateLimit = true;
      lastError = `Rate/quota limit on ${model}: ${attempt.rateLimitMatch}`;
      continue;
    }

    const extracted = readOrExtractJsonObject(outputFile, attempt.outputTail);
    if (extracted.ok) {
      const checked = validate(extracted.value);
      if (checked.ok) {
        return {
          ok: true,
          value: checked.value,
          model,
          durationMs: attempt.durationMs,
          source: extracted.source,
          logPath,
        };
      }
      lastError = checked.error;
    } else {
      lastError = extracted.error;
    }

    // One constrained JSON-only recovery turn on the same model.
    if (!attempt.timedOut) {
      clearStaleOutput(outputFile);
      const recoveryPrompt = [
        prompt,
        '',
        '---',
        buildJsonRecoveryPrompt(outputFile, lastError),
      ].join('\n');
      const recAttempt = await runSingleAttempt({
        config,
        model,
        prompt: recoveryPrompt,
        stepDir,
        readOnlyRepos,
        logPath,
        title: `${title}-recover`,
        hardTimeoutMs: Math.min(config.timeouts.stepTimeoutMs, 5 * 60_000),
        onHeartbeat,
        enableStallInvestigation: false,
      });
      lastAttempt = recAttempt;
      if (recAttempt.rateLimited) {
        sawRateLimit = true;
        lastError = `Rate/quota limit on ${model} recovery: ${recAttempt.rateLimitMatch}`;
        continue;
      }
      const recExtracted = readOrExtractJsonObject(outputFile, recAttempt.outputTail);
      if (recExtracted.ok) {
        const recChecked = validate(recExtracted.value);
        if (recChecked.ok) {
          return {
            ok: true,
            value: recChecked.value,
            model,
            durationMs: attempt.durationMs + recAttempt.durationMs,
            source: recExtracted.source,
            recovered: true,
            logPath,
          };
        }
        lastError = recChecked.error;
      } else {
        lastError = recExtracted.error;
      }
    }
  }

  return {
    ok: false,
    error: lastError || 'Worker failed without valid JSON output',
    rateLimited: sawRateLimit,
    model: lastAttempt?.model || chain[0],
    durationMs: lastAttempt?.durationMs || 0,
    logPath,
  };
}
