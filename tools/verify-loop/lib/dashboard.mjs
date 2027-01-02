import http from 'node:http';
import { loadHeartbeat, loadState, summarizeState } from './state.mjs';

function esc(s) {
  return String(s ?? '')
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;');
}

function summarizeStage(stageRes) {
  if (!stageRes) return '—';
  if (stageRes.ok && stageRes.value) {
    const conf = stageRes.value.confidence ? ` (${stageRes.value.confidence})` : '';
    return `${stageRes.value.verdict || 'ok'}${conf}`;
  }
  if (stageRes.rateLimited) return 'rate-limited';
  return 'err';
}

function bucketToneClass(bucket, bucketTones = {}) {
  const tone = bucketTones[bucket];
  if (tone) return `t-${tone}`;
  if (bucket === 'pending') return 't-muted';
  if (bucket.includes('dismiss') || bucket.includes('pass') || bucket.includes('applied')) return 't-good';
  if (bucket.includes('rewrite') || bucket.includes('warn')) return 't-warn';
  if (bucket.includes('agent') || bucket.includes('action')) return 't-info';
  if (bucket.includes('escalat') || bucket.includes('fail') || bucket.includes('defer') || bucket.includes('pending_')) {
    return 't-alert';
  }
  return 't-neutral';
}

function renderHtml(state, summary, { stageIds = [], summarizeStage0 = null, bucketTones = {} } = {}) {
  const detectedStageIds =
    stageIds.length > 0
      ? stageIds
      : [...new Set(state.order.flatMap((k) => Object.keys(state.items[k]?.stages || {})))];
  const cols = detectedStageIds.length > 0 ? detectedStageIds : ['stage1'];

  const rows = state.order
    .map((k) => state.items[k])
    .filter(Boolean)
    .map((it) => {
      const stages = it.stages || {};
      const stageCells = cols.map((sid) => `<td>${esc(summarizeStage(stages[sid]))}</td>`).join('');
      const stage0View =
        typeof summarizeStage0 === 'function'
          ? summarizeStage0(it)
          : it.stage0
            ? { shortCircuit: Boolean(it.stage0.shortCircuit), collectedAt: it.stage0.collectedAt || null }
            : null;
      const detail = esc(
        JSON.stringify(
          {
            round: it.round || 1,
            finalReason: it.finalReason,
            applyError: it.applyError || undefined,
            meta: it.meta || {},
            stage0: stage0View,
            stages: Object.fromEntries(
              cols.map((sid) => [sid, stages[sid]?.value || stages[sid]?.error || null])
            ),
          },
          null,
          2
        )
      );
      const tone = esc(bucketToneClass(it.bucket, bucketTones));
      return `<tr data-bucket="${esc(it.bucket)}">
        <td><strong>${esc(it.key)}</strong><br><small>${esc(it.kind)}</small></td>
        <td><span class="badge ${tone}">${esc(it.bucket)}</span></td>
        <td>${esc(it.title)}<br><small>${esc(it.finalReason || '')}</small>
          <details><summary>evidence &amp; stages</summary><pre>${detail}</pre></details>
        </td>
        ${stageCells}
      </tr>`;
    })
    .join('\n');

  // Bucket names are adapter-provided; never interpolate them into inline JS
  // source (e.g. won't_fix breaks the handler). Keep the escaped name in a
  // data attribute and read it from a bound click listener instead.
  const pills = Object.entries(summary.counts)
    .map(
      ([b, n]) =>
        `<button class="pill ${esc(bucketToneClass(b, bucketTones))}" data-bucket="${esc(b)}">${esc(b)}: <b>${n}</b></button>`
    )
    .join(' ');

  const stageHeaders = cols.map((sid) => `<th>${esc(sid)}</th>`).join('');
  const stateSig = JSON.stringify([
    summary.status || '',
    summary.updatedAt || '',
    summary.done || 0,
    summary.total || 0,
    summary.heartbeat ? `${summary.heartbeat.itemKey || ''}:${summary.heartbeat.model || ''}:${summary.heartbeat.lastOutputAt || ''}` : '',
  ]);

  return `<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<noscript><meta http-equiv="refresh" content="10"></noscript>
<title>Verify Loop — ${esc(summary.adapter)}</title>
<style>
  body { font-family: system-ui, sans-serif; background:#0f1117; color:#e6e8ef; margin:20px; }
  h1 { margin:0 0 8px; font-size:20px; }
  .meta { color:#9aa3b2; font-size:13px; margin-bottom:14px; }
  .pills { display:flex; flex-wrap:wrap; gap:6px; margin-bottom:14px; }
  .pill { border:1px solid #2b3240; border-radius:6px; padding:5px 10px; background:#181c26; color:#e6e8ef; cursor:pointer; font-size:12px; }
  table { width:100%; border-collapse:collapse; font-size:13px; }
  th, td { text-align:left; border-bottom:1px solid #232938; padding:8px; vertical-align:top; }
  th { color:#9aa3b2; position:sticky; top:0; background:#0f1117; }
  .badge { padding:2px 7px; border-radius:4px; font-size:11px; white-space:nowrap; }
  .t-good { background:#1c3d2e; color:#8ef0b8; }
  .t-warn { background:#3f3216; color:#ffd678; }
  .t-info { background:#1c324a; color:#8ec8ff; }
  .t-neutral { background:#2a2e3a; color:#d7dce6; }
  .t-alert { background:#45202a; color:#ffa4b4; }
  .t-muted { background:#1d212b; color:#8c95a6; }
  pre { background:#141821; padding:8px; border-radius:6px; overflow:auto; max-height:280px; font-size:11px; }
  details summary { cursor:pointer; color:#7fb3ff; font-size:12px; margin-top:4px; }
</style></head><body data-state-sig="${esc(stateSig)}">
  <h1>Verify Loop: ${esc(summary.adapter)} (${summary.done}/${summary.total} done — ${esc(summary.status)})</h1>
  <div class="meta">Updated: ${esc(summary.updatedAt)}${summary.heartbeat ? ` | Active: ${esc(summary.heartbeat.itemKey)} (${esc(summary.heartbeat.model)})` : ''}</div>
  <div class="pills"><button class="pill" data-bucket="">ALL: <b>${summary.total}</b></button> ${pills}</div>
  <table><thead><tr><th>Key</th><th>Bucket</th><th>Title / Reason</th>${stageHeaders}</tr></thead>
  <tbody id="rows">${rows}</tbody></table>
  <script>
    const FILTER_KEY = 'wp-verify-loop-bucket-filter';
    function filterBucket(b) {
      try {
        if (b) sessionStorage.setItem(FILTER_KEY, b);
        else sessionStorage.removeItem(FILTER_KEY);
      } catch {}
      for (const tr of document.querySelectorAll('#rows tr')) {
        tr.style.display = (!b || tr.dataset.bucket === b) ? '' : 'none';
      }
    }
    for (const btn of document.querySelectorAll('.pill[data-bucket]')) {
      btn.addEventListener('click', () => filterBucket(btn.dataset.bucket || ''));
    }
    try {
      const saved = sessionStorage.getItem(FILTER_KEY);
      if (saved) filterBucket(saved);
    } catch {}
    // Live polling: reload when run status, progress, updatedAt, or active heartbeat changes.
    let lastSig = document.body.dataset.stateSig || '';
    async function pollSummary() {
      try {
        const res = await fetch('/api/summary', { cache: 'no-store' });
        if (!res.ok) return;
        const s = await res.json();
        const sig = JSON.stringify([
          s.status || '',
          s.updatedAt || '',
          s.done || 0,
          s.total || 0,
          s.heartbeat ? (s.heartbeat.itemKey || '') + ':' + (s.heartbeat.model || '') + ':' + (s.heartbeat.lastOutputAt || '') : '',
        ]);
        if (sig !== lastSig) {
          lastSig = sig;
          location.reload();
        }
      } catch {}
    }
    setInterval(pollSummary, 5000);
  </script>
</body></html>`;
}

export function startDashboardServer({
  stateDir,
  adapterName,
  knownBuckets = [],
  inProgressBuckets = undefined,
  stageIds = [],
  summarizeStage0 = null,
  bucketTones = {},
  host = '127.0.0.1',
  port = 21580,
}) {
  // 7580.3: returns a Promise resolving with the listening server and
  // rejecting cleanly on bind errors (EADDRINUSE) — never an unhandled
  // 'error' event after a premature "listening" log line.
  const server = http.createServer((req, res) => {
    try {
      const state = loadState(stateDir, adapterName);
      const liveBeat = loadHeartbeat(stateDir);
      if (liveBeat) state.heartbeat = liveBeat;
      const summary = summarizeState(state, { knownBuckets, inProgressBuckets });
      if (req.url === '/api/state') {
        res.writeHead(200, { 'content-type': 'application/json; charset=utf-8' });
        res.end(JSON.stringify({ summary, state }));
        return;
      }
      if (req.url === '/api/summary') {
        res.writeHead(200, { 'content-type': 'application/json; charset=utf-8' });
        res.end(JSON.stringify(summary));
        return;
      }
      res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' });
      res.end(renderHtml(state, summary, { stageIds, summarizeStage0, bucketTones }));
    } catch (err) {
      // Corrupt/unreadable state.json must return HTTP 500, never crash the server.
      if (String(req.url || '').startsWith('/api/')) {
        res.writeHead(500, { 'content-type': 'application/json; charset=utf-8' });
        res.end(JSON.stringify({ error: err.message }));
      } else {
        res.writeHead(500, { 'content-type': 'text/html; charset=utf-8' });
        res.end(
          `<!doctype html><html><head><meta charset="utf-8"><title>Verify Loop error</title></head><body><h1>Verify Loop state error</h1><pre>${esc(err.message)}</pre></body></html>`
        );
      }
    }
  });
  return new Promise((resolve, reject) => {
    const onError = (err) => {
      const wrapped = new Error(
        `Dashboard server failed to listen on ${host}:${port}: ${err.message} (${err.code || 'listen error'})`
      );
      wrapped.code = err.code;
      wrapped.cause = err;
      reject(wrapped);
    };
    server.once('error', onError);
    server.listen(port, host, () => {
      server.removeListener('error', onError);
      // Post-listen errors must never crash the process as unhandled events.
      server.on('error', () => {});
      resolve(server);
    });
  });
}
