package cilint

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// skipWithoutForgejo skips a test that reads .forgejo/: forge-sync strips it from the
// public mirror, whose GitHub runners run this package's tests too (WP-1624).
func skipWithoutForgejo(t *testing.T) {
	t.Helper()
	if _, err := os.Stat("../../.forgejo"); os.IsNotExist(err) {
		t.Skip("the mirror's checkout has no .forgejo/ (WP-1624)")
	}
}

// TestRepoShardMatrices guards this repository's own ci.yml (WP-313, WP-314):
// a job that runs one shard of a split suite names the shard count in
// env.SHARDS and lists the shards in its matrix, and the two must agree.
// A matrix missing shard 3 of 4 would still go green, with a quarter of the
// tests never run.
func TestRepoShardMatrices(t *testing.T) {
	skipWithoutForgejo(t)
	src, err := os.ReadFile("../../.forgejo/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			Env      map[string]string `yaml:"env"`
			Strategy struct {
				Matrix struct {
					Shard []int `yaml:"shard"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(src, &wf); err != nil {
		t.Fatal(err)
	}
	sharded := 0
	for id, j := range wf.Jobs {
		shards := j.Strategy.Matrix.Shard
		if len(shards) == 0 {
			continue
		}
		sharded++
		n, err := strconv.Atoi(j.Env["SHARDS"])
		if err != nil || n != len(shards) {
			t.Errorf("job %s: env.SHARDS is %q but the matrix has %d shards", id, j.Env["SHARDS"], len(shards))
			continue
		}
		for i, s := range shards {
			if s != i+1 {
				t.Errorf("job %s: matrix.shard must be 1..%d in order, got %v", id, n, shards)
				break
			}
		}
	}
	if sharded < 2 {
		t.Errorf("want the backend and e2e shard jobs in ci.yml, found %d sharded jobs", sharded)
	}
}

// TestRepoForgejoEventNames: this repository's workflows run on Forgejo, so a
// condition on a field or action only GitHub sends is a job that never skips
// or never runs, with nothing to show for it (WP-174, WP-536); and a
// permissions: block is ignored, with a warning on every job (WP-289).
func TestRepoForgejoEventNames(t *testing.T) {
	skipWithoutForgejo(t)
	files, err := filepath.Glob("../../.forgejo/workflows/*.y*ml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows found: %v", err)
	}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range Lint(f, src) {
			if x.Rule == RuleFgEvent || x.Rule == RuleFgPerms {
				t.Error(x)
			}
		}
	}
}

// TestRepoHeavyJobImage guards the CI job image (WP-402): every heavy job runs
// in the same image, from the repository `make ci-image` pushes to, pinned by
// digest as well as tag. A tag can be pushed again by any holder of the
// account; the digest ci.yml names can't change under it.
func TestRepoHeavyJobImage(t *testing.T) {
	skipWithoutForgejo(t)
	src, err := os.ReadFile("../../.forgejo/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			RunsOn    string `yaml:"runs-on"`
			Container struct {
				Image string `yaml:"image"`
			} `yaml:"container"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(src, &wf); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("../../.forgejo/ci-image/build.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^REPO=(\S+)$`).FindSubmatch(script)
	if m == nil {
		t.Fatal(".forgejo/ci-image/build.sh has no REPO=… line")
	}
	repo := string(m[1])
	pinned := regexp.MustCompile(`^` + regexp.QuoteMeta(repo) + `:[0-9a-f]{12}@sha256:[0-9a-f]{64}$`)
	image, heavy := "", 0
	for id, j := range wf.Jobs {
		if !strings.Contains(j.RunsOn, "forgejo-ci-heavy") {
			continue
		}
		heavy++
		got := j.Container.Image
		if !pinned.MatchString(got) {
			t.Errorf("job %s: container.image is %q; want %s:<tag>@sha256:<digest> (make ci-image writes it)", id, got, repo)
			continue
		}
		if image == "" {
			image = got
		} else if got != image {
			t.Errorf("job %s runs in %s, another heavy job in %s: make ci-image pins them all to one", id, got, image)
		}
	}
	if heavy < 3 {
		t.Errorf("want the three heavy jobs in ci.yml, found %d", heavy)
	}
}

// repoModes reads the git index modes of this repository's tracked files.
func repoModes(t *testing.T) ModeFunc {
	t.Helper()
	cmd := exec.Command("git", "ls-files", "-s")
	cmd.Dir = "../.."
	b, err := cmd.Output()
	if err != nil {
		t.Skipf("no git index to read: %v", err)
	}
	return ParseLsFiles(string(b))
}

// TestRepoScriptsExecutable: every script this repository's workflows and
// Makefiles run by path is committed executable (WP-950).
func TestRepoScriptsExecutable(t *testing.T) {
	mode := repoModes(t)
	files, _ := filepath.Glob("../../.forgejo/workflows/*.y*ml")
	gh, _ := filepath.Glob("../../.github/workflows/*.y*ml")
	files = append(files, gh...)
	mk, _ := filepath.Glob("../../*.mk")
	files = append(files, mk...)
	files = append(files, "../../Makefile")
	if len(files) < 2 {
		t.Fatal("no workflows or Makefile found")
	}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel("../..", f)
		for _, x := range ScriptModes(rel, src, mode) {
			t.Error(x)
		}
	}
}

// TestRepoGitHubWorkflows guards the workflows GitHub's hosted runners run on
// the public mirror (WP-1624). The repository is public, so they hold no
// secret, never run a pull request's code (pull_request_target would with
// write access; pull_request waits until a check there gates), ask for
// GitHub's own runners only, and start read-only. forge-sync strips .forgejo/
// from what GitHub gets, so a step that names it has nothing to run; and each
// job says it is GitHub's, since Forgejo has no runner with these labels.
func TestRepoGitHubWorkflows(t *testing.T) {
	files, err := filepath.Glob("../../.github/workflows/*.y*ml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no GitHub workflows found: %v", err)
	}
	actions, _ := filepath.Glob("../../.github/actions/*/action.y*ml")
	for _, f := range files {
		if strings.HasSuffix(f, ".yaml") {
			t.Errorf("%s: name it .yml, since actionlint runs on *.yml only", f)
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range GitHubWorkflowProblems(f, src) {
			t.Error(p)
		}
	}
	for _, f := range actions {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range GitHubFileProblems(f, src) {
			t.Error(p)
		}
	}
}

// github-ci writes the e2e shard count three times: the manual run's choices,
// the matrix each choice gets, and the SHARDS the checks are dealt by. A
// matrix shorter than SHARDS goes green with part of the suite never run.
func TestRepoGitHubShardCounts(t *testing.T) {
	src, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range githubShardProblems(src) {
		t.Error(p)
	}
	good := string(src)
	for name, bad := range map[string]string{
		"fallback differs from default": strings.Replace(good, "inputs.e2e_shards || '4'", "inputs.e2e_shards || '3'", 1),
		"matrix misses a shard":         strings.Replace(good, "'[1, 2, 3, 4]'", "'[1, 2, 3]'", 1),
		"choice without a matrix":       strings.Replace(good, "options: ['4', '8']", "options: ['4', '8', '12']", 1),
		"long matrix misses a shard":    strings.Replace(good, "'[1, 2, 3, 4, 5, 6, 7, 8]'", "'[1, 2, 3, 4, 5, 6, 8]'", 1),
	} {
		if bad == good {
			t.Errorf("%s: the fixture changed nothing; ci.yml's wording moved", name)
		} else if len(githubShardProblems([]byte(bad))) == 0 {
			t.Errorf("%s: want a problem, got none", name)
		}
	}
}

func githubShardProblems(src []byte) []string {
	var wf struct {
		On struct {
			Dispatch struct {
				Inputs map[string]struct {
					Options []string `yaml:"options"`
					Default string   `yaml:"default"`
				} `yaml:"inputs"`
			} `yaml:"workflow_dispatch"`
		} `yaml:"on"`
		Jobs map[string]struct {
			Strategy struct {
				Matrix struct {
					Shard string `yaml:"shard"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
			Env map[string]string `yaml:"env"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(src, &wf); err != nil {
		return []string{err.Error()}
	}
	in, job := wf.On.Dispatch.Inputs["e2e_shards"], wf.Jobs["e2e"]
	var out []string
	if want := "${{ inputs.e2e_shards || '" + in.Default + "' }}"; job.Env["SHARDS"] != want {
		out = append(out, fmt.Sprintf("e2e: env.SHARDS is %q, want %q (the input's default)", job.Env["SHARDS"], want))
	}
	list := func(n int) string {
		var s []string
		for i := 1; i <= n; i++ {
			s = append(s, strconv.Itoa(i))
		}
		return "'[" + strings.Join(s, ", ") + "]'"
	}
	def, _ := strconv.Atoi(in.Default)
	want := "${{ fromJSON("
	for _, o := range in.Options {
		if n, _ := strconv.Atoi(o); o != in.Default {
			want += "inputs.e2e_shards == '" + o + "' && " + list(n) + " || "
		}
	}
	want += list(def) + ") }}"
	if job.Strategy.Matrix.Shard != want {
		out = append(out, fmt.Sprintf("e2e: matrix.shard is %q, want %q (one list per choice of e2e_shards)", job.Strategy.Matrix.Shard, want))
	}
	return out
}

// TestRepoHeavyTestsMatchWeights keeps the packages `wp test` runs by file
// (.waypoint/heavy-tests, WP-1875) the packages CI deals out by test name
// (gotest-weights.txt): the two lists name the same heavy packages, so a
// package that grows heavy for one doesn't stay whole for the other.
func TestRepoHeavyTestsMatchWeights(t *testing.T) {
	skipWithoutForgejo(t)
	weights, err := os.ReadFile("../../.forgejo/scripts/gotest-weights.txt")
	if err != nil {
		t.Fatal(err)
	}
	heavy, err := os.ReadFile("../../.waypoint/heavy-tests")
	if err != nil {
		t.Fatal(err)
	}
	fromWeights := map[string]bool{}
	for _, l := range strings.Split(string(weights), "\n") {
		if f := strings.Fields(l); len(f) >= 3 && !strings.HasPrefix(f[0], "#") {
			fromWeights[f[1]] = true
		}
	}
	fromHeavy := map[string]bool{}
	for _, l := range strings.Split(string(heavy), "\n") {
		if l, _, _ = strings.Cut(l, "#"); strings.TrimSpace(l) != "" {
			fromHeavy[strings.TrimSpace(l)] = true
		}
	}
	for p := range fromWeights {
		if !fromHeavy[p] {
			t.Errorf("%s has tests weighed in gotest-weights.txt but isn't in .waypoint/heavy-tests", p)
		}
	}
	for p := range fromHeavy {
		if !fromWeights[p] {
			t.Errorf("%s is in .waypoint/heavy-tests but has no tests weighed in gotest-weights.txt", p)
		}
	}
	if len(fromWeights) == 0 {
		t.Error("gotest-weights.txt names no package")
	}
}

// TestRepoWholeTargetsExportTestAll keeps make check-all and make test-all
// running everything when typed directly: they export WP_TEST_ALL=1, which
// stops the tests slot from narrowing their go test to the diff (WP-1877).
func TestRepoWholeTargetsExportTestAll(t *testing.T) {
	mk, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"check-all", "test-all"} {
		found := false
		for _, l := range strings.Split(string(mk), "\n") {
			head, rest, ok := strings.Cut(l, ":")
			if ok && !strings.HasPrefix(l, "\t") && slices.Contains(strings.Fields(head), target) && regexp.MustCompile(`^\s*export WP_TEST_ALL\s*:?=\s*1\s*$`).MatchString(rest) {
				found = true
			}
		}
		if !found {
			t.Errorf("make %s must export WP_TEST_ALL=1 (a line %q), or the tests slot narrows its go test", target, target+": export WP_TEST_ALL = 1")
		}
	}
}

// TestRepoShardWaitsForCoreBuildBeforeOtherCompiles exercises the non-race
// test-binary build path of .forgejo/scripts/gotest-shard.sh with a stub `go`
// binary and proves that `go test -c ... ./internal/core` completes before
// plain `go build ./internal/core`, `go test -c ... ./cmd/wp`, or rest-package
// tests start (WP-2213).
func TestRepoShardWaitsForCoreBuildBeforeOtherCompiles(t *testing.T) {
	skipWithoutForgejo(t)
	tmp := t.TempDir()
	traceFile := filepath.Join(tmp, "trace.log")
	stubGo := filepath.Join(tmp, "go")
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("locate go binary: %v", err)
	}
	script := `#!/bin/bash
set -euo pipefail
trace="${WP_SHARD_TRACE:?}"
real_go="` + realGo + `"
if [ "${1:-}" = "list" ]; then
  exec "$real_go" "$@"
fi
if [ "${1:-}" = "test" ] && [ "${2:-}" = "-c" ]; then
  out=""
  pkg=""
  prev=""
  for a in "$@"; do
    if [ "$prev" = "-o" ]; then out="$a"; fi
    prev="$a"
    pkg="$a"
  done
  echo "start test-c $pkg" >> "$trace"
  if [ "$pkg" = "./internal/core" ]; then
    sleep 0.15
  fi
  cat > "$out" <<'EOF'
#!/bin/bash
exit 0
EOF
  chmod +x "$out"
  echo "end test-c $pkg" >> "$trace"
  exit 0
fi
if [ "${1:-}" = "build" ]; then
  echo "start build ${*: -1}" >> "$trace"
  exit 0
fi
if [ "${1:-}" = "test" ]; then
  echo "start test ${*: -1}" >> "$trace"
  exit 0
fi
exec "$real_go" "$@"
`
	if err := os.WriteFile(stubGo, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", ".forgejo/scripts/gotest-shard.sh", "2", "3", "-timeout", "30m", "-cover")
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(),
		"PATH="+tmp+string(os.PathListSeparator)+os.Getenv("PATH"),
		"WP_SHARD_TRACE="+traceFile,
		"CORE_LANES=2",
		"WP_LANES=2",
		"SHARD_JOBS=2",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("gotest-shard.sh failed: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(traceFile)
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	coreEnd := slices.Index(lines, "end test-c ./internal/core")
	if coreEnd < 0 {
		t.Fatalf("expected core test-binary compile in trace, got:\n%s", raw)
	}
	for i, line := range lines {
		if i >= coreEnd {
			break
		}
		if strings.HasPrefix(line, "start build ") || strings.HasPrefix(line, "start test-c ./cmd/wp") || strings.HasPrefix(line, "start test ") {
			t.Fatalf("other compile/test %q started before core.test finished:\n%s", line, raw)
		}
	}
}

// TestRepoLintBoundsGolangciMemory checks that CI's lint workflow sets a
// bounded GOMEMLIMIT (explicit MiB/GiB literal or cgroup-derived fallback in
// [1 GiB, 5 GiB]) on its golangci-lint invocation (WP-2490), and exercises the
// checker's error branches against negative fixtures.
func TestRepoLintBoundsGolangciMemory(t *testing.T) {
	skipWithoutForgejo(t)
	src, err := os.ReadFile("../../.forgejo/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range lintMemoryProblems(src) {
		t.Error(p)
	}

	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "missing lint job",
			yaml:    "jobs:\n  other:\n    steps: []\n",
			wantErr: "no lint job",
		},
		{
			name:    "missing golangci-lint step",
			yaml:    "jobs:\n  lint:\n    steps:\n      - name: noop\n        run: echo ok\n",
			wantErr: "no step running golangci-lint run",
		},
		{
			name:    "unbounded invocation",
			yaml:    "jobs:\n  lint:\n    steps:\n      - name: lint\n        run: golangci-lint run ./...\n",
			wantErr: "without GOMEMLIMIT",
		},
		{
			name:    "commented out GOMEMLIMIT ignored",
			yaml:    "jobs:\n  lint:\n    steps:\n      - name: lint\n        run: |\n          # GOMEMLIMIT=3500MiB golangci-lint run ./...\n          golangci-lint run ./...\n",
			wantErr: "without GOMEMLIMIT",
		},
		{
			name:    "bare integer rejected",
			yaml:    "jobs:\n  lint:\n    steps:\n      - name: lint\n        run: GOMEMLIMIT=3500 golangci-lint run ./...\n",
			wantErr: "invalid GOMEMLIMIT",
		},
		{
			name:    "invalid unit rejected",
			yaml:    "jobs:\n  lint:\n    steps:\n      - name: lint\n        run: GOMEMLIMIT=4G golangci-lint run ./...\n",
			wantErr: "invalid GOMEMLIMIT",
		},
		{
			name:    "too large rejected",
			yaml:    "jobs:\n  lint:\n    steps:\n      - name: lint\n        run: GOMEMLIMIT=8GiB golangci-lint run ./...\n",
			wantErr: "outside [1GiB, 5GiB]",
		},
		{
			name:    "too small rejected",
			yaml:    "jobs:\n  lint:\n    steps:\n      - name: lint\n        run: GOMEMLIMIT=512MiB golangci-lint run ./...\n",
			wantErr: "outside [1GiB, 5GiB]",
		},
		{
			name:    "inline overrides job env with bad value",
			yaml:    "jobs:\n  lint:\n    env:\n      GOMEMLIMIT: 3GiB\n    steps:\n      - name: lint\n        run: GOMEMLIMIT=99GiB golangci-lint run ./...\n",
			wantErr: "outside [1GiB, 5GiB]",
		},
		{
			name: "export on prior line accepted",
			yaml: "jobs:\n  lint:\n    steps:\n      - name: lint\n        run: |\n          export GOMEMLIMIT=3GiB\n          golangci-lint run ./...\n",
		},
		{
			name: "step env accepted",
			yaml: "jobs:\n  lint:\n    steps:\n      - name: lint\n        env:\n          GOMEMLIMIT: 3500MiB\n        run: golangci-lint run ./...\n",
		},
		{
			name: "cgroup variable with valid fallback accepted",
			yaml: "jobs:\n  lint:\n    steps:\n      - name: lint\n        run: |\n          mem_mib=3500\n          GOMEMLIMIT=\"${mem_mib}MiB\" golangci-lint run ./...\n",
		},
		{
			name:    "cgroup variable with out-of-range fallback rejected",
			yaml:    "jobs:\n  lint:\n    steps:\n      - name: lint\n        run: |\n          mem_mib=8192\n          GOMEMLIMIT=\"${mem_mib}MiB\" golangci-lint run ./...\n",
			wantErr: "outside [1GiB, 5GiB]",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probs := lintMemoryProblems([]byte(tc.yaml))
			if tc.wantErr == "" {
				if len(probs) != 0 {
					t.Errorf("want no problems, got %v", probs)
				}
				return
			}
			for _, p := range probs {
				if strings.Contains(p, tc.wantErr) {
					return
				}
			}
			t.Errorf("want problem containing %q, got %v", tc.wantErr, probs)
		})
	}
}

func lintMemoryProblems(src []byte) []string {
	var wf struct {
		Jobs map[string]struct {
			Env   map[string]string `yaml:"env"`
			Steps []struct {
				Name string            `yaml:"name"`
				Env  map[string]string `yaml:"env"`
				Run  string            `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(src, &wf); err != nil {
		return []string{err.Error()}
	}
	lintJob, ok := wf.Jobs["lint"]
	if !ok {
		return []string{"ci.yml has no lint job"}
	}
	exportMem := regexp.MustCompile(`(?m)^[^#\n]*\bexport\s+GOMEMLIMIT=(\S+)`)
	inlineMem := regexp.MustCompile(`(?m)^[^#\n]*\bGOMEMLIMIT=(\S+)[^\n]*\bgolangci-lint\s+run\b`)
	varAssign := regexp.MustCompile(`(?m)^[^#\n]*\b([A-Za-z_][A-Za-z0-9_]*)=([0-9]+)\b`)
	memVal := regexp.MustCompile(`^([1-9][0-9]*)(MiB|GiB)$`)
	varRef := regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)\}(MiB|GiB)$`)

	var out []string
	found := false
	for _, s := range lintJob.Steps {
		if !strings.Contains(s.Run, "golangci-lint run") {
			continue
		}
		found = true
		val := lintJob.Env["GOMEMLIMIT"]
		if v := s.Env["GOMEMLIMIT"]; v != "" {
			val = v
		}
		if m := exportMem.FindStringSubmatch(s.Run); m != nil {
			val = m[1]
		}
		if m := inlineMem.FindStringSubmatch(s.Run); m != nil {
			val = m[1]
		}
		val = strings.Trim(val, `"'`)
		if val == "" {
			out = append(out, fmt.Sprintf("lint step %q runs golangci-lint without GOMEMLIMIT (WP-2490)", s.Name))
			continue
		}
		if m := varRef.FindStringSubmatch(val); m != nil {
			// Resolve fallback assignment like `mem_mib=3500` in the same step.
			resolved := ""
			for _, am := range varAssign.FindAllStringSubmatch(s.Run, -1) {
				if am[1] == m[1] {
					resolved = am[2] + m[2]
					break
				}
			}
			val = resolved
		}
		m := memVal.FindStringSubmatch(val)
		if m == nil {
			out = append(out, fmt.Sprintf("lint step %q sets invalid GOMEMLIMIT=%q (want explicit MiB or GiB like 3500MiB or 4GiB)", s.Name, val))
			continue
		}
		n, _ := strconv.Atoi(m[1])
		mib := n
		if m[2] == "GiB" {
			mib = n * 1024
		}
		if mib < 1024 || mib > 5*1024 {
			out = append(out, fmt.Sprintf("lint step %q sets GOMEMLIMIT=%s (%d MiB), outside [1GiB, 5GiB]", s.Name, val, mib))
		}
	}
	if !found {
		out = append(out, "lint job in ci.yml has no step running golangci-lint run")
	}
	return out
}

func effectiveGoVersion(goMod []byte) string {
	if m := regexp.MustCompile(`(?m)^toolchain go([0-9][0-9.]*)\s*$`).FindSubmatch(goMod); m != nil {
		return string(m[1])
	}
	if m := regexp.MustCompile(`(?m)^go ([0-9][0-9.]*)\s*$`).FindSubmatch(goMod); m != nil {
		return string(m[1])
	}
	return ""
}

// TestRepoDockerfileGoVersion guards deploy/Dockerfile against silently building
// production images with a cached older Go patch release: docker-library/golang
// sets GOTOOLCHAIN=local, so a floating minor tag (golang:1.27-alpine) ignores a
// go.mod toolchain bump when the deploy host already has that tag cached (WP-2330).
func TestRepoDockerfileGoVersion(t *testing.T) {
	goMod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	want := effectiveGoVersion(goMod)
	if want == "" {
		t.Fatal("go.mod has no go or toolchain version")
	}
	df, err := os.ReadFile("../../deploy/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^FROM\s+golang:(\S+)`).FindSubmatch(df)
	if m == nil {
		t.Fatal("deploy/Dockerfile has no FROM golang:... line")
	}
	wantTag := want + "-alpine"
	if got := string(m[1]); got != wantTag {
		t.Errorf("deploy/Dockerfile uses golang:%s, want golang:%s (matches go.mod effective Go %s)", got, wantTag, want)
	}
}

// TestRepoCIImageBuildReadsToolchain ensures .forgejo/ci-image/build.sh reads
// go.mod's toolchain directive ahead of the go directive so stale-image checks
// and `make ci-image` match actions/setup-go (WP-2330).
func TestRepoCIImageBuildReadsToolchain(t *testing.T) {
	skipWithoutForgejo(t)
	script, err := os.ReadFile("../../.forgejo/ci-image/build.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?ms)^go_version\(\)\s*\{.*?^\}`).Find(script)
	if m == nil {
		t.Fatal(".forgejo/ci-image/build.sh has no go_version() function")
	}
	runGoVersion := func(dir string) string {
		t.Helper()
		cmd := exec.Command("bash", "-c", string(m)+"\ngo_version\n")
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go_version() in %s: %v", dir, err)
		}
		return strings.TrimSpace(string(out))
	}

	goMod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := runGoVersion("../.."), effectiveGoVersion(goMod); got != want {
		t.Errorf("repo go_version() = %q, want %q", got, want)
	}

	for _, tc := range []struct {
		name  string
		goMod string
		want  string
	}{
		{name: "toolchain overrides go", goMod: "module x\n\ngo 1.27.4\n\ntoolchain go1.27.5\n", want: "1.27.5"},
		{name: "go only", goMod: "module x\n\ngo 1.27.5\n", want: "1.27.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(tc.goMod), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := runGoVersion(dir); got != tc.want {
				t.Errorf("go_version() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestFakeGoHelper is invoked as a subprocess via a 2-line fake `go` shim by
// TestRepoCrossBuildsDefaultSequential (standard os/exec TestHelperProcess
// pattern). It reports each `go build` to an in-process HTTP coordinator so
// concurrency assertions are synchronized deterministically in Go rather than
// via shell sleeps or marker-file polling.
func TestFakeGoHelper(t *testing.T) {
	coordURL := os.Getenv("WP_FAKE_GO_URL")
	if coordURL == "" {
		return
	}
	args := flag.Args()
	if len(args) > 0 && args[0] == "build" {
		var out string
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "-o" {
				out = args[i+1]
			}
		}
		req, err := http.NewRequestWithContext(
			context.Background(),
			http.MethodGet,
			coordURL+"/build?goos="+url.QueryEscape(os.Getenv("GOOS")),
			nil,
		)
		if err != nil {
			fmt.Fprintf(os.Stderr, "fake go request: %v\n", err)
			os.Exit(2)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "fake go coordinator: %v\n", err)
			os.Exit(2)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			fmt.Fprintf(os.Stderr, "simulated compile failure for %s/%s\n", os.Getenv("GOOS"), os.Getenv("GOARCH"))
			os.Exit(1)
		}
		if out != "" && out != "/dev/null" {
			if err := os.WriteFile(out, []byte("stub\n"), 0o755); err != nil {
				fmt.Fprintf(os.Stderr, "write stub output: %v\n", err)
				os.Exit(2)
			}
		}
	}
	os.Exit(0)
}

type fakeGoCoordinator struct {
	srv       *httptest.Server
	mu        sync.Mutex
	active    int
	maxActive int
	total     int
	batchCh   chan struct{}
	arrived   int
	timedOut  bool
}

// newFakeGoCoordinator starts an in-process HTTP coordinator for fake `go build`
// invocations. When barrier > 1, each batch of `barrier` concurrent builds
// rendezvouses on batchCh so no peer can exit before all peers are active at
// once (immune to OS scheduling delays), then holds for `hold` before releasing
// so any excess concurrent build (> barrier) is recorded in maxActive. When
// barrier <= 1, each build holds for `hold` to expose accidental parallelism.
func newFakeGoCoordinator(t *testing.T, failGOOS string, barrier int, hold time.Duration) *fakeGoCoordinator {
	t.Helper()
	c := &fakeGoCoordinator{batchCh: make(chan struct{})}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failGOOS != "" && r.URL.Query().Get("goos") == failGOOS {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		c.mu.Lock()
		c.active++
		c.total++
		if c.active > c.maxActive {
			c.maxActive = c.active
		}
		if barrier <= 1 {
			c.mu.Unlock()
			select {
			case <-time.After(hold):
			case <-r.Context().Done():
			}
			c.mu.Lock()
			c.active--
			c.mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}
		if c.timedOut {
			c.active--
			c.mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}
		c.arrived++
		ch := c.batchCh
		isLast := c.arrived == barrier
		if isLast {
			c.arrived = 0
			c.batchCh = make(chan struct{})
		}
		c.mu.Unlock()

		if isLast {
			select {
			case <-time.After(hold):
			case <-r.Context().Done():
			}
			close(ch)
		} else {
			select {
			case <-ch:
			case <-time.After(15 * time.Second):
				c.mu.Lock()
				c.timedOut = true
				c.mu.Unlock()
			case <-r.Context().Done():
			}
		}

		c.mu.Lock()
		c.active--
		c.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *fakeGoCoordinator) stats() (maxActive, total int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.maxActive, c.total
}

// TestRepoCrossBuildsDefaultSequential guards cmd/wp/build-all.sh and
// Makefile's cross-check target against running multiple GOOS/GOARCH compiles
// of cmd/wp concurrently by default: cmd/wp imports internal/core (~300k+ lines,
// 4.33 GiB RSS per compile), so parallel cross-compiles OOM-killed CI release
// jobs (WP-2937).
func TestRepoCrossBuildsDefaultSequential(t *testing.T) {
	selfBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	stubGo := filepath.Join(tmp, "go")
	if err := os.WriteFile(stubGo, []byte("#!/bin/sh\nexec \"$WP_FAKE_GO_BIN\" -test.run='^TestFakeGoHelper$' -- \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	baseEnv := func(coordURL string) []string {
		out := make([]string, 0, len(os.Environ())+3)
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "BUILD_JOBS=") {
				out = append(out, kv)
			}
		}
		return append(out,
			"PATH="+tmp+string(os.PathListSeparator)+os.Getenv("PATH"),
			"WP_FAKE_GO_BIN="+selfBin,
			"WP_FAKE_GO_URL="+coordURL,
		)
	}

	t.Run("build-all.sh defaults to sequential", func(t *testing.T) {
		coord := newFakeGoCoordinator(t, "", 1, 200*time.Millisecond)
		outDir := filepath.Join(tmp, "cli-seq")
		cmd := exec.Command("sh", "cmd/wp/build-all.sh", outDir, "v0.0.0-test")
		cmd.Dir = "../.."
		cmd.Env = append(baseEnv(coord.srv.URL),
			"WP_TARGETS=linux/amd64 darwin/arm64 windows/amd64",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build-all.sh failed: %v\n%s", err, out)
		}
		maxActive, total := coord.stats()
		if maxActive != 1 || total != 5 {
			t.Fatalf("default build-all.sh peak concurrency = %d (total %d), want 1 (total 5)", maxActive, total)
		}
		for _, want := range []string{"wp-linux-amd64", "wp-darwin-arm64", "wp-windows-amd64.exe", "waypoint-sandboxd-linux-amd64", "waypoint-sandboxd-linux-arm64", "SHA256SUMS"} {
			if _, err := os.Stat(filepath.Join(outDir, want)); err != nil {
				t.Errorf("missing output %s: %v", want, err)
			}
		}
	})

	t.Run("build-all.sh honors BUILD_JOBS override", func(t *testing.T) {
		coord := newFakeGoCoordinator(t, "", 2, 50*time.Millisecond)
		outDir := filepath.Join(tmp, "cli-par")
		cmd := exec.Command("sh", "cmd/wp/build-all.sh", outDir, "v0.0.0-test")
		cmd.Dir = "../.."
		cmd.Env = append(baseEnv(coord.srv.URL),
			// Run 6 targets (4 wp + 2 sandboxd = 3 pairs of 2) and assert exact
			// peak concurrency == 2 (neither serial 1 nor unbounded 3+).
			"WP_TARGETS=linux/amd64 darwin/arm64 windows/amd64 windows/arm64",
			"BUILD_JOBS=2",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build-all.sh with BUILD_JOBS=2 failed: %v\n%s", err, out)
		}
		maxActive, total := coord.stats()
		if maxActive != 2 || total != 6 {
			t.Fatalf("BUILD_JOBS=2 peak concurrency = %d (total %d), want 2 (total 6)", maxActive, total)
		}
	})

	t.Run("build-all.sh propagates failing target", func(t *testing.T) {
		coord := newFakeGoCoordinator(t, "darwin", 1, 10*time.Millisecond)
		outDir := filepath.Join(tmp, "cli-fail")
		cmd := exec.Command("sh", "cmd/wp/build-all.sh", outDir, "v0.0.0-test")
		cmd.Dir = "../.."
		cmd.Env = append(baseEnv(coord.srv.URL),
			"WP_TARGETS=linux/amd64 darwin/arm64",
		)
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("build-all.sh succeeded despite failing darwin target:\n%s", out)
		}
	})

	t.Run("build-all.sh rejects invalid BUILD_JOBS", func(t *testing.T) {
		for _, bad := range []string{"abc", "0", "-1", "00"} {
			t.Run(bad, func(t *testing.T) {
				coord := newFakeGoCoordinator(t, "", 1, 10*time.Millisecond)
				outDir := filepath.Join(tmp, "cli-bad-"+bad)
				cmd := exec.Command("sh", "cmd/wp/build-all.sh", outDir, "v0.0.0-test")
				cmd.Dir = "../.."
				cmd.Env = append(baseEnv(coord.srv.URL),
					"WP_TARGETS=linux/amd64 darwin/arm64",
					"BUILD_JOBS="+bad,
				)
				if out, err := cmd.CombinedOutput(); err == nil {
					t.Fatalf("build-all.sh succeeded with invalid BUILD_JOBS=%q:\n%s", bad, out)
				}
				if _, total := coord.stats(); total != 0 {
					t.Fatalf("build-all.sh with invalid BUILD_JOBS=%q launched %d go builds, want 0", bad, total)
				}
			})
		}
	})

	t.Run("Makefile cross-check runs sequentially and propagates failure", func(t *testing.T) {
		// Static check runs in every environment (even without make installed):
		// verify the cross-check recipe builds both targets without backgrounding (&).
		mk, err := os.ReadFile("../../Makefile")
		if err != nil {
			t.Fatal(err)
		}
		var recipe []string
		inTarget := false
		for _, line := range strings.Split(string(mk), "\n") {
			if strings.HasPrefix(line, "cross-check:") {
				inTarget = true
				continue
			}
			if inTarget {
				if strings.HasPrefix(line, "\t") {
					recipe = append(recipe, strings.TrimSpace(line))
				} else if strings.TrimSpace(line) != "" {
					break
				}
			}
		}
		joined := strings.Join(recipe, "\n")
		if !strings.Contains(joined, "GOOS=windows") || !strings.Contains(joined, "GOOS=darwin") {
			t.Fatalf("Makefile cross-check recipe missing windows/darwin builds:\n%s", joined)
		}
		for _, line := range recipe {
			if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "@#") {
				continue
			}
			if strings.Contains(line, "go build") && strings.Contains(line, "&") {
				t.Fatalf("Makefile cross-check recipe backgrounds go build:\n%s", line)
			}
		}

		// Live execution check whenever make is installed.
		if _, err := exec.LookPath("make"); err != nil {
			t.Log("make not installed; verified Makefile cross-check recipe statically only")
			return
		}
		coord := newFakeGoCoordinator(t, "", 1, 200*time.Millisecond)
		cmd := exec.Command("make", "--no-print-directory", "cross-check")
		cmd.Dir = "../.."
		cmd.Env = baseEnv(coord.srv.URL)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("make cross-check failed: %v\n%s", err, out)
		}
		if strings.TrimSpace(string(out)) != "" {
			t.Fatalf("make cross-check produced unexpected output (help says no output):\n%s", out)
		}
		maxActive, total := coord.stats()
		if maxActive != 1 || total != 2 {
			t.Fatalf("make cross-check peak concurrency = %d (total %d), want 1 (total 2)", maxActive, total)
		}

		failCoord := newFakeGoCoordinator(t, "darwin", 1, 10*time.Millisecond)
		failCmd := exec.Command("make", "--no-print-directory", "cross-check")
		failCmd.Dir = "../.."
		failCmd.Env = baseEnv(failCoord.srv.URL)
		if out, err := failCmd.CombinedOutput(); err == nil {
			t.Fatalf("make cross-check succeeded despite failing darwin build:\n%s", out)
		}
	})
}

// TestRepoLintCrossRunsAfterWplintAndSast guards .forgejo/workflows/ci.yml's
// lint job against overlapping cmd/wp cross-compiles (>4 GiB RSS) with wplint
// and gosec (~4.5 GiB RSS), which spiked container RSS past 7 GiB (WP-2937).
func TestRepoLintCrossRunsAfterWplintAndSast(t *testing.T) {
	t.Run("repo ci.yml", func(t *testing.T) {
		skipWithoutForgejo(t)
		src, err := os.ReadFile("../../.forgejo/workflows/ci.yml")
		if err != nil {
			t.Fatal(err)
		}
		if probs := lintCrossOrderProblems(src); len(probs) != 0 {
			t.Errorf("ci.yml lint cross ordering violations:\n  %s", strings.Join(probs, "\n  "))
		}
	})

	t.Run("rejects overlapping cross", func(t *testing.T) {
		bad := []byte(`jobs:
  lint:
    steps:
      - name: lint step 2
        run: |
          make sast &
          p_sast=$!
          (GOOS=windows go build ./cmd/wp) &
          p_cross=$!
          wait "$p_wplint"
          wait "$p_sast"
          wait "$p_cross"
`)
		if probs := lintCrossOrderProblems(bad); len(probs) == 0 {
			t.Fatalf("expected lintCrossOrderProblems to flag overlapping cross subshell")
		}
	})
}

func lintCrossOrderProblems(src []byte) []string {
	var wf struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `yaml:"name"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(src, &wf); err != nil {
		return []string{err.Error()}
	}
	lintJob, ok := wf.Jobs["lint"]
	if !ok {
		return []string{"ci.yml has no lint job"}
	}
	for _, s := range lintJob.Steps {
		if !strings.Contains(s.Run, "make sast") || !strings.Contains(s.Run, "GOOS=windows") {
			continue
		}
		wplintWait := strings.Index(s.Run, `wait "$p_wplint"`)
		sastWait := strings.Index(s.Run, `wait "$p_sast"`)
		crossStart := strings.Index(s.Run, "GOOS=windows")
		var probs []string
		if wplintWait < 0 || wplintWait > crossStart {
			probs = append(probs, fmt.Sprintf("lint step %q starts cross-compile before waiting for wplint (WP-2937)", s.Name))
		}
		if sastWait < 0 || sastWait > crossStart {
			probs = append(probs, fmt.Sprintf("lint step %q starts cross-compile before waiting for sast (WP-2937)", s.Name))
		}
		return probs
	}
	return []string{"lint job in ci.yml has no step running both make sast and GOOS=windows cross-check"}
}

// TestRepoAudit7262_ConflictGateAndDraftScoping verifies 7262.3, 7262.6, 7262.11, and 7262.24:
//  1. Conflict preflight runs for all pull_request events (not just WIP: drafts)
//     and heavy jobs skip via needs.current.result == 'failure' (since failed
//     Forgejo/GHA jobs do not publish outputs), with tested marked continue-on-error.
//  2. Draft-scoping excludes testdata/ directories and checks that at least one
//     .go file still exists in each directory before passing it to linters.
//  3. gotest-shard.sh honors NO_COVER=1 with EVIDENCE=1 (omits -coverprofile and -cover).
func TestRepoAudit7262_ConflictGateAndDraftScoping(t *testing.T) {
	skipWithoutForgejo(t)
	src, err := os.ReadFile("../../.forgejo/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			If    string `yaml:"if"`
			Steps []struct {
				ID              string `yaml:"id"`
				If              string `yaml:"if"`
				ContinueOnError bool   `yaml:"continue-on-error"`
				Run             string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(src, &wf); err != nil {
		t.Fatal(err)
	}
	cur := wf.Jobs["current"]
	// 7319.2: jobs.current.if must NOT gate opened/synchronized/reopened behind
	// WIP:, otherwise steps.conflict is unreachable on non-draft PR pushes.
	if strings.Contains(cur.If, "('opened'") || strings.Contains(cur.If, "reopened') && startsWith(github.event.pull_request.title, 'WIP:')") {
		t.Errorf("jobs.current.if must allow non-WIP opened/synchronized/reopened PR events so steps.conflict runs on non-draft PRs (7319.2): %s", cur.If)
	}
	var foundConflict, foundTested bool
	for _, s := range cur.Steps {
		if s.ID == "conflict" {
			foundConflict = true
			if strings.Contains(s.If, "WIP:") {
				t.Errorf("steps.conflict must run for non-WIP PRs too (7262.6), got if: %s", s.If)
			}
		}
		if s.ID == "tested" {
			foundTested = true
			if !s.ContinueOnError {
				t.Errorf("steps.tested should have continue-on-error: true so only steps.conflict fails current on pull_request (7262.3)")
			}
		}
	}
	if !foundConflict || !foundTested {
		t.Fatalf("missing conflict (%v) or tested (%v) step in current job", foundConflict, foundTested)
	}
	for _, jobName := range []string{"backend-shard", "backend", "lint", "e2e-shard", "e2e"} {
		jobIf := wf.Jobs[jobName].If
		if !strings.Contains(jobIf, "github.event_name == 'pull_request' && needs.current.result == 'failure'") {
			t.Errorf("job %q if condition must gate on pull_request && needs.current.result == 'failure' (7262.3): %s", jobName, jobIf)
		}
	}
	// Verify draft_scoped excludes testdata/ and empty .go-less dirs (7262.11).
	lintJob := wf.Jobs["lint"]
	scopedSteps := 0
	for _, s := range lintJob.Steps {
		if !strings.Contains(s.Run, "draft_scoped=1") {
			continue
		}
		scopedSteps++
		if !strings.Contains(s.Run, "testdata") {
			t.Errorf("draft_scoped lint step must exclude testdata/ directories (7262.11)")
		}
		if !strings.Contains(s.Run, "*.go") || !strings.Contains(s.Run, "compgen -G") {
			t.Errorf("draft_scoped lint step must verify directory still contains .go files via compgen -G (7262.11)")
		}
	}
	if scopedSteps < 2 {
		t.Errorf("expected at least 2 draft_scoped steps in lint job, got %d", scopedSteps)
	}

	// Verify NO_COVER=1 with EVIDENCE=1 in gotest-shard.sh omits -cover and -coverprofile (7262.24).
	tmp := t.TempDir()
	traceFile := filepath.Join(tmp, "go_args.log")
	stubGo := filepath.Join(tmp, "go")
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("locate go: %v", err)
	}
	script := `#!/bin/bash
set -euo pipefail
real_go="` + realGo + `"
if [ "${1:-}" = "list" ]; then
  exec "$real_go" "$@"
fi
echo "GO_CALL: $*" >> "${WP_NOCOVER_TRACE:?}"
if [ "${1:-}" = "test" ] && [ "${2:-}" = "-c" ]; then
  out=""
  prev=""
  for a in "$@"; do
    if [ "$prev" = "-o" ]; then out="$a"; fi
    prev="$a"
  done
  cat > "$out" <<'EOF'
#!/bin/bash
echo "BIN_CALL: $*" >> "${WP_NOCOVER_TRACE:?}"
exit 0
EOF
  chmod +x "$out"
  exit 0
fi
exit 0
`
	if err := os.WriteFile(stubGo, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", ".forgejo/scripts/gotest-shard.sh", "1", "3", "-timeout", "30m")
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(),
		"PATH="+tmp+string(os.PathListSeparator)+os.Getenv("PATH"),
		"WP_NOCOVER_TRACE="+traceFile,
		"EVIDENCE=1",
		"NO_COVER=1",
		"CORE_LANES=1",
		"WP_LANES=1",
		"SHARD_JOBS=1",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("gotest-shard.sh with NO_COVER=1 failed: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(traceFile)
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	trace := string(raw)
	if strings.Contains(trace, "-cover") {
		t.Fatalf("expected NO_COVER=1 to omit all -cover/-coverprofile flags, got:\n%s", trace)
	}
}
