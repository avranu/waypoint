package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// wp pr wait's exit codes (WP-ADR2 §1).
const (
	waitExitFailed   = 1
	waitExitConflict = 2
	waitExitBlocked  = 3
	waitExitTimeout  = 4
	waitExitClosed   = 5
)

const (
	waitChunk      = 290 * time.Second
	waitShortChunk = 55 * time.Second
	// waitHeadFor is how long the wait insists on the commit pushed from
	// here: long enough for the forge's webhook to reach Waypoint.
	waitHeadFor = 3 * time.Minute
)

// waitRetry: how long to wait before asking again after the server couldn't
// be reached (a deploy restarts it), as ci_wait.py backed off.
var waitRetry = []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second}

var prWaitCmd = &command{
	name: "wait", args: "[N...] [--merge] [--notify [--cancel] [-m NOTE]] [--timeout 90m] [--quiet]",
	summary: "block until checks settle, or subscribe to wake when PR merges",
	about: `Blocks (the server holds it, nothing is polled) until the head's checks
finish, it conflicts, merges, closes or becomes ready, then prints a verdict
and the failing logs. Without N, the branch checked out here, counting only
checks on the commit you pushed.

With --notify, registers a server-persisted merge subscription for the current
session/T3 thread and returns immediately; Waypoint wakes the session when N
merges (or closes unmerged), without holding a command open or polling.
Use --notify --cancel to unsubscribe, and -m NOTE to attach a reminder.

Exit codes: 0 ready, merged, or subscribed, 1 check failed, 2 conflicts,
3 blocked by review (findings, changes requested, gate, draft) or --merge
refused, 4 timed out, 5 closed unmerged.

--merge merges exactly the head it waited on.`,
	examples: []string{
		"wp pr wait 12 --merge",
		"wp pr wait 12 --timeout 30m --quiet",
		"wp pr wait 499 500 --notify -m \"Rebase and start Slice 2\"",
		"wp pr wait 499 --notify --cancel",
	},
	run: cmdPRWait,
}

var prLogCmd = &command{
	name: "log", aliases: []string{"logs"}, args: "[N...] [--check NAME] [--full]",
	summary: "the failing part of each failed check's log",
	about: `The failing part of each failed check's job log (at most 200 lines a
check), read through Waypoint with no browser login. Without N, the branch
checked out here.`,
	examples: []string{"wp pr log 12", "wp pr log 12 --check e2e --full"},
	run:      cmdPRLog,
}

// prWaitResult is the server's answer to a wait.
type prWaitResult struct {
	Verdict   string `json:"verdict"`
	Why       string `json:"why"`
	ID        int64  `json:"id"`
	Repo      string `json:"repo"`
	Number    int    `json:"number"`
	BaseRef   string `json:"base_ref"`
	HeadSHA   string `json:"head_sha"`
	MergedSHA string `json:"merged_sha"`
	Armed     bool   `json:"armed"`
	ArmedNote string `json:"armed_note"`
}

func (w *prWaitResult) at() string {
	return fmt.Sprintf("%s#%d at %s", w.Repo, w.Number, shortSHA(w.HeadSHA))
}

// prLogs is the server's answer to wp pr log.
type prLogs struct {
	Number  int    `json:"number"`
	HeadSHA string `json:"head_sha"`
	Checks  []struct {
		Name    string `json:"name"`
		State   string `json:"state"`
		Excerpt string `json:"excerpt"`
		Log     string `json:"log"`
		Lines   int    `json:"lines"`
		Shown   int    `json:"shown"`
		Cut     bool   `json:"cut"`
		Found   bool   `json:"found"`
		From    string `json:"from"`
		Error   string `json:"error"`
		Fault   *struct {
			What   string `json:"what"`
			Kind   string `json:"kind"`
			Runner string `json:"runner"`
		} `json:"runner_fault"`
	} `json:"checks"`
}

func (l *prLogs) text(full bool) string {
	if len(l.Checks) == 0 {
		return fmt.Sprintf("No failed checks on %s.", shortSHA(l.HeadSHA))
	}
	var b strings.Builder
	for i, c := range l.Checks {
		if i > 0 {
			b.WriteByte('\n')
		}
		head := "== " + kernel.UntrustedInline(c.Name)
		if c.State != "failed" {
			head += " (" + c.State + ")"
		}
		switch {
		case c.Excerpt == "" && c.Log == "":
		case full:
			head += fmt.Sprintf("  [%d lines]", c.Lines)
		case !c.Found:
			head += fmt.Sprintf("  [no failure recognised: its last %d of %d lines; --full for all]", c.Shown, c.Lines)
		case c.Shown < c.Lines:
			more := ""
			if c.Cut {
				more = ", more failures cut"
			}
			safeName := kernel.UntrustedInline(c.Name)
			if safeName == c.Name {
				head += fmt.Sprintf("  [%d of %d lines%s; wp pr log %d --check %q --full for all]", c.Shown, c.Lines, more, l.Number, safeName)
			} else {
				head += fmt.Sprintf("  [%d of %d lines%s; wp pr log %d --full for all]", c.Shown, c.Lines, more, l.Number)
			}
		}
		b.WriteString(head + "\n")
		if c.Error != "" {
			b.WriteString("(<untrusted>" + kernel.UntrustedInline(c.Error) + "</untrusted>)\n")
		}
		if f := c.Fault; f != nil {
			on := ""
			if f.Runner != "" {
				on = " (<untrusted>" + kernel.UntrustedInline(f.Runner) + "</untrusted>)"
			}
			if f.Kind == "time_limit" {
				fmt.Fprintf(&b, "(<untrusted>%s</untrusted>%s. Waypoint re-runs it automatically before escalating; if it keeps happening, raise the workflow's timeout-minutes or make the job faster.)\n", kernel.UntrustedInline(f.What), on)
			} else {
				fmt.Fprintf(&b, "(failed on its runner: <untrusted>%s</untrusted>%s. A CI runner problem, not the code; Waypoint re-runs the job itself, don't push to re-run it.)\n", kernel.UntrustedInline(f.What), on)
			}
		}
		if fenced := kernel.UntrustedBlock(c.Excerpt + c.Log); fenced != "" {
			b.WriteString(fenced + "\n")
		}
	}
	return b.String()
}

func cmdPRLog(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	repo := fs.String("repo", "", "the `REPO` (owner/name), if the number is ambiguous")
	check := fs.String("check", "", "only checks with `NAME` in their name (passed ones too)")
	full := fs.Bool("full", false, "the whole log, not only the failing part")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	several := len(listArgs(pos)) > 1
	return c.eachPR(sf, pos, *repo, true, func(d *prDetail, _ []byte) error {
		raw, logs, err := c.prLogs(d.ID, *check, *full)
		if err != nil {
			return err
		}
		return c.emit(raw, func() string {
			t := logs.text(*full)
			if several {
				t = fmt.Sprintf("# %s#%d\n%s", d.Repo, d.Number, t)
			}
			return t
		})
	})
}

func (c *cli) prLogs(id int64, check string, full bool) ([]byte, *prLogs, error) {
	q := url.Values{}
	if check != "" {
		q.Set("check", check)
	}
	if full {
		q.Set("full", "1")
	}
	raw, err := c.call("GET", fmt.Sprintf("/api/v1/pulls/%d/logs?%s", id, q.Encode()), nil)
	if err != nil {
		return nil, nil, err
	}
	var l prLogs
	if err := jsonInto(raw, &l); err != nil {
		return nil, nil, err
	}
	return raw, &l, nil
}

func cmdPRWait(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	repo := fs.String("repo", "", "the `REPO` (owner/name), if the number is ambiguous")
	merge := fs.Bool("merge", false, "merge it once ready")
	notify := fs.Bool("notify", false, "register an async PR-merge wakeup for this session/T3 thread and return immediately")
	cancel := fs.Bool("cancel", false, "cancel an existing --notify subscription on this PR")
	note := fs.String("m", "", "short `NOTE` to include when --notify wakes this session")
	timeout := fs.Duration("timeout", 90*time.Minute, "give up after this `DURATION` (exit 4)")
	quiet := fs.Bool("quiet", false, "print nothing when the wait starts")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if *timeout < 0 {
		return c.usage("--timeout can't be negative")
	}
	if *notify && *merge {
		return c.usage("--notify and --merge can't be combined")
	}
	if *cancel && !*notify {
		return c.usage("--cancel requires --notify")
	}
	if strings.TrimSpace(*note) != "" && !*notify {
		return c.usage("-m requires --notify")
	}
	if *notify {
		return c.cmdPRWaitNotify(sf, pos, *repo, *cancel, strings.TrimSpace(*note))
	}
	d, _, err := c.loadPR(sf, pos, *repo)
	if err != nil {
		return err
	}
	head := pushedHead(d.HeadRef)
	start := time.Now()
	var w *prWaitResult
	var raw []byte
	err = longPoll(waitChunk, time.Nanosecond, start.Add(*timeout), func(hold time.Duration, _ bool, limit time.Duration) (bool, error) {
		if time.Since(start) > waitHeadFor {
			head = ""
		}
		next, nraw, err := c.waitOnce(d.ID, head, hold, limit)
		if err != nil {
			return false, err
		}
		if w == nil && next.Verdict == "waiting" && *timeout > 0 && !*quiet {
			_, _ = fmt.Fprintf(c.err, "Waiting for %s (<untrusted>%s</untrusted>)…\n", next.at(), kernel.UntrustedInline(next.Why))
		}
		w, raw = next, nraw
		return w.Verdict != "waiting", nil
	})
	var bound *pollBoundError
	switch {
	case err != nil && !errors.Is(err, errPollBound):
		return err
	case w == nil && errors.As(err, &bound):
		// Out of time with no answer: a timeout like any other, with no
		// verdict to print. With --json it is still JSON, the wait null.
		if c.asJSON {
			all, _ := json.Marshal(map[string]any{"wait": nil, "error": "no answer from Waypoint: " + bound.cause.Error()})
			if err := c.emit(all, nil); err != nil {
				return err
			}
		} else {
			_, _ = fmt.Fprintf(c.err, "timed out after %s: no answer from Waypoint: %v\n", *timeout, bound.cause)
		}
		return exitCode(waitExitTimeout)
	}
	return c.waitVerdict(w, raw, *merge, *timeout)
}

type prMergeSubResult struct {
	ID         int64     `json:"id"`
	PRID       int64     `json:"pr_id"`
	Repo       string    `json:"repo"`
	Number     int       `json:"number"`
	URL        string    `json:"url"`
	PRState    string    `json:"pr_state"`
	MergedSHA  string    `json:"merged_sha"`
	SessionID  int64     `json:"session_id"`
	T3ThreadID string    `json:"t3_thread_id"`
	Note       string    `json:"note"`
	State      string    `json:"state"`
	ExpiresAt  time.Time `json:"expires_at"`
}

func (c *cli) cmdPRWaitNotify(sf scopeFlags, pos []string, repo string, cancel bool, note string) error {
	closed, subscribed, merged := 0, 0, 0
	err := c.eachPR(sf, pos, repo, true, func(d *prDetail, _ []byte) error {
		if cancel {
			raw, err := c.call("DELETE", fmt.Sprintf("/api/v1/pulls/%d/notify", d.ID), nil)
			if err != nil {
				return err
			}
			var res struct {
				Cancelled bool `json:"cancelled"`
			}
			if err := jsonInto(raw, &res); err != nil {
				return err
			}
			return c.emit(raw, func() string {
				if res.Cancelled {
					return fmt.Sprintf("Cancelled merge notification for %s#%d.", d.Repo, d.Number)
				}
				return fmt.Sprintf("No active merge notification for %s#%d.", d.Repo, d.Number)
			})
		}
		var body any
		if note != "" {
			body = map[string]any{"note": note}
		}
		raw, err := c.call("POST", fmt.Sprintf("/api/v1/pulls/%d/notify", d.ID), body)
		if err != nil {
			return err
		}
		var sub prMergeSubResult
		if err := jsonInto(raw, &sub); err != nil {
			return err
		}
		switch sub.State {
		case "already_closed":
			closed++
		case "already_merged":
			merged++
		default:
			subscribed++
		}
		return c.emit(raw, func() string {
			switch sub.State {
			case "already_merged":
				return fmt.Sprintf("already merged %s  %s#%d", shortSHA(sub.MergedSHA), sub.Repo, sub.Number)
			case "already_closed":
				return fmt.Sprintf("already closed %s#%d without merging", sub.Repo, sub.Number)
			default:
				target := "this session"
				if sub.T3ThreadID != "" {
					target = "T3 thread " + sub.T3ThreadID
				}
				exp := ""
				if !sub.ExpiresAt.IsZero() {
					exp = fmt.Sprintf(" (expires %s)", sub.ExpiresAt.UTC().Format("2006-01-02"))
				}
				return fmt.Sprintf("Subscribed: %s will be woken when %s#%d merges%s.", target, sub.Repo, sub.Number, exp)
			}
		})
	})
	if err != nil {
		return err
	}
	if closed > 0 && subscribed == 0 && merged == 0 {
		return exitCode(waitExitClosed)
	}
	return nil
}

// waitOnce asks the server to hold a wait up to hold, taking at most limit.
func (c *cli) waitOnce(id int64, head string, hold, limit time.Duration) (*prWaitResult, []byte, error) {
	q := url.Values{"timeout": {fmt.Sprint(int(hold.Seconds()))}}
	if head != "" {
		q.Set("head", head)
	}
	c.longPoll = limit
	defer func() { c.longPoll = 0 }()
	raw, err := c.call("GET", fmt.Sprintf("/api/v1/pulls/%d/wait?%s", id, q.Encode()), nil)
	if err != nil {
		return nil, nil, err
	}
	var w prWaitResult
	if err := jsonInto(raw, &w); err != nil {
		return nil, nil, err
	}
	return &w, raw, nil
}

// transientErr: asking again may work (the server restarting, a proxy that
// gave up on a held request, the network).
func transientErr(err error) bool {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.status == http.StatusBadGateway || ae.status == http.StatusServiceUnavailable || ae.status == http.StatusGatewayTimeout
	}
	return strings.HasPrefix(err.Error(), "can't reach ")
}

// pushedHead is the commit checked out here when it is the pull request's
// branch and pushed: the wait then counts only checks on it.
func pushedHead(branch string) string {
	if cur, err := localGit("rev-parse", "--abbrev-ref", "HEAD"); err != nil || cur != branch || branch == "" {
		return ""
	}
	head, err := localGit("rev-parse", "HEAD")
	if err != nil {
		return ""
	}
	if up, err := localGit("rev-parse", "@{upstream}"); err != nil || up != head {
		return ""
	}
	return head
}

// waitVerdict prints how the wait ended and returns its exit code.
func (c *cli) waitVerdict(w *prWaitResult, raw []byte, merge bool, timeout time.Duration) error {
	out := map[string]json.RawMessage{"wait": raw}
	var lines []string
	code := 0
	switch w.Verdict {
	case "merged":
		lines = append(lines, fmt.Sprintf("merged %s  %s#%d", shortSHA(cmpStr(w.MergedSHA, w.HeadSHA)), w.Repo, w.Number))
	case "ready":
		if !merge {
			line := "ready " + w.at()
			if w.ArmedNote != "" {
				line += " (merge when ready tried: <untrusted>" + kernel.UntrustedInline(w.ArmedNote) + "</untrusted>)"
			}
			lines = append(lines, line)
			break
		}
		mraw, err := c.call("POST", fmt.Sprintf("/api/v1/pulls/%d/merge", w.ID), map[string]any{"head": w.HeadSHA})
		var res struct {
			SHA     string `json:"sha"`
			Warning string `json:"warning"`
		}
		if err == nil {
			err = jsonInto(mraw, &res)
		}
		switch {
		case err == nil:
			out["merge"] = mraw
			lines = append(lines, fmt.Sprintf("merged %s  %s#%d", shortSHA(cmpStr(res.SHA, w.HeadSHA)), w.Repo, w.Number))
			if res.Warning != "" {
				lines = append(lines, "Warning: "+res.Warning)
			}
		case strings.Contains(err.Error(), "is merged"):
			if again, araw, aerr := c.waitOnce(w.ID, "", 0, pollSlack); aerr == nil && again.Verdict == "merged" {
				out["wait"] = araw
				lines = append(lines, fmt.Sprintf("merged %s  %s#%d", shortSHA(cmpStr(again.MergedSHA, again.HeadSHA)), w.Repo, w.Number))
				break
			}
			fallthrough
		default:
			lines = append(lines, fmt.Sprintf("ready %s, but not merged: %s", w.at(), err))
			code = waitExitBlocked
		}
	case "failed":
		lines = append(lines, fmt.Sprintf("failed %s: <untrusted>%s</untrusted>", w.at(), kernel.UntrustedInline(w.Why)))
		code = waitExitFailed
		if lraw, logs, err := c.prLogs(w.ID, "", false); err == nil {
			out["logs"] = lraw
			if len(logs.Checks) > 0 {
				lines = append(lines, "", strings.TrimRight(logs.text(false), "\n"))
			}
		} else {
			lines = append(lines, "(no logs: "+err.Error()+")")
		}
	case "conflict":
		lines = append(lines, fmt.Sprintf("conflict %s: <untrusted>%s</untrusted>", w.at(), kernel.UntrustedInline(w.Why)))
		code = waitExitConflict
	case "blocked":
		lines = append(lines, fmt.Sprintf("blocked %s: <untrusted>%s</untrusted>", w.at(), kernel.UntrustedInline(w.Why)))
		code = waitExitBlocked
	case "closed":
		lines = append(lines, fmt.Sprintf("closed %s#%d without merging", w.Repo, w.Number))
		code = waitExitClosed
	default:
		lines = append(lines, fmt.Sprintf("timed out after %s: %s: <untrusted>%s</untrusted>", timeout, w.at(), kernel.UntrustedInline(cmpStr(w.Why, "still waiting"))))
		code = waitExitTimeout
	}
	all, _ := json.Marshal(out)
	if err := c.emit(all, func() string { return strings.Join(lines, "\n") }); err != nil {
		return err
	}
	if code != 0 {
		return exitCode(code)
	}
	return nil
}
