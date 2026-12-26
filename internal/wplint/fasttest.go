package wplint

import (
	"bytes"
	"go/ast"
	"go/build"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"golang.org/x/tools/go/analysis"
)

var fastTestScan atomic.Bool

// SetFastTestScan controls whether test-aware analyzers (corelayers,
// schemachain, testenv) inspect sibling *_test.go files via lightweight AST
// parsing when the analysis pass was loaded with -test=false. cmd/wplint turns
// this on by default so go/packages does not parse and type-check hundreds of
// thousands of test lines twice (WP-2308).
func SetFastTestScan(on bool) { fastTestScan.Store(on) }

func fastTestScanEnabled() bool { return fastTestScan.Load() }

// matchingTestFiles returns the build-matching *_test.go paths in the same
// directory as pass's non-test files.
func matchingTestFiles(pass *analysis.Pass) []string {
	var dir string
	for _, f := range pass.Files {
		if tf := pass.Fset.File(f.Pos()); tf != nil && tf.Name() != "" {
			dir = filepath.Dir(tf.Name())
			break
		}
	}
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		ok, err := build.Default.MatchFile(dir, e.Name())
		if err != nil || !ok {
			continue
		}
		out = append(out, filepath.Join(dir, e.Name()))
	}
	sort.Strings(out)
	return out
}

// scanTestFilesForCoreLayers parses only the imports and comments of sibling
// *_test.go files (both internal and external _test packages) so CoreLayers
// checks test imports without loading test packages into go/types.
func scanTestFilesForCoreLayers(pass *analysis.Pass, r *reporter, check func(*ast.File)) {
	for _, path := range matchingTestFiles(pass) {
		src, err := os.ReadFile(path) // #nosec G304 -- path comes from os.ReadDir on the package directory
		if err != nil {
			continue
		}
		f, err := parser.ParseFile(pass.Fset, path, src, parser.ImportsOnly|parser.ParseComments)
		if err != nil {
			continue
		}
		r.addFileWithSrc(f, src)
		check(f)
	}
}

// scanTestFilesForSchemaChain checks whether the package directory has any
// matching *_test.go files and, if any defines llmSchemas, records the
// package-level objects referenced in its body.
func scanTestFilesForSchemaChain(pass *analysis.Pass, listed map[types.Object]bool) bool {
	files := matchingTestFiles(pass)
	if len(files) == 0 {
		return false
	}
	scope := pass.Pkg.Scope()
	for _, path := range files {
		src, err := os.ReadFile(path) // #nosec G304 -- path comes from os.ReadDir on the package directory
		if err != nil || !bytes.Contains(src, []byte("llmSchemas")) {
			continue
		}
		f, err := parser.ParseFile(pass.Fset, path, src, 0)
		if err != nil {
			continue
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil || fd.Recv != nil || fd.Name.Name != "llmSchemas" {
				continue
			}
			var walkSchema func(ast.Node)
			walkSchema = func(n ast.Node) {
				ast.Inspect(n, func(m ast.Node) bool {
					switch m := m.(type) {
					case *ast.SelectorExpr:
						// Walk X only; Sel is a field/method name, not a package-level identifier.
						walkSchema(m.X)
						return false
					case *ast.KeyValueExpr:
						// Walk Value; for map literals Key may be a const/var, for struct literals Key is a field name.
						if _, isIdent := m.Key.(*ast.Ident); !isIdent {
							walkSchema(m.Key)
						}
						walkSchema(m.Value)
						return false
					case *ast.Ident:
						if obj := scope.Lookup(m.Name); pkgLevel(obj) {
							listed[obj] = true
						}
					}
					return true
				})
			}
			walkSchema(fd.Body)
		}
	}
	return true
}

type parsedTestFile struct {
	file *ast.File
	src  []byte
}

// scanTestFilesForTestEnv checks sibling *_test.go files for TestMain env
// clearing and WAYPOINT_SERVER / WAYPOINT_TOKEN reads without type-checking
// test packages.
func scanTestFilesForTestEnv(pass *analysis.Pass, cleared map[string]bool) (hasTests bool, firstRead token.Pos, extraFiles []parsedTestFile) {
	files := matchingTestFiles(pass)
	if len(files) == 0 {
		return false, token.NoPos, nil
	}
	pkgConsts := map[string]string{}
	scope := pass.Pkg.Scope()
	for _, name := range scope.Names() {
		if c, ok := scope.Lookup(name).(*types.Const); ok && c.Val() != nil && c.Val().Kind() == constant.String {
			pkgConsts[name] = constant.StringVal(c.Val())
		}
	}
	var candidates []struct {
		path string
		src  []byte
	}
	for _, path := range files {
		src, err := os.ReadFile(path) // #nosec G304 -- path comes from os.ReadDir on the package directory
		if err != nil {
			continue
		}
		if bytes.Contains(src, []byte("TestMain")) {
			f, err := parser.ParseFile(pass.Fset, path, src, parser.ParseComments)
			if err != nil {
				continue
			}
			extraFiles = append(extraFiles, parsedTestFile{file: f, src: src})
			osNames, dotOS := osImportNames(f)
			if len(osNames) == 0 && !dotOS {
				continue
			}
			consts := fileStringConsts(f, pkgConsts)
			for _, d := range f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				if fd.Recv == nil && fd.Name.Name == "TestMain" {
					collectClearedAST(fd, osNames, dotOS, consts, cleared)
				}
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok || len(call.Args) == 0 {
						return true
					}
					if !isOSCallAST(call, osNames, dotOS, "Getenv", "LookupEnv") {
						return true
					}
					if s, ok := astConstString(call.Args[0], consts); ok && prodEnv[s] && (firstRead == token.NoPos || call.Pos() < firstRead) {
						firstRead = call.Pos()
					}
					return true
				})
			}
			continue
		}
		if bytes.Contains(src, []byte("WAYPOINT_SERVER")) ||
			bytes.Contains(src, []byte("WAYPOINT_TOKEN")) ||
			bytes.Contains(src, []byte("Getenv")) ||
			bytes.Contains(src, []byte("LookupEnv")) ||
			bytes.Contains(src, []byte("wplint:ignore")) {
			candidates = append(candidates, struct {
				path string
				src  []byte
			}{path, src})
		}
	}
	// If TestMain already clears both prod env vars, runTestEnv can never report
	// a finding; skip parsing remaining *_test.go files that mention them.
	if cleared["WAYPOINT_SERVER"] && cleared["WAYPOINT_TOKEN"] {
		return true, token.NoPos, nil
	}
	for _, c := range candidates {
		f, err := parser.ParseFile(pass.Fset, c.path, c.src, parser.ParseComments)
		if err != nil {
			continue
		}
		extraFiles = append(extraFiles, parsedTestFile{file: f, src: c.src})
		osNames, dotOS := osImportNames(f)
		if len(osNames) == 0 && !dotOS {
			continue
		}
		consts := fileStringConsts(f, pkgConsts)
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				if !isOSCallAST(call, osNames, dotOS, "Getenv", "LookupEnv") {
					return true
				}
				if s, ok := astConstString(call.Args[0], consts); ok && prodEnv[s] && (firstRead == token.NoPos || call.Pos() < firstRead) {
					firstRead = call.Pos()
				}
				return true
			})
		}
	}
	return true, firstRead, extraFiles
}

func osImportNames(f *ast.File) (names map[string]bool, dot bool) {
	names = map[string]bool{}
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != "os" {
			continue
		}
		switch {
		case imp.Name == nil:
			names["os"] = true
		case imp.Name.Name == ".":
			dot = true
		case imp.Name.Name != "_":
			names[imp.Name.Name] = true
		}
	}
	return names, dot
}

func fileStringConsts(f *ast.File, base map[string]string) map[string]string {
	out := make(map[string]string, len(base))
	for k, v := range base {
		out[k] = v
	}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) != len(vs.Values) {
				continue
			}
			for i, id := range vs.Names {
				if s, ok := astConstString(vs.Values[i], out); ok {
					out[id.Name] = s
				}
			}
		}
	}
	return out
}

func astConstString(e ast.Expr, consts map[string]string) (string, bool) {
	switch x := ast.Unparen(e).(type) {
	case *ast.BasicLit:
		if x.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(x.Value)
		return s, err == nil
	case *ast.Ident:
		s, ok := consts[x.Name]
		return s, ok
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			return "", false
		}
		l, lok := astConstString(x.X, consts)
		r, rok := astConstString(x.Y, consts)
		if lok && rok {
			return l + r, true
		}
	}
	return "", false
}

func isOSCallAST(call *ast.CallExpr, osNames map[string]bool, dotOS bool, want ...string) bool {
	match := func(name string) bool {
		for _, w := range want {
			if name == w {
				return true
			}
		}
		return false
	}
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.SelectorExpr:
		id, ok := ast.Unparen(fun.X).(*ast.Ident)
		return ok && osNames[id.Name] && match(fun.Sel.Name)
	case *ast.Ident:
		return dotOS && match(fun.Name)
	}
	return false
}

func unsetsRangeVarAST(rng *ast.RangeStmt, osNames map[string]bool, dotOS bool) bool {
	v, ok := rng.Value.(*ast.Ident)
	if !ok || v.Name == "_" {
		return false
	}
	found := false
	ast.Inspect(rng.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found || len(call.Args) != 1 || !isOSCallAST(call, osNames, dotOS, "Unsetenv") {
			return !found
		}
		if id, ok := ast.Unparen(call.Args[0]).(*ast.Ident); ok && id.Name == v.Name {
			found = true
		}
		return !found
	})
	return found
}

func collectClearedAST(fd *ast.FuncDecl, osNames map[string]bool, dotOS bool, consts map[string]string, cleared map[string]bool) {
	unsets := false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if isOSCallAST(call, osNames, dotOS, "Clearenv") {
				for k := range prodEnv {
					cleared[k] = true
				}
			}
			if isOSCallAST(call, osNames, dotOS, "Unsetenv") {
				unsets = true
				if len(call.Args) == 1 {
					if s, ok := astConstString(call.Args[0], consts); ok {
						cleared[s] = true
					}
				}
			}
		}
		return true
	})
	if !unsets {
		return
	}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		rng, ok := n.(*ast.RangeStmt)
		if !ok {
			return true
		}
		lit, ok := rng.X.(*ast.CompositeLit)
		if !ok || !unsetsRangeVarAST(rng, osNames, dotOS) {
			return true
		}
		for _, e := range lit.Elts {
			if s, ok := astConstString(e, consts); ok {
				cleared[s] = true
			}
		}
		return true
	})
}
