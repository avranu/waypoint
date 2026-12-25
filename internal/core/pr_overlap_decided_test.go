package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

// overlapBlob numbers the blobs overlapTouch's diffs leave, so no two are equal.
var overlapBlob atomic.Int64

// overlapTouch is a diff adding a line at the given line of each file, all from
// one base version.
func overlapTouch(line int, files ...string) string {
	var b strings.Builder
	for _, f := range files {
		fmt.Fprintf(&b, "diff --git a/%[1]s b/%[1]s\nindex 1111111..%[3]x 100644\n--- a/%[1]s\n+++ b/%[1]s\n@@ -%[2]d,2 +%[2]d,3 @@\n ctx\n+line%[2]d\n ctx2\n", f, line, 0xa000000+overlapBlob.Add(1))
	}
	return b.String()
}

// overlapMoved is overlapTouch for a file the diff also renames.
func overlapMoved(line int, from, to string) string {
	head := fmt.Sprintf("diff --git a/%[1]s b/%[2]s\nsimilarity index 90%%\nrename from %[1]s\nrename to %[2]s\n", from, to)
	_, body, _ := strings.Cut(overlapTouch(line, from), "\n")
	return head + strings.Replace(body, "+++ b/"+from, "+++ b/"+to, 1)
}

// decidedOverlapEnv opens #60 and #61, which share a.go and b.go without a hunk
// conflict, and leaves their overlap at its queued Stage-1 assessment. With
// follows, their issues are linked and #61's follows #60's.
func decidedOverlapEnv(t *testing.T, follows bool) *bsEnv {
	t.Helper()
	be := newOverlapEnv(t)
	be.runnerOnline()
	setOverlapDiff(be, "60aaa", overlapTouch(10, "a.go", "b.go", "only60.go"))
	setOverlapDiff(be, "61aaa", overlapTouch(300, "a.go", "b.go", "only61.go"))
	for _, n := range []int{60, 61} {
		be.pullHook("opened", ForgePR{
			Number: n, Title: fmt.Sprintf("PR %d", n), Author: "claude",
			Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: fmt.Sprintf("feat-%d", n), HeadRepo: "me/app", HeadSHA: fmt.Sprintf("%daaa", n), State: "open",
		})
		be.s.Wait()
	}
	if follows {
		be.relateOverlap(t)
		be.detectOverlap(t)
	}
	if ov := be.overlap(t); ov.Status != proverlap.StatusQueued || ov.RunnerJobID == 0 || len(ov.SharedFiles) != 2 || len(ov.ConflictFiles) != 0 {
		t.Fatalf("setup: want a queued assessment of 2 shared files and no conflict, got %+v", ov)
	}
	return be
}

// linkOverlapIssues links a new issue to each pull request, #60's first.
func (be *bsEnv) linkOverlapIssues(t *testing.T) []*IssueDetail {
	t.Helper()
	var issues []*IssueDetail
	for _, n := range []int{60, 61} {
		iss, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Type: "task", Title: fmt.Sprintf("Task %d", n)})
		if err != nil {
			t.Fatal(err)
		}
		linkPRToIssue(t, be, iss.ID, be.pr(n))
		issues = append(issues, iss)
	}
	return issues
}

// relateOverlap links a new issue to each pull request, #61's following #60's.
func (be *bsEnv) relateOverlap(t *testing.T) {
	t.Helper()
	issues := be.linkOverlapIssues(t)
	if err := be.s.AddRelation(be.ctx, be.admin, issues[1].Key, "follows", issues[0].Key); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
}

func (be *bsEnv) detectOverlap(t *testing.T) {
	t.Helper()
	if _, err := be.s.DetectPROverlaps(be.ctx, be.pr(60).ID); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
}

func (be *bsEnv) overlap(t *testing.T) *PROverlap {
	t.Helper()
	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(60).ID)
	if err != nil || len(ovs) != 1 {
		t.Fatalf("overlaps = %+v err=%v, want one", ovs, err)
	}
	return ovs[0]
}

func (be *bsEnv) keepSeparate(t *testing.T) {
	t.Helper()
	be.endRound(be.overlap(t).RunnerJobID, "done", "", map[string]any{
		"structured": PROverlapDecision{Action: PROverlapActionKeepSeparate, GoalAlignment: "Independent.", ArchitecturePlan: "None.", Summary: "Keep separate."},
		"pushed":     false,
	})
	be.s.Wait()
	be.wantDecided(t, "after the decision")
}

// wantDecided: the pair is still resolved as keep_separate, at both current
// heads, and holds nothing.
func (be *bsEnv) wantDecided(t *testing.T, when string) {
	t.Helper()
	ov := be.overlap(t)
	if ov.Status != proverlap.StatusResolved || ov.Action != proverlap.ActionKeepSeparate {
		t.Fatalf("%s: overlap = %s/%s action %q, want resolved keep_separate", when, ov.Status, ov.Stage, ov.Action)
	}
	if ov.LowHeadSHA != be.pr(60).HeadSHA || ov.HighHeadSHA != be.pr(61).HeadSHA {
		t.Fatalf("%s: recorded heads %s/%s are not the current ones", when, ov.LowHeadSHA, ov.HighHeadSHA)
	}
	be.wantHeld(t, false, when)
}

func (be *bsEnv) wantReopened(t *testing.T, when string) {
	t.Helper()
	if ov := be.overlap(t); ov.Status != proverlap.StatusQueued || ov.Stage != proverlap.StageAssess {
		t.Fatalf("%s: overlap = %s/%s, want a queued assessment", when, ov.Status, ov.Stage)
	}
	be.wantHeld(t, true, when)
}

func (be *bsEnv) wantHeld(t *testing.T, held bool, when string) {
	t.Helper()
	why, err := be.s.mergeOverlapHold(be.ctx, be.pr(60))
	if err != nil || (why != "") != held {
		t.Fatalf("%s: merge hold = %q err=%v, want held=%v", when, why, err, held)
	}
}

// pushOverlap pushes a head whose diff touches files at line.
func (be *bsEnv) pushOverlap(t *testing.T, n int, sha string, line int, files ...string) {
	t.Helper()
	setOverlapDiff(be, sha, overlapTouch(line, files...))
	be.overlapPush(n, sha)
}

// WP-2770: a push that changes nothing the keep_separate decision weighed must
// not queue another assessment, on either side, however often it happens.
func TestPROverlapKeepSeparateSurvivesPushes(t *testing.T) {
	be := decidedOverlapEnv(t, true)
	be.keepSeparate(t)
	jobs := len(overlapReconcileJobs(t, be))

	be.pushOverlap(t, 60, "60bbb", 12, "a.go", "b.go", "only60.go", "more60.go")
	be.wantDecided(t, "after a push to #60")
	be.pushOverlap(t, 61, "61bbb", 310, "a.go", "b.go")
	be.wantDecided(t, "after a push to #61")
	// b.go leaves the pair and comes back: the decision already weighed it.
	be.pushOverlap(t, 60, "60ccc", 12, "a.go")
	be.wantDecided(t, "after b.go left")
	be.pushOverlap(t, 60, "60ddd", 12, "a.go", "b.go")
	be.wantDecided(t, "after b.go returned")
	if got := len(overlapReconcileJobs(t, be)); got != jobs {
		t.Fatalf("pushes queued %d more reconciliation jobs", got-jobs)
	}
}

func TestPROverlapKeepSeparateReopensOnWhatItDidNotWeigh(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *bsEnv){
		"new shared file": func(t *testing.T, be *bsEnv) {
			be.pushOverlap(t, 60, "60bbb", 10, "a.go", "b.go", "only61.go")
		},
		"new hunk conflict": func(t *testing.T, be *bsEnv) {
			be.pushOverlap(t, 60, "60bbb", 300, "a.go")
		},
		"new shared file on #61": func(t *testing.T, be *bsEnv) {
			be.pushOverlap(t, 61, "61bbb", 300, "a.go", "b.go", "only60.go")
		},
		"new hunk conflict on #61": func(t *testing.T, be *bsEnv) {
			be.pushOverlap(t, 61, "61bbb", 10, "a.go")
		},
		"new relation": func(t *testing.T, be *bsEnv) {
			be.relateOverlap(t)
			be.pushOverlap(t, 60, "60bbb", 10, "a.go", "b.go")
		},
		"another shared base": func(t *testing.T, be *bsEnv) {
			setOverlapDiff(be, "60bbb", overlapTouch(10, "a.go", "b.go"))
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'develop' WHERE number IN (60, 61)`); err != nil {
				t.Fatal(err)
			}
			be.overlapPush(60, "60bbb")
		},
		"forced check": func(t *testing.T, be *bsEnv) {
			if _, err := be.s.TriggerPROverlapCheck(be.ctx, be.admin, be.pr(60).ID); err != nil {
				t.Fatal(err)
			}
			be.s.Wait()
		},
	} {
		t.Run(name, func(t *testing.T) {
			be := decidedOverlapEnv(t, false)
			be.keepSeparate(t)
			change(t, be)
			be.wantReopened(t, name)
		})
	}
}

// Removing a relation at unchanged heads must not shrink the files the decision
// weighed to what the pair shares today.
func TestPROverlapKeepSeparateBaselineSurvivesRemovedRelation(t *testing.T) {
	be := decidedOverlapEnv(t, true)
	be.keepSeparate(t)
	be.pushOverlap(t, 60, "60bbb", 12, "a.go")
	be.wantDecided(t, "after b.go left")
	if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM issue_relations WHERE kind = 'follows'`); err != nil {
		t.Fatal(err)
	}
	be.detectOverlap(t)
	if ov := be.overlap(t); len(ov.Relations) != 0 {
		t.Fatalf("relations = %+v, want the removed one gone", ov.Relations)
	}
	be.pushOverlap(t, 60, "60ccc", 12, "a.go", "b.go")
	be.wantDecided(t, "after b.go returned")
}

// A push whose files can't be known leaves a decided row at the heads it was
// compared at, so a conflict in that push is still found once it can be read.
func TestPROverlapUnknownFilesDoNotAdvanceDecidedRow(t *testing.T) {
	for _, decided := range []string{proverlap.StatusResolved, proverlap.StatusDismissed} {
		for name, readErr := range map[string]error{"unreadable": errors.New("forge down"), "too large": errDiffTooLarge} {
			t.Run(decided+" "+name, func(t *testing.T) {
				be := decidedOverlapEnv(t, true)
				if decided == proverlap.StatusResolved {
					be.keepSeparate(t)
				} else if _, err := be.s.DismissPROverlap(be.ctx, be.admin, be.overlap(t).ID, "fine"); err != nil {
					t.Fatal(err)
				}
				be.setDiffErr("60bbb", readErr)
				be.pushOverlap(t, 60, "60bbb", 300, "a.go")
				if ov := be.overlap(t); ov.Status != decided || ov.LowHeadSHA != "60aaa" {
					t.Fatalf("overlap = %s at %s, want %s still at 60aaa", ov.Status, ov.LowHeadSHA, decided)
				}
				be.setDiffErr("60bbb", nil)
				be.pushOverlap(t, 60, "60ccc", 300, "a.go")
				be.wantReopened(t, "after a readable push that conflicts")
			})
		}
	}
}

func (be *bsEnv) setDiffErr(sha string, err error) {
	be.sg.mu.Lock()
	defer be.sg.mu.Unlock()
	if be.sg.diffErr == nil {
		be.sg.diffErr = map[string]error{}
	}
	be.sg.diffErr[sha] = err
}

// WP-2770: an agent clears a routine hold itself; it leaves a record, and later
// pushes don't bring the hold back until the pair really conflicts.
func TestPROverlapAgentClearsRoutineHold(t *testing.T) {
	for name, actor := range map[string]func(*bsEnv) *Actor{
		"agent":       func(be *bsEnv) *Actor { return &Actor{User: be.admin.User, Agent: "claude"} },
		"agent shell": func(be *bsEnv) *Actor { return &Actor{User: be.admin.User, AgentEnv: "claude"} },
	} {
		t.Run(name, func(t *testing.T) {
			be := decidedOverlapEnv(t, false)
			ov := be.overlap(t)
			be.wantHeld(t, true, "before")
			got, err := be.s.DismissPROverlap(be.ctx, actor(be), ov.ID, "git merge-tree merges both cleanly")
			if err != nil {
				t.Fatal(err)
			}
			be.s.Wait()
			if got.Status != proverlap.StatusDismissed {
				t.Fatalf("status = %q, want dismissed", got.Status)
			}
			be.wantHeld(t, false, "after the agent cleared it")
			if st := be.jobState(ov.RunnerJobID); st != "cancelled" {
				t.Fatalf("assessment job is %q, want cancelled", st)
			}
			var detail string
			if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT detail FROM audit_log WHERE action = 'pr.reconcile' ORDER BY id DESC LIMIT 1`).Scan(&detail); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{actor(be).CreditAgent(), "git merge-tree merges both cleanly", "60aaa", "61aaa", "main", "a.go", "no hunk conflict"} {
				if !strings.Contains(detail, want) {
					t.Errorf("audit detail %q lacks %q", detail, want)
				}
			}
			be.pushOverlap(t, 60, "60bbb", 12, "a.go", "b.go")
			if ov := be.overlap(t); ov.Status != proverlap.StatusDismissed {
				t.Fatalf("a push without a conflict brought the hold back: %q", ov.Status)
			}
			be.pushOverlap(t, 60, "60ccc", 300, "a.go")
			be.wantReopened(t, "after a push that conflicts")
		})
	}
}

// Everything but a routine, freshly verified hold stays closed to agents, and
// each refusal says what to do instead.
func TestPROverlapAgentCannotClearOtherHolds(t *testing.T) {
	set := func(sql string) func(*testing.T, *bsEnv) {
		return func(t *testing.T, be *bsEnv) {
			if _, err := be.s.db.W.ExecContext(be.ctx, sql); err != nil {
				t.Fatal(err)
			}
		}
	}
	escalate := func(t *testing.T, be *bsEnv) {
		be.endRound(be.overlap(t).RunnerJobID, "done", "", map[string]any{
			"structured": PROverlapDecision{Action: PROverlapActionEscalate, NeedsHumanReason: "x", GoalAlignment: "g", ArchitecturePlan: "p", Summary: "s"}, "pushed": false,
		})
		be.s.Wait()
	}
	agent := func(be *bsEnv) *Actor { return &Actor{User: be.admin.User, Agent: "claude"} }
	for _, tc := range []struct {
		name   string
		setup  func(*testing.T, *bsEnv)
		actor  func(*bsEnv) *Actor
		reason string
		want   string
	}{
		{name: "needs_person", want: "wp request ask", setup: escalate},
		{name: "open request", want: "wp request ask", setup: func(t *testing.T, be *bsEnv) {
			escalate(t, be)
			set(`UPDATE pr_overlaps SET status = 'queued', stage = 'assess'`)(t, be)
			if be.overlap(t).RequestID == 0 {
				t.Fatal("setup: no request")
			}
		}},
		{name: "stage 2", want: "wp request ask", setup: set(`UPDATE pr_overlaps SET status = 'applying', stage = 'apply'`)},
		{name: "pushed stack", want: "wp request ask", setup: set(`UPDATE pr_overlaps SET status = 'applying', stage = 'retarget'`)},
		{name: "recorded conflict", want: "hunk conflict", setup: set(`UPDATE pr_overlaps SET conflict_files_json = '["a.go"]'`)},
		{name: "unrecorded conflict", want: "hunk conflict", setup: func(t *testing.T, be *bsEnv) {
			setOverlapDiffNow(be, "60aaa", overlapTouch(300, "a.go", "b.go"))
		}},
		{name: "stale recorded head", want: "every few minutes", setup: set(`UPDATE pr_overlaps SET low_head_sha = 'old'`)},
		{name: "forge moved on", want: "every few minutes", setup: func(t *testing.T, be *bsEnv) {
			be.sg.mu.Lock()
			defer be.sg.mu.Unlock()
			be.sg.prs[mk(be.f, "me/app", 60)].HeadSHA = "60zzz"
		}},
		{name: "forge base moved on", want: "every few minutes", setup: func(t *testing.T, be *bsEnv) {
			be.sg.mu.Lock()
			defer be.sg.mu.Unlock()
			be.sg.prs[mk(be.f, "me/app", 60)].BaseRef = "develop"
		}},
		{name: "unrecorded relation", want: "every few minutes", setup: func(t *testing.T, be *bsEnv) {
			issues := be.linkOverlapIssues(t)
			if _, err := be.s.db.W.ExecContext(be.ctx,
				`INSERT INTO issue_relations(source_id, target_id, kind, created_at) VALUES (?, ?, 'follows', 1)`,
				issues[1].ID, issues[0].ID); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unreadable diff", want: "every few minutes", setup: func(t *testing.T, be *bsEnv) { be.setDiffErr("60aaa", errors.New("down")) }},
		{name: "empty diff", want: "every few minutes", setup: func(t *testing.T, be *bsEnv) { setOverlapDiffNow(be, "60aaa", "") }},
		{name: "binary", want: "hunk conflict", setup: func(t *testing.T, be *bsEnv) {
			for _, sha := range []string{"60aaa", "61aaa"} {
				setOverlapDiffNow(be, sha, overlapTouch(10, "only"+sha+".go")+
					"diff --git a/logo.png b/logo.png\nindex 1111111.."+sha[:2]+"22222 100644\nBinary files a/logo.png and b/logo.png differ\n")
			}
		}},
		{name: "renamed and edited at the same lines", want: "hunk conflict", setup: func(t *testing.T, be *bsEnv) {
			setOverlapDiffNow(be, "60aaa", overlapMoved(300, "a.go", "moved.go"))
		}},
		{name: "renamed and edited elsewhere", want: "doesn't show", setup: func(t *testing.T, be *bsEnv) {
			setOverlapDiffNow(be, "60aaa", overlapMoved(10, "a.go", "moved.go"))
		}},
		{name: "renamed onto a shared file", want: "doesn't show", setup: func(t *testing.T, be *bsEnv) {
			setOverlapDiffNow(be, "60aaa", "diff --git a/old.go b/a.go\nsimilarity index 100%\nrename from old.go\nrename to a.go\n"+overlapTouch(10, "b.go"))
		}},
		{name: "recorded files gone from the diff", want: "doesn't show", setup: func(t *testing.T, be *bsEnv) {
			setOverlapDiffNow(be, "60aaa", overlapTouch(10, "only60.go"))
		}},
		{name: "other base version", want: "different versions", setup: func(t *testing.T, be *bsEnv) {
			setOverlapDiffNow(be, "60aaa", strings.ReplaceAll(overlapTouch(10, "a.go", "b.go"), "index 1111111", "index 2222222"))
		}},
		{name: "unnamed base version", want: "different versions", setup: func(t *testing.T, be *bsEnv) {
			setOverlapDiffNow(be, "60aaa", strings.ReplaceAll(overlapTouch(10, "a.go", "b.go"), "index ", "x "))
		}},
		{name: "too large", want: "too large", setup: func(t *testing.T, be *bsEnv) { be.setDiffErr("60aaa", errDiffTooLarge) }},
		{name: "no reason", want: "-m", reason: "-"},
		{name: "blank reason", want: "-m", reason: " \t\n "},
		{name: "automation", want: "for people", actor: func(be *bsEnv) *Actor {
			return &Actor{User: be.admin.User, Automation: &AutomationRef{ID: 1}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := decidedOverlapEnv(t, false)
			if tc.setup != nil {
				tc.setup(t, be)
			}
			who, reason := agent, "merges cleanly"
			if tc.actor != nil {
				who = tc.actor
			}
			if tc.reason != "" {
				reason = strings.TrimPrefix(tc.reason, "-")
			}
			before := be.overlap(t)
			_, err := be.s.DismissPROverlap(be.ctx, who(be), before.ID, reason)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal naming %q", err, tc.want)
			}
			if after := be.overlap(t); after.Status != before.Status || after.RunnerJobID != before.RunnerJobID || after.OutcomeNote != before.OutcomeNote {
				t.Fatalf("a refused dismissal changed the row: %+v -> %+v", before, after)
			}
			// A person acting directly is not limited by any of it.
			if _, err := be.s.DismissPROverlap(be.ctx, be.admin, before.ID, ""); err != nil {
				t.Fatalf("person: %v", err)
			}
		})
	}
}

func setOverlapDiffNow(be *bsEnv, sha, diff string) {
	be.sg.mu.Lock()
	defer be.sg.mu.Unlock()
	be.sg.diffs[sha] = diff
}

// What changes while the agent's evidence is being read voids it: the record and
// both pull requests must still be at the heads that were compared, and the hold
// must still be a routine one.
func TestPROverlapAgentDismissRefusedWhenPairChangesDuringCheck(t *testing.T) {
	for _, tc := range []struct{ name, sql, want, status string }{
		{"head moves", `UPDATE pull_requests SET head_sha = '60zzz' WHERE number = 60`, "every few minutes", proverlap.StatusQueued},
		{"escalated", `UPDATE pr_overlaps SET status = 'needs_person'`, "wp request ask", proverlap.StatusNeedsPerson},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := decidedOverlapEnv(t, false)
			id := be.overlap(t).ID
			hook := &overlapHookForge{shipForge: be.sg}
			hook.onDiff = func(string) { _, _ = be.s.db.W.ExecContext(context.Background(), tc.sql) }
			be.s.Forges = hook
			if _, err := be.s.DismissPROverlap(be.ctx, &Actor{User: be.admin.User, Agent: "claude"}, id, "merges cleanly"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal naming %q", err, tc.want)
			}
			if ov := be.overlap(t); ov.Status != tc.status {
				t.Fatalf("status = %q, want the hold kept as %s", ov.Status, tc.status)
			}
		})
	}
}

// lagging60Forge still has #60's diff ref at sha.
type lagging60Forge struct {
	*shipForge
	sha string
}

func (f *lagging60Forge) PRDiffHead(ctx context.Context, fg *Forge, repo string, number int) (string, error) {
	if number == 60 {
		return f.sha, nil
	}
	return f.shipForge.PRDiffHead(ctx, fg, repo, number)
}

// WP-2567 on a decided pair: right after a push the forge may still serve the
// previous head's diff. The decision must not move to the new head on it, or
// the conflict that push brought would never be found; nor may an agent clear
// a hold on it.
func TestPROverlapLaggingDiffRefIsNotEvidence(t *testing.T) {
	lag := func(be *bsEnv, sha string) { be.s.Forges = &lagging60Forge{shipForge: be.sg, sha: sha} }
	t.Run("push", func(t *testing.T) {
		be := decidedOverlapEnv(t, true)
		be.keepSeparate(t)
		lag(be, "60aaa")
		be.pushOverlap(t, 60, "60bbb", 12, "a.go") // the old head's harmless diff
		if ov := be.overlap(t); ov.Status != proverlap.StatusResolved || ov.LowHeadSHA != "60aaa" {
			t.Fatalf("overlap = %s at %s, want resolved still at 60aaa", ov.Status, ov.LowHeadSHA)
		}
		be.s.Forges = be.sg
		setOverlapDiffNow(be, "60bbb", overlapTouch(300, "a.go"))
		be.detectOverlap(t)
		be.wantReopened(t, "once the diff ref caught up")
	})
	t.Run("agent dismissal", func(t *testing.T) {
		be := decidedOverlapEnv(t, false)
		lag(be, "60old")
		if _, err := be.s.DismissPROverlap(be.ctx, &Actor{User: be.admin.User, Agent: "claude"}, be.overlap(t).ID, "merges cleanly"); err == nil {
			t.Fatal("an agent cleared the hold on another commit's diff")
		}
		be.wantHeld(t, true, "after the refusal")
	})
}

// While the diff ref lags, other features still see the diff the forge serves,
// but it isn't kept as the new head's.
func TestPRFilesFromLaggingDiffRefAreNotKept(t *testing.T) {
	be := decidedOverlapEnv(t, false)
	be.s.Forges = &lagging60Forge{shipForge: be.sg, sha: "60aaa"}
	be.pushOverlap(t, 60, "60bbb", 12, "old.go")
	pr := be.pr(60)
	be.s.loadPRFiles(be.ctx, pr)
	if !pr.filesKnown || strings.Join(pr.files, ",") != "old.go" {
		t.Fatalf("files while the ref lags = %v known=%v, want what the forge serves", pr.files, pr.filesKnown)
	}
	be.setDiffErr("60bbb", errDiffTooLarge)
	pr = be.pr(60)
	be.s.loadPRFiles(be.ctx, pr)
	if pr.filesKnown || !pr.tooLarge {
		t.Fatalf("too large while the ref lags: files known=%v too large=%v", pr.filesKnown, pr.tooLarge)
	}
	be.setDiffErr("60bbb", nil)
	be.s.Forges = be.sg
	setOverlapDiffNow(be, "60bbb", overlapTouch(12, "new.go"))
	pr = be.pr(60)
	be.s.loadPRFiles(be.ctx, pr)
	if !pr.filesKnown || strings.Join(pr.files, ",") != "new.go" {
		t.Fatalf("files once the ref caught up = %v known=%v, want new.go", pr.files, pr.filesKnown)
	}
}

// An empty answer is no comparison: the decision stays at the heads last
// compared, and the conflict is found once the forge serves the diff.
func TestPROverlapEmptyDiffDoesNotAdvanceDecidedRow(t *testing.T) {
	stays := func(t *testing.T, be *bsEnv) {
		t.Helper()
		if ov := be.overlap(t); ov.Status != proverlap.StatusResolved || ov.LowHeadSHA != "60aaa" {
			t.Fatalf("overlap = %s at %s, want resolved still at 60aaa", ov.Status, ov.LowHeadSHA)
		}
	}
	t.Run("files", func(t *testing.T) {
		be := decidedOverlapEnv(t, true)
		be.keepSeparate(t)
		setOverlapDiff(be, "60bbb", "")
		be.overlapPush(60, "60bbb")
		stays(t, be)
		setOverlapDiffNow(be, "60bbb", overlapTouch(300, "a.go"))
		be.detectOverlap(t)
		be.wantReopened(t, "once the diff is served")
	})
	t.Run("hunks", func(t *testing.T) {
		be := decidedOverlapEnv(t, true)
		be.keepSeparate(t)
		setOverlapDiff(be, "60bbb", overlapTouch(300, "a.go"))
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET head_sha = '60bbb' WHERE number = 60`); err != nil {
			t.Fatal(err)
		}
		be.sg.mu.Lock()
		be.sg.prs[mk(be.f, "me/app", 60)].HeadSHA = "60bbb"
		be.sg.mu.Unlock()
		be.s.loadPRFiles(be.ctx, be.pr(60))
		setOverlapDiffNow(be, "60bbb", "")
		be.detectOverlap(t)
		stays(t, be)
		setOverlapDiffNow(be, "60bbb", overlapTouch(300, "a.go"))
		be.detectOverlap(t)
		be.wantReopened(t, "once the diff is served")
	})
}

// A conflict the decision weighed stays weighed while it lasts; once it is
// gone, its return is news.
func TestPROverlapKeepSeparateReopensOnReturningConflict(t *testing.T) {
	be := decidedOverlapEnv(t, false)
	be.pushOverlap(t, 60, "60bbb", 300, "a.go", "b.go")
	if ov := be.overlap(t); len(ov.ConflictFiles) != 2 {
		t.Fatalf("setup: conflicts = %v", ov.ConflictFiles)
	}
	be.keepSeparate(t)
	be.pushOverlap(t, 60, "60ccc", 301, "a.go", "b.go")
	be.wantDecided(t, "while the weighed conflict lasts")
	be.pushOverlap(t, 60, "60ddd", 10, "a.go", "b.go")
	be.wantDecided(t, "after the conflict went away")
	be.pushOverlap(t, 60, "60eee", 300, "a.go", "b.go")
	be.wantReopened(t, "after the conflict came back")
}

// What an agent cleared rests on the files and relations it was cleared with; a
// person's dismissal stands until the pair conflicts.
func TestPROverlapAgentClearedHoldReopensOnWhatItDidNotCompare(t *testing.T) {
	changes := map[string]func(*testing.T, *bsEnv){
		"new shared file": func(t *testing.T, be *bsEnv) {
			be.pushOverlap(t, 60, "60bbb", 10, "a.go", "b.go", "only61.go")
		},
		"new relation": func(t *testing.T, be *bsEnv) {
			be.relateOverlap(t)
			be.detectOverlap(t)
		},
	}
	for name, change := range changes {
		for _, byAgent := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s agent=%v", name, byAgent), func(t *testing.T) {
				be := decidedOverlapEnv(t, false)
				// A decision made and reopened earlier doesn't change whose dismissal this is.
				be.keepSeparate(t)
				be.pushOverlap(t, 61, "61bbb", 300, "a.go", "b.go", "only61.go", "only60.go")
				be.pushOverlap(t, 60, "60abc", 10, "a.go", "b.go", "only60.go")
				be.wantReopened(t, "setup")
				actor := be.admin
				if byAgent {
					actor = &Actor{User: be.admin.User, Agent: "claude"}
				}
				if _, err := be.s.DismissPROverlap(be.ctx, actor, be.overlap(t).ID, "independent"); err != nil {
					t.Fatal(err)
				}
				be.s.Wait()
				change(t, be)
				if byAgent {
					be.wantReopened(t, name)
				} else if ov := be.overlap(t); ov.Status != proverlap.StatusDismissed {
					t.Fatalf("overlap = %s, want the person's dismissal kept", ov.Status)
				}
			})
		}
	}
}

func TestPROverlapAgentClearNamesRelations(t *testing.T) {
	be := decidedOverlapEnv(t, true)
	got, err := be.s.DismissPROverlap(be.ctx, &Actor{User: be.admin.User, Agent: "claude"}, be.overlap(t).ID, "independent")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.OutcomeNote, "follows") {
		t.Fatalf("note %q doesn't say the pair is linked", got.OutcomeNote)
	}
}

func TestPROverlapAgentClearByStatus(t *testing.T) {
	for status, ok := range map[string]bool{
		proverlap.StatusDetected: true, proverlap.StatusRunning: true,
		proverlap.StatusResolved: false, proverlap.StatusDismissed: false, proverlap.StatusReconciled: false, proverlap.StatusFailed: false,
	} {
		t.Run(status, func(t *testing.T) {
			be := decidedOverlapEnv(t, false)
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET status = ?`, status); err != nil {
				t.Fatal(err)
			}
			_, err := be.s.DismissPROverlap(be.ctx, &Actor{User: be.admin.User, Agent: "claude"}, be.overlap(t).ID, "independent")
			if ok && err != nil || !ok && (err == nil || !strings.Contains(err.Error(), "holds nothing")) {
				t.Fatalf("err = %v, want cleared=%v", err, ok)
			}
		})
	}
}

// A pair that stops overlapping altogether drops the conflicts and relations it
// was decided with, like one that still shares a file: either coming back is new.
func TestPROverlapKeepSeparateReopensAfterPairStoppedOverlapping(t *testing.T) {
	t.Run("conflict", func(t *testing.T) {
		be := decidedOverlapEnv(t, false)
		be.pushOverlap(t, 60, "60bbb", 300, "a.go", "b.go")
		if ov := be.overlap(t); len(ov.ConflictFiles) != 2 {
			t.Fatalf("setup: conflicts = %v", ov.ConflictFiles)
		}
		be.keepSeparate(t)
		be.pushOverlap(t, 60, "60ccc", 300, "only60.go")
		if ov := be.overlap(t); ov.Status != proverlap.StatusResolved || ov.Action != proverlap.ActionKeepSeparate {
			t.Fatalf("overlap = %s action %q, want the decision kept", ov.Status, ov.Action)
		}
		be.wantHeld(t, false, "while nothing is shared")
		be.pushOverlap(t, 60, "60ddd", 300, "a.go", "b.go")
		be.wantReopened(t, "after the conflict came back")
	})
	t.Run("no conflict", func(t *testing.T) {
		be := decidedOverlapEnv(t, false)
		be.keepSeparate(t)
		be.pushOverlap(t, 60, "60bbb", 10, "only60.go")
		be.pushOverlap(t, 60, "60ccc", 12, "a.go", "b.go")
		be.wantDecided(t, "after the files it weighed came back")
	})
	t.Run("relation first seen while apart", func(t *testing.T) {
		be := decidedOverlapEnv(t, false)
		be.pushOverlap(t, 60, "60bbb", 300, "a.go", "b.go")
		be.keepSeparate(t)
		issues := be.linkOverlapIssues(t)
		be.s.Wait()
		be.wantDecided(t, "after linking issues without a relation")
		// Written directly, so no check runs before the push that parts them.
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO issue_relations(source_id, target_id, kind, created_at) VALUES (?, ?, 'relates', 1)`, issues[1].ID, issues[0].ID); err != nil {
			t.Fatal(err)
		}
		be.pushOverlap(t, 60, "60ccc", 300, "only60.go")
		if ov := be.overlap(t); len(ov.Relations) != 0 || len(ov.ConflictFiles) != 0 {
			t.Fatalf("while apart: relations %v conflicts %v, want neither recorded", ov.Relations, ov.ConflictFiles)
		}
		be.pushOverlap(t, 60, "60ddd", 10, "a.go", "b.go")
		be.wantReopened(t, "once they overlap with a relation it didn't weigh")
	})
	t.Run("relation", func(t *testing.T) {
		be := decidedOverlapEnv(t, true)
		be.keepSeparate(t)
		rel := be.overlap(t).Relations[0]
		if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM issue_relations WHERE kind = 'follows'`); err != nil {
			t.Fatal(err)
		}
		be.pushOverlap(t, 60, "60bbb", 10, "only60.go")
		if err := be.s.AddRelation(be.ctx, be.admin, rel.SourceIssue, "follows", rel.TargetIssue); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.detectOverlap(t)
		be.wantReopened(t, "after the relation came back")
	})
}

// A row can still carry keep_separate from a decision that was reopened before
// a reset cleared it. A person's dismissal of one is a person's all the same.
func TestPROverlapPersonDismissalOfReopenedRowStands(t *testing.T) {
	be := decidedOverlapEnv(t, false)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET action = 'keep_separate'`); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.DismissPROverlap(be.ctx, be.admin, be.overlap(t).ID, "fine"); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.pushOverlap(t, 60, "60bbb", 10, "a.go", "b.go", "only61.go")
	if ov := be.overlap(t); ov.Status != proverlap.StatusDismissed {
		t.Fatalf("overlap = %s, want the person's dismissal kept", ov.Status)
	}
}

// An open pull request whose diff reads empty is one the forge hasn't made yet:
// it doesn't end an undecided hold.
func TestPROverlapEmptyDiffKeepsUndecidedHold(t *testing.T) {
	be := decidedOverlapEnv(t, false)
	setOverlapDiff(be, "60bbb", "")
	be.overlapPush(60, "60bbb")
	be.wantReopened(t, "after a push whose diff is still empty")
	setOverlapDiffNow(be, "60bbb", overlapTouch(10, "only60.go"))
	be.detectOverlap(t)
	be.wantHeld(t, false, "once the diff shows nothing shared")
}

// Both changing a lockfile was never an overlap, so it doesn't undo a decision.
func TestPROverlapKeepSeparateSurvivesSharedLockfile(t *testing.T) {
	be := decidedOverlapEnv(t, true)
	be.keepSeparate(t)
	be.pushOverlap(t, 60, "60bbb", 10, "a.go", "b.go", "go.sum")
	be.pushOverlap(t, 61, "61bbb", 300, "a.go", "b.go", "go.sum")
	be.wantDecided(t, "after both changed go.sum")
}

// A push that renames a shared file is held against the file's old name, where
// the other pull request still changes it.
func TestPROverlapKeepSeparateAndRenames(t *testing.T) {
	be := decidedOverlapEnv(t, true)
	be.keepSeparate(t)
	setOverlapDiff(be, "60bbb", overlapMoved(10, "a.go", "moved.go")+overlapTouch(10, "b.go"))
	be.overlapPush(60, "60bbb")
	be.wantDecided(t, "after a rename away from #61's lines")
	setOverlapDiff(be, "60ccc", overlapMoved(300, "a.go", "moved.go")+overlapTouch(10, "b.go"))
	be.overlapPush(60, "60ccc")
	be.wantReopened(t, "after a rename that edits #61's lines")
}

// GitLab's diffs (glDiff) name both paths of a renamed file and carry no
// "rename from" line.
func TestPROverlapKeepSeparateReopensOnGitLabRename(t *testing.T) {
	be := decidedOverlapEnv(t, true)
	be.keepSeparate(t)
	var diff []string
	for line := range strings.Lines(overlapMoved(300, "a.go", "moved.go") + overlapTouch(10, "b.go")) {
		if !strings.HasPrefix(line, "rename ") && !strings.HasPrefix(line, "similarity ") {
			diff = append(diff, line)
		}
	}
	setOverlapDiff(be, "60bbb", strings.Join(diff, ""))
	be.overlapPush(60, "60bbb")
	be.wantReopened(t, "after a rename that edits #61's lines")
}

// A relation added while the assessment runs isn't one its decision weighed.
func TestPROverlapRelationAddedDuringAssessmentReopens(t *testing.T) {
	be := decidedOverlapEnv(t, false)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET status = 'running'`); err != nil {
		t.Fatal(err)
	}
	be.relateOverlap(t)
	be.detectOverlap(t)
	if ov := be.overlap(t); ov.Status != proverlap.StatusRunning {
		t.Fatalf("overlap = %s, want the running assessment left alone", ov.Status)
	}
	be.endRound(be.overlap(t).RunnerJobID, "done", "", map[string]any{
		"structured": PROverlapDecision{Action: PROverlapActionKeepSeparate, GoalAlignment: "Independent.", ArchitecturePlan: "None.", Summary: "Keep separate."},
		"pushed":     false,
	})
	be.s.Wait()
	be.detectOverlap(t)
	be.wantReopened(t, "after a decision that didn't see the relation")
	be.keepSeparate(t)
	be.detectOverlap(t)
	be.wantDecided(t, "after a decision that did")
}

// The evidence an agent's clearance records is read by everyone who can view
// the project, so it names no issue that some of them can't see.
func TestPROverlapAgentClearHidesUnseenRelations(t *testing.T) {
	for name, hide := range map[string]func(*bsEnv, *Actor) error{
		"draft": func(be *bsEnv, _ *Actor) error {
			_, err := be.s.db.W.ExecContext(be.ctx, `UPDATE issues SET draft = 1 WHERE title = 'Task 61'`)
			return err
		},
		"other project": func(be *bsEnv, _ *Actor) error {
			other, err := be.s.CreateProject(be.ctx, be.admin, ProjectInput{Key: new("HID"), Name: new("Hidden")})
			if err != nil {
				return err
			}
			_, err = be.s.db.W.ExecContext(be.ctx, `UPDATE issues SET project_id = ? WHERE title = 'Task 61'`, other.ID)
			return err
		},
		// The agent works only in the repository's second project; readers of
		// the first see the note, readers of the second the audit entry.
		"second project of the repository": func(be *bsEnv, agent *Actor) error {
			other, err := be.s.CreateProject(be.ctx, be.admin, ProjectInput{Key: new("HID"), Name: new("Hidden")})
			if err != nil {
				return err
			}
			agent.User = be.user("bob", false).User
			if err := be.s.SetMember(be.ctx, be.admin, other.Key, "bob", "editor"); err != nil {
				return err
			}
			if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'me/app', 0)`, other.ID, be.f.ID); err != nil {
				return err
			}
			_, err = be.s.db.W.ExecContext(be.ctx, `UPDATE issues SET project_id = ? WHERE title IN ('Task 60', 'Task 61')`, other.ID)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			be := decidedOverlapEnv(t, true)
			ov := be.overlap(t)
			if len(ov.Relations) != 1 {
				t.Fatalf("setup: relations = %+v, want one", ov.Relations)
			}
			agent := &Actor{User: be.admin.User, Agent: "claude"}
			if err := hide(be, agent); err != nil {
				t.Fatal(err)
			}
			be.detectOverlap(t) // records the relation under the issues' present keys
			if ov = be.overlap(t); len(ov.Relations) != 1 {
				t.Fatalf("after hiding: relations = %+v, want one", ov.Relations)
			}
			if _, err := be.s.DismissPROverlap(be.ctx, agent, ov.ID, "independent"); err != nil {
				t.Fatal(err)
			}
			var detail string
			if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT detail FROM audit_log WHERE action = 'pr.reconcile' ORDER BY id DESC LIMIT 1`).Scan(&detail); err != nil {
				t.Fatal(err)
			}
			for where, text := range map[string]string{"note": be.overlap(t).OutcomeNote, "audit entry": detail} {
				if !strings.Contains(text, "a.go") || strings.Contains(text, "follows") {
					t.Errorf("%s %q should give the evidence without the hidden relation", where, text)
				}
			}
		})
	}
}

// A forced check that can't compare a decided pair says so: no later sweep
// reopens the decision in its place.
func TestPROverlapForcedCheckReportsUnreadableDecidedPair(t *testing.T) {
	for name, follows := range map[string]bool{"files only": false, "linked issues": true} {
		t.Run(name, func(t *testing.T) {
			be := decidedOverlapEnv(t, follows)
			be.keepSeparate(t)
			be.s.Forges = &lagging60Forge{shipForge: be.sg, sha: "60aaa"}
			be.pushOverlap(t, 60, "60bbb", 12, "a.go", "b.go")
			if _, err := be.s.TriggerPROverlapCheck(be.ctx, be.admin, be.pr(60).ID); err == nil || !strings.Contains(err.Error(), "#61") {
				t.Fatalf("forced check while #60's diff lags: err = %v, want one naming the pair not checked", err)
			}
			if ov := be.overlap(t); ov.Status != proverlap.StatusResolved || ov.LowHeadSHA != "60aaa" {
				t.Fatalf("overlap = %s at %s, want the decision kept at 60aaa", ov.Status, ov.LowHeadSHA)
			}
			be.s.Forges = be.sg
			setOverlapDiffNow(be, "60bbb", overlapTouch(12, "a.go", "b.go"))
			if _, err := be.s.TriggerPROverlapCheck(be.ctx, be.admin, be.pr(60).ID); err != nil {
				t.Fatal(err)
			}
			be.s.Wait()
			be.wantReopened(t, "once the diff can be read")
		})
	}
}

// A new relation reopens a decided pair, but only once its assessment can read
// both diffs: until then a forced check reports the pair too.
func TestPROverlapNewRelationReopensOnceDiffsAreReadable(t *testing.T) {
	be := decidedOverlapEnv(t, false)
	be.keepSeparate(t)
	be.s.Forges = &lagging60Forge{shipForge: be.sg, sha: "60aaa"}
	be.pushOverlap(t, 60, "60bbb", 12, "a.go", "b.go")
	be.relateOverlap(t)
	if _, err := be.s.TriggerPROverlapCheck(be.ctx, be.admin, be.pr(60).ID); err == nil || !strings.Contains(err.Error(), "#61") {
		t.Fatalf("forced check while #60's diff lags: err = %v, want one naming the pair not checked", err)
	}
	be.s.Forges = be.sg
	setOverlapDiffNow(be, "60bbb", overlapTouch(12, "a.go", "b.go"))
	be.detectOverlap(t)
	be.wantReopened(t, "once the diff can be read")
}

// A push whose diff can't be read yet must not lift the hold of a linked pair
// waiting for its assessment, nor delay the assessment once it can be read.
func TestPROverlapLaggingPushKeepsQueuedHold(t *testing.T) {
	be := decidedOverlapEnv(t, true)
	be.pushOverlap(t, 60, "60bbb", 300, "a.go", "b.go")
	be.wantReopened(t, "setup")
	want := be.overlap(t)
	be.s.Forges = &lagging60Forge{shipForge: be.sg, sha: "60bbb"}
	be.pushOverlap(t, 60, "60ccc", 300, "a.go")
	be.wantReopened(t, "while the diff lags")
	if got := be.overlap(t); !slices.Equal(got.ConflictFiles, want.ConflictFiles) || got.LowHeadSHA != "60bbb" {
		t.Fatalf("while the diff lags: conflicts %v at %s, want %v at 60bbb", got.ConflictFiles, got.LowHeadSHA, want.ConflictFiles)
	}
	be.s.Forges = be.sg
	setOverlapDiffNow(be, "60ccc", overlapTouch(300, "a.go"))
	be.detectOverlap(t)
	be.wantReopened(t, "once the diff can be read")
	if got := be.overlap(t); !slices.Equal(got.ConflictFiles, []string{"a.go"}) || got.LowHeadSHA != "60ccc" {
		t.Fatalf("once the diff can be read: conflicts %v at %s, want [a.go] at 60ccc", got.ConflictFiles, got.LowHeadSHA)
	}
}

// While a push's diff can't be read yet, a hold that outlives pushes keeps the
// files a person or a Stage-2 run is to weigh; the files are compared again
// once the diff can be read.
func TestPROverlapHeldRowKeepsFilesWhileDiffLags(t *testing.T) {
	for name, tc := range map[string]struct {
		set       string
		recompare bool // no job or stage work intervenes before the next sweep
	}{
		"needs_person":    {`status = 'needs_person'`, true},
		"pushed stack":    {`status = 'needs_person', stage = 'retarget'`, true},
		"unclaimed apply": {`status = 'applying', stage = 'apply', action = 'stack'`, false},
	} {
		t.Run(name, func(t *testing.T) {
			be := decidedOverlapEnv(t, true)
			be.pushOverlap(t, 60, "60bbb", 300, "a.go", "b.go")
			want := be.overlap(t)
			if len(want.ConflictFiles) != 2 || len(want.SharedFiles) != 2 {
				t.Fatalf("setup: want two conflicts, got %+v", want)
			}
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET `+tc.set); err != nil {
				t.Fatal(err)
			}
			be.s.Forges = &lagging60Forge{shipForge: be.sg, sha: "60bbb"}
			be.pushOverlap(t, 60, "60ccc", 300, "a.go")
			be.detectOverlap(t)
			got := be.overlap(t)
			if !slices.Equal(got.SharedFiles, want.SharedFiles) || !slices.Equal(got.ConflictFiles, want.ConflictFiles) ||
				got.Severity != want.Severity || !slices.Equal(got.Reasons, want.Reasons) {
				t.Fatalf("while the diff lags: %s, shared %v, conflicts %v, reasons %v; want %s, %v, %v, %v", got.Severity, got.SharedFiles, got.ConflictFiles, got.Reasons,
					want.Severity, want.SharedFiles, want.ConflictFiles, want.Reasons)
			}
			if !tc.recompare {
				return
			}
			be.s.Forges = be.sg
			setOverlapDiffNow(be, "60ccc", overlapTouch(300, "a.go"))
			be.detectOverlap(t)
			if got := be.overlap(t); got.Status != proverlap.StatusNeedsPerson || !slices.Equal(got.ConflictFiles, []string{"a.go"}) || got.LowHeadSHA != "60ccc" {
				t.Fatalf("once the diff can be read: %s at %s, conflicts %v; want needs_person at 60ccc, conflicts [a.go]", got.Status, got.LowHeadSHA, got.ConflictFiles)
			}
		})
	}
}

// Reopening a pair at the same heads when a diff can't be read must not wipe
// the shared and conflicting files already measured for those exact heads.
func TestPROverlapSameHeadReopenKeepsFilesWhenDiffUnreadable(t *testing.T) {
	be := decidedOverlapEnv(t, false)
	be.pushOverlap(t, 60, "60bbb", 300, "a.go", "b.go")
	want := be.overlap(t)
	if len(want.ConflictFiles) != 2 || len(want.SharedFiles) != 2 {
		t.Fatalf("setup: want two conflicts, got %+v", want)
	}
	be.keepSeparate(t)
	// Simulate an unread/too-large diff on the same heads when a new relation arrives.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET files = '', files_sha = '' WHERE number = 60`); err != nil {
		t.Fatal(err)
	}
	be.setDiffErr("60bbb", errDiffTooLarge)
	be.relateOverlap(t)
	be.detectOverlap(t)
	got := be.overlap(t)
	if got.Status != proverlap.StatusDetected || got.Stage != proverlap.StageAssess {
		t.Fatalf("overlap = %s/%s, want detected/assess while diff is unread", got.Status, got.Stage)
	}
	if !slices.Equal(got.SharedFiles, want.SharedFiles) || !slices.Equal(got.ConflictFiles, want.ConflictFiles) || got.Severity != want.Severity {
		t.Fatalf("reopened at same heads with unread diff: severity=%s shared=%v conflicts=%v; want %s %v %v",
			got.Severity, got.SharedFiles, got.ConflictFiles, want.Severity, want.SharedFiles, want.ConflictFiles)
	}
}
