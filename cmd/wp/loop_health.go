package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"git.jmann.me/claude/waypoint/internal/core/prchurn"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	// loopInterventionNone..loopInterventionStop form the graduated
	// intervention ladder replacing arbitrary hardcoded round caps (WP-2732):
	//   0 = normal progress (no cap while converging)
	//   1 = ground & refocus on the verbatim original goal
	//   2 = architectural reassessment & cross-family handoff
	//   3 = fail-closed stop & structured escalation after interventions failed
	loopInterventionNone     = 0
	loopInterventionGround   = 1
	loopInterventionReassess = 2
	loopInterventionStop     = 3

	loopCheckSameErrThreshold = 3
	loopIgnoredStageThreshold = 3
	loopMaxCheckHistory       = 20
	loopMaxDiffBytesPerRound  = 64 << 10
	loopMaxStoredChangedFiles = 100
)

// loopCheckRecord captures one failed deterministic check run since the last
// passing check so check-level stagnation and E1->E2->E1 error cycling can be
// detected without any hardcoded round cap (WP-2732).
type loopCheckRecord struct {
	HeadSHA   string    `json:"head_sha,omitempty"`
	TreeSHA   string    `json:"tree_sha,omitempty"`
	ErrDigest string    `json:"err_digest,omitempty"`
	At        time.Time `json:"at"`
}

// loopHealthSignalKind identifies a deterministic loop pathology signal.
type loopHealthSignalKind string

const (
	loopSigStagnation     loopHealthSignalKind = "stagnation"
	loopSigOscillation    loopHealthSignalKind = "oscillation"
	loopSigRecurringGap   loopHealthSignalKind = "recurring_gap"
	loopSigFileChurn      loopHealthSignalKind = "file_churn"
	loopSigHunkChurn      loopHealthSignalKind = "hunk_churn"
	loopSigHeuristicChurn loopHealthSignalKind = "heuristic-churn"
	loopSigRecurringClass loopHealthSignalKind = "recurring_class"
	loopSigScopeDrift     loopHealthSignalKind = "scope_drift"
	loopSigIgnoredGate    loopHealthSignalKind = "ignored_gate"
)

// loopHealthSignal is one deterministic pathology detected in a session loop.
// Advisory signals (e.g. file_churn/hunk_churn alone while every round closes
// a different gap) surface hotspot guidance in status/verify-prompt and at most
// Level 1 grounding, never advancing to Level 2/3 fail-closed termination on
// their own.
type loopHealthSignal struct {
	Kind     loopHealthSignalKind `json:"kind"`
	Path     string               `json:"path,omitempty"`
	Detail   string               `json:"detail"`
	Advisory bool                 `json:"advisory,omitempty"`
}

// loopHealthReport summarizes deterministic loop health across the active
// failure window (failed rounds since the last verified PASS checkpoint).
type loopHealthReport struct {
	Tripped       bool               `json:"tripped"`
	Signals       []loopHealthSignal `json:"signals,omitempty"`
	HotFiles      []string           `json:"hot_files,omitempty"`
	TriedFamilies []string           `json:"tried_families,omitempty"`
	WindowFails   int                `json:"window_fails"`
}

func (r loopHealthReport) hasBlocking() bool {
	for _, s := range r.Signals {
		if !s.Advisory {
			return true
		}
	}
	return false
}

// loopIntervention records one grounding, architectural reassessment/handoff,
// or escalation event taken during the loop.
type loopIntervention struct {
	Level   int       `json:"level"`
	Action  string    `json:"action"` // "ground" | "reassess_handoff" | "stop_escalate" | "pivot"
	Round   int       `json:"round"`
	HeadSHA string    `json:"head_sha,omitempty"`
	Signals []string  `json:"signals,omitempty"`
	Summary string    `json:"summary,omitempty"`
	At      time.Time `json:"at"`
}

func (r loopHealthReport) signalKinds() []string {
	var out []string
	for _, s := range r.Signals {
		k := string(s.Kind)
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

func (r loopHealthReport) summaryLines(limit int) []string {
	if len(r.Signals) == 0 {
		return nil
	}
	n := len(r.Signals)
	if limit > 0 && n > limit {
		n = limit
	}
	out := make([]string, 0, n)
	for i := range n {
		out = append(out, fmt.Sprintf("%s: %s", r.Signals[i].Kind, prchurn.CleanText(r.Signals[i].Detail)))
	}
	return out
}

func gitCurrentTree(dir string) string {
	if dir == "" {
		return ""
	}
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD^{tree}").Output() // #nosec G204 -- fixed git subcommand
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitChangedFilesBetween(dir, fromSHA, toSHA string) []string {
	if dir == "" || toSHA == "" || (fromSHA != "" && fromSHA == toSHA) {
		return nil
	}
	var args []string
	if fromSHA != "" {
		args = []string{"-C", dir, "diff", "--name-only", fromSHA + ".." + toSHA}
	} else {
		args = []string{"-C", dir, "show", "--pretty=", "--name-only", toSHA}
	}
	out, err := exec.Command("git", args...).Output() // #nosec G204 -- fixed git subcommand
	if err != nil {
		return nil
	}
	var files []string
	seen := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		p := prchurn.NormalizePath(line)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		files = append(files, p)
		if len(files) >= loopMaxStoredChangedFiles {
			break
		}
	}
	return files
}

func gitDiffBetween(dir, fromSHA, toSHA string, maxBytes int) string {
	if dir == "" || toSHA == "" || (fromSHA != "" && fromSHA == toSHA) {
		return ""
	}
	var args []string
	if fromSHA != "" {
		args = []string{"-C", dir, "diff", "--unified=3", fromSHA + ".." + toSHA}
	} else {
		args = []string{"-C", dir, "show", "--pretty=", "--unified=3", toSHA}
	}
	out, err := exec.Command("git", args...).Output() // #nosec G204 -- fixed git subcommand
	if err != nil {
		return ""
	}
	if maxBytes > 0 && len(out) > maxBytes {
		return string(out[:maxBytes])
	}
	return string(out)
}

func normalizeCheckErrorDigest(output string) string {
	s := strings.TrimSpace(output)
	if s == "" {
		return "<empty-output>"
	}
	// Strip volatile timestamps, durations, temp paths, UUIDs/hex hashes, and
	// numeric counters/ports/line numbers so repeated failures with changing
	// counters or timestamps produce the same template digest.
	s = checkVolatileRE.ReplaceAllString(s, "<v>")
	s = checkNumbersRE.ReplaceAllString(s, "<n>")
	s = strings.Join(strings.Fields(s), " ")
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:12])
}

var (
	checkVolatileRE = lazyre.New(`\b\d+(?:\.\d+)?(?:ms|µs|ns|s)\b|\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?Z?\b|/tmp/[^\s'"` + "`" + `]+|\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b|\b[0-9a-fA-F]{7,64}\b`)
	checkNumbersRE  = lazyre.New(`\b\d+\b`)
	fileLineRefRE   = lazyre.New(`(?:^|[\s` + "`" + `"'(\[])([A-Za-z0-9_./-]+\.[A-Za-z0-9]{1,8})(?::(\d+))?(?:$|[\s` + "`" + `"'.,;:)\]])`)
	addedSkipRE     = lazyre.New(`(?i)\b(?:t\.skip(?:f|now)?|it\.skip|test\.skip|describe\.skip|xit|xdescribe|xtest|pytest\.skip|@pytest\.mark\.skip|unittest\.skip)\s*\(`)
)

type fileLineRef struct {
	path string
	line int
}

func extractFileLineRefs(text string) []fileLineRef {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	matches := fileLineRefRE.FindAllStringSubmatch(text, -1)
	var out []fileLineRef
	seen := map[string]bool{}
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		raw := m[1]
		// Reject URLs, version numbers (v0.1.2, 1.2), and bare dot tokens.
		if strings.Contains(raw, "://") || strings.HasPrefix(raw, "v") && isVersionLike(raw) || isAllDigitsAndDots(raw) {
			continue
		}
		ext := strings.ToLower(path.Ext(raw))
		if !knownCodeExt(ext) {
			continue
		}
		p := prchurn.NormalizePath(raw)
		if p == "" {
			continue
		}
		line := 0
		if len(m) >= 3 && m[2] != "" {
			if n, err := strconv.Atoi(m[2]); err == nil && n > 0 {
				line = n
			}
		}
		key := fmt.Sprintf("%s:%d", p, line)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, fileLineRef{path: p, line: line})
	}
	return out
}

func isVersionLike(s string) bool {
	if len(s) < 2 {
		return false
	}
	return isAllDigitsAndDots(s[1:])
}

func isAllDigitsAndDots(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if (s[i] < '0' || s[i] > '9') && s[i] != '.' {
			return false
		}
	}
	return true
}

func knownCodeExt(ext string) bool {
	switch ext {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".py", ".rs", ".java", ".kt",
		".rb", ".php", ".c", ".cc", ".cpp", ".h", ".hpp", ".cs", ".swift", ".sql", ".sh",
		".bash", ".zsh", ".yaml", ".yml", ".json", ".toml", ".md", ".css", ".scss", ".html", ".svelte", ".vue":
		return true
	default:
		return false
	}
}

func isTestFilePath(p string) bool {
	low := strings.ToLower(p)
	base := path.Base(low)
	return strings.HasSuffix(base, "_test.go") ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") ||
		strings.HasPrefix(base, "test_") ||
		strings.HasSuffix(base, "_test.py") ||
		strings.HasSuffix(base, "_test.ts") ||
		strings.HasSuffix(base, "_test.js")
}

// detectAddedTestSkips inspects a unified diff and returns test files where a
// newly added line introduces a test-skipping directive (e.g., t.Skip, it.skip).
func detectAddedTestSkips(diff string) []string {
	if strings.TrimSpace(diff) == "" {
		return nil
	}
	var curFile string
	var flagged []string
	seen := map[string]bool{}
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "+++ b/") {
			curFile = prchurn.NormalizePath(strings.TrimPrefix(line, "+++ b/"))
			continue
		}
		if strings.HasPrefix(line, "+++ ") {
			curFile = prchurn.NormalizePath(strings.TrimPrefix(line, "+++ "))
			continue
		}
		if curFile == "" || !isTestFilePath(curFile) {
			continue
		}
		if !strings.HasPrefix(line, "+") || strings.HasPrefix(line, "+++") {
			continue
		}
		body := strings.TrimSpace(line[1:])
		if body == "" || strings.HasPrefix(body, "//") || strings.HasPrefix(body, "#") || strings.HasPrefix(body, "*") {
			continue
		}
		if addedSkipRE.MatchString(body) && !seen[curFile] {
			seen[curFile] = true
			flagged = append(flagged, curFile)
		}
	}
	return flagged
}

// failedRoundsSinceLastPass returns failed rounds after the most recent PASS
// checkpoint in history, preserving chronological order.
func failedRoundsSinceLastPass(history []loopRoundRecord) []loopRoundRecord {
	start := 0
	for i := len(history) - 1; i >= 0; i-- {
		if strings.EqualFold(history[i].Verdict, "pass") {
			start = i + 1
			break
		}
	}
	var out []loopRoundRecord
	for i := start; i < len(history); i++ {
		if strings.EqualFold(history[i].Verdict, "fail") {
			out = append(out, history[i])
		}
	}
	return out
}

// analyzeLoopHealth computes deterministic loop health signals (stagnation,
// oscillation, file/hunk/regex churn, recurring defect class, recurring gaps,
// and scope drift) with zero LLM calls and zero arbitrary round-number caps.
func analyzeLoopHealth(l *sessionLoop, runDir, curHead string) loopHealthReport {
	var rep loopHealthReport
	if l == nil {
		return rep
	}
	rep.TriedFamilies = loopTriedFamilies(l)

	window := failedRoundsSinceLastPass(l.History)
	rep.WindowFails = len(window)

	// 1. Stagnation & check-level oscillation: repeated fails on the same HEAD,
	// repeated identical check errors, empty-output failures, check error cycles
	// (E1 -> E2 -> E1), or check tree reverts.
	if l.NoProgressStreak >= 2 {
		rep.Signals = append(rep.Signals, loopHealthSignal{
			Kind:   loopSigStagnation,
			Detail: fmt.Sprintf("%d consecutive failed rounds on the same HEAD %s", l.NoProgressStreak, short7(cmpStr(curHead, l.LastFailHead))),
		})
	}
	if !l.LastCheckPassed {
		if l.CheckSameErrStreak >= loopCheckSameErrThreshold {
			rep.Signals = append(rep.Signals, loopHealthSignal{
				Kind:   loopSigStagnation,
				Detail: fmt.Sprintf("reality check failed %d consecutive times with the same error output", l.CheckSameErrStreak),
			})
		}
		if sameHead := trailingSameCheckHead(l.CheckHistory); sameHead >= loopCheckSameErrThreshold {
			rep.Signals = append(rep.Signals, loopHealthSignal{
				Kind:   loopSigStagnation,
				Detail: fmt.Sprintf("reality check failed %d consecutive times on the same HEAD %s", sameHead, short7(cmpStr(curHead, l.LastCheckFailHead))),
			})
		}
		if cyc := detectCheckErrorCycle(l.CheckHistory); cyc != "" {
			rep.Signals = append(rep.Signals, loopHealthSignal{
				Kind:   loopSigOscillation,
				Detail: cyc,
			})
		}
		curTree := gitCurrentTree(runDir)
		if osc := detectCheckTreeOscillation(l.CheckHistory, curHead, curTree); osc != "" {
			rep.Signals = append(rep.Signals, loopHealthSignal{
				Kind:   loopSigOscillation,
				Detail: osc,
			})
		}
	}
	if l.IgnoredStageStreak >= loopIgnoredStageThreshold && l.IgnoredStage != "" {
		rep.Signals = append(rep.Signals, loopHealthSignal{
			Kind:   loopSigIgnoredGate,
			Detail: fmt.Sprintf("%s gate was not executed across %d consecutive Stops", l.IgnoredStage, l.IgnoredStageStreak),
		})
	}

	if len(window) == 0 {
		rep.Tripped = len(rep.Signals) > 0
		return rep
	}

	// 2. Tree-SHA Oscillation: A -> B -> A revert/flip-flop detection.
	curTree := gitCurrentTree(runDir)
	if oscDetail := detectTreeOscillation(window, curHead, curTree); oscDetail != "" {
		rep.Signals = append(rep.Signals, loopHealthSignal{
			Kind:   loopSigOscillation,
			Detail: oscDetail,
		})
	}

	// 3. Content-based churn via internal/core/prchurn (file, hunk, regex/heuristic, recurring class).
	// Raw count caps (PushChurnRounds, RoundLoopRounds) are intentionally disabled so
	// healthy multi-round loops are never stopped by an arbitrary count.
	var findings []prchurn.Finding
	var pushes []prchurn.Push
	seenPushSHA := map[string]bool{}
	for idx, h := range window {
		rk := fmt.Sprintf("round-%d", h.Round)
		prevSHA := h.PrevHeadSHA
		if prevSHA == "" {
			if idx > 0 {
				prevSHA = window[idx-1].HeadSHA
			} else {
				prevSHA = l.StartHead
			}
		}
		var diff string
		if runDir != "" && h.HeadSHA != "" && h.HeadSHA != prevSHA {
			diff = gitDiffBetween(runDir, prevSHA, h.HeadSHA, loopMaxDiffBytesPerRound)
		}
		if h.HeadSHA != "" && !seenPushSHA[h.HeadSHA] {
			seenPushSHA[h.HeadSHA] = true
			pushes = append(pushes, prchurn.Push{
				SHA:     h.HeadSHA,
				PrevSHA: prevSHA,
				Diff:    diff,
				At:      h.At,
			})
		}

		refs := extractFileLineRefs(h.Gaps + "\n" + h.Summary)
		if len(refs) > 0 {
			for j, ref := range refs {
				findings = append(findings, prchurn.Finding{
					ID:       fmt.Sprintf("r%d.%d", h.Round, j+1),
					Source:   "loop_verifier",
					RoundKey: rk,
					Path:     ref.path,
					Line:     ref.line,
					Title:    h.Summary,
					Body:     h.Gaps,
					At:       h.At,
				})
			}
		} else {
			changed := h.ChangedFiles
			if len(changed) == 0 && runDir != "" && h.HeadSHA != "" && h.HeadSHA != prevSHA {
				changed = gitChangedFilesBetween(runDir, prevSHA, h.HeadSHA)
			}
			// Only attribute commit-level changed files when the commit is focused
			// (<= 8 files) so large sweeping refactors don't artificially inflate
			// unrelated files; always include a pathless finding for defect-class tracking.
			if len(changed) > 0 && len(changed) <= 8 {
				for j, fpath := range changed {
					findings = append(findings, prchurn.Finding{
						ID:       fmt.Sprintf("r%d.c%d", h.Round, j+1),
						Source:   "loop_verifier",
						RoundKey: rk,
						Path:     fpath,
						Title:    h.Summary,
						Body:     h.Gaps,
						At:       h.At,
					})
				}
			} else {
				findings = append(findings, prchurn.Finding{
					ID:       fmt.Sprintf("r%d.0", h.Round),
					Source:   "loop_verifier",
					RoundKey: rk,
					Title:    h.Summary,
					Body:     h.Gaps,
					At:       h.At,
				})
			}
		}
	}

	churnRep := prchurn.Analyze(prchurn.Input{
		Findings: findings,
		Pushes:   pushes,
		Thresholds: prchurn.Thresholds{
			FileChurnRounds:          prchurn.DefaultFileChurnRounds,
			HunkChurnRounds:          prchurn.DefaultHunkChurnRounds,
			HunkHalfWindow:           prchurn.DefaultHunkHalfWindow,
			HeuristicChurnRounds:     prchurn.DefaultHeuristicChurnRounds,
			RecurringClassRounds:     prchurn.DefaultRecurringClassRounds,
			DetectTextHeuristicChurn: true,
			// Disable count-only caps: healthy multi-round loops must never trip a round count.
			PushChurnRounds: 1_000_000,
			RoundLoopRounds: 0,
		},
	})
	for _, sig := range churnRep.Signals {
		switch sig.Kind {
		case prchurn.SignalFileChurn:
			// Advisory on its own: a focused single-file task closing different gaps
			// each round must not fail-close solely from touching one file.
			rep.Signals = append(rep.Signals, loopHealthSignal{Kind: loopSigFileChurn, Path: sig.Path, Detail: sig.Detail, Advisory: true})
		case prchurn.SignalHunkChurn:
			rep.Signals = append(rep.Signals, loopHealthSignal{Kind: loopSigHunkChurn, Path: sig.Path, Detail: sig.Detail, Advisory: true})
		case prchurn.SignalHeuristicChurn:
			rep.Signals = append(rep.Signals, loopHealthSignal{Kind: loopSigHeuristicChurn, Path: sig.Path, Detail: sig.Detail})
		case prchurn.SignalRecurringClass:
			rep.Signals = append(rep.Signals, loopHealthSignal{Kind: loopSigRecurringClass, Path: sig.Path, Detail: sig.Detail})
		}
	}
	for _, hf := range churnRep.HotFiles {
		if hf.Path != "" && !slices.Contains(rep.HotFiles, hf.Path) {
			rep.HotFiles = append(rep.HotFiles, hf.Path)
		}
	}

	// 4. Recurring unresolved gaps (whack-a-mole without convergence).
	if rg := detectRecurringGaps(window); len(rg) > 0 {
		rep.Signals = append(rep.Signals, rg...)
	}

	// 5. Task deviation / scope drift / test weakening.
	if sd := detectScopeDrift(l, window); len(sd) > 0 {
		rep.Signals = append(rep.Signals, sd...)
	}

	rep.Tripped = len(rep.Signals) > 0
	return rep
}

func trailingSameCheckHead(hist []loopCheckRecord) int {
	if len(hist) == 0 {
		return 0
	}
	head := hist[len(hist)-1].HeadSHA
	if head == "" {
		return 0
	}
	n := 0
	for i := len(hist) - 1; i >= 0 && hist[i].HeadSHA == head; i-- {
		n++
	}
	return n
}

func detectCheckErrorCycle(hist []loopCheckRecord) string {
	if len(hist) < 3 {
		return ""
	}
	last := hist[len(hist)-1]
	if last.ErrDigest == "" {
		return ""
	}
	// Look for an earlier identical digest with a DIFFERENT digest in between (E1 -> E2 -> E1).
	seenOther := false
	for i := len(hist) - 2; i >= 0; i-- {
		if hist[i].ErrDigest == "" {
			continue
		}
		if hist[i].ErrDigest != last.ErrDigest {
			seenOther = true
			continue
		}
		if seenOther {
			return fmt.Sprintf("reality check oscillated back to an earlier failing error pattern (run %d repeated run %d after intermediate failure)", len(hist), i+1)
		}
	}
	return ""
}

func detectCheckTreeOscillation(hist []loopCheckRecord, curHead, curTree string) string {
	for i := len(hist) - 1; i >= 2; i-- {
		ti := hist[i].TreeSHA
		if ti == "" {
			continue
		}
		for j := i - 2; j >= 0; j-- {
			if hist[j].TreeSHA == ti && hist[i-1].TreeSHA != "" && hist[i-1].TreeSHA != ti {
				return fmt.Sprintf("check failure %d (%s) returned to the same git tree as earlier failing check %d (%s)",
					i+1, short7(hist[i].HeadSHA), j+1, short7(hist[j].HeadSHA))
			}
		}
	}
	if curTree != "" && len(hist) >= 2 {
		last := hist[len(hist)-1]
		if curHead != "" && curHead != last.HeadSHA && last.TreeSHA != "" && curTree != last.TreeSHA {
			for j := len(hist) - 2; j >= 0; j-- {
				if hist[j].TreeSHA == curTree {
					return fmt.Sprintf("current HEAD %s reverted to the same git tree as earlier failing check %d (%s)",
						short7(curHead), j+1, short7(hist[j].HeadSHA))
				}
			}
		}
	}
	return ""
}

func detectTreeOscillation(window []loopRoundRecord, curHead, curTree string) string {
	// Check if consecutive failed rounds cycled A -> B -> A on tree SHA.
	for i := len(window) - 1; i >= 2; i-- {
		ti := window[i].TreeSHA
		if ti == "" {
			continue
		}
		for j := i - 2; j >= 0; j-- {
			if window[j].TreeSHA == ti && window[i-1].TreeSHA != "" && window[i-1].TreeSHA != ti {
				return fmt.Sprintf("round %d (%s) returned to the exact same git tree as earlier failed round %d (%s)",
					window[i].Round, short7(window[i].HeadSHA), window[j].Round, short7(window[j].HeadSHA))
			}
		}
	}
	// Check if current HEAD (not yet recorded) reverted to an earlier failed round's tree.
	if curTree != "" && len(window) >= 2 {
		last := window[len(window)-1]
		if curHead != "" && curHead != last.HeadSHA && last.TreeSHA != "" && curTree != last.TreeSHA {
			for j := len(window) - 2; j >= 0; j-- {
				if window[j].TreeSHA == curTree {
					return fmt.Sprintf("current HEAD %s reverted to the exact same git tree as earlier failed round %d (%s)",
						short7(curHead), window[j].Round, short7(window[j].HeadSHA))
				}
			}
		}
	}
	return ""
}

type gapClause struct {
	raw    string
	tokens map[string]bool
}

func splitGapClauses(gaps, summary string) []gapClause {
	src := strings.TrimSpace(gaps)
	if src == "" || strings.EqualFold(src, "none") {
		src = strings.TrimSpace(summary)
	}
	if src == "" {
		return nil
	}
	parts := strings.FieldsFunc(src, func(r rune) bool {
		return r == '\n' || r == ';'
	})
	var out []gapClause
	for _, p := range parts {
		p = strings.TrimSpace(strings.TrimLeft(p, "-*•0123456789.) "))
		if p == "" {
			continue
		}
		toks := contentTokens(p)
		if len(toks) == 0 {
			continue
		}
		out = append(out, gapClause{raw: p, tokens: toks})
	}
	return out
}

func contentTokens(s string) map[string]bool {
	words := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	out := map[string]bool{}
	for _, w := range words {
		if len(w) < 3 || isLoopStopword(w) {
			continue
		}
		out[w] = true
	}
	return out
}

func isLoopStopword(w string) bool {
	switch w {
	case "the", "and", "for", "with", "that", "this", "from", "into", "when", "where",
		"still", "does", "not", "are", "was", "were", "has", "have", "had", "been",
		"fail", "failed", "failing", "fails", "error", "errors", "issue", "issues",
		"bug", "fix", "fixed", "missing", "broken", "should", "must", "need", "needs",
		"round", "head", "commit", "code", "file", "files", "line", "lines", "test", "tests":
		return true
	default:
		return false
	}
}

func gapsMatch(a, b gapClause) bool {
	if strings.EqualFold(strings.TrimSpace(a.raw), strings.TrimSpace(b.raw)) {
		return true
	}
	if len(a.tokens) == 0 || len(b.tokens) == 0 {
		return false
	}
	inter := 0
	for t := range a.tokens {
		if b.tokens[t] {
			inter++
		}
	}
	union := len(a.tokens) + len(b.tokens) - inter
	if union == 0 {
		return false
	}
	// Require strong lexical overlap so distinct gaps in the same domain don't false-positive.
	minNeed := 3
	if min(len(a.tokens), len(b.tokens)) <= 2 {
		minNeed = min(len(a.tokens), len(b.tokens))
	}
	return inter >= minNeed && float64(inter)/float64(union) >= 0.55
}

func detectRecurringGaps(window []loopRoundRecord) []loopHealthSignal {
	if len(window) < 2 {
		return nil
	}
	roundClauses := make([][]gapClause, len(window))
	for i, h := range window {
		roundClauses[i] = splitGapClauses(h.Gaps, h.Summary)
	}
	latestIdx := len(window) - 1
	latest := roundClauses[latestIdx]
	if len(latest) == 0 {
		return nil
	}
	prev := roundClauses[latestIdx-1]
	shrunk := len(prev) > 0 && len(latest) < len(prev)

	var signals []loopHealthSignal
	for _, c := range latest {
		matchedRounds := 1
		for i := latestIdx - 1; i >= 0; i-- {
			for _, old := range roundClauses[i] {
				if gapsMatch(c, old) {
					matchedRounds++
					break
				}
			}
		}
		// Require >= 3 failed rounds on the same gap without shrinking total gap
		// count so normal 2-commit iterative fixes on a hard single gap stay healthy
		// (same-HEAD repeats are already caught at 2 by stagnation).
		if matchedRounds >= 3 && !shrunk {
			excerpt := c.raw
			if runes := []rune(excerpt); len(runes) > 120 {
				excerpt = string(runes[:120]) + "…"
			}
			signals = append(signals, loopHealthSignal{
				Kind:   loopSigRecurringGap,
				Detail: fmt.Sprintf("same gap persisted across %d failed rounds: %q", matchedRounds, excerpt),
			})
			if len(signals) >= 2 {
				break
			}
		}
	}
	return signals
}

var explicitDriftCues = []string{
	"deviated from",
	"deviation from",
	"scope drift",
	"drifted from",
	"off-task",
	"off task",
	"unrelated changes",
	"modified unrelated",
	"weakened test",
	"bypassed test",
	"skipped test",
	"deleted test",
}

func detectScopeDrift(l *sessionLoop, window []loopRoundRecord) []loopHealthSignal {
	if len(window) == 0 {
		return nil
	}
	var signals []loopHealthSignal
	last := window[len(window)-1]

	// 1. Verifier explicitly flagged drift (--drift) or reported clear drift cues.
	if last.DriftFlagged {
		signals = append(signals, loopHealthSignal{
			Kind:   loopSigScopeDrift,
			Detail: fmt.Sprintf("independent verifier flagged task deviation/scope drift on round %d", last.Round),
		})
	} else {
		low := strings.ToLower(last.Gaps + " " + last.Summary)
		for _, cue := range explicitDriftCues {
			if strings.Contains(low, cue) {
				signals = append(signals, loopHealthSignal{
					Kind:   loopSigScopeDrift,
					Detail: fmt.Sprintf("verifier reported %q on round %d", cue, last.Round),
				})
				break
			}
		}
	}

	// 2. Test-weakening / skip-adding heuristic on a failing round (unless the goal asks for it).
	goalLow := strings.ToLower(l.OriginalGoal)
	goalAllowsSkip := strings.Contains(goalLow, "skip") || strings.Contains(goalLow, "disable test")
	if !goalAllowsSkip && len(last.AddedSkips) > 0 {
		signals = append(signals, loopHealthSignal{
			Kind:   loopSigScopeDrift,
			Path:   last.AddedSkips[0],
			Detail: fmt.Sprintf("round %d added test-skipping directive(s) in %s while failing verification", last.Round, strings.Join(last.AddedSkips, ", ")),
		})
	}
	return signals
}

// loopModelFamily maps a model slug to its coarse model family for cross-family
// handoff recommendations.
func loopModelFamily(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case m == "" || m == "self" || m == "self-verified":
		return ""
	case strings.Contains(m, "claude") || strings.Contains(m, "sonnet") || strings.Contains(m, "opus") || strings.Contains(m, "haiku") || strings.Contains(m, "fable"):
		return "claude"
	case strings.Contains(m, "gemini") || strings.Contains(m, "antigravity"):
		return "gemini"
	case strings.Contains(m, "deepseek"):
		return "deepseek"
	case strings.Contains(m, "grok"):
		return "grok"
	case strings.Contains(m, "gpt") || strings.Contains(m, "codex") || strings.Contains(m, "o1") || strings.Contains(m, "o3") || strings.Contains(m, "o4"):
		return "gpt"
	case strings.Contains(m, "mistral"):
		return "mistral"
	default:
		return ""
	}
}

func loopTriedFamilies(l *sessionLoop) []string {
	if l == nil {
		return nil
	}
	var out []string
	for _, h := range l.History {
		if f := loopModelFamily(h.VerifierModel); f != "" && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

func suggestFreshFamilies(tried []string) []string {
	pool := []string{"gemini", "claude", "deepseek", "grok"}
	var fresh []string
	for _, f := range pool {
		if !slices.Contains(tried, f) {
			fresh = append(fresh, f)
		}
	}
	return fresh
}

func formatLoopRound(l *sessionLoop) string {
	if l == nil {
		return "round 1"
	}
	if cap := l.effectiveMaxRounds(); cap > 0 {
		return fmt.Sprintf("round %d/%d", l.Round, cap)
	}
	return fmt.Sprintf("round %d", l.Round)
}

func goalReminderExcerpt(goal string) string {
	flat := strings.Join(strings.Fields(goal), " ")
	if runes := []rune(flat); len(runes) > 220 {
		return string(runes[:220]) + "…"
	}
	return flat
}

func formatInterventionPrefix(level int, l *sessionLoop, health loopHealthReport) string {
	if level <= loopInterventionNone || !health.Tripped {
		return ""
	}
	var b strings.Builder
	lines := health.summaryLines(4)
	switch level {
	case loopInterventionGround:
		fmt.Fprintf(&b, "Loop health warning (%s — Ground & Refocus):\n", formatLoopRound(l))
		for _, ln := range lines {
			fmt.Fprintf(&b, "- %s\n", ln)
		}
		if len(health.HotFiles) > 0 {
			fmt.Fprintf(&b, "- Hot files: %s\n", strings.Join(health.HotFiles[:min(len(health.HotFiles), 4)], ", "))
		}
		fmt.Fprintf(&b, "Re-anchor to the verbatim Original Goal: %q\n", goalReminderExcerpt(l.OriginalGoal))
		b.WriteString("Stop patching symptoms: inspect why earlier attempts did not resolve the underlying defect, remove any off-task drift, verify against real inputs/data, and commit a direct root-cause fix before re-verifying.\n\n")
	case loopInterventionReassess:
		fmt.Fprintf(&b, "Loop health escalation (%s — Architectural Reassessment & Handoff):\n", formatLoopRound(l))
		b.WriteString("Churn or non-progress persisted after earlier grounding:\n")
		for _, ln := range lines {
			fmt.Fprintf(&b, "- %s\n", ln)
		}
		if len(health.HotFiles) > 0 {
			fmt.Fprintf(&b, "- Hot files: %s\n", strings.Join(health.HotFiles[:min(len(health.HotFiles), 4)], ", "))
		}
		fmt.Fprintf(&b, "Original Goal: %q\n", goalReminderExcerpt(l.OriginalGoal))
		b.WriteString("Do NOT push another incremental patch on the same approach. Step back and:\n")
		b.WriteString("1. Reassess the overall architecture of this task/solution — is the current design or decomposition itself causing the whack-a-mole failures?\n")
		if len(health.TriedFamilies) > 0 {
			fresh := suggestFreshFamilies(health.TriedFamilies)
			if len(fresh) > 0 {
				fmt.Fprintf(&b, "2. Consider handing off or consulting a fresh cross-family model/agent (already used: [%s]; fresh candidates: [%s]) to challenge your assumptions or take over implementation.\n",
					strings.Join(health.TriedFamilies, ", "), strings.Join(fresh, ", "))
			} else {
				fmt.Fprintf(&b, "2. Consider handing off or consulting a fresh independent agent/session (models seen so far: [%s]) with zero prior context to challenge your assumptions.\n",
					strings.Join(health.TriedFamilies, ", "))
			}
		} else {
			b.WriteString("2. Consider handing off or consulting a fresh cross-family agent/model to challenge your assumptions or implement a cleaner design.\n")
		}
		b.WriteString("3. If you pivot the architecture or hand off, record the rationale with `wp loop reassess --summary \"...\"` (optional), commit the cleaner design, and run fresh verification. If the task requirements themselves are contradictory or underspecified, file `wp request ask` instead of guessing.\n\n")
	}
	return b.String()
}

func formatLoopStopEscalationReason(l *sessionLoop, head string, health loopHealthReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "persistent loop health failure after grounding and architectural reassessment (%s, HEAD %s; signals: %s)",
		formatLoopRound(l), short7(head), strings.Join(health.signalKinds(), ", "))
	if len(health.HotFiles) > 0 {
		fmt.Fprintf(&b, "; hot files: %s", strings.Join(health.HotFiles[:min(len(health.HotFiles), 4)], ", "))
	}
	return b.String()
}
