package core

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
)

const autoMsg = "The depot's pin is 1.7 m outside the Admin Building. Should a pin with no containing building fall back to the nearest one within 5 m?"

func (r *reqEnv) stopWith(msg string) {
	r.t.Helper()
	ev := hook("box", "cli-1", "Stop", func(h *HookEvent) { h.LastMessage = msg })
	if _, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{ev}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *reqEnv) prompt() {
	r.t.Helper()
	ev := hook("box", "cli-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "go on" })
	if _, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{ev}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *reqEnv) requests(state string) []*Request {
	r.t.Helper()
	page, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{State: state})
	if err != nil {
		r.t.Fatal(err)
	}
	return page.Requests
}

func (r *reqEnv) notices() int {
	var n int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE kind = ?`, NotifyRequest).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func TestStopFilesTrailingQuestionOnce(t *testing.T) {
	r := newReqEnv(t)
	tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
	r.stopWith("Done. All tests pass.")
	if n := len(r.requests("all")); n != 0 {
		t.Fatalf("a plain message filed %d requests", n)
	}
	tick(time.Second)
	r.stopWith(autoMsg)
	list := r.requests("open")
	if len(list) != 1 {
		t.Fatalf("filed %d requests, want 1", len(list))
	}
	q := list[0]
	if q.Kind != RequestQuestion || !q.Auto || q.Title != "Should a pin with no containing building fall back to the nearest one within 5 m?" ||
		len(q.Questions) != 1 || len(q.Questions[0].Choices) != 0 || q.Session == nil || !strings.Contains(q.Body, "1.7 m outside") || !strings.Contains(q.Body, "automatically") {
		t.Fatalf("request: %+v", q)
	}
	tick(time.Second)
	r.stopWith(autoMsg)
	if n := len(r.requests("all")); n != 1 {
		t.Fatalf("a second Stop of the turn filed again: %d", n)
	}
}

func TestStopSkipsWhenAgentAlreadyAsked(t *testing.T) {
	r := newReqEnv(t)
	tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
	r.ask(RequestInput{Kind: RequestQuestion, Title: "Which database?", Questions: choiceQ()})
	tick(time.Second)
	r.stopWith(autoMsg)
	if n := len(r.requests("all")); n != 1 {
		t.Fatalf("filed on top of the agent's own request: %d", n)
	}
	tick(time.Minute)
	r.prompt()
	tick(time.Minute)
	r.stopWith(autoMsg)
	if n := len(r.requests("all")); n != 2 {
		t.Fatalf("a later turn's question wasn't filed: %d", n)
	}
	tick(time.Minute)
	r.prompt()
	tick(time.Second)
	r.ask(RequestInput{Kind: RequestPermission, Title: "Allow Bash?", Tool: "Bash"})
	tick(time.Second)
	r.stopWith("Want me to squash the migrations before the release?")
	if n := len(r.requests("all")); n != 4 {
		t.Fatalf("a permission request suppressed the question: %d", n)
	}
}

// The same open question, restated every turn, is filed once; another one is
// filed, and so is the same one a day later.
func TestRestatedQuestionIsNotFiledAgain(t *testing.T) {
	r := newReqEnv(t)
	tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
	r.stopWith("Still open. Your call: releasing Quarry 0.3.17 so news caching reaches production.")
	if n := len(r.requests("all")); n != 1 {
		t.Fatalf("first: %d", n)
	}
	for _, msg := range []string{
		"Still open: your call, releasing Quarry 0.3.17 so news caching reaches production.",
		"**Your call:** releasing Quarry 0.3.17 so that news caching reaches production.",
	} {
		tick(time.Minute)
		r.prompt()
		tick(time.Second)
		r.stopWith(msg)
		if n := len(r.requests("all")); n != 1 {
			t.Fatalf("restated question filed again (%d): %s", n, msg)
		}
	}
	tick(time.Minute)
	r.prompt()
	tick(time.Second)
	r.stopWith("Want me to start on the Forgejo runner next?")
	if n := len(r.requests("all")); n != 2 {
		t.Fatalf("another question wasn't filed: %d", n)
	}
	q := r.requests("open")[0]
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "dismiss", NotAQuestion: true}); err != nil {
		t.Fatal(err)
	}
	tick(time.Minute)
	r.prompt()
	tick(time.Second)
	r.stopWith("Want me to start on the Forgejo runner next?")
	if n := len(r.requests("all")); n != 2 {
		t.Fatalf("a dismissed question was filed again: %d", n)
	}
	tick(25 * time.Hour)
	r.prompt()
	tick(time.Second)
	r.stopWith("Want me to start on the Forgejo runner next?")
	if n := len(r.requests("all")); n != 3 {
		t.Fatalf("a day later it should be filed again: %d", n)
	}
}

func TestSimilarTitles(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"Your call: releasing Quarry 0.3.17.", "Still open: your call, releasing Quarry 0.3.17", true},
		{"Which database should the tests use?", "Should the tests use sqlite?", false},
		{"", "", false},
	} {
		if got := similarTitles(c.a, c.b); got != c.want {
			t.Errorf("similarTitles(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

// Without recorded prompts (wp hook claude --no-prompts) the previous Stop
// bounds the turn: one auto-filed question mustn't silence every later one.
func TestAutoFilingWithoutPrompts(t *testing.T) {
	r := newReqEnv(t)
	tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
	r.stopWith("Merged. Want me to release 0.3.17?")
	tick(time.Minute)
	r.stopWith("Fixed. Should I delete the old branches?")
	if n := len(r.requests("all")); n != 2 {
		t.Fatalf("the second turn's question wasn't filed: %d", n)
	}
	tick(time.Minute)
	r.ask(RequestInput{Kind: RequestQuestion, Title: "Which cache backend?", Questions: choiceQ()})
	tick(time.Minute)
	r.stopWith("Done. Do you want the docs updated too?")
	if n := len(r.requests("all")); n != 3 {
		t.Fatalf("filed on top of the agent's own request: %d", n)
	}
}

func TestAutoQuestionExpiresOnPromptAndNotifiesLate(t *testing.T) {
	r := newReqEnv(t)
	tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
	sub := r.s.Hub.Subscribe(r.ana.User.ID)
	created := func() int {
		n := 0
		for {
			select {
			case e := <-sub.C:
				if e.Kind == EvRequestCreated {
					n++
				}
			default:
				return n
			}
		}
	}

	r.stopWith(autoMsg)
	if got := r.notices(); got != 0 {
		t.Fatalf("notified at once: %d", got)
	}
	tick(time.Minute)
	r.s.NotifyAutoQuestions(r.ctx)
	if got := r.notices(); got != 0 {
		t.Fatalf("notified before the delay: %d", got)
	}
	r.prompt()
	tick(autoQuestionDelay)
	r.s.NotifyAutoQuestions(r.ctx)
	if got := r.notices(); got != 0 {
		t.Fatalf("notified an expired question: %d", got)
	}
	if n := len(r.requests("expired")); n != 1 {
		t.Fatalf("expired: %d", n)
	}

	tick(time.Minute)
	r.stopWith("Want me to file these as tasks?")
	tick(autoQuestionDelay - time.Second)
	r.s.NotifyAutoQuestions(r.ctx)
	if got := r.notices(); got != 0 {
		t.Fatalf("notified early: %d", got)
	}
	if n := created(); n != 0 {
		t.Fatalf("request.created before the delay: %d", n)
	}
	tick(2 * time.Second)
	r.s.NotifyAutoQuestions(r.ctx)
	r.s.NotifyAutoQuestions(r.ctx)
	if got := r.notices(); got != 1 {
		t.Fatalf("notices after the delay: %d, want 1", got)
	}
	if n := created(); n != 1 {
		t.Fatalf("request.created after the delay: %d, want 1 (automations run on it)", n)
	}

	r.ask(RequestInput{Kind: RequestQuestion, Title: "Which database?", Questions: choiceQ()})
	if got := r.notices(); got != 2 {
		t.Fatalf("agent-filed request notices: %d, want 2", got)
	}
}

func TestNotAQuestionDismissal(t *testing.T) {
	r := newReqEnv(t)
	r.stopWith(autoMsg)
	q := r.requests("open")[0]
	got, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "dismiss", NotAQuestion: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != RequestDismissed || got.Note != notAQuestion {
		t.Fatalf("dismissed: %+v", got)
	}
}

// A decision made in the web reaches an idle agent at the start of its next
// turn, and at once through a runner when one can post to its inbox socket.
func TestDecisionReachesIdleAgent(t *testing.T) {
	r := newReqEnv(t)
	run := r.runner()
	run.noRunner = true
	tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
	q := r.ask(RequestInput{Kind: RequestQuestion, Title: "Which database?", Questions: choiceQ()})
	r.stopWith("Waiting on that.")
	tick(time.Second)
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "answer", Answers: []Answer{{Choices: []string{"sqlite"}}}}); err != nil {
		t.Fatal(err)
	}
	if len(run.jobs) != 0 {
		t.Fatalf("a job with no runner: %+v", run.jobs)
	}
	res, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("box", "cli-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "go on" })})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "sqlite") || len(res.Deliver) != 1 {
		t.Fatalf("the prompt didn't carry the answer: %q", res.Text)
	}
	res, err = r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("box", "cli-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "and then" })})
	if err != nil || res.Text != "" {
		t.Fatalf("delivered twice: %q %v", res.Text, err)
	}

	run.noRunner = false
	r.stopWith("Waiting on that.")
	q2 := r.ask(RequestInput{Kind: RequestQuestion, Title: "Which cache?", Blocking: true, Questions: []Question{{Question: "Which cache?", Choices: []Choice{{Label: "redis"}, {Label: "memory"}}}}})
	r.stopWith("Waiting on that.")
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q2.Ref, RequestDecision{Decision: "answer", Answers: []Answer{{Choices: []string{"redis"}}}}); err != nil {
		t.Fatal(err)
	}
	if len(run.jobs) != 1 || run.jobs[0].In.Kind != JobMessage || run.jobs[0].In.Source != sessionBatchSource || !strings.Contains(string(run.jobs[0].In.Input), "redis") {
		t.Fatalf("socket job: %+v", run.jobs)
	}
	res, err = r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("box", "cli-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "ok" })})
	if err != nil || res.Text != "" {
		t.Fatalf("repeated what the socket carried: %q %v", res.Text, err)
	}
	run.finish(r, 1, RunnerJob{State: "failed", Error: "no socket"})
	res, err = r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("box", "cli-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "ok?" })})
	if err != nil || !strings.Contains(res.Text, "redis") {
		t.Fatalf("a failed socket job left the answer undelivered: %q %v", res.Text, err)
	}
}

// An answer the agent isn't blocked on waits to share a wake-up (WP-209):
// until just before its prompt cache cools, or the next wake-up.
func TestDecisionWaitsToShareAWakeUp(t *testing.T) {
	r := newReqEnv(t)
	run := r.runner()
	q := r.ask(RequestInput{Kind: RequestQuestion, Title: "Which database?", Questions: choiceQ()})
	q2 := r.ask(RequestInput{Kind: RequestQuestion, Title: "Which cache?", Blocking: true, Questions: []Question{{Question: "Which cache?", Choices: []Choice{{Label: "redis"}, {Label: "memory"}}}}})
	r.stopWith("Waiting on that.")
	r.setClock(r.clockNow().Add(time.Minute))
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "answer", Answers: []Answer{{Choices: []string{"sqlite"}}}}); err != nil {
		t.Fatal(err)
	}
	r.s.CheckBabysits(r.ctx)
	r.s.releaseDueBatches(r.ctx)
	if len(run.jobs) != 0 {
		t.Fatalf("woke the agent at once: %+v", run.jobs)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q2.Ref, RequestDecision{Decision: "answer", Answers: []Answer{{Choices: []string{"redis"}}}}); err != nil {
		t.Fatal(err)
	}
	if len(run.jobs) != 1 || !strings.Contains(string(run.jobs[0].In.Input), "sqlite") || !strings.Contains(string(run.jobs[0].In.Input), "redis") {
		t.Fatalf("want one post with both: %+v", run.jobs)
	}

	r.prompt()
	q3 := r.ask(RequestInput{Kind: RequestQuestion, Title: "Which queue?", Questions: []Question{{Question: "Which queue?", Choices: []Choice{{Label: "nats"}, {Label: "sqlite"}}}}})
	r.stopWith("Waiting on that.")
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q3.Ref, RequestDecision{Decision: "answer", Answers: []Answer{{Choices: []string{"nats"}}}}); err != nil {
		t.Fatal(err)
	}
	r.setClock(r.clockNow().Add(cacheWarm - cacheMargin))
	r.s.CheckBabysits(r.ctx)
	r.s.releaseDueBatches(r.ctx)
	if len(run.jobs) != 2 || !strings.Contains(string(run.jobs[1].In.Input), "nats") {
		t.Fatalf("want it before the cache cools: %+v", run.jobs)
	}

	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{Kind: RequestQuestion, Title: "Never?", Followup: "never", Blocking: true, Questions: choiceQ()}); err == nil {
		t.Error("blocking with followup never")
	}
}

func TestStopSkipsReviewerChecklistAndSubagentTurns(t *testing.T) {
	const wpR650Report = `## Low, but they fail the repo's own checks

**13. Concurrent same-round duplicate helper runs.** ` + "`settleRoundSiblings`" + ` can reach ` + "`runTranscriptQualityReview`" + ` for several sibling audits in the same round. Nothing dedupes by round and check, so the LLM is called more than once and ` + "`insertHelperRuns`" + ` can write duplicate rows. This one is plausible but not reproduced. Confirm by settling two siblings concurrently and counting runs.

## Not verified
- The ` + "`ship_transcript_test.go`" + ` tests were not run.
- The ` + "`prAuditAtHead`" + ` interaction was not checked.`

	// WP:R-650 came from a T3 Code thread another agent's thread asked to act
	// as its reviewer: its one prompt carried T3's delegation header, the
	// session compacted, a background task's notification woke it, and its
	// main-thread Stop (no agent_id, no agent_type) ended on the report.
	t.Run("wp-r-650 report from a T3-delegated reviewer thread does not file", func(t *testing.T) {
		r := newReqEnv(t)
		tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
		ag := agentActor(r.ana, "anthropic/claude-code")
		delegated := `[T3 Code: the agent in T3 thread "mcp:b6b5c788-d221-4e19-adb6-d75fac18c230" sent this message, not the user.]` + "\n\nAct as the review sub-agent for this task.\n\nPerform a strict adversarial code review of the uncommitted WP-1936 changes."
		for _, ev := range []HookEvent{
			hook("box", "r650", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = delegated; h.Title = "WP-1936 review" }),
			hook("box", "r650", "PostCompact", nil),
			hook("box", "r650", "UserPromptSubmit", func(h *HookEvent) {
				h.Prompt = "<task-notification>\n<status>completed</status>\n</task-notification>"
			}),
			hook("box", "r650", "Stop", func(h *HookEvent) { h.LastMessage = wpR650Report }),
		} {
			tick(time.Second)
			if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{ev}); err != nil {
				t.Fatal(err)
			}
		}
		if got := r.requests("all"); len(got) != 0 {
			t.Fatalf("delegated reviewer report filed %d requests: %+v", len(got), got[0])
		}
	})

	// A session a person prompted is the person's, whoever wrote the report
	// it ends on: whether its closing sentence asks them something is the
	// text detector's call. That detector is main's, unchanged here; its
	// wording guess ("Confirm by …" reads as an ask) is what WP-2309
	// replaces, so this only checks the turn defers to it.
	t.Run("report a person's session ends on is left to the text detector", func(t *testing.T) {
		r := newReqEnv(t)
		ag := agentActor(r.ana, "anthropic/claude-code")
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "relay", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "Have a subagent review the diff" }),
			hook("box", "relay", "Stop", func(h *HookEvent) { h.LastMessage = wpR650Report }),
		}); err != nil {
			t.Fatal(err)
		}
		_, ok := trailingQuestion(wpR650Report)
		if got := r.requests("all"); (len(got) == 1) != ok {
			t.Fatalf("person's session filed %d requests; trailingQuestion says %v", len(got), ok)
		}
	})

	t.Run("subagent stop with agent id or type does not file", func(t *testing.T) {
		r := newReqEnv(t)
		ag := agentActor(r.ana, "anthropic/claude-code")
		for _, mod := range []func(*HookEvent){
			func(h *HookEvent) { h.AgentID = "sub-1"; h.LastMessage = autoMsg },
			func(h *HookEvent) { h.AgentType = "adversarial-review"; h.LastMessage = autoMsg },
			func(h *HookEvent) { h.AgentType = "code-reviewer"; h.LastMessage = autoMsg },
			func(h *HookEvent) { h.ReadOnly = true; h.LastMessage = autoMsg },
		} {
			if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", "cli-1", "Stop", mod)}); err != nil {
				t.Fatal(err)
			}
		}
		if got := r.requests("all"); len(got) != 0 {
			t.Fatalf("subagent/read-only Stop filed %d requests: %+v", len(got), got[0])
		}

		// Main session started with `claude --agent my-coder` carries agent_type
		// without agent_id and must still auto-file legitimate questions.
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "cli-coder", "Stop", func(h *HookEvent) {
				h.AgentType = "my-coder"
				h.LastMessage = autoMsg
			}),
		}); err != nil {
			t.Fatal(err)
		}
		if got := r.requests("open"); len(got) != 1 {
			t.Fatalf("--agent my-coder Stop filed %d requests, want 1", len(got))
		}
	})

	t.Run("review-sounding title decides nothing, a withheld delegated prompt skips", func(t *testing.T) {
		r := newReqEnv(t)
		ag := agentActor(r.ana, "anthropic/claude-code")
		for _, c := range []struct {
			sid       string
			delegated bool
		}{{"rev-person", false}, {"rev-agent", true}} {
			if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
				hook("box", c.sid, "UserPromptSubmit", func(h *HookEvent) {
					h.Title = "Adversarial review WP-1936 (Claude Sonnet 5.5)"
					h.PromptWithheld = true
					h.NonHumanPrompt = c.delegated
				}),
				hook("box", c.sid, "Stop", func(h *HookEvent) { h.LastMessage = autoMsg }),
			}); err != nil {
				t.Fatal(err)
			}
		}
		if got := r.requests("all"); len(got) != 1 {
			t.Fatalf("review-titled sessions filed %d requests, want 1 (the person's)", len(got))
		}
	})

	t.Run("coding session mentioning review in title still files", func(t *testing.T) {
		r := newReqEnv(t)
		ag := agentActor(r.ana, "anthropic/claude-code")
		titles := []string{
			"WP-2280: Fix spurious auto-questions from read-only reviewer subagents",
			"Code review findings fixes",
			"PR review feedback: handle comments",
			"WP-12: Code review of auth",
		}
		for i, title := range titles {
			sid := "code-" + string(rune('a'+i))
			if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
				hook("box", sid, "UserPromptSubmit", func(h *HookEvent) {
					h.Title = title
					h.Prompt = "Work on this"
				}),
				hook("box", sid, "Stop", func(h *HookEvent) { h.LastMessage = autoMsg }),
			}); err != nil {
				t.Fatal(err)
			}
		}
		if got := r.requests("open"); len(got) != len(titles) {
			t.Fatalf("coding sessions mentioning review filed %d requests, want %d", len(got), len(titles))
		}
	})

	t.Run("delegated agent turn skips even after task notification, human takeover files again", func(t *testing.T) {
		r := newReqEnv(t)
		tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
		ag := agentActor(r.ana, "anthropic/claude-code")

		delegated := `[T3 Code: the agent in T3 thread "31c33355-1851-45ba-ae58-941464e206dc" sent this message, not the user.]` + "\n\nReview WP-1936"
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "del-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = delegated }),
		}); err != nil {
			t.Fatal(err)
		}
		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "del-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "<task-notification>probe done</task-notification>" }),
		}); err != nil {
			t.Fatal(err)
		}
		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "del-1", "Stop", func(h *HookEvent) { h.LastMessage = autoMsg }),
		}); err != nil {
			t.Fatal(err)
		}
		if got := r.requests("all"); len(got) != 0 {
			t.Fatalf("delegated turn filed %d requests: %+v", len(got), got[0])
		}

		// A human taking over the thread on a later turn restores auto-filing.
		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "del-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "Wait, should we fix finding 13 too?" }),
		}); err != nil {
			t.Fatal(err)
		}
		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "del-1", "Stop", func(h *HookEvent) { h.LastMessage = autoMsg }),
		}); err != nil {
			t.Fatal(err)
		}
		if got := r.requests("open"); len(got) != 1 {
			t.Fatalf("human follow-up turn filed %d requests, want 1", len(got))
		}
	})

	t.Run("reviewer brief a person typed files, as does a turn woken by a task notification", func(t *testing.T) {
		r := newReqEnv(t)
		tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
		ag := agentActor(r.ana, "anthropic/claude-code")

		// Nothing but T3's header says another agent sent a prompt: a person who
		// pastes the adversarial-review brief reads what the session ends on.
		for i, prompt := range []string{
			"Break what you are given. You are read-only, and you are not here to help it succeed.",
			"<t3_code_instructions>\nMode: Default\n</t3_code_instructions>\n\n<user_request>\nYou are a read-only code reviewer.",
			"Investigate why CI fails. You are read-only for this session.",
		} {
			tick(time.Second)
			sid := "typed-" + string(rune('a'+i))
			if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
				hook("box", sid, "UserPromptSubmit", func(h *HookEvent) { h.Prompt = prompt }),
				hook("box", sid, "Stop", func(h *HookEvent) { h.LastMessage = autoMsg }),
			}); err != nil {
				t.Fatal(err)
			}
			if got := r.requests("open"); len(got) != i+1 {
				t.Fatalf("person's prompt %q: %d requests open, want %d", prompt, len(got), i+1)
			}
		}

		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "hum-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "Fix WP-2280" }),
		}); err != nil {
			t.Fatal(err)
		}
		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "hum-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "<task-notification>subagent done</task-notification>" }),
		}); err != nil {
			t.Fatal(err)
		}
		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "hum-1", "Stop", func(h *HookEvent) { h.LastMessage = autoMsg }),
		}); err != nil {
			t.Fatal(err)
		}
		if got := r.requests("open"); len(got) != 4 {
			t.Fatalf("human turn after task-notification: %d requests open, want 4", len(got))
		}
	})

	t.Run("delegated prompt trimmed from the timeline still skips by the session's last prompt", func(t *testing.T) {
		r := newReqEnv(t)
		tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
		ag := agentActor(r.ana, "anthropic/claude-code")
		delegated := `[T3 Code: the agent in T3 thread "31c33355-1851-45ba-ae58-941464e206dc" sent this message, not the user.]` + "\n\nReview WP-1936"
		res, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "trim-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = delegated }),
		})
		if err != nil {
			t.Fatal(err)
		}
		// A long turn's events push every prompt out of the timeline
		// (sessionEventsKept); last_prompt still holds the delegated one.
		if err := r.s.write(r.ctx, r.ana, func(t *tx) error {
			_, err := t.ExecContext(r.ctx, `DELETE FROM session_events WHERE session_id = ? AND kind = 'prompt'`, res.Session)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "trim-1", "Stop", func(h *HookEvent) { h.LastMessage = autoMsg }),
		}); err != nil {
			t.Fatal(err)
		}
		if got := r.requests("all"); len(got) != 0 {
			t.Fatalf("delegated turn with trimmed prompt filed %d requests: %+v", len(got), got[0])
		}
	})

	// Each task notification is a prompt of its own; the delegated prompt that
	// started the thread is still the turn's, however many came after it.
	t.Run("delegated thread woken by many task notifications does not file", func(t *testing.T) {
		r := newReqEnv(t)
		tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
		ag := agentActor(r.ana, "anthropic/claude-code")
		delegated := `[T3 Code: the agent in T3 thread "31c33355-1851-45ba-ae58-941464e206dc" sent this message, not the user.]` + "\n\nReview WP-1936"
		evs := []HookEvent{hook("box", "flood-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = delegated })}
		for range 150 {
			evs = append(evs, hook("box", "flood-1", "UserPromptSubmit", func(h *HookEvent) {
				h.Prompt = "<task-notification>\n<status>completed</status>\n</task-notification>"
			}))
		}
		for _, ev := range evs {
			tick(time.Second)
			if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{ev}); err != nil {
				t.Fatal(err)
			}
		}
		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "flood-1", "Stop", func(h *HookEvent) { h.LastMessage = autoMsg }),
		}); err != nil {
			t.Fatal(err)
		}
		if got := r.requests("all"); len(got) != 0 {
			t.Fatalf("delegated thread after 150 notifications filed %d requests: %+v", len(got), got[0])
		}
	})

	// Autopilot's review prompt goes into the task's own writable session,
	// which fixes what it finds, often unattended: its questions file.
	t.Run("waypoint typed review turn files", func(t *testing.T) {
		r := newReqEnv(t)
		tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
		ag := agentActor(r.ana, "anthropic/claude-code")

		started, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", "rev-typed", "SessionStart", nil)})
		if err != nil {
			t.Fatal(err)
		}
		revPrompt := "Waypoint autopilot review of WP-1936: check the findings."
		if err := r.s.write(r.ctx, r.ana, func(t *tx) error {
			return recordTyped(r.ctx, t, started.Session, TypedReview, revPrompt, r.clockNow().UnixMilli(), typedTTL)
		}); err != nil {
			t.Fatal(err)
		}
		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "rev-typed", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = revPrompt }),
		}); err != nil {
			t.Fatal(err)
		}
		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "rev-typed", "Stop", func(h *HookEvent) { h.LastMessage = autoMsg }),
		}); err != nil {
			t.Fatal(err)
		}
		if got := r.requests("open"); len(got) != 1 {
			t.Fatalf("TypedReview turn filed %d requests, want 1", len(got))
		}
	})

	t.Run("typed review under --no-prompts files", func(t *testing.T) {
		r := newReqEnv(t)
		tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
		ag := agentActor(r.ana, "anthropic/claude-code")

		started, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", "rev-np", "SessionStart", nil)})
		if err != nil {
			t.Fatal(err)
		}
		revPrompt := "Waypoint autopilot review of WP-1936: check the findings."
		if err := r.s.write(r.ctx, r.ana, func(t *tx) error {
			return recordTyped(r.ctx, t, started.Session, TypedReview, revPrompt, r.clockNow().UnixMilli(), typedTTL)
		}); err != nil {
			t.Fatal(err)
		}
		pending, err := r.s.PendingTypedPrompts(r.ctx, ag, "rev-np")
		if err != nil || len(pending) != 1 {
			t.Fatalf("pending typed prompts = %+v, %v", pending, err)
		}
		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "rev-np", "UserPromptSubmit", func(h *HookEvent) {
				h.TypedID = pending[0].ID
				h.PromptWithheld = true
			}),
		}); err != nil {
			t.Fatal(err)
		}
		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "rev-np", "Stop", func(h *HookEvent) { h.LastMessage = autoMsg }),
		}); err != nil {
			t.Fatal(err)
		}
		if got := r.requests("open"); len(got) != 1 {
			t.Fatalf("--no-prompts TypedReview filed %d requests, want 1", len(got))
		}
	})

	// A withheld delegated prompt flagged via NonHumanPrompt skips, and a
	// later withheld human prompt restores auto-filing.
	t.Run("withheld non-human prompt does not file", func(t *testing.T) {
		r := newReqEnv(t)
		tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
		ag := agentActor(r.ana, "anthropic/claude-code")
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "np-del", "UserPromptSubmit", func(h *HookEvent) {
				h.PromptWithheld = true
				h.NonHumanPrompt = true
			}),
			hook("box", "np-del", "Stop", func(h *HookEvent) { h.LastMessage = autoMsg }),
		}); err != nil {
			t.Fatal(err)
		}
		if got := r.requests("all"); len(got) != 0 {
			t.Fatalf("--no-prompts NonHumanPrompt filed %d requests: %+v", len(got), got[0])
		}

		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "np-del", "UserPromptSubmit", func(h *HookEvent) {
				h.PromptWithheld = true
			}),
			hook("box", "np-del", "Stop", func(h *HookEvent) { h.LastMessage = autoMsg }),
		}); err != nil {
			t.Fatal(err)
		}
		if got := r.requests("open"); len(got) != 1 {
			t.Fatalf("--no-prompts human follow-up filed %d requests, want 1", len(got))
		}
	})

	t.Run("keep-warm ping after an ACP-wrapped delegated prompt stays skipped", func(t *testing.T) {
		r := newReqEnv(t)
		tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
		ag := agentActor(r.ana, "anthropic/claude-code")

		started, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", "kw-1", "SessionStart", nil)})
		if err != nil {
			t.Fatal(err)
		}
		acpDelegated := "<t3_code_instructions>\nMode: Default\n</t3_code_instructions>\n\n<user_request>\n[T3 Code: the agent in T3 thread \"31c33355-1851-45ba-ae58-941464e206dc\" sent this message, not the user.]\n\nReview WP-2280"
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "kw-1", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = acpDelegated }),
		}); err != nil {
			t.Fatal(err)
		}
		tick(time.Second)
		if err := r.s.write(r.ctx, r.ana, func(t *tx) error {
			return sInsertPrompt(r.ctx, t, started.Session, KeepWarmMark, TypedKeepWarm, r.clockNow().UnixMilli())
		}); err != nil {
			t.Fatal(err)
		}
		tick(time.Second)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", "kw-1", "Stop", func(h *HookEvent) { h.LastMessage = autoMsg }),
		}); err != nil {
			t.Fatal(err)
		}
		if got := r.requests("all"); len(got) != 0 {
			t.Fatalf("keep-warm turn after ACP-wrapped delegation filed %d requests: %+v", len(got), got[0])
		}
	})
}

func sInsertPrompt(ctx context.Context, t *tx, sid int64, detail, typed string, at int64) error {
	_, err := t.ExecContext(ctx, `INSERT INTO session_events(session_id, kind, detail, typed_kind, data, created_at) VALUES (?, 'prompt', ?, ?, '{}', ?)`, sid, detail, typed, at)
	return err
}

func TestIsDelegatedPrompt(t *testing.T) {
	const header = `[T3 Code: the agent in T3 thread "31c33355-1851-45ba-ae58-941464e206dc" sent this message, not the user.]`
	const linkedHeader = `[T3 Code: the agent in T3 thread "78c93052-4b9a-4a4d-b7ab-1188418f158b" on linked environment "b989dfa6-4dc7-4fe3-9071-5dac76d353ba" sent this message, not the user.]`
	for prompt, want := range map[string]bool{
		header + "\n\nReview WP-1936":                                   true,
		linkedHeader + "\n\nAct as the review sub-agent for this task.": true,
		"<t3_code_instructions>\nMode: Default\n</t3_code_instructions>\n\n<user_request>\n" + header + "\n\nReview WP-2280":   true,
		"<t3_code_instructions>\nMode: Default\n</t3_code_instructions>\n\n<user_request>\n" + linkedHeader + "\n\nAudit":      true,
		"<t3_code_instructions> Mode: Default </t3_code_instructions> <user_request> " + header:                                true,
		"You are a read-only code reviewer. Inspect the diff.":                                                                 false,
		"Break what you are given. You are read-only, and you are not here to help it succeed.":                                false,
		"<t3_code_instructions>\nMode: Default\n</t3_code_instructions>\n\n<user_request>\nYou are a read-only code reviewer.": false,
		"": false,
		// A person quoting the header on a later line, or a stray
		// <user_request> tag mid-prompt, is still the person's prompt.
		"Why did this thread get skipped? Its prompt began:\n" + header:         false,
		"Here is what T3 sends:\n\n<user_request>\n" + header + "\n\nReview it": false,
	} {
		if got := IsDelegatedPrompt(prompt); got != want {
			t.Errorf("IsDelegatedPrompt(%q) = %v, want %v", prompt, got, want)
		}
	}
}

// Turn-end auto-question extraction must not file status-only recaps or
// summaries that only reiterate already-open requests (WP-2459: WP:R-674),
// while still filing genuine new questions that mention an open request.
func TestStopSkipsStatusOnlyAndOpenRequestReiterations(t *testing.T) {
	r := newReqEnv(t)
	tick := func(d time.Duration) { r.setClock(r.clockNow().Add(d)) }
	ag := agentActor(r.ana, "anthropic/claude-code")

	// Seed two open project requests (R-1, R-2) and one open personal request (me:R-1)
	// from session cli-1.
	q1 := r.ask(RequestInput{Kind: RequestQuestion, Title: "What should happen to WP-1401?", Questions: choiceQ()})
	q2 := r.ask(RequestInput{Kind: RequestQuestion, Title: "Turn the guard back on?", Questions: choiceQ()})
	qMe := r.ask(RequestInput{Kind: RequestQuestion, Project: "me", Title: "Personal check?", Questions: choiceQ()})
	if q1.Code != "R-1" || q2.Code != "R-2" || qMe.Ref != "me:R-1" {
		t.Fatalf("seeded refs: %s %s %s", q1.Ref, q2.Ref, qMe.Ref)
	}

	// A second human-driven session (cli-2, like a supervisor thread) ends its
	// turn with status-only recaps or references to those already-open requests.
	stopOther := func(sid, msg string) {
		t.Helper()
		tick(time.Second)
		r.sessionIn(sid, r.p)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", sid, "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "status check" }),
			hook("box", sid, "Stop", func(h *HookEvent) { h.LastMessage = msg }),
		}); err != nil {
			t.Fatal(err)
		}
	}

	const wpR674Body = `## Defects filed
- **WP-2424 (high):** quota guard mixes Gemini dollars.

The WP-2396 worker is still running. The items waiting on you are unchanged: the guard is still off, and R-1 and R-2 are open.`

	for i, msg := range []string{
		wpR674Body,
		"All workers healthy. The items waiting on you are unchanged: the guard is still off.",
		"Still waiting on you: R-1 and R-2 are open.",
		"Waiting on your approval of " + q1.Ref + ".",
		"Please approve " + q2.Code + ".",
		"Still waiting on you: me:R-1 is open.",
		"Still waiting on you:\n\n- R-1 (WP-1401 scope)\n- R-2 (guard)",
		"Still waiting on you:\n\n- R-1: WP-1401 scope. It blocks the release.\n- **R-2** — the guard",
	} {
		stopOther("sup-skip-"+string(rune('a'+i)), msg)
		if got := len(r.requests("open")); got != 3 {
			t.Fatalf("case %d (%q) filed a duplicate request: got %d open, want 3", i, msg, got)
		}
	}

	// Genuine new questions mentioning an open request MUST still file.
	stopOther("sup-ask-1", "Should I withdraw "+q1.Code+" and file one wider request instead?")
	if got := len(r.requests("open")); got != 4 {
		t.Fatalf("explicit '?' question mentioning open request did not file: got %d open, want 4", got)
	}
	stopOther("sup-ask-2", "Let me know whether to keep "+q2.Ref+" open or close it.")
	if got := len(r.requests("open")); got != 5 {
		t.Fatalf("decisionRE ask mentioning open request did not file: got %d open, want 5", got)
	}

	// New imperative or multi-clause asks that cite an open request as context
	// must not be suppressed (audit 4700.4).
	for i, msg := range []string{
		"Please approve the WP-2400 scope; it depends on " + q1.Code + " staying open.",
		"Confirm whether the " + q1.Code + " fix also covers WP-99 before I ship.",
		"Waiting on your approval of the deploy; same blocker as " + q1.Code + ".",
	} {
		stopOther("sup-ask-cite-"+strconv.Itoa(i), msg)
		if got := len(r.requests("open")); got != 6+i {
			t.Fatalf("%q did not file: got %d open, want %d", msg, got, 6+i)
		}
	}

	// Once a request is closed, neither its code nor one that never existed
	// suppresses a waiting statement (audits 4700.2, 4700.16).
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q2.Ref, RequestDecision{Decision: "dismiss"}); err != nil {
		t.Fatal(err)
	}
	for i, msg := range []string{
		"Waiting on your call for " + q2.Ref + ".",
		"Waiting on your call for " + q2.Code + ".",
		"Please approve " + q2.Code + ".",
		"Waiting on your call for R-999.",
	} {
		stopOther("sup-ask-closed-"+strconv.Itoa(i), msg)
		if got := len(r.requests("open")); got != 8+i {
			t.Fatalf("%q was suppressed: got %d open, want %d", msg, got, 8+i)
		}
	}
}

// sessionIn starts session sid on box in project p (none when nil).
func (r *reqEnv) sessionIn(sid string, p *Project) {
	r.t.Helper()
	res, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("box", sid, "SessionStart", nil)})
	if err != nil {
		r.t.Fatal(err)
	}
	var project any
	if p != nil {
		project = p.ID
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET project_id = ? WHERE id = ?`, project, res.Session); err != nil {
		r.t.Fatal(err)
	}
}

// A code in an ask drops it only when the ask is nothing but a pointer to a
// request that is open where the code points: request numbers are per
// project, so a bare R-1 is the session's project's (the person's own when it
// has none), and an ask that merely cites an open request is still an ask.
func TestStopFilesAsksThatOnlyCiteARequest(t *testing.T) {
	r := newReqEnv(t)
	other := r.project(r.admin, "Other", "kanban")
	if err := r.s.SetMember(r.ctx, r.admin, other.Key, "ana", "editor"); err != nil {
		t.Fatal(err)
	}
	open := r.ask(RequestInput{Kind: RequestQuestion, Title: "What should happen to the import?", Questions: choiceQ()})
	if open.Code != "R-1" {
		t.Fatalf("seeded %s", open.Ref)
	}
	ag := agentActor(r.ana, "anthropic/claude-code")
	for i, c := range []struct {
		name, msg string
		in        *Project
		want      string // the filed title, "" for none
	}{
		{"same project", "Please approve R-1.", r.p, ""},
		{"same project, another's code", "Please approve " + other.Key + ":R-1.", r.p, "Please approve " + other.Key + ":R-1."},
		{"another project, only the code", "Please approve R-1.", other, "Please approve R-1."},
		{"another project's bare code", "Please approve R-1 in the migration branch.", other, "Please approve R-1 in the migration branch."},
		{"another project, full code", "Please approve " + open.Ref + ".", other, ""},
		{"no project, the code is personal", "Please approve R-1.", nil, "Please approve R-1."},
		{"new ask citing it", "Please approve the rollout; blocked like R-1.", r.p, "Please approve the rollout; blocked like R-1."},
		{"new ask after it", "Waiting on your approval of R-1, and of the prod deploy.", r.p, "Waiting on your approval of R-1, and of the prod deploy."},
		{"single clause citing it", "Waiting on your approval of the prod deploy, blocked like R-1.", r.p, "Waiting on your approval of the prod deploy, blocked like R-1."},
		{"single clause, see it", "Needs your decision: pick a region (see R-1).", r.p, "Needs your decision: pick a region (see R-1)."},
		{"new ask in its note", "Please approve R-1 (and pick a region).", r.p, "Please approve R-1 (and pick a region)."},
		{"a different ask about it", "Confirm R-1 is not needed.", r.p, "Confirm R-1 is not needed."},
		{"one of two not open", "Please approve R-1 and R-99.", r.p, "Please approve R-1 and R-99."},
		{"another item of the list", "Still waiting on you:\n\n- R-1 (the import)\n- the DNS change for prod", r.p, "Still waiting on you: the DNS change for prod"},
		{"a question before the recap", "Should I deploy v2 tonight?\n\nStill waiting on you: R-1 is open.", r.p, "Should I deploy v2 tonight?"},
		{"a question in the recap's paragraph", "Should I deploy v3 tonight? Still waiting on you: R-1 is open.", r.p, "Should I deploy v3 tonight?"},
	} {
		r.setClock(r.clockNow().Add(time.Second))
		sid := "cite-" + string(rune('a'+i))
		r.sessionIn(sid, c.in)
		if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{
			hook("box", sid, "UserPromptSubmit", func(h *HookEvent) { h.Prompt = "go on" }),
			hook("box", sid, "Stop", func(h *HookEvent) { h.LastMessage = c.msg }),
		}); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := r.s.db.R.QueryRow(`SELECT coalesce(max(q.title), '') FROM requests q JOIN agent_sessions x ON x.id = q.session_id WHERE x.cli_id = ?`, sid).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("%s: %q filed %q, want %q", c.name, c.msg, got, c.want)
		}
	}
}
