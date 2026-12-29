package fleetrecovery

import (
	"testing"
	"time"
)

func TestPlanDetectsAllFiveStallsRespectsHumanBlocksAndCapsEscalation(t *testing.T) {
	now := time.Date(2026, 12, 29, 13, 30, 0, 0, time.UTC)
	cfg := DefaultConfig()
	pools := map[int64][]PoolHealth{
		1: {
			{Pool: "claude", CLI: "claude", Model: "sonnet", Family: "claude", Healthy: false, RunnerOnline: true, SupportsJob: map[string]bool{"audit": true, "agent": true}},
			{Pool: "antigravity:gemini", CLI: "antigravity", Model: "gemini-4-neon-high", Family: "gemini", Healthy: true, RunnerOnline: true, SupportsJob: map[string]bool{"audit": true, "agent": true}},
		},
	}

	snap := Snapshot{
		Pools: pools,
		StuckAudits: []AuditItem{
			{AuditID: 10, JobID: 100, OwnerID: 1, ProjectID: 1, Repo: "org/repo", BlockedPool: "claude", AuthorFamily: "claude", QueuedSince: now.Add(-20 * time.Minute), ChainModels: []string{"claude/sonnet"}},
			{AuditID: 11, JobID: 101, OwnerID: 1, ProjectID: 1, Repo: "org/repo", BlockedPool: "claude", AuthorFamily: "claude", QueuedSince: now.Add(-20 * time.Minute), HumanBlocked: true},
		},
		StrandedDeferred: []DeferredItem{
			{IssueID: 20, ProjectID: 1, OwnerID: 1, IssueKey: "WP-2978", Repo: "org/repo", Branch: "wp/a", HeadSHA: "aaa1111", ResetAt: now.Add(-1 * time.Hour)},
			{IssueID: 21, ProjectID: 1, OwnerID: 1, IssueKey: "WP-2982", Repo: "org/repo", Branch: "wp/b", HeadSHA: "bbb1111", ResetAt: now.Add(-1 * time.Hour), HasOpenPR: true, OpenPRID: 953, OpenPRState: "draft"},
			{IssueID: 22, ProjectID: 1, OwnerID: 1, IssueKey: "WP-2983", Repo: "org/repo", Branch: "wp/c", HeadSHA: "ccc1111", ResetAt: now.Add(-1 * time.Hour), HumanBlocked: true},
		},
		UnarmedDrafts: []UnarmedDraftItem{
			{PRID: 30, OwnerID: 1, ProjectID: 1, Repo: "org/repo", Number: 954, HeadSHA: "ddd1111", WipAuto: true, SessionEnded: true, HasFindings: true, StalledSince: now.Add(-30 * time.Minute)},
			{PRID: 31, OwnerID: 1, ProjectID: 1, Repo: "org/repo", Number: 955, HeadSHA: "eee1111", WipAuto: true, SessionEnded: true, HasFindings: true, StalledSince: now.Add(-30 * time.Minute), HumanBlocked: true},
		},
		RestingBabysits: []RestingBabysitItem{
			{BabysitID: 40, PRID: 400, OwnerID: 1, ProjectID: 1, Repo: "org/repo", Number: 937, HeadSHA: "fff1111", BlockedPool: "claude", RestingSince: now.Add(-20 * time.Minute)},
		},
		ObsoleteCandidates: []ObsoleteCandidateItem{
			{PRID: 50, ProjectID: 1, Repo: "org/repo", Number: 910, HeadSHA: "910aaaa", BaseRef: "main", CandidateBaseSHA: "oldbase", CurrentBaseTip: "newbase", BlockingDownstream: 5, StalledSince: now.Add(-20 * time.Minute)},
		},
	}

	actions := Plan(now, cfg, snap, map[LedgerKey]LedgerEntry{})
	if len(actions) != 6 {
		t.Fatalf("got %d actions (%+v), want 6 (all 5 detectors + PR reconcile, excluding human-blocked)", len(actions), actions)
	}
	wantByTarget := map[int64]string{
		10: ActionRerouteAudit,
		20: ActionDispatchDeferredResume,
		21: ActionReconcileDeferredPR,
		30: ActionWakeUnarmedDraft,
		40: ActionOverrideBabysitPool,
		50: ActionPlumbingMergeBase,
	}
	for _, a := range actions {
		if wantByTarget[a.TargetID] != a.Action || a.Escalate {
			t.Fatalf("unexpected action %+v", a)
		}
	}

	// Once attempts reach MaxAttempts without progress, emit exactly one Escalate action, then stop after EscalatedAt is recorded.
	key50 := LedgerKey{Kind: KindObsoleteCandidate, TargetType: TargetPR, TargetID: 50, Fingerprint: "sha:910aaaa:base:newbase"}
	escActions := Plan(now, cfg, Snapshot{ObsoleteCandidates: snap.ObsoleteCandidates}, map[LedgerKey]LedgerEntry{
		key50: {Attempts: cfg.MaxAttempts},
	})
	if len(escActions) != 1 || !escActions[0].Escalate {
		t.Fatalf("got %+v, want single Escalate action", escActions)
	}
	afterEsc := Plan(now, cfg, Snapshot{ObsoleteCandidates: snap.ObsoleteCandidates}, map[LedgerKey]LedgerEntry{
		key50: {Attempts: cfg.MaxAttempts, EscalatedAt: now.Add(-time.Minute)},
	})
	if len(afterEsc) != 0 {
		t.Fatalf("got %+v, want 0 actions after escalation already sent", afterEsc)
	}
}
