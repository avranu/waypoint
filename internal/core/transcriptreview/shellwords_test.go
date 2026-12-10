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

// PR #756 c9566: a wrapper's own options are read past, as the shared reader
// reads them, so the test run behind `time -p` or `timeout -s KILL 60` is one;
// the program a wrapper runs is still what decides.
func TestIsTestCommandReadsPastWrapperOptions(t *testing.T) {
	for cmd, want := range map[string]bool{
		`time -p go test ./internal/core`:              true,
		`/usr/bin/time -v -o t.txt go test ./...`:      true,
		`env -i PATH=/usr/bin go test ./internal/core`: true,
		`env -u GOFLAGS go test ./internal/core`:       true,
		`stdbuf -oL go test ./internal/core`:           true,
		`timeout -s KILL 60 go test ./internal/core`:   true,
		`timeout -k 5 60 pytest -q`:                    true,
		`sudo -u ci go test ./...`:                     true,
		`nice -n 10 wp testsum -- go test ./...`:       true,
		`bash -euo pipefail -c 'go test ./...'`:        true,
		`python3 -Im pytest -q`:                        true,
		`python3 -W ignore -m pytest`:                  true,
		`wp slot run build -- env -i go test ./x`:      true,
		`time -p echo go test`:                         false,
		`env -i git commit -m "go test"`:               false,
		`timeout -s KILL 60 grep -rn "go test" docs`:   false,
		`bash -euo pipefail -c 'echo go test'`:         false,
		`python3 -c 'import pytest'`:                   false,
	} {
		if got := isTestCommand(cmd); got != want {
			t.Errorf("isTestCommand(%q) = %v, want %v", cmd, got, want)
		}
	}
}

// git commands that put changes back are read past their wrappers too.
func TestGitCodeMutationPastWrappers(t *testing.T) {
	for _, cmd := range []string{"git stash pop", "env -i git stash pop", "sudo -u me git stash pop", "GIT_DIR=.git git stash pop"} {
		if _, _, ok := gitCodeMutation(cmd); !ok {
			t.Errorf("gitCodeMutation(%q) = false, want the stash pop", cmd)
		}
	}
}
