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
}
