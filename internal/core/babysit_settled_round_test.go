package core

import (
	"slices"
	"testing"
	"time"
)

// settledRoundEnv is a babysat pull request with two review comments and a
// round queued for them (WP-2620).
func settledRoundEnv(t *testing.T) (be *bsEnv, job int64, alice, dave *PRReviewComment) {
	t.Helper()
	be = newBabysitEnv(t)
	be.runnerOnline()
	at := time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC)
	be.sg.threads = []ReviewThread{
		{ID: "T1", Path: "app/export.go", Line: 4, Comments: []ThreadComment{{ID: "501", Author: "alice", Body: "This loop never ends when rows is empty.", SHA: "7777777aaaa", At: at}}},
		{ID: "T2", Path: "app/export.go", Line: 6, Comments: []ThreadComment{{ID: "511", Author: "dave", Body: "Typo: recieve.", SHA: "7777777aaaa", At: at}}},
	}
	be.sg.sm.Lock()
	be.sg.fileAt["7777777aaaa:app/export.go"] = "package app\n\nfunc Export(rows []Row) {\n\tfor {\n\t\tsend(rows)\n\t}\n}\n"
	be.sg.sm.Unlock()
	pr := be.open()
	be.start(pr)
	be.ci("7777777aaaa", CheckSuccess)
	jobs := be.jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs = %v, want one round for the comments", jobs)
	}
	return be, jobs[0], be.comment("501"), be.comment("511")
}

// takeRound has a runner take the round's job.
func (be *bsEnv) takeRound(job int64) {
	be.t.Helper()
	if _, err := be.s.db.W.Exec(`UPDATE runner_jobs SET state = 'running', started_at = ? WHERE id = ?`, be.clockNow().UnixMilli(), job); err != nil {
		be.t.Fatal(err)
	}
}

func (be *bsEnv) roundAgent(job int64) *Actor {
	a := *be.agent
	a.RunnerJob = job
	return &a
}

// Someone else settling the last of a round's comments takes back the round,
// queued or running: it would burn a runner on a pull request with nothing
// left to do, and post verdicts on what was settled already.
func TestExternalSettlementTakesBackRound(t *testing.T) {
	for _, running := range []bool{false, true} {
		name := map[bool]string{false: "queued", true: "running"}[running]
		t.Run(name, func(t *testing.T) {
			be, job, alice, dave := settledRoundEnv(t)
			if running {
				be.takeRound(job)
			}
			if _, err := be.s.DismissReviewComment(be.ctx, be.admin, alice.Ref, "Not for this pull request."); err != nil {
				t.Fatal(err)
			}
			be.s.Wait()
			if st := be.jobState(job); st != "running" && st != "queued" {
				t.Fatalf("job %s after one of two comments was settled, want it left alone", st)
			}
			if _, err := be.s.DismissReviewComment(be.ctx, be.admin, dave.Ref, "Not for this pull request."); err != nil {
				t.Fatal(err)
			}
			be.s.Wait()
			if st := be.jobState(job); st != "cancelled" {
				t.Fatalf("job is %s after every comment was settled, want cancelled", st)
			}
			b := be.babysit()
			if b.JobID != 0 || b.State == BabysitWorking {
				t.Fatalf("babysit after the round was taken back: job %d state %s (%q)", b.JobID, b.State, b.Wait)
			}
			if b.Round != 0 || len(b.Rounds) != 0 {
				t.Errorf("a taken-back round still counts: round %d, rounds %d", b.Round, len(b.Rounds))
			}
		})
	}
}

// A step that only looks again (a periodic one) never takes back a running
// round that merely looks done: it may be pushing.
func TestPlainStepKeepsRunningRound(t *testing.T) {
	be, job, alice, dave := settledRoundEnv(t)
	be.takeRound(job)
	// Both settled behind the server's back, as a webhook would leave them.
	for _, rc := range []*PRReviewComment{alice, dave} {
		if _, err := be.s.db.W.Exec(`UPDATE review_comments SET verdict = ? WHERE id = ?`, VerdictDismissed, rc.id); err != nil {
			t.Fatal(err)
		}
	}
	be.step()
	if st := be.jobState(job); st != "running" {
		t.Fatalf("job is %s after a plain step, want running", st)
	}
}

// The round itself settling its own comments is no reason to stop it.
func TestRoundSettlingItsOwnCommentsIsNotCancelled(t *testing.T) {
	be, job, alice, dave := settledRoundEnv(t)
	be.takeRound(job)
	round := be.roundAgent(job)
	if _, err := be.s.AckReviewComments(be.ctx, round, AckInput{IDs: []string{alice.Ref}, Verdict: VerdictRejected, Note: "It ends when rows is empty."}); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.DismissReviewComment(be.ctx, round, dave.Ref, "Not a typo."); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if st := be.jobState(job); st != "running" {
		t.Fatalf("the round that settled its own comments is %s, want running", st)
	}
	if b := be.babysit(); b.JobID != job {
		t.Fatalf("babysit dropped its running round: job %d", b.JobID)
	}
}

// A round that already fixed something may be about to push it: it is not
// cancelled when someone else settles the rest.
func TestRoundThatFixedIsNotCancelledByOthers(t *testing.T) {
	be, job, alice, dave := settledRoundEnv(t)
	be.takeRound(job)
	round := be.roundAgent(job)
	if _, err := be.s.AckReviewComments(be.ctx, round, AckInput{IDs: []string{alice.Ref}, Verdict: VerdictAccepted}); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.FixedReviewComments(be.ctx, round, FixedInput{IDs: []string{alice.Ref}}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if _, err := be.s.DismissReviewComment(be.ctx, be.admin, dave.Ref, "Not a typo."); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if st := be.jobState(job); st != "running" {
		t.Fatalf("a round that fixed a comment is %s once someone settled the other, want running", st)
	}
}

// An agent has no say on a pull request that merged or closed: a round that
// outlived it would post stale verdicts.
func TestAgentVerdictsRefusedOnMergedOrClosedPR(t *testing.T) {
	for _, state := range []string{"merged", "closed"} {
		t.Run(state, func(t *testing.T) {
			be, _, alice, dave := settledRoundEnv(t)
			if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = ? WHERE id = ?`, state, be.pr(7).ID); err != nil {
				t.Fatal(err)
			}
			reacted, posted := slices.Clone(be.sg.reacted()), len(be.sg.posted)
			before := be.comment("501").Verdict
			if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{alice.Ref}, Verdict: VerdictAccepted}); !IsInvalid(err) {
				t.Errorf("ack on a %s pull request: %v", state, err)
			}
			if _, err := be.s.FixedReviewComments(be.ctx, be.agent, FixedInput{IDs: []string{alice.Ref}}); !IsInvalid(err) {
				t.Errorf("fixed on a %s pull request: %v", state, err)
			}
			if _, err := be.s.DismissReviewComment(be.ctx, be.agent, dave.Ref, "Not a typo."); !IsInvalid(err) {
				t.Errorf("dismiss on a %s pull request: %v", state, err)
			}
			be.s.Wait()
			if got := be.comment("501").Verdict; got != before {
				t.Errorf("verdict went from %s to %s", before, got)
			}
			if r := be.sg.reacted(); !slices.Equal(r, reacted) || len(be.sg.posted) != posted {
				t.Errorf("the forge heard of it: reactions %v (was %v), posted %d (was %d)", r, reacted, len(be.sg.posted), posted)
			}
			// A person may still.
			if _, err := be.s.DismissReviewComment(be.ctx, be.admin, dave.Ref, "Not a typo."); err != nil {
				t.Errorf("a person's dismissal on a %s pull request: %v", state, err)
			}
		})
	}
}

func TestAgentDismissFindingRefusedOnMergedPR(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	fs := se.findings(5)
	if len(fs) != 1 {
		t.Fatalf("findings = %+v", fs)
	}
	if _, err := se.s.db.W.Exec(`UPDATE pull_requests SET state = 'merged' WHERE id = ?`, se.pr(5).ID); err != nil {
		t.Fatal(err)
	}
	agent := agentActorFor(se.admin, "anthropic/claude-opus-5-5")
	if _, err := se.s.DismissFinding(se.ctx, agent, fs[0].ID, "false positive"); !IsInvalid(err) {
		t.Fatalf("an agent dismissed a finding of a merged pull request: %v", err)
	}
	if got := se.findings(5); got[0].State != FindingOpen {
		t.Fatalf("finding = %s, want open", got[0].State)
	}
	if got, err := se.s.DismissFinding(se.ctx, se.admin, fs[0].ID, "false positive"); err != nil || got.State != FindingDismissed {
		t.Fatalf("a person's dismissal: %+v %v", got, err)
	}
}

// An agent can't answer a comment already dealt with, which would clobber how
// it was settled; reopening it first, finishing its own fix, and a person's
// override all work.
func TestAgentRefusedOnSettledComment(t *testing.T) {
	be, _, alice, dave := settledRoundEnv(t)
	if _, err := be.s.DismissReviewComment(be.ctx, be.agent, alice.Ref, "Not for this pull request."); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{alice.Ref}, Verdict: VerdictRejected, Note: "No."}); !IsInvalid(err) {
		t.Errorf("an agent rejected a dismissed comment: %v", err)
	}
	if _, err := be.s.DismissReviewComment(be.ctx, be.agent, alice.Ref, "Not needed."); !IsInvalid(err) {
		t.Errorf("an agent dismissed a dismissed comment: %v", err)
	}
	if got := be.comment("501"); got.Verdict != VerdictDismissed {
		t.Errorf("verdict = %s, want it left dismissed", got.Verdict)
	}
	if _, err := be.s.UnresolveReviewComments(be.ctx, be.agent, []string{alice.Ref}); err != nil {
		t.Fatalf("an agent reopening a comment: %v", err)
	}
	if got := be.comment("501"); got.Dealt {
		t.Errorf("reopened comment is still dealt with: %+v", got)
	}
	if _, err := be.s.AckReviewComments(be.ctx, be.agent, AckInput{IDs: []string{alice.Ref}, Verdict: VerdictAccepted}); err != nil {
		t.Fatalf("accepting a reopened comment: %v", err)
	}
	if _, err := be.s.FixedReviewComments(be.ctx, be.agent, FixedInput{IDs: []string{alice.Ref}}); err != nil {
		t.Fatalf("accepted -> fixed: %v", err)
	}
	if _, err := be.s.DismissReviewComment(be.ctx, be.admin, dave.Ref, "Not a typo."); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.AckReviewComments(be.ctx, be.admin, AckInput{IDs: []string{dave.Ref}, Verdict: VerdictAccepted}); err != nil {
		t.Fatalf("a person's override of a dismissed comment: %v", err)
	}
}

// Combined WP-2619 + WP-2620 end-to-end: an external agent batch-dismissing
// comments posts 👎 + replies on the forge, immediately cancels the running
// babysitter round, and refuses any late stale ack from that round without
// duplicating reactions or replies.
func TestExternalBatchDismissRepliesReactsCancelsRoundAndBlocksStaleAck(t *testing.T) {
	be, job, alice, dave := settledRoundEnv(t)
	be.takeRound(job)
	if _, err := be.s.DismissReviewComments(be.ctx, be.agent, []string{alice.Ref, dave.Ref}, "False positive: checked callers."); err != nil {
		t.Fatalf("DismissReviewComments: %v", err)
	}
	be.s.Wait()
	if st := be.jobState(job); st != "cancelled" {
		t.Fatalf("running job = %s after external batch dismiss, want cancelled", st)
	}
	for _, ext := range []string{"501", "511"} {
		got := be.comment(ext)
		if got.Verdict != VerdictDismissed || !got.Dealt || !got.Replied {
			t.Errorf("comment %s = verdict %s dealt %v replied %v", ext, got.Verdict, got.Dealt, got.Replied)
		}
		if !slices.Contains(be.sg.reacted(), "inline:"+ext+":-1") {
			t.Errorf("missing 👎 reaction on %s: %v", ext, be.sg.reacted())
		}
	}
	reactedBefore, postedBefore := slices.Clone(be.sg.reacted()), len(be.sg.posted)
	if _, err := be.s.AckReviewComments(be.ctx, be.roundAgent(job), AckInput{IDs: []string{alice.Ref, dave.Ref}, Verdict: VerdictRejected, Note: "Late round duplicate."}); !IsInvalid(err) {
		t.Fatalf("stale round ack after external dismiss: %v, want invalid", err)
	}
	if !slices.Equal(be.sg.reacted(), reactedBefore) || len(be.sg.posted) != postedBefore {
		t.Errorf("stale round mutated forge: reactions %v (was %v), posted %d (was %d)", be.sg.reacted(), reactedBefore, len(be.sg.posted), postedBefore)
	}
	// Fixed and Resolve also refuse overwriting an already-dismissed comment.
	if _, err := be.s.FixedReviewComments(be.ctx, be.roundAgent(job), FixedInput{IDs: []string{alice.Ref}}); !IsInvalid(err) {
		t.Errorf("stale round fixed an already-dismissed comment: %v, want invalid", err)
	}
	if _, err := be.s.ResolveReviewComments(be.ctx, be.roundAgent(job), ResolveInput{IDs: []string{alice.Ref}, Note: "done"}); !IsInvalid(err) {
		t.Errorf("stale round resolved an already-dismissed comment: %v, want invalid", err)
	}
}

// A running round that recorded VerdictPartial has in-flight partial fix work
// and must NOT be cancelled when someone else settles the remaining comment.
func TestRoundWithPartialFixIsNotCancelledByExternalSettlement(t *testing.T) {
	be, job, alice, dave := settledRoundEnv(t)
	be.takeRound(job)
	if _, err := be.s.AckReviewComments(be.ctx, be.roundAgent(job), AckInput{IDs: []string{alice.Ref}, Verdict: VerdictPartial, Note: "Taking the nil guard."}); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.DismissReviewComment(be.ctx, be.admin, dave.Ref, "Not for this pull request."); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if st := be.jobState(job); st != "running" {
		t.Fatalf("job = %s after partial fix + external dismiss, want running", st)
	}
}
