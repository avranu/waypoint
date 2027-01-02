package cilint

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A step of .waypoint/test that names tests in a -run regex passes when none
// of them exists (go test -run matching nothing exits 0), so a renamed test
// would leave the guard silently unrun (WP-1626). Every name must be declared
// as a test function in the package the step runs.
func TestWaypointTestScriptRunNamesExist(t *testing.T) {
	script, err := os.ReadFile("../../.waypoint/test")
	if os.IsNotExist(err) {
		t.Skip("this checkout has no .waypoint/test")
	}
	if err != nil {
		t.Fatal(err)
	}
	runRE := regexp.MustCompile(`-run '\^\(([^)]*)\)\$'`)
	steps := 0
	for _, line := range strings.Split(string(script), "\n") {
		m := runRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		var pkgs []string
		for _, f := range strings.Fields(line) {
			if strings.HasPrefix(f, "./") {
				pkgs = append(pkgs, f)
			}
		}
		if len(pkgs) == 0 {
			t.Errorf("%q names tests but no ./package, so nothing says where they are", strings.TrimSpace(line))
			continue
		}
		steps++
		declared := map[string]bool{}
		for _, pkg := range pkgs {
			files, _ := filepath.Glob(filepath.Join("../..", pkg, "*_test.go"))
			for _, f := range files {
				src, err := os.ReadFile(f)
				if err != nil {
					t.Fatal(err)
				}
				for _, d := range regexp.MustCompile(`(?m)^func (Test\w*)\(`).FindAllStringSubmatch(string(src), -1) {
					declared[d[1]] = true
				}
			}
		}
		for _, name := range strings.Split(m[1], "|") {
			if !declared[name] {
				t.Errorf(".waypoint/test runs %s with -run, but no func %s( is declared in a _test.go file of %s: it was renamed or removed, and go test would run nothing and pass", strings.Join(pkgs, " "), name, strings.Join(pkgs, " "))
			}
		}
	}
	if steps == 0 {
		t.Error(".waypoint/test has no step with a -run '^(Name|Name)$' regex any more: delete this test")
	}
}

func requireWaypointTestScript(t *testing.T) string {
	t.Helper()
	script, err := filepath.Abs("../../.waypoint/test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(script); os.IsNotExist(err) {
		t.Skip("this checkout has no .waypoint/test")
	}
	return script
}

// The script hands changed Go paths to make variables its recipes expand
// unquoted, so a path that make or the shell would read as a command must
// stop it before any step runs.
func TestWaypointTestScriptRefusesUnsafeGoPaths(t *testing.T) {
	script := requireWaypointTestScript(t)
	for _, path := range []string{"x;echo PWNED/a.go", "cmd/$(shell echo PWNED).go", "a`id`/a.go", "a b/a.go", "-x/a.go", "a|b/a.go"} {
		list := filepath.Join(t.TempDir(), "changed")
		if err := os.WriteFile(list, []byte("README.md\n"+path+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", script)
		// An empty PATH but for the shell's tools: no step can run go or make.
		cmd.Env = []string{"PATH=/usr/bin:/bin", "WP_TEST_CHANGED=" + list, "HOME=" + t.TempDir()}
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "nothing was checked: rename it") {
			t.Errorf("%q: want a refusal, got %v: %s", path, err, out)
		}
	}
}

// WP_TEST_BASE is passed into a make variable (GOLANGCI_FLAGS=--new-from-rev=...)
// that make and its recipe shell expand unquoted, so unsafe values must be refused
// before any step runs (WP-2423).
func TestWaypointTestScriptRefusesUnsafeBase(t *testing.T) {
	script := requireWaypointTestScript(t)
	for _, base := range []string{"HEAD;echo PWNED", "$(shell echo PWNED)", "a`id`", "a b", "-x", "HEAD\nHEAD", "HEAD\n"} {
		list := filepath.Join(t.TempDir(), "changed")
		if err := os.WriteFile(list, []byte("internal/cilint/cilint.go\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", script)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "WP_TEST_CHANGED=" + list, "WP_TEST_BASE=" + base, "HOME=" + t.TempDir()}
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "WP_TEST_BASE has unsafe characters") {
			t.Errorf("%q: want a refusal, got %v: %s", base, err, out)
		}
	}
}

// stubLintEnv installs stub go, gofmt, wp, golangci-lint, and gosec binaries
// that log every invocation (and GOMEMLIMIT for golangci-lint) to a trace file,
// so .waypoint/test and Makefile recipes can be tested end-to-end without
// running real linters or taking host test slots.
func stubLintEnv(t *testing.T, slotted bool, extraEnv ...string) (env []string, traceFile string) {
	t.Helper()
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	gopath := filepath.Join(tmp, "gopath")
	gopathBin := filepath.Join(gopath, "bin")
	for _, d := range []string{binDir, gopathBin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	traceFile = filepath.Join(tmp, "trace.log")

	writeStub := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeStub(filepath.Join(binDir, "go"), `#!/bin/sh
if [ "${1:-}" = "env" ] && [ "${2:-}" = "GOPATH" ]; then
  printf '%s\n' "`+gopath+`"
  exit 0
fi
printf 'go %s\n' "$*" >> "$WP_TRACE"
exit 0
`)
	writeStub(filepath.Join(binDir, "gofmt"), `#!/bin/sh
printf 'gofmt %s\n' "$*" >> "$WP_TRACE"
exit 0
`)
	if slotted {
		writeStub(filepath.Join(binDir, "wp"), `#!/bin/sh
printf 'wp %s\n' "$*" >> "$WP_TRACE"
exit 0
`)
	}
	writeStub(filepath.Join(gopathBin, "golangci-lint"), `#!/bin/sh
printf 'golangci-lint GOMEMLIMIT=%s %s\n' "${GOMEMLIMIT:-<unset>}" "$*" >> "$WP_TRACE"
exit 0
`)
	writeStub(filepath.Join(gopathBin, "gosec"), `#!/bin/sh
printf 'gosec %s\n' "$*" >> "$WP_TRACE"
exit 0
`)

	env = []string{
		"PATH=" + binDir + ":/usr/bin:/bin",
		"HOME=" + filepath.Join(tmp, "home"),
		"WP_TRACE=" + traceFile,
	}
	if slotted {
		env = append(env, "WP_TEST_WP="+filepath.Join(binDir, "wp"), "WAYPOINT_SLOTS_HELD=tests=1")
	}
	env = append(env, extraEnv...)
	return env, traceFile
}

func readTraceLines(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read trace %s: %v", path, err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func filterLines(lines []string, prefix string) []string {
	var out []string
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}

// TestWaypointTestScriptGolintScopingAndBounds verifies WP-2423, WP-2117, and
// WP-2542 behavior through the real .waypoint/test script and Makefile golint
// target: scoped --new-from-rev when WP_TEST_BASE is set (omitted on
// .golangci.yml or unset base), --concurrency=2, --allow-parallel-runners,
// default GOMEMLIMIT=4GiB (preserving caller overrides including explicit
// empty), and no duplicate go vet when vet already ran.
func TestWaypointTestScriptGolintScopingAndBounds(t *testing.T) {
	script := requireWaypointTestScript(t)

	runScript := func(t *testing.T, changed string, extraEnv ...string) []string {
		t.Helper()
		list := filepath.Join(t.TempDir(), "changed")
		if err := os.WriteFile(list, []byte(changed), 0o600); err != nil {
			t.Fatal(err)
		}
		env, traceFile := stubLintEnv(t, true, append([]string{"WP_TEST_CHANGED=" + list}, extraEnv...)...)
		cmd := exec.Command("sh", script)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf(".waypoint/test failed: %v\n%s", err, out)
		}
		return readTraceLines(t, traceFile)
	}

	t.Run("scoped Go change with WP_TEST_BASE", func(t *testing.T) {
		lines := runScript(t, "internal/cilint/cilint.go\n", "WP_TEST_BASE=deadbeef1234")
		vets := filterLines(lines, "go vet ")
		if len(vets) != 1 || vets[0] != "go vet ./..." {
			t.Errorf("want exactly one go vet (go vet ./...), got %q", vets)
		}
		gcl := filterLines(lines, "golangci-lint ")
		if len(gcl) != 1 {
			t.Fatalf("want 1 golangci-lint call, got %q", gcl)
		}
		for _, want := range []string{
			"GOMEMLIMIT=4GiB",
			"--allow-parallel-runners",
			"--concurrency=2",
			"--new-from-rev=deadbeef1234",
			"./internal/cilint",
		} {
			if !strings.Contains(gcl[0], want) {
				t.Errorf("golangci-lint call %q missing %q", gcl[0], want)
			}
		}
	})

	t.Run("preserves caller GOMEMLIMIT and allows explicit empty disable", func(t *testing.T) {
		lines := runScript(t, "internal/cilint/cilint.go\n", "WP_TEST_BASE=deadbeef1234", "GOMEMLIMIT=3GiB")
		gcl := filterLines(lines, "golangci-lint ")
		if len(gcl) != 1 || !strings.Contains(gcl[0], "GOMEMLIMIT=3GiB") {
			t.Errorf("want caller GOMEMLIMIT=3GiB preserved, got %q", gcl)
		}
		lines = runScript(t, "internal/cilint/cilint.go\n", "WP_TEST_BASE=deadbeef1234", "GOMEMLIMIT=")
		gcl = filterLines(lines, "golangci-lint ")
		if len(gcl) != 1 || !strings.Contains(gcl[0], "GOMEMLIMIT=<unset>") {
			t.Errorf("want explicit empty GOMEMLIMIT= to disable default 4GiB, got %q", gcl)
		}
	})

	t.Run("scoped Go change without WP_TEST_BASE", func(t *testing.T) {
		lines := runScript(t, "internal/cilint/cilint.go\n")
		vets := filterLines(lines, "go vet ")
		if len(vets) != 1 || vets[0] != "go vet ./..." {
			t.Errorf("want exactly one go vet (go vet ./...), got %q", vets)
		}
		gcl := filterLines(lines, "golangci-lint ")
		if len(gcl) != 1 {
			t.Fatalf("want 1 golangci-lint call, got %q", gcl)
		}
		if strings.Contains(gcl[0], "--new-from-rev") {
			t.Errorf("golangci-lint call %q should omit --new-from-rev when WP_TEST_BASE is unset", gcl[0])
		}
		for _, want := range []string{"GOMEMLIMIT=4GiB", "--allow-parallel-runners", "--concurrency=2", "./internal/cilint"} {
			if !strings.Contains(gcl[0], want) {
				t.Errorf("golangci-lint call %q missing %q", gcl[0], want)
			}
		}
	})

	t.Run("golangci.yml change alone runs full tree without new-from-rev and keeps go vet", func(t *testing.T) {
		lines := runScript(t, ".golangci.yml\n", "WP_TEST_BASE=deadbeef1234")
		vets := filterLines(lines, "go vet ")
		if len(vets) != 1 || vets[0] != "go vet ./cmd/... ./internal/... ./web" {
			t.Errorf("want make golint to run go vet over GOPKGS when step vet did not run, got %q", vets)
		}
		gcl := filterLines(lines, "golangci-lint ")
		if len(gcl) != 1 {
			t.Fatalf("want 1 golangci-lint call, got %q", gcl)
		}
		if strings.Contains(gcl[0], "--new-from-rev") {
			t.Errorf("golangci.yml change should lint whole tree without --new-from-rev, got %q", gcl[0])
		}
		if !strings.Contains(gcl[0], "./cmd/... ./internal/... ./web") {
			t.Errorf("golangci.yml change should lint full GOPKGS, got %q", gcl[0])
		}
	})

	t.Run("golangci.yml alongside Go change skips redundant go vet and omits new-from-rev", func(t *testing.T) {
		lines := runScript(t, ".golangci.yml\ninternal/cilint/cilint.go\n", "WP_TEST_BASE=deadbeef1234")
		vets := filterLines(lines, "go vet ")
		if len(vets) != 1 || vets[0] != "go vet ./..." {
			t.Errorf("want only step vet (go vet ./...) without duplicate golint go vet, got %q", vets)
		}
		gcl := filterLines(lines, "golangci-lint ")
		if len(gcl) != 1 || strings.Contains(gcl[0], "--new-from-rev") || !strings.Contains(gcl[0], "./cmd/... ./internal/... ./web") {
			t.Errorf("want full-tree golangci-lint without --new-from-rev, got %q", gcl)
		}
	})

	t.Run("WP_TEST_ALL=1 delegates to make check-all without scoped flags", func(t *testing.T) {
		tmp := t.TempDir()
		trace := filepath.Join(tmp, "make.log")
		stubMake := filepath.Join(tmp, "make")
		if err := os.WriteFile(stubMake, []byte("#!/bin/sh\nprintf 'make %s\\n' \"$*\" >> \"$WP_TRACE\"\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", script)
		cmd.Env = []string{"PATH=" + tmp + ":/usr/bin:/bin", "WP_TEST_ALL=1", "WP_TEST_BASE=deadbeef1234", "WP_TRACE=" + trace, "HOME=" + tmp}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf(".waypoint/test with WP_TEST_ALL=1 failed: %v\n%s", err, out)
		}
		lines := readTraceLines(t, trace)
		if len(lines) != 1 || lines[0] != "make check-all" {
			t.Errorf("want WP_TEST_ALL=1 to exec make check-all, got %q", lines)
		}
	})
}

// TestMakefileGolintAndPrepushGoBounds verifies direct make golint and make
// prepush-go invocations keep go vet and --allow-parallel-runners, apply
// --concurrency=2 and GOMEMLIMIT=4GiB under a tests slot, and leave unslotted
// callers (such as GitHub CI) unthrottled.
func TestMakefileGolintAndPrepushGoBounds(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"golint", "prepush-go"} {
		t.Run(target+"/slotted", func(t *testing.T) {
			env, traceFile := stubLintEnv(t, true)
			cmd := exec.Command("make", target)
			cmd.Dir = repoRoot
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("make %s failed: %v\n%s", target, err, out)
			}
			lines := readTraceLines(t, traceFile)
			vets := filterLines(lines, "go vet ")
			if len(vets) != 1 || vets[0] != "go vet ./cmd/... ./internal/... ./web" {
				t.Errorf("make %s: want direct go vet over GOPKGS, got %q", target, vets)
			}
			gcl := filterLines(lines, "golangci-lint ")
			if len(gcl) != 1 {
				t.Fatalf("make %s: want 1 golangci-lint call, got %q", target, gcl)
			}
			for _, want := range []string{
				"GOMEMLIMIT=4GiB",
				"--allow-parallel-runners",
				"--concurrency=2",
				"./cmd/... ./internal/... ./web",
			} {
				if !strings.Contains(gcl[0], want) {
					t.Errorf("make %s: golangci-lint call %q missing %q", target, gcl[0], want)
				}
			}
			if strings.Contains(gcl[0], "--new-from-rev") {
				t.Errorf("make %s: direct invocation should not pass --new-from-rev, got %q", target, gcl[0])
			}
		})

		t.Run(target+"/unslotted", func(t *testing.T) {
			env, traceFile := stubLintEnv(t, false)
			cmd := exec.Command("make", target)
			cmd.Dir = repoRoot
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("make %s (unslotted) failed: %v\n%s", target, err, out)
			}
			lines := readTraceLines(t, traceFile)
			gcl := filterLines(lines, "golangci-lint ")
			if len(gcl) != 1 {
				t.Fatalf("make %s (unslotted): want 1 golangci-lint call, got %q", target, gcl)
			}
			for _, want := range []string{"GOMEMLIMIT=<unset>", "--allow-parallel-runners", "./cmd/... ./internal/... ./web"} {
				if !strings.Contains(gcl[0], want) {
					t.Errorf("make %s (unslotted): golangci-lint call %q missing %q", target, gcl[0], want)
				}
			}
			for _, forbid := range []string{"--concurrency=", "--new-from-rev"} {
				if strings.Contains(gcl[0], forbid) {
					t.Errorf("make %s (unslotted): golangci-lint call %q should omit %q", target, gcl[0], forbid)
				}
			}
		})
	}
}

// TestGolangciLintRealFlagsAndUntrackedNewFromRev exercises the real installed
// golangci-lint binary (when present on PATH or GOPATH/bin) in a throwaway git
// module to prove that --allow-parallel-runners, --concurrency=2, and
// --new-from-rev=<base> are accepted and that brand-new untracked Go files are
// still linted while pre-existing issues before <base> are filtered out.
func TestGolangciLintRealFlagsAndUntrackedNewFromRev(t *testing.T) {
	bin, err := exec.LookPath("golangci-lint")
	if err != nil {
		if out, gerr := exec.Command("go", "env", "GOPATH").Output(); gerr == nil {
			cand := filepath.Join(strings.TrimSpace(string(out)), "bin", "golangci-lint")
			if st, serr := os.Stat(cand); serr == nil && st.Mode()&0o111 != 0 {
				bin = cand
			}
		}
	}
	if bin == "" {
		t.Skip("golangci-lint is not installed")
	}

	dir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "test")

	files := map[string]string{
		"go.mod": "module example.com/lintcheck\n\ngo 1.24\n",
		"old.go": "package lintcheck\n\nfunc oldUnused() int { return 1 }\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", "go.mod", "old.go")
	runGit("commit", "-q", "-m", "base")
	base := runGit("rev-parse", "HEAD")

	// Add a brand-new untracked file containing an unused unexported function.
	if err := os.WriteFile(filepath.Join(dir, "zz_untracked.go"), []byte("package lintcheck\n\nfunc newUnused() int { return 2 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bin, "run", "--no-config", "--allow-parallel-runners", "--concurrency=2", "--new-from-rev="+base, "./...")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected golangci-lint to flag unused func in untracked file, got exit 0:\n%s", out)
	}
	got := string(out)
	if strings.Contains(got, "unknown flag") {
		t.Fatalf("golangci-lint rejected a flag:\n%s", got)
	}
	if !strings.Contains(got, "zz_untracked.go") || !strings.Contains(got, "newUnused") {
		t.Errorf("expected diagnostic on untracked zz_untracked.go (newUnused), got:\n%s", got)
	}
	if strings.Contains(got, "oldUnused") {
		t.Errorf("expected pre-existing oldUnused before --new-from-rev=%s to be filtered out, got:\n%s", base, got)
	}
}

// Real refs are accepted by the WP_TEST_BASE allowlist and reach golangci-lint
// as --new-from-rev=<ref> (WP-2423); a regression that dropped '/', '~', '^' or
// '@' from the allowlist would refuse them.
func TestWaypointTestScriptAcceptsRealBaseRefs(t *testing.T) {
	script := requireWaypointTestScript(t)
	for _, base := range []string{"origin/main", "HEAD~1", "HEAD^", "feature/x-1.2+3", "deadbeef1234"} {
		list := filepath.Join(t.TempDir(), "changed")
		if err := os.WriteFile(list, []byte("internal/cilint/cilint.go\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		env, traceFile := stubLintEnv(t, true, "WP_TEST_CHANGED="+list, "WP_TEST_BASE="+base)
		cmd := exec.Command("sh", script)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%q: want accepted, got %v: %s", base, err, out)
			continue
		}
		gcl := filterLines(readTraceLines(t, traceFile), "golangci-lint ")
		if len(gcl) != 1 || !strings.Contains(gcl[0], "--new-from-rev="+base+" ") {
			t.Errorf("%q: want --new-from-rev=%s, got %q", base, base, gcl)
		}
	}
	for _, base := range []string{"a'b", "a&b", "a|b", "a>b", "a*b", `a\b`, "a=b", "$HOME", "hé"} {
		list := filepath.Join(t.TempDir(), "changed")
		if err := os.WriteFile(list, []byte("internal/cilint/cilint.go\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", script)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "WP_TEST_CHANGED=" + list, "WP_TEST_BASE=" + base, "HOME=" + t.TempDir()}
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "WP_TEST_BASE has unsafe characters") {
			t.Errorf("%q: want a refusal, got %v: %s", base, err, out)
		}
	}
}

// The make variables that narrow the lint ignore the environment, and the
// bounds take make command-line overrides.
func TestMakefileGolintEnvAndOverrides(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T, extraEnv []string, args ...string) []string {
		t.Helper()
		env, traceFile := stubLintEnv(t, true, extraEnv...)
		cmd := exec.Command("make", append([]string{"golint"}, args...)...)
		cmd.Dir = repoRoot
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("make golint %v: %v\n%s", args, err, out)
		}
		return readTraceLines(t, traceFile)
	}

	t.Run("stale environment does not skip vet or scope lint", func(t *testing.T) {
		lines := run(t, []string{"GOLINT_SKIP_VET=1", "GOLANGCI_FLAGS=--new-from-rev=HEAD"})
		if len(filterLines(lines, "go vet ")) != 1 {
			t.Errorf("env GOLINT_SKIP_VET must not skip go vet, got %q", lines)
		}
		if gcl := filterLines(lines, "golangci-lint "); len(gcl) != 1 || strings.Contains(gcl[0], "--new-from-rev") {
			t.Errorf("env GOLANGCI_FLAGS must not scope the lint, got %q", gcl)
		}
	})

	t.Run("command line skips vet and still runs gofmt", func(t *testing.T) {
		lines := run(t, nil, "GOLINT_SKIP_VET=1")
		if len(filterLines(lines, "go vet ")) != 0 {
			t.Errorf("GOLINT_SKIP_VET=1 must skip go vet, got %q", lines)
		}
		if len(filterLines(lines, "gofmt ")) != 1 {
			t.Errorf("gofmt must still run, got %q", lines)
		}
	})

	t.Run("concurrency and memory limit overrides reach golangci-lint", func(t *testing.T) {
		lines := run(t, nil, "GOLANGCI_CONCURRENCY=4", "GOLANGCI_MEMLIMIT=1GiB")
		gcl := filterLines(lines, "golangci-lint ")
		if len(gcl) != 1 || !strings.Contains(gcl[0], "--concurrency=4") || !strings.Contains(gcl[0], "GOMEMLIMIT=1GiB") {
			t.Errorf("want --concurrency=4 and GOMEMLIMIT=1GiB, got %q", gcl)
		}
	})
}

func TestWaypointTestScriptCoremapGuardTrigger(t *testing.T) {
	script := requireWaypointTestScript(t)
	run := func(t *testing.T, changed string) []string {
		t.Helper()
		list := filepath.Join(t.TempDir(), "changed")
		if err := os.WriteFile(list, []byte(changed), 0o600); err != nil {
			t.Fatal(err)
		}
		env, traceFile := stubLintEnv(t, true, "WP_TEST_CHANGED="+list)
		cmd := exec.Command("sh", script)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf(".waypoint/test failed: %v\n%s", err, out)
		}
		return readTraceLines(t, traceFile)
	}
	for _, path := range []string{"internal/coremap/groups.txt\n", "internal/coremap/upward.txt\n", "internal/core/issues.go\n"} {
		lines := run(t, path)
		tests := filterLines(lines, "go test ")
		if len(tests) != 1 || !strings.Contains(tests[0], "./internal/coremap") {
			t.Errorf("changed %q: want guard run including ./internal/coremap, got %q", strings.TrimSpace(path), tests)
		}
	}
	// Test files and subpackages under internal/core do not affect coremap's
	// intra-package non-test map, so guards must not run ./internal/coremap for them.
	for _, path := range []string{"internal/core/issues_test.go\n", "internal/core/kernel/errors.go\n"} {
		lines := run(t, path)
		tests := filterLines(lines, "go test ")
		if len(tests) != 1 || strings.Contains(tests[0], "./internal/coremap") {
			t.Errorf("changed %q: should not trigger ./internal/coremap guard, got %q", strings.TrimSpace(path), tests)
		}
	}
	// When an internal/coremap/*.go file already selects the package, guards must not repeat it.
	for _, changed := range []string{
		"internal/coremap/run.go\ninternal/coremap/upward.txt\n",
		"internal/coremap/run.go\ninternal/core/issues.go\n",
	} {
		lines := run(t, changed)
		tests := filterLines(lines, "go test ")
		if len(tests) != 1 || strings.Contains(tests[0], "./internal/coremap") {
			t.Errorf("changed %q: guards should not duplicate ./internal/coremap, got %q", strings.TrimSpace(changed), tests)
		}
	}
}

func TestMakefileSastConcurrencyBound(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "default bound", want: "-concurrency=2"},
		{name: "override", args: []string{"GOSEC_CONCURRENCY=4"}, want: "-concurrency=4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, traceFile := stubLintEnv(t, false)
			cmd := exec.Command("make", append([]string{"sast"}, tc.args...)...)
			cmd.Dir = repoRoot
			cmd.Env = env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("make sast %v: %v\n%s", tc.args, err, out)
			}
			lines := filterLines(readTraceLines(t, traceFile), "gosec ")
			if len(lines) != 1 || !strings.Contains(lines[0], tc.want) {
				t.Errorf("want gosec call containing %q, got %q", tc.want, lines)
			}
		})
	}
}

// TestWaypointTestTrimpathAndTestOnlyPassPruning verifies WP-2810 and WP-2550:
//  1. .waypoint/test exports GOFLAGS containing -trimpath (preserving caller
//     flags and honoring WP_TRIMPATH=0 / -trimpath=false).
//  2. Test-only edits in cmd/wp/*_test.go skip both gosec (sast) and
//     windows/darwin cross-check compiles, while non-test Go edits run both.
func TestWaypointTestTrimpathAndTestOnlyPassPruning(t *testing.T) {
	script := requireWaypointTestScript(t)

	runWith := func(t *testing.T, changed string, extraEnv ...string) (trace []string, goflags string) {
		t.Helper()
		list := filepath.Join(t.TempDir(), "changed")
		if err := os.WriteFile(list, []byte(changed), 0o600); err != nil {
			t.Fatal(err)
		}
		tmp := t.TempDir()
		goflagsOut := filepath.Join(tmp, "goflags.txt")
		env, traceFile := stubLintEnv(t, true, append([]string{"WP_TEST_CHANGED=" + list, "WP_GOFLAGS_OUT=" + goflagsOut}, extraEnv...)...)
		// Wrap stub go to also record GOFLAGS seen by `go build`.
		for _, kv := range env {
			if pathVal, ok := strings.CutPrefix(kv, "PATH="); ok {
				binDir := strings.Split(pathVal, string(os.PathListSeparator))[0]
				goPath := filepath.Join(binDir, "go")
				orig, err := os.ReadFile(goPath)
				if err != nil {
					t.Fatal(err)
				}
				patched := strings.Replace(string(orig), `printf 'go %s\n' "$*" >> "$WP_TRACE"`,
					`if [ "${1:-}" = "build" ]; then printf '%s' "${GOFLAGS-<unset>}" > "$WP_GOFLAGS_OUT"; fi`+"\n"+`printf 'go %s\n' "$*" >> "$WP_TRACE"`, 1)
				if err := os.WriteFile(goPath, []byte(patched), 0o755); err != nil {
					t.Fatal(err)
				}
				break
			}
		}
		cmd := exec.Command("sh", script)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf(".waypoint/test failed: %v\n%s", err, out)
		}
		gf, _ := os.ReadFile(goflagsOut)
		return readTraceLines(t, traceFile), string(gf)
	}

	t.Run("exports -trimpath and skips sast + cross-check on cmd/wp test-only edit", func(t *testing.T) {
		lines, gf := runWith(t, "cmd/wp/slot_test.go\n")
		if gf != "-trimpath" {
			t.Errorf("GOFLAGS seen by go build = %q, want -trimpath", gf)
		}
		if gosecLines := filterLines(lines, "gosec "); len(gosecLines) != 0 {
			t.Errorf("test-only edit ran gosec unexpectedly: %q", gosecLines)
		}
		for _, l := range lines {
			if strings.Contains(l, "go build -trimpath -o /dev/null ./cmd/wp") {
				t.Errorf("test-only edit ran cross-check unexpectedly: %q", l)
			}
		}
	})

	t.Run("preserves existing GOFLAGS and respects WP_TRIMPATH=0, --trimpath=false, and tab whitespace", func(t *testing.T) {
		_, gf := runWith(t, "cmd/wp/slot_test.go\n", "GOFLAGS=-tags=foo")
		if gf != "-tags=foo -trimpath" {
			t.Errorf("GOFLAGS with existing flag = %q, want '-tags=foo -trimpath'", gf)
		}
		_, gf = runWith(t, "cmd/wp/slot_test.go\n", "GOFLAGS=")
		if gf != "-trimpath" {
			t.Errorf("explicit empty GOFLAGS = %q, want '-trimpath'", gf)
		}
		_, gf = runWith(t, "cmd/wp/slot_test.go\n", "GOFLAGS=-trimpath=false")
		if gf != "-trimpath=false" {
			t.Errorf("GOFLAGS with -trimpath=false = %q, want '-trimpath=false'", gf)
		}
		_, gf = runWith(t, "cmd/wp/slot_test.go\n", "GOFLAGS=--trimpath=false")
		if gf != "--trimpath=false" {
			t.Errorf("GOFLAGS with --trimpath=false = %q, want '--trimpath=false'", gf)
		}
		_, gf = runWith(t, "cmd/wp/slot_test.go\n", "GOFLAGS=-mod=readonly\t-trimpath=false")
		if gf != "-mod=readonly\t-trimpath=false" {
			t.Errorf("GOFLAGS with tab-separated -trimpath=false = %q, want unchanged", gf)
		}
		_, gf = runWith(t, "cmd/wp/slot_test.go\n", "WP_TRIMPATH=0")
		if gf != "<unset>" {
			t.Errorf("GOFLAGS with WP_TRIMPATH=0 = %q, want <unset>", gf)
		}
	})

	t.Run("WP_TEST_ALL=1 exports GOFLAGS=-trimpath to make check-all", func(t *testing.T) {
		tmp := t.TempDir()
		trace := filepath.Join(tmp, "make.log")
		stubMake := filepath.Join(tmp, "make")
		if err := os.WriteFile(stubMake, []byte("#!/bin/sh\nprintf 'make GOFLAGS=%s %s\\n' \"${GOFLAGS-<unset>}\" \"$*\" >> \"$WP_TRACE\"\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", script)
		cmd.Env = []string{"PATH=" + tmp + ":/usr/bin:/bin", "WP_TEST_ALL=1", "WP_TRACE=" + trace, "HOME=" + tmp}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf(".waypoint/test with WP_TEST_ALL=1 failed: %v\n%s", err, out)
		}
		lines := readTraceLines(t, trace)
		if len(lines) != 1 || lines[0] != "make GOFLAGS=-trimpath check-all" {
			t.Errorf("WP_TEST_ALL=1 trace = %q, want make check-all with GOFLAGS=-trimpath", lines)
		}
	})

	t.Run("mixed test and non-test edits scope gosec to non-test packages only", func(t *testing.T) {
		lines, _ := runWith(t, "internal/core/issues_test.go\ncmd/wp/slot.go\n")
		gosecLines := filterLines(lines, "gosec ")
		if len(gosecLines) != 1 || !strings.Contains(gosecLines[0], "./cmd/wp") || strings.Contains(gosecLines[0], "./internal/core") {
			t.Errorf("mixed edit gosec = %q, want only ./cmd/wp", gosecLines)
		}
	})

	t.Run("runs sast and cross-check on non-test cmd/wp Go edit", func(t *testing.T) {
		lines, gf := runWith(t, "cmd/wp/slot.go\n")
		if gf != "-trimpath" {
			t.Errorf("GOFLAGS = %q, want -trimpath", gf)
		}
		if gosecLines := filterLines(lines, "gosec "); len(gosecLines) != 1 {
			t.Errorf("non-test edit should run gosec once, got %q", gosecLines)
		}
		crossCount := 0
		for _, l := range lines {
			if l == "go build -trimpath -o /dev/null ./cmd/wp" {
				crossCount++
			}
		}
		if crossCount != 2 {
			t.Errorf("non-test cmd/wp edit should run 2 cross-check builds with -trimpath, got %d in %q", crossCount, lines)
		}
	})
}

// TestWaypointPrePushSlotsAndTrimpath verifies WP-2550 and WP-2810 for
// .waypoint/pre-push and direct Makefile prepush-go:
//  1. .waypoint/pre-push exports GOFLAGS=-trimpath and wraps `make prepush-go`
//     in `wp slot run tests --` when wp is available and tests is not yet held.
//  2. When WAYPOINT_SLOTS_HELD already holds tests, .waypoint/pre-push runs
//     `make prepush-go` directly without double-wrapping.
//  3. Direct `make prepush-go` with wp on PATH (and no slot held) slots
//     go vet, golangci-lint, and both wplint calls.
func TestWaypointPrePushSlotsAndTrimpath(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	prePushScript := filepath.Join(repoRoot, ".waypoint", "pre-push")
	if _, err := os.Stat(prePushScript); os.IsNotExist(err) {
		t.Skip("this checkout has no .waypoint/pre-push")
	}

	runPrePushStub := func(t *testing.T, extraEnv ...string) []string {
		t.Helper()
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		gopathBin := filepath.Join(tmp, "gopath", "bin")
		for _, d := range []string{binDir, gopathBin} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		trace := filepath.Join(tmp, "trace.log")
		write := func(p, body string) {
			t.Helper()
			if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		write(filepath.Join(binDir, "git"), `#!/bin/sh
case "$1" in
  rev-parse) exit 0 ;;
  merge-base) echo deadbeef; exit 0 ;;
  diff) echo cmd/wp/slot.go; exit 0 ;;
  status) exit 0 ;;
esac
exit 0
`)
		write(filepath.Join(binDir, "go"), `#!/bin/sh
if [ "${1:-}" = "env" ] && [ "${2:-}" = "GOPATH" ]; then
  printf '%s\n' "`+filepath.Join(tmp, "gopath")+`"
  exit 0
fi
exit 0
`)
		write(filepath.Join(gopathBin, "golangci-lint"), "#!/bin/sh\nexit 0\n")
		write(filepath.Join(binDir, "wp"), `#!/bin/sh
if [ "${1:-}" = "slot" ] && [ "${2:-}" = "-h" ]; then exit 0; fi
printf 'wp GOFLAGS=%s %s\n' "${GOFLAGS-<unset>}" "$*" >> "$WP_TRACE"
exit 0
`)
		write(filepath.Join(binDir, "make"), `#!/bin/sh
printf 'make GOFLAGS=%s %s\n' "${GOFLAGS-<unset>}" "$*" >> "$WP_TRACE"
exit 0
`)
		cmd := exec.Command("sh", prePushScript)
		cmd.Env = append([]string{
			"PATH=" + binDir + ":/usr/bin:/bin",
			"HOME=" + tmp,
			"WP_TRACE=" + trace,
		}, extraEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf(".waypoint/pre-push failed: %v\n%s", err, out)
		}
		return readTraceLines(t, trace)
	}

	t.Run("pre-push wraps make prepush-go in wp slot and exports -trimpath", func(t *testing.T) {
		lines := runPrePushStub(t)
		if len(lines) != 1 || lines[0] != "wp GOFLAGS=-trimpath slot run tests -- make prepush-go" {
			t.Errorf("got %q, want one slotted make prepush-go with GOFLAGS=-trimpath", lines)
		}
	})

	t.Run("pre-push skips double slot when WAYPOINT_SLOTS_HELD has tests", func(t *testing.T) {
		lines := runPrePushStub(t, "WAYPOINT_SLOTS_HELD=tests=/tmp@1")
		if len(lines) != 1 || lines[0] != "make GOFLAGS=-trimpath prepush-go" {
			t.Errorf("got %q, want direct make prepush-go with GOFLAGS=-trimpath", lines)
		}
	})

	t.Run("pre-push falls back cleanly when wp is absent", func(t *testing.T) {
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		gopathBin := filepath.Join(tmp, "gopath", "bin")
		for _, d := range []string{binDir, gopathBin} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		trace := filepath.Join(tmp, "trace.log")
		write := func(p, body string) {
			t.Helper()
			if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		write(filepath.Join(binDir, "git"), "#!/bin/sh\ncase \"$1\" in merge-base) echo deadbeef;; diff) echo cmd/wp/slot.go;; esac; exit 0\n")
		write(filepath.Join(binDir, "go"), "#!/bin/sh\nif [ \"${1:-}\" = env ] && [ \"${2:-}\" = GOPATH ]; then printf '%s\\n' \""+filepath.Join(tmp, "gopath")+"\"; fi; exit 0\n")
		write(filepath.Join(gopathBin, "golangci-lint"), "#!/bin/sh\nexit 0\n")
		write(filepath.Join(binDir, "make"), "#!/bin/sh\nprintf 'make GOFLAGS=%s %s\\n' \"${GOFLAGS-<unset>}\" \"$*\" >> \"$WP_TRACE\"\nexit 0\n")
		cmd := exec.Command("sh", prePushScript)
		cmd.Env = []string{"PATH=" + binDir + ":/usr/bin:/bin", "HOME=" + tmp, "WP_TRACE=" + trace}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf(".waypoint/pre-push without wp failed: %v\n%s", err, out)
		}
		lines := readTraceLines(t, trace)
		if len(lines) != 1 || lines[0] != "make GOFLAGS=-trimpath prepush-go" {
			t.Errorf("without wp got %q, want direct make prepush-go with GOFLAGS=-trimpath", lines)
		}
	})

	t.Run("direct make prepush-go slots go vet and wplint when wp is on PATH", func(t *testing.T) {
		env, traceFile := stubLintEnv(t, true)
		// Drop WAYPOINT_SLOTS_HELD so Makefile computes SLOT = wp slot run tests --.
		var envNoHeld []string
		for _, kv := range env {
			if !strings.HasPrefix(kv, "WAYPOINT_SLOTS_HELD=") {
				envNoHeld = append(envNoHeld, kv)
			}
		}
		cmd := exec.Command("make", "prepush-go")
		cmd.Dir = repoRoot
		cmd.Env = envNoHeld
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("make prepush-go failed: %v\n%s", err, out)
		}
		lines := readTraceLines(t, traceFile)
		wpCalls := filterLines(lines, "wp slot run tests -- ")
		for _, wantSub := range []string{
			"wp slot run tests -- go vet ./cmd/... ./internal/... ./web",
			"wp slot run tests -- golangci-lint run ",
			"wp slot run tests -- go run ./cmd/wplint ./cmd/... ./internal/...",
			"wp slot run tests -- go run ./cmd/wplint repo -base origin/main",
		} {
			found := false
			for _, l := range wpCalls {
				if strings.Contains(l, wantSub) {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("direct make prepush-go missing slotted %q in %q", wantSub, wpCalls)
			}
		}
	})
}
