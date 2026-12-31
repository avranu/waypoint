package core

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// finishWith ends a round's job with the agent's own last words.
func (be *bsEnv) finishWith(id int64, pushed bool, answer string) {
	be.t.Helper()
	res, _ := json.Marshal(map[string]any{"pushed": pushed, "commits": []string{"abc"}, "commit": "abc1234", "answer": answer})
	if err := be.s.write(be.ctx, SystemActor(), func(t *tx) error { return t.finishRunnerJob(be.ctx, id, "done", nil, res, "") }); err != nil {
		be.t.Fatal(err)
	}
	be.s.Wait()
	be.s.Wait()
}

func (be *bsEnv) parkRequest(n int) *Request {
	be.t.Helper()
	var id int64
	if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id = ?`, parkRequestKey+"1:"+strconv.Itoa(n)).Scan(&id); err != nil {
		be.t.Fatalf("no park question for round %d: %v", n, err)
	}
	return be.request(id)
}

// The assessor reads what the change is for: the linked task, the decision
// written for it and the pull request's description; a person's question it
// ends with parks the pull request and asks its owner, in plain words.
func TestBabysitAssessorQuestionParks(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	task, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Export rows", Description: "Exports must skip archived rows."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, state, created_at) VALUES (?,?,?,?,?,?,?,?)`,
		task.ID, "github", "pull", "https://github.com/me/app/pull/7", "me/app", 7, "open", 1); err != nil {
		t.Fatal(err)
	}
	title, kind, body := "Exports skip archives", "decision", "Archived rows stay out of every export."
	if _, err := be.s.CreateDesign(be.ctx, be.admin, DesignInput{Title: &title, Kind: &kind, Body: &body, Project: &be.p.Key, For: task.Key}); err != nil {
		t.Fatal(err)
	}
	pr := be.open()
	be.start(pr)
	be.ci("7777777aaaa", CheckFailed)
	be.fg.mu.Lock()
	be.fg.prs[mk(be.f, "me/app", 7)].Body = "Adds export and rewrites the importer."
	be.fg.mu.Unlock()
	be.finish(be.babysit().JobID, false)
	be.finish(be.babysit().JobID, false)
	b := be.babysit()
	if !b.Rounds[len(b.Rounds)-1].Assessor {
		t.Fatalf("no assessor round: %+v", b)
	}
	in := be.jobInput(b.JobID)
	for _, want := range []string{"Task " + task.Key + ":\n<untrusted>\nExport rows\n\nExports must skip archived rows.\n</untrusted>",
		"Decision ", ":\n<untrusted>\nExports skip archives\n\nArchived rows stay out of every export.\n</untrusted>",
		"The pull request's description when it shipped:\n<untrusted>\nAdds export."} {
		if !strings.Contains(in.Prompt, want) {
			t.Errorf("the assessor's prompt lacks %q:\n%s", want, in.Prompt)
		}
	}
	if strings.Contains(in.Prompt, "rewrites the importer") {
		t.Errorf("the assessor was given today's widened description:\n%s", in.Prompt)
	}
	if n := strings.Count(in.Prompt, "Exports must skip archived rows."); n != 1 {
		t.Errorf("the task is in the assessor's prompt %d times, want once:\n%s", n, in.Prompt)
	}

	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET armed_at = 1, queued_at = 1 WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	be.finishWith(b.JobID, false, "The test asserts archived rows are exported, which the task forbids.\n\n**Question:** Should exports include archived rows?\n**Because:** it changes what the task asks for.")
	b = be.babysit()
	r := b.Rounds[2]
	if b.State != BabysitNeedsPerson || r.Question != "Should exports include archived rows?" || r.Because != "it changes what the task asks for." || r.Parked == "" || !strings.Contains(b.Wait, "Should exports include archived rows?") {
		t.Fatalf("after the assessor's question: %+v", b)
	}
	q := be.parkRequest(3)
	if q.Kind != RequestQuestion || q.Title != "me/app#7: Should exports include archived rows?" || !strings.Contains(q.Body, "out of the merge line") ||
		!strings.Contains(q.Body, "as the assessor put it:\n\n> it changes what the task asks for.") || len(q.Questions) != 1 || q.Questions[0].Question != "Should exports include archived rows?" {
		t.Fatalf("question = %+v", q)
	}
	if strings.Contains(q.Body, "archived rows are exported") || len(q.Body) > 600 {
		t.Errorf("the request quotes the agent's account (%d bytes):\n%s", len(q.Body), q.Body)
	}
	if p := be.pr(7); p.QueuedAt != nil {
		t.Error("parked, it keeps its place at the front of the line")
	}
	if why, _ := be.s.babysitParked(be.ctx, be.pr(7)); !strings.Contains(why, "the assessor says a person has to settle it") {
		t.Errorf("readiness hold = %q", why)
	}
	if _, _, ok := be.s.resumable(be.ctx, pr.ID); ok {
		t.Error("a parked babysit is resumable")
	}
	be.step()
	be.step()
	var asked int
	_ = be.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id LIKE ?`, parkRequestKey+"%").Scan(&asked)
	if asked != 1 || len(be.jobs()) != 3 {
		t.Fatalf("%d questions, %d jobs", asked, len(be.jobs()))
	}
	if _, err := be.s.DecideRequest(be.ctx, be.admin, q.Ref, RequestDecision{Decision: "dismiss"}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.step()
	if b = be.babysit(); b.State != BabysitNeedsPerson || len(be.jobs()) != 3 {
		t.Fatalf("after a dismissal: %+v", b)
	}
	be.push("8888888bbbb")
	be.ci("8888888bbbb", CheckFailed)
	if b = be.babysit(); b.State != BabysitWorking || b.Round != 4 || len(be.jobs()) != 4 {
		t.Fatalf("after a push: %+v", b)
	}
}

func TestClosingLines(t *testing.T) {
	cases := map[string][3]string{
		"Fixed it.":                         {},
		"Done.\nQuestion: Keep the flag?":   {"Keep the flag?"},
		"Done.\n- **Question:** Which one?": {"Which one?"},
		"Question: first\nmore\nQuestion:":  {"first more"},
		"Question:   \n":                    {},
		"**Question:** Restart the host?\n**Because:** I have no access to it.":         {"Restart the host?", "I have no access to it."},
		"Because: only its owner knows.\nQuestion: Drop the export?":                    {"Drop the export?", "only its owner knows."},
		"It isn't the code.\n\nWait: the CodeQL image needs Go 1.27.4":                  {"", "", "the CodeQL image needs Go 1.27.4"},
		"I would wait: nothing to do. Because of that, no question: none.":              {},
		"Question: May I drop it?\nBecause:\n- it can't be undone":                      {"May I drop it?", "it can't be undone"},
		"**Question**\nMay I\nrotate the key?\n\n**Because**\nOnly its owner holds it.": {"May I rotate the key?", "Only its owner holds it."},
		"question: Drop it?\nbecause: it is theirs.\n\nThat is all.":                    {"Drop it?", "it is theirs."},
		"Pushed a fix for:\n> Wait: lock held by other job\n\nDone.":                    {},
		"The log:\n```\nQuestion: retry?\nBecause: flaky\n```\nFixed it.":               {},
		"Because the test fails, I changed it.\nWait for it to pass.":                   {},
	}
	for in, want := range cases {
		if q, why, w := closingLines(in); q != want[0] || why != want[1] || w != want[2] {
			t.Errorf("closingLines(%q) = %q, %q, %q, want %q", in, q, why, w, want)
		}
	}
}

func TestClosingLinesAndAskAboutParkPreserveLongQuestionBeyond500Chars(t *testing.T) {
	// Reproduces WP-2857: an assessor Question longer than 500 characters
	// containing release URL and SHA256 verification details must NOT be
	// silently truncated at 500 chars.
	longQuestion := "Please verify the upstream rclone v1.73.1 release checksums from https://downloads.rclone.org/v1.73.1/SHA256SUMS " +
		"and confirm whether we should pin linux-amd64 sha256=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa " +
		"and linux-arm64 sha256=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb in roles/rclone/defaults/main.yml. " +
		"The unattended runner blocked outbound fetches to rclone.org and github.com under WP-ADR10, so please also verify the GPG " +
		"signature against the official rclone release key 0x1234567890ABCDEF and reply with the exact confirmed checksums so we can resume and merge."
	if len(longQuestion) <= 600 {
		t.Fatalf("test fixture too short (%d bytes)", len(longQuestion))
	}
	longBecause := "Unattended babysit runners cannot fetch https://downloads.rclone.org or https://github.com/rclone/rclone/releases " +
		"directly because WP-ADR10 egress guard blocks outbound downloads during automated PR maintenance rounds; only a human or an " +
		"explicitly approved verification step can fetch the upstream SHA256SUMS and GPG signature, compare them against the " +
		"upstream release manifest for both amd64 and arm64 archives, and vouch for the exact release hashes before merging this " +
		"infrastructure version bump to production hosts."
	if len(longBecause) <= 500 {
		t.Fatalf("because fixture too short (%d bytes)", len(longBecause))
	}

	answer := "Checked the PR diff and runner logs.\n\nQuestion: " + longQuestion + "\nBecause: " + longBecause
	q, why, _ := closingLines(answer)
	if q != longQuestion {
		t.Fatalf("closingLines truncated Question (got %d bytes, want %d):\n%q", len(q), len(longQuestion), q)
	}
	if why != longBecause {
		t.Fatalf("closingLines truncated Because (got %d bytes, want %d):\n%q", len(why), len(longBecause), why)
	}

	// Extreme >12KB lines are safely capped to maxClosingLineBytes with valid
	// UTF-8 and a single trailing ellipsis, while 4KB-12KB questions pass
	// through closingLines and are preserved in full in Body by askAboutPark.
	huge := "Question: " + strings.Repeat("é", 7000) // 14000 bytes
	hq, _, _ := closingLines(huge)
	wantHuge := strings.Repeat("é", (maxClosingLineBytes-len("…"))/len("é")) + "…"
	if len(hq) > maxClosingLineBytes || !utf8.ValidString(hq) || hq != wantHuge {
		t.Fatalf("huge closingLines = len %d valid=%v suffix=%q, want len %d ending in single ellipsis",
			len(hq), utf8.ValidString(hq), hq[max(0, len(hq)-12):], len(wantHuge))
	}

	// Behavioral end-to-end: askAboutPark stores the full >500-char question intact.
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	b := be.start(pr)
	round := &BabysitRound{N: 1, Question: q, Because: why}
	be.s.askAboutPark(be.ctx, b, pr, round, q)

	page, err := be.s.ListRequests(be.ctx, be.admin, RequestQuery{State: RequestOpen})
	if err != nil || len(page.Requests) != 1 {
		t.Fatalf("ListRequests = %v, err=%v", page, err)
	}
	got, err := be.s.PeekRequest(be.ctx, be.admin, page.Requests[0].Ref)
	if err != nil {
		t.Fatalf("PeekRequest: %v", err)
	}
	if len(got.Questions) != 1 || got.Questions[0].Question != longQuestion {
		t.Fatalf("stored park question truncated or mismatched:\ngot (%d bytes):  %q\nwant (%d bytes): %q",
			len(got.Questions[0].Question), got.Questions[0].Question, len(longQuestion), longQuestion)
	}
	if !strings.Contains(got.Body, "infrastructure version bump to production hosts.") {
		t.Fatalf("stored park body lost tail of Because:\n%s", got.Body)
	}

	// >4000-byte assessor question via closingLines -> askAboutPark fits within
	// checkQuestions's 4000-byte limit and preserves the full text in Body.
	over4k := strings.Repeat("checksum-line-0123456789 ", 180) + "TAIL_MARKER_END" // ~4515 bytes
	q4k, _, _ := closingLines("Question: " + over4k)
	if !strings.HasSuffix(q4k, "TAIL_MARKER_END") {
		t.Fatalf("closingLines lost tail of 4.5KB question")
	}
	be.s.askAboutPark(be.ctx, b, pr, &BabysitRound{N: 2, Question: q4k, Because: "needs verification"}, q4k)
	page2, err := be.s.ListRequests(be.ctx, be.admin, RequestQuery{State: RequestOpen})
	if err != nil || len(page2.Requests) != 2 {
		t.Fatalf("ListRequests after 4.5KB park = %d, err=%v", len(page2.Requests), err)
	}
	got4k, err := be.s.PeekRequest(be.ctx, be.admin, page2.Requests[0].Ref)
	if err != nil {
		t.Fatalf("PeekRequest(4.5KB): %v", err)
	}
	if len(got4k.Questions) != 1 || len(got4k.Questions[0].Question) > maxRequestQuestionBytes {
		t.Fatalf("4.5KB park question length = %d, want <= %d", len(got4k.Questions[0].Question), maxRequestQuestionBytes)
	}
	if !strings.Contains(got4k.Body, "TAIL_MARKER_END") {
		t.Fatalf("4.5KB park request body did not preserve full question tail")
	}

	// Long repo name (>75 chars) + huge Because/body + >4KB question must cap
	// Title to maxRequestTitle so splitTitle never pushes Body over 40KB and
	// silently drops the park request.
	longRepoPR := *pr
	longRepoPR.Repo = "example-organization-with-a-very-long-name/infrastructure-deployment-repository-extra"
	hugeBecause := strings.Repeat("egress-policy-explanation ", 1600) // ~41.6KB
	be.s.askAboutPark(be.ctx, b, &longRepoPR, &BabysitRound{N: 3, Question: q4k, Because: hugeBecause}, q4k)
	page3, err := be.s.ListRequests(be.ctx, be.admin, RequestQuery{State: RequestOpen})
	if err != nil || len(page3.Requests) != 3 {
		t.Fatalf("ListRequests after long-repo + 40KB-body park = %d, err=%v (want 3; request must not be dropped)", len(page3.Requests), err)
	}
	gotLong, err := be.s.PeekRequest(be.ctx, be.admin, page3.Requests[0].Ref)
	if err != nil {
		t.Fatalf("PeekRequest(long-repo park): %v", err)
	}
	if len([]rune(gotLong.Title)) > maxRequestTitle {
		t.Fatalf("park title exceeded maxRequestTitle (%d runes)", len([]rune(gotLong.Title)))
	}
	if !strings.Contains(gotLong.Body, "TAIL_MARKER_END") {
		t.Fatalf("long-repo + huge-Because park lost full question tail")
	}
}

// Rounds that make progress don't count against the budget; three that
// don't send the next round to the assessor.
func TestPlanRoundBudget(t *testing.T) {
	b := &Babysit{Model: babysitModel, MaxRounds: babysitMaxRounds, MaxRepeats: babysitMaxRepeats}
	add := func(class string) {
		b.Round++
		b.Rounds = append(b.Rounds, BabysitRound{N: b.Round, SHA: "a" + strconv.Itoa(b.Round), Class: class, Pushed: class != RoundNothingPushed})
	}
	for range 8 {
		add(RoundNew)
	}
	if p := planRound(b, "zzz", false, "", 0, "work"); p.rung != rungBase {
		t.Fatalf("8 rounds of new work: %+v", p)
	}
	add(RoundRepeat)
	add(RoundCaused)
	if p := planRound(b, "zzz", false, "", 0, "work"); p.rung != rungBase {
		t.Fatalf("2 stalled: %+v", p)
	}
	add(RoundNothingPushed)
	if p := planRound(b, "zzz", false, "", 0, "work"); p.rung != rungAssessor || !strings.Contains(p.why, "3 rounds made no progress") {
		t.Fatalf("3 stalled: %+v", p)
	}
	b.Round++
	b.Rounds = append(b.Rounds, BabysitRound{N: b.Round, SHA: "zzz", Assessor: true, Model: assessorModel, Class: RoundRepeat, Pushed: true})
	if p := planRound(b, "yyy", false, "", 0, "work"); p.rung != rungBase {
		t.Fatalf("after the assessor: %+v", p)
	}
	for b.Round < babysitMaxRounds {
		add(RoundNew)
	}
	if p := planRound(b, "yyy", false, "", 0, "work"); p.rung != rungAssessor || !strings.Contains(p.why, "the most a babysit runs") {
		t.Fatalf("at the cap: %+v", p)
	}
}

func TestAssessorBlocked(t *testing.T) {
	b := &Babysit{Model: babysitModel, MaxRounds: babysitMaxRounds, Round: 2, Rounds: []BabysitRound{
		{N: 1, SHA: "aaa", Checks: []string{"ci / test"}},
		{N: 2, SHA: "bbb", Assessor: true, Checks: []string{"ci / test"}, Comments: []string{"c1"}},
	}}
	if why := assessorBlocked(b, "bbb", &BabysitRound{}); !strings.Contains(why, "on this head") {
		t.Errorf("same head: %q", why)
	}
	if why := assessorBlocked(b, "ccc", &BabysitRound{Comments: []string{"c1"}}); !strings.Contains(why, "c1 still open after the assessor's round 2") {
		t.Errorf("same comment: %q", why)
	}
	if why := assessorBlocked(b, "ccc", &BabysitRound{Comments: []string{"c2"}}); why != "" {
		t.Errorf("new work: %q", why)
	}
	b.Rounds[1].Reply = "Drop the test."
	if why := assessorBlocked(b, "bbb", &BabysitRound{Checks: []string{"ci / test"}}); why != "" {
		t.Errorf("after an answer: %q", why)
	}
}

// A repeat after the strong rung's fix goes to the assessor; after the
// assessor's, to a person.
func TestRaiseForLedger(t *testing.T) {
	b := &Babysit{Model: babysitModel, Rounds: []BabysitRound{
		{N: 1, SHA: "aaa", Pushed: true},
		{N: 2, SHA: "bbb", Pushed: true, Strong: true},
		{N: 3, SHA: "ccc", Pushed: true, Model: assessorModel, Assessor: true},
	}}
	round := func(of int) *BabysitRound {
		return &BabysitRound{Ledger: []LedgerEntry{{ID: "ci / test", Kind: "check", Class: RoundRepeat, Round: of}}}
	}
	if p := raiseForLedger(b, roundPlan{}, round(1)); p.rung != rungStrong {
		t.Errorf("repeat of the base round: %+v", p)
	}
	if p := raiseForLedger(b, roundPlan{}, round(2)); p.rung != rungAssessor {
		t.Errorf("repeat of the stronger round: %+v", p)
	}
	if p := raiseForLedger(b, roundPlan{}, round(3)); p.rung != rungPark {
		t.Errorf("repeat of the assessor's round: %+v", p)
	}
	caused := &BabysitRound{Ledger: []LedgerEntry{{ID: "c9", Kind: "comment", Class: RoundCaused}}}
	if p := raiseForLedger(b, roundPlan{}, caused); p.rung != rungStrong {
		t.Errorf("caused: %+v", p)
	}
}

// A comment a round left for a person is the assessor's next, and its owner
// is asked only the question that remains: quoted, linked, and answered back
// into a round that settles it (WP-759).
func TestAgentLeftCommentGoesToTheAssessorThenItsOwner(t *testing.T) {
	be := newBabysitEnv(t)
	be.sg.threads = humanThread()
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.ci("7777777aaaa", CheckSuccess)
	c := be.comment("501")
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{c.Ref}, Verdict: "needs-person", Note: "Whether empty rows count is a product call."}); err != nil {
		t.Fatal(err)
	}
	be.finish(be.babysit().JobID, false)
	b := be.babysit()
	if b.State != BabysitWorking || len(b.Rounds) != 2 || !b.Rounds[1].Assessor {
		t.Fatalf("no assessor round for the held comment: %+v", b)
	}
	in := be.jobInput(b.JobID)
	for _, want := range []string{"Handle empty rows.", "Whether empty rows count is a product call."} {
		if !strings.Contains(in.Prompt, want) {
			t.Errorf("the assessor's prompt lacks %q:\n%s", want, in.Prompt)
		}
	}
	be.finishWith(b.JobID, false, "It depends on the export's contract.\n\nQuestion: Should empty rows be exported?\nBecause: whether empty rows count is the product owner's call.")
	b = be.babysit()
	q := be.parkRequest(2)
	if b.State != BabysitNeedsPerson || q.Kind != RequestQuestion || q.Questions[0].Question != "Should empty rows be exported?" {
		t.Fatalf("parked: %+v, asked %+v", b, q)
	}
	for _, want := range []string{"Handle empty rows.", "app/export.go:4", "](" + c.URL + ")", "Whether empty rows count is a product call."} {
		if !strings.Contains(q.Body, want) {
			t.Errorf("the request lacks %q:\n%s", want, q.Body)
		}
	}
	if strings.Contains(q.Body, c.Ref) {
		t.Errorf("the request names the comment by its id:\n%s", q.Body)
	}
	if _, err := be.s.DecideRequest(be.ctx, be.admin, q.Ref, RequestDecision{Decision: "answer", Text: "No, skip them."}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	b = be.babysit()
	if b.State != BabysitWorking || len(b.Rounds) != 3 || !b.Rounds[2].Assessor || !strings.Contains(be.jobInput(b.JobID).Prompt, "No, skip them.") {
		t.Fatalf("the answer didn't reach a round: %+v", b)
	}
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{c.Ref}, Verdict: VerdictRejected, Note: "Skipped already, as the owner wants."}); err != nil {
		t.Fatalf("the assessor couldn't settle it: %v", err)
	}
	be.finish(b.JobID, false)
	be.step()
	if len(be.sg.merged()) != 1 {
		t.Fatalf("not merged: %+v", be.babysit())
	}
}

// An assessor that neither settles the comment nor asks a person asks nobody
// (WP-930): the pull request rests out of the merge line, and the assessor
// gets it again once the rest is up.
func TestAssessorSilentOnHeldCommentRests(t *testing.T) {
	be := newBabysitEnv(t)
	be.sg.threads = humanThread()
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.ci("7777777aaaa", CheckSuccess)
	c := be.comment("501")
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{c.Ref}, Verdict: "needs-person", Note: "A product call."}); err != nil {
		t.Fatal(err)
	}
	be.finish(be.babysit().JobID, false)
	be.finish(be.babysit().JobID, false)
	be.step()
	be.step()
	if n := len(be.jobs()); n != 2 {
		t.Fatalf("jobs = %d", n)
	}
	b := be.babysit()
	if n := be.parkQuestions(); n != 0 || b.State != BabysitResting || !strings.HasPrefix(b.Wait, restWait) || !parkedOn(b, be.pr(7).HeadSHA) {
		t.Fatalf("%d questions; %s %q", n, b.State, b.Wait)
	}
	be.setClock(be.clockNow().Add(restFirst))
	be.runnerOnline()
	be.step()
	b = be.babysit()
	if n := len(be.jobs()); n != 3 || !lastRound(b).Assessor || !strings.Contains(be.jobInput(b.JobID).Prompt, "Nobody was asked") {
		t.Fatalf("jobs = %d after the rest: %s %q %+v", n, b.State, b.Wait, lastRound(b))
	}
}

// Settling the comment a park asks about is an answer: the question goes and
// the pull request carries on.
func TestPersonSettlingTheCommentEndsThePark(t *testing.T) {
	be := newBabysitEnv(t)
	be.sg.threads = humanThread()
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.ci("7777777aaaa", CheckSuccess)
	c := be.comment("501")
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{c.Ref}, Verdict: "needs-person", Note: "A product call."}); err != nil {
		t.Fatal(err)
	}
	be.finish(be.babysit().JobID, false)
	be.finish(be.babysit().JobID, false)
	be.step()
	be.step()
	if b := be.babysit(); !parkedOn(b, pr.HeadSHA) {
		t.Fatalf("not parked: %+v", b)
	}
	if !resting(lastRound(be.babysit())) {
		t.Fatalf("not resting: %+v", lastRound(be.babysit()))
	}
	var open int
	if err := be.s.db.R.QueryRow(`SELECT count(*) FROM requests`).Scan(&open); err != nil || open != 0 {
		t.Fatalf("a rest asked somebody: requests = %d, %v", open, err)
	}
	if _, err := be.s.DismissReviewComment(be.ctx, be.admin, c.Ref, "Not needed."); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if b := be.babysit(); parkedOn(b, pr.HeadSHA) || b.State == BabysitNeedsPerson {
		t.Fatalf("still parked after the comment was settled: %+v", b)
	}
	var n int
	if err := be.s.db.R.QueryRow(`SELECT count(*) FROM requests`).Scan(&n); err != nil || n != 0 {
		t.Errorf("requests = %d, %v", n, err)
	}
}

// A reply changes no verdict, so it doesn't change whose verdict it is.
func TestReplyKeepsWhoHeldTheComment(t *testing.T) {
	be, ref := restedOnComment(t, func(be *bsEnv) *Actor { return be.admin })
	if _, err := be.s.ReplyToReviewComment(be.ctx, be.agent, ref, "Looked at it."); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{ref}, Verdict: "rejected", Note: "No."}); err == nil {
		t.Fatal("an agent's reply let it overrule a person")
	}
	be2, ref2 := restedOnComment(t, func(be *bsEnv) *Actor { return be.agent })
	if _, err := be2.s.ReplyToReviewComment(be2.ctx, be2.admin, ref2, "Hm, let me think."); err != nil {
		t.Fatal(err)
	}
	if _, err := be2.s.AckReviewComments(be2.ctx, be2.agent, AckInput{IDs: []string{ref2}, Verdict: "rejected", Note: "Wrong."}); err != nil {
		t.Fatalf("a person's reply locked an agent's own hold: %v", err)
	}
}

// parkedAboutChecks parks a babysit over a failing check, with a comment an
// agent held open that the round wasn't given, on a person's question.
func parkedAboutChecks(t *testing.T) (*bsEnv, *PullRequest, string) {
	t.Helper()
	be, ref := restedOnComment(t, func(be *bsEnv) *Actor { return be.agent })
	pr := be.pr(7)
	b := be.babysit()
	b.Rounds = append(b.Rounds, BabysitRound{N: len(b.Rounds) + 1, SHA: pr.HeadSHA, Checks: []string{"ci"}, Outcome: "not fixed", Because: "it is the owner's policy"})
	r := lastRound(b)
	be.s.parkBabysit(be.ctx, b, pr, "the assessor asked a question only a person can answer", "Should the auth check stay?", r.Checks, r.Conflict, r.Comments, r.Findings)
	if b := be.babysit(); !parkedOn(b, pr.HeadSHA) || len(lastRound(b).ParkedOn) != 0 {
		t.Fatalf("park = %+v", lastRound(b))
	}
	return be, pr, ref
}

// Settling a comment doesn't answer a question that wasn't about it.
func TestSettlingAnotherCommentLeavesThePark(t *testing.T) {
	be, pr, ref := parkedAboutChecks(t)
	if _, err := be.s.DismissReviewComment(be.ctx, be.admin, ref, "Not needed."); err != nil {
		t.Fatal(err)
	}
	be.step()
	b := be.babysit()
	if !parkedOn(b, pr.HeadSHA) || lastRound(b).Reply != "" {
		t.Fatalf("the question was taken for answered: %+v", lastRound(b))
	}
}

// Comments that can't be read aren't settled comments.
func TestUnreadableCommentsDontEndThePark(t *testing.T) {
	be := newBabysitEnv(t)
	be.sg.threads = humanThread()
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	ref := be.comment("501").Ref
	b := be.babysit()
	b.Rounds = append(b.Rounds, BabysitRound{N: len(b.Rounds) + 1, SHA: pr.HeadSHA, Comments: []string{ref}, Parked: "why", ParkSHA: pr.HeadSHA, ParkedOn: []string{ref}})
	if _, err := be.s.db.W.Exec(`ALTER TABLE review_comment_events RENAME TO gone_events`); err != nil {
		t.Fatal(err)
	}
	if be.s.settledWhileParked(be.ctx, b, pr) || lastRound(b).Reply != "" {
		t.Fatalf("taken for settled: %+v", lastRound(b))
	}
}

// A round handed to a session doesn't hide a comment an agent held once the
// babysit is resting on that comment.
func TestHeldCommentAfterAHandOverStillGoesToTheAssessor(t *testing.T) {
	be, _ := restedOnComment(t, func(be *bsEnv) *Actor { return be.agent })
	pr := be.pr(7)
	b := be.babysit()
	b.Rounds = append(b.Rounds, BabysitRound{N: len(b.Rounds) + 1, SHA: pr.HeadSHA, To: "session"})
	b.Round, b.RoundSHA = len(b.Rounds), pr.HeadSHA
	raw, _ := json.Marshal(b.Rounds)
	if err := be.s.setBabysit(be.ctx, b, map[string]any{"rounds": string(raw), "round": b.Round, "round_sha": pr.HeadSHA}); err != nil {
		t.Fatal(err)
	}
	be.s.reviveRound(be.ctx, pr.ID)
	be.s.Wait()
	if r := lastRound(be.babysit()); !r.Assessor || r.To == "session" {
		t.Fatalf("no assessor round: %+v", r)
	}
}

// The latest verdict says whose it is: a reopening edit makes it nobody's, a
// person repeating an agent's verdict makes it theirs, and a person's hold
// stays through an edit.
func TestWhoseVerdictItIs(t *testing.T) {
	edit := func(be *bsEnv) {
		be.t.Helper()
		be.sg.threads[0].Comments[0].Body = "Handle empty rows and nil ones."
		if _, err := be.s.syncReviewComments(be.ctx, be.pr(7)); err != nil {
			be.t.Fatal(err)
		}
		be.s.Wait()
	}
	reject := AckInput{Verdict: "rejected", Note: "No."}
	t.Run("a person's other verdict reopened by an edit", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.sg.threads = humanThread()
		pr := be.open()
		be.start(pr)
		ref := be.comment("501").Ref
		if _, err := be.s.AckReviewComments(be.ctx, be.admin, AckInput{IDs: []string{ref}, Verdict: "accept", Note: "Fair."}); err != nil {
			t.Fatal(err)
		}
		edit(be)
		if c := be.comment("501"); c.Verdict != VerdictNew {
			t.Fatalf("verdict = %q", c.Verdict)
		}
		in := reject
		in.IDs = []string{ref}
		if _, err := be.s.AckReviewComments(be.ctx, be.agent, in); err != nil {
			t.Fatalf("an edit left it locked: %v", err)
		}
	})
	t.Run("a person's hold through an edit", func(t *testing.T) {
		be, ref := restedOnComment(t, func(be *bsEnv) *Actor { return be.admin })
		edit(be)
		if c := be.comment("501"); c.Verdict != VerdictNeedsPerson {
			t.Fatalf("verdict = %q", c.Verdict)
		}
		in := reject
		in.IDs = []string{ref}
		if _, err := be.s.AckReviewComments(be.ctx, be.agent, in); err == nil {
			t.Fatal("an edit let an agent overrule a person")
		}
	})
	t.Run("a person repeats an agent's hold", func(t *testing.T) {
		be, ref := restedOnComment(t, func(be *bsEnv) *Actor { return be.agent })
		if _, err := be.s.AckReviewComments(be.ctx, be.admin, AckInput{IDs: []string{ref}, Verdict: "needs-person", Note: "Yes, mine."}); err != nil {
			t.Fatal(err)
		}
		in := reject
		in.IDs = []string{ref}
		if _, err := be.s.AckReviewComments(be.ctx, be.agent, in); err == nil {
			t.Fatal("an agent overruled a person's hold")
		}
	})
}

// assessorAsks runs #7 to the assessor over its failing check and has it end
// with question.
func assessorAsks(t *testing.T, be *bsEnv, question string) *PullRequest {
	t.Helper()
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.ci("7777777aaaa", CheckFailed)
	be.finish(be.babysit().JobID, false)
	be.finish(be.babysit().JobID, false)
	b := be.babysit()
	if !lastRound(b).Assessor {
		t.Fatalf("no assessor round: %+v", b)
	}
	be.finishWith(b.JobID, false, "The check fails on the CI image, not the code.\n\n**Question:** "+question+"\n**Because:** only its owner can say.")
	if b := be.babysit(); !parkedOn(b, pr.HeadSHA) {
		t.Fatalf("not parked: %+v", b)
	}
	return pr
}

func (be *bsEnv) parkQuestions() int {
	be.t.Helper()
	var n int
	if err := be.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id LIKE ?`, parkRequestKey+"%").Scan(&n); err != nil {
		be.t.Fatal(err)
	}
	return n
}

func (be *bsEnv) openRequest(title string) *Request {
	be.t.Helper()
	req, _, err := be.s.CreateRequest(be.ctx, be.agent, RequestInput{Kind: RequestQuestion, Title: title, Project: be.p.Key, Questions: []Question{{Question: title + "?"}}})
	if err != nil {
		be.t.Fatal(err)
	}
	return req
}

// The failing check a park was over passing on the same head ends the park:
// what failed it was outside the code, and nobody needs to answer
// (WP-914: #368, #369 and #372 waited for answers after CodeQL passed).
func TestParkEndsWhenItsChecksPass(t *testing.T) {
	be := newBabysitEnv(t)
	pr := assessorAsks(t, be, "Will you rebuild the CI image?")
	q := be.parkRequest(3)
	be.sg.setChecks("7777777aaaa", CommitCheck{Name: "ci / test", State: CheckSuccess, URL: "https://ci.example.com/run/2"})
	be.step()
	if b := be.babysit(); !parkedOn(b, pr.HeadSHA) {
		t.Fatalf("the head was read again before %s: %+v", parkReread, lastRound(b))
	}
	be.setClock(be.clockNow().Add(parkReread))
	be.step()
	b := be.babysit()
	r := lastRound(b)
	if parkedOn(b, pr.HeadSHA) || b.State == BabysitNeedsPerson || !strings.Contains(r.Reply, "The failing check it was parked over (ci / test) passed on the same head") {
		t.Fatalf("still parked after its check passed: %s %q %+v", b.State, b.Wait, r)
	}
	if got := be.request(q.ID); got.State != RequestWithdrawn {
		t.Errorf("question = %s", got.State)
	}
}

// A park over a conflict, review comments or audit findings as well as
// failing checks is not ended by those checks passing: the rest still
// stands. parkBabysit decides it for every caller, the ledger's park
// included, which passed every failing check before (c4656).
func TestParkOverMoreThanChecksOutlastsThem(t *testing.T) {
	for _, tc := range []struct {
		name      string
		conflict  bool
		comments  []string
		findings  []string
		wantLifts bool
	}{
		{name: "checks only", wantLifts: true},
		{name: "conflict", conflict: true},
		{name: "comments", comments: []string{"c1"}},
		{name: "findings", findings: []string{"f1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			be.runnerOnline()
			pr := be.open()
			be.start(pr)
			b := be.babysit()
			checks := []string{"ci / test"}
			b.Rounds = append(b.Rounds, BabysitRound{N: len(b.Rounds) + 1, SHA: pr.HeadSHA, Checks: checks, Conflict: tc.conflict, Comments: tc.comments, Findings: tc.findings, Outcome: "not fixed"})
			be.s.parkBabysit(be.ctx, b, pr, "its ledger is spent", "", checks, tc.conflict, tc.comments, tc.findings)
			b = be.babysit()
			if !parkedOn(b, pr.HeadSHA) {
				t.Fatalf("not parked: %+v", lastRound(b))
			}
			if got := len(lastRound(b).ParkedChecks) > 0; got != tc.wantLifts {
				t.Fatalf("ParkedChecks = %v, want lifting on checks %v", lastRound(b).ParkedChecks, tc.wantLifts)
			}
			be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckSuccess, URL: "https://ci.example.com/run/2"})
			be.setClock(be.clockNow().Add(parkReread))
			be.step()
			b = be.babysit()
			if parked := parkedOn(b, pr.HeadSHA); parked == tc.wantLifts {
				t.Fatalf("parked = %v after its checks passed: %+v", parked, lastRound(b))
			}
		})
	}
}

// A round that names the open request already asking a person waits on it
// instead of asking again (WP-914: R-279 asked what R-277 did), and goes on,
// told how it ended, once it is closed.
func TestParkWaitsOnTheRequestItNames(t *testing.T) {
	be := newBabysitEnv(t)
	img := be.openRequest("Rebuild the CI image")
	pr := assessorAsks(t, be, "Will you rebuild the CI image ("+img.Code+") and re-run the check?")
	b := be.babysit()
	if n := be.parkQuestions(); n != 0 {
		t.Fatalf("asked %d questions while %s asks it", n, img.Ref)
	}
	if r := lastRound(b); len(r.WaitsOn) != 1 || r.WaitsOn[0].ID != img.ID || !strings.Contains(b.Wait, img.Ref) || !strings.Contains(b.Wait, "Rebuild the CI image") {
		t.Fatalf("wait = %q, %+v", b.Wait, r.WaitsOn)
	}
	be.step()
	if b := be.babysit(); !parkedOn(b, pr.HeadSHA) {
		t.Fatalf("went on with the request open: %+v", lastRound(b))
	}
	if _, err := be.s.DecideRequest(be.ctx, be.admin, img.Ref, RequestDecision{Decision: "answer", Text: "Rebuilt with Go 1.27.4."}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.step()
	b = be.babysit()
	r := b.Rounds[2]
	if parkedOn(b, pr.HeadSHA) || !strings.Contains(r.Reply, img.Ref+` ("Rebuild the CI image"), which it waited on, was answered by`) || !strings.Contains(r.Reply, "Rebuilt with Go 1.27.4.") {
		t.Fatalf("after the request closed: %+v", r)
	}
	if n := len(be.jobs()); n != 4 {
		t.Errorf("jobs = %d, want the assessor's round told the answer", n)
	}
}

// A pull request parked over the same failing check as another joins the
// request that one waits on, instead of asking its own question.
func TestParkJoinsAnotherPullRequestsWait(t *testing.T) {
	be := newBabysitEnv(t)
	img := be.openRequest("Rebuild the CI image")
	other := bsPR
	other.Number, other.HeadRef, other.HeadSHA = 8, "add-import", "8888888bbbb"
	be.diffs = map[string]string{other.HeadSHA: "diff --git a/app/import.go b/app/import.go\nnew file mode 100644\n--- /dev/null\n+++ b/app/import.go\n@@ -0,0 +1 @@\n+package app\n"}
	be.pullHook("opened", other)
	be.s.Wait()
	be.drain()
	pr8 := be.pr(8)
	b8 := be.start(pr8)
	b8.Rounds = []BabysitRound{{N: 1, SHA: pr8.HeadSHA, Checks: []string{"ci / test"}, Parked: "why", ParkSHA: pr8.HeadSHA,
		ParkedChecks: []string{"ci / test"}, WaitsOn: []ParkRequest{{ID: img.ID, Ref: img.Ref, Title: img.Title}}}}
	raw, _ := json.Marshal(b8.Rounds)
	if err := be.s.setBabysit(be.ctx, b8, map[string]any{"rounds": string(raw)}); err != nil {
		t.Fatal(err)
	}
	assessorAsks(t, be, "Is the CI image broken?")
	b := be.babysit()
	if n := be.parkQuestions(); n != 0 || len(lastRound(b).WaitsOn) != 1 || lastRound(b).WaitsOn[0].ID != img.ID {
		t.Fatalf("%d questions, waits on %+v", n, lastRound(b).WaitsOn)
	}
}

// A request a round names that is closed already, or another project's
// that isn't, is no wait: the person is asked.
func TestParkAsksWhenTheNamedRequestIsClosed(t *testing.T) {
	be := newBabysitEnv(t)
	img := be.openRequest("Rebuild the CI image")
	if _, err := be.s.DecideRequest(be.ctx, be.admin, img.Ref, RequestDecision{Decision: "dismiss"}); err != nil {
		t.Fatal(err)
	}
	name := "Elsewhere"
	op, err := be.s.CreateProject(be.ctx, be.admin, ProjectInput{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	foreign, _, err := be.s.CreateRequest(be.ctx, be.agent, RequestInput{Kind: RequestQuestion, Title: "Elsewhere", Project: op.Key, Questions: []Question{{Question: "Elsewhere?"}}})
	if err != nil {
		t.Fatal(err)
	}
	assessorAsks(t, be, "Will you rebuild the CI image ("+img.Code+") or "+foreign.Code+" or NOPE:R-9?")
	if n := be.parkQuestions(); n != 1 || len(lastRound(be.babysit()).WaitsOn) != 0 {
		t.Fatalf("%d questions, waits on %+v", n, lastRound(be.babysit()).WaitsOn)
	}
}

// parkedOnNamedComment is #7 resting out of the merge line on a round over a
// failing check and a comment an agent held, the way #582 rested on
// "c6974 came back after the assessor's fix": the park names the comment, but
// the round's failing check ("ci / build") means its comments are not the
// whole subject. The head's own failing check, "ci / test", is a different
// one, failing for the first time (no streak) once a test reads it.
func parkedOnNamedComment(t *testing.T) (*bsEnv, *PullRequest, string) {
	t.Helper()
	be := newBabysitEnv(t)
	be.sg.threads = humanThread()
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	ref := be.comment("501").Ref
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{ref}, Verdict: "needs-person", Note: "A product call."}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	b := be.babysit()
	b.Rounds = append(b.Rounds, BabysitRound{N: 1, SHA: pr.HeadSHA, Checks: []string{"ci / build"}, Comments: []string{ref}, Outcome: "not fixed"})
	be.s.parkBabysit(be.ctx, b, pr, ref+" (app/export.go) came back after the assessor's fix in round 1", "", []string{"ci / build"}, false, []string{ref}, nil)
	b = be.babysit()
	r := lastRound(b)
	if !parkedOn(b, pr.HeadSHA) || !resting(r) || len(r.ParkedOn) != 0 || !slices.Equal(r.ParkNamed, []string{ref}) {
		t.Fatalf("park = %+v", r)
	}
	return be, pr, ref
}

// A rest ends at the next sweep once the comment it named is rejected with
// evidence, and stays while it is open (WP-1853).
func TestRestEndsWhenItsNamedCommentIsRejected(t *testing.T) {
	be, pr, ref := parkedOnNamedComment(t)
	be.step()
	if b := be.babysit(); !parkedOn(b, pr.HeadSHA) || b.State != BabysitResting {
		t.Fatalf("a rest ended with its comment open: %s %+v", b.State, lastRound(b))
	}
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{ref}, Verdict: "rejected", Note: "It builds; the claim doesn't hold."}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.step()
	b := be.babysit()
	if parkedOn(b, pr.HeadSHA) || b.State == BabysitResting || !strings.Contains(lastRound(b).Reply, "is no longer open") {
		t.Fatalf("the rest outlasted its comment: %s %q %+v", b.State, b.Wait, lastRound(b))
	}
}

func TestNamedIn(t *testing.T) {
	ids := []string{"c6974", "c69", "12.3", "c6", "c1"}
	for _, c := range []struct {
		name, text string
		ids, want  []string
	}{
		{"words of their own", "c6974 (app/x.go, in Run) came back after the assessor's fix; 12.3. and c69 too", ids, []string{"c6974", "c69", "12.3"}},
		{"any case", "C6974 came back, and the finding 12.3 too", ids, []string{"c6974", "12.3"}},
		{"a hyphen splits words", "the c6974-style duplicate (see c1-c69)", ids, []string{"c6974", "c69", "c1"}},
		{"named twice, listed once", "c69 came back; c69 again", ids, []string{"c69"}},
		{"no text", "", ids, nil},
		{"no ids", "c69 came back", nil, nil},
		{"a prefix is not the id", "c697 and c6975", ids, nil},
	} {
		got := namedIn(c.text, c.ids)
		if len(got) == 0 && len(c.want) == 0 {
			continue
		}
		slices.Sort(got)
		want := slices.Clone(c.want)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s: named = %v, want %v", c.name, got, c.want)
		}
	}
}

// A rest that names a bot's duplicate which an earlier round's fix covers
// ends at the next sweep with the duplicate closed (WP-1853: #582 rested on
// "c6974 came back").
func TestRestEndsWhenItsNamedCommentIsCoveredByAFix(t *testing.T) {
	be := newBabysitEnv(t)
	be.sg.threads = []ReviewThread{
		{ID: "T1", Path: "app/export.go", Line: 4, Comments: []ThreadComment{{ID: "501", Author: "coderabbitai[bot]", Body: coverBody, SHA: "7777777aaaa", At: time.Now()}}},
		{ID: "T2", Path: "app/export.go", Line: 4, Comments: []ThreadComment{{ID: "502", Author: "coderabbitai[bot]", Body: coverBody, SHA: "7777777aaaa", At: time.Now()}}},
	}
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	old, dup := be.comment("501").Ref, be.comment("502").Ref
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{old}, Verdict: VerdictRejected, Note: "It builds; the claim doesn't hold."}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET head_sha = '8888888bbbb' WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	pr = be.pr(7)
	b := be.babysit()
	b.Rounds = append(b.Rounds,
		BabysitRound{N: 1, SHA: "7777777aaaa", At: time.Now(), Comments: []string{old}, Pushed: true, PushSHA: "8888888bbbb"},
		BabysitRound{N: 2, SHA: "8888888bbbb", At: time.Now(), Comments: []string{dup}, Outcome: "not fixed"})
	be.s.parkBabysit(be.ctx, b, pr, dup+" (app/export.go) came back after the assessor's fix in round 1", "", nil, false, []string{dup}, nil)
	if b = be.babysit(); !parkedOn(b, pr.HeadSHA) || !resting(lastRound(b)) {
		t.Fatalf("not resting: %s %+v", b.State, lastRound(b))
	}
	be.step()
	b = be.babysit()
	if c := be.comment("502"); !c.Dealt || c.Verdict != VerdictFixed {
		t.Fatalf("the duplicate stays open: %s dealt %v", c.Verdict, c.Dealt)
	}
	if parkedOn(b, pr.HeadSHA) || b.State == BabysitResting {
		t.Fatalf("the rest outlasted its covered comment: %s %q %+v", b.State, b.Wait, lastRound(b))
	}
}

var restFailing = CommitCheck{Name: "ci / test", State: CheckFailed, Description: "Failing after 9m", URL: "https://ci.example.com/run/1"}

// A park whose reason names a check the round failed on is over that check
// too: it records no named comments, so settling one can't end it (WP-1853).
func TestParkNamedOnlyWhenTheReasonNamesNoFailedCheck(t *testing.T) {
	be := newBabysitEnv(t)
	be.sg.threads = humanThread()
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.checks(pr.HeadSHA, restFailing) // the head really has the failing check
	ref := be.comment("501").Ref
	b := be.babysit()
	b.Rounds = append(b.Rounds, BabysitRound{N: 1, SHA: pr.HeadSHA, Checks: []string{"ci / test"}, Comments: []string{ref}, Outcome: "not fixed"})
	be.s.parkBabysit(be.ctx, b, pr, "ci / test still fails and "+ref+" is open", "", []string{"ci / test"}, false, []string{ref}, nil)
	if r := lastRound(be.babysit()); !resting(r) || len(r.ParkNamed) != 0 {
		t.Fatalf("a park naming its failed check records %v", r.ParkNamed)
	}
	b = be.babysit()
	be.s.parkBabysit(be.ctx, b, pr, ref+" (app/export.go) came back", "", []string{"ci / test"}, false, []string{ref}, nil)
	if r := lastRound(be.babysit()); !slices.Equal(r.ParkNamed, []string{ref}) {
		t.Fatalf("a park naming only a comment records %v", r.ParkNamed)
	}
	// A conflict stands whatever becomes of the comment.
	b = be.babysit()
	be.s.parkBabysit(be.ctx, b, pr, ref+" (app/export.go) came back", "", nil, true, []string{ref}, nil)
	if r := lastRound(be.babysit()); !resting(r) || len(r.ParkNamed) != 0 {
		t.Fatalf("a park over a conflict too records %v", r.ParkNamed)
	}
}

// Rests that are not rests, and rests with more than one thing named, are not
// ended by one of them (WP-1853).
func TestParkNamedSettledOnlyWhenAllNamedAreClosed(t *testing.T) {
	be := newBabysitEnv(t)
	be.sg.threads = []ReviewThread{
		{ID: "T1", Path: "app/export.go", Line: 4, Comments: []ThreadComment{{ID: "501", Author: "alice", Body: "Handle empty rows.", SHA: "7777777aaaa", At: time.Now()}}},
		{ID: "T2", Path: "app/export.go", Line: 9, Comments: []ThreadComment{{ID: "502", Author: "alice", Body: "Close the file.", SHA: "7777777aaaa", At: time.Now()}}},
	}
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	pr := be.openMine()
	be.start(pr)
	be.endAudit(box, "done", [2]string{"medium", "No limit on rows"})
	todo, err := be.s.auditTodoErr(be.ctx, pr.ID)
	if err != nil || len(todo) != 1 {
		t.Fatalf("todo = %+v %v", todo, err)
	}
	finding, one, two := todo[0].ID, be.comment("501").Ref, be.comment("502").Ref
	b := be.babysit()
	b.Rounds = append(b.Rounds, BabysitRound{N: 1, SHA: pr.HeadSHA, Comments: []string{one, two}, Findings: []string{finding}, Outcome: "not fixed"})
	be.s.parkBabysit(be.ctx, b, pr, one+" and "+two+" and "+finding+" came back", "", nil, false, []string{one, two}, []string{finding})
	r := lastRound(be.babysit())
	if !resting(r) || len(r.ParkNamed) != 3 {
		t.Fatalf("park = %+v", r)
	}
	reject := func(ref string) {
		t.Helper()
		if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{ref}, Verdict: "rejected", Note: "It builds; the claim doesn't hold."}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
	}
	settled := func() string { return be.s.parkNamedSettled(be.ctx, be.pr(7), lastRound(be.babysit())) }
	reject(one)
	if got := settled(); got != "" {
		t.Errorf("one of three closed: %q", got)
	}
	reject(two)
	if got := settled(); got != "" {
		t.Errorf("the audit finding is still open: %q", got)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE code_audit_findings SET state = 'dismissed', note = 'checked' WHERE audit_id = ?`, be.auditID()); err != nil {
		t.Fatal(err)
	}
	if got := settled(); !strings.Contains(got, "is no longer open") {
		t.Errorf("all three closed: %q", got)
	}
	// A park that asked a person is not a rest: the comment's closing doesn't
	// end it.
	b = be.babysit()
	r = lastRound(b)
	r.Question, r.Because, r.RestUntil, r.RestedAt = "Ship it?", "A product call.", time.Time{}, time.Time{}
	if got := be.s.parkNamedSettled(be.ctx, be.pr(7), r); got != "" {
		t.Errorf("a person's park ended by its named comments: %q", got)
	}
}

// A reason naming only what the round just closed records nothing to wait
// for: the rest isn't ended by it at the next sweep.
func TestParkNamedIgnoresWhatIsAlreadyClosed(t *testing.T) {
	be := newBabysitEnv(t)
	be.sg.threads = humanThread()
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	ref := be.comment("501").Ref
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{ref}, Verdict: "rejected", Note: "It builds; the claim doesn't hold."}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	b := be.babysit()
	b.Rounds = append(b.Rounds, BabysitRound{N: 1, SHA: pr.HeadSHA, Comments: []string{ref}, Outcome: "not fixed"})
	be.s.parkBabysit(be.ctx, b, pr, ref+" was rejected; waiting on the nightly job", "", nil, false, []string{ref}, nil)
	r := lastRound(be.babysit())
	if !resting(r) || len(r.ParkNamed) != 0 {
		t.Fatalf("park = %+v", r)
	}
}

// A rest ended early by what it named says so in the log and in the reply the
// assessor reads.
func TestRestEndsWhenNamedIsClosedSaysNoLongerOpen(t *testing.T) {
	be, pr, ref := parkedOnNamedComment(t)
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{ref}, Verdict: "rejected", Note: "It builds; the claim doesn't hold."}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.step()
	if r := lastRound(be.babysit()); !strings.Contains(r.Reply, "is no longer open") || strings.Contains(r.Reply, "dealt with") {
		t.Fatalf("reply = %q (head %s)", r.Reply, short(pr.HeadSHA))
	}
}

// The assessor is asked to name the comments and findings a Wait: is about.
func TestAssessorPromptAsksForTheIDsOfAWait(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	be.start(pr)
	p := be.s.assessorPrompt(be.ctx, be.babysit(), pr, &BabysitRound{N: 1}, &PRTodo{}, "why")
	if !strings.Contains(p, "`Wait: …`") || !strings.Contains(p, "IDs of the review comments or audit findings") {
		t.Errorf("the Wait: line doesn't ask for ids:\n%s", p)
	}
	if !strings.Contains(p, dependencyAgeRule) {
		t.Errorf("the assessor isn't told to wait out a dependency-age failure:\n%s", p)
	}
	for _, want := range []string{"without `--for`", "agent provenance", "Never ask a person to create a task on your behalf"} {
		if !strings.Contains(p, want) {
			t.Errorf("the assessor prompt lacks %q:\n%s", want, p)
		}
	}
}

// The rest's own re-run (restOver) doesn't repeat a re-run the flake gate
// made on the head during the rest, and the flake gate doesn't repeat the
// rest's.
func TestRestRerunsOncePerHead(t *testing.T) {
	// A park over a failing check alone, resting; the head's check fails
	// afterwards, for the first time.
	setup := func() (*bsEnv, *PullRequest) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		b.Rounds = append(b.Rounds, BabysitRound{N: 1, SHA: pr.HeadSHA, Checks: []string{"ci / test"}, Outcome: "not fixed"})
		be.s.parkBabysit(be.ctx, b, pr, "ci / test keeps failing", "", []string{"ci / test"}, false, nil, nil)
		if r := lastRound(be.babysit()); !resting(r) || !slices.Equal(r.ParkedChecks, []string{"ci / test"}) {
			t.Fatalf("park = %+v", r)
		}
		return be, pr
	}
	// The flake gate re-ran it during the rest; when the rest's time ends its
	// own re-run is not made again.
	be, pr := setup()
	be.checks(pr.HeadSHA, restFailing)
	if n := len(be.retries()); n != 1 {
		t.Fatalf("flake re-run: retries %v", be.retries())
	}
	be.setClock(lastRound(be.babysit()).RestUntil.Add(time.Second))
	be.step()
	if n := len(be.retries()); n != 1 {
		t.Errorf("the rest's own re-run came on top of the flake gate's: %v", be.retries())
	}
	// The rest's own re-run is made first; the flake gate leaves the head alone.
	be, pr = setup()
	be.setClock(lastRound(be.babysit()).RestUntil.Add(time.Second))
	be.checks(pr.HeadSHA, restFailing)
	if n := len(be.retries()); n != 1 {
		t.Fatalf("the rest's re-run: retries %v", be.retries())
	}
	if r := lastRound(be.babysit()); r.RerunAt.IsZero() {
		t.Fatalf("no RerunAt: %+v", r)
	}
	be.step()
	if n := len(be.retries()); n != 1 {
		t.Errorf("the flake gate re-ran what the rest already re-ran: %v", be.retries())
	}
}
