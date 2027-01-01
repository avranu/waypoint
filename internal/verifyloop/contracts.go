package verifyloop

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
)

// ConfidenceLevels enumerates the accepted confidence strings for final envelopes.
var ConfidenceLevels = []string{"high", "medium", "low"}

// EvidenceItem represents one structured citation in a validated LLM stage output.
type EvidenceItem struct {
	Source string `json:"source"`
	Detail string `json:"detail"`
}

// ClearStaleOutput removes any stale output file before launching a worker attempt
// so a prior run's JSON can never satisfy a retried or crashed step.
func ClearStaleOutput(filePath string) {
	if filePath == "" {
		return
	}
	_ = os.Remove(filePath)
}

var fencedJSONRe = regexp.MustCompile("(?is)```(?:json)?\\s*([\\s\\S]*?)```")

// ReadOrExtractJSONObject extracts a plain JSON object from filePath (preferred)
// or trailing stdout text. Rejects arrays, primitives, null, and malformed JSON.
func ReadOrExtractJSONObject(filePath, stdoutTail string) (map[string]any, string, error) {
	if filePath != "" {
		raw, err := os.ReadFile(filePath) // #nosec G304 -- stage output file managed by orchestrator
		if err == nil {
			var parsed any
			if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &parsed); err != nil {
				return nil, "", fmt.Errorf("output file JSON parse error: %w", err)
			}
			obj, ok := parsed.(map[string]any)
			if !ok || obj == nil {
				return nil, "", errors.New("output file is not a plain JSON object")
			}
			return obj, "file", nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, "", fmt.Errorf("output file read error: %w", err)
		}
	}

	text := strings.TrimSpace(stdoutTail)
	if text == "" {
		return nil, "", errors.New("no output file written and stdout empty")
	}

	matches := fencedJSONRe.FindAllStringSubmatch(text, -1)
	for i := len(matches) - 1; i >= 0; i-- {
		var parsed any
		if err := json.Unmarshal([]byte(strings.TrimSpace(matches[i][1])), &parsed); err == nil {
			if obj, ok := parsed.(map[string]any); ok && obj != nil {
				return obj, "stdout_fence", nil
			}
		}
	}

	// Forward scanner: walk left-to-right tracking inStr/esc/brace depth for
	// each top-level '{' candidate. Returns the LAST valid plain JSON object.
	var lastValid map[string]any
	for start := 0; start < len(text); start++ {
		if text[start] != '{' {
			continue
		}
		depth := 0
		inStr := false
		esc := false
		end := -1
		for i := start; i < len(text); i++ {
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
				inStr = true
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					end = i
				}
			}
			if end != -1 || depth < 0 {
				break
			}
		}
		if end == -1 {
			continue
		}
		var parsed any
		if err := json.Unmarshal([]byte(text[start:end+1]), &parsed); err == nil {
			if obj, ok := parsed.(map[string]any); ok && obj != nil {
				lastValid = obj
				start = end // skip past this top-level object
			}
		}
	}
	if lastValid != nil {
		return lastValid, "stdout_scan", nil
	}
	return nil, "", errors.New("could not extract a plain JSON object from output")
}

// ValidateEvidenceList validates structured {source, detail} evidence citations
// and rejects bare strings or shallow citations.
func ValidateEvidenceList(raw any) ([]EvidenceItem, error) {
	if items, ok := raw.([]EvidenceItem); ok {
		if len(items) == 0 {
			return nil, errors.New("evidence must be a non-empty array of {source, detail} citations")
		}
		out := make([]EvidenceItem, 0, len(items))
		for _, it := range items {
			src := strings.TrimSpace(it.Source)
			det := strings.TrimSpace(it.Detail)
			if len(src) < 2 || len(det) < 8 {
				return nil, errors.New("each evidence entry must be an object with concrete source (>=2 chars) and detail (>=8 chars)")
			}
			out = append(out, EvidenceItem{Source: src, Detail: det})
		}
		return out, nil
	}

	slice, ok := raw.([]any)
	if !ok || len(slice) == 0 {
		return nil, errors.New("evidence must be a non-empty array of {source, detail} citations")
	}
	out := make([]EvidenceItem, 0, len(slice))
	for _, entry := range slice {
		m, ok := entry.(map[string]any)
		if !ok || m == nil {
			return nil, errors.New("each evidence entry must be an object with concrete source (>=2 chars) and detail (>=8 chars)")
		}
		src := firstNonEmptyString(m, "source", "ref", "path")
		det := firstNonEmptyString(m, "detail", "quote", "fact", "quote_or_fact")
		if len(src) < 2 || len(det) < 8 {
			return nil, errors.New("each evidence entry must be an object with concrete source (>=2 chars) and detail (>=8 chars)")
		}
		out = append(out, EvidenceItem{Source: src, Detail: det})
	}
	return out, nil
}

// EnvelopeContext passes parsed common fields into EnvelopeOptions.ExtraValidate.
type EnvelopeContext struct {
	Verdict     string
	Confidence  string
	Explanation string
	Evidence    []EvidenceItem
}

// EnvelopeOptions configures ValidateFinalEnvelope for any adapter stage.
type EnvelopeOptions struct {
	StageLabel             string
	Verdicts               []string
	UppercaseVerdict       bool
	SummaryFields          []string
	MinSummaryLength       int
	LowConfidenceDowngrade map[string]string
	ExtraValidate          func(raw map[string]any, ctx EnvelopeContext) (map[string]any, error)
}

// ValidateFinalEnvelope is a generic fail-closed JSON envelope validator usable by any adapter.
func ValidateFinalEnvelope(obj map[string]any, opts EnvelopeOptions) (map[string]any, error) {
	stageLabel := opts.StageLabel
	if stageLabel == "" {
		stageLabel = "Stage"
	}
	summaryFields := opts.SummaryFields
	if len(summaryFields) == 0 {
		summaryFields = []string{"summary"}
	}
	minSummaryLen := opts.MinSummaryLength
	if minSummaryLen <= 0 {
		minSummaryLen = 20
	}

	if obj == nil {
		return nil, fmt.Errorf("%s output must be a plain JSON object", stageLabel)
	}
	if finalVal, ok := obj["final"].(bool); !ok || !finalVal {
		return nil, fmt.Errorf("%s output missing required \"final\": true marker (provisional draft rejected)", stageLabel)
	}

	rawVerdict := strings.TrimSpace(AnyString(obj["verdict"]))
	verdict := rawVerdict
	if opts.UppercaseVerdict {
		verdict = strings.ToUpper(verdict)
	}
	if !slices.Contains(opts.Verdicts, verdict) {
		return nil, fmt.Errorf("invalid %s verdict %q; expected one of %s", stageLabel, verdict, strings.Join(opts.Verdicts, ", "))
	}

	confidence := strings.ToLower(strings.TrimSpace(AnyString(obj["confidence"])))
	if !slices.Contains(ConfidenceLevels, confidence) {
		return nil, fmt.Errorf("invalid confidence %q; expected high|medium|low", confidence)
	}

	explanation := ""
	for _, field := range summaryFields {
		if val := strings.TrimSpace(AnyString(obj[field])); val != "" {
			explanation = val
			break
		}
	}
	if len(explanation) < minSummaryLen {
		return nil, fmt.Errorf("%s must be a substantive explanation (>=%d chars)", summaryFields[0], minSummaryLen)
	}

	ev, err := ValidateEvidenceList(obj["evidence"])
	if err != nil {
		return nil, err
	}

	var extra map[string]any
	if opts.ExtraValidate != nil {
		extra, err = opts.ExtraValidate(obj, EnvelopeContext{
			Verdict:     verdict,
			Confidence:  confidence,
			Explanation: explanation,
			Evidence:    ev,
		})
		if err != nil {
			return nil, err
		}
	}

	downgraded := ""
	if confidence == "low" && opts.LowConfidenceDowngrade != nil {
		if d, ok := opts.LowConfidenceDowngrade[verdict]; ok {
			downgraded = d
		}
	}

	finalVerdict := verdict
	finalSummary := explanation
	if downgraded != "" {
		finalVerdict = downgraded
		finalSummary = fmt.Sprintf("[Auto-downgraded from low-confidence %s] %s", verdict, explanation)
	}

	out := map[string]any{
		"final":                          true,
		"verdict":                        finalVerdict,
		"original_verdict":               verdict,
		"downgraded_from_low_confidence": downgraded != "",
		"confidence":                     confidence,
		summaryFields[0]:                 finalSummary,
		"evidence":                       ev,
	}
	// Preserve any additional summary fields provided by the model (fixes #13223).
	for _, field := range summaryFields[1:] {
		if val := strings.TrimSpace(AnyString(obj[field])); val != "" {
			out[field] = val
		}
	}
	for k, v := range extra {
		out[k] = v
	}
	return out, nil
}

var rateOrQuotaPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)free usage limit reached`),
	regexp.MustCompile(`(?i)switch to an opencode go model`),
	regexp.MustCompile(`(?i)(?:http|status|code|error)[\s:=]+429\b`),
	regexp.MustCompile(`(?i)429\s+too many requests`),
	regexp.MustCompile(`(?i)rate[_\s-]?limit(?:ed)?[_\s-]*(?:exceeded|reached|error)`),
	regexp.MustCompile(`(?i)too many requests[\s.:!]*(?:please try again|retry|from)`),
	regexp.MustCompile(`(?i)quota\s+exceeded`),
	regexp.MustCompile(`(?i)insufficient[_\s-]?quota`),
}

// DetectRateOrQuotaLimit catches explicit provider free-tier or HTTP 429 quota/rate-limit
// errors while avoiding false positives on PR #429 or general discussions of rate limiting.
func DetectRateOrQuotaLimit(outputText string) (bool, string) {
	for _, re := range rateOrQuotaPatterns {
		if m := re.FindString(outputText); m != "" {
			return true, m
		}
	}
	return false, ""
}

// BuildJSONRecoveryPrompt builds a constrained JSON-only recovery prompt after
// a clean-exit schema or grounding validation failure.
func BuildJSONRecoveryPrompt(outputFile, validationError string, readOnly bool) string {
	lines := []string{
		"Your previous response did not produce a valid final JSON object.",
		"Validation error: " + validationError,
		fmt.Sprintf("Write ONLY a valid plain JSON object to %s (and also print it in a ```json code block) with \"final\": true matching the exact schema requested.", outputFile),
	}
	if readOnly {
		lines = append(lines, "Do not modify any repository files. If you are unsure, choose the fail-closed conservative verdict.")
	} else {
		lines = append(lines, "If verification is incomplete or uncertain, choose the fail-closed conservative verdict.")
	}
	return strings.Join(lines, "\n")
}

// AnyString converts common JSON scalar types into a string (nil -> "").
func AnyString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	default:
		return fmt.Sprintf("%v", x)
	}
}

// AnyStringSlice coerces a JSON string slice ([]string or []any) into []string.
func AnyStringSlice(v any) []string {
	switch x := v.(type) {
	case []string:
		out := make([]string, 0, len(x))
		for _, s := range x {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(x))
		for _, elem := range x {
			if t := strings.TrimSpace(AnyString(elem)); t != "" {
				out = append(out, t)
			}
		}
		return out
	default:
		return nil
	}
}

// ExtractEvidenceItems extracts []EvidenceItem from a validated envelope map.
func ExtractEvidenceItems(val map[string]any) []EvidenceItem {
	if val == nil {
		return nil
	}
	if items, ok := val["evidence"].([]EvidenceItem); ok {
		return items
	}
	if items, err := ValidateEvidenceList(val["evidence"]); err == nil {
		return items
	}
	return nil
}

func firstNonEmptyString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s := strings.TrimSpace(AnyString(m[k])); s != "" {
			return s
		}
	}
	return ""
}
