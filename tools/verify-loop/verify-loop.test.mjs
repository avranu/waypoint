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
  isRequestSafetyBlocking,
  normalizeIssuePayload,
  resolvePostStage1,
  resolvePostStage2,
  resolvePostStage3,
  resolveWaypointConfigPath,
  validateRequestGrounding,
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
import { resolveModelChain, runValidatedStage } from './lib/runner.mjs';
import {
  SANDBOX_MODES,
  WORKSPACE_ACCESS,
  buildReadOnlySandboxInvocation,
  buildSandboxInvocation,
  cleanupSandboxHome,
  validateSandboxMode,
} from './lib/sandbox.mjs';
import { evaluateDeterministicStallProbe, normalizeStallVerdict } from './lib/stall-investigator.mjs';
import { CORE_BUCKETS, loadState, upsertItems } from './lib/state.mjs';

test('contracts: generic validateFinalEnvelope rejects provisional drafts, bare strings, and downgrades low confidence', () => {
  const missingFinal = validateFinalEnvelope(
    {
      verdict: 'PASS',
      confidence: 'high',
      summary: 'All deterministic checks passed cleanly.',
      evidence: [{ source: 'test', detail: '11/11 unit tests passed' }],
    },
    { verdicts: ['PASS', 'FAIL'] }
  );
  assert.equal(missingFinal.ok, false);
  assert.match(missingFinal.error, /final/);

  const bareStringEvidence = validateFinalEnvelope(
    {
      final: true,
      verdict: 'PASS',
      confidence: 'high',
      summary: 'All deterministic checks passed cleanly.',
      evidence: ['bare unstructured citation'],
    },
    { verdicts: ['PASS', 'FAIL'] }
  );
  assert.equal(bareStringEvidence.ok, false);

  const downgraded = validateFinalEnvelope(
    {
      final: true,
      verdict: 'PASS',
      confidence: 'low',
      summary: 'Looks mostly fine but did not verify edge case.',
      evidence: [{ source: 'log', detail: 'partial run only without edge case' }],
    },
    { verdicts: ['PASS', 'FAIL'], lowConfidenceDowngrade: { PASS: 'FAIL' } }
  );
  assert.equal(downgraded.ok, true);
  assert.equal(downgraded.value.verdict, 'FAIL');
  assert.equal(downgraded.value.downgraded_from_low_confidence, true);
});

test('contracts: rate-limit detector catches explicit provider quota errors WITHOUT false-positiving on PR #429 or rate-limit topics', () => {
  assert.equal(detectRateOrQuotaLimit('Free usage limit reached. Switch to an OpenCode Go model').limited, true);
  assert.equal(detectRateOrQuotaLimit('HTTP 429 Too Many Requests').limited, true);
  assert.equal(detectRateOrQuotaLimit('Error: rate_limit_exceeded for provider').limited, true);
  // Regression tests: requests ABOUT rate limiting or PR #429 must NOT trigger rateLimited!
  assert.equal(detectRateOrQuotaLimit('Investigating WP-429 rate limit handling in proxy').limited, false);
  assert.equal(detectRateOrQuotaLimit('PR #429 fixes a rate-limit bug in client').limited, false);
});

test('waypoint-requests contracts & grounding: requires explicit safety fields and verifies citations', () => {
  // Missing safety_assessment must fail validation (never silently default to unknown).
  const missingSafety = validateStage1Output({
    final: true,
    verdict: 'keep_needs_human',
    confidence: 'high',
    summary: 'Valid human policy decision requiring Jess input.',
    evidence: [{ source: 'evidence.json', detail: 'product decision in body' }],
  });
  assert.equal(missingSafety.ok, false);

  // Missing safety_confirmed in Stage 2/3 must fail validation.
  assert.equal(
    validateStage2Output({
      final: true,
      verdict: 'APPROVE',
      confidence: 'high',
      critique: 'Independently verified all evidence citations.',
      evidence: [{ source: 'evidence.json', detail: 'verified live state' }],
    }).ok,
    false
  );
  assert.equal(
    validateStage3Output({
      final: true,
      verdict: 'APPROVE_DISMISS',
      confidence: 'high',
      rationale: 'Independently verified dismissal is completely safe.',
      dismiss_message: 'Already merged and closed.',
      evidence: [{ source: 'evidence.json', detail: 'PR merged on main' }],
    }).ok,
    false
  );

  // Grounding validator accepts real evidence.json / known refs and rejects fabricated citations.
  const rec = {
    key: 'WP:R-746',
    stage0: {
      originTask: { key: 'WP-2689' },
      linkedPRs: [{ repo: 'Jess/waypoint', number: 872 }],
      readOnlyRepos: [process.cwd()],
    },
  };
  assert.equal(
    validateRequestGrounding({ evidence: [{ source: 'evidence.json:12', detail: 'real body text' }] }, rec).ok,
    true
  );
  assert.equal(
    validateRequestGrounding({ evidence: [{ source: 'Jess/waypoint#872', detail: 'PR merged' }] }, rec).ok,
    true
  );
  assert.equal(
    validateRequestGrounding({ evidence: [{ source: 'tools/verify-loop/cli.mjs:10', detail: 'real file' }] }, rec).ok,
    true
  );
  assert.equal(
    validateRequestGrounding({ evidence: [{ source: 'nonexistent/hallucinated.go:99', detail: 'fake file' }] }, rec).ok,
    false
  );
});

test('runner: paid fallback ONLY fires on confirmed quota exhaustion across all free models, and valid JSON beats rate-limit text', async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-runner-'));
  const outFile = path.join(dir, 'out.json');
  const cfg = buildConfig({ stateDir: dir, allowGoFallback: true, sandboxMode: 'host', allowUnsafeHost: true });

  // Case 1: Free model fails with schema error -> paid fallback MUST NOT be called!
  const calledModels1 = [];
  const resSchemaErr = await runValidatedStage({
    config: cfg,
    modelSpec: cfg.models.crossVerifier,
    prompt: 'test',
    outputFile: outFile,
    validate: (v) => (v.final ? { ok: true, value: v } : { ok: false, error: 'missing final' }),
    stepDir: dir,
    logPath: path.join(dir, 's1.log'),
    title: 'schema-fail',
    attemptRunner: async ({ model }) => {
      calledModels1.push(model);
      return { ok: true, exitCode: 0, timedOut: false, rateLimited: false, durationMs: 10, outputTail: '{"bad":1}' };
    },
  });
  assert.equal(resSchemaErr.ok, false);
  assert.equal(calledModels1.some((m) => m.startsWith('opencode-go/')), false);

  // Case 2: Non-zero exit code MUST reject even if outputFile was written before crash!
  const resCrash = await runValidatedStage({
    config: cfg,
    modelSpec: { model: 'basalt-eshu/qwen4-35b-a3b-abliterated' },
    prompt: 'test',
    outputFile: outFile,
    validate: (v) => ({ ok: true, value: v }),
    stepDir: dir,
    logPath: path.join(dir, 's2.log'),
    title: 'crash-fail',
    attemptRunner: async () => {
      fs.writeFileSync(outFile, '{"final":true,"verdict":"PASS"}', 'utf8');
      return { ok: false, exitCode: 137, timedOut: false, rateLimited: false, durationMs: 10, outputTail: '' };
    },
  });
  assert.equal(resCrash.ok, false);
  assert.equal(resCrash.transient, true);

  // Case 3: Recovery turn preserves workspaceAccess='rw', writableRepos, and rubricWritable=true!
  const seenOpts = [];
  await runValidatedStage({
    config: cfg,
    modelSpec: { model: 'basalt-eshu/qwen4-35b-a3b-abliterated' },
    prompt: 'test',
    outputFile: outFile,
    validate: (v) => (v.final ? { ok: true, value: v } : { ok: false, error: 'missing final' }),
    stepDir: dir,
    writableRepos: ['/tmp/wt'],
    workspaceAccess: WORKSPACE_ACCESS.RW,
    rubricExtensionsFile: path.join(dir, 'rubric.md'),
    rubricWritable: true,
    logPath: path.join(dir, 's3.log'),
    title: 'rw-recover',
    attemptRunner: async (opts) => {
      seenOpts.push(opts);
      return { ok: true, exitCode: 0, timedOut: false, rateLimited: false, durationMs: 10, outputTail: '{"bad":1}' };
    },
  });
  assert.equal(seenOpts.length, 2);
  assert.equal(seenOpts[1].workspaceAccess, WORKSPACE_ACCESS.RW);
  assert.deepEqual(seenOpts[1].writableRepos, ['/tmp/wt']);
  assert.equal(seenOpts[1].rubricWritable, true);

  // Case 4: Valid output file succeeds even if stdout mentions "HTTP 429 Too Many Requests".
  const resValid = await runValidatedStage({
    config: cfg,
    modelSpec: { model: 'opencode/deepseek-v4.1-flash-free' },
    prompt: 'test',
    outputFile: outFile,
    validate: (v) => ({ ok: true, value: v }),
    stepDir: dir,
    logPath: path.join(dir, 's4.log'),
    title: 'valid-beats-429',
    attemptRunner: async () => {
      fs.writeFileSync(outFile, '{"final":true,"verdict":"KEEP"}', 'utf8');
      return { ok: true, exitCode: 0, timedOut: false, rateLimited: true, rateLimitMatch: 'HTTP 429', durationMs: 10, outputTail: 'discussing HTTP 429 Too Many Requests' };
    },
  });
  assert.equal(resValid.ok, true);
  assert.equal(resValid.value.verdict, 'KEEP');

  fs.rmSync(dir, { recursive: true, force: true });
});

test('sandbox: validates mode, enforces simultaneous rw+ro repos, pre-creates writable rubric, and isolates ephemeral XDG', () => {
  assert.equal(validateSandboxMode('docker'), SANDBOX_MODES.DOCKER);
  assert.throws(() => validateSandboxMode('auto'), /Invalid sandboxMode/);
  assert.throws(() => validateSandboxMode('typo'), /Invalid sandboxMode/);

  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-sb-'));
  const fakeHome = path.join(tmp, 'home');
  const worktreeRepo = path.join(tmp, 'worktree');
  const refRepo = path.join(tmp, 'ref-repo');
  const stateDir = path.join(tmp, 'state');
  const stepDir = path.join(stateDir, 'items', 'WP_R-1');
  const rubricFile = path.join(stateDir, 'rubric-extensions.md'); // does NOT exist yet!
  fs.mkdirSync(path.join(fakeHome, '.ssh'), { recursive: true });
  fs.mkdirSync(path.join(fakeHome, '.config', 'waypoint'), { recursive: true });
  fs.mkdirSync(path.join(fakeHome, '.config', 'opencode'), { recursive: true });
  fs.mkdirSync(worktreeRepo, { recursive: true });
  fs.mkdirSync(refRepo, { recursive: true });

  const invRw = buildSandboxInvocation({
    image: 'ubuntu:24.04',
    containerName: 'wp-verify-rw',
    innerCmd: 'opencode',
    innerArgs: ['run'],
    stepDir,
    stateDir,
    workspaceAccess: WORKSPACE_ACCESS.RW,
    writableRepos: [worktreeRepo],
    readOnlyRepos: [refRepo],
    rubricExtensionsFile: rubricFile,
    rubricWritable: true,
    hostHome: fakeHome,
  });
  const joined = invRw.args.join(' ');
  assert.equal(fs.existsSync(rubricFile), true, 'rubric-extensions.md must be pre-created when rubricWritable=true');
  assert.ok(joined.includes('--memory 4g'));
  assert.ok(joined.includes('--cpus 2'));
  assert.ok(joined.includes(`type=bind,src=${worktreeRepo},dst=${worktreeRepo}`));
  assert.equal(joined.includes(`dst=${worktreeRepo},readonly`), false);
  assert.ok(joined.includes(`type=bind,src=${refRepo},dst=${refRepo},readonly`));
  assert.ok(joined.includes(`type=bind,src=${rubricFile},dst=${rubricFile}`));
  assert.equal(joined.includes(`dst=${rubricFile},readonly`), false);
  assert.equal(joined.includes(path.join(fakeHome, '.ssh')), false);
  assert.equal(joined.includes(path.join(fakeHome, '.config', 'waypoint')), false);
  assert.ok(joined.includes('WAYPOINT_CONFIG_DIR='));
  cleanupSandboxHome(invRw.sandboxHome);

  const invRo = buildReadOnlySandboxInvocation({
    image: 'ubuntu:24.04',
    containerName: 'wp-verify-ro',
    innerCmd: 'opencode',
    innerArgs: ['run'],
    stepDir,
    stateDir,
    readOnlyRepos: [refRepo],
    hostHome: fakeHome,
  });
  assert.ok(invRo.args.join(' ').includes(`dst=${refRepo},readonly`));
  cleanupSandboxHome(invRo.sandboxHome);

  fs.rmSync(tmp, { recursive: true, force: true });
});

test('waypoint-requests: real Go API fixtures (Relation.issue, config env override, ADR-183, forge URLs, #12 vs #120)', () => {
  assert.equal(
    resolveWaypointConfigPath('/home/test', { WAYPOINT_CONFIG_DIR: '/custom/wp' }),
    '/custom/wp/config.json'
  );
  assert.equal(
    resolveWaypointConfigPath('/home/test', { XDG_CONFIG_HOME: '/custom/xdg' }),
    '/custom/xdg/waypoint/config.json'
  );

  // Real Go internal/core/issues.go Relation payload shape
  const normalized = normalizeIssuePayload({
    key: 'WP-3100',
    type: 'task',
    title: 'General loop',
    status: { name: 'In Progress', category: 'in_progress' },
    relations: [
      { kind: 'blocks', subkind: '', issue: { id: 1, key: 'WP-3105', title: 'Child task', type: 'task' }, state: 'open' },
    ],
    forge_mentions: [{ repo: 'Jess/waypoint', number: 975, kind: 'pull', state: 'open', title: 'PR 975' }],
  });
  assert.equal(normalized.relations[0].key, 'WP-3105');
  assert.equal(normalized.relations[0].title, 'Child task');
  assert.equal(normalized.forgeMentions[0].number, 975);

  const refs = extractReferences(
    'See https://github.com/org/repo/pulls/42 and WP-ADR-183 and ADR151',
    'WP'
  );
  assert.deepEqual(refs.prs, [{ repo: 'org/repo', number: 42 }]);
  assert.deepEqual(refs.adrs, ['ADR183', 'ADR151']);

  const snap = collectRepoSnapshot(process.cwd());
  assert.ok(snap && snap.head.length >= 7);
  assert.ok(extractSearchKeywords('Re-authenticate cursor-agent on runner', '').length >= 2);
});

test('waypoint-requests Stage 0: exact Waypoint safety enum (pending/error/flagged/stale), adversarialReview, and #12 vs #120 boundary', () => {
  assert.equal(isRequestSafetyBlocking({ safety: { verdict: 'pending', current: true } }), true);
  assert.equal(isRequestSafetyBlocking({ safety: { verdict: 'error', current: true } }), true);
  assert.equal(isRequestSafetyBlocking({ safety: { verdict: 'clear', current: false } }), true);
  assert.equal(isRequestSafetyBlocking({ safety: { verdict: 'clear', current: true }, adversarialReview: { verdict: 'concerns' } }), true);
  assert.equal(isRequestSafetyBlocking({ safety: { verdict: 'clear', current: true }, adversarialReview: { verdict: 'appropriate' } }), false);

  // Rule 1 MUST respect pending safety screen (fail closed!)
  const pendingSafetyStall = evaluateDeterministicRequestRules({
    request: {
      key: 'WP:R-901',
      project: 'WP',
      title: 'Nothing is merging into Jess/waypoint main',
      body: 'PR #12 stalled',
      safety: { verdict: 'pending', current: true },
      createdAt: '2026-12-30T10:00:00Z',
    },
    linkedPRs: [{ repo: 'Jess/waypoint', number: 12, state: 'merged' }],
  });
  assert.equal(pendingSafetyStall.shortCircuit, false);

  // Rule 2 MUST NOT confuse #12 with #120!
  const prBoundary = evaluateDeterministicRequestRules({
    request: {
      key: 'WP:R-902',
      project: 'WP',
      title: 'Review and merge PR #120',
      body: 'Please merge #120',
      safety: { verdict: 'clear', current: true },
      createdAt: '2026-12-30T10:00:00Z',
    },
    linkedPRs: [{ repo: 'Jess/waypoint', number: 12, state: 'merged' }],
  });
  assert.equal(prBoundary.shortCircuit, false);
});

test('orchestrator: supports kind=command deterministic gates, nested outerPass re-queue, sourceVersion invalidation, and dryRun guard', async () => {
  const stateDir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-orch-'));
  const config = buildConfig({ stateDir, sandboxMode: 'host', allowUnsafeHost: true, maxOuterPasses: 2 });

  let outerCalls = 0;
  let cmdCalls = 0;
  const adapter = {
    name: 'mock-uat',
    knownBuckets: ['pending', 'verified_pass', 'failed_gate', 'applied'],
    inProgressBuckets: ['pending'],
    externalCloseBucket: CORE_BUCKETS.CLOSED_EXTERNAL,
    appliedBucket: 'applied',
    async listItems() {
      return [{ id: 1, key: 'TASK-1', title: 'Fix bug', updatedAt: '2026-12-31T00:00:00Z' }];
    },
    async collectEvidence() {
      return { shortCircuit: false, readOnlyRepos: [] };
    },
    stages: [
      {
        id: 'det-gate',
        kind: 'command',
        shouldRun: (rec) => !rec.stages?.['det-gate'] && rec.bucket === 'pending',
        buildCommand: () => ({ cmd: 'node', args: ['-e', 'process.exit(0)'] }),
        resolve: (_rec, res) => {
          cmdCalls++;
          return res.ok
            ? { done: true, bucket: 'verified_pass', finalReason: 'Deterministic gate passed' }
            : { done: true, bucket: 'failed_gate', finalReason: res.error };
        },
      },
    ],
    async outerPass(_state, _cfg, { outerIter }) {
      outerCalls++;
      if (outerIter === 1) {
        return { updatedRubric: true, requeuedKeys: ['TASK-1'], continueLoop: true };
      }
      return { continueLoop: false };
    },
    async applyAction() {
      return { ok: true, nextBucket: 'applied' };
    },
  };

  const { state } = await runVerifyLoop({ config, adapter, log: () => {} });
  assert.equal(outerCalls, 2);
  assert.equal(cmdCalls, 2, 'outerPass requeued TASK-1 for round 2');
  assert.equal(state.outerPass, 1);
  assert.equal(state.items['TASK-1'].round, 2);
  assert.equal(state.items['TASK-1'].bucket, 'verified_pass');

  // Verify sourceVersion change invalidates stale Stage 0 & stages cleanly.
  upsertItems(state, [{ id: 1, key: 'TASK-1', title: 'Fix bug v2', updatedAt: '2026-12-31T01:00:00Z' }]);
  assert.equal(state.items['TASK-1'].bucket, CORE_BUCKETS.PENDING);
  assert.equal(state.items['TASK-1'].stage0, null);
  assert.equal(state.items['TASK-1'].round, 3);

  // Verify dryRun: true refuses applyAdapterActions.
  await assert.rejects(
    () => applyAdapterActions({ config, adapter, eligibleBuckets: ['verified_pass'], log: () => {} }),
    /dryRun/
  );

  fs.rmSync(stateDir, { recursive: true, force: true });
});

test('decision combiners: deterministic safety gate blocks non-safety dismissal and defers transient Stage 1/2 failures', () => {
  const transientS1 = resolvePostStage1({ ok: false, transient: true, error: 'HTTP 503' }, { retryCount: 0 });
  assert.equal(transientS1.bucket, REQUEST_BUCKETS.DEFERRED);
  assert.equal(transientS1.incrementRetry, true);

  const unsafeNonSafetyDismiss = resolvePostStage1({
    ok: true,
    value: {
      verdict: 'propose_dismiss',
      reason_code: 'duplicate',
      safety_assessment: 'flagged_needs_guards',
      safety_notes: 'touches prod secret',
      summary: 'Duplicate request touching prod secret',
    },
  });
  assert.equal(unsafeNonSafetyDismiss.bucket, REQUEST_BUCKETS.NEEDS_HUMAN_REWRITE);

  const s1 = { verdict: 'propose_dismiss', reason_code: 'stale_merged_or_closed', summary: 'stale' };
  const s3SafetyBlock = resolvePostStage3(s1, {
    ok: true,
    value: { verdict: 'APPROVE_DISMISS', safety_confirmed: 'flagged_needs_guards', rationale: 'flagged safety' },
  });
  assert.equal(s3SafetyBlock.bucket, REQUEST_BUCKETS.ESCALATED);

  assert.equal(resolveModelChain(buildConfig().models.crossVerifier, { allowGoFallback: false }).length, 2);
  assert.equal(normalizeStallVerdict(null).action, 'continue');
  assert.equal(
    evaluateDeterministicStallProbe({ idleMs: 20 * 60_000, elapsedMs: 20 * 60_000, logGrew: false, cpuPercent: 0.1 }).decision,
    'investigate_llm'
  );
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-clear-'));
  const f = path.join(dir, 'x.json');
  fs.writeFileSync(f, '{}', 'utf8');
  clearStaleOutput(f);
  assert.equal(fs.existsSync(f), false);
  assert.equal(readOrExtractJsonObject(f, '```json\n{"final":true}\n```').ok, true);
  fs.rmSync(dir, { recursive: true, force: true });
});
