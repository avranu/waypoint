import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import {
  PR_FLEET_BUCKETS,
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
  validatePrStage1Output,
  validatePrStage2Output,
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
import { buildPrFleetCliArgs } from './pr-fleet.mjs';

function makeTmpDir(prefix = 'pr-fleet-test-') {
  return fs.mkdtempSync(path.join(os.tmpdir(), prefix));
}

function makeCleanEligibleEvidence(overrides = {}) {
  const base = {
    pr: {
      id: 1001,
      repo: 'Jess/waypoint',
      number: 868,
      key: 'Jess/waypoint#868',
      title: 'Clean unblocker PR',
      url: 'https://git.jmann.me/Jess/waypoint/pulls/868',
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
    ['cross-repo merge_after', { stack: { externalParents: ['Jess/openllms#573'] } }],
    ['git conflict', { git: { mergeDefault: { status: 'conflict', conflictFiles: ['a.go'] } } }],
    ['no local git checkout', { git: { available: false, refAvailable: false, mergeDefault: { status: 'unknown', conflictFiles: [] } } }],
    ['empty diff already on main', { git: { emptyDiffVsDefault: true } }],
    ['failed CI', { checks: { ciTier: 'failed', failedChecks: [{ name: 'ci / lint' }] } }],
    ['pending CI', { checks: { ciTier: 'pending', pendingChecks: [{ name: 'ci / backend' }] } }],
    ['no CI checks', { checks: { ciTier: 'none' } }],
    ['open todo comment', { openItems: { todoCommentsCount: 1 } }],
    ['open blocking finding', { openItems: { blockingOpenFindingsCount: 1 } }],
    ['active change request in readiness', { readiness: { ready: false, reasons: ['Jess asked for changes'] } }],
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
    { repo: 'Jess/waypoint', number: 938, state: 'merged' },
    { repo: 'Jess/waypoint', number: 913, state: 'closed' },
    { repo: 'Jess/waypoint', number: 953, state: 'draft', stacked: true },
    { repo: 'Jess/waypoint', number: 950, state: 'open', set: true },
    { repo: 'Jess/openllms', number: 573, state: 'open', set: true },
  ];
  const parents = extractMergesAfter(
    'merges after #953, which it is stacked on',
    ['merges after #953', 'merges after Jess/openllms#573, which is still open'],
    [],
    ma,
    { repo: 'Jess/waypoint' }
  );
  assert.deepEqual(parents, [950, 953]);

  const ext = extractExternalMergesAfter(
    '',
    ['merges after Jess/openllms#573, which is still open', 'merges after a pull request in another project, which is still open'],
    ma,
    { repo: 'Jess/waypoint' }
  );
  assert.deepEqual(ext, ['Jess/openllms#573', 'a pull request in another project']);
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
      { repo: 'Jess/test', number: 10, base_ref: 'main', head_ref: 'feat/parent', head_sha: sha10 },
      { repo: 'Jess/test', number: 11, base_ref: 'feat/parent', head_ref: 'feat/child', head_sha: sha11 },
      { repo: 'Jess/test', number: 12, base_ref: 'main', head_ref: 'feat/conflict-a', head_sha: sha12 },
      { repo: 'Jess/test', number: 13, base_ref: 'main', head_ref: 'feat/conflict-b', head_sha: sha13 },
      { repo: 'Jess/test', number: 14, base_ref: 'main', head_ref: 'feat/already-landed', head_sha: sha14 },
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
      { 'jess/test': plumbing },
      new Map(),
      new Map()
    );
    assert.deepEqual(stackByKey['Jess/test#10'].blocksPRs, [11]);
    assert.equal(stackByKey['Jess/test#11'].baseParent, 10);
    assert.equal(stackByKey['Jess/test#11'].stackDepth, 1);
    assert.equal(overlapClustersByRepo['Jess/test'].length, 1);
    assert.deepEqual(overlapClustersByRepo['Jess/test'][0].prs, [12, 13]);
    assert.equal(overlapClustersByRepo['Jess/test'][0].conflictPairCount, 1);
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
    { key: 'Jess/waypoint#868', stage0: ineligibleStage0 },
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
    { key: 'Jess/waypoint#868', stage0: {} },
    { ok: true, value: { verdict: 'manual_merge_candidate', summary: 'Looks ready.' } }
  );
  assert.equal(missingEligS1.bucket, PR_FLEET_BUCKETS.ESCALATED);
  const missingEligS3 = resolvePrPostStage3(
    { key: 'Jess/waypoint#868', stage0: {}, meta: { effectiveVerdict: 'manual_merge_candidate' } },
    { ok: true, value: { verdict: 'APPROVE_VERDICT', ci_tier_confirmed: 'full_green', rationale: 'Approved.' } }
  );
  assert.equal(missingEligS3.bucket, PR_FLEET_BUCKETS.ESCALATED);

  // 1c. Stage 1 claiming healthy_moving on a failing PR or stacked_waiting_parent with no parents MUST escalate!
  const badHealthy = resolvePrPostStage1(
    { key: 'Jess/waypoint#868', stage0: makeCleanEligibleEvidence({ checks: { ciTier: 'failed' } }) },
    { ok: true, value: { verdict: 'healthy_moving', summary: 'Everything looks fine.' } }
  );
  assert.equal(badHealthy.bucket, PR_FLEET_BUCKETS.ESCALATED);
  const badStacked = resolvePrPostStage1(
    { key: 'Jess/waypoint#868', stage0: makeCleanEligibleEvidence() },
    { ok: true, value: { verdict: 'stacked_waiting_parent', summary: 'Waiting on parent.' } }
  );
  assert.equal(badStacked.bucket, PR_FLEET_BUCKETS.ESCALATED);

  // 2. Stage 2 APPROVE advances to pending_cross_verify (NEVER directly to verified_manual_merge!)
  const eligibleStage0 = makeCleanEligibleEvidence();
  eligibleStage0.manualMergeEligibility = evaluateManualMergeEligibility(eligibleStage0);
  const rec = {
    key: 'Jess/waypoint#868',
    stage0: eligibleStage0,
    stages: {
      stage1: {
        ok: true,
        value: {
          verdict: 'manual_merge_candidate',
          recommended_action: 'Merge #868 manually to unblock 8 armed PRs',
          suggested_command: 'wp pr merge 868 --repo Jess/waypoint',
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
    'Jess/waypoint,Jess/openllms',
    '--limit',
    '5',
    '--no-fetch',
    '--deep',
    '--fresh',
    '--detach',
  ]);
  assert.equal(parsed.adapter, 'pr-fleet');
  assert.equal(parsed.mode, 'run');
  assert.deepEqual(parsed.repos, ['Jess/waypoint', 'Jess/openllms']);
  assert.equal(parsed.limit, 5);
  assert.equal(parsed.noFetch, true);
  assert.equal(parsed.deep, true);
  assert.equal(parsed.fresh, true);
  assert.equal(parsed.detach, true);

  const dirRepo = defaultStateDirForAdapter('/tmp/home', 'pr-fleet', { repos: ['Jess/waypoint'] });
  const dirRepoLower = defaultStateDirForAdapter('/tmp/home', 'pr-fleet', { repos: ['jess/waypoint'] });
  const dirAll = defaultStateDirForAdapter('/tmp/home', 'pr-fleet', { allRepos: true });
  assert.equal(dirRepo, dirRepoLower, 'case variants must share one stateDir');
  assert.notEqual(dirRepo, dirAll);
  assert.ok(dirRepo.endsWith(path.join('pr-fleet', 'jess_waypoint')));
  assert.ok(dirAll.endsWith(path.join('pr-fleet', 'all')));

  const dirComboA = defaultStateDirForAdapter('/tmp/home', 'pr-fleet', { repos: ['grp/proj', 'x__y/z'] });
  const dirComboB = defaultStateDirForAdapter('/tmp/home', 'pr-fleet', { repos: ['grp/proj__x', 'y/z'] });
  assert.notEqual(dirComboA, dirComboB, 'distinct multi-repo scopes must never collide');

  const wrappedDefault = buildPrFleetCliArgs([], { detectRepo: () => 'Jess/waypoint' });
  assert.deepEqual(wrappedDefault, ['--adapter', 'pr-fleet', '--stage0-only', '--repo', 'Jess/waypoint']);

  const wrappedStateDir = buildPrFleetCliArgs(['--status', '--state-dir', '/tmp/custom'], {
    detectRepo: () => 'Jess/waypoint',
  });
  assert.deepEqual(wrappedStateDir, ['--adapter', 'pr-fleet', '--status', '--state-dir', '/tmp/custom']);

  const wrappedAll = buildPrFleetCliArgs(['--run', '--all', '--limit', '4'], { detectRepo: () => 'Jess/waypoint' });
  assert.deepEqual(wrappedAll, ['--adapter', 'pr-fleet', '--run', '--all', '--limit', '4']);

  const tmpState = makeTmpDir('pr-fleet-fresh-');
  try {
    fs.writeFileSync(path.join(tmpState, 'state.json'), '{}');
    fs.writeFileSync(path.join(tmpState, 'REPORT.md'), '# stale');
    fs.writeFileSync(path.join(tmpState, 'fleet-snapshot.json'), '{}');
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
  const repoDir = path.join(projectsDir, 'Jess', 'waypoint');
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
  git(repoDir, ['remote', 'set-url', 'origin', 'git@git.jmann.me:Jess/waypoint.git']);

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
            repo: 'Jess/waypoint',
            number: 868,
            title: 'Unblock merge line determinism fix',
            url: 'https://git.jmann.me/Jess/waypoint/pulls/868',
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
            repo: 'Jess/waypoint',
            number: 869,
            title: 'Stacked child PR',
            url: 'https://git.jmann.me/Jess/waypoint/pulls/869',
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
          repo: 'Jess/waypoint',
          base: 'main',
          kind: 'stalled',
          summary: 'Merge line stalled on #868',
          evidence: ['held line 5h'],
        },
        ci_work: [{ repo: 'Jess/waypoint', number: 868 }],
        findings: [{ level: 'WARN', summary: 'Merge line stalled on #868', next: 'wp pr show 868' }],
        lines: [{ repo: 'Jess/waypoint', base: 'main', stalled: true, merges_6h: 0, merges_24h: 1, merges_7d: 40 }],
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
            repo: 'Jess/waypoint',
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
        repo: 'Jess/waypoint',
        number: 868,
        title: 'Unblock merge line determinism fix',
        url: 'https://git.jmann.me/Jess/waypoint/pulls/868',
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
        repo: 'Jess/waypoint',
        number: 869,
        title: 'Stacked child PR',
        url: 'https://git.jmann.me/Jess/waypoint/pulls/869',
        state: 'draft',
        armed: true,
        ci: 'passed',
        base_ref: 'feat/unblock',
        head_ref: 'feat/child',
        head_sha: sha869,
        merge_after: [{ repo: 'Jess/waypoint', number: 868, state: 'open', stacked: true }],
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
      adapterOpts: { repos: ['Jess/waypoint'], noFetch: true, includeCwdRepo: false },
      stateDir,
      projectsRoot: projectsDir,
    });
    config.env = { WAYPOINT_SERVER: 'http://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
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
          suggested_command: 'wp pr merge 868 --repo Jess/waypoint',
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
          final_command: 'wp pr merge 868 --repo Jess/waypoint',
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
    assert.equal(state.items['Jess/waypoint#868'].bucket, PR_FLEET_BUCKETS.VERIFIED_MANUAL_MERGE);
    assert.equal(state.items['Jess/waypoint#869'].bucket, PR_FLEET_BUCKETS.STACKED_WAITING_PARENT);
    assert.deepEqual(stageCalls, ['stage1', 'stage2', 'stage3']);

    assert.equal(fs.existsSync(path.join(stateDir, 'fleet-snapshot.json')), true);
    assert.equal(fs.existsSync(path.join(stateDir, 'fleet-summary.json')), true);
    assert.equal(fs.existsSync(path.join(stateDir, 'REPORT.md')), true);

    const fleetSummary = JSON.parse(fs.readFileSync(path.join(stateDir, 'fleet-summary.json'), 'utf8'));
    assert.equal(fleetSummary.verifiedManualMergeCandidates.length, 1);
    assert.equal(fleetSummary.verifiedManualMergeCandidates[0].key, 'Jess/waypoint#868');
    assert.equal(fleetSummary.runnerPool.queued, 1);
    assert.equal(fleetSummary.runnerPool.blocked, 1);

    const report = fs.readFileSync(path.join(stateDir, 'REPORT.md'), 'utf8');
    assert.equal(report.includes('[object Object]'), false);
    assert.match(report, /Grounding & Agent Presentation Rules/);
    assert.match(report, /## 1\. Verified Manual Merge Candidates \(1\)/);
    assert.match(report, /Jess\/waypoint#868/);
    assert.match(report, /Jess\/waypoint#869/);

    // Verify escalated and closed_external PRs are NEVER listed as Stage-0 manual merge leads.
    const fakeState = {
      ...state,
      order: [...state.order, 'Jess/waypoint#990', 'Jess/waypoint#991'],
      items: {
        ...state.items,
        'Jess/waypoint#990': {
          ...state.items['Jess/waypoint#868'],
          key: 'Jess/waypoint#990',
          bucket: PR_FLEET_BUCKETS.ESCALATED,
        },
        'Jess/waypoint#991': {
          ...state.items['Jess/waypoint#868'],
          key: 'Jess/waypoint#991',
          bucket: PR_FLEET_BUCKETS.CLOSED_EXTERNAL,
        },
      },
    };
    const directSummary = buildFleetSummaryJson(fakeState, null, summary, config);
    assert.equal(directSummary.verifiedManualMergeCandidates.length, 1);
    assert.equal(directSummary.stage0EligibleNotYetVerified.length, 0);
    assert.ok(formatPrFleetReport(state, summary, config).includes('Jess/waypoint#868'));
    assert.ok(computeTriagePriority({ repo: 'Jess/waypoint', number: 868, urgent: true }) >= 95);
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
      suggested_command: 'wp pr merge 868 --repo Jess/waypoint',
    },
  };
  const recManual = {
    key: 'Jess/waypoint#868',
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
      refined_command: 'wp pr merge 868 --repo Jess/waypoint',
    },
  });
  assert.equal(reclassRawRefined.meta.suggestedCommand, '');

  const reclassNudgeRefined = resolvePrPostStage2(recManual, {
    ok: true,
    value: {
      verdict: 'RECLASSIFY_NUDGE',
      critique: 'Needs nudge instead of manual merge',
      refined_action: 'Arm the PR',
      refined_command: 'wp pr arm 868 --repo Jess/waypoint',
    },
  });
  assert.equal(reclassNudgeRefined.meta.suggestedCommand, 'wp pr arm 868 --repo Jess/waypoint');

  const recNudge = {
    key: 'Jess/waypoint#868',
    stage0: eligibleStage0,
    stages: {
      stage1: {
        ok: true,
        value: {
          verdict: 'nudge_actionable',
          recommended_action: 'Arm PR',
          suggested_command: 'wp pr arm 868 --repo Jess/waypoint',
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
  assert.equal(reclassInheritNudge.meta.suggestedCommand, 'wp pr arm 868 --repo Jess/waypoint');

  const recForStage3 = {
    key: 'Jess/waypoint#868',
    stage0: eligibleStage0,
    stages: { stage1: stage1Manual },
    meta: {
      effectiveVerdict: 'manual_merge_candidate',
      suggestedCommand: 'wp pr merge 868 --repo Jess/waypoint',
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
      final_command: 'wp pr arm 868 --repo Jess/waypoint',
    },
  });
  assert.equal(downgradeNudge.meta.suggestedCommand, 'wp pr arm 868 --repo Jess/waypoint');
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
      { repo: 'Jess/test', number: 1, base_ref: 'main', head_ref: 'feat/a', head_sha: shaA2 },
      { repo: 'Jess/test', number: 2, base_ref: 'main', head_ref: 'feat/b', head_sha: shaB },
      {
        repo: 'Jess/test',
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
      adapterOpts: { repos: ['Jess/waypoint'], noFetch: true, includeCwdRepo: false },
      stateDir,
    });
    config.env = { WAYPOINT_SERVER: 'http://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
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
        { source: 'ci_doctor: bottleneck', detail: 'Known subsystem descriptor remains valid' },
        { source: 'git_diff: internal/real.go', detail: 'Existing repo file path is valid' },
        { source: 'git_diff: Jess/waypoint#868', detail: 'Repo slug citation is not treated as a file path' },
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
      { repo: 'Jess/waypoint', number: 900, base_ref: 'main', head_ref: 'feat/parent' },
      {
        repo: 'Jess/waypoint',
        number: 901,
        base_ref: 'main',
        head_ref: 'feat/child',
        merge_after: [{ repo: 'Jess/waypoint', number: 900, state: 'open' }],
      },
    ],
    {},
    new Map(),
    new Map()
  );
  assert.deepEqual(graph.stackByKey['Jess/waypoint#900'].blocksPRs, [901]);
  assert.deepEqual(graph.stackByKey['Jess/waypoint#901'].allParents, [900]);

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
        repo: 'Jess/waypoint',
        number: 900,
        title: 'Parent PR',
        url: 'https://git.jmann.me/Jess/waypoint/pulls/900',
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
        repo: 'Jess/waypoint',
        number: 901,
        title: 'Child PR',
        url: 'https://git.jmann.me/Jess/waypoint/pulls/901',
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
            merge_after: [{ repo: 'Jess/waypoint', number: 900, state: 'open' }],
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
      adapterOpts: { repos: ['Jess/waypoint'], noFetch: true, includeCwdRepo: false },
      stateDir,
      projectsRoot: projectsDir,
    });
    config.env = { WAYPOINT_SERVER: 'http://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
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
      order: ['Jess/waypoint#900', 'Jess/waypoint#901'],
      items: {
        'Jess/waypoint#900': {
          id: 900,
          key: 'Jess/waypoint#900',
          title: 'Parent PR',
          url: 'https://git.jmann.me/Jess/waypoint/pulls/900',
          bucket: PR_FLEET_BUCKETS.VERIFIED_MANUAL_MERGE,
          stage0: ev900,
          meta: { ciTier: ev900.checks.ciTier },
          finalReason: 'Parent PR is clean.',
        },
        'Jess/waypoint#901': {
          id: 901,
          key: 'Jess/waypoint#901',
          title: 'Child PR',
          url: 'https://git.jmann.me/Jess/waypoint/pulls/901',
          bucket: PR_FLEET_BUCKETS.STACKED_WAITING_PARENT,
          stage0: ev901,
          meta: {},
          finalReason: 'Child PR waits on #900.',
        },
      },
    };
    const snapshot = JSON.parse(fs.readFileSync(path.join(stateDir, 'fleet-snapshot.json'), 'utf8'));
    const fleetSummary = buildFleetSummaryJson(state, snapshot, summary, config);
    const summary900 = fleetSummary.verifiedManualMergeCandidates.find((e) => e.key === 'Jess/waypoint#900');
    assert.ok(summary900);
    assert.deepEqual(summary900.blocksPRs, [901]);
    assert.equal(summary900.impactScore, baseImpact + 50);

    const report = formatPrFleetReport(state, summary, config, snapshot);
    assert.match(report, /Jess\/waypoint#900/);
    assert.match(report, /Jess\/waypoint#901/);
    assert.ok(report.includes('Unblocks 1 stacked/ordered child PR(s): #901'));
    assert.ok(report.includes(`(score ${baseImpact + 50})`));
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('7603.11/7603.18 computeTriagePriority covers every branch and honors custom defaultBranch', () => {
  const key = 'Jess/waypoint#868';
  const basePr = { repo: 'Jess/waypoint', number: 868, base_ref: 'main' };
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
      key: 'Jess/waypoint#868',
      stage0: makeCleanEligibleEvidence({ mergeLine: { isFrontOfLine: false } }),
    },
    { ok: true, value: nonHighValue }
  );
  assert.equal(frontCritical.done, true);
  assert.equal(frontCritical.bucket, PR_FLEET_BUCKETS.BLOCKED_WAITING);

  const s1FrontStage2 = resolvePrPostStage1(
    {
      key: 'Jess/waypoint#868',
      stage0: makeCleanEligibleEvidence({ mergeLine: { isFrontOfLine: true } }),
    },
    { ok: true, value: nonHighValue }
  );
  assert.equal(s1FrontStage2.done, false);

  const s1UrgentStage2 = resolvePrPostStage1(
    {
      key: 'Jess/waypoint#868',
      stage0: makeCleanEligibleEvidence({ mergeLine: { isFrontOfLine: false }, pr: { ciUrgent: true } }),
    },
    { ok: true, value: nonHighValue }
  );
  assert.equal(s1UrgentStage2.done, false);

  const s1Unsure = resolvePrPostStage1(
    { key: 'Jess/waypoint#868', stage0: makeCleanEligibleEvidence() },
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
    key: 'Jess/waypoint#868',
    stage0,
    stages: {
      stage1: {
        ok: true,
        value: {
          verdict: 'manual_merge_candidate',
          recommended_action: 'Merge manually',
          suggested_command: 'wp pr merge 868 --repo Jess/waypoint',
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
      refined_command: 'wp pr arm 868 --repo Jess/waypoint',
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
    key: 'Jess/waypoint#868',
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
      final_command: 'wp pr merge 868 --repo Jess/waypoint',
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
      adapterOpts: { repos: ['Jess/waypoint'], noFetch: true, includeCwdRepo: false },
      stateDir: path.join(tmp, 'state'),
    });
    config.env = { WAYPOINT_SERVER: 'http://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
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
      adapterOpts: { repos: ['Jess/waypoint'], noFetch: true, includeCwdRepo: false },
      stateDir: path.join(tmp, 'state'),
    });
    config.env = { WAYPOINT_SERVER: 'http://waypoint.test', WAYPOINT_TOKEN: 'test-tok' };
    config.fetchImpl = async () => {
      const err = new Error('socket hang up');
      err.code = 'ECONNRESET';
      throw err;
    };
    const listedItem = {
      id: 500,
      key: 'Jess/waypoint#500',
      repo: 'Jess/waypoint',
      project: 'Jess/waypoint',
      number: 500,
    };
    await assert.rejects(
      () => adapter.collectEvidence(listedItem, config),
      /Failed to fetch PR detail for Jess\/waypoint#500/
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
