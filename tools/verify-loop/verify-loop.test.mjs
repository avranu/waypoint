import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import {
  ADAPTER_BUCKETS,
  CORE_BUCKETS as ADAPTER_CORE_BUCKETS,
  REQUEST_ADAPTER_LIMITS,
  REQUEST_BUCKETS,
  collectRepoSnapshot,
  createWaypointRequestsAdapter,
  evaluateDeterministicRequestRules,
  extractReferences,
  extractSearchKeywords,
  isRequestSafetyBlocking,
  normalizeIssuePayload,
  normalizeRequestDetail,
  readWaypointConfig,
  resolvePostStage1,
  resolvePostStage2,
  resolvePostStage3,
  resolveWaypointConfigPath,
  validateRequestGrounding,
  validateStage1Output,
  validateStage2Output,
  validateStage3Output,
} from './adapters/waypoint-requests.mjs';
import {
  DEFAULT_FORCE_LLM_STALL_AFTER_MS,
  DEFAULT_HARD_TIMEOUT_MS,
  DEFAULT_STEP_TIMEOUT_MS,
  buildConfig,
} from './lib/config.mjs';
import {
  buildJsonRecoveryPrompt,
  clearStaleOutput,
  detectRateOrQuotaLimit,
  readOrExtractJsonObject,
  validateEvidenceList,
  validateFinalEnvelope,
} from './lib/contracts.mjs';
import { startDashboardServer } from './lib/dashboard.mjs';
import {
  applyAdapterActions,
  buildDeterministicCommandInvocation,
  runDeterministicCommandStage,
  runVerifyLoop,
} from './lib/orchestrator.mjs';
import { buildStallProbeChain, resolveModelChain, runValidatedStage } from './lib/runner.mjs';
import {
  SANDBOX_MODES,
  WORKSPACE_ACCESS,
  buildReadOnlySandboxInvocation,
  buildSandboxInvocation,
  buildSanitizedWaypointEnv,
  cleanupSandboxHome,
  prepareSandboxHome,
  resolveGitWorktreeDirs,
  validateSandboxMode,
} from './lib/sandbox.mjs';
import {
  evaluateDeterministicStallProbe,
  normalizeStallVerdict,
  readLogTail,
} from './lib/stall-investigator.mjs';
import {
  CORE_BUCKETS,
  acquireStateLock,
  createInitialState,
  loadState,
  resetItemForNewRound,
  saveStateAtomic,
  upsertItems,
} from './lib/state.mjs';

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

// ---------------------------------------------------------------------------
// Audit #7508 regression suite (38 findings). Each test fails pre-fix.
// ---------------------------------------------------------------------------

test('7508.1/7508.8 contracts: forward scanner handles leading }, escaped quotes, nested and last-object cases', () => {
  const leading = readOrExtractJsonObject('', '} garbage {"final":true,"verdict":"PASS"}');
  assert.equal(leading.ok, true);
  assert.equal(leading.value.verdict, 'PASS');

  const escaped = readOrExtractJsonObject(
    '',
    'noise {"final":true,"msg":"a \\"quoted\\" } brace still string"} tail'
  );
  assert.equal(escaped.ok, true);
  assert.equal(escaped.value.msg, 'a "quoted" } brace still string');

  const last = readOrExtractJsonObject('', '{"a":1} middle {"b":2}');
  assert.equal(last.ok, true);
  assert.deepEqual(last.value, { b: 2 });

  const nested = readOrExtractJsonObject('', 'prefix {"outer":{"inner":1},"final":true} suffix');
  assert.equal(nested.ok, true);
  assert.equal(nested.value.outer.inner, 1);

  assert.equal(readOrExtractJsonObject('', '}').ok, false);
  assert.equal(readOrExtractJsonObject('', 'no json here').ok, false);
});

test('7508.22 contracts helpers: validateEvidenceList, buildJsonRecoveryPrompt, readLogTail', () => {
  assert.equal(validateEvidenceList([{ source: 'evidence.json', detail: 'verified fact here' }]).ok, true);
  assert.equal(validateEvidenceList(['bare']).ok, false);
  assert.equal(validateEvidenceList([]).ok, false);
  const prompt = buildJsonRecoveryPrompt('/tmp/out.json', 'bad verdict', { readOnly: true });
  assert.match(prompt, /\/tmp\/out\.json/);
  assert.match(prompt, /bad verdict/);
  assert.match(prompt, /Do not modify/);
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-tail-'));
  const logFile = path.join(dir, 'x.log');
  fs.writeFileSync(logFile, `${'a'.repeat(100)}TAIL-END`, 'utf8');
  assert.match(readLogTail(logFile, 20), /TAIL-END$/);
  assert.match(readLogTail(logFile, 20), /^a+TAIL-END$|TAIL-END$/);
  fs.rmSync(dir, { recursive: true, force: true });
});

test('7508.13 config: aligned defaults (step 35m < hard 45m, forceLLM 25m) and runner honors hardTimeoutMs', async () => {
  assert.equal(DEFAULT_STEP_TIMEOUT_MS, 35 * 60_000);
  assert.equal(DEFAULT_HARD_TIMEOUT_MS, 45 * 60_000);
  assert.equal(DEFAULT_FORCE_LLM_STALL_AFTER_MS, 25 * 60_000);
  const def = buildConfig({ stateDir: '/tmp/verify-timeouts' });
  assert.equal(def.timeouts.stepTimeoutMs, 35 * 60_000);
  assert.equal(def.timeouts.hardTimeoutMs, 45 * 60_000);
  assert.equal(def.timeouts.forceLlmStallAfterMs, 25 * 60_000);
  assert.ok(def.timeouts.forceLlmStallAfterMs < def.timeouts.stepTimeoutMs);
  assert.ok(def.timeouts.stepTimeoutMs < def.timeouts.hardTimeoutMs);

  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-hard-'));
  for (const [overrides, expected] of [
    [{ stepTimeoutMs: 60 * 60_000, hardTimeoutMs: 45 * 60_000 }, 45 * 60_000],
    [{ stepTimeoutMs: 20 * 60_000, hardTimeoutMs: 45 * 60_000 }, 20 * 60_000],
  ]) {
    const cfg = buildConfig({ stateDir: dir, sandboxMode: 'host', allowUnsafeHost: true, ...overrides });
    let captured;
    const res = await runValidatedStage({
      config: cfg,
      modelSpec: { model: 'm/one' },
      prompt: 'p',
      outputFile: path.join(dir, 'out.json'),
      validate: (v) => ({ ok: true, value: v }),
      stepDir: dir,
      logPath: path.join(dir, 'h.log'),
      title: 'hard',
      attemptRunner: async (opts) => {
        captured = opts.hardTimeoutMs;
        return { ok: true, exitCode: 0, timedOut: false, rateLimited: false, durationMs: 1, outputTail: '{"final":true}' };
      },
    });
    assert.equal(res.ok, true);
    assert.equal(captured, expected);
  }
  fs.rmSync(dir, { recursive: true, force: true });
});

test('7508.2/7508.12/7508.34 sandbox: networkMode, auth isolation, $HOME rw, .gitconfig dst, sanitized env, worktree gitdir', () => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-sb7508-'));
  const fakeHome = path.join(tmp, 'home');
  const stateDir = path.join(tmp, 'state');
  const stepDir = path.join(stateDir, 'items', 'X');
  fs.mkdirSync(path.join(fakeHome, '.local', 'share', 'opencode'), { recursive: true });
  fs.writeFileSync(path.join(fakeHome, '.local', 'share', 'opencode', 'auth.json'), '{"k":1}', 'utf8');
  fs.writeFileSync(path.join(fakeHome, '.gitconfig'), '[user]\n', 'utf8');

  // git worktree fixture: wt/.git file -> main/.git/worktrees/wt, commondir -> main/.git
  const mainGit = path.join(tmp, 'main', '.git');
  const wtGitDir = path.join(mainGit, 'worktrees', 'wt');
  fs.mkdirSync(wtGitDir, { recursive: true });
  fs.writeFileSync(path.join(wtGitDir, 'commondir'), '../..\n', 'utf8');
  const wtRepo = path.join(tmp, 'wt');
  fs.mkdirSync(wtRepo, { recursive: true });
  fs.writeFileSync(path.join(wtRepo, '.git'), `gitdir: ${wtGitDir}\n`, 'utf8');
  assert.deepEqual(resolveGitWorktreeDirs(wtRepo), [wtGitDir, mainGit]);

  const invNone = buildSandboxInvocation({
    image: 'ubuntu:24.04',
    containerName: 'sb-none',
    innerCmd: 'opencode',
    innerArgs: ['run'],
    stepDir,
    stateDir,
    workspaceAccess: WORKSPACE_ACCESS.RW,
    writableRepos: [wtRepo],
    networkMode: 'none',
    includeOpencodeAuth: false,
    hostHome: fakeHome,
  });
  const joinedNone = invNone.args.join(' ');
  const sb = invNone.sandboxHome;
  assert.ok(joinedNone.includes('--network=none'));
  assert.ok(joinedNone.includes('--cap-drop=ALL'));
  assert.ok(joinedNone.includes('--security-opt=no-new-privileges'));
  assert.ok(joinedNone.includes('--pids-limit=512'));
  assert.ok(joinedNone.includes('WP_TOKEN='));
  assert.ok(joinedNone.includes('WAYPOINT_TOKEN='));
  assert.ok(joinedNone.includes(`WAYPOINT_CONFIG_DIR=${path.join(sb.xdgConfig, 'waypoint-disabled')}`));
  assert.equal(joinedNone.includes('opencode/auth.json'), false, 'basalt/local must never receive auth.json');
  assert.ok(!sb.authFile, 'includeOpencodeAuth=false must not produce sb.authFile');
  assert.ok(joinedNone.includes(`src=${sb.sbHome},dst=${sb.sbHome}`), '$HOME must be bind-mounted rw');
  assert.equal(joinedNone.includes(`src=${sb.sbHome},dst=${sb.sbHome},readonly`), false);
  assert.ok(joinedNone.includes(`dst=${path.join(sb.sbHome, '.gitconfig')},readonly`));
  assert.equal(joinedNone.includes(`dst=${path.join(fakeHome, '.gitconfig')}`), false);
  // worktree gitdir + commondir mounted rw like the repo
  assert.ok(joinedNone.includes(`src=${wtGitDir},dst=${wtGitDir}`));
  assert.equal(joinedNone.includes(`src=${wtGitDir},dst=${wtGitDir},readonly`), false);
  assert.ok(joinedNone.includes(`src=${mainGit},dst=${mainGit}`));
  cleanupSandboxHome(sb);

  const invAuth = buildSandboxInvocation({
    image: 'ubuntu:24.04',
    containerName: 'sb-auth',
    innerCmd: 'opencode',
    innerArgs: ['run'],
    stepDir,
    stateDir,
    networkMode: 'bridge',
    includeOpencodeAuth: true,
    hostHome: fakeHome,
  });
  const joinedAuth = invAuth.args.join(' ');
  const sb2 = invAuth.sandboxHome;
  assert.ok(sb2.authFile && fs.existsSync(sb2.authFile), 'authFile must exist outside xdgData');
  assert.equal(sb2.authFile.startsWith(sb2.xdgData), false);
  assert.ok(
    joinedAuth.includes(
      `src=${sb2.authFile},dst=${path.join(sb2.xdgData, 'opencode', 'auth.json')},readonly`
    )
  );
  const env = buildSanitizedWaypointEnv(sb2);
  assert.equal(env.HOME, sb2.sbHome);
  assert.equal(env.XDG_CONFIG_HOME, sb2.xdgConfig);
  assert.equal(env.XDG_DATA_HOME, sb2.xdgData);
  assert.equal(env.WP_TOKEN, '');
  assert.equal(env.WAYPOINT_TOKEN, '');
  assert.equal(env.WAYPOINT_CONFIG_DIR, path.join(sb2.xdgConfig, 'waypoint-disabled'));
  cleanupSandboxHome(sb2);
  assert.equal(fs.existsSync(invAuth.sandboxHome.authFile), false, 'cleanup removes sibling authFile');

  const sbOff = prepareSandboxHome(path.join(stateDir, '.sandbox-homes'), fakeHome, {
    includeOpencodeAuth: false,
  });
  assert.ok(!sbOff.authFile);
  assert.equal(fs.existsSync(path.join(sbOff.xdgData, 'opencode', 'auth.json')), false);
  cleanupSandboxHome(sbOff);

  assert.throws(
    () =>
      buildSandboxInvocation({
        image: 'ubuntu:24.04',
        containerName: 'sb-bad',
        innerCmd: 'true',
        innerArgs: [],
        stepDir,
        stateDir,
        networkMode: 'bogus',
        hostHome: fakeHome,
      }),
    /networkMode/
  );
  fs.rmSync(tmp, { recursive: true, force: true });
});

test('7508.3/7508.21 runner: stall probe chain walks freeFallbacks to basalt Qwen4 and probe race guards exist', () => {
  const chain = buildStallProbeChain({
    model: 'opencode/deepseek-v4.1-flash-free',
    freeFallbacks: ['opencode/muse-ember-1.1-free'],
  });
  assert.deepEqual(chain.slice(0, 2), ['opencode/deepseek-v4.1-flash-free', 'opencode/muse-ember-1.1-free']);
  assert.ok(chain.includes('basalt-eshu/qwen4-35b-a3b-abliterated'), 'chain must fall back to local Qwen4');
  const chain2 = buildStallProbeChain({ model: 'opencode/deepseek-v4.1-flash-free' });
  assert.ok(chain2.includes('basalt-eshu/qwen4-35b-a3b-abliterated'));
  const src = fs.readFileSync(new URL('./lib/runner.mjs', import.meta.url), 'utf8');
  assert.match(src, /logStream\.on\('error', \(\) => \{\}\)/);
  assert.match(src, /let workerExited = false;/);
  assert.match(src, /let activeProbeCancel = null;/);
  assert.match(src, /includeOpencodeAuth: !String\(model \|\| ''\)\.startsWith\('basalt-'\)/);
  assert.match(src, /buildSanitizedWaypointEnv/);
});

test('7508.7 state lock: live/EPERM/fresh-empty refused, dead/stale-corrupt atomically reclaimed', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-lock-'));
  const lock = path.join(dir, 'state.lock');
  const writeLock = (content, ageMs = 0) => {
    fs.writeFileSync(lock, content, 'utf8');
    if (ageMs > 0) {
      const t = new Date(Date.now() - ageMs);
      fs.utimesSync(lock, t, t);
    }
  };

  writeLock(JSON.stringify({ pid: process.pid, startedAt: 'x' }));
  assert.throws(() => acquireStateLock(dir), /holds lock/);
  assert.ok(fs.existsSync(lock));

  const origKill = process.kill;
  process.kill = (pid, sig) => {
    const e = new Error('eperm');
    e.code = 'EPERM';
    throw e;
  };
  try {
    writeLock(JSON.stringify({ pid: 999999, startedAt: 'x' }));
    assert.throws(() => acquireStateLock(dir), /holds lock/);
  } finally {
    process.kill = origKill;
  }
  assert.ok(fs.existsSync(lock), 'EPERM lock must never be deleted');

  writeLock('');
  assert.throws(() => acquireStateLock(dir), /holds lock/);
  assert.ok(fs.existsSync(lock), 'fresh empty lock must never be deleted');

  writeLock(JSON.stringify({ pid: 999999, startedAt: 'x' }));
  const unlockDead = acquireStateLock(dir);
  assert.equal(JSON.parse(fs.readFileSync(lock, 'utf8')).pid, process.pid);
  unlockDead();

  writeLock('not-json{', 10_000);
  const unlockStale = acquireStateLock(dir);
  assert.equal(JSON.parse(fs.readFileSync(lock, 'utf8')).pid, process.pid);
  unlockStale();
  fs.rmSync(dir, { recursive: true, force: true });
});

test('7508.7b loadState: corrupt/invalid throws, v1 migrates', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-load-'));
  fs.writeFileSync(path.join(dir, 'state.json'), '{broken', 'utf8');
  assert.throws(() => loadState(dir, 'a'), /Corrupt state file/);
  fs.writeFileSync(path.join(dir, 'state.json'), JSON.stringify({ nope: true }), 'utf8');
  assert.throws(() => loadState(dir, 'a'), /Invalid state schema/);
  fs.writeFileSync(
    path.join(dir, 'state.json'),
    JSON.stringify({
      adapter: 'a',
      items: { K: { key: 'K', bucket: 'pending', stage1: { ok: true }, dismissMessage: 'hi' } },
      order: ['K'],
    }),
    'utf8'
  );
  const migrated = loadState(dir, 'a');
  assert.equal(migrated.version, 2);
  assert.equal(migrated.items.K.stages.stage1.ok, true);
  assert.equal(migrated.items.K.meta.dismissMessage, 'hi');
  assert.deepEqual(migrated.items.K.attempts, []);
  fs.rmSync(dir, { recursive: true, force: true });
});

test('7508.14/7508.31 upsert + resetItemForNewRound: full reset and closed_external reappearance', () => {
  const state = createInitialState('mock');
  const item = { id: 1, key: 'WP:R-1', project: 'WP', kind: 'question', title: 'T', url: 'u', createdAt: 'c', updatedAt: '2026-01-01T00:00:00Z', body: 'x'.repeat(100) };
  upsertItems(state, [item]);
  let rec = state.items['WP:R-1'];
  assert.equal(rec.raw.body, undefined, 'raw must be compact (no 12KB body)');
  assert.deepEqual(Object.keys(rec.raw).sort(), ['createdAt', 'id', 'key', 'kind', 'project', 'title', 'updatedAt', 'url']);
  assert.deepEqual(rec.stageRetries, {});

  rec.stages = { stage1: { ok: true } };
  rec.meta = { dismissMessage: 'm' };
  rec.stageRetries = { stage1: 2 };
  rec.retryCount = 3;
  rec.finalReason = 'done';
  rec.applyError = 'err';
  rec.bucket = CORE_BUCKETS.CLOSED_EXTERNAL;
  rec.stage0 = { shortCircuit: true };
  upsertItems(state, [item]); // same version, but reappears after external close
  assert.equal(rec.bucket, CORE_BUCKETS.PENDING);
  assert.equal(rec.stage0, null);
  assert.deepEqual(rec.stages, {});
  assert.deepEqual(rec.meta, {});
  assert.deepEqual(rec.stageRetries, {});
  assert.equal(rec.retryCount, 0);
  assert.equal(rec.finalReason, '');
  assert.equal(rec.applyError, '');
  assert.equal(rec.round, 2);
  assert.ok(rec.attempts.length >= 1, 'prior round archived into attempts');

  rec.stages = { stage1: { ok: true } };
  resetItemForNewRound(rec, { reason: 'outer', resetStage0: false });
  assert.equal(rec.round, 3);
  assert.equal(rec.bucket, CORE_BUCKETS.PENDING);
});

test('7508.4/7508.5 Stage 0 rules: all five positive ruleIds + Rule3/Rule5 negatives', () => {
  const base = {
    key: 'WP:R-1',
    project: 'WP',
    kind: 'question',
    title: 'Something needs deciding here',
    body: 'Details about the thing',
    safety: { verdict: 'clear', current: true },
    createdAt: '2026-01-01T00:00:00Z',
  };

  const r1 = evaluateDeterministicRequestRules({
    request: { ...base, title: 'Nothing is merging into Jess/waypoint main', body: 'PR #12 stalled' },
    linkedPRs: [{ repo: 'Jess/waypoint', number: 12, state: 'merged' }],
    totalExtractedPRs: 1,
  });
  assert.equal(r1.shortCircuit, true);
  assert.equal(r1.ruleId, 'rule1_stall_nag');
  assert.equal(r1.bucket, REQUEST_BUCKETS.DETERMINISTIC_DISMISS);

  const r2 = evaluateDeterministicRequestRules({
    request: { ...base, title: 'Review and merge PR #12', body: 'Please merge #12' },
    linkedPRs: [{ repo: 'Jess/waypoint', number: 12, state: 'merged' }],
    totalExtractedPRs: 1,
  });
  assert.equal(r2.shortCircuit, true);
  assert.equal(r2.ruleId, 'rule2_merged_pr_blocker');

  const r3 = evaluateDeterministicRequestRules({
    request: base,
    openRequests: [
      { ...base, key: 'WP:R-2', createdAt: '2026-01-02T00:00:00Z' },
    ],
  });
  assert.equal(r3.shortCircuit, true);
  assert.equal(r3.ruleId, 'rule3_exact_duplicate');
  assert.equal(r3.duplicateOf, 'WP:R-2');

  const r3distinctBody = evaluateDeterministicRequestRules({
    request: base,
    openRequests: [{ ...base, key: 'WP:R-2', createdAt: '2026-01-02T00:00:00Z', body: 'Completely different body' }],
  });
  assert.equal(r3distinctBody.shortCircuit, false);

  const r3distinctCmd = evaluateDeterministicRequestRules({
    request: { ...base, kind: 'command', body: 'run the deploy check' },
    openRequests: [
      { ...base, key: 'WP:R-2', kind: 'command', createdAt: '2026-01-02T00:00:00Z', body: 'run something else entirely' },
    ],
  });
  assert.equal(r3distinctCmd.shortCircuit, false);

  const r3cmdExact = evaluateDeterministicRequestRules({
    request: { ...base, kind: 'command', body: 'run the check', issue: { key: 'WP-9' }, cells: [], files: [], tool: null, questions: [] },
    openRequests: [
      { ...base, key: 'WP:R-2', kind: 'command', createdAt: '2026-01-02T00:00:00Z', body: 'run the check', issue: { key: 'WP-9' }, cells: [], files: [], tool: null, questions: [] },
    ],
  });
  assert.equal(r3cmdExact.shortCircuit, true);
  assert.equal(r3cmdExact.duplicateOf, 'WP:R-2');

  const r3emptyTitle = evaluateDeterministicRequestRules({
    request: { ...base, title: '   ' },
    openRequests: [{ ...base, key: 'WP:R-2', title: '   ', createdAt: '2026-01-02T00:00:00Z' }],
  });
  assert.equal(r3emptyTitle.shortCircuit, false);

  const r4 = evaluateDeterministicRequestRules({
    request: base,
    originTask: { key: 'WP-5', status: 'Canceled', category: 'canceled' },
  });
  assert.equal(r4.shortCircuit, true);
  assert.equal(r4.ruleId, 'rule4_origin_canceled');

  const r5 = evaluateDeterministicRequestRules({
    request: base,
    originTask: null,
    linkedIssues: [{ key: 'WP-7', status: 'Canceled', category: 'canceled' }],
    linkedPRs: [],
    totalExtractedIssues: 1,
  });
  assert.equal(r5.shortCircuit, true);
  assert.equal(r5.ruleId, 'rule5_linked_issue_canceled');

  const r5origin = evaluateDeterministicRequestRules({
    request: base,
    originTask: { key: 'WP-5', status: 'In Progress', category: 'in_progress' },
    linkedIssues: [{ key: 'WP-7', status: 'Canceled', category: 'canceled' }],
    linkedPRs: [],
    totalExtractedIssues: 1,
  });
  assert.equal(r5origin.shortCircuit, false);

  const r5partial = evaluateDeterministicRequestRules({
    request: base,
    originTask: null,
    linkedIssues: [{ key: 'WP-7', status: 'Canceled', category: 'canceled' }],
    linkedPRs: [],
    totalExtractedIssues: 2,
  });
  assert.equal(r5partial.shortCircuit, false);
});

test('7508.9/7508.35 normalizeRequestDetail maps Go struct tags with capped limits; buckets split exported', () => {
  assert.equal(REQUEST_ADAPTER_LIMITS.maxDiffChars, 4000);
  assert.equal(REQUEST_ADAPTER_LIMITS.maxToolInputChars, 4000);
  assert.equal(REQUEST_ADAPTER_LIMITS.maxNoteChars, 4000);
  assert.equal(ADAPTER_CORE_BUCKETS.PENDING, 'pending');
  assert.equal(ADAPTER_BUCKETS.DETERMINISTIC_DISMISS, 'deterministic_dismiss');
  assert.equal(REQUEST_BUCKETS.PENDING, 'pending');
  assert.equal(REQUEST_BUCKETS.VERIFIED_DISMISS, ADAPTER_BUCKETS.VERIFIED_DISMISS);

  const detail = normalizeRequestDetail(
    {
      title: 'T',
      body: 'B',
      files: [
        {
          path: 'a.go',
          base_sha: 'abc123',
          delete: true,
          new: false,
          additions: 3,
          deletions: 1,
          outside: true,
          diff: 'x'.repeat(5000),
        },
      ],
      tool: { name: 'bash', input: { cmd: 'ls' } },
      tool_input: { bogus: true },
      note: 'n'.repeat(5000),
      notes: 'should not be used',
      cells: [
        {
          n: 1,
          label: 'build',
          machine: 'm1',
          command: 'c'.repeat(5000),
          runs: Array.from({ length: 7 }, (_, i) => ({ id: i, command: 'run', state: 'done', output: 'o'.repeat(5000) })),
        },
      ],
    },
    { key: 'WP:R-1', kind: 'command' }
  );
  assert.deepEqual(detail.files[0], {
    path: 'a.go',
    baseSha: 'abc123',
    delete: true,
    new: false,
    additions: 3,
    deletions: 1,
    outside: true,
    diff: 'x'.repeat(4000),
  });
  assert.deepEqual(detail.tool, { name: 'bash', input: JSON.stringify({ cmd: 'ls' }) });
  assert.equal(detail.note.length, 4000);
  assert.equal(detail.toolInput, undefined);
  assert.equal(detail.notes, undefined);
  assert.equal(detail.cells[0].machine, 'm1');
  assert.equal(detail.cells[0].command.length, 4000);
  assert.equal(detail.cells[0].runs.length, 5);
  assert.equal(detail.cells[0].runs[0].output.length, 4000);
});

test('7508.10 readWaypointConfig honors WAYPOINT_SERVER/WAYPOINT_TOKEN over file and without file', () => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-wpcfg-'));
  const envOnly = readWaypointConfig(tmp, {
    WAYPOINT_SERVER: 'https://env.example.com/',
    WAYPOINT_TOKEN: 'envtok',
  });
  assert.equal(envOnly.server, 'https://env.example.com');
  assert.equal(envOnly.token, 'envtok');

  const home = path.join(tmp, 'home');
  const cfgDir = path.join(home, '.config', 'waypoint');
  fs.mkdirSync(cfgDir, { recursive: true });
  fs.writeFileSync(path.join(cfgDir, 'config.json'), JSON.stringify({ server: 'https://file.example.com', token: 'filetok' }), 'utf8');
  const overridden = readWaypointConfig(home, { WAYPOINT_SERVER: 'https://env.example.com', WAYPOINT_TOKEN: 'envtok' });
  assert.equal(overridden.server, 'https://env.example.com');
  assert.equal(overridden.token, 'envtok');
  const fromFile = readWaypointConfig(home, {});
  assert.equal(fromFile.server, 'https://file.example.com');
  assert.throws(() => readWaypointConfig(tmp, {}), /config|Missing|ENOENT/i);
  fs.rmSync(tmp, { recursive: true, force: true });
});

test('7508.15 grounding: traversal rejected and #1 does not match #199', () => {
  const repo = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-ground-'));
  const repoRoot = path.join(repo, 'repo');
  fs.mkdirSync(repoRoot, { recursive: true });
  fs.writeFileSync(path.join(repoRoot, 'real.txt'), 'hi', 'utf8');
  fs.writeFileSync(path.join(repo, 'outside.txt'), 'secret', 'utf8');
  const rec = {
    key: 'WP:R-9',
    stage0: {
      linkedPRs: [{ repo: 'Jess/waypoint', number: 1 }],
      readOnlyRepos: [repoRoot],
    },
  };
  assert.equal(validateRequestGrounding({ evidence: [{ source: '#1', detail: 'real PR one' }] }, rec).ok, true);
  assert.equal(validateRequestGrounding({ evidence: [{ source: '#199', detail: 'fake PR span' }] }, rec).ok, false);
  assert.equal(validateRequestGrounding({ evidence: [{ source: 'Jess/waypoint#199', detail: 'fake repo PR' }] }, rec).ok, false);
  assert.equal(validateRequestGrounding({ evidence: [{ source: '../../../etc/hosts', detail: 'traversal attempt' }] }, rec).ok, false);
  assert.equal(validateRequestGrounding({ evidence: [{ source: '../outside.txt', detail: 'parent escape file' }] }, rec).ok, false);
  assert.equal(validateRequestGrounding({ evidence: [{ source: 'real.txt', detail: 'existing in-repo file' }] }, rec).ok, true);
  fs.rmSync(repo, { recursive: true, force: true });
});

test('7508.20 resolvers: server safety pending/flagged blocks dismiss, per-stage retry counts independent', () => {
  const recPending = {
    stage0: { request: { safety: { verdict: 'pending', current: true } } },
    stageRetries: { stage1: 0, stage2: 0, stage3: 0 },
    retryCount: 0,
  };
  const recFlagged = {
    stage0: { request: { safety: { verdict: 'flagged', current: true } } },
    stageRetries: { stage1: 0, stage2: 0, stage3: 0 },
    retryCount: 0,
  };
  const recClear = {
    stage0: { request: { safety: { verdict: 'clear', current: true } } },
    stageRetries: { stage1: 0, stage2: 0, stage3: 0 },
    retryCount: 0,
  };
  const s1Dismiss = {
    ok: true,
    value: {
      verdict: 'propose_dismiss',
      reason_code: 'duplicate',
      safety_assessment: 'safe',
      safety_notes: 'looks fine',
      summary: 'Duplicate of an existing request now',
      confidence: 'high',
      dismiss_message: 'Duplicate request here',
      evidence: [{ source: 'evidence.json', detail: 'evidence detail ok' }],
    },
  };
  assert.equal(resolvePostStage1(s1Dismiss, recPending).bucket, REQUEST_BUCKETS.ESCALATED);
  assert.equal(resolvePostStage1(s1Dismiss, recFlagged).bucket, REQUEST_BUCKETS.NEEDS_HUMAN_REWRITE);
  const s1Stale = { ok: true, value: { ...s1Dismiss.value, reason_code: 'stale_merged_or_closed' } };
  assert.equal(resolvePostStage1(s1Stale, recFlagged).done, false, 'stale reason passes flagged gate at Stage 1');

  const s2Approve = {
    ok: true,
    value: { verdict: 'APPROVE', safety_confirmed: 'safe', critique: 'Agreed with dismissal fully now' },
  };
  assert.equal(resolvePostStage2(s1Dismiss.value, s2Approve, recPending).bucket, REQUEST_BUCKETS.ESCALATED);
  assert.equal(resolvePostStage2(s1Dismiss.value, s2Approve, recFlagged).bucket, REQUEST_BUCKETS.ESCALATED);
  assert.equal(resolvePostStage2(s1Dismiss.value, s2Approve, recClear).done, false);

  const s3Approve = {
    ok: true,
    value: { verdict: 'APPROVE_DISMISS', safety_confirmed: 'safe', rationale: 'Independently verified dismissal now', dismiss_message: 'Stale request dismissed' },
  };
  assert.equal(resolvePostStage3(s1Dismiss.value, s3Approve, recPending).bucket, REQUEST_BUCKETS.ESCALATED);
  assert.equal(resolvePostStage3(s1Dismiss.value, s3Approve, recFlagged).bucket, REQUEST_BUCKETS.ESCALATED);
  assert.equal(resolvePostStage3(s1Dismiss.value, s3Approve, recClear).bucket, REQUEST_BUCKETS.VERIFIED_DISMISS);

  const recIndependent = { stage0: { request: { safety: { verdict: 'clear', current: true } } }, stageRetries: { stage1: 0, stage2: 0, stage3: 0 }, retryCount: 99 };
  const s1out = resolvePostStage1({ ok: false, transient: true, error: 'HTTP 503' }, recIndependent);
  assert.equal(s1out.bucket, REQUEST_BUCKETS.DEFERRED);
  assert.equal(s1out.incrementStageRetry, 'stage1');
  const recExhausted = { stageRetries: { stage1: 2 }, retryCount: 0 };
  assert.equal(
    resolvePostStage1({ ok: false, transient: true, error: 'HTTP 503' }, recExhausted).bucket,
    REQUEST_BUCKETS.KEEP_NEEDS_HUMAN
  );
  const recS2fresh = { stage0: recClear.stage0, stageRetries: { stage1: 2, stage2: 0 }, retryCount: 2 };
  const s2out = resolvePostStage2(s1Dismiss.value, { ok: false, transient: true, error: 'HTTP 503' }, recS2fresh);
  assert.equal(s2out.bucket, REQUEST_BUCKETS.DEFERRED);
  assert.equal(s2out.incrementStageRetry, 'stage2');
});

function mockFetch(routes, captured = []) {
  return async (url, opts = {}) => {
    const u = String(url);
    captured.push({ url: u, opts });
    for (const [needle, handler] of routes) {
      if (u.includes(needle)) {
        const out = typeof handler === 'function' ? handler(u, opts) : handler;
        if (out && out.__status) {
          return {
            ok: false,
            status: out.__status,
            json: async () => out.body,
            text: async () => String(out.body ?? ''),
          };
        }
        return { ok: true, status: 200, json: async () => out, text: async () => JSON.stringify(out) };
      }
    }
    return { ok: false, status: 404, json: async () => ({}), text: async () => 'not mocked' };
  };
}

function applyRec(overrides = {}) {
  return {
    key: 'WP:R-1',
    project: 'WP',
    bucket: 'verified_dismiss',
    meta: { dismissMessage: 'Stale and safe to dismiss now' },
    finalReason: 'Verified stale',
    stage0: {
      request: {
        updatedAt: '2026-01-01T00:00:00Z',
        safety: { verdict: 'clear', current: true },
        adversarialReview: { verdict: 'appropriate' },
      },
      linkedPRs: [{ repo: 'Jess/waypoint', number: 12, state: 'merged' }],
      originTask: { key: 'WP-100', category: 'canceled', status: 'Canceled' },
      linkedIssues: [],
      ...overrides.stage0,
    },
    ...Object.fromEntries(Object.entries(overrides).filter(([k]) => k !== 'stage0')),
  };
}

function applyConfig(tmp, fetchImpl) {
  const cfg = buildConfig({ stateDir: tmp, sandboxMode: 'host', allowUnsafeHost: true });
  cfg.hostHome = tmp;
  cfg.env = { WAYPOINT_SERVER: 'https://wp.example.com', WAYPOINT_TOKEN: 'tok123' };
  cfg.wpBin = '/nonexistent-wp-binary-7508';
  cfg.fetchImpl = fetchImpl;
  return cfg;
}

const happyRoutes = (captured, patchLive = {}, pullsBody = null, issueBody = null, dupState = 'open') => [
  [
    '/api/v1/requests/WP%3AR-1?peek=1',
    () => ({
      state: 'open',
      can_decide: true,
      updated_at: '2026-01-01T00:00:00Z',
      safety: { verdict: 'clear', current: true },
      adversarial_review: { verdict: 'appropriate' },
      ...patchLive,
    }),
  ],
  ['/api/v1/requests/WP%3AR-2?peek=1', () => ({ state: dupState })],
  [
    '/api/v1/pulls?repo=',
    () =>
      pullsBody ?? { pulls: [{ id: 5, number: 12, repo: 'Jess/waypoint', merged_at: '2026-01-01T00:00:00Z', state: 'merged' }] },
  ],
  ['/api/v1/pulls/5', () => ({ id: 5, state: 'draft' })],
  [
    '/api/v1/issues/WP-100',
    () =>
      issueBody ?? {
        key: 'WP-100',
        title: 'Origin',
        status: { name: 'Canceled', category: 'canceled' },
      },
  ],
  ['/api/v1/issues/WP-200', () => ({ __status: 404, body: 'gone' })],
  ['/decide', () => ({ state: 'dismissed', key: 'WP:R-1' })],
];

test('7508.11/7508.17/7508.19/7508.32 applyAction: HTTP POST decide happy path + preflight restricted-token warning', async () => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-apply-'));
  const captured = [];
  const fetchImpl = mockFetch(happyRoutes(captured), captured);
  const adapter = createWaypointRequestsAdapter();
  const cfg = applyConfig(tmp, fetchImpl);
  const res = await adapter.applyAction(applyRec(), cfg, { fetchImpl });
  assert.equal(res.ok, true, JSON.stringify(res));
  assert.equal(res.nextBucket, REQUEST_BUCKETS.APPLIED_DISMISS);
  const post = captured.find((c) => c.url.includes('/decide'));
  assert.ok(post, 'must POST /decide');
  assert.equal(post.opts.method, 'POST');
  assert.equal(JSON.parse(post.opts.body).decision, 'dismiss');

  const logs = [];
  const preCfg = applyConfig(tmp, mockFetch([['/api/v1/me', () => ({ token: { permissions: ['request:read'] } })]]));
  const pre = await adapter.preflightApply(preCfg, { log: (m) => logs.push(m), fetchImpl: preCfg.fetchImpl });
  assert.equal(pre.ok, true);
  assert.match(logs.join('\n'), /restricted/i);
  fs.rmSync(tmp, { recursive: true, force: true });
});

test('7508.11/7508.19 applyAction fail-closed: can_decide, safety.current, adversarial change, draft PR, lookup error, reopened issue, closed duplicateOf, null linked issue', async () => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-applyfc-'));
  const cfgFor = (routes) => applyConfig(tmp, mockFetch(routes));

  let adapter = createWaypointRequestsAdapter();
  let cfg = cfgFor(happyRoutes([], { can_decide: false }));
  let res = await adapter.applyAction(applyRec(), cfg, { fetchImpl: cfg.fetchImpl });
  assert.equal(res.skipped, true);
  assert.match(res.error, /can_decide|cannot decide/i);

  adapter = createWaypointRequestsAdapter();
  cfg = cfgFor(happyRoutes([], { safety: { verdict: 'clear', current: false } }));
  res = await adapter.applyAction(applyRec(), cfg, { fetchImpl: cfg.fetchImpl });
  assert.equal(res.skipped, true);
  assert.match(res.error, /current|stale/i);

  adapter = createWaypointRequestsAdapter();
  cfg = cfgFor(happyRoutes([], { adversarial_review: { verdict: 'concerns' } }));
  res = await adapter.applyAction(applyRec(), cfg, { fetchImpl: cfg.fetchImpl });
  assert.equal(res.skipped, true);
  assert.match(res.error, /adversarial/i);

  adapter = createWaypointRequestsAdapter();
  cfg = cfgFor(happyRoutes([], {}, { pulls: [{ id: 5, number: 12, repo: 'Jess/waypoint', state: 'open' }] }));
  res = await adapter.applyAction(applyRec(), cfg, { fetchImpl: cfg.fetchImpl });
  assert.equal(res.skipped, true, JSON.stringify(res));
  assert.match(res.error, /PR|draft|open/i);

  adapter = createWaypointRequestsAdapter();
  const errRoutes = happyRoutes([], {}, { __status: 500, body: 'boom' });
  // pulls handler returning __status needs direct route replacement:
  errRoutes[2] = ['/api/v1/pulls?repo=', () => ({ __status: 500, body: 'boom' })];
  cfg = cfgFor(errRoutes);
  res = await adapter.applyAction(applyRec(), cfg, { fetchImpl: cfg.fetchImpl });
  assert.equal(res.skipped, true, JSON.stringify(res));

  adapter = createWaypointRequestsAdapter();
  cfg = cfgFor(
    happyRoutes([], {}, null, { key: 'WP-100', title: 'Origin', status: { name: 'To Do', category: 'todo' } })
  );
  const doneRec = applyRec({
    stage0: { originTask: { key: 'WP-100', category: 'done', status: 'Done' } },
  });
  res = await adapter.applyAction(doneRec, cfg, { fetchImpl: cfg.fetchImpl });
  assert.equal(res.skipped, true);
  assert.match(res.error, /Origin task/);

  adapter = createWaypointRequestsAdapter();
  cfg = cfgFor(happyRoutes([], {}, null, null, 'dismissed'));
  res = await adapter.applyAction(applyRec({ stage0: { duplicateOf: 'WP:R-2' } }), cfg, {
    fetchImpl: cfg.fetchImpl,
  });
  assert.equal(res.skipped, true);
  assert.match(res.error, /duplicateOf|WP:R-2/);

  adapter = createWaypointRequestsAdapter();
  cfg = cfgFor(happyRoutes([]));
  res = await adapter.applyAction(
    applyRec({ stage0: { linkedIssues: [{ key: 'WP-200', category: 'canceled', status: 'Canceled' }] } }),
    cfg,
    { fetchImpl: cfg.fetchImpl }
  );
  assert.equal(res.skipped, true);
  assert.match(res.error, /WP-200|lookup/i);
  fs.rmSync(tmp, { recursive: true, force: true });
});

test('7508.33/7508.38 applyAdapterActions: success/skipped/limit, unknown bucket fails loudly, preflight failure aborts', async () => {
  const mkState = (dir, keys) => {
    const state = createInitialState('mock-apply');
    for (const key of keys) {
      state.items[key] = {
        key,
        bucket: 'verified_dismiss',
        round: 1,
        stages: {},
        attempts: [],
        meta: {},
        stageRetries: {},
        retryCount: 0,
        stage0: null,
        finalReason: '',
        applyError: '',
      };
      state.order.push(key);
    }
    saveStateAtomic(dir, state);
  };
  const baseAdapter = (behavior, extra = {}) => ({
    name: 'mock-apply',
    knownBuckets: ['pending', 'verified_dismiss', 'applied_dismiss'],
    appliedBucket: 'applied_dismiss',
    bucketTones: {},
    async preflightApply() {
      return { ok: true };
    },
    async applyAction(rec) {
      return behavior(rec.key);
    },
    ...extra,
  });

  // success + skipped + limit
  {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-applyact-'));
    mkState(dir, ['A', 'B', 'C']);
    const cfg = buildConfig({ stateDir: dir, sandboxMode: 'host', allowUnsafeHost: true });
    cfg.dryRun = false;
    const adapter = baseAdapter((k) =>
      k === 'A' ? { ok: true, nextBucket: 'applied_dismiss' } : { ok: false, skipped: true, error: 'stale' }
    );
    const out = await applyAdapterActions({ config: cfg, adapter, eligibleBuckets: ['verified_dismiss'], limit: 2, log: () => {} });
    assert.equal(out.attempted, 2);
    assert.equal(out.applied, 1);
    assert.equal(out.skipped, 1);
    assert.equal(out.failed, 0);
    fs.rmSync(dir, { recursive: true, force: true });
  }
  // failed (non-skipped)
  {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-applyfail-'));
    mkState(dir, ['A']);
    const cfg = buildConfig({ stateDir: dir, sandboxMode: 'host', allowUnsafeHost: true });
    cfg.dryRun = false;
    const adapter = baseAdapter(() => ({ ok: false, error: 'server exploded' }));
    const out = await applyAdapterActions({ config: cfg, adapter, eligibleBuckets: ['verified_dismiss'], log: () => {} });
    assert.equal(out.failed, 1);
    fs.rmSync(dir, { recursive: true, force: true });
  }
  // unknown bucket fails loudly
  {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-applyunk-'));
    mkState(dir, ['A']);
    const cfg = buildConfig({ stateDir: dir, sandboxMode: 'host', allowUnsafeHost: true });
    cfg.dryRun = false;
    const adapter = baseAdapter(() => ({ ok: true, nextBucket: 'bogus_bucket' }));
    await assert.rejects(
      () => applyAdapterActions({ config: cfg, adapter, eligibleBuckets: ['verified_dismiss'], log: () => {} }),
      /unknown.*bucket|knownBuckets/i
    );
    fs.rmSync(dir, { recursive: true, force: true });
  }
  // preflight failure aborts before any apply
  {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-applypre-'));
    mkState(dir, ['A']);
    const cfg = buildConfig({ stateDir: dir, sandboxMode: 'host', allowUnsafeHost: true });
    cfg.dryRun = false;
    let applied = false;
    const adapter = baseAdapter(
      () => {
        applied = true;
        return { ok: true };
      },
      {
        async preflightApply() {
          return { ok: false, error: 'nope preflight' };
        },
      }
    );
    await assert.rejects(
      () => applyAdapterActions({ config: cfg, adapter, eligibleBuckets: ['verified_dismiss'], log: () => {} }),
      /preflight failed: nope preflight/
    );
    assert.equal(applied, false);
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('7508.16 dashboard: corrupt state.json returns HTTP 500 without crashing', async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-dash-'));
  fs.writeFileSync(path.join(dir, 'state.json'), '{corrupt', 'utf8');
  const server = startDashboardServer({ stateDir: dir, adapterName: 'x', host: '127.0.0.1', port: 0 });
  await new Promise((r) => server.once('listening', r));
  const port = server.address().port;
  try {
    const api = await fetch(`http://127.0.0.1:${port}/api/state`);
    assert.equal(api.status, 500);
    const body = await api.json();
    assert.match(String(body.error || ''), /Corrupt state file/);
    const home = await fetch(`http://127.0.0.1:${port}/`);
    assert.equal(home.status, 500);
    await home.text();
  } finally {
    await new Promise((r) => server.close(r));
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('7508.29 deterministic command stage: host pass/fail and docker network=none args', async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-det-'));
  const hostCfg = buildConfig({ stateDir: dir, sandboxMode: 'host', allowUnsafeHost: true });
  const stage = (code) => ({
    id: 'gate',
    kind: 'command',
    buildCommand: () => ({ cmd: 'node', args: ['-e', `process.exit(${code})`] }),
  });
  const pass = runDeterministicCommandStage(stage(0), {}, { stepDir: dir, config: hostCfg });
  // runDeterministicCommandStage may be async in docker path; host path returns synchronously-ish
  const passRes = await pass;
  assert.equal(passRes.ok, true);
  const failRes = await runDeterministicCommandStage(stage(3), {}, { stepDir: dir, config: hostCfg });
  assert.equal(failRes.ok, false);
  assert.equal(failRes.exitCode, 3);

  const dockerCfg = buildConfig({ stateDir: dir, sandboxMode: 'docker', dockerImage: 'ubuntu:24.04' });
  const inv = buildDeterministicCommandInvocation(
    { id: 'gate', kind: 'command', buildCommand: () => ({ cmd: 'true', args: [] }) },
    { stage0: { readOnlyRepos: [] } },
    { stepDir: dir, config: dockerCfg, writableRepos: [], readOnlyRepos: [] }
  );
  assert.ok(inv.args.join(' ').includes('--network=none'));

  const bogusCfg = buildConfig({ stateDir: dir, sandboxMode: 'docker', dockerImage: 'ubuntu:24.04' });
  bogusCfg.dockerBin = '/nonexistent-docker-7508';
  const dockerFail = await runDeterministicCommandStage(
    { id: 'gate', kind: 'command', buildCommand: () => ({ cmd: 'true', args: [] }) },
    {},
    { stepDir: dir, config: bogusCfg }
  );
  assert.equal(dockerFail.ok, false, 'docker mode must fail closed, never fall back to host exec');
  fs.rmSync(dir, { recursive: true, force: true });
});

test('7508.30/7508.38/7508.39 orchestrator: compact persisted raw, attempt confidence fields, stage0RuleHits in summary', async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'verify-orch7508-'));
  const cfg = buildConfig({ stateDir: dir, sandboxMode: 'host', allowUnsafeHost: true, maxOuterPasses: 1 });
  const marker = `BODY_MARKER_${'z'.repeat(200)}`;
  const adapter = {
    name: 'mock-compact',
    knownBuckets: ['pending', 'deterministic_dismiss', 'verified_pass'],
    inProgressBuckets: ['pending'],
    externalCloseBucket: CORE_BUCKETS.CLOSED_EXTERNAL,
    appliedBucket: 'applied',
    async listItems() {
      return [
        { id: 1, key: 'TASK-A', project: 'WP', kind: 'question', title: 'A', url: 'u', createdAt: 'c', updatedAt: '2026-01-01T00:00:00Z', body: marker },
        { id: 2, key: 'WP:R-1', project: 'WP', kind: 'question', title: 'Stall', url: 'u', createdAt: 'c', updatedAt: '2026-01-01T00:00:00Z', body: 'other' },
      ];
    },
    async collectEvidence(item) {
      if (item.key === 'WP:R-1') {
        return {
          shortCircuit: true,
          bucket: 'deterministic_dismiss',
          ruleId: 'rule1_stall_nag',
          dismissMessage: 'stale stall nag now dismissed',
          finalReason: 'Stall nag closed',
          readOnlyRepos: [],
        };
      }
      return { shortCircuit: false, readOnlyRepos: [] };
    },
    stages: [
      {
        id: 'det-gate',
        kind: 'command',
        shouldRun: (rec) => !rec.stages?.['det-gate'] && rec.bucket === 'pending',
        buildCommand: () => ({ cmd: 'node', args: ['-e', 'process.exit(0)'] }),
        resolve: (_rec, res) =>
          res.ok ? { done: true, bucket: 'verified_pass', finalReason: 'passed' } : { done: true, bucket: 'pending', finalReason: 'failed' },
      },
    ],
    formatReport: () => '# report',
  };
  const { state } = await runVerifyLoop({
    config: cfg,
    adapter,
    log: () => {},
    runCommandStageFn: async () => ({
      ok: true,
      exitCode: 0,
      durationMs: 5,
      value: {
        final: true,
        verdict: 'PASS',
        confidence: 'low',
        original_verdict: 'PASS',
        downgraded_from_low_confidence: true,
        usage: { total_tokens: 42 },
        summary: 'ok',
      },
    }),
  });
  const stateJson = fs.readFileSync(path.join(dir, 'state.json'), 'utf8');
  assert.equal(stateJson.includes(marker), false, 'state.json must not persist 12KB bodies via raw');
  assert.equal(state.items['TASK-A'].raw.body, undefined);
  const attempt = state.items['TASK-A'].attempts.find((a) => a.stageId === 'det-gate');
  assert.ok(attempt);
  assert.equal(attempt.confidence, 'low');
  assert.equal(attempt.originalVerdict, 'PASS');
  assert.equal(attempt.downgraded, true);
  assert.deepEqual(attempt.usage, { total_tokens: 42 });

  const summary = JSON.parse(fs.readFileSync(path.join(dir, 'verify-summary.json'), 'utf8'));
  assert.equal(summary.stage0RuleHits?.rule1_stall_nag, 1);
  fs.rmSync(dir, { recursive: true, force: true });
});

test('7508.18 Stage 3 prompt + formatReport interpolate configured model labels', () => {
  const adapter = createWaypointRequestsAdapter();
  const cfg = buildConfig({
    stateDir: '/tmp/verify-labels',
    models: {
      investigator: { model: 'custom/inv-1', label: 'CUSTOM-INVESTIGATOR-LABEL' },
      reviewer: { model: 'custom/rev-1', label: 'CUSTOM-REVIEWER-LABEL' },
      crossVerifier: { model: 'custom/cross-1', label: 'CUSTOM-CROSS-LABEL' },
    },
  });
  const rec = {
    key: 'WP:R-1',
    stage0: { readOnlyRepos: [] },
    stages: { stage1: { value: { verdict: 'propose_dismiss' } }, stage2: { value: { verdict: 'APPROVE' } } },
  };
  const stage3 = adapter.stages.find((s) => s.id === 'stage3');
  const prompt = stage3.buildPrompt(rec, {
    evidenceFile: 'evidence.json',
    outputFile: 'out.json',
    rubricText: '',
    config: cfg,
  });
  assert.ok(prompt.includes('CUSTOM-INVESTIGATOR-LABEL'));
  assert.ok(prompt.includes('CUSTOM-REVIEWER-LABEL'));
  assert.equal(prompt.includes('Qwen4'), false);

  const report = adapter.formatReport(
    { order: [], items: {} },
    { status: 'idle', done: 0, total: 0, updatedAt: 'now', counts: {} },
    cfg
  );
  assert.ok(report.includes('CUSTOM-CROSS-LABEL'));
  assert.equal(report.includes('DeepSeek/Muse'), false);
});
