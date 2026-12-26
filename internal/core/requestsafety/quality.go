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

// AssessAnswer evaluates a safety model's raw structured answer against the
// deterministic rule hits, reporting factual contract violations and rule
// agreement without brittle heuristic proxies. When promptTruncated is true,
// rule misses are not reported because a rule match may have fallen past the
// prompt truncation budget where the model could not see it.
func AssessAnswer(rules []string, ans ModelAnswer, promptTruncated bool) QualityCheck {
	cleanFlags := CleanFlags(ans.Flags)

	var qc QualityCheck
	if len(rules) > 0 {
		if len(cleanFlags) > 0 {
			qc.RuleAgreement = RuleAgree
		} else if !promptTruncated {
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

	qc.Valid = len(qc.Issues) == 0
	return qc
}
