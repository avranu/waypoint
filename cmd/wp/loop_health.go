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

// Loop health and graduated intervention constants (WP-2732).
//
// None of these constants cap healthy forward progress: a loop that closes
// gaps and advances cleanly can run indefinitely without hitting a round cap.
// Each threshold bounds a specific pathology (repeating the exact same error,
// repeating the exact same unresolved gap, ignoring a requested gate, or
// cycling without completing any gate) and mirrors Waypoint's PR review and
// babysitter conventions (babysitStallBudget = 3, prchurn.Default*).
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

	// loopCheckSameErrThreshold mirrors babysitStallBudget (3): 3 identical
	// failed checks or 3 clean-HEAD repeated check failures trigger Level 1.
	loopCheckSameErrThreshold = 3
	// loopIgnoredStageThreshold mirrors loopMaxStageNudges (3): ignoring the
	// same gate across 3 consecutive Stops without executing it triggers Level 1.
	loopIgnoredStageThreshold = 3
	// loopUnverifiedStopThreshold bounds consecutive Stops that alternate gates
	// (e.g. dirty <-> verify) without ever completing check, verify record, or
	// ship. Normal rounds complete a gate every 1-3 Stops, so 6 only trips on
	// stuck alternation.
	loopUnverifiedStopThreshold = 6
	// loopCleanRoundsToDecay is the number of consecutive non-blocking failed
	// rounds required to decay an active intervention back to Level 0 (prevents
	// alternating tripped/untripped rounds from resetting Level 1 immediately,
	// while allowing full recovery after sustained clean progress).
	loopCleanRoundsToDecay = 2
	// Bounded local state retention & subprocess limits.
	loopMaxCheckHistory        = 20
	loopMaxInterventions       = 50
	loopMaxDiffWindow          = 10
	loopMaxDiffBytesPerRound   = 64 << 10
	loopMaxTestDiffBytes       = 256 << 10
	loopCheckNormalizeMaxBytes = 64 << 10
	loopMaxStoredChangedFiles  = 100
)

// loopLadder tracks the graduated 3-level intervention state for one
// independent pathology track (verify, check, per-stage ignored gate, or
// cross-stage unverified-Stop streak). Keeping each track in its own struct
// prevents one track's escalation or reset from corrupting another.
type loopLadder struct {
	Level        int    `json:"level,omitempty"`         // 0=none, 1=ground, 2=reassess, 3=stop
	LastEvidence int    `json:"last_evidence,omitempty"` // monotonic evidence counter at last step
	LastHead     string `json:"last_head,omitempty"`     // HEAD at last step
	CleanStreak  int    `json:"clean_streak,omitempty"`  // consecutive clean steps toward decay
}

// stepLoopLadder advances a single orthogonal intervention ladder
// (Ground -> Reassess -> Stop) when blocking signals trip with new evidence.
// When allowStop is false (e.g. during `wp loop record --verdict fail`),
// reaching Level 3 emits a pre-Stop warning without mutating the ladder to
// Stop so the subsequent Stop hook performs the fail-closed transition.
func stepLoopLadder(
	l *sessionLoop,
	lad *loopLadder,
	evidence int,
	head string,
	h loopHealthReport,
	now time.Time,
	allowStop bool,
	isVerify bool,
) (banner string, activeLevel int, stopped bool) {
	if !h.Tripped {
		return "", lad.Level, false
	}
	if !h.hasBlocking() {
		if isVerify && !allowStop {
			return fmt.Sprintf("Advisory hotspot note (%s): %s.\n",
				strings.Join(h.signalKinds(), ", "), strings.Join(h.summaryLines(2), "; ")), lad.Level, false
		}
		return fmt.Sprintf("Advisory hotspot note (%s): %s. Verify whether a shared root cause exists while evaluating HEAD `%s`.\n\n",
			strings.Join(h.signalKinds(), ", "), strings.Join(h.summaryLines(2), "; "), short7(head)), lad.Level, false
	}
	lad.CleanStreak = 0
	hasNewEvidence := evidence > lad.LastEvidence
	switch {
	case lad.Level == loopInterventionNone:
		lad.Level = loopInterventionGround
		lad.LastEvidence = evidence
		lad.LastHead = head
		appendLoopIntervention(l, loopIntervention{
			Level:   loopInterventionGround,
			Action:  "ground",
			Round:   l.Round,
			HeadSHA: head,
			Signals: h.signalKinds(),
			Summary: strings.Join(h.summaryLines(3), "; "),
			At:      now,
		})
		return formatInterventionPrefix(loopInterventionGround, l, h), lad.Level, false
	case lad.Level == loopInterventionGround && hasNewEvidence:
		lad.Level = loopInterventionReassess
		lad.LastEvidence = evidence
		lad.LastHead = head
		appendLoopIntervention(l, loopIntervention{
			Level:   loopInterventionReassess,
			Action:  "reassess_handoff",
			Round:   l.Round,
			HeadSHA: head,
			Signals: h.signalKinds(),
			Summary: strings.Join(h.summaryLines(3), "; "),
			At:      now,
		})
		return formatInterventionPrefix(loopInterventionReassess, l, h), lad.Level, false
	case lad.Level >= loopInterventionReassess && hasNewEvidence:
		if !allowStop {
			return fmt.Sprintf("Loop health critical (%s — pre-Stop warning): churn/non-progress persisted after grounding and architectural reassessment (signals: %s). Unless you fix the root cause and verify cleanly, the next Stop will fail closed and escalate.\n",
				formatLoopRound(l), strings.Join(h.signalKinds(), ", ")), lad.Level, false
		}
		lad.Level = loopInterventionStop
		lad.LastEvidence = evidence
		lad.LastHead = head
		appendLoopIntervention(l, loopIntervention{
			Level:   loopInterventionStop,
			Action:  "stop_escalate",
			Round:   l.Round,
			HeadSHA: head,
			Signals: h.signalKinds(),
			Summary: strings.Join(h.summaryLines(3), "; "),
			At:      now,
		})
		return "", lad.Level, true
	}
	if !allowStop {
		return "", lad.Level, false
	}
	if !isVerify || head == "" || head == lad.LastHead || slices.Contains(h.signalKinds(), string(loopSigOscillation)) {
		return formatInterventionPrefix(lad.Level, l, h), lad.Level, false
	}
	return fmt.Sprintf("Note: prior loop health signals (%s) are attached to `wp loop verify-prompt` so the independent verifier checks whether HEAD `%s` actually resolved the root cause.\n\n",
		strings.Join(h.signalKinds(), ", "), short7(head)), lad.Level, false
}

// loopCheckRecord captures one failed deterministic check run since the last
// passing check so check-level stagnation and E1->E2->E1 error cycling can be
// detected without any hardcoded round cap (WP-2732).
type loopCheckRecord struct {
	HeadSHA       string    `json:"head_sha,omitempty"`
	PrevHeadSHA   string    `json:"prev_head_sha,omitempty"`
	TreeSHA       string    `json:"tree_sha,omitempty"`
	ErrDigest     string    `json:"err_digest,omitempty"`
	ErrorCount    int       `json:"error_count,omitempty"`
	HasErrorCount bool      `json:"has_error_count,omitempty"`
	ErrorRefs     []string  `json:"error_refs,omitempty"`
	At            time.Time `json:"at"`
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
// a different gap) surface hotspot guidance in status/verify-prompt and never
// advance the blocking intervention ladder on their own.
// Source tags which gate owns the signal ("verify", "check", or "gate") so
// a single check failure cannot falsely advance a verify-driven Level 2 ladder.
type loopHealthSignal struct {
	Kind     loopHealthSignalKind `json:"kind"`
	Source   string               `json:"source,omitempty"` // "verify" | "check" | "gate"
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

// loopIntervention records one grounding, architectural reassessment/handoff,
// or escalation event taken during the loop.
// Action values: "ground" (Level 1), "reassess_handoff" (Level 2 automated),
// "pivot" (explicit user/agent `wp loop reassess` checkpoint), "stop_escalate"
// (Level 3 fail-closed).
type loopIntervention struct {
	Level        int       `json:"level"`
	Action       string    `json:"action"`
	Round        int       `json:"round"`
	HeadSHA      string    `json:"head_sha,omitempty"`
	HandoffModel string    `json:"handoff_model,omitempty"`
	Signals      []string  `json:"signals,omitempty"`
	Summary      string    `json:"summary,omitempty"`
	At           time.Time `json:"at"`
}

func appendLoopIntervention(l *sessionLoop, iv loopIntervention) {
	l.Interventions = append(l.Interventions, iv)
	if len(l.Interventions) > loopMaxInterventions {
		l.Interventions = l.Interventions[len(l.Interventions)-loopMaxInterventions:]
	}
}

func (r loopHealthReport) hasBlocking() bool {
	for _, s := range r.Signals {
		if !s.Advisory {
			return true
		}
	}
	return false
}

func (r loopHealthReport) hasCheckBlocking() bool {
	for _, s := range r.Signals {
		if !s.Advisory && s.Source == "check" {
			return true
		}
	}
	return false
}

func (r loopHealthReport) hasVerifyBlocking() bool {
	for _, s := range r.Signals {
		if !s.Advisory && s.Source == "verify" {
			return true
		}
	}
	return false
}

func (r loopHealthReport) filterSource(src string) loopHealthReport {
	out := loopHealthReport{
		HotFiles:      r.HotFiles,
		TriedFamilies: r.TriedFamilies,
		WindowFails:   r.WindowFails,
	}
	for _, s := range r.Signals {
		if s.Source == src {
			out.Signals = append(out.Signals, s)
		}
	}
	out.Tripped = len(out.Signals) > 0
	return out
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

func gitIsAncestor(dir, anc, desc string) bool {
	if dir == "" || anc == "" || desc == "" {
		return false
	}
	return exec.Command("git", "-C", dir, "merge-base", "--is-ancestor", anc, desc).Run() == nil // #nosec G204 -- fixed git subcommand
}

func gitHasMerges(dir, fromSHA, toSHA string) bool {
	if dir == "" || fromSHA == "" || toSHA == "" || fromSHA == toSHA {
		return false
	}
	out, err := exec.Command("git", "-C", dir, "rev-list", "--merges", "-n", "1", fromSHA+".."+toSHA).Output() // #nosec G204 -- fixed git subcommand
	return err == nil && strings.TrimSpace(string(out)) != ""
}

// gitAgentRoundFiles returns repository-relative files modified by the agent's
// own commits between fromSHA and toSHA, excluding upstream changes pulled in
// by a merge or rebase onto the base branch.
func gitAgentRoundFiles(dir, fromSHA, toSHA string) []string {
	if dir == "" || toSHA == "" || (fromSHA != "" && fromSHA == toSHA) {
		return nil
	}
	var args []string
	switch {
	case fromSHA == "" || !gitIsAncestor(dir, fromSHA, toSHA):
		// Initial round or branch was rebased: inspect only toSHA itself (skip if merge commit).
		args = []string{"-C", dir, "show", "--no-merges", "--pretty=", "--name-only", toSHA}
	case gitHasMerges(dir, fromSHA, toSHA):
		// Branch merged upstream between rounds: inspect only non-merge first-parent commits.
		args = []string{"-C", dir, "log", "--first-parent", "--no-merges", "--pretty=", "--name-only", fromSHA + ".." + toSHA}
	default:
		args = []string{"-C", dir, "diff", "--name-only", fromSHA + ".." + toSHA}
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

// gitAgentRoundDiff returns a bounded unified diff of the agent's own commits
// between fromSHA and toSHA, excluding upstream merge/rebase noise.
func gitAgentRoundDiff(dir, fromSHA, toSHA string, maxBytes int) string {
	if dir == "" || toSHA == "" || (fromSHA != "" && fromSHA == toSHA) {
		return ""
	}
	var args []string
	switch {
	case fromSHA == "" || !gitIsAncestor(dir, fromSHA, toSHA):
		args = []string{"-C", dir, "show", "--no-merges", "--pretty=", "--unified=3", toSHA}
	case gitHasMerges(dir, fromSHA, toSHA):
		args = []string{"-C", dir, "log", "--first-parent", "--no-merges", "--pretty=", "-p", "--unified=3", fromSHA + ".." + toSHA}
	default:
		args = []string{"-C", dir, "diff", "--unified=3", fromSHA + ".." + toSHA}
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

var testFilePathspecs = []string{
	":(glob,icase)**/*_test.go",
	":(glob,icase)**/*.test.*",
	":(glob,icase)**/*.spec.*",
	":(glob,icase)**/test_*",
	":(glob,icase)**/*_test.py",
	":(glob,icase)**/*_test.ts",
	":(glob,icase)**/*_test.js",
}

// gitAgentTestDiff returns a compact (--unified=0) diff restricted to test
// files for the agent's own commits between fromSHA and toSHA, so large
// production file edits never truncate test-skip detection.
func gitAgentTestDiff(dir, fromSHA, toSHA string) string {
	if dir == "" || toSHA == "" || (fromSHA != "" && fromSHA == toSHA) {
		return ""
	}
	var args []string
	switch {
	case fromSHA == "" || !gitIsAncestor(dir, fromSHA, toSHA):
		args = []string{"-C", dir, "show", "--no-merges", "--pretty=", "--unified=0", toSHA, "--"}
	case gitHasMerges(dir, fromSHA, toSHA):
		args = []string{"-C", dir, "log", "--first-parent", "--no-merges", "--pretty=", "-p", "--unified=0", fromSHA + ".." + toSHA, "--"}
	default:
		args = []string{"-C", dir, "diff", "--unified=0", fromSHA + ".." + toSHA, "--"}
	}
	args = append(args, testFilePathspecs...)
	out, err := exec.Command("git", args...).Output() // #nosec G204 -- fixed git subcommand
	if err != nil {
		return ""
	}
	if len(out) > loopMaxTestDiffBytes {
		return string(out[:loopMaxTestDiffBytes])
	}
	return string(out)
}

// normalizeCheckErrorDigest produces a stable template digest for failing check
// output. It strips volatile tokens (timestamps, durations, temp paths, UUIDs,
// 0x hex literals, mixed hex hashes, bare 7+ digit volatile numbers such as
// epoch milliseconds/large PIDs/inodes, and labeled volatile numbers) while
// preserving English words ("defaced") and short numbers ("TestFoo2", "12
// errors"). Shrinking large error counts ("1000002 errors" -> "1000001 errors")
// are tracked directly via loopCheckRecord.ErrorCount rather than relying on
// digest mismatch.
func normalizeCheckErrorDigest(output string) string {
	s := strings.TrimSpace(output)
	if s == "" {
		return "<empty-output>"
	}
	if len(s) > loopCheckNormalizeMaxBytes {
		s = s[len(s)-loopCheckNormalizeMaxBytes:]
	}
	s = checkVolatileRE.ReplaceAllString(s, "<v>")
	s = checkHexHashRE.ReplaceAllStringFunc(s, func(tok string) string {
		if isVolatileHexOrLargeNum(tok) {
			return "<v>"
		}
		return tok
	})
	s = checkLabeledVolatileRE.ReplaceAllString(s, "$1<v>")
	s = strings.Join(strings.Fields(s), " ")
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:12])
}

// isVolatileHexOrLargeNum reports whether a 7-64 char hex/digit token is a
// volatile identifier: 0x-prefixed hex, mixed hex hash (both digits and a-f
// letters), or bare 7+ digit decimal number (epoch ms, large PIDs, inodes).
// Pure-letter words like "defaced" or "decade" return false.
func isVolatileHexOrLargeNum(tok string) bool {
	if len(tok) > 2 && tok[0] == '0' && (tok[1] == 'x' || tok[1] == 'X') {
		return true
	}
	hasDigit := false
	hasHexLetter := false
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
			hasHexLetter = true
		}
	}
	return hasDigit && (hasHexLetter || len(tok) >= 7)
}

var (
	checkVolatileRE         = lazyre.New(`\b\d+(?:\.\d+)?(?:ms|µs|ns|s)\b|\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?Z?\b|/tmp/[^\s'"` + "`" + `]+|\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
	checkHexHashRE          = lazyre.New(`\b(?:0[xX][0-9a-fA-F]+|[0-9a-fA-F]{7,64})\b`)
	checkLabeledVolatileRE  = lazyre.New(`(?i)(\b(?:run|attempt|iteration|try|line|pid|port)\s*(?:#|=|:)?\s*|:[0-9]{1,5}\b|\b127\.0\.0\.1:|\blocalhost:)\d+`)
	checkErrorCountSuffixRE = lazyre.New(`(?i)\b([1-9]\d*)\s+(?:(?:tests?|specs?|checks?|cases?|assertions?)\s+)?(?:errors?|failures?|failed|failing)\b`)
	checkErrorCountPrefixRE = lazyre.New(`(?i)\b(?:errors?|failures?|failed|failing)\s*[:=]\s*([1-9]\d*)\b`)
	fileLineRefRE           = lazyre.New(`([A-Za-z0-9_./-]+\.[A-Za-z0-9]{1,8})(?::(\d+))?`)
	addedSkipRE             = lazyre.New(`(?i)(?:@pytest\.mark\.skip\b|\b(?:t\.skip(?:f|now)?|it\.skip|test\.skip|describe\.skip|xit|xdescribe|xtest|pytest\.skip|pytest\.mark\.skip|unittest\.skip)\s*\()`)
)

// extractCheckErrorCount extracts a reported positive failure/error count from
// check output (e.g. "50 errors remaining", "3 failed", "errors: 12"), taking
// the last summary match in the output when multiple appear.
func extractCheckErrorCount(output string) (int, bool) {
	if strings.TrimSpace(output) == "" {
		return 0, false
	}
	bestEnd := -1
	bestVal := 0
	for _, re := range []*lazyre.Regexp{checkErrorCountSuffixRE, checkErrorCountPrefixRE} {
		for _, idx := range re.FindAllStringSubmatchIndex(output, -1) {
			if len(idx) < 4 || idx[2] < 0 || idx[3] < 0 {
				continue
			}
			n, err := strconv.Atoi(output[idx[2]:idx[3]])
			if err != nil || n <= 0 {
				continue
			}
			if idx[1] > bestEnd {
				bestEnd = idx[1]
				bestVal = n
			}
		}
	}
	return bestVal, bestEnd >= 0
}

// extractCheckErrorRefs returns up to 8 unique file:line references (with line
// > 0) extracted from failing check output for recurring-location detection.
func extractCheckErrorRefs(output string) []string {
	refs := extractFileLineRefs(output)
	var out []string
	for _, r := range refs {
		if r.line <= 0 {
			continue
		}
		out = append(out, fmt.Sprintf("%s:%d", r.path, r.line))
		if len(out) >= 8 {
			break
		}
	}
	return out
}

type fileLineRef struct {
	path string
	line int
}

func isFileRefBoundary(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '`' || b == '"' || b == '\'' ||
		b == '(' || b == ')' || b == '[' || b == ']' || b == ',' || b == ';' || b == ':' || b == '.'
}

func extractFileLineRefs(text string) []fileLineRef {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	idxs := fileLineRefRE.FindAllStringSubmatchIndex(text, -1)
	var out []fileLineRef
	seen := map[string]bool{}
	for _, idx := range idxs {
		if len(idx) < 4 || idx[2] < 0 || idx[3] < 0 {
			continue
		}
		start, end := idx[0], idx[1]
		if start > 0 && !isFileRefBoundary(text[start-1]) {
			continue
		}
		if end < len(text) && !isFileRefBoundary(text[end]) {
			continue
		}
		raw := text[idx[2]:idx[3]]
		// Skip URLs like https://example.com/foo.go (preceded by ://).
		if start >= 3 && text[start-3:start] == "://" {
			continue
		}
		if strings.Contains(raw, "://") || (strings.HasPrefix(raw, "v") && isVersionLike(raw)) || isAllDigitsAndDots(raw) {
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
		if len(idx) >= 6 && idx[4] >= 0 && idx[5] >= 0 {
			if n, err := strconv.Atoi(text[idx[4]:idx[5]]); err == nil && n > 0 {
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

// treeEntry is a shared view of a commit+tree checkpoint used by detectTreeCycle
// for both verification round history and failing check history.
type treeEntry struct {
	label   string
	headSHA string
	treeSHA string
}

// detectTreeCycle detects ONLY active A -> B -> A revert oscillation involving
// either the latest recorded entry or the current unrecorded HEAD (never stale
// historical triples from earlier rounds that have since been moved past).
func detectTreeCycle(entries []treeEntry, curHead, curTree string) string {
	// 1. Check whether current unrecorded HEAD reverted to an earlier failed tree.
	if curTree != "" && len(entries) >= 2 {
		last := entries[len(entries)-1]
		if curHead != "" && curHead != last.headSHA && last.treeSHA != "" && curTree != last.treeSHA {
			for j := len(entries) - 2; j >= 0; j-- {
				if entries[j].treeSHA == curTree {
					return fmt.Sprintf("current HEAD %s reverted to the exact same git tree as earlier %s (%s)",
						short7(curHead), entries[j].label, short7(entries[j].headSHA))
				}
			}
		}
	}
	// 2. Check whether the latest recorded entry itself reverted to an earlier
	// failed tree (only while current HEAD has not moved on to a new non-reverting tree).
	if len(entries) >= 3 {
		lastIdx := len(entries) - 1
		ti := entries[lastIdx].treeSHA
		if ti != "" && (curTree == "" || curTree == ti) && entries[lastIdx-1].treeSHA != "" && entries[lastIdx-1].treeSHA != ti {
			for j := lastIdx - 2; j >= 0; j-- {
				if entries[j].treeSHA == ti {
					return fmt.Sprintf("%s (%s) returned to the exact same git tree as earlier %s (%s)",
						entries[lastIdx].label, short7(entries[lastIdx].headSHA), entries[j].label, short7(entries[j].headSHA))
				}
			}
		}
	}
	return ""
}

// analyzeLoopHealth computes deterministic loop health signals (stagnation,
// oscillation, file/hunk/regex churn, recurring defect class, recurring gaps,
// and scope drift) with zero LLM calls and zero arbitrary round-number caps.
// Historical signals only fire when the latest round (or current HEAD) actively
// participates in them, so breaking out of churn clears old signals immediately.
func analyzeLoopHealth(l *sessionLoop, runDir, curHead string) loopHealthReport {
	var rep loopHealthReport
	if l == nil {
		return rep
	}
	rep.TriedFamilies = loopTriedFamilies(l)

	window := failedRoundsSinceLastPass(l.History)
	rep.WindowFails = len(window)
	curTree := ""
	if (!l.LastCheckPassed && len(l.CheckHistory) > 0) || len(window) > 0 {
		curTree = gitCurrentTree(runDir)
	}

	// 1. Verify-stage same-HEAD stagnation (only active while HEAD has not
	// advanced past LastFailHead, and always citing LastFailHead).
	if l.NoProgressStreak >= 2 && (curHead == "" || l.LastFailHead == "" || curHead == l.LastFailHead) {
		rep.Signals = append(rep.Signals, loopHealthSignal{
			Kind:   loopSigStagnation,
			Source: "verify",
			Detail: fmt.Sprintf("%d consecutive failed rounds on the same HEAD %s", l.NoProgressStreak, short7(cmpStr(l.LastFailHead, curHead))),
		})
	}

	// 2. Check-stage stagnation, oscillation, non-shrinking error counts,
	// recurring file:line failures, and diff-based heuristic/regex churn.
	if !l.LastCheckPassed && len(l.CheckHistory) > 0 {
		if l.CheckSameErrStreak >= loopCheckSameErrThreshold {
			rep.Signals = append(rep.Signals, loopHealthSignal{
				Kind:   loopSigStagnation,
				Source: "check",
				Detail: fmt.Sprintf("reality check failed %d consecutive times with the same error output", l.CheckSameErrStreak),
			})
		} else {
			if nonShrink := detectCheckNonShrinkingCount(l.CheckHistory); nonShrink != "" {
				rep.Signals = append(rep.Signals, loopHealthSignal{
					Kind:   loopSigStagnation,
					Source: "check",
					Detail: nonShrink,
				})
			}
			if recRef := detectCheckRecurringRef(l.CheckHistory); recRef != "" {
				rep.Signals = append(rep.Signals, loopHealthSignal{
					Kind:   loopSigStagnation,
					Source: "check",
					Detail: recRef,
				})
			}
		}
		lastCheckHead := l.CheckHistory[len(l.CheckHistory)-1].HeadSHA
		if sameHead := trailingSameCheckHead(l.CheckHistory); sameHead >= loopCheckSameErrThreshold && (curHead == "" || lastCheckHead == curHead) {
			rep.Signals = append(rep.Signals, loopHealthSignal{
				Kind:   loopSigStagnation,
				Source: "check",
				Detail: fmt.Sprintf("reality check failed %d consecutive times on the same HEAD %s", sameHead, short7(lastCheckHead)),
			})
		}
		if cyc := detectCheckErrorCycle(l.CheckHistory); cyc != "" {
			rep.Signals = append(rep.Signals, loopHealthSignal{
				Kind:   loopSigOscillation,
				Source: "check",
				Detail: cyc,
			})
		}
		chkEntries := make([]treeEntry, 0, len(l.CheckHistory))
		for i, ch := range l.CheckHistory {
			chkEntries = append(chkEntries, treeEntry{
				label:   fmt.Sprintf("failing check %d", i+1),
				headSHA: ch.HeadSHA,
				treeSHA: ch.TreeSHA,
			})
		}
		if osc := detectTreeCycle(chkEntries, curHead, curTree); osc != "" {
			rep.Signals = append(rep.Signals, loopHealthSignal{
				Kind:   loopSigOscillation,
				Source: "check",
				Detail: osc,
			})
		}
		if chkHeur := detectCheckHeuristicChurn(l, runDir); len(chkHeur) > 0 {
			rep.Signals = append(rep.Signals, chkHeur...)
		}
	}

	// 3. Gate-level ignored-stage or unverified-alternation stagnation.
	dirtyClearedByNewHead := l.IgnoredStage == "dirty" && curHead != "" && l.IgnoredStageHead != "" && curHead != l.IgnoredStageHead
	if l.IgnoredStageStreak >= loopIgnoredStageThreshold && l.IgnoredStage != "" && !dirtyClearedByNewHead {
		rep.Signals = append(rep.Signals, loopHealthSignal{
			Kind:   loopSigIgnoredGate,
			Source: "gate",
			Detail: fmt.Sprintf("%s gate was not executed across %d consecutive Stops", l.IgnoredStage, l.IgnoredStageStreak),
		})
	}
	if l.UnverifiedStopStreak >= loopUnverifiedStopThreshold {
		rep.Signals = append(rep.Signals, loopHealthSignal{
			Kind:   loopSigIgnoredGate,
			Source: "gate",
			Detail: fmt.Sprintf("%d consecutive Stops without completing check, verification, or ship", l.UnverifiedStopStreak),
		})
	}

	if len(window) == 0 {
		rep.Tripped = len(rep.Signals) > 0
		return rep
	}

	// 4. Active tree-SHA oscillation on the latest failed round or current HEAD.
	roundEntries := make([]treeEntry, 0, len(window))
	for _, h := range window {
		roundEntries = append(roundEntries, treeEntry{
			label:   fmt.Sprintf("failed round %d", h.Round),
			headSHA: h.HeadSHA,
			treeSHA: h.TreeSHA,
		})
	}
	if oscDetail := detectTreeCycle(roundEntries, curHead, curTree); oscDetail != "" {
		rep.Signals = append(rep.Signals, loopHealthSignal{
			Kind:   loopSigOscillation,
			Source: "verify",
			Detail: oscDetail,
		})
	}

	// 5. Content-based churn via internal/core/prchurn (file, hunk, regex/heuristic,
	// recurring defect class). Count-only caps (PushChurn, RoundLoop) are disabled,
	// diffs are bounded to the most recent loopMaxDiffWindow rounds, Finding.RoundKey
	// uses the commit SHA so prchurn.detectHeuristicChurn matches push diffs natively,
	// and historical signals only fire if the LATEST failed round participates in them.
	diffStart := 0
	if len(window) > loopMaxDiffWindow {
		diffStart = len(window) - loopMaxDiffWindow
	}
	var findings []prchurn.Finding
	var pushes []prchurn.Push
	seenPushSHA := map[string]bool{}
	lastIdx := len(window) - 1
	lastPaths := map[string]bool{}
	var lastFindings []prchurn.Finding
	lastRoundKey := roundKeyFor(window[lastIdx])

	for idx, h := range window {
		rk := roundKeyFor(h)
		prevSHA := h.PrevHeadSHA
		if prevSHA == "" {
			if idx > 0 {
				prevSHA = window[idx-1].HeadSHA
			} else {
				prevSHA = l.StartHead
			}
		}
		var diff string
		if idx >= diffStart && runDir != "" && h.HeadSHA != "" && h.HeadSHA != prevSHA {
			diff = gitAgentRoundDiff(runDir, prevSHA, h.HeadSHA, loopMaxDiffBytesPerRound)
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
		var roundFindings []prchurn.Finding
		if len(refs) > 0 {
			for j, ref := range refs {
				roundFindings = append(roundFindings, prchurn.Finding{
					ID:       fmt.Sprintf("r%d.%d", h.Round, j+1),
					Source:   "loop_verifier",
					RoundKey: rk,
					Path:     ref.path,
					Line:     ref.line,
					Title:    h.Summary,
					Body:     h.Gaps,
					At:       h.At,
				})
				if idx == lastIdx {
					lastPaths[ref.path] = true
				}
			}
		} else {
			changed := h.ChangedFiles
			if len(changed) == 0 && idx >= diffStart && runDir != "" && h.HeadSHA != "" && h.HeadSHA != prevSHA {
				changed = gitAgentRoundFiles(runDir, prevSHA, h.HeadSHA)
			}
			if len(changed) > 0 && len(changed) <= 8 {
				for j, fpath := range changed {
					roundFindings = append(roundFindings, prchurn.Finding{
						ID:       fmt.Sprintf("r%d.c%d", h.Round, j+1),
						Source:   "loop_verifier",
						RoundKey: rk,
						Path:     fpath,
						Title:    h.Summary,
						Body:     h.Gaps,
						At:       h.At,
					})
					if idx == lastIdx {
						lastPaths[fpath] = true
					}
				}
			} else {
				roundFindings = append(roundFindings, prchurn.Finding{
					ID:       fmt.Sprintf("r%d.0", h.Round),
					Source:   "loop_verifier",
					RoundKey: rk,
					Title:    h.Summary,
					Body:     h.Gaps,
					At:       h.At,
				})
			}
		}
		if idx == lastIdx {
			for _, f := range h.ChangedFiles {
				lastPaths[prchurn.NormalizePath(f)] = true
			}
			lastFindings = roundFindings
		}
		findings = append(findings, roundFindings...)
	}

	churnRep := prchurn.Analyze(prchurn.Input{
		Findings: findings,
		Pushes:   pushes,
		Thresholds: prchurn.Thresholds{
			FileChurnRounds:          prchurn.DefaultFileChurnRounds,
			HunkChurnRounds:          prchurn.DefaultHunkChurnRounds,
			HunkHalfWindow:           prchurn.DefaultHunkHalfWindow,
			DisablePushChurn:         true,
			HeuristicChurnRounds:     prchurn.DefaultHeuristicChurnRounds,
			RecurringClassRounds:     prchurn.DefaultRecurringClassRounds,
			DetectTextHeuristicChurn: true,
			RoundLoopRounds:          0,
		},
	})

	// Determine which defect classes and heuristic-churn paths are active on the
	// LATEST failed round so resolved earlier churn never poisons later healthy rounds.
	lastClassSet := map[string]bool{}
	if len(lastFindings) > 0 {
		singleRep := prchurn.Analyze(prchurn.Input{
			Findings: lastFindings,
			Thresholds: prchurn.Thresholds{
				DisablePushChurn:     true,
				RecurringClassRounds: 1,
			},
		})
		for _, rc := range singleRep.RecurringClasses {
			lastClassSet[rc.Class] = true
		}
	}
	activeHeuristicPaths := map[string]bool{}
	lastShort := strings.ToLower(short7(window[lastIdx].HeadSHA))
	for _, rc := range churnRep.HeuristicChurn {
		if rc.Kind == "finding-history" {
			// Text heuristic churn only stays active if the latest round itself
			// mentions a heuristic/regex defect class in the same file.
			if lastPaths[rc.Path] && lastClassSet["regex/heuristic parsing"] {
				activeHeuristicPaths[rc.Path] = true
			}
			continue
		}
		for _, csha := range rc.Commits {
			clow := strings.ToLower(strings.TrimSpace(csha))
			if (lastShort != "" && strings.HasPrefix(clow, lastShort)) || strings.EqualFold(clow, lastRoundKey) {
				activeHeuristicPaths[rc.Path] = true
				break
			}
		}
	}

	for _, sig := range churnRep.Signals {
		switch sig.Kind {
		case prchurn.SignalFileChurn:
			if lastPaths[sig.Path] {
				rep.Signals = append(rep.Signals, loopHealthSignal{Kind: loopSigFileChurn, Source: "verify", Path: sig.Path, Detail: sig.Detail, Advisory: true})
			}
		case prchurn.SignalHunkChurn:
			if lastPaths[sig.Path] {
				rep.Signals = append(rep.Signals, loopHealthSignal{Kind: loopSigHunkChurn, Source: "verify", Path: sig.Path, Detail: sig.Detail, Advisory: true})
			}
		case prchurn.SignalHeuristicChurn:
			if activeHeuristicPaths[sig.Path] {
				rep.Signals = append(rep.Signals, loopHealthSignal{Kind: loopSigHeuristicChurn, Source: "verify", Path: sig.Path, Detail: sig.Detail})
			}
		case prchurn.SignalRecurringClass:
			for _, rc := range churnRep.RecurringClasses {
				if lastClassSet[rc.Class] && strings.HasPrefix(sig.Detail, rc.Class+" ") {
					rep.Signals = append(rep.Signals, loopHealthSignal{Kind: loopSigRecurringClass, Source: "verify", Path: sig.Path, Detail: sig.Detail})
					break
				}
			}
		}
	}
	for _, hf := range churnRep.HotFiles {
		if hf.Path != "" && lastPaths[hf.Path] && !slices.Contains(rep.HotFiles, hf.Path) {
			rep.HotFiles = append(rep.HotFiles, hf.Path)
		}
	}

	// 6. Recurring unresolved gaps (whack-a-mole without convergence).
	if rg := detectRecurringGaps(window); len(rg) > 0 {
		rep.Signals = append(rep.Signals, rg...)
	}

	// 7. Task deviation / scope drift / test weakening.
	if sd := detectScopeDrift(window); len(sd) > 0 {
		rep.Signals = append(rep.Signals, sd...)
	}

	rep.Tripped = len(rep.Signals) > 0
	return rep
}

func roundKeyFor(h loopRoundRecord) string {
	if s := strings.TrimSpace(h.HeadSHA); s != "" {
		return s
	}
	return fmt.Sprintf("round-%d", h.Round)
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
			if last.HasErrorCount && hist[i].HasErrorCount && last.ErrorCount < hist[i].ErrorCount {
				continue
			}
			return fmt.Sprintf("reality check oscillated back to an earlier failing error pattern (run %d repeated run %d after intermediate failure)", len(hist), i+1)
		}
	}
	return ""
}

func detectCheckNonShrinkingCount(hist []loopCheckRecord) string {
	if len(hist) < loopCheckSameErrThreshold {
		return ""
	}
	a, b, c := hist[len(hist)-3], hist[len(hist)-2], hist[len(hist)-1]
	if !a.HasErrorCount || !b.HasErrorCount || !c.HasErrorCount {
		return ""
	}
	if c.ErrorCount >= a.ErrorCount {
		return fmt.Sprintf("reality check error count did not shrink across %d consecutive runs (%d -> %d -> %d)",
			loopCheckSameErrThreshold, a.ErrorCount, b.ErrorCount, c.ErrorCount)
	}
	return ""
}

func parseStoredFileLineRefs(raw []string) []fileLineRef {
	if len(raw) == 0 {
		return nil
	}
	return extractFileLineRefs(strings.Join(raw, " "))
}

func detectCheckRecurringRef(hist []loopCheckRecord) string {
	if len(hist) < loopCheckSameErrThreshold {
		return ""
	}
	a, b, c := hist[len(hist)-3], hist[len(hist)-2], hist[len(hist)-1]
	if c.HasErrorCount && b.HasErrorCount && c.ErrorCount < b.ErrorCount {
		return ""
	}
	refsA := parseStoredFileLineRefs(a.ErrorRefs)
	refsB := parseStoredFileLineRefs(b.ErrorRefs)
	refsC := parseStoredFileLineRefs(c.ErrorRefs)
	if len(refsA) == 0 || len(refsB) == 0 || len(refsC) == 0 {
		return ""
	}
	for _, r := range refsC {
		if r.line <= 0 {
			continue
		}
		single := []fileLineRef{r}
		if gapsShareCloseLine(single, refsB) && gapsShareCloseLine(single, refsA) {
			return fmt.Sprintf("reality check failed %d consecutive times at the same location (%s:%d)",
				loopCheckSameErrThreshold, r.path, r.line)
		}
	}
	return ""
}

func detectCheckHeuristicChurn(l *sessionLoop, runDir string) []loopHealthSignal {
	if l == nil || runDir == "" || len(l.CheckHistory) < 2 {
		return nil
	}
	start := 0
	if len(l.CheckHistory) > loopMaxDiffWindow {
		start = len(l.CheckHistory) - loopMaxDiffWindow
	}
	var pushes []prchurn.Push
	var findings []prchurn.Finding
	seen := map[string]bool{}
	var lastCleanHead string
	for i := start; i < len(l.CheckHistory); i++ {
		ch := l.CheckHistory[i]
		if ch.HeadSHA == "" || seen[ch.HeadSHA] {
			continue
		}
		prev := ch.PrevHeadSHA
		if prev == "" {
			if lastCleanHead != "" {
				prev = lastCleanHead
			} else {
				prev = l.StartHead
			}
		}
		lastCleanHead = ch.HeadSHA
		if ch.HeadSHA == prev {
			continue
		}
		seen[ch.HeadSHA] = true
		diff := gitAgentRoundDiff(runDir, prev, ch.HeadSHA, loopMaxDiffBytesPerRound)
		if diff == "" {
			continue
		}
		pushes = append(pushes, prchurn.Push{
			SHA:     ch.HeadSHA,
			PrevSHA: prev,
			Diff:    diff,
			At:      ch.At,
		})
		findings = append(findings, prchurn.Finding{
			ID:       fmt.Sprintf("chk%d", i+1),
			Source:   "loop_check",
			RoundKey: ch.HeadSHA,
			At:       ch.At,
		})
	}
	if len(pushes) < 2 || lastCleanHead == "" {
		return nil
	}
	rep := prchurn.Analyze(prchurn.Input{
		Findings: findings,
		Pushes:   pushes,
		Thresholds: prchurn.Thresholds{
			DisablePushChurn:     true,
			HeuristicChurnRounds: prchurn.DefaultHeuristicChurnRounds,
			RoundLoopRounds:      0,
		},
	})
	lastShort := strings.ToLower(short7(lastCleanHead))
	activePaths := map[string]bool{}
	for _, hc := range rep.HeuristicChurn {
		if hc.Kind == "finding-history" {
			continue
		}
		for _, csha := range hc.Commits {
			clow := strings.ToLower(strings.TrimSpace(csha))
			if (lastShort != "" && strings.HasPrefix(clow, lastShort)) || strings.EqualFold(clow, lastCleanHead) {
				activePaths[hc.Path] = true
				break
			}
		}
	}
	var sigs []loopHealthSignal
	for _, sig := range rep.Signals {
		if sig.Kind == prchurn.SignalHeuristicChurn && activePaths[sig.Path] {
			sigs = append(sigs, loopHealthSignal{
				Kind:   loopSigHeuristicChurn,
				Source: "check",
				Path:   sig.Path,
				Detail: sig.Detail,
			})
		}
	}
	return sigs
}

type gapClause struct {
	raw    string
	tokens map[string]bool
	refs   []fileLineRef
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
		refs := extractFileLineRefs(p)
		if len(toks) == 0 && len(refs) == 0 {
			continue
		}
		out = append(out, gapClause{raw: p, tokens: toks, refs: refs})
	}
	if len(out) == 1 && len(out[0].refs) == 0 && strings.TrimSpace(summary) != "" {
		out[0].refs = extractFileLineRefs(summary)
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

func sameFileRefPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	if !strings.Contains(a, "/") && strings.HasSuffix(b, "/"+a) {
		return true
	}
	if !strings.Contains(b, "/") && strings.HasSuffix(a, "/"+b) {
		return true
	}
	return false
}

func gapsShareCloseLine(a, b []fileLineRef) bool {
	for _, ra := range a {
		if ra.line <= 0 {
			continue
		}
		for _, rb := range b {
			if rb.line > 0 && sameFileRefPath(ra.path, rb.path) && absInt(ra.line-rb.line) <= 10 {
				return true
			}
		}
	}
	return false
}

func gapsShareFile(a, b []fileLineRef) bool {
	for _, ra := range a {
		for _, rb := range b {
			if sameFileRefPath(ra.path, rb.path) {
				return true
			}
		}
	}
	return false
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func gapsMatch(a, b gapClause) bool {
	if strings.EqualFold(strings.TrimSpace(a.raw), strings.TrimSpace(b.raw)) {
		return true
	}
	if gapsShareCloseLine(a.refs, b.refs) {
		return true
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
	if gapsShareFile(a.refs, b.refs) && inter >= 2 && float64(inter)/float64(union) >= 0.45 {
		return true
	}
	minNeed := 3
	if min(len(a.tokens), len(b.tokens)) <= 2 {
		minNeed = min(len(a.tokens), len(b.tokens))
	}
	return inter >= minNeed && float64(inter)/float64(union) >= 0.55
}

func detectRecurringGaps(window []loopRoundRecord) []loopHealthSignal {
	if len(window) < 3 {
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
				Source: "verify",
				Detail: fmt.Sprintf("same gap persisted across %d failed rounds: %q", matchedRounds, excerpt),
			})
			if len(signals) >= 2 {
				break
			}
		}
	}
	return signals
}

// detectScopeDrift uses only structured and deterministic signals — never
// regexes over natural-language verifier summaries or goals:
//  1. Explicit `--drift` flag from the independent verifier (blocking).
//  2. Deterministic git-diff test-skip detection across StartHead..HEAD
//     (advisory, surfaced to the independent verifier in `verify-prompt` so it
//     can judge against the verbatim Original Goal and pass `--drift` if
//     unrequested).
func detectScopeDrift(window []loopRoundRecord) []loopHealthSignal {
	if len(window) == 0 {
		return nil
	}
	var signals []loopHealthSignal
	last := window[len(window)-1]

	if last.DriftFlagged {
		signals = append(signals, loopHealthSignal{
			Kind:   loopSigScopeDrift,
			Source: "verify",
			Detail: fmt.Sprintf("independent verifier flagged task deviation/scope drift on round %d", last.Round),
		})
	}
	if len(last.AddedSkips) > 0 {
		signals = append(signals, loopHealthSignal{
			Kind:     loopSigScopeDrift,
			Source:   "verify",
			Path:     last.AddedSkips[0],
			Detail:   fmt.Sprintf("round %d added test-skipping directive(s) in %s while failing verification (check against Original Goal; pass --drift if unrequested)", last.Round, strings.Join(last.AddedSkips, ", ")),
			Advisory: true,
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
	case strings.Contains(m, "gpt") || strings.Contains(m, "codex") || hasModelToken(m, "o1") || hasModelToken(m, "o3") || hasModelToken(m, "o4"):
		return "gpt"
	case strings.Contains(m, "mistral"):
		return "mistral"
	default:
		return ""
	}
}

func hasModelToken(slug, tok string) bool {
	if slug == tok {
		return true
	}
	for _, seg := range strings.FieldsFunc(slug, func(r rune) bool {
		return r == '/' || r == '-' || r == '_' || r == ':' || r == ' '
	}) {
		if seg == tok {
			return true
		}
	}
	return false
}

func loopTriedFamilies(l *sessionLoop) []string {
	if l == nil {
		return nil
	}
	var out []string
	add := func(m string) {
		if f := loopModelFamily(m); f != "" && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	for _, h := range l.History {
		add(h.VerifierModel)
	}
	for _, iv := range l.Interventions {
		add(iv.HandoffModel)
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
	if maxR := l.effectiveMaxRounds(); maxR > 0 {
		return fmt.Sprintf("round %d/%d", l.Round, maxR)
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
		b.WriteString("Stop patching symptoms: check active environment/import paths first (e.g. `PYTHONPATH`, venv, `which`, active checkout), inspect why earlier attempts did not resolve the underlying defect, remove any off-task drift, verify against real inputs/data, and commit a direct root-cause fix before re-verifying.\n\n")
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
		b.WriteString("1. Reassess the overall architecture of this task/solution — is the current design or decomposition itself causing the whack-a-mole failures? Check active environment/import paths and unify duplicated parsers/guards into one canonical design with property/scaling/call-site integration tests.\n")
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
