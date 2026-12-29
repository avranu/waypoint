package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

func floorEnv(t *testing.T, g *fakeGateway) (*env, []ChainModel) {
	t.Helper()
	e := newEnv(t)
	gw := httptest.NewServer(g)
	t.Cleanup(gw.Close)
	e.s.LLM = gatewayClient()
	e.s.heldBeforeHook = func(_ context.Context, _ *PullRequest, _ string, files []string) ([]heldFile, error) {
		var out []heldFile
		for _, f := range files {
			out = append(out, heldFile{path: f, text: "on: push\n"})
		}
		return out, nil
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	pid := e.s.gatewayID(e.ctx)
	g.mu.Lock()
	g.bodies, g.ids = nil, nil
	g.mu.Unlock()
	return e, []ChainModel{{ProviderID: pid, Model: "opencode/muse-spark-*"}, {ProviderID: pid, Model: "free"}, {ProviderID: pid, Model: "opencode/space-bunny-free"}}
}

// weakestMatches checks that an unmarshaled JSON routing.weakest value matches
// want's wire encoding: a JSON string for a single model, or a JSON string
// array for a comma-separated list (matching OpenLLMs llm.Weakest).
func weakestMatches(got any, want string) bool {
	models, ok := opencode.ParseWeakest(want)
	if !ok {
		return false
	}
	switch len(models) {
	case 0:
		return got == nil
	case 1:
		s, ok := got.(string)
		return ok && s == models[0]
	default:
		arr, ok := got.([]any)
		if !ok || len(arr) != len(models) {
			return false
		}
		for i, wantModel := range models {
			s, ok := arr[i].(string)
			if !ok || s != wantModel {
				return false
			}
		}
		return true
	}
}

func (g *fakeGateway) weakestOf(i int) any {
	g.mu.Lock()
	defer g.mu.Unlock()
	rt, _ := g.bodies[i]["routing"].(map[string]any)
	return rt["weakest"]
}

func TestFloorGoesOnReviewVerifyFixCheckReplyAndHeldRequests(t *testing.T) {
	g := &fakeGateway{answer: `{"points": 5, "confidence": "medium", "reason": "fine"}`, bar: "weakest=" + reviewFloorBar + ";model=qwen4-35b-a3b;quality=70;purpose=review;from=request"}
	e, chain := floorEnv(t, g)
	var out struct {
		Points int `json:"points"`
	}
	rctx := withGatewayRouting(aiContext(e.ctx, "review"), reviewRouting(7))
	if _, at, err := e.s.runChain(rctx, chain, estimateSystem, "x", estimateSchema, &out, time.Minute); err != nil {
		t.Fatal(err, at)
	} else if len(at) != 1 || at[0].Bar != g.bar {
		t.Errorf("attempt's bar = %+v", at)
	}
	withFloor := []struct{ task, prefix string }{{"verify_review", "wp-verify-7-"}, {"fix_check", "wp-fixcheck-7-"}, {"reply", "wp-reply-7-"}, {"held_edit", "wp-held-7-"}}
	routings := []*gatewayRouting{verifyRouting(7), fixCheckRouting(7), replyRouting(7), heldRouting(7)}
	for i, c := range withFloor {
		if _, _, err := e.s.runChain(withGatewayRouting(aiContext(e.ctx, c.task), routings[i]), chain, estimateSystem, "x", estimateSchema, &out, time.Minute); err != nil {
			t.Fatal(c.task, err)
		}
	}
	none := []string{"task_safety", "prep", "title", "pr_body", "estimate", "work_log", "automation", "goal"}
	for _, task := range none {
		if _, _, err := e.s.runChain(aiContext(e.ctx, task), chain, estimateSystem, "x", estimateSchema, &out, time.Minute); err != nil {
			t.Fatal(task, err)
		}
	}
	g.mu.Lock()
	n := len(g.bodies)
	ids := append([]string(nil), g.ids...)
	g.mu.Unlock()
	floored := 1 + len(withFloor)
	if n != floored+len(none) {
		t.Fatalf("%d requests", n)
	}
	for i := range floored {
		if got := g.weakestOf(i); !weakestMatches(got, reviewFloorBar) {
			t.Errorf("request %d weakest = %#v, want %q", i, got, reviewFloorBar)
		}
	}
	if !strings.HasPrefix(ids[0], "wp-review-7-") {
		t.Errorf("reviewer request id %q", ids[0])
	}
	for i, c := range withFloor {
		if !strings.HasPrefix(ids[i+1], c.prefix) {
			t.Errorf("%s request id %q, want %s…", c.task, ids[i+1], c.prefix)
		}
	}
	for i := floored; i < n; i++ {
		if got := g.weakestOf(i); got != nil {
			t.Errorf("request %d (no minimum) sent weakest %v", i, got)
		}
	}
	var bar string
	if err := e.s.db.R.QueryRow(`SELECT bar FROM ai_calls WHERE task = 'review'`).Scan(&bar); err != nil || bar != g.bar {
		t.Errorf("ai_calls.bar = %q (%v)", bar, err)
	}
	u, err := e.s.AIUsage(e.ctx, e.admin, AIUsageQuery{By: "bar"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, r := range u.Rows {
		got[r.Key] = r.Requests
	}
	if len(got) != 1 || got[reviewFloorBar] != floored+len(none) {
		t.Errorf("--by bar = %v", got)
	}
}

func TestOnlyTheGatewayGetsRouting(t *testing.T) {
	e := newEnv(t)
	g := &fakeGateway{answer: `{"points": 5, "confidence": "medium", "reason": "fine"}`}
	srv := httptest.NewServer(g)
	defer srv.Close()
	e.s.LLM = gatewayClient()
	p := &AIProvider{Kind: "openai", BaseURL: srv.URL + "/v1", apiKey: "olm_test"}
	if _, _, err := e.s.LLM.Complete(e.ctx, p, "free", "sys", "prompt", estimateSchema); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.bodies[0]["routing"] != nil {
		t.Errorf("routing sent without an ask: %v", g.bodies[0]["routing"])
	}
}

// The verifier's, fix check's, reply's and held-edit check's request ids reach
// no feedback report: the sweep reads review_requests, which only the
// reviewers' answers fill (saveFindings).
func TestOtherReviewChainRequestsReachNoFeedback(t *testing.T) {
	g := &fakeGateway{answer: `{"points": 5, "confidence": "medium", "reason": "fine"}`}
	e, chain := floorEnv(t, g)
	var out struct {
		Points int `json:"points"`
	}
	for i, r := range []*gatewayRouting{verifyRouting(3), fixCheckRouting(3), replyRouting(3), heldRouting(3)} {
		if _, _, err := e.s.runChain(withGatewayRouting(aiContext(e.ctx, "fix_check"), r), chain, estimateSystem, "x", estimateSchema, &out, time.Minute); err != nil {
			t.Fatal(i, err)
		}
	}
	e.s.ReportReviewFeedback(e.ctx)
	var n int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM review_requests`).Scan(&n); err != nil || n != 0 {
		t.Errorf("review_requests has %d rows (%v)", n, err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.feedback) != 0 {
		t.Errorf("reported on %d requests: %v", len(g.feedback), g.feedback)
	}
}

// heldCIPatch is a held change to the CI workflow.
const heldCIPatch = "diff --git a/.forgejo/workflows/ci.yml b/.forgejo/workflows/ci.yml\n--- a/.forgejo/workflows/ci.yml\n+++ b/.forgejo/workflows/ci.yml\n@@ -1 +1 @@\n-run: make\n+run: make check\n"

// A held edit fails closed when the gateway has no model at the bar: it is
// left unchecked, to be checked again later, and no person is asked about it
// (WP-ADR169). Every request carried
// the bar and told the gateway to leave Claude's models out, and none was
// sent without them.
func TestHeldEditFailsClosedAtNoModelAtBar(t *testing.T) {
	g := &fakeGateway{answer: heldSays(heldAllow, false, true, true, "fine"), noBar: 50, retry: "600"}
	e, _ := floorEnv(t, g)
	pr := &PullRequest{ID: 9, Repo: "acme/app", Number: 9}
	h := &HeldEdit{Files: []string{".forgejo/workflows/ci.yml"}, Patch: heldCIPatch}
	v := e.s.verifyHeld(e.ctx, pr, &BabysitRound{N: 1}, h, true)
	if v.decision != heldUnchecked {
		t.Fatalf("a held edit passed with no model at the bar: %+v", v)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.bodies) == 0 {
		t.Fatalf("no request was sent (%+v)", v)
	}
	for i, b := range g.bodies {
		if fmt.Sprint(b["exclude"]) != "[*claude* *anthropic*]" {
			t.Errorf("request %d didn't leave Claude out: %v", i, b["exclude"])
		}
		if rt, _ := b["routing"].(map[string]any); !weakestMatches(rt["weakest"], reviewFloorBar) {
			t.Errorf("request %d had no bar: %v", i, b["routing"])
		}
		if !strings.HasPrefix(g.ids[i], "wp-held-9-") {
			t.Errorf("request id %q", g.ids[i])
		}
	}
}

// The check's answer counts only from a model outside Claude's family: one
// the gateway served from it anyway is no verdict (checked again later), and
// an answer from another is taken (WP-ADR169).
func TestHeldEditAnsweredByClaudeDoesNotCount(t *testing.T) {
	for served, want := range map[string]string{"anthropic/claude-sonnet-5-5": heldUnchecked, "opencode/space-bunny-free": heldAllow} {
		g := &fakeGateway{answer: heldSays(heldAllow, false, true, true, "fine"), served: served}
		e, _ := floorEnv(t, g)
		pr := &PullRequest{ID: 9, Repo: "acme/app", Number: 9}
		v := e.s.verifyHeld(e.ctx, pr, &BabysitRound{N: 1}, &HeldEdit{Files: []string{".forgejo/workflows/ci.yml"}, Patch: heldCIPatch}, true)
		if v.decision != want {
			t.Errorf("served by %s: %+v, want %s", served, v, want)
		}
	}
}

// The bar the gateway reports for an agent task is read off its response.
func TestTaskBarIsRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(barHeader, "weakest=deepseek-v4.1-flash;model=x;quality=70;purpose=audit;from=request")
		w.Write([]byte(`{"id":"t1","status":"running"}`))
	}))
	defer srv.Close()
	c := gatewayClient()
	p := &AIProvider{Kind: "openai", BaseURL: srv.URL + "/v1", apiKey: "olm_test"}
	tk, err := c.taskCall(context.Background(), p, http.MethodGet, "/tasks/t1", "", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tk.Bar, "weakest=deepseek-v4.1-flash;") {
		t.Errorf("task bar = %q", tk.Bar)
	}
}

// The floor is recorded on an audit only when its chain asks the gateway to
// choose; high and elevated bars are kept; models a person named are not held.
func TestRequestAuditFloor(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	ae.gatewayBox()
	ask := func(in AuditInput) *CodeAudit {
		t.Helper()
		in.Project = ae.p.Key
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, in)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	for _, c := range []struct {
		name string
		in   AuditInput
		want string
	}{
		{"default chain", AuditInput{}, reviewFloorBar},
		{"gateway named by a person", AuditInput{Models: []string{"gateway"}}, reviewFloorBar},
		{"a footprint audit on the default chain", AuditInput{purpose: AuditFootprint, prContext: "x"}, reviewFloorBar},
		{"high bar kept", AuditInput{weakest: trustedAuditBar}, trustedAuditBar},
		{"elevated bar kept", AuditInput{weakest: elevatedAuditBar}, elevatedAuditBar},
		{"named models: none", AuditInput{Models: []string{"cursor/grok-4.7-high"}}, ""},
		{"named models drop a floor passed in", AuditInput{Models: []string{"cursor/grok-4.7-high"}, weakest: reviewFloorBar}, ""},
		{"named models keep a higher bar", AuditInput{Models: []string{"claude/opus"}, weakest: trustedAuditBar}, trustedAuditBar},
	} {
		if a := ask(c.in); a.Weakest != c.want {
			t.Errorf("%s: weakest = %q, want %q", c.name, a.Weakest, c.want)
		}
	}
	a := ask(AuditInput{})
	if again, err := ae.s.RerunAudit(ae.ctx, ae.admin, a.ID, "cli"); err != nil || again.Weakest != reviewFloorBar {
		t.Errorf("rerun = %+v %v", again, err)
	}
}

// A gateway model other than the audit purpose, named for the audit, is not
// sent the floor.
func TestNamedGatewayModelGetsNoFloor(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	box := ae.gatewayBox()
	b, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"gateway/some-model", "gateway"}})
	if err != nil || b.Weakest != reviewFloorBar {
		t.Fatalf("audit = %+v %v", b, err)
	}
	job := agentJobOf(t, ae.takeOn(box))
	if job.Model != "some-model" || job.GatewayWeakest != "" {
		t.Errorf("the named model's job = %s weakest %q, want no floor", job.Model, job.GatewayWeakest)
	}
}

// A floor round reuses the audits that asked the gateway to choose at the
// floor or above, and one whose models a person named; never one from before
// the floor that asked the gateway to choose with no bar. Another bar takes
// only an audit held to the same.
func TestPRAuditAtHeadByBar(t *testing.T) {
	a, _ := auditAPEnv(t)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "First", Agent: "claude", Priority: "urgent"})
	a.finish(first.Key)
	a.linkPR(first.ID, 7, "aaa")
	var prID, forge int64
	if err := a.s.db.R.QueryRow(`SELECT id, forge_id FROM pull_requests WHERE number = 7`).Scan(&prID, &forge); err != nil {
		t.Fatal(err)
	}
	pr := &PullRequest{ID: prID, HeadSHA: "aaa"}
	const gateway, named = `[{"cli":"gateway","model":"audit"}]`, `[{"cli":"cursor","model":"grok-4.7-high"}]`
	for _, c := range []struct {
		name, round, weakest, models string
		reused                       bool
	}{
		{"floor round, audit at the floor", reviewFloorBar, reviewFloorBar, gateway, true},
		{"floor round, audit at elevated", reviewFloorBar, elevatedAuditBar, gateway, true},
		{"floor round, audit at trusted", reviewFloorBar, trustedAuditBar, gateway, true},
		{"floor round, legacy audit with a gateway entry", reviewFloorBar, "", gateway, false},
		{"floor round, audit of named models", reviewFloorBar, "", named, true},
		{"elevated round, audit at the floor", elevatedAuditBar, reviewFloorBar, gateway, false},
		{"elevated round, audit at elevated", elevatedAuditBar, elevatedAuditBar, gateway, true},
		{"trusted round, audit at elevated", trustedAuditBar, elevatedAuditBar, gateway, false},
		{"no gateway: no bar takes any", "", "", gateway, true},
	} {
		res, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, pr_number, ref, status, model, models, author_model, title, owner_id, created_at, weakest)
			VALUES (?, ?, 'acme/app', 'pr', ?, 7, 'aaa', 'done', 'gateway/deepseek/deepseek-v4.1-flash', ?, '', 'acme/app#7', ?, 0, ?)`, a.p.ID, forge, prID, c.models, a.admin.User.ID, c.weakest)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		got, err := a.s.prAuditAtHead(a.ctx, pr, "", c.round, nil)
		if err != nil {
			t.Fatal(err)
		}
		if (got == id) != c.reused {
			t.Errorf("%s: reused = %v, want %v", c.name, got == id, c.reused)
		}
		if _, err := a.s.db.W.Exec(`DELETE FROM code_audits WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
}

// A round does not reuse the pull request's own audit. shipAudited counts the
// fixed and rejected marks on a round's audit as the session's own, which
// holds only while a round never takes an audit whose findings can go to a
// babysitter: the round's asks include the review brief, and a pull request's
// own audit never has it in its prompt.
func TestRoundDoesNotReuseThePullRequestsOwnAudit(t *testing.T) {
	a, _ := auditAPEnv(t)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "First", Agent: "claude", Priority: "urgent"})
	a.finish(first.Key)
	a.grokPR(first.ID, 7, "aaa")
	var prID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 7`).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	own, err := a.s.RequestAudit(a.ctx, a.admin, AuditInput{PRID: prID, Via: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'gateway/deepseek/deepseek-v4.1-flash' WHERE id = ? AND purpose = ''`, own.ID); err != nil {
		t.Fatal(err)
	}
	pr := &PullRequest{ID: prID, HeadSHA: "aaa"}
	if got, err := a.s.prAuditAtHead(a.ctx, pr, "", "", nil); err != nil || got != own.ID {
		t.Fatalf("with no asks the pull request's own audit is taken: got %d, %v, want %d", got, err, own.ID)
	}
	if got, err := a.s.prAuditAtHead(a.ctx, pr, "", "", roundAsks(DefaultReviewText, "")); err != nil || got != 0 {
		t.Errorf("a round took the pull request's own audit %d (%v) though its prompt has no review brief", got, err)
	}
}

// The family check on reuse (the session's family can't have reviewed) does
// not apply to an audit held to the high-stakes bar (WP-1752): it is taken
// whoever answered or may answer, by a round at that bar or at the floor
// (which takes audits at the bars above it). An audit at another bar keeps
// the check.
func TestPRAuditAtHeadFamilyCheckSkippedForTrustedBarAudits(t *testing.T) {
	a, _ := auditAPEnv(t)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "First", Agent: "claude", Priority: "urgent"})
	a.finish(first.Key)
	a.linkPR(first.ID, 7, "aaa")
	var prID, forge int64
	if err := a.s.db.R.QueryRow(`SELECT id, forge_id FROM pull_requests WHERE number = 7`).Scan(&prID, &forge); err != nil {
		t.Fatal(err)
	}
	pr := &PullRequest{ID: prID, HeadSHA: "aaa"}
	const gatewayChain = `[{"cli":"gateway","model":"audit"}]`
	const claudeChain = `[{"cli":"claude","model":"opus"}]`
	for _, c := range []struct {
		name, round, held, status, chain string
		reused                           bool
	}{
		{"trusted round, Claude answered", trustedAuditBar, trustedAuditBar, "done", gatewayChain, true},
		{"trusted round, still running", trustedAuditBar, trustedAuditBar, "running", gatewayChain, true},
		{"trusted round, running on Claude's CLI", trustedAuditBar, trustedAuditBar, "running", claudeChain, true},
		{"floor round, trusted audit Claude answered", reviewFloorBar, trustedAuditBar, "done", gatewayChain, true},
		{"floor round, trusted audit still running", reviewFloorBar, trustedAuditBar, "running", gatewayChain, true},
		{"floor round, trusted audit running on Claude's CLI", reviewFloorBar, trustedAuditBar, "running", claudeChain, true},
		{"floor round, elevated audit Claude answered", reviewFloorBar, elevatedAuditBar, "done", gatewayChain, false},
		{"elevated round, Claude answered", elevatedAuditBar, elevatedAuditBar, "done", gatewayChain, false},
		{"elevated round, running on Claude's CLI", elevatedAuditBar, elevatedAuditBar, "running", claudeChain, false},
		{"trusted round, floor audit", trustedAuditBar, reviewFloorBar, "done", gatewayChain, false},
		{"trusted round, audit with no bar", trustedAuditBar, "", "done", gatewayChain, false},
		{"trusted round, audit failed", trustedAuditBar, trustedAuditBar, "failed", gatewayChain, false},
		{"trusted round, audit cancelled", trustedAuditBar, trustedAuditBar, "cancelled", gatewayChain, false},
		{"trusted round, done with no model", trustedAuditBar, trustedAuditBar, "done", gatewayChain, false},
	} {
		model := "gateway/anthropic/claude-sonnet-5-5"
		if c.status != "done" || c.name == "trusted round, done with no model" {
			model = ""
		}
		res, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, pr_number, ref, status, model, models, author_model, title, owner_id, created_at, weakest)
			VALUES (?, ?, 'acme/app', 'pr', ?, 7, 'aaa', ?, ?, ?, 'claude-opus-5-5', 'acme/app#7', ?, 0, ?)`, a.p.ID, forge, prID, c.status, model, c.chain, a.admin.User.ID, c.held)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		got, err := a.s.prAuditAtHead(a.ctx, pr, "claude-opus-5-5", c.round, nil)
		if err != nil {
			t.Fatal(err)
		}
		if (got == id) != c.reused {
			t.Errorf("%s: reused = %v, want %v", c.name, got == id, c.reused)
		}
		if _, err := a.s.db.W.Exec(`DELETE FROM code_audits WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
}

// A round's stakes are one thing whether or not a gateway was set when they
// were decided: the floor is stored for a normal change and read back as the
// same bar; a row from before the floor reads as the floor.
func TestRoundStakesBarAgreesWithDecision(t *testing.T) {
	a, _ := auditAPEnv(t)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "First", Agent: "claude", Priority: "urgent"})
	a.finish(first.Key)
	a.stopWith("Shipped as #7.")
	id := a.step().reviewID.Int64
	decided, err := a.s.decideStakes(a.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	read, err := a.s.roundStakes(a.ctx, id)
	if err != nil || read.bar != decided.bar || read.bar != tierBar(decided.tier) {
		t.Errorf("decided %q, read %q (%v)", decided.bar, read.bar, err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE review_stakes SET bar = '' WHERE round_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if read, err := a.s.roundStakes(a.ctx, id); err != nil || read.bar != reviewFloorBar {
		t.Errorf("a legacy row reads %q (%v)", read.bar, err)
	}
}

// The usage grouping keeps the weakest= part of the header, and a call with
// none is grouped under "none".
func TestUsageByBarGroupsWeakest(t *testing.T) {
	e := newEnv(t)
	for _, bar := range []string{"weakest=claude haiku;model=m;quality=80;purpose=audit;from=request", "weakest=claude haiku", ""} {
		e.s.recordAICall(e.ctx, aiCall{task: "review", model: "m", outcome: "ok", bar: bar})
	}
	u, err := e.s.AIUsage(e.ctx, e.admin, AIUsageQuery{By: "bar"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, r := range u.Rows {
		got[r.Key] = r.Requests
	}
	if got["claude haiku"] != 2 || got["none"] != 1 || len(got) != 2 {
		t.Errorf("--by bar = %v", got)
	}
}

// The bar a task was held to is kept on the task, next to its id.
func TestGatewayTaskKeepsItsBar(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	box := ae.gatewayBox()
	ae.runnerSeen(ae.box, false)
	if _, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key}); err != nil {
		t.Fatal(err)
	}
	claim := ae.takeOn(box)
	if job := agentJobOf(t, claim); job.GatewayWeakest != reviewFloorBar {
		t.Fatalf("the job's weakest = %q", job.GatewayWeakest)
	}
	v := ae.startTask(claim.ID)
	var bar string
	if err := ae.s.db.R.QueryRow(`SELECT bar FROM gateway_tasks WHERE task_id = ?`, v.ID).Scan(&bar); err != nil || bar != "weakest="+reviewFloorBar+";from=request" {
		t.Errorf("gateway_tasks.bar = %q (%v)", bar, err)
	}
}

// TestReviewFloorBarIncludesQwen4AndLegacyCompatibility verifies WP-2977:
//   - reviewFloorBar lists both deepseek-v4.1-flash and qwen4-35b-a3b and
//     serializes on the OpenLLMs wire as a JSON array across chat, tools, and tasks
//   - legacy single-model "deepseek-v4.1-flash" rows remain classified as floor
//     bars across isReviewFloorBar, sonnetMeetsBar, parkGatewayBar, and roundStakes
//   - EnqueueRunnerJob accepts multi-model GatewayWeakest and rejects malformed lists
//   - paired PR audit peer excludes recognize qwen4/glm/minimax/inkling by model family
func TestReviewFloorBarIncludesQwen4AndLegacyCompatibility(t *testing.T) {
	models, ok := opencode.ParseWeakest(reviewFloorBar)
	if !ok || !slices.Equal(models, []string{"deepseek-v4.1-flash", "qwen4-35b-a3b"}) {
		t.Fatalf("reviewFloorBar = %q -> (%v, %v), want [deepseek-v4.1-flash qwen4-35b-a3b]", reviewFloorBar, models, ok)
	}
	if !isReviewFloorBar(reviewFloorBar) || !isReviewFloorBar(legacyReviewFloorBar) || isReviewFloorBar(elevatedAuditBar) || isReviewFloorBar(trustedAuditBar) {
		t.Fatalf("isReviewFloorBar mismatch for built-in bars")
	}
	for _, b := range []string{reviewFloorBar, legacyReviewFloorBar, qwen4FloorModel, elevatedAuditBar, trustedAuditBar, "claude-opus-5-5, qwen4-35b-a3b"} {
		if !sonnetMeetsBar(b) {
			t.Errorf("sonnetMeetsBar(%q) = false, want true", b)
		}
	}
	if sonnetMeetsBar("claude-opus-5-5") {
		t.Errorf("sonnetMeetsBar(claude-opus-5-5) = true, want false")
	}

	// Tool-calling completions serialize reviewFloorBar as a JSON array on routing.weakest.
	g := &fakeGateway{answer: `{"points": 5, "confidence": "medium", "reason": "fine"}`, served: "ollama-eshu/huihui_ai/Qwen4-abliterated:35b-a3b-UD-IQ3_S"}
	e, chain := floorEnv(t, g)
	var out struct {
		Points int `json:"points"`
	}
	toolCtx := withLLMTools(withGatewayRouting(aiContext(e.ctx, "review"), reviewRouting(19)), &llmToolConfig{
		tools: []ToolDef{{Name: "ping", Description: "ping", Parameters: map[string]any{"type": "object"}}},
		exec:  func(_ context.Context, _ string, _ json.RawMessage) string { return "pong" },
	})
	if _, _, err := e.s.runChain(toolCtx, chain, estimateSystem, "x", estimateSchema, &out, time.Minute); err != nil {
		t.Fatalf("tool completion failed: %v", err)
	}
	if got := g.weakestOf(0); !weakestMatches(got, reviewFloorBar) {
		t.Fatalf("tool completion routing.weakest = %#v, want array matching %q", got, reviewFloorBar)
	}

	// WP-2999 / Audit 7213.11 / 7287.4 (supersedes 7106.9): parkGatewayBar parks
	// review floor bars briefly (floorBarParkDuration = 5m, shorter than
	// gatewayRefusedFor = 30m) so a transient floor outage fails fast to local
	// fallback without tripping global backpressure, then re-opens automatically.
	now := e.clockNow()
	for _, floorBar := range []string{reviewFloorBar, legacyReviewFloorBar} {
		e.setClock(now)
		e.s.parkGatewayBar(e.ctx, &CodeAudit{ID: 1, Weakest: floorBar, targetFamily: "gemini"}, 0)
		if e.s.gatewayMeetsBar(floorBar, "gemini") {
			t.Errorf("gatewayMeetsBar(%q) = true immediately after parkGatewayBar, want false for floorBarParkDuration", floorBar)
		}
		e.setClock(now.Add(floorBarParkDuration + time.Second))
		if !e.s.gatewayMeetsBar(floorBar, "gemini") {
			t.Errorf("gatewayMeetsBar(%q) = false after floorBarParkDuration elapsed, want true", floorBar)
		}
	}
	e.setClock(now)

	// Legacy code_audits rows stored with "deepseek-v4.1-flash" are adopted by
	// prAuditAtHead for a reviewFloorBar round (7106.8).
	a, _ := auditAPEnv(t)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "First", Agent: "claude", Priority: "urgent"})
	a.finish(first.Key)
	a.grokPR(first.ID, 7, "aaa")
	var prID, forgeID int64
	if err := a.s.db.R.QueryRow(`SELECT id, forge_id FROM pull_requests WHERE number = 7`).Scan(&prID, &forgeID); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, pr_number, ref, status, model, models, author_model, title, owner_id, created_at, weakest)
		VALUES (?, ?, 'acme/app', 'pr', ?, 7, 'aaa', 'done', 'gateway/deepseek/deepseek-v4.1-flash', '[{"cli":"gateway","model":"audit"}]', 'claude-opus-5-5', 'acme/app#7', ?, 0, ?)`,
		a.p.ID, forgeID, prID, a.admin.User.ID, legacyReviewFloorBar)
	if err != nil {
		t.Fatal(err)
	}
	legacyAuditID, _ := res.LastInsertId()
	adopted, err := a.s.prAuditAtHead(a.ctx, &PullRequest{ID: prID, HeadSHA: "aaa"}, "claude-opus-5-5", reviewFloorBar, nil)
	if err != nil || adopted != legacyAuditID {
		t.Fatalf("prAuditAtHead(reviewFloorBar) = %d (%v), want legacy audit %d", adopted, err, legacyAuditID)
	}

	// Legacy review_stakes rows stored with "deepseek-v4.1-flash" upgrade to the
	// current reviewFloorBar (including qwen4-35b-a3b) when read by roundStakes.
	a.stopWith("Shipped as #7.")
	id := a.step().reviewID.Int64
	if _, err := a.s.db.W.Exec(`INSERT OR REPLACE INTO review_stakes(round_id, tier, why, bar, rule, created_at) VALUES (?, ?, '', ?, ?, ?)`,
		id, StakesNormal, legacyReviewFloorBar, StakesRule, a.s.nowMS()); err != nil {
		t.Fatal(err)
	}
	if rs, err := a.s.roundStakes(a.ctx, id); err != nil || rs.bar != reviewFloorBar {
		t.Fatalf("legacy review_stakes read = %q (%v), want %q", rs.bar, err, reviewFloorBar)
	}

	// EnqueueRunnerJob accepts valid weakest lists, normalizes the stored
	// GatewayWeakest value, and rejects malformed ones (7106.12).
	ae := newAgentEnv(t)
	ae.gatewayBox()
	validIn, _ := json.Marshal(AgentJob{
		CLI: GatewayCLI, Model: gatewayAuditModel, Prompt: "audit", Repo: "https://example.invalid/r.git", Base: "main",
		GatewayWeakest: " deepseek-v4.1-flash , qwen4-35b-a3b ",
	})
	storedJob, err := ae.s.EnqueueRunnerJob(ae.ctx, ae.admin, RunnerJobInput{Kind: JobAudit, Input: validIn, Timeout: 60})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob valid weakest list: %v", err)
	}
	var storedInput []byte
	if err := ae.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, storedJob.ID).Scan(&storedInput); err != nil {
		t.Fatalf("read stored job input: %v", err)
	}
	var gotAgentJob AgentJob
	if err := json.Unmarshal(storedInput, &gotAgentJob); err != nil {
		t.Fatalf("unmarshal stored job input: %v", err)
	}
	if gotAgentJob.GatewayWeakest != reviewFloorBar {
		t.Fatalf("stored GatewayWeakest = %q, want normalized %q", gotAgentJob.GatewayWeakest, reviewFloorBar)
	}
	badIn, _ := json.Marshal(AgentJob{
		CLI: GatewayCLI, Model: gatewayAuditModel, Prompt: "audit", Repo: "https://example.invalid/r.git", Base: "main",
		GatewayWeakest: "deepseek-v4.1-flash,",
	})
	if _, err := ae.s.EnqueueRunnerJob(ae.ctx, ae.admin, RunnerJobInput{Kind: JobAudit, Input: badIn, Timeout: 60}); err == nil {
		t.Fatalf("EnqueueRunnerJob accepted trailing comma in GatewayWeakest")
	}

	// Paired PR audit peer excludes use model family globs (not host provider globs)
	// for Qwen4, GLM, MiniMax, and Inkling so multi-family audits stay diverse.
	for model, wantGlob := range map[string]string{
		"nvidia/qwen/qwen4-35b-a3b":                                "*qwen*",
		"ollama-eshu/huihui_ai/Qwen4-abliterated:35b-a3b-UD-IQ3_S": "*qwen*",
		"nvidia/z-ai/glm-5.3-flash":                                "*glm*",
		"nvidia/minimaxai/minimax-m3.1-flash":                      "*minimax*",
		"nvidia/inkling-2-mini":                                    "*inkling*",
	} {
		globs := unknownModelExcludeGlobs(model)
		if !slices.Contains(globs, wantGlob) {
			t.Errorf("unknownModelExcludeGlobs(%q) = %v, missing %q", model, globs, wantGlob)
		}
		if slices.Contains(globs, "*nvidia*") || slices.Contains(globs, "*ollama-eshu*") {
			t.Errorf("unknownModelExcludeGlobs(%q) = %v, must not exclude whole host provider", model, globs)
		}
		if _, err := cleanGatewayExclude(globs); err != nil {
			t.Errorf("cleanGatewayExclude(unknownModelExcludeGlobs(%q)) failed: %v", model, err)
		}
	}
}

// TestAudit7131WeakestAndExcludeInvariants proves every Audit #7131 defect fix:
//   - 7131.1: invalid non-empty weakest fails closed across CreateTask,
//     openaiComplete, CompleteWithTools, and GatewayHelperChat (zero upstream calls).
//   - 7131.2: findingFinder parses comma-separated weakest lists per-entry and
//     resolves the weakest bar without inflating to higher-precedence families
//     or leaking effort suffixes across commas.
//   - 7131.3: unknownModelExcludeGlobs never emits >100-char/invalid-leading-char
//     globs, never emits route-wide globs like "*free*", and passes cleanGatewayExclude.
//   - 7131.6: prepareAudit (RerunAudit) and preparePairedSecondAudit upgrade
//     legacyReviewFloorBar to reviewFloorBar.
//   - 7131.7: isReviewFloorBar, sameAuditBar, and gatewayBarKey are order-,
//     case-, and whitespace-insensitive.
func TestAudit7131WeakestAndExcludeInvariants(t *testing.T) {
	// 7131.1: Wire encoders fail closed on invalid non-empty weakest with zero upstream calls.
	t.Run("wire_encoders_fail_closed_on_invalid_weakest", func(t *testing.T) {
		g := &fakeGateway{answer: `{"points": 5, "confidence": "medium", "reason": "ok"}`, served: "deepseek-v4.1-flash"}
		e, chain := floorEnv(t, g)
		badBar := "deepseek-v4.1-flash,"
		var out struct {
			Points int `json:"points"`
		}

		// openaiComplete via runChain
		badCtx := withGatewayRouting(aiContext(e.ctx, "review"), &gatewayRouting{prefix: "wp-bad", paid: "fallback", weakest: badBar})
		if _, _, err := e.s.runChain(badCtx, chain, estimateSystem, "x", estimateSchema, &out, time.Minute); err == nil {
			t.Fatalf("openaiComplete accepted invalid weakest %q", badBar)
		}

		// CompleteWithTools via runChain
		badToolCtx := withLLMTools(badCtx, &llmToolConfig{
			tools: []ToolDef{{Name: "ping", Description: "ping", Parameters: map[string]any{"type": "object"}}},
			exec:  func(_ context.Context, _ string, _ json.RawMessage) string { return "pong" },
		})
		if _, _, err := e.s.runChain(badToolCtx, chain, estimateSystem, "x", estimateSchema, &out, time.Minute); err == nil {
			t.Fatalf("CompleteWithTools accepted invalid weakest %q", badBar)
		}

		// CreateTask via httpLLM
		pid := e.s.gatewayID(e.ctx)
		prov, err := e.s.aiProvider(e.ctx, pid)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.LLM.(*httpLLM).CreateTask(e.ctx, prov, gatewayTaskSpec{Model: "audit", Prompt: "x", Weakest: badBar}, strings.NewReader("tar"), 3); err == nil {
			t.Fatalf("CreateTask accepted invalid weakest %q", badBar)
		}

		g.mu.Lock()
		nCalls := len(g.bodies)
		g.mu.Unlock()
		if nCalls != 0 {
			t.Fatalf("invalid weakest still sent %d upstream HTTP requests, want 0", nCalls)
		}
	})

	// 7131.2: findingFinder parses comma-separated weakest lists without family
	// precedence inflation or cross-comma effort leakage.
	t.Run("finding_finder_comma_separated_weakest_bar", func(t *testing.T) {
		a, _ := auditAPEnv(t)
		iss := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Bar test", Agent: "claude"})
		a.grokPR(iss.ID, 11, "sha11")
		var forgeID int64
		if err := a.s.db.R.QueryRow(`SELECT forge_id FROM pull_requests WHERE number = 11`).Scan(&forgeID); err != nil {
			t.Fatal(err)
		}
		sonnet := strength.Parse("claude-sonnet-5-5", "")
		for _, tc := range []struct {
			name        string
			model       string
			weakest     string
			wantBarFam  string
			wantBarName string
			wantEffort  string
			wantSonnet  strength.Verdict
			wantVBar    string
		}{
			{
				name:        "floor_with_opus_does_not_inflate",
				model:       "nvidia/qwen/qwen4-35b-a3b",
				weakest:     "deepseek-v4.1-flash, claude-opus-5-5",
				wantBarFam:  "deepseek-flash",
				wantBarName: "deepseek-v4.1-flash",
				wantSonnet:  strength.AtLeast,
				wantVBar:    trustedAuditBar,
			},
			{
				name:        "opus_with_floor_reversed",
				model:       "nvidia/qwen/qwen4-35b-a3b",
				weakest:     "claude-opus-5-5, deepseek-v4.1-flash",
				wantBarFam:  "deepseek-flash",
				wantBarName: "deepseek-v4.1-flash",
				wantSonnet:  strength.AtLeast,
				wantVBar:    trustedAuditBar,
			},
			{
				name:        "review_floor_bar_keeps_bounded_tier1",
				model:       "nvidia/qwen/qwen4-35b-a3b",
				weakest:     reviewFloorBar,
				wantBarFam:  "deepseek-flash",
				wantBarName: "deepseek-v4.1-flash",
				wantSonnet:  strength.AtLeast,
				wantVBar:    trustedAuditBar,
			},
			{
				name:        "opus_with_unranked_free_floor_does_not_inflate_to_opus",
				model:       "opencode/qwen4-35b-a3b-free",
				weakest:     "claude-opus-5-5, qwen4-35b-a3b",
				wantBarFam:  "",
				wantBarName: "qwen4-35b-a3b",
				wantSonnet:  strength.AtLeast,
				wantVBar:    trustedAuditBar,
			},
			{
				name:        "effort_suffix_does_not_leak_across_comma",
				model:       "nvidia/qwen/qwen4-35b-a3b",
				weakest:     "claude-haiku-5-5, gemini-4-neon-high",
				wantBarFam:  "haiku",
				wantBarName: "claude-haiku-5-5",
				wantEffort:  "",
				wantSonnet:  strength.AtLeast,
				wantVBar:    trustedAuditBar,
			},
			{
				name:        "sonnet_and_opus_resolves_single_weakest_model_name",
				model:       "nvidia/qwen/qwen4-35b-a3b",
				weakest:     "claude-sonnet-5-5, claude-opus-5-5",
				wantBarFam:  "sonnet",
				wantBarName: "claude-sonnet-5-5",
				wantSonnet:  strength.AtLeast,
				wantVBar:    trustedAuditBar,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, model, weakest, owner_id, created_at)
					VALUES (?, ?, 'acme/app', 'branch', 'main', 'done', ?, ?, ?, 0)`,
					a.p.ID, forgeID, tc.model, tc.weakest, a.admin.User.ID)
				if err != nil {
					t.Fatal(err)
				}
				audID, _ := res.LastInsertId()
				if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem) VALUES (?, 1, 'Finding', 'a.go', 1, 'high', 'bug')`, audID); err != nil {
					t.Fatal(err)
				}
				finder, bar, err := findingFinder(a.ctx, a.s.db.R, audID, 1)
				if err != nil {
					t.Fatalf("findingFinder: %v", err)
				}
				if bar.Family != tc.wantBarFam || bar.Name != tc.wantBarName || bar.Effort != tc.wantEffort {
					t.Fatalf("bar = %+v, want family=%q name=%q effort=%q", bar, tc.wantBarFam, tc.wantBarName, tc.wantEffort)
				}
				if v, reason := strength.CompareWithBar(sonnet, finder, bar); v != tc.wantSonnet {
					t.Fatalf("CompareWithBar(sonnet, %v, %v) = (%v, %q), want %v", finder, bar, v, reason, tc.wantSonnet)
				}
				if gotVBar := strength.VerifierBar(finder, bar, trustedAuditBar, trustedAuditBar, strongVerifierBar, arbiterWeakestModelName); gotVBar != tc.wantVBar {
					t.Fatalf("VerifierBar = %q, want %q", gotVBar, tc.wantVBar)
				}
			})
		}
	})

	// 7131.3: unknownModelExcludeGlobs always returns cleanGatewayExclude-valid
	// globs and never emits route-wide globs like "*free*" or host-wide fallbacks.
	t.Run("unknown_model_exclude_globs_always_valid_and_safe", func(t *testing.T) {
		for _, route := range []string{"free", "extract/safety", "extract/judge", "gateway/free", "openllms/audit", "review-verify", "code", "prep", "auto"} {
			if got := unknownModelExcludeGlobs(route); len(got) != 0 {
				t.Errorf("unknownModelExcludeGlobs(%q) = %v, want nil for route/purpose name", route, got)
			}
		}
		// >32-glob multi-family string must not fall back to host-prefix glob "*nvidia*".
		manyFams := "nvidia/claude-gpt-gemini-grok-deepseek-mistral-qwen-kimi-glm-llama-minimax-mimo-inkling-solar-flint-nemotron-sealion-gemma-cohere-phi-granite-step-doubao-hunyuan-yi"
		if got := unknownModelExcludeGlobs(manyFams); len(got) != 0 {
			t.Errorf("unknownModelExcludeGlobs(manyFams) = %v, want nil (must not emit *nvidia*)", got)
		}
		for _, edge := range []string{
			"qwen4-" + strings.Repeat("a", 94),
			"nvidia/qwen/" + strings.Repeat("a", 95),
			"-qwen4",
			".qwen4-35b-a3b",
			strings.Repeat("z", 100),
			"custom-org/" + strings.Repeat("b", 100),
			"bad model with spaces",
		} {
			got := unknownModelExcludeGlobs(edge)
			if _, err := cleanGatewayExclude(got); err != nil {
				t.Errorf("cleanGatewayExclude(unknownModelExcludeGlobs(%q) = %v) failed: %v", edge, got, err)
			}
		}
		// 100-char qwen4 name still keeps "*qwen*" even when "*/"+last exceeds 100 chars.
		if got := unknownModelExcludeGlobs("qwen4-" + strings.Repeat("a", 94)); !slices.Contains(got, "*qwen*") {
			t.Errorf("long qwen4 exclude = %v, want *qwen*", got)
		}
		if got := unknownModelExcludeGlobs("-qwen4"); !slices.Contains(got, "*qwen*") {
			t.Errorf("leading-dash qwen4 exclude = %v, want *qwen*", got)
		}
	})

	// 7131.6: Rerunning a legacy floor audit and preparePairedSecondAudit upgrade
	// legacyReviewFloorBar to reviewFloorBar.
	t.Run("rerun_and_paired_second_upgrade_legacy_floor_bar", func(t *testing.T) {
		a, _ := auditAPEnv(t)
		prep1 := &preparedAudit{
			audit: &CodeAudit{
				projectID: a.p.ID,
				Repo:      "acme/app",
				Target:    "pr",
				Ref:       "sha1",
			},
		}
		p2 := preparePairedSecondAudit(prep1, AuditInput{
			chain:   []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
			weakest: legacyReviewFloorBar,
		})
		if p2 == nil || p2.audit.Weakest != reviewFloorBar {
			t.Fatalf("preparePairedSecondAudit(legacyReviewFloorBar) weakest = %q, want %q", p2.audit.Weakest, reviewFloorBar)
		}

		// prepareAudit upgrades legacyReviewFloorBar when gateway is in the chain.
		iss := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Rerun test", Agent: "claude"})
		a.grokPR(iss.ID, 12, "sha12")
		a.s.LLM = &taskLLM{LLM: a.s.LLM, tasks: map[string]*gatewayTask{}}
		if err := a.s.EnsureLLMGateway(a.ctx, GatewaySetup{BaseURL: "https://openllms.test", APIKey: "k", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		prep, _, err := a.s.prepareAudit(a.ctx, a.admin, AuditInput{
			Project: a.p.Key,
			Repo:    "acme/app",
			Target:  "pr",
			PR:      12,
			chain:   []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
			weakest: legacyReviewFloorBar,
		})
		if err != nil {
			t.Fatalf("prepareAudit: %v", err)
		}
		if prep.audit.Weakest != reviewFloorBar {
			t.Fatalf("prepareAudit(legacyReviewFloorBar) weakest = %q, want %q", prep.audit.Weakest, reviewFloorBar)
		}
	})

	// 7131.7: Order-, case-, and whitespace-insensitive weakest bar comparisons and keys.
	t.Run("order_and_whitespace_insensitive_bar_comparisons", func(t *testing.T) {
		for _, floor := range []string{
			reviewFloorBar,
			legacyReviewFloorBar,
			"qwen4-35b-a3b, deepseek-v4.1-flash",
			"  QWEN4-35B-A3B , deepseek-v4.1-flash  ",
			"deepseek-v4.1-flash,deepseek-v4.1-flash,qwen4-35b-a3b",
		} {
			if !isReviewFloorBar(floor) {
				t.Errorf("isReviewFloorBar(%q) = false, want true", floor)
			}
			if !sameAuditBar(floor, reviewFloorBar) || !sameAuditBar(floor, legacyReviewFloorBar) {
				t.Errorf("sameAuditBar(%q, floor) = false, want true", floor)
			}
		}
		if !sameAuditBar("a,b", "a, b") || !sameAuditBar("b, a", "a, b") || !sameAuditBar("a, a, b", "B, A") {
			t.Fatalf("sameAuditBar failed order/whitespace/dedup equivalence")
		}
		k1 := gatewayBarKey("a,b", "deepseek")
		k2 := gatewayBarKey("a, b", "deepseek")
		k3 := gatewayBarKey("b, a", "deepseek")
		if k1 != k2 || k2 != k3 {
			t.Fatalf("gatewayBarKey mismatch: %q vs %q vs %q", k1, k2, k3)
		}
	})
}
