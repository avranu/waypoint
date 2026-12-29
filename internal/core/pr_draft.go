package core

import (
	"context"
	"fmt"
)

// SetPRDraft marks an open pull request as a draft (draft=true) or marks a
// draft pull request ready for review/merge (draft=false, i.e. undraft)
// (WP-2987). People and competent project-editor agents (>= sonnet 5.5 medium)
// may toggle draft state on any approved, non-superseded pull request across
// Forgejo, GitLab, and GitHub (#7134.3).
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

	if draft && pr.State == "draft" {
		return s.GetPullRequest(ctx, actor, pr.ID)
	}
	if !draft && pr.State == "open" {
		return s.GetPullRequest(ctx, actor, pr.ID)
	}

	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return nil, err
	}
	if f.token == "" {
		return nil, invalid("the forge has no API token; add one in Admin → Forges")
	}

	// Forgejo uses Waypoint's draft-first markReady/markDraft flow so full-run
	// CI tracking stays intact. GitHub (GraphQL draft flag) and GitLab ("Draft: "
	// prefix) use ForgePRDraftToggler / GitLab title edits directly (#7134.3).
	if draftFirstForge(f.Kind) {
		if draft {
			if err := s.markDraft(ctx, pr); err != nil {
				return nil, err
			}
			s.audit(ctx, actor, AuditEntry{Action: "pr.draft", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
				Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: "marked “" + excerpt(pr.Title, 120) + "” as draft", About: actor.AgentName()})
		} else {
			if err := s.markReady(ctx, pr); err != nil {
				return nil, err
			}
			s.audit(ctx, actor, AuditEntry{Action: "pr.ready", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
				Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: "marked “" + excerpt(pr.Title, 120) + "” ready for review", About: actor.AgentName()})
		}
		return s.GetPullRequest(ctx, actor, pr.ID)
	}

	cleanTitle := stripWIP(pr.Title)
	if cleanTitle == "" {
		return nil, invalid("pull request #%d has no title to update", pr.Number)
	}
	switch {
	case f.Kind == "github":
		toggler, ok := s.Forges.(ForgePRDraftToggler)
		if !ok {
			return nil, invalid("this forge client can't change draft state on GitHub")
		}
		if err := toggler.SetPRDraft(ctx, f, pr.Repo, pr.Number, cleanTitle, draft); err != nil {
			return nil, err
		}
	case f.Kind == "gitlab":
		if toggler, ok := s.Forges.(ForgePRDraftToggler); ok {
			if err := toggler.SetPRDraft(ctx, f, pr.Repo, pr.Number, cleanTitle, draft); err != nil {
				return nil, err
			}
		} else if ed, ok := s.Forges.(ForgePREditor); ok {
			title := cleanTitle
			if draft {
				title = "Draft: " + cleanTitle
			}
			if err := ed.EditPRTitle(ctx, f, pr.Repo, pr.Number, title); err != nil {
				return nil, err
			}
		} else {
			return nil, invalid("this forge client can't edit merge request titles")
		}
	default:
		if toggler, ok := s.Forges.(ForgePRDraftToggler); ok {
			if err := toggler.SetPRDraft(ctx, f, pr.Repo, pr.Number, cleanTitle, draft); err != nil {
				return nil, err
			}
		} else if ed, ok := s.Forges.(ForgePREditor); ok {
			title := cleanTitle
			if draft {
				title = wipPrefix + cleanTitle
			}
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
	if err := s.write(ctx, actor, func(t *tx) error {
		if draft {
			if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET state = 'draft', ready_at = NULL, ready_sha = '', ready_cand = 0 WHERE id = ? AND state = 'open' AND outside = 0`, pr.ID); err != nil {
				return err
			}
		} else {
			if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET state = 'open' WHERE id = ? AND state = 'draft' AND outside = 0 AND superseded_at IS NULL`, pr.ID); err != nil {
				return err
			}
		}
		t.audit(AuditEntry{Action: actName, Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: detailVerb, About: actor.AgentName()})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: evName, Data: map[string]any{"pr_id": pr.ID, "state": newState}})
		return nil
	}); err != nil {
		return nil, err
	}
	return s.GetPullRequest(ctx, actor, pr.ID)
}
