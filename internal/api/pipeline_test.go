package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"slices"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func boolPtr(v bool) *bool    { return &v }
func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }

func TestPipelineEndpointsSecurityCASAndInheritance(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	link, err := svc.BootstrapInvite(ctx)
	if err != nil || link == nil {
		t.Fatalf("BootstrapInvite: %v", err)
	}
	tok := link.URL[strings.LastIndex(link.URL, "/")+1:]
	jar, _ := cookiejar.New(nil)
	web := &client{t: t, base: ts.URL, http: &http.Client{Jar: jar}, web: true}

	if code, b := web.do("POST", "/api/v1/auth/invite/"+tok, map[string]any{
		"username": "alice", "email": "alice@example.com", "password": "correct horse battery",
	}); code != 200 {
		t.Fatalf("accept invite: %d %s", code, b)
	}
	if code, b := web.do("POST", "/api/v1/projects", map[string]any{"name": "Project A", "key": "WPA"}); code != 200 {
		t.Fatalf("create WPA: %d %s", code, b)
	}
	if code, b := web.do("POST", "/api/v1/projects", map[string]any{"name": "Project B", "key": "WPB"}); code != 200 {
		t.Fatalf("create WPB: %d %s", code, b)
	}
	var issB map[string]any
	if code := web.json("POST", "/api/v1/issues", map[string]any{"project": "WPB", "title": "Secret B"}, &issB); code != 200 {
		t.Fatalf("create WPB issue: %d %v", code, issB)
	}

	// 1. Catalog (9 baseline + 11 opt-in expanded checks = 20)
	var catalog []core.PipelineCheckMeta
	if code := web.json("GET", "/api/v1/pipeline/catalog", nil, &catalog); code != 200 || len(catalog) != 20 {
		t.Fatalf("catalog: %d len=%d", code, len(catalog))
	}

	// 2. Agent shell using human token MUST be refused on write endpoints (RequirePersonDirect).
	var createdTok map[string]any
	web.json("POST", "/api/v1/me/tokens", map[string]any{"name": "cli"}, &createdTok)
	req, _ := http.NewRequest("PATCH", ts.URL+"/api/v1/me/pipeline-defaults", strings.NewReader(`{"expanded_checks":true}`))
	req.Header.Set("Authorization", "Bearer "+createdTok["token"].(string))
	req.Header.Set("X-Waypoint-Agent", "claude")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 for agent-shell write to pipeline-defaults, got %d", resp.StatusCode)
	}

	// 3. Direct human opts in via User Settings -> applies to all repos automatically.
	var ud core.UserPipelineDefaults
	if code := web.json("PATCH", "/api/v1/me/pipeline-defaults", core.SaveUserPipelineDefaultsInput{
		ExpectedVersion: intPtr(0),
		ExpandedChecks:  boolPtr(true),
	}, &ud); code != 200 || !ud.ExpandedChecks || ud.Version != 1 {
		t.Fatalf("save user defaults: %d %+v", code, ud)
	}
	// Stale version -> 409 Conflict.
	if code, _ := web.do("PATCH", "/api/v1/me/pipeline-defaults", core.SaveUserPipelineDefaultsInput{
		ExpectedVersion: intPtr(0),
		ExpandedChecks:  boolPtr(false),
	}); code != 409 {
		t.Fatalf("expected 409 Conflict on stale user defaults version, got %d", code)
	}

	// 3b. Reject overrides.expanded_checks on user defaults instead of silently dropping it.
	if code, _ := web.do("PATCH", "/api/v1/me/pipeline-defaults", map[string]any{
		"overrides": map[string]any{"expanded_checks": false},
	}); code != 400 {
		t.Fatalf("expected 400 when setting overrides.expanded_checks on user defaults, got %d", code)
	}

	// 4. Repo A inherits expanded=true; Repo B opts out without affecting Repo A.
	var resA core.ResolvedPipeline
	if code := web.json("GET", "/api/v1/projects/WPA/pipeline?repo=org/repo-a", nil, &resA); code != 200 || !resA.Effective.ExpandedChecks || resA.Source != "user" || !resA.Effective.Checks["security"].Runs {
		t.Fatalf("Repo A should inherit user opt-in: %d %+v", code, resA)
	}
	var resB core.ResolvedPipeline
	if code := web.json("PUT", "/api/v1/projects/WPA/pipeline?repo=Org/Repo-B.git", core.SavePipelineOverrideInput{
		ExpectedVersion: intPtr(0),
		Overrides: core.PipelineConfigOverride{
			ExpandedChecks: boolPtr(false),
			Checks: map[string]core.PipelineCheckOverride{
				"tests": {Model: strPtr("sonnet")},
			},
		},
	}, &resB); code != 200 || resB.Repo != "org/repo-b" || resB.Effective.ExpandedChecks || resB.Version != 1 || resB.Effective.Checks["security"].Runs || !resB.Effective.Checks["tests"].Runs {
		t.Fatalf("save repo-b opt-out: %d %+v", code, resB)
	}
	// Missing overrides object on PUT must be refused (400), never silently wipe stored overrides.
	for _, bad := range []map[string]any{{}, {"expected_version": 1}} {
		if code, _ := web.do("PUT", "/api/v1/projects/WPA/pipeline?repo=org/repo-b", bad); code != 400 {
			t.Fatalf("expected 400 for PUT missing overrides (%v), got %d", bad, code)
		}
	}
	var afterBad core.ResolvedPipeline
	if code := web.json("GET", "/api/v1/projects/WPA/pipeline?repo=org/repo-b", nil, &afterBad); code != 200 || afterBad.Version != 1 || afterBad.RepoOverride.ExpandedChecks == nil {
		t.Fatalf("rejected PUT must leave stored override untouched: %d %+v", code, afterBad)
	}
	// Stale version on repo-b -> 409 Conflict.
	if code, _ := web.do("PUT", "/api/v1/projects/WPA/pipeline?repo=org/repo-b", core.SavePipelineOverrideInput{
		ExpectedVersion: intPtr(0),
		Overrides:       core.PipelineConfigOverride{ExpandedChecks: boolPtr(true)},
	}); code != 409 {
		t.Fatalf("expected 409 Conflict on stale repo override, got %d", code)
	}

	// 5. Reset repo-b -> cleanly inherits user opt-in again with monotonic version (audit 2383.17).
	var resetB core.ResolvedPipeline
	if code := web.json("DELETE", "/api/v1/projects/WPA/pipeline?repo=org/repo-b", nil, &resetB); code != 200 || !resetB.Effective.ExpandedChecks || resetB.Version != 2 {
		t.Fatalf("reset repo-b: %d %+v", code, resetB)
	}
	if code, _ := web.do("PUT", "/api/v1/projects/WPA/pipeline?repo=org/repo-b", core.SavePipelineOverrideInput{
		ExpectedVersion: intPtr(1),
		Overrides:       core.PipelineConfigOverride{ExpandedChecks: boolPtr(false)},
	}); code != 409 {
		t.Fatalf("expected 409 Conflict on stale pre-reset version, got %d", code)
	}

	// 5b. Unknown project key returns 404, not 500 (audit 2383.18).
	if code, _ := web.do("GET", "/api/v1/projects/NOPE/pipeline", nil); code != 404 {
		t.Fatalf("expected 404 for unknown project key, got %d", code)
	}

	// 6. Cross-project issue query on /runs returns 404 (C3).
	if code, _ := web.do("GET", "/api/v1/projects/WPA/pipeline/runs?issue="+issB["key"].(string), nil); code != 404 {
		t.Fatalf("expected 404 for cross-project issue filter on /runs, got %d", code)
	}

	// 7. No client-forgeable POST /check-runs endpoint exists (H13).
	if code, _ := web.do("POST", "/api/v1/projects/WPA/pipeline/check-runs", map[string]any{"check_name": "fake"}); code != 404 && code != 405 {
		t.Fatalf("expected 404/405 for removed POST /check-runs, got %d", code)
	}

	// 8. Efficacy endpoint returns clean empty report.
	var eff core.PipelineEfficacyReport
	if code := web.json("GET", "/api/v1/projects/WPA/pipeline/efficacy?days=30", nil, &eff); code != 200 || eff.Days != 30 {
		t.Fatalf("efficacy: %d %+v", code, eff)
	}

	// 9. Pre-push preflight endpoint blocks leaked secrets cleanly before push (WP-2069).
	var pre core.PipelineDeterministicReport
	secretDiff := "diff --git a/cfg.go b/cfg.go\n--- a/cfg.go\n+++ b/cfg.go\n@@ -0,0 +1,1 @@\n+const k = \"ghp_1234567890abcdef1234567890abcdef1234\"\n" // wp:allow-secret
	if code := web.json("POST", "/api/v1/projects/WPA/pulls/preflight", map[string]any{
		"head":   "feat/secret",
		"change": map[string]any{"numstat": "1\t0\tcfg.go\n", "diff": secretDiff},
	}, &pre); code != 200 || !pre.Blocked || len(pre.Failures) == 0 {
		t.Fatalf("preflight should block leaked secret: %d %+v", code, pre)
	}

	// 10. Pre-task plan + audit recording endpoints (WP-2075, C2).
	var issA map[string]any
	if code := web.json("POST", "/api/v1/issues", map[string]any{"project": "WPA", "title": "PreTask API issue"}, &issA); code != 200 {
		t.Fatalf("create WPA issue: %d %v", code, issA)
	}
	issKeyA := issA["key"].(string)
	issKeyB := issB["key"].(string)

	// Cross-project pre-task plan & record return 404.
	if code, _ := web.do("GET", "/api/v1/projects/WPA/pipeline/pre-task/"+issKeyB, nil); code != 404 {
		t.Fatalf("expected 404 for cross-project pre-task plan, got %d", code)
	}
	if code, _ := web.do("POST", "/api/v1/projects/WPA/pipeline/pre-task/"+issKeyB+"/record", core.RecordPreTaskRunInput{
		BlockID: "git_sync", Verdict: "pass", DurationMS: 10,
	}); code != 404 {
		t.Fatalf("expected 404 for cross-project pre-task record, got %d", code)
	}

	// Owner fetches pre-task plan and records a built-in step run.
	var prePlan core.PipelinePreTaskPlan
	if code := web.json("GET", "/api/v1/projects/WPA/pipeline/pre-task/"+issKeyA+"?repo=org/repo-a", nil, &prePlan); code != 200 || prePlan.IssueKey != issKeyA || len(prePlan.Blocks) < 4 {
		t.Fatalf("pre-task plan: %d %+v", code, prePlan)
	}
	if code, b := web.do("POST", "/api/v1/projects/WPA/pipeline/pre-task/"+issKeyA+"/record", core.RecordPreTaskRunInput{
		Repo: "org/repo-a", BlockID: "git_sync", Phase: "pre_launch", Verdict: "pass", DurationMS: 15, Summary: "fetched",
	}); code != 200 {
		t.Fatalf("record pre-task run: %d %s", code, b)
	}
	// Unknown block ID rejected with 400.
	if code, _ := web.do("POST", "/api/v1/projects/WPA/pipeline/pre-task/"+issKeyA+"/record", core.RecordPreTaskRunInput{
		BlockID: "not_a_block", Verdict: "pass", DurationMS: 5,
	}); code != 400 {
		t.Fatalf("expected 400 for unknown pre-task block, got %d", code)
	}

	// 11. Pipeline simulate endpoint: dry-runs custom paths/stakes/round and unsaved draft overrides without persisting (WP-2078).
	var sim core.PipelineSimulateResult
	if code := web.json("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Repo:   "org/repo-a",
		Paths:  []string{"internal/api/auth.go", "web/src/pages/Login.tsx"},
		Stakes: "high",
		Round:  1,
		Overrides: &core.PipelineConfigOverride{
			MultiModel: &core.PipelineMultiModelOverride{Enabled: boolPtr(true)},
		},
	}, &sim); code != 200 {
		t.Fatalf("simulate pipeline: %d", code)
	}
	if sim.Source != "draft" || !sim.DiffProfile.RenderedUI || !sim.Council.WillRun || sim.Counts.ChecksActive < 15 {
		t.Fatalf("unexpected simulate result: source=%q rendered_ui=%v council=%+v counts=%+v", sim.Source, sim.DiffProfile.RenderedUI, sim.Council, sim.Counts)
	}
	// Verify draft override was NOT persisted.
	var afterSim core.ResolvedPipeline
	if code := web.json("GET", "/api/v1/projects/WPA/pipeline?repo=org/repo-a", nil, &afterSim); code != 200 || afterSim.Effective.MultiModel.Enabled {
		t.Fatalf("simulate must not persist draft overrides: code=%d multi_model=%+v", code, afterSim.Effective.MultiModel)
	}
	// Project-scope draft & non-draft source + default human_task=true.
	var simProj core.PipelineSimulateResult
	if code := web.json("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Paths: []string{"internal/api/auth.go"},
		Overrides: &core.PipelineConfigOverride{
			ExpandedChecks: boolPtr(true),
		},
	}, &simProj); code != 200 || simProj.Source != "draft" || !simProj.HumanTask || simProj.Round != 1 || simProj.Stakes != "unknown" {
		t.Fatalf("project-scope draft simulate: %d %+v", code, simProj)
	}
	// The draft went into the project slot: its expanded checks run (2603.13).
	if i := slices.IndexFunc(simProj.Checks, func(c core.PipelineSimulatedCheck) bool { return c.ID == "security" }); i < 0 || !simProj.Checks[i].WillRun {
		t.Fatalf("project-scope draft ExpandedChecks=true not applied: %+v", simProj.Checks)
	}
	var simSaved core.PipelineSimulateResult
	if code := web.json("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Repo: "org/repo-a",
	}, &simSaved); code != 200 || simSaved.Source == "draft" {
		t.Fatalf("non-draft simulate should report resolved source: %d %+v", code, simSaved)
	}
	// Overlapping paths in diff + explicit paths are deduplicated (300 overlap <= 500 succeeds; 2575.9).
	overlapPaths := make([]string, 300)
	var overlapDiff strings.Builder
	for i := 0; i < 300; i++ {
		p := fmt.Sprintf("pkg/f%03d.go", i)
		overlapPaths[i] = p
		overlapDiff.WriteString("+++ b/" + p + "\n@@ -0,0 +1,1 @@\n+package pkg\n")
	}
	if code, body := web.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Paths: overlapPaths,
		Diff:  overlapDiff.String(),
	}); code != 200 {
		t.Fatalf("expected 300 overlapping diff+paths to pass union cap, got %d: %s", code, body)
	}

	// Invalid stakes, bounds, oversized diff/paths, combined distinct >500, and invalid draft overrides rejected with 400.
	if code, _ := web.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Stakes: "all",
	}); code != 400 {
		t.Fatalf("expected 400 for invalid simulate stakes, got %d", code)
	}
	if code, _ := web.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Round: 21,
	}); code != 400 {
		t.Fatalf("expected 400 for round > 20, got %d", code)
	}
	if code, _ := web.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Paths: []string{strings.Repeat("a/", 300) + "x.go"},
	}); code != 400 {
		t.Fatalf("expected 400 for path > 512 bytes, got %d", code)
	}
	tooManyPaths := make([]string, 501)
	for i := range tooManyPaths {
		tooManyPaths[i] = fmt.Sprintf("p%d.go", i)
	}
	if code, _ := web.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Paths: tooManyPaths,
	}); code != 400 {
		t.Fatalf("expected 400 for >500 paths, got %d", code)
	}
	hugePaths := make([]string, 200)
	for i := range hugePaths {
		hugePaths[i] = strings.Repeat("x", 400) + fmt.Sprintf("%03d.go", i)
	}
	if code, _ := web.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Paths: hugePaths,
	}); code != 400 {
		t.Fatalf("expected 400 for total path bytes > 64KiB, got %d", code)
	}
	if code, _ := web.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Diff: strings.Repeat("a", core.PipelineMaxSimulateDiffBytes+1),
	}); code != 400 {
		t.Fatalf("expected 400 for diff > 256KiB, got %d", code)
	}
	// Each bound's accepted edge, and the inputs clamped rather than refused
	// (2575.14 / 2603.14).
	var simEdge core.PipelineSimulateResult
	if code := web.json("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{Round: -3}, &simEdge); code != 200 || simEdge.Round != 1 {
		t.Fatalf("negative round should clamp to 1: %d round=%d", code, simEdge.Round)
	}
	if code := web.json("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{Round: core.PipelineMaxSimulateRound}, &simEdge); code != 200 || simEdge.Round != core.PipelineMaxSimulateRound || !simEdge.LoopEnded {
		t.Fatalf("round %d should be accepted (past the default loop cap): %d round=%d loop_ended=%v", core.PipelineMaxSimulateRound, code, simEdge.Round, simEdge.LoopEnded)
	}
	maxPaths := make([]string, 500)
	for i := range maxPaths {
		maxPaths[i] = fmt.Sprintf("p%d.go", i)
	}
	if code, body := web.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{Paths: maxPaths}); code != 200 {
		t.Fatalf("expected 500 paths to be accepted, got %d: %s", code, body)
	}
	fullBytePaths := make([]string, 128) // 128 * 512 = 64KiB exactly
	for i := range fullBytePaths {
		fullBytePaths[i] = fmt.Sprintf("%03d", i) + strings.Repeat("x", 509)
	}
	if code, body := web.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{Paths: fullBytePaths}); code != 200 {
		t.Fatalf("expected 128 paths of 512 bytes (64KiB) to be accepted, got %d: %s", code, body)
	}
	if code, body := web.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Diff: strings.Repeat("a", core.PipelineMaxSimulateDiffBytes),
	}); code != 200 {
		t.Fatalf("expected a diff of exactly the byte cap to be accepted, got %d: %s", code, body)
	}
	if code, body := web.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Diff: "+++ b/" + strings.Repeat("d", 513) + "\n@@ -0,0 +1,1 @@\n+x\n",
	}); code != 400 || !strings.Contains(string(body), "diff file path") {
		t.Fatalf("expected 400 for a diff file path > 512 bytes, got %d: %s", code, body)
	}
	var manyDiff strings.Builder
	for i := 0; i < 505; i++ {
		_, _ = fmt.Fprintf(&manyDiff, "+++ b/f%03d.go\n", i)
	}
	if code, _ := web.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Diff: manyDiff.String(),
	}); code != 400 {
		t.Fatalf("expected 400 for diff with > 500 files, got %d", code)
	}
	// Combined distinct diff (300) + distinct paths (250) = 550 > 500 rejected.
	extraPaths := make([]string, 250)
	for i := range extraPaths {
		extraPaths[i] = fmt.Sprintf("other/g%03d.go", i)
	}
	if code, _ := web.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Paths: extraPaths,
		Diff:  overlapDiff.String(),
	}); code != 400 {
		t.Fatalf("expected 400 for combined distinct diff+paths > 500, got %d", code)
	}
	if code, _ := web.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{
		Overrides: &core.PipelineConfigOverride{
			Checks: map[string]core.PipelineCheckOverride{"nonexistent_check": {Enabled: boolPtr(true)}},
		},
	}); code != 400 {
		t.Fatalf("expected 400 for invalid draft override, got %d", code)
	}
	// Unknown project returns 404.
	if code, _ := web.do("POST", "/api/v1/projects/NOPE/pipeline/simulate", core.PipelineSimulateInput{}); code != 404 {
		t.Fatalf("expected 404 for unknown project simulate, got %d", code)
	}
	// Unauthenticated caller gets 401; authenticated non-member without project read gets 403/404 (2575.15).
	anonJar, _ := cookiejar.New(nil)
	anon := &client{t: t, base: ts.URL, http: &http.Client{Jar: anonJar}, web: true}
	if code, _ := anon.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{}); code != 401 {
		t.Fatalf("expected 401 for unauthenticated simulate, got %d", code)
	}
	// Create an outsider user who is not a member of project WPA.
	var inv map[string]any
	if code := web.json("POST", "/api/v1/admin/invites", map[string]any{"email": "outsider_sim@example.com"}, &inv); code != 200 {
		t.Fatalf("create outsider invite: %d %v", code, inv)
	}
	invURL, _ := inv["url"].(string)
	invTok := invURL[strings.LastIndex(invURL, "/")+1:]
	outJar, _ := cookiejar.New(nil)
	outsider := &client{t: t, base: ts.URL, http: &http.Client{Jar: outJar}, web: true}
	if sc, body := outsider.do("POST", "/api/v1/auth/invite/"+invTok, map[string]any{
		"username": "outsider_sim", "email": "outsider_sim@example.com", "password": "correct horse battery",
	}); sc != 200 {
		t.Fatalf("accept outsider invite: %d %s", sc, body)
	}
	if code, _ := outsider.do("POST", "/api/v1/projects/WPA/pipeline/simulate", core.PipelineSimulateInput{}); code != 403 && code != 404 {
		t.Fatalf("expected 403/404 for outsider simulate on WPA, got %d", code)
	}

	// 12. Server-side filtered GET /pipeline/runs (repo, verdict, query, phase, days) never starves behind newer runs (2576.5 / 2576.6).
	if code, b := web.do("POST", "/api/v1/projects/WPA/pipeline/pre-task/"+issKeyA+"/record", core.RecordPreTaskRunInput{
		Repo: "org/repo-b", BlockID: "prep_refresh", Phase: "pre_launch", Verdict: "warn", DurationMS: 33, Summary: "unique_needle_repo_b",
	}); code != 200 {
		t.Fatalf("record repo-b pre-task run: %d %s", code, b)
	}
	var repoBRuns []core.PipelineCheckRunRecord
	if code := web.json("GET", "/api/v1/projects/WPA/pipeline/runs?repo=org/repo-b&verdict=warn&q=unique_needle&days=7", nil, &repoBRuns); code != 200 || len(repoBRuns) != 1 || repoBRuns[0].Repo != "org/repo-b" {
		t.Fatalf("expected 1 filtered repo-b run, got %d %+v", code, repoBRuns)
	}
}
