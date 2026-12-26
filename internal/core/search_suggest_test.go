package core

import (
	"fmt"
	"math"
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
	if idxNovel < 0 || idxChild < 0 || idxHop2 < 0 || idxNovel > idxChild || idxNovel > idxHop2 {
		t.Errorf("novel %s (idx %d) must appear and rank above child-of-related %s (idx %d) and 2-hop %s (idx %d): %v",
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
	topEpic := e.issue(e.admin, IssueInput{Project: projA.Key, Type: "epic", Title: "Top-level Billing Epic"})
	grandChild := e.issue(e.admin, IssueInput{Project: projA.Key, Parent: relChild.Key, Title: "Grandchild subtask"})
	resParent, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Context: SuggestContext{Mode: "parent", Project: projA.Key, SourceIssue: relEpic.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resParent.Items) == 0 {
		t.Fatalf("parent mode returned 0 items, expected at least %s", topEpic.Key)
	}
	topEpicIdx, novelParentIdx := -1, -1
	for idx, it := range resParent.Items {
		if it.Key == relEpic.Key || it.Key == relChild.Key || it.Key == grandChild.Key {
			t.Errorf("parent suggestions must exclude self/descendants, found %s", it.Key)
		}
		if it.ProjectKey != projA.Key {
			t.Errorf("parent mode must hard-scope to %s, found %s (%s)", projA.Key, it.Key, it.ProjectKey)
		}
		if it.Key == topEpic.Key {
			topEpicIdx = idx
		}
		if it.Key == novel.Key {
			novelParentIdx = idx
		}
	}
	if topEpicIdx < 0 || (novelParentIdx >= 0 && topEpicIdx > novelParentIdx) {
		t.Errorf("parent mode should include epic %s (idx %d) ahead of plain task %s (idx %d)", topEpic.Key, topEpicIdx, novel.Key, novelParentIdx)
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

// Audit #3011 regressions:
//   - 3011.1: Suggest enforces viewer access on source_issue, source_type/source_id,
//     and filters hidden anchor keys out of relation hints & exclusions.
//   - 3011.2: Suggest compiles full boolean WQL expressions (NOT type:bug, OR).
//   - 3011.3: Parent mode excludes descendants without demoting ancestors/siblings/related epics.
//   - 3011.4: Search pagination over re-ranked relevance results is stable across offsets.
//   - 3011.5: Queue mode hard-scopes to its project when one is given.
//   - 3011.6: Quoted punctuation-only terms inside OR (e.g. `foo OR "->"`) match either branch.
func TestAudit3011SearchAndSuggestFixes(t *testing.T) {
	e := newEnv(t)
	pub := e.project(e.admin, "Public", "kanban")
	sec := e.project(e.admin, "Secret", "kanban")
	viewer := e.user("viewer", false)
	if err := e.s.SetMember(e.ctx, e.admin, pub.Key, "viewer", "viewer"); err != nil {
		t.Fatal(err)
	}

	// --- 3011.1: Access control on source_issue, hidden anchors, and source_type/source_id ---
	pubSrc := e.issue(e.admin, IssueInput{Project: pub.Key, Title: "Public source task"})
	pubTarget := e.issue(e.admin, IssueInput{Project: pub.Key, Title: "Public shared target"})
	secHidden := e.issue(e.admin, IssueInput{Project: sec.Key, Title: "Secret bridge issue"})
	if err := e.s.AddRelation(e.ctx, e.admin, pubSrc.Key, "relates", secHidden.Key); err != nil {
		t.Fatal(err)
	}
	if err := e.s.AddRelation(e.ctx, e.admin, secHidden.Key, "relates", pubTarget.Key); err != nil {
		t.Fatal(err)
	}
	// Passing an unreadable source_issue must fail with not found.
	if _, err := e.s.Suggest(e.ctx, viewer, SuggestRequest{
		Query:   "Public",
		Context: SuggestContext{Mode: "relation", SourceIssue: secHidden.Key},
	}); err == nil {
		t.Fatal("3011.1: expected error when non-member supplies hidden source_issue")
	}
	// Even with a visible source_issue related to a hidden bridge issue, the hidden
	// key must NEVER leak into Reason strings on visible 2-hop candidates.
	resLeak, err := e.s.Suggest(e.ctx, viewer, SuggestRequest{
		Query:   "Public shared target",
		Context: SuggestContext{Mode: "relation", Project: pub.Key, SourceIssue: pubSrc.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range resLeak.Items {
		if strings.Contains(it.Reason, secHidden.Key) {
			t.Errorf("3011.1: hidden key %s leaked into Reason %q on %s", secHidden.Key, it.Reason, it.Key)
		}
	}
	// Hidden design note source_type/source_id must NOT filter out linked visible issues.
	secTitle, secKind := "Secret design note", "note"
	secNote, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &secTitle, Kind: &secKind, Project: &sec.Key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AddItemLink(e.ctx, e.admin, LinkInput{
		From: LinkEnd{Type: KDesign, ID: secNote.ID},
		To:   LinkEnd{Type: KIssue, Key: pubTarget.Key},
		Rel:  "relates",
	}); err != nil {
		t.Fatal(err)
	}
	resLinkProbe, err := e.s.Suggest(e.ctx, viewer, SuggestRequest{
		Query:   "Public shared target",
		Kinds:   []string{"issue", "design"},
		Context: SuggestContext{Mode: "link", Project: pub.Key, SourceType: KDesign, SourceID: secNote.ID, RelationKind: "relates"},
	})
	if err != nil {
		t.Fatal(err)
	}
	foundTarget := false
	for _, it := range resLinkProbe.Items {
		if it.Key == pubTarget.Key {
			foundTarget = true
		}
	}
	if !foundTarget {
		t.Errorf("3011.1: hidden source_type/source_id silently excluded visible linked target %s", pubTarget.Key)
	}

	// --- 3011.2: Boolean WQL filters in Suggest (NOT type:bug, type:bug OR type:epic, type:bug OR login) ---
	bugIss := e.issue(e.admin, IssueInput{Project: pub.Key, Type: "bug", Title: "Crash on submit"})
	epicIss := e.issue(e.admin, IssueInput{Project: pub.Key, Type: "epic", Title: "Platform overhaul"})
	loginStory := e.issue(e.admin, IssueInput{Project: pub.Key, Type: "story", Title: "Improve login flow"})

	resNotBug, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "NOT type:bug",
		Context: SuggestContext{Mode: "general", Project: pub.Key, HardProject: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range resNotBug.Items {
		if it.Key == bugIss.Key {
			t.Errorf("3011.2: NOT type:bug returned bug %s", bugIss.Key)
		}
	}
	resOrType, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "type:bug OR type:epic",
		Context: SuggestContext{Mode: "general", Project: pub.Key, HardProject: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	orKeys := make([]string, 0, len(resOrType.Items))
	for _, it := range resOrType.Items {
		orKeys = append(orKeys, it.Key)
	}
	if !slices.Contains(orKeys, bugIss.Key) || !slices.Contains(orKeys, epicIss.Key) || slices.Contains(orKeys, loginStory.Key) {
		t.Errorf("3011.2: type:bug OR type:epic = %v, want %s and %s (not %s)", orKeys, bugIss.Key, epicIss.Key, loginStory.Key)
	}
	resMixedOr, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "type:bug OR login",
		Context: SuggestContext{Mode: "general", Project: pub.Key, HardProject: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	mixedKeys := make([]string, 0, len(resMixedOr.Items))
	for _, it := range resMixedOr.Items {
		mixedKeys = append(mixedKeys, it.Key)
	}
	if !slices.Contains(mixedKeys, bugIss.Key) || !slices.Contains(mixedKeys, loginStory.Key) {
		t.Errorf("3011.2: type:bug OR login = %v, want %s and %s", mixedKeys, bugIss.Key, loginStory.Key)
	}

	// c8389: text with nothing matchable ("/") matches nothing, whether it is
	// the top-level text, a text: filter, or a text operand nested in a
	// boolean expression, so all three spellings find the epic and no bug.
	for _, q := range []string{"type:epic OR (type:bug text:/)", "type:epic OR (type:bug /)"} {
		res, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: q, Project: pub.Key})
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, iss := range res.Issues {
			keys = append(keys, iss.Key)
		}
		if !slices.Contains(keys, epicIss.Key) || slices.Contains(keys, bugIss.Key) {
			t.Errorf("c8389: Search(%q) = %v, want %s and not %s", q, keys, epicIss.Key, bugIss.Key)
		}
	}
	if res, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: "type:bug /", Project: pub.Key}); err != nil {
		t.Fatal(err)
	} else if len(res.Issues) != 0 {
		t.Errorf("c8389: Search(type:bug /) returned %d issues, want none", len(res.Issues))
	}

	// --- 3011.3: Parent mode must NOT demote ancestors/siblings/related epics ---
	grandEpic := e.issue(e.admin, IssueInput{Project: pub.Key, Type: "epic", Title: "Grandparent epic"})
	parentEpic := e.issue(e.admin, IssueInput{Project: pub.Key, Type: "epic", Parent: grandEpic.Key, Title: "Direct parent epic"})
	storyB := e.issue(e.admin, IssueInput{Project: pub.Key, Type: "story", Parent: parentEpic.Key, Title: "Child story"})
	plainTask := e.issue(e.admin, IssueInput{Project: pub.Key, Type: "task", Title: "Unrelated plain task"})
	resParent, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Context: SuggestContext{Mode: "parent", Project: pub.Key, SourceIssue: storyB.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	grandIdx, plainIdx := -1, -1
	for idx, it := range resParent.Items {
		if it.Key == grandEpic.Key {
			grandIdx = idx
			if it.Proximity == "indirect" {
				t.Errorf("3011.3: grandparent epic %s was tagged indirect in parent mode", grandEpic.Key)
			}
		}
		if it.Key == plainTask.Key {
			plainIdx = idx
		}
	}
	if grandIdx < 0 || (plainIdx >= 0 && grandIdx > plainIdx) {
		t.Errorf("3011.3: grandparent epic (idx %d) should outrank plain task (idx %d)", grandIdx, plainIdx)
	}

	// --- 3011.5: Queue mode hard-scopes to its project ---
	resQueue, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "Secret bridge issue",
		Context: SuggestContext{Mode: "queue", Project: pub.Key},
		Options: SuggestOptions{ExcludeAgent: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resQueue.Items) != 0 {
		t.Errorf("3011.5: queue mode scoped to %s leaked cross-project issues: %+v", pub.Key, resQueue.Items)
	}

	// --- 3011.6: Quoted punctuation-only term in OR (`foo OR "->"`) ---
	arrowIss := e.issue(e.admin, IssueInput{Project: pub.Key, Title: "Redirect A -> B"})
	fooIss := e.issue(e.admin, IssueInput{Project: pub.Key, Title: "Plain foo helper"})
	resLitOr, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: `foo OR "->"`, Project: pub.Key})
	if err != nil {
		t.Fatal(err)
	}
	litOrKeys := make([]string, 0, len(resLitOr.Issues))
	for _, i := range resLitOr.Issues {
		litOrKeys = append(litOrKeys, i.Key)
	}
	if !slices.Contains(litOrKeys, arrowIss.Key) || !slices.Contains(litOrKeys, fooIss.Key) {
		t.Errorf(`3011.6: Search(foo OR "->") = %v, want both %s and %s`, litOrKeys, arrowIss.Key, fooIss.Key)
	}

	// --- 3011.4: Stable relevance pagination across offsets (no duplicates or skips) ---
	pagProj := e.project(e.admin, "Paginate", "kanban")
	for i := range 180 {
		title := "Running testing batch worker"
		if i >= 155 && i < 165 {
			title = "Fix exact test runner"
		}
		e.issue(e.admin, IssueInput{Project: pagProj.Key, Title: title})
	}
	full, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: "test", Project: pagProj.Key, Limit: 180, Offset: 0})
	if err != nil {
		t.Fatal(err)
	}
	var paged []string
	seen := map[string]bool{}
	for off := 0; off < 180; off += 50 {
		pg, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: "test", Project: pagProj.Key, Limit: 50, Offset: off})
		if err != nil {
			t.Fatal(err)
		}
		for _, iss := range pg.Issues {
			if seen[iss.Key] {
				t.Fatalf("3011.4: duplicate issue %s across pages at offset %d", iss.Key, off)
			}
			seen[iss.Key] = true
			paged = append(paged, iss.Key)
		}
	}
	fullKeys := make([]string, 0, len(full.Issues))
	for _, iss := range full.Issues {
		fullKeys = append(fullKeys, iss.Key)
	}
	if !slices.Equal(paged, fullKeys) {
		t.Errorf("3011.4: paginated order (len %d) diverged from single-page order (len %d)", len(paged), len(fullKeys))
	}
	// The request's offset has no upper bound: one near MaxInt must not
	// overflow Offset+Limit into a negative page end (a panic) in the rerank.
	far, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: "test", Project: pagProj.Key, Limit: 50, Offset: math.MaxInt})
	if err != nil {
		t.Fatal(err)
	}
	if len(far.Issues) != 0 || far.Total != 180 {
		t.Errorf("Offset=MaxInt returned %d issues (Total=%d), want 0 (Total=180)", len(far.Issues), far.Total)
	}
}

// Audit #3010 regressions:
//   - 3010.1: SearchAll pages preserves exact-title-first order instead of BM25-only re-sort.
//   - 3010.2: Bare number query ("1") does NOT promote cross-project #1 as exactCross.
//   - 3010.4: Design/glossary/page suggestions honor soft/hard project scoping & AllowCrossProject.
//   - 3010.5: SuggestRelations keeps explicit stated dependency on a grandparent ancestor.
//   - 3010.6/3010.7: Punctuation-only queries ("/", "(", "-") return empty consistently.
//   - 3010.9: GoalWork with NeedsSQLFilter + LiteralRequired executes cleanly with exact arg binding.
//   - 3010.11: ListDesign/ListGlossary with mixed FTS + punctuation literal (`foo "->"`) enforces both.
//   - 3010.12: WQL filter + operator (`type:bug AND "A/B test"`) strips dangling operator cleanly.
//   - 3010.13: In-project exact key does not flip explicitCrossProject for other results.
//   - 3010.20: GoalWork surfaces cross-project exact title match.
//   - 3010.22: WQL grouped `text:(a OR b) OR c` parses and executes cleanly.
func TestAudit3010Fixes(t *testing.T) {
	e := newEnv(t)
	projA := e.project(e.admin, "Alpha", "kanban")
	projB := e.project(e.admin, "Beta", "kanban")

	// --- 3010.1: SearchAll pages preserves exact-title-first ranking ---
	cat := "reference"
	exactTitle, exactBody := "test", "Short summary."
	pgExact, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Project: Some(projA.Key), Title: &exactTitle, Body: &exactBody, Category: &cat})
	if err != nil {
		t.Fatal(err)
	}
	denseTitle, denseBody := "testing guide", "testing testing testing testing testing testing testing testing"
	pgDense, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Project: Some(projA.Key), Title: &denseTitle, Body: &denseBody, Category: &cat})
	if err != nil {
		t.Fatal(err)
	}
	allPages, err := e.s.SearchAll(e.ctx, e.admin, AllQuery{Text: "test", Kinds: []string{"pages"}, Projects: []string{projA.Key}})
	if err != nil {
		t.Fatal(err)
	}
	if len(allPages.Groups) != 1 || len(allPages.Groups[0].Hits) < 2 || allPages.Groups[0].Hits[0].ID != pgExact.ID {
		t.Errorf("3010.1: SearchAll pages(\"test\") = %+v, want exact title %d before dense %d", allPages.Groups, pgExact.ID, pgDense.ID)
	}

	// --- 3010.2: Bare number stays scoped to current project ---
	a1 := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Alpha first task"})
	b1 := e.issue(e.admin, IssueInput{Project: projB.Key, Title: "Beta first task"})
	resBareNum, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "1",
		Context: SuggestContext{Mode: "general", Project: projA.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resBareNum.Items) == 0 || resBareNum.Items[0].Key != a1.Key {
		t.Fatalf("3010.2: Suggest(1, project=%s) = %+v, want %s first", projA.Key, resBareNum.Items, a1.Key)
	}
	for _, it := range resBareNum.Items {
		if it.Key == b1.Key {
			t.Errorf("3010.2: bare number '1' in %s leaked cross-project %s", projA.Key, b1.Key)
		}
	}

	// --- 3010.4: Design / glossary / page suggestions honor AllowCrossProject=false & project scope ---
	dTitleA, dKind := "Retry Strategy", "note"
	dNoteA, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &dTitleA, Kind: &dKind, Project: &projA.Key})
	if err != nil {
		t.Fatal(err)
	}
	dTitleB := "Retry Strategy Beta"
	dNoteB, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &dTitleB, Kind: &dKind, Project: &projB.Key})
	if err != nil {
		t.Fatal(err)
	}
	allowFalse := false
	resDesignNoCross, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "Retry Strategy",
		Kinds:   []string{KDesign},
		Context: SuggestContext{Mode: "link", Project: projA.Key},
		Options: SuggestOptions{AllowCrossProject: &allowFalse},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range resDesignNoCross.Items {
		if it.ID == dNoteB.ID {
			t.Errorf("3010.4: design suggestion leaked cross-project note %d when AllowCrossProject=false", dNoteB.ID)
		}
	}
	if len(resDesignNoCross.Items) == 0 || resDesignNoCross.Items[0].ID != dNoteA.ID {
		t.Errorf("3010.4: expected in-project design %d first, got %+v", dNoteA.ID, resDesignNoCross.Items)
	}
	// Exact title cross-project escape hatch still works when AllowCrossProject is not false.
	resDesignCrossExact, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   dTitleB,
		Kinds:   []string{KDesign},
		Context: SuggestContext{Mode: "link", Project: projA.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resDesignCrossExact.Items) == 0 || resDesignCrossExact.Items[0].ID != dNoteB.ID {
		t.Errorf("3010.4: exact cross-project design title should surface %d, got %+v", dNoteB.ID, resDesignCrossExact.Items)
	}

	// --- 3010.5: SuggestRelations keeps explicit stated dependency on a grandparent ancestor ---
	gp := e.issue(e.admin, IssueInput{Project: projA.Key, Type: "epic", Title: "Grandparent foundation"})
	par := e.issue(e.admin, IssueInput{Project: projA.Key, Type: "story", Parent: gp.Key, Title: "Middle layer"})
	leaf := e.issue(e.admin, IssueInput{
		Project:     projA.Key,
		Parent:      par.Key,
		Title:       "Leaf rollout",
		Description: "Blocked by " + gp.Key + " before rollout.",
	})
	sugs, err := e.s.SuggestRelations(e.ctx, e.admin, leaf.Key)
	if err != nil {
		t.Fatal(err)
	}
	foundGP := false
	for _, sg := range sugs.Suggestions {
		if sg.Key == gp.Key {
			foundGP = true
		}
	}
	if !foundGP {
		t.Errorf("3010.5: SuggestRelations dropped explicit stated dependency on grandparent %s: %+v", gp.Key, sugs.Suggestions)
	}

	// --- 3010.6 & 3010.7: Punctuation-only queries return empty consistently ---
	goal := e.goal(e.admin, projA.Key, "Ship reliable search")
	for _, punctQ := range []string{"/", "(", "-"} {
		if res, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: punctQ, Project: projA.Key}); err != nil {
			t.Errorf("3010.6: Search(%q) err: %v", punctQ, err)
		} else if len(res.Issues) != 0 {
			t.Errorf("3010.6: Search(%q) returned %d issues, want 0", punctQ, len(res.Issues))
		}
		if pages, err := e.s.ListPages(e.ctx, e.admin, PageQuery{Project: projA.Key, Text: punctQ}); err != nil {
			t.Errorf("3010.6: ListPages(%q) err: %v", punctQ, err)
		} else if len(pages) != 0 {
			t.Errorf("3010.6: ListPages(%q) returned %d pages, want 0", punctQ, len(pages))
		}
		if gw, err := e.s.GoalWork(e.ctx, e.admin, goal.ID, projA.Key, punctQ); err != nil {
			t.Errorf("3010.7: GoalWork(%q) err: %v", punctQ, err)
		} else if len(gw.Items) != 0 {
			t.Errorf("3010.7: GoalWork(%q) returned %d items, want 0", punctQ, len(gw.Items))
		}
		if sg, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{Query: punctQ, Context: SuggestContext{Mode: "general", Project: projA.Key}}); err != nil {
			t.Errorf("3010.7: Suggest(%q) err: %v", punctQ, err)
		} else if len(sg.Items) != 0 {
			t.Errorf("3010.7: Suggest(%q) returned %d items, want 0", punctQ, len(sg.Items))
		}
	}

	// --- 3010.9 & 3010.20: GoalWork SQL arg alignment (NeedsSQLFilter + LiteralRequired) + cross-project exact title ---
	arrowLogin := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "login flow A -> B"})
	_ = e.issue(e.admin, IssueInput{Project: projA.Key, Title: "login flow plain"})
	betaExactGoal := e.issue(e.admin, IssueInput{Project: projB.Key, Title: "Exact Cross Goal Title"})

	gwMixed, err := e.s.GoalWork(e.ctx, e.admin, goal.ID, projA.Key, `(login OR NOT mobile) "->"`)
	if err != nil {
		t.Fatalf("3010.9: GoalWork NeedsSQLFilter+LiteralRequired failed: %v", err)
	}
	if len(gwMixed.Items) != 1 || gwMixed.Items[0].Item.Key != arrowLogin.Key {
		t.Errorf("3010.9: GoalWork((login OR NOT mobile) \"->\") = %+v, want only %s", gwMixed.Items, arrowLogin.Key)
	}
	gwCross, err := e.s.GoalWork(e.ctx, e.admin, goal.ID, projA.Key, "Exact Cross Goal Title")
	if err != nil {
		t.Fatal(err)
	}
	if len(gwCross.Items) == 0 || gwCross.Items[0].Item.Key != betaExactGoal.Key {
		t.Errorf("3010.20: GoalWork cross-project exact title = %+v, want %s first", gwCross.Items, betaExactGoal.Key)
	}

	// --- 3010.11: ListDesign & ListGlossary enforce both FTS and punctuation literal ---
	dArrowTitle, dPlainTitle := "foo A -> B pipeline", "foo plain pipeline"
	dArrow, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &dArrowTitle, Kind: &dKind, Project: &projA.Key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &dPlainTitle, Kind: &dKind, Project: &projA.Key}); err != nil {
		t.Fatal(err)
	}
	dList, err := e.s.ListDesign(e.ctx, e.admin, DesignQuery{Project: projA.Key, Text: `foo "->"`})
	if err != nil {
		t.Fatal(err)
	}
	if len(dList) != 1 || dList[0].ID != dArrow.ID {
		t.Errorf(`3010.11: ListDesign(foo "->") = %+v, want only %d`, dList, dArrow.ID)
	}
	gTermA, gDefA := "foo -> bar", "Arrow mapping term"
	gTermB, gDefB := "foo plain", "Plain term"
	gArrow, err := e.s.CreateGlossary(e.ctx, e.admin, GlossaryInput{Term: &gTermA, Definition: &gDefA, Project: &projA.Key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.CreateGlossary(e.ctx, e.admin, GlossaryInput{Term: &gTermB, Definition: &gDefB, Project: &projA.Key}); err != nil {
		t.Fatal(err)
	}
	gList, err := e.s.ListGlossary(e.ctx, e.admin, GlossaryQuery{Project: projA.Key, Text: `foo "->"`})
	if err != nil {
		t.Fatal(err)
	}
	if len(gList) != 1 || gList[0].ID != gArrow.ID {
		t.Errorf(`3010.11: ListGlossary(foo "->") = %+v, want only %d`, gList, gArrow.ID)
	}

	// --- 3010.12 & 3010.22: WQL `type:bug AND "A/B test"` and `text:(a OR b) OR c` ---
	bugAB := e.issue(e.admin, IssueInput{Project: projA.Key, Type: "bug", Title: "Fix A/B test crash"})
	bugABStem := e.issue(e.admin, IssueInput{Project: projA.Key, Type: "bug", Title: "Fix A/B testing crash"})
	resWQLAnd, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: `type:bug AND "A/B test"`, Project: projA.Key})
	if err != nil {
		t.Fatalf("3010.12: Search(type:bug AND \"A/B test\"): %v", err)
	}
	if len(resWQLAnd.Issues) < 2 || resWQLAnd.Issues[0].Key != bugAB.Key || resWQLAnd.Issues[1].Key != bugABStem.Key {
		t.Errorf("3010.12: Search(type:bug AND \"A/B test\") = %+v, want %s before %s", resWQLAnd.Issues, bugAB.Key, bugABStem.Key)
	}

	alphaA := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "zebraAlpha task"})
	alphaB := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "zebraBeta task"})
	alphaC := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "zebraGamma task"})
	resTextGroup, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: `text:(zebraAlpha OR zebraBeta) OR zebraGamma`, Project: projA.Key})
	if err != nil {
		t.Fatalf("3010.22: Search(text:(zebraAlpha OR zebraBeta) OR zebraGamma): %v", err)
	}
	tgKeys := make([]string, 0, len(resTextGroup.Issues))
	for _, iss := range resTextGroup.Issues {
		tgKeys = append(tgKeys, iss.Key)
	}
	if !slices.Contains(tgKeys, alphaA.Key) || !slices.Contains(tgKeys, alphaB.Key) || !slices.Contains(tgKeys, alphaC.Key) {
		t.Errorf("3010.22: text:(a OR b) OR c = %v, want %s, %s, %s", tgKeys, alphaA.Key, alphaB.Key, alphaC.Key)
	}

	// --- 3010.13: In-project exact key does not flip explicitCrossProject for other results ---
	_ = e.issue(e.admin, IssueInput{Project: projB.Key, Title: "Mention " + a1.Key + " in Beta"})
	resInProjKey, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   a1.Key,
		Context: SuggestContext{Mode: "general", Project: projA.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resInProjKey.Items) == 0 || resInProjKey.Items[0].Key != a1.Key {
		t.Fatalf("3010.13: Suggest(%s) = %+v, want %s first", a1.Key, resInProjKey.Items, a1.Key)
	}
	for _, it := range resInProjKey.Items {
		if it.ProjectKey == projB.Key {
			t.Errorf("3010.13: in-project key %s leaked cross-project mention %s", a1.Key, it.Key)
		}
	}
}

// Relevance pagination regression (Audits #3034.1, #3049.1, #3053.1, #3056.1, #3063.1):
// scoring the full FTS match set in Go keeps every page (straddling 500, Limit=600,
// 50-row pages) identical with zero duplicates/skips and exact-over-fuzzy ranking
// for exact titles, whole-word titles, non-adjacent title words, and exact body matches.
func TestSearchPaginationAcrossRerankBoundary(t *testing.T) {
	e := newEnv(t)
	proj := e.project(e.admin, "BigPage", "kanban")

	// Seed 540 matching issues covering exact title, whole-word title, non-adjacent
	// title words, and weak-BM25 single/multi-word exact body matches in a single
	// SQLite write tx + FTS5 insert (instead of 540 serial CreateIssue dispatches, WP-2308).
	var statusID int64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT id FROM statuses WHERE project_id = ? ORDER BY position LIMIT 1`, proj.ID).Scan(&statusID); err != nil {
		t.Fatal(err)
	}
	tx, err := e.s.db.W.BeginTx(e.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	insIssue, err := tx.PrepareContext(e.ctx, `INSERT INTO issues(project_id, number, type, title, description, status_id, priority, reporter_id, rank, created_at, updated_at)
		VALUES (?, ?, 'task', ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer insIssue.Close()
	insFTS, err := tx.PrepareContext(e.ctx, `INSERT INTO issue_search(rowid, key, title, body) VALUES (?, ?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer insFTS.Close()
	now := e.s.nowMS()
	var exactTitleKey, exactBodyRunningKey, titleWordsLoginKey string
	var exactWordKeys []string
	for i := range 540 {
		title := "Run testing worker"
		desc := "Batch worker runs cache jobs. Repro: login timeout on save."
		switch i {
		case 520:
			title = "test"
		case 525, 526, 527:
			title = "Exact test runner"
		case 534:
			title = "Timeout on login screen"
			desc = "No phrase match in description."
		case 535:
			title = "Unrelated maintenance item"
			desc = "exact running " + strings.Repeat("filler words for weak bm25 density ", 25) + "and caching check"
		}
		num := i + 1
		key := fmt.Sprintf("%s-%d", proj.Key, num)
		res, err := insIssue.ExecContext(e.ctx, proj.ID, num, title, desc, statusID, 0, e.admin.ID(), float64(num), now, now)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		if _, err := insFTS.ExecContext(e.ctx, id, key, title, desc+" "); err != nil {
			t.Fatal(err)
		}
		if i == 520 {
			exactTitleKey = key
		}
		if i == 525 || i == 526 || i == 527 {
			exactWordKeys = append(exactWordKeys, key)
		}
		if i == 534 {
			titleWordsLoginKey = key
		}
		if i == 535 {
			exactBodyRunningKey = key
		}
	}
	if _, err := tx.ExecContext(e.ctx, `UPDATE projects SET next_number = 541 WHERE id = ?`, proj.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Single large page (Limit=600 > 500) must rank exact title #0, report Total=538
	// (3072.14), and rank all three whole-word "Exact test runner" issues at indices
	// 1..3 ahead of 534 substring "Run testing worker" rows (3063.1).
	big, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: "test", Project: proj.Key, Limit: 600, Offset: 0})
	if err != nil {
		t.Fatal(err)
	}
	if len(big.Issues) != 538 || big.Total != 538 {
		t.Fatalf("Limit=600 returned %d issues (Total=%d), want 538", len(big.Issues), big.Total)
	}
	if big.Issues[0].Key != exactTitleKey {
		t.Errorf("3034.1: Limit=600 ranked %s first, want exact title %s", big.Issues[0].Key, exactTitleKey)
	}
	topWordKeys := []string{big.Issues[1].Key, big.Issues[2].Key, big.Issues[3].Key}
	if !slices.Equal(topWordKeys, exactWordKeys) {
		t.Errorf("3063.1: exact-word title rows at indices 1..3 = %v, want %v", topWordKeys, exactWordKeys)
	}
	// 3056.1: Non-adjacent exact title words ("Timeout on login screen" for "login timeout")
	// must outrank 538 body-phrase ("Repro: login timeout on save") rows on both Limit=50 and Limit=600.
	loginPage, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: "login timeout", Project: proj.Key, Limit: 50, Offset: 0})
	if err != nil {
		t.Fatal(err)
	}
	if len(loginPage.Issues) == 0 || loginPage.Issues[0].Key != titleWordsLoginKey {
		t.Errorf("3056.1: Search(login timeout, Limit=50) ranked %+v first, want title-words %s", loginPage.Issues[:min(3, len(loginPage.Issues))], titleWordsLoginKey)
	}
	loginBig, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: "login timeout", Project: proj.Key, Limit: 600, Offset: 0})
	if err != nil {
		t.Fatal(err)
	}
	if len(loginBig.Issues) == 0 || loginBig.Issues[0].Key != titleWordsLoginKey {
		t.Errorf("3056.1: Search(login timeout, Limit=600) ranked %+v first, want title-words %s", loginBig.Issues[:min(3, len(loginBig.Issues))], titleWordsLoginKey)
	}
	// 3049.1 & 3053.1: Exact body matches (single-word "running" AND multi-word
	// separate-words "running caching") must beat 535 stemmed-only "Run"/"cache"
	// issues on both Limit=50 Offset=0 and Limit=600 Offset=0.
	for _, bodyQ := range []string{"running", "running caching"} {
		runPage, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: bodyQ, Project: proj.Key, Limit: 50, Offset: 0})
		if err != nil {
			t.Fatal(err)
		}
		if len(runPage.Issues) == 0 || runPage.Issues[0].Key != exactBodyRunningKey {
			t.Errorf("3053.1: Search(%q, Limit=50) ranked %+v first, want exact body match %s", bodyQ, runPage.Issues[:min(3, len(runPage.Issues))], exactBodyRunningKey)
		}
		runBig, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: bodyQ, Project: proj.Key, Limit: 600, Offset: 0})
		if err != nil {
			t.Fatal(err)
		}
		if len(runBig.Issues) == 0 || runBig.Issues[0].Key != exactBodyRunningKey {
			t.Errorf("3053.1: Search(%q, Limit=600) ranked %+v first, want exact body match %s", bodyQ, runBig.Issues[:min(3, len(runBig.Issues))], exactBodyRunningKey)
		}
	}
	bigKeys := make([]string, len(big.Issues))
	for i, iss := range big.Issues {
		bigKeys[i] = iss.Key
	}

	// Straddling page (Offset=480, Limit=50) must match bigKeys[480:530] verbatim.
	straddle, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: "test", Project: proj.Key, Limit: 50, Offset: 480})
	if err != nil {
		t.Fatal(err)
	}
	straddleKeys := make([]string, len(straddle.Issues))
	for i, iss := range straddle.Issues {
		straddleKeys[i] = iss.Key
	}
	if !slices.Equal(straddleKeys, bigKeys[480:530]) {
		t.Errorf("3034.1: straddling page [480:530] diverged from Limit=600 sequence")
	}

	// Full pagination in 50-row pages across all 540 items must have 0 duplicates and match bigKeys.
	var paged []string
	seen := map[string]bool{}
	for off := 0; off < 540; off += 50 {
		pg, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: "test", Project: proj.Key, Limit: 50, Offset: off})
		if err != nil {
			t.Fatal(err)
		}
		for _, iss := range pg.Issues {
			if seen[iss.Key] {
				t.Fatalf("3034.1: duplicate issue %s at offset %d", iss.Key, off)
			}
			seen[iss.Key] = true
			paged = append(paged, iss.Key)
		}
	}
	if !slices.Equal(paged, bigKeys) {
		t.Errorf("3034.1: 50-row pagination (len %d) diverged from Limit=600 (len %d)", len(paged), len(bigKeys))
	}
}

// Audit #3033 regressions:
//   - 3033.1: Link-mode issue suggestions exclude already-linked issues when source is a page/design/glossary.
//   - 3033.5: Reversed duplicates relation is excluded when RelationKind == "duplicated_by".
//   - 3033.6/3033.14: Personal pages are kept in soft scope and in-project knowledge isn't cut before boost.
//   - 3033.15: Two-hop demotion follows issue<->issue knowledge_links edges too.
//   - 3033.20/3033.22/3033.23/3033.26: Suggest options, positive controls, outsider GoalWork hidden key/title, GoalWork Match/Issue fields.
func TestAudit3033Fixes(t *testing.T) {
	e := newEnv(t)
	projA := e.project(e.admin, "Alpha", "kanban")
	projB := e.project(e.admin, "Beta", "kanban")

	// --- 3033.1: Page source excludes already-linked issues in Suggest(mode="link", kinds=["issue"]) ---
	issLinked := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Photon linked task"})
	issFree := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Photon unlinked task"})
	pTitle, pBody, pCat := "Photon architecture", "Overview of photon pipeline.", "reference"
	pg, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Project: Some(projA.Key), Title: &pTitle, Body: &pBody, Category: &pCat})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AddItemLink(e.ctx, e.admin, LinkInput{
		From: LinkEnd{Type: KPage, ID: pg.ID},
		To:   LinkEnd{Type: KIssue, Key: issLinked.Key},
		Rel:  "relates",
	}); err != nil {
		t.Fatal(err)
	}
	resPageLink, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "Photon",
		Kinds:   []string{KIssue},
		Context: SuggestContext{Mode: "link", Project: projA.Key, SourceType: KPage, SourceID: pg.ID, RelationKind: "relates"},
	})
	if err != nil {
		t.Fatal(err)
	}
	plKeys := make([]string, 0, len(resPageLink.Items))
	for _, it := range resPageLink.Items {
		plKeys = append(plKeys, it.Key)
	}
	if slices.Contains(plKeys, issLinked.Key) || !slices.Contains(plKeys, issFree.Key) {
		t.Errorf("3033.1: Suggest(link, page->issue) = %v, want %s and NOT already-linked %s", plKeys, issFree.Key, issLinked.Key)
	}

	// --- 3033.5: Reversed duplicates relation excluded when RelationKind="duplicated_by" ---
	dupA := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Duplicate check alpha"})
	dupB := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Duplicate check beta"})
	dupC := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Duplicate check gamma"})
	if err := e.s.AddRelation(e.ctx, e.admin, dupA.Key, "duplicates", dupB.Key); err != nil {
		t.Fatal(err)
	}
	resDupBy, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "Duplicate check",
		Context: SuggestContext{Mode: "relation", Project: projA.Key, SourceIssue: dupB.Key, RelationKind: "duplicated_by"},
	})
	if err != nil {
		t.Fatal(err)
	}
	dupKeys := make([]string, 0, len(resDupBy.Items))
	for _, it := range resDupBy.Items {
		dupKeys = append(dupKeys, it.Key)
	}
	if slices.Contains(dupKeys, dupA.Key) || !slices.Contains(dupKeys, dupC.Key) {
		t.Errorf("3033.5: duplicated_by suggestions = %v, want %s excluded and %s present", dupKeys, dupA.Key, dupC.Key)
	}

	// --- 3033.15: 2-hop demotion follows issue<->issue knowledge_links ---
	klSrc := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Quasar source"})
	klMid := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Quasar bridge"})
	klHop2 := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Quasar second hop"})
	klNovel := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Quasar novel"})
	if _, err := e.s.AddItemLink(e.ctx, e.admin, LinkInput{
		From: LinkEnd{Type: KIssue, Key: klSrc.Key},
		To:   LinkEnd{Type: KIssue, Key: klMid.Key},
		Rel:  "relates",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AddItemLink(e.ctx, e.admin, LinkInput{
		From: LinkEnd{Type: KIssue, Key: klMid.Key},
		To:   LinkEnd{Type: KIssue, Key: klHop2.Key},
		Rel:  "relates",
	}); err != nil {
		t.Fatal(err)
	}
	resKLHop, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "Quasar",
		Context: SuggestContext{Mode: "relation", Project: projA.Key, SourceIssue: klSrc.Key, RelationKind: "relates"},
	})
	if err != nil {
		t.Fatal(err)
	}
	novelIdx, hop2Idx := -1, -1
	hop2Prox := ""
	for i, it := range resKLHop.Items {
		if it.Key == klNovel.Key {
			novelIdx = i
		}
		if it.Key == klHop2.Key {
			hop2Idx = i
			hop2Prox = it.Proximity
		}
	}
	if novelIdx < 0 || hop2Idx < 0 || novelIdx > hop2Idx || hop2Prox != "indirect" {
		t.Errorf("3033.15: knowledge_links 2-hop demotion failed: novelIdx=%d hop2Idx=%d prox=%q items=%+v", novelIdx, hop2Idx, hop2Prox, resKLHop.Items)
	}

	// --- 3033.6 & 3033.14: Personal pages kept in soft scope; in-project design survives cross-project flood ---
	persTitle, persBody := "Nebula personal notes", "Personal page about nebula."
	persPage, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Title: &persTitle, Body: &persBody, Category: &pCat})
	if err != nil {
		t.Fatal(err)
	}
	inPageTitle, inPageBody := "Nebula alpha doc", "Alpha project page about nebula."
	if _, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Project: Some(projA.Key), Title: &inPageTitle, Body: &inPageBody, Category: &pCat}); err != nil {
		t.Fatal(err)
	}
	resPages, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "Nebula",
		Kinds:   []string{KPage},
		Context: SuggestContext{Mode: "link", Project: projA.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	foundPers := false
	for _, it := range resPages.Items {
		if it.ID == persPage.ID {
			foundPers = true
		}
	}
	if !foundPers {
		t.Errorf("3033.6: personal page %d dropped in soft project scope: %+v", persPage.ID, resPages.Items)
	}

	// --- 3033.20: ExcludeIDs, PreferMine (time mode), and IncludeClosed ---
	mineIss := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Zenith task assigned", Assignees: []string{e.admin.User.Username}})
	otherIss := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Zenith task unassigned"})
	resTime, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Context: SuggestContext{Mode: "time", Project: projA.Key, HardProject: true},
		Options: SuggestOptions{ExcludeIDs: []int64{otherIss.ID}, Limit: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resTime.Items) == 0 || resTime.Items[0].Key != mineIss.Key {
		t.Errorf("3033.20: time mode PreferMine expected %s first, got %+v", mineIss.Key, resTime.Items)
	}
	for _, it := range resTime.Items {
		if it.ID == otherIss.ID {
			t.Errorf("3033.20: ExcludeIDs failed to exclude %s", otherIss.Key)
		}
	}

	// --- 3033.22 & 3033.26: Outsider GoalWork hidden key/title + GoalWork Match/Issue fields ---
	goalA := e.goal(e.admin, projA.Key, "Alpha goal")
	secretBeta := e.issue(e.admin, IssueInput{Project: projB.Key, Title: "TopSecretBetaExactTitle"})
	// Positive control: admin DOES find secretBeta via exact key and exact title, with Issue & Match populated.
	gwAdmin, err := e.s.GoalWork(e.ctx, e.admin, goalA.ID, projA.Key, secretBeta.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(gwAdmin.Items) == 0 || gwAdmin.Items[0].Item.Key != secretBeta.Key || gwAdmin.Items[0].Issue == nil || gwAdmin.Items[0].Match != "exact_key" {
		t.Fatalf("3033.26/3072.17: GoalWork admin positive control missing Issue/Match=exact_key: %+v", gwAdmin.Items)
	}
	// Member of Alpha ONLY (not Beta) must NOT see secretBeta via exact key or exact title.
	alphaOnly := e.user("alphaonly", false)
	if err := e.s.SetMember(e.ctx, e.admin, projA.Key, "alphaonly", "viewer"); err != nil {
		t.Fatal(err)
	}
	for _, probeQ := range []string{secretBeta.Key, secretBeta.Title} {
		gwOut, err := e.s.GoalWork(e.ctx, alphaOnly, goalA.ID, projA.Key, probeQ)
		if err != nil {
			t.Fatal(err)
		}
		if len(gwOut.Items) != 0 {
			t.Errorf("3033.22: non-member probing GoalWork(%q) saw hidden Beta issue: %+v", probeQ, gwOut.Items)
		}
	}
}

// Audit #3073 regressions:
//   - 3073.2: suggestDesign scores full body text rather than marker-wrapped FTS snippets.
//   - 3073.3: AllowCrossProject=false / HardProject=true fails closed on missing/unresolvable project.
func TestAudit3073Fixes(t *testing.T) {
	e := newEnv(t)
	projA := e.project(e.admin, "Alpha", "kanban")

	// --- 3073.2: Exact phrase in design body scores higher than split/stemmed body ---
	dKind := "note"
	tExact, bExact := "Architecture memo", "We should run an A/B test on the pricing flow before launch."
	nExact, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &tExact, Body: &bExact, Kind: &dKind, Project: &projA.Key})
	if err != nil {
		t.Fatal(err)
	}
	tStem, bStem := "Architecture memo two", "We should run A/B testing on the pricing flow before launch."
	nStem, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &tStem, Body: &bStem, Kind: &dKind, Project: &projA.Key})
	if err != nil {
		t.Fatal(err)
	}
	resDesign, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   `A/B test`,
		Kinds:   []string{KDesign},
		Context: SuggestContext{Mode: "link", Project: projA.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resDesign.Items) < 2 || resDesign.Items[0].ID != nExact.ID || resDesign.Items[0].Score <= resDesign.Items[1].Score {
		t.Errorf("3073.2: exact body phrase design %d should outscore stemmed %d: %+v", nExact.ID, nStem.ID, resDesign.Items)
	}
	resQuoted, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   `"A/B test"`,
		Kinds:   []string{KDesign},
		Context: SuggestContext{Mode: "link", Project: projA.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resQuoted.Items) == 0 || resQuoted.Items[0].ID != nExact.ID || resQuoted.Items[0].Score <= 150 {
		t.Errorf("3073.2: quoted exact body phrase design %d should score >150 (got %+v)", nExact.ID, resQuoted.Items)
	}

	// --- 3073.3: AllowCrossProject=false fails closed when project is unresolvable or omitted ---
	e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Visible Alpha task"})
	allowFalse := false
	if _, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "Visible",
		Context: SuggestContext{Mode: "general", Project: "NOSUCH"},
		Options: SuggestOptions{AllowCrossProject: &allowFalse},
	}); err == nil {
		t.Errorf("3073.3: expected error for unresolvable project with AllowCrossProject=false")
	}
	resEmptyProj, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "Visible",
		Context: SuggestContext{Mode: "general"},
		Options: SuggestOptions{AllowCrossProject: &allowFalse},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resEmptyProj.Items) != 0 {
		t.Errorf("3073.3: AllowCrossProject=false with empty project returned %d items, want 0", len(resEmptyProj.Items))
	}

	// --- 3072.6: suggestPages scores full page body (exact body phrase beats stemmed body) ---
	pCat := "reference"
	pTitle1, pBody1 := "Runbook one", "Follow the A/B test checklist before shipping."
	pgExact, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Project: Some(projA.Key), Title: &pTitle1, Body: &pBody1, Category: &pCat})
	if err != nil {
		t.Fatal(err)
	}
	pTitle2, pBody2 := "Runbook two", "Follow the A/B testing checklist before shipping."
	pgStem, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Project: Some(projA.Key), Title: &pTitle2, Body: &pBody2, Category: &pCat})
	if err != nil {
		t.Fatal(err)
	}
	resPages, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "A/B test",
		Kinds:   []string{KPage},
		Context: SuggestContext{Mode: "link", Project: projA.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resPages.Items) < 2 || resPages.Items[0].ID != pgExact.ID || resPages.Items[0].Score <= resPages.Items[1].Score {
		t.Errorf("3072.6: exact body phrase page %d should outscore stemmed %d: %+v", pgExact.ID, pgStem.ID, resPages.Items)
	}

	// --- 3072.2: Search Near project doubles relevance score ---
	projB := e.project(e.admin, "Beta", "kanban")
	nearIss := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Quantum sync worker"})
	farIss := e.issue(e.admin, IssueInput{Project: projB.Key, Title: "Quantum sync worker", Description: "Quantum sync worker quantum sync worker"})
	resNear, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: "quantum sync", Near: projA.Key})
	if err != nil {
		t.Fatal(err)
	}
	if len(resNear.Issues) < 2 || resNear.Issues[0].Key != nearIss.Key || resNear.Issues[1].Key != farIss.Key {
		t.Errorf("3072.2: Search(Near=%s) = %+v, want %s before %s", projA.Key, resNear.Issues, nearIss.Key, farIss.Key)
	}

	// --- 3072.13: Exact-title-first ordering in ListDesign, ListGlossary, and ListPages ---
	dExactTitle, dExactBody := "canary", "Short note."
	dDenseTitle, dDenseBody := "canarying guide", "canarying canarying canarying canarying canarying"
	dEx, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &dExactTitle, Body: &dExactBody, Kind: &dKind, Project: &projA.Key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &dDenseTitle, Body: &dDenseBody, Kind: &dKind, Project: &projA.Key}); err != nil {
		t.Fatal(err)
	}
	dOrd, err := e.s.ListDesign(e.ctx, e.admin, DesignQuery{Project: projA.Key, Text: "canary"})
	if err != nil || len(dOrd) < 2 || dOrd[0].ID != dEx.ID {
		t.Errorf("3072.13: ListDesign exact title %d not first: %+v (err=%v)", dEx.ID, dOrd, err)
	}
	gExactTerm, gExactDef := "shard", "One partition."
	gDenseTerm, gDenseDef := "sharding guide", "sharding sharding sharding sharding sharding"
	gEx, err := e.s.CreateGlossary(e.ctx, e.admin, GlossaryInput{Term: &gExactTerm, Definition: &gExactDef, Project: &projA.Key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.CreateGlossary(e.ctx, e.admin, GlossaryInput{Term: &gDenseTerm, Definition: &gDenseDef, Project: &projA.Key}); err != nil {
		t.Fatal(err)
	}
	gOrd, err := e.s.ListGlossary(e.ctx, e.admin, GlossaryQuery{Project: projA.Key, Text: "shard"})
	if err != nil || len(gOrd) < 2 || gOrd[0].ID != gEx.ID {
		t.Errorf("3072.13: ListGlossary exact term %d not first: %+v (err=%v)", gEx.ID, gOrd, err)
	}
	pExTitle, pExBody := "deploy", "Short."
	pDnTitle, pDnBody := "deploying guide", "deploying deploying deploying deploying deploying"
	pEx, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Project: Some(projA.Key), Title: &pExTitle, Body: &pExBody, Category: &pCat})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Project: Some(projA.Key), Title: &pDnTitle, Body: &pDnBody, Category: &pCat}); err != nil {
		t.Fatal(err)
	}
	pOrd, err := e.s.ListPages(e.ctx, e.admin, PageQuery{Project: projA.Key, Text: "deploy"})
	if err != nil || len(pOrd) < 2 || pOrd[0].ID != pEx.ID {
		t.Errorf("3072.13: ListPages exact title %d not first: %+v (err=%v)", pEx.ID, pOrd, err)
	}

	// --- 3084.1: Suggest text search ranks exact-word title above 220+ stemmed matches ---
	bigSugProj := e.project(e.admin, "SugBig", "kanban")
	for range 220 {
		e.issue(e.admin, IssueInput{Project: bigSugProj.Key, Title: "Run testing check", Description: "testing"})
	}
	exactSug := e.issue(e.admin, IssueInput{
		Project:     bigSugProj.Key,
		Title:       "Run test plan",
		Description: strings.Repeat("unrelated long filler description words ", 30),
	})
	resSugBig, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   "test",
		Context: SuggestContext{Mode: "general", Project: bigSugProj.Key},
		Options: SuggestOptions{Limit: 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resSugBig.Items) == 0 || resSugBig.Items[0].Key != exactSug.Key {
		t.Errorf("3084.1: Suggest(test, limit=8) ranked %+v first, want exact-word %s", resSugBig.Items[:min(3, len(resSugBig.Items))], exactSug.Key)
	}
}

// c8397: A typed key that resolves to an issue in an inaccessible project
// (for example a moved-issue alias from a visible project into a private one)
// must not flip explicitCrossProject and leak existence via other projects'
// results being unsuppressed.
func TestSuggestHiddenMovedKeyDoesNotLeakCrossProject(t *testing.T) {
	e := newEnv(t)
	projA := e.project(e.admin, "VisAlpha", "kanban")
	projC := e.project(e.admin, "VisGamma", "kanban")
	secretProj := e.project(e.admin, "SecVault", "kanban")
	member := e.user("suggest-member", false)
	if err := e.s.SetMember(e.ctx, e.admin, projA.Key, "suggest-member", "editor"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetMember(e.ctx, e.admin, projC.Key, "suggest-member", "editor"); err != nil {
		t.Fatal(err)
	}

	moved := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Classified vault task"})
	movedAlias := moved.Key // e.g. VA-1 (same prefix as projA)
	movedNew, err := e.s.MoveToProject(e.ctx, e.admin, movedAlias, secretProj.Key)
	if err != nil {
		t.Fatal(err)
	}
	inA := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Follow up on " + movedAlias})
	inC := e.issue(e.admin, IssueInput{Project: projC.Key, Title: "Cross-project note about " + movedAlias})

	// Member cannot see secretProj, so typing movedAlias while scoped to projA
	// must NOT flip explicitCrossProject: inA stays returned, and inC must stay
	// suppressed just like an unknown key.
	resMember, err := e.s.Suggest(e.ctx, member, SuggestRequest{
		Query:   movedAlias,
		Context: SuggestContext{Mode: "general", Project: projA.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotKeys []string
	for _, it := range resMember.Items {
		gotKeys = append(gotKeys, it.Key)
	}
	if !slices.Contains(gotKeys, inA.Key) {
		t.Errorf("c8397: member Suggest(%s) = %v, want in-project %s", movedAlias, gotKeys, inA.Key)
	}
	if slices.Contains(gotKeys, movedNew.Key) {
		t.Errorf("c8397: member Suggest(%s) leaked hidden issue %s", movedAlias, movedNew.Key)
	}
	if slices.Contains(gotKeys, inC.Key) {
		t.Errorf("c8397: member Suggest(%s) leaked hidden moved alias by unsuppressing cross-project %s (got %v)", movedAlias, inC.Key, gotKeys)
	}

	// Admin CAN see secretProj, so the moved-alias exact-key escape hatch still
	// surfaces movedNew first.
	resAdmin, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   movedAlias,
		Context: SuggestContext{Mode: "general", Project: projA.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resAdmin.Items) == 0 || resAdmin.Items[0].Key != movedNew.Key {
		t.Errorf("c8397: admin Suggest(%s) = %+v, want visible moved target %s first", movedAlias, resAdmin.Items, movedNew.Key)
	}
}

// 16-knowledge.mjs regression: design/page/glossary items with external PR/URL
// knowledge_links have dst_id IS NULL; existingKnowledgeTargets must ignore
// NULL ids instead of failing sql.Scan with HTTP 500.
func TestSuggestLinkModeIgnoresNullTargetKnowledgeLinks(t *testing.T) {
	e := newEnv(t)
	proj := e.project(e.admin, "KnowNull", "kanban")
	dKind := "feature"
	t1, t2 := "Lease architecture", "Retry architecture"
	n1, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &t1, Kind: &dKind, Project: &proj.Key})
	if err != nil {
		t.Fatal(err)
	}
	n2, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &t2, Kind: &dKind, Project: &proj.Key})
	if err != nil {
		t.Fatal(err)
	}
	iss := e.issue(e.admin, IssueInput{Project: proj.Key, Title: "Implement lease renewal"})
	if _, err := e.s.AddItemLink(e.ctx, e.admin, LinkInput{
		From: LinkEnd{Type: KDesign, ID: n1.ID},
		To:   LinkEnd{Type: KURL, Ref: "https://example.com/org/repo/pull/42"},
		Rel:  "relates",
	}); err != nil {
		t.Fatal(err)
	}
	res, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Kinds: []string{KIssue, KDesign, KGlossary, KPage},
		Context: SuggestContext{
			Mode:         "link",
			Project:      proj.Key,
			SourceType:   KDesign,
			SourceID:     n1.ID,
			RelationKind: "relates",
		},
		Options: SuggestOptions{Limit: 22},
	})
	if err != nil {
		t.Fatalf("Suggest with external PR link (dst_id IS NULL) failed: %v", err)
	}
	var sawIss, sawN2 bool
	for _, it := range res.Items {
		if it.Kind == KDesign && it.ID == n1.ID {
			t.Errorf("source design note %d should be excluded", n1.ID)
		}
		if it.Kind == KIssue && it.ID == iss.ID {
			sawIss = true
		}
		if it.Kind == KDesign && it.ID == n2.ID {
			sawN2 = true
		}
	}
	if !sawIss || !sawN2 {
		t.Errorf("expected unlinked issue (%v) and design note (%v) in %+v", sawIss, sawN2, res.Items)
	}
}

// c8400: Matched for non-issue kinds (design, glossary, page) must report the
// pre-limit match count rather than the post-truncation len(items).
func TestSuggestNonIssueMatchedCountsPreLimit(t *testing.T) {
	e := newEnv(t)
	proj := e.project(e.admin, "MatchCnt", "kanban")
	dKind, pCat := "note", "reference"
	for i := range 8 {
		title := fmt.Sprintf("Beacon design %d", i)
		if _, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &title, Kind: &dKind, Project: &proj.Key}); err != nil {
			t.Fatal(err)
		}
		term := fmt.Sprintf("BeaconTerm%d", i)
		def := "Beacon glossary definition."
		if _, err := e.s.CreateGlossary(e.ctx, e.admin, GlossaryInput{Term: &term, Definition: &def, Project: &proj.Key}); err != nil {
			t.Fatal(err)
		}
		pTitle := fmt.Sprintf("Beacon page %d", i)
		pBody := "Beacon reference page."
		if _, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Project: Some(proj.Key), Title: &pTitle, Body: &pBody, Category: &pCat}); err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []string{KDesign, KGlossary, KPage} {
		res, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
			Query:   "Beacon",
			Kinds:   []string{kind},
			Context: SuggestContext{Mode: "general", Project: proj.Key},
			Options: SuggestOptions{Limit: 2},
		})
		if err != nil {
			t.Fatalf("Suggest(%s): %v", kind, err)
		}
		if len(res.Items) != 2 {
			t.Errorf("c8400: Suggest(%s, limit=2) len(Items)=%d, want 2", kind, len(res.Items))
		}
		if res.Matched != 8 {
			t.Errorf("c8400: Suggest(%s, limit=2) Matched=%d, want 8 (pre-limit)", kind, res.Matched)
		}
	}
}

// c8527: Punctuation-only literals (LiteralRequired) inside boolean OR/NOT or
// text: expressions must match comment bodies just like top-level queries do.
func TestSearchBooleanLiteralRequiredMatchesComments(t *testing.T) {
	e := newEnv(t)
	proj := e.project(e.admin, "LitCom", "kanban")

	bug := e.issue(e.admin, IssueInput{Project: proj.Key, Type: "bug", Title: "Crash on save"})
	withComment := e.issue(e.admin, IssueInput{Project: proj.Key, Type: "task", Title: "Redirect flow", Description: "Plain description"})
	plain := e.issue(e.admin, IssueInput{Project: proj.Key, Type: "task", Title: "Unrelated cleanup", Description: "No arrow anywhere"})
	if _, err := e.s.AddComment(e.ctx, e.admin, withComment.Key, "Map state A -> B here"); err != nil {
		t.Fatal(err)
	}

	keys := func(q string) []string {
		t.Helper()
		res, err := e.s.Search(e.ctx, e.admin, SearchParams{Query: q, Project: proj.Key, Limit: 50})
		if err != nil {
			t.Fatalf("Search(%q): %v", q, err)
		}
		out := make([]string, 0, len(res.Issues))
		for _, iss := range res.Issues {
			out = append(out, iss.Key)
		}
		return out
	}

	// Top-level literal matches comment-only issue.
	if got := keys(`"->"`); !slices.Contains(got, withComment.Key) || slices.Contains(got, plain.Key) {
		t.Errorf(`c8527: top-level "->" = %v, want %s only`, got, withComment.Key)
	}
	// Boolean OR matches both the bug and the comment-only task.
	if got := keys(`type:bug OR "->"`); !slices.Contains(got, bug.Key) || !slices.Contains(got, withComment.Key) || slices.Contains(got, plain.Key) {
		t.Errorf(`c8527: type:bug OR "->" = %v, want %s and %s (not %s)`, got, bug.Key, withComment.Key, plain.Key)
	}
	// Boolean NOT excludes the comment-only task while keeping plain tasks.
	if got := keys(`type:task AND NOT "->"`); slices.Contains(got, withComment.Key) || !slices.Contains(got, plain.Key) {
		t.Errorf(`c8527: type:task AND NOT "->" = %v, want %s without %s`, got, plain.Key, withComment.Key)
	}
	// Pure-text OR with punctuation literal matches comment-only issue too.
	if got := keys(`crash OR "->"`); !slices.Contains(got, bug.Key) || !slices.Contains(got, withComment.Key) || slices.Contains(got, plain.Key) {
		t.Errorf(`c8527: crash OR "->" = %v, want %s and %s (not %s)`, got, bug.Key, withComment.Key, plain.Key)
	}
	// Explicit text: filter with quoted literal matches comment-only issue too.
	if got := keys(`text:("->")`); !slices.Contains(got, withComment.Key) || slices.Contains(got, plain.Key) {
		t.Errorf(`c8527: text:("->") = %v, want %s only`, got, withComment.Key)
	}
}

// c8577: When Suggest receives a query with WQL filters (e.g. "type:bug A/B test"),
// non-issue kinds (design, glossary, page) must use the same WQL-stripped text
// as the issue path rather than searching for "type:bug" as literal words.
func TestSuggestWQLStripsFilterForNonIssueKinds(t *testing.T) {
	e := newEnv(t)
	proj := e.project(e.admin, "WqlSug", "kanban")

	bug := e.issue(e.admin, IssueInput{Project: proj.Key, Type: "bug", Title: "A/B test crash"})
	dKind, dTitle := "feature", "A/B test architecture"
	dn, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &dTitle, Kind: &dKind, Project: &proj.Key})
	if err != nil {
		t.Fatal(err)
	}
	gTerm, gDef := "A/B test", "Controlled experiment comparing two variants."
	gl, err := e.s.CreateGlossary(e.ctx, e.admin, GlossaryInput{Term: &gTerm, Definition: &gDef, Project: &proj.Key})
	if err != nil {
		t.Fatal(err)
	}
	pCat, pTitle, pBody := "reference", "A/B test playbook", "How we run experiments."
	pg, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Project: Some(proj.Key), Title: &pTitle, Body: &pBody, Category: &pCat})
	if err != nil {
		t.Fatal(err)
	}

	res, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   `type:bug "A/B test"`,
		Kinds:   []string{KIssue, KDesign, KGlossary, KPage},
		Context: SuggestContext{Mode: "link", Project: proj.Key},
		Options: SuggestOptions{Limit: 20},
	})
	if err != nil {
		t.Fatalf("Suggest(type:bug \"A/B test\"): %v", err)
	}
	seen := map[string]bool{}
	for _, it := range res.Items {
		seen[fmt.Sprintf("%s:%d", it.Kind, it.ID)] = true
	}
	for _, want := range []string{
		fmt.Sprintf("%s:%d", KIssue, bug.ID),
		fmt.Sprintf("%s:%d", KDesign, dn.ID),
		fmt.Sprintf("%s:%d", KGlossary, gl.ID),
		fmt.Sprintf("%s:%d", KPage, pg.ID),
	} {
		if !seen[want] {
			t.Errorf("c8577: Suggest(type:bug \"A/B test\") missed %s (got %+v)", want, res.Items)
		}
	}

	// Pure WQL filter with no free text should not dump unrelated non-issue items.
	pure, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Query:   `type:bug`,
		Kinds:   []string{KIssue, KDesign, KGlossary, KPage},
		Context: SuggestContext{Mode: "link", Project: proj.Key},
		Options: SuggestOptions{Limit: 20},
	})
	if err != nil {
		t.Fatalf("Suggest(type:bug): %v", err)
	}
	for _, it := range pure.Items {
		if it.Kind != KIssue {
			t.Errorf("c8577: pure WQL filter Suggest(type:bug) unexpectedly returned non-issue %+v", it)
		}
	}
}

// c8578: In mention mode across multiple projects, SearchAll must pass the
// user's typed code words (not the ftsRaw-prefixed FTS expression) to
// rankMerged so title matches in a later project outrank body-only mentions in
// an earlier project.
func TestSearchAllMultiProjectMentionRanksByTypedCode(t *testing.T) {
	e := newEnv(t)
	projA := e.project(e.admin, "MentA", "kanban")
	projB := e.project(e.admin, "MentB", "kanban")

	target := e.issue(e.admin, IssueInput{Project: projA.Key, Title: "Target issue for mentions"})
	code := target.Key

	pCat, dKind := "reference", "note"
	bodyOnly := "Background context referencing " + code + " in passing."

	// First project (projA): body-only mentions with "fts" in the title, which
	// previously got boosted when rankMerged parsed the ftsRaw sentinel ("\x00fts:").
	pATitle := "General fts runbook"
	if _, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Project: Some(projA.Key), Title: &pATitle, Body: &bodyOnly, Category: &pCat}); err != nil {
		t.Fatal(err)
	}
	dATitle := "General fts design note"
	if _, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Project: &projA.Key, Title: &dATitle, Body: &bodyOnly, Kind: &dKind}); err != nil {
		t.Fatal(err)
	}
	gATerm := "Unrelated fts glossary entry"
	if _, err := e.s.CreateGlossary(e.ctx, e.admin, GlossaryInput{Project: &projA.Key, Term: &gATerm, Definition: &bodyOnly}); err != nil {
		t.Fatal(err)
	}

	// Second project (projB): exact title/term matches for the searched code.
	pBTitle, pBBody := code, "Dedicated rollout page."
	pageB, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Project: Some(projB.Key), Title: &pBTitle, Body: &pBBody, Category: &pCat})
	if err != nil {
		t.Fatal(err)
	}
	dBTitle, dBBody := code, "Dedicated design doc."
	designB, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Project: &projB.Key, Title: &dBTitle, Body: &dBBody, Kind: &dKind})
	if err != nil {
		t.Fatal(err)
	}
	gBTerm, gBDef := code, "Dedicated glossary term."
	glossB, err := e.s.CreateGlossary(e.ctx, e.admin, GlossaryInput{Project: &projB.Key, Term: &gBTerm, Definition: &gBDef})
	if err != nil {
		t.Fatal(err)
	}

	res, err := e.s.SearchAll(e.ctx, e.admin, AllQuery{
		Text:     code,
		Kinds:    []string{KPage, KDesign, KGlossary},
		Projects: []string{projA.Key, projB.Key},
		Limit:    10,
	})
	if err != nil {
		t.Fatalf("SearchAll(%q): %v", code, err)
	}
	wantFirst := map[string]int64{
		KPage:     pageB.ID,
		KDesign:   designB.ID,
		KGlossary: glossB.ID,
	}
	for _, g := range res.Groups {
		wantID, ok := wantFirst[g.Kind]
		if !ok {
			continue
		}
		if len(g.Hits) < 2 || g.Hits[0].ID != wantID {
			t.Errorf("c8578: SearchAll(%q) group %s ranked %+v first, want exact-title %s item id=%d first",
				code, g.Kind, g.Hits, projB.Key, wantID)
		}
	}
}
