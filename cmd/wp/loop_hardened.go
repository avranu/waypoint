package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// diffHygieneFinding is one deterministic code/script defect detected in the
// branch diff before invoking an LLM verifier (Stage A2 built-in backstop).
type diffHygieneFinding struct {
	Rule    string `json:"rule"`
	File    string `json:"file"`
	Line    int    `json:"line,omitempty"`
	Message string `json:"message"`
}

func (f diffHygieneFinding) String() string {
	loc := f.File
	if f.Line > 0 {
		loc = fmt.Sprintf("%s:%d", f.File, f.Line)
	}
	return fmt.Sprintf("[%s] %s — %s", f.Rule, loc, f.Message)
}

var (
	reDiffHunk          = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@`)
	reWorldTempRedirect = regexp.MustCompile(`>\s*"?\$[{]?tmp[}]?\.[A-Za-z0-9_-]+"?`)
	reCurlArgvSecret    = regexp.MustCompile(`\bcurl\b[^\n#]*(?:-H|--header)\s+['"][^'"]*(?:Authorization|X-Api-Key|Api-Key)[^'"]*\$`)
	reDockerLogsNoStdEr = regexp.MustCompile(`\bdocker\s+logs\b[^\n#]*2>/dev/null`)
	reGrepChangedSubstr = regexp.MustCompile(`\bgrep\s+(-[a-zA-Z]*q[a-zA-Z]*)\s+['"]?CHANGED['"]?(?:\s|$|;|&&|\|\|)`)
	reDoneEchoMask      = regexp.MustCompile(`\bdone\s*;\s*echo\b`)
	reShellSetE         = regexp.MustCompile(`\bset\s+-[a-zA-Z]*e`)
	reJSONLSplitlines   = regexp.MustCompile(`\.decode\([^)]*\)\.splitlines\(\)`)
	reContractCitation  = regexp.MustCompile(`(?:^|[\s(\[` + "`" + `,'";])((?:/[A-Za-z0-9._@-][A-Za-z0-9._/@-]*|[A-Za-z0-9._-]+(?:/[A-Za-z0-9._-]+)+|[A-Za-z0-9._-]+\.[A-Za-z0-9_-]+|(?:Dockerfile(?:\.[A-Za-z0-9._-]+)?|Makefile|Caddyfile)):([0-9]+))`)
	rePrefixedCitation  = regexp.MustCompile(`(?i)\b(?:(?:origin/main|upstream):[A-Za-z0-9._/@-]+:[0-9]+|(?:live-probe|cli|probe):\s*\S+\s+\S+)`)
	reIPv4Addr          = regexp.MustCompile(`^\d{1,3}(?:\.\d{1,3}){3}$`)
)

// evalDiffHygiene runs fast, zero-false-positive deterministic checks across
// files changed between baseSHA and headSHA (or the HEAD commit when baseSHA
// is empty/equal):
//  1. `bash -n` / `sh -n` syntax validation on modified `.sh` files (shebang-aware)
//  2. in-memory Python `compile()` syntax validation on modified `.py` files
//  3. Added-line mechanical hazard scanning (world-readable `$tmp.2` copies,
//     bearer tokens on `curl` argv, `docker logs 2>/dev/null`, `grep -q CHANGED`,
//     Dockerfile `done; echo` exit-code masking, `decode(...).splitlines()` on
//     JSONL/export streams).
//
// Returns an error if git diff/show fails or times out so callers never fail open.
func evalDiffHygiene(repoDir, baseSHA, headSHA string) ([]diffHygieneFinding, error) {
	if repoDir == "" || headSHA == "" {
		return nil, nil
	}
	var diffArgs []string
	if baseSHA != "" && baseSHA != headSHA {
		diffArgs = []string{"-C", repoDir, "-c", "core.quotePath=false", "diff", "--no-ext-diff", "--src-prefix=a/", "--dst-prefix=b/", "--unified=0", "--no-color", baseSHA + ".." + headSHA}
	} else {
		diffArgs = []string{"-C", repoDir, "-c", "core.quotePath=false", "show", "--format=", "--no-ext-diff", "--src-prefix=a/", "--dst-prefix=b/", "--unified=0", "--no-color", headSHA}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", diffArgs...).Output() // #nosec G204 -- fixed git subcommand
	if err != nil {
		return nil, fmt.Errorf("git diff for hygiene check failed: %w", err)
	}

	var findings []diffHygieneFinding
	var curFile string
	curLine := 0
	changedFiles := map[string]bool{}
	seen := map[string]bool{}
	addFinding := func(rule, file string, line int, msg string) {
		key := fmt.Sprintf("%s|%s|%d", rule, file, line)
		if seen[key] {
			return
		}
		seen[key] = true
		findings = append(findings, diffHygieneFinding{
			Rule:    rule,
			File:    file,
			Line:    line,
			Message: msg,
		})
	}

	r := bufio.NewReader(bytes.NewReader(out))
	for {
		rawLine, rerr := r.ReadString('\n')
		if len(rawLine) == 0 && rerr != nil {
			break
		}
		line := strings.TrimRight(rawLine, "\r\n")
		if strings.HasPrefix(line, "+++ b/") {
			curFile = strings.TrimPrefix(line, "+++ b/")
			changedFiles[curFile] = true
			curLine = 0
			continue
		}
		if strings.HasPrefix(line, "+++ /dev/null") {
			curFile = ""
			curLine = 0
			continue
		}
		if m := reDiffHunk.FindStringSubmatch(line); len(m) == 2 {
			n, _ := strconv.Atoi(m[1])
			curLine = n
			continue
		}
		if curFile == "" || !strings.HasPrefix(line, "+") || strings.HasPrefix(line, "+++") {
			continue
		}
		added := line[1:]
		lineNo := curLine
		curLine++

		trimmed := strings.TrimSpace(added)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
			continue
		}
		if isHygieneTestOrDocFile(curFile) {
			continue
		}
		base := filepath.Base(curFile)
		ext := strings.ToLower(filepath.Ext(curFile))
		isShell := ext == ".sh" || base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.")
		if isShell {
			if reWorldTempRedirect.MatchString(added) {
				addFinding("shell-world-readable-tmp", curFile, lineNo,
					`avoid redirecting into "$tmp.<suffix>" (created with process umask); create temp files with mktemp or filter directly into the mktemp target`)
			}
			if reCurlArgvSecret.MatchString(added) {
				addFinding("shell-curl-secret-argv", curFile, lineNo,
					`do not pass Authorization/API-key tokens on curl CLI argv (visible in ps); pass headers via stdin using curl --config - (or -K -)`)
			}
			if reDockerLogsNoStdEr.MatchString(added) {
				addFinding("shell-docker-logs-drop-stderr", curFile, lineNo,
					`docker logs writes container stderr to its own stderr; 2>/dev/null discards half the log stream — capture 2>&1`)
			}
			if m := reGrepChangedSubstr.FindStringSubmatch(added); len(m) == 2 &&
				!strings.ContainsAny(m[1], "xw") &&
				!strings.Contains(added, "--line-regexp") &&
				!strings.Contains(added, "--word-regexp") {
				addFinding("shell-grep-changed-substr", curFile, lineNo,
					`grep -q CHANGED matches "UNCHANGED" as a substring; match exact line/value (e.g. grep -qx CHANGED or [[ $out == CHANGED ]])`)
			}
			if (base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.")) && reDoneEchoMask.MatchString(added) {
				if loc := reDoneEchoMask.FindStringIndex(added); loc != nil && !reShellSetE.MatchString(added[:loc[0]]) {
					addFinding("dockerfile-done-echo-mask", curFile, lineNo,
						`"done; echo" masks failures from commands inside the loop; use "set -e" or "done && echo"`)
				}
			}
		}
		if ext == ".py" && reJSONLSplitlines.MatchString(added) && isJSONLHygieneContext(curFile, added) {
			addFinding("py-jsonl-splitlines", curFile, lineNo,
				`str.splitlines() splits on U+2028/U+2029/U+0085 inside JSON strings; split raw bytes on b"\n" before decoding per line`)
		}
		if rerr != nil {
			break
		}
	}

	// Syntax checks on modified shell and Python files currently present on disk.
	var files []string
	for f := range changedFiles {
		files = append(files, f)
	}
	sort.Strings(files)
	hasBash := false
	if _, err := exec.LookPath("bash"); err == nil {
		hasBash = true
	}
	hasSh := false
	if _, err := exec.LookPath("sh"); err == nil {
		hasSh = true
	}
	hasPy3 := false
	if _, err := exec.LookPath("python3"); err == nil {
		hasPy3 = true
	}
	for _, rel := range files {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		fi, err := os.Stat(full)
		if err != nil || fi.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(rel))
		switch ext {
		case ".sh":
			interp := shellSyntaxChecker(full)
			if interp == "" || (interp == "bash" && !hasBash) || (interp == "sh" && !hasSh) {
				continue
			}
			sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
			cmd := exec.CommandContext(sctx, interp, "-n", full) // #nosec G204 -- syntax check on git-tracked file
			out, serr := cmd.CombinedOutput()
			scancel()
			if serr != nil {
				addFinding("bash-syntax", rel, 0, firstNonEmptyLine(string(out), serr.Error()))
			}
		case ".py":
			if !hasPy3 {
				continue
			}
			sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
			cmd := exec.CommandContext(sctx, "python3", "-B", "-c",
				`import sys
p = sys.argv[1]
try:
    with open(p, "rb") as f:
        compile(f.read(), p, "exec")
except Exception as e:
    sys.stderr.write(f"{type(e).__name__}: {e}\n")
    sys.exit(1)
`, full) // #nosec G204 -- in-memory syntax check on git-tracked file
			out, serr := cmd.CombinedOutput()
			scancel()
			if serr != nil {
				addFinding("python-syntax", rel, 0, firstNonEmptyLine(string(out), serr.Error()))
			}
		}
	}
	return findings, nil
}

// shellSyntaxChecker inspects line 1 of a .sh script so non-bash/sh scripts
// (e.g. zsh, fish, python) are not falsely linted with bash -n.
func shellSyntaxChecker(path string) string {
	f, err := os.Open(path) // #nosec G304 -- syntax check on git-tracked file
	if err != nil {
		return "bash"
	}
	defer func() { _ = f.Close() }()
	line, _ := bufio.NewReader(f).ReadString('\n')
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "#!") {
		return "bash"
	}
	low := strings.ToLower(line)
	switch {
	case strings.Contains(low, "bash"):
		return "bash"
	case strings.HasSuffix(low, "/sh") || strings.Contains(low, "/sh ") || strings.HasSuffix(low, " sh") || strings.Contains(low, " sh "):
		return "sh"
	case strings.Contains(low, "zsh") || strings.Contains(low, "fish") || strings.Contains(low, "ksh") || strings.Contains(low, "csh") || strings.Contains(low, "python"):
		return ""
	default:
		return "bash"
	}
}

func isJSONLHygieneContext(curFile, added string) bool {
	lowLine := strings.ToLower(added)
	if strings.Contains(lowLine, "subprocess") || strings.Contains(lowLine, "check_output") {
		return false
	}
	lowFile := strings.ToLower(filepath.ToSlash(curFile))
	for _, kw := range []string{"json", "jsonl", "transcript", "archive", "export"} {
		if strings.Contains(lowFile, kw) || strings.Contains(lowLine, kw) {
			return true
		}
	}
	return false
}

func isHygieneTestOrDocFile(rel string) bool {
	low := strings.ToLower(filepath.ToSlash(rel))
	ext := filepath.Ext(low)
	if ext == ".md" || ext == ".txt" || ext == ".rst" || ext == ".json" {
		return true
	}
	base := filepath.Base(low)
	if strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.go") || strings.HasSuffix(base, "_test.py") || strings.HasSuffix(base, ".test.ts") || strings.HasSuffix(base, ".test.js") {
		return true
	}
	return strings.Contains(low, "/tests/") || strings.HasPrefix(low, "tests/")
}

func firstNonEmptyLine(s, fallback string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			if len(t) > 180 {
				return t[:180] + "…"
			}
			return t
		}
	}
	return fallback
}

// verifyGroundingContracts mechanically verifies `path:line` citations in a
// `wp loop ground --contracts` payload against real files on disk. It rejects
// contracts that have neither a verified file:line citation nor an explicit
// `origin/main:` / `upstream:` / `live-probe:` / `cli:` citation, and rejects
// any cited local file that does not exist or whose line number exceeds EOF.
func verifyGroundingContracts(contracts string, searchDirs ...string) (verified int, err error) {
	hasPrefixed := rePrefixedCitation.MatchString(contracts)
	matchIdxs := reContractCitation.FindAllStringSubmatchIndex(contracts, -1)
	if len(matchIdxs) == 0 {
		if hasPrefixed {
			return 0, nil
		}
		return 0, errors.New("--contracts must include concrete `path:line` citations verified in source (or explicit `origin/main:` / `live-probe:` / `cli:` citations)")
	}
	var roots []string
	seenRoot := map[string]bool{}
	addRoot := func(d string) {
		if strings.TrimSpace(d) == "" {
			return
		}
		clean := filepath.Clean(d)
		if !seenRoot[clean] {
			seenRoot[clean] = true
			roots = append(roots, clean)
		}
	}
	homeDir, _ := os.UserHomeDir()
	cleanHome := ""
	if homeDir != "" {
		cleanHome = filepath.Clean(homeDir)
	}
	addParentIfSafe := func(dir string) {
		p := filepath.Dir(filepath.Clean(dir))
		if p == "" || p == string(filepath.Separator) || (cleanHome != "" && samePath(p, cleanHome)) {
			return
		}
		addRoot(p)
	}
	for _, d := range searchDirs {
		if strings.TrimSpace(d) == "" {
			continue
		}
		cleanWD := filepath.Clean(d)
		addRoot(cleanWD)
		if top := checkoutOf(cleanWD); top != "" {
			addRoot(top)
			addParentIfSafe(top)
		}
		for _, child := range workspaceGitCheckouts(cleanWD) {
			addRoot(child)
		}
		addParentIfSafe(cleanWD)
	}
	for _, idx := range matchIdxs {
		rawStart, rawEnd := idx[2], idx[3]
		rawPath := contracts[rawStart:rawEnd]
		pathPart, lineStr, ok := strings.Cut(rawPath, ":")
		if !ok {
			continue
		}
		// Skip URLs or prefixed upstream refs like origin/main:foo.go:10 where
		// the regex matched the tail after a colon.
		prefix := contracts[:rawStart]
		if strings.HasSuffix(prefix, "://") ||
			strings.HasSuffix(strings.ToLower(prefix), "origin/main:") ||
			strings.HasSuffix(strings.ToLower(prefix), "upstream:") {
			continue
		}
		// Ignore bare host:port or single-segment HTTP route tokens
		// (e.g. 127.0.0.1:8080, api.example.com:443, /health:200) that don't
		// correspond to an existing local file.
		if isLikelyNonFileToken(pathPart) && resolveCitationPath(pathPart, roots) == "" {
			continue
		}
		lineNo, convErr := strconv.Atoi(lineStr)
		if convErr != nil || lineNo <= 0 {
			return verified, fmt.Errorf("invalid citation %q: line number must be >= 1", rawPath)
		}
		resolved := resolveCitationPath(pathPart, roots)
		if resolved == "" {
			return verified, fmt.Errorf("grounding citation %q not found on disk (verify exact repo path or prefix remote refs with origin/main: / upstream:)", rawPath)
		}
		totalLines, rerr := countFileLines(resolved)
		if rerr != nil {
			return verified, fmt.Errorf("cannot read cited file %q: %w", rawPath, rerr)
		}
		if lineNo > totalLines {
			return verified, fmt.Errorf("grounding citation %q out of range: file has %d lines", rawPath, totalLines)
		}
		verified++
	}
	if verified == 0 && !hasPrefixed {
		return 0, errors.New("--contracts must include concrete `path:line` citations verified in source (or explicit `origin/main:` / `live-probe:` / `cli:` citations)")
	}
	return verified, nil
}

func isLikelyNonFileToken(pathPart string) bool {
	if strings.HasPrefix(pathPart, "/") {
		// Single-segment extensionless root path like /health:200 (HTTP status).
		return strings.Count(pathPart, "/") == 1 && !strings.Contains(pathPart, ".")
	}
	if strings.Contains(pathPart, "/") {
		return false
	}
	if reIPv4Addr.MatchString(pathPart) {
		return true
	}
	ext := strings.ToLower(filepath.Ext(pathPart))
	switch ext {
	case ".com", ".org", ".net", ".io", ".me", ".dev", ".local", ".internal", ".lan", ".arpa", ".gov", ".edu":
		return true
	}
	return false
}

func isAllowedResolvedCitation(resolved string, roots []string) bool {
	if resolved == "" || isSensitivePath(resolved) || resolved == "/dev" || strings.HasPrefix(resolved, "/dev/") {
		return false
	}
	if strings.HasPrefix(resolved, "/projects/") || strings.HasPrefix(resolved, "/tmp/") {
		return true
	}
	osResolved := filepath.FromSlash(resolved)
	for _, root := range roots {
		if samePath(root, osResolved) || isSubpath(root, osResolved) {
			return true
		}
	}
	return false
}

func resolveCitationPath(pathPart string, roots []string) string {
	clean := filepath.Clean(filepath.FromSlash(pathPart))
	if filepath.IsAbs(clean) {
		resolved, ok := resolvePathForSafety(clean)
		if !ok || !isAllowedResolvedCitation(resolved, roots) {
			return ""
		}
		osResolved := filepath.FromSlash(resolved)
		if fi, err := os.Stat(osResolved); err == nil && fi.Mode().IsRegular() { // #nosec G703 -- read-only citation verification scoped to resolved regular files under workspace/projects/tmp
			return osResolved
		}
		return ""
	}
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return ""
	}
	for _, root := range roots {
		cand := filepath.Join(root, clean)
		resolved, ok := resolvePathForSafety(cand)
		if !ok || !isAllowedResolvedCitation(resolved, roots) {
			continue
		}
		osResolved := filepath.FromSlash(resolved)
		if fi, err := os.Stat(osResolved); err == nil && fi.Mode().IsRegular() { // #nosec G703 -- read-only citation verification scoped under resolved workspace roots
			return osResolved
		}
	}
	return ""
}

func countFileLines(path string) (int, error) {
	f, err := os.Open(path) // #nosec G304,G703 -- read-only line count on verified local citation file
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	const maxCitationFileBytes = 8 << 20
	r := bufio.NewReader(io.LimitReader(f, maxCitationFileBytes))
	n := 0
	for {
		line, rerr := r.ReadBytes('\n')
		if len(line) > 0 {
			n++
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return n, nil
			}
			return 0, rerr
		}
	}
}

// verifyCrossFamilyRef mechanically cross-checks one or more comma-separated
// `--verifier-ref` tokens against local OpenCode DB (`opencode.db`), local
// harness transcripts (Antigravity/Claude/Codex when present), or `llm-task`
// call logs, preventing honor-system model spoofing or stale pre-commit
// verifier reuse. Returns (proofSource, verifiedModel, err) where proofSource
// is "opencode_db", "llm_task_log", "local_transcript", or "declared" and
// verifiedModel is the mechanically verified model when available.
// Fail closed (Audit 7144.2): every cross-family / frontier PASS must be
// backed by at least one local mechanical proof (opencode_db, llm_task_log,
// local_transcript, or an observed read-only verifier session in hook state);
// invented/unverified refs are always rejected.
func verifyCrossFamilyRef(authorModel, verifierModel, verifierRef, repoDir, headSHA string, sessions map[string]*sessionState) (string, string, error) {
	raw := strings.TrimSpace(verifierRef)
	if raw == "" {
		return "", "", errors.New("cannot record cross-family PASS without --verifier-ref (pass the verifier's session/thread ID or 'llm-task')")
	}
	headTime := gitCommitTime(repoDir, headSHA)
	af := modelFamily(authorModel)

	var refs []string
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			refs = append(refs, p)
		}
	}
	if len(refs) == 0 {
		return "", "", errors.New("cannot record cross-family PASS without --verifier-ref (pass the verifier's session/thread ID or 'llm-task')")
	}

	hasOCDB := openCodeDBExists()
	dbFound := 0
	transcriptFound := 0
	var verifiedSources []string
	var verifiedModels []string
	var llmTaskErr error
	var dbMissing []string
	var sameFamily []string
	var unverified []string
	addSource := func(src string) {
		for _, s := range verifiedSources {
			if s == src {
				return
			}
		}
		verifiedSources = append(verifiedSources, src)
	}
	for _, ref := range refs {
		// Case 1: OpenCode session ID (ses_...) — check opencode.db when present.
		if strings.HasPrefix(ref, "ses_") && reSafeID.MatchString(ref) {
			models, updatedAt, found := opencodeSessionModelsAndTime(ref)
			if found {
				dbFound++
				if !headTime.IsZero() && updatedAt.IsZero() {
					return "", "", fmt.Errorf("verifier session %s has no recorded timestamp in opencode.db; cannot verify it ran after HEAD %s", ref, short7(headSHA))
				}
				if !headTime.IsZero() && !updatedAt.IsZero() && updatedAt.Add(5*time.Second).Before(headTime) {
					return "", "", fmt.Errorf("verifier session %s last updated at %s, BEFORE HEAD %s (%s); run a fresh verifier on current HEAD", ref, updatedAt.Format(time.RFC3339), short7(headSHA), headTime.Format(time.RFC3339))
				}
				var validModels []string
				var sameFamMatch string
				for _, m := range models {
					mf := modelFamily(m)
					if mf == "" {
						continue
					}
					if af != "" && mf == af {
						sameFamMatch = m
						break
					}
					validModels = append(validModels, m)
				}
				if sameFamMatch != "" {
					sameFamily = append(sameFamily, fmt.Sprintf("%s (%s)", ref, sameFamMatch))
				} else if len(validModels) == 0 {
					unverified = append(unverified, fmt.Sprintf("%s (empty/placeholder model in opencode.db)", ref))
				} else {
					weakest := ""
					for _, m := range validModels {
						weakest = pickWeakerModel(weakest, m)
					}
					addSource("opencode_db")
					verifiedModels = append(verifiedModels, weakest)
				}
			} else if hasOCDB {
				dbMissing = append(dbMissing, ref)
			}
			continue
		}
		// Case 2: llm-task log check when ref indicates llm-task.
		if strings.EqualFold(ref, "llm-task") || strings.HasPrefix(strings.ToLower(ref), "llm-task:") {
			ok, matchedModel, err := verifyLLMTaskLogAfter(headTime, authorModel, repoDir)
			if ok {
				addSource("llm_task_log")
				verifiedModels = append(verifiedModels, matchedModel)
			} else if err != nil {
				llmTaskErr = err
			}
			continue
		}
		// Case 3: Local Antigravity/Claude/Codex transcript cross-check when ref
		// matches an existing local session ID on disk.
		if reSafeID.MatchString(ref) {
			if m, mtime, ok := localHarnessVerifierTranscript(ref); ok {
				transcriptFound++
				if !headTime.IsZero() && !mtime.IsZero() && mtime.Add(5*time.Second).Before(headTime) {
					return "", "", fmt.Errorf("verifier transcript %s last modified at %s, BEFORE HEAD %s (%s); run a fresh verifier on current HEAD", ref, mtime.Format(time.RFC3339), short7(headSHA), headTime.Format(time.RFC3339))
				}
				mf := modelFamily(m)
				if mf == "" {
					unverified = append(unverified, fmt.Sprintf("%s (empty/placeholder model in local transcript)", ref))
				} else if af != "" && mf == af {
					sameFamily = append(sameFamily, fmt.Sprintf("%s (%s)", ref, m))
				} else {
					addSource("local_transcript")
					verifiedModels = append(verifiedModels, m)
				}
				continue
			}
		}
		// Case 4: Delegated/thread verifier ref backed by a mechanically
		// observed read-only verifier session in Waypoint's local hook state
		// (e.g. T3 Code delegate_task child running on Antigravity/Claude/Codex).
		if strings.HasPrefix(ref, "node:delegated-task:") || strings.HasPrefix(ref, "thread:") || strings.HasPrefix(ref, "mcp:") || reSafeID.MatchString(ref) {
			if m, ok := matchObservedVerifierSession(sessions, ref, authorModel, verifierModel, repoDir, headTime); ok {
				addSource("hook_session")
				verifiedModels = append(verifiedModels, m)
			}
		}
	}
	if len(verifiedModels) > 0 {
		proof := verifiedSources[0]
		return proof, strings.Join(verifiedModels, ","), nil
	}
	if llmTaskErr != nil {
		return "", "", llmTaskErr
	}
	if len(dbMissing) > 0 && dbFound == 0 {
		return "", "", fmt.Errorf("verifier session(s) %s not found in local opencode.db; pass the real OpenCode verifier session ID", strings.Join(dbMissing, ", "))
	}
	if (dbFound > 0 || transcriptFound > 0) && len(sameFamily) > 0 {
		return "", "", fmt.Errorf("verifier session(s) %s actually ran on same family %s as author %q; run a cross-family verifier", strings.Join(sameFamily, ", "), af, authorModel)
	}
	if (dbFound > 0 || transcriptFound > 0) && len(unverified) > 0 {
		return "", "", fmt.Errorf("verifier session(s) %s have no verified model recorded locally; wait for the verifier turn to complete or pass a valid cross-family session ID", strings.Join(unverified, ", "))
	}
	return "", "", fmt.Errorf("cannot verify --verifier-ref %q against local opencode.db, llm-task calls.jsonl, local harness transcripts, or observed read-only verifier sessions; run a fresh cross-family verifier on current HEAD %s and pass its real session/thread ID or 'llm-task'", raw, short7(headSHA))
}

func matchObservedVerifierSession(sessions map[string]*sessionState, ref, authorModel, verifierModel, repoDir string, headTime time.Time) (string, bool) {
	if len(sessions) == 0 {
		return "", false
	}
	af := modelFamily(authorModel)
	wantFams := map[string]bool{}
	for _, part := range strings.Split(verifierModel, ",") {
		if mf := modelFamily(part); mf != "" && (af == "" || mf != af) {
			wantFams[mf] = true
		}
	}
	matchesRepo := func(cwd string) bool {
		if repoDir == "" {
			return true
		}
		if cwd == "" {
			return false
		}
		return samePath(cwd, repoDir) || isSubpath(repoDir, cwd) || isSubpath(cwd, repoDir)
	}
	check := func(st *sessionState) (string, bool) {
		if st == nil || !st.ReadOnlyReviewSession {
			return "", false
		}
		m := strings.TrimSpace(st.ReviewModel)
		mf := modelFamily(m)
		if mf == "" || (af != "" && mf == af) {
			return "", false
		}
		if len(wantFams) > 0 && !wantFams[mf] {
			return "", false
		}
		if !headTime.IsZero() && (st.ReviewUpdatedAt.IsZero() || st.ReviewUpdatedAt.Add(5*time.Second).Before(headTime)) {
			return "", false
		}
		if !matchesRepo(st.ReviewCwd) {
			return "", false
		}
		return m, true
	}
	if st, ok := sessions[ref]; ok {
		if m, ok := check(st); ok {
			return m, true
		}
	}
	if strings.HasPrefix(ref, "node:delegated-task:") || strings.HasPrefix(ref, "thread:") || strings.HasPrefix(ref, "mcp:") {
		var bestModel string
		var bestAt time.Time
		for _, st := range sessions {
			if m, ok := check(st); ok && (bestAt.IsZero() || st.ReviewUpdatedAt.After(bestAt)) {
				bestModel = m
				bestAt = st.ReviewUpdatedAt
			}
		}
		if bestModel != "" {
			return bestModel, true
		}
	}
	return "", false
}

func localHarnessVerifierTranscript(id string) (model string, modTime time.Time, found bool) {
	for _, h := range []struct {
		name string
		path string
	}{
		{"antigravity", antigravityTranscriptOfSession(id)},
		{"claude", claudeTranscriptOfSession(id)},
		{"codex", codexTranscriptOfSession(id)},
	} {
		if h.path == "" {
			continue
		}
		fi, err := os.Stat(h.path)
		if err != nil {
			continue
		}
		m, _ := harnessSessionModel(h.name, id, h.path)
		return m, fi.ModTime(), true
	}
	return "", time.Time{}, false
}

func openCodeDBExists() bool {
	dbPath := openCodeDBPath()
	if dbPath == "" {
		return false
	}
	fi, err := os.Lstat(dbPath)
	return err == nil && fi.Mode().IsRegular() && fi.Size() > 0
}

func gitCommitTime(repoDir, headSHA string) time.Time {
	if repoDir == "" || headSHA == "" {
		return time.Time{}
	}
	out, err := exec.Command("git", "-C", repoDir, "show", "-s", "--format=%ct", headSHA).Output() // #nosec G204 -- fixed git subcommand
	if err != nil {
		return time.Time{}
	}
	sec, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}

func opencodeSessionModelAndTime(sessionID string) (model string, updatedAt time.Time, found bool) {
	models, ts, ok := opencodeSessionModelsAndTime(sessionID)
	if !ok {
		return "", time.Time{}, false
	}
	for _, m := range models {
		model = pickWeakerModel(model, m)
	}
	return model, ts, true
}

func opencodeSessionModelsAndTime(sessionID string) (models []string, updatedAt time.Time, found bool) {
	db, ok := openOpenCodeReadOnlyDB()
	if !ok {
		return nil, time.Time{}, false
	}
	defer func() { _ = db.Close() }()
	seen := map[string]bool{}
	addModel := func(m string) {
		if m == "" || seen[m] {
			return
		}
		seen[m] = true
		models = append(models, m)
	}
	var raw string
	var ts int64
	if err := db.QueryRow(`SELECT coalesce(model, ''), coalesce(time_updated, 0) FROM session_v2 WHERE id = ? LIMIT 1`, sessionID).Scan(&raw, &ts); err == nil {
		found = true
		if m, _ := parseOpenCodeStoredModel(raw); m != "" {
			addModel(m)
		}
	}
	if !found {
		if err := db.QueryRow(`SELECT coalesce(model, ''), coalesce(time_updated, 0) FROM session WHERE id = ? LIMIT 1`, sessionID).Scan(&raw, &ts); err == nil {
			found = true
			if m, _ := parseOpenCodeStoredModel(raw); m != "" {
				addModel(m)
			}
		}
	}
	if !found {
		return nil, time.Time{}, false
	}
	// Scan all assistant rows in session_message and v1 message so every model
	// observed in the session is returned with no mid-session blind spot
	// (Audit 7118.7, 7144.8).
	for _, q := range []struct {
		sql               string
		requireAssistRole bool
	}{
		{`SELECT coalesce(data, ''), coalesce(time_created, 0) FROM session_message WHERE session_id = ? AND type = 'assistant'`, false},
		{`SELECT coalesce(data, ''), coalesce(time_updated, time_created, 0) FROM message WHERE session_id = ?`, true},
	} {
		if rows, merr := db.Query(q.sql, sessionID); merr == nil {
			for rows.Next() {
				var d string
				var msgTS int64
				if rows.Scan(&d, &msgTS) == nil {
					if mm, _ := parseOpenCodeMessageData(d, q.requireAssistRole); mm != "" {
						addModel(mm)
						if msgTS > ts {
							ts = msgTS
						}
					}
				}
			}
			_ = rows.Close()
		}
	}
	return models, unixAutoTime(ts), true
}

func unixAutoTime(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	// OpenCode stores epoch milliseconds (13 digits); support seconds too.
	if v > 1_000_000_000_000 {
		return time.UnixMilli(v)
	}
	return time.Unix(v, 0)
}

func llmTaskCallsLogPath() string {
	if p := strings.TrimSpace(os.Getenv("WP_LLM_TASK_LOG")); p != "" {
		return p
	}
	stateDir := strings.TrimSpace(os.Getenv("XDG_STATE_HOME"))
	if stateDir == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		stateDir = filepath.Join(home, ".local", "state")
	}
	fallback := filepath.Join(stateDir, "llm-task", "calls.jsonl")
	root, err := os.OpenRoot(stateDir)
	if err != nil {
		return fallback
	}
	defer func() { _ = root.Close() }()
	candidates := []string{"llm-task/calls.jsonl"}
	if matches, err := fs.Glob(root.FS(), "*-llm/calls.jsonl"); err == nil {
		candidates = append(candidates, matches...)
	}
	bestRel := ""
	var bestMod time.Time
	for _, rel := range candidates {
		info, err := root.Stat(rel)
		if err != nil || info.IsDir() {
			continue
		}
		if bestRel == "" || info.ModTime().After(bestMod) {
			bestRel = rel
			bestMod = info.ModTime()
		}
	}
	if bestRel != "" {
		return filepath.Join(stateDir, filepath.FromSlash(bestRel))
	}
	return fallback
}

func verifyLLMTaskLogAfter(headTime time.Time, authorModel, repoDir string) (bool, string, error) {
	p := llmTaskCallsLogPath()
	if p == "" {
		return false, "", errors.New("cannot locate llm-task calls.jsonl log; run llm-task on current HEAD or pass a real verifier session ID")
	}
	b, err := os.ReadFile(p) // #nosec G304 -- local llm-task audit log
	if err != nil {
		return false, "", fmt.Errorf("cannot verify --verifier-ref llm-task: failed to read %s (%w); run llm-task on current HEAD first", p, err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	start := max(0, len(lines)-50)
	af := modelFamily(authorModel)
	for i := len(lines) - 1; i >= start; i-- {
		var row struct {
			TS    string `json:"ts"`
			At    string `json:"at"`
			Model string `json:"model"`
			Task  string `json:"task"`
			Repo  string `json:"repo"`
			OK    *bool  `json:"ok"`
		}
		if json.Unmarshal([]byte(lines[i]), &row) != nil {
			continue
		}
		if row.OK != nil && !*row.OK {
			continue
		}
		// Require an actual verification/review task (never unrelated shorten/ask/commit-message calls; Audit 7144.7).
		task := strings.ToLower(strings.TrimSpace(row.Task))
		if task != "adversarial" && task != "review" {
			continue
		}
		// Require repo scope to match when repoDir and row.Repo are concrete paths (Audit 7144.7).
		loggedRepo := strings.TrimSpace(row.Repo)
		if repoDir != "" && loggedRepo != "" && !strings.EqualFold(loggedRepo, "none") && loggedRepo != "." {
			if !samePath(loggedRepo, repoDir) && filepath.Base(filepath.Clean(loggedRepo)) != filepath.Base(filepath.Clean(repoDir)) {
				continue
			}
		}
		// Require a concrete non-empty, non-placeholder verifier model from a different family (Audit 7118.3).
		mf := modelFamily(row.Model)
		if mf == "" {
			continue
		}
		if af != "" && mf == af {
			continue
		}
		// Require a parseable timestamp >= headTime when headTime is known.
		rawTS := strings.TrimSpace(cmpStr(row.TS, row.At))
		if !headTime.IsZero() {
			parsed, perr := time.Parse(time.RFC3339, rawTS)
			if perr != nil || parsed.Add(5*time.Second).Before(headTime) {
				continue
			}
		}
		return true, strings.TrimSpace(row.Model), nil
	}
	return false, "", errors.New("no matching cross-family llm-task adversarial/review call found in calls.jsonl after HEAD commit; run `llm-task adversarial --repo .` on current HEAD first")
}

// loopLedgerEntry is one durable, append-only audit record written whenever a
// verification loop finishes (passed, exhausted, or stopped), powering
// `wp loop metrics` for longitudinal regression tracking.
type loopLedgerEntry struct {
	LoopID                     string    `json:"loop_id"`
	SessionID                  string    `json:"session_id,omitempty"`
	TaskKey                    string    `json:"task_key,omitempty"`
	Repo                       string    `json:"repo,omitempty"`
	Mode                       string    `json:"mode"`
	AutoArmed                  bool      `json:"auto_armed,omitempty"`
	AuthorModel                string    `json:"author_model,omitempty"`
	AuthorFamily               string    `json:"author_family,omitempty"`
	Outcome                    string    `json:"outcome"` // "passed" | "exhausted" | "stopped"
	Rounds                     int       `json:"rounds"`
	FailRounds                 int       `json:"fail_rounds,omitempty"`
	TotalNudges                int       `json:"total_nudges,omitempty"`
	Grounded                   bool      `json:"grounded,omitempty"`
	GroundingCitationsVerified int       `json:"grounding_citations_verified,omitempty"`
	DiffHygieneBlocks          int       `json:"diff_hygiene_blocks,omitempty"`
	CheckPassed                bool      `json:"check_passed,omitempty"`
	VerifierModels             []string  `json:"verifier_models,omitempty"`
	CrossFamilyProof           string    `json:"cross_family_proof,omitempty"`
	FrontierSignedOff          bool      `json:"frontier_signed_off,omitempty"`
	FrontierModel              string    `json:"frontier_model,omitempty"`
	ChurnFiles                 []string  `json:"churn_files,omitempty"`
	FirstPass                  bool      `json:"first_pass,omitempty"`
	DurationSeconds            int64     `json:"duration_s,omitempty"`
	StartedAt                  time.Time `json:"started_at"`
	FinishedAt                 time.Time `json:"finished_at"`
}

func loopLedgerPath() string {
	if p := strings.TrimSpace(os.Getenv("WP_LOOP_LEDGER")); p != "" {
		return p
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
		return filepath.Join(xdg, "waypoint", "loop-history.jsonl")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "state", "waypoint", "loop-history.jsonl")
}

func appendLoopLedger(l *sessionLoop, outcome string, now time.Time) error {
	if l == nil || l.LedgerRecorded {
		return nil
	}
	p := loopLedgerPath()
	if p == "" {
		return errors.New("loop ledger path unavailable")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	dir := cmpStr(l.Top, l.Cwd)
	repo := ""
	repoDir := ""
	if dir != "" {
		repo, _, _ = gitInfo(dir)
		repoDir = cmpStr(checkoutOf(dir), dir)
	}
	churnFiles := analyzeLoopHealth(l, repoDir, gitCurrentHead(repoDir)).HotFiles
	failRounds := 0
	seenFailRound := map[int]bool{}
	modelSet := map[string]bool{}
	var verifierModels []string
	for _, h := range l.History {
		if h.Verdict == "fail" && !seenFailRound[h.Round] {
			seenFailRound[h.Round] = true
			failRounds++
		}
		for _, m := range strings.Split(h.VerifierModel, ",") {
			m = strings.TrimSpace(m)
			if m != "" && !modelSet[m] {
				modelSet[m] = true
				verifierModels = append(verifierModels, m)
			}
		}
	}
	dur := int64(0)
	if !l.StartedAt.IsZero() && now.After(l.StartedAt) {
		dur = int64(now.Sub(l.StartedAt).Seconds())
	}
	entry := loopLedgerEntry{
		LoopID:                     l.ID,
		SessionID:                  l.SessionID,
		TaskKey:                    l.TaskKey,
		Repo:                       repo,
		Mode:                       l.Mode,
		AutoArmed:                  l.AutoArmed,
		AuthorModel:                l.AuthorModel,
		AuthorFamily:               modelFamily(l.AuthorModel),
		Outcome:                    outcome,
		Rounds:                     l.Round,
		FailRounds:                 failRounds,
		TotalNudges:                l.TotalNudges,
		Grounded:                   !l.GroundedAt.IsZero(),
		GroundingCitationsVerified: l.GroundingVerifiedCount,
		DiffHygieneBlocks:          l.DiffHygieneBlocks,
		CheckPassed:                l.LastCheckPassed,
		VerifierModels:             verifierModels,
		CrossFamilyProof:           l.LastVerifyProof,
		FrontierSignedOff:          l.LastFrontierSHA != "",
		FrontierModel:              l.LastFrontierModel,
		ChurnFiles:                 churnFiles,
		FirstPass:                  outcome == "passed" && failRounds == 0 && len(l.History) > 0,
		DurationSeconds:            dur,
		StartedAt:                  l.StartedAt,
		FinishedAt:                 now,
	}
	b, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- user state ledger path
	if err != nil {
		return err
	}
	_, werr := f.Write(append(b, '\n'))
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	if cerr != nil {
		return cerr
	}
	l.LedgerRecorded = true
	return nil
}

type loopMetricsSummary struct {
	Family               string  `json:"family"`
	Total                int     `json:"total"`
	AutoArmed            int     `json:"auto_armed"`
	Passed               int     `json:"passed"`
	Exhausted            int     `json:"exhausted"`
	Stopped              int     `json:"stopped"`
	FirstPass            int     `json:"first_pass"`
	PassRate             float64 `json:"pass_rate"`
	FirstPassRate        float64 `json:"first_pass_rate"`
	AvgRoundsToPass      float64 `json:"avg_rounds_to_pass"`
	AvgDurationSeconds   float64 `json:"avg_duration_s"`
	DiffHygieneBlocks    int     `json:"diff_hygiene_blocks"`
	VerifierCaughtFails  int     `json:"verifier_caught_fails"`
	DBVerifiedCrossRatio float64 `json:"db_verified_cross_ratio"`
	ChurnAlerts          int     `json:"churn_alerts"`
}

func cmdLoopMetrics(c *cli, args []string) error {
	fs := c.flags()
	modelFilter := fs.String("model", "", "filter by author `MODEL` or family (e.g. muse-ember)")
	days := fs.Int("days", 30, "lookback window in `DAYS` (0 = all history)")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	p := loopLedgerPath()
	raw, err := os.ReadFile(p) // #nosec G304 -- user state ledger path
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if c.asJSON {
				return c.emit([]byte("[]\n"), nil)
			}
			c.printf("No loop history recorded yet (%s).\n", p)
			return nil
		}
		return err
	}
	cutoff := time.Time{}
	if *days > 0 {
		cutoff = time.Now().Add(-time.Duration(*days) * 24 * time.Hour)
	}
	filterLow := strings.ToLower(strings.TrimSpace(*modelFilter))
	byFam := map[string]*loopMetricsSummary{}
	passRoundsSum := map[string]int{}
	durSum := map[string]int64{}
	dbVerifiedPass := map[string]int{}

	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e loopLedgerEntry
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		if !cutoff.IsZero() && !e.FinishedAt.IsZero() && e.FinishedAt.Before(cutoff) {
			continue
		}
		fam := cmpStr(e.AuthorFamily, cmpStr(modelFamily(e.AuthorModel), "unknown"))
		if filterLow != "" && fam != filterLow && !strings.Contains(strings.ToLower(e.AuthorModel), filterLow) {
			continue
		}
		s := byFam[fam]
		if s == nil {
			s = &loopMetricsSummary{Family: fam}
			byFam[fam] = s
		}
		s.Total++
		if e.AutoArmed {
			s.AutoArmed++
		}
		switch e.Outcome {
		case "passed":
			s.Passed++
			passRoundsSum[fam] += max(e.Rounds, 1)
			if e.CrossFamilyProof == "opencode_db" || e.CrossFamilyProof == "llm_task_log" || e.CrossFamilyProof == "local_transcript" {
				dbVerifiedPass[fam]++
			}
		case "exhausted":
			s.Exhausted++
		default:
			s.Stopped++
		}
		if e.FirstPass {
			s.FirstPass++
		}
		s.DiffHygieneBlocks += e.DiffHygieneBlocks
		s.VerifierCaughtFails += e.FailRounds
		if len(e.ChurnFiles) > 0 {
			s.ChurnAlerts++
		}
		durSum[fam] += e.DurationSeconds
	}
	var out []loopMetricsSummary
	for fam, s := range byFam {
		if s.Total > 0 {
			s.PassRate = float64(s.Passed) / float64(s.Total)
			s.FirstPassRate = float64(s.FirstPass) / float64(s.Total)
			s.AvgDurationSeconds = float64(durSum[fam]) / float64(s.Total)
		}
		if s.Passed > 0 {
			s.AvgRoundsToPass = float64(passRoundsSum[fam]) / float64(s.Passed)
			s.DBVerifiedCrossRatio = float64(dbVerifiedPass[fam]) / float64(s.Passed)
		}
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Family < out[j].Family })
	if c.asJSON {
		b, _ := json.MarshalIndent(out, "", "  ")
		return c.emit(append(b, '\n'), nil)
	}
	if len(out) == 0 {
		c.println("No matching loop runs in window.")
		return nil
	}
	for _, s := range out {
		c.printf("%-14s total=%d (auto=%d) pass=%.0f%% (%d/%d) first-pass=%.0f%% avg-rounds=%.1f exhausted=%d hygiene-blocks=%d verifier-catches=%d churn-alerts=%d db-proof=%.0f%% avg-dur=%ds\n",
			s.Family, s.Total, s.AutoArmed, s.PassRate*100, s.Passed, s.Total, s.FirstPassRate*100,
			s.AvgRoundsToPass, s.Exhausted, s.DiffHygieneBlocks, s.VerifierCaughtFails,
			s.ChurnAlerts, s.DBVerifiedCrossRatio*100, int64(s.AvgDurationSeconds))
	}
	return nil
}
