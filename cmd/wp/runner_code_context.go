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
// prompt strictly after the first trusted "\nThe diff:\n" marker outside any
// <untrusted>...</untrusted> block. reviewPrompt and reviewPromptForRunner
// wrap all untrusted PR data (body, comments, rules, intent, churn, manifest)
// in <untrusted> tags (with internal tag variants stripped by kernel.Untrusted)
// and place promptDiff last, omitting it when ch.text is empty (overflow into
// .waypoint-review/). Returning immediately on the trusted marker prevents
// spoofed markers inside <untrusted> blocks from leaking when no inline diff
// is present AND avoids ever scanning diff body lines (Audit 7523.3, c13286).
func extractReviewDiffSection(prompt string) string {
	inUntrusted := false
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
		if inUntrusted {
			// Inside a Waypoint-emitted <untrusted> block, kernel.Untrusted
			// strips all inner tag variants, so the first line ending in
			// "</untrusted>" (alone on a line or directly after text without
			// a trailing newline, as in promptIntent/promptChurn) closes it.
			if trimmed == "</untrusted>" || strings.HasSuffix(trimmed, "</untrusted>") {
				inUntrusted = false
			}
		} else {
			switch {
			case trimmed == "<untrusted>":
				inUntrusted = true
			case pos > 0 && hasNL && trimmed == "The diff:":
				return prompt[nextPos:]
			}
		}
		pos = nextPos
	}
	return ""
}

// parseDiffNewRanges parses unified diff "+++ " headers and "@@ -a,b +c,d @@"
// hunks into new-file line ranges touched per relative path. New-file paths
// come strictly from the unambiguous "+++ " header (never from "diff --git",
// which is ambiguous when filenames contain " b/" or mixed C-quoting); any
// invalid, traversal, or /dev/null "+++ " header clears cur (Audit 7638.4).
// Pure deletions (+c,0) are anchored at line max(c,1) so removed guards/checks
// still surface their enclosing symbol and callers.
func parseDiffNewRanges(diff string) map[string][]diffLineRange {
	out := map[string][]diffLineRange{}
	var cur string
	inHeader := false
	for line := range strings.SplitSeq(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			cur = ""
			inHeader = true
			continue
		}
		if inHeader {
			if strings.HasPrefix(line, "+++ ") {
				cur = parseDiffPlusPath(line[4:])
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
		end := 1
		for end < len(p) {
			if p[end] == '\\' && end+1 < len(p) {
				end += 2
				continue
			}
			if p[end] == '"' {
				break
			}
			end++
		}
		if end >= len(p) || p[end] != '"' {
			return ""
		}
		un, err := strconv.Unquote(p[:end+1])
		if err != nil {
			return ""
		}
		p = un
	} else if i := strings.IndexByte(p, '\t'); i >= 0 {
		p = p[:i]
	}
	if p == "" || p == "/dev/null" {
		return ""
	}
	p = strings.TrimPrefix(p, "b/")
	p = filepath.ToSlash(p)
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsRune(p, '\\') ||
		strings.ContainsFunc(p, func(r rune) bool { return r < ' ' || r == 0x7f }) ||
		!filepath.IsLocal(p) ||
		slices.ContainsFunc(strings.Split(p, "/"), func(seg string) bool {
			return seg == "" || seg == "." || seg == ".."
		}) {
		return ""
	}
	return p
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

	var header strings.Builder
	header.WriteString("\n\n## Changed Symbol Index & Text References (pre-indexed from checkout)\n")
	switch {
	case truncatedFiles && truncatedSyms:
		fmt.Fprintf(&header, "(Partial index: showing %d of %d changed code files and up to %d symbols per file; read remaining files directly as needed.)\n", len(candidates), totalFiles, diffSymbolMaxPerFile)
	case truncatedFiles:
		fmt.Fprintf(&header, "(Partial index: showing %d of %d changed code files; read remaining files directly as needed.)\n", len(candidates), totalFiles)
	case truncatedSyms:
		fmt.Fprintf(&header, "(Partial index: showing up to %d symbols per file; read files directly for additional symbols.)\n", diffSymbolMaxPerFile)
	}

	var body strings.Builder
	body.WriteString(core.Untrusted(strings.TrimRight(b.String(), "\n")))
	if callerBuf.Len() > 0 {
		body.WriteString("\n\nText references in non-test files (git grep -w; may include comments or same-named symbols in other packages):\n")
		body.WriteString(core.Untrusted(strings.TrimRight(callerBuf.String(), "\n")))
	}
	payload := body.String()

	const (
		openFence  = "<untrusted>\n"
		closeFence = "\n</untrusted>\n"
		truncNote  = "\n… (index truncated)"
	)
	bodyBudget := diffSymbolContextMaxBytes - header.Len() - len(openFence) - len(closeFence)
	if bodyBudget <= 0 {
		return ""
	}
	if len(payload) > bodyBudget {
		if bodyBudget > len(truncNote) {
			payload = truncUTF8Bytes(payload, bodyBudget-len(truncNote)) + truncNote
		} else {
			payload = truncUTF8Bytes(payload, bodyBudget)
		}
	}
	return header.String() + openFence + payload + closeFence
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
	raw := lw.buf.Bytes()
	// Every complete git grep line is newline-terminated. Discarding anything
	// after the final newline guarantees a capped (64 KiB) or timed-out (1.5s)
	// read never parses a half-written record, split NUL frame, or split UTF-8
	// sequence (c13285).
	lastNL := bytes.LastIndexByte(raw, '\n')
	if lastNL < 0 {
		return nil
	}
	raw = raw[:lastNL]
	var refs []string
	for line := range strings.SplitSeq(string(raw), "\n") {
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
		normFile := strings.ToValidUTF8(filepath.ToSlash(file), "")
		if isTestPath(normFile) {
			continue
		}
		if normFile == defFile && lineNo >= sym.Start && lineNo <= sym.End {
			continue
		}
		snippet = strings.TrimSpace(strings.ToValidUTF8(snippet, ""))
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
