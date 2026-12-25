package core

import (
	"fmt"
	"strings"
	"testing"
)

func TestWatchingWaitReason(t *testing.T) {
	cases := []struct {
		name    string
		pr      *PullRequest
		reasons []string
		want    string
	}{
		{
			name:    "empty reasons",
			pr:      &PullRequest{BaseRef: "main", WipAuto: true},
			reasons: nil,
			want:    "",
		},
		{
			name:    "wip_auto draft skips draft and behind for real blocker",
			pr:      &PullRequest{BaseRef: "main", WipAuto: true},
			reasons: []string{reasonDraft, reasonBehind("main"), "waiting for PR overlap reconciliation with #42"},
			want:    "waiting for PR overlap reconciliation with #42",
		},
		{
			name:    "wip_auto draft with only draft falls back to draft",
			pr:      &PullRequest{BaseRef: "main", WipAuto: true},
			reasons: []string{reasonDraft},
			want:    reasonDraft,
		},
		{
			name:    "wip_auto draft with only draft and behind falls back to first reason",
			pr:      &PullRequest{BaseRef: "main", WipAuto: true},
			reasons: []string{reasonDraft, reasonBehind("main")},
			want:    reasonDraft,
		},
		{
			name:    "manual draft keeps draft as real blocker",
			pr:      &PullRequest{BaseRef: "main", WipAuto: false},
			reasons: []string{reasonDraft, reasonBehind("main"), "waiting for PR overlap reconciliation with #42"},
			want:    reasonDraft,
		},
		{
			name:    "open PR skips behind for real blocker",
			pr:      &PullRequest{BaseRef: "main", State: "open", WipAuto: false},
			reasons: []string{reasonBehind("main"), "waiting for footprint audit"},
			want:    "waiting for footprint audit",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := watchingWaitReason(tc.pr, tc.reasons); got != tc.want {
				t.Fatalf("watchingWaitReason() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestBabysitWatchingSurfacesRealBlocker proves that an armed wip_auto draft PR
// held by an active PR overlap reconciliation surfaces the overlap hold instead
// of "still a draft", while a manual non-wip_auto draft PR still surfaces
// "still a draft" (WP-2658).
func TestBabysitWatchingSurfacesRealBlocker(t *testing.T) {
	t.Run("armed wip_auto draft surfaces overlap hold", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()

		diff := "diff --git a/internal/waitr.go b/internal/waitr.go\n--- a/internal/waitr.go\n+++ b/internal/waitr.go\n@@ -1,2 +1,3 @@\n+func waitr() {}\n"
		setOverlapDiff(be, "901aaa", diff)
		setOverlapDiff(be, "902bbb", diff)
		for _, p := range []ForgePR{
			{Number: 901, Title: "PR 901", HeadRef: "feat-901", HeadSHA: "901aaa", State: "draft"},
			{Number: 902, Title: "PR 902", HeadRef: "feat-902", HeadSHA: "902bbb", State: "open"},
		} {
			p.Author, p.BaseRef, p.HeadRepo = "claude", "main", "me/app"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		if len(overlapReconcileJobs(t, be)) != 1 {
			t.Fatal("expected active overlap reconciliation job on #901/#902")
		}

		pr := be.pr(901)
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET state = 'draft', wip_auto = 1, armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
			be.s.nowMS(), be.admin.User.ID, pr.ID))
		be.ci("901aaa", CheckSuccess)
		be.s.Wait()
		be.drain()

		if b0, _ := be.s.activeBabysit(be.ctx, be.s.db.R, pr.ID); b0 == nil {
			now := be.s.nowMS()
			be.exec(fmt.Sprintf(`INSERT INTO babysits(pr_id, owner_id, state, head_sha, created_at, updated_at)
				VALUES (%d, %d, '%s', '%s', %d, %d)`, pr.ID, be.admin.User.ID, BabysitWatching, pr.HeadSHA, now, now))
		}

		// Confirm readiness reports both "still a draft" and the overlap hold.
		pr = be.pr(901)
		rd, err := be.s.readiness(be.ctx, pr)
		if err != nil {
			t.Fatalf("readiness: %v", err)
		}
		if len(rd.Reasons) < 2 || rd.Reasons[0] != reasonDraft {
			t.Fatalf("expected readiness reasons starting with %q plus overlap hold, got %v", reasonDraft, rd.Reasons)
		}
		hasOverlap := false
		for _, r := range rd.Reasons {
			if strings.Contains(r, "waiting for PR overlap reconciliation") {
				hasOverlap = true
			}
		}
		if !hasOverlap {
			t.Fatalf("expected overlap reconciliation hold in readiness reasons, got %v", rd.Reasons)
		}

		be.s.babysitStep(be.ctx, pr.ID, false)

		b := be.babysitOf(901)
		if b.State != BabysitWatching {
			t.Fatalf("babysit state = %q, want %q (wait=%q)", b.State, BabysitWatching, b.Wait)
		}
		if !strings.Contains(b.Wait, "waiting for PR overlap reconciliation") {
			t.Fatalf("babysit wait = %q, want it to contain %q", b.Wait, "waiting for PR overlap reconciliation")
		}
		if strings.Contains(b.Wait, reasonDraft) {
			t.Fatalf("babysit wait = %q, must not report %q", b.Wait, reasonDraft)
		}
	})

	t.Run("manual draft still reports still a draft", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()

		diff := "diff --git a/internal/waitm.go b/internal/waitm.go\n--- a/internal/waitm.go\n+++ b/internal/waitm.go\n@@ -1,2 +1,3 @@\n+func waitm() {}\n"
		setOverlapDiff(be, "903aaa", diff)
		setOverlapDiff(be, "904bbb", diff)
		for _, p := range []ForgePR{
			{Number: 903, Title: "PR 903", HeadRef: "feat-903", HeadSHA: "903aaa", State: "draft"},
			{Number: 904, Title: "PR 904", HeadRef: "feat-904", HeadSHA: "904bbb", State: "open"},
		} {
			p.Author, p.BaseRef, p.HeadRepo = "claude", "main", "me/app"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		if len(overlapReconcileJobs(t, be)) != 1 {
			t.Fatal("expected active overlap reconciliation job on #903/#904")
		}

		pr := be.pr(903)
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET state = 'draft', wip_auto = 0, armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
			be.s.nowMS(), be.admin.User.ID, pr.ID))
		be.ci("903aaa", CheckSuccess)
		be.s.Wait()
		be.drain()

		if b0, _ := be.s.activeBabysit(be.ctx, be.s.db.R, pr.ID); b0 == nil {
			now := be.s.nowMS()
			be.exec(fmt.Sprintf(`INSERT INTO babysits(pr_id, owner_id, state, head_sha, created_at, updated_at)
				VALUES (%d, %d, '%s', '%s', %d, %d)`, pr.ID, be.admin.User.ID, BabysitWatching, pr.HeadSHA, now, now))
		}

		pr = be.pr(903)
		rd, err := be.s.readiness(be.ctx, pr)
		if err != nil {
			t.Fatalf("readiness: %v", err)
		}
		if len(rd.Reasons) < 2 || rd.Reasons[0] != reasonDraft {
			t.Fatalf("expected readiness reasons starting with %q plus overlap hold, got %v", reasonDraft, rd.Reasons)
		}

		be.s.babysitStep(be.ctx, pr.ID, false)

		b := be.babysitOf(903)
		if b.State != BabysitNeedsPerson {
			t.Fatalf("babysit state = %q, want %q for manual non-wip_auto draft (wait=%q)", b.State, BabysitNeedsPerson, b.Wait)
		}
		if b.Wait != reasonDraft {
			t.Fatalf("babysit wait = %q, want %q for manual non-wip_auto draft", b.Wait, reasonDraft)
		}
	})
}
