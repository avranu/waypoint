package core

import (
	"context"
	"crypto/tls"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

func apiErr(status int, body string, hdr map[string]string) error {
	resp := &http.Response{StatusCode: status, Header: http.Header{}}
	for k, v := range hdr {
		resp.Header.Set(k, v)
	}
	return apiErrorOf("POST", "/x", resp, []byte(body))
}

// What passes by waiting is retried and what doesn't is refused, by what the
// forge or the network said (WP-1370).
func TestShipRefusedClassifiesForgeAnswers(t *testing.T) {
	var syn *json.SyntaxError
	_ = json.Unmarshal([]byte("<html>"), new(any))
	jerr := json.Unmarshal([]byte("<html>"), new(map[string]any))
	if !errors.As(jerr, &syn) {
		t.Fatalf("setup: %T", jerr)
	}
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"400":                       {apiErr(400, "bad", nil), true},
		"401":                       {apiErr(401, "", nil), true},
		"403 plain":                 {apiErr(403, "forbidden", nil), true},
		"403 with Retry-After":      {apiErr(403, "", map[string]string{"Retry-After": "60"}), false},
		"403 secondary limit":       {apiErr(403, "You have exceeded a secondary rate limit", nil), false},
		"403 limit remaining 0":     {apiErr(403, "", map[string]string{"X-RateLimit-Remaining": "0"}), false},
		"404":                       {apiErr(404, "", nil), true},
		"409":                       {apiErr(409, "", nil), false},
		"410":                       {apiErr(410, "", nil), true},
		"422":                       {apiErr(422, "", nil), true},
		"423":                       {apiErr(423, "", nil), false},
		"429":                       {apiErr(429, "", nil), false},
		"500":                       {apiErr(500, "", nil), false},
		"502":                       {apiErr(502, "", nil), false},
		"504":                       {apiErr(504, "", nil), false},
		"302":                       {apiErr(302, "", nil), true},
		"tls":                       {fmt.Errorf("get: %w", &tls.CertificateVerificationError{}), true},
		"200 with a login page":     {fmt.Errorf("decode: %w", jerr), true},
		"truncated body":            {fmt.Errorf("decode: %w", errors.New("unexpected EOF")), false},
		"permanent refusal":         {permanentShip("Cannot skip adversarial review on WP-1"), true},
		"wrapped permanent refusal": {fmt.Errorf("open: %w", permanentShip("the pull request needs a title")), true},
		"forge setup fault":         {&forgeSetupError{cause: "bad tls", err: errors.New("x")}, true},
		"forge down":                {&forgeDownError{what: "down", then: "try again", err: errors.New("503")}, false},
		// A plain InvalidError can clear before a later try.
		"stage gate":        {kernel.Invalid("Cannot ship WP-1 yet: deliverable \"Plan\" is still processing."), false},
		"quality gate":      {kernel.Invalid("pre-ship quality gate blocked: no test evidence"), false},
		"duplicate open PR": {kernel.Invalid("WP-1 already has an open pull request"), false},
		"no forge token":    {kernel.Invalid("the forge has no API token; add one in Admin → Forges"), false},
	} {
		if got := shipRefused(tc.err); got != tc.want {
			t.Errorf("%s: shipRefused = %v, want %v", name, got, tc.want)
		}
	}
}

func TestShipWaitHonoursRetryAfterAndSpreadsRounds(t *testing.T) {
	err := apiErr(429, "", map[string]string{"Retry-After": "7200"})
	if w := shipWait(1, 1, err); w < 2*time.Hour {
		t.Fatalf("wait %s ignores Retry-After", w)
	}
	if w := shipWait(1, 1, apiErr(429, "", map[string]string{"Retry-After": "999999"})); w > 7*time.Hour {
		t.Fatalf("wait %s isn't capped", w)
	}
	if shipWait(1, 3, nil) == shipWait(2, 3, nil) {
		t.Fatal("two rounds that failed together wait the same")
	}
}

func TestRecordPRRefusesNoNumber(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical"})
	var fid int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&fid); err != nil {
		t.Fatal(err)
	}
	f := &Forge{ID: fid}
	if _, err := e.s.recordPR(e.ctx, f, "acme/app", &ForgePR{Title: "x", State: "open"}, false); err == nil {
		t.Fatal("a pull request with no number was recorded")
	}
	var n int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM pull_requests WHERE number = 0`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d pull requests recorded as #0 (%v)", n, err)
	}
}

// WP-2688: an unreviewed held round for a task whose structured workflow fell
// back to full pre-PR review must fail closed and stop immediately with an
// actionable wp ship --review message instead of retrying ShipSkip for 24h.
func TestHeldShipStopsImmediatelyWhenStructuredRequiresShipReview(t *testing.T) {
	for _, tc := range []struct {
		name   string
		endRun bool
	}{
		{name: "open run release", endRun: false},
		{name: "ended run release", endRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLoopEnv(t, map[string]string{"": "critical"})
			var pid int64
			if err := e.s.db.R.QueryRow(`SELECT project_id FROM issues WHERE id = ?`, e.task.ID).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			now := e.s.nowMS()
			e.exec(`INSERT INTO structured_stage_runs
				(issue_id, project_id, stage_index, stage_id, stage_name, state, review_enabled, blind, max_rounds, reflexion_json, updated_at)
				VALUES (?, ?, 0, 'plan', 'Plan', ?, 1, 1, 2, '[]', ?),
				       (?, ?, 1, 'ship', 'Verify & Ship', ?, 0, 1, 1, '[]', ?)`,
				e.task.ID, pid, StructuredStageFallback, now, e.task.ID, pid, StructuredStageWorking, now)
			if need, err := e.s.structuredRequiresShipReview(e.ctx, e.task.ID); err != nil || !need {
				t.Fatal("setup: expected structuredRequiresShipReview to be true")
			}

			r1 := e.review("Merge loses an update")
			if tc.endRun {
				e.exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'released' WHERE id = (SELECT run_id FROM work_log WHERE id = ?)`, e.clockNow().UnixMilli(), r1)
				e.exec(`UPDATE work_log SET state = 'failed', reason = 'no report came back', ended_at = ? WHERE id = ?`, e.clockNow().UnixMilli(), r1)
				e.tickAll(time.Minute)
			} else {
				e.tickAll(reviewRunMax + autopilotNothingRetry + time.Minute)
			}
			e.s.Wait()

			if n := len(e.g.created); n != 0 {
				t.Fatalf("opened %d PRs for structured-review-required task without review, want 0", n)
			}
			bp := roundBeforePR(e.ctx, e.s.db.R, r1)
			// WP-2622: an unsettled round with a completed audit dispatches the
			// bounded pre-PR fixer (never opening an unreviewed PR); once
			// fixer/recovery cannot complete, it stops cleanly with ShipStop.
			if bp == nil || (bp.FixJobID == 0 && bp.ShipStop == "") {
				t.Fatalf("expected pre-PR fixer dispatch or immediate stop, got bp=%+v", bp)
			}
			if bp.ShipTries != 0 {
				t.Fatalf("ship_tries = %d, want 0 (never retries unreviewed ShipSkip)", bp.ShipTries)
			}
			// Escalating when recovery/fixer exhausts stops cleanly with 0 PRs
			// and notifies the person.
			if bp.ShipStop == "" {
				if err := e.s.escalateUnsettledRound(e.ctx, r1, nil, "pre-PR review did not settle"); err != nil {
					t.Fatal(err)
				}
				bp = roundBeforePR(e.ctx, e.s.db.R, r1)
			}
			if bp == nil || bp.ShipStop == "" {
				t.Fatalf("expected ShipStop set after escalation, got bp=%+v", bp)
			}
			if n := len(e.g.created); n != 0 {
				t.Fatalf("opened %d PRs after escalation, want 0", n)
			}
			var title, body string
			if err := e.s.db.R.QueryRow(`SELECT title, body FROM notifications WHERE title LIKE '%did not settle%' ORDER BY id DESC LIMIT 1`).Scan(&title, &body); err != nil {
				t.Fatalf("expected escalation notification: %v", err)
			}
			if strings.Contains(body, "the forge refused it") {
				t.Errorf("notice body = %q, must not mislabel policy stop as forge refusal", body)
			}
			if n := e.noticeCount("%did not settle%"); n != 1 {
				t.Fatalf("told %d times, want 1", n)
			}

			// Subsequent ticks over several hours must not retry or re-notify.
			for range 6 {
				e.tickAll(31 * time.Minute)
				e.s.Wait()
			}
			if n := len(e.g.created); n != 0 {
				t.Fatalf("opened %d PRs after stop, want 0", n)
			}
			if n := e.noticeCount("%did not settle%"); n != 1 {
				t.Fatalf("told %d times after subsequent ticks, want 1", n)
			}
			if n := e.noticeCount("Waypoint can't open%"); n != 0 {
				t.Fatalf("sent %d retry notices, want 0", n)
			}
		})
	}
}

// WP-2688: deterministic validation/policy rejections (InvalidError) from
// OpenPullRequest are permanent refusals in shipRefused/shipEnds, stop on the
// first try without a 24-hour retry loop, and are not mislabelled as "the forge
// refused it" (unlike forgeSetupError).
func TestShipEndsStopsOnInvalidErrorWithoutForgeLabel(t *testing.T) {
	t.Run("OpenPullRequest InvalidError stops on first try", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		e.reviewedUntilShip()
		var r1 int64
		if err := e.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&r1); err != nil {
			t.Fatal(err)
		}
		// The ship names a task that doesn't exist, which OpenPullRequest
		// refuses for good.
		e.exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.also', json('["APP-99999"]')) WHERE id = ?`, r1)

		e.finishShip()

		if n := len(e.g.created); n != 0 {
			t.Fatalf("opened %d PRs, want 0", n)
		}
		bp := roundBeforePR(e.ctx, e.s.db.R, r1)
		if bp == nil || bp.ShipStop == "" || !bp.ShipRefused || bp.ShipTries != 1 {
			t.Fatalf("expected immediate permanent refusal on try 1, got bp=%+v", bp)
		}
		var body string
		if err := e.s.db.R.QueryRow(`SELECT body FROM notifications WHERE title LIKE '%pull request not opened%' ORDER BY id DESC LIMIT 1`).Scan(&body); err != nil {
			t.Fatalf("expected stop notification: %v", err)
		}
		if !strings.Contains(body, "APP-99999 isn't a task you can ship") {
			t.Errorf("notice body = %q, want validation rejection reason", body)
		}
		if strings.Contains(body, "the forge refused it") {
			t.Errorf("notice body = %q, must not say 'the forge refused it' for Waypoint validation error", body)
		}
		// Must not retry on later ticks.
		for range 4 {
			e.tickAll(31 * time.Minute)
			e.s.Wait()
		}
		bp2 := roundBeforePR(e.ctx, e.s.db.R, r1)
		if bp2.ShipTries != 1 {
			t.Fatalf("ship_tries grew to %d after refusal, want 1", bp2.ShipTries)
		}
		if n := e.noticeCount("%pull request not opened%"); n != 1 {
			t.Fatalf("told %d times, want 1", n)
		}
	})

	t.Run("forgeSetupError keeps forge refusal wording", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r1 := e.review("Merge loses an update")
		fsErr := &forgeSetupError{cause: "git.example: bad certificate", err: errors.New("x509")}
		if !e.s.shipEnds(e.ctx, r1, fsErr, false) {
			t.Fatal("shipEnds did not end round for forgeSetupError")
		}
		var body string
		if err := e.s.db.R.QueryRow(`SELECT body FROM notifications WHERE title LIKE '%pull request not opened%' ORDER BY id DESC LIMIT 1`).Scan(&body); err != nil {
			t.Fatalf("expected stop notification: %v", err)
		}
		if !strings.Contains(body, "the forge refused it") {
			t.Errorf("forgeSetupError notice body = %q, want 'the forge refused it'", body)
		}
	})

	t.Run("reconstructed untyped refusal avoids blaming the forge", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r1 := e.review("Merge loses an update")
		e.exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_refused', json('true')) WHERE id = ?`, r1)
		if !e.s.shipEnds(e.ctx, r1, errors.New("pre-ship quality gate blocked: missing tests"), true) {
			t.Fatal("shipEnds did not end round for persisted ShipRefused")
		}
		var body string
		if err := e.s.db.R.QueryRow(`SELECT body FROM notifications WHERE title LIKE '%pull request not opened%' ORDER BY id DESC LIMIT 1`).Scan(&body); err != nil {
			t.Fatalf("expected stop notification: %v", err)
		}
		if !strings.Contains(body, "refused") {
			t.Errorf("notice body = %q, want 'refused'", body)
		}
		if strings.Contains(body, "the forge refused it") {
			t.Errorf("notice body = %q, must not attribute untyped persisted refusal to the forge", body)
		}
	})

	t.Run("StateReviewing structured gate stays transient and recovers once settled", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		e.reviewedUntilShip()
		var r1, pid int64
		if err := e.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&r1); err != nil {
			t.Fatal(err)
		}
		if err := e.s.db.R.QueryRow(`SELECT project_id FROM issues WHERE id = ?`, e.task.ID).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		e.exec(`INSERT INTO structured_stage_runs
			(issue_id, project_id, stage_index, stage_id, stage_name, state, review_enabled, blind, max_rounds, reflexion_json, updated_at)
			VALUES (?, ?, 0, 'plan', 'Plan', ?, 1, 0, 2, '[]', ?)`,
			e.task.ID, pid, StructuredStageReviewing, e.s.nowMS())

		e.finishShip()

		bp := roundBeforePR(e.ctx, e.s.db.R, r1)
		if bp == nil || bp.ShipStop != "" || bp.ShipRefused || bp.ShipTries != 1 {
			t.Fatalf("StateReviewing must stay retryable, got bp=%+v", bp)
		}
		if n := len(e.g.created); n != 0 {
			t.Fatalf("opened %d PRs while stage reviewing, want 0", n)
		}

		// Once the stage finishes, the next retry opens the PR cleanly.
		e.exec(`UPDATE structured_stage_runs SET state = ? WHERE issue_id = ?`, StructuredStageDone, e.task.ID)
		e.tickAll(5 * time.Minute)
		e.s.Wait()
		if n := len(e.g.created); n != 1 {
			t.Fatalf("opened %d PRs after stage settled, want 1", n)
		}
	})
}

// WP-2688: verify bp.Also handling (both structured-review-required and
// unresolvable keys) and the direct-person exemption in shipOpen.
func TestHeldShipAlsoAndDirectPersonExemption(t *testing.T) {
	t.Run("bp.Also with structured fallback stops immediately naming Also key", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical"})
		other, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: "APP", Title: "Also task"})
		if err != nil {
			t.Fatal(err)
		}
		var pid int64
		if err := e.s.db.R.QueryRow(`SELECT project_id FROM issues WHERE id = ?`, other.ID).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		now := e.s.nowMS()
		e.exec(`INSERT INTO structured_stage_runs
			(issue_id, project_id, stage_index, stage_id, stage_name, state, review_enabled, blind, max_rounds, reflexion_json, updated_at)
			VALUES (?, ?, 0, 'plan', 'Plan', ?, 1, 1, 2, '[]', ?),
			       (?, ?, 1, 'ship', 'Verify & Ship', ?, 0, 1, 1, '[]', ?)`,
			other.ID, pid, StructuredStageFallback, now, other.ID, pid, StructuredStageWorking, now)

		r1 := e.review("Merge loses an update")
		e.exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.also', json(?)) WHERE id = ?`,
			fmt.Sprintf(`[%q]`, strings.ToLower(other.Key)), r1)
		e.exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'released' WHERE id = (SELECT run_id FROM work_log WHERE id = ?)`, e.clockNow().UnixMilli(), r1)
		e.exec(`UPDATE work_log SET state = 'failed', reason = 'no report came back', ended_at = ? WHERE id = ?`, e.clockNow().UnixMilli(), r1)
		e.tickAll(time.Minute)
		e.s.Wait()

		if n := len(e.g.created); n != 0 {
			t.Fatalf("opened %d PRs, want 0", n)
		}
		bp := roundBeforePR(e.ctx, e.s.db.R, r1)
		// WP-2622: never falls back to ShipSkip; dispatches the pre-PR fixer on
		// the completed audit (0 PRs opened, 0 ShipTries), and direct shipOpen
		// with !reviewed still refuses with structuredReviewRequiredKey naming
		// the Also key.
		if bp == nil || (bp.FixJobID == 0 && bp.ShipStop == "") || bp.ShipTries != 0 {
			t.Fatalf("expected pre-PR fixer or stop with 0 ship_tries, got bp=%+v", bp)
		}
		r, err := roundByID(e.ctx, e.s.db.R, r1)
		if err != nil || r == nil {
			t.Fatal(err)
		}
		if reqKey, err := e.s.structuredReviewRequiredKey(e.ctx, r, bp); err != nil || reqKey != other.Key {
			t.Fatalf("structuredReviewRequiredKey = (%q, %v), want %q", reqKey, err, other.Key)
		}
	})

	t.Run("bp.Also with unresolvable key stops cleanly without looping", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical"})
		r1 := e.review("Merge loses an update")
		// Cleanly finish the round with 0 findings so the server actually tries
		// to ship it and hits permanent refusal on the unresolvable Also key.
		e.exec(`DELETE FROM code_audit_findings WHERE audit_id = (SELECT audit_id FROM work_log WHERE id = ?)`, r1)
		e.exec(`UPDATE work_log SET state = 'done', read_state = 'done', ended_at = ?, before_pr = json_set(before_pr, '$.also', json('["APP-99999"]')) WHERE id = ?`,
			e.clockNow().UnixMilli(), r1)
		e.exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'released' WHERE id = (SELECT run_id FROM work_log WHERE id = ?)`, e.clockNow().UnixMilli(), r1)
		e.tickAll(time.Minute)
		e.s.Wait()

		if n := len(e.g.created); n != 0 {
			t.Fatalf("opened %d PRs, want 0", n)
		}
		bp := roundBeforePR(e.ctx, e.s.db.R, r1)
		if bp == nil || bp.ShipStop == "" || !bp.ShipRefused || bp.ShipTries != 1 {
			t.Fatalf("expected immediate permanent refusal for missing Also key, got bp=%+v", bp)
		}
		for range 4 {
			e.tickAll(31 * time.Minute)
			e.s.Wait()
		}
		if bp2 := roundBeforePR(e.ctx, e.s.db.R, r1); bp2.ShipTries != 1 {
			t.Fatalf("ship_tries grew to %d after refusal, want 1", bp2.ShipTries)
		}
	})

	t.Run("direct person actor is exempt from structured-fallback shipOpen stop", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical"})
		var pid int64
		if err := e.s.db.R.QueryRow(`SELECT project_id FROM issues WHERE id = ?`, e.task.ID).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		now := e.s.nowMS()
		e.exec(`INSERT INTO structured_stage_runs
			(issue_id, project_id, stage_index, stage_id, stage_name, state, review_enabled, blind, max_rounds, reflexion_json, updated_at)
			VALUES (?, ?, 0, 'plan', 'Plan', ?, 1, 1, 2, '[]', ?),
			       (?, ?, 1, 'ship', 'Verify & Ship', ?, 0, 1, 1, '[]', ?)`,
			e.task.ID, pid, StructuredStageFallback, now, e.task.ID, pid, StructuredStageWorking, now)

		r1 := e.review("Merge loses an update")
		r, err := roundByID(e.ctx, e.s.db.R, r1)
		if err != nil || r == nil {
			t.Fatalf("roundByID: %v", err)
		}
		bp := roundBeforePR(e.ctx, e.s.db.R, r1)
		agent := e.s.shipAgent(e.ctx, r, "", r.sessionID.Int64)
		sh := &shipRun{
			r: r, bp: bp, in: shipRoundIn{round: r1, user: e.admin.User, userID: e.admin.User.ID, agent: agent, why: "manual release"},
			reviewed: false, given: true, title: bp.Title,
			actor: e.admin, // direct person: Agent == ""
		}
		done, err := e.s.shipOpen(e.ctx, sh)
		if err != nil || done || sh.res == nil || sh.res.Pull == nil {
			t.Fatalf("direct person shipOpen = (done=%v, err=%v, res=%+v), want opened PR", done, err, sh.res)
		}
		if len(e.g.created) != 1 {
			t.Fatalf("opened %d PRs for direct person, want 1", len(e.g.created))
		}
	})
}

// WP-2688: OpenPullRequest's refusal of a skipped review is permanent for a
// fallback stage. A stopped stage can be aborted, so its refusal is retried and
// the same ship then passes.
func TestOpenPullRequestSkippedStructuredReviewRefusals(t *testing.T) {
	for _, tc := range []struct {
		state     string
		permanent bool
	}{{string(StructuredStageFallback), true}, {string(StructuredStageFailed), false}} {
		t.Run(tc.state, func(t *testing.T) {
			e := newLoopEnv(t, map[string]string{"": "critical"})
			var pid int64
			if err := e.s.db.R.QueryRow(`SELECT project_id FROM issues WHERE id = ?`, e.task.ID).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			now := e.s.nowMS()
			e.exec(`INSERT INTO structured_stage_runs
				(issue_id, project_id, stage_index, stage_id, stage_name, state, review_enabled, blind, max_rounds, reflexion_json, updated_at)
				VALUES (?, ?, 0, 'plan', 'Plan', ?, 1, 1, 2, '[]', ?),
				       (?, ?, 1, 'ship', 'Verify & Ship', ?, 0, 1, 1, '[]', ?)`,
				e.task.ID, pid, tc.state, now, e.task.ID, pid, StructuredStageWorking, now)
			ship := func() error {
				_, err := e.s.OpenPullRequest(e.ctx, e.ag, OpenPRInput{
					Project: "APP", Repo: "acme/app", Head: "wp-1-first", Title: "First",
					For: e.task.Key, Issue: e.task.Key, Review: ShipSkip, Reason: "test",
				})
				return err
			}
			err := ship()
			if err == nil || !strings.Contains(err.Error(), "review") || !kernel.IsInvalid(err) || shipRefused(err) != tc.permanent {
				t.Fatalf("err = %v (refused %v), want an InvalidError, permanent %v", err, shipRefused(err), tc.permanent)
			}
			if tc.permanent {
				return
			}
			if _, _, err := e.s.stages.AbortStages(e.ctx, SystemActor(), pid, e.task.ID, "test"); err != nil {
				t.Fatal(err)
			}
			if err := ship(); err != nil {
				t.Fatalf("same ship after the stage was aborted: %v", err)
			}
		})
	}
}

// WP-2688: a failed read of the stages is not "no review required".
func TestStructuredRequiresShipReviewReadFault(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical"})
	e.exec(`ALTER TABLE structured_stage_runs RENAME TO structured_stage_runs_gone`)
	if need, err := e.s.structuredRequiresShipReview(e.ctx, e.task.ID); err == nil || need {
		t.Fatalf("structuredRequiresShipReview = (%v, %v), want the read's error", need, err)
	}
}

// WP-2688: an Also task the actor can see but not edit is refused as such, not
// as a missing key.
func TestShipAlsoNamesMissingEditAccess(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical"})
	p, err := e.s.projectByRef(e.ctx, e.s.db.R, "APP")
	if err != nil {
		t.Fatal(err)
	}
	vic := e.user("vic", false)
	if err := e.s.SetMember(e.ctx, e.admin, "APP", "vic", "viewer"); err != nil {
		t.Fatal(err)
	}
	err = e.s.shipAlso(e.ctx, vic, p, &OpenPRInput{Also: []string{e.task.Key}})
	if err == nil || !strings.Contains(err.Error(), "edit access to "+e.task.Key) || !shipRefused(err) {
		t.Fatalf("viewer: %v, want a permanent refusal naming the missing edit access", err)
	}
}

// WP-2688: a task lookup that fails to read doesn't say the task is missing,
// so the ship is tried again.
func TestShipAlsoReadFaultIsNotARefusal(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical"})
	p, err := e.s.projectByRef(e.ctx, e.s.db.R, "APP")
	if err != nil {
		t.Fatal(err)
	}
	also := func() error {
		return e.s.shipAlso(e.ctx, e.ag, p, &OpenPRInput{Also: []string{"APP-99999"}})
	}
	if err := also(); !shipRefused(err) {
		t.Fatalf("missing task: %v, want a permanent refusal", err)
	}
	e.exec(`ALTER TABLE issue_aliases RENAME TO issue_aliases_gone`)
	if err := also(); err == nil || kernel.IsInvalid(err) || shipRefused(err) {
		t.Fatalf("failed read: %v, want the read's own error, to be tried again", err)
	}
}

// WP-2688: the "keeps trying" notice isn't sent with the refusal that stops
// the round, and still is when an earlier refusal failed to stop it.
func TestShipTriedRefusedNotice(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical"})
	r1 := e.review("Merge loses an update")
	refusal := permanentShip("the pull request needs a title")
	first := e.s.nowMS()
	e.s.shipTried(e.ctx, r1, e.task.Key, first, errors.New("forge unavailable"))
	later := first + heldShipRetry.Milliseconds() + 1
	e.s.shipTried(e.ctx, r1, e.task.Key, later, refusal)
	if n := e.noticeCount("Waypoint can't open%"); n != 0 {
		t.Fatalf("sent %d retry notices with the refusal that stops the round, want 0", n)
	}
	e.s.shipTried(e.ctx, r1, e.task.Key, later+1, refusal)
	if n := e.noticeCount("Waypoint can't open%"); n != 1 {
		t.Fatalf("sent %d retry notices after a stop that failed, want 1", n)
	}
}

type draftFaultConnector struct {
	drv   driver.Driver
	dsn   string
	fault error
}

func (c *draftFaultConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &draftFaultConn{Conn: conn, fault: c.fault}, nil
}

func (c *draftFaultConnector) Driver() driver.Driver { return c.drv }

type draftFaultConn struct {
	driver.Conn
	fault error
}

func (c *draftFaultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.TrimSpace(query) == "SELECT draft FROM issues WHERE id = ?" {
		return nil, c.fault
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func (c *draftFaultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

func withDraftReadFault(t *testing.T, e *loopEnv, fault error) {
	t.Helper()
	var seq int
	var name, file string
	if err := e.s.db.R.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file); err != nil {
		t.Fatalf("PRAGMA database_list: %v", err)
	}
	orig := e.s.db.R
	wrapped := sql.OpenDB(&draftFaultConnector{drv: orig.Driver(), dsn: file, fault: fault})
	t.Cleanup(func() {
		e.s.db.R = orig
		_ = wrapped.Close()
	})
	e.s.db.R = wrapped
}

// WP-2688 (audit 5749.1, 5749.2): a failed or cancelled isDraft lookup in
// issueRole must propagate its error rather than masquerading as not-found:
// shipAlso must retry instead of permanently refusing a real Also task, and
// OpenPullRequest / refuseDiagnoseShip / AgentDone must fail closed instead of
// skipping structured or diagnose-round gates. Real drafts stay hidden.
func TestDraftReadFaultDoesNotPermanentRefuseOrBypassShipGates(t *testing.T) {
	faults := []struct {
		name string
		err  error
	}{
		{name: "db read fault", err: errors.New("sqlite busy: draft read failed")},
		{name: "context canceled", err: context.Canceled},
	}

	for _, f := range faults {
		t.Run("shipAlso/"+f.name, func(t *testing.T) {
			e := newLoopEnv(t, map[string]string{"": "critical"})
			other, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: "APP", Title: "Also task"})
			if err != nil {
				t.Fatal(err)
			}
			p, err := e.s.projectByRef(e.ctx, e.s.db.R, "APP")
			if err != nil {
				t.Fatal(err)
			}
			withDraftReadFault(t, e, f.err)

			err = e.s.shipAlso(e.ctx, e.ag, p, &OpenPRInput{Also: []string{other.Key}})
			if err == nil || !errors.Is(err, f.err) {
				t.Fatalf("shipAlso err = %v, want %v", err, f.err)
			}
			if shipRefused(err) || kernel.IsInvalid(err) {
				t.Fatalf("shipAlso treated draft read fault as permanent refusal: %v", err)
			}
		})

		t.Run("OpenPullRequest/"+f.name, func(t *testing.T) {
			e := newLoopEnv(t, map[string]string{"": "critical"})
			var pid int64
			if err := e.s.db.R.QueryRow(`SELECT project_id FROM issues WHERE id = ?`, e.task.ID).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			now := e.s.nowMS()
			e.exec(`INSERT INTO structured_stage_runs
				(issue_id, project_id, stage_index, stage_id, stage_name, state, review_enabled, blind, max_rounds, reflexion_json, updated_at)
				VALUES (?, ?, 0, 'plan', 'Plan', ?, 1, 1, 2, '[]', ?),
				       (?, ?, 1, 'ship', 'Verify & Ship', ?, 0, 1, 1, '[]', ?)`,
				e.task.ID, pid, StructuredStageFallback, now, e.task.ID, pid, StructuredStageWorking, now)
			withDraftReadFault(t, e, f.err)

			res, err := e.s.OpenPullRequest(e.ctx, e.ag, OpenPRInput{
				Project: "APP", Repo: "acme/app", Head: "wp-1-first", Title: "First",
				For: e.task.Key, Issue: e.task.Key, Review: ShipSkip, Reason: "test",
			})
			if err == nil || !errors.Is(err, f.err) {
				t.Fatalf("OpenPullRequest = (res=%+v, err=%v), want %v", res, err, f.err)
			}
			if len(e.g.created) != 0 {
				t.Fatalf("opened %d PRs despite draft read fault on fallback task, want 0", len(e.g.created))
			}
			if shipRefused(err) {
				t.Fatalf("OpenPullRequest draft read fault marked permanent: %v", err)
			}
		})

		t.Run("refuseDiagnoseShip/"+f.name, func(t *testing.T) {
			e := newLoopEnv(t, map[string]string{"": "critical"})
			withDraftReadFault(t, e, f.err)

			err := e.s.refuseDiagnoseShip(e.ctx, e.ag, []string{e.task.Key})
			if err == nil || !errors.Is(err, f.err) {
				t.Fatalf("refuseDiagnoseShip err = %v, want %v", err, f.err)
			}
		})

		t.Run("AgentDone/"+f.name, func(t *testing.T) {
			e := newLoopEnv(t, map[string]string{"": "critical"})
			var pid int64
			if err := e.s.db.R.QueryRow(`SELECT project_id FROM issues WHERE id = ?`, e.task.ID).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			now := e.s.nowMS()
			e.exec(`INSERT INTO structured_stage_runs
				(issue_id, project_id, stage_index, stage_id, stage_name, state, review_enabled, blind, max_rounds, reflexion_json, updated_at)
				VALUES (?, ?, 0, 'plan', 'Plan', ?, 1, 1, 2, '[]', ?),
				       (?, ?, 1, 'ship', 'Verify & Ship', ?, 0, 1, 1, '[]', ?)`,
				e.task.ID, pid, StructuredStageFallback, now, e.task.ID, pid, StructuredStageWorking, now)
			withDraftReadFault(t, e, f.err)

			_, err := e.s.AgentDone(e.ctx, e.ag, e.task.Key, AgentDoneInput{Comment: "done"})
			if err == nil || !errors.Is(err, f.err) {
				t.Fatalf("AgentDone err = %v, want %v", err, f.err)
			}
		})
	}

	t.Run("real draft stays hidden and refused in shipAlso", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical"})
		draft, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: "APP", Title: "Draft task", Draft: true})
		if err != nil {
			t.Fatal(err)
		}
		p, err := e.s.projectByRef(e.ctx, e.s.db.R, "APP")
		if err != nil {
			t.Fatal(err)
		}
		err = e.s.shipAlso(e.ctx, e.ag, p, &OpenPRInput{Also: []string{draft.Key}})
		if err == nil || !shipRefused(err) {
			t.Fatalf("shipAlso on real draft = %v, want permanent refusal", err)
		}
	})
}
