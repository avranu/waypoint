package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDecideWarm(t *testing.T) {
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for name, c := range map[string]struct {
		f      warmFacts
		action string
		why    string
	}{
		"background task":                 {warmFacts{WarmSince: ago(time.Hour), Pending: "a background task"}, warmPinged, "waiting on a background task"},
		"paused":                          {warmFacts{WarmSince: ago(time.Hour), Pending: "a background task", ContextTokens: 300_000, Paused: true}, warmCool, "its person paused agents"},
		"babysits":                        {warmFacts{WarmSince: ago(time.Hour), Babysits: 2}, warmPinged, "waiting on 2 babysat pull requests"},
		"work too long":                   {warmFacts{WarmSince: ago(3 * time.Hour), Pending: "a background task"}, warmCool, "waited over 3 hours on a background task"},
		"work too long and big":           {warmFacts{WarmSince: ago(3 * time.Hour), Babysits: 1, ContextTokens: 250_000}, warmCompacting, "waited over 3 hours on a babysat pull request"},
		"requests, active":                {warmFacts{WarmSince: ago(time.Hour), Pending: "requests", Requests: 1, PersonActive: true}, warmPinged, "an open request while its person is active"},
		"requests, away":                  {warmFacts{WarmSince: ago(time.Hour), Pending: "requests", Requests: 2}, warmCool, "2 open requests, and its person is away"},
		"requests, away, big":             {warmFacts{WarmSince: ago(time.Hour), Requests: 1, ContextTokens: 300_000}, warmCompacting, "an open request, and its person is away"},
		"requests too long":               {warmFacts{WarmSince: ago(8 * time.Hour), Requests: 1, PersonActive: true}, warmCool, "an open request, unanswered for over 8 hours"},
		"chat":                            {warmFacts{WarmSince: ago(time.Hour), Finished: true, TypedLast: true, PersonActive: true}, warmPinged, "its person was working with it and is active"},
		"chat, big":                       {warmFacts{WarmSince: ago(3 * time.Hour), Finished: true, TypedLast: true, PersonActive: true, ContextTokens: 400_000}, warmCool, "its person hasn't come back to it in 2 hours"},
		"chat, away":                      {warmFacts{WarmSince: ago(time.Hour), Finished: true, TypedLast: true}, warmCool, "finished, nothing waits on it"},
		"autopilot's prompt":              {warmFacts{WarmSince: ago(time.Hour), Finished: true, PersonActive: true}, warmCool, "finished, nothing waits on it"},
		"task session":                    {warmFacts{WarmSince: ago(time.Hour), Kind: SessionTask, Finished: true, TypedLast: true, PersonActive: true}, warmCool, "finished, nothing waits on it"},
		"unknown":                         {warmFacts{WarmSince: ago(time.Hour), Pending: "?", ContextTokens: 500_000}, warmCool, "nothing it waits on is known"},
		"said it can be cleared":          {warmFacts{WarmSince: ago(time.Hour), Babysits: 1, ContextTokens: 300_000, Clearable: true}, warmCool, "it said it can be cleared"},
		"compact instead":                 {warmFacts{WarmSince: ago(time.Hour), Pending: "a background task", CompactInstead: true}, warmCompacting, "waiting on a background task; compacted instead of a ping, as its person asks"},
		"over the limit":                  {warmFacts{WarmSince: ago(time.Hour), Pending: "a background task", ContextTokens: 210_000}, warmCompacting, "waiting on a background task; compacted instead of a ping, its context being over the 200k limit"},
		"over the kit's limit":            {warmFacts{WarmSince: ago(time.Hour), Babysits: 1, ContextTokens: 160_000, Limit: 150_000, CompactInstead: true}, warmCompacting, "waiting on a babysat pull request; compacted instead of a ping, its context being over the 150k limit"},
		"compact instead, cools":          {warmFacts{WarmSince: ago(3 * time.Hour), Pending: "a background task", CompactInstead: true}, warmCool, "waited over 3 hours on a background task"},
		"second ping":                     {warmFacts{WarmSince: ago(2 * time.Hour), Pending: "a background task", Pings: 1, ContextTokens: 80_000}, warmCompacting, "waiting on a background task; compacted instead of a second ping"},
		"second ping, too small":          {warmFacts{WarmSince: ago(2 * time.Hour), Pending: "a background task", Pings: 1, ContextTokens: 20_000}, warmCool, "waiting on a background task; too small to compact (20k)"},
		"too big to ping":                 {warmFacts{WarmSince: ago(time.Hour), Requests: 1, PersonActive: true, ContextTokens: 101_292}, warmCompacting, "an open request while its person is active; compacted instead of a ping, its context being over 100k"},
		"chat, second ping":               {warmFacts{WarmSince: ago(time.Hour + 55*time.Minute), Finished: true, TypedLast: true, PersonActive: true, Pings: 1}, warmCompacting, "its person was working with it and is active; compacted instead of a second ping"},
		"autopilot, small, working":       {warmFacts{WarmSince: ago(time.Hour), Pending: "a background task", ContextTokens: 30_000, Unattended: true}, warmPinged, "waiting on a background task"},
		"autopilot, 40k exact":            {warmFacts{WarmSince: ago(time.Hour), Pending: "a background task", ContextTokens: 40_000, Unattended: true}, warmCompacting, "waiting on a background task; compacted instead of a ping, its context being over 40k"},
		"autopilot, 50k defers to weigh":  {warmFacts{WarmSince: ago(time.Hour), Pending: "a background task", ContextTokens: 50_000, Unattended: true}, warmCompacting, "waiting on a background task; compacted instead of a ping, its context being over 40k"},
		"autopilot, working":              {warmFacts{WarmSince: ago(time.Hour), Babysits: 1, ContextTokens: 60_000, Unattended: true}, warmCompacting, "waiting on a babysat pull request; compacted instead of a ping, its context being over 40k"},
		"autopilot, second ping":          {warmFacts{WarmSince: ago(2 * time.Hour), Pending: "a background task", ContextTokens: 70_000, Pings: 1, Unattended: true}, warmCompacting, "waiting on a background task; compacted instead of a second ping"},
		"autopilot, second small":         {warmFacts{WarmSince: ago(2 * time.Hour), Pending: "a background task", ContextTokens: 30_000, Pings: 1, Unattended: true}, warmCool, "waiting on a background task; too small to compact (30k)"},
		"autopilot, finished babysit":     {warmFacts{WarmSince: ago(time.Hour), Finished: true, Babysits: 1, ContextTokens: 30_000, Unattended: true}, warmCool, "autopilot finished its task"},
		"autopilot, finished stale pend":  {warmFacts{WarmSince: ago(time.Hour), Finished: true, Pending: "a background task", ContextTokens: 30_000, Unattended: true}, warmCool, "autopilot finished its task"},
		"autopilot, task done babysit":    {warmFacts{WarmSince: ago(time.Hour), TaskDone: true, Babysits: 1, ContextTokens: 30_000, Unattended: true}, warmCool, "autopilot finished its task"},
		"autopilot, task done pending":    {warmFacts{WarmSince: ago(time.Hour), TaskDone: true, Pending: "a background task", ContextTokens: 30_000, Unattended: true}, warmCool, "autopilot finished its task"},
		"clearable unmerged babysit":      {warmFacts{WarmSince: ago(time.Hour), Finished: true, Babysits: 1, ContextTokens: 30_000, Clearable: true, Unmerged: true}, warmCool, "it said it can be cleared"},
		"clearable unmerged big":          {warmFacts{WarmSince: ago(time.Hour), Finished: true, Babysits: 1, ContextTokens: 120_000, Clearable: true, Unmerged: true}, warmCompacting, "it said it can be cleared; its task isn't merged yet, so compacted before its cache cools"},
		"pending review, clearable cools": {warmFacts{WarmSince: ago(time.Hour), Finished: true, ContextTokens: 30_000, Unattended: true, Clearable: true, PendingReview: true}, warmCool, "it said it can be cleared"},
		"pending review, unknown ctx":     {warmFacts{WarmSince: ago(time.Hour), Finished: true, ContextTokens: 0, Unattended: true, PendingReview: true}, warmCool, "waiting on an adversarial review; context size unknown"},
		"pending review, 39999":           {warmFacts{WarmSince: ago(time.Hour), Finished: true, ContextTokens: 39_999, Unattended: true, PendingReview: true}, warmCompacting, "waiting on an adversarial review; compacted instead of a ping"},
		"pending review, 40k":             {warmFacts{WarmSince: ago(time.Hour), Finished: true, ContextTokens: 40_000, Unattended: true, PendingReview: true}, warmCompacting, "waiting on an adversarial review; compacted instead of a ping"},
		"pending review, 40001":           {warmFacts{WarmSince: ago(time.Hour), Finished: true, ContextTokens: 40_001, Unattended: true, PendingReview: true}, warmCompacting, "waiting on an adversarial review; compacted instead of a ping"},
		"pending review, 70k unattended":  {warmFacts{WarmSince: ago(time.Hour), Finished: true, ContextTokens: 70_000, Unattended: true, PendingReview: true}, warmCompacting, "waiting on an adversarial review; compacted instead of a ping"},
		"pending review, 70k attended":    {warmFacts{WarmSince: ago(time.Hour), Finished: true, ContextTokens: 70_000, PendingReview: true}, warmCompacting, "waiting on an adversarial review; compacted instead of a ping"},
		"pending review, 40k attended":    {warmFacts{WarmSince: ago(time.Hour), Finished: true, ContextTokens: 40_000, PendingReview: true}, warmCompacting, "waiting on an adversarial review; compacted instead of a ping"},
		"pending review, 40k 2nd":         {warmFacts{WarmSince: ago(2 * time.Hour), Finished: true, ContextTokens: 40_000, Unattended: true, Pings: 1, PendingReview: true}, warmCool, "waiting on an adversarial review; too small to compact (40k)"},
		"pending review, 150k":            {warmFacts{WarmSince: ago(time.Hour), Finished: true, ContextTokens: 150_000, Unattended: true, PendingReview: true}, warmCompacting, "waiting on an adversarial review; compacted instead of a ping"},
		"pending review, past 3h cap":     {warmFacts{WarmSince: ago(3*time.Hour + time.Minute), Finished: true, ContextTokens: 40_000, Unattended: true, PendingReview: true}, warmCool, "waited over 3 hours on an adversarial review"},
		"autopilot, requests":             {warmFacts{WarmSince: ago(time.Hour), Pending: "requests", Requests: 1, PersonActive: true, ContextTokens: 300_000, Unattended: true}, warmCool, "autopilot runs it, and no work of its own is running"},
		"autopilot, finished, typed":      {warmFacts{WarmSince: ago(time.Hour), Finished: true, TypedLast: true, PersonActive: true, Unattended: true}, warmCool, "autopilot runs it, and no work of its own is running"},
		"unmerged":                        {warmFacts{WarmSince: ago(time.Hour), Finished: true, ContextTokens: 120_000, Unattended: true, Clearable: true, Unmerged: true}, warmCompacting, "it said it can be cleared; its task isn't merged yet, so compacted before its cache cools"},
		"unmerged, clearable small":       {warmFacts{WarmSince: ago(time.Hour), Finished: true, ContextTokens: 59_000, Clearable: true, Unmerged: true}, warmCool, "it said it can be cleared"},
		"unmerged, unattended":            {warmFacts{WarmSince: ago(time.Hour), Finished: true, ContextTokens: 120_000, Unattended: true, Unmerged: true}, warmCompacting, "autopilot runs it, and no work of its own is running; its task isn't merged yet, so compacted before its cache cools"},
		"unmerged, unattended small":      {warmFacts{WarmSince: ago(time.Hour), Finished: true, ContextTokens: 59_000, Unattended: true, Unmerged: true}, warmCool, "autopilot runs it, and no work of its own is running"},
		"unmerged, work too long":         {warmFacts{WarmSince: ago(3 * time.Hour), Babysits: 1, ContextTokens: 120_000, Unmerged: true}, warmCompacting, "waited over 3 hours on a babysat pull request; its task isn't merged yet, so compacted before its cache cools"},
		"unmerged, small":                 {warmFacts{WarmSince: ago(time.Hour), Finished: true, ContextTokens: 59_000, Unmerged: true}, warmCool, "finished, nothing waits on it"},
		"unmerged, working":               {warmFacts{WarmSince: ago(time.Hour), Pending: "a background task", ContextTokens: 30_000, Unattended: true, Unmerged: true}, warmPinged, "waiting on a background task"},
		"unmerged, asking":                {warmFacts{WarmSince: ago(10 * time.Minute), Finished: true, ContextTokens: 30_000, Requests: 1, PersonActive: true, Unmerged: true}, warmPinged, "an open request while its person is active"},
		"unmerged, chat":                  {warmFacts{WarmSince: ago(10 * time.Minute), Finished: true, Kind: SessionYours, TypedLast: true, ContextTokens: 30_000, PersonActive: true, Unmerged: true}, warmPinged, "its person was working with it and is active"},
		"unmerged, asking away":           {warmFacts{WarmSince: ago(10 * time.Minute), Finished: true, ContextTokens: 120_000, Requests: 1, Unmerged: true}, warmCompacting, "an open request, and its person is away; its task isn't merged yet, so compacted before its cache cools"},
		"unmerged, paused":                {warmFacts{WarmSince: ago(time.Hour), ContextTokens: 120_000, Paused: true, Unmerged: true}, warmCool, "its person paused agents"},
		"merged, clearable":               {warmFacts{WarmSince: ago(time.Hour), ContextTokens: 120_000, Clearable: true}, warmCool, "it said it can be cleared"},
		"merged, unattended":              {warmFacts{WarmSince: ago(time.Hour), ContextTokens: 120_000, Unattended: true}, warmCool, "autopilot runs it, and no work of its own is running"},
		"unmerged, left alone":            {warmFacts{WarmSince: ago(time.Hour), ContextTokens: 120_000, LeftAlone: true, Unmerged: true}, warmCool, "its person stopped Waypoint in it (/wp stop)"},
	} {
		c.f.Now = now
		got := decideWarm(c.f)
		if got.Action != c.action || got.Why != c.why {
			t.Errorf("%s: %+v, want %s %q", name, got, c.action, c.why)
		}
		if want, ok := unmergedClass[name]; ok && got.Class != want {
			t.Errorf("%s: class %q, want %q", name, got.Class, want)
		}
	}
}

var unmergedClass = map[string]string{
	"unmerged":                    warmClassUnmerged,
	"unmerged, clearable small":   warmClassClearable,
	"unmerged, unattended":        warmClassUnmerged,
	"unmerged, unattended small":  warmClassUnattended,
	"unmerged, work too long":     warmClassUnmerged,
	"unmerged, small":             warmClassFinished,
	"unmerged, asking away":       warmClassUnmerged,
	"pending review, unknown ctx": warmClassReview,
	"pending review, past 3h cap": warmClassWorkCap,
}

// warmEnv: the agent's session stopped with a background task running, on a
// 1h cache, its runner on m1 online.
func warmEnv(t *testing.T) *bsEnv {
	be := newBabysitEnv(t)
	be.runner(be.admin, "m1", nil)
	be.stop(&HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}, "1h", "Started the build.")
	return be
}

func (be *bsEnv) hookEv(ev HookEvent) *HookResult {
	be.t.Helper()
	ev.SessionID, ev.Machine, ev.CLI = "cli-1", "m1", "claude"
	res, err := be.s.SessionHook(be.ctx, be.agent, []HookEvent{ev})
	if err != nil {
		be.t.Fatal(err)
	}
	return res
}

// typed is Waypoint typing text into the session (a record), then the hook
// for it arriving as a prompt.
func (be *bsEnv) typed(kind, text string) *HookResult {
	be.t.Helper()
	if err := be.s.write(be.ctx, be.admin, func(t *tx) error {
		return recordTyped(be.ctx, t, be.agent.Session, kind, text, be.clockNow().UnixMilli(), typedTTL)
	}); err != nil {
		be.t.Fatal(err)
	}
	return be.hookEv(HookEvent{Event: "UserPromptSubmit", Prompt: text})
}

func (be *bsEnv) stop(p *HookPending, ttl, msg string) *HookResult {
	return be.hookEv(HookEvent{Event: "Stop", Pending: p, CacheTTL: ttl, LastMessage: msg, ContextTokens: 50_000})
}

// warmSweep moves the clock on, keeps the runner checking in, and runs the
// minute's keep-warm pass.
func (be *bsEnv) warmSweep(d time.Duration) {
	be.t.Helper()
	be.setClock(be.clockNow().Add(d))
	be.runner(be.admin, "m1", nil)
	be.s.KeepCachesWarm(be.ctx)
	be.s.Wait()
}

func (be *bsEnv) warmJobs() []MessageJob {
	be.t.Helper()
	rows, err := be.s.db.R.QueryContext(be.ctx, `SELECT input FROM runner_jobs WHERE source = ? ORDER BY id`, cacheWarmSource)
	if err != nil {
		be.t.Fatal(err)
	}
	defer rows.Close()
	var out []MessageJob
	for rows.Next() {
		var raw string
		var j MessageJob
		_ = rows.Scan(&raw)
		_ = json.Unmarshal([]byte(raw), &j)
		out = append(out, j)
	}
	return out
}

func (be *bsEnv) session() *AgentSession {
	be.t.Helper()
	x, err := be.s.sessionByID(be.ctx, be.s.db.R, be.admin, be.agent.Session)
	if err != nil {
		be.t.Fatal(err)
	}
	return x
}

func (be *bsEnv) timeline(kind string) []string {
	be.t.Helper()
	rows, err := be.s.db.R.QueryContext(be.ctx, `SELECT detail FROM session_events WHERE session_id = ? AND kind = ? ORDER BY id`, be.agent.Session, kind)
	if err != nil {
		be.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		_ = rows.Scan(&d)
		out = append(out, d)
	}
	return out
}

func TestKeepWarmPingsASessionWaitingOnWork(t *testing.T) {
	be := newBabysitEnv(t)
	be.runner(be.admin, "m1", nil)
	be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}, CacheTTL: "1h", LastMessage: "Started the build.", ContextTokens: 70_000})
	be.warmSweep(30 * time.Minute)
	if jobs := be.warmJobs(); len(jobs) != 0 {
		t.Fatalf("pinged with half an hour left: %+v", jobs)
	}
	be.warmSweep(25 * time.Minute)
	jobs := be.warmJobs()
	if len(jobs) != 1 || jobs[0].Body != keepWarmBody || !jobs[0].IfIdle || !jobs[0].Type || jobs[0].CLIID != "cli-1" {
		t.Fatalf("want one ping: %+v", jobs)
	}
	x := be.session()
	if x.Cache == nil || x.Cache.TTL != "1h" || x.Cache.Decision != "warm" || x.Cache.Pings != 1 || !strings.Contains(x.Cache.Note, "a background task") {
		t.Fatalf("cache = %+v", x.Cache)
	}
	if tl := be.timeline("cache"); len(tl) != 1 || tl[0] != "Kept the prompt cache warm: waiting on a background task" {
		t.Fatalf("timeline: %q", tl)
	}
	be.warmSweep(time.Minute)
	if jobs := be.warmJobs(); len(jobs) != 1 {
		t.Fatalf("pinged twice for one stop: %+v", jobs)
	}

	prompts := len(be.timeline("prompt"))
	be.typed(TypedKeepWarm, keepWarmBody)
	if x := be.session(); x.LastPrompt == keepWarmBody || x.Pending != "a background task" {
		t.Fatalf("the ping's prompt changed the session: %q %q", x.LastPrompt, x.Pending)
	}
	be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}, CacheTTL: "1h", LastMessage: "ok", ContextTokens: 70_000})
	x = be.session()
	if x.LastUpdate != "Started the build." || x.Cache.Pings != 1 || x.Cache.Decision != "" || x.State != SessionIdle {
		t.Fatalf("after the ping: update %q cache %+v state %s", x.LastUpdate, x.Cache, x.State)
	}
	if n := len(be.timeline("prompt")); n != prompts || len(be.timeline("update")) != 1 {
		t.Errorf("the ping is on the timeline: %d prompts, updates %q", n, be.timeline("update"))
	}

	be.warmSweep(55 * time.Minute)
	if jobs := be.warmJobs(); len(jobs) != 2 || !jobs[1].Compact || be.session().Cache.Pings != 1 {
		t.Fatalf("want a compaction second: %+v %+v", jobs, be.session().Cache)
	}
	if x := be.session(); x.Cache.Decision != "compacting" || x.Cache.Note != "waiting on a background task; compacted instead of a second ping" {
		t.Fatalf("cache = %+v", x.Cache)
	}
	be.typed(TypedCompact, "/compact")
	be.hookEv(HookEvent{Event: "SessionStart", Source: "compact"})
	be.warmSweep(55 * time.Minute)
	if jobs := be.warmJobs(); len(jobs) != 2 {
		t.Fatalf("acted after the compaction: %+v", jobs)
	}

	be.hookEv(HookEvent{Event: "UserPromptSubmit", Prompt: "How did the build go?"})
	be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}, CacheTTL: "1h", LastMessage: "Still building.", ContextTokens: 70_000})
	if x := be.session(); x.Cache.Pings != 0 || x.Cache.Decision != "" || x.LastUpdate != "Still building." {
		t.Fatalf("after a real turn: %+v", x.Cache)
	}
	be.warmSweep(55 * time.Minute)
	if jobs := be.warmJobs(); len(jobs) != 3 || jobs[2].Body != keepWarmBody {
		t.Fatalf("no ping after a real turn: %+v", jobs)
	}
}

// WP-644: a session autopilot runs is kept warm only by its own work, and
// pinged only when its context is small; a person's prompt makes it theirs.
func TestKeepWarmAutopilotSession(t *testing.T) {
	be := newBabysitEnv(t)
	be.runner(be.admin, "m1", nil)
	be.typed(TypedKickoff, AutopilotPromptMark+" started this session for WP-1")
	if _, err := be.s.db.W.Exec(`INSERT INTO sessions(token_hash, user_id, created_at, last_seen_at, expires_at, user_agent, ip, reauth_at) VALUES ('h', ?, ?, ?, ?, '', '', 0)`,
		be.admin.ID(), be.clockNow().UnixMilli(), be.clockNow().Add(time.Hour).UnixMilli(), be.clockNow().Add(2*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{}, CacheTTL: "1h", LastMessage: "Shipped.", ContextTokens: 100_000})
	be.warmSweep(55 * time.Minute)
	if x := be.session(); len(be.warmJobs()) != 0 || x.Cache.Decision != "cool" || x.Cache.Note != "autopilot runs it, and no work of its own is running" {
		t.Fatalf("autopilot's finished session: %+v %+v", be.warmJobs(), x.Cache)
	}

	be.typed(TypedKickoff, AutopilotPromptMark+" review of WP-1")
	running := &HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}
	be.hookEv(HookEvent{Event: "Stop", Pending: running, CacheTTL: "1h", LastMessage: "Started the build.", ContextTokens: 60_000})
	be.warmSweep(55 * time.Minute)
	if jobs := be.warmJobs(); len(jobs) != 1 || !jobs[0].Compact {
		t.Fatalf("want a compaction: %+v", jobs)
	}

	be.setClock(be.clockNow().Add(time.Minute))
	be.hookEv(HookEvent{Event: "UserPromptSubmit", Prompt: "Why that file?"})
	be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{}, CacheTTL: "1h", LastMessage: "Because.", ContextTokens: 60_000})
	if be.s.unattendedSession(be.ctx, be.agent.Session) {
		t.Fatal("still autopilot's after its person typed")
	}

	be.setClock(be.clockNow().Add(time.Minute))
	be.typed(TypedKickoff, AutopilotPromptMark+" started this session for WP-2")
	if !be.s.unattendedSession(be.ctx, be.agent.Session) {
		t.Fatal("not autopilot's after its prompt")
	}
	be.setClock(be.clockNow().Add(time.Minute))
	be.hookEv(HookEvent{Event: "UserPromptSubmit", Prompt: "/keep"})
	if be.s.unattendedSession(be.ctx, be.agent.Session) {
		t.Fatal("still autopilot's after its person kept it")
	}

	be.setClock(be.clockNow().Add(time.Minute))
	legacy := excerpt(pasted(AutopilotPromptMark+" started this session for WP-3"), 500)
	for _, typedKind := range []string{"", TypedKickoff} {
		if _, err := be.s.db.W.Exec(`INSERT INTO session_events (session_id, kind, detail, typed_kind, created_at) VALUES (?, 'prompt', ?, ?, ?)`, be.agent.Session, legacy, typedKind, be.clockNow().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if got := be.s.unattendedSession(be.ctx, be.agent.Session); got != (typedKind != "") {
			t.Fatalf("typed_kind %q: autopilot's = %v after its wrapped prompt %q", typedKind, got, legacy)
		}
		be.setClock(be.clockNow().Add(time.Minute))
	}
	if _, err := be.s.db.W.Exec(`UPDATE agent_sessions SET typed_at = ? WHERE id = ?`, be.clockNow().Add(30*time.Second).UnixMilli(), be.agent.Session); err != nil {
		t.Fatal(err)
	}
	be.setClock(be.clockNow().Add(time.Minute))
	person := excerpt(pasted("look at this")+" "+AutopilotPromptMark+" did it", 500)
	if _, err := be.s.db.W.Exec(`INSERT INTO session_events (session_id, kind, detail, created_at) VALUES (?, 'prompt', ?, ?)`, be.agent.Session, person, be.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if be.s.unattendedSession(be.ctx, be.agent.Session) {
		t.Fatalf("autopilot's after a person's paste naming it %q", person)
	}
}

func TestKeepWarmOnlyOnAnHourCache(t *testing.T) {
	for _, ttl := range []string{"5m", ""} {
		be := newBabysitEnv(t)
		be.runner(be.admin, "m1", nil)
		be.stop(&HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}, ttl, "Started.")
		be.warmSweep(55 * time.Minute)
		if jobs := be.warmJobs(); len(jobs) != 0 {
			t.Errorf("ttl %q: pinged %+v", ttl, jobs)
		}
	}
}

func TestKeepWarmNeedsTheRunner(t *testing.T) {
	be := warmEnv(t)
	be.setClock(be.clockNow().Add(55 * time.Minute))
	be.s.KeepCachesWarm(be.ctx)
	if jobs := be.warmJobs(); len(jobs) != 0 {
		t.Fatalf("pinged with no runner: %+v", jobs)
	}
	if x := be.session(); x.Cache.Decision != "cool" || !strings.Contains(x.Cache.Note, "no runner") {
		t.Fatalf("cache = %+v", x.Cache)
	}
}

func TestFinishedSessionCoolsUnlessItsPersonIsWorkingWithIt(t *testing.T) {
	be := newBabysitEnv(t)
	be.runner(be.admin, "m1", nil)
	be.typed(TypedKickoff, AutopilotPromptMark+": next task")
	be.stop(&HookPending{}, "1h", "Done.")
	be.warmSweep(55 * time.Minute)
	if x := be.session(); len(be.warmJobs()) != 0 || x.Cache.Decision != "cool" || x.Cache.Note != "autopilot runs it, and no work of its own is running" {
		t.Fatalf("autopilot's finished session: %+v", x.Cache)
	}
	finished := len(be.timeline("finished"))

	be.hookEv(HookEvent{Event: "UserPromptSubmit", Prompt: "Rename it."})
	be.stop(&HookPending{}, "1h", "Renamed.")
	if n := len(be.timeline("finished")); n != finished+1 {
		t.Fatalf("finished entries %d, want %d", n, finished+1)
	}
	be.warmSweep(55 * time.Minute)
	if x := be.session(); len(be.warmJobs()) != 0 || x.Cache.Decision != "cool" {
		t.Fatalf("person away (typed 55 minutes ago): %+v", x.Cache)
	}
	be.hookEv(HookEvent{Event: "UserPromptSubmit", Prompt: "And this."})
	be.stop(&HookPending{}, "1h", "Done too.")
	be.setClock(be.clockNow().Add(50 * time.Minute))
	if _, err := be.s.db.W.Exec(`INSERT INTO sessions(token_hash, user_id, created_at, last_seen_at, expires_at, user_agent, ip, reauth_at) VALUES ('h', ?, ?, ?, ?, '', '', 0)`,
		be.admin.ID(), be.clockNow().UnixMilli(), be.clockNow().UnixMilli(), be.clockNow().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.warmSweep(5 * time.Minute)
	if x := be.session(); len(be.warmJobs()) != 1 || x.Cache.Decision != "warm" || x.Cache.Note != "its person was working with it and is active" {
		t.Fatalf("person on the web: %+v", x.Cache)
	}
	be.typed(TypedKeepWarm, keepWarmBody)
	be.stop(&HookPending{}, "1h", "ok")
	if n := len(be.timeline("finished")); n != finished+2 {
		t.Errorf("finished entries %d, want %d: the ping finished it again", n, finished+2)
	}
}

// A post Waypoint makes to the inbox starts a prompt that isn't the person's.
func TestPostedPromptIsNotTyped(t *testing.T) {
	be := newBabysitEnv(t)
	markPosted(be.ctx, be.s, be.agent.Session)
	be.hookEv(HookEvent{Event: "UserPromptSubmit", Prompt: "Waypoint's babysitter: o/r#7 merged."})
	var typed bool
	var at *int64
	_ = be.s.db.R.QueryRow(`SELECT prompt_typed, typed_at FROM agent_sessions WHERE id = ?`, be.agent.Session).Scan(&typed, &at)
	if typed || at != nil {
		t.Fatalf("a post read as typed: %v %v", typed, at)
	}
	be.setClock(be.clockNow().Add(postedEcho + time.Second))
	be.hookEv(HookEvent{Event: "UserPromptSubmit", Prompt: "Now this."})
	_ = be.s.db.R.QueryRow(`SELECT prompt_typed, typed_at FROM agent_sessions WHERE id = ?`, be.agent.Session).Scan(&typed, &at)
	if !typed || at == nil || *at != be.clockNow().UnixMilli() {
		t.Fatalf("a typed prompt: %v %v", typed, at)
	}
}

func TestCompactBeforeCooling(t *testing.T) {
	be := newBabysitEnv(t)
	be.runner(be.admin, "m1", nil)
	running := &HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}
	be.hookEv(HookEvent{Event: "Stop", Pending: running, CacheTTL: "1h", LastMessage: "Started.", ContextTokens: 260_000})
	if _, err := be.s.db.W.Exec(`UPDATE agent_sessions SET warm_since = ? WHERE id = ?`, be.clockNow().Add(-3*time.Hour).UnixMilli(), be.agent.Session); err != nil {
		t.Fatal(err)
	}
	be.warmSweep(55 * time.Minute)
	jobs := be.warmJobs()
	if len(jobs) != 1 || !jobs[0].Compact || jobs[0].Body != "" {
		t.Fatalf("want a compact job last: %+v", jobs)
	}
	if x := be.session(); x.Cache.Decision != "compacting" {
		t.Fatalf("cache = %+v", x.Cache)
	}
	be.typed(TypedCompact, "/compact")
	if res := be.hookEv(HookEvent{Event: "SessionStart", Source: "compact"}); res.Text != "" {
		t.Errorf("the compaction's start said %q", res.Text)
	}
	x := be.session()
	if x.Cache.Decision != "compacted" || x.ContextTokens != 0 || x.Pending != "a background task" || x.LastPrompt == "/compact" {
		t.Fatalf("after compacting: %+v ctx %d pending %q prompt %q", x.Cache, x.ContextTokens, x.Pending, x.LastPrompt)
	}
	tl := be.timeline("cache")
	if len(tl) != 2 || !strings.HasPrefix(tl[0], "Compacting it (260k tokens of context) before its prompt cache cools: waited over 3 hours") || tl[1] != "Compacted it; its prompt cache now cools" {
		t.Fatalf("timeline: %q", tl)
	}
	be.warmSweep(55 * time.Minute)
	if jobs := be.warmJobs(); len(jobs) != 1 {
		t.Fatalf("acted again after compacting: %+v", jobs)
	}
}

func TestKeepWarmJobThatPostedNothing(t *testing.T) {
	be := warmEnv(t)
	be.warmSweep(55 * time.Minute)
	var job int64
	if err := be.s.db.R.QueryRow(`SELECT id FROM runner_jobs WHERE source = ?`, cacheWarmSource).Scan(&job); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE runner_jobs SET state = 'done', result = ? WHERE id = ?`, `{"delivered":false,"held":"the session is busy, not idle: nothing posted"}`, job); err != nil {
		t.Fatal(err)
	}
	be.s.dispatch(be.ctx, SystemActor(), []*Event{{Kind: EvRunnerJobFinished, Data: map[string]any{"job": job, "kind": JobMessage, "state": "done", "source": cacheWarmSource, "source_id": be.agent.Session}}})
	be.s.Wait()
	x := be.session()
	if x.Cache.Decision != "failed" || !strings.Contains(x.Cache.Note, "busy") {
		t.Fatalf("cache = %+v", x.Cache)
	}
	if tl := be.timeline("cache"); len(tl) != 2 || !strings.HasPrefix(tl[1], "Couldn't keep its prompt cache warm: the session is busy") {
		t.Fatalf("timeline: %q", tl)
	}
}

// WP-534: a session whose last stop said it can be cleared is left alone.
func TestKeepWarmLeavesAClearableSessionAlone(t *testing.T) {
	be := newBabysitEnv(t)
	be.runner(be.admin, "m1", nil)
	running := &HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}
	be.hookEv(HookEvent{Event: "Stop", Pending: running, CacheTTL: "1h", ContextTokens: 300_000,
		LastMessage: "WP-1 shipped in PR #3.\n  The session can be cleared without losing work."})
	be.warmSweep(55 * time.Minute)
	if x := be.session(); len(be.warmJobs()) != 0 || x.Cache.Decision != "cool" || x.Cache.Note != "it said it can be cleared" {
		t.Fatalf("pinged or compacted a cleared session: %+v %+v", be.warmJobs(), x.Cache)
	}
	be.hookEv(HookEvent{Event: "UserPromptSubmit", Prompt: "One more thing."})
	be.hookEv(HookEvent{Event: "Stop", Pending: running, CacheTTL: "1h", ContextTokens: 50_000, LastMessage: "On it; this cannot be cleared yet."})
	be.warmSweep(55 * time.Minute)
	if jobs := be.warmJobs(); len(jobs) != 1 || jobs[0].Body != keepWarmBody {
		t.Fatalf("want a ping: %+v", jobs)
	}
}

// WP-1306: a session that shipped a task not merged yet is compacted before
// its cache cools, though it said it can be cleared; once the task is done,
// or another session took it, it is left to cool.
func TestKeepWarmCompactsAnUnmergedSession(t *testing.T) {
	be := newBabysitEnv(t)
	be.runner(be.admin, "m1", nil)
	task, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Export rows"})
	if err != nil {
		t.Fatal(err)
	}
	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.Exec(`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id)
		VALUES (?, 'claude', 'work', ?, ?, ?, 'done', ?)`, task.ID, be.admin.User.ID, now-time.Hour.Milliseconds(), now, be.agent.Session); err != nil {
		t.Fatal(err)
	}
	stop := func() {
		be.hookEv(HookEvent{Event: "UserPromptSubmit", Prompt: "Ship it."})
		be.hookEv(HookEvent{Event: "Stop", CacheTTL: "1h", ContextTokens: 150_000,
			LastMessage: "WP-1 shipped in PR #3.\n  The session can be cleared without losing work."})
		be.warmSweep(55 * time.Minute)
	}
	stop()
	if jobs, x := be.warmJobs(), be.session(); len(jobs) != 1 || !jobs[0].Compact || x.Cache.Note != "it said it can be cleared; its task isn't merged yet, so compacted before its cache cools" {
		t.Fatalf("not compacted: %+v %+v", jobs, x.Cache)
	}
	if _, err := be.s.db.W.Exec(`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, outcome) VALUES (?, 'claude', 'work', ?, ?, '')`,
		task.ID, be.admin.User.ID, be.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if be.s.holdsUnmerged(be.ctx, be.agent.Session) {
		t.Error("a task another session took counts as this one's")
	}
	if _, err := be.s.db.W.Exec(`DELETE FROM agent_runs WHERE session_id IS NULL AND issue_id = ?`, task.ID); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		outcome string
		holds   bool
	}{{RunDiagnosed, false}, {"done", true}} {
		if _, err := be.s.db.W.Exec(`UPDATE agent_runs SET outcome = ? WHERE session_id = ? AND issue_id = ?`, c.outcome, be.agent.Session, task.ID); err != nil {
			t.Fatal(err)
		}
		if got := be.s.holdsUnmerged(be.ctx, be.agent.Session); got != c.holds {
			t.Errorf("a run that ended %q: holds unmerged work = %v, want %v", c.outcome, got, c.holds)
		}
	}
	if _, err := be.s.db.W.Exec(`UPDATE issues SET status_id = (SELECT id FROM statuses WHERE category = 'done' ORDER BY id LIMIT 1) WHERE id = ?`, task.ID); err != nil {
		t.Fatal(err)
	}
	if be.s.holdsUnmerged(be.ctx, be.agent.Session) {
		t.Fatal("a done task counts as unmerged")
	}
	stop()
	if jobs, x := be.warmJobs(), be.session(); len(jobs) != 1 || x.Cache.Decision != "cool" || x.Cache.Note != "it said it can be cleared" {
		t.Fatalf("after the merge: %+v %+v", jobs, x.Cache)
	}
}

// WP-534: its person's setting compacts instead of pinging, and no ping
// comes after the compaction.
func TestKeepWarmCompactsInsteadWhenItsPersonAsks(t *testing.T) {
	be := newBabysitEnv(t)
	be.runner(be.admin, "m1", nil)
	compact := UserPrefs{CacheWarm: CacheWarmCompact, WeekStart: 1}
	if _, err := be.s.UpdateUser(be.ctx, be.admin, be.admin.ID(), UserPatch{Prefs: &compact}); err != nil {
		t.Fatal(err)
	}
	running := &HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}
	be.hookEv(HookEvent{Event: "Stop", Pending: running, CacheTTL: "1h", LastMessage: "Started.", ContextTokens: 80_000})
	be.warmSweep(55 * time.Minute)
	jobs := be.warmJobs()
	if len(jobs) != 1 || !jobs[0].Compact || jobs[0].Body != "" {
		t.Fatalf("want a compact job: %+v", jobs)
	}
	if x := be.session(); x.Cache.Decision != "compacting" || !strings.Contains(x.Cache.Note, "as its person asks") {
		t.Fatalf("cache = %+v", x.Cache)
	}
	be.typed(TypedCompact, "/compact")
	be.hookEv(HookEvent{Event: "Stop", Pending: running, CacheTTL: "1h", LastMessage: "", ContextTokens: 8_000})
	be.hookEv(HookEvent{Event: "SessionStart", Source: "compact"})
	for range 3 {
		be.warmSweep(55 * time.Minute)
	}
	if jobs := be.warmJobs(); len(jobs) != 1 {
		t.Fatalf("kept warm after compacting: %+v", jobs)
	}
	if x := be.session(); x.Cache.Decision != "compacted" {
		t.Fatalf("cache = %+v", x.Cache)
	}
}

// Batched check: news of an ended round is cancelled, not counted as batched
// news that went: the warm pass pings instead (audit 2746.2).
func TestKeepWarmDoesNotCountEndedRoundNews(t *testing.T) {
	be := warmEnv(t)
	if _, err := be.s.db.W.Exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionIdle, be.agent.Session); err != nil {
		t.Fatal(err)
	}
	key := "check:999999:x"
	if _, err := be.s.storeMessage(be.ctx, be.agent.Session, "re-mark the findings", key, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE session_messages SET batch_until = ? WHERE step_key = ?`, be.clockNow().Add(2*time.Hour).UnixMilli(), key); err != nil {
		t.Fatal(err)
	}
	be.warmSweep(55 * time.Minute)
	var st string
	if err := be.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, key).Scan(&st); err != nil {
		t.Fatal(err)
	}
	if st != "cancelled" {
		t.Errorf("ended-round batched news state = %s, want cancelled", st)
	}
	if x := be.session(); x.Cache == nil || strings.HasPrefix(x.Cache.Note, "its batched news") {
		t.Errorf("warm note = %+v, want a ping, not batched news", x.Cache)
	}
	if jobs := be.warmJobs(); len(jobs) != 1 || jobs[0].Body != keepWarmBody {
		t.Errorf("warm jobs = %+v, want one keep-warm ping", jobs)
	}
}

// WP-1183: a shipped autopilot session (including one ended by wp ship --summary
// with an open PR and active babysit) must never get a keep-warm ping.
func TestKeepWarmNeverPingsShippedAutopilotSession(t *testing.T) {
	be := newBabysitEnv(t)
	be.runner(be.admin, "m1", nil)
	be.typed(TypedKickoff, AutopilotPromptMark+" started this session for WP-563")
	task, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Worktree cleanup"})
	if err != nil {
		t.Fatal(err)
	}
	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.Exec(`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id)
		VALUES (?, 'claude', 'work', ?, ?, ?, 'done', ?)`, task.ID, be.admin.User.ID, now-time.Hour.Milliseconds(), now, be.agent.Session); err != nil {
		t.Fatal(err)
	}
	// Active babysit on the open PR: before WP-1183 this triggered a keep-warm ping.
	pr := be.open()
	be.start(pr)
	// Stop ended by wp ship --summary (without the literal "can be cleared" phrase), small context: cools, never pings.
	be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{}, CacheTTL: "1h", Reason: StopEndedByShip, LastMessage: "Shipped PR #462.", ContextTokens: 35_000})
	be.warmSweep(55 * time.Minute)
	if jobs, x := be.warmJobs(), be.session(); len(jobs) != 0 || x.Cache.Decision != warmCool {
		t.Fatalf("shipped autopilot session (<60k) was pinged or compacted: jobs=%+v cache=%+v", jobs, x.Cache)
	}

	// Same scenario with large unmerged context (120k): compacts before cooling, never pings.
	be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{}, CacheTTL: "1h", Reason: StopEndedByShip, LastMessage: "Shipped PR #462.", ContextTokens: 120_000})
	be.warmSweep(55 * time.Minute)
	if jobs, x := be.warmJobs(), be.session(); len(jobs) != 1 || !jobs[0].Compact || x.Cache.Decision != warmCompacting {
		t.Fatalf("shipped unmerged session (120k) want compact: jobs=%+v cache=%+v", jobs, x.Cache)
	}
}

// WP-1183: a small-context (40k) session waiting on a pending adversarial review
// never compacts, cools without review-class evidence (recording warmClassReview),
// pings once review-class evidence proves pings pay, and still cools if it
// explicitly said it can be cleared.
func TestKeepWarmPingsSmallSessionWaitingOnReview(t *testing.T) {
	be := newBabysitEnv(t)
	be.runner(be.admin, "m1", nil)
	task, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Small review"})
	if err != nil {
		t.Fatal(err)
	}
	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, session_id, created_at, updated_at)
		VALUES (?, ?, 'review', ?, ?, ?, ?)`, task.ID, be.p.ID, RoundPending, be.agent.Session, now, now); err != nil {
		t.Fatal(err)
	}
	be.typed(TypedKickoff, AutopilotPromptMark+" started this session")
	be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{}, CacheTTL: "1h", Reason: StopEndedByShip, LastMessage: "Ready for review.", ContextTokens: 40_000})
	be.warmSweep(55 * time.Minute)
	if jobs, x := be.warmJobs(), be.session(); len(jobs) != 0 || x.Cache.Decision != warmCool || !strings.Contains(x.Cache.Note, "an adversarial review") {
		t.Fatalf("unproven 40k session waiting on review should cool: jobs=%+v cache=%+v", jobs, x.Cache)
	}
	if got := be.warmDecisions(); len(got) != 1 || got[0].Class != warmClassReview {
		t.Fatalf("review wait class = %+v, want %q", got, warmClassReview)
	}
	// Once review-class evidence proves pings pay, the 40k review wait pings instead of compacting.
	be.warmRows(10, warmClassReview, 20*time.Minute)
	be.warmRows(2, warmClassReview, 0)
	be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{}, CacheTTL: "1h", Reason: StopEndedByShip, LastMessage: "Ready for review.", ContextTokens: 40_000})
	be.warmSweep(55 * time.Minute)
	if jobs, x := be.warmJobs(), be.session(); len(jobs) != 1 || jobs[0].Body != keepWarmBody || x.Cache.Decision != warmPinged || !strings.Contains(x.Cache.Note, "an adversarial review") {
		t.Fatalf("proven 40k session waiting on review should ping: jobs=%+v cache=%+v", jobs, x.Cache)
	}
	// An explicitly clearable session never pings even with a pending review and proven evidence.
	be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{}, CacheTTL: "1h", LastMessage: "The session can be cleared without losing work.", ContextTokens: 40_000})
	be.warmSweep(55 * time.Minute)
	if jobs, x := be.warmJobs(), be.session(); len(jobs) != 1 || x.Cache.Decision != warmCool {
		t.Fatalf("explicitly clearable session with pending review should cool: jobs=%+v cache=%+v", jobs, x.Cache)
	}
}

// WP-1183: unattended 50k work sessions and 70k pending-review sessions
// (attended or unattended) must not get unproven pings when the class has no
// evidence yet; once review-class evidence proves pings pay, a 70k review wait
// falls back to ping.
func TestKeepWarmUnattendedRequiresEvidenceAbove40k(t *testing.T) {
	t.Run("50k unattended work cools without evidence", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runner(be.admin, "m1", nil)
		be.typed(TypedKickoff, AutopilotPromptMark+" started this session")
		be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}, CacheTTL: "1h", LastMessage: "Building.", ContextTokens: 50_000})
		be.warmSweep(55 * time.Minute)
		if jobs, x := be.warmJobs(), be.session(); len(jobs) != 0 || x.Cache.Decision != warmCool {
			t.Fatalf("unproven 50k unattended work: jobs=%+v cache=%+v", jobs, x.Cache)
		}
	})
	t.Run("70k unattended pending review cools without evidence and pings with evidence", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runner(be.admin, "m1", nil)
		task, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Mid review"})
		if err != nil {
			t.Fatal(err)
		}
		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, session_id, created_at, updated_at)
			VALUES (?, ?, 'review', ?, ?, ?, ?)`, task.ID, be.p.ID, RoundPending, be.agent.Session, now, now); err != nil {
			t.Fatal(err)
		}
		be.typed(TypedKickoff, AutopilotPromptMark+" started this session")
		be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{}, CacheTTL: "1h", Reason: StopEndedByShip, LastMessage: "Ready.", ContextTokens: 70_000})
		be.warmSweep(55 * time.Minute)
		if jobs, x := be.warmJobs(), be.session(); len(jobs) != 0 || x.Cache.Decision != warmCool {
			t.Fatalf("unproven 70k unattended review: jobs=%+v cache=%+v", jobs, x.Cache)
		}
		// Once review class has >=10 decisions proving pings pay, 70k falls back to ping.
		be.warmRows(10, warmClassReview, 20*time.Minute)
		be.warmRows(2, warmClassReview, 0)
		be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{}, CacheTTL: "1h", Reason: StopEndedByShip, LastMessage: "Ready.", ContextTokens: 70_000})
		be.warmSweep(55 * time.Minute)
		if jobs, x := be.warmJobs(), be.session(); len(jobs) != 1 || jobs[0].Body != keepWarmBody || x.Cache.Decision != warmPinged {
			t.Fatalf("proven 70k unattended review: jobs=%+v cache=%+v", jobs, x.Cache)
		}
	})
	t.Run("70k attended pending review cools without evidence and pings with evidence", func(t *testing.T) {
		// WP-1183: an attended Finished session waiting on a pending review at
		// 70k must also cool without review-class evidence rather than getting
		// an unproven ping.
		be := newBabysitEnv(t)
		be.runner(be.admin, "m1", nil)
		task, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Attended review"})
		if err != nil {
			t.Fatal(err)
		}
		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, session_id, created_at, updated_at)
			VALUES (?, ?, 'review', ?, ?, ?, ?)`, task.ID, be.p.ID, RoundPending, be.agent.Session, now, now); err != nil {
			t.Fatal(err)
		}
		be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{}, CacheTTL: "1h", LastMessage: "Ready.", ContextTokens: 70_000})
		be.warmSweep(55 * time.Minute)
		if jobs, x := be.warmJobs(), be.session(); len(jobs) != 0 || x.Cache.Decision != warmCool {
			t.Fatalf("unproven 70k attended review: jobs=%+v cache=%+v", jobs, x.Cache)
		}
		be.warmRows(10, warmClassReview, 20*time.Minute)
		be.warmRows(2, warmClassReview, 0)
		be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{}, CacheTTL: "1h", LastMessage: "Ready.", ContextTokens: 70_000})
		be.warmSweep(55 * time.Minute)
		if jobs, x := be.warmJobs(), be.session(); len(jobs) != 1 || jobs[0].Body != keepWarmBody || x.Cache.Decision != warmPinged {
			t.Fatalf("proven 70k attended review: jobs=%+v cache=%+v", jobs, x.Cache)
		}
	})
}

// WP-1183: completed autopilot sessions whose Stop omitted pending info
// (finished_at NULL) cool instead of pinging for babysits, including after a
// completed review round prompted via TypedReview; open/running reviews,
// non-done outcomes, NULL ended_at, and newer non-review prompts keep
// taskDoneSession false; empty model falls back to fact_model_calls.
func TestKeepWarmCompletedAutopilotWithoutPendingAndModelFallback(t *testing.T) {
	t.Run("done run with completed review prompt cools and resolves transcript model", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runner(be.admin, "m1", nil)
		be.typed(TypedKickoff, AutopilotPromptMark+" started this session")
		task, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Done task"})
		if err != nil {
			t.Fatal(err)
		}
		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.Exec(`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id)
			VALUES (?, 'claude', 'work', ?, ?, ?, 'done', ?)`, task.ID, be.admin.User.ID, now-time.Hour.Milliseconds(), now, be.agent.Session); err != nil {
			t.Fatal(err)
		}
		// Waypoint's own review, compact, and keep-warm prompts after the done
		// run (including session_events rows stamped with typed_kind) must not
		// clear TaskDone once any review round is done.
		for _, kind := range []string{TypedCompact, TypedKeepWarm} {
			be.clock = be.clock.Add(time.Minute)
			if _, err := be.s.db.W.Exec(`INSERT INTO session_events(session_id, kind, detail, typed_kind, created_at) VALUES (?, 'prompt', '', ?, ?)`,
				be.agent.Session, kind, be.clockNow().UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		be.clock = be.clock.Add(time.Minute)
		be.typed(TypedReview, AutopilotPromptMark+" review findings")
		if _, err := be.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, session_id, created_at, updated_at)
			VALUES (?, ?, 'review', ?, ?, ?, ?)`, task.ID, be.p.ID, RoundDone, be.agent.Session, now, now); err != nil {
			t.Fatal(err)
		}
		// Model in fact_model_calls fills empty agent_sessions.model.
		if _, err := be.s.db.W.Exec(`INSERT INTO fact_model_calls(user_id, machine, session, file, gen, parser_version, uid, seq, thread, sidechain, model)
			VALUES (?, 'm1', 'cli-1', 'f', 1, 1, 'm1', 1, 'main', 0, 'claude-opus-5-5')`, be.admin.User.ID); err != nil {
			t.Fatal(err)
		}
		pr := be.open()
		be.start(pr)
		// Stop with Pending: nil leaves finished_at NULL; TaskDone still suppresses babysit pings.
		be.hookEv(HookEvent{Event: "Stop", CacheTTL: "1h", LastMessage: "Done.", ContextTokens: 35_000})
		be.warmSweep(55 * time.Minute)
		if jobs, x := be.warmJobs(), be.session(); len(jobs) != 0 || x.Cache.Decision != warmCool {
			t.Fatalf("completed autopilot without pending info: jobs=%+v cache=%+v", jobs, x.Cache)
		}
		var recordedModel string
		if err := be.s.db.R.QueryRow(`SELECT model FROM warm_decisions WHERE session_id = ? ORDER BY id DESC LIMIT 1`, be.agent.Session).Scan(&recordedModel); err != nil {
			t.Fatal(err)
		}
		if recordedModel != "claude-opus-5-5" {
			t.Errorf("recorded model = %q, want claude-opus-5-5 from fact_model_calls", recordedModel)
		}
	})
	for _, tc := range []struct {
		name         string
		outcome      string
		endedNull    bool
		newerKickoff bool
		reviewState  string
	}{
		{"non-done outcome", "released", false, false, ""},
		{"null ended_at", "done", true, false, ""},
		{"newer kickoff prompt", "done", false, true, ""},
		{"running review round", "done", false, false, RoundRunning},
	} {
		t.Run("not done when "+tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			be.runner(be.admin, "m1", nil)
			be.typed(TypedKickoff, AutopilotPromptMark+" started this session")
			task, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: tc.name})
			if err != nil {
				t.Fatal(err)
			}
			now := be.clockNow().UnixMilli()
			var ended any = now
			if tc.endedNull {
				ended = nil
			}
			if _, err := be.s.db.W.Exec(`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id)
				VALUES (?, 'claude', 'work', ?, ?, ?, ?, ?)`, task.ID, be.admin.User.ID, now-time.Hour.Milliseconds(), ended, tc.outcome, be.agent.Session); err != nil {
				t.Fatal(err)
			}
			if tc.newerKickoff {
				be.clock = be.clock.Add(time.Minute)
				be.typed(TypedKickoff, AutopilotPromptMark+" next task")
			}
			pr := be.open()
			be.start(pr)
			be.hookEv(HookEvent{Event: "Stop", CacheTTL: "1h", LastMessage: "Working.", ContextTokens: 35_000})
			if tc.reviewState != "" {
				if _, err := be.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, session_id, created_at, updated_at)
					VALUES (?, ?, 'review', ?, ?, ?, ?)`, task.ID, be.p.ID, tc.reviewState, be.agent.Session, now, now); err != nil {
					t.Fatal(err)
				}
			}
			be.warmSweep(55 * time.Minute)
			if jobs, x := be.warmJobs(), be.session(); len(jobs) != 1 || x.Cache.Decision != warmPinged {
				t.Fatalf("%s: expected active babysit ping, got jobs=%+v cache=%+v", tc.name, jobs, x.Cache)
			}
		})
	}
}
