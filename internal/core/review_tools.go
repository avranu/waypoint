package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// repoTools gives a server-side PR reviewer or verifier read-only tools over
// the repository at the pull request's head commit, backed by headFiles, the
// forge's directory lister (when available), and the full in-memory PR diff
// (WP-2086). Paths matching private (mirror-private globs) are never read or
// listed so private content cannot leak into public review comments.
type repoTools struct {
	hf      *headFiles
	dir     ForgeDirLister
	tree    ForgeTreeLister
	f       *Forge
	repo    string
	head    string
	files   []fileDiff
	private globSet

	mu   sync.Mutex
	dirs map[string]dirCacheEntry
}

type dirCacheEntry struct {
	files []string
	dirs  []string
	// note says the listing is partial and why; "" when it is the whole
	// directory. Both list_dir and find_in_dir print it, so a reviewer
	// doesn't take a missing name for an absent one (c7896).
	note string
}

func newRepoTools(hf *headFiles, cl any, f *Forge, repo, head string, files []fileDiff, private globSet) *repoTools {
	dl, _ := cl.(ForgeDirLister)
	tl, _ := cl.(ForgeTreeLister)
	return &repoTools{
		hf:      hf,
		dir:     dl,
		tree:    tl,
		f:       f,
		repo:    repo,
		head:    head,
		files:   files,
		private: private,
		dirs:    map[string]dirCacheEntry{},
	}
}

const (
	repoReadMaxLines    = 250
	repoReadDefaultRows = 200
	repoListMaxEntries  = 100
	repoSearchMaxFiles  = 60
	repoSearchMaxHits   = 30
	repoSearchMaxBytes  = 256 << 10
	repoDiffMaxChars    = 12_000
)

func (rt *repoTools) isPrivate(p string) bool {
	return len(rt.private) > 0 && rt.private.match(p)
}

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
			Description: "List files and subdirectories in a repository directory at the pull request's head commit.",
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
			Description: "Search files in a single repository directory (such as a Go package or module folder) at the PR head for a symbol name or text snippet. Returns path:line matches. In large directories, pass file_contains to narrow which filenames are searched.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"dir":           map[string]any{"type": "string", "description": "Repository-relative directory to search, e.g. internal/core or cmd/wp"},
					"query":         map[string]any{"type": "string", "description": "Exact text or symbol name to search for, e.g. 'func quotaEven' or 'traceCommands'"},
					"file_contains": map[string]any{"type": "string", "description": "Optional case-insensitive filename substring filter (e.g. 'quota' or 'usage') to focus searches in large directories"},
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
			Dir          string `json:"dir"`
			Query        string `json:"query"`
			FileContains string `json:"file_contains"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return "Invalid arguments: " + err.Error()
		}
		return rt.findInDir(ctx, in.Dir, in.Query, in.FileContains)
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
	p = strings.TrimSuffix(p, "/")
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
	if rt.isPrivate(p) {
		return fmt.Sprintf("File %q is mirror-private and cannot be read by review tools.", p)
	}
	if rt.hf == nil {
		return "File reads are unavailable."
	}
	text, err := rt.hf.getWithErr(p)
	if err != nil {
		switch {
		case errors.Is(err, errDiffTooLarge):
			return fmt.Sprintf("File %q exists at head %s but exceeds the read size limit; do not assume it is missing.", p, short(rt.head))
		case errors.Is(err, ErrNotFound) || isStatus(err, http.StatusNotFound):
			return fmt.Sprintf("File %q not found at head %s.", p, short(rt.head))
		default:
			return fmt.Sprintf("Could not read %q at head %s (%v); do not assume the file is missing.", p, short(rt.head), err)
		}
	}
	if text == "" {
		return fmt.Sprintf("File %q is empty at head %s.", p, short(rt.head))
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

func (rt *repoTools) dirEntries(ctx context.Context, dirPath string) (dirCacheEntry, error) {
	p, ok := cleanToolPath(dirPath)
	if !ok {
		return dirCacheEntry{}, fmt.Errorf("invalid directory path")
	}
	if p != "" && rt.isPrivate(p) {
		return dirCacheEntry{}, fmt.Errorf("directory is mirror-private")
	}
	rt.mu.Lock()
	if cached, hit := rt.dirs[p]; hit {
		rt.mu.Unlock()
		return cached, nil
	}
	rt.mu.Unlock()

	var files, dirs []string
	var listErr error
	switch {
	case rt.tree != nil && rt.f != nil:
		files, dirs, listErr = rt.tree.DirEntriesAt(ctx, rt.f, rt.repo, p, rt.head)
	case rt.dir != nil && rt.f != nil:
		files, listErr = rt.dir.DirAt(ctx, rt.f, rt.repo, p, rt.head)
	}

	// Include PR-changed files (and their immediate subdirectories under p)
	// so newly added files and forges without directory listing (e.g. GitLab)
	// remain discoverable.
	seenFiles := map[string]bool{}
	seenDirs := map[string]bool{}
	var filteredFiles, filteredDirs []string
	for _, f := range files {
		if rt.isPrivate(f) || seenFiles[f] {
			continue
		}
		seenFiles[f] = true
		filteredFiles = append(filteredFiles, f)
	}
	for _, d := range dirs {
		if rt.isPrivate(d) || rt.isPrivate(d+"/") || seenDirs[d] {
			continue
		}
		seenDirs[d] = true
		filteredDirs = append(filteredDirs, d)
	}
	prefix := ""
	if p != "" {
		prefix = p + "/"
	}
	for _, fd := range rt.files {
		if rt.isPrivate(fd.path) {
			continue
		}
		if prefix != "" && !strings.HasPrefix(fd.path, prefix) {
			continue
		}
		rest := strings.TrimPrefix(fd.path, prefix)
		if rest == "" {
			continue
		}
		if sub, _, hasSub := strings.Cut(rest, "/"); hasSub {
			subDir := prefix + sub
			if !seenDirs[subDir] && !rt.isPrivate(subDir) {
				seenDirs[subDir] = true
				filteredDirs = append(filteredDirs, subDir)
			}
			continue
		}
		if !seenFiles[fd.path] {
			seenFiles[fd.path] = true
			filteredFiles = append(filteredFiles, fd.path)
		}
	}
	if listErr != nil && len(filteredFiles) == 0 && len(filteredDirs) == 0 {
		return dirCacheEntry{}, listErr
	}
	slices.Sort(filteredFiles)
	slices.Sort(filteredDirs)
	out := dirCacheEntry{files: filteredFiles, dirs: filteredDirs}
	switch {
	case listErr != nil:
		out.note = fmt.Sprintf("full directory listing unavailable (%v); showing PR-changed entries only, so a name missing here may still exist — check with read_file", listErr)
	case rt.f == nil || (rt.tree == nil && rt.dir == nil):
		out.note = "this forge can't list directories; showing PR-changed entries only, so a name missing here may still exist — check with read_file"
	case rt.tree == nil:
		out.note = "this forge lists files only; subdirectories shown are those the PR changes, so others may exist"
	}
	if listErr == nil {
		rt.mu.Lock()
		rt.dirs[p] = out
		rt.mu.Unlock()
	}
	return out, nil
}

func (rt *repoTools) listDirText(ctx context.Context, dirPath string) string {
	ent, err := rt.dirEntries(ctx, dirPath)
	if err != nil {
		return "Could not list directory: " + err.Error()
	}
	if len(ent.files) == 0 && len(ent.dirs) == 0 {
		return fmt.Sprintf("No files or subdirectories found in %q at %s.", dirPath, short(rt.head))
	}
	all := make([]string, 0, len(ent.dirs)+len(ent.files))
	for _, d := range ent.dirs {
		all = append(all, d+"/")
	}
	all = append(all, ent.files...)
	var b strings.Builder
	limit := min(len(all), repoListMaxEntries)
	for _, e := range all[:limit] {
		b.WriteString(e + "\n")
	}
	if len(all) > limit {
		fmt.Fprintf(&b, "… (%d more entries not shown)\n", len(all)-limit)
	}
	if ent.note != "" {
		fmt.Fprintf(&b, "(%s)\n", ent.note)
	}
	return b.String()
}

// queryNameTokens extracts lowercase identifier fragments from a search query
// (splitting on punctuation and camelCase boundaries) so find_in_dir can rank
// likely matching filenames ahead of unrelated ones in large directories.
func queryNameTokens(query string) []string {
	var tokens []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.ToLower(s)
		if len(s) < 3 || seen[s] {
			return
		}
		switch s {
		case "func", "type", "var", "const", "return", "struct", "interface", "package", "import", "error", "string", "bool", "ctx", "context":
			return
		}
		seen[s] = true
		tokens = append(tokens, s)
	}
	// Split camelCase and snake_case/punctuation.
	var cur strings.Builder
	for i, r := range query {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !isAlphaNum {
			add(cur.String())
			cur.Reset()
			continue
		}
		if i > 0 && r >= 'A' && r <= 'Z' && cur.Len() > 0 {
			prev := rune(query[i-1])
			if prev >= 'a' && prev <= 'z' {
				add(cur.String())
				cur.Reset()
			}
		}
		cur.WriteRune(r)
	}
	add(cur.String())
	return tokens
}

func (rt *repoTools) findInDir(ctx context.Context, dirPath, query, fileContains string) string {
	query = strings.TrimSpace(query)
	if query == "" {
		return "Query must not be empty."
	}
	ent, err := rt.dirEntries(ctx, dirPath)
	if err != nil {
		return "Could not list directory: " + err.Error()
	}
	entries := ent.files
	if fc := strings.ToLower(strings.TrimSpace(fileContains)); fc != "" {
		var filtered []string
		for _, p := range entries {
			if strings.Contains(strings.ToLower(path.Base(p)), fc) {
				filtered = append(filtered, p)
			}
		}
		entries = filtered
	}
	if len(entries) == 0 {
		if len(ent.dirs) > 0 {
			return fmt.Sprintf("No files directly in %q (subdirectories exist: %s; search inside a subdirectory or call list_dir).", dirPath, strings.Join(ent.dirs[:min(len(ent.dirs), 8)], ", "))
		}
		return fmt.Sprintf("No matching files found in %q.", dirPath)
	}
	changed := map[string]bool{}
	for _, fd := range rt.files {
		changed[fd.path] = true
	}
	qTokens := queryNameTokens(query)
	nameMatch := func(p string) bool {
		if len(qTokens) == 0 {
			return false
		}
		base := strings.ToLower(path.Base(p))
		for _, tok := range qTokens {
			if strings.Contains(base, tok) {
				return true
			}
		}
		return false
	}
	// Order: changed non-test files (query-named first), other non-test files
	// whose filename matches query tokens, remaining non-test files, then test files.
	ordered := slices.Clone(entries)
	rank := func(p string) int {
		isTest := strings.HasSuffix(p, "_test.go") || strings.Contains(p, ".test.") || strings.Contains(p, ".spec.")
		nm := nameMatch(p)
		switch {
		case changed[p] && !isTest && nm:
			return 0
		case changed[p] && !isTest:
			return 1
		case !isTest && nm:
			return 2
		case !isTest:
			return 3
		case changed[p]:
			return 4
		case nm:
			return 5
		default:
			return 6
		}
	}
	slices.SortStableFunc(ordered, func(a, b string) int {
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	totalFiles := len(ordered)
	unsearched := 0
	if len(ordered) > repoSearchMaxFiles {
		unsearched = len(ordered) - repoSearchMaxFiles
		ordered = ordered[:repoSearchMaxFiles]
	}

	type hit struct {
		path string
		line int
		text string
	}
	var exact, ciHits []hit
	qLower := strings.ToLower(query)
	searched := 0
	unreadable := 0
	for _, p := range ordered {
		if ctx.Err() != nil {
			unsearched += len(ordered) - searched
			break
		}
		if rt.hf == nil {
			break
		}
		searched++
		body, rerr := rt.hf.getWithErr(p)
		if rerr != nil || len(body) > repoSearchMaxBytes {
			unreadable++
			continue
		}
		if body == "" {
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
			unsearched += len(ordered) - searched
			break
		}
	}
	hits := exact
	if len(hits) == 0 {
		hits = ciHits
	}
	var partialNotes []string
	if unsearched > 0 {
		partialNotes = append(partialNotes, fmt.Sprintf("searched %d of %d files (%d not searched — do not assume %q is absent; pass file_contains or call read_file)", searched, totalFiles, unsearched, query))
	}
	if unreadable > 0 {
		partialNotes = append(partialNotes, fmt.Sprintf("%d files could not be read or exceeded %d KB", unreadable, repoSearchMaxBytes>>10))
	}
	if ent.note != "" {
		partialNotes = append(partialNotes, ent.note)
	}
	if len(hits) == 0 {
		msg := fmt.Sprintf("No matches for %q in %d searched files of %q.", query, searched, dirPath)
		if len(partialNotes) > 0 {
			msg += " Partial search: " + strings.Join(partialNotes, "; ") + "."
		}
		return msg
	}
	var b strings.Builder
	for _, h := range hits {
		fmt.Fprintf(&b, "%s:%d| %s\n", h.path, h.line, excerpt(h.text, 200))
	}
	if len(hits) >= repoSearchMaxHits {
		b.WriteString("… (match limit reached)\n")
	}
	if len(partialNotes) > 0 {
		fmt.Fprintf(&b, "(Partial search: %s)\n", strings.Join(partialNotes, "; "))
	}
	return b.String()
}

func (rt *repoTools) getPRDiff(filePath string) string {
	p, ok := cleanToolPath(filePath)
	if !ok {
		return "Invalid file path."
	}
	if p == "" {
		var visible []string
		for _, fd := range rt.files {
			if !rt.isPrivate(fd.path) {
				visible = append(visible, fd.path)
			}
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Files changed in this PR (%d):\n", len(visible))
		for _, vp := range visible {
			b.WriteString(vp + "\n")
		}
		return b.String()
	}
	if rt.isPrivate(p) {
		return fmt.Sprintf("File %q is mirror-private and cannot be read by review tools.", p)
	}
	fd, found := resolvePath(p, rt.files)
	if !found || rt.isPrivate(fd.path) {
		return fmt.Sprintf("File %q is not changed in this pull request.", p)
	}
	ann := annotate(fd.text)
	if len(ann) > repoDiffMaxChars {
		ann = ann[:repoDiffMaxChars] + "\n… (truncated)\n"
	}
	return ann
}
