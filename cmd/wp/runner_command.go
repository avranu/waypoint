package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// The shapes of the jobs a server sends (internal/core/contracts.go); the
// runner reads only what it needs.
type commandJob struct {
	Command  string            `json:"command"`
	Dir      string            `json:"dir"`
	Env      map[string]string `json:"env"`
	KeepKeys bool              `json:"keep_api_keys"`
}

type fileChange struct {
	Path    string `json:"path"`
	BaseSHA string `json:"base_sha"`
	Content string `json:"content"`
	Delete  bool   `json:"delete"`
}

type applyJob struct {
	Dir    string       `json:"dir"`
	Files  []fileChange `json:"files"`
	Commit string       `json:"commit"`
	Push   bool         `json:"push"`
}

type reviewDiffFile struct {
	Path string `json:"path"`
	Diff string `json:"diff"`
}

type agentJob struct {
	CLI             string `json:"cli"`
	Model           string `json:"model"`
	Effort          string `json:"effort"` // claude's --effort; "" = its own
	EscalatedFrom   string `json:"escalated_from,omitempty"`
	EscalatedReason string `json:"escalated_reason,omitempty"`
	Prompt          string `json:"prompt"`
	Repo            string `json:"repo"`
	Base            string `json:"base"`
	Branch          string `json:"branch"`
	Push            bool   `json:"push"`
	ReadOnly        bool   `json:"read_only"`
	NoTools         bool   `json:"no_tools,omitempty"` // 1-shot read-only job with no tools or prompt caching (WP-2488)
	Permission      string `json:"permission"`         // read, edit (the default), edit_run
	Unreported      bool   `json:"unreported"`         // its session isn't reported (runnerUnreportedEnv)
	JSONSchema      string `json:"json_schema"`
	CommitMessage   string `json:"commit_message"`
	// ProtectPaths are globs of files the commits may not touch.
	ProtectPaths []string `json:"protect_paths"`
	// Target is the branch the work is going into, when it isn't the
	// default one: a protected file the same as it there was merged in.
	Target string `json:"target"`
	// MergeTarget tells the runner to cleanly merge Target into the checkout
	// before starting the agent (or after applying a held patch) when Target
	// is ahead and merges without conflicts.
	MergeTarget bool `json:"merge_target,omitempty"`
	// Patch, for a job that runs no agent: changes to protected files held
	// back from a round, applied to Branch and pushed once checked.
	Patch string `json:"patch"`
	// KeepOnTimeout: when the agent runs out of time, the commits it had
	// made are still checked and pushed (salvage, WP-1597).
	KeepOnTimeout bool `json:"keep_on_timeout,omitempty"`
	// Confine: the prompt carries text others wrote (a pull request), so the
	// CLI must not be able to read beyond its checkout; a CLI that can't be
	// confined is refused (WP-6).
	Confine bool `json:"confine"`
	// ReviewDiff: per-file annotated PR diffs written into `.waypoint-review/`
	// inside a review checkout when the full PR diff exceeds the prompt cap (WP-2862).
	ReviewDiff []reviewDiffFile `json:"review_diff,omitempty"`
	// DiffFrom, for an audit: the commit the change starts from. The diff
	// from it to Base goes into the prompt (WP-348).
	DiffFrom string `json:"diff_from"`
	// DiffOver and OverPrompt, for an audit that follows an earlier one
	// (WP-1938): the head that was audited, and what to tell the model
	// about the change since it. Without a range made from DiffOver the
	// audit reads the whole change.
	DiffOver   string `json:"diff_over,omitempty"`
	OverPrompt string `json:"over_prompt,omitempty"`
	// DiffSince (unix seconds): the change starts at Base's last
	// first-parent commit before then; DiffPaths and DiffExclude limit it
	// (WP-548).
	DiffSince   int64    `json:"diff_since"`
	DiffPaths   []string `json:"diff_paths"`
	DiffExclude []string `json:"diff_exclude"`
	// GatewayArchiveMax and GatewayFileMax, for an audit the gateway runs:
	// what it takes of the packed checkout and of one file, in bytes; 0: the
	// server didn't say (gatewayArchiveFallback, gatewayFileFallback).
	GatewayArchiveMax int64 `json:"gateway_archive_max,omitempty"`
	GatewayFileMax    int64 `json:"gateway_file_max,omitempty"`
	// GatewayQueueMax (seconds), for such an audit: how long its task may
	// wait queued at the gateway before the runner stops it, so Waypoint
	// can go on to a local model (WP-2101); 0: runner default.
	GatewayQueueMax int64 `json:"gateway_queue_max,omitempty"`
	// GatewayRunMax (seconds), for such an audit: how long its task may stay
	// in the running state before the runner cancels it and reports
	// gateway_stalled so Waypoint can fail over to the next model (WP-2743);
	// 0: runner default (core.GatewayRunMax).
	GatewayRunMax int64 `json:"gateway_run_max,omitempty"`
	// GatewayPurpose, GatewayPriorFamilies, GatewayWarmKey, and
	// GatewayWarmSession carry optional OpenLLMs routing hints (WP-2573, WP-ADR178).
	GatewayPurpose       string   `json:"gateway_purpose,omitempty"`
	GatewayPriorFamilies []string `json:"gateway_prior_families,omitempty"`
	GatewayWarmKey       string   `json:"gateway_warm_key,omitempty"`
	GatewayWarmSession   string   `json:"gateway_warm_session,omitempty"`
	// GatewayExclude, GatewayWeakest, GatewayPriority, GatewayPaid carry
	// OpenLLMs capability-bar routing for opencode-backed openllms/* jobs
	// (WP-2538).
	GatewayExclude         []string `json:"gateway_exclude,omitempty"`
	GatewayFamilies        []string `json:"gateway_families,omitempty"`
	GatewayExcludeFamilies []string `json:"gateway_exclude_families,omitempty"`
	GatewayWeakest         string   `json:"gateway_weakest,omitempty"`
	GatewayPriority        string   `json:"gateway_priority,omitempty"`
	GatewayPaid            string   `json:"gateway_paid,omitempty"`
	// Helpers, for an audit: the Haiku checks run around its model in the
	// same checkout (runner_helpers.go, WP-1320).
	Helpers *auditHelpers `json:"helpers,omitempty"`
	// WarmKey, ResumeSession, and WarmTTLSecs, for a read-only audit (WP-2571,
	// WP-ADR178): reuse a warm worktree and CLI session while the provider's
	// prompt cache is still warm, and reap it once cold. Only the session
	// ResumeSession names is resumed; WarmKey alone is a cold run whose
	// session is then kept under the key.
	WarmKey       string `json:"warm_key,omitempty"`
	ResumeSession string `json:"resume_session,omitempty"`
	WarmTTLSecs   int    `json:"warm_ttl_secs,omitempty"`
	// WorkTimeout (seconds) is how long the agent may work, not counting
	// the time its commands wait for a machine-wide slot; the claim's
	// timeout limits the whole run. 0: no separate limit (WP-1618).
	WorkTimeout int `json:"work_timeout"`
	// MaxBudgetUSD bounds a single Claude CLI invocation's spend when > 0.
	// Local-only (never deserialized from server job JSON).
	MaxBudgetUSD float64 `json:"-"`
	// SchemaFile overrides where codex/antigravity write JSONSchema instead of
	// a sibling of the checkout directory. Local-only (never deserialized from
	// server job JSON).
	SchemaFile string `json:"-"`
	// JobID is the active runner job's ID for proxying opencode/openllms/*
	// requests through Waypoint server when no local OpenLLMs config is set.
	// Local-only (never deserialized from server job JSON; WP-3057).
	JobID int64 `json:"-"`
}

// perm is the permission level the job runs at: read-only (files can be
// read, nothing changes), edit (the default) or edit_run (it may also run
// commands such as the tests).
func (j agentJob) perm() string {
	switch {
	case j.ReadOnly || j.NoTools || j.Permission == "read":
		return "read"
	case j.Permission == "edit_run":
		return "edit_run"
	}
	return "edit"
}

// outcome is how a job ended, as reported to the server.
type outcome struct {
	State    string // done, failed, cancelled
	ExitCode *int
	Result   any
	Error    string
	// handoff means the job suspended cleanly for an in-place runner upgrade
	// restart and must not be reported finished to the server (WP-2154).
	handoff bool
}

func failed(format string, a ...any) outcome {
	return outcome{State: "failed", Error: fmt.Sprintf(format, a...)}
}

// runnerSelfEnv tells a command job where this runner's wp is and which
// directories it allows, so `wp kit sync --all` (the Kit page's Roll out)
// runs the same wp over the same folders.
func runnerSelfEnv(allowed []string) []string {
	var out []string
	if exe, err := os.Executable(); err == nil {
		out = append(out, "WAYPOINT_WP="+exe)
	}
	if len(allowed) > 0 {
		out = append(out, "WAYPOINT_RUNNER_ALLOW="+strings.Join(allowed, string(os.PathListSeparator)))
	}
	return out
}

// execCommand runs a shell command in an allowed directory, streaming its
// combined output, and kills its process group on timeout or cancel.
func (p *runnerProc) execCommand(ctx context.Context, run *jobRun, in commandJob) outcome {
	dir, err := resolveDir(in.Dir, p.allowed)
	if err != nil {
		return failed("%v", err)
	}
	if strings.TrimSpace(in.Command) == "" {
		return failed("no command")
	}
	ctx, cancel := context.WithTimeout(ctx, run.timeout)
	defer cancel()
	cmd := shellCommand(ctx, in.Command)
	cmd.Dir = dir
	extra := make(map[string]string, len(in.Env)+1)
	for k, v := range in.Env {
		if !strings.EqualFold(k, headlessJobEnv) {
			extra[k] = v
		}
	}
	extra[headlessJobEnv] = "1"
	cmd.Env = append(jobEnv(os.Environ(), extra, in.KeepKeys), runnerSelfEnv(p.allowed)...)
	cmd.Stdout, cmd.Stderr = run.out, run.out
	cmd.Stdin = nil
	setProcGroup(cmd)
	killOnCancel(cmd)
	return finishProcess(ctx, run, cmd, "command")
}

// finishProcess starts cmd in an isolated job scope when available, reaps its
// process group, scope, and tagged descendants on exit (normal or cancelled),
// and turns how it ended into an outcome, with the exit code and the end of
// the output (WP-2245).
func finishProcess(ctx context.Context, run *jobRun, cmd *exec.Cmd, what string) outcome {
	started, err := startAndWaitIsolated(ctx, cmd)
	if !started {
		return failed("can't start the %s: %v", what, err)
	}
	return processOutcome(ctx, run, cmd, err, what)
}

// finishDetachedProcess is finishProcess for a launcher that intentionally
// leaves a background process running after normal exit (such as claude --bg):
// cancellation still kills its process group via killOnCancel/procExited, while
// normal exit leaves the launched session alive.
func finishDetachedProcess(ctx context.Context, run *jobRun, cmd *exec.Cmd, what string) outcome {
	if err := cmd.Start(); err != nil {
		return failed("can't start the %s: %v", what, err)
	}
	err := cmd.Wait()
	procExited(cmd)
	return processOutcome(ctx, run, cmd, err, what)
}

// runIsolatedProc starts and waits for cmd with transient scope isolation (on
// Linux when systemd-run is available) and reaps its process group, scope, and
// tagged descendants on exit (WP-2245).
func runIsolatedProc(ctx context.Context, cmd *exec.Cmd) error {
	_, err := startAndWaitIsolated(ctx, cmd)
	return err
}

// runProc is cmd.Run for a procCommand: when it ends (normally or cancelled),
// any delayed cancel kill is settled and stragglers in its process group are
// reaped (WP-2245).
func runProc(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	err := cmd.Wait()
	procExited(cmd)
	killGroup(cmd)
	return err
}

// procCommand is a command that stops with ctx, in its own process group.
func procCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 G702 -- the CLIs and programs this runner drives; arguments are validated or follow --
	setProcGroup(cmd)
	killOnCancel(cmd)
	return cmd
}

func processOutcome(ctx context.Context, run *jobRun, cmd *exec.Cmd, err error, what string) outcome {
	code := -1
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	result := map[string]any{"exit_code": code}
	if run.out.Truncated() {
		result["truncated"] = true
		result["tail"] = run.out.Tail()
	}
	o := outcome{ExitCode: &code, Result: result}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		o.State, o.Error = "failed", fmt.Sprintf("The %s timed out after %s and was stopped.", what, run.timeout.Round(time.Second))
		result["timed_out"] = true
	case ctx.Err() != nil:
		o.State, o.Error = "cancelled", "Stopped."
	case err == nil:
		o.State = "done"
	default:
		var ee *exec.ExitError
		o.State = "failed"
		if errors.As(err, &ee) {
			o.Error = fmt.Sprintf("The %s exited with code %d.", what, code)
		} else {
			o.Error = fmt.Sprintf("The %s failed: %v", what, err)
		}
	}
	return o
}

var _ io.Writer = (*logSink)(nil)
