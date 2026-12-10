package transcriptreview

import "testing"

// PR #756 c9540: a here-string (<<<) is no heredoc; the lines after it are
// commands, and a test run among them is one.
func TestHereStringIsNoHeredoc(t *testing.T) {
	for _, cmd := range []string{
		"grep x <<< hello\ngo test ./internal/core",
		"grep x <<<hello\ngo test ./internal/core",
		"grep x <<< \"hello\"\ngo test ./internal/core",
		"wc -l <<< 'EOF'\ngo test ./internal/core",
	} {
		if !isTestCommand(cmd) {
			t.Errorf("isTestCommand(%q) = false: the here-string hid the test run after it", cmd)
		}
	}
	if isTestCommand("cat > notes.txt <<EOF\ngo test ./internal/core\nEOF") {
		t.Errorf("a heredoc body is still no command")
	}
}
