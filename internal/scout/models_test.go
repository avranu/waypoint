package scout

import "testing"

func TestParseModelSpecOpenCodeGo(t *testing.T) {
	for _, tc := range []struct {
		raw       string
		wantCLI   string
		wantModel string
		wantFam   string
		wantGoID  string
	}{
		{"opencode-go/deepseek-v4.1-flash", "opencode", "opencode-go/deepseek-v4.1-flash", "deepseek", "deepseek-v4.1-flash"},
		{"opencode/opencode-go/claude-haiku-5-5", "opencode", "opencode-go/claude-haiku-5-5", "claude", "claude-haiku-5-5"},
		{"opencode/opencode-go/muse-ember-1.1", "opencode", "opencode-go/muse-ember-1.1", "opencode", "muse-ember-1.1"},
	} {
		spec, err := ParseModelSpec(tc.raw)
		if err != nil {
			t.Fatalf("ParseModelSpec(%q): %v", tc.raw, err)
		}
		if spec.CLI != tc.wantCLI || spec.Model != tc.wantModel {
			t.Errorf("ParseModelSpec(%q) = %+v, want %s/%s", tc.raw, spec, tc.wantCLI, tc.wantModel)
		}
		if fam := ModelFamily(spec); fam != tc.wantFam {
			t.Errorf("ModelFamily(%q) = %q, want %q", tc.raw, fam, tc.wantFam)
		}
		if id, ok := OpenCodeGoModelID(spec); !ok || id != tc.wantGoID {
			t.Errorf("OpenCodeGoModelID(%q) = (%q, %v), want (%q, true)", tc.raw, id, ok, tc.wantGoID)
		}
	}

	// Direct OpenCode Zen and expensive OpenCode Go models must still be rejected.
	for _, bad := range []string{
		"opencode/deepseek-v4.1-flash-free",
		"opencode/opencode/deepseek-v4.1-flash-free",
		"opencode-go/claude-sonnet-5-6",
		"opencode/opencode-go/",
		"opencode/other/deepseek-v4.1-flash",
	} {
		if _, err := ParseModelSpec(bad); err == nil {
			t.Errorf("ParseModelSpec(%q) succeeded, want error", bad)
		}
	}
}
