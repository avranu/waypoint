package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
)

// TestNextAdaptsOutputToToolLimit proves that wp next trims lower-priority
// orientation sections (starting with task prep) before a calling harness's
// shell tool truncates the output from the middle, while preserving the full
// task description, checkout, and closing instructions — and without marking
// omitted task prep as shown.
func TestNextAdaptsOutputToToolLimit(t *testing.T) {
	s := newSessionEnv(t)
	s.asAgent()
	ctx := context.Background()
	t.Setenv("WP_NO_BRIEF", "")
	t.Setenv("WP_NO_GIT", "")
	t.Setenv("WP_TASK", "")
	t.Setenv(noWorktreeEnv, "1")

	s.svc.LLM = prepModel{}
	if err := s.svc.EnsureDefaultAI(ctx, "http://opencode:4096", "", "opencode/big-pickle"); err != nil {
		t.Fatal(err)
	}

	commitFiles(t, s.repo, map[string]string{
		"merge.go":      "package core\n\n// MergeReady decides whether a PR can merge.\nfunc MergeReady(id int) bool {\n\treturn id > 0\n}\n\n// MergeGateCheck verifies required checks before fast-forwarding.\nfunc MergeGateCheck(id int, requiredChecks []string) error {\n\treturn nil\n}\n",
		"merge_test.go": "package core\n\nimport \"testing\"\n\nfunc TestMergeReady(t *testing.T) {}\n",
	})

	// Build a task whose full wp next output (description + comments + checkout +
	// governing ADR + task prep + code brief + closing) exceeds Antigravity's
	// 8,800-byte budget so adaptive truncation must shed lower-priority sections,
	// while staying well below Claude Code's 28,000-byte budget.
	const (
		descStart = "CRITICAL_DESC_START: MergeReady must gate on required checks."
		descEnd   = "CRITICAL_DESC_END: Preserve behavioral tests for draft PRs."
	)
	desc := descStart + "\n\n" + strings.Repeat("Requirement detail for `merge.go` and `MergeReady` checking draft status and required CI checks. ", 36) + "\n\n" + descEnd

	issue, err := s.svc.CreateIssue(ctx, s.me, core.IssueInput{
		Project:     s.project.Key,
		Title:       "Make MergeReady wait for checks",
		Description: desc,
		Agent:       "google/antigravity",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.CreateDesign(ctx, s.me, core.DesignInput{
		Title:   ptr("Merges wait for checks"),
		Kind:    ptr("decision"),
		Body:    ptr("Every pull request merge waits for required checks before landing."),
		Project: &s.project.Key,
		Code:    ptr("ADR9"),
		Links:   []string{issue.Key},
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		body := fmt.Sprintf("COMMENT_%d_MARKER: %s", i, strings.Repeat("Clarification on merge gate behavior and edge cases. ", 33))
		if _, err := s.svc.AddComment(ctx, s.me, issue.Key, body); err != nil {
			t.Fatal(err)
		}
	}

	// Prepare task prep notes on the server so wp next would normally include them.
	if out := s.wp("prep", issue.Key); !strings.Contains(out, "sent ") {
		t.Fatalf("wp prep failed: %s", out)
	}
	s.svc.Wait()

	// 1. Human shell (no harness env vars): full untruncated output exceeds
	// Antigravity's limit and includes task prep, governing ADR, code brief, and closing.
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("CLAUDECODE", "")
	t.Setenv("CODEX_SANDBOX", "")
	humanOut := s.wp("next", issue.Key)
	agLimit := harness.ShellOutputLimit(func(k string) string {
		if k == "ANTIGRAVITY_AGENT" {
			return "1"
		}
		return ""
	})
	if len(humanOut) <= agLimit.MaxBytes {
		t.Fatalf("test fixture too small: human output is %d bytes, want > %d bytes so Antigravity budgeting triggers:\n%s", len(humanOut), agLimit.MaxBytes, humanOut)
	}
	for _, want := range []string{descStart, descEnd, "ADR9 decision", "A weaker model", "Is a WIP: title a draft?", "Code, best first:", taskClosing} {
		if !strings.Contains(humanOut, want) {
			t.Errorf("human output lacks %q:\n%s", want, humanOut)
		}
	}

	// Reset prep shown_at by creating a fresh identical task with fresh prep so we
	// can verify Antigravity omits task prep WITHOUT stamping shown_at on it.
	issue2, err := s.svc.CreateIssue(ctx, s.me, core.IssueInput{
		Project:     s.project.Key,
		Title:       "Make MergeReady wait for checks (antigravity)",
		Description: desc,
		Agent:       "google/antigravity",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.CreateDesign(ctx, s.me, core.DesignInput{
		Title:   ptr("Merges wait for checks 2"),
		Kind:    ptr("decision"),
		Body:    ptr("Every pull request merge waits for required checks before landing."),
		Project: &s.project.Key,
		Code:    ptr("ADR10"),
		Links:   []string{issue2.Key},
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		body := fmt.Sprintf("COMMENT_%d_MARKER: %s", i, strings.Repeat("Clarification on merge gate behavior and edge cases. ", 33))
		if _, err := s.svc.AddComment(ctx, s.me, issue2.Key, body); err != nil {
			t.Fatal(err)
		}
	}
	if out := s.wp("prep", issue2.Key); !strings.Contains(out, "sent ") {
		t.Fatalf("wp prep issue2 failed: %s", out)
	}
	s.svc.Wait()

	// 2. Antigravity shell: strictly within 8,800 bytes, preserving the full task
	// description, checkout, and closing instructions while shedding task prep first.
	t.Setenv("ANTIGRAVITY_AGENT", "1")
	agOut := s.wp("next", issue2.Key)
	if len(agOut) > agLimit.MaxBytes {
		t.Errorf("antigravity wp next is %d bytes, exceeds limit %d:\n%s", len(agOut), agLimit.MaxBytes, agOut)
	}
	for _, want := range []string{descStart, descEnd, "COMMENT_3_MARKER", "Checkout", taskClosing} {
		if !strings.Contains(agOut, want) {
			t.Errorf("antigravity output dropped essential section %q:\n%s", want, agOut)
		}
	}
	if strings.Contains(agOut, "Is a WIP: title a draft?") {
		t.Errorf("antigravity output kept low-priority task prep despite tight budget:\n%s", agOut)
	}
	if !strings.Contains(agOut, "Omitted to fit tool output:") {
		t.Errorf("antigravity output lacks omission notice:\n%s", agOut)
	}
	// Verify task prep was NOT falsely marked as shown on the server.
	prepJSON := s.wp("prep", "show", issue2.Key, "--json")
	var pv prepView
	if err := json.Unmarshal([]byte(prepJSON), &pv); err != nil {
		t.Fatalf("unmarshal prep json: %v\n%s", err, prepJSON)
	}
	if pv.ShownAt != nil {
		t.Errorf("omitted task prep was falsely marked shown_at=%v", pv.ShownAt)
	}

	// 3. --json inside Antigravity is never truncated.
	rawJSON := s.wp("next", issue2.Key, "--json")
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		t.Errorf("--json output broken under Antigravity limit: %v\n%s", err, rawJSON)
	}

	// 4. Claude Code default (28,000 bytes): keeps everything (including task prep)
	// and marks the printed task prep as shown even when it has no glossary terms (5309.1).
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "")
	claudeFull := s.wp("next", issue2.Key)
	for _, want := range []string{descStart, descEnd, "A weaker model", "Is a WIP: title a draft?", "Code, best first:", taskClosing} {
		if !strings.Contains(claudeFull, want) {
			t.Errorf("claude default output lacks %q:\n%s", want, claudeFull)
		}
	}
	prepJSONAfter := s.wp("prep", "show", issue2.Key, "--json")
	var pvAfter prepView
	if err := json.Unmarshal([]byte(prepJSONAfter), &pvAfter); err != nil {
		t.Fatalf("unmarshal prep json after full print: %v\n%s", err, prepJSONAfter)
	}
	if pvAfter.ShownAt == nil {
		t.Errorf("printed task prep (with no glossary terms) was not marked shown_at on server")
	}

	// 5. Claude Code with a tight BASH_MAX_OUTPUT_LENGTH adapts to that exact budget,
	// dropping task prep, brief, and comments while preserving the full task description.
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "6000")
	claudeTightLimit := harness.ShellOutputLimit(func(k string) string {
		switch k {
		case "CLAUDECODE":
			return "1"
		case "BASH_MAX_OUTPUT_LENGTH":
			return "6000"
		}
		return ""
	})
	claudeTight := s.wp("next", issue2.Key)
	if len(claudeTight) > claudeTightLimit.MaxBytes {
		t.Errorf("claude tight output is %d bytes, exceeds limit %d:\n%s", len(claudeTight), claudeTightLimit.MaxBytes, claudeTight)
	}
	for _, want := range []string{descStart, descEnd, taskClosing} {
		if !strings.Contains(claudeTight, want) {
			t.Errorf("claude tight output lost essential %q:\n%s", want, claudeTight)
		}
	}
	if strings.Contains(claudeTight, "Is a WIP: title a draft?") {
		t.Errorf("claude tight output kept task prep:\n%s", claudeTight)
	}

	// 6. Extreme budget smaller than the description itself still preserves a
	// substantial word-clipped prefix of a long single-line paragraph + closing.
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "3000")
	claudeExtremeLimit := harness.ShellOutputLimit(func(k string) string {
		switch k {
		case "CLAUDECODE":
			return "1"
		case "BASH_MAX_OUTPUT_LENGTH":
			return "3000"
		}
		return ""
	})
	claudeExtreme := s.wp("next", issue2.Key)
	if len(claudeExtreme) > claudeExtremeLimit.MaxBytes {
		t.Errorf("claude extreme output is %d bytes, exceeds limit %d", len(claudeExtreme), claudeExtremeLimit.MaxBytes)
	}
	if !strings.Contains(claudeExtreme, descStart) || !strings.Contains(claudeExtreme, "Requirement detail for `merge.go`") || !strings.Contains(claudeExtreme, taskClosing) {
		t.Errorf("claude extreme output dropped paragraph body or closing:\n%s", claudeExtreme)
	}
}

// TestNextCodexLineAndHugeBodyTrimming proves that when a task's own comments
// and parent description exceed a harness's byte or line limit (such as Codex's
// 240-line cap or Antigravity's 8,800-byte cap), wp next cleanly sheds nearby
// work, parent description, and older comments (keeping newest comments, task
// description, checkout, and closing instructions) instead of overflowing.
func TestNextCodexLineAndHugeBodyTrimming(t *testing.T) {
	s := newSessionEnv(t)
	s.asAgent()
	ctx := context.Background()
	t.Setenv("WP_NO_BRIEF", "1")
	t.Setenv("WP_NO_GIT", "")
	t.Setenv("WP_TASK", "")
	t.Setenv(noWorktreeEnv, "1")

	commitFiles(t, s.repo, map[string]string{"a.go": "package a\n"})

	parent, err := s.svc.CreateIssue(ctx, s.me, core.IssueInput{
		Project:     s.project.Key,
		Title:       "Parent epic with long background",
		Description: "PARENT_BG_MARKER: " + strings.Repeat("Long parent epic background paragraph explaining historical context.\n", 30),
	})
	if err != nil {
		t.Fatal(err)
	}
	const descMarker = "TASK_CORE_SPEC: Keep this exact task description intact."
	child, err := s.svc.CreateIssue(ctx, s.me, core.IssueInput{
		Project:     s.project.Key,
		Title:       "Sub-task with very long comment thread",
		Description: descMarker + "\n" + strings.Repeat("Spec detail line.\n", 15),
		Parent:      parent.Key,
		Agent:       "openai/codex",
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 14; i++ {
		body := fmt.Sprintf("THREAD_COMMENT_%02d: %s", i, strings.Repeat("Multi-line comment discussion.\n", 18))
		if _, err := s.svc.AddComment(ctx, s.me, child.Key, body); err != nil {
			t.Fatal(err)
		}
	}

	// Codex: enforces both 9,200 bytes AND 240 lines.
	t.Setenv("CODEX_SANDBOX", "seatbelt")
	codexLimit := harness.ShellOutputLimit(func(k string) string {
		if k == "CODEX_SANDBOX" {
			return "seatbelt"
		}
		return ""
	})
	out := s.wp("next", child.Key)
	if len(out) > codexLimit.MaxBytes {
		t.Errorf("codex output is %d bytes, exceeds %d", len(out), codexLimit.MaxBytes)
	}
	if lines := countTextLines(out); lines > codexLimit.MaxLines {
		t.Errorf("codex output is %d lines, exceeds %d", lines, codexLimit.MaxLines)
	}
	for _, want := range []string{descMarker, "THREAD_COMMENT_14", "Checkout", taskClosing} {
		if !strings.Contains(out, want) {
			t.Errorf("codex output lost essential %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "PARENT_BG_MARKER") {
		t.Errorf("codex output should have collapsed parent description before overflowing:\n%s", out)
	}
	if !strings.Contains(out, "wp show "+parent.Key) {
		t.Errorf("codex output should point to wp show %s for collapsed parent:\n%s", parent.Key, out)
	}
	if !strings.Contains(out, "wp show "+child.Key) {
		t.Errorf("codex output should point to wp show %s for omitted earlier comments:\n%s", child.Key, out)
	}
}

// TestNextRatedCascadeFidelityAndPriority proves the unified importance
// cascade:
//   - Related tasks degrade to codes-only before dropping, and upgrade to full
//     titles when room allows.
//   - Governing ADR titles survive after their summaries and glossary terms are
//     shed, and linked goals with titles stay high priority.
//   - Nitpicks drop first (lowest importance), then glossary, then task prep.
//   - parseTaskBody is lossless (rejoining chunks equals the original body).
func TestNextRatedCascadeFidelityAndPriority(t *testing.T) {
	s := newSessionEnv(t)
	s.asAgent()
	ctx := context.Background()
	t.Setenv("WP_NO_BRIEF", "")
	t.Setenv("WP_NO_GIT", "1")
	t.Setenv("WP_TASK", "")
	t.Setenv(noWorktreeEnv, "1")

	s.svc.LLM = prepModel{}
	if err := s.svc.EnsureDefaultAI(ctx, "http://opencode:4096", "", "opencode/big-pickle"); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, s.repo, map[string]string{
		"merge.go":      "package core\n\n// MergeReady decides whether a PR can merge.\nfunc MergeReady(id int) bool {\n\treturn id > 0\n}\n\n// MergeGateCheck verifies required checks before fast-forwarding.\nfunc MergeGateCheck(id int, requiredChecks []string) error {\n\treturn nil\n}\n",
		"merge_test.go": "package core\n\nimport \"testing\"\n\nfunc TestMergeReady(t *testing.T) {}\n",
	})

	// Create a linked goal, a governing ADR with a long summary, a glossary term,
	// and two related issues with long titles.
	goal, err := s.svc.CreateDesign(ctx, s.me, core.DesignInput{
		Title:   ptr("CI stays green without manual reruns"),
		Kind:    ptr("goal"),
		Body:    ptr("Merges only land when checks pass."),
		Project: &s.project.Key,
	})
	if err != nil {
		t.Fatal(err)
	}
	rel1, err := s.svc.CreateIssue(ctx, s.me, core.IssueInput{
		Project: s.project.Key,
		Title:   "RELATED_ONE_LONG_TITLE: Refactor merge queue candidate tracking across branches",
	})
	if err != nil {
		t.Fatal(err)
	}
	rel2, err := s.svc.CreateIssue(ctx, s.me, core.IssueInput{
		Project: s.project.Key,
		Title:   "RELATED_TWO_LONG_TITLE: Persist detailed cancellation triggers in queue history",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.CreateGlossary(ctx, s.me, core.GlossaryInput{
		Project:    &s.project.Key,
		Term:       ptr("MergeGate"),
		Definition: ptr("GLOSSARY_DEF_MARKER: The check that blocks a pull request until every required status passes."),
	}); err != nil {
		t.Fatal(err)
	}

	const descMarker = "ESSENTIAL_TASK_SPEC: Update MergeReady and MergeGateCheck in merge.go for [[MergeGate]], [[ADR42]], and [[ADR43]]."
	desc := descMarker + "\n\n" + strings.Repeat("Detailed requirement for `merge.go` and `MergeReady` validating MergeGate checks. ", 14)
	issue, err := s.svc.CreateIssue(ctx, s.me, core.IssueInput{
		Project:     s.project.Key,
		Title:       "Harden MergeReady gate",
		Description: desc,
		Agent:       "anthropic/claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.CreateDesign(ctx, s.me, core.DesignInput{
		Title:   ptr("ADR_TITLE_MARKER: Merges wait for required checks"),
		Kind:    ptr("decision"),
		Body:    ptr("ADR_SUMMARY_MARKER: Every pull request must pass all required checks on its merge candidate before fast-forwarding the base branch."),
		Project: &s.project.Key,
		Code:    ptr("ADR42"),
		Links:   []string{issue.Key},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.CreateDesign(ctx, s.me, core.DesignInput{
		Title:   ptr("ADR43_TITLE_MARKER: Queue retries preserve failure history"),
		Kind:    ptr("decision"),
		Body:    ptr("ADR43_SUMMARY_MARKER: Every merge queue eviction records the exact check failure and candidate head before retrying."),
		Project: &s.project.Key,
		Code:    ptr("ADR43"),
		Links:   []string{issue.Key},
	}); err != nil {
		t.Fatal(err)
	}
	// Link goal to issue via a "serves" knowledge link.
	if _, err := s.svc.AddItemLink(ctx, s.me, core.LinkInput{
		From: core.LinkEnd{Type: core.KIssue, Key: issue.Key},
		To:   core.LinkEnd{Type: core.KDesign, ID: goal.ID},
		Rel:  "serves",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.svc.AddRelation(ctx, s.me, issue.Key, "relates", rel1.Key); err != nil {
		t.Fatal(err)
	}
	if err := s.svc.AddRelation(ctx, s.me, issue.Key, "blocks", rel2.Key); err != nil {
		t.Fatal(err)
	}
	if out := s.wp("prep", issue.Key); !strings.Contains(out, "sent ") {
		t.Fatalf("wp prep failed: %s", out)
	}
	s.svc.Wait()

	// Full human output includes all sections verbatim.
	t.Setenv("CLAUDECODE", "")
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "")
	fullOut := s.wp("next", issue.Key)
	for _, want := range []string{
		descMarker,
		"CI stays green without manual reruns",
		"RELATED_ONE_LONG_TITLE",
		"ADR_TITLE_MARKER",
		"ADR_SUMMARY_MARKER",
		"GLOSSARY_DEF_MARKER",
		"Is a WIP: title a draft?",
	} {
		if !strings.Contains(fullOut, want) {
			t.Errorf("full human output lacks %q:\n%s", want, fullOut)
		}
	}

	// 1. Medium budget (3,520 raw -> 3,168 safe bytes): related tasks upgrade to
	// full titles (L2) and ADR summaries fit, while the lowest-rated pieces
	// (task prep, glossary, nitpicks) are shed.
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "3520")
	medOut := s.wp("next", issue.Key)
	medLimit := harness.ShellOutputLimit(func(k string) string {
		switch k {
		case "CLAUDECODE":
			return "1"
		case "BASH_MAX_OUTPUT_LENGTH":
			return "3520"
		}
		return ""
	})
	if len(medOut) > medLimit.MaxBytes {
		t.Errorf("medium output is %d bytes, exceeds limit %d:\n%s", len(medOut), medLimit.MaxBytes, medOut)
	}
	for _, want := range []string{
		descMarker,
		"CI stays green without manual reruns",
		"RELATED_ONE_LONG_TITLE",
		"ADR_TITLE_MARKER",
		"ADR43_TITLE_MARKER",
		"ADR_SUMMARY_MARKER",
		"Code, best first:",
		"func MergeGateCheck",
		taskClosing,
	} {
		if !strings.Contains(medOut, want) {
			t.Errorf("medium output dropped higher-priority %q:\n%s", want, medOut)
		}
	}
	for _, drop := range []string{
		"GLOSSARY_DEF_MARKER",
		"Is a WIP: title a draft?",
	} {
		if strings.Contains(medOut, drop) {
			t.Errorf("medium output kept lower-priority %q instead of shedding it:\n%s", drop, medOut)
		}
	}

	// 2. Tighter budget (3,010 raw -> 2,709 safe bytes): related tasks degrade
	// to codes-only (L1, without titles), ADRs shed their summaries while
	// keeping titles (L1), code brief trims Named symbols, and glossary/prep
	// stay omitted — while description, linked goal title, ADR titles, code
	// files, and closing all survive.
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "3010")
	tightOut := s.wp("next", issue.Key)
	tightLimit := harness.ShellOutputLimit(func(k string) string {
		switch k {
		case "CLAUDECODE":
			return "1"
		case "BASH_MAX_OUTPUT_LENGTH":
			return "3010"
		}
		return ""
	})
	if len(tightOut) > tightLimit.MaxBytes {
		t.Errorf("tight output is %d bytes, exceeds limit %d:\n%s", len(tightOut), tightLimit.MaxBytes, tightOut)
	}
	for _, want := range []string{
		descMarker,
		"CI stays green without manual reruns",
		"Related: " + rel1.Key + ", " + rel2.Key,
		"ADR_TITLE_MARKER",
		"ADR43_TITLE_MARKER",
		"Code, best first:",
		taskClosing,
	} {
		if !strings.Contains(tightOut, want) {
			t.Errorf("tight output dropped high-priority %q:\n%s", want, tightOut)
		}
	}
	for _, drop := range []string{
		"RELATED_ONE_LONG_TITLE",
		"ADR_SUMMARY_MARKER",
		"ADR43_SUMMARY_MARKER",
		"func MergeGateCheck",
		"GLOSSARY_DEF_MARKER",
		"Is a WIP: title a draft?",
	} {
		if strings.Contains(tightOut, drop) {
			t.Errorf("tight output kept lower-priority %q instead of degrading/shedding it:\n%s", drop, tightOut)
		}
	}
}

// TestNextAdversarialReviewRegressions covers the defects found in WP-2553's
// adversarial review: negative/exhausted fitTextLines caps, comments L1 not
// starving imp 82..64 sections, newest-comment clipping, prose lines inside
// descriptions and TaskSessionWarning preservation, unlimited mode governing
// summaries with >8 linked ADRs, tiny-budget underflow, and --peek hints.
func TestNextAdversarialReviewRegressions(t *testing.T) {
	// 1. fitTextLines must never treat negative (exhausted) axes as unlimited.
	if got := fitTextLines("hello world\n", -1, 0, "..."); got != "" {
		t.Errorf("fitTextLines(-1, 0) = %q, want empty", got)
	}
	if got := fitTextLines("hello world\n", 0, -1, "..."); got != "" {
		t.Errorf("fitTextLines(0, -1) = %q, want empty", got)
	}

	// 2. trimCommentsChunk clips a single huge newest comment instead of
	// dropping all comments when it exceeds avail.
	hugeRaw := "\nComments, oldest first (they can change the task; read them):\n" +
		"  [#1 2026-12-17 10:00 @robin] OLD_COMMENT_BODY\n" +
		"  [#2 2026-12-17 11:00 @robin] NEWEST_COMMENT_START " + strings.Repeat("details about fix ", 80) + "\n"
	gotC, isFull, ok := trimCommentsChunk(hugeRaw, "WP-9", outputBudget{maxBytes: 420, maxLines: 20}, 2)
	if !ok || isFull {
		t.Fatalf("trimCommentsChunk huge newest: ok=%v isFull=%v out=%q", ok, isFull, gotC)
	}
	if !strings.Contains(gotC, "NEWEST_COMMENT_START") || !strings.Contains(gotC, "1 earlier comment omitted") {
		t.Errorf("trimCommentsChunk dropped newest comment instead of clipping it:\n%s", gotC)
	}
	if len(gotC) > 420 {
		t.Errorf("trimCommentsChunk exceeded 420 bytes: %d", len(gotC))
	}

	// 3. Prose containing server-like headings ("Design:", "Related:",
	// "Part of ...", "## Deliverable: ...", "## Stage ...") in a task's own
	// description or its parent's description is never misclassified because the
	// server emits structured sections directly (5309.4).
	sProse := newSessionEnv(t)
	sProse.asAgent()
	ctxProse := context.Background()
	t.Setenv("WP_NO_BRIEF", "1")
	t.Setenv("WP_NO_GIT", "1")
	t.Setenv("WP_TASK", "")
	t.Setenv(noWorktreeEnv, "1")
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("CLAUDECODE", "1")

	proseParent, err := sProse.svc.CreateIssue(ctxProse, sProse.me, core.IssueInput{
		Project: sProse.project.Key,
		Title:   "Epic with stage-like heading",
		Description: "Parent intro.\n\n## Deliverable: Rollout\n" +
			"PARENT_STAGE_PROSE_MARKER " + strings.Repeat("Parent rollout narrative that must collapse with parent. ", 30),
	})
	if err != nil {
		t.Fatal(err)
	}
	proseChild, err := sProse.svc.CreateIssue(ctxProse, sProse.me, core.IssueInput{
		Project: sProse.project.Key,
		Title:   "Child with prose headings",
		Parent:  proseParent.Key,
		Description: "Design: use a collapsible drawer.\nRelated:\nSee prose below.\nPart of WP-10 notes:\n\n" +
			"## Stage 2/3: Fake heading in description\nACCEPTANCE_CRITERIA_STAY_IN_DESC\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Under a tight budget where parent collapses to its L1 pointer, parent
	// prose after "## Deliverable: Rollout" must NOT be promoted to stage text,
	// while child prose headings stay intact in the description.
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "1400")
	proseOut := sProse.wp("next", proseChild.Key)
	if strings.Contains(proseOut, "PARENT_STAGE_PROSE_MARKER") {
		t.Errorf("parent prose after stage-like heading was promoted instead of collapsing with parent:\n%s", proseOut)
	}
	for _, want := range []string{"Design: use a collapsible drawer.", "ACCEPTANCE_CRITERIA_STAY_IN_DESC", "wp show " + proseParent.Key, taskClosing} {
		if !strings.Contains(proseOut, want) {
			t.Errorf("child prose or parent pointer dropped:\n%s", proseOut)
		}
	}

	// 4. End-to-end: tiny budget (BASH_MAX_OUTPUT_LENGTH=350 -> 150B < 180 reserve)
	// never produces empty output; comments L1 never starves Related/ADR;
	// unlimited mode with 10 linked ADRs preserves summaries; --peek hints include key.
	s := newSessionEnv(t)
	s.asAgent()
	ctx := context.Background()
	t.Setenv("WP_NO_BRIEF", "")
	t.Setenv("WP_NO_GIT", "1")
	t.Setenv("WP_TASK", "")
	t.Setenv(noWorktreeEnv, "1")

	rel, err := s.svc.CreateIssue(ctx, s.me, core.IssueInput{Project: s.project.Key, Title: "Related issue with long title for testing codes-only fallback"})
	if err != nil {
		t.Fatal(err)
	}
	issue, err := s.svc.CreateIssue(ctx, s.me, core.IssueInput{
		Project:     s.project.Key,
		Title:       "Comments and ten governing ADRs",
		Description: "CORE_DESC_MARKER: Keep this visible even under extreme limits.\n\n" + strings.Repeat("Spec detail. ", 25),
		Agent:       "anthropic/claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.svc.AddRelation(ctx, s.me, issue.Key, "relates", rel.Key); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 10; n++ {
		code := fmt.Sprintf("ADR%d", 100+n)
		if _, err := s.svc.CreateDesign(ctx, s.me, core.DesignInput{
			Title:   ptr(fmt.Sprintf("Decision %d title", n)),
			Kind:    ptr("decision"),
			Body:    ptr(fmt.Sprintf("SUMMARY_MARKER_%d: Required rule for decision %d.", n, n)),
			Project: &s.project.Key,
			Code:    ptr(code),
			Links:   []string{issue.Key},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 5; i++ {
		body := fmt.Sprintf("LONG_COMMENT_%d: %s", i, strings.Repeat("Historical discussion text. ", 35))
		if _, err := s.svc.AddComment(ctx, s.me, issue.Key, body); err != nil {
			t.Fatal(err)
		}
	}

	// 4a. Unlimited mode preserves ADR summaries even when 10 ADRs are linked.
	t.Setenv("CLAUDECODE", "")
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "")
	humanOut := s.wp("next", issue.Key)
	if !strings.Contains(humanOut, "SUMMARY_MARKER_1:") {
		t.Errorf("unlimited human output dropped governing ADR summaries with 10 linked ADRs:\n%s", humanOut)
	}

	// 4b. Comments L1 does not starve Related keys / ADR titles under Antigravity.
	t.Setenv("ANTIGRAVITY_AGENT", "1")
	agLimit := harness.ShellOutputLimit(func(k string) string {
		if k == "ANTIGRAVITY_AGENT" {
			return "1"
		}
		return ""
	})
	agOut := s.wp("next", issue.Key)
	if len(agOut) > agLimit.MaxBytes {
		t.Errorf("antigravity output %d > %d", len(agOut), agLimit.MaxBytes)
	}
	for _, want := range []string{"CORE_DESC_MARKER", "LONG_COMMENT_5", rel.Key, "Decision 1 title", taskClosing} {
		if !strings.Contains(agOut, want) {
			t.Errorf("antigravity output starved %q:\n%s", want, agOut)
		}
	}

	// 4c. Ultra-tiny budget (BASH_MAX_OUTPUT_LENGTH=350 -> MaxBytes < 180)
	// preserves the task key and title (imp 100) without priority inversion (5309.3).
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "350")
	tinyLimit := harness.ShellOutputLimit(func(k string) string {
		switch k {
		case "CLAUDECODE":
			return "1"
		case "BASH_MAX_OUTPUT_LENGTH":
			return "350"
		}
		return ""
	})
	tinyOut := s.wp("next", issue.Key)
	if strings.TrimSpace(tinyOut) == "" {
		t.Fatalf("ultra-tiny budget produced empty stdout")
	}
	if len(tinyOut) > 150 || len(tinyOut) > tinyLimit.MaxBytes {
		t.Errorf("ultra-tiny output %d > cap (150, helper %d):\n%s", len(tinyOut), tinyLimit.MaxBytes, tinyOut)
	}
	if !strings.Contains(tinyOut, issue.Key) || !strings.Contains(tinyOut, "Comments and ten governing ADRs") {
		t.Errorf("ultra-tiny output dropped task key or title (5309.3):\n%s", tinyOut)
	}

	// 4d. --peek under a tight budget never prints malformed "wp show  for titles".
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "2400")
	peekOut := s.wp("next", "--peek", "-p", s.project.Key)
	if strings.Contains(peekOut, "wp show  for") || strings.Contains(peekOut, "`wp graph `") {
		t.Errorf("--peek emitted malformed empty-key hint:\n%s", peekOut)
	}
}

// TestNextStageAndTightBudgetsPreserveEssentials verifies the two-phase
// essential cascade and strict fitTextLines bounds:
//   - Large stage/workflow instructions never starve blocking STOP notes,
//     closing instructions, checkout core, or linked goals (5309.2).
//   - Tight budgets never invert priority by dropping task title/key (5309.3).
//   - L1 task prep (which strips glossary terms) still marks prep shown on the
//     server when printed (5309.1).
//   - fitTextLines strictly obeys BOTH maxBytes and maxLines, dropping suffix
//     when either axis is too tight (5309.5).
func TestNextStageAndTightBudgetsPreserveEssentials(t *testing.T) {
	// 1. Exhaustive fitTextLines invariants across bytes, lines, suffixes, and UTF-8.
	cases := []struct {
		name   string
		input  string
		suffix string
	}{
		{"single_long_line", strings.Repeat("x", 500), "\n… truncated, see the full text in wp show WP-1234\n"},
		{"multi_line", "line1\nline2\nline3\nline4\nline5\n", "\n… (truncated)\n"},
		{"leading_nl", "\nline1\nline2\nline3\nline4\n", "\n… (truncated)\n"},
		{"utf8_multibyte", strings.Repeat("日本語テスト ", 40) + "\n", "\n… (cut)\n"},
	}
	byteCaps := []int{-1, 0, 1, 2, 10, 31, 32, 40, 60, 120, 500}
	lineCaps := []int{-1, 0, 1, 2, 3, 5}
	for _, tc := range cases {
		for _, maxB := range byteCaps {
			for _, maxL := range lineCaps {
				got := fitTextLines(tc.input, maxB, maxL, tc.suffix)
				if maxB < 0 || maxL < 0 {
					if got != "" {
						t.Errorf("%s (%dB,%dL): got %q, want empty on negative cap", tc.name, maxB, maxL, got)
					}
					continue
				}
				if got == "" {
					continue
				}
				if maxB > 0 && len(got) > maxB {
					t.Errorf("%s (%dB,%dL): len=%d > maxB: %q", tc.name, maxB, maxL, len(got), got)
				}
				if maxL > 0 && countTextLines(got) > maxL {
					t.Errorf("%s (%dB,%dL): lines=%d > maxL: %q", tc.name, maxB, maxL, countTextLines(got), got)
				}
				if !utf8.ValidString(got) {
					t.Errorf("%s (%dB,%dL): invalid UTF-8: %q", tc.name, maxB, maxL, got)
				}
				if strings.TrimSpace(got) == "" {
					t.Errorf("%s (%dB,%dL): returned whitespace-only string %q", tc.name, maxB, maxL, got)
				}
			}
		}
	}
	// Specific 5309.5 & c10640 checks: keep real content instead of empty return.
	if got := fitTextLines("line1\nline2\nline3\n", 500, 2, "\n… (truncated)\n"); countTextLines(got) != 2 || !strings.Contains(got, "line1") {
		t.Errorf("5309.5 line cap=2 got %d lines: %q", countTextLines(got), got)
	}
	if got := fitTextLines(strings.Repeat("x", 500), 40, 0, "\n… truncated, see the full text in wp show WP-1234\n"); len(got) > 40 || !strings.HasPrefix(got, strings.Repeat("x", 20)) {
		t.Errorf("c10640 byte cap=40 got %d bytes: %q", len(got), got)
	}

	// 2. Large workflow step / stage instructions (~3,800B) alongside a 3,800B
	// description, checkout, linked goal, and closing under Antigravity (8,800B)
	// must NOT starve closing, checkout, or goal (5309.2).
	s := newSessionEnv(t)
	s.asAgent()
	ctx := context.Background()
	t.Setenv("WP_NO_BRIEF", "1")
	t.Setenv("WP_NO_GIT", "")
	t.Setenv("WP_TASK", "")
	t.Setenv(noWorktreeEnv, "1")
	commitFiles(t, s.repo, map[string]string{"main.go": "package main\n"})

	steps := []core.WorkflowStep{{
		Name:          "Implement carefully",
		Instructions:  "STAGE_START_MARKER\n" + strings.Repeat("Detailed stage requirement and prior-round checklist item. ", 66),
		DoneCondition: "All behavioral tests pass and no regressions remain across edge cases. " + strings.Repeat("Verify each invariant. ", 18),
	}}
	wf, err := s.svc.CreateWorkflow(ctx, s.me, s.project.Key, core.WorkflowInput{
		Name:  ptr("StageFlow"),
		Steps: &steps,
	})
	if err != nil {
		t.Fatal(err)
	}
	goal, err := s.svc.CreateDesign(ctx, s.me, core.DesignInput{
		Title:   ptr("STAGE_GOAL_MARKER: Essentials never starve"),
		Kind:    ptr("goal"),
		Body:    ptr("Operational instructions always survive truncation."),
		Project: &s.project.Key,
	})
	if err != nil {
		t.Fatal(err)
	}
	stageIssue, err := s.svc.CreateIssue(ctx, s.me, core.IssueInput{
		Project:     s.project.Key,
		Title:       "Task with large description and large stage prompt",
		Description: "STAGE_DESC_START\n" + strings.Repeat("Task specification detail line explaining behavior. ", 74) + "\nSTAGE_DESC_END",
		Workflow:    wf.Name,
		Agent:       "google/antigravity",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.AddItemLink(ctx, s.me, core.LinkInput{
		From: core.LinkEnd{Type: core.KIssue, Key: stageIssue.Key},
		To:   core.LinkEnd{Type: core.KDesign, ID: goal.ID},
		Rel:  "serves",
	}); err != nil {
		t.Fatal(err)
	}

	// Verify full human output exceeds Antigravity's inline limit so stage clipping triggers.
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("CLAUDECODE", "")
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "")
	stageAgLimit := harness.ShellOutputLimit(func(k string) string {
		if k == "ANTIGRAVITY_AGENT" {
			return "1"
		}
		return ""
	})
	stageHumanOut := s.wp("next", stageIssue.Key)
	if len(stageHumanOut) <= stageAgLimit.MaxBytes {
		t.Fatalf("stage fixture too small: %d bytes, want > %d", len(stageHumanOut), stageAgLimit.MaxBytes)
	}

	t.Setenv("ANTIGRAVITY_AGENT", "1")
	stageOut := s.wp("next", stageIssue.Key)
	if len(stageOut) > stageAgLimit.MaxBytes {
		t.Errorf("antigravity stage output %d > %d", len(stageOut), stageAgLimit.MaxBytes)
	}
	for _, want := range []string{
		stageIssue.Key,
		"STAGE_DESC_START",
		"STAGE_DESC_END",
		"STAGE_START_MARKER",
		"STAGE_GOAL_MARKER",
		"Checkout",
		taskClosing,
	} {
		if !strings.Contains(stageOut, want) {
			t.Errorf("stage output starved essential %q (5309.2):\n%s", want, stageOut)
		}
	}

	// 2b. Blocking pre-task STOP note + worktree + closing + checkout + goal
	// must survive a 4,500B stage prompt + 3,500B desc on Antigravity (8,800B),
	// exercising compileAndPrintTask with pretask_critical directly.
	rawSec, err := json.Marshal(taskSectionsPayload{
		Key:     "WP-99",
		Keys:    []string{"WP-99"},
		Closing: taskClosing + " When done, run `wp ship WP-99`.",
		Sections: []taskSection{
			{Kind: "head_title", Raw: "WP-99 \"Big stage with STOP note\" by robin\nWritten 0m ago.\n"},
			{Kind: "goal", Raw: "Goal: STOP_GOAL_MARKER (read with `wp spec 1`)\n"},
			{Kind: "desc", Raw: "\nDESC_HEAD_99\n" + strings.Repeat("Detailed requirement for the task. ", 100) + "\nDESC_TAIL_99\n"},
			{Kind: "stage", Raw: "\n## Stage 1/2: Execute\nSTAGE_HEAD_99\n" + strings.Repeat("Stage instruction detail with prior-round notes. ", 90) + "\n"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Run with a real server-backed checkout? Verify via older-server fallback
	// decodeTaskSections too, and verify pre-task critical note survival by
	// triggering a missing blocking stack base via planFetchWarning (--no-git off,
	// unreachable server for pre-task plan -> planFetchWarning in criticalNotes).
	var buf strings.Builder
	stubCLI := &cli{out: &buf, err: &buf}
	t.Setenv("ANTIGRAVITY_AGENT", "1")
	t.Setenv("WP_NO_GIT", "1")
	if err := stubCLI.compileAndPrintTask(rawSec, "WP-99", nil, false); err != nil {
		t.Fatal(err)
	}
	stubOut := buf.String()
	if len(stubOut) > stageAgLimit.MaxBytes {
		t.Errorf("stub antigravity stage output %d > %d", len(stubOut), stageAgLimit.MaxBytes)
	}
	for _, want := range []string{"WP-99", "STOP_GOAL_MARKER", "DESC_HEAD_99", "DESC_TAIL_99", "STAGE_HEAD_99", "Pre-task notes:", "pre-task plan", taskClosing} {
		if !strings.Contains(stubOut, want) {
			t.Errorf("stub stage output starved essential %q (5309.2):\n%s", want, stubOut)
		}
	}

	// 3. Tight budget on the same task never drops the task key/title (5309.3).
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "1200")
	t.Setenv("WP_NO_GIT", "")
	tightStageLimit := harness.ShellOutputLimit(func(k string) string {
		switch k {
		case "CLAUDECODE":
			return "1"
		case "BASH_MAX_OUTPUT_LENGTH":
			return "1200"
		}
		return ""
	})
	tightStageOut := s.wp("next", stageIssue.Key)
	if len(tightStageOut) > 1000 || len(tightStageOut) > tightStageLimit.MaxBytes {
		t.Errorf("tight stage output %d > cap (1000, helper %d)", len(tightStageOut), tightStageLimit.MaxBytes)
	}
	if !strings.Contains(tightStageOut, stageIssue.Key) || !strings.Contains(tightStageOut, "Task with large description") {
		t.Errorf("tight budget dropped task key/title (5309.3):\n%s", tightStageOut)
	}
	if !strings.Contains(tightStageOut, "STAGE_DESC_START") {
		t.Errorf("tight budget dropped description floor (5309.3):\n%s", tightStageOut)
	}

	// 4. L1 task prep (impTaskPrepTop, which strips glossary terms via
	// renderPrepTopOnly) still marks the prep as shown on the server (5309.1).
	sPrep := newSessionEnv(t)
	sPrep.asAgent()
	t.Setenv("WP_NO_BRIEF", "")
	t.Setenv("WP_NO_GIT", "1")
	t.Setenv("WP_TASK", "")
	t.Setenv(noWorktreeEnv, "1")
	sPrep.svc.LLM = prepModelWithTermsAndQuestions{}
	if err := sPrep.svc.EnsureDefaultAI(ctx, "http://opencode:4096", "", "opencode/big-pickle"); err != nil {
		t.Fatal(err)
	}
	if _, err := sPrep.svc.CreateGlossary(ctx, sPrep.me, core.GlossaryInput{
		Project:    &sPrep.project.Key,
		Term:       ptr("MergeGate"),
		Definition: ptr("The required-check gate before merge."),
	}); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, sPrep.repo, map[string]string{
		"merge.go":      "package core\n\nfunc MergeReady(id int) bool { return id > 0 }\n",
		"merge_test.go": "package core\n\nimport \"testing\"\n\nfunc TestMergeReady(t *testing.T) {}\n",
	})
	// Calibrate on a twin issue first so l1Issue starts with ShownAt == nil.
	calibIssue, err := sPrep.svc.CreateIssue(ctx, sPrep.me, core.IssueInput{
		Project:     sPrep.project.Key,
		Title:       "Check L1 prep shown tracking",
		Description: "Update MergeReady in merge.go.",
		Agent:       "anthropic/claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	if out := sPrep.wp("prep", calibIssue.Key); !strings.Contains(out, "sent ") {
		t.Fatalf("wp prep calib failed: %s", out)
	}
	sPrep.svc.Wait()
	t.Setenv("CLAUDECODE", "")
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "")
	fullCalib := sPrep.wp("next", calibIssue.Key)
	if !strings.Contains(fullCalib, "LONG_OPEN_QUESTION_ONLY_IN_L2") {
		t.Fatalf("calibration output lacks L2 prep question:\n%s", fullCalib)
	}

	l1Issue, err := sPrep.svc.CreateIssue(ctx, sPrep.me, core.IssueInput{
		Project:     sPrep.project.Key,
		Title:       "Check L1 prep shown tracking",
		Description: "Update MergeReady in merge.go.",
		Agent:       "anthropic/claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	if out := sPrep.wp("prep", l1Issue.Key); !strings.Contains(out, "sent ") {
		t.Fatalf("wp prep l1 failed: %s", out)
	}
	sPrep.svc.Wait()
	// Budget allocBudget = len(fullCalib)-100 (adding 180B omission reserve +
	// 200B Claude margin -> raw = len(fullCalib)+280) fits L1 prep while
	// shedding L2's long open questions & glossary terms.
	t.Setenv("CLAUDECODE", "1")
	targetRaw := len(fullCalib) + 280
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", fmt.Sprintf("%d", targetRaw))
	l1Out := sPrep.wp("next", l1Issue.Key)
	if !strings.Contains(l1Out, "A weaker model") {
		t.Fatalf("expected L1 task prep to print at budget %d:\n%s", targetRaw, l1Out)
	}
	if strings.Contains(l1Out, "LONG_OPEN_QUESTION_ONLY_IN_L2") {
		t.Fatalf("expected L2 open question to be shed so L1-only is tested (full=%d, target=%d):\n%s", len(fullCalib), targetRaw, l1Out)
	}
	var pvL1 prepView
	if err := json.Unmarshal([]byte(sPrep.wp("prep", "show", l1Issue.Key, "--json")), &pvL1); err != nil {
		t.Fatal(err)
	}
	if pvL1.ShownAt == nil {
		t.Errorf("L1 task prep was printed (%d bytes) but never marked shown_at on server (5309.1):\n%s", len(l1Out), l1Out)
	}

}

// An older server ignores X-Waypoint-Sections and answers in plain text, which
// has no sections to rate. It prints whole, as it did before the cascade:
// clipping it blind cut the stage prompt, the also-claimed tasks and the
// session warnings as the tail of the description (5337.1).
func TestNextOlderServerPlainTextPrintsWhole(t *testing.T) {
	body := "WP-77 \"Legacy server\" by robin\nWritten 1m ago.\n" +
		"Objective: keep it passing.\n  Judged against: first paragraph.\n\nsecond paragraph of the judge's bar.\n" +
		"\nDESC_HEAD_77\n" + strings.Repeat("Legacy description sentence with detail. ", 60) + "\nDESC_TAIL_77\n" +
		"\nComments, oldest first (they can change the task; read them):\n  [#1 robin 2m ago] LEGACY_COMMENT\n" +
		"\n## Stage 1/2: Execute\nLEGACY_STAGE_MARKER\n" +
		"\nAlso claimed for you:\n  WP-78 \"Second task\" [Todo]\n  WP-79 \"Third task\" [Todo]\n"
	warning := "Note: WP-80 was not ready, and is claimed here anyway.\n"
	plainRaw := []byte(body + "\n" + taskClosing + "\n" + warning)

	secs, cl, pk, structured := decodeTaskSections(plainRaw, func(s string) string { return s })
	if structured || pk != "WP-77" || cl != taskClosing || len(secs) != 1 || secs[0].Kind != "plain" || secs[0].Raw != body+warning {
		t.Fatalf("older server's answer: structured=%v key=%q closing=%q secs=%+v", structured, pk, cl, secs)
	}

	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("CODEX_SANDBOX", "")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "1400")
	var buf strings.Builder
	c := &cli{out: &buf, err: &buf}
	if err := c.compileAndPrintTask(plainRaw, "", nil, false); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if want := body + warning + "\n" + taskClosing + "\n"; out != want {
		t.Errorf("an older server's answer should print whole under a 1400-byte limit.\ngot:\n%s\nwant:\n%s", out, want)
	}
	for _, bad := range []string{"truncated to fit", "Omitted to fit", omittedNoticeBare} {
		if strings.Contains(out, bad) {
			t.Errorf("an older server's answer was clipped (%q):\n%s", bad, out)
		}
	}

	// The same task in sections, under the same limit, is adapted: that is
	// what the limit is for, and why the fallback is told apart by structure.
	rawSec, err := json.Marshal(taskSectionsPayload{
		Key:     "WP-77",
		Closing: taskClosing,
		Sections: []taskSection{
			{Kind: "head_title", Raw: "WP-77 \"Legacy server\" by robin\nWritten 1m ago.\n"},
			{Kind: "desc", Raw: "\nDESC_HEAD_77\n" + strings.Repeat("Legacy description sentence with detail. ", 60) + "\nDESC_TAIL_77\n"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := c.compileAndPrintTask(rawSec, "", nil, false); err != nil {
		t.Fatal(err)
	}
	out = buf.String()
	legacyLimit := harness.ShellOutputLimit(func(k string) string {
		switch k {
		case "CLAUDECODE":
			return "1"
		case "BASH_MAX_OUTPUT_LENGTH":
			return "1400"
		}
		return ""
	})
	if len(out) > legacyLimit.MaxBytes {
		t.Errorf("sectioned output %d > %d:\n%s", len(out), legacyLimit.MaxBytes, out)
	}
	for _, want := range []string{"WP-77", "DESC_HEAD_77", taskClosing, "truncated to fit tool output"} {
		if !strings.Contains(out, want) {
			t.Errorf("sectioned output lacks %q:\n%s", want, out)
		}
	}
}

// A slot whose content doesn't fit is named in the omission notice, also when
// it never looks at the budget itself (closing, warnings, goal, worktree,
// checkout, blocking pre-task notes): none of them vanishes silently (c10864).
func TestNextNamesEveryOmittedSlot(t *testing.T) {
	for _, slot := range []string{
		"body:00:head_title", "body:01:head_meta", "body:02:goal", "body:03:desc", "body:04:comments",
		"body:05:parent", "body:06:stage", "body:07:subtasks", "body:08:related", "body:09:pages_design",
		"body:10:nearby", "body:11:batch", "body:12:warnings", "body:13:plain", "body:14:kind_of_a_newer_server",
		"worktree", "checkout", "pretask_critical", "pretask_baseline", "closing", "delegation",
		"gov_docs", "code", "prep", "glossary", "nitpicks", "a_slot_added_later",
	} {
		if fallbackHintForSlot(slot, "WP-1") == "" {
			t.Errorf("slot %q has no omission label: it would be dropped silently", slot)
		}
	}

	// A closing and a warning too long for what a small limit leaves: both
	// are left out, and both are named.
	rawSec, err := json.Marshal(taskSectionsPayload{
		Key:     "WP-5",
		Closing: taskClosing + " " + strings.Repeat("Long ship and hold instruction. ", 40),
		Sections: []taskSection{
			{Kind: "head_title", Raw: "WP-5 \"Tight\" by robin\nWritten 0m ago.\n"},
			{Kind: "desc", Raw: "\nDESC_HEAD_5\n"},
			{Kind: "warnings", Raw: strings.Repeat("Note: WP-6 was not ready, and is claimed here anyway. ", 20) + "\n"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("CODEX_SANDBOX", "")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "900")
	var buf strings.Builder
	c := &cli{out: &buf, err: &buf}
	if err := c.compileAndPrintTask(rawSec, "", nil, false); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	omittedLimit := harness.ShellOutputLimit(func(k string) string {
		switch k {
		case "CLAUDECODE":
			return "1"
		case "BASH_MAX_OUTPUT_LENGTH":
			return "900"
		}
		return ""
	})
	if len(out) > omittedLimit.MaxBytes {
		t.Errorf("output %d > %d:\n%s", len(out), omittedLimit.MaxBytes, out)
	}
	for _, want := range []string{"WP-5", "DESC_HEAD_5", "Omitted to fit tool output:", "closing instructions", "session warnings"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Long ship and hold instruction.") {
		t.Errorf("the closing that didn't fit was printed:\n%s", out)
	}
}

// The omission notice names as many pieces as fit, most important first, says
// when there are more, and falls back to a bare line when not even one name
// fits, so content is never left out without a word (c10865).
func TestFormatOmittedNotice(t *testing.T) {
	one := []string{"closing instructions"}
	three := []string{"closing instructions", "comments (wp show WP-1)", "nitpicks (wp brief WP-1)"}
	room := func(line string) outputBudget { return outputBudget{maxBytes: len(line) + 2} }
	for name, tc := range map[string]struct {
		omitted []string
		rem     outputBudget
		want    string
	}{
		"nothing omitted":       {nil, outputBudget{}, ""},
		"no limit":              {three, outputBudget{}, "Omitted to fit tool output: closing instructions; comments (wp show WP-1); nitpicks (wp brief WP-1)."},
		"one, exactly fits":     {one, room("Omitted to fit tool output: closing instructions."), "Omitted to fit tool output: closing instructions."},
		"one, a byte short":     {one, outputBudget{maxBytes: len("Omitted to fit tool output: closing instructions.") + 1}, omittedNoticeBare},
		"three, room for two":   {three, room("Omitted to fit tool output: closing instructions; comments (wp show WP-1); and more."), "Omitted to fit tool output: closing instructions; comments (wp show WP-1); and more."},
		"three, room for one":   {three, room("Omitted to fit tool output: closing instructions; and more."), "Omitted to fit tool output: closing instructions; and more."},
		"three, room for none":  {three, room(omittedNoticeBare), omittedNoticeBare},
		"no room for the bare":  {three, outputBudget{maxBytes: len(omittedNoticeBare) + 1}, ""},
		"one line left":         {three, outputBudget{maxLines: 1}, ""},
		"exhausted":             {three, outputBudget{maxBytes: -1}, ""},
		"two lines, bytes free": {one, outputBudget{maxLines: 2}, "Omitted to fit tool output: closing instructions."},
	} {
		if got := formatOmittedNotice(tc.omitted, tc.rem); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

type prepModelWithTermsAndQuestions struct{}

func (prepModelWithTermsAndQuestions) Models(ctx context.Context, p *core.AIProvider) ([]core.AIModel, error) {
	return []core.AIModel{{ID: "opencode/big-pickle", Name: "Big Pickle", Free: true}}, nil
}

func (prepModelWithTermsAndQuestions) Complete(ctx context.Context, p *core.AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	if !strings.HasPrefix(prompt, "Task ") {
		return json.RawMessage(`{"points": 3, "confidence": "high", "reason": "Small."}`), "", nil
	}
	return json.RawMessage(`{"files": [{"path": "merge.go", "why": "the gate"}],
		"symbols": [{"path": "merge.go", "name": "MergeReady", "why": "decides"}],
		"tests": ["merge_test.go"],
		"related": [],
		"terms": [{"term": "MergeGate", "why": "gate"}],
		"questions": ["LONG_OPEN_QUESTION_ONLY_IN_L2: Does MergeGate also block draft pull requests when required checks have already succeeded on an earlier commit?"]}`), "", nil
}
