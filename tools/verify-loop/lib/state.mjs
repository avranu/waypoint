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
  const reclaimFile = `${file}.reclaim`;
  const holdsLock = (pid, startedAt) =>
    new Error(
      `Another verify-loop process (pid=${pid}, started=${startedAt}) holds lock ${file}`
    );
  const freshEmptyLock = (ageMs) =>
    new Error(
      `Another verify-loop process holds lock ${file} (unknown holder pid (inspected by pid=${process.pid}), fresh/empty lock startup race, age=${Math.round(ageMs)}ms)`
    );

  const inspectLockFile = (targetFile) => {
    let raw;
    let stat;
    try {
      raw = fs.readFileSync(targetFile, 'utf8');
      stat = fs.statSync(targetFile);
    } catch {
      return null; // vanished mid-inspection
    }
    let pid = null;
    let startedAt = null;
    let corrupt = false;
    try {
      const existing = JSON.parse(raw);
      pid = Number(existing?.pid);
      startedAt = existing?.startedAt || null;
      if (!Number.isInteger(pid) || pid <= 1) corrupt = true;
    } catch {
      corrupt = true;
    }
    return { pid, startedAt, corrupt, stat };
  };
  const inspectIncumbent = () => inspectLockFile(file);

  // Atomically publish a lock file pre-populated with `{ pid, startedAt }`
  // via write-temp + POSIX `link(2)` so peers never observe an empty file.
  // Falls back to `openSync('wx')` + write if the filesystem rejects hardlinks.
  const createExclusiveLockWithPid = (targetFile) => {
    const payload = JSON.stringify({ pid: process.pid, startedAt: new Date().toISOString() }) + '\n';
    const tmpFile = `${targetFile}.tmp.${process.pid}.${Date.now()}.${Math.random().toString(36).slice(2, 8)}`;
    try {
      fs.writeFileSync(tmpFile, payload, { flag: 'wx', encoding: 'utf8' });
      try {
        fs.linkSync(tmpFile, targetFile);
        return true;
      } catch (err) {
        if (err.code === 'EEXIST') return false;
        if (err.code !== 'EPERM' && err.code !== 'ENOTSUP' && err.code !== 'EXDEV' && err.code !== 'EOPNOTSUPP') {
          throw err;
        }
      } finally {
        try {
          fs.unlinkSync(tmpFile);
        } catch {
          // Best-effort temp cleanup.
        }
      }
    } catch (err) {
      if (err.code !== 'EPERM' && err.code !== 'ENOTSUP' && err.code !== 'EXDEV' && err.code !== 'EOPNOTSUPP') {
        try {
          fs.unlinkSync(tmpFile);
        } catch {
          // Ignore.
        }
        throw err;
      }
    }
    let fd;
    try {
      fd = fs.openSync(targetFile, 'wx');
    } catch (err) {
      if (err.code === 'EEXIST') return false;
      throw err;
    }
    try {
      fs.writeSync(fd, payload);
    } finally {
      fs.closeSync(fd);
    }
    return true;
  };

  // Liveness: 'live' | 'dead' (ESRCH). EPERM counts as live (other UID).
  const liveness = (pid) => {
    try {
      process.kill(pid, 0);
      return 'live';
    } catch (kerr) {
      if (kerr.code === 'EPERM') return 'live';
      if (kerr.code === 'ESRCH') return 'dead';
      throw kerr;
    }
  };

  // A failed reclaim usually means another live reclaimer holds serialization
  // right now. Wait briefly (bounded) for it to finish and retry, so transient
  // two-launcher contention doesn't surface as "could not acquire after 3
  // attempts". Returns true when the dead lock was removed (caller retries
  // the exclusive create), false when contention persists.
  const blockingWait = new Int32Array(new SharedArrayBuffer(4));
  const reclaimWithWait = () => {
    for (let i = 0; i < 40; i++) {
      if (reclaimStaleLock()) return true;
      Atomics.wait(blockingWait, 0, 0, 50); // up to ~2s total
    }
    return reclaimStaleLock();
  };

  /**
   * Serialized stale-lock reclaim: only the process that atomically creates
   * `${file}.reclaim` (pre-populated with `{ pid, startedAt }`) may unlink
   * the incumbent lock — and only after re-verifying it is STILL dead/stale
   * under the reclaim lock. A live reclaimer's guard is NEVER expired by age
   * alone: `${file}.reclaim` is only cleaned up when its recorded PID is dead
   * (`ESRCH`) or when a corrupt/unparseable leftover is >10s old. Returns true
   * when the lock file was removed (caller retries exclusive create), false
   * when another live reclaimer holds the reclaim lock.
   */
  const reclaimStaleLock = () => {
    let acquiredReclaim = false;
    for (let rAttempt = 0; rAttempt < 3 && !acquiredReclaim; rAttempt++) {
      if (createExclusiveLockWithPid(reclaimFile)) {
        acquiredReclaim = true;
        break;
      }
      const rInc = inspectLockFile(reclaimFile);
      if (!rInc) continue; // reclaim holder finished between attempts; retry
      if (!rInc.corrupt && rInc.pid) {
        // NEVER revoke a live reclaimer's guard based on file age.
        if (liveness(rInc.pid) === 'live') return false;
        try {
          fs.unlinkSync(reclaimFile); // ESRCH: reclaimer process died
        } catch {
          // Another process cleaned it first.
        }
        continue;
      }
      // Corrupt/empty reclaim file: only reclaim after 10s so a fresh write
      // race is never revoked.
      const ageMs = rInc.stat ? Date.now() - rInc.stat.mtimeMs : 0;
      if (ageMs > 10_000) {
        try {
          fs.unlinkSync(reclaimFile);
        } catch {
          // Another process cleaned it first.
        }
        continue;
      }
      return false;
    }
    if (!acquiredReclaim) return false;
    try {
      const inc = inspectIncumbent();
      if (!inc) return true; // vanished; caller retries exclusive create
      if (!inc.corrupt && inc.pid) {
        if (liveness(inc.pid) === 'live') throw holdsLock(inc.pid, inc.startedAt);
        try {
          fs.unlinkSync(file); // ESRCH: confirmed dead, still dead under reclaim lock
        } catch {
          // Vanished between inspect and unlink; caller retries exclusive create.
        }
        return true;
      }
      // Empty/unparseable lock: a fresh file is a startup write race — NEVER
      // delete it. Only a corrupt lock older than 5s may be reclaimed.
      const ageMs = inc.stat ? Date.now() - inc.stat.mtimeMs : Infinity;
      if (ageMs < 5000) throw freshEmptyLock(ageMs);
      try {
        fs.unlinkSync(file);
      } catch {
        // Vanished between inspect and unlink; caller retries exclusive create.
      }
      return true;
    } finally {
      try {
        const cur = inspectLockFile(reclaimFile);
        if (cur && cur.pid === process.pid) fs.unlinkSync(reclaimFile);
      } catch {
        // Best-effort reclaim unlock.
      }
    }
  };

  // Try exclusive creation FIRST (up to 3 attempts). Only on EEXIST do we
  // inspect the incumbent; reclaims are serialized via `${file}.reclaim`.
  for (let attempt = 0; attempt < 3; attempt++) {
    if (!createExclusiveLockWithPid(file)) {
      const inc = inspectIncumbent();
      if (!inc) continue; // incumbent vanished mid-inspection; retry
      if (!inc.corrupt && inc.pid) {
        if (liveness(inc.pid) === 'live') throw holdsLock(inc.pid, inc.startedAt);
        // Dead PID: reclaim under the sibling reclaim lock, then retry.
        if (!reclaimWithWait()) {
          throw new Error(
            `Another verify-loop process is reclaiming stale lock ${file} right now (pid=${process.pid}); retry shortly`
          );
        }
        continue;
      }
      const ageMs = inc.stat ? Date.now() - inc.stat.mtimeMs : Infinity;
      if (ageMs < 5000) throw freshEmptyLock(ageMs);
      if (!reclaimWithWait()) {
        throw new Error(
          `Another verify-loop process is reclaiming stale lock ${file} right now (pid=${process.pid}); retry shortly`
        );
      }
      continue;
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
  throw new Error(
    `Another verify-loop process holds lock ${file} (could not acquire after 3 attempts)`
  );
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

/**
 * Compact persisted form of a listed item: metadata only, NEVER the (up to
 * 12KB) body. Live full items stay in an in-memory map in runVerifyLoop and
 * are passed to collectEvidence from there; state.json stays small.
 */
export function compactListedItem(item) {
  return {
    id: item?.id,
    key: item?.key || '',
    project: item?.project || '',
    kind: item?.kind || '',
    title: item?.title || '',
    url: item?.url || '',
    createdAt: item?.createdAt || '',
    updatedAt: item?.updatedAt || '',
  };
}

/**
 * Single shared "start a new round" reset: archives the prior round into
 * attempts, then clears all per-round working state. Used by upsertItems
 * (source changed / reappeared after external close) and by the
 * orchestrator's outerPass requeue so the two paths can never drift.
 */
export function resetItemForNewRound(rec, { reason = '', resetStage0 = false } = {}) {
  if (!rec) return rec;
  if (!Array.isArray(rec.attempts)) rec.attempts = [];
  if (!Number.isInteger(rec.round)) rec.round = 1;
  rec.attempts.push({
    round: rec.round,
    reason: reason || 'reset_for_new_round',
    prevBucket: rec.bucket || null,
    stages: rec.stages || {},
    meta: rec.meta || {},
    at: new Date().toISOString(),
  });
  rec.round += 1;
  rec.stages = {};
  rec.meta = {};
  rec.stageRetries = {};
  rec.retryCount = 0;
  rec.finalReason = '';
  rec.applyError = '';
  // 7580.2: a new round starts with no remote side effect recorded, so a
  // reopened/reappearing item that re-triages can be freshly applied.
  rec.appliedAt = null;
  if (resetStage0) rec.stage0 = null;
  rec.bucket = CORE_BUCKETS.PENDING;
  rec.updatedAt = new Date().toISOString();
  return rec;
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
        raw: compactListedItem(item),
        bucket: CORE_BUCKETS.PENDING,
        round: 1,
        retryCount: 0,
        stageRetries: {},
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
      existing.id = item.id ?? existing.id;
      existing.project = item.project || existing.project || '';
      existing.kind = item.kind || existing.kind || '';
      existing.createdAt = item.createdAt || existing.createdAt || '';
      existing.title = item.title || existing.title;
      existing.url = item.url || existing.url;
      existing.raw = compactListedItem(item);
      if (!existing.stages) existing.stages = {};
      if (!existing.meta) existing.meta = {};
      if (!Array.isArray(existing.attempts)) existing.attempts = [];
      if (!existing.stageRetries || typeof existing.stageRetries !== 'object') existing.stageRetries = {};
      if (!Number.isInteger(existing.round)) existing.round = 1;

      const prevVersion = existing.sourceVersion || '';
      if (existing.bucket === externalCloseBucket) {
        // Reappeared in the live list after an external close (even with an
        // unchanged or empty sourceVersion): it must triage again from PENDING.
        resetItemForNewRound(existing, {
          reason: 'reappeared_after_external_close',
          resetStage0: true,
        });
        existing.sourceVersion = sourceVersion || prevVersion || '';
      } else if (sourceVersion && prevVersion && sourceVersion !== prevVersion && existing.bucket !== terminalAppliedBucket) {
        // Upstream item changed (edited / re-opened): invalidate stale Stage 0 & stages so it re-triages!
        resetItemForNewRound(existing, {
          reason: `source_changed:${prevVersion}->${sourceVersion}`,
          resetStage0: true,
        });
        existing.sourceVersion = sourceVersion;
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
  const stage0RuleHits = {};
  for (const key of state.order) {
    const rid = state.items[key]?.stage0?.ruleId || state.items[key]?.stage0?.rule_id || null;
    if (rid) stage0RuleHits[rid] = (stage0RuleHits[rid] || 0) + 1;
  }
  return {
    adapter: state.adapter,
    status: state.status,
    outerPass: state.outerPass || 0,
    total,
    done: total - remaining,
    counts,
    stage0RuleHits,
    updatedAt: state.updatedAt,
    heartbeat: state.heartbeat,
  };
}
