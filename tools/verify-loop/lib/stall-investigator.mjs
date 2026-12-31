import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import { inspectDockerContainer } from './sandbox.mjs';

export function evaluateDeterministicStallProbe({
  idleMs,
  elapsedMs,
  logGrew,
  cpuPercent,
  probeIdleMs = 10 * 60_000,
  forceLlmAfterMs = 45 * 60_000,
}) {
  if (elapsedMs >= forceLlmAfterMs) {
    return { decision: 'investigate_llm', reason: `long_running_${Math.round(elapsedMs / 60_000)}m` };
  }
  if (logGrew) {
    return { decision: 'continue', reason: 'log_growing' };
  }
  if (cpuPercent >= 5) {
    return { decision: 'continue', reason: `cpu_active_${cpuPercent.toFixed(1)}pct` };
  }
  if (idleMs >= probeIdleMs) {
    return { decision: 'investigate_llm', reason: `quiet_${Math.round(idleMs / 60_000)}m_low_cpu` };
  }
  return { decision: 'continue', reason: 'within_normal_bounds' };
}

export function normalizeStallVerdict(parsed) {
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
    return {
      action: 'continue',
      diagnosis: 'Stall investigator returned unparseable output; failing open to continue',
    };
  }
  const raw = String(parsed.action || '').trim().toLowerCase();
  const action = raw === 'kill_and_retry' ? 'kill_and_retry' : 'continue';
  return {
    action,
    diagnosis: String(parsed.diagnosis || parsed.reason || action),
  };
}

export function inspectHostProcessTree(pid) {
  if (!pid || !Number.isInteger(pid) || pid <= 1) {
    return { procs: '', cpuPercent: 0 };
  }
  try {
    const out = execFileSync('ps', ['-eo', 'pid,ppid,pcpu,etime,args', '--no-headers'], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'ignore'],
      timeout: 5000,
    });
    const rows = out
      .split('\n')
      .map((l) => l.trim())
      .filter(Boolean)
      .map((line) => {
        const m = line.match(/^(\d+)\s+(\d+)\s+([\d.]+)\s+(\S+)\s+(.*)$/);
        if (!m) return null;
        return {
          pid: Number.parseInt(m[1], 10),
          ppid: Number.parseInt(m[2], 10),
          pcpu: Number.parseFloat(m[3]) || 0,
          etime: m[4],
          args: m[5],
        };
      })
      .filter(Boolean);

    const family = new Set([pid]);
    let changed = true;
    while (changed) {
      changed = false;
      for (const r of rows) {
        if (family.has(r.ppid) && !family.has(r.pid)) {
          family.add(r.pid);
          changed = true;
        }
      }
    }
    const matched = rows.filter((r) => family.has(r.pid));
    const cpuPercent = matched.reduce((acc, r) => acc + r.pcpu, 0);
    const procs = matched.map((r) => `${r.pid} ${r.ppid} ${r.pcpu}% ${r.etime} ${r.args}`).join('\n');
    return { procs, cpuPercent };
  } catch {
    return { procs: '', cpuPercent: 0 };
  }
}

export function inspectWorkerHealth({ pid, containerName, dockerBin = 'docker' }) {
  if (containerName) return inspectDockerContainer(containerName, dockerBin);
  return inspectHostProcessTree(pid);
}

export function readLogTail(logPath, maxBytes = 6000) {
  try {
    const stat = fs.statSync(logPath);
    const start = Math.max(0, stat.size - maxBytes);
    const fd = fs.openSync(logPath, 'r');
    const buf = Buffer.alloc(stat.size - start);
    fs.readSync(fd, buf, 0, buf.length, start);
    fs.closeSync(fd);
    return buf.toString('utf8');
  } catch {
    return '';
  }
}

export function buildStallInvestigationPrompt({ title, modelLabel, elapsedMinutes, idleMinutes, cpuPercent, procs, logTail }) {
  return [
    `A read-only triage worker "${title}" (${modelLabel}) has been running for ${elapsedMinutes}m (idle ${idleMinutes}m, cpu ${cpuPercent.toFixed(1)}%).`,
    'Inspect the process list and log tail below and decide whether it is genuinely wedged ("kill_and_retry") or still making valid slow progress ("continue").',
    'Reply ONLY with a JSON object: {"action": "continue" | "kill_and_retry", "diagnosis": "<short reason>"}',
    '',
    '## Processes',
    procs || '(none)',
    '',
    '## Log tail',
    logTail || '(empty)',
  ].join('\n');
}
