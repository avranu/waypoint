package harness

import (
	"strconv"
	"strings"
)

// OutputLimit is the safe inline stdout budget a coding-agent harness's shell
// tool delivers to the model without truncating it. Limits leave headroom for
// harness wrapper lines, stderr notices, and PTY CRLF expansion. A zero field
// means unbounded on that dimension.
type OutputLimit struct {
	MaxBytes int
	MaxLines int
}

// Active reports whether either byte or line limit is enforced.
func (l OutputLimit) Active() bool {
	return l.MaxBytes > 0 || l.MaxLines > 0
}

// ShellOutputLimit returns the safe inline stdout budget for the shell tool
// detected from getenv, or a zero (unlimited) OutputLimit when not inside a
// recognized coding-agent harness.
func ShellOutputLimit(getenv func(string) string) OutputLimit {
	spec := Detect(getenv)
	if spec == nil {
		return OutputLimit{}
	}
	switch spec.Name {
	case "antigravity":
		// Antigravity's run_command truncates inline output from the middle at
		// ~9,800 bytes (including wrapper headers, stderr, and PTY CRLF).
		return OutputLimit{MaxBytes: 8800}
	case "codex":
		// Codex CLI truncates shell output from the middle at 10 KiB or 256 lines.
		return OutputLimit{MaxBytes: 9200, MaxLines: 240}
	case "claude":
		// Claude Code's Bash tool defaults to 30,000 chars and respects
		// BASH_MAX_OUTPUT_LENGTH when set.
		raw := 30000
		if getenv != nil {
			if s := strings.TrimSpace(getenv("BASH_MAX_OUTPUT_LENGTH")); s != "" {
				if n, err := strconv.Atoi(s); err == nil && n > 0 {
					raw = n
				}
			}
		}
		margin := min(2000, max(200, raw/10))
		if raw <= margin {
			return OutputLimit{MaxBytes: max(1, raw*8/10)}
		}
		return OutputLimit{MaxBytes: raw - margin}
	case "gemini-cli":
		// Gemini CLI's run_shell_command defaults to 40,000 chars.
		return OutputLimit{MaxBytes: 38000}
	case "opencode":
		// OpenCode's bash tool truncates at 50 KiB or 2,000 lines.
		return OutputLimit{MaxBytes: 48000, MaxLines: 1900}
	default:
		return OutputLimit{}
	}
}
