package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

var prCloseCmd = &command{
	name: "close", args: "[N] [-m REASON | -f FILE]",
	summary: "close a pull request without merging it (disarms, stops babysitting, comments, and closes)",
	about: `Closes a pull request (default: this branch's) without merging it (WP-2987).
Waypoint disarms auto-merge, stops babysitting, cancels queued/running PR
audits and bot runs, posts the reason as a comment on the forge, and closes
the pull request.

People may close any visible pull request directly. Agents must supply a
concrete reason (-m or -f), which is independently reviewed by a cross-family
assessor before closing: if the assessor agrees, the pull request closes
immediately; if it disagrees (or is unavailable), the pull request stays open
and Waypoint files a Request for a person to decide. Agents below sonnet 5.5
(medium) require a flagship cross-family assessor. Use wp pr supersede when
another pull request replaces this one.`,
	examples: []string{
		`wp pr close 943 -m "Obsolete: forge-sync 0.23.0 built-in allowlists already unblocked mirroring"`,
		"wp pr close 943 -f reason.md",
	},
	run: cmdPRClose,
}

func cmdPRClose(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	repo := fs.String("repo", "", "the `REPO` (owner/name) of N, if the number is ambiguous")
	reason := fs.String("message", "", "`REASON` explaining why the pull request should be closed (required for agents)")
	short(fs, "m", "message")
	file := fs.String("file", "", "read the close reason from `FILE` (- for stdin)")
	short(fs, "f", "file")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return c.usage("close takes at most one pull request number N")
	}
	if *reason != "" && *file != "" {
		return c.usage("give -m or -f, not both")
	}
	text := *reason
	switch *file {
	case "":
	case "-":
		b, err := readAll(os.Stdin)
		if err != nil {
			return err
		}
		text = b
	default:
		b, err := os.ReadFile(*file) // #nosec G304 -- the file the user named
		if err != nil {
			return err
		}
		text = string(b)
	}
	d, _, err := c.loadPR(sf, pos, *repo)
	if err != nil {
		return err
	}
	// An agent's close waits for an assessment with model fallbacks.
	raw, err := c.callTimeout(5*time.Minute, "POST", fmt.Sprintf("/api/v1/pulls/%d/close", d.ID), map[string]any{"reason": text})
	if err != nil {
		return err
	}
	var res struct {
		Closed          bool   `json:"closed"`
		Disarmed        bool   `json:"disarmed"`
		StoppedBabysit  bool   `json:"stopped_babysit"`
		CancelledAudits int    `json:"cancelled_audits"`
		CancelledRuns   int    `json:"cancelled_runs"`
		Commented       bool   `json:"commented"`
		AssessorModel   string `json:"assessor_model"`
		Assessment      string `json:"assessment"`
		RequestCode     string `json:"request_code"`
		RequestExisting bool   `json:"request_existing"`
		Warning         string `json:"warning"`
	}
	if err := jsonInto(raw, &res); err != nil {
		return err
	}
	if res.Warning != "" && !c.asJSON {
		c.println("Warning: " + res.Warning)
	}
	return c.emit(raw, func() string {
		if !res.Closed {
			var b strings.Builder
			fmt.Fprintf(&b, "Did not close %s#%d", d.Repo, d.Number)
			if res.AssessorModel != "" {
				fmt.Fprintf(&b, " (assessor %s did not approve)", res.AssessorModel)
			}
			if res.Assessment != "" {
				fmt.Fprintf(&b, ": %s", res.Assessment)
			}
			if res.RequestCode != "" {
				if res.RequestExisting {
					fmt.Fprintf(&b, "\nWaiting on existing request %s for a person to decide.", res.RequestCode)
				} else {
					fmt.Fprintf(&b, "\nFiled request %s for a person to decide.", res.RequestCode)
				}
			}
			return b.String()
		}
		var actions []string
		if res.Disarmed {
			actions = append(actions, "disarmed")
		}
		if res.StoppedBabysit {
			actions = append(actions, "stopped babysitting")
		}
		if res.CancelledAudits > 0 {
			actions = append(actions, fmt.Sprintf("cancelled %d audit%s", res.CancelledAudits, pluralS(res.CancelledAudits)))
		}
		if res.CancelledRuns > 0 {
			actions = append(actions, fmt.Sprintf("cancelled %d review run%s", res.CancelledRuns, pluralS(res.CancelledRuns)))
		}
		if res.Commented {
			actions = append(actions, "commented")
		}
		suffix := ""
		if len(actions) > 0 {
			suffix = " (" + strings.Join(actions, ", ") + ")"
		}
		line := fmt.Sprintf("Closed %s#%d%s.", d.Repo, d.Number, suffix)
		if res.AssessorModel != "" && res.Assessment != "" {
			line += fmt.Sprintf("\nAssessor (%s): %s", res.AssessorModel, res.Assessment)
		}
		return line
	})
}
