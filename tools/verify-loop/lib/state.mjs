import fs from 'node:fs';
import path from 'node:path';

export const CORE_BUCKETS = Object.freeze({
  PENDING: 'pending',
  DEFERRED: 'deferred',
  CLOSED_EXTERNAL: 'closed_external',
});

export function stateFilePath(stateDir) {
  return path.join(stateDir, 'state.json');
}

export function createInitialState(adapterName) {
  return {
    version: 2,
    adapter: adapterName,
    status: 'idle', // idle | running | completed | paused_rate_limit
    outerPass: 0,
    startedAt: null,
    updatedAt: new Date().toISOString(),
    completedAt: null,
    heartbeat: null,
    items: {}, // keyed by item.key
    order: [], // stable ordered list of item keys
  };
}

export function loadState(stateDir, adapterName) {
  const file = stateFilePath(stateDir);
  if (!fs.existsSync(file)) return createInitialState(adapterName);
  const raw = fs.readFileSync(file, 'utf8');
  const parsed = JSON.parse(raw);
  if (!parsed || typeof parsed !== 'object' || !parsed.items) {
    return createInitialState(adapterName);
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

export function upsertItems(
  state,
  listedItems,
  { externalCloseBucket = CORE_BUCKETS.CLOSED_EXTERNAL } = {}
) {
  const liveKeys = new Set();
  for (const item of listedItems) {
    liveKeys.add(item.key);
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
        raw: item,
        bucket: CORE_BUCKETS.PENDING,
        stage0: null,
        stages: {}, // keyed by stage id (e.g., stage1, stage2, stage3)
        meta: {}, // adapter-owned structured metadata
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
    }
  }
  for (const key of state.order) {
    const rec = state.items[key];
    if (rec && !liveKeys.has(key) && rec.bucket === CORE_BUCKETS.PENDING) {
      rec.bucket = externalCloseBucket;
      rec.finalReason = 'No longer present in live source (closed externally)';
      rec.updatedAt = new Date().toISOString();
    }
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
