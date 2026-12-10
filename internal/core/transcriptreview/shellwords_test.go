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

// The shapes the hand-written splitter read, now read by the shared parser.
func TestIsTestCommandReadsShellAsBashDoes(t *testing.T) {
	for cmd, want := range map[string]bool{
		`git commit -m "run go test before merging"`:           false,
		`grep -rn "go test" docs`:                              false,
		`echo 'pytest' > notes.txt`:                            false,
		`FOO=1 timeout 5 go test ./internal/core`:              true,
		`cd web && npm test`:                                   true,
		`go vet ./... ; go test ./...`:                         true,
		`go test ./... 2>&1 | tee out.txt`:                     true,
		`(cd internal && go test ./...)`:                       true,
		`echo "$(go test ./internal/core)"`:                    true,
		`wp slot run build -- go test ./internal/x`:            true,
		"cat > x_test.go <<'EOF'\npackage x\nEOF\ngo test ./x": true,
	} {
		if got := isTestCommand(cmd); got != want {
			t.Errorf("isTestCommand(%q) = %v, want %v", cmd, got, want)
		}
	}
}
