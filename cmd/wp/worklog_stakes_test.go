package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCLIWorklogStakes(t *testing.T) {
	e := newEnv(t)
	e.login()
	var st struct {
		Days  int `json:"days"`
		Tiers []struct {
			Rounds int `json:"rounds"`
		} `json:"tiers"`
	}
	out := e.wp("worklog", "stakes", "--days", "7", "--json")
	rounds := 0
	if err := json.Unmarshal([]byte(out), &st); err != nil || st.Days != 7 {
		t.Fatalf("%s (err=%v)", out, err)
	}
	for _, tier := range st.Tiers {
		rounds += tier.Rounds
	}
	if rounds != 0 {
		t.Fatalf("expected 0 rounds, got %d (%s)", rounds, out)
	}
	if out, code := e.run("worklog", "stakes", "--days", "0"); code != 2 || !strings.Contains(out, "--days") || !strings.Contains(out, "365") {
		t.Fatalf("%d %s", code, out)
	}
	if out := e.wp("worklog", "stakes", "--json", "--rows"); !strings.Contains(out, `"rule": "stakes-v2"`) && !strings.Contains(out, `"rule":"stakes-v2"`) {
		t.Fatalf("%s", out)
	}
}
