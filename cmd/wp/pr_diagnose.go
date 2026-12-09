package main

import (
	"fmt"
	"strings"
)

var prDiagnoseCmd = &command{
	name: "diagnose", args: "[N] --verdict rearchitect|simplify|narrow|defer|proceed (-m TEXT | -f FILE)",
	summary: "record an architectural diagnosis verdict to lift a PR churn hold",
	about: `Records an architectural diagnosis verdict for a pull request (default: this
branch's) that tripped deterministic review-churn detection (WP-2232, WP-ADR170).
Recording a diagnosis clears the CHURN HOLD banner and unlocks wp ship for the
structural fix.

Verdicts:
  rearchitect  replace a broken design or wrong tool (e.g. regex-on-prose)
  simplify     delete or drastically simplify brittle heuristic/branching logic
  narrow       narrow the PR's scope to what can be built cleanly
  defer        defer the churning subsystem to a dedicated follow-up design
  proceed      root cause analyzed and verified; safe to continue`,
	examples: []string{
		`wp pr diagnose 376 --verdict rearchitect -m "Replace prose regexes in extract.go with structured LLM JSON output"`,
		`wp pr diagnose --verdict simplify -f diagnosis.md`,
	},
	run: cmdPRDiagnose,
}

func cmdPRDiagnose(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	repo := fs.String("repo", "", "the `REPO` (owner/name) of N, if the number is ambiguous")
	verdict := fs.String("verdict", "", "architectural verdict (`rearchitect|simplify|narrow|defer|proceed`)")
	text := fs.String("message", "", "root-cause diagnosis and architectural plan (`TEXT`)")
	short(fs, "m", "message")
	file := fs.String("file", "", "read the diagnosis from `FILE` (- for stdin)")
	short(fs, "f", "file")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return c.usage("diagnose takes at most one pull request number N")
	}
	if strings.TrimSpace(*verdict) == "" {
		return c.usage("give --verdict rearchitect|simplify|narrow|defer|proceed")
	}
	if *text != "" && *file != "" {
		return c.usage("give the diagnosis once: -f FILE or -m TEXT")
	}
	if *file != "" {
		if *text, err = readBody(*file); err != nil {
			return err
		}
	}
	if strings.TrimSpace(*text) == "" {
		return c.usage("provide a diagnosis summary with -m TEXT or -f FILE")
	}
	return c.eachPR(sf, pos, *repo, true, func(d *prDetail, _ []byte) error {
		raw, err := c.call("POST", fmt.Sprintf("/api/v1/pulls/%d/diagnose", d.ID), map[string]any{
			"verdict": strings.TrimSpace(*verdict),
			"summary": strings.TrimSpace(*text),
		})
		if err != nil {
			return err
		}
		var out prChurnStatus
		if err := jsonInto(raw, &out); err != nil {
			return err
		}
		return c.emit(raw, func() string {
			v := strings.TrimSpace(*verdict)
			if out.LatestDiagnosis != nil && out.LatestDiagnosis.Verdict != "" {
				v = out.LatestDiagnosis.Verdict
			}
			return fmt.Sprintf("Recorded architectural diagnosis (%s) for %s#%d; churn hold cleared.", v, d.Repo, d.Number)
		})
	})
}
