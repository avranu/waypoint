package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// handoffState tracks whether a running job is parked in lightweight remote
// gateway polling and can be checkpointed across an in-place runner upgrade
// restart (WP-2154).
type handoffState int

const (
	handoffNone    handoffState = iota // local work in flight; blocks restart
	handoffReady                       // parked in gateway poll loop; may be handed off
	handoffClaimed                     // claimed by the runner loop for restart checkpoint
)

// gatewayHandoffMaxAge bounds how old a saved checkpoint file may be before
// startup discards it instead of resuming stale state.
const gatewayHandoffMaxAge = 6 * time.Hour

// restartJobWait bounds how long finishRestart waits for claimed jobs to
// checkpoint before it stops the ones that haven't (a var for tests).
var restartJobWait = 20 * time.Second

// gatewayCheckpoint is the persisted state of one gateway/audit job suspended
// across an in-place runner upgrade restart.
// Unexported helperRun fields (dropWhy, rereadLeads) are only used for logs
// emitted before checkpointing and need not be persisted.
type gatewayCheckpoint struct {
	Job              claimedJob      `json:"job"`
	Lane             string          `json:"lane,omitempty"`
	BareDir          string          `json:"bare_dir"`
	BaseSHA          string          `json:"base_sha"`
	DiffFrom         string          `json:"diff_from,omitempty"`
	WorkDir          string          `json:"work_dir"`
	Changed          []string        `json:"changed,omitempty"`
	Prompt           string          `json:"prompt"`
	Result           map[string]any  `json:"result"`
	View             gatewayTaskView `json:"view"`
	Sent             int             `json:"sent"`
	QueuedSince      time.Time       `json:"queued_since,omitzero"`
	RunningSince     time.Time       `json:"running_since,omitzero"`
	TaskSince        time.Time       `json:"task_since,omitzero"`
	StartedAt        time.Time       `json:"started_at"`
	LogOffset        int64           `json:"log_offset"`
	HelperRuns       []helperRun     `json:"helper_runs,omitempty"`
	HelperSessionIDs []string        `json:"helper_session_ids,omitempty"`
	HelperLimitHit   bool            `json:"helper_limit_hit,omitempty"`
	HelperLimitMsg   string          `json:"helper_limit_msg,omitempty"`
	PanelLeads       []panelLead     `json:"panel_leads,omitempty"`
	SavedAt          time.Time       `json:"saved_at"`
}

// handoffPath keys the checkpoint file by both server URL hash and runner ID
// so runners on the same host talking to different Waypoint servers never
// collide in a shared cacheDir.
func (p *runnerProc) handoffPath() string {
	srv := ""
	if p.c != nil {
		srv = p.c.server()
	}
	sum := sha256.Sum256([]byte(srv))
	return filepath.Join(p.cacheDir(), fmt.Sprintf("gateway-handoff-%s-%d.json", hex.EncodeToString(sum[:6]), p.id))
}

// canHandoffOnRestart reports whether restarting onto release ready may hand
// off parked gateway jobs. Only forward upgrades of a registered runner do:
// a downgrade to an older binary that may not know about handoffs waits for
// active jobs instead.
func (p *runnerProc) canHandoffOnRestart(ready string) bool {
	return p.id != 0 && releaseAfter(ready, version)
}

// markHandoffReady marks a gateway polling job safe to checkpoint across a
// runner upgrade restart and wakes a held poll loop if a restart is waiting.
func (p *runnerProc) markHandoffReady(aj *activeJob) {
	if aj == nil {
		return
	}
	p.mu.Lock()
	changed := false
	if aj.handoff == handoffNone && !aj.cancelled.Load() {
		aj.handoff = handoffReady
		changed = true
	}
	p.mu.Unlock()
	if changed {
		p.wake()
	}
}

// leaveHandoffReady returns ownership of a job to its goroutine before it
// performs non-idempotent work (cancel, resend, helper join, or finish). It
// returns false if the main loop has already claimed the job for a restart.
func (p *runnerProc) leaveHandoffReady(aj *activeJob) bool {
	if aj == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if aj.handoff == handoffClaimed {
		return false
	}
	aj.handoff = handoffNone
	return true
}

// hasBlockingJobs reports whether any active job prevents restarting onto
// release ready. Parked gateway-polling jobs do not block a forward upgrade.
func (p *runnerProc) hasBlockingJobs(ready string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.jobs) == 0 {
		return false
	}
	if !p.canHandoffOnRestart(ready) {
		return true
	}
	for _, aj := range p.jobs {
		if aj.handoff != handoffReady || aj.cancelled.Load() {
			return true
		}
	}
	return false
}

// tryClaimForRestart atomically verifies that no blocking jobs are running and,
// if any parked gateway-polling jobs exist, claims them for checkpointing and
// cancels their contexts so their poll loops exit immediately.
func (p *runnerProc) tryClaimForRestart(ready string) (bool, []*activeJob) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.jobs) == 0 {
		return true, nil
	}
	if !p.canHandoffOnRestart(ready) {
		return false, nil
	}
	for _, aj := range p.jobs {
		if aj.handoff != handoffReady || aj.cancelled.Load() {
			return false, nil
		}
	}
	claimed := make([]*activeJob, 0, len(p.jobs))
	for _, aj := range p.jobs {
		aj.handoff = handoffClaimed
		claimed = append(claimed, aj)
		if aj.cancel != nil {
			aj.cancel()
		}
	}
	return true, claimed
}

// finishRestart waits for claimed gateway-polling jobs to flush their logs and
// produce checkpoints, then persists those checkpoints before exec'ing the new
// wp binary. If persistence fails, it stops the remote tasks and reports the
// jobs stopped so Waypoint requeues them cleanly instead of stranding them.
func (p *runnerProc) finishRestart(reportStop context.CancelFunc, claimed []*activeJob) {
	if len(claimed) == 0 {
		p.stopAll(reportStop)
		return
	}
	p.waitJobs(restartJobWait)
	// A claimed job still running at this point has neither checkpointed nor
	// reported its end, and reportStop cuts off any report it sends from now
	// on. Note which ones these are now: each job goroutine removes itself
	// from p.jobs before wg.Done, so after wg.Wait none would be found.
	p.mu.Lock()
	unsettled := make(map[*activeJob]bool, len(claimed))
	for _, aj := range claimed {
		if p.jobs[aj.id] == aj {
			unsettled[aj] = true
		}
	}
	p.mu.Unlock()
	reportStop()
	p.wg.Wait()

	var cps []gatewayCheckpoint
	var missing []int64
	for _, aj := range claimed {
		if aj.checkpoint != nil {
			cps = append(cps, *aj.checkpoint)
			continue
		}
		if unsettled[aj] {
			missing = append(missing, aj.id)
		}
	}
	// A claimed job that outlived the wait without a checkpoint would
	// otherwise stay "running" server-side with its remote task alive; stop it
	// so Waypoint retries it.
	for _, id := range missing {
		p.logf("Job %d: no gateway checkpoint before restart; stopping it so Waypoint retries it.", id)
		rctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		p.gatewayCancel(&jobRun{id: id, out: newLogSink()})
		p.finishCtx(rctx, id, outcome{State: "cancelled", Error: "The runner was stopped."})
		cancel()
	}
	if len(cps) == 0 {
		return
	}
	if err := p.writeGatewayCheckpoints(cps); err != nil {
		p.logf("Couldn't save %d gateway checkpoint%s (%v); stopping those jobs so Waypoint retries them.", len(cps), pluralS(len(cps)), err)
		p.abortFailedCheckpoints(cps)
		return
	}
	p.logf("Handed off %d gateway audit job%s across runner restart.", len(cps), pluralS(len(cps)))
}

func (p *runnerProc) writeGatewayCheckpoints(cps []gatewayCheckpoint) error {
	if err := os.MkdirAll(p.cacheDir(), 0o750); err != nil {
		return err
	}
	raw, err := json.Marshal(cps)
	if err != nil {
		return err
	}
	path := p.handoffPath()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// abortFailedCheckpoints cleans up worktrees, cancels remote tasks, and
// reports stopped with a bounded context when the runner could not write its
// handoff file to disk.
func (p *runnerProc) abortFailedCheckpoints(cps []gatewayCheckpoint) {
	rctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, cp := range cps {
		p.cleanupWorktree(cp.BareDir, cp.WorkDir)
		p.gatewayCancel(&jobRun{id: cp.Job.ID, out: newLogSink()})
		p.finishCtx(rctx, cp.Job.ID, outcome{State: "cancelled", Error: "The runner was stopped."})
	}
}

func (p *runnerProc) discardCheckpoint(cp gatewayCheckpoint, reason string) {
	p.cleanupWorktree(cp.BareDir, cp.WorkDir)
	if cp.Job.ID == 0 {
		return
	}
	p.gatewayCancel(&jobRun{id: cp.Job.ID, out: newLogSink()})
	rctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	p.finishCtx(rctx, cp.Job.ID, outcome{State: "cancelled", Error: reason})
}

func (p *runnerProc) cleanupWorktree(bare, work string) {
	if work == "" {
		return
	}
	reapWorkdirProcs(work)
	bg := context.Background()
	if bare != "" {
		_, _ = p.git(bg, bare, "worktree", "remove", "--force", work)
		_, _ = p.git(bg, bare, "worktree", "prune")
	}
	_ = os.RemoveAll(work)
	_ = os.Remove(work + ".schema.json")
}

// resumeGatewayHandoffs loads any gateway/audit checkpoints saved before an
// in-place restart and starts their polling goroutines BEFORE the runner sends
// its first poll, so in.Running already lists them and Waypoint never marks
// them lost.
func (p *runnerProc) resumeGatewayHandoffs(ctx context.Context) {
	if p.id == 0 {
		return
	}
	path := p.handoffPath()
	raw, err := os.ReadFile(path) // #nosec G304 -- runner's own handoff file in cacheDir
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			p.logf("Couldn't read gateway handoff file %s: %v", path, err)
		}
		return
	}
	var cps []gatewayCheckpoint
	if err := json.Unmarshal(raw, &cps); err != nil {
		p.logf("Ignoring unreadable gateway handoff file %s: %v", path, err)
		_ = os.Remove(path)
		return
	}
	now := p.clock()
	for i := range cps {
		cp := cps[i]
		if cp.Job.ID == 0 || cp.View.ID == "" {
			p.discardCheckpoint(cp, "The runner was stopped.")
			continue
		}
		if !cp.SavedAt.IsZero() && now.Sub(cp.SavedAt) > gatewayHandoffMaxAge {
			p.logf("Job %d: discarding expired gateway handoff (saved %s ago)", cp.Job.ID, now.Sub(cp.SavedAt).Round(time.Second))
			p.discardCheckpoint(cp, "The runner was stopped.")
			continue
		}
		p.startResumedGatewayJob(ctx, cp)
	}
	_ = os.Remove(path)
}

func (p *runnerProc) startResumedGatewayJob(ctx context.Context, cp gatewayCheckpoint) {
	jctx, cancel := context.WithCancel(ctx)
	lane := cp.Lane
	if lane == "" {
		lane = cp.Job.Lane
	}
	if lane == "" {
		lane = jobLane(cp.Job.Kind)
	}
	aj := &activeJob{id: cp.Job.ID, cancel: cancel, lane: lane}
	p.mu.Lock()
	p.jobs[cp.Job.ID] = aj
	p.mu.Unlock()
	p.wg.Add(1)
	p.logf("Job %d (%s): resuming gateway task %s after runner restart", cp.Job.ID, cp.Job.Kind, cp.View.ID)
	go func() {
		defer p.wg.Done()
		defer func() {
			p.mu.Lock()
			delete(p.jobs, cp.Job.ID)
			p.mu.Unlock()
			p.wake()
		}()
		p.runResumedGatewayJob(jctx, aj, cp)
	}()
}

func (p *runnerProc) runResumedGatewayJob(ctx context.Context, aj *activeJob, cp gatewayCheckpoint) {
	sink := newLogSinkAt(cp.LogOffset)
	timeout := time.Duration(cp.Job.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	job := cp.Job
	run := &jobRun{
		id:        job.ID,
		kind:      job.Kind,
		title:     job.Title,
		timeout:   timeout,
		out:       sink,
		token:     job.Token,
		launch:    job.Launch,
		cancelled: &aj.cancelled,
		job:       aj,
		claimed:   &job,
	}
	var logs sync.WaitGroup
	logs.Add(1)
	go func() {
		defer logs.Done()
		sink.run(p.reportCtx, p.sendLog(job.ID, sink), func() { p.cancelJob(job.ID) })
	}()

	o := p.safeExecResumedGatewayAudit(ctx, run, cp)
	if o.handoff {
		sink.close()
		logs.Wait()
		taskID := cp.View.ID
		if aj.checkpoint != nil {
			aj.checkpoint.LogOffset = sink.sentOffset()
			if aj.checkpoint.View.ID != "" {
				taskID = aj.checkpoint.View.ID
			}
		}
		p.logf("Job %d: checkpointed gateway task %s for runner restart", job.ID, taskID)
		return
	}
	o = settleOutcome(ctx, &aj.cancelled, o)
	o = fitResult(o, resultLimit, sink)
	sink.close()
	logs.Wait()
	p.logf("Job %d: %s%s", job.ID, o.State, map[bool]string{true: " (" + o.Error + ")"}[o.Error != ""])
	p.finish(job.ID, o)
}

func (p *runnerProc) safeExecResumedGatewayAudit(ctx context.Context, run *jobRun, cp gatewayCheckpoint) (o outcome) {
	defer func() {
		if r := recover(); r != nil {
			o = failed("internal error in the runner: %v", r)
		}
	}()
	return p.execResumedGatewayAudit(ctx, run, cp)
}

func (p *runnerProc) execResumedGatewayAudit(ctx context.Context, run *jobRun, cp gatewayCheckpoint) (o outcome) {
	var in agentJob
	if err := json.Unmarshal(cp.Job.Input, &in); err != nil {
		p.gatewayCancel(run)
		p.cleanupWorktree(cp.BareDir, cp.WorkDir)
		return failed("bad resumed job input: %v", err)
	}
	in.ReadOnly, in.Push, in.Branch, in.Permission = true, false, "", "read"

	handedOff := false
	work := cp.WorkDir
	defer func() {
		if handedOff {
			return
		}
		p.cleanupWorktree(cp.BareDir, work)
	}()

	startedAt := cp.StartedAt
	if startedAt.IsZero() && !cp.SavedAt.IsZero() {
		startedAt = cp.SavedAt
	}
	if startedAt.IsZero() {
		startedAt = p.clock()
	}
	var hx *helperEnv
	defer func() {
		if handedOff {
			return
		}
		var helperIDs []string
		if hx != nil {
			helperIDs = hx.sessions()
		} else if len(cp.HelperSessionIDs) > 0 {
			helperIDs = cp.HelperSessionIDs
		}
		var handoffDrv *cliDriver
		if resMap, ok := o.Result.(map[string]any); ok {
			if sid, _ := resMap["session_id"].(string); strings.TrimSpace(sid) != "" {
				handoffDrv = &cliDriver{sessionID: strings.TrimSpace(sid)}
			}
		}
		if handoffDrv == nil && cp.Result != nil {
			if sid, _ := cp.Result["session_id"].(string); strings.TrimSpace(sid) != "" {
				handoffDrv = &cliDriver{sessionID: strings.TrimSpace(sid)}
			}
		}
		o = p.keepTranscripts(ctx, run, in, work, startedAt, handoffDrv, o, helperIDs...)
	}()
	remaining := startedAt.Add(run.timeout).Sub(p.clock())
	if remaining <= 0 {
		p.gatewayCancel(run)
		res := maps.Clone(cp.Result)
		if res == nil {
			res = map[string]any{"cli": in.CLI}
		}
		if len(cp.HelperRuns) > 0 {
			res["helpers"] = cp.HelperRuns
		}
		if len(cp.HelperSessionIDs) > 0 {
			res["helper_session_ids"] = cp.HelperSessionIDs
		}
		res["gateway_error"] = "timeout"
		res["gateway_task"] = cp.View.ID
		return outcome{State: "failed", Error: fmt.Sprintf("The audit through the gateway timed out after %s and was stopped.", run.timeout.Round(time.Second)), Result: res}
	}
	tctx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()

	// Ensure the detached worktree still exists (needed for helper verify/combine
	// or a rare interrupted resend). Recreate from the bare clone if missing.
	needCheckout := false
	if work == "" {
		if err := os.MkdirAll(filepath.Join(p.cacheDir(), "work"), 0o750); err != nil {
			p.gatewayCancel(run)
			return failed("%v", err)
		}
		dir, err := os.MkdirTemp(filepath.Join(p.cacheDir(), "work"), fmt.Sprintf("job%d-", run.id))
		if err != nil {
			p.gatewayCancel(run)
			return failed("%v", err)
		}
		// git worktree add requires a nonexistent or empty target; remove the
		// placeholder dir and track needCheckout explicitly so checkout runs.
		_ = os.Remove(dir)
		work = dir
		needCheckout = true
	} else if _, err := os.Stat(work); errors.Is(err, os.ErrNotExist) {
		needCheckout = true
	}
	if needCheckout && cp.BareDir != "" && cp.BaseSHA != "" {
		if err := os.MkdirAll(filepath.Dir(work), 0o750); err != nil {
			p.gatewayCancel(run)
			return failed("%v", err)
		}
		if _, err := p.git(tctx, cp.BareDir, "worktree", "add", "--detach", "--quiet", work, cp.BaseSHA); err != nil {
			p.gatewayCancel(run)
			return p.agentError(tctx, run, "%v", err)
		}
		if _, err := removeEscapingLinks(work); err != nil {
			p.gatewayCancel(run)
			return failed("can't make the checkout safe to read: %v", err)
		}
		if cp.DiffFrom != "" {
			ch := auditRange{from: cp.DiffFrom, to: cp.BaseSHA, paths: in.DiffPaths, exclude: in.DiffExclude}
			if _, err := p.auditDiff(tctx, work, &ch, auditDiffMax); err != nil {
				p.gatewayCancel(run)
				return p.agentError(tctx, run, "%v", err)
			}
		}
	}

	if in.Helpers != nil {
		hx = p.newHelpers(run, in.Helpers, work)
		hx.restorePanel(cp.HelperRuns, cp.PanelLeads)
		hx.restoreSessions(cp.HelperSessionIDs)
		hx.restoreLimit(cp.HelperLimitHit, cp.HelperLimitMsg)
		defer func() {
			if !handedOff {
				o = hx.attach(o)
			}
		}()
	}

	fmt.Fprintf(run.out, "Resumed waiting on gateway task %s after runner restart\n", cp.View.ID)
	res := maps.Clone(cp.Result)
	if res == nil {
		res = map[string]any{"cli": in.CLI}
	}
	view := cp.View
	st := &gatewayPollState{
		hx:           hx,
		bare:         cp.BareDir,
		baseSHA:      cp.BaseSHA,
		diffFrom:     cp.DiffFrom,
		work:         work,
		changed:      slices.Clone(cp.Changed),
		prompt:       cp.Prompt,
		result:       res,
		view:         &view,
		sent:         cp.Sent,
		queuedSince:  cp.QueuedSince,
		runningSince: cp.RunningSince,
		taskSince:    cp.TaskSince,
		savedAt:      cp.SavedAt,
		startedAt:    cp.StartedAt,
	}
	out := p.runGatewayPoll(tctx, run, in, st)
	if out.handoff {
		handedOff = true
		return out
	}
	if hx != nil && out.State == "done" {
		hx.join(tctx, res)
	} else if hx != nil {
		hx.reviewerFailed()
	}
	return out
}
