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
	IssueUnknownFlag = "unknown_flag"
	IssueEmptyReason = "empty_reason"
)

// QualityCheck records deterministic contract and rule-agreement observations
// for a safety model's structured answer, used by downstream feedback scoring
// (WP-2715 / WP-2717).
type QualityCheck struct {
	Valid         bool     `json:"valid"`
	RuleAgreement string   `json:"rule_agreement,omitempty"`
	Issues        []string `json:"issues,omitempty"`
}

// AssessContract evaluates a safety model's cleaned flags and reason against
// the shared output contract (only known flags from allowedFlags, and a
// non-empty reason whenever any flag is returned). Shared by both request and
// task safety screens.
func AssessContract(allowedFlags, cleanFlags []string, reason string) QualityCheck {
	var qc QualityCheck
	for _, f := range cleanFlags {
		if !slices.Contains(allowedFlags, f) {
			qc.Issues = append(qc.Issues, IssueUnknownFlag)
			break
		}
	}
	if len(cleanFlags) > 0 && strings.TrimSpace(reason) == "" {
		qc.Issues = append(qc.Issues, IssueEmptyReason)
	}
	qc.Valid = len(qc.Issues) == 0
	return qc
}

// AssessAnswer evaluates a request-safety model's raw structured answer against
// the output contract and any high-signal actionable deterministic rules that
// were visible in prompt (excluding prose-only mentions and payloads cut off by
// prompt truncation).
func AssessAnswer(in Input, prompt string, ans ModelAnswer) QualityCheck {
	cleanFlags := CleanFlags(ans.Flags)
	qc := AssessContract(Flags, cleanFlags, ans.Reason)
	if len(MatchVisibleActionableRules(in, prompt)) > 0 {
		if len(cleanFlags) > 0 {
			qc.RuleAgreement = RuleAgree
		} else {
			qc.RuleAgreement = RuleMissed
		}
	}
	return qc
}
