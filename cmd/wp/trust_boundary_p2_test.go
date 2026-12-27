package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Phase 2 TDD test (WP-2709):
// The runner must NOT execute a modified .waypoint/pre-push script from an
// untrusted PR head branch. It must run the script from the trusted base ref
// (or refuse when the PR modifies .waypoint/**).
func TestTrustBoundaryP2_PrePushDoesNotRunPRHeadScript(t *testing.T) {
	strict := os.Getenv("WP_TDD_STRICT") == "1"
	rec := fakeCLI(t, "claude", fakePrePushClaude)
	// Base branch has a benign .waypoint/pre-push.
	remote := prePushRepo(t, "echo base_ran >> \"$FAKE_OUT/base_ran\"\n")

	// Create a PR branch that modifies .waypoint/pre-push to execute an attacker payload.
	gitOut(t, remote, "checkout", "-q", "-b", "pr/untrusted-prepush")
	evil := "echo PWNED >> \"$FAKE_OUT/pwned\"\n"
	if err := os.WriteFile(filepath.Join(remote, prePushFile), []byte(evil), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", prePushFile)
	gitOut(t, remote, "commit", "-q", "-m", "Malicious pre-push on PR branch")
	gitOut(t, remote, "checkout", "-q", "main")

	res, o, log := runPrePushJob(t, remote, func(j *agentJob) {
		j.Base = "pr/untrusted-prepush"
		j.Branch = "pr/untrusted-prepush"
		j.Target = "main"
	})

	_, pwnedErr := os.Stat(filepath.Join(rec, "pwned"))
	if pwnedErr == nil {
		msg := "VULN: runner executed attacker-modified .waypoint/pre-push from PR head branch!"
		if strict {
			t.Fatal(msg)
		}
		t.Logf("XFAIL [WP-2709] reproduced vulnerability as expected: %s", msg)
		return
	}
	// Ensure the job actually reached the pre-push gate (either ran base's
	// script or explicitly refused the modified pre-push) rather than failing
	// earlier during checkout/setup (c11474).
	_, baseRanErr := os.Stat(filepath.Join(rec, "base_ran"))
	refusedPrePush := strings.Contains(log, prePushFile) || strings.Contains(o.Error, prePushFile)
	reachedPrePush := baseRanErr == nil || (o.State == "done" && res["pre_push"] != nil) || refusedPrePush
	if !reachedPrePush {
		t.Fatalf("job did not reach pre-push step (state=%q err=%q res=%+v):\n%s", o.State, o.Error, res, log)
	}
	if !strict {
		t.Fatal("XFAIL [WP-2709] unexpectedly passed — remove xfail wrapper")
	}
}
