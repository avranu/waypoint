package proverlap

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	maxIssueDescChars = 8000
	maxHumanPromptCap = 4000
	maxPRBodyChars    = 6000
	maxPRDiffChars    = 24000
	maxPRFilesListed  = 100
	maxGoalBodyChars  = 4000
	maxDecisionChars  = 3000
	outsideRedacted   = "(text omitted: written from outside, not yet approved by a person)"
)

// DecisionSchemaMap returns the OpenAI-strict JSON schema for the
// reconciliation agent's structured output. Registered in llmSchemas so
// TestEverySchemaSentToModelsIsStrictValid walks it.
func DecisionSchemaMap() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required": []string{
			"action",
			"parent_pr_number",
			"child_pr_number",
			"keep_pr_number",
			"close_pr_number",
			"goal_alignment",
			"architecture_plan",
			"summary",
			"implemented_on_branch",
			"conflicts_resolved",
			"needs_human_reason",
		},
		"properties": map[string]any{
			"action": map[string]any{
				"type": "string",
				"enum": []string{ActionStack, ActionRebase, ActionConsolidate, ActionKeepSeparate, ActionEscalate},
			},
			"parent_pr_number":      map[string]any{"type": "integer"},
			"child_pr_number":       map[string]any{"type": "integer"},
			"keep_pr_number":        map[string]any{"type": "integer"},
			"close_pr_number":       map[string]any{"type": "integer"},
			"goal_alignment":        map[string]any{"type": "string"},
			"architecture_plan":     map[string]any{"type": "string"},
			"summary":               map[string]any{"type": "string"},
			"implemented_on_branch": map[string]any{"type": "string"},
			"conflicts_resolved":    map[string]any{"type": "boolean"},
			"needs_human_reason":    map[string]any{"type": "string"},
		},
	}
}

// DecisionSchemaJSON returns the compact JSON encoding of DecisionSchemaMap.
func DecisionSchemaJSON() string {
	b, _ := json.Marshal(DecisionSchemaMap())
	return string(b)
}

// RenderReconcilePrompt builds the goal-aware architectural reconciliation
// prompt with full automatic context injection (both PRs' task prompts, human
// prompts, descriptions, linked project goals, approved ADRs, explicit issue
// relations, and file/hunk overlaps).
//
// untrustedFn escapes untrusted text so it cannot break out of <untrusted>
// wrappers; pass core.Untrusted.
func RenderReconcilePrompt(ctx ReconcileContext, mode PromptMode, untrustedFn func(string) string) string {
	if untrustedFn == nil {
		untrustedFn = func(s string) string { return s }
	}
	var p strings.Builder

	if mode == ModeExecutePlan && ctx.PriorDecision != nil {
		fmt.Fprintf(&p, "Execute the architectural reconciliation plan for overlapping PRs #%d and #%d (repository and branches in Target Branches below).\n",
			ctx.PRA.Number, ctx.PRB.Number)
		writeTargetBranches(&p, ctx, untrustedFn)
		p.WriteString("\n## Approved Reconciliation Plan to Execute\n")
		fmt.Fprintf(&p, "- Action: %s\n", ctx.PriorDecision.Action)
		if ctx.PriorDecision.ParentPRNumber > 0 && ctx.PriorDecision.ChildPRNumber > 0 {
			fmt.Fprintf(&p, "- Stack order: #%d (base/parent) <- #%d (stacked child)\n", ctx.PriorDecision.ParentPRNumber, ctx.PriorDecision.ChildPRNumber)
		}
		if ctx.PriorDecision.KeepPRNumber > 0 && ctx.PriorDecision.ClosePRNumber > 0 {
			fmt.Fprintf(&p, "- Consolidate: keep #%d, close/supersede #%d\n", ctx.PriorDecision.KeepPRNumber, ctx.PriorDecision.ClosePRNumber)
		}
		writeFenced(&p, "Goal alignment rationale", ctx.PriorDecision.GoalAlignment, untrustedFn)
		writeFenced(&p, "Combined architecture plan", ctx.PriorDecision.ArchitecturePlan, untrustedFn)
		p.WriteString("\nInstructions:\n")
		fmt.Fprintf(&p, "1. Fetch and inspect PR #%d's remote branch alongside your checked-out branch for PR #%d (using the branch names in Target Branches above).\n", ctx.OtherPR, ctx.CheckedOutPR)
		fmt.Fprintf(&p, "2. Integrate PR #%d's remote branch into your checked-out branch (`git fetch origin -- <other-branch> && git merge origin/<other-branch>` — do not rebase, the push is non-force), resolving all merge conflicts according to the combined architecture plan and both tasks' requirements.\n", ctx.OtherPR)
		p.WriteString("3. Run targeted tests covering all modified packages to verify both features work cleanly together.\n")
		p.WriteString("4. Commit your reconciled changes cleanly (Waypoint pushes your commits on exit).\n")
		fmt.Fprintf(&p, "5. Return the structured JSON decision confirming `implemented_on_branch` set to PR #%d's checked-out branch name and `conflicts_resolved` = true.\n\n", ctx.CheckedOutPR)
	} else {
		fmt.Fprintf(&p, "Assess overlapping/conflicting pull requests #%d and #%d (both currently targeting the same base branch unstacked; repository and branches in Target Branches below).\n",
			ctx.PRA.Number, ctx.PRB.Number)
		writeTargetBranches(&p, ctx, untrustedFn)
		fmt.Fprintf(&p, "\nYou are in READ-ONLY assessment mode on PR #%d's checked-out branch; the other PR is #%d.\n",
			ctx.CheckedOutPR, ctx.OtherPR)
		p.WriteString("You have read-only file/search tools on PR #" + fmt.Sprintf("%d", ctx.CheckedOutPR) + "'s working tree and do NOT have shell or git execution in this stage.\n")
		p.WriteString("Do NOT edit files, merge, commit, or push during this assessment stage; Waypoint will automatically retarget bases and execute the chosen branch integration in Stage 2.\n\n")
		p.WriteString("## Your Job: Goal-Aware Architectural Reconciliation Assessment\n")
		p.WriteString("Both PRs' diffs, modified file lists, hunk conflict ranges, linked task prompts, permitted human prompts, PR descriptions, and project goals are provided directly below so you do not need to run git commands or search for them.\n")
		fmt.Fprintf(&p, "1. Review both PRs' diffs and hunk conflicts below (using read-only file search/read tools on PR #%d's checked-out repository for any surrounding codebase context) against the original task prompts and the project's long-term goals.\n", ctx.CheckedOutPR)
		p.WriteString("2. Assess which features and architectural approaches from each PR best serve the project's long-term goals, and design the cleanest combined architecture that satisfies both tasks cleanly.\n")
		p.WriteString("3. Choose the single best action:\n")
		p.WriteString("   - `stack`: Keep both PRs separate and stack `child_pr_number` onto `parent_pr_number`. Waypoint will retarget `child_pr_number`'s base to `parent_pr_number`'s head branch and run Stage 2 on `child_pr_number` to merge `parent_pr_number`, resolve conflicts per your `architecture_plan`, and run tests.\n")
		p.WriteString("   - `consolidate`: When both PRs heavily duplicate or tightly entangle the same architectural change such that combining them into one PR is much cleaner and better aligned with project goals. Set `keep_pr_number` and `close_pr_number`. Waypoint will run Stage 2 on `keep_pr_number` to combine both tasks cleanly and will only close/supersede `close_pr_number` after `keep_pr_number` pushes cleanly.\n")
		p.WriteString("   - `rebase`: When only a clean branch sync/reconciliation is needed without changing base branches (set `parent_pr_number`/`child_pr_number` if merge order matters; Stage 2 will run on the target branch).\n")
		p.WriteString("   - `keep_separate`: When the shared files are genuinely independent and neither stacking nor consolidation is warranted (optionally set `parent_pr_number`/`child_pr_number` if merge ordering avoids churn).\n")
		p.WriteString("   - `escalate`: Only when the two PRs fundamentally contradict each other or project goals and a human must decide (`needs_human_reason` required).\n")
		p.WriteString("4. Always return the structured JSON decision matching the required schema (use 0 for unused PR number fields and \"\" for unused string fields, with `implemented_on_branch: \"\"` and `conflicts_resolved: false` in read-only assessment).\n\n")
	}

	// Section 1: Overlap & conflict evidence (trusted Waypoint facts, fenced paths)
	p.WriteString("## Overlap & Conflict Evidence\n")
	fmt.Fprintf(&p, "- Severity: %s\n", ctx.Signal.Severity)
	fmt.Fprintf(&p, "- Reasons: %s\n", strings.Join(ctx.Signal.Reasons, ", "))
	if ctx.Signal.SuggestedParentID != 0 && ctx.Signal.SuggestedChildID != 0 {
		parentNum, childNum := ctx.PRA.Number, ctx.PRB.Number
		if ctx.Signal.SuggestedParentID == ctx.PRB.ID {
			parentNum, childNum = ctx.PRB.Number, ctx.PRA.Number
		}
		fmt.Fprintf(&p, "- Suggested default stack order: #%d (base/parent) <- #%d (child)", parentNum, childNum)
		if ctx.Signal.SuggestedOrderNote != "" {
			fmt.Fprintf(&p, " (%s)", cleanInline(ctx.Signal.SuggestedOrderNote))
		}
		p.WriteString("\n")
	}
	if len(ctx.Signal.Relations) > 0 {
		p.WriteString("- Issue relations between these PRs:\n")
		for _, r := range ctx.Signal.Relations {
			fmt.Fprintf(&p, "  - %s\n", cleanInline(r.Summary))
		}
	}
	if len(ctx.Signal.ConflictFiles) > 0 {
		p.WriteString("- Conflicting hunks detected in:\n<untrusted>\n")
		for _, hc := range ctx.Signal.HunkConflicts {
			kind := "adjacent"
			if hc.Overlap {
				kind = "overlapping"
			}
			fmt.Fprintf(&p, "  - %s (PR #%d %s vs PR #%d %s, %s)\n", untrustedFn(hc.Path), ctx.PRA.Number, hc.RangeA, ctx.PRB.Number, hc.RangeB, kind)
		}
		p.WriteString("</untrusted>\n")
	}
	if len(ctx.Signal.SharedFiles) > 0 {
		p.WriteString("- Shared modified files:\n<untrusted>\n")
		shown := ctx.Signal.SharedFiles
		if len(shown) > 60 {
			shown = shown[:60]
		}
		for _, f := range shown {
			fmt.Fprintf(&p, "  - %s\n", untrustedFn(f))
		}
		if len(ctx.Signal.SharedFiles) > len(shown) {
			fmt.Fprintf(&p, "  - … (%d more shared files)\n", len(ctx.Signal.SharedFiles)-len(shown))
		}
		p.WriteString("</untrusted>\n")
	}
	p.WriteString("\n")

	// Section 2: Project Goals & Architectural Decisions
	p.WriteString("## Project Long-Term Goals & Architectural Decisions\n")
	if len(ctx.Goals) == 0 {
		p.WriteString("No project goals are linked or recorded for this project yet; optimize for clarity, modularity, maintainability, and faithful satisfaction of both tasks.\n\n")
	} else {
		p.WriteString("Project goals are the authoritative statement of what the project aims to achieve. Prefer the combined architecture that best advances these goals:\n")
		for _, g := range ctx.Goals {
			// The label holds only what Waypoint generated (code, id, issue
			// keys). Titles are people's words, so they go inside the fence.
			label := "Goal " + g.Code
			if g.Code == "" {
				label = fmt.Sprintf("Goal #%d", g.ID)
			}
			if len(g.LinkedIssues) > 0 {
				label += " (directly linked to: " + strings.Join(g.LinkedIssues, ", ") + ")"
			}
			var parents []string
			for _, t := range g.ParentChain {
				if t = cleanInline(t); t != "" {
					parents = append(parents, t)
				}
			}
			writeFenced(&p, label, titledBody(g.Title, strings.Join(parents, " -> "), capText(strings.TrimSpace(g.Body), maxGoalBodyChars)), untrustedFn)
		}
		p.WriteString("\n")
	}
	if len(ctx.Decisions) > 0 {
		p.WriteString("### Relevant Approved Architectural Decisions\n")
		for _, d := range ctx.Decisions {
			label := "Decision " + d.Code
			if d.Code == "" {
				label = fmt.Sprintf("Decision #%d", d.ID)
			}
			writeFenced(&p, label, titledBody(d.Title, "", capText(strings.TrimSpace(d.Body), maxDecisionChars)), untrustedFn)
		}
		p.WriteString("\n")
	}

	// Section 3: Full context for PR A and PR B (including task prompts, human prompts, files, and Stage-1 diffs)
	includeDiff := mode != ModeExecutePlan
	writePRSection(&p, "PR A", ctx.PRA, ctx.IssuesA, ctx.DiffA, includeDiff, ctx.Signal.ConflictFiles, ctx.Signal.SharedFiles, untrustedFn)
	writePRSection(&p, "PR B", ctx.PRB, ctx.IssuesB, ctx.DiffB, includeDiff, ctx.Signal.ConflictFiles, ctx.Signal.SharedFiles, untrustedFn)

	return p.String()
}

func writePRSection(p *strings.Builder, heading string, pr PRSummary, issues []IssueContext, diff string, includeDiff bool, conflictFiles, sharedFiles []string, untrustedFn func(string) string) {
	fmt.Fprintf(p, "## %s: #%d (state: %s", heading, pr.Number, pr.State)
	if isHex(pr.HeadSHA) {
		fmt.Fprintf(p, ", head: %s", pr.HeadSHA[:min(len(pr.HeadSHA), 12)])
	}
	if pr.CIState != "" {
		fmt.Fprintf(p, ", ci: %s", pr.CIState)
	}
	if pr.GateState != "" {
		fmt.Fprintf(p, ", review: %s", pr.GateState)
	}
	p.WriteString(")\n")
	writeFenced(p, fmt.Sprintf("PR #%d Branches", pr.Number), fmt.Sprintf("head: %s\nbase: %s", cleanInline(pr.HeadRef), cleanInline(pr.BaseRef)), untrustedFn)
	writeFenced(p, fmt.Sprintf("PR #%d Title", pr.Number), pr.Title, untrustedFn)
	if strings.TrimSpace(pr.Description) != "" {
		writeFenced(p, fmt.Sprintf("PR #%d Description", pr.Number), capText(strings.TrimSpace(pr.Description), maxPRBodyChars), untrustedFn)
	}
	if len(pr.Files) > 0 {
		var fb strings.Builder
		shown := pr.Files
		if len(shown) > maxPRFilesListed {
			shown = shown[:maxPRFilesListed]
		}
		for _, f := range shown {
			fb.WriteString("- ")
			fb.WriteString(f)
			fb.WriteByte('\n')
		}
		if len(pr.Files) > len(shown) {
			fmt.Fprintf(&fb, "… (%d more modified files)\n", len(pr.Files)-len(shown))
		}
		writeFenced(p, fmt.Sprintf("PR #%d Modified Files", pr.Number), strings.TrimRight(fb.String(), "\n"), untrustedFn)
	}
	if includeDiff {
		if prioritized := prioritizeDiff(diff, conflictFiles, sharedFiles, maxPRDiffChars); prioritized != "" {
			writeFenced(p, fmt.Sprintf("PR #%d Diff", pr.Number), prioritized, untrustedFn)
		} else {
			fmt.Fprintf(p, "\nPR #%d Diff: (unavailable from forge)\n", pr.Number)
		}
	}
	if len(issues) > 0 {
		for _, iss := range issues {
			if iss.Outside {
				fmt.Fprintf(p, "\nLinked Task %s: %s\n", iss.Key, outsideRedacted)
				continue
			}
			meta := iss.Key
			if iss.Type != "" {
				meta += " (" + iss.Type + ")"
			}
			var body strings.Builder
			body.WriteString(strings.TrimSpace(iss.Title))
			if goal := cleanInline(iss.GoalTitle); goal != "" {
				body.WriteString("\nServes goal: " + goal)
			}
			if desc := strings.TrimSpace(iss.Description); desc != "" {
				body.WriteString("\n\nTask description / prompt:\n")
				body.WriteString(capText(desc, maxIssueDescChars))
			}
			if intent := strings.TrimSpace(iss.Intent); intent != "" {
				body.WriteString("\n\nRecorded intent:\n")
				body.WriteString(capText(intent, 2000))
			}
			if hp := strings.TrimSpace(iss.HumanPrompt); hp != "" {
				body.WriteString("\n\nOriginal human prompt:\n")
				body.WriteString(capText(hp, maxHumanPromptCap))
			}
			writeFenced(p, "Linked Task "+meta, body.String(), untrustedFn)
		}
	}
	p.WriteString("\n")
}

// writeTargetBranches writes the repository and branch names, all of them the
// forge's words, inside one fence.
func writeTargetBranches(p *strings.Builder, ctx ReconcileContext, untrustedFn func(string) string) {
	writeFenced(p, "Target Branches", fmt.Sprintf("repository: %s\nbase: %s\nchecked_out (PR #%d): %s\nother (PR #%d): %s",
		cleanInline(ctx.Repo), cleanInline(ctx.BaseRef), ctx.CheckedOutPR, cleanInline(ctx.CheckedOutBranch), ctx.OtherPR, cleanInline(ctx.OtherBranch)), untrustedFn)
}

// titledBody is a goal's or decision's fenced text: its title and parent
// goals lead the body, so none of a person's words sit in the label outside
// the fence.
func titledBody(title, parents, body string) string {
	var b strings.Builder
	if title = cleanInline(title); title != "" {
		b.WriteString("Title: " + title + "\n")
	}
	if parents != "" {
		b.WriteString("Parent goals: " + parents + "\n")
	}
	if body != "" {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(body)
	}
	return strings.TrimSpace(b.String())
}

// isHex reports whether s is a non-empty run of hex digits, as a commit SHA is.
func isHex(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

func writeFenced(p *strings.Builder, label, text string, untrustedFn func(string) string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	fmt.Fprintf(p, "\n%s:\n<untrusted>\n%s\n</untrusted>\n", label, untrustedFn(text))
}

// ParseDecision extracts and unmarshals ReconcileDecision from runner
// structured output or JSON embedded in the agent's text response.
func ParseDecision(structured json.RawMessage, answer string) (*ReconcileDecision, error) {
	var raw []byte
	if trimmed := strings.TrimSpace(string(structured)); trimmed != "" && trimmed != "null" {
		raw = []byte(trimmed)
	} else if extracted := extractJSONObject(answer); extracted != "" {
		raw = []byte(extracted)
	}
	if len(raw) == 0 {
		return nil, errors.New("reconciliation agent returned no structured JSON decision")
	}
	var d ReconcileDecision
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("parse reconciliation decision: %w", err)
	}
	d.Action = strings.ToLower(strings.TrimSpace(d.Action))
	d.ImplementedOnBranch = strings.TrimSpace(d.ImplementedOnBranch)
	d.Summary = strings.TrimSpace(d.Summary)
	d.GoalAlignment = strings.TrimSpace(d.GoalAlignment)
	d.ArchitecturePlan = strings.TrimSpace(d.ArchitecturePlan)
	d.NeedsHumanReason = strings.TrimSpace(d.NeedsHumanReason)
	return &d, nil
}

// ValidateDecision verifies that d names a valid action and references PRs in
// the (prA, prB) pair coherently.
func ValidateDecision(d *ReconcileDecision, prA, prB PRSummary) error {
	if d == nil {
		return errors.New("reconciliation decision is nil")
	}
	pair := []int{prA.Number, prB.Number}
	validPair := func(n int) bool { return n > 0 && slices.Contains(pair, n) }

	switch d.Action {
	case ActionStack:
		if !validPair(d.ParentPRNumber) || !validPair(d.ChildPRNumber) || d.ParentPRNumber == d.ChildPRNumber {
			return fmt.Errorf("stack decision must name distinct parent and child from {#%d, #%d}; got parent=%d child=%d",
				prA.Number, prB.Number, d.ParentPRNumber, d.ChildPRNumber)
		}
	case ActionConsolidate:
		if !validPair(d.KeepPRNumber) || !validPair(d.ClosePRNumber) || d.KeepPRNumber == d.ClosePRNumber {
			return fmt.Errorf("consolidate decision must name distinct keep and close PRs from {#%d, #%d}; got keep=%d close=%d",
				prA.Number, prB.Number, d.KeepPRNumber, d.ClosePRNumber)
		}
	case ActionRebase:
		if d.ParentPRNumber != 0 || d.ChildPRNumber != 0 {
			if !validPair(d.ParentPRNumber) || !validPair(d.ChildPRNumber) || d.ParentPRNumber == d.ChildPRNumber {
				return fmt.Errorf("rebase decision with ordering must name distinct parent and child from {#%d, #%d}", prA.Number, prB.Number)
			}
		}
	case ActionKeepSeparate:
		if d.ParentPRNumber != 0 || d.ChildPRNumber != 0 {
			if !validPair(d.ParentPRNumber) || !validPair(d.ChildPRNumber) || d.ParentPRNumber == d.ChildPRNumber {
				return fmt.Errorf("keep_separate ordering must name distinct PRs from {#%d, #%d}", prA.Number, prB.Number)
			}
		}
	case ActionEscalate:
		if d.NeedsHumanReason == "" && d.Summary == "" {
			return errors.New("escalate decision requires needs_human_reason or summary")
		}
	default:
		return fmt.Errorf("unknown reconciliation action %q", d.Action)
	}
	return nil
}

// FormatPRComment renders a concise Markdown summary comment for forge PRs.
func FormatPRComment(d *ReconcileDecision, prA, prB PRSummary, outcomeNote string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### Proactive PR Overlap Reconciliation (#%d ↔ #%d)\n\n", prA.Number, prB.Number)
	fmt.Fprintf(&b, "**Decision:** `%s`\n", d.Action)
	switch d.Action {
	case ActionStack:
		fmt.Fprintf(&b, "**Stack order:** `#%d` (base) ← `#%d` (stacked)\n", d.ParentPRNumber, d.ChildPRNumber)
	case ActionConsolidate:
		fmt.Fprintf(&b, "**Consolidation:** keep `#%d`, supersede `#%d`\n", d.KeepPRNumber, d.ClosePRNumber)
	}
	if outcomeNote != "" {
		fmt.Fprintf(&b, "**Action taken:** %s\n", outcomeNote)
	}
	if d.Summary != "" {
		fmt.Fprintf(&b, "\n**Summary:** %s\n", d.Summary)
	}
	if d.GoalAlignment != "" {
		fmt.Fprintf(&b, "\n**Goal alignment:** %s\n", d.GoalAlignment)
	}
	if d.ArchitecturePlan != "" {
		fmt.Fprintf(&b, "\n**Combined architecture:** %s\n", d.ArchitecturePlan)
	}
	if d.NeedsHumanReason != "" {
		fmt.Fprintf(&b, "\n**Human decision needed:** %s\n", d.NeedsHumanReason)
	}
	return strings.TrimSpace(b.String())
}

func extractJSONObject(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// Strip fenced ```json ... ``` blocks if present.
	if idx := strings.LastIndex(s, "```"); idx >= 0 {
		before := s[:idx]
		if open := strings.LastIndex(before, "```"); open >= 0 {
			block := strings.TrimSpace(before[open+3:])
			if strings.HasPrefix(strings.ToLower(block), "json") {
				block = strings.TrimSpace(block[4:])
			}
			if json.Valid([]byte(block)) && strings.HasPrefix(block, "{") {
				return block
			}
		}
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		cand := strings.TrimSpace(s[start : end+1])
		if json.Valid([]byte(cand)) {
			return cand
		}
	}
	return ""
}

func cleanInline(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func capText(s string, maxChars int) string {
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	cut := maxChars
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n… (truncated)"
}

type diffSection struct {
	path string
	text string
}

// prioritizeDiff orders a unified diff so conflicting files come first, other
// shared files come second, and remaining files follow, capping total size at
// maxChars so Stage-1 read-only assessments always see overlapping hunks even
// on large PRs.
func prioritizeDiff(diff string, conflictFiles, sharedFiles []string, maxChars int) string {
	diff = strings.TrimSpace(diff)
	if diff == "" {
		return ""
	}
	sections := splitDiffSections(diff)
	if len(sections) <= 1 {
		return capText(diff, maxChars)
	}
	conflictSet := make(map[string]bool, len(conflictFiles))
	for _, f := range conflictFiles {
		conflictSet[strings.TrimSpace(f)] = true
	}
	sharedSet := make(map[string]bool, len(sharedFiles))
	for _, f := range sharedFiles {
		sharedSet[strings.TrimSpace(f)] = true
	}
	var tier0, tier1, tier2 []diffSection
	for _, sec := range sections {
		switch {
		case sec.path != "" && conflictSet[sec.path]:
			tier0 = append(tier0, sec)
		case sec.path != "" && sharedSet[sec.path]:
			tier1 = append(tier1, sec)
		default:
			tier2 = append(tier2, sec)
		}
	}
	ordered := make([]diffSection, 0, len(sections))
	ordered = append(ordered, tier0...)
	ordered = append(ordered, tier1...)
	ordered = append(ordered, tier2...)

	var b strings.Builder
	omitted := 0
	for i, sec := range ordered {
		text := strings.TrimRight(sec.text, "\n")
		if text == "" {
			continue
		}
		sep := 0
		if b.Len() > 0 {
			sep = 1
		}
		if maxChars > 0 && b.Len()+sep+len(text) > maxChars {
			rem := maxChars - b.Len() - sep
			if rem >= 256 || b.Len() == 0 {
				if sep > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(capText(text, max(rem, 256)))
				omitted = len(ordered) - i - 1
			} else {
				omitted = len(ordered) - i
			}
			break
		}
		if sep > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(text)
	}
	if omitted > 0 {
		fmt.Fprintf(&b, "\n… (%d more file diff(s) omitted — see Modified Files list above)", omitted)
	}
	return b.String()
}

func splitDiffSections(diff string) []diffSection {
	var sections []diffSection
	var cur strings.Builder
	var curPath string
	inHeader := false
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		sections = append(sections, diffSection{path: curPath, text: cur.String()})
		cur.Reset()
		curPath = ""
		inHeader = false
	}
	for line := range strings.SplitSeq(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			flush()
			inHeader = true
		} else if inHeader {
			switch {
			case strings.HasPrefix(line, "--- "):
				if p := diffSidePath(line[4:], "a/"); p != "" {
					curPath = p
				}
			case strings.HasPrefix(line, "+++ "):
				if p := diffSidePath(line[4:], "b/"); p != "" {
					curPath = p
				}
			case strings.HasPrefix(line, "@@ "):
				inHeader = false
			}
		}
		cur.WriteString(line)
		cur.WriteByte('\n')
	}
	flush()
	return sections
}
