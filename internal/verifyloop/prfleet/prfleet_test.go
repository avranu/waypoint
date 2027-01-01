package prfleet

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/verifyloop"
)

func TestStateDirSlug(t *testing.T) {
	if s := StateDirSlug(verifyloop.AdapterOpts{Repos: []string{"Acme/App"}}); s != "acme_app" {
		t.Fatalf("single repo slug=%q, want acme_app", s)
	}
	multi := StateDirSlug(verifyloop.AdapterOpts{Repos: []string{"robin/juno", "acme/app"}})
	if !strings.HasPrefix(multi, "acme_app_n2_") {
		t.Fatalf("multi repo slug=%q, want acme_app_n2_<hash>", multi)
	}
	if s := StateDirSlug(verifyloop.AdapterOpts{Project: "APP"}); s != "project_app" {
		t.Fatalf("project slug=%q, want project_app", s)
	}
	if s := StateDirSlug(verifyloop.AdapterOpts{AllRepos: true, Project: "APP"}); s != "all" {
		t.Fatalf("allRepos slug=%q, want all", s)
	}
}

func TestClassifyChecksAndOpenFindings(t *testing.T) {
	// Full green: push-only deploy/advisories skipped does NOT demote full_green.
	full := ClassifyChecks(PullDetail{
		State: "open",
		CI:    "passed",
		Shipping: &PullShipping{
			Checks: []ShippingCheck{
				{Name: "ci / backend", State: "success"},
				{Name: "ci / deploy", State: "skipped"},
			},
		},
	}, PullTodo{})
	if full.CITier != "full_green" || full.FullTierSkipped {
		t.Fatalf("expected full_green, got %+v", full)
	}

	// Skipped e2e check demotes to draft_green.
	draftSkip := ClassifyChecks(PullDetail{
		State: "open",
		CI:    "passed",
		Shipping: &PullShipping{
			Checks: []ShippingCheck{
				{Name: "ci / backend", State: "success"},
				{Name: "ci / e2e", State: "skipped"},
			},
		},
	}, PullTodo{})
	if draftSkip.CITier != "draft_green" || !draftSkip.FullTierSkipped {
		t.Fatalf("expected draft_green on skipped e2e, got %+v", draftSkip)
	}

	// 0 shipping checks fails closed to "none" even when summary CI says "passed".
	none := ClassifyChecks(PullDetail{State: "open", CI: "passed"}, PullTodo{})
	if none.CITier != "none" {
		t.Fatalf("expected none on 0 checks, got %+v", none)
	}

	// Non-failing todo checks ignored; empty-state todo check fails closed (#13270).
	todoEmpty := ClassifyChecks(PullDetail{
		State:    "open",
		Shipping: &PullShipping{Checks: []ShippingCheck{{Name: "ci / backend", State: "success"}}},
	}, PullTodo{
		Checks: []TodoCheck{
			{Name: "ci / web", State: "pending"},
			{Name: "ci / unlabeled", State: ""},
		},
	})
	if todoEmpty.CITier != "failed" || todoEmpty.FailedCount != 1 {
		t.Fatalf("expected empty-state todo check to fail closed, got %+v", todoEmpty)
	}

	// Open findings: current-head blocking vs stale pre-head rows.
	open := ClassifyOpenFindings(PullDetail{
		HeadSHA: "aaaa1111bbbb2222",
		Shipping: &PullShipping{
			Findings: []ShippingFinding{
				{ID: 101, State: "open", Severity: "high", Path: "a.go", Line: 10, HeadSHA: "aaaa1111", Claim: "bug"},
				{ID: 102, State: "open", Severity: "low", Path: "b.go", Line: 20, HeadSHA: "aaaa1111", Claim: "nit"},
				{ID: 103, State: "open", Severity: "critical", Path: "c.go", Line: 30, HeadSHA: "deadbeef", Claim: "stale"},
			},
		},
	}, PullTodo{
		Comments: []TodoComment{{ID: "c1", Author: "reviewer", Body: "fix this"}},
	})
	if open.CurrentHeadOpenFindingsCount != 2 || open.StalePreHeadOpenFindingsCount != 1 || open.BlockingOpenFindingsCount != 1 || open.TodoCommentsCount != 1 {
		t.Fatalf("unexpected open items classification: %+v", open)
	}
}

func TestEvaluateManualMergeEligibilityFailClosed(t *testing.T) {
	cleanBase := func() map[string]any {
		return map[string]any{
			"pr": map[string]any{
				"repo": "acme/app", "number": 42, "headSha": "abc1234def5678",
				"armed": false, "baseRef": "main", "mergeable": true,
			},
			"checks": map[string]any{"ciTier": "full_green", "failedCount": 0, "pendingCount": 0},
			"openItems": map[string]any{
				"todoCommentsCount": 0, "blockingOpenFindingsCount": 0, "stalePreHeadOpenFindingsCount": 0,
			},
			"todo":      map[string]any{"conflict": false},
			"readiness": map[string]any{"ready": true, "reasons": []string{}},
			"reviewGate": map[string]any{
				"enabled": true, "state": "success", "sha": "abc1234", "open": 0,
			},
			"holds": []any{},
			"churn": map[string]any{"holdActive": false, "tripped": false},
			"stack": map[string]any{
				"defaultBranch": "main", "baseRef": "main", "baseIsDefault": true,
				"allParents": []int{}, "blocksPRs": []int{43},
			},
			"git": map[string]any{
				"available": true, "refAvailable": true, "refMatchesHeadSha": true,
				"emptyDiffVsDefault": false, "behindDefault": 0,
				"mergeDefault": map[string]any{"status": "clean", "conflictFiles": []string{}},
			},
			"mergeLine": map[string]any{"isFrontOfLine": true, "lineStalled": true, "waitingBehind": 3},
		}
	}

	okElig := EvaluateManualMergeEligibility(cleanBase())
	if !okElig.Eligible || len(okElig.HardBlockers) != 0 || okElig.ImpactScore < 150 {
		t.Fatalf("expected clean eligible high-impact PR, got %+v", okElig)
	}

	cases := map[string]func(map[string]any){
		"fetchErrors":       func(e map[string]any) { e["fetchErrors"] = map[string]any{"readiness": "timeout"} },
		"superseded":        func(e map[string]any) { mapField(e, "pr")["supersededAt"] = "2027-01-01T00:00:00Z" },
		"stacked parent":    func(e map[string]any) { mapField(e, "stack")["allParents"] = []int{41} },
		"external parent":   func(e map[string]any) { mapField(e, "stack")["externalParents"] = []string{"robin/juno#9"} },
		"empty diff":        func(e map[string]any) { mapField(e, "git")["emptyDiffVsDefault"] = true },
		"merge conflict":    func(e map[string]any) { mapField(mapField(e, "git"), "mergeDefault")["status"] = "conflict" },
		"missing git ref":   func(e map[string]any) { mapField(e, "git")["refAvailable"] = false },
		"stale head sha":    func(e map[string]any) { mapField(e, "git")["refMatchesHeadSha"] = false },
		"ci failed":         func(e map[string]any) { mapField(e, "checks")["ciTier"] = "failed" },
		"ci pending":        func(e map[string]any) { mapField(e, "checks")["ciTier"] = "pending" },
		"ci none":           func(e map[string]any) { mapField(e, "checks")["ciTier"] = "none" },
		"todo comments":     func(e map[string]any) { mapField(e, "openItems")["todoCommentsCount"] = 1 },
		"blocking findings": func(e map[string]any) { mapField(e, "openItems")["blockingOpenFindingsCount"] = 1 },
		"stale review gate": func(e map[string]any) { mapField(e, "reviewGate")["sha"] = "0000000" },
		"readiness blocker": func(e map[string]any) {
			mapField(e, "readiness")["reasons"] = []string{"waiting for audit #99 to finish"}
		},
		"active hold": func(e map[string]any) { e["holds"] = []any{map[string]any{"what": "changes requested"}} },
		"churn hold":  func(e map[string]any) { mapField(e, "churn")["holdActive"] = true },
	}
	for name, mutate := range cases {
		ev := cleanBase()
		mutate(ev)
		el := EvaluateManualMergeEligibility(ev)
		if el.Eligible || len(el.HardBlockers) == 0 {
			t.Errorf("%s: expected fail-closed hard blocker, got %+v", name, el)
		}
	}

	// Allowlisted readiness reasons ("still a draft") remain eligible with caution.
	evDraft := cleanBase()
	mapField(evDraft, "checks")["ciTier"] = "draft_green"
	mapField(evDraft, "readiness")["reasons"] = []string{"still a draft", "waiting for PR overlap reconciliation"}
	elDraft := EvaluateManualMergeEligibility(evDraft)
	if !elDraft.Eligible || len(elDraft.Cautions) < 2 {
		t.Fatalf("expected allowlisted draft cautions while eligible, got %+v", elDraft)
	}
}

func TestParseMergeTreeResultAndRealGitRepoPlumbing(t *testing.T) {
	// Rejects usage/error text and non-OID headers (#7603.14).
	if r := ParseMergeTreeResult(false, 129, "", "usage: git merge-tree"); r.Status != "unknown" {
		t.Fatalf("expected unknown on exit 129 usage, got %+v", r)
	}
	if r := ParseMergeTreeResult(false, 1, "not-a-tree-oid\nsome-random-error\n", ""); r.Status != "unknown" {
		t.Fatalf("expected unknown without 40-hex tree header, got %+v", r)
	}
	oid := strings.Repeat("a", 40)
	if r := ParseMergeTreeResult(false, 1, oid+"\nsrc/app.go\nCONFLICT (content): Merge conflict in src/app.go\n", ""); r.Status != "conflict" || !slices.Equal(r.ConflictFiles, []string{"src/app.go"}) {
		t.Fatalf("expected parsed conflict file, got %+v", r)
	}

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}

	// Build a real bare origin + local clone to test CollectRepoGitPlumbing end-to-end.
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	work := filepath.Join(root, "work")
	runGitCmd := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.test",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.test",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	runGitCmd(root, "init", "--bare", "-b", "main", bare)
	runGitCmd(root, "clone", bare, work)
	_ = os.WriteFile(filepath.Join(work, "shared.txt"), []byte("line1\nline2\n"), 0o600)
	_ = os.WriteFile(filepath.Join(work, "clean.txt"), []byte("base\n"), 0o600)
	runGitCmd(work, "add", ".")
	runGitCmd(work, "commit", "-m", "initial")
	runGitCmd(work, "push", "-u", "origin", "main")

	// PR 10: clean feature branch (parent of PR 11)
	runGitCmd(work, "checkout", "-b", "feat-parent")
	_ = os.WriteFile(filepath.Join(work, "parent.txt"), []byte("parent\n"), 0o600)
	runGitCmd(work, "add", ".")
	runGitCmd(work, "commit", "-m", "parent commit")
	sha10 := runGitCmd(work, "rev-parse", "HEAD")
	runGitCmd(work, "push", "origin", "feat-parent")

	// PR 11: stacked child of PR 10 (ancestry stacking)
	runGitCmd(work, "checkout", "-b", "feat-child")
	_ = os.WriteFile(filepath.Join(work, "child.txt"), []byte("child\n"), 0o600)
	runGitCmd(work, "add", ".")
	runGitCmd(work, "commit", "-m", "child commit")
	sha11 := runGitCmd(work, "rev-parse", "HEAD")
	runGitCmd(work, "push", "origin", "feat-child")

	// PR 12 & PR 13: competing sibling branches conflicting on shared.txt
	runGitCmd(work, "checkout", "main")
	runGitCmd(work, "checkout", "-b", "sib-a")
	_ = os.WriteFile(filepath.Join(work, "shared.txt"), []byte("sib-a-change\nline2\n"), 0o600)
	runGitCmd(work, "add", ".")
	runGitCmd(work, "commit", "-m", "sib a")
	sha12 := runGitCmd(work, "rev-parse", "HEAD")
	runGitCmd(work, "push", "origin", "sib-a")

	runGitCmd(work, "checkout", "main")
	runGitCmd(work, "checkout", "-b", "sib-b")
	_ = os.WriteFile(filepath.Join(work, "shared.txt"), []byte("sib-b-change\nline2\n"), 0o600)
	runGitCmd(work, "add", ".")
	runGitCmd(work, "commit", "-m", "sib b")
	sha13 := runGitCmd(work, "rev-parse", "HEAD")
	runGitCmd(work, "push", "origin", "sib-b")

	// PR 14: already landed on main (empty diff)
	runGitCmd(work, "checkout", "main")
	runGitCmd(work, "checkout", "-b", "already-landed")
	sha14 := runGitCmd(work, "rev-parse", "HEAD")
	runGitCmd(work, "push", "origin", "already-landed")

	// Advance main so branches are behind by 1
	runGitCmd(work, "checkout", "main")
	_ = os.WriteFile(filepath.Join(work, "main-only.txt"), []byte("main\n"), 0o600)
	runGitCmd(work, "add", ".")
	runGitCmd(work, "commit", "-m", "advance main")
	runGitCmd(work, "push", "origin", "main")

	pulls := []PullSummary{
		{Number: 10, Repo: "acme/app", BaseRef: "main", HeadRef: "feat-parent", HeadSHA: sha10},
		{Number: 11, Repo: "acme/app", BaseRef: "main", HeadRef: "feat-child", HeadSHA: sha11},
		{Number: 12, Repo: "acme/app", BaseRef: "main", HeadRef: "sib-a", HeadSHA: sha12},
		{Number: 13, Repo: "acme/app", BaseRef: "main", HeadRef: "sib-b", HeadSHA: sha13},
		{Number: 14, Repo: "acme/app", BaseRef: "main", HeadRef: "already-landed", HeadSHA: sha14},
		// PR 15: fork-only ref absent on origin (#7603.6) -> fetch still succeeds!
		{Number: 15, Repo: "acme/app", BaseRef: "main", HeadRef: "fork-missing-ref", HeadSHA: strings.Repeat("b", 40)},
	}

	plumb := CollectRepoGitPlumbing(work, pulls, GitPlumbingOptions{NoFetch: false})
	if !plumb.Available || !plumb.GitFetched {
		t.Fatalf("expected git fetch success despite fork-only ref: %+v", plumb)
	}
	if plumb.ByPRNumber[10].MergeDefault.Status != "clean" || !plumb.ByPRNumber[10].RefMatchesHeadSHA {
		t.Fatalf("PR 10 plumbing: %+v", plumb.ByPRNumber[10])
	}
	if !slices.Contains(plumb.ByPRNumber[11].GitAncestryParents, 10) {
		t.Fatalf("PR 11 missing ancestry parent 10: %+v", plumb.ByPRNumber[11])
	}
	if !plumb.ByPRNumber[14].EmptyDiffVsDefault {
		t.Fatalf("PR 14 expected emptyDiffVsDefault: %+v", plumb.ByPRNumber[14])
	}
	if plumb.ByPRNumber[15].RefAvailable {
		t.Fatalf("PR 15 fork ref should not be available: %+v", plumb.ByPRNumber[15])
	}
	foundSibConflict := false
	for _, po := range plumb.PairwiseOverlaps {
		if po.Low == 12 && po.High == 13 && po.MergeStatus == "conflict" {
			foundSibConflict = true
		}
	}
	if !foundSibConflict {
		t.Fatalf("expected pairwise conflict between PR 12 and PR 13, got %+v", plumb.PairwiseOverlaps)
	}
}

func TestGroundingValidationAndStageResolvers(t *testing.T) {
	repoDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(repoDir, "web", "src"), 0o750)
	_ = os.WriteFile(filepath.Join(repoDir, "web", "src", "Component..test.tsx"), []byte("ok"), 0o600)

	stage0 := map[string]any{
		"pr":            map[string]any{"repo": "acme/app", "number": 50, "headSha": "1234567abcdef"},
		"checks":        map[string]any{"ciTier": "draft_green"},
		"readOnlyRepos": []string{repoDir},
		"manualMergeEligibility": map[string]any{
			"eligible":     true,
			"cautions":     []string{"Draft-tier CI only"},
			"hardBlockers": []string{},
		},
		"git": map[string]any{"changedFiles": []string{"internal/app.go"}},
	}

	// Legitimate filename with ".." passes (#13271), traversal rejected, subsystem embedded fake path rejected (#7603.9).
	if err := ValidatePrFleetGrounding([]verifyloop.EvidenceItem{
		{Source: "web/src/Component..test.tsx", Detail: "verified test file exists in repo"},
		{Source: "git_diff: internal/app.go", Detail: "verified diff file in PR"},
	}, stage0); err != nil {
		t.Fatalf("expected valid citations to pass: %v", err)
	}
	if err := ValidatePrFleetGrounding([]verifyloop.EvidenceItem{
		{Source: "git_diff: fake/nonexistent.go", Detail: "fabricated path under subsystem"},
	}, stage0); err == nil {
		t.Fatal("expected subsystem-prefixed fake path to be rejected")
	}
	if err := ValidatePrFleetGrounding([]verifyloop.EvidenceItem{
		{Source: "../etc/passwd", Detail: "path traversal attempt"},
	}, stage0); err == nil {
		t.Fatal("expected traversal path to be rejected")
	}

	// Stage 1 rejects ci_tier hallucination and missing draft_green caveat.
	if _, err := ValidatePrStage1Output(map[string]any{
		"final": true, "verdict": "manual_merge_candidate", "confidence": "high",
		"ci_tier": "full_green", "root_cause": "PR is clean and ready", "unblock_impact": "Unblocks line",
		"recommended_action": "Merge PR #50", "summary": "PR #50 is clean and passes all checks.",
		"evidence": []any{map[string]any{"source": "evidence.json", "detail": "checked stage 0"}},
	}, stage0); err == nil || !strings.Contains(err.Error(), "ci_tier mismatch") {
		t.Fatalf("expected ci_tier mismatch error, got: %v", err)
	}

	// Stage 3 grounding accepts mixed-case ci_tier_confirmed ("Draft_Green") normalized to lowercase (#13269).
	s3Val, err := ValidatePrStage3Output(map[string]any{
		"final": true, "verdict": "APPROVE_VERDICT", "confidence": "high",
		"ci_tier_confirmed": "Draft_Green",
		"rationale":         "Independently verified PR #50 against Stage 0 evidence.",
		"caveats":           []string{"Draft-tier CI only"},
		"evidence":          []any{map[string]any{"source": "evidence.json", "detail": "checked stage 0"}},
	}, stage0)
	if err != nil {
		t.Fatalf("Stage 3 uppercase ci_tier_confirmed should pass grounding (#13269): %v", err)
	}
	if s3Val["ci_tier_confirmed"] != "draft_green" {
		t.Fatalf("expected normalized ci_tier_confirmed=draft_green, got %v", s3Val["ci_tier_confirmed"])
	}

	// Stage 2 RECLASSIFY_NUDGE & Stage 3 DOWNGRADE_TO_NUDGE strip raw `wp pr merge` (#7603.5).
	rec := &verifyloop.ItemRecord{
		Key:    "acme/app#50",
		Stage0: stage0,
		Meta:   map[string]any{"effectiveVerdict": "manual_merge_candidate", "suggestedCommand": "wp pr merge 50 --repo acme/app"},
		Stages: map[string]*verifyloop.StageResult{
			"stage1": {OK: true, Value: map[string]any{
				"verdict":           "manual_merge_candidate",
				"suggested_command": "wp pr merge 50 --repo acme/app",
			}},
		},
	}
	d2 := ResolvePrPostStage2(rec, verifyloop.StageResult{
		OK: true,
		Value: map[string]any{
			"verdict":         "RECLASSIFY_NUDGE",
			"critique":        "Not ready for manual merge; arm instead.",
			"refined_command": "wp pr merge 50 --repo acme/app",
		},
	}, 2)
	if d2.Bucket != BucketPendingCrossVerify || d2.Meta["suggestedCommand"] != "" {
		t.Fatalf("Stage 2 RECLASSIFY_NUDGE retained raw merge command: %+v", d2)
	}
	d3 := ResolvePrPostStage3(rec, verifyloop.StageResult{
		OK: true,
		Value: map[string]any{
			"verdict":           "DOWNGRADE_TO_NUDGE",
			"ci_tier_confirmed": "draft_green",
			"rationale":         "Downgrade to babysit nudge.",
			"final_command":     "wp pr merge 50 --when-ready --repo acme/app",
		},
	}, 2)
	if d3.Bucket != BucketNudgeVerified || d3.Meta["suggestedCommand"] != "wp pr merge 50 --when-ready --repo acme/app" {
		t.Fatalf("Stage 3 should keep --when-ready nudge command: %+v", d3)
	}

	// Hard-gate rejection: Stage 1 cannot override eligible=false.
	ineligRec := &verifyloop.ItemRecord{
		Key: "acme/app#51",
		Stage0: map[string]any{
			"manualMergeEligibility": map[string]any{"eligible": false, "hardBlockers": []string{"CI failed"}},
		},
	}
	d1 := ResolvePrPostStage1(ineligRec, verifyloop.StageResult{
		OK:    true,
		Value: map[string]any{"verdict": "manual_merge_candidate"},
	}, 2)
	if d1.Bucket != BucketEscalated {
		t.Fatalf("expected hard-gate escalation, got %+v", d1)
	}
}

func TestEndToEndPrFleetRunVerifyLoopAndQuotaGuard(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/pulls":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pulls": []map[string]any{
					{
						"id": 1001, "repo": "acme/app", "number": 10, "title": "Parent PR",
						"state": "open", "armed": true, "ci": "passed", "base_ref": "main", "head_ref": "feat-10",
						"head_sha": "1111111aaaaaaa", "opened_at": time.Now().Add(-3 * time.Hour).UTC().Format(time.RFC3339),
					},
					{
						"id": 1002, "repo": "acme/app", "number": 11, "title": "Child stacked PR",
						"state": "open", "armed": true, "ci": "pending", "base_ref": "feat-10", "head_ref": "feat-11",
						"head_sha": "2222222bbbbbbb", "opened_at": time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339),
						"merge_after": []map[string]any{{"repo": "acme/app", "number": 10, "state": "open"}},
					},
				},
			})
		case "/api/v1/usage/guard/live":
			// Live hold object without .active boolean (#7603.7)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hold": map[string]any{"rule": "week_pace", "reason": "pacing guard active", "since": "2027-01-01T10:00:00Z"},
			})
		case "/api/v1/pulls/1001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 1001, "repo": "acme/app", "number": 10, "title": "Parent PR",
				"state": "open", "armed": true, "ci": "passed", "base_ref": "main", "head_ref": "feat-10", "head_sha": "1111111aaaaaaa",
				"shipping": map[string]any{"mergeable": true, "checks": []map[string]any{{"name": "ci / backend", "state": "success"}}},
			})
		case "/api/v1/pulls/1002":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 1002, "repo": "acme/app", "number": 11, "title": "Child stacked PR",
				"state": "open", "armed": true, "ci": "pending", "base_ref": "feat-10", "head_ref": "feat-11", "head_sha": "2222222bbbbbbb",
				"merge_after": []map[string]any{{"repo": "acme/app", "number": 10, "state": "open"}},
				"shipping":    map[string]any{"mergeable": true, "checks": []map[string]any{{"name": "ci / backend", "state": "pending"}}},
			})
		case "/api/v1/pulls/1001/readiness":
			_ = json.NewEncoder(w).Encode(map[string]any{"ready": true, "reasons": []string{}})
		case "/api/v1/pulls/1002/readiness":
			_ = json.NewEncoder(w).Encode(map[string]any{"ready": false, "reasons": []string{"merges after #10"}})
		case "/api/v1/pulls/1001/todo", "/api/v1/pulls/1002/todo":
			_ = json.NewEncoder(w).Encode(map[string]any{"conflict": false, "checks": []any{}, "comments": []any{}, "findings": []any{}})
		case "/api/v1/pulls/1001/babysit", "/api/v1/pulls/1002/babysit":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": false, "state": "resting"})
		case "/api/v1/pulls/1001/overlaps", "/api/v1/pulls/1002/overlaps":
			_ = json.NewEncoder(w).Encode([]any{})
		case "/api/v1/pulls/1001/churn", "/api/v1/pulls/1002/churn":
			_ = json.NewEncoder(w).Encode(map[string]any{"hold_active": false})
		default:
			w.WriteHeader(404)
		}
	}))
	defer ts.Close()

	stateDir := t.TempDir()
	includeCwd := false
	cfg := verifyloop.BuildConfig(verifyloop.ConfigOptions{
		Adapter: "pr-fleet",
		AdapterOpts: verifyloop.AdapterOpts{
			Repos:          []string{"acme/app"},
			NoFetch:        true,
			IncludeCwdRepo: &includeCwd,
		},
		StateDir:     stateDir,
		ProjectsRoot: t.TempDir(),
		HostHome:     t.TempDir(),
		Env:          []string{"WAYPOINT_SERVER=" + ts.URL, "WAYPOINT_TOKEN=tok-test"},
		HTTPClient:   ts.Client(),
	})

	ad := New()
	res, err := verifyloop.RunVerifyLoop(context.Background(), verifyloop.RunLoopOptions{
		Config:     cfg,
		Adapter:    ad,
		Stage0Only: true,
		Log:        func(string) {},
	})
	if err != nil {
		t.Fatalf("RunVerifyLoop Stage0Only: %v", err)
	}
	if res.State.Items["acme/app#11"].Bucket != BucketStackedWaitingParent {
		t.Fatalf("expected child PR #11 short-circuited to stacked_waiting_parent, got %q", res.State.Items["acme/app#11"].Bucket)
	}

	// Verify fleet-snapshot.json, fleet-summary.json, and REPORT.md exist with quotaGuard.holdActive=true.
	snapBytes, err := os.ReadFile(filepath.Join(stateDir, "fleet-snapshot.json"))
	if err != nil {
		t.Fatalf("missing fleet-snapshot.json: %v", err)
	}
	var snap FleetSnapshot
	if err := json.Unmarshal(snapBytes, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.QuotaGuard == nil || !snap.QuotaGuard.HoldActive || snap.QuotaGuard.HoldRule != "week_pace" {
		t.Fatalf("expected quotaGuard live hold active, got %+v", snap.QuotaGuard)
	}

	sumBytes, err := os.ReadFile(filepath.Join(stateDir, "fleet-summary.json"))
	if err != nil {
		t.Fatalf("missing fleet-summary.json: %v", err)
	}
	if !strings.Contains(string(sumBytes), `"adapter": "pr-fleet"`) {
		t.Fatalf("unexpected fleet-summary.json: %s", string(sumBytes))
	}
	repBytes, err := os.ReadFile(filepath.Join(stateDir, "REPORT.md"))
	if err != nil || !strings.Contains(string(repBytes), "NEVER") || !strings.Contains(string(repBytes), "acme/app#10") {
		t.Fatalf("unexpected REPORT.md: err=%v len=%d", err, len(repBytes))
	}
}
