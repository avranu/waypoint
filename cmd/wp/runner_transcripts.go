package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// jobSidecarFile is the sidecar's name in the job's project directory. It is
// not a .jsonl file, so no transcript reader mistakes it for a session.
const jobSidecarFile = "wp-job.json"

// transcriptUploadLimit bounds the upload at the end of a job. A job that
// ends on its timeout or a cancel has no context left, so the upload has its
// own; the runner's timer sends what a slow or failed one leaves. Chosen, not
// measured: this assumes a job's sessions are a few MB (not checked), and the
// job's result and the runner's slot wait on the upload.
var transcriptUploadLimit = 2 * time.Minute

// transcriptBusyWait and transcriptBusyTries: another sync holds the lock
// (the timer's, a hook's), so look again a few times before leaving it to the
// timer. Chosen, not measured: it assumes a hook's sync pass normally ends
// within seconds (not checked), and the timer's is covered by the next timer
// pass. Tests shorten the wait.
var (
	transcriptBusyWait  = 5 * time.Second
	transcriptBusyTries = 6
)

// jobMeta is what the sidecar says about the job a transcript belongs to,
// since the transcript itself holds neither the job's id nor how it ended.
type jobMeta struct {
	Job       int64    `json:"job"`
	Kind      string   `json:"kind"`
	Title     string   `json:"title,omitempty"`
	CLI       string   `json:"cli"`
	Model     string   `json:"model,omitempty"`
	Effort    string   `json:"effort,omitempty"`
	Repo      string   `json:"repo,omitempty"`
	Base      string   `json:"base,omitempty"`
	Branch    string   `json:"branch,omitempty"`
	Started   string   `json:"started"`
	Ended     string   `json:"ended"`
	State     string   `json:"state"`
	Error     string   `json:"error,omitempty"`
	SessionID string   `json:"session_id,omitempty"`
	Sessions  []string `json:"sessions"`
	Work      string   `json:"work"`
	WPVersion string   `json:"wp_version"`
}

// mergeSessionIDs returns the sorted, deduplicated non-empty session ids across lists.
func mergeSessionIDs(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, list := range lists {
		for _, id := range list {
			id = strings.TrimSpace(id)
			if id != "" && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	slices.Sort(out)
	return out
}

func anyStringSlice(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// mergeResultSessionIDs merges ids into m["session_ids"] (sorted, deduplicated).
func mergeResultSessionIDs(m map[string]any, ids []string) {
	if merged := mergeSessionIDs(anyStringSlice(m["session_ids"]), ids); len(merged) > 0 {
		m["session_ids"] = merged
	}
}

// withLink puts link (session_id, session_ids, transcript_dir) in the job's
// result. Unlike other keys, session_ids is merged (sorted and deduplicated)
// with any existing session_ids on the result rather than overwritten.
func withLink(o outcome, link map[string]any) outcome {
	if len(link) == 0 {
		return o
	}
	switch m := o.Result.(type) {
	case nil:
		o.Result = link
	case map[string]any:
		for k, v := range link {
			if k == "session_ids" {
				mergeResultSessionIDs(m, anyStringSlice(v))
				continue
			}
			m[k] = v
		}
	}
	return o
}

// jobProjectDir is the directory Claude Code filed the job's sessions under:
// <config>/projects/<the checkout's path with every character but letters and
// digits turned into "-">. The checkout's name (job<id>-<number>) is the same
// either way, and no other job's ends with it.
func jobProjectDir(configDir, work string) string {
	projects := filepath.Join(configDir, "projects")
	entries, err := os.ReadDir(projects)
	if err != nil {
		return ""
	}
	suffix := "-" + filepath.Base(work)
	for _, e := range entries {
		if e.IsDir() && strings.HasSuffix(e.Name(), suffix) {
			return filepath.Join(projects, e.Name())
		}
	}
	return ""
}

// jobTranscripts lists the .jsonl files in a job's project directory.
func jobTranscripts(proj string) []string {
	entries, _ := os.ReadDir(proj)
	var out []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".jsonl") {
			out = append(out, filepath.Join(proj, e.Name()))
		}
	}
	return out
}

// keepTranscripts is what a job that ran Claude (main driver or Claude helpers)
// does as it ends, before its checkout is removed. It returns o with the
// session id(s) and directory in the result. It never fails the job: a
// transcript it can't keep is logged and the job's outcome stands.
func (p *runnerProc) keepTranscripts(ctx context.Context, run *jobRun, in agentJob, work string, started time.Time, drv *cliDriver, o outcome, extraSessions ...string) outcome {
	usesClaudeHelpers := in.Helpers != nil && in.Helpers.CLI == "claude"
	extra := mergeSessionIDs(extraSessions)
	if in.CLI != "claude" && !usesClaudeHelpers && len(extra) == 0 {
		return o
	}
	dir := claudeDir(p.opts.UsageDir)
	if dir == "" {
		link := map[string]any{}
		if drv != nil && drv.sessionID != "" {
			link["session_id"] = drv.sessionID
		}
		var mainSession []string
		if in.CLI == "claude" && drv != nil && drv.sessionID != "" {
			mainSession = []string{drv.sessionID}
		}
		if all := mergeSessionIDs(mainSession, extra); len(all) > 0 {
			link["session_ids"] = all
		}
		if len(link) > 0 {
			o = withLink(o, link)
		}
		return o
	}
	proj := jobProjectDir(dir, work)
	if proj == "" {
		link := map[string]any{}
		if drv != nil {
			fmt.Fprintf(run.out, "No transcript found for this job (session id %q) under %s\n", drv.sessionID, filepath.Join(dir, "projects"))
			if drv.sessionID != "" {
				link["session_id"] = drv.sessionID
			}
		}
		if len(extra) > 0 {
			all := extra
			if in.CLI == "claude" && drv != nil && drv.sessionID != "" {
				all = mergeSessionIDs([]string{drv.sessionID}, extra)
			}
			link["session_ids"] = all
		}
		return withLink(o, link)
	}
	mains := jobTranscripts(proj)
	o = settleOutcome(ctx, run.cancelled, o)
	meta := jobMeta{
		Job: run.id, Kind: run.kind, Title: run.title, CLI: in.CLI, Model: in.Model, Effort: in.Effort,
		Repo: in.Repo, Base: in.Base, Branch: in.Branch,
		Started: started.UTC().Format(time.RFC3339), Ended: time.Now().UTC().Format(time.RFC3339),
		State: o.State, Error: o.Error, Sessions: []string{}, Work: work, WPVersion: version,
	}
	if drv != nil {
		meta.SessionID = drv.sessionID
	}
	var diskSessions []string
	for _, m := range mains {
		diskSessions = append(diskSessions, strings.TrimSuffix(filepath.Base(m), ".jsonl"))
	}
	if merged := mergeSessionIDs(diskSessions, extra); len(merged) > 0 {
		meta.Sessions = merged
	}
	writeSidecar := func() {
		if b, err := json.MarshalIndent(meta, "", "  "); err == nil {
			if err := writeFileAtomic(filepath.Join(proj, jobSidecarFile), append(b, '\n'), 0o600); err != nil {
				fmt.Fprintf(run.out, "Couldn't write %s beside the transcripts: %v\n", jobSidecarFile, err)
			}
		}
	}
	writeSidecar()
	resettle := func() {
		if n := settleOutcome(ctx, run.cancelled, o); n.State != o.State || n.Error != o.Error {
			o = n
			meta.State, meta.Error = o.State, o.Error
			writeSidecar()
			fmt.Fprintf(run.out, "The job was cancelled during the upload; %s on this machine now says %s.\n", jobSidecarFile, o.State)
		}
	}
	link := map[string]any{}
	if meta.SessionID != "" {
		link["session_id"] = meta.SessionID
	}
	var mainSession []string
	if in.CLI == "claude" && meta.SessionID != "" {
		mainSession = []string{meta.SessionID}
	}
	if all := mergeSessionIDs(mainSession, meta.Sessions); len(all) > 0 {
		link["session_ids"] = all
	}
	if len(mains) > 0 {
		link["transcript_dir"] = proj
	}
	o = withLink(o, link)
	if len(mains) > 0 {
		fmt.Fprintf(run.out, "Transcripts kept in %s (%d session%s)\n", proj, len(mains), plural(len(mains)))
	}
	if drv != nil && (meta.SessionID == "" || len(mains) == 0) {
		fmt.Fprintf(run.out, "claude ran but filed no session id or no transcript for this job (session id %q, %d transcript%s in %s)\n", meta.SessionID, len(mains), plural(len(mains)), proj)
	}
	if len(mains) == 0 {
		return o
	}
	if p.opts.NoUsageSync {
		fmt.Fprintf(run.out, "Usage sync is off here: the transcripts are kept on this machine only and not uploaded.\n")
		return o
	}
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), transcriptUploadLimit)
	defer cancel()
	if p.stopCtx != nil {
		defer context.AfterFunc(p.stopCtx, cancel)()
	}
	res, err := p.uploadTranscripts(uctx, dir, mains)
	resettle()
	const rest = "the next usage sync sends the rest."
	unfinished := err != nil || res.ArchiveError != "" || (res.Archive != nil && res.Archive.Stopped != "")
	switch {
	case p.stopCtx != nil && p.stopCtx.Err() != nil && unfinished:
		fmt.Fprintf(run.out, "The runner is stopping, so the transcript upload was cut short; a later usage sync sends the rest.\n")
	case err != nil:
		fmt.Fprintf(run.out, "The transcript upload did not finish (%v); %s\n", err, rest)
	case res.ArchiveError != "":
		fmt.Fprintf(run.out, "The usage counts were uploaded; the transcript archive upload did not finish cleanly (%s); %s\n", res.ArchiveError, rest)
	case res.Archive != nil && res.Archive.Stopped == archiveBusy:
		fmt.Fprintf(run.out, "The usage counts were uploaded; another transcript archive pass is running, and a later usage sync sends these transcripts.\n")
	case res.Archive != nil && res.Archive.Stopped == archiveNoneStop:
		fmt.Fprintf(run.out, "The usage counts were uploaded; %s, so the transcripts stay on this machine.\n", archiveNoneStop)
	case res.Archive != nil && res.Archive.Stopped != "":
		fmt.Fprintf(run.out, "The usage counts were uploaded; not all transcripts were sent (%s); %s\n", res.Archive.Stopped, rest)
	}
	return o
}

// uploadTranscripts sends the job's sessions and their sub-agents (usageSync
// with those files only, outdated transcripts and the archive pass's backlog
// left out), within ctx. It looks again while another sync holds the lock.
func (p *runnerProc) uploadTranscripts(ctx context.Context, dir string, mains []string) (*usageSyncResult, error) {
	var err error
	for try := 0; try < transcriptBusyTries; try++ {
		var res *usageSyncResult
		res, err = usageSync(p.c, usageSyncOptions{Dir: dir, Files: mains, Ctx: ctx, OnlyFiles: true})
		if !errors.Is(err, errUsageBusy) {
			return res, err
		}
		if try == transcriptBusyTries-1 {
			break
		}
		if !sleepCtx(ctx, transcriptBusyWait) {
			return nil, ctx.Err()
		}
	}
	return nil, err
}
