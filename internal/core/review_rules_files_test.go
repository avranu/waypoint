package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

type errDiffForge struct {
	*shipForge
	diffErr error
}

func (f *errDiffForge) PRDiff(ctx context.Context, fg *Forge, repo string, pr *ForgePR) (string, error) {
	if f.diffErr != nil {
		return "", f.diffErr
	}
	return f.shipForge.PRDiff(ctx, fg, repo, pr)
}

// WP-2185: reviewRulesFor must load PR files so paths- and
// max_changed_lines-filtered review rules hold merge readiness, skip
// non-matching PRs (including SkipPaths), and fail closed when a transient
// forge error prevents reading the diff.
func TestReviewRulesForLoadsFilesForMergeReadiness(t *testing.T) {
	se := newShipEnv(t, "github")
	se.policy(MergePolicyInput{AutoMerge: ptr(true), ReviewWaitMinutes: ptr(30), QuietMinutes: ptr(0)})

	// Replace the default review rule with a paths-filtered review rule.
	se.onlyRule("Backend review", Rule{
		Trigger: Trigger{Event: "pr_updated"},
		PR:      &PRFilter{Paths: []string{"app/**"}},
		Actions: []Action{{Type: "review"}},
	})

	// Seed PR #10 directly without running automation_run (so pull_requests.files
	// is not cached yet, or even when it is, PullRequest.filesKnown starts false).
	pr := ForgePR{
		Number: 10, Title: "Fix login", Author: "sam",
		HeadRef: "fix-login", HeadSHA: "1010101aaaa", BaseRef: "main", State: "open",
		HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", pr, sampleDiff)
	se.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess})
	rec, err := se.s.recordPR(se.ctx, se.f, "me/app", &pr, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.CheckPullRequest(se.ctx, se.admin, rec.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.MergePR(se.ctx, se.admin, rec.ID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}

	// Because sampleDiff touches app/login.go (matching app/**), the armed PR
	// must wait for "Backend review" rather than reporting ready to merge.
	rd, err := se.s.PRReadiness(se.ctx, se.admin, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !strings.Contains(strings.Join(rd.Reasons, "; "), "waiting for Waypoint's “Backend review”") {
		t.Fatalf("paths-filtered rule was skipped in MergeReadiness: ready=%v reasons=%v", rd.Ready, rd.Reasons)
	}
	if len(se.sg.merged()) != 0 {
		t.Fatalf("PR merged without waiting for paths-filtered review rule: %+v", se.sg.merged())
	}

	// A PR touching only docs/** must NOT wait for the app/** rule.
	docsPR := ForgePR{
		Number: 11, Title: "Docs update", Author: "sam",
		HeadRef: "docs-update", HeadSHA: "1111111bbbb", BaseRef: "main", State: "open",
		HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", docsPR, docsDiff)
	se.sg.setChecks(docsPR.HeadSHA, CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess})
	recDocs, err := se.s.recordPR(se.ctx, se.f, "me/app", &docsPR, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.CheckPullRequest(se.ctx, se.admin, recDocs.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.MergePR(se.ctx, se.admin, recDocs.ID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	rdDocs, err := se.s.PRReadiness(se.ctx, se.admin, recDocs.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(rdDocs.Reasons, "; "), "Backend review") {
		t.Fatalf("non-matching docs PR waited on app/** rule: reasons=%v", rdDocs.Reasons)
	}
}

// WP-2185: MaxChangedLines review rule must load size from diff when the forge
// did not report Additions/Deletions, and SkipPaths must skip docs-only PRs.
func TestReviewRulesForMaxChangedLinesAndSkipPaths(t *testing.T) {
	se := newShipEnv(t, "github")
	se.policy(MergePolicyInput{AutoMerge: ptr(true), ReviewWaitMinutes: ptr(30), QuietMinutes: ptr(0)})

	se.onlyRule("Small change review", Rule{
		Trigger: Trigger{Event: "pr_updated"},
		PR:      &PRFilter{MaxChangedLines: 50, SkipPaths: []string{"docs/**"}},
		Actions: []Action{{Type: "review"}},
	})

	// Forge does not report additions/deletions (nil); sampleDiff has 8 changed lines
	// and touches non-doc files, so the rule applies and must hold readiness.
	pr := ForgePR{
		Number: 12, Title: "Small fix", Author: "sam",
		HeadRef: "small-fix", HeadSHA: "1212121aaaa", BaseRef: "main", State: "open",
		HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", pr, sampleDiff)
	se.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess})
	rec, err := se.s.recordPR(se.ctx, se.f, "me/app", &pr, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.CheckPullRequest(se.ctx, se.admin, rec.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.MergePR(se.ctx, se.admin, rec.ID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	rd, err := se.s.PRReadiness(se.ctx, se.admin, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !strings.Contains(strings.Join(rd.Reasons, "; "), "Small change review") {
		t.Fatalf("max_changed_lines rule skipped when forge omitted size: ready=%v reasons=%v", rd.Ready, rd.Reasons)
	}

	// Docs-only PR must be skipped by SkipPaths rather than waiting 30 minutes.
	docsPR := ForgePR{
		Number: 13, Title: "Docs only", Author: "sam",
		HeadRef: "docs-only", HeadSHA: "1313131bbbb", BaseRef: "main", State: "open",
		HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", docsPR, docsDiff)
	se.sg.setChecks(docsPR.HeadSHA, CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess})
	recDocs, err := se.s.recordPR(se.ctx, se.f, "me/app", &docsPR, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.CheckPullRequest(se.ctx, se.admin, recDocs.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.MergePR(se.ctx, se.admin, recDocs.ID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	rdDocs, err := se.s.PRReadiness(se.ctx, se.admin, recDocs.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(rdDocs.Reasons, "; "), "Small change review") {
		t.Fatalf("SkipPaths did not skip docs-only PR in MergeReadiness: reasons=%v", rdDocs.Reasons)
	}
}

// WP-2185: When PR files cannot be read due to a transient forge error,
// Paths- and MaxChangedLines-filtered review rules fail closed (hold merge),
// whereas an errDiffTooLarge diff does not stall on a rule startRun will skip.
func TestReviewRulesForFailClosedOnUnreadFiles(t *testing.T) {
	se := newShipEnv(t, "github")
	ef := &errDiffForge{shipForge: se.sg, diffErr: errors.New("forge 503")}
	se.s.Forges = ef
	se.policy(MergePolicyInput{AutoMerge: ptr(true), ReviewWaitMinutes: ptr(30), QuietMinutes: ptr(0)})

	se.onlyRule("Backend review", Rule{
		Trigger: Trigger{Event: "pr_updated"},
		PR:      &PRFilter{Paths: []string{"app/**"}},
		Actions: []Action{{Type: "review"}},
	})

	pr := ForgePR{
		Number: 14, Title: "Fix during outage", Author: "sam",
		HeadRef: "outage", HeadSHA: "1414141aaaa", BaseRef: "main", State: "open",
		HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", pr, sampleDiff)
	se.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess})
	rec, err := se.s.recordPR(se.ctx, se.f, "me/app", &pr, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.CheckPullRequest(se.ctx, se.admin, rec.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.MergePR(se.ctx, se.admin, rec.ID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	rd, err := se.s.PRReadiness(se.ctx, se.admin, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !strings.Contains(strings.Join(rd.Reasons, "; "), "Backend review") {
		t.Fatalf("transient diff-read error failed open instead of closed: ready=%v reasons=%v", rd.Ready, rd.Reasons)
	}

	// Too-large diff: startRun skips it, so MergeReadiness must not stall on it.
	ef.diffErr = errDiffTooLarge
	bigPR := ForgePR{
		Number: 15, Title: "Huge generated update", Author: "sam",
		HeadRef: "huge", HeadSHA: "1515151bbbb", BaseRef: "main", State: "open",
		HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", bigPR, sampleDiff)
	se.sg.setChecks(bigPR.HeadSHA, CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess})
	recBig, err := se.s.recordPR(se.ctx, se.f, "me/app", &bigPR, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.CheckPullRequest(se.ctx, se.admin, recBig.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.MergePR(se.ctx, se.admin, recBig.ID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	rdBig, err := se.s.PRReadiness(se.ctx, se.admin, recBig.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(rdBig.Reasons, "; "), "Backend review") {
		t.Fatalf("too-large diff stalled on rule startRun skips: reasons=%v", rdBig.Reasons)
	}
}

type countingDiffForge struct {
	*shipForge
	diffCalls int
	parents   map[string][]string
}

func (f *countingDiffForge) PRDiff(ctx context.Context, fg *Forge, repo string, pr *ForgePR) (string, error) {
	f.diffCalls++
	return f.shipForge.PRDiff(ctx, fg, repo, pr)
}

func (f *countingDiffForge) CommitParents(_ context.Context, _ *Forge, _, sha string) ([]string, error) {
	return f.parents[sha], nil
}

// WP-2185: PR files are cached by head SHA across repeated readiness checks,
// and rules already filtered out by non-file conditions (e.g. Bases) do not
// fetch diffs needlessly.
func TestReviewRulesForCachesFilesAndSkipsDiffWhenNonFileFilterExcludes(t *testing.T) {
	se := newShipEnv(t, "github")
	cf := &countingDiffForge{shipForge: se.sg}
	se.s.Forges = cf
	se.policy(MergePolicyInput{AutoMerge: ptr(true), ReviewWaitMinutes: ptr(30), QuietMinutes: ptr(0)})

	// Only rule is restricted to release/* bases with a Paths filter.
	se.onlyRule("Release backend review", Rule{
		Trigger: Trigger{Event: "pr_updated"},
		PR:      &PRFilter{Bases: []string{"release/*"}, Paths: []string{"app/**"}},
		Actions: []Action{{Type: "review"}},
	})

	prMain := ForgePR{
		Number: 20, Title: "Main change", Author: "sam",
		HeadRef: "main-change", HeadSHA: "2020202aaaa", BaseRef: "main", State: "open",
		HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", prMain, sampleDiff)
	se.sg.setChecks(prMain.HeadSHA, CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess})
	recMain, err := se.s.recordPR(se.ctx, se.f, "me/app", &prMain, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.CheckPullRequest(se.ctx, se.admin, recMain.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.PRReadiness(se.ctx, se.admin, recMain.ID); err != nil {
		t.Fatal(err)
	}
	if cf.diffCalls != 0 {
		t.Fatalf("diff fetched %d times even though Bases filter already skipped rule", cf.diffCalls)
	}

	// Now add a main-matching Paths rule and verify repeated PRReadiness calls
	// only fetch PRDiff once for the head SHA.
	se.addAuto(se.p, "Main backend review", Rule{
		Trigger: Trigger{Event: "pr_updated"},
		PR:      &PRFilter{Paths: []string{"app/**"}},
		Actions: []Action{{Type: "review"}},
	})
	if _, err := se.s.MergePR(se.ctx, se.admin, recMain.ID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.PRReadiness(se.ctx, se.admin, recMain.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.PRReadiness(se.ctx, se.admin, recMain.ID); err != nil {
		t.Fatal(err)
	}
	if cf.diffCalls != 1 {
		t.Fatalf("diff fetched %d times across repeated readiness checks on same head, want 1", cf.diffCalls)
	}
}

// WP-2185: carryDecision must use cached files for the previous head so a
// clean base merge cannot bypass a Paths-filtered review rule (even if
// auditCarryRuleID exists) and does not fetch the new head's diff to stamp
// onto the old head.
func TestReviewCarryRespectsPathsFilteredRule(t *testing.T) {
	se := newShipEnv(t, "github")
	cf := &countingDiffForge{
		shipForge: se.sg,
		parents:   map[string][]string{"2121212bbbb": {"2121212aaaa", "base0000001"}},
	}
	se.s.Forges = cf
	se.policy(MergePolicyInput{AutoMerge: ptr(false), ReviewWaitMinutes: ptr(30), QuietMinutes: ptr(0)})

	rule := se.onlyRule("Backend review", Rule{
		Trigger: Trigger{Event: "pr_updated"},
		PR:      &PRFilter{Paths: []string{"app/**"}},
		Actions: []Action{{Type: "review"}},
	})

	oldFP := ForgePR{
		Number: 21, Title: "Carry check", Author: "sam",
		HeadRef: "carry-check", HeadSHA: "2121212aaaa", BaseRef: "main", State: "open",
		HeadRepo: "me/app",
	}
	se.sg.setPR(se.f, "me/app", oldFP, sampleDiff)
	rec, err := se.s.recordPR(se.ctx, se.f, "me/app", &oldFP, false)
	if err != nil {
		t.Fatal(err)
	}
	// Populate the head-keyed file cache for oldFP (as startRun or PRReadiness does).
	se.s.loadPRFiles(se.ctx, rec)

	// Record only auditCarryRuleID (NOT the Paths-filtered rule!) on the old head.
	hash := udiff.ChangeHash(sampleDiff)
	se.s.noteReviewedHead(se.ctx, rec.ID, auditCarryRuleID, oldFP.HeadSHA, hash, "", oldFP.HeadSHA, rec.UpdatedAt)

	// Push a clean base merge to new head with the exact same diff.
	newFP := oldFP
	newFP.HeadSHA = "2121212bbbb"
	se.sg.setPR(se.f, "me/app", newFP, sampleDiff)
	recAfter, err := se.s.recordPR(se.ctx, se.f, "me/app", &newFP, false)
	if err != nil {
		t.Fatal(err)
	}
	if recAfter.carriedSHA != "" {
		t.Fatalf("clean base merge carried without the matching Paths review rule: carriedSHA=%q", recAfter.carriedSHA)
	}

	// Now record the actual Paths-filtered rule on the new head and merge base again:
	// carry must succeed once the rule actually reviewed the previous head.
	thirdSHA := "2121212cccc"
	cf.parents[thirdSHA] = []string{newFP.HeadSHA, "base0000002"}
	se.s.loadPRFiles(se.ctx, recAfter)
	se.s.noteReviewedHead(se.ctx, recAfter.ID, rule.ID, newFP.HeadSHA, hash, "clean", newFP.HeadSHA, recAfter.UpdatedAt)
	thirdFP := newFP
	thirdFP.HeadSHA = thirdSHA
	se.sg.setPR(se.f, "me/app", thirdFP, sampleDiff)
	recThird, err := se.s.recordPR(se.ctx, se.f, "me/app", &thirdFP, false)
	if err != nil {
		t.Fatal(err)
	}
	if recThird.carriedSHA != thirdSHA {
		t.Fatalf("clean base merge did not carry after matching Paths review rule finished: carriedSHA=%q, want %q", recThird.carriedSHA, thirdSHA)
	}
}

// WP-2185 (H1): A transient PRDiff failure during pr_updated must NOT
// permanently drop a Paths-filtered review rule. startRun queues the review
// run, reviewPR fails retryably while PRDiff is failing, and once the forge
// recovers the retry loads files and reviews (or skips) accurately.
func TestReviewRuleRecoversAfterTransientDiffErrorOnPush(t *testing.T) {
	pe := newPREnv(t, "github")
	pe.llm.answers["opencode/muse-spark-1.3-contributor-free"] = `{"findings":[]}`
	ef := &errDiffForge{shipForge: &shipForge{prForge: pe.fg}, diffErr: errors.New("forge 503")}
	pe.s.Forges = ef

	pe.onlyRule("Backend review", Rule{
		Trigger: Trigger{Event: "pr_updated"},
		PR:      &PRFilter{Paths: []string{"app/**"}},
		Actions: []Action{{Type: "review"}},
	})

	// Push arrives while PRDiff returns 503: startRun must queue the run instead of dropping it.
	pr := ForgePR{Number: 30, Title: "Backend fix", Author: "sam", HeadRef: "fix", HeadSHA: "3030303aaaa", State: "open"}
	pe.prHook("opened", pr, sampleDiff, nil)
	pe.s.Wait()
	pe.s.DrainAutomationRuns(pe.ctx)
	pe.s.Wait()

	var runCount int
	if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT count(*) FROM bot_runs WHERE pr_id = (SELECT id FROM pull_requests WHERE number = 30)`).Scan(&runCount); err != nil {
		t.Fatal(err)
	}
	if runCount != 1 {
		t.Fatalf("expected review bot_run to be queued despite transient PRDiff 503, got %d", runCount)
	}

	// First attempt runs while forge is still returning 503 -> must fail/retry, NOT mark done or skipped.
	pe.drain()
	var st string
	if err := pe.s.db.R.QueryRowContext(pe.ctx, `SELECT status FROM bot_runs WHERE pr_id = (SELECT id FROM pull_requests WHERE number = 30)`).Scan(&st); err != nil {
		t.Fatal(err)
	}
	if st == "done" || st == "skipped" {
		t.Fatalf("run unexpectedly completed while diff was unreadable: status=%q", st)
	}

	// Forge recovers: advance past retry backoff and drain -> review completes cleanly.
	ef.diffErr = nil
	pe.setClock(pe.clockNow().Add(botRetryAfter + time.Second))
	done := pe.drain()
	if len(done) != 1 || done[0].Status != "done" {
		t.Fatalf("after forge recovery, expected done review run, got %+v", done)
	}
}

// WP-2185 (M3): readPRFiles must confirm GetPR head SHA matches pr.HeadSHA so a
// moved or stale forge head is never cached under pr.HeadSHA.
func TestLoadPRFilesDoesNotCacheStaleHeadDiff(t *testing.T) {
	se := newShipEnv(t, "github")
	pr := ForgePR{Number: 31, Title: "Moved head", Author: "sam", HeadRef: "moved", HeadSHA: "3131313aaaa", BaseRef: "main", State: "open", HeadRepo: "me/app"}
	se.sg.setPR(se.f, "me/app", pr, sampleDiff)
	rec, err := se.s.recordPR(se.ctx, se.f, "me/app", &pr, false)
	if err != nil {
		t.Fatal(err)
	}
	// Forge has already moved to a newer head SHA before Waypoint recorded it.
	moved := pr
	moved.HeadSHA = "3131313bbbb"
	se.sg.setPR(se.f, "me/app", moved, docsDiff)

	se.s.loadPRFiles(se.ctx, rec)
	if rec.filesKnown {
		t.Fatalf("loadPRFiles populated filesKnown from a moved head: files=%v", rec.files)
	}
	var sha string
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT files_sha FROM pull_requests WHERE id = ?`, rec.ID).Scan(&sha); err != nil {
		t.Fatal(err)
	}
	if sha != "" {
		t.Fatalf("cached stale head diff under files_sha=%q", sha)
	}
}
