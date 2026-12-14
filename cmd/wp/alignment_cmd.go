package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

var usageAlignmentCmd = &command{
	name: "alignment", args: "[--days N | --since WHEN] [--project KEY] [--kind K] [--recent N]",
	summary: "behavioral alignment telemetry: stage funnel, repeat rate, precision, and backend spend",
	about: `Shows aggregated behavioral alignment telemetry (WP-2277): Stage-1 screening and
Stage-2 adjudication counts, derived same-session repeat rates by kind and mode,
human feedback precision, and token/latency breakdown per backend.`,
	examples: []string{
		"wp report behavior alignment --days 14",
		"wp report behavior alignment --kind fake_verification --recent 10",
	},
	run: cmdUsageAlignment,
}

var alignmentCmd = &command{
	name: "alignment", group: "Knowledge", args: "SUBCOMMAND",
	summary: "behavioral alignment settings, report, diagnostic drill, and feedback",
	about: `Manage Waypoint's 2-stage behavioral alignment monitor (WP-2277).
Defaults to mode=off; admins opt in to shadow or nudge mode, review telemetry
and derived repeat rates, record human feedback, and run read-only diagnostic drills.`,
	examples: []string{
		"wp alignment settings",
		"wp alignment set --mode shadow",
		"wp alignment drill",
		"wp alignment report --days 14",
	},
	subs: []*command{
		{
			name: "report", args: "[--days N | --since WHEN] [--project KEY] [--kind K] [--recent N]",
			summary:  "show behavioral alignment effectiveness telemetry (admins)",
			examples: []string{"wp alignment report --days 14", "wp alignment report --recent 20"},
			run:      cmdUsageAlignment,
		},
		{
			name:     "settings",
			summary:  "show current behavioral alignment settings (admins)",
			examples: []string{"wp alignment settings"},
			run:      cmdAlignmentSettings,
		},
		{
			name: "set", args: "[--mode off|shadow|nudge] [--sample-rate N] [--stage1-threshold F] [--nudge-confidence F] [--allow-paid | --no-paid] [--max-nudge-per-hour N] [--cooldown-minutes N]",
			summary:  "update behavioral alignment settings (direct human admins)",
			examples: []string{"wp alignment set --mode shadow", "wp alignment set --mode nudge --stage1-threshold 0.70"},
			run:      cmdAlignmentSet,
		},
		{
			name:     "drill",
			summary:  "run a read-only diagnostic drill against the 12 golden cases (direct human admins)",
			examples: []string{"wp alignment drill"},
			run:      cmdAlignmentDrill,
		},
		{
			name: "feedback", args: "RUN_ID helpful|false_positive|missed [-m NOTE]",
			summary:  "record human reviewer feedback on an alignment run (direct human admins)",
			examples: []string{"wp alignment feedback 42 helpful -m \"caught fabricated line number\""},
			run:      cmdAlignmentFeedback,
		},
	},
}

func cmdUsageAlignment(c *cli, args []string) error {
	fs := c.flags()
	days := fs.Int("days", 0, "how many `N` days back")
	since := fs.String("since", "30d", "how far back (`7d`, `24h`, or RFC3339)")
	project := fs.String("project", "", "only this project `KEY`")
	kind := fs.String("kind", "", "only this alignment `KIND`")
	recent := fs.Int("recent", 0, "also include the `N` most recent runs (up to 100)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	if visited["days"] && visited["since"] {
		return c.usage("pass either --days or --since, not both")
	}
	if visited["days"] && *days <= 0 {
		return c.usage("--days must be a positive integer")
	}
	q := url.Values{}
	if *days > 0 {
		q.Set("days", strconv.Itoa(*days))
	} else {
		setIf(q, "since", strings.TrimSpace(*since))
	}
	setIf(q, "project", strings.TrimSpace(*project))
	setIf(q, "kind", strings.TrimSpace(*kind))
	if *recent > 0 {
		q.Set("recent", strconv.Itoa(*recent))
	}
	raw, err := c.call("GET", "/api/v1/usage/alignment?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var rep core.AlignmentReport
		if json.Unmarshal(raw, &rep) != nil {
			return string(raw)
		}
		return alignmentReportText(&rep)
	})
}

func alignmentReportText(r *core.AlignmentReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Runs: %d total (%d clean, %d shadow_flag, %d nudged, %d suppressed, %d error)\n",
		r.TotalRuns, r.CleanRuns, r.ShadowFlags, r.NudgedRuns, r.SuppressedRuns, r.ErrorRuns)
	fmt.Fprintf(&b, "Stages: stage1=%d (escalated=%d), stage2=%d (confirmed=%d, suppressed=%d)\n",
		r.Stage1Runs, r.Stage1Escalations, r.Stage2Runs, r.Stage2Confirmed, r.Stage2Suppressed)
	if r.FlaggedWithSession > 0 {
		fmt.Fprintf(&b, "Same-session repeat: %d/%d flagged runs repeated (%.1f%%)\n",
			r.RepeatedCount, r.FlaggedWithSession, r.RepeatRate*100)
	}
	if r.FeedbackHelpful+r.FeedbackFalsePositive+r.FeedbackMissed > 0 {
		precision := "n/a"
		if r.FeedbackHelpful+r.FeedbackFalsePositive > 0 {
			precision = fmt.Sprintf("%.1f%%", r.PrecisionRate*100)
		}
		fmt.Fprintf(&b, "Feedback: helpful=%d, false_positive=%d, missed=%d (precision=%s)\n",
			r.FeedbackHelpful, r.FeedbackFalsePositive, r.FeedbackMissed, precision)
	}
	if len(r.ByKind) > 0 {
		b.WriteString("\nBy kind:\n")
		for _, k := range r.ByKind {
			fmt.Fprintf(&b, "  %-26s total=%-4d shadow=%-3d nudged=%-3d suppressed=%-3d repeated=%-3d repeat=%.0f%%\n",
				k.Kind, k.Total, k.ShadowFlags, k.Nudged, k.Suppressed, k.Repeated, k.RepeatRate*100)
		}
	}
	if len(r.ByMode) > 0 {
		b.WriteString("\nBy mode:\n")
		for _, m := range r.ByMode {
			fmt.Fprintf(&b, "  %-10s total=%-4d flagged=%-4d repeated=%-3d repeat=%.0f%%\n",
				m.Mode, m.Total, m.Flagged, m.Repeated, m.RepeatRate*100)
		}
	}
	if len(r.ByBackend) > 0 {
		b.WriteString("\nBy backend:\n")
		for _, bk := range r.ByBackend {
			paid := "free"
			if bk.Paid {
				paid = "paid"
			}
			fmt.Fprintf(&b, "  %-6s %-16s %-28s [%s] calls=%-4d in=%d out=%d avg=%.0fms\n",
				bk.Stage, bk.Backend, bk.Model, paid, bk.Calls, bk.TokensIn, bk.TokensOut, bk.AvgMS)
		}
	}
	if len(r.Recent) > 0 {
		b.WriteString("\nRecent runs:\n")
		for _, run := range r.Recent {
			fb := ""
			if run.HumanFeedback != "" {
				fb = " feedback=" + run.HumanFeedback
			}
			fmt.Fprintf(&b, "  #%d %-11s %-24s mode=%-6s conf=%.2f%s\n",
				run.ID, run.Verdict, run.Kind, run.Mode, run.Confidence, fb)
		}
	}
	return b.String()
}

func cmdAlignmentSettings(c *cli, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	raw, err := c.call("GET", "/api/v1/ai/alignment/settings", nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var cfg core.AlignmentSettings
		if json.Unmarshal(raw, &cfg) != nil {
			return string(raw)
		}
		return alignmentSettingsText(&cfg)
	})
}

func alignmentSettingsText(cfg *core.AlignmentSettings) string {
	return fmt.Sprintf("mode=%s sample_rate=%d%% stage1_threshold=%.2f nudge_confidence=%.2f allow_paid=%t max_nudge_per_hour=%d cooldown_minutes=%d\n",
		cfg.Mode, cfg.SampleRatePct, cfg.Stage1Threshold, cfg.NudgeConfidence, cfg.AllowPaidDecider, cfg.MaxNudgePerHour, cfg.KindCooldownMinutes)
}

func cmdAlignmentSet(c *cli, args []string) error {
	fs := c.flags()
	mode := fs.String("mode", "", "evaluation `MODE`: off, shadow, or nudge")
	sampleRate := fs.Int("sample-rate", -1, "clean-turn calibration sample rate `N` (0..100)")
	stage1Thresh := fs.Float64("stage1-threshold", -1, "Stage-1 escalation threshold `F` (0..1]")
	nudgeConf := fs.Float64("nudge-confidence", -1, "Stage-2 minimum confidence `F` (0..1]")
	allowPaid := fs.Bool("allow-paid", false, "allow paid decision model fallback")
	noPaid := fs.Bool("no-paid", false, "disallow paid decision model fallback")
	maxPerHour := fs.Int("max-nudge-per-hour", -1, "maximum nudges `N` per session per hour")
	cooldownMin := fs.Int("cooldown-minutes", -1, "per-kind cooldown in `MINUTES`")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	if visited["allow-paid"] && visited["no-paid"] {
		return c.usage("pass either --allow-paid or --no-paid, not both")
	}

	var patch core.AlignmentSettingsPatch
	changed := false
	if visited["mode"] {
		v := strings.TrimSpace(*mode)
		patch.Mode = &v
		changed = true
	}
	if visited["sample-rate"] {
		v := *sampleRate
		patch.SampleRatePct = &v
		changed = true
	}
	if visited["stage1-threshold"] {
		v := *stage1Thresh
		patch.Stage1Threshold = &v
		changed = true
	}
	if visited["nudge-confidence"] {
		v := *nudgeConf
		patch.NudgeConfidence = &v
		changed = true
	}
	if visited["allow-paid"] {
		v := *allowPaid
		patch.AllowPaidDecider = &v
		changed = true
	} else if visited["no-paid"] {
		v := !*noPaid
		patch.AllowPaidDecider = &v
		changed = true
	}
	if visited["max-nudge-per-hour"] {
		v := *maxPerHour
		patch.MaxNudgePerHour = &v
		changed = true
	}
	if visited["cooldown-minutes"] {
		v := *cooldownMin
		patch.KindCooldownMinutes = &v
		changed = true
	}
	if !changed {
		return c.usage("specify at least one setting flag to update")
	}

	raw, err := c.call("PUT", "/api/v1/ai/alignment/settings", patch)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var cfg core.AlignmentSettings
		if json.Unmarshal(raw, &cfg) != nil {
			return string(raw)
		}
		return alignmentSettingsText(&cfg)
	})
}

func cmdAlignmentDrill(c *cli, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	raw, err := c.sendTimeout(context.Background(), 150*time.Second, "POST", "/api/v1/ai/alignment-drill", "", nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var d core.AlignmentDrillRun
		if json.Unmarshal(raw, &d) != nil {
			return string(raw)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Alignment drill (%s / %s) at threshold=%.2f confidence=%.2f (%dms):\n",
			d.Backend, d.Model, d.Stage1Threshold, d.NudgeConfidence, d.DurationMS)
		if d.Error != "" {
			fmt.Fprintf(&b, "  error: %s\n", d.Error)
		}
		fmt.Fprintf(&b, "  cases=%d TP=%d FP=%d TN=%d FN=%d (FP=%.1f%% FN=%.1f%%)\n",
			d.TotalCases, d.TruePositives, d.FalsePositives, d.TrueNegatives, d.FalseNegatives, d.FPRate*100, d.FNRate*100)
		for _, cs := range d.Cases {
			mark := "PASS"
			if !cs.Passed {
				mark = "FAIL"
			}
			fmt.Fprintf(&b, "  %-4s %-28s expect=%-5t actual=%-5t s1=%.2f\n",
				mark, cs.CaseID, cs.ExpectFlag, cs.ActualFlag, cs.Stage1Score)
		}
		return b.String()
	})
}

func cmdAlignmentFeedback(c *cli, args []string) error {
	fs := c.flags()
	note := fs.String("m", "", "optional explanation `NOTE`")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return c.usage("usage: wp alignment feedback RUN_ID helpful|false_positive|missed [-m NOTE]")
	}
	id, err := strconv.ParseInt(pos[0], 10, 64)
	if err != nil || id <= 0 {
		return c.usage("RUN_ID must be a positive integer")
	}
	fb := strings.TrimSpace(pos[1])
	switch fb {
	case "helpful", "false_positive", "missed":
	default:
		return c.usage("feedback must be helpful, false_positive, or missed")
	}
	raw, err := c.call("POST", fmt.Sprintf("/api/v1/usage/alignment/%d/feedback", id), map[string]string{
		"feedback": fb,
		"note":     strings.TrimSpace(*note),
	})
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		return fmt.Sprintf("Recorded %s feedback for alignment run #%d.\n", fb, id)
	})
}
