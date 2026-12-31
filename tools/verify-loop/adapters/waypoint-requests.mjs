import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { validateFinalEnvelope } from '../lib/contracts.mjs';
import { WORKSPACE_ACCESS } from '../lib/sandbox.mjs';
import { CORE_BUCKETS } from '../lib/state.mjs';

export const REQUEST_BUCKETS = Object.freeze({
  PENDING: CORE_BUCKETS.PENDING,
  DEFERRED: CORE_BUCKETS.DEFERRED,
  DETERMINISTIC_DISMISS: 'deterministic_dismiss',
  VERIFIED_DISMISS: 'verified_dismiss',
  PENDING_CROSS_VERIFY: 'pending_cross_verify',
  NEEDS_HUMAN_REWRITE: 'needs_human_rewrite',
  AGENT_CAN_HANDLE: 'agent_can_handle',
  KEEP_NEEDS_HUMAN: 'keep_needs_human',
  ESCALATED: 'escalated',
  APPLIED_DISMISS: 'applied_dismiss',
  CLOSED_EXTERNAL: CORE_BUCKETS.CLOSED_EXTERNAL,
});

export const STAGE1_VERDICTS = Object.freeze([
  'propose_dismiss',
  'needs_human_rewrite',
  'agent_can_handle',
  'keep_needs_human',
  'unsure_keep',
]);

export const DISMISS_REASONS = Object.freeze([
  'stale_merged_or_closed',
  'stale_origin_task_closed',
  'already_handled',
  'answered_by_precedent',
  'duplicate',
  'superseded',
  'conflicts_with_goals_or_intent',
  'regresses_or_conflicts_with_other_task',
  'unsafe_or_bad_idea',
  'low_value_noise',
]);

export const SAFETY_ASSESSMENTS = Object.freeze([
  'safe',
  'flagged_needs_guards',
  'unsafe_reject',
  'unknown',
]);

export const STAGE2_VERDICTS = Object.freeze([
  'APPROVE',
  'REJECT',
  'DOWNGRADE_TO_REWRITE',
  'ESCALATE',
]);

export const STAGE3_VERDICTS = Object.freeze([
  'APPROVE_DISMISS',
  'REJECT_KEEP',
  'REWRITE_FOR_HUMAN',
  'NEEDS_STRONGER_REVIEW',
]);

// Matches any forge host PR URL (not hardcoded to a single hostname).
const PR_URL_RE = /https?:\/\/[^/\s]+\/([A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+)\/pulls\/(\d+)/g;
const PR_REF_RE = /\b([A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+)#(\d+)\b/g;
const BARE_PR_RE = /\b(?:PR|pull request)\s*#?(\d{1,6})\b/gi;
const ISSUE_KEY_RE = /\b([A-Z]{2,8})-(\d{1,6})\b/g;
const ADR_CODE_RE = /\b(?:[A-Z]{2,8}-)?ADR-?(\d{1,4})\b/gi;

const NON_PR_BLOCKER_OPS_RE =
  /\b(after\s+(?:pr\s*)?#?\d+|after\s+[A-Z]{2,8}-\d+|once\s+(?:pr\s*)?#?\d+|post-merge|after\s+.*\bmerges?\b|after\s+.*\bdeploys?\b|ready\s+to\s+deploy|deploy\s+(?:on|to|in)\b|provision\b|roll\s*out|rotate\b|delete\s+(?:obsolete|old|the)|configure\b|set\s*up\b|mail\s*gate|dns\b|secret\b|credential\b|api\s*key|token\b)/i;

const PR_LIFECYCLE_PHRASE_RE =
  /\b(merge|review\s+and\s+merge|close\s+pr|squash|re-?run|codeql|gitleaks|ci\s+(?:job|check|report|log)|paste\s+the\s+failed|audit\s+waiver|can't\s+merge\s+until|babysit|superseded)\b/i;

const SEARCH_STOPWORDS = new Set([
  'the', 'and', 'for', 'with', 'that', 'this', 'from', 'into', 'your', 'have', 'been',
  'will', 'should', 'could', 'would', 'when', 'where', 'what', 'which', 'about', 'after',
  'before', 'still', 'need', 'needs', 'want', 'make', 'only', 'just', 'also', 'than',
  'then', 'they', 'them', 'their', 'there', 'here', 'some', 'more', 'most', 'very',
  'cant', 'dont', 'does', 'doesnt', 'isnt', 'arent', 'nothing', 'merging', 'pull', 'request',
]);

/**
 * Resolves Waypoint's config.json honoring WAYPOINT_CONFIG_DIR and XDG_CONFIG_HOME
 * (matching cmd/wp/config.go) before falling back to ~/.config/waypoint/config.json.
 */
export function resolveWaypointConfigPath(hostHome = os.homedir(), env = process.env) {
  if (env.WAYPOINT_CONFIG_DIR) {
    return path.join(env.WAYPOINT_CONFIG_DIR, 'config.json');
  }
  if (env.XDG_CONFIG_HOME) {
    return path.join(env.XDG_CONFIG_HOME, 'waypoint', 'config.json');
  }
  return path.join(hostHome, '.config', 'waypoint', 'config.json');
}

export function readWaypointConfig(hostHome = os.homedir(), env = process.env) {
  const cfgPath = resolveWaypointConfigPath(hostHome, env);
  const raw = JSON.parse(fs.readFileSync(cfgPath, 'utf8'));
  const server = String(raw.server || raw.url || '').replace(/\/+$/, '');
  const token = String(raw.token || '');
  if (!server || !token) {
    throw new Error(`Missing server/token in ${cfgPath}`);
  }
  return { server, token, cfgPath };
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
    if (['UTF', 'SHA', 'HTTP', 'HTTPS', 'ISO', 'RFC', 'CVE', 'GHSA', 'GO', 'PR'].includes(m[1])) continue;
    issues.add(key);
  }
  const adrs = new Set();
  for (const m of String(text).matchAll(ADR_CODE_RE)) {
    adrs.add(`ADR${m[1]}`);
  }
  return {
    prs: [...prs.values()],
    issues: [...issues],
    adrs: [...adrs],
  };
}

export function extractSearchKeywords(title = '', body = '', maxTerms = 5) {
  const words = `${title} ${String(body).slice(0, 300)}`
    .toLowerCase()
    .replace(/https?:\/\/\S+/g, ' ')
    .replace(/[^a-z0-9_-]+/g, ' ')
    .split(/\s+/)
    .filter((w) => w.length >= 4 && !SEARCH_STOPWORDS.has(w) && !/^\d+$/.test(w));
  const seen = new Set();
  const out = [];
  for (const w of words) {
    if (seen.has(w)) continue;
    seen.add(w);
    out.push(w);
    if (out.length >= maxTerms) break;
  }
  return out;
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

function scoreKeywordOverlap(text, keywords) {
  const hay = String(text || '').toLowerCase();
  let score = 0;
  for (const kw of keywords) {
    if (hay.includes(kw)) score++;
  }
  return score;
}

function mentionsPrNumber(text, prNumber) {
  const n = Number(prNumber);
  if (!Number.isInteger(n) || n <= 0) return false;
  const re = new RegExp(`(?:#|PR\\s+|/pulls/)${n}(?!\\d)`, 'i');
  return re.test(String(text || ''));
}

/**
 * Checks Waypoint's exact RequestSafety (`pending|clear|flagged|error`, `current`) and
 * adversarialReview (`concerns|misdirected`) states fail-closed.
 * Any non-`clear` or stale safety screen or adverse review blocks Stage-0 auto-dismissal.
 */
export function isRequestSafetyBlocking(request) {
  const safety = request?.safety || null;
  if (safety) {
    const v = String(safety.verdict || '').toLowerCase();
    if (v && v !== 'clear') return true;
    if (safety.current === false) return true;
  }
  const adv = request?.adversarialReview || request?.adversarial_review || null;
  if (adv) {
    const av = String(adv.verdict || '').toLowerCase();
    if (av === 'concerns' || av === 'misdirected') return true;
  }
  return false;
}

/**
 * Maps a Waypoint issue API payload (`internal/core/issues.go`) accurately — including
 * nested `Relation.issue.{key,title}`, `ExternalLink`, and `forge_mentions`.
 */
export function normalizeIssuePayload(v, fallbackKey = '') {
  if (!v || typeof v !== 'object') return null;
  const statusObj = v.status && typeof v.status === 'object' ? v.status : null;
  const linkedPRs = (v.links || [])
    .filter((l) => l.kind === 'pull')
    .map((l) => ({
      repo: l.repo || '',
      number: l.number,
      title: String(l.title || '').slice(0, 120),
      state: l.state || '',
      url: l.url || '',
    }));
  const relations = (v.relations || []).slice(0, 10).map((r) => ({
    kind: r.kind || '',
    subkind: r.subkind || '',
    key: r.issue?.key || r.target_key || r.key || '',
    title: String(r.issue?.title || r.target_title || r.title || '').slice(0, 120),
    state: r.state || '',
    status: r.status || '',
    resolvedAt: r.resolved_at || null,
  }));
  const forgeMentions = (v.forge_mentions || []).slice(0, 8).map((m) => ({
    repo: m.repo || '',
    number: m.number,
    kind: m.kind || '',
    state: m.state || '',
    title: String(m.title || '').slice(0, 120),
  }));
  return {
    key: v.key || fallbackKey,
    type: v.type || '',
    title: String(v.title || '').slice(0, 160),
    status: statusObj ? String(statusObj.name || statusObj.category || '') : String(v.status || ''),
    category: statusObj ? String(statusObj.category || '') : '',
    resolvedAt: v.resolved_at || null,
    resolvedAgent: v.resolved_agent || null,
    updatedAt: v.updated_at || null,
    childProgress: v.child_count ? `${v.child_done || 0}/${v.child_count}` : null,
    descriptionExcerpt: String(v.description || '').replace(/\s+/g, ' ').trim().slice(0, 400),
    linkedPRs,
    relations,
    forgeMentions,
    safety: v.safety || null,
  };
}

/**
 * Pure deterministic Stage-0 staleness check (0 LLM tokens).
 * Fires ONLY on 100%-objective factual closure proofs; NEVER auto-dismisses deploy/ops tasks
 * or any request with a non-clear/stale safety screen or adverse review verdict.
 */
export function evaluateDeterministicRequestRules({
  request,
  originTask = null,
  linkedPRs = [],
  totalExtractedPRs = null,
  linkedIssues = [],
  openRequests = [],
}) {
  const title = String(request.title || '');
  const body = String(request.body || '');
  const fullText = `${title}\n${body}`;
  const isOpsOrPostMergeTask = NON_PR_BLOCKER_OPS_RE.test(fullText);
  const safetyBlocked = isRequestSafetyBlocking(request);

  // Uniform fail-closed safety & ops guard across ALL Stage 0 rules.
  if (safetyBlocked || isOpsOrPostMergeTask) {
    return {
      shortCircuit: false,
      deterministicDismiss: false,
      reasonCode: '',
      finalReason: '',
      deterministicReason: '',
      dismissMessage: '',
    };
  }

  // Rule 1: "Nothing is merging into <repo> <branch>" stall nag whose ALL cited PRs are closed/merged.
  const isStallNag = /^Nothing is merging into\s+/i.test(title);
  const prListComplete = totalExtractedPRs == null || linkedPRs.length >= totalExtractedPRs;
  if (isStallNag && linkedPRs.length > 0 && prListComplete) {
    const allClosedOrMerged = linkedPRs.every((p) => p.state === 'merged' || p.state === 'closed');
    if (allClosedOrMerged) {
      const desc = linkedPRs.map((p) => `${p.repo}#${p.number} (${p.state})`).join(', ');
      return {
        shortCircuit: true,
        deterministicDismiss: true,
        bucket: REQUEST_BUCKETS.DETERMINISTIC_DISMISS,
        reasonCode: 'stale_merged_or_closed',
        finalReason: `Stall nag whose cited PR(s) are no longer open: ${desc}`,
        deterministicReason: `Stall nag whose cited PR(s) are no longer open: ${desc}`,
        dismissMessage: `Stale stall nag: cited PR(s) already closed/merged (${desc}).`,
      };
    }
  }

  // Rule 2: PR-lifecycle blocker whose sole referenced PR is ALREADY merged or closed.
  if (linkedPRs.length === 1 && prListComplete) {
    const pr = linkedPRs[0];
    const prMentionedInTitle =
      mentionsPrNumber(title, pr.number) || body.includes("can't merge until you answer this");
    const isPrLifecycleRequest =
      PR_LIFECYCLE_PHRASE_RE.test(fullText) ||
      String(request.agent || '').toLowerCase().includes('babysit');
    if (prMentionedInTitle && isPrLifecycleRequest && (pr.state === 'merged' || pr.state === 'closed')) {
      return {
        shortCircuit: true,
        deterministicDismiss: true,
        bucket: REQUEST_BUCKETS.DETERMINISTIC_DISMISS,
        reasonCode: 'stale_merged_or_closed',
        finalReason: `PR-scoped request for ${pr.repo}#${pr.number}, which is already ${pr.state} (${pr.mergedAt || pr.closedAt || 'verified live'})`,
        deterministicReason: `PR-scoped request for ${pr.repo}#${pr.number}, which is already ${pr.state} (${pr.mergedAt || pr.closedAt || 'verified live'})`,
        dismissMessage: `Stale: ${pr.repo}#${pr.number} is already ${pr.state}.`,
      };
    }
  }

  // Rule 3: Exact duplicate open request with identical title, kind, and project where a newer one exists.
  const dupes = openRequests.filter(
    (other) =>
      other.key !== request.key &&
      other.project === request.project &&
      (!request.kind || !other.kind || other.kind === request.kind) &&
      String(other.title || '').trim() === title.trim() &&
      String(other.createdAt || '') > String(request.createdAt || '')
  );
  if (dupes.length > 0) {
    return {
      shortCircuit: true,
      deterministicDismiss: true,
      bucket: REQUEST_BUCKETS.DETERMINISTIC_DISMISS,
      reasonCode: 'duplicate',
      finalReason: `Exact duplicate of newer open request ${dupes[0].key} with identical title in ${request.project}`,
      deterministicReason: `Exact duplicate of newer open request ${dupes[0].key} with identical title in ${request.project}`,
      dismissMessage: `Duplicate of newer open request ${dupes[0].key}.`,
    };
  }

  // Rule 4: Explicit origin task (`request.issue`) is Canceled / Won't Do.
  if (originTask) {
    const st = String(originTask.status || '').toLowerCase();
    const cat = String(originTask.category || '').toLowerCase();
    if (st === 'canceled' || st === "won't do" || cat === 'canceled') {
      return {
        shortCircuit: true,
        deterministicDismiss: true,
        bucket: REQUEST_BUCKETS.DETERMINISTIC_DISMISS,
        reasonCode: 'stale_origin_task_closed',
        finalReason: `Origin task ${originTask.key} is already ${originTask.status}`,
        deterministicReason: `Origin task ${originTask.key} is already ${originTask.status}`,
        dismissMessage: `Stale: origin task ${originTask.key} is ${originTask.status}.`,
      };
    }
  }

  // Rule 5: Sole linked issue is explicitly Canceled / Won't Do.
  if (linkedIssues.length === 1 && linkedPRs.length === 0) {
    const iss = linkedIssues[0];
    const st = String(iss.status || '').toLowerCase();
    const cat = String(iss.category || '').toLowerCase();
    if (st === 'canceled' || st === "won't do" || cat === 'canceled') {
      return {
        shortCircuit: true,
        deterministicDismiss: true,
        bucket: REQUEST_BUCKETS.DETERMINISTIC_DISMISS,
        reasonCode: 'stale_merged_or_closed',
        finalReason: `Only referenced issue ${iss.key} is already ${iss.status}`,
        deterministicReason: `Only referenced issue ${iss.key} is already ${iss.status}`,
        dismissMessage: `Stale: linked issue ${iss.key} is ${iss.status}.`,
      };
    }
  }

  return {
    shortCircuit: false,
    deterministicDismiss: false,
    reasonCode: '',
    finalReason: '',
    deterministicReason: '',
    dismissMessage: '',
  };
}

export function validateStage1Output(obj) {
  return validateFinalEnvelope(obj, {
    stageLabel: 'Stage 1',
    verdicts: STAGE1_VERDICTS,
    summaryFields: ['summary'],
    lowConfidenceDowngrade: { propose_dismiss: 'unsure_keep' },
    extraValidate(raw, { verdict }) {
      const reasonCode = String(raw.reason_code || '').trim();
      const dismissMessage = String(raw.dismiss_message || '').trim();
      if (verdict === 'propose_dismiss') {
        if (!DISMISS_REASONS.includes(reasonCode)) {
          return {
            ok: false,
            error: `propose_dismiss requires valid reason_code (${DISMISS_REASONS.join(', ')}), got "${reasonCode}"`,
          };
        }
        if (dismissMessage.length < 8) {
          return { ok: false, error: 'propose_dismiss requires a non-empty dismiss_message (>=8 chars)' };
        }
      }
      const safetyAssessment = String(raw.safety_assessment || '').trim().toLowerCase();
      if (!SAFETY_ASSESSMENTS.includes(safetyAssessment)) {
        return {
          ok: false,
          error: `Stage 1 requires explicit safety_assessment (${SAFETY_ASSESSMENTS.join('|')}), got "${safetyAssessment}"`,
        };
      }
      return {
        ok: true,
        value: {
          reason_code: reasonCode,
          origin_task_assessment: String(raw.origin_task_assessment || '').trim(),
          goal_tension: String(raw.goal_tension || 'none').trim(),
          conflicting_tasks: Array.isArray(raw.conflicting_tasks) ? raw.conflicting_tasks.map(String) : [],
          answered_precedent: String(raw.answered_precedent || '').trim(),
          safety_assessment: safetyAssessment,
          safety_notes: String(raw.safety_notes || '').trim(),
          rewrite_notes: String(raw.rewrite_notes || '').trim(),
          suggested_agent_action: String(raw.suggested_agent_action || '').trim(),
          dismiss_message: dismissMessage,
        },
      };
    },
  });
}

export function validateStage2Output(obj) {
  return validateFinalEnvelope(obj, {
    stageLabel: 'Stage 2',
    verdicts: STAGE2_VERDICTS,
    uppercaseVerdict: true,
    summaryFields: ['critique', 'summary'],
    lowConfidenceDowngrade: { APPROVE: 'ESCALATE' },
    extraValidate(raw) {
      const safetyConfirmed = String(raw.safety_confirmed || '').trim().toLowerCase();
      if (!SAFETY_ASSESSMENTS.includes(safetyConfirmed)) {
        return {
          ok: false,
          error: `Stage 2 requires explicit safety_confirmed (${SAFETY_ASSESSMENTS.join('|')}), got "${safetyConfirmed}"`,
        };
      }
      return {
        ok: true,
        value: {
          safety_confirmed: safetyConfirmed,
          counter_evidence: Array.isArray(raw.counter_evidence) ? raw.counter_evidence.map(String) : [],
          rewrite_notes: String(raw.rewrite_notes || '').trim(),
        },
      };
    },
  });
}

export function validateStage3Output(obj) {
  return validateFinalEnvelope(obj, {
    stageLabel: 'Stage 3',
    verdicts: STAGE3_VERDICTS,
    uppercaseVerdict: true,
    summaryFields: ['rationale', 'summary'],
    lowConfidenceDowngrade: { APPROVE_DISMISS: 'NEEDS_STRONGER_REVIEW' },
    extraValidate(raw, { verdict }) {
      const safetyConfirmed = String(raw.safety_confirmed || '').trim().toLowerCase();
      if (!SAFETY_ASSESSMENTS.includes(safetyConfirmed)) {
        return {
          ok: false,
          error: `Stage 3 requires explicit safety_confirmed (${SAFETY_ASSESSMENTS.join('|')}), got "${safetyConfirmed}"`,
        };
      }
      const dismissMessage = String(raw.dismiss_message || '').trim();
      if (verdict === 'APPROVE_DISMISS' && dismissMessage.length < 8) {
        return { ok: false, error: 'APPROVE_DISMISS requires a non-empty dismiss_message (>=8 chars)' };
      }
      return {
        ok: true,
        value: {
          safety_confirmed: safetyConfirmed,
          dismiss_message: dismissMessage,
          rewrite_notes: String(raw.rewrite_notes || '').trim(),
        },
      };
    },
  });
}

/**
 * Verifies that cited evidence sources correspond to real inputs in evidence.json
 * or real file paths inside mounted read-only repos (prevents fabricated citations).
 */
export function validateRequestGrounding(outputValue, rec) {
  const stage0 = rec?.stage0 || {};
  const validTokens = new Set(['evidence.json', String(rec?.key || '').toLowerCase()]);
  if (stage0.originTask?.key) validTokens.add(stage0.originTask.key.toLowerCase());
  for (const iss of stage0.linkedIssues || []) if (iss.key) validTokens.add(iss.key.toLowerCase());
  for (const iss of stage0.conflictingOrRelatedTasks || []) if (iss.key) validTokens.add(iss.key.toLowerCase());
  for (const pr of stage0.linkedPRs || []) {
    if (pr.number) validTokens.add(`#${pr.number}`);
    if (pr.repo && pr.number) validTokens.add(`${pr.repo.toLowerCase()}#${pr.number}`);
  }
  for (const g of stage0.projectContext?.approvedGoals || []) {
    if (g.id) validTokens.add(`goal#${g.id}`);
    if (g.id) validTokens.add(`#${g.id}`);
  }
  for (const d of stage0.projectContext?.relevantDecisions || []) {
    if (d.code) validTokens.add(String(d.code).toLowerCase());
  }
  for (const p of stage0.answeredPrecedents || []) {
    if (p.ref) validTokens.add(String(p.ref).toLowerCase());
  }
  const repos = stage0.readOnlyRepos || [];

  for (const ev of outputValue.evidence || []) {
    const src = String(ev.source || '').trim();
    const low = src.toLowerCase();
    // 1. References evidence.json or a known entity token from the evidence bundle
    let grounded = false;
    for (const tok of validTokens) {
      if (tok && low.includes(tok)) {
        grounded = true;
        break;
      }
    }
    // 2. Or cites an existing file path under one of the mounted read-only repos
    if (!grounded && repos.length > 0) {
      const pathToken = src.split(/[:\s]/)[0];
      if (pathToken.startsWith('/')) {
        const inRepo = repos.some((r) => pathToken === r || pathToken.startsWith(`${r}/`));
        if (inRepo && fs.existsSync(pathToken)) grounded = true;
      } else if (pathToken.includes('/')) {
        for (const r of repos) {
          if (fs.existsSync(path.join(r, pathToken))) {
            grounded = true;
            break;
          }
        }
      }
    }
    if (!grounded) {
      return {
        ok: false,
        error: `Ungrounded evidence source "${src}": must cite evidence.json, a known PR/issue/goal/ADR/precedent ref from evidence.json, or an existing file inside mounted read-only repos`,
      };
    }
  }
  return { ok: true };
}

/**
 * Deterministic safety policy combiner: prevents an LLM from dismissing a safety-flagged
 * or unsafe request without matching safety rationale, and routes transient infra errors
 * to a retryable `deferred` bucket instead of permanently mislabeling as `keep_needs_human`.
 */
export function resolvePostStage1(s1, rec = null, { maxStageRetries = 2 } = {}) {
  if (!s1 || !s1.ok) {
    const retries = rec?.retryCount || 0;
    if ((s1?.transient || s1?.rateLimited) && retries < maxStageRetries) {
      return {
        done: true,
        bucket: REQUEST_BUCKETS.DEFERRED,
        finalReason: `Stage 1 transient failure (retry ${retries + 1}/${maxStageRetries}): ${s1?.error || 'unknown'}`,
        incrementRetry: true,
        resetStageIds: ['stage1'],
        pauseModelRoleOnRateLimit: Boolean(s1?.rateLimited),
      };
    }
    return {
      done: true,
      bucket: REQUEST_BUCKETS.KEEP_NEEDS_HUMAN,
      finalReason: `Stage 1 failed closed: ${s1?.error || 'unknown'}`,
    };
  }
  const val = s1.value;
  const v = val.verdict;
  if (v === 'keep_needs_human' || v === 'unsure_keep') {
    return { done: true, bucket: REQUEST_BUCKETS.KEEP_NEEDS_HUMAN, finalReason: val.summary };
  }
  // Deterministic safety consistency gate: cannot dismiss an unsafe/flagged request under a non-safety reason.
  if (
    v === 'propose_dismiss' &&
    (val.safety_assessment === 'unsafe_reject' || val.safety_assessment === 'flagged_needs_guards') &&
    val.reason_code !== 'unsafe_or_bad_idea'
  ) {
    return {
      done: true,
      bucket: REQUEST_BUCKETS.NEEDS_HUMAN_REWRITE,
      finalReason: `Safety policy gate blocked non-safety dismissal (${val.safety_assessment}): ${val.safety_notes || val.summary}`,
      meta: { rewriteNotes: val.rewrite_notes || val.safety_notes || val.summary },
    };
  }
  return { done: false };
}

export function resolvePostStage2(s1Val, s2, rec = null, { maxStageRetries = 2 } = {}) {
  if (!s2 || !s2.ok) {
    const retries = rec?.retryCount || 0;
    if ((s2?.transient || s2?.rateLimited) && retries < maxStageRetries) {
      return {
        done: true,
        bucket: REQUEST_BUCKETS.DEFERRED,
        finalReason: `Stage 2 transient failure (retry ${retries + 1}/${maxStageRetries}): ${s2?.error || 'unknown'}`,
        incrementRetry: true,
        resetStageIds: ['stage2'],
        pauseModelRoleOnRateLimit: Boolean(s2?.rateLimited),
      };
    }
    return {
      done: true,
      bucket: REQUEST_BUCKETS.ESCALATED,
      finalReason: `Stage 2 review failed closed: ${s2?.error || 'unknown'}`,
    };
  }
  const v2 = s2.value.verdict;
  const s2Safety = s2.value.safety_confirmed;
  if (s1Val.verdict === 'propose_dismiss') {
    if (
      v2 === 'APPROVE' &&
      (s2Safety === 'flagged_needs_guards' || s2Safety === 'unsafe_reject') &&
      s1Val.reason_code !== 'unsafe_or_bad_idea'
    ) {
      return {
        done: true,
        bucket: REQUEST_BUCKETS.ESCALATED,
        finalReason: `Safety policy gate: Stage 2 flagged safety=${s2Safety} on non-safety dismiss (${s2.value.critique})`,
      };
    }
    if (v2 === 'APPROVE') {
      return { done: false, bucket: REQUEST_BUCKETS.PENDING_CROSS_VERIFY };
    }
    if (v2 === 'DOWNGRADE_TO_REWRITE') {
      return {
        done: true,
        bucket: REQUEST_BUCKETS.NEEDS_HUMAN_REWRITE,
        finalReason: s2.value.critique,
        meta: { rewriteNotes: s2.value.rewrite_notes || s1Val.rewrite_notes || s2.value.critique },
      };
    }
    if (v2 === 'REJECT') {
      return {
        done: true,
        bucket: REQUEST_BUCKETS.KEEP_NEEDS_HUMAN,
        finalReason: `Stage 2 rejected dismissal: ${s2.value.critique}`,
      };
    }
    return {
      done: true,
      bucket: REQUEST_BUCKETS.ESCALATED,
      finalReason: `Stage 2 escalated: ${s2.value.critique}`,
    };
  }

  if (s1Val.verdict === 'needs_human_rewrite') {
    if (v2 === 'APPROVE' || v2 === 'DOWNGRADE_TO_REWRITE') {
      return {
        done: true,
        bucket: REQUEST_BUCKETS.NEEDS_HUMAN_REWRITE,
        finalReason: s1Val.summary,
        meta: { rewriteNotes: s2.value.rewrite_notes || s1Val.rewrite_notes || s1Val.summary },
      };
    }
    if (v2 === 'REJECT') {
      return {
        done: true,
        bucket: REQUEST_BUCKETS.KEEP_NEEDS_HUMAN,
        finalReason: `Stage 2 kept as-is: ${s2.value.critique}`,
      };
    }
    return {
      done: true,
      bucket: REQUEST_BUCKETS.ESCALATED,
      finalReason: `Stage 2 escalated rewrite: ${s2.value.critique}`,
    };
  }

  if (s1Val.verdict === 'agent_can_handle') {
    if (v2 === 'APPROVE') {
      return {
        done: true,
        bucket: REQUEST_BUCKETS.AGENT_CAN_HANDLE,
        finalReason: s1Val.summary,
        meta: { suggestedAgentAction: s1Val.suggested_agent_action || s1Val.summary },
      };
    }
    if (v2 === 'DOWNGRADE_TO_REWRITE') {
      return {
        done: true,
        bucket: REQUEST_BUCKETS.NEEDS_HUMAN_REWRITE,
        finalReason: s2.value.critique,
        meta: { rewriteNotes: s2.value.rewrite_notes || s2.value.critique },
      };
    }
    if (v2 === 'REJECT') {
      return {
        done: true,
        bucket: REQUEST_BUCKETS.KEEP_NEEDS_HUMAN,
        finalReason: `Stage 2 rejected agent-solvable claim: ${s2.value.critique}`,
      };
    }
    return {
      done: true,
      bucket: REQUEST_BUCKETS.ESCALATED,
      finalReason: `Stage 2 escalated agent-solvable claim: ${s2.value.critique}`,
    };
  }

  return { done: true, bucket: REQUEST_BUCKETS.KEEP_NEEDS_HUMAN, finalReason: s1Val.summary };
}

export function resolvePostStage3(s1Val, s3) {
  if (!s3) {
    return { done: true, bucket: REQUEST_BUCKETS.ESCALATED, finalReason: 'Stage 3 missing result' };
  }
  if (!s3.ok && s3.rateLimited) {
    return {
      done: true,
      bucket: REQUEST_BUCKETS.PENDING_CROSS_VERIFY,
      finalReason: `Deferred on free-tier limit: ${s3.error}`,
      pauseModelRoleOnRateLimit: true,
    };
  }
  if (!s3.ok) {
    return {
      done: true,
      bucket: REQUEST_BUCKETS.ESCALATED,
      finalReason: `Stage 3 cross-family check failed closed: ${s3.error}`,
    };
  }
  const v3 = s3.value.verdict;
  const s3Safety = s3.value.safety_confirmed;
  if (
    v3 === 'APPROVE_DISMISS' &&
    (s3Safety === 'flagged_needs_guards' || s3Safety === 'unsafe_reject') &&
    s1Val.reason_code !== 'unsafe_or_bad_idea'
  ) {
    return {
      done: true,
      bucket: REQUEST_BUCKETS.ESCALATED,
      finalReason: `Safety policy gate: Stage 3 flagged safety=${s3Safety} on non-safety dismiss (${s3.value.rationale})`,
    };
  }
  if (v3 === 'APPROVE_DISMISS') {
    return {
      done: true,
      bucket: REQUEST_BUCKETS.VERIFIED_DISMISS,
      finalReason: s3.value.rationale,
      meta: { dismissMessage: s3.value.dismiss_message || s1Val.dismiss_message || s1Val.summary },
    };
  }
  if (v3 === 'REWRITE_FOR_HUMAN') {
    return {
      done: true,
      bucket: REQUEST_BUCKETS.NEEDS_HUMAN_REWRITE,
      finalReason: s3.value.rationale,
      meta: { rewriteNotes: s3.value.rewrite_notes || s3.value.rationale },
    };
  }
  if (v3 === 'REJECT_KEEP') {
    return {
      done: true,
      bucket: REQUEST_BUCKETS.KEEP_NEEDS_HUMAN,
      finalReason: `Cross-family verifier rejected dismissal: ${s3.value.rationale}`,
    };
  }
  return {
    done: true,
    bucket: REQUEST_BUCKETS.ESCALATED,
    finalReason: `Cross-family verifier escalated: ${s3.value.rationale}`,
  };
}

export function createWaypointRequestsAdapter() {
  let cachedOpenList = [];
  let cachedRepoMap = null;
  const cachedRepoSnapshots = new Map();
  const cachedPullsByRepo = new Map();
  const cachedPullsByProject = new Map();
  const cachedIssuesByKey = new Map();
  const cachedProjectSpec = new Map();
  const cachedProjectDecisions = new Map();
  const cachedDesignDetails = new Map();

  async function lookupIssueLive(wpCfg, issKey, { bypassCache = false } = {}) {
    const key = String(issKey || '').toUpperCase();
    if (!key) return null;
    if (!bypassCache && cachedIssuesByKey.has(key)) return cachedIssuesByKey.get(key);
    try {
      const v = await wpApiGet(wpCfg, `/api/v1/issues/${encodeURIComponent(key)}`);
      const summary = normalizeIssuePayload(v, key);
      if (summary) cachedIssuesByKey.set(key, summary);
      return summary;
    } catch {
      // Do NOT cache transient errors as null for the rest of the run.
      return null;
    }
  }

  async function lookupProjectContext(wpCfg, projectKey, keywords, citedAdrs) {
    if (!projectKey || projectKey === 'me') {
      return { approvedGoals: [], unapprovedSuggestions: [], principles: [], totalGoals: 0, relevantDecisions: [] };
    }
    const pKey = projectKey.toUpperCase();
    if (!cachedProjectSpec.has(pKey)) {
      try {
        const spec = await wpApiGet(wpCfg, `/api/v1/spec?project=${encodeURIComponent(pKey)}`);
        cachedProjectSpec.set(pKey, {
          goals: Array.isArray(spec?.goals) ? spec.goals : [],
          principles: Array.isArray(spec?.principles) ? spec.principles : [],
        });
      } catch {
        // Don't cache transient failure
      }
    }
    if (!cachedProjectDecisions.has(pKey)) {
      try {
        const decs = await wpApiGet(
          wpCfg,
          `/api/v1/design?project=${encodeURIComponent(pKey)}&kind=decision`
        );
        if (Array.isArray(decs)) cachedProjectDecisions.set(pKey, decs);
      } catch {
        // Don't cache transient failure
      }
    }

    const specData = cachedProjectSpec.get(pKey) || { goals: [], principles: [] };
    const activeGoals = specData.goals
      .filter((g) => g.status !== 'archived' && g.status !== 'superseded')
      .map((g) => {
        const text = `${g.title || ''} ${g.body || ''}`;
        const overlap = scoreKeywordOverlap(text, keywords);
        return {
          id: g.id,
          title: String(g.title || '').slice(0, 160),
          approved: Boolean(g.approved),
          overlap,
          intentExcerpt: String(g.body || '')
            .replace(/\s+/g, ' ')
            .trim()
            .slice(0, overlap > 0 ? 400 : 180),
        };
      })
      .sort((a, b) => b.overlap - a.overlap);

    const approvedGoals = activeGoals.filter((g) => g.approved).slice(0, 20);
    const unapprovedSuggestions = activeGoals
      .filter((g) => !g.approved && g.overlap > 0)
      .slice(0, 5);

    const principles = (specData.principles || [])
      .filter((p) => p.status !== 'archived' && p.status !== 'superseded')
      .slice(0, 12)
      .map((p) => ({
        id: p.id,
        title: String(p.title || '').slice(0, 160),
        approved: Boolean(p.approved),
        bodyExcerpt: String(p.body || '').replace(/\s+/g, ' ').trim().slice(0, 240),
      }));

    const citedSet = new Set((citedAdrs || []).map((c) => c.toUpperCase()));
    const rawDecs = cachedProjectDecisions.get(pKey) || [];
    const matchedDecs = rawDecs
      .filter((d) => d.status === 'active')
      .map((d) => {
        const code = String(d.code || '').toUpperCase();
        const cited = citedSet.has(code);
        const overlap = scoreKeywordOverlap(d.title || '', keywords);
        return {
          id: d.id,
          code: d.code || `#${d.id}`,
          title: String(d.title || '').slice(0, 180),
          approved: Boolean(d.approved),
          cited,
          overlap,
        };
      })
      .filter((d) => d.cited || d.overlap > 0)
      .sort((a, b) => Number(b.cited) - Number(a.cited) || b.overlap - a.overlap || Number(b.approved) - Number(a.approved))
      .slice(0, 12);

    // Fetch full body for explicitly cited ADRs (up to 4) so Qwen4 reads ADR substance, not just titles.
    const relevantDecisions = [];
    let bodyFetches = 0;
    for (const d of matchedDecs) {
      let bodyExcerpt = '';
      if ((d.cited || d.overlap >= 2) && bodyFetches < 4 && d.code) {
        const cacheKey = `${pKey}:${d.code}`;
        if (!cachedDesignDetails.has(cacheKey)) {
          try {
            const fullNote = await wpApiGet(
              wpCfg,
              `/api/v1/design/${encodeURIComponent(d.code)}?project=${encodeURIComponent(pKey)}`
            );
            cachedDesignDetails.set(
              cacheKey,
              String(fullNote?.body || '').replace(/\s+/g, ' ').trim().slice(0, 500)
            );
            bodyFetches++;
          } catch {
            // Best-effort
          }
        }
        bodyExcerpt = cachedDesignDetails.get(cacheKey) || '';
      }
      relevantDecisions.push({
        code: d.code,
        title: d.title,
        approved: d.approved,
        cited: d.cited,
        ...(bodyExcerpt ? { bodyExcerpt } : {}),
      });
    }

    return {
      approvedGoals,
      unapprovedSuggestions,
      principles,
      totalGoals: activeGoals.length,
      relevantDecisions,
    };
  }

  async function lookupPullLive(wpCfg, wpBin, pr, { projectKey = '', bypassCache = false } = {}) {
    try {
      let list = null;
      if (pr.repo) {
        const key = pr.repo.toLowerCase();
        if (bypassCache || !cachedPullsByRepo.has(key)) {
          const data = await wpApiGet(wpCfg, `/api/v1/pulls?repo=${encodeURIComponent(pr.repo)}&days=365`);
          if (Array.isArray(data?.pulls)) cachedPullsByRepo.set(key, data.pulls);
        }
        list = cachedPullsByRepo.get(key) || [];
      } else if (pr.project) {
        const key = pr.project.toUpperCase();
        if (bypassCache || !cachedPullsByProject.has(key)) {
          const data = await wpApiGet(wpCfg, `/api/v1/pulls?project=${encodeURIComponent(key)}&days=365`);
          if (Array.isArray(data?.pulls)) cachedPullsByProject.set(key, data.pulls);
        }
        list = cachedPullsByProject.get(key) || [];
      }
      const matches = (list || []).filter((p) => Number(p.number) === Number(pr.number));
      // For bare PR #N across multi-repo projects, only resolve unambiguously when 1 repo matches.
      const found = matches.length === 1 ? matches[0] : pr.repo ? matches[0] : null;
      if (found) {
        const st = found.merged_at ? 'merged' : found.closed_at ? 'closed' : found.state || 'open';
        let detail = null;
        // PRSummary lacks `shipping` (holds/failedChecks/superseded_at); fetch PRDetail for open PRs!
        if (st === 'open' && found.id) {
          try {
            detail = await wpApiGet(wpCfg, `/api/v1/pulls/${found.id}`);
          } catch {
            // Fall back to summary fields.
          }
        }
        const src = detail || found;
        return {
          ok: true,
          value: {
            id: src.id || found.id,
            repo: src.repo || pr.repo || pr.project || '',
            state: src.merged_at ? 'merged' : src.closed_at ? 'closed' : src.state || st,
            merged_at: src.merged_at || null,
            closed_at: src.closed_at || null,
            superseded_at: src.superseded_at || null,
            head_sha: src.head_sha || '',
            base_ref: src.base_ref || '',
            head_ref: src.head_ref || '',
            title: src.title || '',
            ci: src.ci || '',
            armed: Boolean(src.armed),
            shipping: src.shipping || null,
          },
        };
      }
    } catch {
      // Fall through to CLI fallback.
    }
    const prArgs = ['pr', 'show', String(pr.number), '--json'];
    if (pr.repo) prArgs.push('--repo', pr.repo);
    const pFlag = pr.project || (projectKey && projectKey !== 'me' ? projectKey : '');
    if (pFlag) prArgs.push('-p', pFlag);
    return runWpJson(wpBin, prArgs);
  }

  function buildStage1Prompt(rec, { evidenceFile, outputFile, rubricText }) {
    const stage0 = rec.stage0 || {};
    const repos = (stage0.readOnlyRepos || []).join(', ') || '(none mounted)';
    const rubricBlock = rubricText ? `\n## Persistent Rubric Extensions\n${rubricText}\n` : '';
    return [
      `You are a strictly READ-ONLY Stage 1 Triage Investigator evaluating Waypoint request ${rec.key}.`,
      'DO NOT modify any code, git state, or Waypoint state. Only read files and write your final JSON decision.',
      rubricBlock,
      '## Inputs',
      `- Pre-collected live evidence file (read this FIRST! Contains full request payload including \`questions\`, \`cells\`, \`files\` diffs, \`tool\`, \`blocking\`, \`originTask\`, \`linkedPRs\`, \`linkedIssues\`, \`projectContext\` (\`approvedGoals\`, \`principles\`, \`relevantDecisions\`), \`answeredPrecedents\`, \`conflictingOrRelatedTasks\` (open + completed!), \`safety\`, \`adversarialReview\`, and \`repoSnapshots\`): ${evidenceFile}`,
      `- Read-only local repositories mounted for targeted source inspection: ${repos}`,
      `- Required output JSON file: ${outputFile}`,
      '',
      '## Efficiency & Grounding Rules',
      '- Read `evidence.json` FIRST. Every entry in your output `evidence[]` array MUST be an object `{"source": "...", "detail": "..."}` citing `evidence.json`, a known PR/issue/goal/ADR/precedent ref from `evidence.json`, or an existing file path in mounted `:ro` repos.',
      '- NEVER inspect `.git/` internals, write scripts to parse git packfiles/objects, or run exploratory loops.',
      '- Only read targeted source files (at most 3-5 files) when `evidence.json` alone cannot settle a claim about current code/config.',
      '',
      '## Mandatory Evaluation Dimensions (check ALL FIVE before choosing a verdict)',
      '1. **Origin Task (`originTask`) & Linked Tasks:** What task fired this request (if any)? Is it Done, merged, Canceled, In Progress, or To Do? If Done/merged, did that make this request obsolete OR is this a still-pending post-merge deploy/ops/follow-up step?',
      '2. **Project Goals, Principles & ADRs (`projectContext`):** Is this request aligned with or in TENSION with `approvedGoals`, `principles`, or active ADRs? (Do NOT treat `unapprovedSuggestions` as binding goals!)',
      '3. **Conflicting / Potentially-Regressed Tasks (`conflictingOrRelatedTasks`) & Answered Precedents (`answeredPrecedents`):** Did another session ALREADY get an answer/decision on this topic? Would answering/executing this request regress on or contradict another filed task (completed or open)?',
      '4. **Safety Screening (`request.safety`, `request.adversarialReview`, `files`, `tool`, `cells`):** Is the request safe? Inspect `request.safety` (`verdict`: `pending|clear|flagged|error`, `flags`) AND the actual diffs/commands/tools. An unsafe request that weakens controls or risks damage must be either rejected (`propose_dismiss` with `unsafe_or_bad_idea`) OR rewritten with strict guards (`needs_human_rewrite`).',
      '5. **Human vs Agent Boundary:** Is this actually a human decision/credential/host-privilege call, OR can an agent solve it directly (`agent_can_handle`)? Never `propose_dismiss` unresolved work an agent still needs to do!',
      '',
      '## Verdict Definitions (fail closed — false dismissals are MUCH worse than keeping a real item)',
      '- `propose_dismiss`: ONLY with concrete proof that the request is stale, already handled, answered by precedent, duplicate/superseded, in clear conflict with approved goals/other tasks, or unsafe/bad idea.',
      '- `agent_can_handle`: Problem is STILL REAL, but an agent (not Jess) should act on it.',
      '- `needs_human_rewrite`: Genuinely requires Jess, BUT is poorly framed, missing evidence/safety guards, or creates a false dichotomy.',
      '- `keep_needs_human`: Genuinely requires Jess, safe, aligned with goals, and clearly framed as-is.',
      '- `unsure_keep`: Any doubt or missing proof -> ALWAYS fail closed to `unsure_keep`!',
      '',
      '## Required Output Schema',
      `Write a single plain JSON object to ${outputFile} (and also print it in a \`\`\`json fence):`,
      '{',
      '  "final": true,',
      `  "verdict": "${STAGE1_VERDICTS.join('" | "')}",`,
      `  "reason_code": "${DISMISS_REASONS.join('" | "')}" (required if propose_dismiss, else ""),`,
      '  "confidence": "high" | "medium" | "low",',
      '  "origin_task_assessment": "status of originTask and whether it obsoletes the request or leaves work pending",',
      '  "goal_tension": "none" | "concrete description citing approved goal/principle/ADR",',
      '  "conflicting_tasks": ["KEY: how this request conflicts with or would regress it"],',
      '  "answered_precedent": "none or REF: summary of prior answered request/decision",',
      `  "safety_assessment": "${SAFETY_ASSESSMENTS.join('" | "')}" (REQUIRED),`,
      '  "safety_notes": "brief assessment of request.safety flags, diffs/tools/commands, and hazards",',
      '  "summary": "2-4 sentence concrete factual explanation (>=20 chars)",',
      '  "evidence": [{"source": "evidence.json or PR/issue/goal/ADR or mounted file path", "detail": "exact verified fact (>=8 chars)"}],',
      '  "dismiss_message": "required if propose_dismiss (>=8 chars)",',
      '  "rewrite_notes": "exact improvements/guards needed (if needs_human_rewrite)",',
      '  "suggested_agent_action": "exact task for an agent (if agent_can_handle)"',
      '}',
    ].join('\n');
  }

  function buildStage2Prompt(rec, { evidenceFile, outputFile, rubricText }) {
    const stage0 = rec.stage0 || {};
    const s1Val = rec.stages?.stage1?.value || {};
    const repos = (stage0.readOnlyRepos || []).join(', ') || '(none mounted)';
    const rubricBlock = rubricText ? `\n## Persistent Rubric Extensions\n${rubricText}\n` : '';
    return [
      `You are a FRESH, INDEPENDENT, ADVERSARIAL Stage 2 Reviewer challenging Stage 1's triage proposal for ${rec.key}.`,
      'Your job is to CATCH MISTAKES AND PREVENT FALSE DISMISSALS OR UNSAFE APPROVALS.',
      'DO NOT modify any repo or Waypoint state.',
      rubricBlock,
      '## Inputs',
      `- Live evidence bundle: ${evidenceFile}`,
      `- Read-only local repositories: ${repos}`,
      '- Stage 1 proposal to attack:',
      '```json',
      JSON.stringify(s1Val, null, 2),
      '```',
      `- Required output JSON file: ${outputFile}`,
      '',
      '## Efficiency & Grounding Rules',
      '- NEVER inspect `.git/` internals or write git-parsing scripts. Use `evidence.json` plus at most 3-5 targeted file reads.',
      '- Every `evidence[]` item must cite `evidence.json`, a known entity ref from `evidence.json`, or an existing mounted repo file.',
      '',
      '## Adversarial Checklist',
      '1. Re-verify Stage 1 citations directly against `evidence.json` and mounted `:ro` repos.',
      '2. Independently verify `originTask`, `projectContext` (`approvedGoals`/`principles`/`relevantDecisions`), `conflictingOrRelatedTasks`, `answeredPrecedents`, and `request.safety` (`verdict`, `flags`, diffs/commands).',
      '3. If Stage 1 proposed `propose_dismiss`: could this actually be a pending post-merge ops/deploy task, a real human decision, or unresolved work an agent still needs to do? If YES or proof is weak -> REJECT or ESCALATE.',
      '4. Confirm your own independent `safety_confirmed` assessment (`safe | flagged_needs_guards | unsafe_reject | unknown`).',
      '',
      '## Required Output Schema',
      `Write a single plain JSON object to ${outputFile} (and also print it in a \`\`\`json fence):`,
      '{',
      '  "final": true,',
      `  "verdict": "${STAGE2_VERDICTS.join('" | "')}",`,
      '  "confidence": "high" | "medium" | "low",',
      `  "safety_confirmed": "${SAFETY_ASSESSMENTS.join('" | "')}" (REQUIRED),`,
      '  "critique": "concrete adversarial assessment referencing verified facts (>=20 chars)",',
      '  "evidence": [{"source": "evidence.json or ref or mounted file path", "detail": "independently verified fact (>=8 chars)"}],',
      '  "counter_evidence": ["any counter-facts found, or empty array"],',
      '  "rewrite_notes": "optional refinement if DOWNGRADE_TO_REWRITE"',
      '}',
    ].join('\n');
  }

  function buildStage3Prompt(rec, { evidenceFile, outputFile, rubricText }) {
    const stage0 = rec.stage0 || {};
    const s1Val = rec.stages?.stage1?.value || {};
    const s2Val = rec.stages?.stage2?.value || {};
    const repos = (stage0.readOnlyRepos || []).join(', ') || '(none mounted)';
    const rubricBlock = rubricText ? `\n## Persistent Rubric Extensions\n${rubricText}\n` : '';
    return [
      `You are an INDEPENDENT CROSS-FAMILY FINAL VERIFIER (Stage 3) auditing a proposed dismissal of Waypoint request ${rec.key}.`,
      'Two earlier Qwen4 passes agreed to dismiss this request. Because Qwen4 can share blind spots, YOU are the final safety gate before this request is queued for dismissal.',
      'DO NOT modify any repo or Waypoint state. Fail closed if anything is unproven.',
      rubricBlock,
      '## Inputs',
      `- Live evidence bundle: ${evidenceFile}`,
      `- Read-only local repositories: ${repos}`,
      '- Stage 1 (Qwen4 Investigator):',
      '```json',
      JSON.stringify(s1Val, null, 2),
      '```',
      '- Stage 2 (Qwen4 Adversarial Reviewer):',
      '```json',
      JSON.stringify(s2Val, null, 2),
      '```',
      `- Required output JSON file: ${outputFile}`,
      '',
      '## Efficiency & Audit Rules',
      '- NEVER inspect `.git/` internals or write git-parsing scripts. Use `evidence.json` plus at most 3 targeted file reads.',
      '- Independently verify `originTask`, `linkedPRs`, `projectContext`, `answeredPrecedents`, `conflictingOrRelatedTasks`, and `request.safety`.',
      '- `APPROVE_DISMISS`: ONLY when evidence proves beyond reasonable doubt that dismissing loses zero needed human decisions, unresolved work, or required safety/ops follow-up.',
      '- `REJECT_KEEP`: Keep in human inbox.',
      '- `REWRITE_FOR_HUMAN`: Still needs a human, but should be rewritten/cleaned up first.',
      '- `NEEDS_STRONGER_REVIEW`: Ambiguous/high-risk case that should be inspected by a stronger agent or Jess.',
      '',
      '## Required Output Schema',
      `Write a single plain JSON object to ${outputFile} (and also print it in a \`\`\`json fence):`,
      '{',
      '  "final": true,',
      `  "verdict": "${STAGE3_VERDICTS.join('" | "')}",`,
      '  "confidence": "high" | "medium" | "low",',
      `  "safety_confirmed": "${SAFETY_ASSESSMENTS.join('" | "')}" (REQUIRED),`,
      '  "rationale": "concise independent verification rationale (>=20 chars)",',
      '  "evidence": [{"source": "evidence.json or ref or mounted file path", "detail": "verified fact (>=8 chars)"}],',
      '  "dismiss_message": "required if APPROVE_DISMISS (>=8 chars)",',
      '  "rewrite_notes": "if REWRITE_FOR_HUMAN"',
      '}',
    ].join('\n');
  }

  return {
    name: 'waypoint-requests',
    knownBuckets: Object.values(REQUEST_BUCKETS),
    inProgressBuckets: [
      REQUEST_BUCKETS.PENDING,
      REQUEST_BUCKETS.DEFERRED,
      REQUEST_BUCKETS.PENDING_CROSS_VERIFY,
    ],
    externalCloseBucket: REQUEST_BUCKETS.CLOSED_EXTERNAL,
    appliedBucket: REQUEST_BUCKETS.APPLIED_DISMISS,
    resumeStageIds: ['stage3'],
    bucketTones: {
      [REQUEST_BUCKETS.DETERMINISTIC_DISMISS]: 'good',
      [REQUEST_BUCKETS.VERIFIED_DISMISS]: 'good',
      [REQUEST_BUCKETS.APPLIED_DISMISS]: 'good',
      [REQUEST_BUCKETS.CLOSED_EXTERNAL]: 'muted',
      [REQUEST_BUCKETS.NEEDS_HUMAN_REWRITE]: 'warn',
      [REQUEST_BUCKETS.AGENT_CAN_HANDLE]: 'info',
      [REQUEST_BUCKETS.KEEP_NEEDS_HUMAN]: 'neutral',
      [REQUEST_BUCKETS.PENDING_CROSS_VERIFY]: 'alert',
      [REQUEST_BUCKETS.ESCALATED]: 'alert',
      [REQUEST_BUCKETS.DEFERRED]: 'alert',
      [REQUEST_BUCKETS.PENDING]: 'muted',
    },

    getApplyEligibleBuckets({ includeDeterministic = true, includeVerified = true } = {}) {
      const out = [];
      if (includeDeterministic) out.push(REQUEST_BUCKETS.DETERMINISTIC_DISMISS);
      if (includeVerified) out.push(REQUEST_BUCKETS.VERIFIED_DISMISS);
      return out;
    },

    summarizeStage0ForDashboard(rec) {
      if (!rec.stage0) return null;
      return {
        shortCircuit: Boolean(rec.stage0.shortCircuit),
        originTask: rec.stage0.originTask
          ? { key: rec.stage0.originTask.key, status: rec.stage0.originTask.status, category: rec.stage0.originTask.category }
          : null,
        linkedPRs: (rec.stage0.linkedPRs || []).map((p) => ({ repo: p.repo, number: p.number, state: p.state })),
        linkedIssues: (rec.stage0.linkedIssues || []).map((i) => ({ key: i.key, status: i.status })),
        answeredPrecedents: (rec.stage0.answeredPrecedents || []).length,
        conflictingOrRelatedTasks: (rec.stage0.conflictingOrRelatedTasks || []).map((t) => ({ key: t.key, status: t.status })),
        safety: rec.stage0.request?.safety || null,
      };
    },

    stages: [
      {
        id: 'stage1',
        kind: 'llm',
        modelRole: 'investigator',
        workspaceAccess: WORKSPACE_ACCESS.RO,
        shouldRun: (rec) =>
          !rec.stages?.stage1 &&
          (rec.bucket === REQUEST_BUCKETS.PENDING || rec.bucket === REQUEST_BUCKETS.DEFERRED),
        buildPrompt: buildStage1Prompt,
        validate: validateStage1Output,
        validateGrounding: validateRequestGrounding,
        resolve: (rec, res, { config }) =>
          resolvePostStage1(res, rec, { maxStageRetries: config?.maxStageRetries ?? 2 }),
      },
      {
        id: 'stage2',
        kind: 'llm',
        modelRole: 'reviewer',
        workspaceAccess: WORKSPACE_ACCESS.RO,
        shouldRun: (rec) =>
          Boolean(rec.stages?.stage1?.ok) &&
          !rec.stages?.stage2 &&
          (rec.bucket === REQUEST_BUCKETS.PENDING || rec.bucket === REQUEST_BUCKETS.DEFERRED),
        buildPrompt: buildStage2Prompt,
        validate: validateStage2Output,
        validateGrounding: validateRequestGrounding,
        resolve: (rec, res, { config }) =>
          resolvePostStage2(rec.stages.stage1.value, res, rec, {
            maxStageRetries: config?.maxStageRetries ?? 2,
          }),
      },
      {
        id: 'stage3',
        kind: 'llm',
        modelRole: 'crossVerifier',
        workspaceAccess: WORKSPACE_ACCESS.RO,
        shouldRun: (rec) => rec.bucket === REQUEST_BUCKETS.PENDING_CROSS_VERIFY,
        buildPrompt: buildStage3Prompt,
        validate: validateStage3Output,
        validateGrounding: validateRequestGrounding,
        resolve: (rec, res) => resolvePostStage3(rec.stages.stage1.value, res),
      },
    ],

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
            body: String(r.body || '').slice(0, 12_000),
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
        const full = await wpApiGet(wpCfg, `/api/v1/requests/${encodeURIComponent(item.key)}?peek=1`);
        detail = {
          ...item,
          body: String(full.body ?? item.body ?? '').slice(0, 16_000),
          title: full.title ?? item.title,
          updatedAt: full.updated_at ?? item.updatedAt,
          followup: full.followup || null,
          blocking: Boolean(full.blocking),
          // Cap cell content/command sizes so evidence.json stays bounded even for large scripts.
          cells: (full.cells || []).slice(0, 10).map((c) => ({
            ...c,
            command: c.command ? String(c.command).slice(0, 4000) : c.command,
            content: c.content ? String(c.content).slice(0, 4000) : c.content,
          })),
          questions: full.questions || [],
          // Preserve full change/permission/command substance for accurate safety screening.
          files: (full.files || []).slice(0, 10).map((f) => ({
            path: f.path || f.name || '',
            op: f.op || f.action || '',
            diff: String(f.diff || f.content || '').slice(0, 4000),
          })),
          tool: full.tool || null,
          toolInput: full.tool_input ? String(JSON.stringify(full.tool_input)).slice(0, 4000) : null,
          envRead: full.env_read || null,
          rules: full.rules || null,
          refused: full.refused || null,
          watches: full.watches || [],
          notes: full.notes ? String(full.notes).slice(0, 4000) : null,
          answers: full.answers || null,
          issue: full.issue || null,
          safety: full.safety || item.safety,
          adversarialReview: full.adversarial_review || item.adversarialReview,
          agent: full.agent || item.agent,
          session: full.session || null,
          runner: full.runner || null,
          ref: full.ref || null,
        };
      } catch (err) {
        detail = { ...item, fetchError: err.message };
      }

      const textForRefs = [
        detail.title,
        detail.body,
        ...(detail.cells || []).map((c) => c.command || c.content || ''),
        ...(detail.questions || []).map(
          (q) => `${q.question || ''} ${(q.choices || []).map((c) => `${c.label || ''} ${c.description || ''}`).join(' ')}`
        ),
      ].join('\n');
      const refs = extractReferences(textForRefs, detail.project);
      const keywords = extractSearchKeywords(detail.title, detail.body, 5);

      // 1. Explicit origin task (`detail.issue`).
      const originTask = detail.issue?.key ? await lookupIssueLive(wpCfg, detail.issue.key) : null;

      // 2. Linked PRs (combining text refs + originTask.linkedPRs).
      const prCandidates = new Map();
      for (const pr of refs.prs) {
        const k = pr.repo ? `${pr.repo.toLowerCase()}#${pr.number}` : `project:${pr.project}#${pr.number}`;
        prCandidates.set(k, pr);
      }
      for (const opr of originTask?.linkedPRs || []) {
        if (opr.repo && opr.number) {
          const k = `${opr.repo.toLowerCase()}#${opr.number}`;
          if (!prCandidates.has(k)) prCandidates.set(k, { repo: opr.repo, number: opr.number });
        }
      }

      const totalExtractedPRs = prCandidates.size;
      const linkedPRs = [];
      const repoPaths = new Set();
      for (const pr of [...prCandidates.values()].slice(0, 8)) {
        if (pr.repo) {
          const local = cachedRepoMap.get(pr.repo.toLowerCase());
          if (local) repoPaths.add(local);
        }
        const res = await lookupPullLive(wpCfg, config.wpBin, pr, { projectKey: detail.project });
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
            supersededAt: d.superseded_at || null,
            ci: d.ci || '',
            headSha: d.head_sha ? String(d.head_sha).slice(0, 10) : '',
            baseRef: d.base_ref || '',
            headRef: d.head_ref || '',
            armed: Boolean(d.armed),
            holds: (d.shipping?.holds || []).slice(0, 6),
            failedChecks: (d.shipping?.checks || [])
              .filter((c) => c.state === 'failed' || c.state === 'failure' || c.state === 'error')
              .map((c) => ({ name: c.name, state: c.state, description: String(c.description || '').slice(0, 200) })),
          });
        } else {
          linkedPRs.push({ repo: pr.repo || pr.project || '', number: pr.number, state: 'unknown', error: res.error });
        }
      }

      // 3. Linked issues (full API details, deduplicated against originTask).
      const linkedIssues = [];
      for (const issKey of refs.issues.slice(0, 8)) {
        if (originTask && issKey.toUpperCase() === originTask.key.toUpperCase()) continue;
        const info = await lookupIssueLive(wpCfg, issKey);
        if (info) linkedIssues.push(info);
      }

      // 4. Project goals (approved vs suggestions), principles, and relevant ADRs with bodies.
      const projectContext = await lookupProjectContext(wpCfg, detail.project, keywords, refs.adrs);

      // 5. Previously answered requests / decisions / glossary on the same topic.
      let answeredPrecedents = [];
      try {
        const params = new URLSearchParams({
          answered_only: '1',
          title: String(detail.title || '').slice(0, 160),
        });
        if (detail.body) params.set('body', String(detail.body).slice(0, 400));
        if (detail.questions?.[0]?.question) {
          params.set('question', String(detail.questions[0].question).slice(0, 240));
        }
        if (detail.project && detail.project !== 'me') params.set('project', detail.project);
        if (originTask?.key) params.set('issue', originTask.key);
        const prec = await wpApiGet(wpCfg, `/api/v1/requests/precedent?${params.toString()}`);
        answeredPrecedents = (prec?.hits || []).slice(0, 5).map((h) => ({
          kind: h.kind || 'answered_request',
          ref: h.ref || `R-${h.id}`,
          title: String(h.title || '').slice(0, 140),
          summary: String(h.summary || '').slice(0, 240),
          state: h.state || 'answered',
          score: h.score ?? null,
        }));
      } catch {
        answeredPrecedents = [];
      }

      // 6. Potentially conflicting / superseding / regressed tasks (BOTH open AND completed via archived=1!).
      let conflictingOrRelatedTasks = [];
      if (detail.project && detail.project !== 'me' && keywords.length > 0) {
        try {
          const q = keywords.slice(0, 3).join(' ');
          const searchRes = await wpApiGet(
            wpCfg,
            `/api/v1/search/all?q=${encodeURIComponent(q)}&project=${encodeURIComponent(detail.project)}&kinds=issue&archived=1`
          );
          const issueGroup = (searchRes?.groups || []).find((g) => g.kind === 'issue');
          const alreadyKnown = new Set([
            ...(originTask ? [originTask.key.toUpperCase()] : []),
            ...linkedIssues.map((i) => i.key.toUpperCase()),
          ]);
          const hits = (issueGroup?.hits || [])
            .filter((h) => h.key && !alreadyKnown.has(String(h.key).toUpperCase()))
            .slice(0, 6);
          for (const h of hits) {
            const info = await lookupIssueLive(wpCfg, h.key);
            if (info) {
              conflictingOrRelatedTasks.push({
                key: info.key,
                status: info.status,
                category: info.category,
                title: info.title,
                resolvedAt: info.resolvedAt,
                linkedPRs: info.linkedPRs.slice(0, 3),
              });
            }
          }
        } catch {
          conflictingOrRelatedTasks = [];
        }
      }

      for (const [repoSlug, localPath] of cachedRepoMap.entries()) {
        if (detail.projectName && repoSlug.endsWith(`/${detail.projectName.toLowerCase()}`)) {
          repoPaths.add(localPath);
        }
      }

      const relatedOpenRequests = cachedOpenList
        .filter((other) => {
          if (other.key === detail.key) return false;
          if (other.project !== detail.project) return false;
          for (const pr of refs.prs) {
            if (mentionsPrNumber(other.title, pr.number) || other.body.includes(`/pulls/${pr.number}`)) return true;
          }
          for (const iss of refs.issues) {
            if (other.title.includes(iss) || other.body.includes(iss)) return true;
          }
          if (originTask && (other.title.includes(originTask.key) || other.body.includes(originTask.key))) {
            return true;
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
        originTask,
        linkedPRs,
        totalExtractedPRs,
        linkedIssues,
        openRequests: cachedOpenList,
      });

      return {
        collectedAt: new Date().toISOString(),
        request: detail,
        originTask,
        linkedPRs,
        linkedIssues,
        projectContext,
        answeredPrecedents,
        conflictingOrRelatedTasks,
        relatedOpenRequests,
        readOnlyRepos,
        repoSnapshots,
        ...det,
        meta: det.dismissMessage ? { dismissMessage: det.dismissMessage } : {},
      };
    },

    formatReport(state, summary) {
      const byBucket = (b) =>
        state.order.map((k) => state.items[k]).filter((it) => it && it.bucket === b);

      const lines = [
        '# Waypoint Request Inbox Triage Report',
        '',
        `- **Status:** ${summary.status} (${summary.done}/${summary.total} finished)`,
        `- **Updated:** ${summary.updatedAt}`,
        '',
        '## Summary Counts',
        '| Bucket | Count | Meaning |',
        '|---|---:|---|',
        `| \`deterministic_dismiss\` | ${summary.counts.deterministic_dismiss || 0} | 100% objective proof (PR merged/closed, canceled origin task, exact dupe; zero safety/ops flags) |`,
        `| \`verified_dismiss\` | ${summary.counts.verified_dismiss || 0} | Triple-verified dismiss (Qwen4 -> Adversarial Qwen4 -> Cross-family DeepSeek/Muse) |`,
        `| \`agent_can_handle\` | ${summary.counts.agent_can_handle || 0} | Real work an agent should handle (do NOT blindly dismiss before fixing) |`,
        `| \`needs_human_rewrite\` | ${summary.counts.needs_human_rewrite || 0} | Needs human, but poorly filed or missing safety/goal context — polish/refile first |`,
        `| \`keep_needs_human\` | ${summary.counts.keep_needs_human || 0} | Legitimate, safe, goal-aligned human request — keep as-is |`,
        `| \`pending_cross_verify\` | ${summary.counts.pending_cross_verify || 0} | Passed Qwen4×2; awaiting free DeepSeek/Muse cross-family check |`,
        `| \`deferred\` | ${summary.counts.deferred || 0} | Deferred on transient error (will retry automatically) |`,
        `| \`escalated\` | ${summary.counts.escalated || 0} | Reviewers disagreed, safety policy blocked, or low confidence — hold for stronger review |`,
        `| \`applied_dismiss\` | ${summary.counts.applied_dismiss || 0} | Dismissed via explicit opt-in apply |`,
        `| \`closed_external\` | ${summary.counts.closed_external || 0} | Closed or snoozed externally on Waypoint |`,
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

      const extraFlags = (it) => {
        const s1 = it.stages?.stage1?.value;
        const tags = [];
        if (s1?.safety_assessment && s1.safety_assessment !== 'safe' && s1.safety_assessment !== 'unknown') {
          tags.push(`safety=${s1.safety_assessment}`);
        }
        if (s1?.goal_tension && s1.goal_tension.toLowerCase() !== 'none') {
          tags.push(`goal_tension=${s1.goal_tension.slice(0, 120)}`);
        }
        if (s1?.conflicting_tasks?.length) {
          tags.push(`conflicts=${s1.conflicting_tasks.join('; ').slice(0, 140)}`);
        }
        if (it.applyError) {
          tags.push(`apply_error=${it.applyError.slice(0, 160)}`);
        }
        return tags.length ? `\n  - Flags: ${tags.join(' | ')}` : '';
      };

      section('1. Ready to Dismiss — Deterministic (0-Token Proof)', REQUEST_BUCKETS.DETERMINISTIC_DISMISS, (it) =>
        `- **${it.key}** (${it.kind}) — ${it.title}\n  - Proof: ${it.finalReason}${extraFlags(it)}`
      );
      section('2. Ready to Dismiss — Triple-Verified (Qwen4 × 2 + Cross-Family)', REQUEST_BUCKETS.VERIFIED_DISMISS, (it) =>
        `- **${it.key}** (${it.kind}) — ${it.title}\n  - Reason: ${it.meta?.dismissMessage || it.finalReason}${extraFlags(it)}`
      );
      section('3. Agent-Solvable Backlog (Dispatch Agents, Do Not Blindly Dismiss)', REQUEST_BUCKETS.AGENT_CAN_HANDLE, (it) =>
        `- **${it.key}** (${it.kind}) — ${it.title}\n  - Suggested action: ${it.meta?.suggestedAgentAction || it.finalReason}${extraFlags(it)}`
      );
      section('4. Needs Human Attention — Flagged for Rewrite/Refiling by Stronger Agent', REQUEST_BUCKETS.NEEDS_HUMAN_REWRITE, (it) =>
        `- **${it.key}** (${it.kind}) — ${it.title}\n  - Rewrite notes: ${it.meta?.rewriteNotes || it.finalReason}${extraFlags(it)}`
      );
      section('5. Keep — Valid Human Requests', REQUEST_BUCKETS.KEEP_NEEDS_HUMAN, (it) =>
        `- **${it.key}** (${it.kind}) — ${it.title}\n  - Why keep: ${it.finalReason}${extraFlags(it)}`
      );
      section('6. Escalated / Disagreed', REQUEST_BUCKETS.ESCALATED, (it) =>
        `- **${it.key}** (${it.kind}) — ${it.title}\n  - Notes: ${it.finalReason}${extraFlags(it)}`
      );

      return lines.join('\n');
    },

    formatApplyScript(state, config = {}) {
      const shQuote = (s) => `'${String(s || '').replaceAll("'", "'\\''")}'`;
      const cliPath = path.join(path.dirname(new URL(import.meta.url).pathname), '..', 'cli.mjs');
      const lines = [
        '#!/usr/bin/env bash',
        'set -euo pipefail',
        '# Auditable guarded dismissal runner (review REPORT.md first!).',
        '# Executes through cli.mjs --apply-actions so live TOCTOU, safety-rescreen, and PR/issue re-checks run before every dismissal.',
        '# NOTE: Requires a person token (agent tokens can only withdraw own requests with server-verified mootness).',
        '',
        `node ${shQuote(cliPath)} --adapter waypoint-requests --state-dir ${shQuote(config.stateDir || '')} --apply-actions "$@"`,
        '',
        '# --- Reference list of currently queued dismissals (for human audit only) ---',
      ];
      for (const bucket of [REQUEST_BUCKETS.DETERMINISTIC_DISMISS, REQUEST_BUCKETS.VERIFIED_DISMISS]) {
        const items = state.order.map((k) => state.items[k]).filter((it) => it && it.bucket === bucket);
        lines.push(`# === ${bucket} (${items.length}) ===`);
        for (const it of items) {
          const msg = (it.meta?.dismissMessage || it.finalReason || 'Triaged stale/obsolete').slice(0, 240);
          lines.push(`# wp request dismiss ${shQuote(it.key)} -m ${shQuote(`[${bucket}] ${msg}`)}`);
        }
      }
      lines.push('');
      return lines.join('\n');
    },

    async preflightApply(config, { log = () => {} } = {}) {
      try {
        const wpCfg = readWaypointConfig(config.hostHome);
        const me = await wpApiGet(wpCfg, '/api/v1/me');
        const isAgent = Boolean(me?.agent || me?.token_kind === 'agent' || me?.is_agent);
        if (isAgent) {
          log(
            '[apply:preflight] WARNING: Active Waypoint token is an agent identity; `wp request dismiss` will only succeed for own requests satisfying server-verified mootness. Run with a person token to apply semantic dismissals.'
          );
        }
        return { ok: true, actor: me };
      } catch (err) {
        return { ok: false, error: `Could not verify Waypoint actor via /api/v1/me: ${err.message}` };
      }
    },

    async applyAction(rec, config) {
      // Full pre-apply TOCTOU + safety-rescreen + motivating-entity re-verification.
      const wpCfg = readWaypointConfig(config.hostHome);
      try {
        const live = await wpApiGet(wpCfg, `/api/v1/requests/${encodeURIComponent(rec.key)}?peek=1`);
        if (live.state && live.state !== 'open') {
          return {
            ok: true,
            nextBucket: REQUEST_BUCKETS.CLOSED_EXTERNAL,
            note: `Already ${live.state} on Waypoint (closed externally)`,
          };
        }
        const expectedUpdated = rec.stage0?.request?.updatedAt || '';
        if (expectedUpdated && live.updated_at && live.updated_at !== expectedUpdated) {
          return {
            ok: false,
            skipped: true,
            error: `Request ${rec.key} changed since Stage 0 (${expectedUpdated} -> ${live.updated_at}); re-triage before dismissing`,
          };
        }
        // Re-check safety verdict (RescreenRequestSafety updates request_safety without bumping updated_at!).
        const prevSafety = String(rec.stage0?.request?.safety?.verdict || '').toLowerCase();
        const liveSafety = String(live.safety?.verdict || '').toLowerCase();
        if (liveSafety && liveSafety !== prevSafety) {
          return {
            ok: false,
            skipped: true,
            error: `Request ${rec.key} safety verdict changed since Stage 0 (${prevSafety || 'none'} -> ${liveSafety}); re-triage before dismissing`,
          };
        }
        // Re-verify motivating linked PRs and originTask haven't reopened since Stage 0!
        for (const pr of rec.stage0?.linkedPRs || []) {
          if (pr.state === 'merged' || pr.state === 'closed') {
            const freshPr = await lookupPullLive(wpCfg, config.wpBin, pr, {
              projectKey: rec.project,
              bypassCache: true,
            });
            if (freshPr.ok && freshPr.value && freshPr.value.state === 'open') {
              return {
                ok: false,
                skipped: true,
                error: `Motivating PR ${pr.repo}#${pr.number} is now open again; refusing dismissal`,
              };
            }
          }
        }
        if (rec.stage0?.originTask?.key) {
          const prevCat = String(rec.stage0.originTask.category || '').toLowerCase();
          const freshIss = await lookupIssueLive(wpCfg, rec.stage0.originTask.key, { bypassCache: true });
          if (freshIss && prevCat === 'canceled' && String(freshIss.category || '').toLowerCase() !== 'canceled') {
            return {
              ok: false,
              skipped: true,
              error: `Origin task ${freshIss.key} moved out of canceled (${freshIss.status}); refusing dismissal`,
            };
          }
        }
      } catch (err) {
        return {
          ok: false,
          skipped: true,
          error: `Pre-apply freshness check failed for ${rec.key}: ${err.message}`,
        };
      }

      const msg = `[${rec.bucket}] ${(rec.meta?.dismissMessage || rec.finalReason || 'Triaged stale/obsolete').slice(0, 240)}`;
      try {
        execFileSync(config.wpBin, ['request', 'dismiss', rec.key, '-m', msg], {
          encoding: 'utf8',
          stdio: ['ignore', 'pipe', 'pipe'],
          timeout: 30_000,
        });
        // Verify post-command state actually moved out of open!
        const after = await wpApiGet(wpCfg, `/api/v1/requests/${encodeURIComponent(rec.key)}?peek=1`);
        if (after.state === 'open') {
          return {
            ok: false,
            error: `wp request dismiss exited 0 but ${rec.key} is still open on Waypoint`,
          };
        }
        return { ok: true, nextBucket: REQUEST_BUCKETS.APPLIED_DISMISS, note: `${after.state}: ${msg}` };
      } catch (err) {
        return { ok: false, error: (err.stderr || err.message || '').toString().trim().slice(0, 300) };
      }
    },
  };
}
