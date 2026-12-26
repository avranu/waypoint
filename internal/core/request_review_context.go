package core

import (
	"context"
	"net/url"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/requestreview"
)

const maxRequestReviewWorkspaceProjects = 30

// loadRequestReviewWorkspace loads a compact, access-checked catalog of active
// sibling projects (plus their attached repositories and non-ephemeral
// environments) visible to the request's recipient. This gives the adversarial
// reviewer cross-project awareness of existing self-hosted services and repos
// without leaking private projects the recipient cannot view (WP-2864).
func (s *Service) loadRequestReviewWorkspace(ctx context.Context, r *Request) []requestreview.WorkspaceProject {
	if r == nil || r.userID <= 0 {
		return nil
	}
	u, err := s.userByID(ctx, s.db.R, r.userID)
	if err != nil || u == nil {
		return nil
	}
	// Set Agent so HidesDrafts() is true while keeping the recipient's own
	// project visibility.
	actor := &Actor{User: u, Agent: "waypoint/request-review"}
	projects, err := s.ListProjects(ctx, actor, false)
	if err != nil || len(projects) == 0 {
		return nil
	}

	ownKey := ""
	if r.Project != nil {
		ownKey = r.Project.Key
	}
	var siblings []*Project
	var ids []int64
	for _, p := range projects {
		if p == nil || p.Archived || (ownKey != "" && strings.EqualFold(p.Key, ownKey)) {
			continue
		}
		siblings = append(siblings, p)
		ids = append(ids, p.ID)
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
				if !slices.Contains(reposByProj[pid], repo) {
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
				if label != "" && !slices.Contains(envsByProj[pid], label) {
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
