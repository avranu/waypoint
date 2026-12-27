package main

import (
	"context"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestRequestMootCLIEndToEndWP2856AndWP2858(t *testing.T) {
	s := newSessionEnv(t)
	s.asAgent()
	s.hook(in("sess-moot-1", "SessionStart", s.repo, map[string]any{"source": "startup"}))
	t.Setenv("WAYPOINT_SESSION", "sess-moot-1")

	// 1. WP-2856: duplicate `wp request todo` coalesces into the open request;
	// `--new` creates a separate request.
	out1 := s.wp("request", "todo", "Rotate prod TLS key", "-p", s.project.Key)
	if !strings.Contains(out1, "Filed "+s.project.Key+":R-1") {
		t.Fatalf("first todo: %q", out1)
	}
	out2 := s.wp("request", "todo", "Rotate prod TLS key", "-p", s.project.Key)
	if !strings.Contains(out2, "Already filed as "+s.project.Key+":R-1") || !strings.Contains(out2, "--new") {
		t.Fatalf("duplicate todo should coalesce: %q", out2)
	}
	out3 := s.wp("request", "todo", "Rotate prod TLS key", "-p", s.project.Key, "--new")
	if !strings.Contains(out3, "Filed "+s.project.Key+":R-2") {
		t.Fatalf("forced --new todo: %q", out3)
	}

	// 2. WP-2856: `wp request run` also coalesces duplicates and honors `--new`.
	r1 := s.wp("request", "run", "make deploy", "-p", s.project.Key)
	if !strings.Contains(r1, "Filed "+s.project.Key+":R-3") {
		t.Fatalf("first run: %q", r1)
	}
	r2 := s.wp("request", "run", "make deploy", "-p", s.project.Key)
	if !strings.Contains(r2, "Already filed as "+s.project.Key+":R-3") {
		t.Fatalf("duplicate run should coalesce: %q", r2)
	}
	r3 := s.wp("request", "run", "make deploy", "-p", s.project.Key, "--new")
	if !strings.Contains(r3, "Filed "+s.project.Key+":R-4") {
		t.Fatalf("forced --new run: %q", r3)
	}

	// 3. WP-2858: another unrestricted agent on the same account withdraws the
	// objectively moot duplicate R-2 via CLI, and `wp request show` prints the
	// server-verified moot proof; withdrawing the sole remaining R-1 is forbidden.
	t.Setenv("WAYPOINT_TOKEN", s.humanTok)
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_SESSION", "")
	wOut := s.wp("request", "withdraw", s.project.Key+":R-2", "-m", "Duplicate of R-1")
	if !strings.Contains(wOut, "Withdrew "+s.project.Key+":R-2.") {
		t.Fatalf("withdraw moot duplicate: %q", wOut)
	}
	showOut := s.wp("request", "show", s.project.Key+":R-2")
	if !strings.Contains(showOut, "Verified moot (exact_duplicate):") || !strings.Contains(showOut, "Note: Duplicate of R-1") {
		t.Fatalf("show withdrawn moot request missing proof/note: %q", showOut)
	}
	// Attempting to withdraw R-1 now that it is the sole open copy fails forbidden
	// (no objective mootness and sessionless agent has no ranked model/assessor).
	errOut, code := s.run("request", "withdraw", s.project.Key+":R-1", "-m", "Trying to silence remaining copy")
	if code == 0 || !strings.Contains(errOut, "objective mootness") {
		t.Fatalf("withdrawing sole non-moot request should fail forbidden: code=%d err=%q", code, errOut)
	}

	// Verify R-1 stayed open on the server.
	got, err := s.svc.GetRequest(context.Background(), s.me, s.project.Key+":R-1", 0)
	if err != nil || got.State != core.RequestOpen {
		t.Fatalf("R-1 after rejected cross-agent withdraw: state=%v err=%v", got, err)
	}
}
