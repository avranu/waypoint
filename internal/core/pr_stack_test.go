package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// auditCount is how many audit entries of action have detail containing text.
func (se *shipEnv) auditCount(action, text string) int {
	se.t.Helper()
	var n int
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM audit_log WHERE action = ? AND detail LIKE ?`, action, "%"+text+"%").Scan(&n); err != nil {
		se.t.Fatal(err)
	}
	return n
}

// reasonsOf are the merge check reasons of pull request n, read as an
// armed merge reads them.
func (se *shipEnv) reasonsOf(n int, armed bool) []string {
	se.t.Helper()
	rd, err := se.s.readinessFor(se.ctx, se.pr(n), armed)
	if err != nil {
		se.t.Fatal(err)
	}
	return rd.Reasons
}

// A person's merge doesn't wait for a set wait, but a stacked pull request
// never merges into its parent's branch, by anyone (WP-1670, finding 1).
func TestPersonMergeKeepsStackWait(t *testing.T) {
	se, _, _ := stackedPairWith(t, "open", false)
	_, err := se.s.MergePR(se.ctx, se.admin, se.pr(6).ID, MergeInput{})
	if err == nil || !strings.Contains(err.Error(), stackedOnPhrase) {
		t.Fatalf("a person merged a stacked child into its parent's branch: %v", err)
	}
	if m := se.sg.merged(); len(m) != 0 {
		t.Fatalf("the forge was asked to merge: %+v", m)
	}
	other := ForgePR{Number: 7, Title: "Other", Author: "sam", HeadRef: "other", HeadSHA: "3333333ccc", BaseRef: "main", State: "open"}
	se.prHook("opened", other)
	se.sg.setChecks(other.HeadSHA, CommitCheck{Name: "ci / web", State: CheckSuccess})
	se.poll()
	if _, err := se.s.SetPRMergeAfter(se.ctx, se.admin, se.pr(7).ID, "", 5, true); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.MergePR(se.ctx, se.admin, se.pr(7).ID, MergeInput{}); err != nil {
		t.Fatalf("a person's merge of a pull request with only a set wait: %v", err)
	}
}

// A wait that is only a stack wait keeps its words for someone who may not
// see the tasks it isn't from (finding 6).
func TestStackWaitKeepsItsWhy(t *testing.T) {
	se, _, _ := stackedPair(t)
	waits, err := se.s.visibleMergeAfter(se.ctx, se.admin, se.pr(6).ID)
	if err != nil || len(waits) != 1 {
		t.Fatalf("%+v %v", waits, err)
	}
	if !waits[0].Stack || waits[0].Why != "its base is that pull request's branch" {
		t.Errorf("stack=%v why %q", waits[0].Stack, waits[0].Why)
	}
}

// A wait from task links that is also the stack wait doesn't carry its
// task keys: withStackWait words it as the stack wait, and
// visibleMergeAfter still checks the tasks for one it didn't (c6408).
func TestTaskWaitOverlappingTheStackWaitHidesItsTasks(t *testing.T) {
	se, _, _ := stackedPair(t)
	task := PRMergeWait{PRID: se.pr(5).ID, Repo: se.pr(5).Repo, Number: 5, State: "open", Why: "SECRET-1 blocks SECRET-2", tasks: [2]int64{1, 2}}
	out, err := se.s.withStackWait(se.ctx, se.s.db.R, se.pr(6), []PRMergeWait{task})
	if err != nil || len(out) != 1 || !out[0].Stack {
		t.Fatalf("%+v %v", out, err)
	}
	if strings.Contains(out[0].Why, "SECRET") || out[0].Why != "its base is that pull request's branch" {
		t.Errorf("why %q", out[0].Why)
	}
}

// A wait set by a user on the parent too: the reason says so, dropping it
// succeeds, and the stack wait stays (finding 11).
func TestSetAndStackWait(t *testing.T) {
	se, _, _ := stackedPair(t)
	if _, err := se.s.SetPRMergeAfter(se.ctx, se.admin, se.pr(6).ID, "", 5, true); err != nil {
		t.Fatal(err)
	}
	r := mergeWaitIn(se.reasonsOf(6, true))
	if !isStackWait(r) || !strings.Contains(r, "also set to merge after it") {
		t.Fatalf("reason %q", r)
	}
	if _, err := se.s.SetPRMergeAfter(se.ctx, se.admin, se.pr(6).ID, "", 5, false); err != nil {
		t.Fatalf("dropping the set wait: %v", err)
	}
	r = mergeWaitIn(se.reasonsOf(6, true))
	if !isStackWait(r) || strings.Contains(r, "also set") {
		t.Errorf("after dropping it: %q", r)
	}
}

// A stacked child of a draft parent waits too (finding 18).
func TestStackedChildOfDraftParentWaits(t *testing.T) {
	se, _, _ := stackedPairWith(t, "draft", true)
	if r := mergeWaitIn(se.reasonsOf(6, true)); !isStackWait(r) || !strings.Contains(r, "#5") {
		t.Fatalf("reason %q", r)
	}
}

// A closed pull request of the branch's name from before this one opened
// isn't its parent (finding 10).
func TestStackParentClosedBeforeTheChildOpenedIsNoWait(t *testing.T) {
	se, _, _ := stackedPair(t)
	now := time.Now().UnixMilli()
	for _, q := range []string{
		`UPDATE pull_requests SET state = 'closed', closed_at = ? - 20000 WHERE number = 5`,
		`UPDATE pull_requests SET opened_at = ? - 10000 WHERE number = 6`,
	} {
		if _, err := se.s.db.W.ExecContext(se.ctx, q, now); err != nil {
			t.Fatal(err)
		}
	}
	if r := se.reasonsOf(6, true); mergeWaitIn(r) != "" || personal(se.pr(6), r) != "" {
		t.Errorf("reasons %q", r)
	}
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET closed_at = ? WHERE number = 5`, now); err != nil {
		t.Fatal(err)
	}
	if why := personal(se.pr(6), se.reasonsOf(6, true)); !strings.HasPrefix(why, stackClosedPrefix) {
		t.Errorf("closed after: %q", why)
	}
}

// A parent recorded merged with the child still open into its branch is a
// hold that Waypoint ends, not a person's call; the pass moves it (findings
// 4, 5, 9).
func TestMergedParentHoldsThenMoves(t *testing.T) {
	se, _, _ := stackedPair(t)
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ? WHERE number = 5`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	r := se.reasonsOf(6, true)
	if len(r) == 0 || !slices.ContainsFunc(r, func(x string) bool { return strings.HasPrefix(x, stackMergedPrefix) }) {
		t.Fatalf("reasons %q", r)
	}
	if why := personal(se.pr(6), r); why != "" {
		t.Errorf("a person is asked: %q", why)
	}
	if !strings.Contains(strings.Join(r, ";"), "wp pr edit 6 --base main") {
		t.Errorf("no way out in %q", r)
	}
	se.s.maybeAutoMerge(se.ctx, se.pr(6).ID)
	se.s.Wait()
	if c := se.pr(6); c.BaseRef != "main" {
		t.Fatalf("base %q", c.BaseRef)
	}
	if !slices.Equal(se.sg.baseEdits, []string{"6:main"}) {
		t.Errorf("edits %v", se.sg.baseEdits)
	}
}

// The forge can't say whether the merged branch is kept: it isn't deleted
// and nothing moves, the child holds as stacked on a merged pull request,
// and settleStack moves it once the forge answers (finding 3).
func TestMergeWithUnreadableBranchesLeavesStackForRetry(t *testing.T) {
	se, _, _ := stackedPair(t)
	se.sg.defaultBranch = "-"
	if _, err := se.s.MergePR(se.ctx, se.admin, se.pr(5).ID, MergeInput{}); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if m := se.sg.merged(); len(m) != 1 || m[0].DeleteBranch {
		t.Fatalf("merge options %+v", m)
	}
	if c := se.pr(6); c.BaseRef != "fix-login" || len(se.sg.deleted) != 0 || len(se.sg.baseEdits) != 0 {
		t.Fatalf("moved or deleted: base %q deleted %v edits %v", c.BaseRef, se.sg.deleted, se.sg.baseEdits)
	}
	if r := se.reasonsOf(6, true); !slices.ContainsFunc(r, func(x string) bool { return strings.HasPrefix(x, stackMergedPrefix) }) {
		t.Fatalf("reasons %q", r)
	}
	se.sg.defaultBranch = ""
	se.s.settleStack(se.ctx, se.pr(6), true)
	if c := se.pr(6); c.BaseRef != "main" || !slices.Equal(se.sg.baseEdits, []string{"6:main"}) {
		t.Errorf("base %q edits %v", c.BaseRef, se.sg.baseEdits)
	}
}

// A parent's branch the repo keeps, protected or the default, isn't a branch
// that goes with the merge: nothing moves, the branch is deleted as asked
// (finding 19).
func TestMergeOfKeptBranchLeavesPullRequestsWhereTheyAre(t *testing.T) {
	for _, tc := range []string{"protected", "default"} {
		t.Run(tc, func(t *testing.T) {
			se, _, _ := stackedPair(t)
			if tc == "protected" {
				se.s.Forges = &branchyForge{shipForge: se.sg, branches: []ForgeBranch{{Name: "fix-login", Protected: true}}}
			} else {
				se.sg.defaultBranch = "fix-login"
			}
			if _, err := se.s.MergePR(se.ctx, se.admin, se.pr(5).ID, MergeInput{}); err != nil {
				t.Fatal(err)
			}
			se.s.Wait()
			if m := se.sg.merged(); len(m) == 0 || m[0].DeleteBranch {
				t.Fatalf("merge options %+v", m)
			}
			if c := se.pr(6); c.BaseRef != "fix-login" || len(se.sg.baseEdits) != 0 {
				t.Errorf("moved: base %q edits %v", c.BaseRef, se.sg.baseEdits)
			}
			if r := se.reasonsOf(6, true); slices.ContainsFunc(r, func(x string) bool { return strings.HasPrefix(x, stackMergedPrefix) || isStackWait(x) }) {
				t.Errorf("reasons %q", r)
			}
		})
	}
}

// Conventional long-lived branches (develop, integration, qa, production, 2.x,
// etc.) and custom-named branches that have been promoted repeatedly (>= 2
// merged PRs) are kept: PRs open into them aren't stacked, and merging them
// into main neither moves their children nor deletes the branch.
func TestBranchMergedIntoIsKept(t *testing.T) {
	for _, branch := range []string{"develop", "integration", "qa", "uat", "production", "release", "2.x", "live-train", "team-staging-2"} {
		t.Run(branch, func(t *testing.T) {
			se := newShipEnv(t, "forgejo")
			se.policy(MergePolicyInput{AutoMerge: ptr(false), ReviewWaitMinutes: ptr(0), QuietMinutes: ptr(0)})
			se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
			// #4 merges into branch BEFORE #5 (branch -> main) is opened.
			old := ForgePR{Number: 4, Title: "Earlier", Author: "sam", HeadRef: "old-work", HeadSHA: "4444444ddd", BaseRef: branch, State: "open"}
			se.prHook("opened", old)
			oldAt := se.s.nowMS() - 60_000
			if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', opened_at = ?, merged_at = ?, updated_at = ? WHERE number = 4`, oldAt-10_000, oldAt, oldAt); err != nil {
				t.Fatal(err)
			}
			parent := ForgePR{Number: 5, Title: "Release " + branch, Author: "sam", HeadRef: branch, HeadSHA: "1111111aaaa", BaseRef: "main", State: "open"}
			child := ForgePR{Number: 6, Title: "Feature on " + branch, Author: "sam", HeadRef: "feat-dev", HeadSHA: "2222222bbbb", BaseRef: branch, State: "open"}
			se.prHook("opened", parent)
			se.prHook("opened", child)
			se.sg.setChecks(parent.HeadSHA, CommitCheck{Name: "ci / web", State: CheckSuccess})
			se.sg.setChecks(child.HeadSHA, CommitCheck{Name: "ci / web", State: CheckSuccess})
			se.poll()
			if r := se.reasonsOf(6, true); slices.ContainsFunc(r, isStackWait) {
				t.Fatalf("a stack wait on a kept branch %q: %q", branch, r)
			}
			if _, err := se.s.MergePR(se.ctx, se.admin, se.pr(5).ID, MergeInput{}); err != nil {
				t.Fatal(err)
			}
			se.s.Wait()
			if c := se.pr(6); c.BaseRef != branch || len(se.sg.baseEdits) != 0 || len(se.sg.deleted) != 0 {
				t.Errorf("%s moved/deleted: base %q edits %v deleted %v", branch, c.BaseRef, se.sg.baseEdits, se.sg.deleted)
			}
		})
	}

	t.Run("custom-named branch promoted twice is kept", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		se.policy(MergePolicyInput{AutoMerge: ptr(false), ReviewWaitMinutes: ptr(0), QuietMinutes: ptr(0)})
		se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
		for _, num := range []int{1, 2} {
			se.prHook("opened", ForgePR{Number: num, Title: fmt.Sprintf("Promo %d", num), Author: "sam", HeadRef: "custom-promo", HeadSHA: fmt.Sprintf("aaa000%d", num), BaseRef: "main", State: "open"})
		}
		se.prHook("opened", ForgePR{Number: 4, Title: "Earlier", Author: "sam", HeadRef: "old-work", HeadSHA: "4444444ddd", BaseRef: "custom-promo", State: "open"})
		se.prHook("opened", ForgePR{Number: 5, Title: "Promo 3", Author: "sam", HeadRef: "custom-promo", HeadSHA: "1111111aaaa", BaseRef: "main", State: "open"})
		se.prHook("opened", ForgePR{Number: 6, Title: "Feature", Author: "sam", HeadRef: "feat-p", HeadSHA: "2222222bbbb", BaseRef: "custom-promo", State: "open"})
		se.sg.setChecks("1111111aaaa", CommitCheck{Name: "ci / web", State: CheckSuccess})
		se.poll()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged' WHERE number IN (1, 2, 4)`); err != nil {
			t.Fatal(err)
		}
		if r := se.reasonsOf(6, true); slices.ContainsFunc(r, isStackWait) {
			t.Fatalf("stack wait on repeatedly promoted custom branch: %q", r)
		}
		if _, err := se.s.MergePR(se.ctx, se.admin, se.pr(5).ID, MergeInput{}); err != nil {
			t.Fatal(err)
		}
		se.s.Wait()
		if c := se.pr(6); c.BaseRef != "custom-promo" || len(se.sg.baseEdits) != 0 || len(se.sg.deleted) != 0 {
			t.Errorf("custom-promo moved/deleted: base %q edits %v deleted %v", c.BaseRef, se.sg.baseEdits, se.sg.deleted)
		}
	})
}

// An unprotected feature/stack branch (e.g. wp-2077-pipeline-foundation) that
// had a sub-PR merged into it before its parent PR merged into main is NOT a
// permanent kept branch: open children wait for the parent and are retargeted
// onto main when the parent merges instead of stranding commits on the dead
// feature branch.
func TestFeatureBranchWithMergedSubPRStillRetargetsChildrenOnMerge(t *testing.T) {
	se, _, _ := stackedPair(t)
	// Sub-PR #7 opens and merges into fix-login WHILE parent PR #5 (fix-login -> main)
	// is already open (matching #676 merging into wp-2077-pipeline-foundation during #674).
	se.setClock(se.clockNow().Add(time.Minute))
	sub := ForgePR{Number: 7, Title: "Sub PR folded into feature branch", Author: "sam", HeadRef: "sub-work", HeadSHA: "4444444ddd", BaseRef: "fix-login", State: "open"}
	se.prHook("opened", sub)
	subAt := se.s.nowMS() + 1000
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ? WHERE number = 7`, subAt, subAt); err != nil {
		t.Fatal(err)
	}
	// Child #6 MUST still wait on parent #5 while #5 is open.
	if r := se.reasonsOf(6, true); !slices.ContainsFunc(r, isStackWait) {
		t.Fatalf("expected stack wait on unprotected feature branch, got %q", r)
	}
	// Merging #5 into main MUST retarget #6 onto main.
	if _, err := se.s.MergePR(se.ctx, se.admin, se.pr(5).ID, MergeInput{}); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if c := se.pr(6); c.BaseRef != "main" || !slices.Equal(se.sg.baseEdits, []string{"6:main"}) {
		t.Errorf("child not retargeted to main: base=%q edits=%v", c.BaseRef, se.sg.baseEdits)
	}
}

type strandedForge struct {
	*shipForge
	branches    []ForgeBranch
	ahead       map[string]int
	branchCalls int
	aheadCalls  int
	branchesErr error
	aheadErr    error
	createPRErr error
}

func (f *strandedForge) Branches(context.Context, *Forge, string) ([]ForgeBranch, error) {
	f.branchCalls++
	if f.branchesErr != nil {
		return nil, f.branchesErr
	}
	return f.branches, nil
}
func (f *strandedForge) Ahead(_ context.Context, _ *Forge, _, _, head string) (int, error) {
	f.aheadCalls++
	if f.aheadErr != nil {
		return 0, f.aheadErr
	}
	return f.ahead[head], nil
}
func (f *strandedForge) CommitTime(context.Context, *Forge, string, string) (time.Time, error) {
	return time.Now(), nil
}
func (f *strandedForge) MarkMerged(context.Context, *Forge, string, int, string) error { return nil }
func (f *strandedForge) ClosePR(context.Context, *Forge, string, int) error            { return nil }
func (f *strandedForge) CreatePR(ctx context.Context, fg *Forge, repo string, in NewPR) (*ForgePR, error) {
	if f.createPRErr != nil {
		return nil, f.createPRErr
	}
	return f.shipForge.CreatePR(ctx, fg, repo, in)
}

// When PRs merge into an unprotected non-default branch AFTER its own PR into
// main has already merged, RescueStrandedBranches detects the stranded commits
// and automatically opens a draft rescue PR into main (idempotently with zero
// repeat forge calls once settled).
func TestRescueStrandedBranchOpensPRAutomatically(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	sf := &strandedForge{
		shipForge: se.sg,
		branches:  []ForgeBranch{{Name: "wp-2077-pipeline-foundation", SHA: "deadbeef1234", Protected: false}},
		ahead:     map[string]int{"deadbeef1234": 55},
	}
	se.s.Forges = sf
	baseTime := se.s.nowMS() - int64(2*time.Hour/time.Millisecond)
	parent := ForgePR{Number: 674, Title: "Pipeline foundation", Author: "sam", HeadRef: "wp-2077-pipeline-foundation", HeadSHA: "1111111aaaa", BaseRef: "main", State: "open"}
	child1 := ForgePR{Number: 680, Title: "Implement multi-model adversarial reviews", Author: "sam", HeadRef: "wp-2067-council", HeadSHA: "2222222bbbb", BaseRef: "wp-2077-pipeline-foundation", State: "open"}
	child2 := ForgePR{Number: 694, Title: "Build pipeline UI", Author: "sam", HeadRef: "wp-2078-ui", HeadSHA: "3333333cccc", BaseRef: "wp-2077-pipeline-foundation", State: "open"}
	se.prHook("opened", parent)
	se.prHook("opened", child1)
	se.prHook("opened", child2)
	// #674 merged first; #680 and #694 merged into its branch afterwards.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ?, opened_at = ? WHERE number = 674`, baseTime, baseTime, baseTime-10_000); err != nil {
		t.Fatal(err)
	}
	later := baseTime + int64(time.Hour/time.Millisecond)
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ?, opened_at = ? WHERE number IN (680, 694)`, later, later, baseTime-5_000); err != nil {
		t.Fatal(err)
	}

	se.s.RescueStrandedBranches(se.ctx)
	if len(sf.created) != 1 {
		t.Fatalf("created rescue PRs = %d (%+v), want 1", len(sf.created), sf.created)
	}
	got := sf.created[0]
	if got.Head != "wp-2077-pipeline-foundation" || got.Base != "main" || !got.Draft {
		t.Fatalf("rescue PR head=%q base=%q draft=%v, want wp-2077-pipeline-foundation -> main draft=true", got.Head, got.Base, got.Draft)
	}
	if !strings.Contains(got.Body, "#680") || !strings.Contains(got.Body, "#694") {
		t.Errorf("rescue PR body missing stranded PR numbers: %q", got.Body)
	}
	// Second run must be idempotent and make zero forge calls once settled.
	callsBefore := sf.branchCalls
	se.s.RescueStrandedBranches(se.ctx)
	if len(sf.created) != 1 || sf.branchCalls != callsBefore {
		t.Fatalf("second sweep: created=%d branchCalls=%d (before=%d)", len(sf.created), sf.branchCalls, callsBefore)
	}
}

func TestRescueStrandedBranchGuardsAndScheduler(t *testing.T) {
	setupStranded := func(t *testing.T, branch, base string, protected bool, ahead int, age time.Duration) (*shipEnv, *strandedForge, int64, int64) {
		t.Helper()
		se := newShipEnv(t, "forgejo")
		sf := &strandedForge{
			shipForge: se.sg,
			branches:  []ForgeBranch{{Name: branch, SHA: "deadbeef1234", Protected: protected}},
			ahead:     map[string]int{"deadbeef1234": ahead},
		}
		se.s.Forges = sf
		parentAt := se.s.nowMS() - age.Milliseconds() - int64(time.Hour/time.Millisecond)
		childAt := se.s.nowMS() - age.Milliseconds()
		se.prHook("opened", ForgePR{Number: 10, Title: "Parent", Author: "sam", HeadRef: branch, HeadSHA: "1111aaaa", BaseRef: base, State: "open"})
		se.prHook("opened", ForgePR{Number: 11, Title: "Child", Author: "sam", HeadRef: "child", HeadSHA: "2222bbbb", BaseRef: branch, State: "open"})
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ?, opened_at = ? WHERE number = 10`, parentAt, parentAt, parentAt-1000); err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ?, opened_at = ? WHERE number = 11`, childAt, childAt, parentAt-500); err != nil {
			t.Fatal(err)
		}
		return se, sf, parentAt, childAt
	}

	t.Run("skips bots-disabled repo", func(t *testing.T) {
		se, sf, _, _ := setupStranded(t, "feat-x", "main", false, 3, time.Hour)
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE project_repos SET bots = 0`); err != nil {
			t.Fatal(err)
		}
		se.s.RescueStrandedBranches(se.ctx)
		if len(sf.created) != 0 {
			t.Fatalf("opened rescue PR on bots=0 repo: %+v", sf.created)
		}
	})

	t.Run("skips merges older than 30 days", func(t *testing.T) {
		se, sf, _, _ := setupStranded(t, "feat-old", "main", false, 3, 45*24*time.Hour)
		se.s.RescueStrandedBranches(se.ctx)
		if len(sf.created) != 0 {
			t.Fatalf("opened rescue PR for ancient merge: %+v", sf.created)
		}
	})

	t.Run("skips conventional integration branches", func(t *testing.T) {
		for _, br := range []string{"integration", "qa", "develop", "release/1.0"} {
			se, sf, _, _ := setupStranded(t, br, "main", false, 3, time.Hour)
			se.s.RescueStrandedBranches(se.ctx)
			if len(sf.created) != 0 {
				t.Fatalf("opened rescue PR on conventional branch %q: %+v", br, sf.created)
			}
		}
	})

	t.Run("skips protected, non-default base, and zero ahead", func(t *testing.T) {
		se, sf, _, _ := setupStranded(t, "feat-prot", "main", true, 3, time.Hour)
		se.s.RescueStrandedBranches(se.ctx)
		if len(sf.created) != 0 {
			t.Fatalf("opened rescue PR on protected branch")
		}
		se2, sf2, _, _ := setupStranded(t, "feat-nondef", "develop", false, 3, time.Hour)
		se2.s.RescueStrandedBranches(se2.ctx)
		if len(sf2.created) != 0 {
			t.Fatalf("opened rescue PR on non-default base")
		}
		se3, sf3, _, _ := setupStranded(t, "feat-zero", "main", false, 0, time.Hour)
		se3.s.RescueStrandedBranches(se3.ctx)
		if len(sf3.created) != 0 {
			t.Fatalf("opened rescue PR when ahead=0")
		}
	})

	t.Run("skips after person closed a rescue PR", func(t *testing.T) {
		se, sf, parentAt, _ := setupStranded(t, "feat-closed", "main", false, 3, time.Hour)
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, state, author, base_ref, head_ref, head_sha, created_at, updated_at)
			VALUES (?, 'me/app', 99, 'Rescue stranded PRs on feat-closed (merged after #10)', 'closed', 'bot', 'main', 'feat-closed', 'deadbeef1234', ?, ?)`,
			se.f.ID, parentAt+1000, parentAt+2000); err != nil {
			t.Fatal(err)
		}
		se.s.RescueStrandedBranches(se.ctx)
		if len(sf.created) != 0 {
			t.Fatalf("reopened rescue PR after human closed one")
		}
	})

	t.Run("memoizes gone branch so second sweep makes zero forge calls", func(t *testing.T) {
		se, sf, _, _ := setupStranded(t, "feat-gone", "main", false, 3, time.Hour)
		sf.branches = nil
		se.s.RescueStrandedBranches(se.ctx)
		if sf.branchCalls != 1 {
			t.Fatalf("first sweep branchCalls = %d, want 1", sf.branchCalls)
		}
		se.s.RescueStrandedBranches(se.ctx)
		if sf.branchCalls != 1 {
			t.Fatalf("second sweep re-polled gone branch: branchCalls = %d", sf.branchCalls)
		}
	})

	t.Run("backs off on CreatePR already-exists error and recovers after backoff", func(t *testing.T) {
		se, sf, _, _ := setupStranded(t, "feat-retry", "main", false, 3, time.Hour)
		sf.createPRErr = errors.New("pull request already exists")
		se.s.RescueStrandedBranches(se.ctx)
		if len(sf.created) != 0 {
			t.Fatalf("unexpected create on error")
		}
		// Immediately after, backoff prevents hammering forge.
		calls := sf.branchCalls
		sf.createPRErr = nil
		se.s.RescueStrandedBranches(se.ctx)
		if sf.branchCalls != calls || len(sf.created) != 0 {
			t.Fatalf("backoff did not suppress immediate retry: calls=%d/%d created=%d", sf.branchCalls, calls, len(sf.created))
		}
		// Once backoff expires (simulating existing PR closed without merging), rescue succeeds.
		se.setClock(se.clockNow().Add(strandedRetryBackoff + time.Minute))
		se.s.RescueStrandedBranches(se.ctx)
		if len(sf.created) != 1 {
			t.Fatalf("failed to recover after retry backoff expired: created=%d", len(sf.created))
		}
	})

	t.Run("skips custom-named long-lived branch with one promotion receiving post-release PRs", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		sf := &strandedForge{
			shipForge: se.sg,
			branches:  []ForgeBranch{{Name: "live-train", SHA: "deadbeef1234", Protected: false}},
			ahead:     map[string]int{"deadbeef1234": 3},
		}
		se.s.Forges = sf
		releaseAt := se.s.nowMS() - int64(2*time.Hour/time.Millisecond)
		// First release PR live-train -> main merged at releaseAt.
		se.prHook("opened", ForgePR{Number: 10, Title: "Release 1", Author: "sam", HeadRef: "live-train", HeadSHA: "1111aaaa", BaseRef: "main", State: "open"})
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', opened_at = ?, merged_at = ?, updated_at = ? WHERE number = 10`, releaseAt-60_000, releaseAt, releaseAt); err != nil {
			t.Fatal(err)
		}
		// Next feature PR for release 2 opens AND merges into live-train AFTER release 1 merged.
		nextOpen := releaseAt + int64(30*time.Minute/time.Millisecond)
		nextMerge := releaseAt + int64(time.Hour/time.Millisecond)
		se.prHook("opened", ForgePR{Number: 11, Title: "Feature for release 2", Author: "sam", HeadRef: "feat-r2", HeadSHA: "2222bbbb", BaseRef: "live-train", State: "open"})
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', opened_at = ?, merged_at = ?, updated_at = ? WHERE number = 11`, nextOpen, nextMerge, nextMerge); err != nil {
			t.Fatal(err)
		}
		se.s.RescueStrandedBranches(se.ctx)
		if len(sf.created) != 0 {
			t.Fatalf("opened rescue PR on custom-named long-lived branch live-train: %+v", sf.created)
		}
	})

	t.Run("conventional branch name rules exclude short-lived hotfix and non-versioned hyphenated feature names", func(t *testing.T) {
		for _, br := range []string{"hotfix-login-timeout", "hotfix/1.2.1", "release-notes-cleanup", "support-oauth-pkce", "maint-docs", "lts-check"} {
			if isConventionalLongLivedBranch(br) {
				t.Errorf("isConventionalLongLivedBranch(%q) = true, want false", br)
			}
		}
		for _, br := range []string{"release/1.0", "release-1.0", "release-v2", "maint/2.x", "maint-2.x", "support/1.x", "support-1.2", "lts/20", "lts-20"} {
			if !isConventionalLongLivedBranch(br) {
				t.Errorf("isConventionalLongLivedBranch(%q) = false, want true", br)
			}
		}
	})

	t.Run("skips branch promoted across two different bases in candidate query", func(t *testing.T) {
		se, sf, parentAt, _ := setupStranded(t, "promo-multi", "main", false, 3, time.Hour)
		// Add an earlier promotion of promo-multi into develop so total promotions across bases = 2.
		se.prHook("opened", ForgePR{Number: 9, Title: "Promote to develop", Author: "sam", HeadRef: "promo-multi", HeadSHA: "0000aaaa", BaseRef: "develop", State: "open"})
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ?, opened_at = ? WHERE number = 9`, parentAt-20_000, parentAt-20_000, parentAt-30_000); err != nil {
			t.Fatal(err)
		}
		se.s.RescueStrandedBranches(se.ctx)
		if len(sf.created) != 0 || sf.branchCalls != 0 {
			t.Fatalf("expected promotions>=2 across bases to filter out candidate: created=%d branchCalls=%d", len(sf.created), sf.branchCalls)
		}
	})

	t.Run("backs off failed forge reads (Branches and Ahead) for strandedRetryBackoff", func(t *testing.T) {
		se, sf, _, _ := setupStranded(t, "feat-readerr", "main", false, 3, time.Hour)
		sf.branchesErr = errors.New("forge 503")
		se.s.RescueStrandedBranches(se.ctx)
		if sf.branchCalls != 1 || len(sf.created) != 0 {
			t.Fatalf("first tick branchCalls=%d created=%d", sf.branchCalls, len(sf.created))
		}
		// Immediate retry must be suppressed by backoff.
		se.s.RescueStrandedBranches(se.ctx)
		if sf.branchCalls != 1 {
			t.Fatalf("Branches error was not backed off: branchCalls=%d", sf.branchCalls)
		}
		// After backoff, Branches succeeds but Ahead fails -> also backed off.
		se.setClock(se.clockNow().Add(strandedRetryBackoff + time.Minute))
		sf.branchesErr = nil
		sf.aheadErr = errors.New("ahead 503")
		se.s.RescueStrandedBranches(se.ctx)
		if sf.aheadCalls != 1 || len(sf.created) != 0 {
			t.Fatalf("ahead failure tick: aheadCalls=%d created=%d", sf.aheadCalls, len(sf.created))
		}
		se.s.RescueStrandedBranches(se.ctx)
		if sf.aheadCalls != 1 {
			t.Fatalf("Ahead error was not backed off: aheadCalls=%d", sf.aheadCalls)
		}
	})

	t.Run("scheduler registers stranded branches sweep", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		found := false
		for _, job := range se.s.schedule() {
			if job.name == "stranded branches" {
				found = true
				if job.every != 10*time.Minute {
					t.Fatalf("stranded branches interval = %v, want 10m", job.every)
				}
				break
			}
		}
		if !found {
			t.Fatal("scheduler does not register 'stranded branches'")
		}
	})
}

// A fork's pull request whose branch has the child's base for its name
// isn't its parent: no wait, and nothing moves when it merges (finding 20).
func TestForkBranchIsNotAParent(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.policy(MergePolicyInput{AutoMerge: ptr(false), ReviewWaitMinutes: ptr(0), QuietMinutes: ptr(0)})
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
	fork := testPR
	fork.BaseRef, fork.HeadRepo = "main", "someone/app"
	child := ForgePR{Number: 6, Title: "Child", Author: "sam", HeadRef: "on-login", HeadSHA: "2222222bbbb", BaseRef: fork.HeadRef, State: "open"}
	se.prHook("opened", fork)
	se.prHook("opened", child)
	se.sg.setChecks(fork.HeadSHA, CommitCheck{Name: "ci / web", State: CheckSuccess})
	se.sg.setChecks(child.HeadSHA, CommitCheck{Name: "ci / web", State: CheckSuccess})
	se.poll()
	if c := se.pr(6); c.BaseRef != fork.HeadRef {
		t.Fatalf("setup: base %q", c.BaseRef)
	}
	if r := se.reasonsOf(6, true); slices.ContainsFunc(r, isStackWait) {
		t.Fatalf("a fork's branch is its parent: %q", r)
	}
	se.s.settleStack(se.ctx, se.pr(6), false)
	if _, err := se.s.MergePR(se.ctx, se.admin, se.pr(5).ID, MergeInput{}); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if m := se.sg.merged(); len(m) != 1 || !m[0].DeleteBranch || len(se.sg.baseEdits) != 0 {
		t.Errorf("merges %+v edits %v", m, se.sg.baseEdits)
	}
}

// Of two recorded open pull requests of a head, the newest closed on the
// forge and an older one still open: the older is reused (finding 21).
func TestOpenFromFallsBackToAnOlderOpenOne(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
	older, newer := testPR, testPR
	newer.Number = 6
	se.prHook("opened", older)
	se.prHook("opened", newer)
	se.sg.setForgeState(se.f, "me/app", 6, "closed")
	repo := &ProjectRepo{ForgeID: se.f.ID, Repo: "me/app"}
	if got := se.s.openFrom(se.ctx, se.ctx, repo, "fix-login"); got != se.pr(5).ID {
		t.Errorf("reused %d, want #5 (%d)", got, se.pr(5).ID)
	}
	if st := se.pr(6).State; st != "closed" {
		t.Errorf("the newer is recorded %q", st)
	}
}

// getFailForge is a forge that can't read a pull request.
type getFailForge struct{ *shipForge }

func (getFailForge) GetPR(context.Context, *Forge, string, int) (*ForgePR, error) {
	return nil, errors.New("forge down")
}

// A forge that doesn't answer leaves the record: arming goes on from it, and
// an open pull request is reused (finding 22).
func TestForgeReadFailureLeavesTheRecord(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
	se.pullHook("opened", testPR)
	se.drain()
	se.s.Wait()
	se.s.Forges = getFailForge{se.sg}
	id := se.pr(5).ID
	if se.s.forgeEnded(se.ctx, id) {
		t.Error("ended on a read that failed")
	}
	if !se.s.forgeStillOpen(se.ctx, se.ctx, id) {
		t.Error("not open on a read that failed")
	}
	if res, err := se.s.MergePR(se.ctx, se.admin, id, MergeInput{WhenReady: true}); err != nil || !res.Armed {
		t.Errorf("arm: %+v %v", res, err)
	}
}

// The forge moved a child but the record couldn't be written: not a failed
// move, so it isn't disarmed (finding 14).
func TestMoveWhoseRecordWriteFailsIsNotAFailedMove(t *testing.T) {
	se, _, _ := stackedPair(t)
	if _, err := se.s.db.W.ExecContext(se.ctx, `CREATE TRIGGER no_base_move BEFORE UPDATE OF base_ref ON pull_requests WHEN NEW.base_ref != OLD.base_ref BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.MergePR(se.ctx, se.admin, se.pr(5).ID, MergeInput{}); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if len(se.sg.baseEdits) == 0 || se.sg.baseEdits[0] != "6:main" {
		t.Errorf("edits %v", se.sg.baseEdits)
	}
	if c := se.pr(6); c.ArmedAt == nil {
		t.Error("disarmed over a record write")
	}
}

// Branch names are case-sensitive: Main isn't main (finding 16).
func TestMoveToBaseIsCaseSensitive(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
	se.pullHook("opened", testPR)
	se.drain()
	if _, err := se.s.moveToBase(se.ctx, se.admin, se.pr(5).ID, "Main", ""); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(se.sg.baseEdits, []string{"5:Main"}) {
		t.Errorf("edits %v", se.sg.baseEdits)
	}
}

// One of a combined edit fails after another succeeded: the record and the
// audit have what was done, then the error comes back (findings 8, 27).
func TestEditKeepsWhatWasApplied(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
	se.pullHook("opened", testPR)
	se.drain()
	title, base := "New title", "release"
	id := se.pr(5).ID
	se.sg.baseErr = errors.New("forge refused")
	if err := se.s.EditPullRequest(se.ctx, se.admin, id, EditPRInput{Title: &title, Base: &base}); err == nil {
		t.Fatal("no error")
	}
	if pr := se.pr(5); pr.Title != title || pr.BaseRef != "main" {
		t.Errorf("title %q base %q", pr.Title, pr.BaseRef)
	}
	if n := se.auditCount("pr.edit", "retitled “Fix login”"); n != 1 {
		t.Errorf("%d audit entries for the title", n)
	}
	se.sg.baseErr = nil
	title = "Third"
	if err := se.s.EditPullRequest(se.ctx, se.admin, id, EditPRInput{Title: &title, Base: &base}); err != nil {
		t.Fatal(err)
	}
	if n := se.auditCount("pr.edit", "edited “New title”: retitled and moved the base from main to release"); n != 1 {
		t.Errorf("%d audit entries naming both", n)
	}
}

// The audit entry of an edit reads as a sentence for every set of edits.
func TestEditAuditWording(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
	se.pullHook("opened", testPR)
	se.drain()
	id := se.pr(5).ID
	title, body := "T1", "text"
	for _, tc := range []struct {
		in   EditPRInput
		want string
	}{
		{EditPRInput{Body: &body}, "edited the description of “"},
		{EditPRInput{Title: &title, Body: &body}, "edited “Fix login”: retitled and edited the description"},
		{EditPRInput{Base: ptr("release")}, "moved the base from main to release of “T1”"},
		{EditPRInput{Title: ptr("T2"), Body: &body, Base: ptr("main")}, "edited “T1”: retitled, edited the description and moved the base from release to main"},
	} {
		if err := se.s.EditPullRequest(se.ctx, se.admin, id, tc.in); err != nil {
			t.Fatal(err)
		}
		if n := se.auditCount("pr.edit", tc.want); n != 1 {
			t.Errorf("%d audit entries with %q", n, tc.want)
		}
	}
}

// The forge took the base but the record couldn't be written: the error says
// so, and doesn't read as the forge's refusal.
func TestEditWhoseRecordWriteFailsSaysTheForgeChanged(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
	se.pullHook("opened", testPR)
	se.drain()
	if _, err := se.s.db.W.ExecContext(se.ctx, `CREATE TRIGGER no_base_move BEFORE UPDATE OF base_ref ON pull_requests WHEN NEW.base_ref != OLD.base_ref BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	base := "release"
	err := se.s.EditPullRequest(se.ctx, se.admin, se.pr(5).ID, EditPRInput{Base: &base})
	if err == nil || !strings.Contains(err.Error(), "the forge was changed") || !strings.Contains(err.Error(), "recording it failed") {
		t.Fatalf("error %v", err)
	}
	if !slices.Equal(se.sg.baseEdits, []string{"5:release"}) {
		t.Errorf("edits %v", se.sg.baseEdits)
	}
}

// baseOnlyForge can retarget but not edit titles or descriptions.
type baseOnlyForge struct {
	ForgeClient
	ForgePRs
	ForgePRRetargeter
	ForgeCommitter
}

// A base edit alone doesn't need a client that edits titles (finding 35).
func TestBaseEditNeedsOnlyARetargeter(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
	se.pullHook("opened", testPR)
	se.drain()
	se.s.Wait()
	se.s.Forges = baseOnlyForge{se.sg, se.sg, se.sg, se.sg}
	base, title := "release", "x"
	if err := se.s.EditPullRequest(se.ctx, se.admin, se.pr(5).ID, EditPRInput{Base: &base}); err != nil {
		t.Fatalf("base only: %v", err)
	}
	if err := se.s.EditPullRequest(se.ctx, se.admin, se.pr(5).ID, EditPRInput{Title: &title}); err == nil {
		t.Error("a title edit on a client that can't")
	}
}

// noBranchList is a forge client that can't list branches.
type noBranchList struct{ ForgeClient }

// keptSetting reads whether the kept-branch setting of pr's head is set.
func (se *shipEnv) keptSetting(pr *PullRequest) bool {
	se.t.Helper()
	v, err := se.s.serverSetting(se.ctx, se.s.db.R, keptBranchKey(pr.ForgeID, pr.Repo, pr.HeadRef))
	if err != nil {
		se.t.Fatal(err)
	}
	return v != ""
}

// Finding 10: what the forge said of a branch is asked again, so a branch
// that stopped being protected stops being kept, and its child waits again.
func TestKeptBranchSettingFollowsTheForge(t *testing.T) {
	se, parent, _ := stackedPair(t)
	p := se.pr(5)
	se.sg.brs = []ForgeBranch{{Name: parent.HeadRef, Protected: true}}
	if k, known := se.s.longLivedBranch(se.ctx, se.f, p); !k || !known || !se.keptSetting(p) {
		t.Fatalf("protected: kept %v known %v setting %v", k, known, se.keptSetting(p))
	}
	if r := se.reasonsOf(6, true); slices.ContainsFunc(r, isStackWait) {
		t.Fatalf("a stack wait on a protected branch: %q", r)
	}
	se.sg.brErr = errors.New("forge down")
	if k, known := se.s.longLivedBranch(se.ctx, se.f, p); !k || !known {
		t.Errorf("unreadable: kept %v known %v", k, known)
	}
	se.sg.brErr = nil
	se.sg.brs = []ForgeBranch{{Name: parent.HeadRef}}
	if k, known := se.s.longLivedBranch(se.ctx, se.f, p); k || !known || se.keptSetting(p) {
		t.Fatalf("unprotected: kept %v known %v setting %v", k, known, se.keptSetting(p))
	}
	if r := se.reasonsOf(6, true); !slices.ContainsFunc(r, isStackWait) {
		t.Errorf("no stack wait once the branch isn't kept: %q", r)
	}
}

// Finding 11: a listing cut at the cap that lacks the branch doesn't say the
// branch isn't kept.
func TestCappedBranchListIsUnknown(t *testing.T) {
	se, parent, _ := stackedPair(t)
	p := se.pr(5)
	for i := range maxForgeBranches {
		se.sg.brs = append(se.sg.brs, ForgeBranch{Name: fmt.Sprintf("b%d", i)})
	}
	if k, known := se.s.longLivedBranch(se.ctx, se.f, p); k || known {
		t.Fatalf("full list without the branch: kept %v known %v", k, known)
	}
	se.s.putSetting(se.ctx, keptBranchKey(p.ForgeID, p.Repo, parent.HeadRef), "1")
	if k, known := se.s.longLivedBranch(se.ctx, se.f, p); !k || !known {
		t.Errorf("remembered: kept %v known %v", k, known)
	}
	se.sg.brs[0] = ForgeBranch{Name: parent.HeadRef, Protected: true}
	if k, known := se.s.longLivedBranch(se.ctx, se.f, p); !k || !known {
		t.Errorf("found: kept %v known %v", k, known)
	}
}

// Finding 33: a forge client that can't list branches can't say.
func TestNoBranchListIsUnknown(t *testing.T) {
	se, _, _ := stackedPair(t)
	p := se.pr(5)
	se.s.Forges = noBranchList{se.s.Forges}
	if k, known := se.s.longLivedBranch(se.ctx, se.f, p); k || known {
		t.Errorf("kept %v known %v", k, known)
	}
}

// Finding 2: the arm's policy check reads the base the move left, not the
// one the record had: a merged parent's child moves onto main first, and
// the policy that arms only the default branch arms it.
func TestAgentArmOfMergedParentsChildReadsTheMovedBase(t *testing.T) {
	se, _, _ := stackedPair(t)
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ? WHERE number = 5`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET agent = 'anthropic/claude-opus-5-5' WHERE number = 6`); err != nil {
		t.Fatal(err)
	}
	se.sg.baseErr = errors.New("forge down")
	se.policy(MergePolicyInput{AutoMerge: ptr(true), AutoMergeInto: ptr(IntoDefault)})
	se.sg.baseErr = nil
	if c := se.pr(6); c.BaseRef != "fix-login" {
		t.Fatalf("setup: base %q", c.BaseRef)
	}
	claude := agentActorFor(se.admin, "anthropic/claude-opus-5-5")
	res, err := se.s.MergePR(se.ctx, claude, se.pr(6).ID, MergeInput{WhenReady: true})
	if err != nil || res.ByHand || (!res.Armed && !res.Merged) {
		t.Fatalf("arm: %+v %v", res, err)
	}
	if c := se.pr(6); c.BaseRef != "main" {
		t.Errorf("base %q", c.BaseRef)
	}
}

// Finding 4: a deletion asked for and not made is said so.
func TestMergeSaysWhenAskedDeletionIsNotMade(t *testing.T) {
	const kept = "fix-login was not deleted: pull requests are open into it and the repo keeps it"
	const unknown = "fix-login was not deleted: pull requests are open into it and the forge didn't say whether the repo keeps it"
	for _, tc := range []struct {
		name   string
		setup  func(se *shipEnv)
		ask    *bool
		notice string
	}{
		{"kept, asked", func(se *shipEnv) { se.sg.brs = []ForgeBranch{{Name: "fix-login", Protected: true}} }, ptr(true), kept},
		{"kept, not asked", func(se *shipEnv) { se.sg.brs = []ForgeBranch{{Name: "fix-login", Protected: true}} }, nil, ""},
		{"unknown, asked", func(se *shipEnv) { se.sg.defaultBranch = "-" }, ptr(true), unknown},
		{"unknown, not asked", func(se *shipEnv) { se.sg.defaultBranch = "-" }, nil, ""},
		{"not kept, asked", func(se *shipEnv) {}, ptr(true), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			se, _, _ := stackedPair(t)
			tc.setup(se)
			res, err := se.s.MergePR(se.ctx, se.admin, se.pr(5).ID, MergeInput{DeleteBranch: tc.ask})
			if err != nil {
				t.Fatal(err)
			}
			if tc.notice == "" && strings.Contains(res.Warning, "was not deleted") || tc.notice != "" && !strings.Contains(res.Warning, tc.notice) {
				t.Errorf("warning %q, want %q", res.Warning, tc.notice)
			}
		})
	}
}

// noRetarget is the shipping fake with an EditPRBase that isn't the forge
// client's, so it can't change a pull request's base.
type noRetarget struct{ *shipForge }

func (noRetarget) EditPRBase() {}

// Finding 15: a forge client that can't change a base can't move a child: the
// parent's merge still goes through, the child stays where it is.
func TestMergeWithClientThatCannotRetarget(t *testing.T) {
	se, _, _ := stackedPair(t)
	se.s.Forges = noRetarget{se.sg}
	if _, ok := se.s.Forges.(ForgePRRetargeter); ok {
		t.Fatal("setup: it retargets")
	}
	if _, err := se.s.MergePR(se.ctx, se.admin, se.pr(5).ID, MergeInput{}); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if m := se.sg.merged(); len(m) == 0 || m[0].DeleteBranch {
		t.Errorf("merge options %+v", m)
	}
	if c := se.pr(6); c.BaseRef != "fix-login" || len(se.sg.baseEdits) != 0 || len(se.sg.deleted) != 0 {
		t.Errorf("child base %q edits %v deleted %v", c.BaseRef, se.sg.baseEdits, se.sg.deleted)
	}
}

func TestJoinNotes(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{"", ""}, ""},
		{[]string{"  ", "\n"}, ""},
		{[]string{"a"}, "a"},
		{[]string{"", " a ", "  ", "b"}, "a b"},
	} {
		if got := joinNotes(tc.in...); got != tc.want {
			t.Errorf("joinNotes(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
