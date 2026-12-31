import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { DISMISS_REASONS, STAGE1_VERDICTS, STAGE2_VERDICTS, STAGE3_VERDICTS } from '../lib/contracts.mjs';
import { ITEM_BUCKETS } from '../lib/state.mjs';

const PR_URL_RE = /https?:\/\/git\.jmann\.me\/([A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+)\/pulls\/(\d+)/g;
const PR_REF_RE = /\b([A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+)#(\d+)\b/g;
const BARE_PR_RE = /\b(?:PR|pull request)\s*#?(\d{1,6})\b/gi;
const ISSUE_KEY_RE = /\b([A-Z]{2,8})-(\d{1,6})\b/g;

// Post-merge / deploy / provisioning / ops requests must NOT be auto-dismissed by Stage 0
// just because a cited PR merged — they must go through full Stage 1->2->3 verification.
const NON_PR_BLOCKER_OPS_RE =
  /\b(after\s+(?:pr\s*)?#?\d+|after\s+[A-Z]{2,8}-\d+|once\s+(?:pr\s*)?#?\d+|post-merge|after\s+.*\bmerges?\b|after\s+.*\bdeploys?\b|ready\s+to\s+deploy|deploy\s+(?:on|to|in)\b|provision\b|roll\s*out|rotate\b|delete\s+(?:obsolete|old|the)|configure\b|set\s*up\b|mail\s*gate|dns\b|secret\b|credential\b|api\s*key|token\b)/i;

const PR_LIFECYCLE_PHRASE_RE =
  /\b(merge|review\s+and\s+merge|close\s+pr|squash|re-?run|codeql|gitleaks|ci\s+(?:job|check|report|log)|paste\s+the\s+failed|audit\s+waiver|can't\s+merge\s+until|babysit|superseded)\b/i;

export function readWaypointConfig(hostHome = os.homedir()) {
  const cfgPath = path.join(hostHome, '.config', 'waypoint', 'config.json');
  const raw = JSON.parse(fs.readFileSync(cfgPath, 'utf8'));
  const server = String(raw.server || raw.url || '').replace(/\/+$/, '');
  const token = String(raw.token || '');
  if (!server || !token) {
    throw new Error(`Missing server/token in ${cfgPath}`);
  }
  return { server, token };
}

async function wpApiGet(wpCfg, apiPath) {
  const res = await fetch(`${wpCfg.server}${apiPath}`, {
    headers: { Authorization: `Bearer ${wpCfg.token}` },
    signal: AbortSignal.timeout(20_000),
  });
  if (!res.ok) {
    const body = await res.text().catch(() => '');
    throw new Error(`GET ${apiPath} -> HTTP ${res.status}: ${body.slice(0, 200)}`);
  }
  return res.json();
}

/**
 * Discovers local repo checkouts under projectsRoot (depth 2) mapped by lowercase
 * Forgejo owner/repo from git remote origin URL.
 */
export function discoverLocalRepos(projectsRoot = '/projects') {
  const map = new Map();
  if (!projectsRoot || !fs.existsSync(projectsRoot)) return map;
  const walk = (dir, depth) => {
    if (depth > 3) return;
    let entries = [];
    try {
      entries = fs.readdirSync(dir, { withFileTypes: true });
    } catch {
      return;
    }
    if (entries.some((e) => e.name === '.git')) {
      try {
        const url = execFileSync('git', ['-C', dir, 'remote', 'get-url', 'origin'], {
          encoding: 'utf8',
          stdio: ['ignore', 'pipe', 'ignore'],
          timeout: 3000,
        }).trim();
        const m = url.match(/[:/]([A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+?)(?:\.git)?$/);
        if (m) {
          map.set(m[1].toLowerCase(), dir);
        }
      } catch {
        // ignore non-origin repos
      }
      return;
    }
    for (const e of entries) {
      if (!e.isDirectory() || e.name.startsWith('.') || e.name === 'node_modules') continue;
      walk(path.join(dir, e.name), depth + 1);
    }
  };
  walk(projectsRoot, 0);
  return map;
}

export function extractReferences(text = '', projectKey = '') {
  const prs = new Map();
  for (const m of String(text).matchAll(PR_URL_RE)) {
    const repo = m[1];
    const num = Number.parseInt(m[2], 10);
    prs.set(`${repo.toLowerCase()}#${num}`, { repo, number: num });
  }
  for (const m of String(text).matchAll(PR_REF_RE)) {
    const repo = m[1];
    const num = Number.parseInt(m[2], 10);
    if (!repo.includes('.') && num > 0) {
      prs.set(`${repo.toLowerCase()}#${num}`, { repo, number: num });
    }
  }
  if (projectKey && projectKey !== 'me') {
    for (const m of String(text).matchAll(BARE_PR_RE)) {
      const num = Number.parseInt(m[1], 10);
      if (num > 0 && ![...prs.values()].some((p) => p.number === num)) {
        prs.set(`project:${projectKey}#${num}`, { repo: '', project: projectKey, number: num });
      }
    }
  }
  const issues = new Set();
  for (const m of String(text).matchAll(ISSUE_KEY_RE)) {
    const key = `${m[1]}-${m[2]}`;
    // Ignore request codes like R-123 and common false positives like UTF-8 / SHA-256 / HTTP-2 / ISO-8601
    if (['UTF', 'SHA', 'HTTP', 'HTTPS', 'ISO', 'RFC', 'CVE', 'GHSA', 'GO', 'PR'].includes(m[1])) continue;
    issues.add(key);
  }
  return {
    prs: [...prs.values()],
    issues: [...issues],
  };
}

function runWpJson(wpBin, args) {
  try {
    const out = execFileSync(wpBin, args, {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
      timeout: 20_000,
    });
    return { ok: true, value: JSON.parse(out) };
  } catch (err) {
    return { ok: false, error: (err.stderr || err.message || '').toString().slice(0, 240) };
  }
}

function runGitText(repoPath, args) {
  try {
    return execFileSync('git', ['-C', repoPath, ...args], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'ignore'],
      timeout: 5000,
    }).trim();
  } catch {
    return '';
  }
}

/**
 * Collects a compact git snapshot on the host (where `git` exists) so sandboxed
 * containers without `git` never waste minutes trying to parse `.git/` packfiles.
 */
export function collectRepoSnapshot(repoPath) {
  if (!repoPath || !fs.existsSync(repoPath)) return null;
  const branch = runGitText(repoPath, ['rev-parse', '--abbrev-ref', 'HEAD']);
  const head = runGitText(repoPath, ['rev-parse', '--short', 'HEAD']);
  const originMain = runGitText(repoPath, ['rev-parse', '--short', 'origin/main']);
  const logRef = originMain ? 'origin/main' : 'HEAD';
  const recentRaw = runGitText(repoPath, ['log', '-n', '12', '--oneline', logRef]);
  return {
    path: repoPath,
    branch: branch || 'unknown',
    head: head || '',
    originMain: originMain || '',
    recentCommits: recentRaw ? recentRaw.split('\n').filter(Boolean) : [],
  };
}

/**
 * Pure deterministic Stage-0 staleness check (0 LLM tokens).
 * Fires ONLY on 100%-objective factual closure proofs; never guesses on policy or post-merge ops tasks.
 */
export function evaluateDeterministicRequestRules({ request, linkedPRs = [], linkedIssues = [], openRequests = [] }) {
  const title = String(request.title || '');
  const body = String(request.body || '');
  const fullText = `${title}\n${body}`;
  const isOpsOrPostMergeTask = NON_PR_BLOCKER_OPS_RE.test(fullText);

  // Rule 1: "Nothing is merging into <repo> <branch>" stall nag.
  const isStallNag = /^Nothing is merging into\s+/i.test(title);
  if (isStallNag && linkedPRs.length > 0) {
    const allClosedOrMerged = linkedPRs.every((p) => p.state === 'merged' || p.state === 'closed');
    if (allClosedOrMerged) {
      const desc = linkedPRs.map((p) => `${p.repo}#${p.number} (${p.state})`).join(', ');
      return {
        deterministicDismiss: true,
        reasonCode: 'stale_merged_or_closed',
        deterministicReason: `Stall nag whose cited PR(s) are no longer open: ${desc}`,
        dismissMessage: `Stale stall nag: cited PR(s) already closed/merged (${desc}).`,
      };
    }
  }

  // Rule 2: PR-lifecycle blocker (review/merge/close/CI/babysit/waiver) whose sole referenced PR
  // is ALREADY merged or closed — strictly excluding deploy, provisioning, secret, and post-merge ops tasks.
  if (!isOpsOrPostMergeTask && linkedPRs.length === 1) {
    const pr = linkedPRs[0];
    const prMentionedInTitle =
      title.includes(`#${pr.number}`) ||
      title.includes(`PR ${pr.number}`) ||
      title.includes(`/pulls/${pr.number}`) ||
      body.includes("can't merge until you answer this");
    const isPrLifecycleRequest =
      PR_LIFECYCLE_PHRASE_RE.test(fullText) ||
      String(request.agent || '').toLowerCase() === 'babysit';
    if (prMentionedInTitle && isPrLifecycleRequest && (pr.state === 'merged' || pr.state === 'closed')) {
      return {
        deterministicDismiss: true,
        reasonCode: 'stale_merged_or_closed',
        deterministicReason: `PR-scoped request for ${pr.repo}#${pr.number}, which is already ${pr.state} (${pr.mergedAt || pr.closedAt || 'verified live'})`,
        dismissMessage: `Stale: ${pr.repo}#${pr.number} is already ${pr.state}.`,
      };
    }
  }

  // Rule 3: Exact duplicate open request with identical title & project where a newer one exists
  // (or identical PR target in open requests with identical title).
  const dupes = openRequests.filter(
    (other) =>
      other.key !== request.key &&
      other.project === request.project &&
      String(other.title || '').trim() === title.trim() &&
      String(other.createdAt || '') > String(request.createdAt || '')
  );
  if (dupes.length > 0) {
    return {
      deterministicDismiss: true,
      reasonCode: 'duplicate',
      deterministicReason: `Exact duplicate of newer open request ${dupes[0].key} with identical title in ${request.project}`,
      dismissMessage: `Duplicate of newer open request ${dupes[0].key}.`,
    };
  }

  // Rule 4: Linked issue is explicitly Canceled / Won't Do (and only 1 issue referenced, not post-merge).
  if (!isOpsOrPostMergeTask && linkedIssues.length === 1 && linkedPRs.length === 0) {
    const iss = linkedIssues[0];
    const st = String(iss.status || '').toLowerCase();
    const cat = String(iss.category || '').toLowerCase();
    if (st === 'canceled' || st === "won't do" || cat === 'canceled') {
      return {
        deterministicDismiss: true,
        reasonCode: 'stale_merged_or_closed',
        deterministicReason: `Only referenced issue ${iss.key} is already ${iss.status}`,
        dismissMessage: `Stale: linked issue ${iss.key} is ${iss.status}.`,
      };
    }
  }

  return { deterministicDismiss: false, reasonCode: '', deterministicReason: '', dismissMessage: '' };
}

export function createWaypointRequestsAdapter() {
  let cachedOpenList = [];
  let cachedRepoMap = null;
  const cachedRepoSnapshots = new Map();
  const cachedPullsByRepo = new Map();
  const cachedPullsByProject = new Map();

  async function lookupPullLive(wpCfg, wpBin, pr) {
    // 1. Fast cross-project Waypoint API lookup (works for ANY repo/project, unlike cwd-scoped `wp pr show`).
    try {
      let list = null;
      if (pr.repo) {
        const key = pr.repo.toLowerCase();
        if (!cachedPullsByRepo.has(key)) {
          const data = await wpApiGet(wpCfg, `/api/v1/pulls?repo=${encodeURIComponent(pr.repo)}&limit=500`);
          cachedPullsByRepo.set(key, Array.isArray(data?.pulls) ? data.pulls : []);
        }
        list = cachedPullsByRepo.get(key);
      } else if (pr.project) {
        const key = pr.project.toUpperCase();
        if (!cachedPullsByProject.has(key)) {
          const data = await wpApiGet(wpCfg, `/api/v1/pulls?project=${encodeURIComponent(key)}&limit=500`);
          cachedPullsByProject.set(key, Array.isArray(data?.pulls) ? data.pulls : []);
        }
        list = cachedPullsByProject.get(key);
      }
      const found = (list || []).find((p) => Number(p.number) === Number(pr.number));
      if (found) {
        return {
          ok: true,
          value: {
            repo: found.repo || pr.repo || pr.project || '',
            state: found.merged_at ? 'merged' : found.closed_at ? 'closed' : found.state || 'open',
            merged_at: found.merged_at || null,
            closed_at: found.closed_at || null,
            head_sha: found.head_sha || '',
            base_ref: found.base_ref || '',
            head_ref: found.head_ref || '',
            title: found.title || '',
            ci: found.ci || '',
            armed: Boolean(found.armed),
            shipping: found.shipping || null,
          },
        };
      }
    } catch {
      // Fall through to wp CLI fallback.
    }

    // 2. Fallback to `wp pr show` (for very old PRs beyond the 500-item API page).
    const prArgs = pr.repo
      ? ['pr', 'show', String(pr.number), '--repo', pr.repo, '--json']
      : ['pr', 'show', String(pr.number), '-p', pr.project, '--json'];
    return runWpJson(wpBin, prArgs);
  }

  return {
    name: 'waypoint-requests',

    async listItems(config) {
      const wpCfg = readWaypointConfig(config.hostHome);
      const out = [];
      const seen = new Set();
      let offset = 0;
      while (true) {
        const data = await wpApiGet(wpCfg, `/api/v1/requests?state=open&limit=100&offset=${offset}`);
        const batch = data.requests || [];
        for (const r of batch) {
          if (seen.has(r.id)) continue;
          seen.add(r.id);
          const projKey = r.project?.key || 'me';
          const code = r.code || `R-${r.number || r.id}`;
          const key = code.includes(':') ? code : `${projKey}:${code}`;
          out.push({
            id: r.id,
            key,
            code,
            project: projKey,
            projectName: r.project?.name || '',
            kind: r.kind || '',
            state: r.state || 'open',
            title: r.title || '',
            body: r.body || '',
            url: r.url || `${wpCfg.server}/requests/${r.id}`,
            createdAt: r.created_at || '',
            updatedAt: r.updated_at || '',
            agent: r.agent || null,
            safety: r.safety || null,
            adversarialReview: r.adversarial_review || null,
          });
        }
        const next = data.next;
        if (!batch.length || !next || next <= offset) break;
        offset = next;
      }
      cachedOpenList = out;
      return out;
    },

    async collectEvidence(item, config) {
      const wpCfg = readWaypointConfig(config.hostHome);
      if (!cachedRepoMap) cachedRepoMap = discoverLocalRepos(config.projectsRoot);

      let detail = item;
      try {
        const full = await wpApiGet(wpCfg, `/api/v1/requests/${encodeURIComponent(item.key)}`);
        detail = {
          ...item,
          body: full.body ?? item.body,
          title: full.title ?? item.title,
          cells: full.cells || [],
          choices: full.choices || [],
          watches: full.watches || [],
          safety: full.safety || item.safety,
          adversarialReview: full.adversarial_review || item.adversarialReview,
          agent: full.agent || item.agent,
          ref: full.ref || null,
        };
      } catch (err) {
        detail = { ...item, fetchError: err.message };
      }

      const textForRefs = [
        detail.title,
        detail.body,
        ...(detail.cells || []).map((c) => c.command || c.content || ''),
      ].join('\n');
      const refs = extractReferences(textForRefs, detail.project);

      const linkedPRs = [];
      const repoPaths = new Set();
      for (const pr of refs.prs.slice(0, 6)) {
        if (pr.repo) {
          const local = cachedRepoMap.get(pr.repo.toLowerCase());
          if (local) repoPaths.add(local);
        }
        const res = await lookupPullLive(wpCfg, config.wpBin, pr);
        if (res.ok && res.value) {
          const d = res.value;
          const repoName = d.repo || pr.repo || pr.project || '';
          const local = cachedRepoMap.get(repoName.toLowerCase());
          if (local) repoPaths.add(local);
          const st = d.merged_at ? 'merged' : d.closed_at ? 'closed' : d.state || 'open';
          linkedPRs.push({
            repo: repoName,
            number: pr.number,
            title: String(d.title || '').slice(0, 140),
            state: st,
            mergedAt: d.merged_at || null,
            closedAt: d.closed_at || null,
            ci: d.ci || '',
            headSha: d.head_sha ? String(d.head_sha).slice(0, 10) : '',
            baseRef: d.base_ref || '',
            headRef: d.head_ref || '',
            armed: Boolean(d.armed),
            canMerge: d.shipping?.can_merge ?? null,
            holds: (d.shipping?.holds || []).slice(0, 6),
            failedChecks: (d.shipping?.checks || [])
              .filter((c) => c.state === 'failed' || c.state === 'failure' || c.state === 'error')
              .map((c) => ({ name: c.name, state: c.state, description: String(c.description || '').slice(0, 200) })),
          });
        } else {
          linkedPRs.push({ repo: pr.repo || pr.project || '', number: pr.number, state: 'unknown', error: res.error });
        }
      }

      const linkedIssues = [];
      for (const issKey of refs.issues.slice(0, 8)) {
        const res = runWpJson(config.wpBin, ['show', issKey, '--json']);
        if (res.ok && res.value) {
          const v = res.value.issue || res.value;
          const statusObj = v.status && typeof v.status === 'object' ? v.status : null;
          linkedIssues.push({
            key: issKey,
            status: statusObj ? String(statusObj.name || statusObj.category || '') : String(v.status || ''),
            category: statusObj ? String(statusObj.category || '') : String(v.category || ''),
            title: String(v.title || '').slice(0, 140),
          });
        }
      }

      // Also attach local repo matching the project name if available.
      for (const [repoSlug, localPath] of cachedRepoMap.entries()) {
        if (
          detail.projectName &&
          repoSlug.endsWith(`/${detail.projectName.toLowerCase()}`)
        ) {
          repoPaths.add(localPath);
        }
      }

      const relatedOpenRequests = cachedOpenList
        .filter((other) => {
          if (other.key === detail.key) return false;
          if (other.project !== detail.project) return false;
          for (const pr of refs.prs) {
            if (other.title.includes(`#${pr.number}`) || other.body.includes(`/pulls/${pr.number}`)) return true;
          }
          for (const iss of refs.issues) {
            if (other.title.includes(iss) || other.body.includes(iss)) return true;
          }
          return false;
        })
        .slice(0, 8)
        .map((o) => ({ key: o.key, kind: o.kind, createdAt: o.createdAt, title: o.title.slice(0, 120) }));

      const readOnlyRepos = [...repoPaths];
      const repoSnapshots = [];
      for (const rp of readOnlyRepos) {
        if (!cachedRepoSnapshots.has(rp)) {
          cachedRepoSnapshots.set(rp, collectRepoSnapshot(rp));
        }
        const snap = cachedRepoSnapshots.get(rp);
        if (snap) repoSnapshots.push(snap);
      }

      const det = evaluateDeterministicRequestRules({
        request: detail,
        linkedPRs,
        linkedIssues,
        openRequests: cachedOpenList,
      });

      return {
        collectedAt: new Date().toISOString(),
        request: detail,
        linkedPRs,
        linkedIssues,
        relatedOpenRequests,
        readOnlyRepos,
        repoSnapshots,
        ...det,
      };
    },

    buildStage1Prompt(item, stage0, evidenceFile, outputFile) {
      const repos = (stage0.readOnlyRepos || []).join(', ') || '(none mounted)';
      return [
        `You are a strictly READ-ONLY Stage 1 Triage Investigator evaluating Waypoint request ${item.key}.`,
        'DO NOT modify any code, git state, or Waypoint state. Only read files and write your final JSON decision.',
        '',
        `## Inputs`,
        `- Pre-collected live evidence file (read this first! Contains live PR/issue status AND host-collected \`repoSnapshots\` git logs): ${evidenceFile}`,
        `- Read-only local repositories mounted for targeted source inspection: ${repos}`,
        `- Required output JSON file: ${outputFile}`,
        '',
        '## Efficiency & Grounding Rules',
        '- Read `evidence.json` FIRST. Use `linkedPRs`, `linkedIssues`, `relatedOpenRequests`, and `repoSnapshots` for git/PR/issue facts.',
        '- NEVER inspect `.git/` internals, write scripts to parse git packfiles/objects, or run shell exploration loops. (`git` is intentionally not required inside the sandbox.)',
        '- Only read targeted source files (at most 3-5 files) when the request claims something about current code/config that `evidence.json` alone cannot settle. Keep total work concise and write the output JSON promptly.',
        '',
        '## Decision Criteria (be conservative — false dismissals are MUCH worse than keeping a real item)',
        '1. `propose_dismiss`: ONLY if concrete evidence proves the request is stale (PR/issue already fixed/merged/closed), already handled in current code/git, a duplicate/superseded by a newer request/PR, a bad idea / wrong architectural approach, or pure auto-generated noise.',
        '2. `agent_can_handle`: The underlying problem is STILL REAL, but an agent (not a human) should handle it (e.g., fixing code, investigating logs, squashing/superseding a PR, running tests). Do NOT mark `propose_dismiss` if the problem still needs an agent to act first!',
        '3. `needs_human_rewrite`: This genuinely requires a human decision, credential, or host privilege, BUT the request is poorly filed (truncated, missing evidence/recommendation, buggy command, ambiguous choices) and should be rewritten/refiled cleanly by a stronger agent before Jess spends time on it.',
        '4. `keep_needs_human`: Genuinely requires a human (product/scope/policy decision, external credential, irreversible prod action) AND is clearly framed as-is.',
        '5. `unsure_keep`: Any doubt or missing proof -> ALWAYS fail closed to `unsure_keep`!',
        '',
        '## Required Output Schema',
        `Write a single plain JSON object to ${outputFile} (and also print it in a \`\`\`json fence):`,
        '{',
        '  "final": true,',
        `  "verdict": "${STAGE1_VERDICTS.join('" | "')}",`,
        `  "reason_code": "${DISMISS_REASONS.join('" | "')}" (required if propose_dismiss, else ""),`,
        '  "confidence": "high" | "medium" | "low",',
        '  "summary": "2-4 sentence concrete factual explanation",',
        '  "evidence": [{"source": "file:line or PR/issue/git ref", "detail": "exact verified fact"}],',
        '  "dismiss_message": "concise reason for wp request dismiss (if propose_dismiss)",',
        '  "rewrite_notes": "exact improvements needed (if needs_human_rewrite)",',
        '  "suggested_agent_action": "exact task for an agent (if agent_can_handle)"',
        '}',
      ].join('\n');
    },

    buildStage2Prompt(item, stage0, stage1Value, evidenceFile, outputFile) {
      const repos = (stage0.readOnlyRepos || []).join(', ') || '(none mounted)';
      return [
        `You are a FRESH, INDEPENDENT, ADVERSARIAL Stage 2 Reviewer challenging Stage 1's triage proposal for ${item.key}.`,
        'Your job is to CATCH MISTAKES AND PREVENT FALSE DISMISSALS. Assume Stage 1 may have misread evidence, missed a post-merge requirement, or confused an unpushed/unfinished fix with a completed one.',
        'DO NOT modify any repo or Waypoint state.',
        '',
        '## Inputs',
        `- Live evidence bundle (includes live PR/issue status and \`repoSnapshots\` git logs): ${evidenceFile}`,
        `- Read-only local repositories: ${repos}`,
        `- Stage 1 proposal to attack:`,
        '```json',
        JSON.stringify(stage1Value, null, 2),
        '```',
        `- Required output JSON file: ${outputFile}`,
        '',
        '## Efficiency Rules',
        '- NEVER inspect `.git/` internals or write scripts to parse git packfiles. Use `evidence.json` (`repoSnapshots`, `linkedPRs`, `linkedIssues`) plus at most 3-5 targeted file reads to verify Stage 1 citations, then write your JSON output promptly.',
        '',
        '## Adversarial Checklist',
        '1. Re-verify Stage 1’s cited evidence directly against evidence.json and the mounted read-only repo(s).',
        '2. If Stage 1 proposed `propose_dismiss`: could this actually be a post-merge task, a real human policy/credential call, or an unresolved bug that still needs an agent? If YES or if proof is weak -> REJECT or ESCALATE.',
        '3. If Stage 1 proposed `agent_can_handle`: verify an agent is not guard-blocked from the required action (e.g., prod host credentials, `.forgejo/workflows/`, product scope).',
        '4. If Stage 1 proposed `needs_human_rewrite`: verify it actually needs a human rather than being stale/already handled.',
        '',
        '## Required Output Schema',
        `Write a single plain JSON object to ${outputFile} (and also print it in a \`\`\`json fence):`,
        '{',
        '  "final": true,',
        `  "verdict": "${STAGE2_VERDICTS.join('" | "')}",`,
        '  "confidence": "high" | "medium" | "low",',
        '  "critique": "concrete adversarial assessment referencing verified facts",',
        '  "evidence": [{"source": "file:line or ref", "detail": "independently verified fact"}],',
        '  "counter_evidence": ["any counter-facts found, or empty array"],',
        '  "rewrite_notes": "optional refinement if DOWNGRADE_TO_REWRITE"',
        '}',
      ].join('\n');
    },

    buildStage3Prompt(item, stage0, stage1Value, stage2Value, evidenceFile, outputFile) {
      const repos = (stage0.readOnlyRepos || []).join(', ') || '(none mounted)';
      return [
        `You are an INDEPENDENT CROSS-FAMILY FINAL VERIFIER (Stage 3) auditing a proposed dismissal of Waypoint request ${item.key}.`,
        'Two earlier Qwen4 passes agreed to dismiss this request. Because Qwen4 can share blind spots, YOU are the final safety gate before this request is queued for dismissal.',
        'DO NOT modify any repo or Waypoint state. Fail closed if anything is unproven.',
        '',
        '## Inputs',
        `- Live evidence bundle (includes live PR/issue status and \`repoSnapshots\` git logs): ${evidenceFile}`,
        `- Read-only local repositories: ${repos}`,
        '- Stage 1 (Qwen4 Investigator):',
        '```json',
        JSON.stringify(stage1Value, null, 2),
        '```',
        '- Stage 2 (Qwen4 Adversarial Reviewer):',
        '```json',
        JSON.stringify(stage2Value, null, 2),
        '```',
        `- Required output JSON file: ${outputFile}`,
        '',
        '## Efficiency Rules',
        '- NEVER inspect `.git/` internals or write git-parsing scripts. Use `evidence.json` plus at most 3 targeted source reads to double-check key claims, then write your final JSON immediately.',
        '',
        '## Your Verdict Rules',
        '- `APPROVE_DISMISS`: ONLY when the evidence proves beyond reasonable doubt that dismissing this request loses zero needed human decisions or unresolved work.',
        '- `REJECT_KEEP`: Keep in human inbox (the Qwen4 passes missed a real human need or weak proof).',
        '- `REWRITE_FOR_HUMAN`: Still needs a human, but should be rewritten/cleaned up first.',
        '- `NEEDS_STRONGER_REVIEW`: Ambiguous/high-risk case that should be inspected by a stronger agent or Jess directly.',
        '',
        '## Required Output Schema',
        `Write a single plain JSON object to ${outputFile} (and also print it in a \`\`\`json fence):`,
        '{',
        '  "final": true,',
        `  "verdict": "${STAGE3_VERDICTS.join('" | "')}",`,
        '  "confidence": "high" | "medium" | "low",',
        '  "rationale": "concise independent verification rationale",',
        '  "evidence": [{"source": "file:line or ref", "detail": "verified fact"}],',
        '  "dismiss_message": "clean final reason for wp request dismiss (if APPROVE_DISMISS)",',
        '  "rewrite_notes": "if REWRITE_FOR_HUMAN"',
        '}',
      ].join('\n');
    },

    formatReport(state, summary) {
      const byBucket = (b) =>
        state.order.map((k) => state.items[k]).filter((it) => it && it.bucket === b);

      const lines = [
        `# Waypoint Request Inbox Triage Report`,
        '',
        `- **Status:** ${summary.status} (${summary.done}/${summary.total} finished)`,
        `- **Updated:** ${summary.updatedAt}`,
        '',
        '## Summary Counts',
        '| Bucket | Count | Meaning |',
        '|---|---:|---|',
        `| \`deterministic_dismiss\` | ${summary.counts.deterministic_dismiss || 0} | 100% objective proof (PR merged/closed, exact dupe, canceled issue) |`,
        `| \`verified_dismiss\` | ${summary.counts.verified_dismiss || 0} | Triple-verified dismiss (Qwen4 -> Adversarial Qwen4 -> Cross-family DeepSeek/Muse) |`,
        `| \`agent_can_handle\` | ${summary.counts.agent_can_handle || 0} | Real work an agent should handle (do NOT blindly dismiss before fixing) |`,
        `| \`needs_human_rewrite\` | ${summary.counts.needs_human_rewrite || 0} | Needs human, but poorly filed — flagged for stronger agent to rewrite/refile |`,
        `| \`keep_needs_human\` | ${summary.counts.keep_needs_human || 0} | Legitimate human request — keep as-is |`,
        `| \`pending_cross_verify\` | ${summary.counts.pending_cross_verify || 0} | Passed Qwen4×2; awaiting free DeepSeek/Muse cross-family check |`,
        `| \`escalated\` | ${summary.counts.escalated || 0} | Reviewers disagreed or hit low confidence — hold for stronger review |`,
        `| \`applied_dismiss\` | ${summary.counts.applied_dismiss || 0} | Already dismissed / closed |`,
        `| \`pending\` | ${summary.counts.pending || 0} | Not yet triaged |`,
        '',
      ];

      const section = (title, bucket, fmt) => {
        const list = byBucket(bucket);
        lines.push(`## ${title} (${list.length})`, '');
        if (!list.length) {
          lines.push('_(none)_', '');
          return;
        }
        for (const it of list) lines.push(fmt(it));
        lines.push('');
      };

      section('1. Ready to Dismiss — Deterministic (0-Token Proof)', ITEM_BUCKETS.DETERMINISTIC_DISMISS, (it) =>
        `- **${it.key}** (${it.kind}) — ${it.title}\n  - Proof: ${it.finalReason}`
      );
      section('2. Ready to Dismiss — Triple-Verified (Qwen4 × 2 + Cross-Family)', ITEM_BUCKETS.VERIFIED_DISMISS, (it) =>
        `- **${it.key}** (${it.kind}) — ${it.title}\n  - Reason: ${it.dismissMessage || it.finalReason}`
      );
      section('3. Agent-Solvable Backlog (Dispatch Agents, Do Not Blindly Dismiss)', ITEM_BUCKETS.AGENT_CAN_HANDLE, (it) =>
        `- **${it.key}** (${it.kind}) — ${it.title}\n  - Suggested action: ${it.suggestedAgentAction || it.finalReason}`
      );
      section('4. Needs Human Attention — Flagged for Rewrite/Refiling by Stronger Agent', ITEM_BUCKETS.NEEDS_HUMAN_REWRITE, (it) =>
        `- **${it.key}** (${it.kind}) — ${it.title}\n  - Rewrite notes: ${it.rewriteNotes || it.finalReason}`
      );
      section('5. Keep — Valid Human Requests', ITEM_BUCKETS.KEEP_NEEDS_HUMAN, (it) =>
        `- **${it.key}** (${it.kind}) — ${it.title}\n  - Why keep: ${it.finalReason}`
      );
      section('6. Escalated / Disagreed / Pending Cross-Verify', ITEM_BUCKETS.ESCALATED, (it) =>
        `- **${it.key}** (${it.kind}) — ${it.title}\n  - Notes: ${it.finalReason}`
      );

      return lines.join('\n');
    },

    formatApplyScript(state) {
      const lines = [
        '#!/usr/bin/env bash',
        'set -euo pipefail',
        '# Auto-generated auditable dismissal script (review REPORT.md before running).',
        '',
      ];
      const shQuote = (s) => `'${String(s || '').replaceAll("'", "'\\''")}'`;
      for (const bucket of [ITEM_BUCKETS.DETERMINISTIC_DISMISS, ITEM_BUCKETS.VERIFIED_DISMISS]) {
        const items = state.order.map((k) => state.items[k]).filter((it) => it && it.bucket === bucket);
        lines.push(`# === ${bucket} (${items.length}) ===`);
        for (const it of items) {
          const msg = (it.dismissMessage || it.finalReason || 'Triaged stale/obsolete').slice(0, 240);
          lines.push(`wp request dismiss ${it.key} -m ${shQuote(`[${bucket}] ${msg}`)}`);
        }
        lines.push('');
      }
      return lines.join('\n');
    },

    async applyDismiss(rec, config) {
      const msg = `[${rec.bucket}] ${(rec.dismissMessage || rec.finalReason || 'Triaged stale/obsolete').slice(0, 240)}`;
      try {
        execFileSync(config.wpBin, ['request', 'dismiss', rec.key, '-m', msg], {
          encoding: 'utf8',
          stdio: ['ignore', 'pipe', 'pipe'],
          timeout: 30_000,
        });
        return { ok: true, note: msg };
      } catch (err) {
        return { ok: false, error: (err.stderr || err.message || '').toString().trim().slice(0, 300) };
      }
    },
  };
}
