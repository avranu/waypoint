package searchquery

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"testing"
)

// TestGoTypeScriptSearchMatchParity feeds a shared corpus of queries and items
// to Go's searchquery (Parse + MatchesText + ScoreCandidate) and the frontend's
// web/src/lib/searchMatch.ts (filterAndRankItems) via node, verifying identical
// match sets and rankings across the corpus (including operators, punctuation,
// short words, and non-BMP Unicode boundaries).
func TestGoTypeScriptSearchMatchParity(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary required for Go/TS searchMatch parity test: %v", err)
	}
	tsPath, err := filepath.Abs(filepath.Join("..", "..", "..", "web", "src", "lib", "searchMatch.ts"))
	if err != nil {
		t.Fatal(err)
	}

	type item struct {
		ID    int    `json:"id"`
		Label string `json:"label"`
	}
	corpus := []item{
		{1, "Add A/B testing framework"},
		{2, "Run A/B test on onboarding"},
		{3, "Support foo OR bar syntax"},
		{4, "foo zzz"},
		{5, "a foo"},
		{6, "Support bar only"},
		{7, "Release notes - v2"},
		{8, "Fix mobile login crash"},
		{9, "Project process prompts"},
		{10, "Consider improvements to our PR process"},
		{11, "Investigate proc leak"},
		{12, "Improve process startup"},
		{13, "Redirect A -> B flow"},
		{14, "\U00020000foo non-BMP boundary"},
		{15, "Update café menu"},
	}
	queries := []string{
		``,
		`"A/B test"`,
		`A/B test`,
		`pr`,
		`"proc"`,
		`proc`,
		`foo`,
		`"foo"`,
		`foo OR bar`,
		`"foo OR bar"`,
		`(foo OR login) -mobile`,
		`Release notes - v2`,
		`(login OR`,
		`/`,
		`-`,
		`(`,
		`"->"`,
		`café`,
		`foo -/`,
		`foo OR /`,
		`-(foo -zzz)`,
	}

	payload, err := json.Marshal(map[string]any{
		"items":   corpus,
		"queries": queries,
	})
	if err != nil {
		t.Fatal(err)
	}
	script := `
import { pathToFileURL } from "node:url";
const { filterAndRankItems } = await import(pathToFileURL(process.argv[1]).href);
const input = JSON.parse(process.argv[2]);
const out = {};
for (const q of input.queries) {
  out[q] = filterAndRankItems(input.items, q, (i) => ({ label: i.label })).map((i) => i.id);
}
process.stdout.write(JSON.stringify(out));
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script, tsPath, string(payload))
	rawOut, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node parity runner failed: %v\n%s", err, rawOut)
	}
	var tsResults map[string][]int
	if err := json.Unmarshal(rawOut, &tsResults); err != nil {
		t.Fatalf("parse TS parity output: %v\n%s", err, rawOut)
	}

	for _, q := range queries {
		plan := Parse(q)
		type scored struct {
			id    int
			score float64
			idx   int
		}
		var goScored []scored
		for idx, it := range corpus {
			if !plan.MatchesText(it.Label) {
				continue
			}
			sc := ScoreCandidate(plan, "", it.Label, "", 0).Score
			goScored = append(goScored, scored{id: it.ID, score: sc, idx: idx})
		}
		sort.SliceStable(goScored, func(a, b int) bool {
			if goScored[a].score != goScored[b].score {
				return goScored[a].score > goScored[b].score
			}
			return goScored[a].idx < goScored[b].idx
		})
		goIDs := make([]int, 0, len(goScored))
		for _, s := range goScored {
			goIDs = append(goIDs, s.id)
		}
		tsIDs := tsResults[q]
		if !slices.Equal(goIDs, tsIDs) {
			t.Errorf("query %q: Go=%v != TS=%v", q, goIDs, tsIDs)
		}
	}
}
