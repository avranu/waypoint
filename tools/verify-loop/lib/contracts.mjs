import fs from 'node:fs';

export const STAGE1_VERDICTS = Object.freeze([
  'propose_dismiss',
  'needs_human_rewrite',
  'agent_can_handle',
  'keep_needs_human',
  'unsure_keep',
]);

export const DISMISS_REASONS = Object.freeze([
  'stale_merged_or_closed',
  'already_handled',
  'duplicate',
  'superseded',
  'bad_idea_or_wrong_approach',
  'not_for_human_agent_solvable',
  'low_value_noise',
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

export const CONFIDENCE_LEVELS = Object.freeze(['high', 'medium', 'low']);

/**
 * Removes any stale output file before launching a worker attempt so a prior
 * run's JSON can never satisfy a retried or crashed step.
 */
export function clearStaleOutput(filePath) {
  if (!filePath) return;
  try {
    if (fs.existsSync(filePath)) fs.unlinkSync(filePath);
  } catch {
    // Best-effort cleanup; validation still fails closed if unreadable.
  }
}

/**
 * Extracts a plain JSON object from a file (preferred) or trailing stdout text.
 * Rejects arrays, primitives, and malformed JSON.
 */
export function readOrExtractJsonObject(filePath, stdoutTail = '') {
  if (filePath && fs.existsSync(filePath)) {
    try {
      const raw = fs.readFileSync(filePath, 'utf8').trim();
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        return { ok: true, source: 'file', value: parsed };
      }
      return { ok: false, error: 'Output file is not a plain JSON object' };
    } catch (err) {
      return { ok: false, error: `Output file JSON parse error: ${err.message}` };
    }
  }

  const text = String(stdoutTail || '').trim();
  if (!text) return { ok: false, error: 'No output file written and stdout empty' };

  // Try fenced ```json ... ``` blocks from last to first.
  const fenced = [...text.matchAll(/```(?:json)?\s*([\s\S]*?)```/gi)].reverse();
  for (const m of fenced) {
    try {
      const parsed = JSON.parse(m[1].trim());
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        return { ok: true, source: 'stdout_fence', value: parsed };
      }
    } catch {
      // keep searching
    }
  }

  // Fallback: scan balanced top-level JSON objects from the end.
  for (let end = text.lastIndexOf('}'); end >= 0; end = text.lastIndexOf('}', end - 1)) {
    let depth = 0;
    let inStr = false;
    let esc = false;
    for (let i = end; i >= 0; i--) {
      const ch = text[i];
      if (inStr) {
        if (esc) {
          esc = false;
        } else if (ch === '\\') {
          esc = true;
        } else if (ch === '"') {
          inStr = false;
        }
        continue;
      }
      if (ch === '"') {
        inStr = true;
      } else if (ch === '}') {
        depth++;
      } else if (ch === '{') {
        depth--;
        if (depth === 0) {
          const candidate = text.slice(i, end + 1);
          try {
            const parsed = JSON.parse(candidate);
            if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
              return { ok: true, source: 'stdout_scan', value: parsed };
            }
          } catch {
            // continue scanning
          }
          break;
        }
      }
    }
  }

  return { ok: false, error: 'Could not extract a plain JSON object from output' };
}

function validateEvidenceList(evidence) {
  if (!Array.isArray(evidence) || evidence.length === 0) {
    return { ok: false, error: 'evidence must be a non-empty array of concrete citations' };
  }
  const normalized = [];
  for (const item of evidence) {
    if (typeof item === 'string' && item.trim().length >= 8) {
      normalized.push({ source: 'citation', detail: item.trim() });
      continue;
    }
    if (item && typeof item === 'object' && !Array.isArray(item)) {
      const source = String(item.source || item.ref || item.path || '').trim();
      const detail = String(item.detail || item.quote || item.fact || item.quote_or_fact || '').trim();
      if (source && detail.length >= 6) {
        normalized.push({ source, detail });
        continue;
      }
    }
    return { ok: false, error: 'each evidence entry must cite a concrete source and factual detail' };
  }
  return { ok: true, value: normalized };
}

/**
 * Fail-closed validator for Stage 1 (Qwen4 Investigator).
 */
export function validateStage1Output(obj) {
  if (!obj || typeof obj !== 'object' || Array.isArray(obj)) {
    return { ok: false, error: 'Stage 1 output must be a plain JSON object' };
  }
  if (obj.final !== true) {
    return { ok: false, error: 'Stage 1 output missing required "final": true marker (provisional draft rejected)' };
  }
  const verdict = String(obj.verdict || '').trim();
  if (!STAGE1_VERDICTS.includes(verdict)) {
    return { ok: false, error: `Invalid Stage 1 verdict "${verdict}"; expected one of ${STAGE1_VERDICTS.join(', ')}` };
  }
  const confidence = String(obj.confidence || '').trim().toLowerCase();
  if (!CONFIDENCE_LEVELS.includes(confidence)) {
    return { ok: false, error: `Invalid confidence "${confidence}"; expected high|medium|low` };
  }
  const summary = String(obj.summary || '').trim();
  if (summary.length < 12) {
    return { ok: false, error: 'summary must be a substantive explanation (>=12 chars)' };
  }
  const ev = validateEvidenceList(obj.evidence);
  if (!ev.ok) return ev;

  let reasonCode = String(obj.reason_code || '').trim();
  if (verdict === 'propose_dismiss') {
    if (!DISMISS_REASONS.includes(reasonCode)) {
      return {
        ok: false,
        error: `propose_dismiss requires valid reason_code (${DISMISS_REASONS.join(', ')}), got "${reasonCode}"`,
      };
    }
    // Fail-closed rule: low-confidence dismissal proposals are never allowed to proceed as dismiss.
    if (confidence === 'low') {
      return {
        ok: true,
        value: {
          final: true,
          verdict: 'unsure_keep',
          original_verdict: 'propose_dismiss',
          reason_code: reasonCode,
          confidence,
          summary: `[Auto-downgraded from low-confidence dismiss] ${summary}`,
          evidence: ev.value,
          rewrite_notes: String(obj.rewrite_notes || '').trim(),
          suggested_agent_action: String(obj.suggested_agent_action || '').trim(),
          dismiss_message: String(obj.dismiss_message || '').trim(),
        },
      };
    }
  } else {
    reasonCode = reasonCode || '';
  }

  return {
    ok: true,
    value: {
      final: true,
      verdict,
      reason_code: reasonCode,
      confidence,
      summary,
      evidence: ev.value,
      rewrite_notes: String(obj.rewrite_notes || '').trim(),
      suggested_agent_action: String(obj.suggested_agent_action || '').trim(),
      dismiss_message: String(obj.dismiss_message || '').trim(),
    },
  };
}

/**
 * Fail-closed validator for Stage 2 (Independent Qwen4 Adversarial Reviewer).
 */
export function validateStage2Output(obj) {
  if (!obj || typeof obj !== 'object' || Array.isArray(obj)) {
    return { ok: false, error: 'Stage 2 output must be a plain JSON object' };
  }
  if (obj.final !== true) {
    return { ok: false, error: 'Stage 2 output missing required "final": true marker' };
  }
  const verdict = String(obj.verdict || '').trim().toUpperCase();
  if (!STAGE2_VERDICTS.includes(verdict)) {
    return { ok: false, error: `Invalid Stage 2 verdict "${verdict}"; expected one of ${STAGE2_VERDICTS.join(', ')}` };
  }
  const confidence = String(obj.confidence || '').trim().toLowerCase();
  if (!CONFIDENCE_LEVELS.includes(confidence)) {
    return { ok: false, error: `Invalid confidence "${confidence}"; expected high|medium|low` };
  }
  const critique = String(obj.critique || obj.summary || '').trim();
  if (critique.length < 12) {
    return { ok: false, error: 'critique must be a substantive explanation (>=12 chars)' };
  }
  const ev = validateEvidenceList(obj.evidence);
  if (!ev.ok) return ev;

  // Fail closed: low-confidence APPROVE becomes ESCALATE.
  const effectiveVerdict = verdict === 'APPROVE' && confidence === 'low' ? 'ESCALATE' : verdict;

  return {
    ok: true,
    value: {
      final: true,
      verdict: effectiveVerdict,
      original_verdict: verdict,
      confidence,
      critique,
      evidence: ev.value,
      counter_evidence: Array.isArray(obj.counter_evidence) ? obj.counter_evidence.map(String) : [],
      rewrite_notes: String(obj.rewrite_notes || '').trim(),
    },
  };
}

/**
 * Fail-closed validator for Stage 3 (Cross-Family Verifier: DeepSeek / Muse Ember).
 */
export function validateStage3Output(obj) {
  if (!obj || typeof obj !== 'object' || Array.isArray(obj)) {
    return { ok: false, error: 'Stage 3 output must be a plain JSON object' };
  }
  if (obj.final !== true) {
    return { ok: false, error: 'Stage 3 output missing required "final": true marker' };
  }
  const verdict = String(obj.verdict || '').trim().toUpperCase();
  if (!STAGE3_VERDICTS.includes(verdict)) {
    return { ok: false, error: `Invalid Stage 3 verdict "${verdict}"; expected one of ${STAGE3_VERDICTS.join(', ')}` };
  }
  const confidence = String(obj.confidence || '').trim().toLowerCase();
  if (!CONFIDENCE_LEVELS.includes(confidence)) {
    return { ok: false, error: `Invalid confidence "${confidence}"; expected high|medium|low` };
  }
  const rationale = String(obj.rationale || obj.summary || '').trim();
  if (rationale.length < 12) {
    return { ok: false, error: 'rationale must be a substantive explanation (>=12 chars)' };
  }
  const ev = validateEvidenceList(obj.evidence);
  if (!ev.ok) return ev;

  // Fail closed: low-confidence APPROVE_DISMISS becomes NEEDS_STRONGER_REVIEW.
  const effectiveVerdict =
    verdict === 'APPROVE_DISMISS' && confidence === 'low' ? 'NEEDS_STRONGER_REVIEW' : verdict;

  return {
    ok: true,
    value: {
      final: true,
      verdict: effectiveVerdict,
      original_verdict: verdict,
      confidence,
      rationale,
      evidence: ev.value,
      dismiss_message: String(obj.dismiss_message || '').trim(),
      rewrite_notes: String(obj.rewrite_notes || '').trim(),
    },
  };
}

/**
 * Detects provider free-tier or rate-limit exhaustion in worker logs so we can
 * cleanly defer Stage 3 without silently burning paid quota or failing items.
 */
export function detectRateOrQuotaLimit(outputText = '') {
  const s = String(outputText || '');
  const patterns = [
    /free usage limit reached/i,
    /switch to an opencode go model/i,
    /rate[_\s-]?limit/i,
    /too many requests/i,
    /\b429\b/,
    /quota exceeded/i,
    /insufficient[_\s-]?quota/i,
  ];
  for (const re of patterns) {
    const m = s.match(re);
    if (m) return { limited: true, match: m[0] };
  }
  return { limited: false, match: '' };
}

export function buildJsonRecoveryPrompt(outputFile, validationError) {
  return [
    'Your previous response did not produce a valid final JSON object.',
    `Validation error: ${validationError}`,
    `Write ONLY a valid plain JSON object to ${outputFile} (and also print it in a \`\`\`json code block) with "final": true matching the exact schema requested.`,
    'Do not modify any repository files. If you are unsure, choose the fail-closed conservative verdict (keep/reject/escalate).',
  ].join('\n');
}
