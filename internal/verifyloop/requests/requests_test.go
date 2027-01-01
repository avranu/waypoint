package requests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/verifyloop"
)

func TestExtractReferencesNormalizeAndStage0Rules(t *testing.T) {
	text := `Check https://git.example.test/acme/app/pulls/12, https://github.com/robin/juno/pull/34, https://gitlab.example.test/org/svc/-/merge_requests/56, PR #78, APP-99, and WP-ADR183.`
	refs := ExtractReferences(text, "APP")
	if len(refs.PRs) != 4 || len(refs.Issues) != 1 || refs.Issues[0] != "APP-99" || len(refs.ADRs) != 1 || refs.ADRs[0] != "ADR183" {
		t.Fatalf("unexpected extracted refs: %+v", refs)
	}

	// NormalizeIssuePayload maps nested Relation.issue.{key,title} and forge_mentions.
	iss := NormalizeIssuePayload(map[string]any{
		"key":            "APP-10",
		"title":          "Migrate worker",
		"status":         map[string]any{"name": "Done", "category": "done"},
		"child_count":    3,
		"child_done":     2,
		"relations":      []any{map[string]any{"kind": "blocks", "issue": map[string]any{"key": "APP-11", "title": "Follow-up"}}},
		"forge_mentions": []any{map[string]any{"repo": "acme/app", "number": 42, "state": "merged"}},
	}, "APP-10")
	if iss["childProgress"] != "2/3" || len(mapSliceField(iss, "relations")) != 1 || mapSliceField(iss, "relations")[0]["key"] != "APP-11" {
		t.Fatalf("unexpected normalized issue: %+v", iss)
	}

	// NormalizeRequestDetail flags bodyTruncated when body > MaxBodyChars (#7580.1).
	longBody := strings.Repeat("x", MaxBodyChars+50)
	det := NormalizeRequestDetail(map[string]any{"ref": "APP:R-1", "body": longBody, "state": "open"}, map[string]any{"key": "APP:R-1"})
	if trunc, _ := det["bodyTruncated"].(bool); !trunc || len(verifyloop.AnyString(det["body"])) != MaxBodyChars {
		t.Fatalf("expected bodyTruncated=true with capped length, got %v len=%d", det["bodyTruncated"], len(verifyloop.AnyString(det["body"])))
	}

	// Rule 1: Stall nag whose cited PRs are merged.
	n1 := 1
	r1 := EvaluateDeterministicRequestRules(RuleEvalInput{
		Request:           map[string]any{"key": "APP:R-1", "title": "Nothing is merging into acme/app main", "body": "PR #12"},
		LinkedPRs:         []map[string]any{{"repo": "acme/app", "number": 12, "state": "merged"}},
		TotalExtractedPRs: &n1,
	})
	if r1["ruleId"] != "rule1_stall_nag" || r1["bucket"] != BucketDeterministicDismiss {
		t.Fatalf("expected rule1_stall_nag, got %+v", r1)
	}

	// Rule 2: PR #12 must NOT match #120 in title, and ops/deploy tasks are NEVER auto-dismissed.
	r2Neg := EvaluateDeterministicRequestRules(RuleEvalInput{
		Request:           map[string]any{"key": "APP:R-2", "title": "Merge PR #120", "body": "review and merge"},
		LinkedPRs:         []map[string]any{{"repo": "acme/app", "number": 12, "state": "merged"}},
		TotalExtractedPRs: &n1,
	})
	if sc, _ := r2Neg["shortCircuit"].(bool); sc {
		t.Fatalf("#12 falsely matched #120: %+v", r2Neg)
	}
	r2Ops := EvaluateDeterministicRequestRules(RuleEvalInput{
		Request:           map[string]any{"key": "APP:R-3", "title": "Deploy after PR #12 merges", "body": "rotate secret"},
		LinkedPRs:         []map[string]any{{"repo": "acme/app", "number": 12, "state": "merged"}},
		TotalExtractedPRs: &n1,
	})
	if sc, _ := r2Ops["shortCircuit"].(bool); sc {
		t.Fatalf("post-merge ops task should not auto-dismiss: %+v", r2Ops)
	}

	// Safety screen blocking (pending/flagged/stale/adverse) blocks ALL Stage 0 rules.
	for _, req := range []map[string]any{
		{"key": "APP:R-4", "title": "Nothing is merging into acme/app main", "safety": map[string]any{"verdict": "pending"}},
		{"key": "APP:R-5", "title": "Nothing is merging into acme/app main", "safety": map[string]any{"verdict": "clear", "current": false}},
		{"key": "APP:R-6", "title": "Nothing is merging into acme/app main", "adversarialReview": map[string]any{"verdict": "concerns"}},
	} {
		res := EvaluateDeterministicRequestRules(RuleEvalInput{
			Request:           req,
			LinkedPRs:         []map[string]any{{"repo": "acme/app", "number": 12, "state": "merged"}},
			TotalExtractedPRs: &n1,
		})
		if sc, _ := res["shortCircuit"].(bool); sc {
			t.Errorf("safety-blocked request %s should not short-circuit: %+v", req["key"], res)
		}
	}

	// Rule 3: exact duplicate fires on empty payloads, refuses truncated body or non-empty cells.
	r3Pos := EvaluateDeterministicRequestRules(RuleEvalInput{
		Request: map[string]any{"key": "APP:R-10", "project": "APP", "kind": "question", "title": "Same Q", "body": "Same body", "createdAt": "2027-01-01T00:00:00Z"},
		OpenRequests: []map[string]any{
			{"key": "APP:R-11", "project": "APP", "kind": "question", "title": "Same Q", "body": "Same body", "createdAt": "2027-01-01T01:00:00Z"},
		},
	})
	if r3Pos["ruleId"] != "rule3_exact_duplicate" || r3Pos["duplicateOf"] != "APP:R-11" {
		t.Fatalf("expected rule3_exact_duplicate, got %+v", r3Pos)
	}
	r3Trunc := EvaluateDeterministicRequestRules(RuleEvalInput{
		Request: map[string]any{"key": "APP:R-10", "project": "APP", "kind": "question", "title": "Same Q", "body": "Same body", "bodyTruncated": true, "createdAt": "2027-01-01T00:00:00Z"},
		OpenRequests: []map[string]any{
			{"key": "APP:R-11", "project": "APP", "kind": "question", "title": "Same Q", "body": "Same body", "createdAt": "2027-01-01T01:00:00Z"},
		},
	})
	if sc, _ := r3Trunc["shortCircuit"].(bool); sc {
		t.Fatalf("truncated body should not auto-dedupe: %+v", r3Trunc)
	}

	// Rule 4 (origin canceled) & Rule 5 (sole linked issue canceled).
	r4 := EvaluateDeterministicRequestRules(RuleEvalInput{
		Request:    map[string]any{"key": "APP:R-12", "title": "Need decision"},
		OriginTask: map[string]any{"key": "APP-5", "status": "Canceled", "category": "canceled"},
	})
	if r4["ruleId"] != "rule4_origin_canceled" {
		t.Fatalf("expected rule4_origin_canceled, got %+v", r4)
	}
	r5 := EvaluateDeterministicRequestRules(RuleEvalInput{
		Request:              map[string]any{"key": "APP:R-13", "title": "Follow-up on APP-6"},
		LinkedIssues:         []map[string]any{{"key": "APP-6", "status": "Won't Do", "category": "canceled"}},
		TotalExtractedIssues: &n1,
	})
	if r5["ruleId"] != "rule5_linked_issue_canceled" {
		t.Fatalf("expected rule5_linked_issue_canceled, got %+v", r5)
	}
}

func TestGroundingAndMonotonicSafetyGate(t *testing.T) {
	repoDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hi"), 0o600)
	rec := &verifyloop.ItemRecord{
		Key: "APP:R-1",
		Stage0: map[string]any{
			"request": map[string]any{
				"safety": map[string]any{"verdict": "flagged", "current": true},
			},
			"linkedPRs":     []map[string]any{{"repo": "acme/app", "number": 1}},
			"linkedIssues":  []map[string]any{{"key": "APP-1"}},
			"readOnlyRepos": []string{repoDir},
		},
	}

	// Boundary checks: #199 must NOT match #1, APP-12 must NOT match APP-1, traversal rejected.
	for _, badSrc := range []string{"PR #199", "APP-12", "../etc/hosts"} {
		err := ValidateRequestGrounding(map[string]any{
			"evidence": []verifyloop.EvidenceItem{{Source: badSrc, Detail: "some fabricated detail"}},
		}, rec)
		if err == nil {
			t.Errorf("expected ungrounded rejection for %q", badSrc)
		}
	}
	if err := ValidateRequestGrounding(map[string]any{
		"evidence": []verifyloop.EvidenceItem{
			{Source: "PR #1", Detail: "verified real PR"},
			{Source: "README.md", Detail: "verified mounted repo file"},
		},
	}, rec); err != nil {
		t.Fatalf("expected grounded citations to pass: %v", err)
	}

	// Monotonic safety gate (#7528.8): on server-flagged STALE dismissal,
	// acknowledging flagged_needs_guards is allowed just like safe; only unknown blocks.
	s1Stale := map[string]any{"verdict": "propose_dismiss", "reason_code": "stale_merged_or_closed", "summary": "PR already merged."}
	if gate := EvaluateSafetyDismissGate(rec, s1Stale, "flagged_needs_guards", "Stage 2"); gate != nil {
		t.Fatalf("stale flagged dismissal should allow flagged_needs_guards, got %+v", gate)
	}
	if gate := EvaluateSafetyDismissGate(rec, s1Stale, "unknown", "Stage 2"); gate == nil || gate.Bucket != BucketEscalated {
		t.Fatalf("stale flagged dismissal with unknown should escalate, got %+v", gate)
	}

	// Incomplete server safety ALWAYS blocks ESCALATED at every stage.
	recIncomplete := &verifyloop.ItemRecord{
		Key: "APP:R-2",
		Stage0: map[string]any{
			"request": map[string]any{"safety": map[string]any{"verdict": "pending", "current": true}},
		},
	}
	if gate := EvaluateSafetyDismissGate(recIncomplete, s1Stale, "safe", "Stage 1"); gate == nil || gate.Bucket != BucketEscalated {
		t.Fatalf("incomplete safety must always escalate: %+v", gate)
	}
}

func TestPreflightAndApplyActionFailClosedGuards(t *testing.T) {
	var liveReq map[string]any
	var livePR map[string]any
	var liveOrigin map[string]any
	var mePayload map[string]any
	var decideCalls int

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/me":
			_ = json.NewEncoder(w).Encode(mePayload)
		case r.URL.Path == "/api/v1/requests" && r.URL.Query().Get("limit") == "1":
			_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{liveReq}})
		case r.URL.Path == "/api/v1/requests/APP:R-1" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(liveReq)
		case r.URL.Path == "/api/v1/requests/APP:R-1/decide" && r.Method == http.MethodPost:
			decideCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "dismissed"})
		case r.URL.Path == "/api/v1/pulls":
			_ = json.NewEncoder(w).Encode(map[string]any{"pulls": []any{livePR}})
		case r.URL.Path == "/api/v1/issues/APP-5":
			_ = json.NewEncoder(w).Encode(liveOrigin)
		default:
			w.WriteHeader(404)
		}
	}))
	defer ts.Close()

	cfg := verifyloop.BuildConfig(verifyloop.ConfigOptions{
		Adapter:    "waypoint-requests",
		StateDir:   t.TempDir(),
		HostHome:   t.TempDir(),
		Env:        []string{"WAYPOINT_SERVER=" + ts.URL, "WAYPOINT_TOKEN=tok-person"},
		HTTPClient: ts.Client(),
	})

	ad := New()
	resetFixtures := func() *verifyloop.ItemRecord {
		mePayload = map[string]any{"actor": "person"}
		liveReq = map[string]any{
			"state":      "open",
			"can_decide": true,
			"updated_at": "2027-01-01T10:00:00Z",
			"safety":     map[string]any{"verdict": "clear", "current": true},
		}
		livePR = map[string]any{"id": 1, "repo": "acme/app", "number": 12, "state": "merged", "merged_at": "2027-01-01T09:00:00Z"}
		liveOrigin = map[string]any{"key": "APP-5", "status": map[string]any{"name": "Canceled", "category": "canceled"}}
		return &verifyloop.ItemRecord{
			Key:         "APP:R-1",
			Project:     "APP",
			Bucket:      BucketDeterministicDismiss,
			FinalReason: "PR #12 already merged",
			Stage0: map[string]any{
				"request": map[string]any{
					"updatedAt": "2027-01-01T10:00:00Z",
					"safety":    map[string]any{"verdict": "clear", "current": true},
					"issue":     map[string]any{"key": "APP-5"},
				},
				"originTask": map[string]any{"key": "APP-5", "status": "Canceled", "category": "canceled"},
				"linkedPRs":  []map[string]any{{"repo": "acme/app", "number": 12, "state": "merged"}},
			},
			Meta: map[string]any{"dismissMessage": "Stale: acme/app#12 merged."},
		}
	}

	// Preflight aborts when restricted token has can_decide=false (#7528.7).
	resetFixtures()
	mePayload = map[string]any{"token": map[string]any{"permissions": []string{"issues:read"}}}
	liveReq["can_decide"] = false
	if pre := ad.PreflightApply(context.Background(), cfg, nil); pre.OK {
		t.Fatal("expected preflight failure on restricted token with can_decide=false")
	}

	// Happy path POST /decide.
	rec := resetFixtures()
	res := ad.ApplyAction(context.Background(), rec, cfg)
	if !res.OK || res.NextBucket != BucketAppliedDismiss || decideCalls != 1 {
		t.Fatalf("expected happy-path dismiss, got %+v calls=%d", res, decideCalls)
	}

	// Already closed externally returns NoSideEffect=true (#7580.2).
	rec = resetFixtures()
	liveReq["state"] = "dismissed"
	res = ad.ApplyAction(context.Background(), rec, cfg)
	if !res.OK || !res.NoSideEffect || res.NextBucket != verifyloop.BucketClosedExternal {
		t.Fatalf("expected NoSideEffect closed_external, got %+v", res)
	}

	// Fail-closed TOCTOU / safety / motivating-entity guards.
	guards := map[string]func(*verifyloop.ItemRecord){
		"can_decide false":   func(_ *verifyloop.ItemRecord) { liveReq["can_decide"] = false },
		"updated_at changed": func(_ *verifyloop.ItemRecord) { liveReq["updated_at"] = "2027-01-01T11:00:00Z" },
		"safety verdict shift": func(_ *verifyloop.ItemRecord) {
			liveReq["safety"] = map[string]any{"verdict": "flagged", "current": true}
		},
		"safety stale": func(_ *verifyloop.ItemRecord) {
			liveReq["safety"] = map[string]any{"verdict": "clear", "current": false}
		},
		"adversarial concerns": func(_ *verifyloop.ItemRecord) { liveReq["adversarial_review"] = map[string]any{"verdict": "concerns"} },
		"motivating PR open": func(_ *verifyloop.ItemRecord) {
			livePR = map[string]any{"id": 1, "repo": "acme/app", "number": 12, "state": "open"}
		},
		"origin task reopened": func(_ *verifyloop.ItemRecord) {
			liveOrigin = map[string]any{"key": "APP-5", "status": map[string]any{"name": "In Progress", "category": "in_progress"}}
		},
		"unverified active origin": func(r *verifyloop.ItemRecord) {
			r.Stage0["originTask"] = nil
			liveOrigin = map[string]any{"key": "APP-5", "status": map[string]any{"name": "To Do", "category": "todo"}}
		},
	}
	for name, mutate := range guards {
		r := resetFixtures()
		mutate(r)
		got := ad.ApplyAction(context.Background(), r, cfg)
		if got.OK || !got.Skipped {
			t.Errorf("%s: expected Skipped fail-closed, got %+v", name, got)
		}
	}

	// FormatApplyScript invokes native wp request triage (no Node.js).
	st := verifyloop.CreateInitialState("waypoint-requests")
	sh := ad.FormatApplyScript(st, cfg)
	if !strings.Contains(sh, "request triage") || strings.Contains(sh, "cli.mjs") {
		t.Fatalf("unexpected apply script: %s", sh)
	}
}
