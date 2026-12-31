import fs from 'node:fs';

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

export function validateEvidenceList(evidence) {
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
 * Generic fail-closed JSON envelope validator usable by ANY adapter (audit, mining, UAT, triage).
 * Enforces:
 *  - plain JSON object (rejects arrays/primitives)
 *  - explicit `"final": true` marker (rejects provisional drafts)
 *  - verdict in adapter-declared enum
 *  - confidence in high|medium|low
 *  - non-empty substantive explanation text (>=12 chars)
 *  - non-empty evidence[] array of concrete source/detail citations
 *  - fail-closed automatic downgrade when confidence === 'low' for listed verdicts
 */
export function validateFinalEnvelope(
  obj,
  {
    stageLabel = 'Stage',
    verdicts = [],
    uppercaseVerdict = false,
    summaryFields = ['summary'],
    lowConfidenceDowngrade = {},
    extraValidate = null,
  } = {}
) {
  if (!obj || typeof obj !== 'object' || Array.isArray(obj)) {
    return { ok: false, error: `${stageLabel} output must be a plain JSON object` };
  }
  if (obj.final !== true) {
    return {
      ok: false,
      error: `${stageLabel} output missing required "final": true marker (provisional draft rejected)`,
    };
  }
  const rawVerdict = String(obj.verdict || '').trim();
  const verdict = uppercaseVerdict ? rawVerdict.toUpperCase() : rawVerdict;
  if (!verdicts.includes(verdict)) {
    return {
      ok: false,
      error: `Invalid ${stageLabel} verdict "${verdict}"; expected one of ${verdicts.join(', ')}`,
    };
  }
  const confidence = String(obj.confidence || '').trim().toLowerCase();
  if (!CONFIDENCE_LEVELS.includes(confidence)) {
    return { ok: false, error: `Invalid confidence "${confidence}"; expected high|medium|low` };
  }

  let explanation = '';
  for (const field of summaryFields) {
    const val = String(obj[field] || '').trim();
    if (val) {
      explanation = val;
      break;
    }
  }
  if (explanation.length < 12) {
    return {
      ok: false,
      error: `${summaryFields[0]} must be a substantive explanation (>=12 chars)`,
    };
  }

  const ev = validateEvidenceList(obj.evidence);
  if (!ev.ok) return ev;

  let extra = {};
  if (typeof extraValidate === 'function') {
    const extraRes = extraValidate(obj, { verdict, confidence, explanation, evidence: ev.value });
    if (!extraRes.ok) return extraRes;
    extra = extraRes.value || {};
  }

  const downgraded =
    confidence === 'low' && Object.prototype.hasOwnProperty.call(lowConfidenceDowngrade, verdict)
      ? lowConfidenceDowngrade[verdict]
      : null;

  return {
    ok: true,
    value: {
      final: true,
      verdict: downgraded || verdict,
      original_verdict: verdict,
      downgraded_from_low_confidence: Boolean(downgraded),
      confidence,
      [summaryFields[0]]: downgraded ? `[Auto-downgraded from low-confidence ${verdict}] ${explanation}` : explanation,
      evidence: ev.value,
      ...extra,
    },
  };
}

/**
 * Detects provider free-tier or rate-limit exhaustion in worker logs so we can
 * cleanly defer cross-family verification without silently burning paid quota.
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
    'Do not modify any repository files. If you are unsure, choose the fail-closed conservative verdict.',
  ].join('\n');
}
