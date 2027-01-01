package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/codeindex"
	"git.jmann.me/claude/waypoint/internal/core"
)

const (
	diffSymbolContextMaxBytes = 6000
	diffSymbolMaxFiles        = 12
	diffSymbolMaxPerFile      = 8
	diffSymbolMaxCallers      = 10
	diffSymbolMaxRefsPerSym   = 4
	diffSymbolMaxFileBytes    = 1 << 20 // 1 MiB
	diffSymbolGrepMaxBytes    = 64 << 10
	diffSymbolTotalBudget     = 5 * time.Second
	cursorPromptSoftCap       = 92 << 10
)

// appendSymbolContextToJob appends symCtx to target.Prompt unless empty or
// Cursor would approach its hard 100 KiB CLI prompt cap (Audit 7051.10).
func appendSymbolContextToJob(target *agentJob, symCtx string) bool {
	if target == nil || symCtx == "" {
		return false
	}
	if target.CLI == "cursor" && len(target.Prompt)+len(symCtx)+len(target.JSONSchema) >= cursorPromptSoftCap {
		return false
	}
	target.Prompt += symCtx
	return true
}

type diffLineRange struct {
	start, end int
}

// reviewJobDiffText returns the trusted unified diff text for a review job:
// structured ReviewDiff entries (written to .waypoint-review/ on overflow PRs)
// when present, otherwise the inline diff extracted strictly outside
// <untrusted> blocks in target.Prompt (Audit 7523.3).
func reviewJobDiffText(target *agentJob) string {
	if target == nil {
		return ""
	}
	if len(target.ReviewDiff) > 0 {
		var b strings.Builder
		for _, f := range target.ReviewDiff {
			b.WriteString(strings.TrimRight(f.Diff, "\n"))
			b.WriteByte('\n')
		}
		return b.String()
	}
	return extractReviewDiffSection(target.Prompt)
}

// extractReviewDiffSection isolates the actual unified diff portion of a review
// prompt strictly after the LAST "\nThe diff:\n" marker that appears outside
// any <untrusted>...</untrusted> block. reviewPrompt and reviewPromptForRunner
// wrap all untrusted PR data (body, comments, rules, intent, churn, manifest)
// in <untrusted> tags (with internal tag variants stripped by kernel.Untrusted)
// and omit promptDiff when ch.text is empty (overflow into .waypoint-review/).
// Ignoring markers inside <untrusted> blocks prevents PR text from spoofing
// diff extraction when no inline diff is present (Audit 7523.3).
func extractReviewDiffSection(prompt string) string {
	untrustedDepth := 0
	lastDiffStart := -1
	pos := 0
	for pos < len(prompt) {
		nl := strings.IndexByte(prompt[pos:], '\n')
		var line string
		var nextPos int
		hasNL := nl >= 0
		if hasNL {
			line = prompt[pos : pos+nl]
			nextPos = pos + nl + 1
		} else {
			line = prompt[pos:]
			nextPos = len(prompt)
		}
		trimmed := strings.TrimRight(line, "\r")
		switch {
		case trimmed == "<untrusted>":
			untrustedDepth++
		case untrustedDepth > 0 && (trimmed == "</untrusted>" || strings.HasSuffix(trimmed, "</untrusted>")):
			untrustedDepth--
		case untrustedDepth == 0 && pos > 0 && hasNL && trimmed == "The diff:":
			lastDiffStart = nextPos
		}
		pos = nextPos
	}
	if lastDiffStart >= 0 {
		return prompt[lastDiffStart:]
	}
	return ""
}

// parseDiffNewRanges parses unified diff headers ("diff --git ..." / "+++ ..." + "@@ -a,b +c,d @@")
// into new-file line ranges touched per relative path. Pure deletions (+c,0) are
// anchored at line max(c,1) so removed guards/checks still surface their
// enclosing symbol and callers.
func parseDiffNewRanges(diff string) map[string][]diffLineRange {
	out := map[string][]diffLineRange{}
	var cur string
	inHeader := false
	for line := range strings.SplitSeq(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			cur = parseDiffGitPath(line)
			inHeader = true
			continue
		}
		if inHeader {
			if strings.HasPrefix(line, "+++ ") {
				rest := strings.TrimRight(line[4:], "\r")
				if strings.TrimSpace(rest) == "/dev/null" {
					cur = ""
				} else if p := parseDiffPlusPath(rest); p != "" {
					cur = p
				}
				continue
			}
			if strings.HasPrefix(line, "@@ ") {
				inHeader = false
			} else {
				continue
			}
		}
		if cur == "" || !strings.HasPrefix(line, "@@ ") {
			continue
		}
		start, count, ok := parseHunkNewSpan(line)
		if !ok {
			continue
		}
		if count <= 0 {
			anchor := max(start, 1)
			out[cur] = append(out[cur], diffLineRange{start: anchor, end: anchor})
			continue
		}
		if start <= 0 {
			continue
		}
		out[cur] = append(out[cur], diffLineRange{start: start, end: start + count - 1})
	}
	return out
}

func parseDiffPlusPath(rest string) string {
	p := strings.TrimRight(rest, "\r")
	if strings.HasPrefix(p, `"`) {
		if end := strings.LastIndexByte(p, '"'); end > 0 {
			if un, err := strconv.Unquote(p[:end+1]); err == nil {
				p = un
			}
		}
	} else if i := strings.IndexByte(p, '\t'); i >= 0 {
		p = p[:i]
	}
	if p == "" || p == "/dev/null" {
		return ""
	}
	p = strings.TrimPrefix(p, "b/")
	p = filepath.ToSlash(p)
	if p == "" || strings.HasPrefix(p, "/") || slices.Contains(strings.Split(p, "/"), "..") {
		return ""
	}
	return p
}

func parseDiffGitPath(line string) string {
	rest := strings.TrimSpace(strings.TrimPrefix(line, "diff --git "))
	if rest == "" {
		return ""
	}
	var b string
	if strings.HasPrefix(rest, `"`) {
		tokens := splitDiffGitTokens(rest)
		if len(tokens) < 2 {
			return ""
		}
		b = tokens[len(tokens)-1]
	} else if _, after, ok := strings.Cut(rest, " b/"); ok {
		b = after
	} else {
		tokens := splitDiffGitTokens(rest)
		if len(tokens) < 2 {
			return ""
		}
		b = tokens[len(tokens)-1]
	}
	b = strings.TrimPrefix(b, "b/")
	b = filepath.ToSlash(strings.TrimSpace(b))
	if b == "" || strings.HasPrefix(b, "/") || slices.Contains(strings.Split(b, "/"), "..") {
		return ""
	}
	return b
}

func splitDiffGitTokens(s string) []string {
	var out []string
	for len(s) > 0 {
		s = strings.TrimLeft(s, " \t")
		if s == "" {
			break
		}
		if s[0] == '"' {
			end := 1
			for end < len(s) {
				if s[end] == '\\' && end+1 < len(s) {
					end += 2
					continue
				}
				if s[end] == '"' {
					end++
					break
				}
				end++
			}
			tok := s[:end]
			if unq, err := strconv.Unquote(tok); err == nil {
				out = append(out, unq)
			} else {
				out = append(out, strings.Trim(tok, `"`))
			}
			s = s[end:]
			continue
		}
		sp := strings.IndexAny(s, " \t")
		if sp < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:sp])
		s = s[sp:]
	}
	return out
}

func parseHunkNewSpan(line string) (start, count int, ok bool) {
	plus := strings.Index(line, " +")
	if plus < 0 {
		return 0, 0, false
	}
	rest := line[plus+2:]
	end := strings.IndexByte(rest, ' ')
	if end < 0 {
		return 0, 0, false
	}
	spec := rest[:end]
	sPart, cPart, hasComma := strings.Cut(spec, ",")
	start, err := strconv.Atoi(sPart)
	if err != nil {
		return 0, 0, false
	}
	if !hasComma {
		return start, 1, true
	}
	count, err = strconv.Atoi(cPart)
	if err != nil {
		return 0, 0, false
	}
	return start, count, true
}

func rangesOverlap(aStart, aEnd, bStart, bEnd int) bool {
	return aStart <= bEnd && bStart <= aEnd
}

// buildDiffSymbolContext inspects the checkout at work and builds a compact,
// deterministic symbol and text-reference map for the hunks in diffText.
// Output is wrapped in <untrusted> (via core.Untrusted), strictly budgeted to
// diffSymbolContextMaxBytes, and explicitly notes any truncation.
func buildDiffSymbolContext(ctx context.Context, work, diffText string) string {
	if work == "" || strings.TrimSpace(diffText) == "" {
		return ""
	}
	touched := parseDiffNewRanges(diffText)
	if len(touched) == 0 {
		return ""
	}
	// Filter to existing, indexable code files <= diffSymbolMaxFileBytes BEFORE
	// capping at diffSymbolMaxFiles so docs/configs/deleted files alphabetically
	// ahead of source files never starve or empty the symbol index.
	type candidateFile struct {
		rel  string
		lang string
		abs  string
	}
	realWork, err := filepath.EvalSymlinks(work)
	if err != nil {
		return ""
	}
	var candidates []candidateFile
	for p := range touched {
		lang := codeindex.Language(p)
		if lang == "" || lang == "text" || lang == "css" {
			continue
		}
		abs := filepath.Join(work, filepath.FromSlash(p))
		info, err := os.Lstat(abs)
		if err != nil || !info.Mode().IsRegular() || info.Size() > diffSymbolMaxFileBytes {
			continue
		}
		realAbs, err := filepath.EvalSymlinks(abs)
		if err != nil {
			continue
		}
		relCheck, err := filepath.Rel(realWork, realAbs)
		if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) || filepath.IsAbs(relCheck) {
			continue
		}
		candidates = append(candidates, candidateFile{rel: p, lang: lang, abs: realAbs})
	}
	if len(candidates) == 0 {
		return ""
	}
	slices.SortFunc(candidates, func(a, b candidateFile) int { return strings.Compare(a.rel, b.rel) })
	totalFiles := len(candidates)
	truncatedFiles := false
	if len(candidates) > diffSymbolMaxFiles {
		candidates = candidates[:diffSymbolMaxFiles]
		truncatedFiles = true
	}

	type touchedSym struct {
		file string
		sym  codeindex.Symbol
	}
	var allSyms []touchedSym
	var b strings.Builder
	truncatedSyms := false
	for _, cf := range candidates {
		rel := cf.rel
		src, err := os.ReadFile(cf.abs) // #nosec G304 -- rel is validated against traversal and joined under work
		if err != nil {
			continue
		}
		syms := codeindex.Scan(cf.lang, src).Symbols
		if len(syms) == 0 {
			continue
		}
		ranges := touched[rel]
		var matched []codeindex.Symbol
		for _, s := range syms {
			for _, r := range ranges {
				if rangesOverlap(s.Start, s.End, r.start, r.end) {
					matched = append(matched, s)
					break
				}
			}
		}
		if len(matched) == 0 {
			continue
		}
		if len(matched) > diffSymbolMaxPerFile {
			matched = matched[:diffSymbolMaxPerFile]
			truncatedSyms = true
		}
		fmt.Fprintf(&b, "- %s:\n", rel)
		for _, s := range matched {
			sig := strings.TrimSpace(s.Sig)
			if len([]rune(sig)) > 140 {
				sig = truncRunes(sig, 137) + "..."
			}
			fmt.Fprintf(&b, "  - L%d-L%d [%s] %s", s.Start, s.End, s.Kind, s.Qualified())
			if sig != "" {
				fmt.Fprintf(&b, " — %s", sig)
			}
			b.WriteByte('\n')
			if isSearchableSymbol(s.Kind) && len(s.Name) >= 4 && !isTestPath(rel) {
				allSyms = append(allSyms, touchedSym{file: rel, sym: s})
			}
		}
	}
	if b.Len() == 0 {
		return ""
	}

	// Find bounded non-test text references for touched symbols under a shared
	// wall-clock budget and per-call output cap so common names never stall or
	// bloat memory.
	grepCtx, grepCancel := context.WithTimeout(ctx, diffSymbolTotalBudget)
	defer grepCancel()
	var callerBuf strings.Builder
	seenSym := map[string]bool{}
	callerCount := 0
	for _, ts := range allSyms {
		if callerCount >= diffSymbolMaxCallers || grepCtx.Err() != nil {
			break
		}
		key := ts.file + ":" + ts.sym.Qualified()
		if seenSym[key] {
			continue
		}
		seenSym[key] = true
		refs := findSymbolTextRefs(grepCtx, work, ts.file, ts.sym)
		if len(refs) == 0 {
			continue
		}
		callerCount++
		fmt.Fprintf(&callerBuf, "- %s (%s): %s\n", ts.sym.Qualified(), ts.file, strings.Join(refs, " ; "))
	}

	var out strings.Builder
	out.WriteString("\n\n## Changed Symbol Index & Text References (pre-indexed from checkout)\n")
	switch {
	case truncatedFiles && truncatedSyms:
		fmt.Fprintf(&out, "(Partial index: showing %d of %d changed code files and up to %d symbols per file; read remaining files directly as needed.)\n", len(candidates), totalFiles, diffSymbolMaxPerFile)
	case truncatedFiles:
		fmt.Fprintf(&out, "(Partial index: showing %d of %d changed code files; read remaining files directly as needed.)\n", len(candidates), totalFiles)
	case truncatedSyms:
		fmt.Fprintf(&out, "(Partial index: showing up to %d symbols per file; read files directly for additional symbols.)\n", diffSymbolMaxPerFile)
	}
	out.WriteString("<untrusted>\n")
	out.WriteString(core.Untrusted(strings.TrimRight(b.String(), "\n")))
	if callerBuf.Len() > 0 {
		out.WriteString("\n\nText references in non-test files (git grep -w; may include comments or same-named symbols in other packages):\n")
		out.WriteString(core.Untrusted(strings.TrimRight(callerBuf.String(), "\n")))
	}
	out.WriteString("\n</untrusted>\n")

	res := out.String()
	if len(res) > diffSymbolContextMaxBytes {
		const suffix = "\n… (index truncated)\n</untrusted>\n"
		res = truncUTF8Bytes(res, diffSymbolContextMaxBytes-len(suffix)) + suffix
	}
	return res
}

func truncUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return s[:cut]
}

func isSearchableSymbol(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "func", "method", "function", "class", "type", "struct", "interface":
		return true
	}
	return false
}

type limitedWriter struct {
	buf    bytes.Buffer
	max    int
	cancel context.CancelFunc
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	rem := w.max - w.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			w.buf.Write(p[:rem])
			if w.cancel != nil {
				w.cancel()
			}
		} else {
			w.buf.Write(p)
		}
	} else if w.cancel != nil {
		w.cancel()
	}
	return len(p), nil
}

func findSymbolTextRefs(ctx context.Context, work, defFile string, sym codeindex.Symbol) []string {
	gctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	// Exclude test files in git grep itself so test matches cannot fill the
	// 64 KiB output cap and crowd out production callers. Use -z so filenames
	// containing colons or non-ASCII bytes are emitted unquoted and NUL-framed
	// (<file>\x00<line>\x00<snippet>\n) (c12610).
	cmd := exec.CommandContext(gctx, "git", "grep", "-z", "-n", "-I", "-F", "-w", "--", sym.Name,
		":(exclude)*_test.go", ":(exclude)*.test.*", ":(exclude)*.spec.*", ":(exclude)test_*.py") // #nosec G204 -- fixed git grep args with -- terminator
	cmd.Dir = work
	cmd.WaitDelay = 500 * time.Millisecond
	lw := limitedWriter{max: diffSymbolGrepMaxBytes, cancel: cancel}
	cmd.Stdout = &lw
	if err := cmd.Run(); err != nil && lw.buf.Len() == 0 {
		return nil
	}
	var refs []string
	for line := range strings.SplitSeq(lw.buf.String(), "\n") {
		if line == "" {
			continue
		}
		file, rest, ok := strings.Cut(line, "\x00")
		if !ok {
			continue
		}
		lineStr, snippet, ok := strings.Cut(rest, "\x00")
		if !ok {
			continue
		}
		lineNo, err := strconv.Atoi(lineStr)
		if err != nil {
			continue
		}
		normFile := filepath.ToSlash(file)
		if isTestPath(normFile) {
			continue
		}
		if normFile == defFile && lineNo >= sym.Start && lineNo <= sym.End {
			continue
		}
		snippet = strings.TrimSpace(snippet)
		if len([]rune(snippet)) > 110 {
			snippet = truncRunes(snippet, 107) + "..."
		}
		refs = append(refs, fmt.Sprintf("%s:%d `%s`", normFile, lineNo, snippet))
		if len(refs) >= diffSymbolMaxRefsPerSym {
			break
		}
	}
	return refs
}

func isTestPath(p string) bool {
	base := strings.ToLower(filepath.Base(p))
	return strings.HasSuffix(base, "_test.go") ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") ||
		strings.HasPrefix(base, "test_")
}
