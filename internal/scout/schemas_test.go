package scout

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"testing"
)

// strictProblems mirrors internal/core/schema_strict_test.go: every object
// lists all its properties in required and sets additionalProperties: false.
func strictProblems(schema any, at string) []string {
	b, _ := json.Marshal(schema)
	var v any
	_ = json.Unmarshal(b, &v)
	var out []string
	var walk func(n any, at string)
	walk = func(n any, at string) {
		m, ok := n.(map[string]any)
		if !ok {
			return
		}
		isObj := m["type"] == "object"
		if ts, ok := m["type"].([]any); ok {
			isObj = slices.Contains(ts, any("object"))
		}
		props, _ := m["properties"].(map[string]any)
		if isObj || props != nil {
			if m["additionalProperties"] != false {
				out = append(out, at+": additionalProperties is not false")
			}
			req, _ := m["required"].([]any)
			var names []string
			for k := range props {
				names = append(names, k)
				if !slices.Contains(req, any(k)) {
					out = append(out, fmt.Sprintf("%s: property %q is not in required", at, k))
				}
			}
			for _, r := range req {
				if _, ok := props[r.(string)]; !ok {
					out = append(out, fmt.Sprintf("%s: required %q is not a property", at, r))
				}
			}
			sort.Strings(names)
			for _, k := range names {
				walk(props[k], at+"."+k)
			}
		}
		if items, ok := m["items"]; ok {
			walk(items, at+"[]")
		}
		for _, k := range []string{"anyOf", "oneOf", "allOf"} {
			if alts, ok := m[k].([]any); ok {
				for i, a := range alts {
					walk(a, fmt.Sprintf("%s.%s[%d]", at, k, i))
				}
			}
		}
	}
	walk(v, at)
	return out
}

func TestScoutSchemasAreStrictValid(t *testing.T) {
	schemas := Schemas()
	if len(schemas) != 3 {
		t.Fatalf("expected 3 schemas, got %d", len(schemas))
	}
	for name, raw := range schemas {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			t.Fatalf("schema %s invalid JSON: %v", name, err)
		}
		for _, p := range strictProblems(parsed, name) {
			t.Errorf("schema %s strict violation: %s", name, p)
		}
		compact := CompactSchema(raw)
		if !json.Valid([]byte(compact)) {
			t.Errorf("schema %s CompactSchema invalid JSON", name)
		}
	}
}
