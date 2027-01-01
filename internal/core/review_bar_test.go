package core

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

// The gateway refuses a route, purpose or provider as routing.weakest, and
// a bare model family ("sonnet", "haiku", "opus", "grok") is one of its routes:
// with "sonnet" every high-stakes audit failed with a 400 (WP-1134, WP-3053).
func TestTrustedAuditBarIsNoGatewayRoute(t *testing.T) {
	if !opencode.IsValidWeakestSpec(trustedAuditBar) {
		t.Fatalf("trustedAuditBar %q is not a valid routing.weakest spec", trustedAuditBar)
	}
	models, ok := opencode.ParseWeakest(trustedAuditBar)
	if !ok || len(models) < 2 {
		t.Fatalf("trustedAuditBar %q parsed to (%v, %v), want multi-model list", trustedAuditBar, models, ok)
	}
	if !slices.Contains(models, legacyTrustedAuditBar) {
		t.Fatalf("trustedAuditBar %q (%v) must include legacy bar %q", trustedAuditBar, models, legacyTrustedAuditBar)
	}
	forbidden := []string{"sonnet", "haiku", "opus", "grok", "claude", "anthropic", "gemini", "audit", "review", "free", "code"}
	for _, m := range models {
		if !opencode.IsValidWeakestModel(m) {
			t.Fatalf("trustedAuditBar entry %q isn't a valid gateway model name", m)
		}
		for _, route := range forbidden {
			if strings.EqualFold(strings.TrimSpace(m), route) {
				t.Fatalf("trustedAuditBar entry %q is a gateway route or provider", m)
			}
		}
	}
	wireVal, err := opencode.WeakestJSONValue(trustedAuditBar)
	if err != nil {
		t.Fatalf("WeakestJSONValue(trustedAuditBar) error = %v", err)
	}
	gotArr, ok := wireVal.([]string)
	if !ok || !slices.Equal(gotArr, models) {
		t.Fatalf("WeakestJSONValue(trustedAuditBar) = %#v, want []string %v", wireVal, models)
	}
}

func TestTrustedAuditBarLegacyCompatibility(t *testing.T) {
	variants := []string{
		trustedAuditBar,
		legacyTrustedAuditBar,
		"gemini-helium, claude-sonnet-5-5, grok-4.7-medium",
		"  GEMINI-HELIUM ,  CLAUDE-SONNET-5-5 , grok-4.7-medium ",
		"grok-4.7-medium, grok-4.7-medium, claude-sonnet-5-5, gemini-helium",
	}
	for _, v := range variants {
		if !isTrustedAuditBar(v) {
			t.Errorf("isTrustedAuditBar(%q) = false, want true", v)
		}
		if !sameAuditBar(v, trustedAuditBar) || !sameAuditBar(v, legacyTrustedAuditBar) {
			t.Errorf("sameAuditBar(%q, trusted) = false, want true", v)
		}
		if got := currentAuditBar(v); got != trustedAuditBar {
			t.Errorf("currentAuditBar(%q) = %q, want %q", v, got, trustedAuditBar)
		}
		if got := gatewayBarKey(v, ""); got != gatewayBarKey(trustedAuditBar, "") {
			t.Errorf("gatewayBarKey(%q) = %q, want %q", v, got, gatewayBarKey(trustedAuditBar, ""))
		}
		if ex := auditFamilyExclude(v, "claude-opus-5-5"); len(ex) != 0 {
			t.Errorf("auditFamilyExclude(%q, claude-opus-5-5) = %v, want nil", v, ex)
		}
		if !auditMeetsStakes(StakesHigh, v, "gateway/audit") {
			t.Errorf("auditMeetsStakes(StakesHigh, %q, gateway/audit) = false, want true", v)
		}
		if !auditMeetsStakes(StakesElevated, v, "gateway/audit") {
			t.Errorf("auditMeetsStakes(StakesElevated, %q, gateway/audit) = false, want true", v)
		}
		if !sonnetMeetsBar(v) {
			t.Errorf("sonnetMeetsBar(%q) = false, want true", v)
		}
	}

	for _, nonTrusted := range []string{
		"",
		reviewFloorBar,
		legacyReviewFloorBar,
		elevatedAuditBar,
		"claude-opus-5-5",
		"gemini-4-neon",
		// Partial subsets and single non-legacy members must not match trustedAuditBar (7364.5).
		"grok-4.7-medium, claude-sonnet-5-5",
		"claude-sonnet-5-5, gemini-helium",
		"grok-4.7-medium, gemini-helium",
		"claude-sonnet-5-5",
		"gemini-helium",
	} {
		if isTrustedAuditBar(nonTrusted) {
			t.Errorf("isTrustedAuditBar(%q) = true, want false", nonTrusted)
		}
		if sameAuditBar(nonTrusted, trustedAuditBar) || sameAuditBar(nonTrusted, legacyTrustedAuditBar) {
			t.Errorf("sameAuditBar(%q, trusted) = true, want false", nonTrusted)
		}
		if ex := auditFamilyExclude(nonTrusted, "claude-opus-5-5"); !slices.Contains(ex, "*claude*") {
			t.Errorf("auditFamilyExclude(%q, claude-opus-5-5) = %v, want *claude* exclude", nonTrusted, ex)
		}
	}

	// Individual members of trustedAuditBar (including bare gemini-helium and
	// claude-sonnet-5-5) are satisfied by Sonnet; stronger Tier-3 models are not (7364.12).
	for _, m := range []string{"grok-4.7-medium", "claude-sonnet-5-5", "gemini-helium"} {
		if !sonnetMeetsBar(m) {
			t.Errorf("sonnetMeetsBar(%q) = false, want true", m)
		}
	}
	for _, m := range []string{"claude-opus-5-5", "gemini-4-neon"} {
		if sonnetMeetsBar(m) {
			t.Errorf("sonnetMeetsBar(%q) = true, want false", m)
		}
	}

	// nonGatewayModelMeetsBar enforces Tier-2 discipline and per-lineage minimum
	// versions for both current and legacy trusted bars.
	for _, bar := range []string{trustedAuditBar, legacyTrustedAuditBar} {
		for _, good := range []AgentModel{
			{CLI: "cursor", Model: "grok-4.7-medium"},
			{CLI: "cursor", Model: "grok-4.7-high"},
			{CLI: assessorCLI, Model: "gemini-helium-high"},
			{CLI: assessorCLI, Model: "gemini-4-neon-high"},
			{CLI: "claude", Model: "claude-sonnet-5-5"},
		} {
			if !nonGatewayModelMeetsBar(good, bar) {
				t.Errorf("nonGatewayModelMeetsBar(%+v, %q) = false, want true", good, bar)
			}
		}
		for _, bad := range []AgentModel{
			{CLI: "claude", Model: "claude-haiku-5-5"},
			{CLI: "claude", Model: "claude-sonnet-5-4"},
			{CLI: "cursor", Model: "grok-4.6-medium"},
			{CLI: assessorCLI, Model: "gemini-helium-low"},
			{CLI: "opencode", Model: "openrouter/meta/muse-ember-1.1:free"},
		} {
			if nonGatewayModelMeetsBar(bad, bar) {
				t.Errorf("nonGatewayModelMeetsBar(%+v, %q) = true, want false", bad, bar)
			}
		}
	}

	// Behavioral DB checks: historical legacyTrustedAuditBar rows in review_stakes
	// and code_audits stay compatible with trustedAuditBar rounds.
	a, _ := auditAPEnv(t)
	a.s.LLM = &taskLLM{LLM: a.s.LLM, tasks: map[string]*gatewayTask{}}
	if err := a.s.EnsureLLMGateway(a.ctx, GatewaySetup{BaseURL: "https://openllms.test", APIKey: "k", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}

	iss := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Legacy trusted PR audit reuse", Agent: "claude"})
	a.finish(iss.Key)
	a.grokPR(iss.ID, 902, "sha902")
	var prID, forgeID int64
	if err := a.s.db.R.QueryRow(`SELECT id, forge_id FROM pull_requests WHERE number = 902`).Scan(&prID, &forgeID); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, pr_id, pr_number, repo, target, ref, status, model, models, weakest, owner_id, created_at)
		VALUES (?, ?, ?, 902, 'acme/app', 'pr', 'sha902', 'done', 'claude-sonnet-5-5', '[{"cli":"gateway","model":"audit"}]', ?, ?, 0)`,
		a.p.ID, forgeID, prID, legacyTrustedAuditBar, a.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	legacyAuditID, _ := res.LastInsertId()
	pr := &PullRequest{ID: prID, ForgeID: forgeID, Repo: "acme/app", Number: 902, HeadSHA: "sha902"}

	gotTrusted, err := a.s.prAuditAtHead(a.ctx, pr, "claude-opus-5-5", trustedAuditBar, nil)
	if err != nil || gotTrusted != legacyAuditID {
		t.Fatalf("prAuditAtHead(trustedAuditBar) = (%d, %v), want legacy audit %d", gotTrusted, err, legacyAuditID)
	}
	gotFloor, err := a.s.prAuditAtHead(a.ctx, pr, "claude-opus-5-5", reviewFloorBar, nil)
	if err != nil || gotFloor != legacyAuditID {
		t.Fatalf("prAuditAtHead(reviewFloorBar) = (%d, %v), want legacy audit %d", gotFloor, err, legacyAuditID)
	}

	// Negative prAuditAtHead checks: a trustedAuditBar (or legacyTrustedAuditBar)
	// query must NOT adopt floor-bar or elevated-bar rows at head (7385.4).
	a.grokPR(iss.ID, 904, "sha904")
	var pr904ID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 904`).Scan(&pr904ID); err != nil {
		t.Fatal(err)
	}
	for _, weakBar := range []string{reviewFloorBar, elevatedAuditBar} {
		if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, pr_id, pr_number, repo, target, ref, status, model, models, weakest, owner_id, created_at)
			VALUES (?, ?, ?, 904, 'acme/app', 'pr', 'sha904', 'done', 'gemini-helium', '[{"cli":"gateway","model":"audit"}]', ?, ?, 0)`,
			a.p.ID, forgeID, pr904ID, weakBar, a.admin.User.ID); err != nil {
			t.Fatal(err)
		}
	}
	pr904 := &PullRequest{ID: pr904ID, ForgeID: forgeID, Repo: "acme/app", Number: 904, HeadSHA: "sha904"}
	for _, wantBar := range []string{trustedAuditBar, legacyTrustedAuditBar} {
		if got, err := a.s.prAuditAtHead(a.ctx, pr904, "claude-opus-5-5", wantBar, nil); err != nil || got != 0 {
			t.Fatalf("prAuditAtHead(%q) on floor/elevated PR = (%d, %v), want (0, nil)", wantBar, got, err)
		}
	}

	a.stopWith("Shipped as #902.")
	roundID := a.step().reviewID.Int64
	for _, storedBar := range []string{legacyTrustedAuditBar, trustedAuditBar} {
		if _, err := a.s.db.W.Exec(`INSERT OR REPLACE INTO review_stakes(round_id, rule, tier, why, bar, created_at) VALUES (?, ?, ?, 'high risk', ?, 0)`,
			roundID, StakesRule, StakesHigh, storedBar); err != nil {
			t.Fatal(err)
		}
		st, err := a.s.roundStakes(a.ctx, roundID)
		if err != nil {
			t.Fatalf("roundStakes(%d, %q): %v", roundID, storedBar, err)
		}
		if st.bar != trustedAuditBar {
			t.Fatalf("roundStakes(%q) = %q, want %q", storedBar, st.bar, trustedAuditBar)
		}
	}

	// prepareAudit and preparePairedSecondAudit upgrade legacyTrustedAuditBar and
	// non-canonical trusted spellings to canonical trustedAuditBar on both gateway
	// and non-gateway chains (7364.3, 7364.9).
	for _, rawBar := range []string{legacyTrustedAuditBar, "gemini-helium, claude-sonnet-5-5, grok-4.7-medium"} {
		for _, ch := range [][]AgentModel{
			{{CLI: GatewayCLI, Model: gatewayAuditModel}},
			{{CLI: "claude", Model: "opus"}},
		} {
			prep, _, err := a.s.prepareAudit(a.ctx, a.admin, AuditInput{
				Project: a.p.Key,
				Repo:    "acme/app",
				Target:  "pr",
				PR:      902,
				chain:   ch,
				weakest: rawBar,
			})
			if err != nil {
				t.Fatalf("prepareAudit(%q, %v): %v", rawBar, ch, err)
			}
			if prep.audit.Weakest != trustedAuditBar {
				t.Fatalf("prepareAudit(%q, %v) weakest = %q, want %q", rawBar, ch, prep.audit.Weakest, trustedAuditBar)
			}
			p2 := preparePairedSecondAudit(prep, AuditInput{chain: ch, weakest: rawBar})
			if p2 == nil || p2.audit.Weakest != trustedAuditBar {
				t.Fatalf("preparePairedSecondAudit(%q, %v) weakest = %v, want %q", rawBar, ch, p2, trustedAuditBar)
			}
		}
	}

	// complexAuditJob recognizes both current and legacy trustedAuditBar (7428.2).
	for _, bar := range []string{trustedAuditBar, legacyTrustedAuditBar} {
		if why := a.s.complexAuditJob(a.ctx, &CodeAudit{Weakest: bar}, AgentModel{CLI: "claude", Model: "sonnet"}); why != complexAudit {
			t.Fatalf("complexAuditJob(%q) = %q, want %q", bar, why, complexAudit)
		}
	}

	// Both current and legacy trusted bars reach highStakesFirst (routeAuditChain,
	// cursorYieldPolicyFor) and cursor-pace gate (planFirstHeadPRAudits) under
	// PoolPaceAhead (7364.6, 7428.2).
	now := a.s.now()
	seedCursorQuotaSample(t, a.s, a.admin, now.Add(24*24*time.Hour), 60.0)
	if pace := a.s.CursorQuotaPace(a.ctx, a.admin.User.ID, now); pace.Kind != PoolPaceAhead {
		t.Fatalf("cursor pace = %s, want ahead", pace.Kind)
	}
	baseChain := []AgentModel{{CLI: "cursor", Model: "grok-4.7-medium"}, {CLI: GatewayCLI, Model: gatewayAuditModel}}
	routedFloor := a.s.routeAuditChain(a.ctx, baseChain, auditRoutingContext{
		ownerID:   a.admin.User.ID,
		projectID: a.p.ID,
		repo:      "acme/app",
		target:    "pr",
		ref:       "sha902-fresh",
		prID:      prID + 999,
		weakest:   reviewFloorBar,
	})
	if len(routedFloor) == 0 || routedFloor[0].CLI == "cursor" {
		t.Fatalf("routeAuditChain(reviewFloorBar) under PoolPaceAhead = %v, want cursor demoted", routedFloor)
	}
	sr := &stepRepo{Forge: &Forge{BaseURL: "https://git.example.com"}, Repo: "acme/app"}
	if _, shouldYield := a.s.cursorYieldPolicyFor(a.ctx, &CodeAudit{
		ownerID:   a.admin.User.ID,
		projectID: a.p.ID,
		Repo:      "acme/app",
		Target:    "pr",
		Ref:       "sha902-fresh",
		chain:     baseChain,
		Weakest:   reviewFloorBar,
	}, sr, baseChain[0], now); !shouldYield {
		t.Fatalf("cursorYieldPolicyFor(reviewFloorBar) under PoolPaceAhead did not yield")
	}
	for _, bar := range []string{trustedAuditBar, legacyTrustedAuditBar} {
		routed := a.s.routeAuditChain(a.ctx, baseChain, auditRoutingContext{
			ownerID:   a.admin.User.ID,
			projectID: a.p.ID,
			repo:      "acme/app",
			target:    "pr",
			ref:       "sha902-fresh",
			prID:      prID + 999, // fresh PR with no prior passes
			weakest:   bar,
		})
		if len(routed) == 0 || routed[0].CLI != "cursor" {
			t.Fatalf("routeAuditChain(%q) under PoolPaceAhead = %v, want cursor first", bar, routed)
		}
		if _, shouldYield := a.s.cursorYieldPolicyFor(a.ctx, &CodeAudit{
			ownerID:   a.admin.User.ID,
			projectID: a.p.ID,
			Repo:      "acme/app",
			Target:    "pr",
			Ref:       "sha902-fresh",
			chain:     baseChain,
			Weakest:   bar,
		}, sr, baseChain[0], now); shouldYield {
			t.Fatalf("cursorYieldPolicyFor(%q) under PoolPaceAhead yielded on high-stakes first pass", bar)
		}
	}
	freshPR := &PullRequest{ID: prID + 999, ForgeID: forgeID, Repo: "acme/app", Number: 903, HeadSHA: "sha903"}
	_, secondLegacy := a.s.planFirstHeadPRAudits(a.ctx, freshPR, a.admin.User.ID, AuditInput{weakest: legacyTrustedAuditBar}, pipeline.MultiModelConfig{}, false)
	_, secondCurrent := a.s.planFirstHeadPRAudits(a.ctx, freshPR, a.admin.User.ID, AuditInput{weakest: trustedAuditBar}, pipeline.MultiModelConfig{}, false)
	if (secondLegacy == nil) != (secondCurrent == nil) {
		t.Fatalf("planFirstHeadPRAudits mismatch: legacy second=%v vs current second=%v", secondLegacy, secondCurrent)
	}

	// Council sibling promotion treats legacyTrustedAuditBar siblings as trusted
	// on high-stakes rounds and refuses floor-bar siblings (7364.6).
	sibKeyFloor := fmt.Sprintf(familyAuditKey, roundID, "deepseek")
	sibKeyLegacy := fmt.Sprintf(familyAuditKey, roundID, "gemini")
	resFloor, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, pr_id, pr_number, repo, target, ref, status, model, models, weakest, request_key, owner_id, created_at)
		VALUES (?, ?, ?, 902, 'acme/app', 'pr', 'sha902', 'done', 'deepseek-v4.1-flash', '[{"cli":"gateway","model":"audit"}]', ?, ?, ?, 0)`,
		a.p.ID, forgeID, prID, reviewFloorBar, sibKeyFloor, a.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	floorSibID, _ := resFloor.LastInsertId()
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem) VALUES (?, 1, 'Floor finding', 'a.go', 1, 'high', 'bug')`, floorSibID); err != nil {
		t.Fatal(err)
	}
	resLegSib, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, pr_id, pr_number, repo, target, ref, status, model, models, weakest, request_key, owner_id, created_at)
		VALUES (?, ?, ?, 902, 'acme/app', 'pr', 'sha902', 'done', 'gemini-helium', '[{"cli":"gateway","model":"audit"}]', ?, ?, ?, 0)`,
		a.p.ID, forgeID, prID, legacyTrustedAuditBar, sibKeyLegacy, a.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	legacySibID, _ := resLegSib.LastInsertId()
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem) VALUES (?, 1, 'Trusted finding', 'a.go', 2, 'high', 'bug')`, legacySibID); err != nil {
		t.Fatal(err)
	}
	promoted, _, err := a.s.promoteFinishedCouncilSibling(a.ctx, a.step(), &roundRow{id: roundID, key: iss.Key, createdAt: 0}, nil, 0, a.s.nowMS())
	if err != nil {
		t.Fatalf("promoteFinishedCouncilSibling: %v", err)
	}
	if promoted == nil || promoted.ID != legacySibID {
		t.Fatalf("promoteFinishedCouncilSibling promoted = %v, want legacy trusted sibling %d (skipping floor sibling %d)", promoted, legacySibID, floorSibID)
	}
}
