package bugreports

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/lazyre"
	"git.jmann.me/claude/waypoint/internal/redact"
)

var (
	// plainNameRE validates structural path/symbol/repo/branch/version tokens
	// safe for template and brief rendering (WP-ADR172 §2).
	plainNameRE = lazyre.New(`^[A-Za-z0-9._/@+-]{1,200}$`)
	// modelNameRE validates structural model identifiers (no whitespace/prose).
	modelNameRE = lazyre.New(`^[A-Za-z0-9._/:@+-]{1,120}$`)
	// modelBracketRE and modelOtherRE are what structuralModelName takes out
	// of a recorded model name to make it one modelNameRE accepts.
	modelBracketRE = lazyre.New(`\[[^\]]*\]`)
	modelOtherRE   = lazyre.New(`[^A-Za-z0-9._/:@+-]+`)
	// refRE parses B-12 or KEY:B-12 (project keys are 2-10 alphanumeric chars).
	refRE = lazyre.New(`(?i)^(?:([A-Z][A-Z0-9]{1,9}):)?B-(\d+)$`)
	// shaRE validates git commit SHA strings.
	shaRE = lazyre.New(`^[0-9a-fA-F]{7,64}$`)

	// Prose-safe redaction patterns (WP-ADR172 §5): unlike redact.Command, flag
	// matching requires a leading start/whitespace/delimiter boundary so
	// ordinary hyphenated prose ("per-session cooldown", "multi-key lookup")
	// is preserved while inline secrets and CLI flags are scrubbed.
	secretAssignRE   = lazyre.New(`([A-Za-z_][A-Za-z0-9_-]*)=('[^']*'|"(?:\\.|[^"\\])*"|\S*)`)
	secretFlagRE     = lazyre.New(`(^|[\s(\['"` + "`" + `])(--?[A-Za-z][A-Za-z0-9_-]*)(\s+)('[^']*'|"(?:\\.|[^"\\])*"|[^\s-]\S*)`)
	attachedHeaderRE = lazyre.New(`(^|\s)-H('[^']*'|"(?:\\.|[^"\\])*"|\S+)`)
	attachedUserRE   = lazyre.New(`(^|\s)-u('[^']*'|"(?:\\.|[^"\\])*"|\S+)`)
	authHeaderRE     = lazyre.New(`(?i)\b(authorization\s*:\s*(?:bearer|basic|token)\s+)(\S+)`)
	bearerTokenRE    = lazyre.New(`(?i)\b(bearer\s+)([A-Za-z0-9._+/=-]{8,})`)
	embeddedURLRE    = lazyre.New(`[A-Za-z][A-Za-z0-9+.-]*://[^\s'"` + "`" + `)\]}]+`)

	// Error-class extraction patterns for server-derived fingerprinting.
	panicRE      = lazyre.New(`(?i)\bpanic:\s*([^\n\r]{3,100})`)
	sqliteErrRE  = lazyre.New(`\bSQLITE_[A-Z0-9_]+\b`)
	errnoRE      = lazyre.New(`\b(ECONNREFUSED|ECONNRESET|ETIMEDOUT|ENOENT|ENOSPC|EACCES|EPERM|EPIPE|EADDRINUSE|ENOMEM|EMFILE|EIO|EBUSY)\b`)
	goErrVarRE   = lazyre.New(`\b(Err[A-Z][A-Za-z0-9]{2,40})\b`)
	namedErrRE   = lazyre.New(`\b([A-Z][A-Za-z0-9]{2,40}(?:Error|Exception))\b`)
	knownClassRE = lazyre.New(`(?i)\b(nil pointer dereference|index out of range|slice bounds out of range|concurrent map (?:read and map write|writes)|deadlock|data race|context deadline exceeded|context canceled|database is locked|foreign key constraint failed|unique constraint failed|check constraint failed)\b`)
	httpStatusRE = lazyre.New(`(?i)\b(?:http|status)\s*([45]\d\d)\b`)

	// Normalization scrubbers for error class stability.
	hexAddrRE   = lazyre.New(`\b0x[0-9a-fA-F]+\b`)
	uuidRE      = lazyre.New(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	timestampRE = lazyre.New(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`)
	lineColRE   = lazyre.New(`:\d+(?::\d+)?`)
	digitsRE    = lazyre.New(`\b\d+\b`)
)

// FormatCode returns the short project-local code ("B-12").
func FormatCode(number int) string {
	return fmt.Sprintf("B-%d", number)
}

// FormatRef returns the project-qualified ref ("WP:B-12"), or "B-12" when
// projectKey is empty.
func FormatRef(projectKey string, number int) string {
	k := strings.ToUpper(strings.TrimSpace(projectKey))
	if k == "" {
		return FormatCode(number)
	}
	return fmt.Sprintf("%s:B-%d", k, number)
}

// ParseRef parses "B-12" or "KEY:B-12" into its uppercased project key (empty
// if unqualified) and positive report number.
func ParseRef(ref string) (projectKey string, number int, ok bool) {
	m := refRE.FindStringSubmatch(strings.TrimSpace(ref))
	if m == nil {
		return "", 0, false
	}
	n, err := strconv.Atoi(m[2])
	if err != nil || n <= 0 {
		return "", 0, false
	}
	return strings.ToUpper(m[1]), n, true
}

// IsPlainName reports whether s matches plainNameRE and has no "." or ".."
// path segments.
func IsPlainName(s string) bool {
	if !plainNameRE.MatchString(s) {
		return false
	}
	parts := strings.Split(s, "/")
	return !slices.Contains(parts, ".") && !slices.Contains(parts, "..")
}

// NormalizeRepo canonicalizes a repo slug ("Owner/Repo.git" -> "owner/repo").
func NormalizeRepo(repo string) string {
	s := strings.TrimSpace(repo)
	s = strings.TrimSuffix(s, ".git")
	s = strings.Trim(s, "/")
	return strings.ToLower(s)
}

func validateEnum(noun, raw, def string, allowed ...string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" && def != "" {
		return def, nil
	}
	if slices.Contains(allowed, s) {
		return s, nil
	}
	return "", kernel.Invalid("invalid %s %q", noun, s)
}

func validateKind(s string) (string, error) {
	return validateEnum("bug report kind", s, KindUnknown,
		KindLogic, KindCrash, KindFlaky, KindPerf, KindSecurity, KindData, KindInfra, KindUX, KindUnknown)
}

func validateSeverity(s string) (string, error) {
	return validateEnum("bug report severity", s, SeverityMedium,
		SeverityLow, SeverityMedium, SeverityHigh, SeverityCritical)
}

func validateConfidence(s string) (string, error) {
	return validateEnum("bug report confidence", s, ConfidenceMedium,
		ConfidenceLow, ConfidenceMedium, ConfidenceHigh)
}

func validateEnvironment(s string) (string, error) {
	return validateEnum("bug report environment", s, EnvUnknown,
		EnvLocal, EnvCI, EnvProduction, EnvStaging, EnvUnknown)
}

func validateState(s string) (string, error) {
	return validateEnum("bug report state", s, "",
		StateOpen, StateInvestigating, StateConfirmed, StateFixed, StateDuplicate, StateInvalid, StateStale, StateWithdrawn)
}

func validateSafetyVerdict(s string) (string, error) {
	return validateEnum("safety verdict", s, "",
		SafetyPending, SafetyClear, SafetyHold, SafetyReleased)
}

func isTerminalState(state string) bool {
	switch state {
	case StateConfirmed, StateFixed, StateDuplicate, StateInvalid, StateWithdrawn:
		return true
	}
	return false
}

func validateCommitSHA(field, sha string) (string, error) {
	s := strings.TrimSpace(sha)
	if s == "" {
		return "", nil
	}
	if utf8.RuneCountInString(s) > MaxCommitSHA || !shaRE.MatchString(s) {
		return "", kernel.Invalid("%s must be a 7-64 character hex commit SHA", field)
	}
	return strings.ToLower(s), nil
}

func validatePlainOptional(field, raw string, maxRunes int) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if utf8.RuneCountInString(s) > maxRunes || !IsPlainName(s) {
		return "", kernel.Invalid("%s must be a plain identifier (<= %d chars, matching plainNameRE)", field, maxRunes)
	}
	return s, nil
}

func validateModelName(field, raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if utf8.RuneCountInString(s) > MaxModel || !modelNameRE.MatchString(s) {
		return "", kernel.Invalid("%s must be a valid model identifier (<= %d chars, no whitespace)", field, MaxModel)
	}
	return s, nil
}

func validateEffort(field, raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", nil
	}
	if utf8.RuneCountInString(s) > MaxEffort || !slices.Contains(strength.Efforts, s) {
		return "", kernel.Invalid("invalid %s %q", field, s)
	}
	return s, nil
}

func sortPaths(paths []Path) {
	slices.SortFunc(paths, func(a, b Path) int {
		if c := cmp.Compare(a.Repo, b.Repo); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return cmp.Compare(a.Symbol, b.Symbol)
	})
}

func validatePaths(in []Path) ([]Path, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]Path, 0, len(in))
	type key struct{ repo, path, symbol string }
	seen := make(map[key]bool, len(in))
	for _, p := range in {
		repo := NormalizeRepo(p.Repo)
		if repo != "" {
			if utf8.RuneCountInString(repo) > MaxRepo || !IsPlainName(repo) {
				return nil, kernel.Invalid("invalid repo %q: must match plainNameRE", p.Repo)
			}
		}
		fp := strings.TrimSpace(p.Path)
		if fp == "" {
			return nil, kernel.Invalid("path entry requires a non-empty path")
		}
		if strings.HasPrefix(fp, "/") || strings.HasSuffix(fp, "/") || strings.Contains(fp, "//") || !IsPlainName(fp) {
			return nil, kernel.Invalid("invalid path %q: must be a relative path matching plainNameRE without . or .. segments", p.Path)
		}
		sym := strings.TrimSpace(p.Symbol)
		if sym != "" && !IsPlainName(sym) {
			return nil, kernel.Invalid("invalid symbol %q: must match plainNameRE", p.Symbol)
		}
		k := key{repo: repo, path: fp, symbol: sym}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, Path{Repo: repo, Path: fp, Symbol: sym})
		if len(out) > MaxPaths {
			return nil, kernel.Invalid("at most %d paths are allowed per bug report", MaxPaths)
		}
	}
	sortPaths(out)
	return out, nil
}

// redactText strips secrets from free-text fields via internal/redact rules
// before persistence without corrupting ordinary hyphenated prose (WP-ADR172 §5).
func redactText(s string) string {
	if s == "" {
		return ""
	}
	s = attachedHeaderRE.ReplaceAllString(s, "${1}-H"+redact.Placeholder)
	s = attachedUserRE.ReplaceAllString(s, "${1}-u"+redact.Placeholder)
	s = secretAssignRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := secretAssignRE.FindStringSubmatch(m)
		if redact.SecretKeyRE.MatchString(sub[1]) || strings.EqualFold(sub[1], "header") {
			return sub[1] + "=" + redact.Placeholder
		}
		return m
	})
	s = secretFlagRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := secretFlagRE.FindStringSubmatch(m)
		flag := sub[2]
		if redact.SecretKeyRE.MatchString(flag) || flag == "-H" || flag == "--header" || flag == "-u" || flag == "--user" {
			return sub[1] + flag + sub[3] + redact.Placeholder
		}
		return m
	})
	s = authHeaderRE.ReplaceAllString(s, "${1}"+redact.Placeholder)
	s = bearerTokenRE.ReplaceAllString(s, "${1}"+redact.Placeholder)
	if strings.Contains(s, "://") {
		s = embeddedURLRE.ReplaceAllStringFunc(s, redact.URL)
	}
	return s
}

func validateAndRedact(field, raw string, maxRunes int, required bool) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		if required {
			return "", kernel.Invalid("%s is required", field)
		}
		return "", nil
	}
	if utf8.RuneCountInString(s) > maxRunes {
		return "", kernel.Invalid("%s exceeds maximum length of %d characters", field, maxRunes)
	}
	red := redactText(s)
	if utf8.RuneCountInString(red) > maxRunes {
		// Redaction placeholder ("•••") can expand a 1-2 char secret slightly;
		// clip safely so SQLite CHECK constraints are never violated on valid input.
		red = kernel.ClipRunes(red, maxRunes)
	}
	return red, nil
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return strings.TrimSpace(s)
}

// ReportSafetyHash computes a canonical SHA-256 digest of all free-text fields
// on a bug report so safety screening and human release verify nothing changed.
func ReportSafetyHash(title, symptom, expected, evidence, repro, hypothesis string) string {
	h := sha256.New()
	for _, part := range []string{title, symptom, expected, evidence, repro, hypothesis} {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SightingSafetyHash computes a canonical SHA-256 digest of a sighting's
// evidence excerpt for independent sighting safety screening.
func SightingSafetyHash(evidenceExcerpt string) string {
	sum := sha256.Sum256([]byte(evidenceExcerpt))
	return hex.EncodeToString(sum[:])
}

// NormalizeErrorClass extracts a stable normalized error class token from
// observed evidence, symptom, and title text for server-derived fingerprinting.
func NormalizeErrorClass(title, symptom, evidence string) string {
	sources := []string{evidence, symptom, title}
	for _, src := range sources {
		if src == "" {
			continue
		}
		if m := sqliteErrRE.FindString(src); m != "" {
			return strings.ToLower(m)
		}
		if m := knownClassRE.FindString(src); m != "" {
			return strings.ToLower(strings.Join(strings.Fields(m), " "))
		}
		if m := panicRE.FindStringSubmatch(src); m != nil {
			if norm := scrubErrorFragment(m[1]); norm != "" {
				return "panic:" + norm
			}
		}
		if m := errnoRE.FindString(src); m != "" {
			return strings.ToLower(m)
		}
		if m := goErrVarRE.FindString(src); m != "" {
			return strings.ToLower(m)
		}
		if m := namedErrRE.FindString(src); m != "" {
			return strings.ToLower(m)
		}
		if m := httpStatusRE.FindStringSubmatch(src); m != nil {
			return "http_" + m[1]
		}
	}
	// Fallback: normalized first line of symptom (or title).
	base := firstNonEmptyLine(symptom)
	if base == "" {
		base = firstNonEmptyLine(title)
	}
	return scrubErrorFragment(base)
}

func scrubErrorFragment(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = timestampRE.ReplaceAllString(s, "")
	s = uuidRE.ReplaceAllString(s, "")
	s = hexAddrRE.ReplaceAllString(s, "")
	s = lineColRE.ReplaceAllString(s, "")
	s = digitsRE.ReplaceAllString(s, "#")
	s = strings.Join(strings.Fields(s), " ")
	return kernel.ClipRunes(s, 80)
}

// ComputeFingerprint derives a server-side deduplication key from normalized
// (kind, repo, primary_path, primary_symbol, normalized_error_class). The
// primary path is chosen deterministically as the lexicographically smallest
// normalized (repo, path, symbol) entry so caller path ordering cannot prevent
// deduplication (WP-ADR172 §6).
func ComputeFingerprint(kind string, paths []Path, title, symptom, evidence string) string {
	var repo, primaryPath, primarySymbol string
	if len(paths) > 0 {
		sorted := make([]Path, len(paths))
		for i, p := range paths {
			sorted[i] = Path{
				Repo:   NormalizeRepo(p.Repo),
				Path:   strings.TrimSpace(p.Path),
				Symbol: strings.TrimSpace(p.Symbol),
			}
		}
		sortPaths(sorted)
		repo = sorted[0].Repo
		primaryPath = sorted[0].Path
		primarySymbol = sorted[0].Symbol
	}
	errClass := NormalizeErrorClass(title, symptom, evidence)
	h := sha256.New()
	for _, part := range []string{
		strings.ToLower(strings.TrimSpace(kind)),
		repo,
		primaryPath,
		primarySymbol,
		errClass,
	} {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	return "fp:" + hex.EncodeToString(h.Sum(nil))[:32]
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(strings.ToLower(strings.TrimSpace(s)))
}
