package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

// tryOverlapPreflight deterministically resolves single-file Go PR overlaps
// when ALL of the following hold with exact AST certainty:
//  1. Both pinned head SHAs match live refs and have a single unique merge-base
//     (no criss-cross merges, no unstacked branch containment).
//  2. `git merge-tree --write-tree` proves a clean 3-way merge.
//  3. The single shared file is a `.go` file whose mergeBase, headA, and headB
//     versions all parse with zero go/parser errors (with ParseComments).
//  4. Package name, imports, all non-func top-level declarations (types,
//     structs, interfaces, consts, vars), every function/method name, receiver,
//     signature, doc comment, and every comment/directive (//go:build,
//     //go:embed, //go:noinline, //go:linkname, etc.) outside the modified
//     function bodies are byte-identical across mergeBase, headA, and headB.
//  5. PR A and PR B only modify strictly disjoint function bodies (excluding
//     init()), with disjoint non-empty receiver types, zero direct OR
//     transitive intra-file call/initializer reachability between them, zero
//     unchanged same-file functions/initializers referencing both touched sets,
//     zero shared package-level var references across the entire Go package
//     (including sibling files in the same directory), and zero external files
//     referencing both touched function names (checked conservatively via git grep).
//
// Any non-Go file, parse error, ambiguity, or semantic interaction fails closed
// (returns false and logs the rejecting gate) so the LLM performs the full
// goal-aware assessment.
func (p *runnerProc) tryOverlapPreflight(ctx context.Context, run *jobRun, repoKey, bare string, env []string, headA string, pf *core.OverlapPreflight) (outcome, bool) {
	fail := func(why string) (outcome, bool) {
		if run != nil && run.out != nil && why != "" {
			fmt.Fprintf(run.out, "deterministic overlap preflight skipped (%s); falling back to LLM\n", why)
		}
		return outcome{}, false
	}
	if pf == nil || len(pf.SharedFiles) != 1 || pf.OtherBranch == "" || headA == "" || bare == "" {
		return fail("missing preflight inputs")
	}
	if pf.ExpectedHeadA == "" || pf.ExpectedHeadB == "" {
		return fail("missing pinned head SHAs")
	}
	if !strings.EqualFold(strings.TrimSpace(headA), strings.TrimSpace(pf.ExpectedHeadA)) {
		return fail("headA SHA moved")
	}
	rel := filepath.ToSlash(strings.TrimSpace(pf.SharedFiles[0]))
	if !strings.HasSuffix(rel, ".go") {
		return fail("non-Go shared file")
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// Ensure OtherBranch is available in bare under repoLock with a force
	// refspec so concurrent jobs never race on packed-refs and rebased PRs
	// fetch cleanly.
	otherRef := "refs/remotes/origin/" + pf.OtherBranch
	mu := p.repoLock(repoKey)
	mu.Lock()
	_, fetchErr := p.gitIn(pctx, bare, nil, env, "fetch", "--no-tags", "origin", "+refs/heads/"+pf.OtherBranch+":"+otherRef)
	mu.Unlock()

	headB, err := p.git(pctx, bare, "rev-parse", "--verify", otherRef+"^{commit}")
	if err != nil || headB == "" {
		if fetchErr != nil {
			return fail("fetch OtherBranch failed")
		}
		return fail("unable to resolve OtherBranch")
	}
	if !strings.EqualFold(strings.TrimSpace(headB), strings.TrimSpace(pf.ExpectedHeadB)) {
		return fail("headB SHA moved")
	}
	if strings.EqualFold(headA, headB) {
		return fail("identical heads")
	}

	// Require a single unique merge-base (reject criss-cross merges where
	// merge-tree uses a virtual merge base).
	basesOut, err := p.git(pctx, bare, "merge-base", "--all", headA, headB)
	if err != nil || basesOut == "" {
		return fail("merge-base lookup failed")
	}
	var bases []string
	for line := range strings.SplitSeq(basesOut, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			bases = append(bases, s)
		}
	}
	if len(bases) != 1 {
		return fail("multiple merge-bases")
	}
	mergeBase := bases[0]
	// Never resolve unstacked branches where one already contains the other.
	if strings.EqualFold(mergeBase, headA) || strings.EqualFold(mergeBase, headB) {
		return fail("branch containment")
	}

	// Prove clean 3-way merge using git merge-tree --write-tree (git >= 2.38).
	if _, err := p.git(pctx, bare, "merge-tree", "--write-tree", headA, headB); err != nil {
		return fail("3-way merge conflict")
	}

	// Read exact raw file bytes for mergeBase, headA, and headB.
	baseSrc, err0 := p.gitRaw(pctx, bare, nil, nil, "show", mergeBase+":"+rel)
	srcA, err1 := p.gitRaw(pctx, bare, nil, nil, "show", headA+":"+rel)
	srcB, err2 := p.gitRaw(pctx, bare, nil, nil, "show", headB+":"+rel)
	if err0 != nil || err1 != nil || err2 != nil {
		return fail("unable to read shared file across revisions")
	}

	// Parse the shared file first to know its package name, then collect
	// package-level var names, sibling function bodies, and var initializers
	// from sibling .go files in the same package directory across mergeBase,
	// headA, and headB (Audit 6989.5, 7051.2).
	baseParsed, okBase := parseGoForPreflight(rel, baseSrc)
	if !okBase {
		return fail("base Go parse failed")
	}
	sibPkg, okSib := p.siblingPackageInfo(pctx, bare, rel, baseParsed.pkgName, mergeBase, headA, headB)
	if !okSib {
		return fail("sibling package inspection failed")
	}

	keysA, keysB, bareA, bareB, reason, ok := goASTDisjointFuncEdits(rel, baseSrc, srcA, srcB, sibPkg)
	if !ok {
		return fail(reason)
	}

	// Fail closed if any OTHER file in the repository at headA or headB
	// references both a touched A function and a touched B function (cross-file
	// glue / integration coupling).
	if p.externalFileReferencesBoth(pctx, bare, rel, headA, bareA, bareB) ||
		p.externalFileReferencesBoth(pctx, bare, rel, headB, bareA, bareB) {
		return fail("external file references both touched functions")
	}

	dec := proverlap.ReconcileDecision{
		Action:           proverlap.ActionKeepSeparate,
		Summary:          fmt.Sprintf("Deterministic preflight: clean 3-way merge in %s touching independent Go function bodies (%s vs %s) with identical declarations, directives, and signatures.", rel, strings.Join(keysA, ", "), strings.Join(keysB, ", ")),
		GoalAlignment:    "Not LLM-evaluated (deterministic preflight): both pull requests only modify independent, non-interacting Go function bodies in the single shared file with identical signatures, types, imports, directives, and clean 3-way merge.",
		ArchitecturePlan: fmt.Sprintf("Merge independently without stacking; %s changes (%s) and (%s) have identical signatures and no shared receiver, package state, transitive/third-party intra-file callers, or cross-file co-references.", rel, strings.Join(keysA, ", "), strings.Join(keysB, ", ")),
	}
	structured, err := json.Marshal(dec)
	if err != nil {
		return fail("marshal preflight decision failed")
	}
	if run != nil && run.out != nil {
		fmt.Fprintf(run.out, "deterministic overlap preflight (go AST): %s merges cleanly and touches independent functions (%s vs %s) -> keep_separate\n",
			rel, strings.Join(keysA, ", "), strings.Join(keysB, ", "))
	}
	return outcome{
		State: "done",
		Result: map[string]any{
			"answer":     string(structured),
			"structured": json.RawMessage(structured),
			"cli":        "preflight",
			"base":       headA,
			"commits":    []string{},
			"preflight":  true,
		},
	}, true
}

type siblingPackageGraph struct {
	pkgVars    map[string]bool
	funcIdents map[string]map[string]bool
	varInits   map[string]map[string]bool
}

// siblingPackageInfo parses all sibling non-test .go files in the same
// directory and Go package as sharedRel across the given commit revisions to
// collect package-level var names, var initializer idents, and sibling
// function body idents so transitive package-wide call/state coupling cannot
// bypass preflight (Audit 6989.5, 7051.2). Fails closed on git or parse errors.
func (p *runnerProc) siblingPackageInfo(ctx context.Context, bare, sharedRel, pkgName string, revs ...string) (siblingPackageGraph, bool) {
	dir := path.Dir(sharedRel)
	out := siblingPackageGraph{
		pkgVars:    map[string]bool{},
		funcIdents: map[string]map[string]bool{},
		varInits:   map[string]map[string]bool{},
	}
	seenBlob := map[string]bool{}
	for _, rev := range revs {
		var treeArg string
		if dir == "." || dir == "" {
			treeArg = rev
		} else {
			treeArg = rev + ":" + dir
		}
		raw, err := p.git(ctx, bare, "ls-tree", treeArg)
		if err != nil {
			return siblingPackageGraph{}, false
		}
		for line := range strings.SplitSeq(raw, "\n") {
			meta, name, ok := strings.Cut(line, "\t")
			if !ok {
				continue
			}
			fields := strings.Fields(meta)
			if len(fields) < 3 || fields[1] != "blob" {
				continue
			}
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			sibRel := name
			if dir != "." && dir != "" {
				sibRel = dir + "/" + name
			}
			if sibRel == sharedRel {
				continue
			}
			blobSHA := fields[2]
			if seenBlob[blobSHA] {
				continue
			}
			seenBlob[blobSHA] = true
			src, err := p.gitRaw(ctx, bare, nil, nil, "cat-file", "blob", blobSHA)
			if err != nil {
				return siblingPackageGraph{}, false
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, sibRel, src, 0)
			if err != nil || f == nil {
				return siblingPackageGraph{}, false
			}
			if f.Name == nil || f.Name.Name != pkgName {
				continue
			}
			for _, d := range f.Decls {
				switch decl := d.(type) {
				case *ast.GenDecl:
					if decl.Tok != token.VAR {
						continue
					}
					for _, spec := range decl.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok {
							continue
						}
						initIdents := map[string]bool{}
						for _, v := range vs.Values {
							ast.Inspect(v, func(n ast.Node) bool {
								if id, ok := n.(*ast.Ident); ok && id.Name != "" {
									initIdents[id.Name] = true
								}
								return true
							})
						}
						for _, nm := range vs.Names {
							if nm.Name != "" && nm.Name != "_" {
								out.pkgVars[nm.Name] = true
								dst := out.varInits[nm.Name]
								if dst == nil {
									dst = map[string]bool{}
									out.varInits[nm.Name] = dst
								}
								for id := range initIdents {
									dst[id] = true
								}
							}
						}
					}
				case *ast.FuncDecl:
					if decl.Name == nil || decl.Body == nil {
						continue
					}
					dst := out.funcIdents[decl.Name.Name]
					if dst == nil {
						dst = map[string]bool{}
						out.funcIdents[decl.Name.Name] = dst
					}
					ast.Inspect(decl.Body, func(n ast.Node) bool {
						if id, ok := n.(*ast.Ident); ok && id.Name != "" {
							dst[id.Name] = true
						}
						return true
					})
				}
			}
		}
	}
	return out, true
}

// externalFileReferencesBoth returns true (or fails closed true on git errors)
// if any file other than sharedRel at rev references at least one identifier in
// namesA AND at least one identifier in namesB.
func (p *runnerProc) externalFileReferencesBoth(ctx context.Context, bare, sharedRel, rev string, namesA, namesB []string) bool {
	filesFor := func(names []string) (map[string]bool, bool) {
		out := map[string]bool{}
		for _, name := range names {
			if name == "" {
				continue
			}
			// Grep the commit tree directly and skip sharedRel in Go (avoids
			// bare-repo pathspec quirks and returns exit 0 whenever name is in
			// sharedRel; exit 1 with empty output means no matches).
			raw, err := p.git(ctx, bare, "grep", "-l", "-w", "-F", name, rev)
			if err != nil {
				if strings.TrimSpace(raw) == "" && gitExitCode(err) == 1 {
					continue
				}
				return nil, false
			}
			for line := range strings.SplitSeq(raw, "\n") {
				line = strings.TrimSpace(line)
				if _, fpath, hasColon := strings.Cut(line, ":"); hasColon && fpath != "" && fpath != sharedRel {
					out[fpath] = true
				}
			}
		}
		return out, true
	}
	filesA, okA := filesFor(namesA)
	if !okA {
		return true
	}
	if len(filesA) == 0 {
		return false
	}
	filesB, okB := filesFor(namesB)
	if !okB {
		return true
	}
	for f := range filesA {
		if filesB[f] {
			return true
		}
	}
	return false
}

type parsedGoComment struct {
	start token.Pos
	end   token.Pos
	text  string
}

type parsedGoFunc struct {
	key       string // "FuncName" or "RecvType.MethodName"
	name      string
	receiver  string
	docText   string
	sigText   string
	bodyText  string
	bodyStart token.Pos
	bodyEnd   token.Pos
	idents    map[string]bool
}

type parsedGoFile struct {
	pkgName     string
	pkgDoc      string
	nonFuncs    []string
	pkgVars     map[string]bool
	pkgVarInits map[string]map[string]bool
	funcs       []parsedGoFunc
	comments    []parsedGoComment
}

func parseGoForPreflight(filename, src string) (*parsedGoFile, bool) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil || file == nil {
		return nil, false
	}
	render := func(node any) (string, bool) {
		var buf bytes.Buffer
		if err := printer.Fprint(&buf, fset, node); err != nil {
			return "", false
		}
		return buf.String(), true
	}
	commentGroupText := func(cg *ast.CommentGroup) string {
		if cg == nil {
			return ""
		}
		var b strings.Builder
		for _, c := range cg.List {
			b.WriteString(c.Text)
			b.WriteByte('\n')
		}
		return b.String()
	}
	out := &parsedGoFile{
		pkgName:     file.Name.Name,
		pkgDoc:      commentGroupText(file.Doc),
		pkgVars:     map[string]bool{},
		pkgVarInits: map[string]map[string]bool{},
	}
	for _, cg := range file.Comments {
		out.comments = append(out.comments, parsedGoComment{
			start: cg.Pos(),
			end:   cg.End(),
			text:  commentGroupText(cg),
		})
	}
	for _, d := range file.Decls {
		fn, isFunc := d.(*ast.FuncDecl)
		if !isFunc {
			s, ok := render(d)
			if !ok {
				return nil, false
			}
			// Include declaration doc comment in nonFuncs so //go:embed or
			// doc/directive edits on types/vars/consts always fail closed.
			if gd, ok := d.(*ast.GenDecl); ok {
				s = commentGroupText(gd.Doc) + s
				if gd.Tok == token.VAR {
					for _, spec := range gd.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok {
							continue
						}
						initIdents := map[string]bool{}
						for _, v := range vs.Values {
							ast.Inspect(v, func(n ast.Node) bool {
								if id, ok := n.(*ast.Ident); ok && id.Name != "" {
									initIdents[id.Name] = true
								}
								return true
							})
						}
						for _, nm := range vs.Names {
							if nm.Name != "" && nm.Name != "_" {
								out.pkgVars[nm.Name] = true
								out.pkgVarInits[nm.Name] = initIdents
							}
						}
					}
				}
			}
			out.nonFuncs = append(out.nonFuncs, s)
			continue
		}
		if fn.Name == nil || fn.Body == nil {
			return nil, false
		}
		recvType := goRecvBaseType(fn.Recv)
		// Render signature without body so we detect ANY signature/receiver/
		// type-param/return-type change with exact AST fidelity.
		sigCopy := &ast.FuncDecl{
			Recv: fn.Recv,
			Name: fn.Name,
			Type: fn.Type,
		}
		sigText, ok := render(sigCopy)
		if !ok {
			return nil, false
		}
		bodyText, ok := render(fn.Body)
		if !ok {
			return nil, false
		}
		idents := map[string]bool{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name != "" {
				idents[id.Name] = true
			}
			return true
		})
		key := fn.Name.Name
		if recvType != "" {
			key = recvType + "." + key
		}
		out.funcs = append(out.funcs, parsedGoFunc{
			key:       key,
			name:      fn.Name.Name,
			receiver:  recvType,
			docText:   commentGroupText(fn.Doc),
			sigText:   sigText,
			bodyText:  bodyText,
			bodyStart: fn.Body.Lbrace,
			bodyEnd:   fn.Body.Rbrace,
			idents:    idents,
		})
	}
	return out, true
}

func goRecvBaseType(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	expr := recv.List[0].Type
	for {
		switch t := expr.(type) {
		case *ast.StarExpr:
			expr = t.X
		case *ast.IndexExpr:
			expr = t.X
		case *ast.IndexListExpr:
			expr = t.X
		case *ast.Ident:
			return t.Name
		default:
			return ""
		}
	}
}

// outerCommentTexts returns every comment group in f that does NOT lie
// strictly inside one of the modified function bodies (idxSet). This captures
// //go:build, //go:embed, //go:noinline, //go:linkname, file headers, and all
// free/declaration comments outside edited bodies.
func outerCommentTexts(f *parsedGoFile, idxSet map[int]bool) []string {
	var out []string
	for _, c := range f.comments {
		insideModified := false
		for i := range idxSet {
			fn := f.funcs[i]
			if c.start > fn.bodyStart && c.end < fn.bodyEnd {
				insideModified = true
				break
			}
		}
		if !insideModified {
			out = append(out, c.text)
		}
	}
	return out
}

type intraFileGraph struct {
	funcIdents map[string]map[string]bool
	varInits   map[string]map[string]bool
}

func buildPackageGraph(sib siblingPackageGraph, files ...*parsedGoFile) intraFileGraph {
	g := intraFileGraph{
		funcIdents: map[string]map[string]bool{},
		varInits:   map[string]map[string]bool{},
	}
	for fnName, ids := range sib.funcIdents {
		dst := map[string]bool{}
		for id := range ids {
			dst[id] = true
		}
		g.funcIdents[fnName] = dst
	}
	for vName, ids := range sib.varInits {
		dst := map[string]bool{}
		for id := range ids {
			dst[id] = true
		}
		g.varInits[vName] = dst
	}
	for _, f := range files {
		for _, fn := range f.funcs {
			dst := g.funcIdents[fn.name]
			if dst == nil {
				dst = map[string]bool{}
				g.funcIdents[fn.name] = dst
			}
			for id := range fn.idents {
				dst[id] = true
			}
		}
		for v, ids := range f.pkgVarInits {
			dst := g.varInits[v]
			if dst == nil {
				dst = map[string]bool{}
				g.varInits[v] = dst
			}
			for id := range ids {
				dst[id] = true
			}
		}
	}
	return g
}

func (g intraFileGraph) closureFromIdents(seeds ...map[string]bool) map[string]bool {
	seen := map[string]bool{}
	var queue []string
	enqueue := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			queue = append(queue, id)
		}
	}
	for _, s := range seeds {
		for id := range s {
			enqueue(id)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if nexts, ok := g.funcIdents[cur]; ok {
			for id := range nexts {
				enqueue(id)
			}
		}
		if nexts, ok := g.varInits[cur]; ok {
			for id := range nexts {
				enqueue(id)
			}
		}
	}
	return seen
}

func (g intraFileGraph) closureForFuncIndices(indices []int, files ...*parsedGoFile) map[string]bool {
	var seeds []map[string]bool
	for _, idx := range indices {
		for _, f := range files {
			seeds = append(seeds, f.funcs[idx].idents)
		}
	}
	return g.closureFromIdents(seeds...)
}

func goASTDisjointFuncEdits(filename, baseSrc, srcA, srcB string, sib siblingPackageGraph) (keysA, keysB, bareA, bareB []string, reason string, ok bool) {
	base, ok0 := parseGoForPreflight(filename, baseSrc)
	fa, ok1 := parseGoForPreflight(filename, srcA)
	fb, ok2 := parseGoForPreflight(filename, srcB)
	if !ok0 || !ok1 || !ok2 {
		return nil, nil, nil, nil, "Go AST parse error", false
	}
	// Require exact same package, package doc, imports, and non-func top-level
	// declarations (types, structs, interfaces, vars, consts) across all 3 versions.
	if base.pkgName != fa.pkgName || base.pkgName != fb.pkgName ||
		base.pkgDoc != fa.pkgDoc || base.pkgDoc != fb.pkgDoc {
		return nil, nil, nil, nil, "package header or doc changed", false
	}
	if !slices.Equal(base.nonFuncs, fa.nonFuncs) || !slices.Equal(base.nonFuncs, fb.nonFuncs) {
		return nil, nil, nil, nil, "non-function declaration changed", false
	}
	// Require exact same function declaration list, doc/directives, and
	// signatures in order (zero renames, additions, deletions, or directive/sig edits).
	if len(base.funcs) != len(fa.funcs) || len(base.funcs) != len(fb.funcs) {
		return nil, nil, nil, nil, "function declaration list changed", false
	}
	var idxA, idxB []int
	modSet := map[int]bool{}
	for i := range base.funcs {
		bf, af, bfn := base.funcs[i], fa.funcs[i], fb.funcs[i]
		if bf.sigText != af.sigText || bf.sigText != bfn.sigText ||
			bf.docText != af.docText || bf.docText != bfn.docText {
			return nil, nil, nil, nil, "function signature or doc/directive changed", false
		}
		if bf.bodyText != af.bodyText {
			if bf.name == "init" {
				return nil, nil, nil, nil, "init() modified", false
			}
			idxA = append(idxA, i)
			modSet[i] = true
		}
		if bf.bodyText != bfn.bodyText {
			if bf.name == "init" {
				return nil, nil, nil, nil, "init() modified", false
			}
			idxB = append(idxB, i)
			modSet[i] = true
		}
	}
	if len(idxA) == 0 || len(idxB) == 0 {
		return nil, nil, nil, nil, "no function body edits detected", false
	}
	// Fail closed on any comment or directive change (//go:build, //go:embed,
	// //go:noinline, //go:linkname, free comments) outside modified bodies.
	outerBase := outerCommentTexts(base, modSet)
	if !slices.Equal(outerBase, outerCommentTexts(fa, modSet)) ||
		!slices.Equal(outerBase, outerCommentTexts(fb, modSet)) {
		return nil, nil, nil, nil, "comment or compiler directive outside edited bodies changed", false
	}
	// Reject overlapping function indices, matching keys, or shared non-empty receivers.
	for _, ia := range idxA {
		aBase := base.funcs[ia]
		for _, ib := range idxB {
			if ia == ib {
				return nil, nil, nil, nil, "same function modified by both PRs", false
			}
			bBase := base.funcs[ib]
			if aBase.key == bBase.key {
				return nil, nil, nil, nil, "matching function key modified", false
			}
			if aBase.receiver != "" && aBase.receiver == bBase.receiver {
				return nil, nil, nil, nil, "sibling methods on same receiver modified", false
			}
		}
	}

	// Build package-wide call/initializer graph across shared file (base, A, B)
	// and all sibling non-test .go files in the same package (Audit 7051.2).
	g := buildPackageGraph(sib, base, fa, fb)
	reachA := g.closureForFuncIndices(idxA, base, fa, fb)
	reachB := g.closureForFuncIndices(idxB, base, fa, fb)
	for _, ib := range idxB {
		if reachA[base.funcs[ib].name] {
			return nil, nil, nil, nil, "PR A transitively references PR B function", false
		}
	}
	for _, ia := range idxA {
		if reachB[base.funcs[ia].name] {
			return nil, nil, nil, nil, "PR B transitively references PR A function", false
		}
	}

	// Audit 6989.4 & 7051.2: fail closed if ANY unchanged function or package-var
	// initializer in this file OR any sibling file of the same package transitively
	// reaches BOTH a touched A function and a touched B function.
	reachesBoth := func(cl map[string]bool) bool {
		var hitA, hitB bool
		for _, ia := range idxA {
			if cl[base.funcs[ia].name] {
				hitA = true
				break
			}
		}
		if !hitA {
			return false
		}
		for _, ib := range idxB {
			if cl[base.funcs[ib].name] {
				hitB = true
				break
			}
		}
		return hitA && hitB
	}
	for i := range base.funcs {
		if modSet[i] {
			continue
		}
		if reachesBoth(g.closureForFuncIndices([]int{i}, base, fa, fb)) {
			return nil, nil, nil, nil, "same-file caller references both touched functions", false
		}
	}
	for v := range base.pkgVars {
		if reachesBoth(g.closureFromIdents(base.pkgVarInits[v])) {
			return nil, nil, nil, nil, "package-var initializer references both touched functions", false
		}
	}
	for _, ids := range sib.funcIdents {
		if reachesBoth(g.closureFromIdents(ids)) {
			return nil, nil, nil, nil, "sibling-file caller transitively references both touched functions", false
		}
	}
	for _, ids := range sib.varInits {
		if reachesBoth(g.closureFromIdents(ids)) {
			return nil, nil, nil, nil, "sibling-file package-var initializer references both touched functions", false
		}
	}

	// Shared mutable package-level variable (in this file OR any sibling file
	// of the same package, Audit 6989.5 & 7051.2) referenced by both closures -> fail closed.
	for v := range base.pkgVars {
		if reachA[v] && reachB[v] {
			return nil, nil, nil, nil, "shared package-level variable in file", false
		}
	}
	for v := range sib.pkgVars {
		if reachA[v] && reachB[v] {
			return nil, nil, nil, nil, "shared package-level variable in package", false
		}
	}

	seenBareA, seenBareB := map[string]bool{}, map[string]bool{}
	for _, ia := range idxA {
		keysA = append(keysA, base.funcs[ia].key)
		if nm := base.funcs[ia].name; !seenBareA[nm] {
			seenBareA[nm] = true
			bareA = append(bareA, nm)
		}
	}
	for _, ib := range idxB {
		keysB = append(keysB, base.funcs[ib].key)
		if nm := base.funcs[ib].name; !seenBareB[nm] {
			seenBareB[nm] = true
			bareB = append(bareB, nm)
		}
	}
	slices.Sort(keysA)
	slices.Sort(keysB)
	slices.Sort(bareA)
	slices.Sort(bareB)
	return keysA, keysB, bareA, bareB, "", true
}
