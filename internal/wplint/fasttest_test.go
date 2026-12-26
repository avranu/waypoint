package wplint_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
	"golang.org/x/tools/go/packages"

	"git.jmann.me/claude/waypoint/internal/wplint"
)

// TestFastTestScanParity verifies that running CoreLayers, SchemaChain, and
// TestEnv with -test=false + SetFastTestScan(true) produces the exact same
// diagnostics as full test-package type-checking on every fixture (WP-2308),
// including external _test packages, ranged TestMain negative cases, and
// //wplint:ignore waivers in *_test.go files.
func TestFastTestScanParity(t *testing.T) {
	dir := analysistest.TestData()
	t.Cleanup(wplint.SetCoreOrder("forge", "pr", "merge", "top"))
	wplint.SetFastTestScan(true)
	t.Cleanup(func() { wplint.SetFastTestScan(false) })

	cases := []struct {
		analyzer *analysis.Analyzer
		pkgs     []string
	}{
		{
			analyzer: wplint.SchemaChain,
			pkgs:     []string{"schemachain/internal/core", "schemachain/internal/core/dom"},
		},
		{
			analyzer: wplint.TestEnv,
			pkgs:     []string{"testenv/cli", "testenv/clean", "testenv/notests", "testenv/ranged"},
		},
		{
			analyzer: wplint.CoreLayers,
			pkgs: []string{
				"corelayers/internal/core",
				"corelayers/internal/core/kernel",
				"corelayers/internal/core/forge",
				"corelayers/internal/core/pr",
				"corelayers/internal/core/merge",
				"corelayers/internal/core/top",
				"corelayers/internal/core/stray",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.analyzer.Name, func(t *testing.T) {
			cfg := &packages.Config{
				Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
					packages.NeedImports | packages.NeedDeps | packages.NeedTypes |
					packages.NeedSyntax | packages.NeedTypesInfo | packages.NeedTypesSizes,
				Dir:   filepath.Join(dir, "src"),
				Env:   append(os.Environ(), "GOPATH="+dir, "GO111MODULE=off"),
				Tests: false,
			}
			pkgs, err := packages.Load(cfg, tc.pkgs...)
			if err != nil {
				t.Fatalf("packages.Load: %v", err)
			}
			got := map[string][]string{}
			for _, pkg := range pkgs {
				if len(pkg.Errors) > 0 {
					t.Fatalf("load %s: %v", pkg.PkgPath, pkg.Errors)
				}
				pass := &analysis.Pass{
					Analyzer:  tc.analyzer,
					Fset:      pkg.Fset,
					Files:     pkg.Syntax,
					Pkg:       pkg.Types,
					TypesInfo: pkg.TypesInfo,
					Report: func(d analysis.Diagnostic) {
						p := pkg.Fset.Position(d.Pos)
						k := fmt.Sprintf("%s:%d", p.Filename, p.Line)
						got[k] = append(got[k], d.Message)
					},
					ReadFile: os.ReadFile,
				}
				if _, err := tc.analyzer.Run(pass); err != nil {
					t.Fatalf("%s on %s: %v", tc.analyzer.Name, pkg.PkgPath, err)
				}
			}

			for _, p := range tc.pkgs {
				files, _ := filepath.Glob(filepath.Join(dir, "src", p, "*.go"))
				for _, name := range files {
					b, err := os.ReadFile(name) // #nosec G304 -- testdata fixture
					if err != nil {
						t.Fatal(err)
					}
					for i, line := range strings.Split(string(b), "\n") {
						m := wantRE.FindStringSubmatch(line)
						if m == nil {
							continue
						}
						k := fmt.Sprintf("%s:%d", name, i+1)
						for _, pat := range patRE.FindAllStringSubmatch(m[1], -1) {
							re := regexp.MustCompile(pat[1])
							j := slices.IndexFunc(got[k], re.MatchString)
							if j < 0 {
								t.Errorf("%s: no diagnostic matching %q", k, pat[1])
								continue
							}
							got[k] = slices.Delete(got[k], j, j+1)
						}
					}
				}
			}
			for k, msgs := range got {
				for _, m := range msgs {
					t.Errorf("%s: unexpected diagnostic %q", k, m)
				}
			}
		})
	}
}

// TestCmdWplintDefaultFastScanCatchesTestViolations runs the real cmd/wplint
// binary on a throwaway module to prove its default fast-test-scan mode catches
// violations in *_test.go (corelayers, testenv, schemachain) AND respects
// //wplint:ignore waivers in *_test.go without loading test packages into go/types.
func TestCmdWplintDefaultFastScanCatchesTestViolations(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "wplint")
	build := exec.Command("go", "build", "-o", bin, "../../cmd/wplint")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build cmd/wplint: %v\n%s", err, out)
	}

	mod := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		full := filepath.Join(mod, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/wpcheck\n\ngo 1.24\n")
	write("internal/core/core.go", "package core\n\nvar Unlisted = map[string]any{}\nfunc runChain(schema map[string]any) {}\nfunc Use() { runChain(Unlisted) }\n")
	write("internal/core/schema_strict_test.go", "package core\n\nimport \"testing\"\n\nfunc llmSchemas(t *testing.T) map[string]any { return nil }\n")
	write("internal/core/users/users.go", "package users\n")
	write("internal/core/users/bad_test.go", "package users_test\n\nimport _ \"example.com/wpcheck/internal/core\"\n")
	write("internal/core/users/waived_test.go", "package users\n\n//wplint:ignore corelayers test waiver\nimport _ \"example.com/wpcheck/internal/core\"\n")
	write("internal/cli/cli.go", "package cli\n\nimport \"os\"\n\nfunc Addr() string { return os.Getenv(\"WAYPOINT_SERVER\") }\n")
	write("internal/cli/cli_test.go", "package cli\n\nimport \"testing\"\n\nfunc TestAddr(t *testing.T) { _ = Addr() }\n")

	cmd := exec.Command(bin, "./...")
	cmd.Dir = mod
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected cmd/wplint to report violations, got exit 0:\n%s", out)
	}
	got := string(out)
	for _, want := range []string{
		"Unlisted is sent to a model but isn't in llmSchemas",
		"bad_test.go",
		"a package under internal/core must not import internal/core",
		"add a TestMain that clears WAYPOINT_SERVER and WAYPOINT_TOKEN",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("expected output to contain %q, got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "waived_test.go") {
		t.Errorf("expected waived_test.go to be waived, got:\n%s", got)
	}
}
