package core

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// repoTools gives a server-side PR reviewer or verifier read-only tools over
// the repository at the pull request's head commit, backed by headFiles, the
// forge's directory lister (when available) and the full in-memory PR diff
// (WP-2086).
type repoTools struct {
	hf    *headFiles
	dir   ForgeDirLister
	f     *Forge
	repo  string
	head  string
	files []fileDiff

	mu   sync.Mutex
	dirs map[string][]string
}

func newRepoTools(hf *headFiles, cl any, f *Forge, repo, head string, files []fileDiff) *repoTools {
	dl, _ := cl.(ForgeDirLister)
	return &repoTools{
		hf:    hf,
		dir:   dl,
		f:     f,
		repo:  repo,
		head:  head,
		files: files,
		dirs:  map[string][]string{},
	}
}

const (
	repoReadMaxLines    = 250
	repoReadDefaultRows = 200
	repoListMaxEntries  = 100
	repoSearchMaxFiles  = 40
	repoSearchMaxHits   = 30
	repoSearchMaxBytes  = 256 << 10
	repoDiffMaxChars    = 12_000
)

func (rt *repoTools) defs() []ToolDef {
	return []ToolDef{
		{
			Name:        "read_file",
			Description: "Read numbered lines from a file at the pull request's head commit. Use this to inspect definitions, callers, sibling files, or surrounding code outside the diff.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":       map[string]any{"type": "string", "description": "Repository-relative file path, e.g. internal/core/quota_reset.go"},
					"start_line": map[string]any{"type": "integer", "description": "Optional 1-based start line (default 1)"},
					"end_line":   map[string]any{"type": "integer", "description": "Optional 1-based inclusive end line (at most 250 lines per call)"},
				},
				"required":             []string{"path"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "list_dir",
			Description: "List files in a repository directory at the pull request's head commit.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "Repository-relative directory path (empty or '.' for root), e.g. cmd/wp"},
				},
				"required":             []string{"path"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "find_in_dir",
			Description: "Search files in a single repository directory (such as a Go package or module folder) at the PR head for a symbol name or text snippet. Returns path:line matches.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"dir":   map[string]any{"type": "string", "description": "Repository-relative directory to search, e.g. internal/core or cmd/wp"},
					"query": map[string]any{"type": "string", "description": "Exact text or symbol name to search for, e.g. 'func quotaEven' or 'traceCommands'"},
				},
				"required":             []string{"dir", "query"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "get_pr_diff",
			Description: "List all files changed by this pull request (when path is empty) or read the annotated diff of another changed file in this pull request.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "Changed file path to read its diff, or empty to list all changed files"},
				},
				"required":             []string{"path"},
				"additionalProperties": false,
			},
		},
	}
}

func (rt *repoTools) exec(ctx context.Context, name string, raw json.RawMessage) string {
	switch name {
	case "read_file":
		var in struct {
			Path      string `json:"path"`
			StartLine int    `json:"start_line"`
			EndLine   int    `json:"end_line"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return "Invalid arguments: " + err.Error()
		}
		return rt.readFile(in.Path, in.StartLine, in.EndLine)
	case "list_dir":
		var in struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return "Invalid arguments: " + err.Error()
		}
		return rt.listDirText(ctx, in.Path)
	case "find_in_dir":
		var in struct {
			Dir   string `json:"dir"`
			Query string `json:"query"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return "Invalid arguments: " + err.Error()
		}
		return rt.findInDir(ctx, in.Dir, in.Query)
	case "get_pr_diff":
		var in struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return "Invalid arguments: " + err.Error()
		}
		return rt.getPRDiff(in.Path)
	default:
		return "Unknown tool: " + name
	}
}

func cleanToolPath(p string) (string, bool) {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "./")
	if p == "" || p == "." {
		return "", true
	}
	if strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return "", false
	}
	cleaned := path.Clean(p)
	if cleaned == "." {
		return "", true
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	return cleaned, true
}

func (rt *repoTools) readFile(filePath string, startLine, endLine int) string {
	p, ok := cleanToolPath(filePath)
	if !ok || p == "" {
		return "Invalid file path."
	}
	if rt.hf == nil {
		return "File reads are unavailable."
	}
	text := rt.hf.get(p)
	if text == "" {
		return fmt.Sprintf("File %q not found or empty at head %s.", p, short(rt.head))
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	total := len(lines)
	if startLine <= 0 {
		startLine = 1
	}
	if startLine > total {
		return fmt.Sprintf("File %q has only %d lines (requested start_line %d).", p, total, startLine)
	}
	if endLine <= 0 || endLine < startLine {
		endLine = min(total, startLine+repoReadDefaultRows-1)
	}
	if endLine-startLine+1 > repoReadMaxLines {
		endLine = startLine + repoReadMaxLines - 1
	}
	if endLine > total {
		endLine = total
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (lines %d-%d of %d at %s):\n", p, startLine, endLine, total, short(rt.head))
	for n := startLine - 1; n < endLine; n++ {
		b.WriteString(strconv.Itoa(n+1) + "| " + lines[n] + "\n")
	}
	return b.String()
}

func (rt *repoTools) dirEntries(ctx context.Context, dirPath string) ([]string, error) {
	p, ok := cleanToolPath(dirPath)
	if !ok {
		return nil, fmt.Errorf("invalid directory path")
	}
	rt.mu.Lock()
	if cached, hit := rt.dirs[p]; hit {
		rt.mu.Unlock()
		return cached, nil
	}
	rt.mu.Unlock()

	var entries []string
	if rt.dir != nil && rt.f != nil {
		list, err := rt.dir.DirAt(ctx, rt.f, rt.repo, p, rt.head)
		if err != nil {
			return nil, err
		}
		entries = list
	}
	// Also include any PR-changed files in this directory so newly added files
	// or forge mocks without DirAt remain discoverable.
	seen := map[string]bool{}
	for _, e := range entries {
		seen[e] = true
	}
	for _, fd := range rt.files {
		d := path.Dir(fd.path)
		if d == "." {
			d = ""
		}
		if d == p && !seen[fd.path] {
			seen[fd.path] = true
			entries = append(entries, fd.path)
		}
	}
	slices.Sort(entries)
	rt.mu.Lock()
	rt.dirs[p] = entries
	rt.mu.Unlock()
	return entries, nil
}

func (rt *repoTools) listDirText(ctx context.Context, dirPath string) string {
	entries, err := rt.dirEntries(ctx, dirPath)
	if err != nil {
		return "Could not list directory: " + err.Error()
	}
	if len(entries) == 0 {
		return fmt.Sprintf("No files found in %q at %s.", dirPath, short(rt.head))
	}
	var b strings.Builder
	limit := min(len(entries), repoListMaxEntries)
	for _, e := range entries[:limit] {
		b.WriteString(e + "\n")
	}
	if len(entries) > limit {
		fmt.Fprintf(&b, "… (%d more files)\n", len(entries)-limit)
	}
	return b.String()
}

func (rt *repoTools) findInDir(ctx context.Context, dirPath, query string) string {
	query = strings.TrimSpace(query)
	if query == "" {
		return "Query must not be empty."
	}
	entries, err := rt.dirEntries(ctx, dirPath)
	if err != nil {
		return "Could not list directory: " + err.Error()
	}
	if len(entries) == 0 {
		return fmt.Sprintf("No files found in %q.", dirPath)
	}
	changed := map[string]bool{}
	for _, fd := range rt.files {
		changed[fd.path] = true
	}
	// Order: changed non-test files, other non-test files, then test files.
	ordered := slices.Clone(entries)
	rank := func(p string) int {
		isTest := strings.HasSuffix(p, "_test.go") || strings.Contains(p, ".test.") || strings.Contains(p, ".spec.")
		switch {
		case changed[p] && !isTest:
			return 0
		case !isTest:
			return 1
		case changed[p]:
			return 2
		default:
			return 3
		}
	}
	slices.SortStableFunc(ordered, func(a, b string) int {
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	if len(ordered) > repoSearchMaxFiles {
		ordered = ordered[:repoSearchMaxFiles]
	}

	type hit struct {
		path string
		line int
		text string
	}
	var exact, ciHits []hit
	qLower := strings.ToLower(query)
	for _, p := range ordered {
		if ctx.Err() != nil {
			break
		}
		if rt.hf == nil {
			break
		}
		body := rt.hf.get(p)
		if body == "" || len(body) > repoSearchMaxBytes {
			continue
		}
		lines := strings.Split(body, "\n")
		for idx, l := range lines {
			if strings.Contains(l, query) {
				exact = append(exact, hit{path: p, line: idx + 1, text: strings.TrimSpace(l)})
				if len(exact) >= repoSearchMaxHits {
					break
				}
			} else if len(exact) == 0 && len(ciHits) < repoSearchMaxHits && strings.Contains(strings.ToLower(l), qLower) {
				ciHits = append(ciHits, hit{path: p, line: idx + 1, text: strings.TrimSpace(l)})
			}
		}
		if len(exact) >= repoSearchMaxHits {
			break
		}
	}
	hits := exact
	if len(hits) == 0 {
		hits = ciHits
	}
	if len(hits) == 0 {
		return fmt.Sprintf("No matches for %q in %d files of %q.", query, len(ordered), dirPath)
	}
	var b strings.Builder
	for _, h := range hits {
		fmt.Fprintf(&b, "%s:%d| %s\n", h.path, h.line, excerpt(h.text, 200))
	}
	if len(hits) >= repoSearchMaxHits {
		b.WriteString("… (match limit reached)\n")
	}
	return b.String()
}

func (rt *repoTools) getPRDiff(filePath string) string {
	p, ok := cleanToolPath(filePath)
	if !ok {
		return "Invalid file path."
	}
	if p == "" {
		var b strings.Builder
		fmt.Fprintf(&b, "Files changed in this PR (%d):\n", len(rt.files))
		for _, fd := range rt.files {
			b.WriteString(fd.path + "\n")
		}
		return b.String()
	}
	fd, found := resolvePath(p, rt.files)
	if !found {
		return fmt.Sprintf("File %q is not changed in this pull request.", p)
	}
	ann := annotate(fd.text)
	if len(ann) > repoDiffMaxChars {
		ann = ann[:repoDiffMaxChars] + "\n… (truncated)\n"
	}
	return ann
}
