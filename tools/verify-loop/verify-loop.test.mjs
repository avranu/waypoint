import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import {
  REQUEST_BUCKETS,
  collectRepoSnapshot,
  evaluateDeterministicRequestRules,
  extractReferences,
  extractSearchKeywords,
  resolvePostStage1,
  resolvePostStage2,
  resolvePostStage3,
  validateStage1Output,
  validateStage2Output,
  validateStage3Output,
} from './adapters/waypoint-requests.mjs';
import { buildConfig } from './lib/config.mjs';
import {
  clearStaleOutput,
  detectRateOrQuotaLimit,
  readOrExtractJsonObject,
  validateFinalEnvelope,
} from './lib/contracts.mjs';
import { applyAdapterActions, runVerifyLoop } from './lib/orchestrator.mjs';
import { resolveModelChain } from './lib/runner.mjs';
import {
  WORKSPACE_ACCESS,
  buildReadOnlySandboxInvocation,
  buildSandboxInvocation,
} from './lib/sandbox.mjs';
import { evaluateDeterministicStallProbe, normalizeStallVerdict } from './lib/stall-investigator.mjs';
import { CORE_BUCKETS, loadState } from './lib/state.mjs';

test('contracts: generic validateFinalEnvelope rejects provisional drafts, arrays, and enforces low-confidence downgrade', () => {
  const missingFinal = validateFinalEnvelope(
    {
      verdict: 'PASS',
      confidence: 'high',
      summary: 'All checks passed cleanly',
      evidence: [{ source: 'test', detail: '11/11 passed' }],
    },
    { verdicts: ['PASS', 'FAIL'] }
  );
  assert.equal(missingFinal.ok, false);
  assert.match(missingFinal.error, /final/);

  const arr = validateFinalEnvelope([], { verdicts: ['PASS', 'FAIL'] });
  assert.equal(arr.ok, false);

  const downgraded = validateFinalEnvelope(
    {
      final: true,
      verdict: 'PASS',
      confidence: 'low',
      summary: 'Looks mostly fine but did not verify edge case',
      evidence: [{ source: 'log', detail: 'partial run only' }],
    },
    { verdicts: ['PASS', 'FAIL'], lowConfidenceDowngrade: { PASS: 'FAIL' } }
  );
  assert.equal(downgraded.ok, true);
  assert.equal(downgraded.value.verdict, 'FAIL');
  assert.equal(downgraded.value.downgraded_from_low_confidence, true);
});

test('waypoint-requests contracts: low-confidence dismissal auto-downgrades fail-closed across all 3 stages & validates safety_assessment', () => {
  const badSafety = validateStage1Output({
    final: true,
    verdict: 'keep_needs_human',
    confidence: 'high',
    safety_assessment: 'bogus_value',
    summary: 'Valid human policy decision requiring Jess input',
    evidence: [{ source: 'evidence.json', detail: 'product decision' }],
  });
  assert.equal(badSafety.ok, false);

  const s1 = validateStage1Output({
    final: true,
    verdict: 'propose_dismiss',
    reason_code: 'conflicts_with_goals_or_intent',
    confidence: 'low',
    safety_assessment: 'safe',
    goal_tension: 'May conflict with goal #634',
    summary: 'Might conflict with goal #634 on trustworthy text',
    evidence: [{ source: 'goal#634', detail: 'goal mentions trustworthy text' }],
  });
  assert.equal(s1.ok, true);
  assert.equal(s1.value.verdict, 'unsure_keep');

  const s2 = validateStage2Output({
    final: true,
    verdict: 'APPROVE',
    confidence: 'low',
    critique: 'Looks probably fine but could not check host',
    evidence: [{ source: 'evidence.json', detail: 'host state unverified' }],
  });
  assert.equal(s2.ok, true);
  assert.equal(s2.value.verdict, 'ESCALATE');

  const s3 = validateStage3Output({
    final: true,
    verdict: 'APPROVE_DISMISS',
    confidence: 'low',
    rationale: 'Not 100% sure but seems stale',
    evidence: [{ source: 'evidence.json', detail: 'PR still open' }],
  });
  assert.equal(s3.ok, true);
  assert.equal(s3.value.verdict, 'NEEDS_STRONGER_REVIEW');
});

test('contracts: stale output cleanup and fenced JSON extraction', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-test-'));
  const file = path.join(dir, 'out.json');
  fs.writeFileSync(file, '{"stale": true}', 'utf8');
  clearStaleOutput(file);
  assert.equal(fs.existsSync(file), false);

  const ext = readOrExtractJsonObject(
    file,
    'prose before\n```json\n{"final": true, "verdict": "keep_needs_human"}\n```\nprose after'
  );
  assert.equal(ext.ok, true);
  assert.equal(ext.source, 'stdout_fence');
  assert.equal(ext.value.verdict, 'keep_needs_human');
  fs.rmSync(dir, { recursive: true, force: true });
});

test('contracts: detects OpenCode free-tier and 429 rate limits', () => {
  assert.equal(detectRateOrQuotaLimit('Free usage limit reached. Switch to an OpenCode Go model').limited, true);
  assert.equal(detectRateOrQuotaLimit('HTTP 429 Too Many Requests').limited, true);
  assert.equal(detectRateOrQuotaLimit('normal output 200 OK').limited, false);
});

test('runner: resolveModelChain excludes paid opencode-go models unless explicitly allowed', () => {
  const cfgDefault = buildConfig();
  const freeOnly = resolveModelChain(cfgDefault.models.crossVerifier, { allowGoFallback: false });
  assert.deepEqual(freeOnly, ['opencode/deepseek-v4.1-flash-free', 'opencode/muse-ember-1.1-free']);

  const withPaid = resolveModelChain(cfgDefault.models.crossVerifier, { allowGoFallback: true });
  assert.ok(withPaid.includes('opencode-go/deepseek-v4.1-flash'));
});

test('sandbox: supports role-scoped workspaceAccess (none, ro, rw) and rubricExtensionsFile mounts', () => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-sb-'));
  const fakeHome = path.join(tmp, 'home');
  const fakeRepo = path.join(tmp, 'repo');
  const stateDir = path.join(tmp, 'state');
  const stepDir = path.join(stateDir, 'items', 'WP_R-1');
  const rubricFile = path.join(stateDir, 'rubric-extensions.md');
  fs.mkdirSync(path.join(fakeHome, '.ssh'), { recursive: true });
  fs.mkdirSync(path.join(fakeHome, '.config', 'waypoint'), { recursive: true });
  fs.mkdirSync(path.join(fakeHome, '.config', 'opencode'), { recursive: true });
  fs.mkdirSync(fakeRepo, { recursive: true });
  fs.mkdirSync(stateDir, { recursive: true });
  fs.writeFileSync(rubricFile, '# Rubric\n', 'utf8');

  const invRo = buildReadOnlySandboxInvocation({
    image: 'ubuntu:24.04',
    containerName: 'wp-verify-ro',
    innerCmd: 'opencode',
    innerArgs: ['run'],
    stepDir,
    stateDir,
    readOnlyRepos: [fakeRepo],
    rubricExtensionsFile: rubricFile,
    hostHome: fakeHome,
  });
  const joinedRo = invRo.args.join(' ');
  assert.ok(joinedRo.includes('--cap-drop=ALL'));
  assert.ok(joinedRo.includes('--security-opt=no-new-privileges'));
  assert.ok(joinedRo.includes(`type=bind,src=${fakeRepo},dst=${fakeRepo},readonly`));
  assert.ok(joinedRo.includes(`type=bind,src=${rubricFile},dst=${rubricFile},readonly`));
  assert.ok(joinedRo.includes(`type=bind,src=${stepDir},dst=${stepDir}`));
  assert.equal(joinedRo.includes(path.join(fakeHome, '.ssh')), false);
  assert.equal(joinedRo.includes(path.join(fakeHome, '.config', 'waypoint')), false);
  assert.ok(joinedRo.includes('WP_TOKEN='));
  assert.ok(joinedRo.includes('WAYPOINT_TOKEN='));

  const invNone = buildSandboxInvocation({
    image: 'ubuntu:24.04',
    containerName: 'wp-verify-none',
    innerCmd: 'opencode',
    innerArgs: ['run'],
    stepDir,
    stateDir,
    workspaceAccess: WORKSPACE_ACCESS.NONE,
    repos: [fakeRepo],
    hostHome: fakeHome,
  });
  assert.equal(invNone.args.join(' ').includes(fakeRepo), false);
  assert.deepEqual(invNone.mountedRepos, []);

  const invRw = buildSandboxInvocation({
    image: 'ubuntu:24.04',
    containerName: 'wp-verify-rw',
    innerCmd: 'opencode',
    innerArgs: ['run'],
    stepDir,
    stateDir,
    workspaceAccess: WORKSPACE_ACCESS.RW,
    repos: [fakeRepo],
    rubricExtensionsFile: rubricFile,
    rubricWritable: true,
    hostHome: fakeHome,
  });
  const joinedRw = invRw.args.join(' ');
  assert.ok(joinedRw.includes(`type=bind,src=${fakeRepo},dst=${fakeRepo}`));
  assert.equal(joinedRw.includes(`dst=${fakeRepo},readonly`), false);
  assert.ok(joinedRw.includes(`type=bind,src=${rubricFile},dst=${rubricFile}`));
  assert.equal(joinedRw.includes(`dst=${rubricFile},readonly`), false);
  assert.equal(joinedRw.includes(path.join(fakeHome, '.ssh')), false);

  fs.rmSync(tmp, { recursive: true, force: true });
});

test('waypoint-requests: collectRepoSnapshot and extractReferences/extractSearchKeywords', () => {
  const snap = collectRepoSnapshot(process.cwd());
  assert.ok(snap);
  assert.ok(snap.head.length >= 7);
  assert.ok(snap.recentCommits.length >= 1);

  const refs = extractReferences(
    'Jess/waypoint#950 https://git.jmann.me/Jess/waypoint/pulls/950 for WP-2954 per WP-ADR151 (UTF-8)',
    'WP'
  );
  assert.deepEqual(refs.prs, [{ repo: 'Jess/waypoint', number: 950 }]);
  assert.deepEqual(refs.issues, ['WP-2954']);
  assert.deepEqual(refs.adrs, ['ADR151']);

  const kws = extractSearchKeywords('Re-authenticate cursor-agent on runner host', 'Disable cursor audits');
  assert.ok(kws.includes('re-authenticate') || kws.includes('cursor-agent'));
});

test('stall investigator: deterministic log/CPU checks and fail-open verdict normalization', () => {
  assert.equal(
    evaluateDeterministicStallProbe({ idleMs: 20 * 60_000, elapsedMs: 20 * 60_000, logGrew: true, cpuPercent: 0 }).decision,
    'continue'
  );
  assert.equal(
    evaluateDeterministicStallProbe({ idleMs: 20 * 60_000, elapsedMs: 20 * 60_000, logGrew: false, cpuPercent: 12 }).decision,
    'continue'
  );
  assert.equal(
    evaluateDeterministicStallProbe({ idleMs: 20 * 60_000, elapsedMs: 20 * 60_000, logGrew: false, cpuPercent: 0.2 }).decision,
    'investigate_llm'
  );
  assert.equal(normalizeStallVerdict(null).action, 'continue');
  assert.equal(normalizeStallVerdict({ action: 'kill_and_retry', diagnosis: 'stuck' }).action, 'kill_and_retry');
});

test('waypoint-requests Stage 0: originTask cancellation, merged PR blocker, and strict exclusions for ops/deploy/safety', () => {
  const canceledOrigin = evaluateDeterministicRequestRules({
    request: {
      key: 'WP:R-800',
      project: 'WP',
      title: 'Clarify edge case for feature X',
      body: 'Need clarification before implementing.',
      createdAt: '2026-12-28T10:00:00Z',
    },
    originTask: { key: 'WP-2999', status: "Won't Do", category: 'canceled' },
    linkedPRs: [],
    linkedIssues: [],
    openRequests: [],
  });
  assert.equal(canceledOrigin.shortCircuit, true);
  assert.equal(canceledOrigin.reasonCode, 'stale_origin_task_closed');

  // Safety-flagged request must NEVER be Stage-0 auto-dismissed even if origin task is canceled!
  const safetyFlagged = evaluateDeterministicRequestRules({
    request: {
      key: 'WP:R-801',
      project: 'WP',
      title: 'Clarify prod rotation',
      body: 'Touch prod host.',
      safety: { verdict: 'flagged', flags: ['other_hosts'] },
      createdAt: '2026-12-28T10:00:00Z',
    },
    originTask: { key: 'WP-2999', status: "Won't Do", category: 'canceled' },
    linkedPRs: [],
    linkedIssues: [],
    openRequests: [],
  });
  assert.equal(safetyFlagged.shortCircuit, false);

  // Completed (Done) origin task does NOT Stage-0 auto-dismiss (could be post-merge ops); Stage 1/2/3 checks it.
  const doneOrigin = evaluateDeterministicRequestRules({
    request: {
      key: 'FC:R-14',
      project: 'FC',
      title: 'Build and deploy codeql-job:2.27.2-3 on legba',
      body: 'Deploy on legba.',
      createdAt: '2026-12-31T10:00:00Z',
    },
    originTask: { key: 'FC-19', status: 'Done', category: 'done' },
    linkedPRs: [],
    linkedIssues: [],
    openRequests: [],
  });
  assert.equal(doneOrigin.shortCircuit, false);

  const mergedBlocker = evaluateDeterministicRequestRules({
    request: {
      key: 'WP:R-745',
      project: 'WP',
      title: 'Jess/waypoint#950: Should PR #950 be squashed?',
      body: "Jess/waypoint#950 can't merge until you answer this.",
      createdAt: '2026-12-30T21:34:00Z',
    },
    linkedPRs: [{ repo: 'Jess/waypoint', number: 950, state: 'closed', closedAt: '2026-12-31T12:10:00Z' }],
    linkedIssues: [],
    openRequests: [],
  });
  assert.equal(mergedBlocker.shortCircuit, true);
  assert.equal(mergedBlocker.reasonCode, 'stale_merged_or_closed');

  const readyToDeploy = evaluateDeterministicRequestRules({
    request: {
      key: 'EGRE:R-7',
      project: 'EGRE',
      title: 'egress-search (PR #6) is ready to deploy on chiron (COMPOSE_PROFILES=search)',
      body: 'Deploy egress-search on chiron.',
      createdAt: '2026-11-05T23:00:00Z',
    },
    linkedPRs: [{ repo: 'Homelab/egress', number: 6, state: 'merged', mergedAt: '2026-11-05T23:30:54Z' }],
    linkedIssues: [],
    openRequests: [],
  });
  assert.equal(readyToDeploy.shortCircuit, false);

  const mailProvisioning = evaluateDeterministicRequestRules({
    request: {
      key: 'ANANSI:R-50',
      project: 'ANANSI',
      title: 'Provision anansi@jmann.me on the mail gate so Anansi email can move to it (ANANSI-7, PR #7)',
      body: 'Provision anansi@jmann.me on the mail gate.',
      createdAt: '2026-11-02T23:00:00Z',
    },
    linkedPRs: [{ repo: 'Assistant/anansi', number: 7, state: 'merged', mergedAt: '2026-11-02T23:09:42Z' }],
    linkedIssues: [],
    openRequests: [],
  });
  assert.equal(mailProvisioning.shortCircuit, false);
});

test('orchestrator: generic runVerifyLoop enforces multi-stage gating, outerPass hook, rate-limit deferral, and dry-run safety', async () => {
  const stateDir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-orch-'));
  const config = buildConfig({ stateDir, sandboxMode: 'host' });

  const items = [
    { id: 1, key: 'WP:R-1', project: 'WP', kind: 'question', title: 'Stale PR #1' },
    { id: 2, key: 'WP:R-2', project: 'WP', kind: 'question', title: 'Triple-verified dismiss' },
    { id: 3, key: 'WP:R-3', project: 'WP', kind: 'question', title: 'Stage 2 catches false dismiss' },
    { id: 4, key: 'WP:R-4', project: 'WP', kind: 'question', title: 'Stage 3 rate limited' },
    { id: 5, key: 'WP:R-5', project: 'WP', kind: 'action', title: 'Needs human rewrite' },
  ];

  const appliedKeys = [];
  let outerRan = false;
  const adapter = {
    name: 'mock-requests',
    knownBuckets: Object.values(REQUEST_BUCKETS),
    inProgressBuckets: [REQUEST_BUCKETS.PENDING, REQUEST_BUCKETS.PENDING_CROSS_VERIFY],
    externalCloseBucket: REQUEST_BUCKETS.APPLIED_DISMISS,
    appliedBucket: REQUEST_BUCKETS.APPLIED_DISMISS,
    async listItems() {
      return items;
    },
    async collectEvidence(item) {
      if (item.key === 'WP:R-1') {
        return {
          shortCircuit: true,
          bucket: REQUEST_BUCKETS.DETERMINISTIC_DISMISS,
          finalReason: 'PR #1 merged',
          meta: { dismissMessage: 'PR #1 merged' },
          readOnlyRepos: [],
        };
      }
      return { shortCircuit: false, readOnlyRepos: [] };
    },
    stages: [
      {
        id: 'stage1',
        modelRole: 'investigator',
        shouldRun: (rec) => !rec.stages?.stage1 && rec.bucket === CORE_BUCKETS.PENDING,
        buildPrompt: (rec) => `s1 ${rec.key}`,
        validate: validateStage1Output,
        resolve: (_rec, res) => resolvePostStage1(res),
      },
      {
        id: 'stage2',
        modelRole: 'reviewer',
        shouldRun: (rec) =>
          Boolean(rec.stages?.stage1?.ok) && !rec.stages?.stage2 && rec.bucket === CORE_BUCKETS.PENDING,
        buildPrompt: (rec) => `s2 ${rec.key}`,
        validate: validateStage2Output,
        resolve: (rec, res) => resolvePostStage2(rec.stages.stage1.value, res),
      },
      {
        id: 'stage3',
        modelRole: 'crossVerifier',
        shouldRun: (rec) => rec.bucket === REQUEST_BUCKETS.PENDING_CROSS_VERIFY,
        buildPrompt: (rec) => `s3 ${rec.key}`,
        validate: validateStage3Output,
        resolve: (rec, res) => resolvePostStage3(rec.stages.stage1.value, res),
      },
    ],
    async outerPass() {
      outerRan = true;
      return { incremented: true };
    },
    formatReport: () => '# report\n',
    formatApplyScript: () => '#!/bin/sh\n',
    async applyAction(rec) {
      appliedKeys.push(rec.key);
      return { ok: true, nextBucket: REQUEST_BUCKETS.APPLIED_DISMISS, note: 'dismissed' };
    },
  };

  const calls = [];
  const mockRunStage = async ({ title }) => {
    calls.push(title);
    if (title === 'stage1-WP:R-2') {
      return {
        ok: true,
        value: { final: true, verdict: 'propose_dismiss', reason_code: 'already_handled', confidence: 'high', safety_assessment: 'safe', summary: 'Handled on main', evidence: [{ source: 'git', detail: 'commit fixed it' }], dismiss_message: 'Already handled' },
      };
    }
    if (title === 'stage2-WP:R-2') {
      return {
        ok: true,
        value: { final: true, verdict: 'APPROVE', confidence: 'high', critique: 'Confirmed handled', evidence: [{ source: 'git', detail: 'verified commit' }] },
      };
    }
    if (title === 'stage3-WP:R-2') {
      return {
        ok: true,
        value: { final: true, verdict: 'APPROVE_DISMISS', confidence: 'high', rationale: 'Independently verified handled', evidence: [{ source: 'git', detail: 'verified' }], dismiss_message: 'Verified handled' },
      };
    }
    if (title === 'stage1-WP:R-3') {
      return {
        ok: true,
        value: { final: true, verdict: 'propose_dismiss', reason_code: 'already_handled', confidence: 'high', safety_assessment: 'safe', summary: 'Claims handled', evidence: [{ source: 'x', detail: 'weak proof' }] },
      };
    }
    if (title === 'stage2-WP:R-3') {
      return {
        ok: true,
        value: { final: true, verdict: 'REJECT', confidence: 'high', critique: 'Commit was never pushed!', evidence: [{ source: 'git', detail: 'HEAD lacks commit' }] },
      };
    }
    if (title === 'stage1-WP:R-4') {
      return {
        ok: true,
        value: { final: true, verdict: 'propose_dismiss', reason_code: 'duplicate', confidence: 'high', safety_assessment: 'safe', summary: 'Dup of R-9', evidence: [{ source: 'wp', detail: 'R-9 identical' }] },
      };
    }
    if (title === 'stage2-WP:R-4') {
      return {
        ok: true,
        value: { final: true, verdict: 'APPROVE', confidence: 'high', critique: 'Confirmed duplicate', evidence: [{ source: 'wp', detail: 'R-9 open' }] },
      };
    }
    if (title === 'stage3-WP:R-4') {
      return { ok: false, rateLimited: true, error: 'Free usage limit reached' };
    }
    if (title === 'stage1-WP:R-5') {
      return {
        ok: true,
        value: { final: true, verdict: 'needs_human_rewrite', confidence: 'high', safety_assessment: 'flagged_needs_guards', summary: 'Truncated ask', evidence: [{ source: 'req', detail: 'body ends mid-sentence' }], rewrite_notes: 'Include full options' },
      };
    }
    if (title === 'stage2-WP:R-5') {
      return {
        ok: true,
        value: { final: true, verdict: 'APPROVE', confidence: 'high', critique: 'Yes needs rewrite', evidence: [{ source: 'req', detail: 'missing options' }], rewrite_notes: 'Include 2 concrete options' },
      };
    }
    throw new Error(`Unexpected call ${title}`);
  };

  const { state, summary } = await runVerifyLoop({ config, adapter, runStageFn: mockRunStage, log: () => {} });
  assert.equal(outerRan, true);
  assert.equal(state.outerPass, 1);
  assert.equal(appliedKeys.length, 0, 'dry-run must NEVER apply side effects');
  assert.equal(state.items['WP:R-1'].bucket, REQUEST_BUCKETS.DETERMINISTIC_DISMISS);
  assert.equal(state.items['WP:R-2'].bucket, REQUEST_BUCKETS.VERIFIED_DISMISS);
  assert.equal(state.items['WP:R-3'].bucket, REQUEST_BUCKETS.KEEP_NEEDS_HUMAN);
  assert.equal(state.items['WP:R-4'].bucket, REQUEST_BUCKETS.PENDING_CROSS_VERIFY);
  assert.equal(state.items['WP:R-5'].bucket, REQUEST_BUCKETS.NEEDS_HUMAN_REWRITE);
  assert.equal(state.status, 'paused_rate_limit');
  assert.equal(calls.includes('stage3-WP:R-3'), false, 'Stage 2 REJECT must never reach Stage 3');
  assert.equal(summary.counts.verified_dismiss, 1);

  const applyRes = await applyAdapterActions({
    config,
    adapter,
    eligibleBuckets: [REQUEST_BUCKETS.DETERMINISTIC_DISMISS, REQUEST_BUCKETS.VERIFIED_DISMISS],
    log: () => {},
  });
  assert.equal(applyRes.applied, 2);
  assert.deepEqual(appliedKeys, ['WP:R-1', 'WP:R-2']);
  const reloaded = loadState(stateDir, adapter.name);
  assert.equal(reloaded.items['WP:R-4'].bucket, REQUEST_BUCKETS.PENDING_CROSS_VERIFY);
  assert.equal(reloaded.items['WP:R-5'].bucket, REQUEST_BUCKETS.NEEDS_HUMAN_REWRITE);

  fs.rmSync(stateDir, { recursive: true, force: true });
});

test('decision combiners: Stage 3 rejection and escalation never allow dismissal', () => {
  const s1 = { verdict: 'propose_dismiss', summary: 'stale' };
  assert.equal(
    resolvePostStage3(s1, { ok: true, value: { verdict: 'REJECT_KEEP', rationale: 'still active' } }).bucket,
    REQUEST_BUCKETS.KEEP_NEEDS_HUMAN
  );
  assert.equal(
    resolvePostStage3(s1, { ok: true, value: { verdict: 'REWRITE_FOR_HUMAN', rationale: 'needs context', rewrite_notes: 'add link' } }).bucket,
    REQUEST_BUCKETS.NEEDS_HUMAN_REWRITE
  );
  assert.equal(
    resolvePostStage3(s1, { ok: false, rateLimited: false, error: 'crash' }).bucket,
    REQUEST_BUCKETS.ESCALATED
  );
  assert.equal(resolvePostStage1({ ok: false, error: 'timeout' }).bucket, REQUEST_BUCKETS.KEEP_NEEDS_HUMAN);
  assert.equal(resolvePostStage2(s1, { ok: false, error: 'timeout' }).bucket, REQUEST_BUCKETS.ESCALATED);
});
