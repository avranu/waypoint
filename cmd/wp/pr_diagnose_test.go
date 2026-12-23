package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

type churnThreadForge struct {
	*noteForge
	threads []core.ReviewThread
}

func (f *churnThreadForge) ReviewThreads(context.Context, *core.Forge, string, int) ([]core.ReviewThread, error) {
	return f.threads, nil
}

func (f *churnThreadForge) ReplyToThread(context.Context, *core.Forge, string, *core.ForgePR, core.ReviewThread, string) (string, error) {
	return "r1", nil
}

func (f *churnThreadForge) ResolveThread(context.Context, *core.Forge, string, *core.ForgePR, core.ReviewThread) error {
	return nil
}

func (f *churnThreadForge) UnresolveThread(context.Context, *core.Forge, string, *core.ForgePR, core.ReviewThread) error {
	return nil
}

func (f *churnThreadForge) CommentReactions(context.Context, *core.Forge, string, int, string) ([]core.Reaction, error) {
	return nil, nil
}

// WP-2232 / WP-ADR170: CLI end-to-end test for wp pr todo, wp pr status, and
// wp pr diagnose under a deterministic PR churn hold.
func TestCLIPRChurnHoldAndDiagnose(t *testing.T) {
	e := newEnv(t)
	me := e.login()
	base := time.Now().Add(-time.Hour)
	fg := &churnThreadForge{
		noteForge: &noteForge{},
		threads: []core.ReviewThread{
			{ID: "t1", Path: "internal/extract.go", Line: 20, Comments: []core.ThreadComment{{ID: "901", Author: "llm-review", SHA: "aaa0001", Body: "prose regex missed variant 1", At: base.Add(5 * time.Minute)}}},
			{ID: "t2", Path: "internal/extract.go", Line: 21, Comments: []core.ThreadComment{{ID: "902", Author: "llm-review", SHA: "aaa0002", Body: "prose regex missed variant 2", At: base.Add(10 * time.Minute)}}},
			{ID: "t3", Path: "internal/extract.go", Line: 22, Comments: []core.ThreadComment{{ID: "903", Author: "llm-review", SHA: "aaa0003", Body: "prose regex missed variant 3", At: base.Add(15 * time.Minute)}}},
			{ID: "t4", Path: "internal/extract.go", Line: 23, Comments: []core.ThreadComment{{ID: "904", Author: "llm-review", SHA: "aaa0004", Body: "prose regex missed variant 4", At: base.Add(20 * time.Minute)}}},
		},
	}
	e.svc.Forges = fg
	prRepo(t, e, me)
	gitRepo(t, "git@git.example.com:robin/waypoint.git")

	// 1. wp pr todo <N> syncs inline threads and prints CHURN HOLD banner at top.
	todoOut := e.wp("pr", "todo", "3")
	if !strings.Contains(todoOut, "CHURN HOLD — ARCHITECTURAL DIAGNOSIS REQUIRED") || !strings.Contains(todoOut, "internal/extract.go") {
		t.Fatalf("wp pr todo missing CHURN HOLD banner:\n%s", todoOut)
	}

	// 2. wp pr status <N> --json reports hold_active and text prints the banner.
	loadPR := func() prDetail {
		t.Helper()
		var d prDetail
		if err := json.Unmarshal([]byte(e.wp("pr", "status", "3", "--json")), &d); err != nil {
			t.Fatalf("pr status --json: %v", err)
		}
		return d
	}
	if d := loadPR(); d.Churn == nil || !d.Churn.HoldActive {
		t.Fatalf("expected churn hold active before diagnose: %+v", d.Churn)
	}
	statusOut := e.wp("pr", "status", "3")
	if !strings.Contains(statusOut, "internal/extract.go") {
		t.Fatalf("wp pr status missing file:\n%s", statusOut)
	}

	// Missing --verdict fails with usage exit code 2.
	if out, code := e.run("pr", "diagnose", "3", "-m", "reason"); code != 2 || !strings.Contains(out, "--verdict") {
		t.Fatalf("missing --verdict: code=%d out=%q", code, out)
	}

	// 3. wp pr diagnose <N> records verdict and lifts hold.
	e.wp("pr", "diagnose", "3", "--verdict", "rearchitect", "-m", "Replace regex-on-prose with structured JSON schema\x1b]0;owned\x07\u202e")

	// 4. Subsequent wp pr status <N> --json shows hold cleared and diagnosis recorded.
	after := loadPR()
	if after.Churn == nil || after.Churn.HoldActive {
		t.Fatalf("expected churn hold cleared after wp pr diagnose: %+v", after.Churn)
	}
	if after.Churn.LatestDiagnosis == nil || after.Churn.LatestDiagnosis.Verdict != "rearchitect" {
		t.Fatalf("expected recorded diagnosis verdict rearchitect: %+v", after.Churn.LatestDiagnosis)
	}
	statusAfter := e.wp("pr", "status", "3")
	if !strings.Contains(statusAfter, "structured JSON schema]0;owned\n") || strings.ContainsAny(statusAfter, "\x1b\x07\u202e") {
		t.Fatalf("wp pr status printed the diagnosis's control characters (c9143):\n%q", statusAfter)
	}
}
