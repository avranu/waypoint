// Package prchurn implements deterministic, zero-LLM detection of PR review
// whack-a-mole churn and regex-on-prose heuristic churn (WP-2232, WP-ADR170).
// It imports only the Go standard library and internal/lazyre, never package core.
package prchurn

import (
	stdcmp "cmp"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Default churn detection thresholds (WP-ADR170, WP-2392).
const (
	DefaultFileChurnRounds      = 4
	DefaultHunkChurnRounds      = 3
	DefaultHunkHalfWindow       = 30
	DefaultPushChurnRounds      = 10
	DefaultHeuristicChurnRounds = 2
	// DefaultPrePRLoopRounds is the pre-PR review round count at which early
	// architectural diagnosis and cross-family escalation trigger (well before
	// the 25-round emergency failsafe cap).
	DefaultPrePRLoopRounds = 4
	// DefaultRecurringClassRounds is the number of distinct review rounds
	// raising the same defect class before recurring_class churn trips in
	// pre-PR loops.
	DefaultRecurringClassRounds = 3
)

// SignalKind identifies which deterministic churn detector tripped.
type SignalKind string

const (
	SignalFileChurn      SignalKind = "file_churn"
	SignalHunkChurn      SignalKind = "hunk_churn"
	SignalPushChurn      SignalKind = "push_churn"
	SignalHeuristicChurn SignalKind = "heuristic-churn"
	SignalRecurringClass SignalKind = "recurring_class"
	SignalRoundLoop      SignalKind = "round_loop"
)

// Thresholds configures Layer 1 churn detection; zero fields take defaults
// (except optional pre-PR thresholds RoundLoopRounds, RecurringClassRounds,
// and DetectTextHeuristicChurn, which stay off unless requested via
// PrePRThresholds).
type Thresholds struct {
	FileChurnRounds          int
	HunkChurnRounds          int
	HunkHalfWindow           int
	PushChurnRounds          int
	HeuristicChurnRounds     int
	RoundLoopRounds          int
	RecurringClassRounds     int
	DetectTextHeuristicChurn bool
}

// DefaultThresholds returns the ADR170 defaults for pull requests.
func DefaultThresholds() Thresholds {
	return Thresholds{
		FileChurnRounds:      DefaultFileChurnRounds,
		HunkChurnRounds:      DefaultHunkChurnRounds,
		HunkHalfWindow:       DefaultHunkHalfWindow,
		PushChurnRounds:      DefaultPushChurnRounds,
		HeuristicChurnRounds: DefaultHeuristicChurnRounds,
	}
}

// PrePRThresholds returns deterministic churn thresholds for pre-PR review
// loops (WP-2392): combines ADR170's file/hunk/regex churn with early round-4+
// loop detection, recurring finding class detection, and text-based heuristic
// churn detection (for pre-PR loops that have no stored PR push diffs yet).
func PrePRThresholds() Thresholds {
	t := DefaultThresholds()
	t.RoundLoopRounds = DefaultPrePRLoopRounds
	t.RecurringClassRounds = DefaultRecurringClassRounds
	t.DetectTextHeuristicChurn = true
	return t
}

func (t Thresholds) withDefaults() Thresholds {
	d := DefaultThresholds()
	if t.FileChurnRounds <= 0 {
		t.FileChurnRounds = d.FileChurnRounds
	}
	if t.HunkChurnRounds <= 0 {
		t.HunkChurnRounds = d.HunkChurnRounds
	}
	if t.HunkHalfWindow <= 0 {
		t.HunkHalfWindow = d.HunkHalfWindow
	}
	if t.PushChurnRounds <= 0 {
		t.PushChurnRounds = d.PushChurnRounds
	}
	if t.HeuristicChurnRounds <= 0 {
		t.HeuristicChurnRounds = d.HeuristicChurnRounds
	}
	return t
}

// Finding is one normalized review comment, bot finding, or code audit finding.
type Finding struct {
	ID       string    `json:"id,omitempty"`
	Source   string    `json:"source,omitempty"` // review_comment, bot_finding, audit_finding
	RoundKey string    `json:"round_key,omitempty"`
	Path     string    `json:"path,omitempty"`
	Line     int       `json:"line,omitempty"`
	Symbol   string    `json:"symbol,omitempty"`
	Severity string    `json:"severity,omitempty"`
	Title    string    `json:"title,omitempty"`
	Body     string    `json:"body,omitempty"`
	State    string    `json:"state,omitempty"`
	Author   string    `json:"author,omitempty"`
	At       time.Time `json:"at,omitzero"`
}

// Push is one commit/push on the pull request (external or babysitter).
type Push struct {
	SHA     string    `json:"sha"`
	PrevSHA string    `json:"prev_sha,omitempty"`
	Actor   string    `json:"actor,omitempty"`
	Source  string    `json:"source,omitempty"` // external, babysit
	Diff    string    `json:"diff,omitempty"`
	At      time.Time `json:"at,omitzero"`
}

// Input is the full deterministic input for analyzing churn on one PR or
// pre-PR review loop.
type Input struct {
	Findings   []Finding
	Pushes     []Push
	RoundCount int // optional explicit round count (used by pre-PR RoundLoopRounds)
	Thresholds Thresholds
}

// RecurringClassChurn describes a defect class recurring across multiple
// distinct review rounds.
type RecurringClassChurn struct {
	Class    string   `json:"class"`
	Rounds   int      `json:"rounds"`
	Findings int      `json:"findings"`
	Paths    []string `json:"paths,omitempty"`
}

// Signal is one tripped churn condition.
type Signal struct {
	Kind   SignalKind `json:"kind"`
	Path   string     `json:"path,omitempty"`
	Detail string     `json:"detail"`
}

// HunkChurn describes a ±30-line hunk or enclosing symbol hit across rounds.
type HunkChurn struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	Symbol    string `json:"symbol,omitempty"`
	Rounds    int    `json:"rounds"`
	Findings  int    `json:"findings"`
}

// RegexChurn describes a regex literal mutated by consecutive review-fix commits.
type RegexChurn struct {
	Path     string   `json:"path"`
	Identity string   `json:"identity"`
	Kind     string   `json:"kind"`
	Rounds   int      `json:"rounds"`
	Commits  []string `json:"commits,omitempty"`
	LastLine int      `json:"last_line,omitempty"`
}

// FileChurn summarizes churn metrics for a single file on the PR.
type FileChurn struct {
	Path           string       `json:"path"`
	Rounds         int          `json:"rounds"`
	Findings       int          `json:"findings"`
	RoundKeys      []string     `json:"round_keys,omitempty"`
	HotHunks       []HunkChurn  `json:"hot_hunks,omitempty"`
	HeuristicChurn []RegexChurn `json:"heuristic_churn,omitempty"`
	Tripped        bool         `json:"tripped"`
}

// Diagnosis summarizes a recorded architectural diagnosis verdict for a PR.
type Diagnosis struct {
	ID            int64     `json:"id"`
	HeadSHA       string    `json:"head_sha,omitempty"`
	Verdict       string    `json:"verdict"`
	Summary       string    `json:"summary"`
	ByKind        string    `json:"by_kind,omitempty"`
	ByName        string    `json:"by_name,omitempty"`
	TrippedRounds int       `json:"tripped_rounds,omitempty"`
	MaxFileRounds int       `json:"max_file_rounds,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

// Report is the deterministic output of Analyze.
type Report struct {
	Tripped            bool                  `json:"tripped"`
	Reasons            []string              `json:"reasons,omitempty"`
	Signals            []Signal              `json:"signals,omitempty"`
	TotalFindings      int                   `json:"total_findings"`
	PushesWithFindings int                   `json:"pushes_with_findings"`
	MaxFileRounds      int                   `json:"max_file_rounds"`
	HotFiles           []FileChurn           `json:"hot_files,omitempty"`
	HotHunks           []HunkChurn           `json:"hot_hunks,omitempty"`
	HeuristicChurn     []RegexChurn          `json:"heuristic_churn,omitempty"`
	RecurringClasses   []RecurringClassChurn `json:"recurring_classes,omitempty"`
	Thresholds         Thresholds            `json:"-"`
}

// NormalizePath cleans a repository-relative file path for churn grouping.
// Paths come from forge review comments and PR diffs, so control and format
// characters (newlines, terminal escapes, bidi overrides) are dropped: the
// path is printed in prompts, banners and refusals.
func NormalizePath(p string) string {
	p = strings.TrimSpace(CleanText(p))
	p = strings.Trim(p, "`\"'")
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "a/")
	p = strings.TrimPrefix(p, "b/")
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	if p == "" || p == "/dev/null" || p == "dev/null" {
		return ""
	}
	return path.Clean(p)
}

// CleanText drops control and format characters (newlines, terminal escape
// sequences, bidi overrides) from text taken from review comments and diffs,
// so a path or symbol prints as one inert line wherever churn is reported.
func CleanText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

// shaCanon maps commit SHAs (including short prefixes >= 7 chars) to a single
// canonical lowercase hex key so findings recorded against short and full SHAs
// of the same push never double-count as two review rounds.
type shaCanon struct {
	fulls []string
}

func (c *shaCanon) register(raw string) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !isHexSHA(s) {
		return
	}
	for i, existing := range c.fulls {
		if sameSHAPrefix(existing, s) {
			if len(s) > len(existing) {
				c.fulls[i] = s
			}
			return
		}
	}
	c.fulls = append(c.fulls, s)
}

func (c *shaCanon) canonical(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if !isHexSHA(s) {
		return s
	}
	for _, existing := range c.fulls {
		if sameSHAPrefix(existing, s) {
			return existing
		}
	}
	c.fulls = append(c.fulls, s)
	return s
}

func isHexSHA(s string) bool {
	if len(s) < 7 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

func sameSHAPrefix(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	if len(a) < 7 || len(b) < 7 {
		return false
	}
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// pushOrder orders pushes oldest first. time.Time.Compare puts a zero
// (unknown) time before every real one, so this is a strict weak ordering;
// a stable sort keeps the caller's order among equal times.
func pushOrder(a, b Push) int { return a.At.Compare(b.At) }

// Analyze computes all Layer 1 deterministic churn signals with zero LLM calls.
func Analyze(in Input) Report {
	th := in.Thresholds.withDefaults()
	rep := Report{Thresholds: th}

	var canon shaCanon
	pushes := make([]Push, 0, len(in.Pushes))
	for _, p := range in.Pushes {
		p.SHA = strings.ToLower(strings.TrimSpace(p.SHA))
		p.PrevSHA = strings.ToLower(strings.TrimSpace(p.PrevSHA))
		canon.register(p.SHA)
		canon.register(p.PrevSHA)
		pushes = append(pushes, p)
	}
	for _, f := range in.Findings {
		canon.register(f.RoundKey)
	}
	for i := range pushes {
		pushes[i].SHA = canon.canonical(pushes[i].SHA)
		pushes[i].PrevSHA = canon.canonical(pushes[i].PrevSHA)
	}
	slices.SortStableFunc(pushes, pushOrder)

	// Build diff-derived symbol hints per (sha, path) and latest per path so
	// findings without explicit symbols can inherit enclosing hunk symbols.
	diffSymbolsBySHA := map[string][]hunkSymbolSpan{}
	diffSymbolsByPath := map[string][]hunkSymbolSpan{}
	for _, p := range pushes {
		if strings.TrimSpace(p.Diff) == "" {
			continue
		}
		for _, fd := range parseUnifiedDiff(p.Diff) {
			for _, h := range fd.hunks {
				if h.symbol == "" {
					continue
				}
				span := hunkSymbolSpan{start: h.newStart, end: h.newStart + max(h.newCount, 1), symbol: h.symbol}
				if p.SHA != "" {
					key := p.SHA + "\x00" + fd.path
					diffSymbolsBySHA[key] = append(diffSymbolsBySHA[key], span)
				}
				diffSymbolsByPath[fd.path] = append(diffSymbolsByPath[fd.path], span)
			}
		}
	}

	findings := make([]Finding, 0, len(in.Findings))
	for _, f := range in.Findings {
		nf := f
		nf.Path = NormalizePath(f.Path)
		nf.RoundKey = resolveFindingRound(&canon, nf, pushes)
		nf.Symbol = strings.TrimSpace(CleanText(nf.Symbol))
		if nf.Symbol == "" && nf.Path != "" && nf.Line > 0 {
			nf.Symbol = lookupSymbol(diffSymbolsBySHA[nf.RoundKey+"\x00"+nf.Path], nf.Line)
			if nf.Symbol == "" {
				nf.Symbol = lookupSymbol(diffSymbolsByPath[nf.Path], nf.Line)
			}
		}
		findings = append(findings, nf)
	}
	rep.TotalFindings = len(findings)

	// 1. Push-finding churn: distinct review rounds with findings on this PR.
	prRounds := map[string]bool{}
	type fileAgg struct {
		path     string
		rounds   map[string]bool
		order    []string
		findings []Finding
	}
	byFile := map[string]*fileAgg{}
	for _, f := range findings {
		if f.RoundKey != "" {
			prRounds[f.RoundKey] = true
		}
		if f.Path == "" {
			continue
		}
		fa := byFile[f.Path]
		if fa == nil {
			fa = &fileAgg{path: f.Path, rounds: map[string]bool{}}
			byFile[f.Path] = fa
		}
		fa.findings = append(fa.findings, f)
		if f.RoundKey != "" && !fa.rounds[f.RoundKey] {
			fa.rounds[f.RoundKey] = true
			fa.order = append(fa.order, f.RoundKey)
		}
	}
	rep.PushesWithFindings = len(prRounds)

	// 2. Heuristic / regex churn across consecutive review-fix commits (plus
	// text-based regex/heuristic churn across rounds in pre-PR loops when enabled).
	regexChurn := detectHeuristicChurn(pushes, findings, th)
	regexByFile := map[string][]RegexChurn{}
	for _, rc := range regexChurn {
		regexByFile[rc.Path] = append(regexByFile[rc.Path], rc)
	}
	if th.DetectTextHeuristicChurn {
		for _, rc := range detectTextHeuristicChurn(findings, regexByFile, th) {
			regexChurn = append(regexChurn, rc)
			regexByFile[rc.Path] = append(regexByFile[rc.Path], rc)
		}
	}
	rep.HeuristicChurn = regexChurn

	// 3. Per-file & per-hunk/symbol churn.
	filePaths := make([]string, 0, len(byFile)+len(regexByFile))
	seenPath := map[string]bool{}
	for p := range byFile {
		seenPath[p] = true
		filePaths = append(filePaths, p)
	}
	for p := range regexByFile {
		if !seenPath[p] {
			seenPath[p] = true
			filePaths = append(filePaths, p)
		}
	}
	slices.Sort(filePaths)

	for _, p := range filePaths {
		fa := byFile[p]
		fc := FileChurn{Path: p}
		if fa != nil {
			fc.Rounds = len(fa.rounds)
			fc.Findings = len(fa.findings)
			fc.RoundKeys = fa.order
			if fc.Rounds > rep.MaxFileRounds {
				rep.MaxFileRounds = fc.Rounds
			}
			if fc.Rounds >= th.FileChurnRounds {
				fc.Tripped = true
				detail := fmt.Sprintf("%s hit in %d distinct review rounds (%d findings)", p, fc.Rounds, fc.Findings)
				rep.Signals = append(rep.Signals, Signal{Kind: SignalFileChurn, Path: p, Detail: detail})
				rep.Reasons = append(rep.Reasons, fmt.Sprintf("file churn: %s", detail))
			}
			hunks := detectHunkChurn(p, fa.findings, th)
			if len(hunks) > 0 {
				fc.HotHunks = hunks
				fc.Tripped = true
				for _, h := range hunks {
					rep.HotHunks = append(rep.HotHunks, h)
					loc := hunkLocation(h)
					detail := fmt.Sprintf("%s hit in %d distinct review rounds (%d findings)", loc, h.Rounds, h.Findings)
					rep.Signals = append(rep.Signals, Signal{Kind: SignalHunkChurn, Path: p, Detail: detail})
					rep.Reasons = append(rep.Reasons, fmt.Sprintf("hunk churn: %s", detail))
				}
			}
		}
		if rcs := regexByFile[p]; len(rcs) > 0 {
			fc.HeuristicChurn = rcs
			fc.Tripped = true
			for _, rc := range rcs {
				detail := fmt.Sprintf("%s (%s via %s) mutated across %d review rounds", p, rc.Identity, rc.Kind, rc.Rounds)
				rep.Signals = append(rep.Signals, Signal{Kind: SignalHeuristicChurn, Path: p, Detail: detail})
				rep.Reasons = append(rep.Reasons, fmt.Sprintf("heuristic-churn: %s", detail))
			}
		}
		if fc.Tripped {
			rep.HotFiles = append(rep.HotFiles, fc)
		}
	}

	if rep.PushesWithFindings >= th.PushChurnRounds {
		detail := fmt.Sprintf("%d pushes with new findings (%d total findings)", rep.PushesWithFindings, rep.TotalFindings)
		rep.Signals = append(rep.Signals, Signal{Kind: SignalPushChurn, Detail: detail})
		rep.Reasons = append(rep.Reasons, fmt.Sprintf("push churn: %s", detail))
	}

	if th.RecurringClassRounds > 0 {
		if classes := detectRecurringClasses(findings, th); len(classes) > 0 {
			rep.RecurringClasses = classes
			for _, rc := range classes {
				detail := fmt.Sprintf("%s findings recurred across %d review rounds (%d findings)", rc.Class, rc.Rounds, rc.Findings)
				if len(rc.Paths) > 0 {
					shown := rc.Paths
					if len(shown) > 3 {
						shown = shown[:3]
					}
					detail += " in " + strings.Join(shown, ", ")
				}
				rep.Signals = append(rep.Signals, Signal{Kind: SignalRecurringClass, Detail: detail})
				rep.Reasons = append(rep.Reasons, fmt.Sprintf("recurring class: %s", detail))
			}
		}
	}

	if th.RoundLoopRounds > 0 {
		rounds := max(rep.PushesWithFindings, in.RoundCount)
		if rounds >= th.RoundLoopRounds {
			detail := fmt.Sprintf("review loop reached round %d (%d findings across %d rounds with findings)", rounds, rep.TotalFindings, rep.PushesWithFindings)
			rep.Signals = append(rep.Signals, Signal{Kind: SignalRoundLoop, Detail: detail})
			rep.Reasons = append(rep.Reasons, fmt.Sprintf("long review loop: %s", detail))
		}
	}

	// Sort hot files hottest first: heuristic-churn first, then rounds, then findings, then path.
	slices.SortStableFunc(rep.HotFiles, func(a, b FileChurn) int {
		if c := stdcmp.Compare(len(b.HeuristicChurn), len(a.HeuristicChurn)); c != 0 {
			return c
		}
		if c := stdcmp.Compare(b.Rounds, a.Rounds); c != 0 {
			return c
		}
		if c := stdcmp.Compare(b.Findings, a.Findings); c != 0 {
			return c
		}
		return strings.Compare(a.Path, b.Path)
	})

	// If push churn tripped without any single hot file crossing file/hunk/regex thresholds,
	// include the top churning files (with >= 2 rounds) as context in HotFiles (Tripped: false)
	// so Layer 2/3/4 prompts still point reviewers to the busiest files.
	if len(rep.Signals) > 0 && len(rep.HotFiles) == 0 {
		var extras []FileChurn
		for _, fa := range byFile {
			if len(fa.rounds) >= 2 {
				extras = append(extras, FileChurn{
					Path:      fa.path,
					Rounds:    len(fa.rounds),
					Findings:  len(fa.findings),
					RoundKeys: fa.order,
				})
			}
		}
		slices.SortStableFunc(extras, func(a, b FileChurn) int {
			if c := stdcmp.Compare(b.Rounds, a.Rounds); c != 0 {
				return c
			}
			if c := stdcmp.Compare(b.Findings, a.Findings); c != 0 {
				return c
			}
			return strings.Compare(a.Path, b.Path)
		})
		if len(extras) > 5 {
			extras = extras[:5]
		}
		rep.HotFiles = extras
	}

	rep.Tripped = len(rep.Signals) > 0
	return rep
}

func resolveFindingRound(canon *shaCanon, f Finding, pushes []Push) string {
	if rk := canon.canonical(f.RoundKey); rk != "" {
		return rk
	}
	// Fall back to the latest push at or before the finding's timestamp.
	if !f.At.IsZero() && len(pushes) > 0 {
		best := ""
		for _, p := range pushes {
			if p.SHA == "" {
				continue
			}
			if !p.At.IsZero() && p.At.After(f.At) {
				break
			}
			best = p.SHA
		}
		if best != "" {
			return best
		}
	}
	// Last resort: 10-minute timestamp bucket or finding ID.
	if !f.At.IsZero() {
		return fmt.Sprintf("ts:%d", f.At.Unix()/600)
	}
	if f.ID != "" {
		return "id:" + f.ID
	}
	return ""
}

type hunkSymbolSpan struct {
	start, end int
	symbol     string
}

func lookupSymbol(spans []hunkSymbolSpan, line int) string {
	for _, sp := range spans {
		if line >= sp.start-5 && line <= sp.end+5 {
			return sp.symbol
		}
	}
	return ""
}

// detectHunkChurn finds non-overlapping ±HunkHalfWindow line clusters and
// enclosing-symbol clusters that have findings in >= HunkChurnRounds distinct
// review rounds.
func detectHunkChurn(filePath string, findings []Finding, th Thresholds) []HunkChurn {
	var out []HunkChurn
	coveredLines := make([][2]int, 0)

	// A. Enclosing symbol churn (when symbol is known).
	type symGroup struct {
		symbol  string
		rounds  map[string]bool
		count   int
		minLine int
		maxLine int
	}
	bySym := map[string]*symGroup{}
	for _, f := range findings {
		if f.Symbol == "" || f.RoundKey == "" {
			continue
		}
		g := bySym[f.Symbol]
		if g == nil {
			g = &symGroup{symbol: f.Symbol, rounds: map[string]bool{}, minLine: f.Line, maxLine: f.Line}
			bySym[f.Symbol] = g
		}
		g.rounds[f.RoundKey] = true
		g.count++
		if f.Line > 0 {
			if g.minLine == 0 || f.Line < g.minLine {
				g.minLine = f.Line
			}
			if f.Line > g.maxLine {
				g.maxLine = f.Line
			}
		}
	}
	symKeys := make([]string, 0, len(bySym))
	for k := range bySym {
		symKeys = append(symKeys, k)
	}
	slices.Sort(symKeys)
	for _, k := range symKeys {
		g := bySym[k]
		if len(g.rounds) >= th.HunkChurnRounds {
			out = append(out, HunkChurn{
				Path:      filePath,
				StartLine: g.minLine,
				EndLine:   g.maxLine,
				Symbol:    g.symbol,
				Rounds:    len(g.rounds),
				Findings:  g.count,
			})
			if g.minLine > 0 && g.maxLine > 0 {
				coveredLines = append(coveredLines, [2]int{g.minLine, g.maxLine})
			}
		}
	}

	// B. Sliding-window ±HunkHalfWindow line clustering (window width = 2*HunkHalfWindow).
	// Using a bounded width avoids single-linkage chaining across unrelated parts of a file.
	type linePoint struct {
		line  int
		round string
	}
	var pts []linePoint
	for _, f := range findings {
		if f.Line > 0 && f.RoundKey != "" {
			pts = append(pts, linePoint{line: f.Line, round: f.RoundKey})
		}
	}
	if len(pts) == 0 {
		return out
	}
	slices.SortStableFunc(pts, func(a, b linePoint) int {
		if c := stdcmp.Compare(a.line, b.line); c != 0 {
			return c
		}
		return strings.Compare(a.round, b.round)
	})

	maxSpan := 2 * th.HunkHalfWindow
	used := make([]bool, len(pts))
	for {
		bestStart, bestEnd := -1, -1
		bestRounds, bestCount := 0, 0
		for i := 0; i < len(pts); i++ {
			if used[i] {
				continue
			}
			rounds := map[string]bool{}
			count := 0
			lastIdx := i
			for j := i; j < len(pts); j++ {
				if pts[j].line-pts[i].line > maxSpan {
					break
				}
				if used[j] {
					continue
				}
				rounds[pts[j].round] = true
				count++
				lastIdx = j
			}
			if len(rounds) >= th.HunkChurnRounds {
				if len(rounds) > bestRounds || (len(rounds) == bestRounds && count > bestCount) {
					bestStart, bestEnd = i, lastIdx
					bestRounds, bestCount = len(rounds), count
				}
			}
		}
		if bestStart < 0 {
			break
		}
		startLine, endLine := pts[bestStart].line, pts[bestEnd].line
		for k := bestStart; k <= bestEnd; k++ {
			if !used[k] && pts[k].line-pts[bestStart].line <= maxSpan {
				used[k] = true
			}
		}
		if !rangeCovered(coveredLines, startLine, endLine) {
			out = append(out, HunkChurn{
				Path:      filePath,
				StartLine: startLine,
				EndLine:   endLine,
				Rounds:    bestRounds,
				Findings:  bestCount,
			})
			coveredLines = append(coveredLines, [2]int{startLine, endLine})
		}
	}

	slices.SortStableFunc(out, func(a, b HunkChurn) int {
		if c := stdcmp.Compare(b.Rounds, a.Rounds); c != 0 {
			return c
		}
		if c := stdcmp.Compare(b.Findings, a.Findings); c != 0 {
			return c
		}
		if c := stdcmp.Compare(a.StartLine, b.StartLine); c != 0 {
			return c
		}
		return strings.Compare(a.Symbol, b.Symbol)
	})
	return out
}

func rangeCovered(covered [][2]int, start, end int) bool {
	for _, c := range covered {
		if start >= c[0]-5 && end <= c[1]+5 {
			return true
		}
	}
	return false
}

func hunkLocation(h HunkChurn) string {
	switch {
	case h.Symbol != "" && h.StartLine > 0 && h.EndLine > h.StartLine:
		return fmt.Sprintf("%s:%s (L%d-%d)", h.Path, h.Symbol, h.StartLine, h.EndLine)
	case h.Symbol != "":
		return fmt.Sprintf("%s:%s", h.Path, h.Symbol)
	case h.StartLine > 0 && h.EndLine > h.StartLine:
		return fmt.Sprintf("%s:L%d-%d", h.Path, h.StartLine, h.EndLine)
	case h.StartLine > 0:
		return fmt.Sprintf("%s:L%d", h.Path, h.StartLine)
	default:
		return h.Path
	}
}

// findingClassSpecs defines deterministic architectural defect classes used by
// detectRecurringClasses in pre-PR loops (zero LLM calls). Each finding is
// matched against whole-word / phrase cues in its normalized title + body.
// A trailing '*' marks a word-prefix cue (matches inflections/plurals like
// "regex*" -> "regex", "regexes", "regexp"; "deadlock*" -> "deadlock",
// "deadlocks") while still enforcing a word boundary on the left so substrings
// inside unrelated words never match.
var findingClassSpecs = []struct {
	name string
	cues []string
}{
	{
		name: "regex/heuristic parsing",
		cues: []string{"regexp*", "regex*", "lazyre*", "heuristic*", "brittle pattern*", "pattern matching bug*", "false positive*", "false negative*"},
	},
	{
		name: "concurrency/locking",
		cues: []string{"race condition*", "data race*", "deadlock*", "mutex*", "toctou", "concurrent*", "racy", "lock ordering", "lock contention"},
	},
	{
		name: "transaction/sql isolation",
		cues: []string{"transaction boundary*", "transaction leak*", "nested transaction*", "sqlite lock*", "sqlite busy*", "stale read*", "write closure*", "foreign key*", "unique constraint*", "check constraint*", "partial write*", "rollback*"},
	},
	{
		name: "auth/access boundary",
		cues: []string{"permission bypass*", "missing permission*", "permission check*", "unauthorized", "authorization", "auth bypass*", "privilege escalation*", "access check*", "cross-tenant*", "tenant isolation*", "acl"},
	},
	{
		name: "state-transition/idempotency",
		cues: []string{"idempoten*", "re-entrant", "reentrant", "state transition*", "state machine*", "stale state*", "retry loop*", "infinite loop*", "duplicate row*", "duplicate insert*", "duplicate key*", "duplicate record*"},
	},
	{
		name: "error-handling/nil-safety",
		cues: []string{"nil pointer*", "nil deref*", "nil-deref*", "swallowed error*", "swallows error*", "unchecked error*", "silent failure*", "fail open", "fail-open", "nil panic*", "panic on nil*", "unrecovered panic*"},
	},
}

func classifyFindingClasses(f Finding) []string {
	text := strings.ToLower(CleanText(f.Title + " " + f.Body))
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var out []string
	for _, spec := range findingClassSpecs {
		for _, cue := range spec.cues {
			if hasWordCue(text, cue) {
				out = append(out, spec.name)
				break
			}
		}
	}
	return out
}

// hasWordCue matches cue in lowercased text on non-alphanumeric word
// boundaries. A trailing '*' allows inflected/plural word suffixes (e.g.
// "idempoten*" matches "idempotent"/"idempotency", "regex*" matches "regex"/
// "regexes"/"regexp") while keeping left-boundary protection so substrings
// inside unrelated words ("acl" in "oracle", "tenant" in "lieutenant") never
// match.
func hasWordCue(text, cue string) bool {
	prefixMatch := strings.HasSuffix(cue, "*")
	if prefixMatch {
		cue = strings.TrimSuffix(cue, "*")
	}
	if cue == "" {
		return false
	}
	for off := 0; off < len(text); {
		idx := strings.Index(text[off:], cue)
		if idx < 0 {
			return false
		}
		start := off + idx
		end := start + len(cue)
		leftOK := start == 0 || !isWordByte(text[start-1])
		rightOK := prefixMatch || end == len(text) || !isWordByte(text[end])
		if leftOK && rightOK {
			return true
		}
		off = start + 1
	}
	return false
}

func isWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}

func detectRecurringClasses(findings []Finding, th Thresholds) []RecurringClassChurn {
	type agg struct {
		rounds map[string]bool
		paths  map[string]bool
		count  int
	}
	byClass := map[string]*agg{}
	for _, f := range findings {
		if f.RoundKey == "" {
			continue
		}
		for _, cls := range classifyFindingClasses(f) {
			a := byClass[cls]
			if a == nil {
				a = &agg{rounds: map[string]bool{}, paths: map[string]bool{}}
				byClass[cls] = a
			}
			a.rounds[f.RoundKey] = true
			a.count++
			if f.Path != "" {
				a.paths[f.Path] = true
			}
		}
	}
	var out []RecurringClassChurn
	for cls, a := range byClass {
		if len(a.rounds) < th.RecurringClassRounds {
			continue
		}
		paths := make([]string, 0, len(a.paths))
		for p := range a.paths {
			paths = append(paths, p)
		}
		slices.Sort(paths)
		out = append(out, RecurringClassChurn{
			Class:    cls,
			Rounds:   len(a.rounds),
			Findings: a.count,
			Paths:    paths,
		})
	}
	slices.SortStableFunc(out, func(a, b RecurringClassChurn) int {
		if c := stdcmp.Compare(b.Rounds, a.Rounds); c != 0 {
			return c
		}
		if c := stdcmp.Compare(b.Findings, a.Findings); c != 0 {
			return c
		}
		return strings.Compare(a.Class, b.Class)
	})
	return out
}

// detectTextHeuristicChurn catches regex/heuristic whack-a-mole on a single
// file across >= th.HeuristicChurnRounds distinct rounds even when commit diffs
// are not yet persisted (e.g., pre-PR branch review loops). Files already
// flagged by diff-based regex churn are skipped to avoid duplicate signals.
// To avoid tripping on unrelated findings that merely mention a regex helper in
// passing in a body, a finding matches only when it names a regex constructor,
// names a regex/heuristic cue in its Title, or combines a regex/heuristic cue
// with a pattern/matching defect cue in its text.
func detectTextHeuristicChurn(findings []Finding, already map[string][]RegexChurn, th Thresholds) []RegexChurn {
	ctorCues := []string{"regexp.mustcompile", "regexp.compile", "lazyre.new", "re.compile", "new regexp"}
	regexWordCues := []string{"regex*", "regexp*", "heuristic*", "lazyre*"}
	defectCues := []string{"false positive*", "false negative*", "bypass*", "edge case*", "brittle", "backtrack*", "redos", "misclassif*", "mismatch*", "escap*", "pars*", "whack-a-mole", "pattern*"}
	hasAny := func(text string, cues []string) bool {
		for _, cue := range cues {
			if hasWordCue(text, cue) {
				return true
			}
		}
		return false
	}
	type fileHit struct {
		rounds   map[string]bool
		lastLine int
	}
	byFile := map[string]*fileHit{}
	for _, f := range findings {
		if f.Path == "" || f.RoundKey == "" || len(already[f.Path]) > 0 {
			continue
		}
		title := strings.ToLower(CleanText(f.Title))
		text := strings.ToLower(CleanText(f.Title + " " + f.Body))
		matched := hasAny(text, ctorCues) ||
			hasAny(title, regexWordCues) ||
			(hasAny(text, regexWordCues) && hasAny(text, defectCues))
		if !matched {
			continue
		}
		h := byFile[f.Path]
		if h == nil {
			h = &fileHit{rounds: map[string]bool{}}
			byFile[f.Path] = h
		}
		h.rounds[f.RoundKey] = true
		if f.Line > 0 {
			h.lastLine = f.Line
		}
	}
	var out []RegexChurn
	for p, h := range byFile {
		if len(h.rounds) < th.HeuristicChurnRounds {
			continue
		}
		out = append(out, RegexChurn{
			Path:     p,
			Identity: "regex/heuristic",
			Kind:     "finding-history",
			Rounds:   len(h.rounds),
			LastLine: h.lastLine,
		})
	}
	slices.SortStableFunc(out, func(a, b RegexChurn) int {
		if c := stdcmp.Compare(b.Rounds, a.Rounds); c != 0 {
			return c
		}
		return strings.Compare(a.Path, b.Path)
	})
	return out
}
