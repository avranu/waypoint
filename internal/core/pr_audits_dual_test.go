package core

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

// dualAuditBox registers an online runner capable of Cursor, Claude, and
// gateway audits.
func (be *bsEnv) dualAuditBox(clis ...string) *Runner {
	be.t.Helper()
	var list []RunnerCLI
	for _, c := range clis {
		list = append(list, RunnerCLI{Name: c})
	}
	return be.runner(be.admin, "dualbox", func(r *RunnerRegistration) {
		r.CLIs = list
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
	})
}

func (be *bsEnv) prAuditRows(prID int64) []*CodeAudit {
	be.t.Helper()
	be.s.Wait()
	rows, err := be.s.db.R.QueryContext(be.ctx, `SELECT `+auditCols+auditFrom+` WHERE a.pr_id = ? AND a.purpose = '' ORDER BY a.id`, prID)
	if err != nil {
		be.t.Fatal(err)
	}
	defer rows.Close()
	var out []*CodeAudit
	for rows.Next() {
		a, err := scanAudit(rows)
		if err != nil {
			be.t.Fatal(err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		be.t.Fatal(err)
	}
	return out
}

// On a PR's first head with the default chain (Cursor Grok + gateway/audit) and
// a runner that can run both, Waypoint launches two full audits side by side
// from different model families; the second audit finishing clean never shadows
// the first audit's findings; and a later head still gets a single follow-up
// audit (WP-1938, WP-2037).
func TestFirstHeadDualFullAuditsCursorAndGateway(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	box := be.dualAuditBox("cursor")
	be.auditOn()
	pr := be.openMine()

	audits := be.prAuditRows(pr.ID)
	if len(audits) != 2 {
		t.Fatalf("first-head audits = %d, want 2: %v", len(audits), be.audits())
	}
	a1, a2 := audits[0], audits[1]
	wantKey1 := "pr-audit:" + itoa64(pr.ID) + ":" + strings.ToLower(pr.HeadSHA)
	wantKey2 := wantKey1 + ":2"
	if a1.requestKey != wantKey1 || a2.requestKey != wantKey2 {
		t.Fatalf("request keys = (%q, %q), want (%q, %q)", a1.requestKey, a2.requestKey, wantKey1, wantKey2)
	}
	if a1.overRef != "" || a2.overRef != "" {
		t.Fatalf("first-head audits must be full audits: over_ref=(%q, %q)", a1.overRef, a2.overRef)
	}
	if a1.prompt != a2.prompt {
		t.Errorf("first-head dual audits should share the same prompt/ledger")
	}

	// Re-triggering ready or unsettled creates no 3rd audit.
	be.ready(pr)
	if got := be.prAuditRows(pr.ID); len(got) != 2 {
		t.Fatalf("ready created duplicate audits: %d", len(got))
	}

	// Verify the two queued jobs target different model families:
	// Audit 1 -> cursor/grok-4.7-high; Audit 2 -> gateway/audit excluding *claude* and *grok*.
	j1 := be.auditJob(a1.ID)
	j2 := be.auditJob(a2.ID)
	if j1.CLI != "cursor" || !strings.Contains(j1.Model, "grok") {
		t.Fatalf("audit 1 job = %s/%s, want cursor/grok-*", j1.CLI, j1.Model)
	}
	if j2.CLI != GatewayCLI || j2.Model != gatewayAuditModel {
		t.Fatalf("audit 2 job = %s/%s, want gateway/audit", j2.CLI, j2.Model)
	}
	if !slices.Contains(j2.GatewayExclude, "*claude*") || !slices.Contains(j2.GatewayExclude, "*grok*") {
		t.Fatalf("audit 2 gateway exclude = %v, want both *claude* and *grok*", j2.GatewayExclude)
	}

	// Take both jobs: finish Audit 1 first with a high finding, then finish
	// Audit 2 later with 0 findings. Audit 2 must NOT shadow Audit 1's finding.
	c1 := be.takeAudit(box)
	c2 := be.takeAudit(box)
	// Match claims to audit IDs (runner polls in order, but be explicit).
	claim1, claim2 := c1, c2
	if agentJobOf(t, c1).CLI == GatewayCLI {
		claim1, claim2 = c2, c1
	}
	be.finishAudit(claim1, "done", [2]string{"high", "Auth bypass on export"})
	be.finishAudit(claim2, "done")

	rd, err := be.s.PRReadiness(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !slicesHas(rd.Reasons, "audit #"+itoa64(a1.ID)+" has 1 critical or high") {
		t.Fatalf("audit 2 finishing clean shadowed audit 1's high finding: ready=%v reasons=%q", rd.Ready, rd.Reasons)
	}
	todo, err := be.s.auditTodoErr(be.ctx, pr.ID)
	if err != nil || len(todo) != 1 || todo[0].Audit != a1.ID {
		t.Fatalf("auditTodoErr = %+v (%v), want 1 finding from audit #%d", todo, err, a1.ID)
	}

	// A later head gets ONLY ONE follow-up audit over the first head.
	be.pushMine("8888888bbbb")
	be.ready(be.pr(7))
	afterPush := be.prAuditRows(pr.ID)
	if len(afterPush) != 3 {
		t.Fatalf("later head audits = %d (want 3 total: 2 first-head + 1 follow-up): %v", len(afterPush), be.audits())
	}
	a3 := afterPush[2]
	if a3.requestKey != "pr-audit:"+itoa64(pr.ID)+":8888888bbbb" || a3.overRef != "7777777aaaa" {
		t.Fatalf("later head audit = key:%q over:%q, want follow-up of 7777777aaaa", a3.requestKey, a3.overRef)
	}
}

// With two distinct CLI families (e.g. AllowClaudeSonnet + Cursor, no gateway),
// both first-head audits run in parallel; the babysitter waits until BOTH end
// before launching ONE fix round containing findings from both audits, and
// merge holds track findings from both audits independently (WP-1938, WP-2037).
func TestFirstHeadDualAuditsWaitForBothAndBatchFindings(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	allow := true
	if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{AllowClaudeSonnet: &allow}); err != nil {
		t.Fatal(err)
	}
	box := be.dualAuditBox("cursor", "claude")
	be.auditOn()
	pr := be.openMine()
	be.start(pr)

	audits := be.prAuditRows(pr.ID)
	if len(audits) != 2 {
		t.Fatalf("expected 2 first-head audits with Cursor + Claude Sonnet, got %d", len(audits))
	}
	a1, a2 := audits[0], audits[1]
	j1, j2 := be.auditJob(a1.ID), be.auditJob(a2.ID)
	if j1.CLI != "cursor" || j2.CLI != "claude" {
		t.Fatalf("expected (cursor, claude), got (%s/%s, %s/%s)", j1.CLI, j1.Model, j2.CLI, j2.Model)
	}

	c1 := be.takeAudit(box)
	c2 := be.takeAudit(box)
	claim1, claim2 := c1, c2
	if agentJobOf(t, c1).CLI == "claude" {
		claim1, claim2 = c2, c1
	}

	// Finish Audit 1 with a high finding while Audit 2 is still running:
	// CI passes, but babysitter must wait for Audit 2 so one fix batch answers both.
	be.ci(pr.HeadSHA, CheckSuccess)
	be.finishAudit(claim1, "done", [2]string{"high", "SQL injection"})
	be.step()
	if b := be.babysit(); b.Round != 0 || len(be.jobs()) != 0 || b.State != BabysitWaitingReview {
		t.Fatalf("babysitter started round before second first-head audit finished: %+v jobs=%v", b, be.jobs())
	}
	if r := be.reasons(7); !strings.Contains(r, "waiting for audit #"+itoa64(a2.ID)) {
		t.Fatalf("expected readiness to wait for audit #%d, got %q", a2.ID, r)
	}

	// Finish Audit 2 with a high + medium finding: now ONE round starts with all 3 findings.
	be.finishAudit(claim2, "done", [2]string{"high", "Race condition"}, [2]string{"medium", "Missing timeout"})
	be.step()
	b := be.babysit()
	jobs := be.jobs()
	if b.Round != 1 || len(jobs) != 1 || len(b.Rounds[0].Findings) != 3 {
		t.Fatalf("expected 1 batched round with 3 findings from both audits: %+v jobs=%v", b, jobs)
	}
	prompt := be.jobInput(jobs[0]).Prompt
	wantHeader := "## Audit findings (3), from audits #" + itoa64(a1.ID) + ", #" + itoa64(a2.ID)
	for _, want := range []string{wantHeader, itoa64(a1.ID) + ".1 high", itoa64(a2.ID) + ".1 high", itoa64(a2.ID) + ".2 medium"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("batched round prompt missing %q:\n%s", want, prompt)
		}
	}

	// Both audits hold merge until their respective high findings are resolved.
	rd, err := be.s.PRReadiness(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slicesHas(rd.Reasons, "audit #"+itoa64(a1.ID)+" has 1 critical or high") ||
		!slicesHas(rd.Reasons, "audit #"+itoa64(a2.ID)+" has 1 critical or high") {
		t.Fatalf("expected merge holds from both audits, got %q", rd.Reasons)
	}
	be.confirmFixed(itoa64(a1.ID) + ".1")
	rd, err = be.s.PRReadiness(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !slicesHas(rd.Reasons, "audit #"+itoa64(a2.ID)+" has 1 critical or high") {
		t.Fatalf("expected audit #%d to keep holding after audit #%d fixed: ready=%v reasons=%q", a2.ID, a1.ID, rd.Ready, rd.Reasons)
	}
	be.confirmFixed(itoa64(a2.ID) + ".1")
	if r := be.reasons(7); strings.Contains(r, "audit #") {
		t.Fatalf("expected audit holds cleared after both high findings fixed, got %q", r)
	}
}

// When Audit 1 fails Cursor and falls back to gateway/audit while Audit 2 is
// already queued/running on gateway/audit without a served_by model yet, Audit 1
// defers instead of launching a duplicate untargeted gateway audit; once Audit 2
// records its gateway served_by model, Audit 1 wakes and excludes Audit 2's
// family (WP-2037).
func TestFirstHeadDualAuditsFallbackNeverDuplicatesPeerFamily(t *testing.T) {
	be := newBabysitEnv(t)
	gw := taskGateway(t, be.s)
	box := be.dualAuditBox("cursor")
	be.auditOn()
	pr := be.openMine()

	audits := be.prAuditRows(pr.ID)
	if len(audits) != 2 {
		t.Fatalf("expected 2 first-head audits, got %d", len(audits))
	}
	a1 := audits[0]

	// Claim both initial jobs: cursor/grok-4.7-high (a1) and gateway/audit (a2).
	c1 := be.takeAudit(box)
	c2 := be.takeAudit(box)
	claim1, claim2 := c1, c2
	if agentJobOf(t, c1).CLI == GatewayCLI {
		claim1, claim2 = c2, c1
	}

	// Fail Audit 1's cursor/grok-4.7-high -> moves to cursor/grok-4.7-medium.
	be.failJob(claim1, "cursor rate limit")
	claim1Med := be.takeAudit(box)
	if in := agentJobOf(t, claim1Med); in.CLI != "cursor" || in.Model != "grok-4.7-medium" {
		t.Fatalf("expected cursor/grok-4.7-medium, got %s/%s", in.CLI, in.Model)
	}
	// Fail cursor/grok-4.7-medium -> Audit 1 reaches slot 2 (gateway/audit),
	// while Audit 2's gateway job has NOT started a gateway task (no served_by) yet.
	be.failJob(claim1Med, "cursor rate limit")

	// Audit 1 must defer (stay queued with job_id=nil at slot 2) instead of
	// launching a competing untargeted gateway/audit job.
	cur1, err := be.s.auditRow(be.ctx, a1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur1.Status != AuditQueued || cur1.JobID != nil || cur1.Slot != 2 {
		t.Fatalf("audit 1 should defer at slot 2 while peer has no served_by: status=%s job=%v slot=%d", cur1.Status, cur1.JobID, cur1.Slot)
	}

	// Now Audit 2 starts its gateway task (queued, no served_by yet), then the
	// gateway assigns google/gemini-2.5-pro on poll (gatewayView).
	archive := bytes.NewReader([]byte("tar-archive-bytes"))
	v, err := be.s.StartGatewayTask(be.ctx, be.admin, claim2.ID, "Audit the PR.", archive, int64(archive.Len()))
	if err != nil {
		t.Fatalf("StartGatewayTask: %v", err)
	}
	gw.mu.Lock()
	gw.tasks[v.ID].Status = "running"
	gw.tasks[v.ID].ServedBy = "google/gemini-2.5-pro"
	gw.mu.Unlock()
	if _, err := be.s.GatewayTask(be.ctx, be.admin, claim2.ID); err != nil {
		t.Fatalf("GatewayTask: %v", err)
	}
	be.s.Wait()

	// Audit 1 should wake automatically and enqueue gateway/audit excluding *gemini* and *claude*.
	woke1 := be.takeAudit(box)
	in1 := agentJobOf(t, woke1)
	if in1.CLI != GatewayCLI || in1.Model != gatewayAuditModel {
		t.Fatalf("woken audit 1 = %s/%s, want gateway/audit", in1.CLI, in1.Model)
	}
	if !slices.Contains(in1.GatewayExclude, "*gemini*") || !slices.Contains(in1.GatewayExclude, "*claude*") {
		t.Fatalf("woken audit 1 GatewayExclude = %v, want *gemini* and *claude*", in1.GatewayExclude)
	}
	if slices.Contains(in1.GatewayExclude, "*grok*") {
		t.Fatalf("woken audit 1 should NOT exclude *grok* (Audit 2 is gemini): %v", in1.GatewayExclude)
	}
}

// If Audit 1 finishes done with a high finding and Audit 2 finishes later as
// failed, Audit 1's finding still holds merge; once fixed, readiness notes
// report Audit 2 ended failed without blocking merge (WP-2037).
func TestFirstHeadDualAuditsPeerFailurePreservesHold(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	box := be.dualAuditBox("cursor")
	be.auditOn()
	pr := be.openMine()

	audits := be.prAuditRows(pr.ID)
	if len(audits) != 2 {
		t.Fatalf("expected 2 first-head audits, got %d", len(audits))
	}
	a1, a2 := audits[0], audits[1]

	c1 := be.takeAudit(box)
	c2 := be.takeAudit(box)
	claim1, claim2 := c1, c2
	if agentJobOf(t, c1).CLI == GatewayCLI {
		claim1, claim2 = c2, c1
	}

	be.finishAudit(claim1, "done", [2]string{"high", "Leaked credential"})
	// Fail Audit 2 through the real runner job path (after a short tick so its
	// finished_at is strictly later than Audit 1's).
	be.setClock(be.clockNow().Add(5 * time.Second))
	be.failJob(claim2, "gateway error")
	// Audit 2 is a PR audit with a passing fault -> queued for 1 rerun; exhaust it.
	cur, err := be.s.auditRow(be.ctx, a2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Status != AuditQueued {
		t.Fatalf("expected audit #%d to be queued for passing-fault rerun, got %s", a2.ID, cur.Status)
	}
	be.setClock(be.clockNow().Add(auditRetryStep + time.Minute))
	be.s.CheckAudits(be.ctx)
	be.s.Wait()
	be.failJob(be.takeAudit(box), "gateway error")

	rd, err := be.s.PRReadiness(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !slicesHas(rd.Reasons, "audit #"+itoa64(a1.ID)+" has 1 critical or high") {
		t.Fatalf("peer failure cleared audit 1's high hold: ready=%v reasons=%q notes=%q", rd.Ready, rd.Reasons, rd.Notes)
	}

	be.confirmFixed(itoa64(a1.ID) + ".1")
	rd, err = be.s.PRReadiness(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if slicesHas(rd.Reasons, "audit #") {
		t.Fatalf("unexpected audit hold after fixing finding: %q", rd.Reasons)
	}
	if !slicesHas(rd.Notes, "audit #"+itoa64(a2.ID)+" ended failed: not holding the merge") {
		t.Fatalf("expected note for failed peer audit #%d, got %q", a2.ID, rd.Notes)
	}
}

// Gateway-only deployments never spawn duplicate untargeted gateway audits when
// multi-model council is off, and use two distinct target_family pins from
// mm.Families when multi-model council is explicitly enabled on the project.
func TestFirstHeadDualAuditsGatewayOnlyCouncilIntegration(t *testing.T) {
	t.Run("council off stays single gateway audit", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		// Runner with no cursor CLI -> default chain lands on gateway/audit only.
		be.dualAuditBox("claude")
		be.auditOn()
		pr := be.openMine()
		got := be.prAuditRows(pr.ID)
		if len(got) != 1 {
			t.Fatalf("gateway-only without council should create 1 audit, got %d", len(got))
		}
		if got[0].targetFamily != "" {
			t.Fatalf("council-off gateway audit targetFamily = %q, want empty", got[0].targetFamily)
		}
		if j := be.auditJob(got[0].ID); j.CLI != GatewayCLI || j.GatewayTargetFamily != "" {
			t.Fatalf("council-off gateway job = (CLI=%s target=%q), want (gateway, \"\")", j.CLI, j.GatewayTargetFamily)
		}
	})

	t.Run("council enabled spawns two distinct target_family audits", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		be.dualAuditBox("claude")
		be.auditOn()
		on := true
		fams := []string{"claude", "grok", "gemini"}
		if _, err := be.s.SavePipeline(be.ctx, be.admin, be.p.Key, "", pipeline.SaveOverrideInput{
			Overrides: pipeline.ConfigOverride{
				MultiModel: &pipeline.MultiModelOverride{
					Enabled:  &on,
					Families: &fams,
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		pr := be.openMine()
		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("gateway-only with council enabled should create 2 audits, got %d", len(audits))
		}
		// PR is authored by claude (bsPR agent), so non-author families grok & gemini come first.
		if audits[0].targetFamily != "grok" || audits[1].targetFamily != "gemini" {
			t.Fatalf("target families = (%q, %q), want (grok, gemini)", audits[0].targetFamily, audits[1].targetFamily)
		}
		j1, j2 := be.auditJob(audits[0].ID), be.auditJob(audits[1].ID)
		if j1.GatewayTargetFamily != "grok" || j2.GatewayTargetFamily != "gemini" {
			t.Fatalf("job target families = (%q, %q), want (grok, gemini)", j1.GatewayTargetFamily, j2.GatewayTargetFamily)
		}
	})
}

// Fast-forward push cancels both first-head audits as superseded, and
// CancelAndRequeueAudit / RerunAudit on the second audit (:2) replaces it under
// its own :2 key without colliding with Audit 1 (WP-2037, WP-2153, WP-2155).
func TestFirstHeadDualAuditsSupersessionAndRequeue(t *testing.T) {
	t.Run("fast-forward push cancels both first-head audits", func(t *testing.T) {
		const (
			shaA = "7777777aaaa"
			shaB = "8888888bbbb"
		)
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		box := be.dualAuditBox("cursor")
		be.auditOn()
		be.sg.setContainsFn(dagContains(map[string][]string{shaB: {shaA}}))
		pr := be.openMine()

		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 first-head audits, got %d", len(audits))
		}
		j1 := be.takeAudit(box)
		j2 := be.takeAudit(box)

		be.pushMine(shaB)

		for _, a := range audits {
			got, err := be.s.GetAudit(be.ctx, be.admin, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != AuditCancelled || !strings.Contains(got.Error, "Superseded by push to "+short(shaB)) {
				t.Fatalf("audit #%d after fast-forward push = %s %q, want superseded cancel", a.ID, got.Status, got.Error)
			}
		}
		if st := be.jobState(j1.ID); st != "cancelled" {
			t.Errorf("job 1 state = %q, want cancelled", st)
		}
		if st := be.jobState(j2.ID); st != "cancelled" {
			t.Errorf("job 2 state = %q, want cancelled", st)
		}
	})

	t.Run("requeue and rerun of second audit keeps :2 slot and chain", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		box := be.dualAuditBox("cursor")
		be.auditOn()
		pr := be.openMine()

		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 first-head audits, got %d", len(audits))
		}
		a1, a2 := audits[0], audits[1]
		be.takeAudit(box)
		be.takeAudit(box)

		repl, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, a2.ID, "cli")
		if err != nil {
			t.Fatalf("CancelAndRequeueAudit(a2): %v", err)
		}
		be.s.Wait()
		replRow, err := be.s.auditRow(be.ctx, repl.ID)
		if err != nil {
			t.Fatal(err)
		}
		wantKey2 := "pr-audit:" + itoa64(pr.ID) + ":" + strings.ToLower(pr.HeadSHA) + ":2"
		if replRow.requestKey != wantKey2 {
			t.Fatalf("requeued audit 2 key = %q, want %q", replRow.requestKey, wantKey2)
		}
		if strings.Join(replRow.Models, " ") != "gateway/audit" {
			t.Fatalf("requeued audit 2 models = %v, want [gateway/audit]", replRow.Models)
		}
		jRepl := be.auditJob(repl.ID)
		if jRepl.CLI != GatewayCLI || !slices.Contains(jRepl.GatewayExclude, "*grok*") {
			t.Fatalf("requeued audit 2 job = %s/%s exclude=%v, want gateway/audit excluding *grok*", jRepl.CLI, jRepl.Model, jRepl.GatewayExclude)
		}

		// Plain-cancelling the replacement and calling RerunAudit also keeps :2.
		if _, err := be.s.CancelAudit(be.ctx, be.admin, repl.ID); err != nil {
			t.Fatalf("CancelAudit(repl): %v", err)
		}
		rerun, err := be.s.RerunAudit(be.ctx, be.admin, repl.ID, "cli")
		if err != nil {
			t.Fatalf("RerunAudit(repl): %v", err)
		}
		rerunRow, err := be.s.auditRow(be.ctx, rerun.ID)
		if err != nil {
			t.Fatal(err)
		}
		if rerunRow.requestKey != wantKey2 {
			t.Fatalf("rerun of cancelled audit 2 key = %q, want %q (audit 1 is #%d)", rerunRow.requestKey, wantKey2, a1.ID)
		}
	})
}

// With AllowClaudeSonnet + Gateway + Cursor & Claude runners online, Audit 2
// prefers gateway/audit ahead of claude/sonnet on Claude-authored PRs, and
// prefers claude/sonnet ahead of gateway/audit on human PRs.
func TestFirstHeadDualAuditsAuthorFamilyPreference(t *testing.T) {
	run := func(t *testing.T, agent string) AgentJob {
		t.Helper()
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		allow := true
		if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{AllowClaudeSonnet: &allow}); err != nil {
			t.Fatal(err)
		}
		be.dualAuditBox("cursor", "claude")
		be.auditOn()
		p := bsPR
		p.Author = be.admin.User.Username
		if agent == "" {
			p.Body = "Human change."
		}
		be.pullHook("opened", p)
		be.s.Wait()
		be.drain()
		pr := be.pr(7)
		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 audits, got %d", len(audits))
		}
		return be.auditJob(audits[1].ID)
	}

	// Claude-authored PR: Audit 2 prefers gateway/audit (non-author, non-grok) over claude/sonnet.
	if j := run(t, "claude"); j.CLI != GatewayCLI || !slices.Contains(j.GatewayExclude, "*grok*") || !slices.Contains(j.GatewayExclude, "*claude*") {
		t.Fatalf("Claude-authored PR audit 2 = %s/%s exclude=%v, want gateway/audit excluding grok+claude", j.CLI, j.Model, j.GatewayExclude)
	}
	// Human PR: Audit 2 respects AllowClaudeSonnet and runs claude/sonnet first.
	if j := run(t, ""); j.CLI != "claude" || j.Model != "sonnet" {
		t.Fatalf("human PR audit 2 = %s/%s, want claude/sonnet", j.CLI, j.Model)
	}
}

// Non-gateway fallbacks must never duplicate the paired audit's model family
// under AllowClaudeSonnet or ClaudeSonnetFirst (WP-2037).
func TestFirstHeadDualAuditsNonGatewayFallbackSkipsPeerFamily(t *testing.T) {
	t.Run("AllowClaudeSonnet cursor fallback skips claude already covered by Audit 2", func(t *testing.T) {
		be := newBabysitEnv(t)
		allow := true
		if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{AllowClaudeSonnet: &allow}); err != nil {
			t.Fatal(err)
		}
		box := be.dualAuditBox("cursor", "claude")
		be.auditOn()
		pr := be.openMine()

		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 audits, got %d", len(audits))
		}
		c1 := be.takeAudit(box)
		c2 := be.takeAudit(box)
		claim1 := c1
		if agentJobOf(t, c1).CLI == "claude" {
			claim1 = c2
		}

		// Fail both Cursor slots of Audit 1 while Audit 2 is running claude/sonnet.
		be.failJob(claim1, "cursor rate limit")
		be.failJob(be.takeAudit(box), "cursor rate limit")

		// Audit 1 must NOT enqueue a duplicate claude/sonnet job.
		if w := be.env.poll(be.admin, box, RunnerPoll{}); w.Job != nil {
			t.Fatalf("duplicate non-gateway fallback job queued: %+v", agentJobOf(t, w.Job))
		}
		cur1, err := be.s.auditRow(be.ctx, audits[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(cur1.Attempts, func(x AuditAttempt) bool {
			return x.Model == "claude/sonnet" && x.Outcome == "skipped"
		}) {
			t.Fatalf("expected claude/sonnet slot to be skipped as covered by peer: %+v", cur1.Attempts)
		}
		// Audit #2832.2: earlier busy Cursor attempts must still reach
		// endAuditChain (scheduling a busy retry) rather than failing permanently.
		if cur1.Status != AuditQueued || cur1.RetryAt == nil || cur1.Retries != 1 {
			t.Fatalf("expected busy retry preserved after skipping peer-covered slot: status=%s retries=%d retry_at=%v err=%q", cur1.Status, cur1.Retries, cur1.RetryAt, cur1.Error)
		}
	})

	t.Run("ClaudeSonnetFirst sonnet fallback skips cursor/grok already covered by Audit 2", func(t *testing.T) {
		be := newBabysitEnv(t)
		first := true
		if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{ClaudeSonnetFirst: &first}); err != nil {
			t.Fatal(err)
		}
		box := be.dualAuditBox("cursor", "claude")
		be.auditOn()
		pr := be.openMine()

		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 audits, got %d", len(audits))
		}
		c1 := be.takeAudit(box)
		c2 := be.takeAudit(box)
		claim1 := c1
		if agentJobOf(t, c1).CLI == "cursor" {
			claim1 = c2
		}

		// Fail Audit 1's claude/sonnet while Audit 2 is running cursor/grok-4.7-high.
		be.failJob(claim1, "claude rate limit")

		if w := be.env.poll(be.admin, box, RunnerPoll{}); w.Job != nil {
			t.Fatalf("duplicate cursor/grok fallback job queued: %+v", agentJobOf(t, w.Job))
		}
	})
}

// Requeuing or rerunning Audit 2 under ClaudeSonnetFirst must NOT widen its
// chain back to defaultAuditChain via isDefaultAuditModels (WP-2037).
func TestFirstHeadDualAuditsRequeueSecondKeepsNarrowChainUnderClaudeSonnetFirst(t *testing.T) {
	be := newBabysitEnv(t)
	first := true
	if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{ClaudeSonnetFirst: &first}); err != nil {
		t.Fatal(err)
	}
	box := be.dualAuditBox("cursor", "claude")
	be.auditOn()
	pr := be.openMine()

	audits := be.prAuditRows(pr.ID)
	if len(audits) != 2 {
		t.Fatalf("expected 2 audits, got %d", len(audits))
	}
	a2 := audits[1]
	be.takeAudit(box)
	be.takeAudit(box)

	repl, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, a2.ID, "cli")
	if err != nil {
		t.Fatalf("CancelAndRequeueAudit: %v", err)
	}
	be.s.Wait()
	if strings.Join(repl.Models, " ") != "cursor/grok-4.7-high cursor/grok-4.7-medium" {
		t.Fatalf("requeued :2 models widened to %v, want cursor/grok chain only", repl.Models)
	}
	if j := be.auditJob(repl.ID); j.CLI != "cursor" {
		t.Fatalf("requeued :2 queued %s/%s instead of cursor", j.CLI, j.Model)
	}
}

// An armed PR must NOT auto-merge while one first-head audit is still queued or
// deferred past its original created_at + auditQueueWait after its peer finishes
// running for more than 15 minutes (WP-2037).
func TestFirstHeadDualAuditsHoldPastQueueWaitAfterPeerFinishes(t *testing.T) {
	t.Run("queued second audit holds after peer runs >15m", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		box := be.dualAuditBox("cursor")
		be.auditOn()
		pr := be.openMine()
		be.ci(pr.HeadSHA, CheckSuccess)

		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 audits, got %d", len(audits))
		}
		a1, a2 := audits[0], audits[1]

		// Runner takes ONLY one audit; its peer waits queued for runner capacity.
		c1 := be.takeAudit(box)
		waitingID := a2.ID
		if agentJobOf(t, c1).CLI == GatewayCLI {
			waitingID = a1.ID
		}

		// Arm the PR for auto-merge while Audit 1 runs for 20 minutes (> auditQueueWait).
		res, err := be.s.MergePR(be.ctx, be.admin, pr.ID, MergeInput{WhenReady: true})
		if err != nil || res.Merged || !res.Armed {
			t.Fatalf("arm PR = %+v %v", res, err)
		}
		be.setClock(be.clockNow().Add(auditQueueWait + 5*time.Minute))
		finishedAt := be.clockNow()
		be.finishAudit(c1, "done")

		// PR must NOT have merged before the queued peer audit ran.
		if cur := be.pr(7); cur.State == "merged" {
			t.Fatal("armed PR merged while second first-head audit was still queued")
		}
		goingID, going := be.s.auditGoing(be.ctx, pr.ID)
		if !going || goingID != waitingID {
			t.Fatalf("auditGoing = (%d, %v), want (%d, true)", goingID, going, waitingID)
		}
		dl, err := be.s.auditDeadline(be.ctx, waitingID)
		if err != nil || dl == nil || dl.Sub(finishedAt.Add(auditQueueWait)).Abs() > 2*time.Second {
			t.Fatalf("auditDeadline = %v (%v), want about %v", dl, err, finishedAt.Add(auditQueueWait))
		}
	})

	t.Run("deferred audit >15m old holds when peer finishes clean", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		box := be.dualAuditBox("cursor")
		be.auditOn()
		pr := be.openMine()
		be.ci(pr.HeadSHA, CheckSuccess)

		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 audits, got %d", len(audits))
		}
		a1 := audits[0]

		c1 := be.takeAudit(box)
		c2 := be.takeAudit(box)
		claim1, claim2 := c1, c2
		if agentJobOf(t, c1).CLI == GatewayCLI {
			claim1, claim2 = c2, c1
		}
		res, err := be.s.MergePR(be.ctx, be.admin, pr.ID, MergeInput{WhenReady: true})
		if err != nil || res.Merged || !res.Armed {
			t.Fatalf("arm PR = %+v %v", res, err)
		}

		// Advance clock > 15m (keeping runner online), fail Audit 1's Cursor slots so it defers behind Audit 2.
		be.setClock(be.clockNow().Add(auditQueueWait + 5*time.Minute))
		be.env.poll(be.admin, box, RunnerPoll{})
		be.failJob(claim1, "cursor error")
		be.failJob(be.takeAudit(box), "cursor error")

		// Audit 2 finishes clean -> Audit 1 wakes and MUST hold the armed PR.
		be.finishAudit(claim2, "done")
		if cur := be.pr(7); cur.State == "merged" {
			t.Fatal("armed PR merged before deferred first-head audit ran")
		}
		if goingID, going := be.s.auditGoing(be.ctx, pr.ID); !going || goingID != a1.ID {
			t.Fatalf("auditGoing = (%d, %v), want (%d, true)", goingID, going, a1.ID)
		}
	})
}

// Requeuing an old-head :2 audit after a push (when nothing finished on the old
// head) must plan the full first-head pair for the new head (Audit #2839.6).
func TestFirstHeadDualAuditsRequeueOldHeadSecondAfterPushPlansPrimary(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	be.dualAuditBox("cursor")
	be.auditOn()
	pr := be.openMine()

	audits := be.prAuditRows(pr.ID)
	if len(audits) != 2 {
		t.Fatalf("expected 2 audits, got %d", len(audits))
	}
	a2 := audits[1]

	// Push shaB without supersession (no Contains fn) and requeue old a2 before ready.
	be.pushMine("8888888bbbb")
	repl, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, a2.ID, "cli")
	if err != nil {
		t.Fatalf("CancelAndRequeueAudit: %v", err)
	}
	replRow, err := be.s.auditRow(be.ctx, repl.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantKey := "pr-audit:" + itoa64(pr.ID) + ":8888888bbbb"
	wantSecondKey := wantKey + ":2"
	if replRow.requestKey != wantKey {
		t.Fatalf("new-head requeue key = %q, want primary %q", replRow.requestKey, wantKey)
	}
	if strings.Join(replRow.Models, " ") != "cursor/grok-4.7-high cursor/grok-4.7-medium gateway/audit" {
		t.Fatalf("new-head requeue models = %v, want full default chain", replRow.Models)
	}
	var secondID int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM code_audits WHERE request_key = ?`, wantSecondKey).Scan(&secondID); err != nil || secondID == 0 {
		t.Fatalf("expected paired second audit %q to be created alongside new-head requeue, got id=%d err=%v", wantSecondKey, secondID, err)
	}
}

// Late first-head audits and follow-up audits must never hide each other's
// findings regardless of finish order (WP-2037, Audit #2832.1).
func TestFirstHeadDualAuditsLatePeerFindingsSurviveFollowUp(t *testing.T) {
	t.Run("late Audit 2 high finding survives clean follow-up", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		box := be.dualAuditBox("cursor")
		be.auditOn()
		pr := be.openMine()

		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 audits, got %d", len(audits))
		}
		a2 := audits[1]
		c1 := be.takeAudit(box)
		c2 := be.takeAudit(box)
		claim1, claim2 := c1, c2
		if agentJobOf(t, c1).CLI == GatewayCLI {
			claim1, claim2 = c2, c1
		}

		be.finishAudit(claim1, "done")
		be.setClock(be.clockNow().Add(time.Minute))
		be.pushMine("8888888bbbb")
		be.ready(be.pr(7))
		c3 := be.takeAudit(box)

		be.setClock(be.clockNow().Add(time.Minute))
		be.finishAudit(claim2, "done", [2]string{"high", "Late finding from second first-head audit"})
		be.setClock(be.clockNow().Add(time.Minute))
		be.finishAudit(c3, "done")

		rd, err := be.s.PRReadiness(be.ctx, be.admin, pr.ID)
		if err != nil {
			t.Fatal(err)
		}
		if rd.Ready || !slicesHas(rd.Reasons, "audit #"+itoa64(a2.ID)+" has 1 critical or high") {
			t.Fatalf("late Audit 2 high finding was hidden by clean follow-up: ready=%v reasons=%q", rd.Ready, rd.Reasons)
		}
	})

	t.Run("late clean Audit 2 finishing after follow-up preserves follow-up high finding", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		box := be.dualAuditBox("cursor")
		be.auditOn()
		pr := be.openMine()

		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 audits, got %d", len(audits))
		}
		c1 := be.takeAudit(box)
		c2 := be.takeAudit(box)
		claim1, claim2 := c1, c2
		if agentJobOf(t, c1).CLI == GatewayCLI {
			claim1, claim2 = c2, c1
		}

		// Audit 1 finishes clean; push shaB and create follow-up Audit 3 over shaA.
		be.finishAudit(claim1, "done")
		be.setClock(be.clockNow().Add(time.Minute))
		be.pushMine("8888888bbbb")
		be.ready(be.pr(7))
		afterPush := be.prAuditRows(pr.ID)
		if len(afterPush) != 3 {
			t.Fatalf("expected 3 audits, got %d", len(afterPush))
		}
		a3 := afterPush[2]
		c3 := be.takeAudit(box)

		// Follow-up Audit 3 finishes FIRST with a high finding, then slow Audit 2 finishes clean.
		be.setClock(be.clockNow().Add(time.Minute))
		be.finishAudit(c3, "done", [2]string{"high", "Regression in shaB"})
		be.setClock(be.clockNow().Add(time.Minute))
		be.finishAudit(claim2, "done")

		rd, err := be.s.PRReadiness(be.ctx, be.admin, pr.ID)
		if err != nil {
			t.Fatal(err)
		}
		if rd.Ready || !slicesHas(rd.Reasons, "audit #"+itoa64(a3.ID)+" has 1 critical or high") {
			t.Fatalf("late clean Audit 2 hid follow-up #%d high finding: ready=%v reasons=%q", a3.ID, rd.Ready, rd.Reasons)
		}
		todo, err := be.s.auditTodoErr(be.ctx, pr.ID)
		if err != nil || !slices.ContainsFunc(todo, func(f TodoFinding) bool { return f.Audit == a3.ID }) {
			t.Fatalf("auditTodoErr missing follow-up #%d finding: %+v (%v)", a3.ID, todo, err)
		}
	})
}

// prAuditAtHead may only adopt a paired first-head PR audit when BOTH halves
// are done and at most ONE half has findings; it must skip incomplete pairs and
// pairs where both halves reported findings (WP-2037, Audits #2832.3, #2839.1-3).
func TestFirstHeadDualAuditsPrAuditAtHeadPrefersFindings(t *testing.T) {
	t.Run("prefers finished audit with findings over clean sibling", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		box := be.dualAuditBox("cursor")
		be.auditOn()
		pr := be.openMine()

		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 audits, got %d", len(audits))
		}
		a1 := audits[0]
		c1 := be.takeAudit(box)
		c2 := be.takeAudit(box)
		claim1, claim2 := c1, c2
		if agentJobOf(t, c1).CLI == GatewayCLI {
			claim1, claim2 = c2, c1
		}
		be.finishAudit(claim1, "done", [2]string{"high", "Real defect"})
		be.finishAudit(claim2, "done")

		got, err := be.s.prAuditAtHead(be.ctx, pr, "claude-opus-4-6", reviewFloorBar, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got != a1.ID {
			t.Fatalf("prAuditAtHead = %d, want audit #%d (with findings) rather than clean sibling #%d", got, a1.ID, audits[1].ID)
		}
	})

	t.Run("skips paired audits while a sibling is still running", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		box := be.dualAuditBox("cursor")
		be.auditOn()
		pr := be.openMine()

		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 audits, got %d", len(audits))
		}
		c1 := be.takeAudit(box)
		c2 := be.takeAudit(box)
		claim1 := c1
		if agentJobOf(t, c1).CLI == GatewayCLI {
			claim1 = c2
		}

		// Both running: must not adopt either half.
		if got, err := be.s.prAuditAtHead(be.ctx, pr, "claude-opus-4-6", reviewFloorBar, nil); err != nil || got != 0 {
			t.Fatalf("prAuditAtHead while both running = (%d, %v), want (0, nil)", got, err)
		}

		// First finishes clean while second is still running: must not adopt either half.
		be.finishAudit(claim1, "done")
		if got, err := be.s.prAuditAtHead(be.ctx, pr, "claude-opus-4-6", reviewFloorBar, nil); err != nil || got != 0 {
			t.Fatalf("prAuditAtHead while sibling running = (%d, %v), want (0, nil)", got, err)
		}
	})

	t.Run("skips paired audits when both finished halves have findings", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		box := be.dualAuditBox("cursor")
		be.auditOn()
		pr := be.openMine()

		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 audits, got %d", len(audits))
		}
		c1 := be.takeAudit(box)
		c2 := be.takeAudit(box)
		claim1, claim2 := c1, c2
		if agentJobOf(t, c1).CLI == GatewayCLI {
			claim1, claim2 = c2, c1
		}
		be.finishAudit(claim1, "done", [2]string{"high", "Defect from first audit"})
		be.finishAudit(claim2, "done", [2]string{"medium", "Defect from second audit"})

		gotID, err := be.s.prAuditAtHead(be.ctx, pr, "claude-opus-4-6", reviewFloorBar, nil)
		if err != nil || gotID != 0 {
			t.Fatalf("prAuditAtHead when both halves have findings = (%d, %v), want (0, nil)", gotID, err)
		}
	})
}

// When all runners OR a secondary CLI runner are momentarily offline/restarting
// at PR open, planning first-head audits must still use registered runner
// capability so both first-head audits are queued (Audits #2839.4, #2847.1).
func TestFirstHeadDualAuditsOfflineRunnerAtPROpenStillPlansPair(t *testing.T) {
	t.Run("all runners offline at PR open", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		be.dualAuditBox("cursor")
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = 0`); err != nil {
			t.Fatal(err)
		}
		be.auditOn()
		pr := be.openMine()

		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 first-head audits even while runner is momentarily offline, got %d", len(audits))
		}
		wantPrimary := "pr-audit:" + itoa64(pr.ID) + ":" + strings.ToLower(pr.HeadSHA)
		if audits[0].requestKey != wantPrimary || audits[1].requestKey != wantPrimary+":2" {
			t.Fatalf("keys = [%q, %q], want [%q, %q]", audits[0].requestKey, audits[1].requestKey, wantPrimary, wantPrimary+":2")
		}
	})

	t.Run("primary CLI online and secondary CLI briefly offline at PR open", func(t *testing.T) {
		be := newBabysitEnv(t)
		allow := true
		if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{AllowClaudeSonnet: &allow}); err != nil {
			t.Fatal(err)
		}
		// Register cursor runner (online) and separate claude runner (momentarily offline).
		be.dualAuditBox("cursor")
		claudeBox := be.runner(be.admin, "claudebox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureAudit}
		})
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = 0 WHERE id = ?`, claudeBox.ID); err != nil {
			t.Fatal(err)
		}
		be.auditOn()
		pr := be.openMine()

		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 first-head audits when secondary CLI runner is briefly offline, got %d", len(audits))
		}
		if strings.Join(audits[1].Models, " ") != "claude/sonnet" {
			t.Fatalf("Audit 2 models = %v, want [claude/sonnet]", audits[1].Models)
		}
	})
}

// Falling back onto a concrete-family slot not excluded by the paired audit's
// untargeted gateway/audit (with unknown served_by) must defer until the peer
// records served_by, then skip the slot if it matches the peer's family (Audit #2839.5).
func TestFirstHeadDualAuditsConcreteFallbackDefersWhilePeerGatewayUnknown(t *testing.T) {
	be := newBabysitEnv(t)
	gw := taskGateway(t, be.s)
	models := []string{"cursor/grok-4.7-high", "codex/gpt-5.3-codex", "gateway/audit"}
	if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{Models: &models}); err != nil {
		t.Fatal(err)
	}
	// At PR open only cursor + gateway are online, so Audit 1 has
	// [cursor/grok-4.7-high, codex/gpt-5.3-codex, gateway/audit] and Audit 2
	// starts on [gateway/audit] excluding only *claude* and *grok* (not *gpt*).
	box := be.dualAuditBox("cursor")
	be.auditOn()
	pr := be.openMine()

	audits := be.prAuditRows(pr.ID)
	if len(audits) != 2 {
		t.Fatalf("expected 2 audits, got %d", len(audits))
	}
	a1, a2 := audits[0], audits[1]
	c1 := be.takeAudit(box)
	c2 := be.takeAudit(box)
	claim1, claim2 := c1, c2
	if agentJobOf(t, c1).CLI == GatewayCLI {
		claim1, claim2 = c2, c1
	}
	if agentJobOf(t, claim1).CLI != "cursor" || agentJobOf(t, claim2).CLI != GatewayCLI {
		t.Fatalf("initial jobs = (%s, %s), want (cursor, gateway)", agentJobOf(t, claim1).CLI, agentJobOf(t, claim2).CLI)
	}

	// Bring a separate codex runner online before Audit 1 fails cursor/grok-4.7-high.
	codexBox := be.runner(be.admin, "codexbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "codex"}}
		r.Features = []string{FeatureConfine, FeatureAudit}
	})

	// Fail Audit 1's cursor/grok-4.7-high while Audit 2's gateway/audit has no
	// served_by yet and did not exclude *gpt*. Audit 1 reaches slot 1
	// (codex/gpt-5.3-codex) and MUST defer instead of launching codex alongside
	// an unknown-family gateway peer.
	be.failJob(claim1, "cursor rate limit")
	if w := be.env.poll(be.admin, codexBox, RunnerPoll{}); w.Job != nil {
		t.Fatalf("Audit 1 launched concrete fallback %+v while peer gateway served_by was unknown", agentJobOf(t, w.Job))
	}
	cur1, err := be.s.auditRow(be.ctx, a1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur1.Status != AuditQueued || cur1.JobID != nil || cur1.Slot != 1 {
		t.Fatalf("Audit 1 state = (status=%s job=%v slot=%d), want deferred at slot 1", cur1.Status, cur1.JobID, cur1.Slot)
	}

	// Now Audit 2's gateway task reports served_by = openai/gpt-5.4. Audit 1 must
	// wake, skip codex/gpt-5.3-codex (same family), and enqueue gateway/audit
	// excluding *gpt*.
	archive := bytes.NewReader([]byte("tar-archive-bytes"))
	v, err := be.s.StartGatewayTask(be.ctx, be.admin, claim2.ID, "Audit the PR.", archive, int64(archive.Len()))
	if err != nil {
		t.Fatalf("StartGatewayTask: %v", err)
	}
	gw.mu.Lock()
	gw.tasks[v.ID].Status = "running"
	gw.tasks[v.ID].ServedBy = "openai/gpt-5.4"
	gw.mu.Unlock()
	if _, err := be.s.GatewayTask(be.ctx, be.admin, claim2.ID); err != nil {
		t.Fatalf("GatewayTask: %v", err)
	}
	be.s.Wait()

	w := be.env.poll(be.admin, box, RunnerPoll{})
	if w.Job == nil {
		t.Fatalf("Audit 1 did not wake after Audit 2 (#%d) recorded served_by", a2.ID)
	}
	j := agentJobOf(t, w.Job)
	if j.CLI != GatewayCLI || !slices.Contains(j.GatewayExclude, "*gpt*") {
		t.Fatalf("Audit 1 woke with job CLI=%s Model=%s Exclude=%v, want gateway/audit excluding *gpt*", j.CLI, j.Model, j.GatewayExclude)
	}
}

type oneGetPRForge struct {
	*shipForge
	calls atomic.Int32
}

func (g *oneGetPRForge) GetPR(ctx context.Context, f *Forge, repo string, number int) (*ForgePR, error) {
	if g.calls.Add(1) > 1 {
		return nil, errors.New("transient 502 on second GetPR")
	}
	return g.shipForge.GetPR(ctx, f, repo, number)
}

// Creating both first-head audits makes only ONE forge GetPR call so a
// transient error on a second call can never silently drop Audit 2 (Audit #2832.4).
func TestFirstHeadDualAuditsSingleForgeGetPR(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	be.dualAuditBox("cursor")
	pr := be.openMine() // setting off -> no GetPR yet
	be.auditOn()

	wrapped := &oneGetPRForge{shipForge: be.sg}
	be.s.Forges = wrapped

	be.ready(pr)
	if got := be.prAuditRows(pr.ID); len(got) != 2 {
		t.Fatalf("expected 2 first-head audits from a single GetPR, got %d (GetPR calls=%d)", len(got), wrapped.calls.Load())
	}
	if n := wrapped.calls.Load(); n != 1 {
		t.Fatalf("expected exactly 1 GetPR call for dual first-head creation, got %d", n)
	}
}

// Requeuing one half of a paired first-head audit after a clean base-merge
// carry must preserve the pair's original head key so the other half's findings
// continue to hold merge and prAuditAtHead does not adopt the clean replacement
// alone (Audit #2851.1).
func TestFirstHeadDualAuditsRequeueAfterCleanBaseMergePreservesPairAndHold(t *testing.T) {
	const (
		shaA     = "7777777aaaa"
		shaMain  = "1111111main"
		shaMerge = "8888888bbbb"
	)
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	box := be.dualAuditBox("cursor")
	be.auditOn()
	be.sg.parents = map[string][]string{
		shaMerge: {shaA, shaMain},
	}
	be.sg.setContainsFn(dagContains(be.sg.parents))
	be.diffs = map[string]string{
		shaA:     sampleDiff,
		shaMerge: sampleDiff,
	}

	pr := be.openMine()
	audits := be.prAuditRows(pr.ID)
	if len(audits) != 2 {
		t.Fatalf("expected 2 audits, got %d", len(audits))
	}
	a1, a2 := audits[0], audits[1]
	c1 := be.takeAudit(box)
	c2 := be.takeAudit(box)
	claim1 := c1
	if agentJobOf(t, c1).CLI == GatewayCLI {
		claim1 = c2
	}
	// Finish primary with an open high finding; leave :2 running.
	be.finishAudit(claim1, "done", [2]string{"high", "Primary finding on H1"})

	// Clean base merge carries H1 -> H2 (same diff).
	be.setClock(be.clockNow().Add(time.Minute))
	be.pushMine(shaMerge)
	be.s.Wait()

	// Requeue :2 on H2 and finish the replacement clean.
	repl, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, a2.ID, "cli")
	if err != nil {
		t.Fatalf("CancelAndRequeueAudit: %v", err)
	}
	replRow, err := be.s.auditRow(be.ctx, repl.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantKey := "pr-audit:" + itoa64(pr.ID) + ":" + shaA + ":2"
	if replRow.requestKey != wantKey {
		t.Fatalf("requeued :2 key = %q, want original pair key %q", replRow.requestKey, wantKey)
	}
	cRepl := be.takeAudit(box)
	be.setClock(be.clockNow().Add(time.Minute))
	be.finishAudit(cRepl, "done")

	// Primary's open high finding on H1 MUST still hold merge readiness.
	rd, err := be.s.PRReadiness(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !slicesHas(rd.Reasons, "audit #"+itoa64(a1.ID)+" has 1 critical or high") {
		t.Fatalf("primary H1 high finding lost after clean base-merge requeue of :2: ready=%v reasons=%q", rd.Ready, rd.Reasons)
	}
	// And prAuditAtHead on H2 must NOT adopt the clean :2 replacement while its
	// paired primary on H1 still has findings.
	if gotID, err := be.s.prAuditAtHead(be.ctx, be.pr(7), "claude-opus-4-6", reviewFloorBar, nil); err != nil || gotID != 0 {
		t.Fatalf("prAuditAtHead on H2 = (%d, %v), want (0, nil) because paired H1 primary has findings", gotID, err)
	}
}

// A fast-forward push while one first-head audit is already done and the other
// is still running must NOT cancel the unfinished second full audit as
// superseded, because the new head only receives a narrow follow-up diff audit
// over the first head (Audit #2851.2).
func TestFirstHeadDualAuditsPushWhileOneHalfDoneKeepsOtherHalfRunning(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	box := be.dualAuditBox("cursor")
	be.auditOn()
	be.sg.parents = map[string][]string{
		shaB: {shaA},
	}
	be.sg.setContainsFn(dagContains(be.sg.parents))
	be.diffs = map[string]string{
		shaA: sampleDiff,
		shaB: diffPlus("ci_fix.go"),
	}

	pr := be.openMine()
	audits := be.prAuditRows(pr.ID)
	if len(audits) != 2 {
		t.Fatalf("expected 2 audits, got %d", len(audits))
	}
	a2 := audits[1]
	c1 := be.takeAudit(box)
	c2 := be.takeAudit(box)
	claim1 := c1
	if agentJobOf(t, c1).CLI == GatewayCLI {
		claim1 = c2
	}

	// Audit 1 finishes clean; Audit 2 is still running when a strict descendant push lands.
	be.finishAudit(claim1, "done")
	be.pushMine(shaB)
	be.ready(be.pr(7))

	got2, err := be.s.auditRow(be.ctx, a2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got2.Status != AuditRunning {
		t.Fatalf("Audit 2 status = %s after descendant push with Audit 1 done, want running (not cancelled)", got2.Status)
	}
	after := be.prAuditRows(pr.ID)
	if len(after) != 3 {
		t.Fatalf("expected 3 audits (2 first-head + 1 follow-up), got %d", len(after))
	}
	if after[2].overRef != shaA {
		t.Fatalf("follow-up audit overRef = %q, want %q", after[2].overRef, shaA)
	}
}

// When Audit 1 starts on a concrete family (e.g. Cursor Grok with no gateway)
// and baseChain contains no other family, an enabled multi-model council must
// still supply the second distinct family for Audit 2 (Audit #2851.4).
func TestFirstHeadDualAuditsConcretePrimaryConsultsCouncilForSecondFamily(t *testing.T) {
	be := newBabysitEnv(t)
	// No gateway configured, AllowClaudeSonnet stays off, runner has cursor + claude.
	be.dualAuditBox("cursor", "claude")
	be.auditOn()
	on := true
	fams := []string{"grok", "claude"}
	if _, err := be.s.SavePipeline(be.ctx, be.admin, be.p.Key, "", pipeline.SaveOverrideInput{
		Overrides: pipeline.ConfigOverride{
			MultiModel: &pipeline.MultiModelOverride{
				Enabled:  &on,
				Families: &fams,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	pr := be.openMine()
	audits := be.prAuditRows(pr.ID)
	if len(audits) != 2 {
		t.Fatalf("expected 2 first-head audits using council second family, got %d", len(audits))
	}
	if audits[0].Models[0] != "cursor/grok-4.7-high" {
		t.Fatalf("Audit 1 first model = %q, want cursor/grok-4.7-high", audits[0].Models[0])
	}
	if len(audits[1].Models) != 1 || audits[1].Models[0] != "claude/sonnet" {
		t.Fatalf("Audit 2 models = %v, want [claude/sonnet]", audits[1].Models)
	}
}

// Rerunning one ended half of a first-head pair (failed, limited, or done)
// must keep the rerun linked to the pair's canonical key so the other half's
// unresolved findings keep holding merge (Audit #2850.1).
func TestFirstHeadDualAuditsRerunSecondHalfPreservesFirstHalfHold(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	box := be.dualAuditBox("cursor")
	be.auditOn()
	pr := be.openMine()

	audits := be.prAuditRows(pr.ID)
	if len(audits) != 2 {
		t.Fatalf("expected 2 audits, got %d", len(audits))
	}
	a1, a2 := audits[0], audits[1]
	c1 := be.takeAudit(box)
	c2 := be.takeAudit(box)
	claim1, claim2 := c1, c2
	if agentJobOf(t, c1).CLI == GatewayCLI {
		claim1, claim2 = c2, c1
	}

	// Audit 1 ends done with a high finding; Audit 2 ends done clean.
	be.finishAudit(claim1, "done", [2]string{"high", "Unfixed high in Audit 1"})
	be.setClock(be.clockNow().Add(time.Minute))
	be.finishAudit(claim2, "done")

	// Rerun Audit 2 and finish the rerun clean.
	rerun, err := be.s.RerunAudit(be.ctx, be.admin, a2.ID, "cli")
	if err != nil {
		t.Fatalf("RerunAudit(audit2): %v", err)
	}
	rerunRow, err := be.s.auditRow(be.ctx, rerun.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantKey := "pr-audit:" + itoa64(pr.ID) + ":" + strings.ToLower(pr.HeadSHA) + ":2"
	if rerunRow.requestKey != wantKey {
		t.Fatalf("rerun of Audit 2 key = %q, want %q", rerunRow.requestKey, wantKey)
	}
	c3 := be.takeAudit(box)
	be.setClock(be.clockNow().Add(time.Minute))
	be.finishAudit(c3, "done")

	// Audit 1's unresolved high finding MUST still hold merge and appear in auditTodoErr.
	rd, err := be.s.PRReadiness(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !slicesHas(rd.Reasons, "audit #"+itoa64(a1.ID)+" has 1 critical or high") {
		t.Fatalf("Audit 1 high finding disappeared after rerunning Audit 2: ready=%v reasons=%q", rd.Ready, rd.Reasons)
	}
	todo, err := be.s.auditTodoErr(be.ctx, pr.ID)
	if err != nil || !slices.ContainsFunc(todo, func(f TodoFinding) bool { return f.Audit == a1.ID }) {
		t.Fatalf("auditTodoErr missing Audit 1 finding after rerunning Audit 2: %+v (%v)", todo, err)
	}
}

// A non-targeted paired :2 gateway audit carved out of the default chain must
// get WP-2101 local claude/sonnet fallback and GatewayQueueMax on non-Claude
// PRs (Audit #2850.3), while a council-targeted family audit must NOT fall
// back to unpinned claude/sonnet (Audit #2838.5).
func TestFirstHeadDualAuditsLocalFallbackSecondGatewayAndNotCouncilTargeted(t *testing.T) {
	t.Run("paired :2 gateway audit falls back to local claude/sonnet on non-Claude PR", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		box := be.dualAuditBox("cursor", "claude")
		be.auditOn()
		p := bsPR
		p.Author = be.admin.User.Username
		p.Body = "Human change."
		be.pullHook("opened", p)
		be.s.Wait()
		be.drain()

		pr := be.pr(7)
		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 audits, got %d", len(audits))
		}
		a2 := audits[1]
		c1 := be.takeAudit(box)
		c2 := be.takeAudit(box)
		claim2 := c2
		if agentJobOf(t, c1).CLI == GatewayCLI {
			claim2 = c1
		}
		if j := agentJobOf(t, claim2); j.GatewayQueueMax == 0 {
			t.Fatalf("paired :2 gateway job missing GatewayQueueMax: %+v", j)
		}

		// Fail Audit 2's gateway job with a gateway_error -> must append claude/sonnet.
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, claim2.ID, RunnerFinish{State: "failed", Result: []byte(`{"gateway_error":"server"}`), Error: "upstream 502"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.Wait()
		fallbackJob := be.takeAudit(box)
		fj := agentJobOf(t, fallbackJob)
		if fj.CLI != "claude" || fj.Model != "sonnet" {
			t.Fatalf("paired :2 fallback job = %s/%s, want claude/sonnet (audit #%d)", fj.CLI, fj.Model, a2.ID)
		}
	})

	t.Run("council-targeted primary does not fall back to unpinned claude/sonnet", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		box := be.dualAuditBox("claude")
		be.auditOn()
		on := true
		fams := []string{"gemini", "deepseek"}
		if _, err := be.s.SavePipeline(be.ctx, be.admin, be.p.Key, "", pipeline.SaveOverrideInput{
			Overrides: pipeline.ConfigOverride{
				MultiModel: &pipeline.MultiModelOverride{
					Enabled:  &on,
					Families: &fams,
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		p := bsPR
		p.Author = be.admin.User.Username
		p.Body = "Human change."
		be.pullHook("opened", p)
		be.s.Wait()
		be.drain()

		pr := be.pr(7)
		audits := be.prAuditRows(pr.ID)
		if len(audits) != 2 {
			t.Fatalf("expected 2 council audits, got %d", len(audits))
		}
		if audits[0].targetFamily == "" {
			t.Fatalf("expected council-targeted primary, got targetFamily=%q", audits[0].targetFamily)
		}
		c1 := be.takeAudit(box)
		c2 := be.takeAudit(box)
		// WP-2362: every gateway audit enforces GatewayQueueMax regardless of
		// local fallback eligibility; council-targeted audits still must not
		// fall back to unpinned claude/sonnet on failure (verified below).
		if agentJobOf(t, c1).GatewayQueueMax != int64(GatewayQueueMax/time.Second) || agentJobOf(t, c2).GatewayQueueMax != int64(GatewayQueueMax/time.Second) {
			t.Fatalf("council-targeted gateway audits missing bounded GatewayQueueMax: c1=%+v c2=%+v", agentJobOf(t, c1), agentJobOf(t, c2))
		}
		// Failing with gateway_error must NOT append unpinned claude/sonnet.
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, c1.ID, RunnerFinish{State: "failed", Result: []byte(`{"gateway_error":"server"}`), Error: "upstream 502"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.Wait()
		if w := be.env.poll(be.admin, box, RunnerPoll{}); w.Job != nil {
			t.Fatalf("council-targeted audit unexpectedly fell back to %+v", agentJobOf(t, w.Job))
		}
	})
}

// For unpaired audits at the same head, prAuditAtHead must preserve recency-first
// selection so a newer clean audit is not shadowed by an older audit with findings
// (Audit #2850.5).
func TestFirstHeadDualAuditsPrAuditAtHeadUnpairedPrefersNewest(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.dualAuditBox("cursor")
	be.auditOn()
	pr := be.openMine()

	// Single unpaired PR audit finishes with a high finding.
	audits := be.prAuditRows(pr.ID)
	if len(audits) != 1 {
		t.Fatalf("expected 1 unpaired audit, got %d", len(audits))
	}
	be.finishAudit(be.takeAudit(box), "done", [2]string{"high", "Old finding"})

	// Manual rerun at the same head finishes clean -> prAuditAtHead must return the newer audit.
	rerun, err := be.s.RerunAudit(be.ctx, be.admin, audits[0].ID, "cli")
	if err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.finishAudit(be.takeAudit(box), "done")

	got, err := be.s.prAuditAtHead(be.ctx, pr, "claude-opus-4-6", reviewFloorBar, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != rerun.ID {
		t.Fatalf("prAuditAtHead = %d, want newer clean audit #%d over older #%d", got, rerun.ID, audits[0].ID)
	}
}

// If a peer's gateway task reports a served_by model outside gatewayFamilies
// (e.g. qwen/qwen3-max), the deferred peer must wake immediately and exclude
// that vendor's glob rather than stalling until completion (Audit #2850.6).
func TestFirstHeadDualAuditsUnknownGatewayFamilyWakesAndExcludes(t *testing.T) {
	be := newBabysitEnv(t)
	gw := taskGateway(t, be.s)
	box := be.dualAuditBox("cursor")
	be.auditOn()
	pr := be.openMine()

	audits := be.prAuditRows(pr.ID)
	if len(audits) != 2 {
		t.Fatalf("expected 2 audits, got %d", len(audits))
	}
	c1 := be.takeAudit(box)
	c2 := be.takeAudit(box)
	claim1, claim2 := c1, c2
	if agentJobOf(t, c1).CLI == GatewayCLI {
		claim1, claim2 = c2, c1
	}

	// Exhaust Audit 1's Cursor slots so it defers at slot 2 (gateway/audit).
	be.failJob(claim1, "cursor rate limit")
	be.failJob(be.takeAudit(box), "cursor rate limit")

	// Peer's gateway task reports served_by = "qwen/qwen3-max" (not in gatewayFamilies).
	archive := bytes.NewReader([]byte("tar-archive-bytes"))
	v, err := be.s.StartGatewayTask(be.ctx, be.admin, claim2.ID, "Audit the PR.", archive, int64(archive.Len()))
	if err != nil {
		t.Fatalf("StartGatewayTask: %v", err)
	}
	gw.mu.Lock()
	gw.tasks[v.ID].Status = "running"
	gw.tasks[v.ID].ServedBy = "qwen/qwen3-max"
	gw.mu.Unlock()
	if _, err := be.s.GatewayTask(be.ctx, be.admin, claim2.ID); err != nil {
		t.Fatalf("GatewayTask: %v", err)
	}
	be.s.Wait()

	woke := be.takeAudit(box)
	in := agentJobOf(t, woke)
	if in.CLI != GatewayCLI || !slices.Contains(in.GatewayExclude, "*qwen*") {
		t.Fatalf("woken audit job = CLI=%s Exclude=%v, want gateway/audit excluding *qwen*", in.CLI, in.GatewayExclude)
	}
}

// Rerunning a superseded :2 audit after resetting back to its head when its
// primary was also superseded must restore the full first-head pair rather
// than creating a solitary primary (Audit #2838.6).
func TestFirstHeadDualAuditsRerunSupersededSecondPlansPair(t *testing.T) {
	const (
		shaA = "7777777aaaa"
		shaB = "8888888bbbb"
	)
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	be.dualAuditBox("cursor")
	be.auditOn()
	be.sg.parents = map[string][]string{
		shaB: {shaA},
	}
	be.sg.setContainsFn(dagContains(be.sg.parents))
	be.diffs = map[string]string{
		shaA: sampleDiff,
		shaB: diffPlus("extra.go"),
	}

	pr := be.openMine()
	audits := be.prAuditRows(pr.ID)
	if len(audits) != 2 {
		t.Fatalf("expected 2 initial audits, got %d", len(audits))
	}
	a2 := audits[1]

	// Fast-forward push to shaB supersedes both shaA audits; then reset head back to shaA.
	be.pushMine(shaB)
	be.s.Wait()
	be.pushMine(shaA)
	be.s.Wait()

	// Rerun superseded a2 on shaA -> must create BOTH pr-audit:<pr>:shaA and :2.
	repl, err := be.s.RerunAudit(be.ctx, be.admin, a2.ID, "cli")
	if err != nil {
		t.Fatalf("RerunAudit(superseded a2): %v", err)
	}
	want1 := "pr-audit:" + itoa64(pr.ID) + ":" + shaA
	want2 := want1 + ":2"
	r1, err := be.s.auditRow(be.ctx, repl.ID)
	if err != nil || r1.requestKey != want1 {
		t.Fatalf("replacement key = %q (%v), want %q", r1.requestKey, err, want1)
	}
	var id2 int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM code_audits WHERE request_key = ?`, want2).Scan(&id2); err != nil || id2 == 0 {
		t.Fatalf("expected paired :2 key %q to be created alongside rerun, got id=%d err=%v", want2, id2, err)
	}
}

// When a primary row already exists for pr.HeadSHA without its paired :2 row
// and requestHeadAudit reaches the existing1 path, it must backfill :2 (c8197).
func TestFirstHeadDualAuditsBackfillsMissingSecondWhenPrimaryExists(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	be.dualAuditBox("cursor")
	be.auditOn()
	pr := be.openMine()

	audits := be.prAuditRows(pr.ID)
	if len(audits) != 2 {
		t.Fatalf("expected 2 initial audits, got %d", len(audits))
	}
	// Simulate a half-built first head reaching requestHeadAudit's existing1
	// branch: primary still owns pr-audit:<pr>:<sha> (cancelled/superseded so
	// headAudited allows retry) while :2 is missing.
	if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM code_audits WHERE id = ?`, audits[1].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE code_audits SET status = ?, error = ? WHERE id = ?`, AuditCancelled, supersededAuditPrefix+"simulated race", audits[0].ID); err != nil {
		t.Fatal(err)
	}
	ok, err := be.s.requestHeadAudit(be.ctx, be.pr(7))
	if err != nil || !ok {
		t.Fatalf("requestHeadAudit = (%v, %v), want (true, nil)", ok, err)
	}
	want2 := "pr-audit:" + itoa64(pr.ID) + ":" + strings.ToLower(pr.HeadSHA) + ":2"
	var id2 int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM code_audits WHERE request_key = ?`, want2).Scan(&id2); err != nil || id2 == 0 {
		t.Fatalf("expected :2 audit %q to be backfilled on existing1 path, got id=%d err=%v", want2, id2, err)
	}
}

// Direct unit tests for PR audit pair key helpers including malformed inputs
// and suffixed keys (:requeued:, :superseded:, :rerun:) (Audits #2850.8, #2838.12).
func TestPRAuditKeyHelpers(t *testing.T) {
	if id, sha, sec, ok := parsePRAuditKey("pr-audit:42:abc123"); !ok || id != 42 || sha != "abc123" || sec {
		t.Fatalf("parse primary = (%d, %q, %v, %v)", id, sha, sec, ok)
	}
	if id, sha, sec, ok := parsePRAuditKey("pr-audit:42:abc123:2"); !ok || id != 42 || sha != "abc123" || !sec {
		t.Fatalf("parse second = (%d, %q, %v, %v)", id, sha, sec, ok)
	}
	for _, bad := range []string{"", "pr-audit:", "pr-audit:0:abc", "pr-audit::abc", "pr-audit:42:", "pr-audit:42:abc:3", "pr-audit:42:abc:2:extra", "review-round:1"} {
		if _, _, _, ok := parsePRAuditKey(bad); ok {
			t.Errorf("parsePRAuditKey(%q) = ok, want false", bad)
		}
		if got := prAuditPeerKey(bad); got != "" {
			t.Errorf("prAuditPeerKey(%q) = %q, want empty", bad, got)
		}
		if isPRAuditSecondKey(bad) {
			t.Errorf("isPRAuditSecondKey(%q) = true, want false", bad)
		}
	}
	if got := prAuditPeerKey("pr-audit:42:abc123"); got != "pr-audit:42:abc123:2" {
		t.Errorf("peer of primary = %q", got)
	}
	if got := prAuditPeerKey("pr-audit:42:abc123:2"); got != "pr-audit:42:abc123" {
		t.Errorf("peer of second = %q", got)
	}
	for _, tc := range [][2]string{
		{"pr-audit:42:abc123:requeued:9", "pr-audit:42:abc123:2"},
		{"pr-audit:42:abc123:2:requeued:10", "pr-audit:42:abc123"},
		{"pr-audit:42:abc123:superseded:11", "pr-audit:42:abc123:2"},
		{"pr-audit:42:abc123:2:superseded:12", "pr-audit:42:abc123"},
		{"pr-audit:42:abc123:2:rerun:13", "pr-audit:42:abc123"},
		{"pr-audit:42:abc123:verify-retry:14", "pr-audit:42:abc123:2"},
		{"pr-audit:42:abc123:2:verify-retry:15", "pr-audit:42:abc123"},
	} {
		if got := prAuditPeerKeyForWake(tc[0]); got != tc[1] {
			t.Errorf("prAuditPeerKeyForWake(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
}
