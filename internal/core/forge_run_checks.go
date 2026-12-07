package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// runGroup: runs of one workflow file and event replace each other; a push
// run and a pull_request run post different check names.
func runGroup(r ActionRun) string { return r.WorkflowID + "\x00" + r.Event }

// countingRuns is the run that counts of each group of a head's runs, by
// runGroup: the newest by run number whose status isn't "skipped", which
// Forgejo gives a run whose every job skipped (an event the workflow
// ignores, such as another label or an edit of a draft). When every run of
// a group skipped, the newest counts. A run in progress counts.
func countingRuns(runs []ActionRun) map[string]ActionRun {
	out := map[string]ActionRun{}
	for _, r := range runs {
		k := runGroup(r)
		if o, ok := out[k]; !ok || runOutranks(r, o) {
			out[k] = r
		}
	}
	return out
}

// runOutranks: r counts rather than o, of one group.
func runOutranks(r, o ActionRun) bool {
	if rs, os := r.Status == "skipped", o.Status == "skipped"; rs != os {
		return os
	}
	if r.Index != o.Index {
		return r.Index > o.Index
	}
	return r.ID > o.ID
}

// fgStatusJob is where an Actions status points: run number and job index
// (-1 when the URL names no job).
type fgStatusJob struct {
	run int64
	job int
}

// fgStatusRun reads an Actions status's target URL, if it is a run of repo.
func fgStatusRun(target, repo string) (fgStatusJob, bool) {
	m := fgActionsURL.FindStringSubmatch(target)
	if m == nil || !strings.EqualFold(m[1], repo) {
		return fgStatusJob{}, false
	}
	n, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil {
		return fgStatusJob{}, false
	}
	j := -1
	if m[3] != "" {
		if j, err = strconv.Atoi(m[3]); err != nil {
			j = -1
		}
	}
	return fgStatusJob{run: n, job: j}, true
}

// fgRunChecks takes each Actions job's check on a Forgejo or Gitea head from
// the run that counts. combined is the head's combined status: it names the
// checks (a job that never posted a status isn't added), and the statuses no
// Actions job of this repo posted stay as they are.
//
// A check's job is the one its newest status in that run points at or, when
// it posted none there (Forgejo posts none for some skips), the job in that
// run whose name it carries: "ci / release (pull_request)" is job "release".
// Its state is that job's: a job the run skipped is skipped, whatever an
// older run said. A check whose name has no job in that run is left out.
func (c *httpForgeClient) fgRunChecks(ctx context.Context, f *Forge, repo, sha string, combined []CommitCheck) ([]CommitCheck, error) {
	if !slices.ContainsFunc(combined, func(ch CommitCheck) bool { _, ok := fgStatusRun(ch.URL, repo); return ok }) {
		return combined, nil
	}
	runs, err := c.ActionRunsAt(ctx, f, repo, sha)
	switch {
	case errors.Is(err, ErrNotFound) || isStatus(err, http.StatusNotFound):
		return combined, nil
	case err != nil:
		return nil, err
	}
	byNumber := map[int64]ActionRun{}
	for _, r := range runs {
		byNumber[r.Index] = r
	}
	counting := countingRuns(runs)
	jobs := map[int64][]ActionJob{}
	var history []CommitCheck
	historyRead := false
	type orphanedEntry struct {
		idx   int
		runID int64
	}
	var orphaned []orphanedEntry
	runFailedCheck := map[int64]bool{}
	out := make([]CommitCheck, 0, len(combined))
	for _, ch := range combined {
		at, ok := fgStatusRun(ch.URL, repo)
		run, listed := byNumber[at.run]
		if !ok || !listed {
			out = append(out, ch)
			continue
		}
		cr := counting[runGroup(run)]
		st, posted := ch, run.ID == cr.ID
		if !posted {
			if !historyRead {
				if history, err = c.statusHistory(ctx, f, repo, sha); err != nil {
					return nil, err
				}
				historyRead = true
			}
			st, posted = newestStatusIn(history, ch.Name, cr.Index, repo)
		}
		js, read := jobs[cr.ID]
		if !read {
			if js, err = c.ActionJobs(ctx, f, repo, cr.ID); err != nil {
				return nil, err
			}
			slices.SortFunc(js, func(a, b ActionJob) int { return cmpInt64(a.ID, b.ID) })
			jobs[cr.ID] = js
		}
		j := -1
		if posted {
			if p, _ := fgStatusRun(st.URL, repo); p.job >= 0 && p.job < len(js) {
				j = p.job
			}
		}
		if j < 0 {
			j = slices.IndexFunc(js, func(x ActionJob) bool { return strings.HasSuffix(ch.Name, " / "+x.Name+" ("+cr.Event+")") })
		}
		if j < 0 {
			continue
		}
		jobStatus := js[j].Status
		// WP-2218: when an upstream job failed/cancelled and nothing in the run
		// is actively queued or running, Forgejo can leave downstream needs:
		// jobs stuck in "blocked". Treat them as skipped (not pending) so the
		// head settles as failed rather than stalling forever.
		orphanedBlocked := strings.EqualFold(jobStatus, "blocked") && runTerminalFailed(js)
		if orphanedBlocked {
			jobStatus = "skipped"
		}
		state := checkState(jobStatus)
		if !posted {
			st = CommitCheck{ID: ch.ID, Created: ch.Created, Name: ch.Name, Source: ch.Source, URL: fmt.Sprintf("%s/jobs/%d", strings.TrimRight(cr.HTMLURL, "/"), j)}
		}
		if !posted || st.State != state || orphanedBlocked {
			st.Description = jobDescription(jobStatus)
		}
		st.State = state
		if state == CheckFailed {
			runFailedCheck[cr.ID] = true
		}
		if orphanedBlocked {
			orphaned = append(orphaned, orphanedEntry{idx: len(out), runID: cr.ID})
		}
		out = append(out, st)
	}
	// If a terminally failed run had no failed job represented in combined,
	// keep its orphaned blocked check(s) failed so the head can never pass.
	for _, o := range orphaned {
		if !runFailedCheck[o.runID] {
			out[o.idx].State = CheckFailed
			out[o.idx].Description = "Blocked by failed upstream job"
		}
	}
	return out, nil
}

// runTerminalFailed reports whether a Forgejo Actions run's jobs show the run
// has failed and can make no further progress: at least one job failed or was
// cancelled, and every remaining job is terminal or stuck in "blocked" with no
// job actively queued or running to unblock it (WP-2218).
func runTerminalFailed(jobs []ActionJob) bool {
	failed := false
	for _, j := range jobs {
		switch strings.ToLower(j.Status) {
		case "failure", "cancelled", "canceled":
			failed = true
		case "success", "skipped", "blocked":
		default:
			return false
		}
	}
	return failed
}

// newestStatusIn is the newest status of context name that run number run
// of repo posted.
func newestStatusIn(history []CommitCheck, name string, run int64, repo string) (CommitCheck, bool) {
	var best CommitCheck
	found := false
	for _, h := range history {
		if at, ok := fgStatusRun(h.URL, repo); h.Name != name || !ok || at.run != run {
			continue
		}
		if !found || h.ID > best.ID {
			best, found = h, true
		}
	}
	return best, found
}

// jobDescription says what an Actions job's status means, as Forgejo's
// statuses word it (skippedCheck and cancelledCheck read these).
func jobDescription(status string) string {
	switch status {
	case "success":
		return "Successful"
	case "failure":
		return "Failing"
	case "cancelled":
		return "Has been cancelled"
	case "skipped":
		return "Has been skipped"
	case "blocked":
		return "Blocked by required conditions"
	case "waiting":
		return "Waiting to run"
	case "running":
		return "Has started running"
	}
	return status
}
