package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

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

	// 4. Claude Code default (28,000 bytes): keeps everything (including task prep).
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "")
	claudeFull := s.wp("next", issue2.Key)
	for _, want := range []string{descStart, descEnd, "A weaker model", "Is a WIP: title a draft?", "Code, best first:", taskClosing} {
		if !strings.Contains(claudeFull, want) {
			t.Errorf("claude default output lacks %q:\n%s", want, claudeFull)
		}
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

	// Verify lossless parseTaskBody round-trip on the full human output.
	t.Setenv("CLAUDECODE", "")
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "")
	fullOut := s.wp("next", issue.Key)
	bodyOnly, _ := splitClosing(fullOut)
	var rejoined strings.Builder
	for _, ch := range parseTaskBody(bodyOnly) {
		rejoined.WriteString(ch.raw)
	}
	if rejoined.String() != bodyOnly {
		t.Errorf("parseTaskBody did not round-trip losslessly:\ngot len=%d want len=%d", rejoined.Len(), len(bodyOnly))
	}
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

	// 3. parseTaskBody preserves prose lines matching "Design:", "Related:",
	// "Part of ..." inside descriptions, and peels TaskSessionWarning cleanly
	// so parent L1 collapse cannot erase it.
	sampleBody := "WP-5 \"Fix drawer\" by robin\n" +
		"Written 0m ago.\n" +
		"\n" +
		"Design: use a collapsible drawer.\n" +
		"Related:\n" +
		"See prose below.\n" +
		"Part of WP-10 notes:\n" +
		"ACCEPTANCE_CRITERIA_STAY_IN_DESC\n" +
		"\n" +
		"Part of WP-1 \"Parent Epic\":\n" +
		strings.Repeat("Parent epic background.\n", 10) +
		"\n" +
		"Note: this session was started for WP-99, and WP-5 isn't part of that work (claimed here anyway; wp start WP-5 --bg gives it its own session).\n"
	chunks := parseTaskBody(sampleBody)
	var rejoined strings.Builder
	var descText, parentText, warnText string
	for _, ch := range chunks {
		rejoined.WriteString(ch.raw)
		switch ch.kind {
		case chunkDesc:
			descText += ch.raw
		case chunkParent:
			parentText += ch.raw
		case chunkWarnings:
			warnText += ch.raw
		}
	}
	if rejoined.String() != sampleBody {
		t.Fatalf("parseTaskBody not lossless")
	}
	if !strings.Contains(descText, "Design: use a collapsible drawer.") || !strings.Contains(descText, "ACCEPTANCE_CRITERIA_STAY_IN_DESC") {
		t.Errorf("prose inside description was split out of chunkDesc:\n%q", descText)
	}
	if strings.Contains(parentText, "this session was started for WP-99") {
		t.Errorf("TaskSessionWarning was swallowed by chunkParent:\n%q", parentText)
	}
	if !strings.Contains(warnText, "this session was started for WP-99") {
		t.Errorf("TaskSessionWarning missing from chunkWarnings:\n%q", warnText)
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
	agOut := s.wp("next", issue.Key)
	if len(agOut) > 8800 {
		t.Errorf("antigravity output %d > 8800", len(agOut))
	}
	for _, want := range []string{"CORE_DESC_MARKER", "LONG_COMMENT_5", rel.Key, "Decision 1 title", taskClosing} {
		if !strings.Contains(agOut, want) {
			t.Errorf("antigravity output starved %q:\n%s", want, agOut)
		}
	}

	// 4c. Ultra-tiny budget (BASH_MAX_OUTPUT_LENGTH=350 -> MaxBytes=150 < 180)
	// still prints non-empty output within limit.
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "350")
	tinyOut := s.wp("next", issue.Key)
	if strings.TrimSpace(tinyOut) == "" {
		t.Fatalf("ultra-tiny budget produced empty stdout")
	}
	if len(tinyOut) > 150 {
		t.Errorf("ultra-tiny output %d > 150:\n%s", len(tinyOut), tinyOut)
	}
	if !strings.Contains(tinyOut, issue.Key) {
		t.Errorf("ultra-tiny output lacks task key %s:\n%s", issue.Key, tinyOut)
	}

	// 4d. --peek under a tight budget never prints malformed "wp show  for titles".
	t.Setenv("BASH_MAX_OUTPUT_LENGTH", "2400")
	peekOut := s.wp("next", "--peek", "-p", s.project.Key)
	if strings.Contains(peekOut, "wp show  for") || strings.Contains(peekOut, "`wp graph `") {
		t.Errorf("--peek emitted malformed empty-key hint:\n%s", peekOut)
	}
}

// TestNextClippedChunksLeaveEssentialsRoom checks that a giant description
// (and so a giant header) clipped to a tight budget still leaves the closing
// instructions, and that the helper caps never spend the reserve.
func TestNextClippedChunksLeaveEssentialsRoom(t *testing.T) {
	// reserveAxisCap: soft reserve kept when the chunk still gets its floor.
	if got := reserveAxisCap(3000, 1000, 400, 256); got != 2000 {
		t.Errorf("reserveAxisCap soft = %d, want 2000", got)
	}
	// Soft reserve would starve it: fall back to the hard reserve, floor-sized.
	if got := reserveAxisCap(1200, 1100, 400, 256); got != 256 {
		t.Errorf("reserveAxisCap floor = %d, want 256", got)
	}
	// Not even the hard reserve fits: no room, never a share of the reserve.
	if got := reserveAxisCap(300, 900, 400, 256); got != -1 {
		t.Errorf("reserveAxisCap none = %d, want -1", got)
	}
	if got := reserveAxisCap(0, 900, 400, 256); got != 0 {
		t.Errorf("reserveAxisCap unlimited = %d, want 0", got)
	}

	// clipBodyHard must fit maxBytes even when the cut drops the suffix.
	text := strings.Repeat("x", 500)
	got := clipBodyHard(text, 40, 0, "\n… truncated, see the full text in wp show WP-1234\n")
	if len(got) > 40 {
		t.Errorf("clipBodyHard returned %d bytes for a 40 byte cap: %q", len(got), got)
	}
	// ...and keep the head of the text rather than dropping it.
	if !strings.HasPrefix(got, strings.Repeat("x", 20)) {
		t.Errorf("clipBodyHard dropped the text instead of clipping it: %q", got)
	}

	// Objective judge text with a blank line stays inside the header block.
	obj := &core.Objective{Key: "WP-1", State: core.ObjectiveActive, Round: 1, Summary: "s", Judge: "first para\n\nsecond para"}
	txt := core.ObjectiveText(obj, true, time.Now())
	if strings.Contains(txt, "\n\n") {
		t.Errorf("judge text left a blank line in the objective block:\n%q", txt)
	}
}
