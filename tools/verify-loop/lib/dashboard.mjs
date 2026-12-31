import http from 'node:http';
import { loadState, summarizeState } from './state.mjs';

function esc(s) {
  return String(s ?? '')
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;');
}

function renderHtml(state, summary) {
  const rows = state.order
    .map((k) => state.items[k])
    .filter(Boolean)
    .map((it) => {
      const s1v = it.stage1?.ok ? `${it.stage1.value.verdict} (${it.stage1.value.confidence})` : it.stage1 ? 'err' : '—';
      const s2v = it.stage2?.ok ? `${it.stage2.value.verdict} (${it.stage2.value.confidence})` : it.stage2 ? 'err' : '—';
      const s3v = it.stage3?.ok
        ? `${it.stage3.value.verdict} (${it.stage3.value.confidence})`
        : it.stage3?.rateLimited
          ? 'rate-limited'
          : it.stage3
            ? 'err'
            : '—';
      const detail = esc(
        JSON.stringify(
          {
            finalReason: it.finalReason,
            dismissMessage: it.dismissMessage,
            rewriteNotes: it.rewriteNotes,
            suggestedAgentAction: it.suggestedAgentAction,
            stage0: it.stage0
              ? {
                  deterministicDismiss: it.stage0.deterministicDismiss,
                  deterministicReason: it.stage0.deterministicReason,
                  linkedPRs: it.stage0.linkedPRs,
                  linkedIssues: it.stage0.linkedIssues,
                }
              : null,
            stage1: it.stage1?.value || it.stage1?.error || null,
            stage2: it.stage2?.value || it.stage2?.error || null,
            stage3: it.stage3?.value || it.stage3?.error || null,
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
        <td>${esc(s1v)}</td>
        <td>${esc(s2v)}</td>
        <td>${esc(s3v)}</td>
      </tr>`;
    })
    .join('\n');

  const pills = Object.entries(summary.counts)
    .map(
      ([b, n]) =>
        `<button class="pill b-${esc(b)}" onclick="filterBucket('${esc(b)}')">${esc(b)}: <b>${n}</b></button>`
    )
    .join(' ');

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
  .b-pending_cross_verify, .b-escalated { background:#45202a; color:#ffa4b4; }
  .b-pending { background:#1d212b; color:#8c95a6; }
  pre { background:#141821; padding:8px; border-radius:6px; overflow:auto; max-height:260px; font-size:11px; }
  details summary { cursor:pointer; color:#7fb3ff; font-size:12px; margin-top:4px; }
</style></head><body>
  <h1>Verify Loop: ${esc(summary.adapter)} (${summary.done}/${summary.total} done — ${esc(summary.status)})</h1>
  <div class="meta">Updated: ${esc(summary.updatedAt)}${summary.heartbeat ? ` | Active: ${esc(summary.heartbeat.itemKey)} (${esc(summary.heartbeat.model)})` : ''}</div>
  <div class="pills"><button class="pill" onclick="filterBucket('')">ALL: <b>${summary.total}</b></button> ${pills}</div>
  <table><thead><tr><th>Key</th><th>Bucket</th><th>Title / Reason</th><th>Stage 1 (Qwen4)</th><th>Stage 2 (Qwen4 Adv)</th><th>Stage 3 (Cross-Family)</th></tr></thead>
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

export function startDashboardServer({ stateDir, adapterName, host = '0.0.0.0', port = 21580 }) {
  const server = http.createServer((req, res) => {
    const state = loadState(stateDir, adapterName);
    const summary = summarizeState(state);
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
    res.end(renderHtml(state, summary));
  });
  server.listen(port, host);
  return server;
}
