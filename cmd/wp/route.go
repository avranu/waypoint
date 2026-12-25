package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core"
)

var routeCmd = &command{
	name:    "route",
	group:   "Code and CI",
	args:    "ROLE [FLAGS]",
	summary: "list the models that may take a role's work now, best first",
	about: `Asks the Waypoint server which models may take work of a role (scout, worker,
reasoning or background) right now, best first. The server orders them by how
much room their quota pool has, and leaves out those held back by your
autopilot limits, the quota guard or a recent usage limit. It never tells you
a quota figure: use the first candidate, or the next if it can't be started.

--surface says where it is launched from: cli (the default) or t3. --confined
keeps only models whose CLI can run confined. --parent-model prefers families
other than the model's family for a second opinion (falling back to it if no
other eligible family is available); --exclude-family names the family to
softly avoid instead.

The project (for its autopilot limits) is -p/--project, else the git repo
here when a project has it. Nothing here needs one.

wp route policy shows the selection policy, and for an admin changes it.`,
	examples: []string{
		"wp route scout --confined",
		"wp route worker --surface t3 --parent-model t3/antigravity/gemini-4-neon --json",
		"wp route policy",
		"wp route policy --file policy.json",
		"wp route policy --reset",
	},
	run:  cmdRoute,
	subs: []*command{routePolicyCmd},
}

var routePolicyCmd = &command{
	name:    "policy",
	args:    "[--file PATH | --reset]",
	summary: "show or change the model selection policy (admin)",
	about: `Without flags, prints the policy. --file PATH (or - for stdin) saves the JSON
in it as the policy: what a read printed can be edited and sent back. --reset
goes back to the default. Changing it takes an admin who is a person.`,
	examples: []string{"wp route policy", "wp route policy --json > policy.json", "wp route policy --file policy.json", "wp route policy --reset"},
	run:      cmdRoutePolicy,
}

func cmdRoute(c *cli, args []string) error {
	fs := c.flags()
	surface := fs.String("surface", "cli", "where it is launched from: `cli` or t3")
	confined := fs.Bool("confined", false, "only models whose CLI can run confined")
	parent := fs.String("parent-model", "", "prefer families other than this `MODEL`'s family")
	exclude := fs.String("exclude-family", "", "prefer families other than this model `FAMILY`")
	project := fs.String("project", "", "the project whose limits apply, a `KEY`")
	short(fs, "p", "project")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("give one role: scout, worker, reasoning or background")
	}
	q := url.Values{"role": {pos[0]}, "surface": {*surface}}
	if *confined {
		q.Set("confined", "true")
	}
	if *parent != "" {
		q.Set("parent_model", *parent)
	}
	if *exclude != "" {
		q.Set("exclude_family", *exclude)
	}
	key := strings.TrimSpace(*project)
	if key == "" {
		// A repo no project has still routes, by the person's own quota.
		if sc, err := c.implicitScope(); err == nil {
			if k, err := sc.home(); err == nil {
				key = k
			}
		}
	}
	if key != "" {
		q.Set("project", key)
	}
	raw, err := c.call("GET", "/api/v1/model-select/resolve?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	var out core.ModelSelectResult
	if err := jsonInto(raw, &out); err != nil {
		return err
	}
	return c.emit(raw, func() string {
		if len(out.Candidates) == 0 {
			return "(no eligible candidates)"
		}
		var b strings.Builder
		for i, m := range out.Candidates {
			if i > 0 {
				b.WriteString("\n")
			}
			fmt.Fprintf(&b, "%s/%s", m.CLI, m.Model)
			if m.Effort != "" {
				fmt.Fprintf(&b, " [%s]", m.Effort)
			}
			pool := m.Pool
			if pool == "" {
				pool = "unmetered"
			}
			fmt.Fprintf(&b, " (%s, %s)", pool, m.Family)
		}
		return b.String()
	})
}

func cmdRoutePolicy(c *cli, args []string) error {
	fs := c.flags()
	file := fs.String("file", "", "save the policy in this JSON `PATH` (- for stdin)")
	reset := fs.Bool("reset", false, "go back to the default policy")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected arguments: %s", strings.Join(pos, " "))
	}
	if *reset && *file != "" {
		return c.usage("give one of --file or --reset")
	}
	var raw []byte
	switch {
	case *reset:
		raw, err = c.call("PUT", "/api/v1/admin/model-select/policy", map[string]any{"reset": true})
	case *file != "":
		body, rerr := readBody(*file)
		if rerr != nil {
			return rerr
		}
		var in json.RawMessage
		if err := json.Unmarshal([]byte(body), &in); err != nil {
			return c.usage("%s is not JSON: %v", *file, err)
		}
		raw, err = c.call("PUT", "/api/v1/admin/model-select/policy", in)
	default:
		raw, err = c.call("GET", "/api/v1/admin/model-select/policy", nil)
	}
	if err != nil {
		return err
	}
	var out core.ModelSelectPolicy
	if err := jsonInto(raw, &out); err != nil {
		return err
	}
	return c.emit(raw, func() string { return routePolicyText(out) })
}

func routePolicyText(p core.ModelSelectPolicy) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Model selection policy (version %d)\n", p.Version)
	for _, role := range []string{"scout", "worker", "reasoning", "background"} {
		cfg, ok := p.Roles[role]
		if !ok {
			continue
		}
		fmt.Fprintf(&b, "\n%s:\n", role)
		if len(cfg.Candidates) == 0 {
			b.WriteString("  (none)\n")
		}
		for _, m := range cfg.Candidates {
			fmt.Fprintf(&b, "  %s/%s", m.CLI, m.Model)
			if m.Effort != "" {
				fmt.Fprintf(&b, " [%s]", m.Effort)
			}
			if len(m.Surfaces) > 0 {
				fmt.Fprintf(&b, " on %s", strings.Join(m.Surfaces, ","))
			}
			b.WriteString("\n")
		}
	}
	if len(p.Exclusions) > 0 {
		b.WriteString("\nnever picked:\n")
		for _, e := range p.Exclusions {
			fmt.Fprintf(&b, "  %s  %s\n", e.Pattern, e.Reason)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
