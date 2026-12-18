package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/precedent"
)

var reportRequestsCmd = &command{
	name:     "requests",
	args:     "[-p PROJECT] [--days N]",
	summary:  "request volume, backlog age, decision latency, deflections, and task autonomy rate",
	about:    "Summarizes human requests over the last --days (30): volume by kind, project and state, currently open backlog age, created-to-decided latency, pre-ask dedup/precedent deflections, promotions to knowledge, and the task autonomy rate (% of completed tasks with 0 human escalations).",
	examples: []string{"wp report requests", "wp report requests -p WP --days 14", "wp report requests --since 7d --json"},
	run:      cmdReportRequests,
}

func cmdReportRequests(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	days := fs.Int("days", 30, "look back `DAYS` (1..365)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	if *days <= 0 {
		return c.usage("--days must be positive")
	}
	q := url.Values{"days": {strconv.Itoa(*days)}}
	if sf.project != nil && *sf.project != "" {
		q.Set("project", *sf.project)
	}
	raw, err := c.call("GET", "/api/v1/reports/requests?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var rep precedent.RequestsReport
		_ = json.Unmarshal(raw, &rep)
		return formatRequestsReport(&rep)
	})
}

func formatRequestsReport(rep *precedent.RequestsReport) string {
	var b strings.Builder
	scope := "all visible projects"
	if rep.Project != "" {
		scope = rep.Project
	}
	fmt.Fprintf(&b, "Requests report — last %d days (%s)\n", rep.Days, scope)
	fmt.Fprintf(&b, "Autonomy rate: %.1f%% (%d/%d completed tasks with 0 human escalations",
		rep.Autonomy.AutonomyRatePct, rep.Autonomy.AutonomousTasks, rep.Autonomy.CompletedTasks)
	if rep.Autonomy.TotalEscalations > 0 {
		fmt.Fprintf(&b, "; %d escalations across %d tasks", rep.Autonomy.TotalEscalations, rep.Autonomy.EscalatedTasks)
	}
	b.WriteString(")\n")

	fmt.Fprintf(&b, "\nVolume: %d requests", rep.Total)
	if len(rep.ByKind) > 0 {
		parts := make([]string, 0, len(rep.ByKind))
		for _, k := range rep.ByKind {
			parts = append(parts, fmt.Sprintf("%s=%d", k.Kind, k.Count))
		}
		fmt.Fprintf(&b, " (%s)", strings.Join(parts, ", "))
	}
	b.WriteByte('\n')
	if len(rep.ByProject) > 0 {
		parts := make([]string, 0, len(rep.ByProject))
		for _, p := range rep.ByProject {
			parts = append(parts, fmt.Sprintf("%s=%d", p.Project, p.Count))
		}
		fmt.Fprintf(&b, "  By project: %s\n", strings.Join(parts, ", "))
	}
	if len(rep.ByState) > 0 {
		parts := make([]string, 0, len(rep.ByState))
		for _, s := range rep.ByState {
			parts = append(parts, fmt.Sprintf("%s=%d", s.State, s.Count))
		}
		fmt.Fprintf(&b, "  By state:   %s\n", strings.Join(parts, ", "))
	}

	fmt.Fprintf(&b, "\nOpen backlog: %d open", rep.Backlog.Open)
	if rep.Backlog.Open > 0 {
		fmt.Fprintf(&b, " (median age %s, oldest %s, >24h: %d, >7d: %d)",
			precedent.FormatAge(rep.Backlog.MedianAgeSeconds),
			precedent.FormatAge(rep.Backlog.OldestAgeSeconds),
			rep.Backlog.OlderThan24h, rep.Backlog.OlderThan7d)
	}
	b.WriteByte('\n')

	fmt.Fprintf(&b, "Decision latency: %d decided", rep.Latency.Decided)
	if rep.Latency.Decided > 0 {
		fmt.Fprintf(&b, " (median %s, p90 %s)",
			precedent.FormatAge(rep.Latency.MedianSeconds),
			precedent.FormatAge(rep.Latency.P90Seconds))
	}
	b.WriteByte('\n')

	fmt.Fprintf(&b, "Precedent & dedup: %d open dedups, %d precedent deflections (%.1f%% deflection rate), %d promoted to knowledge",
		rep.Deflection.OpenDedupHits,
		rep.Deflection.PrecedentHits,
		rep.Deflection.DeflectionRate,
		rep.Deflection.PromotedCount)
	return b.String()
}
