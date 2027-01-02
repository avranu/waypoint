package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/precedent"
)

type promoteResp struct {
	To          string `json:"to"`
	TargetType  string `json:"target_type"`
	TargetID    int64  `json:"target_id"`
	TargetCode  string `json:"target_code"`
	TargetTitle string `json:"target_title"`
	Approved    bool   `json:"approved"`
	LinkID      int64  `json:"link_id"`
	RequestRef  string `json:"request_ref"`
}

func requestPromote(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	to := fs.String("to", "", "target `KIND`: decision, glossary, or instruction")
	title := fs.String("title", "", "override `TITLE` (decision or instruction)")
	term := fs.String("term", "", "override `TERM` (glossary)")
	body := fs.String("body", "", "override `TEXT` for body or definition")
	var aliases multiFlag
	fs.Var(&aliases, "alias", "glossary `ALIAS` (repeatable)")
	var avoid multiFlag
	fs.Var(&avoid, "avoid", "glossary term to `AVOID` (repeatable)")
	scope := fs.String("scope", "", "instruction `SCOPE`: any, main, or subagent")
	moment := fs.String("moment", "", "instruction `MOMENT`: start or compact")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	codes, err := requestCodes(pos)
	if err != nil {
		return c.usage("%s", err)
	}
	if len(codes) != 1 {
		return c.usage("promote one request at a time, e.g. wp request promote R-12 --to decision")
	}
	ref := codes[0]
	target := strings.ToLower(strings.TrimSpace(*to))
	if target != "decision" && target != "glossary" && target != "instruction" {
		return c.usage("--to must be decision, glossary, or instruction")
	}
	payload := map[string]any{"to": target}
	if *title != "" {
		payload["title"] = *title
	}
	if *term != "" {
		payload["term"] = *term
	}
	if *body != "" {
		payload["body"] = *body
	}
	if sf.project != nil && *sf.project != "" {
		payload["project"] = *sf.project
	} else if strings.HasPrefix(strings.ToLower(ref), "me:") {
		if sc, serr := c.scopeFor(sf); serr == nil && !sc.all() {
			if home, herr := sc.home(); herr == nil && home != "" {
				payload["project"] = home
			}
		}
	}
	if len(aliases) > 0 {
		payload["aliases"] = []string(aliases)
	}
	if len(avoid) > 0 {
		payload["avoid"] = []string(avoid)
	}
	if *scope != "" {
		payload["scope"] = *scope
	}
	if *moment != "" {
		payload["moment"] = *moment
	}
	// -p on promote names the destination project for the promoted knowledge;
	// bare source refs disambiguate only by the current directory's project.
	homeHint := c.bareRequestHome([]string{ref}, "")
	raw, err := c.call("POST", c.requestRefPath(ref, "", homeHint, "/promote", nil), payload)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var r promoteResp
		_ = json.Unmarshal(raw, &r)
		status := "proposed"
		if r.Approved {
			status = "approved"
		}
		ref := r.TargetCode
		if ref == "" {
			ref = fmt.Sprintf("#%d", r.TargetID)
		}
		return fmt.Sprintf("Promoted %s -> %s %s %q (%s, link #%d)", r.RequestRef, r.To, ref, r.TargetTitle, status, r.LinkID)
	})
}

// handlePrecedentDeflection formats an HTTP 409 precedent_match response from
// POST /api/v1/requests so wp request ask prints compact precedent hints in a
// single server round-trip (WP-2515).
func (c *cli) handlePrecedentDeflection(err error) (bool, error) {
	var ae *apiError
	if !errors.As(err, &ae) || ae.status != http.StatusConflict || ae.code != "precedent_match" {
		return false, nil
	}
	var payload struct {
		Filed      bool            `json:"filed"`
		Deflected  bool            `json:"deflected"`
		Precedents []precedent.Hit `json:"precedents"`
		HintText   string          `json:"hint_text"`
	}
	if jerr := json.Unmarshal([]byte(ae.body), &payload); jerr != nil {
		return true, fmt.Errorf("decode precedent deflection response: %w", jerr)
	}
	hints := payload.HintText
	if hints == "" {
		hints = precedent.FormatHints(payload.Precedents, precedent.DefaultMaxHits, precedent.DefaultMaxHintChars)
	}
	if c.asJSON {
		out, merr := json.MarshalIndent(map[string]any{
			"filed":      false,
			"deflected":  true,
			"precedents": payload.Precedents,
			"hint_text":  hints,
		}, "", "  ")
		if merr != nil {
			return true, merr
		}
		c.println(string(out))
		return true, nil
	}
	c.println("Existing precedent matches this question (not filed):")
	if hints != "" {
		c.println(hints)
	}
	c.println("Apply the precedent above, or re-run with --new to file a new request anyway.")
	return true, nil
}

// answeredRequestsSection fetches compact relevant answered requests for
// standalone `wp brief KEY` or `wp brief "question"`, strictly capped to <= 3
// items and <= 500 chars (~125 tokens).
func (c *cli) answeredRequestsSection(key, project, title, question string, maxTokens int) string {
	if key == "" && question == "" && title == "" {
		return ""
	}
	q := url.Values{"answered_only": {"1"}, "limit": {"3"}}
	if key != "" {
		q.Set("issue", key)
	}
	if project != "" {
		q.Set("project", project)
	}
	if title != "" {
		q.Set("title", title)
	}
	if question != "" {
		q.Set("question", question)
	}
	var res precedent.LookupResult
	if err := c.do("GET", "/api/v1/requests/precedent?"+q.Encode(), nil, &res); err != nil || len(res.Hits) == 0 {
		return ""
	}
	items := make([]precedent.AnsweredSummary, 0, len(res.Hits))
	for _, h := range res.Hits {
		items = append(items, precedent.AnsweredSummary{
			ID:       h.ID,
			Ref:      h.Ref,
			Title:    h.Title,
			Answer:   h.Summary,
			State:    h.State,
			IssueKey: h.IssueKey,
		})
	}
	maxChars := precedent.DefaultMaxAnsweredChars
	if maxTokens > 0 && maxTokens*4 < maxChars {
		maxChars = maxTokens * 4
	}
	displayProject := project
	if displayProject == "" {
		displayProject = c.homeProject()
	}
	return precedent.FormatAnsweredBlockForProject("Related requests:", displayProject, items, 3, maxChars)
}
