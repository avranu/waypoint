package opencode

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestApplyRoutingSharedPolicy(t *testing.T) {
	policy := RoutingPolicy{
		PrimaryModel:    "code",
		Weakest:         "qwen3-coder-30b",
		Paid:            "allowed",
		Priority:        "speed",
		Exclude:         []string{"bad/*"},
		Families:        []string{"gemini"},
		ExcludeFamilies: []string{"claude"},
	}
	if !policy.Active() {
		t.Fatal("policy.Active() = false, want true")
	}

	// Authoritative server mode strips client-supplied fallbacks and case-variant
	// routing/exclude/fallbacks keys and enforces policy.
	var primaryDoc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{"model":"code","fallbacks":["x"],"Fallbacks":["y"],"Routing":{"paid":"never"},"Exclude":["keep/*"]}`), &primaryDoc); err != nil {
		t.Fatal(err)
	}
	small, err := ApplyRouting(primaryDoc, "code", policy, RoutingApplyOptions{
		AllowRouting: true,
		AllowExclude: true,
	})
	if err != nil || small {
		t.Fatalf("ApplyRouting(primary) = (small=%v, err=%v), want (false, nil)", small, err)
	}
	for _, k := range []string{"fallbacks", "Fallbacks", "Routing", "Exclude"} {
		if _, ok := primaryDoc[k]; ok {
			t.Errorf("leaked key %q in primaryDoc", k)
		}
	}
	var rt map[string]any
	if err := json.Unmarshal(primaryDoc["routing"], &rt); err != nil {
		t.Fatal(err)
	}
	if rt["paid"] != "allowed" || rt["weakest"] != "qwen3-coder-30b" || rt["priority"] != "speed" {
		t.Fatalf("unexpected primary routing: %+v", rt)
	}
	var excl []string
	if err := json.Unmarshal(primaryDoc["exclude"], &excl); err != nil || !slices.Equal(excl, []string{"bad/*"}) {
		t.Fatalf("primary exclude = %v, err=%v, want [bad/*]", excl, err)
	}

	// Small-model "free" call keeps paid="never" + priority, drops weakest/families/exclude.
	var freeDoc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{"model":"free","messages":[]}`), &freeDoc); err != nil {
		t.Fatal(err)
	}
	smallFree, err := ApplyRouting(freeDoc, "free", policy, RoutingApplyOptions{
		AllowRouting: true,
		AllowExclude: true,
	})
	if err != nil || !smallFree {
		t.Fatalf("ApplyRouting(free) = (small=%v, err=%v), want (true, nil)", smallFree, err)
	}
	var freeRT map[string]any
	if err := json.Unmarshal(freeDoc["routing"], &freeRT); err != nil {
		t.Fatal(err)
	}
	if freeRT["paid"] != "never" || freeRT["priority"] != "speed" {
		t.Fatalf("free routing = %+v", freeRT)
	}
	for _, k := range []string{"weakest", "families", "exclude_families"} {
		if _, ok := freeRT[k]; ok {
			t.Errorf("small_model leaked routing.%s", k)
		}
	}
	if _, ok := freeDoc["exclude"]; ok {
		t.Errorf("small_model leaked exclude: %s", freeDoc["exclude"])
	}

	// Exclude without AllowRouting still attaches exclude independently.
	var exclOnlyDoc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{"model":"code"}`), &exclOnlyDoc); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyRouting(exclOnlyDoc, "code", policy, RoutingApplyOptions{
		AllowRouting: false,
		AllowExclude: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := exclOnlyDoc["routing"]; ok {
		t.Errorf("unexpected routing when AllowRouting=false: %s", exclOnlyDoc["routing"])
	}
	var exclOnly []string
	if err := json.Unmarshal(exclOnlyDoc["exclude"], &exclOnly); err != nil || !slices.Equal(exclOnly, []string{"bad/*"}) {
		t.Fatalf("exclude-only = %v, err=%v, want [bad/*]", exclOnly, err)
	}

	// Audit #7519.3: AllowExclude=false strips any client-supplied exclude /
	// Exclude key and never attaches policy.Exclude.
	var noExclDoc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{"model":"code","exclude":["a"],"Exclude":["b"]}`), &noExclDoc); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyRouting(noExclDoc, "code", policy, RoutingApplyOptions{
		AllowRouting: true,
		AllowExclude: false,
	}); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"exclude", "Exclude"} {
		if _, ok := noExclDoc[k]; ok {
			t.Errorf("AllowExclude=false leaked key %q: %s", k, noExclDoc[k])
		}
	}

	// Audit #7549.2: invalid Weakest returns a validation error on non-free routes.
	var badWeakestDoc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{"model":"code"}`), &badWeakestDoc); err != nil {
		t.Fatal(err)
	}
	badPolicy := policy
	badPolicy.Weakest = "deepseek-v4.1-flash, ;bad"
	if _, err := ApplyRouting(badWeakestDoc, "code", badPolicy, RoutingApplyOptions{
		AllowRouting: true,
		AllowExclude: true,
	}); err == nil {
		t.Fatal("ApplyRouting accepted invalid Weakest")
	}
}
