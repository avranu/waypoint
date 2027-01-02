package core

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	pathpkg "path"
	"strings"

	"go.yaml.in/yaml/v3"
)

// ForgeDirLister lists a directory of a repo at a ref and reads its files.
type ForgeDirLister interface {
	// DirAt returns the paths of the files in the directory, nil when there
	// is no such directory.
	DirAt(ctx context.Context, f *Forge, repo, path, ref string) ([]string, error)
	FileAt(ctx context.Context, f *Forge, repo, path, ref string) (string, error)
}

// ForgeTreeLister is the optional extension of ForgeDirLister that returns
// both files and subdirectories of a directory at ref (WP-2086).
type ForgeTreeLister interface {
	DirEntriesAt(ctx context.Context, f *Forge, repo, path, ref string) (files, dirs []string, err error)
}

func (c *httpForgeClient) DirAt(ctx context.Context, f *Forge, repo, path, ref string) ([]string, error) {
	files, _, err := c.DirEntriesAt(ctx, f, repo, path, ref)
	return files, err
}

type gitTreeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
}

// gitTreeEntries lists the immediate entries of a single Git tree object
// (non-recursive). For Forgejo/Gitea it pages through truncated responses.
func (c *httpForgeClient) gitTreeEntries(ctx context.Context, f *Forge, repo, ref string) ([]gitTreeEntry, error) {
	escaped := url.PathEscape(ref)
	if f.Kind == "github" {
		var out struct {
			Tree      []gitTreeEntry `json:"tree"`
			Truncated bool           `json:"truncated"`
		}
		if err := c.do(ctx, f, http.MethodGet, fmt.Sprintf("/repos/%s/git/trees/%s", repo, escaped), nil, &out); err != nil {
			return nil, err
		}
		if out.Truncated {
			return nil, fmt.Errorf("git tree %s is truncated", short(ref))
		}
		return out.Tree, nil
	}
	var entries []gitTreeEntry
	for page := 1; ; page++ {
		var out struct {
			Tree       []gitTreeEntry `json:"tree"`
			Truncated  bool           `json:"truncated"`
			TotalCount int            `json:"total_count"`
		}
		if err := c.do(ctx, f, http.MethodGet, fmt.Sprintf("/repos/%s/git/trees/%s?per_page=1000&page=%d", repo, escaped, page), nil, &out); err != nil {
			return nil, err
		}
		if out.TotalCount > maxTreePaths {
			return nil, fmt.Errorf("git tree %s exceeds %d entries", short(ref), maxTreePaths)
		}
		entries = append(entries, out.Tree...)
		if len(out.Tree) == 0 {
			if out.TotalCount > 0 && len(entries) < out.TotalCount {
				return nil, fmt.Errorf("git tree %s returned empty page (%d of %d entries)", short(ref), len(entries), out.TotalCount)
			}
			break
		}
		if !out.Truncated && (out.TotalCount == 0 || len(entries) >= out.TotalCount) {
			break
		}
		if out.TotalCount > 0 && len(entries) >= out.TotalCount {
			break
		}
		if len(entries) >= maxTreePaths {
			return nil, fmt.Errorf("git tree %s exceeds %d entries", short(ref), maxTreePaths)
		}
	}
	return entries, nil
}

// cleanDirPath normalizes a repo-relative directory path and rejects ".." traversal segments.
func cleanDirPath(path string) (string, bool) {
	for _, seg := range strings.Split(path, "/") {
		if seg == ".." {
			return "", false
		}
	}
	return strings.Trim(pathpkg.Clean("/"+path), "/"), true
}

// isMissingRootTreeErr reports whether an error from the root /git/trees/{ref}
// lookup means the ref or repository is absent or empty. Forgejo maps
// ErrSHANotFound on GetTree to HTTP 400 ("sha not found"), while GitHub uses
// 404 for missing refs and 409 for empty repositories.
func isMissingRootTreeErr(f *Forge, err error) bool {
	if err == nil {
		return false
	}
	if isStatus(err, http.StatusNotFound) {
		return true
	}
	if f.Kind == "github" && isStatus(err, http.StatusConflict) {
		return true
	}
	return f.Kind != "github" && isStatus(err, http.StatusBadRequest) && strings.Contains(strings.ToLower(err.Error()), "sha not found")
}

func (c *httpForgeClient) DirEntriesAt(ctx context.Context, f *Forge, repo, path, ref string) (files, dirs []string, err error) {
	if f.Kind == "gitlab" {
		return nil, nil, fmt.Errorf("listing a directory isn't done on GitLab")
	}
	cleanDir, ok := cleanDirPath(path)
	if !ok {
		return nil, nil, fmt.Errorf("invalid directory path %q", path)
	}
	entries, err := c.gitTreeEntries(ctx, f, repo, ref)
	if isStatus(err, http.StatusNotFound) && strings.Contains(ref, "/") {
		// Reverse proxies that decode %2F turn /git/trees/feat%2Fbranch into a
		// multi-segment 404; resolve the branch via /branches/* and retry by SHA.
		if sha, berr := c.BranchHead(ctx, f, repo, ref); berr == nil {
			entries, err = c.gitTreeEntries(ctx, f, repo, sha)
		} else if !isStatus(berr, http.StatusNotFound) {
			return nil, nil, berr
		}
	}
	if isMissingRootTreeErr(f, err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if cleanDir != "" {
		for _, seg := range strings.Split(cleanDir, "/") {
			var nextSHA string
			for _, e := range entries {
				if e.Path == seg {
					if e.Type == "tree" {
						nextSHA = e.SHA
					}
					break
				}
			}
			if nextSHA == "" {
				return nil, nil, nil
			}
			entries, err = c.gitTreeEntries(ctx, f, repo, nextSHA)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	prefix := ""
	if cleanDir != "" {
		prefix = cleanDir + "/"
	}
	for _, e := range entries {
		switch e.Type {
		case "blob":
			if e.Mode == "120000" {
				continue
			}
			files = append(files, prefix+e.Path)
		case "tree":
			dirs = append(dirs, prefix+e.Path)
		}
	}
	return files, dirs, nil
}

// workflowDirs: where Forgejo looks for workflows, the first that exists.
var workflowDirs = []string{".forgejo/workflows", ".gitea/workflows", ".github/workflows"}

// ciRunsOnEdit: a workflow of the repo at ref runs on a pull request's
// `edited` event.
func (s *Service) ciRunsOnEdit(ctx context.Context, f *Forge, repo, ref string) (bool, error) {
	return s.anyWorkflow(ctx, f, repo, ref, workflowRunsOnEdit)
}

// anyWorkflow: a workflow of the repo at ref (in the first workflow
// directory that exists) is one pred says yes to.
func (s *Service) anyWorkflow(ctx context.Context, f *Forge, repo, ref string, pred func(body string) bool) (bool, error) {
	cl, ok := s.Forges.(ForgeDirLister)
	if !ok {
		return false, fmt.Errorf("this forge client can't read workflows")
	}
	for _, dir := range workflowDirs {
		files, err := cl.DirAt(ctx, f, repo, dir, ref)
		if err != nil {
			return false, err
		}
		if files == nil {
			continue
		}
		for _, p := range files {
			if !strings.HasSuffix(p, ".yml") && !strings.HasSuffix(p, ".yaml") {
				continue
			}
			body, err := cl.FileAt(ctx, f, repo, p, ref)
			if err != nil {
				return false, err
			}
			if pred(body) {
				return true, nil
			}
		}
		return false, nil
	}
	return false, nil
}

// workflowRunsOnEdit: the workflow's pull_request (or pull_request_target)
// trigger lists `edited` among its types.
func workflowRunsOnEdit(body string) bool {
	var wf struct {
		On yaml.Node `yaml:"on"`
	}
	if yaml.Unmarshal([]byte(body), &wf) != nil || wf.On.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(wf.On.Content); i += 2 {
		if k := wf.On.Content[i].Value; k != "pull_request" && k != "pull_request_target" {
			continue
		}
		ev := wf.On.Content[i+1]
		if ev.Kind != yaml.MappingNode {
			continue
		}
		for j := 0; j+1 < len(ev.Content); j += 2 {
			if ev.Content[j].Value != "types" {
				continue
			}
			types := ev.Content[j+1]
			if types.Value == "edited" {
				return true
			}
			for _, t := range types.Content {
				if t.Value == "edited" {
					return true
				}
			}
		}
	}
	return false
}

// draftFirstRepo: an agent's pull request to repo opens as a draft Waypoint
// holds. When the workflows can't be read it doesn't: a draft whose full run
// never starts stalls, a ready one only runs everything on each push.
func (s *Service) draftFirstRepo(ctx context.Context, f *Forge, repo, base string) bool {
	if !draftFirstForge(f.Kind) {
		return false
	}
	ok, err := s.ciRunsOnEdit(ctx, f, repo, base)
	if err != nil {
		s.log.WarnContext(ctx, "read the workflows for draft-first", "repo", repo, "err", err)
	}
	return ok
}
