package core

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
)

// resolveBodyScores gives the same first k as scoring every body, while
// reading bodies only for rows that can still reach the first k (3091.3).
func TestResolveBodyScoresMatchesFullScoring(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for trial := range 200 {
		n := 1 + rng.Intn(400)
		k := 1 + rng.Intn(40)
		maxBody := float64(rng.Intn(80))
		rows := make([]bodyRanked, n)
		bonus := map[int64]float64{}
		for i := range rows {
			lo := float64(rng.Intn(6)) * 100 * rng.Float64()
			b := 0.0
			if maxBody > 0 && rng.Intn(3) == 0 {
				b = float64(rng.Intn(int(maxBody) + 1))
			}
			id := int64(i + 1)
			bonus[id] = b
			rows[i] = bodyRanked{id: id, lo: lo, hi: lo + maxBody, updated: int64(rng.Intn(5))}
		}
		want := make([]bodyRanked, n)
		copy(want, rows)
		for i := range want {
			want[i].score = want[i].lo + bonus[want[i].id]
		}
		reads := 0
		load := func(ids []int64) (map[int64]string, error) {
			reads += len(ids)
			out := map[int64]string{}
			for _, id := range ids {
				out[id] = fmt.Sprint(bonus[id])
			}
			return out, nil
		}
		if err := resolveBodyScores(rows, k, load, func(i int, body string) float64 {
			var b float64
			fmt.Sscan(body, &b)
			return rows[i].lo + b
		}); err != nil {
			t.Fatal(err)
		}
		order := func(l []bodyRanked) []int64 {
			slices.SortStableFunc(l, func(a, b bodyRanked) int {
				switch {
				case a.score != b.score:
					if a.score > b.score {
						return -1
					}
					return 1
				case a.updated != b.updated:
					return int(b.updated - a.updated)
				}
				return int(a.id - b.id)
			})
			ids := make([]int64, 0, k)
			for _, r := range l[:min(k, len(l))] {
				ids = append(ids, r.id)
			}
			return ids
		}
		if got, exp := order(rows), order(want); !slices.Equal(got, exp) {
			t.Fatalf("trial %d (n=%d k=%d maxBody=%v): first k %v, want %v", trial, n, k, maxBody, got, exp)
		}
		if reads > n {
			t.Fatalf("trial %d: read %d bodies for %d rows", trial, reads, n)
		}
	}

	// Title scores that settle the page leave the other bodies unread.
	rows := make([]bodyRanked, 3000)
	for i := range rows {
		lo := 10.0
		if i < 20 {
			lo = 500
		}
		rows[i] = bodyRanked{id: int64(i + 1), lo: lo, hi: lo + 60}
	}
	reads := 0
	if err := resolveBodyScores(rows, 20, func(ids []int64) (map[int64]string, error) {
		reads += len(ids)
		return map[int64]string{}, nil
	}, func(i int, _ string) float64 { return rows[i].lo }); err != nil {
		t.Fatal(err)
	}
	if reads > 20 {
		t.Errorf("read %d bodies for a page settled by 20 title matches", reads)
	}
}

// Exclusions past 200 ids still go into SQL, so excluded rows cannot fill the
// candidate window and starve the picker (c8383, 3091.4).
func TestSuggestExcludesManyRelatedInSQL(t *testing.T) {
	e := newEnv(t)
	proj := e.project(e.admin, "Alpha", "kanban")
	other := e.issue(e.admin, IssueInput{Project: proj.Key, Title: "Older unrelated task"})
	src := e.issue(e.admin, IssueInput{Project: proj.Key, Title: "Source task"})
	// Bulk-seed 520 related issues + relations in a single SQLite write tx
	// rather than 1,040 serial CreateIssue/AddRelation transactions (WP-2308).
	var statusID int64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT status_id FROM issues WHERE id = ?`, src.ID).Scan(&statusID); err != nil {
		t.Fatal(err)
	}
	tx, err := e.s.db.W.BeginTx(e.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	insIssue, err := tx.PrepareContext(e.ctx, `INSERT INTO issues(project_id, number, type, title, description, status_id, priority, reporter_id, rank, created_at, updated_at)
		VALUES (?, ?, 'task', ?, '', ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer insIssue.Close()
	insRel, err := tx.PrepareContext(e.ctx, `INSERT INTO issue_relations(source_id, target_id, kind, created_at) VALUES (?, ?, 'relates', ?)`)
	if err != nil {
		t.Fatal(err)
	}
	defer insRel.Close()
	now := e.s.nowMS()
	for i := range 520 {
		num := 3 + i
		res, err := insIssue.ExecContext(e.ctx, proj.ID, num, fmt.Sprintf("Related task %d", i), statusID, 0, e.admin.ID(), float64(num), now, now)
		if err != nil {
			t.Fatal(err)
		}
		relID, _ := res.LastInsertId()
		if _, err := insRel.ExecContext(e.ctx, src.ID, relID, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(e.ctx, `UPDATE projects SET next_number = 523 WHERE id = ?`, proj.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	res, err := e.s.Suggest(e.ctx, e.admin, SuggestRequest{
		Context: SuggestContext{Mode: "relation", Project: proj.Key, SourceIssue: src.Key, RelationKind: "relates"},
		Options: SuggestOptions{Limit: 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, it := range res.Items {
		keys = append(keys, it.Key)
	}
	if !slices.Contains(keys, other.Key) {
		t.Errorf("suggestions %v miss %s behind 520 already-related tasks", keys, other.Key)
	}
}

// Pages, design notes and glossary entries found in several projects are
// ranked together, not project by project (3091.2).
func TestSearchAllRanksAcrossProjects(t *testing.T) {
	e := newEnv(t)
	a := e.project(e.admin, "Alpha", "kanban")
	b := e.project(e.admin, "Beta", "kanban")
	cat := "note"
	weakTitle, weakBody := "Release checklist", "Mentions zebracorn once in passing."
	strongTitle, strongBody := "Zebracorn", "All about it."
	weak, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Title: &weakTitle, Body: &weakBody, Category: &cat, Project: Some(a.Key)})
	if err != nil {
		t.Fatal(err)
	}
	strong, err := e.s.CreatePage(e.ctx, e.admin, PageInput{Title: &strongTitle, Body: &strongBody, Category: &cat, Project: Some(b.Key)})
	if err != nil {
		t.Fatal(err)
	}
	dn := "decision"
	weakD, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &weakTitle, Kind: &dn, Body: &weakBody, Project: &a.Key})
	if err != nil {
		t.Fatal(err)
	}
	strongD, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{Title: &strongTitle, Kind: &dn, Body: &strongBody, Project: &b.Key})
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.s.SearchAll(e.ctx, e.admin, AllQuery{Text: "zebracorn", Projects: []string{a.Key, b.Key}, Kinds: []string{KPage, KDesign}, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{KPage: strong.ID, KDesign: strongD.ID}
	weakIDs := map[string]int64{KPage: weak.ID, KDesign: weakD.ID}
	for _, g := range res.Groups {
		w, ok := want[g.Kind]
		if !ok {
			continue
		}
		delete(want, g.Kind)
		if len(g.Hits) != 1 || g.Hits[0].ID != w {
			t.Errorf("%s group = %+v, want the exact-title hit %d before body hit %d", g.Kind, g.Hits, w, weakIDs[g.Kind])
		}
	}
	if len(want) != 0 {
		t.Errorf("groups missing: %v", want)
	}
}
