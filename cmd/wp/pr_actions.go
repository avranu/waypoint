package main

import (
	"fmt"
	"strings"
)

var prReadyCmd = &command{
	name: "ready", aliases: []string{"undraft"}, args: "[N]",
	summary: "mark a draft pull request ready for review/merge",
	about: `Drops draft/WIP status from a pull request (default: this branch's) on the
forge and in Waypoint (WP-2987). People and competent project-editor agents
(>= sonnet 5.5 medium) may mark any approved draft pull request ready.`,
	examples: []string{"wp pr ready 937", "wp pr undraft 937"},
	run:      func(c *cli, args []string) error { return cmdPRDraftToggle(c, args, false) },
}

var prDraftCmd = &command{
	name: "draft", args: "[N]",
	summary: "mark an open pull request as a draft",
	about: `Marks an open pull request (default: this branch's) as a draft on the forge
and in Waypoint (WP-2987). People and competent project-editor agents
(>= sonnet 5.5 medium) may mark any approved open pull request as draft.`,
	examples: []string{"wp pr draft 937"},
	run:      func(c *cli, args []string) error { return cmdPRDraftToggle(c, args, true) },
}

func cmdPRDraftToggle(c *cli, args []string, draft bool) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	repo := fs.String("repo", "", "the `REPO` (owner/name) of N, if the number is ambiguous")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return c.usage("takes at most one pull request number N")
	}
	d, _, err := c.loadPR(sf, pos, *repo)
	if err != nil {
		return err
	}
	endpoint := "ready"
	verb := "Marked %s#%d ready for review."
	if draft {
		endpoint = "draft"
		verb = "Marked %s#%d as draft."
	}
	raw, err := c.call("POST", fmt.Sprintf("/api/v1/pulls/%d/%s", d.ID, endpoint), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string { return fmt.Sprintf(verb, d.Repo, d.Number) })
}

var prLabelCmd = &command{
	name: "label", aliases: []string{"labels"}, args: "[N] [--add LABEL]... [--remove LABEL]...",
	summary: "add or remove labels on a pull request",
	about: `Adds and/or removes labels on a pull request (default: this branch's) on the
forge and in Waypoint (WP-2987). People and competent project-editor agents
(>= sonnet 5.5 medium) may change labels on any approved open or draft pull
request. Pass comma-separated names or repeat --add / --remove.`,
	examples: []string{
		"wp pr label 948 --add ci-urgent",
		"wp pr label 948 --add priority,backend --remove wip",
	},
	run: cmdPRLabel,
}

func cmdPRLabel(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	repo := fs.String("repo", "", "the `REPO` (owner/name) of N, if the number is ambiguous")
	var addFlag, removeFlag multiFlag
	fs.Var(&addFlag, "add", "label `NAME` to add (comma-separated or repeatable)")
	fs.Var(&removeFlag, "remove", "label `NAME` to remove (comma-separated or repeatable)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return c.usage("label takes at most one pull request number N")
	}
	split := func(vals []string) []string {
		var out []string
		for _, v := range vals {
			for _, part := range strings.Split(v, ",") {
				if part = strings.TrimSpace(part); part != "" {
					out = append(out, part)
				}
			}
		}
		return out
	}
	add := split(addFlag)
	remove := split(removeFlag)
	if len(add) == 0 && len(remove) == 0 {
		return c.usage("give at least one --add or --remove label")
	}
	d, _, err := c.loadPR(sf, pos, *repo)
	if err != nil {
		return err
	}
	raw, err := c.call("POST", fmt.Sprintf("/api/v1/pulls/%d/labels", d.ID), map[string]any{
		"add":    add,
		"remove": remove,
	})
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var parts []string
		if len(add) > 0 {
			parts = append(parts, "+"+strings.Join(add, ", +"))
		}
		if len(remove) > 0 {
			parts = append(parts, "-"+strings.Join(remove, ", -"))
		}
		return fmt.Sprintf("Updated labels on %s#%d (%s).", d.Repo, d.Number, strings.Join(parts, "; "))
	})
}
