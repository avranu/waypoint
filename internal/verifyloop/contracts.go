package verifyloop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"
)

// MaxOutputFileBytes caps output JSON files read from worker step directories.
const MaxOutputFileBytes = 16 * 1024 * 1024

// ClearStaleOutput removes any prior output file (or dangling symlink) before
// launching a worker attempt so stale JSON can never satisfy a retried step.
// Returns an error if the path exists and cannot be removed; callers MUST NOT
// launch the worker when ClearStaleOutput fails.
func ClearStaleOutput(filePath string) error {
	if filePath == "" {
		return nil
	}
	err := os.Remove(filePath)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("clear stale output %s: %w", filePath, err)
}

// ReadRegularFileNoFollow opens filePath with O_NOFOLLOW (Unix) / Lstat guard
// (Windows), rejects symlinks and non-regular files, and enforces the 16 MiB cap.
func ReadRegularFileNoFollow(filePath string) (data []byte, exists bool, err error) {
	if filePath == "" {
		return nil, false, nil
	}
	f, openErr := openNoFollowReadOnly(filePath)
	if openErr != nil {
		if errors.Is(openErr, fs.ErrNotExist) {
			return nil, false, nil
		}
		if isSymlinkLoopErr(openErr) {
			return nil, true, fmt.Errorf("refusing to read symlinked output file %s", filePath)
		}
		return nil, true, fmt.Errorf("open output file %s: %w", filePath, openErr)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close output file %s: %w", filePath, closeErr)
		}
	}()

	info, statErr := f.Stat()
	if statErr != nil {
		return nil, true, fmt.Errorf("stat output file %s: %w", filePath, statErr)
	}
	if !info.Mode().IsRegular() {
		return nil, true, fmt.Errorf("output path %s is not a regular file", filePath)
	}
	if info.Size() > MaxOutputFileBytes {
		return nil, true, fmt.Errorf("output file %s exceeds maximum size (%d > %d bytes)", filePath, info.Size(), MaxOutputFileBytes)
	}

	raw, readErr := io.ReadAll(io.LimitReader(f, MaxOutputFileBytes+1))
	if readErr != nil {
		return nil, true, fmt.Errorf("read output file %s: %w", filePath, readErr)
	}
	if len(raw) > MaxOutputFileBytes {
		return nil, true, fmt.Errorf("output file %s grew past maximum size (%d bytes)", filePath, MaxOutputFileBytes)
	}
	return raw, true, nil
}

// ExtractJSONObject extracts a single plain JSON object from filePath (preferred)
// or trailing stdout text via fenced blocks and a bounded O(n) balanced `{...}` scan.
// Rejects symlinks, arrays, primitives, and malformed JSON.
func ExtractJSONObject(filePath, stdoutTail string) (json.RawMessage, string, error) {
	if filePath != "" {
		data, exists, err := ReadRegularFileNoFollow(filePath)
		if exists {
			if err != nil {
				return nil, "", err
			}
			raw, ok := parseSingleJSONObject(data)
			if !ok {
				return nil, "", fmt.Errorf("output file %s is not a valid plain JSON object", filePath)
			}
			return raw, "file", nil
		}
	}

	text := strings.TrimSpace(stdoutTail)
	if text == "" {
		return nil, "", fmt.Errorf("no output file written and stdout empty")
	}

	budget := max(256*1024, len(text)*4)

	fenced := extractFencedBlocks(text)
	for i := len(fenced) - 1; i >= 0; i-- {
		block := fenced[i]
		if budget < len(block) {
			break
		}
		budget -= len(block)
		if raw, ok := parseSingleJSONObject([]byte(block)); ok {
			return raw, "stdout_fence", nil
		}
	}

	if strings.HasPrefix(text, "{") && strings.HasSuffix(text, "}") {
		if raw, ok := parseSingleJSONObject([]byte(text)); ok {
			return raw, "stdout_scan", nil
		}
	}

	found, endedInStr, firstUnclosed := scanJSONCandidates(text, 0, &budget)
	if found != nil {
		return found, "stdout_scan", nil
	}
	if endedInStr && firstUnclosed >= 0 && firstUnclosed+1 < len(text) {
		found, _, _ = scanJSONCandidates(text, firstUnclosed+1, &budget)
		if found != nil {
			return found, "stdout_scan", nil
		}
	}

	return nil, "", fmt.Errorf("could not extract a plain JSON object from output")
}

func parseSingleJSONObject(data []byte) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, false
	}
	if !json.Valid(trimmed) {
		return nil, false
	}
	// Ensure there are no trailing tokens after the first JSON value (e.g. `{}{}`).
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, false
	}
	// Decode the whole object to verify it is a single root object.
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, false
	}
	return append(json.RawMessage(nil), trimmed...), true
}

func extractFencedBlocks(text string) []string {
	var blocks []string
	pos := 0
	for pos < len(text) {
		openRel := strings.Index(text[pos:], "```")
		if openRel < 0 {
			break
		}
		bodyStart := pos + openRel + 3
		if bodyStart+4 <= len(text) && strings.EqualFold(text[bodyStart:bodyStart+4], "json") {
			bodyStart += 4
		}
		closeRel := strings.Index(text[bodyStart:], "```")
		if closeRel < 0 {
			break
		}
		block := strings.TrimSpace(text[bodyStart : bodyStart+closeRel])
		if block != "" {
			blocks = append(blocks, block)
		}
		pos = bodyStart + closeRel + 3
	}
	return blocks
}

func nextNonWSByte(text string, idx int) byte {
	for i := idx; i < len(text); i++ {
		c := text[i]
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			return c
		}
	}
	return 0
}

func scanJSONCandidates(text string, startIndex int, budget *int) (json.RawMessage, bool, int) {
	type span struct {
		start int
		end   int
	}
	var stack []int
	var candidates []span
	inStr := false
	esc := false

	for i := startIndex; i < len(text); i++ {
		ch := text[i]
		if inStr {
			if esc {
				esc = false
			} else if ch == '\\' {
				esc = true
			} else if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			if len(stack) > 0 {
				inStr = true
			}
		case '{':
			stack = append(stack, i)
		case '}':
			if len(stack) > 0 {
				s := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				candidates = append(candidates, span{start: s, end: i + 1})
			}
		}
	}

	for i := len(candidates) - 1; i >= 0; i-- {
		c := candidates[i]
		firstInner := nextNonWSByte(text, c.start+1)
		if firstInner != '"' && firstInner != '}' {
			continue
		}
		n := c.end - c.start
		if *budget < n {
			break
		}
		*budget -= n
		if raw, ok := parseSingleJSONObject([]byte(text[c.start:c.end])); ok {
			return raw, false, -1
		}
	}

	firstUnclosed := -1
	if len(stack) > 0 {
		firstUnclosed = stack[0]
	}
	return nil, inStr, firstUnclosed
}

// EnvelopeRules defines fail-closed validation constraints for ValidateEnvelope.
type EnvelopeRules struct {
	StageLabel             string
	AllowedVerdicts        []string
	UppercaseVerdict       bool
	MinSummaryLength       int // defaults to 20 when 0; negative disables minimum length check
	RequireEvidence        bool
	LowConfidenceDowngrade map[string]string
}

// ValidateEnvelope parses and validates a StageEnvelope fail-closed:
//   - rejects non-object JSON or final != true
//   - requires a non-empty verdict matching AllowedVerdicts (when provided)
//   - requires confidence in high|medium|low
//   - enforces summary length and optional evidence presence
//   - automatically downgrades low-confidence verdicts per LowConfidenceDowngrade
func ValidateEnvelope(raw json.RawMessage, rules EnvelopeRules) (*StageEnvelope, error) {
	label := rules.StageLabel
	if label == "" {
		label = "Stage"
	}

	var env StageEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("%s output invalid: %w", label, err)
	}
	if !env.Final {
		return nil, fmt.Errorf("%s output missing required \"final\": true marker (provisional draft rejected)", label)
	}

	verdict := strings.TrimSpace(env.Verdict)
	if rules.UppercaseVerdict {
		verdict = strings.ToUpper(verdict)
	}
	if verdict == "" {
		return nil, fmt.Errorf("%s output missing required verdict", label)
	}
	if len(rules.AllowedVerdicts) > 0 {
		matched := false
		for _, allowed := range rules.AllowedVerdicts {
			if verdict == allowed {
				matched = true
				break
			}
		}
		if !matched {
			return nil, fmt.Errorf("invalid %s verdict %q; expected one of %s", label, verdict, strings.Join(rules.AllowedVerdicts, ", "))
		}
	}

	conf, ok := ParseConfidence(string(env.Confidence))
	if !ok {
		return nil, fmt.Errorf("invalid confidence %q; expected high|medium|low", env.Confidence)
	}

	summary := strings.TrimSpace(env.Summary)
	minSummary := rules.MinSummaryLength
	if minSummary == 0 {
		minSummary = 20
	}
	if minSummary > 0 && len(summary) < minSummary {
		return nil, fmt.Errorf("%s summary must be a substantive explanation (>=%d chars, got %d)", label, minSummary, len(summary))
	}

	if rules.RequireEvidence {
		if len(env.Evidence) == 0 {
			return nil, fmt.Errorf("%s evidence must be a non-empty list of citations", label)
		}
		for i, ev := range env.Evidence {
			if len(strings.TrimSpace(ev)) < 8 {
				return nil, fmt.Errorf("%s evidence[%d] must contain concrete detail (>=8 chars)", label, i)
			}
		}
	}

	env.Verdict = verdict
	env.OriginalVerdict = verdict
	env.Confidence = conf
	env.Summary = summary

	if conf == ConfidenceLow && len(rules.LowConfidenceDowngrade) > 0 {
		if downgraded, exists := rules.LowConfidenceDowngrade[verdict]; exists && downgraded != "" {
			env.Verdict = downgraded
			env.Downgraded = true
			env.Summary = fmt.Sprintf("[Auto-downgraded from low-confidence %s] %s", verdict, summary)
		}
	}

	return &env, nil
}

var rateLimitPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)free usage limit reached`),
	regexp.MustCompile(`(?i)switch to an opencode go model`),
	regexp.MustCompile(`(?i)(?:http|status|code|error)[\s:=]+429\b`),
	regexp.MustCompile(`(?i)429\s+too many requests`),
	regexp.MustCompile(`(?i)rate[_\s-]?limit(?:ed)?[_\s-]*(?:exceeded|reached|error)`),
	regexp.MustCompile(`(?i)too many requests[\s.:!]*(?:please try again|retry|from)`),
	regexp.MustCompile(`(?i)quota\s+exceeded`),
	regexp.MustCompile(`(?i)insufficient[_\s-]?quota`),
}

// DetectRateLimit checks worker output for explicit provider free-tier or HTTP
// quota exhaustion messages while avoiding false positives on prose mentioning
// bare numbers like "429" or "rate limit".
func DetectRateLimit(outputText string) (bool, string) {
	if outputText == "" {
		return false, ""
	}
	for _, re := range rateLimitPatterns {
		if m := re.FindString(outputText); m != "" {
			return true, m
		}
	}
	return false, ""
}

// BuildRecoveryPrompt constructs a constrained JSON-only recovery prompt after
// a worker exits cleanly without producing a valid final envelope.
func BuildRecoveryPrompt(outputFile, validationErr string, readOnly bool) string {
	lines := []string{
		"Your previous response did not produce a valid final JSON object.",
		fmt.Sprintf("Validation error: %s", validationErr),
		fmt.Sprintf("Write ONLY a valid plain JSON object to %s (and also print it in a ```json code block) with \"final\": true matching the exact schema requested.", outputFile),
	}
	if readOnly {
		lines = append(lines, "Do not modify any repository files. If you are unsure, choose the fail-closed conservative verdict.")
	} else {
		lines = append(lines, "If verification is incomplete or uncertain, choose the fail-closed conservative verdict.")
	}
	return strings.Join(lines, "\n")
}
