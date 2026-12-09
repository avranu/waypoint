package core

import "testing"

func TestHeldAllowNeedsVerifiedClaims(t *testing.T) {
	v := heldAnswer{Decision: heldAllow, InScope: true}.settle("m")
	if v.decision == heldAllow {
		t.Fatalf("allowed without verified claims: %+v", v)
	}
	if v := (heldAnswer{Decision: heldAllow, InScope: true, ClaimsVerified: true}).settle("m"); v.decision != heldAllow {
		t.Fatalf("%+v", v)
	}
}

func TestHeldRiskyAdditions(t *testing.T) {
	if heldRiskyAdditions("+  continue-on-error: true\n") == "" || heldRiskyAdditions("+x: ${{ secrets.A }}\n") == "" || heldRiskyAdditions("+curl http://x\n") == "" {
		t.Fatal("risky addition missed")
	}
	if heldRiskyAdditions("-continue-on-error: true\n+run: make\n") != "" {
		t.Fatal("false positive")
	}
}
