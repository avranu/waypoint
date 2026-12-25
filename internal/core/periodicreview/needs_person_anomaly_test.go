package periodicreview

import (
	"strings"
	"testing"
)

func TestDetectAnomaliesNeedsPersonAutomationGapThresholdsAndPrecedence(t *testing.T) {
	findGap := func(s *Snapshot) *Anomaly {
		for i := range s.Anomalies {
			if s.Anomalies[i].Code == "needs_person_automation_gap" {
				return &s.Anomalies[i]
			}
		}
		return nil
	}

	t.Run("below threshold produces no anomaly", func(t *testing.T) {
		snap := &Snapshot{
			Problems: ProblemsSnapshot{
				Babysitters: BabysitterHealth{
					NeedsPersonGap24h: 2,
					NeedsPersonTriggers: []NeedsPersonTrigger{{
						ReasonKind:  "ci_no_run",
						Category:    NeedsPersonCategoryAutomationGap,
						Count24h:    2,
						DistinctPRs: 1,
						ActivePRs:   1,
					}},
				},
			},
		}
		DetectAnomalies(snap)
		if a := findGap(snap); a != nil {
			t.Fatalf("unexpected anomaly below threshold: %+v", *a)
		}
	})

	t.Run("human_gate triggers never produce automation gap anomaly", func(t *testing.T) {
		snap := &Snapshot{
			Problems: ProblemsSnapshot{
				Babysitters: BabysitterHealth{
					NeedsPerson24h: 10,
					NeedsPersonTriggers: []NeedsPersonTrigger{{
						ReasonKind:  "parked_question",
						Category:    NeedsPersonCategoryHumanGate,
						Count24h:    10,
						DistinctPRs: 5,
						ActivePRs:   4,
					}},
				},
			},
		}
		DetectAnomalies(snap)
		if a := findGap(snap); a != nil {
			t.Fatalf("human_gate trigger produced anomaly: %+v", *a)
		}
	})

	t.Run("medium severity on recurring count with 1 active PR", func(t *testing.T) {
		snap := &Snapshot{
			Problems: ProblemsSnapshot{
				Babysitters: BabysitterHealth{
					NeedsPersonGap24h: 3,
					NeedsPersonTriggers: []NeedsPersonTrigger{{
						ReasonKind:  "ci_no_run",
						Category:    NeedsPersonCategoryAutomationGap,
						Count24h:    3,
						DistinctPRs: 2,
						ActivePRs:   1,
					}},
				},
			},
		}
		DetectAnomalies(snap)
		a := findGap(snap)
		if a == nil || a.Severity != "medium" || !strings.HasPrefix(a.Summary, "Project ") {
			t.Fatalf("expected medium Project anomaly, got %+v", a)
		}
	})

	t.Run("fleet triggers take precedence over project triggers and escalate to high", func(t *testing.T) {
		snap := &Snapshot{
			Problems: ProblemsSnapshot{
				Babysitters: BabysitterHealth{
					NeedsPersonGap24h: 1,
					NeedsPersonTriggers: []NeedsPersonTrigger{{
						ReasonKind:  "ci_no_run",
						Category:    NeedsPersonCategoryAutomationGap,
						Count24h:    1,
						DistinctPRs: 1,
					}},
				},
				FleetBabysitters: &BabysitterHealth{
					NeedsPersonGap24h: 4,
					NeedsPersonTriggers: []NeedsPersonTrigger{{
						ReasonKind:  "audit_unverified_fix",
						Category:    NeedsPersonCategoryAutomationGap,
						Count24h:    4,
						DistinctPRs: 3,
						ActivePRs:   1,
					}},
				},
			},
		}
		DetectAnomalies(snap)
		a := findGap(snap)
		if a == nil || a.Severity != "high" || !strings.HasPrefix(a.Summary, "Fleet ") || !strings.Contains(a.Summary, "audit_unverified_fix") {
			t.Fatalf("expected high Fleet anomaly, got %+v", a)
		}
	})
}
