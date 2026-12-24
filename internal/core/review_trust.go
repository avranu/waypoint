package core

import (
	"context"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/strength"
)

// trustFloor is the lower bound a model's precision must reach to be
// trusted without a verifier on medium/low findings, at the bench quantile's
// mirror (10%). Raised from 0.45 to 0.75 (WP-2086): fast models around 58%
// precision (~40% false positives) still need a verifier.
const trustFloor = 0.75

// trustedReviewerSeeds are the minimum-version frontier seeds trusted until
// measured. Matched as prefixes OR by any newer release in the same ranked
// family (e.g. claude-opus-5-6, claude-opus-5-7, grok-4.8 automatically inherit
// initial trust while being measured under their own version record, WP-2677).
// Limited to frontier models (WP-2086); fast/mid-tier models must earn trust
// through measured precision.
var trustedReviewerSeeds = []string{
	"claude-sonnet-5-5",
	"claude-opus-5-5",
	"claude-fable-5-1",
	"claude-mythos-5-1",
	"grok-4.7",
}

// seedSpellings are the other names providers give a seeded model.
var seedSpellings = strings.NewReplacer("deepseek-v4.1-flash", "deepseek-4.1-flash", "deepseek-v4-1-flash", "deepseek-4.1-flash")

// reviewerTrust answers which models are trusted, per the records of a
// moment.
type reviewerTrust struct {
	seeds        []string
	measured     map[string]bool
	resolveAlias func(alias string, at time.Time) string
}

// runnerAliases are the baseline short names the claude CLI takes when no
// live model_alias_history is loaded.
var runnerAliases = map[string]string{"haiku": "claude-haiku-5-5", "sonnet": "claude-sonnet-5-5", "opus": "claude-opus-5-5"}

// runnerModelWith is the model in a runner entry's name ("claude sonnet
// (runner)", runnerEntryName); any other name is already the model.
func runnerModelWith(name string, resolve func(string, time.Time) string, at time.Time) string {
	entry, ok := strings.CutSuffix(strings.TrimSpace(name), " (runner)")
	if !ok {
		return name
	}
	_, model, _ := strings.Cut(entry, " ")
	if resolve != nil {
		if full := resolve(model, at); full != "" {
			return full
		}
	}
	if full, ok := runnerAliases[model]; ok {
		return full
	}
	return model
}

// normalizeClaudeDots maps Claude's dot version spelling ("claude-opus-5.6")
// to the dash spelling ("claude-opus-5-6") so gateway and runner spellings
// share one trust record and match dash-spelled seeds.
func normalizeClaudeDots(m string) string {
	if strings.HasPrefix(m, "claude-") {
		return strings.ReplaceAll(m, ".", "-")
	}
	return m
}

// canonicalTrustKey strips effort suffixes and 8-digit dated snapshot suffixes
// and normalizes Claude dot/dash version spellings so all variants of one
// model version (e.g. claude-opus-5-6-high, anthropic/claude-opus-5.6,
// claude-opus-5-6-20261222) share a single measurement record while remaining
// separate from older versions (claude-opus-5-5).
func canonicalTrustKey(m string) string {
	base, _ := strength.SplitEffort(m)
	base = strings.TrimSpace(aliasDateSuffixRE.ReplaceAllString(base, ""))
	if base == "" {
		return normalizeClaudeDots(m)
	}
	return normalizeClaudeDots(base)
}

// recordOf is the name a model's findings are counted under, and whether
// that is a seed. Every variant of a seed shares one record, so what is
// measured of one reasoning level or tier decides for all of them. What
// follows the seed must not carry on its version: grok-4.70 isn't grok-4.7.
// A strictly newer release in a seeded family (e.g. claude-opus-5-6 when
// claude-opus-5-5 is seeded) is also seeded, under its own version record so
// any regression is measured independently (WP-2677).
func (t reviewerTrust) recordOf(model string) (string, bool) {
	return t.recordOfAt(model, time.Time{})
}

func (t reviewerTrust) recordOfAt(model string, at time.Time) (string, bool) {
	raw := runnerModelWith(model, t.resolveAlias, at)
	m := normalizeClaudeDots(seedSpellings.Replace(normalizeModel(raw)))
	if t.resolveAlias != nil {
		if full := t.resolveAlias(m, at); full != "" {
			m = normalizeClaudeDots(seedSpellings.Replace(normalizeModel(full)))
		}
	}
	for _, seed := range t.seeds {
		if rest, ok := strings.CutPrefix(m, seed); ok && (rest == "" || !strings.ContainsRune("0123456789.", rune(rest[0]))) {
			return seed, true
		}
	}
	cand := strength.Parse(m, "")
	if cand.Known() && cand.Major > 0 {
		for _, seed := range t.seeds {
			base := strength.Parse(seed, "")
			if !base.Known() || base.Family != cand.Family || base.Major <= 0 {
				continue
			}
			vendor, _, hasVendor := strings.Cut(seed, "-")
			// A minor of 20 or more is taken for a run-on of an older one
			// (grok-4.70 isn't a release after grok-4.7).
			newer := cand.Major > base.Major || (cand.Major == base.Major && cand.Minor > base.Minor && cand.Minor < 20)
			// Require the seed's vendor prefix so third-party distilled models
			// containing a family word (e.g. qwen-claude-5.6-opus-distilled)
			// never inherit frontier trust, and require non-variants (-fast
			// earns trust by measurement).
			if newer && hasVendor && strings.HasPrefix(m, vendor+"-") && !strength.IsVariant(m) {
				return canonicalTrustKey(m), true
			}
		}
	}
	return m, false
}

func (t reviewerTrust) trusts(model string) bool {
	name, seeded := t.recordOf(model)
	if ok, known := t.measured[name]; known {
		return ok
	}
	return seeded
}

// reviewerTrust reads the judged findings of every model. All verifier
// states count: what is being measured is the reviewer, not the arm. Enough
// findings is a count, whatever their age, so old dismissals aren't ignored
// in favor of the seed list; age only weighs them in the precision.
//
// What a verifier dropped before it was posted counts against a model that
// isn't seeded: trust takes its verifier away, so those findings are what it
// would post, and a good record of only what got through proves nothing. A
// seed is trusted until people judge otherwise, so there it is no judgment.
func (s *Service) reviewerTrust(ctx context.Context) (reviewerTrust, error) {
	seeds := s.trustSeeds
	if seeds == nil {
		seeds = trustedReviewerSeeds
	}
	return s.reviewerTrustWith(ctx, seeds, trustFloor)
}

func (s *Service) reviewerTrustWith(ctx context.Context, seeds []string, floor float64) (reviewerTrust, error) {
	resolve := func(alias string, at time.Time) string {
		return s.ResolveModelAliasAt(ctx, alias, at)
	}
	out := reviewerTrust{seeds: seeds, measured: map[string]bool{}, resolveAlias: resolve}
	fs, err := s.judgedFindings(ctx, VerifyKept, VerifyCorrected, VerifySkipped, VerifyTrusted, VerifyDropped, VerifyUnchecked)
	if err != nil {
		return out, err
	}
	type count struct{ useful, falsePos, judged float64 }
	counts := map[string]*count{}
	now := s.now()
	for _, f := range fs {
		var at time.Time
		if f.created > 0 {
			at = msTime(f.created)
		}
		m, seeded := out.recordOfAt(f.model, at)
		if m == "" || (seeded && f.state == FindingDropped && f.verify == VerifyDropped) {
			continue
		}
		c := counts[m]
		if c == nil {
			c = &count{}
			counts[m] = c
		}
		w := armWeight(now, f, f.version, "")
		c.judged++
		if f.useful {
			c.useful += w
		} else {
			c.falsePos += w
		}
	}
	for m, c := range counts {
		if c.judged >= armExploreUnder {
			out.measured[m] = betaQuantile(1-armBenchQ, 1+c.useful, 1+c.falsePos) >= floor
		}
	}
	return out, nil
}

// markTrusted marks the findings a trusted reviewer wrote. A trusted reviewer
// merely agreeing isn't enough: the claim posted is the first reviewer's
// (mergeReviewers), and that is the model the judgment of it is charged to.
// Reading the records failing is no reason to skip a review: its findings
// then go to the verifier, which costs a call and nothing else.
func (s *Service) markTrusted(ctx context.Context, found []Finding) []Finding {
	if len(found) == 0 {
		return found
	}
	trust, err := s.reviewerTrust(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "review: read the reviewers' records; verifying as usual", "err", err)
		return found
	}
	for n := range found {
		if severityRank(found[n].Severity) <= severityRank("high") {
			continue // always verify critical/high findings (WP-2086)
		}
		if trust.trusts(found[n].Model) {
			found[n].Verify = VerifyTrusted
		}
	}
	return found
}
