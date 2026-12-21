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
	maxIssueDescChars       = 8000
	maxHumanPromptCap       = 4000
	maxPRBodyChars          = 6000
	maxPRDiffChars          = 24000
	maxPRFilesListed        = 100
	maxGoalBodyChars        = 4000
	maxDecisionChars        = 3000
	maxReconcilePromptChars = 185 << 10 // safely under checkRunnerInput's 200 KB AgentJob.Prompt cap
	outsideRedacted         = "(text omitted: written from outside, not yet approved by a person)"
	truncatedSuffix         = "\n… (truncated)"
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
				"enum": []string{ActionStack, ActionConsolidate, ActionKeepSeparate, ActionEscalate},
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
		switch ctx.PriorDecision.Action {
		case ActionConsolidate:
			fmt.Fprintf(&p, "2. Integrate PR #%d's changes into your checked-out branch for PR #%d (`git fetch origin -- <other-branch> && git merge origin/<other-branch>` — do not rebase, the push is non-force), combining both tasks cleanly per the architecture plan so PR #%d can be superseded.\n", ctx.OtherPR, ctx.CheckedOutPR, ctx.OtherPR)
		default:
			fmt.Fprintf(&p, "2. Merge parent PR #%d's remote branch into your stacked child PR #%d's checked-out branch (`git fetch origin -- <other-branch> && git merge origin/<other-branch>` — do not rebase, the push is non-force), resolving all merge conflicts according to the combined architecture plan and both tasks' requirements.\n", ctx.OtherPR, ctx.CheckedOutPR)
		}
		p.WriteString("3. Run targeted tests covering all modified packages to verify both features work cleanly together.\n")
		p.WriteString("4. Commit your reconciled changes cleanly (Waypoint pushes your commits on exit).\n")
		fmt.Fprintf(&p, "5. Return the structured JSON decision matching the approved `%s` plan above (with the same PR numbers), setting `implemented_on_branch` to PR #%d's checked-out branch name and `conflicts_resolved` = true.\n\n", ctx.PriorDecision.Action, ctx.CheckedOutPR)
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
	conflictFiles := conflictPaths(ctx.Signal)
	if len(conflictFiles) > 0 {
		p.WriteString("- Conflicting hunks detected in:\n<untrusted>\n")
		ranged := map[string]bool{}
		for _, hc := range ctx.Signal.HunkConflicts {
			kind := "adjacent"
			if hc.Overlap {
				kind = "overlapping"
			}
			ranged[strings.TrimSpace(hc.Path)] = true
			fmt.Fprintf(&p, "  - %s (PR #%d %s vs PR #%d %s, %s)\n", untrustedFn(hc.Path), ctx.PRA.Number, hc.RangeA, ctx.PRB.Number, hc.RangeB, kind)
		}
		// A file recorded as conflicting when the overlap was detected, whose
		// ranges could not be worked out again now (a diff didn't come), is
		// still named as a conflict.
		for _, f := range conflictFiles {
			if !ranged[f] {
				fmt.Fprintf(&p, "  - %s (line ranges unavailable)\n", untrustedFn(f))
			}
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
	diffBudget := maxPRDiffChars
	if includeDiff {
		// Ensure both PR diffs fit safely within maxReconcilePromptChars even
		// when many issues, goals, and decisions are attached.
		const reservePerPR = 4096
		availForDiffs := maxReconcilePromptChars - p.Len() - 2*reservePerPR
		if availForDiffs < 2*diffBudget {
			diffBudget = max(availForDiffs/2, 2048)
		}
	}
	writePRSection(&p, "PR A", ctx.PRA, ctx.IssuesA, ctx.DiffA, ctx.DiffB, includeDiff, diffBudget, conflictFiles, ctx.Signal.SharedFiles, untrustedFn)
	if includeDiff {
		availForB := maxReconcilePromptChars - p.Len() - 4096
		if availForB < diffBudget {
			diffBudget = max(availForB, 1024)
		}
	}
	writePRSection(&p, "PR B", ctx.PRB, ctx.IssuesB, ctx.DiffB, ctx.DiffA, includeDiff, diffBudget, conflictFiles, ctx.Signal.SharedFiles, untrustedFn)

	return capPrompt(p.String(), maxReconcilePromptChars)
}

// conflictPaths is every file the signal names as conflicting: those recorded
// when the overlap was detected and those of the hunk conflicts worked out
// since, each once, in order.
func conflictPaths(sig OverlapSignal) []string {
	var out []string
	seen := map[string]bool{}
	add := func(f string) {
		if f = strings.TrimSpace(f); f != "" && !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	for _, f := range sig.ConflictFiles {
		add(f)
	}
	for _, hc := range sig.HunkConflicts {
		add(hc.Path)
	}
	return out
}

// writePRSection writes one pull request's context. otherDiff is the other pull
// request's diff: when this one's is too long to show whole, it says which
// hunks to keep.
func writePRSection(p *strings.Builder, heading string, pr PRSummary, issues []IssueContext, diff, otherDiff string, includeDiff bool, diffBudget int, conflictFiles, sharedFiles []string, untrustedFn func(string) string) {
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
		if prioritized := prioritizeDiff(diff, otherDiff, conflictFiles, sharedFiles, diffBudget); prioritized != "" {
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

// capText trims s so that the returned string (including the truncation suffix)
// is at most maxChars bytes on a valid UTF-8 rune boundary.
func capText(s string, maxChars int) string {
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	if maxChars <= len(truncatedSuffix) {
		cut := maxChars
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut]
	}
	cut := maxChars - len(truncatedSuffix)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + truncatedSuffix
}

// capPrompt guarantees the rendered prompt stays strictly within maxChars bytes
// while closing any unclosed <untrusted> fence if truncation falls inside one.
func capPrompt(s string, maxChars int) string {
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	const closeFence = "\n</untrusted>"
	trimmed := capText(s, maxChars-len(closeFence))
	if strings.Count(trimmed, "<untrusted>") > strings.Count(trimmed, "</untrusted>") {
		return trimmed + closeFence
	}
	return trimmed
}

type diffSection struct {
	path string
	text string
}

// minDiffPiece is the least room worth giving one file or hunk of a diff that
// is being cut to fit: under it, the piece is left out and counted instead.
const (
	minDiffPiece     = 200
	maxOmittedFooter = 76 // "\n… (99999 more file diff(s) omitted — see Modified Files list above)"
	maxHunkOmitNote  = 40 // "\n… (9999 hunk(s) of this file omitted)"
)

// prioritizeDiff orders a unified diff so conflicting files come first, other
// shared files come second, and remaining files follow, strictly capping total
// length at maxChars bytes (when maxChars > 0) so Stage-1 read-only assessments
// always see the conflicting hunks even on large PRs without overflowing the
// runner prompt limit.
func prioritizeDiff(diff, otherDiff string, conflictFiles, sharedFiles []string, maxChars int) string {
	diff = strings.TrimSpace(diff)
	if diff == "" {
		return ""
	}
	sections := splitDiffSections(diff)
	conflictSet := make(map[string]bool, len(conflictFiles))
	for _, f := range conflictFiles {
		conflictSet[strings.TrimSpace(f)] = true
	}
	sharedSet := make(map[string]bool, len(sharedFiles))
	for _, f := range sharedFiles {
		sharedSet[strings.TrimSpace(f)] = true
	}
	var tier0, rest, tier2 []diffSection
	for _, sec := range sections {
		sec.text = strings.TrimRight(sec.text, "\n")
		switch {
		case sec.text == "":
		case sec.path != "" && conflictSet[sec.path]:
			tier0 = append(tier0, sec)
		case sec.path != "" && sharedSet[sec.path]:
			rest = append(rest, sec)
		default:
			tier2 = append(tier2, sec)
		}
	}
	rest = append(rest, tier2...)

	var b strings.Builder
	omitted := 0
	write := func(text string) {
		if text == "" {
			return
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(text)
	}
	total := len(tier0) + len(rest) - 1 // the newlines between sections
	for _, sec := range tier0 {
		total += len(sec.text)
	}
	for _, sec := range rest {
		total += len(sec.text)
	}
	bodyBudget := maxChars
	if maxChars > 0 && total > maxChars && maxChars > maxOmittedFooter {
		bodyBudget = maxChars - maxOmittedFooter
	}
	if maxChars > 0 && total > maxChars && len(tier0) > 0 {
		// More conflicting files than there is room to show meaningfully: keep
		// as many as fit at least minDiffPiece each (within bodyBudget) and
		// count the rest.
		if most := max(bodyBudget/minDiffPiece, 1); len(tier0) > most {
			omitted += len(tier0) - most
			tier0 = tier0[:most]
		}
		other := parseDiffHunks(otherDiff)
		lens := make([]int, len(tier0))
		for i, sec := range tier0 {
			lens[i] = len(sec.text) + 1
		}
		for i, room := range fairShares(lens, bodyBudget) {
			sep := 0
			if b.Len() > 0 {
				sep = 1
			}
			avail := min(room, bodyBudget-b.Len()) - sep
			if avail <= 0 {
				omitted += len(tier0) - i
				break
			}
			write(focusSection(tier0[i], other[tier0[i].path], avail))
		}
	} else {
		for _, sec := range tier0 {
			write(sec.text)
		}
	}
	for i, sec := range rest {
		sep := 0
		if b.Len() > 0 {
			sep = 1
		}
		if maxChars > 0 && b.Len()+sep+len(sec.text) > bodyBudget {
			rem := bodyBudget - b.Len() - sep
			if rem >= minDiffPiece || (b.Len() == 0 && rem > 0) {
				write(capText(sec.text, rem))
				omitted += len(rest) - i - 1
			} else {
				omitted += len(rest) - i
			}
			break
		}
		write(sec.text)
	}
	if omitted > 0 {
		fmt.Fprintf(&b, "\n… (%d more file diff(s) omitted — see Modified Files list above)", omitted)
	}
	out := b.String()
	if maxChars > 0 && len(out) > maxChars {
		return capText(out, maxChars)
	}
	return out
}

// fairShares divides room between pieces of the given lengths: a piece that
// fits its even share gets its length, and what it leaves over is shared by
// the longer ones.
func fairShares(lens []int, room int) []int {
	order := make([]int, len(lens))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return lens[a] - lens[b] })
	out := make([]int, len(lens))
	for n, i := range order {
		share := max(room, 0) / (len(order) - n)
		out[i] = min(lens[i], share)
		room -= out[i]
	}
	return out
}

// diffHunk is one hunk of a file's diff: its "@@" line and body.
type diffHunk struct {
	text string
	// hot says the hunk changes lines that conflict with the other pull
	// request's changes; focus is where in text the first such line starts.
	hot   bool
	focus int
}

// splitSectionHunks splits one file's diff into what precedes its first hunk
// and its hunks. A body line always starts with ' ', '+', '-' or '\', so a line
// starting "@@ " is a hunk's header.
func splitSectionHunks(text string) (header string, hunks []diffHunk) {
	start := -1
	for off := 0; off < len(text); {
		end := strings.IndexByte(text[off:], '\n')
		if end < 0 {
			end = len(text)
		} else {
			end += off
		}
		if strings.HasPrefix(text[off:end], "@@ ") {
			if start < 0 {
				header = strings.TrimRight(text[:off], "\n")
			} else {
				hunks = append(hunks, diffHunk{text: strings.TrimRight(text[start:off], "\n")})
			}
			start = off
		}
		off = end + 1
	}
	if start < 0 {
		return text, nil
	}
	return header, append(hunks, diffHunk{text: strings.TrimRight(text[start:], "\n")})
}

// markConflicting sets hot and focus on a hunk from the base-file line spans
// the other pull request changes in the same file, by the test
// DetectHunkConflicts uses.
func (h *diffHunk) markConflicting(other []lineSpan) {
	head, _, _ := strings.Cut(h.text, "\n")
	sp, ok := parseHunkOldSpan(head)
	if !ok || len(other) == 0 {
		return
	}
	next := sp.start
	if oldCount, _ := hunkBodyCounts(head); oldCount == 0 {
		next++
	}
	for off := len(head) + 1; off < len(h.text); {
		end := strings.IndexByte(h.text[off:], '\n')
		if end < 0 {
			end = len(h.text)
		} else {
			end += off
		}
		line := h.text[off:end]
		at := -1
		switch {
		case line == "" || line[0] == ' ':
			next++
		case line[0] == '-':
			at = next
			next++
		case line[0] == '+':
			at = max(next-1, 0)
		}
		if at >= 0 && slices.ContainsFunc(other, func(o lineSpan) bool { return spansConflict(lineSpan{at, at}, o) }) {
			h.hot, h.focus = true, off
			return
		}
		off = end + 1
	}
}

// capHunk cuts a hunk to at most room bytes. A conflicting hunk too long for
// room keeps its "@@" line and is shown from a few lines before its first
// conflicting line, rather than from its top, whenever room accommodates the
// header, omission notice, and hunk content.
func capHunk(h diffHunk, room int) string {
	const lead = 3 // lines kept ahead of the first conflicting one
	if room <= 0 {
		return ""
	}
	if len(h.text) <= room {
		return h.text
	}
	head, _, _ := strings.Cut(h.text, "\n")
	from := h.focus
	for n := 0; n < lead && from > len(head)+1; n++ {
		from = strings.LastIndexByte(h.text[:from-1], '\n') + 1
	}
	if !h.hot || from <= len(head)+1 {
		return capText(h.text, room)
	}
	const skipped = "… (earlier lines of this hunk omitted)"
	prefix := head + "\n" + skipped + "\n"
	avail := room - len(prefix)
	if avail < 40 {
		return capText(h.text, room)
	}
	return prefix + capText(h.text[from:], avail)
}

// focusSection cuts one conflicting file's diff to strictly at most room bytes.
// The hunks that conflict with the other pull request's changes (otherSpans)
// share the remaining budget after reserving space for the file header and
// omitted-hunk notices; non-conflicting hunks are added back in order while
// they fit. When room cannot fit the header plus hot hunks, or no hunk can be
// matched as conflicting, the file is cut cleanly from its top to room bytes.
func focusSection(sec diffSection, otherSpans []lineSpan, room int) string {
	if room <= 0 {
		return ""
	}
	if len(sec.text) <= room {
		return sec.text
	}
	header, hunks := splitSectionHunks(sec.text)
	var hot []int
	for i := range hunks {
		hunks[i].markConflicting(otherSpans)
		if hunks[i].hot {
			hot = append(hot, i)
		}
	}
	if len(hot) == 0 {
		return capText(sec.text, room)
	}
	rem := room - len(header)
	if rem < 64 {
		return capText(sec.text, room)
	}
	if most := max(rem/(minDiffPiece+maxHunkOmitNote), 1); len(hot) > most {
		hot = hot[:most]
	}
	// Count the worst-case number of omitted-hunk gap notices around hot hunks.
	gapCount := 0
	prev := -1
	for _, idx := range hot {
		if idx > prev+1 {
			gapCount++
		}
		prev = idx
	}
	if prev < len(hunks)-1 {
		gapCount++
	}
	hunkRoom := rem - gapCount*maxHunkOmitNote
	if hunkRoom < 48 {
		return capText(sec.text, room)
	}
	lens := make([]int, len(hot))
	for n, i := range hot {
		lens[n] = len(hunks[i].text) + 1
	}
	shown := make([]string, len(hunks))
	keep := make([]bool, len(hunks))
	for n, share := range fairShares(lens, hunkRoom) {
		i := hot[n]
		avail := min(share, hunkRoom) - 1
		if avail <= 0 {
			continue
		}
		shown[i], keep[i] = capHunk(hunks[i], avail), true
		hunkRoom -= len(shown[i]) + 1
	}
	for i, h := range hunks {
		// Adding a non-hot hunk inside a gap can split one gap into two, so
		// reserve one extra gap notice to stay strictly within room.
		if !keep[i] && len(h.text)+1+maxHunkOmitNote <= hunkRoom {
			shown[i], keep[i] = h.text, true
			hunkRoom -= len(h.text) + 1 + maxHunkOmitNote
		}
	}
	var b strings.Builder
	b.WriteString(header)
	skipped := 0
	flush := func() {
		if skipped > 0 {
			fmt.Fprintf(&b, "\n… (%d hunk(s) of this file omitted)", skipped)
			skipped = 0
		}
	}
	for i := range hunks {
		if !keep[i] {
			skipped++
			continue
		}
		flush()
		b.WriteByte('\n')
		b.WriteString(shown[i])
	}
	flush()
	if b.Len() > room {
		return capText(b.String(), room)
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
