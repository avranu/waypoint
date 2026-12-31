import fs from 'node:fs';
import path from 'node:path';
import {
  validateStage1Output,
  validateStage2Output,
  validateStage3Output,
} from './contracts.mjs';
import { runValidatedStage } from './runner.mjs';
import { ITEM_BUCKETS, loadState, saveStateAtomic, summarizeState, upsertItems } from './state.mjs';

function itemStepDir(stateDir, itemKey) {
  const safe = String(itemKey).replace(/[^a-zA-Z0-9_.-]+/g, '_');
  return path.join(stateDir, 'items', safe);
}

/**
 * Pure decision combiner for Stage 1 -> Stage 2 -> Stage 3 transitions.
 * Enforces fail-closed invariants: NO item can reach `verified_dismiss`
 * without passing Stage 1 (propose_dismiss), Stage 2 (APPROVE), AND Stage 3 (APPROVE_DISMISS).
 */
export function resolvePostStage1(s1) {
  if (!s1 || !s1.ok) {
    return { nextStage: 'done', bucket: ITEM_BUCKETS.KEEP_NEEDS_HUMAN, reason: `Stage 1 failed closed: ${s1?.error || 'unknown'}` };
  }
  const v = s1.value.verdict;
  if (v === 'keep_needs_human' || v === 'unsure_keep') {
    return { nextStage: 'done', bucket: ITEM_BUCKETS.KEEP_NEEDS_HUMAN, reason: s1.value.summary };
  }
  // propose_dismiss, needs_human_rewrite, and agent_can_handle ALL get independent Stage 2 Qwen4 review.
  return { nextStage: 'stage2', bucket: null, reason: '' };
}

export function resolvePostStage2(s1Val, s2) {
  if (!s2 || !s2.ok) {
    return { nextStage: 'done', bucket: ITEM_BUCKETS.ESCALATED, reason: `Stage 2 review failed closed: ${s2?.error || 'unknown'}` };
  }
  const v2 = s2.value.verdict;
  if (s1Val.verdict === 'propose_dismiss') {
    if (v2 === 'APPROVE') {
      return { nextStage: 'stage3', bucket: ITEM_BUCKETS.PENDING_CROSS_VERIFY, reason: '' };
    }
    if (v2 === 'DOWNGRADE_TO_REWRITE') {
      return {
        nextStage: 'done',
        bucket: ITEM_BUCKETS.NEEDS_HUMAN_REWRITE,
        reason: s2.value.critique,
        rewriteNotes: s2.value.rewrite_notes || s1Val.rewrite_notes || s2.value.critique,
      };
    }
    if (v2 === 'REJECT') {
      return { nextStage: 'done', bucket: ITEM_BUCKETS.KEEP_NEEDS_HUMAN, reason: `Stage 2 rejected dismissal: ${s2.value.critique}` };
    }
    return { nextStage: 'done', bucket: ITEM_BUCKETS.ESCALATED, reason: `Stage 2 escalated: ${s2.value.critique}` };
  }

  if (s1Val.verdict === 'needs_human_rewrite') {
    if (v2 === 'APPROVE' || v2 === 'DOWNGRADE_TO_REWRITE') {
      return {
        nextStage: 'done',
        bucket: ITEM_BUCKETS.NEEDS_HUMAN_REWRITE,
        reason: s1Val.summary,
        rewriteNotes: s2.value.rewrite_notes || s1Val.rewrite_notes || s1Val.summary,
      };
    }
    if (v2 === 'REJECT') {
      return { nextStage: 'done', bucket: ITEM_BUCKETS.KEEP_NEEDS_HUMAN, reason: `Stage 2 kept as-is: ${s2.value.critique}` };
    }
    return { nextStage: 'done', bucket: ITEM_BUCKETS.ESCALATED, reason: `Stage 2 escalated rewrite: ${s2.value.critique}` };
  }

  if (s1Val.verdict === 'agent_can_handle') {
    if (v2 === 'APPROVE') {
      return {
        nextStage: 'done',
        bucket: ITEM_BUCKETS.AGENT_CAN_HANDLE,
        reason: s1Val.summary,
        suggestedAgentAction: s1Val.suggested_agent_action || s1Val.summary,
      };
    }
    if (v2 === 'DOWNGRADE_TO_REWRITE') {
      return {
        nextStage: 'done',
        bucket: ITEM_BUCKETS.NEEDS_HUMAN_REWRITE,
        reason: s2.value.critique,
        rewriteNotes: s2.value.rewrite_notes || s2.value.critique,
      };
    }
    if (v2 === 'REJECT') {
      return { nextStage: 'done', bucket: ITEM_BUCKETS.KEEP_NEEDS_HUMAN, reason: `Stage 2 rejected agent-solvable claim: ${s2.value.critique}` };
    }
    return { nextStage: 'done', bucket: ITEM_BUCKETS.ESCALATED, reason: `Stage 2 escalated agent-solvable claim: ${s2.value.critique}` };
  }

  return { nextStage: 'done', bucket: ITEM_BUCKETS.KEEP_NEEDS_HUMAN, reason: s1Val.summary };
}

export function resolvePostStage3(s1Val, s3) {
  if (!s3) {
    return { bucket: ITEM_BUCKETS.ESCALATED, reason: 'Stage 3 missing result' };
  }
  if (!s3.ok && s3.rateLimited) {
    return { bucket: ITEM_BUCKETS.PENDING_CROSS_VERIFY, reason: `Deferred on free-tier limit: ${s3.error}` };
  }
  if (!s3.ok) {
    return { bucket: ITEM_BUCKETS.ESCALATED, reason: `Stage 3 cross-family check failed closed: ${s3.error}` };
  }
  const v3 = s3.value.verdict;
  if (v3 === 'APPROVE_DISMISS') {
    return {
      bucket: ITEM_BUCKETS.VERIFIED_DISMISS,
      reason: s3.value.rationale,
      dismissMessage: s3.value.dismiss_message || s1Val.dismiss_message || s1Val.summary,
    };
  }
  if (v3 === 'REWRITE_FOR_HUMAN') {
    return {
      bucket: ITEM_BUCKETS.NEEDS_HUMAN_REWRITE,
      reason: s3.value.rationale,
      rewriteNotes: s3.value.rewrite_notes || s3.value.rationale,
    };
  }
  if (v3 === 'REJECT_KEEP') {
    return { bucket: ITEM_BUCKETS.KEEP_NEEDS_HUMAN, reason: `Cross-family verifier rejected dismissal: ${s3.value.rationale}` };
  }
  return { bucket: ITEM_BUCKETS.ESCALATED, reason: `Cross-family verifier escalated: ${s3.value.rationale}` };
}

export function writeReports(config, adapter, state) {
  fs.mkdirSync(config.stateDir, { recursive: true });
  const summary = summarizeState(state);
  fs.writeFileSync(
    path.join(config.stateDir, 'triage-summary.json'),
    JSON.stringify(summary, null, 2) + '\n',
    'utf8'
  );
  if (typeof adapter.formatReport === 'function') {
    const md = adapter.formatReport(state, summary);
    fs.writeFileSync(path.join(config.stateDir, 'REPORT.md'), md, 'utf8');
  }
  if (typeof adapter.formatApplyScript === 'function') {
    const sh = adapter.formatApplyScript(state);
    const shPath = path.join(config.stateDir, 'apply-dismissals.sh');
    fs.writeFileSync(shPath, sh, { encoding: 'utf8', mode: 0o755 });
  }
}

export async function runTriageLoop({
  config,
  adapter,
  stage0Only = false,
  crossVerifyOnly = false,
  runStageFn = runValidatedStage,
  log = (msg) => process.stdout.write(`${msg}\n`),
}) {
  const state = loadState(config.stateDir, adapter.name);
  state.status = 'running';
  if (!state.startedAt) state.startedAt = new Date().toISOString();

  log(`[triage] Listing items via adapter=${adapter.name}...`);
  const listed = await adapter.listItems(config);
  upsertItems(state, listed);
  saveStateAtomic(config.stateDir, state);
  log(`[triage] Loaded ${state.order.length} items.`);

  let processed = 0;
  let crossVerifyPausedOnLimit = false;

  for (const key of state.order) {
    if (config.limit > 0 && processed >= config.limit) break;
    const rec = state.items[key];
    if (!rec) continue;

    // Decide whether this item needs work in this pass.
    if (crossVerifyOnly) {
      if (rec.bucket !== ITEM_BUCKETS.PENDING_CROSS_VERIFY) continue;
    } else if (stage0Only) {
      if (rec.stage0) continue;
    } else {
      const needsStage0to2 = rec.bucket === ITEM_BUCKETS.PENDING;
      const needsStage3 =
        rec.bucket === ITEM_BUCKETS.PENDING_CROSS_VERIFY && !crossVerifyPausedOnLimit;
      if (!needsStage0to2 && !needsStage3) continue;
    }

    const stepDir = itemStepDir(config.stateDir, rec.key);
    fs.mkdirSync(stepDir, { recursive: true });
    const evidenceFile = path.join(stepDir, 'evidence.json');

    // --- STAGE 0: Deterministic evidence collection (0 LLM tokens) ---
    if (!rec.stage0) {
      log(`[stage0] Collecting live evidence for ${rec.key}...`);
      const stage0 = await adapter.collectEvidence(rec.raw, config);
      rec.stage0 = stage0;
      fs.writeFileSync(evidenceFile, JSON.stringify(stage0, null, 2) + '\n', 'utf8');

      if (stage0.deterministicDismiss) {
        rec.bucket = ITEM_BUCKETS.DETERMINISTIC_DISMISS;
        rec.finalReason = stage0.deterministicReason || 'Deterministic stale/closed proof';
        rec.dismissMessage = stage0.dismissMessage || rec.finalReason;
        rec.updatedAt = new Date().toISOString();
        saveStateAtomic(config.stateDir, state);
        writeReports(config, adapter, state);
        log(`[stage0] ${rec.key} -> DETERMINISTIC_DISMISS (${rec.finalReason})`);
        processed++;
        continue;
      }
      saveStateAtomic(config.stateDir, state);
    }

    if (stage0Only) {
      processed++;
      continue;
    }

    const readOnlyRepos = Array.isArray(rec.stage0?.readOnlyRepos) ? rec.stage0.readOnlyRepos : [];
    const onHeartbeat = (hb) => {
      state.heartbeat = { itemKey: rec.key, ...hb };
      saveStateAtomic(config.stateDir, state);
    };

    // --- STAGE 1: Qwen4 Evidence Investigator (read-only) ---
    if (!rec.stage1 && rec.bucket === ITEM_BUCKETS.PENDING) {
      const s1Out = path.join(stepDir, 'stage1-output.json');
      const s1Log = path.join(stepDir, 'stage1.log');
      const prompt = adapter.buildStage1Prompt(rec.raw, rec.stage0, evidenceFile, s1Out);
      log(`[stage1:qwen4] Investigating ${rec.key}...`);
      const s1 = await runStageFn({
        config,
        modelSpec: config.models.investigator,
        prompt,
        outputFile: s1Out,
        validate: validateStage1Output,
        stepDir,
        readOnlyRepos,
        logPath: s1Log,
        title: `s1-${rec.key}`,
        onHeartbeat,
      });
      rec.stage1 = s1;
      const d1 = resolvePostStage1(s1);
      if (d1.nextStage === 'done') {
        rec.bucket = d1.bucket;
        rec.finalReason = d1.reason;
        rec.updatedAt = new Date().toISOString();
        saveStateAtomic(config.stateDir, state);
        writeReports(config, adapter, state);
        log(`[stage1] ${rec.key} -> ${rec.bucket}`);
        processed++;
        continue;
      }
      saveStateAtomic(config.stateDir, state);
    }

    // --- STAGE 2: Fresh Independent Qwen4 Adversarial Reviewer (read-only) ---
    if (rec.stage1?.ok && !rec.stage2 && rec.bucket === ITEM_BUCKETS.PENDING) {
      const s2Out = path.join(stepDir, 'stage2-output.json');
      const s2Log = path.join(stepDir, 'stage2.log');
      const prompt = adapter.buildStage2Prompt(rec.raw, rec.stage0, rec.stage1.value, evidenceFile, s2Out);
      log(`[stage2:qwen4-adv] Adversarial review of ${rec.key} (stage1=${rec.stage1.value.verdict})...`);
      const s2 = await runStageFn({
        config,
        modelSpec: config.models.reviewer,
        prompt,
        outputFile: s2Out,
        validate: validateStage2Output,
        stepDir,
        readOnlyRepos,
        logPath: s2Log,
        title: `s2-${rec.key}`,
        onHeartbeat,
      });
      rec.stage2 = s2;
      const d2 = resolvePostStage2(rec.stage1.value, s2);
      if (d2.nextStage === 'done') {
        rec.bucket = d2.bucket;
        rec.finalReason = d2.reason;
        if (d2.rewriteNotes) rec.rewriteNotes = d2.rewriteNotes;
        if (d2.suggestedAgentAction) rec.suggestedAgentAction = d2.suggestedAgentAction;
        rec.updatedAt = new Date().toISOString();
        saveStateAtomic(config.stateDir, state);
        writeReports(config, adapter, state);
        log(`[stage2] ${rec.key} -> ${rec.bucket}`);
        processed++;
        continue;
      }
      rec.bucket = ITEM_BUCKETS.PENDING_CROSS_VERIFY;
      rec.updatedAt = new Date().toISOString();
      saveStateAtomic(config.stateDir, state);
    }

    // --- STAGE 3: Cross-Family Verifier (DeepSeek Free / Muse Ember Free, read-only) ---
    if (rec.bucket === ITEM_BUCKETS.PENDING_CROSS_VERIFY) {
      if (crossVerifyPausedOnLimit) {
        log(`[stage3] ${rec.key} deferred (cross-family free tier rate-limited in this pass)`);
        processed++;
        continue;
      }
      const s3Out = path.join(stepDir, 'stage3-output.json');
      const s3Log = path.join(stepDir, 'stage3.log');
      const prompt = adapter.buildStage3Prompt(
        rec.raw,
        rec.stage0,
        rec.stage1.value,
        rec.stage2.value,
        evidenceFile,
        s3Out
      );
      log(`[stage3:cross-family] Verifying dismissal of ${rec.key}...`);
      const s3 = await runStageFn({
        config,
        modelSpec: config.models.crossVerifier,
        prompt,
        outputFile: s3Out,
        validate: validateStage3Output,
        stepDir,
        readOnlyRepos,
        logPath: s3Log,
        title: `s3-${rec.key}`,
        onHeartbeat,
      });
      rec.stage3 = s3;
      const d3 = resolvePostStage3(rec.stage1.value, s3);
      rec.bucket = d3.bucket;
      rec.finalReason = d3.reason;
      if (d3.dismissMessage) rec.dismissMessage = d3.dismissMessage;
      if (d3.rewriteNotes) rec.rewriteNotes = d3.rewriteNotes;
      if (!s3.ok && s3.rateLimited) {
        crossVerifyPausedOnLimit = true;
        log(`[stage3] Free-tier rate limit hit (${s3.error}); deferring remaining Stage 3 checks without spending paid quota.`);
      } else {
        log(`[stage3] ${rec.key} -> ${rec.bucket}`);
      }
      rec.updatedAt = new Date().toISOString();
      saveStateAtomic(config.stateDir, state);
      writeReports(config, adapter, state);
      processed++;
    }
  }

  state.heartbeat = null;
  const summary = summarizeState(state);
  if ((summary.counts[ITEM_BUCKETS.PENDING] || 0) === 0 && (summary.counts[ITEM_BUCKETS.PENDING_CROSS_VERIFY] || 0) === 0) {
    state.status = 'completed';
    state.completedAt = new Date().toISOString();
  } else if (crossVerifyPausedOnLimit) {
    state.status = 'paused_rate_limit';
  } else {
    state.status = 'idle';
  }
  saveStateAtomic(config.stateDir, state);
  writeReports(config, adapter, state);
  return { state, summary };
}

/**
 * Explicit opt-in dismissal execution (NEVER called automatically in default dry-run mode).
 */
export async function applyVerifiedDismissals({
  config,
  adapter,
  includeDeterministic = true,
  includeVerified = true,
  limit = 0,
  log = (msg) => process.stdout.write(`${msg}\n`),
}) {
  const state = loadState(config.stateDir, adapter.name);
  const eligibleBuckets = new Set();
  if (includeDeterministic) eligibleBuckets.add(ITEM_BUCKETS.DETERMINISTIC_DISMISS);
  if (includeVerified) eligibleBuckets.add(ITEM_BUCKETS.VERIFIED_DISMISS);

  let applied = 0;
  let failed = 0;
  for (const key of state.order) {
    if (limit > 0 && applied >= limit) break;
    const rec = state.items[key];
    if (!rec || !eligibleBuckets.has(rec.bucket)) continue;
    const res = await adapter.applyDismiss(rec, config);
    if (res.ok) {
      rec.bucket = ITEM_BUCKETS.APPLIED_DISMISS;
      rec.appliedAt = new Date().toISOString();
      rec.applyError = '';
      applied++;
      log(`[apply] Dismissed ${rec.key}: ${res.note || rec.dismissMessage}`);
    } else {
      rec.applyError = res.error || 'unknown error';
      failed++;
      log(`[apply] Failed ${rec.key}: ${rec.applyError}`);
    }
    rec.updatedAt = new Date().toISOString();
    saveStateAtomic(config.stateDir, state);
  }
  writeReports(config, adapter, state);
  return { applied, failed, summary: summarizeState(state) };
}
