package searchquery

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

func openTestFTS(t *testing.T, docs []struct{ key, title, body string }) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE VIRTUAL TABLE issue_search USING fts5(key, title, body, tokenize='porter unicode61 remove_diacritics 2')`); err != nil {
		t.Fatal(err)
	}
	for i, d := range docs {
		if _, err := db.Exec(`INSERT INTO issue_search(rowid, key, title, body) VALUES (?, ?, ?, ?)`, i+1, d.key, d.title, d.body); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestParseAndFTSExecution(t *testing.T) {
	docs := []struct{ key, title, body string }{
		{"WP-1", "Add A/B test for onboarding", "Experiment rollout"},
		{"WP-2", "Add A/B testing for checkout", "Experiment rollout"},
		{"WP-3", "Fix login crash on Safari", "Auth flow"},
		{"WP-4", "Fix signup crash on Firefox", "Registration flow"},
		{"WP-5", "Support search AND filter operators", "Query syntax"},
		{"WP-6", "Release notes - v2", "Changelog"},
		{"WP-7", "Investigate proc leak", "Memory"},
		{"WP-8", "Improve process startup", "Boot time"},
		{"WP-9", "Draft PR template (beta)", "Checklist"},
	}
	db := openTestFTS(t, docs)

	matchKeys := func(raw string) []string {
		t.Helper()
		p := Parse(raw)
		if p.ExcludeFTS != "" {
			rows, err := db.Query(`SELECT key FROM issue_search WHERE rowid NOT IN (SELECT rowid FROM issue_search WHERE issue_search MATCH ?) ORDER BY rowid`, p.ExcludeFTS)
			if err != nil {
				t.Fatalf("exclude %q (%s): %v", raw, p.ExcludeFTS, err)
			}
			defer rows.Close()
			var out []string
			for rows.Next() {
				var k string
				_ = rows.Scan(&k)
				out = append(out, k)
			}
			return out
		}
		if p.FTSMatch == "" {
			t.Fatalf("expected FTSMatch for %q, got empty plan %+v", raw, p)
		}
		rows, err := db.Query(`SELECT key FROM issue_search WHERE issue_search MATCH ? ORDER BY rowid`, p.FTSMatch)
		if err != nil {
			t.Fatalf("query %q -> FTS %s: %v", raw, p.FTSMatch, err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var k string
			_ = rows.Scan(&k)
			out = append(out, k)
		}
		return out
	}

	assertKeys := func(raw string, want ...string) {
		t.Helper()
		got := matchKeys(raw)
		if len(got) != len(want) {
			t.Errorf("%q -> got %v, want %v (FTS=%s)", raw, got, want, Parse(raw).FTSMatch)
			return
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%q -> got %v, want %v (FTS=%s)", raw, got, want, Parse(raw).FTSMatch)
				return
			}
		}
	}

	// Quoted phrase with slash.
	assertKeys(`"A/B test"`, "WP-1", "WP-2")
	// Unquoted A/B test.
	assertKeys(`A/B test`, "WP-1", "WP-2")
	// Parentheses + OR + AND.
	assertKeys(`(login OR signup) AND crash`, "WP-3", "WP-4")
	assertKeys(`(login OR signup) -Firefox`, "WP-3")
	assertKeys(`(login OR signup) NOT Firefox`, "WP-3")
	assertKeys(`crash AND (Safari OR Firefox)`, "WP-3", "WP-4")
	// Quoted operator words stay literal, not operators.
	assertKeys(`"search AND filter"`, "WP-5")
	// Quoted single word disables prefix wildcard ("proc" does NOT match "process").
	assertKeys(`"proc"`, "WP-7")
	// Unquoted 4-letter word allows prefix ("proc" matches "proc" and "process").
	assertKeys(`proc`, "WP-7", "WP-8")
	// Standalone punctuation token doesn't wipe out results.
	assertKeys(`Release notes - v2`, "WP-6")
	// Forgiving incomplete/unbalanced queries while typing interactively.
	assertKeys(`(login OR`, "WP-3")
	assertKeys(`login AND`, "WP-3")
	assertKeys(`(beta)`, "WP-9")
	// Pure negation excludes matching rows.
	got := matchKeys(`-crash`)
	for _, k := range got {
		if k == "WP-3" || k == "WP-4" {
			t.Errorf("-crash should exclude %s, got %v", k, got)
		}
	}
	if len(got) != len(docs)-2 {
		t.Errorf("-crash returned %d rows, want %d", len(got), len(docs)-2)
	}

	// Audit 3011.6: quoted punctuation-only term inside OR must use SQLFilter
	// rather than forcing LiteralRequired across the entire query.
	pLitOr := Parse(`login OR "->"`)
	if !pLitOr.NeedsSQLFilter || len(pLitOr.LiteralRequired) != 0 {
		t.Errorf(`Parse(login OR "->") expected NeedsSQLFilter=true and empty LiteralRequired, got %+v`, pLitOr)
	}
	sqlCond, sqlArgs := pLitOr.SQLFilter("issue_search", "i.id", "i.title", "i.description")
	if sqlCond == "" || len(sqlArgs) != 3 || sqlArgs[0] != `("login" OR "login"*)` || sqlArgs[1] != "->" || sqlArgs[2] != "->" {
		t.Errorf(`SQLFilter(login OR "->") = %q, %v`, sqlCond, sqlArgs)
	}

	// Empty, whitespace, accented, and invalid UTF-8 inputs never panic and handle empty cleanly.
	for _, emptyQ := range []string{"", "   ", "\t\n"} {
		ep := Parse(emptyQ)
		if !ep.Empty() || !ep.MatchesText("anything") {
			t.Errorf("Parse(%q) expected Empty()=true and MatchesText=true, got %+v", emptyQ, ep)
		}
	}
	if acc := Parse("café"); acc.Empty() || !acc.MatchesText("Update café menu") {
		t.Errorf("Parse(café) = %+v", acc)
	}
	// Escaped quote inside quoted phrase doubles quotes cleanly in FTS5 output (3072.15).
	escQ := Parse(`"say\"hi"`)
	if escQ.FTSMatch != `"say""hi"` {
		t.Errorf(`Parse("say\"hi").FTSMatch = %q, want "say""hi"`, escQ.FTSMatch)
	}
	// Malformed UTF-8 bytes never panic and preserve valid ASCII term 'a' (3072.18).
	badUTF := Parse(string([]byte{0xff, 0xfe, ' ', 'a', 'l', 'p', 'h', 'a'}))
	if badUTF.Expr == nil || !badUTF.MatchesText("alpha task") {
		t.Errorf("Parse(malformed UTF-8 + alpha) = %+v", badUTF)
	}
}

func TestScoreCandidateExactBeatsFuzzy(t *testing.T) {
	// 1. Exact phrase "A/B test" beats stemmed "A/B testing" and punctuation variant "A B test".
	p := Parse(`"A/B test"`)
	sExact := ScoreCandidate(p, "WP-1", "Add A/B test for onboarding", "", -2.0)
	sStem := ScoreCandidate(p, "WP-2", "Add A/B testing for onboarding", "", -2.0)
	sPunct := ScoreCandidate(p, "WP-3", "Add A B test for onboarding", "", -2.0)
	if !(sExact.Score > sStem.Score && sStem.Score > sPunct.Score) || sExact.Tier != MatchExactPhrase {
		t.Errorf("expected exact (%v, tier %q) > stem (%v) > punct (%v)", sExact, sExact.Tier, sStem, sPunct)
	}

	// 2. Exact whole word beats stemmed/prefix word.
	pWord := Parse(`test`)
	sWhole := ScoreCandidate(pWord, "WP-1", "Fix test runner", "", -2.0)
	sPrefix := ScoreCandidate(pWord, "WP-2", "Fix testing runner", "", -2.0)
	sBody := ScoreCandidate(pWord, "WP-3", "Fix runner", "runs the test suite", -2.0)
	if !(sWhole.Score > sPrefix.Score && sPrefix.Score > sBody.Score) || sBody.Tier != MatchText {
		t.Errorf("expected whole (%v) > prefix (%v) > body (%v)", sWhole, sPrefix, sBody)
	}
	sTitleExact := ScoreCandidate(pWord, "WP-4", "test", "", -2.0)
	if sTitleExact.Tier != MatchExactTitle {
		t.Errorf("expected MatchExactTitle for title == query, got %q", sTitleExact.Tier)
	}

	// 3. Operator text appearing literally in title ranks above partial OR match.
	pOr := Parse(`foo OR bar`)
	sLit := ScoreCandidate(pOr, "WP-1", "Support foo OR bar syntax", "", -2.0)
	sOne := ScoreCandidate(pOr, "WP-2", "Support foo syntax", "", -2.0)
	if !(sLit.Score > sOne.Score) {
		t.Errorf("expected literal operator match (%v) > single OR branch (%v)", sLit, sOne)
	}

	// 4. Exact key > partial key prefix > title mention.
	pKey := Parse(`WP-84`)
	sKeyExact := ScoreCandidate(pKey, "WP-84", "Old task", "", 0)
	sKeyPref := ScoreCandidate(pKey, "WP-840", "Search task", "", 0)
	sBodyKey := ScoreCandidate(pKey, "WP-999", "Unrelated", "mentions WP-84", -2.0)
	if !(sKeyExact.Score > sKeyPref.Score && sKeyPref.Score > sBodyKey.Score) || sKeyExact.Tier != MatchExactKey || sKeyPref.Tier != MatchKeyPrefix {
		t.Errorf("expected exact key (%v) > prefix key (%v) > body (%v)", sKeyExact, sKeyPref, sBodyKey)
	}
}

func TestParseKeyHint(t *testing.T) {
	cases := []struct {
		in     string
		full   string
		prefix string
		num    int
		proj   string
	}{
		{"WP-840", "WP-840", "WP-840", 840, "WP"},
		{"wp-84", "WP-84", "WP-84", 84, "WP"},
		{"wp-", "", "WP-", 0, "WP"},
		{"wp-0", "", "WP-0", 0, "WP"},
		{"WP-00840", "WP-00840", "WP-00840", 840, "WP"},
		{"ABCDEFGHIJ-1", "ABCDEFGHIJ-1", "ABCDEFGHIJ-1", 1, "ABCDEFGHIJ"},
		{"ABCDEFGHIJK-1", "", "", 0, ""},
		{"840", "", "", 840, ""},
		{"#840", "", "", 840, ""},
		{`"WP-840"`, "WP-840", "WP-840", 840, "WP"},
		{"A/B test", "", "", 0, ""},
	}
	for _, c := range cases {
		got := ParseKeyHint(c.in)
		if got.FullKey != c.full || got.PrefixKey != c.prefix || got.Number != c.num || got.Project != c.proj {
			t.Errorf("ParseKeyHint(%q) = %+v, want full=%q prefix=%q num=%d proj=%q", c.in, got, c.full, c.prefix, c.num, c.proj)
		}
	}
}

func TestMatchesTextEvaluator(t *testing.T) {
	p := Parse(`(login OR signup) -mobile "A/B test"`)
	if !p.MatchesText("A/B test for login", "desktop only") {
		t.Error("expected match for desktop login A/B test")
	}
	if p.MatchesText("A/B test for login", "mobile app") {
		t.Error("expected exclusion for mobile")
	}
	if p.MatchesText("A/B test for settings", "desktop") {
		t.Error("expected non-match without login or signup")
	}
}

// c8381: a negated or OR'd term with nothing matchable (unquoted "/") is
// skipped in memory as buildNodeSQL drops it, instead of flipping the result.
func TestMatchesTextSkipsUnmatchableTerms(t *testing.T) {
	if !Parse(`foo -/`).MatchesText("foo bar") {
		t.Error(`foo -/ should match "foo bar" like foo does`)
	}
	if Parse(`foo OR /`).MatchesText("bar baz") {
		t.Error(`foo OR / should not match text without foo`)
	}
	if !Parse(`foo OR /`).MatchesText("foo") {
		t.Error(`foo OR / should match foo`)
	}
}

// c8390: an empty group drops out of its OR or AND chain instead of ending
// it, so "a OR () OR b" is still a OR b, not a AND b.
func TestEmptyGroupKeepsOperatorChain(t *testing.T) {
	for _, tc := range []struct {
		q, text string
		want    bool
	}{
		{`alpha OR () OR beta`, "beta only", true},
		{`alpha OR () OR beta`, "alpha only", true},
		{`() OR beta`, "beta only", true},
		{`(alpha () beta) OR gamma`, "gamma only", true},
		{`(alpha () beta) OR gamma`, "alpha only", false},
		{`(alpha AND () AND beta) OR gamma`, "alpha beta", true},
	} {
		if got := Parse(tc.q).MatchesText(tc.text); got != tc.want {
			t.Errorf("Parse(%q).MatchesText(%q) = %v, want %v (expr %#v)", tc.q, tc.text, got, tc.want, Parse(tc.q).Expr)
		}
	}
}

// c8382: a pure-negation query keeps nested NOTs, so -(a -b) excludes only
// rows with a and without b.
func TestPureNegationKeepsNestedNot(t *testing.T) {
	docs := []struct{ key, title, body string }{
		{"WP-1", "alpha only", ""},
		{"WP-2", "alpha beta", ""},
		{"WP-3", "gamma", ""},
	}
	db := openTestFTS(t, docs)
	p := Parse(`-(alpha -beta)`)
	var rows *sql.Rows
	var err error
	switch {
	case p.ExcludeFTS != "":
		rows, err = db.Query(`SELECT key FROM issue_search WHERE rowid NOT IN (SELECT rowid FROM issue_search WHERE issue_search MATCH ?) ORDER BY rowid`, p.ExcludeFTS)
	case p.NeedsSQLFilter:
		cond, args := p.SQLFilter("issue_search", "rowid")
		rows, err = db.Query(`SELECT key FROM issue_search WHERE `+cond+` ORDER BY rowid`, args...)
	default:
		t.Fatalf("no filter for pure negation: %+v", p)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var k string
		_ = rows.Scan(&k)
		got = append(got, k)
	}
	if len(got) != 2 || got[0] != "WP-2" || got[1] != "WP-3" {
		t.Errorf("-(alpha -beta) = %v, want [WP-2 WP-3] (ExcludeFTS=%q)", got, p.ExcludeFTS)
	}
	if !p.MatchesText("alpha beta") || p.MatchesText("alpha only") {
		t.Error("MatchesText disagrees with the FTS exclusion")
	}
}

// MaxBodyBonus bounds what a body adds to ScoreCandidate, which is what lets
// Search and Suggest skip reading bodies that cannot change a page (3091.3).
func TestMaxBodyBonusBoundsBodyScore(t *testing.T) {
	queries := []string{`test`, `"A/B test"`, `A/B test`, `foo OR bar`, `"x" "y z" w`, `-draft`, `login -mobile`, `->`, `café`}
	titles := []string{"", "Run test", "A/B testing", "foo", "unrelated"}
	bodies := []string{"", "test", "a/b test x y z w", "foo bar café", "testing attest", "-> draft login"}
	for _, q := range queries {
		p := Parse(q)
		maxB := p.MaxBodyBonus()
		for _, title := range titles {
			base := ScoreCandidate(p, "WP-1", title, "", -1)
			for _, body := range bodies {
				got := ScoreCandidate(p, "WP-1", title, body, -1)
				if d := got.Score - base.Score; d < 0 || d > maxB+1e-9 || got.Tier != base.Tier {
					t.Errorf("%q title %q body %q: body adds %v (tier %q vs %q), bound %v", q, title, body, d, got.Tier, base.Tier, maxB)
				}
			}
		}
	}
}

// c8396: LikeSuperset must remain a true superset of MatchesText against real
// SQLite LIKE even when Go's strings.ToLower folds non-ASCII runes to ASCII
// (U+0130 'İ' -> 'i', U+212A 'K' -> 'k') on either the query or the row side.
func TestLikeSupersetUnicodeCaseFold(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE docs(id INTEGER PRIMARY KEY, title TEXT)`); err != nil {
		t.Fatal(err)
	}
	rows := []string{
		"İstanbul deployment",
		"İzmir release",
		"izmir release",
		"Kelvin scale",
		"kelvin scale",
		"İ",
		"i",
		"K",
		"k",
		"unrelated note",
	}
	for i, r := range rows {
		if _, err := db.Exec(`INSERT INTO docs(id, title) VALUES (?, ?)`, i+1, r); err != nil {
			t.Fatal(err)
		}
	}
	queries := []string{
		"istanbul",
		"İstanbul",
		"izmir",
		"İzmir",
		"kelvin",
		"Kelvin",
		"İ",
		"i",
		"K",
		"k",
		"istanbul OR kelvin",
		"İzmir OR Kelvin",
		"deployment",
	}
	for _, q := range queries {
		p := Parse(q)
		cond, args := p.LikeSuperset("title")
		sqlMatched := map[string]bool{}
		var sqlRows *sql.Rows
		if cond == "" {
			sqlRows, err = db.Query(`SELECT title FROM docs`)
		} else {
			sqlRows, err = db.Query(`SELECT title FROM docs WHERE `+cond, args...)
		}
		if err != nil {
			t.Fatalf("query %q (cond=%q): %v", q, cond, err)
		}
		for sqlRows.Next() {
			var title string
			if err := sqlRows.Scan(&title); err != nil {
				t.Fatal(err)
			}
			sqlMatched[title] = true
		}
		sqlRows.Close()
		for _, r := range rows {
			if p.MatchesText(r) && !sqlMatched[r] {
				t.Errorf("c8396: query %q MatchesText(%q)=true, but LikeSuperset(%q, %v) dropped it", q, r, cond, args)
			}
		}
		if q == "istanbul" || q == "İzmir" || q == "kelvin" || q == "deployment" {
			if sqlMatched["unrelated note"] {
				t.Errorf("query %q did not narrow out unrelated row (cond=%q, args=%v)", q, cond, args)
			}
		}
	}
}
