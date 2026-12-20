package main

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

var qualityCoverageCmd = &command{
	name:     "coverage",
	args:     "[-p PROJECT] [--days N] [--rows]",
	summary:  "merged-PR review coverage, skipped/failed round reasons, and repo review_gate config",
	about:    "Merged pull requests' final-head review coverage by stakes tier, grouped skipped/interrupted/failed review round reasons, and per-repo review_gate settings over the last --days (30). --rows with --json adds every merged pull request.",
	examples: []string{"wp report quality coverage", "wp report quality coverage -p WP --days 14", "wp report quality coverage --since 7d --rows --json"},
	run:      cmdQualityCoverage,
}

func cmdQualityCoverage(c *cli, args []string) error {
	fs := c.flags()
	project := fs.String("project", "", "only `PROJECT`")
	short(fs, "p", "project")
	days := fs.Int("days", 30, "over the last `N` days (up to 365)")
	rows := fs.Bool("rows", false, "with --json, every merged pull request")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	if *days < 1 || *days > 365 {
		return c.usage("--days must be 1 to 365")
	}
	q := url.Values{"days": {strconv.Itoa(*days)}}
	if *project != "" {
		q.Set("project", *project)
	}
	if *rows {
		q.Set("rows", "1")
	}
	raw, err := c.call("GET", "/api/v1/worklog/coverage?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var rep struct {
			Days    int    `json:"days"`
			Project string `json:"project"`
			Summary struct {
				MergedPRs       int     `json:"merged_prs"`
				CoveredPRs      int     `json:"covered_prs"`
				CoveredPct      float64 `json:"covered_pct"`
				UnderReviewed   int     `json:"under_reviewed"`
				DiffCut         int     `json:"diff_cut"`
				Skipped         int     `json:"skipped"`
				Unreviewed      int     `json:"unreviewed"`
				RoundsTotal     int     `json:"rounds_total"`
				RoundsDone      int     `json:"rounds_done"`
				RoundsSkipped   int     `json:"rounds_skipped"`
				RoundsInterrupt int     `json:"rounds_interrupted"`
				RoundsFailed    int     `json:"rounds_failed"`
				RoundsInFlight  int     `json:"rounds_in_flight"`
				ReposTotal      int     `json:"repos_total"`
				ReposGateOn     int     `json:"repos_gate_on"`
			} `json:"summary"`
			ByTier []struct {
				Tier          string  `json:"tier"`
				MergedPRs     int     `json:"merged_prs"`
				CoveredPRs    int     `json:"covered_prs"`
				CoveredPct    float64 `json:"covered_pct"`
				UnderReviewed int     `json:"under_reviewed"`
				DiffCut       int     `json:"diff_cut"`
				Skipped       int     `json:"skipped"`
				Unreviewed    int     `json:"unreviewed"`
			} `json:"by_tier"`
			RoundReasons []struct {
				State  string `json:"state"`
				Reason string `json:"reason"`
				Count  int    `json:"count"`
			} `json:"round_reasons"`
			Repos []struct {
				Project              string  `json:"project"`
				Repo                 string  `json:"repo"`
				ReviewGate           bool    `json:"review_gate"`
				GateSeverity         string  `json:"gate_severity"`
				Bots                 bool    `json:"bots"`
				AutoMerge            bool    `json:"auto_merge"`
				SkipReviewOnLowQuota bool    `json:"skip_review_on_low_quota"`
				MergedPRs            int     `json:"merged_prs"`
				CoveredPRs           int     `json:"covered_prs"`
				CoveredPct           float64 `json:"covered_pct"`
			} `json:"repos"`
		}
		if err := jsonInto(raw, &rep); err != nil {
			return string(raw)
		}

		var b strings.Builder
		scope := "all projects"
		if rep.Project != "" {
			scope = rep.Project
		}
		s := rep.Summary
		fmt.Fprintf(&b, "Review coverage, last %d days (%s)\n", rep.Days, scope)
		fmt.Fprintf(&b, "Merged PRs: %d/%d covered (%.1f%%) · under-reviewed %d · diff-cut %d · skipped %d · unreviewed %d\n",
			s.CoveredPRs, s.MergedPRs, s.CoveredPct, s.UnderReviewed, s.DiffCut, s.Skipped, s.Unreviewed)
		inFlight := ""
		if s.RoundsInFlight > 0 {
			inFlight = fmt.Sprintf(" · %d in flight", s.RoundsInFlight)
		}
		fmt.Fprintf(&b, "Review rounds: %d total (%d done, %d skipped, %d interrupted, %d failed)%s · review_gate on %d/%d repos\n",
			s.RoundsTotal, s.RoundsDone, s.RoundsSkipped, s.RoundsInterrupt, s.RoundsFailed, inFlight, s.ReposGateOn, s.ReposTotal)

		if len(rep.ByTier) > 0 {
			b.WriteString("\nCoverage by stakes tier\n")
			fmt.Fprintf(&b, "%-10s %6s %7s %6s %6s %7s %7s %6s\n",
				"TIER", "MERGED", "COVERED", "COV%", "UNDER", "DIFFCUT", "SKIPPED", "UNREV")
			for _, t := range rep.ByTier {
				fmt.Fprintf(&b, "%-10s %6d %7d %5.1f%% %6d %7d %7d %6d\n",
					t.Tier, t.MergedPRs, t.CoveredPRs, t.CoveredPct, t.UnderReviewed, t.DiffCut, t.Skipped, t.Unreviewed)
			}
		} else {
			b.WriteString("\nNo merged pull requests in this window.\n")
		}

		if len(rep.RoundReasons) > 0 {
			b.WriteString("\nNon-completed review round reasons\n")
			fmt.Fprintf(&b, "%-12s %6s  %s\n", "STATE", "COUNT", "REASON")
			for _, r := range rep.RoundReasons {
				fmt.Fprintf(&b, "%-12s %6d  %s\n", r.State, r.Count, r.Reason)
			}
		}

		if len(rep.Repos) > 0 {
			b.WriteString("\nRepository review_gate configuration\n")
			projW, repoW := len("PROJECT"), len("REPO")
			for _, r := range rep.Repos {
				projW = max(projW, len(r.Project))
				repoW = max(repoW, len(r.Repo))
			}
			fmt.Fprintf(&b, "%-*s %-*s %-4s %-8s %-4s %-9s %-8s %6s %6s\n",
				projW, "PROJECT", repoW, "REPO", "GATE", "SEVERITY", "BOTS", "AUTOMERGE", "LOWQUOTA", "MERGED", "COV%")
			for _, r := range rep.Repos {
				cov := "-"
				if r.MergedPRs > 0 {
					cov = fmt.Sprintf("%.1f%%", r.CoveredPct)
				}
				fmt.Fprintf(&b, "%-*s %-*s %-4s %-8s %-4s %-9s %-8s %6d %6s\n",
					projW, r.Project, repoW, r.Repo, covOnOff(r.ReviewGate), r.GateSeverity, covOnOff(r.Bots), covOnOff(r.AutoMerge), covOnOff(r.SkipReviewOnLowQuota), r.MergedPRs, cov)
			}
		}
		return b.String()
	})
}

func covOnOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}
