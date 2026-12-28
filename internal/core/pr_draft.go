package core

import (
	"context"
	"fmt"
)

// SetPRDraft marks an open pull request as a draft (draft=true) or marks a
// draft pull request ready for review/merge (draft=false, i.e. undraft)
// (WP-2987). People and competent project-editor agents (>= sonnet 5.5 medium)
// may toggle draft state on any approved, non-superseded pull request.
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
	if _, err := s.requireCompetentPRAgent(ctx, actor, action); err != nil {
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

	if draft {
		if pr.State == "draft" {
			return s.GetPullRequest(ctx, actor, pr.ID)
		}
		if err := s.markDraft(ctx, pr); err != nil {
			return nil, err
		}
		s.audit(ctx, actor, AuditEntry{Action: "pr.draft", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: "marked “" + excerpt(pr.Title, 120) + "” as draft", About: actor.AgentName()})
	} else {
		if pr.State == "open" {
			return s.GetPullRequest(ctx, actor, pr.ID)
		}
		if err := s.markReady(ctx, pr); err != nil {
			return nil, err
		}
		s.audit(ctx, actor, AuditEntry{Action: "pr.ready", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: "marked “" + excerpt(pr.Title, 120) + "” ready for review", About: actor.AgentName()})
	}
	return s.GetPullRequest(ctx, actor, pr.ID)
}
