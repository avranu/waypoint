package core

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A wait or a tell the decision returns always has time left, whatever the
// ages are, and at the very edge of each limit too: a wait with no time left
// that nothing acts on would hold a round for ever (WP-1370). The ages are
// every limit decideRound compares with, a nanosecond either side of it and
// on it. The session's own ship (ShipAsks, ShipAudited) and a Stop (Stopped)
// are asked as well as the plain decision, and each doNothing says why.
func TestDecideRoundEveryWaitHasTimeLeft(t *testing.T) {
	limits := []time.Duration{checkPatience, heldScreenWait, readWait, reviewRunMax + autopilotNothingRetry, reviewAuditWait + autopilotNothingRetry, checkPatience + heldScreenWait, strandedShipWindow, shipGiveUp}
	ages := []time.Duration{0, 48 * time.Hour}
	for _, l := range limits {
		ages = append(ages, l-1, l, l+1)
	}
	slices.Sort(ages)
	ages = slices.Compact(ages)

	states := []string{RoundPending, RoundRunning, RoundDone, RoundSkipped, RoundInterrupted, RoundFailed}
	reads := []string{readPending, readDone, readFailed}
	audits := []string{"", AuditQueued, AuditRunning, AuditDone, AuditFailed}
	checks := []string{checkAbsent, checkQueued, checkRunning, checkAgreed, checkDisagreed, checkResolvedNoFix, checkResolvedFixed, checkDidnt}

	checkOut := func(name string, in roundIn, out roundOut) bool {
		if (out.Do == doWait || out.Do == doTell) && out.Until <= 0 {
			t.Errorf("%s: a %d with no time left and no end: %+v -> %+v", name, out.Do, in, out)
			return false
		}
		if out.Do == doNothing && out.Settled == "" {
			t.Errorf("%s: a doNothing with no reason: %+v", name, in)
			return false
		}
		return true
	}

	var total atomic.Int64
	var wg sync.WaitGroup

	// plain and superseded sweep every state, read, audit, check, flags, and
	// age pair; using a value switch instead of a closure keeps roundIn on the
	// stack under -race.
	for _, superseded := range []bool{false, true} {
		name := "plain"
		if superseded {
			name = "superseded"
		}
		wg.Go(func() {
			var local int64
			for _, state := range states {
				rel := ""
				if state == RoundFailed || state == RoundSkipped || state == RoundInterrupted {
					rel = "the review " + state
				}
				for _, read := range reads {
					for _, audit := range audits {
						for _, check := range checks {
							for flags := 0; flags < 16; flags++ {
								for _, since := range ages {
									for _, change := range ages {
										in := roundIn{
											State: state, Read: read, Audit: audit, Undecided: flags & 1,
											Check: check, CheckMarks: 1, Session: flags&2 != 0, RunOpen: flags&4 != 0,
											Unshipped: flags&8 != 0, Superseded: superseded, Release: rel, SinceStart: since, SinceChange: change,
										}
										out := decideRound(in)
										local++
										if !checkOut(name, in, out) {
											return
										}
									}
								}
							}
						}
					}
				}
			}
			total.Add(local)
		})
	}

	// shipAsks and shipAudited short-circuit at the top of decideRound: sweep
	// their active domains and verify invariance across unrelated axes.
	wg.Go(func() {
		var local int64
		for _, state := range states {
			rel := ""
			if state == RoundFailed || state == RoundSkipped || state == RoundInterrupted {
				rel = "the review " + state
			}
			for _, started := range []bool{false, true} {
				base := roundIn{State: state, ShipAsks: true, Started: started}
				want := decideRound(base)
				local++
				if !checkOut("shipAsks", base, want) {
					return
				}
				for _, check := range checks {
					for flags := 0; flags < 8; flags++ {
						for _, since := range []time.Duration{0, time.Hour, 48 * time.Hour} {
							alt := base
							alt.Read, alt.Audit, alt.Check = readFailed, AuditFailed, check
							alt.Session, alt.RunOpen = flags&1 != 0, flags&2 != 0
							if flags&4 != 0 {
								alt.Release = rel
							}
							alt.SinceStart, alt.SinceChange = since, since
							if got := decideRound(alt); got != want {
								t.Errorf("shipAsks varied on unrelated fields: %+v -> %+v, want %+v", alt, got, want)
								return
							}
							local++
						}
					}
				}
			}
			for _, audit := range audits {
				for _, readNothing := range []bool{false, true} {
					for _, undecided := range []int{0, 1} {
						base := roundIn{State: state, Audit: audit, ReadNothing: readNothing, Undecided: undecided, ShipAudited: true}
						want := decideRound(base)
						local++
						if !checkOut("shipAudited", base, want) {
							return
						}
						for _, check := range checks {
							for flags := 0; flags < 8; flags++ {
								for _, since := range []time.Duration{0, time.Hour, 48 * time.Hour} {
									alt := base
									alt.Read, alt.Check = readFailed, check
									alt.Session, alt.RunOpen = flags&1 != 0, flags&2 != 0
									if flags&4 != 0 {
										alt.Release = rel
									}
									alt.SinceStart, alt.SinceChange = since, since
									if got := decideRound(alt); got != want {
										t.Errorf("shipAudited varied on unrelated fields: %+v -> %+v, want %+v", alt, got, want)
										return
									}
									local++
								}
							}
						}
					}
				}
			}
		}
		total.Add(local)
	})

	// stopped and stoppedWithAgents only diverge from plain when State == RoundRunning;
	// check all running combinations and verify non-running states match plain.
	for _, subagents := range []bool{false, true} {
		name := "stopped"
		if subagents {
			name = "stoppedWithAgents"
		}
		wg.Go(func() {
			var local int64
			for _, read := range reads {
				for _, audit := range audits {
					for _, check := range checks {
						for flags := 0; flags < 8; flags++ {
							for _, since := range ages {
								for _, change := range ages {
									in := roundIn{
										State: RoundRunning, Read: read, Audit: audit, Undecided: flags & 1,
										Check: check, CheckMarks: 1, Session: flags&2 != 0, RunOpen: flags&4 != 0,
										Stopped: true, Subagents: subagents, SinceStart: since, SinceChange: change,
									}
									out := decideRound(in)
									local++
									if !checkOut(name, in, out) {
										return
									}
								}
							}
						}
					}
				}
			}
			for _, state := range states {
				if state == RoundRunning {
					continue
				}
				rel := ""
				if state == RoundFailed || state == RoundSkipped || state == RoundInterrupted {
					rel = "the review " + state
				}
				for _, read := range reads {
					for _, audit := range audits {
						for _, check := range checks {
							for flags := 0; flags < 8; flags++ {
								for _, since := range []time.Duration{0, 48 * time.Hour} {
									plainIn := roundIn{
										State: state, Read: read, Audit: audit, Undecided: flags & 1,
										Check: check, CheckMarks: 1, Session: flags&2 != 0, RunOpen: flags&4 != 0,
										Release: rel, SinceStart: since, SinceChange: since,
									}
									stopIn := plainIn
									stopIn.Stopped, stopIn.Subagents = true, subagents
									if got, want := decideRound(stopIn), decideRound(plainIn); got != want {
										t.Errorf("%s non-running diverged from plain: %+v -> %+v, want %+v", name, stopIn, got, want)
										return
									}
									local++
								}
							}
						}
					}
				}
			}
			total.Add(local)
		})
	}

	wg.Wait()
	for _, since := range ages {
		for _, spent := range []bool{false, true} {
			in := roundIn{State: RoundDone, Unshipped: true, SinceEnd: since, ShipSpent: spent, Release: "x"}
			if out := decideRound(in); out.Do == doWait || out.Do == doTell {
				t.Fatalf("an ended round waits: %s -> %+v", fmt.Sprintf("%+v", in), out)
			}
		}
	}
	t.Logf("%d combinations", total.Load())
}
