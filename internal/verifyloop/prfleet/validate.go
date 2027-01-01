package prfleet

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/verifyloop"
)

var knownSubsystemSources = map[string]bool{
	"evidence.json":            true,
	"fleet-snapshot.json":      true,
	"fleet_snapshot":           true,
	"ci_doctor":                true,
	"ci_status":                true,
	"ci_line":                  true,
	"babysit_rounds":           true,
	"readiness":                true,
	"todo":                     true,
	"babysit":                  true,
	"churn":                    true,
	"overlaps":                 true,
	"overlap_matrix":           true,
	"stack_graph":              true,
	"git_merge_tree":           true,
	"git_diff":                 true,
	"git_plumbing":             true,
	"git_status":               true,
	"guard":                    true,
	"server_status":            true,
	"shipping":                 true,
	"checks":                   true,
	"pr_detail":                true,
	"manual_merge_eligibility": true,
}

var (
	auditNumRe         = regexp.MustCompile(`(?i)\baudit\s*#(\d+)\b`)
	findingAuditPrefix = regexp.MustCompile(`^(\d+)\.\d+$`)
	lineSuffixRe       = regexp.MustCompile(`(?i):L?\d+(?:-L?\d+)?$`)
	embeddedPRRefRe    = regexp.MustCompile(`(?i)(?:^|[\s(:])(?:PR\s*)?#(\d+)\b`)
	embeddedIssueRe    = regexp.MustCompile(`\b([A-Z]{2,8}-\d{1,6})\b`)
	urlStripRe         = regexp.MustCompile(`(?i)\bhttps?://[^\s)"'\x60,;]+`)
	repoPRStripRe      = regexp.MustCompile(`[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+#\d+`)
	fileTokenRe        = regexp.MustCompile(`(?:^|[\s(\x60'"])((?:\.\.?/)?[A-Za-z0-9_.@-]+/[A-Za-z0-9_./@-]+)`)
	standalonePRRe     = regexp.MustCompile(`(?i)^(?:[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)?(?:#|PR\s*#?)(\d+)$`)
	standaloneIssueRe  = regexp.MustCompile(`^([A-Z]{2,8}-\d{1,6})$`)
	shaPrefixRe        = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)
)

// hasDotDotSegment checks for actual ".." path traversal segments rather than
// substring ".." (so filenames like "Component..test.tsx" are allowed, fixing #13271).
func hasDotDotSegment(p string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// ValidatePrFleetGrounding verifies that every evidence citation grounds in
// evidence.json, known PR/issue/IDs, or an existing file path in the PR diff
// or mounted :ro repositories.
func ValidatePrFleetGrounding(evidence []verifyloop.EvidenceItem, stage0 map[string]any) error {
	if len(evidence) == 0 {
		return errors.New("evidence must be a non-empty array")
	}

	knownPRNums := map[int]bool{}
	addNum := func(n int) {
		if n > 0 {
			knownPRNums[n] = true
		}
	}
	prMap := mapField(stage0, "pr")
	stackMap := mapField(stage0, "stack")
	openItems := mapField(stage0, "openItems")
	babysitMap := mapField(stage0, "babysit")
	gitMap := mapField(stage0, "git")
	checksMap := mapField(stage0, "checks")
	readinessMap := mapField(stage0, "readiness")
	fleetCtx := mapField(stage0, "fleetContext")

	addNum(intField(prMap, "number"))
	for _, n := range intSliceField(stackMap, "allParents") {
		addNum(n)
	}
	for _, n := range intSliceField(stackMap, "blocksPRs") {
		addNum(n)
	}
	if sibs, ok := stage0["siblingOverlaps"].([]any); ok {
		for _, el := range sibs {
			if m, _ := el.(map[string]any); m != nil {
				addNum(intField(m, "otherPr"))
			}
		}
	}
	if ovs, ok := stage0["serverOverlaps"].([]any); ok {
		for _, el := range ovs {
			if m, _ := el.(map[string]any); m != nil {
				addNum(intField(m, "lowPr"))
				addNum(intField(m, "highPr"))
			}
		}
	}
	for _, n := range intSliceField(fleetCtx, "frontPrNumbers") {
		addNum(n)
	}

	knownIssues := map[string]bool{}
	if prIssues, ok := prMap["issues"].([]any); ok {
		for _, el := range prIssues {
			if m, _ := el.(map[string]any); m != nil {
				if k := strings.ToUpper(strings.TrimSpace(verifyloop.AnyString(m["key"]))); k != "" {
					knownIssues[k] = true
				}
			}
		}
	}

	knownIDs := map[string]bool{}
	addID := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" {
			knownIDs[s] = true
		}
	}
	if tcs, ok := openItems["todoComments"].([]any); ok {
		for _, el := range tcs {
			if m, _ := el.(map[string]any); m != nil {
				addID(verifyloop.AnyString(m["id"]))
			}
		}
	}
	for _, key := range []string{"todoFindings", "currentHeadOpenFindings", "stalePreHeadOpenFindings"} {
		if arr, ok := openItems[key].([]any); ok {
			for _, el := range arr {
				if m, _ := el.(map[string]any); m != nil {
					idStr := verifyloop.AnyString(m["id"])
					addID(idStr)
					if key == "todoFindings" {
						if mm := findingAuditPrefix.FindStringSubmatch(idStr); mm != nil {
							addID("audit #" + mm[1])
							addID("audit " + mm[1])
						}
					}
				}
			}
		}
	}
	if jobID := verifyloop.AnyString(babysitMap["jobId"]); jobID != "" {
		addID("job #" + jobID)
		addID(jobID)
	}
	if r := intField(babysitMap, "round"); r > 0 {
		addID(fmt.Sprintf("round %d", r))
		addID(fmt.Sprintf("round #%d", r))
	}
	if rounds, ok := babysitMap["recentRounds"].([]any); ok {
		for _, el := range rounds {
			if m, _ := el.(map[string]any); m != nil {
				if n := intField(m, "n"); n > 0 {
					addID(fmt.Sprintf("round %d", n))
					addID(fmt.Sprintf("round #%d", n))
				}
			}
		}
	}
	if ovs, ok := stage0["serverOverlaps"].([]any); ok {
		for _, el := range ovs {
			if m, _ := el.(map[string]any); m != nil {
				if id := intField(m, "id"); id > 0 {
					addID(fmt.Sprintf("overlap #%d", id))
					addID(fmt.Sprintf("overlap %d", id))
				}
			}
		}
	}
	var auditTexts []string
	auditTexts = append(auditTexts, verifyloop.AnyStringSlice(readinessMap["reasons"])...)
	auditTexts = append(auditTexts, verifyloop.AnyStringSlice(readinessMap["notes"])...)
	auditTexts = append(auditTexts, verifyloop.AnyString(babysitMap["wait"]))
	if holds, ok := stage0["holds"].([]any); ok {
		for _, el := range holds {
			if m, _ := el.(map[string]any); m != nil {
				auditTexts = append(auditTexts, verifyloop.AnyString(m["what"]))
			}
		}
	}
	for _, txt := range auditTexts {
		for _, m := range auditNumRe.FindAllStringSubmatch(txt, -1) {
			addID("audit #" + m[1])
			addID("audit " + m[1])
		}
	}

	var knownSHAs []string
	for _, s := range []string{
		verifyloop.AnyString(prMap["headSha"]),
		verifyloop.AnyString(gitMap["resolvedSha"]),
		verifyloop.AnyString(gitMap["originDefaultSha"]),
	} {
		s = strings.ToLower(strings.TrimSpace(s))
		if len(s) >= 7 {
			knownSHAs = append(knownSHAs, s)
		}
	}

	knownFiles := map[string]bool{}
	addFile := func(f string) {
		f = strings.TrimSpace(f)
		if f != "" {
			knownFiles[f] = true
		}
	}
	for _, f := range verifyloop.AnyStringSlice(gitMap["changedFiles"]) {
		addFile(f)
	}
	for _, f := range verifyloop.AnyStringSlice(mapField(gitMap, "mergeDefault")["conflictFiles"]) {
		addFile(f)
	}
	for _, f := range verifyloop.AnyStringSlice(mapField(gitMap, "mergeBase")["conflictFiles"]) {
		addFile(f)
	}
	for _, key := range []string{"todoComments", "todoFindings", "currentHeadOpenFindings"} {
		if arr, ok := openItems[key].([]any); ok {
			for _, el := range arr {
				if m, _ := el.(map[string]any); m != nil {
					addFile(verifyloop.AnyString(m["path"]))
				}
			}
		}
	}
	if sibs, ok := stage0["siblingOverlaps"].([]any); ok {
		for _, el := range sibs {
			if m, _ := el.(map[string]any); m != nil {
				for _, f := range verifyloop.AnyStringSlice(m["sharedFiles"]) {
					addFile(f)
				}
			}
		}
	}

	checkNames := map[string]bool{}
	for _, name := range verifyloop.AnyStringSlice(checksMap["passedChecks"]) {
		checkNames[strings.ToLower(name)] = true
	}
	for _, key := range []string{"failedChecks", "pendingChecks", "skippedChecks"} {
		if arr, ok := checksMap[key].([]any); ok {
			for _, el := range arr {
				if m, _ := el.(map[string]any); m != nil {
					if name := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(m["name"]))); name != "" {
						checkNames[name] = true
					}
				}
			}
		}
	}

	roRepos := verifyloop.AnyStringSlice(stage0["readOnlyRepos"])
	repoSlugLower := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(prMap["repo"])))

	canonicalize := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		if a, err := filepath.Abs(p); err == nil {
			return a
		}
		return filepath.Clean(p)
	}
	repoRoots := make([]string, 0, len(roRepos))
	for _, rp := range roRepos {
		if rp != "" {
			repoRoots = append(repoRoots, canonicalize(rp))
		}
	}

	fileExistsInKnownOrRepos := func(rawPath string) bool {
		cleanPath := strings.TrimSpace(rawPath)
		cleanPath = lineSuffixRe.ReplaceAllString(cleanPath, "")
		cleanPath = strings.TrimPrefix(cleanPath, "./")
		if cleanPath == "" || strings.ContainsRune(cleanPath, 0) || hasDotDotSegment(cleanPath) {
			return false
		}
		if knownFiles[cleanPath] {
			return true
		}
		for _, root := range repoRoots {
			var target string
			if filepath.IsAbs(cleanPath) {
				target = canonicalize(cleanPath)
			} else {
				target = canonicalize(filepath.Join(root, cleanPath))
			}
			rel, err := filepath.Rel(root, target)
			if err != nil || rel == "" || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				continue
			}
			if _, err := os.Stat(target); err == nil {
				return true
			}
		}
		return false
	}

	checkEmbeddedRefs := func(str string) bool {
		for _, m := range embeddedPRRefRe.FindAllStringSubmatch(str, -1) {
			n, err := strconv.Atoi(m[1])
			if err != nil {
				continue
			}
			if !knownPRNums[n] &&
				!knownIDs[fmt.Sprintf("audit #%d", n)] &&
				!knownIDs[fmt.Sprintf("overlap #%d", n)] &&
				!knownIDs[fmt.Sprintf("job #%d", n)] &&
				!knownIDs[strconv.Itoa(n)] {
				return false
			}
		}
		for _, m := range embeddedIssueRe.FindAllStringSubmatch(str, -1) {
			if !knownIssues[strings.ToUpper(m[1])] {
				return false
			}
		}
		return true
	}

	checkSubsystemFilePaths := func(str string, prefixLen int) bool {
		rest := str[prefixLen:]
		rest = urlStripRe.ReplaceAllString(rest, " ")
		rest = repoPRStripRe.ReplaceAllString(rest, " ")
		for _, m := range fileTokenRe.FindAllStringSubmatch(rest, -1) {
			token := strings.TrimRight(m[1], ".,;:)]")
			if token == "" || strings.Contains(token, "://") {
				continue
			}
			tokLower := strings.ToLower(token)
			if tokLower == "evidence.json" {
				continue
			}
			if repoSlugLower != "" && tokLower == repoSlugLower {
				continue
			}
			if !fileExistsInKnownOrRepos(token) {
				return false
			}
		}
		return true
	}

	isKnownSource := func(rawSource string) bool {
		s := strings.TrimSpace(rawSource)
		if len(s) < 2 {
			return false
		}
		lower := strings.ToLower(s)
		if knownSubsystemSources[lower] {
			return true
		}
		for k := range knownSubsystemSources {
			isPrefix := strings.HasPrefix(lower, k+":") ||
				strings.HasPrefix(lower, k+".") ||
				strings.HasPrefix(lower, k+" ")
			if isPrefix || strings.HasSuffix(lower, "/"+k) {
				if !checkEmbeddedRefs(s) {
					return false
				}
				if isPrefix && !checkSubsystemFilePaths(s, len(k)) {
					return false
				}
				return true
			}
		}
		if checkNames[lower] {
			return true
		}
		if knownIDs[lower] || knownIDs[strings.TrimPrefix(lower, "#")] {
			return true
		}
		if m := standalonePRRe.FindStringSubmatch(s); m != nil {
			n, _ := strconv.Atoi(m[1])
			return knownPRNums[n]
		}
		if m := standaloneIssueRe.FindStringSubmatch(s); m != nil {
			return knownIssues[strings.ToUpper(m[1])]
		}
		if shaPrefixRe.MatchString(s) {
			for _, sha := range knownSHAs {
				if strings.HasPrefix(sha, lower) {
					return true
				}
			}
			return false
		}
		return fileExistsInKnownOrRepos(s)
	}

	var ungrounded []string
	for _, item := range evidence {
		if !isKnownSource(item.Source) {
			ungrounded = append(ungrounded, item.Source)
		}
	}
	if len(ungrounded) > 0 {
		if len(ungrounded) > 5 {
			ungrounded = ungrounded[:5]
		}
		return fmt.Errorf("ungrounded evidence source(s) not present in evidence.json or mounted :ro repos: %s", strings.Join(ungrounded, ", "))
	}
	return nil
}

// ValidatePrStage1Grounding validates Stage 1 citations, ci_tier match, and caveat disclosure.
func ValidatePrStage1Grounding(val map[string]any, stage0 map[string]any) error {
	if err := ValidatePrFleetGrounding(verifyloop.ExtractEvidenceItems(val), stage0); err != nil {
		return err
	}
	expectedCITier := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(mapField(stage0, "checks")["ciTier"])))
	gotCITier := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(val["ci_tier"])))
	if expectedCITier != "" && gotCITier != expectedCITier {
		return fmt.Errorf("ci_tier mismatch: reported %q but deterministic Stage 0 observed %q", gotCITier, expectedCITier)
	}
	effectiveVerdict := verifyloop.AnyString(val["original_verdict"])
	if effectiveVerdict == "" {
		effectiveVerdict = verifyloop.AnyString(val["verdict"])
	}
	risks := verifyloop.AnyStringSlice(val["risks_and_caveats"])
	stage0Cautions := verifyloop.AnyStringSlice(mapField(stage0, "manualMergeEligibility")["cautions"])
	if effectiveVerdict == "manual_merge_candidate" && expectedCITier == "draft_green" && len(risks) == 0 {
		return errors.New("manual_merge_candidate with draft_green CI MUST include at least one explicit caveat in risks_and_caveats")
	}
	if effectiveVerdict == "manual_merge_candidate" && len(stage0Cautions) > 0 && len(risks) == 0 {
		return errors.New("manual_merge_candidate MUST disclose Stage 0 cautions in risks_and_caveats")
	}
	return nil
}

// ValidatePrStage2Grounding validates Stage 2 citations against stage0.
func ValidatePrStage2Grounding(val map[string]any, stage0 map[string]any) error {
	return ValidatePrFleetGrounding(verifyloop.ExtractEvidenceItems(val), stage0)
}

// ValidatePrStage3Grounding validates Stage 3 citations and lowercased ci_tier_confirmed (fixes #13269).
func ValidatePrStage3Grounding(val map[string]any, stage0 map[string]any) error {
	if err := ValidatePrFleetGrounding(verifyloop.ExtractEvidenceItems(val), stage0); err != nil {
		return err
	}
	expectedCITier := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(mapField(stage0, "checks")["ciTier"])))
	gotCITier := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(val["ci_tier_confirmed"])))
	if expectedCITier != "" && gotCITier != expectedCITier {
		return fmt.Errorf("ci_tier_confirmed mismatch: reported %q vs Stage 0 %q", gotCITier, expectedCITier)
	}
	return nil
}

// ValidatePrStage1Output validates Stage 1 JSON schema and optional Stage 0 grounding.
func ValidatePrStage1Output(obj map[string]any, stage0 map[string]any) (map[string]any, error) {
	val, err := verifyloop.ValidateFinalEnvelope(obj, verifyloop.EnvelopeOptions{
		StageLabel:       "PR Stage 1",
		Verdicts:         Stage1Verdicts,
		SummaryFields:    []string{"summary"},
		MinSummaryLength: 20,
		LowConfidenceDowngrade: map[string]string{
			"manual_merge_candidate":        "unsure_escalate",
			"overlap_or_superseded":         "unsure_escalate",
			"needs_architectural_diagnosis": "unsure_escalate",
		},
		ExtraValidate: func(raw map[string]any, ctx verifyloop.EnvelopeContext) (map[string]any, error) {
			ciTier := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(raw["ci_tier"])))
			if !slices.Contains(CITiers, ciTier) {
				return nil, fmt.Errorf("invalid ci_tier %q; expected one of %s", ciTier, strings.Join(CITiers, ", "))
			}
			rootCause := strings.TrimSpace(verifyloop.AnyString(raw["root_cause"]))
			if len(rootCause) < 10 {
				return nil, errors.New("root_cause must be a concrete factual explanation (>=10 chars)")
			}
			recAction := strings.TrimSpace(verifyloop.AnyString(raw["recommended_action"]))
			if highImpactStage1Verdicts[ctx.Verdict] && len(recAction) < 8 {
				return nil, fmt.Errorf("recommended_action is required (>=8 chars) for verdict %q", ctx.Verdict)
			}
			nudgeKind := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(raw["nudge_kind"])))
			if nudgeKind == "" {
				nudgeKind = "none"
			}
			if !slices.Contains(NudgeKinds, nudgeKind) {
				return nil, fmt.Errorf("invalid nudge_kind %q; expected one of %s", nudgeKind, strings.Join(NudgeKinds, ", "))
			}
			risks := verifyloop.AnyStringSlice(raw["risks_and_caveats"])
			if len(risks) > 10 {
				risks = risks[:10]
			}
			if risks == nil {
				risks = []string{}
			}
			unblockImpact := strings.TrimSpace(verifyloop.AnyString(raw["unblock_impact"]))
			if ctx.Verdict == "manual_merge_candidate" && len(unblockImpact) < 8 {
				return nil, errors.New("manual_merge_candidate requires a concrete unblock_impact (>=8 chars)")
			}
			if recAction == "" {
				recAction = "none"
			}
			return map[string]any{
				"ci_tier":            ciTier,
				"root_cause":         rootCause,
				"unblock_impact":     unblockImpact,
				"nudge_kind":         nudgeKind,
				"recommended_action": recAction,
				"suggested_command":  cutStr(strings.TrimSpace(verifyloop.AnyString(raw["suggested_command"])), 240),
				"risks_and_caveats":  risks,
			}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	if stage0 != nil {
		if err := ValidatePrStage1Grounding(val, stage0); err != nil {
			return nil, err
		}
	}
	return val, nil
}

// ValidatePrStage2Output validates Stage 2 adversarial JSON schema and optional grounding.
func ValidatePrStage2Output(obj map[string]any, stage0 map[string]any) (map[string]any, error) {
	val, err := verifyloop.ValidateFinalEnvelope(obj, verifyloop.EnvelopeOptions{
		StageLabel:       "PR Stage 2",
		Verdicts:         Stage2Verdicts,
		UppercaseVerdict: true,
		SummaryFields:    []string{"critique"},
		MinSummaryLength: 20,
		LowConfidenceDowngrade: map[string]string{
			"APPROVE":          "ESCALATE",
			"RECLASSIFY_NUDGE": "ESCALATE",
		},
		ExtraValidate: func(raw map[string]any, _ verifyloop.EnvelopeContext) (map[string]any, error) {
			if hgv, ok := raw["hard_gates_verified"].(bool); !ok || !hgv {
				return nil, errors.New(`stage 2 must explicitly set "hard_gates_verified": true after checking Stage 0 gates`)
			}
			counter := verifyloop.AnyStringSlice(raw["counter_evidence"])
			if len(counter) > 10 {
				counter = counter[:10]
			}
			if counter == nil {
				counter = []string{}
			}
			return map[string]any{
				"hard_gates_verified": true,
				"counter_evidence":    counter,
				"refined_action":      cutStr(strings.TrimSpace(verifyloop.AnyString(raw["refined_action"])), 300),
				"refined_command":     cutStr(strings.TrimSpace(verifyloop.AnyString(raw["refined_command"])), 240),
			}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	if stage0 != nil {
		if err := ValidatePrStage2Grounding(val, stage0); err != nil {
			return nil, err
		}
	}
	return val, nil
}

// ValidatePrStage3Output validates Stage 3 cross-family JSON schema and optional grounding.
func ValidatePrStage3Output(obj map[string]any, stage0 map[string]any) (map[string]any, error) {
	val, err := verifyloop.ValidateFinalEnvelope(obj, verifyloop.EnvelopeOptions{
		StageLabel:       "PR Stage 3",
		Verdicts:         Stage3Verdicts,
		UppercaseVerdict: true,
		SummaryFields:    []string{"rationale"},
		MinSummaryLength: 20,
		LowConfidenceDowngrade: map[string]string{
			"APPROVE_VERDICT":    "REJECT_ESCALATE",
			"DOWNGRADE_TO_NUDGE": "REJECT_ESCALATE",
		},
		ExtraValidate: func(raw map[string]any, _ verifyloop.EnvelopeContext) (map[string]any, error) {
			ciTier := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(raw["ci_tier_confirmed"])))
			if !slices.Contains(CITiers, ciTier) {
				return nil, fmt.Errorf("invalid ci_tier_confirmed %q; expected one of %s", ciTier, strings.Join(CITiers, ", "))
			}
			caveats := verifyloop.AnyStringSlice(raw["caveats"])
			if len(caveats) > 10 {
				caveats = caveats[:10]
			}
			if caveats == nil {
				caveats = []string{}
			}
			return map[string]any{
				"ci_tier_confirmed": ciTier,
				"caveats":           caveats,
				"final_action":      cutStr(strings.TrimSpace(verifyloop.AnyString(raw["final_action"])), 300),
				"final_command":     cutStr(strings.TrimSpace(verifyloop.AnyString(raw["final_command"])), 240),
			}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	if stage0 != nil {
		if err := ValidatePrStage3Grounding(val, stage0); err != nil {
			return nil, err
		}
	}
	return val, nil
}

func bucketForApprovedVerdict(verdict string) string {
	switch verdict {
	case "manual_merge_candidate":
		return BucketVerifiedManualMerge
	case "nudge_actionable":
		return BucketNudgeVerified
	case "needs_architectural_diagnosis":
		return BucketNeedsRearchitect
	case "overlap_or_superseded":
		return BucketOverlapSuperseded
	case "blocked_waiting_external":
		return BucketBlockedWaiting
	case "stacked_waiting_parent":
		return BucketStackedWaitingParent
	case "healthy_moving":
		return BucketHealthyMoving
	default:
		return BucketEscalated
	}
}

func stageRetryCount(rec *verifyloop.ItemRecord, stageID string) int {
	if rec == nil || rec.StageRetries == nil {
		return 0
	}
	return rec.StageRetries[stageID]
}

// ResolvePrPostStage1 enforces Stage 0 hard gates and evidence consistency fail-closed.
func ResolvePrPostStage1(rec *verifyloop.ItemRecord, s1 verifyloop.StageResult, maxStageRetries int) verifyloop.StageDecision {
	if !s1.OK {
		retries := stageRetryCount(rec, "stage1")
		if s1.Transient && retries < maxStageRetries {
			return verifyloop.StageDecision{
				Done:                true,
				Bucket:              verifyloop.BucketDeferred,
				FinalReason:         fmt.Sprintf("Stage 1 transient failure (retry %d/%d): %s", retries+1, maxStageRetries, s1.Error),
				IncrementRetry:      true,
				IncrementStageRetry: "stage1",
				ResetStageIDs:       []string{"stage1"},
			}
		}
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketEscalated,
			FinalReason: "Stage 1 failed closed: " + s1.Error,
		}
	}

	v1 := s1.Value
	verdict := verifyloop.AnyString(v1["verdict"])
	elig := mapField(rec.Stage0, "manualMergeEligibility")
	eligOK, _ := boolField(elig, "eligible")

	if verdict == "manual_merge_candidate" && !eligOK {
		blockers := verifyloop.AnyStringSlice(elig["hardBlockers"])
		bText := "missing Stage 0 manualMergeEligibility"
		if len(blockers) > 0 {
			bText = strings.Join(blockers, "; ")
		} else {
			blockers = []string{"missing manualMergeEligibility"}
		}
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketEscalated,
			FinalReason: fmt.Sprintf("Rejected Stage 1 manual_merge_candidate (failed Stage 0 hard gates: %s)", bText),
			Meta: map[string]any{
				"hardGateRejected": true,
				"hardBlockers":     blockers,
				"proposedVerdict":  "manual_merge_candidate",
			},
		}
	}

	if verdict == "healthy_moving" && HasOwnPrFailure(rec.Stage0, false) {
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketEscalated,
			FinalReason: "Rejected Stage 1 healthy_moving: Stage 0 evidence shows active own failure/blocker/conflict",
			Meta:        map[string]any{"proposedVerdict": "healthy_moving", "consistencyRejected": true},
		}
	}

	st := mapField(rec.Stage0, "stack")
	baseIsDef, hasBaseIsDef := boolField(st, "baseIsDefault")
	hasAnyParent := (hasBaseIsDef && !baseIsDef) ||
		len(intSliceField(st, "allParents")) > 0 ||
		len(verifyloop.AnyStringSlice(st["externalParents"])) > 0
	if verdict == "stacked_waiting_parent" && !hasAnyParent {
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketEscalated,
			FinalReason: "Rejected Stage 1 stacked_waiting_parent: Stage 0 evidence shows no open parent PR or non-default base",
			Meta:        map[string]any{"proposedVerdict": "stacked_waiting_parent", "consistencyRejected": true},
		}
	}

	if verdict == "unsure_escalate" {
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketEscalated,
			FinalReason: verifyloop.AnyString(v1["summary"]),
			Meta: map[string]any{
				"rootCause":         verifyloop.AnyString(v1["root_cause"]),
				"recommendedAction": verifyloop.AnyString(v1["recommended_action"]),
				"suggestedCommand":  verifyloop.AnyString(v1["suggested_command"]),
			},
		}
	}

	isFront, _ := boolField(mapField(rec.Stage0, "mergeLine"), "isFrontOfLine")
	ciUrgent, _ := boolField(mapField(rec.Stage0, "pr"), "ciUrgent")
	if highImpactStage1Verdicts[verdict] || isFront || ciUrgent {
		return verifyloop.StageDecision{
			Done: false,
			Meta: map[string]any{
				"proposedVerdict":   verdict,
				"ciTier":            verifyloop.AnyString(v1["ci_tier"]),
				"rootCause":         verifyloop.AnyString(v1["root_cause"]),
				"unblockImpact":     verifyloop.AnyString(v1["unblock_impact"]),
				"nudgeKind":         verifyloop.AnyString(v1["nudge_kind"]),
				"recommendedAction": verifyloop.AnyString(v1["recommended_action"]),
				"suggestedCommand":  verifyloop.AnyString(v1["suggested_command"]),
				"caveats":           verifyloop.AnyStringSlice(v1["risks_and_caveats"]),
			},
		}
	}

	return verifyloop.StageDecision{
		Done:        true,
		Bucket:      bucketForApprovedVerdict(verdict),
		FinalReason: verifyloop.AnyString(v1["summary"]),
		Meta: map[string]any{
			"ciTier":            verifyloop.AnyString(v1["ci_tier"]),
			"rootCause":         verifyloop.AnyString(v1["root_cause"]),
			"recommendedAction": verifyloop.AnyString(v1["recommended_action"]),
			"suggestedCommand":  verifyloop.AnyString(v1["suggested_command"]),
			"caveats":           verifyloop.AnyStringSlice(v1["risks_and_caveats"]),
		},
	}
}

func resolveNudgeSuggestedCommand(refined, fallback string, fromManualMerge bool) string {
	refinedCmd := strings.TrimSpace(refined)
	if refinedCmd != "" {
		if IsRawManualMergeCommand(refinedCmd) {
			return ""
		}
		return refinedCmd
	}
	if fromManualMerge {
		return ""
	}
	fallbackCmd := strings.TrimSpace(fallback)
	if IsRawManualMergeCommand(fallbackCmd) {
		return ""
	}
	return fallbackCmd
}

// ResolvePrPostStage2 enforces adversarial review verdicts and strips raw merge
// commands on RECLASSIFY_NUDGE (Audit #7603.5).
func ResolvePrPostStage2(rec *verifyloop.ItemRecord, s2 verifyloop.StageResult, maxStageRetries int) verifyloop.StageDecision {
	var s1Val map[string]any
	if rec != nil && rec.Stages != nil && rec.Stages["stage1"] != nil {
		s1Val = rec.Stages["stage1"].Value
	}
	if !s2.OK {
		retries := stageRetryCount(rec, "stage2")
		if s2.Transient && retries < maxStageRetries {
			return verifyloop.StageDecision{
				Done:                true,
				Bucket:              verifyloop.BucketDeferred,
				FinalReason:         fmt.Sprintf("Stage 2 transient failure (retry %d/%d): %s", retries+1, maxStageRetries, s2.Error),
				IncrementRetry:      true,
				IncrementStageRetry: "stage2",
				ResetStageIDs:       []string{"stage2"},
			}
		}
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketEscalated,
			FinalReason: "Stage 2 adversarial review failed closed: " + s2.Error,
		}
	}

	v2 := s2.Value
	v2Verdict := verifyloop.AnyString(v2["verdict"])
	s1Verdict := verifyloop.AnyString(s1Val["verdict"])

	if v2Verdict == "APPROVE" {
		elig := mapField(rec.Stage0, "manualMergeEligibility")
		eligOK, _ := boolField(elig, "eligible")
		if s1Verdict == "manual_merge_candidate" && !eligOK {
			blockers := verifyloop.AnyStringSlice(elig["hardBlockers"])
			bText := "missing Stage 0 eligibility"
			if len(blockers) > 0 {
				bText = strings.Join(blockers, "; ")
			}
			return verifyloop.StageDecision{
				Done:        true,
				Bucket:      BucketEscalated,
				FinalReason: "Blocked Stage 2 manual_merge_candidate by Stage 0 hard gates: " + bText,
				Meta:        map[string]any{"hardGateRejected": true},
			}
		}
		if highImpactStage1Verdicts[s1Verdict] {
			action := verifyloop.AnyString(v2["refined_action"])
			if action == "" {
				action = verifyloop.AnyString(s1Val["recommended_action"])
			}
			cmd := verifyloop.AnyString(v2["refined_command"])
			if cmd == "" {
				cmd = verifyloop.AnyString(s1Val["suggested_command"])
			}
			return verifyloop.StageDecision{
				Done:        false,
				Bucket:      BucketPendingCrossVerify,
				FinalReason: fmt.Sprintf("Passed Qwen4 Investigator + Adversarial Reviewer (%s); awaiting cross-family Stage 3 verification", s1Verdict),
				Meta: map[string]any{
					"effectiveVerdict":  s1Verdict,
					"recommendedAction": action,
					"suggestedCommand":  cmd,
				},
			}
		}
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      bucketForApprovedVerdict(s1Verdict),
			FinalReason: verifyloop.AnyString(s1Val["summary"]),
		}
	}

	if v2Verdict == "RECLASSIFY_NUDGE" {
		action := verifyloop.AnyString(v2["refined_action"])
		if action == "" {
			action = verifyloop.AnyString(v2["critique"])
		}
		return verifyloop.StageDecision{
			Done:        false,
			Bucket:      BucketPendingCrossVerify,
			FinalReason: fmt.Sprintf("Adversarial Reviewer reclassified %s -> nudge_actionable; awaiting cross-family Stage 3 verification", s1Verdict),
			Meta: map[string]any{
				"effectiveVerdict":  "nudge_actionable",
				"recommendedAction": action,
				"suggestedCommand": resolveNudgeSuggestedCommand(
					verifyloop.AnyString(v2["refined_command"]),
					verifyloop.AnyString(s1Val["suggested_command"]),
					s1Verdict == "manual_merge_candidate",
				),
			},
		}
	}

	return verifyloop.StageDecision{
		Done:        true,
		Bucket:      BucketEscalated,
		FinalReason: fmt.Sprintf("Stage 2 adversarial review (%s): %s", v2Verdict, verifyloop.AnyString(v2["critique"])),
		Meta: map[string]any{
			"counterEvidence": verifyloop.AnyStringSlice(v2["counter_evidence"]),
		},
	}
}

// ResolvePrPostStage3 enforces cross-family final verification, defense-in-depth
// Stage 0 hard gates, rate-limit deferral, and nudge command sanitization.
func ResolvePrPostStage3(rec *verifyloop.ItemRecord, s3 verifyloop.StageResult, maxStageRetries int) verifyloop.StageDecision {
	var s1Val map[string]any
	if rec != nil && rec.Stages != nil && rec.Stages["stage1"] != nil {
		s1Val = rec.Stages["stage1"].Value
	}
	effectiveVerdict := verifyloop.AnyString(rec.Meta["effectiveVerdict"])
	if effectiveVerdict == "" {
		effectiveVerdict = verifyloop.AnyString(s1Val["verdict"])
	}
	if effectiveVerdict == "" {
		effectiveVerdict = "unsure_escalate"
	}

	if !s3.OK && s3.RateLimited {
		return verifyloop.StageDecision{
			Done:                      true,
			Bucket:                    BucketPendingCrossVerify,
			FinalReason:               "Deferred on free-tier limit (zero paid/frontier quota spent): " + s3.Error,
			PauseModelRoleOnRateLimit: true,
		}
	}
	if !s3.OK {
		retries := stageRetryCount(rec, "stage3")
		if s3.Transient && retries < maxStageRetries {
			return verifyloop.StageDecision{
				Done:                true,
				Bucket:              BucketPendingCrossVerify,
				FinalReason:         fmt.Sprintf("Stage 3 transient failure (retry %d/%d): %s", retries+1, maxStageRetries, s3.Error),
				IncrementRetry:      true,
				IncrementStageRetry: "stage3",
				ResetStageIDs:       []string{"stage3"},
			}
		}
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketEscalated,
			FinalReason: "Stage 3 cross-family check failed closed: " + s3.Error,
		}
	}

	v3 := s3.Value
	v3Verdict := verifyloop.AnyString(v3["verdict"])

	if v3Verdict == "APPROVE_VERDICT" {
		elig := mapField(rec.Stage0, "manualMergeEligibility")
		eligOK, _ := boolField(elig, "eligible")
		if effectiveVerdict == "manual_merge_candidate" && !eligOK {
			blockers := verifyloop.AnyStringSlice(elig["hardBlockers"])
			bText := "missing Stage 0 eligibility"
			if len(blockers) > 0 {
				bText = strings.Join(blockers, "; ")
			}
			return verifyloop.StageDecision{
				Done:        true,
				Bucket:      BucketEscalated,
				FinalReason: "Blocked verified_manual_merge by Stage 0 hard gates: " + bText,
				Meta:        map[string]any{"hardGateRejected": true},
			}
		}
		mergedCaveats := dedupStrings(
			verifyloop.AnyStringSlice(elig["cautions"]),
			verifyloop.AnyStringSlice(rec.Meta["caveats"]),
			verifyloop.AnyStringSlice(v3["caveats"]),
		)
		if len(mergedCaveats) > 10 {
			mergedCaveats = mergedCaveats[:10]
		}
		action := firstNonEmpty(
			verifyloop.AnyString(v3["final_action"]),
			verifyloop.AnyString(rec.Meta["recommendedAction"]),
			verifyloop.AnyString(s1Val["recommended_action"]),
		)
		cmd := firstNonEmpty(
			verifyloop.AnyString(v3["final_command"]),
			verifyloop.AnyString(rec.Meta["suggestedCommand"]),
			verifyloop.AnyString(s1Val["suggested_command"]),
		)
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      bucketForApprovedVerdict(effectiveVerdict),
			FinalReason: verifyloop.AnyString(v3["rationale"]),
			Meta: map[string]any{
				"verifiedByCrossFamily": true,
				"ciTier":                verifyloop.AnyString(v3["ci_tier_confirmed"]),
				"caveats":               mergedCaveats,
				"recommendedAction":     action,
				"suggestedCommand":      cmd,
			},
		}
	}

	if v3Verdict == "DOWNGRADE_TO_NUDGE" {
		action := verifyloop.AnyString(v3["final_action"])
		if action == "" {
			action = verifyloop.AnyString(v3["rationale"])
		}
		caveats := verifyloop.AnyStringSlice(v3["caveats"])
		if len(caveats) == 0 {
			caveats = verifyloop.AnyStringSlice(rec.Meta["caveats"])
		}
		return verifyloop.StageDecision{
			Done:        true,
			Bucket:      BucketNudgeVerified,
			FinalReason: fmt.Sprintf("Cross-family verifier downgraded %s to nudge: %s", effectiveVerdict, verifyloop.AnyString(v3["rationale"])),
			Meta: map[string]any{
				"verifiedByCrossFamily": true,
				"ciTier":                verifyloop.AnyString(v3["ci_tier_confirmed"]),
				"caveats":               caveats,
				"recommendedAction":     action,
				"suggestedCommand": resolveNudgeSuggestedCommand(
					verifyloop.AnyString(v3["final_command"]),
					verifyloop.AnyString(rec.Meta["suggestedCommand"]),
					effectiveVerdict == "manual_merge_candidate",
				),
			},
		}
	}

	return verifyloop.StageDecision{
		Done:        true,
		Bucket:      BucketEscalated,
		FinalReason: fmt.Sprintf("Cross-family verifier rejected/escalated (%s): %s", effectiveVerdict, verifyloop.AnyString(v3["rationale"])),
		Meta: map[string]any{
			"caveats": verifyloop.AnyStringSlice(v3["caveats"]),
		},
	}
}

func dedupStrings(groups ...[]string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, g := range groups {
		for _, s := range g {
			if s != "" && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
