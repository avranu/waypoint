package main

import (
	"fmt"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/prchurn"
	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

var prOverlapsCmd = &command{
	name: "overlaps", aliases: []string{"overlap"}, args: "[N | check [N] | dismiss ID... -m NOTE]",
	summary: "list, check, or dismiss proactive PR overlap reconciliations",
	about: `Inspects or manages proactive PR overlap records for a pull request (default:
this branch's) (WP-2565).

Subcommands:
  wp pr overlaps [N]                  list recorded overlaps for PR N
  wp pr overlaps check [N]            trigger an immediate overlap check for PR N
  wp pr overlaps dismiss ID... -m WHY dismiss overlap hold(s)

A person can dismiss any active hold. An agent can clear a routine one itself:
a Stage-1 (assess) hold with no hunk conflict and no open request, giving -m.
Waypoint compares both diffs again first and records who cleared it and why.
Everything else is for a person: ask with wp request ask.`,
	examples: []string{
		"wp pr overlaps 12",
		"wp pr overlaps check 12",
		`wp pr overlaps dismiss 42 -m "manually stacked and verified"`,
	},
	subs: []*command{
		{
			name: "check", args: "[N]", summary: "run an immediate PR overlap check",
			examples: []string{"wp pr overlaps check 12"},
			run:      cmdPROverlapsCheck,
		},
		{
			name: "dismiss", args: "ID... [-m NOTE]", summary: "dismiss PR overlap hold(s); agents only routine ones, with -m",
			examples: []string{`wp pr overlaps dismiss 42 -m "manually stacked and verified"`},
			run:      cmdPROverlapsDismiss,
		},
	},
	run: cmdPROverlapsList,
}

func cmdPROverlapsList(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	repo := fs.String("repo", "", "the `REPO` (owner/name) of N, if the number is ambiguous")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	return c.eachPR(sf, pos, *repo, true, func(d *prDetail, _ []byte) error {
		raw, err := c.call("GET", fmt.Sprintf("/api/v1/pulls/%d/overlaps", d.ID), nil)
		if err != nil {
			return err
		}
		var list []*proverlap.Record
		if err := jsonInto(raw, &list); err != nil {
			return err
		}
		return c.emit(raw, func() string { return formatPROverlaps(d, list) })
	})
}

func cmdPROverlapsCheck(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	repo := fs.String("repo", "", "the `REPO` (owner/name) of N, if the number is ambiguous")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	return c.eachPR(sf, pos, *repo, true, func(d *prDetail, _ []byte) error {
		raw, err := c.call("POST", fmt.Sprintf("/api/v1/pulls/%d/overlaps/check", d.ID), nil)
		if err != nil {
			return err
		}
		var list []*proverlap.Record
		if err := jsonInto(raw, &list); err != nil {
			return err
		}
		return c.emit(raw, func() string { return formatPROverlaps(d, list) })
	})
}

func cmdPROverlapsDismiss(c *cli, args []string) error {
	fs := c.flags()
	note := fs.String("message", "", "why the overlap hold is being dismissed (`TEXT`)")
	short(fs, "m", "message")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return c.usage("give one or more overlap IDs (see `wp pr overlaps [N]`)")
	}
	ids := listArgs(pos)
	for _, s := range ids {
		n, perr := strconv.ParseInt(strings.TrimPrefix(s, "#"), 10, 64)
		if perr != nil || n <= 0 {
			return c.usage("overlap ID %q must be a positive integer", s)
		}
	}
	return c.each(ids, false, func(s string) error {
		id := strings.TrimPrefix(s, "#")
		raw, err := c.call("POST", "/api/v1/pr-overlaps/"+id+"/dismiss", map[string]string{
			"note": strings.TrimSpace(*note),
		})
		if err != nil {
			return err
		}
		return c.emit(raw, func() string { return fmt.Sprintf("Dismissed PR overlap #%s.", id) })
	})
}

func formatPROverlaps(d *prDetail, list []*proverlap.Record) string {
	if len(list) == 0 {
		return fmt.Sprintf("No PR overlaps recorded for %s#%d.", d.Repo, d.Number)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "PR overlaps for %s#%d:\n", d.Repo, d.Number)
	for _, r := range list {
		other := r.HighPRNumber
		if other == d.Number {
			other = r.LowPRNumber
		}
		otherStr := fmt.Sprintf("#%d", other)
		if other == 0 {
			otherStr = fmt.Sprintf("pr:%d/%d", r.LowPRID, r.HighPRID)
		}
		line := fmt.Sprintf("  #%d  with %s  [%s/%s]  severity=%s",
			r.ID, otherStr, prchurn.CleanText(r.Status), prchurn.CleanText(r.Stage), prchurn.CleanText(r.Severity))
		if r.Action != "" {
			line += "  action=" + prchurn.CleanText(r.Action)
		}
		if r.RequestID != 0 {
			line += fmt.Sprintf("  request=R-%d", r.RequestID)
		}
		b.WriteString(line + "\n")
		if note := strings.TrimSpace(prchurn.CleanText(strings.Join(strings.Fields(r.OutcomeNote), " "))); note != "" {
			fmt.Fprintf(&b, "      note: %s\n", note)
		}
		switch {
		case r.Status == proverlap.StatusNeedsPerson:
			fmt.Fprintf(&b, "      clear hold (a person): wp pr overlaps dismiss %d -m \"reason\"\n", r.ID)
		case proverlap.IsActive(r.Status) && r.Stage == proverlap.StageAssess && r.RequestID == 0 && len(r.ConflictFiles) == 0:
			fmt.Fprintf(&b, "      clear hold (a person or an agent): wp pr overlaps dismiss %d -m \"reason\"\n", r.ID)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
