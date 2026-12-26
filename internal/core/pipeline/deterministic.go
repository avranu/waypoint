package pipeline

import (
	"fmt"
	"path"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// ScreenshotInfo describes one image attachment on the shipped issue (or its comments).
type ScreenshotInfo struct {
	ID          int64
	Name        string
	ContentType string
	Review      bool   // wp shot review screenshot (attachments.review = 1)
	Agent       string // non-empty when uploaded by an agent
	CreatedAt   time.Time
}

// TestEvidenceSnapshot is the server's recorded test_evidence for the shipped commit/tree.
type TestEvidenceSnapshot struct {
	Outcome     string // pass | fail | empty | none
	Line        string
	Passed      int
	Failed      int
	Skipped     int
	Units       int
	Packages    []string
	Commands    []string
	HasRunOnSHA bool
}

// TranscriptTDDSnapshot is the server's deterministic TDD analysis derived from
// the authoring session's archived transcript (WP-1936).
type TranscriptTDDSnapshot struct {
	Status                string // unavailable | no_code_changes | verified_tdd | no_red_phase | no_tests_run
	HasTranscript         bool
	CodeEdits             int
	TestEdits             int
	TestRuns              int
	FailedTestRuns        int
	PassedTestRuns        int
	RedBeforeGreen        bool
	TestEditedBeforeCode  bool
	ConsideredFailureMode bool
	CodeFiles             []string
	Summary               string
}

// DeterministicInput is everything the zero-token pre-ship gates evaluate.
type DeterministicInput struct {
	Diff           string
	Numstat        string
	Paths          []string
	Domains        []string // Optional precomputed diff-content domains (when Diff is omitted on held replay)
	Clipped        bool
	HasLinkedIssue bool
	IssueKey       string
	Screenshots    []ScreenshotInfo
	TestEvidence   *TestEvidenceSnapshot
	TranscriptTDD  *TranscriptTDDSnapshot
	WorkStartedAt  time.Time
	IssueCreatedAt time.Time
}

// DeterministicFinding is one concrete issue raised by a deterministic check.
type DeterministicFinding struct {
	Check   string `json:"check"`
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line,omitempty"`
	Rule    string `json:"rule"`
	Message string `json:"message"`
}

// DeterministicResult is the outcome of one deterministic pre-ship check.
type DeterministicResult struct {
	Check      string                 `json:"check"`
	Mode       string                 `json:"mode"`    // off | warn | block
	Verdict    string                 `json:"verdict"` // pass | warn | fail | skipped
	Blocked    bool                   `json:"blocked,omitempty"`
	Summary    string                 `json:"summary"`
	Findings   []DeterministicFinding `json:"findings,omitempty"`
	DurationMS int64                  `json:"duration_ms"`
}

// DeterministicReport aggregates all deterministic pre-ship check results.
type DeterministicReport struct {
	Profile      DiffProfile           `json:"profile"`
	Blocked      bool                  `json:"blocked"`
	Results      []DeterministicResult `json:"results"`
	Warnings     []string              `json:"warnings,omitempty"`
	Failures     []string              `json:"failures,omitempty"`
	ExistingBase string                `json:"existing_base,omitempty"`
	SkipBaseSync bool                  `json:"skip_base_sync,omitempty"`
}

// --- Secret Scanner (unbounded, zero test/doc exemptions, redacted output) ---

type secretPattern struct {
	name        string
	mustContain string
	re          *lazyre.Regexp
}

// secretAssign is what stands between a credential's name and its quoted
// value: =, : or Go's :=, or a string type before the = (Go, TypeScript,
// Rust), then the opening quote (audit 2467.4).
const secretAssign = `(?:(?:\s*:\s*|\s+)(?:string|String|&(?:'static\s+)?str|str)\s*=|\s*(?::=|[:=]))\s*["'` + "`]"

var secretPatterns = []secretPattern{
	{name: "private_key", re: lazyre.New(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP |ENCRYPTED )?PRIVATE KEY(?: BLOCK)?-----`)},
	{name: "aws_access_key", re: lazyre.New(`\b(?:AKIA|ASIA|AIDA|AROA)[0-9A-Z]{16}\b`)},
	{name: "aws_secret_key", re: lazyre.New(`(?i)(?:["']?[A-Za-z0-9_]*aws_secret_access_key["']?)` + secretAssign + `([A-Za-z0-9/+=]{40})["'` + "`]")},
	{name: "aws_secret_key_unquoted", re: lazyre.New(`(?i)(?:[A-Za-z0-9_]*aws_secret_access_key)\s*[:=]\s*([A-Za-z0-9/+=]{40})(?:[\s#;]|$)`)},
	{name: "github_pat", re: lazyre.New(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{30,}\b`)},
	{name: "github_fine_pat", re: lazyre.New(`\bgithub_pat_[A-Za-z0-9_]{30,}\b`)},
	{name: "gitlab_pat", re: lazyre.New(`\bglpat-[A-Za-z0-9_-]{20,}\b`)},
	{name: "anthropic_key", re: lazyre.New(`\bsk-ant-[A-Za-z0-9_-]{20,}\b`)},
	{name: "openai_key", re: lazyre.New(`\bsk-(?:proj|svcacct)-[A-Za-z0-9_-]{20,}\b|\bsk-[A-Za-z0-9]{48,}\b`)},
	{name: "google_api_key", re: lazyre.New(`\bAIza[0-9A-Za-z_-]{35}\b`)},
	{name: "slack_token", re: lazyre.New(`\bxox[baprs]-[0-9A-Za-z-]{16,}\b`)},
	{name: "slack_webhook", mustContain: "https://hooks.slack.com/services/", re: lazyre.New(`services/T[A-Z0-9]{8,}/B[A-Z0-9]{8,}/[A-Za-z0-9]{20,}`)},
	{name: "stripe_live_key", re: lazyre.New(`\b(?:sk|rk)_live_[0-9A-Za-z]{20,}\b`)},
	{name: "sendgrid_key", re: lazyre.New(`\bSG\.[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}\b`)},
	{name: "twilio_key", re: lazyre.New(`\bSK[0-9a-f]{32}\b`)},
	{name: "npm_token", re: lazyre.New(`\bnpm_[A-Za-z0-9]{30,}\b`)},
	{name: "pypi_token", re: lazyre.New(`\bpypi-[A-Za-z0-9_-]{30,}\b`)},
	{name: "huggingface_token", re: lazyre.New(`\bhf_[A-Za-z0-9]{30,}\b`)},
	{name: "db_url_credentials", re: lazyre.New(`(?i)\b(?:postgres(?:ql)?|mysql|mongodb(?:\+srv)?|redis|amqp)://[^/\s:@"'` + "`" + `]+:([^/\s@"'` + "`" + `]{6,})@([^\s"'` + "`" + `/:]+)`)},
	{name: "generic_secret_literal", re: lazyre.New(`(?i)(?:["']?[A-Za-z0-9_-]*(?:api[_-]?key|secret[_-]?key|private[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret|signing[_-]?secret|webhook[_-]?secret)["']?)` + secretAssign + `([A-Za-z0-9+/=_-]{24,})["'` + "`]")},
	{name: "generic_secret_unquoted", re: lazyre.New(`(?i)(?:[A-Za-z0-9_-]*(?:api[_-]?key|secret[_-]?key|private[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret|signing[_-]?secret|webhook[_-]?secret))\s*[:=]\s*([A-Za-z0-9+/=_-]{24,})(?:[\s#;]|$)`)},
}

var placeholderWords = []string{
	"example", "dummy", "placeholder", "replace_me", "replaceme", "changeme",
	"your_api_key", "your-api-key", "your_token", "your-token", "redacted",
	"fake_key", "fake-key", "not_a_real", "not-a-real", "test_only_placeholder",
}

func isConfigOrEnvPath(p string) bool {
	base := strings.ToLower(path.Base(p))
	ext := strings.ToLower(path.Ext(p))
	if base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env") || base == "dockerfile" || strings.HasPrefix(base, "dockerfile.") {
		return true
	}
	switch ext {
	case ".env", ".yml", ".yaml", ".toml", ".ini", ".conf", ".cfg", ".properties", ".sh":
		return true
	}
	return false
}

func isTemplateInterpolation(s string) bool {
	t := strings.TrimSpace(s)
	if t == "" {
		return false
	}
	if strings.Contains(t, "${") || strings.Contains(t, "{{") || strings.HasPrefix(t, "$") {
		return true
	}
	if (strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}")) ||
		(strings.HasPrefix(t, "<") && strings.HasSuffix(t, ">")) {
		return true
	}
	return false
}

// isNonSecretIdentifier rejects obvious non-secret string constants such as
// ALL_CAPS_ENV_VAR_NAMES (e.g. WAYPOINT_FORGE_API_KEY_FILE) and lowercase
// hyphenated/snake_case header or error slugs (e.g. x-forwarded-access-token).
func isNonSecretIdentifier(s string) bool {
	if s == "" {
		return false
	}
	allUpperUnderscore := strings.Contains(s, "_")
	allLowerDelim := strings.Contains(s, "-") || strings.Contains(s, "_")
	hasDigit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
		}
		isUpperNum := (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
		if !isUpperNum {
			allUpperUnderscore = false
		}
		isLowerDelim := (c >= 'a' && c <= 'z') || c == '-' || c == '_'
		if !isLowerDelim {
			allLowerDelim = false
		}
	}
	if allUpperUnderscore {
		return true
	}
	if allLowerDelim && !hasDigit {
		return true
	}
	return false
}

func isLocalDevHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	switch h {
	case "localhost", "127.0.0.1", "::1", "[::1]", "host.docker.internal":
		return true
	}
	return false
}

func isLocalDevPassword(pass string) bool {
	switch strings.ToLower(strings.TrimSpace(pass)) {
	case "postgres", "password", "passwd", "secret", "admin", "root", "test", "testing", "dev", "development", "local", "changeme", "default", "waypoint", "123456", "12345678":
		return true
	}
	return false
}

func looksLikePlaceholder(s string) bool {
	low := strings.ToLower(s)
	for _, w := range placeholderWords {
		if strings.Contains(low, w) {
			return true
		}
	}
	// Strip known prefixes before checking for low-diversity repeated characters (e.g. "ghp_xxxxxxxxxxxx...").
	val := s
	for _, pfx := range []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "glpat-", "sk-ant-", "sk-proj-", "sk-svcacct-", "sk-", "sk_live_", "rk_live_", "xoxb-", "xoxp-", "xoxa-", "npm_", "pypi-", "hf_", "AIza"} {
		if strings.HasPrefix(val, pfx) {
			val = strings.TrimPrefix(val, pfx)
			break
		}
	}
	if len(val) >= 12 {
		uniq := make(map[byte]bool, 16)
		for i := 0; i < len(val); i++ {
			uniq[val[i]] = true
		}
		if len(uniq) <= 3 {
			return true
		}
	}
	return false
}

// addedDiffLine is one added line in a unified diff with its file path and new-file line number.
type addedDiffLine struct {
	path string
	line int
	text string
}

// diffHunk holds removed and added lines of one unified diff hunk for hygiene checks.
type diffHunk struct {
	path    string
	newLine int
	removed []string
	added   []addedDiffLine
}

var diffHunkHeaderRE = lazyre.New(`^@@ -\d+(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

func parseDiffHunks(diff string) []diffHunk {
	hunks, _ := splitDiffHunks(diff)
	return hunks
}

// splitDiffHunks parses diff into hunks and also returns the text of each
// added ('+') line it did not take into a hunk: a line past an @@ header's
// +count (audit 2590.2) or in a section with no +++ header (2603.7). A "+++ "
// line is a file header only outside a hunk and right after a "--- " header
// line, as git writes them; a "--- " line inside a hunk is a removed line, so
// a "+++ " after it is an added line too (2603.6, 2649.2). Callers that need
// "which added lines were not scanned" or "every added line" ask this one
// parser, whose hunk state decides what a line is, rather than guessing from
// the line alone.
func splitDiffHunks(diff string) (hunks []diffHunk, stray []string) {
	if diff == "" {
		return nil, nil
	}
	var oldFile, curFile string
	var cur *diffHunk
	var wantDel, wantAdd, lineNo int
	// afterOldHeader: the previous line was a "--- " file header.
	// afterLoneNewHeader: the previous line was a "+++ " line with no "--- "
	// before it, held as stray until an @@ after it shows it was a header.
	afterOldHeader, afterLoneNewHeader := false, false

	flush := func() {
		if cur != nil && cur.path != "" && (len(cur.added) > 0 || len(cur.removed) > 0) {
			hunks = append(hunks, *cur)
		}
		cur = nil
	}

	for _, raw := range strings.Split(diff, "\n") {
		if cur != nil && wantDel+wantAdd > 0 {
			afterOldHeader, afterLoneNewHeader = false, false
			switch {
			case strings.HasPrefix(raw, `\`):
				continue
			case strings.HasPrefix(raw, "-") && wantDel > 0:
				cur.removed = append(cur.removed, raw[1:])
				wantDel--
			case strings.HasPrefix(raw, "+") && wantAdd > 0:
				cur.added = append(cur.added, addedDiffLine{path: curFile, line: lineNo, text: raw[1:]})
				lineNo++
				wantAdd--
			case raw == "" || strings.HasPrefix(raw, " "):
				// "" is a context line whose leading space was stripped
				// (audit 2603.24).
				if wantDel > 0 {
					wantDel--
				}
				if wantAdd > 0 {
					wantAdd--
				}
				lineNo++
			default:
				wantDel, wantAdd = 0, 0
				flush()
				// Fall through to check header on this line.
				goto header
			}
			if wantDel+wantAdd == 0 {
				flush()
			}
			continue
		}
	header:
		isOldHeader, isLoneNewHeader := false, false
		switch {
		case strings.HasPrefix(raw, "diff --git "):
			flush()
			oldFile, curFile = "", ""
		case strings.HasPrefix(raw, "--- "):
			isOldHeader = true
			name := strings.TrimSpace(raw[4:])
			if name == "/dev/null" {
				oldFile = ""
			} else {
				oldFile = cleanDiffPath(strings.TrimPrefix(cleanDiffPath(name), "a/"))
			}
		case strings.HasPrefix(raw, "+++ "):
			if !afterOldHeader {
				// Not a header as git writes one: an added line no hunk
				// took, unless an @@ follows it. It still names the file, as
				// before, so a paste with no "--- " lines keeps its hunks
				// scanned.
				stray = append(stray, raw[1:])
				isLoneNewHeader = true
			}
			name := strings.TrimSpace(raw[4:])
			if name == "/dev/null" {
				// Preserve oldFile so removed lines from deleted files (e.g. deleted test files)
				// are still visible to hygiene checks; deleted files have no added lines.
				curFile = oldFile
			} else {
				curFile = cleanDiffPath(strings.TrimPrefix(cleanDiffPath(name), "b/"))
			}
		case strings.HasPrefix(raw, "@@ "):
			flush()
			if afterLoneNewHeader {
				stray = stray[:len(stray)-1]
			}
			if m := diffHunkHeaderRE.FindStringSubmatch(raw); m != nil && curFile != "" {
				wantDel = parseHunkLen(m[1])
				lineNo = parseHunkLen(m[2])
				wantAdd = parseHunkLen(m[3])
				if wantDel+wantAdd > 0 {
					cur = &diffHunk{path: curFile, newLine: lineNo}
				}
			}
		case strings.HasPrefix(raw, "+"):
			stray = append(stray, raw[1:])
		}
		afterOldHeader, afterLoneNewHeader = isOldHeader, isLoneNewHeader
	}
	flush()
	return hunks, stray
}

// allowSecretMarker on an added line says its value is synthetic or meant to
// be there.
const allowSecretMarker = "wp:allow-secret"

// ScanSecrets reports the potential secrets on a diff's added lines, one per
// line, with the matched values redacted. A value is allowed in a file once
// any added line of that file holding it carries wp:allow-secret, so in a
// commit-by-commit diff a later commit's marker clears the earlier commits
// that added the value unmarked (audit 2467.10). A private key's header says
// nothing of which key it opens, so it is allowed on its own line only.
func ScanSecrets(diff string) []DeterministicFinding {
	hunks := parseDiffHunks(diff)
	type value struct{ path, secret string }
	allowed := map[value]bool{}
	for _, h := range hunks {
		for _, al := range h.added {
			if !strings.Contains(strings.ToLower(al.text), allowSecretMarker) {
				continue
			}
			for _, m := range matchSecrets(al.path, al.text) {
				if m.rule != "private_key" {
					allowed[value{al.path, m.secret}] = true
				}
			}
		}
	}
	var findings []DeterministicFinding
	for _, h := range hunks {
		for _, al := range h.added {
			if strings.Contains(strings.ToLower(al.text), allowSecretMarker) {
				continue
			}
			for _, m := range matchSecrets(al.path, al.text) {
				if allowed[value{al.path, m.secret}] {
					continue
				}
				findings = append(findings, DeterministicFinding{
					Check:   "secrets",
					Path:    al.path,
					Line:    al.line,
					Rule:    m.rule,
					Message: fmt.Sprintf("Potential %s detected at %s:%d ([REDACTED])", m.rule, al.path, al.line),
				})
				break // one finding per added line is enough
			}
		}
	}
	return findings
}

type secretMatch struct{ rule, secret string }

// matchSecrets is every pattern's match on one line of the file at path,
// less placeholders, in the patterns' order.
func matchSecrets(path, line string) []secretMatch {
	isCfg := isConfigOrEnvPath(path)
	var out []secretMatch
	for _, sp := range secretPatterns {
		if sp.mustContain != "" && !strings.Contains(line, sp.mustContain) {
			continue
		}
		if (sp.name == "aws_secret_key_unquoted" || sp.name == "generic_secret_unquoted") && !isCfg {
			continue
		}
		m := sp.re.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		ruleName := sp.name
		switch ruleName {
		case "aws_secret_key_unquoted":
			ruleName = "aws_secret_key"
		case "generic_secret_unquoted":
			ruleName = "generic_secret_literal"
		}
		candidate := m[0]
		if len(m) > 1 && m[1] != "" {
			candidate = m[1]
		}
		if ruleName == "db_url_credentials" {
			pass := m[1]
			host := ""
			if len(m) > 2 {
				host = m[2]
			}
			if isTemplateInterpolation(pass) || looksLikePlaceholder(pass) {
				continue
			}
			if isLocalDevHost(host) && isLocalDevPassword(pass) {
				continue
			}
		} else if ruleName == "generic_secret_literal" {
			if isTemplateInterpolation(candidate) || isNonSecretIdentifier(candidate) || looksLikePlaceholder(candidate) {
				continue
			}
		} else if ruleName != "private_key" {
			if isTemplateInterpolation(candidate) || looksLikePlaceholder(candidate) {
				continue
			}
		}
		out = append(out, secretMatch{rule: ruleName, secret: candidate})
	}
	return out
}

// --- Diff Hygiene Scanner (separate cap from secrets) ---

const maxHygieneFindings = 50

var (
	bareNoLintRE     = lazyre.New(`//\s*nolint(?::[a-zA-Z0-9_,-]+)?\s*$`)
	bareTSIgnoreRE   = lazyre.New(`//\s*@ts-(?:ignore|expect-error)\s*$`)
	bareESLintDisRE  = lazyre.New(`(?://|/\*)\s*eslint-disable(?:-next-line|-line)?\s*(?:\*/)?\s*$`)
	barePyNoqaRE     = lazyre.New(`#\s*(?:noqa|type:\s*ignore)\s*$`)
	skippedTestRE    = lazyre.New(`(?:\b(?:t\.Skip(?:f|Now)?\s*\(|(?:it|test|describe)\.skip\s*\(|(?:xit|xdescribe)\s*\()|@pytest\.mark\.skip\b|#\[ignore\])`)
	debugPrintRE     = lazyre.New(`\b(?:console\.log\s*\(|debugger\s*;|breakpoint\s*\(\)|pdb\.set_trace\s*\(\))`)
	unlinkedTodoRE   = lazyre.New(`(?i)(?://|#|/\*)\s*(?:TODO|FIXME|HACK)\b(.*)$`)
	issueKeyRE       = lazyre.New(`\b[A-Z][A-Z0-9]{1,9}-[0-9]+\b`)
	notImplementedRE = lazyre.New(`panic\(\s*"(?:not implemented|todo|unimplemented)"\s*\)|throw new Error\(\s*['"](?:not implemented|todo)['"]\s*\)`)
	testAssertionRE  = lazyre.New(`\b(?:t\.(?:Error|Errorf|Fatal|Fatalf|Fail|FailNow)\s*\(|assert\.|require\.|expect\s*\(|assertEqual|assertRaises)`)

	// Test-integrity and silent-shortcut rules (WP-2277). Each is meant to be
	// near-zero false positive: simulate.go runs scanDiffHygiene over whole
	// diffs, so a noisy rule here is noisy everywhere.

	// focusedJSRE: a focused JS/TS test (it.only, fit, ...) that makes the runner
	// skip every other test. Group 1 captures the *.only token and group 2
	// captures fit/fdescribe (which must not follow ".", "$" or a word char, so
	// a method call like model.fit(...) is not one). Capturing the token lets
	// insideQuotes inspect the token's own start offset, not a preceding quote.
	focusedJSRE     = lazyre.New(`(?:\b((?:it|test|describe)(?:\.concurrent)?\.only(?:\.(?:each|failing))*\s*(?:\(|` + "`" + `))|(?:^|[^\w.$])((?:fit|fdescribe)(?:\.each)?\s*(?:\(|` + "`" + `)))`)
	focusedJSDeclRE = lazyre.New(`(?:\b(?:function|async|static|public|private|protected|override|abstract|get|set)\s*\*?|\*)\s*$`)
	focusedPyRE     = lazyre.New(`@pytest\.mark\.only\b`)
	// Language-scoped placeholders for code not written yet.
	rsStubRE = lazyre.New(`\b(?:todo|unimplemented)!\s*\(`)
	// commentedAssertRE matches the body of a comment (marker already removed, see
	// commentBody) that begins with an assertion call, i.e. an assertion that was
	// commented out rather than prose that mentions one. A Python-style
	// "assert x == 1" needs a single operand followed by a comparison operator,
	// so "assert that foo(bar) is covered" stays prose.
	commentedAssertRE = lazyre.New(`^(?:assert\s*\(|assert\.\w+\s*\(|assert\s+[\w.\[\]'"]+(?:\([^()]*\))?\s*(?:==|!=|<=|>=|<|>)|expect\(|t\.(?:Error|Errorf|Fatal|Fatalf|Fail|FailNow)\s*\(|require\.\w+\s*\(|(?:self\.)?(?:assertEqual|assertRaises)\s*\()`)
	// removedAssertRE: a removed line that was an assertion (testAssertionRE plus
	// a Python assert statement).
	removedAssertRE = lazyre.New(`^\s*assert\b`)
	// Python: a broad except whose whole body is pass or ..., with no comment.
	pyBroadExceptRE = `except(?:\s+(?:Exception|BaseException)(?:\s+as\s+\w+)?|\s*\(\s*(?:Exception|BaseException)\s*\))?\s*:`
	pyExceptPassRE  = lazyre.New(`^\s*` + pyBroadExceptRE + `\s*(?:pass|\.\.\.)\s*$`)
	pyExceptOpenRE  = lazyre.New(`^\s*` + pyBroadExceptRE + `\s*$`)
	pyBodyPassRE    = lazyre.New(`^\s*(?:pass|\.\.\.)\s*$`)
	// Go: an error check whose block is empty.
	goEmptyErrIfRE = lazyre.New(`^\s*if\s+(?:[^;{}]*;\s*)?err\s*!=\s*nil\s*\{\s*\}\s*$`)
	goErrIfOpenRE  = lazyre.New(`^\s*if\s+(?:[^;{}]*;\s*)?err\s*!=\s*nil\s*\{\s*$`)
	goCloseBraceRE = lazyre.New(`^\s*\}\s*$`)
)

// ScanDiffHygiene reports the diff-hygiene findings (suppressions, skipped or
// focused tests, stubs, silent error swallowing, deleted or commented-out
// assertions, ...) on a unified diff's added and removed lines.
func ScanDiffHygiene(diff string) []DeterministicFinding { return scanDiffHygiene(diff, nil) }

// ScanDiffHygieneRules is ScanDiffHygiene limited to the rules keep accepts.
// A finding of a rejected rule doesn't count toward the findings cap, so a
// diff full of ignored rules (TODOs, debug prints) can't stop the scan before
// a rule the caller wants (WP-2455).
func ScanDiffHygieneRules(diff string, keep func(rule string) bool) []DeterministicFinding {
	return scanDiffHygiene(diff, keep)
}

func isHashCommentFile(file string) bool {
	base := strings.ToLower(path.Base(file))
	if base == "makefile" || strings.HasPrefix(base, "makefile.") || base == "dockerfile" || strings.HasPrefix(base, "dockerfile.") {
		return true
	}
	switch strings.ToLower(path.Ext(base)) {
	case ".py", ".sh", ".rb", ".yaml", ".yml", ".toml", ".pl", ".r":
		return true
	}
	return false
}

// isCommentOnly says a line is nothing but a comment in file's language.
// Go pointer dereferences (*p = x), JS private fields (#priv), and Rust
// attributes (#[derive(...)]) are not treated as comments.
func isCommentOnly(file, line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return false
	}
	if strings.HasPrefix(t, "//") || strings.HasPrefix(t, "/*") || strings.HasPrefix(t, "*/") {
		return true
	}
	if t == "*" || strings.HasPrefix(t, "* ") || strings.HasPrefix(t, "*\t") {
		return true
	}
	if strings.HasPrefix(t, "#") && isHashCommentFile(file) {
		return true
	}
	return false
}

func insideQuoteChars(line string, idx int, quotes string) bool {
	var q byte
	for i := 0; i < idx && i < len(line); i++ {
		c := line[i]
		switch {
		case c == '\\' && q != 0 && q != '`':
			i++
		case q == 0 && strings.IndexByte(quotes, c) >= 0:
			q = c
		case q == c:
			q = 0
		}
	}
	return q != 0
}

// stripLineComment returns line with any unquoted trailing line comment
// starting with prefix (e.g. "//" or "#") removed.
func stripLineComment(line, prefix, quotes string) string {
	var q byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '\\' && q != 0 && q != '`':
			i++
		case q == 0 && strings.IndexByte(quotes, c) >= 0:
			q = c
		case q == c:
			q = 0
		case q == 0 && strings.HasPrefix(line[i:], prefix):
			return line[:i]
		}
	}
	return line
}

// lineCode returns line with any unquoted trailing line comment stripped
// according to file's language.
func lineCode(file, line string) string {
	switch path.Ext(strings.ToLower(file)) {
	case ".py", ".rb", ".sh":
		return stripLineComment(line, "#", `"'`)
	case ".rs":
		return stripLineComment(line, "//", `"`)
	default:
		return stripLineComment(line, "//", "\"'`")
	}
}

// isJSMethodDef says code[openParen:] (starting at '(') closes its parameter
// list on this line and is followed by a method body "{" (optionally after a
// TypeScript return type annotation ": ... {").
func isJSMethodDef(code string, openParen int) bool {
	if openParen < 0 || openParen >= len(code) || code[openParen] != '(' {
		return false
	}
	depth := 0
	var q byte
	closeParen := -1
	for i := openParen; i < len(code); i++ {
		c := code[i]
		switch {
		case c == '\\' && q != 0 && q != '`':
			i++
		case q == 0 && (c == '"' || c == '\'' || c == '`'):
			q = c
		case q == c:
			q = 0
		case q == 0 && c == '(':
			depth++
		case q == 0 && c == ')':
			depth--
			if depth == 0 {
				closeParen = i
			}
		}
		if closeParen >= 0 {
			break
		}
	}
	if closeParen < 0 {
		return false
	}
	rest := strings.TrimSpace(code[closeParen+1:])
	if strings.HasPrefix(rest, "{") {
		return true
	}
	if strings.HasPrefix(rest, ":") {
		return strings.Contains(rest, "{")
	}
	return false
}

// isFocusedTestLine says an added test line focuses the test run: it.only,
// test.only, describe.only, fit, fdescribe in a JS/TS file, or
// @pytest.mark.only in a Python one. Comments, string literals, and JS/TS
// function or method declarations named fit/fdescribe are ignored.
func isFocusedTestLine(file, line string) bool {
	if isCommentOnly(file, line) {
		return false
	}
	switch path.Ext(strings.ToLower(file)) {
	case ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".mts", ".cts":
		code := stripLineComment(line, "//", "\"'`")
		for _, m := range focusedJSRE.FindAllStringSubmatchIndex(code, -1) {
			if m[2] >= 0 {
				if !insideQuoteChars(code, m[2], "\"'`") {
					return true
				}
				continue
			}
			if m[4] >= 0 {
				tokStart := m[4]
				if insideQuoteChars(code, tokStart, "\"'`") {
					continue
				}
				if focusedJSDeclRE.MatchString(code[:tokStart]) {
					continue
				}
				if isJSMethodDef(code, m[1]-1) {
					continue
				}
				return true
			}
		}
		return false
	case ".py":
		code := stripLineComment(line, "#", `"'`)
		for _, loc := range focusedPyRE.FindAllStringIndex(code, -1) {
			if !insideQuoteChars(code, loc[0], `"'`) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// isExtraStubLine says an added non-test line is a Rust unimplemented
// placeholder (todo!/unimplemented! in .rs), ignoring comments and string
// literals.
func isExtraStubLine(file, line string) bool {
	if isCommentOnly(file, line) {
		return false
	}
	if path.Ext(strings.ToLower(file)) != ".rs" {
		return false
	}
	const commentPrefix, quotes = "//", `"`
	code := stripLineComment(line, commentPrefix, quotes)
	for _, loc := range rsStubRE.FindAllStringIndex(code, -1) {
		if !insideQuoteChars(code, loc[0], quotes) {
			return true
		}
	}
	return false
}

func scanDiffHygiene(diff string, keep func(rule string) bool) []DeterministicFinding {
	hunks := parseDiffHunks(diff)
	var findings []DeterministicFinding
	add := func(f DeterministicFinding) bool {
		if keep != nil && !keep(f.Rule) {
			return true
		}
		if len(findings) >= maxHygieneFindings {
			return false
		}
		findings = append(findings, f)
		return true
	}

	type fileAssertDelta struct {
		removed   int
		added     int
		firstLine int
	}
	assertDeltas := make(map[string]*fileAssertDelta)
	var assertOrder []string

	for _, h := range hunks {
		cls := classifyProfileFile(h.path)
		if cls == "doc" || cls == "config" {
			continue
		}
		isTest := cls == "test"

		for _, al := range h.added {
			line := al.text
			switch {
			case bareNoLintRE.MatchString(line) || bareTSIgnoreRE.MatchString(line) || bareESLintDisRE.MatchString(line) || barePyNoqaRE.MatchString(line):
				if !add(DeterministicFinding{
					Check:   "diff_hygiene",
					Path:    al.path,
					Line:    al.line,
					Rule:    "unjustified_suppression",
					Message: fmt.Sprintf("Unjustified linter/type suppression at %s:%d (explain why)", al.path, al.line),
				}) {
					return findings
				}
			case isTest && skippedTestRE.MatchString(line):
				if !add(DeterministicFinding{
					Check:   "diff_hygiene",
					Path:    al.path,
					Line:    al.line,
					Rule:    "skipped_test",
					Message: fmt.Sprintf("Skipped/disabled test added at %s:%d", al.path, al.line),
				}) {
					return findings
				}
			case isTest && isFocusedTestLine(al.path, line):
				if !add(DeterministicFinding{
					Check:   "diff_hygiene",
					Path:    al.path,
					Line:    al.line,
					Rule:    "focused_test",
					Message: fmt.Sprintf("Focused test (.only/fit/fdescribe) added at %s:%d: the runner skips every other test", al.path, al.line),
				}) {
					return findings
				}
			case !isTest && debugPrintRE.MatchString(line):
				if !add(DeterministicFinding{
					Check:   "diff_hygiene",
					Path:    al.path,
					Line:    al.line,
					Rule:    "debug_log",
					Message: fmt.Sprintf("Leftover debug statement at %s:%d", al.path, al.line),
				}) {
					return findings
				}
			case notImplementedRE.MatchString(line):
				if !add(DeterministicFinding{
					Check:   "diff_hygiene",
					Path:    al.path,
					Line:    al.line,
					Rule:    "stub",
					Message: fmt.Sprintf("Unimplemented stub/panic added at %s:%d", al.path, al.line),
				}) {
					return findings
				}
			case !isTest && isExtraStubLine(al.path, line):
				if !add(DeterministicFinding{
					Check:   "diff_hygiene",
					Path:    al.path,
					Line:    al.line,
					Rule:    "stub",
					Message: fmt.Sprintf("Unimplemented stub/panic added at %s:%d", al.path, al.line),
				}) {
					return findings
				}
			default:
				if m := unlinkedTodoRE.FindStringSubmatch(line); m != nil && !issueKeyRE.MatchString(m[1]) {
					if !add(DeterministicFinding{
						Check:   "diff_hygiene",
						Path:    al.path,
						Line:    al.line,
						Rule:    "unlinked_todo",
						Message: fmt.Sprintf("TODO/FIXME/HACK without a linked task key at %s:%d", al.path, al.line),
					}) {
						return findings
					}
				}
			}
		}

		commentedCount := 0
		if isTest {
			if f, n, sub := commentedOutAssertion(h); n > 0 {
				commentedCount = sub
				if !add(f) {
					return findings
				}
			}
		} else {
			for _, f := range silentErrorSwallows(h) {
				if !add(f) {
					return findings
				}
			}
		}

		// Accumulate removed vs added test assertions per file across hunks so
		// moving/refactoring assertions within a test file does not false-positive,
		// while deleting assertions (or deleting an entire test file) is caught.
		// Comment-only lines and trailing comments are ignored so commented-out
		// assertions neither count as replacements nor trigger false deletions.
		// When a hunk comments out some assertions, only subtract the commented-out
		// assertion count from that hunk's removed count so 1 commented-out
		// assertion cannot mask additional deleted assertions in the same hunk.
		if isTest {
			d, ok := assertDeltas[h.path]
			if !ok {
				d = &fileAssertDelta{firstLine: h.newLine}
				assertDeltas[h.path] = d
				assertOrder = append(assertOrder, h.path)
			}
			hunkRemoved := 0
			for _, r := range h.removed {
				if isCommentOnly(h.path, r) {
					continue
				}
				if testAssertionRE.MatchString(lineCode(h.path, r)) {
					hunkRemoved++
				}
			}
			if hunkRemoved > commentedCount {
				d.removed += hunkRemoved - commentedCount
			}
			for _, a := range h.added {
				if isCommentOnly(h.path, a.text) {
					continue
				}
				if testAssertionRE.MatchString(lineCode(h.path, a.text)) {
					d.added++
				}
			}
		}
	}

	for _, p := range assertOrder {
		d := assertDeltas[p]
		if d.removed > 0 && d.added == 0 {
			if !add(DeterministicFinding{
				Check:   "diff_hygiene",
				Path:    p,
				Line:    d.firstLine,
				Rule:    "deleted_assertion",
				Message: fmt.Sprintf("%d test assertion(s) removed without replacement in %s", d.removed, p),
			}) {
				return findings
			}
		}
	}
	return findings
}

// commentedOutAssertion reports a hunk of a test file that removes an
// assertion and adds one or more comments holding an assertion call: the check
// was switched off, not replaced. Returns one finding at the first such comment
// and two counts of commented-out assertion lines added in the hunk: all of
// them, and those whose uncommented form deleted_assertion would have counted
// (testAssertionRE), the only ones that may offset removed lines there.
func commentedOutAssertion(h diffHunk) (DeterministicFinding, int, int) {
	removed := false
	for _, r := range h.removed {
		if isCommentOnly(h.path, r) {
			continue
		}
		code := lineCode(h.path, r)
		if testAssertionRE.MatchString(code) || removedAssertRE.MatchString(code) {
			removed = true
			break
		}
	}
	if !removed {
		return DeterministicFinding{}, 0, 0
	}
	var first DeterministicFinding
	count, offset := 0, 0
	for _, al := range h.added {
		body, ok := commentBody(al.path, al.text)
		if ok && commentedAssertRE.MatchString(body) {
			if testAssertionRE.MatchString(body) {
				offset++
			}
			if count == 0 {
				first = DeterministicFinding{
					Check:   "diff_hygiene",
					Path:    al.path,
					Line:    al.line,
					Rule:    "commented_out_assertion",
					Message: fmt.Sprintf("Assertion commented out at %s:%d instead of fixed or removed", al.path, al.line),
				}
			}
			count++
		}
	}
	return first, count, offset
}

// commentBody returns the text of a comment-only line after its marker: "#" in
// files where isHashCommentFile holds, "//" elsewhere. ok is false when the
// line is not a comment in file's language.
func commentBody(file, line string) (string, bool) {
	t := strings.TrimSpace(line)
	marker := "//"
	if isHashCommentFile(file) {
		marker = "#"
	}
	if !strings.HasPrefix(t, marker) {
		return "", false
	}
	return strings.TrimSpace(strings.TrimLeft(t, marker[:1])), true
}

// silentErrorSwallows reports added lines of a non-test Python or Go file that
// catch an error and do nothing, with no comment saying why: a broad
// "except: pass" (or "except Exception:" with "pass"/"..." on the next added
// line), and Go's empty "if err != nil {}". JS/TS "catch {}" is not reported:
// an intentionally empty catch is common there.
func silentErrorSwallows(h diffHunk) []DeterministicFinding {
	var out []DeterministicFinding
	report := func(al addedDiffLine, what string) {
		out = append(out, DeterministicFinding{
			Check:   "diff_hygiene",
			Path:    al.path,
			Line:    al.line,
			Rule:    "silent_error_swallow",
			Message: fmt.Sprintf("%s at %s:%d swallows the error with no comment saying why", what, al.path, al.line),
		})
	}
	// next is the added line right after i in the new file, if there is one.
	next := func(i int) (addedDiffLine, bool) {
		if i+1 < len(h.added) && h.added[i+1].line == h.added[i].line+1 {
			return h.added[i+1], true
		}
		return addedDiffLine{}, false
	}
	switch path.Ext(strings.ToLower(h.path)) {
	case ".py":
		for i, al := range h.added {
			switch {
			case pyExceptPassRE.MatchString(al.text):
				report(al, "Empty except block")
			case pyExceptOpenRE.MatchString(al.text):
				if n, ok := next(i); ok && pyBodyPassRE.MatchString(n.text) {
					report(al, "Empty except block")
				}
			}
		}
	case ".go":
		for i, al := range h.added {
			switch {
			case goEmptyErrIfRE.MatchString(al.text):
				report(al, "Empty error check")
			case goErrIfOpenRE.MatchString(al.text):
				if n, ok := next(i); ok && goCloseBraceRE.MatchString(n.text) {
					report(al, "Empty error check")
				}
			}
		}
	}
	return out
}

// --- Deterministic Gate Evaluation ---

// EvalDeterministic runs all configured zero-token pre-ship deterministic checks
// against in and returns a complete report with per-check verdicts, warnings,
// and blocking failures.
func EvalDeterministic(cfg Config, in DeterministicInput) DeterministicReport {
	var uiGlobs []string
	if dc, ok := cfg.Deterministic["ui_screenshots"]; ok {
		uiGlobs = dc.UIGlobs
	}
	prof := ClassifyDiff(in.Paths, in.Diff, in.Numstat, uiGlobs)
	if len(in.Domains) > 0 {
		seen := make(map[string]bool, len(prof.Domains)+len(in.Domains))
		for _, d := range prof.Domains {
			seen[d] = true
		}
		for _, d := range in.Domains {
			seen[d] = true
		}
		ordered := make([]string, 0, len(seen))
		for _, d := range AllDomains {
			if seen[d] {
				ordered = append(ordered, d)
			}
		}
		prof.Domains = ordered
	}
	rep := DeterministicReport{Profile: prof}

	modeOf := func(id, def string) string {
		if dc, ok := cfg.Deterministic[id]; ok && dc.Mode != "" {
			return dc.Mode
		}
		return def
	}

	record := func(res DeterministicResult) {
		rep.Results = append(rep.Results, res)
		switch res.Verdict {
		case VerdictWarn:
			if res.Summary != "" {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("[%s] %s", res.Check, res.Summary))
			}
		case VerdictFail:
			rep.Blocked = true
			if res.Summary != "" {
				rep.Failures = append(rep.Failures, fmt.Sprintf("[%s] %s", res.Check, res.Summary))
			}
		}
	}

	// 1. Secrets scanner (default: block)
	record(evalSecretsCheck(modeOf("secrets", ModeBlock), in))

	// 2. Diff hygiene scanner (default: warn)
	record(evalDiffHygieneCheck(modeOf("diff_hygiene", ModeWarn), in))

	// 3. UI screenshots check (default: warn)
	record(evalUIScreenshotsCheck(modeOf("ui_screenshots", ModeWarn), prof, in))

	// 4. Targeted tests check (default: warn)
	record(evalTargetedTestsCheck(modeOf("targeted_tests", ModeWarn), prof, in))

	// 5. Test coverage delta check (default: warn)
	record(evalTestCoverageDeltaCheck(modeOf("test_coverage_delta", ModeWarn), prof))

	// 6. Transcript TDD check (default: warn; skips cleanly when no archived transcript is available)
	record(evalTDDTranscriptCheck(modeOf("tdd_transcript", ModeWarn), prof, in))

	return rep
}

func applyGateMode(check, mode string, findings []DeterministicFinding, summary string, dur time.Duration) DeterministicResult {
	res := DeterministicResult{
		Check:      check,
		Mode:       mode,
		Findings:   findings,
		DurationMS: dur.Milliseconds(),
	}
	if len(findings) == 0 {
		res.Verdict = VerdictPass
		res.Summary = summary
		if res.Summary == "" {
			res.Summary = "clean"
		}
		return res
	}
	res.Summary = summary
	if mode == ModeBlock {
		res.Verdict = VerdictFail
		res.Blocked = true
	} else {
		res.Verdict = VerdictWarn
	}
	return res
}

func evalSecretsCheck(mode string, in DeterministicInput) DeterministicResult {
	if mode == ModeOff {
		return DeterministicResult{Check: "secrets", Mode: mode, Verdict: VerdictSkipped, Summary: "disabled by pipeline config"}
	}
	if strings.TrimSpace(in.Diff) == "" {
		summary := "no diff payload to scan"
		if in.Clipped {
			summary = "diff exceeded 256KiB server payload cap; covered by local pre-push secret scan"
		}
		return DeterministicResult{Check: "secrets", Mode: mode, Verdict: VerdictSkipped, Summary: summary}
	}
	start := time.Now()
	findings := ScanSecrets(in.Diff)
	var summary string
	if len(findings) > 0 {
		summary = fmt.Sprintf("found %d potential secret(s): %s", len(findings), findings[0].Message)
		if len(findings) > 1 {
			summary += fmt.Sprintf(" (+%d more)", len(findings)-1)
		}
	} else {
		summary = "no secrets found"
	}
	return applyGateMode("secrets", mode, findings, summary, time.Since(start))
}

func evalDiffHygieneCheck(mode string, in DeterministicInput) DeterministicResult {
	if mode == ModeOff {
		return DeterministicResult{Check: "diff_hygiene", Mode: mode, Verdict: VerdictSkipped, Summary: "disabled by pipeline config"}
	}
	if strings.TrimSpace(in.Diff) == "" {
		summary := "no diff payload to scan"
		if in.Clipped {
			summary = "diff exceeded 256KiB server payload cap; hygiene scan skipped"
		}
		return DeterministicResult{Check: "diff_hygiene", Mode: mode, Verdict: VerdictSkipped, Summary: summary}
	}
	start := time.Now()
	findings := scanDiffHygiene(in.Diff, nil)
	var summary string
	if len(findings) > 0 {
		summary = fmt.Sprintf("found %d diff hygiene issue(s): %s", len(findings), findings[0].Message)
		if len(findings) > 1 {
			summary += fmt.Sprintf(" (+%d more)", len(findings)-1)
		}
	} else {
		summary = "no diff hygiene issues found"
	}
	return applyGateMode("diff_hygiene", mode, findings, summary, time.Since(start))
}

func evalUIScreenshotsCheck(mode string, prof DiffProfile, in DeterministicInput) DeterministicResult {
	if mode == ModeOff {
		return DeterministicResult{Check: "ui_screenshots", Mode: mode, Verdict: VerdictSkipped, Summary: "disabled by pipeline config"}
	}
	start := time.Now()
	if !prof.RenderedUI {
		return DeterministicResult{Check: "ui_screenshots", Mode: mode, Verdict: VerdictPass, Summary: "no rendered UI files changed", DurationMS: time.Since(start).Milliseconds()}
	}
	if !in.HasLinkedIssue {
		f := []DeterministicFinding{{
			Check:   "ui_screenshots",
			Rule:    "missing_issue_for_ui",
			Message: fmt.Sprintf("Rendered UI files changed (%s) with no linked issue to verify screenshots on", strings.Join(prof.UIFiles[:min(3, len(prof.UIFiles))], ", ")),
		}}
		return applyGateMode("ui_screenshots", mode, f, f[0].Message, time.Since(start))
	}
	verified := 0
	for _, s := range in.Screenshots {
		if !strings.HasPrefix(strings.ToLower(s.ContentType), "image/") {
			continue
		}
		// Only count genuine verification screenshots:
		// 1. Explicit review screenshots (`wp shot`, attachments.review = 1).
		// 2. Images uploaded after work started on the issue (never pre-work bug reports,
		//    even if an agent filed the issue with an image).
		// 3. When no work-start timestamp is recorded, images uploaded clearly after
		//    the issue was created (> 1m after IssueCreatedAt).
		switch {
		case s.Review:
			verified++
		case !in.WorkStartedAt.IsZero():
			if !s.CreatedAt.Before(in.WorkStartedAt) {
				verified++
			}
		case !in.IssueCreatedAt.IsZero():
			if s.CreatedAt.After(in.IssueCreatedAt.Add(time.Minute)) {
				verified++
			}
		case s.Agent != "":
			verified++
		}
	}
	if verified > 0 {
		return DeterministicResult{
			Check:      "ui_screenshots",
			Mode:       mode,
			Verdict:    VerdictPass,
			Summary:    fmt.Sprintf("%d verification screenshot(s) attached to %s", verified, in.IssueKey),
			DurationMS: time.Since(start).Milliseconds(),
		}
	}
	msg := fmt.Sprintf("Rendered UI files changed (%s) but no verification screenshot is attached to %s (attach screenshots with `wp shot` or `wp attach`)",
		strings.Join(prof.UIFiles[:min(3, len(prof.UIFiles))], ", "), in.IssueKey)
	f := []DeterministicFinding{{Check: "ui_screenshots", Path: prof.UIFiles[0], Rule: "missing_ui_screenshot", Message: msg}}
	return applyGateMode("ui_screenshots", mode, f, msg, time.Since(start))
}

func evalTargetedTestsCheck(mode string, prof DiffProfile, in DeterministicInput) DeterministicResult {
	if mode == ModeOff {
		return DeterministicResult{Check: "targeted_tests", Mode: mode, Verdict: VerdictSkipped, Summary: "disabled by pipeline config"}
	}
	start := time.Now()
	if in.TestEvidence == nil && prof.Unknown && !in.HasLinkedIssue {
		return DeterministicResult{Check: "targeted_tests", Mode: mode, Verdict: VerdictSkipped, Summary: "no diff or commit metadata to verify test targeting", DurationMS: time.Since(start).Milliseconds()}
	}
	if !prof.Unknown && len(prof.CodeFiles) == 0 && len(prof.TestFiles) == 0 {
		return DeterministicResult{Check: "targeted_tests", Mode: mode, Verdict: VerdictPass, Summary: "no code or test files changed", DurationMS: time.Since(start).Milliseconds()}
	}
	ev := in.TestEvidence
	if ev == nil || !ev.HasRunOnSHA || ev.Outcome == "" || ev.Outcome == "none" {
		msg := "No test run recorded on the shipped commit (run targeted tests via `wp testsum` or `make check` before shipping)"
		if ev != nil && ev.Line != "" {
			msg = ev.Line
		}
		f := []DeterministicFinding{{Check: "targeted_tests", Rule: "no_test_run", Message: msg}}
		return applyGateMode("targeted_tests", mode, f, msg, time.Since(start))
	}
	if ev.Outcome == "fail" || ev.Failed > 0 {
		msg := "Recorded tests on the shipped commit failed"
		if ev.Line != "" {
			msg = ev.Line
		}
		f := []DeterministicFinding{{Check: "targeted_tests", Rule: "tests_failed", Message: msg}}
		return applyGateMode("targeted_tests", mode, f, msg, time.Since(start))
	}
	if ev.Outcome == "empty" || (ev.Passed == 0 && ev.Units == 0) {
		msg := "Recorded test command on the shipped commit matched 0 tests"
		if ev.Line != "" {
			msg = ev.Line
		}
		f := []DeterministicFinding{{Check: "targeted_tests", Rule: "tests_empty", Message: msg}}
		return applyGateMode("targeted_tests", mode, f, msg, time.Since(start))
	}

	// Verify package/directory targeting when changed Go/JS code dirs and recorded packages are both known.
	if len(prof.CodeFiles) > 0 && len(ev.Packages) > 0 {
		if uncovered := uncoveredChangedDirs(ev.Packages, prof.CodeFiles); len(uncovered) > 0 {
			shown := uncovered
			if len(shown) > 3 {
				shown = shown[:3]
			}
			msg := fmt.Sprintf("Tests passed (%s) but changed code directories were not covered by recorded test packages (%s)",
				ev.Line, strings.Join(shown, ", "))
			f := []DeterministicFinding{{Check: "targeted_tests", Path: prof.CodeFiles[0], Rule: "untargeted_tests", Message: msg}}
			return applyGateMode("targeted_tests", mode, f, msg, time.Since(start))
		}
	}

	summary := ev.Line
	if summary == "" {
		summary = fmt.Sprintf("targeted tests passed (%d passed)", ev.Passed)
	}
	return DeterministicResult{Check: "targeted_tests", Mode: mode, Verdict: VerdictPass, Summary: summary, DurationMS: time.Since(start).Milliseconds()}
}

func changedDirs(files []string, limit int) []string {
	seen := make(map[string]bool)
	var out []string
	for _, f := range files {
		d := path.Dir(f)
		if d == "." {
			d = ""
		}
		if !seen[d] {
			seen[d] = true
			if d == "" {
				out = append(out, ".")
			} else {
				out = append(out, d)
			}
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out
}

func uncoveredChangedDirs(packages, codeFiles []string) []string {
	var normPkgs []string
	for _, rawPkg := range packages {
		if pkg := strings.ToLower(strings.TrimSpace(rawPkg)); pkg != "" {
			normPkgs = append(normPkgs, pkg)
		}
	}
	if len(normPkgs) == 0 {
		return nil
	}
	var goFiles []string
	for _, f := range codeFiles {
		if strings.EqualFold(path.Ext(f), ".go") {
			goFiles = append(goFiles, f)
		}
	}
	if len(goFiles) > 0 {
		// For Go code changes, require EVERY changed Go package directory to be covered
		// by an exact/suffix package match (subpackage pipeline does not cover parent core).
		var uncovered []string
		for _, d := range changedDirs(goFiles, 0) {
			ld := strings.ToLower(d)
			covered := false
			for _, pkg := range normPkgs {
				if ld == "." {
					if pkg == "." || (strings.Count(pkg, "/") <= 2 && !strings.HasPrefix(pkg, "internal/") && !strings.HasPrefix(pkg, "cmd/") && !strings.HasPrefix(pkg, "pkg/")) {
						covered = true
						break
					}
					continue
				}
				if pkg == ld || strings.HasSuffix(pkg, "/"+ld) {
					covered = true
					break
				}
			}
			if !covered {
				uncovered = append(uncovered, d)
			}
		}
		return uncovered
	}
	// Non-Go code: require at least one changed directory to match a recorded package/suite.
	dirs := changedDirs(codeFiles, 0)
	for _, pkg := range normPkgs {
		for _, d := range dirs {
			ld := strings.ToLower(d)
			if ld == "." || pkg == ld || strings.HasSuffix(pkg, "/"+ld) || strings.HasPrefix(ld, pkg+"/") {
				return nil
			}
		}
	}
	return dirs
}

const coverageDeltaLineThreshold = 40

func evalTestCoverageDeltaCheck(mode string, prof DiffProfile) DeterministicResult {
	if mode == ModeOff {
		return DeterministicResult{Check: "test_coverage_delta", Mode: mode, Verdict: VerdictSkipped, Summary: "disabled by pipeline config"}
	}
	start := time.Now()
	if prof.Unknown || len(prof.CodeFiles) == 0 {
		return DeterministicResult{Check: "test_coverage_delta", Mode: mode, Verdict: VerdictPass, Summary: "no production code files changed", DurationMS: time.Since(start).Milliseconds()}
	}
	if len(prof.TestFiles) > 0 {
		return DeterministicResult{
			Check:      "test_coverage_delta",
			Mode:       mode,
			Verdict:    VerdictPass,
			Summary:    fmt.Sprintf("%d test file(s) changed alongside %d code file(s)", len(prof.TestFiles), len(prof.CodeFiles)),
			DurationMS: time.Since(start).Milliseconds(),
		}
	}
	if len(prof.NewCodeFiles) > 0 {
		msg := fmt.Sprintf("Added %d new production code file(s) (%s) without any test file changes",
			len(prof.NewCodeFiles), strings.Join(prof.NewCodeFiles[:min(3, len(prof.NewCodeFiles))], ", "))
		f := []DeterministicFinding{{Check: "test_coverage_delta", Path: prof.NewCodeFiles[0], Rule: "new_code_without_tests", Message: msg}}
		return applyGateMode("test_coverage_delta", mode, f, msg, time.Since(start))
	}
	if prof.AddedCodeLines >= coverageDeltaLineThreshold {
		msg := fmt.Sprintf("Added %d production code lines across %d file(s) without any test file changes",
			prof.AddedCodeLines, len(prof.CodeFiles))
		f := []DeterministicFinding{{Check: "test_coverage_delta", Path: prof.CodeFiles[0], Rule: "code_delta_without_tests", Message: msg}}
		return applyGateMode("test_coverage_delta", mode, f, msg, time.Since(start))
	}
	return DeterministicResult{
		Check:      "test_coverage_delta",
		Mode:       mode,
		Verdict:    VerdictPass,
		Summary:    fmt.Sprintf("small code change (%d added lines)", prof.AddedCodeLines),
		DurationMS: time.Since(start).Milliseconds(),
	}
}

// evalTDDTranscriptCheck is advisory: its verdict rests on a heuristic
// reading of one session's transcript, so block mode warns rather than fail
// a ship (WP-1936). The cross-family transcript review raises missing TDD as
// an adversarial-review finding, where it is fixed or answered.
func evalTDDTranscriptCheck(mode string, prof DiffProfile, in DeterministicInput) DeterministicResult {
	if mode == ModeOff {
		return DeterministicResult{Check: "tdd_transcript", Mode: mode, Verdict: VerdictSkipped, Summary: "disabled by pipeline config"}
	}
	if mode == ModeBlock {
		mode = ModeWarn
	}
	start := time.Now()
	if !prof.Unknown && len(prof.CodeFiles) == 0 {
		return DeterministicResult{
			Check:      "tdd_transcript",
			Mode:       mode,
			Verdict:    VerdictPass,
			Summary:    "no production code files changed",
			DurationMS: time.Since(start).Milliseconds(),
		}
	}
	snap := in.TranscriptTDD
	if snap == nil || !snap.HasTranscript || snap.Status == "" || snap.Status == "unavailable" {
		reason := "no archived session transcript available"
		if snap != nil && snap.HasTranscript && snap.Summary != "" {
			// A transcript that can't be judged says why (audit 3949.1).
			reason = snap.Summary
		}
		return DeterministicResult{
			Check:      "tdd_transcript",
			Mode:       mode,
			Verdict:    VerdictSkipped,
			Summary:    reason,
			DurationMS: time.Since(start).Milliseconds(),
		}
	}
	switch snap.Status {
	case "no_code_changes":
		if len(prof.CodeFiles) > 0 {
			return DeterministicResult{
				Check:      "tdd_transcript",
				Mode:       mode,
				Verdict:    VerdictSkipped,
				Summary:    "production code changed outside observed transcript window",
				DurationMS: time.Since(start).Milliseconds(),
			}
		}
		return DeterministicResult{
			Check:      "tdd_transcript",
			Mode:       mode,
			Verdict:    VerdictPass,
			Summary:    "no production code edits observed in transcript",
			DurationMS: time.Since(start).Milliseconds(),
		}
	case "verified_tdd":
		summary := snap.Summary
		if summary == "" {
			summary = fmt.Sprintf("red-before-green TDD observed (%d failed, %d passed test runs)", snap.FailedTestRuns, snap.PassedTestRuns)
		}
		return DeterministicResult{
			Check:      "tdd_transcript",
			Mode:       mode,
			Verdict:    VerdictPass,
			Summary:    summary,
			DurationMS: time.Since(start).Milliseconds(),
		}
	case "no_tests_run":
		msg := snap.Summary
		if msg == "" {
			msg = "Production code was edited with no test execution observed in the session transcript"
		}
		target := ""
		if len(snap.CodeFiles) > 0 {
			target = snap.CodeFiles[0]
		} else if len(prof.CodeFiles) > 0 {
			target = prof.CodeFiles[0]
		}
		f := []DeterministicFinding{{Check: "tdd_transcript", Path: target, Rule: "no_tests_in_transcript", Message: msg}}
		return applyGateMode("tdd_transcript", mode, f, msg, time.Since(start))
	default: // no_red_phase
		msg := snap.Summary
		if msg == "" {
			msg = "No failing test run (red phase) observed in the session transcript before tests passed; verify tests fail without the fix"
		}
		if snap.ConsideredFailureMode {
			msg += " (failure modes were considered in reasoning, but no red-before-green test run was observed)"
		}
		target := ""
		if len(snap.CodeFiles) > 0 {
			target = snap.CodeFiles[0]
		} else if len(prof.CodeFiles) > 0 {
			target = prof.CodeFiles[0]
		}
		f := []DeterministicFinding{{Check: "tdd_transcript", Path: target, Rule: "no_red_before_green", Message: msg}}
		return applyGateMode("tdd_transcript", mode, f, msg, time.Since(start))
	}
}
