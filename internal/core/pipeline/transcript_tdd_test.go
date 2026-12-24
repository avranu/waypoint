package pipeline

import (
	"strings"
	"testing"
)

func TestEvalTDDTranscriptGate(t *testing.T) {
	cfg := SystemDefaults()
	meta, ok := CheckMetaByID("transcript_quality")
	if !ok {
		t.Fatalf("expected transcript_quality in KnownChecks()")
	}
	if !meta.ServerSide || !meta.CrossFamily || meta.EveryRound || meta.Expanded {
		t.Fatalf("unexpected transcript_quality metadata: %+v", meta)
	}

	t.Run("skips when no transcript snapshot is available", func(t *testing.T) {
		rep := EvalDeterministic(cfg, DeterministicInput{
			Paths: []string{"internal/core/auth.go"},
		})
		res := findDetResult(t, rep, "tdd_transcript")
		if res.Verdict != VerdictSkipped {
			t.Fatalf("verdict = %q, want skipped (res=%+v)", res.Verdict, res)
		}
	})

	// Audit 3949.1: a transcript that can't be judged is skipped for its own
	// reason, not as a missing transcript.
	t.Run("skips an unjudgeable transcript with its reason", func(t *testing.T) {
		rep := EvalDeterministic(cfg, DeterministicInput{
			Paths: []string{"internal/core/auth.go"},
			TranscriptTDD: &TranscriptTDDSnapshot{
				Status:        "unavailable",
				HasTranscript: true,
				Summary:       "1 test run(s) have no result in the transcript and could complete one",
			},
		})
		res := findDetResult(t, rep, "tdd_transcript")
		if res.Verdict != VerdictSkipped || !strings.Contains(res.Summary, "have no result") {
			t.Fatalf("verdict=%q summary=%q, want skipped with the analysis's reason", res.Verdict, res.Summary)
		}
	})

	t.Run("passes on docs-only diff even if snapshot present", func(t *testing.T) {
		rep := EvalDeterministic(cfg, DeterministicInput{
			Paths: []string{"docs/DEPLOY.md"},
			TranscriptTDD: &TranscriptTDDSnapshot{
				Status:        "no_tests_run",
				HasTranscript: true,
				Summary:       "unused",
			},
		})
		res := findDetResult(t, rep, "tdd_transcript")
		if res.Verdict != VerdictPass {
			t.Fatalf("verdict = %q, want pass (res=%+v)", res.Verdict, res)
		}
	})

	t.Run("skips when transcript saw no code changes but diff has production code", func(t *testing.T) {
		rep := EvalDeterministic(cfg, DeterministicInput{
			Paths: []string{"internal/core/auth.go"},
			TranscriptTDD: &TranscriptTDDSnapshot{
				Status:        "no_code_changes",
				HasTranscript: true,
				Summary:       "no edits in window",
			},
		})
		res := findDetResult(t, rep, "tdd_transcript")
		if res.Verdict != VerdictSkipped {
			t.Fatalf("verdict = %q, want skipped when diff has code files outside transcript window", res.Verdict)
		}
	})

	t.Run("passes when red-before-green TDD was verified", func(t *testing.T) {
		rep := EvalDeterministic(cfg, DeterministicInput{
			Paths: []string{"internal/core/auth.go", "internal/core/auth_test.go"},
			TranscriptTDD: &TranscriptTDDSnapshot{
				Status:         "verified_tdd",
				HasTranscript:  true,
				CodeEdits:      1,
				TestEdits:      1,
				TestRuns:       2,
				FailedTestRuns: 1,
				PassedTestRuns: 1,
				RedBeforeGreen: true,
				Summary:        "Observed red-before-green TDD",
			},
		})
		res := findDetResult(t, rep, "tdd_transcript")
		if res.Verdict != VerdictPass {
			t.Fatalf("verdict = %q, want pass (res=%+v)", res.Verdict, res)
		}
	})

	t.Run("warns by default, and in block mode too, when no red phase observed", func(t *testing.T) {
		in := DeterministicInput{
			Paths: []string{"internal/core/auth.go", "internal/core/auth_test.go"},
			TranscriptTDD: &TranscriptTDDSnapshot{
				Status:         "no_red_phase",
				HasTranscript:  true,
				CodeEdits:      2,
				TestEdits:      1,
				TestRuns:       1,
				PassedTestRuns: 1,
				Summary:        "Production code edited and tests ran, but no failing test run was observed before passing.",
			},
		}
		repWarn := EvalDeterministic(cfg, in)
		resWarn := findDetResult(t, repWarn, "tdd_transcript")
		if resWarn.Verdict != VerdictWarn || repWarn.Blocked {
			t.Fatalf("default mode should warn without blocking; got verdict=%q blocked=%v", resWarn.Verdict, repWarn.Blocked)
		}

		blockCfg := SystemDefaults()
		blockCfg.Deterministic["tdd_transcript"] = DeterministicConfig{Mode: ModeBlock}
		repBlock := EvalDeterministic(blockCfg, in)
		resBlock := findDetResult(t, repBlock, "tdd_transcript")
		// The check is advisory: a heuristic reading of one transcript
		// never fails a ship, even set to block (audit 3855.1).
		if resBlock.Verdict != VerdictWarn || repBlock.Blocked || resBlock.Blocked {
			t.Fatalf("block mode must only warn; got verdict=%q blocked=%v", resBlock.Verdict, repBlock.Blocked)
		}
	})

	t.Run("warns when production code changed with no_tests_run", func(t *testing.T) {
		in := DeterministicInput{
			Paths: []string{"internal/core/auth.go"},
			TranscriptTDD: &TranscriptTDDSnapshot{
				Status:        "no_tests_run",
				HasTranscript: true,
				CodeEdits:     1,
				CodeFiles:     []string{"internal/core/auth.go"},
				Summary:       "Production code edited with no tests run.",
			},
		}
		repWarn := EvalDeterministic(cfg, in)
		resWarn := findDetResult(t, repWarn, "tdd_transcript")
		if resWarn.Verdict != VerdictWarn || len(resWarn.Findings) != 1 || resWarn.Findings[0].Rule != "no_tests_in_transcript" {
			t.Fatalf("no_tests_run default warn unexpected: %+v", resWarn)
		}
	})

	t.Run("notes considered_failure_mode in no_red_phase summary", func(t *testing.T) {
		rep := EvalDeterministic(cfg, DeterministicInput{
			Paths: []string{"internal/core/auth.go"},
			TranscriptTDD: &TranscriptTDDSnapshot{
				Status:                "no_red_phase",
				HasTranscript:         true,
				ConsideredFailureMode: true,
				CodeEdits:             1,
				TestRuns:              1,
				PassedTestRuns:        1,
				Summary:               "No red phase.",
			},
		})
		res := findDetResult(t, rep, "tdd_transcript")
		if res.Verdict != VerdictWarn || !strings.Contains(strings.ToLower(res.Summary), "failure modes were considered in reasoning") {
			t.Fatalf("expected considered_failure_mode note in summary; got %+v", res)
		}
	})

	t.Run("simulator includes tdd_transcript gate hint", func(t *testing.T) {
		eff, prov := Merge(UserDefaults{}, ConfigOverride{}, ConfigOverride{})
		sim := SimulateConfig(eff, prov, SimulateOptions{Paths: []string{"internal/core/auth.go"}})
		foundGate := false
		for _, g := range sim.Deterministic {
			if g.ID == "tdd_transcript" {
				foundGate = true
				if !strings.Contains(strings.ToLower(g.TriggeredHint), "transcript") {
					t.Fatalf("expected transcript hint for tdd_transcript, got %q", g.TriggeredHint)
				}
			}
		}
		if !foundGate {
			t.Fatalf("tdd_transcript missing from SimulateConfig deterministic gates")
		}
	})
}

func findDetResult(t *testing.T, rep DeterministicReport, check string) DeterministicResult {
	t.Helper()
	for _, r := range rep.Results {
		if r.Check == check {
			return r
		}
	}
	t.Fatalf("deterministic result %q not found in %+v", check, rep.Results)
	return DeterministicResult{}
}
