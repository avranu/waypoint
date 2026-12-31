import fs from 'node:fs';
import path from 'node:path';

export const ITEM_BUCKETS = Object.freeze({
  PENDING: 'pending',
  DETERMINISTIC_DISMISS: 'deterministic_dismiss',
  VERIFIED_DISMISS: 'verified_dismiss',
  PENDING_CROSS_VERIFY: 'pending_cross_verify',
  NEEDS_HUMAN_REWRITE: 'needs_human_rewrite',
  AGENT_CAN_HANDLE: 'agent_can_handle',
  KEEP_NEEDS_HUMAN: 'keep_needs_human',
  ESCALATED: 'escalated',
  APPLIED_DISMISS: 'applied_dismiss',
});

export function stateFilePath(stateDir) {
  return path.join(stateDir, 'state.json');
}

export function createInitialState(adapterName) {
  return {
    version: 1,
    adapter: adapterName,
    status: 'idle', // idle | running | completed | paused_rate_limit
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

export function upsertItems(state, listedItems) {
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
        bucket: ITEM_BUCKETS.PENDING,
        stage0: null,
        stage1: null,
        stage2: null,
        stage3: null,
        finalReason: '',
        dismissMessage: '',
        rewriteNotes: '',
        suggestedAgentAction: '',
        appliedAt: null,
        applyError: '',
        updatedAt: new Date().toISOString(),
      };
      state.order.push(item.key);
    } else {
      // Refresh metadata without erasing completed verification work.
      existing.title = item.title || existing.title;
      existing.url = item.url || existing.url;
      existing.raw = item;
    }
  }
  // Mark items no longer returned as open (e.g. already closed externally).
  for (const key of state.order) {
    const rec = state.items[key];
    if (rec && !liveKeys.has(key) && rec.bucket === ITEM_BUCKETS.PENDING) {
      rec.bucket = ITEM_BUCKETS.APPLIED_DISMISS;
      rec.finalReason = 'No longer open on Waypoint (closed externally)';
      rec.updatedAt = new Date().toISOString();
    }
  }
  return state;
}

export function summarizeState(state) {
  const counts = {};
  for (const b of Object.values(ITEM_BUCKETS)) counts[b] = 0;
  for (const key of state.order) {
    const item = state.items[key];
    if (!item) continue;
    counts[item.bucket] = (counts[item.bucket] || 0) + 1;
  }
  const total = state.order.length;
  const done = total - (counts[ITEM_BUCKETS.PENDING] || 0) - (counts[ITEM_BUCKETS.PENDING_CROSS_VERIFY] || 0);
  return {
    adapter: state.adapter,
    status: state.status,
    total,
    done,
    counts,
    updatedAt: state.updatedAt,
    heartbeat: state.heartbeat,
  };
}
