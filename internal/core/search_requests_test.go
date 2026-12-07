package core

import (
	"fmt"
	"testing"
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
