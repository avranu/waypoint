package numbering

import (
	"reflect"
	"strconv"
	"testing"
)

const mig = "internal/db/migrations/"

func mf(names ...string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = mig + n
	}
	return out
}

func rpr(id int64, number, place int, adds ...string) PR {
	return PR{ID: id, Number: number, Place: place, Adds: mf(adds...)}
}

// moveStrings is each move as "PR:from>to".
func moveStrings(ms []Move) []string {
	var out []string
	for _, m := range ms {
		out = append(out, strconv.FormatInt(m.PR, 10)+":"+m.From[len(mig):]+">"+m.To[len(mig):])
	}
	return out
}

func TestPlanRenumber(t *testing.T) {
	base := mf("0001_a.sql", "0002_b.sql", "0003_c.sql")
	for _, tc := range []struct {
		name string
		base []string
		prs  []PR
		want []string
	}{
		{"nothing clashes", base, []PR{rpr(1, 10, -1, "0004_x.sql"), rpr(2, 11, -1, "0005_y.sql")}, nil},
		{"two open pull requests share a number: the later one moves", base,
			[]PR{rpr(1, 10, -1, "0004_x.sql"), rpr(2, 11, -1, "0004_y.sql")},
			[]string{"2:0004_y.sql>0005_y.sql"}},
		{"overtaken by the base: it moves above everything open, nobody else moves", mf("0001_a.sql", "0002_b.sql", "0003_c.sql", "0004_d.sql"),
			[]PR{rpr(1, 10, -1, "0004_x.sql"), rpr(2, 11, -1, "0007_y.sql")},
			[]string{"1:0004_x.sql>0008_x.sql"}},
		{"line member lower than one ahead of it", base,
			[]PR{rpr(1, 10, 1, "0004_x.sql"), rpr(2, 11, 0, "0006_y.sql")},
			[]string{"1:0004_x.sql>0007_x.sql"}},
		{"a pull request outside the line may be lower than a line member", base,
			[]PR{rpr(1, 10, 0, "0006_x.sql"), rpr(2, 11, -1, "0004_y.sql")}, nil},
		{"the line goes before the rest whatever the numbers", base,
			[]PR{rpr(1, 10, -1, "0004_x.sql"), rpr(2, 11, 0, "0004_y.sql")},
			[]string{"1:0004_x.sql>0005_x.sql"}},
		{"two files, only the first clashes: both move in order", base,
			[]PR{rpr(1, 10, -1, "0003_x.sql", "0004_y.sql")},
			[]string{"1:0003_x.sql>0005_x.sql", "1:0004_y.sql>0006_y.sql"}},
		{"two files, only the second clashes: only it and what follows move", base,
			[]PR{rpr(1, 10, -1, "0005_q.sql"), rpr(2, 11, -1, "0004_x.sql", "0005_y.sql")},
			[]string{"2:0005_y.sql>0006_y.sql"}},
		{"names not starting with digits are ignored", base,
			[]PR{rpr(1, 10, -1, "README.md", "x1_a.sql", "0004_x.sql"), rpr(2, 11, -1, "notes.sql", "0004_y.sql")},
			[]string{"2:0004_y.sql>0005_y.sql"}},
		{"two files with one number in one pull request are left alone", base,
			[]PR{rpr(1, 10, -1, "0004_x.sql", "0004_y.sql")}, nil},
		{"two files with one number break another clause: both move", base,
			[]PR{rpr(1, 10, -1, "0002_x.sql", "0002_y.sql")},
			[]string{"1:0002_x.sql>0004_x.sql", "1:0002_y.sql>0005_y.sql"}},
		{"width is kept", mf("0189_a.sql", "0190_b.sql"),
			[]PR{rpr(1, 10, -1, "0189_x.sql")}, []string{"1:0189_x.sql>0191_x.sql"}},
		{"a number that outgrows its width is not renamed", mf("98_a.sql", "99_b.sql"),
			[]PR{rpr(1, 10, -1, "98_x.sql", "99_y.sql")}, nil},
		{"a move never lands on a number a pull request outside the line uses", base,
			[]PR{rpr(1, 10, 0, "0002_x.sql"), rpr(2, 11, -1, "0004_y.sql")},
			[]string{"1:0002_x.sql>0005_x.sql"}},
		{"a line member moved above another one moves that one too", base,
			[]PR{rpr(1, 10, 0, "0002_x.sql"), rpr(2, 11, 1, "0004_y.sql")},
			[]string{"1:0002_x.sql>0005_x.sql", "2:0004_y.sql>0006_y.sql"}},
		{"line members by place, not number", base,
			[]PR{rpr(3, 5, 0, "0004_p.sql"), rpr(1, 10, 1, "0004_q.sql"), rpr(2, 11, -1, "0004_r.sql")},
			[]string{"1:0004_q.sql>0005_q.sql", "2:0004_r.sql>0006_r.sql"}},
		{"immutable fork PR keeps its number in taken so later PRs move past it", base,
			[]PR{{ID: 1, Number: 10, Place: -1, Fixed: true, Adds: mf("0004_fork.sql")}, rpr(2, 11, -1, "0004_mine.sql")},
			[]string{"2:0004_mine.sql>0005_mine.sql"}},
		{"a pull request numbered before an immutable one still moves past it", base,
			[]PR{rpr(2, 5, -1, "0004_mine.sql"), {ID: 1, Number: 10, Place: -1, Fixed: true, Adds: mf("0004_fork.sql")}},
			[]string{"2:0004_mine.sql>0005_mine.sql"}},
		{"an immutable pull request outside the line does not move a line member", base,
			[]PR{rpr(2, 11, 0, "0004_mine.sql"), {ID: 1, Number: 10, Place: -1, Fixed: true, Adds: mf("0004_fork.sql")}},
			nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			moves, _, dups := Plan(tc.base, tc.prs)
			if len(dups) != 0 {
				t.Fatalf("unexpected duplicate clashes: %+v", dups)
			}
			got := moveStrings(moves)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			// Applying the renames and planning again renames nothing.
			next := make([]PR, len(tc.prs))
			for i, pr := range tc.prs {
				next[i] = pr
				next[i].Adds = append([]string(nil), pr.Adds...)
			}
			for _, m := range moves {
				for i := range next {
					if next[i].ID != m.PR {
						continue
					}
					for j, a := range next[i].Adds {
						if a == m.From {
							next[i].Adds[j] = m.To
						}
					}
				}
			}
			if again, _, againDups := Plan(tc.base, next); len(again) != 0 || len(againDups) != 0 {
				t.Errorf("second pass renames %q, dups %+v", moveStrings(again), againDups)
			}
		})
	}
}

func TestPlanRenumberSaysWhy(t *testing.T) {
	base := mf("0001_a.sql", "0002_b.sql")
	ms, _, dups := Plan(base, []PR{rpr(1, 10, -1, "0001_x.sql", "0009_z.sql"), rpr(2, 11, -1, "0003_y.sql"), rpr(3, 12, -1, "0003_w.sql")})
	if len(dups) != 0 {
		t.Fatalf("dups = %+v", dups)
	}
	if len(ms) != 3 || ms[0].Why != WhyBase || ms[1].Why != WhyAfter || ms[2].Why != WhyPR || ms[2].By != 11 {
		t.Fatalf("moves = %+v", ms)
	}
}

// Why one source of order matters: two callers that order the same pull
// requests differently each move the other's file in turn.
func TestPlanOrdersDisagree(t *testing.T) {
	base := mf("0001_a.sql")
	f, a := rpr(1, 10, -1, "0002_f.sql"), rpr(2, 11, -1, "0002_g.sql")
	f.Place, a.Place = 0, 1
	first, _, _ := Plan(base, []PR{f, a})
	f.Place, a.Place = 1, 0
	second, _, _ := Plan(base, []PR{f, a})
	if got := moveStrings(first); !reflect.DeepEqual(got, []string{"2:0002_g.sql>0003_g.sql"}) {
		t.Fatalf("order F,A: %q", got)
	}
	if got := moveStrings(second); !reflect.DeepEqual(got, []string{"1:0002_f.sql>0003_f.sql"}) {
		t.Fatalf("order A,F: %q", got)
	}
}

func TestPlanReportsFilesThatDoNotFit(t *testing.T) {
	base := mf("98_a.sql", "99_b.sql")
	moves, stuck, dups := Plan(base, []PR{rpr(1, 10, -1, "98_x.sql", "99_y.sql"), rpr(2, 11, -1, "0100_z.sql")})
	if len(moves) != 0 || len(dups) != 0 || !reflect.DeepEqual(stuck, mf("98_x.sql", "99_y.sql")) {
		t.Fatalf("moves %q, stuck %q, dups %+v", moveStrings(moves), stuck, dups)
	}
}

func TestPlanDuplicateSuffixNotRenumbered(t *testing.T) {
	base := mf("0323_a.sql", "0324_periodic_reviews.sql")

	t.Run("identical suffix across two open PRs is not renumbered", func(t *testing.T) {
		moves, stuck, dups := Plan(mf("0324_a.sql"), []PR{
			rpr(1, 784, -1, "0325_periodic_reviews.sql"),
			rpr(2, 819, -1, "0325_periodic_reviews.sql"),
		})
		if len(moves) != 0 || len(stuck) != 0 {
			t.Fatalf("expected no moves/stuck, got moves=%q stuck=%q", moveStrings(moves), stuck)
		}
		want := []Duplicate{{
			PR:       2,
			File:     mig + "0325_periodic_reviews.sql",
			Existing: mig + "0325_periodic_reviews.sql",
			Why:      WhyPR,
			By:       784,
		}}
		if !reflect.DeepEqual(dups, want) {
			t.Fatalf("dups = %+v, want %+v", dups, want)
		}
	})

	t.Run("same suffix with different numbers and casing across open PRs", func(t *testing.T) {
		moves, _, dups := Plan(mf("0324_a.sql"), []PR{
			rpr(1, 784, 0, "0325_periodic_reviews.sql"),
			rpr(2, 819, 1, "0326_Periodic_Reviews.SQL"),
		})
		if len(moves) != 0 {
			t.Fatalf("expected no moves, got %q", moveStrings(moves))
		}
		if len(dups) != 1 || dups[0].PR != 2 || dups[0].Why != WhyPR || dups[0].By != 784 {
			t.Fatalf("dups = %+v", dups)
		}
	})

	t.Run("same suffix already on base is not renumbered", func(t *testing.T) {
		moves, _, dups := Plan(base, []PR{
			rpr(1, 784, -1, "0324_periodic_reviews.sql"),
			rpr(2, 819, -1, "0325_periodic_reviews.sql"),
		})
		if len(moves) != 0 {
			t.Fatalf("expected no moves, got %q", moveStrings(moves))
		}
		if len(dups) != 2 || dups[0].Why != WhyBase || dups[0].By != 0 || dups[1].Why != WhyBase || dups[1].By != 0 {
			t.Fatalf("dups = %+v", dups)
		}
	})

	t.Run("distinct suffix with same number still renumbers alongside duplicate suffix", func(t *testing.T) {
		moves, _, dups := Plan(mf("0324_a.sql"), []PR{
			rpr(1, 784, -1, "0325_periodic_reviews.sql"),
			rpr(2, 819, -1, "0325_periodic_reviews.sql", "0325_other_feature.sql"),
		})
		if got := moveStrings(moves); !reflect.DeepEqual(got, []string{"2:0325_other_feature.sql>0326_other_feature.sql"}) {
			t.Fatalf("moves = %q", got)
		}
		if len(dups) != 1 || dups[0].File != mig+"0325_periodic_reviews.sql" || dups[0].By != 784 {
			t.Fatalf("dups = %+v", dups)
		}
	})

	t.Run("same suffix in different directories still renumbers by number", func(t *testing.T) {
		moves, _, dups := Plan([]string{"a/0001_init.sql", "b/0001_init.sql"}, []PR{
			{ID: 1, Number: 10, Place: -1, Adds: []string{"a/0002_foo.sql"}},
			{ID: 2, Number: 11, Place: -1, Adds: []string{"b/0002_foo.sql"}},
		})
		if len(dups) != 0 {
			t.Fatalf("expected no dups across different dirs, got %+v", dups)
		}
		if len(moves) != 1 || moves[0].PR != 2 || moves[0].To != "b/0003_foo.sql" {
			t.Fatalf("moves = %+v", moves)
		}
	})

	t.Run("fixed PR claims its suffix so later PR is reported duplicate", func(t *testing.T) {
		moves, _, dups := Plan(mf("0324_a.sql"), []PR{
			{ID: 1, Number: 10, Place: -1, Fixed: true, Adds: mf("0325_shared.sql")},
			rpr(2, 11, -1, "0325_shared.sql"),
		})
		if len(moves) != 0 || len(dups) != 1 || dups[0].PR != 2 || dups[0].By != 10 {
			t.Fatalf("moves=%+v dups=%+v", moves, dups)
		}
	})

	t.Run("duplicate suffix inside a single PR is flagged and not renumbered", func(t *testing.T) {
		moves, _, dups := Plan(mf("0324_a.sql"), []PR{
			rpr(1, 784, -1, "0325_periodic_reviews.sql", "0326_periodic_reviews.sql"),
		})
		if len(moves) != 0 {
			t.Fatalf("expected no moves, got %q", moveStrings(moves))
		}
		if len(dups) != 1 || dups[0].PR != 1 || dups[0].File != mig+"0326_periodic_reviews.sql" || dups[0].Existing != mig+"0325_periodic_reviews.sql" || dups[0].By != 784 {
			t.Fatalf("dups = %+v", dups)
		}
	})

	t.Run("bare numeric filenames without descriptive stem still renumber", func(t *testing.T) {
		moves, _, dups := Plan(mf("0001.sql"), []PR{
			rpr(1, 10, -1, "0002.sql"),
			rpr(2, 11, -1, "0002.sql"),
		})
		if len(dups) != 0 {
			t.Fatalf("dups = %+v", dups)
		}
		if got := moveStrings(moves); !reflect.DeepEqual(got, []string{"2:0002.sql>0003.sql"}) {
			t.Fatalf("moves = %q", got)
		}
	})
}

func TestFileSuffix(t *testing.T) {
	for _, tc := range []struct {
		in      string
		wantDir string
		wantSuf string
		wantOK  bool
	}{
		{mig + "0325_periodic_reviews.sql", "internal/db/migrations", "_periodic_reviews.sql", true},
		{mig + "0325_Periodic_Reviews.SQL", "internal/db/migrations", "_periodic_reviews.sql", true},
		{mig + "0007.sql", "", "", false},
		{mig + "0007_.sql", "", "", false},
		{mig + "README.md", "", "", false},
	} {
		dir, suf, ok := FileSuffix(tc.in)
		if ok != tc.wantOK || dir != tc.wantDir || suf != tc.wantSuf {
			t.Errorf("FileSuffix(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.in, dir, suf, ok, tc.wantDir, tc.wantSuf, tc.wantOK)
		}
	}
}

func TestFileNumber(t *testing.T) {
	for p, want := range map[string]int{mig + "0189_x.sql": 189, "0007.sql": 7, mig + "x1.sql": -1, mig + "_1.sql": -1, mig + "12345678901_x.sql": -1} {
		if n, _, ok := FileNumber(p); (!ok && want != -1) || (ok && n != want) {
			t.Errorf("%s: %d %v", p, n, ok)
		}
	}
	if got, ok := withNumber(mig+"0189_note.sql", 191); got != mig+"0191_note.sql" || !ok {
		t.Errorf("withNumber = %s", got)
	}
	if _, ok := withNumber(mig+"98_note.sql", 100); ok {
		t.Errorf("withNumber made a number wider")
	}
}
