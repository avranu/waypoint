package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// guardPolicyCopy is the server's GuardPolicy.
type guardPolicyCopy struct {
	ChurnUSD   float64           `json:"churn_usd"`
	SessionUSD float64           `json:"session_usd"`
	Hours      float64           `json:"hours"`
	IdleHours  float64           `json:"idle_hours"`
	ModelUSD   float64           `json:"model_usd"`
	Models     []string          `json:"models,omitempty"`
	BurstUSD   float64           `json:"burst_usd"`
	Pace       bool              `json:"pace"`
	From       map[string]string `json:"from,omitempty"`
}

// guardDefaults is the policy before the server has sent one: the server's
// own defaults, with no model rule (it needs the usual models).
var guardDefaults = guardPolicyCopy{ChurnUSD: 20, SessionUSD: 60, Hours: 12, IdleHours: 8, ModelUSD: 3, BurstUSD: 60, Pace: true}

type guardHoldCopy struct {
	Rule   string    `json:"rule"`
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
	Until  time.Time `json:"until"`
}

// guardCopy is the server's GuardState, kept beside the pause.
type guardCopy struct {
	Off     bool             `json:"off,omitempty"`
	Policy  *guardPolicyCopy `json:"policy,omitempty"`
	Hold    *guardHoldCopy   `json:"hold,omitempty"`
	Checked time.Time        `json:"checked"`
}

// saveGuard stores what the server said; absent or null leaves the copy
// as it is (a server from before the guard, or one that couldn't read it).
func (c *cli) saveGuard(raw json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	var g guardCopy
	if json.Unmarshal(raw, &g) != nil {
		return
	}
	if path := c.pausePath(); path != "" {
		if unlock, err := lockFileWithin(path+".lock", quotaStateLockWait); err == nil {
			defer unlock()
		}
	}
	cur := c.readPause()
	g.Checked = time.Now()
	cur.Guard = &g
	c.writePause(cur)
}

// guardNow is the policy in force on this machine, nil when the person
// turned the guard off, and the hold when the copy is fresh enough to
// trust one. With no copy yet the defaults stand: the guard is on unless
// the person turned it off.
func (c *cli) guardNow(now time.Time) (*guardPolicyCopy, *guardHoldCopy) {
	g := c.readPause().Guard
	if g == nil {
		p := guardDefaults
		return &p, nil
	}
	if g.Off {
		return nil, nil
	}
	p := guardDefaults
	if g.Policy != nil {
		p = *g.Policy
	}
	var hold *guardHoldCopy
	if g.Hold != nil && g.Hold.Until.After(now) && now.Sub(g.Checked) < pauseFresh {
		hold = g.Hold
	}
	return &p, hold
}

// guardLocal is the guard's counts for one session, in its burn state.
type guardLocal struct {
	// LastCost: the tree's cost at the last look, so the model rule counts
	// only what was spent on an unusual model.
	LastCost float64 `json:"last_cost"`
	// AutoAt: automation gave the session its work (its last pasted prompt,
	// else the guard's first look at a session started by automation).
	AutoAt   time.Time `json:"auto_at,omitzero"`
	AutoCost float64   `json:"auto_cost,omitempty"`
	// ProgCost: the cost at the last change (an edit, a commit, a ship).
	ProgAt   time.Time `json:"prog_at,omitzero"`
	ProgCost float64   `json:"prog_cost,omitempty"`
	// PersonAt: the person's last typed prompt (else the first look).
	PersonAt   time.Time `json:"person_at,omitzero"`
	PersonCost float64   `json:"person_cost,omitempty"`
	ModelCost  float64   `json:"model_cost,omitempty"` // spent on an unusual model since AutoAt
	// Told: rule → the cost when the session was told.
	Told     map[string]float64 `json:"told,omitempty"`
	HoldTold time.Time          `json:"hold_told,omitzero"` // told of the hold that began at HoldSince
	HoldAt   time.Time          `json:"hold_at,omitzero"`
	HoldCost float64            `json:"hold_cost,omitempty"`
	// Stopped: the rule that stopped the session; until a person types, or
	// the guard as it is now no longer calls for it (stopStands).
	Stopped   string `json:"stopped,omitempty"`
	StopModel string `json:"stop_model,omitempty"` // the model a model stop was for
	// Person: a person typed the session's last prompt (into an autopilot
	// session they attached to, say), so it is theirs: only the idle rule
	// applies until automation prompts it again.
	Person bool `json:"person,omitempty"`
}

// guardCron is one prompt scheduled by CronCreate or ScheduleWakeup.
type guardCron struct {
	ID        string    `json:"id,omitempty"`
	Sum       string    `json:"sum"`
	At        time.Time `json:"at"`
	FireAt    time.Time `json:"fire_at,omitzero"`
	Recurring bool      `json:"recurring,omitempty"`
}

// guardTrip is one tell or stop, queued for the next pulse.
type guardTrip struct {
	Session string    `json:"session"`
	Rule    string    `json:"rule"`
	Action  string    `json:"action"`
	Cost    float64   `json:"cost"`
	Detail  string    `json:"detail"`
	At      time.Time `json:"at"`
}

// guardProgress: the tool call changed something (a file, a commit, a
// ship), so the session isn't going round in circles.
var reGuardProgress = lazyre.New(`\bgit\s+(?:-C\s+\S+\s+)?(?:commit|push)\b|\bwp\s+(?:ship|done|release|new|comment)\b|\bwp\s+(?:page|design|glossary)\s+(?:new|edit|add)\b|\bwp\s+pr\s+(?:fixed|ack|reply|dismiss)\b`)

func guardProgress(in *hookEventInput) bool {
	switch in.ToolName {
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		return true
	case "Bash":
		var b struct {
			Command string `json:"command"`
		}
		return json.Unmarshal(in.ToolInput, &b) == nil && reGuardProgress.MatchString(b.Command)
	}
	return false
}

// escalatedModelEnv names the model Waypoint raised a runner job to (WP-2405).
// The runner sets it for such a job only, and no agent may (guardMarkers).
const escalatedModelEnv = "WAYPOINT_ESCALATED_MODEL"

// escalatedModel is the model Waypoint raised this runner job to, or "".
func escalatedModel() string {
	if !inRunnerJob() {
		return ""
	}
	return os.Getenv(escalatedModelEnv)
}

// guardLook is what the burn hook knows at a tool call.
type guardLook struct {
	now      time.Time
	cost     float64
	auto     bool
	model    string
	raised   string // the model Waypoint raised this job to (escalatedModel)
	progress bool
	policy   *guardPolicyCopy
	hold     *guardHoldCopy
	prices   []burnPrice
	task     string
}

// guardRuleText says where a line came from.
func guardFrom(p *guardPolicyCopy, field string) string {
	switch p.From[field] {
	case "set":
		return "the line you set"
	case "usual":
		return "from your usual usage"
	}
	return "the default"
}

// handOff is how the session is told to hand its work back.
func (l guardLook) handOff() string {
	key := cmpStr(l.task, "KEY")
	return fmt.Sprintf("hand the task off now: commit what is worth keeping, note what you tried and what is left (`wp release %s -m \"…\"`), and stop", key)
}

// guardStopTail ends every stop's reason, which the person sees.
const guardStopTail = " A prompt you type carries the session on. `wp report usage guard` shows the guard; `wp guard set` changes its lines or turns it off."

// decide runs the rules: text to tell the session, stop to stop it now,
// and the trip to report.
func (g *guardLocal) decide(l guardLook) (text, stop string, trip *guardTrip) {
	delta := max(0, l.cost-g.LastCost)
	g.LastCost = l.cost
	if g.Stopped != "" {
		if g.stopStands(l.policy, l.hold, l.now, l.cost) {
			return "", "Quota guard: this session was stopped (" + g.Stopped + ") and stays stopped." + guardStopTail, nil
		}
		g.Stopped, g.StopModel = "", ""
	}
	if !l.auto || g.Person {
		return g.idle(l)
	}
	if g.AutoAt.IsZero() {
		g.AutoAt, g.AutoCost, g.ProgAt, g.ProgCost = l.now, l.cost, l.now, l.cost
	}
	if l.progress {
		g.ProgAt, g.ProgCost = l.now, l.cost
		delete(g.Told, "churn")
	}
	p := l.policy
	type rule struct {
		name       string
		v, line, x float64
		tell, halt string
	}
	var rules []rule
	if d := l.cost - g.ProgCost; p.ChurnUSD > 0 {
		rules = append(rules, rule{"churn", d, p.ChurnUSD, 1.5,
			fmt.Sprintf("Quota guard: this session has spent $%.0f since its last change (an edit, commit or ship), at the $%.0f line (%s) for automation going round in circles. If you are stuck, %s. At $%.0f with no change the guard stops the session.",
				d, p.ChurnUSD, guardFrom(p, "churn_usd"), l.handOff(), 1.5*p.ChurnUSD),
			fmt.Sprintf("Quota guard stopped this session: $%.0f since its last change, 1.5 times the $%.0f line (%s).", d, p.ChurnUSD, guardFrom(p, "churn_usd"))})
	}
	if d := l.cost - g.AutoCost; p.SessionUSD > 0 {
		rules = append(rules, rule{"session", d, p.SessionUSD, 1.5,
			fmt.Sprintf("Quota guard: this session has spent $%.0f on its task, at the $%.0f line (%s) for one automation session. Finish the step you are on, then %s. At $%.0f the guard stops the session.",
				d, p.SessionUSD, guardFrom(p, "session_usd"), l.handOff(), 1.5*p.SessionUSD),
			fmt.Sprintf("Quota guard stopped this session: $%.0f on its task, 1.5 times the $%.0f line (%s).", d, p.SessionUSD, guardFrom(p, "session_usd"))})
	}
	if h := l.now.Sub(g.AutoAt).Hours(); p.Hours > 0 {
		rules = append(rules, rule{"hours", h, p.Hours, 1.5,
			fmt.Sprintf("Quota guard: automation has driven this session for %.0f hours, at the %.0f-hour line (%s). Finish the step you are on, then %s. At %.0f hours the guard stops the session.",
				h, p.Hours, guardFrom(p, "hours"), l.handOff(), 1.5*p.Hours),
			fmt.Sprintf("Quota guard stopped this session: automation drove it for %.0f hours, 1.5 times the %.0f-hour line (%s).", h, p.Hours, guardFrom(p, "hours"))})
	}
	if guardUnusualModel(l.model, p.Models, l.prices) && !guardRaisedModel(l.model, l.raised) {
		g.ModelCost += delta
	}
	if p.ModelUSD > 0 && g.ModelCost > 0 {
		rules = append(rules, rule{"model", g.ModelCost, p.ModelUSD, 3,
			fmt.Sprintf("Quota guard: this session runs on %s, priced above every model automation usually uses (%s), and has spent $%.0f on it. If nothing asked for it, finish the step you are on and %s. At $%.0f on it the guard stops the session.",
				l.model, strings.Join(p.Models, ", "), g.ModelCost, l.handOff(), 3*p.ModelUSD),
			fmt.Sprintf("Quota guard stopped this session: $%.0f on %s, which automation doesn't usually use (%s), 3 times the $%.0f line.", g.ModelCost, l.model, strings.Join(p.Models, ", "), p.ModelUSD)})
	}
	for _, r := range rules {
		if r.v >= r.x*r.line {
			g.Stopped = r.name
			if r.name == "model" {
				g.StopModel = l.model
			}
			return "", r.halt + guardStopTail, &guardTrip{Rule: r.name, Action: "stopped", Cost: l.cost, Detail: r.halt, At: l.now}
		}
	}
	if h := l.hold; h != nil {
		if g.HoldAt.IsZero() || g.HoldAt.Before(h.Since) {
			g.HoldAt, g.HoldTold, g.HoldCost = h.Since, l.now, l.cost
			msg := "Quota guard: automation is held back: " + strings.TrimSuffix(h.Reason, ".") + ". Put down the step you are on and " + l.handOff() + ". In 10 minutes the guard stops the session."
			return msg, "", &guardTrip{Rule: "hold", Action: "told", Cost: l.cost, Detail: h.Reason, At: l.now}
		}
		if l.now.Sub(g.HoldTold) >= 10*time.Minute || l.cost-g.HoldCost >= 2 {
			g.Stopped = "hold"
			halt := "Quota guard stopped this session: automation is held back (" + strings.TrimSuffix(h.Reason, ".") + ")."
			return "", halt + guardStopTail, &guardTrip{Rule: "hold", Action: "stopped", Cost: l.cost, Detail: halt, At: l.now}
		}
	}
	for _, r := range rules {
		if r.v >= r.line {
			if _, told := g.Told[r.name]; told {
				continue
			}
			if g.Told == nil {
				g.Told = map[string]float64{}
			}
			g.Told[r.name] = l.cost
			return r.tell, "", &guardTrip{Rule: r.name, Action: "told", Cost: l.cost, Detail: r.tell, At: l.now}
		}
	}
	return "", "", nil
}

// stopStands: the guard as it is now still calls for the stop. A person
// who turned the guard off, lifted the hold, or raised or turned off the
// rule's line has let the session go on.
func (g *guardLocal) stopStands(p *guardPolicyCopy, hold *guardHoldCopy, now time.Time, cost float64) bool {
	if p == nil || g.Stopped == "" {
		return false
	}
	switch g.Stopped {
	case "churn":
		return p.ChurnUSD > 0 && cost-g.ProgCost >= 1.5*p.ChurnUSD
	case "session":
		return p.SessionUSD > 0 && cost-g.AutoCost >= 1.5*p.SessionUSD
	case "hours":
		return p.Hours > 0 && now.Sub(g.AutoAt).Hours() >= 1.5*p.Hours
	case "model":
		return p.ModelUSD > 0 && g.ModelCost >= 3*p.ModelUSD && !slices.Contains(p.Models, g.StopModel)
	case "hold":
		return hold != nil
	case "idle":
		return p.IdleHours > 0 && p.SessionUSD > 0 && cost-g.PersonCost >= 1.5*p.SessionUSD
	}
	return true
}

// idle is the person's own session's rule: spend since their last prompt,
// once it is IdleHours old.
func (g *guardLocal) idle(l guardLook) (text, stop string, trip *guardTrip) {
	p := l.policy
	if g.PersonAt.IsZero() {
		g.PersonAt, g.PersonCost = l.now, l.cost
	}
	idle := l.now.Sub(g.PersonAt).Hours()
	d := l.cost - g.PersonCost
	if p.IdleHours <= 0 || p.SessionUSD <= 0 || idle < p.IdleHours || d < p.SessionUSD {
		return "", "", nil
	}
	if d >= 1.5*p.SessionUSD {
		g.Stopped = "idle"
		halt := fmt.Sprintf("Quota guard stopped this session: $%.0f in the %.0f hours since you last typed in it, 1.5 times the $%.0f line (%s).", d, idle, p.SessionUSD, guardFrom(p, "session_usd"))
		return "", halt + guardStopTail, &guardTrip{Rule: "idle", Action: "stopped", Cost: l.cost, Detail: halt, At: l.now}
	}
	if _, told := g.Told["idle"]; told {
		return "", "", nil
	}
	if g.Told == nil {
		g.Told = map[string]float64{}
	}
	g.Told["idle"] = l.cost
	msg := fmt.Sprintf("Quota guard: nobody has typed in this session for %.0f hours and it has spent $%.0f since, at the $%.0f line (%s). Finish the step you are on, note what is left in your final message, and stop; at $%.0f the guard stops the session.",
		idle, d, p.SessionUSD, guardFrom(p, "session_usd"), 1.5*p.SessionUSD)
	return msg, "", &guardTrip{Rule: "idle", Action: "told", Cost: l.cost, Detail: msg, At: l.now}
}

// guardUnusualModel: model isn't one automation usually uses and is
// priced above all of them (a cheaper one is never a problem). No usual
// models known: the rule is off. The rule can stop a session, so an unlisted
// id gets the benefit of the doubt: a usual model counts at burnGuardPrice,
// its family's dearest row (one of no price at all at the dearest Claude
// row, never as free), but the candidate at its family's cheapest, so
// claude-opus-6 is dearer than Sonnet but not than Opus. A candidate of no
// known family is not called unusual: that needs a price, not a guess.
func guardUnusualModel(model string, usual []string, prices []burnPrice) bool {
	if model == "" || len(usual) == 0 {
		return false
	}
	top := 0.0
	for _, u := range usual {
		if strings.HasPrefix(model, u) || strings.HasPrefix(u, model) {
			return false
		}
		p, basis := burnGuardPrice(prices, u)
		if basis == burnUnpriced {
			rows := burnFamilyRows(prices, "claude-", "")
			if len(rows) == 0 {
				return false
			}
			p = rows[0]
		}
		top = max(top, p.Output)
	}
	p, basis := burnGuardPrice(prices, model)
	switch basis {
	case burnListed:
		return p.Output > top
	case burnFamily:
		vendor, family := burnFamilyOf(model)
		rows := burnFamilyRows(prices, vendor, family)
		return rows[len(rows)-1].Output > top
	}
	return false
}

func stripModelContext(s string) string {
	base, _, _ := strings.Cut(strings.TrimSpace(s), "[")
	return base
}

// guardRaisedModel reports whether model is the one Waypoint raised the job to,
// ignoring Claude Code's context suffix ("[1m]") on either side. Pinned version
// ids match strictly; a bare Claude family alias (e.g. "opus", "opus[1m]",
// "fable") matches canonical Claude model ids of that family.
func guardRaisedModel(model, raised string) bool {
	r := stripModelContext(raised)
	if r == "" {
		return false
	}
	m := stripModelContext(model)
	if m == r {
		return true
	}
	alias := strings.ToLower(r)
	for _, v := range burnVendors {
		if v.prefix == "claude-" && slices.Contains(v.families, alias) {
			vendor, family := burnFamilyOf(m)
			return vendor == "claude-" && family == alias
		}
	}
	return false
}

// maxGuardCrons bounds the per-session scheduled-prompt list in burn state
// (same bounded-list pattern as guardTrips); cronMaxAge gives 1 day of slack
// past Claude Code's 7-day cron expiry; cronFireSkew allows small clock/timer
// skew when matching a one-shot's scheduled FireAt.
const (
	maxGuardCrons = 64
	cronMaxAge    = 8 * 24 * time.Hour
	cronFireSkew  = 5 * time.Second
)

// guardNoteScheduledTool records CronCreate / ScheduleWakeup prompts and
// removes CronDelete ids on st.Crons so scheduled wake-ups are recognised
// even when the transcript read is behind its budget or unavailable, without
// touching st.Guard or its LastCost baseline.
func guardNoteScheduledTool(in *hookEventInput, st *burnState, now time.Time) bool {
	switch in.ToolName {
	case "CronCreate", "ScheduleWakeup":
		var ti struct {
			Prompt    string `json:"prompt"`
			Recurring *bool  `json:"recurring"`
		}
		if json.Unmarshal(in.ToolInput, &ti) != nil || strings.TrimSpace(ti.Prompt) == "" {
			return false
		}
		recurring := in.ToolName == "CronCreate"
		if ti.Recurring != nil {
			recurring = *ti.Recurring
		}
		var tr struct {
			ID         string `json:"id"`
			Recurring  *bool  `json:"recurring"`
			NextFireAt int64  `json:"nextFireAt"`
		}
		if len(in.ToolResponse) > 0 && json.Unmarshal(in.ToolResponse, &tr) == nil && tr.Recurring != nil && in.ToolName == "CronCreate" {
			recurring = *tr.Recurring
		}
		var fireAt time.Time
		// Only record FireAt when the tool reports nextFireAt directly:
		// ScheduleWakeup clamps delaySeconds (e.g. [60, 3600]s) and can align
		// or jitter wake-ups, so computing FireAt from requested delaySeconds
		// would miss an earlier fire and treat it as a person typing (2902.3 / 2903.3).
		if !recurring && tr.NextFireAt > 0 {
			fireAt = time.UnixMilli(tr.NextFireAt)
		}
		st.Crons = pruneGuardCrons(st.Crons, now)
		st.Crons = append(st.Crons, guardCron{ID: tr.ID, Sum: promptSum(ti.Prompt), At: now, FireAt: fireAt, Recurring: recurring})
		if len(st.Crons) > maxGuardCrons {
			st.Crons = st.Crons[len(st.Crons)-maxGuardCrons:]
		}
		return true
	case "CronDelete":
		if len(st.Crons) == 0 {
			return false
		}
		var ti struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(in.ToolInput, &ti) != nil || ti.ID == "" {
			return false
		}
		before := len(st.Crons)
		st.Crons = slices.DeleteFunc(st.Crons, func(cr guardCron) bool { return cr.ID == ti.ID })
		return len(st.Crons) != before
	}
	return false
}

func pruneGuardCrons(crons []guardCron, now time.Time) []guardCron {
	if len(crons) == 0 {
		return nil
	}
	var kept []guardCron
	for _, cr := range crons {
		ref := cr.At
		if !cr.FireAt.IsZero() && cr.FireAt.After(ref) {
			ref = cr.FireAt
		}
		if now.Sub(ref) <= cronMaxAge {
			kept = append(kept, cr)
		}
	}
	return kept
}

// guardBurn is the guard's part of the burn hook, under the burn state's
// lock: text to tell, stop to stop now. It writes the session's pulse file
// and queues the trip.
func (c *cli) guardBurn(in *hookEventInput, st *burnState, prices []burnPrice) (text, stop string, changed bool) {
	now := burnNow()
	t := st.Tree.totals()
	model := ""
	if a := st.Tree.Agents["main"]; a != nil {
		model = a.Model
	}
	fresh := st.Guard == nil
	if fresh {
		st.Guard = &guardLocal{LastCost: t.Cost}
	}
	auto := c.guardActive(in.SessionID)
	c.writeGuardLive(in.SessionID, guardLive{Cost: t.Cost, Auto: auto && !st.Guard.Person, Model: model, At: now})
	policy, hold := c.guardNow(now)
	if policy == nil {
		moved := st.Guard.LastCost != t.Cost
		st.Guard.LastCost = t.Cost
		return "", "", fresh || moved
	}
	before, _ := json.Marshal(st.Guard)
	defer func() {
		after, _ := json.Marshal(st.Guard)
		changed = fresh || string(before) != string(after)
	}()
	keys := splitKeys(os.Getenv("WP_TASK"))
	task := ""
	if len(keys) > 0 {
		task = keys[0]
	}
	text, stop, trip := st.Guard.decide(guardLook{now: now, cost: t.Cost, auto: auto, model: model, raised: escalatedModel(), progress: guardProgress(in),
		policy: policy, hold: hold, prices: prices, task: task})
	if trip != nil {
		trip.Session = in.SessionID
		c.queueGuardTrip(*trip)
		if trip.Action == "stopped" {
			spawnGuardPulse()
		}
	}
	return text, stop, changed
}

// guardLive is a session's spend for the pulse: <dir>/burn/<id>.live.
type guardLive struct {
	Cost  float64   `json:"cost"`
	Auto  bool      `json:"auto"`
	Model string    `json:"model,omitempty"`
	At    time.Time `json:"at"`
}

func (c *cli) writeGuardLive(session string, l guardLive) {
	path := c.burnPath(session)
	if path == "" {
		return
	}
	_ = writeCompactJSON(strings.TrimSuffix(path, ".json")+".live", l)
}

func (c *cli) guardTripsPath() string {
	if c.dir == "" {
		return ""
	}
	return filepath.Join(c.dir, "guard_trips.json")
}

// queueGuardTrip keeps a trip for the next pulse (at most 50 waiting).
func (c *cli) queueGuardTrip(t guardTrip) {
	path := c.guardTripsPath()
	if path == "" {
		return
	}
	unlock, err := lockFileWithin(path+".lock", quotaStateLockWait)
	if err != nil {
		return
	}
	defer unlock()
	var q []guardTrip
	_ = readJSON(path, &q)
	q = append(q, t)
	if len(q) > 50 {
		q = q[len(q)-50:]
	}
	_ = writeJSON(path, q)
}

// takeGuardTrips empties the queue; putBack returns them after a failed send.
func (c *cli) takeGuardTrips() (trips []guardTrip, putBack func()) {
	path := c.guardTripsPath()
	if path == "" {
		return nil, func() {}
	}
	unlock, err := lockFileWithin(path+".lock", quotaStateLockWait)
	if err != nil {
		return nil, func() {}
	}
	defer unlock()
	_ = readJSON(path, &trips)
	if len(trips) > 0 {
		_ = os.Remove(path)
	}
	return trips, func() {
		for _, t := range trips {
			c.queueGuardTrip(t)
		}
	}
}

const (
	// guardLiveActive matches the server pulse's 3-minute active-session window.
	guardLiveActive = 3 * time.Minute
	// guardLiveMaxAge is 20x past guardLiveActive; .live files are ephemeral
	// pulse snapshots rewritten on the next tool call, so older ones are safe
	// to unlink during the hourly burn/ sweep.
	guardLiveMaxAge = time.Hour
	// guardSessionCap bounds the number of active sessions sent in one pulse.
	guardSessionCap = 200
	// burnStateMaxAge aligns with cronMaxAge (8 days: Claude Code's 7-day cron
	// expiry plus 1 day slack) so pruning never undercuts cron retention. Files
	// with unexpired crons, or with durable guard/budget/deferred state whose
	// transcript is not confirmed deleted, are still preserved beyond this age.
	burnStateMaxAge = cronMaxAge
	// burnPruneEvery amortizes full burn/ sweeps to at most once per hour.
	burnPruneEvery     = time.Hour
	burnPruneStamp     = "burn-prune.stamp"
	burnPruneLock      = "burn-prune.lock"
	burnPruneLockStale = 2 * time.Minute
)

// guardSessions is every session that counted spend in the last 3 minutes.
// It is read-only so pulse() can collect active sessions and send them (with
// queued trips) before any burn/ maintenance runs.
func (c *cli) guardSessions(now time.Time) []map[string]any {
	if c.dir == "" {
		return nil
	}
	burnDir := filepath.Join(c.dir, "burn")
	ents, err := os.ReadDir(burnDir)
	if err != nil {
		return nil
	}
	var out []map[string]any
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".live") {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) > guardLiveActive {
			continue
		}
		var l guardLive
		if readJSON(filepath.Join(burnDir, e.Name()), &l) != nil {
			continue
		}
		out = append(out, map[string]any{"session": strings.TrimSuffix(e.Name(), ".live"), "cost": l.Cost, "auto": l.Auto, "model": l.Model})
		if len(out) >= guardSessionCap {
			break
		}
	}
	return out
}

// maybePruneBurnDir removes expired files in <c.dir>/burn/ at most once per
// burnPruneEvery, serialized by burn-prune.lock and recording burn-prune.stamp
// only after the sweep finishes so an interrupted sweep resumes instead of
// stalling for an hour.
func (c *cli) maybePruneBurnDir(now time.Time) {
	if c == nil || c.dir == "" {
		return
	}
	burnDir := filepath.Join(c.dir, "burn")
	if _, err := os.Stat(burnDir); err != nil {
		return
	}
	stamp := filepath.Join(c.dir, burnPruneStamp)
	if !sweepWindowDue(stamp, now, burnPruneEvery) {
		return
	}
	unlock, ok := tryLockAt(filepath.Join(c.dir, burnPruneLock), now, burnPruneLockStale)
	if !ok {
		return
	}
	defer unlock()
	if !sweepWindowDue(stamp, now, burnPruneEvery) {
		return
	}
	pruneBurnDir(burnDir, now)
	recordSweepWindow(stamp, now)
}

// pruneBurnDir performs a single O(N) pass over burnDir without per-entry
// filepath.Glob calls or CLAUDE_CONFIG_DIR lookups. Every removal of a session
// state, temp, deferred, or lock file takes the session's lock non-blocking and
// re-checks under the lock so concurrent hooks can never lose fresh state.
func pruneBurnDir(burnDir string, now time.Time) {
	ents, err := os.ReadDir(burnDir)
	if err != nil {
		return
	}
	hasState := make(map[string]bool)
	deferredByBase := make(map[string][]os.DirEntry)
	var states, liveFiles, ciFiles, tmpFiles, lockFiles []os.DirEntry
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		switch {
		case strings.HasSuffix(name, ".live"):
			liveFiles = append(liveFiles, e)
		case strings.HasSuffix(name, ".ci.json"):
			ciFiles = append(ciFiles, e)
		case strings.HasSuffix(name, ".json"):
			hasState[name] = true
			states = append(states, e)
		case strings.HasSuffix(name, ".json.tmp"):
			tmpFiles = append(tmpFiles, e)
		case strings.HasSuffix(name, ".json.lock"):
			lockFiles = append(lockFiles, e)
		case strings.Contains(name, ".json"+guardDeferredMark):
			if base, _, ok := strings.Cut(name, guardDeferredMark); ok {
				deferredByBase[base] = append(deferredByBase[base], e)
			}
		}
	}

	rootAvail := map[string]bool{}
	for _, e := range states {
		name := e.Name()
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) <= burnStateMaxAge {
			continue
		}
		path := filepath.Join(burnDir, name)
		if pruneBurnStateFile(path, deferredByBase[name], now, rootAvail) {
			delete(hasState, name)
			delete(deferredByBase, name)
		}
	}

	for base, defs := range deferredByBase {
		if hasState[base] {
			continue
		}
		pruneOrphanDeferred(filepath.Join(burnDir, base), defs, now)
	}

	for _, e := range ciFiles {
		name := e.Name()
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) <= burnStateMaxAge {
			continue
		}
		base := strings.TrimSuffix(name, ".ci.json") + ".json"
		if hasState[base] {
			continue
		}
		if _, err := os.Lstat(filepath.Join(burnDir, base)); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		ciPath := filepath.Join(burnDir, name)
		if fi, err := os.Lstat(ciPath); err == nil && fi.Mode().IsRegular() && now.Sub(fi.ModTime()) > burnStateMaxAge {
			_ = os.Remove(ciPath)
		}
	}

	for _, e := range liveFiles {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) <= guardLiveMaxAge {
			continue
		}
		path := filepath.Join(burnDir, e.Name())
		lockPath := strings.TrimSuffix(path, ".live") + ".json.lock"
		unlock, ok := tryLockAt(lockPath, now, staleLockAge)
		if !ok {
			continue
		}
		if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() && now.Sub(fi.ModTime()) > guardLiveMaxAge {
			_ = os.Remove(path)
		}
		unlock()
	}

	for _, e := range tmpFiles {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) <= guardLiveMaxAge {
			continue
		}
		path := filepath.Join(burnDir, e.Name())
		lockPath := strings.TrimSuffix(path, ".tmp") + ".lock"
		unlock, ok := tryLockAt(lockPath, now, staleLockAge)
		if !ok {
			continue
		}
		if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() && now.Sub(fi.ModTime()) > guardLiveMaxAge {
			_ = os.Remove(path)
		}
		unlock()
	}

	for _, e := range lockFiles {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) <= guardLiveMaxAge {
			continue
		}
		lockPath := filepath.Join(burnDir, e.Name())
		fi, err := os.Lstat(lockPath)
		if err != nil || !fi.Mode().IsRegular() || now.Sub(fi.ModTime()) <= guardLiveMaxAge {
			continue
		}
		if unlock, ok := tryLockAt(lockPath, now, guardLiveMaxAge); ok {
			unlock()
		}
	}
}

// pruneBurnStateFile removes an aged burn/<session>.json (and any aged
// deferred outcomes for that session) while holding its per-session lock.
// Files with unexpired crons are always kept. Files with durable stop, budget,
// or deferred state are kept unless TranscriptPath was recorded and is
// confirmed absent on an available transcript root, so mixed CLAUDE_CONFIG_DIR
// machines never lose resumable session stops or flags.
func pruneBurnStateFile(path string, defs []os.DirEntry, now time.Time, rootAvail map[string]bool) bool {
	unlock, ok := tryLockAt(path+".lock", now, staleLockAge)
	if !ok {
		return false
	}
	defer unlock()
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || now.Sub(fi.ModTime()) <= burnStateMaxAge {
		return false
	}
	var st burnState
	if err := readJSON(path, &st); err != nil {
		var syn *json.SyntaxError
		var typ *json.UnmarshalTypeError
		if (!errors.As(err, &syn) && !errors.As(err, &typ)) || len(defs) > 0 {
			return false
		}
	} else {
		if len(pruneGuardCrons(st.Crons, now)) > 0 {
			return false
		}
		hasDurable := (st.Guard != nil && st.Guard.Stopped != "") || st.BudgetSaid || st.BudgetStopped || len(defs) > 0
		if hasDurable {
			if st.TranscriptPath == "" || !usageTranscriptConfirmedGone(st.TranscriptPath, rootAvail) {
				return false
			}
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	dir := filepath.Dir(path)
	for _, d := range defs {
		dp := filepath.Join(dir, d.Name())
		if dfi, err := os.Lstat(dp); err == nil && dfi.Mode().IsRegular() && now.Sub(dfi.ModTime()) > burnStateMaxAge {
			_ = os.Remove(dp)
		}
	}
	return true
}

func pruneOrphanDeferred(basePath string, defs []os.DirEntry, now time.Time) {
	anyAged := false
	for _, d := range defs {
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) > burnStateMaxAge {
			anyAged = true
			break
		}
	}
	if !anyAged {
		return
	}
	unlock, ok := tryLockAt(basePath+".lock", now, staleLockAge)
	if !ok {
		return
	}
	defer unlock()
	if _, err := os.Lstat(basePath); !errors.Is(err, os.ErrNotExist) {
		return
	}
	dir := filepath.Dir(basePath)
	for _, d := range defs {
		dp := filepath.Join(dir, d.Name())
		if dfi, err := os.Lstat(dp); err == nil && dfi.Mode().IsRegular() && now.Sub(dfi.ModTime()) > burnStateMaxAge {
			_ = os.Remove(dp)
		}
	}
}

// pulse sends this machine's sessions' spend and the guard's trips, and
// keeps the pause and the guard the server answers with; false when the
// server doesn't take pulses (the caller pulls the pause instead).
func (c *cli) pulse() bool {
	if os.Getenv(runnerUnreportedEnv) != "" {
		return false
	}
	now := time.Now()
	// Run burn/ and .tmp-* maintenance only after the pulse POST completes (or
	// after putBack restores trips on error), so a timeout during maintenance
	// can never lose queued trips or prevent the pulse from being sent.
	defer func() {
		c.maybePruneBurnDir(now)
		c.maybeSweepTempFiles(now)
	}()
	sessions := c.guardSessions(now)
	trips, putBack := c.takeGuardTrips()
	startedAt := bundleNow()
	body := map[string]any{"machine": machineName(), "sessions": sessions, "trips": trips}
	b, err := c.call("POST", "/api/v1/sessions/pulse", body)
	if err != nil {
		putBack()
		return false
	}
	var r struct {
		Pause                json.RawMessage                        `json:"pause"`
		Guard                json.RawMessage                        `json:"guard"`
		Pending              []string                               `json:"pending"`
		DowngradeStops       map[string]core.HookDowngradeDirective `json:"downgrade_stops"`
		DowngradeStopsSynced bool                                   `json:"downgrade_stops_synced"`
	}
	if json.Unmarshal(b, &r) != nil {
		return true
	}
	if len(r.Pause) > 0 {
		c.savePause(r.Pause)
	}
	c.saveGuard(r.Guard)
	sent := make([]string, 0, len(sessions))
	for _, s := range sessions {
		if sid, _ := s["session"].(string); sid != "" {
			sent = append(sent, sid)
		}
	}
	if r.DowngradeStopsSynced {
		c.reconcileDowngradeStops(sent, r.DowngradeStops)
	}
	if r.Pending != nil {
		c.noteBundlePulse(sent, r.Pending, startedAt)
	}
	return true
}

// spawnGuardPulse reports a stop at once, detached: the hook returns first.
func spawnGuardPulse() {
	exe, err := selfExe()
	if err != nil {
		return
	}
	backgroundStart(exe, "hook", "claude-pause", "--now")
}

// startPromptSumEnv carries the PromptSum of an unattended background
// session's CLI launch prompt (claude --bg -- PROMPT). Any prompt matching
// this digest stays automation's (including if resubmitted on a stopped
// session), while a person who attaches (claude attach / --rc) and types a
// new prompt carries the session on.
// headlessJobEnv marks headless non-agent runner jobs (command, pre-task,
// objective) where nobody can type without altering slot_cpu / slot_narrow's
// inRunnerJob semantics.
const (
	startPromptSumEnv = "WAYPOINT_START_PROMPT_SUM"
	headlessJobEnv    = "WAYPOINT_HEADLESS"
)

// applyGuardPrompt updates g for one prompt and writes any refusal.
func applyGuardPrompt(g *guardLocal, policy *guardPolicyCopy, hold *guardHoldCopy, now time.Time, cost float64, byAutomation bool, refusal *string) bool {
	if byAutomation {
		if g.Stopped != "" {
			if g.stopStands(policy, hold, now, cost) {
				*refusal = guardStopRefusal(g.Stopped)
				return false
			}
			g.Stopped, g.StopModel = "", ""
		}
		if g.AutoAt.IsZero() || g.Person {
			g.AutoAt, g.AutoCost, g.ProgAt, g.ProgCost, g.ModelCost, g.Told = now, cost, now, cost, 0, nil
		}
		g.Person = false
		return true
	}
	g.PersonAt, g.PersonCost, g.Stopped, g.StopModel, g.Told, g.Person = now, cost, "", "", nil, true
	g.AutoAt, g.AutoCost, g.ModelCost = time.Time{}, 0, 0
	return true
}

// guardPrompt notes a prompt for the guard's counts: an autopilot prompt
// gives the session new work (the counts start again), a person's prompt
// takes it back (and lifts a stop). The refusal: a prompt automation
// pasted into a session the guard stopped.
func (c *cli) guardPrompt(session string, byAutomation bool) (refusal string) {
	now := burnNow()
	policy, hold := c.guardNow(now)
	ran := false
	c.withBurnState(session, func(st *burnState) bool {
		ran = true
		cost := st.Tree.totals().Cost
		if st.Guard == nil {
			st.Guard = &guardLocal{LastCost: cost}
		}
		return applyGuardPrompt(st.Guard, policy, hold, now, cost, byAutomation, &refusal)
	})
	if !ran && c.burnPath(session) != "" {
		// Burn lock timed out: refuse from an unlocked snapshot and leave the
		// prompt's outcome for the next lock holder (see guardDeferred).
		st, _ := c.readBurnSnapshot(session, policy, hold)
		if byAutomation {
			if rule := burnStopRule(&st, policy, hold, now); rule != "" {
				return guardStopRefusal(rule)
			}
		}
		c.deferGuardPrompt(session, guardDeferred{At: now, ByAuto: byAutomation, Apply: true})
	}
	return refusal
}

// guardStopRefusal is what a prompt from automation is told when the guard
// stopped the session under rule.
func guardStopRefusal(rule string) string {
	return "Quota guard: this session was stopped (" + rule + "), so it takes no prompts from automation." + guardStopTail
}

// guardDeferred is one prompt's outcome that the prompt hook decided while
// another hook held the session's burn lock (the burn hook holds it while it
// reads the transcript). It is left beside the burn state as
// <id>.json.deferred.<nanos>-<nonce> and applied by the next lock holder
// (withBurnState) and by unlocked readers (readBurnSnapshot), so a delivered
// one-shot cron is still used up and the guard's counts still move: a
// person's prompt lifts a stop, automation's starts the counts again
// (2888.5 / c8273).
type guardDeferred struct {
	At     time.Time `json:"at"`
	ByAuto bool      `json:"by_auto,omitempty"`
	// Apply: run applyGuardPrompt for this prompt, as the locked path would.
	Apply bool `json:"apply,omitempty"`
	// CronSum / CronAt: the one-shot cron this prompt delivered, to use up.
	CronSum string    `json:"cron_sum,omitempty"`
	CronAt  time.Time `json:"cron_at,omitzero"`
}

const guardDeferredMark = ".deferred."

var guardDeferredSeq atomic.Uint64

// nextGuardDeferredKey chooses a (stamp, seq) pair strictly greater than any
// pending deferred prompt file beside path and monotonic within this process,
// so pendingGuardPrompts applies outcomes in submission order even when two
// prompts share the same timestamp (frozen clock, coarse timer, or NTP step).
func nextGuardDeferredKey(path string, at time.Time) (int64, uint64) {
	stamp := max(at.UnixNano(), 0)
	seq := guardDeferredSeq.Add(1)
	prefix := path + guardDeferredMark
	files, _ := filepath.Glob(prefix + "*")
	var maxStamp int64
	var maxSeq uint64
	var haveExisting bool
	for _, f := range files {
		rest := strings.TrimPrefix(f, prefix)
		parts := strings.SplitN(rest, "-", 3)
		if len(parts) < 2 {
			continue
		}
		fStamp, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			continue
		}
		var fSeq uint64
		if len(parts) == 3 {
			fSeq, _ = strconv.ParseUint(parts[1], 10, 64)
		}
		if !haveExisting || fStamp > maxStamp || (fStamp == maxStamp && fSeq > maxSeq) {
			maxStamp, maxSeq, haveExisting = fStamp, fSeq, true
		}
	}
	if haveExisting {
		if stamp < maxStamp {
			stamp = maxStamp
			if seq <= maxSeq {
				seq = maxSeq + 1
			}
		} else if stamp == maxStamp && seq <= maxSeq {
			seq = maxSeq + 1
		}
	}
	return stamp, seq
}

// deferGuardPrompt leaves d for the next holder of the session's burn lock.
func (c *cli) deferGuardPrompt(session string, d guardDeferred) {
	path := c.burnPath(session)
	if path == "" {
		return
	}
	b, err := json.Marshal(d)
	if err != nil {
		return
	}
	stamp, seq := nextGuardDeferredKey(path, d.At)
	name := fmt.Sprintf("%s%s%020d-%020d-%s", path, guardDeferredMark, stamp, seq, newNonce())
	// The temporary name sits outside the glob pendingGuardPrompts reads, so
	// a reader never sees a half-written outcome.
	_ = os.MkdirAll(filepath.Dir(name), 0o700)
	tmp := filepath.Join(filepath.Dir(name), ".tmp-"+filepath.Base(name))
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, name)
	}
}

// pendingGuardPrompts lists the deferred prompt outcomes beside the burn
// state at path, oldest first: files are every one found (an unreadable one
// too, so it is cleared), ds the readable outcomes.
func pendingGuardPrompts(path string) (files []string, ds []guardDeferred) {
	files, _ = filepath.Glob(path + guardDeferredMark + "*")
	slices.Sort(files)
	for _, f := range files {
		var d guardDeferred
		if readJSON(f, &d) == nil {
			ds = append(ds, d)
		}
	}
	return files, ds
}

// applyGuardDeferred applies deferred prompt outcomes to st, in order.
func applyGuardDeferred(st *burnState, ds []guardDeferred, policy *guardPolicyCopy, hold *guardHoldCopy) {
	for _, d := range ds {
		if d.CronSum != "" {
			if i := slices.IndexFunc(st.Crons, func(cr guardCron) bool {
				return !cr.Recurring && cr.Sum == d.CronSum && cr.At.Equal(d.CronAt)
			}); i >= 0 {
				st.Crons = slices.Delete(st.Crons, i, i+1)
			}
		}
		if d.Apply {
			cost := st.Tree.totals().Cost
			if st.Guard == nil {
				st.Guard = &guardLocal{LastCost: cost}
			}
			var refusal string
			applyGuardPrompt(st.Guard, policy, hold, d.At, cost, d.ByAuto, &refusal)
		}
	}
}

// readBurnSnapshot reads the session's burn state without its lock, with
// any deferred prompt outcomes applied; ok is false when the state file
// can't be read.
func (c *cli) readBurnSnapshot(session string, policy *guardPolicyCopy, hold *guardHoldCopy) (st burnState, ok bool) {
	path := c.burnPath(session)
	if path == "" {
		return st, false
	}
	ok = readJSON(path, &st) == nil
	if st.Tree == nil {
		st.Tree = newBurnTree()
	}
	if _, ds := pendingGuardPrompts(path); len(ds) > 0 {
		applyGuardDeferred(&st, ds, policy, hold)
	}
	return st, ok
}

// burnStopRule is the rule that stopped st's session, if one did and the
// guard as it is now still calls for it.
func burnStopRule(st *burnState, policy *guardPolicyCopy, hold *guardHoldCopy, now time.Time) string {
	if st.Guard == nil || st.Guard.Stopped == "" || !st.Guard.stopStands(policy, hold, now, st.Tree.totals().Cost) {
		return ""
	}
	return st.Guard.Stopped
}

// guardCronDue: cr is a scheduled prompt with digest sum that may be firing
// at now. A one-shot with a known FireAt cannot fire early, so an earlier
// prompt with the same text is a person typing and must not consume it.
func guardCronDue(cr guardCron, sum string, now time.Time) bool {
	return cr.Sum == sum && (cr.Recurring || cr.FireAt.IsZero() || !now.Before(cr.FireAt.Add(-cronFireSkew)))
}

// guardUserPrompt notes a prompt that was neither an autopilot prompt nor
// Waypoint's own housekeeping. Inside a headless runner job (!personCanType:
// inRunnerJob or WAYPOINT_HEADLESS) no person can type, so every prompt is
// automation's. Scheduled wake-ups (CronCreate / ScheduleWakeup) and any
// prompt matching startPromptSumEnv (including a resubmitted launch prompt)
// also stay automation's; when that refuses one on a stopped session, the
// refusal says so (guardMatchRefusal), since a person may have typed the same
// words. A nested session (nestedSession: a `claude -p` an agent ran) under
// WAYPOINT_UNATTENDED / WAYPOINT_FOLLOWUP keeps its first prompt automation's. Any other prompt is a person typing,
// including the first one into an autopilot tmux/--rc session or an attached
// background session (2902.11 / 3081.4): it takes the session back and lifts
// any stop.
func (c *cli) guardUserPrompt(session, prompt string) (refusal string, byAuto bool) {
	if !personCanType() {
		return c.guardPrompt(session, true), true
	}
	sum := promptSum(prompt)
	startSum := os.Getenv(startPromptSumEnv)
	// A fresh nested session that inherited the unattended marks keeps its
	// first prompt automation's; nobody types into it.
	nested := (os.Getenv("WAYPOINT_FOLLOWUP") != "" || os.Getenv("WAYPOINT_UNATTENDED") == "1") && nestedSession(session)
	now := burnNow()
	policy, hold := c.guardNow(now)
	ran := false
	c.withBurnState(session, func(st *burnState) bool {
		ran = true
		cost := st.Tree.totals().Cost
		if st.Guard == nil {
			st.Guard = &guardLocal{LastCost: cost}
		}
		g := st.Guard
		pruned := pruneGuardCrons(st.Crons, now)
		cronMutated := len(pruned) != len(st.Crons)
		st.Crons = pruned
		if idx := slices.IndexFunc(st.Crons, func(cr guardCron) bool { return guardCronDue(cr, sum, now) }); idx >= 0 {
			byAuto = true
			cr := st.Crons[idx]
			changed := false
			if c.guardActive(session) || g.Stopped != "" {
				changed = applyGuardPrompt(g, policy, hold, now, cost, true, &refusal)
			}
			if refusal != "" {
				refusal = guardMatchRefusal(refusal)
			}
			// Only consume a one-shot once it is actually delivered (refusal == "");
			// while a stop refuses it, keep the record so a person typing the same
			// text cannot delete it and let the real wake-up later lift the stop
			// (2895.1 / 2902.8).
			if !cr.Recurring && refusal == "" {
				st.Crons = slices.Delete(st.Crons, idx, idx+1)
				cronMutated = true
			}
			return changed || cronMutated
		}
		switch {
		case startSum != "" && startSum == sum:
			byAuto = true
		case nested:
			byAuto = g.AutoAt.IsZero() && !g.Person && g.Stopped == ""
		}
		changed := applyGuardPrompt(g, policy, hold, now, cost, byAuto, &refusal)
		if refusal != "" {
			refusal = guardMatchRefusal(refusal)
		}
		return changed || cronMutated
	})
	if !ran && c.burnPath(session) != "" {
		// Burn lock timed out: decide from an unlocked snapshot, as the locked
		// path above would, so definite automation (resubmitted launch prompt
		// or due scheduled cron) is still refused on a stopped session and a
		// fresh unattended session keeps its Unattended mark (2902.4). What
		// the locked path would have written (the delivered one-shot used up,
		// the guard's counts moved, a person's prompt lifting a stop) is left
		// for the next lock holder (guardDeferred, c8273).
		st, readOK := c.readBurnSnapshot(session, policy, hold)
		d := guardDeferred{At: now, Apply: true}
		crons := pruneGuardCrons(st.Crons, now)
		idx := slices.IndexFunc(crons, func(cr guardCron) bool { return guardCronDue(cr, sum, now) })
		switch {
		case idx >= 0 || (startSum != "" && startSum == sum):
			if rule := burnStopRule(&st, policy, hold, now); rule != "" {
				return guardMatchRefusal(guardStopRefusal(rule)), true
			}
			d.ByAuto = true
			if idx >= 0 {
				cr := crons[idx]
				d.Apply = c.guardActive(session) || (st.Guard != nil && st.Guard.Stopped != "")
				if !cr.Recurring {
					d.CronSum, d.CronAt = cr.Sum, cr.At
				}
			}
		case nested:
			d.ByAuto = !readOK || st.Guard == nil || (st.Guard.AutoAt.IsZero() && !st.Guard.Person && st.Guard.Stopped == "")
		}
		c.deferGuardPrompt(session, d)
		return "", d.ByAuto
	}
	return refusal, byAuto
}

// nestedSession: session was started from a command another Claude Code
// session ran (a `claude -p` an agent started), so nobody types into it. Every
// command a session runs carries its id (WAYPOINT_SESSION, which
// rememberSession writes to CLAUDE_ENV_FILE, and CLAUDE_CODE_SESSION_ID), and a
// child inherits it, while a session's own hooks see neither, or their own id:
// Waypoint's launchers drop both (sessionEnv, bgSessionEnv) or set the new
// session's (autopilotEnv). This is what lets a person's first prompt into an
// autopilot or attached session count as theirs (2902.11 / 3081.4). A session
// autopilot cleared (/clear: a new id under the old WAYPOINT_SESSION) reads as
// nested until its first prompt, as every fresh unattended session used to.
func nestedSession(session string) bool {
	for _, k := range harness.SessionEnvVars {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" && v != session && harness.SanitizeSessionID(v) != session {
			return true
		}
	}
	return false
}

// takeScheduledOrStartPrompt reports whether prompt matches the session's
// automated launch prompt (WAYPOINT_START_PROMPT_SUM) or a due scheduled cron,
// and consumes a matched one-shot cron so a person typing the same `/wp exe`
// command later is not falsely refused (c12225; matches pastedPromptKey and
// takeRunnerMessage).
func (c *cli) takeScheduledOrStartPrompt(session, prompt string) bool {
	sum := promptSum(prompt)
	if startSum := strings.TrimSpace(os.Getenv(startPromptSumEnv)); startSum != "" && startSum == sum {
		return true
	}
	if session == "" || c.burnPath(session) == "" {
		return false
	}
	now := burnNow()
	matched := false
	ran := false
	c.withBurnState(session, func(st *burnState) bool {
		ran = true
		pruned := pruneGuardCrons(st.Crons, now)
		mutated := len(pruned) != len(st.Crons)
		st.Crons = pruned
		idx := slices.IndexFunc(st.Crons, func(cr guardCron) bool { return guardCronDue(cr, sum, now) })
		if idx < 0 {
			return mutated
		}
		matched = true
		if !st.Crons[idx].Recurring {
			st.Crons = slices.Delete(st.Crons, idx, idx+1)
			mutated = true
		}
		return mutated
	})
	if ran {
		return matched
	}
	// Burn lock timed out: check unlocked snapshot and defer one-shot removal
	// to the next lock holder without mutating guard turn counters (Apply: false).
	policy, hold := c.guardNow(now)
	st, ok := c.readBurnSnapshot(session, policy, hold)
	if !ok {
		return false
	}
	crons := pruneGuardCrons(st.Crons, now)
	idx := slices.IndexFunc(crons, func(cr guardCron) bool { return guardCronDue(cr, sum, now) })
	if idx < 0 {
		return false
	}
	if !crons[idx].Recurring {
		c.deferGuardPrompt(session, guardDeferred{At: now, CronSum: crons[idx].Sum, CronAt: crons[idx].At})
	}
	return true
}

// guardMatchRefusal is refusal for a prompt that counted as automation's only
// because its words match a prompt the session scheduled, was started with or
// was sent: a person may have typed the same words, and other words get
// through (3081.3).
func guardMatchRefusal(refusal string) string {
	return refusal + " If you typed this yourself, put it in other words: it has the same words as a prompt this session scheduled, was started with or was sent by Waypoint, so it counted as automation's."
}

// personCanType: a person can type into this session — their own (including
// a wp start task session), an autopilot session in tmux or Remote Control,
// or a background session they attached to. Into a headless runner job
// (WAYPOINT_RUNNER_JOB / WAYPOINT_SLOT_WAITS / WAYPOINT_HEADLESS) nobody
// types: its prompts are all automation's.
func personCanType() bool {
	return !inRunnerJob() && os.Getenv(headlessJobEnv) == ""
}

// guardStopped is the rule that stopped the session, if one did and the
// guard as it is now still calls for it.
// Prompt outcomes still waiting for the burn lock count: a person's prompt
// the lock held up has already lifted the stop.
func (c *cli) guardStopped(session string) string {
	if c.burnPath(session) == "" {
		return ""
	}
	now := burnNow()
	policy, hold := c.guardNow(now)
	st, ok := c.readBurnSnapshot(session, policy, hold)
	if !ok {
		return ""
	}
	return burnStopRule(&st, policy, hold, now)
}
