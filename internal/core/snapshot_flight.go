package core

import (
	"context"
	"fmt"
	"sync"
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
	slots          sync.Map     // project ID -> chan struct{}: one build at a time per project
	builds         atomic.Int64 // builds that ran
	joined         atomic.Int64 // callers that have started or joined a build
	shared         atomic.Int64 // callers whose build more than one caller waited on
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

// slot is the project's build slot. Builds that differ in window or scope
// can't share a result, but they still run one at a time per project, so
// requests for different windows can't stack statements on the database.
func (r *snapshotRuns) slot(projectID int64) chan struct{} {
	v, _ := r.slots.LoadOrStore(projectID, make(chan struct{}, 1))
	return v.(chan struct{})
}

// failedSnapshot is what a caller gets when no build produced a result.
func (s *Service) failedSnapshot(projectKey string, windowDays int, includeServerWide bool, err error) periodicreview.Snapshot {
	snap := periodicreview.Snapshot{
		ProjectKey: projectKey,
		CapturedAt: s.now(),
		WindowDays: windowDays,
		ServerWide: includeServerWide,
		Errors:     []periodicreview.CheckError{{Source: "snapshot", Error: err.Error()}},
	}
	periodicreview.DetectAnomalies(&snap)
	return snap
}

// collectHealthSnapshot builds the snapshot, or waits for the build already
// running for the same project and arguments and returns its result. The build
// runs on its own context under the snapshot deadline, so a caller that gives
// up doesn't cancel the others. Builds for one project run one at a time.
func (s *Service) collectHealthSnapshot(ctx context.Context, projectID int64, projectKey string, windowDays int, includeServerWide bool) periodicreview.Snapshot {
	if windowDays <= 0 {
		windowDays = 7
	}
	key := fmt.Sprintf("%d/%d/%t", projectID, windowDays, includeServerWide)
	ch := s.snapshots.group.DoChan(key, func() (v any, _ error) {
		bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.snapshots.overall())
		defer cancel()
		// A panic in a collector fails this snapshot, not the process:
		// singleflight re-raises a panic where nothing can recover it.
		defer func() {
			if r := recover(); r != nil {
				s.log.ErrorContext(bctx, "periodic review snapshot panicked", "project", projectKey, "panic", r)
				v = s.failedSnapshot(projectKey, windowDays, includeServerWide, fmt.Errorf("snapshot build panicked: %v", r))
			}
		}()
		slot := s.snapshots.slot(projectID)
		select {
		case slot <- struct{}{}:
			defer func() { <-slot }()
		case <-bctx.Done():
			return s.failedSnapshot(projectKey, windowDays, includeServerWide, bctx.Err()), nil
		}
		s.snapshots.builds.Add(1)
		if s.snapshots.onBuild != nil {
			s.snapshots.onBuild()
		}
		start := time.Now()
		snap := s.buildHealthSnapshot(bctx, projectID, projectKey, windowDays, includeServerWide)
		if d := time.Since(start); d >= 5*time.Second || len(snap.Errors) > 0 {
			s.log.InfoContext(bctx, "periodic review snapshot built", "project", projectKey, "ms", d.Milliseconds(), "errors", len(snap.Errors))
		}
		return snap, nil
	})
	s.snapshots.joined.Add(1) // after DoChan: the call is registered by now
	select {
	case res := <-ch:
		if res.Shared {
			s.snapshots.shared.Add(1)
			s.log.DebugContext(ctx, "periodic review snapshot: joined a build in flight", "project", projectKey)
		}
		return res.Val.(periodicreview.Snapshot)
	case <-ctx.Done():
		return s.failedSnapshot(projectKey, windowDays, includeServerWide, ctx.Err())
	}
}
