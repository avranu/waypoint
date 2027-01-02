package main

import (
	"strings"
	"testing"
)

func TestUnslottedHeavyRefusal(t *testing.T) {
	t.Setenv(slotHeldEnv, "")
	t.Setenv(allowUnslottedEnv, "")
	t.Setenv("GOMAXPROCS", "")
	t.Setenv("CARGO_BUILD_JOBS", "")

	refuseCases := []struct {
		name string
		cmd  string
		want string
	}{
		{"bare go test", `go test ./internal/core -run TestFoo`, "wp testsum --"},
		{"bare go test all", `go test ./...`, "wp testsum --"},
		{"versioned go binary", `go1.27 test ./cmd/wp`, "wp testsum --"},
		{"go test with positional help", `go test -run help ./...`, "wp testsum --"},
		{"go test -args -h still builds", `go test ./... -args -h`, "wp testsum --"},
		{"bare go build", `go build ./...`, "wp slot run tests --"},
		{"bare go vet", `go vet ./...`, "wp slot run tests --"},
		{"go test piped to wp testsum still runs unslotted", `go test -json ./cmd/wp | wp testsum`, "wp testsum --"},
		{"wrapped in timeout/nice without GOMAXPROCS", `timeout 600 nice -n 10 go test -count=1 ./internal/core`, "wp testsum --"},
		{"wrapped in stdbuf/exec/xargs", `stdbuf -oL go test ./cmd/wp`, "wp testsum --"},
		{"wrapped in exec -a", `exec -a gotest go test ./cmd/wp`, "wp testsum --"},
		{"wrapped in xargs", `echo ./cmd/wp | xargs -n 1 go test`, "wp testsum --"},
		{"wrapped in sh -c", `sh -c 'go test ./cmd/wp'`, "wp testsum --"},
		{"wrapped in bash -c --", `bash -c -- 'go test ./cmd/wp'`, "wp testsum --"},
		{"wrapped in bash heredoc", "bash <<'EOF'\ngo test ./cmd/wp\nEOF", "wp testsum --"},
		{"in command substitution", `out=$(go build ./cmd/wp)`, "wp slot run tests --"},
		{"GOMAXPROCS too high (>4)", `GOMAXPROCS=16 go test ./...`, "wp testsum --"},
		{"unexported GOMAXPROCS does not cap next command", `GOMAXPROCS=2; go test ./cmd/wp`, "wp testsum --"},
		{"export -n unexports GOMAXPROCS", `export GOMAXPROCS=2; export -n GOMAXPROCS; go test ./cmd/wp`, "wp testsum --"},
		{"subshell export does not leak", `(export GOMAXPROCS=2); go test ./cmd/wp`, "wp testsum --"},
		{"pipeline export does not leak", `export GOMAXPROCS=2 | go test ./cmd/wp`, "wp testsum --"},
		{"env -u clears GOMAXPROCS", `export GOMAXPROCS=2; env -u GOMAXPROCS go test ./cmd/wp`, "wp testsum --"},
		{"env -u attached clears GOMAXPROCS", `export GOMAXPROCS=2; env -uGOMAXPROCS go test ./cmd/wp`, "wp testsum --"},
		{"env -S split string uncapped", `env -S 'go test ./cmd/wp'`, "wp testsum --"},
		{"env -a does not hide binary", `env -a fake go test ./cmd/wp`, "wp testsum --"},
		{"unset clears GOMAXPROCS", `export GOMAXPROCS=2; unset GOMAXPROCS; go test ./cmd/wp`, "wp testsum --"},
		{"inline WAYPOINT_SLOTS_HELD cannot spoof slot", `WAYPOINT_SLOTS_HELD=fake go test ./cmd/wp`, "wp testsum --"},
		{"systemd-run --scope without CPUQuota is uncapped", `systemd-run --user --scope -- go test ./cmd/wp`, "wp testsum --"},
		{"systemd-run CPUQuota=1600% is too high", `systemd-run --user --scope -p CPUQuota=1600% -- go test ./cmd/wp`, "wp testsum --"},
		{"bare golangci-lint", `golangci-lint run ./internal/core`, "golangci-lint"},
		{"golangci-lint with leading global flag", `golangci-lint -v run ./internal/core`, "golangci-lint"},
		{"golangci-lint with GOMAXPROCS but no --concurrency", `GOMAXPROCS=2 golangci-lint run ./internal/core`, "--concurrency"},
		{"golangci-lint with --concurrency but no GOMAXPROCS", `golangci-lint run --concurrency=2 ./internal/core`, "GOMAXPROCS"},
		{"bare gosec", `gosec ./...`, "gosec"},
		{"bare cargo test", `cargo test`, "CARGO_BUILD_JOBS=2"},
		{"cargo global flag and short alias", `cargo --locked t`, "CARGO_BUILD_JOBS=2"},
		{"bare cargo build with toolchain", `cargo +nightly build --release`, "CARGO_BUILD_JOBS=2"},
		{"cargo -j too high", `cargo clippy -j 16`, "CARGO_BUILD_JOBS=2"},
		{"cargo -j after -- goes to test binary not cargo", `cargo test -- -j 2`, "CARGO_BUILD_JOBS=2"},
	}
	for _, tc := range refuseCases {
		t.Run("refuse/"+tc.name, func(t *testing.T) {
			got := unslottedHeavyRefusal(tc.cmd)
			if got == "" || !strings.Contains(got, tc.want) {
				t.Errorf("unslottedHeavyRefusal(%q) = %q, want refusal containing %q", tc.cmd, got, tc.want)
			}
		})
	}

	allowCases := []struct {
		name string
		cmd  string
	}{
		{"wp testsum", `wp testsum -- go test ./cmd/wp`},
		{"wp test", `wp test`},
		{"wp slot run tests", `wp slot run tests -- go build ./...`},
		{"wp slot run tests with sh -c bundle", `wp slot run tests -- sh -c 'go vet ./... && go test ./cmd/wp'`},
		{"wp ship", `wp ship --check "go test ./cmd/wp"`},
		{"make check", `make check`},
		{"systemd-run bounded scope", `systemd-run --user --scope -p CPUQuota=150% -- go test ./cmd/wp`},
		{"explicit GOMAXPROCS=2 inline", `GOMAXPROCS=2 nice -n 10 go test -p 2 -parallel 2 ./cmd/wp`},
		{"explicit env GOMAXPROCS=2", `env GOMAXPROCS=2 CARGO_BUILD_JOBS=2 nice -n 10 go build ./...`},
		{"env -S setting GOMAXPROCS=2", `env -S 'GOMAXPROCS=2' go test ./cmd/wp`},
		{"exported GOMAXPROCS=2", `export GOMAXPROCS=2; go vet ./... && go test ./cmd/wp`},
		{"assign then bare export", `GOMAXPROCS=2; export GOMAXPROCS; go test ./cmd/wp`},
		{"subshell unset does not clear outer export", `export GOMAXPROCS=2; (unset GOMAXPROCS; true); go test ./cmd/wp`},
		{"pipeline unset does not clear outer export", `export GOMAXPROCS=2; echo hi | unset GOMAXPROCS; go test ./cmd/wp`},
		{"bounded golangci-lint --concurrency", `GOMAXPROCS=2 golangci-lint run --concurrency=2 --allow-parallel-runners ./cmd/wp`},
		{"bounded golangci-lint -j", `GOMAXPROCS=2 golangci-lint run -j 2 ./cmd/wp`},
		{"bounded golangci-lint -j2", `GOMAXPROCS=2 golangci-lint run -j2 ./cmd/wp`},
		{"bounded gosec", `GOMAXPROCS=2 gosec -concurrency=2 ./cmd/wp`},
		{"bounded cargo via env", `CARGO_BUILD_JOBS=2 nice -n 10 cargo test`},
		{"bounded cargo via -j", `cargo build -j 2`},
		{"bounded cargo via -j2 attached", `cargo clippy -j2`},
		{"bounded cargo via --jobs=4", `cargo check --jobs=4`},
		{"explicit WAYPOINT_ALLOW_UNSLOTTED=1", `WAYPOINT_ALLOW_UNSLOTTED=1 go test ./...`},
		{"bash script with -c arg to script", `bash scripts/run.sh -c "go test ./..."`},
		{"command -v go is lookup only", `command -v go`},
		{"lightweight go commands", `go version && go env GOCACHE && go list ./... && gofmt -l .`},
		{"go test help", `go test -h`},
		{"golangci-lint version", `golangci-lint version`},
		{"quoted text in echo and git commit", `git commit -m "fix go test ./... and golangci-lint run" && echo "cargo test"`},
		{"cat heredoc is not executed by shell", "cat <<'EOF'\ngo test ./...\nEOF"},
		{"grep for go test", `grep -rn "go test" cmd/wp/`},
	}
	for _, tc := range allowCases {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			if got := unslottedHeavyRefusal(tc.cmd); got != "" {
				t.Errorf("unslottedHeavyRefusal(%q) = %q, want empty (allowed)", tc.cmd, got)
			}
		})
	}

	t.Run("allowed when process already holds slot", func(t *testing.T) {
		t.Setenv(slotHeldEnv, "tests=/tmp@1")
		if got := unslottedHeavyRefusal("go test ./..."); got != "" {
			t.Errorf("refused while WAYPOINT_SLOTS_HELD set: %q", got)
		}
	})

	t.Run("allowed when WAYPOINT_ALLOW_UNSLOTTED=1 in env", func(t *testing.T) {
		t.Setenv(allowUnslottedEnv, "1")
		if got := unslottedHeavyRefusal("go test ./..."); got != "" {
			t.Errorf("refused while WAYPOINT_ALLOW_UNSLOTTED=1: %q", got)
		}
	})

	t.Run("allowed when GOMAXPROCS=2 already in process env", func(t *testing.T) {
		t.Setenv("GOMAXPROCS", "2")
		if got := unslottedHeavyRefusal("go test ./..."); got != "" {
			t.Errorf("refused while process GOMAXPROCS=2: %q", got)
		}
	})
}
