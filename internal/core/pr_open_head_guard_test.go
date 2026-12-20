package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// headRaceForge wraps shipForge to script BranchHead and CreatePR responses
// across consecutive calls (e.g., shipAuthorize vs. pre-CreatePR tip check, or
// empty HeadSHA returned by CreatePR).
type headRaceForge struct {
	*shipForge
	mu              sync.Mutex
	calls           int
	onBranchHead    func(call int, branch string) (string, error)
	emptyCreateHead bool
	onAfterCreate   func(pr *ForgePR)
}

func (f *headRaceForge) BranchHead(ctx context.Context, fg *Forge, repo, branch string) (string, error) {
	f.mu.Lock()
	f.calls++
	n := f.calls
	fn := f.onBranchHead
	f.mu.Unlock()
	if fn != nil {
		return fn(n, branch)
	}
	return f.shipForge.BranchHead(ctx, fg, repo, branch)
}

func (f *headRaceForge) CreatePR(ctx context.Context, fg *Forge, repo string, in NewPR) (*ForgePR, error) {
	pr, err := f.shipForge.CreatePR(ctx, fg, repo, in)
	if err != nil {
		return nil, err
	}
	if f.emptyCreateHead {
		pr.HeadSHA = ""
		f.setPR(fg, repo, *pr, sampleDiff)
	}
	if f.onAfterCreate != nil {
		f.onAfterCreate(pr)
	}
	return pr, nil
}

// seedDoneRoundAudit attaches a finished audit at sha to roundID and marks the
// round done so shipReviewed can proceed directly to opening its PR.
func seedDoneRoundAudit(t *testing.T, a *apEnv, roundID int64, branch, sha string) {
	t.Helper()
	var forgeID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM forges ORDER BY id LIMIT 1`).Scan(&forgeID); err != nil {
		t.Fatalf("read forge id: %v", err)
	}
	now := a.clockNow().UnixMilli()
	res, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, base, title, instructions, models, status, to_sha, commit_count, created_at, finished_at)
		VALUES (?, ?, ?, 'acme/app', 'branch', ?, 'main', 'review', 'review', '[]', ?, ?, 1, ?, ?)`,
		a.p.ID, forgeID, a.admin.User.ID, branch, AuditDone, sha, now, now)
	if err != nil {
		t.Fatalf("insert round audit: %v", err)
	}
	auditID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("audit last insert id: %v", err)
	}
	a.exec2(`UPDATE work_log SET audit_id = ?, state = ?, read_state = ? WHERE id = ?`, auditID, RoundDone, readDone, roundID)
}

// TestOpenPRPreCreateHeadMovedAbortsWithoutOpeningPR proves that when a branch
// moves between shipAuthorize's tip read and OpenPullRequest's CreatePR call,
// OpenPullRequest aborts before creating any PR and shipOpen schedules a
// successor pre-PR review round for the new tip (WP-2546).
func TestOpenPRPreCreateHeadMovedAbortsWithoutOpeningPR(t *testing.T) {
	const (
		shaReviewed = "1111111111111111111111111111111111111111"
		shaMoved    = "2222222222222222222222222222222222222222"
	)
	a, _, g := firstEnv(t)
	g.tips = map[string]string{"wp-precreate-move": shaReviewed}
	g.heads["wp-precreate-move"] = shaReviewed

	race := &headRaceForge{
		shipForge: g,
		onBranchHead: func(call int, branch string) (string, error) {
			if branch == "wp-precreate-move" && call >= 2 {
				return shaMoved, nil
			}
			return shaReviewed, nil
		},
	}
	a.s.Forges = race

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Pre-CreatePR head move", Agent: "claude"})
	a.take(task.Key, SessionHint{})
	res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-precreate-move"
		in.HeadSHA = shaReviewed
		in.Title = task.Title
	})
	if err != nil || res.Held == "" {
		t.Fatalf("initial ship = %+v, %v; want held", res, err)
	}
	roundID := a.heldRound()
	seedDoneRoundAudit(t, a, roundID, "wp-precreate-move", shaReviewed)

	if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
		t.Fatalf("shipReviewed: %v", err)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("CreatePR called %d times after pre-CreatePR head move, want 0", len(created))
	}
	var state, reason string
	if err := a.s.db.R.QueryRow(`SELECT state, reason FROM work_log WHERE id = ?`, roundID).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != RoundInterrupted || reason != roundRestarted {
		t.Fatalf("original round = (%s, %q), want (interrupted, %q)", state, reason, roundRestarted)
	}
	var nextID int64
	var nextHead string
	if err := a.s.db.R.QueryRow(`SELECT id, coalesce(json_extract(before_pr, '$.head_sha'), '') FROM work_log WHERE kind = 'review' AND id > ? ORDER BY id DESC LIMIT 1`, roundID).Scan(&nextID, &nextHead); err != nil {
		t.Fatalf("expected successor review round for moved head: %v", err)
	}
	if !sameSHA(nextHead, shaMoved) {
		t.Fatalf("successor round #%d head_sha = %q, want %q", nextID, nextHead, shaMoved)
	}
}

// TestOpenPRPreCreateEmptyOrErrorTipFailsClosed proves that an empty tip or a
// BranchHead error immediately before CreatePR fails closed and never opens a
// pull request (WP-2546).
func TestOpenPRPreCreateEmptyOrErrorTipFailsClosed(t *testing.T) {
	const shaReviewed = "3333333333333333333333333333333333333333"
	cases := []struct {
		name   string
		tip    string
		tipErr error
		want   string
	}{
		{name: "empty tip", tip: "   ", want: "empty tip"},
		{name: "forge error", tipErr: errors.New("forge 502"), want: "forge 502"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _, g := firstEnv(t)
			g.tips = map[string]string{"wp-tip-fail": shaReviewed}
			g.heads["wp-tip-fail"] = shaReviewed
			race := &headRaceForge{
				shipForge: g,
				onBranchHead: func(call int, branch string) (string, error) {
					if branch == "wp-tip-fail" && call >= 2 {
						return tc.tip, tc.tipErr
					}
					return shaReviewed, nil
				},
			}
			a.s.Forges = race

			task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Tip fail " + tc.name, Agent: "claude"})
			a.take(task.Key, SessionHint{})
			res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
				in.Head = "wp-tip-fail"
				in.HeadSHA = shaReviewed
				in.Title = task.Title
			})
			if err != nil || res.Held == "" {
				t.Fatalf("initial ship = %+v, %v; want held", res, err)
			}
			roundID := a.heldRound()
			seedDoneRoundAudit(t, a, roundID, "wp-tip-fail", shaReviewed)

			err = a.s.shipReviewed(a.ctx, roundID)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("shipReviewed err = %v, want substring %q", err, tc.want)
			}
			if created, _, _, _ := g.snapshot(); len(created) != 0 {
				t.Fatalf("CreatePR called %d times on %s, want 0", len(created), tc.name)
			}
		})
	}
}

// TestOpenPRCreatePRRaceDisarmsAndPreservesOpenedGuard proves that when a push
// races during CreatePR itself (BranchHead matched shaReviewed, but CreatePR
// returned shaRaced), the PR is immediately declined for auto-arm, left
// unarmed, and startOverAfterMove preserves its opened != "" guard so no
// stray pre-PR successor round is created after a PR is already open (WP-2546).
func TestOpenPRCreatePRRaceDisarmsAndPreservesOpenedGuard(t *testing.T) {
	const (
		shaReviewed = "4444444444444444444444444444444444444444"
		shaRaced    = "5555555555555555555555555555555555555555"
	)
	a, _, g := firstEnv(t)
	a.exec2(`UPDATE project_repos SET auto_merge = 1`)
	// BranchHead returns shaReviewed (passing both shipAuthorize and pre-CreatePR),
	// while CreatePR returns HeadSHA = shaRaced (simulating a push during CreatePR).
	g.tips = map[string]string{"wp-create-race": shaReviewed}
	g.heads["wp-create-race"] = shaRaced

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CreatePR race", Agent: "claude"})
	a.take(task.Key, SessionHint{})
	res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-create-race"
		in.HeadSHA = shaReviewed
		in.Title = task.Title
	})
	if err != nil || res.Held == "" {
		t.Fatalf("initial ship = %+v, %v; want held", res, err)
	}
	roundID := a.heldRound()
	seedDoneRoundAudit(t, a, roundID, "wp-create-race", shaReviewed)

	if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
		t.Fatalf("shipReviewed: %v", err)
	}
	var prID int64
	var armedAt sql.NullInt64
	var declined int
	if err := a.s.db.R.QueryRow(`SELECT id, armed_at, arm_declined FROM pull_requests WHERE head_ref = 'wp-create-race'`).Scan(&prID, &armedAt, &declined); err != nil {
		t.Fatalf("read raced PR: %v", err)
	}
	if armedAt.Valid || declined != 1 {
		t.Fatalf("raced PR #%d armed_at=%v arm_declined=%d, want unarmed with arm_declined=1", prID, armedAt, declined)
	}
	if a.s.autoArm(a.ctx, prID) {
		t.Fatalf("autoArm armed raced PR #%d despite arm_declined=1", prID)
	}
	var state, reason string
	if err := a.s.db.R.QueryRow(`SELECT state, reason FROM work_log WHERE id = ?`, roundID).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != RoundInterrupted || reason != roundRestarted {
		t.Fatalf("original round = (%s, %q), want (interrupted, %q)", state, reason, roundRestarted)
	}
	// opened != "" guard must prevent scheduling a successor pre-PR review round.
	var newerRounds int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND id > ?`, roundID).Scan(&newerRounds); err != nil {
		t.Fatal(err)
	}
	if newerRounds != 0 {
		t.Fatalf("created %d successor pre-PR rounds after PR was already opened, want 0", newerRounds)
	}
}

// TestOpenPRCreatePREmptyHeadSHAFailsClosed proves Audit #5001.1: when
// expectedHeadSHA is set and the forge's CreatePR response omits HeadSHA
// (e.g. GitLab MR creation before diff_refs populate), recordOpened must treat
// the unverified head as a mismatch and decline auto-arm immediately — never
// arming the PR via autoArm, even if in.stillMay later stops the ship.
func TestOpenPRCreatePREmptyHeadSHAFailsClosed(t *testing.T) {
	const shaReviewed = "6666666666666666666666666666666666666666"
	a, _, g := firstEnv(t)
	a.exec2(`UPDATE project_repos SET auto_merge = 1`)
	g.tips = map[string]string{"wp-empty-head": shaReviewed}
	g.heads["wp-empty-head"] = shaReviewed

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Empty CreatePR HeadSHA", Agent: "claude"})
	a.take(task.Key, SessionHint{})

	race := &headRaceForge{
		shipForge:       g,
		emptyCreateHead: true,
		onAfterCreate: func(*ForgePR) {
			// Revoke delegation mid-flight so in.stillMay returns a stop reason
			// (causing shipOpen to take the res.Stopped != "" path instead of
			// its post-open declineAutoArmAfter fallback).
			a.exec2(`UPDATE issues SET agent = 'someone-else' WHERE id = ?`, task.ID)
		},
	}
	a.s.Forges = race

	res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-empty-head"
		in.HeadSHA = shaReviewed
		in.Title = task.Title
	})
	if err != nil || res.Held == "" {
		t.Fatalf("initial ship = %+v, %v; want held", res, err)
	}
	roundID := a.heldRound()
	seedDoneRoundAudit(t, a, roundID, "wp-empty-head", shaReviewed)

	if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
		t.Fatalf("shipReviewed: %v", err)
	}
	var prID int64
	var armedAt sql.NullInt64
	var declined int
	if err := a.s.db.R.QueryRow(`SELECT id, armed_at, arm_declined FROM pull_requests WHERE head_ref = 'wp-empty-head'`).Scan(&prID, &armedAt, &declined); err != nil {
		t.Fatalf("read PR: %v", err)
	}
	if armedAt.Valid || declined != 1 {
		t.Fatalf("PR #%d with empty CreatePR HeadSHA has armed_at=%v arm_declined=%d, want unarmed with arm_declined=1", prID, armedAt, declined)
	}
	var armAudits int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'pr.arm' AND target_id = ?`, prID).Scan(&armAudits); err != nil {
		t.Fatal(err)
	}
	if armAudits != 0 {
		t.Fatalf("recordOpened/autoArm armed PR #%d (%d pr.arm audit rows) despite empty CreatePR HeadSHA", prID, armAudits)
	}
}

// TestShipSkipArmsOverLegacyQuotaUnreviewedMarker proves the WP:R-677 /
// WP-ADR176 rule in unreviewedRelease:
//   - An agent's explicit --skip-review (ShipSkip, !byWaypoint) opens and arms
//     cleanly even when a legacy pre-WP-2393 quota_unreviewed marker exists.
//   - A non-skip ship onto a branch with a legacy quota_unreviewed marker stays
//     fail-closed (unarmed).
//   - Waypoint's own unreviewed release (byWaypoint: true, ShipSkip) stays
//     fail-closed (unarmed).
func TestShipSkipArmsOverLegacyQuotaUnreviewedMarker(t *testing.T) {
	t.Run("agent ShipSkip arms over legacy quota_unreviewed", func(t *testing.T) {
		a, _, g := firstEnv(t)
		a.exec2(`UPDATE project_repos SET auto_merge = 1`)
		g.heads["wp-skip-quota"] = shippedHead
		g.tips = map[string]string{"wp-skip-quota": shippedHead}
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Skip over legacy quota", Agent: "claude"})
		a.take(task.Key, SessionHint{})

		var runID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM agent_runs WHERE issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&runID); err != nil {
			t.Fatalf("read active run id: %v", err)
		}
		now := a.clockNow().UnixMilli()
		// Seed with the active session_id and run_id so skipRound does not
		// insert a newer markerless work_log row that would mask quota_unreviewed
		// (Audit #5001.2).
		a.exec2(`INSERT INTO work_log(issue_id, project_id, session_id, run_id, kind, state, before_pr, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'review', 'done', ?, ?, ?)`,
			task.ID, a.p.ID, a.session, runID, `{"repo":"acme/app","branch":"wp-skip-quota","quota_unreviewed":"five_hour paused"}`, now, now)

		res, err := a.ship(task.Key, ShipSkip, func(in *OpenPRInput) {
			in.Head = "wp-skip-quota"
			in.Title = task.Title
			in.Reason = "self-reviewed per WP:R-677"
		})
		if err != nil || res.Pull == nil {
			t.Fatalf("OpenPullRequest(ShipSkip) = %+v, %v", res, err)
		}
		var newestMarker string
		if err := a.s.db.R.QueryRow(`SELECT coalesce(json_extract(before_pr, '$.quota_unreviewed'), '') FROM work_log
			WHERE kind = 'review' AND before_pr != '' AND json_valid(before_pr)
				AND lower(coalesce(json_extract(before_pr, '$.repo'), '')) = 'acme/app'
				AND coalesce(json_extract(before_pr, '$.branch'), '') = 'wp-skip-quota'
			ORDER BY id DESC LIMIT 1`).Scan(&newestMarker); err != nil {
			t.Fatalf("read newest work_log marker: %v", err)
		}
		if newestMarker != "five_hour paused" {
			t.Fatalf("newest work_log quota_unreviewed = %q, want %q (test must exercise unreviewedRelease directly)", newestMarker, "five_hour paused")
		}
		if res.UnarmedReason != "" {
			t.Fatalf("UnarmedReason = %q, want empty for explicit --skip-review", res.UnarmedReason)
		}
		var declined int
		if err := a.s.db.R.QueryRow(`SELECT arm_declined FROM pull_requests WHERE id = ?`, res.Pull.ID).Scan(&declined); err != nil {
			t.Fatal(err)
		}
		if declined != 0 {
			t.Fatalf("arm_declined = %d for explicit --skip-review, want 0", declined)
		}
		mr, err := a.s.MergePR(a.ctx, a.ag, res.Pull.ID, MergeInput{WhenReady: true})
		if err != nil {
			t.Fatalf("MergePR(WhenReady): %v", err)
		}
		if mr != nil && mr.ByHand {
			t.Fatalf("MergePR refused to arm --skip-review PR: %+v", mr)
		}
		var armedAt sql.NullInt64
		if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, res.Pull.ID).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if !armedAt.Valid {
			t.Fatal("expected --skip-review PR to be armed")
		}
	})

	t.Run("non-skip ship on legacy quota_unreviewed stays unarmed", func(t *testing.T) {
		a, _, g := firstEnv(t)
		g.heads["wp-auto-quota"] = shippedHead
		g.tips = map[string]string{"wp-auto-quota": shippedHead}
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Auto over legacy quota", Agent: "claude"})
		a.take(task.Key, SessionHint{})

		// Pre-open the PR so OpenPullRequest(ShipAuto) takes the existing-PR path
		// and reaches unreviewedRelease at the end of OpenPullRequest.
		opened, err := a.ship(task.Key, ShipSkip, func(in *OpenPRInput) {
			in.Head = "wp-auto-quota"
			in.Title = task.Title
			in.Reason = "seed open PR"
		})
		if err != nil || opened.Pull == nil {
			t.Fatalf("seed open = %+v, %v", opened, err)
		}
		now := a.clockNow().UnixMilli()
		a.exec2(`INSERT INTO work_log(issue_id, project_id, kind, state, before_pr, created_at, updated_at)
			VALUES (?, ?, 'review', 'done', ?, ?, ?)`,
			task.ID, a.p.ID, `{"repo":"acme/app","branch":"wp-auto-quota","quota_unreviewed":"week paused"}`, now, now)

		res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
			in.Head = "wp-auto-quota"
			in.Title = task.Title
		})
		if err != nil || res.Pull == nil {
			t.Fatalf("OpenPullRequest(ShipAuto) = %+v, %v", res, err)
		}
		if res.UnarmedReason == "" {
			t.Fatal("expected non-skip ship on legacy quota_unreviewed to set UnarmedReason")
		}
		var declined int
		if err := a.s.db.R.QueryRow(`SELECT arm_declined FROM pull_requests WHERE id = ?`, res.Pull.ID).Scan(&declined); err != nil {
			t.Fatal(err)
		}
		if declined != 1 {
			t.Fatalf("arm_declined = %d on non-skip legacy quota_unreviewed, want 1", declined)
		}
	})

	t.Run("byWaypoint ShipSkip stays unarmed", func(t *testing.T) {
		a, _, _ := firstEnv(t)
		unarmed, _ := a.s.unreviewedRelease(a.ctx, OpenPRInput{
			Head:       "wp-by-waypoint",
			Review:     ShipSkip,
			byWaypoint: true,
		}, "acme/app")
		if !unarmed {
			t.Fatal("expected byWaypoint ShipSkip to stay fail-closed (unarmed=true)")
		}
	})
}

// TestStopShipWithFallsBackToActiveProjectOwner proves that when both the
// session user and issue reporter are disabled (or for a taskless round with a
// disabled session user), stopShipWith notifies the project's first active
// owner instead of notifying a disabled user or dropping the notice (WP-2546).
func TestStopShipWithFallsBackToActiveProjectOwner(t *testing.T) {
	t.Run("disabled session user and disabled reporter fall back to active owner", func(t *testing.T) {
		a, _, _ := firstEnv(t)
		disabledActor := a.user("disabled-dev", false)
		if err := a.s.SetMember(a.ctx, a.admin, a.p.Key, disabledActor.User.Username, "editor"); err != nil {
			t.Fatal(err)
		}
		task := a.issue(disabledActor, IssueInput{Project: a.p.Key, Title: "Owner fallback task", Agent: "claude"})
		now := a.clockNow().UnixMilli()
		res, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, before_pr, created_at, updated_at)
			VALUES (?, ?, 'review', 'running', ?, ?, ?)`,
			task.ID, a.p.ID, `{"project":"`+a.p.Key+`","repo":"acme/app","branch":"wp-owner-fb"}`, now, now)
		if err != nil {
			t.Fatal(err)
		}
		roundID, _ := res.LastInsertId()
		a.exec2(`UPDATE users SET disabled = 1 WHERE id = ?`, disabledActor.User.ID)

		r, err := roundByID(a.ctx, a.s.db.R, roundID)
		if err != nil || r == nil {
			t.Fatalf("roundByID = %+v, %v", r, err)
		}
		if err := a.s.stopShip(a.ctx, r, shipRoundIn{round: roundID, userID: disabledActor.User.ID, agent: "claude"}, "actor disabled"); err != nil {
			t.Fatalf("stopShip: %v", err)
		}
		var disabledNotices, ownerNotices int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ?`, disabledActor.User.ID, NotifyAutopilot).Scan(&disabledNotices); err != nil {
			t.Fatalf("count notices (disabledNotices): %v", err)
		}
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ?`, a.admin.User.ID, NotifyAutopilot).Scan(&ownerNotices); err != nil {
			t.Fatalf("count notices (ownerNotices): %v", err)
		}
		if disabledNotices != 0 {
			t.Fatalf("sent %d notices to disabled user, want 0", disabledNotices)
		}
		if ownerNotices != 1 {
			t.Fatalf("sent %d notices to active project owner, want 1", ownerNotices)
		}
	})

	t.Run("taskless round with disabled user falls back via bp.Project", func(t *testing.T) {
		a, _, _ := firstEnv(t)
		disabledActor := a.user("disabled-taskless", false)
		now := a.clockNow().UnixMilli()
		res, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, before_pr, created_at, updated_at)
			VALUES (NULL, ?, 'review', 'running', ?, ?, ?)`,
			a.p.ID, `{"project":"`+a.p.Key+`","repo":"acme/app","branch":"wp-taskless-fb"}`, now, now)
		if err != nil {
			t.Fatal(err)
		}
		roundID, _ := res.LastInsertId()
		a.exec2(`UPDATE users SET disabled = 1 WHERE id = ?`, disabledActor.User.ID)

		r, err := roundByID(a.ctx, a.s.db.R, roundID)
		if err != nil || r == nil {
			t.Fatalf("roundByID = %+v, %v", r, err)
		}
		if err := a.s.stopShip(a.ctx, r, shipRoundIn{round: roundID, userID: disabledActor.User.ID, agent: "claude"}, "taskless stopped"); err != nil {
			t.Fatalf("stopShip: %v", err)
		}
		var ownerNotices int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ? AND body LIKE '%taskless stopped%'`, a.admin.User.ID, NotifyAutopilot).Scan(&ownerNotices); err != nil {
			t.Fatalf("count notices (ownerNotices): %v", err)
		}
		if ownerNotices != 1 {
			t.Fatalf("sent %d notices to active project owner for taskless round, want 1", ownerNotices)
		}
	})

	t.Run("taskless round after project key rename falls back via work_log.project_id", func(t *testing.T) {
		a, _, _ := firstEnv(t)
		disabledActor := a.user("disabled-renamed", false)
		now := a.clockNow().UnixMilli()
		res, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, before_pr, created_at, updated_at)
			VALUES (NULL, ?, 'review', 'running', ?, ?, ?)`,
			a.p.ID, `{"project":"`+a.p.Key+`","repo":"acme/app","branch":"wp-renamed-fb"}`, now, now)
		if err != nil {
			t.Fatal(err)
		}
		roundID, _ := res.LastInsertId()
		newKey, newName := "RENAMED", "Renamed Project"
		if _, err := a.s.UpdateProject(a.ctx, a.admin, a.p.Key, ProjectInput{Key: &newKey, Name: &newName}); err != nil {
			t.Fatalf("UpdateProject key/name rename: %v", err)
		}
		a.exec2(`UPDATE users SET disabled = 1 WHERE id = ?`, disabledActor.User.ID)

		r, err := roundByID(a.ctx, a.s.db.R, roundID)
		if err != nil || r == nil {
			t.Fatalf("roundByID = %+v, %v", r, err)
		}
		if err := a.s.stopShip(a.ctx, r, shipRoundIn{round: roundID, userID: disabledActor.User.ID, agent: "claude"}, "renamed project stopped"); err != nil {
			t.Fatalf("stopShip: %v", err)
		}
		var ownerNotices int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ? AND body LIKE '%renamed project stopped%'`, a.admin.User.ID, NotifyAutopilot).Scan(&ownerNotices); err != nil {
			t.Fatalf("count notices (ownerNotices): %v", err)
		}
		if ownerNotices != 1 {
			t.Fatalf("sent %d notices to active project owner after project key rename, want 1", ownerNotices)
		}
	})
}

// heldReviewedRound ships branch at sha from a new task of the session and
// returns the task and its held round, with a finished review of sha.
func heldReviewedRound(t *testing.T, a *apEnv, branch, sha, title string) (*IssueDetail, int64) {
	t.Helper()
	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: title, Agent: "claude"})
	a.take(task.Key, SessionHint{})
	res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = branch
		in.HeadSHA = sha
		in.Title = task.Title
	})
	if err != nil || res.Held == "" {
		t.Fatalf("initial ship = %+v, %v; want held", res, err)
	}
	roundID := a.heldRound()
	seedDoneRoundAudit(t, a, roundID, branch, sha)
	return task, roundID
}

// firstForge is the forge firstEnv made.
func firstForge(t *testing.T, a *apEnv) *Forge {
	t.Helper()
	var id int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM forges ORDER BY id LIMIT 1`).Scan(&id); err != nil {
		t.Fatalf("read forge id: %v", err)
	}
	f, err := a.s.forgeByID(a.ctx, id)
	if err != nil {
		t.Fatalf("read forge: %v", err)
	}
	return f
}

// prArmState is a pull request's arm as recorded, by its branch.
func prArmState(t *testing.T, a *apEnv, branch string) (id int64, armed bool, declined int) {
	t.Helper()
	var armedAt sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT id, armed_at, arm_declined FROM pull_requests WHERE head_ref = ?`, branch).Scan(&id, &armedAt, &declined); err != nil {
		t.Fatalf("read the pull request of %s: %v", branch, err)
	}
	return id, armedAt.Valid, declined
}

// roundRestartedAlone fails unless the round ended as restarted with no
// successor pre-PR round after it (startOverAfterMove's opened != "" guard).
func roundRestartedAlone(t *testing.T, a *apEnv, roundID int64) {
	t.Helper()
	var state, reason string
	if err := a.s.db.R.QueryRow(`SELECT state, reason FROM work_log WHERE id = ?`, roundID).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != RoundInterrupted || reason != roundRestarted {
		t.Fatalf("round = (%s, %q), want (interrupted, %q)", state, reason, roundRestarted)
	}
	var newer int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND id > ?`, roundID).Scan(&newer); err != nil {
		t.Fatal(err)
	}
	if newer != 0 {
		t.Fatalf("%d successor pre-PR rounds with a pull request already open, want 0", newer)
	}
}

// TestShipAdoptedPREmptyForgeHeadStaysUnarmed proves audit 5093.1: a pull
// request the forge lists open with no head, whose record (closed before)
// still carries the reviewed commit, is not armed. recordPR keeps the older
// head_sha when the forge names none, so the record matching the pin says
// nothing about where the pull request is.
func TestShipAdoptedPREmptyForgeHeadStaysUnarmed(t *testing.T) {
	const (
		branch      = "wp-empty-adopt"
		shaReviewed = "7777777777777777777777777777777777777777"
	)
	a, _, g := firstEnv(t)
	a.exec2(`UPDATE project_repos SET auto_merge = 1`)
	g.tips = map[string]string{branch: shaReviewed}
	g.heads[branch] = shaReviewed
	_, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Adopted with no head")

	f := firstForge(t, a)
	fp := ForgePR{Number: 55, Title: "Adopted with no head", URL: "https://git.example.com/acme/app/pulls/55", State: "closed",
		Author: "wp-bot", BaseRef: "main", HeadRef: branch, HeadSHA: shaReviewed}
	if _, err := a.s.recordPR(a.ctx, f, "acme/app", &fp, false); err != nil {
		t.Fatalf("record the closed pull request: %v", err)
	}
	fp.State, fp.HeadSHA = "open", ""
	g.setPR(f, "acme/app", fp, sampleDiff)

	if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
		t.Fatalf("shipReviewed: %v", err)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("CreatePR called %d times with one already open on the forge, want 0", len(created))
	}
	prID, armed, declined := prArmState(t, a, branch)
	var head, state string
	if err := a.s.db.R.QueryRow(`SELECT head_sha, state FROM pull_requests WHERE id = ?`, prID).Scan(&head, &state); err != nil {
		t.Fatal(err)
	}
	if state != "open" || !sameSHA(head, shaReviewed) {
		t.Fatalf("recorded (%s, %q): the test needs the record open and still at the reviewed commit", state, head)
	}
	if armed || declined != 1 {
		t.Fatalf("PR #%d armed=%v arm_declined=%d with no head from the forge, want unarmed with arm_declined=1", prID, armed, declined)
	}
	var arms int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'pr.arm' AND target_id = ?`, prID).Scan(&arms); err != nil {
		t.Fatal(err)
	}
	if arms != 0 {
		t.Fatalf("PR #%d was armed %d times with no head from the forge", prID, arms)
	}
	roundRestartedAlone(t, a, roundID)
}

// TestOpenPRPreCreateHeadMovedDeclinesPROpenOnForge proves reviews c10615 and
// c10616: when the branch moved before CreatePR and the forge already has a
// pull request open from it (not recorded here), nothing is created, and that
// one is recorded with Merge automatically declined, so a later read of it
// TestOpenPRPreCreateHeadMovedDeclinesPROpenOnForge proves that when a branch
// moves before CreatePR and an unrecorded PR is already open on the forge,
// shipReviewed opens 0 PRs and records a branch-level moved-head hold so when
// forge sync later records that PR (even with the automerge label), neither
// armByLabel nor autoArm nor agent MergePR can arm the unreviewed commit.
func TestOpenPRPreCreateHeadMovedDeclinesPROpenOnForge(t *testing.T) {
	const (
		branch      = "wp-precreate-open"
		shaReviewed = "8888888888888888888888888888888888888888"
		shaMoved    = "9999999999999999999999999999999999999999"
	)
	a, _, g := firstEnv(t)
	a.exec2(`UPDATE project_repos SET auto_merge = 1`)
	g.tips = map[string]string{branch: shaReviewed}
	g.heads[branch] = shaReviewed
	a.s.Forges = &headRaceForge{shipForge: g, onBranchHead: func(call int, b string) (string, error) {
		if b == branch && call >= 2 {
			return shaMoved, nil
		}
		return shaReviewed, nil
	}}
	_, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Open on the forge, then moved")

	f := firstForge(t, a)
	fp := ForgePR{Number: 56, Title: "Open on the forge, then moved", URL: "https://git.example.com/acme/app/pulls/56", State: "open",
		Author: "wp-bot", BaseRef: "main", HeadRef: branch, HeadSHA: shaMoved, HeadRepo: "acme/app",
		Labels: []string{automergeLabel}}
	g.setPR(f, "acme/app", fp, sampleDiff)

	if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
		t.Fatalf("shipReviewed: %v", err)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("CreatePR called %d times after the branch moved, want 0", len(created))
	}
	// When forge sync later records #56 (even with the automerge label), the
	// branch-level moved-head hold keeps it unarmed.
	pr, err := a.s.recordPR(a.ctx, f, "acme/app", &fp, true)
	if err != nil {
		t.Fatalf("sync recordPR: %v", err)
	}
	if pr.ArmedAt != nil {
		t.Fatalf("armByLabel armed PR #%d on unreviewed moved commit", pr.Number)
	}
	if a.s.autoArm(a.ctx, pr.ID) {
		t.Fatalf("Merge automatically armed PR #%d at a commit the review didn't see", pr.ID)
	}
	mr, err := a.s.MergePR(a.ctx, &Actor{User: a.admin.User, Agent: "claude"}, pr.ID, MergeInput{WhenReady: true})
	if err != nil || mr.Armed || !mr.ByHand {
		t.Fatalf("agent MergePR = %+v, %v; want ByHand=true (unarmed)", mr, err)
	}
}

// recordedOpenPR records a pull request open from branch at sha, on the forge
// too, linked to task and armed: by the session's agent, or by a person when
// byPerson.
func recordedOpenPR(t *testing.T, a *apEnv, g *shipForge, task *IssueDetail, branch, sha string, byPerson bool) int64 {
	t.Helper()
	f := firstForge(t, a)
	fp := ForgePR{Number: 57, Title: task.Title, URL: "https://git.example.com/acme/app/pulls/57", State: "open",
		Author: "wp-bot", BaseRef: "main", HeadRef: branch, HeadSHA: sha, HeadRepo: "acme/app"}
	g.setPR(f, "acme/app", fp, sampleDiff)
	pr, err := a.s.recordPR(a.ctx, f, "acme/app", &fp, false)
	if err != nil {
		t.Fatalf("record the open pull request: %v", err)
	}
	if _, err := a.s.AddLink(a.ctx, a.admin, task.Key, fp.URL, ""); err != nil {
		t.Fatalf("link the pull request: %v", err)
	}
	// Armed after the recorded head arrived: only an arm that knew of the
	// push the record hasn't seen could be kept, and nobody's did.
	at := a.clockNow().UnixMilli() + 1000
	if byPerson {
		a.exec2(`UPDATE pull_requests SET armed_at = ?, armed_by = ?, armed_agent = '' WHERE id = ?`, at, a.admin.User.ID, pr.ID)
	} else {
		a.exec2(`UPDATE pull_requests SET armed_at = ?, armed_by = ?, armed_agent = 'claude' WHERE id = ?`, at, a.admin.User.ID, pr.ID)
	}
	return pr.ID
}

// TestShipRecordedPRMovedOnForgeIsDisarmed proves the recorded-pull-request
// side of audit 5093.1: with one open and recorded at the reviewed commit, a
// push whose webhook isn't in yet leaves the record matching the pin. The
// branch's tip on the forge is what is asked, so the pull request is disarmed
// instead of armed, whoever armed it before the push was known.
func TestShipRecordedPRMovedOnForgeIsDisarmed(t *testing.T) {
	const (
		branch      = "wp-recorded-move"
		shaReviewed = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		shaMoved    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	for _, tc := range []struct {
		name     string
		byPerson bool
	}{{"armed by the agent", false}, {"armed by a person", true}} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, g := firstEnv(t)
			a.exec2(`UPDATE project_repos SET auto_merge = 1`)
			g.tips = map[string]string{branch: shaReviewed}
			g.heads[branch] = shaReviewed
			a.s.Forges = &headRaceForge{shipForge: g, onBranchHead: func(call int, b string) (string, error) {
				if b == branch && call >= 2 {
					return shaMoved, nil
				}
				return shaReviewed, nil
			}}
			task, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Recorded, then moved")
			prID := recordedOpenPR(t, a, g, task, branch, shaReviewed, tc.byPerson)

			if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
				t.Fatalf("shipReviewed: %v", err)
			}
			if _, armed, declined := prArmState(t, a, branch); armed || declined != 1 {
				t.Fatalf("PR #%d armed=%v arm_declined=%d after its branch moved on the forge, want disarmed with arm_declined=1", prID, armed, declined)
			}
			roundRestartedAlone(t, a, roundID)
		})
	}
}

// TestShipDisarmFailureAfterHeadMoveIsTheShipsError proves audit 5093.2: when
// the arm of a pull request whose head moved can't be taken off, the ship
// fails and the round stays as it was, so it is tried again; it doesn't end
// as restarted with the arm still on.
func TestShipDisarmFailureAfterHeadMoveIsTheShipsError(t *testing.T) {
	const (
		branch      = "wp-disarm-fails"
		shaReviewed = "cccccccccccccccccccccccccccccccccccccccc"
		shaMoved    = "dddddddddddddddddddddddddddddddddddddddd"
	)
	a, _, g := firstEnv(t)
	a.exec2(`UPDATE project_repos SET auto_merge = 1`)
	g.tips = map[string]string{branch: shaReviewed}
	g.heads[branch] = shaReviewed
	a.s.Forges = &headRaceForge{shipForge: g, onBranchHead: func(call int, b string) (string, error) {
		if b == branch && call >= 2 {
			return shaMoved, nil
		}
		return shaReviewed, nil
	}}
	task, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Disarm fails")
	prID := recordedOpenPR(t, a, g, task, branch, shaReviewed, false)
	var before string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	a.exec2(`CREATE TRIGGER nodisarm BEFORE UPDATE OF armed_at ON pull_requests WHEN NEW.armed_at IS NULL AND OLD.armed_at IS NOT NULL
		BEGIN SELECT RAISE(ABORT, 'disk full'); END`)

	err := a.s.shipReviewed(a.ctx, roundID)
	if err == nil || !strings.Contains(err.Error(), "take merge when ready off") || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("shipReviewed err = %v, want the failed disarm", err)
	}
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != before {
		t.Fatalf("round went from %s to %s with PR #%d still armed, want it left for another try", before, state, prID)
	}

	// The next try finds the branch moved as it starts (shipAuthorize), and
	// takes the arm off there before the round starts over.
	a.exec2(`DROP TRIGGER nodisarm`)
	if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
		t.Fatalf("shipReviewed, tried again: %v", err)
	}
	if _, armed, declined := prArmState(t, a, branch); armed || declined != 1 {
		t.Fatalf("PR #%d armed=%v arm_declined=%d after the second try, want disarmed with arm_declined=1", prID, armed, declined)
	}
	var reason string
	if err := a.s.db.R.QueryRow(`SELECT state, reason FROM work_log WHERE id = ?`, roundID).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != RoundInterrupted || reason != roundRestarted {
		t.Fatalf("round = (%s, %q) after the second try, want (interrupted, %q)", state, reason, roundRestarted)
	}
}

// TestShipBranchMovedBeforeShipDisarmsOpenPR proves review c10616 where the
// move is seen first: the branch moved before the ship began (shipAuthorize),
// the task's pull request is already open from it and armed, and its record
// hasn't heard of the push. The arm comes off, a failure to take it off is
// the ship's error, and the round starts over as it did.
func TestShipBranchMovedBeforeShipDisarmsOpenPR(t *testing.T) {
	const (
		branch      = "wp-moved-early"
		shaReviewed = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
		shaMoved    = "ffffffffffffffffffffffffffffffffffffffff"
	)
	a, _, g := firstEnv(t)
	a.exec2(`UPDATE project_repos SET auto_merge = 1`)
	g.tips = map[string]string{branch: shaReviewed}
	g.heads[branch] = shaReviewed
	task, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Moved before the ship")
	prID := recordedOpenPR(t, a, g, task, branch, shaReviewed, true)
	g.sm.Lock()
	g.tips[branch] = shaMoved
	g.sm.Unlock()

	a.exec2(`CREATE TRIGGER nodisarm BEFORE UPDATE OF armed_at ON pull_requests WHEN NEW.armed_at IS NULL AND OLD.armed_at IS NOT NULL
		BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	if err := a.s.shipReviewed(a.ctx, roundID); err == nil || !strings.Contains(err.Error(), "take merge when ready off") {
		t.Fatalf("shipReviewed err = %v, want the failed disarm", err)
	}
	a.exec2(`DROP TRIGGER nodisarm`)

	if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
		t.Fatalf("shipReviewed: %v", err)
	}
	if _, armed, declined := prArmState(t, a, branch); armed || declined != 1 {
		t.Fatalf("PR #%d armed=%v arm_declined=%d after its branch moved, want disarmed with arm_declined=1", prID, armed, declined)
	}
	var state, reason string
	if err := a.s.db.R.QueryRow(`SELECT state, reason FROM work_log WHERE id = ?`, roundID).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != RoundInterrupted || reason != roundRestarted {
		t.Fatalf("round = (%s, %q), want (interrupted, %q)", state, reason, roundRestarted)
	}
}

// TestOpenPRPinnedHeadNeedsAForgeThatReadsTips proves review c10774: a ship
// pinned to the commit its review read fails closed when the forge client
// can't read a branch's tip, before CreatePR and for a pull request already
// recorded open alike, rather than taking the unread tip as a match.
func TestOpenPRPinnedHeadNeedsAForgeThatReadsTips(t *testing.T) {
	const sha = "5555555555555555555555555555555555555555"
	a, _, g := firstEnv(t)
	g.heads["wp-no-tip"] = sha
	in := OpenPRInput{Project: a.p.Key, Repo: "acme/app", Head: "wp-no-tip", Title: "No tip", Ready: true}
	opened, err := a.s.OpenPullRequest(a.ctx, a.admin, in)
	if err != nil || opened.Pull == nil {
		t.Fatalf("open unpinned = %+v, %v; want a pull request", opened, err)
	}

	// The client is the same forge without ForgeKitReader's methods.
	a.s.Forges = struct {
		ForgeClient
		ForgeCommitter
	}{g, g}
	if _, ok := a.s.Forges.(ForgeKitReader); ok {
		t.Fatal("the wrapped client still reads tips")
	}
	const want = "can't say where"
	in.expectedHeadSHA = sha
	if res, err := a.s.OpenPullRequest(a.ctx, a.admin, in); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("pinned open of a recorded pull request = %+v, %v; want an error with %q", res, err, want)
	}
	in.Head, in.Title = "wp-no-tip-new", "No tip, new"
	g.sm.Lock()
	g.heads[in.Head] = sha
	g.sm.Unlock()
	if res, err := a.s.OpenPullRequest(a.ctx, a.admin, in); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("pinned open of a new pull request = %+v, %v; want an error with %q", res, err, want)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("CreatePR called %d times, want only the unpinned open", len(created))
	}

	// Nothing pinned asks for no tip, so such a client still opens one.
	in.expectedHeadSHA = ""
	if res, err := a.s.OpenPullRequest(a.ctx, a.admin, in); err != nil || res.Pull == nil {
		t.Fatalf("unpinned open with no tip reader = %+v, %v; want a pull request", res, err)
	}
}

// seedHoldOnlyState configures roundID so branchMovedSinceReview sees tip ==
// bp.ShippedHeadSHA == shaMoved while checkDidntRun returns non-empty, causing
// shipAuthorize to take the holdOnly path.
func seedHoldOnlyState(t *testing.T, a *apEnv, roundID int64, shaMoved string) {
	t.Helper()
	a.exec2(`UPDATE work_log
		SET before_pr = json_set(before_pr, '$.shipped_head_sha', ?, '$.check_err', 'runner timed out')
		WHERE id = ?`, shaMoved, roundID)
}

// TestShipHoldOnlyDisarmsExistingOpenPR proves audit 5239.1: when the branch
// moved to bp.ShippedHeadSHA and checkDidntRun is non-empty, shipAuthorize
// takes the holdOnly path and MUST still disarm an already-open armed PR
// (failing closed on disarm error) instead of leaving it armed on the
// unchecked commit.
func TestShipHoldOnlyDisarmsExistingOpenPR(t *testing.T) {
	const (
		branch      = "wp-holdonly-disarm"
		shaReviewed = "1212121212121212121212121212121212121212"
		shaMoved    = "3434343434343434343434343434343434343434"
	)
	for _, tc := range []struct {
		name     string
		byPerson bool
	}{{"armed by the agent", false}, {"armed by a person", true}} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, g := firstEnv(t)
			a.exec2(`UPDATE project_repos SET auto_merge = 1`)
			g.tips = map[string]string{branch: shaReviewed}
			g.heads[branch] = shaReviewed
			task, roundID := heldReviewedRound(t, a, branch, shaReviewed, "HoldOnly existing open PR")
			prID := recordedOpenPR(t, a, g, task, branch, shaReviewed, tc.byPerson)

			// Branch moves to ShippedHeadSHA with a failed mark check -> holdOnly path.
			g.sm.Lock()
			g.tips[branch] = shaMoved
			g.sm.Unlock()
			seedHoldOnlyState(t, a, roundID, shaMoved)

			// Disarm failure must fail closed and leave the round retryable.
			a.exec2(`CREATE TRIGGER nodisarm BEFORE UPDATE OF armed_at ON pull_requests WHEN NEW.armed_at IS NULL AND OLD.armed_at IS NOT NULL
				BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
			if err := a.s.shipReviewed(a.ctx, roundID); err == nil || !strings.Contains(err.Error(), "take merge when ready off") {
				t.Fatalf("shipReviewed err = %v, want failed disarm", err)
			}
			a.exec2(`DROP TRIGGER nodisarm`)

			if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
				t.Fatalf("shipReviewed: %v", err)
			}
			if _, armed, declined := prArmState(t, a, branch); armed || declined != 1 {
				t.Fatalf("PR #%d armed=%v arm_declined=%d on holdOnly moved head, want disarmed with arm_declined=1", prID, armed, declined)
			}
			if a.s.autoArm(a.ctx, prID) {
				t.Fatalf("autoArm armed PR #%d on unchecked holdOnly commit", prID)
			}
			roundRestartedAlone(t, a, roundID)
		})
	}
}

// TestShipHoldOnlyDisarmsPRRecordedBetweenAuthorizeAndOpen proves the race
// counterpart to audit 5239.1: no PR is recorded when shipAuthorize runs, then
// a webhook records and arms an open PR before OpenPullRequest runs in
// holdOnly mode. OpenPullRequest returns the existing PR and shipOpen disarms
// it rather than leaving it armed on the unchecked commit.
func TestShipHoldOnlyDisarmsPRRecordedBetweenAuthorizeAndOpen(t *testing.T) {
	const (
		branch      = "wp-holdonly-race"
		shaReviewed = "5656565656565656565656565656565656565656"
		shaMoved    = "7878787878787878787878787878787878787878"
	)
	a, _, g := firstEnv(t)
	a.exec2(`UPDATE project_repos SET auto_merge = 1`)
	g.tips = map[string]string{branch: shaReviewed}
	g.heads[branch] = shaReviewed
	task, roundID := heldReviewedRound(t, a, branch, shaReviewed, "HoldOnly race recorded PR")
	seedHoldOnlyState(t, a, roundID, shaMoved)

	var racedPR int64
	var once sync.Once
	a.s.Forges = &headRaceForge{
		shipForge: g,
		onBranchHead: func(call int, b string) (string, error) {
			if b == branch {
				// Simulate a webhook recording and arming an open PR right after
				// shipAuthorize saw id==0 and read the moved tip.
				once.Do(func() {
					racedPR = recordedOpenPR(t, a, g, task, branch, shaReviewed, false)
				})
				return shaMoved, nil
			}
			return shaReviewed, nil
		},
	}

	if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
		t.Fatalf("shipReviewed: %v", err)
	}
	if racedPR == 0 {
		t.Fatal("race hook did not record the PR")
	}
	if _, armed, declined := prArmState(t, a, branch); armed || declined != 1 {
		t.Fatalf("raced PR #%d armed=%v arm_declined=%d in holdOnly mode, want disarmed with arm_declined=1", racedPR, armed, declined)
	}
	if a.s.autoArm(a.ctx, racedPR) {
		t.Fatalf("autoArm armed raced PR #%d on unchecked holdOnly commit", racedPR)
	}
	roundRestartedAlone(t, a, roundID)
}

// TestShipHoldOnlyDeclinesPROpenedOnForgeBetweenAuthorizeAndOpen proves the
// forge-only counterpart: no PR exists when shipAuthorize runs, then an
// unrecorded PR appears on the forge during/after holdOnly mode. Because
// shipAuthorize persisted the branch-level moved-head hold, when forge sync
// records the PR (even with the automerge label), armByLabel and autoArm both
// refuse to arm the unchecked commit.
func TestShipHoldOnlyDeclinesPROpenedOnForgeBetweenAuthorizeAndOpen(t *testing.T) {
	const (
		branch      = "wp-holdonly-forge-race"
		shaReviewed = "1313131313131313131313131313131313131313"
		shaMoved    = "2424242424242424242424242424242424242424"
	)
	a, _, g := firstEnv(t)
	a.exec2(`UPDATE project_repos SET auto_merge = 1`)
	g.tips = map[string]string{branch: shaReviewed}
	g.heads[branch] = shaReviewed
	_, roundID := heldReviewedRound(t, a, branch, shaReviewed, "HoldOnly forge race PR")
	seedHoldOnlyState(t, a, roundID, shaMoved)

	f := firstForge(t, a)
	a.s.Forges = &holdOnlyForgeRace{shipForge: g, tip: shaMoved}

	if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
		t.Fatalf("shipReviewed: %v", err)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("CreatePR called %d times, want 0", len(created))
	}
	fp := ForgePR{
		Number: 60, Title: "HoldOnly forge race PR",
		URL: "https://git.example.com/acme/app/pulls/60", State: "open",
		Author: "wp-bot", BaseRef: "main", HeadRef: branch, HeadSHA: shaMoved, HeadRepo: "acme/app",
		Labels: []string{automergeLabel},
	}
	g.setPR(f, "acme/app", fp, sampleDiff)
	pr, err := a.s.recordPR(a.ctx, f, "acme/app", &fp, true)
	if err != nil {
		t.Fatalf("sync recordPR: %v", err)
	}
	if pr.ArmedAt != nil {
		t.Fatalf("armByLabel armed raced forge PR #%d on unchecked holdOnly commit", pr.Number)
	}
	if a.s.autoArm(a.ctx, pr.ID) {
		t.Fatalf("autoArm armed raced forge PR #%d on unchecked holdOnly commit", pr.ID)
	}
}

type holdOnlyForgeRace struct {
	*shipForge
	tip       string
	onListPRs func()
}

func (f *holdOnlyForgeRace) BranchHead(ctx context.Context, fg *Forge, repo, branch string) (string, error) {
	return f.tip, nil
}

func (f *holdOnlyForgeRace) ListPRs(ctx context.Context, fg *Forge, repo string) ([]*ForgePR, error) {
	prs, err := f.shipForge.ListPRs(ctx, fg, repo)
	if f.onListPRs != nil {
		f.onListPRs()
	}
	return prs, err
}

// TestShipBranchMovedBeforeShipDeclinesUnrecordedPROpenOnForge proves that
// when the branch moved before shipAuthorize (both normal moved and holdOnly
// moved) and the forge has an unrecorded open PR from the branch (into any
// base), the branch-level moved-head hold prevents a later sync (even with
// automerge label) or autoArm from arming the unreviewed commit.
func TestShipBranchMovedBeforeShipDeclinesUnrecordedPROpenOnForge(t *testing.T) {
	const (
		shaReviewed = "9090909090909090909090909090909090909090"
		shaMoved    = "abababababababababababababababababababab"
	)
	for _, tc := range []struct {
		name     string
		branch   string
		base     string
		holdOnly bool
	}{
		{name: "normal moved same base", branch: "wp-early-unrec-main", base: "main", holdOnly: false},
		{name: "normal moved other base", branch: "wp-early-unrec-rel", base: "release", holdOnly: false},
		{name: "holdOnly moved same base", branch: "wp-early-unrec-hold", base: "main", holdOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, g := firstEnv(t)
			a.exec2(`UPDATE project_repos SET auto_merge = 1`)
			g.tips = map[string]string{tc.branch: shaReviewed}
			g.heads[tc.branch] = shaReviewed
			_, roundID := heldReviewedRound(t, a, tc.branch, shaReviewed, "Early unrecorded "+tc.name)

			f := firstForge(t, a)
			fp := ForgePR{
				Number: 58, Title: "Early unrecorded " + tc.name,
				URL: "https://git.example.com/acme/app/pulls/58", State: "open",
				Author: "wp-bot", BaseRef: tc.base, HeadRef: tc.branch, HeadSHA: shaMoved, HeadRepo: "acme/app",
				Labels: []string{automergeLabel},
			}
			g.setPR(f, "acme/app", fp, sampleDiff)
			g.sm.Lock()
			g.tips[tc.branch] = shaMoved
			g.sm.Unlock()
			if tc.holdOnly {
				seedHoldOnlyState(t, a, roundID, shaMoved)
			}

			if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
				t.Fatalf("shipReviewed: %v", err)
			}
			if created, _, _, _ := g.snapshot(); len(created) != 0 {
				t.Fatalf("CreatePR called %d times, want 0", len(created))
			}
			// Unrecorded forge PR is not speculatively imported during shipReviewed,
			// and remains blocked by branchMovedHeadHold once forge sync records it.
			var cnt int
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM pull_requests WHERE number = 58`).Scan(&cnt); err != nil {
				t.Fatal(err)
			}
			if cnt != 0 {
				t.Fatalf("shipReviewed speculatively imported unrecorded PR #58 (%d rows), want 0", cnt)
			}
			pr, err := a.s.recordPR(a.ctx, f, "acme/app", &fp, true)
			if err != nil {
				t.Fatalf("sync recordPR: %v", err)
			}
			if pr.ArmedAt != nil {
				t.Fatalf("armByLabel armed PR #%d at unreviewed commit", pr.Number)
			}
			if a.s.autoArm(a.ctx, pr.ID) {
				t.Fatalf("autoArm armed PR #%d at unreviewed commit", pr.ID)
			}
		})
	}
}

// TestOpenPRPreCreateHeadMovedDeclinesOtherBasePROpenOnForge proves that when
// the branch moves between shipAuthorize and CreatePR and the forge has an
// unrecorded open PR from the branch into a different base, the branch-level
// moved-head hold keeps it unarmed when forge sync records it.
func TestOpenPRPreCreateHeadMovedDeclinesOtherBasePROpenOnForge(t *testing.T) {
	const (
		branch      = "wp-precreate-other-base"
		shaReviewed = "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
		shaMoved    = "efefefefefefefefefefefefefefefefefefefef"
	)
	a, _, g := firstEnv(t)
	a.exec2(`UPDATE project_repos SET auto_merge = 1`)
	g.tips = map[string]string{branch: shaReviewed}
	g.heads[branch] = shaReviewed
	a.s.Forges = &headRaceForge{shipForge: g, onBranchHead: func(call int, b string) (string, error) {
		if b == branch && call >= 2 {
			return shaMoved, nil
		}
		return shaReviewed, nil
	}}
	_, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Other base open on forge")

	f := firstForge(t, a)
	fp := ForgePR{
		Number: 59, Title: "Other base open on forge",
		URL: "https://git.example.com/acme/app/pulls/59", State: "open",
		Author: "wp-bot", BaseRef: "release", HeadRef: branch, HeadSHA: shaMoved, HeadRepo: "acme/app",
		Labels: []string{automergeLabel},
	}
	g.setPR(f, "acme/app", fp, sampleDiff)

	if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
		t.Fatalf("shipReviewed: %v", err)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("CreatePR called %d times, want 0", len(created))
	}
	pr, err := a.s.recordPR(a.ctx, f, "acme/app", &fp, true)
	if err != nil {
		t.Fatalf("sync recordPR: %v", err)
	}
	if pr.ArmedAt != nil {
		t.Fatalf("armByLabel armed other-base PR #%d at unreviewed commit", pr.Number)
	}
	if a.s.autoArm(a.ctx, pr.ID) {
		t.Fatalf("autoArm armed other-base PR #%d at unreviewed commit", pr.ID)
	}
}

type whoAmIHeadRaceForge struct {
	*headRaceForge
	login string
}

func (f *whoAmIHeadRaceForge) TokenLogin(context.Context, *Forge) (string, error) {
	return f.login, nil
}

// TestMovedHeadAndHoldOnlyDoNotAdoptForeignForgePR proves audit 5256.1: when
// the branch moves (pre-CreatePR or holdOnly), an unrecorded open PR on the
// forge belonging to another task or opened by another user must NOT be
// recorded, adopted (agent stamped), disarmed, or counted as opened to
// suppress the successor pre-PR review round. And an owned unrecorded PR is
// declined without stamping agent / emitting pr.adopt.
func TestMovedHeadAndHoldOnlyDoNotAdoptForeignForgePR(t *testing.T) {
	const (
		shaReviewed = "1414141414141414141414141414141414141414"
		shaMoved    = "2525252525252525252525252525252525252525"
	)

	assertSuccessorScheduled := func(t *testing.T, a *apEnv, roundID int64) {
		t.Helper()
		var state, reason string
		if err := a.s.db.R.QueryRow(`SELECT state, reason FROM work_log WHERE id = ?`, roundID).Scan(&state, &reason); err != nil {
			t.Fatal(err)
		}
		if state != RoundInterrupted || reason != roundRestarted {
			t.Fatalf("round = (%s, %q), want (interrupted, %q)", state, reason, roundRestarted)
		}
		var newer int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND id > ?`, roundID).Scan(&newer); err != nil {
			t.Fatal(err)
		}
		if newer != 1 {
			t.Fatalf("successor pre-PR rounds = %d, want 1 (foreign PR must not suppress successor round)", newer)
		}
	}

	assertPRNotRecorded := func(t *testing.T, a *apEnv, number int) {
		t.Helper()
		var cnt int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM pull_requests WHERE number = ?`, number).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 0 {
			t.Fatalf("foreign forge PR #%d was recorded (%d rows); want 0 (must not adopt/disarm another owner's PR)", number, cnt)
		}
	}

	t.Run("pre-CreatePR moved head skips other task's unrecorded forge PR", func(t *testing.T) {
		const branch = "wp-5256-1-precreate-other-task"
		a, _, g := firstEnv(t)
		a.exec2(`UPDATE project_repos SET auto_merge = 1`)
		g.tips = map[string]string{branch: shaReviewed}
		g.heads[branch] = shaReviewed
		a.s.Forges = &headRaceForge{shipForge: g, onBranchHead: func(call int, b string) (string, error) {
			if b == branch && call >= 2 {
				return shaMoved, nil
			}
			return shaReviewed, nil
		}}
		_, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Task A pre-CreatePR move")
		otherTask := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Task B owns #61", Agent: "claude"})
		foreignURL := "https://git.example.com/acme/app/pulls/61"
		if _, err := a.s.AddLink(a.ctx, a.admin, otherTask.Key, foreignURL, ""); err != nil {
			t.Fatalf("link #61 to other task: %v", err)
		}
		f := firstForge(t, a)
		g.setPR(f, "acme/app", ForgePR{
			Number: 61, Title: "Task B PR", URL: foreignURL, State: "open",
			Author: "wp-bot", BaseRef: "release", HeadRef: branch, HeadSHA: shaMoved, HeadRepo: "acme/app",
		}, sampleDiff)

		if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
			t.Fatalf("shipReviewed: %v", err)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("CreatePR called %d times, want 0", len(created))
		}
		assertPRNotRecorded(t, a, 61)
		assertSuccessorScheduled(t, a, roundID)
	})

	t.Run("holdOnly skips other task's unrecorded forge PR", func(t *testing.T) {
		const branch = "wp-5256-1-holdonly-other-task"
		a, _, g := firstEnv(t)
		a.exec2(`UPDATE project_repos SET auto_merge = 1`)
		g.tips = map[string]string{branch: shaReviewed}
		g.heads[branch] = shaReviewed
		_, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Task A holdOnly move")
		seedHoldOnlyState(t, a, roundID, shaMoved)

		otherTask := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Task B owns #62", Agent: "claude"})
		foreignURL := "https://git.example.com/acme/app/pulls/62"
		if _, err := a.s.AddLink(a.ctx, a.admin, otherTask.Key, foreignURL, ""); err != nil {
			t.Fatalf("link #62 to other task: %v", err)
		}
		f := firstForge(t, a)
		var listCalls int
		a.s.Forges = &holdOnlyForgeRace{
			shipForge: g,
			tip:       shaMoved,
			onListPRs: func() {
				listCalls++
				if listCalls == 1 {
					g.setPR(f, "acme/app", ForgePR{
						Number: 62, Title: "Task B holdOnly PR", URL: foreignURL, State: "open",
						Author: "wp-bot", BaseRef: "main", HeadRef: branch, HeadSHA: shaMoved, HeadRepo: "acme/app",
					}, sampleDiff)
				}
			},
		}

		if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
			t.Fatalf("shipReviewed: %v", err)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("CreatePR called %d times, want 0", len(created))
		}
		assertPRNotRecorded(t, a, 62)
		assertSuccessorScheduled(t, a, roundID)
	})

	t.Run("pre-CreatePR moved head skips unrecorded forge PR opened by another user", func(t *testing.T) {
		const branch = "wp-5256-1-other-author"
		a, _, g := firstEnv(t)
		a.exec2(`UPDATE project_repos SET auto_merge = 1`)
		g.tips = map[string]string{branch: shaReviewed}
		g.heads[branch] = shaReviewed
		a.s.Forges = &whoAmIHeadRaceForge{
			headRaceForge: &headRaceForge{shipForge: g, onBranchHead: func(call int, b string) (string, error) {
				if b == branch && call >= 2 {
					return shaMoved, nil
				}
				return shaReviewed, nil
			}},
			login: "wp-bot",
		}
		_, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Task A other-author move")
		f := firstForge(t, a)
		g.setPR(f, "acme/app", ForgePR{
			Number: 63, Title: "Alice manual PR", URL: "https://git.example.com/acme/app/pulls/63", State: "open",
			Author: "alice", BaseRef: "main", HeadRef: branch, HeadSHA: shaMoved, HeadRepo: "acme/app",
		}, sampleDiff)

		if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
			t.Fatalf("shipReviewed: %v", err)
		}
		assertPRNotRecorded(t, a, 63)
		assertSuccessorScheduled(t, a, roundID)
	})

	t.Run("owned unrecorded forge PR is held unarmed without adopting agent", func(t *testing.T) {
		const branch = "wp-5256-1-no-adopt-agent"
		a, _, g := firstEnv(t)
		a.exec2(`UPDATE project_repos SET auto_merge = 1`)
		g.tips = map[string]string{branch: shaReviewed}
		g.heads[branch] = shaReviewed
		a.s.Forges = &headRaceForge{shipForge: g, onBranchHead: func(call int, b string) (string, error) {
			if b == branch && call >= 2 {
				return shaMoved, nil
			}
			return shaReviewed, nil
		}}
		_, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Owned unrecorded without adoption")
		f := firstForge(t, a)
		prior := ForgePR{
			Number: 40, Title: "Prior agent PR", URL: "https://git.example.com/acme/app/pulls/40", State: "closed",
			Author: "wp-bot", BaseRef: "main", HeadRef: "other-branch", HeadSHA: shaReviewed, HeadRepo: "acme/app",
		}
		priorPR, err := a.s.recordPR(a.ctx, f, "acme/app", &prior, false)
		if err != nil {
			t.Fatalf("seed prior PR: %v", err)
		}
		a.exec2(`UPDATE pull_requests SET agent = 'claude', forge_author = 'wp-bot' WHERE id = ?`, priorPR.ID)

		fp := ForgePR{
			Number: 64, Title: "Owned unrecorded PR", URL: "https://git.example.com/acme/app/pulls/64", State: "open",
			Author: "wp-bot", BaseRef: "main", HeadRef: branch, HeadSHA: shaMoved, HeadRepo: "acme/app",
		}
		g.setPR(f, "acme/app", fp, sampleDiff)

		if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
			t.Fatalf("shipReviewed: %v", err)
		}
		// Not speculatively recorded during shipReviewed; when forge sync
		// later records it, agent is empty, no pr.adopt is audited, and
		// branchMovedHeadHold blocks autoArm.
		assertPRNotRecorded(t, a, 64)
		pr, err := a.s.recordPR(a.ctx, f, "acme/app", &fp, true)
		if err != nil {
			t.Fatalf("sync recordPR: %v", err)
		}
		if pr.Agent != "" {
			t.Fatalf("sync recorded agent=%q on PR #%d; want empty (no adoption)", pr.Agent, pr.Number)
		}
		if a.s.autoArm(a.ctx, pr.ID) {
			t.Fatalf("autoArm armed PR #%d on unreviewed moved commit", pr.Number)
		}
		var adopts int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'pr.adopt' AND target_id = ?`, pr.ID).Scan(&adopts); err != nil {
			t.Fatal(err)
		}
		if adopts != 0 {
			t.Fatalf("wrote %d pr.adopt audit entries for PR #%d, want 0", adopts, pr.ID)
		}
	})
}

// TestShipMovedHeadWithRecordedPRAlsoDeclinesUnrecordedOtherBaseForgePR proves
// audit 5256.2: when a branch has BOTH a recorded open PR (into main) AND an
// unrecorded forge-only open PR (into release), moving the branch before
// shipAuthorize disarms the recorded PR and persists the branch-level hold so
// the release PR cannot auto-arm or label-arm once forge sync records it.
func TestShipMovedHeadWithRecordedPRAlsoDeclinesUnrecordedOtherBaseForgePR(t *testing.T) {
	const (
		shaReviewed = "3636363636363636363636363636363636363636"
		shaMoved    = "4747474747474747474747474747474747474747"
	)
	for _, tc := range []struct {
		name     string
		branch   string
		holdOnly bool
	}{
		{name: "normal moved", branch: "wp-5256-2-normal", holdOnly: false},
		{name: "holdOnly moved", branch: "wp-5256-2-holdonly", holdOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, g := firstEnv(t)
			a.exec2(`UPDATE project_repos SET auto_merge = 1`)
			g.tips = map[string]string{tc.branch: shaReviewed}
			g.heads[tc.branch] = shaReviewed
			task, roundID := heldReviewedRound(t, a, tc.branch, shaReviewed, "Recorded main + forge release "+tc.name)

			// PR #57: recorded open into main, linked to task, armed.
			prMainID := recordedOpenPR(t, a, g, task, tc.branch, shaReviewed, false)

			// PR #65: unrecorded forge-only open PR from the SAME branch into release.
			f := firstForge(t, a)
			relFP := ForgePR{
				Number: 65, Title: "Release backport PR", URL: "https://git.example.com/acme/app/pulls/65", State: "open",
				Author: "wp-bot", BaseRef: "release", HeadRef: tc.branch, HeadSHA: shaMoved, HeadRepo: "acme/app",
				Labels: []string{automergeLabel},
			}
			g.setPR(f, "acme/app", relFP, sampleDiff)

			g.sm.Lock()
			g.tips[tc.branch] = shaMoved
			g.sm.Unlock()
			if tc.holdOnly {
				seedHoldOnlyState(t, a, roundID, shaMoved)
			}

			if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
				t.Fatalf("shipReviewed: %v", err)
			}

			// Verify PR #57 (main) was disarmed.
			var mainArmed sql.NullInt64
			var mainDeclined int
			if err := a.s.db.R.QueryRow(`SELECT armed_at, arm_declined FROM pull_requests WHERE id = ?`, prMainID).Scan(&mainArmed, &mainDeclined); err != nil {
				t.Fatal(err)
			}
			if mainArmed.Valid || mainDeclined != 1 {
				t.Fatalf("main PR #%d armed=%v arm_declined=%d, want disarmed with arm_declined=1", prMainID, mainArmed.Valid, mainDeclined)
			}

			// Verify PR #65 (release) cannot arm via automerge label or autoArm
			// when forge sync records it, without stamping agent.
			relPR, err := a.s.recordPR(a.ctx, f, "acme/app", &relFP, true)
			if err != nil {
				t.Fatalf("sync recordPR #65: %v", err)
			}
			if relPR.ArmedAt != nil {
				t.Fatalf("armByLabel armed release PR #65 at unreviewed commit")
			}
			if relPR.Agent != "" {
				t.Fatalf("release PR #65 stamped agent=%q, want empty", relPR.Agent)
			}
			if a.s.autoArm(a.ctx, relPR.ID) {
				t.Fatalf("autoArm armed release PR #65 at unreviewed commit")
			}
			roundRestartedAlone(t, a, roundID)
		})
	}
}

// unreadLoginForge is a forge whose tokens' accounts can't be read while down
// is set: the lookup tokenLogin keeps an hour as "couldn't say".
type unreadLoginForge struct {
	*shipForge
	down  bool
	login string
}

func (f *unreadLoginForge) TokenLogin(context.Context, *Forge) (string, error) {
	if f.down {
		return "", errors.New("forge is down")
	}
	return f.login, nil
}

// TestShipMovedHeadDeclinesBranchPRASyncRecordedFirst proves audit 5311.1 for
// a recorded pull request: one from the ship's branch that a sync recorded
// (no agent named on it, no task linked) is the same pull request the ship
// declines while only the forge lists it, so it is declined too, not skipped
// and left for Merge automatically to arm at the commit no review read.
func TestShipMovedHeadDeclinesBranchPRASyncRecordedFirst(t *testing.T) {
	const (
		shaReviewed = "5858585858585858585858585858585858585858"
		shaMoved    = "6969696969696969696969696969696969696969"
	)
	for _, tc := range []struct {
		name       string
		branch     string
		holdOnly   bool
		syncedLast bool
	}{
		{name: "normal moved", branch: "wp-5311-1-synced", holdOnly: false},
		{name: "holdOnly moved", branch: "wp-5311-1-synced-hold", holdOnly: true},
		// Recorded after the task's own, it is the newest open from the
		// branch and shipAuthorize stops the ship on it (no task is linked to
		// it): the task's own armed one is still disarmed before that stop.
		{name: "synced last stops the ship", branch: "wp-5311-1-synced-last", syncedLast: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, g := firstEnv(t)
			a.exec2(`UPDATE project_repos SET auto_merge = 1`)
			g.tips = map[string]string{tc.branch: shaReviewed}
			g.heads[tc.branch] = shaReviewed
			task, roundID := heldReviewedRound(t, a, tc.branch, shaReviewed, "Synced release PR "+tc.name)

			// #66 into release, opened by hand as the ship's own account: a
			// sync records it before the ship looks.
			f := firstForge(t, a)
			rel := ForgePR{Number: 66, Title: "Release backport PR", URL: "https://git.example.com/acme/app/pulls/66", State: "open",
				Author: "wp-bot", BaseRef: "release", HeadRef: tc.branch, HeadSHA: shaReviewed, HeadRepo: "acme/app"}
			g.setPR(f, "acme/app", rel, sampleDiff)
			var prMainID int64
			if tc.syncedLast {
				prMainID = recordedOpenPR(t, a, g, task, tc.branch, shaReviewed, false)
			}
			relPR, err := a.s.recordPR(a.ctx, f, "acme/app", &rel, false)
			if err != nil {
				t.Fatalf("record the release pull request: %v", err)
			}
			if !tc.syncedLast {
				// #57 into main: the task's, recorded after it.
				prMainID = recordedOpenPR(t, a, g, task, tc.branch, shaReviewed, false)
			}

			g.sm.Lock()
			g.tips[tc.branch] = shaMoved
			g.sm.Unlock()
			if tc.holdOnly {
				seedHoldOnlyState(t, a, roundID, shaMoved)
			}
			if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
				t.Fatalf("shipReviewed: %v", err)
			}
			for _, id := range []int64{prMainID, relPR.ID} {
				var armed sql.NullInt64
				var declined int
				var agent string
				if err := a.s.db.R.QueryRow(`SELECT armed_at, arm_declined, agent FROM pull_requests WHERE id = ?`, id).Scan(&armed, &declined, &agent); err != nil {
					t.Fatal(err)
				}
				if armed.Valid || declined != 1 {
					t.Fatalf("pull request %d armed=%v arm_declined=%d, want unarmed with arm_declined=1", id, armed.Valid, declined)
				}
				if agent != "" {
					t.Fatalf("pull request %d was given agent %q by the decline, want none", id, agent)
				}
				if a.s.autoArm(a.ctx, id) {
					t.Fatalf("autoArm armed pull request %d at the commit no review read", id)
				}
			}
			if tc.syncedLast {
				var state string
				var newer int
				if err := a.s.db.R.QueryRow(`SELECT state, (SELECT count(*) FROM work_log n WHERE n.kind = 'review' AND n.id > w.id) FROM work_log w WHERE w.id = ?`, roundID).Scan(&state, &newer); err != nil {
					t.Fatal(err)
				}
				if state == RoundRunning || newer != 0 {
					t.Fatalf("round is %s with %d successor rounds, want it stopped on the pull request that isn't the task's, with none", state, newer)
				}
				return
			}
			roundRestartedAlone(t, a, roundID)
		})
	}
}

// TestShipMovedHeadDeclinesWhenItsOwnAccountIsUnread proves audit 5311.1 for
// the author check: an unrecorded pull request from the ship's branch whose
// author is on no People list is someone else's only when Waypoint knows
// which account is its own. While the forge can't say (a failed lookup, or a
// client that can't ask), the author may be Waypoint's bot, which a later
// sync would know and arm: it is recorded and declined.
func TestShipMovedHeadDeclinesWhenItsOwnAccountIsUnread(t *testing.T) {
	const (
		shaReviewed = "7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a"
		shaMoved    = "8b8b8b8b8b8b8b8b8b8b8b8b8b8b8b8b8b8b8b8b"
	)
	for _, tc := range []struct {
		name   string
		branch string
		known  bool
	}{
		{name: "lookup failed", branch: "wp-5311-1-unread"},
		{name: "lookup answered another account", branch: "wp-5311-1-read", known: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, g := firstEnv(t)
			a.exec2(`UPDATE project_repos SET auto_merge = 1`)
			g.tips = map[string]string{tc.branch: shaReviewed}
			g.heads[tc.branch] = shaReviewed
			_, roundID := heldReviewedRound(t, a, tc.branch, shaReviewed, "Own account "+tc.name)
			uf := &unreadLoginForge{shipForge: g, down: !tc.known, login: "waypoint-bot"}
			a.s.Forges = uf
			a.s.botLogins.Clear()

			f := firstForge(t, a)
			bot := ForgePR{Number: 67, Title: "Bot's release PR", URL: "https://git.example.com/acme/app/pulls/67", State: "open",
				Author: "agent-bot", BaseRef: "release", HeadRef: tc.branch, HeadSHA: shaMoved, HeadRepo: "acme/app"}
			g.setPR(f, "acme/app", bot, sampleDiff)
			g.sm.Lock()
			g.tips[tc.branch] = shaMoved
			g.sm.Unlock()

			if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
				t.Fatalf("shipReviewed: %v", err)
			}
			var n int
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM pull_requests WHERE number = 67`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Fatalf("unrecorded forge PR #67 was speculatively recorded (%d rows), want 0", n)
			}
			if tc.known {
				pr, err := a.s.recordPR(a.ctx, f, "acme/app", &bot, false)
				if err != nil {
					t.Fatal(err)
				}
				if !pr.Outside || a.s.autoArm(a.ctx, pr.ID) {
					t.Fatalf("an unlisted author's pull request: outside=%v, want from outside and not armed by the setting", pr.Outside)
				}
				return
			}
			// The forge answers again and the account turns out to be
			// Waypoint's bot: a sync takes it in, and the branch-level hold
			// still keeps it unarmed.
			uf.down, uf.login = false, "agent-bot"
			a.s.botLogins.Clear()
			pr, err := a.s.recordPR(a.ctx, f, "acme/app", &bot, true)
			if err != nil {
				t.Fatal(err)
			}
			if pr.Outside {
				t.Fatal("the bot's pull request still counts as from outside once its account is known; the test proves nothing")
			}
			if pr.ArmedAt != nil || a.s.autoArm(a.ctx, pr.ID) {
				t.Fatalf("PR #%d was armed at the commit no review read", pr.ID)
			}
		})
	}
}

// TestRecordPRDeclinesArmInItsTransaction proves audit 5311.2: a pull request
// recorded for a head no review read is declined as it is stored, so it is
// never an open row Merge automatically could arm before the decline.
func TestRecordPRDeclinesArmInItsTransaction(t *testing.T) {
	a, _, g := firstEnv(t)
	a.exec2(`UPDATE project_repos SET auto_merge = 1`)
	f := firstForge(t, a)
	for _, tc := range []struct {
		number  int
		decline bool
	}{{71, false}, {72, true}} {
		fp := ForgePR{Number: tc.number, Title: "Recorded", URL: fmt.Sprintf("https://git.example.com/acme/app/pulls/%d", tc.number), State: "open",
			Author: "wp-bot", BaseRef: "main", HeadRef: fmt.Sprintf("wp-5311-2-%d", tc.number), HeadSHA: "9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c", HeadRepo: "acme/app"}
		g.setPR(f, "acme/app", fp, sampleDiff)
		fp.declineArm = tc.decline
		pr, err := a.s.recordPR(a.ctx, f, "acme/app", &fp, true)
		if err != nil {
			t.Fatal(err)
		}
		var declined int
		if err := a.s.db.R.QueryRow(`SELECT arm_declined FROM pull_requests WHERE id = ?`, pr.ID).Scan(&declined); err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{false: 0, true: 1}[tc.decline]; declined != want || pr.armDeclined != want {
			t.Fatalf("#%d recorded with arm_declined=%d (returned %d), want %d", tc.number, declined, pr.armDeclined, want)
		}
		if armed := a.s.autoArm(a.ctx, pr.ID); armed == tc.decline {
			t.Fatalf("#%d: autoArm = %v with declineArm = %v", tc.number, armed, tc.decline)
		}
	}
}

type twoTokenLoginForge struct {
	*shipForge
	ownToken string
	botToken string
	ownLogin string
	botLogin string
	botDown  bool
}

func (f *twoTokenLoginForge) TokenLogin(_ context.Context, fg *Forge) (string, error) {
	if fg.token == f.botToken {
		if f.botDown {
			return "", errors.New("bot token lookup failed")
		}
		return f.botLogin, nil
	}
	return f.ownLogin, nil
}

// TestAudit5342Regressions proves both findings in Audit #5342 fail before the
// structural fix and pass after it:
//  1. 5342.1: recordPR with declineArm=true and automerge label must not arm in
//     the same transaction, and recordOpened(unarmed=true) must commit
//     arm_declined=1 and unarmed state in recordPR's own transaction.
//  2. 5342.2: two-token forge with unread bot_token and synced PRs carrying
//     body-inferred codingAgent names must not bypass moved-head protection.
func TestAudit5342Regressions(t *testing.T) {
	t.Run("5342.1a recordPR declineArm blocks automerge label in-transaction", func(t *testing.T) {
		a, _, g := firstEnv(t)
		a.exec2(`UPDATE project_repos SET auto_merge = 1`)
		f := firstForge(t, a)
		fp := ForgePR{
			Number: 73, Title: "Labeled declined PR",
			URL: "https://git.example.com/acme/app/pulls/73", State: "open",
			Author: "wp-bot", BaseRef: "main", HeadRef: "wp-5342-1-label",
			HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", HeadRepo: "acme/app",
			Labels: []string{automergeLabel},
		}
		g.setPR(f, "acme/app", fp, sampleDiff)
		fp.declineArm = true
		pr, err := a.s.recordPR(a.ctx, f, "acme/app", &fp, true)
		if err != nil {
			t.Fatal(err)
		}
		var armedAt sql.NullInt64
		var armedLabel, declined int
		if err := a.s.db.R.QueryRow(`SELECT armed_at, armed_label, arm_declined FROM pull_requests WHERE id = ?`, pr.ID).Scan(&armedAt, &armedLabel, &declined); err != nil {
			t.Fatal(err)
		}
		if pr.ArmedAt != nil || armedAt.Valid || armedLabel == 1 || declined != 1 {
			t.Fatalf("recordPR(declineArm=true, automerge): pr.ArmedAt=%v db(armed_at=%v armed_label=%d arm_declined=%d), want unarmed with arm_declined=1",
				pr.ArmedAt, armedAt.Valid, armedLabel, declined)
		}
		// A follow-up sync carrying the same stale label must also not arm it.
		fp.declineArm = false
		pr2, err := a.s.recordPR(a.ctx, f, "acme/app", &fp, true)
		if err != nil {
			t.Fatal(err)
		}
		if pr2.ArmedAt != nil || a.s.autoArm(a.ctx, pr2.ID) {
			t.Fatalf("follow-up sync armed declined labeled PR #%d", pr2.ID)
		}
	})

	t.Run("5342.1b recordOpened unarmed commits declined before agent update", func(t *testing.T) {
		a, _, g := firstEnv(t)
		a.exec2(`UPDATE project_repos SET auto_merge = 1`)
		f := firstForge(t, a)
		fp := ForgePR{
			Number: 74, Title: "Unarmed opened PR",
			URL: "https://git.example.com/acme/app/pulls/74", State: "open",
			Author: "wp-bot", BaseRef: "main", HeadRef: "wp-5342-1-open",
			HeadSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", HeadRepo: "acme/app",
			Labels: []string{automergeLabel},
		}
		g.setPR(f, "acme/app", fp, sampleDiff)
		// Abort the post-recordPR agent update to prove recordPR already
		// committed arm_declined=1 and unarmed state in its own transaction.
		a.exec2(`CREATE TRIGGER fail_agent_stamp BEFORE UPDATE OF agent ON pull_requests
			BEGIN SELECT RAISE(ABORT, 'simulated agent write failure'); END`)
		actor := &Actor{User: a.admin.User, Agent: "claude"}
		_, err := a.s.recordOpened(a.ctx, actor, a.p.ID, f, "acme/app", &fp, false, 0, true)
		if err == nil {
			t.Fatal("expected agent update trigger to fail recordOpened")
		}
		a.exec2(`DROP TRIGGER fail_agent_stamp`)
		var armedAt sql.NullInt64
		var armedLabel, declined int
		if err := a.s.db.R.QueryRow(`SELECT armed_at, armed_label, arm_declined FROM pull_requests WHERE number = 74`).Scan(&armedAt, &armedLabel, &declined); err != nil {
			t.Fatal(err)
		}
		if armedAt.Valid || armedLabel == 1 || declined != 1 {
			t.Fatalf("after failed agent update: armed_at=%v armed_label=%d arm_declined=%d, want unarmed with arm_declined=1",
				armedAt.Valid, armedLabel, declined)
		}
	})

	t.Run("5342.2a two-token forge with unread bot_token stays unarmed after sync recovers", func(t *testing.T) {
		const (
			branch      = "wp-5342-2-twotoken"
			shaReviewed = "1111111111111111111111111111111111111111"
			shaMoved    = "2222222222222222222222222222222222222222"
		)
		a, _, g := firstEnv(t)
		a.exec2(`UPDATE project_repos SET auto_merge = 1`)
		g.tips = map[string]string{branch: shaReviewed}
		g.heads[branch] = shaReviewed
		_, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Two-token moved head")

		f := firstForge(t, a)
		if _, err := a.s.UpdateForge(a.ctx, a.admin, f.ID, ForgeInput{BotToken: str("bot-secret-tok")}); err != nil {
			t.Fatal(err)
		}
		f = firstForge(t, a)
		tf := &twoTokenLoginForge{
			shipForge: g,
			ownToken:  f.token,
			botToken:  f.botToken,
			ownLogin:  "robin",
			botLogin:  "agent-bot",
			botDown:   true,
		}
		a.s.Forges = tf
		a.s.botLogins.Clear()

		botPR := ForgePR{
			Number: 75, Title: "Bot token release PR",
			URL: "https://git.example.com/acme/app/pulls/75", State: "open",
			Author: "agent-bot", BaseRef: "release", HeadRef: branch,
			HeadSHA: shaMoved, HeadRepo: "acme/app",
			Labels: []string{automergeLabel},
		}
		g.setPR(f, "acme/app", botPR, sampleDiff)
		g.sm.Lock()
		g.tips[branch] = shaMoved
		g.sm.Unlock()

		if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
			t.Fatalf("shipReviewed: %v", err)
		}
		// Now bot_token lookup recovers and forge sync records #75.
		tf.botDown = false
		a.s.botLogins.Clear()
		pr, err := a.s.recordPR(a.ctx, f, "acme/app", &botPR, true)
		if err != nil {
			t.Fatal(err)
		}
		if pr.Outside {
			t.Fatal("bot PR still outside after bot_token recovered; test proves nothing")
		}
		if pr.ArmedAt != nil {
			t.Fatalf("PR #%d was armed by automerge label on unreviewed moved head", pr.Number)
		}
		if a.s.autoArm(a.ctx, pr.ID) {
			t.Fatalf("autoArm armed PR #%d on unreviewed moved head after two-token lookup recovered", pr.Number)
		}
	})

	t.Run("5342.2b synced PR with body-inferred codingAgent is still disarmed", func(t *testing.T) {
		const (
			branch      = "wp-5342-2-coding-agent"
			shaReviewed = "3333333333333333333333333333333333333333"
			shaMoved    = "4444444444444444444444444444444444444444"
		)
		a, _, g := firstEnv(t)
		a.exec2(`UPDATE project_repos SET auto_merge = 1`)
		g.tips = map[string]string{branch: shaReviewed}
		g.heads[branch] = shaReviewed
		task, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Body codingAgent PR")

		f := firstForge(t, a)
		rel := ForgePR{
			Number: 76, Title: "Backport with Claude trailer",
			Body: "Backport fix\n\nCo-Authored-By: Claude Sonnet 4.6 <noreply@anthropic.com>",
			URL:  "https://git.example.com/acme/app/pulls/76", State: "open",
			Author: "wp-bot", BaseRef: "release", HeadRef: branch,
			HeadSHA: shaReviewed, HeadRepo: "acme/app",
		}
		g.setPR(f, "acme/app", rel, sampleDiff)
		relPR, err := a.s.recordPR(a.ctx, f, "acme/app", &rel, false)
		if err != nil {
			t.Fatalf("recordPR: %v", err)
		}
		if relPR.Agent != "anthropic/claude-sonnet-4-6" {
			t.Fatalf("relPR.Agent = %q, want anthropic/claude-sonnet-4-6", relPR.Agent)
		}
		// Arm #76 on the reviewed commit before the branch moves.
		if !a.s.autoArm(a.ctx, relPR.ID) {
			t.Fatal("setup: expected autoArm to arm #76 on reviewed commit")
		}
		prMainID := recordedOpenPR(t, a, g, task, branch, shaReviewed, false)

		g.sm.Lock()
		g.tips[branch] = shaMoved
		g.sm.Unlock()
		if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
			t.Fatalf("shipReviewed: %v", err)
		}
		for _, id := range []int64{prMainID, relPR.ID} {
			var armed sql.NullInt64
			var declined int
			if err := a.s.db.R.QueryRow(`SELECT armed_at, arm_declined FROM pull_requests WHERE id = ?`, id).Scan(&armed, &declined); err != nil {
				t.Fatal(err)
			}
			if armed.Valid || declined != 1 {
				t.Fatalf("PR id=%d armed=%v arm_declined=%d, want disarmed with arm_declined=1", id, armed.Valid, declined)
			}
			if a.s.autoArm(a.ctx, id) {
				t.Fatalf("autoArm armed PR id=%d on unreviewed moved commit", id)
			}
		}
	})
}

// TestMovedHeadHoldLiftPaths verifies that a branch-level moved-head hold
// lifts cleanly once the unreviewed head is verified (by a finished PR audit
// or a newer settled pre-PR review round) or explicitly skipped by an agent
// (--skip-review per WP-ADR176).
func TestMovedHeadHoldLiftPaths(t *testing.T) {
	const (
		shaReviewed = "5555555555555555555555555555555555555555"
		shaMoved    = "6666666666666666666666666666666666666666"
	)

	t.Run("lifts after finished PR audit on moved head", func(t *testing.T) {
		const branch = "wp-lift-pr-audit"
		a, _, g := firstEnv(t)
		a.exec2(`UPDATE project_repos SET auto_merge = 1`)
		g.tips = map[string]string{branch: shaReviewed}
		g.heads[branch] = shaReviewed
		_, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Lift via PR audit")
		g.sm.Lock()
		g.tips[branch] = shaMoved
		g.sm.Unlock()
		if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
			t.Fatalf("shipReviewed: %v", err)
		}
		f := firstForge(t, a)
		fp := ForgePR{
			Number: 80, Title: "Lift via PR audit",
			URL: "https://git.example.com/acme/app/pulls/80", State: "open",
			Author: "wp-bot", BaseRef: "main", HeadRef: branch, HeadSHA: shaMoved, HeadRepo: "acme/app",
		}
		g.setPR(f, "acme/app", fp, sampleDiff)
		pr, err := a.s.recordPR(a.ctx, f, "acme/app", &fp, true)
		if err != nil {
			t.Fatal(err)
		}
		if a.s.autoArm(a.ctx, pr.ID) {
			t.Fatal("autoArm armed PR before any PR audit finished on moved head")
		}
		// Seed a finished PR audit on shaMoved created at or after the move.
		now := a.clockNow().UnixMilli() + 1000
		a.exec2(`INSERT INTO code_audits(project_id, forge_id, owner_id, pr_id, repo, target, ref, base, title, instructions, models, status, to_sha, commit_count, created_at, finished_at)
			VALUES (?, ?, ?, ?, 'acme/app', 'pr', ?, 'main', 'review', ?, '[]', ?, ?, 1, ?, ?)`,
			a.p.ID, f.ID, a.admin.User.ID, pr.ID, shaMoved, DefaultAuditInstructions, AuditDone, shaMoved, now, now)
		if !a.s.autoArm(a.ctx, pr.ID) {
			t.Fatal("autoArm stayed blocked after finished PR audit verified moved head")
		}
	})

	t.Run("lifts after newer settled pre-PR review round on moved head", func(t *testing.T) {
		const branch = "wp-lift-newer-round"
		a, _, g := firstEnv(t)
		a.exec2(`UPDATE project_repos SET auto_merge = 1`)
		g.tips = map[string]string{branch: shaReviewed}
		g.heads[branch] = shaReviewed
		_, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Lift via newer round")
		g.sm.Lock()
		g.tips[branch] = shaMoved
		g.heads[branch] = shaMoved
		g.sm.Unlock()
		if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
			t.Fatalf("shipReviewed: %v", err)
		}
		// Find the successor round scheduled by startOverAfterMove and complete it cleanly on shaMoved.
		var nextID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND id > ? ORDER BY id DESC LIMIT 1`, roundID).Scan(&nextID); err != nil {
			t.Fatalf("find successor round: %v", err)
		}
		seedDoneRoundAudit(t, a, nextID, branch, shaMoved)
		// Shipping the newer settled round opens and arms cleanly.
		if err := a.s.shipReviewed(a.ctx, nextID); err != nil {
			t.Fatalf("shipReviewed(next): %v", err)
		}
		prID, armed, declined := prArmState(t, a, branch)
		if !armed || declined != 0 {
			t.Fatalf("PR #%d after newer clean round: armed=%v arm_declined=%d, want armed=true arm_declined=0", prID, armed, declined)
		}
	})

	t.Run("lifts on explicit agent --skip-review per WP-ADR176", func(t *testing.T) {
		const branch = "wp-lift-skip-review"
		a, _, g := firstEnv(t)
		a.exec2(`UPDATE project_repos SET auto_merge = 1`)
		g.tips = map[string]string{branch: shaReviewed}
		g.heads[branch] = shaReviewed
		task, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Lift via --skip-review")
		g.sm.Lock()
		g.tips[branch] = shaMoved
		g.heads[branch] = shaMoved
		g.sm.Unlock()
		if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
			t.Fatalf("shipReviewed: %v", err)
		}
		res, err := a.ship(task.Key, ShipSkip, func(in *OpenPRInput) {
			in.Head = branch
			in.HeadSHA = shaMoved
			in.Title = task.Title
			in.Reason = "verified locally"
		})
		if err != nil {
			t.Fatalf("ship --skip-review: %v", err)
		}
		if res.Pull == nil || res.UnarmedReason != "" {
			t.Fatalf("ship --skip-review = %+v, want open PR with empty UnarmedReason", res)
		}
		mr, err := a.s.MergePR(a.ctx, &Actor{User: a.admin.User, Agent: "claude"}, res.Pull.ID, MergeInput{WhenReady: true})
		if err != nil || !mr.Armed {
			t.Fatalf("MergePR after --skip-review = %+v, %v; want Armed=true", mr, err)
		}
	})
}

// movedHeadPR moves branch onto shaMoved after a held round and records an
// open PR there, returning the PR and the moved-head round id.
func movedHeadPR(t *testing.T, a *apEnv, g *shipForge, branch string, number int, base string) (*PullRequest, int64) {
	t.Helper()
	const (
		shaReviewed = "5555555555555555555555555555555555555555"
		shaMoved    = "6666666666666666666666666666666666666666"
	)
	g.tips = map[string]string{branch: shaReviewed}
	g.heads[branch] = shaReviewed
	_, roundID := heldReviewedRound(t, a, branch, shaReviewed, "Moved "+branch)
	g.sm.Lock()
	g.tips[branch] = shaMoved
	g.sm.Unlock()
	if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
		t.Fatalf("shipReviewed: %v", err)
	}
	f := firstForge(t, a)
	fp := ForgePR{
		Number: number, Title: "Moved " + branch,
		URL: fmt.Sprintf("https://git.example.com/acme/app/pulls/%d", number), State: "open",
		Author: "wp-bot", BaseRef: base, HeadRef: branch, HeadSHA: shaMoved, HeadRepo: "acme/app",
	}
	g.setPR(f, "acme/app", fp, sampleDiff)
	pr, err := a.s.recordPR(a.ctx, f, "acme/app", &fp, true)
	if err != nil {
		t.Fatal(err)
	}
	return pr, roundID
}

// Audit 5365.2: only a full defect audit of the head lifts the moved-head hold.
func TestMovedHeadHoldNotLiftedByNarrowAudits(t *testing.T) {
	const shaMoved = "6666666666666666666666666666666666666666"
	for name, cols := range map[string]struct{ extra, attempts string }{
		"footprint":    {`purpose = 'footprint'`, ``},
		"read nothing": {`commit_count = -1`, `[{"outcome":"nothing"}]`},
		"narrow paths": {`paths = '["README.md"]'`, ``},
		"own report":   {`model = '` + ownReportModel + `'`, ``},
	} {
		t.Run(name, func(t *testing.T) {
			a, _, g := firstEnv(t)
			a.exec2(`UPDATE project_repos SET auto_merge = 1`)
			pr, _ := movedHeadPR(t, a, g, "wp-narrow-"+strings.ReplaceAll(name, " ", "-"), 81, "main")
			f := firstForge(t, a)
			now := a.clockNow().UnixMilli() + 1000
			id := a.exec2(`INSERT INTO code_audits(project_id, forge_id, owner_id, pr_id, repo, target, ref, base, title, instructions, models, status, to_sha, commit_count, created_at, finished_at)
				VALUES (?, ?, ?, ?, 'acme/app', 'pr', ?, 'main', 'review', ?, '[]', ?, ?, 1, ?, ?)`,
				a.p.ID, f.ID, a.admin.User.ID, pr.ID, shaMoved, DefaultAuditInstructions, AuditDone, shaMoved, now, now)
			a.exec2(`UPDATE code_audits SET `+cols.extra+` WHERE id = ?`, id)
			if cols.attempts != "" {
				a.exec2(`UPDATE code_audits SET attempts = ? WHERE id = ?`, cols.attempts, id)
			}
			if a.s.autoArm(a.ctx, pr.ID) {
				t.Fatalf("autoArm armed on a %s audit", name)
			}
		})
	}
}

// Audit 5365.3: a sibling PR on another base merging doesn't lift the hold.
func TestMovedHeadHoldNotLiftedBySiblingMerge(t *testing.T) {
	a, _, g := firstEnv(t)
	a.exec2(`UPDATE project_repos SET auto_merge = 1`)
	const branch = "wp-sibling-merge"
	main, _ := movedHeadPR(t, a, g, branch, 57, "main")
	f := firstForge(t, a)
	fp := ForgePR{
		Number: 65, Title: "Moved release", URL: "https://git.example.com/acme/app/pulls/65", State: "open",
		Author: "wp-bot", BaseRef: "release", HeadRef: branch, HeadSHA: "6666666666666666666666666666666666666666", HeadRepo: "acme/app",
	}
	g.setPR(f, "acme/app", fp, sampleDiff)
	rel, err := a.s.recordPR(a.ctx, f, "acme/app", &fp, true)
	if err != nil {
		t.Fatal(err)
	}
	a.exec2(`UPDATE pull_requests SET state = 'merged', merged_at = ?, opened_at = ? WHERE id = ?`, a.clockNow().UnixMilli()+5000, a.clockNow().UnixMilli(), main.ID)
	a.exec2(`UPDATE pull_requests SET opened_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), rel.ID)
	if _, why, err := a.s.branchMovedHeadHold(a.ctx, "acme/app", branch, rel.ID); err != nil || why != movedHeadArmHold {
		t.Fatalf("hold on the sibling = %q, %v; want it held", why, err)
	}
	// A pull request opened after the merge is a later one.
	a.exec2(`UPDATE pull_requests SET opened_at = ? WHERE id = ?`, a.clockNow().UnixMilli()+9000, rel.ID)
	if _, why, err := a.s.branchMovedHeadHold(a.ctx, "acme/app", branch, rel.ID); err != nil || why != "" {
		t.Fatalf("hold on a PR opened after the merge = %q, %v; want lifted", why, err)
	}
}

// Audit 5365.1: a newer round that is done but undecided doesn't lift the hold.
func TestMovedHeadHoldNotLiftedByUndecidedNewerRound(t *testing.T) {
	const shaMoved = "6666666666666666666666666666666666666666"
	a, _, g := firstEnv(t)
	a.exec2(`UPDATE project_repos SET auto_merge = 1`)
	const branch = "wp-undecided-newer"
	pr, roundID := movedHeadPR(t, a, g, branch, 82, "main")
	var nextID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND id > ? ORDER BY id DESC LIMIT 1`, roundID).Scan(&nextID); err != nil {
		t.Fatalf("find successor round: %v", err)
	}
	seedDoneRoundAudit(t, a, nextID, branch, shaMoved)
	var auditID int64
	if err := a.s.db.R.QueryRow(`SELECT audit_id FROM work_log WHERE id = ?`, nextID).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	a.exec2(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
		VALUES (?, 1, 't', 'a.go', 1, 'critical', 'p', 'rejected')`, auditID)
	if _, why, err := a.s.branchMovedHeadHold(a.ctx, "acme/app", branch, pr.ID); err != nil || why != movedHeadArmHold {
		t.Fatalf("hold with an undecided newer round = %q, %v; want held", why, err)
	}
	if a.s.autoArm(a.ctx, pr.ID) {
		t.Fatal("autoArm armed past an undecided newer round")
	}
}

// Audit 5365.4: a decision older than the move doesn't keep a pre-move arm.
func TestRoundDecidedAtIsNoEarlierThanTheMove(t *testing.T) {
	a, _, g := firstEnv(t)
	_, roundID := movedHeadPR(t, a, g, "wp-decided-at", 83, "main")
	a.exec2(`UPDATE work_log SET before_pr = json_set(before_pr, '$.moved_head_at', 4000) WHERE id = ?`, roundID)
	a.exec2(`INSERT INTO review_again_decisions(round_id, arm, created_at) VALUES (?, ?, 1000)`, roundID, AgainEnough)
	if got := a.s.roundDecidedAt(a.ctx, roundID); got != 4000 {
		t.Fatalf("roundDecidedAt = %d, want 4000 (the move)", got)
	}
}
