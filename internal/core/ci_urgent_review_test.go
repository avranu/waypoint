package core

import (
	"database/sql"
	"encoding/json"
	"slices"
	"testing"
	"time"
)

func (e *env) botRunReviewJob(owner *Actor, projectID, prID int64, cli string) (int64, *RunnerJob) {
	e.t.Helper()
	now := e.s.nowMS()
	res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO bot_runs(project_id, pr_id, kind, head_sha, status, created_at)
		VALUES (?, ?, 'review', 'deadbeef', 'running', ?)`, projectID, prID, now)
	if err != nil {
		e.t.Fatal(err)
	}
	runID, _ := res.LastInsertId()
	in, _ := json.Marshal(AgentJob{CLI: cli, Model: "sonnet", Prompt: "review", Repo: "https://x.test/acme/app.git", ReadOnly: true, Permission: AgentRead})
	job := e.enqueue(owner, RunnerJobInput{Kind: JobReview, ProjectID: projectID, Input: in, Source: botRunSource, SourceID: runID})
	return runID, job
}

// Queued bot_runs for open/draft ci-urgent PRs are claimed ahead of older
// non-urgent PRs (FIFO within each tier), while honoring not_before backoff
// and dynamic SetPRUrgent toggles (WP-2884).
func TestClaimRunPrioritizesUrgentPRs(t *testing.T) {
	pe := newShipEnv(t, "github")
	openPR := func(num int, sha, state string) *PullRequest {
		t.Helper()
		pe.pullHook("opened", ForgePR{
			Number: num, Title: "PR", Author: "sam",
			HeadRef: "br-" + itoa64(int64(num)), HeadSHA: sha, State: state,
		})
		return pe.pr(num)
	}

	openPR(1, "1111111aaaa", "open")
	openPR(2, "2222222bbbb", "open")
	pr3 := openPR(3, "3333333cccc", "open")
	pr4 := openPR(4, "4444444dddd", "open")
	pe.setPR(pr4.ID, `state = 'draft', wip_auto = 1`)
	pr5 := openPR(5, "5555555eeee", "open")

	// Mark PR #3 (open), PR #4 (draft), and PR #5 (open, delayed) as ci-urgent.
	for _, id := range []int64{pr3.ID, pr4.ID, pr5.ID} {
		if _, err := pe.s.SetPRUrgent(pe.ctx, pe.admin, id, true); err != nil {
			t.Fatal(err)
		}
	}
	// Put PR #5's queued bot_run in future backoff so it cannot be claimed early.
	future := pe.clockNow().Add(10 * time.Minute).UnixMilli()
	if _, err := pe.s.db.W.ExecContext(pe.ctx, `UPDATE bot_runs SET not_before = ? WHERE pr_id = ?`, future, pr5.ID); err != nil {
		t.Fatal(err)
	}

	// Claim order: urgent open (#3), urgent draft (#4), plain (#1), plain (#2).
	// PR #5 is still held by not_before.
	var got []int
	for range 4 {
		r, err := pe.s.claimRun(pe.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if r == nil {
			t.Fatalf("expected 4 claimable runs, stopped after %v", got)
		}
		got = append(got, r.PR.Number)
	}
	if want := []int{3, 4, 1, 2}; !slices.Equal(got, want) {
		t.Fatalf("claimRun order = %v, want %v (urgent open/draft before plain, FIFO within tier)", got, want)
	}
	if r, err := pe.s.claimRun(pe.ctx); err != nil || r != nil {
		t.Fatalf("delayed urgent run claimed early: %+v, %v", r, err)
	}

	// Put an older plain PR (#6) ahead of a delayed urgent PR (#7), plus a
	// demoted PR (#8 toggled on->off) and a newer urgent PR (#9), so post-backoff
	// ordering [7, 9, 6, 8] is strictly non-FIFO by bot_runs.id.
	openPR(6, "6666666ffff", "open")
	pr7 := openPR(7, "77777770000", "open")
	if _, err := pe.s.SetPRUrgent(pe.ctx, pe.admin, pr7.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := pe.s.db.W.ExecContext(pe.ctx, `UPDATE bot_runs SET not_before = ? WHERE pr_id = ?`, future, pr7.ID); err != nil {
		t.Fatal(err)
	}
	pr8 := openPR(8, "88888881111", "open")
	if _, err := pe.s.SetPRUrgent(pe.ctx, pe.admin, pr8.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := pe.s.SetPRUrgent(pe.ctx, pe.admin, pr8.ID, false); err != nil {
		t.Fatal(err)
	}
	pr9 := openPR(9, "99999992222", "open")
	if _, err := pe.s.SetPRUrgent(pe.ctx, pe.admin, pr9.ID, true); err != nil {
		t.Fatal(err)
	}
	pe.setClock(pe.clockNow().Add(15 * time.Minute))

	var gotAfter []int
	for range 5 {
		r, err := pe.s.claimRun(pe.ctx)
		if err != nil || r == nil {
			t.Fatalf("claimRun after backoff: %+v, %v", r, err)
		}
		gotAfter = append(gotAfter, r.PR.Number)
	}
	if want := []int{5, 7, 9, 6, 8}; !slices.Equal(gotAfter, want) {
		t.Fatalf("claimRun order after backoff = %v, want %v", gotAfter, want)
	}
}

// JobReview runner jobs from bot_run for open/draft ci-urgent PRs jump into
// tier-0 urgent priority ahead of older non-urgent JobReview jobs, front
// rounds, commands, sessions, and audits; closed/merged/superseded urgent PRs
// and non-bot_run JobReview jobs stay non-urgent (WP-2884).
func TestClaimPrioritizesUrgentBotRunJobReview(t *testing.T) {
	for _, lightLane := range []bool{false, true} {
		name := "shared_pool"
		if lightLane {
			name = "light_lane"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			yes := true
			features := []string{FeatureConfine, FeatureAudit}
			if lightLane {
				features = append(features, FeatureLightLane)
			}
			r := e.runner(e.admin, "worker", func(reg *RunnerRegistration) {
				reg.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
				reg.Features = features
			})
			p := e.project(e.admin, "App", "")
			f := e.forge("forgejo", "https://git.example.com", false)

			plainPR := e.armedPR(f.ID, "acme/app", 1, 1, "[]")
			frontPR := e.armedPR(f.ID, "acme/front", 1, 1, "[]")
			urgentOpenPR := e.armedPR(f.ID, "acme/app", 2, 2, `["bug","CI-Urgent"]`)
			urgentDraftPR := e.armedPR(f.ID, "acme/app", 3, 3, `["`+CIUrgentLabel+`"]`)
			e.setPR(urgentDraftPR.pr, `state = 'draft'`)
			urgentClosedPR := e.armedPR(f.ID, "acme/app", 4, 4, `["`+CIUrgentLabel+`"]`)
			e.setPR(urgentClosedPR.pr, `state = 'closed'`)
			urgentMergedPR := e.armedPR(f.ID, "acme/app", 5, 5, `["`+CIUrgentLabel+`"]`)
			e.setPR(urgentMergedPR.pr, `state = 'merged'`)
			urgentSupersededPR := e.armedPR(f.ID, "acme/app", 6, 6, `["`+CIUrgentLabel+`"]`)
			e.setPR(urgentSupersededPR.pr, `superseded_at = ?`, e.s.nowMS())

			// Queue older non-urgent jobs first.
			_, plainReview := e.botRunReviewJob(e.admin, p.ID, plainPR.pr, "claude")
			_, closedUrgentReview := e.botRunReviewJob(e.admin, p.ID, urgentClosedPR.pr, "claude")
			_, mergedUrgentReview := e.botRunReviewJob(e.admin, p.ID, urgentMergedPR.pr, "claude")
			_, supersededUrgentReview := e.botRunReviewJob(e.admin, p.ID, urgentSupersededPR.pr, "claude")
			periodicIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: "haiku", Prompt: "verify", Repo: "https://x.test/acme/app.git", ReadOnly: true, Permission: AgentRead})
			periodicReview := e.enqueue(e.admin, RunnerJobInput{Kind: JobReview, ProjectID: p.ID, Input: periodicIn, Source: "periodic_review_verify", SourceID: 1})
			_, plainPRAudit := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: plainPR.pr, Valid: true}, "", "", "claude")
			cmd := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("make check", "/work")})
			frontRound := e.roundJob(frontPR)

			// Queue tier-0 urgent jobs interleaved: urgent draft JobReview, urgent
			// babysit round, urgent open JobReview, urgent PR audit.
			_, urgentDraftReview := e.botRunReviewJob(e.admin, p.ID, urgentDraftPR.pr, "claude")
			urgentRound := e.roundJob(urgentOpenPR)
			_, urgentOpenReview := e.botRunReviewJob(e.admin, p.ID, urgentOpenPR.pr, "claude")
			_, urgentAudit := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: urgentOpenPR.pr, Valid: true}, "", "", "claude")

			runners, err := e.s.ownerRunners(e.ctx, e.admin.User.ID)
			if err != nil {
				t.Fatal(err)
			}
			if lightLane {
				// On a light-lane runner, JobReview and JobAudit share LaneLight,
				// separate from heavy/round jobs.
				for label, tc := range map[string]struct {
					id   int64
					want int
				}{
					"urgentDraftReview": {urgentDraftReview.ID, 0},
					"urgentOpenReview":  {urgentOpenReview.ID, 1},
					"urgentAudit":       {urgentAudit.ID, 2},
					"plainReview":       {plainReview.ID, 3},
				} {
					if got, err := e.s.jobsAhead(e.ctx, e.jobInfo(tc.id), runners); err != nil || got != tc.want {
						t.Errorf("%s: jobsAhead = %d (%v), want %d", label, got, err, tc.want)
					}
				}
				wantLight := []int64{
					urgentDraftReview.ID,
					urgentOpenReview.ID,
					urgentAudit.ID,
					plainReview.ID,
					closedUrgentReview.ID,
					mergedUrgentReview.ID,
					supersededUrgentReview.ID,
					periodicReview.ID,
					plainPRAudit.ID,
				}
				var gotLight []int64
				for range len(wantLight) {
					e.setClock(e.clockNow().Add(time.Minute))
					w := e.poll(e.admin, r, RunnerPoll{Lanes: []string{LaneLight}})
					if w.Job == nil {
						t.Fatalf("light poll returned nil after %v", gotLight)
					}
					gotLight = append(gotLight, w.Job.ID)
				}
				if !slices.Equal(gotLight, wantLight) {
					t.Fatalf("light lane claimed %v, want %v", gotLight, wantLight)
				}
				return
			}

			// Shared pool: urgent JobReview, urgent round, and urgent audit
			// interleave FIFO in tier 0 ahead of frontRound, plain JobReview,
			// commands, and non-urgent audits.
			for label, tc := range map[string]struct {
				id   int64
				want int
			}{
				"urgentDraftReview": {urgentDraftReview.ID, 0},
				"urgentRound":       {urgentRound.ID, 1},
				"urgentOpenReview":  {urgentOpenReview.ID, 2},
				"urgentAudit":       {urgentAudit.ID, 3},
				"frontRound":        {frontRound.ID, 4},
			} {
				if got, err := e.s.jobsAhead(e.ctx, e.jobInfo(tc.id), runners); err != nil || got != tc.want {
					t.Errorf("%s: jobsAhead = %d (%v), want %d", label, got, err, tc.want)
				}
			}
			want := []int64{
				urgentDraftReview.ID,
				urgentRound.ID,
				urgentOpenReview.ID,
				urgentAudit.ID,
				frontRound.ID,
				plainReview.ID,
				closedUrgentReview.ID,
				mergedUrgentReview.ID,
				supersededUrgentReview.ID,
				periodicReview.ID,
				cmd.ID,
				plainPRAudit.ID,
			}
			var got []int64
			for range len(want) {
				got = append(got, e.claimed(r))
			}
			if !slices.Equal(got, want) {
				t.Fatalf("claimed %v, want %v", got, want)
			}
		})
	}
}

// Toggling a PR's ci-urgent label dynamically promotes/demotes an already-queued
// bot_run JobReview in both jobsAhead and RunnerPoll (WP-2884).
func TestSetPRUrgentReordersQueuedBotRunReview(t *testing.T) {
	e := newEnv(t)
	e.s.Forges = newShipForge()
	yes := true
	r := e.runner(e.admin, "worker", func(reg *RunnerRegistration) {
		reg.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		reg.Features = []string{FeatureConfine, FeatureLightLane}
	})
	p := e.project(e.admin, "App", "")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://git.example.com"), Token: str("t")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "acme/app", false); err != nil {
		t.Fatal(err)
	}
	pr1 := e.armedPR(f.ID, "acme/app", 1, 1, "[]")
	pr2 := e.armedPR(f.ID, "acme/app", 2, 2, "[]")

	_, _ = e.botRunReviewJob(e.admin, p.ID, pr1.pr, "claude")
	_, j2 := e.botRunReviewJob(e.admin, p.ID, pr2.pr, "claude")

	runners, err := e.s.ownerRunners(e.ctx, e.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := e.s.jobsAhead(e.ctx, e.jobInfo(j2.ID), runners); err != nil || n != 1 {
		t.Fatalf("before urgent: j2 ahead = %d (%v), want 1", n, err)
	}
	if _, err := e.s.SetPRUrgent(e.ctx, e.admin, pr2.pr, true); err != nil {
		t.Fatal(err)
	}
	if n, err := e.s.jobsAhead(e.ctx, e.jobInfo(j2.ID), runners); err != nil || n != 0 {
		t.Fatalf("after urgent on: j2 ahead = %d (%v), want 0", n, err)
	}
	if _, err := e.s.SetPRUrgent(e.ctx, e.admin, pr2.pr, false); err != nil {
		t.Fatal(err)
	}
	if n, err := e.s.jobsAhead(e.ctx, e.jobInfo(j2.ID), runners); err != nil || n != 1 {
		t.Fatalf("after urgent off: j2 ahead = %d (%v), want 1", n, err)
	}
	if _, err := e.s.SetPRUrgent(e.ctx, e.admin, pr2.pr, true); err != nil {
		t.Fatal(err)
	}
	w := e.poll(e.admin, r, RunnerPoll{Lanes: []string{LaneLight}})
	if w.Job == nil || w.Job.ID != j2.ID {
		t.Fatalf("claimed %+v, want promoted JobReview %d", w.Job, j2.ID)
	}
}

// lineAhead and lineFrontPR agree with lineSort on ci-urgent priority:
// queueHolder > ci-urgent (armed_at, number) > plain (armed_at, number), and a
// plain PR behind a newer ci-urgent PR is not promoted as a frontRound (WP-2884).
func TestLineAheadAndLineFrontPRHonorUrgent(t *testing.T) {
	e := newEnv(t)
	e.s.Forges = newShipForge()
	r := e.claudeRunner()
	p := e.project(e.admin, "App", "")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://git.example.com"), Token: str("t")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "acme/l1", false); err != nil {
		t.Fatal(err)
	}
	minute := func(m int) int64 { return e.clockNow().Add(time.Duration(m) * time.Minute).UnixMilli() }

	// Line 1: earlier-armed plain (#1), later-armed urgent (#2), even-later urgent (#3).
	plain1 := e.armedPR(f.ID, "acme/l1", 1, 1, "[]")
	urgent2 := e.armedPR(f.ID, "acme/l1", 2, 5, `["CI-Urgent"]`)
	urgent3 := e.armedPR(f.ID, "acme/l1", 3, 6, `["`+CIUrgentLabel+`"]`)

	for _, tc := range []struct {
		name      string
		prID      int64
		wantAhead int
		wantFront bool
	}{
		{"urgent2", urgent2.pr, 0, true},
		{"urgent3", urgent3.pr, 1, false},
		{"plain1", plain1.pr, 2, false},
	} {
		pr := e.prByID(tc.prID)
		if n, err := e.s.lineAhead(e.ctx, pr); err != nil || n != tc.wantAhead {
			t.Errorf("%s: lineAhead = %d (%v), want %d", tc.name, n, err, tc.wantAhead)
		}
		if got := e.isLineFront(tc.prID); got != tc.wantFront {
			t.Errorf("%s: lineFrontPR = %v, want %v", tc.name, got, tc.wantFront)
		}
	}

	// Behavioral check via RunnerPoll: an older JobCommand must be claimed ahead
	// of plain1's babysit round while urgent2 is ahead of plain1 in the line.
	cmd := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("make", "/work")})
	plainRound := e.roundJob(plain1)
	if got := e.claimed(r); got != cmd.ID {
		t.Fatalf("claimed %d first, want older command %d (plain1 round %d is behind urgent PRs)", got, cmd.ID, plainRound.ID)
	}
	if got := e.claimed(r); got != plainRound.ID {
		t.Fatalf("claimed %d second, want plain1 round %d", got, plainRound.ID)
	}

	// Removing ci-urgent from urgent2 and urgent3 restores plain1 to the front.
	for _, id := range []int64{urgent2.pr, urgent3.pr} {
		if _, err := e.s.SetPRUrgent(e.ctx, e.admin, id, false); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := e.s.lineAhead(e.ctx, e.prByID(plain1.pr)); err != nil || n != 0 {
		t.Fatalf("plain1 after urgent off: lineAhead = %d (%v), want 0", n, err)
	}
	if !e.isLineFront(plain1.pr) {
		t.Fatal("plain1 after urgent off: lineFrontPR = false, want true")
	}
	cmd2 := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("make2", "/work")})
	plainRound2 := e.roundJob(plain1)
	if got := e.claimed(r); got != plainRound2.ID {
		t.Fatalf("claimed %d first after urgent off, want front plain1 round %d ahead of %d", got, plainRound2.ID, cmd2.ID)
	}

	// Line 2: holder beats urgent, which beats plain.
	plainL2 := e.armedPR(f.ID, "acme/l2", 1, 1, "[]")
	urgentL2 := e.armedPR(f.ID, "acme/l2", 2, 5, `["`+CIUrgentLabel+`"]`)
	holderL2 := e.armedPR(f.ID, "acme/l2", 3, 9, "[]")
	e.setPR(holderL2.pr, `wip_auto = 1, ready_at = ?`, minute(9))

	for _, tc := range []struct {
		name      string
		prID      int64
		wantAhead int
		wantFront bool
	}{
		{"holderL2", holderL2.pr, 0, true},
		{"urgentL2", urgentL2.pr, 1, false},
		{"plainL2", plainL2.pr, 2, false},
	} {
		pr := e.prByID(tc.prID)
		if n, err := e.s.lineAhead(e.ctx, pr); err != nil || n != tc.wantAhead {
			t.Errorf("%s: lineAhead = %d (%v), want %d", tc.name, n, err, tc.wantAhead)
		}
		if got := e.isLineFront(tc.prID); got != tc.wantFront {
			t.Errorf("%s: lineFrontPR = %v, want %v", tc.name, got, tc.wantFront)
		}
	}

	// A second holder, armed earlier but marked ready later, waits behind the
	// first: holders go by ready_at. Each is still a front for the runners.
	laterHolder := e.armedPR(f.ID, "acme/l2", 4, 2, "[]")
	e.setPR(laterHolder.pr, `wip_auto = 1, ready_at = ?`, minute(10))
	for _, tc := range []struct {
		name      string
		prID      int64
		wantAhead int
	}{
		{"first holder", holderL2.pr, 0},
		{"later holder", laterHolder.pr, 1},
		{"urgentL2", urgentL2.pr, 2},
		{"plainL2", plainL2.pr, 3},
	} {
		if n, err := e.s.lineAhead(e.ctx, e.prByID(tc.prID)); err != nil || n != tc.wantAhead {
			t.Errorf("%s with two holders: lineAhead = %d (%v), want %d", tc.name, n, err, tc.wantAhead)
		}
	}
	if !e.isLineFront(laterHolder.pr) {
		t.Error("later holder: lineFrontPR = false, want true")
	}

	// Line 3: equal armed_at tie-breakers (urgent beats lower-number plain;
	// two urgent PRs break ties by lower number) and inactive urgent babysit
	// (parked/ended) does not block an active plain PR.
	plainTie := e.armedPR(f.ID, "acme/l3", 1, 5, "[]")
	urgentTieHi := e.armedPR(f.ID, "acme/l3", 3, 5, `["`+CIUrgentLabel+`"]`)
	urgentTieLo := e.armedPR(f.ID, "acme/l3", 2, 5, `["`+CIUrgentLabel+`"]`)
	urgentParked := e.armedPR(f.ID, "acme/l3", 4, 1, `["`+CIUrgentLabel+`"]`)
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE babysits SET state = ? WHERE id = ?`, BabysitNeedsPerson, urgentParked.bs); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		prID      int64
		wantAhead int
		wantFront bool
	}{
		{"urgentTieLo", urgentTieLo.pr, 0, true},
		{"urgentTieHi", urgentTieHi.pr, 1, false},
		{"plainTie", plainTie.pr, 2, false},
	} {
		pr := e.prByID(tc.prID)
		if n, err := e.s.lineAhead(e.ctx, pr); err != nil || n != tc.wantAhead {
			t.Errorf("%s: lineAhead = %d (%v), want %d", tc.name, n, err, tc.wantAhead)
		}
		if got := e.isLineFront(tc.prID); got != tc.wantFront {
			t.Errorf("%s: lineFrontPR = %v, want %v", tc.name, got, tc.wantFront)
		}
	}
}

// rereadQueue caps post-merge draft mergeability rechecks at rereadQueueMax
// (20) on GitHub/GitLab repos; newer ci-urgent drafts that jump to the front
// of the merge line must be prioritized into the recheck batch ahead of older
// plain drafts (WP-2884, audit #6974.2).
func TestRereadQueuePrioritizesUrgentDrafts(t *testing.T) {
	pe := newShipEnv(t, "github")
	now := pe.clockNow()
	openPR := func(num int, state string) *PullRequest {
		t.Helper()
		pe.pullHook("opened", ForgePR{
			Number: num, Title: "PR", Author: "sam",
			HeadRef: "br-" + itoa64(int64(num)), HeadSHA: "sha" + itoa64(int64(num)) + "0000000",
			BaseRef: "main", State: state,
		})
		return pe.pr(num)
	}

	merged := openPR(1, "open")
	const (
		firstPlain  = 2
		lastPlain   = firstPlain + rereadQueueMax - 1 // 21
		urgentCase  = lastPlain + 1                   // 22
		urgentExact = lastPlain + 2                   // 23
		nonWipAuto  = lastPlain + 3                   // 24
		unqueued    = lastPlain + 4                   // 25
	)
	drafts := make(map[int]*PullRequest, unqueued-firstPlain+1)
	for num := firstPlain; num <= unqueued; num++ {
		drafts[num] = openPR(num, "draft")
	}
	pe.s.Wait()
	pe.setPR(merged.ID, `state = 'merged'`)

	// Queue rereadQueueMax (20) older plain wip_auto drafts (#2..#21), then 2
	// newer ci-urgent wip_auto drafts (#22, #23), plus 2 ineligible urgent
	// drafts (#24 not wip_auto, #25 not queued).
	for num := firstPlain; num <= unqueued; num++ {
		pr := drafts[num]
		armed := now.Add(time.Duration(num) * time.Minute).UnixMilli()
		wipAuto := 1
		if num == nonWipAuto {
			wipAuto = 0
		}
		var queued any = armed
		if num == unqueued {
			queued = nil
		}
		labels := "[]"
		switch num {
		case urgentCase:
			labels = `["CI-Urgent"]`
		case urgentExact, nonWipAuto, unqueued:
			labels = `["` + CIUrgentLabel + `"]`
		}
		pe.setPR(pr.ID, `state = 'draft', wip_auto = ?, armed_at = ?, queued_at = ?, recheck_at = NULL, labels = ?`,
			wipAuto, armed, queued, labels)
	}

	pe.s.rereadQueue(pe.ctx, pe.pr(1))

	wantAt := now.Add(mergeConfirmAfter)
	rechecked := map[int]bool{}
	for num := firstPlain; num <= unqueued; num++ {
		_, at := pe.rechecks(num)
		if at != nil {
			if !at.Equal(wantAt) {
				t.Errorf("PR #%d recheck_at = %v, want %v", num, at, wantAt)
			}
			rechecked[num] = true
		}
	}
	if len(rechecked) != rereadQueueMax {
		t.Fatalf("rechecked count = %d, want %d", len(rechecked), rereadQueueMax)
	}
	for _, num := range []int{urgentCase, urgentExact} {
		if !rechecked[num] {
			t.Errorf("urgent draft PR #%d was omitted from rereadQueue recheck batch", num)
		}
	}
	for num := firstPlain; num <= lastPlain-2; num++ {
		if !rechecked[num] {
			t.Errorf("older plain draft PR #%d missing from rereadQueue recheck batch", num)
		}
	}
	for _, num := range []int{lastPlain - 1, lastPlain, nonWipAuto, unqueued} {
		if rechecked[num] {
			t.Errorf("PR #%d should not have been scheduled in rereadQueue batch", num)
		}
	}
}
