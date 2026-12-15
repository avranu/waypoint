package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func calmSample() loadSample {
	return loadSample{CPUs: 8, Load1: 2, CPUSome: 5, MemSome: 0, IOFull: 0, MemFree: 0.6, Busy: 2, Own: 1, measured: true}
}

func TestClassifyLoad(t *testing.T) {
	for _, c := range []struct {
		name  string
		edit  func(*loadSample)
		level string
		why   string
	}{
		{"calm", func(*loadSample) {}, levelCalm, "load 0.2 per CPU"},
		{"load", func(s *loadSample) { s.Load1 = 14 }, levelBusy, "load 1.8 per CPU"},
		{"cpu pressure", func(s *loadSample) { s.CPUSome = 30 }, levelBusy, "waited for a CPU 30%"},
		{"worst busy wins", func(s *loadSample) { s.Load1, s.CPUSome = 12.5, 45 }, levelBusy, "CPU 45%"},
		{"overloaded beats busy", func(s *loadSample) { s.Load1, s.MemFree = 14, 0.05 }, levelOverloaded, "5% of memory free"},
		{"disk", func(s *loadSample) { s.IOFull = 25 }, levelOverloaded, "disk 25%"},
		{"unknown pressure is skipped", func(s *loadSample) { s.CPUSome, s.MemSome, s.IOFull, s.MemFree = -1, -1, -1, -1 }, levelCalm, "load"},
	} {
		s := calmSample()
		c.edit(&s)
		level, why := classify(s)
		if level != c.level || !strings.Contains(why, c.why) {
			t.Errorf("%s: %s (%s), want %s (%s)", c.name, level, why, c.level, c.why)
		}
	}
}

func TestGovernorGrowsSlowlyHoldsWhenBusyAndDropsToOne(t *testing.T) {
	g := newGovernor(4, nil)
	now := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	step := func(d time.Duration, s loadSample, heavy int) string {
		now = now.Add(d)
		return g.observe(s, now, heavy)
	}
	if line := step(0, calmSample(), 0); !strings.Contains(line, "calm") {
		t.Errorf("first look logs %q", line)
	}
	if g.limit != 1 || !slices.Equal(g.lanes(0, 0, 0), []string{laneHeavy, laneLight, laneRequest}) {
		t.Fatalf("starts at limit %d, lanes %v", g.limit, g.lanes(0, 0, 0))
	}
	step(10*time.Minute, calmSample(), 0)
	if g.limit != 1 {
		t.Fatalf("grew to %d with nothing running", g.limit)
	}
	g.heavyStarted(now)
	if l := g.lanes(1, 0, 0); !slices.Equal(l, []string{laneLight, laneRequest}) {
		t.Fatalf("full heavy lane: lanes %v", l)
	}
	step(time.Minute, calmSample(), 1)
	if g.limit != 1 {
		t.Fatalf("grew a minute after a start")
	}
	if line := step(90*time.Second, calmSample(), 1); g.limit != 2 || !strings.Contains(line, "up to 2 heavy jobs") {
		t.Fatalf("limit %d after calm minutes (%q)", g.limit, line)
	}
	step(time.Minute, calmSample(), 2)
	if g.limit != 2 {
		t.Fatalf("grew again within a minute")
	}
	step(time.Minute, calmSample(), 2)
	if g.limit != 3 {
		t.Fatalf("limit %d, want 3", g.limit)
	}
	busy := calmSample()
	busy.Load1 = 14
	if line := step(15*time.Second, busy, 2); g.limit != 2 || !strings.Contains(line, "busy") {
		t.Fatalf("busy: limit %d (%q), want what runs (2)", g.limit, line)
	}
	if l := g.lanes(2, 1, 0); !slices.Equal(l, []string{laneLight, laneRequest}) {
		t.Fatalf("busy lanes %v", l)
	}
	over := calmSample()
	over.MemFree = 0.05
	if line := step(15*time.Second, over, 2); g.limit != 1 || !strings.Contains(line, "one heavy job at a time") {
		t.Fatalf("overloaded: limit %d (%q)", g.limit, line)
	}
	if l := g.lanes(1, 0, 0); !slices.Equal(l, []string{laneRequest}) {
		t.Fatalf("overloaded on memory with a job running: lanes %v", l)
	}
	if l := g.lanes(1, 0, requestSlots); len(l) != 0 {
		t.Fatalf("overloaded, request slots full: lanes %v", l)
	}
	if l := g.lanes(0, 0, 1); !slices.Equal(l, []string{laneHeavy, laneRequest}) {
		t.Fatalf("overloaded (memory short) with only a request's job running: lanes %v", l)
	}
	step(15*time.Second, calmSample(), 1)
	step(growAfter, calmSample(), 1)
	if g.limit != 2 {
		t.Fatalf("after overload, limit %d", g.limit)
	}
	if l := g.lanes(2, 2, 0); !slices.Equal(l, []string{laneLight, laneRequest}) {
		t.Fatalf("at the heavy limit: lanes %v", l)
	}
	if l := g.lanes(2, lightSlots, requestSlots); len(l) != 0 {
		t.Fatalf("at the heavy limit, light and request slots full: lanes %v", l)
	}
}

func TestGovernorWithoutMeasuresTakesMaxJobs(t *testing.T) {
	g := newGovernor(3, nil)
	g.observe(loadSample{}, time.Now(), 0)
	if l := g.lanes(2, 0, 0); !slices.Equal(l, []string{laneHeavy, laneLight, laneRequest}) {
		t.Fatalf("unmeasured lanes %v", l)
	}
	if r := g.report(time.Now(), 2, 0, 0); r["limit"] != 3 || r["level"] != "" {
		t.Fatalf("report %v", r)
	}
}

func TestLoadProfileLearnsBusyHours(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load-profile.json")
	p := loadLoadProfile(path)
	loc := time.UTC
	at := time.Date(2026, 11, 2, 4, 0, 0, 0, loc)
	for i := range 240 {
		p.add(at.Add(time.Duration(i)*15*time.Second), loadSample{CPUs: 8, Busy: 9, Own: 2, measured: true})
	}
	p.add(at.Add(time.Hour), loadSample{CPUs: 8, Busy: 1, Own: 0, measured: true})
	q := loadLoadProfile(path)
	if b := q.Week[weekHour(at)]; b.N != 1 || b.Busy != 7 {
		t.Fatalf("saved week hour %+v, want 7 busy CPUs", b)
	}
	g := newGovernor(6, q)
	now := at.AddDate(0, 0, 7).Add(-30 * time.Minute)
	busy := calmSample()
	busy.Load1 = 14
	g.observe(busy, now, 0)
	if g.heavyLimit() != 1 {
		t.Fatalf("before a usually busy hour: heavy limit %d", g.heavyLimit())
	}
	if r := g.report(now, 0, 0, 0); !strings.Contains(r["reason"].(string), "usually uses") {
		t.Errorf("report doesn't say why: %v", r)
	}
	if v, ok := q.predict(at.AddDate(0, 0, 1)); !ok || v != 7 {
		t.Errorf("Tuesday 04:00 predicted %v %v", v, ok)
	}
	hours := q.busyHours(at.Add(-2*time.Hour), 8)
	if len(hours) != 1 || !hours[0].Equal(at) {
		t.Errorf("busy hours %v, want 04:00", hours)
	}
	if got := hourRanges([]time.Time{at, at.Add(time.Hour), at.Add(9 * time.Hour)}, loc); got != "04:00-06:00, 13:00-14:00" {
		t.Errorf("hourRanges = %q", got)
	}
	r := loadLoadProfile("")
	r.add(at, loadSample{CPUs: 8, Busy: 8, measured: true})
	r.add(at.Add(time.Hour), loadSample{CPUs: 8, Busy: 8, measured: true})
	if r.Week[weekHour(at)].N != 0 {
		t.Errorf("learnt an hour from one look")
	}
}

func TestSlotsWithoutAGovernor(t *testing.T) {
	p := &runnerProc{opts: runnerOpts{MaxJobs: 1}, jobs: map[int64]*activeJob{}}
	if l, free := p.slotsNow(); !slices.Equal(l, []string{laneHeavy, laneLight, laneRequest, laneAgent, laneMessage, laneGateway}) || free != 1+lightSlots+requestSlots+core.DefaultMaxAgents+messageSlots+gatewaySlots {
		t.Fatalf("idle: lanes %v, free %d", l, free)
	}
	p.jobs[1] = &activeJob{id: 1, lane: laneHeavy}
	if l, free := p.slotsNow(); !slices.Equal(l, []string{laneLight, laneRequest, laneAgent, laneMessage, laneGateway}) || free != lightSlots+requestSlots+core.DefaultMaxAgents+messageSlots+gatewaySlots {
		t.Fatalf("busy with a heavy job: lanes %v, free %d", l, free)
	}
	p.jobs[2] = &activeJob{id: 2, lane: laneRequest}
	p.jobs[3] = &activeJob{id: 3, lane: laneRequest}
	if l, free := p.slotsNow(); !slices.Equal(l, []string{laneLight, laneAgent, laneMessage, laneGateway}) || free != lightSlots+core.DefaultMaxAgents+messageSlots+gatewaySlots {
		t.Fatalf("request lane full: lanes %v, free %d", l, free)
	}
	for i := range int64(lightSlots) {
		p.jobs[20+i] = &activeJob{id: 20 + i, lane: laneLight}
	}
	for i := range int64(messageSlots) {
		p.jobs[10+i] = &activeJob{id: 10 + i, lane: laneMessage}
	}
	if l, free := p.slotsNow(); !slices.Equal(l, []string{laneAgent, laneGateway}) || free != core.DefaultMaxAgents+gatewaySlots {
		t.Fatalf("message lane full: lanes %v, free %d", l, free)
	}
	for i := range int64(gatewaySlots) {
		p.jobs[30+i] = &activeJob{id: 30 + i, lane: laneGateway}
	}
	for i := range int64(core.DefaultMaxAgents) {
		p.jobs[50+i] = &activeJob{id: 50 + i, lane: laneAgent}
	}
	if l, free := p.slotsNow(); len(l) != 0 || free != 0 {
		t.Fatalf("full: lanes %v, free %d", l, free)
	}
}

// An overloaded machine running audits and approved commands still types a
// review's /compact at once (WP-886): it waited 38 minutes behind two hung
// audits in the light lane.
func TestMessagesNeverWaitForTheGovernor(t *testing.T) {
	p := &runnerProc{opts: runnerOpts{MaxJobs: 3}, jobs: map[int64]*activeJob{}, gov: newGovernor(3, nil)}
	p.gov.level = levelOverloaded
	p.jobs[1] = &activeJob{id: 1, lane: laneLight}
	p.jobs[2] = &activeJob{id: 2, lane: laneLight}
	p.jobs[3] = &activeJob{id: 3, lane: laneRequest}
	p.jobs[4] = &activeJob{id: 4, lane: laneRequest}
	p.jobs[5] = &activeJob{id: 5, lane: laneMessage}
	p.jobs[1].lane, p.jobs[2].lane = laneHeavy, laneHeavy
	p.jobs[6] = &activeJob{id: 6, lane: laneLight}
	p.jobs[7] = &activeJob{id: 7, lane: laneLight}
	p.jobs[8] = &activeJob{id: 8, lane: laneLight}
	if l, free := p.slotsNow(); !slices.Equal(l, []string{laneAgent, laneMessage, laneGateway}) || free != core.DefaultMaxAgents+messageSlots-1+gatewaySlots {
		t.Fatalf("overloaded, every other lane full: lanes %v, free %d", l, free)
	}
}

// Two audits through the gateway held a --max-jobs 3 runner's light lane
// for hours while the machine sat calm and more audits queued (WP-1064):
// they wait on the gateway, not the machine, so they have a lane of their
// own that neither the light lane's jobs nor the governor hold.
func TestGatewayAuditsNeverWaitForTheGovernor(t *testing.T) {
	p := &runnerProc{opts: runnerOpts{MaxJobs: 3}, jobs: map[int64]*activeJob{}, gov: newGovernor(3, nil)}
	p.gov.level = levelOverloaded
	p.jobs[1] = &activeJob{id: 1, lane: laneLight}
	p.jobs[2] = &activeJob{id: 2, lane: laneLight}
	p.jobs[3] = &activeJob{id: 3, lane: laneGateway}
	p.jobs[4] = &activeJob{id: 4, lane: laneGateway}
	p.jobs[5] = &activeJob{id: 5, lane: laneLight}
	l, free := p.slotsNow()
	if !slices.Contains(l, laneGateway) || slices.Contains(l, laneLight) {
		t.Fatalf("overloaded, light lane full: lanes %v", l)
	}
	if free != 3+core.DefaultMaxAgents+requestSlots+messageSlots+gatewaySlots-2 {
		t.Fatalf("free %d", free)
	}
	if h, li, _, _, gw := p.running(); h != 0 || li != 3 || gw != 2 {
		t.Fatalf("running heavy %d, light %d, gateway %d", h, li, gw)
	}
}

// Audit 4380.26: saturating all 16 gateway lane slots must leave heavy, light,
// agent, request, and message lanes completely unstarved.
func TestSaturatedGatewayLaneDoesNotStarveOtherLanes(t *testing.T) {
	p := &runnerProc{opts: runnerOpts{MaxJobs: 3}, jobs: map[int64]*activeJob{}, gov: newGovernor(3, nil)}
	p.gov.observe(calmSample(), time.Now(), 0)
	for i := range int64(gatewaySlots) {
		p.jobs[100+i] = &activeJob{id: 100 + i, lane: laneGateway}
	}
	lanes, free := p.slotsNow()
	if slices.Contains(lanes, laneGateway) {
		t.Fatalf("saturated gateway lane still advertised: %v", lanes)
	}
	for _, want := range []string{laneHeavy, laneLight, laneRequest, laneAgent, laneMessage} {
		if !slices.Contains(lanes, want) {
			t.Errorf("lane %s starved when gateway lane is full (%d): lanes=%v", want, gatewaySlots, lanes)
		}
	}
	wantFree := 3 + lightSlots + requestSlots + core.DefaultMaxAgents + messageSlots
	if free != wantFree {
		t.Fatalf("free = %d, want %d", free, wantFree)
	}
}

func TestLanesMatchTheServer(t *testing.T) {
	if !slices.Contains(runnerFeatureList(), core.FeatureAgentLane) || !slices.Contains(runnerFeatureList(), core.FeatureLightLane) {
		t.Error("the runner doesn't say it has the agent lane and the light lane")
	}
	if jobLane("agent") != core.LaneHeavy {
		t.Errorf("an agent job's lane without the agent lane is %s", jobLane("agent"))
	}
	for _, k := range []string{"command", "apply", "agent", "review", "session", "autopilot", "message", "audit", "sandbox_drill"} {
		if jobLane(k) != core.JobLane(k) {
			t.Errorf("lane of %s: runner %s, server %s", k, jobLane(k), core.JobLane(k))
		}
	}
	if maxRunnerJobs != core.MaxRunnerJobs || laneHeavy != core.LaneHeavy || laneLight != core.LaneLight || laneRequest != core.LaneRequest || requestSlots != core.RequestLaneSlots ||
		laneMessage != core.LaneMessage || messageSlots != core.MessageLaneSlots || laneGateway != core.LaneGateway || gatewaySlots != core.GatewayLaneSlots || laneAgent != core.LaneAgent || lightSlots != core.LightLaneSlots {
		t.Error("runner constants differ from core")
	}
}

// Audits wait on a model: they have their own slots beside the builds
// (WP-761, WP-1943), whatever the load level or --max-jobs.
func TestLightLaneIsIndependentOfHeavyJobs(t *testing.T) {
	g := newGovernor(6, nil)
	g.observe(calmSample(), time.Now(), 0)
	if g.heavyLimit() != 1 {
		t.Fatalf("limit %d", g.heavyLimit())
	}
	if l := g.lanes(1, 2, 0); !slices.Equal(l, []string{laneLight, laneRequest}) {
		t.Fatalf("two audits and a build: lanes %v", l)
	}
	if l := g.lanes(0, lightSlots, 0); !slices.Equal(l, []string{laneHeavy, laneRequest}) {
		t.Fatalf("a full light lane: lanes %v", l)
	}
	one := newGovernor(1, nil)
	one.observe(calmSample(), time.Now(), 0)
	if l := one.lanes(1, 0, 0); !slices.Equal(l, []string{laneLight, laneRequest}) {
		t.Fatalf("--max-jobs 1, a heavy job: lanes %v", l)
	}
	if l := one.lanes(0, 1, 0); !slices.Equal(l, []string{laneHeavy, laneLight, laneRequest}) {
		t.Fatalf("--max-jobs 1, an audit: lanes %v", l)
	}
}

// An overloaded machine running one build still takes audits up to the light
// lane's ceiling, and one running an audit still takes its one build.
func TestOverloadedMachineStillTakesAudits(t *testing.T) {
	g := newGovernor(3, nil)
	over := calmSample()
	over.Load1, over.CPUSome = 40, 80
	g.observe(over, time.Now(), 1)
	if g.level != levelOverloaded {
		t.Fatalf("level %q", g.level)
	}
	for light := range lightSlots {
		if l := g.lanes(1, light, 0); !slices.Equal(l, []string{laneLight, laneRequest}) {
			t.Fatalf("overloaded, a build and %d audits: lanes %v", light, l)
		}
	}
	if l := g.lanes(1, lightSlots, 0); slices.Contains(l, laneLight) {
		t.Fatalf("a fourth audit is offered: lanes %v", l)
	}
	if l := g.lanes(0, 2, 0); !slices.Equal(l, []string{laneHeavy, laneLight, laneRequest}) {
		t.Fatalf("overloaded, audits and no build: lanes %v", l)
	}
	if l := g.lanes(1, 0, 0); slices.Contains(l, laneHeavy) {
		t.Fatalf("overloaded, a second build is offered: lanes %v", l)
	}
}

func TestMemoryShortStopsLightJobsAndSaysWhy(t *testing.T) {
	p := agentProc(3, 3)
	mem := calmSample()
	mem.MemSome = 3
	p.gov.observe(mem, time.Now(), 0)
	l, _ := p.slotsNow()
	if slices.Contains(l, laneLight) || !slices.Contains(l, laneHeavy) {
		t.Fatalf("memory short: lanes %v", l)
	}
	r := map[string]any{}
	p.addLightReport(r, 0)
	if why, _ := r["light_stopped"].(string); !strings.Contains(why, "memory") || r["max_light"] != lightSlots {
		t.Errorf("report %v", r)
	}
	p.gov.observe(calmSample(), time.Now(), 0)
	r = map[string]any{}
	p.addLightReport(r, 0)
	if l, _ := p.slotsNow(); !slices.Contains(l, laneLight) || r["light_stopped"] != nil {
		t.Errorf("memory back: lanes %v, report %v", l, r)
	}
}

func TestNoGovernorHeavyAtMaxLeavesLight(t *testing.T) {
	p := &runnerProc{opts: runnerOpts{MaxJobs: 2}, jobs: map[int64]*activeJob{}}
	p.jobs[1] = &activeJob{id: 1, lane: laneHeavy}
	p.jobs[2] = &activeJob{id: 2, lane: laneHeavy}
	l, _ := p.slotsNow()
	if slices.Contains(l, laneHeavy) || !slices.Contains(l, laneLight) {
		t.Fatalf("heavy at --max-jobs: lanes %v", l)
	}
}

// The usual load caps heavy jobs only while the machine isn't calm now
// (WP-1618, WP-ADR149).
func TestProfileCapGivesWayToACalmMachine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load-profile.json")
	p := loadLoadProfile(path)
	at := time.Date(2026, 11, 2, 4, 0, 0, 0, time.UTC)
	for i := range 240 {
		p.add(at.Add(time.Duration(i)*15*time.Second), loadSample{CPUs: 8, Busy: 9, Own: 2, measured: true})
	}
	p.add(at.Add(time.Hour), loadSample{CPUs: 8, Busy: 1, Own: 0, measured: true})
	now := at.AddDate(0, 0, 7).Add(30 * time.Minute)

	g := newGovernor(4, loadLoadProfile(path))
	g.observe(calmSample(), now, 0)
	g.heavyStarted(now)
	for range 3 {
		now = now.Add(growAfter)
		g.observe(calmSample(), now, g.limit)
	}
	if g.limit < 2 || g.heavyLimit() != g.limit || g.capped != 0 || g.capWhy != "" {
		t.Fatalf("calm in a usually busy hour: limit %d, heavy limit %d, capped %d (%q)", g.limit, g.heavyLimit(), g.capped, g.capWhy)
	}
	if r := g.report(now, 1, 0, 0); r["busy_at"] == nil {
		t.Errorf("the report dropped the usually busy hours: %v", r)
	}
	if why, _ := g.report(now, 1, 0, 0)["reason"].(string); !strings.Contains(why, "usually uses") || !strings.Contains(why, "calm") {
		t.Errorf("the report doesn't say the usual limit gave way: %q", why)
	}

	b := newGovernor(4, loadLoadProfile(path))
	b.limit = 3
	busy := calmSample()
	busy.Load1 = 14
	b.observe(busy, now, 3)
	if b.limit != 3 || b.heavyLimit() != 1 || !strings.Contains(b.capWhy, "usually uses") {
		t.Fatalf("busy in a usually busy hour: limit %d, heavy limit %d, why %q", b.limit, b.heavyLimit(), b.capWhy)
	}
}

// Audit 1413.5: one calm sample doesn't lift the profile's limit. The
// machine has to stay calm for growAfter, so samples that go back and forth
// in a usually busy hour leave the limit where it was.
func TestProfileCapNeedsLastingCalm(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load-profile.json")
	p := loadLoadProfile(path)
	at := time.Date(2026, 11, 2, 4, 0, 0, 0, time.UTC)
	for i := range 240 {
		p.add(at.Add(time.Duration(i)*15*time.Second), loadSample{CPUs: 8, Busy: 9, Own: 2, measured: true})
	}
	p.add(at.Add(time.Hour), loadSample{CPUs: 8, Busy: 1, Own: 0, measured: true})
	now := at.AddDate(0, 0, 7).Add(10 * time.Minute)
	g := newGovernor(4, loadLoadProfile(path))
	g.limit = 3
	busy := calmSample()
	busy.Load1 = 14
	for i := range 20 {
		s := calmSample()
		if i%2 == 1 {
			s = busy
		}
		g.observe(s, now, 1)
		if g.capped != 1 || g.heavyLimit() != 1 {
			t.Fatalf("sample %d: capped %d, heavy limit %d, want 1", i, g.capped, g.heavyLimit())
		}
		now = now.Add(15 * time.Second)
	}
	for range int(growAfter/(15*time.Second)) + 1 {
		g.observe(calmSample(), now, 1)
		now = now.Add(15 * time.Second)
	}
	if g.capped != 0 || g.calmOver == "" {
		t.Errorf("after lasting calm: capped %d, calmOver %q", g.capped, g.calmOver)
	}
}

// Short memory is all that stops the light lane, so where it can't be
// measured the lane takes no more than --max-jobs (audit #2019.1).
func TestLightCeilingWhereMemoryCannotBeMeasured(t *testing.T) {
	old := newLoadMeterFn
	t.Cleanup(func() { newLoadMeterFn = old })
	for _, tc := range []struct {
		name          string
		sample        loadSample
		maxJobs, want int
	}{
		{"unmeasured, one job", loadSample{}, 1, 1},
		{"unmeasured, two jobs", loadSample{}, 2, 2},
		{"unmeasured, many jobs", loadSample{}, 8, lightSlots},
		{"load but no memory", loadSample{CPUs: 8, MemSome: -1, MemFree: -1, measured: true}, 1, 1},
		{"measured", calmSample(), 1, lightSlots},
	} {
		newLoadMeterFn = func() loadMeter { return fixedMeter(tc.sample) }
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		t.Setenv("WAYPOINT_RUNNER_CACHE", t.TempDir())
		p := &runnerProc{c: &cli{out: &strings.Builder{}, err: &strings.Builder{}}, opts: runnerOpts{Name: "n", MaxJobs: tc.maxJobs}, jobs: map[int64]*activeJob{}, freed: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(t.Context())
		p.watchLoad(ctx)
		cancel()
		for i := range int64(tc.want) {
			if l, _ := p.slotsNow(); !slices.Contains(l, laneLight) {
				t.Errorf("%s: %d audits running: lanes %v, want the light lane", tc.name, i, l)
			}
			p.mu.Lock()
			p.jobs[i+1] = &activeJob{id: i + 1, lane: laneLight}
			p.mu.Unlock()
		}
		if l, _ := p.slotsNow(); slices.Contains(l, laneLight) {
			t.Errorf("%s: more than %d audits offered: lanes %v", tc.name, tc.want, l)
		}
		r := map[string]any{}
		p.addLightReport(r, tc.want)
		if r["max_light"] != tc.want {
			t.Errorf("%s: report %v, want max_light %d", tc.name, r, tc.want)
		}
	}
}

func TestOverloadLineSaysWhenMemoryStopsAudits(t *testing.T) {
	cpu := calmSample()
	cpu.CPUSome = 80
	if line := newGovernor(3, nil).observe(cpu, time.Now(), 1); !strings.Contains(line, "audits, reviews and a request's commands still run") {
		t.Errorf("overloaded on CPU: %q", line)
	}
	mem := calmSample()
	mem.MemFree = 0.05
	if line := newGovernor(3, nil).observe(mem, time.Now(), 1); !strings.Contains(line, "no more audits or reviews while memory is short") || strings.Contains(line, "audits, reviews and") {
		t.Errorf("overloaded on memory: %q", line)
	}
}

func TestDrainingRunnerReportsDrainingForInPoll(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/runner/poll" {
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"server_version":"v0.99.0"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c := &cli{out: &strings.Builder{}, err: &strings.Builder{}, cfg: Config{Server: srv.URL, Token: "tok"}}
	p := &runnerProc{
		c:             c,
		id:            1,
		opts:          runnerOpts{Name: "runner1", MaxJobs: 3, PollWait: 0},
		jobs:          map[int64]*activeJob{},
		freed:         make(chan struct{}, 1),
		draining:      true,
		updatedTo:     "v0.99.0",
		serverVersion: "v0.99.0",
	}
	if _, err := p.poll(t.Context(), 0, []string{}); err != nil {
		t.Fatalf("poll: %v", err)
	}
	cp, _ := gotBody["capacity"].(map[string]any)
	if cp == nil || cp["draining_for"] != "v0.99.0" {
		t.Fatalf("expected capacity.draining_for=v0.99.0 in poll body, got %+v", gotBody["capacity"])
	}
}

func TestDrainingRunnerFallsBackWhenServerRejectsDrainingFor(t *testing.T) {
	// Simulate an older/rolled-back server that decodes RunnerPoll with
	// DisallowUnknownFields() and does not yet know capacity.draining_for.
	type legacyCapacity struct {
		Heavy int `json:"heavy"`
	}
	type legacyPoll struct {
		Runner   int64           `json:"runner"`
		Running  []int64         `json:"running"`
		Free     int             `json:"free"`
		Lanes    []string        `json:"lanes"`
		Wait     float64         `json:"wait"`
		Capacity *legacyCapacity `json:"capacity"`
	}
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/runner/poll" {
			http.NotFound(w, r)
			return
		}
		calls++
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		var req legacyPoll
		if err := dec.Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"server_version":"v0.98.0"}`))
	}))
	defer srv.Close()
	c := &cli{out: &strings.Builder{}, err: &strings.Builder{}, cfg: Config{Server: srv.URL, Token: "tok"}}
	p := &runnerProc{
		c:             c,
		id:            1,
		opts:          runnerOpts{Name: "runner1", MaxJobs: 3, PollWait: 0},
		jobs:          map[int64]*activeJob{},
		freed:         make(chan struct{}, 1),
		draining:      true,
		updatedTo:     "v0.99.0",
		serverVersion: "v0.98.0",
	}
	if _, err := p.poll(t.Context(), 0, []string{}); err != nil {
		t.Fatalf("first poll against legacy server must fall back without error, got: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected initial poll + fallback retry (2 calls), got %d", calls)
	}
	if _, err := p.poll(t.Context(), 0, []string{}); err != nil {
		t.Fatalf("second poll against same legacy server: %v", err)
	}
	if calls != 3 {
		t.Fatalf("second poll should remember server lacks draining_for (3 total calls), got %d", calls)
	}
}

// WP-2154: when the server responds with hold_drain=true, a runner past
// runnerDrainAfter stays active (lanes open, not draining) until the server
// grants drain permission, then transitions to draining.
func TestRunnerStaggersDrainWhenServerHoldsDrain(t *testing.T) {
	setVersion(t, "v1.1.0")
	hold := true
	var gotWantDrain []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/runner/poll" {
			http.NotFound(w, r)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		wd, _ := req["want_drain"].(bool)
		gotWantDrain = append(gotWantDrain, wd)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"server_version": "v1.2.0", "hold_drain": hold})
	}))
	defer srv.Close()

	var log strings.Builder
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	c := &cli{out: &log, err: &log, cfg: Config{Server: srv.URL, Token: "tok"}}
	p := &runnerProc{
		c:             c,
		id:            2,
		opts:          runnerOpts{Name: "runner2", MaxJobs: 3, PollWait: 0},
		jobs:          map[int64]*activeJob{1: {id: 1, lane: laneHeavy}},
		freed:         make(chan struct{}, 1),
		updatedTo:     "v1.2.0",
		updatedAt:     now.Add(-runnerDrainAfter - time.Minute),
		serverVersion: "v1.2.0",
		now:           func() time.Time { return now },
	}
	// Before asking the server, drainDue waits for a grant.
	if p.drainDue() {
		t.Fatal("registered runner should ask server before closing lanes")
	}
	// First poll: server holds drain -> runner stays active with lanes open.
	if _, err := p.poll(t.Context(), 2, []string{laneHeavy}); err != nil {
		t.Fatalf("poll while held: %v", err)
	}
	if p.drainDue() || p.draining {
		t.Fatal("runner must not drain while server holds drain")
	}
	if lanes, free := p.lanesNow(); len(lanes) == 0 || free == 0 {
		t.Fatalf("held runner must keep lanes open: %v %d", lanes, free)
	}
	if !strings.Contains(log.String(), "Another runner is draining for wp v1.2.0") {
		t.Errorf("expected hold log, got:\n%s", log.String())
	}

	// Second poll: peer finished -> server stops holding drain -> runner drains.
	hold = false
	if _, err := p.poll(t.Context(), 2, []string{laneHeavy}); err != nil {
		t.Fatalf("poll when granted: %v", err)
	}
	if !p.drainDue() {
		t.Fatal("runner must enter draining once server grants permission")
	}
	if len(gotWantDrain) != 2 || !gotWantDrain[0] || !gotWantDrain[1] {
		t.Fatalf("want_drain flags = %v, want [true true]", gotWantDrain)
	}
}

// WP-2154: talking to an older server that knows capacity.draining_for but
// rejects want_drain with 400 falls back cleanly to standalone draining.
func TestRunnerWantDrainFallsBackOnLegacyServer(t *testing.T) {
	setVersion(t, "v1.1.0")
	type v167Poll struct {
		Runner   int64          `json:"runner"`
		Running  []int64        `json:"running"`
		Free     int            `json:"free"`
		Lanes    []string       `json:"lanes"`
		Wait     float64        `json:"wait"`
		Capacity map[string]any `json:"capacity"`
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/runner/poll" {
			http.NotFound(w, r)
			return
		}
		calls++
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		var req v167Poll
		if err := dec.Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"server_version":"v1.2.0"}`))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	c := &cli{out: &strings.Builder{}, err: &strings.Builder{}, cfg: Config{Server: srv.URL, Token: "tok"}}
	p := &runnerProc{
		c:             c,
		id:            2,
		opts:          runnerOpts{Name: "runner2", MaxJobs: 3, PollWait: 0},
		jobs:          map[int64]*activeJob{1: {id: 1, lane: laneHeavy}},
		freed:         make(chan struct{}, 1),
		updatedTo:     "v1.2.0",
		updatedAt:     now.Add(-runnerDrainAfter - time.Minute),
		serverVersion: "v1.2.0",
		now:           func() time.Time { return now },
	}
	if _, err := p.poll(t.Context(), 2, []string{laneHeavy}); err != nil {
		t.Fatalf("poll against legacy server must fall back: %v", err)
	}
	if calls != 2 || !p.noWantDrain || !p.drainDue() {
		t.Fatalf("calls=%d noWantDrain=%v drainDue=%v", calls, p.noWantDrain, p.drainDue())
	}

	// Unrelated 400 (still fails after stripping want_drain) must NOT disable
	// want_drain or grant drain permission.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"invalid clis"}`, http.StatusBadRequest)
	}))
	defer badSrv.Close()
	p2 := &runnerProc{
		c:             &cli{out: &strings.Builder{}, err: &strings.Builder{}, cfg: Config{Server: badSrv.URL, Token: "tok"}},
		id:            2,
		opts:          runnerOpts{Name: "runner2", MaxJobs: 3, PollWait: 0},
		jobs:          map[int64]*activeJob{1: {id: 1, lane: laneHeavy}},
		freed:         make(chan struct{}, 1),
		updatedTo:     "v1.2.0",
		updatedAt:     now.Add(-runnerDrainAfter - time.Minute),
		serverVersion: "v1.2.0",
		now:           func() time.Time { return now },
	}
	if _, err := p2.poll(t.Context(), 2, []string{laneHeavy}); err == nil {
		t.Fatal("unrelated 400 must still return error")
	}
	if p2.noWantDrain || p2.drainGranted || p2.drainDue() {
		t.Fatalf("unrelated 400 must not disable drain coordination: noWantDrain=%v drainGranted=%v", p2.noWantDrain, p2.drainGranted)
	}
}
