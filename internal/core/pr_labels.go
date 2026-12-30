package core

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// ChangePRLabelsInput is what wp pr label takes (WP-2987).
type ChangePRLabelsInput struct {
	Add    []string `json:"add,omitempty"`
	Remove []string `json:"remove,omitempty"`
}

// ChangePullRequestLabels adds and/or removes labels on a pull request on the
// forge and updates Waypoint's record (WP-2987). People and competent
// project-editor agents (>= sonnet 5.5 medium) may change labels on any
// approved open or draft pull request.
func (s *Service) ChangePullRequestLabels(ctx context.Context, actor *Actor, prID int64, in ChangePRLabelsInput) (*PRDetail, error) {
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
	if _, err := s.requireCompetentPRAgent(ctx, actor, projectID, pr, "changing pull request labels", true); err != nil {
		return nil, err
	}
	if pr.State != "open" && pr.State != "draft" {
		return nil, invalid("this pull request is %s", pr.State)
	}
	if pr.Outside {
		return nil, errPROutside(pr)
	}

	clean := func(raw []string) []string {
		var out []string
		for _, l := range raw {
			l = strings.TrimSpace(l)
			if l == "" {
				continue
			}
			if !slices.ContainsFunc(out, func(x string) bool { return strings.EqualFold(x, l) }) {
				out = append(out, l)
			}
		}
		return out
	}
	add := clean(in.Add)
	remove := clean(in.Remove)
	if len(add) == 0 && len(remove) == 0 {
		return nil, invalid("say which labels to add or remove")
	}

	// Guard against adding the automerge label as an agent when the repo merges
	// by hand, a pre-PR review block holds the branch, or diagnose/churn rules
	// block arming (#7134.4).
	if isPRGateAgent(actor) && slices.ContainsFunc(add, func(l string) bool { return strings.EqualFold(l, automergeLabel) }) {
		if err := s.refuseDiagnoseMerge(ctx, pr); err != nil {
			return nil, err
		}
		if err := s.refuseChurnMerge(ctx, actor, pr); err != nil {
			return nil, err
		}
		if _, _, why, cerr := s.branchUnarmedBlock(ctx, pr.Repo, pr.HeadRef, pr.ID); cerr != nil {
			return nil, cerr
		} else if why != "" {
			return nil, invalid("%s; a person must review and arm this pull request", why)
		}
		if byHand, err := s.agentMergePolicyRefusal(ctx, pr); err != nil {
			return nil, err
		} else if byHand != "" {
			return nil, invalid("%s", byHand)
		}
	}

	cl, ok := s.Forges.(ForgePRMeta)
	if !ok {
		return nil, invalid("this forge client can't label pull requests")
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return nil, err
	}
	if f.token == "" {
		return nil, invalid("the forge has no API token; add one in Admin → Forges")
	}
	// GitLab takes its labels as one comma-separated list, so "a,automerge"
	// would add automerge past the guard above.
	if f.Kind == "gitlab" && slices.ContainsFunc(slices.Concat(add, remove), func(l string) bool { return strings.Contains(l, ",") }) {
		return nil, invalid("a GitLab label name can't contain a comma: give each label on its own")
	}
	projects, err := s.botProjects(ctx, f.ID, pr.Repo)
	if err != nil {
		return nil, err
	}
	if err := cl.ChangePRLabels(ctx, f, pr.Repo, pr.Number, add, remove); err != nil {
		// Adds go first on some forges, so a failed removal leaves them made.
		s.reconcilePRFromForgeAsync(ctx, f, pr.Repo, pr.Number, "label", err, nil)
		return nil, fmt.Errorf("label %s#%d: %w", pr.Repo, pr.Number, err)
	}

	var parts []string
	if len(add) > 0 {
		parts = append(parts, "added "+strings.Join(add, ", "))
	}
	if len(remove) > 0 {
		parts = append(parts, "removed "+strings.Join(remove, ", "))
	}
	detail := fmt.Sprintf("updated labels (%s) on “%s”", strings.Join(parts, "; "), excerpt(pr.Title, 120))

	err = s.write(ctx, actor, func(t *tx) error {
		// Start from the row as it is now, not as read before the forge call:
		// another label change or a forge sync may have landed since.
		cur, err := s.prByID(ctx, t, pr.ID)
		if err != nil {
			return err
		}
		// Apply add before remove to match httpForgeClient.ChangePRLabels
		// order on GitHub and Forgejo (#7260.7).
		labels := slices.Clone(cur.Labels)
		for _, a := range add {
			if !slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, a) }) {
				labels = append(labels, a)
			}
		}
		for _, rem := range remove {
			labels = slices.DeleteFunc(labels, func(l string) bool { return strings.EqualFold(l, rem) })
		}
		lb, err := json.Marshal(labels)
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET labels = ? WHERE id = ?`, string(lb), pr.ID); err != nil {
			return err
		}
		// Recorded here, the forge's webhook sees nothing new, so the labelled
		// event is this write's to emit.
		next := *cur
		next.Labels = labels
		for _, l := range addedLabels(cur, &next) {
			for _, pid := range projects {
				t.emit(&Event{Kind: EvPRLabeled, ProjectID: pid, New: l, Data: prEventData(&next, map[string]any{"label": l})})
			}
		}
		t.audit(AuditEntry{Action: "pr.label", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: detail, About: actor.AgentName()})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "labeled", Data: map[string]any{"pr_id": pr.ID}})
		return nil
	})
	if err != nil {
		s.reconcilePRFromForgeAsync(ctx, f, pr.Repo, pr.Number, "label", err, nil)
		return nil, err
	}
	if slices.ContainsFunc(add, func(l string) bool { return strings.EqualFold(l, CIUrgentLabel) }) && pr.ArmedAt != nil && pr.QueuedAt != nil {
		s.lineChangedAsync(lineOf(pr))
	}
	return s.GetPullRequest(ctx, actor, pr.ID)
}
