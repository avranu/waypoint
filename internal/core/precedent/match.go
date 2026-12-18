package precedent

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Candidate and hit kinds for deterministic precedent lookup (WP-2515).
const (
	KindOpenRequest     = "open_request"
	KindAnsweredRequest = "answered_request"
	KindDecision        = "decision"
	KindGlossary        = "glossary"

	DefaultMaxHits          = 3
	DefaultMaxHintChars     = 600
	DefaultMaxAnsweredItems = 3
	DefaultMaxAnsweredChars = 500
	DefaultMinScore         = 0.35

	MaxHitTitleRunes   = 80
	MaxHitSummaryRunes = 140
)

// Query describes a question or task topic being checked for duplicates or precedent.
type Query struct {
	Title         string
	Question      string
	Body          string
	ProjectKey    string
	IssueID       int64
	ParentIssueID int64
}

// Candidate is an existing request, decision, or glossary term to compare against.
type Candidate struct {
	Kind       string
	ID         int64
	Ref        string
	Title      string
	Body       string
	Answer     string
	State      string
	ProjectKey string
	IssueID    int64
	UpdatedAt  int64
	FTSRank    float64
}

// Hit is a ranked, compact precedent or duplicate match.
type Hit struct {
	Kind       string  `json:"kind"`
	ID         int64   `json:"id"`
	Ref        string  `json:"ref,omitempty"`
	Title      string  `json:"title"`
	Summary    string  `json:"summary"`
	State      string  `json:"state,omitempty"`
	ProjectKey string  `json:"project_key,omitempty"`
	Score      float64 `json:"score"`
	OpenCmd    string  `json:"open_cmd,omitempty"`
}

// LookupResult is the output of pre-ask dedup and precedent lookup.
type LookupResult struct {
	OpenDuplicate *Hit   `json:"open_duplicate,omitempty"`
	Hits          []Hit  `json:"hits"`
	HintText      string `json:"hint_text,omitempty"`
}

// AnsweredSummary is a compact one-line representation of a decided request
// for wp next and wp brief surfaces.
type AnsweredSummary struct {
	ID        int64  `json:"id"`
	Ref       string `json:"ref"`
	Title     string `json:"title"`
	Answer    string `json:"answer"`
	State     string `json:"state"`
	IssueKey  string `json:"issue_key,omitempty"`
	UpdatedAt int64  `json:"updated_at,omitempty"`
}

// RankOptions configures RankPrecedents.
type RankOptions struct {
	MaxHits          int
	MinScore         float64
	MaxChars         int
	IncludeSameIssue bool // surface same-issue/parent answered requests without token overlap (for wp brief / wp next)
}

var stopwords = map[string]bool{
	"the": true, "a": true, "an": true, "is": true, "are": true,
	"to": true, "for": true, "of": true, "in": true, "on": true,
	"with": true, "should": true, "we": true, "can": true, "do": true,
	"does": true, "this": true, "that": true, "it": true, "be": true,
	"or": true, "and": true, "if": true, "please": true, "how": true,
	"what": true, "which": true, "when": true, "where": true, "why": true,
	"from": true, "by": true, "at": true, "as": true, "about": true,
	"into": true, "have": true, "has": true, "not": true, "use": true,
	"using": true, "our": true, "your": true, "my": true, "you": true,
	"i": true, "will": true, "would": true, "could": true, "may": true,
	"might": true, "need": true, "want": true, "there": true, "here": true,
	"any": true, "some": true, "all": true, "no": true, "yes": true,
	"than": true, "then": true, "so": true, "but": true, "now": true,
}

var definitionCueTokens = map[string]bool{
	"define": true, "definition": true, "mean": true, "meaning": true,
	"explain": true, "terminology": true, "glossary": true, "term": true,
	"stand": true, "refer": true,
}

var (
	anchorIssueRE    = regexp.MustCompile(`\b([A-Z][A-Z0-9]{1,9})-(\d+)\b`)
	anchorHyphenIDRE = regexp.MustCompile(`(?i)\b([A-Z][A-Z0-9]{1,9})-(\d+)\b`)
	anchorADRRE      = regexp.MustCompile(`(?i)\b(?:[A-Z][A-Z0-9]{1,9}-)?ADR-?(\d+)\b`)
	anchorReqRE      = regexp.MustCompile(`(?i)\b(?:[A-Z0-9]+:)?R-?(\d+)\b`)
	anchorPRRE       = regexp.MustCompile(`(?i)(?:\bPR\s*#?|\B#)(\d+)\b`)
	anchorVerRE      = regexp.MustCompile(`(?i)\bv(\d+(?:\.\d+)*)\b`)
	anchorNumRE      = regexp.MustCompile(`\b(\d+)\b`)
)

// nonIssuePrefixes are common technical standards, encodings, hashes, protocols,
// and hardware/model identifiers written as PREFIX-NUMBER (e.g. UTF-8, SHA-256,
// RFC-9110, ISO-8601) that must never be treated as issue-key anchors.
var nonIssuePrefixes = map[string]bool{
	"utf": true, "iso": true, "rfc": true, "sha": true, "md": true,
	"aes": true, "rsa": true, "des": true, "ecdsa": true, "ed": true,
	"hmac": true, "tls": true, "ssl": true, "http": true, "https": true,
	"grpc": true, "json": true, "yaml": true, "xml": true, "html": true,
	"css": true, "sql": true, "ieee": true, "posix": true, "ansi": true,
	"ascii": true, "base": true, "oauth": true, "oidc": true, "jwt": true,
	"saml": true, "fips": true, "nist": true, "cve": true, "cwe": true,
	"owasp": true, "arm": true, "x86": true, "amd": true, "ec": true,
	"k8s": true, "ipv": true, "tcp": true, "udp": true, "pkcs": true,
	"pbkdf": true, "hkdf": true, "crc": true, "xxh": true, "es": true,
	"pep": true, "wcag": true, "soc": true, "pci": true, "gpt": true,
	"llama": true, "claude": true, "gemini": true, "qwen": true, "mistral": true,
	"e2e": true, "i18n": true, "l10n": true, "a11y": true, "mp": true,
	"h264": true, "x509": true, "p50": true, "p90": true, "p95": true,
	"p99": true, "q1": true, "q2": true, "q3": true, "q4": true,
	"b2b": true, "b2c": true, "l1": true, "l2": true, "l3": true,
	"m1": true, "m2": true, "m3": true, "m4": true, "s3": true,
}

// Normalize lowercases s, strips markdown and punctuation, and collapses whitespace.
func Normalize(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

// Tokens extracts normalized, deduplicated content tokens from s, stripping
// common English stopwords and applying light plural stemming.
func Tokens(s string) []string {
	norm := Normalize(s)
	if norm == "" {
		return nil
	}
	fields := strings.Fields(norm)
	out := make([]string, 0, len(fields))
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		if stopwords[f] {
			continue
		}
		if len(f) == 1 && !isAllDigits(f) {
			continue
		}
		tok := stemLight(f)
		if tok == "" || stopwords[tok] || seen[tok] {
			continue
		}
		seen[tok] = true
		out = append(out, tok)
	}
	return out
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func stemLight(w string) string {
	if len(w) < 4 || isAllDigits(w) {
		return w
	}
	if strings.HasSuffix(w, "ies") && len(w) >= 5 {
		return w[:len(w)-3] + "y"
	}
	if strings.HasSuffix(w, "es") && len(w) >= 5 {
		base := w[:len(w)-2]
		if strings.HasSuffix(base, "sh") || strings.HasSuffix(base, "ch") ||
			strings.HasSuffix(base, "x") || strings.HasSuffix(base, "z") || strings.HasSuffix(base, "s") {
			return base
		}
	}
	if strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") && !strings.HasSuffix(w, "us") && !strings.HasSuffix(w, "is") {
		return w[:len(w)-1]
	}
	return w
}

type anchorSet struct {
	byKind       map[string]map[string]bool
	strong       map[string]bool
	strongTokens map[string]bool
	all          map[string]bool
}

func extractAnchors(s string) anchorSet {
	as := anchorSet{
		byKind:       map[string]map[string]bool{},
		strong:       map[string]bool{},
		strongTokens: map[string]bool{},
		all:          map[string]bool{},
	}
	add := func(kind, val, raw string, strong bool) {
		if as.byKind[kind] == nil {
			as.byKind[kind] = map[string]bool{}
		}
		as.byKind[kind][val] = true
		as.all[kind+":"+val] = true
		if strong {
			as.strong[kind+":"+val] = true
			for _, tok := range Tokens(raw) {
				as.strongTokens[tok] = true
			}
		}
	}
	// Strip matched strong spans so their embedded digits are not re-counted as plain numbers.
	masked := s
	for _, m := range anchorADRRE.FindAllStringSubmatch(s, -1) {
		add("adr", m[1], m[0], true)
	}
	masked = anchorADRRE.ReplaceAllString(masked, " ")
	for _, m := range anchorReqRE.FindAllStringSubmatch(masked, -1) {
		add("req", m[1], m[0], true)
	}
	masked = anchorReqRE.ReplaceAllString(masked, " ")
	for _, m := range anchorIssueRE.FindAllStringSubmatch(masked, -1) {
		pref := strings.ToLower(m[1])
		if nonIssuePrefixes[pref] {
			continue
		}
		add("issue", pref+"-"+m[2], m[0], true)
	}
	// Mask all hyphenated PREFIX-NUMBER spans (including non-issue standards like
	// UTF-8, ISO-8601, SHA-256, RFC-9110) so their embedded digits are not
	// re-extracted as plain numeric anchors.
	masked = anchorHyphenIDRE.ReplaceAllString(masked, " ")
	for _, m := range anchorPRRE.FindAllStringSubmatch(masked, -1) {
		add("pr", m[1], m[0], true)
	}
	masked = anchorPRRE.ReplaceAllString(masked, " ")
	for _, m := range anchorVerRE.FindAllStringSubmatch(masked, -1) {
		add("ver", strings.ToLower(m[1]), m[0], false)
	}
	masked = anchorVerRE.ReplaceAllString(masked, " ")
	for _, m := range anchorNumRE.FindAllStringSubmatch(masked, -1) {
		add("num", m[1], m[0], false)
	}
	return as
}

// HasConflictingAnchors reports whether a and b both contain explicit entity or
// numeric anchors (PR #680 vs #681, WP-10 vs WP-11, Decision item 0 vs 1, v1 vs v2)
// that are disjoint. When true, the two texts refer to distinct entities/items
// and must not be deduplicated as the same request.
func HasConflictingAnchors(a, b string) bool {
	return anchorsConflict(extractAnchors(a), extractAnchors(b))
}

func anchorsConflict(aa, ab anchorSet) bool {
	if len(aa.all) == 0 || len(ab.all) == 0 {
		return false
	}
	// If both texts have anchors in the same category and share none in that category,
	// they name distinct items (e.g., PR #680 vs PR #681 on the same issue).
	for kind, setA := range aa.byKind {
		setB := ab.byKind[kind]
		if len(setB) == 0 {
			continue
		}
		if !setsOverlap(setA, setB) {
			return true
		}
	}
	return false
}

func withoutToken(set map[string]bool, tok string) map[string]bool {
	if !set[tok] {
		return set
	}
	cp := make(map[string]bool, len(set)-1)
	for k := range set {
		if k != tok {
			cp[k] = true
		}
	}
	return cp
}

func isDefinitionQuery(norm string) bool {
	if norm == "" {
		return false
	}
	for _, p := range []string{
		"what is ", "what are ", "what s ", "whats ",
		"define ", "definition of ", "meaning of ",
		"what does ", "what do ", "explain ",
	} {
		if strings.HasPrefix(norm, p) {
			if p == "what does " || p == "what do " {
				return strings.Contains(norm, " mean") || strings.Contains(norm, " stand for") || strings.Contains(norm, " refer to")
			}
			return true
		}
	}
	padded := " " + norm + " "
	for _, kw := range []string{" mean ", " means ", " meaning ", " define ", " definition ", " terminology ", " glossary "} {
		if strings.Contains(padded, kw) {
			return true
		}
	}
	return false
}

func extraNonDefinitionTokens(qToks, titleToks map[string]bool) int {
	extra := 0
	for t := range qToks {
		if titleToks[t] || definitionCueTokens[t] {
			continue
		}
		extra++
	}
	return extra
}

func countNonAnchorShared(qToks, cToks map[string]bool, qa, ca anchorSet) int {
	n := 0
	for t := range qToks {
		if !cToks[t] {
			continue
		}
		if qa.strongTokens[t] && ca.strongTokens[t] {
			continue
		}
		n++
	}
	return n
}

func setsOverlap(a, b map[string]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

func tokenSet(toks []string) map[string]bool {
	m := make(map[string]bool, len(toks))
	for _, t := range toks {
		m[t] = true
	}
	return m
}

func overlapMetrics(a, b map[string]bool) (shared int, jaccard, containment float64) {
	if len(a) == 0 || len(b) == 0 {
		return 0, 0, 0
	}
	for t := range a {
		if b[t] {
			shared++
		}
	}
	if shared == 0 {
		return 0, 0, 0
	}
	union := len(a) + len(b) - shared
	minLen := len(a)
	if len(b) < minLen {
		minLen = len(b)
	}
	return shared, float64(shared) / float64(union), float64(shared) / float64(minLen)
}

func queryPrimaryText(q Query) string {
	t := strings.TrimSpace(q.Title)
	qs := strings.TrimSpace(q.Question)
	switch {
	case t == "":
		return qs
	case qs == "" || strings.EqualFold(t, qs):
		return t
	default:
		return t + " " + qs
	}
}

func queryFullText(q Query) string {
	base := queryPrimaryText(q)
	if b := strings.TrimSpace(q.Body); b != "" && !strings.Contains(strings.ToLower(base), strings.ToLower(b)) {
		if base == "" {
			return b
		}
		return base + " " + TruncRunes(b, 400)
	}
	return base
}

func candidateMatchText(c Candidate) string {
	t := strings.TrimSpace(c.Title)
	b := strings.TrimSpace(c.Body)
	if b == "" {
		return t
	}
	if t == "" {
		return TruncRunes(b, 400)
	}
	return t + " " + TruncRunes(b, 400)
}

// MatchOpenDuplicate checks whether q duplicates an already-open question request
// in the exact same issue scope. Returns nil when no high-confidence duplicate is found.
func MatchOpenDuplicate(q Query, open []Candidate) *Hit {
	qFull := queryFullText(q)
	qNorm := Normalize(qFull)
	if qNorm == "" {
		return nil
	}
	qToksBase := tokenSet(Tokens(qFull))
	qAnchors := extractAnchors(qFull)
	var best *Hit
	var bestUpdated int64
	var bestID int64

	for _, c := range open {
		// Open dedup must stay within the exact same issue scope (both unscoped, or same issue).
		if q.IssueID != c.IssueID {
			continue
		}
		cText := candidateMatchText(c)
		cNorm := Normalize(cText)
		if cNorm == "" {
			continue
		}
		cAnchors := extractAnchors(cText)
		if anchorsConflict(qAnchors, cAnchors) {
			continue
		}

		score := 0.0
		if qNorm == cNorm {
			score = 1.0
		} else {
			cToks := tokenSet(Tokens(cText))
			qToks := qToksBase
			// When both sides share a PR anchor (e.g. "PR #680" vs "#680"), drop the
			// redundant literal "pr" prefix token so identical asks match cleanly.
			if setsOverlap(qAnchors.byKind["pr"], cAnchors.byKind["pr"]) {
				qToks = withoutToken(qToksBase, "pr")
				cToks = withoutToken(cToks, "pr")
			}
			shared, _, _ := overlapMetrics(qToks, cToks)
			qOnly := len(qToks) - shared
			cOnly := len(cToks) - shared

			// Only dedup fuzzy rephrasings when content tokens are identical (differing
			// only by stopwords/punctuation/pluralization). Never collapse a question
			// that adds or swaps content words (e.g. "...before shipping" vs
			// "...before shipping to production", "sessions" vs "cookies").
			if shared >= 2 && qOnly == 0 && cOnly == 0 {
				score = 0.95
			}
		}

		if score <= 0 {
			continue
		}
		if best == nil || score > best.Score || (score == best.Score && (c.UpdatedAt > bestUpdated || (c.UpdatedAt == bestUpdated && c.ID > bestID))) {
			h := buildHit(c, KindOpenRequest, score)
			best = &h
			bestUpdated = c.UpdatedAt
			bestID = c.ID
		}
	}
	return best
}

// RankPrecedents deterministically scores answered requests, active decisions,
// and glossary entries against q, returning at most MaxHits high-confidence hits.
func RankPrecedents(q Query, cands []Candidate, opts RankOptions) []Hit {
	maxHits := opts.MaxHits
	if maxHits <= 0 {
		maxHits = DefaultMaxHits
	}
	minScore := opts.MinScore
	if minScore <= 0 {
		minScore = DefaultMinScore
	}

	qAll := queryFullText(q)
	qPrimary := queryPrimaryText(q)
	qToks := tokenSet(Tokens(qAll))
	qPrimaryToks := tokenSet(Tokens(qPrimary))
	allowIssueOnly := opts.IncludeSameIssue
	if len(qToks) == 0 && (!allowIssueOnly || (q.IssueID <= 0 && q.ParentIssueID <= 0)) {
		return nil
	}
	qNormPrimary := Normalize(qPrimary)
	qAnchors := extractAnchors(qAll)
	qPrimaryAnchors := extractAnchors(qPrimary)
	qIsDef := isDefinitionQuery(qNormPrimary)

	type scoredHit struct {
		hit       Hit
		updatedAt int64
	}
	byKey := map[string]scoredHit{}

	for _, c := range cands {
		if c.Kind == KindOpenRequest {
			continue
		}
		cText := c.Title + " " + c.Body
		cAnchors := extractAnchors(cText)
		if c.Kind == KindAnsweredRequest && len(qPrimaryToks) > 0 && anchorsConflict(qPrimaryAnchors, cAnchors) {
			continue
		}

		cTitleNorm := Normalize(c.Title)
		cTitleToks := tokenSet(Tokens(c.Title))
		cBodyToks := tokenSet(Tokens(c.Body + " " + c.Answer))
		cAllToks := make(map[string]bool, len(cTitleToks)+len(cBodyToks))
		for t := range cTitleToks {
			cAllToks[t] = true
		}
		for t := range cBodyToks {
			cAllToks[t] = true
		}
		qToksEff := qToks
		qPrimaryToksEff := qPrimaryToks
		if setsOverlap(qAnchors.byKind["pr"], cAnchors.byKind["pr"]) {
			qToksEff = withoutToken(qToks, "pr")
			qPrimaryToksEff = withoutToken(qPrimaryToks, "pr")
			cTitleToks = withoutToken(cTitleToks, "pr")
			cAllToks = withoutToken(cAllToks, "pr")
		}

		titleShared, titleJacc, titleCont := overlapMetrics(qToksEff, cTitleToks)
		bodyShared, _, bodyCont := overlapMetrics(qToksEff, cBodyToks)
		allShared, allJacc, _ := overlapMetrics(qToksEff, cAllToks)
		primTitleShared, primJacc, _ := overlapMetrics(qPrimaryToksEff, cTitleToks)
		primAllShared, _, _ := overlapMetrics(qPrimaryToksEff, cAllToks)

		exactTitle := cTitleNorm != "" && qNormPrimary != "" && qNormPrimary == cTitleNorm

		glossaryDefMatch := false
		if c.Kind == KindGlossary {
			glossaryDefMatch = qIsDef && titleShared > 0 && titleShared == len(cTitleToks) && extraNonDefinitionTokens(qPrimaryToks, cTitleToks) == 0
			glossaryQualified := exactTitle || glossaryDefMatch || (primJacc >= 0.75 && titleShared > 0) || (bodyShared >= 2 && allShared >= 3)
			if !glossaryQualified {
				continue
			}
		}

		sameIssue := c.Kind == KindAnsweredRequest && q.IssueID > 0 && c.IssueID == q.IssueID
		sameParent := c.Kind == KindAnsweredRequest && q.ParentIssueID > 0 && c.IssueID == q.ParentIssueID
		issueOnlyMatch := allowIssueOnly && (sameIssue || sameParent)
		strongAnchor := setsOverlap(qAnchors.strong, cAnchors.strong)
		nonAnchorShared := countNonAnchorShared(qToks, cAllToks, qAnchors, cAnchors)
		nonAnchorOK := !strongAnchor || nonAnchorShared >= 1

		qualified := false
		switch c.Kind {
		case KindGlossary:
			qualified = true
		case KindAnsweredRequest:
			if exactTitle || issueOnlyMatch {
				qualified = true
			} else if allowIssueOnly {
				// Context retrieval (wp brief / wp next): allow broader topic overlap.
				qualified = allShared >= 2 && nonAnchorOK
			} else if len(qPrimaryToksEff) > 0 && nonAnchorOK {
				// Deflection mode: require the answered question's title tokens to be
				// present in the new question AND every content token of the new
				// question to be covered by the answered request (title/body/answer),
				// so swapping or adding an unaddressed qualifier (e.g. "eviction" vs
				// "invalidation", or "...in tests") never deflects a distinct follow-up.
				qPrimMissing := len(qPrimaryToksEff) - primAllShared
				cTitleMissing := len(cTitleToks) - primTitleShared
				minTitleShared := 2
				if len(qPrimaryToksEff) == 1 && len(cTitleToks) == 1 && !strongAnchor {
					minTitleShared = 1
				}
				qualified = qPrimMissing == 0 && cTitleMissing == 0 && primTitleShared >= minTitleShared
			}
		default:
			// Decisions / principles: require exact title, all tokens of a multi-word
			// decision title appearing in the query, or strong multi-token title overlap.
			qualified = exactTitle ||
				(nonAnchorOK && ((titleShared >= 3 && titleCont >= 0.60) ||
					(len(cTitleToks) >= 2 && titleShared == len(cTitleToks) && allShared >= 2)))
		}
		if !qualified {
			continue
		}

		// Weighted deterministic score: title overlap (2x weight) + body/answer overlap (1x weight).
		// Require at least 2 tokens on both sides before applying containment so a 1-word title
		// mentioned incidentally in a longer question does not score 0.50+ on containment alone.
		effTitleCont := 0.0
		if len(cTitleToks) >= 2 && len(qToks) >= 2 {
			effTitleCont = titleCont * 0.65
		}
		titleSignal := maxFloat(titleJacc, maxFloat(effTitleCont, primJacc))
		bodySignal := bodyCont * 0.5
		score := (2.0*titleSignal + 1.0*bodySignal) / 3.0
		score += allJacc * 0.25

		if exactTitle {
			score += 0.35
		}
		if glossaryDefMatch {
			score += 0.45
		}
		if sameIssue {
			if allowIssueOnly {
				score += 0.45
			} else {
				score += 0.15
			}
		} else if sameParent {
			if allowIssueOnly {
				score += 0.36
			} else {
				score += 0.10
			}
		}
		if strongAnchor && nonAnchorShared >= 1 {
			score += 0.15
		}
		if c.FTSRank > 0 {
			bonus := c.FTSRank * 0.05
			if bonus > 0.10 {
				bonus = 0.10
			}
			score += bonus
		}
		if score > 1.0 {
			score = 1.0
		}
		if score < minScore {
			continue
		}
		// Require at least 1 meaningful body/title overlap unless issue-only context retrieval is requested.
		if titleShared == 0 && bodyShared == 0 && !issueOnlyMatch {
			continue
		}

		h := buildHit(c, c.Kind, score)
		k := fmt.Sprintf("%s:%d", h.Kind, h.ID)
		if prev, ok := byKey[k]; !ok || h.Score > prev.hit.Score {
			byKey[k] = scoredHit{hit: h, updatedAt: c.UpdatedAt}
		}
	}

	list := make([]scoredHit, 0, len(byKey))
	for _, s := range byKey {
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].hit.Score != list[j].hit.Score {
			return list[i].hit.Score > list[j].hit.Score
		}
		if list[i].updatedAt != list[j].updatedAt {
			return list[i].updatedAt > list[j].updatedAt
		}
		return list[i].hit.ID > list[j].hit.ID
	})
	if len(list) > maxHits {
		list = list[:maxHits]
	}
	out := make([]Hit, len(list))
	for i, s := range list {
		out[i] = s.hit
	}
	return out
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func buildHit(c Candidate, kind string, score float64) Hit {
	openCmd := ""
	switch kind {
	case KindOpenRequest, KindAnsweredRequest:
		if c.Ref != "" {
			openCmd = "wp request show " + c.Ref
		}
	case KindDecision:
		if c.Ref != "" {
			openCmd = "wp spec " + c.Ref
		} else if c.ID > 0 {
			openCmd = fmt.Sprintf("wp design show %d", c.ID)
		}
	case KindGlossary:
		if c.Title != "" {
			openCmd = fmt.Sprintf("wp define %q", SingleLine(c.Title))
		}
	}
	return Hit{
		Kind:       kind,
		ID:         c.ID,
		Ref:        c.Ref,
		Title:      TruncRunes(SingleLine(c.Title), MaxHitTitleRunes),
		Summary:    ExtractSummary(c, MaxHitSummaryRunes),
		State:      c.State,
		ProjectKey: c.ProjectKey,
		Score:      score,
		OpenCmd:    openCmd,
	}
}

// SingleLine collapses newlines and runs of whitespace into single spaces.
func SingleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// TruncRunes truncates s to at most maxRunes runes, appending "…" if cut.
func TruncRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:maxRunes-1])) + "…"
}

// ExtractSummary extracts a compact one-line summary (at most maxRunes) for c.
func ExtractSummary(c Candidate, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = MaxHitSummaryRunes
	}
	var raw string
	switch c.Kind {
	case KindAnsweredRequest, KindOpenRequest:
		raw = strings.TrimSpace(c.Answer)
		if raw == "" {
			raw = strings.TrimSpace(c.State)
		}
	case KindDecision:
		raw = extractDecisionBody(c.Body)
	case KindGlossary:
		raw = firstSentence(c.Body)
	default:
		raw = firstSentence(c.Body)
	}
	return TruncRunes(SingleLine(raw), maxRunes)
}

func extractDecisionBody(body string) string {
	lines := strings.Split(body, "\n")
	// Prefer an explicit "## Decision" section when present.
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		low := strings.ToLower(strings.TrimLeft(trim, "# "))
		if strings.HasPrefix(trim, "#") && (low == "decision" || strings.HasPrefix(low, "decision:") || strings.HasPrefix(low, "decision ")) {
			var sec []string
			for j := i + 1; j < len(lines); j++ {
				t := strings.TrimSpace(lines[j])
				if strings.HasPrefix(t, "#") {
					break
				}
				if t != "" {
					sec = append(sec, t)
					if len(sec) >= 2 {
						break
					}
				}
			}
			if len(sec) > 0 {
				return firstSentence(strings.Join(sec, " "))
			}
		}
	}
	// Fall back to the first non-heading content line(s).
	var content []string
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			if len(content) > 0 {
				break
			}
			continue
		}
		if strings.HasPrefix(t, "#") {
			continue
		}
		content = append(content, t)
		if len(content) >= 2 {
			break
		}
	}
	if len(content) == 0 {
		return firstSentence(body)
	}
	return firstSentence(strings.Join(content, " "))
}

func firstSentence(s string) string {
	s = SingleLine(s)
	if s == "" {
		return ""
	}
	if idx := strings.Index(s, ". "); idx > 0 && idx < 160 {
		return s[:idx+1]
	}
	return s
}

func kindLabel(k string) string {
	switch k {
	case KindOpenRequest:
		return "open"
	case KindAnsweredRequest:
		return "answered"
	case KindDecision:
		return "decision"
	case KindGlossary:
		return "glossary"
	default:
		return k
	}
}

// FormatHints renders up to maxHits precedent hits into a strictly budgeted
// compact block (len <= maxChars, default 600).
func FormatHints(hits []Hit, maxHits, maxChars int) string {
	if len(hits) == 0 {
		return ""
	}
	if maxHits <= 0 {
		maxHits = DefaultMaxHits
	}
	if maxChars <= 0 {
		maxChars = DefaultMaxHintChars
	}
	if len(hits) > maxHits {
		hits = hits[:maxHits]
	}
	var lines []string
	used := 0
	for _, h := range hits {
		line := formatHitLine(h, MaxHitTitleRunes, MaxHitSummaryRunes)
		sep := 0
		if len(lines) > 0 {
			sep = 1
		}
		if used+sep+len(line) > maxChars {
			rem := maxChars - used - sep
			if rem < 40 {
				if len(lines) == 0 && maxChars > 0 {
					lines = append(lines, truncBytes(line, maxChars))
				}
				break
			}
			line = truncBytes(line, rem)
		}
		lines = append(lines, line)
		used += sep + len(line)
		if used >= maxChars {
			break
		}
	}
	return strings.Join(lines, "\n")
}

func formatHitLine(h Hit, titleCap, summaryCap int) string {
	title := TruncRunes(SingleLine(h.Title), titleCap)
	summary := TruncRunes(SingleLine(h.Summary), summaryCap)
	var b strings.Builder
	fmt.Fprintf(&b, "- [%s]", kindLabel(h.Kind))
	if h.Ref != "" {
		b.WriteByte(' ')
		b.WriteString(h.Ref)
	}
	if title != "" {
		b.WriteByte(' ')
		b.WriteString(title)
	}
	if summary != "" {
		b.WriteString(" -> ")
		b.WriteString(summary)
	}
	if h.OpenCmd != "" {
		fmt.Fprintf(&b, " (%s)", h.OpenCmd)
	}
	return b.String()
}

// FormatAnsweredBlock renders up to maxItems compact answered requests under
// header, strictly bounded to at most maxChars bytes (default 500).
func FormatAnsweredBlock(header string, items []AnsweredSummary, maxItems, maxChars int) string {
	if len(items) == 0 {
		return ""
	}
	if maxItems <= 0 {
		maxItems = DefaultMaxAnsweredItems
	}
	if maxChars <= 0 {
		maxChars = DefaultMaxAnsweredChars
	}
	if len(items) > maxItems {
		items = items[:maxItems]
	}
	var b strings.Builder
	if header != "" {
		if !strings.HasSuffix(header, "\n") {
			header += "\n"
		}
		if len(header) >= maxChars {
			return truncBytes(header, maxChars)
		}
		b.WriteString(header)
	}
	added := 0
	for _, it := range items {
		title := TruncRunes(SingleLine(it.Title), 64)
		ans := TruncRunes(SingleLine(it.Answer), 100)
		if ans == "" {
			ans = it.State
		}
		line := fmt.Sprintf("  - %s %s -> %s (wp request show %s)\n", it.Ref, title, ans, it.Ref)
		if b.Len()+len(line) > maxChars {
			rem := maxChars - b.Len()
			if rem < 32 {
				break
			}
			line = truncBytes(strings.TrimSuffix(line, "\n"), rem-1) + "\n"
		}
		b.WriteString(line)
		added++
		if b.Len() >= maxChars {
			break
		}
	}
	if added == 0 {
		return ""
	}
	return b.String()
}

func truncBytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	ellipsis := "…"
	if maxBytes <= len(ellipsis) {
		limit := maxBytes
		for limit > 0 && !utf8.RuneStart(s[limit]) {
			limit--
		}
		return s[:limit]
	}
	limit := maxBytes - len(ellipsis)
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return strings.TrimRight(s[:limit], " ") + ellipsis
}
