import fs from 'node:fs';
import path from 'node:path';

export const STATE_SCHEMA_VERSION = 2;

export const CORE_BUCKETS = Object.freeze({
  PENDING: 'pending',
  DEFERRED: 'deferred',
  CLOSED_EXTERNAL: 'closed_external',
});

export function stateFilePath(stateDir) {
  return path.join(stateDir, 'state.json');
}

export function heartbeatFilePath(stateDir) {
  return path.join(stateDir, 'heartbeat.json');
}

export function lockFilePath(stateDir) {
  return path.join(stateDir, 'state.lock');
}

export function acquireStateLock(stateDir) {
  fs.mkdirSync(stateDir, { recursive: true });
  const file = lockFilePath(stateDir);
  if (fs.existsSync(file)) {
    try {
      const existing = JSON.parse(fs.readFileSync(file, 'utf8'));
      const pid = Number(existing?.pid);
      if (Number.isInteger(pid) && pid > 1) {
        try {
          process.kill(pid, 0);
          throw new Error(
            `Another verify-loop process (pid=${pid}, started=${existing.startedAt}) holds lock ${file}`
          );
        } catch (err) {
          if (err.code !== 'ESRCH') throw err;
          // Stale lock from dead process — reclaim it.
        }
      }
    } catch (err) {
      if (err.message.includes('holds lock')) throw err;
    }
    try {
      fs.unlinkSync(file);
    } catch {
      // Ignore race.
    }
  }
  const fd = fs.openSync(file, 'wx');
  try {
    fs.writeSync(
      fd,
      JSON.stringify({ pid: process.pid, startedAt: new Date().toISOString() }) + '\n'
    );
  } finally {
    fs.closeSync(fd);
  }
  return () => {
    try {
      if (fs.existsSync(file)) {
        const cur = JSON.parse(fs.readFileSync(file, 'utf8'));
        if (cur?.pid === process.pid) fs.unlinkSync(file);
      }
    } catch {
      // Best-effort unlock.
    }
  };
}

export function createInitialState(adapterName) {
  return {
    version: STATE_SCHEMA_VERSION,
    adapter: adapterName,
    status: 'idle', // idle | running | completed | paused_rate_limit | error
    outerPass: 0,
    startedAt: null,
    updatedAt: new Date().toISOString(),
    completedAt: null,
    heartbeat: null,
    items: {},
    order: [],
  };
}

export function loadState(stateDir, adapterName) {
  const file = stateFilePath(stateDir);
  if (!fs.existsSync(file)) return createInitialState(adapterName);
  let parsed;
  try {
    parsed = JSON.parse(fs.readFileSync(file, 'utf8'));
  } catch (err) {
    throw new Error(`Corrupt state file ${file}: ${err.message}`);
  }
  if (!parsed || typeof parsed !== 'object' || !parsed.items || !Array.isArray(parsed.order)) {
    throw new Error(`Invalid state schema in ${file}`);
  }
  // Forward-migrate v1 records cleanly without discarding completed work.
  if (!parsed.version || parsed.version < STATE_SCHEMA_VERSION) {
    for (const rec of Object.values(parsed.items)) {
      if (!rec.stages) {
        rec.stages = {};
        if (rec.stage1) rec.stages.stage1 = rec.stage1;
        if (rec.stage2) rec.stages.stage2 = rec.stage2;
        if (rec.stage3) rec.stages.stage3 = rec.stage3;
      }
      if (!rec.meta) {
        rec.meta = {};
        if (rec.dismissMessage) rec.meta.dismissMessage = rec.dismissMessage;
        if (rec.rewriteNotes) rec.meta.rewriteNotes = rec.rewriteNotes;
        if (rec.suggestedAgentAction) rec.meta.suggestedAgentAction = rec.suggestedAgentAction;
      }
      if (!Array.isArray(rec.attempts)) rec.attempts = [];
      if (!Number.isInteger(rec.round)) rec.round = 1;
    }
    parsed.version = STATE_SCHEMA_VERSION;
  }
  return parsed;
}

export function saveStateAtomic(stateDir, state) {
  fs.mkdirSync(stateDir, { recursive: true });
  state.updatedAt = new Date().toISOString();
  const file = stateFilePath(stateDir);
  const tmp = `${file}.tmp.${process.pid}.${Date.now()}`;
  fs.writeFileSync(tmp, JSON.stringify(state, null, 2) + '\n', 'utf8');
  fs.renameSync(tmp, file);
}

export function saveHeartbeatAtomic(stateDir, heartbeat) {
  fs.mkdirSync(stateDir, { recursive: true });
  const file = heartbeatFilePath(stateDir);
  const tmp = `${file}.tmp.${process.pid}.${Date.now()}`;
  fs.writeFileSync(tmp, JSON.stringify(heartbeat, null, 2) + '\n', 'utf8');
  fs.renameSync(tmp, file);
}

export function loadHeartbeat(stateDir) {
  const file = heartbeatFilePath(stateDir);
  if (!fs.existsSync(file)) return null;
  try {
    return JSON.parse(fs.readFileSync(file, 'utf8'));
  } catch {
    return null;
  }
}

export function upsertItems(
  state,
  listedItems,
  {
    externalCloseBucket = CORE_BUCKETS.CLOSED_EXTERNAL,
    terminalAppliedBucket = '',
    getSourceVersion = (it) => String(it.updatedAt || ''),
  } = {}
) {
  const liveKeys = new Set();
  for (const item of listedItems) {
    liveKeys.add(item.key);
    const sourceVersion = getSourceVersion(item);
    const existing = state.items[item.key];
    if (!existing) {
      state.items[item.key] = {
        id: item.id,
        key: item.key,
        project: item.project || '',
        kind: item.kind || '',
        title: item.title || '',
        url: item.url || '',
        createdAt: item.createdAt || '',
        sourceVersion,
        raw: item,
        bucket: CORE_BUCKETS.PENDING,
        round: 1,
        retryCount: 0,
        stage0: null,
        stages: {},
        attempts: [],
        meta: {},
        finalReason: '',
        appliedAt: null,
        applyError: '',
        updatedAt: new Date().toISOString(),
      };
      state.order.push(item.key);
    } else {
      existing.title = item.title || existing.title;
      existing.url = item.url || existing.url;
      existing.raw = item;
      if (!existing.stages) existing.stages = {};
      if (!existing.meta) existing.meta = {};
      if (!Array.isArray(existing.attempts)) existing.attempts = [];
      if (!Number.isInteger(existing.round)) existing.round = 1;

      // If the upstream item changed (e.g. edited or re-opened), invalidate stale Stage 0 & stages so it re-triages!
      const prevVersion = existing.sourceVersion || '';
      if (sourceVersion && prevVersion && sourceVersion !== prevVersion && existing.bucket !== terminalAppliedBucket) {
        existing.attempts.push({
          round: existing.round,
          reason: `source_changed:${prevVersion}->${sourceVersion}`,
          prevBucket: existing.bucket,
          stages: existing.stages,
          at: new Date().toISOString(),
        });
        existing.round += 1;
        existing.sourceVersion = sourceVersion;
        existing.bucket = CORE_BUCKETS.PENDING;
        existing.stage0 = null;
        existing.stages = {};
        existing.finalReason = '';
        existing.applyError = '';
        existing.updatedAt = new Date().toISOString();
      } else if (sourceVersion && !prevVersion) {
        existing.sourceVersion = sourceVersion;
      }
    }
  }

  // Reconcile vanished items across ALL non-applied buckets (not only pending).
  for (const key of state.order) {
    const rec = state.items[key];
    if (!rec || liveKeys.has(key)) continue;
    if (rec.bucket === externalCloseBucket || (terminalAppliedBucket && rec.bucket === terminalAppliedBucket)) {
      continue;
    }
    rec.bucket = externalCloseBucket;
    rec.finalReason = 'No longer present in live source (closed or snoozed externally)';
    rec.updatedAt = new Date().toISOString();
  }
  return state;
}

export function summarizeState(
  state,
  { knownBuckets = [], inProgressBuckets = [CORE_BUCKETS.PENDING, CORE_BUCKETS.DEFERRED] } = {}
) {
  const counts = {};
  for (const b of [CORE_BUCKETS.PENDING, ...knownBuckets]) {
    if (b) counts[b] = 0;
  }
  for (const key of state.order) {
    const item = state.items[key];
    if (!item) continue;
    counts[item.bucket] = (counts[item.bucket] || 0) + 1;
  }
  const inProgSet = new Set(inProgressBuckets);
  let remaining = 0;
  for (const [bucket, count] of Object.entries(counts)) {
    if (inProgSet.has(bucket)) remaining += count;
  }
  const total = state.order.length;
  return {
    adapter: state.adapter,
    status: state.status,
    outerPass: state.outerPass || 0,
    total,
    done: total - remaining,
    counts,
    updatedAt: state.updatedAt,
    heartbeat: state.heartbeat,
  };
}
