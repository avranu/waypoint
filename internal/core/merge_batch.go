package core

import (
	"context"
	"time"
)

const (
	// poolSatWait: a job waiting this long for a runner means the forge's
	// pool is saturated.
	poolSatWait = 2 * time.Minute
	// poolSatFresh: how long a reading of the pool is trusted.
	poolSatFresh = 2 * time.Minute
	// batchDefaultDepth is the initial batch size when a line has no prior
	// batch history (AIMD grows 2 -> 4 -> 8 on whole-batch merges and bisects
	// on failure). Empirically calibrated via counterfactual replay so flaky
	// lines never couple PR #1 into a 4-PR failure.
	batchDefaultDepth = 2
	// batchMaxDepth is the most places one batch covers.
	batchMaxDepth = 8
	// maxSpeculativeTrains bounds concurrent in-flight merge-line batches when
	// the runner pool has spare capacity (primary + 1 lookahead or anchor + batch).
	maxSpeculativeTrains = 2
	// cleanStreakForBatchFirst is the number of consecutive non-conflict merged
	// candidates with zero failures required before switching an unsaturated
	// line from hedged [1] + [1..k] mode to pure batch-first [1..k] + [1..2k].
	cleanStreakForBatchFirst = 4
)

// poolVerdict is a reading of whether a forge's runners are saturated.
type poolVerdict struct {
	saturated bool
	at        time.Time
}

// poolSaturated: jobs on the forge wait for a runner. A stale reading is
// read again in the background and meanwhile stands (none: not saturated),
// so a step never waits on the forge's Actions API.
func (s *Service) poolSaturated(ctx context.Context, forgeID int64) bool {
	var v poolVerdict
	if got, ok := s.poolSat.Load(forgeID); ok {
		v = got.(poolVerdict)
	}
	if s.now().Sub(v.at) >= poolSatFresh && s.poolSatReading.CompareAndSwap(false, true) {
		bctx := context.WithoutCancel(ctx)
		s.goBG(func() {
			defer s.poolSatReading.Store(false)
			if _, err := s.ciSnapshot(bctx); err != nil {
				if readFault(err) {
					s.log.WarnContext(bctx, "read the CI snapshot that notes the verdicts", "err", err)
				}
			}
		})
	}
	return v.saturated
}

// notePoolSaturation records, from a CI snapshot, which forges are saturated:
// either any job has waited poolSatWait+ for a runner, or (when runner capacity
// reports are available) all reported slots are busy with jobs actively waiting.
// Forges without host-capacity reports fall back gracefully to queue wait time.
func (s *Service) notePoolSaturation(snap *ciSnapshot) {
	if snap == nil {
		return
	}
	now := s.now()
	sat := map[int64]bool{}
	runningByForge := map[int64]int{}
	waitingByForge := map[int64]int{}
	for _, d := range snap.repos {
		if d == nil || d.err != nil || d.ref.forge == nil {
			continue
		}
		fid := d.ref.forge.ID
		if _, ok := sat[fid]; !ok {
			sat[fid] = false
		}
		for _, run := range d.active {
			for _, j := range d.jobs[run.ID] {
				switch j.Status {
				case "running":
					runningByForge[fid]++
				case "waiting":
					waitingByForge[fid]++
					if now.Sub(jobReadyAt(d, run, j)) >= poolSatWait {
						sat[fid] = true
					}
				}
			}
		}
	}
	// When reported runner-pool capacity exists, also mark saturated if every
	// reported slot is busy and jobs are waiting, preventing speculative trains
	// from piling onto an already-full small or busy pool before poolSatWait elapses.
	for fid, pool := range snap.pools {
		totalCap := 0
		for _, r := range pool {
			if r.Capacity > 0 {
				totalCap += r.Capacity
			}
		}
		if totalCap > 0 && runningByForge[fid] >= totalCap && waitingByForge[fid] > 0 {
			sat[fid] = true
		}
	}
	for fid, v := range sat {
		s.poolSat.Store(fid, poolVerdict{saturated: v, at: now})
	}
}
