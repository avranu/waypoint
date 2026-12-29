package opencode

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestParseAndValidateWeakest(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in   string
		want []string
		norm string
		ok   bool
	}{
		{"", nil, "", true},
		{"   ", nil, "", true},
		{"deepseek-v4.1-flash", []string{"deepseek-v4.1-flash"}, "deepseek-v4.1-flash", true},
		{"claude haiku", []string{"claude haiku"}, "claude haiku", true},
		{"deepseek-v4.1-flash, qwen4-35b-a3b", []string{"deepseek-v4.1-flash", "qwen4-35b-a3b"}, "deepseek-v4.1-flash, qwen4-35b-a3b", true},
		{"  deepseek-v4.1-flash ,  qwen4-35b-a3b  ", []string{"deepseek-v4.1-flash", "qwen4-35b-a3b"}, "deepseek-v4.1-flash, qwen4-35b-a3b", true},
		{"ollama-eshu/huihui_ai/Qwen4-abliterated:35b-a3b-UD-IQ3_S, claude-haiku-5-5", []string{"ollama-eshu/huihui_ai/Qwen4-abliterated:35b-a3b-UD-IQ3_S", "claude-haiku-5-5"}, "ollama-eshu/huihui_ai/Qwen4-abliterated:35b-a3b-UD-IQ3_S, claude-haiku-5-5", true},
		{"deepseek-v4.1-flash,", nil, "", false},
		{",qwen4-35b-a3b", nil, "", false},
		{"deepseek-v4.1-flash, , qwen4-35b-a3b", nil, "", false},
		{"../bad;rm", nil, "", false},
		{"deepseek-v4.1-flash, ;bad", nil, "", false},
		{"*qwen*", nil, "", false},
		{strings.Repeat("a", 101), nil, "", false},
	} {
		got, ok := ParseWeakest(tc.in)
		if ok != tc.ok || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ParseWeakest(%q) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
		wantValid := tc.ok && len(tc.want) > 0
		if IsValidWeakestSpec(tc.in) != wantValid {
			t.Errorf("IsValidWeakestSpec(%q) = %v, want %v", tc.in, IsValidWeakestSpec(tc.in), wantValid)
		}
		if tc.ok && NormalizeWeakest(tc.in) != tc.norm {
			t.Errorf("NormalizeWeakest(%q) = %q, want %q", tc.in, NormalizeWeakest(tc.in), tc.norm)
		}
	}

	// Enforce MaxWeakestModels cap.
	var many []string
	for i := 0; i < MaxWeakestModels+1; i++ {
		many = append(many, "qwen4-35b-a3b")
	}
	if IsValidWeakestSpec(strings.Join(many, ", ")) {
		t.Fatalf("expected >%d models to be rejected", MaxWeakestModels)
	}
	if !IsValidWeakestSpec(strings.Join(many[:MaxWeakestModels], ", ")) {
		t.Fatalf("expected exactly %d models to be accepted", MaxWeakestModels)
	}
}

func TestWeakestJSONValue(t *testing.T) {
	t.Parallel()

	if v, err := WeakestJSONValue(""); err != nil || v != nil {
		t.Fatalf("empty = (%#v, %v), want (nil, nil)", v, err)
	}
	if v, err := WeakestJSONValue("   "); err != nil || v != nil {
		t.Fatalf("whitespace = (%#v, %v), want (nil, nil)", v, err)
	}

	// Single entry serializes as a JSON string (wire compatibility).
	v1, err := WeakestJSONValue("grok-4.7-medium")
	if err != nil {
		t.Fatalf("single WeakestJSONValue err = %v", err)
	}
	b1, err := json.Marshal(v1)
	if err != nil || string(b1) != `"grok-4.7-medium"` {
		t.Fatalf("single = %s, err=%v; want \"grok-4.7-medium\"", b1, err)
	}

	// Multiple entries serialize as a JSON string array for OpenLLMs llm.Weakest.
	v2, err := WeakestJSONValue("deepseek-v4.1-flash, qwen4-35b-a3b")
	if err != nil {
		t.Fatalf("multi WeakestJSONValue err = %v", err)
	}
	b2, err := json.Marshal(v2)
	if err != nil || string(b2) != `["deepseek-v4.1-flash","qwen4-35b-a3b"]` {
		t.Fatalf("multi = %s, err=%v; want [\"deepseek-v4.1-flash\",\"qwen4-35b-a3b\"]", b2, err)
	}

	// Malformed inputs rejected by ParseWeakest must return an error so wire
	// encoders fail closed instead of silently stripping routing.weakest (7131.1).
	for _, bad := range []string{"a,,b", "a,", ",x", "../bad", "deepseek-v4.1-flash, ;bad"} {
		if v, err := WeakestJSONValue(bad); err == nil || v != nil {
			t.Errorf("WeakestJSONValue(%q) = (%#v, %v), want (nil, error)", bad, v, err)
		}
	}
}
