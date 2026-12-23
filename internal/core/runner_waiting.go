package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// RequestLaneSlots, MessageLaneSlots and GatewayLaneSlots are how many jobs
// of LaneRequest, LaneMessage and LaneGateway a runner runs at once, each
// beside its other jobs (the runner's requestSlots, messageSlots and
// gatewaySlots). A gateway job mostly waits on remote HTTP polls, so a single
// runner can hold up to GatewayLaneSlots concurrently while server-side active
// slot accounting and gateway backpressure bound real gateway execution (WP-2362).
const (
	RequestLaneSlots = 2
	MessageLaneSlots = 8
	GatewayLaneSlots = 16
)

// LightLaneSlots is the most reviews and audits a runner with FeatureLightLane
// runs at once, beside its heavy jobs (the runner's lightSlots; see
// lightPlaces).
const LightLaneSlots = 3

// sideLane: a lane with slots of its own, whose jobs wait only for each other.
// The agent lane's places are the runner's own --max-agents (see agentPlaces).
func sideLane(l string) bool {
	return l == LaneRequest || l == LaneMessage || l == LaneGateway || l == LaneAgent
}

// agentPlaces is how many agent jobs runner r runs at once: its last report,
// else the default.
func agentPlaces(c *RunnerCapacity) int {
	if c != nil && c.MaxAgents > 0 {
		return c.MaxAgents
	}
	return DefaultMaxAgents
}

// lightPlaces is how many reviews and audits a runner with FeatureLightLane
// runs at once: its last report (fewer than LightLaneSlots where it can't
// measure memory), else LightLaneSlots.
func lightPlaces(c *RunnerCapacity) int {
	if c != nil && c.MaxLight > 0 {
		return c.MaxLight
	}
	return LightLaneSlots
}

// sideLaneOn is sideLane on runner r: the light lane is one when r's wp has
// FeatureLightLane.
func sideLaneOn(r *Runner, l string) bool {
	return sideLane(l) || l == LaneLight && slices.Contains(r.Features, FeatureLightLane)
}

// sideLaneSlots is how many jobs side lane l runs at once.
func sideLaneSlots(l string) int {
	switch l {
	case LaneRequest:
		return RequestLaneSlots
	case LaneMessage:
		return MessageLaneSlots
	case LaneGateway:
		return GatewayLaneSlots
	case LaneLight:
		return LightLaneSlots
	}
	return 0
}

// jobWaiting is what job id waits for while it is queued; "" otherwise.
func (s *Service) jobWaiting(ctx context.Context, id int64) string {
	j, err := scanJob(s.db.R.QueryRowContext(ctx, `SELECT `+jobCols+` FROM runner_jobs j LEFT JOIN users cu ON cu.id = j.created_by WHERE j.id = ?`, id))
	if err != nil || j.State != "queued" {
		return ""
	}
	return s.queuedWhy(ctx, j)
}

// queuedWhy says what a queued job is waiting for.
func (s *Service) queuedWhy(ctx context.Context, j *RunnerJobInfo) string {
	mine, online, err := s.runnersFor(ctx, j)
	if err != nil {
		return ""
	}
	switch {
	case len(mine) == 0:
		return "No runner can take this job."
	case len(online) == 0:
		if len(mine) == 1 {
			return "Waiting for " + mine[0].Name + " to come online."
		}
		return "Waiting for one of your runners to come online."
	}
	if j.needs.cli == GatewayCLI {
		st, err := s.gatewaySlotState(ctx)
		switch {
		case err != nil:
		case st.backpressure:
			why := st.backpressureKind
			if why == "" {
				why = "busy"
			}
			return fmt.Sprintf("The gateway asked to wait (%s) until %s; a runner takes this one then.", why, st.backpressureUntil.UTC().Format("15:04 UTC"))
		case st.active >= st.effectiveLimit():
			return fmt.Sprintf("The gateway runs %d of Waypoint's audits at once and %d are running; a runner takes this one when one ends.", st.effectiveLimit(), st.active)
		case st.active+st.queuedAtGateway >= st.maxTotal:
			return fmt.Sprintf("The gateway lane holds %d active and %d queued tasks (ceiling %d); a runner takes this one when one frees.", st.active, st.queuedAtGateway, st.maxTotal)
		case j.needs.source == prepAgentSource && st.active >= st.effectiveLimit()-prepAgentReserve:
			return fmt.Sprintf("A prep trial leaves the gateway's last %d task places to audits and %d audits are running; a runner takes it when one ends.", prepAgentReserve, st.active)
		}
	}
	if j.Kind == JobAudit && j.Source == auditSource && s.panelDeferralsQ(s.db.R).defers(ctx, j.ID) {
		return "Waiting for a sibling audit's Haiku panel to finish so this audit can reuse its leads."
	}
	if h := s.jobQuotaHold(ctx, j.ID, j.OwnerID, j.Kind, j.Source, j.needs.cli); h != nil {
		return jobQuotaWaitText(h, s.now())
	}
	if _, deferring := s.babysitJobLiveSessionQ(ctx, s.db.R, j.ID); deferring {
		return "Waiting for the agent session working on this pull request's branch to finish."
	}
	if _, deferring := s.babysitJobOverlapApplyQ(ctx, s.db.R, j.ID); deferring {
		return "Waiting for PR overlap reconciliation applying changes on this pull request's branch to finish."
	}
	if j.Source == prReconcileSource {
		if _, deferring := s.reconcileJobLiveSessionQ(ctx, s.db.R, j.ID); deferring {
			return "Waiting for the agent session working on the branch this reconciliation pushes to."
		}
		if _, deferring := s.reconcileJobBabysitPushQ(ctx, s.db.R, j.ID); deferring {
			return "Waiting for the active babysit job pushing to this pull request's branch to finish."
		}
	}
	var busy []string
	for _, r := range online {
		why, err := s.runnerBusyWith(ctx, r, j)
		if err != nil {
			return "Waiting for a free runner."
		}
		busy = append(busy, why)
	}
	out := strings.Join(busy, " ")
	switch ahead, err := s.jobsAhead(ctx, j, online); {
	case err != nil:
	case ahead == 0:
		out += " This job is next."
	case ahead == 1:
		out += " One job is ahead of this one."
	default:
		out += fmt.Sprintf(" %d jobs are ahead of this one.", ahead)
	}
	return out
}

// aheadOf is jobsAhead for queued job j among the runners online that may
// take it, or -1 when that can't be read.
func (s *Service) aheadOf(ctx context.Context, j *RunnerJobInfo) int {
	_, online, err := s.runnersFor(ctx, j)
	if err != nil {
		return -1
	}
	n, err := s.jobsAhead(ctx, j, online)
	if err != nil {
		return -1
	}
	return n
}

// runnersFor lists the owner's runners that may take queued job j, and of
// them those online.
func (s *Service) runnersFor(ctx context.Context, j *RunnerJobInfo) (mine, online []*Runner, err error) {
	all, err := s.ownerRunners(ctx, j.OwnerID)
	if err != nil {
		return nil, nil, err
	}
	for _, r := range all {
		if (j.TargetRunnerID == nil || *j.TargetRunnerID == r.ID) && runnerCanTake(r, j.needs) {
			mine = append(mine, r)
			if r.Online {
				online = append(online, r)
			}
		}
	}
	return mine, online, nil
}

const runnerBusyWithSQL = `SELECT kind, source, cli FROM runner_jobs WHERE runner_id = ? AND state = 'running' ORDER BY started_at, id`

// runnerBusyWith says what keeps r from taking j now: the jobs it runs in
// j's lane, and the limit they reach (its load governor's, from its last
// capacity report, or --max-jobs).
func (s *Service) runnerBusyWith(ctx context.Context, r *Runner, j *RunnerJobInfo) (string, error) {
	rows, err := s.db.R.QueryContext(ctx, runnerBusyWithSQL, r.ID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	lane := laneOn(r, j.needs)
	var doing []string
	all, inLane, agents := 0, 0, 0
	for rows.Next() {
		var kind, source, cli string
		if err := rows.Scan(&kind, &source, &cli); err != nil {
			return "", err
		}
		l := laneOn(r, jobNeeds{kind: kind, source: source, cli: cli})
		if l == lane {
			inLane++
		}
		if !sideLaneOn(r, l) {
			all++
		}
		if l == LaneAgent {
			agents++
		}
		if l == lane || !sideLaneOn(r, lane) && !sideLaneOn(r, l) {
			doing = append(doing, jobNoun(kind, source))
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	c := s.capacityOf(r.ID)
	if c != nil && c.DrainingFor != "" {
		if !c.DrainingLight {
			if lane == LaneLight && c.LightStopped != "" {
				// Memory may be all that keeps a light-open drain shut
				// (WP-2415): say so too.
				return fmt.Sprintf("%s is draining to restart on wp %s and takes no new jobs until its running work finishes; its light lane is also stopped while memory is short (%s).", r.Name, c.DrainingFor, c.LightStopped), nil
			}
			return fmt.Sprintf("%s is draining to restart on wp %s and takes no new jobs until its running work finishes.", r.Name, c.DrainingFor), nil
		}
		if lane != LaneLight {
			return fmt.Sprintf("%s is draining to restart on wp %s and only takes light audits/reviews until its running agent jobs finish.", r.Name, c.DrainingFor), nil
		}
	}
	places := sideLaneSlots(lane)
	switch lane {
	case LaneAgent:
		places = agentPlaces(c)
	case LaneLight:
		places = lightPlaces(c)
	}
	stopped := lane == LaneAgent && c != nil && c.AgentsStopped != "" || lane == LaneLight && c != nil && c.LightStopped != ""
	why := ""
	if c != nil {
		why = c.AgentsStopped
		if lane == LaneLight {
			why = c.LightStopped
		}
	}
	if lane == LaneLight && stopped && len(doing) == 0 {
		return fmt.Sprintf("%s takes no more reviews or audits while memory is short (%s).", r.Name, why), nil
	}
	// holding are the agent jobs in a test slot, which count against the heavy
	// and light jobs' limits: the last report's, and no more than still run.
	holding := 0
	if c != nil && !sideLaneOn(r, lane) {
		holding = min(c.AgentSlots, agents)
	}
	// filled is what the lane's own limit counts.
	filled := inLane
	if lane == LaneHeavy {
		filled += holding
	}
	all += holding
	blocked := holding > 0 && (c.Level == "overloaded" || all >= c.Max || lane == LaneHeavy && filled >= c.Limit)
	if !stopped && !blocked && (len(doing) == 0 || sideLaneOn(r, lane) && inLane < places) {
		return r.Name + " is online and should take it within seconds.", nil
	}
	running := "it is running no other job."
	if len(doing) > 0 {
		running = "it is running " + listJobs(doing) + "."
	}
	if holding > 0 {
		verb := "s"
		if holding != 1 {
			verb = ""
		}
		note := fmt.Sprintf("%d agent job%s hold%s a test slot, which counts as a heavy job while it does.", holding, plural(holding), verb)
		if len(doing) > 0 {
			running += " " + note
		} else {
			running = note
		}
	}
	switch {
	case stopped && inLane < places && lane == LaneLight:
		return fmt.Sprintf("%s takes no more reviews or audits while memory is short (%s); %s", r.Name, why, running), nil
	case stopped && inLane < places:
		return fmt.Sprintf("%s takes no more agent jobs while memory is short (%s); %s", r.Name, why, running), nil
	case lane == LaneLight && sideLaneOn(r, lane):
		return fmt.Sprintf("%s runs up to %d review%s or audit%s at once beside its heavy jobs; %s", r.Name, places, plural(places), plural(places), running), nil
	case lane == LaneAgent:
		return fmt.Sprintf("%s runs up to %d agent job%s at once (--max-agents); %s", r.Name, places, plural(places), running), nil
	case lane == LaneRequest:
		return fmt.Sprintf("%s runs %d approved commands, changes or session messages at once beside its other jobs; %s", r.Name, RequestLaneSlots, running), nil
	case lane == LaneMessage:
		return fmt.Sprintf("%s types %d session messages or review prompts at once beside its other jobs; %s", r.Name, MessageLaneSlots, running), nil
	case lane == LaneGateway:
		return fmt.Sprintf("%s runs %d audits through the gateway at once beside its other jobs; %s", r.Name, GatewayLaneSlots, running), nil
	case c != nil && c.Level == "overloaded":
		one := "one job"
		if sideLaneOn(r, LaneLight) {
			one = "one heavy job"
		}
		return fmt.Sprintf("%s is overloaded (%s), so it runs %s at a time; %s", r.Name, c.Reason, one, running), nil
	case c != nil && c.Level != "" && filled >= c.Limit && c.Limit < c.Max:
		why := ""
		if c.Reason != "" {
			why = " (" + c.Reason + ")"
		}
		state := "for now"
		if c.Level == "busy" {
			state = "while it is busy"
		}
		return fmt.Sprintf("%s takes %d %s job%s at once %s%s; %s", r.Name, c.Limit, lane, plural(c.Limit), state, why, running), nil
	}
	m := r.MaxJobs
	if c != nil && c.Max > 0 {
		m = c.Max
	}
	if m > 0 && all >= m {
		return fmt.Sprintf("%s runs up to %d job%s at once; %s", r.Name, m, plural(m), running), nil
	}
	return r.Name + " is online and no configured limit is reached; " + running, nil
}

// jobNoun names a running job for a person: what started it.
func jobNoun(kind, source string) string {
	switch source {
	case babysitSource:
		return "babysit round"
	case autopilotSource:
		return "autopilot step"
	case autopilotReviewSource:
		return "adversarial review prompt"
	case auditSource:
		return "audit"
	case "request_cell":
		return "approved command"
	case "request_apply":
		return "approved change"
	case "automation_step":
		return "automation step"
	case "bot_run":
		return "review bot run"
	case "kit_rollout":
		return "kit rollout"
	case cacheWarmSource:
		return "keep-warm ping"
	case reviewCompactSource:
		return "review compaction"
	case deferredCompactSource:
		return "compaction before an offer"
	case prepAgentSource:
		return "prep trial"
	case sessionMessageSource, sessionBatchSource:
		return "session message"
	}
	switch kind {
	case JobSession:
		return "session start"
	case JobReview:
		return "review"
	case JobAgent:
		return "agent job"
	case JobAudit:
		return "audit"
	case JobApply:
		return "change"
	case JobObjective:
		return "objective reading"
	}
	return kind + " job"
}

// listJobs says how many of each, in the order they started: "a babysit
// round and 2 audits".
func listJobs(nouns []string) string {
	var order []string
	n := map[string]int{}
	for _, x := range nouns {
		if n[x] == 0 {
			order = append(order, x)
		}
		n[x]++
	}
	var p []string
	for _, x := range order {
		switch {
		case n[x] > 1:
			p = append(p, fmt.Sprintf("%d %ss", n[x], x))
		case strings.ContainsRune("aeiou", rune(x[0])):
			p = append(p, "an "+x)
		default:
			p = append(p, "a "+x)
		}
	}
	if len(p) > 3 {
		rest := 0
		for _, x := range order[2:] {
			rest += n[x]
		}
		p = append(p[:2:2], fmt.Sprintf("%d other jobs", rest))
	}
	if len(p) == 1 {
		return p[0]
	}
	return strings.Join(p[:len(p)-1], ", ") + " and " + p[len(p)-1]
}

// sameClaimPool reports whether jobs a and b compete for the same slots on r:
// either they run in the same lane, or neither runs in a side lane so both
// draw from the runner's shared --max-jobs pool (matching runnerBusyWith).
func sameClaimPool(r *Runner, a, b jobNeeds) bool {
	la, lb := laneOn(r, a), laneOn(r, b)
	return la == lb || (!sideLaneOn(r, la) && !sideLaneOn(r, lb))
}

// jobsAhead counts the queued jobs a runner of online takes before j, in exact
// agreement with claimOrder and queuedFrontRounds: in j's pool on an online
// runner, urgent jobs (urgent pull requests' rounds and urgent pull requests'
// or pre-PR tasks' audits, WP-2287) first, then the rounds at the front of a
// merge line in queuedFrontRounds's order (WP-1618), then every other non-audit
// job, then non-urgent audits of armed open/draft pull requests (WP-2349),
// then other non-urgent pull request audits, then other non-urgent audits,
// oldest first within each tier. Jobs claimable passes over for now (an audit
// waiting for a sibling's panel, a babysit round waiting for a live session)
// aren't ahead.
func (s *Service) jobsAhead(ctx context.Context, j *RunnerJobInfo, online []*Runner) (int, error) {
	front, err := s.queuedFrontRounds(ctx, j.OwnerID)
	if err != nil {
		return 0, err
	}
	place := map[int64]int{}
	for i, f := range front {
		place[f.id] = i
	}
	tier := func(audit, armedPRAudit, prAudit, urgent bool, id int64) int {
		switch _, isFront := place[id]; {
		case urgent:
			return 0
		case isFront:
			return 1
		case !audit:
			return 2
		case armedPRAudit:
			return 3
		case prAudit:
			return 4
		}
		return 5
	}
	var urgent, armedPRAudit, prAudit bool
	// #nosec G202 -- fixed SQL fragments; values are bound
	if err := s.db.R.QueryRowContext(ctx, `SELECT `+urgentJob+`, `+armedPRAuditJob+`, `+prAuditJob+` FROM runner_jobs WHERE id = ?`, j.ID).Scan(&urgent, &armedPRAudit, &prAudit); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	mine := tier(j.Kind == JobAudit, armedPRAudit, prAudit, urgent, j.ID)
	// #nosec G202 -- fixed SQL fragments; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, kind, source, label, dir, cli, `+jobFeatureCol+`, target_runner_id, coalesce(project_id, 0), `+urgentJob+`, `+armedPRAuditJob+`, `+prAuditJob+` FROM runner_jobs
		WHERE owner_id = ? AND state = 'queued' AND id != ? ORDER BY id LIMIT 1000`, j.OwnerID, j.ID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type aheadCand struct {
		id        int64
		kind      string
		source    string
		cli       string
		projectID int64
		isAudit   bool
		isBabysit bool
	}
	var cands []aheadCand
	for rows.Next() {
		var id, projectID int64
		var n jobNeeds
		var target sql.NullInt64
		var u, armedPrA, prA bool
		if err := rows.Scan(&id, &n.kind, &n.source, &n.label, &n.dir, &n.cli, &n.feature, &target, &projectID, &u, &armedPrA, &prA); err != nil {
			return 0, err
		}
		t := tier(n.kind == JobAudit, armedPrA, prA, u, id)
		before := t < mine
		if t == mine {
			if t == 1 {
				before = place[id] < place[j.ID]
			} else {
				before = id < j.ID
			}
		}
		if !before {
			continue
		}
		if slices.ContainsFunc(online, func(r *Runner) bool {
			return (!target.Valid || target.Int64 == r.ID) && runnerCanTake(r, n) && sameClaimPool(r, n, j.needs)
		}) {
			cands = append(cands, aheadCand{
				id: id, kind: n.kind, source: n.source, cli: n.cli, projectID: projectID,
				isAudit:   n.kind == JobAudit && n.source == auditSource,
				isBabysit: isBabysitPushJob(n.source, n.kind),
			})
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	_ = rows.Close()
	deferrals := s.panelDeferralsQ(s.db.R)
	qHold := s.newClaudeQuotaCache(s.db.R, j.OwnerID)
	ahead := 0
	for _, c := range cands {
		if held, err := qHold.held(ctx, c.kind, c.source, c.cli, c.projectID); err == nil && held {
			continue
		}
		if c.isAudit && deferrals.defers(ctx, c.id) {
			continue
		}
		if c.isBabysit {
			if _, deferring := s.babysitJobLiveSessionQ(ctx, s.db.R, c.id); deferring {
				continue
			}
			if _, deferring := s.babysitJobOverlapApplyQ(ctx, s.db.R, c.id); deferring {
				continue
			}
		}
		if c.source == prReconcileSource {
			if _, deferring := s.reconcileJobLiveSessionQ(ctx, s.db.R, c.id); deferring {
				continue
			}
			if _, deferring := s.reconcileJobBabysitPushQ(ctx, s.db.R, c.id); deferring {
				continue
			}
		}
		ahead++
	}
	return ahead, nil
}
