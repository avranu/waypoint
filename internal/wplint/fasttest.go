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
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"golang.org/x/tools/go/analysis"
)

var (
	fastTestScan atomic.Bool

	fastTestTagsMu  sync.RWMutex
	fastTestTagsSet bool
	fastTestTags    []string
)

// SetFastTestScan controls whether test-aware analyzers (corelayers,
// schemachain, testenv) inspect sibling *_test.go files via lightweight AST
// parsing when the analysis pass was loaded with -test=false. cmd/wplint turns
// this on by default so go/packages does not parse and type-check hundreds of
// thousands of test lines twice (WP-2308).
func SetFastTestScan(on bool) { fastTestScan.Store(on) }

func fastTestScanEnabled() bool { return fastTestScan.Load() }

// SetFastTestBuildTags sets explicit build tags used when matching *_test.go
// files during fast test scanning, overriding any -tags value in GOFLAGS.
func SetFastTestBuildTags(tags []string) {
	fastTestTagsMu.Lock()
	fastTestTagsSet = true
	fastTestTags = slices.Clone(tags)
	fastTestTagsMu.Unlock()
}

// ClearFastTestBuildTags removes any explicit build tags override so fast test
// scanning falls back to GOFLAGS and build.Default.
func ClearFastTestBuildTags() {
	fastTestTagsMu.Lock()
	fastTestTagsSet = false
	fastTestTags = nil
	fastTestTagsMu.Unlock()
}

// ParseBuildTags splits a Go -tags value (comma- or whitespace-separated) into
// individual build tag names.
func ParseBuildTags(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || unicode.IsSpace(r)
	})
}

func fastTestBuildContext() build.Context {
	ctx := build.Default
	fastTestTagsMu.RLock()
	set := fastTestTagsSet
	explicit := slices.Clone(fastTestTags)
	fastTestTagsMu.RUnlock()
	if set {
		ctx.BuildTags = append(slices.Clone(ctx.BuildTags), explicit...)
		return ctx
	}
	if tags := parseGoFlagsTags(os.Getenv("GOFLAGS")); len(tags) > 0 {
		ctx.BuildTags = append(slices.Clone(ctx.BuildTags), tags...)
	}
	return ctx
}

// parseGoFlagsTags extracts the last -tags / --tags flag from a GOFLAGS string
// using Go's shell-like single/double quote splitting rules.
func parseGoFlagsTags(goflags string) []string {
	tokens := splitGoFlags(goflags)
	var val string
	var found bool
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case strings.HasPrefix(tok, "-tags="):
			val, found = strings.TrimPrefix(tok, "-tags="), true
		case strings.HasPrefix(tok, "--tags="):
			val, found = strings.TrimPrefix(tok, "--tags="), true
		case (tok == "-tags" || tok == "--tags") && i+1 < len(tokens):
			i++
			val, found = tokens[i], true
		}
	}
	if !found {
		return nil
	}
	return ParseBuildTags(val)
}

func splitGoFlags(s string) []string {
	var out []string
	var cur strings.Builder
	inTok := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
			inTok = true
		case ' ', '\t', '\n', '\r':
			if inTok {
				out = append(out, cur.String())
				cur.Reset()
				inTok = false
			}
		default:
			cur.WriteByte(c)
			inTok = true
		}
	}
	if inTok {
		out = append(out, cur.String())
	}
	return out
}

// passPkgDir returns the filesystem directory for pass, including test-only
// packages where pass.Files is empty under -test=false.
func passPkgDir(pass *analysis.Pass) string {
	for _, f := range pass.Files {
		if tf := pass.Fset.File(f.Pos()); tf != nil && tf.Name() != "" {
			return filepath.Dir(tf.Name())
		}
	}
	for _, p := range pass.OtherFiles {
		if p != "" {
			return filepath.Dir(p)
		}
	}
	for _, p := range pass.IgnoredFiles {
		if p != "" {
			return filepath.Dir(p)
		}
	}
	pkgPath := strings.TrimSuffix(pass.Pkg.Path(), "_test")
	if pass.Module != nil && pass.Module.Dir != "" && pass.Module.Path != "" {
		if pkgPath == pass.Module.Path {
			return pass.Module.Dir
		}
		if rel, ok := strings.CutPrefix(pkgPath, pass.Module.Path+"/"); ok {
			return filepath.Join(pass.Module.Dir, filepath.FromSlash(rel))
		}
	}
	for _, gp := range filepath.SplitList(build.Default.GOPATH) {
		if gp == "" {
			continue
		}
		cand := filepath.Join(gp, "src", filepath.FromSlash(pkgPath))
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			return cand
		}
	}
	return ""
}

// matchingTestFiles returns the build-matching *_test.go paths in pass's
// package directory, honoring active build tags and test-only packages.
func matchingTestFiles(pass *analysis.Pass) []string {
	dir := passPkgDir(pass)
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	bctx := fastTestBuildContext()
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		ok, err := bctx.MatchFile(dir, e.Name())
		if err != nil || !ok {
			continue
		}
		out = append(out, filepath.Join(dir, e.Name()))
	}
	sort.Strings(out)
	return out
}

// --- Lexical scope & import helpers for fast AST test scanning ---

type bindKind uint8

const (
	bindOther  bindKind = iota + 1 // var, param, receiver, result, type, range var, non-string const
	bindConst                      // string constant with known value
	bindImport                     // file-level non-dot import
)

type astBinding struct {
	id         int
	kind       bindKind
	val        string
	importPath string
}

type astScopes struct {
	frames []map[string]astBinding
	nextID int
}

func (s *astScopes) push() {
	s.frames = append(s.frames, map[string]astBinding{})
}

func (s *astScopes) pop() {
	s.frames = s.frames[:len(s.frames)-1]
}

func (s *astScopes) bind(name string, b astBinding) int {
	if name == "" || name == "_" {
		return 0
	}
	s.nextID++
	b.id = s.nextID
	s.frames[len(s.frames)-1][name] = b
	return b.id
}

func (s *astScopes) lookup(name string) (astBinding, bool) {
	for i := len(s.frames) - 1; i >= 0; i-- {
		if b, ok := s.frames[i][name]; ok {
			return b, true
		}
	}
	return astBinding{}, false
}

func (s *astScopes) bindFieldList(fl *ast.FieldList) {
	if fl == nil {
		return
	}
	for _, field := range fl.List {
		for _, id := range field.Names {
			s.bind(id.Name, astBinding{kind: bindOther})
		}
	}
}

type fileImports struct {
	byName map[string]string // local import ident -> import path
	dots   []string          // dot-imported paths
	dotOS  bool
}

func parseFileImports(f *ast.File, pass *analysis.Pass) fileImports {
	fi := fileImports{byName: map[string]string{}}
	knownPkgNames := map[string]string{
		"os":            "os",
		pass.Pkg.Path(): pass.Pkg.Name(),
	}
	for _, imp := range pass.Pkg.Imports() {
		knownPkgNames[imp.Path()] = imp.Name()
	}
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p == "" {
			continue
		}
		switch {
		case imp.Name == nil:
			name := knownPkgNames[p]
			if name == "" {
				name = defaultImportName(p)
			}
			fi.byName[name] = p
		case imp.Name.Name == ".":
			fi.dots = append(fi.dots, p)
			if p == "os" {
				fi.dotOS = true
			}
		case imp.Name.Name != "_":
			fi.byName[imp.Name.Name] = p
		}
	}
	return fi
}

func defaultImportName(impPath string) string {
	base := path.Base(impPath)
	if len(base) >= 2 && base[0] == 'v' {
		if _, err := strconv.Atoi(base[1:]); err == nil {
			dir := path.Dir(impPath)
			if dir != "." && dir != "/" {
				base = path.Base(dir)
			}
		}
	}
	return base
}

func (fi fileImports) bindInto(sc *astScopes) {
	sc.push()
	for name, p := range fi.byName {
		sc.bind(name, astBinding{kind: bindImport, importPath: p})
	}
}

func (fi fileImports) dotImports(impPath string) bool {
	return slices.Contains(fi.dots, impPath)
}

func (fi fileImports) importsOS() bool {
	if fi.dotOS {
		return true
	}
	for _, p := range fi.byName {
		if p == "os" {
			return true
		}
	}
	return false
}

// walkChildren invokes fn once for each direct AST child of n without
// descending further into that child.
func walkChildren(n ast.Node, fn func(ast.Node)) {
	ast.Inspect(n, func(child ast.Node) bool {
		if child == nil || child == n {
			return true
		}
		fn(child)
		return false
	})
}

type scopedWalkHooks struct {
	evalConst func(ast.Expr, *astScopes) (string, bool)
	onNode    func(ast.Node, *astScopes) bool
	onRange   func(rng *ast.RangeStmt, scBefore *astScopes, valBindID int, scAfter *astScopes)
}

func walkFuncScoped(fd *ast.FuncDecl, sc *astScopes, hooks scopedWalkHooks) {
	sc.push()
	sc.bindFieldList(fd.Recv)
	sc.bindFieldList(fd.Type.TypeParams)
	sc.bindFieldList(fd.Type.Params)
	sc.bindFieldList(fd.Type.Results)
	walkStmtListScoped(fd.Body.List, sc, hooks)
	sc.pop()
}

func walkStmtListScoped(stmts []ast.Stmt, sc *astScopes, hooks scopedWalkHooks) {
	for _, st := range stmts {
		walkNodeScoped(st, sc, hooks)
	}
}

func walkNodeScoped(n ast.Node, sc *astScopes, hooks scopedWalkHooks) {
	if n == nil {
		return
	}
	switch x := n.(type) {
	case *ast.BlockStmt:
		sc.push()
		walkStmtListScoped(x.List, sc, hooks)
		sc.pop()
	case *ast.FuncLit:
		sc.push()
		sc.bindFieldList(x.Type.Params)
		sc.bindFieldList(x.Type.Results)
		if x.Body != nil {
			walkStmtListScoped(x.Body.List, sc, hooks)
		}
		sc.pop()
	case *ast.DeclStmt:
		gd, ok := x.Decl.(*ast.GenDecl)
		if !ok {
			return
		}
		switch gd.Tok {
		case token.CONST:
			var prevVals []ast.Expr
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				vals := vs.Values
				if len(vals) == 0 {
					vals = prevVals
				} else {
					prevVals = vals
				}
				if vs.Type != nil {
					walkNodeScoped(vs.Type, sc, hooks)
				}
				for _, v := range vs.Values {
					walkNodeScoped(v, sc, hooks)
				}
				// Evaluate RHS in enclosing scope before binding LHS names.
				resolved := make([]astBinding, len(vs.Names))
				for i := range vs.Names {
					resolved[i] = astBinding{kind: bindOther}
					if hooks.evalConst != nil && i < len(vals) {
						if s, ok := hooks.evalConst(vals[i], sc); ok {
							resolved[i] = astBinding{kind: bindConst, val: s}
						}
					}
				}
				for i, id := range vs.Names {
					sc.bind(id.Name, resolved[i])
				}
			}
		case token.VAR:
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				if vs.Type != nil {
					walkNodeScoped(vs.Type, sc, hooks)
				}
				for _, v := range vs.Values {
					walkNodeScoped(v, sc, hooks)
				}
				for _, id := range vs.Names {
					sc.bind(id.Name, astBinding{kind: bindOther})
				}
			}
		case token.TYPE:
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				if ts.TypeParams != nil {
					walkNodeScoped(ts.TypeParams, sc, hooks)
				}
				walkNodeScoped(ts.Type, sc, hooks)
				sc.bind(ts.Name.Name, astBinding{kind: bindOther})
			}
		}
	case *ast.AssignStmt:
		for _, rhs := range x.Rhs {
			walkNodeScoped(rhs, sc, hooks)
		}
		if x.Tok == token.DEFINE {
			for _, lhs := range x.Lhs {
				if id, ok := lhs.(*ast.Ident); ok {
					sc.bind(id.Name, astBinding{kind: bindOther})
				}
			}
		} else {
			for _, lhs := range x.Lhs {
				walkNodeScoped(lhs, sc, hooks)
			}
		}
	case *ast.IfStmt:
		sc.push()
		walkNodeScoped(x.Init, sc, hooks)
		walkNodeScoped(x.Cond, sc, hooks)
		walkNodeScoped(x.Body, sc, hooks)
		walkNodeScoped(x.Else, sc, hooks)
		sc.pop()
	case *ast.ForStmt:
		sc.push()
		walkNodeScoped(x.Init, sc, hooks)
		walkNodeScoped(x.Cond, sc, hooks)
		walkNodeScoped(x.Post, sc, hooks)
		walkNodeScoped(x.Body, sc, hooks)
		sc.pop()
	case *ast.RangeStmt:
		// Evaluate X before pushing/binding the loop variables.
		walkNodeScoped(x.X, sc, hooks)
		var scBefore *astScopes
		if hooks.onRange != nil {
			scBefore = sc.clone()
		}
		sc.push()
		var valBindID int
		if x.Tok == token.DEFINE {
			if id, ok := x.Key.(*ast.Ident); ok {
				sc.bind(id.Name, astBinding{kind: bindOther})
			}
			if id, ok := x.Value.(*ast.Ident); ok {
				valBindID = sc.bind(id.Name, astBinding{kind: bindOther})
			}
		} else {
			walkNodeScoped(x.Key, sc, hooks)
			walkNodeScoped(x.Value, sc, hooks)
			if id, ok := x.Value.(*ast.Ident); ok && id.Name != "_" {
				if b, ok := sc.lookup(id.Name); ok {
					valBindID = b.id
				}
			}
		}
		if hooks.onRange != nil {
			hooks.onRange(x, scBefore, valBindID, sc)
		}
		walkNodeScoped(x.Body, sc, hooks)
		sc.pop()
	case *ast.SwitchStmt:
		sc.push()
		walkNodeScoped(x.Init, sc, hooks)
		walkNodeScoped(x.Tag, sc, hooks)
		walkNodeScoped(x.Body, sc, hooks)
		sc.pop()
	case *ast.TypeSwitchStmt:
		sc.push()
		walkNodeScoped(x.Init, sc, hooks)
		if as, ok := x.Assign.(*ast.AssignStmt); ok {
			for _, rhs := range as.Rhs {
				walkNodeScoped(rhs, sc, hooks)
			}
			if as.Tok == token.DEFINE {
				for _, lhs := range as.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						sc.bind(id.Name, astBinding{kind: bindOther})
					}
				}
			} else {
				for _, lhs := range as.Lhs {
					walkNodeScoped(lhs, sc, hooks)
				}
			}
		} else {
			walkNodeScoped(x.Assign, sc, hooks)
		}
		walkNodeScoped(x.Body, sc, hooks)
		sc.pop()
	case *ast.CaseClause:
		for _, expr := range x.List {
			walkNodeScoped(expr, sc, hooks)
		}
		sc.push()
		walkStmtListScoped(x.Body, sc, hooks)
		sc.pop()
	case *ast.CommClause:
		sc.push()
		walkNodeScoped(x.Comm, sc, hooks)
		walkStmtListScoped(x.Body, sc, hooks)
		sc.pop()
	case *ast.LabeledStmt:
		walkNodeScoped(x.Stmt, sc, hooks)
	case *ast.BranchStmt:
		// Label is not a value identifier.
	default:
		if hooks.onNode != nil && !hooks.onNode(n, sc) {
			return
		}
		walkChildren(n, func(child ast.Node) {
			walkNodeScoped(child, sc, hooks)
		})
	}
}

func (s *astScopes) clone() *astScopes {
	frames := make([]map[string]astBinding, len(s.frames))
	for i, f := range s.frames {
		cp := make(map[string]astBinding, len(f))
		for k, v := range f {
			cp[k] = v
		}
		frames[i] = cp
	}
	return &astScopes{frames: frames, nextID: s.nextID}
}

// --- CoreLayers fast test scan ---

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

// --- SchemaChain fast test scan ---

// scanTestFilesForSchemaChain checks whether the package directory has any
// matching *_test.go files and, if any defines llmSchemas, records the
// package-level objects referenced in its body (tracking local scopes and
// external _test selector references).
func scanTestFilesForSchemaChain(pass *analysis.Pass, listed map[types.Object]bool) bool {
	files := matchingTestFiles(pass)
	if len(files) == 0 {
		return false
	}
	scope := pass.Pkg.Scope()
	pkgPath := pass.Pkg.Path()
	pkgName := pass.Pkg.Name()
	importedPkgs := map[string]*types.Package{}
	for _, imp := range pass.Pkg.Imports() {
		importedPkgs[imp.Path()] = imp
	}
	for _, p := range files {
		src, err := os.ReadFile(p) // #nosec G304 -- path comes from os.ReadDir on the package directory
		if err != nil || !bytes.Contains(src, []byte("llmSchemas")) {
			continue
		}
		f, err := parser.ParseFile(pass.Fset, p, src, 0)
		if err != nil {
			continue
		}
		internalTest := f.Name.Name == pkgName
		fi := parseFileImports(f, pass)
		dotSelf := !internalTest && fi.dotImports(pkgPath)
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil || fd.Recv != nil || fd.Name.Name != "llmSchemas" {
				continue
			}
			var sc astScopes
			fi.bindInto(&sc)
			var hooks scopedWalkHooks
			hooks = scopedWalkHooks{
				onNode: func(n ast.Node, sc *astScopes) bool {
					switch m := n.(type) {
					case *ast.SelectorExpr:
						if id, ok := ast.Unparen(m.X).(*ast.Ident); ok {
							if b, found := sc.lookup(id.Name); found && b.kind == bindImport {
								if b.importPath == pkgPath {
									if obj := scope.Lookup(m.Sel.Name); pkgLevel(obj) && obj.Exported() {
										listed[obj] = true
									}
									return false
								}
								if impPkg := importedPkgs[b.importPath]; impPkg != nil {
									if obj := impPkg.Scope().Lookup(m.Sel.Name); pkgLevel(obj) && obj.Exported() {
										listed[obj] = true
									}
									return false
								}
							}
						}
						// Walk X only; Sel is a field/method name, not a package-level identifier.
						walkNodeScoped(m.X, sc, hooks)
						return false
					case *ast.KeyValueExpr:
						// Walk Value; for map literals Key may be a const/var, for struct literals Key is a field name.
						if _, isIdent := m.Key.(*ast.Ident); !isIdent {
							walkNodeScoped(m.Key, sc, hooks)
						}
						walkNodeScoped(m.Value, sc, hooks)
						return false
					case *ast.Ident:
						if _, shadowed := sc.lookup(m.Name); shadowed {
							return false
						}
						if internalTest {
							if obj := scope.Lookup(m.Name); pkgLevel(obj) {
								listed[obj] = true
							}
						} else if dotSelf {
							if obj := scope.Lookup(m.Name); pkgLevel(obj) && obj.Exported() {
								listed[obj] = true
							}
						}
						return false
					}
					return true
				},
			}
			walkFuncScoped(fd, &sc, hooks)
		}
	}
	return true
}

// --- TestEnv fast test scan ---

type parsedTestFile struct {
	file *ast.File
	src  []byte
}

type rawTestFile struct {
	path string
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

	pkgAllConsts, pkgExported := collectKnownPkgStringConsts(pass)
	var constFiles []rawTestFile
	var testMainFiles []rawTestFile
	var candidates []rawTestFile

	for _, p := range files {
		src, err := os.ReadFile(p) // #nosec G304 -- path comes from os.ReadDir on the package directory
		if err != nil {
			continue
		}
		rf := rawTestFile{path: p, src: src}
		if bytes.Contains(src, []byte("const")) {
			constFiles = append(constFiles, rf)
		}
		if bytes.Contains(src, []byte("TestMain")) {
			testMainFiles = append(testMainFiles, rf)
			continue
		}
		if bytes.Contains(src, []byte("WAYPOINT_SERVER")) ||
			bytes.Contains(src, []byte("WAYPOINT_TOKEN")) ||
			bytes.Contains(src, []byte("Getenv")) ||
			bytes.Contains(src, []byte("LookupEnv")) ||
			bytes.Contains(src, []byte("wplint:ignore")) {
			candidates = append(candidates, rf)
		}
	}

	parsedCache := map[string]*ast.File{}
	parseCached := func(rf rawTestFile) *ast.File {
		if f, ok := parsedCache[rf.path]; ok {
			return f
		}
		f, err := parser.ParseFile(pass.Fset, rf.path, rf.src, parser.ParseComments)
		if err != nil {
			return nil
		}
		parsedCache[rf.path] = f
		return f
	}

	siblingConstsCache := map[string]map[string]string{}
	siblingConsts := func(pkgName string) map[string]string {
		if m, ok := siblingConstsCache[pkgName]; ok {
			return m
		}
		m := resolveSiblingTestConsts(pass, pkgName, constFiles, parseCached, pkgAllConsts, pkgExported)
		siblingConstsCache[pkgName] = m
		return m
	}

	scanFile := func(rf rawTestFile, checkTestMain bool) {
		f := parseCached(rf)
		if f == nil {
			return
		}
		extraFiles = append(extraFiles, parsedTestFile{file: f, src: rf.src})
		fi := parseFileImports(f, pass)
		if !fi.importsOS() {
			return
		}
		var baseConsts map[string]string
		if fileNeedsSiblingConsts(f, checkTestMain) {
			baseConsts = siblingConsts(f.Name.Name)
		} else if f.Name.Name == pass.Pkg.Name() {
			baseConsts = pkgAllConsts
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			var sc astScopes
			sc.push()
			for k, v := range baseConsts {
				sc.bind(k, astBinding{kind: bindConst, val: v})
			}
			fi.bindInto(&sc)

			evalConst := func(e ast.Expr, cur *astScopes) (string, bool) {
				return astConstString(e, cur, fi, pkgExported)
			}
			isTestMain := checkTestMain && fd.Recv == nil && fd.Name.Name == "TestMain"
			hooks := scopedWalkHooks{
				evalConst: evalConst,
				onNode: func(n ast.Node, cur *astScopes) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if isTestMain {
						if isOSCallAST(call, cur, fi.dotOS, "Clearenv") {
							for k := range prodEnv {
								cleared[k] = true
							}
						}
						if isOSCallAST(call, cur, fi.dotOS, "Unsetenv") && len(call.Args) == 1 {
							if s, ok := evalConst(call.Args[0], cur); ok {
								cleared[s] = true
							}
						}
					}
					if len(call.Args) > 0 && isOSCallAST(call, cur, fi.dotOS, "Getenv", "LookupEnv") {
						if s, ok := evalConst(call.Args[0], cur); ok && prodEnv[s] && (firstRead == token.NoPos || call.Pos() < firstRead) {
							firstRead = call.Pos()
						}
					}
					return true
				},
			}
			if isTestMain {
				hooks.onRange = func(rng *ast.RangeStmt, scBefore *astScopes, valBindID int, scAfter *astScopes) {
					v, ok := rng.Value.(*ast.Ident)
					if !ok || v.Name == "_" {
						return
					}
					lit, ok := ast.Unparen(rng.X).(*ast.CompositeLit)
					if !ok || !unsetsRangeVarScoped(rng.Body, v.Name, valBindID, scAfter, fi.dotOS) {
						return
					}
					for _, e := range lit.Elts {
						if s, ok := evalConst(e, scBefore); ok {
							cleared[s] = true
						}
					}
				}
			}
			walkFuncScoped(fd, &sc, hooks)
		}
	}

	for _, rf := range testMainFiles {
		scanFile(rf, true)
	}
	// If TestMain already clears both prod env vars, runTestEnv can never report
	// a finding; skip parsing remaining *_test.go files that mention them.
	if cleared["WAYPOINT_SERVER"] && cleared["WAYPOINT_TOKEN"] {
		return true, token.NoPos, nil
	}
	for _, rf := range candidates {
		scanFile(rf, false)
	}
	return true, firstRead, extraFiles
}

func collectKnownPkgStringConsts(pass *analysis.Pass) (allSelf map[string]string, exportedByPkg map[string]map[string]string) {
	allSelf = map[string]string{}
	exportedByPkg = map[string]map[string]string{}
	addPkg := func(pkg *types.Package, includeUnexported bool) {
		if pkg == nil {
			return
		}
		exp := map[string]string{}
		scope := pkg.Scope()
		for _, name := range scope.Names() {
			c, ok := scope.Lookup(name).(*types.Const)
			if !ok || c.Val() == nil || c.Val().Kind() != constant.String {
				continue
			}
			v := constant.StringVal(c.Val())
			if includeUnexported {
				allSelf[name] = v
			}
			if c.Exported() {
				exp[name] = v
			}
		}
		exportedByPkg[pkg.Path()] = exp
	}
	addPkg(pass.Pkg, true)
	for _, imp := range pass.Pkg.Imports() {
		addPkg(imp, false)
	}
	return allSelf, exportedByPkg
}

// fileNeedsSiblingConsts reports whether any os.Getenv, os.LookupEnv, or
// TestMain os.Unsetenv / range-slice expression in f uses a non-literal
// expression that could reference a file- or sibling-file-level constant.
func fileNeedsSiblingConsts(f *ast.File, checkTestMain bool) bool {
	isStringLit := func(e ast.Expr) bool {
		bl, ok := ast.Unparen(e).(*ast.BasicLit)
		return ok && bl.Kind == token.STRING
	}
	need := false
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		isTestMain := checkTestMain && fd.Recv == nil && fd.Name.Name == "TestMain"
		rangeVars := map[string]bool{}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if need {
				return false
			}
			switch x := n.(type) {
			case *ast.RangeStmt:
				if !isTestMain {
					return true
				}
				if id, ok := x.Value.(*ast.Ident); ok && id.Name != "_" {
					rangeVars[id.Name] = true
				}
				if lit, ok := ast.Unparen(x.X).(*ast.CompositeLit); ok {
					for _, e := range lit.Elts {
						if !isStringLit(e) {
							need = true
							return false
						}
					}
				}
			case *ast.CallExpr:
				if len(x.Args) == 0 {
					return true
				}
				var name string
				switch fun := ast.Unparen(x.Fun).(type) {
				case *ast.SelectorExpr:
					name = fun.Sel.Name
				case *ast.Ident:
					name = fun.Name
				}
				switch name {
				case "Getenv", "LookupEnv":
					if !isStringLit(x.Args[0]) {
						need = true
						return false
					}
				case "Unsetenv":
					if !isTestMain || isStringLit(x.Args[0]) {
						return true
					}
					if id, ok := ast.Unparen(x.Args[0]).(*ast.Ident); ok && rangeVars[id.Name] {
						return true
					}
					need = true
					return false
				}
			}
			return true
		})
		if need {
			return true
		}
	}
	return false
}

// resolveSiblingTestConsts collects top-level string constants across all
// matching *_test.go files belonging to pkgName, resolving cross-file
// constant references via fixed-point iteration.
func resolveSiblingTestConsts(
	pass *analysis.Pass,
	pkgName string,
	constFiles []rawTestFile,
	parseCached func(rawTestFile) *ast.File,
	pkgAllConsts map[string]string,
	pkgExported map[string]map[string]string,
) map[string]string {
	out := map[string]string{}
	if pkgName == pass.Pkg.Name() {
		for k, v := range pkgAllConsts {
			out[k] = v
		}
	}
	type pendingConst struct {
		name string
		expr ast.Expr
		fi   fileImports
	}
	var pending []pendingConst
	for _, rf := range constFiles {
		f := parseCached(rf)
		if f == nil || f.Name.Name != pkgName {
			continue
		}
		fi := parseFileImports(f, pass)
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			var prevVals []ast.Expr
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				vals := vs.Values
				if len(vals) == 0 {
					vals = prevVals
				} else {
					prevVals = vals
				}
				for i, id := range vs.Names {
					if id.Name == "_" || i >= len(vals) {
						continue
					}
					pending = append(pending, pendingConst{name: id.Name, expr: vals[i], fi: fi})
				}
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, p := range pending {
			if _, ok := out[p.name]; ok {
				continue
			}
			var sc astScopes
			sc.push()
			for k, v := range out {
				sc.bind(k, astBinding{kind: bindConst, val: v})
			}
			p.fi.bindInto(&sc)
			if s, ok := astConstString(p.expr, &sc, p.fi, pkgExported); ok {
				out[p.name] = s
				changed = true
			}
		}
	}
	return out
}

func astConstString(e ast.Expr, sc *astScopes, fi fileImports, pkgExported map[string]map[string]string) (string, bool) {
	switch x := ast.Unparen(e).(type) {
	case *ast.BasicLit:
		if x.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(x.Value)
		return s, err == nil
	case *ast.Ident:
		if b, ok := sc.lookup(x.Name); ok {
			if b.kind == bindConst {
				return b.val, true
			}
			return "", false
		}
		for _, impPath := range fi.dots {
			if s, ok := pkgExported[impPath][x.Name]; ok {
				return s, true
			}
		}
		return "", false
	case *ast.SelectorExpr:
		id, ok := ast.Unparen(x.X).(*ast.Ident)
		if !ok {
			return "", false
		}
		b, ok := sc.lookup(id.Name)
		if !ok || b.kind != bindImport {
			return "", false
		}
		if s, ok := pkgExported[b.importPath][x.Sel.Name]; ok {
			return s, true
		}
		return "", false
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			return "", false
		}
		l, lok := astConstString(x.X, sc, fi, pkgExported)
		r, rok := astConstString(x.Y, sc, fi, pkgExported)
		if lok && rok {
			return l + r, true
		}
	}
	return "", false
}

func isOSCallAST(call *ast.CallExpr, sc *astScopes, dotOS bool, want ...string) bool {
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.SelectorExpr:
		id, ok := ast.Unparen(fun.X).(*ast.Ident)
		if !ok {
			return false
		}
		b, ok := sc.lookup(id.Name)
		return ok && b.kind == bindImport && b.importPath == "os" && slices.Contains(want, fun.Sel.Name)
	case *ast.Ident:
		if !dotOS || !slices.Contains(want, fun.Name) {
			return false
		}
		_, shadowed := sc.lookup(fun.Name)
		return !shadowed
	}
	return false
}

func unsetsRangeVarScoped(body *ast.BlockStmt, valName string, valBindID int, sc *astScopes, dotOS bool) bool {
	if body == nil || valName == "" || valName == "_" {
		return false
	}
	found := false
	sub := sc.clone()
	walkNodeScoped(body, sub, scopedWalkHooks{
		onNode: func(n ast.Node, cur *astScopes) bool {
			if found {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 || !isOSCallAST(call, cur, dotOS, "Unsetenv") {
				return true
			}
			if id, ok := ast.Unparen(call.Args[0]).(*ast.Ident); ok && id.Name == valName {
				b, inScope := cur.lookup(id.Name)
				if (valBindID != 0 && inScope && b.id == valBindID) || (valBindID == 0 && !inScope) {
					found = true
					return false
				}
			}
			return true
		},
	})
	return found
}
