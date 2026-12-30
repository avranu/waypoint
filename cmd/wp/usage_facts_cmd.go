package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

var usageFactsCmd = &command{
	name: "facts", args: "SESSION|TASK-KEY | --across [FILTERS] [--group-by DIM] [--machine M] [--user NAME]",
	summary: "what a session, task, or filtered set of sessions did, counted from archived transcripts",
	about: `Turns by what started them, model calls and tokens, tool calls, what was put
into the context (instruction and memory files, with sizes), documentation read,
files and lines changed, test files edited, repeated tool calls, thinking tokens,
compactions, sub-agents and cache expiry. A task key counts the stretches of
sessions the task's traces cover. With --across, filters and groups derived
per-session facts across Claude Code, Antigravity, Codex, and OpenCode sessions
by tool, skill, inline REPL scripts (--by-script), canonical session kind,
harness, machine, repo, and --since.
The server derives the facts 10 to 15 minutes after a transcript stops growing:
a session still running, or archived recently, may not be counted yet, and the
output says how much of the archive it covers.
A bare argument that looks like a task key (APP-12) is one; for a session id
that looks like a key, use --session.
A value the transcript did not carry is shown as unknown, never 0; cache expiry
is inferred from timing, and says so. Your own person's sessions, also from an
agent (which sees command targets redacted); an admin (a person, not an agent)
can read anyone's with --user.`,
	examples: []string{
		"wp report behavior facts 0b1c…",
		"wp report behavior facts WP-1467 --json",
		"wp report behavior facts --session abc123",
		"wp report behavior facts --across --group-by session_kind --since 30d",
		"wp report behavior facts --across --skill pr-workflow --group-by harness --json",
	},
	run: cmdUsageFacts,
}

// factsTarget says which of --task, --session or the bare argument names what
// to read: a bare argument is a task when it looks like an issue key (keyRE),
// else a session id.
func factsTarget(task, session string, pos []string) (kind, value string, err error) {
	switch {
	case task != "" && session != "":
		return "", "", fmt.Errorf("give --task or --session, not both")
	case (task != "" || session != "") && len(pos) > 0:
		return "", "", fmt.Errorf("give the session or task as a flag or as an argument, not both")
	case task != "":
		return "task", strings.ToUpper(task), nil
	case session != "":
		return "session", session, nil
	case len(pos) != 1:
		return "", "", fmt.Errorf("give a session id or a task key")
	case keyRE.MatchString(strings.ToUpper(pos[0])):
		return "task", strings.ToUpper(pos[0]), nil
	}
	return "session", pos[0], nil
}

func cmdUsageFacts(c *cli, args []string) error {
	fs := c.flags()
	machine := fs.String("machine", "", "only this `MACHINE`")
	user := fs.String("user", "", "admins: whose (a `USERNAME`, or all)")
	task := fs.String("task", "", "the task `KEY` to read")
	session := fs.String("session", "", "the session `ID` to read (for an id that looks like a task key)")
	across := fs.Bool("across", false, "query and group facts across sessions")
	tool := fs.String("tool", "", "across: only sessions using canonical `TOOL` (e.g. Bash, Edit, Skill)")
	skill := fs.String("skill", "", "across: only sessions loading `SKILL`")
	byScript := fs.String("by-script", "", "across: filter by inline/REPL script calls (`BOOL`: true or false)")
	kind := fs.String("kind", "", "across: canonical session `KIND` (human|autopilot|review|subagent|runner|automation|unknown)")
	sessionKind := fs.String("session-kind", "", "across: alias for --kind (`KIND`)")
	harnessName := fs.String("harness", "", "across: `HARNESS` (claude|antigravity|codex|opencode)")
	repo := fs.String("repo", "", "across: repository `OWNER/REPO`")
	since := fs.String("since", "", "across: lower time bound `WHEN` (e.g. 30d, 12h, 2w, or RFC3339 timestamp)")
	until := fs.String("until", "", "across: upper time bound `WHEN` (e.g. 1d, 12h, or RFC3339 timestamp)")
	groupBy := fs.String("group-by", "", "across: group by `DIMENSION` (session_kind|harness|machine|repo|tool|skill|model)")
	limit := fs.Int("limit", 50, "across: maximum `N` sessions to return (up to 500)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	effKind := *sessionKind
	if effKind == "" {
		effKind = *kind
	}
	isAcross := *across || *tool != "" || *skill != "" || *byScript != "" || effKind != "" || *harnessName != "" || *repo != "" || *since != "" || *until != "" || *groupBy != ""
	if isAcross {
		if *task != "" || *session != "" || len(pos) > 0 {
			return c.usage("--across cannot be combined with a session id or task key")
		}
		q := url.Values{}
		if *machine != "" {
			q.Set("machine", *machine)
		}
		if *user != "" {
			q.Set("user", *user)
		}
		if *tool != "" {
			q.Set("tool", *tool)
		}
		if *skill != "" {
			q.Set("skill", *skill)
		}
		if *byScript != "" {
			b, err := strconv.ParseBool(strings.TrimSpace(*byScript))
			if err != nil {
				return c.usage("--by-script must be true or false")
			}
			q.Set("by_script", strconv.FormatBool(b))
		}
		if effKind != "" {
			q.Set("session_kind", effKind)
		}
		if *harnessName != "" {
			q.Set("harness", *harnessName)
		}
		if *repo != "" {
			q.Set("repo", *repo)
		}
		if *since != "" {
			ms, err := parseSinceFlagMS(*since)
			if err != nil {
				return c.usage("%v", err)
			}
			q.Set("since", strconv.FormatInt(ms, 10))
		}
		if *until != "" {
			ms, err := parseSinceFlagMS(*until)
			if err != nil {
				return c.usage("%v", err)
			}
			q.Set("until", strconv.FormatInt(ms, 10))
		}
		if *groupBy != "" {
			q.Set("group_by", *groupBy)
		}
		if *limit > 0 {
			q.Set("limit", strconv.Itoa(*limit))
		}
		raw, err := c.call("GET", "/api/v1/usage/facts/query?"+q.Encode(), nil)
		if err != nil {
			return err
		}
		var res core.CrossSessionFactsResult
		if err := json.Unmarshal(raw, &res); err != nil {
			return err
		}
		return c.emit(raw, func() string {
			return crossFactsRender(&res)
		})
	}
	kindTarget, value, err := factsTarget(*task, *session, pos)
	if err != nil {
		return c.usage("%s", err)
	}
	q := url.Values{}
	q.Set(kindTarget, value)
	if *machine != "" {
		q.Set("machine", *machine)
	}
	if *user != "" {
		q.Set("user", *user)
	}
	raw, err := c.call("GET", "/api/v1/usage/facts?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	var f core.SessionFacts
	if err := json.Unmarshal(raw, &f); err != nil {
		return err
	}
	// With --json the body is printed as the server sent it: re-marshalling
	// the struct would invent shell_edits: 0 for a server too old to count them.
	return c.emit(raw, func() string {
		return factsRender(&f, !factsHaveShellEdits(raw))
	})
}

func parseSinceFlagMS(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UnixMilli(), nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UnixMilli(), nil
	}
	if d, err := parseSince(raw); err == nil && d > 0 {
		return time.Now().Add(-d).UnixMilli(), nil
	}
	return 0, fmt.Errorf("--since must be a duration (e.g. 30d, 12h, 2w) or RFC3339 timestamp")
}

func crossFactsRender(r *core.CrossSessionFactsResult) string {
	var b strings.Builder
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(&b, format+"\n", a...) }
	t := r.Totals
	p("sessions: %d | turns: %d | model calls: %d | tool calls: %d (%d errors, %d by script)",
		t.Sessions, t.Turns, t.ModelCalls, t.ToolCalls, t.ToolErrors, t.ByScriptCalls)
	p("edits: %d | shell edits: %d | skill loads: %d | subagents: %d | compactions: %d",
		t.Edits, t.ShellEdits, t.SkillLoads, t.Subagents, t.Compactions)
	p("tokens: in %d | out %d | cache_read %d | cache_write %d",
		t.InputTokens, t.OutputTokens, t.CacheReadTokens, t.CacheWriteTokens)
	p("archive coverage: %d files (%d derived, %d waiting, %d failed)",
		r.Coverage.FilesArchived, r.Coverage.FilesDerived, r.Coverage.FilesWaiting, r.Coverage.FilesFailed)
	if len(r.Groups) > 0 {
		p("")
		p("grouped by %s:", r.Filters.GroupBy)
		for _, g := range r.Groups {
			p("  %-24s sessions=%-4d tools=%-5d skills=%-4d edits=%-4d by_script=%-4d out_tokens=%d",
				g.Key, g.Sessions, g.ToolCalls, g.SkillLoads, g.Edits, g.ByScriptCalls, g.OutputTokens)
		}
	}
	if len(r.Sessions) > 0 {
		p("")
		p("sessions (%d shown):", len(r.Sessions))
		for _, s := range r.Sessions {
			repoPart := ""
			if s.Repo != "" {
				repoPart = " repo=" + s.Repo
			}
			skillPart := ""
			if len(s.Skills) > 0 {
				skillPart = " skills=" + strings.Join(s.Skills, ",")
			}
			p("  %-12s %-10s %-10s %s%s tools=%d edits=%d by_script=%d%s",
				s.Harness, s.SessionKind, s.Machine, s.CanonicalSession, repoPart, s.ToolCalls, s.Edits, s.ByScriptCalls, skillPart)
		}
	}
	return b.String()
}

// factsHaveShellEdits is whether the reply's changes carry shell_edits at
// all: an older server leaves it out, and the int field then reads 0.
func factsHaveShellEdits(raw []byte) bool {
	var r struct {
		Changes struct {
			ShellEdits *int `json:"shell_edits"`
		} `json:"changes"`
	}
	return json.Unmarshal(raw, &r) == nil && r.Changes.ShellEdits != nil
}

// tallyText: the sum, or unknown when no row carried it, or the sum with how
// many rows did not.
func tallyText(t core.Tally, unit func(int64) string) string {
	if unit == nil {
		unit = func(n int64) string { return fmt.Sprint(n) }
	}
	switch {
	case t.Known == 0 && t.Unknown == 0:
		return "0"
	case t.Known == 0:
		return "unknown"
	case t.Unknown > 0:
		return fmt.Sprintf("%s (unknown for %d of %d)", unit(t.Sum), t.Unknown, t.Known+t.Unknown)
	}
	return unit(t.Sum)
}

func countsText[N int | int64](m map[string]N) string {
	if len(m) == 0 {
		return "none"
	}
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Slice(ks, func(i, j int) bool {
		if m[ks[i]] != m[ks[j]] {
			return m[ks[i]] > m[ks[j]]
		}
		return ks[i] < ks[j]
	})
	parts := make([]string, len(ks))
	for i, k := range ks {
		parts[i] = fmt.Sprintf("%s %d", k, m[k])
	}
	return strings.Join(parts, ", ")
}

func factsText(f *core.SessionFacts) string { return factsRender(f, false) }

// factsRender writes the facts; oldServer says the reply left shell_edits
// out, so the changes line says it does not know.
func factsRender(f *core.SessionFacts, oldServer bool) string {
	var b strings.Builder
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(&b, format+"\n", a...) }
	p("%s %s", f.Scope, f.Key)
	for _, s := range f.Sources {
		span := "whole session"
		if s.From != nil {
			span = "from " + fmt.Sprint(*s.From)
			if s.To != nil {
				span += " to " + fmt.Sprint(*s.To)
			} else {
				span += " (no end)"
			}
		}
		p("  source: %s %s %s (%s)", s.User, s.Machine, s.Session, span)
	}
	st := f.Status
	p("archive: %d files (each rewrite of a file counts): %d derived, %d waiting, %d failed", st.FilesArchived, st.FilesDerived, st.FilesWaiting, st.FilesFailed)
	if st.FilesWaiting > 0 || st.FilesFailed > 0 {
		p("  the counts below cover the derived files and the rows an earlier derive left for %d of the others; a waiting file is derived 10 to 15 minutes after it stops growing,", st.FilesEarlierRows)
		p("  a failed one is tried again when it grows, the parser changes, or after 6 hours")
	}
	if st.WholeSession {
		p("  (the file figures above are for the task's whole sessions; the counts below are for the task's time windows only)")
	}
	if f.UntimedLeftOut > 0 {
		p("  %d rows carry no timestamp, so no task window holds them: they are left out of the counts below", f.UntimedLeftOut)
	}
	if len(st.Undecoded) > 0 {
		p("  fields the parser could not decode (facts may be missing): %s", countsText(st.Undecoded))
	}
	if len(st.Unknown) > 0 {
		p("  records the parser does not understand (facts may be missing): %s", countsText(st.Unknown))
	}
	p("")
	p("turns: %d (by what started them: %s)", f.Turns.Total, countsText(f.Turns.ByOrigin))
	p("  by prompt source: %s; slash commands: %s", countsText(f.Turns.ByPromptSource), countsText(f.Turns.BySlashCommand))
	m := f.ModelCalls
	p("model calls: %d (%d by sub-agents); models: %s", m.Total, m.Sidechain, countsText(m.ByModel))
	p("  output tokens %s; thinking tokens %s (part of the output); cache read %s; cache write %s",
		tallyText(m.Output, nil), tallyText(m.Thinking, nil), tallyText(m.CacheRead, nil), tallyText(m.CacheWrite, nil))
	p("tool calls: %d (%d errors): %s; run by REPL scripts: %d", f.ToolCalls.Total, f.ToolCalls.Errors, countsText(f.ToolCalls.ByTool), f.ToolCalls.ByScript)
	p("injected into the context: %d items, %s", f.Injected.Count, tallyText(f.Injected.Bytes, bytesText))
	for _, i := range f.Injected.Top {
		size := "unknown size"
		if i.Bytes != nil {
			size = bytesText(*i.Bytes)
		}
		kind := i.Kind
		if i.FileType != "" {
			kind += "/" + i.FileType
		}
		p("  %-24s %-60s x%d, %s each", kind, i.Name, i.Times, size)
	}
	p("documentation read: %d reads of %d files; %d fetches of %d URLs", f.DocsRead.Calls, f.DocsRead.Distinct, f.DocsFetched.Calls, f.DocsFetched.Distinct)
	for _, d := range f.DocsRead.Top {
		p("  %s x%d", d.Path, d.Times)
	}
	for _, d := range f.DocsFetched.Top {
		p("  %s x%d", d.URL, d.Times)
	}
	c := f.Changes
	shell := shellEditsText(c.ShellEdits, c.ShellUnknown, c.ShellNone, c.ScriptShellEdits, c.ScriptShellUnknown)
	if oldServer {
		shell = "shell edits unknown (server too old to say)"
	}
	files := fmt.Sprintf("%d files changed by edits and shell edits", c.FilesChanged)
	switch {
	case oldServer:
		files = fmt.Sprintf("the edits changed %d files (what shell edits changed is not counted)", c.FilesChanged)
	case c.ShellFilesUnnamed > 0:
		files = fmt.Sprintf("%d+ files changed by edits and shell edits (%d shell edits name no files)", c.FilesChanged, c.ShellFilesUnnamed)
	}
	p("changes: %d edits (%d failed; %d more run by REPL scripts), %s; %s; the edits' lines added %s, removed %s (shell edits' lines are not counted)", c.Edits, c.Failed, c.ScriptEdits, shell, files,
		tallyText(c.LinesAdded, nil), tallyText(c.LinesRemoved, nil))
	p("  test files edited: %d edits of %d test files, lines added %s", c.TestEdits, c.TestFiles, tallyText(c.TestLinesAdd, nil))
	r := f.Repeated
	p("repeated tool calls: %d of %d calls that name a target repeat an earlier one", r.Repeats, r.Calls)
	for _, t := range r.Top {
		p("  %s %s x%d", t.Tool, t.Target, t.Times)
	}
	k := f.Compactions
	p("compactions: %d (%s); tokens before %s, after %s", k.Total, countsText(k.ByTrigger), tallyText(k.PreTokens, nil), tallyText(k.PostTokens, nil))
	a := f.Subagents
	p("sub-agents: %d (%s); duration ms %s; tokens %s", a.Total, countsText(a.ByType), tallyText(a.DurationMS, nil), tallyText(a.Tokens, nil))
	e := f.CacheExpiry
	p("cache expiry (inferred from timing, not recorded): %d of %d calls wrote the cache after a gap longer than its life; cache written then %s; %d calls cannot be judged",
		e.Cold, e.Determinable, tallyText(e.ColdWrite, nil), e.Undeterminable)
	return b.String()
}

// shellEditsText says the Bash calls that wrote files, beside the edits of
// the editing tools; unknown for Bash calls with no answer (stored before it
// was recorded, or too long to read). viaScript is the Bash calls a REPL
// script ran that wrote files, told apart from the rest as the edits of
// scripts are. none is the Bash calls classified as not writing: with some,
// a zero beside unknown calls is "0+", not unknown.
func shellEditsText(n, unknown, none, viaScript, scriptUnknown int) string {
	var s string
	switch {
	case unknown == 0:
		s = fmt.Sprintf("%d shell edits", n)
	case n == 0 && none > 0:
		s = fmt.Sprintf("0+ shell edits (%d Bash calls not classified)", unknown)
	case n == 0:
		s = fmt.Sprintf("shell edits unknown (%d Bash calls not classified)", unknown)
	default:
		s = fmt.Sprintf("%d+ shell edits (%d Bash calls not classified)", n, unknown)
	}
	switch {
	case scriptUnknown > 0:
		s += fmt.Sprintf(" and %d+ more run by REPL scripts (%d of their Bash calls not classified)", viaScript, scriptUnknown)
	case viaScript > 0:
		s += fmt.Sprintf(" and %d more run by REPL scripts", viaScript)
	}
	return s
}
