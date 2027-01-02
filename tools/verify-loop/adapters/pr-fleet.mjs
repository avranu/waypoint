import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { DEFAULT_MODELS } from '../lib/config.mjs';
import { validateFinalEnvelope } from '../lib/contracts.mjs';
import { WORKSPACE_ACCESS } from '../lib/sandbox.mjs';
import { CORE_BUCKETS, resetItemForNewRound } from '../lib/state.mjs';
import { discoverLocalRepos, readWaypointConfig } from './waypoint-requests.mjs';

export { CORE_BUCKETS };

export const PR_FLEET_ADAPTER_BUCKETS = Object.freeze({
  VERIFIED_MANUAL_MERGE: 'verified_manual_merge',
  NUDGE_VERIFIED: 'nudge_verified',
  NEEDS_REARCHITECT: 'needs_rearchitect',
  OVERLAP_SUPERSEDED: 'overlap_superseded',
  BLOCKED_WAITING: 'blocked_waiting',
  STACKED_WAITING_PARENT: 'stacked_waiting_parent',
  HEALTHY_MOVING: 'healthy_moving',
  PENDING_CROSS_VERIFY: 'pending_cross_verify',
  ESCALATED: 'escalated',
});

export const PR_FLEET_BUCKETS = Object.freeze({
  PENDING: CORE_BUCKETS.PENDING,
  DEFERRED: CORE_BUCKETS.DEFERRED,
  CLOSED_EXTERNAL: CORE_BUCKETS.CLOSED_EXTERNAL,
  ...PR_FLEET_ADAPTER_BUCKETS,
});

export const PR_STAGE1_VERDICTS = Object.freeze([
  'manual_merge_candidate',
  'nudge_actionable',
  'needs_architectural_diagnosis',
  'overlap_or_superseded',
  'blocked_waiting_external',
  'healthy_moving',
  'stacked_waiting_parent',
  'unsure_escalate',
]);

export const PR_STAGE2_VERDICTS = Object.freeze([
  'APPROVE',
  'REJECT_DOWNGRADE',
  'RECLASSIFY_NUDGE',
  'ESCALATE',
]);

export const PR_STAGE3_VERDICTS = Object.freeze([
  'APPROVE_VERDICT',
  'DOWNGRADE_TO_NUDGE',
  'REJECT_ESCALATE',
]);

export const CI_TIERS = Object.freeze(['full_green', 'draft_green', 'pending', 'failed', 'none']);

export const NUDGE_KINDS = Object.freeze([
  'arm_or_undraft',
  'resume_babysit',
  'merge_base',
  'resolve_conflicts',
  'fix_ci',
  'address_reviews',
  'unstick_audit',
  'consolidate_overlap',
  'other',
  'none',
]);

const HIGH_IMPACT_STAGE1_VERDICTS = new Set([
  'manual_merge_candidate',
  'nudge_actionable',
  'needs_architectural_diagnosis',
  'overlap_or_superseded',
]);

const NON_PR_PUSH_ONLY_CHECK_RE = /(?:^|[\s/_-])(deploy|release|advisories)(?:$|[\s/_-])/i;
const LOCKFILE_RE = /(?:^|\/)(?:package-lock\.json|pnpm-lock\.yaml|yarn\.lock|bun\.lockb?|go\.sum|Cargo\.lock|poetry\.lock|uv\.lock)$/i;
const MERGES_AFTER_RE = /(?:merges?\s+after|stacked\s+on|behind\s+(?:unsettled\s+)?parent)\s+#(\d+)/gi;
const CROSS_REPO_MERGES_AFTER_RE = /merges?\s+after\s+([A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+#\d+|a\s+pull\s+request\s+in\s+another\s+project)/gi;
const ALLOWLISTED_MANUAL_MERGE_READINESS_RE =
  /^(?:still a draft|waiting for PR overlap reconciliation\b)/i;
const KNOWN_SUBSYSTEM_SOURCES = new Set([
  'evidence.json',
  'fleet-snapshot.json',
  'fleet_snapshot',
  'ci_doctor',
  'ci_status',
  'ci_line',
  'babysit_rounds',
  'readiness',
  'todo',
  'babysit',
  'churn',
  'overlaps',
  'overlap_matrix',
  'stack_graph',
  'git_merge_tree',
  'git_diff',
  'git_plumbing',
  'git_status',
  'guard',
  'server_status',
  'shipping',
  'checks',
  'pr_detail',
  'manual_merge_eligibility',
]);

const BLOCKING_SEVERITIES = new Set(['critical', 'high', 'medium', 'p0', 'p1', 'p2']);

function isLoopbackHost(hostname = '') {
  const h = String(hostname || '').trim().toLowerCase().replace(/^\[|\]$/g, '');
  if (h === 'localhost' || h === '::1') return true;
  if (/^127(?:\.\d{1,3}){3}$/.test(h)) {
    return h.split('.').every((oct) => {
      const n = Number.parseInt(oct, 10);
      return Number.isInteger(n) && n >= 0 && n <= 255;
    });
  }
  return false;
}

export function assertSafeWaypointServerUrl(server) {
  const raw = String(server || '').trim();
  let parsed;
  try {
    parsed = new URL(raw);
  } catch {
    throw new Error(`Invalid Waypoint server URL "${raw}"`);
  }
  if (parsed.protocol === 'https:') {
    return parsed.origin + parsed.pathname.replace(/\/+$/, '');
  }
  if (parsed.protocol === 'http:' && isLoopbackHost(parsed.hostname)) {
    return parsed.origin + parsed.pathname.replace(/\/+$/, '');
  }
  throw new Error(
    `Refusing to send Waypoint bearer token over plaintext ${parsed.protocol} to non-loopback server "${raw}"; use https:// or a loopback http:// URL`
  );
}

async function wpApiGet(wpCfg, apiPath, fetchImpl) {
  assertSafeWaypointServerUrl(wpCfg?.server);
  const impl = fetchImpl || wpCfg.fetchImpl || fetch;
  const res = await impl(`${wpCfg.server}${apiPath}`, {
    method: 'GET',
    headers: { Authorization: `Bearer ${wpCfg.token}` },
    signal: AbortSignal.timeout(25_000),
  });
  if (!res.ok) {
    const text = await res.text().catch((err) => `(body unreadable: ${err?.message || err})`);
    throw new Error(`GET ${apiPath} -> HTTP ${res.status}: ${String(text).slice(0, 200)}`);
  }
  return res.json();
}

async function wpApiGetOptional(wpCfg, apiPath, fetchImpl) {
  try {
    return { ok: true, value: await wpApiGet(wpCfg, apiPath, fetchImpl) };
  } catch (err) {
    return { ok: false, error: String(err?.message || err).slice(0, 240), value: null };
  }
}

function waypointCfgFor(config, fetchImpl) {
  const base = readWaypointConfig(config?.hostHome, config?.env || process.env);
  assertSafeWaypointServerUrl(base.server);
  return { ...base, fetchImpl: fetchImpl || config?.fetchImpl || base.fetchImpl };
}

function parseRepoSlugFromRemoteUrl(url = '') {
  const m = String(url || '').trim().match(/[:/]([A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+?)(?:\.git)?$/);
  return m ? m[1] : '';
}

export function detectCurrentRepoSlug(cwd = process.cwd(), execFn = execFileSync) {
  try {
    const url = execFn('git', ['-C', cwd, 'remote', 'get-url', 'origin'], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'ignore'],
      timeout: 4000,
    }).trim();
    return parseRepoSlugFromRemoteUrl(url);
  } catch {
    return '';
  }
}

export function discoverAllLocalRepos(projectsRoot = '/projects', extraDirs = [], execFn = execFileSync) {
  const map = discoverLocalRepos(projectsRoot);
  for (const dir of extraDirs) {
    if (!dir || !fs.existsSync(dir)) continue;
    try {
      const top = execFn('git', ['-C', dir, 'rev-parse', '--show-toplevel'], {
        encoding: 'utf8',
        stdio: ['ignore', 'pipe', 'ignore'],
        timeout: 4000,
      }).trim();
      if (!top) continue;
      const slug = detectCurrentRepoSlug(top, execFn);
      if (slug) {
        // Prefer the active checkout/worktree when explicitly supplied.
        map.set(slug.toLowerCase(), top);
      }
    } catch {
      // Not a git checkout.
    }
  }
  return map;
}

function runGit(repoPath, args, { timeout = 10_000, execFn = execFileSync } = {}) {
  try {
    const stdout = execFn('git', ['-C', repoPath, ...args], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
      timeout,
      maxBuffer: 16 * 1024 * 1024,
    });
    return { ok: true, stdout: String(stdout || ''), stderr: '', status: 0 };
  } catch (err) {
    return {
      ok: false,
      stdout: String(err?.stdout || ''),
      stderr: err?.stderr !== undefined ? String(err.stderr) : String(err?.message || ''),
      status: typeof err?.status === 'number' ? err.status : 1,
    };
  }
}

function shaMatches(a = '', b = '') {
  const sa = String(a || '').trim().toLowerCase();
  const sb = String(b || '').trim().toLowerCase();
  if (!sa || !sb) return false;
  return sa.startsWith(sb) || sb.startsWith(sa);
}

function resolveDefaultBranch(repoPath, { execFn = execFileSync, noFetch = false, fetchTimeoutMs = 25_000 } = {}) {
  const sym = runGit(repoPath, ['symbolic-ref', '--quiet', '--short', 'refs/remotes/origin/HEAD'], {
    execFn,
  });
  if (sym.ok && sym.stdout.trim()) {
    return { defaultBranch: sym.stdout.trim().replace(/^origin\//, ''), defaultBranchVerified: true };
  }
  if (!noFetch) {
    const lsSym = runGit(repoPath, ['ls-remote', '--symref', 'origin', 'HEAD'], {
      timeout: Math.min(fetchTimeoutMs, 12_000),
      execFn,
    });
    if (lsSym.ok && lsSym.stdout) {
      const m = lsSym.stdout.match(/^ref:\s+refs\/heads\/([^\t\r\n]+)\tHEAD$/m);
      if (m && m[1].trim()) {
        return { defaultBranch: m[1].trim(), defaultBranchVerified: true };
      }
    }
  }
  // Never infer the repository default branch from open PR base_refs (c13186):
  // if authoritative origin/HEAD metadata is unavailable, fall back only to standard
  // names for local plumbing and mark defaultBranchVerified=false so manual merge fails closed.
  for (const cand of ['main', 'master']) {
    if (runGit(repoPath, ['rev-parse', '--verify', '--quiet', `refs/remotes/origin/${cand}`], { execFn }).ok) {
      return { defaultBranch: cand, defaultBranchVerified: false };
    }
  }
  return { defaultBranch: 'main', defaultBranchVerified: false };
}

export function isRawManualMergeCommand(cmd) {
  const s = String(cmd || '');
  return /\bwp\s+pr\s+merge\b/i.test(s) && !/--when-ready\b/i.test(s);
}

const MERGE_TREE_DIAGNOSTIC_RE =
  /^(?:CONFLICT\b|Auto-merging\b|warning:|fatal:|error:|hint:|Command failed:)/i;

export function parseMergeTreeResult(res) {
  if (res?.ok) {
    return { status: 'clean', conflictFiles: [] };
  }
  const rawStdoutLines = String(res?.stdout || '')
    .split(/\r?\n/)
    .map((l) => l.trim());
  const nonEmptyStdout = rawStdoutLines.filter(Boolean);
  const stderrLines = String(res?.stderr || '')
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter((l) => Boolean(l) && !/^Command failed:/i.test(l));
  const lines = [...nonEmptyStdout, ...stderrLines];
  const usageLine = lines.find(
    (l) => /^usage:/i.test(l) || /^git:\s/i.test(l) || /^unknown option\b/i.test(l)
  );
  if (res?.status === 129 || usageLine) {
    return {
      status: 'unknown',
      conflictFiles: [],
      error: (usageLine || lines[0] || 'git merge-tree usage error').slice(0, 200),
    };
  }

  // Honor `git merge-tree --write-tree --name-only` wire format:
  //   <tree-oid>
  //   <conflicted-path-1>
  //   ...
  //   <blank line delimiter>
  //   <informational messages / warnings / CONFLICT lines>
  const files = new Set();
  const headerIdx = rawStdoutLines.findIndex(Boolean);
  const hasTreeHeader =
    headerIdx >= 0 && /^[0-9a-f]{40}(?:[0-9a-f]{24})?$/i.test(rawStdoutLines[headerIdx]);
  if (hasTreeHeader) {
    for (let i = headerIdx + 1; i < rawStdoutLines.length; i++) {
      const line = rawStdoutLines[i];
      if (!line) break; // Section 1 ends at the blank-line delimiter.
      if (MERGE_TREE_DIAGNOSTIC_RE.test(line)) break;
      if (!/^[0-9a-f]{40}(?:[0-9a-f]{24})?$/i.test(line)) {
        files.add(line);
      }
    }
  }
  for (const line of lines) {
    const m =
      line.match(/Merge conflict in\s+(.+)$/i) ||
      line.match(/CONFLICT\s*\([^)]*\):\s*.*?\s+in\s+(.+)$/i);
    if (m) {
      files.add(m[1].trim());
    }
  }
  if (files.size > 0 || lines.some((l) => /^CONFLICT\b|Merge conflict in\b/i.test(l))) {
    return { status: 'conflict', conflictFiles: [...files].slice(0, 30) };
  }
  return { status: 'unknown', conflictFiles: [], error: lines.slice(0, 3).join(' | ').slice(0, 200) };
}

function resolvePrGitRef(repoPath, pr, execFn = execFileSync) {
  const headRef = String(pr.head_ref || '').trim();
  const headSha = String(pr.head_sha || '').trim();
  if (headRef) {
    const r = runGit(repoPath, ['rev-parse', '--verify', '--quiet', `refs/remotes/origin/${headRef}^{commit}`], {
      execFn,
    });
    if (r.ok && r.stdout.trim()) {
      const resolved = r.stdout.trim();
      return {
        ref: `origin/${headRef}`,
        resolvedSha: resolved,
        refAvailable: true,
        refMatchesHeadSha: !headSha || resolved.toLowerCase().startsWith(headSha.toLowerCase()) || headSha.toLowerCase().startsWith(resolved.toLowerCase()),
      };
    }
  }
  if (headSha) {
    const r = runGit(repoPath, ['rev-parse', '--verify', '--quiet', `${headSha}^{commit}`], { execFn });
    if (r.ok && r.stdout.trim()) {
      return {
        ref: r.stdout.trim(),
        resolvedSha: r.stdout.trim(),
        refAvailable: true,
        refMatchesHeadSha: true,
      };
    }
  }
  return { ref: '', resolvedSha: '', refAvailable: false, refMatchesHeadSha: false };
}

/**
 * Runs strictly read-only git plumbing against a local repository checkout to compute
 * exact ahead/behind, merge-tree conflict status, changed files, already-on-main
 * empty-diff proof, git ancestry stacking, and pairwise sibling conflict detection.
 */
export function collectRepoGitPlumbing(
  repoPath,
  pulls = [],
  { noFetch = false, fetchTimeoutMs = 25_000, maxPairwiseMergeChecks = 60, execFn = execFileSync } = {}
) {
  if (!repoPath || !fs.existsSync(repoPath)) {
    return {
      repoPath: repoPath || '',
      available: false,
      defaultBranch: 'main',
      defaultBranchVerified: false,
      originDefaultSha: '',
      gitFetched: false,
      gitFetchError: 'Local repository checkout not found',
      byPrNumber: {},
      pairwiseOverlaps: [],
    };
  }

  let { defaultBranch, defaultBranchVerified } = resolveDefaultBranch(repoPath, {
    execFn,
    noFetch,
    fetchTimeoutMs,
  });
  let gitFetched = false;
  let gitFetchError = '';

  if (!noFetch) {
    const refsToFetch = new Set([defaultBranch]);
    for (const pr of pulls) {
      if (pr.base_ref) refsToFetch.add(pr.base_ref);
      if (pr.head_ref) refsToFetch.add(pr.head_ref);
    }
    const fallbackDefault = () =>
      runGit(
        repoPath,
        [
          'fetch',
          '-q',
          '--no-tags',
          'origin',
          `+refs/heads/${defaultBranch}:refs/remotes/origin/${defaultBranch}`,
        ],
        { timeout: Math.min(fetchTimeoutMs, 12_000), execFn }
      );
    const lsRemote = runGit(repoPath, ['ls-remote', '--heads', 'origin'], {
      timeout: fetchTimeoutMs,
      execFn,
    });
    const remoteHeads = new Set();
    if (lsRemote.ok) {
      for (const line of lsRemote.stdout.split('\n')) {
        const m = line.trim().match(/^[0-9a-f]+\trefs\/heads\/(.+)$/i);
        if (m) remoteHeads.add(m[1]);
      }
    }
    if (!lsRemote.ok) {
      fallbackDefault();
      gitFetched = false;
      gitFetchError = (lsRemote.stderr || lsRemote.stdout || 'git ls-remote failed').trim().slice(0, 220);
    } else {
      const refspecs = [...refsToFetch]
        .filter((br) => remoteHeads.has(br))
        .map((br) => `+refs/heads/${br}:refs/remotes/origin/${br}`);
      let fetchFailed = false;
      let batchError = '';
      for (let i = 0; i < refspecs.length; i += 80) {
        const chunk = refspecs.slice(i, i + 80);
        const fr = runGit(repoPath, ['fetch', '-q', '--no-tags', 'origin', ...chunk], {
          timeout: fetchTimeoutMs,
          execFn,
        });
        if (!fr.ok) {
          fetchFailed = true;
          batchError = (fr.stderr || fr.stdout || 'git fetch failed').trim().slice(0, 220);
          break;
        }
      }
      if (!fetchFailed) {
        gitFetched = true;
      } else {
        fallbackDefault();
        gitFetched = false;
        gitFetchError = batchError;
      }
    }
    const reResolved = resolveDefaultBranch(repoPath, { execFn, noFetch, fetchTimeoutMs });
    defaultBranch = reResolved.defaultBranch;
    defaultBranchVerified = reResolved.defaultBranchVerified;
  }

  const defRef = `origin/${defaultBranch}`;
  const defRev = runGit(repoPath, ['rev-parse', '--verify', '--quiet', `${defRef}^{commit}`], { execFn });
  const originDefaultSha = defRev.ok ? defRev.stdout.trim() : '';

  const byPrNumber = {};
  const resolvedRefs = new Map();

  for (const pr of pulls) {
    const num = Number(pr.number);
    const prRefInfo = resolvePrGitRef(repoPath, pr, execFn);
    const entry = {
      number: num,
      defaultBranch,
      defaultBranchVerified,
      originDefaultSha,
      baseRef: pr.base_ref || defaultBranch,
      headRef: pr.head_ref || '',
      expectedHeadSha: pr.head_sha || '',
      refAvailable: prRefInfo.refAvailable,
      resolvedSha: prRefInfo.resolvedSha,
      refMatchesHeadSha: prRefInfo.refMatchesHeadSha,
      aheadDefault: null,
      behindDefault: null,
      aheadBase: null,
      behindBase: null,
      mergeDefault: { status: 'unknown', conflictFiles: [] },
      mergeBase: { status: 'unknown', conflictFiles: [] },
      changedFiles: [],
      changedFilesTotal: 0,
      nonLockChangedFiles: [],
      emptyDiffVsDefault: false,
      allCommitsAlreadyOnDefault: false,
      gitAncestryParents: [],
    };

    if (prRefInfo.refAvailable && originDefaultSha) {
      resolvedRefs.set(num, prRefInfo.ref);

      const ab = runGit(repoPath, ['rev-list', '--left-right', '--count', `${defRef}...${prRefInfo.ref}`], {
        execFn,
      });
      if (ab.ok) {
        const parts = ab.stdout.trim().split(/\s+/);
        if (parts.length >= 2) {
          entry.behindDefault = Number.parseInt(parts[0], 10);
          entry.aheadDefault = Number.parseInt(parts[1], 10);
        }
      }

      if (entry.behindDefault === 0) {
        entry.mergeDefault = { status: 'up_to_date', conflictFiles: [] };
      } else {
        const mt = runGit(repoPath, ['merge-tree', '--write-tree', '--name-only', defRef, prRefInfo.ref], {
          execFn,
        });
        entry.mergeDefault = parseMergeTreeResult(mt);
      }

      const diffNames = runGit(repoPath, ['diff', '--name-only', `${defRef}...${prRefInfo.ref}`], { execFn });
      if (diffNames.ok) {
        const allFiles = diffNames.stdout
          .split('\n')
          .map((s) => s.trim())
          .filter(Boolean);
        entry.changedFilesTotal = allFiles.length;
        entry.changedFiles = allFiles.slice(0, 200);
        // Keep full non-lockfile list for accurate pairwise intersection (never persisted into evidence.json).
        entry.nonLockChangedFiles = allFiles.filter((f) => !LOCKFILE_RE.test(f));
      }

      // Check whether the PR produces zero net diff relative to origin/<default>.
      if (entry.refMatchesHeadSha && entry.changedFilesTotal === 0) {
        if (entry.aheadDefault === 0) {
          entry.emptyDiffVsDefault = true;
          entry.allCommitsAlreadyOnDefault = true;
        } else if (entry.aheadDefault > 0) {
          // Verify via `git cherry` or two-dot diff after merge-tree when behind > 0.
          const cherry = runGit(repoPath, ['cherry', defRef, prRefInfo.ref], { execFn });
          if (cherry.ok) {
            const cLines = cherry.stdout
              .split('\n')
              .map((l) => l.trim())
              .filter(Boolean);
            if (cLines.length > 0 && cLines.every((l) => l.startsWith('-'))) {
              entry.emptyDiffVsDefault = true;
              entry.allCommitsAlreadyOnDefault = true;
            }
          }
        }
      } else if (entry.refMatchesHeadSha && entry.aheadDefault > 0 && entry.mergeDefault.status === 'clean') {
        // Also detect cherry-picked/equivalent changes already landed on origin/main:
        // if `git cherry origin/main <head>` shows EVERY commit has '-' AND the merged tree equals origin/main's tree!
        const cherry = runGit(repoPath, ['cherry', defRef, prRefInfo.ref], { execFn });
        if (cherry.ok) {
          const cLines = cherry.stdout
            .split('\n')
            .map((l) => l.trim())
            .filter(Boolean);
          if (cLines.length > 0 && cLines.every((l) => l.startsWith('-'))) {
            const mtTree = runGit(repoPath, ['merge-tree', '--write-tree', defRef, prRefInfo.ref], { execFn });
            const mainTree = runGit(repoPath, ['rev-parse', `${defRef}^{tree}`], { execFn });
            if (
              mtTree.ok &&
              mainTree.ok &&
              mtTree.stdout.trim().split('\n')[0]?.trim() === mainTree.stdout.trim()
            ) {
              entry.emptyDiffVsDefault = true;
              entry.allCommitsAlreadyOnDefault = true;
            }
          }
        }
      }

      if (pr.base_ref && pr.base_ref !== defaultBranch) {
        const baseRefTarget = `origin/${pr.base_ref}`;
        const baseExists = runGit(repoPath, ['rev-parse', '--verify', '--quiet', `${baseRefTarget}^{commit}`], {
          execFn,
        });
        if (baseExists.ok) {
          const abBase = runGit(
            repoPath,
            ['rev-list', '--left-right', '--count', `${baseRefTarget}...${prRefInfo.ref}`],
            { execFn }
          );
          if (abBase.ok) {
            const parts = abBase.stdout.trim().split(/\s+/);
            if (parts.length >= 2) {
              entry.behindBase = Number.parseInt(parts[0], 10);
              entry.aheadBase = Number.parseInt(parts[1], 10);
            }
          }
          if (entry.behindBase === 0) {
            entry.mergeBase = { status: 'up_to_date', conflictFiles: [] };
          } else {
            const mtBase = runGit(
              repoPath,
              ['merge-tree', '--write-tree', '--name-only', baseRefTarget, prRefInfo.ref],
              { execFn }
            );
            entry.mergeBase = parseMergeTreeResult(mtBase);
          }
        }
      }
    }

    byPrNumber[num] = entry;
  }

  // Git ancestry stacking detection: PR Q is an ancestor of PR P (both ahead of default).
  const prNums = pulls.map((p) => Number(p.number)).filter((n) => resolvedRefs.has(n));
  for (const childNum of prNums) {
    const childEntry = byPrNumber[childNum];
    const childRef = resolvedRefs.get(childNum);
    if (!childEntry || !childRef || !(childEntry.aheadDefault > 0)) continue;
    for (const candParentNum of prNums) {
      if (candParentNum === childNum) continue;
      const parentEntry = byPrNumber[candParentNum];
      const parentRef = resolvedRefs.get(candParentNum);
      if (!parentEntry || !parentRef || !(parentEntry.aheadDefault > 0)) continue;
      if (parentEntry.resolvedSha && parentEntry.resolvedSha === childEntry.resolvedSha) continue;
      if (parentEntry.aheadDefault >= childEntry.aheadDefault) continue;
      const anc = runGit(repoPath, ['merge-base', '--is-ancestor', parentRef, childRef], { execFn });
      if (anc.ok) {
        childEntry.gitAncestryParents.push(candParentNum);
      }
    }
  }

  // Pairwise shared-file overlap + merge-tree conflict detection (excluding
  // parent<->child stacked pairs, which are intentionally layered rather than competing overlaps).
  const headRefByNum = new Map(pulls.map((p) => [Number(p.number), String(p.head_ref || '')]));
  const baseRefByNum = new Map(pulls.map((p) => [Number(p.number), String(p.base_ref || '')]));
  const isStackedPair = (aNum, bNum) => {
    const aEntry = byPrNumber[aNum];
    const bEntry = byPrNumber[bNum];
    if (aEntry?.gitAncestryParents?.includes(bNum) || bEntry?.gitAncestryParents?.includes(aNum)) return true;
    const aHead = headRefByNum.get(aNum);
    const bHead = headRefByNum.get(bNum);
    if (aHead && baseRefByNum.get(bNum) === aHead) return true;
    if (bHead && baseRefByNum.get(aNum) === bHead) return true;
    return false;
  };
  const pairwiseOverlaps = [];
  let mergeChecksRun = 0;
  for (let i = 0; i < prNums.length; i++) {
    const aNum = prNums[i];
    const aEntry = byPrNumber[aNum];
    if (!aEntry || aEntry.nonLockChangedFiles.length === 0) continue;
    const aSet = new Set(aEntry.nonLockChangedFiles);
    for (let j = i + 1; j < prNums.length; j++) {
      const bNum = prNums[j];
      if (isStackedPair(aNum, bNum)) continue;
      const bEntry = byPrNumber[bNum];
      if (!bEntry || bEntry.nonLockChangedFiles.length === 0) continue;
      const shared = bEntry.nonLockChangedFiles.filter((f) => aSet.has(f));
      if (shared.length === 0) continue;
      let mergeStatus = 'unchecked';
      let conflictFiles = [];
      if (mergeChecksRun < maxPairwiseMergeChecks) {
        mergeChecksRun++;
        const mt = runGit(
          repoPath,
          ['merge-tree', '--write-tree', '--name-only', resolvedRefs.get(aNum), resolvedRefs.get(bNum)],
          { execFn }
        );
        const parsed = parseMergeTreeResult(mt);
        mergeStatus = parsed.status;
        conflictFiles = parsed.conflictFiles;
      }
      pairwiseOverlaps.push({
        low: Math.min(aNum, bNum),
        high: Math.max(aNum, bNum),
        sharedFiles: shared.slice(0, 30),
        sharedCount: shared.length,
        mergeStatus,
        conflictFiles,
      });
    }
  }

  return {
    repoPath,
    available: true,
    defaultBranch,
    defaultBranchVerified,
    originDefaultSha,
    gitFetched,
    gitFetchError,
    byPrNumber,
    pairwiseOverlaps,
    pairwiseMergeChecksRun: mergeChecksRun,
    pairwiseMergeChecksCap: maxPairwiseMergeChecks,
    pairwiseMergeCapReached:
      mergeChecksRun >= maxPairwiseMergeChecks &&
      pairwiseOverlaps.some((p) => p.mergeStatus === 'unchecked'),
  };
}

export function extractMergesAfter(
  waitText = '',
  readinessReasons = [],
  overlaps = [],
  mergeAfter = [],
  { repo = '' } = {}
) {
  const parents = new Set();
  const repoLower = String(repo || '').trim().toLowerCase();
  for (const ma of Array.isArray(mergeAfter) ? mergeAfter : []) {
    if (!ma || typeof ma !== 'object') continue;
    const st = String(ma.state || '').toLowerCase();
    if (st === 'merged' || st === 'closed') continue;
    const maRepo = String(ma.repo || '').trim().toLowerCase();
    if (repoLower && maRepo && maRepo !== repoLower) continue;
    const n = Number(ma.number);
    if (Number.isInteger(n) && n > 0) parents.add(n);
  }
  const texts = [String(waitText || ''), ...(Array.isArray(readinessReasons) ? readinessReasons.map(String) : [])];
  for (const t of texts) {
    for (const m of t.matchAll(MERGES_AFTER_RE)) {
      const n = Number.parseInt(m[1], 10);
      if (n > 0) parents.add(n);
    }
  }
  for (const ov of Array.isArray(overlaps) ? overlaps : []) {
    if (!ov || typeof ov !== 'object') continue;
    const dec = ov.decision && typeof ov.decision === 'object' ? ov.decision : null;
    if ((ov.action === 'stack' || ov.action === 'order') && dec?.parent_pr_number > 0) {
      parents.add(Number(dec.parent_pr_number));
    }
  }
  return [...parents].sort((a, b) => a - b);
}

export function extractExternalMergesAfter(
  waitText = '',
  readinessReasons = [],
  mergeAfter = [],
  { repo = '' } = {}
) {
  const ext = new Set();
  const repoLower = String(repo || '').trim().toLowerCase();
  for (const ma of Array.isArray(mergeAfter) ? mergeAfter : []) {
    if (!ma || typeof ma !== 'object') continue;
    const st = String(ma.state || '').toLowerCase();
    if (st === 'merged' || st === 'closed') continue;
    const maRepo = String(ma.repo || '').trim();
    const n = Number(ma.number);
    if (repoLower && maRepo && maRepo.toLowerCase() !== repoLower && Number.isInteger(n) && n > 0) {
      ext.add(`${maRepo}#${n}`);
    }
  }
  const texts = [String(waitText || ''), ...(Array.isArray(readinessReasons) ? readinessReasons.map(String) : [])];
  for (const t of texts) {
    for (const m of t.matchAll(CROSS_REPO_MERGES_AFTER_RE)) {
      const ref = String(m[1] || '').trim();
      if (!ref) continue;
      if (repoLower && ref.toLowerCase().startsWith(`${repoLower}#`)) continue;
      ext.add(ref);
    }
  }
  return [...ext].sort();
}

/**
 * Classifies CI checks into an explicit tier (`full_green | draft_green | pending | failed | none`)
 * so no LLM can misreport draft-tier green as full-tier green.
 */
export function classifyChecks(prDetail = {}, todo = {}) {
  const checks = Array.isArray(prDetail?.shipping?.checks) ? prDetail.shipping.checks : [];
  const todoChecks = Array.isArray(todo?.checks) ? todo.checks : [];
  const passed = [];
  const skipped = [];
  const failed = [];
  const pending = [];

  for (const c of checks) {
    const name = String(c.name || '').trim() || 'unnamed';
    const st = String(c.state || '').toLowerCase();
    const desc = String(c.description || '');
    if (st === 'failure' || st === 'failed' || st === 'error' || st === 'cancelled' || st === 'canceled') {
      failed.push({ name, state: st, description: desc.slice(0, 180), url: c.url || '' });
    } else if (st === 'pending' || st === 'running' || st === 'queued' || st === 'in_progress') {
      pending.push({ name, state: st, description: desc.slice(0, 180), url: c.url || '' });
    } else if (st === 'skipped' || (st === 'success' && /\bskipped\b/i.test(desc))) {
      skipped.push({ name, state: st, description: desc.slice(0, 180) });
    } else if (st === 'success' || st === 'passed' || st === 'neutral') {
      passed.push({ name, state: st, description: desc.slice(0, 180) });
    } else {
      pending.push({ name, state: st || 'unknown', description: desc.slice(0, 180), url: c.url || '' });
    }
  }

  const NON_FAILING_TODO_STATES = new Set([
    'success',
    'passed',
    'neutral',
    'skipped',
    'pending',
    'running',
    'queued',
    'in_progress',
  ]);
  for (const tc of todoChecks) {
    if (!tc || typeof tc !== 'object') continue;
    const name = String(tc.name || tc.check || '').trim() || 'unnamed';
    const todoState = String(tc.state || '').trim().toLowerCase();
    if (todoState && NON_FAILING_TODO_STATES.has(todoState)) continue;
    if (!failed.some((f) => f.name === name)) {
      failed.push({
        name,
        state: String(tc.state || 'failed'),
        description: String(tc.summary || tc.description || tc.excerpt || '').slice(0, 240),
        url: tc.url || '',
      });
    }
  }

  const summaryCi = String(prDetail?.ci || '').toLowerCase();
  const isDraft = String(prDetail?.state || '').toLowerCase() === 'draft';
  // On open PRs, any skipped check OTHER than push-only deploy/release/advisories jobs
  // indicates full-tier CI did not completely run (demote to draft_green).
  const fullTierSkipped = skipped.some((c) => !NON_PR_PUSH_ONLY_CHECK_RE.test(c.name));

  let ciTier = 'none';
  if (failed.length > 0 || summaryCi === 'failed' || summaryCi === 'failure' || summaryCi === 'error') {
    ciTier = 'failed';
  } else if (pending.length > 0 || summaryCi === 'pending' || summaryCi === 'running') {
    ciTier = 'pending';
  } else if (passed.length > 0) {
    ciTier = isDraft || fullTierSkipped ? 'draft_green' : 'full_green';
  } else {
    // 0 checks reported in shipping.checks -> fail closed as 'none' even if cached summaryCi says 'passed'.
    ciTier = 'none';
  }

  return {
    ciTier,
    summaryCi: summaryCi || 'unknown',
    isDraft,
    totalChecks: checks.length,
    passedCount: passed.length,
    skippedCount: skipped.length,
    failedCount: failed.length,
    pendingCount: pending.length,
    fullTierSkipped,
    failedChecks: failed.slice(0, 15),
    pendingChecks: pending.slice(0, 15),
    skippedChecks: skipped.slice(0, 15),
    passedChecks: passed.slice(0, 25).map((c) => c.name),
  };
}

/**
 * Separates live actionable comments & current-head open findings from stale pre-head rows.
 */
export function classifyOpenFindings(prDetail = {}, todo = {}) {
  const headSha = String(prDetail?.head_sha || '').toLowerCase();
  const todoComments = (Array.isArray(todo?.comments) ? todo.comments : []).map((c) => ({
    id: String(c.id || ''),
    author: String(c.author || ''),
    bot: Boolean(c.bot),
    path: String(c.path || ''),
    line: Number(c.line) || 0,
    excerpt: String(c.body || '').replace(/\s+/g, ' ').trim().slice(0, 280),
  }));

  const todoFindings = (Array.isArray(todo?.findings) ? todo.findings : []).map((f) => ({
    id: String(f.id || ''),
    title: String(f.title || '').slice(0, 160),
    path: String(f.path || ''),
    line: Number(f.line) || 0,
    severity: String(f.severity || '').toLowerCase(),
    footprint: Boolean(f.footprint),
    unchecked: Boolean(f.unchecked),
    problem: String(f.problem || '').replace(/\s+/g, ' ').trim().slice(0, 280),
  }));

  const shippingFindings = Array.isArray(prDetail?.shipping?.findings) ? prDetail.shipping.findings : [];
  const currentHeadOpenFindings = [];
  const stalePreHeadOpenFindings = [];
  for (const f of shippingFindings) {
    if (String(f.state || '').toLowerCase() !== 'open') continue;
    const fSha = String(f.head_sha || '').toLowerCase();
    const row = {
      id: String(f.id || ''),
      severity: String(f.severity || '').toLowerCase(),
      path: String(f.path || ''),
      line: Number(f.line) || 0,
      headSha: fSha.slice(0, 7),
      claim: String(f.claim || '').replace(/\s+/g, ' ').trim().slice(0, 240),
    };
    const sameHead = !headSha || !fSha || fSha.startsWith(headSha) || headSha.startsWith(fSha);
    if (sameHead) {
      currentHeadOpenFindings.push(row);
    } else {
      stalePreHeadOpenFindings.push(row);
    }
  }

  // Deduplicate blocking findings across `todo.findings` and current-head `shipping.findings`
  // using ONE canonical key and shared severity/footprint/unchecked predicate (7660.6 / c13307).
  const canonicalFindingKey = (f) => {
    const id = String(f.id || '').trim().toLowerCase();
    if (id) return `id:${id}`;
    const loc = `${String(f.path || '').trim()}:${Number(f.line) || 0}`;
    const desc = String(f.title || f.claim || '').trim().toLowerCase().slice(0, 80);
    return `loc:${loc}:${desc}`;
  };
  const blockingIds = new Set();
  for (const f of todoFindings) {
    if (!f.unchecked && (f.footprint || BLOCKING_SEVERITIES.has(f.severity))) {
      blockingIds.add(canonicalFindingKey(f));
    }
  }
  for (const f of currentHeadOpenFindings) {
    if (BLOCKING_SEVERITIES.has(f.severity)) {
      blockingIds.add(canonicalFindingKey(f));
    }
  }

  return {
    todoCommentsCount: todoComments.length,
    todoComments: todoComments.slice(0, 25),
    todoFindingsCount: todoFindings.length,
    todoFindings: todoFindings.slice(0, 25),
    currentHeadOpenFindingsCount: currentHeadOpenFindings.length,
    currentHeadOpenFindings: currentHeadOpenFindings.slice(0, 25),
    stalePreHeadOpenFindingsCount: stalePreHeadOpenFindings.length,
    stalePreHeadOpenFindings: stalePreHeadOpenFindings.slice(0, 15),
    blockingOpenFindingsCount: blockingIds.size,
  };
}

/**
 * Builds deterministic stacking DAG and overlap clusters per repository.
 */
export function buildStackingAndOverlapGraph(
  pulls = [],
  gitPlumbingByRepo = {},
  lineInfoByKey = new Map(),
  overlapsByKey = new Map()
) {
  const byRepo = new Map();
  for (const p of pulls) {
    const repo = String(p.repo || '');
    if (!byRepo.has(repo)) byRepo.set(repo, []);
    byRepo.get(repo).push(p);
  }

  const stackByKey = {};
  const overlapClustersByRepo = {};

  for (const [repo, repoPulls] of byRepo.entries()) {
    const plumbing = gitPlumbingByRepo[repo.toLowerCase()] || null;
    const defaultBranch = plumbing?.defaultBranch || 'main';
    const defaultBranchVerified = plumbing ? plumbing.defaultBranchVerified !== false : true;
    const byHeadRef = new Map();
    const byNum = new Map();
    for (const p of repoPulls) {
      byNum.set(Number(p.number), p);
      if (p.head_ref) byHeadRef.set(p.head_ref, Number(p.number));
    }

    const parentsMap = new Map();
    const childrenMap = new Map();
    for (const p of repoPulls) {
      parentsMap.set(Number(p.number), {
        baseParent: null,
        mergesAfterParents: [],
        gitAncestryParents: [],
      });
      childrenMap.set(Number(p.number), new Set());
    }

    for (const p of repoPulls) {
      const num = Number(p.number);
      const key = `${repo}#${num}`;
      const info = parentsMap.get(num);

      if (p.base_ref && p.base_ref !== defaultBranch && byHeadRef.has(p.base_ref)) {
        const parentNum = byHeadRef.get(p.base_ref);
        if (parentNum !== num) info.baseParent = parentNum;
      }

      const lineInfo = lineInfoByKey.get(key) || null;
      const ovs = overlapsByKey.get(key) || [];
      const mergesAfter = extractMergesAfter(
        lineInfo?.wait || '',
        lineInfo?.readinessReasons || [],
        ovs,
        p.merge_after,
        { repo }
      ).filter((n) => n !== num && byNum.has(n));
      info.mergesAfterParents = mergesAfter;

      const gitEntry = plumbing?.byPrNumber?.[num] || null;
      if (Array.isArray(gitEntry?.gitAncestryParents)) {
        info.gitAncestryParents = gitEntry.gitAncestryParents.filter((n) => n !== num && byNum.has(n));
      }

      const allParents = new Set([
        ...(info.baseParent ? [info.baseParent] : []),
        ...info.mergesAfterParents,
        ...info.gitAncestryParents,
      ]);
      for (const par of allParents) {
        childrenMap.get(par)?.add(num);
      }
    }

    const depthMemo = new Map();
    const computeDepth = (num, visiting = new Set()) => {
      if (depthMemo.has(num)) return depthMemo.get(num);
      if (visiting.has(num)) return 1;
      visiting.add(num);
      const info = parentsMap.get(num);
      const p = byNum.get(num);
      const parents = [
        ...(info?.baseParent ? [info.baseParent] : []),
        ...(info?.mergesAfterParents || []),
        ...(info?.gitAncestryParents || []),
      ];
      let d = 0;
      if (parents.length > 0) {
        d = 1 + Math.max(...parents.map((par) => computeDepth(par, visiting)));
      } else if (p?.base_ref && p.base_ref !== defaultBranch) {
        d = 1;
      }
      visiting.delete(num);
      depthMemo.set(num, d);
      return d;
    };

    for (const p of repoPulls) {
      const num = Number(p.number);
      const key = `${repo}#${num}`;
      const info = parentsMap.get(num);
      const allParents = [
        ...new Set([
          ...(info.baseParent ? [info.baseParent] : []),
          ...info.mergesAfterParents,
          ...info.gitAncestryParents,
        ]),
      ].sort((a, b) => a - b);
      const blocksPRs = [...(childrenMap.get(num) || [])].sort((a, b) => a - b);
      const baseIsDefault = !p.base_ref || p.base_ref === defaultBranch;
      stackByKey[key] = {
        defaultBranch,
        defaultBranchVerified,
        baseRef: p.base_ref || defaultBranch,
        baseIsDefault,
        baseParent: info.baseParent,
        mergesAfterParents: info.mergesAfterParents,
        gitAncestryParents: info.gitAncestryParents,
        allParents,
        blocksPRs,
        stackDepth: computeDepth(num),
        isStacked: !baseIsDefault || allParents.length > 0,
      };
    }

    // Build overlap clusters for this repo from git plumbing pairwise overlaps.
    const pairs = Array.isArray(plumbing?.pairwiseOverlaps) ? plumbing.pairwiseOverlaps : [];
    const adj = new Map();
    for (const pair of pairs) {
      if (!adj.has(pair.low)) adj.set(pair.low, []);
      if (!adj.has(pair.high)) adj.set(pair.high, []);
      adj.get(pair.low).push(pair.high);
      adj.get(pair.high).push(pair.low);
    }
    const visited = new Set();
    const clusters = [];
    for (const start of [...adj.keys()].sort((a, b) => a - b)) {
      if (visited.has(start)) continue;
      const comp = [];
      const q = [start];
      visited.add(start);
      while (q.length > 0) {
        const cur = q.shift();
        comp.push(cur);
        for (const nxt of adj.get(cur) || []) {
          if (!visited.has(nxt)) {
            visited.add(nxt);
            q.push(nxt);
          }
        }
      }
      comp.sort((a, b) => a - b);
      const compSet = new Set(comp);
      const compPairs = pairs.filter((pair) => compSet.has(pair.low) && compSet.has(pair.high));
      const allSharedFiles = [...new Set(compPairs.flatMap((pair) => pair.sharedFiles))].slice(0, 25);
      const conflictPairs = compPairs.filter((pair) => pair.mergeStatus === 'conflict');
      const uncheckedPairs = compPairs.filter((pair) => pair.mergeStatus === 'unchecked' || pair.mergeStatus === 'unknown');
      clusters.push({
        prs: comp,
        sharedFiles: allSharedFiles,
        pairCount: compPairs.length,
        conflictPairCount: conflictPairs.length,
        uncheckedPairCount: uncheckedPairs.length,
        pairs: compPairs,
      });
    }
    overlapClustersByRepo[repo] = clusters;
  }

  return { stackByKey, overlapClustersByRepo };
}

function isReviewGateBlocking(ev = {}) {
  const gate = ev.reviewGate || null;
  if (!gate?.enabled) return false;
  const headSha = String(ev.pr?.headSha || '');
  if (gate.state !== 'success') return true;
  if ((gate.open || 0) > 0) return true;
  if (gate.sha && headSha && !shaMatches(gate.sha, headSha)) return true;
  return false;
}

function blockingReadinessReasons(ev = {}, { allowStackWait = false } = {}) {
  const reasons = Array.isArray(ev.readiness?.reasons) ? ev.readiness.reasons : [];
  const blocking = [];
  for (const r of reasons) {
    const rs = String(r || '').trim();
    if (!rs) continue;
    if (ALLOWLISTED_MANUAL_MERGE_READINESS_RE.test(rs)) continue;
    if (allowStackWait && /^(?:merges?\s+after\b|stacked\s+on\b)/i.test(rs)) continue;
    blocking.push(rs.slice(0, 180));
  }
  return blocking;
}

function blockingActiveHolds(ev = {}, { allowStackWait = false } = {}) {
  const holds = Array.isArray(ev.holds) ? ev.holds : [];
  const blocking = [];
  for (const h of holds) {
    if (!h || h.until) continue;
    const what = String(h.what || '').trim();
    if (!what) continue;
    if (ALLOWLISTED_MANUAL_MERGE_READINESS_RE.test(what)) continue;
    if (allowStackWait && /^(?:merges?\s+after\b|stacked\s+on\b)/i.test(what)) continue;
    blocking.push(what.slice(0, 180));
  }
  return blocking;
}

function requiredFetchErrors(ev = {}) {
  const fe = ev.fetchErrors && typeof ev.fetchErrors === 'object' ? ev.fetchErrors : {};
  const errs = [];
  for (const k of ['readiness', 'todo', 'churn', 'overlaps']) {
    if (fe[k]) errs.push(`${k}: ${String(fe[k]).slice(0, 120)}`);
  }
  return errs;
}

/**
 * Shared fail-closed predicate for whether a PR has ANY own failure, conflict,
 * open review/audit blocker, churn hold, review-gate blocker, or incomplete fetch.
 */
export function hasOwnPrFailure(ev = {}, { allowStackWait = false } = {}) {
  const pr = ev.pr || {};
  const checks = ev.checks || {};
  const openItems = ev.openItems || {};
  const git = ev.git || {};
  const churn = ev.churn || {};

  if (requiredFetchErrors(ev).length > 0) return true;
  if (pr.supersededAt) return true;
  if (checks.ciTier === 'failed') return true;
  if (ev.todo?.conflict === true || pr.mergeable === false) return true;
  if (git.mergeDefault?.status === 'conflict' || git.mergeBase?.status === 'conflict') return true;
  if ((openItems.todoCommentsCount || 0) > 0 || (openItems.blockingOpenFindingsCount || 0) > 0) return true;
  if (isReviewGateBlocking(ev)) return true;
  if (churn.holdActive === true || churn.tripped === true) return true;
  if (blockingReadinessReasons(ev, { allowStackWait }).length > 0) return true;
  if (blockingActiveHolds(ev, { allowStackWait }).length > 0) return true;
  return false;
}

/**
 * Normalizes a Waypoint SupersededRef object ({ pr_id, repo, number, apart }) or legacy string
 * into display text and structured PR reference (matching internal/core/pulls.go:formatSupersededBy).
 */
function parseSupersededRef(rawRef, ownRepo = '') {
  const ownLower = String(ownRepo || '').trim().toLowerCase();
  if (rawRef && typeof rawRef === 'object') {
    if (rawRef.apart) {
      return { text: 'another pull request', apart: true, repo: '', number: 0 };
    }
    const num = Number(rawRef.number);
    const repo = String(rawRef.repo || '').trim();
    if (!Number.isInteger(num) || num <= 0) return null;
    const isSameRepo = !repo || (ownLower && repo.toLowerCase() === ownLower);
    return {
      text: isSameRepo ? `#${num}` : `${repo}#${num}`,
      apart: false,
      repo: isSameRepo ? ownRepo || repo : repo,
      number: num,
    };
  }
  const s = String(rawRef || '').trim();
  if (!s) return null;
  const rq = s.match(/^([A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+)#(\d+)$/i);
  if (rq) {
    const repo = rq[1];
    const num = Number.parseInt(rq[2], 10);
    const isSameRepo = Boolean(ownLower && repo.toLowerCase() === ownLower);
    return {
      text: isSameRepo ? `#${num}` : `${repo}#${num}`,
      apart: false,
      repo,
      number: num,
    };
  }
  const bare = s.match(/^#?(\d+)$/);
  if (bare) {
    const num = Number.parseInt(bare[1], 10);
    return { text: `#${num}`, apart: false, repo: ownRepo, number: num };
  }
  return { text: s, apart: false, repo: '', number: 0 };
}

function formatSupersededByText(refs = [], ownRepo = '') {
  if (!Array.isArray(refs) || refs.length === 0) return '';
  const parts = [];
  let apartAdded = false;
  for (const r of refs) {
    const parsed = parseSupersededRef(r, ownRepo);
    if (!parsed) continue;
    if (parsed.apart) {
      if (!apartAdded) {
        parts.push('another pull request');
        apartAdded = true;
      }
      continue;
    }
    parts.push(parsed.text);
  }
  return parts.join(', ');
}

/**
 * FAIL-CLOSED deterministic hard gate for manual merge eligibility.
 * No LLM stage is permitted to promote a PR to `verified_manual_merge` when `eligible !== true`.
 */
export function evaluateManualMergeEligibility(ev = {}) {
  const pr = ev.pr || {};
  const checks = ev.checks || {};
  const openItems = ev.openItems || {};
  const stack = ev.stack || {};
  const git = ev.git || {};
  const churn = ev.churn || {};
  const line = ev.mergeLine || {};
  const hardBlockers = [];
  const cautions = [];
  const cautionCodes = [];
  const impactSignals = [];
  let impactScore = 0;

  const fetchErrs = requiredFetchErrors(ev);
  if (fetchErrs.length > 0) {
    hardBlockers.push(`Incomplete live evidence (${fetchErrs.join('; ')})`);
  }

  if (pr.supersededAt) {
    const formatted = formatSupersededByText(pr.supersededBy, pr.repo);
    const by = formatted ? ` by ${formatted}` : '';
    hardBlockers.push(`PR is superseded${by}`);
  }

  if (stack.defaultBranchVerified === false) {
    hardBlockers.push(
      `Repository default branch ("${stack.defaultBranch || 'main'}") is not verified from authoritative origin/HEAD metadata`
    );
  }

  const externalParents = Array.isArray(stack.externalParents) ? stack.externalParents : [];
  if (
    stack.baseIsDefault === false ||
    (Array.isArray(stack.allParents) && stack.allParents.length > 0) ||
    externalParents.length > 0
  ) {
    const parts = [];
    if (Array.isArray(stack.allParents) && stack.allParents.length > 0) {
      parts.push(`stacked on open parent PR(s) #${stack.allParents.join(', #')}`);
    }
    if (externalParents.length > 0) {
      parts.push(`waits on cross-repo PR(s): ${externalParents.join(', ')}`);
    }
    if (parts.length === 0) {
      parts.push(`base_ref is "${stack.baseRef || pr.base_ref}" (not "${stack.defaultBranch || 'main'}")`);
    }
    hardBlockers.push(`Not independently mergeable onto default branch: ${parts.join('; ')}`);
  }

  if (git.emptyDiffVsDefault === true) {
    hardBlockers.push('Empty net diff vs origin default branch (already landed; close/supersede instead of merging)');
  }

  if (git.mergeDefault?.status === 'conflict' || ev.todo?.conflict === true || pr.mergeable === false) {
    const cf = (git.mergeDefault?.conflictFiles || []).slice(0, 5).join(', ');
    hardBlockers.push(`Merge conflict with default branch${cf ? ` (${cf})` : ''}`);
  } else if (!git.available || !git.refAvailable) {
    hardBlockers.push('Local git checkout/ref unavailable — merge-tree, empty-diff, and ancestry stacking not verified');
  } else if (
    !git.refMatchesHeadSha ||
    (pr.headSha && git.resolvedSha && !shaMatches(git.resolvedSha, pr.headSha))
  ) {
    hardBlockers.push('Local git ref does not match PR head_sha (mergeability not verified on current head)');
  } else if (git.mergeDefault?.status !== 'clean' && git.mergeDefault?.status !== 'up_to_date') {
    hardBlockers.push('Mergeability against default branch could not be verified clean on current head');
  }

  const ciTier = checks.ciTier || 'none';
  if (ciTier === 'failed') {
    const names = (checks.failedChecks || []).map((c) => c.name).slice(0, 4).join(', ');
    hardBlockers.push(`CI failed${names ? ` (${names})` : ''}`);
  } else if (ciTier === 'pending') {
    const names = (checks.pendingChecks || []).map((c) => c.name).slice(0, 4).join(', ');
    hardBlockers.push(`CI still pending/running${names ? ` (${names})` : ''}`);
  } else if (ciTier === 'none') {
    hardBlockers.push('No verified CI checks reported on current head');
  }

  if ((openItems.todoCommentsCount || 0) > 0) {
    hardBlockers.push(`${openItems.todoCommentsCount} unaddressed review comment(s) in wp pr todo`);
  }
  if ((openItems.blockingOpenFindingsCount || 0) > 0) {
    hardBlockers.push(`${openItems.blockingOpenFindingsCount} open blocking review/audit finding(s) on current head`);
  }

  const gate = ev.reviewGate || null;
  if (isReviewGateBlocking(ev)) {
    const detailTxt =
      gate.state !== 'success'
        ? `state="${gate.state || 'unevaluated'}"`
        : gate.open > 0
          ? `${gate.open} open finding(s)`
          : `evaluated on stale SHA ${String(gate.sha || '').slice(0, 7)}`;
    hardBlockers.push(`Review gate not green (${detailTxt}${gate.note ? `: ${gate.note}` : ''})`);
  }

  // Fail closed on ALL Waypoint readiness reasons except allowlisted benign holds
  // (`still a draft` and `waiting for PR overlap reconciliation`, which become explicit cautions).
  for (const rs of blockingReadinessReasons(ev)) {
    hardBlockers.push(`Waypoint readiness blocker: ${rs}`);
  }
  for (const hw of blockingActiveHolds(ev)) {
    if (!hardBlockers.some((b) => b.includes(hw))) {
      hardBlockers.push(`Active Waypoint hold: ${hw}`);
    }
  }
  if (churn.holdActive === true) {
    hardBlockers.push('Active PR churn hold requires architectural diagnosis before merging');
  }

  // Cautions (allowed ONLY when zero hardBlockers; structured cautionCodes verified deterministically
  // in Stage 1 and always merged verbatim into final caveats).
  if (ciTier === 'draft_green') {
    cautionCodes.push('draft_ci');
    cautions.push(
      'Draft-tier CI only: full-tier checks (e.g. e2e/full) have not run yet; manual merge will run full CI on main.'
    );
  }
  if ((git.behindDefault || 0) > 0) {
    cautionCodes.push('behind_default');
    cautions.push(`${git.behindDefault} commit(s) behind origin/${stack.defaultBranch || 'main'} (git merge-tree verified clean).`);
  }
  if ((openItems.stalePreHeadOpenFindingsCount || 0) > 0) {
    cautionCodes.push('stale_pre_head_findings');
    cautions.push(
      `${openItems.stalePreHeadOpenFindingsCount} stale pre-head open finding row(s) in wp pr show (not on current head; confirm superseded).`
    );
  }
  const siblingConflicts = (ev.siblingOverlaps || []).filter((o) => o.mergeStatus === 'conflict');
  if (siblingConflicts.length > 0) {
    cautionCodes.push('sibling_conflict');
    cautions.push(
      `Hunk conflict with open sibling PR(s): ${siblingConflicts.map((o) => `#${o.otherPr}`).join(', ')} (merging this PR will require those siblings to rebase).`
    );
  }
  const uncheckedSiblings = (ev.siblingOverlaps || []).filter(
    (o) => o.mergeStatus === 'unchecked' || o.mergeStatus === 'unknown'
  );
  if (uncheckedSiblings.length > 0) {
    cautionCodes.push('unchecked_sibling_overlaps');
    cautions.push(
      `${uncheckedSiblings.length} shared-file sibling pair(s) were not merge-tree checked (pairwise cap reached).`
    );
  }
  const allowlistedNonDraftHolds = (ev.readiness?.reasons || []).filter((r) => {
    const rs = String(r || '').trim();
    return rs && !/^still a draft$/i.test(rs) && ALLOWLISTED_MANUAL_MERGE_READINESS_RE.test(rs);
  });
  if (allowlistedNonDraftHolds.length > 0) {
    cautionCodes.push('readiness_hold');
    cautions.push(`Waypoint readiness holds: ${allowlistedNonDraftHolds.slice(0, 4).join('; ')}`);
  }

  // Impact signals for ranking.
  if (line.isFrontOfLine) {
    impactScore += line.lineStalled ? 100 : 60;
    impactSignals.push(
      line.lineStalled
        ? `Front of STALLED merge line (${line.waitingBehind || 0} armed PR(s) waiting behind it)`
        : `Front of merge line (${line.waitingBehind || 0} armed PR(s) behind it)`
    );
  } else if (line.position > 0 && line.position <= 3) {
    impactScore += 25;
    impactSignals.push(`Near front of merge line (#${line.position})`);
  }
  if (Array.isArray(stack.blocksPRs) && stack.blocksPRs.length > 0) {
    impactScore += 50 * stack.blocksPRs.length;
    impactSignals.push(`Unblocks ${stack.blocksPRs.length} stacked/ordered child PR(s): #${stack.blocksPRs.join(', #')}`);
  }
  if (pr.ciUrgent || ev.inCiDoctorWork) {
    impactScore += 40;
    impactSignals.push(pr.ciUrgent ? 'Marked ci-urgent' : 'Fixes CI / merge-line infrastructure (listed in wp ci doctor)');
  }
  if (!pr.armed) {
    impactScore += 20;
    impactSignals.push('Currently unarmed despite passing checks');
  }
  if (ciTier === 'full_green') {
    impactScore += 15;
    impactSignals.push('Full-tier CI green');
  }

  return {
    eligible: hardBlockers.length === 0,
    ciTier,
    hardBlockers,
    cautions,
    cautionCodes,
    impactScore,
    impactSignals,
  };
}

/**
 * Deterministic Stage 0 short-circuits (0 LLM tokens) for 100% objective cases ONLY.
 * NEVER short-circuits a potential manual_merge_candidate — those ALWAYS require
 * Stage 1 Qwen4 -> Stage 2 Adversarial Qwen4 -> Stage 3 Cross-Family verification!
 */
export function evaluatePrStage0(ev = {}, { deep = false } = {}) {
  if (deep) {
    return { shortCircuit: false, ruleId: null };
  }

  const git = ev.git || {};
  const stack = ev.stack || {};
  const checks = ev.checks || {};
  const babysit = ev.babysit || {};
  const line = ev.mergeLine || {};
  const pr = ev.pr || {};
  const elig = ev.manualMergeEligibility || evaluateManualMergeEligibility(ev);

  // Rule 1: Mathematically empty net diff vs origin/<default> on verified head SHA.
  if (
    git.emptyDiffVsDefault === true &&
    git.refMatchesHeadSha === true &&
    (!pr.headSha || (git.resolvedSha && shaMatches(git.resolvedSha, pr.headSha)))
  ) {
    const shortSha = String(pr.headSha || git.resolvedSha || '').slice(0, 7);
    return {
      shortCircuit: true,
      ruleId: 'rule1_already_on_main',
      bucket: PR_FLEET_BUCKETS.OVERLAP_SUPERSEDED,
      finalReason: `Empty net diff vs origin/${stack.defaultBranch || 'main'} on verified head ${shortSha} — changes are already landed`,
      meta: {
        recommendedAction: `Verify and close/supersede ${pr.repo}#${pr.number} (0 net diff vs ${stack.defaultBranch || 'main'})`,
        suggestedCommand: `wp pr show ${pr.number} --repo ${pr.repo}`,
      },
    };
  }

  // Rule 2: Stacked child PR cleanly waiting ONLY on its open parent PR.
  const hasOpenParent =
    stack.baseParent != null ||
    (Array.isArray(stack.mergesAfterParents) && stack.mergesAfterParents.length > 0) ||
    (Array.isArray(stack.externalParents) && stack.externalParents.length > 0);
  const waitText = String(babysit.wait || line.wait || '');
  const reasons = Array.isArray(ev.readiness?.reasons) ? ev.readiness.reasons : [];
  const waitingOnParentReason =
    /merges?\s+after\b|stacked\s+on|base\s+branch/i.test(waitText) ||
    reasons.some((r) => /merges?\s+after\b|stacked\s+on/i.test(String(r)));
  const ownFailureStacked = hasOwnPrFailure(ev, { allowStackWait: true });

  if (hasOpenParent && !pr.ciUrgent && !line.isFrontOfLine && !ownFailureStacked && waitingOnParentReason) {
    const parents = [
      ...(stack.allParents || []).map((n) => `#${n}`),
      ...(stack.externalParents || []),
    ];
    return {
      shortCircuit: true,
      ruleId: 'rule2_stacked_waiting_parent',
      bucket: PR_FLEET_BUCKETS.STACKED_WAITING_PARENT,
      finalReason: `Clean stacked PR waiting on open parent PR(s) ${parents.join(', ')} (0 own failures/comments/conflicts)`,
      meta: {
        recommendedAction: `Wait for parent PR(s) ${parents.join(', ')} to merge first`,
      },
    };
  }

  // Rule 3: Actively moving, non-stalled, non-conflicted, non-churning PR with checks running cleanly.
  const activeBabysit = babysit.active === true && (babysit.state === 'working' || babysit.state === 'watching');
  const waitAgeHours = Number.isFinite(line.waitAgeHours) ? line.waitAgeHours : null;
  const recentActivity = waitAgeHours === null ? (pr.hoursSinceActivity ?? 99) < 2 : waitAgeHours < 2;
  const nonCleanSiblings = (ev.siblingOverlaps || []).filter((o) => o.mergeStatus !== 'clean');
  const nonPendingOwnFailure = hasOwnPrFailure(ev, { allowStackWait: false });
  const gitNotUnknownConflict =
    !git.available ||
    git.mergeDefault?.status === 'clean' ||
    git.mergeDefault?.status === 'up_to_date';

  if (
    !elig.eligible &&
    !line.isFrontOfLine &&
    !pr.ciUrgent &&
    pr.armed === true &&
    activeBabysit &&
    checks.ciTier === 'pending' &&
    checks.failedCount === 0 &&
    !nonPendingOwnFailure &&
    gitNotUnknownConflict &&
    (babysit.round || 0) < 4 &&
    nonCleanSiblings.length === 0 &&
    recentActivity
  ) {
    return {
      shortCircuit: true,
      ruleId: 'rule3_healthy_moving',
      bucket: PR_FLEET_BUCKETS.HEALTHY_MOVING,
      finalReason: `Actively moving: armed, babysitter ${babysit.state} (round ${babysit.round || 0}), ${checks.pendingCount} CI check(s) running cleanly`,
      meta: {
        recommendedAction: 'No intervention needed — let running checks/babysitter complete',
      },
    };
  }

  return { shortCircuit: false, ruleId: null };
}

export function computeTriagePriority(
  pr,
  {
    frontPrKeys = new Set(),
    ciDoctorWorkKeys = new Set(),
    lineInfo = null,
    defaultBranch = '',
  } = {}
) {
  const key = `${pr.repo}#${pr.number}`;
  let score = 0;
  if (frontPrKeys.has(key)) score += 100;
  if (pr.urgent || pr.ci_urgent) score += 95;
  if (ciDoctorWorkKeys.has(key)) score += 50;
  if (pr.ci === 'passed' && !pr.armed) score += 75;
  if (pr.ci === 'passed' && pr.armed) score += 60;
  if (pr.ci === 'failed') score += 55;
  if (lineInfo?.babysit === 'resting' || lineInfo?.babysit === 'stalled' || lineInfo?.babysit === 'stopped') {
    score += 45;
  }
  if ((pr.pushes || 0) >= 6) score += 20;
  if ((pr.hours_open || 0) >= 48) score += 15;
  if (pr.base_ref) {
    if (defaultBranch) {
      if (pr.base_ref !== defaultBranch) score -= 25;
    } else if (pr.base_ref !== 'main' && pr.base_ref !== 'master') {
      score -= 25;
    }
  }
  return score;
}

/**
 * Validates that every evidence citation grounds in `evidence.json`, known PR/issue/IDs,
 * or an existing file path in the PR diff or mounted `:ro` repositories.
 */
export function validatePrFleetGrounding(evidenceList, stage0 = {}) {
  if (!Array.isArray(evidenceList) || evidenceList.length === 0) {
    return { ok: false, error: 'evidence must be a non-empty array' };
  }

  const knownPrNums = new Set();
  const knownExternalPrRefs = new Set();
  const repoSlugLower = String(stage0?.pr?.repo || '').trim().toLowerCase();
  const addNum = (n) => {
    const v = Number(n);
    if (Number.isInteger(v) && v > 0) knownPrNums.add(v);
  };
  const addPrRef = (rawRef) => {
    const parsed = parseSupersededRef(rawRef, stage0?.pr?.repo || '');
    if (!parsed || parsed.apart || !(parsed.number > 0)) return;
    const refRepo = String(parsed.repo || '').trim().toLowerCase();
    if (!refRepo || (repoSlugLower && refRepo === repoSlugLower)) {
      addNum(parsed.number);
    } else {
      knownExternalPrRefs.add(`${refRepo}#${parsed.number}`);
    }
  };
  addNum(stage0?.pr?.number);
  for (const n of stage0?.stack?.allParents || []) addNum(n);
  for (const n of stage0?.stack?.blocksPRs || []) addNum(n);
  for (const extRef of stage0?.stack?.externalParents || []) addPrRef(extRef);
  for (const supRef of stage0?.pr?.supersededBy || []) addPrRef(supRef);
  for (const o of stage0?.siblingOverlaps || []) addNum(o.otherPr);
  for (const o of stage0?.serverOverlaps || []) {
    addNum(o.lowPr);
    addNum(o.highPr);
  }
  for (const n of stage0?.fleetContext?.frontPrNumbers || []) addNum(n);

  const knownIssues = new Set(
    (stage0?.pr?.issues || []).map((i) => String(i.key || '').toUpperCase()).filter(Boolean)
  );
  const knownIds = new Set();
  for (const c of stage0?.openItems?.todoComments || []) {
    if (c.id) knownIds.add(String(c.id).toLowerCase());
  }
  for (const f of [
    ...(stage0?.openItems?.todoFindings || []),
    ...(stage0?.openItems?.currentHeadOpenFindings || []),
    ...(stage0?.openItems?.stalePreHeadOpenFindings || []),
  ]) {
    if (f.id) knownIds.add(String(f.id).toLowerCase());
  }
  if (stage0?.babysit?.jobId) knownIds.add(`job #${stage0.babysit.jobId}`);
  if (stage0?.babysit?.jobId) knownIds.add(String(stage0.babysit.jobId));
  if (stage0?.babysit?.round > 0) {
    knownIds.add(`round ${stage0.babysit.round}`);
    knownIds.add(`round #${stage0.babysit.round}`);
  }
  for (const r of stage0?.babysit?.recentRounds || []) {
    if (r?.n > 0) {
      knownIds.add(`round ${r.n}`);
      knownIds.add(`round #${r.n}`);
    }
  }
  for (const o of stage0?.serverOverlaps || []) {
    if (o?.id > 0) {
      knownIds.add(`overlap #${o.id}`);
      knownIds.add(`overlap ${o.id}`);
    }
  }
  const auditIdTexts = [
    ...(stage0?.readiness?.reasons || []),
    ...(stage0?.readiness?.notes || []),
    ...(stage0?.holds || []).map((h) => h?.what || ''),
    stage0?.babysit?.wait || '',
  ];
  for (const txt of auditIdTexts) {
    for (const m of String(txt || '').matchAll(/\baudit\s*#(\d+)\b/gi)) {
      knownIds.add(`audit #${m[1]}`);
      knownIds.add(`audit ${m[1]}`);
    }
  }
  for (const f of stage0?.openItems?.todoFindings || []) {
    const m = String(f?.id || '').match(/^(\d+)\.\d+$/);
    if (m) {
      knownIds.add(`audit #${m[1]}`);
      knownIds.add(`audit ${m[1]}`);
    }
  }

  const knownShas = [
    String(stage0?.pr?.headSha || '').toLowerCase(),
    String(stage0?.git?.resolvedSha || '').toLowerCase(),
    String(stage0?.git?.originDefaultSha || '').toLowerCase(),
  ].filter((s) => s.length >= 7);

  const knownFiles = new Set([
    ...(stage0?.git?.changedFiles || []),
    ...(stage0?.git?.mergeDefault?.conflictFiles || []),
    ...(stage0?.git?.mergeBase?.conflictFiles || []),
    ...(stage0?.openItems?.todoComments || []).map((c) => c.path).filter(Boolean),
    ...(stage0?.openItems?.todoFindings || []).map((f) => f.path).filter(Boolean),
    ...(stage0?.openItems?.currentHeadOpenFindings || []).map((f) => f.path).filter(Boolean),
    ...(stage0?.siblingOverlaps || []).flatMap((o) => o.sharedFiles || []),
  ]);

  const checkNames = new Set([
    ...(stage0?.checks?.passedChecks || []),
    ...(stage0?.checks?.failedChecks || []).map((c) => c.name),
    ...(stage0?.checks?.pendingChecks || []).map((c) => c.name),
    ...(stage0?.checks?.skippedChecks || []).map((c) => c.name),
  ].map((s) => String(s).toLowerCase()));

  const roRepos = Array.isArray(stage0?.readOnlyRepos) ? stage0.readOnlyRepos : [];

  const fileExistsInKnownOrRepos = (rawPath) => {
    const cleanPath = String(rawPath || '')
      .trim()
      .replace(/:L?\d+(?:-L?\d+)?$/i, '')
      .replace(/^\.\//, '');
    if (!cleanPath || cleanPath.includes('\0') || cleanPath.split(/[\\/]/).includes('..')) return false;
    if (knownFiles.has(cleanPath)) return true;
    for (const rp of roRepos) {
      if (!rp) continue;
      if (path.isAbsolute(cleanPath)) {
        const rel = path.relative(rp, cleanPath);
        if (rel && !rel.startsWith('..') && !path.isAbsolute(rel) && fs.existsSync(cleanPath)) {
          return true;
        }
      } else {
        const joined = path.resolve(rp, cleanPath);
        const rel = path.relative(rp, joined);
        if (rel && !rel.startsWith('..') && !path.isAbsolute(rel) && fs.existsSync(joined)) {
          return true;
        }
      }
    }
    return false;
  };

  const isKnownRepoQualifiedPrRef = (refRepoRaw, refNum) => {
    const refRepo = String(refRepoRaw || '').trim().toLowerCase();
    if (!refRepo || !Number.isInteger(refNum) || refNum <= 0) return false;
    if (repoSlugLower && refRepo === repoSlugLower) {
      return knownPrNums.has(refNum);
    }
    return knownExternalPrRefs.has(`${refRepo}#${refNum}`);
  };

  const hasOwnStage0Path = (dotPath) => {
    const cleaned = String(dotPath || '').trim();
    if (!cleaned || !/^[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*$/.test(cleaned)) {
      return false;
    }
    const parts = cleaned.split('.');
    let cur = stage0;
    for (const part of parts) {
      if (part === '__proto__' || part === 'constructor' || part === 'prototype') return false;
      if (!cur || typeof cur !== 'object' || !Object.prototype.hasOwnProperty.call(cur, part)) {
        return false;
      }
      cur = cur[part];
    }
    return cur !== undefined;
  };

  const isVerifiedAtomicRef = (rawTarget) => {
    const t = String(rawTarget || '').trim();
    if (t.length < 2) return false;
    const tLower = t.toLowerCase();

    // Known check name
    if (checkNames.has(tLower)) return true;

    // Known comment / finding / audit / overlap / round / job ID (ONLY IDs actually present in evidence.json!)
    if (knownIds.has(tLower) || knownIds.has(tLower.replace(/^#/, ''))) return true;

    // Known repo-qualified PR ref (owner/repo#N) — validate full repo+number identity (c13210).
    const repoQualifiedPrMatch = t.match(/^([A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+)#(\d+)$/i);
    if (repoQualifiedPrMatch) {
      return isKnownRepoQualifiedPrRef(repoQualifiedPrMatch[1], Number.parseInt(repoQualifiedPrMatch[2], 10));
    }

    // Known same-repo bare PR ref (#N, PR #N)
    const prMatch = t.match(/^(?:#|PR\s*#?)(\d+)$/i);
    if (prMatch) {
      return knownPrNums.has(Number.parseInt(prMatch[1], 10));
    }

    // Known issue key
    const issMatch = t.match(/^([A-Z]{2,8}-\d{1,6})$/);
    if (issMatch) {
      return knownIssues.has(issMatch[1].toUpperCase());
    }

    // Known commit SHA prefix (7..40 hex chars)
    if (/^[0-9a-f]{7,40}$/i.test(t)) {
      return knownShas.some((sha) => sha.startsWith(tLower));
    }

    // Strip optional :L123 or :123-456 line suffix for file path checks.
    return fileExistsInKnownOrRepos(t);
  };

  // Strict typed structured citation check (7660.3 / 7602.2):
  // NO suffix matching (`endsWith('/'+k)`), NO free-form prose after subsystem prefixes.
  const isKnownSource = (rawSource) => {
    const s = String(rawSource || '').trim();
    if (s.length < 2) return false;
    const lower = s.toLowerCase();

    // 1. Exact canonical subsystem source key.
    if (KNOWN_SUBSYSTEM_SOURCES.has(lower)) return true;

    // 2. Structured `<subsystem>: <target>` (colon-delimited ONLY; target must itself verify).
    const colonIdx = s.indexOf(':');
    if (colonIdx > 0) {
      const prefixLower = s.slice(0, colonIdx).trim().toLowerCase();
      const target = s.slice(colonIdx + 1).trim();
      if (KNOWN_SUBSYSTEM_SOURCES.has(prefixLower) && target.length > 0) {
        if (prefixLower === 'evidence.json' && hasOwnStage0Path(target)) return true;
        if (isVerifiedAtomicRef(target)) return true;
        return false;
      }
    }

    // 3. Standalone verified atomic reference (check, ID, PR ref, issue key, SHA, or real file path).
    return isVerifiedAtomicRef(s);
  };

  const ungrounded = [];
  for (const item of evidenceList) {
    if (!isKnownSource(item.source)) {
      ungrounded.push(item.source);
    }
  }
  if (ungrounded.length > 0) {
    return {
      ok: false,
      error: `Ungrounded evidence source(s) not present in evidence.json or mounted :ro repos: ${ungrounded.slice(0, 5).join(', ')}`,
    };
  }
  return { ok: true };
}

export function validatePrStage1Grounding(val, recOrStage0 = {}) {
  const stage0 = recOrStage0?.stage0 || recOrStage0 || {};
  const ground = validatePrFleetGrounding(val?.evidence, stage0);
  if (!ground.ok) return ground;

  const expectedCiTier = String(stage0?.checks?.ciTier || '').trim().toLowerCase() || null;
  const reportedCiTier = String(val?.ci_tier || '').trim().toLowerCase();
  if (expectedCiTier && reportedCiTier !== expectedCiTier) {
    return {
      ok: false,
      error: `ci_tier mismatch: reported "${val.ci_tier}" but deterministic Stage 0 observed "${expectedCiTier}"`,
    };
  }
  const effectiveVerdict = val.original_verdict || val.verdict;
  const risks = Array.isArray(val.risks_and_caveats) ? val.risks_and_caveats : [];
  const stage0Cautions = stage0?.manualMergeEligibility?.cautions || [];
  const expectedCautionCodes = Array.isArray(stage0?.manualMergeEligibility?.cautionCodes)
    ? stage0.manualMergeEligibility.cautionCodes.map((c) => String(c || '').trim().toLowerCase()).filter(Boolean)
    : [];
  const ackedCodes = new Set(
    (Array.isArray(val.acknowledged_cautions) ? val.acknowledged_cautions : [])
      .map((c) => String(c || '').trim().toLowerCase())
      .filter(Boolean)
  );
  if (effectiveVerdict === 'manual_merge_candidate' && expectedCiTier === 'draft_green' && risks.length === 0) {
    return {
      ok: false,
      error: 'manual_merge_candidate with draft_green CI MUST include at least one explicit caveat in risks_and_caveats',
    };
  }
  if (effectiveVerdict === 'manual_merge_candidate' && expectedCautionCodes.length > 0) {
    const missing = expectedCautionCodes.filter((code) => !ackedCodes.has(code));
    if (missing.length > 0) {
      return {
        ok: false,
        error: `manual_merge_candidate MUST acknowledge all Stage 0 caution codes in acknowledged_cautions (missing: ${missing.join(', ')})`,
      };
    }
  }
  if (effectiveVerdict === 'manual_merge_candidate' && stage0Cautions.length > 0 && risks.length === 0) {
    return {
      ok: false,
      error: 'manual_merge_candidate MUST disclose Stage 0 cautions in risks_and_caveats',
    };
  }
  return { ok: true };
}

export function validatePrStage2Grounding(val, recOrStage0 = {}) {
  const stage0 = recOrStage0?.stage0 || recOrStage0 || {};
  return validatePrFleetGrounding(val?.evidence, stage0);
}

export function validatePrStage3Grounding(val, recOrStage0 = {}) {
  const stage0 = recOrStage0?.stage0 || recOrStage0 || {};
  const ground = validatePrFleetGrounding(val?.evidence, stage0);
  if (!ground.ok) return ground;

  const expectedCiTier = String(stage0?.checks?.ciTier || '').trim().toLowerCase() || null;
  const reportedCiTier = String(val?.ci_tier_confirmed || '').trim().toLowerCase();
  if (expectedCiTier && reportedCiTier !== expectedCiTier) {
    return {
      ok: false,
      error: `ci_tier_confirmed mismatch: reported "${val.ci_tier_confirmed}" vs Stage 0 "${expectedCiTier}"`,
    };
  }
  return { ok: true };
}

export function validatePrStage1Output(obj, stage0 = null) {
  const env = validateFinalEnvelope(obj, {
    stageLabel: 'PR Stage 1',
    verdicts: PR_STAGE1_VERDICTS,
    summaryFields: ['summary'],
    minSummaryLength: 20,
    lowConfidenceDowngrade: {
      manual_merge_candidate: 'unsure_escalate',
      overlap_or_superseded: 'unsure_escalate',
      needs_architectural_diagnosis: 'unsure_escalate',
    },
    extraValidate: (raw, { verdict }) => {
      const ciTier = String(raw.ci_tier || '').trim().toLowerCase();
      if (!CI_TIERS.includes(ciTier)) {
        return { ok: false, error: `Invalid ci_tier "${ciTier}"; expected one of ${CI_TIERS.join(', ')}` };
      }

      const rootCause = String(raw.root_cause || '').trim();
      if (rootCause.length < 10) {
        return { ok: false, error: 'root_cause must be a concrete factual explanation (>=10 chars)' };
      }

      const recommendedAction = String(raw.recommended_action || '').trim();
      if (HIGH_IMPACT_STAGE1_VERDICTS.has(verdict) && recommendedAction.length < 8) {
        return { ok: false, error: `recommended_action is required (>=8 chars) for verdict "${verdict}"` };
      }

      const nudgeKind = String(raw.nudge_kind || 'none').trim().toLowerCase();
      if (!NUDGE_KINDS.includes(nudgeKind)) {
        return { ok: false, error: `Invalid nudge_kind "${nudgeKind}"; expected one of ${NUDGE_KINDS.join(', ')}` };
      }

      const risks = Array.isArray(raw.risks_and_caveats)
        ? raw.risks_and_caveats.map((x) => String(x || '').trim()).filter(Boolean)
        : [];
      const ackedCautions = Array.isArray(raw.acknowledged_cautions)
        ? [...new Set(raw.acknowledged_cautions.map((x) => String(x || '').trim().toLowerCase()).filter(Boolean))]
        : [];

      const unblockImpact = String(raw.unblock_impact || '').trim();
      if (verdict === 'manual_merge_candidate' && unblockImpact.length < 8) {
        return { ok: false, error: 'manual_merge_candidate requires a concrete unblock_impact (>=8 chars)' };
      }

      return {
        ok: true,
        value: {
          ci_tier: ciTier,
          root_cause: rootCause,
          unblock_impact: unblockImpact,
          nudge_kind: nudgeKind,
          recommended_action: recommendedAction || 'none',
          suggested_command: String(raw.suggested_command || '').trim().slice(0, 240),
          acknowledged_cautions: ackedCautions.slice(0, 10),
          risks_and_caveats: risks.slice(0, 10),
        },
      };
    },
  });
  if (!env.ok) return env;
  if (stage0) {
    const g = validatePrStage1Grounding(env.value, stage0);
    if (!g.ok) return g;
  }
  return env;
}

export function validatePrStage2Output(obj, stage0 = null) {
  const env = validateFinalEnvelope(obj, {
    stageLabel: 'PR Stage 2',
    verdicts: PR_STAGE2_VERDICTS,
    uppercaseVerdict: true,
    summaryFields: ['critique'],
    minSummaryLength: 20,
    lowConfidenceDowngrade: {
      APPROVE: 'ESCALATE',
      RECLASSIFY_NUDGE: 'ESCALATE',
    },
    extraValidate: (raw) => {
      if (raw.hard_gates_verified !== true) {
        return { ok: false, error: 'Stage 2 must explicitly set "hard_gates_verified": true after checking Stage 0 gates' };
      }
      const counter = Array.isArray(raw.counter_evidence)
        ? raw.counter_evidence.map((x) => String(x || '').trim()).filter(Boolean)
        : [];
      return {
        ok: true,
        value: {
          hard_gates_verified: true,
          counter_evidence: counter.slice(0, 10),
          refined_action: String(raw.refined_action || '').trim().slice(0, 300),
          refined_command: String(raw.refined_command || '').trim().slice(0, 240),
        },
      };
    },
  });
  if (!env.ok) return env;
  if (stage0) {
    const g = validatePrStage2Grounding(env.value, stage0);
    if (!g.ok) return g;
  }
  return env;
}

export function validatePrStage3Output(obj, stage0 = null) {
  const env = validateFinalEnvelope(obj, {
    stageLabel: 'PR Stage 3',
    verdicts: PR_STAGE3_VERDICTS,
    uppercaseVerdict: true,
    summaryFields: ['rationale'],
    minSummaryLength: 20,
    lowConfidenceDowngrade: {
      APPROVE_VERDICT: 'REJECT_ESCALATE',
      DOWNGRADE_TO_NUDGE: 'REJECT_ESCALATE',
    },
    extraValidate: (raw) => {
      const ciTierConfirmed = String(raw.ci_tier_confirmed || '').trim().toLowerCase();
      if (!CI_TIERS.includes(ciTierConfirmed)) {
        return {
          ok: false,
          error: `Invalid ci_tier_confirmed "${ciTierConfirmed}"; expected one of ${CI_TIERS.join(', ')}`,
        };
      }
      const caveats = Array.isArray(raw.caveats)
        ? raw.caveats.map((x) => String(x || '').trim()).filter(Boolean)
        : [];
      return {
        ok: true,
        value: {
          ci_tier_confirmed: ciTierConfirmed,
          caveats: caveats.slice(0, 10),
          final_action: String(raw.final_action || '').trim().slice(0, 300),
          final_command: String(raw.final_command || '').trim().slice(0, 240),
        },
      };
    },
  });
  if (!env.ok) return env;
  if (stage0) {
    const g = validatePrStage3Grounding(env.value, stage0);
    if (!g.ok) return g;
  }
  return env;
}

function stageRetryCount(rec, stageId) {
  return Number(rec?.stageRetries?.[stageId] || 0);
}

function bucketForApprovedVerdict(verdict) {
  switch (verdict) {
    case 'manual_merge_candidate':
      return PR_FLEET_BUCKETS.VERIFIED_MANUAL_MERGE;
    case 'nudge_actionable':
      return PR_FLEET_BUCKETS.NUDGE_VERIFIED;
    case 'needs_architectural_diagnosis':
      return PR_FLEET_BUCKETS.NEEDS_REARCHITECT;
    case 'overlap_or_superseded':
      return PR_FLEET_BUCKETS.OVERLAP_SUPERSEDED;
    case 'blocked_waiting_external':
      return PR_FLEET_BUCKETS.BLOCKED_WAITING;
    case 'stacked_waiting_parent':
      return PR_FLEET_BUCKETS.STACKED_WAITING_PARENT;
    case 'healthy_moving':
      return PR_FLEET_BUCKETS.HEALTHY_MOVING;
    default:
      return PR_FLEET_BUCKETS.ESCALATED;
  }
}

function hasAnyStackParent(stage0 = {}) {
  const st = stage0?.stack || {};
  return (
    st.baseIsDefault === false ||
    (Array.isArray(st.allParents) && st.allParents.length > 0) ||
    (Array.isArray(st.externalParents) && st.externalParents.length > 0)
  );
}

/**
 * Shared deterministic Stage 0 consistency check applied across Stage 1, Stage 2,
 * and Stage 3 so no stage can finalize a broken/unstacked PR as manual_merge_candidate,
 * healthy_moving, or stacked_waiting_parent (c13211).
 */
function checkVerdictStage0Consistency(verdict, stage0 = {}, stageLabel = 'Stage 1') {
  const elig = stage0?.manualMergeEligibility;
  if (verdict === 'manual_merge_candidate' && (!elig || elig.eligible !== true)) {
    const blockers = elig?.hardBlockers?.length
      ? elig.hardBlockers.join('; ')
      : 'missing Stage 0 manualMergeEligibility';
    return {
      done: true,
      bucket: PR_FLEET_BUCKETS.ESCALATED,
      finalReason: `Rejected ${stageLabel} manual_merge_candidate (failed Stage 0 hard gates: ${blockers})`,
      meta: {
        hardGateRejected: true,
        hardBlockers: elig?.hardBlockers || ['missing manualMergeEligibility'],
        proposedVerdict: 'manual_merge_candidate',
      },
    };
  }
  if (verdict === 'healthy_moving' && hasOwnPrFailure(stage0, { allowStackWait: false })) {
    return {
      done: true,
      bucket: PR_FLEET_BUCKETS.ESCALATED,
      finalReason: `Rejected ${stageLabel} healthy_moving: Stage 0 evidence shows active own failure/blocker/conflict`,
      meta: { proposedVerdict: 'healthy_moving', consistencyRejected: true },
    };
  }
  if (verdict === 'stacked_waiting_parent') {
    if (!hasAnyStackParent(stage0)) {
      return {
        done: true,
        bucket: PR_FLEET_BUCKETS.ESCALATED,
        finalReason: `Rejected ${stageLabel} stacked_waiting_parent: Stage 0 evidence shows no open parent PR or non-default base`,
        meta: { proposedVerdict: 'stacked_waiting_parent', consistencyRejected: true },
      };
    }
    if (hasOwnPrFailure(stage0, { allowStackWait: true })) {
      return {
        done: true,
        bucket: PR_FLEET_BUCKETS.ESCALATED,
        finalReason: `Rejected ${stageLabel} stacked_waiting_parent: Stage 0 evidence shows active own failure/blocker/conflict`,
        meta: { proposedVerdict: 'stacked_waiting_parent', consistencyRejected: true },
      };
    }
  }
  return null;
}

/**
 * Shared elevated-verification predicate used across Stage 1, Stage 2, and Stage 3
 * so critical PRs (front-of-line or ciUrgent) NEVER skip Stage 2 or Stage 3 (7660.2 / 7602.1).
 */
function requiresElevatedVerification(stage0 = {}, verdict = '') {
  const isCriticalPr = Boolean(stage0?.mergeLine?.isFrontOfLine || stage0?.pr?.ciUrgent);
  return HIGH_IMPACT_STAGE1_VERDICTS.has(verdict) || isCriticalPr;
}

export function resolvePrPostStage1(rec, s1, { maxStageRetries = 2 } = {}) {
  if (!s1.ok) {
    const retries = stageRetryCount(rec, 'stage1');
    if (s1.transient && retries < maxStageRetries) {
      return {
        done: true,
        bucket: CORE_BUCKETS.DEFERRED,
        finalReason: `Stage 1 transient failure (retry ${retries + 1}/${maxStageRetries}): ${s1.error}`,
        incrementRetry: true,
        incrementStageRetry: 'stage1',
        resetStageIds: ['stage1'],
      };
    }
    return {
      done: true,
      bucket: PR_FLEET_BUCKETS.ESCALATED,
      finalReason: `Stage 1 failed closed: ${s1.error}`,
    };
  }

  const v1 = s1.value;
  const consistencyFail = checkVerdictStage0Consistency(v1.verdict, rec?.stage0 || {}, 'Stage 1');
  if (consistencyFail) return consistencyFail;

  if (v1.verdict === 'unsure_escalate') {
    return {
      done: true,
      bucket: PR_FLEET_BUCKETS.ESCALATED,
      finalReason: v1.summary,
      meta: {
        rootCause: v1.root_cause,
        recommendedAction: v1.recommended_action,
        suggestedCommand: v1.suggested_command,
      },
    };
  }

  const mergedStage1Caveats = [
    ...new Set([
      ...(rec?.stage0?.manualMergeEligibility?.cautions || []),
      ...(v1.risks_and_caveats || []),
    ]),
  ].slice(0, 10);

  if (requiresElevatedVerification(rec?.stage0, v1.verdict)) {
    // Proceed to Stage 2 Adversarial Review (and Stage 3 Cross-Family Verification on APPROVE).
    return {
      done: false,
      meta: {
        proposedVerdict: v1.verdict,
        ciTier: v1.ci_tier,
        rootCause: v1.root_cause,
        unblockImpact: v1.unblock_impact,
        nudgeKind: v1.nudge_kind,
        recommendedAction: v1.recommended_action,
        suggestedCommand: v1.suggested_command,
        caveats: mergedStage1Caveats,
      },
    };
  }

  return {
    done: true,
    bucket: bucketForApprovedVerdict(v1.verdict),
    finalReason: v1.summary,
    meta: {
      ciTier: v1.ci_tier,
      rootCause: v1.root_cause,
      recommendedAction: v1.recommended_action,
      suggestedCommand: v1.suggested_command,
      caveats: mergedStage1Caveats,
    },
  };
}

function resolveNudgeSuggestedCommand(refined, fallback, { fromManualMerge = false } = {}) {
  const refinedCmd = String(refined || '').trim();
  if (refinedCmd) {
    return isRawManualMergeCommand(refinedCmd) ? '' : refinedCmd;
  }
  if (fromManualMerge) return '';
  const fallbackCmd = String(fallback || '').trim();
  if (isRawManualMergeCommand(fallbackCmd)) return '';
  return fallbackCmd;
}

export function resolvePrPostStage2(rec, s2, { maxStageRetries = 2 } = {}) {
  const s1Val = rec?.stages?.stage1?.value || {};
  if (!s2.ok) {
    const retries = stageRetryCount(rec, 'stage2');
    if (s2.transient && retries < maxStageRetries) {
      return {
        done: true,
        bucket: CORE_BUCKETS.DEFERRED,
        finalReason: `Stage 2 transient failure (retry ${retries + 1}/${maxStageRetries}): ${s2.error}`,
        incrementRetry: true,
        incrementStageRetry: 'stage2',
        resetStageIds: ['stage2'],
      };
    }
    return {
      done: true,
      bucket: PR_FLEET_BUCKETS.ESCALATED,
      finalReason: `Stage 2 adversarial review failed closed: ${s2.error}`,
    };
  }

  const v2 = s2.value;
  if (v2.verdict === 'APPROVE') {
    const consistencyFail = checkVerdictStage0Consistency(s1Val.verdict, rec?.stage0 || {}, 'Stage 2');
    if (consistencyFail) return consistencyFail;
    if (requiresElevatedVerification(rec?.stage0, s1Val.verdict)) {
      return {
        done: false,
        bucket: PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY,
        finalReason: `Passed Qwen4 Investigator + Adversarial Reviewer (${s1Val.verdict}); awaiting cross-family Stage 3 verification`,
        meta: {
          effectiveVerdict: s1Val.verdict,
          recommendedAction: v2.refined_action || s1Val.recommended_action,
          suggestedCommand: v2.refined_command || s1Val.suggested_command,
        },
      };
    }
    return {
      done: true,
      bucket: bucketForApprovedVerdict(s1Val.verdict),
      finalReason: s1Val.summary,
    };
  }

  if (v2.verdict === 'RECLASSIFY_NUDGE') {
    return {
      done: false,
      bucket: PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY,
      finalReason: `Adversarial Reviewer reclassified ${s1Val.verdict} -> nudge_actionable; awaiting cross-family Stage 3 verification`,
      meta: {
        effectiveVerdict: 'nudge_actionable',
        recommendedAction: v2.refined_action || v2.critique,
        suggestedCommand: resolveNudgeSuggestedCommand(v2.refined_command, s1Val.suggested_command, {
          fromManualMerge: s1Val.verdict === 'manual_merge_candidate',
        }),
      },
    };
  }

  return {
    done: true,
    bucket: PR_FLEET_BUCKETS.ESCALATED,
    finalReason: `Stage 2 adversarial review (${v2.verdict}): ${v2.critique}`,
    meta: {
      counterEvidence: v2.counter_evidence || [],
    },
  };
}

export function resolvePrPostStage3(rec, s3, { maxStageRetries = 2 } = {}) {
  const s1Val = rec?.stages?.stage1?.value || {};
  const effectiveVerdict = rec?.meta?.effectiveVerdict || s1Val.verdict || 'unsure_escalate';

  if (!s3.ok && s3.rateLimited) {
    return {
      done: true,
      bucket: PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY,
      finalReason: `Deferred on free-tier limit (zero paid/frontier quota spent): ${s3.error}`,
      pauseModelRoleOnRateLimit: true,
    };
  }
  if (!s3.ok) {
    const retries = stageRetryCount(rec, 'stage3');
    if (s3.transient && retries < maxStageRetries) {
      return {
        done: true,
        bucket: PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY,
        finalReason: `Stage 3 transient failure (retry ${retries + 1}/${maxStageRetries}): ${s3.error}`,
        incrementRetry: true,
        incrementStageRetry: 'stage3',
        resetStageIds: ['stage3'],
      };
    }
    return {
      done: true,
      bucket: PR_FLEET_BUCKETS.ESCALATED,
      finalReason: `Stage 3 cross-family check failed closed: ${s3.error}`,
    };
  }

  const v3 = s3.value;
  if (v3.verdict === 'APPROVE_VERDICT') {
    // Defense in depth (fail-closed if eligibility or Stage 0 consistency fails!).
    const consistencyFail = checkVerdictStage0Consistency(effectiveVerdict, rec?.stage0 || {}, 'Stage 3');
    if (consistencyFail) return consistencyFail;
    const mergedCaveats = [
      ...new Set([
        ...(rec?.stage0?.manualMergeEligibility?.cautions || []),
        ...(rec?.meta?.caveats || []),
        ...(v3.caveats || []),
      ]),
    ].slice(0, 10);
    return {
      done: true,
      bucket: bucketForApprovedVerdict(effectiveVerdict),
      finalReason: v3.rationale,
      meta: {
        verifiedByCrossFamily: true,
        ciTier: v3.ci_tier_confirmed,
        caveats: mergedCaveats,
        recommendedAction: v3.final_action || rec?.meta?.recommendedAction || s1Val.recommended_action,
        suggestedCommand: v3.final_command || rec?.meta?.suggestedCommand || s1Val.suggested_command,
      },
    };
  }

  if (v3.verdict === 'DOWNGRADE_TO_NUDGE') {
    return {
      done: true,
      bucket: PR_FLEET_BUCKETS.NUDGE_VERIFIED,
      finalReason: `Cross-family verifier downgraded ${effectiveVerdict} to nudge: ${v3.rationale}`,
      meta: {
        verifiedByCrossFamily: true,
        ciTier: v3.ci_tier_confirmed,
        caveats: v3.caveats || rec?.meta?.caveats || [],
        recommendedAction: v3.final_action || v3.rationale,
        suggestedCommand: resolveNudgeSuggestedCommand(v3.final_command, rec?.meta?.suggestedCommand, {
          fromManualMerge: effectiveVerdict === 'manual_merge_candidate',
        }),
      },
    };
  }

  return {
    done: true,
    bucket: PR_FLEET_BUCKETS.ESCALATED,
    finalReason: `Cross-family verifier rejected/escalated (${effectiveVerdict}): ${v3.rationale}`,
    meta: {
      caveats: v3.caveats || [],
    },
  };
}

/**
 * Canonical signature of live Stage 0 eligibility/readiness/policy/git state so
 * reruns detect repository merge-policy changes, new required checks, new holds,
 * or live readiness blockers even when /api/v1/pulls metadata is unchanged (c13212).
 */
export function stage0EvidenceSignature(stage0 = {}) {
  if (!stage0 || typeof stage0 !== 'object') return '';
  const pr = stage0.pr || {};
  const checks = stage0.checks || {};
  const readiness = stage0.readiness || {};
  const todo = stage0.todo || {};
  const openItems = stage0.openItems || {};
  const gate = stage0.reviewGate || null;
  const holds = Array.isArray(stage0.holds) ? stage0.holds : [];
  const churn = stage0.churn || {};
  const stack = stage0.stack || {};
  const git = stage0.git || {};
  const elig = stage0.manualMergeEligibility || {};
  const fetchErrKeys = Object.keys(stage0.fetchErrors || {}).sort();
  return JSON.stringify({
    headSha: pr.headSha || '',
    state: pr.state || '',
    armed: Boolean(pr.armed),
    baseRef: pr.baseRef || '',
    supersededAt: pr.supersededAt || null,
    mergeable: pr.mergeable ?? null,
    changesRequested: Number(pr.changesRequested) || 0,
    ciTier: checks.ciTier || '',
    failedCount: Number(checks.failedCount) || 0,
    pendingCount: Number(checks.pendingCount) || 0,
    passedCount: Number(checks.passedCount) || 0,
    skippedCount: Number(checks.skippedCount) || 0,
    ready: Boolean(readiness.ready),
    reasons: (Array.isArray(readiness.reasons) ? readiness.reasons : []).map(String).sort(),
    todoConflict: Boolean(todo.conflict),
    todoFailedChecks: Number(todo.failedChecksCount) || 0,
    todoComments: Number(todo.commentsCount) || 0,
    todoFindings: Number(todo.findingsCount) || 0,
    blockingFindings: Number(openItems.blockingOpenFindingsCount) || 0,
    gate: gate
      ? { enabled: Boolean(gate.enabled), state: gate.state || '', sha: gate.sha || '', open: Number(gate.open) || 0 }
      : null,
    holds: holds.filter((h) => h && !h.until).map((h) => String(h.what || '')).sort(),
    churnHold: Boolean(churn.holdActive),
    churnTripped: Boolean(churn.tripped),
    defaultBranch: stack.defaultBranch || '',
    defaultBranchVerified: stack.defaultBranchVerified !== false,
    baseIsDefault: Boolean(stack.baseIsDefault),
    allParents: Array.isArray(stack.allParents) ? [...stack.allParents] : [],
    externalParents: Array.isArray(stack.externalParents) ? [...stack.externalParents] : [],
    gitAvailable: Boolean(git.available),
    gitRefAvailable: Boolean(git.refAvailable),
    gitResolvedSha: git.resolvedSha || '',
    gitRefMatches: Boolean(git.refMatchesHeadSha),
    gitMergeDefault: git.mergeDefault?.status || 'unknown',
    gitMergeBase: git.mergeBase?.status || 'unknown',
    gitEmptyDiff: Boolean(git.emptyDiffVsDefault),
    eligible: Boolean(elig.eligible),
    hardBlockers: Array.isArray(elig.hardBlockers) ? [...elig.hardBlockers] : [],
    fetchErrKeys,
  });
}

function modelLabels(config) {
  const models = config?.models || {};
  return {
    investigator: models.investigator?.label || models.investigator?.model || DEFAULT_MODELS.investigator.label,
    reviewer: models.reviewer?.label || models.reviewer?.model || DEFAULT_MODELS.reviewer.label,
    crossVerifier: models.crossVerifier?.label || models.crossVerifier?.model || DEFAULT_MODELS.crossVerifier.label,
  };
}

function hoursSince(isoStr) {
  if (!isoStr) return null;
  const ms = Date.parse(isoStr);
  if (!Number.isFinite(ms)) return null;
  return Math.max(0, (Date.now() - ms) / 3_600_000);
}

function fmtHours(h) {
  if (h === null || h === undefined || !Number.isFinite(h)) return '?';
  if (h < 1) return `${Math.round(h * 60)}m`;
  if (h < 48) return `${h.toFixed(1)}h`;
  return `${(h / 24).toFixed(1)}d`;
}

function loadFleetSnapshotFromDisk(stateDir) {
  if (!stateDir) return null;
  const p = path.join(stateDir, 'fleet-snapshot.json');
  if (!fs.existsSync(p)) return null;
  try {
    return JSON.parse(fs.readFileSync(p, 'utf8'));
  } catch {
    return null;
  }
}

function buildReverseBlocksIndex(items) {
  const reverseBlocksByKey = new Map();
  for (const it of items) {
    const repo = it.stage0?.pr?.repo || '';
    const num = Number(it.stage0?.pr?.number || it.id || 0);
    if (!repo || !num) continue;
    const parents = new Set([
      ...(it.stage0?.stack?.allParents || []),
      ...(it.stage0?.stack?.mergesAfterParents || []),
    ]);
    for (const par of parents) {
      const pKey = `${repo}#${Number(par)}`;
      if (!reverseBlocksByKey.has(pKey)) reverseBlocksByKey.set(pKey, new Set());
      reverseBlocksByKey.get(pKey).add(num);
    }
  }
  return reverseBlocksByKey;
}

function mergedStackBlocksFor(it, reverseBlocksByKey) {
  const direct = [
    ...new Set(
      (it.stage0?.stack?.blocksPRs || [])
        .map(Number)
        .filter((n) => Number.isInteger(n) && n > 0)
    ),
  ];
  const reverse = [...(reverseBlocksByKey.get(it.key) || [])]
    .map(Number)
    .filter((n) => Number.isInteger(n) && n > 0);
  const blocksPRs = [...new Set([...direct, ...reverse])].sort((a, b) => a - b);
  const extraAdded = blocksPRs.filter((n) => !direct.includes(n)).length;
  return { blocksPRs, extraAdded };
}

function adjustedImpactFor(it, reverseBlocksByKey) {
  const { blocksPRs, extraAdded } = mergedStackBlocksFor(it, reverseBlocksByKey);
  const elig = it.stage0?.manualMergeEligibility || {};
  const baseSignals = Array.isArray(elig.impactSignals) ? elig.impactSignals : [];
  let impactSignals = [...baseSignals];
  if (extraAdded > 0) {
    impactSignals = impactSignals.filter(
      (s) => !/^Unblocks \d+ stacked\/ordered child PR/.test(String(s))
    );
    impactSignals.push(
      `Unblocks ${blocksPRs.length} stacked/ordered child PR(s): #${blocksPRs.join(', #')}`
    );
  }
  return {
    impactScore: (elig.impactScore || 0) + 50 * extraAdded,
    impactSignals,
    blocksPRs,
    extraAdded,
  };
}

export function buildFleetSummaryJson(state, fleetSnapshot, summary, config) {
  const items = state.order.map((k) => state.items[k]).filter(Boolean);
  const byBucket = (b) => items.filter((it) => it.bucket === b);
  const reverseBlocksByKey = buildReverseBlocksIndex(items);

  const manualCandidates = byBucket(PR_FLEET_BUCKETS.VERIFIED_MANUAL_MERGE)
    .map((it) => {
      const imp = adjustedImpactFor(it, reverseBlocksByKey);
      return {
        key: it.key,
        repo: it.stage0?.pr?.repo || '',
        number: it.stage0?.pr?.number || it.id,
        title: it.title,
        url: it.url,
        headSha: String(it.stage0?.pr?.headSha || '').slice(0, 7),
        baseRef: it.stage0?.pr?.baseRef || 'main',
        headRef: it.stage0?.pr?.headRef || '',
        ciTier: it.meta?.ciTier || it.stage0?.checks?.ciTier || 'unknown',
        impactScore: imp.impactScore,
        impactSignals: imp.impactSignals,
        blocksPRs: imp.blocksPRs,
        unblockImpact: it.meta?.unblockImpact || '',
        caveats: [
          ...new Set([
            ...(it.stage0?.manualMergeEligibility?.cautions || []),
            ...(it.meta?.caveats || []),
          ]),
        ],
        reason: it.finalReason,
        suggestedCommand: it.meta?.suggestedCommand || `wp pr merge ${it.stage0?.pr?.number || it.id} --repo ${it.stage0?.pr?.repo || ''}`,
      };
    })
    .sort((a, b) => b.impactScore - a.impactScore);

  const ACTIVE_LEAD_BUCKETS = new Set([
    CORE_BUCKETS.PENDING,
    CORE_BUCKETS.DEFERRED,
    PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY,
  ]);
  const stage0EligibleUnverified = items
    .filter(
      (it) =>
        ACTIVE_LEAD_BUCKETS.has(it.bucket) &&
        it.stage0?.manualMergeEligibility?.eligible === true
    )
    .map((it) => {
      const imp = adjustedImpactFor(it, reverseBlocksByKey);
      return {
        key: it.key,
        bucket: it.bucket,
        ciTier: it.stage0?.checks?.ciTier || 'unknown',
        impactScore: imp.impactScore,
        blocksPRs: imp.blocksPRs,
        cautions: it.stage0?.manualMergeEligibility?.cautions || [],
        reason: it.finalReason || 'Not yet triple-verified by LLM stages',
      };
    })
    .sort((a, b) => b.impactScore - a.impactScore);

  return {
    generatedAt: new Date().toISOString(),
    adapter: 'pr-fleet',
    scope: fleetSnapshot?.scope || config?.adapterOpts || {},
    status: summary.status,
    progress: { done: summary.done, total: summary.total },
    counts: summary.counts,
    fleetBottleneck: fleetSnapshot?.ciDoctor?.bottleneck || null,
    ciDoctorVerdict: fleetSnapshot?.ciDoctor?.verdict || null,
    mergeLines: fleetSnapshot?.mergeLines || [],
    runnerPool: fleetSnapshot?.runnerPool || null,
    quotaGuard: fleetSnapshot?.quotaGuard || null,
    serverStatus: fleetSnapshot?.serverStatus || null,
    verifiedManualMergeCandidates: manualCandidates,
    stage0EligibleNotYetVerified: stage0EligibleUnverified,
    nudgeVerified: byBucket(PR_FLEET_BUCKETS.NUDGE_VERIFIED).map((it) => ({
      key: it.key,
      title: it.title,
      url: it.url,
      blocksPRs: mergedStackBlocksFor(it, reverseBlocksByKey).blocksPRs,
      nudgeKind: it.meta?.nudgeKind || 'other',
      action: it.meta?.recommendedAction || it.finalReason,
      suggestedCommand: it.meta?.suggestedCommand || '',
      reason: it.finalReason,
    })),
    needsRearchitect: byBucket(PR_FLEET_BUCKETS.NEEDS_REARCHITECT).map((it) => ({
      key: it.key,
      title: it.title,
      url: it.url,
      blocksPRs: mergedStackBlocksFor(it, reverseBlocksByKey).blocksPRs,
      churnReasons: it.stage0?.churn?.reasons || [],
      action: it.meta?.recommendedAction || it.finalReason,
      reason: it.finalReason,
    })),
    overlapOrSuperseded: byBucket(PR_FLEET_BUCKETS.OVERLAP_SUPERSEDED).map((it) => ({
      key: it.key,
      title: it.title,
      url: it.url,
      blocksPRs: mergedStackBlocksFor(it, reverseBlocksByKey).blocksPRs,
      deterministic: Boolean(it.stage0?.shortCircuit),
      action: it.meta?.recommendedAction || it.finalReason,
      reason: it.finalReason,
    })),
    escalatedOrPendingCrossVerify: [
      ...byBucket(PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY),
      ...byBucket(PR_FLEET_BUCKETS.ESCALATED),
    ].map((it) => ({
      key: it.key,
      bucket: it.bucket,
      title: it.title,
      blocksPRs: mergedStackBlocksFor(it, reverseBlocksByKey).blocksPRs,
      reason: it.finalReason,
      hardGateRejected: Boolean(it.meta?.hardGateRejected),
    })),
    overlapClustersByRepo: fleetSnapshot?.overlapClustersByRepo || {},
  };
}

export function formatPrFleetReport(state, summary, config, fleetSnapshot = null) {
  const snap = fleetSnapshot || loadFleetSnapshotFromDisk(config?.stateDir);
  const labels = modelLabels(config);
  const items = state.order.map((k) => state.items[k]).filter(Boolean);
  const byBucket = (b) => items.filter((it) => it.bucket === b);
  const reverseBlocksByKey = buildReverseBlocksIndex(items);

  const lines = [
    '# PR Fleet & Merge-Line Assessment Report',
    '',
    '> **Grounding & Agent Presentation Rules (Zero-Hallucination Contract):**',
    '> - Every fact below comes from live Waypoint APIs, read-only `git merge-tree` plumbing, and multi-stage verified local/free-model review (`0` Claude/Gemini quota spent).',
    '> - **NEVER** promote PRs from `pending_cross_verify`, `escalated`, or `Stage 0 eligible (unverified)` into "Verified Manual Merge Candidates".',
    '> - Always preserve exact PR numbers, short SHAs, CI tiers (`full_green` vs `draft_green`), and caveats verbatim.',
    '',
    `- **Status:** ${summary.status} (${summary.done}/${summary.total} PRs finished)`,
    `- **Snapshot collected:** ${snap?.collectedAt || summary.updatedAt}`,
    `- **Verification chain:** Stage 0 deterministic (0 tokens) -> Stage 1 ${labels.investigator} -> Stage 2 ${labels.reviewer} -> Stage 3 ${labels.crossVerifier}`,
    '',
    '## Fleet Health, Merge Lines & Bottlenecks (Deterministic Stage 0)',
    '',
  ];

  if (snap?.ciDoctor?.bottleneck) {
    const b = snap.ciDoctor.bottleneck;
    lines.push(`- **Primary Bottleneck (${b.kind || 'unknown'}):** ${b.summary || `${b.repo} (${b.base})`}`);
    for (const ev of b.evidence || []) {
      lines.push(`  - ${ev}`);
    }
  } else {
    lines.push('- **Primary Bottleneck:** None reported by `wp ci doctor`.');
  }

  if (Array.isArray(snap?.mergeLines) && snap.mergeLines.length > 0) {
    lines.push('', '### Merge Lines', '| Repo | Base | Armed | Front PR | Front Wait | Stalled? | Merges 6h/24h/7d |', '|---|---|---:|---|---|---|---|');
    for (const ml of snap.mergeLines) {
      const front = ml.frontNumber ? `#${ml.frontNumber} (${ml.frontState || '?'})` : '—';
      lines.push(
        `| \`${ml.repo}\` | \`${ml.base || 'main'}\` | ${ml.armedCount ?? 0} | ${front} | ${ml.frontWait || '—'} | ${ml.stalled ? 'YES' : 'no'} | ${ml.merges6h ?? '?'}/${ml.merges24h ?? '?'}/${ml.merges7d ?? '?'} |`
      );
    }
  }

  if (snap?.runnerPool) {
    const rp = snap.runnerPool;
    lines.push(
      '',
      `### CI Runner Pool`,
      `- **Slots:** ${rp.busy ?? '?'}/${rp.capacity ?? '?'} busy, ${rp.queued ?? 0} queued, ${rp.blocked ?? 0} blocked on other jobs`
    );
    for (const h of rp.hosts || []) {
      const diskGb = Number.isFinite(h.diskFreeGb) ? `${h.diskFreeGb}G free` : '?';
      lines.push(
        `  - \`${h.name}\`: ${h.running}/${h.capacity} running, load1=${h.load1 ?? '?'}, ${diskGb}, health=${h.health || '?'}, labels=${(h.labels || []).join(',')}`
      );
    }
  }

  if (snap?.babysitRounds) {
    const br = snap.babysitRounds;
    lines.push(
      `- **Babysitter rounds (${br.days || 7}d):** ${br.classed || 0} classified — nothing_pushed=${br.nothingPushed || 0}, repeat=${br.repeat || 0}, caused=${br.caused || 0}, ci_or_conflict=${br.ciOrConflict || 0}, new=${br.new || 0}`
    );
  }

  if (snap?.quotaGuard) {
    const qg = snap.quotaGuard;
    const pct = qg.weekPercent != null ? ` (week=${qg.weekPercent}% vs even=${qg.weekEven ?? '?'}%)` : '';
    const rst = qg.resetsAt ? `, resets=${qg.resetsAt}` : '';
    lines.push(`- **Claude Quota Guard:** hold=${qg.holdActive ? 'ACTIVE' : 'none'}${pct}${rst}${qg.breach ? ' [BREACH]' : ''}`);
  }

  if (Array.isArray(snap?.ciDoctor?.warnings) && snap.ciDoctor.warnings.length > 0) {
    lines.push('', '### CI Doctor Warnings & Alerts');
    for (const w of snap.ciDoctor.warnings.slice(0, 12)) {
      lines.push(`- **[${w.level || 'WARN'}]** ${w.summary}${w.next ? ` (\`${w.next}\`)` : ''}`);
    }
  }

  lines.push(
    '',
    '## Triage Summary Counts',
    '| Bucket | Count | Meaning |',
    '|---|---:|---|',
    `| \`verified_manual_merge\` | ${summary.counts.verified_manual_merge || 0} | Triple-verified safe candidate for manual merge (passed all Stage 0 hard gates + Qwen4 ×2 + Cross-Family) |`,
    `| \`nudge_verified\` | ${summary.counts.nudge_verified || 0} | Verified actionable nudge needed (arm/undraft, resume babysit, merge base, fix CI/comments) |`,
    `| \`needs_rearchitect\` | ${summary.counts.needs_rearchitect || 0} | Verified whack-a-mole / churn PR needing architectural diagnosis |`,
    `| \`overlap_superseded\` | ${summary.counts.overlap_superseded || 0} | Already landed on main (0-diff) or superseded/overlapping cluster to consolidate |`,
    `| \`blocked_waiting\` | ${summary.counts.blocked_waiting || 0} | Waiting on human decision, external quota reset, or active audit |`,
    `| \`stacked_waiting_parent\` | ${summary.counts.stacked_waiting_parent || 0} | Clean stacked child waiting solely on open parent PR |`,
    `| \`healthy_moving\` | ${summary.counts.healthy_moving || 0} | Actively progressing normally (no intervention needed) |`,
    `| \`pending_cross_verify\` | ${summary.counts.pending_cross_verify || 0} | Passed Qwen4 ×2; awaiting free cross-family Stage 3 verification (NOT yet verified!) |`,
    `| \`escalated\` | ${summary.counts.escalated || 0} | Fail-closed hold: reviewer disagreement, hard-gate rejection, or low confidence |`,
    `| \`deferred\` / \`pending\` | ${(summary.counts.deferred || 0) + (summary.counts.pending || 0)} | Pending or transiently deferred |`,
    ''
  );

  // Section 1: Verified Manual Merge Candidates
  const manual = byBucket(PR_FLEET_BUCKETS.VERIFIED_MANUAL_MERGE).sort(
    (a, b) =>
      adjustedImpactFor(b, reverseBlocksByKey).impactScore -
      adjustedImpactFor(a, reverseBlocksByKey).impactScore
  );
  lines.push(`## 1. Verified Manual Merge Candidates (${manual.length})`, '');
  if (manual.length === 0) {
    lines.push('_(No PRs have triple-verified as safe manual merge candidates.)_', '');
  } else {
    for (const it of manual) {
      const pr = it.stage0?.pr || {};
      const git = it.stage0?.git || {};
      const ciTier = it.meta?.ciTier || it.stage0?.checks?.ciTier || 'unknown';
      const caveats = [
        ...new Set([
          ...(it.stage0?.manualMergeEligibility?.cautions || []),
          ...(it.meta?.caveats || []),
        ]),
      ];
      const imp = adjustedImpactFor(it, reverseBlocksByKey);
      const impact = imp.impactSignals.join('; ') || it.meta?.unblockImpact || 'Clean standalone PR';
      const cmd = it.meta?.suggestedCommand || `wp pr merge ${pr.number} --repo ${pr.repo}`;
      lines.push(
        `- **${it.key}** (\`${pr.baseRef || 'main'} ← ${pr.headRef || '?'}\`, \`${String(pr.headSha || '').slice(0, 7)}\`) — ${it.title}`,
        `  - **CI tier:** \`${ciTier}\` | **Git merge-tree:** \`${git.mergeDefault?.status || '?'}\` (+${git.aheadDefault ?? '?'}/-${git.behindDefault ?? '?'}) | **Open comments/findings:** 0/0`,
        `  - **Unblock impact:** ${impact} (score ${imp.impactScore})`,
        `  - **Verification rationale:** ${it.finalReason}`,
        ...(caveats.length ? [`  - **Caveats:** ${caveats.join(' | ')}`] : []),
        `  - **Suggested command:** \`${cmd}\``
      );
    }
    lines.push('');
  }

  // Stage-0 eligible PRs still awaiting LLM verification (NEVER includes escalated/rejected or closed_external PRs).
  const activeLeadBuckets = new Set([
    CORE_BUCKETS.PENDING,
    CORE_BUCKETS.DEFERRED,
    PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY,
  ]);
  const stage0OnlyManual = items
    .filter(
      (it) =>
        activeLeadBuckets.has(it.bucket) &&
        it.stage0?.manualMergeEligibility?.eligible === true
    )
    .sort(
      (a, b) =>
        adjustedImpactFor(b, reverseBlocksByKey).impactScore -
        adjustedImpactFor(a, reverseBlocksByKey).impactScore
    );
  if (stage0OnlyManual.length > 0) {
    lines.push(`### Stage-0 Eligible Manual Merge Leads (NOT Yet Triple-Verified — Run \`--run\` Before Merging) (${stage0OnlyManual.length})`, '');
    for (const it of stage0OnlyManual) {
      const elig = it.stage0?.manualMergeEligibility || {};
      const imp = adjustedImpactFor(it, reverseBlocksByKey);
      lines.push(
        `- **${it.key}** [bucket=\`${it.bucket}\`, ci=\`${elig.ciTier}\`, score=${imp.impactScore}] — ${it.title}`,
        `  - Impact: ${imp.impactSignals.join('; ') || 'standalone'}${elig.cautions?.length ? ` | Cautions: ${elig.cautions.join(' ; ')}` : ''}`
      );
    }
    lines.push('');
  }

  // Section 2: Stacking & Overlap Map (recompute reverse blocksPRs across all collected items too!)
  lines.push('## 2. Stacking & Overlap Map (Deterministic Git + Waypoint)', '');
  const blocksFor = (it) => mergedStackBlocksFor(it, reverseBlocksByKey).blocksPRs;
  const stackedItems = items.filter(
    (it) => it.stage0?.stack?.isStacked || blocksFor(it).length > 0
  );
  if (stackedItems.length === 0) {
    lines.push('- **Stacked chains:** None detected.', '');
  } else {
    lines.push('### Stacked Chains & Dependencies', '| PR | Base | Stacked On / After | Blocks | State / CI | Bucket |', '|---|---|---|---|---|---|');
    for (const it of stackedItems.sort((a, b) => (a.stage0?.stack?.stackDepth || 0) - (b.stage0?.stack?.stackDepth || 0))) {
      const st = it.stage0?.stack || {};
      const pr = it.stage0?.pr || {};
      const parentsList = [
        ...(st.allParents || []).map((n) => `#${n}`),
        ...(st.externalParents || []),
      ];
      const parents = parentsList.join(', ') || '—';
      const blocks = blocksFor(it).map((n) => `#${n}`).join(', ') || '—';
      lines.push(
        `| **${it.key}** | \`${st.baseRef || 'main'}\` | ${parents} | ${blocks} | ${pr.state || '?'} / \`${it.stage0?.checks?.ciTier || '?'}\` | \`${it.bucket}\` |`
      );
    }
    lines.push('');
  }

  const clustersByRepo = snap?.overlapClustersByRepo || {};
  const allClusters = Object.entries(clustersByRepo).flatMap(([repo, cls]) =>
    (cls || []).map((c) => ({ repo, ...c }))
  );
  if (allClusters.length > 0) {
    lines.push(`### Shared-File Overlap Clusters (${allClusters.length})`, '');
    for (const c of allClusters) {
      const uncheckedNote =
        c.uncheckedPairCount > 0 ? `, **${c.uncheckedPairCount} unchecked pair(s)** (cap reached)` : '';
      const conflictNote =
        c.conflictPairCount > 0
          ? `**${c.conflictPairCount} CONFLICTING pair(s)**${uncheckedNote}`
          : c.uncheckedPairCount > 0
            ? `0 detected conflicts (${c.uncheckedPairCount} pair(s) unchecked)`
            : '0 hunk conflicts (clean pairwise merge-tree)';
      lines.push(
        `- **${c.repo}** PRs ${c.prs.map((n) => `#${n}`).join(', ')} — ${conflictNote}; shared files (${c.sharedFiles.length}): ${c.sharedFiles.slice(0, 6).map((f) => `\`${f}\``).join(', ')}`
      );
      const conflictPairs = (c.pairs || []).filter((p) => p.mergeStatus === 'conflict');
      for (const pair of conflictPairs.slice(0, 12)) {
        lines.push(`  - CONFLICT \`#${pair.low} <-> #${pair.high}\`: ${(pair.conflictFiles || []).slice(0, 5).join(', ')}`);
      }
      if (conflictPairs.length > 12) {
        lines.push(`  - _(... and ${conflictPairs.length - 12} more conflicting pairs; full matrix in \`fleet-snapshot.json\`)_`);
      }
    }
    lines.push('');
  }

  const superseded = byBucket(PR_FLEET_BUCKETS.OVERLAP_SUPERSEDED);
  if (superseded.length > 0) {
    lines.push(`### Verified Already-on-Main / Superseded / Consolidate (${superseded.length})`, '');
    for (const it of superseded) {
      lines.push(`- **${it.key}** — ${it.title}\n  - Reason: ${it.finalReason}${it.meta?.recommendedAction ? `\n  - Action: ${it.meta.recommendedAction}` : ''}`);
    }
    lines.push('');
  }

  const renderSection = (heading, bucket, emptyMsg) => {
    const list = byBucket(bucket);
    lines.push(`## ${heading} (${list.length})`, '');
    if (!list.length) {
      lines.push(`_(${emptyMsg})_`, '');
      return;
    }
    for (const it of list) {
      const pr = it.stage0?.pr || {};
      const checks = it.stage0?.checks || {};
      const open = it.stage0?.openItems || {};
      const bits = [
        `state=\`${pr.state || '?'}\``,
        `armed=${pr.armed ? 'yes' : 'NO'}`,
        `ci=\`${checks.ciTier || '?'}\``,
        `todo=${open.todoCommentsCount || 0}c/${open.blockingOpenFindingsCount || 0}f`,
        `babysit=\`${it.stage0?.babysit?.state || 'none'}\``,
      ];
      lines.push(`- **${it.key}** (${bits.join(', ')}) — ${it.title}`);
      lines.push(`  - ${it.finalReason || it.meta?.rootCause || 'No summary'}`);
      if (it.meta?.recommendedAction && it.meta.recommendedAction !== 'none') {
        lines.push(`  - **Action:** ${it.meta.recommendedAction}`);
      }
      if (it.meta?.suggestedCommand) {
        lines.push(`  - **Command:** \`${it.meta.suggestedCommand}\``);
      }
    }
    lines.push('');
  };

  renderSection('3. PRs Needing a Nudge (Verified Actionable)', PR_FLEET_BUCKETS.NUDGE_VERIFIED, 'none');
  renderSection('4. Whack-a-Mole & Architectural Diagnosis Needed', PR_FLEET_BUCKETS.NEEDS_REARCHITECT, 'none');
  renderSection('5. Blocked Waiting on Human / External / Quota', PR_FLEET_BUCKETS.BLOCKED_WAITING, 'none');

  const holds = [
    ...byBucket(PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY),
    ...byBucket(PR_FLEET_BUCKETS.ESCALATED),
    ...byBucket(CORE_BUCKETS.DEFERRED),
  ];
  lines.push(`## 6. Escalated / Pending Cross-Verify / Deferred (${holds.length})`, '');
  if (!holds.length) {
    lines.push('_(none)_', '');
  } else {
    for (const it of holds) {
      lines.push(`- **${it.key}** [\`${it.bucket}\`] — ${it.title}\n  - ${it.finalReason}`);
    }
    lines.push('');
  }

  const quiet = [
    ...byBucket(PR_FLEET_BUCKETS.HEALTHY_MOVING),
    ...byBucket(PR_FLEET_BUCKETS.STACKED_WAITING_PARENT),
    ...byBucket(CORE_BUCKETS.PENDING),
  ];
  lines.push(`## 7. Healthy Moving, Stacked-Waiting-Parent & Unprocessed (${quiet.length})`, '');
  if (!quiet.length) {
    lines.push('_(none)_', '');
  } else {
    lines.push('| PR | Bucket | CI | Git vs Default | Babysit | Note |', '|---|---|---|---|---|---|');
    for (const it of quiet) {
      const git = it.stage0?.git || {};
      const gTxt = git.refAvailable
        ? `${git.mergeDefault?.status || '?'} (+${git.aheadDefault ?? '?'}/-${git.behindDefault ?? '?'})`
        : 'no-local-git';
      const note = String(it.finalReason || it.stage0?.readiness?.reasons?.slice(0, 2).join('; ') || '').replaceAll('|', '/').slice(0, 120);
      lines.push(
        `| **${it.key}** | \`${it.bucket}\` | \`${it.stage0?.checks?.ciTier || it.raw?.ci || '?'}\` | ${gTxt} | \`${it.stage0?.babysit?.state || '?'}\` | ${note} |`
      );
    }
    lines.push('');
  }

  return lines.join('\n');
}

export function createPrFleetAdapter() {
  let cachedFleetSnapshot = null;
  let cachedRepoMap = null;
  let cachedGitPlumbingByRepo = {};
  let cachedStackByKey = {};
  let cachedOpenPrNumsByRepo = new Map();
  let cachedLineInfoByKey = new Map();
  let cachedFrontKeys = new Set();
  let cachedCiDoctorWorkKeys = new Set();

  function buildStage1Prompt(rec, { evidenceFile, outputFile, rubricText }) {
    const stage0 = rec.stage0 || {};
    const repos = (stage0.readOnlyRepos || []).join(', ') || '(none mounted)';
    const elig = stage0.manualMergeEligibility || {};
    const rubricBlock = rubricText ? `\n## Persistent Rubric Extensions\n${rubricText}\n` : '';
    return [
      `You are a strictly READ-ONLY Stage 1 PR Fleet Investigator assessing ${rec.key}.`,
      'DO NOT modify any code, git state, or Waypoint state. Never attempt to merge, push, comment, or mutate anything.',
      rubricBlock,
      '## Inputs',
      `- Pre-collected deterministic evidence bundle (READ THIS FIRST — authoritative ground truth from live Waypoint APIs + git merge-tree plumbing): ${evidenceFile}`,
      `- Read-only local repository checkout (for targeted diff/file inspection when needed): ${repos}`,
      `- Required output JSON file: ${outputFile}`,
      '',
      '## Deterministic Hard Gates (YOU CANNOT OVERRIDE THESE)',
      `- Stage 0 observed ci_tier: "${stage0.checks?.ciTier || 'none'}" (your output ci_tier MUST match this exact value).`,
      `- Stage 0 manual_merge_eligibility.eligible: ${Boolean(elig.eligible)}`,
      ...(elig.hardBlockers?.length ? [`- Stage 0 HARD BLOCKERS (forbid manual_merge_candidate): ${elig.hardBlockers.join(' | ')}`] : []),
      ...(elig.cautions?.length
        ? [
            `- Stage 0 CAUTIONS (MUST be disclosed in risks_and_caveats if manual_merge_candidate): ${elig.cautions.join(' | ')}`,
            `- Stage 0 CAUTION CODES (MUST ALL be listed in acknowledged_cautions if manual_merge_candidate): ${JSON.stringify(elig.cautionCodes || [])}`,
          ]
        : []),
      '',
      '## Efficiency & Grounding Rules (CRITICAL FOR LOCAL MODEL SPEED)',
      '- Keep internal reasoning **brief and direct (<150 words)** — do not over-analyze or re-summarize `evidence.json`.',
      '- Read `evidence.json` FIRST. If `evidence.json` already settles the verdict (which it does for almost every PR), write `outputFile` IMMEDIATELY on your next turn without reading extra repository files.',
      '- Every entry in `evidence[]` MUST be `{"source": "<structured-key>", "detail": "<verified prose fact>"}`. Put prose ONLY in `detail`. `source` MUST be an exact subsystem key (`evidence.json`, `ci_doctor`, `ci_line`, `readiness`, `todo`, `babysit`, `churn`, `git_merge_tree`, `overlaps`, `checks`), `evidence.json: <dot.path>`, `<subsystem>: <exact PR/ID/check/SHA/file>`, or a standalone PR ref / issue key / ID / check / SHA / existing file path.',
      '- NEVER fabricate PR numbers, check statuses, or file paths. NEVER inspect `.git/` internals.',
      '- Only read at most 1-2 targeted source snippets if `evidence.json` has a concrete ambiguity that source code resolves.',
      '',
      '## Verdict Definitions (Fail Closed — Bad Merge Advice Causes Production Outages)',
      '- `manual_merge_candidate`: ONLY when Stage 0 `eligible === true`, merge-tree is clean, 0 open comments/blocking current-head findings, directly on default branch, AND merging provides concrete value (unblocks merge line, unblocks stacked children, fixes a bottleneck, or clean ready work). MUST disclose `draft_green` caveat if applicable.',
      '- `nudge_actionable`: PR is stuck and needs a concrete safe nudge (`arm_or_undraft`, `resume_babysit`, `merge_base`, `resolve_conflicts`, `fix_ci`, `address_reviews`, `unstick_audit`, `consolidate_overlap`).',
      '- `needs_architectural_diagnosis`: Evidence shows whack-a-mole churn (repeated rounds/findings on the same files/hunks, fix-induced regressions, or active churn hold) requiring `rearchitect`/`simplify`/`narrow` rather than another patch.',
      '- `overlap_or_superseded`: Already landed on default branch, superseded by another PR, or duplicate/overlapping cluster that should be consolidated/stacked/closed together.',
      '- `blocked_waiting_external`: Waiting legitimately on a human decision/request, external quota reset, or an active non-stalled check/audit.',
      '- `stacked_waiting_parent`: Stacked child PR cleanly waiting on an open parent PR.',
      '- `healthy_moving`: Progressing normally; no intervention needed.',
      '- `unsure_escalate`: Any ambiguity or missing proof -> fail closed here!',
      '',
      '## Required Output Schema',
      `Write a single plain JSON object to ${outputFile} (and print it in a \`\`\`json code block):`,
      '{',
      '  "final": true,',
      `  "verdict": "${PR_STAGE1_VERDICTS.join('" | "')}",`,
      '  "confidence": "high" | "medium" | "low",',
      `  "ci_tier": "${stage0.checks?.ciTier || 'none'}",`,
      '  "root_cause": "concrete factual explanation of why the PR is in its current state (>=10 chars)",',
      '  "unblock_impact": "what merging/unblocking this PR unlocks (required if manual_merge_candidate)",',
      `  "nudge_kind": "${NUDGE_KINDS.join('" | "')}",`,
      '  "recommended_action": "exact concrete next step or none",',
      '  "suggested_command": "exact read-only or human-executable wp command (e.g. wp pr merge N, wp pr babysit N, wp pr diagnose N) or empty string",',
      `  "acknowledged_cautions": ${JSON.stringify(elig.cautionCodes || [])},`,
      '  "risks_and_caveats": ["explicit caveats, e.g. draft-tier CI only, sibling overlaps, stale pre-head rows"],',
      '  "summary": "2-4 sentence grounded factual summary (>=20 chars)",',
      '  "evidence": [{"source": "evidence.json or known ref/file", "detail": "exact verified fact (>=8 chars)"}]',
      '}',
    ].join('\n');
  }

  function buildStage2Prompt(rec, { evidenceFile, outputFile, rubricText }) {
    const stage0 = rec.stage0 || {};
    const s1Val = rec.stages?.stage1?.value || {};
    const repos = (stage0.readOnlyRepos || []).join(', ') || '(none mounted)';
    const rubricBlock = rubricText ? `\n## Persistent Rubric Extensions\n${rubricText}\n` : '';
    return [
      `You are a FRESH, INDEPENDENT ADVERSARIAL Stage 2 Reviewer challenging Stage 1's assessment of ${rec.key}.`,
      'Your mission is to CATCH MISTAKES, HALLUCINATIONS, AND UNSAFE RECOMMENDATIONS before they reach the human operator.',
      'DO NOT modify any code, git state, or Waypoint state.',
      rubricBlock,
      '## Inputs',
      `- Ground-truth evidence bundle: ${evidenceFile}`,
      `- Read-only local repo: ${repos}`,
      '- Stage 1 proposal to attack:',
      '```json',
      JSON.stringify(s1Val, null, 2),
      '```',
      `- Required output JSON file: ${outputFile}`,
      '',
      '## Adversarial Attack Checklist (Keep thinking brief <150 words; read evidence.json first, then write outputFile directly unless 1 targeted file read is strictly required)',
      '1. Verify Stage 1 `ci_tier`, open comments/findings counts, stacking parents, and merge-tree status directly against `evidence.json`.',
      '2. If Stage 1 proposed `manual_merge_candidate`: try HARD to disqualify it! Check `manualMergeEligibility.eligible`, draft-tier CI caveats, pending checks, stale pre-head findings vs current-head findings, sibling hunk conflicts, or stacked parents. If ANY blocker exists or caveats were omitted -> `RECLASSIFY_NUDGE`, `REJECT_DOWNGRADE`, or `ESCALATE`.',
      '3. If Stage 1 proposed `nudge_actionable`: verify an active babysitter/CI run is NOT already handling it (nudging active healthy work wastes CI/quota).',
      '4. If Stage 1 proposed `overlap_or_superseded`: verify whether the PR holds unique unmerged improvements that must be preserved before closing.',
      '5. If Stage 1 proposed `needs_architectural_diagnosis`: verify actual multi-round churn / repeat findings, not just a large first review.',
      '',
      '## Required Output Schema',
      `Write a single plain JSON object to ${outputFile} (and print it in a \`\`\`json code block):`,
      '{',
      '  "final": true,',
      `  "verdict": "${PR_STAGE2_VERDICTS.join('" | "')}",`,
      '  "confidence": "high" | "medium" | "low",',
      '  "hard_gates_verified": true,',
      '  "critique": "concrete adversarial assessment citing verified facts (>=20 chars)",',
      '  "counter_evidence": ["counter-facts found, or empty array"],',
      '  "refined_action": "optional tighter action if APPROVE or RECLASSIFY_NUDGE",',
      '  "refined_command": "optional tighter wp command",',
      '  "evidence": [{"source": "evidence.json or known ref/file", "detail": "independently verified fact (>=8 chars)"}]',
      '}',
    ].join('\n');
  }

  function buildStage3Prompt(rec, { evidenceFile, outputFile, rubricText, config }) {
    const stage0 = rec.stage0 || {};
    const s1Val = rec.stages?.stage1?.value || {};
    const s2Val = rec.stages?.stage2?.value || {};
    const effectiveVerdict = rec?.meta?.effectiveVerdict || s1Val.verdict;
    const repos = (stage0.readOnlyRepos || []).join(', ') || '(none mounted)';
    const labels = modelLabels(config);
    const rubricBlock = rubricText ? `\n## Persistent Rubric Extensions\n${rubricText}\n` : '';
    return [
      `You are an INDEPENDENT CROSS-FAMILY FINAL VERIFIER (Stage 3, ${labels.crossVerifier}) auditing the proposed PR fleet recommendation for ${rec.key}.`,
      `Proposed disposition: "${effectiveVerdict}" (after Stage 1 ${labels.investigator} and Stage 2 ${labels.reviewer}).`,
      'Because same-family models share blind spots, YOU are the final safety gate before this recommendation is presented to the human operator. Fail closed on any unproven claim.',
      'DO NOT modify any repo or Waypoint state.',
      rubricBlock,
      '## Inputs',
      `- Ground-truth evidence bundle: ${evidenceFile}`,
      `- Read-only local repo: ${repos}`,
      '- Stage 1:',
      '```json',
      JSON.stringify(s1Val, null, 2),
      '```',
      '- Stage 2:',
      '```json',
      JSON.stringify(s2Val, null, 2),
      '```',
      `- Required output JSON file: ${outputFile}`,
      '',
      '## Verification Rules',
      `- Confirm Stage 0 ci_tier ("${stage0.checks?.ciTier || 'none'}") in ci_tier_confirmed.`,
      '- `APPROVE_VERDICT`: ONLY when evidence.json proves the recommendation is accurate, safe, and discloses all caveats (especially `draft_green` CI, sibling conflicts, and stacking order).',
      '- `DOWNGRADE_TO_NUDGE`: PR is NOT safe to merge manually (or not ready for proposed disposition), but has a clear safe nudge action instead.',
      '- `REJECT_ESCALATE`: Claims are unproven, contradictory, or risky -> fail closed.',
      '',
      '## Required Output Schema',
      `Write a single plain JSON object to ${outputFile} (and print it in a \`\`\`json code block):`,
      '{',
      '  "final": true,',
      `  "verdict": "${PR_STAGE3_VERDICTS.join('" | "')}",`,
      '  "confidence": "high" | "medium" | "low",',
      `  "ci_tier_confirmed": "${stage0.checks?.ciTier || 'none'}",`,
      '  "rationale": "concise independent verification rationale (>=20 chars)",',
      '  "caveats": ["must include all relevant caveats"],',
      '  "final_action": "final crisp recommended action",',
      '  "final_command": "final wp command or empty string",',
      '  "evidence": [{"source": "evidence.json or known ref/file", "detail": "verified fact (>=8 chars)"}]',
      '}',
    ].join('\n');
  }

  return {
    name: 'pr-fleet',
    knownBuckets: Object.values(PR_FLEET_BUCKETS),
    inProgressBuckets: [
      PR_FLEET_BUCKETS.PENDING,
      PR_FLEET_BUCKETS.DEFERRED,
      PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY,
    ],
    externalCloseBucket: PR_FLEET_BUCKETS.CLOSED_EXTERNAL,
    escalatedBucket: PR_FLEET_BUCKETS.ESCALATED,
    resumeStageIds: ['stage3'],
    bucketTones: {
      [PR_FLEET_BUCKETS.VERIFIED_MANUAL_MERGE]: 'good',
      [PR_FLEET_BUCKETS.HEALTHY_MOVING]: 'good',
      [PR_FLEET_BUCKETS.STACKED_WAITING_PARENT]: 'neutral',
      [PR_FLEET_BUCKETS.NUDGE_VERIFIED]: 'info',
      [PR_FLEET_BUCKETS.NEEDS_REARCHITECT]: 'warn',
      [PR_FLEET_BUCKETS.OVERLAP_SUPERSEDED]: 'warn',
      [PR_FLEET_BUCKETS.BLOCKED_WAITING]: 'neutral',
      [PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY]: 'alert',
      [PR_FLEET_BUCKETS.ESCALATED]: 'alert',
      [PR_FLEET_BUCKETS.DEFERRED]: 'alert',
      [PR_FLEET_BUCKETS.PENDING]: 'muted',
      [PR_FLEET_BUCKETS.CLOSED_EXTERNAL]: 'muted',
    },

    getSourceVersion(item) {
      return [
        item.headSha || '',
        item.state || '',
        item.armed ? '1' : '0',
        item.ci || '',
        item.baseRef || '',
        String(item.pushes ?? 0),
        String(item.commentsTotal ?? 0),
        String(item.findingsTotal ?? 0),
        String(item.changesRequested ?? 0),
        item.supersededAt || '',
        item.urgent ? '1' : '0',
        item.gitMergeStatus || '',
        item.emptyDiffVsDefault ? '1' : '0',
        item.updatedAt || '',
      ].join(':');
    },

    summarizeStage0ForDashboard(item) {
      const s0 = item?.stage0;
      if (!s0) return null;
      return {
        shortCircuit: Boolean(s0.shortCircuit),
        ruleId: s0.ruleId || null,
        ciTier: s0.checks?.ciTier || null,
        eligibleManualMerge: Boolean(s0.manualMergeEligibility?.eligible),
        hardBlockers: s0.manualMergeEligibility?.hardBlockers || [],
        impactScore: s0.manualMergeEligibility?.impactScore || 0,
        gitMerge: s0.git?.mergeDefault?.status || 'unknown',
        stackedOn: s0.stack?.allParents || [],
        blocksPRs: s0.stack?.blocksPRs || [],
      };
    },

    async listItems(config) {
      const wpCfg = waypointCfgFor(config);
      const opts = config?.adapterOpts || {};
      const reposFilter = Array.isArray(opts.repos)
        ? opts.repos.map((r) => String(r).trim()).filter(Boolean)
        : [];
      const projectFilter = String(opts.project || '').trim();
      const allRepos = Boolean(opts.allRepos);

      // Build pulls query (preserve --project alongside --repo when both are specified).
      const pulls = [];
      if (reposFilter.length > 0) {
        const seen = new Set();
        for (const repo of reposFilter) {
          const qs = new URLSearchParams({ state: 'open', repo });
          if (projectFilter && !allRepos) qs.set('project', projectFilter);
          const data = await wpApiGet(wpCfg, `/api/v1/pulls?${qs.toString()}`);
          for (const p of Array.isArray(data?.pulls) ? data.pulls : []) {
            const k = `${p.repo}#${p.number}`;
            if (!seen.has(k)) {
              seen.add(k);
              pulls.push(p);
            }
          }
        }
      } else {
        const qs = new URLSearchParams({ state: 'open' });
        if (projectFilter && !allRepos) qs.set('project', projectFilter);
        const data = await wpApiGet(wpCfg, `/api/v1/pulls?${qs.toString()}`);
        for (const p of Array.isArray(data?.pulls) ? data.pulls : []) {
          pulls.push(p);
        }
      }

      // Fetch fleet-level telemetry in parallel (all read-only, graceful on optional endpoints).
      const singleRepo = reposFilter.length === 1 ? reposFilter[0] : '';
      const repoQs = singleRepo ? `?repo=${encodeURIComponent(singleRepo)}` : '';
      const [doctorRes, ciStatusRes, ciLineRes, roundsRes, guardRes, guardLiveRes, serverRes] = await Promise.all([
        wpApiGetOptional(wpCfg, `/api/v1/ci/doctor${repoQs}`),
        wpApiGetOptional(wpCfg, '/api/v1/ci'),
        wpApiGetOptional(wpCfg, `/api/v1/ci/line${repoQs}`),
        wpApiGetOptional(wpCfg, '/api/v1/babysit/rounds?days=7'),
        wpApiGetOptional(wpCfg, '/api/v1/usage/guard?days=2'),
        wpApiGetOptional(wpCfg, '/api/v1/usage/guard/live?days=2'),
        wpApiGetOptional(wpCfg, '/api/v1/server/status'),
      ]);

      const doctor = doctorRes.value || null;
      const ciStatus = ciStatusRes.value || null;
      const ciLine = ciLineRes.value || null;
      const rounds = roundsRes.value || null;
      const guard = guardRes.value || null;
      const guardLive = guardLiveRes.value || null;
      const server = serverRes.value || null;

      // Index merge-line positions & front PRs.
      cachedLineInfoByKey = new Map();
      cachedFrontKeys = new Set();
      cachedCiDoctorWorkKeys = new Set();
      const mergeLines = [];

      for (const cw of Array.isArray(doctor?.ci_work) ? doctor.ci_work : []) {
        if (cw.repo && cw.number) cachedCiDoctorWorkKeys.add(`${cw.repo}#${cw.number}`);
      }

      const doctorLinesByRepo = new Map();
      for (const dl of Array.isArray(doctor?.lines) ? doctor.lines : []) {
        if (dl.repo) doctorLinesByRepo.set(`${dl.repo}:${dl.base || 'main'}`, dl);
      }

      for (const ln of Array.isArray(ciLine?.lines) ? ciLine.lines : []) {
        const repo = ln.repo || '';
        const base = ln.base || 'main';
        const armed = Array.isArray(ln.armed) ? ln.armed : [];
        const dl = doctorLinesByRepo.get(`${repo}:${base}`) || null;
        const stalled = Boolean(
          dl?.stalled ||
            (doctor?.bottleneck?.repo === repo && doctor?.bottleneck?.kind === 'stalled')
        );
        // Prefer `ci/doctor`'s authoritative front PR (e.g. #886), falling back to the
        // first armed PR that is NOT waiting on another PR via `merges after #N`.
        const doctorFrontNum = Number(dl?.front?.number || 0) || null;
        const front =
          (doctorFrontNum ? armed.find((a) => Number(a.number) === doctorFrontNum) : null) ||
          armed.find((a) => a.queued) ||
          armed.find((a) => !/merges?\s+after\s+#\d+/i.test(String(a.wait || ''))) ||
          armed[0] ||
          null;
        const frontNum = doctorFrontNum || front?.number || null;
        if (frontNum && repo) cachedFrontKeys.add(`${repo}#${frontNum}`);

        mergeLines.push({
          repo,
          base,
          armedCount: armed.length,
          frontNumber: frontNum,
          frontState: dl?.front?.state || front?.babysit || front?.state || '',
          frontWait: front?.wait || dl?.front?.wait || '',
          stalled,
          merges6h: dl?.merges_6h ?? null,
          merges24h: dl?.merges_24h ?? null,
          merges7d: dl?.merges_7d ?? null,
        });

        armed.forEach((a, idx) => {
          const key = `${repo}#${a.number}`;
          const isFront = frontNum ? Number(a.number) === frontNum : idx === 0;
          cachedLineInfoByKey.set(key, {
            position: isFront ? 1 : idx + 1,
            totalInLine: armed.length,
            isFrontOfLine: isFront,
            waitingBehind: isFront ? Math.max(0, armed.length - 1) : Math.max(0, armed.length - idx - 1),
            lineStalled: stalled,
            babysit: a.babysit || '',
            wait: a.wait || '',
            waitSince: a.wait_since || null,
            waitAgeHours: hoursSince(a.wait_since),
            queued: Boolean(a.queued),
          });
        });
      }

      // Discover local git repos & run read-only git plumbing once per repo.
      const extraDirs = [
        ...(opts.includeCwdRepo === false ? [] : [process.cwd()]),
        ...(Array.isArray(opts.extraRepoDirs) ? opts.extraRepoDirs : []),
      ];
      cachedRepoMap = discoverAllLocalRepos(config?.projectsRoot || '/projects', extraDirs);
      cachedGitPlumbingByRepo = {};
      cachedOpenPrNumsByRepo = new Map();

      const pullsByRepo = new Map();
      for (const p of pulls) {
        const r = String(p.repo || '');
        if (!pullsByRepo.has(r)) pullsByRepo.set(r, []);
        pullsByRepo.get(r).push(p);
        if (!cachedOpenPrNumsByRepo.has(r.toLowerCase())) cachedOpenPrNumsByRepo.set(r.toLowerCase(), new Set());
        cachedOpenPrNumsByRepo.get(r.toLowerCase()).add(Number(p.number));
      }

      for (const [repo, repoPulls] of pullsByRepo.entries()) {
        const localPath = cachedRepoMap.get(repo.toLowerCase()) || '';
        cachedGitPlumbingByRepo[repo.toLowerCase()] = collectRepoGitPlumbing(localPath, repoPulls, {
          noFetch: Boolean(opts.noFetch),
        });
      }

      const { stackByKey, overlapClustersByRepo } = buildStackingAndOverlapGraph(
        pulls,
        cachedGitPlumbingByRepo,
        cachedLineInfoByKey,
        new Map()
      );
      cachedStackByKey = stackByKey;

      const hosts = Array.isArray(ciStatus?.hosts) ? ciStatus.hosts : [];
      const capacity = hosts.reduce((s, h) => s + (Number(h.capacity) || 0), 0);
      const busy = hosts.reduce((s, h) => s + (Number(h.running) || 0), 0);
      const queuedJobs = Array.isArray(ciStatus?.queued) ? ciStatus.queued : null;
      const queuedCount = queuedJobs
        ? queuedJobs.filter((j) => String(j?.status || '').toLowerCase() !== 'blocked').length
        : Number(ciStatus?.queued ?? doctor?.pool?.queued ?? 0);
      const blockedCount = queuedJobs
        ? queuedJobs.filter((j) => String(j?.status || '').toLowerCase() === 'blocked').length
        : Array.isArray(ciStatus?.blocked)
          ? ciStatus.blocked.length
          : Number(ciStatus?.blocked ?? doctor?.pool?.blocked ?? 0);

      const latestCheck = Array.isArray(guard?.checks)
        ? guard.checks[0]
        : Array.isArray(guard?.daily?.checks)
          ? guard.daily.checks[0]
          : null;
      const liveHold = guardLive?.hold || guard?.hold || null;

      cachedFleetSnapshot = {
        collectedAt: new Date().toISOString(),
        scope: {
          repos: reposFilter,
          project: projectFilter,
          allRepos,
          noFetch: Boolean(opts.noFetch),
          deep: Boolean(opts.deep),
        },
        openPullCount: pulls.length,
        ciDoctor: doctor
          ? {
              verdict: doctor.verdict || null,
              bottleneck: doctor.bottleneck || null,
              urgentLane: doctor.urgent_lane || null,
              warnings: (Array.isArray(doctor.findings) ? doctor.findings : [])
                .filter((f) => String(f.level || '').toUpperCase() !== 'INFO')
                .slice(0, 20)
                .map((f) => ({
                  level: f.level || 'WARN',
                  summary: f.summary || f.title || '',
                  detail: String(f.detail || '').slice(0, 240),
                  next: f.next || '',
                })),
            }
          : null,
        mergeLines,
        runnerPool: ciStatus
          ? {
              busy,
              capacity,
              queued: queuedCount,
              blocked: blockedCount,
              hosts: hosts.map((h) => ({
                name: h.name || '',
                running: Number(h.running) || 0,
                capacity: Number(h.capacity) || 0,
                load1: h.load1 ?? null,
                diskFreeGb: h.disk_free ? Math.round(h.disk_free / 1e9) : null,
                health: h.health || 'ok',
                labels: Array.isArray(h.labels) ? h.labels : [],
              })),
            }
          : null,
        babysitRounds: rounds
          ? {
              days: rounds.days || 7,
              classed: rounds.classed || 0,
              merged: rounds.merged || 0,
              nothingPushed: rounds.class?.nothing_pushed || 0,
              repeat: rounds.class?.repeat || 0,
              caused: rounds.class?.caused || 0,
              ciOrConflict: rounds.class?.ci_or_conflict || 0,
              new: rounds.class?.new || 0,
            }
          : null,
        quotaGuard:
          guard || guardLive
            ? {
                holdActive: Boolean(
                  (liveHold &&
                    (liveHold.active === true ||
                      liveHold.rule ||
                      liveHold.reason ||
                      liveHold.since)) ||
                    guardLive?.hold_active ||
                    guard?.hold_active
                ),
                holdRule: String(liveHold?.rule || ''),
                holdReason: String(liveHold?.reason || liveHold?.why || ''),
                weekPercent: latestCheck?.week_percent ?? null,
                weekEven: latestCheck?.week_even ?? null,
                resetsAt: latestCheck?.resets_at || null,
                breach: Boolean(latestCheck?.breach),
              }
            : null,
        serverStatus: server
          ? {
              version: server.version || null,
              stalledCollectors: (Array.isArray(server.collectors) ? server.collectors : [])
                .filter((c) => c.stalled)
                .map((c) => ({ name: c.name, waiting: c.waiting, stalledSince: c.stalled_since })),
              problems: Array.isArray(server.problems) ? server.problems.slice(0, 10) : [],
            }
          : null,
        overlapClustersByRepo,
      };

      if (config?.stateDir) {
        fs.mkdirSync(config.stateDir, { recursive: true });
        fs.writeFileSync(
          path.join(config.stateDir, 'fleet-snapshot.json'),
          JSON.stringify(cachedFleetSnapshot, null, 2) + '\n',
          'utf8'
        );
      }

      // Priority-sort items so bounded --limit runs always evaluate the highest-impact PRs first.
      const decorated = pulls.map((p) => {
        const key = `${p.repo}#${p.number}`;
        const lineInfo = cachedLineInfoByKey.get(key) || null;
        const commentsTotal = (p.comments?.bots || 0) + (p.comments?.people || 0);
        const findingsTotal = Object.values(p.findings || {}).reduce((s, n) => s + (Number(n) || 0), 0);
        const gitEntry = cachedGitPlumbingByRepo[String(p.repo || '').toLowerCase()]?.byPrNumber?.[Number(p.number)] || null;
        return {
          id: p.id,
          key,
          project: p.repo || '',
          kind: `${p.state || 'open'}${p.armed ? '/armed' : '/unarmed'}`,
          title: p.title || '',
          url: p.url || '',
          createdAt: p.opened_at || '',
          updatedAt: p.last_activity || p.opened_at || '',
          repo: p.repo || '',
          number: Number(p.number),
          state: p.state || 'open',
          armed: Boolean(p.armed),
          urgent: Boolean(p.urgent || p.ci_urgent),
          ci: p.ci || '',
          baseRef: p.base_ref || 'main',
          headRef: p.head_ref || '',
          headSha: p.head_sha || '',
          pushes: Number(p.pushes) || 0,
          commentsTotal,
          findingsTotal,
          changesRequested: Number(p.changes_requested) || 0,
          supersededAt: p.superseded_at || '',
          gitMergeStatus: gitEntry?.mergeDefault?.status || '',
          emptyDiffVsDefault: Boolean(gitEntry?.emptyDiffVsDefault),
          priority: computeTriagePriority(p, {
            frontPrKeys: cachedFrontKeys,
            ciDoctorWorkKeys: cachedCiDoctorWorkKeys,
            lineInfo,
            defaultBranch:
              cachedGitPlumbingByRepo[String(p.repo || '').toLowerCase()]?.defaultBranch || '',
          }),
          summaryPayload: p,
        };
      });

      decorated.sort((a, b) => b.priority - a.priority || a.number - b.number);
      return decorated;
    },

    async collectEvidence(listedItem, config) {
      const wpCfg = waypointCfgFor(config);
      const prId = listedItem.id;
      const repo = listedItem.repo || listedItem.project || '';
      const number = Number(listedItem.number);
      const key = listedItem.key || `${repo}#${number}`;

      const [detailRes, readinessRes, todoRes, babysitRes, overlapsRes, churnRes] = await Promise.all([
        wpApiGetOptional(wpCfg, `/api/v1/pulls/${prId}`),
        wpApiGetOptional(wpCfg, `/api/v1/pulls/${prId}/readiness`),
        wpApiGetOptional(wpCfg, `/api/v1/pulls/${prId}/todo`),
        wpApiGetOptional(wpCfg, `/api/v1/pulls/${prId}/babysit`),
        wpApiGetOptional(wpCfg, `/api/v1/pulls/${prId}/overlaps`),
        wpApiGetOptional(wpCfg, `/api/v1/pulls/${prId}/churn`),
      ]);

      if (!detailRes.ok || !detailRes.value) {
        throw new Error(`Failed to fetch PR detail for ${key}: ${detailRes.error || 'empty response'}`);
      }

      const detail = detailRes.value;
      // Closed/merged since listItems -> closed_external immediately.
      if (detail.merged_at || detail.closed_at || detail.state === 'closed' || detail.state === 'merged') {
        return {
          collectedAt: new Date().toISOString(),
          shortCircuit: true,
          ruleId: 'live_pr_closed',
          bucket: PR_FLEET_BUCKETS.CLOSED_EXTERNAL,
          finalReason: `PR ${key} is already ${detail.merged_at ? 'merged' : 'closed'}`,
        };
      }

      const fetchErrors = {};
      const readinessFallback = detail.shipping?.readiness || null;
      if (!readinessRes.ok && !readinessFallback) fetchErrors.readiness = readinessRes.error || 'readiness fetch failed';
      if (!todoRes.ok) fetchErrors.todo = todoRes.error || 'todo fetch failed';
      if (!babysitRes.ok) fetchErrors.babysit = babysitRes.error || 'babysit fetch failed';
      if (!overlapsRes.ok) fetchErrors.overlaps = overlapsRes.error || 'overlaps fetch failed';
      const churnFallback = detail.churn || null;
      if (!churnRes.ok && !churnFallback) fetchErrors.churn = churnRes.error || 'churn fetch failed';

      const readiness = readinessRes.value || readinessFallback || { ready: false, reasons: [], notes: [] };
      const todo = todoRes.value || { checks: [], conflict: false, comments: [], findings: [] };
      const babysitRaw = babysitRes.value?.babysit || babysitRes.value || null;
      const serverOverlaps = Array.isArray(overlapsRes.value) ? overlapsRes.value : [];
      const churnRaw = churnRes.value || churnFallback || null;

      const checks = classifyChecks(detail, todo);
      const openItems = classifyOpenFindings(detail, todo);

      const repoPlumbing = cachedGitPlumbingByRepo[repo.toLowerCase()] || null;
      const defaultGitEntry = {
        available: false,
        refAvailable: false,
        refMatchesHeadSha: false,
        mergeDefault: { status: 'unknown', conflictFiles: [] },
        mergeBase: { status: 'unknown', conflictFiles: [] },
        changedFiles: [],
        changedFilesTotal: detail.changed_files || 0,
        emptyDiffVsDefault: false,
      };
      let gitEntry = repoPlumbing?.byPrNumber?.[number] || defaultGitEntry;
      const expectedHeadSha = detail.head_sha || gitEntry.expectedHeadSha || '';
      const freshBaseRef = detail.base_ref || gitEntry.baseRef || repoPlumbing?.defaultBranch || 'main';
      const cachedHeadMatches = Boolean(
        gitEntry.refAvailable &&
          gitEntry.resolvedSha &&
          (!expectedHeadSha || shaMatches(gitEntry.resolvedSha, expectedHeadSha))
      );
      const cachedBaseMatches = !detail.base_ref || !gitEntry.baseRef || detail.base_ref === gitEntry.baseRef;

      // If PR head_sha or base_ref advanced since listItems, refresh single-PR git plumbing
      // before trusting cached empty-diff / merge-tree proofs (c13213).
      let effectiveDefaultBranch = gitEntry.defaultBranch || repoPlumbing?.defaultBranch || 'main';
      let effectiveDefaultBranchVerified =
        gitEntry.defaultBranchVerified !== undefined
          ? Boolean(gitEntry.defaultBranchVerified)
          : repoPlumbing
            ? repoPlumbing.defaultBranchVerified !== false
            : false;
      let effectiveOriginDefaultSha = gitEntry.originDefaultSha || repoPlumbing?.originDefaultSha || '';
      if (repoPlumbing?.available && repoPlumbing.repoPath && (!cachedHeadMatches || !cachedBaseMatches)) {
        const refreshed = collectRepoGitPlumbing(
          repoPlumbing.repoPath,
          [{ ...detail, number }],
          { noFetch: Boolean(config?.adapterOpts?.noFetch), maxPairwiseMergeChecks: 0 }
        );
        if (refreshed?.byPrNumber?.[number]) {
          gitEntry = refreshed.byPrNumber[number];
          effectiveDefaultBranch = refreshed.defaultBranch || effectiveDefaultBranch;
          effectiveDefaultBranchVerified = refreshed.defaultBranchVerified !== false;
          effectiveOriginDefaultSha = refreshed.originDefaultSha || effectiveOriginDefaultSha;
        }
      }

      const refMatchesHeadSha = Boolean(
        gitEntry.refAvailable &&
          gitEntry.resolvedSha &&
          (!expectedHeadSha || shaMatches(gitEntry.resolvedSha, expectedHeadSha))
      );
      const baseMatchesEffective = !detail.base_ref || !gitEntry.baseRef || detail.base_ref === gitEntry.baseRef;

      const git = {
        available: Boolean(repoPlumbing?.available),
        gitFetched: Boolean(repoPlumbing?.gitFetched),
        gitFetchError: repoPlumbing?.gitFetchError || '',
        defaultBranch: effectiveDefaultBranch,
        defaultBranchVerified: effectiveDefaultBranchVerified,
        originDefaultSha: effectiveOriginDefaultSha,
        baseRef: freshBaseRef,
        headRef: detail.head_ref || gitEntry.headRef || '',
        expectedHeadSha,
        refAvailable: Boolean(gitEntry.refAvailable),
        resolvedSha: gitEntry.resolvedSha || '',
        refMatchesHeadSha,
        aheadDefault: refMatchesHeadSha ? (gitEntry.aheadDefault ?? null) : null,
        behindDefault: refMatchesHeadSha ? (gitEntry.behindDefault ?? null) : null,
        aheadBase: refMatchesHeadSha && baseMatchesEffective ? (gitEntry.aheadBase ?? null) : null,
        behindBase: refMatchesHeadSha && baseMatchesEffective ? (gitEntry.behindBase ?? null) : null,
        mergeDefault: refMatchesHeadSha
          ? gitEntry.mergeDefault || { status: 'unknown', conflictFiles: [] }
          : { status: 'unknown', conflictFiles: [] },
        mergeBase:
          refMatchesHeadSha && baseMatchesEffective
            ? gitEntry.mergeBase || { status: 'unknown', conflictFiles: [] }
            : { status: 'unknown', conflictFiles: [] },
        changedFilesTotal: refMatchesHeadSha
          ? gitEntry.changedFilesTotal || (gitEntry.changedFiles || []).length
          : Number(detail.changed_files) || 0,
        changedFiles: refMatchesHeadSha ? (gitEntry.changedFiles || []).slice(0, 50) : [],
        emptyDiffVsDefault: refMatchesHeadSha && Boolean(gitEntry.emptyDiffVsDefault),
        allCommitsAlreadyOnDefault: refMatchesHeadSha && Boolean(gitEntry.allCommitsAlreadyOnDefault),
      };

      // Sibling overlaps involving this PR from local git pairwise matrix:
      // always keep all conflicting pairs plus top 5 non-conflicting pairs (keeps evidence.json compact for local Qwen4).
      const allSiblingOverlaps = (repoPlumbing?.pairwiseOverlaps || [])
        .filter((pair) => pair.low === number || pair.high === number)
        .map((pair) => ({
          otherPr: pair.low === number ? pair.high : pair.low,
          sharedCount: pair.sharedCount,
          sharedFiles: pair.sharedFiles.slice(0, 6),
          mergeStatus: pair.mergeStatus,
          conflictFiles: (pair.conflictFiles || []).slice(0, 6),
        }));
      const preservedSiblings = allSiblingOverlaps.filter(
        (o) => o.mergeStatus === 'conflict' || o.mergeStatus === 'unchecked' || o.mergeStatus === 'unknown'
      );
      const cleanSiblings = allSiblingOverlaps
        .filter(
          (o) => o.mergeStatus !== 'conflict' && o.mergeStatus !== 'unchecked' && o.mergeStatus !== 'unknown'
        )
        .slice(0, 5);
      const siblingOverlaps = [...preservedSiblings, ...cleanSiblings];

      // Enrich stacking info with freshly fetched detail.base_ref, readiness reasons & server overlaps.
      const baseStack = cachedStackByKey[key] || {
        defaultBranch: effectiveDefaultBranch,
        defaultBranchVerified: effectiveDefaultBranchVerified,
        baseRef: freshBaseRef,
        baseIsDefault: !freshBaseRef || freshBaseRef === effectiveDefaultBranch,
        baseParent: null,
        mergesAfterParents: [],
        gitAncestryParents: [],
        allParents: [],
        blocksPRs: [],
        stackDepth: 0,
        isStacked: false,
      };
      const effectiveBaseIsDefault = !freshBaseRef || freshBaseRef === effectiveDefaultBranch;
      const lineInfo = cachedLineInfoByKey.get(key) || {
        position: 0,
        totalInLine: 0,
        isFrontOfLine: false,
        waitingBehind: 0,
        lineStalled: false,
        babysit: '',
        wait: '',
        waitSince: null,
        waitAgeHours: null,
        queued: false,
      };
      const openPrNums = cachedOpenPrNumsByRepo.get(repo.toLowerCase()) || null;
      const extraAfter = extractMergesAfter(
        babysitRaw?.wait || lineInfo.wait,
        readiness.reasons,
        serverOverlaps,
        detail.merge_after,
        { repo }
      ).filter((n) => n !== number && (!openPrNums || openPrNums.has(n)));
      const externalParents = extractExternalMergesAfter(
        babysitRaw?.wait || lineInfo.wait,
        readiness.reasons,
        detail.merge_after,
        { repo }
      );
      for (const parentNum of extraAfter) {
        const parentKey = `${repo}#${parentNum}`;
        const parentStack = cachedStackByKey[parentKey];
        if (!parentStack) continue;
        parentStack.blocksPRs = [
          ...new Set([...(parentStack.blocksPRs || []).map(Number), number]),
        ]
          .filter((n) => Number.isInteger(n) && n > 0)
          .sort((a, b) => a - b);
      }
      const allParents = [...new Set([...(baseStack.allParents || []), ...extraAfter])].sort((a, b) => a - b);
      const stack = {
        ...baseStack,
        defaultBranch: effectiveDefaultBranch,
        defaultBranchVerified: effectiveDefaultBranchVerified,
        baseRef: freshBaseRef,
        baseIsDefault: effectiveBaseIsDefault,
        mergesAfterParents: [...new Set([...(baseStack.mergesAfterParents || []), ...extraAfter])].sort((a, b) => a - b),
        allParents,
        externalParents,
        isStacked: !effectiveBaseIsDefault || allParents.length > 0 || externalParents.length > 0,
      };

      const roundList = Array.isArray(babysitRaw?.rounds) ? babysitRaw.rounds : [];
      const roundClassCounts = {};
      for (const r of roundList) {
        const cls = String(r.class || 'unknown');
        roundClassCounts[cls] = (roundClassCounts[cls] || 0) + 1;
      }

      const babysit = {
        active: Boolean(babysitRaw?.active),
        state: babysitRaw?.state || (babysitRaw ? 'stopped' : 'none'),
        wait: babysitRaw?.wait || lineInfo.wait || '',
        round: Number(babysitRaw?.round) || 0,
        maxRounds: Number(babysitRaw?.max_rounds) || 0,
        jobId: babysitRaw?.job_id || null,
        roundClassCounts,
        recentRounds: roundList.slice(-5).map((r) => ({
          n: r.n,
          sha: String(r.sha || '').slice(0, 7),
          class: r.class || '',
          at: r.at || null,
          endedAt: r.ended_at || null,
        })),
      };

      const churn = {
        holdActive: Boolean(churnRaw?.hold_active),
        tripped: Boolean(churnRaw?.report?.tripped),
        totalFindings: Number(churnRaw?.report?.total_findings) || 0,
        pushesWithFindings: Number(churnRaw?.report?.pushes_with_findings) || 0,
        maxFileRounds: Number(churnRaw?.report?.max_file_rounds) || 0,
        reasons: (Array.isArray(churnRaw?.report?.reasons) ? churnRaw.report.reasons : []).slice(0, 10),
      };

      const prSummary = {
        id: detail.id,
        repo,
        number,
        key,
        title: detail.title || '',
        url: detail.url || '',
        state: detail.state || 'open',
        wipAuto: Boolean(detail.wip_auto),
        armed: Boolean(detail.armed),
        ciUrgent: Boolean(detail.urgent || detail.ci_urgent || listedItem.summaryPayload?.urgent),
        baseRef: detail.base_ref || 'main',
        headRef: detail.head_ref || '',
        headSha: detail.head_sha || '',
        hoursOpen: Number.isFinite(detail.hours_open) ? Number(detail.hours_open.toFixed(1)) : null,
        hoursSinceActivity: hoursSince(detail.last_activity),
        pushes: Number(detail.pushes) || 0,
        additions: Number(detail.additions) || 0,
        deletions: Number(detail.deletions) || 0,
        changedFiles: Number(detail.changed_files) || 0,
        approvalsCount: Array.isArray(detail.approvals) ? detail.approvals.length : 0,
        changesRequested: Number(detail.changes_requested) || 0,
        supersededAt: detail.superseded_at || listedItem.summaryPayload?.superseded_at || null,
        supersededBy: Array.isArray(detail.superseded_by)
          ? detail.superseded_by
          : Array.isArray(listedItem.summaryPayload?.superseded_by)
            ? listedItem.summaryPayload.superseded_by
            : [],
        mergeable: detail.shipping?.mergeable ?? null,
        issues: (Array.isArray(detail.issues) ? detail.issues : []).map((i) => ({
          key: i.key || '',
          status: i.status || '',
          title: String(i.title || '').slice(0, 120),
        })),
      };

      const localRepoPath = cachedRepoMap?.get(repo.toLowerCase()) || '';
      const readOnlyRepos = localRepoPath && fs.existsSync(localRepoPath) ? [localRepoPath] : [];

      const evidence = {
        collectedAt: new Date().toISOString(),
        pr: prSummary,
        checks,
        openItems,
        todo: {
          conflict: Boolean(todo.conflict),
          failedChecksCount: Array.isArray(todo.checks) ? todo.checks.length : 0,
          commentsCount: openItems.todoCommentsCount,
          findingsCount: openItems.todoFindingsCount,
        },
        readiness: {
          ready: Boolean(readiness.ready),
          reasons: Array.isArray(readiness.reasons) ? readiness.reasons : [],
          notes: Array.isArray(readiness.notes) ? readiness.notes : [],
        },
        fetchErrors,
        reviewGate: detail.shipping?.gate
          ? {
              enabled: Boolean(detail.shipping.gate.enabled),
              state: String(detail.shipping.gate.state || ''),
              sha: String(detail.shipping.gate.sha || ''),
              open: Number(detail.shipping.gate.open) || 0,
              note: String(detail.shipping.gate.note || '').slice(0, 180),
            }
          : null,
        holds: (Array.isArray(detail.shipping?.holds) ? detail.shipping.holds : [])
          .filter((h) => !h.until)
          .slice(0, 10),
        babysit,
        churn,
        stack,
        git,
        mergeLine: lineInfo,
        siblingOverlaps: siblingOverlaps.slice(0, 15),
        serverOverlaps: serverOverlaps.slice(0, 10).map((o) => ({
          id: o.id,
          lowPr: o.low_pr_number,
          highPr: o.high_pr_number,
          status: o.status,
          severity: o.severity,
          action: o.action,
          conflictFiles: (o.conflict_files || []).slice(0, 8),
        })),
        inCiDoctorWork: cachedCiDoctorWorkKeys.has(key),
        fleetContext: {
          bottleneck: cachedFleetSnapshot?.ciDoctor?.bottleneck || null,
          runnerPool: cachedFleetSnapshot?.runnerPool
            ? {
                busy: cachedFleetSnapshot.runnerPool.busy,
                capacity: cachedFleetSnapshot.runnerPool.capacity,
                queued: cachedFleetSnapshot.runnerPool.queued,
              }
            : null,
          quotaGuard: cachedFleetSnapshot?.quotaGuard || null,
          frontPrNumbers: (cachedFleetSnapshot?.mergeLines || [])
            .filter((ml) => ml.repo === repo && ml.frontNumber)
            .map((ml) => ml.frontNumber),
        },
        readOnlyRepos,
      };

      evidence.manualMergeEligibility = evaluateManualMergeEligibility(evidence);
      const det = evaluatePrStage0(evidence, { deep: Boolean(config?.adapterOpts?.deep) });
      return {
        ...evidence,
        ...det,
      };
    },

    async reconcileState(state, listedByKey, config, { itemStepDir: stepDirFn, log = () => {} } = {}) {
      const deep = Boolean(config?.adapterOpts?.deep);
      for (const key of state.order) {
        const rec = state.items[key];
        const listedItem = listedByKey?.get(key);
        if (!rec || !listedItem) continue;
        if (rec.bucket === PR_FLEET_BUCKETS.CLOSED_EXTERNAL) continue;

        // c13191: --deep must invalidate prior Stage 0 deterministic short-circuits
        // without requiring a full --fresh state reset.
        if (deep && rec.stage0?.shortCircuit === true) {
          resetItemForNewRound(rec, {
            reason: 'deep_mode_invalidated_stage0_short_circuit',
            resetStage0: true,
          });
          log(`[reconcile] ${key}: invalidated prior Stage 0 short-circuit for --deep`);
          continue;
        }

        // c13212 / 7660.1: Refresh live readiness/todo/churn/overlaps/policy evidence before
        // retaining ANY persisted Stage 0 (including pending items from prior --stage0-only or
        // interrupted runs, as well as verified terminal recommendations).
        if (!rec.stage0) continue;

        let freshStage0;
        try {
          freshStage0 = await this.collectEvidence(listedItem, config);
        } catch (err) {
          resetItemForNewRound(rec, {
            reason: `live_refresh_failed:${String(err?.message || err).slice(0, 120)}`,
            resetStage0: true,
          });
          rec.bucket = CORE_BUCKETS.DEFERRED;
          rec.finalReason = `Failed to refresh live PR evidence before retaining prior classification: ${String(err?.message || err)}`;
          log(`[reconcile] ${key}: live refresh failed -> deferred fail-closed`);
          continue;
        }

        if (freshStage0?.bucket === PR_FLEET_BUCKETS.CLOSED_EXTERNAL) {
          rec.stage0 = freshStage0;
          rec.bucket = PR_FLEET_BUCKETS.CLOSED_EXTERNAL;
          rec.finalReason = freshStage0.finalReason || `PR ${key} closed externally`;
          rec.updatedAt = new Date().toISOString();
          continue;
        }

        const prevSig = stage0EvidenceSignature(rec.stage0);
        const nextSig = stage0EvidenceSignature(freshStage0);
        if (prevSig !== nextSig) {
          resetItemForNewRound(rec, {
            reason: 'live_evidence_changed',
            resetStage0: false,
          });
          rec.stage0 = freshStage0;
          if (typeof stepDirFn === 'function') {
            const stepDir = stepDirFn(rec.key);
            fs.mkdirSync(stepDir, { recursive: true });
            fs.writeFileSync(
              path.join(stepDir, 'evidence.json'),
              JSON.stringify(freshStage0, null, 2) + '\n',
              'utf8'
            );
          }
          if (freshStage0.shortCircuit) {
            rec.bucket = freshStage0.bucket;
            rec.finalReason = freshStage0.finalReason || 'Deterministic Stage 0 resolution';
            if (freshStage0.meta && typeof freshStage0.meta === 'object') {
              rec.meta = { ...rec.meta, ...freshStage0.meta };
            }
          }
          log(`[reconcile] ${key}: live readiness/policy/evidence changed -> reset to ${rec.bucket}`);
        } else {
          rec.stage0 = freshStage0;
        }
      }
    },

    stages: [
      {
        id: 'stage1',
        kind: 'llm',
        modelRole: 'investigator',
        workspaceAccess: WORKSPACE_ACCESS.RO,
        shouldRun(rec) {
          return (
            (rec.bucket === CORE_BUCKETS.PENDING || rec.bucket === CORE_BUCKETS.DEFERRED) &&
            !rec.stages?.stage1?.ok
          );
        },
        buildPrompt: buildStage1Prompt,
        validate: validatePrStage1Output,
        validateGrounding: validatePrStage1Grounding,
        resolve(rec, result, { config }) {
          return resolvePrPostStage1(rec, result, { maxStageRetries: config?.maxStageRetries ?? 2 });
        },
      },
      {
        id: 'stage2',
        kind: 'llm',
        modelRole: 'reviewer',
        workspaceAccess: WORKSPACE_ACCESS.RO,
        shouldRun(rec) {
          const s1 = rec.stages?.stage1;
          if (!s1?.ok) return false;
          if (rec.stages?.stage2?.ok) return false;
          return (
            requiresElevatedVerification(rec.stage0, s1.value?.verdict) &&
            (rec.bucket === CORE_BUCKETS.PENDING || rec.bucket === CORE_BUCKETS.DEFERRED)
          );
        },
        buildPrompt: buildStage2Prompt,
        validate: validatePrStage2Output,
        validateGrounding: validatePrStage2Grounding,
        resolve(rec, result, { config }) {
          return resolvePrPostStage2(rec, result, { maxStageRetries: config?.maxStageRetries ?? 2 });
        },
      },
      {
        id: 'stage3',
        kind: 'llm',
        modelRole: 'crossVerifier',
        workspaceAccess: WORKSPACE_ACCESS.RO,
        shouldRun(rec) {
          return rec.bucket === PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY && !rec.stages?.stage3?.ok;
        },
        buildPrompt: buildStage3Prompt,
        validate: validatePrStage3Output,
        validateGrounding: validatePrStage3Grounding,
        resolve(rec, result, { config }) {
          return resolvePrPostStage3(rec, result, { maxStageRetries: config?.maxStageRetries ?? 2 });
        },
      },
    ],

    formatReport(state, summary, config) {
      const snap = cachedFleetSnapshot || loadFleetSnapshotFromDisk(config?.stateDir);
      if (config?.stateDir) {
        try {
          fs.mkdirSync(config.stateDir, { recursive: true });
          const fleetSummary = buildFleetSummaryJson(state, snap, summary, config);
          fs.writeFileSync(
            path.join(config.stateDir, 'fleet-summary.json'),
            JSON.stringify(fleetSummary, null, 2) + '\n',
            'utf8'
          );
        } catch {
          // Best-effort JSON companion; REPORT.md still writes cleanly.
        }
      }
      return formatPrFleetReport(state, summary, config, snap);
    },
  };
}
