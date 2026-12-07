/**
 * Shared client-side search parser, boolean evaluator, and exact-match ranker
 * (WP-840). Mirrors internal/core/searchquery so client-filtered pickers
 * (goals, labels, statuses, assignees, projects, move targets) follow the same
 * operators (quotes, parentheses, AND, OR, NOT, -term) and exact-match-first
 * ranking as server-side search.
 */

type Node =
  | { kind: 'and'; children: Node[] }
  | { kind: 'or'; children: Node[] }
  | { kind: 'not'; inner: Node }
  | { kind: 'term'; text: string; quoted: boolean }

type Tok =
  | { kind: 'word' | 'quoted'; text: string }
  | { kind: 'lparen' | 'rparen' | 'and' | 'or' | 'not' | 'minus'; text: string }

function lex(raw: string): Tok[] {
  const out: Tok[] = []
  let i = 0
  const n = raw.length
  while (i < n) {
    while (i < n && /\s/.test(raw[i])) i++
    if (i >= n) break
    const ch = raw[i]
    if (ch === '(') {
      out.push({ kind: 'lparen', text: '(' })
      i++
      continue
    }
    if (ch === ')') {
      out.push({ kind: 'rparen', text: ')' })
      i++
      continue
    }
    if (ch === '"') {
      let s = ''
      i++
      while (i < n) {
        if (raw[i] === '\\' && i + 1 < n) {
          s += raw[i + 1]
          i += 2
          continue
        }
        if (raw[i] === '"') {
          i++
          break
        }
        s += raw[i]
        i++
      }
      if (s) out.push({ kind: 'quoted', text: s })
      continue
    }
    if (ch === '-' && i + 1 < n && !/\s/.test(raw[i + 1]) && raw[i + 1] !== '-') {
      out.push({ kind: 'minus', text: '-' })
      i++
      continue
    }
    const start = i
    let depth = 0
    while (i < n && !/\s/.test(raw[i])) {
      if (raw[i] === '"') break
      if (raw[i] === '(') depth++
      else if (raw[i] === ')') {
        if (depth === 0) break
        depth--
      }
      i++
    }
    const w = raw.slice(start, i)
    if (w === 'AND') out.push({ kind: 'and', text: w })
    else if (w === 'OR') out.push({ kind: 'or', text: w })
    else if (w === 'NOT') out.push({ kind: 'not', text: w })
    else out.push({ kind: 'word', text: w })
  }
  return out
}

function stripOuterQuotes(s: string): string {
  if (s.length >= 2 && s.startsWith('"') && s.endsWith('"')) {
    const inner = s.slice(1, -1)
    if (!inner.includes('"')) return inner
  }
  return s
}

export interface SearchPlan {
  raw: string
  rawExact: string
  expr: Node | null
  positives: { text: string; quoted: boolean }[]
}

export function parseSearchQuery(rawInput: string): SearchPlan {
  const raw = rawInput.trim()
  const rawExact = stripOuterQuotes(raw)
  if (!raw) return { raw: '', rawExact: '', expr: null, positives: [] }

  const toks = lex(raw)
  let pos = 0

  const combineAnd = (a: Node | null, b: Node | null): Node | null => {
    if (!a) return b
    if (!b) return a
    return {
      kind: 'and',
      children: [
        ...(a.kind === 'and' ? a.children : [a]),
        ...(b.kind === 'and' ? b.children : [b]),
      ],
    }
  }
  const combineOr = (a: Node | null, b: Node | null): Node | null => {
    if (!a) return b
    if (!b) return a
    return {
      kind: 'or',
      children: [...(a.kind === 'or' ? a.children : [a]), ...(b.kind === 'or' ? b.children : [b])],
    }
  }

  const parsePrimary = (): Node | null => {
    const tk = toks[pos]
    if (!tk) return null
    if (tk.kind === 'lparen') {
      pos++
      const inner = parseOr()
      if (toks[pos]?.kind === 'rparen') pos++
      return inner
    }
    if (tk.kind === 'quoted') {
      pos++
      return { kind: 'term', text: tk.text, quoted: true }
    }
    if (tk.kind === 'word') {
      pos++
      return { kind: 'term', text: tk.text, quoted: false }
    }
    return null
  }

  const parseNot = (): Node | null => {
    const tk = toks[pos]
    if (!tk) return null
    if (tk.kind === 'not' || tk.kind === 'minus') {
      pos++
      const inner = parseNot()
      if (!inner) return tk.kind === 'not' ? { kind: 'term', text: tk.text, quoted: false } : null
      return { kind: 'not', inner }
    }
    return parsePrimary()
  }

  const parseAnd = (): Node | null => {
    let left = parseNot()
    while (pos < toks.length) {
      const tk = toks[pos]
      if (tk.kind === 'rparen' || tk.kind === 'or') break
      let explicitAnd = false
      if (tk.kind === 'and') {
        explicitAnd = true
        pos++
      }
      const at = pos
      const right = parseNot()
      // An empty operand such as "()": drop it and keep the AND chain.
      if (!right && pos > at) continue
      if (!right) {
        if (explicitAnd && !left) left = { kind: 'term', text: tk.text, quoted: false }
        break
      }
      left = combineAnd(left, right)
    }
    return left
  }

  const parseOr = (): Node | null => {
    let left = parseAnd()
    while (pos < toks.length && toks[pos].kind === 'or') {
      const tk = toks[pos]
      pos++
      const at = pos
      const right = parseAnd()
      // An empty operand such as "()": drop it and keep the OR chain,
      // so "a OR () OR b" stays "a OR b".
      if (!right && pos > at) continue
      if (!right) {
        if (!left) left = { kind: 'term', text: tk.text, quoted: false }
        break
      }
      left = combineOr(left, right)
    }
    return left
  }

  let expr = parseOr()
  while (pos < toks.length) {
    if (toks[pos].kind === 'rparen') {
      pos++
      continue
    }
    const more = parseOr()
    if (more) expr = combineAnd(expr, more)
    else pos++
  }

  const positives: { text: string; quoted: boolean }[] = []
  const collect = (n: Node | null, neg: boolean) => {
    if (!n) return
    if (n.kind === 'term') {
      if (!neg) positives.push({ text: n.text.toLowerCase(), quoted: n.quoted })
    } else if (n.kind === 'not') {
      collect(n.inner, !neg)
    } else {
      for (const c of n.children) collect(c, neg)
    }
  }
  collect(expr, false)
  return { raw, rawExact, expr, positives }
}

const isWordChar = (ch: string) => /[\p{L}\p{N}]/u.test(ch)
const hasIndexed = (s: string) => /[\p{L}\p{N}]/u.test(s)

/** Mirrors searchquery.ShortWord: <= 2 letters/digits and no CJK/Thai runes. */
function isShortWord(w: string): boolean {
  let n = 0
  for (const ch of w) {
    if (
      /[\p{Script=Han}\p{Script=Hiragana}\p{Script=Katakana}\p{Script=Hangul}\p{Script=Thai}]/u.test(
        ch,
      )
    ) {
      return false
    }
    if (isWordChar(ch)) n++
  }
  return n <= 2
}

function charAtCP(s: string, pos: number): string {
  if (pos < 0 || pos >= s.length) return ''
  const cp = s.codePointAt(pos)
  return cp === undefined ? '' : String.fromCodePoint(cp)
}

function prevCharCP(s: string, pos: number): string {
  if (pos <= 0) return ''
  const lo = s.charCodeAt(pos - 1)
  if (lo >= 0xdc00 && lo <= 0xdfff && pos >= 2) {
    const hi = s.charCodeAt(pos - 2)
    if (hi >= 0xd800 && hi <= 0xdbff) {
      const cp = s.codePointAt(pos - 2)
      return cp === undefined ? s[pos - 1] : String.fromCodePoint(cp)
    }
  }
  return s[pos - 1]
}

function containsWordBounded(haystack: string, needle: string): boolean {
  if (!haystack || !needle) return false
  const needStart = isWordChar(charAtCP(needle, 0))
  const needEnd = isWordChar(prevCharCP(needle, needle.length))
  let idx = haystack.indexOf(needle)
  while (idx !== -1) {
    const startOk = !needStart || idx === 0 || !isWordChar(prevCharCP(haystack, idx))
    const endPos = idx + needle.length
    const endOk = !needEnd || endPos >= haystack.length || !isWordChar(charAtCP(haystack, endPos))
    if (startOk && endOk) return true
    idx = haystack.indexOf(needle, idx + 1)
  }
  return false
}

function splitTokens(s: string): string[] {
  return s.toLowerCase().match(/[\p{L}\p{N}]+/gu) ?? []
}

function containsTokenPhrase(haystack: string, needle: string): boolean {
  const ht = splitTokens(haystack)
  const nt = splitTokens(needle)
  if (!nt.length || nt.length > ht.length) return false
  for (let i = 0; i <= ht.length - nt.length; i++) {
    let ok = true
    for (let j = 0; j < nt.length; j++) {
      if (ht[i + j] !== nt[j]) {
        ok = false
        break
      }
    }
    if (ok) return true
  }
  return false
}

function containsTokenPrefix(haystack: string, needle: string): boolean {
  const ht = splitTokens(haystack)
  const nt = splitTokens(needle)
  if (!nt.length || nt.length > ht.length) return false
  for (let i = 0; i <= ht.length - nt.length; i++) {
    let ok = true
    for (let j = 0; j < nt.length; j++) {
      if (j === nt.length - 1 ? !ht[i + j].startsWith(nt[j]) : ht[i + j] !== nt[j]) {
        ok = false
        break
      }
    }
    if (ok) return true
  }
  return false
}

function termMatches(text: string, quoted: boolean, lowerHaystack: string): boolean {
  const needle = text.toLowerCase().trim()
  if (!needle) return true
  if (!hasIndexed(needle)) return quoted ? lowerHaystack.includes(needle) : true
  if (quoted || isShortWord(needle)) {
    return containsWordBounded(lowerHaystack, needle) || containsTokenPhrase(lowerHaystack, needle)
  }
  return lowerHaystack.includes(needle) || containsTokenPrefix(lowerHaystack, needle)
}

// evalNode mirrors Go searchquery.evalNode: it returns null for a node with no
// matchable term (an unquoted "/" or "-"), which parents skip, so `foo -/`
// means `foo` here as it does on the server.
function evalNode(node: Node, lowerHaystack: string): boolean | null {
  switch (node.kind) {
    case 'term':
      if (!hasMatchableNode(node)) return null
      return termMatches(node.text, node.quoted, lowerHaystack)
    case 'not': {
      const inner = evalNode(node.inner, lowerHaystack)
      return inner === null ? null : !inner
    }
    case 'and': {
      let counted = false
      for (const c of node.children) {
        const m = evalNode(c, lowerHaystack)
        if (m === null) continue
        counted = true
        if (!m) return false
      }
      return counted ? true : null
    }
    case 'or': {
      let counted = false
      for (const c of node.children) {
        const m = evalNode(c, lowerHaystack)
        if (m === null) continue
        counted = true
        if (m) return true
      }
      return counted ? false : null
    }
  }
}

function hasMatchableNode(node: Node | null): boolean {
  if (!node) return false
  switch (node.kind) {
    case 'term': {
      const t = node.text.trim()
      return t !== '' && (node.quoted || hasIndexed(t))
    }
    case 'not':
      return hasMatchableNode(node.inner)
    case 'and':
    case 'or':
      return node.children.some(hasMatchableNode)
  }
}

export function scoreMatch(plan: SearchPlan, label: string, keywords = ''): number {
  const lLabel = label.toLowerCase().trim()
  const lAll = keywords ? `${lLabel} ${keywords.toLowerCase()}` : lLabel
  if (!plan.raw) return 1
  if (!plan.expr || !hasMatchableNode(plan.expr)) return -1
  if (evalNode(plan.expr, lAll) !== true) return -1

  const lRaw = plan.rawExact.toLowerCase()
  const lOrig = plan.raw.toLowerCase()
  let score = 0

  // Mirror Go searchquery.ScoreCandidate weights so client-filtered pickers
  // produce the same ranking as server-side search (3010.16).
  if (lLabel && (lLabel === lRaw || lLabel === lOrig)) score += 500
  if (lRaw.length >= 2 && lLabel) {
    if (containsWordBounded(lLabel, lRaw)) score += 260
    else if (lLabel.includes(lRaw)) score += 180
    if (lOrig !== lRaw && lLabel.includes(lOrig)) score += 120
  }

  let exactCount = 0
  let prefixCount = 0
  let total = 0
  for (const p of plan.positives) {
    if (!hasIndexed(p.text)) continue
    total++
    if (p.quoted) {
      if (containsWordBounded(lLabel, p.text)) score += 200
      else if (lLabel.includes(p.text)) score += 140
    }
    if (containsWordBounded(lLabel, p.text)) {
      exactCount++
    } else if (lLabel.includes(p.text) || containsTokenPrefix(lLabel, p.text)) {
      prefixCount++
    }
  }
  if (total > 0) {
    score += (exactCount / total) * 150
    score += ((exactCount + prefixCount) / total) * 55
    if (exactCount === total) score += 50
  }
  return score
}

/**
 * Filters and ranks items by exact-match relevance while preserving original
 * order on ties.
 */
export function filterAndRankItems<T>(
  items: T[],
  query: string,
  getText: (item: T) => { label: string; keywords?: string; alwaysKeep?: boolean },
): T[] {
  const plan = parseSearchQuery(query)
  if (!plan.raw) return items
  if (!plan.expr || !hasMatchableNode(plan.expr)) {
    return items.filter((item) => getText(item).alwaysKeep)
  }
  const scored: { item: T; score: number; idx: number }[] = []
  for (let idx = 0; idx < items.length; idx++) {
    const item = items[idx]
    const info = getText(item)
    if (info.alwaysKeep) {
      scored.push({ item, score: Number.POSITIVE_INFINITY, idx })
      continue
    }
    const sc = scoreMatch(plan, info.label, info.keywords)
    if (sc >= 0) scored.push({ item, score: sc, idx })
  }
  scored.sort((a, b) => (b.score !== a.score ? b.score - a.score : a.idx - b.idx))
  return scored.map((s) => s.item)
}
