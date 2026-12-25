package main

import (
	"flag"
	"fmt"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func cmdRunnerEscalation(c *cli, args []string) error {
	fs := c.flags()
	target := fs.String("target", "", "`CLI/MODEL`: target runner CLI and model (e.g. antigravity/gemini-4-neon-high)")
	effort := fs.String("effort", "", "`LEVEL`: target effort (low, medium, high, xhigh, max, or none to clear)")
	until := fs.String("until", "", "`RFC3339`: optional UTC expiry timestamp (or none to clear)")
	on := fs.Bool("on", false, "enable escalation using the given or saved target")
	off := fs.Bool("off", false, "disable escalation while keeping the saved target")
	reset := fs.Bool("reset", false, "clear saved escalation settings back to default (off)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected arguments: %s", strings.Join(pos, " "))
	}
	seen := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { seen[f.Name] = true })
	if *on && *off {
		return c.usage("--on and --off can't be combined")
	}
	if *reset && (seen["target"] || seen["effort"] || seen["until"] || *on || *off) {
		return c.usage("--reset can't be combined with other flags")
	}

	writing := seen["target"] || seen["effort"] || seen["until"] || *on || *off || *reset
	var raw []byte
	if !writing {
		raw, err = c.call("GET", "/api/v1/admin/job-escalation", nil)
	} else {
		body := map[string]any{}
		if *reset {
			body["reset"] = true
		} else {
			if seen["target"] {
				t := strings.TrimSpace(*target)
				if t == "" {
					return c.usage("--target can't be blank (use --reset to clear)")
				}
				body["target"] = t
				if !*off {
					body["enabled"] = true
				}
			}
			if seen["effort"] {
				eff := strings.TrimSpace(*effort)
				if strings.EqualFold(eff, "none") || strings.EqualFold(eff, "default") {
					eff = ""
				}
				body["effort"] = eff
			}
			if seen["until"] {
				body["until"] = strings.TrimSpace(*until)
			}
			if *on {
				body["enabled"] = true
			}
			if *off {
				body["enabled"] = false
			}
		}
		raw, err = c.call("PUT", "/api/v1/admin/job-escalation", body)
	}
	if err != nil {
		return err
	}
	var out core.JobEscalationSettings
	if err := jsonInto(raw, &out); err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var b strings.Builder
		state := "off (default)"
		switch {
		case out.Active:
			state = "active"
		case out.Expired:
			state = "expired"
		case out.Source == "settings":
			state = "disabled"
		}
		fmt.Fprintf(&b, "Complex job escalation (%s):\n", state)
		if out.CLI != "" && out.Model != "" {
			fmt.Fprintf(&b, "  target: %s/%s\n", out.CLI, out.Model)
		} else {
			fmt.Fprintf(&b, "  target: none\n")
		}
		if out.Effort != "" {
			fmt.Fprintf(&b, "  effort: %s\n", out.Effort)
		}
		if out.Until != nil {
			fmt.Fprintf(&b, "  until:  %s\n", out.Until.UTC().Format(time.RFC3339))
		}
		return strings.TrimRight(b.String(), "\n")
	})
}
