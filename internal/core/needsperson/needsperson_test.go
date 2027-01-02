package needsperson

import "testing"

func TestCategoryForDistinguishesHumanGatesAndAutomationGaps(t *testing.T) {
	humanGates := []string{
		ReasonOutsidePR,
		ReasonReviewComment,
		ReasonChangesRequested,
		ReasonProtectedFilesApproval,
		ReasonProtectedFilesHandoff,
		ReasonGoalDriftStop,
		ReasonArmedDraft,
		ReasonParkedQuestion,
		ReasonParkedWaitsOnRequest,
		ReasonStackParentClosed,
		ReasonInvalidJobInput,
		ReasonAuditVerifyDisputed,
	}
	for _, r := range humanGates {
		if got := CategoryFor(r); got != CategoryHumanGate {
			t.Errorf("CategoryFor(%q) = %q, want %q", r, got, CategoryHumanGate)
		}
	}

	automationGaps := []string{
		ReasonAuditUnverifiedFix,
		ReasonAuditVerifyOutage,
		ReasonAuditOpenFindings,
		ReasonAuditFootprint,
		ReasonReviewGate,
		ReasonCIFullRunStalled,
		ReasonCINoRun,
		ReasonCICancelledChecks,
		ReasonRunnerUnavailable,
		ReasonSessionHandover,
		ReasonSessionHandoverStranded,
		ReasonMergeRefused,
		ReasonProtectedFilesReqFailed,
		ReasonParkedNoRound,
		ReasonUnknown,
		"",
		"some_unregistered_reason",
	}
	for _, r := range automationGaps {
		if got := CategoryFor(r); got != CategoryAutomationGap {
			t.Errorf("CategoryFor(%q) = %q, want %q", r, got, CategoryAutomationGap)
		}
	}
}

func TestClassifyBabysitWait(t *testing.T) {
	cases := []struct {
		wait     string
		wantKind string
		wantCat  string
	}{
		{"from outside; waiting for a person to approve it", ReasonOutsidePR, CategoryHumanGate},
		{"waiting for a person: can't start a runner job: bad ref", ReasonInvalidJobInput, CategoryHumanGate},
		{"2 review comments wait for a person: c1, c2", ReasonReviewComment, CategoryHumanGate},
		{"alice asked for changes", ReasonChangesRequested, CategoryHumanGate},
		{"round 1's change to protected files (.github/ci.yml) waits for your approval: edits CI", ReasonProtectedFilesApproval, CategoryHumanGate},
		{"round 1's change to protected files (.github/ci.yml) needs a person's approval, and the request for it couldn't be filed yet (the next step tries again): db locked", ReasonProtectedFilesReqFailed, CategoryAutomationGap},
		{"round 2's fix changes protected files (.github/ci.yml), which a round may not push; failing test still on abc1234", ReasonProtectedFilesHandoff, CategoryHumanGate},
		{"a person said to stop this: it drifted from the goal", ReasonGoalDriftStop, CategoryHumanGate},
		{"stacked on a pull request closed without merging (#10)", ReasonStackParentClosed, CategoryHumanGate},
		{"still a draft", ReasonArmedDraft, CategoryHumanGate},
		{"it is a draft", ReasonArmedDraft, CategoryHumanGate},
		{"waiting for a person's answer: R-12, asked already", ReasonParkedWaitsOnRequest, CategoryHumanGate},
		{"waiting for a person's answer: which behavior do you want?", ReasonParkedQuestion, CategoryHumanGate},
		{"asked a person: R-12, asked already", ReasonParkedWaitsOnRequest, CategoryHumanGate},
		{"asked a person: which behavior do you want?", ReasonParkedQuestion, CategoryHumanGate},
		{"couldn't merge: protected branch", ReasonMergeRefused, CategoryAutomationGap},
		{"no CI run started on abc1234 in 60m", ReasonCINoRun, CategoryAutomationGap},
		{"every failed check was cancelled (ci / test), not failed by the code; re-ran 2 times", ReasonCICancelledChecks, CategoryAutomationGap},
		{"full run hasn't finished since it was marked ready (1 of 2 checks) in 45m", ReasonCIFullRunStalled, CategoryAutomationGap},
		{"review gate: 1 critical finding still open", ReasonReviewGate, CategoryAutomationGap},
		{"audit #9, a footprint check, named 1 change beyond the task (9.1)", ReasonAuditFootprint, CategoryAutomationGap},
		{"audit #5667 has 4 findings marked fixed by an agent without a verifying follow-up audit (5667.1); follow-up audit #5728 ran on 7de93fa but couldn't verify because critical/high finding (5728.1) was rejected by an agent without confirmation", ReasonAuditVerifyDisputed, CategoryHumanGate},
		{"audit #5667 has 4 findings marked fixed by an agent without a verifying follow-up audit (5667.1); its follow-up audit found no model or runner available after 4 retries; Waypoint retries it automatically", ReasonAuditVerifyOutage, CategoryAutomationGap},
		{"audit #5667 has 4 findings marked fixed by an agent without a verifying follow-up audit (5667.1): push the fix and wait", ReasonAuditUnverifiedFix, CategoryAutomationGap},
		{"audit #42 has 1 critical or high finding still to do (42.1)", ReasonAuditOpenFindings, CategoryAutomationGap},
		{"round 3 needs a person (no live session): no runner online", ReasonSessionHandoverStranded, CategoryAutomationGap},
		{"round 3 handed over: no runner online", ReasonSessionHandover, CategoryAutomationGap},
		{"something unexpected", ReasonUnknown, CategoryAutomationGap},
	}
	for _, tc := range cases {
		kind, cat := ClassifyBabysitWait(tc.wait)
		if kind != tc.wantKind || cat != tc.wantCat {
			t.Errorf("ClassifyBabysitWait(%q) = (%q, %q), want (%q, %q)", tc.wait, kind, cat, tc.wantKind, tc.wantCat)
		}
	}
}
