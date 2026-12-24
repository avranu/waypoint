package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

// 5525.6: People must be able to inspect, check, and dismiss PR overlap holds
// from the CLI (`wp pr overlaps`, `wp pr overlaps check`, `wp pr overlaps dismiss`),
// while an agent is refused a hold it has no evidence for (WP-2770): this forge
// has no diffs to compare.
func TestCLIPROverlapsListCheckAndDismiss(t *testing.T) {
	e := newEnv(t)
	me := e.login()
	e.svc.Forges = &noteForge{}
	prRepo(t, e, me)
	gitRepo(t, "git@git.example.com:robin/waypoint.git")

	ctx := context.Background()
	forges, err := e.svc.ListForges(ctx, me)
	if err != nil || len(forges) == 0 {
		t.Fatalf("ListForges: %v (len=%d)", err, len(forges))
	}
	f := forges[0]

	// Create two issues with an explicit follows relation and link them to PR #3 and PR #4.
	projs, err := e.svc.ListProjects(ctx, me, false)
	if err != nil || len(projs) == 0 {
		t.Fatalf("ListProjects: %v (len=%d)", err, len(projs))
	}
	projKey := projs[0].Key
	issA, err := e.svc.CreateIssue(ctx, me, core.IssueInput{Project: projKey, Type: "task", Title: "Base feature"})
	if err != nil {
		t.Fatalf("CreateIssue A: %v", err)
	}
	issB, err := e.svc.CreateIssue(ctx, me, core.IssueInput{Project: projKey, Type: "task", Title: "Dependent feature"})
	if err != nil {
		t.Fatalf("CreateIssue B: %v", err)
	}
	if err := e.svc.AddRelation(ctx, me, issB.Key, "follows", issA.Key); err != nil {
		t.Fatalf("AddRelation: %v", err)
	}

	// Deliver PR #4 on the same base branch as PR #3, referencing issB; link issA to #3.
	payload, _ := json.Marshal(map[string]any{
		"action":     "opened",
		"repository": map[string]any{"full_name": "robin/waypoint"},
		"pull_request": map[string]any{
			"number":   4,
			"title":    issB.Key + ": Change 4",
			"body":     "Implements " + issB.Key + "\n\nGenerated with [Claude Code](https://claude.com/claude-code)",
			"state":    "open",
			"html_url": "https://git.example.com/robin/waypoint/pulls/4",
			"user":     map[string]string{"login": "robin"},
			"head":     map[string]string{"ref": "b4", "sha": "def4564abc"},
			"base":     map[string]string{"ref": "main"},
		},
	})
	secret, _ := e.svc.ForgeSecret(ctx, me, f.ID)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	h := http.Header{}
	h.Set("X-Forgejo-Event", "pull_request")
	h.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	if err := e.svc.HandleForgeWebhook(ctx, f.ID, h, payload); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()

	// Link issA to PR #3 and issB to PR #4 via CLI so explicit follows relation is active.
	e.wp("pr", "link", "3", issA.Key)
	e.wp("pr", "link", "4", issB.Key)
	e.svc.Wait()

	// 1. wp pr overlaps check 3 and wp pr overlaps 3 list the detected overlap.
	checkOut := e.wp("pr", "overlaps", "check", "3")
	if !strings.Contains(checkOut, "#4") || !strings.Contains(checkOut, "severity=medium") {
		t.Fatalf("wp pr overlaps check 3 unexpected output:\n%s", checkOut)
	}
	listOut := e.wp("pr", "overlaps", "3")
	if !strings.Contains(listOut, "#4") || !strings.Contains(listOut, "#1") {
		t.Fatalf("wp pr overlaps 3 unexpected output:\n%s", listOut)
	}

	// 2. An agent cannot dismiss it without a readable diff.
	if errOut, code := e.run("pr", "overlaps", "dismiss", "1", "-m", "agent bypass"); code == 0 ||
		!strings.Contains(errOut, "can't be read") || !strings.Contains(errOut, "wp pr overlaps check 3") {
		t.Fatalf("expected agent dismiss to fail, got code=%d out=%q", code, errOut)
	}

	// 3. Direct person token clears the overlap via `wp pr overlaps dismiss`.
	humanTok, _, err := e.svc.CreateToken(ctx, me, core.TokenSpec{Name: "human"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAYPOINT_TOKEN", humanTok)
	t.Setenv("WAYPOINT_AGENT", "none")
	disOut := e.wp("pr", "overlaps", "dismiss", "1", "-m", "verified manually")
	if !strings.Contains(disOut, "Dismissed PR overlap #1") {
		t.Fatalf("wp pr overlaps dismiss unexpected output:\n%s", disOut)
	}

	got, err := e.svc.GetPROverlap(ctx, me, 1)
	if err != nil {
		t.Fatalf("GetPROverlap: %v", err)
	}
	if got.Status != core.PROverlapStatusDismissed {
		t.Fatalf("overlap status after CLI dismiss = %q, want dismissed", got.Status)
	}
}

// The list says how to clear a hold, and who may.
func TestPROverlapsListSaysWhoCanClearAHold(t *testing.T) {
	assess := proverlap.Record{ID: 7, LowPRNumber: 3, HighPRNumber: 4, Status: proverlap.StatusQueued, Stage: proverlap.StageAssess}
	with := func(change func(*proverlap.Record)) *proverlap.Record {
		r := assess
		change(&r)
		return &r
	}
	for name, tc := range map[string]struct {
		rec  *proverlap.Record
		want string
	}{
		"routine":   {&assess, "clear hold (a person or an agent): wp pr overlaps dismiss 7"},
		"detected":  {with(func(r *proverlap.Record) { r.Status = proverlap.StatusDetected }), "clear hold (a person or an agent): wp pr overlaps dismiss 7"},
		"escalated": {with(func(r *proverlap.Record) { r.Status = proverlap.StatusNeedsPerson }), "clear hold (a person): wp pr overlaps dismiss 7"},
		"conflict":  {with(func(r *proverlap.Record) { r.ConflictFiles = []string{"a.go"} }), ""},
		"stage 2":   {with(func(r *proverlap.Record) { r.Status, r.Stage = proverlap.StatusApplying, proverlap.StageApply }), ""},
		"decided":   {with(func(r *proverlap.Record) { r.Status = proverlap.StatusResolved }), ""},
	} {
		out := formatPROverlaps(&prDetail{Number: 3, Repo: "robin/waypoint"}, []*proverlap.Record{tc.rec})
		if tc.want == "" && strings.Contains(out, "clear hold") || !strings.Contains(out, tc.want) {
			t.Errorf("%s: want %q in:\n%s", name, tc.want, out)
		}
	}
}
