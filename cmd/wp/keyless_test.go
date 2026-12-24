//go:build !windows

package main

import (
	"context"
	"strings"
	"testing"
)

// WP-242: wp next shows wp done without a KEY when that can only mean the
// task it hands out; wp done finds it from another directory of the session.
func TestNextShowsKeylessDoneForTheOnlyTask(t *testing.T) {
	s := newSessionEnv(t)
	s.asAgent()
	t.Setenv("WP_TASK", "")
	t.Setenv("WAYPOINT_SESSION", "sess-1")
	first, second, third := s.task("First"), s.task("Second"), s.task("Third")

	out := s.wp("next", first, "--no-brief")
	for _, want := range []string{"`wp ship -m", "--summary", "that reply ends your turn", "--check", "--shot", "`wp ask ", "`wp release -m"} {
		if !strings.Contains(out, want) {
			t.Errorf("one task missing %q:\n%s", want, out)
		}
	}
	if out = s.wp("next", first, "--no-brief"); !strings.Contains(out, "`wp ship -m") {
		t.Errorf("asked again, still the one:\n%s", out)
	}
	if out = s.wp("next", second, "--no-brief"); !strings.Contains(out, "wp ship "+second+" -m") {
		t.Errorf("second task:\n%s", out)
	}
	if out, code := s.run("done", "-m", "x"); code == 0 || !strings.Contains(out, second) || !strings.Contains(out, first) {
		t.Errorf("two held, no KEY: exit %d\n%s", code, out)
	}
	s.wp("done", first, "-m", "x")
	s.wp("done", "-m", "x")

	s.wp("next", third, "--no-brief")
	t.Chdir(t.TempDir())
	if out = s.wp("done", "-m", "finished"); !strings.Contains(out, third) {
		t.Errorf("done elsewhere in the session:\n%s", out)
	}
	fourth := s.task("Fourth")
	if out = s.wp("next", fourth, "-p", claimProject(fourth), "--no-brief"); !strings.Contains(out, "`wp ship -m") {
		t.Errorf("the only one left:\n%s", out)
	}
	fifth := s.task("Fifth")
	t.Chdir(s.repo)
	if out = s.wp("next", fifth, "--no-brief"); !strings.Contains(out, "wp ship "+fifth+" -m") {
		t.Errorf("one held in the worktree:\n%s", out)
	}
	if out, code := s.run("release", "-m", "x"); code == 0 || !strings.Contains(out, fourth) || !strings.Contains(out, fifth) {
		t.Errorf("one here, one in the worktree: exit %d\n%s", code, out)
	}
	s.asHuman()
	s.wp("edit", fourth, "--status", "Done")
	s.asAgent()
	if out = s.wp("done", "-m", "finished"); !strings.Contains(out, fifth) {
		t.Errorf("the other finished on the board:\n%s", out)
	}
	sixth, seventh := s.task("Sixth"), s.task("Seventh")
	s.wp("next", sixth, "--no-brief")
	s.asHuman()
	s.wp("edit", sixth, "--status", "Done")
	s.asAgent()
	if out = s.wp("next", seventh, "--no-brief"); !strings.Contains(out, "`wp ship -m") {
		t.Errorf("held one finished on the board:\n%s", out)
	}
	s.wp("done", "-m", "x")

	for _, k := range []string{first, second, third, fourth, fifth, sixth, seventh} {
		if d, err := s.svc.GetIssue(context.Background(), s.me, k); err != nil || !d.Closed() {
			t.Errorf("%s not done: %v", k, err)
		}
	}
}

// WP-770: autopilot's answer opens by saying so and ends with what to do; a
// session can decline what it was handed with the wp hold the answer names.
func TestAssignedNextOpensAndEndsTheAnswer(t *testing.T) {
	s := newSessionEnv(t)
	s.asAgent()
	t.Setenv("WP_TASK", "")
	t.Setenv("WAYPOINT_SESSION", "sess-1")
	key := s.task("First")

	out := strings.TrimSpace(s.wp("next", key, "--assigned", "--no-brief"))
	firstLine, _, _ := strings.Cut(out, "\n")
	if !strings.Contains(firstLine, key) || !strings.Contains(firstLine, "First") || !strings.Contains(strings.ToLower(firstLine), "autopilot") {
		t.Errorf("head line:\n%s", firstLine)
	}
	last := out[strings.LastIndex(out, "\n")+1:]
	if !strings.Contains(last, "wp ship") {
		t.Errorf("last line doesn't explain how to ship:\n%s", out)
	}
	if strings.Count(out, "wp ship") != 1 {
		t.Errorf("ship instruction said twice:\n%s", out)
	}
	s.wp("hold", "-m", "stale")
	if d, err := s.svc.GetIssue(context.Background(), s.me, key); err != nil || d.Hold == nil {
		t.Errorf("declined: err=%v hold=%+v", err, d.Hold)
	}
	if out, code := s.run("next", key, "--no-brief"); code == 0 {
		t.Errorf("a held task was handed out again:\n%s", out)
	}
}
