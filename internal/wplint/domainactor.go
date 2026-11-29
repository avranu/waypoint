package wplint

import (
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// DomainActor keeps a domain's Service reachable only through core: core's
// Service embeds each domain's, so an exported method on it is callable from
// the API, and every such method takes the *kernel.Actor whose access it
// checks. An exported field (direct or promoted from an embedded struct) would
// be promoted the same way, past any check (WP-ADR151 section 2).
var DomainActor = &analysis.Analyzer{
	Name: "domainactor",
	Doc:  "in a package under internal/core other than core and kernel, an exported method of Service takes a *kernel.Actor and Service has no exported field (WP-ADR151)",
	Run:  runDomainActor,
}

func runDomainActor(pass *analysis.Pass) (any, error) {
	r := newReporter(pass)
	if inPkg(pass.Pkg.Path(), "internal/core") {
		if obj, ok := pass.Pkg.Scope().Lookup("Service").(*types.TypeName); ok {
			if st, ok := obj.Type().Underlying().(*types.Struct); ok {
				checkCoreServiceEmbeds(pass, r, st, map[*types.Struct]bool{})
			}
		}
		return nil, nil
	}
	d := coreDomain(pass.Pkg.Path())
	if d == "" || d == "kernel" {
		return nil, nil
	}
	if obj, ok := pass.Pkg.Scope().Lookup("Service").(*types.TypeName); ok && !isTestPos(pass, obj) {
		checkDomainServiceType(pass, r, obj.Type(), obj.Pos(), "Service")
	}
	return nil, nil
}

func checkCoreServiceEmbeds(pass *analysis.Pass, r *reporter, st *types.Struct, seen map[*types.Struct]bool) {
	if seen[st] {
		return
	}
	seen[st] = true
	for i := 0; i < st.NumFields(); i++ {
		f := st.Field(i)
		if !f.Embedded() || (f.Pkg() == pass.Pkg && isTestPos(pass, f)) {
			continue
		}
		if named := embeddedCoreDomainNamed(f.Type()); named != nil {
			// A domain type named "Service" is checked inside its own package
			// at exact declaration positions (respecting local //wplint:ignore).
			if named.Obj().Name() != "Service" {
				checkDomainServiceType(pass, r, named, f.Pos(), f.Name())
			}
			continue
		}
		// Traverse unexported core-local embedded wrappers that might embed a domain type.
		ft := types.Unalias(f.Type())
		if p, ok := ft.(*types.Pointer); ok {
			ft = types.Unalias(p.Elem())
		}
		if n, ok := ft.(*types.Named); ok && n.Obj().Pkg() == pass.Pkg {
			if est, ok := n.Underlying().(*types.Struct); ok {
				checkCoreServiceEmbeds(pass, r, est, seen)
			}
		}
	}
}

func embeddedCoreDomainNamed(t types.Type) *types.Named {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	n, ok := t.(*types.Named)
	if !ok || n.Obj().Pkg() == nil {
		return nil
	}
	d := coreDomain(n.Obj().Pkg().Path())
	if d == "" || d == "kernel" {
		return nil
	}
	return n
}

func checkDomainServiceType(pass *analysis.Pass, r *reporter, t types.Type, fallbackPos token.Pos, label string) {
	seen := map[*types.Struct]bool{}
	var walkFields func(st *types.Struct)
	walkFields = func(st *types.Struct) {
		if seen[st] {
			return
		}
		seen[st] = true
		for i := 0; i < st.NumFields(); i++ {
			f := st.Field(i)
			if f.Pkg() == pass.Pkg && isTestPos(pass, f) {
				continue
			}
			if f.Exported() {
				pos := fallbackPos
				if f.Pkg() == pass.Pkg && f.Pos().IsValid() {
					pos = f.Pos()
				}
				r.report(pos, "%s.%s is exported, and core.Service embeds Service, so the API could read it past every access check: unexport it (WP-ADR151)", label, f.Name())
				continue
			}
			if f.Embedded() {
				ft := types.Unalias(f.Type())
				if p, ok := ft.(*types.Pointer); ok {
					ft = types.Unalias(p.Elem())
				}
				if est, ok := ft.Underlying().(*types.Struct); ok {
					walkFields(est)
				}
			}
		}
	}
	if st, ok := t.Underlying().(*types.Struct); ok {
		walkFields(st)
	}
	mset := types.NewMethodSet(types.NewPointer(t))
	for i := 0; i < mset.Len(); i++ {
		fn, ok := mset.At(i).Obj().(*types.Func)
		if !ok || !fn.Exported() {
			continue
		}
		if fn.Pkg() == pass.Pkg && isTestPos(pass, fn) {
			continue
		}
		if takesActor(fn) {
			continue
		}
		pos := fallbackPos
		if fn.Pkg() == pass.Pkg && fn.Pos().IsValid() {
			pos = fn.Pos()
		}
		r.report(pos, "exported %s.%s has no *kernel.Actor parameter, and core.Service embeds Service, so the API can call it with no access check: take the actor, or unexport it (WP-ADR151)", label, fn.Name())
	}
}

func takesActor(fn *types.Func) bool {
	sig := fn.Type().(*types.Signature)
	for i := 0; i < sig.Params().Len(); i++ {
		t := sig.Params().At(i).Type()
		if _, ok := types.Unalias(t).(*types.Pointer); ok && kernelNamed(t, "Actor") {
			return true
		}
	}
	return false
}

func isTestPos(pass *analysis.Pass, o types.Object) bool {
	tf := pass.Fset.File(o.Pos())
	return tf != nil && strings.HasSuffix(tf.Name(), "_test.go")
}
