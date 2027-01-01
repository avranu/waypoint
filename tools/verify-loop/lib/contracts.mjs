import fs from 'node:fs';

export const CONFIDENCE_LEVELS = Object.freeze(['high', 'medium', 'low']);

/**
 * Removes any stale output file before launching a worker attempt so a prior
 * run's JSON can never satisfy a retried or crashed step. Returns false when
 * the file exists but cannot be removed — callers MUST NOT launch the worker
 * (and therefore never validate) while a stale file may remain.
 */
export function clearStaleOutput(filePath) {
  if (!filePath) return true;
  try {
    if (fs.existsSync(filePath)) fs.unlinkSync(filePath);
    return true;
  } catch {
    return false;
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

  // Single-pass scanner: one left-to-right walk tracks a stack of open '{'
  // positions and inStr/esc state; every time a '}' closes an object we try
  // that matched span exactly once. No span is ever re-scanned, so malformed
  // input costs O(n) instead of O(n^2). Candidates nested inside an outer
  // object are tried before it (both close in order), and the LAST valid
  // plain JSON object wins — matching the former forward scanner's semantics.
  const stack = [];
  let lastValid = null;
  let inStr = false;
  let esc = false;
  for (let i = 0; i < text.length; i++) {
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
    } else if (ch === '{') {
      stack.push(i);
    } else if (ch === '}') {
      const start = stack.pop();
      if (start === undefined) continue;
      try {
        const parsed = JSON.parse(text.slice(start, i + 1));
        if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
          lastValid = parsed;
        }
      } catch {
        // Invalid candidate: keep scanning; other spans may still parse.
      }
    }
  }
  if (lastValid) return { ok: true, source: 'stdout_scan', value: lastValid };

  return { ok: false, error: 'Could not extract a plain JSON object from output' };
}

/**
 * Validates structured evidence citations (requires `{source, detail}` objects with
 * substantive detail; rejects bare unstructured strings).
 */
export function validateEvidenceList(evidence) {
  if (!Array.isArray(evidence) || evidence.length === 0) {
    return { ok: false, error: 'evidence must be a non-empty array of {source, detail} citations' };
  }
  const normalized = [];
  for (const item of evidence) {
    if (item && typeof item === 'object' && !Array.isArray(item)) {
      const source = String(item.source || item.ref || item.path || '').trim();
      const detail = String(item.detail || item.quote || item.fact || item.quote_or_fact || '').trim();
      if (source.length >= 2 && detail.length >= 8) {
        normalized.push({ source, detail });
        continue;
      }
    }
    return {
      ok: false,
      error: 'each evidence entry must be an object with concrete source (>=2 chars) and detail (>=8 chars)',
    };
  }
  return { ok: true, value: normalized };
}

/**
 * Generic fail-closed JSON envelope validator usable by ANY adapter (audit, mining, UAT, triage).
 */
export function validateFinalEnvelope(
  obj,
  {
    stageLabel = 'Stage',
    verdicts = [],
    uppercaseVerdict = false,
    summaryFields = ['summary'],
    minSummaryLength = 20,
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
  const summaryValues = {};
  for (const field of summaryFields) {
    const val = String(obj[field] || '').trim();
    if (val) summaryValues[field] = val;
    if (!explanation && val) {
      explanation = val;
    }
  }
  if (explanation.length < minSummaryLength) {
    return {
      ok: false,
      error: `${summaryFields[0]} must be a substantive explanation (>=${minSummaryLength} chars)`,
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
      // Preserve every caller-declared summary field that was provided —
      // later stages read them, so silently dropping all but the first is data loss.
      ...summaryValues,
      [summaryFields[0]]: downgraded ? `[Auto-downgraded from low-confidence ${verdict}] ${explanation}` : explanation,
      evidence: ev.value,
      ...extra,
    },
  };
}

/**
 * Detects explicit provider free-tier or HTTP quota/rate-limit errors.
 * Deliberately avoids broad regexes like `/\b429\b/` or `/rate limit/` that false-positive
 * when a worker discusses rate-limiting bugs or PR #429 in its reasoning.
 */
export function detectRateOrQuotaLimit(outputText = '') {
  const s = String(outputText || '');
  const patterns = [
    /free usage limit reached/i,
    /switch to an opencode go model/i,
    /(?:http|status|code|error)[\s:=]+429\b/i,
    /429\s+too many requests/i,
    /rate[_\s-]?limit(?:ed)?[_\s-]*(?:exceeded|reached|error)/i,
    /too many requests[\s.:!]*(?:please try again|retry|from)/i,
    /quota\s+exceeded/i,
    /insufficient[_\s-]?quota/i,
  ];
  for (const re of patterns) {
    const m = s.match(re);
    if (m) return { limited: true, match: m[0] };
  }
  return { limited: false, match: '' };
}

export function buildJsonRecoveryPrompt(outputFile, validationError, { readOnly = true } = {}) {
  const lines = [
    'Your previous response did not produce a valid final JSON object.',
    `Validation error: ${validationError}`,
    `Write ONLY a valid plain JSON object to ${outputFile} (and also print it in a \`\`\`json code block) with "final": true matching the exact schema requested.`,
  ];
  if (readOnly) {
    lines.push('Do not modify any repository files. If you are unsure, choose the fail-closed conservative verdict.');
  } else {
    lines.push('If verification is incomplete or uncertain, choose the fail-closed conservative verdict.');
  }
  return lines.join('\n');
}
