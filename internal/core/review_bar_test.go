package core

import (
	"slices"
	"strings"
	"testing"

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

	for _, nonTrusted := range []string{"", reviewFloorBar, legacyReviewFloorBar, elevatedAuditBar, "claude-opus-5-5", "gemini-4-neon"} {
		if isTrustedAuditBar(nonTrusted) {
			t.Errorf("isTrustedAuditBar(%q) = true, want false", nonTrusted)
		}
		if sameAuditBar(nonTrusted, trustedAuditBar) || sameAuditBar(nonTrusted, legacyTrustedAuditBar) {
			t.Errorf("sameAuditBar(%q, trusted) = true, want false", nonTrusted)
		}
	}

	// Individual members of trustedAuditBar are still satisfied by Sonnet.
	models, _ := opencode.ParseWeakest(trustedAuditBar)
	for _, m := range models {
		if !sonnetMeetsBar(m) {
			t.Errorf("sonnetMeetsBar(%q) = false, want true", m)
		}
	}

	// nonGatewayModelMeetsBar enforces Tier-2 discipline for both current and legacy trusted bars.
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
	pr := &PullRequest{ID: prID, HeadSHA: "sha902"}

	gotTrusted, err := a.s.prAuditAtHead(a.ctx, pr, "claude-opus-5-5", trustedAuditBar, nil)
	if err != nil || gotTrusted != legacyAuditID {
		t.Fatalf("prAuditAtHead(trustedAuditBar) = (%d, %v), want legacy audit %d", gotTrusted, err, legacyAuditID)
	}
	gotFloor, err := a.s.prAuditAtHead(a.ctx, pr, "claude-opus-5-5", reviewFloorBar, nil)
	if err != nil || gotFloor != legacyAuditID {
		t.Fatalf("prAuditAtHead(reviewFloorBar) = (%d, %v), want legacy audit %d", gotFloor, err, legacyAuditID)
	}

	a.stopWith("Shipped as #902.")
	roundID := a.step().reviewID.Int64
	if _, err := a.s.db.W.Exec(`INSERT OR REPLACE INTO review_stakes(round_id, rule, tier, why, bar, created_at) VALUES (?, ?, ?, 'high risk', ?, 0)`,
		roundID, StakesRule, StakesHigh, legacyTrustedAuditBar); err != nil {
		t.Fatal(err)
	}
	st, err := a.s.roundStakes(a.ctx, roundID)
	if err != nil {
		t.Fatalf("roundStakes(%d): %v", roundID, err)
	}
	if st.bar != trustedAuditBar {
		t.Fatalf("roundStakes upgraded legacy bar = %q, want %q", st.bar, trustedAuditBar)
	}

	// complexAuditJob still recognizes legacyTrustedAuditBar on stored audits.
	if why := a.s.complexAuditJob(a.ctx, &CodeAudit{Weakest: legacyTrustedAuditBar}, AgentModel{CLI: "claude", Model: "sonnet"}); why != complexAudit {
		t.Fatalf("complexAuditJob(legacyTrustedAuditBar) = %q, want %q", why, complexAudit)
	}
}
