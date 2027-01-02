package wplint

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// APIDB keeps database access out of internal/api: every read and write goes
// through internal/core.Service, which does the access checks (AGENTS.md,
// REVIEW.md). Tests may set up data directly.
var APIDB = &analysis.Analyzer{
	Name: "apidb",
	Doc:  "internal/api must not import the database or touch database/sql values; go through core.Service (REVIEW.md)",
	Run:  runAPIDB,
}

func runAPIDB(pass *analysis.Pass) (any, error) {
	if !inPkg(pass.Pkg.Path(), "internal/api") {
		return nil, nil
	}
	r := newReporter(pass)
	for _, f := range pass.Files {
		if isTestFile(pass, f) {
			continue
		}
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if p == "database/sql" || inPkg(p, "internal/db") {
				r.report(imp.Pos(), "internal/api must not import %s: go through core.Service, which checks access", p)
			}
			if underPkg(p, "internal/core") && !inPkg(p, "internal/core") {
				r.report(imp.Pos(), "internal/api must not import %s directly: go through internal/core, which holds the checked facade (WP-ADR151)", p)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			tv, ok := pass.TypesInfo.Types[sel.X]
			if !ok || tv.IsType() {
				return true
			}
			if n := sqlHandle(tv.Type); n != "" {
				r.report(sel.Pos(), "internal/api must not use a %s: go through core.Service, which checks access", n)
			}
			return true
		})
	}
	return nil, nil
}

func sqlHandle(t types.Type) string {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := types.Unalias(t).(*types.Named)
	if !ok || n.Obj().Pkg() == nil || n.Obj().Pkg().Path() != "database/sql" {
		return ""
	}
	switch n.Obj().Name() {
	case "DB", "Tx", "Conn", "Stmt":
		return "sql." + n.Obj().Name()
	}
	return ""
}

// serviceSideEffects are internal/core's own functions that reach outside
// the database. Forge clients are found by type (see directEffect).
var serviceSideEffects = map[string]string{
	"notifyFor":       "a notification",
	"notify":          "a notification",
	"notifyURL":       "a notification",
	"deliverWebhooks": "a webhook",
	"sendLogged":      "a webhook",
	"sendPush":        "a push notification",
	"runChain":        "a model call",
	"runChainAt":      "a model call",
	"runAI":           "a model call",
	"dispatch":        "event dispatch",
}

// writeEffectFact records that an exported function or method under
// internal/core reaches a side effect that must not run inside a write
// transaction (WP-2042).
type writeEffectFact struct {
	What string
	Via  []string
}

func (*writeEffectFact) AFact() {}
func (f *writeEffectFact) String() string {
	return fmt.Sprintf("effect:%s(%s)", f.What, strings.Join(f.Via, "->"))
}

// writeNestedFact records that an exported function or method under
// internal/core synchronously opens a write transaction (Kernel.Write,
// Kernel.WriteSkip, Kernel.Audit, Service.write, or Service.audit), which
// would deadlock SQLite's single-writer lock if called inside an outer write
// transaction (WP-2042). GuardParam >= 0 means the nested write is skipped
// when the GuardParam-th argument is already a *tx / *kernel.Tx.
type writeNestedFact struct {
	Via        []string
	GuardParam int
}

func (*writeNestedFact) AFact() {}
func (f *writeNestedFact) String() string {
	if f.GuardParam >= 0 {
		return fmt.Sprintf("nested_write(%s;guard=%d)", strings.Join(f.Via, "->"), f.GuardParam)
	}
	return fmt.Sprintf("nested_write(%s)", strings.Join(f.Via, "->"))
}

// writeSinkFact records that an exported function or method forwards its
// ParamIdx-th parameter directly as a write-transaction closure.
type writeSinkFact struct {
	ParamIdx int
}

func (*writeSinkFact) AFact() {}
func (f *writeSinkFact) String() string {
	return fmt.Sprintf("write_sink(%d)", f.ParamIdx)
}

// WriteClosure keeps side effects and nested write transactions out of a write
// transaction: a webhook, notification, forge, HTTP, SMTP, network dial or
// model call belongs in event dispatch after t.emit (AGENTS.md, REVIEW.md),
// and a nested Kernel.Write/WriteSkip/Audit or Service.write/audit deadlocks
// SQLite's single-writer lock (WP-2042). Inside Service.write or Kernel.Write
// a side effect would run before the commit, for a change that can still roll
// back, and hold SQLite's only writer for the length of a network call.
// Helpers in internal/core and packages under it are followed across package
// boundaries via analysis facts.
var WriteClosure = &analysis.Analyzer{
	Name:      "writeclosure",
	Doc:       "no forge, notify, webhook, HTTP, SMTP, network dial, model or nested write/audit calls inside a Service.write or Kernel.Write closure; use t.emit and dispatch (REVIEW.md)",
	Run:       runWriteClosure,
	FactTypes: []analysis.Fact{new(writeEffectFact), new(writeNestedFact), new(writeSinkFact)},
}

func directEffect(fn *types.Func) string {
	if fn == nil || fn.Pkg() == nil {
		return ""
	}
	switch p := fn.Pkg().Path(); {
	case p == "net/http":
		if recv := recvName(fn); recv == "Client" || (recv == "" && (fn.Name() == "Get" || fn.Name() == "Post" || fn.Name() == "PostForm" || fn.Name() == "Head")) {
			return "an HTTP call"
		}
		return ""
	case p == "os/exec":
		if fn.Name() == "Command" || fn.Name() == "CommandContext" {
			return "a process"
		}
		return ""
	case p == "net/smtp":
		recv := recvName(fn)
		if recv == "Client" || (recv == "" && (fn.Name() == "Dial" || fn.Name() == "NewClient" || fn.Name() == "SendMail")) {
			return "an SMTP call"
		}
		return ""
	case p == "net":
		recv := recvName(fn)
		if (recv == "" || recv == "Dialer") && strings.HasPrefix(fn.Name(), "Dial") {
			return "a network dial"
		}
		return ""
	case p == "crypto/tls":
		recv := recvName(fn)
		if (recv == "" || recv == "Dialer") && strings.HasPrefix(fn.Name(), "Dial") {
			return "a TLS dial"
		}
		return ""
	case underPkg(p, "internal/core"):
		if inPkg(p, "internal/core/email") && recvName(fn) == "Mailer" && fn.Name() == "Send" {
			return "an email"
		}
		if recv := recvName(fn); strings.HasPrefix(recv, "Forge") && isInterfaceMethod(fn) || recv == "httpForgeClient" {
			return "a forge call"
		}
		if recvName(fn) == "Service" || recvName(fn) == "tx" || recvName(fn) == "" {
			return serviceSideEffects[fn.Name()]
		}
	}
	return ""
}

// isKernelAudit says whether fn is (*kernel.Kernel).Audit, which opens its own
// write transaction (unlike (*kernel.Tx).Audit, which writes inside the current
// transaction).
func isKernelAudit(fn *types.Func) bool {
	return fn != nil && fn.Pkg() != nil && inKernel(fn.Pkg().Path()) && recvName(fn) == "Kernel" && fn.Name() == "Audit"
}

// isServiceAudit says whether fn is (*Service).audit, which delegates to
// (*kernel.Kernel).Audit and opens its own write transaction.
func isServiceAudit(fn *types.Func) bool {
	return fn != nil && fn.Pkg() != nil && underPkg(fn.Pkg().Path(), "internal/core") && recvName(fn) == "Service" && fn.Name() == "audit"
}

// isWriteSink says whether fn runs a closure in a write transaction: a
// Service's write (core's or a domain's) or (*kernel.Kernel).Write/WriteSkip.
func isWriteSink(fn *types.Func) bool {
	if fn == nil {
		return false
	}
	return fn.Name() == "write" && recvName(fn) == "Service" || isKernelWrite(fn)
}

// directNestedWrite names the SQLite write-transaction opener if calling fn
// directly inside a write closure opens a second write transaction.
func directNestedWrite(fn *types.Func) string {
	switch {
	case isKernelWrite(fn):
		return "Kernel." + fn.Name()
	case isKernelAudit(fn):
		return "Kernel.Audit"
	case fn != nil && fn.Name() == "write" && recvName(fn) == "Service":
		return "Service.write"
	case isServiceAudit(fn):
		return "Service.audit"
	}
	return ""
}

func sinkName(fn *types.Func) string {
	if recvName(fn) == "Kernel" {
		return "Kernel." + fn.Name()
	}
	if fn.Name() == "write" && recvName(fn) == "Service" {
		return "Service.write"
	}
	return fn.Name()
}

func isInterfaceMethod(fn *types.Func) bool {
	sig, ok := fn.Type().(*types.Signature)
	return ok && sig.Recv() != nil && types.IsInterface(sig.Recv().Type())
}

// isBackgroundSpawn says whether call runs its argument asynchronously on a
// separate goroutine (Service.goBG, Kernel.Go), so a nested write inside it
// will not deadlock the caller's transaction (though side effects still fire
// before commit).
func isBackgroundSpawn(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil || !underPkg(fn.Pkg().Path(), "internal/core") {
		return false
	}
	return (recvName(fn) == "Service" && fn.Name() == "goBG") ||
		(inKernel(fn.Pkg().Path()) && recvName(fn) == "Kernel" && fn.Name() == "Go")
}

// isCallbackRunner says whether call synchronously invokes a callback argument
// inside the transaction (Tx.Part, Tx.Defer, tx.Part, tx.Defer).
func isCallbackRunner(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil || !underPkg(fn.Pkg().Path(), "internal/core") {
		return false
	}
	recv := recvName(fn)
	if recv != "Tx" && recv != "tx" {
		return false
	}
	return fn.Name() == "Part" || fn.Name() == "Defer"
}

// funcValue returns the statically known *types.Func referenced by e as a
// function or method value (e.g. f, pkg.F, s.m, (*S).M).
func funcValue(pass *analysis.Pass, e ast.Expr) *types.Func {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		fn, _ := pass.TypesInfo.Uses[e].(*types.Func)
		return fn
	case *ast.SelectorExpr:
		fn, _ := pass.TypesInfo.Uses[e.Sel].(*types.Func)
		return fn
	}
	return nil
}

// localFuncTargets finds every *ast.FuncLit or *types.Func assigned to local
// variable obj inside body (including transitive assignments between locals).
func localFuncTargets(pass *analysis.Pass, body *ast.BlockStmt, obj types.Object) (lits []*ast.FuncLit, funcs []*types.Func) {
	if body == nil || obj == nil || pkgLevel(obj) {
		return nil, nil
	}
	visited := map[types.Object]bool{}
	var collect func(target types.Object)
	collect = func(target types.Object) {
		if target == nil || visited[target] || pkgLevel(target) {
			return
		}
		visited[target] = true
		addExpr := func(rhs ast.Expr) {
			rhs = ast.Unparen(rhs)
			if lit, ok := rhs.(*ast.FuncLit); ok {
				lits = append(lits, lit)
				return
			}
			if fn := funcValue(pass, rhs); fn != nil {
				funcs = append(funcs, fn)
				return
			}
			if id, ok := rhs.(*ast.Ident); ok {
				collect(pass.TypesInfo.Uses[id])
			}
		}
		ast.Inspect(body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				if len(n.Lhs) != len(n.Rhs) {
					return true
				}
				for i, lhs := range n.Lhs {
					id, ok := ast.Unparen(lhs).(*ast.Ident)
					if !ok {
						continue
					}
					if pass.TypesInfo.Defs[id] == target || pass.TypesInfo.Uses[id] == target {
						addExpr(n.Rhs[i])
					}
				}
			case *ast.ValueSpec:
				if len(n.Names) != len(n.Values) {
					return true
				}
				for i, name := range n.Names {
					if pass.TypesInfo.Defs[name] == target {
						addExpr(n.Values[i])
					}
				}
			}
			return true
		})
	}
	collect(obj)
	return lits, funcs
}

// isTxType says whether t is a transaction pointer (*core.tx or *kernel.Tx),
// i.e., a queryer that is already inside an open write transaction.
func isTxType(t types.Type) bool {
	if t == nil {
		return false
	}
	if kernelNamed(t, "Tx") {
		return true
	}
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Name() == "tx" && n.Obj().Pkg() != nil && underPkg(n.Obj().Pkg().Path(), "internal/core")
}

// txGuardParam returns the parameter index of a queryer parameter q that fd
// guards with an early-return type assertion `if _, ok := q.(*tx); ok { ... return }`
// (or `*kernel.Tx`), along with the end position of that guard statement, or
// (-1, token.NoPos) if none.
func txGuardParam(pass *analysis.Pass, fd *ast.FuncDecl) (int, token.Pos) {
	if fd == nil || fd.Body == nil {
		return -1, token.NoPos
	}
	for _, stmt := range fd.Body.List {
		ifs, ok := stmt.(*ast.IfStmt)
		if !ok || ifs.Init == nil || ifs.Else != nil || ifs.Body == nil || len(ifs.Body.List) == 0 {
			continue
		}
		if _, isRet := ifs.Body.List[len(ifs.Body.List)-1].(*ast.ReturnStmt); !isRet {
			continue
		}
		as, ok := ifs.Init.(*ast.AssignStmt)
		if !ok || len(as.Rhs) != 1 || len(as.Lhs) != 2 {
			continue
		}
		ta, ok := ast.Unparen(as.Rhs[0]).(*ast.TypeAssertExpr)
		if !ok || ta.Type == nil || !isTxType(pass.TypesInfo.TypeOf(ta.Type)) {
			continue
		}
		okIdent, ok1 := ast.Unparen(as.Lhs[1]).(*ast.Ident)
		condIdent, ok2 := ast.Unparen(ifs.Cond).(*ast.Ident)
		if !ok1 || !ok2 || okIdent.Name == "_" || okIdent.Name != condIdent.Name {
			continue
		}
		if id, ok := ast.Unparen(ta.X).(*ast.Ident); ok {
			if pi := paramObjectIndex(pass, fd, pass.TypesInfo.Uses[id]); pi >= 0 {
				return pi, ifs.End()
			}
		}
	}
	return -1, token.NoPos
}

func runWriteClosure(pass *analysis.Pass) (any, error) {
	if !underPkg(pass.Pkg.Path(), "internal/core") {
		return nil, nil
	}
	r := newReporter(pass)
	decls := nonTestFuncDecls(pass)

	// Step 1: discover write sinks (built-in, imported via fact, and local
	// wrappers that forward a callback parameter to a write sink).
	sinkIdx := map[*types.Func]int{}
	for fn := range decls {
		if isWriteSink(fn) {
			if sig, ok := fn.Type().(*types.Signature); ok && sig.Params().Len() > 0 {
				sinkIdx[fn] = sig.Params().Len() - 1
			}
		}
	}
	lookupSink := func(fn *types.Func) (int, bool) {
		if fn == nil {
			return -1, false
		}
		if idx, ok := sinkIdx[fn]; ok {
			return idx, true
		}
		if isWriteSink(fn) {
			if sig, ok := fn.Type().(*types.Signature); ok && sig.Params().Len() > 0 {
				return sig.Params().Len() - 1, true
			}
		}
		if fn.Pkg() != nil && fn.Pkg() != pass.Pkg && pass.ImportObjectFact != nil {
			var f writeSinkFact
			if pass.ImportObjectFact(fn, &f) {
				return f.ParamIdx, true
			}
		}
		return -1, false
	}
	for changed := true; changed; {
		changed = false
		for fn, fd := range decls {
			if _, ok := sinkIdx[fn]; ok {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				c := callee(pass, call)
				idx, ok := lookupSink(c)
				if !ok || idx < 0 || idx >= len(call.Args) {
					return true
				}
				arg := ast.Unparen(call.Args[idx])
				if id, ok := arg.(*ast.Ident); ok {
					if pi := paramObjectIndex(pass, fd, pass.TypesInfo.Uses[id]); pi >= 0 {
						sinkIdx[fn] = pi
						changed = true
						return false
					}
				}
				return true
			})
		}
	}
	if pass.ExportObjectFact != nil {
		for fn, idx := range sinkIdx {
			if fn.Exported() && !isKernelWrite(fn) {
				pass.ExportObjectFact(fn, &writeSinkFact{ParamIdx: idx})
			}
		}
	}

	// Step 2: compute transitive side effects and nested-write reachability
	// across the current package and imported packages under internal/core.
	type reach struct {
		what string
		via  []string
	}
	type nestedReach struct {
		via        []string
		guardParam int // -1 if unconditional; >= 0 if skipped when that arg is *tx / *kernel.Tx
	}
	type nestedEdge struct {
		callee *types.Func
		call   *ast.CallExpr // nil for callback-value references
		pos    token.Pos
	}

	effect := map[*types.Func]reach{}
	effectCalls := map[*types.Func][]*types.Func{}

	nested := map[*types.Func]nestedReach{}
	nestedCalls := map[*types.Func][]nestedEdge{}

	fnGuard := map[*types.Func]int{}
	fnGuardEnd := map[*types.Func]token.Pos{}
	for fn, fd := range decls {
		gp, end := txGuardParam(pass, fd)
		fnGuard[fn] = gp
		fnGuardEnd[fn] = end
	}

	lookupEffect := func(fn *types.Func) (reach, bool) {
		if fn == nil {
			return reach{}, false
		}
		if e, ok := effect[fn]; ok {
			return e, true
		}
		if fn.Pkg() != nil && fn.Pkg() != pass.Pkg && pass.ImportObjectFact != nil {
			var f writeEffectFact
			if pass.ImportObjectFact(fn, &f) {
				return reach{what: f.What, via: f.Via}, true
			}
		}
		return reach{}, false
	}
	lookupNested := func(fn *types.Func) (nestedReach, bool) {
		if fn == nil {
			return nestedReach{}, false
		}
		if nr, ok := nested[fn]; ok {
			return nr, true
		}
		if fn.Pkg() != nil && fn.Pkg() != pass.Pkg && pass.ImportObjectFact != nil {
			var f writeNestedFact
			if pass.ImportObjectFact(fn, &f) {
				return nestedReach{via: f.Via, guardParam: f.GuardParam}, true
			}
		}
		return nestedReach{}, false
	}

	// setNested records a nested-write reach for fn. An unconditional reach
	// (guardParam < 0) always wins over a guarded one.
	setNested := func(fn *types.Func, nr nestedReach) bool {
		if prev, ok := nested[fn]; ok {
			if prev.guardParam < 0 || nr.guardParam >= 0 {
				return false
			}
		}
		nested[fn] = nr
		return true
	}

	// guardForSite computes the guardParam for fn given a nested write at pos
	// (after fn's own txGuardParam if any).
	guardForSite := func(fn *types.Func, pos token.Pos) int {
		if gp := fnGuard[fn]; gp >= 0 && pos > fnGuardEnd[fn] {
			return gp
		}
		return -1
	}

	// propagateGuard computes whether a call from fn to a callee with
	// calleeNR.guardParam is satisfied by a *tx argument, forwarded from a
	// parameter of fn, or unconditional.
	propagateGuard := func(fn *types.Func, fd *ast.FuncDecl, call *ast.CallExpr, pos token.Pos, calleeNR nestedReach) (int, bool) {
		if calleeNR.guardParam < 0 {
			return guardForSite(fn, pos), true
		}
		if call != nil && calleeNR.guardParam < len(call.Args) {
			arg := ast.Unparen(call.Args[calleeNR.guardParam])
			if isTxType(pass.TypesInfo.TypeOf(arg)) {
				return -1, false // caller already passed a *tx / *kernel.Tx
			}
			if id, ok := arg.(*ast.Ident); ok {
				if pi := paramObjectIndex(pass, fd, pass.TypesInfo.Uses[id]); pi >= 0 {
					return pi, true
				}
			}
		}
		return guardForSite(fn, pos), true
	}

	recordEffectTarget := func(fn, target *types.Func) {
		if target == nil {
			return
		}
		if _, done := effect[fn]; done {
			return
		}
		if what := directEffect(target); what != "" {
			effect[fn] = reach{what: what, via: []string{fn.Name(), target.Name()}}
		} else if decls[target] != nil {
			effectCalls[fn] = append(effectCalls[fn], target)
		} else if e, ok := lookupEffect(target); ok {
			effect[fn] = reach{what: e.what, via: append([]string{fn.Name()}, e.via...)}
		}
	}
	recordNestedTarget := func(fn *types.Func, fd *ast.FuncDecl, target *types.Func, call *ast.CallExpr, pos token.Pos) {
		if target == nil {
			return
		}
		if name := directNestedWrite(target); name != "" {
			setNested(fn, nestedReach{via: []string{fn.Name(), name}, guardParam: guardForSite(fn, pos)})
		} else if _, isSink := lookupSink(target); isSink {
			setNested(fn, nestedReach{via: []string{fn.Name(), target.Name()}, guardParam: guardForSite(fn, pos)})
		} else if decls[target] != nil {
			nestedCalls[fn] = append(nestedCalls[fn], nestedEdge{callee: target, call: call, pos: pos})
		} else if nr, ok := lookupNested(target); ok {
			if gp, reaches := propagateGuard(fn, fd, call, pos, nr); reaches {
				setNested(fn, nestedReach{via: append([]string{fn.Name()}, nr.via...), guardParam: gp})
			}
		}
	}

	for fn, fd := range decls {
		_, fnIsSink := sinkIdx[fn]
		if !fnIsSink {
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				c := callee(pass, call)
				recordEffectTarget(fn, c)
				if isBackgroundSpawn(c) || isCallbackRunner(c) {
					for _, arg := range call.Args {
						if fv := funcValue(pass, arg); fv != nil {
							recordEffectTarget(fn, fv)
						}
					}
				}
				return true
			})
		}
		// Collect synchronous nested-write reachability (skipping go
		// statements and background spawns, which run on another goroutine
		// and cannot deadlock SQLite's single-writer lock).
		if !fnIsSink && !isKernelAudit(fn) && !isServiceAudit(fn) {
			ast.Inspect(fd.Body, func(m ast.Node) bool {
				switch m := m.(type) {
				case *ast.GoStmt:
					return false
				case *ast.CallExpr:
					c := callee(pass, m)
					if isBackgroundSpawn(c) {
						return false
					}
					recordNestedTarget(fn, fd, c, m, m.Pos())
					if isCallbackRunner(c) {
						for _, arg := range m.Args {
							if fv := funcValue(pass, arg); fv != nil {
								recordNestedTarget(fn, fd, fv, nil, m.Pos())
							}
						}
					}
					if _, isSink := lookupSink(c); isSink {
						return false
					}
				}
				return true
			})
		}
	}

	for changed := true; changed; {
		changed = false
		for fn, callees := range effectCalls {
			if _, done := effect[fn]; done {
				continue
			}
			for _, c := range callees {
				if e, ok := effect[c]; ok {
					effect[fn] = reach{what: e.what, via: append([]string{fn.Name()}, e.via...)}
					changed = true
					break
				}
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for fn, edges := range nestedCalls {
			fd := decls[fn]
			for _, edge := range edges {
				nr, ok := nested[edge.callee]
				if !ok {
					continue
				}
				gp, reaches := propagateGuard(fn, fd, edge.call, edge.pos, nr)
				if !reaches {
					continue
				}
				if setNested(fn, nestedReach{via: append([]string{fn.Name()}, nr.via...), guardParam: gp}) {
					changed = true
				}
			}
		}
	}

	if pass.ExportObjectFact != nil {
		for fn, e := range effect {
			if fn.Exported() {
				pass.ExportObjectFact(fn, &writeEffectFact{What: e.what, Via: e.via})
			}
		}
		for fn, nr := range nested {
			if fn.Exported() {
				pass.ExportObjectFact(fn, &writeNestedFact{Via: nr.via, GuardParam: nr.guardParam})
			}
		}
	}

	// Step 3: inspect every write-sink call site in non-test files.
	reportFuncTarget := func(pos token.Pos, call *ast.CallExpr, target *types.Func, sink string, checkNested bool) {
		if target == nil {
			return
		}
		if what := directEffect(target); what != "" {
			r.report(pos, "%s (%s) inside %s runs before the commit: use t.emit and dispatch (events.go)", what, target.Name(), sink)
		} else if e, ok := lookupEffect(target); ok {
			r.report(pos, "%s reaches %s (%s) inside %s, before the commit: use t.emit and dispatch (events.go)", target.Name(), e.what, strings.Join(e.via, " → "), sink)
		}
		if !checkNested {
			return
		}
		if name := directNestedWrite(target); name != "" {
			r.report(pos, "nested write (%s) inside %s deadlocks SQLite's single-writer lock: pass the existing *Tx (or use t.Audit)", name, sink)
		} else if _, isSink := lookupSink(target); isSink {
			r.report(pos, "nested write (%s) inside %s deadlocks SQLite's single-writer lock: pass the existing *Tx (or use t.Audit)", target.Name(), sink)
		} else if nr, ok := lookupNested(target); ok {
			if nr.guardParam >= 0 && call != nil && nr.guardParam < len(call.Args) && isTxType(pass.TypesInfo.TypeOf(call.Args[nr.guardParam])) {
				return
			}
			r.report(pos, "%s opens a nested write (%s) inside %s, deadlocking SQLite's single-writer lock: pass the existing *Tx (or use t.Audit)", target.Name(), strings.Join(nr.via, " → "), sink)
		}
	}

	inspectClosureBody := func(body *ast.BlockStmt, sink string) {
		var walk func(n ast.Node, inBG bool)
		walk = func(n ast.Node, inBG bool) {
			if n == nil {
				return
			}
			ast.Inspect(n, func(m ast.Node) bool {
				switch m := m.(type) {
				case *ast.GoStmt:
					walk(m.Call, true)
					return false
				case *ast.CallExpr:
					inner := callee(pass, m)
					if isBackgroundSpawn(inner) {
						for _, arg := range m.Args {
							if fv := funcValue(pass, arg); fv != nil {
								reportFuncTarget(m.Pos(), nil, fv, sink, false)
							} else {
								walk(arg, true)
							}
						}
						return false
					}
					reportFuncTarget(m.Pos(), m, inner, sink, !inBG)
					if isCallbackRunner(inner) {
						for _, arg := range m.Args {
							if fv := funcValue(pass, arg); fv != nil {
								reportFuncTarget(m.Pos(), nil, fv, sink, !inBG)
							}
						}
					}
				}
				return true
			})
		}
		walk(body, false)
	}

	for _, fd := range decls {
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			c := callee(pass, call)
			idx, ok := lookupSink(c)
			if !ok || idx < 0 || idx >= len(call.Args) {
				return true
			}
			arg := ast.Unparen(call.Args[idx])
			sname := sinkName(c)
			switch a := arg.(type) {
			case *ast.FuncLit:
				inspectClosureBody(a.Body, sname)
				return false
			default:
				if fv := funcValue(pass, a); fv != nil {
					reportFuncTarget(call.Pos(), nil, fv, sname, true)
					return true
				}
				if id, ok := a.(*ast.Ident); ok {
					obj := pass.TypesInfo.Uses[id]
					lits, funcs := localFuncTargets(pass, fd.Body, obj)
					for _, lit := range lits {
						inspectClosureBody(lit.Body, sname)
					}
					for _, fv := range funcs {
						reportFuncTarget(call.Pos(), nil, fv, sname, true)
					}
				}
			}
			return true
		})
	}
	return nil, nil
}

// ActorUsed flags an exported Service method that takes an *Actor and never
// reads it: the access check it promises can't be happening (REVIEW.md, "skips
// the *Actor access check"). It can't prove a check is right, only that one
// is there to be right.
var ActorUsed = &analysis.Analyzer{
	Name: "actorused",
	Doc:  "an exported core.Service method that takes an *Actor must use it (REVIEW.md)",
	Run:  runActorUsed,
}

func runActorUsed(pass *analysis.Pass) (any, error) {
	if !underPkg(pass.Pkg.Path(), "internal/core") {
		return nil, nil
	}
	r := newReporter(pass)
	for _, f := range pass.Files {
		if isTestFile(pass, f) {
			continue
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil || fd.Recv == nil || !fd.Name.IsExported() {
				continue
			}
			fn, ok := pass.TypesInfo.Defs[fd.Name].(*types.Func)
			if !ok || recvName(fn) != "Service" {
				continue
			}
			for _, field := range fd.Type.Params.List {
				if typeName(pass.TypesInfo.TypeOf(field.Type)) != "Actor" {
					continue
				}
				if len(field.Names) == 0 {
					r.report(field.Pos(), "%s takes an *Actor and drops it: no access check can run", fd.Name.Name)
				}
				for _, name := range field.Names {
					if name.Name == "_" {
						r.report(name.Pos(), "%s takes an *Actor and drops it: no access check can run", fd.Name.Name)
						continue
					}
					if !usesObject(pass, fd.Body, pass.TypesInfo.Defs[name]) {
						r.report(name.Pos(), "%s takes an *Actor and never reads it: no access check can run", fd.Name.Name)
					}
				}
			}
		}
	}
	return nil, nil
}

func usesObject(pass *analysis.Pass, body ast.Node, obj types.Object) bool {
	used := false
	ast.Inspect(body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && pass.TypesInfo.Uses[id] == obj {
			used = true
		}
		return !used
	})
	return used
}

// Clock keeps internal/core, and the packages under it, on their clock: where
// a Service, tx, kernel.Tx or kernel.Kernel is at hand, the time comes from
// s.now (core) or Kernel.Now/NowMS (a domain, the kernel), which tests control
// and tests' background work reads (WP-393). time.Now stays fine for measuring
// a duration. The kernel's own Now and NowMS are the clock and are exempt.
var Clock = &analysis.Analyzer{
	Name: "clock",
	Doc:  "in internal/core, use s.now or Kernel.Now instead of time.Now where a Service or kernel Tx is at hand; durations are exempt (WP-393)",
	Run:  runClock,
}

func runClock(pass *analysis.Pass) (any, error) {
	if !underPkg(pass.Pkg.Path(), "internal/core") {
		return nil, nil
	}
	r := newReporter(pass)
	for _, f := range pass.Files {
		if isTestFile(pass, f) {
			continue
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil || !hasClock(pass, fd) || isKernelClock(pass, fd) {
				continue
			}
			checkClock(pass, r, fd)
		}
	}
	return nil, nil
}

// isKernelClock says whether fd is the kernel's own clock, Kernel.Now or NowMS.
func isKernelClock(pass *analysis.Pass, fd *ast.FuncDecl) bool {
	fn, ok := pass.TypesInfo.Defs[fd.Name].(*types.Func)
	return ok && fn.Pkg() != nil && inKernel(fn.Pkg().Path()) && recvName(fn) == "Kernel" && (fn.Name() == "Now" || fn.Name() == "NowMS")
}

// hasClock says whether the function can reach the clock: a Service, tx,
// kernel.Tx or kernel.Kernel receiver or parameter.
func hasClock(pass *analysis.Pass, fd *ast.FuncDecl) bool {
	lists := []*ast.FieldList{fd.Type.Params}
	if fd.Recv != nil {
		lists = append(lists, fd.Recv)
	}
	for _, l := range lists {
		for _, field := range l.List {
			if isClockHolder(pass.TypesInfo.TypeOf(field.Type)) {
				return true
			}
		}
	}
	return false
}

func checkClock(pass *analysis.Pass, r *reporter, fd *ast.FuncDecl) {
	real := realVars(pass, fd)
	var stack []ast.Node
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		c := callee(pass, call)
		if (isPkgFunc(c, "time", "Since") || isPkgFunc(c, "time", "Until")) && len(call.Args) == 1 && !isReal(pass, real, call.Args[0]) {
			r.report(call.Pos(), "time.%s measures against the real clock, but this time isn't from time.Now: use s.now().Sub (Kernel.Now().Sub in a domain), so a test clock stays consistent", c.Name())
			return true
		}
		if !isPkgFunc(c, "time", "Now") || len(stack) < 2 {
			return true
		}
		if measured(pass, real, stack, call) {
			return true
		}
		r.report(call.Pos(), "use s.now(), the clock tests control (Kernel.Now() in a domain or the kernel), instead of time.Now (a duration between two time.Now readings is exempt)")
		return true
	})
}

// measured says whether a time.Now call only measures elapsed real time: the
// argument or receiver of a Sub whose other side is real time too, or the
// value of a local that only ever holds time.Now (see realVars).
func measured(pass *analysis.Pass, real map[types.Object]bool, stack []ast.Node, call *ast.CallExpr) bool {
	switch p := stack[len(stack)-2].(type) {
	case *ast.SelectorExpr:
		if p.X != call || p.Sel.Name != "Sub" || len(stack) < 3 {
			return false
		}
		sub, ok := stack[len(stack)-3].(*ast.CallExpr)
		return ok && sub.Fun == p && len(sub.Args) == 1 && isReal(pass, real, sub.Args[0])
	case *ast.CallExpr:
		if sel, ok := ast.Unparen(p.Fun).(*ast.SelectorExpr); ok && sel.Sel.Name == "Sub" && len(p.Args) == 1 && p.Args[0] == call {
			return isReal(pass, real, sel.X)
		}
	case *ast.AssignStmt:
		for i, rhs := range p.Rhs {
			if rhs != call || len(p.Lhs) != len(p.Rhs) {
				continue
			}
			if id, ok := p.Lhs[i].(*ast.Ident); ok {
				obj := pass.TypesInfo.Defs[id]
				if obj == nil {
					obj = pass.TypesInfo.Uses[id]
				}
				return real[obj]
			}
		}
	case *ast.ValueSpec:
		for i, v := range p.Values {
			if v == call && len(p.Names) == len(p.Values) {
				return real[pass.TypesInfo.Defs[p.Names[i]]]
			}
		}
	}
	return false
}

// isReal says whether e is real time: a time.Now call or a local that only
// ever holds one.
func isReal(pass *analysis.Pass, real map[types.Object]bool, e ast.Expr) bool {
	switch e := ast.Unparen(e).(type) {
	case *ast.CallExpr:
		return isPkgFunc(callee(pass, e), "time", "Now")
	case *ast.Ident:
		return real[pass.TypesInfo.Uses[e]]
	}
	return false
}

// realVars are the locals that only measure real time: every assignment is
// time.Now(), and every use is a time.Since, or a Sub against real time, or
// another such assignment (`start = time.Now()` for the next step).
func realVars(pass *analysis.Pass, fd *ast.FuncDecl) map[types.Object]bool {
	cand := map[types.Object]bool{}
	bad := map[types.Object]bool{}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok {
			if vs, ok := n.(*ast.ValueSpec); ok {
				for i, id := range vs.Names {
					obj := pass.TypesInfo.Defs[id]
					switch {
					case len(vs.Values) == 0:
					case len(vs.Names) == len(vs.Values) && isNowCall(pass, vs.Values[i]):
						cand[obj] = true
					default:
						bad[obj] = true
					}
				}
			}
			return true
		}
		for i, lhs := range as.Lhs {
			id, ok := lhs.(*ast.Ident)
			if !ok {
				continue
			}
			obj := pass.TypesInfo.Defs[id]
			if obj == nil {
				obj = pass.TypesInfo.Uses[id]
			}
			if obj == nil || pkgLevel(obj) {
				continue
			}
			if len(as.Lhs) == len(as.Rhs) && (as.Tok == token.DEFINE || as.Tok == token.ASSIGN) && isNowCall(pass, as.Rhs[i]) {
				cand[obj] = true
			} else {
				bad[obj] = true
			}
		}
		return true
	})
	real := map[types.Object]bool{}
	for obj := range cand {
		if !bad[obj] {
			real[obj] = true
		}
	}
	for changed := true; changed; {
		changed = false
		var stack []ast.Node
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			use, ok := n.(*ast.Ident)
			if !ok || !real[pass.TypesInfo.Uses[use]] || len(stack) < 2 {
				return true
			}
			if !realUse(pass, real, stack, use) {
				delete(real, pass.TypesInfo.Uses[use])
				changed = true
			}
			return true
		})
	}
	return real
}

// realUse says whether a use of a real-time local keeps it one.
func realUse(pass *analysis.Pass, real map[types.Object]bool, stack []ast.Node, use *ast.Ident) bool {
	switch p := stack[len(stack)-2].(type) {
	case *ast.AssignStmt:
		for _, l := range p.Lhs {
			if l == use {
				return true
			}
		}
	case *ast.CallExpr:
		c := callee(pass, p)
		if isPkgFunc(c, "time", "Since") || isPkgFunc(c, "time", "Until") {
			return true
		}
		if sel, ok := ast.Unparen(p.Fun).(*ast.SelectorExpr); ok && sel.Sel.Name == "Sub" && len(p.Args) == 1 && p.Args[0] == use {
			return isReal(pass, real, sel.X)
		}
	case *ast.SelectorExpr:
		if p.X == use && p.Sel.Name == "Sub" && len(stack) >= 3 {
			if call, ok := stack[len(stack)-3].(*ast.CallExpr); ok && call.Fun == p && len(call.Args) == 1 {
				return isReal(pass, real, call.Args[0])
			}
		}
	}
	return false
}

func isNowCall(pass *analysis.Pass, e ast.Expr) bool {
	c, ok := ast.Unparen(e).(*ast.CallExpr)
	return ok && isPkgFunc(callee(pass, c), "time", "Now")
}

// ProtectedDiff: a protected-path check reads what a change touched from git.
// `git diff --name-only` follows renames, so moving a protected file away
// lists only its new name and the check passes (WP-415, 20 days in
// production). Names need -z too, or a new file's odd name is quoted or
// split. gitPaths adds -z itself.
var ProtectedDiff = &analysis.Analyzer{
	Name: "protecteddiff",
	Doc:  "a git --name-only diff that feeds a protected-path check must pass --no-renames and -z (WP-415)",
	Run:  runProtectedDiff,
}

func runProtectedDiff(pass *analysis.Pass) (any, error) {
	r := newReporter(pass)
	for _, f := range pass.Files {
		if isTestFile(pass, f) {
			continue
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil || !callsProtected(pass, fd) {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				args := literalArgs(pass, call)
				if !args["--name-only"] || (!args["diff"] && !args["diff-tree"]) {
					return true
				}
				if !args["--no-renames"] {
					r.report(call.Pos(), "this diff feeds a protected-path check and follows renames: moving a protected file away would pass; add --no-renames")
				}
				if c := callee(pass, call); !args["-z"] && (c == nil || c.Name() != "gitPaths") {
					r.report(call.Pos(), "this diff feeds a protected-path check without -z: a new file's odd name would be quoted or split")
				}
				return false
			})
		}
	}
	return nil, nil
}

func callsProtected(pass *analysis.Pass, fd *ast.FuncDecl) bool {
	found := false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if c := callee(pass, call); c != nil && strings.HasPrefix(strings.ToLower(c.Name()), "protected") {
				found = true
			}
		}
		return !found
	})
	return found
}

// literalArgs is the string constants among a call's arguments, including
// those inside slice literals and appends in them.
func literalArgs(pass *analysis.Pass, call *ast.CallExpr) map[string]bool {
	out := map[string]bool{}
	for _, a := range call.Args {
		ast.Inspect(a, func(n ast.Node) bool {
			if e, ok := n.(ast.Expr); ok {
				if s, ok := constString(pass, e); ok {
					out[s] = true
					return false
				}
			}
			return true
		})
	}
	return out
}

// StatusCreator: anyone with write access to a repo can post a commit status
// under any name, so who posted one is part of what it says (WP-416). Code
// that decodes a forge's statuses keeps the creator, and code that tests a
// status against one of Waypoint's own waypoint/* names also looks at it.
// WP-452's instance is shell in ci.yml, which this can't see.
var StatusCreator = &analysis.Analyzer{
	Name: "statuscreator",
	Doc:  "forge status decodes must keep the creator; waypoint/* status checks must look at it (WP-416)",
	Run:  runStatusCreator,
}

func runStatusCreator(pass *analysis.Pass) (any, error) {
	if !underPkg(pass.Pkg.Path(), "internal/core") {
		return nil, nil
	}
	r := newReporter(pass)
	for _, f := range pass.Files {
		if isTestFile(pass, f) {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.TypeSpec:
				if strings.HasSuffix(n.Name.Name, "Post") {
					return false
				}
			case *ast.StructType:
				tags := jsonTags(n)
				if tags["context"] && (tags["state"] || tags["status"]) && !tags["creator"] && !tags["author"] {
					r.report(n.Pos(), "this decodes a forge's commit statuses without who posted them; keep creator (anyone with write access can post any status)")
				}
			case *ast.FuncDecl:
				if n.Body != nil {
					checkOwnStatus(pass, r, n)
				}
				return true
			}
			return true
		})
	}
	return nil, nil
}

func jsonTags(st *ast.StructType) map[string]bool {
	out := map[string]bool{}
	for _, field := range st.Fields.List {
		if field.Tag == nil {
			continue
		}
		tag, err := strconv.Unquote(field.Tag.Value)
		if err != nil {
			continue
		}
		_, rest, ok := strings.Cut(tag, `json:"`)
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(rest, `"`)
		name, _, _ = strings.Cut(name, ",")
		out[name] = true
	}
	return out
}

func checkOwnStatus(pass *analysis.Pass, r *reporter, fd *ast.FuncDecl) {
	readsCreator := false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "Creator" {
			readsCreator = true
		}
		return !readsCreator
	})
	if readsCreator {
		return
	}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		cmp, ok := n.(*ast.BinaryExpr)
		if !ok || (cmp.Op != token.EQL && cmp.Op != token.NEQ) {
			return true
		}
		for _, pair := range [][2]ast.Expr{{cmp.X, cmp.Y}, {cmp.Y, cmp.X}} {
			sel, ok := pair[0].(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Name" || typeName(pass.TypesInfo.TypeOf(sel.X)) != "CommitCheck" {
				continue
			}
			if s, ok := constString(pass, pair[1]); ok && strings.HasPrefix(s, "waypoint/") {
				r.report(cmp.Pos(), "%s is compared by name alone: anyone with write access can post it; check Creator too", s)
			}
		}
		return true
	})
}

// prodEnv is what points a process at the real server (WP-537).
var prodEnv = map[string]bool{"WAYPOINT_SERVER": true, "WAYPOINT_TOKEN": true}

// TestEnv: a test run from a runner job or an agent's shell inherits the real
// server's address and a token, and a test that expects no server posts to
// production (WP-537: a guard test's hook events showed up as idle sessions
// on the autopilot tab). A package whose code reads them has a TestMain that
// clears them, so the only values a test sees are ones it set.
var TestEnv = &analysis.Analyzer{
	Name: "testenv",
	Doc:  "a package that reads WAYPOINT_SERVER or WAYPOINT_TOKEN clears them in TestMain (WP-537)",
	Run:  runTestEnv,
}

func runTestEnv(pass *analysis.Pass) (any, error) {
	var firstRead token.Pos
	hasTests := false
	cleared := map[string]bool{}
	for _, f := range pass.Files {
		test := isTestFile(pass, f)
		hasTests = hasTests || test
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			if test && fd.Recv == nil && fd.Name.Name == "TestMain" {
				collectCleared(pass, fd, cleared)
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				c := callee(pass, call)
				if !isPkgFunc(c, "os", "Getenv") && !isPkgFunc(c, "os", "LookupEnv") {
					return true
				}
				if s, ok := constString(pass, call.Args[0]); ok && prodEnv[s] && (firstRead == token.NoPos || call.Pos() < firstRead) {
					firstRead = call.Pos()
				}
				return true
			})
		}
	}
	var extraTestFiles []parsedTestFile
	if !hasTests && fastTestScanEnabled() {
		var testFirstRead token.Pos
		hasTests, testFirstRead, extraTestFiles = scanTestFilesForTestEnv(pass, cleared)
		if testFirstRead != token.NoPos && (firstRead == token.NoPos || testFirstRead < firstRead) {
			firstRead = testFirstRead
		}
	}
	if !hasTests || firstRead == token.NoPos {
		return nil, nil
	}
	r := newReporter(pass)
	for _, ef := range extraTestFiles {
		r.addFileWithSrc(ef.file, ef.src)
	}
	var missing []string
	for _, k := range []string{"WAYPOINT_SERVER", "WAYPOINT_TOKEN"} {
		if !cleared[k] {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		r.report(firstRead, "this package reads the real server's settings, and its tests inherit them: add a TestMain that clears %s", strings.Join(missing, " and "))
	}
	return nil, nil
}

// collectCleared adds the variables TestMain clears: Unsetenv or Clearenv of
// a literal, including a range over a literal list.
// unsetsRangeVar says whether the loop's body calls os.Unsetenv on its value
// variable.
func unsetsRangeVar(pass *analysis.Pass, rng *ast.RangeStmt) bool {
	v, ok := rng.Value.(*ast.Ident)
	if !ok {
		return false
	}
	obj := pass.TypesInfo.ObjectOf(v)
	found := false
	ast.Inspect(rng.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found || len(call.Args) != 1 || !isPkgFunc(callee(pass, call), "os", "Unsetenv") {
			return !found
		}
		if id, ok := ast.Unparen(call.Args[0]).(*ast.Ident); ok && obj != nil && pass.TypesInfo.Uses[id] == obj {
			found = true
		}
		return !found
	})
	return found
}

func collectCleared(pass *analysis.Pass, fd *ast.FuncDecl, cleared map[string]bool) {
	unsets := false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			c := callee(pass, call)
			if isPkgFunc(c, "os", "Clearenv") {
				for k := range prodEnv {
					cleared[k] = true
				}
			}
			if isPkgFunc(c, "os", "Unsetenv") {
				unsets = true
				if len(call.Args) == 1 {
					if s, ok := constString(pass, call.Args[0]); ok {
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
		if !ok || !unsetsRangeVar(pass, rng) {
			return true
		}
		for _, e := range lit.Elts {
			if s, ok := constString(pass, e); ok {
				cleared[s] = true
			}
		}
		return true
	})
}
