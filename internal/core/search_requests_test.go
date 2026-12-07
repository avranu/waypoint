package core

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

// Request search ranks the first matches after the exact in-Go evaluation,
// so rows the SQL narrowing cannot rule out do not crowd older true matches
// out of the window (c8379, c8380, c8384, 3091.1).
func TestSearchRequestsWindowKeepsTrueMatches(t *testing.T) {
	r := newReqEnv(t)
	both := r.ask(RequestInput{Kind: RequestAction, Title: "Deploy and rollback plan"})
	orNot := r.ask(RequestInput{Kind: RequestAction, Title: "Quarry upgrade notes"})
	literal := r.ask(RequestInput{Kind: RequestAction, Title: "Redirect A -> B flow"})
	seed := r.ask(RequestInput{Kind: RequestAction, Title: "Deploy draft number 0"})
	for i := 1; i <= requestSearchCap+5; i++ {
		// Copies of a newer request, past the open-request cap CreateRequest keeps.
		if _, err := r.s.db.W.ExecContext(r.ctx, `INSERT INTO requests(project_id, number, user_id, kind, title, state, created_at, updated_at)
			SELECT project_id, number + ?, user_id, kind, ?, 'dismissed', created_at, updated_at FROM requests WHERE id = ?`,
			i, fmt.Sprintf("Deploy draft number %d", i), seed.ID); err != nil {
			t.Fatal(err)
		}
	}
	has := func(q string, id int64) bool {
		t.Helper()
		g, err := r.s.searchRequestsFor(r.ctx, r.admin, q, nil, 1000)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		for _, h := range g.Hits {
			if h.ID == id {
				return true
			}
		}
		return false
	}
	if !has("deploy rollback", both.ID) {
		t.Error("deploy rollback: older request with both words is missing")
	}
	if !has("-draft", both.ID) {
		t.Error("-draft: older request without draft is missing")
	}
	if !has("zzzunused OR NOT draft", orNot.ID) {
		t.Error("OR NOT: request matching only the NOT branch is missing")
	}
	if !has(`zzzunused OR "->"`, literal.ID) {
		t.Error(`OR "->": request matching only the literal term is missing`)
	}
}

// c8396: Request search finds rows whose U+0130 ('İ') or U+212A ('K') folds
// onto ASCII 'i'/'k' in Go when searching with either ASCII or Unicode form.
func TestSearchRequestsUnicodeCaseFold(t *testing.T) {
	r := newReqEnv(t)
	istanbul := r.ask(RequestInput{Kind: RequestAction, Title: "İstanbul migration plan"})
	kelvin := r.ask(RequestInput{Kind: RequestAction, Title: "Kelvin sensor calibration"})
	has := func(q string, id int64) bool {
		t.Helper()
		g, err := r.s.searchRequestsFor(r.ctx, r.admin, q, nil, 100)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		for _, h := range g.Hits {
			if h.ID == id {
				return true
			}
		}
		return false
	}
	for _, q := range []string{"istanbul", "İstanbul"} {
		if !has(q, istanbul.ID) {
			t.Errorf("c8396: searchRequestsFor(%q) missed %q", q, istanbul.Title)
		}
	}
	for _, q := range []string{"kelvin", "Kelvin"} {
		if !has(q, kelvin.ID) {
			t.Errorf("c8396: searchRequestsFor(%q) missed %q", q, kelvin.Title)
		}
	}
}

// c8525: Non-FTS request snippet highlighting must map case-folded matches
// back to valid UTF-8 byte offsets in the original string so ToLower byte
// length changes (e.g. U+212A 'K' 3B->1B, U+0130 'İ' 2B->1B, U+023A 'Ⱥ' 2B->3B)
// never panic or corrupt UTF-8.
func TestSearchRequestsSnippetUnicodeFoldOffsets(t *testing.T) {
	r := newReqEnv(t)
	asciiK := r.ask(RequestInput{Kind: RequestAction, Title: "end k"})
	asciiTask := r.ask(RequestInput{Kind: RequestAction, Title: "task"})
	kelvin := r.ask(RequestInput{Kind: RequestAction, Title: "Kelvin"})
	dotI := r.ask(RequestInput{Kind: RequestAction, Title: "İstanbul ok"})
	growA := r.ask(RequestInput{Kind: RequestAction, Title: "Ⱥ ok"})

	cases := []struct {
		query  string
		wantID int64
		marked string
	}{
		// 3-byte Kelvin sign U+212A matching 1-byte ASCII 'k' at the very end of "end k".
		{"K", asciiK.ID, MarkStart + "k" + MarkEnd},
		// Multi-char query containing U+212A (6 bytes) matching 4-byte ASCII "task".
		{"tasK", asciiTask.ID, MarkStart + "task" + MarkEnd},
		// ASCII "kelvin" matching 3-byte 'K' in "Kelvin".
		{"kelvin", kelvin.ID, MarkStart + "Kelvin" + MarkEnd},
		// 2B->1B prefix ('İ' -> 'i') before "ok": snippet must highlight exact "ok".
		{"ok", dotI.ID, MarkStart + "ok" + MarkEnd},
		// 2B->3B prefix ('Ⱥ' -> 'ⱥ') before "ok": snippet must highlight exact "ok".
		{"ok", growA.ID, MarkStart + "ok" + MarkEnd},
	}
	for _, tc := range cases {
		g, err := r.s.searchRequestsFor(r.ctx, r.admin, tc.query, nil, 100)
		if err != nil {
			t.Fatalf("searchRequestsFor(%q): %v", tc.query, err)
		}
		var hit *SearchHit
		for i := range g.Hits {
			if g.Hits[i].ID == tc.wantID {
				hit = &g.Hits[i]
				break
			}
		}
		if hit == nil {
			t.Fatalf("c8525: searchRequestsFor(%q) missed request %d (got %+v)", tc.query, tc.wantID, g.Hits)
		}
		if !utf8.ValidString(hit.Snippet) {
			t.Errorf("c8525: searchRequestsFor(%q) produced invalid UTF-8 snippet %q", tc.query, hit.Snippet)
		}
		if !strings.Contains(hit.Snippet, tc.marked) {
			t.Errorf("c8525: searchRequestsFor(%q) snippet = %q, want substring %q", tc.query, hit.Snippet, tc.marked)
		}
	}
}
