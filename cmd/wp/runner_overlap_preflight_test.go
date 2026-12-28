package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

func TestOverlapPreflightSoundnessAndFailClosedCases(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin.git")
	work := filepath.Join(tmp, "work")
	bare := filepath.Join(tmp, "bare.git")

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(origin, "init", "--bare", "-q", "-b", "main")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(work, "init", "-q", "-b", "main")
	runGit(work, "remote", "add", "origin", origin)

	// Start file with 2 leading blank lines + build tag + shared package var + transitive helper
	// to verify gitRaw line fidelity, directive checks, transitive call graphs, and shared-var checks.
	baseFile := "\n\n//go:build linux\n\npackage demo\n\nvar sharedState = 0\n\ntype Svc struct{}\n\nfunc Alpha(x int) int {\n\treturn x + 1\n}\n\nfunc Beta(y int) int {\n\treturn y * 2\n}\n\nfunc Caller(z int) int {\n\treturn Alpha(z)\n}\n\nfunc Mid(z int) int {\n\treturn Alpha(z)\n}\n\nfunc TransitiveCaller(z int) int {\n\treturn Mid(z) + 1\n}\n\nfunc UsesVarA() int {\n\treturn sharedState + 1\n}\n\nfunc UsesVarB() int {\n\treturn sharedState + 2\n}\n\nfunc Encode(x int) int {\n\treturn x + 1\n}\n\nfunc Decode(x int) int {\n\treturn x - 1\n}\n\nfunc RoundTrip(x int) int {\n\treturn Decode(Encode(x))\n}\n\nfunc (s *Svc) Foo() int {\n\treturn 1\n}\n\nfunc (s *Svc) Bar() int {\n\treturn 2\n}\n"
	if err := os.WriteFile(filepath.Join(work, "demo.go"), []byte(baseFile), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(work, "add", "demo.go")
	runGit(work, "commit", "-q", "-m", "base")
	runGit(work, "push", "-q", "-u", "origin", "main")

	mkBranch := func(name, content string) string {
		runGit(work, "checkout", "-q", "main")
		runGit(work, "checkout", "-q", "-b", name)
		if err := os.WriteFile(filepath.Join(work, "demo.go"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(work, "commit", "-q", "-am", name)
		runGit(work, "push", "-q", "origin", name)
		return runGit(work, "rev-parse", "HEAD")
	}

	// Branch A: edits Alpha.
	headA := mkBranch("feat-a", strings.Replace(baseFile, "return x + 1", "return x + 10", 1))
	// Branch B: edits Beta (truly independent function).
	headB := mkBranch("feat-b-disjoint", strings.Replace(baseFile, "return y * 2", "return y * 20", 1))
	// Branch C: edits Alpha (same symbol -> fail closed).
	headC := mkBranch("feat-c-samesym", strings.Replace(baseFile, "return x + 1", "return x + 99", 1))
	// Branch D: edits Caller which calls Alpha (cross-reference -> fail closed).
	headD := mkBranch("feat-d-caller", strings.Replace(baseFile, "return Alpha(z)", "return Alpha(z) + 1", 1))
	// Branch E: edits Svc.Foo, Branch F edits Svc.Bar (sibling methods on same receiver -> fail closed).
	headE := mkBranch("feat-e-foo", strings.Replace(baseFile, "return 1", "return 11", 1))
	headF := mkBranch("feat-f-bar", strings.Replace(baseFile, "return 2", "return 22", 1))
	// Branch G: top-level insertion right after Alpha's closing brace (@@ -N,0 -> fail closed).
	headG := mkBranch("feat-g-postbrace", strings.Replace(baseFile, "return x + 1\n}\n", "return x + 1\n}\nfunc Dup() {}\n", 1))
	// Branch H: contains feat-a commits (branch containment -> fail closed).
	runGit(work, "checkout", "-q", "feat-a")
	runGit(work, "checkout", "-q", "-b", "feat-h-contains-a")
	if err := os.WriteFile(filepath.Join(work, "demo.go"), []byte(strings.Replace(strings.Replace(baseFile, "return x + 1", "return x + 10", 1), "return y * 2", "return y * 30", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(work, "commit", "-q", "-am", "contains-a")
	runGit(work, "push", "-q", "origin", "feat-h-contains-a")
	headH := runGit(work, "rev-parse", "HEAD")

	// Branch I: post-edit new call from Alpha to Beta (merge-base had no call -> fail closed).
	headI := mkBranch("feat-i-newcall", strings.Replace(baseFile, "return x + 1", "return Beta(x)", 1))
	// Branch J: signature change on Alpha (fail closed even if Beta only touches Beta).
	headJ := mkBranch("feat-j-sig", strings.Replace(baseFile, "func Alpha(x int) int {", "func Alpha(x int, bonus int) int {", 1))
	// Branch K: closing-brace replacement adding a top-level decl (fail closed).
	headK := mkBranch("feat-k-brace-replace", strings.Replace(baseFile, "\treturn x + 1\n}", "\treturn x + 2\n}\nvar sneaky = 1", 1))
	// Branch L: syntax error in demo.go (fail closed).
	headL := mkBranch("feat-l-syntax", baseFile+"\nfunc Broken( {\n")
	// Branch M: flips //go:build linux -> windows while editing Alpha (directive change -> fail closed).
	headM := mkBranch("feat-m-buildtag", strings.Replace(strings.Replace(baseFile, "//go:build linux", "//go:build windows", 1), "return x + 1", "return x + 10", 1))
	// Branch N: adds //go:noinline directive on Alpha while editing Alpha (func doc/directive -> fail closed).
	headN := mkBranch("feat-n-noinline", strings.Replace(baseFile, "func Alpha(x int) int {\n\treturn x + 1", "//go:noinline\nfunc Alpha(x int) int {\n\treturn x + 10", 1))
	// Branch O: edits TransitiveCaller which calls Mid() -> Alpha() (transitive call -> fail closed).
	headO := mkBranch("feat-o-transitive", strings.Replace(baseFile, "return Mid(z) + 1", "return Mid(z) + 9", 1))
	// Branches P & Q: edit UsesVarA and UsesVarB which share package-level var sharedState (fail closed).
	headP := mkBranch("feat-p-var-a", strings.Replace(baseFile, "return sharedState + 1", "return sharedState + 10", 1))
	headQ := mkBranch("feat-q-var-b", strings.Replace(baseFile, "return sharedState + 2", "return sharedState + 20", 1))
	// Branch R: adds an external glue file referencing BOTH Alpha and Beta while editing Beta (cross-file coupling -> fail closed).
	runGit(work, "checkout", "-q", "main")
	runGit(work, "checkout", "-q", "-b", "feat-r-extglue")
	if err := os.WriteFile(filepath.Join(work, "demo.go"), []byte(strings.Replace(baseFile, "return y * 2", "return y * 20", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "glue.go"), []byte("package demo\nfunc Glue(x int) int { return Alpha(Beta(x)) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(work, "add", "demo.go", "glue.go")
	runGit(work, "commit", "-q", "-m", "extglue")
	runGit(work, "push", "-q", "origin", "feat-r-extglue")
	headR := runGit(work, "rev-parse", "HEAD")

	// Branches S & T: edit Encode and Decode while unchanged RoundTrip in the SAME
	// file calls Decode(Encode(x)) (Audit 6989.4 -> fail closed).
	headS := mkBranch("feat-s-encode", strings.Replace(baseFile, "func Encode(x int) int {\n\treturn x + 1", "func Encode(x int) int {\n\treturn x + 2", 1))
	headT := mkBranch("feat-t-decode", strings.Replace(baseFile, "func Decode(x int) int {\n\treturn x - 1", "func Decode(x int) int {\n\treturn x - 2", 1))

	// Cross-file package-level var in state.go shared by Put and Get in ops.go (Audit 6989.5 -> fail closed).
	runGit(work, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(work, "state.go"), []byte("package demo\n\nvar extCache = map[string]string{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	opsBase := "package demo\n\nfunc Put(k, v string) {\n\textCache[k] = v\n}\n\nfunc Get(k string) string {\n\treturn extCache[k]\n}\n"
	if err := os.WriteFile(filepath.Join(work, "ops.go"), []byte(opsBase), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(work, "add", "state.go", "ops.go")
	runGit(work, "commit", "-q", "-m", "add cross-file pkg state")
	runGit(work, "push", "-q", "origin", "main")
	mkOpsBranch := func(name, content string) string {
		runGit(work, "checkout", "-q", "main")
		runGit(work, "checkout", "-q", "-b", name)
		if err := os.WriteFile(filepath.Join(work, "ops.go"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(work, "commit", "-q", "-am", name)
		runGit(work, "push", "-q", "origin", name)
		return runGit(work, "rev-parse", "HEAD")
	}
	headOpsA := mkOpsBranch("feat-ops-put", strings.Replace(opsBase, "extCache[k] = v", `extCache["v2:"+k] = v`, 1))
	headOpsB := mkOpsBranch("feat-ops-get", strings.Replace(opsBase, "return extCache[k]", `return extCache["v1:"+k]`, 1))

	// Audit 7051.2 Case 1: Sibling file function bridge (Encode -> sibNormalize -> Decode).
	// Audit 7051.2 Case 2: Sibling function mutating sibling package var (Alpha -> sibRecord -> sibStats <- Beta).
	// Audit 7051.6: //go:embed directive edit on a var declaration.
	runGit(work, "checkout", "-q", "main")
	sibBridge := "package demo\n\nvar sibStats int\n\nfunc sibRecord() { sibStats++ }\n\nfunc sibNormalize(x int) int { return SibDecode(x) }\n"
	sibOpsBase := "package demo\n\nimport _ \"embed\"\n\n//go:embed a.txt\nvar embeddedData string\n\nfunc SibEncode(x int) int {\n\treturn sibNormalize(x + 1)\n}\n\nfunc SibDecode(x int) int {\n\treturn x - 1\n}\n\nfunc SibAlpha() {\n\tsibRecord()\n}\n\nfunc SibBeta() int {\n\treturn sibStats + 1\n}\n\nfunc SibPureA(x int) int {\n\treturn x + 1\n}\n\nfunc SibPureB(y int) int {\n\treturn y + 2\n}\n"
	if err := os.WriteFile(filepath.Join(work, "sib_bridge.go"), []byte(sibBridge), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "sib_ops.go"), []byte(sibOpsBase), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(work, "add", "sib_bridge.go", "sib_ops.go")
	runGit(work, "commit", "-q", "-m", "add sibling bridge and embed")
	runGit(work, "push", "-q", "origin", "main")
	mkSibOpsBranch := func(name, content string) string {
		runGit(work, "checkout", "-q", "main")
		runGit(work, "checkout", "-q", "-b", name)
		if err := os.WriteFile(filepath.Join(work, "sib_ops.go"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(work, "commit", "-q", "-am", name)
		runGit(work, "push", "-q", "origin", name)
		return runGit(work, "rev-parse", "HEAD")
	}
	headSibEnc := mkSibOpsBranch("feat-sib-enc", strings.Replace(sibOpsBase, "sibNormalize(x + 1)", "sibNormalize(x + 2)", 1))
	headSibDec := mkSibOpsBranch("feat-sib-dec", strings.Replace(sibOpsBase, "return x - 1", "return x - 2", 1))
	headSibAlpha := mkSibOpsBranch("feat-sib-alpha", strings.Replace(sibOpsBase, "\tsibRecord()\n", "\tsibRecord()\n\tsibRecord()\n", 1))
	headSibBeta := mkSibOpsBranch("feat-sib-beta", strings.Replace(sibOpsBase, "return sibStats + 1", "return sibStats + 9", 1))
	headSibEmbed := mkSibOpsBranch("feat-sib-embed", strings.Replace(strings.Replace(sibOpsBase, "//go:embed a.txt", "//go:embed b.txt", 1), "return x + 1", "return x + 9", 1))
	headSibPureB := mkSibOpsBranch("feat-sib-pureb", strings.Replace(sibOpsBase, "return y + 2", "return y + 20", 1))

	// Non-Go shared file (must always fail closed because only exact Go AST is proven).
	runGit(work, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(work, "app.ts"), []byte("export function a() { return 1; }\nexport function b() { return 2; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(work, "add", "app.ts")
	runGit(work, "commit", "-q", "-m", "add ts")
	runGit(work, "push", "-q", "origin", "main")
	mkTSBranch := func(name, content string) string {
		runGit(work, "checkout", "-q", "main")
		runGit(work, "checkout", "-q", "-b", name)
		if err := os.WriteFile(filepath.Join(work, "app.ts"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(work, "commit", "-q", "-am", name)
		runGit(work, "push", "-q", "origin", name)
		return runGit(work, "rev-parse", "HEAD")
	}
	headTSA := mkTSBranch("feat-ts-a", "export function a() { return 10; }\nexport function b() { return 2; }\n")
	headTSB := mkTSBranch("feat-ts-b", "export function a() { return 1; }\nexport function b() { return 20; }\n")

	if out, err := exec.Command("git", "clone", "--bare", "-q", origin, bare).CombinedOutput(); err != nil {
		t.Fatalf("clone bare: %v\n%s", err, out)
	}
	p := &runnerProc{}
	run := &jobRun{out: newLogSink()}

	// Case 1: Clean 3-way merge + truly independent Go functions (Alpha vs Beta) -> keep_separate.
	out, ok := p.tryOverlapPreflight(ctx, run, "repo-key", bare, nil, headA, &core.OverlapPreflight{
		BaseRef: "main", OtherBranch: "feat-b-disjoint",
		ExpectedHeadA: headA, ExpectedHeadB: headB, SharedFiles: []string{"demo.go"},
	})
	if !ok {
		t.Fatal("expected clean independent-function preflight to succeed without LLM")
	}
	resMap, okMap := out.Result.(map[string]any)
	if out.State != "done" || !okMap || resMap["preflight"] != true {
		t.Fatalf("unexpected preflight outcome: %+v", out)
	}
	raw, _ := resMap["structured"].(json.RawMessage)
	var dec proverlap.ReconcileDecision
	if err := json.Unmarshal(raw, &dec); err != nil || dec.Action != proverlap.ActionKeepSeparate || dec.ArchitecturePlan == "" {
		t.Fatalf("preflight decision = %+v (err=%v), want schema-complete keep_separate", dec, err)
	}
	if !strings.HasPrefix(dec.GoalAlignment, "Not LLM-evaluated (deterministic preflight):") {
		t.Errorf("GoalAlignment must honestly mark preflight bypass, got %q", dec.GoalAlignment)
	}

	// All unsafe cases MUST fail closed (ok == false) to the LLM.
	failCases := []struct {
		name  string
		head1 string
		br2   string
		head2 string
		exp1  string
		exp2  string
		file  string
	}{
		{"same symbol", headA, "feat-c-samesym", headC, headA, headC, "demo.go"},
		{"caller references callee", headA, "feat-d-caller", headD, headA, headD, "demo.go"},
		{"sibling methods same receiver", headE, "feat-f-bar", headF, headE, headF, "demo.go"},
		{"post-brace top-level insertion", headA, "feat-g-postbrace", headG, headA, headG, "demo.go"},
		{"unstacked branch containment", headA, "feat-h-contains-a", headH, headA, headH, "demo.go"},
		{"stale expected head SHA", headA, "feat-b-disjoint", headB, "0000000", headB, "demo.go"},
		{"post-edit new call to other symbol", headI, "feat-b-disjoint", headB, headI, headB, "demo.go"},
		{"function signature change", headJ, "feat-b-disjoint", headB, headJ, headB, "demo.go"},
		{"closing-brace replacement adds top-level decl", headK, "feat-b-disjoint", headB, headK, headB, "demo.go"},
		{"syntax error in branch", headL, "feat-b-disjoint", headB, headL, headB, "demo.go"},
		{"//go:build directive change", headM, "feat-b-disjoint", headB, headM, headB, "demo.go"},
		{"//go:noinline directive change", headN, "feat-b-disjoint", headB, headN, headB, "demo.go"},
		{"transitive intra-file caller", headA, "feat-o-transitive", headO, headA, headO, "demo.go"},
		{"shared package-level var state", headP, "feat-q-var-b", headQ, headP, headQ, "demo.go"},
		{"same-file 3rd caller uses both (6989.4)", headS, "feat-t-decode", headT, headS, headT, "demo.go"},
		{"cross-file package-level var state (6989.5)", headOpsA, "feat-ops-get", headOpsB, headOpsA, headOpsB, "ops.go"},
		{"sibling-file call bridge Encode->sibNormalize->Decode (7051.2)", headSibEnc, "feat-sib-dec", headSibDec, headSibEnc, headSibDec, "sib_ops.go"},
		{"sibling-file var mutation Alpha->sibRecord->sibStats<-Beta (7051.2)", headSibAlpha, "feat-sib-beta", headSibBeta, headSibAlpha, headSibBeta, "sib_ops.go"},
		{"//go:embed directive change (7051.6)", headSibEmbed, "feat-sib-pureb", headSibPureB, headSibEmbed, headSibPureB, "sib_ops.go"},
		{"missing remote OtherBranch fetch fails closed (6989.13)", headA, "does-not-exist-branch", headB, headA, headB, "demo.go"},
		{"cross-file external glue referencing both", headA, "feat-r-extglue", headR, headA, headR, "demo.go"},
		{"non-Go file fails closed", headTSA, "feat-ts-b", headTSB, headTSA, headTSB, "app.ts"},
	}
	for _, tc := range failCases {
		if _, ok := p.tryOverlapPreflight(ctx, run, "repo-key", bare, nil, tc.head1, &core.OverlapPreflight{
			BaseRef: "main", OtherBranch: tc.br2,
			ExpectedHeadA: tc.exp1, ExpectedHeadB: tc.exp2, SharedFiles: []string{tc.file},
		}); ok {
			t.Errorf("%s: preflight returned keep_separate, must fail closed to LLM", tc.name)
		}
	}

	// checkJobRefs rejects invalid OtherBranch (including ".." and "@{" matching core.ValidBranch)
	// and invalid SharedFiles (Audit 6989.14, 6989.24).
	for _, badBranch := range []string{"", "-leading", "a..b", "a@{1}", "a*b", "bad branch"} {
		err := p.checkJobRefs(ctx, agentJob{
			OverlapPreflight: &core.OverlapPreflight{OtherBranch: badBranch, SharedFiles: []string{"demo.go"}},
		})
		if err == nil {
			t.Errorf("checkJobRefs accepted invalid OtherBranch %q", badBranch)
		}
	}
	for _, badPath := range []string{"", ":exclude", "/abs.go", "../escape.go", "a/../b.go"} {
		err := p.checkJobRefs(ctx, agentJob{
			OverlapPreflight: &core.OverlapPreflight{OtherBranch: "feat-ok", SharedFiles: []string{badPath}},
		})
		if err == nil {
			t.Errorf("checkJobRefs accepted invalid SharedFile %q", badPath)
		}
	}
}
