package prfleet

import (
	"fmt"
	"regexp"
	"strings"

	"git.jmann.me/claude/waypoint/internal/verifyloop"
)

var (
	nonPRPushOnlyCheckRe            = regexp.MustCompile(`(?i)(?:^|[\s/_-])(deploy|release|advisories)(?:$|[\s/_-])`)
	allowlistedManualMergeReadiness = regexp.MustCompile(`(?i)^(?:still a draft|waiting for PR overlap reconciliation\b)`)
	stackWaitReasonRe               = regexp.MustCompile(`(?i)^(?:merges?\s+after\b|stacked\s+on\b)`)
	waitingOnParentRe               = regexp.MustCompile(`(?i)merges?\s+after\b|stacked\s+on|base\s+branch`)
	rawManualMergeRe                = regexp.MustCompile(`(?i)\bwp\s+pr\s+merge\b`)
	whenReadyFlagRe                 = regexp.MustCompile(`(?i)--when-ready\b`)
	skippedWordRe                   = regexp.MustCompile(`(?i)\bskipped\b`)
	stillADraftExactRe              = regexp.MustCompile(`(?i)^still a draft$`)
	whitespaceCollapseRe            = regexp.MustCompile(`\s+`)

	blockingSeverities = map[string]bool{
		"critical": true,
		"high":     true,
		"medium":   true,
		"p0":       true,
		"p1":       true,
		"p2":       true,
	}
	nonFailingTodoStates = map[string]bool{
		"success":     true,
		"passed":      true,
		"neutral":     true,
		"skipped":     true,
		"pending":     true,
		"running":     true,
		"queued":      true,
		"in_progress": true,
	}
)

// IsRawManualMergeCommand returns true when cmd invokes `wp pr merge` without `--when-ready`.
func IsRawManualMergeCommand(cmd string) bool {
	return rawManualMergeRe.MatchString(cmd) && !whenReadyFlagRe.MatchString(cmd)
}

func collapseWS(s string, maxLen int) string {
	t := strings.TrimSpace(whitespaceCollapseRe.ReplaceAllString(s, " "))
	if maxLen > 0 && len(t) > maxLen {
		return t[:maxLen]
	}
	return t
}

func cutStr(s string, maxLen int) string {
	if maxLen > 0 && len(s) > maxLen {
		return s[:maxLen]
	}
	return s
}

// ClassifyChecks maps shipping + todo checks into an explicit CI tier
// (`full_green | draft_green | pending | failed | none`).
// Fails closed on todo checks with empty state (fixes #13270) and on 0 shipping checks.
func ClassifyChecks(prDetail PullDetail, todo PullTodo) CheckClassification {
	var checks []ShippingCheck
	if prDetail.Shipping != nil {
		checks = prDetail.Shipping.Checks
	}
	var passed, skipped, failed, pending []CheckItemView

	for _, c := range checks {
		name := strings.TrimSpace(c.Name)
		if name == "" {
			name = "unnamed"
		}
		st := strings.ToLower(strings.TrimSpace(c.State))
		desc := cutStr(c.Description, 180)
		switch st {
		case "failure", "failed", "error", "cancelled", "canceled":
			failed = append(failed, CheckItemView{Name: name, State: st, Description: desc, URL: c.URL})
		case "pending", "running", "queued", "in_progress":
			pending = append(pending, CheckItemView{Name: name, State: st, Description: desc, URL: c.URL})
		case "skipped":
			skipped = append(skipped, CheckItemView{Name: name, State: st, Description: desc})
		case "success", "passed", "neutral":
			if st == "success" && skippedWordRe.MatchString(desc) {
				skipped = append(skipped, CheckItemView{Name: name, State: st, Description: desc})
			} else {
				passed = append(passed, CheckItemView{Name: name, State: st, Description: desc})
			}
		default:
			unknownState := st
			if unknownState == "" {
				unknownState = "unknown"
			}
			pending = append(pending, CheckItemView{Name: name, State: unknownState, Description: desc, URL: c.URL})
		}
	}

	for _, tc := range todo.Checks {
		name := strings.TrimSpace(tc.Name)
		if name == "" {
			name = strings.TrimSpace(tc.Check)
		}
		todoState := strings.ToLower(strings.TrimSpace(tc.State))
		// Fail closed on empty or unrecognized todo check states (fixes #13270).
		if todoState != "" && nonFailingTodoStates[todoState] {
			continue
		}
		if name == "" {
			name = "unnamed"
		}
		dup := false
		for _, f := range failed {
			if f.Name == name {
				dup = true
				break
			}
		}
		if !dup {
			stVal := strings.TrimSpace(tc.State)
			if stVal == "" {
				stVal = "failed"
			}
			desc := tc.Summary
			if desc == "" {
				desc = tc.Description
			}
			if desc == "" {
				desc = tc.Excerpt
			}
			failed = append(failed, CheckItemView{
				Name:        name,
				State:       stVal,
				Description: cutStr(desc, 240),
				URL:         tc.URL,
			})
		}
	}

	summaryCI := strings.ToLower(strings.TrimSpace(prDetail.CI))
	isDraft := strings.ToLower(strings.TrimSpace(prDetail.State)) == "draft"
	fullTierSkipped := false
	for _, c := range skipped {
		if !nonPRPushOnlyCheckRe.MatchString(c.Name) {
			fullTierSkipped = true
			break
		}
	}

	var ciTier string
	switch {
	case len(failed) > 0 || summaryCI == "failed" || summaryCI == "failure" || summaryCI == "error":
		ciTier = "failed"
	case len(pending) > 0 || summaryCI == "pending" || summaryCI == "running":
		ciTier = "pending"
	case len(passed) > 0:
		if isDraft || fullTierSkipped {
			ciTier = "draft_green"
		} else {
			ciTier = "full_green"
		}
	default:
		ciTier = "none"
	}

	if summaryCI == "" {
		summaryCI = "unknown"
	}
	failedCap := capChecks(failed, 15)
	pendingCap := capChecks(pending, 15)
	skippedCap := capChecks(skipped, 15)
	passedNames := make([]string, 0, minInt(len(passed), 25))
	for i := 0; i < len(passed) && i < 25; i++ {
		passedNames = append(passedNames, passed[i].Name)
	}

	return CheckClassification{
		CITier:          ciTier,
		SummaryCI:       summaryCI,
		IsDraft:         isDraft,
		TotalChecks:     len(checks),
		PassedCount:     len(passed),
		SkippedCount:    len(skipped),
		FailedCount:     len(failed),
		PendingCount:    len(pending),
		FullTierSkipped: fullTierSkipped,
		FailedChecks:    failedCap,
		PendingChecks:   pendingCap,
		SkippedChecks:   skippedCap,
		PassedChecks:    passedNames,
	}
}

func capChecks(in []CheckItemView, maxLen int) []CheckItemView {
	if len(in) == 0 {
		return []CheckItemView{}
	}
	if len(in) > maxLen {
		return in[:maxLen]
	}
	return in
}

// ClassifyOpenFindings separates live actionable comments & current-head blocking
// findings from stale pre-head rows.
func ClassifyOpenFindings(prDetail PullDetail, todo PullTodo) OpenItemsClassification {
	headSHA := strings.ToLower(strings.TrimSpace(prDetail.HeadSHA))

	todoComments := make([]TodoCommentView, 0, len(todo.Comments))
	for _, c := range todo.Comments {
		todoComments = append(todoComments, TodoCommentView{
			ID:      verifyloop.AnyString(c.ID),
			Author:  c.Author,
			Bot:     c.Bot,
			Path:    c.Path,
			Line:    c.Line,
			Excerpt: collapseWS(c.Body, 280),
		})
	}

	todoFindings := make([]TodoFindingView, 0, len(todo.Findings))
	for _, f := range todo.Findings {
		todoFindings = append(todoFindings, TodoFindingView{
			ID:       verifyloop.AnyString(f.ID),
			Title:    cutStr(f.Title, 160),
			Path:     f.Path,
			Line:     f.Line,
			Severity: strings.ToLower(strings.TrimSpace(f.Severity)),
			Problem:  collapseWS(f.Problem, 280),
		})
	}

	var currentHeadOpen, stalePreHeadOpen []OpenFindingView
	if prDetail.Shipping != nil {
		for _, f := range prDetail.Shipping.Findings {
			if strings.ToLower(strings.TrimSpace(f.State)) != "open" {
				continue
			}
			fSHA := strings.ToLower(strings.TrimSpace(f.HeadSHA))
			row := OpenFindingView{
				ID:       verifyloop.AnyString(f.ID),
				Severity: strings.ToLower(strings.TrimSpace(f.Severity)),
				Path:     f.Path,
				Line:     f.Line,
				HeadSHA:  cutStr(fSHA, 7),
				Claim:    collapseWS(f.Claim, 240),
			}
			sameHead := headSHA == "" || fSHA == "" || shaMatches(fSHA, headSHA)
			if sameHead {
				currentHeadOpen = append(currentHeadOpen, row)
			} else {
				stalePreHeadOpen = append(stalePreHeadOpen, row)
			}
		}
	}

	blockingIDs := map[string]bool{}
	for _, f := range todoFindings {
		k := f.ID
		if k == "" {
			k = f.Title
		}
		blockingIDs["todo:"+k] = true
	}
	for _, f := range currentHeadOpen {
		if blockingSeverities[f.Severity] {
			k := f.ID
			if k == "" {
				k = fmt.Sprintf("%s:%d", f.Path, f.Line)
			}
			blockingIDs["ship:"+k] = true
		}
	}

	tcCap := todoComments
	if len(tcCap) > 25 {
		tcCap = tcCap[:25]
	}
	tfCap := todoFindings
	if len(tfCap) > 25 {
		tfCap = tfCap[:25]
	}
	curCap := currentHeadOpen
	if len(curCap) > 25 {
		curCap = curCap[:25]
	}
	if curCap == nil {
		curCap = []OpenFindingView{}
	}
	staleCap := stalePreHeadOpen
	if len(staleCap) > 15 {
		staleCap = staleCap[:15]
	}
	if staleCap == nil {
		staleCap = []OpenFindingView{}
	}

	return OpenItemsClassification{
		TodoCommentsCount:             len(todoComments),
		TodoComments:                  tcCap,
		TodoFindingsCount:             len(todoFindings),
		TodoFindings:                  tfCap,
		CurrentHeadOpenFindingsCount:  len(currentHeadOpen),
		CurrentHeadOpenFindings:       curCap,
		StalePreHeadOpenFindingsCount: len(stalePreHeadOpen),
		StalePreHeadOpenFindings:      staleCap,
		BlockingOpenFindingsCount:     len(blockingIDs),
	}
}

func mapField(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	sub, _ := m[key].(map[string]any)
	return sub
}

func boolField(m map[string]any, key string) (bool, bool) {
	if m == nil {
		return false, false
	}
	v, ok := m[key].(bool)
	return v, ok
}

func intField(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	switch x := m[key].(type) {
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

func floatField(m map[string]any, key string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	switch x := m[key].(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}

func intSliceField(m map[string]any, key string) []int {
	if m == nil {
		return nil
	}
	switch x := m[key].(type) {
	case []int:
		return x
	case []any:
		out := make([]int, 0, len(x))
		for _, el := range x {
			switch n := el.(type) {
			case int:
				out = append(out, n)
			case int64:
				out = append(out, int(n))
			case float64:
				out = append(out, int(n))
			}
		}
		return out
	default:
		return nil
	}
}

func isReviewGateBlocking(ev map[string]any) bool {
	gate := mapField(ev, "reviewGate")
	if gate == nil {
		return false
	}
	enabled, _ := boolField(gate, "enabled")
	if !enabled {
		return false
	}
	pr := mapField(ev, "pr")
	headSHA := verifyloop.AnyString(pr["headSha"])
	if verifyloop.AnyString(gate["state"]) != "success" {
		return true
	}
	if intField(gate, "open") > 0 {
		return true
	}
	gateSHA := verifyloop.AnyString(gate["sha"])
	if gateSHA != "" && headSHA != "" && !shaMatches(gateSHA, headSHA) {
		return true
	}
	return false
}

func blockingReadinessReasons(ev map[string]any, allowStackWait bool) []string {
	readiness := mapField(ev, "readiness")
	reasons := verifyloop.AnyStringSlice(readiness["reasons"])
	var blocking []string
	for _, r := range reasons {
		rs := strings.TrimSpace(r)
		if rs == "" {
			continue
		}
		if allowlistedManualMergeReadiness.MatchString(rs) {
			continue
		}
		if allowStackWait && stackWaitReasonRe.MatchString(rs) {
			continue
		}
		blocking = append(blocking, cutStr(rs, 180))
	}
	return blocking
}

func blockingActiveHolds(ev map[string]any) []string {
	raw, _ := ev["holds"].([]any)
	var blocking []string
	for _, entry := range raw {
		h, _ := entry.(map[string]any)
		if h == nil {
			continue
		}
		if strings.TrimSpace(verifyloop.AnyString(h["until"])) != "" {
			continue
		}
		what := strings.TrimSpace(verifyloop.AnyString(h["what"]))
		if what == "" {
			continue
		}
		if allowlistedManualMergeReadiness.MatchString(what) {
			continue
		}
		blocking = append(blocking, cutStr(what, 180))
	}
	return blocking
}

func requiredFetchErrors(ev map[string]any) []string {
	fe := mapField(ev, "fetchErrors")
	if fe == nil {
		return nil
	}
	var errs []string
	for _, k := range []string{"readiness", "todo", "churn", "overlaps"} {
		if msg := strings.TrimSpace(verifyloop.AnyString(fe[k])); msg != "" {
			errs = append(errs, k+": "+cutStr(msg, 120))
		}
	}
	return errs
}

// HasOwnPrFailure is the shared fail-closed predicate for whether a PR has any
// own failure, conflict, open review/audit blocker, churn hold, review-gate blocker,
// or incomplete required fetch.
func HasOwnPrFailure(ev map[string]any, allowStackWait bool) bool {
	pr := mapField(ev, "pr")
	checks := mapField(ev, "checks")
	openItems := mapField(ev, "openItems")
	git := mapField(ev, "git")
	churn := mapField(ev, "churn")
	todo := mapField(ev, "todo")

	if len(requiredFetchErrors(ev)) > 0 {
		return true
	}
	if strings.TrimSpace(verifyloop.AnyString(pr["supersededAt"])) != "" {
		return true
	}
	if verifyloop.AnyString(checks["ciTier"]) == "failed" {
		return true
	}
	if conflict, _ := boolField(todo, "conflict"); conflict {
		return true
	}
	if mergeable, ok := boolField(pr, "mergeable"); ok && !mergeable {
		return true
	}
	if verifyloop.AnyString(mapField(git, "mergeDefault")["status"]) == "conflict" ||
		verifyloop.AnyString(mapField(git, "mergeBase")["status"]) == "conflict" {
		return true
	}
	if intField(openItems, "todoCommentsCount") > 0 || intField(openItems, "blockingOpenFindingsCount") > 0 {
		return true
	}
	if isReviewGateBlocking(ev) {
		return true
	}
	if hold, _ := boolField(churn, "holdActive"); hold {
		return true
	}
	if tripped, _ := boolField(churn, "tripped"); tripped {
		return true
	}
	if len(blockingReadinessReasons(ev, allowStackWait)) > 0 {
		return true
	}
	return false
}

// EvaluateManualMergeEligibility is the deterministic fail-closed hard gate for
// manual merge eligibility. No LLM stage may promote a PR to verified_manual_merge
// when Eligible != true.
func EvaluateManualMergeEligibility(ev map[string]any) ManualMergeEligibility {
	pr := mapField(ev, "pr")
	checks := mapField(ev, "checks")
	openItems := mapField(ev, "openItems")
	stack := mapField(ev, "stack")
	git := mapField(ev, "git")
	churn := mapField(ev, "churn")
	line := mapField(ev, "mergeLine")
	todo := mapField(ev, "todo")

	hardBlockers := []string{}
	cautions := []string{}
	impactSignals := []string{}
	impactScore := 0

	if fetchErrs := requiredFetchErrors(ev); len(fetchErrs) > 0 {
		hardBlockers = append(hardBlockers, "Incomplete live evidence ("+strings.Join(fetchErrs, "; ")+")")
	}

	if strings.TrimSpace(verifyloop.AnyString(pr["supersededAt"])) != "" {
		by := verifyloop.AnyStringSlice(pr["supersededBy"])
		suffix := ""
		if len(by) > 0 {
			suffix = " by " + strings.Join(by, ", ")
		}
		hardBlockers = append(hardBlockers, "PR is superseded"+suffix)
	}

	baseIsDefault, hasBaseIsDefault := boolField(stack, "baseIsDefault")
	allParents := intSliceField(stack, "allParents")
	extParents := verifyloop.AnyStringSlice(stack["externalParents"])
	if (hasBaseIsDefault && !baseIsDefault) || len(allParents) > 0 || len(extParents) > 0 {
		var parts []string
		if len(allParents) > 0 {
			parts = append(parts, "stacked on open parent PR(s) "+joinPRNums(allParents))
		}
		if len(extParents) > 0 {
			parts = append(parts, "waits on cross-repo PR(s): "+strings.Join(extParents, ", "))
		}
		if len(parts) == 0 {
			baseRef := verifyloop.AnyString(stack["baseRef"])
			if baseRef == "" {
				baseRef = verifyloop.AnyString(pr["baseRef"])
			}
			defBr := verifyloop.AnyString(stack["defaultBranch"])
			if defBr == "" {
				defBr = "main"
			}
			parts = append(parts, fmt.Sprintf("base_ref is %q (not %q)", baseRef, defBr))
		}
		hardBlockers = append(hardBlockers, "Not independently mergeable onto default branch: "+strings.Join(parts, "; "))
	}

	if emptyDiff, _ := boolField(git, "emptyDiffVsDefault"); emptyDiff {
		hardBlockers = append(hardBlockers, "Empty net diff vs origin default branch (already landed; close/supersede instead of merging)")
	}

	mergeDefault := mapField(git, "mergeDefault")
	mergeDefStatus := verifyloop.AnyString(mergeDefault["status"])
	todoConflict, _ := boolField(todo, "conflict")
	mergeable, hasMergeable := boolField(pr, "mergeable")
	gitAvailable, _ := boolField(git, "available")
	refAvailable, _ := boolField(git, "refAvailable")
	refMatches, _ := boolField(git, "refMatchesHeadSha")

	switch {
	case mergeDefStatus == "conflict" || todoConflict || (hasMergeable && !mergeable):
		cf := verifyloop.AnyStringSlice(mergeDefault["conflictFiles"])
		if len(cf) > 5 {
			cf = cf[:5]
		}
		suffix := ""
		if len(cf) > 0 {
			suffix = " (" + strings.Join(cf, ", ") + ")"
		}
		hardBlockers = append(hardBlockers, "Merge conflict with default branch"+suffix)
	case !gitAvailable || !refAvailable:
		hardBlockers = append(hardBlockers, "Local git checkout/ref unavailable — merge-tree, empty-diff, and ancestry stacking not verified")
	case !refMatches:
		hardBlockers = append(hardBlockers, "Local git ref does not match PR head_sha (mergeability not verified on current head)")
	case mergeDefStatus != "clean" && mergeDefStatus != "up_to_date":
		hardBlockers = append(hardBlockers, "Mergeability against default branch could not be verified clean on current head")
	}

	ciTier := verifyloop.AnyString(checks["ciTier"])
	if ciTier == "" {
		ciTier = "none"
	}
	switch ciTier {
	case "failed":
		names := extractCheckNames(checks["failedChecks"], 4)
		suffix := ""
		if len(names) > 0 {
			suffix = " (" + strings.Join(names, ", ") + ")"
		}
		hardBlockers = append(hardBlockers, "CI failed"+suffix)
	case "pending":
		names := extractCheckNames(checks["pendingChecks"], 4)
		suffix := ""
		if len(names) > 0 {
			suffix = " (" + strings.Join(names, ", ") + ")"
		}
		hardBlockers = append(hardBlockers, "CI still pending/running"+suffix)
	case "none":
		hardBlockers = append(hardBlockers, "No verified CI checks reported on current head")
	}

	if tc := intField(openItems, "todoCommentsCount"); tc > 0 {
		hardBlockers = append(hardBlockers, fmt.Sprintf("%d unaddressed review comment(s) in wp pr todo", tc))
	}
	if bf := intField(openItems, "blockingOpenFindingsCount"); bf > 0 {
		hardBlockers = append(hardBlockers, fmt.Sprintf("%d open blocking review/audit finding(s) on current head", bf))
	}

	if isReviewGateBlocking(ev) {
		gate := mapField(ev, "reviewGate")
		gState := verifyloop.AnyString(gate["state"])
		gOpen := intField(gate, "open")
		gSHA := cutStr(verifyloop.AnyString(gate["sha"]), 7)
		gNote := verifyloop.AnyString(gate["note"])
		var detailTxt string
		switch {
		case gState != "success":
			if gState == "" {
				gState = "unevaluated"
			}
			detailTxt = fmt.Sprintf("state=%q", gState)
		case gOpen > 0:
			detailTxt = fmt.Sprintf("%d open finding(s)", gOpen)
		default:
			detailTxt = fmt.Sprintf("evaluated on stale SHA %s", gSHA)
		}
		if gNote != "" {
			detailTxt += ": " + gNote
		}
		hardBlockers = append(hardBlockers, fmt.Sprintf("Review gate not green (%s)", detailTxt))
	}

	for _, rs := range blockingReadinessReasons(ev, false) {
		hardBlockers = append(hardBlockers, "Waypoint readiness blocker: "+rs)
	}
	for _, hw := range blockingActiveHolds(ev) {
		dup := false
		for _, b := range hardBlockers {
			if strings.Contains(b, hw) {
				dup = true
				break
			}
		}
		if !dup {
			hardBlockers = append(hardBlockers, "Active Waypoint hold: "+hw)
		}
	}
	if hold, _ := boolField(churn, "holdActive"); hold {
		hardBlockers = append(hardBlockers, "Active PR churn hold requires architectural diagnosis before merging")
	}

	// Cautions (disclosed even when eligible == true).
	if ciTier == "draft_green" {
		cautions = append(cautions, "Draft-tier CI only: full-tier checks (e.g. e2e/full) have not run yet; manual merge will run full CI on main.")
	}
	if behind := intField(git, "behindDefault"); behind > 0 {
		defBr := verifyloop.AnyString(stack["defaultBranch"])
		if defBr == "" {
			defBr = "main"
		}
		cautions = append(cautions, fmt.Sprintf("%d commit(s) behind origin/%s (git merge-tree verified clean).", behind, defBr))
	}
	if stale := intField(openItems, "stalePreHeadOpenFindingsCount"); stale > 0 {
		cautions = append(cautions, fmt.Sprintf("%d stale pre-head open finding row(s) in wp pr show (not on current head; confirm superseded).", stale))
	}
	siblingOverlaps, _ := ev["siblingOverlaps"].([]any)
	var siblingConflictRefs []string
	uncheckedSiblings := 0
	for _, entry := range siblingOverlaps {
		o, _ := entry.(map[string]any)
		if o == nil {
			continue
		}
		switch verifyloop.AnyString(o["mergeStatus"]) {
		case "conflict":
			siblingConflictRefs = append(siblingConflictRefs, fmt.Sprintf("#%d", intField(o, "otherPr")))
		case "unchecked", "unknown":
			uncheckedSiblings++
		}
	}
	if len(siblingConflictRefs) > 0 {
		cautions = append(cautions, fmt.Sprintf("Hunk conflict with open sibling PR(s): %s (merging this PR will require those siblings to rebase).", strings.Join(siblingConflictRefs, ", ")))
	}
	if uncheckedSiblings > 0 {
		cautions = append(cautions, fmt.Sprintf("%d shared-file sibling pair(s) were not merge-tree checked (pairwise cap reached).", uncheckedSiblings))
	}
	readiness := mapField(ev, "readiness")
	var allowlistedNonDraft []string
	for _, r := range verifyloop.AnyStringSlice(readiness["reasons"]) {
		rs := strings.TrimSpace(r)
		if rs != "" && !stillADraftExactRe.MatchString(rs) && allowlistedManualMergeReadiness.MatchString(rs) {
			allowlistedNonDraft = append(allowlistedNonDraft, rs)
		}
	}
	if len(allowlistedNonDraft) > 0 {
		if len(allowlistedNonDraft) > 4 {
			allowlistedNonDraft = allowlistedNonDraft[:4]
		}
		cautions = append(cautions, "Waypoint readiness holds: "+strings.Join(allowlistedNonDraft, "; "))
	}

	// Impact ranking signals.
	if isFront, _ := boolField(line, "isFrontOfLine"); isFront {
		stalled, _ := boolField(line, "lineStalled")
		behind := intField(line, "waitingBehind")
		if stalled {
			impactScore += 100
			impactSignals = append(impactSignals, fmt.Sprintf("Front of STALLED merge line (%d armed PR(s) waiting behind it)", behind))
		} else {
			impactScore += 60
			impactSignals = append(impactSignals, fmt.Sprintf("Front of merge line (%d armed PR(s) behind it)", behind))
		}
	} else if pos := intField(line, "position"); pos > 0 && pos <= 3 {
		impactScore += 25
		impactSignals = append(impactSignals, fmt.Sprintf("Near front of merge line (#%d)", pos))
	}
	blocksPRs := intSliceField(stack, "blocksPRs")
	if len(blocksPRs) > 0 {
		impactScore += 50 * len(blocksPRs)
		impactSignals = append(impactSignals, fmt.Sprintf("Unblocks %d stacked/ordered child PR(s): %s", len(blocksPRs), joinPRNums(blocksPRs)))
	}
	ciUrgent, _ := boolField(pr, "ciUrgent")
	inDoctor, _ := boolField(ev, "inCiDoctorWork")
	if ciUrgent || inDoctor {
		impactScore += 40
		if ciUrgent {
			impactSignals = append(impactSignals, "Marked ci-urgent")
		} else {
			impactSignals = append(impactSignals, "Fixes CI / merge-line infrastructure (listed in wp ci doctor)")
		}
	}
	if armed, _ := boolField(pr, "armed"); !armed {
		impactScore += 20
		impactSignals = append(impactSignals, "Currently unarmed despite passing checks")
	}
	if ciTier == "full_green" {
		impactScore += 15
		impactSignals = append(impactSignals, "Full-tier CI green")
	}

	return ManualMergeEligibility{
		Eligible:      len(hardBlockers) == 0,
		CITier:        ciTier,
		HardBlockers:  hardBlockers,
		Cautions:      cautions,
		ImpactScore:   impactScore,
		ImpactSignals: impactSignals,
	}
}

// Stage0Decision is returned by EvaluatePrStage0.
type Stage0Decision struct {
	ShortCircuit bool
	RuleID       string
	Bucket       string
	FinalReason  string
	Meta         map[string]any
}

// EvaluatePrStage0 applies deterministic Stage 0 short-circuits ONLY for 100%
// objective cases. Never short-circuits a manual_merge_candidate.
func EvaluatePrStage0(ev map[string]any, deep bool) Stage0Decision {
	if deep {
		return Stage0Decision{}
	}
	git := mapField(ev, "git")
	stack := mapField(ev, "stack")
	checks := mapField(ev, "checks")
	babysit := mapField(ev, "babysit")
	line := mapField(ev, "mergeLine")
	pr := mapField(ev, "pr")

	var eligEligible bool
	if em := mapField(ev, "manualMergeEligibility"); em != nil {
		eligEligible, _ = boolField(em, "eligible")
	} else {
		eligEligible = EvaluateManualMergeEligibility(ev).Eligible
	}

	// Rule 1: Mathematically empty net diff vs origin/<default> on verified head SHA.
	emptyDiff, _ := boolField(git, "emptyDiffVsDefault")
	refMatches, _ := boolField(git, "refMatchesHeadSha")
	if emptyDiff && refMatches {
		shortSHA := cutStr(verifyloop.AnyString(pr["headSha"]), 7)
		if shortSHA == "" {
			shortSHA = cutStr(verifyloop.AnyString(git["resolvedSha"]), 7)
		}
		defBr := verifyloop.AnyString(stack["defaultBranch"])
		if defBr == "" {
			defBr = "main"
		}
		repo := verifyloop.AnyString(pr["repo"])
		num := intField(pr, "number")
		return Stage0Decision{
			ShortCircuit: true,
			RuleID:       "rule1_already_on_main",
			Bucket:       BucketOverlapSuperseded,
			FinalReason:  fmt.Sprintf("Empty net diff vs origin/%s on verified head %s — changes are already landed", defBr, shortSHA),
			Meta: map[string]any{
				"recommendedAction": fmt.Sprintf("Verify and close/supersede %s#%d (0 net diff vs %s)", repo, num, defBr),
				"suggestedCommand":  fmt.Sprintf("wp pr show %d --repo %s", num, repo),
			},
		}
	}

	// Rule 2: Stacked child PR cleanly waiting ONLY on its open parent PR.
	hasOpenParent := (stack["baseParent"] != nil) ||
		len(intSliceField(stack, "mergesAfterParents")) > 0 ||
		len(verifyloop.AnyStringSlice(stack["externalParents"])) > 0
	waitText := verifyloop.AnyString(babysit["wait"])
	if waitText == "" {
		waitText = verifyloop.AnyString(line["wait"])
	}
	reasons := verifyloop.AnyStringSlice(mapField(ev, "readiness")["reasons"])
	waitingOnParent := waitingOnParentRe.MatchString(waitText)
	if !waitingOnParent {
		for _, r := range reasons {
			if waitingOnParentRe.MatchString(r) {
				waitingOnParent = true
				break
			}
		}
	}
	ciUrgent, _ := boolField(pr, "ciUrgent")
	isFront, _ := boolField(line, "isFrontOfLine")
	ownFailStacked := HasOwnPrFailure(ev, true)
	if hasOpenParent && !ciUrgent && !isFront && !ownFailStacked && waitingOnParent {
		var parentLabels []string
		for _, n := range intSliceField(stack, "allParents") {
			parentLabels = append(parentLabels, fmt.Sprintf("#%d", n))
		}
		parentLabels = append(parentLabels, verifyloop.AnyStringSlice(stack["externalParents"])...)
		joined := strings.Join(parentLabels, ", ")
		return Stage0Decision{
			ShortCircuit: true,
			RuleID:       "rule2_stacked_waiting_parent",
			Bucket:       BucketStackedWaitingParent,
			FinalReason:  fmt.Sprintf("Clean stacked PR waiting on open parent PR(s) %s (0 own failures/comments/conflicts)", joined),
			Meta: map[string]any{
				"recommendedAction": fmt.Sprintf("Wait for parent PR(s) %s to merge first", joined),
			},
		}
	}

	// Rule 3: Actively moving, non-stalled, non-conflicted, non-churning PR with checks running cleanly.
	bActive, _ := boolField(babysit, "active")
	bState := verifyloop.AnyString(babysit["state"])
	activeBabysit := bActive && (bState == "working" || bState == "watching")
	recentActivity := false
	if wa, ok := floatField(line, "waitAgeHours"); ok {
		recentActivity = wa < 2
	} else if hsa, ok := floatField(pr, "hoursSinceActivity"); ok {
		recentActivity = hsa < 2
	}
	nonCleanSiblings := 0
	if sibs, ok := ev["siblingOverlaps"].([]any); ok {
		for _, entry := range sibs {
			o, _ := entry.(map[string]any)
			if o != nil && verifyloop.AnyString(o["mergeStatus"]) != "clean" {
				nonCleanSiblings++
			}
		}
	}
	gitAvailable, _ := boolField(git, "available")
	mergeDefStatus := verifyloop.AnyString(mapField(git, "mergeDefault")["status"])
	gitNotUnknownConflict := !gitAvailable || mergeDefStatus == "clean" || mergeDefStatus == "up_to_date"
	armed, _ := boolField(pr, "armed")
	ciTier := verifyloop.AnyString(checks["ciTier"])
	failedCount := intField(checks, "failedCount")
	pendingCount := intField(checks, "pendingCount")
	bRound := intField(babysit, "round")

	if !eligEligible &&
		!isFront &&
		!ciUrgent &&
		armed &&
		activeBabysit &&
		ciTier == "pending" &&
		failedCount == 0 &&
		!HasOwnPrFailure(ev, false) &&
		gitNotUnknownConflict &&
		bRound < 4 &&
		nonCleanSiblings == 0 &&
		recentActivity {
		return Stage0Decision{
			ShortCircuit: true,
			RuleID:       "rule3_healthy_moving",
			Bucket:       BucketHealthyMoving,
			FinalReason:  fmt.Sprintf("Actively moving: armed, babysitter %s (round %d), %d CI check(s) running cleanly", bState, bRound, pendingCount),
			Meta: map[string]any{
				"recommendedAction": "No intervention needed — let running checks/babysitter complete",
			},
		}
	}

	return Stage0Decision{}
}

// PriorityContext provides fleet signals for ComputeTriagePriority.
type PriorityContext struct {
	FrontPRKeys      map[string]bool
	CIDoctorWorkKeys map[string]bool
	LineInfo         *MergeLineInfo
	DefaultBranch    string
}

// ComputeTriagePriority ranks PRs so bounded --limit runs inspect highest-impact PRs first.
func ComputeTriagePriority(pr PullSummary, pctx PriorityContext) int {
	key := fmt.Sprintf("%s#%d", pr.Repo, pr.Number)
	score := 0
	if pctx.FrontPRKeys[key] {
		score += 100
	}
	if pr.Urgent || pr.CIUrgent {
		score += 95
	}
	if pctx.CIDoctorWorkKeys[key] {
		score += 50
	}
	if pr.CI == "passed" && !pr.Armed {
		score += 75
	}
	if pr.CI == "passed" && pr.Armed {
		score += 60
	}
	if pr.CI == "failed" {
		score += 55
	}
	if pctx.LineInfo != nil {
		switch pctx.LineInfo.Babysit {
		case "resting", "stalled", "stopped":
			score += 45
		}
	}
	if pr.Pushes >= 6 {
		score += 20
	}
	if pr.HoursOpen >= 48 {
		score += 15
	}
	if pr.BaseRef != "" {
		if pctx.DefaultBranch != "" {
			if pr.BaseRef != pctx.DefaultBranch {
				score -= 25
			}
		} else if pr.BaseRef != "main" && pr.BaseRef != "master" {
			score -= 25
		}
	}
	return score
}

func extractCheckNames(raw any, limit int) []string {
	slice, _ := raw.([]any)
	var out []string
	for _, el := range slice {
		m, _ := el.(map[string]any)
		if m == nil {
			continue
		}
		if name := verifyloop.AnyString(m["name"]); name != "" {
			out = append(out, name)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

func joinPRNums(nums []int) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = fmt.Sprintf("#%d", n)
	}
	return strings.Join(parts, ", ")
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
