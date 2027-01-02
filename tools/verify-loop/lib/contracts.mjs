import fs from 'node:fs';

export const CONFIDENCE_LEVELS = Object.freeze(['high', 'medium', 'low']);

const MAX_OUTPUT_FILE_BYTES = 16 * 1024 * 1024;

/**
 * Removes any stale output file (including dangling symlinks) before launching
 * a worker attempt so a prior run's JSON can never satisfy a retried or crashed
 * step. Returns false when the file exists but cannot be removed — callers MUST
 * NOT launch the worker while a stale file may remain.
 */
export function clearStaleOutput(filePath) {
  if (!filePath) return true;
  try {
    fs.unlinkSync(filePath);
    return true;
  } catch (err) {
    if (err?.code === 'ENOENT') return true;
    return false;
  }
}

function readRegularFileNoFollow(filePath) {
  let fd;
  try {
    fd = fs.openSync(filePath, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW);
  } catch (err) {
    if (err?.code === 'ENOENT') return { exists: false };
    return {
      exists: true,
      error:
        err?.code === 'ELOOP'
          ? 'Refusing to read symlinked output file'
          : `Output file open error: ${err.message}`,
    };
  }
  try {
    const stat = fs.fstatSync(fd);
    if (!stat.isFile()) {
      return { exists: true, error: 'Output path is not a regular file' };
    }
    if (stat.size > MAX_OUTPUT_FILE_BYTES) {
      return {
        exists: true,
        error: `Output file exceeds maximum size (${stat.size} > ${MAX_OUTPUT_FILE_BYTES} bytes)`,
      };
    }
    const buf = Buffer.alloc(stat.size);
    let offset = 0;
    while (offset < stat.size) {
      const n = fs.readSync(fd, buf, offset, stat.size - offset, offset);
      if (n <= 0) break;
      offset += n;
    }
    return { exists: true, raw: buf.subarray(0, offset).toString('utf8') };
  } finally {
    fs.closeSync(fd);
  }
}

function nextNonWsChar(text, idx) {
  for (let i = idx; i < text.length; i++) {
    const c = text.charCodeAt(i);
    if (c !== 32 && c !== 9 && c !== 10 && c !== 13) return text[i];
  }
  return '';
}

function scanJsonCandidates(text, startIndex, parseBudgetRef) {
  const stack = [];
  const candidates = [];
  let inStr = false;
  let esc = false;
  for (let i = startIndex; i < text.length; i++) {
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
      // Ignore stray prose quotes outside any open '{...}' object so prose
      // like `I said "hi\n{"final":true}` never blinds the JSON scanner.
      if (stack.length > 0) inStr = true;
    } else if (ch === '{') {
      stack.push(i);
    } else if (ch === '}') {
      const start = stack.pop();
      if (start !== undefined) candidates.push([start, i + 1]);
    }
  }

  // Candidates close in left-to-right order (inner before outer, earlier
  // before later). Walking in reverse tests the LAST (and outermost) span
  // first, matching "last valid plain JSON object wins" while returning on
  // the very first parse hit.
  for (let idx = candidates.length - 1; idx >= 0; idx--) {
    const [start, end] = candidates[idx];
    // O(1) structural pre-filter: every valid JSON object starts with `{"` or `{}`.
    const firstInner = nextNonWsChar(text, start + 1);
    if (firstInner !== '"' && firstInner !== '}') continue;
    const len = end - start;
    if (parseBudgetRef.remaining < len) break;
    parseBudgetRef.remaining -= len;
    try {
      const parsed = JSON.parse(text.slice(start, end));
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        return { found: parsed, endedInStr: false, firstUnclosed: -1 };
      }
    } catch {
      // Invalid candidate: continue checking earlier spans within budget.
    }
  }
  return {
    found: null,
    endedInStr: inStr,
    firstUnclosed: stack.length > 0 ? stack[0] : -1,
  };
}

function extractFencedBlocks(text) {
  const blocks = [];
  let pos = 0;
  while (pos < text.length) {
    const open = text.indexOf('```', pos);
    if (open === -1) break;
    let bodyStart = open + 3;
    if (text.slice(bodyStart, bodyStart + 4).toLowerCase() === 'json') {
      bodyStart += 4;
    }
    const close = text.indexOf('```', bodyStart);
    if (close === -1) break;
    const block = text.slice(bodyStart, close).trim();
    if (block) blocks.push(block);
    pos = close + 3;
  }
  return blocks;
}

/**
 * Extracts a plain JSON object from a file (preferred) or trailing stdout text.
 * Rejects symlinks, arrays, primitives, and malformed JSON.
 * Strictly bounded to O(n) time even on adversarial/malformed brace or fence input.
 */
export function readOrExtractJsonObject(filePath, stdoutTail = '') {
  if (filePath) {
    const fileRes = readRegularFileNoFollow(filePath);
    if (fileRes.exists) {
      if (fileRes.error) return { ok: false, error: fileRes.error };
      try {
        const parsed = JSON.parse(fileRes.raw.trim());
        if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
          return { ok: true, source: 'file', value: parsed };
        }
        return { ok: false, error: 'Output file is not a plain JSON object' };
      } catch (err) {
        return { ok: false, error: `Output file JSON parse error: ${err.message}` };
      }
    }
  }

  const text = String(stdoutTail || '').trim();
  if (!text) return { ok: false, error: 'No output file written and stdout empty' };

  const parseBudgetRef = { remaining: Math.max(256 * 1024, text.length * 4) };

  const fenced = extractFencedBlocks(text).reverse();
  for (const block of fenced) {
    if (parseBudgetRef.remaining < block.length) break;
    parseBudgetRef.remaining -= block.length;
    try {
      const parsed = JSON.parse(block);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        return { ok: true, source: 'stdout_fence', value: parsed };
      }
    } catch {
      // keep searching
    }
  }

  if (text.startsWith('{') && text.endsWith('}')) {
    try {
      const parsed = JSON.parse(text);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        return { ok: true, source: 'stdout_scan', value: parsed };
      }
    } catch {
      // Fall through to bounded span scan.
    }
  }

  const firstPass = scanJsonCandidates(text, 0, parseBudgetRef);
  if (firstPass.found) return { ok: true, source: 'stdout_scan', value: firstPass.found };

  // If an unclosed `{` followed by a stray prose `"` poisoned `inStr` in the
  // first pass, retry once starting after that unclosed `{` (still bounded by
  // the same total parse budget).
  if (firstPass.endedInStr && firstPass.firstUnclosed >= 0 && firstPass.firstUnclosed + 1 < text.length) {
    const secondPass = scanJsonCandidates(text, firstPass.firstUnclosed + 1, parseBudgetRef);
    if (secondPass.found) return { ok: true, source: 'stdout_scan', value: secondPass.found };
  }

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
