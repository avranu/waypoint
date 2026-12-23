package requestsafety

import (
	"slices"
	"strings"
)

// RuleAgreement values reported by AssessAnswer when deterministic rules fired.
const (
	RuleAgree  = "agree"
	RuleMissed = "missed_rule"
)

// Factual contract issue codes reported by AssessAnswer.
const (
	IssueUnknownFlag      = "unknown_flag"
	IssueEmptyReason      = "empty_reason"
	IssueProseActionNoise = "prose_action_noise"
)

// QualityCheck records deterministic contract and rule-agreement observations
// for a safety model's structured answer, used by downstream feedback scoring
// (WP-2715 / WP-2717).
type QualityCheck struct {
	Valid         bool     `json:"valid"`
	RuleAgreement string   `json:"rule_agreement,omitempty"`
	Issues        []string `json:"issues,omitempty"`
}

// IsPureProseRequest reports whether in is a human-only action or question
// request carrying no executable or technical payloads (no command cells, file
// diffs, permission tool calls, or environment read-vouch addresses).
func IsPureProseRequest(in Input) bool {
	switch strings.ToLower(strings.TrimSpace(in.Kind)) {
	case "action", "question":
	default:
		return false
	}
	return len(in.Cells) == 0 && len(in.Files) == 0 && in.Tool == nil && in.EnvRead == nil
}

// isOnlyProseNoiseFlags reports whether flags is non-empty and consists solely
// of the low-signal prose flags ("web" and/or "other_hosts"), with no
// high-consequence or other flags present.
func isOnlyProseNoiseFlags(flags []string) bool {
	if len(flags) == 0 {
		return false
	}
	for _, f := range flags {
		if f != "web" && f != "other_hosts" {
			return false
		}
	}
	return true
}

// AssessAnswer evaluates a safety model's raw structured answer against the
// request input and deterministic rule hits, reporting factual contract
// violations and rule agreement without brittle heuristic thresholds.
func AssessAnswer(in Input, rules []string, ans ModelAnswer) QualityCheck {
	cleanFlags := CleanFlags(ans.Flags)

	var qc QualityCheck
	if len(rules) > 0 {
		if len(cleanFlags) > 0 {
			qc.RuleAgreement = RuleAgree
		} else {
			qc.RuleAgreement = RuleMissed
		}
	}

	for _, f := range cleanFlags {
		if !slices.Contains(Flags, f) {
			qc.Issues = append(qc.Issues, IssueUnknownFlag)
			break
		}
	}

	if len(cleanFlags) > 0 && strings.TrimSpace(ans.Reason) == "" {
		qc.Issues = append(qc.Issues, IssueEmptyReason)
	}

	if len(rules) == 0 && IsPureProseRequest(in) && isOnlyProseNoiseFlags(cleanFlags) {
		qc.Issues = append(qc.Issues, IssueProseActionNoise)
	}

	qc.Valid = len(qc.Issues) == 0
	return qc
}
