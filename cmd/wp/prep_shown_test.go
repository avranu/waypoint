package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A compact prep prints three terms; only those are told to the server as
// shown, under the task's project, and a person at a terminal records none.
// What is recorded is what the brief printed, after its budget: a prep it
// dropped records nothing, one it clipped records the terms left, and only
// the agent that took the task marks the prep itself shown (audit 5289.1).
func TestPrepRecordsOnlyThePrintedTermsAsShown(t *testing.T) {
	var bodies, marks []string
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
		if strings.HasSuffix(r.URL.Path, "/prep") {
			marks = append(marks, r.Method+" "+r.URL.RequestURI())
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
	reset := func() { bodies, marks = nil, nil }

	t.Setenv("WAYPOINT_AGENT", "anthropic/claude-code")
	out := renderPrepNotes(p, nil, 4000, true)
	if strings.Contains(out, "D: d") || !strings.Contains(out, "C: c") {
		t.Fatalf("compact prep printed the wrong terms:\n%s", out)
	}
	c.notePrepShown("WP-12", p, out, true, false)
	if len(bodies) != 1 || bodies[0] != "prep glossary:A@WP,glossary:B@WP,glossary:C@WP" {
		t.Errorf("recorded %q, want the three printed terms", bodies)
	}
	if len(marks) != 0 {
		t.Errorf("a brief of a task not taken here marked the prep shown: %q", marks)
	}
	reset()
	c.notePrepShown("WP-12", p, renderPrepNotes(p, nil, 4000, false), false, true)
	if len(bodies) != 1 || !strings.HasSuffix(bodies[0], "glossary:E@WP") {
		t.Errorf("full prep recorded %q, want all five", bodies)
	}
	if len(marks) != 1 || marks[0] != "GET /api/v1/issues/WP-12/prep?shown=1" {
		t.Errorf("the agent that took the task marked %q, want one GET with shown=1", marks)
	}

	// The brief's budget cut the text after B: C was not printed.
	reset()
	clipped := out[:strings.Index(out, "\n    C: ")] + " …\n"
	c.notePrepShown("WP-12", p, clipped, true, true)
	if len(bodies) != 1 || bodies[0] != "prep glossary:A@WP,glossary:B@WP" {
		t.Errorf("a clipped prep recorded %q, want only the terms left in it", bodies)
	}
	if len(marks) != 1 {
		t.Errorf("a clipped prep marked %q, want it marked shown once", marks)
	}
	// The budget dropped the prep, or left only its opening line.
	for _, printed := range []string{"", out[:strings.Index(out, "\n")] + " …\n"} {
		reset()
		c.notePrepShown("WP-12", p, printed, true, true)
		if len(bodies) != 0 || len(marks) != 0 {
			t.Errorf("a prep printed as %q recorded %q and marked %q, want nothing", printed, bodies, marks)
		}
	}

	reset()
	t.Setenv("WAYPOINT_AGENT", "none")
	c.notePrepShown("WP-12", p, out, true, false)
	if len(bodies) != 0 {
		t.Errorf("a person at a terminal recorded %q", bodies)
	}
}
