package core

import (
	"context"
	"database/sql"
	"errors"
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
		f.shipForge.setPR(fg, repo, *pr, sampleDiff)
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
		_ = a.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ?`, disabledActor.User.ID, NotifyAutopilot).Scan(&disabledNotices)
		_ = a.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ?`, a.admin.User.ID, NotifyAutopilot).Scan(&ownerNotices)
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
		_ = a.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ? AND body LIKE '%taskless stopped%'`, a.admin.User.ID, NotifyAutopilot).Scan(&ownerNotices)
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
		_ = a.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ? AND body LIKE '%renamed project stopped%'`, a.admin.User.ID, NotifyAutopilot).Scan(&ownerNotices)
		if ownerNotices != 1 {
			t.Fatalf("sent %d notices to active project owner after project key rename, want 1", ownerNotices)
		}
	})
}
