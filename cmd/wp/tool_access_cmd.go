package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"text/tabwriter"

	"git.jmann.me/claude/waypoint/internal/core/toolaccess"
)

const toolAccessPath = "/api/v1/me/tool-access"

// toolAccessCmd is filled in by init: the guard, which its commands reach
// through the hooks, looks it up.
var toolAccessCmd = &command{
	name: "tool-access", group: "Hooks", args: "[SUBCOMMAND]",
	summary: "which models may use which tools (ssh, sudo, MCP servers…)",
	about: `Shows and changes which models may use which tools, in every session with
Waypoint's hooks: ones you start and ones Waypoint does. A model's level for a
tool is any, never, or the lowest reasoning effort that may use it. Agents can
look but not change it. The same settings are in Waypoint under Settings →
Tool access.`,
	examples: []string{
		"wp tool-access",
		"wp tool-access set ssh opus high",
		"wp tool-access set ssh deepseek never",
		"wp tool-access check claude-opus-5-6 --effort medium",
		"wp tool-access add Terraform terraform tofu",
	},
}

func init() {
	toolAccessCmd.run = cmdToolAccessShow
	toolAccessCmd.subs = []*command{
		{name: "show", args: "[TOOL]", summary: "show each tool's models and levels", examples: []string{"wp tool-access show ssh"}, run: cmdToolAccessShow},
		{name: "check", args: "MODEL [--effort LEVEL]", summary: "show what one model may use", examples: []string{"wp tool-access check gemini-4-neon-high"}, run: cmdToolAccessCheck},
		{name: "set", args: "TOOL MODEL any|low|medium|high|xhigh|max|never", summary: "set a model's level for a tool (other: every other model)",
			about:    "`wp tool-access set ssh autopilot on|off` says whether these levels decide about SSH in unattended sessions too; off, those never use it.",
			examples: []string{"wp tool-access set ssh neon medium", "wp tool-access set web other any", "wp tool-access set ssh autopilot off"}, run: cmdToolAccessSet},
		{name: "reset", args: "TOOL [MODEL]", summary: "go back to Waypoint's defaults for a tool, or for one model", examples: []string{"wp tool-access reset ssh haiku"}, run: cmdToolAccessReset},
		{name: "add", args: "NAME COMMAND|TOOL...", summary: "limit a tool of your own: shell commands, or an agent's tool names",
			examples: []string{`wp tool-access add "AWS storage" "aws s3" s3cmd`, `wp tool-access add GitHub gh 'mcp__github__*'`}, run: cmdToolAccessAdd},
		{name: "rm", args: "TOOL", summary: "remove a tool you added", examples: []string{"wp tool-access rm terraform"}, run: cmdToolAccessRm},
	}
}

func cmdToolAccessShow(c *cli, args []string) error {
	pos, err := c.parse(c.flags(), args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return c.usage("name one tool, or none for all")
	}
	raw, err := c.call("GET", toolAccessPath, nil)
	if err != nil {
		return err
	}
	return c.emitToolAccess(raw, strings.ToLower(strings.Join(pos, "")))
}

// emitToolAccess prints the tools, or only the one called only, and keeps this
// machine's local policy copy in sync (restoring it if it was damaged).
func (c *cli) emitToolAccess(raw []byte, only string) error {
	var v toolaccess.View
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	_ = c.syncToolPolicy(v)
	found := only == ""
	for _, t := range v.Tools {
		found = found || t.ID == only
	}
	if !found {
		return c.usage("no tool %q: wp tool-access lists them", only)
	}
	return c.emit(raw, func() string {
		var b strings.Builder
		for _, t := range v.Tools {
			if only == "" || t.ID == only {
				toolAccessText(&b, t)
			}
		}
		return strings.TrimRight(b.String(), "\n")
	})
}

func toolAccessText(b *strings.Builder, t toolaccess.ToolView) {
	fmt.Fprintf(b, "%s: %s (%s)\n", t.ID, t.Label, t.Covers)
	limited := false
	for _, r := range t.Rows {
		limited = limited || r.Level != toolaccess.Any
	}
	if !limited {
		b.WriteString("  any model\n\n")
		return
	}
	w := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	for _, r := range t.Rows {
		note := ""
		if r.Changed {
			note = "yours"
		}
		_, _ = fmt.Fprintf(w, "  %s\t%s\t%s\n", r.Label, levelText(r.Level), note)
	}
	_ = w.Flush()
	if t.Unattended {
		if t.Autopilot {
			b.WriteString("  Unattended sessions: the same levels\n")
		} else {
			b.WriteString("  Unattended sessions: never\n")
		}
	}
	b.WriteString("\n")
}

func levelText(l toolaccess.Level) string {
	switch l {
	case toolaccess.Any, toolaccess.Never:
		return string(l)
	}
	return string(l) + " or higher"
}

func cmdToolAccessCheck(c *cli, args []string) error {
	fs := c.flags()
	effort := fs.String("effort", "", "its reasoning effort `LEVEL` (default: the one in its name)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("name one model")
	}
	q := url.Values{"model": {pos[0]}}
	setIf(q, "effort", *effort)
	raw, err := c.call("GET", toolAccessPath+"/check?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var checks []toolaccess.Check
		if json.Unmarshal(raw, &checks) != nil {
			return string(raw)
		}
		var b strings.Builder
		w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		for _, d := range checks {
			verdict := "yes"
			if !d.Allowed {
				verdict = "no"
			}
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s: %s\n", d.Tool, verdict, d.KeyLabel, levelText(d.Level))
		}
		_ = w.Flush()
		return strings.TrimRight(b.String(), "\n")
	})
}

func (c *cli) changeToolAccess(in toolaccess.Change, show string) error {
	if inAgentShell(c) {
		return errors.New("tool access can only be changed directly by a person in their own terminal, not from an agent shell")
	}
	raw, err := c.call("PATCH", toolAccessPath, in)
	if err != nil {
		return err
	}
	return c.emitToolAccess(raw, show)
}

func cmdToolAccessSet(c *cli, args []string) error {
	pos, err := c.parse(c.flags(), args)
	if err != nil {
		return err
	}
	if len(pos) < 3 {
		return c.usage("name a tool, a model and a level")
	}
	tool, model, value := strings.ToLower(pos[0]), strings.Join(pos[1:len(pos)-1], " "), strings.ToLower(pos[len(pos)-1])
	if strings.EqualFold(model, "autopilot") {
		if value != "on" && value != "off" {
			return c.usage("autopilot is on or off")
		}
		on := value == "on"
		return c.changeToolAccess(toolaccess.Change{Tool: tool, Autopilot: &on}, tool)
	}
	level := toolaccess.Level(value)
	return c.changeToolAccess(toolaccess.Change{Tool: tool, Model: model, Level: &level}, tool)
}

func cmdToolAccessReset(c *cli, args []string) error {
	pos, err := c.parse(c.flags(), args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return c.usage("name a tool")
	}
	tool := strings.ToLower(pos[0])
	if len(pos) == 1 {
		return c.changeToolAccess(toolaccess.Change{Tool: tool, Reset: true}, tool)
	}
	return c.changeToolAccess(toolaccess.Change{Tool: tool, Model: strings.Join(pos[1:], " ")}, tool)
}

func cmdToolAccessAdd(c *cli, args []string) error {
	pos, err := c.parse(c.flags(), args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return c.usage("name the tool, then the commands or tool names it covers")
	}
	return c.changeToolAccess(toolaccess.Change{Tool: pos[0], Add: pos[1:]}, "")
}

func cmdToolAccessRm(c *cli, args []string) error {
	pos, err := c.parse(c.flags(), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("name one tool")
	}
	return c.changeToolAccess(toolaccess.Change{Tool: strings.ToLower(pos[0]), Remove: true}, "")
}
