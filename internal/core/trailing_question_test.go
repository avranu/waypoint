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

		{"wp-r-650 confirm by", "**13. Concurrent same-round duplicate helper runs.** `settleRoundSiblings` can reach `runTranscriptQualityReview` for several sibling audits in the same round. This one is plausible but not reproduced. Confirm by settling two siblings concurrently and counting runs.\n\n## Not verified\n- The `ship_transcript_test.go` tests were not run.\n- The `prAuditAtHead` interaction was not checked.", ""},
		{"confirm by with you", "This race is plausible. Confirm by settling two siblings concurrently so you see only one run.", ""},
		{"confirm with command", "The lock looks safe. Confirm with `go test -race ./internal/core`.", ""},
		{"confirm that checklist", "Fix applied.\n\n- Confirm that the migration applies cleanly on an empty database.", ""},
		{"choose checklist", "Recommendation: choose a monotonic clock.\n\nChoose a deterministic tie-breaker for equal timestamps.", ""},
		{"pick checklist", "Pick a unique key per round and check.", ""},
		{"decide checklist", "Decide whether to fail open or closed before adding another table.", ""},
		{"approve checklist", "Approve only after checking that the token scope is validated.", ""},
		{"confirm roman numeral i", "Confirm that (i) the lock is held and (ii) no duplicate row is written.", ""},
		{"confirm inline code i", "Confirm `i` is bounded by `len(s)` before indexing.", ""},
		{"confirm inline code me", "Confirm `me` is non-nil before calling the handler.", ""},
		{"imperative mid paragraph", "Approve it if you want those numbers. I already ran the dry run and shipped the fix.", ""},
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
		{"approve then went ahead", "Approve the rollout if you like. I went ahead and shipped it to staging.", ""},
		{"reply with", "Ready to deploy.\n\nReply with the target environment.", "Reply with the target environment."},
		{"say the word", "I verified it locally. Say the word and I'll roll it to staging.", "Say the word and I'll roll it to staging."},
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
