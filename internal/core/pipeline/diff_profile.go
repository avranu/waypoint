package pipeline

import (
	"path"
	"slices"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// The 8 WP-2064 test taxonomy domains.
const (
	DomainDataPersistence   = "data_persistence"
	DomainAPISecurity       = "api_security"
	DomainFailureResilience = "failure_resilience"
	DomainConcurrency       = "concurrency"
	DomainJobsWorkflows     = "jobs_workflows"
	DomainFrontendUI        = "frontend_ui"
	DomainConfigOps         = "config_ops"
	DomainParsersTransforms = "parsers_transforms"
)

// AllDomains lists all 8 WP-2064 domains in canonical display order.
var AllDomains = []string{
	DomainDataPersistence,
	DomainAPISecurity,
	DomainFailureResilience,
	DomainConcurrency,
	DomainJobsWorkflows,
	DomainFrontendUI,
	DomainConfigOps,
	DomainParsersTransforms,
}

// DiffFile describes one changed file parsed from git numstat and/or unified diff.
type DiffFile struct {
	Path      string `json:"path"`
	Added     int    `json:"added"`
	Deleted   int    `json:"deleted"`
	IsNew     bool   `json:"is_new,omitempty"`
	IsDeleted bool   `json:"is_deleted,omitempty"`
	Binary    bool   `json:"binary,omitempty"`
}

// DiffProfile summarizes a change's diff type, file categories, and WP-2064
// domains so deterministic gates, diff-type check gating, and test checklists
// share one deterministic classifier.
type DiffProfile struct {
	DiffType       string     `json:"diff_type"`
	Unknown        bool       `json:"unknown,omitempty"`
	Files          []DiffFile `json:"files,omitempty"`
	CodeFiles      []string   `json:"code_files,omitempty"`
	TestFiles      []string   `json:"test_files,omitempty"`
	DocFiles       []string   `json:"doc_files,omitempty"`
	ConfigFiles    []string   `json:"config_files,omitempty"`
	OtherFiles     []string   `json:"other_files,omitempty"`
	UIFiles        []string   `json:"ui_files,omitempty"`
	NewCodeFiles   []string   `json:"new_code_files,omitempty"`
	AddedCodeLines int        `json:"added_code_lines,omitempty"`
	RenderedUI     bool       `json:"rendered_ui,omitempty"`
	Domains        []string   `json:"domains,omitempty"`
}

// HasDomain reports whether the change touches domain d.
func (p DiffProfile) HasDomain(d string) bool {
	return slices.Contains(p.Domains, d)
}

var (
	codeFileExts = map[string]bool{
		"go": true, "js": true, "jsx": true, "ts": true, "tsx": true, "mjs": true, "cjs": true,
		"py": true, "rb": true, "sh": true, "bash": true, "zsh": true, "pl": true,
		"java": true, "c": true, "h": true, "cpp": true, "cc": true, "hpp": true,
		"rs": true, "swift": true, "kt": true, "cs": true, "scala": true, "php": true,
		"css": true, "scss": true, "html": true, "vue": true, "svelte": true, "sql": true,
	}
	renderedUIExts = map[string]bool{
		"tsx": true, "jsx": true, "css": true, "scss": true, "html": true, "vue": true, "svelte": true,
	}
	configFileExts = map[string]bool{
		"json": true, "yaml": true, "yml": true, "toml": true, "ini": true, "env": true,
		"tf": true, "hcl": true, "nix": true, "conf": true, "cfg": true,
		"lock": true, "lockb": true,
	}
	docFileExts = map[string]bool{
		"md": true, "mdx": true, "rst": true, "adoc": true, "txt": true,
	}
	docExcludedNames = map[string]bool{
		"agents.md": true, "agent.md": true, "claude.md": true, "gemini.md": true, "codex.md": true,
		"skill.md": true, "copilot-instructions.md": true, "review.md": true,
		"requirements.txt": true, "constraints.txt": true,
	}
	docExcludedDirs = map[string]bool{
		".claude": true, ".cursor": true, ".github": true, ".forgejo": true,
		"agents": true, "skills": true, "prompts": true, "plugins": true, "kit": true,
		"internal": true, "cmd": true, "src": true, "pkg": true, "lib": true, "app": true,
	}
	docNamedBase = map[string]bool{"readme": true, "changelog": true, "contributing": true, "license": true}
)

var (
	dataPathRE   = lazyre.New(`(?i)(^|/)(migrations?|db|sql|store|stores|repo|repos|repository|model|models|cache|schema|storage|sqlite|postgres|mysql)(/|$)|\.sql$`)
	dataDiffRE   = lazyre.New(`(?i)\b(CREATE\s+TABLE|ALTER\s+TABLE|DROP\s+TABLE|SELECT\s+.+\s+FROM|INSERT\s+INTO|UPDATE\s+\w+\s+SET|DELETE\s+FROM|BEGIN\s+TRANSACTION|ExecContext|QueryRowContext|QueryContext)\b`)
	apiPathRE    = lazyre.New(`(?i)(^|/)(api|http|handlers?|routes?|router|auth|oauth|login|token|secret|perm|permissions?|acl|crypto|security|webhook|middleware|cors|csrf|sandbox|rbac|session)(/|_|\.)`)
	apiDiffRE    = lazyre.New(`(?i)(http\.Handle|HandleFunc|Authorization|RequireHuman|RequirePersonDirect|RequireOwner|RequireRead|ErrForbidden|ErrUnauthorized|StatusUnauthorized|StatusForbidden|hmac\.|subtle\.ConstantTimeCompare)`)
	resilPathRE  = lazyre.New(`(?i)(^|/)(client|forge|gateway|retry|backoff|timeout|circuit|fallback|webhook|http|transport|dial|net|relay|proxy)(/|_|\.)`)
	resilDiffRE  = lazyre.New(`(?i)(context\.WithTimeout|context\.WithDeadline|backoff|retry|Retry|deadline|ErrDeadlineExceeded|http\.Client|Do\(|timeout|Timeout)`)
	concPathRE   = lazyre.New(`(?i)(^|/)(lock|mutex|worker|pool|parallel|concurrent|queue|broker|hub|dispatch|stream|sse|broadcast|channel)(/|_|\.)`)
	concDiffRE   = lazyre.New(`(sync\.Mutex|sync\.RWMutex|sync\.WaitGroup|sync\.Once|atomic\.|errgroup\.|\bgo\s+func\b|make\(chan\b|<-\s*[a-zA-Z_])`)
	jobsPathRE   = lazyre.New(`(?i)(^|/)(runner|jobs?|cron|schedul\w*|workflow|automation|autopilot|babysit|pipeline|queue|sweep|worker|dispatch)(/|_|\.)`)
	jobsDiffRE   = lazyre.New(`(?i)(runner_jobs|registerAction|StepCtx|automation|schedule|cron|autopilot|babysit|workflow)`)
	uiPathRE     = lazyre.New(`(?i)(^|/)(web/src|frontend|components?|pages?|views?|ui|styles?)(/|$)|\.(tsx|jsx|vue|svelte|css|scss|html)$`)
	opsPathRE    = lazyre.New(`(?i)(^|/)(makefile|dockerfile|docker-compose|\.github|\.forgejo|deploy|infra|k8s|helm|terraform|config|metrics|health|prom|obs|telemetry|env|flags?)(/|\.|$)|(go\.mod|go\.sum|package\.json|tsconfig\.json)$`)
	opsDiffRE    = lazyre.New(`(?i)(prometheus\.|NewCounter|NewHistogram|NewGauge|os\.Getenv|flag\.|healthz|readyz|/metrics)`)
	parserPathRE = lazyre.New(`(?i)(^|/)(parse|parser|lex|lexer|codec|encode|decode|serial|format|diff|udiff|template|markdown|render|regex|glob|normalize|clean|merge|import|export|sanitize|escape|transform|schema|json|yaml|toml|csv|xml)(/|_|\.)`)
	parserDiffRE = lazyre.New(`(json\.Unmarshal|json\.NewDecoder|yaml\.Unmarshal|regexp\.|lazyre\.New|template\.New|strconv\.Parse|DisallowUnknownFields)`)
)

// ParseNumstat parses `git diff --no-renames --numstat` output into DiffFiles.
func ParseNumstat(numstat string) []DiffFile {
	if strings.TrimSpace(numstat) == "" {
		return nil
	}
	var out []DiffFile
	for _, line := range strings.Split(strings.TrimSpace(numstat), "\n") {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		p := cleanDiffPath(parts[2])
		if p == "" {
			continue
		}
		df := DiffFile{Path: p}
		if parts[0] == "-" || parts[1] == "-" {
			df.Binary = true
		} else {
			df.Added, _ = strconv.Atoi(strings.TrimSpace(parts[0]))
			df.Deleted, _ = strconv.Atoi(strings.TrimSpace(parts[1]))
		}
		out = append(out, df)
	}
	return out
}

// ParseDiffFiles extracts file paths and IsNew/IsDeleted metadata from a
// unified diff, merging into any files already discovered from numstat. Each
// +/- hunk line counts into Added/Deleted for a file numstat did not already
// count, so a caller with a diff and no numstat (the simulator, or an
// automation that renders only the diff) sees the same counts numstat would
// give rather than 0, which let the coverage-delta gate pass on missing data.
func ParseDiffFiles(diff string, existing []DiffFile) []DiffFile {
	byPath := make(map[string]int, len(existing))
	fromNumstat := make(map[string]bool, len(existing))
	out := slices.Clone(existing)
	for i, f := range out {
		byPath[f.Path] = i
		fromNumstat[f.Path] = true
	}
	ensure := func(p string) *DiffFile {
		if idx, ok := byPath[p]; ok {
			return &out[idx]
		}
		byPath[p] = len(out)
		out = append(out, DiffFile{Path: p})
		return &out[len(out)-1]
	}

	var curPath string
	var prevWasDevNull bool
	var inHunk bool
	var wantDel, wantAdd int
	hunkRE := lazyre.New(`^@@ -\d+(?:,(\d+))? \+\d+(?:,(\d+))? @@`)

	for _, line := range strings.Split(diff, "\n") {
		if inHunk && wantDel+wantAdd > 0 {
			switch {
			case strings.HasPrefix(line, `\`):
			// An empty line is a context line whose leading space an editor
			// stripped; it must not end the hunk (audit 2603.24).
			case line == "" || strings.HasPrefix(line, " "):
				if wantDel > 0 {
					wantDel--
				}
				if wantAdd > 0 {
					wantAdd--
				}
			case strings.HasPrefix(line, "-") && wantDel > 0:
				wantDel--
				if curPath != "" && !fromNumstat[curPath] {
					ensure(curPath).Deleted++
				}
			case strings.HasPrefix(line, "+") && wantAdd > 0:
				wantAdd--
				if curPath != "" && !fromNumstat[curPath] {
					ensure(curPath).Added++
				}
			default:
				wantDel, wantAdd = 0, 0
				inHunk = false
				goto header
			}
			if wantDel+wantAdd == 0 {
				inHunk = false
			}
			continue
		}
	header:
		switch {
		case strings.HasPrefix(line, "diff --git "):
			curPath = ""
			prevWasDevNull = false
			inHunk = false
		case strings.HasPrefix(line, "new file mode "):
			prevWasDevNull = true
		case strings.HasPrefix(line, "--- "):
			name := strings.TrimSpace(line[4:])
			if name == "/dev/null" {
				prevWasDevNull = true
			} else {
				curPath = cleanDiffPath(strings.TrimPrefix(cleanDiffPath(name), "a/"))
			}
		case strings.HasPrefix(line, "+++ "):
			name := strings.TrimSpace(line[4:])
			if name == "/dev/null" {
				if curPath != "" {
					ensure(curPath).IsDeleted = true
				}
			} else {
				curPath = cleanDiffPath(strings.TrimPrefix(cleanDiffPath(name), "b/"))
				if curPath != "" {
					df := ensure(curPath)
					if prevWasDevNull {
						df.IsNew = true
					}
				}
			}
		case strings.HasPrefix(line, "@@ "):
			if m := hunkRE.FindStringSubmatch(line); m != nil {
				wantDel = parseHunkLen(m[1])
				wantAdd = parseHunkLen(m[2])
				inHunk = wantDel+wantAdd > 0
			}
		}
	}
	return out
}

func parseHunkLen(s string) int {
	if s == "" {
		return 1
	}
	n, _ := strconv.Atoi(s)
	return n
}

func cleanDiffPath(p string) string {
	p = strings.TrimSpace(p)
	if i := strings.IndexByte(p, '\t'); i >= 0 {
		p = p[:i]
	}
	p = strings.Trim(p, `"`)
	p = strings.TrimPrefix(p, "./")
	return p
}

// ClassifyDiff deterministically classifies changed files and diff content into
// a DiffProfile (diff type, rendered UI flag, and all 8 WP-2064 domains).
func ClassifyDiff(paths []string, diff, numstat string, uiGlobs []string) DiffProfile {
	files := ParseNumstat(numstat)
	files = ParseDiffFiles(diff, files)
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		seen[f.Path] = true
	}
	for _, p := range paths {
		p = cleanDiffPath(p)
		if p != "" && !seen[p] {
			seen[p] = true
			files = append(files, DiffFile{Path: p})
		}
	}
	if len(files) == 0 {
		return DiffProfile{
			DiffType: DiffCode,
			Unknown:  true,
		}
	}

	prof := DiffProfile{Files: files}
	domains := make(map[string]bool)
	nDeletedCode := 0
	nDeletedTest := 0

	for _, f := range files {
		cls := classifyProfileFile(f.Path)
		switch cls {
		case "doc":
			prof.DocFiles = append(prof.DocFiles, f.Path)
		case "test":
			if f.IsDeleted {
				nDeletedTest++
			} else {
				prof.TestFiles = append(prof.TestFiles, f.Path)
			}
		case "config":
			prof.ConfigFiles = append(prof.ConfigFiles, f.Path)
		case "other":
			prof.OtherFiles = append(prof.OtherFiles, f.Path)
		default:
			if f.IsDeleted {
				nDeletedCode++
			} else {
				prof.CodeFiles = append(prof.CodeFiles, f.Path)
				prof.AddedCodeLines += f.Added
				if f.IsNew {
					prof.NewCodeFiles = append(prof.NewCodeFiles, f.Path)
				}
			}
		}

		isUI := isRenderedUIPath(f.Path, uiGlobs)
		if isUI {
			prof.RenderedUI = true
			prof.UIFiles = append(prof.UIFiles, f.Path)
		}

		// Domain detection from file paths (non-doc files).
		if cls != "doc" {
			lower := strings.ToLower(f.Path)
			base := path.Base(lower)
			ext := strings.TrimPrefix(path.Ext(lower), ".")
			if isLockfilePath(lower, base, ext) {
				domains[DomainConfigOps] = true
			} else {
				if dataPathRE.MatchString(f.Path) {
					domains[DomainDataPersistence] = true
				}
				if apiPathRE.MatchString(f.Path) {
					domains[DomainAPISecurity] = true
				}
				if resilPathRE.MatchString(f.Path) {
					domains[DomainFailureResilience] = true
				}
				if concPathRE.MatchString(f.Path) {
					domains[DomainConcurrency] = true
				}
				if jobsPathRE.MatchString(f.Path) {
					domains[DomainJobsWorkflows] = true
				}
				if uiPathRE.MatchString(f.Path) || isUI {
					domains[DomainFrontendUI] = true
				}
				if opsPathRE.MatchString(f.Path) || cls == "config" {
					domains[DomainConfigOps] = true
				}
				if parserPathRE.MatchString(f.Path) {
					domains[DomainParsersTransforms] = true
				}
			}
		}
	}

	// Domain detection from added diff lines (only when non-doc files exist).
	if diff != "" && len(prof.DocFiles) < len(files) {
		// Every added line, in a hunk or not, but no file header: the hunk
		// parser tells an added "++ x" line from a "+++ " header (2649.2).
		var addedBuf strings.Builder
		hunks, stray := splitDiffHunks(diff)
		for _, h := range hunks {
			for _, al := range h.added {
				addedBuf.WriteString(al.text)
				addedBuf.WriteByte('\n')
			}
		}
		for _, text := range stray {
			addedBuf.WriteString(text)
			addedBuf.WriteByte('\n')
		}
		added := addedBuf.String()
		if dataDiffRE.MatchString(added) {
			domains[DomainDataPersistence] = true
		}
		if apiDiffRE.MatchString(added) {
			domains[DomainAPISecurity] = true
		}
		if resilDiffRE.MatchString(added) {
			domains[DomainFailureResilience] = true
		}
		if concDiffRE.MatchString(added) {
			domains[DomainConcurrency] = true
		}
		if jobsDiffRE.MatchString(added) {
			domains[DomainJobsWorkflows] = true
		}
		if opsDiffRE.MatchString(added) {
			domains[DomainConfigOps] = true
		}
		if parserDiffRE.MatchString(added) {
			domains[DomainParsersTransforms] = true
		}
	}

	for _, d := range AllDomains {
		if domains[d] {
			prof.Domains = append(prof.Domains, d)
		}
	}

	// Determine DiffType. Any unrecognized non-doc file ("other", e.g. .proto,
	// .lua, AGENTS.md, prompts, extensionless scripts) prevents classifying a
	// change as docs_only, config_only, or tests_only so code checks are never
	// wrongly gated off (M2).
	nCode := len(prof.CodeFiles) + nDeletedCode
	nTest := len(prof.TestFiles) + nDeletedTest
	nDoc := len(prof.DocFiles)
	nCfg := len(prof.ConfigFiles)
	nOther := len(prof.OtherFiles)
	switch {
	case nDoc == len(files):
		prof.DiffType = DiffDocsOnly
	case nOther > 0:
		prof.DiffType = DiffMixed
	case nCfg > 0 && nCode == 0 && nTest == 0 && nDoc == 0:
		prof.DiffType = DiffConfigOnly
	case nTest > 0 && nCode == 0 && nCfg == 0 && nDoc == 0:
		prof.DiffType = DiffTestsOnly
	case nCode > 0 && nDoc == 0 && nCfg == 0:
		prof.DiffType = DiffCode
	default:
		prof.DiffType = DiffMixed
	}
	return prof
}

func classifyProfileFile(p string) string {
	lower := strings.ToLower(p)
	base := path.Base(lower)
	ext := strings.TrimPrefix(path.Ext(lower), ".")
	segs := strings.Split(lower, "/")
	dirs := segs[:len(segs)-1]

	inDir := func(names ...string) bool {
		for _, d := range dirs {
			for _, n := range names {
				if d == n {
					return true
				}
			}
		}
		return false
	}

	if docFileExts[ext] {
		excluded := docExcludedNames[base]
		for _, d := range dirs {
			if docExcludedDirs[d] {
				excluded = true
				break
			}
		}
		named := ext != "txt" && docNamedBase[strings.TrimSuffix(base, "."+ext)]
		if !excluded && (named || inDir("docs", "doc")) {
			return "doc"
		}
	}
	if isTestFilePath(lower, base, ext, dirs) {
		return "test"
	}
	if codeFileExts[ext] {
		return "code"
	}
	if configFileExts[ext] || base == "makefile" || base == "dockerfile" || strings.HasPrefix(base, "dockerfile.") ||
		base == "go.mod" || base == "go.sum" || base == "go.work" || base == "go.work.sum" ||
		base == "package.resolved" || strings.HasPrefix(base, ".env") {
		return "config"
	}
	return "other"
}

func isLockfilePath(lower, base, ext string) bool {
	return ext == "lock" || ext == "lockb" ||
		base == "go.sum" || base == "go.work.sum" ||
		base == "package.resolved" || base == "package-lock.json" ||
		base == "npm-shrinkwrap.json" || base == "pnpm-lock.yaml"
}

func isTestFilePath(lower, base, ext string, dirs []string) bool {
	if ext == "snap" ||
		strings.HasSuffix(base, "_test.go") ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") ||
		(strings.HasPrefix(base, "test_") && ext == "py") ||
		strings.HasSuffix(base, "_test.py") ||
		strings.HasSuffix(base, "_test.rs") ||
		strings.HasSuffix(base, "_test.ts") ||
		strings.HasSuffix(base, "_test.tsx") {
		return true
	}
	for _, d := range dirs {
		if d == "e2e" || d == "tests" || d == "__tests__" || d == "testdata" {
			return true
		}
	}
	return false
}

// isRenderedUIPath reports whether p is a rendered UI asset/component (never a
// test file, type definition, or story file). When custom uiGlobs are supplied,
// they replace the built-in rendered UI extension rules for that scope.
func isRenderedUIPath(p string, customGlobs []string) bool {
	lower := strings.ToLower(p)
	base := path.Base(lower)
	ext := strings.TrimPrefix(path.Ext(lower), ".")
	segs := strings.Split(lower, "/")
	dirs := segs[:len(segs)-1]

	if isTestFilePath(lower, base, ext, dirs) || strings.HasSuffix(base, ".d.ts") || strings.Contains(base, ".stories.") {
		return false
	}
	if len(customGlobs) > 0 {
		for _, g := range customGlobs {
			if matchPathGlob(g, p) {
				return true
			}
		}
		return false
	}
	return renderedUIExts[ext]
}

// matchPathGlob supports standard `*`, `?`, and `**` path globbing over forward-slash paths.
func matchPathGlob(pattern, target string) bool {
	pattern = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(pattern, "./")))
	target = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(target, "./")))
	if pattern == "" || target == "" {
		return false
	}
	pSegs := strings.Split(pattern, "/")
	tSegs := strings.Split(target, "/")
	return matchSegs(pSegs, tSegs)
}

// segMatch matches one glob segment; a test counts its calls to show
// matchSegs's work is bounded by |p|*|t| (audit 2603.32).
var segMatch = path.Match

// matchSegs matches pattern segments p against target segments t in O(|p|*|t|)
// time using bottom-up dynamic programming so pathological `**` globs never
// backtrack exponentially.
func matchSegs(p, t []string) bool {
	m, n := len(p), len(t)
	dp := make([]bool, n+1)
	dp[0] = true
	for i := 0; i < m; i++ {
		if p[i] == "**" {
			for j := 1; j <= n; j++ {
				if dp[j-1] {
					dp[j] = true
				}
			}
			continue
		}
		next := make([]bool, n+1)
		for j := 1; j <= n; j++ {
			if !dp[j-1] {
				continue
			}
			if ok, err := segMatch(p[i], t[j-1]); err == nil && ok {
				next[j] = true
			}
		}
		dp = next
	}
	return dp[n]
}
