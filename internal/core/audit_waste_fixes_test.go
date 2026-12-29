package core

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

// TestHandedOverBranchAuditRecognizedByHeadAuditedAndAuditedBefore verifies
// WP-2570 / WP-ADR178 fix #1: handed-over pre-PR branch audits (target='branch',
// purpose=”, pr_id set) are recognized by headAudited and auditedBefore via
// coalesce(nullif(to_sha, ”), ref) and, while in-flight with empty to_sha, via
// their round's before_pr.head_sha (or matching branch name).
func TestHandedOverBranchAuditRecognizedByHeadAuditedAndAuditedBefore(t *testing.T) {
	t.Run("finished handed-over branch audit satisfies headAudited on same head and feeds auditedBefore on later head", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.auditBox()
		// Keep AuditPRs off while opening so we seed the handed-over branch audit first.
		pr := be.openMine() // HeadSHA = 7777777aaaa, HeadRef = feat, BaseRef = main
		be.auditOn()

		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number,
				status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'branch', 'feat', 'main', '7777777aaaa', ?, 7, 'done', 'cursor/grok-4.7-medium', ?, 'review-round:101', ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now, now); err != nil {
			t.Fatal(err)
		}

		if read, err := be.s.headAudited(be.ctx, be.pr(7)); err != nil || !read {
			t.Fatalf("headAudited with finished handed-over branch audit = (%v, %v), want (true, nil)", read, err)
		}
		if owner, err := be.s.auditOwed(be.ctx, be.pr(7)); err != nil || owner != 0 {
			t.Fatalf("auditOwed with finished handed-over branch audit = (%d, %v), want (0, nil)", owner, err)
		}
		be.s.requestPRAudit(be.ctx, pr.ID)
		be.s.Wait()
		if got := be.audits(); len(got) != 1 {
			t.Fatalf("requestPRAudit created a duplicate audit: %v", got)
		}

		// Push a new head: auditedBefore must resolve to_sha = 7777777aaaa so
		// the next PR audit runs as a single follow-up instead of a full+paired audit.
		be.pushMine("8888888bbbb")
		pr2 := be.pr(7)
		if read, err := be.s.headAudited(be.ctx, pr2); err != nil || read {
			t.Fatalf("headAudited after push = (%v, %v), want (false, nil)", read, err)
		}
		over, err := be.s.auditedBefore(be.ctx, pr2)
		if err != nil || over != "7777777aaaa" {
			t.Fatalf("auditedBefore after handed-over branch audit = (%q, %v), want (7777777aaaa, nil)", over, err)
		}
		taskGateway(t, be.s)
		be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		waiting, err := be.s.requestHeadAudit(be.ctx, pr2)
		if err != nil || !waiting {
			t.Fatalf("requestHeadAudit on follow-up head = (%v, %v), want (true, nil)", waiting, err)
		}
		// Only 1 new audit (total 2), and it carries over_ref = 7777777aaaa (no paired :2 full audit).
		if got := be.audits(); len(got) != 2 {
			t.Fatalf("expected single follow-up audit (total 2), got %v", got)
		}
		if overRef, _ := be.auditMarks(be.auditID()); overRef != "7777777aaaa" {
			t.Fatalf("follow-up over_ref = %q, want 7777777aaaa", overRef)
		}
	})

	t.Run("in-flight handed-over branch audit with empty to_sha prevents duplicate concurrent audit", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.auditBox()
		pr := be.openMine() // HeadSHA = 7777777aaaa, HeadRef = feat, BaseRef = main
		be.auditOn()

		now := be.clockNow().UnixMilli()
		bp := fmt.Sprintf(`{"repo":"me/app","branch":%q,"base":"main","head_sha":"7777777aaaa"}`, pr.HeadRef)
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO work_log(kind, state, before_pr, created_at, updated_at) VALUES ('review', 'pending', ?, ?, ?)`, bp, now, now)
		if err != nil {
			t.Fatal(err)
		}
		roundID, _ := res.LastInsertId()

		// Running handed-over branch audit with empty to_sha and ref=pr.HeadRef (#5044/#5069 race).
		ares, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number,
				status, model, instructions, request_key, owner_id, purpose, created_at)
			VALUES (?, ?, ?, 'branch', ?, 'main', '', ?, 7, 'running', '', ?, ?, ?, '', ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.HeadRef, pr.ID, DefaultAuditInstructions, fmt.Sprintf("review-round:%d", roundID), be.admin.User.ID, now)
		if err != nil {
			t.Fatal(err)
		}
		auditID, _ := ares.LastInsertId()
		be.exec(fmt.Sprintf(`UPDATE work_log SET audit_id = %d WHERE id = %d`, auditID, roundID))

		if read, err := be.s.headAudited(be.ctx, be.pr(7)); err != nil || !read {
			t.Fatalf("headAudited while handed-over branch audit is running = (%v, %v), want (true, nil)", read, err)
		}
		be.s.requestPRAudit(be.ctx, pr.ID)
		be.s.Wait()
		if got := be.audits(); len(got) != 1 {
			t.Fatalf("concurrent PR audit launched while handed-over branch audit was running: %v", got)
		}

		// Once the PR moves past before_pr.head_sha, the in-flight audit on the old head no longer satisfies headAudited.
		be.pushMine("9999999cccc")
		if read, err := be.s.headAudited(be.ctx, be.pr(7)); err != nil || read {
			t.Fatalf("headAudited after head moved past before_pr.head_sha = (%v, %v), want (false, nil)", read, err)
		}

		// If before_pr has no head_sha, the audit's head is unknown: the branch
		// name may already name a newer head, so it doesn't satisfy headAudited.
		be.exec(fmt.Sprintf(`UPDATE work_log SET before_pr = '{"repo":"me/app","branch":"%s","base":"main"}' WHERE id = %d`, pr.HeadRef, roundID))
		if read, err := be.s.headAudited(be.ctx, be.pr(7)); err != nil || read {
			t.Fatalf("headAudited with in-flight branch audit of unknown head = (%v, %v), want (false, nil)", read, err)
		}

		// Cancelled before it had a to_sha, it still covers the head its round recorded (waived, as any plain cancellation).
		be.exec(fmt.Sprintf(`UPDATE work_log SET before_pr = '%s' WHERE id = %d`, strings.ReplaceAll(bp, "7777777aaaa", "9999999cccc"), roundID))
		be.exec(fmt.Sprintf(`UPDATE code_audits SET status = 'cancelled' WHERE id = %d`, auditID))
		if read, err := be.s.headAudited(be.ctx, be.pr(7)); err != nil || !read {
			t.Fatalf("cancelled handed-over branch audit with recorded head = (%v, %v), want (true, nil)", read, err)
		}

		// If the handed-over branch audit fails, it no longer satisfies headAudited.
		be.exec(fmt.Sprintf(`UPDATE code_audits SET status = 'failed' WHERE id = %d`, auditID))
		if read, err := be.s.headAudited(be.ctx, be.pr(7)); err != nil || read {
			t.Fatalf("failed handed-over branch audit satisfied headAudited: (%v, %v)", read, err)
		}
	})

	t.Run("handed-over mark check audit does not satisfy headAudited or auditedBefore", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.auditBox()
		pr := be.openMine()
		be.auditOn()
		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number,
				status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'branch', 'feat', 'main', '7777777aaaa', ?, 7, 'done', 'claude/sonnet', ?, 'review-round:202:check', ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now, now); err != nil {
			t.Fatal(err)
		}
		if read, err := be.s.headAudited(be.ctx, be.pr(7)); err != nil || read {
			t.Fatalf("carried check audit falsely satisfied headAudited: (%v, %v)", read, err)
		}
		be.pushMine("8888888bbbb")
		if over, err := be.s.auditedBefore(be.ctx, be.pr(7)); err != nil || over != "" {
			t.Fatalf("carried check audit falsely returned from auditedBefore: (%q, %v)", over, err)
		}
	})
}

// TestPRAuditKeepsDraftsAuditedAndDefersOnFailedCI verifies WP-2570 / WP-ADR178
// fix #2: draft PRs remain audited when CI is pending/passing/unknown, routine
// PR audits defer when CI on the current head is failed, unsettled does not
// leak a false "waiting for audit" hold while CI is failed, and the deferred
// audit automatically triggers when CI recovers or a new head is pushed.
func TestPRAuditKeepsDraftsAuditedAndDefersOnFailedCI(t *testing.T) {
	t.Run("draft PR with pending or unknown CI is still audited", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.auditBox()
		be.auditOn()
		draft := bsPR
		draft.Author = be.admin.User.Username
		draft.State = "draft"
		be.pullHook("opened", draft)
		be.s.Wait()
		if got := be.audits(); len(got) != 1 {
			t.Fatalf("draft PR with unknown CI should still be audited, got %v", got)
		}
	})

	t.Run("failed CI defers routine PR audit and re-triggers when CI recovers", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.auditBox()
		pr := be.openMine() // opened with AuditPRs off
		be.ci(pr.HeadSHA, CheckFailed)
		be.s.Wait()
		be.auditOn()

		pr = be.pr(7)
		if pr.CIState != CIFailed {
			t.Fatalf("setup: CIState = %q, want failed", pr.CIState)
		}
		// auditOwed returns 0 (deferred), unsettled does not hold on missing audit.
		if owner, err := be.s.auditOwed(be.ctx, pr); err != nil || owner != 0 {
			t.Fatalf("auditOwed on failed CI = (%d, %v), want (0, nil)", owner, err)
		}
		if why, _ := be.s.unsettled(be.ctx, pr); why == notAudited {
			t.Fatalf("unsettled leaked %q while CI was failed", why)
		}
		// Verifying follow-up audits (requireAuditPRs=false) are NOT deferred by red CI.
		if owner, err := be.s.auditOwedOpt(be.ctx, pr, false); err != nil || owner == 0 {
			t.Fatalf("verifying follow-up auditOwedOpt(false) on failed CI = (%d, %v), want non-zero owner", owner, err)
		}

		// requestPRAudit records deferred state and creates no audit while CI is failed.
		be.s.requestPRAudit(be.ctx, pr.ID)
		be.s.Wait()
		if got := be.audits(); len(got) != 0 {
			t.Fatalf("routine PR audit created despite failed CI: %v", got)
		}
		if def, err := be.s.prAuditDeferred(be.ctx, pr.ID); err != nil || !def {
			t.Fatalf("prAuditDeferred = (%v, %v), want (true, nil)", def, err)
		}

		// When CI recovers (e.g. passes on re-run), deferred audit triggers automatically!
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckSuccess, URL: "https://ci.example.com/run/2"})
		if !be.s.refreshPRChecks(be.ctx, pr.ID) {
			t.Fatal("refreshPRChecks returned false")
		}
		be.s.Wait()
		if got := be.audits(); len(got) != 1 || !strings.Contains(got[0], pr.HeadSHA) {
			t.Fatalf("deferred audit did not trigger after CI recovered: %v", got)
		}
		if def, err := be.s.prAuditDeferred(be.ctx, pr.ID); err != nil || def {
			t.Fatalf("prAuditDeferred after recovery = (%v, %v), want (false, nil)", def, err)
		}
	})

	t.Run("failed CI defers draft PR audit and re-triggers when a new head is pushed", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.auditBox()
		draft := bsPR
		draft.Author = be.admin.User.Username
		draft.State = "draft"
		be.pullHook("opened", draft)
		be.s.Wait()
		pr := be.pr(7)
		be.ci(pr.HeadSHA, CheckFailed)
		be.s.Wait()
		be.auditOn()

		be.s.requestPRAudit(be.ctx, pr.ID)
		be.s.Wait()
		if got := be.audits(); len(got) != 0 {
			t.Fatalf("draft PR audit created despite failed CI: %v", got)
		}
		if def, err := be.s.prAuditDeferred(be.ctx, pr.ID); err != nil || !def {
			t.Fatalf("prAuditDeferred = (%v, %v), want (true, nil)", def, err)
		}

		// Pushing a new head clears the old-head failed-CI deferral and launches the audit!
		next := draft
		next.HeadSHA = "8888888bbbb"
		be.pullHook("synchronize", next)
		be.s.Wait()
		if got := be.audits(); len(got) != 1 || !strings.Contains(got[0], "8888888bbbb") {
			t.Fatalf("deferred audit did not trigger on new head push: %v", got)
		}
		if def, err := be.s.prAuditDeferred(be.ctx, pr.ID); err != nil || def {
			t.Fatalf("prAuditDeferred after push = (%v, %v), want (false, nil)", def, err)
		}
	})
}

// TestAuditSpentPoolExhaustionAndCompetenceBar verifies WP-2570 / WP-ADR178
// fix #3: no high->medium effort cascade in cursorAuditChain, trustedAuditBar
// still recognizes both grok-4.7-high and grok-4.7-medium, and auditSpentTracker
// cools down exhaustion by shared provider pool (cursor, claude, antigravity:3p,
// antigravity:gemini) across advanceAuditNow and planFirstHeadPRAudits.
func TestAuditSpentPoolExhaustionAndCompetenceBar(t *testing.T) {
	if !slices.Equal(cursorAuditChain, []AgentModel{{CLI: "cursor", Model: "grok-4.7-medium"}}) {
		t.Fatalf("cursorAuditChain = %+v, want single cursor/grok-4.7-medium entry", cursorAuditChain)
	}
	for _, m := range []AgentModel{
		{CLI: "cursor", Model: "grok-4.7-high"},
		{CLI: "cursor", Model: "grok-4.7-medium"},
	} {
		if !nonGatewayModelMeetsBar(m, trustedAuditBar) {
			t.Errorf("nonGatewayModelMeetsBar(%+v, trustedAuditBar) = false, want true", m)
		}
	}
	if nonGatewayModelMeetsBar(AgentModel{CLI: "opencode", Model: "random-free"}, trustedAuditBar) {
		t.Error("unrated opencode model should not meet trustedAuditBar")
	}

	var tr auditSpentTracker
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	const owner int64 = 42

	// Cursor pool: noting grok-4.7-high cools down grok-4.7-medium too.
	tr.note(now, owner, "cursor", "grok-4.7-high")
	if !tr.active(now, owner, "cursor", "grok-4.7-medium") {
		t.Fatal("exhausting cursor/grok-4.7-high must cool down cursor/grok-4.7-medium in shared cursor pool")
	}
	if tr.active(now, owner, claudeCLI, "sonnet") || tr.active(now, owner, assessorCLI, assessorModel) {
		t.Fatal("cursor pool exhaustion leaked to unrelated CLI pools")
	}
	tr.clear(owner, "cursor", "grok-4.7-medium")
	if tr.active(now, owner, "cursor", "grok-4.7-high") {
		t.Fatal("clearing cursor/grok-4.7-medium must clear shared cursor pool")
	}

	// Antigravity pool split: 3P and Gemini are independent pools.
	tr.note(now, owner, assessorCLI, "claude-opus-5-5-high")
	if !tr.active(now, owner, assessorCLI, antigravitySonnetAuditModel.Model) {
		t.Fatal("exhausting antigravity 3P model must cool down sibling antigravity 3P model")
	}
	if tr.active(now, owner, assessorCLI, assessorModel) {
		t.Fatal("antigravity:3p exhaustion leaked into antigravity:gemini pool")
	}
	tr.note(now, owner, assessorCLI, "gemini-4-neon-high")
	if !tr.active(now, owner, assessorCLI, "gemini-4-neon-medium") {
		t.Fatal("exhausting antigravity:gemini model must cool down sibling gemini model")
	}

	// Multi-provider opencode stays scoped per cli/model.
	tr.note(now, owner, "opencode", "provider-a/model-1")
	if tr.active(now, owner, "opencode", "provider-b/model-2") {
		t.Fatal("opencode models must not share a single CLI exhaustion pool")
	}

	// End-to-end: exhausting cursor/grok-4.7-high in planFirstHeadPRAudits skips
	// cursor/grok-4.7-medium so Audit 1 starts on the next competent pool instead.
	be := newBabysitEnv(t)
	be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
	})
	taskGateway(t, be.s)
	custom := []string{"cursor/grok-4.7-high", "cursor/grok-4.7-medium", "claude/sonnet", "gateway/audit"}
	if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{Models: &custom}); err != nil {
		t.Fatal(err)
	}
	pr := be.openMine()
	be.s.auditSpent.note(be.s.now(), be.admin.User.ID, "cursor", "grok-4.7-high")
	firstIn := AuditInput{PRID: pr.ID, owner: be.admin.User.ID, head: pr.HeadSHA, requestKey: fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA))}
	_, secondIn := be.s.planFirstHeadPRAudits(be.ctx, pr, be.admin.User.ID, firstIn, pipeline.MultiModelConfig{}, false)
	if secondIn == nil {
		t.Fatal("expected paired second audit when cursor pool is spent and claude+gateway are available")
	}
	for _, m := range secondIn.chain {
		if m.CLI == "cursor" {
			t.Fatalf("second first-head audit chain included spent cursor pool model %+v: %+v", m, secondIn.chain)
		}
	}
}

// TestAuditFootprintRoutesToNonScarceGatewayChain verifies WP-2570 / WP-ADR178
// fix #4: AuditFootprint prefers gateway/free -> gateway/audit at reviewFloorBar
// when a gateway is configured and no explicit models are set, preserves finite
// CLI pools, respects admin custom chains and explicit Models, and falls back
// cleanly to defaultAuditChain when no gateway is configured.
func TestAuditFootprintRoutesToNonScarceGatewayChain(t *testing.T) {
	t.Run("with gateway configured prefers gateway/free then gateway/audit at reviewFloorBar", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		gw := ae.gatewayBox()

		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project:   ae.p.Key,
			purpose:   AuditFootprint,
			prContext: "scope check",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(a.Models, []string{"gateway/free", "gateway/audit"}) {
			t.Fatalf("footprint models = %v, want [gateway/free gateway/audit]", a.Models)
		}
		if a.Weakest != reviewFloorBar {
			t.Fatalf("footprint weakest = %q, want %q", a.Weakest, reviewFloorBar)
		}
		claim := ae.takeOn(gw)
		job := agentJobOf(t, claim)
		if job.CLI != GatewayCLI || job.Model != gatewayFreeModel || job.GatewayWeakest != reviewFloorBar || job.GatewayPaid != "never" {
			t.Fatalf("first footprint job = %s/%s weakest=%q paid=%q, want gateway/free at %q paid=never", job.CLI, job.Model, job.GatewayWeakest, job.GatewayPaid, reviewFloorBar)
		}
		// Cursor box must not have been asked.
		if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
			t.Fatalf("footprint check drained finite cursor runner: %+v", agentJobOf(t, w.Job))
		}
		// If gateway/free fails with no_model_at_bar, it falls through to gateway/audit at reviewFloorBar.
		ae.finish(claim.ID, "failed", map[string]any{"gateway_error": gatewayNoModelAtBar}, "no free model at floor")
		claim2 := ae.takeOn(gw)
		job2 := agentJobOf(t, claim2)
		if job2.CLI != GatewayCLI || job2.Model != gatewayAuditModel || job2.GatewayWeakest != reviewFloorBar || job2.GatewayPaid != "never" {
			t.Fatalf("second footprint job = %s/%s weakest=%q paid=%q, want gateway/audit at %q paid=never", job2.CLI, job2.Model, job2.GatewayWeakest, job2.GatewayPaid, reviewFloorBar)
		}
		// openLLMsAuditRouting also forces paid="never" for routine check/footprint
		// purposes even if Weakest is empty (WP-2870).
		for _, purpose := range []string{AuditCheck, AuditFootprint} {
			if _, paid, _, _, _ := openLLMsAuditRouting(&CodeAudit{Purpose: purpose}); paid != "never" {
				t.Errorf("openLLMsAuditRouting(%q, empty weakest) paid = %q, want never", purpose, paid)
			}
		}
	})

	t.Run("without gateway falls back cleanly to defaultAuditChain", func(t *testing.T) {
		ae := newAgentEnv(t)
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project:   ae.p.Key,
			purpose:   AuditFootprint,
			weakest:   reviewFloorBar,
			prContext: "scope check",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(a.Models, []string{"cursor/grok-4.7-medium"}) {
			t.Fatalf("footprint models without gateway = %v, want [cursor/grok-4.7-medium]", a.Models)
		}
		if a.Weakest != "" {
			t.Fatalf("footprint weakest without gateway = %q, want empty", a.Weakest)
		}
	})

	t.Run("explicit admin custom chain and explicit Models are respected", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		ae.gatewayBox()
		custom := []string{"claude/sonnet"}
		if _, err := ae.s.SetAuditModelSettings(ae.ctx, ae.admin, AuditModelSettingsInput{Models: &custom}); err != nil {
			t.Fatal(err)
		}
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project:   ae.p.Key,
			purpose:   AuditFootprint,
			prContext: "scope check",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(a.Models, custom) {
			t.Fatalf("footprint with admin custom models = %v, want %v", a.Models, custom)
		}
		explicit, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project:   ae.p.Key,
			Target:    "branch",
			Ref:       "wp-1",
			purpose:   AuditFootprint,
			Models:    []string{"cursor/grok-4.7-high"},
			prContext: "scope check",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(explicit.Models, []string{"cursor/grok-4.7-high"}) {
			t.Fatalf("footprint with explicit Models = %v, want [cursor/grok-4.7-high]", explicit.Models)
		}
	})
}

// A CIFailed snapshot that isn't known to be for the current head (empty
// ciSHA, or still the pre-push head) must not defer the new head's audit.
func TestPRCIFailedOnHeadIgnoresStaleSnapshot(t *testing.T) {
	cases := []struct {
		name string
		pr   *PullRequest
		want bool
	}{
		{"nil", nil, false},
		{"failed on same head", &PullRequest{CIState: CIFailed, ciSHA: "aaaaaaa1", HeadSHA: "aaaaaaa1"}, true},
		{"failed on old head after push", &PullRequest{CIState: CIFailed, ciSHA: "aaaaaaa1", HeadSHA: "bbbbbbb2"}, false},
		{"failed with unknown ci sha", &PullRequest{CIState: CIFailed, HeadSHA: "bbbbbbb2"}, false},
		{"passed", &PullRequest{CIState: CIPassed, ciSHA: "aaaaaaa1", HeadSHA: "aaaaaaa1"}, false},
	}
	for _, c := range cases {
		if got := prCIFailedOnHead(c.pr); got != c.want {
			t.Errorf("%s: prCIFailedOnHead = %v, want %v", c.name, got, c.want)
		}
	}
}
