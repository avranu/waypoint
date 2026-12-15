package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSummaryAsks(t *testing.T) {
	cases := []struct {
		name, msg string
		want      []string
	}{
		{"a waiting section and its bullets", "Shipped #140.\n\n**Waiting on you:**\n- Approve the runner install on runner1\n- Pick a name for the tab\n\nEverything else is done.",
			[]string{"Approve the runner install on runner1", "Pick a name for the tab"}},
		{"the item after the colon", "Done.\n\nWaiting on you: the prod deploy of v0.21 (it needs your SSH key).", []string{"the prod deploy of v0.21 (it needs your SSH key)."}},
		{"a heading", "## What changed\nStuff.\n\n## Decisions for you\n1. Keep the old endpoint for a week?\n", []string{"Keep the old endpoint for a week?"}},
		{"a decision mid-message", "I added the flag. Should I also remove the old one from the docs? The tests pass.", []string{"Should I also remove the old one from the docs?"}},
		{"nothing waits", "Done. Nothing is waiting on you.\n\nWaiting on you: nothing.", nil},
		{"a courtesy", "Merged. Let me know if you see any problems with it.", nil},
		{"code is ignored", "Ran it:\n```\nShould I retry? [y/N]\n```\nAll green.", nil},
		{"plain report", "Fixed the race in the merge queue and added a test. PR #141 is armed.", nil},
		{"the dash form", "Done.\n\nWaiting on you — rotate the forge token before Friday.", []string{"rotate the forge token before Friday."}},
		{"a paragraph under the heading", "Done.\n\nWaiting on you:\nRotate the forge token before Friday.\n\nCI is green.", []string{"Rotate the forge token before Friday."}},
		{"a table", "Waiting on you:\n\n| What | Why |\n|---|---|\n| Rotate the token | it expires |\n", []string{"Rotate the token: it expires"}},
		{"negations", "Waiting on you: no action needed.\n\n## Open questions\n- N/A\n\nWaiting on you: nobody.", nil},
		{"unchanged recaps", "Waiting on you: unchanged from earlier.\n\nAll healthy. The items waiting on you are unchanged: the guard is off.", nil},
		{"a recap under a heading's items", "Waiting on you:\n- Rotate the token\nOpen questions: none.", []string{"Rotate the token"}},
		{"no changes, then an ask", "No changes to the plan; still waiting on your approval to merge.", []string{"No changes to the plan; still waiting on your approval to merge."}},
		{"no new, then an ask", "No new test failures, waiting on your call.", []string{"No new test failures, waiting on your call."}},
		{"unchanged, then an ask", "Waiting on you: same as before, pick a region.", []string{"same as before, pick a region."}},
		{"status recaps unchanged", "The items waiting on you are unchanged: the guard is still off, and R-672 is open.\n\n**Waiting on you:** unchanged from earlier.\n\nOpen questions: none.", nil},
		{"waiting with second-clause nothing", "Still waiting on you to pick a region; nothing else is blocked.", []string{"Still waiting on you to pick a region; nothing else is blocked."}},
	}
	for _, c := range cases {
		got := summaryAsks(c.msg)
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// The summary of a finished task is kept, its unfiled asks filed once as
// one auto request; asks a request of the session covers are not; a person
// reads them and marks them read.
func TestTaskSummariesAndUnfiledAsks(t *testing.T) {
	te := newTaskEnv(t, "")
	p := te.project(te.admin, "App", "")
	a := te.issue(te.admin, IssueInput{Project: p.Key, Title: "First", Agent: "claude"})
	if _, err := te.s.AgentTake(te.ctx, te.ag, a.Key, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := te.s.CreateRequest(te.ctx, te.ag, RequestInput{Kind: RequestQuestion, Title: "May I install the runner on runner1?", Questions: []Question{{Question: "May I install the runner on runner1?"}}}); err != nil {
		t.Fatal(err)
	}
	stopMsg := func(msg string) {
		t.Helper()
		te.setClock(te.clockNow().Add(time.Minute))
		if _, err := te.s.SessionHook(te.ctx, te.ag, []HookEvent{hook("box", te.cli, "Stop", func(h *HookEvent) { h.LastMessage = msg })}); err != nil {
			t.Fatal(err)
		}
	}
	stopMsg("Working on it.")
	var n int
	if err := te.s.db.R.QueryRow(`SELECT count(*) FROM task_summaries`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("a summary before the task was done: %d", n)
	}
	if _, err := te.s.AgentDone(te.ctx, te.ag, a.Key, AgentDoneInput{}); err != nil {
		t.Fatal(err)
	}
	msg := "Shipped " + a.Key + " as #12.\n\nWaiting on you:\n- Install the runner on runner1 (asked as a request)\n- Rotate the forge token before Friday\n"
	stopMsg(msg)
	page, err := te.s.TaskSummaries(te.ctx, te.admin, TaskSummaryQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Summaries) != 1 || page.Unreviewed != 1 {
		t.Fatalf("summaries = %+v", page)
	}
	s := page.Summaries[0]
	if s.Issue == nil || s.Issue.Key != a.Key || !strings.Contains(s.Body, "Shipped") || len(s.Asks) != 1 || !strings.Contains(s.Asks[0], "Rotate the forge token") || s.Request == "" {
		t.Fatalf("summary = %+v", s)
	}
	var title, body, source string
	if err := te.s.db.R.QueryRow(`SELECT title, body, source FROM requests WHERE id = (SELECT request_id FROM task_summaries)`).Scan(&title, &body, &source); err != nil {
		t.Fatal(err)
	}
	if source != requestAuto || !strings.Contains(body, "Rotate the forge token") {
		t.Errorf("linked request %q (%s): %q", title, source, body)
	}
	stopMsg(msg + "\nAlso: CI is green.")
	if err := te.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE source = ?`, requestAuto).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("auto requests = %d, want 1", n)
	}
	if _, err := te.s.SessionHook(te.ctx, te.ag, []HookEvent{hook("box", te.cli, "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "thanks, what was #12 again?" })}); err != nil {
		t.Fatal(err)
	}
	stopMsg("It's the merge-queue fix.")
	page, _ = te.s.TaskSummaries(te.ctx, te.admin, TaskSummaryQuery{})
	if !strings.Contains(page.Summaries[0].Body, "CI is green") {
		t.Errorf("a reply to the person replaced the summary: %q", page.Summaries[0].Body)
	}
	if ap, err := te.s.TaskSummaries(te.ctx, te.ag, TaskSummaryQuery{}); err != nil || len(ap.Summaries) != 1 || ap.Unreviewed != 1 {
		t.Errorf("an agent reading the summaries: %+v %v", ap, err)
	}
	job := *te.ag
	job.Scope = map[int64]int{}
	if ap, err := te.s.TaskSummaries(te.ctx, &job, TaskSummaryQuery{}); err != nil || len(ap.Summaries) != 0 || ap.Unreviewed != 0 {
		t.Errorf("a job elsewhere: %+v %v", ap, err)
	}
	if _, err := te.s.db.W.Exec(`UPDATE issues SET draft = 1 WHERE id = ?`, s.Issue.ID); err != nil {
		t.Fatal(err)
	}
	if ap, err := te.s.TaskSummaries(te.ctx, te.ag, TaskSummaryQuery{}); err != nil || len(ap.Summaries) != 0 || ap.Unreviewed != 0 {
		t.Errorf("an agent and a draft's summary: %+v %v", ap, err)
	}
	if ap, err := te.s.TaskSummaries(te.ctx, te.admin, TaskSummaryQuery{}); err != nil || len(ap.Summaries) != 1 {
		t.Errorf("the person and a draft's summary: %+v %v", ap, err)
	}
	if _, err := te.s.db.W.Exec(`UPDATE issues SET draft = 0 WHERE id = ?`, s.Issue.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := te.s.ReviewTaskSummaries(te.ctx, te.admin, nil, true, "", false); err != nil || n != 1 {
		t.Fatalf("review all = %d %v", n, err)
	}
	page, _ = te.s.TaskSummaries(te.ctx, te.admin, TaskSummaryQuery{})
	if len(page.Summaries) != 0 || page.Unreviewed != 0 {
		t.Errorf("after review: %+v", page)
	}
	if page, _ = te.s.TaskSummaries(te.ctx, te.admin, TaskSummaryQuery{All: true}); len(page.Summaries) != 1 || page.Summaries[0].ReviewedAt == nil {
		t.Errorf("all = %+v", page.Summaries)
	}
}

func TestTaskSummarySkipsAutoFilingOnSubagentAndDelegatedStops(t *testing.T) {
	for name, mod := range map[string]func(*HookEvent){
		"subagent":             func(h *HookEvent) { h.AgentID = "sub-1" },
		"reviewer agent main":  func(h *HookEvent) { h.AgentType = "adversarial-review" },
		"read-only runner job": func(h *HookEvent) { h.ReadOnly = true },
	} {
		t.Run(name+" stop neither overwrites summary nor files summary asks", func(t *testing.T) {
			te := newTaskEnv(t, "")
			p := te.project(te.admin, "App", "")
			a := te.issue(te.admin, IssueInput{Project: p.Key, Title: "First", Agent: "claude"})
			if _, err := te.s.AgentTake(te.ctx, te.ag, a.Key, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := te.s.AgentDone(te.ctx, te.ag, a.Key, AgentDoneInput{}); err != nil {
				t.Fatal(err)
			}
			te.setClock(te.clockNow().Add(time.Minute))
			if _, err := te.s.SessionHook(te.ctx, te.ag, []HookEvent{
				hook("box", te.cli, "Stop", func(h *HookEvent) {
					mod(h)
					h.LastMessage = "Review report.\n\n## Open questions\n- Should we dedupe concurrent runs?"
				}),
			}); err != nil {
				t.Fatal(err)
			}
			page, err := te.s.TaskSummaries(te.ctx, te.admin, TaskSummaryQuery{})
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Summaries) != 0 {
				t.Fatalf("%s Stop recorded task summary: %+v", name, page.Summaries)
			}
			var autoCount int
			if err := te.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE source = ?`, requestAuto).Scan(&autoCount); err != nil {
				t.Fatal(err)
			}
			if autoCount != 0 {
				t.Fatalf("%s Stop auto-filed %d requests via summary asks", name, autoCount)
			}
		})
	}

	t.Run("delegated turn after AgentDone does not auto-file summary asks", func(t *testing.T) {
		te := newTaskEnv(t, "")
		p := te.project(te.admin, "App", "")
		a := te.issue(te.admin, IssueInput{Project: p.Key, Title: "Delegated", Agent: "claude"})
		if _, err := te.s.SessionHook(te.ctx, te.ag, []HookEvent{
			hook("box", te.cli, "UserPromptSubmit", func(h *HookEvent) {
				h.Prompt = `[T3 Code: the agent in T3 thread "31c33355-1851-45ba-ae58-941464e206dc" sent this message, not the user.]` + "\n\nFix " + a.Key
			}),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := te.s.AgentTake(te.ctx, te.ag, a.Key, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := te.s.AgentDone(te.ctx, te.ag, a.Key, AgentDoneInput{}); err != nil {
			t.Fatal(err)
		}
		te.setClock(te.clockNow().Add(time.Minute))
		if _, err := te.s.SessionHook(te.ctx, te.ag, []HookEvent{
			hook("box", te.cli, "Stop", func(h *HookEvent) {
				h.LastMessage = "Shipped " + a.Key + ".\n\nWaiting on you:\n- Rotate the forge token before Friday"
			}),
		}); err != nil {
			t.Fatal(err)
		}
		var autoCount int
		if err := te.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE source = ?`, requestAuto).Scan(&autoCount); err != nil {
			t.Fatal(err)
		}
		if autoCount != 0 {
			t.Fatalf("delegated turn auto-filed %d requests via summary asks", autoCount)
		}
	})
}

// Autopilot types its review into the task's own session, which fixes what it
// finds: the asks that turn ends on file, as any turn's do.
func TestTaskSummaryFilesAsksAfterAutopilotReviewPrompt(t *testing.T) {
	te := newTaskEnv(t, "")
	p := te.project(te.admin, "App", "")
	a := te.issue(te.admin, IssueInput{Project: p.Key, Title: "Reviewed", Agent: "claude"})
	if _, err := te.s.AgentTake(te.ctx, te.ag, a.Key, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := te.s.AgentDone(te.ctx, te.ag, a.Key, AgentDoneInput{}); err != nil {
		t.Fatal(err)
	}
	started, err := te.s.SessionHook(te.ctx, te.ag, []HookEvent{hook("box", te.cli, "SessionStart", nil)})
	if err != nil {
		t.Fatal(err)
	}
	revPrompt := "Waypoint autopilot review of " + a.Key + ": assess the findings and fix them."
	if err := te.s.write(te.ctx, te.admin, func(t *tx) error {
		return recordTyped(te.ctx, t, started.Session, TypedReview, revPrompt, te.clockNow().UnixMilli(), typedTTL)
	}); err != nil {
		t.Fatal(err)
	}
	te.setClock(te.clockNow().Add(time.Second))
	if _, err := te.s.SessionHook(te.ctx, te.ag, []HookEvent{
		hook("box", te.cli, "UserPromptSubmit", func(h *HookEvent) { h.Prompt = revPrompt }),
	}); err != nil {
		t.Fatal(err)
	}
	te.setClock(te.clockNow().Add(time.Minute))
	if _, err := te.s.SessionHook(te.ctx, te.ag, []HookEvent{
		hook("box", te.cli, "Stop", func(h *HookEvent) {
			h.LastMessage = "Fixed two findings.\n\nDecisions needed:\n- Rotate the forge token before Friday"
		}),
	}); err != nil {
		t.Fatal(err)
	}
	var typed string
	if err := te.s.db.R.QueryRow(`SELECT coalesce(typed_kind, '') FROM session_events WHERE session_id = ? AND kind = 'prompt' ORDER BY id DESC LIMIT 1`, started.Session).Scan(&typed); err != nil {
		t.Fatal(err)
	}
	if typed != TypedReview {
		t.Fatalf("review prompt typed_kind = %q, want %q", typed, TypedReview)
	}
	var autoCount int
	if err := te.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE source = ?`, requestAuto).Scan(&autoCount); err != nil {
		t.Fatal(err)
	}
	if autoCount != 1 {
		t.Fatalf("review turn auto-filed %d requests via summary asks, want 1", autoCount)
	}
}

// Audit 4089.1: once autopilot's typed review has started its round, the
// review's Stops are its report, not the task's summary, but what they say
// waits on a person still files, once; a subagent's Stop in the round files
// nothing.
func TestReviewRoundStopFilesItsAsks(t *testing.T) {
	a := startedReviewRound(t)
	autoCount := func() int {
		t.Helper()
		var n int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE source = ?`, requestAuto).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	a.setClock(a.clockNow().Add(10 * time.Second))
	if _, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", a.cli, "Stop", func(h *HookEvent) {
		h.AgentID = "sub-1"
		h.LastMessage = "Findings.\n\nWaiting on you:\n- Rotate the forge token before Friday"
	})}); err != nil {
		t.Fatal(err)
	}
	if n := autoCount(); n != 0 {
		t.Fatalf("a subagent's Stop in the review filed %d requests, want 0", n)
	}
	// "Decisions needed" is a heading the summary reads and the trailing
	// question rule doesn't, so this request is the summary path's.
	report := "Fixed two findings.\n\nDecisions needed:\n- Rotate the forge token before Friday\n- The production deploy window"
	a.stopWith(report)
	if n := autoCount(); n != 1 {
		t.Fatalf("the review's Waiting-on-you filed %d requests, want 1", n)
	}
	var questions int
	if err := a.s.db.R.QueryRow(`SELECT json_array_length(json_extract(payload, '$.questions')) FROM requests WHERE source = ?`, requestAuto).Scan(&questions); err != nil {
		t.Fatal(err)
	}
	if questions != 2 {
		t.Fatalf("the request holds %d questions, want 2", questions)
	}
	var body string
	if err := a.s.db.R.QueryRow(`SELECT body FROM task_summaries ORDER BY id DESC LIMIT 1`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if body != "Shipped." {
		t.Fatalf("the review's report replaced the task summary: %q", body)
	}
	a.stopWith(report)
	if n := autoCount(); n != 1 {
		t.Fatalf("a later review Stop repeating the list filed again: %d requests, want 1", n)
	}
}

// startedReviewRound finishes a task whose summary is "Shipped." and starts
// autopilot's typed review of it in the task's session.
func startedReviewRound(t *testing.T) *apEnv {
	t.Helper()
	a := reviewAPEnv(t)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "First", Agent: "claude"})
	a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Second", Agent: "claude"})
	a.finish(first.Key)
	a.linkPR(first.ID, 7, "aaa")
	a.stopWith("Shipped.")
	id := a.step().reviewID.Int64
	a.tick(61 * time.Second)
	text := reviewPromptText(first.Key, DefaultReviewPrompt)
	a.record(TypedReview, text)
	a.prompt(pasted(text))
	if r := a.round(id); r.state != RoundRunning {
		t.Fatalf("setup: the typed review didn't start its round: %+v", r)
	}
	a.jobDone(1, AutopilotJobResult{Outcome: "reviewing"})
	return a
}

// Audit 4118.2: a review Stop that lists asks and ends on another question
// files one request holding all of them.
func TestReviewRoundStopFilesListedAsksWithItsClosingQuestion(t *testing.T) {
	a := startedReviewRound(t)
	a.setClock(a.clockNow().Add(10 * time.Second))
	a.stopWith("Decisions needed:\n- Rotate the forge token\n- The deploy window\n\nShould I also bump the Go version?")
	rows, err := a.s.db.R.Query(`SELECT payload FROM requests WHERE source = ?`, requestAuto)
	if err != nil {
		t.Fatal(err)
	}
	var payloads []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		payloads = append(payloads, p)
	}
	rows.Close()
	if len(payloads) != 1 {
		t.Fatalf("the Stop filed %d auto requests, want 1", len(payloads))
	}
	var p requestPayload
	if err := json.Unmarshal([]byte(payloads[0]), &p); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, q := range p.Questions {
		got = append(got, q.Question)
	}
	for _, want := range []string{"Go version", "forge token", "deploy window"} {
		if !slices.ContainsFunc(got, func(q string) bool { return strings.Contains(q, want) }) {
			t.Fatalf("the request's questions %q miss %q", got, want)
		}
	}
}

// Audit 4118.1: a later Stop of the agent's own that repeats the asks keeps
// the summary's asks and its request, as before the review's asks filed.
func TestTaskSummaryKeepsAsksWhenALaterStopRepeatsThem(t *testing.T) {
	te := newTaskEnv(t, "")
	msg := "Shipped.\n\nDecisions needed:\n- Rotate the forge token before Friday\n- The production deploy window"
	stopWithSummary(t, te, msg)
	te.setClock(te.clockNow().Add(time.Minute))
	if _, err := te.s.SessionHook(te.ctx, te.ag, []HookEvent{hook("box", te.cli, "Stop", func(h *HookEvent) { h.LastMessage = msg })}); err != nil {
		t.Fatal(err)
	}
	page, err := te.s.TaskSummaries(te.ctx, te.admin, TaskSummaryQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Summaries) != 1 {
		t.Fatalf("summaries = %d, want 1", len(page.Summaries))
	}
	if ts := page.Summaries[0]; len(ts.Asks) == 0 || ts.Request == "" {
		t.Fatalf("the repeated Stop emptied the summary's asks or request: asks %q, request %q", ts.Asks, ts.Request)
	}
}

// stopWithSummary finishes a task and reports a Stop whose last message is msg.
func stopWithSummary(t *testing.T, te *taskEnv, msg string) {
	t.Helper()
	p := te.project(te.admin, "App", "")
	a := te.issue(te.admin, IssueInput{Project: p.Key, Title: "First", Agent: "claude"})
	if _, err := te.s.AgentTake(te.ctx, te.ag, a.Key, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := te.s.AgentDone(te.ctx, te.ag, a.Key, AgentDoneInput{}); err != nil {
		t.Fatal(err)
	}
	te.setClock(te.clockNow().Add(time.Minute))
	if _, err := te.s.SessionHook(te.ctx, te.ag, []HookEvent{hook("box", te.cli, "Stop", func(h *HookEvent) { h.LastMessage = msg })}); err != nil {
		t.Fatal(err)
	}
}

// More asks than a request holds are read whole; the first the request holds
// are filed as one request, and a refusal is logged, not a failed Stop. (A
// Stop's own trailing-question rule can file first, so this calls the filing
// step itself.)
func TestTaskSummaryWithMoreAsksThanARequestHolds(t *testing.T) {
	te := newTaskEnv(t, "")
	logs := &bytes.Buffer{}
	te.s.log = slog.New(slog.NewTextHandler(logs, nil))
	var msg string
	for _, ask := range []string{"The runner install on runner1", "The forge token rotation before Friday", "A name for the new tab", "The production deploy window", "How long audit logs are retained", "A billing contact for the invoices", "The mirror host for backups", "The license key renewal", "The domain registration renewal"} {
		msg += "- " + ask + "\n"
	}
	asks := summaryAsks("Waiting on you:\n" + msg)
	if len(asks) != 9 {
		t.Fatalf("a summary with 9 asks reads %d, want 9", len(asks))
	}
	file := func(asks []string) error {
		return te.s.write(te.ctx, te.ag, func(tx *tx) error {
			x, err := te.s.sessionByID(te.ctx, tx, te.ag, te.session)
			if err != nil {
				return err
			}
			_, err = te.s.fileSummaryAsks(te.ctx, tx, te.ag, x, "WP-1", asks, te.s.nowMS())
			return err
		})
	}
	if err := file(asks); err != nil {
		t.Fatalf("filing more asks than a request holds: %v, want the refusal logged", err)
	}
	if !strings.Contains(logs.String(), "summary asks refused") {
		t.Fatalf("the refusal isn't logged: %q", logs.String())
	}
	if err := file(asks[:maxRequestQuestions]); err != nil {
		t.Fatalf("filing a summary's asks: %v", err)
	}
	var n, questions int
	if err := te.s.db.R.QueryRow(`SELECT count(*), coalesce(max(json_array_length(json_extract(payload, '$.questions'))), 0) FROM requests WHERE source = ?`, requestAuto).Scan(&n, &questions); err != nil {
		t.Fatal(err)
	}
	if n != 1 || questions != maxRequestQuestions {
		t.Errorf("auto requests = %d with %d questions, want 1 with %d", n, questions, maxRequestQuestions)
	}
}

// Open requests have no 200-request cap: creating more than 200 open requests
// and filing summary asks past 200 both succeed (WP-2209).
func TestTaskSummaryAsksPast200OpenRequests(t *testing.T) {
	te := newTaskEnv(t, "")
	logs := &bytes.Buffer{}
	te.s.log = slog.New(slog.NewTextHandler(logs, nil))
	const existing = 205
	for i := range existing {
		title := fmt.Sprintf("Open question number %d zq%dx", i, i*7919)
		if _, _, err := te.s.CreateRequest(te.ctx, te.ag, RequestInput{Kind: RequestQuestion, Title: title, Questions: []Question{{Question: title}}}); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	stopWithSummary(t, te, "Shipped it.\n\nWaiting on you:\n- Rotate the forge token before Friday\n")
	var n int
	if err := te.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE source = ?`, requestAuto).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("auto requests = %d past 200 open requests, want 1", n)
	}
	var summaries, linked int
	if err := te.s.db.R.QueryRow(`SELECT count(*), count(request_id) FROM task_summaries`).Scan(&summaries, &linked); err != nil {
		t.Fatal(err)
	}
	if summaries != 1 || linked != 1 {
		t.Errorf("summaries = %d with %d linked to a request, want 1 with 1", summaries, linked)
	}
	if strings.Contains(logs.String(), "summary asks refused") {
		t.Errorf("unexpected refusal log: %q", logs.String())
	}
}
