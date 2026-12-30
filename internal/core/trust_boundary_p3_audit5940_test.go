package core

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// Audit #5940.2 regression: transient dependency-bot safety-screen failures
// must not fall through to mention scanning / issue linking / EvIssueLinked
// in RefreshPullRequests (hooked or webhook-less) or pull webhook handling.
func TestTrustBoundaryP3_Audit5940_TransientScreenErrorSkipsMentionsScan(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hooked bool
	}{
		{name: "hooked_repo_refreshPR", hooked: true},
		{name: "webhookless_repo_onForgePull", hooked: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			se := newShipEnv(t, "github")
			if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT OR IGNORE INTO forge_people(forge_id, login, user_id, person_only) VALUES (?, 'dependabot[bot]', NULL, 0)`, se.f.ID); err != nil {
				t.Fatal(err)
			}
			if tc.hooked {
				if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE project_repos SET hook_seen_at = ? WHERE forge_id = ? AND repo = ?`, se.s.nowMS(), se.f.ID, "me/app"); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE project_repos SET hook_seen_at = NULL WHERE forge_id = ? AND repo = ?`, se.f.ID, "me/app"); err != nil {
					t.Fatal(err)
				}
			}
			var screenErr error
			se.s.LLM = &auditScreenFakeLLM{onComplete: func(_, _ string) (string, error) {
				if screenErr != nil {
					return "", screenErr
				}
				return `{"flags":[],"reason":""}`, nil
			}}
			if err := se.s.EnsureDefaultAI(se.ctx, "http://opencode:4096", "", "opencode/big-pickle"); err != nil {
				t.Fatal(err)
			}

			iss, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Target issue for 5940.2"})
			if err != nil {
				t.Fatal(err)
			}

			// 1. Record a clean open Dependabot PR with no issue mentions.
			depURL := "https://github.com/me/app/pull/59402"
			dep := ForgePR{
				Number:  59402,
				Title:   "Bump lodash from 4.17.20 to 4.17.21",
				Body:    "Clean release notes.",
				URL:     depURL,
				Author:  "dependabot[bot]",
				HeadRef: "dependabot/npm_and_yarn/lodash-4.17.21",
				HeadSHA: "aaaa59402222",
				State:   "open",
			}
			pr, err := se.s.recordPR(se.ctx, se.f, "me/app", &dep, false)
			if err != nil {
				t.Fatalf("initial recordPR: %v", err)
			}
			if pr.Outside {
				t.Fatalf("expected clean initial Dependabot PR, got outside=true")
			}

			// 2. Transient screen failure + body-only edit adding "Fixes <KEY>".
			screenErr = errors.New("503 upstream screen timeout")
			edited := dep
			edited.Body = fmt.Sprintf("Edited body during screen outage. Fixes %s", iss.Key)
			se.sg.listed = []*ForgePR{&edited}

			se.s.RefreshPullRequests(se.ctx)
			se.s.Wait()

			var linkCount, mentionCount, linkedEvCount int
			if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM external_links WHERE issue_id = ? AND url = ?`, iss.ID, depURL).Scan(&linkCount); err != nil {
				t.Fatal(err)
			}
			if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM forge_mentions WHERE issue_id = ? AND item_url = ?`, iss.ID, depURL).Scan(&mentionCount); err != nil {
				t.Fatal(err)
			}
			if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM events WHERE kind = ? AND issue_id = ?`, EvIssueLinked, iss.ID).Scan(&linkedEvCount); err != nil {
				t.Fatal(err)
			}
			if linkCount != 0 || mentionCount != 0 || linkedEvCount != 0 {
				t.Fatalf("5940.2 (%s): transient screen failure bypassed into mentions/links: external_links=%d forge_mentions=%d EvIssueLinked=%d",
					tc.name, linkCount, mentionCount, linkedEvCount)
			}

			// 3. Settled transition (merged) during transient screen failure:
			// records merged state while retaining old title and skipping
			// unscreened body mention scan.
			merged := dep
			merged.State = "merged"
			merged.Body = fmt.Sprintf("Merged body during outage mentioning %s", iss.Key)
			se.sg.listed = []*ForgePR{&merged}

			se.s.RefreshPullRequests(se.ctx)
			se.s.Wait()

			got := se.pr(59402)
			if got.State != "merged" || got.Title != dep.Title {
				t.Fatalf("5940.2 (%s): merged transition during transient error: state=%q title=%q, want merged / %q",
					tc.name, got.State, got.Title, dep.Title)
			}
			if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM forge_mentions WHERE issue_id = ? AND item_url = ?`, iss.ID, depURL).Scan(&mentionCount); err != nil {
				t.Fatal(err)
			}
			if mentionCount != 0 {
				t.Fatalf("5940.2 (%s): settled transition during transient screen outage recorded %d unscreened forge_mentions", tc.name, mentionCount)
			}
		})
	}

	t.Run("pull_webhook_transient_screen_error_skips_scanPull", func(t *testing.T) {
		se := newShipEnv(t, "github")
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT OR IGNORE INTO forge_people(forge_id, login, user_id, person_only) VALUES (?, 'dependabot[bot]', NULL, 0)`, se.f.ID); err != nil {
			t.Fatal(err)
		}
		var screenErr error
		se.s.LLM = &auditScreenFakeLLM{onComplete: func(_, _ string) (string, error) {
			if screenErr != nil {
				return "", screenErr
			}
			return `{"flags":[],"reason":""}`, nil
		}}
		if err := se.s.EnsureDefaultAI(se.ctx, "http://opencode:4096", "", "opencode/big-pickle"); err != nil {
			t.Fatal(err)
		}

		iss, err := se.s.CreateIssue(se.ctx, se.admin, IssueInput{Project: se.p.Key, Title: "Webhook target for 5940.2"})
		if err != nil {
			t.Fatal(err)
		}

		depURL := "https://github.com/me/app/pull/59403"
		dep := ForgePR{
			Number:  59403,
			Title:   "Bump axios from 1.6.0 to 1.6.1",
			Body:    "Clean initial release notes.",
			URL:     depURL,
			Author:  "dependabot[bot]",
			HeadRef: "dependabot/npm_and_yarn/axios-1.6.1",
			HeadSHA: "bbbb59403333",
			State:   "open",
		}
		if _, err := se.s.recordPR(se.ctx, se.f, "me/app", &dep, false); err != nil {
			t.Fatalf("initial recordPR: %v", err)
		}

		screenErr = errors.New("503 upstream screen timeout")
		editedBody := fmt.Sprintf("Edited via webhook during screen outage. Fixes %s", iss.Key)
		editedPR := dep
		editedPR.Body = editedBody
		ev := &forgeEvent{
			kind:   "pull",
			repo:   "me/app",
			branch: dep.HeadRef,
			pr:     &editedPR,
			item: &ForgeItem{
				Number: dep.Number,
				Title:  dep.Title,
				Body:   editedBody,
				State:  dep.State,
				URL:    depURL,
				IsPR:   true,
				Author: dep.Author,
			},
		}
		if err := se.s.handleForgeEvent(se.ctx, se.f, ev); err == nil || !strings.Contains(err.Error(), "screen dependency-bot") {
			t.Fatalf("5940.2 webhook: expected transient screen error from handleForgeEvent, got %v", err)
		}
		se.s.Wait()

		var linkCount, mentionCount, linkedEvCount int
		if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM external_links WHERE issue_id = ? AND url = ?`, iss.ID, depURL).Scan(&linkCount); err != nil {
			t.Fatal(err)
		}
		if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM forge_mentions WHERE issue_id = ? AND item_url = ?`, iss.ID, depURL).Scan(&mentionCount); err != nil {
			t.Fatal(err)
		}
		if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM events WHERE kind = ? AND issue_id = ?`, EvIssueLinked, iss.ID).Scan(&linkedEvCount); err != nil {
			t.Fatal(err)
		}
		if linkCount != 0 || mentionCount != 0 || linkedEvCount != 0 {
			t.Fatalf("5940.2 webhook: transient screen failure bypassed into mentions/links: external_links=%d forge_mentions=%d EvIssueLinked=%d",
				linkCount, mentionCount, linkedEvCount)
		}
	})
}
