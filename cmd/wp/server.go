package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

var serverCmd = &command{
	name: "server", group: "Setup", args: "[status|problems|job|log|metrics|profile …]",
	summary:  "the Waypoint server's health, persistent problems, recent log and metrics (admins)",
	examples: []string{"wp server status", "wp server problems", "wp server job 'forge sync'", "wp server log --since 3h --level warn", "wp server metrics --grep waypoint_ai"},
	about: `Diagnose production with wp, not ssh. Read-only (except ack/unack); requires an
admin token or server.read permission.`,
	subs: []*command{
		{name: "status", aliases: []string{"version"}, summary: "version, uptime, schema, scheduled jobs, persistent problems, queues and warnings",
			about: `Shows server version, uptime, schema, queues, collectors, persistent problems,
and every scheduled job's last run (clean, warned, failed, skipped, stopped,
crashed, STUCK, or SILENT).`,
			examples: []string{"wp server status", "wp server status --json"},
			run:      cmdServerStatus},
		{name: "problems", aliases: []string{"problem"}, args: "[--all] [--source NAME] [-n N]", summary: "warnings and errors grouped by source, persistent ones first",
			about: `Groups warnings and errors by source, message and target with count and streak.
A problem is persistent once it keeps firing for a day (3+ records), and clears
after 25h of quiet (excluding downtime). --all includes cleared problems (90d).`,
			examples: []string{"wp server problems", "wp server problems --source 'forge sync'", "wp server problems --all --json"},
			run:      cmdServerProblems},
		{name: "ack", args: "N -m WHY", summary: "say a server problem is expected and why: it stays listed and is not told again (a person's to say)",
			about: `For a problem that is known and waits on something else. It stays in
wp server problems with who acknowledged it and why, and comes back as new
if it stops for a week and starts again. Only an admin, in their own
terminal: an agent that could acknowledge would silence the alert about
its own failures. An agent that thinks a problem is expected files a
request (wp request todo).`,
			examples: []string{`wp server ack 12 -m "the repo is archived on the forge; detaching it is WP-1310"`},
			run:      cmdServerAck},
		{name: "unack", args: "N", summary: "take an acknowledgement back: the problem is told again",
			examples: []string{"wp server unack 12"},
			run:      cmdServerUnack},
		{name: "job", args: "NAME [--since 7d] [--by hour|day]", summary: "one scheduled job over time: runs, runs that were not clean, warnings, errors and how long it took, with its problems",
			about: `NAME is a job from wp server status, or one of the other sources of log
records: requests, events, background, "automation runs", "bot runs".
--since takes a duration back from now (12h, 30d) or a time (UTC), default
7d; hours are kept 90 days. --by is hour or day (UTC): hour for two days or
less, else day.`,
			examples: []string{"wp server job 'forge sync'", "wp server job 'CI history' --since 24h", "wp server job requests --by day --since 30d"},
			run:      cmdServerJob},
		{name: "log", args: "[--since 1h] [--until T] [--grep RE] [--level warn] [--limit N]", summary: "the server's recent log, oldest first, secrets blanked",
			about: `Reads the server's log: the recent records from memory, older ones from its
log files, which keep 30 days across restarts and deploys. Secrets are blanked
when a record is kept: the server's secret settings and stored tokens, and
anything shaped like a token or a password.

--since and --until take a duration back from now (90m, 3h, 2d) or a time
(2026-11-06T14:00, 14:00 for today, UTC). --since defaults to 1h. --grep
keeps records whose message or attributes match the regular expression
(case-insensitive), --level the records at or above debug, info, warn or
error. --limit N shows the newest N that match (default 500).`,
			examples: []string{"wp server log", "wp server log --since 3h --level warn", "wp server log --grep 'safety screen' --since 1d", "wp server log --since 14:00 --until 14:30"},
			run:      cmdServerLog},
		{name: "metrics", args: "[--grep RE]", summary: "the server's Prometheus metrics, as text",
			about: `Prints what /metrics serves, through the authenticated API. --grep keeps
the samples whose line matches the regular expression, with their HELP and
TYPE lines.`,
			examples: []string{"wp server metrics", "wp server metrics --grep 'waypoint_ai|go_goroutines'"},
			run:      cmdServerMetrics},
		{name: "profile", args: "[--kind goroutine|cpu|heap] [--seconds 10] [-o FILE]", summary: "what the server is doing now: a goroutine dump, or a CPU or heap profile for go tool pprof",
			about: `goroutine (the default) prints every goroutine's stack as text: find the
frame a slow job or request sits in. cpu samples the server for --seconds
(default 10, at most 60) and heap writes the live heap; both are files for
go tool pprof, written to -o or to waypoint-KIND-YYYYMMDD-HHMMSS.pprof in
this directory. One CPU profile runs at a time (a second asker is told to
wait). The goroutine dump shows function names and argument addresses:
admins only, like the log.`,
			examples: []string{"wp server profile", "wp server profile --kind cpu --seconds 30 -o cpu.pprof", "wp server profile --kind heap"},
			run:      cmdServerProfile},
	},
}

func cmdAISurplus(c *cli, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	return c.getDiag(pos, "/api/v1/ai/surplus", nil)
}

func cmdServerStatus(c *cli, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	return c.getDiag(pos, "/api/v1/server/status", nil)
}

func cmdServerProblems(c *cli, args []string) error {
	fs := c.flags()
	all := fs.Bool("all", false, "the ones that are over too")
	source := fs.String("source", "", "`NAME`: only this job's or source's")
	limit := fs.Int("limit", 0, "`N`: at most N (default 500)")
	short(fs, "n", "limit")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	q := url.Values{}
	if *all {
		q.Set("all", "1")
	}
	setIf(q, "source", *source)
	if *limit > 0 {
		q.Set("limit", strconv.Itoa(*limit))
	}
	return c.getDiag(pos, "/api/v1/server/problems", q)
}

// serverProblemID reads the N of wp server ack and unack.
func serverProblemID(c *cli, pos []string) (string, error) {
	if len(pos) != 1 {
		return "", c.usage("say which problem: its number from wp server problems")
	}
	id := strings.TrimPrefix(pos[0], "#")
	if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 {
		return "", c.usage("%q is not a problem's number (wp server problems lists them)", pos[0])
	}
	return id, nil
}

type serverProblem struct {
	ID        int64  `json:"id"`
	Source    string `json:"source"`
	Message   string `json:"message"`
	Target    string `json:"target"`
	AckReason string `json:"ack_reason"`
}

func (p serverProblem) label() string {
	s := fmt.Sprintf("#%d %s: %s", p.ID, p.Source, p.Message)
	if p.Target != "" {
		s += " (" + p.Target + ")"
	}
	return s
}

func cmdServerAck(c *cli, args []string) error {
	fs := c.flags()
	why := fs.String("message", "", "`WHY` it is expected, for whoever reads the list next")
	short(fs, "m", "message")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	id, err := serverProblemID(c, pos)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*why) == "" {
		return c.usage("say why it is expected: -m WHY")
	}
	raw, err := c.call("POST", "/api/v1/server/problems/"+id+"/ack", map[string]string{"reason": *why})
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var p serverProblem
		if json.Unmarshal(raw, &p) != nil {
			return "Acknowledged."
		}
		return "Acknowledged " + p.label() + ". It stays in wp server problems and is not told again unless it stops for a week and comes back."
	})
}

func cmdServerUnack(c *cli, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	id, err := serverProblemID(c, pos)
	if err != nil {
		return err
	}
	raw, err := c.call("DELETE", "/api/v1/server/problems/"+id+"/ack", nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var p serverProblem
		if json.Unmarshal(raw, &p) != nil {
			return "No longer acknowledged."
		}
		return p.label() + " is no longer acknowledged: the admins are told of it while it persists."
	})
}

func cmdServerJob(c *cli, args []string) error {
	fs := c.flags()
	since := fs.String("since", "", "`WHEN`: from this long ago (12h, 30d) or this time (UTC); default 7d")
	by := fs.String("by", "", "`SPAN`: hour or day (default: hour for two days or less)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return c.usage("say which job: wp server status lists them")
	}
	name := strings.Join(pos, " ")
	q := url.Values{}
	setIf(q, "since", *since)
	setIf(q, "by", *by)
	return c.getDiag(nil, "/api/v1/server/jobs/"+url.PathEscape(name), q)
}

func cmdServerLog(c *cli, args []string) error {
	fs := c.flags()
	since := fs.String("since", "", "`WHEN`: from this long ago (3h, 2d) or this time (UTC); default 1h")
	until := fs.String("until", "", "`WHEN`: up to this long ago or this time")
	grep := fs.String("grep", "", "`RE`: only records that match")
	level := fs.String("level", "", "`LEVEL`: only records at or above debug, info, warn or error")
	limit := fs.Int("limit", 0, "`N`: the newest N that match (default 500)")
	short(fs, "n", "limit")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	q := url.Values{}
	setIf(q, "since", *since)
	setIf(q, "until", *until)
	setIf(q, "grep", *grep)
	setIf(q, "level", *level)
	if *limit > 0 {
		q.Set("limit", strconv.Itoa(*limit))
	}
	return c.getDiag(pos, "/api/v1/server/log", q)
}

func cmdServerMetrics(c *cli, args []string) error {
	fs := c.flags()
	grep := fs.String("grep", "", "`RE`: only samples that match")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	q := url.Values{}
	setIf(q, "grep", *grep)
	raw, err := c.call("GET", "/api/v1/server/metrics?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	c.println(strings.TrimRight(string(raw), "\n"))
	return nil
}

// maxProfileBytes is the largest profile wp takes: twice the 64 MiB at which
// the Go runtime stops a goroutine dump.
const maxProfileBytes = 128 << 20

func cmdServerProfile(c *cli, args []string) error {
	fs := c.flags()
	kind := fs.String("kind", "goroutine", "`KIND`: goroutine (text), cpu or heap (files for go tool pprof)")
	seconds := fs.Int("seconds", 10, "`N`: how long a CPU profile samples (at most 60)")
	out := fs.String("o", "", "`FILE`: write the profile here (cpu and heap default to waypoint-KIND-DATE.pprof)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	switch *kind {
	case "goroutine", "cpu", "heap":
	default:
		return c.usage("--kind %q: say goroutine, cpu or heap", *kind)
	}
	q := url.Values{"kind": {*kind}}
	if *kind == "cpu" {
		q.Set("seconds", strconv.Itoa(*seconds))
		c.longPoll = time.Duration(min(max(*seconds, 1), 60)+30) * time.Second
	}
	// A cut-off profile is corrupt, so take it whole or fail.
	c.wholeBody = maxProfileBytes
	raw, err := c.call("GET", "/api/v1/server/profile?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	if *kind == "goroutine" && *out == "" {
		c.println(strings.TrimRight(string(raw), "\n"))
		return nil
	}
	file := *out
	if file == "" {
		file = "waypoint-" + *kind + "-" + time.Now().Format("20060102-150405") + ".pprof"
	}
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		return err
	}
	c.printf("wrote %s (%d bytes)\n", file, len(raw))
	if *kind != "goroutine" {
		c.printf("read it with: go tool pprof -top %s\n", file)
	}
	return nil
}

func cmdAIUsage(c *cli, args []string) error {
	fs := c.flags()
	since := fs.String("since", "", "`WHEN`: from this long ago (3h, 2d) or this time (UTC); default 24h")
	until := fs.String("until", "", "`WHEN`: up to this long ago or this time")
	by := fs.String("by", "", "`GROUP`: task (default), model, outcome, status, hour, day, provider, priority or bar (the model the gateway held it to)")
	task := fs.String("task", "", "`NAME`: only this task's requests")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if !c.asJSON {
		c.println("Spend and quota of Claude Code sessions are in wp report usage; this is the server's own AI requests.")
	}
	q := url.Values{}
	setIf(q, "since", *since)
	setIf(q, "until", *until)
	setIf(q, "by", *by)
	setIf(q, "task", *task)
	return c.getDiag(pos, "/api/v1/ai/usage", q)
}

// getDiag GETs a diagnostics report, as text unless --json.
func (c *cli) getDiag(pos []string, path string, q url.Values) error {
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	if q == nil {
		q = url.Values{}
	}
	if !c.asJSON {
		q.Set("format", "text")
	}
	raw, err := c.call("GET", path+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string { return string(raw) })
}

func setIf(q url.Values, k, v string) {
	if v != "" {
		q.Set(k, v)
	}
}
