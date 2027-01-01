package prfleet

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/verifyloop"
)

var unblocksSignalRe = regexp.MustCompile(`^Unblocks \d+ stacked/ordered child PR`)

func loadFleetSnapshotFromDisk(stateDir string) *FleetSnapshot {
	if stateDir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "fleet-snapshot.json")) // #nosec G304 -- reading our own fleet snapshot
	if err != nil {
		return nil
	}
	var snap FleetSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil
	}
	return &snap
}

func buildReverseBlocksIndex(items []*verifyloop.ItemRecord) map[string]map[int]bool {
	rev := map[string]map[int]bool{}
	for _, it := range items {
		pr := mapField(it.Stage0, "pr")
		repo := verifyloop.AnyString(pr["repo"])
		num := intField(pr, "number")
		if num == 0 {
			num = anyToInt(it.ID)
		}
		if repo == "" || num <= 0 {
			continue
		}
		st := mapField(it.Stage0, "stack")
		seen := map[int]bool{}
		for _, par := range intSliceField(st, "allParents") {
			seen[par] = true
		}
		for _, par := range intSliceField(st, "mergesAfterParents") {
			seen[par] = true
		}
		for par := range seen {
			if par <= 0 {
				continue
			}
			pKey := fmt.Sprintf("%s#%d", repo, par)
			if rev[pKey] == nil {
				rev[pKey] = map[int]bool{}
			}
			rev[pKey][num] = true
		}
	}
	return rev
}

func mergedStackBlocksFor(it *verifyloop.ItemRecord, rev map[string]map[int]bool) ([]int, int) {
	directSet := map[int]bool{}
	for _, n := range intSliceField(mapField(it.Stage0, "stack"), "blocksPRs") {
		if n > 0 {
			directSet[n] = true
		}
	}
	allSet := map[int]bool{}
	for n := range directSet {
		allSet[n] = true
	}
	extraAdded := 0
	for n := range rev[it.Key] {
		if n > 0 {
			if !directSet[n] && !allSet[n] {
				extraAdded++
			}
			allSet[n] = true
		}
	}
	blocks := make([]int, 0, len(allSet))
	for n := range allSet {
		blocks = append(blocks, n)
	}
	slices.Sort(blocks)
	return blocks, extraAdded
}

type adjustedImpact struct {
	ImpactScore   int
	ImpactSignals []string
	BlocksPRs     []int
	ExtraAdded    int
}

func adjustedImpactFor(it *verifyloop.ItemRecord, rev map[string]map[int]bool) adjustedImpact {
	blocks, extraAdded := mergedStackBlocksFor(it, rev)
	elig := mapField(it.Stage0, "manualMergeEligibility")
	baseSignals := verifyloop.AnyStringSlice(elig["impactSignals"])
	signals := make([]string, 0, len(baseSignals)+1)
	if extraAdded > 0 {
		for _, s := range baseSignals {
			if !unblocksSignalRe.MatchString(s) {
				signals = append(signals, s)
			}
		}
		signals = append(signals, fmt.Sprintf("Unblocks %d stacked/ordered child PR(s): %s", len(blocks), joinPRNums(blocks)))
	} else {
		signals = append(signals, baseSignals...)
	}
	return adjustedImpact{
		ImpactScore:   intField(elig, "impactScore") + 50*extraAdded,
		ImpactSignals: signals,
		BlocksPRs:     blocks,
		ExtraAdded:    extraAdded,
	}
}

func modelLabels(cfg verifyloop.Config) (investigator, reviewer, crossVerifier string) {
	defaults := verifyloop.DefaultModels()
	pick := func(role string) string {
		if m, ok := cfg.Models[role]; ok {
			if m.Label != "" {
				return m.Label
			}
			if m.Model != "" {
				return m.Model
			}
		}
		return defaults[role].Label
	}
	return pick("investigator"), pick("reviewer"), pick("crossVerifier")
}

// BuildFleetSummaryJSON constructs the machine-readable fleet-summary.json payload.
func BuildFleetSummaryJSON(state *verifyloop.State, snap *FleetSnapshot, summary verifyloop.StateSummary, cfg verifyloop.Config) map[string]any {
	items := orderedItems(state)
	byBucket := func(b string) []*verifyloop.ItemRecord {
		var out []*verifyloop.ItemRecord
		for _, it := range items {
			if it.Bucket == b {
				out = append(out, it)
			}
		}
		return out
	}
	rev := buildReverseBlocksIndex(items)

	manualList := byBucket(BucketVerifiedManualMerge)
	manualCandidates := make([]map[string]any, 0, len(manualList))
	for _, it := range manualList {
		imp := adjustedImpactFor(it, rev)
		pr := mapField(it.Stage0, "pr")
		repo := verifyloop.AnyString(pr["repo"])
		num := intField(pr, "number")
		if num == 0 {
			num = anyToInt(it.ID)
		}
		baseRef := verifyloop.AnyString(pr["baseRef"])
		if baseRef == "" {
			baseRef = "main"
		}
		ciTier := firstNonEmpty(verifyloop.AnyString(it.Meta["ciTier"]), verifyloop.AnyString(mapField(it.Stage0, "checks")["ciTier"]), "unknown")
		caveats := verifyloop.AnyStringSlice(it.Meta["caveats"])
		if len(caveats) == 0 {
			caveats = verifyloop.AnyStringSlice(mapField(it.Stage0, "manualMergeEligibility")["cautions"])
		}
		if caveats == nil {
			caveats = []string{}
		}
		cmd := verifyloop.AnyString(it.Meta["suggestedCommand"])
		if cmd == "" {
			cmd = fmt.Sprintf("wp pr merge %d --repo %s", num, repo)
		}
		manualCandidates = append(manualCandidates, map[string]any{
			"key":              it.Key,
			"repo":             repo,
			"number":           num,
			"title":            it.Title,
			"url":              it.URL,
			"headSha":          cutStr(verifyloop.AnyString(pr["headSha"]), 7),
			"baseRef":          baseRef,
			"headRef":          verifyloop.AnyString(pr["headRef"]),
			"ciTier":           ciTier,
			"impactScore":      imp.ImpactScore,
			"impactSignals":    imp.ImpactSignals,
			"blocksPRs":        imp.BlocksPRs,
			"unblockImpact":    verifyloop.AnyString(it.Meta["unblockImpact"]),
			"caveats":          caveats,
			"reason":           it.FinalReason,
			"suggestedCommand": cmd,
		})
	}
	sort.Slice(manualCandidates, func(i, j int) bool {
		return intField(manualCandidates[i], "impactScore") > intField(manualCandidates[j], "impactScore")
	})

	activeLeadBuckets := map[string]bool{
		verifyloop.BucketPending:  true,
		verifyloop.BucketDeferred: true,
		BucketPendingCrossVerify:  true,
	}
	stage0Eligible := []map[string]any{}
	for _, it := range items {
		if !activeLeadBuckets[it.Bucket] {
			continue
		}
		elig := mapField(it.Stage0, "manualMergeEligibility")
		if ok, _ := boolField(elig, "eligible"); !ok {
			continue
		}
		imp := adjustedImpactFor(it, rev)
		cautions := verifyloop.AnyStringSlice(elig["cautions"])
		if cautions == nil {
			cautions = []string{}
		}
		reason := it.FinalReason
		if reason == "" {
			reason = "Not yet triple-verified by LLM stages"
		}
		ciTier := verifyloop.AnyString(mapField(it.Stage0, "checks")["ciTier"])
		if ciTier == "" {
			ciTier = "unknown"
		}
		stage0Eligible = append(stage0Eligible, map[string]any{
			"key":         it.Key,
			"bucket":      it.Bucket,
			"ciTier":      ciTier,
			"impactScore": imp.ImpactScore,
			"blocksPRs":   imp.BlocksPRs,
			"cautions":    cautions,
			"reason":      reason,
		})
	}
	sort.Slice(stage0Eligible, func(i, j int) bool {
		return intField(stage0Eligible[i], "impactScore") > intField(stage0Eligible[j], "impactScore")
	})

	nudgeVerified := []map[string]any{}
	for _, it := range byBucket(BucketNudgeVerified) {
		blocks, _ := mergedStackBlocksFor(it, rev)
		nk := verifyloop.AnyString(it.Meta["nudgeKind"])
		if nk == "" {
			nk = "other"
		}
		action := verifyloop.AnyString(it.Meta["recommendedAction"])
		if action == "" {
			action = it.FinalReason
		}
		nudgeVerified = append(nudgeVerified, map[string]any{
			"key":              it.Key,
			"title":            it.Title,
			"url":              it.URL,
			"blocksPRs":        blocks,
			"nudgeKind":        nk,
			"action":           action,
			"suggestedCommand": verifyloop.AnyString(it.Meta["suggestedCommand"]),
			"reason":           it.FinalReason,
		})
	}

	needsRearchitect := []map[string]any{}
	for _, it := range byBucket(BucketNeedsRearchitect) {
		blocks, _ := mergedStackBlocksFor(it, rev)
		churnReasons := verifyloop.AnyStringSlice(mapField(it.Stage0, "churn")["reasons"])
		if churnReasons == nil {
			churnReasons = []string{}
		}
		action := verifyloop.AnyString(it.Meta["recommendedAction"])
		if action == "" {
			action = it.FinalReason
		}
		needsRearchitect = append(needsRearchitect, map[string]any{
			"key":          it.Key,
			"title":        it.Title,
			"url":          it.URL,
			"blocksPRs":    blocks,
			"churnReasons": churnReasons,
			"action":       action,
			"reason":       it.FinalReason,
		})
	}

	overlapSuperseded := []map[string]any{}
	for _, it := range byBucket(BucketOverlapSuperseded) {
		blocks, _ := mergedStackBlocksFor(it, rev)
		det, _ := boolField(it.Stage0, "shortCircuit")
		action := verifyloop.AnyString(it.Meta["recommendedAction"])
		if action == "" {
			action = it.FinalReason
		}
		overlapSuperseded = append(overlapSuperseded, map[string]any{
			"key":           it.Key,
			"title":         it.Title,
			"url":           it.URL,
			"blocksPRs":     blocks,
			"deterministic": det,
			"action":        action,
			"reason":        it.FinalReason,
		})
	}

	escalatedOrPending := []map[string]any{}
	for _, it := range append(byBucket(BucketPendingCrossVerify), byBucket(BucketEscalated)...) {
		blocks, _ := mergedStackBlocksFor(it, rev)
		hgr, _ := boolField(it.Meta, "hardGateRejected")
		escalatedOrPending = append(escalatedOrPending, map[string]any{
			"key":              it.Key,
			"bucket":           it.Bucket,
			"title":            it.Title,
			"blocksPRs":        blocks,
			"reason":           it.FinalReason,
			"hardGateRejected": hgr,
		})
	}

	var scope any = cfg.AdapterOpts
	var bottleneck any
	var verdict any
	var mergeLines any = []MergeLineSnap{}
	var runnerPool any
	var quotaGuard any
	var serverStatus any
	var overlapClusters any = map[string][]OverlapCluster{}
	if snap != nil {
		if snap.Scope != nil {
			scope = snap.Scope
		}
		if snap.CIDoctor != nil {
			bottleneck = snap.CIDoctor.Bottleneck
			if snap.CIDoctor.Verdict != "" {
				verdict = snap.CIDoctor.Verdict
			}
		}
		if snap.MergeLines != nil {
			mergeLines = snap.MergeLines
		}
		runnerPool = snap.RunnerPool
		quotaGuard = snap.QuotaGuard
		serverStatus = snap.ServerStatus
		if snap.OverlapClustersByRepo != nil {
			overlapClusters = snap.OverlapClustersByRepo
		}
	}

	return map[string]any{
		"generatedAt":                   time.Now().UTC().Format(time.RFC3339Nano),
		"adapter":                       "pr-fleet",
		"scope":                         scope,
		"status":                        summary.Status,
		"progress":                      map[string]int{"done": summary.Done, "total": summary.Total},
		"counts":                        summary.Counts,
		"fleetBottleneck":               bottleneck,
		"ciDoctorVerdict":               verdict,
		"mergeLines":                    mergeLines,
		"runnerPool":                    runnerPool,
		"quotaGuard":                    quotaGuard,
		"serverStatus":                  serverStatus,
		"verifiedManualMergeCandidates": manualCandidates,
		"stage0EligibleNotYetVerified":  stage0Eligible,
		"nudgeVerified":                 nudgeVerified,
		"needsRearchitect":              needsRearchitect,
		"overlapOrSuperseded":           overlapSuperseded,
		"escalatedOrPendingCrossVerify": escalatedOrPending,
		"overlapClustersByRepo":         overlapClusters,
	}
}

// FormatPrFleetReport formats the grounded Markdown REPORT.md with zero-hallucination rules.
func FormatPrFleetReport(state *verifyloop.State, summary verifyloop.StateSummary, cfg verifyloop.Config, snap *FleetSnapshot) string {
	if snap == nil {
		snap = loadFleetSnapshotFromDisk(cfg.StateDir)
	}
	invLabel, revLabel, crossLabel := modelLabels(cfg)
	items := orderedItems(state)
	byBucket := func(b string) []*verifyloop.ItemRecord {
		var out []*verifyloop.ItemRecord
		for _, it := range items {
			if it.Bucket == b {
				out = append(out, it)
			}
		}
		return out
	}
	rev := buildReverseBlocksIndex(items)

	collectedAt := summary.UpdatedAt
	if snap != nil && snap.CollectedAt != "" {
		collectedAt = snap.CollectedAt
	}

	lines := []string{
		"# PR Fleet & Merge-Line Assessment Report",
		"",
		"> **Grounding & Agent Presentation Rules (Zero-Hallucination Contract):**",
		"> - Every fact below comes from live Waypoint APIs, read-only `git merge-tree` plumbing, and multi-stage verified local/free-model review (`0` Claude/Gemini quota spent).",
		"> - **NEVER** promote PRs from `pending_cross_verify`, `escalated`, or `Stage 0 eligible (unverified)` into \"Verified Manual Merge Candidates\".",
		"> - Always preserve exact PR numbers, short SHAs, CI tiers (`full_green` vs `draft_green`), and caveats verbatim.",
		"",
		fmt.Sprintf("- **Status:** %s (%d/%d PRs finished)", summary.Status, summary.Done, summary.Total),
		fmt.Sprintf("- **Snapshot collected:** %s", collectedAt),
		fmt.Sprintf("- **Verification chain:** Stage 0 deterministic (0 tokens) -> Stage 1 %s -> Stage 2 %s -> Stage 3 %s", invLabel, revLabel, crossLabel),
		"",
		"## Fleet Health, Merge Lines & Bottlenecks (Deterministic Stage 0)",
		"",
	}

	if snap != nil && snap.CIDoctor != nil && len(snap.CIDoctor.Bottleneck) > 0 {
		b := snap.CIDoctor.Bottleneck
		kind := firstNonEmpty(verifyloop.AnyString(b["kind"]), "unknown")
		sum := firstNonEmpty(verifyloop.AnyString(b["summary"]), fmt.Sprintf("%s (%s)", verifyloop.AnyString(b["repo"]), verifyloop.AnyString(b["base"])))
		lines = append(lines, fmt.Sprintf("- **Primary Bottleneck (%s):** %s", kind, sum))
		for _, ev := range verifyloop.AnyStringSlice(b["evidence"]) {
			lines = append(lines, "  - "+ev)
		}
	} else {
		lines = append(lines, "- **Primary Bottleneck:** None reported by `wp ci doctor`.")
	}

	if snap != nil && len(snap.MergeLines) > 0 {
		lines = append(lines,
			"",
			"### Merge Lines",
			"| Repo | Base | Armed | Front PR | Front Wait | Stalled? | Merges 6h/24h/7d |",
			"|---|---|---:|---|---|---|---|",
		)
		for _, ml := range snap.MergeLines {
			base := ml.Base
			if base == "" {
				base = "main"
			}
			front := "—"
			if ml.FrontNumber != nil && *ml.FrontNumber > 0 {
				fs := ml.FrontState
				if fs == "" {
					fs = "?"
				}
				front = fmt.Sprintf("#%d (%s)", *ml.FrontNumber, fs)
			}
			fw := ml.FrontWait
			if fw == "" {
				fw = "—"
			}
			stalled := "no"
			if ml.Stalled {
				stalled = "YES"
			}
			lines = append(lines, fmt.Sprintf("| `%s` | `%s` | %d | %s | %s | %s | %s/%s/%s |",
				ml.Repo, base, ml.ArmedCount, front, fw, stalled,
				fmtOptInt(ml.Merges6h), fmtOptInt(ml.Merges24h), fmtOptInt(ml.Merges7d),
			))
		}
	}

	if snap != nil && snap.RunnerPool != nil {
		rp := snap.RunnerPool
		lines = append(lines,
			"",
			"### CI Runner Pool",
			fmt.Sprintf("- **Slots:** %d/%d busy, %d queued, %d blocked on other jobs", rp.Busy, rp.Capacity, rp.Queued, rp.Blocked),
		)
		for _, h := range rp.Hosts {
			disk := "?"
			if h.DiskFreeGB != nil {
				disk = fmt.Sprintf("%dG free", *h.DiskFreeGB)
			}
			load1 := "?"
			if h.Load1 != nil {
				load1 = verifyloop.AnyString(h.Load1)
			}
			health := h.Health
			if health == "" {
				health = "?"
			}
			lines = append(lines, fmt.Sprintf("  - `%s`: %d/%d running, load1=%s, %s, health=%s, labels=%s",
				h.Name, h.Running, h.Capacity, load1, disk, health, strings.Join(h.Labels, ","),
			))
		}
	}

	if snap != nil && snap.BabysitRounds != nil {
		br := snap.BabysitRounds
		days := br.Days
		if days <= 0 {
			days = 7
		}
		lines = append(lines, fmt.Sprintf("- **Babysitter rounds (%dd):** %d classified — nothing_pushed=%d, repeat=%d, caused=%d, ci_or_conflict=%d, new=%d",
			days, br.Classed, br.NothingPushed, br.Repeat, br.Caused, br.CIOrConflict, br.New))
	}

	if snap != nil && snap.QuotaGuard != nil {
		qg := snap.QuotaGuard
		hold := "none"
		if qg.HoldActive {
			hold = "ACTIVE"
		}
		pct := ""
		if qg.WeekPercent != nil {
			even := "?"
			if qg.WeekEven != nil {
				even = fmt.Sprintf("%g", *qg.WeekEven)
			}
			pct = fmt.Sprintf(" (week=%g%% vs even=%s%%)", *qg.WeekPercent, even)
		}
		rst := ""
		if qg.ResetsAt != "" {
			rst = ", resets=" + qg.ResetsAt
		}
		breach := ""
		if qg.Breach {
			breach = " [BREACH]"
		}
		lines = append(lines, fmt.Sprintf("- **Claude Quota Guard:** hold=%s%s%s%s", hold, pct, rst, breach))
	}

	if snap != nil && snap.CIDoctor != nil && len(snap.CIDoctor.Warnings) > 0 {
		lines = append(lines, "", "### CI Doctor Warnings & Alerts")
		for i, w := range snap.CIDoctor.Warnings {
			if i >= 12 {
				break
			}
			lvl := w.Level
			if lvl == "" {
				lvl = "WARN"
			}
			nxt := ""
			if w.Next != "" {
				nxt = fmt.Sprintf(" (`%s`)", w.Next)
			}
			lines = append(lines, fmt.Sprintf("- **[%s]** %s%s", lvl, w.Summary, nxt))
		}
	}

	lines = append(lines,
		"",
		"## Triage Summary Counts",
		"| Bucket | Count | Meaning |",
		"|---|---:|---|",
		fmt.Sprintf("| `verified_manual_merge` | %d | Triple-verified safe candidate for manual merge (passed all Stage 0 hard gates + Qwen4 ×2 + Cross-Family) |", summary.Counts[BucketVerifiedManualMerge]),
		fmt.Sprintf("| `nudge_verified` | %d | Verified actionable nudge needed (arm/undraft, resume babysit, merge base, fix CI/comments) |", summary.Counts[BucketNudgeVerified]),
		fmt.Sprintf("| `needs_rearchitect` | %d | Verified whack-a-mole / churn PR needing architectural diagnosis |", summary.Counts[BucketNeedsRearchitect]),
		fmt.Sprintf("| `overlap_superseded` | %d | Already landed on main (0-diff) or superseded/overlapping cluster to consolidate |", summary.Counts[BucketOverlapSuperseded]),
		fmt.Sprintf("| `blocked_waiting` | %d | Waiting on human decision, external quota reset, or active audit |", summary.Counts[BucketBlockedWaiting]),
		fmt.Sprintf("| `stacked_waiting_parent` | %d | Clean stacked child waiting solely on open parent PR |", summary.Counts[BucketStackedWaitingParent]),
		fmt.Sprintf("| `healthy_moving` | %d | Actively progressing normally (no intervention needed) |", summary.Counts[BucketHealthyMoving]),
		fmt.Sprintf("| `pending_cross_verify` | %d | Passed Qwen4 ×2; awaiting free cross-family Stage 3 verification (NOT yet verified!) |", summary.Counts[BucketPendingCrossVerify]),
		fmt.Sprintf("| `escalated` | %d | Fail-closed hold: reviewer disagreement, hard-gate rejection, or low confidence |", summary.Counts[BucketEscalated]),
		fmt.Sprintf("| `deferred` / `pending` | %d | Pending or transiently deferred |", summary.Counts[verifyloop.BucketDeferred]+summary.Counts[verifyloop.BucketPending]),
		"",
	)

	// Section 1: Verified Manual Merge Candidates
	manual := byBucket(BucketVerifiedManualMerge)
	sort.Slice(manual, func(i, j int) bool {
		return adjustedImpactFor(manual[i], rev).ImpactScore > adjustedImpactFor(manual[j], rev).ImpactScore
	})
	lines = append(lines, fmt.Sprintf("## 1. Verified Manual Merge Candidates (%d)", len(manual)), "")
	if len(manual) == 0 {
		lines = append(lines, "_(No PRs have triple-verified as safe manual merge candidates.)_", "")
	} else {
		for _, it := range manual {
			pr := mapField(it.Stage0, "pr")
			git := mapField(it.Stage0, "git")
			ciTier := firstNonEmpty(verifyloop.AnyString(it.Meta["ciTier"]), verifyloop.AnyString(mapField(it.Stage0, "checks")["ciTier"]), "unknown")
			caveats := verifyloop.AnyStringSlice(it.Meta["caveats"])
			if len(caveats) == 0 {
				caveats = verifyloop.AnyStringSlice(mapField(it.Stage0, "manualMergeEligibility")["cautions"])
			}
			imp := adjustedImpactFor(it, rev)
			impact := strings.Join(imp.ImpactSignals, "; ")
			if impact == "" {
				impact = firstNonEmpty(verifyloop.AnyString(it.Meta["unblockImpact"]), "Clean standalone PR")
			}
			cmd := verifyloop.AnyString(it.Meta["suggestedCommand"])
			if cmd == "" {
				cmd = fmt.Sprintf("wp pr merge %d --repo %s", intField(pr, "number"), verifyloop.AnyString(pr["repo"]))
			}
			baseRef := firstNonEmpty(verifyloop.AnyString(pr["baseRef"]), "main")
			headRef := firstNonEmpty(verifyloop.AnyString(pr["headRef"]), "?")
			mdStatus := firstNonEmpty(verifyloop.AnyString(mapField(git, "mergeDefault")["status"]), "?")
			lines = append(lines,
				fmt.Sprintf("- **%s** (`%s ← %s`, `%s`) — %s", it.Key, baseRef, headRef, cutStr(verifyloop.AnyString(pr["headSha"]), 7), it.Title),
				fmt.Sprintf("  - **CI tier:** `%s` | **Git merge-tree:** `%s` (+%s/-%s) | **Open comments/findings:** 0/0", ciTier, mdStatus, fmtAnyIntOrQ(git["aheadDefault"]), fmtAnyIntOrQ(git["behindDefault"])),
				fmt.Sprintf("  - **Unblock impact:** %s (score %d)", impact, imp.ImpactScore),
				fmt.Sprintf("  - **Verification rationale:** %s", it.FinalReason),
			)
			if len(caveats) > 0 {
				lines = append(lines, fmt.Sprintf("  - **Caveats:** %s", strings.Join(caveats, " | ")))
			}
			lines = append(lines, fmt.Sprintf("  - **Suggested command:** `%s`", cmd))
		}
		lines = append(lines, "")
	}

	// Stage-0 eligible leads awaiting LLM verification
	activeLeadBuckets := map[string]bool{
		verifyloop.BucketPending:  true,
		verifyloop.BucketDeferred: true,
		BucketPendingCrossVerify:  true,
	}
	var stage0Leads []*verifyloop.ItemRecord
	for _, it := range items {
		if activeLeadBuckets[it.Bucket] {
			if ok, _ := boolField(mapField(it.Stage0, "manualMergeEligibility"), "eligible"); ok {
				stage0Leads = append(stage0Leads, it)
			}
		}
	}
	sort.Slice(stage0Leads, func(i, j int) bool {
		return adjustedImpactFor(stage0Leads[i], rev).ImpactScore > adjustedImpactFor(stage0Leads[j], rev).ImpactScore
	})
	if len(stage0Leads) > 0 {
		lines = append(lines, fmt.Sprintf("### Stage-0 Eligible Manual Merge Leads (NOT Yet Triple-Verified — Run `--run` Before Merging) (%d)", len(stage0Leads)), "")
		for _, it := range stage0Leads {
			elig := mapField(it.Stage0, "manualMergeEligibility")
			imp := adjustedImpactFor(it, rev)
			impact := strings.Join(imp.ImpactSignals, "; ")
			if impact == "" {
				impact = "standalone"
			}
			cautions := verifyloop.AnyStringSlice(elig["cautions"])
			cautionTxt := ""
			if len(cautions) > 0 {
				cautionTxt = " | Cautions: " + strings.Join(cautions, " ; ")
			}
			lines = append(lines,
				fmt.Sprintf("- **%s** [bucket=`%s`, ci=`%s`, score=%d] — %s", it.Key, it.Bucket, verifyloop.AnyString(elig["ciTier"]), imp.ImpactScore, it.Title),
				fmt.Sprintf("  - Impact: %s%s", impact, cautionTxt),
			)
		}
		lines = append(lines, "")
	}

	// Section 2: Stacking & Overlap Map
	lines = append(lines, "## 2. Stacking & Overlap Map (Deterministic Git + Waypoint)", "")
	var stackedItems []*verifyloop.ItemRecord
	for _, it := range items {
		isStacked, _ := boolField(mapField(it.Stage0, "stack"), "isStacked")
		blocks, _ := mergedStackBlocksFor(it, rev)
		if isStacked || len(blocks) > 0 {
			stackedItems = append(stackedItems, it)
		}
	}
	if len(stackedItems) == 0 {
		lines = append(lines, "- **Stacked chains:** None detected.", "")
	} else {
		sort.Slice(stackedItems, func(i, j int) bool {
			return intField(mapField(stackedItems[i].Stage0, "stack"), "stackDepth") < intField(mapField(stackedItems[j].Stage0, "stack"), "stackDepth")
		})
		lines = append(lines,
			"### Stacked Chains & Dependencies",
			"| PR | Base | Stacked On / After | Blocks | State / CI | Bucket |",
			"|---|---|---|---|---|---|",
		)
		for _, it := range stackedItems {
			st := mapField(it.Stage0, "stack")
			pr := mapField(it.Stage0, "pr")
			var pList []string
			for _, n := range intSliceField(st, "allParents") {
				pList = append(pList, fmt.Sprintf("#%d", n))
			}
			pList = append(pList, verifyloop.AnyStringSlice(st["externalParents"])...)
			parents := "—"
			if len(pList) > 0 {
				parents = strings.Join(pList, ", ")
			}
			blocksNums, _ := mergedStackBlocksFor(it, rev)
			blocks := "—"
			if len(blocksNums) > 0 {
				blocks = joinPRNums(blocksNums)
			}
			baseRef := firstNonEmpty(verifyloop.AnyString(st["baseRef"]), "main")
			prState := firstNonEmpty(verifyloop.AnyString(pr["state"]), "?")
			ciTier := firstNonEmpty(verifyloop.AnyString(mapField(it.Stage0, "checks")["ciTier"]), "?")
			lines = append(lines, fmt.Sprintf("| **%s** | `%s` | %s | %s | %s / `%s` | `%s` |",
				it.Key, baseRef, parents, blocks, prState, ciTier, it.Bucket))
		}
		lines = append(lines, "")
	}

	if snap != nil && len(snap.OverlapClustersByRepo) > 0 {
		var repos []string
		for r := range snap.OverlapClustersByRepo {
			repos = append(repos, r)
		}
		slices.Sort(repos)
		type repoCluster struct {
			repo string
			c    OverlapCluster
		}
		var allClusters []repoCluster
		for _, r := range repos {
			for _, c := range snap.OverlapClustersByRepo[r] {
				allClusters = append(allClusters, repoCluster{repo: r, c: c})
			}
		}
		if len(allClusters) > 0 {
			lines = append(lines, fmt.Sprintf("### Shared-File Overlap Clusters (%d)", len(allClusters)), "")
			for _, rc := range allClusters {
				c := rc.c
				uncheckedNote := ""
				if c.UncheckedPairCount > 0 {
					uncheckedNote = fmt.Sprintf(", **%d unchecked pair(s)** (cap reached)", c.UncheckedPairCount)
				}
				var conflictNote string
				switch {
				case c.ConflictPairCount > 0:
					conflictNote = fmt.Sprintf("**%d CONFLICTING pair(s)**%s", c.ConflictPairCount, uncheckedNote)
				case c.UncheckedPairCount > 0:
					conflictNote = fmt.Sprintf("0 detected conflicts (%d pair(s) unchecked)", c.UncheckedPairCount)
				default:
					conflictNote = "0 hunk conflicts (clean pairwise merge-tree)"
				}
				var fileTicks []string
				for i, f := range c.SharedFiles {
					if i >= 6 {
						break
					}
					fileTicks = append(fileTicks, "`"+f+"`")
				}
				lines = append(lines, fmt.Sprintf("- **%s** PRs %s — %s; shared files (%d): %s",
					rc.repo, joinPRNums(c.PRs), conflictNote, len(c.SharedFiles), strings.Join(fileTicks, ", ")))
				var conflictPairs []PairwiseOverlap
				for _, p := range c.Pairs {
					if p.MergeStatus == "conflict" {
						conflictPairs = append(conflictPairs, p)
					}
				}
				for i, pair := range conflictPairs {
					if i >= 12 {
						break
					}
					cf := pair.ConflictFiles
					if len(cf) > 5 {
						cf = cf[:5]
					}
					lines = append(lines, fmt.Sprintf("  - CONFLICT `#%d <-> #%d`: %s", pair.Low, pair.High, strings.Join(cf, ", ")))
				}
				if len(conflictPairs) > 12 {
					lines = append(lines, fmt.Sprintf("  - _(... and %d more conflicting pairs; full matrix in `fleet-snapshot.json`)_", len(conflictPairs)-12))
				}
			}
			lines = append(lines, "")
		}
	}

	if sup := byBucket(BucketOverlapSuperseded); len(sup) > 0 {
		lines = append(lines, fmt.Sprintf("### Verified Already-on-Main / Superseded / Consolidate (%d)", len(sup)), "")
		for _, it := range sup {
			act := verifyloop.AnyString(it.Meta["recommendedAction"])
			actLine := ""
			if act != "" {
				actLine = "\n  - Action: " + act
			}
			lines = append(lines, fmt.Sprintf("- **%s** — %s\n  - Reason: %s%s", it.Key, it.Title, it.FinalReason, actLine))
		}
		lines = append(lines, "")
	}

	renderSection := func(heading, bucket, emptyMsg string) {
		list := byBucket(bucket)
		lines = append(lines, fmt.Sprintf("## %s (%d)", heading, len(list)), "")
		if len(list) == 0 {
			lines = append(lines, fmt.Sprintf("_(%s)_", emptyMsg), "")
			return
		}
		for _, it := range list {
			pr := mapField(it.Stage0, "pr")
			checks := mapField(it.Stage0, "checks")
			open := mapField(it.Stage0, "openItems")
			armed, _ := boolField(pr, "armed")
			armedStr := "NO"
			if armed {
				armedStr = "yes"
			}
			bits := []string{
				fmt.Sprintf("state=`%s`", firstNonEmpty(verifyloop.AnyString(pr["state"]), "?")),
				"armed=" + armedStr,
				fmt.Sprintf("ci=`%s`", firstNonEmpty(verifyloop.AnyString(checks["ciTier"]), "?")),
				fmt.Sprintf("todo=%dc/%df", intField(open, "todoCommentsCount"), intField(open, "blockingOpenFindingsCount")),
				fmt.Sprintf("babysit=`%s`", firstNonEmpty(verifyloop.AnyString(mapField(it.Stage0, "babysit")["state"]), "none")),
			}
			lines = append(lines, fmt.Sprintf("- **%s** (%s) — %s", it.Key, strings.Join(bits, ", "), it.Title))
			lines = append(lines, "  - "+firstNonEmpty(it.FinalReason, verifyloop.AnyString(it.Meta["rootCause"]), "No summary"))
			if act := verifyloop.AnyString(it.Meta["recommendedAction"]); act != "" && act != "none" {
				lines = append(lines, "  - **Action:** "+act)
			}
			if cmd := verifyloop.AnyString(it.Meta["suggestedCommand"]); cmd != "" {
				lines = append(lines, fmt.Sprintf("  - **Command:** `%s`", cmd))
			}
		}
		lines = append(lines, "")
	}

	renderSection("3. PRs Needing a Nudge (Verified Actionable)", BucketNudgeVerified, "none")
	renderSection("4. Whack-a-Mole & Architectural Diagnosis Needed", BucketNeedsRearchitect, "none")
	renderSection("5. Blocked Waiting on Human / External / Quota", BucketBlockedWaiting, "none")

	holds := append(append(byBucket(BucketPendingCrossVerify), byBucket(BucketEscalated)...), byBucket(verifyloop.BucketDeferred)...)
	lines = append(lines, fmt.Sprintf("## 6. Escalated / Pending Cross-Verify / Deferred (%d)", len(holds)), "")
	if len(holds) == 0 {
		lines = append(lines, "_(none)_", "")
	} else {
		for _, it := range holds {
			lines = append(lines, fmt.Sprintf("- **%s** [`%s`] — %s\n  - %s", it.Key, it.Bucket, it.Title, it.FinalReason))
		}
		lines = append(lines, "")
	}

	quiet := append(append(byBucket(BucketHealthyMoving), byBucket(BucketStackedWaitingParent)...), byBucket(verifyloop.BucketPending)...)
	lines = append(lines, fmt.Sprintf("## 7. Healthy Moving, Stacked-Waiting-Parent & Unprocessed (%d)", len(quiet)), "")
	if len(quiet) == 0 {
		lines = append(lines, "_(none)_", "")
	} else {
		lines = append(lines,
			"| PR | Bucket | CI | Git vs Default | Babysit | Note |",
			"|---|---|---|---|---|---|",
		)
		for _, it := range quiet {
			git := mapField(it.Stage0, "git")
			gTxt := "no-local-git"
			if refAvail, _ := boolField(git, "refAvailable"); refAvail {
				mdStatus := firstNonEmpty(verifyloop.AnyString(mapField(git, "mergeDefault")["status"]), "?")
				gTxt = fmt.Sprintf("%s (+%s/-%s)", mdStatus, fmtAnyIntOrQ(git["aheadDefault"]), fmtAnyIntOrQ(git["behindDefault"]))
			}
			note := it.FinalReason
			if note == "" {
				rs := verifyloop.AnyStringSlice(mapField(it.Stage0, "readiness")["reasons"])
				if len(rs) > 2 {
					rs = rs[:2]
				}
				note = strings.Join(rs, "; ")
			}
			note = cutStr(strings.ReplaceAll(note, "|", "/"), 120)
			ciTxt := firstNonEmpty(verifyloop.AnyString(mapField(it.Stage0, "checks")["ciTier"]), "?")
			bsTxt := firstNonEmpty(verifyloop.AnyString(mapField(it.Stage0, "babysit")["state"]), "?")
			lines = append(lines, fmt.Sprintf("| **%s** | `%s` | `%s` | %s | `%s` | %s |",
				it.Key, it.Bucket, ciTxt, gTxt, bsTxt, note))
		}
		lines = append(lines, "")
	}

	return strings.Join(lines, "\n")
}

func orderedItems(state *verifyloop.State) []*verifyloop.ItemRecord {
	out := make([]*verifyloop.ItemRecord, 0, len(state.Order))
	for _, k := range state.Order {
		if it := state.Items[k]; it != nil {
			out = append(out, it)
		}
	}
	return out
}

func fmtOptInt(v *int) string {
	if v == nil {
		return "?"
	}
	return fmt.Sprintf("%d", *v)
}

func fmtAnyIntOrQ(v any) string {
	if v == nil {
		return "?"
	}
	switch x := v.(type) {
	case int:
		return fmt.Sprintf("%d", x)
	case int64:
		return fmt.Sprintf("%d", x)
	case float64:
		return fmt.Sprintf("%d", int(x))
	default:
		return "?"
	}
}

func anyToInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	default:
		return 0
	}
}
