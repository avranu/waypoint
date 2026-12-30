package core

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// SetPRDraft marks an open pull request as a draft (draft=true) or marks a
// draft pull request ready for review/merge (draft=false, i.e. undraft)
// (WP-2987). People and competent project-editor agents (>= sonnet 5.5 medium)
// may toggle draft state on any approved, non-superseded pull request across
// Forgejo, GitLab, and GitHub (#7134.3).
//
// Explicitly drafting a PR (draft=true) clears wip_auto and disarms/unqueues
// auto-merge so the merge line does not immediately flip it back to open and
// merge it (#7228.7). Internal draft-first re-drafting (markDraft) keeps
// wip_auto=1 so Waypoint can promote it again after the next round.
func (s *Service) SetPRDraft(ctx context.Context, actor *Actor, prID int64, draft bool) (*PRDetail, error) {
	if err := actor.Need(PermPullsWrite); err != nil {
		return nil, err
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	projectID, err := s.mayEditPRIn(ctx, actor, pr)
	if err != nil {
		return nil, err
	}
	action := "marking a pull request ready"
	if draft {
		action = "marking a pull request as draft"
	}
	if _, err := s.requireCompetentPRAgent(ctx, actor, projectID, pr, action, true); err != nil {
		return nil, err
	}
	if pr.State != "open" && pr.State != "draft" {
		return nil, invalid("this pull request is %s", pr.State)
	}
	if pr.Outside {
		return nil, errPROutside(pr)
	}
	if pr.SupersededAt != nil {
		return nil, invalid("this pull request was superseded by %s", pr.supersededByText())
	}

	if draft && pr.State == "draft" && !pr.WipAuto && pr.ArmedAt == nil && pr.QueuedAt == nil {
		return s.GetPullRequest(ctx, actor, pr.ID)
	}
	if !draft && pr.State == "open" {
		return s.GetPullRequest(ctx, actor, pr.ID)
	}

	// Already a draft on the forge, but still marked wip_auto or armed/queued
	// (e.g. a Forgejo wp ship draft): clear auto-promotion and disarm locally
	// without re-editing the forge title (#7228.7, #7260.4).
	if draft && pr.State == "draft" {
		unlockMerge := forgeLocks.lock(fmt.Sprintf("merge:%d", pr.ID))
		err = s.write(ctx, actor, func(t *tx) error {
			cur, err := s.prByID(ctx, t, pr.ID)
			if err != nil {
				return err
			}
			hasAutoLabel := slices.ContainsFunc(cur.Labels, func(l string) bool { return strings.EqualFold(l, automergeLabel) })
			if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET
				ready_at = NULL, ready_sha = '', ready_cand = 0, wip_auto = 0,
				armed_at = NULL, armed_by = NULL, armed_agent = '', armed_style = '', armed_note = '',
				armed_label = CASE WHEN armed_label = 1 OR ? THEN 2 ELSE armed_label END,
				arm_declined = 1, merge_wake_at = NULL, merge_retry_n = 0, queued_at = NULL
				WHERE id = ? AND state = 'draft' AND outside = 0`, hasAutoLabel, pr.ID); err != nil {
				return err
			}
			if err := closeLineSpan(ctx, t, pr.ID, s.now(), "marked draft"); err != nil {
				return err
			}
			t.audit(AuditEntry{Action: "pr.draft", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
				Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: "marked “" + excerpt(stripWIP(pr.Title), 120) + "” as draft", About: actor.AgentName()})
			t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "draft", Data: map[string]any{"pr_id": pr.ID, "state": "draft"}})
			return nil
		})
		unlockMerge()
		if err != nil {
			return nil, err
		}
		bg := withoutLineLocks(context.WithoutCancel(ctx))
		s.nudgeMergeWaiters(bg, pr)
		s.nudgeLine(bg, pr)
		return s.GetPullRequest(ctx, actor, pr.ID)
	}

	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return nil, err
	}
	if f.token == "" {
		return nil, invalid("the forge has no API token; add one in Admin → Forges")
	}

	// Marking ready on Forgejo uses Waypoint's draft-first markReadyWith flow so
	// full-run CI tracking stays intact, while recording a single accurate
	// manual pr.ready audit entry under actor (#7228.17).
	if !draft && draftFirstForge(f.Kind) {
		if err := s.markReadyWith(ctx, pr, nil, actor, true); err != nil {
			return nil, err
		}
		return s.GetPullRequest(ctx, actor, pr.ID)
	}

	projects, err := s.botProjects(ctx, f.ID, pr.Repo)
	if err != nil {
		return nil, err
	}
	cleanTitle := stripWIP(pr.Title)
	if cleanTitle == "" {
		return nil, invalid("pull request #%d has no title to update", pr.Number)
	}
	switch f.Kind {
	case "github":
		toggler, ok := s.Forges.(ForgePRDraftToggler)
		if !ok {
			return nil, invalid("this forge client can't change draft state on GitHub")
		}
		if err := toggler.SetPRDraft(ctx, f, pr.Repo, pr.Number, cleanTitle, draft); err != nil {
			return nil, err
		}
	default:
		if toggler, ok := s.Forges.(ForgePRDraftToggler); ok {
			if err := toggler.SetPRDraft(ctx, f, pr.Repo, pr.Number, cleanTitle, draft); err != nil {
				return nil, err
			}
		} else if ed, ok := s.Forges.(ForgePREditor); ok {
			title := draftTitleForForge(f.Kind, cleanTitle, draft)
			if err := ed.EditPRTitle(ctx, f, pr.Repo, pr.Number, title); err != nil {
				return nil, err
			}
		} else {
			return nil, invalid("this forge client can't edit pull request titles")
		}
	}

	newState, actName, evName, detailVerb := "open", "pr.ready", "ready", "marked “"+excerpt(cleanTitle, 120)+"” ready for review"
	if draft {
		newState, actName, evName, detailVerb = "draft", "pr.draft", "draft", "marked “"+excerpt(cleanTitle, 120)+"” as draft"
	}
	var unlockMerge func()
	if draft {
		unlockMerge = forgeLocks.lock(fmt.Sprintf("merge:%d", pr.ID))
	}
	err = s.write(ctx, actor, func(t *tx) error {
		if draft {
			// Explicitly drafting a PR clears wip_auto and disarms/unqueues
			// auto-merge (and suppresses armByLabel when automerge label is
			// present) so neither the merge line nor the forge webhook re-arms
			// or promotes it (#7228.7, #7260.4).
			if err := s.holdDraftedPR(ctx, t, pr.ID); err != nil {
				return err
			}
		} else {
			before, err := s.prByID(ctx, t, pr.ID)
			if err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET state = 'open' WHERE id = ? AND state = 'draft' AND outside = 0 AND superseded_at IS NULL`, pr.ID); err != nil {
				return err
			}
			if err := s.noteLocalPRChange(ctx, t, before, projects); err != nil {
				return err
			}
		}
		t.audit(AuditEntry{Action: actName, Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: detailVerb, About: actor.AgentName()})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: evName, Data: map[string]any{"pr_id": pr.ID, "state": newState}})
		return nil
	})
	if unlockMerge != nil {
		unlockMerge()
	}
	if err != nil {
		var after func(context.Context)
		if draft {
			// The forge read brings back the state alone: the hold on
			// promoting and merging it is Waypoint's to record again.
			after = func(bg context.Context) {
				if err := s.write(bg, actor, func(t *tx) error { return s.holdDraftedPR(bg, t, pr.ID) }); err != nil {
					s.log.WarnContext(bg, "hold drafted pull request after reconciling", "repo", pr.Repo, "number", pr.Number, "err", err)
				}
			}
		}
		s.reconcilePRFromForgeAsync(ctx, f, pr.Repo, pr.Number, evName, err, after)
		return nil, err
	}
	if draft {
		bg := withoutLineLocks(context.WithoutCancel(ctx))
		s.nudgeMergeWaiters(bg, pr)
		s.nudgeLine(bg, pr)
	}
	return s.GetPullRequest(ctx, actor, pr.ID)
}

// holdDraftedPR records a person's or agent's explicit draft: it clears
// wip_auto and disarms and unqueues auto-merge.
func (s *Service) holdDraftedPR(ctx context.Context, t *tx, prID int64) error {
	cur, err := s.prByID(ctx, t, prID)
	if err != nil {
		return err
	}
	hasAutoLabel := slices.ContainsFunc(cur.Labels, func(l string) bool { return strings.EqualFold(l, automergeLabel) })
	if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET
		state = 'draft', ready_at = NULL, ready_sha = '', ready_cand = 0, wip_auto = 0,
		armed_at = NULL, armed_by = NULL, armed_agent = '', armed_style = '', armed_note = '',
		armed_label = CASE WHEN armed_label = 1 OR ? THEN 2 ELSE armed_label END,
		arm_declined = 1, merge_wake_at = NULL, merge_retry_n = 0, queued_at = NULL
		WHERE id = ? AND state IN ('open', 'draft') AND outside = 0`, hasAutoLabel, prID); err != nil {
		return err
	}
	return closeLineSpan(ctx, t, prID, s.now(), "marked draft")
}

// reconcilePRFromForgeAsync triggers a best-effort background sync of a PR
// from the forge when a forge mutation succeeded, in whole or in part, without
// Waypoint recording it (#7228.8, #7228.9, #7228.33). after, if given, runs
// once the forge's state is recorded.
func (s *Service) reconcilePRFromForgeAsync(ctx context.Context, f *Forge, repo string, number int, action string, writeErr error, after func(context.Context)) {
	s.log.WarnContext(ctx, "forge PR mutation not recorded; reconciling from forge",
		"action", action, "repo", repo, "number", number, "err", writeErr)
	if f == nil {
		return
	}
	prc, ok := s.Forges.(ForgePRs)
	if !ok {
		return
	}
	bg := withoutLineLocks(context.WithoutCancel(ctx))
	s.goBG(func() {
		fctx, cancel := context.WithTimeout(bg, 15*time.Second)
		defer cancel()
		fresh, err := prc.GetPR(fctx, f, repo, number)
		if err != nil || fresh == nil {
			s.log.WarnContext(bg, "reconcile pull request from forge failed", "action", action, "repo", repo, "number", number, "err", err)
			return
		}
		// fire: the change did happen on the forge, and once it is recorded the
		// webhook finds nothing new to tell the bots and automations.
		if _, err := s.recordPR(bg, f, repo, fresh, true); err != nil {
			s.log.WarnContext(bg, "record reconciled pull request failed", "action", action, "repo", repo, "number", number, "err", err)
			return
		}
		if after != nil {
			after(bg)
		}
	})
}
