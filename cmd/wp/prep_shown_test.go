package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/codeindex"
)

// A compact prep prints three terms; only those are told to the server as
// shown, under the task's project, and a person at a terminal records none.
// What is recorded is what actually fit within the prep's budget: dropped
// terms (or terms whose definitions do not fit) are neither printed as stubs
// nor recorded (audits 5289.1, 5320.1).
func TestPrepRecordsOnlyThePrintedTermsAsShown(t *testing.T) {
	var bodies []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/knowledge/shown" {
			var in struct {
				Via   string      `json:"via"`
				Items []shownItem `json:"items"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			var refs []string
			for _, it := range in.Items {
				refs = append(refs, it.Type+":"+it.Ref+"@"+it.Project)
			}
			bodies = append(bodies, in.Via+" "+strings.Join(refs, ","))
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer ts.Close()
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", ts.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_x")
	c, _ := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	var n prepNotes
	if err := json.Unmarshal([]byte(`{"files": [{"path": "core/merge.go", "why": "the gate"}], "terms": [
		{"term": "A", "definition": "a", "why": "w"}, {"term": "B", "definition": "b", "why": "w"},
		{"term": "C", "definition": "c", "why": "w"}, {"term": "D", "definition": "d", "why": "w"}, {"term": "E", "definition": "e", "why": "w"}]}`), &n); err != nil {
		t.Fatal(err)
	}
	p := &prepView{State: "ready", Notes: &n}
	renderAndNote := func(view *prepView, budget int, compact bool) string {
		bodies = nil
		out, shown := renderPrepNotesWithShown(view, nil, "WP", budget, compact)
		c.noteShown("prep", shown)
		return out
	}

	t.Setenv("WAYPOINT_AGENT", "anthropic/claude-code")
	out := renderAndNote(p, 4000, true)
	if strings.Contains(out, "D: d") || !strings.Contains(out, "C: c") {
		t.Fatalf("compact prep printed the wrong terms:\n%s", out)
	}
	if len(bodies) != 1 || bodies[0] != "prep glossary:A@WP,glossary:B@WP,glossary:C@WP" {
		t.Errorf("recorded %q, want the three printed terms", bodies)
	}
	renderAndNote(p, 4000, false)
	if len(bodies) != 1 || !strings.HasSuffix(bodies[0], "glossary:E@WP") {
		t.Errorf("full prep recorded %q, want all five", bodies)
	}

	// Budget sized right after B drops C cleanly and records only A and B.
	budgetAB := codeindex.Tokens(out[:strings.Index(out, "\n    C: ")+1])
	outAB := renderAndNote(p, budgetAB, true)
	if codeindex.Tokens(outAB) > budgetAB {
		t.Fatalf("budget %d overrun: got %d\n%s", budgetAB, codeindex.Tokens(outAB), outAB)
	}
	if strings.Contains(outAB, "C: c") || !strings.Contains(outAB, "B: b") {
		t.Fatalf("expected A and B without C:\n%s", outAB)
	}
	if len(bodies) != 1 || bodies[0] != "prep glossary:A@WP,glossary:B@WP" {
		t.Errorf("tight budget recorded %q, want only A and B", bodies)
	}

	// Tiny budgets that cannot fit any items emit nothing and record nothing.
	for _, tiny := range []int{0, 3, 10, 18} {
		outTiny := renderAndNote(p, tiny, true)
		if outTiny != "" {
			t.Errorf("budget %d emitted %q, want empty", tiny, outTiny)
		}
		if len(bodies) != 0 {
			t.Errorf("budget %d recorded %q, want nothing", tiny, bodies)
		}
	}

	// Regression for 5320.1: a tight budget landing where a term's definition
	// would be truncated must neither print a "Term: …" stub nor record it.
	var gateNotes prepNotes
	if err := json.Unmarshal([]byte(`{"files": [{"path": "core/merge.go", "why": "the merge gate"}], "terms": [
		{"term": "Gate", "definition": "configuration value that holds a merge", "why": "named in the task"}]}`), &gateNotes); err != nil {
		t.Fatal(err)
	}
	gatePrep := &prepView{State: "ready", Notes: &gateNotes}
	for budget := 0; budget <= 80; budget++ {
		for _, compact := range []bool{true, false} {
			got, shown := renderPrepNotesWithShown(gatePrep, nil, "WP", budget, compact)
			if tok := codeindex.Tokens(got); tok > budget {
				t.Fatalf("budget=%d compact=%v overrun: %d > %d\n%s", budget, compact, tok, budget, got)
			}
			if strings.Contains(got, "Gate: …") {
				t.Fatalf("budget=%d compact=%v emitted truncated term stub:\n%s", budget, compact, got)
			}
			if strings.Contains(got, "Terms (wp define TERM):") && len(shown) == 0 {
				t.Fatalf("budget=%d compact=%v emitted orphan terms header:\n%s", budget, compact, got)
			}
			for _, it := range shown {
				wantLine := "    Gate: configuration value that holds a merge"
				if !strings.Contains(got, wantLine) {
					t.Fatalf("budget=%d compact=%v recorded %+v without printing its definition:\n%s", budget, compact, it, got)
				}
			}
		}
	}

	t.Setenv("WAYPOINT_AGENT", "none")
	renderAndNote(p, 4000, true)
	if len(bodies) != 0 {
		t.Errorf("a person at a terminal recorded %q", bodies)
	}
}

// Non-compact prep notes with resolved index symbols never exceed their token
// budget, including when symbol bodies do not fit and a "more" hint is added.
func TestRenderPrepNotesWithResolvedSymbolsStrictBudget(t *testing.T) {
	_, ix := prepRepo(t)
	var n prepNotes
	if err := json.Unmarshal([]byte(`{
		"symbols": [{"path": "merge.go", "name": "Service.MergeReady", "why": "decides whether a PR may merge"}],
		"files": [{"path": "merge.go", "why": "the merge gate"}],
		"terms": [{"term": "Gate", "definition": "what holds a merge", "why": "named in task"}]
	}`), &n); err != nil {
		t.Fatal(err)
	}
	p := &prepView{State: "ready", Model: "LLM gateway · muse-spark", Notes: &n}
	sawMore := false
	for budget := 0; budget <= 180; budget++ {
		out, shown := renderPrepNotesWithShown(p, ix, "WP", budget, false)
		if got := codeindex.Tokens(out); got > budget {
			t.Fatalf("budget %d overrun: got %d tokens\n%s", budget, got, out)
		}
		if strings.Contains(out, "… more: wp code show merge.go:Service.MergeReady") {
			sawMore = true
		}
		if len(shown) > 0 && !strings.Contains(out, "    Gate: what holds a merge") {
			t.Fatalf("budget %d recorded %+v without printing full definition:\n%s", budget, shown, out)
		}
	}
	if !sawMore {
		t.Fatalf("expected at least one budget to exercise the non-compact symbol '… more:' path")
	}
}
