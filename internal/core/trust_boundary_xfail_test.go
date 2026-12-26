package core

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

type vulnFailMarker struct {
	msg string
}

// vulnAssert is passed to xfailVuln callbacks to record security assertion
// failures distinctly from test-setup errors (which still call t.Fatal/t.Error
// directly and fail loudly).
type vulnAssert struct {
	t      *testing.T
	strict bool
	failed []string
}

func (v *vulnAssert) Assert(cond bool, format string, args ...any) {
	v.t.Helper()
	if cond {
		return
	}
	v.Fail(format, args...)
}

func (v *vulnAssert) Fail(format string, args ...any) {
	v.t.Helper()
	msg := fmt.Sprintf(format, args...)
	if !strings.HasPrefix(msg, "VULN:") {
		msg = "VULN: " + msg
	}
	if v.strict {
		v.t.Errorf("%s", msg)
		return
	}
	v.failed = append(v.failed, msg)
}

func (v *vulnAssert) FailNow(format string, args ...any) {
	v.t.Helper()
	msg := fmt.Sprintf(format, args...)
	if !strings.HasPrefix(msg, "VULN:") {
		msg = "VULN: " + msg
	}
	if v.strict {
		v.t.Fatalf("%s", msg)
	}
	panic(vulnFailMarker{msg: msg})
}

// xfailVuln runs fn as a TDD expected-failure test for a documented WP-2702
// vulnerability:
//   - With WP_TDD_STRICT=1, any vulnerability assertion fails the test RED.
//   - Otherwise, fn executes completely and MUST trigger at least one "VULN:"
//     assertion (proving the bug genuinely reproduces right now). If it passes
//     unexpectedly, xfailVuln fails loudly so the implementing phase removes
//     this wrapper.
//   - Non-vulnerability setup errors calling t.Fatal still fail loudly.
func xfailVuln(t *testing.T, taskKey string, fn func(v *vulnAssert)) {
	t.Helper()
	strict := os.Getenv("WP_TDD_STRICT") == "1"
	v := &vulnAssert{t: t, strict: strict}
	func() {
		defer func() {
			if r := recover(); r != nil {
				if m, ok := r.(vulnFailMarker); ok {
					v.failed = append(v.failed, m.msg)
					return
				}
				panic(r)
			}
		}()
		fn(v)
	}()
	if strict {
		return
	}
	if len(v.failed) == 0 {
		t.Fatalf("XFAIL [%s] unexpectedly passed — vulnerability appears fixed; remove xfailVuln wrapper", taskKey)
	}
	t.Logf("XFAIL [%s] reproduced vulnerability as expected: %s", taskKey, strings.Join(v.failed, " | "))
}
