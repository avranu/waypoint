package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPRFilterConditions(t *testing.T) {
	n := func(v int) *int { return &v }
	base := func() *PullRequest {
		return &PullRequest{State: "open", Author: "sam", Repo: "me/app", BaseRef: "main", HeadRef: "fix", Labels: []string{"Backend", "ready"},
			Additions: n(30), Deletions: n(10), files: []string{"app/login.go", "docs/login.md"}, filesKnown: true}
	}
	for _, c := range []struct {
		name string
		f    PRFilter
		pr   func(*PullRequest)
		want string
	}{
		{"named author", PRFilter{Authors: []string{"SAM"}}, nil, ""},
		{"other author", PRFilter{Authors: []string{"ann", "bo*"}}, nil, "by sam"},
		{"author glob", PRFilter{Authors: []string{"renovate*"}}, func(p *PullRequest) { p.Author = "renovate-bot" }, ""},
		{"github app", PRFilter{Authors: []string{"*[bot]"}}, func(p *PullRequest) { p.Author = "dependabot[bot]" }, ""},
		{"brackets are literal", PRFilter{Authors: []string{"*[bot]"}}, func(p *PullRequest) { p.Author = "robot" }, "by robot"},
		{"bots stay out by default", PRFilter{}, func(p *PullRequest) { p.Author = "dependabot[bot]" }, "opened by a bot"},
		{"skip author", PRFilter{SkipAuthors: []string{"sam"}}, nil, "by sam"},
		{"all labels", PRFilter{Labels: []string{"backend", "READY"}}, nil, ""},
		{"a label missing", PRFilter{Labels: []string{"backend", "security"}}, nil, "not labelled security"},
		{"skip label", PRFilter{SkipLabels: []string{"ready"}}, nil, "labelled ready"},
		{"touches a path", PRFilter{Paths: []string{"app/**"}}, nil, ""},
		{"touches none", PRFilter{Paths: []string{"web/**"}}, nil, "touches none of web/**"},
		{"files unknown", PRFilter{Paths: []string{"app/**"}}, func(p *PullRequest) { p.filesKnown = false }, "its files couldn't be read"},
		{"not only docs", PRFilter{SkipPaths: []string{"docs/**"}}, nil, ""},
		{"docs only", PRFilter{SkipPaths: []string{"docs/**", "**/*.md"}}, func(p *PullRequest) { p.files = []string{"docs/a.md", "README.md"} }, "only touches"},
		{"skip paths, files unknown", PRFilter{SkipPaths: []string{"docs/**"}}, func(p *PullRequest) { p.filesKnown = false }, ""},
		{"small enough", PRFilter{MaxChangedLines: 40}, nil, ""},
		{"too big", PRFilter{MaxChangedLines: 39}, nil, "40 changed lines"},
		{"big enough", PRFilter{MinChangedLines: 40}, nil, ""},
		{"too small", PRFilter{MinChangedLines: 41}, nil, "only 40 changed lines"},
		{"size unknown", PRFilter{MaxChangedLines: 100}, func(p *PullRequest) { p.Additions = nil }, "its size is unknown"},
		{"diff too large", PRFilter{MaxChangedLines: 100}, func(p *PullRequest) { p.Additions, p.tooLarge = nil, true }, "too large"},
		{"size unknown, only a minimum", PRFilter{MinChangedLines: 10}, func(p *PullRequest) { p.Additions = nil }, ""},
		{"repo", PRFilter{Repos: []string{"Me/App"}}, nil, ""},
		{"repo glob", PRFilter{Repos: []string{"me/*"}}, nil, ""},
		{"other repo", PRFilter{Repos: []string{"me/web"}}, nil, "in me/app"},
	} {
		pr := base()
		if c.pr != nil {
			c.pr(pr)
		}
		got := c.f.skip(pr, EvPRUpdated)
		if (c.want == "") != (got == "") || !strings.HasPrefix(got, c.want) {
			t.Errorf("%s: skip = %q, want %q", c.name, got, c.want)
		}
	}

	pr := base()
	pr.filesKnown = false
	if !(&PRFilter{Paths: []string{"a"}}).needsFiles(pr) || !(&PRFilter{SkipPaths: []string{"a"}}).needsFiles(pr) || (&PRFilter{MaxChangedLines: 5}).needsFiles(pr) {
		t.Error("needsFiles with the size known")
	}
	pr.Deletions = nil
	if !(&PRFilter{MaxChangedLines: 5}).needsFiles(pr) || (&PRFilter{Labels: []string{"x"}}).needsFiles(pr) || (*PRFilter)(nil).needsFiles(pr) {
		t.Error("needsFiles with the size unknown")
	}

	for _, bad := range []PRFilter{
		{Paths: []string{"a[]"}}, {Repos: []string{"x[]"}}, {MinChangedLines: -1}, {MinChangedLines: 50, MaxChangedLines: 10},
		{Authors: []string{" "}}, {Labels: make([]string, 51)},
	} {
		if err := bad.validate(); err == nil {
			t.Errorf("validate(%+v) passed", bad)
		}
	}
	ok := PRFilter{Authors: []string{"*[bot]"}, Paths: []string{"web/**"}, SkipPaths: []string{"docs/**"}, MinChangedLines: 1, MaxChangedLines: 500, Repos: []string{"me/*"}}
	if err := ok.validate(); err != nil {
		t.Error(err)
	}
}

func TestDiffFiles(t *testing.T) {
	pf := diffFiles(sampleDiff)
	if !slices.Equal(pf.Paths, []string{"app/login.go", "go.sum", "deploy/secret.yaml", "old.txt"}) {
		t.Errorf("paths = %q", pf.Paths)
	}
	if pf.Additions != 4 || pf.Deletions != 4 {
		t.Errorf("additions %d, deletions %d", pf.Additions, pf.Deletions)
	}
}

// prHook sends a GitHub pull_request webhook, with labels and the rest of
// the payload as given, after setting what the forge answers.
func (pe *prEnv) prHook(action string, pr ForgePR, diff string, extra map[string]any) {
	pe.t.Helper()
	pe.fg.setPR(pe.f, "me/app", pr, diff)
	labels := []map[string]string{}
	for _, l := range pr.Labels {
		labels = append(labels, map[string]string{"name": l})
	}
	state := "open"
	if pr.State == "closed" || pr.State == "merged" {
		state = "closed"
	}
	payload := map[string]any{
		"action": action,
		"pull_request": map[string]any{
			"number": pr.Number, "title": pr.Title, "html_url": fmt.Sprintf("https://git.example.com/me/app/pulls/%d", pr.Number),
			"state": state, "draft": pr.State == "draft", "labels": labels, "additions": pr.Additions, "deletions": pr.Deletions,
			"user": map[string]string{"login": pr.Author}, "head": map[string]string{"ref": pr.HeadRef, "sha": pr.HeadSHA}, "base": map[string]string{"ref": "main"},
		},
		"repository": map[string]any{"full_name": "me/app"},
	}
	for k, v := range extra {
		payload[k] = v
	}
	if err := pe.hook(pe.f, "pull_request", payload); err != nil {
		pe.t.Fatal(err)
	}
	pe.s.Wait()
}

// onlyRule turns the project's default automations off and adds rule.
func (pe *prEnv) onlyRule(name string, rule Rule) *Automation {
	pe.t.Helper()
	all, err := pe.s.ListAutomations(pe.ctx, pe.admin, pe.p.Key)
	if err != nil {
		pe.t.Fatal(err)
	}
	off := false
	for _, a := range all {
		if _, err := pe.s.UpdateAutomation(pe.ctx, pe.admin, a.ID, AutomationInput{Enabled: &off}); err != nil {
			pe.t.Fatal(err)
		}
	}
	return pe.addAuto(pe.p, name, rule)
}

// settle carries out durable runs and bot runs until nothing is left.
func (pe *prEnv) settle() []*BotRun {
	pe.t.Helper()
	var done []*BotRun
	for range 4 {
		pe.s.Wait()
		pe.s.DrainAutomationRuns(pe.ctx)
		pe.s.Wait()
		done = append(done, pe.drain()...)
	}
	pe.s.Wait()
	return done
}

// posted is what the bots commented on the forge.
func (pe *prEnv) posted() []string {
	pe.fg.memForge.mu.Lock()
	defer pe.fg.memForge.mu.Unlock()
	return slices.Clone(pe.fg.posted)
}

const docsDiff = `diff --git a/docs/guide.md b/docs/guide.md
--- a/docs/guide.md
+++ b/docs/guide.md
@@ -1,2 +1,2 @@
 # Guide
-old
+new
`

func TestPRFilterReadsTheFiles(t *testing.T) {
	pe := newPREnv(t, "github")
	pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
	pe.onlyRule("Code only", Rule{Trigger: Trigger{Event: "pr_updated"}, PR: &PRFilter{Paths: []string{"app/**", "web/**"}, SkipPaths: []string{"docs/**"}, MaxChangedLines: 100},
		Actions: []Action{{Type: "review"}}})

	pe.prHook("opened", ForgePR{Number: 3, Title: "Docs", Author: "sam", HeadRef: "docs", HeadSHA: "d0c5d0c5", State: "open"}, docsDiff, nil)
	if done := pe.settle(); len(done) != 0 {
		t.Fatalf("a docs-only change was reviewed: %+v", done)
	}
	var files, sha string
	if err := pe.s.db.R.QueryRow(`SELECT files, files_sha FROM pull_requests WHERE number = 3`).Scan(&files, &sha); err != nil || sha != "d0c5d0c5" || !strings.Contains(files, "docs/guide.md") {
		t.Fatalf("kept files = %q at %q (%v)", files, sha, err)
	}

	pe.prHook("opened", ForgePR{Number: 4, Title: "Login", Author: "sam", HeadRef: "fix", HeadSHA: "c0dec0de", State: "open"}, sampleDiff, nil)
	if done := pe.settle(); len(done) != 1 || done[0].Status != "done" {
		t.Fatalf("code change: %+v", done)
	}
	big := ForgePR{Number: 6, Title: "Huge", Author: "sam", HeadRef: "big", HeadSHA: "b16b16b1", State: "open", Additions: ptr(400), Deletions: ptr(20)}
	pe.prHook("opened", big, sampleDiff, nil)
	if done := pe.settle(); len(done) != 0 {
		t.Fatalf("a 420-line change was reviewed: %+v", done)
	}
}

func TestReviewMinSeverityAndSkipFiles(t *testing.T) {
	pe := newPREnv(t, "github")
	two := `{"findings":[{"file":"app/login.go","line":11,"severity":"high","claim":"The nil check is inverted.","suggestion":""},
		{"file":"app/login.go","line":12,"severity":"low","claim":"Name the error better.","suggestion":""}]}`
	pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = two
	pe.onlyRule("Serious only", Rule{Trigger: Trigger{Event: "pr_updated"}, Actions: []Action{{Type: "review", Extra: map[string]any{"min_severity": "P1"}}}})
	pe.prHook("opened", ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix", HeadSHA: "1111111aaaa", State: "open"}, sampleDiff, nil)
	done := pe.settle()
	if len(done) != 1 || done[0].Status != "done" || len(done[0].Findings) != 1 || done[0].Findings[0].Severity != "high" ||
		!strings.Contains(done[0].Summary, "1 below P1 not posted") {
		t.Fatalf("min severity: %+v", done)
	}
	if r := pe.fg.reviewsOn(pe.f, "me/app", 5); len(r) != 1 || !strings.Contains(r[0], "1 finding below P1 not posted") {
		t.Errorf("review body: %q", r)
	}

	pe.onlyRule("Not app", Rule{Trigger: Trigger{Event: "pr_updated"}, Actions: []Action{{Type: "review", Extra: map[string]any{"skip_files": []any{"app/**", "deploy/**", "old.txt"}}}}})
	pe.prHook("synchronize", ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix", HeadSHA: "2222222bbbb", State: "open"}, diffPlus("old.txt"), nil)
	done = pe.settle()
	if len(done) != 1 || done[0].Status != "skipped" || !strings.Contains(done[0].Summary, "nothing reviewable") {
		t.Fatalf("skip files: %+v", done)
	}

	for _, x := range []map[string]any{{"min_severity": "P7"}, {"skip_files": []any{"a[]"}}} {
		r := Rule{Trigger: Trigger{Event: "pr_updated"}, Actions: []Action{{Type: "review", Extra: x}}}
		if err := r.validate(); err == nil {
			t.Errorf("saved review %v", x)
		}
	}
}

func TestReviewOutputsForOnlyIf(t *testing.T) {
	pe := newPREnv(t, "github")
	model := "opencode/muse-spark-1.3-contributor-free"
	preset := func(id string) string {
		for _, p := range BuildCatalog(false).Presets {
			if p.ID == id {
				return strings.ReplaceAll(p.Template, "{step}", "review")
			}
		}
		t.Fatalf("no preset %s", id)
		return ""
	}
	rule := Rule{Trigger: Trigger{Event: "pr_updated"}, Actions: []Action{
		{Type: "review", ID: "review"},
		{Type: "pr_comment", OnlyIf: preset("review_p1"), Message: "Serious: {{.Steps.review.Worst}}, {{.Steps.review.Findings}} found, {{.Steps.review.Posted}} posted"},
		{Type: "pr_comment", OnlyIf: preset("review_none"), Message: "Clean"},
	}}
	if !rule.isDurable() {
		t.Fatal("a review that steps follow should make the run durable")
	}
	if (&Rule{Actions: []Action{{Type: "notify"}, {Type: "review"}}}).isDurable() {
		t.Error("a last review step waits for nothing")
	}
	a := pe.onlyRule("Tell me", rule)

	pe.llm.answers[model] = oneFinding
	pe.prHook("opened", ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix", HeadSHA: "1111111aaaa", State: "open"}, sampleDiff, nil)
	if done := pe.settle(); len(done) != 1 || done[0].Status != "done" {
		t.Fatalf("review: %+v", done)
	}
	runs := pe.env.runs(a)
	if len(runs) != 1 {
		t.Fatalf("runs = %d", len(runs))
	}
	r := pe.run(runs[0].ID)
	st := stepByID(r, "review")
	if r.Status != RunSucceeded || st == nil || st.Outputs["Findings"] != 1.0 || st.Outputs["P1"] != 1.0 || st.Outputs["Worst"] != "P1" || st.Outputs["Reviewed"] != true {
		t.Fatalf("run %s %q, review outputs %+v", r.Status, r.Error, st)
	}
	if got := pe.posted(); len(got) != 1 || !strings.HasSuffix(got[0], "Serious: P1, 1 found, 1 posted") {
		t.Fatalf("comments = %q", got)
	}

	pe.llm.answers[model] = `{"findings":[]}`
	pe.prHook("synchronize", ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix", HeadSHA: "2222222bbbb", State: "open"}, diffPlus("two.txt"), nil)
	pe.settle()
	if got := pe.posted(); len(got) != 2 || !strings.HasSuffix(got[1], "|Clean") {
		t.Fatalf("comments = %q", got)
	}

	pe.llm.answers[model] = `{"findings":[{"file":"app/login.go","line":12,"severity":"low","claim":"Name the error better.","suggestion":""}]}`
	pe.prHook("synchronize", ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix", HeadSHA: "3333333cccc", State: "open"}, sampleDiff, nil)
	pe.settle()
	if got := pe.posted(); len(got) != 2 {
		t.Fatalf("a P3 commented: %q", got)
	}
	if rs := pe.env.runs(a); len(rs) != 3 || pe.run(rs[0].ID).Status != RunSucceeded {
		t.Fatalf("runs: %d, latest %+v", len(rs), rs[0])
	}
}

// TokenLogin answers as the forge's bot account, or for the forge's own
// token as ownLogin when that's set.
func (p *prForge) TokenLogin(ctx context.Context, f *Forge) (string, error) {
	if p.ownLogin != "" && (f.botToken == "" || f.token != f.botToken) {
		return p.ownLogin, nil
	}
	return "waypoint-bot", nil
}

func TestPRLabeledAndReviewRequested(t *testing.T) {
	pe := newPREnv(t, "github")
	comment := func(msg string) []Action { return []Action{{Type: "pr_comment", Message: msg}} }
	pe.onlyRule("Labelled", Rule{Trigger: Trigger{Event: "pr_labeled", Extra: map[string]any{"label": "Needs-Review"}}, Actions: comment("labelled {{.Trigger.Data.label}}")})
	pe.addAuto(pe.p, "Any label", Rule{Trigger: Trigger{Event: "pr_labeled"}, PR: &PRFilter{Labels: []string{"backend"}}, Actions: comment("any {{.Trigger.Data.label}}")})
	pe.addAuto(pe.p, "Bot asked", Rule{Trigger: Trigger{Event: "review_requested"}, Actions: comment("bot asked")})
	pe.addAuto(pe.p, "Ann asked", Rule{Trigger: Trigger{Event: "review_requested", Extra: map[string]any{"who": "user", "reviewer": "ANN"}}, Actions: comment("ann asked")})
	pe.addAuto(pe.p, "Anyone asked", Rule{Trigger: Trigger{Event: "review_requested", Extra: map[string]any{"who": "any"}}, Actions: comment("{{.Trigger.Data.reviewer}} asked")})

	pr := ForgePR{Number: 7, Title: "API", Author: "sam", HeadRef: "api", HeadSHA: "a1a1a1a1", State: "open", Labels: []string{"backend"}}
	pe.prHook("opened", pr, sampleDiff, nil)
	pr.Labels = []string{"backend", "needs-review"}
	pe.prHook("labeled", pr, sampleDiff, map[string]any{"label": map[string]string{"name": "needs-review"}})
	pe.prHook("labeled", pr, sampleDiff, nil)
	pe.prHook("review_requested", pr, sampleDiff, map[string]any{"requested_reviewer": map[string]string{"login": "waypoint-bot"}})
	pe.prHook("review_requested", pr, sampleDiff, map[string]any{"requested_reviewer": map[string]string{"login": "ann"}})
	var got []string
	for _, p := range pe.posted() {
		got = append(got, p[strings.LastIndex(p, "|")+1:])
	}
	want := []string{"any backend", "labelled needs-review", "any needs-review", "bot asked", "waypoint-bot asked", "ann asked", "ann asked"}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("comments = %q\nwant %q", got, want)
	}
}

func TestReviewRequestedHooks(t *testing.T) {
	ev, err := parseGitHubHook("pull_request", []byte(`{"action":"review_requested","requested_reviewer":{"username":"bot"},
		"pull_request":{"number":3,"head":{"ref":"x","sha":"abc"},"base":{"ref":"main"},"user":{"login":"sam"}},"repository":{"full_name":"me/app"}}`))
	if err != nil || ev.pr == nil || !slices.Equal(ev.pr.requested, []string{"bot"}) {
		t.Fatalf("forgejo review_requested: %+v %v", ev, err)
	}
	ev, _ = parseGitHubHook("pull_request", []byte(`{"action":"opened","requested_reviewer":{"login":"bot"},
		"pull_request":{"number":3,"head":{"ref":"x","sha":"abc"},"base":{"ref":"main"},"user":{"login":"sam"}},"repository":{"full_name":"me/app"}}`))
	if len(ev.pr.requested) != 0 {
		t.Errorf("opened asked for %q", ev.pr.requested)
	}
	ev, err = parseGitLabHook([]byte(`{"object_kind":"merge_request","user":{"username":"sam"},"project":{"path_with_namespace":"g/app"},
		"object_attributes":{"iid":4,"state":"opened","action":"update","source_branch":"x","target_branch":"main","last_commit":{"id":"abc"}},
		"changes":{"reviewers":{"previous":[{"username":"ann"}],"current":[{"username":"ann"},{"username":"bo"}]}}}`))
	if err != nil || ev.pr == nil || !slices.Equal(ev.pr.requested, []string{"bo"}) {
		t.Fatalf("gitlab reviewers: %+v %v", ev, err)
	}
}

// WP-1599: CodeRabbit is asked once when a pull request opens (including
// drafts), never per push; a draft marked ready after substantial fixes gets at
// most one follow-up review only when CodeRabbit quota has headroom.
func TestAskCodeRabbitOncePerPullRequest(t *testing.T) {
	pe := newPREnv(t, "github")
	var tpl *AutomationTemplate
	for i := range AutomationTemplates {
		if AutomationTemplates[i].Name == "Ask CodeRabbit to review" {
			tpl = &AutomationTemplates[i]
		}
	}
	if tpl == nil || tpl.Default {
		t.Fatalf("template: %+v", tpl)
	}
	pe.onlyRule(tpl.Name, tpl.Rule)
	asks := func() int {
		n := 0
		for _, p := range pe.posted() {
			if strings.HasSuffix(p, "|@coderabbitai review") {
				n++
			}
		}
		return n
	}
	// Ready PR: asked once on open, never on push.
	pe.prHook("opened", ForgePR{Number: 7, Title: "Fix login", Author: "sam", HeadRef: "fix", HeadSHA: "aaaa1111", State: "open"}, sampleDiff, nil)
	pe.settle()
	if n := asks(); n != 1 {
		t.Fatalf("opened: %d asks, posted %q", n, pe.posted())
	}
	pe.prHook("synchronize", ForgePR{Number: 7, Title: "Fix login", Author: "sam", HeadRef: "fix", HeadSHA: "bbbb2222", State: "open"}, sampleDiff, nil)
	pe.settle()
	if n := asks(); n != 1 {
		t.Fatalf("a push asked again: %d asks", n)
	}
	// Draft PR: asked immediately when posted, not on push, and not again when
	// marked ready without substantial fixes.
	pe.prHook("opened", ForgePR{Number: 8, Title: "WIP", Author: "sam", HeadRef: "wip", HeadSHA: "cccc3333", State: "draft"}, sampleDiff, nil)
	pe.settle()
	if n := asks(); n != 2 {
		t.Fatalf("a draft was not asked when opened: %d asks, posted %q", n, pe.posted())
	}
	pe.prHook("synchronize", ForgePR{Number: 8, Title: "WIP", Author: "sam", HeadRef: "wip", HeadSHA: "dddd4444", State: "draft"}, sampleDiff, nil)
	pe.settle()
	if n := asks(); n != 2 {
		t.Fatalf("push to draft asked again: %d asks", n)
	}
	pe.prHook("ready_for_review", ForgePR{Number: 8, Title: "WIP", Author: "sam", HeadRef: "wip", HeadSHA: "dddd4444", State: "open"}, sampleDiff, nil)
	pe.settle()
	if n := asks(); n != 2 {
		t.Fatalf("marked ready without substantial fixes asked again: %d asks", n)
	}

	sqlText, err := os.ReadFile("../db/migrations/0243_coderabbit_drafts.sql")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(tpl.Rule)
	if !strings.Contains(string(sqlText), "'"+string(want)+"'") {
		t.Errorf("migration 0243's rule differs from the template's %s", want)
	}
	// Execute migration 0243 against an untouched 0185-style row and a customized
	// row to verify the UPDATE upgrades the default rule without clobbering edits.
	const old0185Rule = `{"trigger":{"event":"pr_updated","on":"new"},"pr":{"skip_labels":["dependencies","autorelease: pending"],"skip_heads":["release-please--*"]},"actions":[{"type":"pr_comment","message":"@coderabbitai review"}]}`
	const customRule = `{"trigger":{"event":"pr_updated","on":"new"},"pr":{"skip_labels":["custom"]},"actions":[{"type":"pr_comment","message":"@coderabbitai review"}]}`
	nowMS := pe.s.nowMS()
	rOld, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO automations(project_id, name, enabled, rule, position, created_at, updated_at) VALUES (?, 'Ask CodeRabbit to review', 1, ?, 90, ?, ?)`, pe.p.ID, old0185Rule, nowMS, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	oldID, _ := rOld.LastInsertId()
	rCust, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO automations(project_id, name, enabled, rule, position, created_at, updated_at) VALUES (?, 'Ask CodeRabbit to review', 1, ?, 91, ?, ?)`, pe.p.ID, customRule, nowMS, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	custID, _ := rCust.LastInsertId()
	if _, err := pe.s.db.W.ExecContext(pe.ctx, string(sqlText)); err != nil {
		t.Fatalf("exec migration 0243: %v", err)
	}
	var gotOld, gotCust string
	if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT rule FROM automations WHERE id = ?`, oldID).Scan(&gotOld); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT rule FROM automations WHERE id = ?`, custID).Scan(&gotCust); err != nil {
		t.Fatal(err)
	}
	if gotOld != string(want) {
		t.Errorf("migration 0243 did not update 0185 row: got %s, want %s", gotOld, want)
	}
	if gotCust != customRule {
		t.Errorf("migration 0243 overwrote customized row: got %s, want %s", gotCust, customRule)
	}
}

func TestCodeRabbitFollowupRequiresSubstantialFixesAndQuotaHeadroom(t *testing.T) {
	pe := newPREnv(t, "github")
	var tpl *AutomationTemplate
	for i := range AutomationTemplates {
		if AutomationTemplates[i].Name == "Ask CodeRabbit to review" {
			tpl = &AutomationTemplates[i]
		}
	}
	pe.onlyRule(tpl.Name, tpl.Rule)
	asks := func() int {
		n := 0
		for _, p := range pe.posted() {
			if strings.HasSuffix(p, "|@coderabbitai review") {
				n++
			}
		}
		return n
	}

	// Open PR #10 as draft -> gets its initial CodeRabbit ask.
	pe.prHook("opened", ForgePR{Number: 10, Title: "Big feature", Author: "sam", HeadRef: "feat", HeadSHA: "1111aaaa", State: "draft"}, sampleDiff, nil)
	pe.settle()
	if got := asks(); got != 1 {
		t.Fatalf("initial draft ask = %d (posted=%q), want 1", got, pe.posted())
	}

	// Record 2 fixed review comment events after the initial ask (even if the
	// comment itself was created earlier — recordVerdict writes review_comment_events).
	var prID int64
	if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT id FROM pull_requests WHERE number = 10`).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	beforeAsk := pe.s.nowMS() - 60_000
	afterAsk := pe.s.nowMS() + 10_000
	for i := 1; i <= 2; i++ {
		res, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comments(pr_id, kind, ext_id, author, body, verdict, created_at, updated_at, seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
			prID, "inline", fmt.Sprintf("c%d", i), "reviewer", "fix bug", "fixed", beforeAsk, beforeAsk, beforeAsk)
		if err != nil {
			t.Fatal(err)
		}
		cid, _ := res.LastInsertId()
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comment_events(comment_id, pr_id, old_verdict, verdict, by_kind, by_name, round, created_at) VALUES (?,?,?,?,?,?,?,?)`,
			cid, prID, "new", "fixed", "agent", "claude", i, afterAsk); err != nil {
			t.Fatal(err)
		}
	}
	pe.prHook("synchronize", ForgePR{Number: 10, Title: "Big feature", Author: "sam", HeadRef: "feat", HeadSHA: "2222bbbb", State: "draft"}, sampleDiff, nil)
	pe.settle()

	// While CodeRabbit is rate-limited, ready_for_review must NOT spend quota on a follow-up.
	pe.s.noteCodeRabbitRateLimit(pe.ctx, pe.f.ID, pe.s.now(), 30*time.Minute)
	pe.prHook("ready_for_review", ForgePR{Number: 10, Title: "Big feature", Author: "sam", HeadRef: "feat", HeadSHA: "2222bbbb", State: "open"}, sampleDiff, nil)
	pe.settle()
	if got := asks(); got != 1 {
		t.Fatalf("asked follow-up while rate-limited: %d asks, want 1", got)
	}

	// Clear rate limit and reopen on a new head -> now quota has headroom so 1 follow-up is allowed.
	pe.s.dropSetting(pe.ctx, codeRabbitLimitedKey(pe.f.ID))
	pe.prHook("closed", ForgePR{Number: 10, Title: "Big feature", Author: "sam", HeadRef: "feat", HeadSHA: "2222bbbb", State: "closed"}, sampleDiff, nil)
	pe.prHook("reopened", ForgePR{Number: 10, Title: "Big feature", Author: "sam", HeadRef: "feat", HeadSHA: "3333cccc", State: "open"}, sampleDiff, nil)
	pe.settle()
	if got := asks(); got != 2 {
		t.Fatalf("follow-up with substantial fixes + quota headroom = %d asks (posted=%q), want 2", got, pe.posted())
	}

	// Never ask a 3rd time on the same PR even on another push.
	pe.prHook("synchronize", ForgePR{Number: 10, Title: "Big feature", Author: "sam", HeadRef: "feat", HeadSHA: "4444dddd", State: "open"}, sampleDiff, nil)
	pe.settle()
	if got := asks(); got != 2 {
		t.Fatalf("3rd ask should not happen: %d asks", got)
	}
}

func TestCodeRabbitFollowupOnOpenPRPushAndQuotaStarvation(t *testing.T) {
	pe := newPREnv(t, "github")
	var tpl *AutomationTemplate
	for i := range AutomationTemplates {
		if AutomationTemplates[i].Name == "Ask CodeRabbit to review" {
			tpl = &AutomationTemplates[i]
		}
	}
	pe.onlyRule(tpl.Name, tpl.Rule)
	asksFor := func(num int) int {
		prefix := fmt.Sprintf("|%d|@coderabbitai review", num)
		n := 0
		for _, p := range pe.posted() {
			if strings.HasSuffix(p, prefix) {
				n++
			}
		}
		return n
	}

	// Open non-draft PR #20 -> initial CodeRabbit ask.
	pe.prHook("opened", ForgePR{Number: 20, Title: "Refactor auth", Author: "sam", HeadRef: "auth", HeadSHA: "aaaa1111", State: "open"}, sampleDiff, nil)
	pe.settle()
	if got := asksFor(20); got != 1 {
		t.Fatalf("initial ask = %d, want 1", got)
	}

	// Ordinary push without substantial fixes -> no follow-up.
	pe.prHook("synchronize", ForgePR{Number: 20, Title: "Refactor auth", Author: "sam", HeadRef: "auth", HeadSHA: "bbbb2222", State: "open"}, sampleDiff, nil)
	pe.settle()
	if got := asksFor(20); got != 1 {
		t.Fatalf("ordinary push asked again: %d", got)
	}

	// Record 2 fixed review comment events on PR #20.
	var pr20ID int64
	if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT id FROM pull_requests WHERE number = 20`).Scan(&pr20ID); err != nil {
		t.Fatal(err)
	}
	now := pe.s.nowMS() + 10_000
	for i := 1; i <= 2; i++ {
		res, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comments(pr_id, kind, ext_id, author, body, verdict, created_at, updated_at, seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
			pr20ID, "inline", fmt.Sprintf("f%d", i), "reviewer", "fix edge case", "fixed", now, now, now)
		if err != nil {
			t.Fatal(err)
		}
		cid, _ := res.LastInsertId()
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comment_events(comment_id, pr_id, old_verdict, verdict, by_kind, by_name, round, created_at) VALUES (?,?,?,?,?,?,?,?)`,
			cid, pr20ID, "new", "fixed", "agent", "claude", i, now); err != nil {
			t.Fatal(err)
		}
	}

	// Insert another recent open human PR #21 that hasn't gotten its first ask yet:
	// (a) pushing to #21 must NOT trigger an initial ask on push, and
	// (b) PR #20's optional follow-up must defer so it doesn't starve PR #21.
	if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, state, author, base_ref, head_ref, head_sha, created_at, updated_at)
		VALUES (?, 'me/app', 21, 'Other PR', 'open', 'alex', 'main', 'other', '9999eeee', ?, ?)`, pe.f.ID, now, now); err != nil {
		t.Fatal(err)
	}
	pe.prHook("synchronize", ForgePR{Number: 21, Title: "Other PR", Author: "alex", HeadRef: "other", HeadSHA: "8888ffff", State: "open"}, sampleDiff, nil)
	pe.settle()
	if got := asksFor(21); got != 0 {
		t.Fatalf("push to unasked PR triggered initial ask: %d", got)
	}
	pe.prHook("synchronize", ForgePR{Number: 20, Title: "Refactor auth", Author: "sam", HeadRef: "auth", HeadSHA: "cccc3333", State: "open"}, sampleDiff, nil)
	pe.settle()
	if got := asksFor(20); got != 1 {
		t.Fatalf("follow-up fired while another eligible PR was unasked: %d", got)
	}

	// Replace #21 with a bot PR (which codeRabbitFilter skips): bot PRs must NOT block follow-ups.
	if _, err := pe.s.db.W.ExecContext(pe.ctx, `UPDATE pull_requests SET author = 'dependabot[bot]' WHERE number = 21`); err != nil {
		t.Fatal(err)
	}
	pe.prHook("synchronize", ForgePR{Number: 20, Title: "Refactor auth", Author: "sam", HeadRef: "auth", HeadSHA: "dddd4444", State: "open"}, sampleDiff, nil)
	pe.settle()
	if got := asksFor(20); got != 2 {
		t.Fatalf("open PR follow-up after substantial fixes + quota headroom = %d, want 2 (posted=%q)", got, pe.posted())
	}

	// Verify CodeRabbit rate-limit comment parsing handles "in this repo" prefix,
	// missing conjunctions, default 60m wait, and rejects walkthrough false positives.
	const rlBody = "<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nReview limit reached in this repo. Please wait **14 minutes and 32 seconds** before requesting another review."
	if d, ok, exp := codeRabbitRateLimitWait(rlBody); !ok || !exp || d != 14*time.Minute+32*time.Second {
		t.Fatalf("codeRabbitRateLimitWait = (%v, %v, %v), want (14m32s, true, true)", d, ok, exp)
	}
	if d, ok, exp := codeRabbitRateLimitWait("<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nPlease retry in 1 hour 30 minutes."); !ok || !exp || d != time.Hour+30*time.Minute {
		t.Fatalf("codeRabbitRateLimitWait(1h30m) = (%v, %v, %v), want (1h30m, true, true)", d, ok, exp)
	}
	if d, ok, exp := codeRabbitRateLimitWait("<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nPlease retry in 1 hour and 5 minutes."); !ok || !exp || d != time.Hour+5*time.Minute {
		t.Fatalf("codeRabbitRateLimitWait(1h5m) = (%v, %v, %v), want (1h5m, true, true)", d, ok, exp)
	}
	if d, ok, exp := codeRabbitRateLimitWait("<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nPlease wait 45 seconds."); !ok || !exp || d != 45*time.Second {
		t.Fatalf("codeRabbitRateLimitWait(45s) = (%v, %v, %v), want (45s, true, true)", d, ok, exp)
	}
	if d, ok, exp := codeRabbitRateLimitWait("<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nRate limit exceeded."); !ok || exp || d != time.Hour {
		t.Fatalf("codeRabbitRateLimitWait(default) = (%v, %v, %v), want (1h, true, false)", d, ok, exp)
	}
	if d, ok, exp := codeRabbitRateLimitWait("<!-- This is an auto-generated comment: review skipped by coderabbit.ai -->\n> ## Rate limit exceeded\nPlease wait 25 minutes."); !ok || !exp || d != 25*time.Minute {
		t.Fatalf("codeRabbitRateLimitWait(heading-only) = (%v, %v, %v), want (25m, true, true)", d, ok, exp)
	}
	if d, ok, exp := codeRabbitRateLimitWait("<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nPlease wait 12 hours."); !ok || !exp || d != 6*time.Hour {
		t.Fatalf("codeRabbitRateLimitWait(6h clamp) = (%v, %v, %v), want (6h, true, true)", d, ok, exp)
	}
	if _, ok, _ := codeRabbitRateLimitWait("<!-- This is an auto-generated comment: summarize by coderabbit.ai -->\nReturns 429 when rate limit exceeded after 5 hours."); ok {
		t.Fatal("ordinary CodeRabbit walkthrough mentioning rate limit exceeded falsely detected as rate limit")
	}
	if _, ok, _ := codeRabbitRateLimitWait("<!-- This is an auto-generated comment: summarize by coderabbit.ai -->\nTests `<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->` followed by Please wait 5 hours."); ok {
		t.Fatal("ordinary CodeRabbit walkthrough quoting rate-limit marker falsely detected as rate limit")
	}
	if _, ok, _ := codeRabbitRateLimitWait("**Actionable comments posted: 1**\n\n```go\nconst rl = \"<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\\nPlease wait 5 hours.\"\n```"); ok {
		t.Fatal("ordinary CodeRabbit review quoting rate-limit marker falsely detected as rate limit")
	}
	if _, ok, _ := codeRabbitRateLimitWait("_Potential issue_\n\nQuotes `<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->` and Please wait 5 hours."); ok {
		t.Fatal("ordinary CodeRabbit inline comment quoting rate-limit marker falsely detected as rate limit")
	}
}

func TestCodeRabbitPolicyEdgeCases(t *testing.T) {
	t.Run("ready_for_review allows follow-up with substantial fixes, rejects partial-only, counts CI-only babysit jobs", func(t *testing.T) {
		pe := newPREnv(t, "github")
		var tpl *AutomationTemplate
		for i := range AutomationTemplates {
			if AutomationTemplates[i].Name == "Ask CodeRabbit to review" {
				tpl = &AutomationTemplates[i]
			}
		}
		pe.onlyRule(tpl.Name, tpl.Rule)
		asksFor := func(num int) int {
			suf := fmt.Sprintf("|%d|@coderabbitai review", num)
			n := 0
			for _, p := range pe.posted() {
				if strings.HasSuffix(p, suf) {
					n++
				}
			}
			return n
		}
		// Draft PR #30 -> initial ask.
		pe.prHook("opened", ForgePR{Number: 30, Title: "Draft", Author: "sam", HeadRef: "d30", HeadSHA: "aaa111", State: "draft"}, sampleDiff, nil)
		pe.settle()
		var pr30 int64
		if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT id FROM pull_requests WHERE number = 30`).Scan(&pr30); err != nil {
			t.Fatal(err)
		}
		after := pe.s.nowMS() + 10_000
		// Two 'partial' verdicts must NOT qualify as substantial fixes.
		for i := 1; i <= 2; i++ {
			res, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comments(pr_id, kind, ext_id, author, body, verdict, created_at, updated_at, seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
				pr30, "inline", fmt.Sprintf("p%d", i), "reviewer", "note", "partial", after, after, after)
			if err != nil {
				t.Fatal(err)
			}
			cid, _ := res.LastInsertId()
			if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comment_events(comment_id, pr_id, old_verdict, verdict, by_kind, by_name, round, created_at) VALUES (?,?,?,?,?,?,?,?)`,
				cid, pr30, "new", "partial", "agent", "claude", 0, after); err != nil {
				t.Fatal(err)
			}
		}
		pe.prHook("synchronize", ForgePR{Number: 30, Title: "Draft", Author: "sam", HeadRef: "d30", HeadSHA: "bbb222", State: "draft"}, sampleDiff, nil)
		pe.prHook("ready_for_review", ForgePR{Number: 30, Title: "Draft", Author: "sam", HeadRef: "d30", HeadSHA: "bbb222", State: "open"}, sampleDiff, nil)
		pe.settle()
		if got := asksFor(30); got != 1 {
			t.Fatalf("partial verdicts unlocked ready_for_review follow-up: asks=%d", got)
		}

		// Record that CodeRabbit reviewed PR #30 so #30 is no longer waiting for its first review.
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO pr_events(pr_id, kind, actor, bot, sha, created_at) VALUES (?, 'reviewed', 'coderabbitai[bot]', 1, 'aaa111', ?)`, pr30, pe.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		// Draft PR #31 with 2 completed CI-only babysit runner_jobs (no review comments)
		// qualifies for follow-up on ready_for_review once hourly cap has room.
		pe.setClock(pe.clockNow().Add(2 * time.Hour))
		pe.prHook("opened", ForgePR{Number: 31, Title: "CI reworked", Author: "sam", HeadRef: "d31", HeadSHA: "ccc111", State: "draft"}, sampleDiff, nil)
		pe.settle()
		var pr31 int64
		if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT id FROM pull_requests WHERE number = 31`).Scan(&pr31); err != nil {
			t.Fatal(err)
		}
		bRes, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO babysits(pr_id, state, round, max_rounds, max_repeats, owner_id, created_at, updated_at) VALUES (?, 'watching', 2, 5, 2, ?, ?, ?)`,
			pr31, pe.admin.User.ID, pe.s.nowMS(), pe.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		bid, _ := bRes.LastInsertId()
		fin := pe.s.nowMS() + 10_000
		for i := 0; i < 2; i++ {
			if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO runner_jobs(kind, state, owner_id, source, source_id, input, result, timeout, created_at, finished_at) VALUES (?, 'done', ?, ?, ?, '{}', '{}', 60, ?, ?)`,
				JobAgent, pe.admin.User.ID, babysitSource, bid, fin, fin); err != nil {
				t.Fatal(err)
			}
		}
		pe.prHook("synchronize", ForgePR{Number: 31, Title: "CI reworked", Author: "sam", HeadRef: "d31", HeadSHA: "ccc222", State: "draft"}, sampleDiff, nil)
		pe.prHook("ready_for_review", ForgePR{Number: 31, Title: "CI reworked", Author: "sam", HeadRef: "d31", HeadSHA: "ccc222", State: "open"}, sampleDiff, nil)
		pe.settle()
		if got := asksFor(31); got != 2 {
			t.Fatalf("ready_for_review with 2 completed babysit jobs = %d asks, want 2 (posted=%q)", got, pe.posted())
		}
	})

	t.Run("custom pr_labeled and multi-action rules are not restricted by CodeRabbit follow-up policy", func(t *testing.T) {
		pe := newPREnv(t, "github")
		pe.onlyRule("Ask on label", Rule{
			Trigger: Trigger{Event: "pr_labeled", Extra: map[string]any{"label": "re-review"}},
			Actions: []Action{{Type: "pr_comment", Message: askCodeRabbit}},
		})
		pe.addAuto(pe.p, "Multi-action new", Rule{
			Trigger: Trigger{Event: "pr_updated", Extra: map[string]any{"on": "new"}},
			PR:      codeRabbitFilter,
			Actions: []Action{{Type: "pr_comment", Message: askCodeRabbit}, {Type: "pr_comment", Message: "extra note"}},
		})
		pe.prHook("opened", ForgePR{Number: 40, Title: "Custom", Author: "sam", HeadRef: "c40", HeadSHA: "111aaa", State: "open"}, sampleDiff, nil)
		pe.prHook("labeled", ForgePR{Number: 40, Title: "Custom", Author: "sam", HeadRef: "c40", HeadSHA: "111aaa", State: "open", Labels: []string{"re-review"}}, sampleDiff, map[string]any{"label": map[string]string{"name": "re-review"}})
		pe.prHook("synchronize", ForgePR{Number: 40, Title: "Custom", Author: "sam", HeadRef: "c40", HeadSHA: "222bbb", State: "open"}, sampleDiff, nil)
		pe.prHook("labeled", ForgePR{Number: 40, Title: "Custom", Author: "sam", HeadRef: "c40", HeadSHA: "222bbb", State: "open", Labels: []string{"re-review"}}, sampleDiff, map[string]any{"label": map[string]string{"name": "re-review"}})
		pe.settle()
		extraCount := 0
		labelAsks := 0
		for _, p := range pe.posted() {
			if strings.HasSuffix(p, "|40|extra note") {
				extraCount++
			}
			if strings.HasSuffix(p, "|40|@coderabbitai review") {
				labelAsks++
			}
		}
		if extraCount != 1 {
			t.Fatalf("multi-action rule fired extra action %d times, want 1", extraCount)
		}
		// 1 from Multi-action new on open + 2 from Ask on label (head 111aaa and head 222bbb).
		if labelAsks != 3 {
			t.Fatalf("custom label rule asks = %d, want 3 (posted=%q)", labelAsks, pe.posted())
		}
	})

	t.Run("edited rate-limit comment via syncReviewComments, real-time onPRComment, impersonator rejection, and asked-unreviewed PR wait", func(t *testing.T) {
		be := newBabysitEnvOn(t, "forgejo")
		be.prHook("opened", ForgePR{Number: 50, Title: "RL test", Author: "sam", HeadRef: "rl50", HeadSHA: "aaa5050", State: "open"})
		// Impersonator login containing "coderabbit" must be ignored via both onPRComment and syncReviewComments.
		be.s.onPRComment(be.ctx, be.f, "me/app", 50, ForgeComment{
			ID: "imp1", Author: "evil-coderabbit-fan",
			Body:      "<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nPlease wait **5 hours**.",
			UpdatedAt: be.s.now(),
		})
		be.sg.setNotes(PRNote{
			ID: "imp2", Kind: "comment", Author: "fake-coderabbit",
			Body:      "<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nPlease wait **5 hours**.",
			At:        be.clockNow(),
			UpdatedAt: be.clockNow(),
		})
		if _, err := be.s.syncReviewComments(be.ctx, be.pr(50)); err != nil {
			t.Fatal(err)
		}
		if v, _ := be.s.serverSetting(be.ctx, be.s.db.R, codeRabbitLimitedKey(be.f.ID)); v != "" {
			t.Fatalf("impersonator set rate limit: %q", v)
		}
		// Genuine coderabbitai[bot] walkthrough or review quoting the literal
		// rate-limit marker must NOT mark the forge rate-limited.
		be.s.onPRComment(be.ctx, be.f, "me/app", 50, ForgeComment{
			ID: "walk1", Author: "coderabbitai[bot]",
			Body:      "<!-- This is an auto-generated comment: summarize by coderabbit.ai -->\nAdds a test containing `<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->` and Please wait 5 hours.",
			UpdatedAt: be.s.now(),
		})
		be.s.onPRComment(be.ctx, be.f, "me/app", 50, ForgeComment{
			ID: "rev1", Author: "coderabbitai[bot]",
			Body:      "**Actionable comments posted: 1**\n\nQuotes `<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->`\nPlease wait 5 hours.",
			UpdatedAt: be.s.now(),
		})
		if v, _ := be.s.serverSetting(be.ctx, be.s.db.R, codeRabbitLimitedKey(be.f.ID)); v != "" {
			t.Fatalf("walkthrough/review quoting rate-limit marker set rate limit: %q", v)
		}
		// Relayed genuine rate-limit notice from MirrorAccount must unwrap and record cooldown,
		// while a relayed inline comment quoting the marker must not.
		mirrorForge := *be.f
		mirrorForge.MirrorAccount = "mirrorbot"
		be.s.onPRComment(be.ctx, &mirrorForge, "me/app", 50, ForgeComment{
			ID: "relayed-inline", Author: "mirrorbot",
			Body:      "**coderabbitai[bot]** commented on `internal/core/pr_rules_test.go` line 568 on GitHub:\n<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nPlease wait **5 hours**.\n<!-- mirrorbot:comment github 776 -->",
			UpdatedAt: be.s.now(),
		})
		if v, _ := be.s.serverSetting(be.ctx, be.s.db.R, codeRabbitLimitedKey(be.f.ID)); v != "" {
			t.Fatalf("relayed inline comment quoting rate-limit marker set rate limit: %q", v)
		}
		be.s.onPRComment(be.ctx, &mirrorForge, "me/app", 50, ForgeComment{
			ID: "relayed-rl", Author: "mirrorbot",
			Body:      "**coderabbitai[bot]** commented on GitHub:\n<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nPlease wait **12 minutes**.\n<!-- mirrorbot:comment github 777 -->",
			UpdatedAt: be.s.now(),
		})
		if v, _ := be.s.serverSetting(be.ctx, be.s.db.R, codeRabbitLimitedKey(be.f.ID)); v == "" {
			t.Fatal("relayed genuine rate-limit notice from MirrorAccount was not recorded")
		}
		// Advance past the 12m relayed cooldown before testing the 30m edited comment below.
		be.setClock(be.clockNow().Add(15 * time.Minute))
		// Genuine coderabbitai[bot] comment created 2 hours ago and EDITED now to
		// report a 30m rate limit must use UpdatedAt and record the cooldown.
		be.sg.setNotes(PRNote{
			ID: "rl1", Kind: "comment", Author: "coderabbitai[bot]",
			Body:      "<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nPlease wait **30 minutes**.",
			At:        be.clockNow().Add(-2 * time.Hour),
			UpdatedAt: be.clockNow(),
		})
		if _, err := be.s.syncReviewComments(be.ctx, be.pr(50)); err != nil {
			t.Fatal(err)
		}
		if v, _ := be.s.serverSetting(be.ctx, be.s.db.R, codeRabbitLimitedKey(be.f.ID)); v == "" {
			t.Fatal("edited coderabbitai[bot] rate-limit comment via syncReviewComments was not recorded")
		}
		// Advancing past 30m expires the active cooldown, entering the 1h post-cooldown
		// pressure window where optional follow-ups still hold off; after the pressure
		// window clears naturally (without dropping the setting), follow-ups have headroom.
		be.setClock(be.clockNow().Add(31 * time.Minute))
		if ok, why, err := be.s.codeRabbitQuotaHeadroom(be.ctx, be.f.ID, 999, 1); err != nil || ok || !strings.Contains(why, "saving quota for first reviews") {
			t.Fatalf("during post-cooldown pressure window: ok=%v why=%q err=%v", ok, why, err)
		}
		be.setClock(be.clockNow().Add(codeRabbitPressureWindow))
		ok, why, err := be.s.codeRabbitQuotaHeadroom(be.ctx, be.f.ID, 999, 1)
		if err != nil || !ok {
			t.Fatalf("after cooldown and pressure expiry: ok=%v why=%q err=%v", ok, why, err)
		}

		// Another PR asked recently (under a renamed CodeRabbit rule) that got
		// rate-limited for 3 hours MUST still hold priority over optional
		// follow-ups even after the 3-hour rate limit expires while unreviewed.
		pe := newPREnv(t, "github")
		var tpl *AutomationTemplate
		for i := range AutomationTemplates {
			if AutomationTemplates[i].Name == "Ask CodeRabbit to review" {
				tpl = &AutomationTemplates[i]
			}
		}
		pe.onlyRule("Renamed CodeRabbit rule", tpl.Rule)
		pe.prHook("opened", ForgePR{Number: 51, Title: "Waiting PR", Author: "alex", HeadRef: "w51", HeadSHA: "111aaa", State: "open"}, sampleDiff, nil)
		pe.settle()
		pe.s.noteCodeRabbitRateLimit(pe.ctx, pe.f.ID, pe.s.now(), 3*time.Hour)
		// Advance past the 3-hour rate limit AND the post-cooldown pressure window:
		// #51 is still unreviewed and must keep blocking follow-ups.
		pe.setClock(pe.clockNow().Add(3*time.Hour + codeRabbitPressureWindow + 5*time.Minute))
		ok2, why2, err := pe.s.codeRabbitQuotaHeadroom(pe.ctx, pe.f.ID, 999, 1)
		if err != nil || ok2 || !strings.Contains(why2, "waiting for their first CodeRabbit review") {
			t.Fatalf("rate-limited asked-but-unreviewed PR should block follow-up after 3h cooldown lifts: ok=%v why=%q err=%v", ok2, why2, err)
		}
	})

	t.Run("substantial-change boundaries, non-fix rounds, pre-ask fixes, hourly cap, stale/shorter rate limits, 24h edges, admin rule, and manual rerun", func(t *testing.T) {
		pe := newPREnv(t, "github")
		var tpl *AutomationTemplate
		for i := range AutomationTemplates {
			if AutomationTemplates[i].Name == "Ask CodeRabbit to review" {
				tpl = &AutomationTemplates[i]
			}
		}
		pe.onlyRule(tpl.Name, tpl.Rule)
		pe.prHook("opened", ForgePR{Number: 60, Title: "Boundaries", Author: "sam", HeadRef: "b60", HeadSHA: "aaa600", State: "open"}, sampleDiff, nil)
		pe.settle()
		var pr60 int64
		if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT id FROM pull_requests WHERE number = 60`).Scan(&pr60); err != nil {
			t.Fatal(err)
		}
		askAt := pe.s.nowMS()

		// Two fixes recorded at or before askAt must NOT count.
		for i := 1; i <= 2; i++ {
			res, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comments(pr_id, kind, ext_id, author, body, verdict, created_at, updated_at, seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
				pr60, "inline", fmt.Sprintf("pre%d", i), "reviewer", "note", "fixed", askAt-5000, askAt-5000, askAt-5000)
			if err != nil {
				t.Fatal(err)
			}
			cid, _ := res.LastInsertId()
			if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comment_events(comment_id, pr_id, old_verdict, verdict, by_kind, by_name, round, created_at) VALUES (?,?,?,?,?,?,?,?)`,
				cid, pr60, "new", "fixed", "agent", "claude", i, askAt); err != nil {
				t.Fatal(err)
			}
		}
		if ok, err := pe.s.codeRabbitSubstantialChanges(pe.ctx, pr60, askAt); err != nil || ok {
			t.Fatalf("pre-ask fixes should not qualify: ok=%v err=%v", ok, err)
		}

		// Two babysitting rounds with only rejected/partial verdicts must NOT qualify (2941.1 / 2940.6).
		after := askAt + 5000
		for i, v := range []string{"rejected", "partial"} {
			res, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comments(pr_id, kind, ext_id, author, body, verdict, created_at, updated_at, seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
				pr60, "inline", fmt.Sprintf("nonfix%d", i), "reviewer", "note", v, after, after, after)
			if err != nil {
				t.Fatal(err)
			}
			cid, _ := res.LastInsertId()
			if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comment_events(comment_id, pr_id, old_verdict, verdict, by_kind, by_name, round, created_at) VALUES (?,?,?,?,?,?,?,?)`,
				cid, pr60, "new", v, "agent", "claude", i+1, after); err != nil {
				t.Fatal(err)
			}
		}
		if ok, err := pe.s.codeRabbitSubstantialChanges(pe.ctx, pr60, askAt); err != nil || ok {
			t.Fatalf("non-fix rounds (rejected/partial) should not qualify: ok=%v err=%v", ok, err)
		}

		// Threshold of 1: one fixed comment AND one completed babysit job must NOT qualify (2940.11).
		res1, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comments(pr_id, kind, ext_id, author, body, verdict, created_at, updated_at, seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
			pr60, "inline", "onefix", "reviewer", "note", "fixed", after, after, after)
		if err != nil {
			t.Fatal(err)
		}
		cid1, _ := res1.LastInsertId()
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comment_events(comment_id, pr_id, old_verdict, verdict, by_kind, by_name, round, created_at) VALUES (?,?,?,?,?,?,?,?)`,
			cid1, pr60, "new", "fixed", "agent", "claude", 1, after); err != nil {
			t.Fatal(err)
		}
		bRes, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO babysits(pr_id, state, round, max_rounds, max_repeats, owner_id, created_at, updated_at) VALUES (?, 'watching', 1, 5, 2, ?, ?, ?)`,
			pr60, pe.admin.User.ID, after, after)
		if err != nil {
			t.Fatal(err)
		}
		bid, _ := bRes.LastInsertId()
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO runner_jobs(kind, state, owner_id, source, source_id, input, result, timeout, created_at, finished_at) VALUES (?, 'done', ?, ?, ?, '{}', '{}', 60, ?, ?)`,
			JobAgent, pe.admin.User.ID, babysitSource, bid, after, after); err != nil {
			t.Fatal(err)
		}
		if ok, err := pe.s.codeRabbitSubstantialChanges(pe.ctx, pr60, askAt); err != nil || ok {
			t.Fatalf("threshold 1 (1 fixed + 1 babysit job) should not qualify: ok=%v err=%v", ok, err)
		}

		// Same single comment fixed again in round 2 -> fixed=1, commentRounds=2 -> qualifies via commentRounds branch (2940.11).
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comment_events(comment_id, pr_id, old_verdict, verdict, by_kind, by_name, round, created_at) VALUES (?,?,?,?,?,?,?,?)`,
			cid1, pr60, "partial", "verified", "agent", "claude", 2, after+1000); err != nil {
			t.Fatal(err)
		}
		if ok, err := pe.s.codeRabbitSubstantialChanges(pe.ctx, pr60, askAt); err != nil || !ok {
			t.Fatalf("two distinct fixed/verified rounds on 1 comment should qualify via commentRounds: ok=%v err=%v", ok, err)
		}

		// Manual rerun of the built-in CodeRabbit rule after a new head MUST post (2941.2).
		// Push bbb600 (triggers automatic follow-up via commentRounds=2), then push
		// ccc600 (no new fixes -> automatic policy would block it, but manual rerun posts).
		var runID int64
		if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT id FROM automation_runs ORDER BY id DESC LIMIT 1`).Scan(&runID); err != nil {
			t.Fatal(err)
		}
		pe.prHook("synchronize", ForgePR{Number: 60, Title: "Boundaries", Author: "sam", HeadRef: "b60", HeadSHA: "bbb600", State: "open"}, sampleDiff, nil)
		pe.settle()
		pe.prHook("synchronize", ForgePR{Number: 60, Title: "Boundaries", Author: "sam", HeadRef: "b60", HeadSHA: "ccc600", State: "open"}, sampleDiff, nil)
		pe.settle()
		beforeRerun := len(pe.posted())
		if _, err := pe.s.RerunAutomation(pe.ctx, pe.admin, runID); err != nil {
			t.Fatalf("RerunAutomation: %v", err)
		}
		pe.settle()
		if len(pe.posted()) != beforeRerun+1 {
			t.Fatalf("manual rerun of built-in CodeRabbit rule on new head did not post: before=%d after=%d posted=%q", beforeRerun, len(pe.posted()), pe.posted())
		}

		// Hourly ask cap: 2 asks in the last hour blocks follow-ups; after 1h it clears (2940.13).
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO pr_events(pr_id, kind, actor, bot, sha, created_at) VALUES (?, 'reviewed', 'coderabbitai[bot]', 1, 'aaa600', ?)`, pr60, pe.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		okCap, whyCap, err := pe.s.codeRabbitQuotaHeadroom(pe.ctx, pe.f.ID, 999, 1)
		if err != nil || okCap || !strings.Contains(whyCap, "saving CodeRabbit quota") {
			t.Fatalf("2 asks in last hour should hit hourly cap: ok=%v why=%q err=%v", okCap, whyCap, err)
		}
		pe.setClock(pe.clockNow().Add(time.Hour + time.Minute))
		okAfterCap, whyAfterCap, err := pe.s.codeRabbitQuotaHeadroom(pe.ctx, pe.f.ID, 999, 1)
		if err != nil || !okAfterCap {
			t.Fatalf("after hourly cap expires: ok=%v why=%q err=%v", okAfterCap, whyAfterCap, err)
		}

		// Stale unedited rate-limit notice records nothing; shorter notice keeps longer cooldown (2940.14).
		pe.s.noteCodeRabbitRateLimit(pe.ctx, pe.f.ID, pe.s.now().Add(-2*time.Hour), 30*time.Minute)
		if v, _ := pe.s.serverSetting(pe.ctx, pe.s.db.R, codeRabbitLimitedKey(pe.f.ID)); v != "" {
			t.Fatalf("stale rate-limit notice should not be recorded: %q", v)
		}
		pe.s.noteCodeRabbitRateLimit(pe.ctx, pe.f.ID, pe.s.now(), 2*time.Hour)
		longVal, _ := pe.s.serverSetting(pe.ctx, pe.s.db.R, codeRabbitLimitedKey(pe.f.ID))
		pe.s.noteCodeRabbitRateLimit(pe.ctx, pe.f.ID, pe.s.now(), 10*time.Minute)
		afterShortVal, _ := pe.s.serverSetting(pe.ctx, pe.s.db.R, codeRabbitLimitedKey(pe.f.ID))
		if longVal == "" || afterShortVal != longVal {
			t.Fatalf("shorter cooldown overwrote longer: before=%q after=%q", longVal, afterShortVal)
		}
		pe.setClock(pe.clockNow().Add(3 * time.Hour))

		// Admin-level (project_id IS NULL) CodeRabbit rule must be seen by codeRabbitQuotaHeadroom (2941.3).
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `DELETE FROM automations`); err != nil {
			t.Fatal(err)
		}
		ruleBytes, _ := json.Marshal(tpl.Rule)
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO automations(project_id, name, enabled, rule, position, created_at, updated_at) VALUES (NULL, 'Global CodeRabbit', 1, ?, 0, ?, ?)`,
			string(ruleBytes), pe.s.nowMS(), pe.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		pe.prHook("opened", ForgePR{Number: 61, Title: "Admin waiting", Author: "alex", HeadRef: "w61", HeadSHA: "111611", State: "open"}, sampleDiff, nil)
		pe.settle()
		okAdmin, whyAdmin, err := pe.s.codeRabbitQuotaHeadroom(pe.ctx, pe.f.ID, 999, 1)
		if err != nil || okAdmin || !strings.Contains(whyAdmin, "waiting for their first CodeRabbit review") {
			t.Fatalf("admin CodeRabbit rule should see waiting PR #61: ok=%v why=%q err=%v", okAdmin, whyAdmin, err)
		}

		// 24h waiting-window edges and bots=0 repo (2940.15):
		// Advancing past 24h expires PR #61's wait (asked >24h ago & opened >24h ago).
		pe.setClock(pe.clockNow().Add(25 * time.Hour))
		okPast24, whyPast24, err := pe.s.codeRabbitQuotaHeadroom(pe.ctx, pe.f.ID, 999, 1)
		if err != nil || !okPast24 {
			t.Fatalf("PR asked/opened >24h ago should not block follow-ups: ok=%v why=%q err=%v", okPast24, whyPast24, err)
		}
		// Fresh unasked PR in a bots=0 repo must not block follow-ups.
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `UPDATE project_repos SET bots = 0`); err != nil {
			t.Fatal(err)
		}
		pe.prHook("opened", ForgePR{Number: 62, Title: "No bots", Author: "alex", HeadRef: "w62", HeadSHA: "111622", State: "open"}, sampleDiff, nil)
		pe.settle()
		okNoBots, whyNoBots, err := pe.s.codeRabbitQuotaHeadroom(pe.ctx, pe.f.ID, 999, 1)
		if err != nil || !okNoBots {
			t.Fatalf("PR in bots=0 repo should not block follow-ups: ok=%v why=%q err=%v", okNoBots, whyNoBots, err)
		}
	})
}
