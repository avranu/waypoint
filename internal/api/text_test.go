package api

import (
	"fmt"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestAgentShort(t *testing.T) {
	for in, want := range map[string]string{
		"anthropic/claude-opus-5-5":          "opus 5.5",
		"anthropic/claude-haiku-5-5":         "haiku 5.5",
		"anthropic/claude-opus-4-1-20250805": "opus 4.1",
		"anthropic/claude-code":              "claude code",
		"google/gemini-cli":                  "gemini cli",
		"openai/gpt-5.1":                     "gpt-5.1",
		"openai/codex":                       "codex",
		"mcp":                                "mcp",
		"forge/robin":                        "forge login robin",
		"forge":                              "a forge login",
	} {
		if got := agentShort(in); got != want {
			t.Errorf("agentShort(%q) = %q, want %q", in, got, want)
		}
	}
}

// WP-224, WP-242: who wrote an issue is said once, an agent by its model.
func TestIssueTextNamesTheAuthorOnce(t *testing.T) {
	at := time.Date(2026, 10, 27, 22, 45, 0, 0, time.UTC)
	agent := "anthropic/claude-opus-5-5"
	d := &core.IssueDetail{Issue: &core.Issue{Key: "WP-223", Title: "CI: move fan-out jobs", Type: "task",
		Status: core.Status{Name: "To Do"}, Agent: agent, ReporterAgent: agent, TextAgent: agent, Unreviewed: true,
		CreatedAt: at, UpdatedAt: at}}
	got := strings.SplitN(issueText(d, nil), "\n", 2)[0]
	for _, want := range []string{"WP-223", "To Do", "CI: move fan-out jobs", "opus 5.5", "2026-10-27 22:45", "not yet reviewed by a person"} {
		if !strings.Contains(got, want) {
			t.Errorf("wp show header missing %q: %s", want, got)
		}
	}
	if strings.Count(got, "opus 5.5") != 1 {
		t.Errorf("wp show header named author more than once: %s", got)
	}

	why := core.WhyBoardOrder
	pts := 3.0
	d.Points, d.Priority, d.Status.Name = &pts, 0, "In Progress"
	next := agentTaskText(&core.AgentTask{Issue: d, Why: why}, taskText{})
	head := strings.SplitN(next, "\n", 2)[0]
	for _, want := range []string{"WP-223", "CI: move fan-out jobs", "opus 5.5", "not yet reviewed by a person", "wp ship WP-223 -m", "--summary", "that reply ends your turn", "--check", "--shot"} {
		if !strings.Contains(next, want) {
			t.Errorf("wp next missing %q:\n%s", want, next)
		}
	}
	if strings.Count(head, "opus 5.5") != 1 {
		t.Errorf("wp next header named author more than once: %s", head)
	}

	d.Points = nil
	at2 := time.Date(2026, 11, 2, 14, 46, 0, 0, time.UTC)
	res := agentTaskText(&core.AgentTask{Issue: d, Why: why, Resume: &core.StrandedWork{At: at2, Why: "clear", Machine: "devhost",
		Top: "/projects/management/waypoint", Branch: "wp-437-packet-triage", Files: []string{" M internal/core/triage.go"}, FileCount: 1,
		Background: []string{"make check"}}}, taskText{})
	for _, want := range []string{"2026-11-02 14:46 UTC", "/clear", "/projects/management/waypoint", "devhost", "wp-437-packet-triage", "1 file uncommitted", "internal/core/triage.go", "make check"} {
		if !strings.Contains(res, want) {
			t.Errorf("wp next with stranded work missing %q:\n%s", want, res)
		}
	}

	robin := &core.UserRef{ID: 1, DisplayName: "Robin"}
	d.Reporter, d.ReporterAgent, d.Unreviewed, d.ReviewedBy = robin, "", false, robin
	gotProv := provenance(d, false)
	for _, want := range []string{"by Robin", "text by opus 5.5", "reviewed by Robin"} {
		if !strings.Contains(gotProv, want) {
			t.Errorf("person's issue, agent's text missing %q: %s", want, gotProv)
		}
	}
}

func TestOnlyClaim(t *testing.T) {
	task := &core.AgentTask{Issue: &core.IssueDetail{Issue: &core.Issue{Key: "WP-7"}}}
	s := &Server{}
	for h, want := range map[string]bool{"": false, "none": true, "wp-7": true, " WP-7 ,none": true} {
		r := httptest.NewRequest("POST", "/api/v1/agent/next", nil)
		if h != "" {
			r.Header.Set("X-Waypoint-Claims", h)
		}
		if got := s.onlyClaim(r, task); got != want {
			t.Errorf("claims %q: %v, want %v", h, got, want)
		}
	}
	task.Related = []*core.Issue{{Key: "WP-8"}}
	r := httptest.NewRequest("POST", "/api/v1/agent/batch", nil)
	r.Header.Set("X-Waypoint-Claims", "none")
	if s.onlyClaim(r, task) {
		t.Error("a batch has more than one")
	}
}

// WP-449: a task's answer carries its comments after the description, each
// cut at core.CommentClip, and past 20 the oldest few and the latest.
func TestAgentTaskTextComments(t *testing.T) {
	at := time.Date(2026, 11, 2, 14, 0, 0, 0, time.UTC)
	d := &core.IssueDetail{Issue: &core.Issue{Key: "WP-9", Title: "T", Description: "Do it.", Status: core.Status{Name: "To Do"}}}
	robin := &core.UserRef{Username: "robin"}
	task := &core.AgentTask{Issue: d, Comments: []core.Comment{
		{ID: 1, Body: "Not that way.\nThis way.", CreatedAt: at, Author: robin},
		{ID: 2, Body: strings.Repeat("é", core.CommentClip), CreatedAt: at, Agent: "anthropic/claude-code", Unreviewed: true},
	}}
	got := agentTaskText(task, taskText{})
	for _, want := range []string{"Do it.", "Comments, oldest first", "#1", "@robin", "Not that way.", "This way.", "#2", "anthropic/claude-code", "unreviewed", "wp show WP-9"} {
		if !strings.Contains(got, want) {
			t.Errorf("comments missing %q:\n%s", want, got)
		}
	}
	if strings.Index(got, "#1") > strings.Index(got, "#2") {
		t.Errorf("comments not ordered oldest first:\n%s", got)
	}
	if !strings.Contains(got, "é… (cut; wp show WP-9 has it all)") || strings.Count(got, "é") != core.CommentClip/2 {
		t.Errorf("a long comment isn't cut on a rune at %d bytes: %d é", core.CommentClip, strings.Count(got, "é"))
	}

	task.Comments = nil
	for n := 1; n <= 30; n++ {
		task.Comments = append(task.Comments, core.Comment{ID: int64(n), Body: fmt.Sprintf("c%d.", n), CreatedAt: at, Author: robin})
	}
	got = agentTaskText(task, taskText{})
	shownIDs := map[int]bool{}
	for _, m := range regexp.MustCompile(`\[#(\d+)\b`).FindAllStringSubmatch(got, -1) {
		id, _ := strconv.Atoi(m[1])
		shownIDs[id] = true
	}
	for n := 1; n <= 30; n++ {
		wantShown := n <= 5 || n > 30-(20-5)
		if shownIDs[n] != wantShown {
			t.Errorf("comment %d shown: %v, want %v", n, shownIDs[n], wantShown)
		}
	}
	if gapIdx, id16Idx := strings.Index(got, "10 more"), strings.Index(got, "[#16"); gapIdx < 0 || id16Idx < 0 || gapIdx > id16Idx || !strings.Contains(got, "wp show WP-9") {
		t.Errorf("the gap:\n%s", got)
	}
}

// WP-733: a sub-task's answer carries its parent's description after its own
// text, under its own heading, cut to the room the task's text leaves.
func TestAgentTaskTextParent(t *testing.T) {
	sectionByKind := func(task *core.AgentTask) map[string]TaskSection {
		resp := agentTaskSectionsResponse(task, taskText{}, "", "")
		m := make(map[string]TaskSection, len(resp.Sections))
		for _, s := range resp.Sections {
			m[s.Kind] = s
		}
		return m
	}
	d := &core.IssueDetail{Issue: &core.Issue{Key: "WP-9", Title: "T", Description: "Do it.", Status: core.Status{Name: "To Do"},
		Parent: &core.IssueRef{Key: "WP-1", Title: "Epic"}}}
	task := &core.AgentTask{Issue: d, ParentText: "The broader problem."}
	secs := sectionByKind(task)
	if secs["parent"].Key != "WP-1" || !strings.Contains(secs["parent"].Raw, "Epic") || !strings.Contains(secs["parent"].Raw, "The broader problem.") || strings.Contains(secs["head_meta"].Raw, "WP-1") {
		t.Errorf("parent sections: parent=%+v head_meta=%+v", secs["parent"], secs["head_meta"])
	}

	task.ParentText = strings.Repeat("é", parentMax)
	got := agentTaskText(task, taskText{})
	if !strings.Contains(got, "é… (cut; `wp show WP-1` has the rest)") || strings.Count(got, "é") != 1000 {
		t.Errorf("a long parent isn't cut at %d bytes: %d é", parentMax, strings.Count(got, "é"))
	}
	d.Description = strings.Repeat("x", 4000)
	task.Comments = []core.Comment{{ID: 1, Body: strings.Repeat("y", 1000), Author: &core.UserRef{Username: "robin"}}}
	got = agentTaskText(task, taskText{})
	if n := strings.Count(got, "é"); n == 0 || n >= parentMax/2 {
		t.Errorf("the task's own text leaves less room: %d é", n)
	}
	task.Comments = append(task.Comments, task.Comments[0], task.Comments[0], task.Comments[0])
	secs = sectionByKind(task)
	if strings.Contains(secs["parent"].Raw, "é") || secs["parent"].Key != "WP-1" || !strings.Contains(secs["parent"].Raw, "wp show WP-1") {
		t.Errorf("no room left: %+v", secs["parent"])
	}

	task.ParentText = ""
	secs = sectionByKind(task)
	if _, hasParent := secs["parent"]; hasParent || !strings.Contains(secs["head_meta"].Raw, "WP-1") || !strings.Contains(secs["head_meta"].Raw, "Epic") {
		t.Errorf("no parent text: want head_meta to name WP-1 Epic and no parent section; got parent=%+v head_meta=%+v", secs["parent"], secs["head_meta"])
	}
}

func TestCrossLine(t *testing.T) {
	d := &core.IssueDetail{Issue: &core.Issue{Key: "APP-9", Unreviewed: true}}
	if crossLine(d) != "" {
		t.Error("an ordinary task")
	}
	d.FiledFrom = &core.FiledFrom{Project: "WP", Repo: "Robin/waypoint"}
	if l := crossLine(d); !strings.Contains(l, "WP") || !strings.Contains(l, "Robin/waypoint") || !strings.Contains(l, "wp decline APP-9 -m") {
		t.Errorf("the disclaimer: %q", l)
	}
	d.FiledFrom.Here = true
	if crossLine(d) != "" {
		t.Error("the filer's side is told it filed it, not to decline it")
	}
	d.FiledFrom.Here, d.Unreviewed = false, false
	if crossLine(d) != "" {
		t.Error("a person reviewed it: it stands")
	}
	at := time.Now()
	d.FiledFrom.DeclinedAt, d.FiledFrom.DeclinedBy, d.FiledFrom.Declined = &at, "anthropic/claude-opus-5-5", "no UI\nhere"
	if l := crossLine(d); !strings.Contains(l, "Declined") || !strings.Contains(l, "WP") || !strings.Contains(l, "no UI here") {
		t.Errorf("the decline: %q", l)
	}
}

// WP-545, WP-804: linked tasks and the ones a task's text names are one list
// after its sub-tasks, a title and status each.
func TestAgentTaskTextRelated(t *testing.T) {
	done := time.Now().Add(-73 * time.Hour)
	d := &core.IssueDetail{Issue: &core.Issue{Key: "WP-9", Title: "T", Description: "Like WP-3.", Status: core.Status{Name: "To Do"}},
		Children:  []*core.Issue{{Key: "WP-10", Title: "Child", Status: core.Status{Name: "To Do"}}},
		Relations: []core.Relation{{Kind: "relates", Issue: core.IssueRef{Key: "WP-4", Title: "Linked"}, State: "todo", Status: "To Do"}}}
	task := &core.AgentTask{Issue: d, Named: []*core.Issue{{Key: "WP-3", Title: "Earlier", Status: core.Status{Name: "Done"}, ResolvedAt: &done}}}
	resp := agentTaskSectionsResponse(task, taskText{}, "", "")
	subIdx, relIdx := -1, -1
	var relRaw string
	for i, s := range resp.Sections {
		switch s.Kind {
		case "subtasks":
			subIdx = i
		case "related":
			relIdx = i
			relRaw = s.Raw
		}
	}
	if subIdx < 0 || relIdx < 0 || subIdx > relIdx {
		t.Fatalf("section ordering: subtasks=%d related=%d", subIdx, relIdx)
	}
	for _, want := range []string{"WP-4", "Linked", "To Do", "WP-3", "Earlier", "Done", "3d", "wp show"} {
		if !strings.Contains(relRaw, want) {
			t.Errorf("related section missing %q:\n%s", want, relRaw)
		}
	}
	d.Relations, task.Named = nil, nil
	resp = agentTaskSectionsResponse(task, taskText{}, "", "")
	for _, s := range resp.Sections {
		if s.Kind == "related" {
			t.Errorf("none related, got section: %+v", s)
		}
	}
}

func TestRelationNote(t *testing.T) {
	rels := []core.Relation{
		{Kind: "blocked_by", Issue: core.IssueRef{Key: "WP-1", Title: "A"}, Status: "To Do"},
		{Kind: "blocks", Issue: core.IssueRef{Key: "WP-2", Title: "B"}, Status: "To Do"},
	}
	got := relatedText(rels, nil, time.Now())
	for _, r := range []struct {
		rel  core.Relation
		note string
	}{
		{rels[0], "blocks this"},
		{rels[1], "waits on this"},
	} {
		var found string
		for _, line := range strings.Split(got, "\n") {
			if strings.Contains(line, r.rel.Issue.Key) {
				found = line
				break
			}
		}
		for _, want := range []string{r.rel.Issue.Key, r.rel.Issue.Title, r.rel.Status, r.note} {
			if !strings.Contains(found, want) {
				t.Errorf("relatedText line for %s missing %q:\n%s", r.rel.Issue.Key, want, got)
			}
		}
	}
	if strings.Index(got, "WP-1") > strings.Index(got, "WP-2") {
		t.Errorf("relatedText lost relation order:\n%s", got)
	}
}

func TestClipTitle(t *testing.T) {
	long := strings.Repeat("word ", 40)
	more := " Then " + strings.Repeat("carry on ", 12)
	if got := clipTitle("Fix it. Then ship it."); got != "Fix it. Then ship it." {
		t.Errorf("short stays whole: got %q", got)
	}
	const wantTitleMax = 160
	checkClipInvariants := func(name, in, got string) {
		t.Helper()
		trimmed := strings.TrimSuffix(got, "...")
		if !strings.HasSuffix(got, "...") {
			t.Errorf("%s: missing ellipsis suffix in %q", name, got)
		}
		if len(trimmed) > wantTitleMax {
			t.Errorf("%s: trimmed length %d > %d (%q)", name, len(trimmed), wantTitleMax, got)
		}
		if !strings.HasPrefix(in, trimmed) {
			t.Errorf("%s: trimmed output is not a prefix of input:\n got %q\n  in %q", name, trimmed, in)
		}
	}
	for _, c := range []struct {
		name, in string
		keep     []string
		drop     []string
		minLen   int
	}{
		{"first sentence", "I'd like a reports page to see token usage over time, per repo, per task, and how various things relate to that. For instance: tool calls, before/after a change.",
			[]string{"reports page", "relate to that"}, []string{"For instance"}, 0},
		{"keeps a question mark", "Similar to the reduce-approvals feature, can we implement any tools to help a repo determine how to reduce token usage? For instance, identifying repeated confusion.",
			[]string{"reduce token usage?"}, []string{"For instance"}, 0},
		{"abbreviation and version are no sentence end", "Waiting on small things, e.g. the wp.go flag in v0.2.1 that everyone keeps tripping over in practice, and then more of it. Second sentence here.",
			[]string{"e.g.", "v0.2.1", "more of it"}, []string{"Second sentence"}, 0},
		{"no sentence end, cut at a word", long, []string{"word..."}, nil, wantTitleMax - len("word")},
		{"list number", "1. Add a reports page that shows token usage per repo over time." + more,
			[]string{"1. Add a reports page", "over time"}, []string{"carry on"}, 0},
		{"title at the start", "Dr. Smith asked for a rebuilt runbook covering every region we run in." + more,
			[]string{"Dr. Smith", "run in"}, []string{"carry on"}, 0},
		{"dotted letters", "Rewrite the deployment runbook for the whole U.S. Army team so that every region can be rebuilt." + more,
			[]string{"U.S. Army", "rebuilt"}, []string{"carry on"}, 0},
		{"lower case carries on", "Rebuild the runbook for every region we run in. then write the migration and move them over." + more,
			[]string{"then write the migration"}, []string{"carry on"}, 0},
		{"ellipsis is no end", "Ship it to every region we run in today... Then write the migration and move them all over." + more,
			[]string{"Then write the migration"}, []string{"carry on"}, 0},
		{"etc. can end a sentence", "Clean the caches, the logs, the temporary files, the old builds, etc." + more,
			[]string{"etc..."}, []string{"carry on"}, 0},
		{"a long token isn't lost", "See " + strings.Repeat("a", 200),
			[]string{"See aaa"}, nil, wantTitleMax},
		{"only punctuation before a long token", ": " + strings.Repeat("a", 200),
			[]string{": aaa"}, nil, wantTitleMax},
	} {
		got := clipTitle(c.in)
		checkClipInvariants(c.name, c.in, got)
		if trimmed := strings.TrimSuffix(got, "..."); c.minLen > 0 && len(trimmed) < c.minLen {
			t.Errorf("%s: trimmed length %d < minLen %d (%q)", c.name, len(trimmed), c.minLen, got)
		}
		for _, k := range c.keep {
			if !strings.Contains(got, k) {
				t.Errorf("%s: missing %q in %q", c.name, k, got)
			}
		}
		for _, dr := range c.drop {
			if strings.Contains(got, dr) {
				t.Errorf("%s: should not contain %q in %q", c.name, dr, got)
			}
		}
	}
}

// WP-460: what was live when a task was written, and what is now.
func TestWrittenLine(t *testing.T) {
	created := time.Date(2026, 11, 2, 14, 5, 0, 0, time.UTC)
	now := created.Add(4*24*time.Hour + time.Hour)
	d := &core.IssueDetail{Issue: &core.Issue{Key: "WP-9", CreatedAt: created}}
	if l := writtenLine(d, false, now); l != "" {
		t.Errorf("nothing to add to wp show's dated head: %q", l)
	}
	if l := writtenLine(d, true, now); !strings.Contains(l, "4d") {
		t.Errorf("no environment: %q", l)
	}
	d.Written = &core.Written{Environment: "production", Version: "v0.52.0", Commit: "02ad6d4abcdef",
		LiveVersion: "v0.58.6", LiveCommit: "39468e2abcdef", Releases: 41}
	for name, withAge := range map[string]bool{"wp next": true, "wp show": false} {
		l := writtenLine(d, withAge, now)
		for _, want := range []string{"production", "v0.52.0", "02ad6d4", "v0.58.6", "39468e2", "41 releases"} {
			if !strings.Contains(l, want) {
				t.Errorf("%s missing %q: %q", name, want, l)
			}
		}
		if strings.Contains(l, "4d") != withAge {
			t.Errorf("%s withAge=%v: %q", name, withAge, l)
		}
	}
	d.Written = &core.Written{Environment: "production", Commit: "02ad6d4abcdef", LiveCommit: "02ad6d4abcdef"}
	if l := writtenLine(d, false, now); !strings.Contains(l, "production") || !strings.Contains(l, "02ad6d4") || !strings.Contains(l, "still") {
		t.Errorf("unchanged, commits only: %q", l)
	}
	d.Written = &core.Written{Version: "v0.52.0"}
	if l := writtenLine(d, false, now); !strings.Contains(l, "v0.52.0") || strings.Contains(l, "production") {
		t.Errorf("its environment deleted: %q", l)
	}
}

// WP-770: the answer offers a way to decline only a task that may need it.
func TestTaskClosingOffersDeclineWhenWarranted(t *testing.T) {
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	robin := &core.UserRef{ID: 1, DisplayName: "Robin"}
	fresh := func() *core.IssueDetail {
		return &core.IssueDetail{Issue: &core.Issue{Key: "WP-7", CreatedAt: now.Add(-time.Hour)}}
	}
	const holdCmd = "wp hold WP-7 -m"
	if got := taskClosing(fresh(), taskText{}, now); strings.Contains(got, holdCmd) {
		t.Errorf("a recent person's task: %s", got)
	}
	for name, c := range map[string]struct {
		set  func(*core.IssueDetail)
		want []string
	}{
		"releases":   {func(d *core.IssueDetail) { d.Written = &core.Written{Releases: declineReleases} }, []string{"20 releases"}},
		"age":        {func(d *core.IssueDetail) { d.CreatedAt = now.Add(-declineAge) }, []string{"14d"}},
		"unreviewed": {func(d *core.IssueDetail) { d.TextAgent, d.Unreviewed = "anthropic/claude-opus-5-5", true }, []string{"reviewed by a person"}},
		"risk":       {func(d *core.IssueDetail) { d.Risk = &core.ProvenanceRisk{Level: core.RiskHigh} }, []string{"high risk"}},
		"both": {func(d *core.IssueDetail) {
			d.Written, d.TextAgent, d.Unreviewed = &core.Written{Releases: 30}, "anthropic/claude-opus-5-5", true
		}, []string{"30 releases", "reviewed by a person"}},
	} {
		d := fresh()
		c.set(d)
		got := taskClosing(d, taskText{}, now)
		if !strings.Contains(got, holdCmd) {
			t.Errorf("%s missing %q: %s", name, holdCmd, got)
		}
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s missing %q: %s", name, w, got)
			}
		}
	}
	d := fresh()
	d.TextAgent, d.ReviewedBy = "anthropic/claude-opus-5-5", robin
	if got := taskClosing(d, taskText{}, now); strings.Contains(got, holdCmd) {
		t.Errorf("a person reviewed it: %s", got)
	}
	if got := taskClosing(fresh(), taskText{Keyless: true, ReviewFirst: true}, now); !strings.Contains(got, "`wp ship --review -m \"what you did\" --summary") || !strings.Contains(got, "--summary") || !strings.Contains(got, "wp release") {
		t.Errorf("keyless, reviewed first: %s", got)
	}
}

// WP-770: autopilot's answer says who assigned the task and drops what the
// session can't use; a person's "Goal: none" is gone too.
func TestAssignedAnswerOpensWithAutopilot(t *testing.T) {
	d := &core.IssueDetail{Issue: &core.Issue{Key: "WP-7", Title: "Fix it", CreatedAt: time.Now().Add(-time.Hour)}, Goal: &core.IssueGoal{Grounding: "person_asked"}}
	resp := agentTaskSectionsResponse(&core.AgentTask{Issue: d, Resumed: true}, taskText{Assigned: true}, "", "")
	var headTitle string
	for _, s := range resp.Sections {
		if s.Kind == "head_title" {
			headTitle = s.Raw
		}
		if s.Kind == "goal" {
			t.Errorf("unexpected goal section for nil Goal: %+v", s)
		}
	}
	if !strings.Contains(headTitle, "Autopilot") || !strings.Contains(headTitle, "WP-7") || !strings.Contains(headTitle, "Fix it") || strings.Contains(headTitle, "You already hold") {
		t.Errorf("assigned head_title: %q", headTitle)
	}
	if got := agentTaskText(&core.AgentTask{Issue: d, Resumed: true}, taskText{}); !strings.HasPrefix(got, "(You already hold") || !strings.Contains(got, "WP-7") {
		t.Errorf("not assigned: %s", got)
	}
	if got := agentTaskText(&core.AgentTask{Issue: d}, taskText{StartedBy: "Robin"}); !strings.Contains(got, "Robin") || !strings.Contains(got, "started this session") || !strings.Contains(got, "WP-7") {
		t.Errorf("started: %s", got)
	}
}

// A plan with a story shows the story first, whose intent it is, and that
// approving the plan approved only the story (WP-190).
func TestPageTextStory(t *testing.T) {
	at := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	robin := &core.UserRef{ID: 1, Username: "robin", DisplayName: "Robin"}
	sid := int64(42)
	p := &core.Page{ID: 7, Title: "Fast boards", Category: "plan", Body: "Step one.", TextAgent: "anthropic/claude-code",
		Story: "As the owner, I want fast boards.\n\n- Smooth scrolling", StoryAgent: "waypoint/story", StoryModel: "opencode/big-pickle",
		SessionID: &sid, Prompt: &core.PagePrompt{Text: "Make boards fast", At: at, SessionID: sid}}
	got := pageText(p)
	for _, want := range []string{
		"waypoint/story",
		"opencode/big-pickle",
		"no one's intent",
		"As the owner, I want fast boards.",
		"- Smooth scrolling",
		"session #42",
		"Make boards fast",
		"anthropic/claude-code",
		"only the story",
		"Step one.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("suggested story: missing %q in\n%s", want, got)
		}
	}
	if strings.Index(got, "Story (") > strings.Index(got, "Step one.") {
		t.Error("the story should come before the plan")
	}

	p.StoryAgent, p.StoryBy, p.StoryAt, p.ReviewedBy, p.ReviewedAt, p.StoryStale, p.Prompt = "", robin, &at, robin, &at, true, nil
	if got = pageText(p); strings.Contains(got, "approved its story") {
		t.Errorf("a line-by-line review read as a story's:\n%s", got)
	}

	p.ReviewedOnStory = true
	got = pageText(p)
	for _, want := range []string{
		"anthropic/claude-code",
		"Robin approved its story",
		"not its text",
		"Robin's intent",
		"(The plan changed after this story was written or kept.)",
		"session #42",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("kept story: missing %q in\n%s", want, got)
		}
	}
}

// WP-1035: the goal line gains the parent goals the task's arm shows, on
// its own line; the goal arm prints today's line alone.
func TestGoalLineChain(t *testing.T) {
	goal := &core.KItem{Type: core.KDesign, Kind: "goal", ID: 2, Title: "buttons have a consistent style"}
	d := &core.IssueDetail{Issue: &core.Issue{Key: "WP-7"}, Goal: &core.IssueGoal{Grounding: "person_asked", Goal: goal}}
	plain := goalLine(d)
	if !strings.Contains(plain, "goal #2") || !strings.Contains(plain, goal.Title) || strings.Count(plain, "\n") != 1 || strings.Contains(plain, "under") {
		t.Errorf("goal arm: %q", plain)
	}
	d.Goal.Chain = []core.GoalStep{{ID: 1, Title: "The UI is intuitive"}}
	got := goalLine(d)
	if !strings.HasPrefix(got, plain) || !strings.Contains(got, "goal #1") || !strings.Contains(got, "The UI is intuitive") || strings.Count(got, "\n") != 2 {
		t.Errorf("chain: %q", got)
	}
	d.Goal.Chain = []core.GoalStep{{ID: 3, Title: "Near…", Clipped: true}, {ID: 1, Title: "Far"}}
	d.Goal.Above = 2
	got = goalLine(d)
	for _, want := range []string{"goal #3", "Near…", "goal #1", "Far", "2 more", "wp goals"} {
		if !strings.Contains(got, want) {
			t.Errorf("above missing %q: %q", want, got)
		}
	}
	d.Goal.Chain = nil
	d.Goal.Above = 2
	if got := goalLine(d); !strings.Contains(got, "2 parent goals") || !strings.Contains(got, "wp goals") {
		t.Errorf("all left out: %q", got)
	}
	d.Goal.Above = 1
	if got := goalLine(d); !strings.Contains(got, "1 parent goal") || !strings.Contains(got, "wp goals") {
		t.Errorf("one left out: %q", got)
	}
	d.Goal.Goal = nil
	if got := goalLine(d); got != "" {
		t.Errorf("no goal: %q", got)
	}
}

// A relation Waypoint inferred from a rewrite says so in wp show, with what
// it saw; one someone chose doesn't (WP-1370).
func TestIssueTextShowsAnInferredRelationsNote(t *testing.T) {
	d := &core.IssueDetail{Issue: &core.Issue{Key: "WP-9", Title: "T", Status: core.Status{Name: "To Do"}},
		Relations: []core.Relation{
			{Kind: "relates", Issue: core.IssueRef{Key: "WP-4", Title: "Earlier"}, State: "done", Basis: "inferred", Found: "rewrite", Note: "replaces 181 lines from PR 413, 96% of the lines it replaces"},
			{Kind: "follows", Issue: core.IssueRef{Key: "WP-5", Title: "Chosen"}, State: "done", Basis: "agent"}}}
	got := issueText(d, nil)
	for _, want := range []string{"WP-4", "Earlier", "done", "inferred by Waypoint", "replaces 181 lines from PR 413, 96% of the lines it replaces"} {
		if !strings.Contains(got, want) {
			t.Errorf("relations missing %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "inferred by Waypoint") != 1 {
		t.Errorf("relations should mark only the inferred relation:\n%s", got)
	}
}

// The release hash says a person read the text it covers, so only wp show
// with every comment loaded prints it; the task answer, which clips the
// description and comments, points at wp show instead (WP-1361, 2900.2).
func TestSafetyReleaseHashOnlyBesideAllTheText(t *testing.T) {
	d := &core.IssueDetail{Issue: &core.Issue{Key: "WP-7", Title: "T", Status: core.Status{Name: "To Do"},
		Description: strings.Repeat("x", 5000)},
		Safety: &core.TaskSafety{Verdict: core.SafetyHold, Reason: "runs a script", Hash: "abc123"}}
	const cmd = "wp safety release WP-7 --hash abc123"
	if got := issueText(d, []core.Comment{}); !strings.Contains(got, cmd) {
		t.Errorf("wp show with its comments lacks the release command:\n%s", got)
	}
	for name, got := range map[string]string{
		"wp show without its comments": issueText(d, nil),
		"task answer":                  agentTaskText(&core.AgentTask{Issue: d}, taskText{}),
	} {
		if strings.Contains(got, "abc123") || !strings.Contains(got, "wp show WP-7") {
			t.Errorf("%s:\n%s", name, got)
		}
	}
	d.Safety.Verdict = core.SafetyPending
	if got := issueText(d, []core.Comment{}); !strings.Contains(got, cmd) {
		t.Errorf("pending screen in wp show lacks the release command:\n%s", got)
	}
}

func TestHumanPromptProvenanceInTextViews(t *testing.T) {
	at := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	hp := &core.HumanPrompt{
		ID:        9,
		SessionID: 42,
		By:        &core.UserRef{ID: 1, Username: "robin", DisplayName: "Robin"},
		Harness:   "antigravity",
		Origin:    core.PromptOriginInteractiveHook,
		Text:      "Auto-arm eligible own-repo PRs once automated reviews pass.",
		At:        at,
	}
	d := &core.IssueDetail{
		Issue:       &core.Issue{Key: "WP-2352", Title: "Carry human prompt provenance", Status: core.Status{Name: "To Do"}},
		HumanPrompt: hp,
	}
	comments := []core.Comment{
		{
			ID:          6372,
			Author:      &core.UserRef{ID: 1, Username: "robin", DisplayName: "Robin"},
			Agent:       "google/antigravity",
			Unreviewed:  true,
			Body:        "Updated scope per Robin.",
			CreatedAt:   at,
			HumanPrompt: hp,
		},
	}
	got := issueText(d, comments)
	for _, want := range []string{"Verified human prompt", "Robin", "session #42", "2026-12-13 15:00", hp.Text} {
		if !strings.Contains(got, want) {
			t.Errorf("issueText missing human prompt token %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "Verified human prompt") != 2 {
		t.Errorf("expected both issue and comment human prompt lines:\n%s", got)
	}

	hidden := *hp
	hidden.Text = ""
	hidden.TextHidden = true
	d.HumanPrompt = &hidden
	gotHidden := issueText(d, nil)
	if !strings.Contains(gotHidden, "prompt text shown to its person, admins and the project's editors") || strings.Contains(gotHidden, hp.Text) {
		t.Errorf("issueText did not mask hidden prompt:\n%s", gotHidden)
	}

	dn := &core.DesignNote{
		ID:           10,
		Kind:         "decision",
		Status:       "active",
		Title:        "Auto-arm policy",
		CreatedAgent: "google/antigravity",
		CreatedAt:    at,
		UpdatedAt:    at,
		HumanPrompt:  hp,
	}
	gotDN := designNoteText(dn)
	for _, want := range []string{"Verified human prompt", "Robin", "session #42", "2026-12-13 15:00"} {
		if !strings.Contains(gotDN, want) {
			t.Errorf("designNoteText missing human prompt token %q:\n%s", want, gotDN)
		}
	}
}

// TestAgentTaskSectionsParityAndIsolation proves that agentTaskSections is the
// single source of truth for agentTaskText (concatenation equals agentTaskText
// verbatim) and keeps prose headings inside descriptions, parent text, and
// multi-paragraph objective judge criteria isolated in their exact sections.
func TestAgentTaskSectionsParityAndIsolation(t *testing.T) {
	now := time.Now().UTC()
	d := &core.IssueDetail{
		Issue: &core.Issue{
			Key:         "WP-50",
			Title:       "Structured sections test",
			Description: "Design: fake prose.\n\n## Deliverable: Fake stage in desc\nBody tail.",
			Status:      core.Status{Name: "In Progress"},
			Parent:      &core.IssueRef{Key: "WP-1", Title: "Parent Epic"},
			CreatedAt:   now,
		},
		Goal: &core.IssueGoal{
			Grounding: "person_asked",
			Goal:      &core.KItem{Type: core.KDesign, Kind: "goal", ID: 7, Title: "Stay fast"},
		},
		Objective: &core.Objective{
			Key:     "WP-50",
			State:   core.ObjectiveActive,
			Round:   1,
			Summary: "Keep sections structured",
			Judge:   "First judge paragraph.\n\nSecond judge paragraph.",
		},
		Children: []*core.Issue{{Key: "WP-51", Title: "Sub one", Status: core.Status{Name: "To Do"}}},
		Relations: []core.Relation{{
			Kind:   "relates",
			Issue:  core.IssueRef{Key: "WP-52", Title: "Rel one"},
			Status: "To Do",
		}},
		Pages: []core.PageRef{{ID: 3, Title: "Plan", Category: "plan"}},
	}
	task := &core.AgentTask{
		Issue:       d,
		ParentText:  "Parent intro.\n\n## Deliverable: Rollout\nParent prose tail.",
		StagePrompt: "## Stage 1/2: Real stage\nReal stage instructions.\n",
		Comments:    []core.Comment{{ID: 1, Body: "First comment", CreatedAt: now}},
		Design:      []core.DesignRef{{ID: 9, Title: "ADR nine", Kind: "decision", Approved: true}},
		Nearby:      []core.GraphHit{{Ref: "WP-53", Title: "Nearby work"}},
		Related:     []*core.Issue{{Key: "WP-54", Title: "Batch buddy", Status: core.Status{Name: "In Progress"}}},
	}

	resp := agentTaskSectionsResponse(task, taskText{}, "\n1 answered request: wp request ls --answered\n  [REQ-1] Use structured sections.\n", "Note: claimed anyway.")
	var joined strings.Builder
	byKind := map[string]TaskSection{}
	for _, s := range resp.Sections {
		if s.Kind != "warnings" {
			joined.WriteString(s.Raw)
		}
		byKind[s.Kind] = s
	}
	if resp.Closing != "" {
		joined.WriteString("\n" + resp.Closing + "\n")
	}
	want := agentTaskText(task, taskText{})
	if joined.String() != want {
		t.Errorf("agentTaskSections concatenation != agentTaskText:\ngot:\n%s\nwant:\n%s", joined.String(), want)
	}
	if !strings.Contains(byKind["head_meta"].Raw, "Second judge paragraph.") {
		t.Errorf("objective multi-paragraph judge escaped head_meta: %q", byKind["head_meta"].Raw)
	}
	if !strings.Contains(byKind["desc"].Raw, "## Deliverable: Fake stage in desc") {
		t.Errorf("desc prose heading escaped desc: %q", byKind["desc"].Raw)
	}
	if !strings.Contains(byKind["parent"].Raw, "## Deliverable: Rollout") || byKind["parent"].Key != "WP-1" || byKind["parent"].Compact == "" {
		t.Errorf("parent section malformed: %+v", byKind["parent"])
	}
	if !strings.Contains(byKind["stage"].Raw, "Real stage instructions.") || strings.Contains(byKind["stage"].Raw, "Parent prose tail.") {
		t.Errorf("stage section mixed with parent prose: %q", byKind["stage"].Raw)
	}
	if !strings.Contains(byKind["warnings"].Raw, "[REQ-1] Use structured sections.") || !strings.Contains(byKind["warnings"].Raw, "Note: claimed anyway.") {
		t.Errorf("warnings section missing multi-line answered request or session warning: %q", byKind["warnings"].Raw)
	}
	if len(resp.Keys) != 2 || resp.Keys[0] != "WP-50" || resp.Keys[1] != "WP-54" {
		t.Errorf("resp.Keys = %v, want [WP-50 WP-54]", resp.Keys)
	}
}
