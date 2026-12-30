package core

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// EditPRInput is what wp pr edit changes; nil leaves a field.
type EditPRInput struct {
	Title *string
	Body  *string
	// Base retargets it: a wrong base is fixed without closing it, which
	// would lose its number and review history (WP-634).
	Base *string
}

// EditPullRequest changes a pull request's title, description or base on
// the forge. A draft keeps its "WIP: " prefix; Waypoint's record keeps the
// clean title. Any editor of a project that has its repo (including any
// agent) may edit it.
func (s *Service) EditPullRequest(ctx context.Context, actor *Actor, prID int64, in EditPRInput) error {
	if err := actor.Need(PermPullsWrite); err != nil {
		return err
	}
	defer forgeLocks.lock(fmt.Sprintf("stackmove:%d", prID))()
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return err
	}
	projectID, err := s.mayEditPRIn(ctx, actor, pr)
	if err != nil {
		return err
	}
	if pr.State != "open" && pr.State != "draft" {
		return invalid("it is %s", pr.State)
	}
	if in.Title == nil && in.Body == nil && in.Base == nil {
		return invalid("say what to change: a title, a description or a base")
	}
	// A coding-agent line in a description makes a pull request an agent's,
	// one agents may supersede (WP-2278): an agent can't claim another's so.
	if in.Body != nil && actor.WritesAsAgent() && pr.Agent == "" && codingAgent(*in.Body, "") != "" {
		return kernel.Forbidden("this pull request isn't recorded as an agent's: leave the agent attribution line out of its description")
	}
	base := ""
	if in.Base != nil {
		if base = strings.TrimSpace(*in.Base); base == "" {
			return invalid("the base can't be empty")
		}
		if base == pr.HeadRef {
			return invalid("%s is the pull request's own branch; its base is another", base)
		}
	}
	var rb ForgePRRetargeter
	if base != "" && base != pr.BaseRef {
		var ok bool
		if rb, ok = s.Forges.(ForgePRRetargeter); !ok {
			return invalid("this forge client can't change a pull request's base")
		}
	}
	if in.Title == nil && in.Body == nil && rb == nil {
		return nil
	}
	var ed ForgePREditor
	if in.Title != nil || in.Body != nil {
		var ok bool
		if ed, ok = s.Forges.(ForgePREditor); !ok {
			return invalid("this forge client can't edit pull requests")
		}
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return err
	}
	if f.token == "" {
		return invalid("the forge has no API token; add one in Admin → Forges")
	}
	title, applied := "", []string{}
	var ferr error
	if in.Title != nil {
		if title = stripWIP(*in.Title); title == "" {
			return invalid("the title can't be empty")
		}
		forgeTitle := title
		if pr.State == "draft" {
			forgeTitle = wipPrefix + title
		}
		if ferr = ed.EditPRTitle(ctx, f, pr.Repo, pr.Number, forgeTitle); ferr == nil {
			applied = append(applied, "title")
		}
	}
	if in.Body != nil && ferr == nil {
		if ferr = ed.EditPRBody(ctx, f, pr.Repo, pr.Number, *in.Body); ferr == nil {
			applied = append(applied, "body")
		}
	}
	if rb != nil && ferr == nil {
		if ferr = rb.EditPRBase(ctx, f, pr.Repo, pr.Number, base); ferr == nil {
			applied = append(applied, "base")
		}
	}
	if len(applied) == 0 {
		return ferr
	}
	werr := s.write(ctx, actor, func(t *tx) error {
		var parts []string
		for _, a := range applied {
			switch a {
			case "title":
				if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET title = ? WHERE id = ?`, excerpt(title, 300), pr.ID); err != nil {
					return err
				}
				parts = append(parts, "retitled")
			case "body":
				parts = append(parts, "edited the description")
			case "base":
				if err := setPRBase(ctx, t, pr.ID, base, s.now()); err != nil {
					return err
				}
				parts = append(parts, "moved the base from "+pr.BaseRef+" to "+base)
			}
		}
		name := " “" + excerpt(pr.Title, 120) + "”"
		detail := ""
		switch len(parts) {
		case 0:
		case 1:
			detail = parts[0] + name
			if applied[0] != "title" {
				detail = parts[0] + " of" + name
			}
		default:
			detail = "edited" + name + ": " + strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
		}
		t.audit(AuditEntry{Action: "pr.edit", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: detail})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "edited", Data: map[string]any{"pr_id": pr.ID}})
		return nil
	})
	if ferr != nil {
		if werr != nil {
			s.log.WarnContext(ctx, "record the edits of a pull request made before the forge refused one", "pr", prID, "err", werr)
		}
		return ferr
	}
	if werr != nil && slices.Contains(applied, "base") {
		return fmt.Errorf("the forge was changed (the base is now %s) and recording it failed: %w", base, werr)
	}
	return werr
}

// setPRBase records a pull request's new base. Each base has its own merge
// queue: its place in the old one means nothing in the new one, where it
// joins again.
func setPRBase(ctx context.Context, t *tx, prID int64, base string, at time.Time) error {
	_, err := t.ExecContext(ctx, `UPDATE pull_requests SET base_ref = ?, queued_at = NULL WHERE id = ?`, base, prID)
	if err != nil {
		return err
	}
	return closeLineSpan(ctx, t, prID, at, "base changed")
}

// retargetStackChildBase records a stacked child's move onto its merged
// parent's base. When preserveQueue is true (the child is armed and riding a
// live candidate on the root merge line), it keeps or sets queued_at so the
// child stays in the root merge line and burst-lands on the passed candidate
// instead of being dropped and cancelled (WP-ADR153 pt 3, WP-2589).
func retargetStackChildBase(ctx context.Context, t *tx, prID int64, base string, preserveQueue bool, at time.Time) error {
	if !preserveQueue {
		return setPRBase(ctx, t, prID, base, at)
	}
	_, err := t.ExecContext(ctx, `UPDATE pull_requests SET base_ref = ?, queued_at = COALESCE(queued_at, ?) WHERE id = ?`, base, at.UnixMilli(), prID)
	return err
}

func (c *httpForgeClient) EditPRBody(ctx context.Context, f *Forge, repo string, number int, body string) error {
	if f.Kind == "gitlab" {
		return c.do(ctx, f, http.MethodPut, fmt.Sprintf("%s/merge_requests/%d", glProject(repo), number), map[string]string{"description": body}, nil)
	}
	return c.do(ctx, f, http.MethodPatch, fmt.Sprintf("/repos/%s/pulls/%d", repo, number), map[string]string{"body": body}, nil)
}

// ForgePRRetargeter changes the branch a pull request merges into
// (httpForgeClient has it).
type ForgePRRetargeter interface {
	EditPRBase(ctx context.Context, f *Forge, repo string, number int, base string) error
}

func (c *httpForgeClient) EditPRBase(ctx context.Context, f *Forge, repo string, number int, base string) error {
	if f.Kind == "gitlab" {
		return c.do(ctx, f, http.MethodPut, fmt.Sprintf("%s/merge_requests/%d", glProject(repo), number), map[string]string{"target_branch": base}, nil)
	}
	return c.do(ctx, f, http.MethodPatch, fmt.Sprintf("/repos/%s/pulls/%d", repo, number), map[string]string{"base": base}, nil)
}
