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
//     shared package-level var references across their closures, and zero
//     external files referencing both touched function names.
//
// Any non-Go file, parse error, ambiguity, or semantic interaction fails closed
// (returns false) so the LLM performs the full goal-aware assessment.
func (p *runnerProc) tryOverlapPreflight(ctx context.Context, run *jobRun, repoKey, bare string, env []string, headA string, pf *core.OverlapPreflight) (outcome, bool) {
	if pf == nil || len(pf.SharedFiles) != 1 || pf.OtherBranch == "" || headA == "" || bare == "" {
		return outcome{}, false
	}
	if pf.ExpectedHeadA == "" || pf.ExpectedHeadB == "" {
		return outcome{}, false
	}
	if !strings.EqualFold(strings.TrimSpace(headA), strings.TrimSpace(pf.ExpectedHeadA)) {
		return outcome{}, false
	}
	rel := filepath.ToSlash(strings.TrimSpace(pf.SharedFiles[0]))
	if !strings.HasSuffix(rel, ".go") {
		return outcome{}, false
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// Ensure OtherBranch is available in bare under repoLock with a force
	// refspec so concurrent jobs never race on packed-refs and rebased PRs
	// fetch cleanly.
	otherRef := "refs/remotes/origin/" + pf.OtherBranch
	mu := p.repoLock(repoKey)
	mu.Lock()
	_, _ = p.gitIn(pctx, bare, nil, env, "fetch", "--no-tags", "origin", "+refs/heads/"+pf.OtherBranch+":"+otherRef)
	mu.Unlock()

	headB, err := p.git(pctx, bare, "rev-parse", "--verify", otherRef+"^{commit}")
	if err != nil || headB == "" {
		return outcome{}, false
	}
	if !strings.EqualFold(strings.TrimSpace(headB), strings.TrimSpace(pf.ExpectedHeadB)) {
		return outcome{}, false
	}
	if strings.EqualFold(headA, headB) {
		return outcome{}, false
	}

	// Require a single unique merge-base (reject criss-cross merges where
	// merge-tree uses a virtual merge base).
	basesOut, err := p.git(pctx, bare, "merge-base", "--all", headA, headB)
	if err != nil || basesOut == "" {
		return outcome{}, false
	}
	var bases []string
	for line := range strings.SplitSeq(basesOut, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			bases = append(bases, s)
		}
	}
	if len(bases) != 1 {
		return outcome{}, false
	}
	mergeBase := bases[0]
	// Never resolve unstacked branches where one already contains the other.
	if strings.EqualFold(mergeBase, headA) || strings.EqualFold(mergeBase, headB) {
		return outcome{}, false
	}

	// Prove clean 3-way merge using git merge-tree --write-tree (git >= 2.38).
	if _, err := p.git(pctx, bare, "merge-tree", "--write-tree", headA, headB); err != nil {
		return outcome{}, false
	}

	// Read exact raw file bytes for mergeBase, headA, and headB.
	baseSrc, err0 := p.gitRaw(pctx, bare, nil, nil, "show", mergeBase+":"+rel)
	srcA, err1 := p.gitRaw(pctx, bare, nil, nil, "show", headA+":"+rel)
	srcB, err2 := p.gitRaw(pctx, bare, nil, nil, "show", headB+":"+rel)
	if err0 != nil || err1 != nil || err2 != nil {
		return outcome{}, false
	}

	keysA, keysB, bareA, bareB, ok := goASTDisjointFuncEdits(rel, baseSrc, srcA, srcB)
	if !ok {
		return outcome{}, false
	}

	// Fail closed if any OTHER file in the repository at headA or headB
	// references both a touched A function and a touched B function (cross-file
	// glue / integration coupling).
	if p.externalFileReferencesBoth(pctx, bare, rel, headA, bareA, bareB) ||
		p.externalFileReferencesBoth(pctx, bare, rel, headB, bareA, bareB) {
		return outcome{}, false
	}

	dec := proverlap.ReconcileDecision{
		Action:           proverlap.ActionKeepSeparate,
		Summary:          fmt.Sprintf("Deterministic preflight: clean 3-way merge in %s touching independent Go function bodies (%s vs %s) with identical declarations, directives, and signatures.", rel, strings.Join(keysA, ", "), strings.Join(keysB, ", ")),
		GoalAlignment:    "Not LLM-evaluated (deterministic preflight): both pull requests only modify independent, non-interacting Go function bodies in the single shared file with identical signatures, types, imports, directives, and clean 3-way merge.",
		ArchitecturePlan: fmt.Sprintf("Merge independently without stacking; %s changes (%s) and (%s) have identical signatures and no shared receiver, package state, transitive intra-file calls, or cross-file co-references.", rel, strings.Join(keysA, ", "), strings.Join(keysB, ", ")),
	}
	structured, err := json.Marshal(dec)
	if err != nil {
		return outcome{}, false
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
				if _, path, hasColon := strings.Cut(line, ":"); hasColon && path != "" && path != sharedRel {
					out[path] = true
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

// transitiveIdents computes the set of identifiers transitively reachable from
// seedIndices across the intra-file call graph and package-var initializers of
// all three parsed file versions (base, fa, fb).
func transitiveIdents(seedIndices []int, files ...*parsedGoFile) map[string]bool {
	// Map bare function/method names -> union of all idents in any matching
	// function across all versions.
	funcIdentsByName := map[string]map[string]bool{}
	varInits := map[string]map[string]bool{}
	for _, f := range files {
		for _, fn := range f.funcs {
			dst := funcIdentsByName[fn.name]
			if dst == nil {
				dst = map[string]bool{}
				funcIdentsByName[fn.name] = dst
			}
			for id := range fn.idents {
				dst[id] = true
			}
		}
		for v, ids := range f.pkgVarInits {
			dst := varInits[v]
			if dst == nil {
				dst = map[string]bool{}
				varInits[v] = dst
			}
			for id := range ids {
				dst[id] = true
			}
		}
	}

	seen := map[string]bool{}
	var queue []string
	enqueue := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			queue = append(queue, id)
		}
	}
	for _, idx := range seedIndices {
		for _, f := range files {
			for id := range f.funcs[idx].idents {
				enqueue(id)
			}
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if nexts, ok := funcIdentsByName[cur]; ok {
			for id := range nexts {
				enqueue(id)
			}
		}
		if nexts, ok := varInits[cur]; ok {
			for id := range nexts {
				enqueue(id)
			}
		}
	}
	return seen
}

func goASTDisjointFuncEdits(filename, baseSrc, srcA, srcB string) (keysA, keysB, bareA, bareB []string, ok bool) {
	base, ok0 := parseGoForPreflight(filename, baseSrc)
	fa, ok1 := parseGoForPreflight(filename, srcA)
	fb, ok2 := parseGoForPreflight(filename, srcB)
	if !ok0 || !ok1 || !ok2 {
		return nil, nil, nil, nil, false
	}
	// Require exact same package, package doc, imports, and non-func top-level
	// declarations (types, structs, interfaces, vars, consts) across all 3 versions.
	if base.pkgName != fa.pkgName || base.pkgName != fb.pkgName ||
		base.pkgDoc != fa.pkgDoc || base.pkgDoc != fb.pkgDoc {
		return nil, nil, nil, nil, false
	}
	if !slices.Equal(base.nonFuncs, fa.nonFuncs) || !slices.Equal(base.nonFuncs, fb.nonFuncs) {
		return nil, nil, nil, nil, false
	}
	// Require exact same function declaration list, doc/directives, and
	// signatures in order (zero renames, additions, deletions, or directive/sig edits).
	if len(base.funcs) != len(fa.funcs) || len(base.funcs) != len(fb.funcs) {
		return nil, nil, nil, nil, false
	}
	var idxA, idxB []int
	modSet := map[int]bool{}
	for i := range base.funcs {
		bf, af, bfn := base.funcs[i], fa.funcs[i], fb.funcs[i]
		if bf.sigText != af.sigText || bf.sigText != bfn.sigText ||
			bf.docText != af.docText || bf.docText != bfn.docText {
			return nil, nil, nil, nil, false
		}
		if bf.bodyText != af.bodyText {
			if bf.name == "init" {
				return nil, nil, nil, nil, false
			}
			idxA = append(idxA, i)
			modSet[i] = true
		}
		if bf.bodyText != bfn.bodyText {
			if bf.name == "init" {
				return nil, nil, nil, nil, false
			}
			idxB = append(idxB, i)
			modSet[i] = true
		}
	}
	if len(idxA) == 0 || len(idxB) == 0 {
		return nil, nil, nil, nil, false
	}
	// Fail closed on any comment or directive change (//go:build, //go:embed,
	// //go:noinline, //go:linkname, free comments) outside modified bodies.
	outerBase := outerCommentTexts(base, modSet)
	if !slices.Equal(outerBase, outerCommentTexts(fa, modSet)) ||
		!slices.Equal(outerBase, outerCommentTexts(fb, modSet)) {
		return nil, nil, nil, nil, false
	}
	// Reject overlapping function indices, matching keys, or shared non-empty receivers.
	for _, ia := range idxA {
		aBase := base.funcs[ia]
		for _, ib := range idxB {
			if ia == ib {
				return nil, nil, nil, nil, false
			}
			bBase := base.funcs[ib]
			if aBase.key == bBase.key {
				return nil, nil, nil, nil, false
			}
			if aBase.receiver != "" && aBase.receiver == bBase.receiver {
				return nil, nil, nil, nil, false
			}
		}
	}
	// Transitive intra-file call & package-var coupling check across base, A, B.
	reachA := transitiveIdents(idxA, base, fa, fb)
	reachB := transitiveIdents(idxB, base, fa, fb)
	for _, ib := range idxB {
		if reachA[base.funcs[ib].name] {
			return nil, nil, nil, nil, false
		}
	}
	for _, ia := range idxA {
		if reachB[base.funcs[ia].name] {
			return nil, nil, nil, nil, false
		}
	}
	// Shared mutable package-level variable referenced by both closures -> fail closed.
	for v := range base.pkgVars {
		if reachA[v] && reachB[v] {
			return nil, nil, nil, nil, false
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
	return keysA, keysB, bareA, bareB, true
}
