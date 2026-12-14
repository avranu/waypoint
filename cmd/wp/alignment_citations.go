package main

import (
	"bytes"
	"context"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	maxCitationFiles     = 20
	maxCitationFileBytes = 2 * 1024 * 1024
	citationGitTimeout   = 2 * time.Second
)

// hookCitationCheck matches core.AlignmentCitationCheck on the wire.
type hookCitationCheck struct {
	Path       string `json:"path"`
	Line       int    `json:"line"`
	Exists     bool   `json:"exists"`
	TotalLines int    `json:"total_lines"`
}

var (
	reCitationURLMask = lazyre.New(`(?i)[a-z][a-z0-9+.-]*://[^\s)\]"'>` + "`" + `]+`)
	reCitationFileURL = lazyre.New(`file://(/[^\s)\]"'>` + "`" + `#]+)#L([1-9][0-9]*)(?:-L?[0-9]+)?`)
	reCitationRelLine = lazyre.New(`(?:^|[\s(\[{"'` + "`" + `,;])((?:[A-Za-z0-9_.$/-]*[A-Za-z0-9_$-](?:/[A-Za-z0-9_.+$@-]+|\.[A-Za-z][A-Za-z0-9]{0,9}))|Makefile|Dockerfile):([1-9][0-9]*)\b`)
)

// recognizedCitationExts are file extensions allowed for bare (slash-free)
// file:line citations so host:port tokens (api.io:443, app.dev:3000,
// db.prod:5432) and symbol references (os.ReadFile:10) are not treated as files.
var recognizedCitationExts = map[string]bool{
	".go": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true,
	".mjs": true, ".cjs": true, ".py": true, ".rs": true, ".sql": true,
	".md": true, ".json": true, ".yaml": true, ".yml": true, ".toml": true,
	".sh": true, ".css": true, ".scss": true, ".html": true, ".txt": true,
	".mod": true, ".sum": true,
}

func hasRecognizedCitationFileName(p string) bool {
	base := path.Base(p)
	if base == "Makefile" || base == "Dockerfile" {
		return true
	}
	return recognizedCitationExts[strings.ToLower(path.Ext(base))]
}

func isRecognizedBareCitationFile(p string) bool {
	if strings.Contains(p, "/") {
		return true
	}
	return hasRecognizedCitationFileName(p)
}

func hasExistingTopDir(root, rel string) bool {
	top, _, ok := strings.Cut(rel, "/")
	if !ok || top == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(root, top))
	return err == nil && fi.IsDir()
}

func citationRepoRoot(absCwd string) string {
	ctx, cancel := context.WithTimeout(context.Background(), citationGitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", absCwd, "rev-parse", "--show-toplevel") // #nosec G204 -- fixed arguments; absCwd is the hook's cwd
	if out, err := cmd.Output(); err == nil {
		if top := strings.TrimSpace(string(out)); top != "" {
			if r := realPath(top); r != "" {
				return r
			}
		}
	}
	return realPath(absCwd)
}

// stripFencedCodeBlocks removes CommonMark backtick fenced code blocks
// (```...```) so stack traces and code examples inside fences do not produce
// false missing-file citations.
func stripFencedCodeBlocks(msg string) string {
	if !strings.Contains(msg, "```") {
		return msg
	}
	lines := strings.Split(msg, "\n")
	out := make([]string, 0, len(lines))
	inFence := false
	fenceLen := 0
	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		ticks := 0
		for ticks < len(trimmed) && trimmed[ticks] == '`' {
			ticks++
		}
		if !inFence {
			if ticks >= 3 && !strings.Contains(trimmed[ticks:], "`") {
				inFence = true
				fenceLen = ticks
				continue
			}
			out = append(out, line)
		} else {
			if ticks >= fenceLen && strings.TrimSpace(trimmed[ticks:]) == "" {
				inFence = false
				fenceLen = 0
			}
		}
	}
	return strings.Join(out, "\n")
}

// checkLocalCitations extracts repo-relative `file:line` and
// `file:///.../path#L<n>` citations from msg, ignoring fenced code blocks,
// URLs, timestamps, host:port tokens, and paths outside the repo root, and
// checks file existence + total line count locally (capped at 20 unique files,
// skipping files >2MB, never reading or sending file contents).
func checkLocalCitations(cwd, msg string) []hookCitationCheck {
	if cwd == "" || msg == "" {
		return nil
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return nil
	}
	root := citationRepoRoot(absCwd)
	if root == "" {
		return nil
	}

	msg = stripFencedCodeBlocks(msg)

	type rawCite struct {
		path        string
		line        int
		isAbs       bool
		fromFileURL bool
	}
	var rawCites []rawCite

	for _, m := range reCitationFileURL.FindAllStringSubmatch(msg, -1) {
		p := m[1]
		if unesc, err := url.PathUnescape(p); err == nil {
			p = unesc
		}
		ln, err := strconv.Atoi(m[2])
		if err != nil || ln <= 0 {
			continue
		}
		rawCites = append(rawCites, rawCite{path: p, line: ln, isAbs: true, fromFileURL: true})
	}

	masked := reCitationURLMask.ReplaceAllString(msg, " ")
	for _, m := range reCitationRelLine.FindAllStringSubmatch(masked, -1) {
		p := m[1]
		ln, err := strconv.Atoi(m[2])
		if err != nil || ln <= 0 {
			continue
		}
		if !isRecognizedBareCitationFile(p) {
			continue
		}
		rawCites = append(rawCites, rawCite{path: p, line: ln, isAbs: filepath.IsAbs(p)})
	}

	if len(rawCites) == 0 {
		return nil
	}

	type fileStat struct {
		exists     bool
		totalLines int
		skip       bool
	}
	fileCache := map[string]fileStat{}
	var repoFiles []string
	listed := false
	countedFiles := 0
	seenCite := map[string]bool{}
	var out []hookCitationCheck

	for _, rc := range rawCites {
		abs, rel, ok := resolveContainedCitationPath(root, rc.path, rc.isAbs)
		if !ok {
			continue
		}
		if !rc.isAbs && !fileExists(abs) {
			if a, r, ok := resolveContainedCitationPath(root, filepath.Join(realPath(absCwd), rc.path), true); ok && fileExists(a) {
				abs, rel = a, r
			} else {
				if !listed {
					repoFiles, listed = citationRepoFiles(root), true
				}
				matches := suffixMatches(repoFiles, rel)
				switch {
				case len(matches) == 1:
					abs, rel = filepath.Join(root, filepath.FromSlash(matches[0])), matches[0]
				case len(matches) > 1, repoFiles == nil && !strings.Contains(rel, "/"):
					continue
				}
			}
		}
		citeKey := rel + ":" + strconv.Itoa(rc.line)
		if seenCite[citeKey] {
			continue
		}
		st, cached := fileCache[rel]
		if !cached {
			if countedFiles >= maxCitationFiles {
				continue
			}
			st = inspectCitationFile(abs)
			if !st.skip && !st.exists && !rc.fromFileURL && strings.Contains(rel, "/") &&
				!hasRecognizedCitationFileName(rel) && !hasExistingTopDir(root, rel) {
				st.skip = true
			}
			fileCache[rel] = st
			if !st.skip {
				countedFiles++
			}
		}
		if st.skip {
			continue
		}
		seenCite[citeKey] = true
		out = append(out, hookCitationCheck{
			Path:       rel,
			Line:       rc.line,
			Exists:     st.exists,
			TotalLines: st.totalLines,
		})
	}
	return out
}

func citationRepoFiles(root string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), citationGitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard") // #nosec G204 -- fixed arguments; root is the hook's repo
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
}

func suffixMatches(files []string, rel string) []string {
	var out []string
	for _, f := range files {
		if f == rel || strings.HasSuffix(f, "/"+rel) {
			out = append(out, f)
		}
	}
	return out
}

func resolveContainedCitationPath(root, raw string, isAbs bool) (abs, rel string, ok bool) {
	if raw == "" {
		return "", "", false
	}
	var cand string
	if isAbs {
		cand = filepath.Clean(raw)
	} else {
		clean := filepath.Clean(raw)
		if !filepath.IsLocal(clean) || clean == "." {
			return "", "", false
		}
		cand = filepath.Join(root, clean)
	}
	resolved := realPath(cand)
	if !within(root, resolved) || resolved == root {
		return "", "", false
	}
	r, err := filepath.Rel(root, resolved)
	if err != nil || !filepath.IsLocal(r) || r == "." {
		return "", "", false
	}
	return resolved, filepath.ToSlash(r), true
}

func inspectCitationFile(abs string) (res struct {
	exists     bool
	totalLines int
	skip       bool
}) {
	fi, err := os.Stat(abs)
	if err != nil || !fi.Mode().IsRegular() {
		return res
	}
	if fi.Size() > maxCitationFileBytes {
		res.skip = true
		return res
	}
	res.exists = true
	if fi.Size() == 0 {
		return res
	}
	f, err := os.Open(abs) // #nosec G304 -- contained within hook cwd verified by resolveContainedCitationPath
	if err != nil {
		res.exists = false
		return res
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 32*1024)
	lines := 0
	var lastByte byte
	hasData := false
	for {
		n, err := f.Read(buf)
		if n > 0 {
			hasData = true
			chunk := buf[:n]
			lines += bytes.Count(chunk, []byte{'\n'})
			lastByte = chunk[len(chunk)-1]
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			res.skip = true
			return res
		}
	}
	if hasData && lastByte != '\n' {
		lines++
	}
	res.totalLines = lines
	return res
}
