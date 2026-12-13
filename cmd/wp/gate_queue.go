package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	claudeSubagentLimit = 20
	gateQueueBound      = 4 * time.Minute
	gateQueuePoll       = 1 * time.Second
	gateQueueClaimWait  = 2 * time.Second
)

// subagentLimit is the number of agents Claude Code runs at once: the
// CLAUDE_CODE_MAX_CONCURRENT_SUBAGENTS variable when it is a positive integer
// (the process environment, else the "env" of ~/.claude/settings.json), else 20.
func subagentLimit() int {
	if n, err := strconv.Atoi(claudeEnvSetting("CLAUDE_CODE_MAX_CONCURRENT_SUBAGENTS")); err == nil && n > 0 {
		return n
	}
	return claudeSubagentLimit
}

// claudeEnvSetting reads key from the process environment, falling back to
// the "env" object in ~/.claude/settings.json.
func claudeEnvSetting(key string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return settingsEnv(filepath.Join(home, ".claude", "settings.json"), key)
}

// gateWaits are the clock, the sleep and the parent check of the wait, so a
// test runs it without time passing.
type gateWaits struct {
	now   func() time.Time
	sleep func(time.Duration)
	gone  func() bool
}

// gateWait is the waits a real hook uses.
var gateWait = func() gateWaits {
	ppid := os.Getppid()
	return gateWaits{now: time.Now, sleep: time.Sleep, gone: func() bool { return os.Getppid() != ppid }}
}

// gateBound is the longest a start waits (a variable so a test shortens it).
var gateBound = gateQueueBound

// queueResult says how the wait ended.
type queueResult struct {
	waited    time.Duration
	live      int
	timedOut  bool
	blocked   bool
	abandoned bool
	// unknown: the agent count was never readable, so live is not a count.
	unknown bool
}

// slotQueue holds a call until live agents (and calls admitted but not yet
// started) are fewer than limit.
type slotQueue struct {
	limit   int
	bound   time.Duration
	poll    time.Duration
	w       gateWaits
	count   func() (n int, ok bool)
	admit   func() (n int, ok bool)
	blocked func() bool
}

func (q slotQueue) run() queueResult {
	start := q.w.now()
	n := 0
	counted := false
	for {
		if q.w.gone() {
			return queueResult{waited: q.w.now().Sub(start), live: n, abandoned: true}
		}
		if c, ok := q.count(); ok {
			n = c
			counted = true
			if c < q.limit {
				a, ok := q.admit()
				if ok {
					return queueResult{waited: q.w.now().Sub(start), live: a}
				}
				n = a
			} else if q.blocked != nil && q.blocked() {
				return queueResult{waited: q.w.now().Sub(start), live: c, blocked: true}
			}
		}
		if waited := q.w.now().Sub(start); waited >= q.bound {
			return queueResult{waited: waited, live: n, timedOut: true, unknown: !counted}
		}
		q.w.sleep(q.poll)
	}
}

// liveCount reads the agents counted against the limit for session without
// the state file lock (the file is replaced whole, never edited in place;
// in memory mode, readStateErr holds stateMu). !ok when it can't be read:
// an unreadable table must not release a waiter.
func (c *cli) liveCount(session string, now time.Time) (int, bool) {
	var n int
	if err := c.readStateErr(func(s *State) { n = s.slotsUsed(session, now) }); err != nil {
		return 0, false
	}
	return n, true
}

// chainBlocked says whether the slots of session are all held by caller and
// the agents waiting on it: the caller's Agent call is blocked in the gate, so
// it cannot free its own slot, and nothing else is running or about to start.
// The chain is the caller alone: a foreground parent is recorded only when
// its Agent call returns, so it is not known while the caller runs. Read
// without the state file lock (taking stateMu in memory mode), like liveCount.
func (c *cli) chainBlocked(session, caller string, now time.Time) bool {
	var blocked bool
	if err := c.readStateErr(func(s *State) { blocked = s.onlyHeldBy(session, map[string]bool{caller: true}, now) }); err != nil {
		return false
	}
	return blocked
}

// onlyHeldBy says whether every slot counted by slotsUsed is held by an agent
// of chain, with no live reservation.
func (s *State) onlyHeldBy(session string, chain map[string]bool, now time.Time) bool {
	for _, r := range s.Reserved[session] {
		if now.Sub(r.At) <= reserveTTL {
			return false
		}
	}
	for id, a := range s.liveIDs(session, now) {
		if !a.Waiting && !chain[id] {
			return false
		}
	}
	return true
}

// slotsUsed is the live agents of session plus the Agent calls admitted that
// have not started yet.
func (s *State) slotsUsed(session string, now time.Time) int {
	n := 0
	for _, a := range s.liveIDs(session, now) {
		if !a.Waiting {
			n++
		}
	}
	for _, r := range s.Reserved[session] {
		if now.Sub(r.At) <= reserveTTL {
			n++
		}
	}
	return n
}

// admitSlot claims a slot for the call when fewer than limit are used; under
// the state lock. A lock it can't take admits the call: the gate fails open.
func (c *cli) admitSlot(session string, res reservation, limit int) (int, bool) {
	n, admitted := 0, true
	err := c.updateStateWithin(gateQueueClaimWait, func(s *State) {
		now := time.Now()
		s.pruneAgents(now)
		n = s.slotsUsed(session, now)
		for _, r := range s.Reserved[session] {
			if res.ID != "" && r.ID == res.ID {
				return
			}
		}
		if n >= limit {
			admitted = false
			return
		}
		if s.Reserved == nil {
			s.Reserved = map[string][]reservation{}
		}
		res.At = now
		s.Reserved[session] = append(s.Reserved[session], res)
	})
	if err != nil {
		return n, true
	}
	return n, admitted
}

// waitForSlot holds an Agent call of session until a slot is free.
// A nested call (res.Parent set) does not wait for slots only its own chain holds.
func (c *cli) waitForSlot(session string, res reservation, limit int) queueResult {
	w := gateWait()
	q := slotQueue{
		limit: limit, bound: gateBound, poll: gateQueuePoll, w: w,
		count: func() (int, bool) { return c.liveCount(session, w.now()) },
		admit: func() (int, bool) { return c.admitSlot(session, res, limit) },
	}
	if res.Parent != "" {
		q.blocked = func() bool { return c.chainBlocked(session, res.Parent, w.now()) }
	}
	return q.run()
}

// queueTimedOutText is what the agent is told when its start waited the whole
// bound and went through undecided.
func queueTimedOutText(r queueResult, limit int) string {
	if r.unknown {
		return fmt.Sprintf("Claude Code's state could not be read, so the number of running agents is unknown; this start waited %s. If it is refused, start it when the next one finishes, which you are told about.",
			shortDuration(r.waited))
	}
	n := max(r.live, limit)
	return fmt.Sprintf("%d agents are running, the most Claude Code runs at once; this start waited %s. If it is refused, start it when the next one finishes, which you are told about.",
		n, shortDuration(r.waited))
}

// queueBlockedText is what the agent is told when its start was not held back
// because the slots are held by the agents waiting on it.
func queueBlockedText(limit int) string {
	return fmt.Sprintf("Claude Code's limit of %d agents is held by the agents waiting on this call, so it was not held back. If it is refused, report back to your caller instead of retrying.", limit)
}

// shortDuration is d as "4m" or "45s": whole minutes when it is one.
func shortDuration(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d >= time.Minute && d%time.Minute == 0:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d >= time.Minute:
		return fmt.Sprintf("%dm%ds", int(d/time.Minute), int(d%time.Minute/time.Second))
	}
	return fmt.Sprintf("%ds", int(d/time.Second))
}
