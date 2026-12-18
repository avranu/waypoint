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

func TestHasConflictingAnchors(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"Merge PR #680?", "Merge PR #681?", true},
		{"Decision item 0", "Decision item 1", true},
		{"Use v1 API?", "Use v2 API?", true},
		{"Fix WP-100?", "Fix WP-101?", true},
		{"Merge PR #680 for WP-100?", "Merge PR #681 for WP-100?", true},
		{"Merge PR #680?", "Should we merge #680 now?", false},
		{"Squash the 40 migrations?", "Should we squash the migrations?", false},
		{"Which database should we use?", "Which database engine?", false},
		// 5083.8: Technical standards / encodings / RFCs / hashes are NOT issue anchors.
		{"Should we use UTF-8?", "Should we use UTF-16?", false},
		{"Encode as UTF-8?", "Use ISO-8601 timestamps?", false},
		{"Hash with SHA-256?", "Follow RFC-9110 caching?", false},
		{"WP-100 timeout policy?", "Use 30 second timeout?", false},
	}
	for _, tc := range cases {
		if got := HasConflictingAnchors(tc.a, tc.b); got != tc.want {
			t.Errorf("HasConflictingAnchors(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestMatchOpenDuplicate(t *testing.T) {
	open := []Candidate{
		{ID: 1, Ref: "WP:R-1", Title: "Should we squash the database migrations before shipping?", IssueID: 10, UpdatedAt: 100},
		{ID: 2, Ref: "WP:R-2", Title: "Merge PR #680 into main?", UpdatedAt: 200},
		{ID: 3, Ref: "WP:R-3", Title: "Decision item 0", UpdatedAt: 300},
	}

	// Exact normalized match on same issue
	hit := MatchOpenDuplicate(Query{Title: "should we squash the database migrations before shipping", IssueID: 10}, open)
	if hit == nil || hit.ID != 1 || hit.Score != 1.0 {
		t.Fatalf("exact match: got %+v, want ID 1 score 1.0", hit)
	}

	// Issue-less vs issue-scoped must NOT dedup in either direction (5040.6).
	if hit := MatchOpenDuplicate(Query{Title: "Should we squash the database migrations before shipping?"}, open); hit != nil {
		t.Fatalf("unscoped query should not dedup against issue-scoped open request, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Merge PR #680 into main?", IssueID: 10}, open); hit != nil {
		t.Fatalf("issue-scoped query should not dedup against unscoped open request, got %+v", hit)
	}

	// Identical short question without an issue SHOULD dedup (5040.5).
	shortOpen := []Candidate{
		{ID: 6, Ref: "WP:R-6", Title: "Use WAL?", UpdatedAt: 600},
	}
	if hit := MatchOpenDuplicate(Query{Title: "Use WAL?", Question: "Use WAL?"}, shortOpen); hit == nil || hit.ID != 6 || hit.Score != 1.0 {
		t.Fatalf("identical short unscoped question should dedup, got %+v", hit)
	}

	// Same-issue distinct follow-up questions must NOT dedup (5040.3).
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
	if hit := MatchOpenDuplicate(Query{Title: "Close PR #680?"}, open); hit != nil {
		t.Fatalf("distinct action on same PR anchor must not dedup, got %+v", hit)
	}
	// 5083.2: Longer follow-up adding a qualifier/constraint must NOT collapse into open question.
	if hit := MatchOpenDuplicate(Query{Title: "Should we squash the database migrations before shipping to production?", IssueID: 10}, open); hit != nil {
		t.Fatalf("longer follow-up adding 'to production' must not collapse into shorter open question, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Should we squash the database migrations before shipping?", IssueID: 10}, []Candidate{
		{ID: 9, Ref: "WP:R-9", Title: "Should we squash the database migrations before shipping to production?", IssueID: 10, UpdatedAt: 900},
	}); hit != nil {
		t.Fatalf("shorter general ask must not collapse into narrower open question, got %+v", hit)
	}

	// Near-duplicate on same issue
	hit = MatchOpenDuplicate(Query{Title: "Squash database migrations before shipping", IssueID: 10}, open)
	if hit == nil || hit.ID != 1 {
		t.Fatalf("near dup same issue: got %+v, want ID 1", hit)
	}

	// Shared PR anchor + shared tokens
	hit = MatchOpenDuplicate(Query{Title: "Can we merge #680 into main now?"}, open)
	if hit == nil || hit.ID != 2 {
		t.Fatalf("shared PR anchor: got %+v, want ID 2", hit)
	}

	// Identical question on two DIFFERENT issues must NOT dedup
	if hit := MatchOpenDuplicate(Query{Title: "Should we squash the database migrations before shipping?", IssueID: 20}, open); hit != nil {
		t.Fatalf("distinct issue should not dedup, got %+v", hit)
	}

	// Conflicting PR anchor must NOT dedup
	if hit := MatchOpenDuplicate(Query{Title: "Merge PR #681 into main?"}, open); hit != nil {
		t.Fatalf("conflicting PR anchor should not dedup, got %+v", hit)
	}

	// Conflicting numeric item must NOT dedup (protects TestCreateRequestHasNo200Cap)
	if hit := MatchOpenDuplicate(Query{Title: "Decision item 1"}, open); hit != nil {
		t.Fatalf("conflicting item number should not dedup, got %+v", hit)
	}

	// Exact duplicate of Decision item 0 SHOULD dedup
	if hit := MatchOpenDuplicate(Query{Title: "Decision item 0"}, open); hit == nil || hit.ID != 3 {
		t.Fatalf("exact Decision item 0 should dedup, got %+v", hit)
	}

	// Unrelated question must NOT dedup
	if hit := MatchOpenDuplicate(Query{Title: "Configure Redis TLS certificate"}, open); hit != nil {
		t.Fatalf("unrelated question should not dedup, got %+v", hit)
	}

	// Shared generic --title with distinct questions must NOT dedup (conflicting PR anchors or distinct topics).
	sharedTitleOpen := []Candidate{
		{ID: 4, Ref: "WP:R-4", Title: "Review decision", Body: "Should we merge PR #680?", UpdatedAt: 400},
		{ID: 5, Ref: "WP:R-5", Title: "Review decision", Body: "Should we use Redis?", UpdatedAt: 500},
	}
	if hit := MatchOpenDuplicate(Query{Title: "Review decision", Question: "Should we merge PR #681?"}, sharedTitleOpen); hit != nil {
		t.Fatalf("shared title with conflicting PR anchor must not dedup, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Review decision", Question: "Should we use Postgres?"}, sharedTitleOpen); hit != nil {
		t.Fatalf("shared title with distinct question must not dedup, got %+v", hit)
	}
	if hit := MatchOpenDuplicate(Query{Title: "Review decision", Question: "Should we use Redis?"}, sharedTitleOpen); hit == nil || hit.ID != 5 {
		t.Fatalf("shared title with identical question should dedup to 5, got %+v", hit)
	}
}

func TestRankPrecedentsAndBudgets(t *testing.T) {
	cands := []Candidate{
		{
			Kind:      KindAnsweredRequest,
			ID:        11,
			Ref:       "WP:R-11",
			Title:     "Which database should we use for local state?",
			Answer:    "Use SQLite with WAL mode; keep migrations forward-only.",
			State:     "answered",
			IssueID:   42,
			UpdatedAt: 500,
		},
		{
			Kind:      KindDecision,
			ID:        22,
			Ref:       "ADR7",
			Title:     "SQLite WAL mode for local state storage",
			Body:      "# Context\nWe need a local store.\n\n## Decision\nUse SQLite in WAL mode for all local state.",
			State:     "active",
			UpdatedAt: 400,
		},
		{
			Kind:      KindGlossary,
			ID:        33,
			Title:     "SQLite",
			Body:      "Embedded relational database used for local state and full-text search. See ADR7.",
			UpdatedAt: 300,
		},
		{
			Kind:      KindAnsweredRequest,
			ID:        44,
			Ref:       "WP:R-44",
			Title:     "Deploy staging cluster credentials?",
			Answer:    "Done via Vault.",
			State:     "answered",
			UpdatedAt: 600,
		},
		{
			Kind:      KindAnsweredRequest,
			ID:        55,
			Ref:       "WP:R-55",
			Title:     "Merge PR #680?",
			Answer:    "Yes, go ahead.",
			State:     "answered",
			UpdatedAt: 700,
		},
	}

	hits := RankPrecedents(Query{
		Title:   "Which database for local state with SQLite?",
		IssueID: 42,
	}, cands, RankOptions{})
	if len(hits) == 0 || len(hits) > 3 {
		t.Fatalf("got %d hits, want 1..3: %+v", len(hits), hits)
	}
	if hits[0].Kind != KindAnsweredRequest || hits[0].ID != 11 {
		t.Fatalf("top hit = %+v, want answered request 11", hits[0])
	}
	for _, h := range hits {
		if h.ID == 44 || h.ID == 55 {
			t.Fatalf("unrelated hit leaked: %+v", h)
		}
		if h.Kind == KindDecision && !strings.Contains(h.Summary, "SQLite in WAL mode") {
			t.Errorf("decision summary should prefer ## Decision section: %q", h.Summary)
		}
		if h.OpenCmd == "" {
			t.Errorf("hit %+v missing OpenCmd", h)
		}
	}

	// Issue-only / parent-only context retrieval (IncludeSameIssue: true, used by wp brief / wp next)
	// matches same-issue and parent answered requests.
	issueOnly := RankPrecedents(Query{IssueID: 42}, cands, RankOptions{IncludeSameIssue: true})
	if len(issueOnly) != 1 || issueOnly[0].ID != 11 {
		t.Fatalf("issue-only RankPrecedents = %+v, want answered request 11", issueOnly)
	}
	parentOnly := RankPrecedents(Query{ParentIssueID: 42}, cands, RankOptions{IncludeSameIssue: true})
	if len(parentOnly) != 1 || parentOnly[0].ID != 11 {
		t.Fatalf("parent-only RankPrecedents = %+v, want answered request 11", parentOnly)
	}

	// 5083.3: Stopword-only or empty-token questions on an issue must NOT match unrelated
	// same-issue answers when IncludeSameIssue is false (deflection mode).
	for _, stopQ := range []string{"What should we do?", "Can we?", "???", ""} {
		if h := RankPrecedents(Query{Title: stopQ, IssueID: 42}, cands, RankOptions{}); len(h) != 0 {
			t.Fatalf("stopword/empty query %q deflected on same issue: %+v", stopQ, h)
		}
	}

	// 5083.1: Distinct follow-ups (swapped content word or added qualifier containing old title)
	// must NOT be deflected by answered precedent.
	cacheCands := []Candidate{
		{
			Kind:      KindAnsweredRequest,
			ID:        61,
			Ref:       "WP:R-61",
			Title:     "Which cache eviction strategy should we use?",
			Answer:    "Use LRU with 5 minute TTL.",
			State:     "answered",
			IssueID:   42,
			UpdatedAt: 800,
		},
		{
			Kind:      KindDecision,
			ID:        62,
			Ref:       "ADR62",
			Title:     "Cache eviction strategy",
			Body:      "## Decision\nUse LRU for cache eviction.",
			State:     "active",
			UpdatedAt: 800,
		},
	}
	if h := RankPrecedents(Query{Title: "Which cache invalidation strategy should we use?", IssueID: 42}, cacheCands, RankOptions{}); len(h) != 0 {
		t.Fatalf("swapped content word (invalidation vs eviction) must not deflect: %+v", h)
	}
	if h := RankPrecedents(Query{Title: "Which database should we use for local state in tests?", IssueID: 42}, cands, RankOptions{}); len(h) != 0 {
		t.Fatalf("longer follow-up adding 'in tests' must not deflect: %+v", h)
	}

	// 5083.8: UTF-8 question must still match relevant answered request whose body mentions UTF-16 / ISO-8601.
	utfCands := []Candidate{
		{
			Kind:      KindAnsweredRequest,
			ID:        71,
			Ref:       "WP:R-71",
			Title:     "Which encoding should CSV exports use?",
			Body:      "Comparing UTF-16 vs UTF-8 and ISO-8601 timestamps.",
			Answer:    "Always encode CSV exports as UTF-8.",
			State:     "answered",
			UpdatedAt: 900,
		},
	}
	if h := RankPrecedents(Query{Title: "Which encoding should CSV exports use with UTF-8?"}, utfCands, RankOptions{}); len(h) != 1 || h[0].ID != 71 {
		t.Fatalf("UTF-8 query against answered request mentioning UTF-16/ISO-8601: got %+v, want ID 71", h)
	}

	// Conflicting PR anchor on answered request should not produce a hit (even on long shared titles).
	candsWithLongPR := append(append([]Candidate{}, cands...), Candidate{
		Kind:      KindAnsweredRequest,
		ID:        56,
		Ref:       "WP:R-56",
		Title:     "Merge PR #680 into main before release?",
		Answer:    "Yes, merge now.",
		State:     "answered",
		UpdatedAt: 750,
	})
	prHits := RankPrecedents(Query{Title: "Merge PR #681 into main before release?"}, candsWithLongPR, RankOptions{})
	for _, h := range prHits {
		if h.ID == 55 || h.ID == 56 {
			t.Fatalf("conflicting PR answered request should be suppressed: %+v", h)
		}
	}

	// Ordinary implementation question mentioning a glossary term must NOT be deflected by the glossary entry (5040.1).
	for _, qTitle := range []string{
		"What SQLite pragma should we set for WAL?",
		"What is the SQLite pragma for WAL?",
	} {
		gHits := RankPrecedents(Query{Title: qTitle}, []Candidate{
			{Kind: KindGlossary, ID: 33, Title: "SQLite", Body: "Embedded relational database engine used by Waypoint.", UpdatedAt: 300},
		}, RankOptions{})
		if len(gHits) != 0 {
			t.Fatalf("glossary term deflected ordinary question %q: %+v", qTitle, gHits)
		}
	}
	// Definitional question about the glossary term SHOULD match.
	for _, qTitle := range []string{"What is SQLite?", "Define SQLite", "What does SQLite mean?"} {
		gHits := RankPrecedents(Query{Title: qTitle}, []Candidate{
			{Kind: KindGlossary, ID: 33, Title: "SQLite", Body: "Embedded relational database engine used by Waypoint.", UpdatedAt: 300},
		}, RankOptions{})
		if len(gHits) != 1 || gHits[0].ID != 33 {
			t.Fatalf("definitional query %q should match glossary term: %+v", qTitle, gHits)
		}
	}

	// Unrelated question on the same issue or child issue must NOT be deflected by an answered request (5040.2).
	if h := RankPrecedents(Query{Title: "Should we paint the bikeshed chartreuse?", IssueID: 42}, cands, RankOptions{}); len(h) != 0 {
		t.Fatalf("unrelated question on same issue should not deflect: %+v", h)
	}
	if h := RankPrecedents(Query{Title: "Should we paint the bikeshed chartreuse?", ParentIssueID: 42}, cands, RankOptions{}); len(h) != 0 {
		t.Fatalf("unrelated question on child issue should not deflect: %+v", h)
	}
	// Context retrieval (IncludeSameIssue: true, used by wp brief / wp next) still surfaces same-issue/parent answered requests.
	if h := RankPrecedents(Query{Title: "Unrelated issue title", IssueID: 42}, cands, RankOptions{IncludeSameIssue: true}); len(h) != 1 || h[0].ID != 11 {
		t.Fatalf("IncludeSameIssue context lookup = %+v, want answered request 11", h)
	}
	// Two unrelated questions mentioning the same issue key anchor must not falsely match on anchor tokens alone.
	if h := RankPrecedents(Query{Title: "Should we rename the database column in WP-100?"}, []Candidate{
		{Kind: KindAnsweredRequest, ID: 77, Ref: "WP:R-77", Title: "Should we deploy WP-100 to staging?", Answer: "Yes.", State: "answered"},
	}, RankOptions{}); len(h) != 0 {
		t.Fatalf("unrelated questions sharing only WP-100 anchor should not match: %+v", h)
	}

	// Strict token/char budget enforcement on FormatHints.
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

	// Strict char budget enforcement on FormatAnsweredBlock.
	items := []AnsweredSummary{
		{Ref: "WP:R-1", Title: strings.Repeat("Question one ", 10), Answer: strings.Repeat("Answer one ", 20), State: "answered"},
		{Ref: "WP:R-2", Title: strings.Repeat("Question two ", 10), Answer: strings.Repeat("Answer two ", 20), State: "answered"},
		{Ref: "WP:R-3", Title: strings.Repeat("Question three ", 10), Answer: strings.Repeat("Answer three ", 20), State: "answered"},
		{Ref: "WP:R-4", Title: "Question four", Answer: "Should be dropped", State: "answered"},
	}
	block := FormatAnsweredBlock("Relevant answered requests (check before asking):", items, 3, DefaultMaxAnsweredChars)
	if len(block) == 0 || len(block) > DefaultMaxAnsweredChars {
		t.Fatalf("FormatAnsweredBlock len = %d, want 1..%d:\n%s", len(block), DefaultMaxAnsweredChars, block)
	}
	if strings.Contains(block, "WP:R-4") {
		t.Fatalf("FormatAnsweredBlock exceeded maxItems=3:\n%s", block)
	}

	// Small maxChars with multi-byte UTF-8 header must always produce valid UTF-8 within maxChars.
	tiny := FormatAnsweredBlock("日本語", items, 3, 2)
	if !utf8.ValidString(tiny) || len(tiny) > 2 {
		t.Fatalf("FormatAnsweredBlock tiny UTF-8 = %q (valid=%v len=%d)", tiny, utf8.ValidString(tiny), len(tiny))
	}
}
