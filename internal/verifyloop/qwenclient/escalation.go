package qwenclient

import (
	"fmt"
	"math"
	"path"
	"slices"
	"strings"
)

// DefaultFrontierModel is the target frontier reviewer model when local Qwen4
// judgments must be escalated.
const DefaultFrontierModel = "gemini-4-neon"

// ConfidenceLevel is a coarse qualitative confidence rating emitted by an assessor.
type ConfidenceLevel string

const (
	ConfidenceHigh   ConfidenceLevel = "high"
	ConfidenceMedium ConfidenceLevel = "medium"
	ConfidenceLow    ConfidenceLevel = "low"
)

// Severity classifies the impact of an assessment finding.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityHigh     Severity = "high"
	SeverityMedium   Severity = "medium"
	SeverityLow      Severity = "low"
	SeverityInfo     Severity = "info"
)

// RiskDomain categorizes the operational or security sensitivity of touched files.
type RiskDomain string

const (
	RiskSecurity    RiskDomain = "security"
	RiskAuth        RiskDomain = "auth"
	RiskMigration   RiskDomain = "migration"
	RiskConcurrency RiskDomain = "concurrency"
	RiskPermissions RiskDomain = "permissions"
	RiskDeploy      RiskDomain = "deploy"
	RiskGeneral     RiskDomain = "general"
)

// AssessmentMeta carries the metadata produced by a local Qwen4 assessment for
// deterministic, fail-closed escalation evaluation.
type AssessmentMeta struct {
	Verdict                  string
	Severity                 Severity
	Confidence               float64
	ConfidenceLabel          ConfidenceLevel
	Evidence                 []string
	Files                    []string
	ModelRequestedEscalation bool
	ModelEscalationReason    string
	Truncated                bool
	EndpointUnavailable      bool
}

// EscalationPolicy defines the thresholds and path rules governing when a
// local Qwen4 judgment must be escalated to a frontier model.
type EscalationPolicy struct {
	TargetModel               string
	MinConfidence             float64
	HighSeverityMinConfidence float64
	EscalateHighSeverity      bool
	RequireEvidence           bool
	HighStakesPathPatterns    []string
}

// EscalationDecision is the deterministic outcome of EvaluateEscalation.
type EscalationDecision struct {
	EscalateToFrontier bool
	TargetModel        string
	Reasons            []string
	RiskDomains        []RiskDomain
}

// DefaultPolicy returns the standard fail-closed escalation policy.
func DefaultPolicy() EscalationPolicy {
	return EscalationPolicy{
		TargetModel:               DefaultFrontierModel,
		MinConfidence:             0.75,
		HighSeverityMinConfidence: 0.90,
		EscalateHighSeverity:      true,
		RequireEvidence:           true,
		HighStakesPathPatterns: []string{
			"auth",
			"security",
			"migration",
			"permissions",
			"crypto",
			"deploy",
			"guard",
			"policy",
		},
	}
}

// StrictPolicy returns a heightened fail-closed escalation policy suitable for
// release gates and security-sensitive verification loops.
func StrictPolicy() EscalationPolicy {
	p := DefaultPolicy()
	p.MinConfidence = 0.85
	p.HighSeverityMinConfidence = 0.95
	p.HighStakesPathPatterns = append(p.HighStakesPathPatterns,
		"secret",
		"token",
		"session",
		"rbac",
		"acl",
		"mutex",
		"lock",
		"schema",
		"actor",
	)
	return p
}

// EvaluateEscalation deterministically decides whether a local Qwen4 judgment
// must be escalated to the frontier model. It fails closed on offline endpoints,
// truncated responses, missing/invalid confidence, missing evidence or verdict,
// model self-escalation requests, high/critical severity findings, and
// high-stakes file paths.
func EvaluateEscalation(meta AssessmentMeta, policy EscalationPolicy) EscalationDecision {
	targetModel := strings.TrimSpace(policy.TargetModel)
	if targetModel == "" {
		targetModel = DefaultFrontierModel
	}

	minConfidence := policy.MinConfidence
	if minConfidence <= 0 || minConfidence > 1 || math.IsNaN(minConfidence) {
		minConfidence = DefaultPolicy().MinConfidence
	}
	highSevMinConfidence := policy.HighSeverityMinConfidence
	if highSevMinConfidence <= 0 || highSevMinConfidence > 1 || math.IsNaN(highSevMinConfidence) {
		highSevMinConfidence = DefaultPolicy().HighSeverityMinConfidence
	}
	if highSevMinConfidence < minConfidence {
		highSevMinConfidence = minConfidence
	}

	var reasons []string

	if meta.EndpointUnavailable {
		reasons = append(reasons, "local Qwen4 endpoint unavailable")
	}
	if meta.Truncated {
		reasons = append(reasons, "local Qwen4 response was truncated")
	}
	if meta.ModelRequestedEscalation {
		if r := strings.TrimSpace(meta.ModelEscalationReason); r != "" {
			reasons = append(reasons, fmt.Sprintf("model requested escalation: %s", r))
		} else {
			reasons = append(reasons, "model requested escalation")
		}
	}

	if strings.TrimSpace(meta.Verdict) == "" {
		reasons = append(reasons, "missing assessment verdict")
	}

	// Confidence checks (fail-closed on NaN, Inf, <=0, >1, or low label).
	switch {
	case math.IsNaN(meta.Confidence) || math.IsInf(meta.Confidence, 0) || meta.Confidence <= 0 || meta.Confidence > 1:
		reasons = append(reasons, fmt.Sprintf("invalid or missing confidence score (%v)", meta.Confidence))
	case meta.Confidence < minConfidence:
		reasons = append(reasons, fmt.Sprintf("confidence %.2f below minimum threshold %.2f", meta.Confidence, minConfidence))
	}

	if label := ConfidenceLevel(strings.ToLower(strings.TrimSpace(string(meta.ConfidenceLabel)))); label != "" {
		switch label {
		case ConfidenceLow:
			reasons = append(reasons, "confidence label is low")
		case ConfidenceMedium, ConfidenceHigh:
		default:
			reasons = append(reasons, fmt.Sprintf("unrecognized confidence label %q", meta.ConfidenceLabel))
		}
	}

	// Severity checks.
	sev := Severity(strings.ToLower(strings.TrimSpace(string(meta.Severity))))
	switch sev {
	case SeverityCritical, SeverityHigh:
		if policy.EscalateHighSeverity {
			reasons = append(reasons, fmt.Sprintf("severity %q requires frontier review", sev))
		} else if !math.IsNaN(meta.Confidence) && !math.IsInf(meta.Confidence, 0) && meta.Confidence > 0 && meta.Confidence < highSevMinConfidence {
			reasons = append(reasons, fmt.Sprintf("severity %q confidence %.2f below high-severity threshold %.2f", sev, meta.Confidence, highSevMinConfidence))
		}
	case SeverityMedium, SeverityLow, SeverityInfo, "":
	default:
		reasons = append(reasons, fmt.Sprintf("unrecognized severity %q", meta.Severity))
	}

	// Evidence checks.
	if policy.RequireEvidence && countNonEmpty(meta.Evidence) == 0 {
		reasons = append(reasons, "no supporting evidence provided")
	}

	// High-stakes path checks and risk domain classification.
	domains := classifyRiskDomains(meta.Files)
	matchedPaths := matchHighStakesPaths(meta.Files, policy.HighStakesPathPatterns)
	for _, m := range matchedPaths {
		reasons = append(reasons, fmt.Sprintf("high-stakes path %q matched pattern %q", m.file, m.pattern))
	}

	return EscalationDecision{
		EscalateToFrontier: len(reasons) > 0,
		TargetModel:        targetModel,
		Reasons:            reasons,
		RiskDomains:        domains,
	}
}

func countNonEmpty(items []string) int {
	n := 0
	for _, item := range items {
		if strings.TrimSpace(item) != "" {
			n++
		}
	}
	return n
}

type pathMatch struct {
	file    string
	pattern string
}

func normalizeMatchPath(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(strings.ToLower(s), "\\", "/")
	cleaned := path.Clean(s)
	if cleaned == "." {
		return ""
	}
	return strings.TrimPrefix(cleaned, "./")
}

func matchHighStakesPaths(files, patterns []string) []pathMatch {
	if len(files) == 0 || len(patterns) == 0 {
		return nil
	}
	var matches []pathMatch
	for _, f := range files {
		norm := normalizeMatchPath(f)
		if norm == "" {
			continue
		}
		for _, p := range patterns {
			pat := normalizeMatchPath(p)
			if pat == "" {
				continue
			}
			if strings.Contains(norm, pat) {
				matches = append(matches, pathMatch{file: f, pattern: p})
				break
			}
		}
	}
	return matches
}

var domainKeywords = []struct {
	domain   RiskDomain
	keywords []string
}{
	{
		domain:   RiskSecurity,
		keywords: []string{"security", "crypto", "tls", "cert", "secret", "redact", "sanitize", "policy", "guard", "csrf", "xss", "sqlscan"},
	},
	{
		domain:   RiskAuth,
		keywords: []string{"auth", "oauth", "oidc", "jwt", "login", "session", "token", "credential", "sso"},
	},
	{
		domain:   RiskMigration,
		keywords: []string{"migration", "migrate", "schema"},
	},
	{
		domain:   RiskConcurrency,
		keywords: []string{"concurrency", "concurrent", "mutex", "lock", "race", "atomic", "worker", "pool", "scheduler"},
	},
	{
		domain:   RiskPermissions,
		keywords: []string{"permission", "perm", "rbac", "acl", "access", "actor", "role"},
	},
	{
		domain:   RiskDeploy,
		keywords: []string{"deploy", "docker", "k8s", "kube", "helm", "systemd", "terraform", "infra", "ops"},
	},
}

func classifyRiskDomains(files []string) []RiskDomain {
	var domains []RiskDomain
	for _, f := range files {
		norm := normalizeMatchPath(f)
		if norm == "" {
			continue
		}
		for _, entry := range domainKeywords {
			for _, kw := range entry.keywords {
				if strings.Contains(norm, kw) {
					if !slices.Contains(domains, entry.domain) {
						domains = append(domains, entry.domain)
					}
					break
				}
			}
		}
	}
	if len(domains) == 0 {
		return []RiskDomain{RiskGeneral}
	}
	return domains
}
