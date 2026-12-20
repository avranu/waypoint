package main

import (
	"fmt"
	"strings"
)

var prSupersedeCmd = &command{
	name: "supersede", args: "[N] --by M... [--keep-open] [-m NOTE] | [N] --off",
	summary: "mark a pull request replaced by others: disarm, stop babysitting, pause bots, and close",
	about: `Marks a pull request (default: this branch's) as superseded by one or more
replacement pull requests M... (WP-2157). Waypoint immediately disarms
auto-merge, leaves the merge queue, stops babysitting (cancelling any active
round), cancels queued/running PR audits and review runs, skips future bot
runs, posts a comment naming the replacements, and closes the pull request on
the forge unless --keep-open is set. Always use this command when replacing a
PR — never post a raw "Closing as superseded" comment separately from closing.

M is a number in the same repo, or owner/repo#M in another repo on the same
forge; pass comma-separated values or repeat --by. A person may clear the
superseded state with --off.

An agent (or anything run in an agent's shell, session or automation)
supersedes only a pull request Waypoint opened for an agent, one whose
description names a coding agent under a forge login agents also write as,
or one an agent or bot account opened, replaced by one in its own repo.
Outside, fork and mirror pull requests and those under a login only its
person writes as are a person's to supersede; the refusal says which.`,
	examples: []string{
		"wp pr supersede 667 --by 682,683,684",
		`wp pr supersede 667 --by 682 --by 683 -m "split into smaller PRs"`,
		"wp pr supersede 667 --by 682 --keep-open",
		"wp pr supersede 667 --off",
	},
	run: cmdPRSupersede,
}

type prSupersedeRef struct {
	Repo   string `json:"repo,omitempty"`
	Number int    `json:"number"`
}

func cmdPRSupersede(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	repo := fs.String("repo", "", "the `REPO` (owner/name) of N, if the number is ambiguous")
	var by multiFlag
	fs.Var(&by, "by", "replacement pull request `M` (number, comma-separated, or owner/repo#M; repeatable)")
	keepOpen := fs.Bool("keep-open", false, "leave the pull request open on the forge (still disarmed, paused and stopped)")
	note := fs.String("message", "", "optional `NOTE` explaining the split or replacement")
	short(fs, "m", "message")
	off := fs.Bool("off", false, "clear the superseded state (people only)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return c.usage("supersede takes at most one pull request number N; name replacements with --by")
	}
	if *off {
		if len(by) > 0 || *keepOpen || *note != "" {
			return c.usage("--off cannot be combined with --by, --keep-open, or -m")
		}
		d, _, err := c.loadPR(sf, pos, *repo)
		if err != nil {
			return err
		}
		raw, err := c.call("DELETE", fmt.Sprintf("/api/v1/pulls/%d/supersede", d.ID), nil)
		if err != nil {
			return err
		}
		return c.emit(raw, func() string {
			return fmt.Sprintf("Cleared superseded state on %s#%d.", d.Repo, d.Number)
		})
	}
	var targets []prSupersedeRef
	var names []string
	for _, entry := range by {
		for _, part := range strings.Split(entry, ",") {
			if part = strings.TrimSpace(part); part == "" {
				continue
			}
			r, err := parsePRRef(part)
			if err != nil {
				return c.usage("%v", err)
			}
			targets = append(targets, prSupersedeRef{Repo: r.repo, Number: r.number})
			names = append(names, r.String())
		}
	}
	if len(targets) == 0 {
		return c.usage("name at least one replacement pull request with --by (e.g. wp pr supersede 667 --by 682,683)")
	}
	d, _, err := c.loadPR(sf, pos, *repo)
	if err != nil {
		return err
	}
	body := map[string]any{
		"by":        targets,
		"keep_open": *keepOpen,
		"note":      *note,
	}
	raw, err := c.call("POST", fmt.Sprintf("/api/v1/pulls/%d/supersede", d.ID), body)
	if err != nil {
		return err
	}
	var res struct {
		PR              *prDetail `json:"pr"`
		Disarmed        bool      `json:"disarmed"`
		StoppedBabysit  bool      `json:"stopped_babysit"`
		CancelledAudits int       `json:"cancelled_audits"`
		CancelledRuns   int       `json:"cancelled_runs"`
		Commented       bool      `json:"commented"`
		Closed          bool      `json:"closed"`
		Warning         string    `json:"warning"`
	}
	if err := jsonInto(raw, &res); err != nil {
		return err
	}
	if res.Warning != "" && !c.asJSON {
		c.println("Warning: " + res.Warning)
	}
	return c.emit(raw, func() string {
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
		if res.Closed {
			actions = append(actions, "closed")
		} else if *keepOpen {
			actions = append(actions, "kept open")
		}
		suffix := ""
		if len(actions) > 0 {
			suffix = " (" + strings.Join(actions, ", ") + ")"
		}
		return fmt.Sprintf("Superseded %s#%d by %s%s.", d.Repo, d.Number, strings.Join(names, ", "), suffix)
	})
}

func (d *prDetail) supersededText() string {
	if d.SupersededAt == "" {
		return ""
	}
	var refs []string
	for _, r := range d.SupersededBy {
		if strings.EqualFold(r.Repo, d.Repo) || r.Repo == "" {
			refs = append(refs, fmt.Sprintf("#%d", r.Number))
		} else {
			refs = append(refs, fmt.Sprintf("%s#%d", r.Repo, r.Number))
		}
	}
	by := "another pull request"
	if len(refs) > 0 {
		by = strings.Join(refs, ", ")
	}
	line := "Superseded by " + by
	if d.SupersededNote != "" {
		line += ": " + d.SupersededNote
	}
	return line + "\n"
}
