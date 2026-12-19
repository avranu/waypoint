package core

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"git.jmann.me/claude/waypoint/internal/core/periodicreview"
)

// The periodic review health snapshot reads a lot of tables. In production
// (WP-2608) its statements ran for nearly an hour each, several at once, and
// every open read held back the WAL checkpoint. So a snapshot gets a deadline
// as a whole and per collector, and builds for one project don't stack.
const (
	snapshotTimeout          = 2 * time.Minute
	snapshotCollectorTimeout = 20 * time.Second
)

// snapshotRuns shares one snapshot build among concurrent callers and holds
// the deadlines (zero means the constants above; tests shorten them).
type snapshotRuns struct {
	group          singleflight.Group
	builds         atomic.Int64
	timeout        time.Duration
	collectTimeout time.Duration
	onBuild        func() // tests: runs inside the build
}

func (r *snapshotRuns) overall() time.Duration {
	if r.timeout > 0 {
		return r.timeout
	}
	return snapshotTimeout
}

func (r *snapshotRuns) perCollector() time.Duration {
	if r.collectTimeout > 0 {
		return r.collectTimeout
	}
	return snapshotCollectorTimeout
}

// collectHealthSnapshot builds the snapshot, or waits for the build already
// running for the same project and arguments and returns its result. The build
// runs on its own context under the snapshot deadline, so a caller that gives
// up doesn't cancel the others.
func (s *Service) collectHealthSnapshot(ctx context.Context, projectID int64, projectKey string, windowDays int, includeServerWide bool) periodicreview.Snapshot {
	if windowDays <= 0 {
		windowDays = 7
	}
	key := fmt.Sprintf("%d/%d/%t", projectID, windowDays, includeServerWide)
	ch := s.snapshots.group.DoChan(key, func() (any, error) {
		s.snapshots.builds.Add(1)
		if s.snapshots.onBuild != nil {
			s.snapshots.onBuild()
		}
		bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.snapshots.overall())
		defer cancel()
		return s.buildHealthSnapshot(bctx, projectID, projectKey, windowDays, includeServerWide), nil
	})
	select {
	case res := <-ch:
		return res.Val.(periodicreview.Snapshot)
	case <-ctx.Done():
		now := s.now()
		return periodicreview.Snapshot{
			ProjectKey: projectKey,
			CapturedAt: now,
			WindowDays: windowDays,
			ServerWide: includeServerWide,
			Errors:     []periodicreview.CheckError{{Source: "snapshot", Error: ctx.Err().Error()}},
		}
	}
}
