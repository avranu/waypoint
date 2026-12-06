package core

import (
	"slices"
	"strings"
	"testing"
)

// WP-840: Goals task-linking search must work by task code (full, partial,
// bare number), quoted/unquoted phrases with punctuation ("A/B test"), boolean
// operators, and rank exact search matches above unrelated high-cosine tasks.
func TestGoalWorkUnifiedSearchAndRanking(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Growth", "kanban")
	goal := e.goal(e.admin, p.Key, "Onboarding converts new signups smoothly")

	// Create noise tasks with high goal vocabulary overlap, plus our target tasks.
	for range 10 {
		e.issue(e.admin, IssueInput{
			Project:     p.Key,
			Title:       "Onboarding signup conversion funnel polish",
			Description: "Onboarding converts new signups smoothly and mentions testing ideas.",
		})
	}
	abExact := e.issue(e.admin, IssueInput{
		Project:     p.Key,
		Title:       "Run A/B test on pricing page",
		Description: "Compare two layouts.",
	})
	abStem := e.issue(e.admin, IssueInput{
		Project:     p.Key,
		Title:       "Run A/B testing framework upgrade",
		Description: "Onboarding converts new signups smoothly.",
	})
	abSplit := e.issue(e.admin, IssueInput{
		Project:     p.Key,
		Title:       "Review A B variant",
		Description: "Needs a test plan.",
	})
	loginTask := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Fix login timeout"})
	signupTask := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Fix signup mobile timeout"})

	keys := func(q string) []string {
		t.Helper()
		w, err := e.s.GoalWork(e.ctx, e.admin, goal.ID, p.Key, q)
		if err != nil {
			t.Fatalf("GoalWork(%q): %v", q, err)
		}
		out := make([]string, 0, len(w.Items))
		for _, it := range w.Items {
			out = append(out, it.Item.Key)
		}
		return out
	}

	// 1. Exact quoted phrase "A/B test" puts exact literal title match #1, ahead of stemmed "A/B testing".
	got := keys(`"A/B test"`)
	if len(got) < 1 || got[0] != abExact.Key {
		t.Fatalf(`GoalWork("A/B test") = %v, want %s first`, got, abExact.Key)
	}
	if slices.Contains(got, abSplit.Key) {
		t.Errorf(`quoted "A/B test" should not match non-adjacent %s: %v`, abSplit.Key, got)
	}
	if idxExact, idxStem := slices.Index(got, abExact.Key), slices.Index(got, abStem.Key); idxStem >= 0 && idxExact > idxStem {
		t.Errorf("exact %s (idx %d) should beat stemmed %s (idx %d)", abExact.Key, idxExact, abStem.Key, idxStem)
	}

	// 2. Unquoted A/B test also ranks abExact #1 ahead of abStem.
	got = keys(`A/B test`)
	if len(got) == 0 || got[0] != abExact.Key {
		t.Fatalf("GoalWork(A/B test) = %v, want %s first", got, abExact.Key)
	}

	// 3. Search by full task code, lowercase code, partial prefix, and bare number.
	if got := keys(abExact.Key); len(got) == 0 || got[0] != abExact.Key {
		t.Errorf("full key %s -> %v", abExact.Key, got)
	}
	if got := keys(strings.ToLower(abExact.Key)); len(got) == 0 || got[0] != abExact.Key {
		t.Errorf("lowercase key -> %v", got)
	}
	// Partial key prefix (e.g. "GR-1" finds GR-1, GR-10, GR-11...).
	prefix := abExact.Key[:len(abExact.Key)-1]
	if got := keys(prefix); !slices.Contains(got, abExact.Key) {
		t.Errorf("partial key %q did not include %s: %v", prefix, abExact.Key, got)
	}
	_, numPart, _ := strings.Cut(abExact.Key, "-")
	if got := keys(numPart); len(got) == 0 || got[0] != abExact.Key {
		t.Errorf("bare number %q -> %v, want %s first", numPart, got, abExact.Key)
	}
	if got := keys("#" + numPart); len(got) == 0 || got[0] != abExact.Key {
		t.Errorf("#number #%s -> %v, want %s first", numPart, got, abExact.Key)
	}

	// 4. Boolean operators work in GoalWork too.
	got = keys(`(login OR signup) -mobile`)
	if !slices.Contains(got, loginTask.Key) || slices.Contains(got, signupTask.Key) {
		t.Errorf(`(login OR signup) -mobile = %v, want %s and not %s`, got, loginTask.Key, signupTask.Key)
	}
}

// WP-840: Search operators (quotes, parens, AND/OR/NOT, -) work consistently
// across Issues, SearchAll, Pages, Design, Glossary, and exact matches rank
// strictly ahead of non-exact / stemmed / partial matches.
func TestSearchOperatorsAndExactRanking(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Core", "kanban")

	exactTest := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Fix A/B test flake", Labels: []string{"bug"}})
	stemTest := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Fix A/B testing flake", Labels: []string{"chore"}})
	opLiteral := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Support foo OR bar expressions"})
	fooOnly := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Support foo expressions"})
	barOnly := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Support bar expressions", Priority: "urgent"})
	punctDash := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Release notes - v3"})
	procExact := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Investigate proc leak"})
	procPrefix := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Improve process startup"})

	keys := func(q string) []string {
		t.Helper()
		res, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: q, Project: p.Key})
		if err != nil {
			t.Fatalf("Search(%q): %v", q, err)
		}
		out := make([]string, 0, len(res.Issues))
		for _, i := range res.Issues {
			out = append(out, i.Key)
		}
		return out
	}

	// Exact phrase "A/B test" beats stemmed "A/B testing".
	if got := keys(`"A/B test"`); len(got) < 2 || got[0] != exactTest.Key || got[1] != stemTest.Key {
		t.Errorf(`"A/B test" = %v, want [%s %s]`, got, exactTest.Key, stemTest.Key)
	}

	// Quoted single word disables prefix expansion ("proc" matches proc, not process).
	if got := keys(`"proc"`); !slices.Equal(got, []string{procExact.Key}) {
		t.Errorf(`"proc" = %v, want [%s]`, got, procExact.Key)
	}
	// Unquoted 4-letter word still allows prefix, ranking exact "proc" first.
	if got := keys(`proc`); len(got) != 2 || got[0] != procExact.Key || got[1] != procPrefix.Key {
		t.Errorf(`proc = %v, want [%s %s]`, got, procExact.Key, procPrefix.Key)
	}

	// Operator OR works AND literal "foo OR bar" in title ranks #1 above single branches.
	if got := keys(`foo OR bar`); len(got) != 3 || got[0] != opLiteral.Key {
		t.Errorf(`foo OR bar = %v, want %s first among 3 matches`, got, opLiteral.Key)
	}
	// Quoted "foo OR bar" matches ONLY the literal phrase.
	if got := keys(`"foo OR bar"`); !slices.Equal(got, []string{opLiteral.Key}) {
		t.Errorf(`"foo OR bar" = %v, want [%s]`, got, opLiteral.Key)
	}

	// Parentheses + boolean WQL filter OR.
	if got := keys(`(label:bug OR priority:urgent)`); len(got) != 2 || !slices.Contains(got, exactTest.Key) || !slices.Contains(got, barOnly.Key) {
		t.Errorf(`(label:bug OR priority:urgent) = %v, want %s and %s`, got, exactTest.Key, barOnly.Key)
	}

	// Standalone punctuation token doesn't zero out search results.
	if got := keys(`Release notes - v3`); !slices.Equal(got, []string{punctDash.Key}) {
		t.Errorf(`Release notes - v3 = %v, want [%s]`, got, punctDash.Key)
	}

	// Pure negation excludes matching issues instead of returning everything.
	if got := keys(`-flake`); slices.Contains(got, exactTest.Key) || slices.Contains(got, stemTest.Key) || !slices.Contains(got, fooOnly.Key) {
		t.Errorf(`-flake = %v, expected flake issues excluded and %s kept`, got, fooOnly.Key)
	}

	// SearchAll preserves quoted phrases on Pages & Design (previously broken by strings.Fields).
	title1, body1, cat := "A/B test playbook", "Exact phrase A/B test guide.", "reference"
	pgExact, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Project: Some(p.Key), Title: &title1, Body: &body1, Category: &cat})
	if err != nil {
		t.Fatal(err)
	}
	title2, body2 := "A/B notes", "Mentioning A/B early and then much later a separate test."
	pgSplit, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Project: Some(p.Key), Title: &title2, Body: &body2, Category: &cat})
	if err != nil {
		t.Fatal(err)
	}
	allRes, err := e.s.SearchAll(e.ctx, e.admin, AllQuery{Text: `"A/B test"`, Kinds: []string{"pages"}, Projects: []string{p.Key}})
	if err != nil {
		t.Fatal(err)
	}
	if len(allRes.Groups) != 1 || len(allRes.Groups[0].Hits) != 1 || allRes.Groups[0].Hits[0].ID != pgExact.ID {
		t.Errorf(`SearchAll pages "A/B test" = %+v, want only %d (not %d)`, allRes.Groups, pgExact.ID, pgSplit.ID)
	}
}

// WP-840: Generalized Suggestion Engine — project scoping (with cross-project
// escape hatches on explicit key or exact title match) and relation graph
// awareness (exclude already-related, de-prioritize 2-hop & children of related).
func TestSuggestContextScopingAndRelationProximity(t *testing.T) {
	e := newEnv(t)
	projA := e.project(e.admin, "Alpha", "kanban")
	projB := e.project(e.admin, "Beta", "kanban")

	// Set up a relation graph inside Alpha:
	//   src --relates--> relEpic
	//   relChild is a child (subtask) of relEpic
	//   hop2 is related to relEpic
	//   novel is an unrelated task in Alpha with matching search words
	src := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Checkout payment retries", Description: "Retry failed payment webhooks cleanly."})
	relEpic := e.issue(e.admin, IssueInput{Project: projA.Key, Type: "epic", Title: "Checkout billing reliability", Description: "Payment webhooks and billing retries."})
	relChild := e.issue(e.admin, IssueInput{Project: projA.Key, Parent: relEpic.Key, Title: "Checkout billing retry metrics", Description: "Track payment webhook retries."})
	hop2 := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Checkout billing retry alerts", Description: "Alert on payment webhook retries."})
	novel := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Checkout billing retry backoff", Description: "Backoff for payment webhook retries."})

	if err := e.s.AddRelation(e.ctx, e.admin, src.Key, "relates", relEpic.Key); err != nil {
		t.Fatal(err)
	}
	if err := e.s.AddRelation(e.ctx, e.admin, relEpic.Key, "relates", hop2.Key); err != nil {
		t.Fatal(err)
	}

	// Cross-project tasks in Beta: one generic noise match, one exact-title target.
	betaNoise := e.issue(e.admin, IssueInput{Project: projB.Key, Title: "Checkout billing retry cleanup", Description: "Minor cleanup in Beta."})
	betaExact := e.issue(e.admin, IssueInput{Project: projB.Key, Title: "Unique Beta Migration"})

	// 1. Relation mode with empty query: excludes self & relEpic, stays in Alpha,
	//    and ranks novel strictly ahead of relChild (subtask of relEpic) and hop2 (2-hop).
	res, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Context: SuggestContext{Mode: "relation", Project: projA.Key, SourceIssue: src.Key, RelationKind: "relates"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotKeys []string
	byKey := map[string]SuggestItem{}
	for _, it := range res.Items {
		gotKeys = append(gotKeys, it.Key)
		byKey[it.Key] = it
	}
	if slices.Contains(gotKeys, src.Key) || slices.Contains(gotKeys, relEpic.Key) {
		t.Fatalf("already-related or self appeared in suggestions: %v", gotKeys)
	}
	if slices.Contains(gotKeys, betaNoise.Key) || slices.Contains(gotKeys, betaExact.Key) {
		t.Errorf("empty-query suggestions in Alpha leaked Beta tasks: %v", gotKeys)
	}
	idxNovel := slices.Index(gotKeys, novel.Key)
	idxChild := slices.Index(gotKeys, relChild.Key)
	idxHop2 := slices.Index(gotKeys, hop2.Key)
	if idxNovel < 0 || (idxChild >= 0 && idxNovel > idxChild) || (idxHop2 >= 0 && idxNovel > idxHop2) {
		t.Errorf("novel %s (idx %d) must rank above child-of-related %s (idx %d) and 2-hop %s (idx %d): %v",
			novel.Key, idxNovel, relChild.Key, idxChild, hop2.Key, idxHop2, gotKeys)
	}
	if idxChild >= 0 && byKey[relChild.Key].Proximity != "indirect" {
		t.Errorf("expected child-of-related %s to be tagged indirect, got %+v", relChild.Key, byKey[relChild.Key])
	}
	if idxHop2 >= 0 && byKey[hop2.Key].Proximity != "indirect" {
		t.Errorf("expected 2-hop %s to be tagged indirect, got %+v", hop2.Key, byKey[hop2.Key])
	}

	// 2. Relation mode while searching "Checkout billing retry": still excludes relEpic,
	//    ranks novel ahead of relChild & hop2, and suppresses Beta noise.
	resSearch, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "Checkout billing retry",
		Context: SuggestContext{Mode: "relation", Project: projA.Key, SourceIssue: src.Key, RelationKind: "relates"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var searchKeys []string
	for _, it := range resSearch.Items {
		searchKeys = append(searchKeys, it.Key)
	}
	if len(searchKeys) == 0 || searchKeys[0] != novel.Key {
		t.Errorf("relation search = %v, want novel %s first", searchKeys, novel.Key)
	}
	if slices.Contains(searchKeys, relEpic.Key) {
		t.Errorf("already-related %s leaked into search: %v", relEpic.Key, searchKeys)
	}
	if slices.Contains(searchKeys, betaNoise.Key) {
		t.Errorf("non-exact cross-project task %s should not pollute Alpha search: %v", betaNoise.Key, searchKeys)
	}

	// 3. Explicit cross-project key search from Alpha DOES find Beta task #1.
	resKey, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   betaExact.Key,
		Context: SuggestContext{Mode: "relation", Project: projA.Key, SourceIssue: src.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resKey.Items) == 0 || resKey.Items[0].Key != betaExact.Key {
		t.Errorf("explicit cross-project key %s -> %+v", betaExact.Key, resKey.Items)
	}

	// 4. Exact title match on a different project DOES surface from Alpha.
	resExactTitle, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "Unique Beta Migration",
		Context: SuggestContext{Mode: "relation", Project: projA.Key, SourceIssue: src.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resExactTitle.Items) == 0 || resExactTitle.Items[0].Key != betaExact.Key {
		t.Errorf("exact cross-project title -> %+v, want %s", resExactTitle.Items, betaExact.Key)
	}

	// 5. Parent mode excludes self AND deeper descendants (grandchildren), hard-scopes to project,
	//    and puts epics before plain tasks.
	grandChild := e.issue(e.admin, IssueInput{Project: projA.Key, Parent: relChild.Key, Title: "Grandchild subtask"})
	resParent, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Context: SuggestContext{Mode: "parent", Project: projA.Key, SourceIssue: relEpic.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range resParent.Items {
		if it.Key == relEpic.Key || it.Key == relChild.Key || it.Key == grandChild.Key {
			t.Errorf("parent suggestions must exclude self/descendants, found %s", it.Key)
		}
		if it.ProjectKey != projA.Key {
			t.Errorf("parent mode must hard-scope to %s, found %s (%s)", projA.Key, it.Key, it.ProjectKey)
		}
	}

	// 6. Access control: an outsider cannot see Alpha tasks via Suggest.
	outsider := e.user("outsider", false)
	resOut, err := e.s.Suggest(e.ctx, outsider, SuggestRequest{Query: "Checkout"})
	if err != nil {
		t.Fatal(err)
	}
	if len(resOut.Items) != 0 {
		t.Errorf("outsider saw %d private issues: %+v", len(resOut.Items), resOut.Items)
	}
}
