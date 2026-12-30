package core

import (
	"context"
	"net/url"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/requestreview"
)

const (
	maxRequestReviewWorkspaceProjects = 30
	maxWorkspaceReposPerProject       = 4
	maxWorkspaceEnvsPerProject        = 3
)

// loadRequestReviewWorkspace loads a compact, access-checked catalog of active
// sibling projects (plus their attached repositories and non-ephemeral
// environments) visible to every human who can view the request (the request's
// recipient, and when the request belongs to a project, every non-guest editor
// or owner of that project). Guest-only project visibility is excluded so
// sharing a single issue never exposes another project's repos/environments,
// and cross-editor visibility is intersected so one editor's private projects
// never leak through a shared project's persisted adversarial review (WP-2864).
func (s *Service) loadRequestReviewWorkspace(ctx context.Context, r *Request) []requestreview.WorkspaceProject {
	if r == nil || r.userID <= 0 {
		return nil
	}
	ownerActor := s.requestReviewOwnerActor(ctx, r)
	if ownerActor == nil {
		return nil
	}
	viewerIDs := s.requestReviewViewerIDs(ctx, r)
	if len(viewerIDs) == 0 {
		return nil
	}

	ownKey := ""
	if r.Project != nil {
		ownKey = r.Project.Key
	}

	// Intersect active non-guest projects across all viewers who can read this
	// request's persisted adversarial review, honoring any runner-job or
	// filing-actor scope on the request owner (audit #6700.1, WP-2864).
	var common []*Project
	var commonSet map[int64]bool
	for i, uid := range viewerIDs {
		var actor *Actor
		if uid == r.userID {
			actor = ownerActor
		} else {
			u, err := s.userByID(ctx, s.db.R, uid)
			if err != nil || u == nil {
				return nil
			}
			actor = &Actor{User: u, Agent: "waypoint/request-review"}
		}
		projects, err := s.ListProjects(ctx, actor, false)
		if err != nil {
			return nil
		}
		visible := make(map[int64]*Project, len(projects))
		for _, p := range projects {
			if p == nil || p.Archived || (ownKey != "" && strings.EqualFold(p.Key, ownKey)) {
				continue
			}
			// Require real membership/admin access (never guest-only issue shares).
			if p.Role == "" || p.Role == "guest" {
				continue
			}
			visible[p.ID] = p
		}
		if i == 0 {
			commonSet = make(map[int64]bool, len(visible))
			for id, p := range visible {
				commonSet[id] = true
				common = append(common, p)
			}
		} else {
			for id := range commonSet {
				if _, ok := visible[id]; !ok {
					delete(commonSet, id)
				}
			}
		}
		if len(commonSet) == 0 {
			return nil
		}
	}

	var siblings []*Project
	var ids []int64
	for _, p := range common {
		if commonSet[p.ID] {
			siblings = append(siblings, p)
			ids = append(ids, p.ID)
		}
	}
	if len(siblings) == 0 {
		return nil
	}

	reposByProj := make(map[int64][]string, len(ids))
	// #nosec G202 -- placeholders(len(ids)) produces only ? markers
	if rows, err := s.db.R.QueryContext(ctx, `SELECT project_id, repo FROM project_repos WHERE project_id IN (`+placeholders(len(ids))+`) ORDER BY id`, int64Args(ids)...); err == nil {
		for rows.Next() {
			var pid int64
			var repo string
			if rows.Scan(&pid, &repo) == nil && strings.TrimSpace(repo) != "" {
				if len(reposByProj[pid]) < maxWorkspaceReposPerProject && !slices.Contains(reposByProj[pid], repo) {
					reposByProj[pid] = append(reposByProj[pid], repo)
				}
			}
		}
		rows.Close()
	}

	envsByProj := make(map[int64][]string, len(ids))
	// #nosec G202 -- placeholders(len(ids)) produces only ? markers
	if rows, err := s.db.R.QueryContext(ctx, `SELECT project_id, name, kind, url FROM environments
		WHERE project_id IN (`+placeholders(len(ids))+`) AND ephemeral = 0 AND stopped_at IS NULL ORDER BY id`, int64Args(ids)...); err == nil {
		for rows.Next() {
			var pid int64
			var name, kind, rawURL string
			if rows.Scan(&pid, &name, &kind, &rawURL) == nil {
				label := formatWorkspaceEnv(name, kind, rawURL)
				if label != "" && len(envsByProj[pid]) < maxWorkspaceEnvsPerProject && !slices.Contains(envsByProj[pid], label) {
					envsByProj[pid] = append(envsByProj[pid], label)
				}
			}
		}
		rows.Close()
	}

	// Prioritize projects that carry concrete repos, environments, or
	// descriptions so container-only parent folders don't crowd out actual
	// services when a workspace has >30 projects.
	type scored struct {
		wp    requestreview.WorkspaceProject
		score int
	}
	list := make([]scored, 0, len(siblings))
	for _, p := range siblings {
		repos := reposByProj[p.ID]
		envs := envsByProj[p.ID]
		desc := strings.TrimSpace(p.Description)
		sc := 0
		if len(envs) > 0 {
			sc += 4
		}
		if len(repos) > 0 {
			sc += 2
		}
		if desc != "" {
			sc++
		}
		list = append(list, scored{
			wp: requestreview.WorkspaceProject{
				Key:          p.Key,
				Name:         p.Name,
				Description:  desc,
				Repos:        repos,
				Environments: envs,
			},
			score: sc,
		})
	}
	slices.SortStableFunc(list, func(a, b scored) int {
		if a.score != b.score {
			return b.score - a.score
		}
		return strings.Compare(a.wp.Key, b.wp.Key)
	})
	if len(list) > maxRequestReviewWorkspaceProjects {
		list = list[:maxRequestReviewWorkspaceProjects]
	}
	out := make([]requestreview.WorkspaceProject, len(list))
	for i, item := range list {
		out[i] = item.wp
	}
	return out
}

// requestReviewViewerIDs returns every user who can read r and its persisted
// AdversarialReview under requestVisible: always r.userID, plus every owner or
// editor on r.projectID (when set). Fails closed to nil if the membership query
// errors so a read fault can never widen visibility.
func (s *Service) requestReviewViewerIDs(ctx context.Context, r *Request) []int64 {
	ids := []int64{r.userID}
	if !r.projectID.Valid {
		return ids
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT user_id FROM project_members WHERE project_id = ? AND role IN ('owner', 'editor') ORDER BY user_id`,
		r.projectID.Int64)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return nil
		}
		if uid > 0 && !slices.Contains(ids, uid) {
			ids = append(ids, uid)
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return ids
}

func formatWorkspaceEnv(name, kind, rawURL string) string {
	name = strings.TrimSpace(name)
	kind = strings.TrimSpace(kind)
	if name == "" {
		name = kind
	}
	cleanURL := sanitizeEnvURL(rawURL)
	if name != "" && cleanURL != "" {
		return name + " (" + cleanURL + ")"
	}
	if cleanURL != "" {
		return cleanURL
	}
	return name
}

func sanitizeEnvURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	// Strip credentials, path, query string, and fragment so environment URLs
	// never leak tokens or webhook secrets into review prompts.
	u.User = nil
	u.Path = ""
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}
