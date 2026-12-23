package core

import (
	"strings"
	"testing"
)

// fix_ci on a pull request a rule reacts to works only on a member's (or a
// verified Waypoint-opened PR), from a branch of the repository itself (D14,
// WP-2706); a manual run is a person's choice.
func TestFixCIGate(t *testing.T) {
	ae := newAgentEnv(t)
	pr := ae.openPR5()
	if _, err := ae.s.SessionHook(ae.ctx, ae.admin, []HookEvent{{Event: "SessionStart", SessionID: "fixci-1", Machine: "m1", CLI: "claude"}}); err != nil {
		t.Fatal(err)
	}
	verifiedSess := ae.s.SessionForHeader(ae.ctx, ae.admin.User.ID, "fixci-1", "m1")
	if verifiedSess == 0 {
		t.Fatal("missing verified session")
	}
	gate := func(kind, author, headRepo, agent string, sessID int64) string {
		fp := testPR
		fp.Author, fp.HeadRepo = author, headRepo
		ae.fg.setPR(ae.f, "me/app", fp, sampleDiff)
		cp := *pr
		cp.Author = author
		cp.Agent = agent
		cp.sessionID = sessID
		c := &StepCtx{Ctx: ae.ctx, S: ae.s, Automation: &Automation{ProjectID: ae.p.ID}, Event: &Event{Kind: kind}}
		return c.fixCIGate(&cp)
	}
	for _, tc := range []struct {
		kind, author, head, agent string
		sessID                    int64
		why                       string
	}{
		{EvPRCI, "robin", "me/app", "", 0, ""},
		{EvPRCI, "mallory", "me/app", "", 0, "member"},
		{EvPRCI, "robin", "mallory/app", "", 0, "fork"},
		{EvPRCI, "bot", "me/app", "claude", 0, "member"},
		{EvPRCI, "bot", "me/app", "", verifiedSess, ""},
		{EvPRCI, "bot", "mallory/app", "claude", verifiedSess, "fork"},
		{"manual", "mallory", "mallory/app", "", 0, ""},
	} {
		got := gate(tc.kind, tc.author, tc.head, tc.agent, tc.sessID)
		if (tc.why == "") != (got == "") || !strings.Contains(got, tc.why) {
			t.Errorf("%+v: gate = %q", tc, got)
		}
	}
}
