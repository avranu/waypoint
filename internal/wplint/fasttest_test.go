package wplint_test

import (
	"fmt"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
			type factKey struct {
				obj types.Object
				typ reflect.Type
			}
			facts := map[factKey]analysis.Fact{}
			targetSet := map[string]bool{}
			for _, pkg := range pkgs {
				targetSet[pkg.PkgPath] = true
			}
			visited := map[*packages.Package]bool{}
			var runPkg func(pkg *packages.Package)
			runPkg = func(pkg *packages.Package) {
				if visited[pkg] {
					return
				}
				visited[pkg] = true
				for _, imp := range pkg.Imports {
					runPkg(imp)
				}
				if len(pkg.Errors) > 0 {
					t.Fatalf("load %s: %v", pkg.PkgPath, pkg.Errors)
				}
				record := targetSet[pkg.PkgPath]
				pass := &analysis.Pass{
					Analyzer:  tc.analyzer,
					Fset:      pkg.Fset,
					Files:     pkg.Syntax,
					Pkg:       pkg.Types,
					TypesInfo: pkg.TypesInfo,
					Report: func(d analysis.Diagnostic) {
						if !record {
							return
						}
						p := pkg.Fset.Position(d.Pos)
						k := fmt.Sprintf("%s:%d", p.Filename, p.Line)
						got[k] = append(got[k], d.Message)
					},
					ExportObjectFact: func(obj types.Object, fact analysis.Fact) {
						facts[factKey{obj: obj, typ: reflect.TypeOf(fact)}] = fact
					},
					ImportObjectFact: func(obj types.Object, fact analysis.Fact) bool {
						f, ok := facts[factKey{obj: obj, typ: reflect.TypeOf(fact)}]
						if !ok {
							return false
						}
						reflect.ValueOf(fact).Elem().Set(reflect.ValueOf(f).Elem())
						return true
					},
					ReadFile: os.ReadFile,
				}
				if _, err := tc.analyzer.Run(pass); err != nil {
					t.Fatalf("%s on %s: %v", tc.analyzer.Name, pkg.PkgPath, err)
				}
			}
			for _, pkg := range pkgs {
				runPkg(pkg)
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

func buildWplintForTest(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "wplint")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/wplint")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build cmd/wplint: %v\n%s", err, out)
	}
	return bin
}

func writeModFile(t *testing.T, root, rel, body string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestCmdWplintFastScanTestOnlyPackagesAndBuildTags verifies 6640.1: default
// fast-test-scan mode catches violations in test-only packages (both internal
// and external _test) and honors -tags / GOFLAGS=-tags on build-guarded tests.
func TestCmdWplintFastScanTestOnlyPackagesAndBuildTags(t *testing.T) {
	bin := buildWplintForTest(t)

	t.Run("test-only packages", func(t *testing.T) {
		mod := t.TempDir()
		writeModFile(t, mod, "go.mod", "module example.com/wpcheck\n\ngo 1.24\n")
		writeModFile(t, mod, "internal/core/core.go", "package core\n")
		writeModFile(t, mod, "internal/core/onlyint/onlyint_test.go", "package onlyint\n\nimport _ \"example.com/wpcheck/internal/core\"\n")
		writeModFile(t, mod, "internal/core/onlyext/onlyext_test.go", "package onlyext_test\n\nimport _ \"example.com/wpcheck/internal/core\"\n")
		writeModFile(t, mod, "internal/onlyenv/env_test.go", "package onlyenv\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestEnv(t *testing.T) { _ = os.Getenv(\"WAYPOINT_SERVER\") }\n")

		cmd := exec.Command(bin, "./...")
		cmd.Dir = mod
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected violations in test-only packages, got exit 0:\n%s", out)
		}
		got := string(out)
		for _, want := range []string{
			"onlyint_test.go",
			"onlyext_test.go",
			"env_test.go",
			"add a TestMain that clears WAYPOINT_SERVER and WAYPOINT_TOKEN",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("expected output to contain %q, got:\n%s", want, got)
			}
		}
	})

	t.Run("build tags via CLI flag and GOFLAGS", func(t *testing.T) {
		mod := t.TempDir()
		writeModFile(t, mod, "go.mod", "module example.com/wpcheck\n\ngo 1.24\n")
		writeModFile(t, mod, "internal/core/core.go", "package core\n")
		writeModFile(t, mod, "internal/core/users/users.go", "package users\n")
		writeModFile(t, mod, "internal/core/users/integration_test.go", "//go:build integration\n\npackage users_test\n\nimport _ \"example.com/wpcheck/internal/core\"\n")

		// Without -tags=integration, the tagged file is excluded.
		cmd := exec.Command(bin, "./...")
		cmd.Dir = mod
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("expected exit 0 without -tags=integration, got %v:\n%s", err, out)
		}

		// With -tags=integration on CLI, the violation is caught.
		cmd = exec.Command(bin, "-tags=integration", "./...")
		cmd.Dir = mod
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "integration_test.go") {
			t.Fatalf("expected -tags=integration to flag integration_test.go, err=%v:\n%s", err, out)
		}

		// With GOFLAGS=-tags=integration, the violation is also caught.
		cmd = exec.Command(bin, "./...")
		cmd.Dir = mod
		cmd.Env = append(os.Environ(), "GOFLAGS=-tags=integration")
		out, err = cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "integration_test.go") {
			t.Fatalf("expected GOFLAGS=-tags=integration to flag integration_test.go, err=%v:\n%s", err, out)
		}
	})
}

// TestCmdWplintFastScanTestEnvScopingAndConsts verifies 6640.2: sibling-file
// test constants, function-local constants, local shadowing of constants / os /
// range vars, and external _test qualified constants (pkg.Const).
func TestCmdWplintFastScanTestEnvScopingAndConsts(t *testing.T) {
	bin := buildWplintForTest(t)

	mod := t.TempDir()
	writeModFile(t, mod, "go.mod", "module example.com/wpcheck\n\ngo 1.24\n")

	// 1. Sibling-file test constants clear TestMain cleanly (cross-file chain).
	writeModFile(t, mod, "internal/sibclean/sib.go", "package sibclean\n\nimport \"os\"\n\nfunc Addr() string { return os.Getenv(\"WAYPOINT_SERVER\") }\n")
	writeModFile(t, mod, "internal/sibclean/consts_a_test.go", "package sibclean\n\nconst envPrefix = \"WAYPOINT_\"\nconst envServer = envPrefix + \"SERVER\"\n")
	writeModFile(t, mod, "internal/sibclean/consts_b_test.go", "package sibclean\n\nconst envToken = envPrefix + \"TOKEN\"\n")
	writeModFile(t, mod, "internal/sibclean/main_test.go", "package sibclean\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) {\n\t_ = os.Unsetenv(envServer)\n\t_ = os.Unsetenv(envToken)\n\tos.Exit(m.Run())\n}\n")

	// 2. Sibling-file test constant read via os.Getenv without TestMain must flag.
	writeModFile(t, mod, "internal/sibread/sib.go", "package sibread\n")
	writeModFile(t, mod, "internal/sibread/consts_test.go", "package sibread\n\nconst secretKey = \"WAYPOINT_TOKEN\"\n")
	writeModFile(t, mod, "internal/sibread/use_test.go", "package sibread\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestUse(t *testing.T) { _ = os.Getenv(secretKey) }\n")

	// 3. Function-local const inside TestMain clears both vars cleanly.
	writeModFile(t, mod, "internal/localclean/local.go", "package localclean\n\nimport \"os\"\n\nfunc Addr() string { return os.Getenv(\"WAYPOINT_SERVER\") }\n")
	writeModFile(t, mod, "internal/localclean/local_test.go", "package localclean\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) {\n\tconst s = \"WAYPOINT_SERVER\"\n\tconst tok = \"WAYPOINT_TOKEN\"\n\tfor _, k := range []string{s, tok} {\n\t\t_ = os.Unsetenv(k)\n\t}\n\tos.Exit(m.Run())\n}\n")

	// 4. Local variable shadowing package const must NOT falsely clear or trigger.
	writeModFile(t, mod, "internal/shadowconst/shadow.go", "package shadowconst\n\nimport \"os\"\n\nconst ServerKey = \"WAYPOINT_SERVER\"\nconst TokenKey = \"WAYPOINT_TOKEN\"\n\nfunc Addr() string { return os.Getenv(ServerKey) }\n")
	writeModFile(t, mod, "internal/shadowconst/shadow_test.go", "package shadowconst\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) {\n\tServerKey := \"NOT_SERVER\"\n\tconst TokenKey = \"NOT_TOKEN\"\n\t_ = os.Unsetenv(ServerKey)\n\t_ = os.Unsetenv(TokenKey)\n\tos.Exit(m.Run())\n}\n")

	// 5. Shadowed os import name in TestMain must NOT count as clearing.
	writeModFile(t, mod, "internal/shadowos/shadow.go", "package shadowos\n\nimport \"os\"\n\nfunc Addr() string { return os.Getenv(\"WAYPOINT_SERVER\") }\n")
	writeModFile(t, mod, "internal/shadowos/shadow_test.go", "package shadowos\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\ntype fakeOS struct{}\nfunc (fakeOS) Unsetenv(string) error { return nil }\nfunc (fakeOS) Exit(int) {}\n\nfunc TestMain(m *testing.M) {\n\tvar _ = os.Getenv\n\tos := fakeOS{}\n\t_ = os.Unsetenv(\"WAYPOINT_SERVER\")\n\t_ = os.Unsetenv(\"WAYPOINT_TOKEN\")\n\tos.Exit(m.Run())\n}\n")

	// 6. Shadowed os import name in TestFoo must NOT falsely report a read.
	writeModFile(t, mod, "internal/shadowosread/shadow.go", "package shadowosread\n")
	writeModFile(t, mod, "internal/shadowosread/shadow_test.go", "package shadowosread\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\ntype fakeOS struct{}\nfunc (fakeOS) Getenv(string) string { return \"\" }\n\nfunc TestRead(t *testing.T) {\n\tvar _ = os.Environ\n\tos := fakeOS{}\n\t_ = os.Getenv(\"WAYPOINT_SERVER\")\n}\n")

	// 7. Shadowed range var in TestMain must NOT count as clearing.
	writeModFile(t, mod, "internal/shadowrange/shadow.go", "package shadowrange\n\nimport \"os\"\n\nfunc Addr() string { return os.Getenv(\"WAYPOINT_SERVER\") }\n")
	writeModFile(t, mod, "internal/shadowrange/shadow_test.go", "package shadowrange\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) {\n\tfor _, k := range []string{\"WAYPOINT_SERVER\", \"WAYPOINT_TOKEN\"} {\n\t\tk := \"OTHER\"\n\t\t_ = os.Unsetenv(k)\n\t}\n\tos.Exit(m.Run())\n}\n")

	// 8. External _test qualified constant read must be caught.
	writeModFile(t, mod, "internal/extread/ext.go", "package extread\n\nconst ServerKey = \"WAYPOINT_SERVER\"\n")
	writeModFile(t, mod, "internal/extread/ext_test.go", "package extread_test\n\nimport (\n\t\"os\"\n\t\"testing\"\n\n\t\"example.com/wpcheck/internal/extread\"\n)\n\nfunc TestExt(t *testing.T) { _ = os.Getenv(extread.ServerKey) }\n")

	// 9. External _test qualified constant in TestMain clears cleanly.
	writeModFile(t, mod, "internal/extclean/ext.go", "package extclean\n\nimport \"os\"\n\nconst ServerKey = \"WAYPOINT_SERVER\"\nconst TokenKey = \"WAYPOINT_TOKEN\"\n\nfunc Addr() string { return os.Getenv(ServerKey) }\n")
	writeModFile(t, mod, "internal/extclean/ext_test.go", "package extclean_test\n\nimport (\n\t\"os\"\n\t\"testing\"\n\n\tec \"example.com/wpcheck/internal/extclean\"\n)\n\nfunc TestMain(m *testing.M) {\n\t_ = os.Unsetenv(ec.ServerKey)\n\t_ = os.Unsetenv(ec.TokenKey)\n\tos.Exit(m.Run())\n}\n")

	cmd := exec.Command(bin, "./...")
	cmd.Dir = mod
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected violations, got exit 0:\n%s", out)
	}
	got := string(out)
	for _, want := range []string{
		"internal/sibread/use_test.go",
		"internal/shadowconst/shadow.go",
		"internal/shadowos/shadow.go",
		"internal/shadowrange/shadow.go",
		"internal/extread/ext_test.go",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("expected violation in %q, got:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{
		"internal/sibclean/",
		"internal/localclean/",
		"internal/shadowosread/",
		"internal/extclean/",
	} {
		if strings.Contains(got, unwanted) {
			t.Errorf("unexpected violation in %q:\n%s", unwanted, got)
		}
	}
}

// TestCmdWplintFastScanSchemaChainScopingAndExtTest verifies 6640.3: local
// shadowing inside llmSchemas does not hide an unlisted schema, and external
// _test selector references (pkg.Schema) are recognized when unshadowed.
func TestCmdWplintFastScanSchemaChainScopingAndExtTest(t *testing.T) {
	bin := buildWplintForTest(t)

	mod := t.TempDir()
	writeModFile(t, mod, "go.mod", "module example.com/wpcheck\n\ngo 1.24\n")

	// 1. Internal test shadowing unlisted schema via local var and parameter.
	writeModFile(t, mod, "internal/core/shadow/shadow.go", `package shadow

var Listed = map[string]any{}
var ShadowedByVar = map[string]any{}
var ShadowedByParam = map[string]any{}

func runChain(schema map[string]any) {}

func Use() {
	runChain(Listed)
	runChain(ShadowedByVar)
	runChain(ShadowedByParam)
}
`)
	writeModFile(t, mod, "internal/core/shadow/schema_test.go", `package shadow

import "testing"

func llmSchemas(ShadowedByParam *testing.T) map[string]any {
	_ = ShadowedByParam
	ShadowedByVar := map[string]any{}
	_ = ShadowedByVar
	return map[string]any{"listed": Listed}
}
`)

	// 2. External _test package listing exported schema via pkg.Schema (clean),
	//    while shadowing pkg in a block must NOT mark Unlisted as listed.
	writeModFile(t, mod, "internal/core/extschema/ext.go", `package extschema

var Listed = map[string]any{}
var Unlisted = map[string]any{}

func runChain(schema map[string]any) {}

func Use() {
	runChain(Listed)
	runChain(Unlisted)
}
`)
	writeModFile(t, mod, "internal/core/extschema/schema_test.go", `package extschema_test

import (
	"testing"

	"example.com/wpcheck/internal/core/extschema"
)

type fake struct{ Unlisted map[string]any }

func llmSchemas(t *testing.T) map[string]any {
	{
		extschema := fake{}
		_ = extschema.Unlisted
	}
	return map[string]any{"listed": extschema.Listed}
}
`)

	cmd := exec.Command(bin, "./...")
	cmd.Dir = mod
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected schemachain violations, got exit 0:\n%s", out)
	}
	got := string(out)
	for _, want := range []string{
		"ShadowedByVar is sent to a model but isn't in llmSchemas",
		"ShadowedByParam is sent to a model but isn't in llmSchemas",
		"Unlisted is sent to a model but isn't in llmSchemas",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("expected diagnostic %q, got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Listed is sent to a model") {
		t.Errorf("unexpected diagnostic for Listed:\n%s", got)
	}
}

// TestCmdWplintCrossPackageWriteClosureAndSchemaChain verifies end-to-end that
// cmd/wplint propagates writeclosure and schemachain facts across packages
// under internal/core (WP-2042).
func TestCmdWplintCrossPackageWriteClosureAndSchemaChain(t *testing.T) {
	bin := buildWplintForTest(t)

	mod := t.TempDir()
	writeModFile(t, mod, "go.mod", "module example.com/wpcheck\n\ngo 1.24\n")
	writeModFile(t, mod, "internal/core/kernel/kernel.go", `package kernel

import "context"

type Actor struct{}
type Tx struct{}
func (t *Tx) Audit() {}
type Kernel struct{}
func (k *Kernel) Write(ctx context.Context, a *Actor, f func(*Tx) error) error { return f(&Tx{}) }
func (k *Kernel) Audit(ctx context.Context, a *Actor) { _ = k.Write(ctx, a, func(t *Tx) error { t.Audit(); return nil }) }
`)
	writeModFile(t, mod, "internal/core/ai/ai.go", `package ai

type Client struct{}
func (c *Client) RunChain(prompt string, schema map[string]any) error { return nil }
func (c *Client) Ask(schema map[string]any) error { return c.RunChain("p", schema) }
`)
	writeModFile(t, mod, "internal/core/sub/sub.go", `package sub

import (
	"context"
	"net"

	"example.com/wpcheck/internal/core/kernel"
)

func DialOut() { _, _ = net.Dial("tcp", "example.invalid:80") }
func NestedAudit(ctx context.Context, k *kernel.Kernel) { k.Audit(ctx, nil) }
`)
	writeModFile(t, mod, "internal/core/core.go", `package core

import (
	"context"

	"example.com/wpcheck/internal/core/ai"
	"example.com/wpcheck/internal/core/kernel"
	"example.com/wpcheck/internal/core/sub"
)

var Listed = map[string]any{}
var Unlisted = map[string]any{}

type Service struct {
	k  *kernel.Kernel
	ai *ai.Client
}

func (s *Service) UseAI() error {
	_ = s.ai.RunChain("p", Listed)
	return s.ai.Ask(Unlisted)
}

func (s *Service) UseWrite(ctx context.Context) error {
	return s.k.Write(ctx, nil, func(t *kernel.Tx) error {
		sub.DialOut()
		sub.NestedAudit(ctx, s.k)
		return nil
	})
}
`)
	writeModFile(t, mod, "internal/core/schema_test.go", `package core

import "testing"

func llmSchemas(t *testing.T) map[string]any { return map[string]any{"listed": Listed} }
`)

	cmd := exec.Command(bin, "./...")
	cmd.Dir = mod
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected cross-package violations, got exit 0:\n%s", out)
	}
	got := string(out)
	for _, want := range []string{
		"Unlisted is sent to a model but isn't in llmSchemas",
		"DialOut reaches a network dial (DialOut → Dial) inside Kernel.Write",
		"NestedAudit opens a nested write (NestedAudit → Kernel.Audit) inside Kernel.Write",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("expected output to contain %q, got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Listed is sent to a model") {
		t.Errorf("unexpected diagnostic for Listed:\n%s", got)
	}
}
