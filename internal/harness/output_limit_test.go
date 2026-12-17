package harness

import "testing"

func TestShellOutputLimit(t *testing.T) {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	cases := []struct {
		name    string
		env     map[string]string
		want    OutputLimit
		wantAct bool
	}{
		{
			name:    "human shell is unlimited",
			env:     nil,
			want:    OutputLimit{},
			wantAct: false,
		},
		{
			name:    "antigravity tight byte budget",
			env:     map[string]string{"ANTIGRAVITY_AGENT": "1"},
			want:    OutputLimit{MaxBytes: 8800},
			wantAct: true,
		},
		{
			name:    "antigravity via conversation id",
			env:     map[string]string{"ANTIGRAVITY_CONVERSATION_ID": "conv-123"},
			want:    OutputLimit{MaxBytes: 8800},
			wantAct: true,
		},
		{
			name:    "codex bytes and lines budget",
			env:     map[string]string{"CODEX_SANDBOX": "seatbelt"},
			want:    OutputLimit{MaxBytes: 9200, MaxLines: 240},
			wantAct: true,
		},
		{
			name:    "claude default budget",
			env:     map[string]string{"CLAUDECODE": "1"},
			want:    OutputLimit{MaxBytes: 28000},
			wantAct: true,
		},
		{
			name:    "claude respects BASH_MAX_OUTPUT_LENGTH",
			env:     map[string]string{"CLAUDECODE": "1", "BASH_MAX_OUTPUT_LENGTH": "6000"},
			want:    OutputLimit{MaxBytes: 5400},
			wantAct: true,
		},
		{
			name:    "claude ignores invalid BASH_MAX_OUTPUT_LENGTH",
			env:     map[string]string{"CLAUDECODE": "1", "BASH_MAX_OUTPUT_LENGTH": "not-a-number"},
			want:    OutputLimit{MaxBytes: 28000},
			wantAct: true,
		},
		{
			name:    "gemini-cli budget",
			env:     map[string]string{"GEMINI_CLI": "1"},
			want:    OutputLimit{MaxBytes: 38000},
			wantAct: true,
		},
		{
			name:    "opencode budget",
			env:     map[string]string{"OPENCODE": "1"},
			want:    OutputLimit{MaxBytes: 48000, MaxLines: 1900},
			wantAct: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ShellOutputLimit(env(tc.env))
			if got != tc.want {
				t.Errorf("ShellOutputLimit = %+v, want %+v", got, tc.want)
			}
			if got.Active() != tc.wantAct {
				t.Errorf("Active() = %v, want %v", got.Active(), tc.wantAct)
			}
		})
	}
}
