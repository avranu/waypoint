package api

import (
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// The log's reach is said as the server keeps it: days on disk, or memory
// since the last start (WP-893).
func TestServerLogTextReach(t *testing.T) {
	since := time.Date(2026, 11, 11, 7, 0, 0, 0, time.UTC)
	oldest := since.Add(2 * time.Hour)
	l := &core.ServerLog{Records: []core.LogRecord{{At: oldest, Level: "INFO", Msg: "merge hold", Attrs: "pr=me/app#377"}}, Matched: 1, Since: &oldest}
	if got := serverLogText(l, since); !strings.Contains(got, "11-11 09:00:00") || !strings.Contains(got, "INFO") || !strings.Contains(got, "merge hold pr=me/app#377") || !strings.Contains(got, "11-11 09:00 UTC") || !strings.Contains(got, "48h") || !strings.Contains(got, "50,000") {
		t.Errorf("memory only:\n%s", got)
	}
	l.KeepDays = 30
	if got := serverLogText(l, since); !strings.Contains(got, "30 days") {
		t.Errorf("with files:\n%s", got)
	}
}

// wp server status says what each scheduled job last did and which
// problems persist (WP-ADR139).
func TestServerStatusTextJobsAndProblems(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { at := now.Add(-d); return &at }
	st := &core.ServerStatus{Version: "x", Started: now.Add(-time.Hour), Jobs: []core.JobStatus{
		{Name: "forge sync", PeriodMS: 600_000, Runs: 144, LastStart: ago(4 * time.Minute), LastEnd: ago(3 * time.Minute), LastMS: 61_000, MaxMS: 95_000, LastResult: "warned", LastNote: "repo sync failed", Skips: 2},
		{Name: "autopilot", PeriodMS: 60_000, Runs: 1440, LastStart: ago(30 * time.Second), LastEnd: ago(30 * time.Second), LastMS: 12, MaxMS: 800, LastResult: "clean"},
		{Name: "CI history", PeriodMS: 600_000, Runs: 9, Running: true, RunningSince: ago(2 * time.Hour), LastStart: ago(3 * time.Hour), LastEnd: ago(3 * time.Hour), LastMS: 500, MaxMS: 500, LastResult: "clean", State: "stuck"},
		{Name: "pull requests", Runs: 0},
	}, Problems: []core.JobProblem{
		{ID: 7, Source: "forge sync", Message: "repo sync failed", Target: "acme/app", Level: "warn", StreakCount: 290, StreakSince: now.Add(-48 * time.Hour), StreakUpMS: 48 * 3600000, LastAt: now.Add(-3 * time.Minute), Persistent: true},
		{ID: 8, Source: "forge sync", Message: "repo sync failed", Target: "acme/old", Level: "warn", StreakCount: 290, StreakSince: now.Add(-48 * time.Hour), StreakUpMS: 48 * 3600000, LastAt: now.Add(-3 * time.Minute), Persistent: true, AckedAt: ago(time.Hour), AckedBy: "robin", AckReason: "archived"},
		{ID: 9, Source: "requests", Message: "slow request", Level: "warn", StreakCount: 1, StreakSince: now.Add(-time.Minute), LastAt: now.Add(-time.Minute)},
	}, ProblemsOpen: 3, ProblemsPersistent: 2}
	out := serverStatusText(st, now)
	for _, want := range []string{
		"2 persistent", "3 open", "wp server problems",
		"#7", "warn", "forge sync", "repo sync failed", "acme/app", "290×", "2d0h", "11-18 12:00", "3m ago", "persistent",
		"1 more",
		"Scheduled jobs", "wp server job NAME",
		"10m", "144", "4m ago", "2 skipped",
		"autopilot", "1440", "30s ago", "12ms", "800ms",
		"CI history", "3h00m ago", "running 2h00m", "500ms", "STUCK",
		"pull requests", "start", "0ms",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, not := range []string{"#8", "#9", "slow request"} {
		if strings.Contains(out, not) {
			t.Errorf("%q is not for the status:\n%s", not, out)
		}
	}
	st.ProblemsPersistent, st.Problems = 0, st.Problems[2:]
	if out := serverStatusText(st, now); !strings.Contains(out, "3 open") || !strings.Contains(out, "none persistent") || !strings.Contains(out, "wp server problems") || strings.Contains(out, "#9") {
		t.Errorf("no persistent problem:\n%s", out)
	}
	st.ProblemsOpen, st.Problems = 0, nil
	if out := serverStatusText(st, now); strings.Contains(out, "Problems") {
		t.Errorf("no problem at all:\n%s", out)
	}
}

func TestServerProblemsText(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(-d); return &v }
	out := serverProblemsText([]core.JobProblem{
		{ID: 7, Source: "forge sync", Message: "repo sync failed", Target: "acme/app", Level: "warn", StreakCount: 290, StreakSince: now.Add(-48 * time.Hour), StreakUpMS: 48 * 3600000, LastAt: now.Add(-3 * time.Minute), Persistent: true, Detail: "repo=acme/app err=404 Not Found"},
		{ID: 8, Source: "events", Message: "push failed", Level: "error", StreakCount: 4, StreakSince: now.Add(-30 * time.Hour), StreakUpMS: 30 * 3600000, LastAt: now.Add(-time.Hour), Persistent: true, AckedAt: at(time.Hour), AckedBy: "robin", AckReason: "the phone is off"},
		{ID: 9, Source: "hourly", Message: "prune backup", Level: "warn", StreakCount: 2, StreakSince: now.Add(-72 * time.Hour), StreakUpMS: 72 * 3600000, LastAt: now.Add(-50 * time.Hour), ClearedAt: at(25 * time.Hour)},
	}, true, now)
	for _, want := range []string{
		"#7", "forge sync", "repo sync failed", "acme/app", "290×", "2d0h", "11-18 12:00", "3m ago", "persistent", "repo=acme/app err=404 Not Found",
		"#8", "error", "events", "push failed", "4×", "1d6h", "11-19 06:00", "1h00m ago", "acknowledged by robin", "the phone is off",
		"#9", "hourly", "prune backup", "2×", "3d0h", "11-17 12:00", "2d2h ago", "over 1d1h ago",
		"wp server ack N -m WHY",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if out := serverProblemsText(nil, false, now); !strings.Contains(out, "Nothing is going wrong") || !strings.Contains(out, "--all") {
		t.Errorf("none open: %s", out)
	}
	if out := serverProblemsText(nil, true, now); !strings.Contains(out, "No problems") {
		t.Errorf("none at all: %s", out)
	}
}

func TestServerJobText(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(-d); return &v }
	h := &core.JobHistory{Source: "forge sync", By: "hour", Since: now.Add(-24 * time.Hour),
		Job:   &core.JobStatus{Name: "forge sync", PeriodMS: 600_000, Runs: 144, Skips: 2, LastStart: at(4 * time.Minute), LastEnd: at(3 * time.Minute), LastMS: 61_000, LastResult: "warned", LastNote: "repo sync failed", LastCleanAt: at(50 * time.Hour)},
		Spans: []core.JobSpan{{From: now.Add(-2 * time.Hour), Runs: 6, Unclean: 6, Skips: 1, Warnings: 12, Errors: 0, Noted: 3, AvgMS: 61_000, MaxMS: 95_000}},
		Problems: []core.JobProblem{
			{ID: 7, Source: "forge sync", Message: "repo sync failed", Target: "acme/app", Level: "warn", StreakCount: 290, StreakSince: now.Add(-48 * time.Hour), StreakUpMS: 48 * 3600000, LastAt: now.Add(-3 * time.Minute), Persistent: true},
		}}
	out := serverJobText(h, now)
	for _, want := range []string{
		"forge sync", "every 10m", "144 runs", "2 skipped",
		"4m ago", "warned", "repo sync failed", "2d2h ago",
		"11-19 12:00",
		"#7", "acme/app",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	var spanRow string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "11-20 10:00") {
			spanRow = line
			break
		}
	}
	if wantCols := []string{"11-20", "10:00", "6", "6", "1", "12", "0", "3", "1m", "1m"}; !slices.Equal(strings.Fields(spanRow), wantCols) {
		t.Errorf("hour row = %q (fields %v), want %v\nfull output:\n%s", spanRow, strings.Fields(spanRow), wantCols, out)
	}
	h.Job.RunningSince, h.Job.State, h.Job.LastCleanAt = at(2*time.Hour), "stuck", nil
	if out := serverJobText(h, now); !strings.Contains(out, "2h00m") || !strings.Contains(out, "STUCK") {
		t.Errorf("stuck:\n%s", out)
	}
	h.Job = &core.JobStatus{Name: "pull requests", State: "silent"}
	h.Spans, h.By = nil, "day"
	if out := serverJobText(h, now); !strings.Contains(out, "pull requests") || !strings.Contains(out, "0 runs") || !strings.Contains(out, "SILENT") || !strings.Contains(out, "11-19 12:00") {
		t.Errorf("silent, at startup:\n%s", out)
	}
	h.Job, h.Source = nil, "requests"
	if out := serverJobText(h, now); !strings.HasPrefix(out, "requests:") || !strings.Contains(out, "not a scheduled job") {
		t.Errorf("a source:\n%s", out)
	}
}

// wp server status says how the run before ended and whether the health
// check is alive.
func TestServerStatusTextRunsAndHealthCheck(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { x := now.Add(-d); return &x }
	st := &core.ServerStatus{Version: "x", Started: now.Add(-time.Hour), HealthCheckedAt: at(20 * time.Second),
		Previous: &core.PreviousRun{LastAlive: now.Add(-time.Hour - 40*time.Second), Clean: true, AwayS: 40}}
	out := serverStatusText(st, now)
	for _, want := range []string{"stopped cleanly", "10:59", "40s", "Job health", "20s ago"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	st.Previous.Clean, st.Previous.AwayS, st.HealthCheckedAt = false, 180, at(14*time.Minute)
	out = serverStatusText(st, now)
	for _, want := range []string{"DID NOT SHUT DOWN", "10:59", "3m", "NOT CHECKED", "14m", "wp server log"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	st.Previous, st.HealthCheckedAt = nil, nil
	if out = serverStatusText(st, now); strings.Contains(out, "Before this start") || strings.Contains(out, "Job health") {
		t.Errorf("nothing known:\n%s", out)
	}
}

// wp server status says whether the meaning service answers (WP-1602).
func TestServerStatusTextMeaning(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	st := &core.ServerStatus{Version: "x", Started: now.Add(-time.Hour)}
	if out := serverStatusText(st, now); strings.Contains(out, "Meaning service") {
		t.Errorf("none configured:\n%s", out)
	}
	since, ok, retry := now.Add(-2*24*time.Hour), now.Add(-50*time.Hour), now.Add(20*time.Minute)
	st.Meaning = &core.MeaningHealth{State: "down", DownSince: &since, LastOK: &ok, Failures: 7, RetryAt: &retry, LastError: "context deadline exceeded"}
	out := serverStatusText(st, now)
	for _, want := range []string{"Meaning service", "DOWN", "11-18 12:00 UTC", "2d0h", "7 calls", "12:20 UTC", "11-18 10:00 UTC", "2d2h", "context deadline exceeded"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	st.Meaning = &core.MeaningHealth{State: "up", LastOK: &ok}
	if out := serverStatusText(st, now); !strings.Contains(out, "Meaning service") || !strings.Contains(out, "answering") {
		t.Errorf("up:\n%s", out)
	}
}

// wp server status lists hook data the collection dropped, by person (WP-1468).
func TestServerStatusTextHookDrops(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	st := &core.ServerStatus{Version: "x", Started: now.Add(-time.Hour)}
	if out := serverStatusText(st, now); strings.Contains(out, "Hook data dropped") {
		t.Errorf("nothing dropped:\n%s", out)
	}
	st.HookDrops = []core.HookDrop{{User: core.UserRef{ID: 2, Username: "ana"}, Machine: "box", Reason: "overflow", Event: "UserPromptSubmit", Dropped: 5, Last: now.Add(-3 * time.Hour)}}
	out := serverStatusText(st, now)
	if !strings.Contains(out, "\nHook data dropped (person, machine, reason/event, count, last):\n") {
		t.Errorf("missing header in:\n%s", out)
	}
	var dropRow string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "overflow/UserPromptSubmit") {
			dropRow = line
			break
		}
	}
	if wantCols := []string{"ana", "box", "overflow/UserPromptSubmit", "5", "3h00m", "ago"}; !slices.Equal(strings.Fields(dropRow), wantCols) {
		t.Errorf("hook drop row = %q (fields %v), want %v\nfull output:\n%s", dropRow, strings.Fields(dropRow), wantCols, out)
	}
}
