import http from 'node:http';
import { loadState, summarizeState } from './state.mjs';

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

function renderHtml(state, summary, stageIds = []) {
  const detectedStageIds =
    stageIds.length > 0
      ? stageIds
      : [
          ...new Set(
            state.order.flatMap((k) => Object.keys(state.items[k]?.stages || {}))
          ),
        ];
  const cols = detectedStageIds.length > 0 ? detectedStageIds : ['stage1', 'stage2', 'stage3'];

  const rows = state.order
    .map((k) => state.items[k])
    .filter(Boolean)
    .map((it) => {
      const stages = it.stages || {};
      const stageCells = cols.map((sid) => `<td>${esc(summarizeStage(stages[sid]))}</td>`).join('');
      const detail = esc(
        JSON.stringify(
          {
            finalReason: it.finalReason,
            meta: it.meta || {},
            stage0: it.stage0
              ? {
                  shortCircuit: it.stage0.shortCircuit || false,
                  originTask: it.stage0.originTask || null,
                  linkedPRs: it.stage0.linkedPRs || [],
                  linkedIssues: it.stage0.linkedIssues || [],
                  answeredPrecedents: it.stage0.answeredPrecedents || [],
                  conflictingOrRelatedTasks: it.stage0.conflictingOrRelatedTasks || [],
                  safety: it.stage0.request?.safety || null,
                }
              : null,
            stages: Object.fromEntries(
              cols.map((sid) => [sid, stages[sid]?.value || stages[sid]?.error || null])
            ),
          },
          null,
          2
        )
      );
      return `<tr data-bucket="${esc(it.bucket)}">
        <td><strong>${esc(it.key)}</strong><br><small>${esc(it.kind)}</small></td>
        <td><span class="badge b-${esc(it.bucket)}">${esc(it.bucket)}</span></td>
        <td>${esc(it.title)}<br><small>${esc(it.finalReason || '')}</small>
          <details><summary>evidence &amp; stages</summary><pre>${detail}</pre></details>
        </td>
        ${stageCells}
      </tr>`;
    })
    .join('\n');

  const pills = Object.entries(summary.counts)
    .map(
      ([b, n]) =>
        `<button class="pill b-${esc(b)}" onclick="filterBucket('${esc(b)}')">${esc(b)}: <b>${n}</b></button>`
    )
    .join(' ');

  const stageHeaders = cols.map((sid) => `<th>${esc(sid)}</th>`).join('');

  return `<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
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
  .b-deterministic_dismiss, .b-verified_dismiss, .b-applied_dismiss { background:#1c3d2e; color:#8ef0b8; }
  .b-needs_human_rewrite { background:#3f3216; color:#ffd678; }
  .b-agent_can_handle { background:#1c324a; color:#8ec8ff; }
  .b-keep_needs_human { background:#2a2e3a; color:#d7dce6; }
  .b-pending_cross_verify, .b-escalated, .b-deferred { background:#45202a; color:#ffa4b4; }
  .b-pending { background:#1d212b; color:#8c95a6; }
  pre { background:#141821; padding:8px; border-radius:6px; overflow:auto; max-height:280px; font-size:11px; }
  details summary { cursor:pointer; color:#7fb3ff; font-size:12px; margin-top:4px; }
</style></head><body>
  <h1>Verify Loop: ${esc(summary.adapter)} (${summary.done}/${summary.total} done — ${esc(summary.status)})</h1>
  <div class="meta">Updated: ${esc(summary.updatedAt)}${summary.heartbeat ? ` | Active: ${esc(summary.heartbeat.itemKey)} (${esc(summary.heartbeat.model)})` : ''}</div>
  <div class="pills"><button class="pill" onclick="filterBucket('')">ALL: <b>${summary.total}</b></button> ${pills}</div>
  <table><thead><tr><th>Key</th><th>Bucket</th><th>Title / Reason</th>${stageHeaders}</tr></thead>
  <tbody id="rows">${rows}</tbody></table>
  <script>
    function filterBucket(b) {
      for (const tr of document.querySelectorAll('#rows tr')) {
        tr.style.display = (!b || tr.dataset.bucket === b) ? '' : 'none';
      }
    }
  </script>
</body></html>`;
}

export function startDashboardServer({
  stateDir,
  adapterName,
  knownBuckets = [],
  inProgressBuckets = undefined,
  stageIds = [],
  host = '0.0.0.0',
  port = 21580,
}) {
  const server = http.createServer((req, res) => {
    const state = loadState(stateDir, adapterName);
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
    res.end(renderHtml(state, summary, stageIds));
  });
  server.listen(port, host);
  return server;
}
