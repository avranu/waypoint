package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/auditreject"
	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/strength"
)

// rejectionVerifySchema is registered in schema_strict_test.go (wplint
// schemachain).
var rejectionVerifySchema = auditreject.Schema

const (
	maxCrossFamilyBatchVerify       = 10
	maxCrossFamilyVerifyConcurrency = 4
	maxCrossFamilyQualifyAttempts   = 4
	rejectionVerifyPerCallTime      = 60 * time.Second
	rejectionVerifyOverallTimeout   = rejectionVerifyPerCallTime * maxCrossFamilyQualifyAttempts
	rejectionVerifyDiffMax          = 8 << 10
)

type rejectionVerifyItem struct {
	ref            findingRef
	finder         strength.Model
	bar            strength.Model
	reason         string
	verdict        strength.Verdict
	authorFamilies []string
}

// refusalReason is the can't-reject cause cited in a verification refusal:
// for a weaker rejecter the strength comparison itself, otherwise the
// cross-family verification — an AtLeast strength reason ("opus is a stronger
// family than sonnet") is not why a strong rejecter's rejection is refused
// when verification fails or disagrees (WP-6055.3).
func (item rejectionVerifyItem) refusalReason() string {
	if item.verdict == strength.Weaker {
		return item.reason
	}
	return "independent cross-family verification"
}

// authorFamiliesOf returns the deduped canonical gateway families present
// in the given author source strings (models, agent names, claimed-by
// values). Every family present in a source counts — a composite
// author_model like "gemini-4-neon-high claude" names both (WP-6066.2) —
// matching the way gatewayExcludeForFamilies matches family words.
func authorFamiliesOf(sources ...string) []string {
	var out []string
	for _, src := range sources {
		low := strings.ToLower(src)
		for _, f := range gatewayFamilies {
			if slices.ContainsFunc(f.words, func(w string) bool { return familyWordIn(low, w) }) && !slices.Contains(out, f.name) {
				out = append(out, f.name)
			}
		}
	}
	return out
}

// auditAuthorFamilies resolves the families a cross-family verifier must not
// come from for an audit (WP-6055.1): the recorded author_model snapshot,
// plus — for stage-review audits, whose snapshot may be empty or stale — the
// live stage author as settleStageFromAudit resolves it: the stage session's
// agent+model and the issue's claimed-by. The stage run is looked up in any
// state (WP-6066.1): after settle it sits in revising/failed with audit_id
// retained, and agents are told to reject findings in exactly those states.
// Read errors propagate; a missing session/issue row (ErrNoRows) is treated
// as absent, not failed.
func (s *Service) auditAuthorFamilies(ctx context.Context, auditID int64, purpose, authorModel string) ([]string, error) {
	sources := []string{authorModel}
	if purpose == AuditStageReview && s.stages != nil {
		run, err := s.stages.StageRunByAuditID(ctx, auditID)
		if err != nil {
			return nil, err
		}
		if run != nil {
			if authSess := run.EffectiveAuthorSessionID(); authSess > 0 {
				var agent, model string
				err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(agent, ''), coalesce(model, '') FROM agent_sessions WHERE id = ?`, authSess).Scan(&agent, &model)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, err
				}
				sources = append(sources, agent, model)
			}
			if run.IssueID > 0 {
				var claimedBy string
				err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(claimed_by, '') FROM issues WHERE id = ?`, run.IssueID).Scan(&claimedBy)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, err
				}
				sources = append(sources, claimedBy)
			}
		}
	}
	return authorFamiliesOf(sources...), nil
}

// verificationSatisfiable reports whether any ranked verifier candidate
// outside the excluded families (the rejecter's and the audit author's)
// passes VerifierMeetsStrength for item (WP-6118.1). Candidates are the
// strength package's per-family representatives: no version or effort
// beyond their names, so tier decides — exactly the existence question.
// When none exists the item is statically unsatisfiable: no call can be
// made to satisfy it, however the gateway answers.
func verificationSatisfiable(item rejectionVerifyItem, rejecter strength.Model) bool {
	excluded := map[string]bool{}
	if fam := modelFamilyOf(rejecter.Name); fam != "" {
		excluded[fam] = true
	}
	for _, fam := range item.authorFamilies {
		excluded[fam] = true
	}
	for _, cand := range strength.RankedFamilyModels() {
		fam := modelFamilyOf(cand.Name)
		if fam == "" || excluded[fam] {
			continue
		}
		if ok, _ := auditreject.VerifierMeetsStrength(cand, item.finder, item.bar); ok {
			return true
		}
	}
	return false
}

// expandLinkedFindings expands multi-model council sibling links
// bidirectionally on q, returning all linked refs and which ones were
// propagated (not directly requested).
func expandLinkedFindings(ctx context.Context, q queryer, refs []findingRef) ([]findingRef, map[findingRef]bool, error) {
	allRefs := slices.Clone(refs)
	propagated := map[findingRef]bool{}
	addLinked := func(sqlQ string, fid int64) error {
		rows, qerr := q.QueryContext(ctx, sqlQ, fid)
		if qerr != nil {
			return qerr
		}
		defer rows.Close()
		for rows.Next() {
			var sr findingRef
			if err := rows.Scan(&sr.audit, &sr.n); err != nil {
				return err
			}
			if !slices.Contains(allRefs, sr) {
				allRefs = append(allRefs, sr)
				propagated[sr] = true
			}
		}
		return rows.Err()
	}
	for _, r := range refs {
		var fid int64
		if qerr := q.QueryRowContext(ctx, `SELECT id FROM code_audit_findings WHERE audit_id = ? AND ordinal = ?`, r.audit, r.n).Scan(&fid); qerr != nil {
			if errors.Is(qerr, sql.ErrNoRows) {
				continue
			}
			return nil, nil, qerr
		}
		if err := addLinked(`SELECT sf.audit_id, sf.ordinal
			FROM code_audit_finding_links l
			JOIN code_audit_findings sf ON sf.id = l.sibling_finding_id
			WHERE l.canonical_finding_id = ?`, fid); err != nil {
			return nil, nil, err
		}
		if err := addLinked(`SELECT f.audit_id, f.ordinal
			FROM code_audit_finding_links l0
			JOIN code_audit_findings f ON f.id = l0.canonical_finding_id
				OR f.id IN (SELECT l1.sibling_finding_id FROM code_audit_finding_links l1 WHERE l1.canonical_finding_id = l0.canonical_finding_id)
			WHERE l0.sibling_finding_id = ?`, fid); err != nil {
			return nil, nil, err
		}
	}
	return allRefs, propagated, nil
}

// rejectionGatewayExclude returns the gateway exclude globs that prevent the
// rejecting agent's own model family from verifying its own rejection.
func rejectionGatewayExclude(rejecterModel string) []string {
	out := gatewayExcludeFor(rejecterModel)
	if modelFamilyOf(rejecterModel) == "gpt" {
		for _, g := range gatewayGPTOSeriesGlobs {
			if !slices.Contains(out, g) {
				out = append(out, g)
			}
		}
	}
	return out
}

// verifierMinTier returns the minimum ranked tier any cross-family verifier or
// withdrawal assessor must satisfy for finder (with optional audit bar).
func verifierMinTier(finder, bar strength.Model) int {
	if !finder.Known() && strength.IsUnrecorded(finder.Name) {
		return strength.TierFlagship
	}
	return max(strength.TierMid, finder.EffectiveFinderTier(bar))
}

// effectiveStrengthRef returns the single known ranked model that
// CompareWithBar / VerifierMeetsStrength compares a verifier against: finder
// when finder is known, bar when finder is a recorded unranked model with a
// known audit bar, and the zero Model otherwise (tier-only).
func effectiveStrengthRef(finder, bar strength.Model) strength.Model {
	if finder.Known() {
		return finder
	}
	if !strength.IsUnrecorded(finder.Name) && bar.Known() {
		return bar
	}
	return strength.Model{}
}

// subTierFamilyGlobs returns gateway exclude globs scoped to a single ranked
// model family (e.g. "sonnet" -> "*sonnet*"), never wider than that family.
// Families whose tokens collide under OpenLLMs substring globbing with either
// higher-tier composite model names (gemini-orchestrator, gemini-pro inside
// Tier-3 gemini-pro-orchestrator-neon) or reasoning effort suffixes (grok-mini,
// gpt-mini, o-mini where "mini" matches "-minimal" in gpt-5.2-minimal,
// o3-minimal, grok-4.7-minimal) return nil so wildcard pre-excludes never
// exclude qualifying models or falsely trip alreadyExcluded; if served,
// dynamic retry excludes the exact served model via excludePatterns instead.
func subTierFamilyGlobs(family string) []string {
	switch family {
	case "haiku":
		return []string{"*haiku*"}
	case "sonnet":
		return []string{"*sonnet*"}
	case "opus":
		return []string{"*opus*"}
	case "gemini-flash":
		return []string{"*gemini*flash*"}
	case "gemini-helium":
		return []string{"*gemini*helium*"}
	case "gemini-carbon":
		return []string{"*gemini*carbon*"}
	case "gemini-argon":
		return []string{"*gemini*argon*"}
	case "gemini-orchestrator", "gemini-pro":
		return nil
	case "gemini-neon":
		return []string{"*gemini*neon*"}
	case "gemini-hydrogen":
		return []string{"*gemini*hydrogen*"}
	case "grok-mini", "gpt-mini", "o-mini":
		return nil
	case "grok":
		return []string{"*grok*"}
	case "gpt-oss":
		return []string{"*gpt-oss*"}
	case "gpt-4":
		return []string{"*gpt-4*"}
	case "gpt":
		return []string{"*gpt*", "*codex*"}
	case "o-series":
		return []string{"*openai/o1*", "*openai/o3*", "*openai/o4*"}
	case "deepseek-flash":
		return []string{"*deepseek*flash*"}
	default:
		return nil
	}
}

// subTierGatewayExcludes derives gateway exclude globs directly from
// strength.RankedFamilyModels() for every ranked family strictly below
// minTier whose representative is not already covered by existing family
// excludes (WP-3014). Every glob is strictly scoped so no qualifying model at
// or above minTier is excluded.
func subTierGatewayExcludes(minTier int, existing []string) []string {
	covered := func(sample string) bool {
		return sample != "" && slices.ContainsFunc(existing, func(g string) bool {
			return gatewayGlobMatch(g, sample)
		})
	}
	var out []string
	for _, rep := range strength.RankedFamilyModels() {
		if rep.Tier() >= minTier {
			continue
		}
		if covered(rep.Name) {
			continue
		}
		for _, glob := range subTierFamilyGlobs(rep.Family) {
			if !slices.Contains(existing, glob) && !slices.Contains(out, glob) {
				out = append(out, glob)
			}
		}
	}
	return out
}

// underBarRetryExcludes returns gateway exclude patterns for a model that
// answered a cross-family verification or withdrawal assessment call but failed
// either the family-independence check or the required strength bar (WP-3014).
// The same-lineage version exclusion applies against ref (the single effective
// strength reference from effectiveStrengthRef), so an older same-lineage model
// is excluded on retry without over-excluding qualifying same-version models on
// effort-only retries.
func underBarRetryExcludes(served string, servedStrength, ref strength.Model, minTier int, familyViolation bool) []string {
	served = strings.TrimSpace(served)
	if served == "" {
		return nil
	}
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for _, p := range excludePatterns(served) {
		add(p)
	}
	if familyViolation {
		for _, p := range rejectionGatewayExclude(served) {
			add(p)
		}
		return out
	}
	if !servedStrength.Known() {
		switch modelFamilyOf(served) {
		case "claude", "gpt", "gemini", "grok", "deepseek":
			// Never widen an unranked model whose name touches a ranked
			// gateway family into a whole-family exclude.
		default:
			if pats, ok := safetyCrossFamilyExcludes(served); ok {
				for _, p := range pats {
					add(p)
				}
			}
		}
		return out
	}
	if servedStrength.Tier() < minTier {
		for _, g := range subTierFamilyGlobs(servedStrength.Family) {
			add(g)
		}
		return out
	}
	// Same tier: if served is an older same-lineage version than the effective
	// strength reference, exclude all effort/provider spellings of that older
	// version without touching qualifying newer versions or effort-only peers.
	if ref.Known() && servedStrength.Tier() == ref.Tier() &&
		servedStrength.Major > 0 && ref.Major > 0 &&
		strength.SameLineage(servedStrength.Family, ref.Family) {
		sNoEff, bNoEff := servedStrength, ref
		sNoEff.Effort, bNoEff.Effort = "", ""
		if v, _ := strength.Compare(sNoEff, bNoEff); v == strength.Weaker {
			dashGlob := fmt.Sprintf("*%s-%d-%d*", servedStrength.Family, servedStrength.Major, servedStrength.Minor)
			dotGlob := fmt.Sprintf("*%s-%d.%d*", servedStrength.Family, servedStrength.Major, servedStrength.Minor)
			if (gatewayGlobMatch(dashGlob, served) || gatewayGlobMatch(dotGlob, served)) &&
				!gatewayGlobMatch(dashGlob, ref.Name) && !gatewayGlobMatch(dotGlob, ref.Name) {
				add(dashGlob)
				add(dotGlob)
			}
		}
	}
	return out
}

// orderedGatewayExcludes combines mandatory cross-family excludes, dynamic
// retry excludes from rejected gateway answers, and pre-emptive sub-tier
// excludes in priority order so mandatory and retry excludes are never crowded
// out by the gateway's maxExcludes cap.
func orderedGatewayExcludes(familyExcludes, retryExcludes, subTierExcludes []string) []string {
	out := make([]string, 0, len(familyExcludes)+len(retryExcludes)+len(subTierExcludes))
	for _, list := range [][]string{familyExcludes, retryExcludes, subTierExcludes} {
		for _, p := range list {
			if p != "" && !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// pruneWeakChainSpan removes the entries in chain[from:end] responsible for a
// rejected (under-bar or wrong-family) answer so remaining entries in chain
// get a turn. Virtual gateway routes in a batched span are dropped together
// while untouched concrete models stay in the chain; if every entry in the
// span is concrete and none matched used's bare name (e.g. a gateway-remapped
// model id), only chain[from] is dropped so remaining concrete siblings still
// get a turn while guaranteeing strict progress.
func pruneWeakChainSpan(chain []ChainModel, from, end int, used ChainModel) []ChainModel {
	if from < 0 {
		from = 0
	}
	if end > len(chain) {
		end = len(chain)
	}
	if from >= end {
		return chain
	}
	if end-from == 1 {
		return slices.Delete(chain, from, end)
	}
	usedBare := strength.NormalizeClaudeDots(strength.StripBedrockClaude(strength.StripProviderPrefixes(used.Model)))
	out := make([]ChainModel, 0, len(chain))
	out = append(out, chain[:from]...)
	dropped := 0
	for _, m := range chain[from:end] {
		parsed := strength.Parse(m.Model, "")
		mBare := strength.NormalizeClaudeDots(strength.StripBedrockClaude(strength.StripProviderPrefixes(m.Model)))
		if !parsed.Known() || strings.EqualFold(mBare, usedBare) {
			dropped++
			continue
		}
		out = append(out, m)
	}
	if dropped == 0 {
		return slices.Delete(chain, from, from+1)
	}
	out = append(out, chain[end:]...)
	return out
}

// qualifyChainOpts carries the state runQualifyingChain needs. strengthRef is
// the single effective strength reference from effectiveStrengthRef, used for
// same-lineage retry exclusion. overallTimeout bounds wall-clock time across
// all attempts (and any batched fallbacks or tool loops) so synchronous RPC
// handlers cannot hang indefinitely.
type qualifyChainOpts struct {
	chain          []ChainModel
	system         string
	prompt         string
	perCall        time.Duration
	overallTimeout time.Duration
	familyExcludes []string
	strengthRef    strength.Model
	minTier        int
	logMsg         string
	logKey         string
	logVal         string
	resetOut       func() any
	check          func(used ChainModel) (servedStrength strength.Model, familyViolation bool, rejectWhy string)
}

// runQualifyingChain runs chain through runChainAt up to
// maxCrossFamilyQualifyAttempts times under opts.overallTimeout (when set),
// excluding under-bar or wrong-family gateway models and pruning ineligible
// chain spans until an eligible model answers or all attempts/entries are
// exhausted (WP-3014). Every eligibility rejection is logged via slog with
// action="retry" or action="prune". schema is a direct parameter so wplint's
// schemachain rule traces every caller's package-level schema.
func (s *Service) runQualifyingChain(baseCtx context.Context, schema map[string]any, opts qualifyChainOpts) (ChainModel, string, error) {
	loopCtx := baseCtx
	var cancel context.CancelFunc
	if opts.overallTimeout > 0 {
		loopCtx, cancel = context.WithTimeout(baseCtx, opts.overallTimeout)
		defer cancel()
	}

	subTierExcludes := subTierGatewayExcludes(opts.minTier, opts.familyExcludes)
	exID := s.gatewayWith(loopCtx, GatewayExclude)
	activeChain := slices.Clone(opts.chain)
	var retryExcludes []string
	var seenRejectedModels []string
	var lastRejectWhy string

	for attempt := 0; attempt < maxCrossFamilyQualifyAttempts && len(activeChain) > 0; attempt++ {
		if err := loopCtx.Err(); err != nil {
			return ChainModel{}, lastRejectWhy, err
		}
		currentExcludes := orderedGatewayExcludes(opts.familyExcludes, retryExcludes, subTierExcludes)
		callCtx := withGatewayExclude(loopCtx, currentExcludes)
		out := opts.resetOut()
		used, end, attempts, err := s.runChainAt(callCtx, activeChain, opts.system, opts.prompt, schema, out, opts.perCall)
		if err != nil {
			return ChainModel{}, lastRejectWhy, err
		}
		servedStrength, familyViolation, rejectWhy := opts.check(used)
		if rejectWhy == "" {
			return used, "", nil
		}

		lastRejectWhy = rejectWhy
		normUsed := strings.ToLower(strings.TrimSpace(used.Model))
		alreadyExcluded := slices.ContainsFunc(gatewayExcludeOf(callCtx), func(g string) bool {
			return gatewayGlobMatch(g, used.Model)
		})
		shouldRetry := exID != 0 && used.ProviderID == exID && normUsed != "" && !alreadyExcluded && !slices.Contains(seenRejectedModels, normUsed)
		action := "prune"
		if shouldRetry {
			action = "retry"
		}
		s.log.InfoContext(loopCtx, opts.logMsg, opts.logKey, opts.logVal, "model", used.Model, "why", rejectWhy, "action", action)
		if shouldRetry {
			seenRejectedModels = append(seenRejectedModels, normUsed)
			for _, ex := range underBarRetryExcludes(used.Model, servedStrength, opts.strengthRef, opts.minTier, familyViolation) {
				if !slices.Contains(retryExcludes, ex) {
					retryExcludes = append(retryExcludes, ex)
				}
			}
			continue
		}
		from := end - 1
		if len(attempts) > 0 {
			from = attempts[len(attempts)-1].chainFrom
		}
		activeChain = pruneWeakChainSpan(activeChain, from, end, used)
	}
	return ChainModel{}, lastRejectWhy, nil
}

// crossFamilyRejectionChain returns the configured review chain with every
// entry from rejecterModel's family removed, skipping CLI-runner entries (which
// cannot run outside review/reply runner scopes) and non-gateway concrete
// free/unranked models that cannot satisfy VerifierMeetsStrength.
func (s *Service) crossFamilyRejectionChain(ctx context.Context, rejecterModel string) ([]ChainModel, int64, error) {
	rawChain, err := s.taskChain(ctx, "review")
	if err != nil || len(rawChain) == 0 {
		return nil, 0, err
	}
	gwID := s.gatewayID(ctx)
	chain := make([]ChainModel, 0, len(rawChain))
	for _, m := range rawChain {
		isGateway := (gwID != 0 && m.ProviderID == gwID) || m.CLI == GatewayCLI
		if !isGateway && (m.CLI != "" || m.ProviderID == 0) {
			// CLI-runner entries require a review/reply runner scope and always
			// fail permanently here (runnerAttempt).
			continue
		}
		if sameModelFamily(AgentModel{CLI: m.CLI, Model: m.Model}, rejecterModel) {
			continue
		}
		if !isGateway && strength.IsFreeModel(m.Model) {
			continue
		}
		chain = append(chain, m)
	}
	return chain, gwID, nil
}

// filterChainForItem drops entries from the audit author's model family —
// gateway or not (a concrete gateway-provider model in that family would
// only fail the author-family post-check instead of falling through to the
// next eligible fallback, WP-6060.1; a verified record naming the author's
// own family as verifier would not clear the stage, WP-6053.2; gateway
// route/pool names with no family stay, the routing excludes handle them) —
// and entries whose concrete model cannot meet VerifierMeetsStrength for
// item: every non-gateway entry (including unranked ones such as
// opencode/muse-spark-* or direct provider models), and gateway entries
// naming a concrete ranked model (parsed Known(), WP-6066.3 — a weak
// concrete gateway entry ahead of a strong fallback would otherwise fail
// closed instead of falling through). Gateway route/pool names (parsed
// unknown) keep passing through to routing. Multi-entry chains thus fall
// through directly to eligible ranked models or the gateway.
func (s *Service) filterChainForItem(ctx context.Context, chain []ChainModel, gwID int64, item rejectionVerifyItem) []ChainModel {
	out := make([]ChainModel, 0, len(chain))
	for _, m := range chain {
		if fam := modelFamilyOf(m.CLI + "/" + m.Model); fam != "" && slices.Contains(item.authorFamilies, fam) {
			continue
		}
		isGateway := (gwID != 0 && m.ProviderID == gwID) || m.CLI == GatewayCLI
		parsed := s.resolveStrengthAt(ctx, strength.Parse(m.Model, ""), time.Time{})
		if !isGateway || parsed.Known() {
			if ok, _ := auditreject.VerifierMeetsStrength(parsed, item.finder, item.bar); !ok {
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// prepareAgentRejections runs OUTSIDE the SQLite write transaction (WP-2564,
// wplint writeclosure): it checks whether any finding in refs (plus linked
// council siblings) needs independent cross-family verification, and if so
// verifies each one against the code using a trusted model from a separate
// model family with read-only repo tools. Every non-own-round agent rejection
// is queued (WP-2829): a verifier's agreement yields a verified record, its
// disagreement (a rejectionDisagreementRefusal) and any runtime verification
// failure refuse the whole batch regardless of the rejecter's strength
// (WP-6053.1), and only structural unavailability — no eligible verifier
// configured (globally or for the finding), the rejecter's model family
// unknown, or no verifier statically satisfiable outside the excluded
// families (WP-6118.1) — yields a per-finding note in the second map so
// weighRejections can fall back to the strength gate.
func (s *Service) prepareAgentRejections(ctx context.Context, actor *Actor, refs []findingRef, note, evidence string) (map[findingRef]verifiedRejection, map[findingRef]unavailableRejection, int, error) {
	allRefs, propagated, err := expandLinkedFindings(ctx, s.db.R, refs)
	if err != nil {
		return nil, nil, 0, err
	}
	var rejecter *strength.Model
	var pending []rejectionVerifyItem
	var missingRef *findingRef
	authorFamsByAudit := map[int64][]string{}
	for _, r := range allRefs {
		var key, authorModel, purpose string
		if err := s.db.R.QueryRowContext(ctx, `SELECT request_key, coalesce(author_model, ''), coalesce(purpose, '') FROM code_audits WHERE id = ?`, r.audit).Scan(&key, &authorModel, &purpose); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				if !propagated[r] && missingRef == nil {
					rc := r
					missingRef = &rc
				}
				continue
			}
			return nil, nil, 0, err
		}
		if own, err := rejectsOwnRound(ctx, s.db.R, actor, r.audit, key); err != nil || own {
			if err != nil {
				return nil, nil, 0, err
			}
			continue
		}
		finder, bar, err := findingFinder(ctx, s.db.R, r.audit, r.n)
		if errors.Is(err, sql.ErrNoRows) {
			if !propagated[r] && missingRef == nil {
				rc := r
				missingRef = &rc
			}
			continue
		}
		if err != nil {
			return nil, nil, 0, err
		}
		id := fmt.Sprintf("%d.%d", r.audit, r.n)
		if evidence == "" {
			return nil, nil, len(allRefs), kernel.Invalid("rejecting a finding of a pull request you aren't working on takes evidence: wp audit mark %s rejected -m WHY --evidence \"the file and line, or the command output, that shows it\"", id)
		}
		if rejecter == nil {
			m, err := rejecterModel(ctx, s.db.R, actor)
			if err != nil {
				return nil, nil, 0, err
			}
			rejecter = &m
		}
		authorFamilies, cached := authorFamsByAudit[r.audit]
		if !cached {
			families, err := s.auditAuthorFamilies(ctx, r.audit, purpose, authorModel)
			if err != nil {
				return nil, nil, 0, err
			}
			authorFamilies = families
			authorFamsByAudit[r.audit] = authorFamilies
		}
		verdict, reason := strength.CompareWithBar(*rejecter, finder, bar)
		pending = append(pending, rejectionVerifyItem{ref: r, finder: finder, bar: bar, reason: reason, verdict: verdict, authorFamilies: authorFamilies})
	}
	if missingRef != nil {
		return nil, nil, 0, notFound(fmt.Sprintf("finding %d.%d", missingRef.audit, missingRef.n))
	}
	if len(pending) == 0 {
		return nil, nil, 0, nil
	}
	// Structural unavailability at the batch level: every pending finding
	// falls back to the strength gate in weighRejections with this note, and
	// the batch cap doesn't apply (no verification will run). A chain load
	// error is not structural — it fails closed below (WP-6053.1). Every
	// unavailable entry is bound to the rejecter/finder observed here, so a
	// model change before the write tx cannot inherit the fallback (WP-6097.4).
	unavailable := make(map[findingRef]unavailableRejection, len(pending))
	boundUnavailable := func(item rejectionVerifyItem, note string) unavailableRejection {
		return unavailableRejection{
			note:           note,
			rejecterName:   rejecter.Name,
			rejecterEffort: rejecter.Effort,
			finderName:     item.finder.Name,
			barName:        item.bar.Name,
		}
	}
	unavailableAll := func(note string) (map[findingRef]verifiedRejection, map[findingRef]unavailableRejection, int, error) {
		for _, item := range pending {
			unavailable[item.ref] = boundUnavailable(item, note)
		}
		return nil, unavailable, 0, nil
	}
	if rejecter.Name == "" || modelFamilyOf(rejecter.Name) == "" {
		return unavailableAll("cross-family verification is unavailable (Waypoint doesn't know which model family this session runs, so it can't exclude that family)")
	}
	// Static satisfiability (WP-6118.1), before chain filtering and the batch
	// cap: an item no candidate verifier can satisfy outside the excluded
	// families is structural unavailable and is neither planned nor counted
	// toward maxCrossFamilyBatchVerify. Satisfiable items proceed as before
	// (virtual routes retained; runtime failures fail closed).
	remaining := make([]rejectionVerifyItem, 0, len(pending))
	for _, item := range pending {
		if verificationSatisfiable(item, *rejecter) {
			remaining = append(remaining, item)
			continue
		}
		unavailable[item.ref] = boundUnavailable(item, "cross-family verification is unavailable (no verifier of the required strength outside the excluded families)")
	}
	if len(remaining) == 0 {
		return nil, unavailable, 0, nil
	}
	pending = remaining
	chain, gwID, err := s.crossFamilyRejectionChain(ctx, rejecter.Name)
	if err != nil {
		return nil, nil, len(allRefs), kernel.Forbidden("cross-family verification couldn't load the review chain (%s): retry later — do not ask a person to run wp audit mark rejected on your behalf", kernel.Excerpt(err.Error(), 160))
	}
	if len(chain) == 0 {
		return unavailableAll("cross-family verification is unavailable (no eligible verifier is configured)")
	}
	type itemPlan struct {
		item  rejectionVerifyItem
		chain []ChainModel
	}
	plans := make([]itemPlan, 0, len(pending))
	for _, item := range pending {
		itemChain := s.filterChainForItem(ctx, chain, gwID, item)
		if len(itemChain) == 0 {
			unavailable[item.ref] = boundUnavailable(item, "cross-family verification is unavailable (no eligible verifier for this finding)")
			continue
		}
		plans = append(plans, itemPlan{item: item, chain: itemChain})
	}
	if len(plans) == 0 {
		return nil, unavailable, 0, nil
	}
	// The cap applies only now that verification will actually be attempted.
	if len(plans) > maxCrossFamilyBatchVerify {
		return nil, nil, len(allRefs), kernel.Invalid("at most %d findings can be cross-family verified in one mark call; split into smaller batches", maxCrossFamilyBatchVerify)
	}
	verified := make(map[findingRef]verifiedRejection, len(plans))
	if len(plans) == 1 {
		vr, unavailNote, verr := s.verifyFindingRejection(ctx, plans[0].item, *rejecter, note, evidence, plans[0].chain)
		if verr != nil {
			return nil, nil, len(allRefs), verr
		}
		if unavailNote != "" {
			unavailable[plans[0].item.ref] = boundUnavailable(plans[0].item, unavailNote)
			return nil, unavailable, 0, nil
		}
		verified[plans[0].item.ref] = vr
		return verified, unavailable, 0, nil
	}
	batchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, maxCrossFamilyVerifyConcurrency)
	var mu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	for _, p := range plans {
		wg.Add(1)
		go func(p itemPlan) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-batchCtx.Done():
				return
			}
			vr, unavailNote, verr := s.verifyFindingRejection(batchCtx, p.item, *rejecter, note, evidence, p.chain)
			mu.Lock()
			defer mu.Unlock()
			if verr != nil {
				// A disagreement is authoritative, and a runtime verification
				// failure (or hard error) is likewise fail-closed (WP-6053.1):
				// cancel the batch and refuse atomically. Only structural
				// unavailability — a note from prepare, never an error here —
				// continues to the strength fallback below.
				if firstErr == nil {
					firstErr = verr
					cancel()
				}
				return
			}
			if unavailNote != "" {
				unavailable[p.item.ref] = boundUnavailable(p.item, unavailNote)
				return
			}
			verified[p.item.ref] = vr
		}(p)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, nil, len(allRefs), firstErr
	}
	return verified, unavailable, 0, nil
}

type rejectionAuditMeta struct {
	id      int64
	forgeID int64
	prID    sql.NullInt64
	repo    string
	target  string
	ref     string
	base    string
	toSHA   string
	model   string
	weakest string
}

type rejectionFindingMeta struct {
	title    string
	severity string
	path     string
	line     int
	problem  string
	confirm  string
}

// verifyFindingRejection classifies one verification into exactly one
// outcome (WP-2829, WP-6053.1): verified (the record, no note, no error);
// disagreement (a rejectionDisagreementRefusal error, authoritative — no
// record, no note); or any other runtime failure (no repo access, runChain
// error, verifier from the rejecter's or the audit author's family, verifier
// below the strength bar) as a refusal error — all fail closed, the batch
// cancels, nothing mutates. The note return is structural unavailability
// only, produced in prepare (no eligible verifier configured, the
// rejecter's family unknown, or statically unsatisfiable under the family
// excludes, WP-6118.1); this function never returns one. A hard DB error is
// returned as-is.
func (s *Service) verifyFindingRejection(ctx context.Context, item rejectionVerifyItem, rejecter strength.Model, note, evidence string, chain []ChainModel) (verifiedRejection, string, error) {
	id := fmt.Sprintf("%d.%d", item.ref.audit, item.ref.n)
	var am rejectionAuditMeta
	var fm rejectionFindingMeta
	err := s.db.R.QueryRowContext(ctx, `SELECT a.id, a.forge_id, a.pr_id, a.repo, a.target, a.ref, a.base, a.to_sha, a.model, a.weakest,
			f.title, f.severity, f.path, f.line, f.problem, f.confirm
		FROM code_audit_findings f
		JOIN code_audits a ON a.id = f.audit_id
		WHERE f.audit_id = ? AND f.ordinal = ?`, item.ref.audit, item.ref.n).
		Scan(&am.id, &am.forgeID, &am.prID, &am.repo, &am.target, &am.ref, &am.base, &am.toSHA, &am.model, &am.weakest,
			&fm.title, &fm.severity, &fm.path, &fm.line, &fm.problem, &fm.confirm)
	if err != nil {
		return verifiedRejection{}, "", err
	}

	tc, snippet, diffExcerpt, auditedRef, prHeadRef := s.rejectionVerifierRepoContext(ctx, am, fm)
	if tc == nil && snippet == "" {
		return verifiedRejection{}, "", rejectionRefusalWithVerify(rejecter, item.finder, id, item.refusalReason(),
			"cross-family verification requires read access to the repository at the audited commit, which is unavailable")
	}
	fc := auditreject.FindingContext{
		FindingID:      id,
		Severity:       fm.severity,
		Title:          fm.title,
		Path:           fm.path,
		Line:           fm.line,
		Problem:        fm.problem,
		Confirm:        fm.confirm,
		AuditTarget:    am.target,
		Repo:           am.repo,
		AuditedRef:     auditedRef,
		PRHeadRef:      prHeadRef,
		FinderModel:    item.finder.Name,
		AuditBar:       item.bar.Name,
		RejecterModel:  rejecter.Name,
		RejecterEffort: rejecter.Effort,
		AgentNote:      note,
		AgentEvidence:  evidence,
		FileSnippet:    snippet,
		DiffExcerpt:    diffExcerpt,
	}
	prompt := auditreject.BuildPrompt(fc)

	barName := strength.VerifierBar(item.finder, item.bar, trustedAuditBar, trustedAuditBar, "gemini-4-neon", arbiterWeakestModelName)
	// Exclude the rejecter's family and every audit-author family alike
	// (WP-6053.2, WP-6055.1): a verdict from any of them cannot count. A gpt
	// author family also excludes the OpenAI o-series, as a gpt rejecter
	// would be excluded (WP-6055.2).
	familyExcludes := rejectionGatewayExclude(rejecter.Name)
	for _, fam := range item.authorFamilies {
		globs := gatewayExcludeForFamilies([]string{fam})
		if fam == "gpt" {
			globs = append(globs, gatewayGPTOSeriesGlobs...)
		}
		for _, g := range globs {
			if !slices.Contains(familyExcludes, g) {
				familyExcludes = append(familyExcludes, g)
			}
		}
	}
	minTier := verifierMinTier(item.finder, item.bar)

	// safetyFloor + perRequestExclude (WP-6097.3): weakest here is a hard
	// floor a verdict must meet to count, and a no_model_at_bar answer under
	// these per-request family excludes says the constraint set is
	// unsatisfiable, not that capacity is short — never park the shared
	// gateway route for it (runChain skips noteWait for excludedNoBar).
	baseCtx := withGatewayRouting(aiContext(ctx, "rejection_verify"), &gatewayRouting{
		prefix:            fmt.Sprintf("wp-reject-verify-%d-%d", item.ref.audit, item.ref.n),
		paid:              "allowed",
		weakest:           barName,
		safetyFloor:       true,
		perRequestExclude: true,
	})
	if tc != nil {
		baseCtx = withNoToolSystem(withLLMTools(baseCtx, tc), auditreject.SystemPrompt)
	}

	var ans auditreject.Answer
	used, lastRejectWhy, err := s.runQualifyingChain(baseCtx, rejectionVerifySchema, qualifyChainOpts{
		chain:          chain,
		system:         auditreject.SystemPrompt,
		prompt:         prompt,
		perCall:        rejectionVerifyPerCallTime,
		overallTimeout: rejectionVerifyOverallTimeout,
		familyExcludes: familyExcludes,
		strengthRef:    effectiveStrengthRef(item.finder, item.bar),
		minTier:        minTier,
		logMsg:         "cross-family rejection verifier failed eligibility check",
		logKey:         "finding",
		logVal:         id,
		resetOut: func() any {
			ans = auditreject.Answer{}
			return &ans
		},
		check: func(used ChainModel) (strength.Model, bool, string) {
			if sameModelFamily(AgentModel{CLI: used.CLI, Model: used.Model}, rejecter.Name) {
				return strength.Model{}, true, fmt.Sprintf("cross-family verification answered from the rejecting agent's own model family (%s) and doesn't count", used.Model)
			}
			if fam := modelFamilyOf(used.CLI + "/" + used.Model); fam != "" && slices.Contains(item.authorFamilies, fam) {
				return strength.Model{}, true, fmt.Sprintf("cross-family verification answered from the audit author's model family (%s) and doesn't count", used.Model)
			}
			verifierStrength := s.resolveStrengthAt(ctx, strength.Parse(used.Model, ""), time.Time{})
			if ok, why := auditreject.VerifierMeetsStrength(verifierStrength, item.finder, item.bar); !ok {
				return verifierStrength, false, fmt.Sprintf("cross-family verification failed strength check (%s)", why)
			}
			return verifierStrength, false, ""
		},
	})
	if err != nil {
		// Every runChain failure — no_model_at_bar included — is a runtime
		// failure here and fails closed (WP-6118.1): satisfiability was
		// decided statically in prepare, so a transient cooldown answer for
		// a satisfiable request must not bypass verification. The routing
		// flags above still keep it from parking the shared route (WP-6097.3).
		if lastRejectWhy != "" {
			return verifiedRejection{}, "", rejectionRefusalWithVerify(rejecter, item.finder, id, item.refusalReason(),
				fmt.Sprintf("%s (retry unavailable: %s)", lastRejectWhy, kernel.Excerpt(err.Error(), 160)))
		}
		return verifiedRejection{}, "", rejectionRefusalWithVerify(rejecter, item.finder, id, item.refusalReason(),
			fmt.Sprintf("cross-family verification is temporarily unavailable (%s; retry later)", kernel.Excerpt(err.Error(), 200)))
	}
	if used.Model == "" {
		return verifiedRejection{}, "", rejectionRefusalWithVerify(rejecter, item.finder, id, item.refusalReason(),
			kernel.FirstNonEmpty(lastRejectWhy, "cross-family verification did not receive an eligible verifier model"))
	}
	verdict := ans.Settle(used.Model)
	if !verdict.Accepted {
		return verifiedRejection{}, "", &rejectionDisagreementRefusal{rejectionRefusalWithVerify(rejecter, item.finder, id, item.refusalReason(),
			fmt.Sprintf("cross-family verifier (%s) disagreed: %s", used.Model, verdict.Reason))}
	}
	s.log.InfoContext(ctx, "audit finding rejection verified cross-family",
		"finding", id, "rejecter", rejecter.Name, "verifier", used.Model, "finder", item.finder.Name)
	return verifiedRejection{
		rejecterName:   rejecter.Name,
		rejecterEffort: rejecter.Effort,
		finderName:     item.finder.Name,
		barName:        item.bar.Name,
		record: rejectionRecord{
			model:    rejecter.Name,
			effort:   rejecter.Effort,
			strength: verdict.DecidedStrength,
		},
	}, "", nil
}

// rejectionVerifierRepoContext builds read-only repo tools (when ToolLLM and
// ForgePRs are available), a numbered file snippet around the finding's line,
// and an optional PR diff excerpt for the finding's file, respecting
// privatePaths so private content never leaks to external models.
func (s *Service) rejectionVerifierRepoContext(ctx context.Context, am rejectionAuditMeta, fm rejectionFindingMeta) (tc *llmToolConfig, snippet, diffExcerpt, auditedRef, prHeadRef string) {
	auditedRef = kernel.FirstNonEmpty(auditTargetSHA(am.toSHA, am.ref), strings.TrimSpace(am.ref))
	var pr *PullRequest
	if am.prID.Valid && am.prID.Int64 != 0 {
		if p, err := s.prByID(ctx, s.db.R, am.prID.Int64); err == nil && p != nil {
			pr = p
			prHeadRef = p.HeadSHA
			if auditedRef == "" {
				auditedRef = p.HeadSHA
			}
		}
	}
	cl, ok := s.Forges.(ForgePRs)
	if !ok || am.forgeID == 0 || am.repo == "" || auditedRef == "" {
		return nil, "", "", auditedRef, prHeadRef
	}
	f, err := s.forgeByID(ctx, am.forgeID)
	if err != nil {
		return nil, "", "", auditedRef, prHeadRef
	}
	baseRef := am.base
	if baseRef == "" && pr != nil {
		baseRef = pr.BaseRef
	}
	private, err := s.privatePaths(ctx, cl, f, am.repo, auditedRef, baseRef)
	if err != nil {
		// Fail closed on private-path lookup: never risk leaking private files.
		return nil, "", "", auditedRef, prHeadRef
	}
	cleanPath, pathOK := cleanToolPath(fm.path)
	var files []fileDiff
	if pr != nil {
		if diff, derr := cl.PRDiff(ctx, f, am.repo, &ForgePR{Number: pr.Number, HeadSHA: auditedRef, BaseRef: pr.BaseRef, HeadRef: pr.HeadRef}); derr == nil && strings.TrimSpace(diff) != "" {
			files = splitDiff(diff)
			if pathOK && cleanPath != "" && !private.match(cleanPath) {
				for _, fd := range files {
					if fd.path == cleanPath {
						diffExcerpt = kernel.TruncateBytes(fd.text, rejectionVerifyDiffMax)
						break
					}
				}
			}
		}
	}
	hf := newHeadFiles(ctx, cl, f, am.repo, auditedRef)
	if pathOK && cleanPath != "" && !private.match(cleanPath) {
		if content, ferr := hf.getWithErr(cleanPath); ferr == nil && strings.TrimSpace(content) != "" {
			snippet = numbered(content, fm.line, 50)
		}
	}
	if _, ok := s.LLM.(ToolLLM); ok {
		rt := newRepoTools(hf, cl, f, am.repo, auditedRef, files, private)
		tc = &llmToolConfig{tools: rt.defs(), exec: rt.exec, toolSystem: auditreject.SystemPromptWithTools}
	}
	return tc, snippet, diffExcerpt, auditedRef, prHeadRef
}
