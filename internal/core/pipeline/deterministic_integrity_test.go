package pipeline

import (
	"fmt"
	"strings"
	"testing"
)

// hygDiff builds a one-file, one-hunk unified diff from lines that each start
// with "+", "-" or " ", with a header whose counts match them.
func hygDiff(file string, lines ...string) string {
	var del, add int
	for _, l := range lines {
		switch l[0] {
		case '-':
			del++
		case '+':
			add++
		}
	}
	ctx := len(lines) - del - add
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,%d +1,%d @@\n", file, file, file, file, del+ctx, add+ctx)
	b.WriteString(strings.Join(lines, "\n"))
	b.WriteString("\n")
	return b.String()
}

func hygRules(diff string) []string {
	var rules []string
	for _, f := range ScanDiffHygiene(diff) {
		rules = append(rules, f.Rule)
	}
	return rules
}

func TestHygieneIntegrityRules(t *testing.T) {
	for _, c := range []struct {
		name string
		file string
		body []string
		want []string // rules, in order; nil = clean
	}{
		// focused_test
		{"it.only ts", "web/src/a.test.ts", []string{"+  it.only('works', () => {})"}, []string{"focused_test"}},
		{"test.only tsx", "web/src/a.test.tsx", []string{"+test.only(\"x\", async () => {})"}, []string{"focused_test"}},
		{"describe.only", "web/src/a.spec.ts", []string{"+describe.only('suite', () => {"}, []string{"focused_test"}},
		{"it.only.each", "web/src/a.test.ts", []string{"+  it.only.each([1, 2])('case %d', (n) => {})"}, []string{"focused_test"}},
		{"describe.only.each", "web/src/a.test.ts", []string{"+  describe.only.each(['a'])('suite %s', (s) => {"}, []string{"focused_test"}},
		{"test.only.each", "web/src/a.test.ts", []string{"+  test.only.each([[1]])('row %d', (n) => {})"}, []string{"focused_test"}},
		{"it.only.each template", "web/src/a.test.ts", []string{"+  it.only.each`a | b`('table', () => {})"}, []string{"focused_test"}},
		{"it.concurrent.only", "web/src/a.test.ts", []string{"+  it.concurrent.only('fast', async () => {})"}, []string{"focused_test"}},
		{"js private field with it.only", "web/src/a.test.ts", []string{"+  #run = it.only('works', () => {})"}, []string{"focused_test"}},
		{"fit", "web/src/a.test.js", []string{"+fit('x', () => {})"}, []string{"focused_test"}},
		{"fit.each", "web/src/a.test.ts", []string{"+fit.each([1])('x %d', () => {})"}, []string{"focused_test"}},
		{"fdescribe.each", "web/src/a.test.ts", []string{"+fdescribe.each([1])('x %d', () => {})"}, []string{"focused_test"}},
		{"it.only.failing", "web/src/a.test.ts", []string{"+it.only.failing('x', () => {})"}, []string{"focused_test"}},
		{"fdescribe", "web/src/a.test.js", []string{"+fdescribe('x', () => {"}, []string{"focused_test"}},
		{"pytest only", "tests/test_a.py", []string{"+@pytest.mark.only", "+def test_a():", "+    pass"}, []string{"focused_test"}},
		{"only in comment", "web/src/a.test.ts", []string{"+// it.only('x') was here"}, nil},
		{"only in string", "web/src/a.test.ts", []string{"+  const msg = \"never commit it.only( \";"}, nil},
		{"fit right after quote", "web/src/a.test.ts", []string{"+  const msg = \"fit('x')\";"}, nil},
		{"fdescribe right after single quote", "web/src/a.test.ts", []string{"+  const msg = 'fdescribe(\"x\")';"}, nil},
		{"fit in backtick string", "web/src/a.test.ts", []string{"+  const msg = `fit('x')`;"}, nil},
		{"only in trailing js comment", "web/src/a.test.ts", []string{"+  const x = 1; // it.only('x')"}, nil},
		{"fit in trailing js comment after url", "web/src/a.test.ts", []string{"+  const url = \"https://example.com\"; // fit('x')"}, nil},
		{"pytest only in trailing py comment", "tests/test_a.py", []string{"+x = 1  # @pytest.mark.only"}, nil},
		{"pytest only in py string", "tests/test_a.py", []string{"+msg = \"@pytest.mark.only\""}, nil},
		{"js function fit decl", "web/src/a.test.ts", []string{"+function fit(a: number, b: number) {"}, nil},
		{"js async function fit decl", "web/src/a.test.ts", []string{"+export async function fit(x: number) {"}, nil},
		{"js async fit method", "web/src/a.test.ts", []string{"+  async fit(data: number[]) {"}, nil},
		{"js class method fit", "web/src/a.test.ts", []string{"+  fit(data: number[]) {"}, nil},
		{"ts typed method fit", "web/src/a.test.ts", []string{"+  fit(data: number[]): void {"}, nil},
		{"js static method fit", "web/src/a.test.ts", []string{"+  static fit(data: number[]) {"}, nil},
		{"string then real it.only", "web/src/a.test.ts", []string{"+  const label = \"fit(\"; it.only('real', () => {})"}, []string{"focused_test"}},
		{"real fit with trailing comment", "web/src/a.test.ts", []string{"+  fit('works', () => {}) // temp"}, []string{"focused_test"}},
		{"real pytest only with trailing comment", "tests/test_a.py", []string{"+@pytest.mark.only  # temp"}, []string{"focused_test"}},
		{"model.fit method", "tests/model.test.ts", []string{"+  model.fit(data)"}, nil},
		{"func fit go", "internal/x_test.go", []string{"+func fit(x int) int { return x }"}, nil},
		{"only in non-test file", "web/src/a.ts", []string{"+it.only('x', () => {})"}, nil},
		{"existing skip untouched", "web/src/a.test.ts", []string{"+it.skip('x', () => {})"}, []string{"skipped_test"}},

		// commented_out_assertion
		{"go commented t.Fatal", "internal/x_test.go", []string{"-\tt.Fatalf(\"bad %v\", err)", "+\t// t.Fatalf(\"bad %v\", err)"}, []string{"commented_out_assertion"}},
		{"go commented t.Fail", "internal/x_test.go", []string{"-\tt.Fail()", "+\t// t.Fail()"}, []string{"commented_out_assertion"}},
		{"go commented t.FailNow", "internal/x_test.go", []string{"-\tt.FailNow()", "+\t// t.FailNow()"}, []string{"commented_out_assertion"}},
		{"py commented assertEqual", "tests/test_a.py", []string{"-        self.assertEqual(a, b)", "+        # self.assertEqual(a, b)"}, []string{"commented_out_assertion"}},
		{"py commented assertRaises", "tests/test_a.py", []string{"-        self.assertRaises(ValueError, fn)", "+        # self.assertRaises(ValueError, fn)"}, []string{"commented_out_assertion"}},
		{"js commented expect", "web/src/a.test.ts", []string{"-  expect(x).toBe(1)", "+  // expect(x).toBe(1)"}, []string{"commented_out_assertion"}},
		{"py commented assert", "tests/test_a.py", []string{"-    assert x == 1", "+    # assert x == 1"}, []string{"commented_out_assertion"}},
		{"go commented require", "internal/x_test.go", []string{"-\trequire.NoError(t, err)", "+\t// require.NoError(t, err)"}, []string{"commented_out_assertion"}},
		{"editing existing commented assertion", "internal/x_test.go", []string{"-\t// t.Fatalf(\"a\")", "+\t// t.Fatalf(\"b\")"}, nil},
		{"deleting existing commented assertion", "internal/x_test.go", []string{"-\t// t.Fatalf(\"a\")"}, nil},
		{"deleted assertion not fooled by prose comment mentioning assertion", "internal/x_test.go", []string{"-\tt.Fatalf(\"bad %v\", err)", "+\t// removed t.Fatalf(\"bad\") because flaky"}, []string{"deleted_assertion"}},
		{"deleted assertion not fooled by trailing comment assertion", "internal/x_test.go", []string{"-\tt.Fatalf(\"a\")", "+\tx := 1 // t.Fatalf(\"a\")"}, []string{"deleted_assertion"}},
		{"comment without removal", "internal/x_test.go", []string{"+\t// t.Fatalf(\"later\")"}, nil},
		{"prose comment after removal", "tests/test_a.py", []string{"-    assert x == 1", "+    # assert that the value is checked elsewhere"}, nil},
		{"paren prose after removal go", "internal/x_test.go", []string{"-\tt.Fatalf(\"bad %v\", err)", "+\t// assert the connection is closed (best effort)"}, []string{"deleted_assertion"}},
		{"paren prose after removal py", "tests/test_a.py", []string{"-    assert x == 1", "+    # assert that foo(bar) is checked elsewhere"}, nil},
		{"paren prose after removal ts", "web/src/a.test.ts", []string{"-  expect(x).toBe(1)", "+  // assert that foo(bar) is checked elsewhere"}, []string{"deleted_assertion"}},
		{"hash comment in go is not a comment", "internal/x_test.go", []string{"-\tt.Fatalf(\"a\")", "+\t# t.Fatalf(\"a\")"}, nil},
		{"slash comment in py is not a comment", "tests/test_a.py", []string{"-    self.assertEqual(a, b)", "+    // self.assertEqual(a, b)"}, []string{"deleted_assertion"}},
		{"py plain assert comment cannot mask deleted assertEqual", "tests/test_a.py", []string{"-    self.assertEqual(a, b)", "-    assert x == 1", "+    # assert x == 1"}, []string{"commented_out_assertion", "deleted_assertion"}},
		{"prose expect with space after removal", "web/src/a.test.ts", []string{"-  expect(x).toBe(1)", "+  // expect (the server) to return 200"}, []string{"deleted_assertion"}},
		{"1 commented assertion cannot mask 3 other deleted assertions", "internal/x_test.go", []string{
			"-\tt.Fatalf(\"a\")",
			"-\tt.Fatalf(\"b\")",
			"-\tt.Fatalf(\"c\")",
			"-\tt.Fatalf(\"d\")",
			"+\t// t.Fatalf(\"a\")",
		}, []string{"commented_out_assertion", "deleted_assertion"}},
		{"removal plus non-assert comment", "internal/x_test.go", []string{"-\tt.Fatal(\"x\")", "+\t// now covered by the table"}, []string{"deleted_assertion"}},
		{"commented assertion in non-test", "internal/x.go", []string{"-\tassert.Equal(t, 1, 1)", "+\t// assert.Equal(t, 1, 1)"}, nil},

		// silent_error_swallow
		{"py bare except pass one line", "app/a.py", []string{"+    except: pass"}, []string{"silent_error_swallow"}},
		{"py except Exception pass next line", "app/a.py", []string{"+    except Exception as e:", "+        pass"}, []string{"silent_error_swallow"}},
		{"py except ellipsis", "app/a.py", []string{"+    except:", "+        ..."}, []string{"silent_error_swallow"}},
		{"py except with comment", "app/a.py", []string{"+    except Exception:  # best effort cleanup", "+        pass"}, nil},
		{"py pass with comment", "app/a.py", []string{"+    except Exception:", "+        pass  # intentional"}, nil},
		{"py comment line between", "app/a.py", []string{"+    except Exception:", "+        # intentional", "+        pass"}, nil},
		{"py except logs", "app/a.py", []string{"+    except Exception:", "+        log.exception('x')"}, nil},
		{"py specific except pass", "app/a.py", []string{"+    except ImportError:", "+        pass"}, nil},
		{"py in test file", "tests/test_a.py", []string{"+    except Exception:", "+        pass"}, nil},
		{"go empty err one line", "internal/x.go", []string{"+\tif err != nil {}"}, []string{"silent_error_swallow"}},
		{"go empty err init", "internal/x.go", []string{"+\tif err := f(); err != nil { }"}, []string{"silent_error_swallow"}},
		{"go empty err two lines", "internal/x.go", []string{"+\tif err != nil {", "+\t}"}, []string{"silent_error_swallow"}},
		{"go err with comment inside", "internal/x.go", []string{"+\tif err != nil {", "+\t\t// best effort", "+\t}"}, nil},
		{"go err returns", "internal/x.go", []string{"+\tif err != nil {", "+\t\treturn err", "+\t}"}, nil},
		{"go err else", "internal/x.go", []string{"+\tif err != nil {", "+\t} else {", "+\t\tuse()", "+\t}"}, nil},
		{"go err in test file", "internal/x_test.go", []string{"+\tif err != nil {}"}, nil},
		{"ts empty catch", "web/src/a.ts", []string{"+  try { x() } catch {}"}, nil},
		{"ts empty catch two lines", "web/src/a.tsx", []string{"+  } catch (e) {", "+  }"}, nil},
		{"ts catch block", "web/src/a.ts", []string{"+  catch {}"}, nil},

		// stubs (Python raise NotImplementedError is idiomatic for ABCs and not flagged)
		{"raise NotImplementedError allowed", "app/a.py", []string{"+    raise NotImplementedError"}, nil},
		{"raise NotImplementedError msg allowed", "app/a.py", []string{"+    raise NotImplementedError(\"later\")"}, nil},
		{"raise NotImplementedError in py string", "app/a.py", []string{"+    msg = \"raise NotImplementedError\""}, nil},
		{"raise NotImplementedError in py trailing comment", "app/a.py", []string{"+    x = 1  # raise NotImplementedError"}, nil},
		{"raise NotImplementedError ignored in go", "internal/x.go", []string{"+\tmsg := \"raise NotImplementedError\""}, nil},
		{"raise NotImplementedError ignored in ts", "web/src/a.ts", []string{"+const msg = 'raise NotImplementedError';"}, nil},
		{"rust todo", "src/lib.rs", []string{"+    todo!()"}, []string{"stub"}},
		{"rust attr with todo on same line", "src/lib.rs", []string{"+#[inline] fn f() { todo!() }"}, []string{"stub"}},
		{"rust todo after lifetime", "src/lib.rs", []string{"+fn foo<'a>(x: &'a str) { todo!() }"}, []string{"stub"}},
		{"rust unimplemented", "src/lib.rs", []string{"+    unimplemented!(\"x\")"}, []string{"stub"}},
		{"rust todo in string", "src/lib.rs", []string{"+    let s = \"todo!()\";"}, nil},
		{"rust unimplemented in string", "src/lib.rs", []string{"+    let s = \"unimplemented!()\";"}, nil},
		{"rust unimplemented in trailing comment", "src/lib.rs", []string{"+    let x = 1; // unimplemented!()"}, nil},
		{"rust todo in trailing comment", "src/lib.rs", []string{"+    let x = 1; // avoids todo!() (WP-1)"}, nil},
		{"rust todo ignored in go", "internal/x.go", []string{"+\tmsg := \"todo!() and unimplemented!()\""}, nil},
		{"rust todo ignored in ts", "web/src/a.ts", []string{"+const msg = 'todo!() and unimplemented!()';"}, nil},
		{"go panic stub still", "internal/x.go", []string{"+\tpanic(\"not implemented\")"}, []string{"stub"}},
		{"raise in test file", "tests/test_a.py", []string{"+    raise NotImplementedError"}, nil},
		{"raise in comment", "app/a.py", []string{"+    # raise NotImplementedError once subclassed"}, nil},

		// refactors and ordinary changes stay clean
		{"table-driven refactor", "internal/x_test.go", []string{
			"-func TestA(t *testing.T) {",
			"-\tif got := f(1); got != 2 {",
			"-\t\tt.Fatalf(\"f(1) = %d\", got)",
			"-\t}",
			"-}",
			"+func TestA(t *testing.T) {",
			"+\tfor _, c := range []struct{ in, want int }{{1, 2}, {2, 3}} {",
			"+\t\tif got := f(c.in); got != c.want {",
			"+\t\t\tt.Fatalf(\"f(%d) = %d\", c.in, got)",
			"+\t\t}",
			"+\t}",
			"+}",
		}, nil},
		{"jest refactor", "web/src/a.test.ts", []string{"-  expect(a).toBe(1)", "-  expect(b).toBe(2)", "+  expect([a, b]).toEqual([1, 2])"}, nil},
		{"normal go code", "internal/x.go", []string{"+\tif err != nil {", "+\t\treturn fmt.Errorf(\"x: %w\", err)", "+\t}"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := hygRules(hygDiff(c.file, c.body...))
			if strings.Join(got, ",") != strings.Join(c.want, ",") {
				t.Fatalf("rules = %v, want %v", got, c.want)
			}
		})
	}
}

func TestHygieneDeletedAssertionNotFooledByCommentedAssertionInOtherHunk(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/internal/x_test.go b/internal/x_test.go",
		"--- a/internal/x_test.go",
		"+++ b/internal/x_test.go",
		"@@ -10,1 +10,0 @@",
		"-\tt.Fatalf(\"gone\")",
		"@@ -50,0 +49,1 @@",
		"+\t// t.Fatalf(\"decoy\")",
		"",
	}, "\n")
	if got := hygRules(diff); strings.Join(got, ",") != "deleted_assertion" {
		t.Fatalf("rules = %v, want [deleted_assertion]", got)
	}
}

func TestHygieneIntegrityFindingPosition(t *testing.T) {
	d := hygDiff("app/a.py", " def f():", "+    try:", "+        g()", "+    except Exception:", "+        pass")
	fs := ScanDiffHygiene(d)
	if len(fs) != 1 {
		t.Fatalf("findings = %+v", fs)
	}
	if f := fs[0]; f.Rule != "silent_error_swallow" || f.Path != "app/a.py" || f.Line != 4 || f.Check != "diff_hygiene" {
		t.Errorf("finding = %+v, want silent_error_swallow at app/a.py:4", f)
	}
}

func TestIsCommentOnlyLanguageAware(t *testing.T) {
	cases := []struct {
		file string
		line string
		want bool
	}{
		{"internal/x.go", "\t// comment", true},
		{"internal/x.go", "\t/* block", true},
		{"internal/x.go", "\t*/", true},
		{"internal/x.go", "\t* docblock line", true},
		{"internal/x.go", "\t*", true},
		{"internal/x.go", "\t*p = x", false},
		{"internal/x.go", "\t*ptr", false},
		{"web/src/a.ts", "  #priv = 1;", false},
		{"src/lib.rs", "#[derive(Debug)]", false},
		{"app/a.py", "  # python comment", true},
		{"scripts/run.sh", "# shell comment", true},
		{"lib/a.rb", "# ruby comment", true},
		{"cfg.yaml", "# yaml comment", true},
		{"cfg.yml", "# yml comment", true},
		{"Cargo.toml", "# toml comment", true},
		{"script.pl", "# perl comment", true},
		{"analysis.R", "# r comment", true},
		{"Makefile", "# make comment", true},
		{"Dockerfile", "# docker comment", true},
	}
	for _, c := range cases {
		if got := isCommentOnly(c.file, c.line); got != c.want {
			t.Errorf("isCommentOnly(%q, %q) = %v, want %v", c.file, c.line, got, c.want)
		}
	}
}

func TestScanDiffHygieneRulesDoesNotStarveCap(t *testing.T) {
	lines := make([]string, 0, 62)
	for i := range 60 {
		lines = append(lines, fmt.Sprintf("+  // TO"+"DO fix item %d", i))
	}
	lines = append(lines, "+  it."+"only('still caught', () => {})")
	diff := hygDiff("web/src/a.test.ts", lines...)

	// Unfiltered scan fills the 50-finding cap with unlinked_todo and misses focused_test.
	if all := ScanDiffHygiene(diff); len(all) != maxHygieneFindings {
		t.Fatalf("unfiltered ScanDiffHygiene len = %d, want %d", len(all), maxHygieneFindings)
	}

	got := ScanDiffHygieneRules(diff, func(rule string) bool { return rule == "focused_test" })
	if len(got) != 1 || got[0].Rule != "focused_test" || got[0].Line != 61 {
		t.Fatalf("ScanDiffHygieneRules(focused_test) = %+v, want 1 focused_test at line 61", got)
	}
}
