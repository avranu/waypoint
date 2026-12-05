package core

import (
	"testing"
	"time"
)

// Direct tests of the WP-2122 conservative repeat matcher and the WP-2121 cap
// counter's helpers (Audit #2864.11), and of humanArmedAfter's boundary
// (Audit #2864.15).

func TestNormalizeFindingPath(t *testing.T) {
	for in, want := range map[string]string{
		"internal/a.go":        "internal/a.go",
		"./internal/a.go":      "internal/a.go",
		"/internal/a.go":       "internal/a.go",
		"././/internal/a.go":   "internal/a.go",
		"internal\\core\\a.go": "internal/core/a.go",
		".\\internal\\a.go":    "internal/a.go",
		"  internal/a.go \n":   "internal/a.go",
		"":                     "",
	} {
		if got := normalizeFindingPath(in); got != want {
			t.Errorf("normalizeFindingPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormFindingTitle(t *testing.T) {
	for in, want := range map[string]string{
		"Nil deref in Foo":            "nil deref in foo",
		"[12.3] Nil deref in Foo":     "nil deref in foo",
		"  [1.2]  nil  DEREF -- foo!": "nil deref foo",
		"Ünïcode Straße (ß) überall":  "ünïcode straße ß überall",
		"数据 竞争 in 缓存":                 "数据 竞争 in 缓存",
		"---":                         "",
		"v2 API: 3 retries":           "v2 api 3 retries",
	} {
		if got := normFindingTitle(in); got != want {
			t.Errorf("normFindingTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMatchConservativeRepeat(t *testing.T) {
	earlierRejected := againFinding{id: 10, path: "internal/a.go", title: "[1.1] Nil deref in Foo", severity: "high", state: "rejected", verified: true}
	earlierUnverified := againFinding{id: 11, path: "internal/a.go", title: "Nil deref in Foo", severity: "high", state: "rejected"}
	earlierFiled := againFinding{id: 12, path: "internal/b.go", title: "Slow query", severity: "medium", state: "confirmed", filed: true}
	earlierOpen := againFinding{id: 13, path: "internal/c.go", title: "Leak", severity: "medium", state: "open"}
	earlier := []againFinding{earlierUnverified, earlierRejected, earlierFiled, earlierOpen}

	for _, c := range []struct {
		name string
		f    againFinding
		want int64
	}{
		{"rejected, ./ path and ref differ", againFinding{path: "./internal/a.go", title: "[2.4] nil deref in foo!", severity: "high", state: "rejected"}, 10},
		{"rejected, backslash path", againFinding{path: "internal\\a.go", title: "Nil deref in Foo", severity: "medium", state: "rejected"}, 10},
		{"rejected but escalated severity", againFinding{path: "internal/a.go", title: "Nil deref in Foo", severity: "critical", state: "rejected"}, 0},
		{"fixed never matches", againFinding{path: "internal/a.go", title: "Nil deref in Foo", severity: "high", state: "fixed"}, 0},
		{"open never matches", againFinding{path: "internal/c.go", title: "Leak", severity: "medium", state: "open"}, 0},
		{"filed matches filed", againFinding{path: "/internal/b.go", title: "Slow  query", severity: "low", state: "confirmed", filed: true}, 12},
		{"filed does not match a rejection", againFinding{path: "internal/a.go", title: "Nil deref in Foo", severity: "high", state: "confirmed", filed: true}, 0},
		{"rejected does not match filed", againFinding{path: "internal/b.go", title: "Slow query", severity: "medium", state: "rejected"}, 0},
		{"other path", againFinding{path: "internal/z.go", title: "Nil deref in Foo", severity: "high", state: "rejected"}, 0},
		{"empty title", againFinding{path: "internal/a.go", title: "!!", severity: "high", state: "rejected"}, 0},
	} {
		if got := matchConservativeRepeat(c.f, earlier); got != c.want {
			t.Errorf("%s: matchConservativeRepeat = %d, want %d", c.name, got, c.want)
		}
	}
	if got := matchConservativeRepeat(againFinding{path: "internal/a.go", title: "Nil deref in Foo", severity: "high", state: "rejected"}, []againFinding{earlierUnverified}); got != 0 {
		t.Errorf("unverified earlier rejection matched: %d", got)
	}
	if got := matchConservativeRepeat(againFinding{path: "internal/a.go", title: "x", state: "rejected"}, nil); got != 0 {
		t.Errorf("no earlier findings matched: %d", got)
	}
}

func TestCapBlockingCount(t *testing.T) {
	findings := []againFinding{
		{audit: 5, severity: "critical", state: "open"},
		{audit: 5, severity: "high", state: "fixed"},
		{audit: 5, severity: "high", state: "confirmed"},
		{audit: 5, severity: "medium", state: "open"},                        // not serious
		{audit: 5, severity: "high", state: "open", verdict: VerdictRefuted}, // refuted
		{audit: 5, severity: "high", state: "rejected"},                      // this round's rejection
		{audit: 4, severity: "critical", state: "rejected"},                  // a check disagreement
		{audit: 5, severity: "low", state: "rejected"},                       // not serious
	}
	if got := capBlockingCount(findings, 5, false); got != 4 {
		t.Errorf("check not passed: capBlockingCount = %d, want 4", got)
	}
	if got := capBlockingCount(findings, 5, true); got != 5 {
		t.Errorf("check passed: capBlockingCount = %d, want 5", got)
	}
	if got := capBlockingCount(nil, 5, true); got != 0 {
		t.Errorf("no findings: capBlockingCount = %d", got)
	}
}

func TestHumanArmedAfterBoundary(t *testing.T) {
	at := time.UnixMilli(1_700_000_000_000)
	pr := &PullRequest{ArmedAt: &at}
	if !humanArmedAfter(pr, at.UnixMilli()) {
		t.Error("an arm exactly at the decision instant must count as after it")
	}
	if humanArmedAfter(pr, at.UnixMilli()+1) {
		t.Error("an arm 1ms before the decision instant counted as after it")
	}
	if !humanArmedAfter(pr, at.UnixMilli()-1) {
		t.Error("an arm 1ms after the decision instant did not count")
	}
	if humanArmedAfter(pr, 0) {
		t.Error("no recorded block (afterMS 0) counted as a human arm after it")
	}
	agent := &PullRequest{ArmedAt: &at, ArmedAgent: "claude"}
	if humanArmedAfter(agent, at.UnixMilli()) {
		t.Error("an agent's arm counted as a person's")
	}
	label := &PullRequest{ArmedAt: &at, ArmedLabel: true}
	if humanArmedAfter(label, at.UnixMilli()) {
		t.Error("a label arm counted as a person's")
	}
}
