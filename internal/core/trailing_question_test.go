package core

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestTrailingQuestion(t *testing.T) {
	long := strings.Repeat("Background sentence that goes on. ", 40)
	cases := []struct {
		name, msg, title string
	}{
		{"question mark", "Fixed the matcher. The depot's pin is 1.7 m outside the Admin Building. Should a pin with no containing building fall back to the nearest one within 5 m?",
			"Should a pin with no containing building fall back to the nearest one within 5 m?"},
		{"your call", "Both PRs are green.\n\n**Your call:** releasing Quarry 0.3.17 so news caching reaches production.",
			"Your call: releasing Quarry 0.3.17 so news caching reaches production."},
		{"want me to", "Found 3 follow-ups.\n\nWant me to file these as tasks?", "Want me to file these as tasks?"},
		{"phrase without mark", "Tests pass. I can squash the migrations now. Let me know whether to squash them.", "Let me know whether to squash them."},
		{"do you want", "The cache is warm. Do you want it cleared before the run", "Do you want it cleared before the run"},
		{"bullet question", "Open points:\n\n- Which database should the runner use?", "Which database should the runner use?"},
		{"decision phrase mid", "Needs your decision on the schema. I'll wait.", "Needs your decision on the schema."},
		{"question after code", "```\nrun this?\n```\n\nShall I run it?", "Shall I run it?"},
		{"bold question", "Merged.\n\n**Should I also delete the branch?**", "Should I also delete the branch?"},
		{"tail only", long + "Should I go on?", "Should I go on?"},

		{"done", "Done. All tests pass.", ""},
		{"url query", "See https://example.com/search?q=foo for the report.", ""},
		{"url query end", "The report is at https://example.com/search?q=foo", ""},
		{"code question", "Changed the check:\n\n```go\nif x == nil { // is it nil?\n```\n", ""},
		{"inline code", "Renamed the flag from `--why?` to `--reason`.", ""},
		{"quoted from user", "> Should I merge it?\n\nMerged it, as you asked.", ""},
		{"quoted inline", `You asked "should I rebase?" and I did. The branch is rebased.`, ""},
		{"heading", "What changed:", ""},
		{"heading bold", "Summary\n\n**What changed?**\n\n- Added the detector.\n- Added tests.", ""},
		{"answered itself", "Why did it fail? The cache was stale. Fixed in 3 lines.", ""},
		{"courtesy", "All green. Let me know if you hit any problems.", ""},
		{"empty", "   ", ""},
		{"inline code kept", "Done.\n\nWant me to start on `map-page.ts`?", "Want me to start on `map-page.ts`?"},
		{"question then status", "Should I push the branch?\n\n**Still running:**\n\n- the path fixes;\n- Forgejo CI.", "Should I push the branch?"},
		{"question then waiting", "Where does it run? Once I know, I'll build it.", "Where does it run?"},
		{"imperative", "Merged.\n\nApprove the retry of (1), or tell me to skip it.\n\nIn flight: #16 and #19.", "Approve the retry of (1), or tell me to skip it."},
		{"waiting list", "All green.\n\nStill waiting on you:\n\n- the go-ahead for phase 0;\n- whether to cut the release.", "Still waiting on you: the go-ahead for phase 0;"},
		{"bullets apart", "Open:\n\n1. Which database should it use?\n2. Should it retry?", "Should it retry?"},
		{"your call head", "- **Your call:** releasing Quarry 0.3.17.", "Your call: releasing Quarry 0.3.17."},
		{"waiting statement", "The only thing waiting on you is still whether to release 0.3.17.", "The only thing waiting on you is still whether to release 0.3.17."},

		{"your call statement", "I won't change permission settings myself. That's your call, and I'll leave it.", ""},
		{"your call past", "Rotating them is your call.", ""},
		{"status bullet", "- WP-80 still needs your decision on the estimator.", ""},
		{"nothing waiting", "Nothing is waiting on you. I'll start the next phase now.", ""},
		{"ui name", "Not built yet: \"PRs requesting your review\" in Waiting on you.", ""},
		{"question far above", "Should I? Yes.\n\nShipped it, PR 12 is merged.\n\nNothing else is pending.", ""},

		// A reviewer's "Confirm by settling…" is kept from filing by its turn
		// (TestStopSkipsReviewerChecklistAndSubagentTurns), not by wording:
		// wording rules here dropped deadline asks like these. Telling a
		// checklist step from an ask in a person's session is WP-2309's.
		{"confirm by deadline", "Cut-over is done. Please confirm by Friday that the old DNS record can be removed.", "Please confirm by Friday that the old DNS record can be removed."},
		{"confirm by eod", "Release candidate is built. Confirm by EOD whether to ship.", "Confirm by EOD whether to ship."},
		{"confirm with person cue", "Migration is ready.\n\nPlease confirm whether you want me to drop the legacy column.", "Please confirm whether you want me to drop the legacy column."},
		{"confirm before i", "Patch is staged. Confirm before I merge it.", "Confirm before I merge it."},
		{"confirm with me", "Diff is ready. Confirm with me before I merge.", "Confirm with me before I merge."},
		{"confirm on your end", "Deployed to staging. Please confirm on your end that staging looks right.", "Please confirm on your end that staging looks right."},
		{"confirm in thread", "Migration is ready. Please confirm in this thread whether I should drop the table.", "Please confirm in this thread whether I should drop the table."},
		{"confirm by replying", "Patch is staged. Confirm by replying yes and I'll merge.", "Confirm by replying yes and I'll merge."},
		{"confirm via ui", "Ready to roll. Confirm via the UI so I can proceed.", "Confirm via the UI so I can proceed."},
		{"please approve pr", "Checks are green. Please approve the PR.", "Please approve the PR."},
		{"please confirm schema", "Migration drafted. Please confirm the schema change is OK.", "Please confirm the schema change is OK."},
		{"please decide", "Both options work. Please decide.", "Please decide."},
		{"approve plan", "Plan is ready. Approve the plan to proceed.", "Approve the plan to proceed."},
		{"decide between", "Two designs work. Decide between A and B.", "Decide between A and B."},
		{"choose option", "Choose option A or B.", "Choose option A or B."},
		{"pick one", "Pick one: A or B.", "Pick one: A or B."},
		{"tell me how with trailing status", "Tell me how you'd like to proceed. Tests pass.", "Tell me how you'd like to proceed."},
		{"reply with trailing status", "Reply with ok to continue. CI is green.", "Reply with ok to continue."},
		{"please approve before thanks", "Done.\n\nPlease approve the PR\n\nThanks", "Please approve the PR"},
		{"pick with person cue", "Two layouts work here. Pick whichever you prefer and I'll wire it up.", "Pick whichever you prefer and I'll wire it up."},
		{"please approve then thanks", "Checks are green. Please approve the PR. Thanks!", "Please approve the PR."},
		{"please decide then status", "Please decide. Both options work.", "Please decide."},
		{"confirm before i then status", "Confirm before I merge it. CI is green.", "Confirm before I merge it."},
		{"approve plan then thanks", "Approve the plan to proceed. Thanks!", "Approve the plan to proceed."},
		{"decide between then status", "Decide between A and B. Both work.", "Decide between A and B."},
		{"pick one then recommendation", "Pick one: A or B. I lean towards B.", "Pick one: A or B."},
		{"choose with you then status", "Choose whichever you prefer. Both pass the tests.", "Choose whichever you prefer."},
		{"confirm then status with already", "Confirm before I merge it. CI already passed.", "Confirm before I merge it."},
		{"approve then status with already", "Approve the plan to proceed. The branch is already rebased.", "Approve the plan to proceed."},
		{"decide then status with already", "Decide between A and B. I already prototyped both.", "Decide between A and B."},
		{"reply with", "Ready to deploy.\n\nReply with the target environment.", "Reply with the target environment."},
		{"say the word", "I verified it locally. Say the word and I'll roll it to staging.", "Say the word and I'll roll it to staging."},

		// Status-only waiting recaps (WP-2459: WP:R-674) ask no new question.
		{"waiting unchanged recap", "The WP-2396 worker is still running. The items waiting on you are unchanged: the guard is still off, and R-672, R-671, R-670 and R-669 are open.", ""},
		{"waiting same recap", "Nothing else changed, and the items waiting on you are the same as in my earlier summary.", ""},
		{"no new waiting", "Build passed. No new items are waiting on you.", ""},
		{"waiting head unchanged", "Waiting on you: unchanged from earlier.", ""},
		{"bold waiting head unchanged", "**Waiting on you:** unchanged from earlier.", ""},
		{"open questions none", "Open questions: none.", ""},
		{"waiting has not changed", "What's waiting on you hasn't changed.", ""},
		// A genuine question after or alongside a status recap still files.
		{"unchanged then question", "The items waiting on you are unchanged. Should I start WP-2400?", "Should I start WP-2400?"},
		{"unchanged with decision phrase", "The items waiting on you are unchanged, but let me know whether to release v2.", "The items waiting on you are unchanged, but let me know whether to release v2."},
		{"no new waiting, short", "Build passed. No new items waiting on you.", ""},
		{"no changes to what waits", "Build passed. No changes to what's waiting on you.", ""},
		// What only looks like a recap still asks (audits 4700.3, 4709.2).
		{"no changes, then an ask", "No changes to the plan; still waiting on your approval to merge.", "No changes to the plan; still waiting on your approval to merge."},
		{"no new, then an ask", "No new test failures, waiting on your call.", "No new test failures, waiting on your call."},
		{"ask, then nothing else", "Still waiting on you to pick a region; nothing else is blocked.", "Still waiting on you to pick a region; nothing else is blocked."},
		{"ask, then none of the others", "Still waiting on you to approve the deploy, none of the others matter.", "Still waiting on you to approve the deploy, none of the others matter."},
		{"none of", "Waiting on you: none of the replicas can go without your approval.", "Waiting on you: none of the replicas can go without your approval."},
		{"unchanged, then an imperative", "The items waiting on you are unchanged; approve the v2 deploy.", "The items waiting on you are unchanged; approve the v2 deploy."},
		{"unchanged, but one more", "The items waiting on you are unchanged, but the deploy needs your approval too.", "The items waiting on you are unchanged, but the deploy needs your approval too."},
		{"head unchanged, then an ask", "Waiting on you: same as before, and waiting on your call for v2.", "Waiting on you: same as before, and waiting on your call for v2."},
		{"question, then unchanged", "Should I start WP-2400? The items waiting on you are unchanged.", "Should I start WP-2400?"},
		// Real asks that mention "nothing"/"none"/"no changes" in another clause must NOT be suppressed (Audit 4700.3).
		{"waiting with second-clause none", "Still waiting on you to approve the deploy; none of the others matter.", "Still waiting on you to approve the deploy; none of the others matter."},
		{"no changes then waiting", "No changes to the repo; still waiting on your decision.", "No changes to the repo; still waiting on your decision."},
		// Shared header vocabulary covers plural "Open questions:" too (Audit 4700.14).
		{"open questions plural header", "Open questions: which database backend to ship.", "Open questions: which database backend to ship."},
		// "None" and its kin answer a heading only as whole words (c10406).
		{"none is the start of a word", "Waiting on you: Name the tab.", "Waiting on you: Name the tab."},
		{"none starts nonexistent", "Waiting on you: nonexistent token in prod, please rotate it.", "Waiting on you: nonexistent token in prod, please rotate it."},
		{"n/a starts a name", "Decision needed: NAS or cloud storage.", "Decision needed: NAS or cloud storage."},
		{"nothing under the heading", "All green.\n\nOpen questions:\n- None.", ""},
		{"one thing under the heading", "All green.\n\nOpen questions:\n- None from the review.\n- Which region to ship first.", "Open questions: Which region to ship first."},
	}
	for _, c := range cases {
		got, ok := trailingQuestion(c.msg)
		if c.title == "" {
			if ok {
				t.Errorf("%s: false positive %q", c.name, got)
			}
			continue
		}
		if !ok || got != c.title {
			t.Errorf("%s: got %q, %v; want %q", c.name, got, ok, c.title)
		}
	}
	if got, _ := trailingQuestion(strings.Repeat("word ", 100) + "Should I " + strings.Repeat("really ", 60) + "go?"); len([]rune(got)) > 200 {
		t.Errorf("title not trimmed to 200: %d", len([]rune(got)))
	}
}

// The labelled corpus: 64 turn-ending messages from real sessions (their last
// 1300 characters), labelled by hand as asking a person something (ask) or
// not. Their projects, people, hosts and services are invented (WP-1184).
func TestTrailingQuestionCorpus(t *testing.T) {
	b, err := os.ReadFile("testdata/question_corpus.json")
	if err != nil {
		t.Fatal(err)
	}
	var corpus []struct{ Label, Tail string }
	if err := json.Unmarshal(b, &corpus); err != nil {
		t.Fatal(err)
	}
	var tp, fp, fn int
	for i, c := range corpus {
		_, got := trailingQuestion(c.Tail)
		switch {
		case got && c.Label == "ask":
			tp++
		case got:
			fp++
			t.Logf("false positive #%d: %.160q", i, c.Tail[max(0, len(c.Tail)-160):])
		case c.Label == "ask":
			fn++
			t.Logf("missed #%d: %.160q", i, c.Tail[max(0, len(c.Tail)-160):])
		}
	}
	precision, recall := float64(tp)/float64(max(tp+fp, 1)), float64(tp)/float64(max(tp+fn, 1))
	t.Logf("%d messages: precision %.0f%%, recall %.0f%%", len(corpus), precision*100, recall*100)
	if precision < 0.85 || recall < 0.80 {
		t.Errorf("precision %.2f (want >= 0.85), recall %.2f (want >= 0.80)", precision, recall)
	}
}
