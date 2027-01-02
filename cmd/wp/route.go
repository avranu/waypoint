package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core"
)

var routeCmd = &command{
	name:    "route",
	group:   "Code and CI",
	args:    "ROLE [FLAGS]",
	summary: "list the models that may take a role's work now, best first",
	about: `Asks the Waypoint server which models may take work of a role (scout, worker,
reasoning, background, or any custom role in the selection policy) right now,
best first. The server orders them by how much room their quota pool has, and
leaves out those held back by your autopilot limits, the quota guard or a
recent usage limit. It never tells you a quota figure: use the first candidate,
or the next if it can't be started.

--surface says where it is launched from: cli (the default) or t3. --confined
keeps only models whose CLI can run confined. --parent-model prefers families
other than the model's family for a second opinion (falling back to it if no
other eligible family is available); --exclude-family names the family to
softly avoid instead. --count caps the returned list; --distinct-families keeps
at most one candidate per distinct model family (never padding with duplicates).
--explain prints each candidate's non-quota routing fields (driver, model,
effort, pool, family, gateway bar).

The project (for its autopilot limits) is -p/--project, else the git repo
here when a project has it. Nothing here needs one.

wp route policy shows the selection policy, and for an admin changes it.`,
	examples: []string{
		"wp route scout --confined",
		"wp route worker --surface t3 --parent-model t3/antigravity/gemini-4-neon --json",
		"wp route worker --count 3 --distinct-families --explain",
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
	count := fs.Int("count", 0, "return at most `N` candidates (0 = all)")
	distinctFamilies := fs.Bool("distinct-families", false, "return at most one candidate per distinct model family")
	explain := fs.Bool("explain", false, "print non-quota routing details for each candidate")
	project := fs.String("project", "", "the project whose limits apply, a `KEY`")
	short(fs, "p", "project")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("give one role (e.g. scout, worker, reasoning, background, or a configured custom role)")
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
	if *count != 0 {
		q.Set("count", strconv.Itoa(*count))
	}
	if *distinctFamilies {
		q.Set("distinct_families", "true")
	}
	explicitProject := strings.TrimSpace(*project)
	var implicitProject, repo string
	if explicitProject == "" {
		implicitProject, repo = c.scoutRouteLocalScope()
	}
	raw, err := c.callModelSelectResolve(context.Background(), q, explicitProject, implicitProject, repo)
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
		if *explain {
			fmt.Fprintf(&b, "role=%s surface=%s candidates=%d\n", out.Role, out.Surface, len(out.Candidates))
		}
		for i, m := range out.Candidates {
			if i > 0 {
				b.WriteString("\n")
			}
			b.WriteString(formatRouteCandidate(i, m, *explain))
		}
		return b.String()
	})
}

func formatRouteCandidate(i int, m core.ModelSelectCandidate, explain bool) string {
	pool := m.Pool
	if pool == "" {
		pool = "unmetered"
	}
	var b strings.Builder
	if explain {
		fmt.Fprintf(&b, "%d. cli=%s model=%s", i+1, m.CLI, m.Model)
		if m.ProviderInstanceID != "" && m.ProviderInstanceID != m.CLI {
			fmt.Fprintf(&b, " provider=%s", m.ProviderInstanceID)
		}
		if m.Effort != "" {
			fmt.Fprintf(&b, " effort=%s", m.Effort)
		}
		fmt.Fprintf(&b, " pool=%s family=%s", pool, m.Family)
		if m.GatewayWeakest != "" {
			fmt.Fprintf(&b, " gateway_weakest=%s", m.GatewayWeakest)
		}
		if m.GatewayPaid != "" {
			fmt.Fprintf(&b, " gateway_paid=%s", m.GatewayPaid)
		}
		return b.String()
	}
	fmt.Fprintf(&b, "%s/%s", m.CLI, m.Model)
	if m.Effort != "" {
		fmt.Fprintf(&b, " [%s]", m.Effort)
	}
	fmt.Fprintf(&b, " (%s, %s)", pool, m.Family)
	if m.GatewayWeakest != "" {
		fmt.Fprintf(&b, " weakest=%s", m.GatewayWeakest)
	}
	return b.String()
}

// callModelSelectResolve queries /api/v1/model-select/resolve with either an
// explicit project reference or the local scope (WAYPOINT_PROJECT, git repo, or
// default project). The server resolves project keys, names, and attached repo
// references on ?project=; when an implicit project ref returns 404, retry
// unscoped so stale env/config defaults fall back to the caller's own quota.
func (c *cli) callModelSelectResolve(ctx context.Context, q url.Values, explicitProject, implicitProject, repo string) ([]byte, error) {
	project := strings.TrimSpace(explicitProject)
	implicit := false
	if project == "" {
		project = strings.TrimSpace(implicitProject)
		implicit = project != ""
	}
	if project != "" {
		q.Set("project", project)
	} else if repo != "" {
		q.Set("repo", repo)
	}
	raw, err := c.callCtx(ctx, "GET", "/api/v1/model-select/resolve?"+q.Encode(), nil)
	if err != nil && implicit {
		var ae *apiError
		if errors.As(err, &ae) && ae.status == http.StatusNotFound {
			q.Del("project")
			raw, err = c.callCtx(ctx, "GET", "/api/v1/model-select/resolve?"+q.Encode(), nil)
		}
	}
	return raw, err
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
	builtins := []string{"scout", "worker", "reasoning", "background"}
	order := make([]string, 0, len(p.Roles))
	for _, r := range builtins {
		if _, ok := p.Roles[r]; ok {
			order = append(order, r)
		}
	}
	var custom []string
	for r := range p.Roles {
		if !slices.Contains(builtins, r) {
			custom = append(custom, r)
		}
	}
	slices.Sort(custom)
	order = append(order, custom...)
	for _, role := range order {
		cfg := p.Roles[role]
		fmt.Fprintf(&b, "\n%s:", role)
		var meta []string
		if cfg.Purpose != "" {
			meta = append(meta, "purpose="+cfg.Purpose)
		}
		if cfg.Weakest != "" {
			meta = append(meta, "weakest="+cfg.Weakest)
		}
		if cfg.Effort != "" {
			meta = append(meta, "effort="+cfg.Effort)
		}
		if cfg.GatewayPaid != "" {
			meta = append(meta, "gateway_paid="+cfg.GatewayPaid)
		}
		if cfg.PreferUnmetered {
			meta = append(meta, "prefer_unmetered")
		}
		if len(meta) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(meta, ", "))
		}
		b.WriteString("\n")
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
			if m.GatewayWeakest != "" {
				fmt.Fprintf(&b, " weakest=%s", m.GatewayWeakest)
			}
			if m.GatewayPaid != "" {
				fmt.Fprintf(&b, " paid=%s", m.GatewayPaid)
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
