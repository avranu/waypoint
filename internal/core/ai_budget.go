package core

import (
	"context"
	"errors"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
)

// What the AI gateway asks Waypoint to wait for (WP-373, WP-412). The
// gateway enforces its own limits; Waypoint keeps no budget of its own and
// does what the gateway says:
//
//   - a daily-limit 429 ("insufficient_quota") is the key's: every caller of
//     the gateway waits until its Retry-After, or the next 00:00 UTC, where
//     each retry used to spend a request more and fail again. A parked key's
//     usage is read again now and then (GET /v1/key), so a raised limit ends
//     the wait early;
//   - any other answer with a Retry-After that the HTTP client doesn't wait
//     out itself (a pool's fair share, every candidate cooling down) parks
//     requests for the same models until then; other models' requests go on,
//     so the screen's free models running dry doesn't stop reviews.
//
// A wait is not a failed try: nothing more was sent, and callers retry after
// it.
const (
	// aiParkedCheck is how often a parked key's usage is read again, in case
	// its limit was raised.
	aiParkedCheck = 10 * time.Minute
	// maxGatewayWait is the longest Retry-After believed: a key's day ends
	// within a day, so a longer one is a fault and counts as no wait.
	maxGatewayWait = 24 * time.Hour
	// maxBusyWait caps how long a non-quota Retry-After ("busy": 503 cooling
	// down, no_model_at_bar, rate limits) or surplus refusal (503 no_surplus,
	// 429, 4xx) parks asks before Waypoint probes the gateway again. Multi-hour
	// breaker/upstream rests can end early on a gateway deploy, breaker reset,
	// new free model, or pacing upgrade, and an hourly probe is negligible
	// against the gateway's daily limit (WP-2159). Not botBusyWaitMax, which
	// bounds how long a bot run is requeued for such waits.
	maxBusyWait = time.Hour
	// noBarCooldownWait is how long an isolated free-bar caller backs off when
	// the gateway reports transient candidate-cooldown no_model_at_bar without
	// a Retry-After header (such as an SSE stream error after HTTP 200 headers
	// were flushed, or a 503 omitting Retry-After; WP-2951). Explicit gateway
	// Retry-After headers still govern up to maxBusyWait; 5m aligns with
	// requestReviewRetryAfter while avoiding 1-minute sweep storms.
	noBarCooldownWait = 5 * time.Minute
)

// keyUsageLLM is an LLM client that can read a gateway key's limits.
type keyUsageLLM interface {
	// KeyUsage is the key's requests-per-day limit (0 for none) and the
	// requests it has made today (UTC).
	KeyUsage(ctx context.Context, p *AIProvider) (limit, used int, err error)
}

// aiWaitError: the gateway can't be asked until `until`: the key's daily
// limit is spent ("quota"), the gateway asked this task to wait ("busy"), no
// spare capacity is left for optional work ("surplus"), or a local runner is
// draining ("draining"). Any other kind reads as a quota wait.
// Nothing was sent, so callers don't count it as a failed try.
type aiWaitError struct {
	until time.Time
	why   string
}

// dailyLimitWaitText starts the error of a wait parked on the key's daily
// quota reset.
const dailyLimitWaitText = "the AI key's daily request limit is used up"

func (e *aiWaitError) Error() string {
	at := e.until.UTC().Format("15:04 UTC")
	switch e.why {
	case "busy":
		return "the AI gateway asked to wait; it is asked again at " + at
	case "draining":
		return "local confined runners are draining; retrying at " + at
	case "surplus":
		return "the AI gateway has no spare capacity for optional work; it is asked again at " + at
	}
	return dailyLimitWaitText + "; it resets at " + at
}

// Unwrap makes it a validation error to the API: the person is told why.
func (e *aiWaitError) Unwrap() error { return &InvalidError{Msg: e.Error()} }

// aiBudget is what the Service knows of the gateway's waits.
type aiBudget struct {
	mu           sync.Mutex
	parked       map[int64]aiPark
	busy         map[askPark]busyPark
	unavailCount map[modelKey]int
	jevFails     map[int64]jevFailState
}

type modelKey struct {
	pid   int64
	model string
}

// jevFailState tracks consecutive /v1/systemone outage bursts per provider.
// epoch increments on every counted failure or reset so concurrent failures
// from one in-flight wave (e.g. decideAgain's parallel samples) count once,
// and stale failures completing after a later recovery are ignored (c11451).
type jevFailState struct {
	count int
	epoch uint64
}

type aiPark struct{ until, checked time.Time }

// askPark is one gateway provider's answer to a request that asked for
// names (a model, then its fallbacks): its Retry-After is theirs, and
// another request's candidates may well be free.
//
// A surplus request's wait holds surplus requests only (WP-906): the gateway
// refusing spare-capacity work says nothing about normal work. names ""
// under prioritySurplus is every surplus request to the provider: a
// refusal is about spare capacity, not about the models asked.
type askPark struct {
	pid       int64
	names     string
	priority  string
	floorTask string // non-empty only for floorMiss parks so one task's stricter bar never parks another task sharing the same route
}

type busyPark struct {
	until time.Time
	task  string
	// floorMiss: only a missed safety floor parked the ask, so it is no sign
	// that capacity is short (normalWaits).
	floorMiss bool
}

// nextUTCMidnight is when the gateway's day resets.
func nextUTCMidnight(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
}

// stockQuotaWait is how long a gateway without the key extension rests
// after a quota 429 that named no Retry-After.
const stockQuotaWait = 15 * time.Minute

// dailyQuota: the gateway says the key's daily limit is spent, which a
// retry can't help before the reset (an rpm 429 is "rate_limit"). When the
// response is a structured JSON error envelope, only its top-level type/code
// counts so an upstream provider's "insufficient_quota" text wrapped inside
// error.message never falsely matches (WP-2137).
func (e *llmError) dailyQuota() bool {
	if e.status != 429 {
		return false
	}
	if typ, code, ok := e.envelope(); ok {
		return typ == "insufficient_quota" || code == "quota" || code == "insufficient_quota"
	}
	return strings.Contains(e.body, "insufficient_quota") || strings.Contains(e.body, `"code":"quota"`)
}

type aiTaskKey struct{}

// aiContext names the AI task ctx's requests are for.
func aiContext(ctx context.Context, task string) context.Context {
	return context.WithValue(ctx, aiTaskKey{}, task)
}

func aiTaskOf(ctx context.Context) string {
	t, _ := ctx.Value(aiTaskKey{}).(string)
	return t
}

// parkAI stops requests to the gateway until `until`.
func (s *Service) parkAI(pid int64, until time.Time) {
	b := &s.aib
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.parked == nil {
		b.parked = map[int64]aiPark{}
	}
	_, was := b.parked[pid]
	b.parked[pid] = aiPark{until: until, checked: s.now()}
	if !was {
		s.log.Warn("the AI key's daily request limit is used up; parking its requests", "until", until.UTC().Format(time.RFC3339))
	}
}

// parkAsk stops requests asking for names at priority until `until`.
func (s *Service) parkAsk(pid int64, names, priority, task string, until time.Time) {
	s.park(pid, names, priority, task, until, false)
}

// park is parkAsk that can mark the wait as a missed safety floor's.
func (s *Service) park(pid int64, names, priority, task string, until time.Time, floorMiss bool) {
	b := &s.aib
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.busy == nil {
		b.busy = map[askPark]busyPark{}
	}
	ft := ""
	if floorMiss {
		ft = task
	}
	k := askPark{pid: pid, names: names, priority: priority, floorTask: ft}
	bp := b.busy[k]
	// It stays a floor miss only while nothing else holds the same ask.
	floorMiss = floorMiss && (bp.floorMiss || !s.now().Before(bp.until))
	if until.After(bp.until) {
		bp.until, bp.task = until, task
	}
	bp.floorMiss = floorMiss
	b.busy[k] = bp
	s.log.Info("the AI gateway asked to wait", "task", task, "models", names, "priority", priority, "until", until.UTC().Format(time.RFC3339))
}

// parkModelUnavailable records a persistent model-unavailable failure for
// (pid, model) and parks asks using waitFn(streak). If an active park for
// (pid, model, priority) already covers now (e.g. a concurrent in-flight
// request already parked it), it reuses that park without double-counting the
// streak (WP-2714).
func (s *Service) parkModelUnavailable(pid int64, model, priority, task string, waitFn func(streak int) time.Duration) (until time.Time, wait time.Duration, streak int, parked bool) {
	now := s.now()
	b := &s.aib
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.busy == nil {
		b.busy = map[askPark]busyPark{}
	}
	if b.unavailCount == nil {
		b.unavailCount = map[modelKey]int{}
	}
	ak := askPark{pid: pid, names: model, priority: priority}
	mk := modelKey{pid: pid, model: model}
	if bp, ok := b.busy[ak]; ok && now.Before(bp.until) {
		return bp.until, bp.until.Sub(now), b.unavailCount[mk], false
	}
	b.unavailCount[mk]++
	streak = b.unavailCount[mk]
	wait = waitFn(streak)
	until = now.Add(wait)
	b.busy[ak] = busyPark{until: until, task: task}
	return until, wait, streak, true
}

// resetModelUnavailable clears the consecutive model-unavailable failure streak
// for (pid, model) after a successful response (WP-2714).
func (s *Service) resetModelUnavailable(pid int64, model string) {
	b := &s.aib
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.unavailCount, modelKey{pid: pid, model: model})
}

// modelUnavailableStreak returns the consecutive outage/unavailable cooldown
// streak recorded for (pid, model), 0 when healthy.
func (s *Service) modelUnavailableStreak(pid int64, model string) int {
	b := &s.aib
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.unavailCount[modelKey{pid: pid, model: model}]
}

// usesIsolatedFreeBarPark reports whether routing should park no_model_at_bar
// waits under a task-scoped free-bar key rather than the shared route key.
// Applies to non-safety callers with paid == "never" (WP-2870) or an explicit
// isolatedBarPark opt-in (e.g. fixCheckRouting; WP-2951), so they never park
// shared route names (like review,free) for paid-allowed callers (review,
// stage_arbiter) or flip normalWaits (WP-2829).
func usesIsolatedFreeBarPark(r *gatewayRouting) bool {
	return r != nil && !r.safetyFloor && (r.paid == "never" || r.isolatedBarPark)
}

// isTransientBarCooldown reports whether err is a transient gateway
// no_model_at_bar or all-candidates-cooling-down refusal — including SSE
// HTTP 200 *modelError chunks and HTTP 503 responses that omit Retry-After
// (WP-2951). Permanent structural bar misses without Retry-After or cooldown
// signals return false.
func isTransientBarCooldown(err error) bool {
	if err == nil {
		return false
	}
	var le *llmError
	if errors.As(err, &le) {
		cooldown := le.cooldownHint || hasCooldownOrLimitSignal(le.body)
		if le.noModelAtBar() {
			if le.retryAfter > 0 && le.retryAfter <= maxGatewayWait {
				return true
			}
			return cooldown
		}
		candidate := le.candidateHint || strings.Contains(strings.ToLower(le.body), "candidate")
		return (le.status == http.StatusServiceUnavailable || le.status == http.StatusTooManyRequests) &&
			cooldown && candidate
	}
	var me *modelError
	if errors.As(err, &me) {
		if me.noModelAtBar() {
			return hasCooldownOrLimitSignal(me.msg)
		}
		low := strings.ToLower(me.msg)
		return strings.Contains(low, "candidate") && hasCooldownOrLimitSignal(low)
	}
	return false
}

// freeBarParkPrefix returns the key prefix shared by freeBarParkNames and
// clearTaskFreeBarPark for isolated task-scoped unpaid free-bar parks.
func freeBarParkPrefix(task string) string {
	if task == "" {
		return "free-bar:"
	}
	return "free-bar:" + task + ":"
}

// paidBarParkPrefix returns the key prefix for isolated task-scoped paid-entry
// bar parks (e.g. a Paid fallback in fix_check), kept disjoint from free-bar
// keys so unpaid bar cooldowns never block Paid entries and Paid bar cooldowns
// are still honored by taskChainWait and runChainAt (WP-2951).
func paidBarParkPrefix(task string) string {
	if task == "" {
		return "paid-bar:"
	}
	return "paid-bar:" + task + ":"
}

// freeBarParkNames returns an isolated askPark names key for a non-safety
// unpaid free-bar no_model_at_bar wait so it backs off only that caller
// without parking shared route names (e.g. review,free) for paid-allowed
// callers or Paid chain entries (WP-2870, WP-2951).
func freeBarParkNames(task, names string) string {
	return freeBarParkPrefix(task) + names
}

// paidBarParkNames returns an isolated askPark names key for a Paid chain
// entry under an isolatedBarPark caller (such as fix_check; WP-2951).
func paidBarParkNames(task, names string) string {
	return paidBarParkPrefix(task) + names
}

// barParkKey returns the askPark names key for a no_model_at_bar wait and
// whether it is isolated from shared route parks and normalWaits (WP-2951).
// Paid and unpaid chain entries use disjoint isolated prefixes so unpaid
// free-bar parks never block Paid entries while Paid entries' own bar
// cooldowns are still seen by taskChainWait and runChainAt.
func barParkKey(r *gatewayRouting, task, names string, paid bool) (key string, isolated bool) {
	if usesIsolatedFreeBarPark(r) {
		if paid {
			return paidBarParkNames(task, names), true
		}
		return freeBarParkNames(task, names), true
	}
	return names, false
}

// clearTaskFreeBarPark clears any task-scoped isolated bar busy parks (both
// unpaid free-bar and paid-bar) for task, leaving daily-quota parks, other
// tasks, and shared route parks intact (a single request's manual retry must
// not unpark a shared route rate limit protecting other callers like PR
// reviews; WP-2951).
func (s *Service) clearTaskFreeBarPark(task string) {
	if task == "" {
		return
	}
	freePrefix := freeBarParkPrefix(task)
	paidPrefix := paidBarParkPrefix(task)
	b := &s.aib
	b.mu.Lock()
	defer b.mu.Unlock()
	for k := range b.busy {
		if strings.HasPrefix(k.names, freePrefix) || strings.HasPrefix(k.names, paidPrefix) {
			delete(b.busy, k)
		}
	}
}

// noteWait parks what err says to wait for: the gateway's key when it is its
// daily-limit 429, a request for names when it carries a Retry-After the
// HTTP client didn't wait out, or an isolated task-scoped bar cooldown when
// OpenLLMs reports transient candidate-cooldown no_model_at_bar without a
// Retry-After header (e.g. over SSE HTTP 200 or 503; WP-2951). It returns the
// wait that follows from it, nil for any other failure.
func (s *Service) noteWait(ctx context.Context, pid int64, names string, err error) *aiWaitError {
	return s.noteWaitForEntry(ctx, pid, names, false, err)
}

func (s *Service) noteWaitForEntry(ctx context.Context, pid int64, names string, paid bool, err error) *aiWaitError {
	now := s.now()
	r := gatewayRoutingOf(ctx)
	var le *llmError
	if errors.As(err, &le) {
		wait := le.retryAfter
		if wait > maxGatewayWait {
			wait = 0
		}
		if le.dailyQuota() {
			if s.gatewayWith(ctx, GatewayKey) == pid && s.keyHasDailyRequestRoom(ctx, pid) {
				// The gateway's own key still has daily requests left, so this 429
				// came from an upstream provider rather than key exhaustion; never
				// park the whole gateway key until midnight UTC, and cap any
				// upstream Retry-After so a long upstream reset doesn't stall asks
				// for hours (WP-2137).
				s.log.WarnContext(ctx, "AI gateway returned a quota 429 while the key still has daily room; not parking the gateway key",
					"models", names, "task", aiTaskOf(ctx))
				if wait > stockQuotaWait {
					wait = stockQuotaWait
				}
			} else {
				until := nextUTCMidnight(now)
				if s.gatewayWith(ctx, GatewayKey) != pid {
					until = now.Add(stockQuotaWait)
				}
				if wait > 0 {
					until = now.Add(wait)
				}
				s.parkAI(pid, until)
				return &aiWaitError{until: until, why: "quota"}
			}
		}
		if wait > 0 && (le.status == 429 || le.status >= 500) {
			if wait > maxBusyWait {
				s.log.InfoContext(ctx, "capped long gateway Retry-After", "task", aiTaskOf(ctx), "models", names, "requested", wait, "capped", maxBusyWait)
				wait = maxBusyWait
			}
			until := now.Add(wait)
			if le.noModelAtBar() || isTransientBarCooldown(err) {
				if key, isolated := barParkKey(r, aiTaskOf(ctx), names, paid); isolated {
					s.park(pid, key, priorityOf(ctx), aiTaskOf(ctx), until, true)
					return &aiWaitError{until: until, why: "busy"}
				}
			}
			s.park(pid, names, priorityOf(ctx), aiTaskOf(ctx), until, r != nil && r.safetyFloor && le.noModelAtBar())
			return &aiWaitError{until: until, why: "busy"}
		}
	}
	if key, isolated := barParkKey(r, aiTaskOf(ctx), names, paid); isolated && isTransientBarCooldown(err) {
		until := now.Add(noBarCooldownWait)
		s.park(pid, key, priorityOf(ctx), aiTaskOf(ctx), until, true)
		return &aiWaitError{until: until, why: "busy"}
	}
	return nil
}

// gatewayParked is the wait that applies while the gateway's key is out of
// requests, nil when it can be asked. A parked key's usage is read now and
// then, so a raised limit ends the wait early.
func (s *Service) gatewayParked(ctx context.Context, pid int64) *aiWaitError {
	now := s.now()
	b := &s.aib
	b.mu.Lock()
	pk, ok := b.parked[pid]
	if !ok {
		b.mu.Unlock()
		return nil
	}
	if !now.Before(pk.until) {
		delete(b.parked, pid)
		b.mu.Unlock()
		return nil
	}
	recheck := now.Sub(pk.checked) >= aiParkedCheck
	if recheck {
		pk.checked = now
		b.parked[pid] = pk
	}
	b.mu.Unlock()
	if recheck && s.keyHasRoom(ctx, pid) {
		b.mu.Lock()
		delete(b.parked, pid)
		b.mu.Unlock()
		return nil
	}
	return &aiWaitError{until: pk.until, why: "quota"}
}

// askParked is the wait the gateway asked of requests for names at
// priority, nil when there is none. A surplus request also waits while
// every surplus request does (a refusal).
func (s *Service) askParked(pid int64, names, priority string) *aiWaitError {
	return s.askParkedTask(pid, names, priority, "")
}

func (s *Service) askParkedTask(pid int64, names, priority, task string) *aiWaitError {
	now := s.now()
	b := &s.aib
	b.mu.Lock()
	defer b.mu.Unlock()
	keys := []askPark{{pid: pid, names: names, priority: priority}}
	if task != "" {
		keys = append(keys, askPark{pid: pid, names: names, priority: priority, floorTask: task})
	} else {
		// Unscoped check (askParked): include any task-scoped floor-miss parks
		// on this (pid, names, priority).
		for k := range b.busy {
			if k.pid == pid && k.names == names && k.priority == priority && k.floorTask != "" {
				keys = append(keys, k)
			}
		}
	}
	if priority == prioritySurplus {
		keys = append(keys, askPark{pid: pid, names: "", priority: prioritySurplus})
	}
	var w *aiWaitError
	for _, k := range keys {
		bp, ok := b.busy[k]
		if !ok {
			continue
		}
		if !now.Before(bp.until) {
			delete(b.busy, k)
			continue
		}
		if task != "" && k.priority == "" && k.names != jevModel && !strings.HasSuffix(task, decisionSuffix) && strings.HasSuffix(bp.task, decisionSuffix) {
			bp.task = task
			b.busy[k] = bp
		}
		if w == nil || bp.until.After(w.until) {
			w = &aiWaitError{until: bp.until, why: "busy"}
		}
	}
	return w
}

// normalWaits says whether the gateway has asked any normal chat request to
// provider pid to wait, or the key's day is spent: free capacity is short
// now, so surplus work isn't sent (WP-906), whatever the gateway would say.
// The decision model's own wait (jev-latest) is separate from chat capacity
// and does not hold surplus chat work (WP-2159).
func (s *Service) normalWaits(pid int64) bool {
	now := s.now()
	b := &s.aib
	b.mu.Lock()
	defer b.mu.Unlock()
	if pk, ok := b.parked[pid]; ok && now.Before(pk.until) {
		return true
	}
	for k, bp := range b.busy {
		if k.pid == pid && k.priority == "" && k.names != jevModel && !bp.floorMiss && !strings.HasSuffix(bp.task, decisionSuffix) && now.Before(bp.until) {
			return true
		}
	}
	return false
}

// aiWait is every wait that applies to a request for names: the key's day,
// then the request's own.
func (s *Service) aiWait(ctx context.Context, pid int64, names string) *aiWaitError {
	if w := s.gatewayParked(ctx, pid); w != nil {
		return w
	}
	return s.askParkedTask(pid, names, priorityOf(ctx), aiTaskOf(ctx))
}

// keyUsage reads the key's daily request limit and today's usage from the
// gateway. ok is false when the gateway has no key extension or the read fails.
func (s *Service) keyUsage(ctx context.Context, pid int64) (limit, used int, ok bool) {
	kl, has := s.LLM.(keyUsageLLM)
	if !has || pid == 0 || s.gatewayWith(ctx, GatewayKey) != pid {
		return 0, 0, false
	}
	p, err := s.aiProvider(ctx, pid)
	if err != nil {
		return 0, 0, false
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	limit, used, err = kl.KeyUsage(cctx, p)
	if err != nil {
		s.log.Debug("read the AI key's usage", "err", err)
		return 0, 0, false
	}
	return limit, used, true
}

// keyHasRoom reads the key's limit and today's usage from the gateway, and
// says whether a previously parked key may be asked again: no limit, or some
// left of it.
func (s *Service) keyHasRoom(ctx context.Context, pid int64) bool {
	limit, used, ok := s.keyUsage(ctx, pid)
	return ok && (limit == 0 || used < limit)
}

// keyHasDailyRequestRoom reports whether the key has a positive daily request
// limit with unused requests remaining. Keys with limit == 0 may still hit a
// non-request (token/spend) daily limit, so only a positive limit with room
// contradicts a daily-quota 429 (WP-2137).
func (s *Service) keyHasDailyRequestRoom(ctx context.Context, pid int64) bool {
	limit, used, ok := s.keyUsage(ctx, pid)
	return ok && limit > 0 && used < limit
}

// screenAIWait is the wait the safety screen is under now, by what is
// already known (it sends the gateway nothing): nil when it may go. Only the
// screen's own chain counts: it waits while every provider in it is parked
// (the key's day) or asked the screen to wait, and another provider's or
// task's wait doesn't hold it. A runner entry in the chain never waits. The
// decision model's own wait isn't one: the chat model screens without it.
func (s *Service) screenAIWait(ctx context.Context) *aiWaitError {
	chain, err := s.taskChain(ctx, "task_safety")
	if err != nil || len(chain) == 0 {
		return nil
	}
	pids := map[int64]bool{}
	for _, cm := range chain {
		if cm.CLI != "" {
			return nil
		}
		pids[cm.ProviderID] = true
	}
	now := s.now()
	b := &s.aib
	b.mu.Lock()
	defer b.mu.Unlock()
	var first *aiWaitError
	for pid := range pids {
		w := &aiWaitError{why: "quota"}
		if pk, ok := b.parked[pid]; ok && now.Before(pk.until) {
			w.until = pk.until
		} else {
			w.why = "busy"
			for k, bp := range b.busy {
				if k.pid == pid && k.priority == "" && bp.task == "task_safety" && now.Before(bp.until) && bp.until.After(w.until) {
					w.until = bp.until
				}
			}
		}
		if w.until.IsZero() {
			return nil
		}
		if first == nil || w.until.Before(first.until) {
			first = w
		}
	}
	return first
}

// taskChainWait reports whether every runnable entry/batch in chain is
// currently parked for task — on daily quota, on its shared route key (e.g.
// from a gateway-wide review cooldown), or on its task-scoped free-bar park
// (WP-2870, WP-2951). A runner CLI entry or any unparked provider/batch returns
// nil so fallback and paid entries still run.
func (s *Service) taskChainWait(ctx context.Context, task string, chain []ChainModel) *aiWaitError {
	if len(chain) == 0 {
		return nil
	}
	gwID := s.gatewayID(ctx)
	var fbID int64
	if gwID != 0 {
		if _, ok := s.LLM.(gatewayLLM); ok {
			fbID = s.gatewayWith(ctx, GatewayFallbacks)
		}
	}
	// Resolve whether fbID is kind="openai" outside b.mu to match runChainAt's
	// exact fallback-batching rule (ai_chain.go).
	fbOpenAI := false
	if fbID != 0 {
		if p, err := s.aiProvider(ctx, fbID); err == nil && p != nil && p.Kind == "openai" {
			fbOpenAI = true
		}
	}
	now := s.now()
	b := &s.aib
	b.mu.Lock()
	defer b.mu.Unlock()
	var first *aiWaitError
	for i := 0; i < len(chain); i++ {
		cm := chain[i]
		if cm.CLI != "" {
			return nil
		}
		pid := cm.ProviderID
		asked := []string{cm.Model}
		wildcard := strings.ContainsAny(cm.Model, "*?[")
		if pid == fbID && fbOpenAI && !cm.Paid {
			for ; i+1 < len(chain) && len(asked) <= maxGatewayFallbacks; i++ {
				next := chain[i+1]
				if next.CLI != "" || next.ProviderID != pid || next.Paid {
					break
				}
				if strings.ContainsAny(next.Model, "*?[") {
					wildcard = true
				}
				asked = append(asked, next.Model)
			}
		}
		w := &aiWaitError{why: "quota"}
		if pk, ok := b.parked[pid]; ok && now.Before(pk.until) {
			w.until = pk.until
		} else {
			w.why = "busy"
			if !wildcard {
				names := strings.Join(asked, ",")
				keys := []askPark{{pid: pid, names: names}}
				if task != "" {
					keys = append(keys, askPark{pid: pid, names: names, floorTask: task})
				}
				isoName := freeBarParkNames(task, names)
				if cm.Paid {
					isoName = paidBarParkNames(task, names)
				}
				keys = append(keys, askPark{pid: pid, names: isoName})
				if task != "" {
					keys = append(keys, askPark{pid: pid, names: isoName, floorTask: task})
				}
				for _, k := range keys {
					if bp, ok := b.busy[k]; ok && now.Before(bp.until) && bp.until.After(w.until) {
						w.until = bp.until
					}
				}
			} else {
				// Wildcard patterns resolve dynamically in runChainAt, so match
				// only busy parks on this provider whose model list matches
				// asked element-by-element (unpaid entries match free-bar parks,
				// Paid entries match paid-bar parks, and neither matches the
				// other; Audit #7002.1, c12929).
				isoPrefix := freeBarParkPrefix(task)
				if cm.Paid {
					isoPrefix = paidBarParkPrefix(task)
				}
				for k, bp := range b.busy {
					if k.pid != pid || k.priority != "" || !now.Before(bp.until) {
						continue
					}
					if k.floorTask != "" && k.floorTask != task {
						continue
					}
					candidate := k.names
					if strings.HasPrefix(candidate, isoPrefix) {
						candidate = strings.TrimPrefix(candidate, isoPrefix)
					} else if strings.HasPrefix(candidate, "free-bar:") || strings.HasPrefix(candidate, "paid-bar:") {
						continue
					}
					if matchAskNames(asked, candidate) && bp.until.After(w.until) {
						w.until = bp.until
					}
				}
			}
		}
		if w.until.IsZero() {
			return nil
		}
		if first == nil || w.until.Before(first.until) {
			first = w
		}
	}
	return first
}

// matchAskNames reports whether parkedNames (comma-separated resolved models)
// matches asked (model names or glob patterns) element-by-element.
func matchAskNames(asked []string, parkedNames string) bool {
	parts := strings.Split(parkedNames, ",")
	if len(parts) != len(asked) {
		return false
	}
	for i, pat := range asked {
		ok, err := path.Match(pat, parts[i])
		if err != nil || !ok {
			return false
		}
	}
	return true
}

// screenAllowance is how many screens a sweep may start now: none while the
// gateway asks the screen to wait.
func (s *Service) screenAllowance(ctx context.Context) int {
	if s.screenAIWait(ctx) != nil {
		return 0
	}
	return screenSweepBatch
}
