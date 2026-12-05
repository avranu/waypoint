package core

import (
	"errors"
	"fmt"
	"testing"
)

// policyFinding is a round's finding for the rule's tests.
func policyFinding(id int64, severity, state, verdict string) againFinding {
	return againFinding{id: id, audit: 1, ordinal: int(id), title: fmt.Sprintf("finding %d", id), severity: severity, state: state, verdict: verdict}
}

// policyAnswers answers every finding with one severity, the fixes
// question with fixes, and each repeat question as repeats says (finding
// index, 1-based, to earlier index; others new).
func policyAnswers(n int, severity, fixes string, repeats map[int]int) map[string]jevAnswer {
	ans := map[string]jevAnswer{"fixes": {Choice: fixes, Probabilities: map[string]float64{fixes: 1}}}
	for i := 1; i <= n; i++ {
		ans[fmt.Sprintf("f%d", i)] = jevAnswer{Choice: severity, Probabilities: map[string]float64{severity: 1}}
		call := "new"
		if e, ok := repeats[i]; ok {
			call = fmt.Sprintf("e%d", e)
		}
		ans[fmt.Sprintf("r%d", i)] = jevAnswer{Choice: call, Probabilities: map[string]float64{call: 1}}
	}
	return ans
}

// The whole rule, a case a line: settle reads nothing but what it is given.
func TestAgainPolicySettle(t *testing.T) {
	boom := errors.New("database is locked")
	good := againFacts{tier: StakesElevated, trusted: true, probeYield: againYieldRead{p: 0.5}, reviewYield: againYieldRead{p: 0.5, n: 50}}
	with := func(edit func(*againFacts)) againFacts {
		f := good
		edit(&f)
		return f
	}
	earlier := []againFinding{{id: 90, title: "an earlier finding", severity: "high", state: "fixed"}}
	fixedHigh := []againFinding{policyFinding(1, "high", "fixed", "")}
	fixedMedium := []againFinding{policyFinding(1, "medium", "fixed", "")}
	fixedLow := []againFinding{policyFinding(1, "low", "fixed", "")}
	for _, tc := range []struct {
		name               string
		findings, earlier  []againFinding
		severity, fixes    string
		repeats            map[int]int
		unanswered, absent bool
		facts              againFacts
		arm                string
		probe, fails       bool
	}{
		{name: "a fixed finding at the floor is a signal", findings: []againFinding{policyFinding(1, "medium", "fixed", "")}, severity: "cosmetic", fixes: "complete", facts: good},
		{name: "a signal needs no record", findings: fixedHigh, severity: "cosmetic", fixes: "complete",
			facts: with(func(f *againFacts) {
				f.trusted, f.trustErr, f.yieldErr, f.probeErr, f.historyErr = false, boom, boom, boom, boom
			})},
		{name: "a signal outlasts a poor yield record", findings: fixedHigh, severity: "critical", fixes: "complete",
			facts: with(func(f *againFacts) { f.reviewYield = againYieldRead{p: 0.01, n: 50} })},
		{name: "a confirmed finding stands as a fixed one does", findings: []againFinding{policyFinding(1, "high", "confirmed", "")}, severity: "minor", fixes: "complete", facts: good},
		{name: "under the floor, the model's score reaches the bar", findings: fixedLow, severity: "serious", fixes: "complete", facts: good},
		{name: "under the normal floor, a medium the model calls serious", findings: []againFinding{policyFinding(1, "medium", "fixed", "")}, severity: "serious", fixes: "complete",
			facts: with(func(f *againFacts) { f.tier = StakesNormal })},
		{name: "partial fixes from a trusted reviewer", findings: fixedLow, severity: "minor", fixes: "partial", facts: good},
		{name: "risky fixes need no record", findings: fixedLow, severity: "minor", fixes: "risky",
			facts: with(func(f *againFacts) { f.trusted, f.trustErr = false, boom })},
		{name: "an unchecked rejection at the floor", findings: []againFinding{policyFinding(1, "high", "rejected", "")}, severity: "minor", fixes: "complete",
			facts: with(func(f *againFacts) { f.passed = true })},
		{name: "the check's finding, rejected in turn", findings: []againFinding{policyFinding(1, "high", "rejected", ""), {id: 2, audit: 2, ordinal: 1, title: "[1.1] the rejection is wrong", severity: "high", state: "rejected"}},
			severity: "minor", fixes: "complete", facts: good},
		{name: "an unknown tier is held as elevated", findings: []againFinding{policyFinding(1, "medium", "fixed", "")}, severity: "minor", fixes: "complete",
			facts: with(func(f *againFacts) { f.tier = "no such tier" })},
		{name: "no model on a first round: the labels decide", findings: fixedHigh, absent: true, facts: good},
		{name: "no model on a later round: one round by labels", findings: fixedHigh, earlier: earlier, absent: true, facts: good},
		{name: "no model on a later round: a medium short of its weight still gets the one round by labels", findings: fixedMedium, earlier: earlier, absent: true, facts: good},
		{name: "the model failed on a later round: a short medium gets the one round by labels", findings: fixedMedium, earlier: earlier, unanswered: true, facts: good},

		{name: "nothing serious", findings: fixedLow, severity: "minor", fixes: "complete", facts: good, arm: AgainEnough},
		{name: "a medium on a normal change the model calls minor", findings: []againFinding{policyFinding(1, "medium", "fixed", "")}, severity: "minor", fixes: "complete",
			facts: with(func(f *againFacts) { f.tier, f.probed = StakesNormal, true }), arm: AgainEnough},
		{name: "a refuted finding is no signal", findings: []againFinding{policyFinding(1, "critical", "fixed", VerdictRefuted)}, severity: "critical", fixes: "complete", facts: good, arm: AgainEnough},
		{name: "a rejection the check upheld is no signal", findings: []againFinding{policyFinding(1, "high", "rejected", ""), policyFinding(2, "low", "fixed", "")}, severity: "minor", fixes: "complete",
			facts: with(func(f *againFacts) { f.fixed = 1 }), arm: AgainEnough},
		{name: "every finding repeats", findings: fixedHigh, earlier: earlier, severity: "critical", fixes: "complete", repeats: map[int]int{1: 1}, facts: good, arm: AgainRepeat},
		{name: "partial fixes of repeats alone", findings: fixedHigh, earlier: earlier, severity: "critical", fixes: "partial", repeats: map[int]int{1: 1}, facts: good, arm: AgainRepeat},
		{name: "the scores call, the reviewer has no record", findings: fixedLow, severity: "serious", fixes: "complete",
			facts: with(func(f *againFacts) { f.trusted = false }), arm: AgainUntrusted},
		{name: "the scores call, rounds here rarely pay", findings: fixedLow, severity: "serious", fixes: "complete",
			facts: with(func(f *againFacts) { f.reviewYield = againYieldRead{p: 0.01, n: 50} }), arm: AgainLowYield},
		{name: "unchecked rejections under the floor", findings: []againFinding{policyFinding(1, "low", "rejected", "")}, severity: "minor", fixes: "complete",
			facts: with(func(f *againFacts) { f.passed = true }), arm: AgainRejected},
		{name: "the model failed, nothing over the floor", findings: fixedLow, unanswered: true, facts: good, arm: AgainUnscored},
		{name: "no model, nothing over the floor", findings: fixedLow, absent: true, facts: good, arm: AgainNoModel},
		{name: "no model on a later round, a short medium's one round by labels spent", findings: fixedMedium, earlier: earlier, absent: true,
			facts: with(func(f *againFacts) { f.spent = true }), arm: AgainNoModel},
		{name: "the model failed on a later round, a short medium's round by labels spent", findings: fixedMedium, earlier: earlier, unanswered: true,
			facts: with(func(f *againFacts) { f.spent = true }), arm: AgainUnscored},
		{name: "no model on a later round, high defect still calls even when labels spent", findings: fixedHigh, earlier: earlier, absent: true,
			facts: with(func(f *againFacts) { f.spent = true })},
		{name: "the model failed on a later round, high defect still calls even when labels spent", findings: fixedHigh, earlier: earlier, unanswered: true,
			facts: with(func(f *againFacts) { f.spent = true })},

		{name: "a short yield record ends no loop", findings: fixedLow, severity: "serious", fixes: "complete",
			facts: with(func(f *againFacts) { f.reviewYield = againYieldRead{p: 0.01, n: 9} })},
		{name: "an unreadable yield record ends no loop", findings: fixedLow, severity: "serious", fixes: "complete",
			facts: with(func(f *againFacts) { f.reviewYield, f.yieldErr = againYieldRead{p: 0, n: 50}, boom })},

		{name: "an unread report alone calls a round", absent: true,
			facts: with(func(f *againFacts) { f.passed, f.unread = true, true })},
		{name: "an unread report, the loop's one unscored round spent", earlier: earlier, absent: true, arm: AgainNoModel,
			facts: with(func(f *againFacts) { f.passed, f.unread, f.spent = true, true, true })},
		{name: "a report read against its reviewer calls nothing", absent: true, arm: AgainRejected, facts: good},

		{name: "a probe", findings: []againFinding{policyFinding(1, "medium", "fixed", "")}, severity: "minor", fixes: "complete",
			facts: with(func(f *againFacts) { f.tier = StakesNormal }), probe: true},
		{name: "a probe whose record says no", findings: []againFinding{policyFinding(1, "medium", "fixed", "")}, severity: "minor", fixes: "complete",
			facts: with(func(f *againFacts) { f.tier, f.probeYield = StakesNormal, againYieldRead{p: 0.1} }), arm: AgainEnough},

		{name: "the scores call, the reviewer's record unreadable", findings: fixedLow, severity: "serious", fixes: "complete",
			facts: with(func(f *againFacts) { f.trusted, f.trustErr = false, boom }), fails: true},
		{name: "a probe, the loop's history unreadable", findings: []againFinding{policyFinding(1, "medium", "fixed", "")}, severity: "minor", fixes: "complete",
			facts: with(func(f *againFacts) { f.tier, f.historyErr = StakesNormal, boom }), fails: true},
		{name: "a probe, its record unreadable", findings: []againFinding{policyFinding(1, "medium", "fixed", "")}, severity: "minor", fixes: "complete",
			facts: with(func(f *againFacts) { f.tier, f.probeErr = StakesNormal, boom }), fails: true},
		{name: "a later round by labels, the loop's history unreadable", findings: fixedMedium, earlier: earlier, absent: true,
			facts: with(func(f *againFacts) { f.historyErr = boom }), fails: true},
		// A high defect calls a round whatever the history says, so an
		// unreadable history neither fails the decision nor opens it (Audit #2864.16).
		{name: "a later high round by labels, the loop's history unreadable, still calls", findings: fixedHigh, earlier: earlier, absent: true,
			facts: with(func(f *againFacts) { f.historyErr, f.spent = boom, true })},
		{name: "a later high round, the model failed, the loop's history unreadable, still calls", findings: fixedHigh, earlier: earlier, unanswered: true,
			facts: with(func(f *againFacts) { f.historyErr = boom })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := tc.facts
			if facts.fixed == 0 && facts.open == 0 {
				for _, f := range tc.findings {
					if f.state == "fixed" {
						facts.fixed++
					}
				}
			}
			var ans map[string]jevAnswer
			answered := !tc.unanswered && !tc.absent
			if answered {
				ans = policyAnswers(len(tc.findings), tc.severity, tc.fixes, tc.repeats)
			}
			d := againDecision{audit: 1, index: len(tc.earlier) + 1, yieldP: -1}
			probe, err := defaultAgainPolicy().settle(&d, tc.findings, tc.earlier, ans, answered, tc.absent, facts)
			if tc.fails {
				if !errors.Is(err, errAgainRead) || !errors.Is(err, boom) {
					t.Fatalf("err = %v, want the read's error", err)
				}
				return
			}
			if err != nil || d.arm != tc.arm || probe != tc.probe {
				t.Fatalf("arm %q probe %v err %v, want arm %q probe %v (decision %+v)", d.arm, probe, err, tc.arm, tc.probe, d)
			}
		})
	}
}

// A bar no finding under its tier's floor can reach decides nothing: the
// model's severity scores were dead weight on three tiers of four until
// WP-1320's audit. Every tier's bar must be reachable by a finding one
// label under its floor at some score the model can give, and not by the
// model calling such a finding minor.
func TestAgainBarsReachable(t *testing.T) {
	p := defaultAgainPolicy()
	under := map[float64]float64{labelScore["medium"]: labelScore["low"], labelScore["high"]: labelScore["medium"]}
	for _, tier := range []string{StakesHigh, StakesElevated, StakesUnknown, StakesNormal} {
		label, ok := under[p.floor(tier)]
		if !ok {
			t.Fatalf("%s: no label under its floor %v", tier, p.floor(tier))
		}
		bar := p.bar(tier)
		if top := (label + 10) / 2; top < bar.worst {
			t.Errorf("%s: a finding labelled %v can reach at most %v, under its bar %v", tier, label, top, bar.worst)
		}
		if low := (label + 3) / 2; low >= bar.worst {
			t.Errorf("%s: a finding labelled %v the model calls minor scores %v, over its bar %v", tier, label, low, bar.worst)
		}
		if bar.fixes > bar.risky || bar.risky > 9 {
			t.Errorf("%s: fixes bar %v, risky %v: out of the fixes scale's order", tier, bar.fixes, bar.risky)
		}
	}
	if p.bar("no such tier") != p.bar(StakesUnknown) || p.floor("") != p.floor(StakesUnknown) {
		t.Error("a tier the rule doesn't know isn't held as unknown")
	}
}

// When a loop has raised more than the repeat judge reads, the earlier
// findings in the files this round points to are the ones kept.
func TestNearestEarlier(t *testing.T) {
	var earlier []againFinding
	for i := range 40 {
		earlier = append(earlier, againFinding{id: int64(i + 1), path: fmt.Sprintf("pkg/f%d.go", i)})
	}
	if got := nearestEarlier(earlier[:30], nil, 30); len(got) != 30 || got[0].id != 1 {
		t.Fatalf("at the bound: %d, first %d", len(got), got[0].id)
	}
	got := nearestEarlier(earlier, []againFinding{{path: "pkg/f39.go"}, {path: "pkg/f35.go"}, {path: ""}}, 30)
	if len(got) != 30 || got[0].id != 36 || got[1].id != 40 || got[2].id != 1 || got[29].id != 28 {
		t.Fatalf("kept %d: first %d, %d, %d, last %d", len(got), got[0].id, got[1].id, got[2].id, got[29].id)
	}
	if earlier[0].id != 1 || earlier[39].id != 40 {
		t.Fatal("the earlier findings were reordered in place")
	}

	// Within the same-path and other-path groups: rejected or filed first,
	// then fixed, then the rest, each in its original order (Audit #2864.12).
	mixed := []againFinding{
		{id: 1, path: "pkg/o1.go", state: "open"},
		{id: 2, path: "pkg/o2.go", state: "fixed"},
		{id: 3, path: "pkg/o3.go", state: "rejected"},
		{id: 4, path: "pkg/o4.go", state: "confirmed", filed: true},
		{id: 5, path: "./pkg/here.go", state: "open"},
		{id: 6, path: "pkg/o6.go", state: "fixed"},
		{id: 7, path: "pkg/here.go", state: "fixed"},
	}
	got = nearestEarlier(mixed, []againFinding{{path: "pkg/here.go"}}, 6)
	var ids []int64
	for _, f := range got {
		ids = append(ids, f.id)
	}
	if fmt.Sprint(ids) != fmt.Sprint([]int64{7, 5, 3, 4, 2, 6}) {
		t.Fatalf("bucket order: %v, want [7 5 3 4 2 6]", ids)
	}
}

// The stop rule weighs the round and how many serious findings there are
// (WP-1569). A new high or critical signal calls another round at any round
// index. Medium signals are counted: after the change's k-th review round
// they must number 1 at k = 1, else 2^(k-1) (2, 4, 8, ...). Mediums that
// fall short fall through to the scores as before; when nothing else calls
// they end the round as weighed, not enough. d.index is 1-based: the round
// being decided is the index-th, which is len(earlier)+1.
func TestAgainPolicyWeighs(t *testing.T) {
	of := func(severity string, n int) []againFinding {
		var fs []againFinding
		for i := range n {
			fs = append(fs, policyFinding(int64(i+1), severity, "fixed", ""))
		}
		return fs
	}
	mixed := append(of("high", 1), policyFinding(2, "medium", "fixed", ""))
	base := againFacts{tier: StakesElevated, trusted: true, probed: true, probeYield: againYieldRead{p: 0.5}, reviewYield: againYieldRead{p: 0.5, n: 50}}
	grows := func(p *againPolicy) { p.needBase, p.needGrowth = 3, 3 }
	normal := func(f *againFacts) { f.tier = StakesNormal }
	unprobed := func(f *againFacts) { f.probed = false }
	untrusted := func(f *againFacts) { f.trusted = false }
	low := []againFinding{policyFinding(1, "low", "fixed", "")}
	for _, tc := range []struct {
		name                  string
		k                     int
		findings              []againFinding
		facts                 func(*againFacts)
		policy                func(*againPolicy)
		severity              string
		calls, probe          bool
		arm                   string
		need, weight, serious int
	}{
		{name: "round 1, one medium", k: 1, findings: of("medium", 1), calls: true, need: 1, weight: 1},
		{name: "round 2, one medium: not by signal, weighed", k: 2, findings: of("medium", 1), arm: AgainWeighed, need: 2, weight: 1},
		{name: "round 2, two mediums", k: 2, findings: of("medium", 2), calls: true, need: 2, weight: 2},
		{name: "round 3, three mediums: weighed", k: 3, findings: of("medium", 3), arm: AgainWeighed, need: 4, weight: 3},
		{name: "round 3, four mediums", k: 3, findings: of("medium", 4), calls: true, need: 4, weight: 4},
		{name: "round 4, seven mediums: weighed", k: 4, findings: of("medium", 7), arm: AgainWeighed, need: 8, weight: 7},
		{name: "round 4, eight mediums", k: 4, findings: of("medium", 8), calls: true, need: 8, weight: 8},
		{name: "round 5, ten mediums: under 16, weighed", k: 5, findings: of("medium", 10), arm: AgainWeighed, need: 16, weight: 10},
		{name: "round 2, one high", k: 2, findings: of("high", 1), calls: true, need: 2, serious: 1},
		{name: "round 3, one high", k: 3, findings: of("high", 1), calls: true, need: 4, serious: 1},
		{name: "round 5, one high", k: 5, findings: of("high", 1), calls: true, need: 16, serious: 1},
		{name: "round 4, a high and a medium", k: 4, findings: mixed, calls: true, need: 8, weight: 1, serious: 1},
		{name: "a critical at round 6", k: 6, findings: of("critical", 1), calls: true, need: 32, serious: 1},
		{name: "a critical at round 9", k: 9, findings: of("critical", 1), calls: true, need: 256, serious: 1},
		{name: "unchecked at a late round", k: 7, calls: true, need: 64, facts: func(f *againFacts) { f.passed = true },
			findings: []againFinding{policyFinding(1, "high", "rejected", "")}},
		{name: "round 2, a low the model calls serious: the scores call", k: 2, findings: low, severity: "serious", calls: true, need: 2},
		{name: "round 4, the same low, an untrusted reviewer", k: 4, findings: low, severity: "serious", arm: AgainUntrusted, need: 8, facts: untrusted},
		{name: "round 2, one short medium the model calls serious: the scores call", k: 2, findings: of("medium", 1), severity: "serious", calls: true, need: 2, weight: 1},
		{name: "round 3, three mediums the model calls serious: the scores call", k: 3, findings: of("medium", 3), severity: "serious", calls: true, need: 4, weight: 3},
		{name: "round 2, one medium, a probe due", k: 2, findings: of("medium", 1), probe: true, need: 2, weight: 1, facts: unprobed},
		{name: "round 2, one medium, the probe spent", k: 2, findings: of("medium", 1), arm: AgainWeighed, need: 2, weight: 1},
		{name: "normal stakes: mediums weigh nothing", k: 1, findings: of("medium", 3), arm: AgainEnough, need: 1, facts: normal},
		{name: "normal stakes: a high at round 3", k: 3, findings: of("high", 1), calls: true, need: 4, serious: 1, facts: normal},
		{name: "a base and growth of 3: two mediums at round 1", k: 1, findings: of("medium", 2), arm: AgainWeighed, need: 3, weight: 2, policy: grows},
		{name: "a base and growth of 3: three mediums at round 1", k: 1, findings: of("medium", 3), calls: true, need: 3, weight: 3, policy: grows},
		{name: "a base and growth of 3: eight mediums at round 2", k: 2, findings: of("medium", 8), arm: AgainWeighed, need: 9, weight: 8, policy: grows},
		{name: "a base and growth of 3: a high at round 2", k: 2, findings: of("high", 1), calls: true, need: 9, serious: 1, policy: grows},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var earlier []againFinding
			for i := 1; i < tc.k; i++ {
				earlier = append(earlier, againFinding{id: int64(100 + i), title: fmt.Sprintf("earlier %d", i), severity: "high", state: "fixed"})
			}
			facts := base
			if tc.facts != nil {
				tc.facts(&facts)
			}
			p := defaultAgainPolicy()
			if tc.policy != nil {
				tc.policy(&p)
			}
			for _, f := range tc.findings {
				if f.state == "fixed" {
					facts.fixed++
				}
			}
			ans := policyAnswers(len(tc.findings), cmp(tc.severity, "minor"), "complete", nil)
			d := againDecision{audit: 1, index: len(earlier) + 1, yieldP: -1}
			probe, err := p.settle(&d, tc.findings, earlier, ans, true, false, facts)
			if err != nil {
				t.Fatal(err)
			}
			if called := d.arm == ""; called != (tc.calls || tc.probe) || probe != tc.probe || d.need != tc.need || d.weight != tc.weight || d.serious != tc.serious ||
				!tc.calls && !tc.probe && d.arm != cmp(tc.arm, AgainEnough) {
				t.Fatalf("arm %q probe %v need %d weight %d serious %d, want calls %v probe %v arm %q need %d weight %d serious %d",
					d.arm, probe, d.need, d.weight, d.serious, tc.calls, tc.probe, tc.arm, tc.need, tc.weight, tc.serious)
			}
		})
	}
}
