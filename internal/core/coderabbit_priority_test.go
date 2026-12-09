package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func codeRabbitTemplate(t *testing.T) *AutomationTemplate {
	t.Helper()
	for i := range AutomationTemplates {
		if AutomationTemplates[i].Name == "Ask CodeRabbit to review" {
			return &AutomationTemplates[i]
		}
	}
	t.Fatal("Ask CodeRabbit to review template not found")
	return nil
}

func codeRabbitAsksFor(pe *prEnv, num int) int {
	suf := fmt.Sprintf("|%d|%s", num, askCodeRabbit)
	n := 0
	for _, p := range pe.posted() {
		if strings.HasSuffix(p, suf) {
			n++
		}
	}
	return n
}

func makeDiffLines(additions int) string {
	var b strings.Builder
	b.WriteString("diff --git a/big.go b/big.go\n--- a/big.go\n+++ b/big.go\n@@ -1,1 +1,")
	fmt.Fprintf(&b, "%d @@\n", additions+1)
	b.WriteString(" package app\n")
	for i := 0; i < additions; i++ {
		fmt.Fprintf(&b, "+var v%d = %d\n", i, i)
	}
	return b.String()
}

// WP-2288: when CodeRabbit quota has headroom, every eligible PR (both small
// and large) gets its single review immediately on open.
func TestCodeRabbitAmpleQuotaCoversAllPRs(t *testing.T) {
	pe := newPREnv(t, "github")
	tpl := codeRabbitTemplate(t)
	pe.onlyRule(tpl.Name, tpl.Rule)

	pe.prHook("opened", ForgePR{
		Number: 1, Title: "Small fix", Author: "sam", HeadRef: "s1", HeadSHA: "aaa111", State: "open",
		Additions: ptr(8), Deletions: ptr(4), ChangedFiles: ptr(1),
	}, sampleDiff, nil)
	pe.prHook("opened", ForgePR{
		Number: 2, Title: "Big feature", Author: "sam", HeadRef: "b2", HeadSHA: "bbb222", State: "open",
		Additions: ptr(260), Deletions: ptr(40), ChangedFiles: ptr(9),
	}, sampleDiff, nil)
	pe.settle()

	if got := codeRabbitAsksFor(pe, 1); got != 1 {
		t.Fatalf("small PR under ample quota: asks=%d, want 1 (posted=%q)", got, pe.posted())
	}
	if got := codeRabbitAsksFor(pe, 2); got != 1 {
		t.Fatalf("big PR under ample quota: asks=%d, want 1 (posted=%q)", got, pe.posted())
	}
}

// WP-2288: once hourly quota enters tight mode, small PRs defer so large PRs
// get the remaining slots, and once quota reopens deferred PRs dispatch
// strictly largest-first (with small PRs still waiting until quota is ample).
func TestCodeRabbitTightQuotaPrioritizesLargeOverSmall(t *testing.T) {
	pe := newPREnv(t, "github")
	tpl := codeRabbitTemplate(t)
	pe.onlyRule(tpl.Name, tpl.Rule)

	// Slots 1 & 2 (ample quota): small PRs #1 and #2 both get asked.
	pe.prHook("opened", ForgePR{
		Number: 1, Title: "Small 1", Author: "sam", HeadRef: "s1", HeadSHA: "aaa001", State: "open",
		Additions: ptr(10), Deletions: ptr(5), ChangedFiles: ptr(1),
	}, sampleDiff, nil)
	pe.prHook("opened", ForgePR{
		Number: 2, Title: "Small 2", Author: "sam", HeadRef: "s2", HeadSHA: "aaa002", State: "open",
		Additions: ptr(15), Deletions: ptr(5), ChangedFiles: ptr(1),
	}, sampleDiff, nil)
	pe.settle()
	if codeRabbitAsksFor(pe, 1) != 1 || codeRabbitAsksFor(pe, 2) != 1 {
		t.Fatalf("ample slots 1-2 not used: posted=%q", pe.posted())
	}

	// Now recentAsks == 2 (tight mode): small PR #3 must defer, while large PR #4 gets slot 3.
	pe.prHook("opened", ForgePR{
		Number: 3, Title: "Small 3", Author: "sam", HeadRef: "s3", HeadSHA: "aaa003", State: "open",
		Additions: ptr(10), Deletions: ptr(5), ChangedFiles: ptr(1),
	}, sampleDiff, nil)
	pe.prHook("opened", ForgePR{
		Number: 4, Title: "Big 4", Author: "sam", HeadRef: "b4", HeadSHA: "aaa004", State: "open",
		Additions: ptr(300), Deletions: ptr(50), ChangedFiles: ptr(8),
	}, sampleDiff, nil)
	pe.settle()
	if got := codeRabbitAsksFor(pe, 3); got != 0 {
		t.Fatalf("small PR #3 burned tight quota: asks=%d, want 0", got)
	}
	if got := codeRabbitAsksFor(pe, 4); got != 1 {
		t.Fatalf("big PR #4 did not get tight-quota slot: asks=%d, want 1", got)
	}

	// Another small PR #5 defers; huge PR #6 takes slot 4 (filling hourly budget 4/4).
	pe.prHook("opened", ForgePR{
		Number: 5, Title: "Small 5", Author: "sam", HeadRef: "s5", HeadSHA: "aaa005", State: "open",
		Additions: ptr(25), Deletions: ptr(5), ChangedFiles: ptr(2),
	}, sampleDiff, nil)
	pe.prHook("opened", ForgePR{
		Number: 6, Title: "Huge 6", Author: "sam", HeadRef: "h6", HeadSHA: "aaa006", State: "open",
		Additions: ptr(700), Deletions: ptr(100), ChangedFiles: ptr(12),
	}, sampleDiff, nil)
	pe.settle()
	if got := codeRabbitAsksFor(pe, 5); got != 0 {
		t.Fatalf("small PR #5 burned tight quota: asks=%d, want 0", got)
	}
	if got := codeRabbitAsksFor(pe, 6); got != 1 {
		t.Fatalf("huge PR #6 did not get slot 4: asks=%d, want 1", got)
	}

	// Budget exhausted (4/4): even giant PR #7 (1200 lines) and medium-big PR #8 (250 lines) defer.
	pe.prHook("opened", ForgePR{
		Number: 7, Title: "Giant 7", Author: "sam", HeadRef: "g7", HeadSHA: "aaa007", State: "open",
		Additions: ptr(1000), Deletions: ptr(200), ChangedFiles: ptr(20),
	}, sampleDiff, nil)
	pe.prHook("opened", ForgePR{
		Number: 8, Title: "MedBig 8", Author: "sam", HeadRef: "m8", HeadSHA: "aaa008", State: "open",
		Additions: ptr(200), Deletions: ptr(50), ChangedFiles: ptr(5),
	}, sampleDiff, nil)
	pe.settle()
	if codeRabbitAsksFor(pe, 7) != 0 || codeRabbitAsksFor(pe, 8) != 0 {
		t.Fatalf("PRs opened over hourly budget were not deferred: #7=%d #8=%d", codeRabbitAsksFor(pe, 7), codeRabbitAsksFor(pe, 8))
	}

	// Sweep while hourly budget is still full must dispatch nothing.
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if codeRabbitAsksFor(pe, 7) != 0 || codeRabbitAsksFor(pe, 8) != 0 {
		t.Fatalf("sweep dispatched while hourly budget full: posted=%q", pe.posted())
	}

	// Advance past the 1-hour window so hourly quota reopens.
	pe.setClock(pe.clockNow().Add(time.Hour + time.Minute))

	// Sweep 1: Giant #7 (1200 lines) must go FIRST.
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if codeRabbitAsksFor(pe, 7) != 1 || codeRabbitAsksFor(pe, 8) != 0 || codeRabbitAsksFor(pe, 5) != 0 || codeRabbitAsksFor(pe, 3) != 0 {
		t.Fatalf("sweep 1 should dispatch giant #7 first: posted=%q", pe.posted())
	}

	// Sweep 2: MedBig #8 (250 lines) must go SECOND.
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if codeRabbitAsksFor(pe, 8) != 1 || codeRabbitAsksFor(pe, 5) != 0 || codeRabbitAsksFor(pe, 3) != 0 {
		t.Fatalf("sweep 2 should dispatch med-big #8 second: posted=%q", pe.posted())
	}

	// Now recentAsks == 2 (tight mode again): small PRs #3 (15 lines) and #5 (30 lines) stay deferred.
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if codeRabbitAsksFor(pe, 5) != 0 || codeRabbitAsksFor(pe, 3) != 0 {
		t.Fatalf("sweep 3 dispatched small PRs during tight quota: posted=%q", pe.posted())
	}

	// Once another hour passes with ample quota and no big PRs waiting, small PRs
	// still get their single review, largest first (#5 30 lines before #3 15 lines).
	pe.setClock(pe.clockNow().Add(time.Hour + time.Minute))
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if codeRabbitAsksFor(pe, 5) != 1 || codeRabbitAsksFor(pe, 3) != 0 {
		t.Fatalf("ample sweep should dispatch #5 (30 lines) before #3 (15 lines): posted=%q", pe.posted())
	}
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if codeRabbitAsksFor(pe, 3) != 1 {
		t.Fatalf("ample sweep should dispatch remaining small PR #3: posted=%q", pe.posted())
	}
}

// WP-2288: when CodeRabbit rate-limits an initial ask and enters cooldown:
//  1. the rate-limited PR is stamped and re-queued for retry (not falsely
//     marked as reviewed by CodeRabbit's rate-limit status comment),
//  2. PRs opening during cooldown defer instead of posting into the rate limit,
//  3. once cooldown lifts, deferred PRs dispatch largest-first while small PRs
//     remain deferred during the post-cooldown pressure window.
func TestCodeRabbitCooldownRecoveryPrioritizesLargestAndRetriesRateLimitedAsk(t *testing.T) {
	pe := newPREnv(t, "github")
	tpl := codeRabbitTemplate(t)
	pe.onlyRule(tpl.Name, tpl.Rule)

	// Big PR #10 opens and gets asked.
	pe.prHook("opened", ForgePR{
		Number: 10, Title: "Big 10", Author: "sam", HeadRef: "b10", HeadSHA: "1010aaa", State: "open",
		Additions: ptr(400), Deletions: ptr(100), ChangedFiles: ptr(7),
	}, sampleDiff, nil)
	pe.settle()
	if got := codeRabbitAsksFor(pe, 10); got != 1 {
		t.Fatalf("initial ask on #10 = %d, want 1", got)
	}

	// CodeRabbit replies with a rate-limit comment via issue_comment webhook
	// (which calls both onPRComment and onPRActivity).
	rlPayload := map[string]any{
		"action": "created",
		"issue": map[string]any{
			"number":       10,
			"title":        "Big 10",
			"html_url":     "https://git.example.com/me/app/pulls/10",
			"state":        "open",
			"pull_request": map[string]any{"url": "https://git.example.com/me/app/pulls/10"},
			"user":         map[string]any{"login": "sam"},
		},
		"comment": map[string]any{
			"id":         9001,
			"body":       "<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nReview limit reached. Please wait **20 minutes** before requesting another review.",
			"html_url":   "https://git.example.com/me/app/pulls/10#issuecomment-9001",
			"updated_at": pe.clockNow().UTC().Format(time.RFC3339),
			"user":       map[string]any{"login": "coderabbitai[bot]"},
		},
		"repository": map[string]any{"full_name": "me/app"},
	}
	if err := pe.hook(pe.f, "issue_comment", rlPayload); err != nil {
		t.Fatalf("rate-limit webhook: %v", err)
	}
	pe.settle()

	// Verify #10's ask was stamped rate_limited_at and #10 is queued in coderabbit_deferred.
	var stamped, deferred int
	if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT count(*) FROM own_comments oc JOIN pull_requests p ON p.id = oc.pr_id WHERE p.number = 10 AND oc.rate_limited_at IS NOT NULL`).Scan(&stamped); err != nil || stamped != 1 {
		t.Fatalf("rate_limited_at stamped count = %d (err=%v), want 1", stamped, err)
	}
	if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT count(*) FROM coderabbit_deferred d JOIN pull_requests p ON p.id = d.pr_id WHERE p.number = 10`).Scan(&deferred); err != nil || deferred != 1 {
		t.Fatalf("deferred count for #10 = %d (err=%v), want 1", deferred, err)
	}

	// Open 3 more PRs during active cooldown: small #11 (10 lines), huge #12 (900 lines), med-big #13 (200 lines).
	pe.prHook("opened", ForgePR{
		Number: 11, Title: "Small 11", Author: "sam", HeadRef: "s11", HeadSHA: "1111aaa", State: "open",
		Additions: ptr(7), Deletions: ptr(3), ChangedFiles: ptr(1),
	}, sampleDiff, nil)
	pe.prHook("opened", ForgePR{
		Number: 12, Title: "Huge 12", Author: "sam", HeadRef: "h12", HeadSHA: "1212aaa", State: "open",
		Additions: ptr(700), Deletions: ptr(200), ChangedFiles: ptr(14),
	}, sampleDiff, nil)
	pe.prHook("opened", ForgePR{
		Number: 13, Title: "MedBig 13", Author: "sam", HeadRef: "m13", HeadSHA: "1313aaa", State: "open",
		Additions: ptr(160), Deletions: ptr(40), ChangedFiles: ptr(4),
	}, sampleDiff, nil)
	pe.settle()
	if codeRabbitAsksFor(pe, 11) != 0 || codeRabbitAsksFor(pe, 12) != 0 || codeRabbitAsksFor(pe, 13) != 0 {
		t.Fatalf("PRs opened during cooldown were not deferred: posted=%q", pe.posted())
	}

	// Sweep during active cooldown dispatches nothing.
	pe.setClock(pe.clockNow().Add(10 * time.Minute))
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if codeRabbitAsksFor(pe, 12) != 0 || codeRabbitAsksFor(pe, 10) != 1 {
		t.Fatalf("sweep dispatched during active cooldown: posted=%q", pe.posted())
	}

	// Advance past the 20m cooldown (into the 1h post-cooldown pressure window).
	pe.setClock(pe.clockNow().Add(11 * time.Minute))

	// Sweep 1: Huge #12 (900 lines) goes FIRST.
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if codeRabbitAsksFor(pe, 12) != 1 || codeRabbitAsksFor(pe, 10) != 1 || codeRabbitAsksFor(pe, 13) != 0 || codeRabbitAsksFor(pe, 11) != 0 {
		t.Fatalf("recovery sweep 1 should dispatch huge #12 first: posted=%q", pe.posted())
	}

	// Sweep 2: Big #10 (500 lines, previously rate-limited on same head!) goes SECOND.
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if codeRabbitAsksFor(pe, 10) != 2 || codeRabbitAsksFor(pe, 13) != 0 || codeRabbitAsksFor(pe, 11) != 0 {
		t.Fatalf("recovery sweep 2 should retry rate-limited big #10 second: posted=%q", pe.posted())
	}

	// Sweep 3: MedBig #13 (200 lines) goes THIRD.
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if codeRabbitAsksFor(pe, 13) != 1 || codeRabbitAsksFor(pe, 11) != 0 {
		t.Fatalf("recovery sweep 3 should dispatch med-big #13 third: posted=%q", pe.posted())
	}

	// Sweep 4: Small #11 (10 lines) stays deferred during post-cooldown pressure / tight quota.
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if codeRabbitAsksFor(pe, 11) != 0 {
		t.Fatalf("small PR #11 should stay deferred under post-cooldown pressure: posted=%q", pe.posted())
	}

	// After both the pressure window and hourly window clear, small #11 gets its 1 review.
	pe.setClock(pe.clockNow().Add(65 * time.Minute))
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if codeRabbitAsksFor(pe, 11) != 1 {
		t.Fatalf("small PR #11 should get reviewed once quota is ample again: posted=%q", pe.posted())
	}
}

// WP-2288: when a larger deferred PR is already waiting for the final hourly
// slot, a smaller (even large-threshold) PR opening online yields to it.
func TestCodeRabbitHigherPriorityWaitingPreemptsOpeningPR(t *testing.T) {
	pe := newPREnv(t, "github")
	tpl := codeRabbitTemplate(t)
	pe.onlyRule(tpl.Name, tpl.Rule)

	// Spend 3 of 4 hourly slots on large PRs #20, #21, #22.
	for i := 20; i <= 22; i++ {
		pe.prHook("opened", ForgePR{
			Number: i, Title: fmt.Sprintf("Big %d", i), Author: "sam", HeadRef: fmt.Sprintf("b%d", i), HeadSHA: fmt.Sprintf("sha%d", i), State: "open",
			Additions: ptr(150), Deletions: ptr(50), ChangedFiles: ptr(4),
		}, sampleDiff, nil)
	}
	pe.settle()

	// Brief cooldown so huge PR #23 (600 lines) enters coderabbit_deferred, then cooldown expires.
	pe.s.noteCodeRabbitRateLimit(pe.ctx, pe.f.ID, pe.s.now(), 5*time.Minute)
	pe.prHook("opened", ForgePR{
		Number: 23, Title: "Huge 23", Author: "sam", HeadRef: "h23", HeadSHA: "sha23", State: "open",
		Additions: ptr(500), Deletions: ptr(100), ChangedFiles: ptr(10),
	}, sampleDiff, nil)
	pe.settle()
	if codeRabbitAsksFor(pe, 23) != 0 {
		t.Fatalf("huge #23 should defer during cooldown")
	}

	// Cooldown lifts with 1 remaining hourly slot (3/4 used) and #23 (600 lines) waiting.
	pe.setClock(pe.clockNow().Add(6 * time.Minute))
	// PR #24 (200 lines) opens before the sweep runs: must yield the last slot to #23 (600 lines).
	pe.prHook("opened", ForgePR{
		Number: 24, Title: "MedBig 24", Author: "sam", HeadRef: "m24", HeadSHA: "sha24", State: "open",
		Additions: ptr(150), Deletions: ptr(50), ChangedFiles: ptr(4),
	}, sampleDiff, nil)
	pe.settle()
	if codeRabbitAsksFor(pe, 24) != 0 {
		t.Fatalf("PR #24 (200 lines) stole the last slot from waiting huge PR #23 (600 lines): posted=%q", pe.posted())
	}

	// Sweep dispatches #23 (600 lines), filling slot 4/4, leaving #24 deferred.
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if codeRabbitAsksFor(pe, 23) != 1 || codeRabbitAsksFor(pe, 24) != 0 {
		t.Fatalf("sweep should dispatch #23 (600 lines) over #24 (200 lines): posted=%q", pe.posted())
	}
}

// WP-2288: optional follow-ups stay strictly behind all deferred/unreviewed PRs,
// and edited rate-limit webhooks, relayed reviews, diff-size fallback, pruning,
// and retry caps all behave cleanly.
func TestCodeRabbitDeferredEdgeCases(t *testing.T) {
	t.Run("follow-up stays behind deferred PR even when hourly quota is ample", func(t *testing.T) {
		pe := newPREnv(t, "github")
		tpl := codeRabbitTemplate(t)
		pe.onlyRule(tpl.Name, tpl.Rule)

		// PR #30 gets initial ask + CodeRabbit review + 2 fixed comments.
		pe.prHook("opened", ForgePR{
			Number: 30, Title: "Reviewed PR", Author: "sam", HeadRef: "r30", HeadSHA: "sha30a", State: "open",
			Additions: ptr(300), Deletions: ptr(50), ChangedFiles: ptr(6),
		}, sampleDiff, nil)
		pe.settle()
		var pr30 int64
		if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT id FROM pull_requests WHERE number = 30`).Scan(&pr30); err != nil {
			t.Fatal(err)
		}
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO pr_events(pr_id, kind, actor, bot, sha, created_at) VALUES (?, 'reviewed', 'coderabbitai[bot]', 1, 'sha30a', ?)`, pr30, pe.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		after := pe.s.nowMS() + 5000
		for i := 1; i <= 2; i++ {
			res, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comments(pr_id, kind, ext_id, author, body, verdict, created_at, updated_at, seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
				pr30, "inline", fmt.Sprintf("fix%d", i), "reviewer", "fix it", "fixed", after, after, after)
			if err != nil {
				t.Fatal(err)
			}
			cid, _ := res.LastInsertId()
			if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comment_events(comment_id, pr_id, old_verdict, verdict, by_kind, by_name, round, created_at) VALUES (?,?,?,?,?,?,?,?)`,
				cid, pr30, "new", "fixed", "agent", "claude", i, after); err != nil {
				t.Fatal(err)
			}
		}

		// Defer PR #31 during a brief cooldown, then advance past cooldown & hourly window.
		pe.s.noteCodeRabbitRateLimit(pe.ctx, pe.f.ID, pe.s.now(), 5*time.Minute)
		pe.prHook("opened", ForgePR{
			Number: 31, Title: "Deferred Small", Author: "alex", HeadRef: "d31", HeadSHA: "sha31a", State: "open",
			Additions: ptr(15), Deletions: ptr(5), ChangedFiles: ptr(1),
		}, sampleDiff, nil)
		pe.settle()
		pe.setClock(pe.clockNow().Add(2 * time.Hour))

		// Push new head to #30: follow-up MUST NOT fire while #31 is waiting in coderabbit_deferred.
		pe.prHook("synchronize", ForgePR{
			Number: 30, Title: "Reviewed PR", Author: "sam", HeadRef: "r30", HeadSHA: "sha30b", State: "open",
			Additions: ptr(310), Deletions: ptr(50), ChangedFiles: ptr(6),
		}, sampleDiff, nil)
		pe.settle()
		if got := codeRabbitAsksFor(pe, 30); got != 1 {
			t.Fatalf("follow-up fired while deferred PR #31 was still waiting: asks=%d", got)
		}
	})

	t.Run("diff fallback when forge omits additions/deletions, sweep prunes closed/reviewed, and retry cap holds", func(t *testing.T) {
		pe := newPREnv(t, "github")
		tpl := codeRabbitTemplate(t)
		pe.onlyRule(tpl.Name, tpl.Rule)

		// Put forge in cooldown so both PRs defer without additions/deletions in webhook payload.
		pe.s.noteCodeRabbitRateLimit(pe.ctx, pe.f.ID, pe.s.now(), 10*time.Minute)
		pe.prHook("opened", ForgePR{
			Number: 40, Title: "Diff Small", Author: "sam", HeadRef: "ds40", HeadSHA: "sha40", State: "open",
		}, makeDiffLines(10), nil)
		pe.prHook("opened", ForgePR{
			Number: 41, Title: "Diff Big", Author: "sam", HeadRef: "db41", HeadSHA: "sha41", State: "open",
		}, makeDiffLines(180), nil)
		pe.prHook("opened", ForgePR{
			Number: 42, Title: "Will Close", Author: "sam", HeadRef: "wc42", HeadSHA: "sha42", State: "open",
		}, makeDiffLines(500), nil)
		pe.settle()

		// Close #42 before cooldown lifts: sweep must prune it and dispatch #41 (180 lines) over #40 (10 lines).
		pe.prHook("closed", ForgePR{
			Number: 42, Title: "Will Close", Author: "sam", HeadRef: "wc42", HeadSHA: "sha42", State: "closed",
		}, makeDiffLines(500), nil)
		pe.settle()

		pe.setClock(pe.clockNow().Add(11 * time.Minute))
		pe.s.SweepCodeRabbitAsks(pe.ctx)
		pe.settle()
		if codeRabbitAsksFor(pe, 42) != 0 {
			t.Fatalf("closed PR #42 should have been pruned, not asked")
		}
		if codeRabbitAsksFor(pe, 41) != 1 || codeRabbitAsksFor(pe, 40) != 0 {
			t.Fatalf("sweep should use cached diff size to pick #41 (180 lines) over #40 (10 lines): posted=%q", pe.posted())
		}

		// Edited rate-limit webhook on #41 stamps and re-queues up to codeRabbitMaxRateLimitRetries (2),
		// then stops re-queuing on a 3rd rate limit so no PR loops forever.
		sendEditedRL := func(id int64) {
			payload := map[string]any{
				"action": "edited",
				"issue": map[string]any{
					"number":       41,
					"title":        "Diff Big",
					"html_url":     "https://git.example.com/me/app/pulls/41",
					"state":        "open",
					"pull_request": map[string]any{"url": "https://git.example.com/me/app/pulls/41"},
					"user":         map[string]any{"login": "sam"},
				},
				"comment": map[string]any{
					"id":         id,
					"body":       "<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nPlease wait **5 minutes**.",
					"html_url":   fmt.Sprintf("https://git.example.com/me/app/pulls/41#issuecomment-%d", id),
					"updated_at": pe.clockNow().UTC().Format(time.RFC3339),
					"user":       map[string]any{"login": "coderabbitai[bot]"},
				},
				"repository": map[string]any{"full_name": "me/app"},
			}
			if err := pe.hook(pe.f, "issue_comment", payload); err != nil {
				t.Fatalf("edited rl webhook: %v", err)
			}
			pe.settle()
		}
		// Rate limit #1 -> re-queued & retried.
		sendEditedRL(9101)
		pe.setClock(pe.clockNow().Add(6 * time.Minute))
		pe.s.SweepCodeRabbitAsks(pe.ctx)
		pe.settle()
		if got := codeRabbitAsksFor(pe, 41); got != 2 {
			t.Fatalf("after 1st edited rate limit, retry count = %d, want 2", got)
		}
		// Rate limit #2 -> re-queued & retried (2nd retry).
		sendEditedRL(9102)
		pe.setClock(pe.clockNow().Add(6 * time.Minute))
		pe.s.SweepCodeRabbitAsks(pe.ctx)
		pe.settle()
		if got := codeRabbitAsksFor(pe, 41); got != 3 {
			t.Fatalf("after 2nd edited rate limit, retry count = %d, want 3", got)
		}
		// Rate limit #3 -> exceeds codeRabbitMaxRateLimitRetries (2), must NOT re-queue.
		sendEditedRL(9103)
		pe.setClock(pe.clockNow().Add(6 * time.Minute))
		pe.s.SweepCodeRabbitAsks(pe.ctx)
		pe.settle()
		if got := codeRabbitAsksFor(pe, 41); got != 3 {
			t.Fatalf("3rd rate limit should stop retrying (cap=%d): asks=%d", codeRabbitMaxRateLimitRetries, got)
		}
	})

	t.Run("relayed Forgejo review counts as reviewed while relayed rate-limit comment does not", func(t *testing.T) {
		be := newBabysitEnvOn(t, "forgejo")
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE forges SET mirror_account = 'mirrorbot' WHERE id = ?`, be.f.ID); err != nil {
			t.Fatal(err)
		}
		be.prHook("opened", ForgePR{Number: 55, Title: "Mirrored", Author: "sam", HeadRef: "m55", HeadSHA: "sha55", State: "open"})
		pr := be.pr(55)

		// Relayed rate-limit comment in pr_events must NOT mark PR as reviewed.
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pr_events(pr_id, kind, actor, bot, sha, body, created_at) VALUES (?, 'commented', 'mirrorbot', 0, 'sha55', '**coderabbitai[bot]** commented on GitHub:\n<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->', ?)`,
			pr.ID, be.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		rev, err := be.s.codeRabbitPRReviewed(be.ctx, "mirrorbot", pr.ID)
		if err != nil || rev {
			t.Fatalf("relayed rate-limit comment should not count as reviewed: rev=%v err=%v", rev, err)
		}

		// Relayed review in pr_events MUST mark PR as reviewed.
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pr_events(pr_id, kind, actor, bot, sha, body, created_at) VALUES (?, 'commented', 'mirrorbot', 0, 'sha55', '**coderabbitai[bot]** reviewed on GitHub:\nActionable comments posted: 0', ?)`,
			pr.ID, be.s.nowMS()+1000); err != nil {
			t.Fatal(err)
		}
		rev, err = be.s.codeRabbitPRReviewed(be.ctx, "mirrorbot", pr.ID)
		if err != nil || !rev {
			t.Fatalf("relayed review should count as reviewed: rev=%v err=%v", rev, err)
		}
	})
}

type failCommentForge struct {
	*prForge
	failPR map[int]error
}

func (fc *failCommentForge) PostPRComment(ctx context.Context, f *Forge, repo string, n int, body string) (*ForgeComment, error) {
	if err := fc.failPR[n]; err != nil {
		return nil, err
	}
	return fc.prForge.PostPRComment(ctx, f, repo, n, body)
}

// WP-2288 adversarial regression tests covering rate-limit replay corruption,
// zero-timestamp/expired notices, phantom waiter starvation, head-of-line
// failure backoff, moved-head diff refresh, multi-rule dedupe, trust-boundary
// pruning, and end-to-end relayed Forgejo webhooks.
func TestCodeRabbitAdversarialRegressions(t *testing.T) {
	t.Run("replayed rate-limit notice never walks backwards to earlier ask, and expired/zero-timestamp notices do not stamp new asks", func(t *testing.T) {
		pe := newPREnv(t, "github")
		tpl := codeRabbitTemplate(t)
		pe.onlyRule(tpl.Name, tpl.Rule)

		// Initial ask c1 on PR #70.
		pe.prHook("opened", ForgePR{
			Number: 70, Title: "Feature 70", Author: "sam", HeadRef: "f70", HeadSHA: "sha70a", State: "open",
			Additions: ptr(200), Deletions: ptr(50), ChangedFiles: ptr(4),
		}, sampleDiff, nil)
		pe.settle()
		var pr70 int64
		if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT id FROM pull_requests WHERE number = 70`).Scan(&pr70); err != nil {
			t.Fatal(err)
		}
		// CodeRabbit reviews PR #70 at T+10m, then 2 fixes land and follow-up c2 fires at T+20m.
		pe.setClock(pe.clockNow().Add(10 * time.Minute))
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO pr_events(pr_id, kind, actor, bot, sha, created_at) VALUES (?, 'reviewed', 'coderabbitai[bot]', 1, 'sha70a', ?)`, pr70, pe.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 2; i++ {
			res, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comments(pr_id, kind, ext_id, author, body, verdict, created_at, updated_at, seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
				pr70, "inline", fmt.Sprintf("r70-%d", i), "reviewer", "fix", "fixed", pe.s.nowMS(), pe.s.nowMS(), pe.s.nowMS())
			if err != nil {
				t.Fatal(err)
			}
			cid, _ := res.LastInsertId()
			if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO review_comment_events(comment_id, pr_id, old_verdict, verdict, by_kind, by_name, round, created_at) VALUES (?,?,?,?,?,?,?,?)`,
				cid, pr70, "new", "fixed", "agent", "claude", i, pe.s.nowMS()+1000); err != nil {
				t.Fatal(err)
			}
		}
		pe.setClock(pe.clockNow().Add(10 * time.Minute))
		pe.prHook("synchronize", ForgePR{
			Number: 70, Title: "Feature 70", Author: "sam", HeadRef: "f70", HeadSHA: "sha70b", State: "open",
			Additions: ptr(210), Deletions: ptr(50), ChangedFiles: ptr(4),
		}, sampleDiff, nil)
		pe.settle()
		if got := codeRabbitAsksFor(pe, 70); got != 2 {
			t.Fatalf("expected initial + follow-up ask (2), got %d", got)
		}

		// Rate-limit notice arrives at T+21m and is delivered twice (webhook + syncReviewComments replay).
		pe.setClock(pe.clockNow().Add(time.Minute))
		rlAt := pe.s.now()
		const rlBody = "<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nPlease wait **15 minutes**."
		pe.s.maybeNoteCodeRabbitRateLimit(pe.ctx, pe.f, pr70, "coderabbitai[bot]", rlBody, rlAt)
		pe.s.maybeNoteCodeRabbitRateLimit(pe.ctx, pe.f, pr70, "coderabbitai[bot]", rlBody, rlAt)

		// Only the newest ask (c2) may be stamped; c1 MUST remain un-stamped!
		var stamped, unstamped int
		if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT
			coalesce(sum(CASE WHEN rate_limited_at IS NOT NULL THEN 1 ELSE 0 END), 0),
			coalesce(sum(CASE WHEN rate_limited_at IS NULL THEN 1 ELSE 0 END), 0)
			FROM own_comments WHERE pr_id = ? AND body = ?`, pr70, askCodeRabbit).Scan(&stamped, &unstamped); err != nil {
			t.Fatal(err)
		}
		if stamped != 1 || unstamped != 1 {
			t.Fatalf("duplicate rate-limit replay walked backwards: stamped=%d unstamped=%d, want 1/1", stamped, unstamped)
		}

		// Zero-timestamp notice and expired short-wait notice must NEVER stamp a newer ask.
		pe.setClock(pe.clockNow().Add(2 * time.Hour))
		pe.prHook("opened", ForgePR{
			Number: 71, Title: "Short wait", Author: "sam", HeadRef: "s71", HeadSHA: "sha71a", State: "open",
			Additions: ptr(250), Deletions: ptr(50), ChangedFiles: ptr(5),
		}, sampleDiff, nil)
		pe.settle()
		var pr71 int64
		if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT id FROM pull_requests WHERE number = 71`).Scan(&pr71); err != nil {
			t.Fatal(err)
		}
		// Zero timestamp notice: must be ignored.
		pe.s.maybeNoteCodeRabbitRateLimit(pe.ctx, pe.f, pr71, "coderabbitai[bot]", rlBody, time.Time{})
		// Short-wait (45s) notice from T+10s; cooldown lifts at T+60s -> retry fires;
		// replaying the expired T+10s notice at T+65s must NOT stamp the T+60s retry!
		shortRLAt := pe.s.now().Add(10 * time.Second)
		pe.setClock(shortRLAt)
		const shortRLBody = "<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nPlease wait **45 seconds**."
		pe.s.maybeNoteCodeRabbitRateLimit(pe.ctx, pe.f, pr71, "coderabbitai[bot]", shortRLBody, shortRLAt)
		pe.setClock(shortRLAt.Add(50 * time.Second))
		pe.s.SweepCodeRabbitAsks(pe.ctx)
		pe.settle()
		if got := codeRabbitAsksFor(pe, 71); got != 2 {
			t.Fatalf("retry after 45s cooldown: asks=%d, want 2", got)
		}
		pe.setClock(shortRLAt.Add(55 * time.Second))
		pe.s.maybeNoteCodeRabbitRateLimit(pe.ctx, pe.f, pr71, "coderabbitai[bot]", shortRLBody, shortRLAt)
		var unstamped71 int
		if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT count(*) FROM own_comments WHERE pr_id = ? AND body = ? AND rate_limited_at IS NULL`, pr71, askCodeRabbit).Scan(&unstamped71); err != nil {
			t.Fatal(err)
		}
		if unstamped71 != 1 {
			t.Fatalf("expired short-wait notice stamped fresh retry ask: unstamped=%d, want 1", unstamped71)
		}
	})

	t.Run("non-deferred or abandoned large PRs never starve deferred PRs, and failed PostPRComment defers and avoids head-of-line blocking", func(t *testing.T) {
		pe := newPREnv(t, "github")
		fc := &failCommentForge{prForge: pe.fg, failPR: map[int]error{}}
		pe.s.Forges = fc
		tpl := codeRabbitTemplate(t)
		pe.onlyRule(tpl.Name, tpl.Rule)

		// Insert a huge non-deferred PR #80 directly in DB (simulating recordPR with fire=false
		// or a PR opened before bots were turned on).
		now := pe.s.nowMS()
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, state, author, base_ref, head_ref, head_sha, additions, deletions, changed_files, created_at, updated_at)
			VALUES (?, 'me/app', 80, 'Phantom Huge', 'open', 'alex', 'main', 'p80', 'sha80', 2000, 500, 30, ?, ?)`, pe.f.ID, now, now); err != nil {
			t.Fatal(err)
		}

		// Open PR #81 with transient PostPRComment failure: must defer into coderabbit_deferred.
		fc.failPR[81] = errors.New("502 bad gateway")
		pe.prHook("opened", ForgePR{
			Number: 81, Title: "Failing Big 81", Author: "sam", HeadRef: "f81", HeadSHA: "sha81", State: "open",
			Additions: ptr(500), Deletions: ptr(100), ChangedFiles: ptr(8),
		}, sampleDiff, nil)
		pe.settle()
		if codeRabbitAsksFor(pe, 81) != 0 {
			t.Fatalf("failed post should not count as asked")
		}
		var def81 int
		if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT count(*) FROM coderabbit_deferred d JOIN pull_requests p ON p.id = d.pr_id WHERE p.number = 81`).Scan(&def81); err != nil || def81 != 1 {
			t.Fatalf("failed initial PostPRComment was not deferred: count=%d err=%v", def81, err)
		}

		// Also defer PR #82 (300 lines) during a brief cooldown; keep #81 failing to test head-of-line skip.
		pe.s.noteCodeRabbitRateLimit(pe.ctx, pe.f.ID, pe.s.now(), 5*time.Minute)
		pe.prHook("opened", ForgePR{
			Number: 82, Title: "Healthy Big 82", Author: "sam", HeadRef: "h82", HeadSHA: "sha82", State: "open",
			Additions: ptr(250), Deletions: ptr(50), ChangedFiles: ptr(6),
		}, sampleDiff, nil)
		pe.settle()

		// Cooldown lifts: SweepCodeRabbitAsks tries #81 (600 lines) -> fails -> backs off ->
		// MUST immediately move on and dispatch #82 (300 lines) in the SAME sweep tick,
		// and Phantom #80 (2500 lines, non-deferred) MUST NOT starve #82!
		pe.setClock(pe.clockNow().Add(6 * time.Minute))
		pe.s.SweepCodeRabbitAsks(pe.ctx)
		pe.settle()
		if codeRabbitAsksFor(pe, 82) != 1 {
			t.Fatalf("head-of-line failure or phantom PR blocked #82: asks=%d posted=%q", codeRabbitAsksFor(pe, 82), pe.posted())
		}

		// Clear failure on #81 and advance past its 2m backoff -> sweep now dispatches #81!
		delete(fc.failPR, 81)
		pe.setClock(pe.clockNow().Add(3 * time.Minute))
		pe.s.SweepCodeRabbitAsks(pe.ctx)
		pe.settle()
		if codeRabbitAsksFor(pe, 81) != 1 {
			t.Fatalf("#81 did not recover after transient failure backoff: asks=%d", codeRabbitAsksFor(pe, 81))
		}
	})

	t.Run("two matching CodeRabbit rules post once per PR, moved-head deferred PR refreshes size, and trust boundaries prune", func(t *testing.T) {
		pe := newPREnv(t, "github")
		tpl := codeRabbitTemplate(t)
		pe.onlyRule(tpl.Name, tpl.Rule)
		// Add a second global admin CodeRabbit ask rule (project_id IS NULL).
		ruleBytes, _ := json.Marshal(tpl.Rule)
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `INSERT INTO automations(project_id, name, enabled, rule, position, created_at, updated_at) VALUES (NULL, 'Global CodeRabbit', 1, ?, 0, ?, ?)`,
			string(ruleBytes), pe.s.nowMS(), pe.s.nowMS()); err != nil {
			t.Fatal(err)
		}

		// PR #90 opens with ample quota -> both rules match, but only ONE ask may be posted.
		pe.prHook("opened", ForgePR{
			Number: 90, Title: "Dual rules", Author: "sam", HeadRef: "d90", HeadSHA: "sha90", State: "open",
			Additions: ptr(200), Deletions: ptr(20), ChangedFiles: ptr(4),
		}, sampleDiff, nil)
		pe.settle()
		if got := codeRabbitAsksFor(pe, 90); got != 1 {
			t.Fatalf("two matching CodeRabbit rules posted %d asks on #90, want 1", got)
		}

		// Defer PR #91 (no additions/deletions, large diff) during cooldown, then push a new head while deferred.
		pe.s.noteCodeRabbitRateLimit(pe.ctx, pe.f.ID, pe.s.now(), 10*time.Minute)
		pe.prHook("opened", ForgePR{
			Number: 91, Title: "Moved head big", Author: "sam", HeadRef: "m91", HeadSHA: "sha91a", State: "open",
		}, makeDiffLines(220), nil)
		pe.prHook("opened", ForgePR{
			Number: 92, Title: "Paused later", Author: "sam", HeadRef: "p92", HeadSHA: "sha92", State: "open",
			Additions: ptr(900), Deletions: ptr(100), ChangedFiles: ptr(15),
		}, sampleDiff, nil)
		pe.prHook("opened", ForgePR{
			Number: 93, Title: "Outside later", Author: "sam", HeadRef: "o93", HeadSHA: "sha93", State: "open",
			Additions: ptr(950), Deletions: ptr(100), ChangedFiles: ptr(15),
		}, sampleDiff, nil)
		pe.settle()

		// Push new head to #91 (still omitting additions/deletions): sweep must refresh diff and still treat #91 as large!
		pe.prHook("synchronize", ForgePR{
			Number: 91, Title: "Moved head big", Author: "sam", HeadRef: "m91", HeadSHA: "sha91b", State: "open",
		}, makeDiffLines(240), nil)
		// Mark #92 bots_paused and #93 outside before cooldown lifts.
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `UPDATE pull_requests SET bots_paused = 1 WHERE number = 92`); err != nil {
			t.Fatal(err)
		}
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `UPDATE pull_requests SET outside = 1 WHERE number = 93`); err != nil {
			t.Fatal(err)
		}
		pe.settle()

		// Cooldown lifts (in pressure window): #92 and #93 must be pruned without posting,
		// and #91 (240 lines on moved head) must be dispatched cleanly once (not twice for 2 rules!).
		pe.setClock(pe.clockNow().Add(11 * time.Minute))
		pe.s.SweepCodeRabbitAsks(pe.ctx)
		pe.settle()
		pe.s.SweepCodeRabbitAsks(pe.ctx)
		pe.settle()
		if codeRabbitAsksFor(pe, 92) != 0 || codeRabbitAsksFor(pe, 93) != 0 {
			t.Fatalf("paused/outside PRs should be pruned without posting: #92=%d #93=%d", codeRabbitAsksFor(pe, 92), codeRabbitAsksFor(pe, 93))
		}
		if got := codeRabbitAsksFor(pe, 91); got != 1 {
			t.Fatalf("moved-head deferred big PR #91 asks = %d, want 1 (posted=%q)", got, pe.posted())
		}
	})

	t.Run("end-to-end relayed Forgejo webhook preserves CodeRabbit review header even when MirrorAccount is outside forge_people, and edited impersonator is rejected", func(t *testing.T) {
		pe := newPREnv(t, "forgejo")
		if _, err := pe.s.db.W.ExecContext(pe.ctx, `UPDATE forges SET mirror_account = 'mirrorbot' WHERE id = ?`, pe.f.ID); err != nil {
			t.Fatal(err)
		}
		pe.f.MirrorAccount = "mirrorbot"
		pe.prHook("opened", ForgePR{
			Number: 95, Title: "Mirrored PR", Author: "sam", HeadRef: "m95", HeadSHA: "sha95", State: "open",
		}, sampleDiff, nil)
		pe.settle()
		var pr95 int64
		if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT id FROM pull_requests WHERE number = 95`).Scan(&pr95); err != nil {
			t.Fatal(err)
		}

		// Edited comment webhook from an impersonator must NOT record rate limit.
		impPayload := map[string]any{
			"action":  "edited",
			"is_pull": true,
			"issue": map[string]any{
				"number": 95, "title": "Mirrored PR", "html_url": "https://git.example.com/me/app/pulls/95", "state": "open",
				"user": map[string]any{"login": "sam"},
			},
			"comment": map[string]any{
				"id": 9501, "body": "<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nPlease wait **5 hours**.",
				"html_url": "https://git.example.com/me/app/pulls/95#issuecomment-9501", "updated_at": pe.clockNow().UTC().Format(time.RFC3339),
				"user": map[string]any{"login": "evil-coderabbit"},
			},
			"repository": map[string]any{"full_name": "me/app"},
		}
		if err := pe.hook(pe.f, "issue_comment", impPayload); err != nil {
			t.Fatal(err)
		}
		pe.settle()
		if v, err := pe.s.serverSetting(pe.ctx, pe.s.db.R, codeRabbitLimitedKey(pe.f.ID)); err != nil || v != "" {
			t.Fatalf("edited impersonator comment set rate limit: %q (err=%v)", v, err)
		}

		// Real relayed zero-finding CodeRabbit review from MirrorAccount (NOT in forge_people)
		// via issue_comment webhook must be recognized as reviewed!
		relayReview := map[string]any{
			"action":  "created",
			"is_pull": true,
			"issue": map[string]any{
				"number": 95, "title": "Mirrored PR", "html_url": "https://git.example.com/me/app/pulls/95", "state": "open",
				"user": map[string]any{"login": "sam"},
			},
			"comment": map[string]any{
				"id": 9502, "body": "**coderabbitai[bot]** reviewed on GitHub:\nActionable comments posted: 0\n<!-- mirrorbot:review github 500 -->",
				"html_url": "https://git.example.com/me/app/pulls/95#issuecomment-9502", "updated_at": pe.clockNow().UTC().Format(time.RFC3339),
				"user": map[string]any{"login": "mirrorbot"},
			},
			"repository": map[string]any{"full_name": "me/app"},
		}
		if err := pe.hook(pe.f, "issue_comment", relayReview); err != nil {
			t.Fatal(err)
		}
		pe.settle()
		rev, err := pe.s.codeRabbitPRReviewed(pe.ctx, "mirrorbot", pr95)
		if err != nil || !rev {
			t.Fatalf("end-to-end relayed CodeRabbit review not recognized when MirrorAccount is outside forge_people: rev=%v err=%v", rev, err)
		}
	})
}

// A rate-limit notice delivered after its stated wait elapsed (downtime,
// webhook retry, late sync) sets no cooldown but still re-queues the ask.
func TestCodeRabbitLateRateLimitNoticeRequeuesAsk(t *testing.T) {
	pe := newPREnv(t, "github")
	tpl := codeRabbitTemplate(t)
	pe.onlyRule(tpl.Name, tpl.Rule)
	pe.prHook("opened", ForgePR{
		Number: 96, Title: "Late notice", Author: "sam", HeadRef: "l96", HeadSHA: "sha96", State: "open",
		Additions: ptr(200), Deletions: ptr(50), ChangedFiles: ptr(4),
	}, sampleDiff, nil)
	pe.settle()
	var prID int64
	if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT id FROM pull_requests WHERE number = 96`).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	noticeAt := pe.s.now().Add(time.Second)
	pe.setClock(noticeAt.Add(10 * time.Minute))
	pe.s.maybeNoteCodeRabbitRateLimit(pe.ctx, pe.f, prID, "coderabbitai[bot]",
		"<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->\nPlease wait **5 minutes**.", noticeAt)
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if got := codeRabbitAsksFor(pe, 96); got != 2 {
		t.Fatalf("asks after late rate-limit notice = %d, want 2 (posted=%q)", got, pe.posted())
	}
}

// A deferred PR the policy would refuse must not leave a skipped run behind on
// every sweep tick.
func TestCodeRabbitSweepWritesNoRunForRefusedCandidate(t *testing.T) {
	pe := newPREnv(t, "github")
	tpl := codeRabbitTemplate(t)
	pe.onlyRule(tpl.Name, tpl.Rule)
	open := func(n, lines int) {
		pe.prHook("opened", ForgePR{
			Number: n, Title: fmt.Sprintf("PR %d", n), Author: "sam", HeadRef: fmt.Sprintf("r%d", n), HeadSHA: fmt.Sprintf("sha%d", n), State: "open",
			Additions: ptr(lines), Deletions: ptr(0), ChangedFiles: ptr(4),
		}, sampleDiff, nil)
	}
	for n := 100; n <= 102; n++ {
		open(n, 200)
	}
	pe.settle()
	pe.s.noteCodeRabbitRateLimit(pe.ctx, pe.f.ID, pe.s.now(), 5*time.Minute)
	open(103, 900)
	open(104, 300)
	pe.settle()
	pe.setClock(pe.clockNow().Add(6 * time.Minute))
	// #103 holds the last slot but the sweep cannot dispatch it this tick.
	var bigID int64
	if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT id FROM pull_requests WHERE number = 103`).Scan(&bigID); err != nil {
		t.Fatal(err)
	}
	pe.s.codeRabbitMu.Lock()
	pe.s.codeRabbitPRInFlight[bigID] = true
	pe.s.codeRabbitMu.Unlock()
	runs := func() (n int) {
		if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT count(*) FROM automation_runs`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := runs()
	pe.s.SweepCodeRabbitAsks(pe.ctx)
	pe.settle()
	if got := runs(); got != before || codeRabbitAsksFor(pe, 104) != 0 {
		t.Fatalf("refused candidate: runs %d -> %d, asks=%d", before, got, codeRabbitAsksFor(pe, 104))
	}
}
