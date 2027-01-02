import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import {
  PR_FLEET_BUCKETS,
  assertSafeWaypointServerUrl,
  buildFleetSummaryJson,
  buildStackingAndOverlapGraph,
  classifyChecks,
  classifyOpenFindings,
  collectRepoGitPlumbing,
  computeTriagePriority,
  createPrFleetAdapter,
  evaluateManualMergeEligibility,
  evaluatePrStage0,
  extractExternalMergesAfter,
  extractMergesAfter,
  formatPrFleetReport,
  hasOwnPrFailure,
  resolvePrPostStage1,
  resolvePrPostStage2,
  resolvePrPostStage3,
  validatePrFleetGrounding,
  validatePrStage1Grounding,
  validatePrStage1Output,
  validatePrStage2Output,
  validatePrStage3Grounding,
  validatePrStage3Output,
} from './adapters/pr-fleet.mjs';
import * as prFleetAdapter from './adapters/pr-fleet.mjs';
import { parseArgs, resetStateDirForFreshRun } from './cli.mjs';
import { buildConfig, defaultStateDirForAdapter } from './lib/config.mjs';
import { runVerifyLoop } from './lib/orchestrator.mjs';
import {
  WORKSPACE_ACCESS,
  buildSandboxInvocation,
  cleanupSandboxHome,
  isDockerAvailable,
  selectDockerImage,
} from './lib/sandbox.mjs';
import { acquireStateLock } from './lib/state.mjs';
import { buildPrFleetCliArgs, resolveSpawnExit } from './pr-fleet.mjs';

function makeTmpDir(prefix = 'pr-fleet-test-') {
  return fs.mkdtempSync(path.join(os.tmpdir(), prefix));
}

function makeCleanEligibleEvidence(overrides = {}) {
  const base = {
    pr: {
      id: 1001,
      repo: 'Robin/waypoint',
      number: 868,
      key: 'Robin/waypoint#868',
      title: 'Clean unblocker PR',
      url: 'https://git.example.net/Robin/waypoint/pulls/868',
      state: 'open',
      armed: true,
      ciUrgent: false,
      baseRef: 'main',
      headRef: 'feat/unblocker',
      headSha: '72e1f67000000000000000000000000000000000',
      changesRequested: 0,
      mergeable: true,
      issues: [{ key: 'WP-2669', status: 'In Review', title: 'Determinism hill climb' }],
    },
    checks: {
      ciTier: 'full_green',
      passedCount: 14,
      failedCount: 0,
      pendingCount: 0,
      skippedCount: 0,
      failedChecks: [],
      pendingChecks: [],
      skippedChecks: [],
      passedChecks: ['ci / backend', 'ci / lint', 'ci / e2e'],
    },
    openItems: {
      todoCommentsCount: 0,
      todoComments: [],
      todoFindingsCount: 0,
      todoFindings: [],
      currentHeadOpenFindingsCount: 0,
      currentHeadOpenFindings: [],
      stalePreHeadOpenFindingsCount: 0,
      stalePreHeadOpenFindings: [],
      blockingOpenFindingsCount: 0,
    },
    todo: { conflict: false, failedChecksCount: 0, commentsCount: 0, findingsCount: 0 },
    readiness: { ready: true, reasons: [], notes: [] },
    reviewGate: { enabled: false, state: '', open: 0, note: '' },
    babysit: { active: true, state: 'watching', wait: '', round: 1, maxRounds: 25 },
    churn: { holdActive: false, tripped: false, totalFindings: 0, reasons: [] },
    stack: {
      defaultBranch: 'main',
      baseRef: 'main',
      baseIsDefault: true,
      baseParent: null,
      mergesAfterParents: [],
      gitAncestryParents: [],
      allParents: [],
      blocksPRs: [],
      stackDepth: 0,
      isStacked: false,
    },
    git: {
      available: true,
      refAvailable: true,
      refMatchesHeadSha: true,
      resolvedSha: '72e1f67000000000000000000000000000000000',
      originDefaultSha: '9d9bf71130000000000000000000000000000000',
      aheadDefault: 2,
      behindDefault: 0,
      mergeDefault: { status: 'up_to_date', conflictFiles: [] },
      mergeBase: { status: 'unknown', conflictFiles: [] },
      changedFiles: ['internal/core/jev.go'],
      emptyDiffVsDefault: false,
    },
    mergeLine: {
      position: 1,
      totalInLine: 9,
      isFrontOfLine: true,
      waitingBehind: 8,
      lineStalled: true,
    },
    siblingOverlaps: [],
    serverOverlaps: [],
    readOnlyRepos: [],
  };
  return {
    ...base,
    ...overrides,
    pr: { ...base.pr, ...(overrides.pr || {}) },
    checks: { ...base.checks, ...(overrides.checks || {}) },
    openItems: { ...base.openItems, ...(overrides.openItems || {}) },
    todo: { ...base.todo, ...(overrides.todo || {}) },
    readiness: { ...base.readiness, ...(overrides.readiness || {}) },
    reviewGate: { ...base.reviewGate, ...(overrides.reviewGate || {}) },
    babysit: { ...base.babysit, ...(overrides.babysit || {}) },
    churn: { ...base.churn, ...(overrides.churn || {}) },
    stack: { ...base.stack, ...(overrides.stack || {}) },
    git: { ...base.git, ...(overrides.git || {}) },
    mergeLine: { ...base.mergeLine, ...(overrides.mergeLine || {}) },
  };
}

test('classifyChecks distinguishes full_green, draft_green (skipped e2e), pending, failed, and none', () => {
  const full = classifyChecks({
    state: 'open',
    ci: 'passed',
    shipping: {
      checks: [
        { name: 'ci / backend', state: 'success', description: 'Passed' },
        { name: 'ci / e2e', state: 'success', description: 'Passed' },
        // Push-to-main jobs like deploy/release are skipped on open PRs and must NOT downgrade full_green!
        { name: 'ci / deploy (pull_request)', state: 'success', description: 'Has been skipped' },
        { name: 'ci / release (pull_request)', state: 'success', description: 'Has been skipped' },
      ],
    },
  });
  assert.equal(full.ciTier, 'full_green');
  assert.equal(full.passedCount, 2);
  assert.equal(full.fullTierSkipped, false);

  const draft = classifyChecks({
    state: 'draft',
    ci: 'passed',
    shipping: {
      checks: [
        { name: 'ci / backend', state: 'success', description: 'Passed' },
        { name: 'ci / e2e', state: 'success', description: 'Has been skipped' },
      ],
    },
  });
  assert.equal(draft.ciTier, 'draft_green');
  assert.equal(draft.fullTierSkipped, true);
  assert.equal(draft.skippedCount, 1);

  const failed = classifyChecks(
    { state: 'open', ci: 'passed', shipping: { checks: [{ name: 'ci / lint', state: 'success' }] } },
    { checks: [{ name: 'ci / backend', state: 'failure', summary: 'test failed' }] }
  );
  assert.equal(failed.ciTier, 'failed');
  assert.equal(failed.failedCount, 1);

  const pending = classifyChecks({
    state: 'draft',
    ci: 'pending',
    shipping: {
      checks: [
        { name: 'ci / backend', state: 'pending', description: 'Has started running' },
        { name: 'ci / lint', state: 'success', description: 'Passed' },
      ],
    },
  });
  assert.equal(pending.ciTier, 'pending');
  assert.equal(pending.pendingCount, 1);

  const none = classifyChecks({ state: 'open', ci: '', shipping: { checks: [] } });
  assert.equal(none.ciTier, 'none');

  // 0 checks with cached summaryCi='passed' must fail closed to 'none' (never full_green).
  const zeroChecks = classifyChecks({ state: 'open', ci: 'passed', shipping: { checks: [] } });
  assert.equal(zeroChecks.ciTier, 'none');

  // Non-deploy/release skipped check on an open PR demotes to draft_green.
  const skippedTest = classifyChecks({
    state: 'open',
    ci: 'passed',
    shipping: {
      checks: [
        { name: 'ci / lint', state: 'success', description: 'Passed' },
        { name: 'test (pull_request)', state: 'success', description: 'Has been skipped' },
      ],
    },
  });
  assert.equal(skippedTest.ciTier, 'draft_green');
});

test('classifyOpenFindings separates current-head blocking findings from stale pre-head rows', () => {
  const res = classifyOpenFindings(
    {
      head_sha: 'b2b16615cb2ee037e3c8bbee8707c3a8c7891efb',
      shipping: {
        findings: [
          {
            id: 11345,
            state: 'open',
            severity: 'medium',
            head_sha: 'old0000111122223333444455556666777788889',
            path: 'internal/core/jev.go',
            line: 10,
            claim: 'Stale finding on previous push',
          },
          {
            id: 13221,
            state: 'open',
            severity: 'medium',
            head_sha: 'b2b16615cb2ee037e3c8bbee8707c3a8c7891efb',
            path: 'internal/core/leftover.go',
            line: 144,
            claim: 'Current-head medium finding',
          },
          {
            id: 13222,
            state: 'open',
            severity: 'low',
            head_sha: 'b2b16615cb2ee037e3c8bbee8707c3a8c7891efb',
            path: 'internal/core/leftover.go',
            line: 155,
            claim: 'Current-head low nit',
          },
        ],
      },
    },
    { comments: [], findings: [] }
  );
  assert.equal(res.stalePreHeadOpenFindingsCount, 1);
  assert.equal(res.currentHeadOpenFindingsCount, 2);
  assert.equal(res.blockingOpenFindingsCount, 1); // medium counts; stale & low do not
});

test('evaluateManualMergeEligibility enforces EVERY deterministic hard blocker fail-closed', () => {
  const clean = evaluateManualMergeEligibility(makeCleanEligibleEvidence());
  assert.equal(clean.eligible, true);
  assert.equal(clean.hardBlockers.length, 0);
  assert.ok(clean.impactScore >= 100);

  // Draft green is eligible ONLY with explicit draft-tier caution.
  const draftGreen = evaluateManualMergeEligibility(
    makeCleanEligibleEvidence({
      pr: { state: 'draft' },
      checks: { ciTier: 'draft_green', fullTierSkipped: true },
    })
  );
  assert.equal(draftGreen.eligible, true);
  assert.ok(draftGreen.cautions.some((c) => /Draft-tier CI only/i.test(c)));

  // Allowlisted overlap reconciliation hold stays eligible with explicit caution when merge-tree is clean.
  const overlapHold = evaluateManualMergeEligibility(
    makeCleanEligibleEvidence({
      readiness: { ready: false, reasons: ['waiting for PR overlap reconciliation with #869'] },
    })
  );
  assert.equal(overlapHold.eligible, true);
  assert.ok(overlapHold.cautions.some((c) => /overlap reconciliation/i.test(c)));

  // Historical cumulative changesRequested count does NOT falsely block if readiness has no active change request.
  const historicalCr = evaluateManualMergeEligibility(
    makeCleanEligibleEvidence({
      pr: { changesRequested: 2 },
      readiness: { ready: true, reasons: [] },
    })
  );
  assert.equal(historicalCr.eligible, true);

  const ineligibleCases = [
    ['stacked base', { stack: { baseIsDefault: false, baseRef: 'feat/parent', allParents: [860] } }],
    ['cross-repo merge_after', { stack: { externalParents: ['Robin/openllms#573'] } }],
    ['git conflict', { git: { mergeDefault: { status: 'conflict', conflictFiles: ['a.go'] } } }],
    ['no local git checkout', { git: { available: false, refAvailable: false, mergeDefault: { status: 'unknown', conflictFiles: [] } } }],
    ['empty diff already on main', { git: { emptyDiffVsDefault: true } }],
    ['failed CI', { checks: { ciTier: 'failed', failedChecks: [{ name: 'ci / lint' }] } }],
    ['pending CI', { checks: { ciTier: 'pending', pendingChecks: [{ name: 'ci / backend' }] } }],
    ['no CI checks', { checks: { ciTier: 'none' } }],
    ['open todo comment', { openItems: { todoCommentsCount: 1 } }],
    ['open blocking finding', { openItems: { blockingOpenFindingsCount: 1 } }],
    ['active change request in readiness', { readiness: { ready: false, reasons: ['Robin asked for changes'] } }],
    ['superseded_at set', { pr: { supersededAt: '2027-01-01T10:00:00Z', supersededBy: [999] } }],
    ['active churn hold', { churn: { holdActive: true } }],
    ['failing review gate', { reviewGate: { enabled: true, state: 'failure', open: 2 } }],
    ['pending review gate', { reviewGate: { enabled: true, state: 'pending', open: 0 } }],
    ['stale-SHA review gate', { reviewGate: { enabled: true, state: 'success', sha: '0000000111111111111111111111111111111111', open: 0 } }],
    ['incomplete fetch (/todo failed)', { fetchErrors: { todo: 'HTTP 500' } }],
    ['readiness audit blocker', { readiness: { ready: false, reasons: ['audit #7585 has 1 critical or high finding still to do (7585.1)'] } }],
    ['readiness unverified-fix audit hold', { readiness: { ready: false, reasons: ['audit #7 has 2 findings marked fixed by an agent without a verifying follow-up audit'] } }],
    ['readiness running babysit', { readiness: { ready: false, reasons: ['a babysitting round is still working on it'] } }],
    ['readiness required check missing', { readiness: { ready: false, reasons: ['required check e2e has not reported on 72e1f67'] } }],
    ['active non-allowlisted hold', { holds: [{ from: '2027-01-01T10:00:00Z', what: 'waiting for audit #7601 to finish' }] }],
    ['stale local git ref', { git: { available: true, refAvailable: true, refMatchesHeadSha: false } }],
  ];

  for (const [label, patch] of ineligibleCases) {
    const res = evaluateManualMergeEligibility(makeCleanEligibleEvidence(patch));
    assert.equal(res.eligible, false, `Expected ineligible for ${label}, got eligible=true`);
    assert.ok(res.hardBlockers.length >= 1, `Expected hardBlockers for ${label}`);
  }
});

test('extractMergesAfter ignores already-merged/cross-repo entries; extractExternalMergesAfter captures cross-repo waits', () => {
  const ma = [
    { repo: 'Robin/waypoint', number: 938, state: 'merged' },
    { repo: 'Robin/waypoint', number: 913, state: 'closed' },
    { repo: 'Robin/waypoint', number: 953, state: 'draft', stacked: true },
    { repo: 'Robin/waypoint', number: 950, state: 'open', set: true },
    { repo: 'Robin/openllms', number: 573, state: 'open', set: true },
  ];
  const parents = extractMergesAfter(
    'merges after #953, which it is stacked on',
    ['merges after #953', 'merges after Robin/openllms#573, which is still open'],
    [],
    ma,
    { repo: 'Robin/waypoint' }
  );
  assert.deepEqual(parents, [950, 953]);

  const ext = extractExternalMergesAfter(
    '',
    ['merges after Robin/openllms#573, which is still open', 'merges after a pull request in another project, which is still open'],
    ma,
    { repo: 'Robin/waypoint' }
  );
  assert.deepEqual(ext, ['Robin/openllms#573', 'a pull request in another project']);
});

test('collectRepoGitPlumbing computes exact ahead/behind, merge-tree conflicts, empty diff, ancestry, and pairwise sibling conflicts on a real git repo', () => {
  const tmp = makeTmpDir('pr-fleet-git-');
  const bareDir = path.join(tmp, 'origin.git');
  const workDir = path.join(tmp, 'work');
  const git = (cwd, args) =>
    execFileSync('git', ['-C', cwd, ...args], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
      env: {
        ...process.env,
        GIT_AUTHOR_NAME: 'Test',
        GIT_AUTHOR_EMAIL: 'test@example.com',
        GIT_COMMITTER_NAME: 'Test',
        GIT_COMMITTER_EMAIL: 'test@example.com',
      },
    }).trim();

  try {
    fs.mkdirSync(bareDir);
    git(bareDir, ['init', '--bare', '-b', 'main']);
    fs.mkdirSync(workDir);
    git(workDir, ['init', '-b', 'main']);
    git(workDir, ['remote', 'add', 'origin', bareDir]);
    fs.writeFileSync(path.join(workDir, 'shared.txt'), 'line1\nline2\nline3\n');
    fs.writeFileSync(path.join(workDir, 'other.txt'), 'alpha\n');
    git(workDir, ['add', '.']);
    git(workDir, ['commit', '-m', 'init']);
    git(workDir, ['push', '-u', 'origin', 'main']);

    // PR #10: clean feature branch (parent)
    git(workDir, ['checkout', '-b', 'feat/parent']);
    fs.writeFileSync(path.join(workDir, 'parent.txt'), 'parent change\n');
    git(workDir, ['add', 'parent.txt']);
    git(workDir, ['commit', '-m', 'parent commit']);
    const sha10 = git(workDir, ['rev-parse', 'HEAD']);
    git(workDir, ['push', 'origin', 'feat/parent']);

    // PR #11: stacked child on top of feat/parent
    git(workDir, ['checkout', '-b', 'feat/child']);
    fs.writeFileSync(path.join(workDir, 'child.txt'), 'child change\n');
    git(workDir, ['add', 'child.txt']);
    git(workDir, ['commit', '-m', 'child commit']);
    const sha11 = git(workDir, ['rev-parse', 'HEAD']);
    git(workDir, ['push', 'origin', 'feat/child']);

    // PR #12: modifies shared.txt line1 -> A (sibling overlap A)
    git(workDir, ['checkout', 'main']);
    git(workDir, ['checkout', '-b', 'feat/conflict-a']);
    fs.writeFileSync(path.join(workDir, 'shared.txt'), 'CHANGED_BY_A\nline2\nline3\n');
    git(workDir, ['add', 'shared.txt']);
    git(workDir, ['commit', '-m', 'change shared A']);
    const sha12 = git(workDir, ['rev-parse', 'HEAD']);
    git(workDir, ['push', 'origin', 'feat/conflict-a']);

    // PR #13: modifies shared.txt line1 -> B (conflicts with PR #12!)
    git(workDir, ['checkout', 'main']);
    git(workDir, ['checkout', '-b', 'feat/conflict-b']);
    fs.writeFileSync(path.join(workDir, 'shared.txt'), 'CHANGED_BY_B\nline2\nline3\n');
    git(workDir, ['add', 'shared.txt']);
    git(workDir, ['commit', '-m', 'change shared B']);
    const sha13 = git(workDir, ['rev-parse', 'HEAD']);
    git(workDir, ['push', 'origin', 'feat/conflict-b']);

    // PR #14: branch whose commit is already on main (0 diff)
    git(workDir, ['checkout', 'main']);
    git(workDir, ['checkout', '-b', 'feat/already-landed']);
    const sha14 = git(workDir, ['rev-parse', 'HEAD']);
    git(workDir, ['push', 'origin', 'feat/already-landed']);

    // Advance main on shared.txt so PR #12 and #13 conflict with main too!
    git(workDir, ['checkout', 'main']);
    fs.writeFileSync(path.join(workDir, 'shared.txt'), 'CHANGED_ON_MAIN\nline2\nline3\n');
    git(workDir, ['add', 'shared.txt']);
    git(workDir, ['commit', '-m', 'main diverges on shared.txt']);
    git(workDir, ['push', 'origin', 'main']);

    const pulls = [
      { repo: 'Robin/test', number: 10, base_ref: 'main', head_ref: 'feat/parent', head_sha: sha10 },
      { repo: 'Robin/test', number: 11, base_ref: 'feat/parent', head_ref: 'feat/child', head_sha: sha11 },
      { repo: 'Robin/test', number: 12, base_ref: 'main', head_ref: 'feat/conflict-a', head_sha: sha12 },
      { repo: 'Robin/test', number: 13, base_ref: 'main', head_ref: 'feat/conflict-b', head_sha: sha13 },
      { repo: 'Robin/test', number: 14, base_ref: 'main', head_ref: 'feat/already-landed', head_sha: sha14 },
    ];

    const plumbing = collectRepoGitPlumbing(workDir, pulls, { noFetch: false });
    assert.equal(plumbing.available, true);
    assert.equal(plumbing.gitFetched, true);
    assert.equal(plumbing.defaultBranch, 'main');

    assert.equal(plumbing.byPrNumber[10].mergeDefault.status, 'clean');
    assert.equal(plumbing.byPrNumber[10].aheadDefault, 1);
    assert.equal(plumbing.byPrNumber[10].behindDefault, 1);

    assert.equal(plumbing.byPrNumber[11].mergeBase.status, 'up_to_date');
    assert.deepEqual(plumbing.byPrNumber[11].gitAncestryParents, [10]);

    assert.equal(plumbing.byPrNumber[12].mergeDefault.status, 'conflict');
    assert.ok(plumbing.byPrNumber[12].mergeDefault.conflictFiles.includes('shared.txt'));

    assert.equal(plumbing.byPrNumber[14].emptyDiffVsDefault, true);
    assert.equal(plumbing.byPrNumber[14].aheadDefault, 0);

    const pair1213 = plumbing.pairwiseOverlaps.find((p) => p.low === 12 && p.high === 13);
    assert.ok(pair1213, 'expected pairwise overlap between #12 and #13');
    assert.equal(pair1213.mergeStatus, 'conflict');
    assert.ok(pair1213.conflictFiles.includes('shared.txt'));

    const { stackByKey, overlapClustersByRepo } = buildStackingAndOverlapGraph(
      pulls,
      { 'robin/test': plumbing },
      new Map(),
      new Map()
    );
    assert.deepEqual(stackByKey['Robin/test#10'].blocksPRs, [11]);
    assert.equal(stackByKey['Robin/test#11'].baseParent, 10);
    assert.equal(stackByKey['Robin/test#11'].stackDepth, 1);
    assert.equal(overlapClustersByRepo['Robin/test'].length, 1);
    assert.deepEqual(overlapClustersByRepo['Robin/test'][0].prs, [12, 13]);
    assert.equal(overlapClustersByRepo['Robin/test'][0].conflictPairCount, 1);
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('evaluatePrStage0 short-circuits empty-diff already-on-main, clean stacked child, and healthy moving; respects --deep', () => {
  const alreadyLanded = evaluatePrStage0(
    makeCleanEligibleEvidence({
      git: { emptyDiffVsDefault: true, refMatchesHeadSha: true },
    })
  );
  assert.equal(alreadyLanded.shortCircuit, true);
  assert.equal(alreadyLanded.ruleId, 'rule1_already_on_main');
  assert.equal(alreadyLanded.bucket, PR_FLEET_BUCKETS.OVERLAP_SUPERSEDED);
  // --deep bypasses ALL short-circuits including Rule 1!
  assert.equal(
    evaluatePrStage0(
      makeCleanEligibleEvidence({ git: { emptyDiffVsDefault: true, refMatchesHeadSha: true } }),
      { deep: true }
    ).shortCircuit,
    false
  );

  const stackedEv = makeCleanEligibleEvidence({
    pr: { state: 'draft', baseRef: 'feat/parent', ciUrgent: false },
    checks: { ciTier: 'draft_green', failedCount: 0, pendingCount: 0 },
    stack: { baseIsDefault: false, baseRef: 'feat/parent', baseParent: 868, allParents: [868], isStacked: true },
    mergeLine: { isFrontOfLine: false, wait: 'merges after #868, which it is stacked on' },
    readiness: { ready: false, reasons: ['merges after #868, which it is stacked on'] },
  });
  const stackedRes = evaluatePrStage0(stackedEv);
  assert.equal(stackedRes.shortCircuit, true);
  assert.equal(stackedRes.bucket, PR_FLEET_BUCKETS.STACKED_WAITING_PARENT);
  assert.equal(evaluatePrStage0(stackedEv, { deep: true }).shortCircuit, false);

  // Rule 2 MUST NOT short-circuit when stacked child has its own conflict or review gate failure!
  const brokenStacked = evaluatePrStage0({
    ...stackedEv,
    todo: { ...stackedEv.todo, conflict: true },
  });
  assert.equal(brokenStacked.shortCircuit, false);
  assert.equal(hasOwnPrFailure({ ...stackedEv, reviewGate: { enabled: true, state: 'failure', open: 1 } }), true);

  // Rule 3 MUST NOT short-circuit to healthy_moving when open comments or blocking findings exist!
  const pendingBroken = evaluatePrStage0(
    makeCleanEligibleEvidence({
      checks: { ciTier: 'pending', pendingCount: 2, failedCount: 0 },
      mergeLine: { isFrontOfLine: false, waitAgeHours: 0.2 },
      openItems: { todoCommentsCount: 4, blockingOpenFindingsCount: 2 },
    })
  );
  assert.equal(pendingBroken.shortCircuit, false);

  // Eligible manual merge candidate MUST NEVER short-circuit at Stage 0!
  const eligibleManual = evaluatePrStage0(makeCleanEligibleEvidence());
  assert.equal(eligibleManual.shortCircuit, false);
});

test('validatePrFleetGrounding rejects fabricated PR numbers, fake paths, and traversal; accepts real evidence sources', () => {
  const tmpRepo = makeTmpDir('pr-fleet-ro-');
  try {
    fs.mkdirSync(path.join(tmpRepo, 'internal'), { recursive: true });
    fs.writeFileSync(path.join(tmpRepo, 'internal', 'real.go'), 'package internal\n');
    const stage0 = makeCleanEligibleEvidence({
      readOnlyRepos: [tmpRepo],
      readiness: { ready: false, reasons: ['waiting for audit #7601 to finish'] },
    });

    const ok = validatePrFleetGrounding(
      [
        { source: 'evidence.json', detail: 'Stage 0 confirms 0 open comments and clean merge-tree' },
        { source: '#868', detail: 'PR #868 is front of merge line blocking 8 armed PRs' },
        { source: 'audit #7601', detail: 'Audit #7601 is cited in readiness.reasons' },
        { source: 'WP-2669', detail: 'Linked issue WP-2669 is In Review' },
        { source: 'internal/real.go:L1-L2', detail: 'Verified file exists in mounted ro repo' },
        { source: '72e1f67', detail: 'Verified current head SHA matches git ref' },
      ],
      stage0
    );
    assert.equal(ok.ok, true);

    const badAudit = validatePrFleetGrounding(
      [{ source: 'audit #999999', detail: 'Fabricated audit number must be rejected' }],
      stage0
    );
    assert.equal(badAudit.ok, false);

    const badSubsystemRef = validatePrFleetGrounding(
      [{ source: 'ci_doctor: PR #99999 already merged', detail: 'Fabricated PR inside subsystem source' }],
      stage0
    );
    assert.equal(badSubsystemRef.ok, false);

    const badPr = validatePrFleetGrounding(
      [{ source: '#99999', detail: 'Invented PR number not present in evidence' }],
      stage0
    );
    assert.equal(badPr.ok, false);

    const badPath = validatePrFleetGrounding(
      [{ source: '../../etc/passwd', detail: 'Traversal path must be rejected' }],
      stage0
    );
    assert.equal(badPath.ok, false);
  } finally {
    fs.rmSync(tmpRepo, { recursive: true, force: true });
  }
});

test('validatePrStage1Output rejects ci_tier hallucination, missing draft_green caveat, and downgrades low-confidence manual_merge_candidate', () => {
  const draftStage0 = makeCleanEligibleEvidence({
    pr: { state: 'draft' },
    checks: { ciTier: 'draft_green', fullTierSkipped: true },
  });
  draftStage0.manualMergeEligibility = evaluateManualMergeEligibility(draftStage0);

  // Overstating draft_green as full_green MUST be rejected!
  const overstated = validatePrStage1Output(
    {
      final: true,
      verdict: 'manual_merge_candidate',
      confidence: 'high',
      ci_tier: 'full_green',
      root_cause: 'PR is clean and only waiting on overlap hold',
      unblock_impact: 'Unblocks front of merge line and 8 armed PRs',
      nudge_kind: 'none',
      recommended_action: 'Manually merge PR #868',
      risks_and_caveats: ['Draft-tier CI only'],
      summary: 'PR #868 is clean on main with zero open comments and unblocks 8 armed PRs.',
      evidence: [{ source: 'evidence.json', detail: 'Zero open comments and clean merge-tree' }],
    },
    draftStage0
  );
  assert.equal(overstated.ok, false);
  assert.match(overstated.error, /ci_tier mismatch/i);

  // Omitting draft_green caveat MUST be rejected!
  const noCaveat = validatePrStage1Output(
    {
      final: true,
      verdict: 'manual_merge_candidate',
      confidence: 'high',
      ci_tier: 'draft_green',
      root_cause: 'PR is clean and only waiting on overlap hold',
      unblock_impact: 'Unblocks front of merge line and 8 armed PRs',
      nudge_kind: 'none',
      recommended_action: 'Manually merge PR #868',
      risks_and_caveats: [],
      summary: 'PR #868 is clean on main with zero open comments and unblocks 8 armed PRs.',
      evidence: [{ source: 'evidence.json', detail: 'Zero open comments and clean merge-tree' }],
    },
    draftStage0
  );
  assert.equal(noCaveat.ok, false);
  assert.match(noCaveat.error, /draft_green/i);

  // Low confidence manual_merge_candidate auto-downgrades to unsure_escalate!
  const lowConf = validatePrStage1Output(
    {
      final: true,
      verdict: 'manual_merge_candidate',
      confidence: 'low',
      ci_tier: 'draft_green',
      root_cause: 'PR looks clean but review status is slightly uncertain',
      unblock_impact: 'Unblocks front of merge line',
      nudge_kind: 'none',
      recommended_action: 'Manually merge PR #868',
      acknowledged_cautions: ['draft_ci'],
      risks_and_caveats: ['Draft-tier CI only; e2e has not run yet'],
      summary: 'PR #868 appears clean on main with draft-tier CI passing and zero open comments.',
      evidence: [{ source: 'evidence.json', detail: 'Zero open comments and draft-tier CI green' }],
    },
    draftStage0
  );
  assert.equal(lowConf.ok, true);
  assert.equal(lowConf.value.verdict, 'unsure_escalate');
  assert.equal(lowConf.value.downgraded_from_low_confidence, true);
});

test('Stage 1/2/3 resolvers refuse hard-gate overrides, enforce adversarial & cross-family gates, and defer cleanly on free-tier rate limits', () => {
  // 1. LLM claiming manual_merge_candidate on an INELIGIBLE PR is rejected fail-closed!
  const ineligibleStage0 = makeCleanEligibleEvidence({
    openItems: { todoCommentsCount: 3 },
  });
  ineligibleStage0.manualMergeEligibility = evaluateManualMergeEligibility(ineligibleStage0);
  const s1OverrideAttempt = resolvePrPostStage1(
    { key: 'Robin/waypoint#868', stage0: ineligibleStage0 },
    {
      ok: true,
      value: {
        verdict: 'manual_merge_candidate',
        summary: 'Looks ready to merge manually.',
      },
    }
  );
  assert.equal(s1OverrideAttempt.done, true);
  assert.equal(s1OverrideAttempt.bucket, PR_FLEET_BUCKETS.ESCALATED);
  assert.equal(s1OverrideAttempt.meta.hardGateRejected, true);

  // 1b. Missing manualMergeEligibility MUST fail closed across Stage 1, Stage 2, and Stage 3!
  const missingEligS1 = resolvePrPostStage1(
    { key: 'Robin/waypoint#868', stage0: {} },
    { ok: true, value: { verdict: 'manual_merge_candidate', summary: 'Looks ready.' } }
  );
  assert.equal(missingEligS1.bucket, PR_FLEET_BUCKETS.ESCALATED);
  const missingEligS3 = resolvePrPostStage3(
    { key: 'Robin/waypoint#868', stage0: {}, meta: { effectiveVerdict: 'manual_merge_candidate' } },
    { ok: true, value: { verdict: 'APPROVE_VERDICT', ci_tier_confirmed: 'full_green', rationale: 'Approved.' } }
  );
  assert.equal(missingEligS3.bucket, PR_FLEET_BUCKETS.ESCALATED);

  // 1c. Stage 1 claiming healthy_moving on a failing PR or stacked_waiting_parent with no parents MUST escalate!
  const badHealthy = resolvePrPostStage1(
    { key: 'Robin/waypoint#868', stage0: makeCleanEligibleEvidence({ checks: { ciTier: 'failed' } }) },
    { ok: true, value: { verdict: 'healthy_moving', summary: 'Everything looks fine.' } }
  );
  assert.equal(badHealthy.bucket, PR_FLEET_BUCKETS.ESCALATED);
  const badStacked = resolvePrPostStage1(
    { key: 'Robin/waypoint#868', stage0: makeCleanEligibleEvidence() },
    { ok: true, value: { verdict: 'stacked_waiting_parent', summary: 'Waiting on parent.' } }
  );
  assert.equal(badStacked.bucket, PR_FLEET_BUCKETS.ESCALATED);

  // 2. Stage 2 APPROVE advances to pending_cross_verify (NEVER directly to verified_manual_merge!)
  const eligibleStage0 = makeCleanEligibleEvidence();
  eligibleStage0.manualMergeEligibility = evaluateManualMergeEligibility(eligibleStage0);
  const rec = {
    key: 'Robin/waypoint#868',
    stage0: eligibleStage0,
    stages: {
      stage1: {
        ok: true,
        value: {
          verdict: 'manual_merge_candidate',
          recommended_action: 'Merge #868 manually to unblock 8 armed PRs',
          suggested_command: 'wp pr merge 868 --repo Robin/waypoint',
        },
      },
    },
    meta: {},
  };
  const s2Ok = resolvePrPostStage2(rec, {
    ok: true,
    value: { verdict: 'APPROVE', critique: 'Verified all hard gates and citations cleanly.' },
  });
  assert.equal(s2Ok.done, false);
  assert.equal(s2Ok.bucket, PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY);

  // 3. Stage 3 rate limit defers cleanly in pending_cross_verify without spending paid quota
  const s3Rate = resolvePrPostStage3(
    { ...rec, meta: { effectiveVerdict: 'manual_merge_candidate' } },
    { ok: false, rateLimited: true, error: 'Free usage limit reached' }
  );
  assert.equal(s3Rate.bucket, PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY);
  assert.equal(s3Rate.pauseModelRoleOnRateLimit, true);

  // 4. Stage 3 APPROVE_VERDICT promotes to verified_manual_merge
  const s3Approve = resolvePrPostStage3(
    { ...rec, meta: { effectiveVerdict: 'manual_merge_candidate', caveats: [] } },
    {
      ok: true,
      value: {
        verdict: 'APPROVE_VERDICT',
        ci_tier_confirmed: 'full_green',
        rationale: 'Independently verified clean merge-tree, full-tier CI green, 0 open comments.',
        caveats: [],
      },
    }
  );
  assert.equal(s3Approve.bucket, PR_FLEET_BUCKETS.VERIFIED_MANUAL_MERGE);
  assert.equal(s3Approve.meta.verifiedByCrossFamily, true);

  // 5. Stage 3 DOWNGRADE_TO_NUDGE moves to nudge_verified
  const s3Downgrade = resolvePrPostStage3(
    { ...rec, meta: { effectiveVerdict: 'manual_merge_candidate' } },
    {
      ok: true,
      value: {
        verdict: 'DOWNGRADE_TO_NUDGE',
        ci_tier_confirmed: 'full_green',
        rationale: 'Better to undraft and let full CI run instead of manual merge.',
        final_action: 'Mark PR ready for full CI',
      },
    }
  );
  assert.equal(s3Downgrade.bucket, PR_FLEET_BUCKETS.NUDGE_VERIFIED);

  // 6. Stage 2/3 validators enforce hard_gates_verified and ci_tier_confirmed
  const badS2 = validatePrStage2Output(
    {
      final: true,
      verdict: 'APPROVE',
      confidence: 'high',
      critique: 'Verified citations cleanly against evidence.json.',
      evidence: [{ source: 'evidence.json', detail: 'Zero open comments verified' }],
    },
    eligibleStage0
  );
  assert.equal(badS2.ok, false);
  assert.match(badS2.error, /hard_gates_verified/i);

  const badS3 = validatePrStage3Output(
    {
      final: true,
      verdict: 'APPROVE_VERDICT',
      confidence: 'high',
      ci_tier_confirmed: 'draft_green',
      rationale: 'Confirmed clean merge and checks.',
      evidence: [{ source: 'evidence.json', detail: 'Zero open comments verified' }],
    },
    eligibleStage0
  );
  assert.equal(badS3.ok, false);
  assert.match(badS3.error, /ci_tier_confirmed mismatch/i);
});

test('CLI parseArgs, scoped stateDir, resetStateDirForFreshRun, and pr-fleet.mjs wrapper work cleanly', () => {
  const parsed = parseArgs([
    '--adapter',
    'pr-fleet',
    '--run',
    '--repo',
    'Robin/waypoint,Robin/openllms',
    '--limit',
    '5',
    '--no-fetch',
    '--deep',
    '--fresh',
    '--detach',
  ]);
  assert.equal(parsed.adapter, 'pr-fleet');
  assert.equal(parsed.mode, 'run');
  assert.deepEqual(parsed.repos, ['Robin/waypoint', 'Robin/openllms']);
  assert.equal(parsed.limit, 5);
  assert.equal(parsed.noFetch, true);
  assert.equal(parsed.deep, true);
  assert.equal(parsed.fresh, true);
  assert.equal(parsed.detach, true);

  const dirRepo = defaultStateDirForAdapter('/tmp/home', 'pr-fleet', { repos: ['Robin/waypoint'] });
  const dirRepoLower = defaultStateDirForAdapter('/tmp/home', 'pr-fleet', { repos: ['robin/waypoint'] });
  const dirAll = defaultStateDirForAdapter('/tmp/home', 'pr-fleet', { allRepos: true });
  assert.equal(dirRepo, dirRepoLower, 'case variants must share one stateDir');
  assert.notEqual(dirRepo, dirAll);
  assert.match(dirRepo, /pr-fleet[\\/]repo_robin_waypoint_[0-9a-f]{8}$/);
  assert.ok(dirAll.endsWith(path.join('pr-fleet', 'all')));

  const dirComboA = defaultStateDirForAdapter('/tmp/home', 'pr-fleet', { repos: ['grp/proj', 'x__y/z'] });
  const dirComboB = defaultStateDirForAdapter('/tmp/home', 'pr-fleet', { repos: ['grp/proj__x', 'y/z'] });
  assert.notEqual(dirComboA, dirComboB, 'distinct multi-repo scopes must never collide');

  const wrappedDefault = buildPrFleetCliArgs([], { detectRepo: () => 'Robin/waypoint' });
  assert.deepEqual(wrappedDefault, ['--adapter', 'pr-fleet', '--stage0-only', '--repo', 'Robin/waypoint']);

  const wrappedStateDir = buildPrFleetCliArgs(['--status', '--state-dir', '/tmp/custom'], {
    detectRepo: () => 'Robin/waypoint',
  });
  assert.deepEqual(wrappedStateDir, ['--adapter', 'pr-fleet', '--status', '--state-dir', '/tmp/custom']);

  const wrappedAll = buildPrFleetCliArgs(['--run', '--all', '--limit', '4'], { detectRepo: () => 'Robin/waypoint' });
  assert.deepEqual(wrappedAll, ['--adapter', 'pr-fleet', '--run', '--all', '--limit', '4']);

  const tmpState = makeTmpDir('pr-fleet-fresh-');
  try {
    fs.writeFileSync(path.join(tmpState, 'state.json'), '{}');
    fs.writeFileSync(path.join(tmpState, 'REPORT.md'), '# stale');
    fs.writeFileSync(path.join(tmpState, 'fleet-snapshot.json'), '{}');
    fs.writeFileSync(path.join(tmpState, 'apply-actions.sh'), '#!/bin/sh\necho stale\n');
    fs.writeFileSync(path.join(tmpState, 'worker.log'), 'stale log\n');
    fs.writeFileSync(path.join(tmpState, 'worker.pid'), '99999\n');
    fs.mkdirSync(path.join(tmpState, 'items', 'a'), { recursive: true });
    fs.writeFileSync(path.join(tmpState, 'items', 'a', 'evidence.json'), '{}');
    // Must refuse to wipe while another worker holds the state lock!
    const unlock = acquireStateLock(tmpState);
    assert.throws(() => resetStateDirForFreshRun(tmpState), /lock/i);
    unlock();
    resetStateDirForFreshRun(tmpState);
    assert.equal(fs.existsSync(path.join(tmpState, 'state.json')), false);
    assert.equal(fs.existsSync(path.join(tmpState, 'REPORT.md')), false);
    assert.equal(fs.existsSync(path.join(tmpState, 'fleet-snapshot.json')), false);
    assert.equal(fs.existsSync(path.join(tmpState, 'apply-actions.sh')), false);
    assert.equal(fs.existsSync(path.join(tmpState, 'worker.log')), false);
    assert.equal(fs.existsSync(path.join(tmpState, 'worker.pid')), false);
    assert.equal(fs.existsSync(path.join(tmpState, 'items')), false);
  } finally {
    fs.rmSync(tmpState, { recursive: true, force: true });
  }
});

test('end-to-end runVerifyLoop with pr-fleet adapter produces fleet-snapshot.json, fleet-summary.json, and grounded REPORT.md', async () => {
  const tmp = makeTmpDir('pr-fleet-e2e-');
  const stateDir = path.join(tmp, 'state');
  const bareDir = path.join(tmp, 'origin.git');
  const projectsDir = path.join(tmp, 'projects');
  const repoDir = path.join(projectsDir, 'Robin', 'waypoint');
  const git = (cwd, args) =>
    execFileSync('git', ['-C', cwd, ...args], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
      env: {
        ...process.env,
        GIT_AUTHOR_NAME: 'Test',
        GIT_AUTHOR_EMAIL: 'test@example.com',
        GIT_COMMITTER_NAME: 'Test',
        GIT_COMMITTER_EMAIL: 'test@example.com',
      },
    }).trim();

  fs.mkdirSync(bareDir, { recursive: true });
  git(bareDir, ['init', '--bare', '-b', 'main']);
  fs.mkdirSync(repoDir, { recursive: true });
  git(repoDir, ['init', '-b', 'main']);
  git(repoDir, ['remote', 'add', 'origin', bareDir]);
  fs.writeFileSync(path.join(repoDir, 'README.md'), 'init\n');
  git(repoDir, ['add', '.']);
  git(repoDir, ['commit', '-m', 'init']);
  git(repoDir, ['push', '-u', 'origin', 'main']);
  git(repoDir, ['symbolic-ref', 'refs/remotes/origin/HEAD', 'refs/remotes/origin/main']);
  git(repoDir, ['checkout', '-b', 'feat/unblock']);
  fs.writeFileSync(path.join(repoDir, 'fix.txt'), 'unblock\n');
  git(repoDir, ['add', 'fix.txt']);
  git(repoDir, ['commit', '-m', 'unblock']);
  const sha868 = git(repoDir, ['rev-parse', 'HEAD']);
  git(repoDir, ['push', 'origin', 'feat/unblock']);
  git(repoDir, ['checkout', '-b', 'feat/child']);
  fs.writeFileSync(path.join(repoDir, 'child.txt'), 'child\n');
  git(repoDir, ['add', 'child.txt']);
  git(repoDir, ['commit', '-m', 'child']);
  const sha869 = git(repoDir, ['rev-parse', 'HEAD']);
  git(repoDir, ['push', 'origin', 'feat/child']);
  git(repoDir, ['remote', 'set-url', 'origin', 'git@git.example.net:Robin/waypoint.git']);

  const mockFetch = async (url) => {
    const u = new URL(url);
    const respond = (body) => ({
      ok: true,
      status: 200,
      json: async () => body,
      text: async () => JSON.stringify(body),
    });

    if (u.pathname === '/api/v1/pulls') {
      return respond({
        pulls: [
          {
            id: 2943,
            repo: 'Robin/waypoint',
            number: 868,
            title: 'Unblock merge line determinism fix',
            url: 'https://git.example.net/Robin/waypoint/pulls/868',
            state: 'open',
            armed: true,
            urgent: true,
            ci: 'passed',
            base_ref: 'main',
            head_ref: 'feat/unblock',
            head_sha: sha868,
            opened_at: '2026-12-30T00:00:00Z',
            last_activity: '2027-01-01T14:00:00Z',
            pushes: 2,
          },
          {
            id: 2944,
            repo: 'Robin/waypoint',
            number: 869,
            title: 'Stacked child PR',
            url: 'https://git.example.net/Robin/waypoint/pulls/869',
            state: 'draft',
            armed: true,
            ci: 'passed',
            base_ref: 'feat/unblock',
            head_ref: 'feat/child',
            head_sha: sha869,
            opened_at: '2026-12-31T00:00:00Z',
            last_activity: '2027-01-01T14:00:00Z',
            pushes: 1,
          },
        ],
      });
    }
    if (u.pathname === '/api/v1/ci/doctor') {
      return respond({
        verdict: 'stalled',
        bottleneck: {
          repo: 'Robin/waypoint',
          base: 'main',
          kind: 'stalled',
          summary: 'Merge line stalled on #868',
          evidence: ['held line 5h'],
        },
        ci_work: [{ repo: 'Robin/waypoint', number: 868 }],
        findings: [{ level: 'WARN', summary: 'Merge line stalled on #868', next: 'wp pr show 868' }],
        lines: [{ repo: 'Robin/waypoint', base: 'main', stalled: true, merges_6h: 0, merges_24h: 1, merges_7d: 40 }],
      });
    }
    if (u.pathname === '/api/v1/ci') {
      return respond({
        hosts: [{ name: 'eshu', running: 1, capacity: 4, load1: 2.1, disk_free: 500e9, health: 'ok', labels: ['forgejo-ci-heavy'] }],
        queued: [
          { job_id: 1, status: 'queued' },
          { job_id: 2, status: 'blocked' },
        ],
      });
    }
    if (u.pathname === '/api/v1/ci/line') {
      return respond({
        lines: [
          {
            repo: 'Robin/waypoint',
            base: 'main',
            armed: [
              { number: 868, state: 'open', babysit: 'resting', wait: 'waiting for overlap reconciliation' },
              { number: 869, state: 'draft', babysit: 'watching', wait: 'merges after #868, which it is stacked on' },
            ],
          },
        ],
      });
    }
    if (u.pathname === '/api/v1/babysit/rounds') {
      return respond({ days: 7, classed: 10, class: { nothing_pushed: 4, repeat: 2, caused: 0, ci_or_conflict: 2, new: 2 } });
    }
    if (u.pathname === '/api/v1/pulls/2943') {
      return respond({
        id: 2943,
        repo: 'Robin/waypoint',
        number: 868,
        title: 'Unblock merge line determinism fix',
        url: 'https://git.example.net/Robin/waypoint/pulls/868',
        state: 'open',
        armed: true,
        urgent: true,
        ci: 'passed',
        base_ref: 'main',
        head_ref: 'feat/unblock',
        head_sha: sha868,
        shipping: {
          mergeable: true,
          checks: [
            { name: 'ci / backend', state: 'success', description: 'Passed' },
            { name: 'ci / e2e', state: 'success', description: 'Passed' },
          ],
          findings: [],
          holds: [],
          gate: { enabled: false, state: '', open: 0 },
        },
        issues: [{ key: 'WP-2669', status: 'In Review', title: 'Determinism fix' }],
      });
    }
    if (u.pathname === '/api/v1/pulls/2943/readiness') {
      return respond({ ready: false, reasons: ['waiting for PR overlap reconciliation'], notes: [] });
    }
    if (u.pathname === '/api/v1/pulls/2943/todo') {
      return respond({ checks: [], conflict: false, comments: [], findings: [] });
    }
    if (u.pathname === '/api/v1/pulls/2943/babysit') {
      return respond({ babysit: { active: true, state: 'resting', wait: 'waiting for overlap', round: 2, rounds: [] } });
    }
    if (u.pathname === '/api/v1/pulls/2943/overlaps') return respond([]);
    if (u.pathname === '/api/v1/pulls/2943/churn') return respond({ hold_active: false, report: { tripped: false } });

    if (u.pathname === '/api/v1/pulls/2944') {
      return respond({
        id: 2944,
        repo: 'Robin/waypoint',
        number: 869,
        title: 'Stacked child PR',
        url: 'https://git.example.net/Robin/waypoint/pulls/869',
        state: 'draft',
        armed: true,
        ci: 'passed',
        base_ref: 'feat/unblock',
        head_ref: 'feat/child',
        head_sha: sha869,
        merge_after: [{ repo: 'Robin/waypoint', number: 868, state: 'open', stacked: true }],
        shipping: {
          mergeable: true,
          checks: [{ name: 'ci / backend', state: 'success', description: 'Passed' }],
          findings: [],
          holds: [],
        },
      });
    }
    if (u.pathname === '/api/v1/pulls/2944/readiness') {
      return respond({ ready: false, reasons: ['merges after #868, which it is stacked on'], notes: [] });
    }
    if (u.pathname === '/api/v1/pulls/2944/todo') return respond({ checks: [], conflict: false, comments: [], findings: [] });
    if (u.pathname === '/api/v1/pulls/2944/babysit') {
      return respond({ babysit: { active: true, state: 'watching', wait: 'merges after #868', round: 1, rounds: [] } });
    }
    if (u.pathname === '/api/v1/pulls/2944/overlaps') return respond([]);
    if (u.pathname === '/api/v1/pulls/2944/churn') return respond({ hold_active: false, report: { tripped: false } });

    return { ok: false, status: 404, json: async () => ({}), text: async () => 'not found' };
  };

  try {
    const adapter = createPrFleetAdapter();
    const config = buildConfig({
      adapter: 'pr-fleet',
      adapterOpts: { repos: ['Robin/waypoint'], noFetch: true, includeCwdRepo: false },
      stateDir,
      projectsRoot: projectsDir,
    });
    config.env = { WAYPOINT_SERVER: 'https://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
    config.fetchImpl = mockFetch;

    const stageCalls = [];
    const mockRunStage = async ({ title, validate, validateGrounding }) => {
      const stage = String(title || '').split('-')[0];
      stageCalls.push(stage);
      let raw;
      if (stage === 'stage1') {
        raw = {
          final: true,
          verdict: 'manual_merge_candidate',
          confidence: 'high',
          ci_tier: 'full_green',
          root_cause: 'Held solely on stale PR overlap reconciliation while blocking #869 and the merge line.',
          unblock_impact: 'Front of stalled merge line and parent of stacked PR #869',
          nudge_kind: 'none',
          recommended_action: 'Manually merge PR #868 via wp pr merge 868',
          suggested_command: 'wp pr merge 868 --repo Robin/waypoint',
          acknowledged_cautions: ['readiness_hold'],
          risks_and_caveats: ['Waypoint readiness hold: waiting for PR overlap reconciliation'],
          summary: 'PR #868 has full-tier CI green, 0 open comments/findings, and unblocks #869 and the merge line.',
          evidence: [
            { source: 'evidence.json', detail: 'Zero open comments and full_green CI verified' },
            { source: '#869', detail: 'PR #869 is stacked on #868' },
          ],
        };
      } else if (stage === 'stage2') {
        raw = {
          final: true,
          verdict: 'APPROVE',
          confidence: 'high',
          hard_gates_verified: true,
          critique: 'Independently checked all hard gates and citations; PR #868 is genuinely clean and safe.',
          counter_evidence: [],
          evidence: [{ source: 'evidence.json', detail: 'Zero conflicts, zero open comments, full_green CI' }],
        };
      } else {
        raw = {
          final: true,
          verdict: 'APPROVE_VERDICT',
          confidence: 'high',
          ci_tier_confirmed: 'full_green',
          rationale: 'Cross-family check confirms #868 is clean, full_green, and unblocks #869.',
          caveats: ['Waypoint readiness hold: waiting for PR overlap reconciliation'],
          final_action: 'Manually merge PR #868',
          final_command: 'wp pr merge 868 --repo Robin/waypoint',
          evidence: [{ source: 'evidence.json', detail: 'Full-tier CI green and 0 open review comments' }],
        };
      }
      const v = validate(raw);
      assert.equal(v.ok, true, `Mock stage ${stage} failed validation: ${v.error}`);
      if (typeof validateGrounding === 'function') {
        const g = validateGrounding(v.value);
        assert.equal(g.ok, true, `Mock stage ${stage} failed grounding: ${g.error}`);
      }
      return { ok: true, value: v.value, model: `mock/${stage}`, durationMs: 10 };
    };

    const { state, summary } = await runVerifyLoop({
      config,
      adapter,
      runStageFn: mockRunStage,
      log: () => {},
    });

    assert.equal(summary.status, 'completed');
    assert.equal(state.items['Robin/waypoint#868'].bucket, PR_FLEET_BUCKETS.VERIFIED_MANUAL_MERGE);
    assert.equal(state.items['Robin/waypoint#869'].bucket, PR_FLEET_BUCKETS.STACKED_WAITING_PARENT);
    assert.deepEqual(stageCalls, ['stage1', 'stage2', 'stage3']);

    assert.equal(fs.existsSync(path.join(stateDir, 'fleet-snapshot.json')), true);
    assert.equal(fs.existsSync(path.join(stateDir, 'fleet-summary.json')), true);
    assert.equal(fs.existsSync(path.join(stateDir, 'REPORT.md')), true);

    const fleetSummary = JSON.parse(fs.readFileSync(path.join(stateDir, 'fleet-summary.json'), 'utf8'));
    assert.equal(fleetSummary.verifiedManualMergeCandidates.length, 1);
    assert.equal(fleetSummary.verifiedManualMergeCandidates[0].key, 'Robin/waypoint#868');
    assert.equal(fleetSummary.runnerPool.queued, 1);
    assert.equal(fleetSummary.runnerPool.blocked, 1);

    const report = fs.readFileSync(path.join(stateDir, 'REPORT.md'), 'utf8');
    assert.equal(report.includes('[object Object]'), false);
    assert.match(report, /Grounding & Agent Presentation Rules/);
    assert.match(report, /## 1\. Verified Manual Merge Candidates \(1\)/);
    assert.match(report, /Robin\/waypoint#868/);
    assert.match(report, /Robin\/waypoint#869/);

    // Verify escalated and closed_external PRs are NEVER listed as Stage-0 manual merge leads.
    const fakeState = {
      ...state,
      order: [...state.order, 'Robin/waypoint#990', 'Robin/waypoint#991'],
      items: {
        ...state.items,
        'Robin/waypoint#990': {
          ...state.items['Robin/waypoint#868'],
          key: 'Robin/waypoint#990',
          bucket: PR_FLEET_BUCKETS.ESCALATED,
        },
        'Robin/waypoint#991': {
          ...state.items['Robin/waypoint#868'],
          key: 'Robin/waypoint#991',
          bucket: PR_FLEET_BUCKETS.CLOSED_EXTERNAL,
        },
      },
    };
    const directSummary = buildFleetSummaryJson(fakeState, null, summary, config);
    assert.equal(directSummary.verifiedManualMergeCandidates.length, 1);
    assert.equal(directSummary.stage0EligibleNotYetVerified.length, 0);
    assert.ok(formatPrFleetReport(state, summary, config).includes('Robin/waypoint#868'));
    assert.ok(computeTriagePriority({ repo: 'Robin/waypoint', number: 868, urgent: true }) >= 95);
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('sandbox invocation passes --entrypoint "" so node:* images do not break when /usr/local is bind-mounted', () => {
  const tmp = makeTmpDir('pr-fleet-sb-');
  const stepDir = path.join(tmp, 'step');
  const stateDir = path.join(tmp, 'state');
  let inv = null;
  try {
    inv = buildSandboxInvocation({
      image: 'node:24-bookworm-slim',
      containerName: 'wp-verify-test-entry',
      innerCmd: '/home/claude/.bun/bin/opencode',
      innerArgs: ['--version'],
      stepDir,
      stateDir,
      workspaceAccess: WORKSPACE_ACCESS.RO,
      hostHome: tmp,
    });
    const idx = inv.args.indexOf('--entrypoint');
    assert.ok(idx >= 0, 'expected --entrypoint flag in docker run args');
    assert.equal(inv.args[idx + 1], '');
  } finally {
    if (inv?.sandboxHome) cleanupSandboxHome(inv.sandboxHome);
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('7603.5 RECLASSIFY_NUDGE and DOWNGRADE_TO_NUDGE never retain raw wp pr merge commands', () => {
  const eligibleStage0 = makeCleanEligibleEvidence();
  eligibleStage0.manualMergeEligibility = evaluateManualMergeEligibility(eligibleStage0);
  const stage1Manual = {
    ok: true,
    value: {
      verdict: 'manual_merge_candidate',
      recommended_action: 'Merge manually',
      suggested_command: 'wp pr merge 868 --repo Robin/waypoint',
    },
  };
  const recManual = {
    key: 'Robin/waypoint#868',
    stage0: eligibleStage0,
    stages: { stage1: stage1Manual },
    meta: {},
  };

  const reclassEmpty = resolvePrPostStage2(recManual, {
    ok: true,
    value: {
      verdict: 'RECLASSIFY_NUDGE',
      critique: 'Needs nudge instead of manual merge',
      refined_action: 'Arm the PR',
      refined_command: '',
    },
  });
  assert.equal(reclassEmpty.done, false);
  assert.equal(reclassEmpty.bucket, PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY);
  assert.equal(reclassEmpty.meta.suggestedCommand, '');

  const reclassRawRefined = resolvePrPostStage2(recManual, {
    ok: true,
    value: {
      verdict: 'RECLASSIFY_NUDGE',
      critique: 'Needs nudge instead of manual merge',
      refined_action: 'Merge manually anyway',
      refined_command: 'wp pr merge 868 --repo Robin/waypoint',
    },
  });
  assert.equal(reclassRawRefined.meta.suggestedCommand, '');

  const reclassNudgeRefined = resolvePrPostStage2(recManual, {
    ok: true,
    value: {
      verdict: 'RECLASSIFY_NUDGE',
      critique: 'Needs nudge instead of manual merge',
      refined_action: 'Arm the PR',
      refined_command: 'wp pr arm 868 --repo Robin/waypoint',
    },
  });
  assert.equal(reclassNudgeRefined.meta.suggestedCommand, 'wp pr arm 868 --repo Robin/waypoint');

  const recNudge = {
    key: 'Robin/waypoint#868',
    stage0: eligibleStage0,
    stages: {
      stage1: {
        ok: true,
        value: {
          verdict: 'nudge_actionable',
          recommended_action: 'Arm PR',
          suggested_command: 'wp pr arm 868 --repo Robin/waypoint',
        },
      },
    },
    meta: {},
  };
  const reclassInheritNudge = resolvePrPostStage2(recNudge, {
    ok: true,
    value: {
      verdict: 'RECLASSIFY_NUDGE',
      critique: 'Needs nudge instead of manual merge',
      refined_action: '',
      refined_command: '',
    },
  });
  assert.equal(reclassInheritNudge.meta.suggestedCommand, 'wp pr arm 868 --repo Robin/waypoint');

  const recForStage3 = {
    key: 'Robin/waypoint#868',
    stage0: eligibleStage0,
    stages: { stage1: stage1Manual },
    meta: {
      effectiveVerdict: 'manual_merge_candidate',
      suggestedCommand: 'wp pr merge 868 --repo Robin/waypoint',
    },
  };
  const downgradeEmpty = resolvePrPostStage3(recForStage3, {
    ok: true,
    value: {
      verdict: 'DOWNGRADE_TO_NUDGE',
      ci_tier_confirmed: 'full_green',
      rationale: 'Should nudge rather than manual merge',
      final_action: 'Arm the PR',
      final_command: '',
    },
  });
  assert.equal(downgradeEmpty.bucket, PR_FLEET_BUCKETS.NUDGE_VERIFIED);
  assert.equal(downgradeEmpty.meta.suggestedCommand, '');

  const downgradeNudge = resolvePrPostStage3(recForStage3, {
    ok: true,
    value: {
      verdict: 'DOWNGRADE_TO_NUDGE',
      ci_tier_confirmed: 'full_green',
      rationale: 'Should nudge rather than manual merge',
      final_action: 'Arm the PR',
      final_command: 'wp pr arm 868 --repo Robin/waypoint',
    },
  });
  assert.equal(downgradeNudge.meta.suggestedCommand, 'wp pr arm 868 --repo Robin/waypoint');
});

test('7603.6 collectRepoGitPlumbing fetches available PR refs individually and tolerates fork-only refs', () => {
  const tmp = makeTmpDir('pr-fleet-fetch-');
  const bareDir = path.join(tmp, 'origin.git');
  const seedDir = path.join(tmp, 'seed');
  const cloneDir = path.join(tmp, 'clone');
  const git = (cwd, args) =>
    execFileSync('git', ['-C', cwd, ...args], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
      env: {
        ...process.env,
        GIT_AUTHOR_NAME: 'Test',
        GIT_AUTHOR_EMAIL: 'test@example.com',
        GIT_COMMITTER_NAME: 'Test',
        GIT_COMMITTER_EMAIL: 'test@example.com',
      },
    }).trim();

  try {
    fs.mkdirSync(bareDir);
    git(bareDir, ['init', '--bare', '-b', 'main']);
    fs.mkdirSync(seedDir);
    git(seedDir, ['init', '-b', 'main']);
    git(seedDir, ['remote', 'add', 'origin', bareDir]);
    fs.writeFileSync(path.join(seedDir, 'README.md'), 'init\n');
    git(seedDir, ['add', '.']);
    git(seedDir, ['commit', '-m', 'init']);
    git(seedDir, ['push', '-u', 'origin', 'main']);

    git(seedDir, ['checkout', '-b', 'feat/a']);
    fs.writeFileSync(path.join(seedDir, 'a.txt'), 'a1\n');
    git(seedDir, ['add', 'a.txt']);
    git(seedDir, ['commit', '-m', 'a1']);
    git(seedDir, ['push', 'origin', 'feat/a']);

    git(seedDir, ['checkout', 'main']);
    git(seedDir, ['checkout', '-b', 'feat/b']);
    fs.writeFileSync(path.join(seedDir, 'b.txt'), 'b1\n');
    git(seedDir, ['add', 'b.txt']);
    git(seedDir, ['commit', '-m', 'b1']);
    git(seedDir, ['push', 'origin', 'feat/b']);
    const shaB = git(seedDir, ['rev-parse', 'HEAD']);

    execFileSync('git', ['clone', bareDir, cloneDir], { stdio: ['ignore', 'pipe', 'pipe'] });

    // Advance feat/a on origin after the clone was created so fetch must update origin/feat/a.
    git(seedDir, ['checkout', 'feat/a']);
    fs.writeFileSync(path.join(seedDir, 'a.txt'), 'a2\n');
    git(seedDir, ['add', 'a.txt']);
    git(seedDir, ['commit', '-m', 'a2']);
    git(seedDir, ['push', 'origin', 'feat/a']);
    const shaA2 = git(seedDir, ['rev-parse', 'HEAD']);

    const pulls = [
      { repo: 'Robin/test', number: 1, base_ref: 'main', head_ref: 'feat/a', head_sha: shaA2 },
      { repo: 'Robin/test', number: 2, base_ref: 'main', head_ref: 'feat/b', head_sha: shaB },
      {
        repo: 'Robin/test',
        number: 3,
        base_ref: 'main',
        head_ref: 'fork-only-branch',
        head_sha: '1'.repeat(40),
      },
    ];

    const plumbing = collectRepoGitPlumbing(cloneDir, pulls, { noFetch: false });
    assert.equal(plumbing.available, true);
    assert.equal(plumbing.gitFetched, true);
    assert.equal(plumbing.gitFetchError, '');
    assert.equal(plumbing.byPrNumber[1].refAvailable, true);
    assert.equal(plumbing.byPrNumber[1].resolvedSha, shaA2);
    assert.equal(plumbing.byPrNumber[1].refMatchesHeadSha, true);
    assert.equal(plumbing.byPrNumber[2].refAvailable, true);
    assert.equal(plumbing.byPrNumber[2].refMatchesHeadSha, true);
    assert.equal(plumbing.byPrNumber[3].refAvailable, false);
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('7603.7 quotaGuard detects live hold object without .active boolean and preserves rule/reason', async () => {
  const tmp = makeTmpDir('pr-fleet-quota-');
  const stateDir = path.join(tmp, 'state');
  try {
    const respond = (body) => ({
      ok: true,
      status: 200,
      json: async () => body,
      text: async () => JSON.stringify(body),
    });
    const mockFetch = async (url) => {
      const u = new URL(url);
      if (u.pathname === '/api/v1/pulls') return respond({ pulls: [] });
      if (u.pathname === '/api/v1/usage/guard/live') {
        return respond({
          hold: {
            rule: 'hour_usd',
            reason: 'over pace',
            since: '2026-12-31T10:00:00Z',
            until: '2027-01-01T00:00:00Z',
          },
        });
      }
      return { ok: false, status: 404, json: async () => ({}), text: async () => 'not found' };
    };
    const adapter = createPrFleetAdapter();
    const config = buildConfig({
      adapter: 'pr-fleet',
      adapterOpts: { repos: ['Robin/waypoint'], noFetch: true, includeCwdRepo: false },
      stateDir,
    });
    config.env = { WAYPOINT_SERVER: 'https://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
    config.fetchImpl = mockFetch;

    await adapter.listItems(config);
    const snapshot = JSON.parse(fs.readFileSync(path.join(stateDir, 'fleet-snapshot.json'), 'utf8'));
    assert.equal(snapshot.quotaGuard.holdActive, true);
    assert.equal(snapshot.quotaGuard.holdRule, 'hour_usd');
    assert.equal(snapshot.quotaGuard.holdReason, 'over pace');
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('7603.9 subsystem-prefixed citations ground embedded file paths', () => {
  const tmpRepo = makeTmpDir('pr-fleet-subsys-');
  try {
    fs.mkdirSync(path.join(tmpRepo, 'internal'), { recursive: true });
    fs.writeFileSync(path.join(tmpRepo, 'internal', 'real.go'), 'package internal\n');
    const stage0 = makeCleanEligibleEvidence({ readOnlyRepos: [tmpRepo] });

    const ok = validatePrFleetGrounding(
      [
        { source: 'evidence.json', detail: 'Root evidence citation remains valid' },
        { source: 'evidence.json: checks.ciTier', detail: 'Evidence field citation remains valid' },
        { source: 'ci_doctor', detail: 'Known subsystem key remains valid' },
        { source: 'git_diff: internal/real.go', detail: 'Existing repo file path is valid' },
        { source: 'git_diff: Robin/waypoint#868', detail: 'Repo slug citation is not treated as a file path' },
      ],
      stage0
    );
    assert.equal(ok.ok, true, ok.error);

    const badPath = validatePrFleetGrounding(
      [{ source: 'git_diff: nonexistent/file.go', detail: 'Fabricated file path after subsystem prefix' }],
      stage0
    );
    assert.equal(badPath.ok, false);

    const badTraversal = validatePrFleetGrounding(
      [{ source: 'git_diff: ../etc/passwd', detail: 'Traversal after subsystem prefix must be rejected' }],
      stage0
    );
    assert.equal(badTraversal.ok, false);
  } finally {
    fs.rmSync(tmpRepo, { recursive: true, force: true });
  }
});

test('7603.10 buildStackingAndOverlapGraph reads pull merge_after and summary/report include reverse blocks + impact', async () => {
  const graph = buildStackingAndOverlapGraph(
    [
      { repo: 'Robin/waypoint', number: 900, base_ref: 'main', head_ref: 'feat/parent' },
      {
        repo: 'Robin/waypoint',
        number: 901,
        base_ref: 'main',
        head_ref: 'feat/child',
        merge_after: [{ repo: 'Robin/waypoint', number: 900, state: 'open' }],
      },
    ],
    {},
    new Map(),
    new Map()
  );
  assert.deepEqual(graph.stackByKey['Robin/waypoint#900'].blocksPRs, [901]);
  assert.deepEqual(graph.stackByKey['Robin/waypoint#901'].allParents, [900]);

  const tmp = makeTmpDir('pr-fleet-mergeafter-');
  const stateDir = path.join(tmp, 'state');
  const projectsDir = path.join(tmp, 'projects');
  fs.mkdirSync(projectsDir, { recursive: true });
  try {
    const sha900 = '9'.repeat(40);
    const sha901 = '8'.repeat(40);
    const respond = (body) => ({
      ok: true,
      status: 200,
      json: async () => body,
      text: async () => JSON.stringify(body),
    });
    const pulls = [
      {
        id: 900,
        repo: 'Robin/waypoint',
        number: 900,
        title: 'Parent PR',
        url: 'https://git.example.net/Robin/waypoint/pulls/900',
        state: 'open',
        armed: true,
        ci: 'passed',
        base_ref: 'main',
        head_ref: 'feat/parent',
        head_sha: sha900,
        opened_at: '2026-12-30T00:00:00Z',
        last_activity: '2027-01-01T14:00:00Z',
        pushes: 1,
      },
      {
        id: 901,
        repo: 'Robin/waypoint',
        number: 901,
        title: 'Child PR',
        url: 'https://git.example.net/Robin/waypoint/pulls/901',
        state: 'open',
        armed: false,
        ci: 'passed',
        base_ref: 'main',
        head_ref: 'feat/child',
        head_sha: sha901,
        opened_at: '2026-12-30T00:00:00Z',
        last_activity: '2027-01-01T14:00:00Z',
        pushes: 1,
      },
    ];
    const detail = (p, extra = {}) => ({
      id: p.id,
      repo: p.repo,
      number: p.number,
      title: p.title,
      url: p.url,
      state: 'open',
      armed: p.armed,
      ci: 'passed',
      base_ref: 'main',
      head_ref: p.head_ref,
      head_sha: p.head_sha,
      shipping: {
        mergeable: true,
        checks: [{ name: 'ci / backend', state: 'success', description: 'Passed' }],
        findings: [],
        holds: [],
        gate: { enabled: false, state: '', open: 0 },
      },
      issues: [],
      ...extra,
    });
    const mockFetch = async (url) => {
      const u = new URL(url);
      if (u.pathname === '/api/v1/pulls') return respond({ pulls });
      if (u.pathname === '/api/v1/pulls/900') return respond(detail(pulls[0]));
      if (u.pathname === '/api/v1/pulls/901') {
        return respond(
          detail(pulls[1], {
            merge_after: [{ repo: 'Robin/waypoint', number: 900, state: 'open' }],
          })
        );
      }
      if (/^\/api\/v1\/pulls\/90[01]\/readiness$/.test(u.pathname)) {
        return respond({ ready: true, reasons: [], notes: [] });
      }
      if (/^\/api\/v1\/pulls\/90[01]\/todo$/.test(u.pathname)) {
        return respond({ checks: [], conflict: false, comments: [], findings: [] });
      }
      if (/^\/api\/v1\/pulls\/90[01]\/babysit$/.test(u.pathname)) {
        return respond({ babysit: { active: false, state: 'stopped', wait: '', round: 0, rounds: [] } });
      }
      if (/^\/api\/v1\/pulls\/90[01]\/overlaps$/.test(u.pathname)) return respond([]);
      if (/^\/api\/v1\/pulls\/90[01]\/churn$/.test(u.pathname)) {
        return respond({ hold_active: false, report: { tripped: false } });
      }
      return { ok: false, status: 404, json: async () => ({}), text: async () => 'not found' };
    };

    const adapter = createPrFleetAdapter();
    const config = buildConfig({
      adapter: 'pr-fleet',
      adapterOpts: { repos: ['Robin/waypoint'], noFetch: true, includeCwdRepo: false },
      stateDir,
      projectsRoot: projectsDir,
    });
    config.env = { WAYPOINT_SERVER: 'https://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
    config.fetchImpl = mockFetch;

    const listed = await adapter.listItems(config);
    const listed900 = listed.find((i) => i.number === 900);
    const listed901 = listed.find((i) => i.number === 901);
    assert.ok(listed900 && listed901);
    const ev900 = await adapter.collectEvidence(listed900, config);
    const ev901 = await adapter.collectEvidence(listed901, config);
    assert.deepEqual(ev901.stack.allParents, [900]);

    const ev900After = await adapter.collectEvidence(listed900, config);
    assert.deepEqual(ev900After.stack.blocksPRs, [901]);

    const baseImpact = ev900.manualMergeEligibility.impactScore;
    const summary = {
      status: 'completed',
      done: 2,
      total: 2,
      counts: {},
      updatedAt: new Date().toISOString(),
    };
    const state = {
      order: ['Robin/waypoint#900', 'Robin/waypoint#901'],
      items: {
        'Robin/waypoint#900': {
          id: 900,
          key: 'Robin/waypoint#900',
          title: 'Parent PR',
          url: 'https://git.example.net/Robin/waypoint/pulls/900',
          bucket: PR_FLEET_BUCKETS.VERIFIED_MANUAL_MERGE,
          stage0: ev900,
          meta: { ciTier: ev900.checks.ciTier },
          finalReason: 'Parent PR is clean.',
        },
        'Robin/waypoint#901': {
          id: 901,
          key: 'Robin/waypoint#901',
          title: 'Child PR',
          url: 'https://git.example.net/Robin/waypoint/pulls/901',
          bucket: PR_FLEET_BUCKETS.STACKED_WAITING_PARENT,
          stage0: ev901,
          meta: {},
          finalReason: 'Child PR waits on #900.',
        },
      },
    };
    const snapshot = JSON.parse(fs.readFileSync(path.join(stateDir, 'fleet-snapshot.json'), 'utf8'));
    const fleetSummary = buildFleetSummaryJson(state, snapshot, summary, config);
    const summary900 = fleetSummary.verifiedManualMergeCandidates.find((e) => e.key === 'Robin/waypoint#900');
    assert.ok(summary900);
    assert.deepEqual(summary900.blocksPRs, [901]);
    assert.equal(summary900.impactScore, baseImpact + 50);

    const report = formatPrFleetReport(state, summary, config, snapshot);
    assert.match(report, /Robin\/waypoint#900/);
    assert.match(report, /Robin\/waypoint#901/);
    assert.ok(report.includes('Unblocks 1 stacked/ordered child PR(s): #901'));
    assert.ok(report.includes(`(score ${baseImpact + 50})`));
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('7603.11/7603.18 computeTriagePriority covers every branch and honors custom defaultBranch', () => {
  const key = 'Robin/waypoint#868';
  const basePr = { repo: 'Robin/waypoint', number: 868, base_ref: 'main' };
  const cases = [
    ['baseline', {}, {}, 0],
    ['front of line', {}, { frontPrKeys: new Set([key]) }, 100],
    ['urgent', { urgent: true }, {}, 95],
    ['ci_urgent', { ci_urgent: true }, {}, 95],
    ['ci doctor work', {}, { ciDoctorWorkKeys: new Set([key]) }, 50],
    ['ci passed unarmed', { ci: 'passed', armed: false }, {}, 75],
    ['ci passed armed', { ci: 'passed', armed: true }, {}, 60],
    ['ci failed', { ci: 'failed' }, {}, 55],
    ['babysit resting', {}, { lineInfo: { babysit: 'resting' } }, 45],
    ['babysit stalled', {}, { lineInfo: { babysit: 'stalled' } }, 45],
    ['babysit stopped', {}, { lineInfo: { babysit: 'stopped' } }, 45],
    ['pushes >= 6', { pushes: 6 }, {}, 20],
    ['hours_open >= 48', { hours_open: 48 }, {}, 15],
    ['custom default branch matches', { base_ref: 'trunk' }, { defaultBranch: 'trunk' }, 0],
    ['custom default branch mismatch', { base_ref: 'feat/x' }, { defaultBranch: 'trunk' }, -25],
    ['legacy default main', { base_ref: 'main' }, {}, 0],
    ['legacy non-default feat/x', { base_ref: 'feat/x' }, {}, -25],
    ['legacy default master', { base_ref: 'master' }, {}, 0],
  ];
  for (const [label, prPatch, opts, expected] of cases) {
    assert.equal(
      computeTriagePriority({ ...basePr, ...prPatch }, opts),
      expected,
      `computeTriagePriority case failed: ${label}`
    );
  }
});

test('7603.12 classifyChecks ignores non-failing todo checks and still counts failed/empty todo checks', () => {
  const baseDetail = {
    state: 'open',
    ci: 'passed',
    shipping: { checks: [{ name: 'ci / backend', state: 'success', description: 'Passed' }] },
  };
  const withSuccessTodo = classifyChecks(baseDetail, {
    checks: [
      { name: 'ci', state: 'success' },
      { name: 'lint', state: 'pending' },
    ],
  });
  assert.notEqual(withSuccessTodo.ciTier, 'failed');
  assert.equal(withSuccessTodo.ciTier, 'full_green');
  assert.equal(withSuccessTodo.failedCount, 0);

  const withFailedTodo = classifyChecks(baseDetail, {
    checks: [{ name: 'e2e', state: 'failed' }],
  });
  assert.equal(withFailedTodo.ciTier, 'failed');
  assert.equal(withFailedTodo.failedChecks[0].name, 'e2e');

  const withEmptyStateTodo = classifyChecks(baseDetail, {
    checks: [{ name: 'e2e' }],
  });
  assert.equal(withEmptyStateTodo.ciTier, 'failed');
  assert.equal(withEmptyStateTodo.failedChecks[0].name, 'e2e');
});

test('7603.14 parseMergeTreeResult rejects usage/error text and only parses conflict output with tree OID header', () => {
  const usage = prFleetAdapter.parseMergeTreeResult({
    ok: false,
    status: 129,
    stdout: '',
    stderr: 'usage: git merge-tree [--write-tree] [<options>] <branch1> <branch2>',
  });
  assert.equal(usage.status, 'unknown');
  assert.deepEqual(usage.conflictFiles, []);

  const usageInStdout = prFleetAdapter.parseMergeTreeResult({
    ok: false,
    status: 1,
    stdout: 'usage: git merge-tree [--write-tree] <branch1> <branch2>\n',
    stderr: '',
  });
  assert.equal(usageInStdout.status, 'unknown');
  assert.deepEqual(usageInStdout.conflictFiles, []);

  const real = prFleetAdapter.parseMergeTreeResult({
    ok: false,
    status: 1,
    stdout: `${'a'.repeat(40)}\na.go\nCONFLICT (content): Merge conflict in a.go\n`,
    stderr: '',
  });
  assert.equal(real.status, 'conflict');
  assert.deepEqual(real.conflictFiles, ['a.go']);

  const stderrOnly = prFleetAdapter.parseMergeTreeResult({
    ok: false,
    status: 1,
    stdout: '',
    stderr: 'some random error line\n',
  });
  assert.equal(stderrOnly.status, 'unknown');
  assert.deepEqual(stderrOnly.conflictFiles, []);
});

test('7603.15/7603.19 Stage 0 Rule 3 requires clean siblings and Rule 2 guards ciUrgent, front-of-line, and own failures', () => {
  const makeHealthyEv = () =>
    makeCleanEligibleEvidence({
      pr: { armed: true, ciUrgent: false },
      checks: { ciTier: 'pending', pendingCount: 2, failedCount: 0 },
      babysit: { active: true, state: 'watching', round: 1 },
      mergeLine: { isFrontOfLine: false, position: 0, waitAgeHours: 0.2, lineStalled: false },
    });

  const healthy = evaluatePrStage0(makeHealthyEv());
  assert.equal(healthy.shortCircuit, true);
  assert.equal(healthy.ruleId, 'rule3_healthy_moving');

  const unchecked = evaluatePrStage0({
    ...makeHealthyEv(),
    siblingOverlaps: [{ otherPr: 869, mergeStatus: 'unchecked', sharedFiles: ['a.go'] }],
  });
  assert.equal(unchecked.shortCircuit, false);

  const unknown = evaluatePrStage0({
    ...makeHealthyEv(),
    siblingOverlaps: [{ otherPr: 869, mergeStatus: 'unknown', sharedFiles: ['a.go'] }],
  });
  assert.equal(unknown.shortCircuit, false);

  const cleanSibling = evaluatePrStage0({
    ...makeHealthyEv(),
    siblingOverlaps: [{ otherPr: 869, mergeStatus: 'clean', sharedFiles: ['a.go'] }],
  });
  assert.equal(cleanSibling.shortCircuit, true);
  assert.equal(cleanSibling.ruleId, 'rule3_healthy_moving');

  const makeStackedEv = (over = {}) => {
    const base = makeCleanEligibleEvidence({
      pr: { state: 'draft', baseRef: 'feat/parent', ciUrgent: false },
      checks: { ciTier: 'draft_green', failedCount: 0, pendingCount: 0 },
      stack: { baseIsDefault: false, baseRef: 'feat/parent', baseParent: 868, allParents: [868], isStacked: true },
      mergeLine: { isFrontOfLine: false, wait: 'merges after #868, which it is stacked on' },
      readiness: { ready: false, reasons: ['merges after #868, which it is stacked on'] },
    });
    return {
      ...base,
      ...over,
      pr: { ...base.pr, ...(over.pr || {}) },
      checks: { ...base.checks, ...(over.checks || {}) },
      mergeLine: { ...base.mergeLine, ...(over.mergeLine || {}) },
      todo: { ...base.todo, ...(over.todo || {}) },
      readiness: { ...base.readiness, ...(over.readiness || {}) },
    };
  };

  assert.equal(evaluatePrStage0(makeStackedEv()).shortCircuit, true);
  assert.equal(evaluatePrStage0(makeStackedEv({ pr: { ciUrgent: true } })).shortCircuit, false);
  assert.equal(evaluatePrStage0(makeStackedEv({ mergeLine: { isFrontOfLine: true } })).shortCircuit, false);
  assert.equal(evaluatePrStage0(makeStackedEv({ todo: { conflict: true } })).shortCircuit, false);
  assert.equal(
    evaluatePrStage0(
      makeStackedEv({ checks: { ciTier: 'failed', failedCount: 1, failedChecks: [{ name: 'ci' }] } })
    ).shortCircuit,
    false
  );
});

test('7603.16 Stage 1/2/3 resolver edge paths: critical non-high verdict, unsure, reclassify, reject/escalate, retries, hard-gate rejects', () => {
  const nonHighValue = {
    verdict: 'blocked_waiting_external',
    summary: 'Waiting on external quota reset before proceeding.',
    root_cause: 'Quota hold prevents progress',
    recommended_action: 'Wait for reset',
    suggested_command: 'wp pr show 868',
  };

  const frontCritical = resolvePrPostStage1(
    {
      key: 'Robin/waypoint#868',
      stage0: makeCleanEligibleEvidence({ mergeLine: { isFrontOfLine: false } }),
    },
    { ok: true, value: nonHighValue }
  );
  assert.equal(frontCritical.done, true);
  assert.equal(frontCritical.bucket, PR_FLEET_BUCKETS.BLOCKED_WAITING);

  const s1FrontStage2 = resolvePrPostStage1(
    {
      key: 'Robin/waypoint#868',
      stage0: makeCleanEligibleEvidence({ mergeLine: { isFrontOfLine: true } }),
    },
    { ok: true, value: nonHighValue }
  );
  assert.equal(s1FrontStage2.done, false);

  const s1UrgentStage2 = resolvePrPostStage1(
    {
      key: 'Robin/waypoint#868',
      stage0: makeCleanEligibleEvidence({ mergeLine: { isFrontOfLine: false }, pr: { ciUrgent: true } }),
    },
    { ok: true, value: nonHighValue }
  );
  assert.equal(s1UrgentStage2.done, false);

  const s1Unsure = resolvePrPostStage1(
    { key: 'Robin/waypoint#868', stage0: makeCleanEligibleEvidence() },
    {
      ok: true,
      value: {
        verdict: 'unsure_escalate',
        summary: 'Evidence is ambiguous and needs human review.',
        root_cause: 'Ambiguous state',
        recommended_action: 'Escalate manually',
        suggested_command: 'wp pr show 868',
      },
    }
  );
  assert.equal(s1Unsure.done, true);
  assert.equal(s1Unsure.bucket, PR_FLEET_BUCKETS.ESCALATED);

  const stage0 = makeCleanEligibleEvidence();
  stage0.manualMergeEligibility = evaluateManualMergeEligibility(stage0);
  const rec = {
    key: 'Robin/waypoint#868',
    stage0,
    stages: {
      stage1: {
        ok: true,
        value: {
          verdict: 'manual_merge_candidate',
          recommended_action: 'Merge manually',
          suggested_command: 'wp pr merge 868 --repo Robin/waypoint',
        },
      },
    },
    meta: {},
  };

  const s2Reclass = resolvePrPostStage2(rec, {
    ok: true,
    value: {
      verdict: 'RECLASSIFY_NUDGE',
      critique: 'Reclassified to nudge after adversarial review.',
      refined_action: 'Arm the PR',
      refined_command: 'wp pr arm 868 --repo Robin/waypoint',
    },
  });
  assert.equal(s2Reclass.bucket, PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY);

  const s2Reject = resolvePrPostStage2(rec, {
    ok: true,
    value: {
      verdict: 'REJECT_DOWNGRADE',
      critique: 'PR is not eligible for manual merge after review.',
      counter_evidence: ['Draft-tier CI'],
    },
  });
  assert.equal(s2Reject.bucket, PR_FLEET_BUCKETS.ESCALATED);

  const s2Escalate = resolvePrPostStage2(rec, {
    ok: true,
    value: {
      verdict: 'ESCALATE',
      critique: 'Needs human decision due to reviewer disagreement.',
      counter_evidence: [],
    },
  });
  assert.equal(s2Escalate.bucket, PR_FLEET_BUCKETS.ESCALATED);

  const s2Retry = resolvePrPostStage2(
    { ...rec, stageRetries: {} },
    { ok: false, transient: true, error: 'timed out' }
  );
  assert.equal(s2Retry.done, true);
  assert.equal(s2Retry.bucket, PR_FLEET_BUCKETS.DEFERRED);
  assert.equal(s2Retry.incrementStageRetry, 'stage2');
  assert.equal(s2Retry.incrementRetry, true);

  const s2Exhausted = resolvePrPostStage2(
    { ...rec, stageRetries: { stage2: 2 } },
    { ok: false, transient: true, error: 'timed out' }
  );
  assert.equal(s2Exhausted.bucket, PR_FLEET_BUCKETS.ESCALATED);

  const recIneligible = {
    key: 'Robin/waypoint#868',
    stage0: makeCleanEligibleEvidence({
      manualMergeEligibility: { eligible: false, hardBlockers: ['open comments'], cautions: [] },
    }),
    stages: { stage1: { value: { verdict: 'manual_merge_candidate' } } },
    meta: { effectiveVerdict: 'manual_merge_candidate' },
  };
  const s3HardGate = resolvePrPostStage3(recIneligible, {
    ok: true,
    value: {
      verdict: 'APPROVE_VERDICT',
      ci_tier_confirmed: 'full_green',
      rationale: 'Approving despite eligibility being false.',
      final_action: 'Merge manually',
      final_command: 'wp pr merge 868 --repo Robin/waypoint',
    },
  });
  assert.equal(s3HardGate.bucket, PR_FLEET_BUCKETS.ESCALATED);
  assert.equal(s3HardGate.meta.hardGateRejected, true);

  const s3Reject = resolvePrPostStage3(rec, {
    ok: true,
    value: {
      verdict: 'REJECT_ESCALATE',
      ci_tier_confirmed: 'full_green',
      rationale: 'Cross-family check could not confirm the verdict.',
      final_action: '',
      final_command: '',
    },
  });
  assert.equal(s3Reject.bucket, PR_FLEET_BUCKETS.ESCALATED);
});

test('7603.27 selectDockerImage prefers pinned golang image ahead of floating tags and accepts execFn', () => {
  const cached = new Set([
    'node:24-bookworm-slim',
    'node:24-slim',
    'golang:1.27-bookworm',
    'debian:bookworm-slim',
  ]);
  const inspected = [];
  const execFn = (_bin, args) => {
    const img = args[2];
    inspected.push(img);
    if (!cached.has(img)) throw new Error('no such image');
    return '';
  };
  assert.equal(selectDockerImage({ execFn }), 'golang:1.27-bookworm');
  assert.equal(inspected.includes('node:24-bookworm-slim'), false);
  assert.equal(inspected.includes('node:24-slim'), false);

  const onlyNodes = new Set(['node:24-bookworm-slim', 'node:24-slim']);
  const selectedNode = selectDockerImage({
    execFn: (_bin, args) => {
      if (!onlyNodes.has(args[2])) throw new Error('no such image');
      return '';
    },
  });
  assert.equal(selectedNode, 'node:24-bookworm-slim');

  assert.equal(selectDockerImage({ preferredImage: 'custom:1', execFn: () => '' }), 'custom:1');
});

test('7604.2 listItems surfaces response body read failure cause for non-OK API responses', async () => {
  const tmp = makeTmpDir('pr-fleet-bodyerr-');
  try {
    const adapter = createPrFleetAdapter();
    const config = buildConfig({
      adapter: 'pr-fleet',
      adapterOpts: { repos: ['Robin/waypoint'], noFetch: true, includeCwdRepo: false },
      stateDir: path.join(tmp, 'state'),
    });
    config.env = { WAYPOINT_SERVER: 'https://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
    config.fetchImpl = async () => ({
      ok: false,
      status: 500,
      json: async () => ({}),
      text: async () => {
        throw new Error('stream exploded');
      },
    });
    await assert.rejects(
      () => adapter.listItems(config),
      (err) => /stream exploded/.test(String(err?.message || err))
    );
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('7603.28/7604.1 collectEvidence catches ECONNRESET during parallel fetches without unhandled rejections', async () => {
  const tmp = makeTmpDir('pr-fleet-net-');
  const unhandled = [];
  const onUnhandled = (reason) => unhandled.push(reason);
  process.on('unhandledRejection', onUnhandled);
  try {
    const adapter = createPrFleetAdapter();
    const config = buildConfig({
      adapter: 'pr-fleet',
      adapterOpts: { repos: ['Robin/waypoint'], noFetch: true, includeCwdRepo: false },
      stateDir: path.join(tmp, 'state'),
    });
    config.env = { WAYPOINT_SERVER: 'https://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
    config.fetchImpl = async () => {
      const err = new Error('socket hang up');
      err.code = 'ECONNRESET';
      throw err;
    };
    const listedItem = {
      id: 500,
      key: 'Robin/waypoint#500',
      repo: 'Robin/waypoint',
      project: 'Robin/waypoint',
      number: 500,
    };
    await assert.rejects(
      () => adapter.collectEvidence(listedItem, config),
      /Failed to fetch PR detail for Robin\/waypoint#500/
    );
    await new Promise((resolve) => setImmediate(resolve));
    assert.deepEqual(unhandled, []);
  } finally {
    process.off('unhandledRejection', onUnhandled);
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('7604.3 sandbox real docker run with --entrypoint "" and ro /usr/local succeeds when image is cached', (t) => {
  if (!isDockerAvailable('docker')) {
    t.skip('docker unavailable');
    return;
  }
  try {
    execFileSync('docker', ['image', 'inspect', 'node:24-bookworm-slim'], {
      stdio: 'ignore',
      timeout: 5000,
    });
  } catch {
    t.skip('node:24-bookworm-slim image unavailable');
    return;
  }
  const tmp = makeTmpDir('pr-fleet-docker-');
  const stepDir = path.join(tmp, 'step');
  const stateDir = path.join(tmp, 'state');
  fs.mkdirSync(stepDir, { recursive: true });
  fs.mkdirSync(stateDir, { recursive: true });
  let inv = null;
  try {
    inv = buildSandboxInvocation({
      image: 'node:24-bookworm-slim',
      containerName: `wp-verify-test-docker-${process.pid}-${Date.now()}`,
      innerCmd: '/bin/sh',
      innerArgs: ['-c', 'echo entrypoint-ok'],
      stepDir,
      stateDir,
      workspaceAccess: WORKSPACE_ACCESS.RO,
      hostHome: tmp,
    });
    const out = execFileSync('docker', inv.args, {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
      timeout: 60_000,
    });
    assert.match(out, /entrypoint-ok/);
  } finally {
    if (inv?.sandboxHome) cleanupSandboxHome(inv.sandboxHome);
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('c13185 rejects plaintext non-loopback http:// Waypoint servers before sending bearer token', async () => {
  assert.doesNotThrow(() => assertSafeWaypointServerUrl('https://waypoint.example.net'));
  assert.doesNotThrow(() => assertSafeWaypointServerUrl('http://127.0.0.1:8080'));
  assert.doesNotThrow(() => assertSafeWaypointServerUrl('http://localhost:8080'));
  assert.doesNotThrow(() => assertSafeWaypointServerUrl('http://[::1]:8080'));
  assert.throws(() => assertSafeWaypointServerUrl('http://waypoint.example.net'), /plaintext http:/i);
  assert.throws(() => assertSafeWaypointServerUrl('ftp://waypoint.example.net'), /plaintext ftp:/i);

  let called = 0;
  const adapter = createPrFleetAdapter();
  const cfg = buildConfig({ adapter: 'pr-fleet', adapterOpts: { repos: ['Robin/waypoint'], noFetch: true } });
  cfg.env = { WAYPOINT_SERVER: 'http://waypoint.test', WAYPOINT_TOKEN: 'secret-tok' };
  cfg.fetchImpl = async () => {
    called++;
    return { ok: true, status: 200, json: async () => ({ pulls: [] }) };
  };
  await assert.rejects(() => adapter.listItems(cfg), /plaintext http:/i);
  assert.equal(called, 0, 'fetchImpl must NEVER be invoked for plaintext non-loopback http://');
});

test('c13186 does not treat most common PR base as repository default when origin/HEAD is absent', () => {
  const tmp = makeTmpDir('pr-fleet-c13186-');
  const bareDir = path.join(tmp, 'origin.git');
  const repoDir = path.join(tmp, 'repo');
  const git = (cwd, args) =>
    execFileSync('git', ['-C', cwd, ...args], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
      env: {
        ...process.env,
        GIT_AUTHOR_NAME: 'Test',
        GIT_AUTHOR_EMAIL: 'test@example.com',
        GIT_COMMITTER_NAME: 'Test',
        GIT_COMMITTER_EMAIL: 'test@example.com',
      },
    }).trim();
  try {
    fs.mkdirSync(bareDir, { recursive: true });
    git(bareDir, ['init', '--bare', '-b', 'main']);
    fs.mkdirSync(repoDir, { recursive: true });
    git(repoDir, ['init', '-b', 'main']);
    git(repoDir, ['remote', 'add', 'origin', bareDir]);
    fs.writeFileSync(path.join(repoDir, 'README.md'), 'init\n');
    git(repoDir, ['add', '.']);
    git(repoDir, ['commit', '-m', 'init']);
    git(repoDir, ['push', '-u', 'origin', 'main']);
    git(repoDir, ['checkout', '-b', 'release']);
    fs.writeFileSync(path.join(repoDir, 'rel.txt'), 'release\n');
    git(repoDir, ['add', 'rel.txt']);
    git(repoDir, ['commit', '-m', 'release']);
    git(repoDir, ['push', 'origin', 'release']);
    git(repoDir, ['checkout', '-b', 'feat/r1']);
    fs.writeFileSync(path.join(repoDir, 'r1.txt'), 'r1\n');
    git(repoDir, ['add', 'r1.txt']);
    git(repoDir, ['commit', '-m', 'r1']);
    const sha1 = git(repoDir, ['rev-parse', 'HEAD']);
    git(repoDir, ['push', 'origin', 'feat/r1']);

    // origin/HEAD is absent and noFetch=true: must NOT select 'release', and must mark defaultBranchVerified=false.
    const pulls = [{ number: 1, repo: 'Robin/app', base_ref: 'release', head_ref: 'feat/r1', head_sha: sha1 }];
    const unverified = collectRepoGitPlumbing(repoDir, pulls, { noFetch: true });
    assert.equal(unverified.defaultBranch, 'main');
    assert.equal(unverified.defaultBranchVerified, false);

    const { stackByKey } = buildStackingAndOverlapGraph(pulls, { 'robin/app': unverified });
    assert.equal(stackByKey['Robin/app#1'].baseIsDefault, false);
    assert.equal(stackByKey['Robin/app#1'].defaultBranchVerified, false);

    // Even a PR targeting main must fail closed on manualMergeEligibility when defaultBranchVerified is false.
    const ev = makeCleanEligibleEvidence({
      stack: { defaultBranch: 'main', defaultBranchVerified: false, baseRef: 'main', baseIsDefault: true },
    });
    const elig = evaluateManualMergeEligibility(ev);
    assert.equal(elig.eligible, false);
    assert.ok(elig.hardBlockers.some((b) => /default branch.*not verified/i.test(b)));

    // With fetch enabled, ls-remote --symref origin HEAD authoritatively resolves 'main' as verified.
    const verified = collectRepoGitPlumbing(repoDir, pulls, { noFetch: false });
    assert.equal(verified.defaultBranch, 'main');
    assert.equal(verified.defaultBranchVerified, true);
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('c13192 defaultStateDirForAdapter separates colliding single-repo and project scopes', () => {
  const d1 = defaultStateDirForAdapter('/tmp/h', 'pr-fleet', { repos: ['a_b/c'] });
  const d2 = defaultStateDirForAdapter('/tmp/h', 'pr-fleet', { repos: ['a/b_c'] });
  assert.notEqual(d1, d2, 'a_b/c and a/b_c must never share a state directory');

  const dRepo = defaultStateDirForAdapter('/tmp/h', 'pr-fleet', { repos: ['project/wp'] });
  const dProj = defaultStateDirForAdapter('/tmp/h', 'pr-fleet', { project: 'wp' });
  assert.notEqual(dRepo, dProj, 'repo project/wp and project wp must never collide');

  const dProjA = defaultStateDirForAdapter('/tmp/h', 'pr-fleet', { project: 'a/b' });
  const dProjB = defaultStateDirForAdapter('/tmp/h', 'pr-fleet', { project: 'a_b' });
  assert.notEqual(dProjA, dProjB, 'distinct project keys must never collide');
});

test('c13210 citation grounding supports repo-qualified external parents everywhere and rejects spoofed repos', () => {
  const stage0 = makeCleanEligibleEvidence({
    pr: { repo: 'Robin/waypoint', number: 1, supersededBy: ['Robin/other#9'] },
    stack: {
      defaultBranch: 'main',
      baseRef: 'main',
      baseIsDefault: true,
      allParents: [],
      externalParents: ['Robin/other#2'],
      blocksPRs: [],
    },
  });

  // Standalone repo-qualified external refs succeed.
  assert.equal(
    validatePrFleetGrounding([{ source: 'Robin/other#2', detail: 'External parent PR in Robin/other' }], stage0).ok,
    true
  );
  assert.equal(
    validatePrFleetGrounding([{ source: 'Robin/other#9', detail: 'External superseding PR' }], stage0).ok,
    true
  );
  // Same-repo repo-qualified ref succeeds.
  assert.equal(
    validatePrFleetGrounding([{ source: 'Robin/waypoint#1', detail: 'Current PR in same repo' }], stage0).ok,
    true
  );
  // Subsystem-prefixed source with valid structured external parent ref succeeds.
  assert.equal(
    validatePrFleetGrounding(
      [{ source: 'stack_graph: Robin/other#2', detail: 'Blocked by cross-repo parent' }],
      stage0
    ).ok,
    true
  );

  // Bare #2 MUST fail when only Robin/other#2 is external.
  assert.equal(
    validatePrFleetGrounding([{ source: '#2', detail: 'Bare number for external PR' }], stage0).ok,
    false
  );
  // Spoofed repo prefix MUST fail even for known PR numbers (#1 and #2).
  assert.equal(
    validatePrFleetGrounding([{ source: 'fake/evil#1', detail: 'Wrong repo for same-repo PR #1' }], stage0).ok,
    false
  );
  assert.equal(
    validatePrFleetGrounding([{ source: 'fake/other#2', detail: 'Wrong repo for external PR #2' }], stage0).ok,
    false
  );
  // Subsystem-prefixed source embedding fabricated repo-qualified ref MUST fail.
  assert.equal(
    validatePrFleetGrounding(
      [{ source: 'stack_graph: waiting on fake/evil#999', detail: 'Fabricated external PR' }],
      stage0
    ).ok,
    false
  );
});

test('c13211 stacked_waiting_parent and healthy_moving with own failures are rejected across Stages 1, 2, and 3', () => {
  const failingStackedStage0 = makeCleanEligibleEvidence({
    pr: { state: 'draft', baseRef: 'feat/parent' },
    checks: { ciTier: 'failed', failedCount: 1, failedChecks: [{ name: 'ci / test', state: 'failed' }] },
    stack: { baseIsDefault: false, baseRef: 'feat/parent', baseParent: 10, allParents: [10], isStacked: true },
  });
  const s1Res = resolvePrPostStage1(
    { key: 'Robin/waypoint#11', stage0: failingStackedStage0 },
    {
      ok: true,
      value: {
        verdict: 'stacked_waiting_parent',
        summary: 'Waiting on parent PR #10 to merge first.',
        root_cause: 'Stacked on #10',
        recommended_action: 'Wait',
      },
    }
  );
  assert.equal(s1Res.bucket, PR_FLEET_BUCKETS.ESCALATED);
  assert.equal(s1Res.meta?.consistencyRejected, true);

  const s2Res = resolvePrPostStage2(
    {
      key: 'Robin/waypoint#11',
      stage0: failingStackedStage0,
      stages: { stage1: { ok: true, value: { verdict: 'stacked_waiting_parent', summary: 'Waiting on parent.' } } },
    },
    { ok: true, value: { verdict: 'APPROVE', critique: 'Approved stacked wait.' } }
  );
  assert.equal(s2Res.bucket, PR_FLEET_BUCKETS.ESCALATED);

  const s3Res = resolvePrPostStage3(
    {
      key: 'Robin/waypoint#11',
      stage0: failingStackedStage0,
      stages: { stage1: { ok: true, value: { verdict: 'stacked_waiting_parent' } } },
      meta: { effectiveVerdict: 'stacked_waiting_parent' },
    },
    { ok: true, value: { verdict: 'APPROVE_VERDICT', ci_tier_confirmed: 'failed', rationale: 'Approved stacked.' } }
  );
  assert.equal(s3Res.bucket, PR_FLEET_BUCKETS.ESCALATED);

  // Active non-stack hold also counts as own failure.
  const heldStage0 = makeCleanEligibleEvidence({
    stack: { baseIsDefault: false, baseRef: 'feat/parent', baseParent: 10, allParents: [10], isStacked: true },
    holds: [{ what: 'audit #999 failed' }],
  });
  assert.equal(hasOwnPrFailure(heldStage0, { allowStackWait: true }), true);
  assert.equal(
    resolvePrPostStage1(
      { key: 'Robin/waypoint#11', stage0: heldStage0 },
      { ok: true, value: { verdict: 'stacked_waiting_parent', summary: 'Waiting on parent PR #10.' } }
    ).bucket,
    PR_FLEET_BUCKETS.ESCALATED
  );
});

test('c13191 --deep invalidates prior Stage 0 short-circuits and c13212 refreshes live readiness before retaining verified_manual_merge', async () => {
  const tmp = makeTmpDir('pr-fleet-reconcile-');
  const stateDir = path.join(tmp, 'state');
  const bareDir = path.join(tmp, 'origin.git');
  const projectsDir = path.join(tmp, 'projects');
  const repoDir = path.join(projectsDir, 'Robin', 'app');
  const git = (cwd, args) =>
    execFileSync('git', ['-C', cwd, ...args], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
      env: {
        ...process.env,
        GIT_AUTHOR_NAME: 'Test',
        GIT_AUTHOR_EMAIL: 'test@example.com',
        GIT_COMMITTER_NAME: 'Test',
        GIT_COMMITTER_EMAIL: 'test@example.com',
      },
    }).trim();

  try {
    fs.mkdirSync(bareDir, { recursive: true });
    git(bareDir, ['init', '--bare', '-b', 'main']);
    fs.mkdirSync(repoDir, { recursive: true });
    git(repoDir, ['init', '-b', 'main']);
    git(repoDir, ['remote', 'add', 'origin', bareDir]);
    fs.writeFileSync(path.join(repoDir, 'a.txt'), 'main\n');
    git(repoDir, ['add', '.']);
    git(repoDir, ['commit', '-m', 'init']);
    git(repoDir, ['push', '-u', 'origin', 'main']);
    git(repoDir, ['symbolic-ref', 'refs/remotes/origin/HEAD', 'refs/remotes/origin/main']);
    git(repoDir, ['checkout', '-b', 'feat/p1']);
    fs.writeFileSync(path.join(repoDir, 'p1.txt'), 'p1\n');
    git(repoDir, ['add', 'p1.txt']);
    git(repoDir, ['commit', '-m', 'p1']);
    const sha1 = git(repoDir, ['rev-parse', 'HEAD']);
    git(repoDir, ['push', 'origin', 'feat/p1']);
    git(repoDir, ['checkout', '-b', 'feat/p2']);
    fs.writeFileSync(path.join(repoDir, 'p2.txt'), 'p2\n');
    git(repoDir, ['add', 'p2.txt']);
    git(repoDir, ['commit', '-m', 'p2']);
    const sha2 = git(repoDir, ['rev-parse', 'HEAD']);
    git(repoDir, ['push', 'origin', 'feat/p2']);
    git(repoDir, ['remote', 'set-url', 'origin', 'git@git.example.net:Robin/app.git']);

    let policyBlockerActive = false;
    let readinessCallsFor1 = 0;

    const mockFetch = async (url) => {
      const u = new URL(url);
      const respond = (body) => ({
        ok: true,
        status: 200,
        json: async () => body,
        text: async () => JSON.stringify(body),
      });
      if (u.pathname === '/api/v1/pulls') {
        return respond({
          pulls: [
            {
              id: 101,
              repo: 'Robin/app',
              number: 1,
              title: 'Parent PR',
              state: 'open',
              armed: true,
              ci: 'passed',
              base_ref: 'main',
              head_ref: 'feat/p1',
              head_sha: sha1,
              last_activity: '2027-01-01T14:00:00Z',
              pushes: 1,
            },
            {
              id: 102,
              repo: 'Robin/app',
              number: 2,
              title: 'Stacked child PR',
              state: 'draft',
              armed: true,
              ci: 'passed',
              base_ref: 'feat/p1',
              head_ref: 'feat/p2',
              head_sha: sha2,
              last_activity: '2027-01-01T14:00:00Z',
              pushes: 1,
            },
          ],
        });
      }
      if (u.pathname === '/api/v1/pulls/101') {
        return respond({
          id: 101,
          repo: 'Robin/app',
          number: 1,
          title: 'Parent PR',
          state: 'open',
          armed: true,
          ci: 'passed',
          base_ref: 'main',
          head_ref: 'feat/p1',
          head_sha: sha1,
          shipping: { mergeable: true, checks: [{ name: 'ci / test', state: 'success', description: 'ok' }] },
        });
      }
      if (u.pathname === '/api/v1/pulls/101/readiness') {
        readinessCallsFor1++;
        return respond(
          policyBlockerActive
            ? { ready: false, reasons: ['required check "ci / security" has not run'], notes: [] }
            : { ready: true, reasons: [], notes: [] }
        );
      }
      if (u.pathname === '/api/v1/pulls/102') {
        return respond({
          id: 102,
          repo: 'Robin/app',
          number: 2,
          title: 'Stacked child PR',
          state: 'draft',
          armed: true,
          ci: 'passed',
          base_ref: 'feat/p1',
          head_ref: 'feat/p2',
          head_sha: sha2,
          shipping: { mergeable: true, checks: [{ name: 'ci / test', state: 'success', description: 'ok' }] },
        });
      }
      if (u.pathname === '/api/v1/pulls/102/readiness') {
        return respond({ ready: false, reasons: ['merges after #1, which it is stacked on'], notes: [] });
      }
      if (u.pathname.endsWith('/todo')) return respond({ checks: [], conflict: false, comments: [], findings: [] });
      if (u.pathname.endsWith('/babysit')) return respond({ babysit: { active: true, state: 'watching', round: 1, rounds: [] } });
      if (u.pathname.endsWith('/overlaps')) return respond([]);
      if (u.pathname.endsWith('/churn')) return respond({ hold_active: false, report: { tripped: false } });
      return respond({});
    };

    const makeStageRunner = (calls) => async ({ title, validate }) => {
      const dashIdx = String(title || '').indexOf('-');
      const stage = dashIdx > 0 ? String(title).slice(0, dashIdx) : String(title || '');
      const itemKey = dashIdx > 0 ? String(title).slice(dashIdx + 1) : '';
      calls.push(`${itemKey}:${stage}`);
      let raw;
      if (itemKey === 'Robin/app#2') {
        raw = {
          final: true,
          verdict: 'blocked_waiting_external',
          confidence: 'high',
          ci_tier: 'draft_green',
          root_cause: 'Deep run verified PR #2 waits on #1.',
          recommended_action: 'Wait for #1',
          summary: 'Deep verification confirmed PR #2 is cleanly waiting on #1.',
          evidence: [{ source: 'evidence.json', detail: 'Stacked on #1 with no own failures' }],
        };
      } else if (stage === 'stage1') {
        raw = {
          final: true,
          verdict: 'manual_merge_candidate',
          confidence: 'high',
          ci_tier: 'full_green',
          root_cause: 'Clean PR ready to merge manually.',
          unblock_impact: 'Unblocks stacked child #2',
          recommended_action: 'Merge #1',
          suggested_command: 'wp pr merge 1 --repo Robin/app',
          summary: 'PR #1 is full_green and unblocks stacked PR #2.',
          evidence: [{ source: 'evidence.json', detail: 'Full green CI and zero blockers' }],
        };
      } else if (stage === 'stage2') {
        raw = {
          final: true,
          verdict: 'APPROVE',
          confidence: 'high',
          hard_gates_verified: true,
          critique: 'All hard gates verified clean on PR #1.',
          evidence: [{ source: 'evidence.json', detail: 'All hard gates pass' }],
        };
      } else {
        raw = {
          final: true,
          verdict: 'APPROVE_VERDICT',
          confidence: 'high',
          ci_tier_confirmed: 'full_green',
          rationale: 'Cross-family verifier confirms PR #1 is safe to merge.',
          evidence: [{ source: 'evidence.json', detail: 'Verified clean merge candidate' }],
        };
      }
      return { ok: true, value: validate(raw).value, model: `mock/${stage}`, durationMs: 5 };
    };

    // Run 1: PR #1 -> verified_manual_merge, PR #2 -> Stage 0 short-circuit stacked_waiting_parent.
    const calls1 = [];
    const cfg1 = buildConfig({
      adapter: 'pr-fleet',
      adapterOpts: { repos: ['Robin/app'], noFetch: true, includeCwdRepo: false },
      stateDir,
      projectsRoot: projectsDir,
    });
    cfg1.env = { WAYPOINT_SERVER: 'https://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
    cfg1.fetchImpl = mockFetch;
    const run1 = await runVerifyLoop({ config: cfg1, adapter: createPrFleetAdapter(), runStageFn: makeStageRunner(calls1), log: () => {} });
    assert.equal(run1.state.items['Robin/app#1'].bucket, PR_FLEET_BUCKETS.VERIFIED_MANUAL_MERGE);
    assert.equal(run1.state.items['Robin/app#2'].bucket, PR_FLEET_BUCKETS.STACKED_WAITING_PARENT);
    assert.deepEqual(calls1, ['Robin/app#1:stage1', 'Robin/app#1:stage2', 'Robin/app#1:stage3']);

    // Run 2 (--deep, unchanged PR metadata, unchanged policy): PR #2 short-circuit MUST be invalidated & sent to Stage 1!
    const calls2 = [];
    const cfg2 = buildConfig({
      adapter: 'pr-fleet',
      adapterOpts: { repos: ['Robin/app'], noFetch: true, deep: true, includeCwdRepo: false },
      stateDir,
      projectsRoot: projectsDir,
    });
    cfg2.env = { WAYPOINT_SERVER: 'https://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
    cfg2.fetchImpl = mockFetch;
    const run2 = await runVerifyLoop({ config: cfg2, adapter: createPrFleetAdapter(), runStageFn: makeStageRunner(calls2), log: () => {} });
    assert.equal(run2.state.items['Robin/app#1'].bucket, PR_FLEET_BUCKETS.VERIFIED_MANUAL_MERGE);
    assert.equal(run2.state.items['Robin/app#2'].bucket, PR_FLEET_BUCKETS.BLOCKED_WAITING);
    assert.deepEqual(calls2, ['Robin/app#2:stage1'], '--deep must re-run previously short-circuited PR #2 without --fresh');

    // Run 3 (c13212): Repo owner adds a required check to policy -> /readiness changes while /api/v1/pulls is identical!
    policyBlockerActive = true;
    const beforeCalls = readinessCallsFor1;
    const cfg3 = buildConfig({
      adapter: 'pr-fleet',
      adapterOpts: { repos: ['Robin/app'], noFetch: true, includeCwdRepo: false },
      stateDir,
      projectsRoot: projectsDir,
    });
    cfg3.env = { WAYPOINT_SERVER: 'https://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
    cfg3.fetchImpl = mockFetch;
    const run3 = await runVerifyLoop({ config: cfg3, adapter: createPrFleetAdapter(), stage0Only: true, log: () => {} });
    assert.ok(readinessCallsFor1 > beforeCalls, 'rerun must refresh live /readiness for retained verified PR');
    assert.notEqual(
      run3.state.items['Robin/app#1'].bucket,
      PR_FLEET_BUCKETS.VERIFIED_MANUAL_MERGE,
      'new readiness policy blocker MUST invalidate stale verified_manual_merge'
    );
    assert.equal(run3.state.items['Robin/app#1'].stage0.manualMergeEligibility.eligible, false);
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('c13213 collectEvidence invalidates cached empty-diff/git proof when detail.head_sha advances past listItems', async () => {
  const tmp = makeTmpDir('pr-fleet-c13213-');
  const bareDir = path.join(tmp, 'origin.git');
  const projectsDir = path.join(tmp, 'projects');
  const repoDir = path.join(projectsDir, 'Robin', 'app');
  const git = (cwd, args) =>
    execFileSync('git', ['-C', cwd, ...args], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
      env: {
        ...process.env,
        GIT_AUTHOR_NAME: 'Test',
        GIT_AUTHOR_EMAIL: 'test@example.com',
        GIT_COMMITTER_NAME: 'Test',
        GIT_COMMITTER_EMAIL: 'test@example.com',
      },
    }).trim();

  try {
    fs.mkdirSync(bareDir, { recursive: true });
    git(bareDir, ['init', '--bare', '-b', 'main']);
    fs.mkdirSync(repoDir, { recursive: true });
    git(repoDir, ['init', '-b', 'main']);
    git(repoDir, ['remote', 'add', 'origin', bareDir]);
    fs.writeFileSync(path.join(repoDir, 'a.txt'), 'main\n');
    git(repoDir, ['add', '.']);
    git(repoDir, ['commit', '-m', 'init']);
    git(repoDir, ['push', '-u', 'origin', 'main']);
    git(repoDir, ['symbolic-ref', 'refs/remotes/origin/HEAD', 'refs/remotes/origin/main']);
    // Branch head A is identical to origin/main (0 diff -> emptyDiffVsDefault=true during listItems).
    git(repoDir, ['checkout', '-b', 'feat/race']);
    const shaA = git(repoDir, ['rev-parse', 'HEAD']);
    git(repoDir, ['push', 'origin', 'feat/race']);
    git(repoDir, ['remote', 'set-url', 'origin', 'git@git.example.net:Robin/app.git']);
    const shaB = 'b'.repeat(40); // PR advanced to unfetched head B before collectEvidence!

    const mockFetch = async (url) => {
      const u = new URL(url);
      const respond = (body) => ({ ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) });
      if (u.pathname === '/api/v1/pulls') {
        return respond({
          pulls: [
            {
              id: 55,
              repo: 'Robin/app',
              number: 55,
              title: 'Raced PR',
              state: 'open',
              armed: true,
              ci: 'passed',
              base_ref: 'main',
              head_ref: 'feat/race',
              head_sha: shaA,
            },
          ],
        });
      }
      if (u.pathname === '/api/v1/pulls/55') {
        return respond({
          id: 55,
          repo: 'Robin/app',
          number: 55,
          title: 'Raced PR',
          state: 'open',
          armed: true,
          ci: 'passed',
          base_ref: 'feat/other-parent', // also retargeted!
          head_ref: 'feat/race',
          head_sha: shaB,
          shipping: { mergeable: true, checks: [{ name: 'ci / test', state: 'success', description: 'ok' }] },
        });
      }
      if (u.pathname.endsWith('/readiness')) return respond({ ready: true, reasons: [], notes: [] });
      if (u.pathname.endsWith('/todo')) return respond({ checks: [], conflict: false, comments: [], findings: [] });
      if (u.pathname.endsWith('/babysit')) return respond({ babysit: null });
      if (u.pathname.endsWith('/overlaps')) return respond([]);
      if (u.pathname.endsWith('/churn')) return respond({ hold_active: false, report: { tripped: false } });
      return respond({});
    };

    const adapter = createPrFleetAdapter();
    const cfg = buildConfig({
      adapter: 'pr-fleet',
      adapterOpts: { repos: ['Robin/app'], noFetch: true, includeCwdRepo: false },
      projectsRoot: projectsDir,
    });
    cfg.env = { WAYPOINT_SERVER: 'https://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
    cfg.fetchImpl = mockFetch;

    const listed = await adapter.listItems(cfg);
    assert.equal(listed.length, 1);
    const ev = await adapter.collectEvidence(listed[0], cfg);

    assert.equal(ev.pr.headSha, shaB);
    assert.equal(ev.git.expectedHeadSha, shaB);
    assert.equal(ev.git.resolvedSha, shaA);
    assert.equal(ev.git.refMatchesHeadSha, false, 'stale cached head A must not match fresh head B');
    assert.equal(ev.git.emptyDiffVsDefault, false, 'stale empty-diff proof must be invalidated');
    assert.equal(ev.git.mergeDefault.status, 'unknown', 'stale merge-tree proof must fail closed');
    assert.notEqual(ev.ruleId, 'rule1_already_on_main', 'head B must NEVER short-circuit as already landed');
    assert.equal(ev.stack.baseRef, 'feat/other-parent');
    assert.equal(ev.stack.baseIsDefault, false, 'retargeted detail.base_ref must update baseIsDefault');
    assert.equal(ev.manualMergeEligibility.eligible, false);
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('c13193/c13194/c13195/c13196/c13197 fresh reset artifacts, wrapper exit codes, ci_tier casing, unnamed todo checks, and double-dot filenames', () => {
  // c13193: resetStateDirForFreshRun removes apply-actions.sh, worker.log, and worker.pid too.
  const tmpState = makeTmpDir('pr-fleet-c13193-');
  try {
    for (const f of ['state.json', 'fleet-snapshot.json', 'apply-actions.sh', 'worker.log', 'worker.pid']) {
      fs.writeFileSync(path.join(tmpState, f), 'stale');
    }
    resetStateDirForFreshRun(tmpState);
    for (const f of ['state.json', 'fleet-snapshot.json', 'apply-actions.sh', 'worker.log', 'worker.pid']) {
      assert.equal(fs.existsSync(path.join(tmpState, f)), false, `${f} should be removed on --fresh`);
    }
  } finally {
    fs.rmSync(tmpState, { recursive: true, force: true });
  }

  // c13194: resolveSpawnExit reports signal and launch error instead of silently returning 1.
  let errBuf = '';
  const fakeStderr = { write: (s) => { errBuf += s; } };
  assert.equal(resolveSpawnExit({ status: 0 }, { stderr: fakeStderr }), 0);
  assert.equal(resolveSpawnExit({ status: 2 }, { stderr: fakeStderr }), 2);
  errBuf = '';
  const sigCode = resolveSpawnExit({ status: null, signal: 'SIGTERM' }, { stderr: fakeStderr });
  assert.equal(sigCode, 128 + os.constants.signals.SIGTERM);
  assert.match(errBuf, /SIGTERM/);
  errBuf = '';
  const errCode = resolveSpawnExit({ status: null, error: new Error('ENOENT') }, { cliPath: 'cli.mjs', stderr: fakeStderr });
  assert.equal(errCode, 1);
  assert.match(errBuf, /ENOENT/);

  // c13195: case-insensitive ci_tier / ci_tier_confirmed in Stage 1 and Stage 3 grounding.
  const s0 = makeCleanEligibleEvidence({ checks: { ciTier: 'full_green' } });
  assert.equal(
    validatePrStage1Grounding(
      { ci_tier: 'Full_Green', verdict: 'nudge_actionable', evidence: [{ source: 'evidence.json', detail: 'ok check' }] },
      s0
    ).ok,
    true
  );
  assert.equal(
    validatePrStage3Grounding(
      { ci_tier_confirmed: 'Full_Green', evidence: [{ source: 'evidence.json', detail: 'ok check' }] },
      s0
    ).ok,
    true
  );

  // c13196: unnamed todo check row without state is still counted as a failure.
  const unnamedTodo = classifyChecks(
    { state: 'open', ci: 'passed', shipping: { checks: [{ name: 'ci / test', state: 'success', description: 'ok' }] } },
    { checks: [{}] }
  );
  assert.equal(unnamedTodo.ciTier, 'failed');
  assert.equal(unnamedTodo.failedCount, 1);

  // c13197: double-dot inside a filename is allowed while '..' traversal segments stay rejected.
  const s0File = makeCleanEligibleEvidence({
    git: { changedFiles: ['web/src/Component..test.tsx'] },
  });
  assert.equal(
    validatePrFleetGrounding(
      [{ source: 'web/src/Component..test.tsx', detail: 'Legitimate filename containing double dot' }],
      s0File
    ).ok,
    true
  );
  for (const badPath of ['../etc/passwd', 'a/../../etc/passwd', 'a/..', '..']) {
    assert.equal(
      validatePrFleetGrounding([{ source: badPath, detail: 'Traversal path' }], s0File).ok,
      false,
      `traversal path ${badPath} must be rejected`
    );
  }
});

test('7602.22/23/24/26/27 coverage: Rule 2 own-failure terms, mergeability branches, readiness blockers, Stage 1-3 retries, and all low-confidence downgrades', () => {
  // 7602.22: every Rule 2 own-failure term blocks stacked short-circuit.
  const makeStacked = (over = {}) => {
    const base = makeCleanEligibleEvidence({
      pr: { state: 'draft', baseRef: 'feat/p', ciUrgent: false },
      checks: { ciTier: 'draft_green', failedCount: 0, pendingCount: 0 },
      stack: { baseIsDefault: false, baseRef: 'feat/p', baseParent: 10, allParents: [10], isStacked: true },
      mergeLine: { isFrontOfLine: false, wait: 'merges after #10' },
      readiness: { ready: false, reasons: ['merges after #10'] },
    });
    return {
      ...base,
      ...over,
      openItems: { ...base.openItems, ...(over.openItems || {}) },
      churn: { ...base.churn, ...(over.churn || {}) },
      git: { ...base.git, ...(over.git || {}) },
    };
  };
  for (const [label, over] of [
    ['todoComments', { openItems: { todoCommentsCount: 1 } }],
    ['blockingFindings', { openItems: { blockingOpenFindingsCount: 1 } }],
    ['churnHold', { churn: { holdActive: true } }],
    ['churnTripped', { churn: { tripped: true } }],
    ['mergeDefaultConflict', { git: { mergeDefault: { status: 'conflict', conflictFiles: ['x.go'] } } }],
  ]) {
    assert.equal(evaluatePrStage0(makeStacked(over)).shortCircuit, false, `Rule 2 must not short-circuit on ${label}`);
  }

  // 7602.23: all 3 mergeability branches in evaluateManualMergeEligibility.
  assert.equal(evaluateManualMergeEligibility(makeCleanEligibleEvidence({ pr: { mergeable: false } })).eligible, false);
  assert.equal(evaluateManualMergeEligibility(makeCleanEligibleEvidence({ todo: { conflict: true } })).eligible, false);
  assert.equal(
    evaluateManualMergeEligibility(
      makeCleanEligibleEvidence({ git: { mergeDefault: { status: 'unknown', conflictFiles: [] } } })
    ).eligible,
    false
  );

  // 7602.24: readiness blockers for review comments and merge conflicts.
  const reviewBlocker = evaluateManualMergeEligibility(
    makeCleanEligibleEvidence({ readiness: { ready: false, reasons: ['2 review comments not dealt with'] } })
  );
  assert.equal(reviewBlocker.eligible, false);
  const conflictBlocker = evaluateManualMergeEligibility(
    makeCleanEligibleEvidence({ readiness: { ready: false, reasons: ['has merge conflicts with main'] } })
  );
  assert.equal(conflictBlocker.eligible, false);

  // 7602.26: Stage 1 and Stage 3 transient retry + exhaustion (Stage 2 already in 7603.16).
  const baseRec = { key: 'Robin/app#1', stage0: makeCleanEligibleEvidence(), stages: { stage1: { value: { verdict: 'nudge_actionable' } } }, meta: { effectiveVerdict: 'nudge_actionable' } };
  assert.equal(resolvePrPostStage1({ ...baseRec, stageRetries: {} }, { ok: false, transient: true, error: 'timeout' }).bucket, PR_FLEET_BUCKETS.DEFERRED);
  assert.equal(resolvePrPostStage1({ ...baseRec, stageRetries: { stage1: 2 } }, { ok: false, transient: true, error: 'timeout' }).bucket, PR_FLEET_BUCKETS.ESCALATED);
  assert.equal(resolvePrPostStage3({ ...baseRec, stageRetries: {} }, { ok: false, transient: true, error: 'timeout' }).bucket, PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY);
  assert.equal(resolvePrPostStage3({ ...baseRec, stageRetries: { stage3: 2 } }, { ok: false, transient: true, error: 'timeout' }).bucket, PR_FLEET_BUCKETS.ESCALATED);

  // 7602.27: ALL low-confidence downgrade entries across Stages 1, 2, and 3.
  for (const v of ['overlap_or_superseded', 'needs_architectural_diagnosis']) {
    const r = validatePrStage1Output({
      final: true,
      verdict: v,
      confidence: 'low',
      ci_tier: 'full_green',
      root_cause: 'Uncertain diagnosis needing verification',
      recommended_action: 'Inspect manually',
      summary: 'Low-confidence high-impact verdict should downgrade to unsure_escalate.',
      evidence: [{ source: 'evidence.json', detail: 'Partial signal only' }],
    });
    assert.equal(r.ok, true);
    assert.equal(r.value.verdict, 'unsure_escalate');
    assert.equal(r.value.downgraded_from_low_confidence, true);
  }
  for (const v of ['APPROVE', 'RECLASSIFY_NUDGE']) {
    const r = validatePrStage2Output({
      final: true,
      verdict: v,
      confidence: 'low',
      hard_gates_verified: true,
      critique: 'Low-confidence Stage 2 decision should downgrade to ESCALATE.',
      evidence: [{ source: 'evidence.json', detail: 'Uncertain check' }],
    });
    assert.equal(r.ok, true);
    assert.equal(r.value.verdict, 'ESCALATE');
    assert.equal(r.value.downgraded_from_low_confidence, true);
  }
  for (const v of ['APPROVE_VERDICT', 'DOWNGRADE_TO_NUDGE']) {
    const r = validatePrStage3Output({
      final: true,
      verdict: v,
      confidence: 'low',
      ci_tier_confirmed: 'full_green',
      rationale: 'Low-confidence Stage 3 decision should downgrade to REJECT_ESCALATE.',
      evidence: [{ source: 'evidence.json', detail: 'Uncertain cross-family check' }],
    });
    assert.equal(r.ok, true);
    assert.equal(r.value.verdict, 'REJECT_ESCALATE');
    assert.equal(r.value.downgraded_from_low_confidence, true);
  }
});

test('7660.1 reconcileState refreshes cached stage0 on pending items before --run promotes them', async () => {
  const tmp = makeTmpDir('pr-fleet-7660-1-');
  const stateDir = path.join(tmp, 'state');
  const bareDir = path.join(tmp, 'origin.git');
  const projectsDir = path.join(tmp, 'projects');
  const repoDir = path.join(projectsDir, 'Robin', 'app');
  const git = (cwd, args) =>
    execFileSync('git', ['-C', cwd, ...args], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
      env: {
        ...process.env,
        GIT_AUTHOR_NAME: 'Test',
        GIT_AUTHOR_EMAIL: 't@example.com',
        GIT_COMMITTER_NAME: 'Test',
        GIT_COMMITTER_EMAIL: 't@example.com',
      },
    }).trim();
  try {
    fs.mkdirSync(bareDir, { recursive: true });
    fs.mkdirSync(repoDir, { recursive: true });
    git(bareDir, ['init', '--bare', '-b', 'main']);
    git(repoDir, ['init', '-b', 'main']);
    git(repoDir, ['remote', 'add', 'origin', bareDir]);
    fs.writeFileSync(path.join(repoDir, 'a.txt'), 'base\n');
    git(repoDir, ['add', '.']);
    git(repoDir, ['commit', '-m', 'init']);
    git(repoDir, ['push', '-u', 'origin', 'main']);
    git(repoDir, ['checkout', '-b', 'feat/p1']);
    fs.writeFileSync(path.join(repoDir, 'p1.txt'), 'p1\n');
    git(repoDir, ['add', '.']);
    git(repoDir, ['commit', '-m', 'p1']);
    git(repoDir, ['push', 'origin', 'feat/p1']);
    const p1Sha = git(repoDir, ['rev-parse', 'HEAD']);
    git(repoDir, ['checkout', 'main']);
    git(repoDir, ['fetch', 'origin']);
    git(repoDir, ['symbolic-ref', 'refs/remotes/origin/HEAD', 'refs/remotes/origin/main']);
    git(repoDir, ['remote', 'set-url', 'origin', 'git@git.example.net:Robin/app.git']);

    let policyBlocker = false;
    let readinessCalls = 0;
    const pullSummary = {
      id: 101,
      repo: 'Robin/app',
      number: 1,
      title: 'Clean PR #1',
      url: 'https://git.example.test/Robin/app/pulls/1',
      state: 'open',
      armed: true,
      ci: 'passed',
      base_ref: 'main',
      head_ref: 'feat/p1',
      head_sha: p1Sha,
      pushes: 1,
      hours_open: 2,
      last_activity: new Date().toISOString(),
    };
    const mockFetch = async (url) => {
      const u = new URL(url);
      const respond = (obj) => ({
        ok: true,
        status: 200,
        json: async () => obj,
        text: async () => JSON.stringify(obj),
      });
      if (u.pathname === '/api/v1/pulls') return respond({ pulls: [pullSummary] });
      if (u.pathname === '/api/v1/ci/doctor') return respond({ verdict: 'ok', lines: [] });
      if (u.pathname === '/api/v1/ci') return respond({ hosts: [], queued: [] });
      if (u.pathname === '/api/v1/ci/line') return respond({ lines: [] });
      if (u.pathname === '/api/v1/babysit/rounds') return respond({ days: 7, classed: 0, class: {} });
      if (u.pathname === '/api/v1/pulls/101') {
        return respond({
          ...pullSummary,
          shipping: {
            mergeable: true,
            checks: [{ name: 'ci / test', state: 'success', description: 'ok' }],
            findings: [],
            gate: { enabled: true, state: 'success', sha: p1Sha, open: 0 },
            holds: [],
          },
        });
      }
      if (u.pathname === '/api/v1/pulls/101/readiness') {
        readinessCalls++;
        return respond(
          policyBlocker
            ? { ready: false, reasons: ['required check "ci / security" has not run'], notes: [] }
            : { ready: true, reasons: [], notes: [] }
        );
      }
      if (u.pathname === '/api/v1/pulls/101/todo') return respond({ checks: [], conflict: false, comments: [], findings: [] });
      if (u.pathname === '/api/v1/pulls/101/babysit') return respond({ babysit: { active: false, state: 'stopped', round: 0, rounds: [] } });
      if (u.pathname === '/api/v1/pulls/101/overlaps') return respond([]);
      if (u.pathname === '/api/v1/pulls/101/churn') return respond({ hold_active: false, report: { tripped: false } });
      return respond({});
    };

    const mkCfg = () => {
      const c = buildConfig({
        adapter: 'pr-fleet',
        adapterOpts: { repos: ['Robin/app'], noFetch: true, includeCwdRepo: false },
        stateDir,
        projectsRoot: projectsDir,
      });
      c.env = { WAYPOINT_SERVER: 'https://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
      c.fetchImpl = mockFetch;
      return c;
    };

    // Step 1: --stage0-only leaves PR #1 in pending with eligible=true.
    const r1 = await runVerifyLoop({ config: mkCfg(), adapter: createPrFleetAdapter(), stage0Only: true, log: () => {} });
    assert.equal(r1.state.items['Robin/app#1'].bucket, PR_FLEET_BUCKETS.PENDING);
    assert.equal(r1.state.items['Robin/app#1'].stage0.manualMergeEligibility.eligible, true);
    const callsAfterStep1 = readinessCalls;

    // Step 2: Repo policy adds a required check while /api/v1/pulls stays unchanged; --run runs next.
    policyBlocker = true;
    const mockStageRunner = async ({ title, validate }) => {
      const stage = String(title || '').split('-')[0];
      if (stage === 'stage1') {
        const raw = {
          final: true,
          verdict: 'manual_merge_candidate',
          confidence: 'high',
          ci_tier: 'full_green',
          root_cause: 'Attempting promotion against potentially stale stage0.',
          unblock_impact: 'Standalone clean PR ready to merge.',
          recommended_action: 'Merge #1',
          suggested_command: 'wp pr merge 1 --repo Robin/app',
          summary: 'Proposing manual_merge_candidate to verify Stage 0 refresh blocks promotion.',
          evidence: [{ source: 'evidence.json', detail: 'Checking refreshed readiness state' }],
        };
        return { ok: true, value: validate(raw).value, model: 'mock/s1', durationMs: 5 };
      }
      throw new Error(`Unexpected stage ${stage} on blocked PR`);
    };
    const r2 = await runVerifyLoop({
      config: mkCfg(),
      adapter: createPrFleetAdapter(),
      stage0Only: false,
      runStageFn: mockStageRunner,
      log: () => {},
    });
    assert.ok(readinessCalls > callsAfterStep1, '--run must refresh /readiness for pending items with cached stage0');
    assert.equal(r2.state.items['Robin/app#1'].stage0.manualMergeEligibility.eligible, false);
    assert.notEqual(r2.state.items['Robin/app#1'].bucket, PR_FLEET_BUCKETS.VERIFIED_MANUAL_MERGE);
    assert.equal(r2.state.items['Robin/app#1'].bucket, PR_FLEET_BUCKETS.ESCALATED);
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('7660.2/7602.1 critical front-of-line and ciUrgent PRs ALWAYS require Stage 3 cross-family verification', () => {
  for (const [label, stage0Over] of [
    ['front-of-line', { mergeLine: { isFrontOfLine: true }, pr: { ciUrgent: false } }],
    ['ciUrgent', { mergeLine: { isFrontOfLine: false }, pr: { ciUrgent: true } }],
  ]) {
    const rec = {
      key: 'Robin/waypoint#868',
      stage0: makeCleanEligibleEvidence(stage0Over),
      stages: {
        stage1: {
          ok: true,
          value: {
            verdict: 'blocked_waiting_external',
            summary: 'Waiting on external check or quota.',
            recommended_action: 'Wait for external blocker',
            suggested_command: '',
          },
        },
      },
      meta: {},
    };
    const res = resolvePrPostStage2(rec, {
      ok: true,
      value: {
        verdict: 'APPROVE',
        hard_gates_verified: true,
        critique: 'Confirmed waiting on external check.',
      },
    });
    assert.equal(res.done, false, `${label}: critical PR must not skip Stage 3`);
    assert.equal(res.bucket, PR_FLEET_BUCKETS.PENDING_CROSS_VERIFY, `${label}: must enter pending_cross_verify`);
    assert.equal(res.meta.effectiveVerdict, 'blocked_waiting_external');
  }
});

test('7660.3/7602.2 strict structured grounding rejects subsystem suffix/prose/fabricated-token bypasses', () => {
  const tmpRepo = makeTmpDir('pr-fleet-7660-3-');
  try {
    fs.mkdirSync(path.join(tmpRepo, 'internal'), { recursive: true });
    fs.writeFileSync(path.join(tmpRepo, 'internal', 'real.go'), 'package internal\n');
    const stage0 = makeCleanEligibleEvidence({
      readOnlyRepos: [tmpRepo],
      openItems: {
        todoComments: [{ id: 'c101', author: 'rev', path: 'internal/real.go', line: 1, excerpt: 'note' }],
        todoFindings: [{ id: '7601.1', severity: 'high', path: 'internal/real.go', line: 1, title: 'issue' }],
      },
      stack: {
        defaultBranch: 'main',
        baseRef: 'main',
        baseIsDefault: true,
        allParents: [],
        externalParents: ['Robin/other#2'],
        blocksPRs: [],
      },
    });

    // Valid strictly structured sources MUST pass.
    const validSources = [
      'evidence.json',
      'evidence.json: checks.ciTier',
      'checks',
      'checks: ci / backend',
      'todo: c101',
      'todo: 7601.1',
      'git_diff: internal/real.go',
      'git_diff: Robin/waypoint#868',
      'stack_graph: Robin/other#2',
      'Robin/other#2',
      'ci_doctor',
      '72e1f67',
    ];
    for (const src of validSources) {
      const r = validatePrFleetGrounding([{ source: src, detail: 'Valid structured citation' }], stage0);
      assert.equal(r.ok, true, `expected valid source "${src}" to pass, got: ${r.error}`);
    }

    // Fabricated paths, suffix bypasses, unvalidated prose, and invented tokens MUST fail.
    const invalidSources = [
      'fake/nonexistent/checks',
      '/bogus/readiness',
      '../../x/checks',
      'internal/guard',
      'guard.go',
      'checks.yml',
      'guard: invented claim',
      'checks: fabricated review',
      'todo: c999999',
      'todo: c999999 fake.go',
      'checks: 9999.1',
      'git_diff: deadbeef',
      'git_diff: fake.go',
      'checks.fake_gate',
      'evidence.json: checks.fake_gate',
      'evidence.json: __proto__.toString',
    ];
    for (const src of invalidSources) {
      const r = validatePrFleetGrounding([{ source: src, detail: 'Fabricated citation must fail' }], stage0);
      assert.equal(r.ok, false, `fabricated source "${src}" MUST be rejected`);
    }
  } finally {
    fs.rmSync(tmpRepo, { recursive: true, force: true });
  }
});

test('7660.4 SupersededRef objects format cleanly in hard blockers and ground external/same-repo refs', () => {
  const stage0 = makeCleanEligibleEvidence({
    pr: {
      repo: 'Robin/waypoint',
      number: 1,
      supersededAt: '2027-01-01T00:00:00Z',
      supersededBy: [
        { pr_id: 42, repo: 'Robin/other', number: 9 },
        { pr_id: 43, repo: 'Robin/waypoint', number: 12 },
        { pr_id: 44, repo: 'Secret/hidden', number: 7, apart: true },
      ],
    },
  });
  const elig = evaluateManualMergeEligibility(stage0);
  assert.equal(elig.eligible, false);
  const supBlocker = elig.hardBlockers.find((b) => /superseded/i.test(b));
  assert.ok(supBlocker, 'expected superseded hard blocker');
  assert.doesNotMatch(supBlocker, /\[object Object\]/);
  assert.doesNotMatch(supBlocker, /Secret\/hidden#7/);
  assert.match(supBlocker, /Robin\/other#9/);
  assert.match(supBlocker, /#12/);
  assert.match(supBlocker, /another pull request/);

  assert.equal(
    validatePrFleetGrounding([{ source: 'Robin/other#9', detail: 'Cross-repo superseding PR' }], stage0).ok,
    true
  );
  assert.equal(
    validatePrFleetGrounding([{ source: '#12', detail: 'Same-repo superseding PR' }], stage0).ok,
    true
  );
  assert.equal(
    validatePrFleetGrounding([{ source: 'Secret/hidden#7', detail: 'Redacted apart PR must not leak' }], stage0).ok,
    false
  );
});

test('7660.6/7602.8/c13307 classifyOpenFindings filters todo findings by severity/footprint/unchecked and deduplicates with shipping.findings', () => {
  const res = classifyOpenFindings(
    {
      head_sha: 'abc1234',
      shipping: {
        findings: [
          { id: '12.1', state: 'open', severity: 'high', head_sha: 'abc1234', path: 'a.go', line: 10 },
          { id: '12.5', state: 'open', severity: 'low', head_sha: 'abc1234', path: 'b.go', line: 2 },
        ],
      },
    },
    {
      findings: [
        { id: '12.1', severity: 'high', title: 'Duplicate high finding' },
        { id: '12.2', severity: 'low', title: 'Non-blocking low finding' },
        { id: '12.3', severity: 'low', footprint: true, title: 'Footprint finding always blocks' },
        { id: '12.4', severity: 'high', unchecked: true, title: 'Unchecked rejection holds nothing' },
      ],
    }
  );
  assert.equal(res.blockingOpenFindingsCount, 2, '12.1 deduplicated + 12.3 footprint = 2 (low 12.2 and unchecked 12.4 excluded)');

  // Sole low-severity todo finding must NOT block manual merge eligibility.
  const lowOnly = classifyOpenFindings(
    { head_sha: 'abc1234', shipping: { findings: [] } },
    { findings: [{ id: '12.2', severity: 'low', title: 'Minor nit' }] }
  );
  assert.equal(lowOnly.blockingOpenFindingsCount, 0);
});

test('7660.7/7602.7 parseMergeTreeResult honors blank-line section delimiter and rejects non-conflict warnings', () => {
  const withWarning = prFleetAdapter.parseMergeTreeResult({
    ok: false,
    status: 1,
    stdout: `${'a'.repeat(40)}\nfoo.go\n\nAuto-merging foo.go\nwarning: cannot merge binary files\nCONFLICT (content): Merge conflict in foo.go\n`,
    stderr: '',
  });
  assert.equal(withWarning.status, 'conflict');
  assert.deepEqual(withWarning.conflictFiles, ['foo.go']);

  const warningOnly = prFleetAdapter.parseMergeTreeResult({
    ok: false,
    status: 1,
    stdout: `${'a'.repeat(40)}\n\nwarning: cannot merge binary files\n`,
    stderr: '',
  });
  assert.equal(warningOnly.status, 'unknown');
  assert.deepEqual(warningOnly.conflictFiles, []);
});

test('7660.5/7660.9/c13306/c13308/c13310 wrapper scope+dashboard, config project hash, and cli --fresh guard', () => {
  // 7660.5: --state-dir must NOT drop checkout-repo scope on run/stage0/cross-verify modes.
  assert.deepEqual(
    buildPrFleetCliArgs(['--run', '--state-dir', '/tmp/s'], { detectRepo: () => 'Robin/waypoint' }),
    ['--adapter', 'pr-fleet', '--repo', 'Robin/waypoint', '--run', '--state-dir', '/tmp/s']
  );
  assert.deepEqual(
    buildPrFleetCliArgs(['--state-dir', '/tmp/s'], { detectRepo: () => 'Robin/waypoint' }),
    ['--adapter', 'pr-fleet', '--stage0-only', '--repo', 'Robin/waypoint', '--state-dir', '/tmp/s']
  );

  // 7660.9 / c13306: standalone --dashboard maps to --dashboard-only (no --stage0-only injected).
  assert.deepEqual(
    buildPrFleetCliArgs(['--dashboard'], { detectRepo: () => 'Robin/waypoint' }),
    ['--adapter', 'pr-fleet', '--repo', 'Robin/waypoint', '--dashboard-only']
  );
  assert.deepEqual(
    buildPrFleetCliArgs(['--dashboard', '--state-dir', '/tmp/s'], { detectRepo: () => 'Robin/waypoint' }),
    ['--adapter', 'pr-fleet', '--dashboard-only', '--state-dir', '/tmp/s']
  );
  assert.deepEqual(
    buildPrFleetCliArgs(['--run', '--dashboard'], { detectRepo: () => 'Robin/waypoint' }),
    ['--adapter', 'pr-fleet', '--repo', 'Robin/waypoint', '--run', '--dashboard']
  );

  // c13308: defaultStateDirForAdapter distinguishes --repo + --project combinations.
  const dRepoOnly = defaultStateDirForAdapter('/tmp/home', 'pr-fleet', { repos: ['Robin/waypoint'] });
  const dRepoProjA = defaultStateDirForAdapter('/tmp/home', 'pr-fleet', { repos: ['Robin/waypoint'], project: 'A' });
  const dRepoProjB = defaultStateDirForAdapter('/tmp/home', 'pr-fleet', { repos: ['Robin/waypoint'], project: 'B' });
  const dRepoAll = defaultStateDirForAdapter('/tmp/home', 'pr-fleet', { repos: ['Robin/waypoint'], allRepos: true });
  assert.notEqual(dRepoProjA, dRepoProjB, 'same repo with distinct --project must not share stateDir');
  assert.notEqual(dRepoOnly, dRepoProjA, 'repo+project must not collide with repo-only');
  assert.notEqual(dRepoOnly, dRepoAll, 'repo+allRepos must not collide with repo-only');

  // c13310: cli.mjs rejects --fresh on non-resetting modes (dashboard-only, status).
  const cliPath = path.resolve(path.dirname(new URL(import.meta.url).pathname), 'cli.mjs');
  for (const mode of ['--dashboard-only', '--status', '--report']) {
    const res = spawnSync(process.execPath, [cliPath, '--adapter', 'pr-fleet', mode, '--fresh'], {
      encoding: 'utf8',
    });
    assert.equal(res.status, 2, `--fresh with ${mode} must exit 2, got ${res.status} (${res.stderr})`);
    assert.match(res.stderr, /--fresh/i);
  }
});

test('7602.3/7602.6 pairwise cap metadata and structured Stage 1 cautionCodes verification', () => {
  const draftStage0 = makeCleanEligibleEvidence({
    pr: { state: 'draft' },
    checks: { ciTier: 'draft_green', fullTierSkipped: true },
    git: { behindDefault: 3 },
  });
  draftStage0.manualMergeEligibility = evaluateManualMergeEligibility(draftStage0);
  assert.ok(Array.isArray(draftStage0.manualMergeEligibility.cautionCodes));
  assert.ok(draftStage0.manualMergeEligibility.cautionCodes.includes('draft_ci'));
  assert.ok(draftStage0.manualMergeEligibility.cautionCodes.includes('behind_default'));

  // Unrelated prose like 'looks fine' without acknowledging Stage 0 cautionCodes MUST fail!
  const bogusRisks = validatePrStage1Output(
    {
      final: true,
      verdict: 'manual_merge_candidate',
      confidence: 'high',
      ci_tier: 'draft_green',
      root_cause: 'PR is clean and waiting only on overlap hold.',
      unblock_impact: 'Unblocks front of merge line and stacked PRs.',
      nudge_kind: 'none',
      recommended_action: 'Manually merge PR #868',
      risks_and_caveats: ['looks fine'],
      summary: 'PR #868 is clean with draft_green checks and ready to merge.',
      evidence: [{ source: 'evidence.json', detail: 'Zero open comments and clean merge-tree' }],
    },
    draftStage0
  );
  assert.equal(bogusRisks.ok, false, 'unrelated risk text without acknowledged_cautions must be rejected');

  // Explicitly acknowledging all Stage 0 cautionCodes passes!
  const acked = validatePrStage1Output(
    {
      final: true,
      verdict: 'manual_merge_candidate',
      confidence: 'high',
      ci_tier: 'draft_green',
      root_cause: 'PR is clean and waiting only on overlap hold.',
      unblock_impact: 'Unblocks front of merge line and stacked PRs.',
      nudge_kind: 'none',
      recommended_action: 'Manually merge PR #868',
      acknowledged_cautions: ['draft_ci', 'behind_default'],
      risks_and_caveats: ['Draft-tier CI only; 3 commits behind main'],
      summary: 'PR #868 is clean with draft_green checks and ready to merge.',
      evidence: [{ source: 'evidence.json', detail: 'Zero open comments and clean merge-tree' }],
    },
    draftStage0
  );
  assert.equal(acked.ok, true, acked.error);

  // 7602.3: pairwise overlap cap metadata + unchecked sibling cautionCode.
  const uncheckedEv = makeCleanEligibleEvidence({
    siblingOverlaps: [{ otherPr: 99, sharedFiles: ['a.go'], sharedCount: 1, mergeStatus: 'unchecked' }],
  });
  const uncheckedElig = evaluateManualMergeEligibility(uncheckedEv);
  assert.equal(uncheckedElig.eligible, true);
  assert.ok(uncheckedElig.cautionCodes.includes('unchecked_sibling_overlaps'));
  assert.ok(uncheckedElig.cautions.some((c) => /pairwise cap reached/i.test(c)));
});
