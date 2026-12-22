package core

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

// WP-2088: a review that hit deterministic size caps (a file cut to fit, files
// past the max chunk count) still carries across a merge-only push, because
// re-reviewing the exact same oversized diff drops the same files again.
func TestSizeCappedReviewCarriesOnMergeOnlyPush(t *testing.T) {
	big := func(name string, n int) string {
		return "diff --git a/" + name + " b/" + name + "\nnew file mode 100644\n--- /dev/null\n+++ b/" + name +
			"\n@@ -0,0 +1," + strconv.Itoa(n) + " @@\n" + strings.Repeat("+"+strings.Repeat("x", 99)+"\n", n)
	}
	var overflow strings.Builder
	overflow.WriteString(sampleDiff)
	for i := 1; i <= reviewMaxChunks+1; i++ {
		overflow.WriteString(big("p"+strconv.Itoa(i)+".txt", 340))
	}
	cases := map[string]string{
		"a file cut to fit":        sampleDiff + big("huge.txt", 700),
		"files past the last part": overflow.String(),
	}
	for name, diff := range cases {
		t.Run(name, func(t *testing.T) {
			pe := newPREnv(t, "github")
			pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
			pe.llm.answers["opencode/nemotron-3-ultra-free"] = `{"findings":[]}`
			pe.diffs = map[string]string{"1111111aaaa": diff, "2222222bbbb": diff}
			pe.fg.parents = map[string][]string{"2222222bbbb": {"1111111aaaa", "basebase01"}}
			pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
			pe.pullHook("opened", pr)
			if got := pe.drain(); len(got) != 1 || got[0].Status != "done" {
				t.Fatalf("first review: %+v", got)
			}
			calls := len(pe.llm.calls)
			pr.HeadSHA = "2222222bbbb"
			pe.pullHook("synchronize", pr)
			if got := pe.drain(); len(got) != 1 || got[0].Status != "skipped" || !strings.HasPrefix(got[0].Summary, carriedPrefix+"1111111") || len(pe.llm.calls) != calls {
				t.Fatalf("size-capped review was not carried: %+v, %d model calls", got, len(pe.llm.calls)-calls)
			}
			if sha, _ := carriedAt(t, pe); sha != "2222222bbbb" {
				t.Errorf("carried_sha = %q, want 2222222bbbb", sha)
			}
		})
	}
}

// WP-2088: a Waypoint merge-queue renumber commit (1 parent, recorded in
// pr_events as kind=renumbered, ext_id=renumber:<sha>) carries earlier
// reviews, waits, and audit head coverage even though filenames changed; and a
// subsequent clean base merge on top of the renumbered head also carries.
func TestRenumberPushCarriesReviewAndAudit(t *testing.T) {
	pe := newPREnv(t, "github")
	pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
	pe.llm.answers["opencode/nemotron-3-ultra-free"] = `{"findings":[]}`
	renumberedDiff := strings.ReplaceAll(sampleDiff, "app/login.go", "app/login_0228.go")
	pe.diffs = map[string]string{
		"1111111aaaa": sampleDiff,
		"2222222bbbb": renumberedDiff,
		"3333333cccc": renumberedDiff,
	}
	pe.fg.parents = map[string][]string{
		"2222222bbbb": {"1111111aaaa"},
		"3333333cccc": {"2222222bbbb", "basebase01"},
	}
	pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
	pe.pullHook("opened", pr)
	if got := pe.drain(); len(got) != 1 || got[0].Status != "done" {
		t.Fatalf("first review: %+v", got)
	}
	calls := len(pe.llm.calls)

	row := func() *PullRequest {
		p, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 5)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Record Waypoint's renumber commit for 2222222bbbb, then deliver its push webhook.
	pe.s.recordRenumber(pe.ctx, row(), "2222222bbbb", "0224.sql to 0228.sql")
	pr.HeadSHA = "2222222bbbb"
	pe.pullHook("synchronize", pr)
	got := pe.drain()
	if len(got) != 1 || got[0].Status != "skipped" || !strings.HasPrefix(got[0].Summary, carriedPrefix+"1111111") {
		t.Fatalf("renumber push was not carried: %+v", got)
	}
	if len(pe.llm.calls) != calls {
		t.Errorf("renumber push called a model: %v", pe.llm.calls[calls:])
	}
	heads, err := pe.s.sameChangeHeads(pe.ctx, row())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(heads, "1111111aaaa") || !slices.Contains(heads, "2222222bbbb") {
		t.Errorf("sameChangeHeads after renumber = %v, want both 1111111aaaa and 2222222bbbb", heads)
	}

	// A clean base merge on top of the renumbered head also carries.
	pr.HeadSHA = "3333333cccc"
	pe.pullHook("synchronize", pr)
	got = pe.drain()
	if len(got) != 1 || got[0].Status != "skipped" || len(pe.llm.calls) != calls {
		t.Fatalf("merge after renumber was not carried: %+v, calls=%d", got, len(pe.llm.calls)-calls)
	}
}

// WP-2088: even when the forge push webhook arrives before recordRenumber runs,
// recordRenumber retroactively copies reviewed_heads so queued reviews carry
// without calling any model.
func TestRenumberWebhookRaceStillCarriesReview(t *testing.T) {
	pe := newPREnv(t, "github")
	pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
	pe.llm.answers["opencode/nemotron-3-ultra-free"] = `{"findings":[]}`
	renumberedDiff := strings.ReplaceAll(sampleDiff, "app/login.go", "app/0228_login.go")
	pe.diffs = map[string]string{"1111111aaaa": sampleDiff, "2222222bbbb": renumberedDiff, "3333333cccc": renumberedDiff}
	pe.fg.parents = map[string][]string{"2222222bbbb": {"1111111aaaa"}, "3333333cccc": {"2222222bbbb", "basebase01"}}

	pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
	pe.pullHook("opened", pr)
	if got := pe.drain(); len(got) != 1 || got[0].Status != "done" {
		t.Fatalf("first review: %+v", got)
	}
	prevRow, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 5)
	if err != nil {
		t.Fatal(err)
	}
	calls := len(pe.llm.calls)

	// Webhook arrives BEFORE recordRenumber.
	pr.HeadSHA = "2222222bbbb"
	pe.pullHook("synchronize", pr)
	pe.s.recordRenumber(pe.ctx, prevRow, "2222222bbbb", "0224.sql to 0228.sql")
	got := pe.drain()
	if len(got) != 1 || got[0].Status != "skipped" || !strings.HasPrefix(got[0].Summary, carriedPrefix+"1111111") {
		t.Fatalf("raced renumber push was not carried: %+v", got)
	}
	if len(pe.llm.calls) != calls {
		t.Errorf("raced renumber push called a model: %v", pe.llm.calls[calls:])
	}
	// The carried head has the renumbered diff's hash, however the webhook
	// and recordRenumber interleaved (c7918), so a clean base merge on top of
	// it carries too.
	var hash string
	if err := pe.s.db.R.QueryRow(`SELECT diff_hash FROM reviewed_heads WHERE head_sha = '2222222bbbb' AND carried = 1 LIMIT 1`).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if want := udiff.ChangeHash(renumberedDiff); hash != want {
		t.Errorf("raced renumber carried diff_hash %q, want %q", hash, want)
	}
	pr.HeadSHA = "3333333cccc"
	pe.pullHook("synchronize", pr)
	if got := pe.drain(); len(got) != 1 || got[0].Status != "skipped" || len(pe.llm.calls) != calls {
		t.Fatalf("merge after a raced renumber was not carried: %+v, calls=%d", got, len(pe.llm.calls)-calls)
	}
}

// WP-2088: a project with no review automation rules still carries audits across
// clean base-merge pushes once noteAuditHeadDiff records the head's diff hash.
func TestBaseMergeCarriesAuditWithoutReviewRules(t *testing.T) {
	pe := newPREnv(t, "github")
	if _, err := pe.s.db.W.Exec(`DELETE FROM automations`); err != nil {
		t.Fatal(err)
	}
	pe.diffs = map[string]string{"1111111aaaa": sampleDiff, "2222222bbbb": sampleDiff}
	pe.fg.parents = map[string][]string{"2222222bbbb": {"1111111aaaa", "basebase01"}}

	pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
	pe.pullHook("opened", pr)
	row, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 5)
	if err != nil {
		t.Fatal(err)
	}
	pe.s.noteAuditHeadDiff(pe.ctx, row)

	pr.HeadSHA = "2222222bbbb"
	pe.pullHook("synchronize", pr)
	after, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 5)
	if err != nil {
		t.Fatal(err)
	}
	if after.carriedSHA != "2222222bbbb" || after.contentHeadSHA() != "1111111aaaa" {
		t.Fatalf("base merge without review rules did not carry: carried=%q content=%q", after.carriedSHA, after.contentHeadSHA())
	}
	heads, err := pe.s.sameChangeHeads(pe.ctx, after)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(heads, "1111111aaaa") || !slices.Contains(heads, "2222222bbbb") {
		t.Errorf("sameChangeHeads = %v, want both heads", heads)
	}
}

// WP-1808: a review whose findings failed to save is not carried: they aren't
// in the gate, and the merge-only push after it is reviewed, finding them
// again. One whose findings saved is carried.
func TestUnsavedFindingsAreNotCarried(t *testing.T) {
	for name, fail := range map[string]bool{"saved": false, "save failed": true} {
		t.Run(name, func(t *testing.T) {
			pe := newPREnv(t, "github")
			finding := `{"findings":[{"file":"app/login.go","line":21,"severity":"medium","claim":"The nil check is inverted.","suggestion":""}]}`
			pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = finding
			pe.llm.answers["opencode/nemotron-3-ultra-free"] = finding
			pe.diffs = map[string]string{"1111111aaaa": sampleDiff, "2222222bbbb": sampleDiff}
			pe.fg.parents = map[string][]string{"2222222bbbb": {"1111111aaaa", "basebase01"}}
			if fail {
				if _, err := pe.s.db.W.ExecContext(pe.ctx, `CREATE TRIGGER no_findings BEFORE INSERT ON bot_findings
					BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
					t.Fatal(err)
				}
			}
			pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
			pe.pullHook("opened", pr)
			if got := pe.drain(); len(got) != 1 || got[0].Status != "done" {
				t.Fatalf("first review: %+v", got)
			}
			var n int
			if err := pe.s.db.R.QueryRow(`SELECT count(*) FROM reviewed_heads WHERE head_sha = '1111111aaaa'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if want := map[bool]int{false: 1, true: 0}[fail]; n != want {
				t.Fatalf("reviewed_heads rows for the first head = %d, want %d", n, want)
			}
			calls := len(pe.llm.calls)
			pr.HeadSHA = "2222222bbbb"
			pe.pullHook("synchronize", pr)
			got := pe.drain()
			if len(got) != 1 {
				t.Fatalf("merge-only push: %+v", got)
			}
			carried := got[0].Status == "skipped" && strings.HasPrefix(got[0].Summary, carriedPrefix)
			if carried == fail || (len(pe.llm.calls) == calls) == fail {
				t.Errorf("merge-only push: %+v, %d model calls; want carried = %v", got[0], len(pe.llm.calls)-calls, !fail)
			}
		})
	}
}

func TestReviewedWhole(t *testing.T) {
	for name, c := range map[string]struct {
		o    reviewOutcome
		want bool
	}{
		"all of it":          {reviewOutcome{}, true},
		"noise left out":     {reviewOutcome{noise: 2}, true},
		"size-cap dropped":   {reviewOutcome{dropped: []string{"a.go"}}, true},
		"size-cap file cut":  {reviewOutcome{cut: true}, true},
		"chunk model failed": {reviewOutcome{failedChunks: 1, dropped: []string{"a.go"}}, false},
		"an answer cut off":  {reviewOutcome{salvagedAnswers: 1}, false},
		"findings not saved": {reviewOutcome{unsaved: true}, false},
	} {
		if got := reviewedWhole(c.o); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// WP-1808: a push of the same diff carries the review, its sign-off and its
// waits; a different diff is reviewed; a failed review is not carried.
func TestMergeOnlyPushCarriesReview(t *testing.T) {
	pe := newPREnv(t, "github")
	pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
	pe.llm.answers["opencode/nemotron-3-ultra-free"] = `{"findings":[]}`
	pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
	pe.pullHook("opened", pr)
	first := pe.drain()
	if len(first) != 1 || first[0].Status != "done" {
		t.Fatalf("first review: %+v", first)
	}
	calls := len(pe.llm.calls)
	row := func() *PullRequest {
		p, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 5)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	since := row().contentSince()

	// A merge-only push: same diff, new head.
	pe.diffs = map[string]string{"2222222bbbb": sampleDiff, "3333333cccc": sampleDiff}
	pe.fg.parents = map[string][]string{
		"2222222bbbb": {"1111111aaaa", "basebase01"}, "3333333cccc": {"2222222bbbb", "basebase02"},
		"4444444dddd": {"3333333cccc", "basebase03"}, "6666666ffff": {"5555555eeee", "basebase04"},
		"7777777gggg": {"basebase05", "6666666ffff"}, "8888888hhhh": {"4444444dddd"},
	}
	pe.setClock(pe.clockNow().Add(10 * time.Minute))
	pr.HeadSHA = "2222222bbbb"
	pe.pullHook("synchronize", pr)
	got := pe.drain()
	if len(got) != 1 || got[0].Status != "skipped" || !strings.HasPrefix(got[0].Summary, carriedPrefix+"1111111") || !strings.Contains(got[0].Summary, signedOffSummary) {
		t.Fatalf("merge-only push: %+v", got)
	}
	if len(pe.llm.calls) != calls {
		t.Errorf("a merge-only push called a model: %v", pe.llm.calls[calls:])
	}
	p := row()
	if p.contentHeadSHA() != "1111111aaaa" || p.contentSince() == nil || !p.contentSince().Equal(*since) {
		t.Errorf("waits count from %v (%s), want %v", p.contentSince(), p.contentHeadSHA(), since)
	}
	if p.headAt == nil || !p.headAt.After(*since) {
		t.Errorf("head_at must move with the head: %v", p.headAt)
	}
	if state, _, _, _, err := pe.s.computeGate(pe.ctx, p, "high"); err != nil || state != GateSuccess {
		t.Errorf("gate = %q %v, want passed", state, err)
	}
	// Chains: another merge-only push carries from the carried head.
	pr.HeadSHA = "3333333cccc"
	pe.pullHook("synchronize", pr)
	got = pe.drain()
	if len(got) != 1 || got[0].Status != "skipped" || row().contentHeadSHA() != "1111111aaaa" {
		t.Fatalf("second merge-only push: %+v, content head %s", got, row().contentHeadSHA())
	}

	// A different diff is reviewed, and its waits start over.
	pr.HeadSHA = "4444444dddd"
	pe.diffs["4444444dddd"] = diffPlus("two.txt")
	pe.pullHook("synchronize", pr)
	got = pe.drain()
	if len(got) != 1 || got[0].Status != "done" || row().contentHeadSHA() != "4444444dddd" {
		t.Fatalf("changed push: %+v", got)
	}

	// A review that failed is not carried.
	for m := range pe.llm.answers {
		pe.llm.answers[m] = "!timeout"
	}
	pr.HeadSHA = "5555555eeee"
	pe.diffs["5555555eeee"] = diffPlus("three.txt")
	pe.pullHook("synchronize", pr)
	if got = pe.drainDown(); len(got) != 1 || got[0].Status != "failed" {
		t.Fatalf("failing push: %+v", got)
	}
	pr.HeadSHA = "6666666ffff"
	pe.diffs["6666666ffff"] = diffPlus("three.txt")
	pe.pullHook("synchronize", pr)
	if got = pe.drainDown(); len(got) != 1 || got[0].Status != "failed" {
		t.Fatalf("a failed review was carried: %+v", got)
	}
}

// WP-1732: comments Waypoint posted itself are not review comments, by
// recorded id or, for older ones, by the text it posts; the automation does
// not ask twice on one head.
func TestOwnCommentsAreNotReviewComments(t *testing.T) {
	be := newBabysitEnv(t)
	be.queuedDraft(7, "add-export", "7777777aaaa")
	pr := be.pr(7)
	be.s.noteOwnComment(be.ctx, pr.ID, &ForgeComment{ID: "701"}, 9, "7777777aaaa", askCodeRabbit)
	be.sg.setNotes(
		PRNote{ID: "701", Kind: "comment", Author: "waypoint-bot", Body: "Posted by Waypoint, any words", At: be.clockNow()},
		PRNote{ID: "702", Kind: "comment", Author: "waypoint-bot", Body: askCodeRabbit, At: be.clockNow()},
		PRNote{ID: "703", Kind: "comment", Author: "carol", Body: "Should exports include archived rows?", At: be.clockNow()},
	)
	if _, err := be.s.syncReviewComments(be.ctx, pr); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range be.comments() {
		if c.Kind == "comment" && !c.Gone {
			ids = append(ids, c.extID)
		}
	}
	if len(ids) != 1 || ids[0] != "703" {
		t.Errorf("comments put to rounds: %v, want only carol's 703", ids)
	}
	// One already taken in as a comment to answer, before its id was recorded,
	// leaves the list at the next sync.
	be.sg.setNotes(PRNote{ID: "704", Kind: "comment", Author: "carol", Body: "Fine by me.", At: be.clockNow()})
	if _, err := be.s.syncReviewComments(be.ctx, pr); err != nil {
		t.Fatal(err)
	}
	if be.comment("704").Gone {
		t.Fatal("704 gone before it was ours")
	}
	be.s.noteOwnComment(be.ctx, pr.ID, &ForgeComment{ID: "704"}, 0, "", "")
	if _, err := be.s.syncReviewComments(be.ctx, pr); err != nil {
		t.Fatal(err)
	}
	if !be.comment("704").Gone {
		t.Error("a comment recorded as ours after it was taken in still counts")
	}
	if asked, err := be.s.askedOnHead(be.ctx, pr.ID, 9, "7777777aaaa", askCodeRabbit); err != nil || !asked {
		t.Error("an ask on this head isn't remembered")
	}
	if asked, err := be.s.askedOnHead(be.ctx, pr.ID, 9, "8888888bbbb", askCodeRabbit); err != nil || asked {
		t.Error("an ask on another head was taken as made")
	}
}

// reviewedFirst opens PR 5 at head 1111111aaaa and lets every rule review it.
func reviewedFirst(t *testing.T, pe *prEnv) ForgePR {
	t.Helper()
	pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
	pe.llm.answers["opencode/nemotron-3-ultra-free"] = `{"findings":[]}`
	pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
	pe.pullHook("opened", pr)
	pe.settle()
	return pr
}

func carriedAt(t *testing.T, pe *prEnv) (string, string) {
	t.Helper()
	var sha, from string
	if err := pe.s.db.R.QueryRow(`SELECT carried_sha, carried_from_sha FROM pull_requests WHERE number = 5`).Scan(&sha, &from); err != nil {
		t.Fatal(err)
	}
	return sha, from
}

// WP-1808, WP-2455: only a clean base merge, single-parent rebase with
// identical ChangeHash, or Waypoint renumber carries; non-carry parent shapes
// (unknown commit, wrong-order merge, octopus, merge onto base) are reviewed,
// and a head that moves after its diff was read carries nothing.
func TestOnlyAMergeCarriesReview(t *testing.T) {
	for name, parents := range map[string][]string{
		"unknown commit":      nil,
		"merge of the other":  {"basebase01", "1111111aaaa"},
		"octopus":             {"1111111aaaa", "basebase01", "basebase02"},
		"merge onto the base": {"basebase01", "basebase02"},
	} {
		t.Run(name, func(t *testing.T) {
			pe := newPREnv(t, "github")
			pr := reviewedFirst(t, pe)
			pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
			if parents != nil {
				pe.fg.parents = map[string][]string{"2222222bbbb": parents}
			}
			calls := len(pe.llm.calls)
			pr.HeadSHA = "2222222bbbb"
			pe.pullHook("synchronize", pr)
			got := pe.settle()
			if len(got) != 1 || got[0].Status != "done" || len(pe.llm.calls) == calls {
				t.Fatalf("an equal diff without a merge: %+v, %d model calls", got, len(pe.llm.calls)-calls)
			}
			if sha, _ := carriedAt(t, pe); sha != "" {
				t.Errorf("carried_sha = %q", sha)
			}
		})
	}

	t.Run("the head moves after the diff is read", func(t *testing.T) {
		pe := newPREnv(t, "github")
		pr := reviewedFirst(t, pe)
		pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"1111111aaaa", "basebase01"}}
		pe.fg.afterDiff = func() { // the author pushes again meanwhile
			moved := pr
			moved.HeadSHA = "9999999zzzz"
			pe.fg.setPR(pe.f, "me/app", moved, sampleDiff)
		}
		pr.HeadSHA = "2222222bbbb"
		pe.pullHook("synchronize", pr)
		if sha, _ := carriedAt(t, pe); sha != "" {
			t.Errorf("carried across a head that moved: %q", sha)
		}
	})
}

// WP-2455: a single-parent rebase onto a newer base whose udiff.ChangeHash
// matches the reviewed head carries review, sign-off, contentHeadSHA/contentSince,
// and audit coverage without calling any LLM; any substantive diff change,
// base-branch retarget, or unfinished review rule prevents carry.
func TestSingleParentRebaseCarriesReview(t *testing.T) {
	t.Run("pure single-parent rebase with identical diff carries", func(t *testing.T) {
		pe := newPREnv(t, "github")
		pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
		pe.llm.answers["opencode/nemotron-3-ultra-free"] = `{"findings":[]}`
		pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", BaseRef: "main", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
		pe.pullHook("opened", pr)
		if got := pe.drain(); len(got) != 1 || got[0].Status != "done" {
			t.Fatalf("first review: %+v", got)
		}
		row := func() *PullRequest {
			p, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 5)
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
		since := row().contentSince()
		calls := len(pe.llm.calls)

		pe.setClock(pe.clockNow().Add(10 * time.Minute))
		pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"basebase01"}}
		pr.HeadSHA = "2222222bbbb"
		pe.pullHook("synchronize", pr)
		got := pe.drain()
		if len(got) != 1 || got[0].Status != "skipped" || !strings.HasPrefix(got[0].Summary, carriedPrefix+"1111111") || !strings.Contains(got[0].Summary, signedOffSummary) {
			t.Fatalf("single-parent rebase did not carry: %+v", got)
		}
		if len(pe.llm.calls) != calls {
			t.Errorf("single-parent rebase called a model: %v", pe.llm.calls[calls:])
		}
		if sha, from := carriedAt(t, pe); sha != "2222222bbbb" || from != "1111111aaaa" {
			t.Errorf("carriedAt = (%q, %q), want (2222222bbbb, 1111111aaaa)", sha, from)
		}
		p := row()
		if p.contentHeadSHA() != "1111111aaaa" || p.contentSince() == nil || !p.contentSince().Equal(*since) {
			t.Errorf("content head/since = (%s, %v), want (1111111aaaa, %v)", p.contentHeadSHA(), p.contentSince(), since)
		}
	})

	t.Run("rebase with shifted line numbers only carries", func(t *testing.T) {
		pe := newPREnv(t, "github")
		pr := reviewedFirst(t, pe)
		shifted := strings.Replace(sampleDiff, "@@ -10,4 +10,5 @@ func Login() {", "@@ -55,4 +55,5 @@ func Login() {", 1)
		pe.diffs = map[string]string{"2222222bbbb": shifted}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"basebase01"}}
		calls := len(pe.llm.calls)
		pr.HeadSHA = "2222222bbbb"
		pe.pullHook("synchronize", pr)
		got := pe.settle()
		if len(got) != 1 || got[0].Status != "skipped" || !strings.HasPrefix(got[0].Summary, carriedPrefix+"1111111") || len(pe.llm.calls) != calls {
			t.Fatalf("line-shifted rebase did not carry: %+v, calls=%d", got, len(pe.llm.calls)-calls)
		}
		if sha, _ := carriedAt(t, pe); sha != "2222222bbbb" {
			t.Errorf("carried_sha = %q, want 2222222bbbb", sha)
		}
	})

	t.Run("rebase with substantive diff change does not carry", func(t *testing.T) {
		for name, modDiff := range map[string]string{
			"conflict resolution / changed line": strings.Replace(sampleDiff, "+		return errNoUser", "+		return errUnauthorized", 1),
			"added file":                         sampleDiff + diffPlus("extra.txt"),
			"changed neighbor line":              strings.Replace(sampleDiff, " 	user := find()", " 	user := lookup()", 1),
		} {
			t.Run(name, func(t *testing.T) {
				pe := newPREnv(t, "github")
				pr := reviewedFirst(t, pe)
				pe.diffs = map[string]string{"2222222bbbb": modDiff}
				pe.fg.parents = map[string][]string{"2222222bbbb": {"basebase01"}}
				calls := len(pe.llm.calls)
				pr.HeadSHA = "2222222bbbb"
				pe.pullHook("synchronize", pr)
				got := pe.settle()
				if len(got) != 1 || got[0].Status != "done" || len(pe.llm.calls) == calls {
					t.Fatalf("changed rebase carried unexpectedly: %+v, calls=%d", got, len(pe.llm.calls)-calls)
				}
				if sha, _ := carriedAt(t, pe); sha != "" {
					t.Errorf("carried_sha = %q, want empty", sha)
				}
			})
		}
	})

	t.Run("rebase that retargets BaseRef does not carry", func(t *testing.T) {
		pe := newPREnv(t, "github")
		pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
		pe.llm.answers["opencode/nemotron-3-ultra-free"] = `{"findings":[]}`
		pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", BaseRef: "main", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
		pe.pullHook("opened", pr)
		pe.settle()

		pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"basebase01"}}
		calls := len(pe.llm.calls)
		pr.BaseRef = "release"
		pr.HeadSHA = "2222222bbbb"
		pe.pullHook("synchronize", pr)
		got := pe.settle()
		if len(got) != 1 || got[0].Status != "done" || len(pe.llm.calls) == calls {
			t.Fatalf("base-retargeted rebase carried unexpectedly: %+v, calls=%d", got, len(pe.llm.calls)-calls)
		}
		if sha, _ := carriedAt(t, pe); sha != "" {
			t.Errorf("carried_sha = %q, want empty", sha)
		}
	})

	t.Run("a plain follow-up commit on the reviewed head does not carry", func(t *testing.T) {
		pe := newPREnv(t, "github")
		pr := reviewedFirst(t, pe)
		pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"1111111aaaa"}}
		calls := len(pe.llm.calls)
		pr.HeadSHA = "2222222bbbb"
		pe.pullHook("synchronize", pr)
		got := pe.settle()
		if len(got) != 1 || got[0].Status != "done" || len(pe.llm.calls) == calls {
			t.Fatalf("a new commit on the old head carried: %+v, calls=%d", got, len(pe.llm.calls)-calls)
		}
		if sha, _ := carriedAt(t, pe); sha != "" {
			t.Errorf("carried_sha = %q, want empty", sha)
		}
	})

	t.Run("a base retarget landing after the webhook does not carry", func(t *testing.T) {
		pe := newPREnv(t, "github")
		pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
		pe.llm.answers["opencode/nemotron-3-ultra-free"] = `{"findings":[]}`
		pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", BaseRef: "main", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
		pe.pullHook("opened", pr)
		pe.settle()
		pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"basebase01"}}
		pr.HeadSHA = "2222222bbbb"
		pe.fg.afterDiff = func() { // the base is retargeted after the webhook was read
			moved := pr
			moved.BaseRef = "release"
			pe.fg.setPR(pe.f, "me/app", moved, sampleDiff)
		}
		calls := len(pe.llm.calls)
		pe.pullHook("synchronize", pr)
		got := pe.settle()
		if len(got) != 1 || got[0].Status != "done" || len(pe.llm.calls) == calls {
			t.Fatalf("a retarget after the webhook carried: %+v, calls=%d", got, len(pe.llm.calls)-calls)
		}
		if sha, _ := carriedAt(t, pe); sha != "" {
			t.Errorf("carried_sha = %q, want empty", sha)
		}
	})

	t.Run("rebase when an applicable review rule did not finish does not carry", func(t *testing.T) {
		pe := newPREnv(t, "github")
		pe.onlyRule("A", Rule{Trigger: Trigger{Event: "pr_updated"}, Actions: []Action{{Type: "review"}}})
		pe.addAuto(pe.p, "B", Rule{Trigger: Trigger{Event: "pr_updated"}, Actions: []Action{{Type: "review"}}})
		pr := reviewedFirst(t, pe)
		if _, err := pe.s.db.W.Exec(`DELETE FROM reviewed_heads WHERE automation_id = (SELECT max(automation_id) FROM reviewed_heads)`); err != nil {
			t.Fatal(err)
		}
		pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"basebase01"}}
		pr.HeadSHA = "2222222bbbb"
		pe.pullHook("synchronize", pr)
		got := pe.settle()
		if len(got) != 2 {
			t.Fatalf("runs = %d, want both rules to review: %+v", len(got), got)
		}
		for _, r := range got {
			if r.Status != "done" {
				t.Errorf("rule %v: %s %q, want done", r.AutomationID, r.Status, r.Summary)
			}
		}
		if sha, _ := carriedAt(t, pe); sha != "" {
			t.Errorf("carried_sha = %q, want empty", sha)
		}
	})

	t.Run("rebase without review rules carries audit coverage", func(t *testing.T) {
		pe := newPREnv(t, "github")
		if _, err := pe.s.db.W.Exec(`DELETE FROM automations`); err != nil {
			t.Fatal(err)
		}
		pe.diffs = map[string]string{"1111111aaaa": sampleDiff, "2222222bbbb": sampleDiff}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"basebase01"}}

		pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", BaseRef: "main", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
		pe.pullHook("opened", pr)
		row, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 5)
		if err != nil {
			t.Fatal(err)
		}
		pe.s.noteAuditHeadDiff(pe.ctx, row)

		pr.HeadSHA = "2222222bbbb"
		pe.pullHook("synchronize", pr)
		after, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 5)
		if err != nil {
			t.Fatal(err)
		}
		if after.carriedSHA != "2222222bbbb" || after.contentHeadSHA() != "1111111aaaa" {
			t.Fatalf("rebase without review rules did not carry: carried=%q content=%q", after.carriedSHA, after.contentHeadSHA())
		}
		heads, err := pe.s.sameChangeHeads(pe.ctx, after)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(heads, "1111111aaaa") || !slices.Contains(heads, "2222222bbbb") {
			t.Errorf("sameChangeHeads = %v, want both heads", heads)
		}
	})

	t.Run("ordinary single-parent follow-up commit on old head does not carry and makes no carry PRDiff call", func(t *testing.T) {
		pe := newPREnv(t, "github")
		pr := reviewedFirst(t, pe)
		pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"1111111aaaa"}}
		diffCalls := 0
		pe.fg.afterDiff = func() { diffCalls++ }
		calls := len(pe.llm.calls)

		pr.HeadSHA = "2222222bbbb"
		pe.pullHook("synchronize", pr)
		if diffCalls != 0 {
			t.Fatalf("ordinary follow-up commit triggered %d carry PRDiff call(s), want 0", diffCalls)
		}
		got := pe.settle()
		if len(got) != 1 || got[0].Status != "done" || len(pe.llm.calls) == calls {
			t.Fatalf("ordinary follow-up commit carried unexpectedly: %+v, calls=%d", got, len(pe.llm.calls)-calls)
		}
		if sha, _ := carriedAt(t, pe); sha != "" {
			t.Errorf("carried_sha = %q, want empty", sha)
		}
	})

	t.Run("rebase with empty stored diff_hash does not carry", func(t *testing.T) {
		pe := newPREnv(t, "github")
		pr := reviewedFirst(t, pe)
		if _, err := pe.s.db.W.Exec(`UPDATE reviewed_heads SET diff_hash = '' WHERE head_sha = '1111111aaaa'`); err != nil {
			t.Fatal(err)
		}
		pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"basebase01"}}
		calls := len(pe.llm.calls)
		pr.HeadSHA = "2222222bbbb"
		pe.pullHook("synchronize", pr)
		got := pe.settle()
		if len(got) != 1 || got[0].Status != "done" || len(pe.llm.calls) == calls {
			t.Fatalf("rebase with empty diff_hash carried unexpectedly: %+v, calls=%d", got, len(pe.llm.calls)-calls)
		}
		if sha, _ := carriedAt(t, pe); sha != "" {
			t.Errorf("carried_sha = %q, want empty", sha)
		}
	})

	t.Run("rebase when one of two rules has no stored diff_hash does not carry (c10467)", func(t *testing.T) {
		for _, pick := range []string{"min", "max"} {
			pe := newPREnv(t, "github")
			pe.onlyRule("A", Rule{Trigger: Trigger{Event: "pr_updated"}, Actions: []Action{{Type: "review"}}})
			pe.addAuto(pe.p, "B", Rule{Trigger: Trigger{Event: "pr_updated"}, Actions: []Action{{Type: "review"}}})
			pr := reviewedFirst(t, pe)
			if _, err := pe.s.db.W.Exec(`UPDATE reviewed_heads SET diff_hash = '' WHERE automation_id = (SELECT ` + pick + `(automation_id) FROM reviewed_heads)`); err != nil {
				t.Fatal(err)
			}
			pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
			pe.fg.parents = map[string][]string{"2222222bbbb": {"basebase01"}}
			pr.HeadSHA = "2222222bbbb"
			pe.pullHook("synchronize", pr)
			if got := pe.settle(); len(got) != 2 || got[0].Status != "done" || got[1].Status != "done" {
				t.Errorf("%s: runs = %+v, want both rules to review", pick, got)
			}
			if sha, _ := carriedAt(t, pe); sha != "" {
				t.Errorf("%s: carried_sha = %q, want empty", pick, sha)
			}
		}
	})

	t.Run("rebase when PRDiff returns error does not carry", func(t *testing.T) {
		pe := newPREnv(t, "github")
		pr := reviewedFirst(t, pe)
		pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"basebase01"}}
		pe.fg.diffErr = map[string]error{"2222222bbbb": errors.New("forge 502")}
		pr.HeadSHA = "2222222bbbb"
		pe.pullHook("synchronize", pr)
		if sha, _ := carriedAt(t, pe); sha != "" {
			t.Errorf("carried_sha = %q on PRDiff error, want empty", sha)
		}
	})

	t.Run("chained rebase onto rebase carries and preserves contentHeadSHA and contentSince", func(t *testing.T) {
		pe := newPREnv(t, "github")
		pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
		pe.llm.answers["opencode/nemotron-3-ultra-free"] = `{"findings":[]}`
		pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", BaseRef: "main", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
		pe.pullHook("opened", pr)
		if got := pe.drain(); len(got) != 1 || got[0].Status != "done" {
			t.Fatalf("first review: %+v", got)
		}
		row := func() *PullRequest {
			p, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 5)
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
		since := row().contentSince()
		calls := len(pe.llm.calls)

		pe.diffs = map[string]string{"2222222bbbb": sampleDiff, "3333333cccc": sampleDiff}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"basebase01"}, "3333333cccc": {"basebase02"}}

		pe.setClock(pe.clockNow().Add(5 * time.Minute))
		pr.HeadSHA = "2222222bbbb"
		pe.pullHook("synchronize", pr)
		if got := pe.drain(); len(got) != 1 || got[0].Status != "skipped" {
			t.Fatalf("first rebase: %+v", got)
		}

		pe.setClock(pe.clockNow().Add(5 * time.Minute))
		pr.HeadSHA = "3333333cccc"
		pe.pullHook("synchronize", pr)
		got := pe.drain()
		if len(got) != 1 || got[0].Status != "skipped" || !strings.HasPrefix(got[0].Summary, carriedPrefix+"2222222") || len(pe.llm.calls) != calls {
			t.Fatalf("chained rebase did not carry: %+v, calls=%d", got, len(pe.llm.calls)-calls)
		}
		p := row()
		if p.carriedSHA != "3333333cccc" || p.contentHeadSHA() != "1111111aaaa" || p.contentSince() == nil || !p.contentSince().Equal(*since) {
			t.Errorf("chained rebase state: carried=%q content=%q since=%v, want (3333333cccc, 1111111aaaa, %v)", p.carriedSHA, p.contentHeadSHA(), p.contentSince(), since)
		}
	})

	t.Run("live GetPR BaseRef retarget between diff read and verification does not carry", func(t *testing.T) {
		pe := newPREnv(t, "github")
		pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
		pe.llm.answers["opencode/nemotron-3-ultra-free"] = `{"findings":[]}`
		pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", BaseRef: "main", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
		pe.pullHook("opened", pr)
		pe.settle()

		pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"basebase01"}}
		pe.fg.afterDiff = func() {
			retargeted := pr
			retargeted.HeadSHA = "2222222bbbb"
			retargeted.BaseRef = "release"
			pe.fg.setPR(pe.f, "me/app", retargeted, sampleDiff)
		}
		calls := len(pe.llm.calls)
		pr.HeadSHA = "2222222bbbb"
		pe.pullHook("synchronize", pr)
		got := pe.settle()
		if len(got) != 1 || got[0].Status != "done" || len(pe.llm.calls) == calls {
			t.Fatalf("post-diff retargeted rebase carried unexpectedly: %+v, calls=%d", got, len(pe.llm.calls)-calls)
		}
		if sha, _ := carriedAt(t, pe); sha != "" {
			t.Errorf("carried_sha = %q, want empty", sha)
		}
	})
}

// WP-1808: the review rules are told apart. One rule's review that never
// finished is not made up by another's: every rule reviews the new head and
// the gate is not passed by a carry.
func TestCarryNeedsEveryRule(t *testing.T) {
	pe := newPREnv(t, "github")
	pe.onlyRule("A", Rule{Trigger: Trigger{Event: "pr_updated"}, Actions: []Action{{Type: "review"}}})
	pe.addAuto(pe.p, "B", Rule{Trigger: Trigger{Event: "pr_updated"}, Actions: []Action{{Type: "review"}}})
	pr := reviewedFirst(t, pe)
	var n int
	if err := pe.s.db.R.QueryRow(`SELECT count(DISTINCT automation_id) FROM reviewed_heads`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("rules with a reviewed head: %d (%v)", n, err)
	}
	// B's review of the first head didn't finish.
	if _, err := pe.s.db.W.Exec(`DELETE FROM reviewed_heads WHERE automation_id = (SELECT max(automation_id) FROM reviewed_heads)`); err != nil {
		t.Fatal(err)
	}
	pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
	pe.fg.parents = map[string][]string{"2222222bbbb": {"1111111aaaa", "basebase01"}}
	pr.HeadSHA = "2222222bbbb"
	pe.pullHook("synchronize", pr)
	got := pe.settle()
	if len(got) != 2 {
		t.Fatalf("runs = %d, want both rules to review: %+v", len(got), got)
	}
	for _, r := range got {
		if r.Status != "done" {
			t.Errorf("rule %v: %s %q, want a review of its own", r.AutomationID, r.Status, r.Summary)
		}
	}
	if sha, _ := carriedAt(t, pe); sha != "" {
		t.Errorf("carried_sha = %q", sha)
	}
}

// WP-1808: a carry is forgotten when the head changes without one, so a force
// push back to the carried head doesn't bring it back.
func TestCarryIsClearedByAnotherHead(t *testing.T) {
	pe := newPREnv(t, "github")
	pr := reviewedFirst(t, pe)
	pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
	pe.fg.parents = map[string][]string{"2222222bbbb": {"1111111aaaa", "basebase01"}}
	pr.HeadSHA = "2222222bbbb"
	pe.pullHook("synchronize", pr)
	pe.settle()
	if sha, from := carriedAt(t, pe); sha != "2222222bbbb" || from != "1111111aaaa" {
		t.Fatalf("carried = %q from %q", sha, from)
	}
	pr.HeadSHA = "3333333cccc" // a new change
	pe.pullHook("synchronize", pr)
	pe.settle()
	if sha, from := carriedAt(t, pe); sha != "" || from != "" {
		t.Errorf("carried = %q from %q after a head without a carry", sha, from)
	}
	pr.HeadSHA = "2222222bbbb" // forced back
	pe.pullHook("synchronize", pr)
	pe.settle()
	var p *PullRequest
	p, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 5)
	if err != nil {
		t.Fatal(err)
	}
	if p.contentHeadSHA() != "2222222bbbb" {
		t.Errorf("content head = %s, a carry came back", p.contentHeadSHA())
	}
}

// WP-1732: only "Ask CodeRabbit to review" is held to once a head; any other
// comment an automation posts is posted every time it runs, and a held one
// leaves a note saying so.
func TestAskOnceOnlyForTheCodeRabbitAsk(t *testing.T) {
	pe := newPREnv(t, "github")
	pe.onlyRule("Ask", Rule{Trigger: Trigger{Event: "pr_labeled"}, Actions: []Action{
		{Type: "pr_comment", Message: askCodeRabbit}, {Type: "pr_comment", Message: "label {{.Trigger.Data.label}}"}}})
	pr := ForgePR{Number: 7, Title: "API", Author: "sam", HeadRef: "api", HeadSHA: "a1a1a1a1", State: "open"}
	pe.prHook("opened", pr, sampleDiff, nil)
	for _, l := range []string{"one", "two"} {
		pr.Labels = append(pr.Labels, l)
		pe.prHook("labeled", pr, sampleDiff, map[string]any{"label": map[string]string{"name": l}})
	}
	var asks, labels int
	for _, p := range pe.posted() {
		switch body := p[strings.LastIndex(p, "|")+1:]; {
		case body == askCodeRabbit:
			asks++
		case strings.HasPrefix(body, "label "):
			labels++
		}
	}
	if asks != 1 || labels != 2 {
		t.Errorf("asks = %d, other comments = %d, want 1 and 2", asks, labels)
	}
}

// WP-1808: on a head that carried a review, an expected reviewer's post
// counts on the head whose diff it has or on a head that carried from it, not
// on another head, however recent.
func TestCarriedHeadExpectedReviewer(t *testing.T) {
	pe := newPREnv(t, "github")
	pr := reviewedFirst(t, pe)
	pe.diffs = map[string]string{"2222222bbbb": sampleDiff, "3333333cccc": sampleDiff}
	pe.fg.parents = map[string][]string{"2222222bbbb": {"1111111aaaa", "basebase01"}, "3333333cccc": {"2222222bbbb", "basebase02"}}
	for _, h := range []string{"2222222bbbb", "3333333cccc"} {
		pe.setClock(pe.clockNow().Add(5 * time.Minute))
		pr.HeadSHA = h
		pe.pullHook("synchronize", pr)
		pe.settle()
	}
	row, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 5)
	if err != nil {
		t.Fatal(err)
	}
	if row.contentHeadSHA() != "1111111aaaa" {
		t.Fatalf("content head = %s", row.contentHeadSHA())
	}
	since := *row.contentSince()
	pol := MergePolicy{ExternalReviewers: []string{"carol"}}
	for _, c := range []struct {
		name, sha string
		counts    bool
	}{
		{"none", "", false},
		{"a late review of an older head", "0000000zzzz", false},
		{"on the head that carried in between", "2222222bbbb", true},
		{"on the content's head", "1111111aaaa", true},
		{"a comment on no head, since", "", true},
	} {
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `DELETE FROM pr_events WHERE pr_id = ? AND actor = 'carol'`, row.ID); err != nil {
			t.Fatal(err)
		}
		if c.name != "none" {
			if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO pr_events(pr_id, kind, actor, bot, sha, created_at) VALUES (?, 'reviewed', 'carol', 0, ?, ?)`,
				row.ID, c.sha, pe.clockNow().UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		missing, err := pe.s.reviewersMissing(pe.ctx, row, pol, nil, since)
		if err != nil {
			t.Fatal(err)
		}
		if got := !slices.Contains(missing, "carol"); got != c.counts {
			t.Errorf("%s: counts = %v, want %v (missing %v)", c.name, got, c.counts, missing)
		}
	}
}

// As above, for a head already reviewed: a forced review of it whose
// findings fail to save takes the earlier review's row away too, so the
// merge-only push after it is reviewed (c6952).
func TestUnsavedReviewAgainForgetsTheHead(t *testing.T) {
	pe := newPREnv(t, "github")
	pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
	pe.llm.answers["opencode/nemotron-3-ultra-free"] = `{"findings":[]}`
	pe.diffs = map[string]string{"1111111aaaa": sampleDiff, "2222222bbbb": sampleDiff}
	pe.fg.parents = map[string][]string{"2222222bbbb": {"1111111aaaa", "basebase01"}}
	pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
	pe.pullHook("opened", pr)
	first := pe.drain()
	if len(first) != 1 || first[0].Status != "done" {
		t.Fatalf("first review: %+v", first)
	}
	rows := func() int {
		var n int
		if err := pe.s.db.R.QueryRow(`SELECT count(*) FROM reviewed_heads WHERE head_sha = '1111111aaaa'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if rows() != 1 {
		t.Fatalf("the first review wasn't recorded")
	}
	finding := `{"findings":[{"file":"app/login.go","line":21,"severity":"medium","claim":"The nil check is inverted.","suggestion":""}]}`
	pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = finding
	pe.llm.answers["opencode/nemotron-3-ultra-free"] = finding
	if _, err := pe.s.db.W.ExecContext(pe.ctx, `CREATE TRIGGER no_findings BEFORE INSERT ON bot_findings
		BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if again, err := pe.s.RetryBotRun(pe.ctx, pe.admin, first[0].ID); err != nil || again.Status != "queued" {
		t.Fatalf("review again: %+v %v", again, err)
	}
	if got := pe.drain(); len(got) != 1 {
		t.Fatalf("review again: %+v", got)
	}
	if n := rows(); n != 0 {
		t.Fatalf("reviewed_heads rows after the unsaved review = %d, want 0", n)
	}
	calls := len(pe.llm.calls)
	pr.HeadSHA = "2222222bbbb"
	pe.pullHook("synchronize", pr)
	got := pe.drain()
	if len(got) != 1 || (got[0].Status == "skipped" && strings.HasPrefix(got[0].Summary, carriedPrefix)) || len(pe.llm.calls) == calls {
		t.Fatalf("merge-only push carried the review: %+v, %d model calls", got, len(pe.llm.calls)-calls)
	}
}

// WP-2567: a multi-commit forward push (both linear old -> mid -> new and
// merge-plus-fix old+base -> merge -> fix) must never be misclassified as a
// single-parent rebase carry even if the forge serves the stale diff of the
// previous head right after the push.
func TestMultiCommitForwardPushNeverCarriesEvenWithStaleDiff(t *testing.T) {
	for name, parents := range map[string]map[string][]string{
		"linear": {
			"2222222bbbb": {"mid00001111"},
			"mid00001111": {"1111111aaaa"},
		},
		"merge_plus_fix": {
			"2222222bbbb": {"merge001111"},
			"merge001111": {"1111111aaaa", "basebase01"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			pe := newPREnv(t, "forgejo")
			pr := reviewedFirst(t, pe)
			// Serve 1111111aaaa's diff (sampleDiff) for 2222222bbbb to simulate a
			// stale cached PRDiff whose ChangeHash still matches 1111111aaaa.
			pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
			pe.fg.parents = parents
			calls := len(pe.llm.calls)
			pr.HeadSHA = "2222222bbbb"
			pe.pullHook("synchronize", pr)
			got := pe.settle()
			if len(got) != 1 || got[0].Status != "done" || len(pe.llm.calls) == calls {
				t.Fatalf("%s multi-commit forward push carried unexpectedly: %+v, calls=%d", name, got, len(pe.llm.calls)-calls)
			}
			if sha, _ := carriedAt(t, pe); sha != "" {
				t.Errorf("%s carried_sha = %q, want empty on multi-commit forward push", name, sha)
			}
		})
	}
}

// WP-2567 (Audit #5491.1): on Forgejo/Gitea, GET /pulls/{n}.diff reads
// refs/pull/{n}/head which updates asynchronously behind GET /pulls/{n}.
// While refs/pull/{n}/head lags at the old head:
//   - neither a merge nor a genuine rebase may carry, AND
//   - the queued fresh review must NOT read the stale diff and sign off the
//     new head; it defers for retry until refs/pull/{n}/head catches up.
//
// Once refs/pull/{n}/head catches up, a clean same-diff carry succeeds.
func TestForgejoStalePullDiffRefPreventsCarry(t *testing.T) {
	for name, parents := range map[string][]string{
		"merge":  {"1111111aaaa", "basebase01"},
		"rebase": {"basebase01"},
	} {
		t.Run(name+" lagging ref does not carry or sign off stale diff", func(t *testing.T) {
			pe := newPREnv(t, "forgejo")
			pr := reviewedFirst(t, pe)
			pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
			pe.fg.parents = map[string][]string{"2222222bbbb": parents}
			pe.fg.diffHead = map[int]string{pr.Number: "1111111aaaa"} // refs/pull/N/head still stale
			calls := len(pe.llm.calls)
			pr.HeadSHA = "2222222bbbb"
			pe.pullHook("synchronize", pr)
			pe.settle()
			got := pe.runs()
			// Only the first review (1111111aaaa) + the queued/retrying run for 2222222bbbb.
			var latest *BotRun
			for _, r := range got {
				if r.HeadSHA == "2222222bbbb" {
					latest = r
				}
			}
			if latest == nil || latest.Status != "queued" || latest.Attempts < 1 || latest.Error == "" {
				t.Fatalf("%s with stale refs/pull/N/head should requeue review without signing off, got %+v", name, latest)
			}
			if len(pe.llm.calls) != calls {
				t.Fatalf("%s invoked model on stale diff while refs/pull/N/head lagged: extra calls=%d", name, len(pe.llm.calls)-calls)
			}
			if sha, _ := carriedAt(t, pe); sha != "" {
				t.Errorf("%s carried_sha = %q, want empty while pull diff ref lags", name, sha)
			}

			// Once refs/pull/N/head catches up and the retry becomes due, the fresh review runs and finishes.
			pe.fg.diffHead[pr.Number] = "2222222bbbb"
			if _, err := pe.s.db.W.ExecContext(pe.ctx, `UPDATE bot_runs SET not_before = 0 WHERE id = ?`, latest.ID); err != nil {
				t.Fatal(err)
			}
			done := pe.settle()
			if len(done) != 1 || done[0].Status != "done" || len(pe.llm.calls) == calls {
				t.Fatalf("%s after refs/pull/N/head caught up = %+v, calls=%d", name, done, len(pe.llm.calls)-calls)
			}
		})

		t.Run(name+" fresh ref carries", func(t *testing.T) {
			pe := newPREnv(t, "forgejo")
			pr := reviewedFirst(t, pe)
			pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
			pe.fg.parents = map[string][]string{"2222222bbbb": parents}
			pe.fg.diffHead = map[int]string{pr.Number: "2222222bbbb"} // refs/pull/N/head caught up
			calls := len(pe.llm.calls)
			pr.HeadSHA = "2222222bbbb"
			pe.pullHook("synchronize", pr)
			got := pe.settle()
			if len(got) != 1 || got[0].Status != "skipped" || !strings.HasPrefix(got[0].Summary, carriedPrefix+"1111111") || len(pe.llm.calls) != calls {
				t.Fatalf("%s with caught-up refs/pull/N/head did not carry: %+v, calls=%d", name, got, len(pe.llm.calls)-calls)
			}
			if sha, _ := carriedAt(t, pe); sha != "2222222bbbb" {
				t.Errorf("%s carried_sha = %q, want 2222222bbbb", name, sha)
			}
		})
	}
}

// WP-2567 (Audit #5491.13, #5491.14): transient errors from Contains or
// PRDiffHead must fail closed and refuse to carry.
func TestCarryDecisionFailsClosedOnContainsAndPRDiffHeadErrors(t *testing.T) {
	t.Run("contains error fails closed", func(t *testing.T) {
		pe := newPREnv(t, "forgejo")
		pr := reviewedFirst(t, pe)
		pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"basebase01"}}
		pe.fg.containsErr = errors.New("forge compare 502")
		pr.HeadSHA = "2222222bbbb"
		pe.pullHook("synchronize", pr)
		got := pe.settle()
		if len(got) != 1 || got[0].Status != "done" {
			t.Fatalf("Contains error should not carry: %+v", got)
		}
		if sha, _ := carriedAt(t, pe); sha != "" {
			t.Errorf("carried_sha = %q, want empty on Contains error", sha)
		}
	})

	t.Run("PRDiffHead transient error fails closed", func(t *testing.T) {
		pe := newPREnv(t, "forgejo")
		pr := reviewedFirst(t, pe)
		pe.diffs = map[string]string{"2222222bbbb": sampleDiff}
		pe.fg.parents = map[string][]string{"2222222bbbb": {"1111111aaaa", "basebase01"}}
		pe.fg.diffHeadErr = errors.New("forge ref read 503")
		pr.HeadSHA = "2222222bbbb"
		pe.pullHook("synchronize", pr)
		pe.settle()
		if sha, _ := carriedAt(t, pe); sha != "" {
			t.Errorf("carried_sha = %q, want empty on PRDiffHead transient error", sha)
		}
	})
}

// TestPRDiffHeadParsesForgejoRef checks httpForgeClient.PRDiffHead against
// Forgejo's /git/refs/pull/{n}/head array and object shapes and confirms
// GitHub/GitLab return ErrUnsupported.
func TestPRDiffHeadParsesForgejoRef(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/me/app/git/refs/pull/479/head" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	cl := &httpForgeClient{http: srv.Client()}
	fj := &Forge{Kind: "forgejo", BaseURL: srv.URL, token: "tok"}

	body = `[{"ref":"refs/pull/479/head","object":{"type":"commit","sha":"7506dec4d0ad8804a8621f6032815332d1ad9760"}}]`
	got, err := cl.PRDiffHead(t.Context(), fj, "me/app", 479)
	if err != nil || got != "7506dec4d0ad8804a8621f6032815332d1ad9760" {
		t.Fatalf("PRDiffHead array = (%q, %v), want 7506dec...", got, err)
	}

	body = `{"ref":"refs/pull/479/head","object":{"type":"commit","sha":"cabc3a01111"}}`
	got, err = cl.PRDiffHead(t.Context(), fj, "me/app", 479)
	if err != nil || got != "cabc3a01111" {
		t.Fatalf("PRDiffHead object = (%q, %v), want cabc3a01111", got, err)
	}

	if _, err := cl.PRDiffHead(t.Context(), &Forge{Kind: "github", BaseURL: srv.URL}, "me/app", 479); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("PRDiffHead github err = %v, want ErrUnsupported", err)
	}
}

// Audit #5497.4, #5497.8, #5497.13, #5497.15:
//   - noteAuditHeadDiff refuses to record a hash while Forgejo's refs/pull/N/head lags.
//   - invalidateFalseCarry keeps a carry when CommitParents errors (without poisoning
//     verifiedCarries), preserves a chained merge A->B->C when the carried=1 row is
//     missing, and memoizes positively verified carries in verifiedCarries.
func TestInvalidateFalseCarryMemoChainedMergeAndNoteAuditLag(t *testing.T) {
	loadPR := func(t *testing.T, pe *prEnv) *PullRequest {
		t.Helper()
		var id int64
		if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT id FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		got, err := pe.s.prByID(pe.ctx, pe.s.db.R, id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	t.Run("noteAuditHeadDiff skips lagging pull diff ref", func(t *testing.T) {
		pe := newPREnv(t, "forgejo")
		pr := reviewedFirst(t, pe)
		pe.fg.diffHead = map[int]string{pr.Number: "0000000old"}
		stored := loadPR(t, pe)
		pe.s.noteAuditHeadDiff(pe.ctx, stored)
		var n int
		if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT count(*) FROM reviewed_heads WHERE pr_id = ? AND automation_id = ? AND head_sha = ?`,
			stored.ID, auditCarryRuleID, stored.HeadSHA).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("noteAuditHeadDiff recorded diff hash while refs/pull/N/head lagged (rows=%d)", n)
		}
	})

	t.Run("CommitParents error keeps carry without poisoning verifiedCarries memo", func(t *testing.T) {
		pe := newPREnv(t, "forgejo")
		_ = reviewedFirst(t, pe)
		stored := loadPR(t, pe)
		stored.HeadSHA = "2222222bbbb"
		stored.carriedSHA = "2222222bbbb"
		stored.carriedFromSHA = "1111111aaaa"
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `UPDATE pull_requests SET head_sha = '2222222bbbb', carried_sha = '2222222bbbb', carried_from_sha = '1111111aaaa' WHERE id = ?`, stored.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT OR REPLACE INTO reviewed_heads(pr_id, automation_id, head_sha, diff_hash, summary, content_sha, content_at, carried, from_sha, created_at)
			VALUES (?, -1, '2222222bbbb', '', '', '1111111aaaa', ?, 1, '1111111aaaa', ?)`, stored.ID, pe.s.nowMS(), pe.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		// Leave pe.fg.parents empty so CommitParents errors; no storedHash so diffVerified=true, parentsVerified=false.
		if pe.s.invalidateFalseCarry(pe.ctx, stored) {
			t.Fatalf("CommitParents error should not clear carry")
		}
		if pe.s.verifiedCarriesCount.Load() != 0 {
			t.Fatalf("CommitParents error poisoned verifiedCarriesCount=%d", pe.s.verifiedCarriesCount.Load())
		}
		// Once parents are available and confirm a valid base merge, verifiedCarries stores and hits.
		pe.fg.parents = map[string][]string{"2222222bbbb": {"1111111aaaa", "basebase01"}}
		if pe.s.invalidateFalseCarry(pe.ctx, stored) {
			t.Fatalf("legitimate base merge carry should not be cleared")
		}
		if pe.s.verifiedCarriesCount.Load() != 1 {
			t.Fatalf("expected verifiedCarriesCount=1 after verifying legitimate carry, got %d", pe.s.verifiedCarriesCount.Load())
		}
	})

	t.Run("chained merge with missing carried reviewed_heads row is preserved", func(t *testing.T) {
		pe := newPREnv(t, "forgejo")
		_ = reviewedFirst(t, pe)
		stored := loadPR(t, pe)
		// Chain A(1111111aaaa) -> B(midmerge222) -> C(3333333cccc); carried=1 row missing, so fallback is A.
		stored.HeadSHA = "3333333cccc"
		stored.carriedSHA = "3333333cccc"
		stored.carriedFromSHA = "1111111aaaa"
		pe.fg.parents = map[string][]string{
			"3333333cccc": {"midmerge222", "basebase02"},
			"midmerge222": {"1111111aaaa", "basebase01"},
		}
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `UPDATE pull_requests SET head_sha = '3333333cccc', carried_sha = '3333333cccc', carried_from_sha = '1111111aaaa' WHERE id = ?`, stored.ID); err != nil {
			t.Fatal(err)
		}
		if pe.s.invalidateFalseCarry(pe.ctx, stored) {
			t.Fatalf("chained base merge with missing carried=1 row was falsely invalidated")
		}
		if pe.s.verifiedCarriesCount.Load() != 0 {
			t.Fatalf("missing carried=1 row must not memoize 2-parent head as verified (count=%d)", pe.s.verifiedCarriesCount.Load())
		}
	})
}

// A renumber push seen while Forgejo's refs/pull/N/head still has the old
// commit must not store the old diff's hash on the renumbered head.
func TestRenumberRaceWithLaggingDiffRefStoresNoStaleHash(t *testing.T) {
	pe := newPREnv(t, "forgejo")
	pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
	pe.llm.answers["opencode/nemotron-3-ultra-free"] = `{"findings":[]}`
	// The lagging diff: the new head still reads the old one.
	pe.diffs = map[string]string{"1111111aaaa": sampleDiff, "2222222bbbb": sampleDiff}
	pe.fg.parents = map[string][]string{"2222222bbbb": {"1111111aaaa"}}

	pr := ForgePR{Number: 5, Title: "Fix login", Author: "sam", HeadRef: "fix-login", HeadSHA: "1111111aaaa", State: "open"}
	pe.pullHook("opened", pr)
	if got := pe.drain(); len(got) != 1 || got[0].Status != "done" {
		t.Fatalf("first review: %+v", got)
	}
	prevRow, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 5)
	if err != nil {
		t.Fatal(err)
	}
	pe.fg.diffHead = map[int]string{5: "1111111aaaa"}
	pr.HeadSHA = "2222222bbbb"
	pe.pullHook("synchronize", pr)
	pe.s.recordRenumber(pe.ctx, prevRow, "2222222bbbb", "0224.sql to 0228.sql")
	pe.s.Wait()
	var stale int
	if err := pe.s.db.R.QueryRow(`SELECT count(*) FROM reviewed_heads WHERE head_sha = '2222222bbbb' AND diff_hash != ''`).Scan(&stale); err != nil {
		t.Fatal(err)
	}
	if stale != 0 {
		t.Fatalf("%d carried rows got a hash read through a lagging diff ref", stale)
	}
}
