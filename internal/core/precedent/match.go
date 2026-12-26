package precedent

import (
	"fmt"
	"regexp"
	"slices"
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

	MaxHitTitleRunes     = 110
	MaxHitSummaryRunes   = 140
	MaxInlineAnswerRunes = 60
)

// Query describes a question or task topic being checked for duplicates or precedent.
type Query struct {
	Title            string
	Question         string
	Body             string
	ProjectKey       string
	AncestorProjects []string
	IssueID          int64
	ParentIssueID    int64
}

// Candidate is an existing request, decision, or glossary term to compare against.
type Candidate struct {
	Kind       string
	ID         int64
	Ref        string
	Title      string
	Aliases    []string
	Body       string
	Answer     string
	State      string
	ProjectKey string
	IssueID    int64
	IssueKey   string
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
	IssueKey   string  `json:"issue_key,omitempty"`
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
	IncludeSameIssue bool // advisory context retrieval (wp brief / wp next); never blocks
}

// retrievalStopwords are stripped only when building FTS search terms and
// advisory context overlap (wp brief / wp next). Never used to hard-block asks.
var retrievalStopwords = map[string]bool{
	"the": true, "a": true, "an": true, "is": true, "are": true,
	"to": true, "for": true, "of": true, "in": true, "on": true,
	"with": true, "should": true, "we": true, "can": true, "do": true,
	"does": true, "this": true, "that": true, "it": true, "be": true,
	"or": true, "and": true, "if": true, "please": true, "how": true,
	"what": true, "which": true, "when": true, "where": true, "why": true,
	"from": true, "by": true, "at": true, "as": true, "about": true,
	"into": true, "have": true, "has": true, "use": true, "using": true,
	"our": true, "your": true, "my": true, "you": true, "i": true,
	"will": true, "would": true, "could": true, "may": true, "might": true,
	"need": true, "want": true, "there": true, "here": true, "any": true,
	"some": true, "all": true, "than": true, "then": true, "so": true,
	"but": true, "now": true,
}

// questionFramingWords are strictly neutral interrogative/article/auxiliary
// words that cannot negate meaning or add scope qualifiers when comparing a
// question against an approved decision title. Negations ("not", "no", "never",
// "without"), prepositions/qualifiers ("in", "for", "on", "only", "when", ...),
// and all domain words are intentionally preserved.
var questionFramingWords = map[string]bool{
	"a": true, "an": true, "the": true,
	"is": true, "are": true, "be": true,
	"what": true, "which": true,
	"should": true, "we": true, "do": true, "does": true, "can": true,
	"our": true, "use": true, "using": true,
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

// Tokens extracts normalized, deduplicated content tokens from s for FTS
// candidate retrieval and advisory brief ranking.
func Tokens(s string) []string {
	norm := Normalize(s)
	if norm == "" {
		return nil
	}
	fields := strings.Fields(norm)
	out := make([]string, 0, len(fields))
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		if retrievalStopwords[f] {
			continue
		}
		if len(f) == 1 && !isAllDigits(f) {
			continue
		}
		tok := stemLight(f)
		if tok == "" || retrievalStopwords[tok] || seen[tok] {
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

func framingTokens(s string) []string {
	norm := Normalize(s)
	if norm == "" {
		return nil
	}
	fields := strings.Fields(norm)
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if questionFramingWords[f] {
			continue
		}
		out = append(out, f)
	}
	return out
}

func tokenSet(toks []string) map[string]bool {
	m := make(map[string]bool, len(toks))
	for _, t := range toks {
		m[t] = true
	}
	return m
}

func overlapMetrics(a, b map[string]bool) (shared int, jaccard float64) {
	if len(a) == 0 || len(b) == 0 {
		return 0, 0
	}
	for t := range a {
		if b[t] {
			shared++
		}
	}
	if shared == 0 {
		return 0, 0
	}
	union := len(a) + len(b) - shared
	return shared, float64(shared) / float64(union)
}

func queryFullText(q Query) string {
	t := strings.TrimSpace(q.Title)
	qs := strings.TrimSpace(q.Question)
	b := strings.TrimSpace(q.Body)
	tNorm := Normalize(t)
	qNorm := Normalize(qs)
	bNorm := Normalize(b)

	// MCP create_request combines Title + "\n\n" + Body into Question[0].
	if t != "" && b != "" && qNorm != "" && qNorm == Normalize(t+" "+b) {
		return t + " " + b
	}

	var base string
	switch {
	case t == "":
		base = qs
	case qs == "" || tNorm == qNorm:
		base = t
	default:
		tFrame := framingTokens(t)
		if len(tFrame) >= 2 && slices.Equal(tFrame, framingTokens(qs)) {
			base = qs
		} else {
			base = t + " " + qs
		}
	}

	if bNorm != "" && bNorm != Normalize(base) && bNorm != tNorm && bNorm != qNorm {
		if base == "" {
			return b
		}
		return base + " " + b
	}
	return base
}

func candidateMatchText(c Candidate) string {
	t := strings.TrimSpace(c.Title)
	b := strings.TrimSpace(c.Body)
	if b == "" {
		return t
	}
	bNorm := Normalize(b)
	if bNorm == "" || bNorm == Normalize(t) {
		return t
	}
	if t == "" {
		return b
	}
	return t + " " + b
}

func stripLeadingArticle(s string) string {
	for _, art := range []string{"the ", "a ", "an "} {
		if strings.HasPrefix(s, art) {
			return strings.TrimPrefix(s, art)
		}
	}
	return s
}

func matchGlossaryDeflection(qNormFull, termNorm string) bool {
	if qNormFull == "" || termNorm == "" {
		return false
	}
	if qNormFull == termNorm {
		return true
	}
	for _, p := range []string{
		"what is ", "what are ", "what s ", "whats ",
		"define ", "definition of ", "meaning of ", "explain ",
	} {
		if strings.HasPrefix(qNormFull, p) {
			rest := strings.TrimPrefix(qNormFull, p)
			if rest == termNorm || stripLeadingArticle(rest) == termNorm {
				return true
			}
		}
	}
	for _, p := range []string{"what does ", "what do "} {
		if !strings.HasPrefix(qNormFull, p) {
			continue
		}
		after := strings.TrimPrefix(qNormFull, p)
		for _, suf := range []string{" mean", " stand for", " refer to"} {
			if strings.HasSuffix(after, suf) {
				rest := strings.TrimSuffix(after, suf)
				if rest == termNorm || stripLeadingArticle(rest) == termNorm {
					return true
				}
			}
		}
	}
	return false
}

// sameCoreQuestion reports whether two full normalized texts are identical or
// differ only by neutral question framing words (e.g. "What ..." vs "Which ...",
// "Should we squash the migrations?" vs "Squash migrations?") with at least 2
// preserved tokens in the exact same order.
func sameCoreQuestion(qNorm string, qFrame []string, cNorm string, cFrame []string) bool {
	if qNorm == "" || cNorm == "" {
		return false
	}
	if qNorm == cNorm {
		return true
	}
	return len(cFrame) >= 2 && slices.Equal(qFrame, cFrame)
}

// MatchOpenDuplicate checks whether q duplicates an already-open question
// request in the exact same issue scope (including body and question details).
func MatchOpenDuplicate(q Query, open []Candidate) *Hit {
	qFull := queryFullText(q)
	qNorm := Normalize(qFull)
	if qNorm == "" {
		return nil
	}
	qFrame := framingTokens(qFull)
	var best *Hit
	var bestUpdated int64
	var bestID int64

	for _, c := range open {
		if q.IssueID != c.IssueID {
			continue
		}
		cFull := candidateMatchText(c)
		cNorm := Normalize(cFull)
		if !sameCoreQuestion(qNorm, qFrame, cNorm, framingTokens(cFull)) {
			continue
		}
		score := 0.95
		if qNorm == cNorm {
			score = 1.0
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

// RankPrecedents scores candidates against q.
//
// When opts.IncludeSameIssue is true (advisory context retrieval for wp brief /
// wp next), it surfaces same-issue, parent-issue, and topic-overlapping
// answered requests without blocking anything.
//
// When opts.IncludeSameIssue is false (pre-ask deflection), it applies strict
// deterministic matching across the full query text (including Body) so
// narrower follow-ups, body details, different issues, and ordinary questions
// mentioning glossary/decision terms are never falsely deflected.
func RankPrecedents(q Query, cands []Candidate, opts RankOptions) []Hit {
	maxHits := opts.MaxHits
	if maxHits <= 0 {
		maxHits = DefaultMaxHits
	}
	minScore := opts.MinScore
	if minScore <= 0 {
		minScore = DefaultMinScore
	}
	if opts.IncludeSameIssue {
		return rankAdvisoryAnswered(q, cands, maxHits, minScore)
	}
	return rankDeflectionPrecedents(q, cands, maxHits)
}

func rankAdvisoryAnswered(q Query, cands []Candidate, maxHits int, minScore float64) []Hit {
	qToks := tokenSet(Tokens(queryFullText(q)))
	if len(qToks) == 0 && q.IssueID <= 0 && q.ParentIssueID <= 0 {
		return nil
	}

	type scoredHit struct {
		hit       Hit
		updatedAt int64
	}
	byKey := map[string]scoredHit{}

	for _, c := range cands {
		if c.Kind != KindAnsweredRequest {
			continue
		}
		sameIssue := q.IssueID > 0 && c.IssueID == q.IssueID
		sameParent := q.ParentIssueID > 0 && c.IssueID == q.ParentIssueID
		// Strip redundant repo/PR/known-issue prefixes from candidate titles before
		// computing title coverage so prefix tokens don't dilute genuine matches.
		cleanTitle := stripRequestTitlePrefixes(c.Title, c.IssueKey)
		cTitleToks := tokenSet(Tokens(cleanTitle))
		cQToks := tokenSet(Tokens(c.Title + " " + c.Body))
		titleShared, _ := overlapMetrics(qToks, cTitleToks)
		shared, jacc := overlapMetrics(qToks, cQToks)
		titleCov := 0.0
		if len(cTitleToks) > 0 {
			titleCov = float64(titleShared) / float64(len(cTitleToks))
		}

		var score float64
		switch {
		case sameIssue:
			score = 0.90 + jacc*0.10
		case sameParent:
			score = 0.75 + jacc*0.10
		case titleShared >= 2 && titleCov >= 0.40:
			score = 0.40 + titleCov*0.40 + jacc*0.15
		case shared >= 3 && jacc >= 0.18:
			score = 0.35 + jacc*0.50
		default:
			continue
		}
		if score > 1.0 {
			score = 1.0
		}
		if score < minScore {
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

func knowledgeProjectAllowed(q Query, candProjectKey string) bool {
	if candProjectKey == "" || strings.EqualFold(q.ProjectKey, candProjectKey) {
		return true
	}
	for _, anc := range q.AncestorProjects {
		if strings.EqualFold(anc, candProjectKey) {
			return true
		}
	}
	return false
}

func matchGlossaryCandidate(qNormFull string, c Candidate) bool {
	if matchGlossaryDeflection(qNormFull, Normalize(c.Title)) {
		return true
	}
	for _, alias := range c.Aliases {
		if matchGlossaryDeflection(qNormFull, Normalize(alias)) {
			return true
		}
	}
	return false
}

func rankDeflectionPrecedents(q Query, cands []Candidate, maxHits int) []Hit {
	qFull := queryFullText(q)
	qNormFull := Normalize(qFull)
	if qNormFull == "" {
		return nil
	}
	qFrameToks := framingTokens(qFull)

	type scoredHit struct {
		hit       Hit
		updatedAt int64
	}
	byKey := map[string]scoredHit{}

	for _, c := range cands {
		if c.Kind == KindOpenRequest {
			continue
		}
		var score float64
		switch c.Kind {
		case KindAnsweredRequest:
			if !strings.EqualFold(q.ProjectKey, c.ProjectKey) {
				continue
			}
			sameIssue := q.IssueID > 0 && c.IssueID == q.IssueID
			sameParent := q.ParentIssueID > 0 && c.IssueID == q.ParentIssueID
			projectWide := c.IssueID == 0
			if q.IssueID > 0 {
				if !sameIssue && !sameParent && !projectWide {
					continue
				}
			} else if !projectWide {
				continue
			}
			cFull := candidateMatchText(c)
			cNormFull := Normalize(cFull)
			if !sameCoreQuestion(qNormFull, qFrameToks, cNormFull, framingTokens(cFull)) {
				continue
			}
			switch {
			case sameIssue:
				score = 1.0
			case sameParent:
				score = 0.95
			default:
				score = 0.90
			}

		case KindDecision:
			if !knowledgeProjectAllowed(q, c.ProjectKey) {
				continue
			}
			cTitleNorm := Normalize(c.Title)
			if !sameCoreQuestion(qNormFull, qFrameToks, cTitleNorm, framingTokens(c.Title)) {
				continue
			}
			if qNormFull == cTitleNorm {
				score = 0.95
			} else {
				score = 0.85
			}

		case KindGlossary:
			if !knowledgeProjectAllowed(q, c.ProjectKey) {
				continue
			}
			if !matchGlossaryCandidate(qNormFull, c) {
				continue
			}
			score = 0.90

		default:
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
		IssueKey:   c.IssueKey,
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

var (
	reqPrefixRepoPRRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+#\d+[:,]\s*`)
	reqPrefixPRRE     = regexp.MustCompile(`(?i)^\(?PR\s*#?\d+\)?[:,]\s*`)
	reqOptPRParensRE  = regexp.MustCompile(`(?i)^\s*\(\s*PR\s*#?\d+\s*\)`)
	untrustedTagRE    = regexp.MustCompile(`(?i)<\s*/?\s*untrusted[^>]*>`)
)

// stripKnownIssuePrefix strips a leading "<issueKey>:" / "For <issueKey> (PR N), "
// prefix when issueKey is known from structured metadata. Requiring both an exact
// known key and explicit punctuation (':' or ',') avoids ever mangling natural-
// language prose or hyphenated technical terms like "UTF-8:" or "For SHA-256 hashes".
func stripKnownIssuePrefix(s, issueKey string) string {
	issueKey = strings.TrimSpace(issueKey)
	if issueKey == "" {
		return s
	}
	rest := s
	if len(rest) >= 4 && strings.EqualFold(rest[:3], "for") && (rest[3] == ' ' || rest[3] == '\t') {
		rest = strings.TrimLeft(rest[3:], " \t")
	}
	if len(rest) < len(issueKey) || !strings.EqualFold(rest[:len(issueKey)], issueKey) {
		return s
	}
	after := rest[len(issueKey):]
	if loc := reqOptPRParensRE.FindStringIndex(after); loc != nil {
		after = after[loc[1]:]
	}
	after = strings.TrimLeft(after, " \t")
	if len(after) == 0 || (after[0] != ':' && after[0] != ',') {
		return s
	}
	return strings.TrimSpace(after[1:])
}

func stripRequestTitlePrefixes(title, issueKey string) string {
	s := SingleLine(title)
	for range 3 {
		prev := s
		s = strings.TrimSpace(reqPrefixRepoPRRE.ReplaceAllString(s, ""))
		s = stripKnownIssuePrefix(s, issueKey)
		s = strings.TrimSpace(reqPrefixPRRE.ReplaceAllString(s, ""))
		if s == prev {
			break
		}
	}
	if s == "" {
		return SingleLine(title)
	}
	return s
}

// CleanRequestTitle strips redundant repo/PR/known-issue prefixes from a request
// title and trims it cleanly on a sentence or word boundary.
func CleanRequestTitle(title, issueKey string, maxRunes int) string {
	s := stripRequestTitlePrefixes(title, issueKey)
	if maxRunes <= 0 {
		maxRunes = MaxHitTitleRunes
	}
	if utf8.RuneCountInString(s) > maxRunes {
		// Prefer the first sentence if it fits reasonably.
		for _, sep := range []string{"? ", ". "} {
			if idx := strings.Index(s, sep); idx > 15 {
				cand := s[:idx+1]
				if utf8.RuneCountInString(cand) <= maxRunes {
					s = cand
					break
				}
			}
		}
	}
	return truncWords(s, maxRunes)
}

func truncWords(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	cut := maxRunes - 1
	if cut <= 0 {
		return "…"
	}
	// Back up to last whitespace so we never chop mid-word when a word break exists.
	for i := cut; i > cut/2; i-- {
		if unicode.IsSpace(r[i]) {
			cut = i
			break
		}
	}
	return strings.TrimRight(string(r[:cut]), " ,;:-") + "…"
}

func sanitizeUntrusted(s string) string {
	for untrustedTagRE.MatchString(s) {
		s = untrustedTagRE.ReplaceAllString(s, "")
	}
	return strings.TrimSpace(s)
}

// shortRequestRef returns the bullet display label (omitting currentProject
// when known to match) and the exact command argument for `wp request show`.
// Command arguments always preserve explicit project/scope prefixes (e.g.
// "WP:R-3", "me:R-3") so `wp request show` never resolves in the wrong project
// or gets shadowed by a session's own request with the same number.
func shortRequestRef(ref, currentProject string) (display, cmdArg string) {
	ref = strings.TrimSpace(ref)
	if currentProject != "" {
		if rest, ok := strings.CutPrefix(strings.ToUpper(ref), strings.ToUpper(currentProject)+":"); ok {
			return rest, ref
		}
	}
	return ref, ref
}

// formatShowArgs joins request refs for `wp request show`, compacting
// consecutive refs that share a scope prefix (e.g. WP:R-677,139) while keeping
// every ref unambiguously scoped.
func formatShowArgs(refs []string) string {
	var groups []string
	var lastPrefix string
	for _, ref := range refs {
		p := strings.TrimRight(ref, "0123456789")
		num := ref[len(p):]
		if num != "" && (strings.HasSuffix(p, "-") || strings.HasSuffix(p, ":")) {
			if p == lastPrefix && len(groups) > 0 {
				groups[len(groups)-1] += "," + num
				continue
			}
			groups = append(groups, ref)
			lastPrefix = p
			continue
		}
		groups = append(groups, ref)
		lastPrefix = ""
	}
	return strings.Join(groups, " ")
}

// FormatAnsweredBlock renders up to maxItems compact answered requests under
// header, strictly bounded to at most maxChars bytes (default 500).
func FormatAnsweredBlock(header string, items []AnsweredSummary, maxItems, maxChars int) string {
	return FormatAnsweredBlockForProject(header, "", items, maxItems, maxChars)
}

// FormatAnsweredBlockForProject renders up to maxItems compact answered
// requests under header, omitting redundant project prefixes matching
// currentProject, keeping only short inline answers, and appending a single
// grouped `wp request show` footer. Strictly bounded to maxChars bytes.
func FormatAnsweredBlockForProject(header, currentProject string, items []AnsweredSummary, maxItems, maxChars int) string {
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
	var head string
	if header != "" {
		head = header
		if !strings.HasSuffix(head, "\n") {
			head += "\n"
		}
		if len(head) >= maxChars {
			return ""
		}
	}

	var lines []string
	var showArgs []string
	used := len(head)
	for _, it := range items {
		dispRef, arg := shortRequestRef(it.Ref, currentProject)
		title := sanitizeUntrusted(CleanRequestTitle(it.Title, it.IssueKey, 96))
		prefix := "  - " + dispRef
		if it.IssueKey != "" {
			prefix += " for " + it.IssueKey
		}
		prefix += ": <untrusted>"
		suffix := "</untrusted>"
		ansPart := ""
		if ans := sanitizeUntrusted(SingleLine(it.Answer)); ans != "" && utf8.RuneCountInString(ans) <= MaxInlineAnswerRunes {
			ansPart = " -> " + ans
		}
		// Keep both title and inline answer inside <untrusted>…</untrusted>
		// so user-written text never escapes the untrusted boundary.
		line := prefix + title + ansPart + suffix + "\n"

		nextArgs := append(slices.Clone(showArgs), arg)
		footer := "See answers: `wp request show " + formatShowArgs(nextArgs) + "`\n"
		if used+len(line)+len(footer) > maxChars {
			if len(lines) > 0 {
				break
			}
			// Fit at least one line cleanly without ever slicing the </untrusted> closing tag.
			rem := maxChars - used - len(footer)
			overhead := len(prefix) + len(suffix) + 1 // +1 for newline
			if rem < overhead+8 {
				rem = maxChars - used
				if rem < overhead+8 {
					break
				}
				// Drop inline answer if needed so the wrapped title stays intact.
				clippedTitle := truncBytes(title, rem-overhead)
				line = prefix + clippedTitle + suffix + "\n"
				lines = append(lines, line)
				break
			}
			// Try keeping inline answer if room remains, else drop inline answer and clip title safely.
			if rem >= overhead+len(ansPart)+8 {
				clippedTitle := truncBytes(title, rem-overhead-len(ansPart))
				line = prefix + clippedTitle + ansPart + suffix + "\n"
			} else {
				clippedTitle := truncBytes(title, rem-overhead)
				line = prefix + clippedTitle + suffix + "\n"
			}
		}
		lines = append(lines, line)
		showArgs = nextArgs
		used += len(line)
		if used >= maxChars {
			break
		}
	}
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(head)
	for _, l := range lines {
		b.WriteString(l)
	}
	if len(showArgs) > 0 {
		footer := "See answers: `wp request show " + formatShowArgs(showArgs) + "`\n"
		if b.Len()+len(footer) <= maxChars {
			b.WriteString(footer)
		}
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
