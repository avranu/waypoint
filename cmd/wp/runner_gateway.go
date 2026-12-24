package main

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/textproto"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/core"
)

const (
	gatewayCLI = "gateway"
	// gatewayArchiveFallback is the most the gateway takes of a packed
	// checkout, and gatewayFileFallback its limit for one file, which it
	// would leave out anyway: leaving it out here keeps it from counting
	// against the first. The job says the real figures (agentJob.
	// GatewayArchiveMax, GatewayFileMax: Waypoint reads them from the
	// gateway); these are for a server that doesn't, the server's own
	// defaults.
	gatewayArchiveFallback = core.GatewayArchiveMax
	gatewayFileFallback    = core.GatewayFileMax
	// gatewayAdmitWait is how long a job keeps offering its task to a
	// gateway that says busy (its queue is full, it is restarting) before
	// the audit goes to its next model (shared with core.GatewayAdmitWait).
	gatewayAdmitWait = core.GatewayAdmitWait
	// gatewayUploadTimeout bounds one upload: to Waypoint, and from there
	// to the gateway, which answers once it has the task (shared with
	// core.GatewayRunnerUploadTimeout).
	gatewayUploadTimeout = core.GatewayRunnerUploadTimeout
	// gatewayResends is how often a task is sent again after the gateway
	// restarted under it (its kind "interrupted": safe to send again;
	// shared with core.GatewayResends).
	gatewayResends = core.GatewayResends
	// A job's result is held to what the server takes (core.RunnerResultMax, 2 MB, and the helpers' runs share it): the answer's text (Waypoint keeps
	// 60 KB of it) and its findings as JSON.
	gatewayAnswerMax = 60 << 10
	gatewayJSONMax   = 180 << 10
)

// gatewayPollEvery is how often a job asks Waypoint how its task goes.
var gatewayPollEvery = 10 * time.Second

// gatewayPollMaxMisses, gatewayPollMinMisses and gatewayPollFailAfter bound
// consecutive poll failures (HTTP 5xx such as 502, transport errors, or
// status "unknown" with error_kind "unreachable"). The 10-minute consecutive
// window matches gatewayAdmitWait so normal Waypoint or gateway deploys still
// recover cleanly (WP-2154, Audit #4380.2). gatewayPollWindow* add a
// sliding-window cap so flapping reachability (where an occasional HTTP 200
// resets the consecutive counter) cannot keep a wedged task alive indefinitely
// (WP-2362).
// gatewayDefaultQueueMax enforces a hard queued bound (matching
// core.GatewayQueueMax) even if an older server leaves GatewayQueueMax unset.
var (
	gatewayPollMaxMisses       = 60
	gatewayPollMinMisses       = 3
	gatewayPollFailAfter       = 10 * time.Minute
	gatewayPollWindow          = 20 * time.Minute
	gatewayPollWindowMaxMisses = 75
	gatewayPollWindowMinMisses = 6
	gatewayPollWindowFailAfter = 12 * time.Minute
	gatewayDefaultQueueMax     = core.GatewayQueueMax
	gatewayDefaultRunMax       = core.GatewayRunMax
)

// gatewayPollState carries the execution context shared between a fresh
// gateway audit and one resumed from a restart checkpoint (WP-2154).
type gatewayPollState struct {
	hx           *helperEnv
	bare         string
	baseSHA      string
	diffFrom     string
	work         string
	changed      []string
	prompt       string
	result       map[string]any
	view         *gatewayTaskView // non-nil when resuming directly into the poll loop
	sent         int
	queuedSince  time.Time
	runningSince time.Time
	taskSince    time.Time
	savedAt      time.Time
	startedAt    time.Time
}

// gatewayTaskView is Waypoint's answer about the job's task.
type gatewayTaskView struct {
	ID           string          `json:"id"`
	Status       string          `json:"status"` // queued, running, succeeded, failed, cancelled; refused, unknown
	Model        string          `json:"model"`
	Text         string          `json:"text"`
	JSON         json.RawMessage `json:"json"`
	ErrorKind    string          `json:"error_kind"`
	Error        string          `json:"error"`
	RetryAfter   int             `json:"retry_after"`
	ServerNow    int64           `json:"server_now,omitempty"`
	CreatedAt    int64           `json:"created_at,omitempty"`
	RunningAt    int64           `json:"running_at,omitempty"`
	InputTokens  int64           `json:"input_tokens"`
	OutputTokens int64           `json:"output_tokens"`
	CostUSD      float64         `json:"cost_usd"`
}

// serverTimestampAsLocal converts a server-clock Unix-millisecond timestamp
// (such as view.RunningAt or view.CreatedAt) into the runner's local clock
// domain using the elapsed duration measured purely on the server's clock
// (serverNowMS - serverTSMS). This eliminates cross-machine clock skew in
// both directions: a runner clock ahead of the server never inflates elapsed
// time into false cancellations, and a runner clock behind the server never
// loses elapsed time. Returns zero if either timestamp is unset.
func serverTimestampAsLocal(now time.Time, serverNowMS, serverTSMS int64) time.Time {
	if serverNowMS <= 0 || serverTSMS <= 0 {
		return time.Time{}
	}
	elapsedMS := serverNowMS - serverTSMS
	if elapsedMS < 0 {
		elapsedMS = 0
	}
	return now.Add(-time.Duration(elapsedMS) * time.Millisecond)
}

// effectiveGatewayTaskSince resolves the conservative earliest known start of
// the current gateway task in the runner's local clock domain from the
// runner's own taskSince and the server's elapsed task age (ServerNow - CreatedAt).
func effectiveGatewayTaskSince(now, taskSince time.Time, serverNowMS, serverCreatedAtMS int64) time.Time {
	best := taskSince
	if srv := serverTimestampAsLocal(now, serverNowMS, serverCreatedAtMS); !srv.IsZero() && (best.IsZero() || srv.Before(best)) {
		best = srv
	}
	if best.IsZero() {
		return now
	}
	return best
}

// effectiveGatewayRunningSince resolves the conservative earliest known start
// of a gateway task's running phase in the runner's local clock domain from
// all available evidence:
//   - the runner's already-observed runningSince (including checkpoint state),
//   - the server's persisted RunningAt converted via server-clock elapsed
//     duration (ServerNow - RunningAt), avoiding cross-machine clock skew,
//   - queuedSince + queueMax (or taskSince / server CreatedAt + queueMax) once
//     past that bound, protecting queued->running transitions across downtime
//     even against older servers,
//   - now if none of the above apply yet.
func effectiveGatewayRunningSince(now, runningSince, queuedSince, taskSince time.Time, serverNowMS, serverRunningAtMS, serverCreatedAtMS int64, queueMax time.Duration) time.Time {
	best := runningSince
	if srv := serverTimestampAsLocal(now, serverNowMS, serverRunningAtMS); !srv.IsZero() && (best.IsZero() || srv.Before(best)) {
		best = srv
	}
	if queueMax > 0 {
		srvCreated := serverTimestampAsLocal(now, serverNowMS, serverCreatedAtMS)
		for _, qStart := range []time.Time{queuedSince, taskSince, srvCreated} {
			if !qStart.IsZero() {
				if est := qStart.Add(queueMax); !est.After(now) && (best.IsZero() || est.Before(best)) {
					best = est
				}
			}
		}
	}
	if best.IsZero() {
		return now
	}
	return best
}

// execGatewayAudit runs the audit's model at the gateway over the checkout
// in work. changed are the files the change under audit touches (none for an
// audit of a whole repository); result holds what the job reports of the
// checkout already.
func (p *runnerProc) execGatewayAudit(ctx context.Context, run *jobRun, in agentJob, work string, changed []string, result map[string]any) outcome {
	return p.runGatewayPoll(ctx, run, in, &gatewayPollState{
		work:      work,
		changed:   changed,
		prompt:    in.Prompt,
		result:    result,
		startedAt: p.clock(),
	})
}

func (p *runnerProc) runGatewayPoll(ctx context.Context, run *jobRun, in agentJob, st *gatewayPollState) outcome {
	result := st.result
	if result == nil {
		result = map[string]any{}
		st.result = result
	}
	ended := func(view *gatewayTaskView) (outcome, bool) {
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			p.gatewayCancel(run)
			result["gateway_error"] = "timeout"
			if view != nil {
				result["gateway_task"] = view.ID
			}
			return outcome{State: "failed", Error: fmt.Sprintf("The audit through the gateway timed out after %s and was stopped.", run.timeout.Round(time.Second)), Result: result}, true
		case ctx.Err() != nil:
			p.gatewayCancel(run)
			return outcome{State: "cancelled", Error: "Stopped."}, true
		}
		return outcome{}, false
	}
	gave := func(view *gatewayTaskView, kind, format string, a ...any) outcome {
		result["gateway_error"] = kind
		if view != nil {
			result["gateway_task"], result["model"] = view.ID, view.Model
			result["answer"] = excerpt(view.Text, gatewayAnswerMax)
		}
		return outcome{State: "failed", Error: fmt.Sprintf(format, a...), Result: result}
	}
	saveCheckpoint := func(view *gatewayTaskView, sent int, queuedSince, runningSince, taskSince time.Time) outcome {
		var runs []helperRun
		var leads []panelLead
		var helperSessionIDs []string
		var helperLimitHit bool
		var helperLimitMsg string
		if st.hx != nil {
			runs, leads = st.hx.snapshotPanel()
			helperSessionIDs = st.hx.sessions()
			helperLimitHit, helperLimitMsg = st.hx.snapshotLimit()
		}
		snap := gatewayTaskView{}
		if view != nil {
			snap = *view
		}
		if snap.Status != "queued" && snap.Status != "running" && snap.Status != "unknown" {
			// If a terminal status arrived at the exact moment restart claimed
			// this job, resume into one fresh GET /gateway poll on the new wp.
			snap.Status = "running"
			snap.Text, snap.JSON, snap.ErrorKind, snap.Error = "", nil, "", ""
		}
		if run.job != nil && run.claimed != nil {
			cpRes := make(map[string]any, len(result))
			for k, v := range result {
				cpRes[k] = v
			}
			// Strip secrets and sandbox specs that resumed gateway audits do
			// not use so they are never persisted unnecessarily on disk.
			cpJob := *run.claimed
			cpJob.Token, cpJob.Sandbox, cpJob.Sessions = "", nil, nil
			cpStartedAt := st.startedAt
			if cpStartedAt.IsZero() && !st.savedAt.IsZero() {
				cpStartedAt = st.savedAt
			}
			run.job.checkpoint = &gatewayCheckpoint{
				Job:              cpJob,
				Lane:             run.job.lane,
				BareDir:          st.bare,
				BaseSHA:          st.baseSHA,
				DiffFrom:         st.diffFrom,
				WorkDir:          st.work,
				Changed:          slices.Clone(st.changed),
				Prompt:           st.prompt,
				Result:           cpRes,
				View:             snap,
				Sent:             sent,
				QueuedSince:      queuedSince,
				RunningSince:     runningSince,
				TaskSince:        taskSince,
				StartedAt:        cpStartedAt,
				HelperRuns:       runs,
				HelperSessionIDs: helperSessionIDs,
				HelperLimitHit:   helperLimitHit,
				HelperLimitMsg:   helperLimitMsg,
				PanelLeads:       leads,
				SavedAt:          p.clock(),
			}
		}
		return outcome{handoff: true}
	}

	var archive *os.File
	var size int64
	defer func() {
		if archive != nil {
			_ = archive.Close()
			_ = os.Remove(archive.Name())
		}
	}()
	packNow := func(appendLeftOut bool) (outcome, bool) {
		f, err := os.CreateTemp(p.cacheDir(), fmt.Sprintf("job%d-*.tar.gz", run.id))
		if err != nil {
			return failed("%v", err), false
		}
		archive = f
		limit, fileMax := in.GatewayArchiveMax, in.GatewayFileMax
		if limit <= 0 {
			limit = gatewayArchiveFallback
		}
		if fileMax <= 0 {
			fileMax = gatewayFileFallback
		}
		res, tier, err := p.packForGateway(ctx, run, in, st.work, st.changed, archive, limit, fileMax)
		tooLarge := errors.Is(err, errArchiveTooLarge)
		if appendLeftOut {
			if left := res.leftOutText(); left != "" && (err == nil || tooLarge) {
				result["left_out"] = left
			}
		}
		if tooLarge {
			what := "files over " + fmtMiB(gatewayTiers[len(gatewayTiers)-1].over)
			if res.Scoped {
				what += " and files outside the audit's paths"
			}
			return gave(nil, "body_too_large", "The checkout packs to more than %s, the most the gateway takes for an audit, even with %s left out.", fmtMiB(limit), what), false
		}
		if err != nil {
			return p.agentError(ctx, run, "can't pack the checkout: %v", err), false
		}
		sz, err := archive.Seek(0, io.SeekCurrent)
		if err != nil {
			return failed("%v", err), false
		}
		size = sz
		fmt.Fprintf(run.out, "Packed the checkout for the gateway: %d file%s, %.1f MiB\n", res.Files, pluralS(res.Files), float64(size)/(1<<20))
		if appendLeftOut && len(res.Left) > 0 {
			fmt.Fprintf(run.out, "Left out %d file%s (%s)%s: %s\n", len(res.Left), pluralS(len(res.Left)), fmtMiB(res.leftBytes()), tier, excerpt(res.leftOutText()+"; e.g. "+res.sample(4), 400))
			st.prompt += fmt.Sprintf("\n\nLeft out of this checkout, though they are in the repository (listed in %s/%s; their absence is not a finding): %s.", auditChangeDir, leftOutName, res.leftOutText())
		}
		return outcome{}, true
	}

	resuming := st.view != nil
	if !resuming {
		if out, ok := packNow(true); !ok {
			return out
		}
	}

	// Always bound both how long a task may wait queued at the gateway
	// (GatewayQueueMax, falling back to gatewayDefaultQueueMax, WP-2101,
	// WP-2362) and how long it may stay in status="running" without
	// finishing (GatewayRunMax, falling back to gatewayDefaultRunMax,
	// WP-2743). Both bounds are read off the wall clock so restart handoffs
	// and transient "unknown" polls never reset them.
	queueMax := time.Duration(in.GatewayQueueMax) * time.Second
	if queueMax <= 0 {
		queueMax = gatewayDefaultQueueMax
	}
	runMax := time.Duration(in.GatewayRunMax) * time.Second
	if runMax <= 0 {
		runMax = gatewayDefaultRunMax
	}

	path := fmt.Sprintf("/api/v1/runner/jobs/%d/gateway", run.id)
	for sent := st.sent; ; sent++ {
		var view *gatewayTaskView
		var queuedSince, runningSince, taskSince time.Time
		if resuming {
			view = st.view
			queuedSince = st.queuedSince
			runningSince = st.runningSince
			taskSince = st.taskSince
			if taskSince.IsZero() {
				// Legacy checkpoint without TaskSince: recover the earliest
				// known task-scoped timestamp (queuedSince, runningSince,
				// savedAt), and only fall back to job StartedAt (which
				// includes clone/pack/upload time) when no task-scoped
				// timestamp exists and sent == 0. When all local timestamps
				// are zero, leave taskSince zero until the first poll so a
				// server reporting CreatedAt + ServerNow supplies the true
				// task age.
				for _, cand := range []time.Time{st.queuedSince, st.runningSince, st.savedAt} {
					if !cand.IsZero() && (taskSince.IsZero() || cand.Before(taskSince)) {
						taskSince = cand
					}
				}
				if taskSince.IsZero() && st.sent == 0 && !st.startedAt.IsZero() {
					taskSince = st.startedAt
				}
			}
			if view.Status == "queued" && queuedSince.IsZero() && runningSince.IsZero() && !taskSince.IsZero() {
				queuedSince = taskSince
			}
			resuming = false
		} else {
			if archive == nil {
				if out, ok := packNow(false); !ok {
					return out
				}
			}
			var err error
			for began := time.Now(); ; {
				view, err = p.gatewayUpload(ctx, path, st.prompt, archive, size)
				if out, ok := ended(view); ok {
					return out
				}
				if err != nil {
					kind := "unreachable"
					var ae *apiError
					if errors.As(err, &ae) && ae.status >= 400 && ae.status < 500 {
						kind = "refused"
					}
					return gave(nil, kind, "Waypoint didn't take the audit for the gateway: %v", err)
				}
				if view.Status != "refused" {
					break
				}
				wait := time.Duration(view.RetryAfter) * time.Second
				if wait <= 0 || time.Since(began)+wait > gatewayAdmitWait {
					return gave(nil, orStr(view.ErrorKind, "server"), "The gateway didn't take the audit (%s): %s", orStr(view.ErrorKind, "no reason given"), view.Error)
				}
				fmt.Fprintf(run.out, "The gateway is busy (%s); offering the audit again in %s\n", orStr(view.ErrorKind, "no reason given"), wait)
				select {
				case <-ctx.Done():
				case <-time.After(wait):
				}
				if out, ok := ended(nil); ok {
					return out
				}
			}
			fmt.Fprintf(run.out, "The gateway took the audit as task %s (%s)\n", view.ID, view.Status)
			now := p.clock()
			taskSince = effectiveGatewayTaskSince(now, time.Time{}, view.ServerNow, view.CreatedAt)
			switch view.Status {
			case "queued":
				queuedSince = taskSince
			case "running":
				runningSince = effectiveGatewayRunningSince(now, time.Time{}, time.Time{}, taskSince, view.ServerNow, view.RunningAt, view.CreatedAt, queueMax)
			}
		}

		cancelStalled := func(ran time.Duration) outcome {
			if !p.leaveHandoffReady(run.job) {
				return saveCheckpoint(view, sent, queuedSince, runningSince, taskSince)
			}
			p.logf("Job #%d: gateway task %s cancelled after running for %s without finishing", run.id, view.ID, ran.Round(time.Second))
			p.gatewayCancel(run)
			return gave(view, core.GatewayStalled, "The audit stayed running at the gateway for %s without finishing and was stopped, so Waypoint can go on to another model.", ran.Round(time.Second))
		}
		cancelQueued := func(waited time.Duration) outcome {
			if !p.leaveHandoffReady(run.job) {
				return saveCheckpoint(view, sent, queuedSince, runningSince, taskSince)
			}
			p.logf("Job #%d: gateway task %s cancelled after staying queued for %s", run.id, view.ID, waited.Round(time.Second))
			p.gatewayCancel(run)
			return gave(view, "queued_too_long", "The audit stayed queued at the gateway for %s without starting and was stopped, so Waypoint can go on to another model.", waited.Round(time.Second))
		}

		said := view.Status
		misses := newGatewayMissTracker(p.clock(), gatewayPollEvery)

		markedReady := false
		if run.claimed != nil && (st.hx == nil || st.hx.panelDone()) {
			p.markHandoffReady(run.job)
			markedReady = true
		}

		for view.Status == "queued" || view.Status == "running" || view.Status == "unknown" {
			timer := time.NewTimer(gatewayPollEvery)
			for {
				var panelCh <-chan struct{}
				if run.claimed != nil && !markedReady && st.hx != nil {
					panelCh = st.hx.panelDoneChan()
				}
				select {
				case <-ctx.Done():
					timer.Stop()
					goto pollStep
				case <-panelCh:
					p.markHandoffReady(run.job)
					markedReady = true
				case <-timer.C:
					goto pollStep
				}
			}
		pollStep:
			if ctx.Err() != nil {
				if !p.leaveHandoffReady(run.job) {
					return saveCheckpoint(view, sent, queuedSince, runningSince, taskSince)
				}
				if out, ok := ended(view); ok {
					return out
				}
			}
			var next gatewayTaskView
			if err := p.c.callInto(ctx, "GET", path, nil, &next); err != nil {
				if ctx.Err() != nil {
					if !p.leaveHandoffReady(run.job) {
						return saveCheckpoint(view, sent, queuedSince, runningSince, taskSince)
					}
					if out, ok := ended(view); ok {
						return out
					}
				}
				var ae *apiError
				if errors.As(err, &ae) && ae.status >= 400 && ae.status < 500 {
					if !p.leaveHandoffReady(run.job) {
						return saveCheckpoint(view, sent, queuedSince, runningSince, taskSince)
					}
					return failed("Waypoint no longer knows the audit's task: %v", err)
				}
				now := p.clock()
				if !misses.inStreak() {
					fmt.Fprintf(run.out, "Can't ask Waypoint about the task (%v); asking again\n", err)
				}
				if detail, failNow := misses.missed(now, err.Error()); failNow {
					if !p.leaveHandoffReady(run.job) {
						return saveCheckpoint(view, sent, queuedSince, runningSince, taskSince)
					}
					p.logf("Job #%d: gateway task %s failed fast as unreachable (%s)", run.id, view.ID, detail)
					p.gatewayCancel(run)
					return gave(view, "unreachable", "Couldn't ask Waypoint about gateway task %s (%s).", view.ID, detail)
				}
				continue
			}
			if next.ID == "" {
				next.ID = view.ID
			}
			view = &next
			if view.Status == "unknown" && view.ErrorKind == "unreachable" {
				// Only count "unknown" answers caused by gateway unreachability
				// toward the fail-fast budget (WP-2154).
				now := p.clock()
				if !misses.inStreak() {
					fmt.Fprintf(run.out, "Waypoint can't reach the gateway about task %s (%s); asking again\n", view.ID, orStr(view.Error, view.ErrorKind))
				}
				if detail, failNow := misses.missed(now, orStr(view.Error, view.ErrorKind)); failNow {
					if !p.leaveHandoffReady(run.job) {
						return saveCheckpoint(view, sent, queuedSince, runningSince, taskSince)
					}
					p.logf("Job #%d: gateway task %s failed fast as unreachable (%s)", run.id, view.ID, detail)
					p.gatewayCancel(run)
					return gave(view, "unreachable", "The gateway stayed unreachable for task %s (%s).", view.ID, detail)
				}
				continue
			}
			now := p.clock()
			misses.answered(now)
			taskSince = effectiveGatewayTaskSince(now, taskSince, view.ServerNow, view.CreatedAt)
			if view.Status != said && (view.Status == "queued" || view.Status == "running") {
				fmt.Fprintf(run.out, "Task %s is %s\n", view.ID, view.Status)
				said = view.Status
			}
			switch view.Status {
			case "running":
				runningSince = effectiveGatewayRunningSince(now, runningSince, queuedSince, taskSince, view.ServerNow, view.RunningAt, view.CreatedAt, queueMax)
				queuedSince = time.Time{}
				if ran := now.Sub(runningSince); runMax > 0 && ran >= runMax {
					return cancelStalled(ran)
				}
			case "queued":
				if runningSince.IsZero() {
					queuedSince = effectiveGatewayTaskSince(now, queuedSince, view.ServerNow, view.CreatedAt)
					if !taskSince.IsZero() && taskSince.Before(queuedSince) {
						queuedSince = taskSince
					}
				} else if queuedSince.IsZero() {
					queuedSince = now
				}
				if !runningSince.IsZero() {
					if ran := now.Sub(runningSince); runMax > 0 && ran >= runMax {
						return cancelStalled(ran)
					}
				}
				if waited := now.Sub(queuedSince); queueMax > 0 && waited >= queueMax {
					return cancelQueued(waited)
				}
			case "unknown":
				// Non-unreachable "unknown" (e.g. an unrecognized non-terminal
				// status such as "paused") resets any unreachable miss streak
				// above, but must still obey the queue/running stall watchdogs
				// so a paused or unrecognized task cannot hang until the outer
				// 4h10m job timeout or drift past queueMax+runMax (Audit #5892.2,
				// #5892.5, #5915.2).
				hasServerRunning := !serverTimestampAsLocal(now, view.ServerNow, view.RunningAt).IsZero()
				switch {
				case !runningSince.IsZero() || hasServerRunning:
					runningSince = effectiveGatewayRunningSince(now, runningSince, queuedSince, taskSince, view.ServerNow, view.RunningAt, view.CreatedAt, queueMax)
					queuedSince = time.Time{}
					if ran := now.Sub(runningSince); runMax > 0 && ran >= runMax {
						return cancelStalled(ran)
					}
				case !queuedSince.IsZero():
					if waited := now.Sub(queuedSince); queueMax > 0 && waited >= queueMax {
						return cancelQueued(waited)
					}
				default:
					if ran := now.Sub(taskSince); runMax > 0 && ran >= runMax {
						return cancelStalled(ran)
					}
				}
			}
		}
		if !p.leaveHandoffReady(run.job) {
			return saveCheckpoint(view, sent, queuedSince, runningSince, taskSince)
		}
		switch {
		case view.Status == "succeeded" && len(view.JSON) > gatewayJSONMax:
			return gave(view, "output_limit", "The audit through the gateway answered %d KB of findings, more than a job's result holds.", len(view.JSON)>>10)
		case view.Status == "succeeded":
			fmt.Fprintf(run.out, "%s answered (%d tokens in, %d out)\n\n%s\n", orStr(view.Model, "The gateway"), view.InputTokens, view.OutputTokens, excerpt(view.Text, 4000))
			result["answer"], result["model"], result["gateway_task"] = excerpt(view.Text, gatewayAnswerMax), view.Model, view.ID
			result["tokens"] = tokenUse{Input: view.InputTokens, Output: view.OutputTokens, CostUSD: view.CostUSD}
			if js := bytes.TrimSpace(view.JSON); len(js) > 0 && string(js) != "null" {
				result["structured"] = view.JSON
			}
			return outcome{State: "done", Result: result}
		case view.ErrorKind == "interrupted" && sent < gatewayResends:
			fmt.Fprintf(run.out, "The gateway restarted under task %s; sending the audit again\n", view.ID)
		default:
			kind := orStr(view.ErrorKind, "server")
			return gave(view, kind, "The audit through the gateway %s (%s): %s", map[bool]string{true: "was cancelled there", false: "failed"}[view.Status == "cancelled"], kind, orStr(view.Error, "no reason given"))
		}
	}
}

// gatewayUpload hands Waypoint the prompt and the packed checkout for the
// job's task: multipart, the archive streamed from its file.
func (p *runnerProc) gatewayUpload(ctx context.Context, path, prompt string, archive *os.File, size int64) (*gatewayTaskView, error) {
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	var head bytes.Buffer
	mw := multipart.NewWriter(&head)
	if err := mw.WriteField("prompt", prompt); err != nil {
		return nil, err
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="repo"; filename="repo.tar.gz"`)
	h.Set("Content-Type", "application/gzip")
	if _, err := mw.CreatePart(h); err != nil {
		return nil, err
	}
	body := io.MultiReader(&head, io.LimitReader(archive, size), strings.NewReader("\r\n--"+mw.Boundary()+"--\r\n"))
	raw, err := p.c.sendTimeout(ctx, gatewayUploadTimeout, "POST", path, mw.FormDataContentType(), body)
	if err != nil {
		return nil, err
	}
	var view gatewayTaskView
	if err := json.Unmarshal(raw, &view); err != nil {
		return nil, fmt.Errorf("can't read what Waypoint said of the task: %w", err)
	}
	return &view, nil
}

// gatewayCancel stops the job's task at the gateway after the job itself
// was stopped or ran out of time; the job's own context is over by then.
func (p *runnerProc) gatewayCancel(run *jobRun) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := p.c.callCtx(ctx, "POST", fmt.Sprintf("/api/v1/runner/jobs/%d/gateway/cancel", run.id), nil); err != nil && !isNotFound(err) {
		fmt.Fprintf(run.out, "Couldn't stop the task at the gateway (%v); it ends at its own time limit\n", err)
	}
}

var errArchiveTooLarge = errors.New("the archive is too large")

// limitWriter fails once more than max bytes were written through it.
type limitWriter struct {
	w    io.Writer
	left int64
}

func (l *limitWriter) Write(b []byte) (int, error) {
	if int64(len(b)) > l.left {
		return 0, errArchiveTooLarge
	}
	l.left -= int64(len(b))
	return l.w.Write(b)
}

// leftOutName is the generated list, in auditChangeDir of the archive only,
// of what the checkout leaves out of what the model is given.
const leftOutName = "left-out.txt"

// leftListsName is the reason for a repository's own file at the list's
// path, which the list replaces.
const leftListsName = "named as Waypoint's list"

// leftOutHeader heads the list of what was left out. Binary files and those
// over the gateway's per-file limit are always among the reasons; files over
// a size or outside the audit's paths only when the whole checkout was too
// big for the gateway, which is when left holds them.
func leftOutHeader(left []leftOut) string {
	var b strings.Builder
	b.WriteString("These files exist in the repository but are not in this copy of it.\n")
	b.WriteString("Some are binary or over the gateway's per-file limit.\n")
	if slices.ContainsFunc(left, func(l leftOut) bool { return l.Reason != "binary" && l.Reason != "large" && l.Reason != leftListsName }) {
		b.WriteString("The whole checkout was too big for the gateway, so files over a size or outside the audit's paths were left out too.\n")
	}
	b.WriteString("Their absence is not a finding. Columns, one file a line: path, bytes, reason, tab-separated.\n")
	b.WriteString("A path in double quotes has a tab, newline or other odd character in it, escaped as in a Go string.\n")
	return b.String()
}

// listPath is a repository path as the left-out list and the job's log write
// it: as it is, unless it has a character that doesn't print (a tab or
// newline would add or split the list's rows; a line separator or a bidi
// control could pass for one), isn't UTF-8 or starts with a double quote,
// when it is quoted as a Go string. A row is then always one line of three
// fields, whatever the repository names its files.
func listPath(p string) string {
	if strings.HasPrefix(p, `"`) || !utf8.ValidString(p) || strings.ContainsFunc(p, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strconv.Quote(p)
	}
	return p
}

// gatewayTier is one stricter way to pack a checkout that was too large:
// files over `over` bytes stay out and, with scope, so does every file the
// audit's paths and exclusions leave out.
type gatewayTier struct {
	over  int64
	scope bool
}

// gatewayTiers are tried in order after a plain pack didn't fit, stopping at
// the first that does. The scope tier only applies to an audit with a scope.
var gatewayTiers = []gatewayTier{{over: 1 << 20}, {over: 256 << 10}, {over: 256 << 10, scope: true}, {over: 64 << 10, scope: true}}

// leftOut is a file the archive leaves out.
type leftOut struct {
	Path   string
	Size   int64
	Reason string // binary, large, "over 256 KiB", "out of scope"
}

// packOptions says what packCheckout leaves out and how much it may write.
type packOptions struct {
	ArchiveMax int64 // bytes in all (errArchiveTooLarge)
	FileMax    int64 // a file over it is left out as "large"
	// Over, when > 0, leaves out files over that many bytes ("over 256 KiB"),
	// and Out, when set, those it says are out of scope; Keep names the files
	// neither applies to (the change's own, and auditChangeDir's). Keep
	// protects a file from those two cuts (the fit cuts) only: a binary file
	// and one over FileMax stay out whatever Keep says.
	Over int64
	Out  func(path string) bool
	Keep func(path string) bool
}

// packResult is what a pack put in and left out, by path.
type packResult struct {
	Files int
	Left  []leftOut
	// Scoped: the pass also left out what the audit's paths and exclusions
	// leave out (set by packForGateway).
	Scoped bool
}

func (r packResult) leftBytes() (n int64) {
	for _, l := range r.Left {
		n += l.Size
	}
	return n
}

// leftOutText is the left-out files said in a sentence's worth, by reason:
// "350 binary files (16.9 MiB), 5 files over 256 KiB (2.1 MiB)"; "" if none.
func (r packResult) leftOutText() string {
	var order []string
	n, size := map[string]int{}, map[string]int64{}
	for _, l := range r.Left {
		if n[l.Reason] == 0 {
			order = append(order, l.Reason)
		}
		n[l.Reason]++
		size[l.Reason] += l.Size
	}
	var parts []string
	for _, reason := range order {
		files := map[bool]string{true: "file", false: "files"}[n[reason] == 1]
		var what string
		switch reason {
		case "binary":
			what = "binary " + files
		case "large":
			what = files + " over the gateway's per-file limit"
		default:
			what = files + " " + reason
		}
		parts = append(parts, fmt.Sprintf("%d %s (%s)", n[reason], what, fmtMiB(size[reason])))
	}
	return strings.Join(parts, ", ")
}

// sample names up to n of the left-out files, the largest first.
func (r packResult) sample(n int) string {
	left := slices.Clone(r.Left)
	slices.SortStableFunc(left, func(a, b leftOut) int { return cmp.Compare(b.Size, a.Size) })
	var names []string
	for _, l := range left[:min(n, len(left))] {
		names = append(names, listPath(l.Path))
	}
	return strings.Join(names, ", ")
}

// fmtMiB is a size in MiB, to a tenth when it isn't whole.
func fmtMiB(n int64) string {
	if n%(1<<20) == 0 {
		return fmt.Sprintf("%d MiB", n>>20)
	}
	if n < 1<<10 {
		return fmt.Sprintf("%d B", n)
	}
	if n < 1<<20 {
		if n%(1<<10) == 0 {
			return fmt.Sprintf("%d KiB", n>>10)
		}
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}

// packForGateway packs the checkout into archive for a gateway that takes
// limit bytes of it and fileMax of one file: whole, and if that is too
// large, again with gatewayTiers' stricter ones, the first that fits. tier
// says which one applied (" (the checkout was over 20 MiB: files over 1 MiB
// left out)"; "" for a plain pack). Past the last it answers
// errArchiveTooLarge, and the result is what that last pass left out. The
// change's own files (changed, as git lists them: auditRange.files) and its
// copy in auditChangeDir are protected from the stricter passes' cuts, not
// from the binary and per-file-limit rules, which apply in every pass.
func (p *runnerProc) packForGateway(ctx context.Context, run *jobRun, in agentJob, work string, changed []string, archive *os.File, limit, fileMax int64) (res packResult, tier string, err error) {
	mine := make(map[string]bool, len(changed))
	for _, f := range changed {
		mine[f] = true
	}
	keep := func(path string) bool {
		return path == auditChangeDir || strings.HasPrefix(path, auditChangeDir+"/") || mine[path]
	}
	passes := append([]gatewayTier{{}}, gatewayTiers...)
	var out func(string) bool
	resolved := false
	for i, t := range passes {
		if t.scope && !resolved {
			// Only now, once sizes alone weren't enough.
			out, resolved = p.scopeOut(ctx, run, work, in), true
		}
		if t.scope && out == nil && t.over == passes[i-1].over {
			continue // no scope to go by: this pass would repeat the last
		}
		if i > 0 {
			if err := archive.Truncate(0); err != nil {
				return res, "", err
			}
		}
		if _, err := archive.Seek(0, io.SeekStart); err != nil {
			return res, "", err
		}
		opt := packOptions{ArchiveMax: limit, FileMax: fileMax, Over: t.over, Keep: keep}
		if t.scope {
			opt.Out = out
		}
		res, err = packCheckout(work, archive, opt)
		res.Scoped = opt.Out != nil
		if err == nil {
			if i > 0 {
				what := "files over " + fmtMiB(t.over)
				if t.scope && out != nil {
					what += " and files out of scope"
				}
				tier = fmt.Sprintf(" (the checkout was over %s: %s left out)", fmtMiB(limit), what)
			}
			return res, tier, nil
		}
		if !errors.Is(err, errArchiveTooLarge) {
			return res, "", err
		}
		fmt.Fprintf(run.out, "The checkout packs to more than %s", fmtMiB(limit))
		if i+1 < len(passes) {
			fmt.Fprintf(run.out, "; packing again with stricter limits\n")
		} else {
			fmt.Fprintf(run.out, " even so\n")
		}
	}
	return res, "", err
}

// scopeOut answers which files the audit's paths and exclusions leave out,
// by what git lists of them in work, untracked files too (nil when git can't say, which the log
// notes: the audit then has no scope to go by).
func (p *runnerProc) scopeOut(ctx context.Context, run *jobRun, work string, in agentJob) func(string) bool {
	if len(in.DiffPaths) == 0 && len(in.DiffExclude) == 0 {
		return nil // the audit names no scope
	}
	list := func(specs []string) (map[string]bool, error) {
		raw, err := p.gitRaw(ctx, work, nil, nil, append([]string{"ls-files", "-z", "--cached", "--others", "--"}, specs...)...)
		if err != nil {
			return nil, err
		}
		set := map[string]bool{}
		for _, f := range strings.FieldsFunc(raw, func(r rune) bool { return r == 0 }) {
			set[f] = true
		}
		return set, nil
	}
	var inside, outside map[string]bool
	var err error
	if len(in.DiffPaths) > 0 {
		inside, err = list(in.DiffPaths)
	}
	if err == nil && len(in.DiffExclude) > 0 {
		outside, err = list(in.DiffExclude)
	}
	if err != nil {
		fmt.Fprintf(run.out, "Can't tell which files the audit's paths leave out (%v); going by file sizes alone\n", err)
		return nil
	}
	return func(path string) bool {
		return (inside != nil && !inside[path]) || outside[path]
	}
}

// packCheckout writes the files of the checkout in work to w as a gzipped
// tar: regular files only (git's own directory, links and devices stay
// out, and nothing is followed out of work), no binary file (a NUL in its
// first 8000 bytes, as git tells them), none over opt.FileMax, those opt
// asks to leave out, and no more than opt.ArchiveMax bytes in all
// (errArchiveTooLarge). Binary and over-FileMax are checked before opt.Keep
// on purpose (the gateway refuses a file over its per-file limit, and binary
// is never sent), so Keep protects a file from opt.Out and opt.Over only. When something was left out, a list of it goes in as
// auditChangeDir/left-out.txt, last.
func packCheckout(work string, w io.Writer, opt packOptions) (res packResult, err error) {
	root, err := os.OpenRoot(work)
	if err != nil {
		return res, err
	}
	defer func() { _ = root.Close() }()
	zw := gzip.NewWriter(&limitWriter{w: w, left: opt.ArchiveMax})
	tw := tar.NewWriter(zw)
	listName := auditChangeDir + "/" + leftOutName
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		size := info.Size()
		skip := func(reason string) error {
			res.Left = append(res.Left, leftOut{Path: path, Size: size, Reason: reason})
			return nil
		}
		if path == listName {
			// The repository's own file of that name: the list takes its place.
			return skip(leftListsName)
		}
		f, err := root.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		head := make([]byte, 8000)
		n, err := io.ReadFull(f, head)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return err
		}
		head = head[:n]
		switch {
		case bytes.IndexByte(head, 0) >= 0:
			return skip("binary")
		case size > opt.FileMax:
			return skip("large")
		case opt.Keep != nil && opt.Keep(path):
		case opt.Out != nil && opt.Out(path):
			return skip("out of scope")
		case opt.Over > 0 && size > opt.Over:
			return skip("over " + fmtMiB(opt.Over))
		}
		mode := int64(0o644)
		if info.Mode()&0o111 != 0 {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: path, Mode: mode, Size: size}); err != nil {
			return err
		}
		if _, err := io.CopyN(tw, io.MultiReader(bytes.NewReader(head), f), size); err != nil {
			return err
		}
		res.Files++
		return nil
	})
	if err == nil && len(res.Left) > 0 {
		slices.SortFunc(res.Left, func(a, b leftOut) int { return cmp.Compare(a.Path, b.Path) })
		var list strings.Builder
		list.WriteString(leftOutHeader(res.Left))
		for _, l := range res.Left {
			fmt.Fprintf(&list, "%s\t%d\t%s\n", listPath(l.Path), l.Size, l.Reason)
		}
		err = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: listName, Mode: 0o644, Size: int64(list.Len())})
		if err == nil {
			_, err = io.WriteString(tw, list.String())
		}
	}
	if err == nil {
		err = tw.Close()
	}
	if err == nil {
		err = zw.Close()
	}
	return res, err
}
