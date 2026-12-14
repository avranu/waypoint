package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

var guardT0 = time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)

func guardPolicyForTest() *guardPolicyCopy {
	p := guardDefaults
	p.Models = []string{"claude-sonnet-5-5", "claude-haiku-5-5"}
	return &p
}

var guardTestPrices = []burnPrice{
	{Model: "claude-opus-5-5", Output: 25},
	{Model: "claude-sonnet-5-5", Output: 15},
	{Model: "claude-haiku-5-5", Output: 5},
}

// look is one tool call at minute m with the tree at cost.
func guardAt(m int, cost float64) guardLook {
	return guardLook{now: guardT0.Add(time.Duration(m) * time.Minute), cost: cost, auto: true, model: "claude-sonnet-5-5",
		policy: guardPolicyForTest(), prices: guardTestPrices}
}

func TestGuardChurnStopsWithoutTelling(t *testing.T) {
	g := &guardLocal{LastCost: 5}
	if stop, trip := g.decide(guardAt(0, 5)); stop != "" || trip != nil {
		t.Fatalf("first look spoke: %q %+v", stop, trip)
	}
	// $21 is over the $20 line and under 1.5 times it: nothing happens.
	if stop, trip := g.decide(guardAt(20, 26)); stop != "" || trip != nil {
		t.Fatalf("at the line: %q %+v", stop, trip)
	}
	l := guardAt(22, 28)
	l.progress = true
	g.decide(l)
	if stop, trip := g.decide(guardAt(30, 50)); stop != "" || trip != nil {
		t.Fatalf("$22 after a change: %q %+v", stop, trip)
	}
	stop, trip := g.decide(guardAt(31, 60))
	if !strings.HasPrefix(stop, "Quota guard stopped this session: $32 since its last change") || !strings.HasSuffix(stop, guardStopTail) || trip.Action != "stopped" || g.Stopped != "churn" {
		t.Fatalf("past 1.5 times: %q %+v", stop, trip)
	}
	if stop, trip := g.decide(guardAt(32, 61)); !strings.Contains(stop, "stays stopped") || trip != nil {
		t.Fatalf("after the stop: %q %+v", stop, trip)
	}
	if strings.Contains(guardStopTail, "turns it off") || strings.Contains(guardStopTail, "guard set") {
		t.Errorf("the stop reason names the off switch: %q", guardStopTail)
	}
}

func TestGuardSessionHoursAndModel(t *testing.T) {
	g := &guardLocal{}
	g.decide(guardAt(0, 0))
	for i, cost := range []float64{20, 40, 61} {
		l := guardAt(i+1, cost)
		l.progress = true
		if stop, trip := g.decide(l); stop != "" || trip != nil {
			t.Fatalf("session line at $%.0f: %q %+v", cost, stop, trip)
		}
	}
	l := guardAt(5, 91)
	l.progress = true
	if stop, trip := g.decide(l); !strings.Contains(stop, "$91 on its task") || trip.Rule != "session" {
		t.Fatalf("session stop: %q", stop)
	}

	g = &guardLocal{}
	g.decide(guardAt(0, 0))
	if stop, trip := g.decide(guardAt(12*60, 1)); stop != "" || trip != nil {
		t.Fatalf("hours line: %q %+v", stop, trip)
	}
	if stop, _ := g.decide(guardAt(18*60, 2)); !strings.Contains(stop, "drove it for 18 hours") {
		t.Fatalf("hours stop: %q", stop)
	}

	g = &guardLocal{}
	g.decide(guardAt(0, 0))
	for i := 1; i <= 4; i++ {
		l := guardAt(i, float64(i)*10)
		l.model = "claude-haiku-5-5"
		l.progress = true
		if stop, _ := g.decide(l); stop != "" {
			t.Fatalf("a cheaper model: %q", stop)
		}
	}
	l = guardAt(5, 44)
	l.model, l.progress = "claude-opus-5-5", true
	if stop, trip := g.decide(l); stop != "" || trip != nil {
		t.Fatalf("model line: %q %+v", stop, trip)
	}
	l = guardAt(6, 50)
	l.model, l.progress = "claude-opus-5-5", true
	if stop, trip := g.decide(l); !strings.Contains(stop, "$10 on claude-opus-5-5") || trip.Rule != "model" {
		t.Fatalf("model stop: %q", stop)
	}

	if guardUnusualModel("claude-opus-5-5", nil, guardTestPrices) {
		t.Error("no usual models, yet unusual")
	}
	if guardUnusualModel("claude-sonnet-5-5[1m]", []string{"claude-sonnet-5-5"}, guardTestPrices) {
		t.Error("a usual model's variant counted as unusual")
	}
}

func TestGuardHoldStopsAfterTenMinutes(t *testing.T) {
	g := &guardLocal{}
	g.decide(guardAt(0, 0))
	hold := &guardHoldCopy{Rule: "burst", Reason: "automation spent $200 in the last hour, above the $60 line.", Since: guardT0, Until: guardT0.Add(time.Hour)}
	l := guardAt(1, 1)
	l.hold = hold
	if stop, trip := g.decide(l); stop != "" || trip != nil {
		t.Fatalf("a hold begins silently: %q %+v", stop, trip)
	}
	l = guardAt(5, 2)
	l.hold = hold
	if stop, _ := g.decide(l); stop != "" {
		t.Fatalf("within 10 minutes and $2: %q", stop)
	}
	l = guardAt(11, 2.5)
	l.hold = hold
	if stop, trip := g.decide(l); !strings.Contains(stop, "automation is held back (automation spent $200") || trip.Action != "stopped" {
		t.Fatalf("hold stop: %q", stop)
	}

	g = &guardLocal{}
	g.decide(guardAt(0, 0))
	l = guardAt(1, 1)
	l.hold = hold
	g.decide(l)
	l = guardAt(2, 3.5)
	l.hold = hold
	if stop, _ := g.decide(l); stop == "" {
		t.Fatal("$2.50 after the hold began didn't stop it")
	}
}

func TestGuardIdleAndPerson(t *testing.T) {
	g := &guardLocal{}
	person := func(m int, cost float64) guardLook {
		l := guardAt(m, cost)
		l.auto = false
		return l
	}
	g.decide(person(0, 0))
	if stop, _ := g.decide(person(60, 200)); stop != "" {
		t.Fatalf("an hour of heavy use by a person: %q", stop)
	}
	g = &guardLocal{}
	g.decide(person(0, 0))
	if stop, trip := g.decide(person(9*60, 70)); stop != "" || trip != nil {
		t.Fatalf("idle line: %q %+v", stop, trip)
	}
	if stop, trip := g.decide(person(9*60+5, 95)); !strings.Contains(stop, "$95 in the 9 hours since you last typed") || trip.Rule != "idle" {
		t.Fatalf("idle stop: %q", stop)
	}

	g = &guardLocal{Person: true}
	if stop, _ := g.decide(guardAt(0, 0)); stop != "" {
		t.Fatal(stop)
	}
	if stop, _ := g.decide(guardAt(60, 500)); stop != "" {
		t.Fatalf("a person's prompt didn't take the session back: %q", stop)
	}
}

// The hook tells a model nothing about the guard: over a line it says
// nothing at all, and at the stop threshold it ends the session with
// fields Claude Code shows the person (systemMessage) and a stop reason
// that names neither spend nor the guard (WP-2396).
func TestGuardHookTellsTheModelNothing(t *testing.T) {
	main, t0 := burnFixture(t)
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	t.Setenv("WAYPOINT_SESSION", "")
	c := &cli{dir: t.TempDir()}
	step := func(id string, at time.Time) { appendBurn(t, main, burnLine(id, opus, at, 0, 1_000_000, 0, 0, 0)) }
	run := func(session string, at time.Time) string { return burnRun(t, c, session, main, at) }
	policy := func(churn, session, hours float64) {
		c.saveGuard(json.RawMessage(fmt.Sprintf(`{"policy":{"churn_usd":%v,"session_usd":%v,"hours":%v,"idle_hours":0,"model_usd":0,"burst_usd":0,"pace":false}}`, churn, session, hours)))
	}
	assertQuiet := func(what, out string) {
		t.Helper()
		if out != "" {
			t.Fatalf("%s: the hook printed %q", what, out)
		}
	}
	assertStop := func(what, session, out string) {
		t.Helper()
		var o map[string]any
		if err := json.Unmarshal([]byte(out), &o); err != nil {
			t.Fatalf("%s: %q: %v", what, out, err)
		}
		if o["continue"] != false || o["decision"] != nil || o["hookSpecificOutput"] != nil || len(o) != 3 {
			t.Fatalf("%s: stop output has fields a model may read: %q", what, out)
		}
		reason, _ := o["stopReason"].(string)
		if low := strings.ToLower(reason); strings.Contains(low, "guard") || strings.Contains(low, "quota") || strings.Contains(reason, "$") {
			t.Errorf("%s: stopReason (kept in the conversation) says %q", what, reason)
		}
		msg, _ := o["systemMessage"].(string)
		if !strings.HasPrefix(msg, "Quota guard: this session was stopped (") && (!strings.HasPrefix(msg, "Quota guard stopped this session: ") || !strings.Contains(msg, "1.5 times the ")) {
			t.Errorf("%s: the person's reason is %q", what, msg)
		}
		if c.guardStopped(session) == "" {
			t.Errorf("%s: the session is not marked stopped", what)
		}
	}

	// Baseline, then a step whose cost X is read from the burn state.
	assertQuiet("baseline", run("churn", t0.Add(time.Minute)))
	step("s1", t0.Add(2*time.Minute))
	run("churn", t0.Add(3*time.Minute))
	x := c.sessionCost("churn") - func() float64 { var st burnState; _ = readJSON(c.burnPath("churn"), &st); return st.Guard.ProgCost }()
	if x < 1 {
		t.Fatalf("a step cost $%.2f", x)
	}
	// churn: over the line (X is 1.25 lines) is silent, at 1.5 lines it stops.
	policy(x/1.25, 100000, 1000)
	assertQuiet("over the churn line", run("churn", t0.Add(4*time.Minute)))
	policy(x/1.5, 100000, 1000)
	assertStop("churn stop", "churn", run("churn", t0.Add(5*time.Minute)))
	// A hook that fires again on a stopped session adds no model text.
	assertStop("churn stays stopped", "churn", run("churn", t0.Add(6*time.Minute)))
	// The prompt a person types lifts it, and nothing is printed.
	if c.guardPrompt("churn", false) != "" || c.guardStopped("churn") != "" {
		t.Error("a person's prompt did not lift the stop")
	}

	// session: the same, on spend since automation gave the session its work.
	assertQuiet("session baseline", run("sess", t0.Add(time.Minute)))
	step("s2", t0.Add(7*time.Minute))
	policy(100000, x/1.25, 1000)
	assertQuiet("over the session line", run("sess", t0.Add(8*time.Minute)))
	policy(100000, x/1.5, 1000)
	assertStop("session stop", "sess", run("sess", t0.Add(9*time.Minute)))

	// hours: 13 hours is over the 12-hour line, 19 is over 1.5 times it.
	policy(100000, 100000, 12)
	assertQuiet("hours baseline", run("hrs", t0.Add(time.Minute)))
	assertQuiet("over the hours line", run("hrs", t0.Add(13*time.Hour)))
	assertStop("hours stop", "hrs", run("hrs", t0.Add(19*time.Hour)))
}

// A server hold (burst, pace, trips) tells the session nothing either; it
// stops it after 10 minutes.
func TestGuardHoldHookTellsTheModelNothing(t *testing.T) {
	main, t0 := burnFixture(t)
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	t.Setenv("WAYPOINT_SESSION", "")
	c := &cli{dir: t.TempDir()}
	now := time.Now()
	c.saveGuard(json.RawMessage(`{"policy":{"churn_usd":1000,"session_usd":1000,"hours":1000,"idle_hours":0,"model_usd":0,"burst_usd":60,"pace":true},
		"hold":{"rule":"burst","reason":"automation spent $200 in the last hour, over the guard's $60 line","since":"` + now.Add(-time.Minute).Format(time.RFC3339) + `","until":"` + now.Add(time.Hour).Format(time.RFC3339) + `"}}`))
	if out := burnRun(t, c, "held", main, now); out != "" {
		t.Fatalf("the hold told the session: %q", out)
	}
	out := burnRun(t, c, "held", main, now.Add(11*time.Minute))
	if !strings.Contains(out, `"continue":false`) || !strings.Contains(out, "automation spent $200") || strings.Contains(out, "additionalContext") || strings.Contains(strings.SplitN(out, "systemMessage", 2)[0], "$200") {
		t.Fatalf("hold stop: %q", out)
	}
	_ = t0
}

func TestGuardPrompt(t *testing.T) {
	c := &cli{dir: t.TempDir()}
	old := burnNow
	burnNow = func() time.Time { return guardT0 }
	defer func() { burnNow = old }()
	c.withBurnState("s1", func(st *burnState) bool {
		st.Guard = &guardLocal{Stopped: "hours", AutoAt: guardT0.Add(-20 * time.Hour)}
		return true
	})
	if c.guardStopped("s1") != "hours" {
		t.Fatal("stop not kept")
	}
	if r := c.guardPrompt("s1", true); !strings.Contains(r, "takes no prompts from automation") {
		t.Fatalf("automation prompted a stopped session: %q", r)
	}
	if r := c.guardPrompt("s1", false); r != "" || c.guardStopped("s1") != "" {
		t.Fatalf("a person's prompt didn't lift the stop: %q", r)
	}
	if r := c.guardPrompt("s1", true); r != "" {
		t.Fatalf("automation after the person: %q", r)
	}
	var st burnState
	if err := readJSON(c.burnPath("s1"), &st); err != nil || st.Guard.Person || !st.Guard.AutoAt.Equal(guardT0) {
		t.Fatalf("automation's prompt didn't start the counts: %+v", st.Guard)
	}
	burnNow = func() time.Time { return guardT0.Add(3 * time.Hour) }
	if r := c.guardPrompt("s1", true); r != "" {
		t.Fatal(r)
	}
	if err := readJSON(c.burnPath("s1"), &st); err != nil || !st.Guard.AutoAt.Equal(guardT0) {
		t.Fatalf("a second automation prompt restarted the counts: %+v", st.Guard)
	}

	stop := func() {
		c.withBurnState("s2", func(st *burnState) bool {
			st.Guard = &guardLocal{Stopped: "hours", AutoAt: guardT0.Add(-20 * time.Hour)}
			return true
		})
	}
	stop()
	c.saveGuard(json.RawMessage(`{"policy":{"churn_usd":20,"session_usd":60,"hours":24,"idle_hours":8,"model_usd":3,"burst_usd":60,"pace":true}}`))
	if c.guardStopped("s2") != "" {
		t.Error("raised line: still stopped")
	}
	if r := c.guardPrompt("s2", true); r != "" {
		t.Errorf("raised line: automation refused: %q", r)
	}
	stop()
	c.saveGuard(json.RawMessage(`{"off":true}`))
	if c.guardStopped("s2") != "" {
		t.Error("guard off: still stopped")
	}
	if r := c.guardPrompt("s2", true); r != "" {
		t.Errorf("guard off: automation refused: %q", r)
	}
	g := &guardLocal{Stopped: "model", StopModel: "claude-opus-5-5", ModelCost: 20}
	pol := guardDefaults
	if !g.stopStands(&pol, nil, guardT0, 0) {
		t.Error("model stop lifted with the line unchanged")
	}
	pol.Models = []string{"claude-sonnet-5-5", "claude-opus-5-5"}
	if g.stopStands(&pol, nil, guardT0, 0) {
		t.Error("model stop stands after the person allowed the model")
	}
	if (&guardLocal{Stopped: "hold"}).stopStands(&pol, nil, guardT0, 0) {
		t.Error("hold stop stands with no hold")
	}

	t.Setenv("WAYPOINT_SESSION", "")
	t.Setenv("WP_TASK", "")
	t.Setenv("WAYPOINT_FOLLOWUP", "")
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	t.Setenv("WAYPOINT_RUNNER_JOB", "1")
	t.Setenv("WAYPOINT_SLOT_WAITS", "")
	if personCanType() {
		t.Error("a runner job counted as typed into")
	}
	t.Setenv("WAYPOINT_RUNNER_JOB", "")
	t.Setenv("WAYPOINT_SLOT_WAITS", "/tmp/waits")
	if personCanType() {
		t.Error("a runner job with slot waits counted as typed into")
	}
	t.Setenv("WAYPOINT_SLOT_WAITS", "")
	t.Setenv("WAYPOINT_HEADLESS", "1")
	if personCanType() || inRunnerJob() {
		t.Errorf("headless job: personCanType=%v inRunnerJob=%v", personCanType(), inRunnerJob())
	}
	t.Setenv("WAYPOINT_HEADLESS", "")
	if !personCanType() {
		t.Error("an autopilot tmux session without WAYPOINT_SESSION counted as untyped")
	}
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WP_TASK", "WP-12")
	if !personCanType() {
		t.Error("a person's wp start session counted as untyped")
	}
	t.Setenv("WAYPOINT_FOLLOWUP", "7")
	if !personCanType() {
		t.Error("an attachable follow-up session counted as untyped")
	}
}

func TestGuardCopy(t *testing.T) {
	c := &cli{dir: t.TempDir()}
	now := time.Now()
	if p, h := c.guardNow(now); p == nil || p.ChurnUSD != 20 || h != nil {
		t.Fatalf("no copy: %+v %+v", p, h)
	}
	c.saveGuard(json.RawMessage(`null`))
	if c.readPause().Guard != nil {
		t.Fatal("null saved")
	}
	c.saveGuard(json.RawMessage(`{"policy":{"churn_usd":45,"session_usd":120,"hours":12,"idle_hours":8,"model_usd":3,"burst_usd":90,"pace":true},
		"hold":{"rule":"burst","reason":"r","since":"` + now.Add(-time.Minute).Format(time.RFC3339) + `","until":"` + now.Add(time.Hour).Format(time.RFC3339) + `"}}`))
	p, h := c.guardNow(now)
	if p == nil || p.ChurnUSD != 45 || h == nil || h.Rule != "burst" {
		t.Fatalf("copy: %+v %+v", p, h)
	}
	if p, h := c.guardNow(now.Add(pauseFresh + time.Minute)); p.ChurnUSD != 45 || h != nil {
		t.Fatalf("stale: %+v %+v", p, h)
	}
	c.saveGuard(json.RawMessage(`{"off":true}`))
	if p, _ := c.guardNow(now); p != nil {
		t.Fatal("off kept a policy")
	}
}

func TestGuardPulse(t *testing.T) {
	var got map[string]any
	pulses := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/sessions/pulse" && r.Method == "POST" && pulses:
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &got)
			_, _ = w.Write([]byte(`{"pause":null,"guard":{"policy":{"churn_usd":33,"session_usd":60,"hours":12,"idle_hours":8,"model_usd":3,"burst_usd":60,"pace":true}}}`))
		case r.URL.Path == "/api/v1/sessions/pause" && r.Method == "GET":
			_, _ = w.Write([]byte(`{"pause":null}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	c := &cli{dir: t.TempDir()}
	c.writeGuardLive("s1", guardLive{Cost: 12.5, Auto: true, Model: "claude-sonnet-5-5", At: time.Now()})
	c.queueGuardTrip(guardTrip{Session: "s1", Rule: "churn", Action: "stopped", Cost: 12.5, At: time.Now()})

	hookClaudePause(c, strings.NewReader(`{}`), false)
	sessions, _ := got["sessions"].([]any)
	trips, _ := got["trips"].([]any)
	if len(sessions) != 1 || len(trips) != 1 {
		t.Fatalf("pulse sent %v", got)
	}
	if s := sessions[0].(map[string]any); s["session"] != "s1" || s["cost"] != 12.5 || s["auto"] != true {
		t.Fatalf("session %v", s)
	}
	if p, _ := c.guardNow(time.Now()); p.ChurnUSD != 33 {
		t.Fatalf("guard not kept: %+v", p)
	}
	if tr, _ := c.takeGuardTrips(); len(tr) != 0 {
		t.Fatalf("trips sent twice: %v", tr)
	}

	pulses = false
	c.queueGuardTrip(guardTrip{Session: "s1", Rule: "churn", Action: "stopped", Cost: 40, At: time.Now()})
	hookClaudePause(c, nil, true)
	if tr, _ := c.takeGuardTrips(); len(tr) != 1 {
		t.Fatalf("a failed pulse lost its trips: %v", tr)
	}
}

// WP-1359: Claude Code hooks do not inherit CLAUDE_ENV_FILE, so WAYPOINT_SESSION
// is unset in hook subprocesses. A person typing into an autopilot tmux/--rc
// session (WAYPOINT_UNATTENDED=1, TMUX set) or an attached background follow-up
// session must take the session back and lift a quota guard stop instead of
// being refused as automation, while automation's own prompts and headless
// runner jobs remain guarded.
func TestGuardPersonPromptInAutopilotAndAttachedSessions(t *testing.T) {
	t.Setenv("WAYPOINT_SERVER", "")
	t.Setenv("WAYPOINT_TOKEN", "")
	t.Setenv("WAYPOINT_SESSION", "")
	t.Setenv("WP_TASK", "")
	t.Setenv("WAYPOINT_FOLLOWUP", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WAYPOINT_RUNNER_JOB", "")
	t.Setenv("WAYPOINT_SLOT_WAITS", "")
	t.Setenv("WAYPOINT_HEADLESS", "")
	t.Setenv("WAYPOINT_START_PROMPT_SUM", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	old := burnNow
	burnNow = func() time.Time { return guardT0 }
	defer func() { burnNow = old }()

	submit := func(c *cli, sid, prompt string) string {
		b, _ := json.Marshal(map[string]any{"session_id": sid, "hook_event_name": "UserPromptSubmit", "cwd": "/x", "prompt": prompt})
		var out bytes.Buffer
		hookClaudeEvent(c, bytes.NewReader(b), &out, false)
		return out.String()
	}

	t.Run("autopilot tmux session without WAYPOINT_SESSION", func(t *testing.T) {
		t.Setenv("WAYPOINT_UNATTENDED", "1")
		t.Setenv("TMUX", "/tmp/tmux-1000/default,123,0")
		t.Setenv("TMUX_PANE", "%7")
		c := &cli{dir: t.TempDir()}

		// Stopped session still refuses autopilot prompts, but a person's typed question lifts the stop.
		c.withBurnState("s-stop", func(st *burnState) bool {
			st.Guard = &guardLocal{Stopped: "hours", AutoAt: guardT0.Add(-20 * time.Hour)}
			return true
		})
		if out := submit(c, "s-stop", autopilotReviewMark+"WP-1: findings"); !strings.Contains(out, "takes no prompts from automation") || strings.Contains(out, "other words") || c.guardStopped("s-stop") != "hours" {
			t.Fatalf("autopilot review on stopped session: %q, stopped %q", out, c.guardStopped("s-stop"))
		}
		c.notePastedPrompt("s-stop", "WP-2", "Handle WP-2.")
		if out := submit(c, "s-stop", "Handle WP-2."); !strings.Contains(out, "takes no prompts from automation") || !strings.Contains(out, "other words") || c.guardStopped("s-stop") != "hours" {
			t.Fatalf("autopilot task prompt on stopped session: %q, stopped %q", out, c.guardStopped("s-stop"))
		}
		if out := submit(c, "s-stop", "...did you stop? What happened?"); out != "" || c.guardStopped("s-stop") != "" {
			t.Fatalf("person's question refused or stop stayed: %q, stopped %q", out, c.guardStopped("s-stop"))
		}
		var st burnState
		if err := readJSON(c.burnPath("s-stop"), &st); err != nil || st.Guard == nil || !st.Guard.Person {
			t.Fatalf("person's question did not mark session as person's: %+v (%v)", st.Guard, err)
		}

		// Session over the 18h hours line before any stop: person's prompt claims it so the next tool call does not stop it.
		c.withBurnState("s-live", func(st *burnState) bool {
			st.Guard = &guardLocal{AutoAt: guardT0.Add(-20 * time.Hour)}
			return true
		})
		if out := submit(c, "s-live", "OpenLLMs purpose and feedback..."); out != "" {
			t.Fatalf("person's first prompt refused: %q", out)
		}
		tr := filepath.Join(t.TempDir(), "t.jsonl")
		if err := os.WriteFile(tr, []byte(`{"type":"assistant","timestamp":"2026-11-15T09:00:00Z","message":{"id":"m1","model":"claude-sonnet-5-5","usage":{"input_tokens":100,"output_tokens":50}}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		burnIn, _ := json.Marshal(map[string]any{"session_id": "s-live", "hook_event_name": "PostToolUse", "tool_name": "Bash", "tool_input": map[string]any{"command": "echo hi"}, "transcript_path": tr})
		var burnOut bytes.Buffer
		hookClaudeBurn(c, bytes.NewReader(burnIn), &burnOut)
		if strings.Contains(burnOut.String(), "Quota guard") || c.guardStopped("s-live") != "" {
			t.Fatalf("tool call after person's prompt was stopped: %q, stopped %q", burnOut.String(), c.guardStopped("s-live"))
		}
	})

	t.Run("followup background session keeps turn 1 guarded and lets attached person type", func(t *testing.T) {
		t.Setenv("WAYPOINT_UNATTENDED", "1")
		t.Setenv("WAYPOINT_FOLLOWUP", "42")
		launchPrompt := "Review the last agent's work"
		t.Setenv("WAYPOINT_START_PROMPT_SUM", promptSum(launchPrompt))
		c := &cli{dir: t.TempDir()}

		if out := submit(c, "s-bg", launchPrompt); out != "" {
			t.Fatalf("turn 1 launch prompt refused: %q", out)
		}
		var st burnState
		if err := readJSON(c.burnPath("s-bg"), &st); err != nil || st.Guard == nil || st.Guard.Person || st.Guard.AutoAt.IsZero() {
			t.Fatalf("turn 1 of followup session was not counted as automation: %+v (%v)", st.Guard, err)
		}
		c.withBurnState("s-bg", func(st *burnState) bool {
			st.Guard.Stopped = "hours"
			st.Guard.AutoAt = guardT0.Add(-20 * time.Hour)
			return true
		})
		if out := submit(c, "s-bg", "...did you stop? What happened?"); out != "" || c.guardStopped("s-bg") != "" {
			t.Fatalf("attached person refused in followup session: %q, stopped %q", out, c.guardStopped("s-bg"))
		}
		if err := readJSON(c.burnPath("s-bg"), &st); err != nil || !st.Guard.Person {
			t.Fatalf("attached person did not take followup session back: %+v", st.Guard)
		}
	})

	t.Run("person's first prompt into a fresh autopilot or follow-up session is theirs (3081.4)", func(t *testing.T) {
		for _, tc := range []struct{ name, followup, session string }{
			{"autopilot tmux", "", "s-first-ap"},
			{"attached follow-up", "42", "s-first-fu"},
			{"legacy follow-up without start prompt sum", "42", "s-first-leg"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("WAYPOINT_UNATTENDED", "1")
				t.Setenv("WAYPOINT_FOLLOWUP", tc.followup)
				// autopilotEnv gives the session its own id; a background
				// session's hooks see none.
				if tc.followup == "" {
					t.Setenv("WAYPOINT_SESSION", tc.session)
				}
				c := &cli{dir: t.TempDir()}
				_ = c.updateState(func(s *State) { s.Unattended = map[string]time.Time{tc.session: guardT0} })
				if out := submit(c, tc.session, "...did you stop? What happened?"); out != "" {
					t.Fatalf("person's first prompt refused: %q", out)
				}
				var st burnState
				if err := readJSON(c.burnPath(tc.session), &st); err != nil || st.Guard == nil || !st.Guard.Person || !st.Guard.AutoAt.IsZero() {
					t.Fatalf("person's first prompt counted as automation: %+v (%v)", st.Guard, err)
				}
				if _, ok := c.loadState().Unattended[tc.session]; ok {
					t.Fatal("person's first prompt kept the Unattended mark")
				}
			})
		}
	})

	t.Run("headless runner job never lets prompts lift a stop", func(t *testing.T) {
		t.Setenv("WAYPOINT_UNATTENDED", "1")
		t.Setenv("WAYPOINT_RUNNER_JOB", "1")
		c := &cli{dir: t.TempDir()}
		c.withBurnState("s-job", func(st *burnState) bool {
			st.Guard = &guardLocal{Stopped: "hours", AutoAt: guardT0.Add(-20 * time.Hour)}
			return true
		})
		if out := submit(c, "s-job", "continue"); !strings.Contains(out, "takes no prompts from automation") || c.guardStopped("s-job") != "hours" {
			t.Fatalf("runner job prompt lifted stop: %q, stopped %q", out, c.guardStopped("s-job"))
		}
	})

	t.Run("resubmitting launch prompt never lifts a stop", func(t *testing.T) {
		t.Setenv("WAYPOINT_UNATTENDED", "1")
		t.Setenv("WAYPOINT_FOLLOWUP", "42")
		launchPrompt := "Review the last agent's work"
		t.Setenv("WAYPOINT_START_PROMPT_SUM", promptSum(launchPrompt))
		c := &cli{dir: t.TempDir()}
		c.withBurnState("s-resub", func(st *burnState) bool {
			st.Guard = &guardLocal{Stopped: "hours", AutoAt: guardT0.Add(-20 * time.Hour)}
			return true
		})
		if out := submit(c, "s-resub", launchPrompt); !strings.Contains(out, "takes no prompts from automation") || c.guardStopped("s-resub") != "hours" {
			t.Fatalf("resubmitted launch prompt lifted stop: %q, stopped %q", out, c.guardStopped("s-resub"))
		}
	})

	t.Run("nested session inheriting start prompt sum stays guarded on turn 1", func(t *testing.T) {
		t.Setenv("WAYPOINT_UNATTENDED", "1")
		t.Setenv("WAYPOINT_FOLLOWUP", "42")
		t.Setenv("WAYPOINT_START_PROMPT_SUM", promptSum("parent prompt"))
		// The parent's commands carry its id (CLAUDE_ENV_FILE), and so does the child.
		t.Setenv("WAYPOINT_SESSION", "s-parent")
		c := &cli{dir: t.TempDir()}
		if out := submit(c, "s-child", "child automated prompt"); out != "" {
			t.Fatalf("nested turn 1 refused: %q", out)
		}
		var st burnState
		if err := readJSON(c.burnPath("s-child"), &st); err != nil || st.Guard == nil || st.Guard.Person || st.Guard.AutoAt.IsZero() {
			t.Fatalf("nested session turn 1 was counted as person: %+v (%v)", st.Guard, err)
		}
	})

	t.Run("runner inbox message cannot lift stop or disarm guard or mark person session unattended", func(t *testing.T) {
		t.Setenv("WAYPOINT_UNATTENDED", "1")
		t.Setenv("TMUX", "/tmp/tmux-1000/default,123,0")
		t.Setenv("TMUX_PANE", "%7")
		c := &cli{dir: t.TempDir()}

		// Stopped autopilot session: inbox news is refused and stop stands.
		c.withBurnState("s-inbox-stop", func(st *burnState) bool {
			st.Guard = &guardLocal{Stopped: "hours", AutoAt: guardT0.Add(-20 * time.Hour)}
			return true
		})
		news := "Waypoint, news: PR #721 checks failed."
		c.noteRunnerMessage("s-inbox-stop", news)
		if out := submit(c, "s-inbox-stop", news); !strings.Contains(out, "takes no prompts from automation") || !strings.Contains(out, "other words") || c.guardStopped("s-inbox-stop") != "hours" {
			t.Fatalf("inbox message lifted stop: %q, stopped %q", out, c.guardStopped("s-inbox-stop"))
		}

		// Running autopilot session: inbox news leaves Person=false and Unattended intact.
		c.withBurnState("s-inbox-run", func(st *burnState) bool {
			st.Guard = &guardLocal{AutoAt: guardT0.Add(-time.Hour)}
			return true
		})
		_ = c.updateState(func(s *State) { s.Unattended = map[string]time.Time{"s-inbox-run": guardT0} })
		c.noteRunnerMessage("s-inbox-run", news)
		if out := submit(c, "s-inbox-run", news); out != "" {
			t.Fatalf("inbox message on running session refused: %q", out)
		}
		var st burnState
		if err := readJSON(c.burnPath("s-inbox-run"), &st); err != nil || st.Guard.Person {
			t.Fatalf("inbox message marked automation session as person's: %+v (%v)", st.Guard, err)
		}
		if _, ok := c.loadState().Unattended["s-inbox-run"]; !ok {
			t.Fatal("inbox message cleared Unattended mark")
		}

		// Person's own session: inbox news does not mark it unattended.
		t.Setenv("WAYPOINT_UNATTENDED", "")
		c.noteRunnerMessage("s-person", news)
		if out := submit(c, "s-person", news); out != "" {
			t.Fatalf("inbox message on person's session refused: %q", out)
		}
		if _, ok := c.loadState().Unattended["s-person"]; ok {
			t.Fatal("inbox message marked person's session unattended")
		}
	})

	t.Run("scheduled CronCreate wakeup cannot lift stop or disarm guard", func(t *testing.T) {
		t.Setenv("WAYPOINT_UNATTENDED", "1")
		t.Setenv("TMUX", "/tmp/tmux-1000/default,123,0")
		t.Setenv("TMUX_PANE", "%7")
		c := &cli{dir: t.TempDir()}
		tr := filepath.Join(t.TempDir(), "t.jsonl")
		if err := os.WriteFile(tr, []byte(`{"type":"assistant","timestamp":"2026-11-15T09:00:00Z","message":{"id":"m1","model":"claude-sonnet-5-5","usage":{"input_tokens":100,"output_tokens":50}}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		c.withBurnState("s-cron", func(st *burnState) bool {
			st.Guard = &guardLocal{AutoAt: guardT0.Add(-time.Hour)}
			return true
		})
		_ = c.updateState(func(s *State) { s.Unattended = map[string]time.Time{"s-cron": guardT0} })

		cronPrompt := "zz-cron-fired reply ok"
		cronIn, _ := json.Marshal(map[string]any{
			"session_id":      "s-cron",
			"hook_event_name": "PostToolUse",
			"tool_name":       "CronCreate",
			"tool_input":      map[string]any{"cron": "*/5 * * * *", "prompt": cronPrompt, "recurring": true},
			"transcript_path": tr,
		})
		var burnOut bytes.Buffer
		hookClaudeBurn(c, bytes.NewReader(cronIn), &burnOut)

		// Cron firing on running automation session keeps Person=false and Unattended set.
		if out := submit(c, "s-cron", cronPrompt); out != "" {
			t.Fatalf("cron prompt on running session refused: %q", out)
		}
		var st burnState
		if err := readJSON(c.burnPath("s-cron"), &st); err != nil || st.Guard.Person {
			t.Fatalf("cron prompt turned automation session into person's: %+v (%v)", st.Guard, err)
		}
		if _, ok := c.loadState().Unattended["s-cron"]; !ok {
			t.Fatal("cron prompt cleared Unattended mark")
		}

		// Cron firing on stopped session is refused and stop stands.
		c.withBurnState("s-cron", func(st *burnState) bool {
			st.Guard.Stopped = "hours"
			st.Guard.AutoAt = guardT0.Add(-20 * time.Hour)
			return true
		})
		if out := submit(c, "s-cron", cronPrompt); !strings.Contains(out, "takes no prompts from automation") || c.guardStopped("s-cron") != "hours" {
			t.Fatalf("cron prompt lifted stop: %q, stopped %q", out, c.guardStopped("s-cron"))
		}
		// A person may have typed those words: the refusal says how to get
		// through, since the record stays (3081.3).
		if out := submit(c, "s-cron", cronPrompt); !strings.Contains(out, "put it in other words") {
			t.Fatalf("refusal of a prompt matching a scheduled one does not tell a person what to do: %q", out)
		}

		// A real typed question from a person still lifts the stop.
		if out := submit(c, "s-cron", "...did you stop? What happened?"); out != "" || c.guardStopped("s-cron") != "" {
			t.Fatalf("person's question refused after cron: %q, stopped %q", out, c.guardStopped("s-cron"))
		}
	})

	t.Run("one-shot cron consumed, CronDelete removes recurring, partial transcript still records cron, and fresh tmux child stays guarded", func(t *testing.T) {
		t.Setenv("WAYPOINT_UNATTENDED", "1")
		t.Setenv("TMUX", "/tmp/tmux-1000/default,123,0")
		t.Setenv("TMUX_PANE", "%7")
		c := &cli{dir: t.TempDir()}

		// Fresh child session spawned inside an autopilot tmux pane (it
		// inherits the parent's CLAUDE_CODE_SESSION_ID) stays guarded on Turn 1.
		t.Setenv("CLAUDE_CODE_SESSION_ID", "s-tmux-parent")
		if out := submit(c, "s-tmux-child", "automated child prompt"); out != "" {
			t.Fatalf("fresh tmux child refused: %q", out)
		}
		t.Setenv("CLAUDE_CODE_SESSION_ID", "")
		var childSt burnState
		if err := readJSON(c.burnPath("s-tmux-child"), &childSt); err != nil || childSt.Guard == nil || childSt.Guard.Person || childSt.Guard.AutoAt.IsZero() {
			t.Fatalf("fresh tmux child counted as person: %+v (%v)", childSt.Guard, err)
		}

		// Partial (unterminated) transcript: CronCreate is still recorded before st.Tree.behind.
		tr := filepath.Join(t.TempDir(), "partial.jsonl")
		if err := os.WriteFile(tr, []byte(`{"type":"assistant","timestamp":"2026-11-15T09:00:00Z"`), 0o600); err != nil {
			t.Fatal(err)
		}
		c.withBurnState("s-partial", func(st *burnState) bool {
			st.Guard = &guardLocal{Stopped: "hours", AutoAt: guardT0.Add(-20 * time.Hour)}
			return true
		})
		oneShotIn, _ := json.Marshal(map[string]any{
			"session_id":      "s-partial",
			"hook_event_name": "PostToolUse",
			"tool_name":       "CronCreate",
			"tool_input":      map[string]any{"cron": "3 6 5 12 *", "prompt": "continue", "recurring": false},
			"tool_response":   map[string]any{"id": "oneshot1", "recurring": false, "nextFireAt": guardT0.Add(time.Minute).UnixMilli()},
			"transcript_path": tr,
		})
		var burnOut bytes.Buffer
		hookClaudeBurn(c, bytes.NewReader(oneShotIn), &burnOut)
		// Before nextFireAt - cronFireSkew, a person typing "continue" is not matched and does not consume the pending wake-up (2895.1 / 2902.12).
		burnNow = func() time.Time { return guardT0.Add(time.Minute - cronFireSkew - time.Millisecond) }
		if out := submit(c, "s-partial", "continue"); out != "" || c.guardStopped("s-partial") != "" {
			t.Fatalf("person typing just before nextFireAt-skew was refused: %q, stopped %q", out, c.guardStopped("s-partial"))
		}
		// Re-stop the session and advance clock to nextFireAt - cronFireSkew: the one-shot matches, is refused,
		// and stays retained while stopped so a typed match in the skew window cannot consume it before the real wake-up (2902.8 / 2902.12).
		c.withBurnState("s-partial", func(st *burnState) bool {
			st.Guard.Stopped = "hours"
			st.Guard.AutoAt = guardT0.Add(-20 * time.Hour)
			return true
		})
		burnNow = func() time.Time { return guardT0.Add(time.Minute - cronFireSkew) }
		if out := submit(c, "s-partial", "continue"); !strings.Contains(out, "takes no prompts from automation") || c.guardStopped("s-partial") != "hours" {
			t.Fatalf("one-shot cron at nextFireAt-skew lifted stop: %q, stopped %q", out, c.guardStopped("s-partial"))
		}
		// Real wake-up at nextFireAt is still refused (not lifted by earlier typed match in skew window: 2902.8).
		burnNow = func() time.Time { return guardT0.Add(time.Minute) }
		if out := submit(c, "s-partial", "continue"); !strings.Contains(out, "takes no prompts from automation") || c.guardStopped("s-partial") != "hours" {
			t.Fatalf("real wake-up at nextFireAt lifted stop: %q, stopped %q", out, c.guardStopped("s-partial"))
		}
		// Person lifts the stop with another prompt; once running, matching "continue" consumes the one-shot (2902.12).
		if out := submit(c, "s-partial", "different person prompt"); out != "" || c.guardStopped("s-partial") != "" {
			t.Fatalf("person prompt did not lift stop: %q, stopped %q", out, c.guardStopped("s-partial"))
		}
		if out := submit(c, "s-partial", "continue"); out != "" {
			t.Fatalf("one-shot on running session refused: %q", out)
		}
		var partialSt burnState
		if err := readJSON(c.burnPath("s-partial"), &partialSt); err != nil || len(partialSt.Crons) != 0 {
			t.Fatalf("one-shot was not consumed after running delivery: crons=%+v err=%v", partialSt.Crons, err)
		}
		burnNow = func() time.Time { return guardT0 }

		// Without nextFireAt (2895.1 exact repro), a refused match on a stopped session does not delete the record so a subsequent wake-up cannot lift the stop;
		// after the stop is lifted by a person, delivering the prompt on the running session consumes it (2902.12).
		c.withBurnState("s-nofire", func(st *burnState) bool {
			st.Guard = &guardLocal{Stopped: "hours", AutoAt: guardT0.Add(-20 * time.Hour)}
			return true
		})
		noFireIn, _ := json.Marshal(map[string]any{
			"session_id":      "s-nofire",
			"hook_event_name": "PostToolUse",
			"tool_name":       "CronCreate",
			"tool_input":      map[string]any{"cron": "3 6 5 12 *", "prompt": "continue", "recurring": false},
			"tool_response":   map[string]any{"id": "oneshot2", "recurring": false},
			"transcript_path": tr,
		})
		hookClaudeBurn(c, bytes.NewReader(noFireIn), &burnOut)
		if out := submit(c, "s-nofire", "continue"); !strings.Contains(out, "takes no prompts from automation") || c.guardStopped("s-nofire") != "hours" {
			t.Fatalf("first submit on no-FireAt stopped session: %q, stopped %q", out, c.guardStopped("s-nofire"))
		}
		if out := submit(c, "s-nofire", "continue"); !strings.Contains(out, "takes no prompts from automation") || c.guardStopped("s-nofire") != "hours" {
			t.Fatalf("second submit (real wake-up) on no-FireAt stopped session lifted stop: %q, stopped %q", out, c.guardStopped("s-nofire"))
		}
		if out := submit(c, "s-nofire", "let's resume"); out != "" || c.guardStopped("s-nofire") != "" {
			t.Fatalf("person prompt did not lift stop on s-nofire: %q", out)
		}
		if out := submit(c, "s-nofire", "continue"); out != "" {
			t.Fatalf("no-FireAt one-shot on running session refused: %q", out)
		}
		var noFireSt burnState
		if err := readJSON(c.burnPath("s-nofire"), &noFireSt); err != nil || len(noFireSt.Crons) != 0 {
			t.Fatalf("retained no-FireAt one-shot was not consumed once running: crons=%+v err=%v", noFireSt.Crons, err)
		}

		// ScheduleWakeup with delaySeconds=7200 (clamped by Claude Code to 3600s) firing at 3600s must still be refused (2902.3 / 2903.3).
		c.withBurnState("s-clamp", func(st *burnState) bool {
			st.Guard = &guardLocal{Stopped: "hours", AutoAt: guardT0.Add(-20 * time.Hour)}
			return true
		})
		clampIn, _ := json.Marshal(map[string]any{
			"session_id":      "s-clamp",
			"hook_event_name": "PostToolUse",
			"tool_name":       "ScheduleWakeup",
			"tool_input":      map[string]any{"delaySeconds": 7200, "prompt": "check long job"},
			"transcript_path": tr,
		})
		hookClaudeBurn(c, bytes.NewReader(clampIn), &burnOut)
		burnNow = func() time.Time { return guardT0.Add(3600 * time.Second) }
		if out := submit(c, "s-clamp", "check long job"); !strings.Contains(out, "takes no prompts from automation") || c.guardStopped("s-clamp") != "hours" {
			t.Fatalf("clamped ScheduleWakeup firing at 3600s lifted stop: %q, stopped %q", out, c.guardStopped("s-clamp"))
		}
		burnNow = func() time.Time { return guardT0 }

		// Recurring cron removed by CronDelete no longer blocks a person typing the same text.
		c.withBurnState("s-del", func(st *burnState) bool {
			st.Guard = &guardLocal{Stopped: "hours", AutoAt: guardT0.Add(-20 * time.Hour)}
			return true
		})
		recIn, _ := json.Marshal(map[string]any{
			"session_id":      "s-del",
			"hook_event_name": "PostToolUse",
			"tool_name":       "CronCreate",
			"tool_input":      map[string]any{"cron": "*/5 * * * *", "prompt": "status check"},
			"tool_response":   map[string]any{"id": "rec42", "recurring": true},
			"transcript_path": tr,
		})
		hookClaudeBurn(c, bytes.NewReader(recIn), &burnOut)
		delIn, _ := json.Marshal(map[string]any{
			"session_id":      "s-del",
			"hook_event_name": "PostToolUse",
			"tool_name":       "CronDelete",
			"tool_input":      map[string]any{"id": "rec42"},
			"transcript_path": tr,
		})
		hookClaudeBurn(c, bytes.NewReader(delIn), &burnOut)
		if out := submit(c, "s-del", "status check"); out != "" || c.guardStopped("s-del") != "" {
			t.Fatalf("person typing after CronDelete was refused: %q, stopped %q", out, c.guardStopped("s-del"))
		}
	})

	t.Run("cron and automated runner message re-arm limits after person typed once", func(t *testing.T) {
		t.Setenv("WAYPOINT_UNATTENDED", "1")
		c := &cli{dir: t.TempDir()}

		// Autopilot session without TMUX, wrapped prompt matches too.
		c.withBurnState("s-rearm", func(st *burnState) bool {
			st.Guard = &guardLocal{AutoAt: guardT0.Add(-time.Hour), Person: true, PersonAt: guardT0.Add(-5 * time.Minute)}
			return true
		})
		// Automated runner message restores Person=false and re-arms AutoAt.
		news := "Waypoint's babysitter: checks failed on o/r#7."
		c.noteRunnerMessage("s-rearm", news)
		if out := submit(c, "s-rearm", wrapPaste(news)); out != "" {
			t.Fatalf("automated runner message refused: %q", out)
		}
		var st burnState
		if err := readJSON(c.burnPath("s-rearm"), &st); err != nil || st.Guard.Person || !st.Guard.AutoAt.Equal(guardT0) {
			t.Fatalf("automated runner message did not re-arm guard: %+v (%v)", st.Guard, err)
		}

		// Person types again (Person=true), then ScheduleWakeup fires -> clears Person and re-arms AutoAt.
		if out := submit(c, "s-rearm", "what's the status?"); out != "" {
			t.Fatalf("person prompt refused: %q", out)
		}
		// ScheduleWakeup with empty transcript_path is still recorded (2888.9) and malformed tool_input is ignored (2888.14 / 2902.15).
		var burnOut bytes.Buffer
		badIn := []byte(`{"session_id":"s-rearm","hook_event_name":"PostToolUse","tool_name":"ScheduleWakeup","tool_input":"not-an-object","transcript_path":""}`)
		hookClaudeBurn(c, bytes.NewReader(badIn), &burnOut)
		var badSt burnState
		if err := readJSON(c.burnPath("s-rearm"), &badSt); err != nil || len(badSt.Crons) != 0 {
			t.Fatalf("malformed tool_input recorded cron: crons=%+v err=%v", badSt.Crons, err)
		}
		wakeIn, _ := json.Marshal(map[string]any{
			"session_id":      "s-rearm",
			"hook_event_name": "PostToolUse",
			"tool_name":       "ScheduleWakeup",
			"tool_input":      map[string]any{"delaySeconds": 60, "prompt": "check CI again"},
			"transcript_path": "",
		})
		hookClaudeBurn(c, bytes.NewReader(wakeIn), &burnOut)
		burnNow = func() time.Time { return guardT0.Add(time.Minute) }
		if out := submit(c, "s-rearm", "check CI again"); out != "" {
			t.Fatalf("wakeup on running session refused: %q", out)
		}
		burnNow = func() time.Time { return guardT0 }
		var afterWake burnState
		if err := readJSON(c.burnPath("s-rearm"), &afterWake); err != nil || afterWake.Guard.Person || afterWake.Guard.AutoAt.IsZero() {
			t.Fatalf("wakeup did not clear Person and re-arm AutoAt: %+v (%v)", afterWake.Guard, err)
		}
	})

	t.Run("first burn hook CronCreate does not count pre-existing spend as ModelCost delta", func(t *testing.T) {
		t.Setenv("WAYPOINT_UNATTENDED", "1")
		c := &cli{dir: t.TempDir()}
		c.saveGuard(json.RawMessage(`{"policy":{"churn_usd":20,"session_usd":60,"hours":12,"idle_hours":8,"model_usd":3,"models":["claude-sonnet-5-5"],"burst_usd":60,"pace":true}}`))
		tr := filepath.Join(t.TempDir(), "preexisting.jsonl")
		// Pre-existing expensive opus spend (~$15 output at $25/MTok).
		if err := os.WriteFile(tr, []byte(`{"type":"assistant","timestamp":"2026-11-15T09:00:00Z","message":{"id":"m1","model":"claude-opus-5-5","usage":{"input_tokens":1000,"output_tokens":600000}}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cronIn, _ := json.Marshal(map[string]any{
			"session_id":      "s-model",
			"hook_event_name": "PostToolUse",
			"tool_name":       "CronCreate",
			"tool_input":      map[string]any{"cron": "*/5 * * * *", "prompt": "poll"},
			"tool_response":   map[string]any{"id": "c1", "recurring": false},
			"transcript_path": tr,
		})
		var burnOut bytes.Buffer
		hookClaudeBurn(c, bytes.NewReader(cronIn), &burnOut)
		if strings.Contains(burnOut.String(), "Quota guard") || c.guardStopped("s-model") != "" {
			t.Fatalf("first burn hook CronCreate falsely stopped on pre-existing spend: %q, stopped %q", burnOut.String(), c.guardStopped("s-model"))
		}
		var st burnState
		if err := readJSON(c.burnPath("s-model"), &st); err != nil || st.Guard == nil || st.Guard.ModelCost != 0 || len(st.Crons) != 1 || st.Crons[0].Recurring {
			t.Fatalf("unexpected state after first CronCreate: guard=%+v crons=%+v err=%v", st.Guard, st.Crons, err)
		}
	})

	t.Run("person message relayed via Waypoint lifts idle stop and resets PersonAt", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		c.withBurnState("s-idle", func(st *burnState) bool {
			st.Guard = &guardLocal{Stopped: "idle", Person: true, PersonAt: guardT0.Add(-10 * time.Hour), PersonCost: 0}
			return true
		})
		// FromPerson messages are not recorded in State.Posted by execMessage.
		if out := submit(c, "s-idle", "Waypoint: your request was answered: yes, go ahead"); out != "" || c.guardStopped("s-idle") != "" {
			t.Fatalf("relayed person decision refused or stop stayed: %q, stopped %q", out, c.guardStopped("s-idle"))
		}
		var st burnState
		if err := readJSON(c.burnPath("s-idle"), &st); err != nil || !st.Guard.PersonAt.Equal(guardT0) {
			t.Fatalf("relayed person decision did not reset PersonAt: %+v (%v)", st.Guard, err)
		}
	})

	t.Run("lock failure paths in guardUserPrompt and takeRunnerMessage", func(t *testing.T) {
		// Hold the lock changeState takes (state.lock; a fresh one is never
		// taken over), so the busy-lock path really runs (3081.5).
		c := &cli{dir: t.TempDir()}
		news := "automated notice"
		if err := c.noteRunnerMessage("s-lock", news); err != nil {
			t.Fatal(err)
		}
		oldWait := stateLockWait
		stateLockWait = 50 * time.Millisecond
		t.Cleanup(func() { stateLockWait = oldWait })
		oldBurnWait := quotaStateLockWait
		quotaStateLockWait = 50 * time.Millisecond
		t.Cleanup(func() { quotaStateLockWait = oldBurnWait })
		stateLock := filepath.Join(c.dir, "state.lock")
		if err := os.WriteFile(stateLock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if c.updateState(func(*State) {}) == nil {
			t.Fatal("state.lock held, yet updateState took it")
		}
		// Nothing can be noted behind the busy lock, and the runner is told (3081.1).
		if err := c.noteRunnerMessage("s-lock-note", news); err == nil {
			t.Fatal("noteRunnerMessage reported success behind a held state lock")
		}
		// The hook matches the record without waiting out the lock (3081.2)...
		start := time.Now()
		if !c.takeRunnerMessage("s-lock", news) {
			t.Fatal("takeRunnerMessage failed open when state.lock could not be acquired")
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("takeRunnerMessage held up the prompt %v behind a busy lock", d)
		}
		// ...and counts it used up: the same words again are a person's (c8273).
		if c.takeRunnerMessage("s-lock", news) {
			t.Fatal("a runner message matched twice behind a busy lock")
		}
		if files, _ := c.pendingPostedTaken(); len(files) != 1 {
			t.Fatalf("pending taken files = %v, want one", files)
		}
		// The next holder of the lock uses the record up and clears the file.
		_ = os.Remove(stateLock)
		if err := c.noteRunnerMessage("s-other", "other news"); err != nil {
			t.Fatal(err)
		}
		if list := c.loadState().Posted["s-lock"]; len(list) != 0 {
			t.Fatalf("matched record left after the lock freed: %+v", list)
		}
		if files, _ := c.pendingPostedTaken(); len(files) != 0 {
			t.Fatalf("pending taken files left after the lock holder applied them: %v", files)
		}
		// With the lock free, the record is used up at once.
		if err := c.noteRunnerMessage("s-lock2", news); err != nil {
			t.Fatal(err)
		}
		if !c.takeRunnerMessage("s-lock2", news) || len(c.loadState().Posted["s-lock2"]) != 0 {
			t.Fatalf("takeRunnerMessage left its record: %+v", c.loadState().Posted["s-lock2"])
		}
		// Through the hook: news on a stopped session is refused behind a busy
		// state lock too, and the stop stands.
		c.withBurnState("s-lock3", func(st *burnState) bool {
			st.Guard = &guardLocal{Stopped: "hours", AutoAt: guardT0.Add(-20 * time.Hour)}
			return true
		})
		if err := c.noteRunnerMessage("s-lock3", news); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stateLock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if out := submit(c, "s-lock3", news); !strings.Contains(out, "takes no prompts from automation") || c.guardStopped("s-lock3") != "hours" {
			t.Fatalf("news behind a busy state lock lifted the stop: %q, stopped %q", out, c.guardStopped("s-lock3"))
		}
		_ = os.Remove(stateLock)

		c2 := &cli{dir: t.TempDir()}
		_ = c2.updateState(func(s *State) { s.Unattended = map[string]time.Time{"s-burnlock": guardT0} })
		burnLock := c2.burnPath("s-burnlock") + ".lock"
		if err := os.MkdirAll(burnLock, 0o700); err != nil {
			t.Fatal(err)
		}
		// Plain person session clears Unattended even if burn lock fails.
		if out := submit(c2, "s-burnlock", "my prompt"); out != "" {
			t.Fatalf("person prompt refused on burn lock error: %q", out)
		}
		if _, ok := c2.loadState().Unattended["s-burnlock"]; ok {
			t.Fatal("plain person prompt did not clear Unattended on burn lock error")
		}
		// A fresh nested session preserves Unattended when burn lock fails
		// (a session a person already typed in would not: their prompt,
		// deferred past the lock, counts).
		t.Setenv("WAYPOINT_UNATTENDED", "1")
		t.Setenv("WAYPOINT_SESSION", "s-parent")
		_ = c2.updateState(func(s *State) { s.Unattended = map[string]time.Time{"s-burnlock2": guardT0} })
		if err := os.MkdirAll(c2.burnPath("s-burnlock2")+".lock", 0o700); err != nil {
			t.Fatal(err)
		}
		if out := submit(c2, "s-burnlock2", "prompt while locked"); out != "" {
			t.Fatalf("unattended prompt refused on burn lock error: %q", out)
		}
		if _, ok := c2.loadState().Unattended["s-burnlock2"]; !ok {
			t.Fatal("unattended prompt cleared Unattended when burn lock failed")
		}
		// A person's first prompt into a fresh autopilot session is theirs
		// behind a held burn lock too (3081.4).
		t.Setenv("WAYPOINT_SESSION", "")
		_ = c2.updateState(func(s *State) { s.Unattended = map[string]time.Time{"s-burnlock3": guardT0} })
		if err := os.MkdirAll(c2.burnPath("s-burnlock3")+".lock", 0o700); err != nil {
			t.Fatal(err)
		}
		if out := submit(c2, "s-burnlock3", "what are you doing?"); out != "" {
			t.Fatalf("person's first prompt refused on burn lock error: %q", out)
		}
		if _, ok := c2.loadState().Unattended["s-burnlock3"]; ok {
			t.Fatal("person's first prompt behind a held burn lock kept the Unattended mark")
		}

		// Stopped session with held burn lock still refuses definite automation (startSum & due cron)
		// while still allowing a person typing a different prompt (2902.4).
		c3 := &cli{dir: t.TempDir()}
		c3.withBurnState("s-stop-lock", func(st *burnState) bool {
			st.Guard = &guardLocal{Stopped: "hours", AutoAt: guardT0.Add(-20 * time.Hour)}
			st.Crons = []guardCron{{ID: "c-lock", Sum: promptSum("scheduled ping"), At: guardT0, Recurring: true}}
			return true
		})
		stopLock := c3.burnPath("s-stop-lock") + ".lock"
		_ = os.Remove(stopLock)
		if err := os.MkdirAll(stopLock, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(startPromptSumEnv, promptSum("launch prompt"))
		if out := submit(c3, "s-stop-lock", "launch prompt"); !strings.Contains(out, "takes no prompts from automation") {
			t.Fatalf("resubmitted start prompt not refused on stopped session with held burn lock: %q", out)
		}
		if out := submit(c3, "s-stop-lock", "scheduled ping"); !strings.Contains(out, "takes no prompts from automation") {
			t.Fatalf("scheduled cron not refused on stopped session with held burn lock: %q", out)
		}
		if out := c3.guardPrompt("s-stop-lock", true); !strings.Contains(out, "takes no prompts from automation") {
			t.Fatalf("autopilot prompt not refused on stopped session with held burn lock: %q", out)
		}
		if out := submit(c3, "s-stop-lock", "person asking what happened"); out != "" {
			t.Fatalf("person prompt refused on stopped session with held burn lock: %q", out)
		}
		// The person's prompt, deferred past the lock, has lifted the stop for
		// the Stop hook and the next automation prompt (c8273).
		if rule := c3.guardStopped("s-stop-lock"); rule != "" {
			t.Fatalf("person prompt behind a held burn lock left the stop standing: %q", rule)
		}
		if out := submit(c3, "s-stop-lock", "launch prompt"); out != "" {
			t.Fatalf("start prompt refused after a person's deferred prompt lifted the stop: %q", out)
		}
		// The next lock holder writes the deferred outcomes and clears them.
		_ = os.Remove(stopLock)
		c3.withBurnState("s-stop-lock", func(*burnState) bool { return false })
		var st burnState
		if err := readJSON(c3.burnPath("s-stop-lock"), &st); err != nil || st.Guard == nil || st.Guard.Stopped != "" || st.Guard.Person {
			t.Fatalf("deferred prompts not applied in order (person, then automation): %+v (%v)", st.Guard, err)
		}
		if files, _ := pendingGuardPrompts(c3.burnPath("s-stop-lock")); len(files) != 0 {
			t.Fatalf("deferred prompt files left after the lock holder applied them: %v", files)
		}
	})

	t.Run("lock timeout uses up a delivered one-shot cron (c8273)", func(t *testing.T) {
		oldBurnWait := quotaStateLockWait
		quotaStateLockWait = 50 * time.Millisecond
		t.Cleanup(func() { quotaStateLockWait = oldBurnWait })
		c := &cli{dir: t.TempDir()}
		wake := "wake up and check CI"
		c.withBurnState("s-oneshot", func(st *burnState) bool {
			st.Guard = &guardLocal{AutoAt: guardT0.Add(-time.Hour)}
			st.Crons = []guardCron{{ID: "c1", Sum: promptSum(wake), At: guardT0.Add(-time.Minute)}}
			return true
		})
		_ = c.updateState(func(s *State) { s.Unattended = map[string]time.Time{"s-oneshot": guardT0} })
		lock := c.burnPath("s-oneshot") + ".lock"
		if err := os.MkdirAll(lock, 0o700); err != nil {
			t.Fatal(err)
		}
		if out := submit(c, "s-oneshot", wake); out != "" {
			t.Fatalf("due one-shot refused behind a held burn lock: %q", out)
		}
		if _, ok := c.loadState().Unattended["s-oneshot"]; !ok {
			t.Fatal("due one-shot behind a held burn lock was taken for a person's prompt")
		}
		if st, _ := c.readBurnSnapshot("s-oneshot", nil, nil); len(st.Crons) != 0 {
			t.Fatalf("delivered one-shot still pending in the snapshot: %+v", st.Crons)
		}
		// The same text again is a person typing: the one-shot was used up.
		if out := submit(c, "s-oneshot", wake); out != "" {
			t.Fatalf("person retyping a delivered one-shot's text refused: %q", out)
		}
		if _, ok := c.loadState().Unattended["s-oneshot"]; ok {
			t.Fatal("person retyping a delivered one-shot's text was taken for automation")
		}
		_ = os.Remove(lock)
		c.withBurnState("s-oneshot", func(*burnState) bool { return false })
		var st burnState
		if err := readJSON(c.burnPath("s-oneshot"), &st); err != nil || len(st.Crons) != 0 || st.Guard == nil || !st.Guard.Person {
			t.Fatalf("deferred one-shot use and person prompt not written: crons=%+v guard=%+v (%v)", st.Crons, st.Guard, err)
		}
	})

	t.Run("deferred prompts keep submission order across equal or regressed timestamps", func(t *testing.T) {
		for i := 0; i < 20; i++ {
			c := &cli{dir: t.TempDir()}
			sess := "s-order-" + strconv.Itoa(i)
			c.withBurnState(sess, func(st *burnState) bool {
				st.Guard = &guardLocal{Stopped: "hours", AutoAt: guardT0.Add(-20 * time.Hour)}
				return true
			})
			// Person lifts the stop, then automation resumes on the same timestamp
			// (or even a slightly earlier timestamp after a clock step back, or in a
			// fresh hook subprocess whose in-process sequence starts back at 0).
			c.deferGuardPrompt(sess, guardDeferred{At: guardT0, ByAuto: false, Apply: true})
			secondAt := guardT0
			if i%2 == 1 {
				secondAt = guardT0.Add(-time.Second)
			}
			if i%3 == 0 {
				guardDeferredSeq.Store(0)
			}
			c.deferGuardPrompt(sess, guardDeferred{At: secondAt, ByAuto: true, Apply: true})
			c.withBurnState(sess, func(*burnState) bool { return false })
			var st burnState
			if err := readJSON(c.burnPath(sess), &st); err != nil || st.Guard == nil || st.Guard.Stopped != "" || st.Guard.Person {
				t.Fatalf("iter %d: deferred prompts applied out of order: %+v (%v)", i, st.Guard, err)
			}
		}
	})

	t.Run("cron pruning age boundary, far-future one-shot retention, and 64-entry cap", func(t *testing.T) {
		// pruneGuardCrons keeps at exact cronMaxAge, drops past cronMaxAge, and retains far-future FireAt (2902.9 / 2902.12).
		crons := []guardCron{
			{ID: "exact", Sum: "a", At: guardT0.Add(-cronMaxAge), Recurring: true},
			{ID: "expired", Sum: "b", At: guardT0.Add(-cronMaxAge - time.Second), Recurring: true},
			{ID: "future", Sum: "c", At: guardT0.Add(-cronMaxAge - 2*24*time.Hour), FireAt: guardT0.Add(4 * 24 * time.Hour)},
		}
		got := pruneGuardCrons(crons, guardT0)
		if len(got) != 2 || got[0].ID != "exact" || got[1].ID != "future" {
			t.Fatalf("pruneGuardCrons = %+v, want [exact future]", got)
		}
		// Far-future one-shot is finally pruned once now > FireAt + cronMaxAge.
		if got2 := pruneGuardCrons(got[1:], guardT0.Add(4*24*time.Hour+cronMaxAge+time.Second)); len(got2) != 0 {
			t.Fatalf("far-future one-shot not pruned after FireAt+cronMaxAge: %+v", got2)
		}

		// guardNoteScheduledTool caps st.Crons at maxGuardCrons (64), keeping the newest (2902.12).
		st := &burnState{}
		for i := 0; i < maxGuardCrons+6; i++ {
			ti, _ := json.Marshal(map[string]any{"prompt": "p-" + strconv.Itoa(i), "recurring": true})
			tr, _ := json.Marshal(map[string]any{"id": "id-" + strconv.Itoa(i), "recurring": true})
			guardNoteScheduledTool(&hookEventInput{ToolName: "CronCreate", ToolInput: ti, ToolResponse: tr}, st, guardT0)
		}
		if len(st.Crons) != maxGuardCrons {
			t.Fatalf("len(st.Crons) = %d, want %d", len(st.Crons), maxGuardCrons)
		}
		if st.Crons[0].ID != "id-6" || st.Crons[maxGuardCrons-1].ID != "id-"+strconv.Itoa(maxGuardCrons+5) {
			t.Fatalf("st.Crons kept [%s .. %s], want [id-6 .. id-%d]", st.Crons[0].ID, st.Crons[maxGuardCrons-1].ID, maxGuardCrons+5)
		}
	})
}
