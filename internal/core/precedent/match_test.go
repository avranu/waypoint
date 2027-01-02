package precedent

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNormalizeAndTokens(t *testing.T) {
	got := Normalize("  **Should we** squash `migrations`?  ")
	if got != "should we squash migrations" {
		t.Fatalf("Normalize = %q", got)
	}
	toks := Tokens("Should we squash the 40 SQLite migrations for queries?")
	want := []string{"squash", "40", "sqlite", "migration", "query"}
	if strings.Join(toks, ",") != strings.Join(want, ",") {
		t.Fatalf("Tokens = %v, want %v", toks, want)
	}
}

func TestMatchOpenDuplicate(t *testing.T) {
	open := []Candidate{
		{ID: 1, Ref: "WP:R-1", Title: "Should we squash the database migrations before shipping?", IssueID: 10, UpdatedAt: 100},
		{ID: 2, Ref: "WP:R-2", Title: "Merge PR #680 into main?", UpdatedAt: 200},
		{ID: 3, Ref: "WP:R-3", Title: "Decision item 0", UpdatedAt: 300},
	}

	// Exact normalized match on same issue.
	hit := MatchOpenDuplicate(Query{Title: "should we squash the database migrations before shipping", IssueID: 10}, open)
	if hit == nil || hit.ID != 1 || hit.Score != 1.0 {
		t.Fatalf("exact match: got %+v, want ID 1 score 1.0", hit)
	}

	// Question-framing-only variant on same issue ("Should we ... the ..." stripped).
	hit = MatchOpenDuplicate(Query{Title: "Squash database migrations before shipping", IssueID: 10}, open)
	if hit == nil || hit.ID != 1 {
		t.Fatalf("framing variant same issue: got %+v, want ID 1", hit)
	}

	// Issue-less vs issue-scoped must NOT dedup in either direction.
	if hit := MatchOpenDuplicate(Query{Title: "Should we squash the database migrations before shipping?"}, open); hit != nil {
		t.Fatalf("unscoped query should not dedup against issue-scoped open request, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Merge PR #680 into main?", IssueID: 10}, open); hit != nil {
		t.Fatalf("issue-scoped query should not dedup against unscoped open request, got %+v", hit)
	}

	// Identical short question without an issue SHOULD dedup.
	shortOpen := []Candidate{
		{ID: 6, Ref: "WP:R-6", Title: "Use WAL?", UpdatedAt: 600},
	}
	if hit := MatchOpenDuplicate(Query{Title: "Use WAL?", Question: "Use WAL?"}, shortOpen); hit == nil || hit.ID != 6 || hit.Score != 1.0 {
		t.Fatalf("identical short unscoped question should dedup, got %+v", hit)
	}

	// Same-issue distinct follow-ups, negations, and body additions must NOT dedup.
	sameIssueOpen := []Candidate{
		{ID: 7, Ref: "WP:R-7", Title: "Enable Redis cache for sessions?", IssueID: 10, UpdatedAt: 700},
		{ID: 8, Ref: "WP:R-8", Title: "Enable Redis cache?", IssueID: 10, UpdatedAt: 800},
	}
	if hit := MatchOpenDuplicate(Query{Title: "Enable Redis cache for cookies?", IssueID: 10}, sameIssueOpen); hit != nil {
		t.Fatalf("same-issue distinct follow-up (sessions vs cookies) must not dedup, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Enable Redis cache invalidation on user logout?", IssueID: 10}, sameIssueOpen); hit != nil {
		t.Fatalf("specific follow-up must not collapse into shorter open question, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Do not enable Redis cache?", IssueID: 10}, sameIssueOpen); hit != nil {
		t.Fatalf("negated question must not collapse into positive open question, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Should we squash the database migrations before shipping to production?", IssueID: 10}, open); hit != nil {
		t.Fatalf("longer follow-up adding 'to production' must not collapse into shorter open question, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Should we squash the database migrations before shipping?", Body: "for staging only", IssueID: 10}, open); hit != nil {
		t.Fatalf("body adding qualifier must not collapse into bodyless open question, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Close PR #680?"}, open); hit != nil {
		t.Fatalf("distinct action on same PR must not dedup, got %+v", hit)
	}

	// Distinct project keys (including SQL-10 vs SQL-11: 5087.4) and distinct numbers/PRs must NOT dedup.
	keyOpen := []Candidate{
		{ID: 10, Ref: "SQL:R-1", Title: "Close SQL-10?", UpdatedAt: 1000},
		{ID: 11, Ref: "WP:R-11", Title: "UTF-8 support?", UpdatedAt: 1100},
	}
	if hit := MatchOpenDuplicate(Query{Title: "Close SQL-11?"}, keyOpen); hit != nil {
		t.Fatalf("SQL-11 must not dedup against SQL-10, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Close SQL-10?"}, keyOpen); hit == nil || hit.ID != 10 {
		t.Fatalf("exact SQL-10 should dedup to 10, got %+v", hit)
	}
	// c10652: UTF-8 vs 16-bit encoding question has no bogus anchor conflict or false dedup.
	if hit := MatchOpenDuplicate(Query{Title: "Which encoding should I use for file exports, e.g. 16-bit?"}, keyOpen); hit != nil {
		t.Fatalf("distinct encoding question must not dedup against UTF-8 support, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "UTF-8 support"}, keyOpen); hit == nil || hit.ID != 11 {
		t.Fatalf("exact UTF-8 support should dedup to 11, got %+v", hit)
	}

	// Identical question on two DIFFERENT issues must NOT dedup.
	if hit := MatchOpenDuplicate(Query{Title: "Should we squash the database migrations before shipping?", IssueID: 20}, open); hit != nil {
		t.Fatalf("distinct issue should not dedup, got %+v", hit)
	}
	// Conflicting PR/item numbers must NOT dedup.
	if hit := MatchOpenDuplicate(Query{Title: "Merge PR #681 into main?"}, open); hit != nil {
		t.Fatalf("PR #681 should not dedup against PR #680, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Decision item 1"}, open); hit != nil {
		t.Fatalf("Decision item 1 should not dedup against Decision item 0, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Decision item 0"}, open); hit == nil || hit.ID != 3 {
		t.Fatalf("exact Decision item 0 should dedup, got %+v", hit)
	}

	// Shared generic --title with distinct questions must NOT dedup; identical question SHOULD dedup.
	sharedTitleOpen := []Candidate{
		{ID: 4, Ref: "WP:R-4", Title: "Review decision", Body: "Should we merge PR #680?", UpdatedAt: 400},
		{ID: 5, Ref: "WP:R-5", Title: "Review decision", Body: "Should we use Redis?", UpdatedAt: 500},
	}
	if hit := MatchOpenDuplicate(Query{Title: "Review decision", Question: "Should we merge PR #681?"}, sharedTitleOpen); hit != nil {
		t.Fatalf("shared title with different PR must not dedup, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Review decision", Question: "Should we use Postgres?"}, sharedTitleOpen); hit != nil {
		t.Fatalf("shared title with distinct question must not dedup, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Review decision", Question: "Should we use Redis?"}, sharedTitleOpen); hit == nil || hit.ID != 5 {
		t.Fatalf("shared title with identical question should dedup to 5, got %+v", hit)
	}

	// MCP create_request combines Title + "\n\n" + Body into Question[0].
	mcpOpen := []Candidate{
		{ID: 12, Ref: "WP:R-12", Title: "Which database?", Body: "for unit tests", UpdatedAt: 1200},
	}
	if hit := MatchOpenDuplicate(Query{Title: "Which database?", Question: "Which database?\n\nfor unit tests", Body: "for unit tests"}, mcpOpen); hit == nil || hit.ID != 12 {
		t.Fatalf("MCP combined title+body should dedup to 12, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Which database?", Question: "Which database?\n\nfor staging", Body: "for staging"}, mcpOpen); hit != nil {
		t.Fatalf("MCP different body must not dedup, got %+v", hit)
	}
}

func TestRankPrecedentsDeflectionAndAdvisory(t *testing.T) {
	cands := []Candidate{
		{
			Kind:       KindAnsweredRequest,
			ID:         11,
			Ref:        "WP:R-11",
			Title:      "Which database should we use for local state?",
			Answer:     "Use SQLite with WAL mode; keep migrations forward-only.",
			State:      "answered",
			ProjectKey: "WP",
			IssueID:    42,
			UpdatedAt:  500,
		},
		{
			Kind:       KindDecision,
			ID:         22,
			Ref:        "ADR7",
			Title:      "SQLite WAL mode for local state storage",
			Body:       "# Context\nWe need a local store.\n\n## Decision\nUse SQLite in WAL mode for all local state.",
			State:      "active",
			ProjectKey: "WP",
			UpdatedAt:  400,
		},
		{
			Kind:       KindGlossary,
			ID:         33,
			Title:      "WAL mode",
			Body:       "SQLite write-ahead logging for concurrent readers and writers.",
			ProjectKey: "WP",
			UpdatedAt:  300,
		},
		{
			Kind:       KindAnsweredRequest,
			ID:         44,
			Ref:        "WP:R-44",
			Title:      "Deploy staging cluster credentials?",
			Answer:     "Done via Vault.",
			State:      "answered",
			ProjectKey: "WP",
			UpdatedAt:  600,
		},
		{
			Kind:       KindDecision,
			ID:         62,
			Ref:        "ADR62",
			Title:      "Cache eviction strategy",
			Body:       "## Decision\nUse LRU for cache eviction.",
			State:      "active",
			ProjectKey: "WP",
			UpdatedAt:  800,
		},
	}

	// Exact/framing match on answered request on same issue deflects.
	hits := RankPrecedents(Query{
		ProjectKey: "WP",
		Title:      "What database should we use for local state?",
		IssueID:    42,
	}, cands, RankOptions{})
	if len(hits) != 1 || hits[0].Kind != KindAnsweredRequest || hits[0].ID != 11 {
		t.Fatalf("same-issue answered match = %+v, want answered request 11", hits)
	}

	// 5087.1: Exact answered-request title with Body details that narrow/change the ask must NOT deflect.
	if h := RankPrecedents(Query{
		ProjectKey: "WP",
		Title:      "Which database should we use for local state?",
		Question:   "Which database should we use for local state?",
		Body:       "for unit tests only",
		IssueID:    42,
	}, cands, RankOptions{}); len(h) != 0 {
		t.Fatalf("5087.1: body details must prevent deflection, got %+v", h)
	}

	// c10651: Identical title on a DIFFERENT issue must NOT deflect.
	if h := RankPrecedents(Query{
		ProjectKey: "WP",
		Title:      "Which database should we use for local state?",
		IssueID:    99,
	}, cands, RankOptions{}); len(h) != 0 {
		t.Fatalf("c10651: different-issue answered request must not deflect, got %+v", h)
	}
	// Identical title asked project-wide (IssueID == 0) must NOT be deflected by an issue-scoped answer.
	if h := RankPrecedents(Query{
		ProjectKey: "WP",
		Title:      "Which database should we use for local state?",
	}, cands, RankOptions{}); len(h) != 0 {
		t.Fatalf("project-wide ask must not be deflected by issue-scoped answer, got %+v", h)
	}
	// Parent-issue answer SHOULD deflect a child issue asking the exact same question.
	if h := RankPrecedents(Query{
		ProjectKey:    "WP",
		Title:         "Which database should we use for local state?",
		IssueID:       99,
		ParentIssueID: 42,
	}, cands, RankOptions{}); len(h) != 1 || h[0].ID != 11 {
		t.Fatalf("parent-issue answered match = %+v, want answered request 11", h)
	}

	// Decision exact/framing match deflects and extracts ## Decision section.
	decHits := RankPrecedents(Query{
		ProjectKey: "WP",
		Title:      "Should we use SQLite WAL mode for local state storage?",
	}, cands, RankOptions{})
	if len(decHits) != 1 || decHits[0].Kind != KindDecision || decHits[0].ID != 22 {
		t.Fatalf("decision framing match = %+v, want ADR7", decHits)
	}
	if !strings.Contains(decHits[0].Summary, "SQLite in WAL mode") {
		t.Errorf("decision summary should prefer ## Decision section: %q", decHits[0].Summary)
	}
	if decHits[0].OpenCmd != "wp spec ADR7" {
		t.Errorf("decision OpenCmd = %q, want wp spec ADR7", decHits[0].OpenCmd)
	}

	// 5087.2: Narrower follow-up repeating ADR title or unrelated question mentioning ADR title in body must NOT deflect.
	for _, q := range []Query{
		{ProjectKey: "WP", Title: "Which cache eviction strategy should we use in tests?"},
		{ProjectKey: "WP", Title: "Can we ship?", Body: "Follows cache eviction strategy."},
		{ProjectKey: "WP", Title: "Cache eviction strategy", Body: "for unit tests only"},
		{ProjectKey: "WP", Title: "Should we change the cache eviction strategy?"},
		{ProjectKey: "WP", Title: "Should we not use the cache eviction strategy?"},
	} {
		if h := RankPrecedents(q, cands, RankOptions{}); len(h) != 0 {
			t.Fatalf("5087.2: decision falsely deflected %+v: %+v", q, h)
		}
	}
	// Direct ask matching the decision topic SHOULD deflect.
	if h := RankPrecedents(Query{ProjectKey: "WP", Title: "What cache eviction strategy should we use?"}, cands, RankOptions{}); len(h) != 1 || h[0].ID != 62 {
		t.Fatalf("direct decision topic ask = %+v, want ADR62", h)
	}

	// 5087.3: Glossary body overlap must NOT deflect ordinary questions.
	for _, q := range []Query{
		{ProjectKey: "WP", Title: "Should we use WAL mode for concurrent writers?"},
		{ProjectKey: "WP", Title: "What SQLite pragma should we set for WAL mode?"},
		{ProjectKey: "WP", Title: "What is WAL mode?", Body: "in PostgreSQL"},
	} {
		if h := RankPrecedents(q, cands, RankOptions{}); len(h) != 0 {
			t.Fatalf("5087.3: glossary falsely deflected %+v: %+v", q, h)
		}
	}
	// Pure definitional questions for the glossary term SHOULD deflect.
	for _, qTitle := range []string{"What is WAL mode?", "Define WAL mode", "What does WAL mode mean?", "WAL mode"} {
		if h := RankPrecedents(Query{ProjectKey: "WP", Title: qTitle}, cands, RankOptions{}); len(h) != 1 || h[0].Kind != KindGlossary || h[0].ID != 33 {
			t.Fatalf("definitional query %q = %+v, want glossary 33", qTitle, h)
		}
	}

	// Stopword-only or empty queries must NEVER deflect.
	for _, stopQ := range []string{"What should we do?", "Can we?", "???", ""} {
		if h := RankPrecedents(Query{ProjectKey: "WP", Title: stopQ, IssueID: 42}, cands, RankOptions{}); len(h) != 0 {
			t.Fatalf("stopword/empty query %q deflected: %+v", stopQ, h)
		}
	}

	// Advisory context retrieval (IncludeSameIssue: true, used by wp brief / wp next) surfaces
	// same-issue, parent-issue, and topic-overlapping answered requests without blocking.
	if h := RankPrecedents(Query{IssueID: 42}, cands, RankOptions{IncludeSameIssue: true}); len(h) != 1 || h[0].ID != 11 {
		t.Fatalf("issue-only advisory RankPrecedents = %+v, want answered request 11", h)
	}
	if h := RankPrecedents(Query{ParentIssueID: 42}, cands, RankOptions{IncludeSameIssue: true}); len(h) != 1 || h[0].ID != 11 {
		t.Fatalf("parent-only advisory RankPrecedents = %+v, want answered request 11", h)
	}
	if h := RankPrecedents(Query{Title: "Deploy staging cluster"}, cands, RankOptions{IncludeSameIssue: true}); len(h) != 1 || h[0].ID != 44 {
		t.Fatalf("topic advisory RankPrecedents = %+v, want answered request 44", h)
	}
}

func TestFormatHintsAndAnsweredBlockBudgets(t *testing.T) {
	longHits := []Hit{
		{Kind: KindAnsweredRequest, Ref: "WP:R-1", Title: strings.Repeat("Long title word ", 15), Summary: strings.Repeat("Detailed answer text ", 20), OpenCmd: "wp request show WP:R-1"},
		{Kind: KindDecision, Ref: "ADR12", Title: strings.Repeat("Another long decision ", 15), Summary: strings.Repeat("More decision text ", 20), OpenCmd: "wp spec ADR12"},
		{Kind: KindGlossary, Title: "LongTermName", Summary: strings.Repeat("Long glossary definition ", 20), OpenCmd: `wp define "LongTermName"`},
		{Kind: KindDecision, Ref: "ADR99", Title: "Fourth hit should be dropped", Summary: "Dropped", OpenCmd: "wp spec ADR99"},
	}
	formatted := FormatHints(longHits, 3, DefaultMaxHintChars)
	if len(formatted) == 0 || len(formatted) > DefaultMaxHintChars {
		t.Fatalf("FormatHints len = %d, want 1..%d:\n%s", len(formatted), DefaultMaxHintChars, formatted)
	}
	if strings.Contains(formatted, "ADR99") {
		t.Fatalf("FormatHints exceeded maxHits=3:\n%s", formatted)
	}

	items := []AnsweredSummary{
		{Ref: "WP:R-1", Title: strings.Repeat("Question one ", 10), Answer: strings.Repeat("Answer one ", 20), State: "answered"},
		{Ref: "WP:R-2", Title: strings.Repeat("Question two ", 10), Answer: strings.Repeat("Answer two ", 20), State: "answered"},
		{Ref: "WP:R-3", Title: strings.Repeat("Question three ", 10), Answer: strings.Repeat("Answer three ", 20), State: "answered"},
		{Ref: "WP:R-4", Title: "Question four", Answer: "Should be dropped", State: "answered"},
	}
	block := FormatAnsweredBlockForProject("Related requests:", "WP", items, 3, DefaultMaxAnsweredChars)
	if len(block) == 0 || len(block) > DefaultMaxAnsweredChars {
		t.Fatalf("FormatAnsweredBlockForProject len = %d, want 1..%d:\n%s", len(block), DefaultMaxAnsweredChars, block)
	}
	if strings.Contains(block, "  - WP:R-1") || strings.Contains(block, "R-4") {
		t.Fatalf("FormatAnsweredBlockForProject leaked display project prefix or exceeded maxItems=3:\n%s", block)
	}
	if !strings.Contains(block, "  - R-1:") || !strings.Contains(block, "See answers: `wp request show WP:R-1") {
		t.Fatalf("FormatAnsweredBlockForProject missing short display ref or qualified grouped show footer:\n%s", block)
	}

	// CleanRequestTitle strips redundant repo/PR/known-issue prefixes and preserves natural-language prose and hyphenated technical terms.
	if got := CleanRequestTitle("Robin/waypoint#807: For WP-2378 (PR 807), should Waypoint keep opening drafts?", "WP-2378", 110); got != "should Waypoint keep opening drafts?" {
		t.Fatalf("CleanRequestTitle = %q", got)
	}
	// Without a matching structured issueKey, issue-like prefixes are preserved (no heuristic guessing).
	if got := CleanRequestTitle("WP-2378: keep unarmed draft?", "", 110); got != "WP-2378: keep unarmed draft?" {
		t.Fatalf("CleanRequestTitle without known issueKey = %q", got)
	}
	for _, keep := range []string{
		"UTF-8 encoding breaks",
		"SHA-256 hash mismatch",
		"ISO-8601 date parsing",
		"UTF-8: encoding breaks",
		"SHA-256: hash mismatch",
		"ISO-8601: date parsing",
		"CVE-2026: patch required",
		"For UTF-8 input, should we reject BOMs?",
		"For SHA-256 hashes, use lowercase hex?",
		"OAuth-2: refresh token rotation",
		"For WP-2378 input without punctuation, keep it",
	} {
		if got := CleanRequestTitle(keep, "WP-2378", 110); got != keep {
			t.Fatalf("CleanRequestTitle(%q) = %q, must not strip prose or technical term", keep, got)
		}
	}
	// Tight budget truncation must never slice off </untrusted>.
	tight := FormatAnsweredBlockForProject("Related requests:", "WP", []AnsweredSummary{
		{Ref: "WP:R-1", Title: strings.Repeat("word ", 30), Answer: "Short", State: "answered"},
	}, 3, 90)
	if tight != "" && strings.Count(tight, "<untrusted>") != strings.Count(tight, "</untrusted>") {
		t.Fatalf("tight truncation broke untrusted tags:\n%s", tight)
	}
	// Long answers are omitted inline; short answers are kept inline INSIDE <untrusted>...</untrusted>.
	// Footer keeps project-qualified refs (grouped as WP:R-677,139) so `wp request show` never resolves
	// to a session's own me:R-677 or another checkout project's R-677.
	mixed := []AnsweredSummary{
		{Ref: "WP:R-677", IssueKey: "WP-2378", Title: "Robin/waypoint#807: For WP-2378 (PR 807), keep unarmed draft?", Answer: strings.Repeat("Long answer prose ", 12), State: "answered"},
		{Ref: "WP:R-139", IssueKey: "WP-221", Title: "Allow prod reads?", Answer: "No, never.", State: "answered"},
	}
	gotMixed := FormatAnsweredBlockForProject("Related requests:", "WP", mixed, 3, 500)
	if !strings.Contains(gotMixed, "  - R-677 for WP-2378: <untrusted>keep unarmed draft?</untrusted>\n") {
		t.Fatalf("long answer should be omitted inline:\n%s", gotMixed)
	}
	if !strings.Contains(gotMixed, "  - R-139 for WP-221: <untrusted>Allow prod reads? -> No, never.</untrusted>\n") {
		t.Fatalf("short answer should be kept inline inside untrusted wrapper:\n%s", gotMixed)
	}
	if !strings.Contains(gotMixed, "See answers: `wp request show WP:R-677,139`") {
		t.Fatalf("grouped footer wrong:\n%s", gotMixed)
	}
	// Cross-project displayProject must preserve full OTH:R-1 in both line and footer.
	cross := FormatAnsweredBlockForProject("Related requests:", "WP", []AnsweredSummary{
		{Ref: "OTH:R-1", IssueKey: "OTH-12", Title: "Keep retries?", Answer: "Yes.", State: "answered"},
	}, 3, 500)
	if !strings.Contains(cross, "OTH:R-1 for OTH-12:") || !strings.Contains(cross, "See answers: `wp request show OTH:R-1`") {
		t.Fatalf("cross-project ref must stay qualified:\n%s", cross)
	}

	// Prefixed candidate titles must still match short topic queries (5732.1).
	prefixedCand := []Candidate{{
		Kind: KindAnsweredRequest, ID: 807, Ref: "WP:R-807", ProjectKey: "WP", IssueID: 2378, IssueKey: "WP-2378",
		Title: "Robin/waypoint#807: For WP-2378 (PR 807), keep unarmed draft?",
		State: "answered",
	}}
	if h := RankPrecedents(Query{ProjectKey: "WP", Title: "Unarmed drafts", IssueID: 9999}, prefixedCand, RankOptions{IncludeSameIssue: true}); len(h) != 1 || h[0].ID != 807 {
		t.Fatalf("prefixed candidate title failed advisory ranking: %+v", h)
	}

	// Advisory threshold boundaries (5732.28):
	// - titleShared=2, titleCov=2/5=0.40 -> passes; titleCov=2/6=0.33 -> fails (when shared<3).
	// - shared=3, jacc=3/15=0.20>=0.18 -> passes; shared=3, jacc=3/20=0.15<0.18 -> fails.
	boundPassTitle := []Candidate{{Kind: KindAnsweredRequest, ID: 101, Ref: "WP:R-101", Title: "alpha beta gamma delta epsilon", State: "answered"}}
	if h := RankPrecedents(Query{Title: "alpha beta"}, boundPassTitle, RankOptions{IncludeSameIssue: true}); len(h) != 1 {
		t.Fatalf("expected titleCov=0.40 boundary to pass, got %+v", h)
	}
	boundFailTitle := []Candidate{{Kind: KindAnsweredRequest, ID: 102, Ref: "WP:R-102", Title: "alpha beta gamma delta epsilon zeta", State: "answered"}}
	if h := RankPrecedents(Query{Title: "alpha beta"}, boundFailTitle, RankOptions{IncludeSameIssue: true}); len(h) != 0 {
		t.Fatalf("expected titleCov=0.33 below 0.40 to fail, got %+v", h)
	}
	boundPassBody := []Candidate{{Kind: KindAnsweredRequest, ID: 103, Ref: "WP:R-103", Title: "unrelated heading", Body: "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu", State: "answered"}}
	if h := RankPrecedents(Query{Title: "alpha beta gamma"}, boundPassBody, RankOptions{IncludeSameIssue: true}); len(h) != 1 {
		t.Fatalf("expected shared=3 jacc=0.20 to pass, got %+v", h)
	}
	boundFailBody := []Candidate{{Kind: KindAnsweredRequest, ID: 104, Ref: "WP:R-104", Title: "unrelated heading", Body: "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron pi rho sigma", State: "answered"}}
	if h := RankPrecedents(Query{Title: "alpha beta gamma"}, boundFailBody, RankOptions{IncludeSameIssue: true}); len(h) != 0 {
		t.Fatalf("expected shared=3 jacc=0.15 below 0.18 to fail, got %+v", h)
	}

	// Stricter advisory matching: 2 generic shared tokens in long descriptions must NOT match.
	noisy := []Candidate{{
		Kind: KindAnsweredRequest, ID: 99, Ref: "WP:R-99", ProjectKey: "WP",
		Title:  "Should Waypoint allow agents to read production metrics on staging?",
		Body:   "Details about production access.",
		Answer: "No, keep production reads restricted to admins.",
		State:  "answered",
	}}
	if h := RankPrecedents(Query{
		ProjectKey: "WP",
		Title:      "Shorten wp next delegation prose",
		Question:   "Waypoint agents receive verbose prose in wp next output",
	}, noisy, RankOptions{IncludeSameIssue: true}); len(h) != 0 {
		t.Fatalf("expected noisy 2-token overlap not to match, got %+v", h)
	}

	// c10653: FormatAnsweredBlock must NEVER return a bare header with zero entries when
	// maxChars is too small for the header or for the first entry.
	header := "Related requests:"
	for _, budget := range []int{2, len(header), len(header) + 10, len(header) + 25} {
		got := FormatAnsweredBlock(header, items, 3, budget)
		if got != "" {
			t.Fatalf("FormatAnsweredBlock(budget=%d) = %q, want empty string when no entry fits", budget, got)
		}
	}
	tiny := FormatAnsweredBlock("日本語", items, 3, 2)
	if tiny != "" || !utf8.ValidString(tiny) {
		t.Fatalf("FormatAnsweredBlock tiny UTF-8 = %q, want empty", tiny)
	}
}
