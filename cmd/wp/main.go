// Command wp is the Waypoint command-line client: issues, pages and the
// agent work queue from a terminal or an agent's shell.
//
//	curl -fsSL https://waypoint.example.com/cli | sh   # install
//	wp setup                                            # once per machine: sign in, hooks, runner
//	wp next                                             # take the next task (agents)
//	wp ls                                               # open issues in this repo's project
//
// Commands work in a scope: the project of the git repo they run in,
// unless told otherwise (see `wp help scope`). Output is short plain text;
// add --json for the API's JSON. `wp help --all` prints the full reference
// of every command.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	"git.jmann.me/claude/waypoint/internal/wql"
)

var version = "dev"

// command is one `wp` command, or a group of subcommands (page, project…).
type command struct {
	name     string
	aliases  []string
	args     string
	summary  string
	about    string
	examples []string
	run      func(c *cli, args []string) error
	subs     []*command
	group    string
	hidden   bool
	window   bool // takes --since or --days, either (acceptWindow)
	parent   *command
}

func (cmd *command) path() string {
	if cmd.parent != nil {
		return cmd.parent.path() + " " + cmd.name
	}
	return cmd.name
}

func (cmd *command) is(name string) bool {
	return cmd.name == name || slices.Contains(cmd.aliases, name)
}

func (cmd *command) sub(name string) *command {
	for _, s := range cmd.subs {
		if s.is(name) {
			return s
		}
	}
	return nil
}

var commands []*command

// groups orders the headings of `wp help`.
var groups = []string{"Start here", "Tasks", "Reports", "Code and CI", "Knowledge", "Issues", "Projects and time", "Pages", "Setup", "Hooks"}

func init() {
	commands = []*command{
		contextCmd,
		runnerCmd,
		nextCmd, batchCmd, startCmd, stageCmd, loopCmd, shipCmd, shotCmd, previewCmd, releaseCmd, declineCmd, claimsCmd, pauseCmd, resumeCmd, sessionCmd, quotaGuardCmd, usageTranscriptCmd, queueCmd, agentsCmd, autopilotCmd, followupCmd,
		reportCmd, recordCmd, healthReviewCmd,
		specCmd, defineCmd, searchCmd, briefCmd, prepCmd, codeCmd, glossaryCmd, instructionCmd, designCmd, reviewCmd, safetyCmd, alignmentCmd, riskCmd, goalsCmd, traceCmd, graphCmd, unlinkCmd,
		prCmd, tidyCmd, worktreeCmd, unshippedCmd, slotCmd, testsumCmd, testCmd, benchCmd, fanoutCmd, scoutCmd, ciCmd, codeqlCmd, auditCmd, escapesCmd, serverCmd, experimentCmd, objectiveCmd, routeCmd,
		lsCmd, showCmd, newCmd, editCmd, publishCmd, draftCmd, holdCmd, mvCmd, assignCmd, unassignCmd, commentCmd, worklogCmd, attachCmd, filesCmd, linkCmd, relateCmd, rmCmd, openCmd,
		projectCmd, envCmd, timerCmd, automationCmd, pipelineCmd,
		pageCmd,
		requestCmd, askCmd,
		setupCmd, authCmd, settingsCmd, configCmd, doctorCmd, guardLogCmd, hookCmd, kitCmd, hostManifestCmd, sandboxCmd, statuslineCmd, updateCmd, versionCmd, helpCmd,
	}
}

// linkCommands points subcommands at their parents. Groups add their
// subcommands in their own files' init, so this runs on first use.
var linkCommands = sync.OnceFunc(func() {
	addDoctorTools()
	var link func(parent *command, list []*command)
	link = func(parent *command, list []*command) {
		for _, c := range list {
			c.parent = parent
			link(c, c.subs)
		}
	}
	link(nil, commands)
})

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes one invocation and returns the exit code.
func run(args []string, stdout, stderr io.Writer) int {
	linkCommands()
	c, err := newCLI(stdout, stderr)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "wp:", err)
		return 1
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		c.printHelp()
		return 0
	}
	if args[0] == "--version" {
		args[0] = "version"
	}
	args, r := commandWords(args)
	if r != nil {
		// Printed only if help is: a -h that is a flag's value asks for none.
		c.legacy = legacyNote(r)
	}
	args = pluralToLs(args)
	cmd := findCommand(args[0])
	if cmd == nil {
		if hint := suggestCommand(args[0], commands); hint != "" {
			fmt.Fprintf(stderr, "wp: unknown command %q; did you mean %q? (run wp help for the list)\n", args[0], hint)
		} else {
			fmt.Fprintf(stderr, "wp: unknown command %q; run wp help for the list\n", args[0])
		}
		return 2
	}
	err = c.dispatch(cmd, args[1:])
	c.autoUpdateIfBehind() // after any outcome, whatever the exit code
	if err != nil {
		if errors.Is(err, errHelpShown) {
			return 0
		}
		var ec exitCode
		if errors.As(err, &ec) {
			return int(ec)
		}
		var ue usageError
		if errors.As(err, &ue) {
			c.printUsageError(stderr, ue)
			return 2
		}
		_, _ = fmt.Fprintln(stderr, "wp:", err)
		return 1
	}
	return 0
}

// dispatch runs a command, or routes a group's first argument to its
// subcommand.
func (c *cli) dispatch(cmd *command, args []string) error {
	c.cur = cmd
	if len(cmd.subs) == 0 {
		return cmd.run(c, args)
	}
	if len(args) > 0 {
		if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
			if cmd.run != nil && args[0] != "help" {
				if err := cmd.run(c, args); !errors.As(err, new(usageError)) {
					return err
				}
			}
			c.commandHelp(cmd, nil)
			return errHelpShown
		}
		if s := cmd.sub(args[0]); s != nil {
			return c.dispatch(s, args[1:])
		}
	}
	if cmd.run != nil {
		return cmd.run(c, args)
	}
	if len(args) == 0 {
		c.commandHelp(cmd, nil)
		return errHelpShown
	}
	return c.unknownSubcommand(cmd, args[0], "")
}

// aliases maps other names people (and models) reach for to commands.
var aliases = map[string]string{
	"list": "ls", "view": "show", "get": "show", "cat": "show",
	"create": "new", "add": "new", "update": "edit", "set": "edit", "move": "mv", "status": "mv", "transition": "mv",
	"delete": "rm", "remove": "rm", "del": "rm", "take": "next", "claim": "next", "pickup": "next", "finish": "done", "complete": "done",
	"projects": "project", "pages": "page", "login": "auth", "whoami": "context", "where": "context",
}

func findCommand(name string) *command {
	if a, ok := aliases[name]; ok {
		name = a
	}
	for _, c := range commands {
		if c.is(name) {
			return c
		}
	}
	return nil
}

// unknownSubcommand reports an unrecognized subcommand with a closest-match
// "did you mean ...?" suggestion when one is close (WP-2690).
func (c *cli) unknownSubcommand(cmd *command, got, note string) error {
	msg := fmt.Sprintf("no %s command %q", cmd.name, got)
	if hint := suggestCommand(got, cmd.subs); hint != "" {
		msg += fmt.Sprintf("; did you mean %q?", hint)
	}
	if note != "" {
		msg += " " + note
	}
	return c.usage("%s", msg)
}

// suggestCommand returns the closest visible command name from list to input
// using Damerau-Levenshtein edit distance, or "" if no command is close enough.
func suggestCommand(input string, list []*command) string {
	in := strings.ToLower(strings.TrimSpace(input))
	if in == "" || strings.HasPrefix(in, "-") {
		return ""
	}
	maxDist := 2
	if len(in) <= 4 {
		maxDist = 1
	}
	bestName := ""
	bestDist := maxDist + 1
	bestPrimary := false
	consider := func(cand, canonical string, primary bool) {
		d := damerauLevenshtein(in, cand)
		if d > maxDist {
			return
		}
		if d < bestDist ||
			(d == bestDist && primary && !bestPrimary) ||
			(d == bestDist && primary == bestPrimary && (bestName == "" || canonical < bestName)) {
			bestDist, bestName, bestPrimary = d, canonical, primary
		}
	}
	for _, cmd := range list {
		if cmd.hidden {
			continue
		}
		consider(cmd.name, cmd.name, true)
		for _, a := range cmd.aliases {
			consider(a, cmd.name, false)
		}
	}
	if bestName != "" {
		return bestName
	}
	if len(in) >= 3 {
		var prefixes []string
		for _, cmd := range list {
			if !cmd.hidden && strings.HasPrefix(cmd.name, in) {
				prefixes = append(prefixes, cmd.name)
			}
		}
		if len(prefixes) == 1 {
			return prefixes[0]
		}
	}
	return ""
}

// damerauLevenshtein returns the optimal string alignment distance between a
// and b (insertions, deletions, substitutions, and adjacent transpositions).
func damerauLevenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	la, lb := len(ra), len(rb)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev2 := make([]int, lb+1)
	prev := make([]int, lb+1)
	cur := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		cur[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			v := min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				v = min(v, prev2[j-2]+1)
			}
			cur[j] = v
		}
		prev2, prev, cur = prev, cur, prev2
	}
	return prev[lb]
}

// commandWords turns the words of a wp line into the ones that run: a
// leading task or issue prefix dropped (bare, it is ls), an old name made the
// new one. r is the old name's route, nil when there is none. When r is nil,
// len(words) <= len(args) (unwrapWP in guard_rules.go relies on this). Both
// run and the transcripts' reading of wp lines (parseWPInvocation) go through it.
func commandWords(args []string) (words []string, r *legacyRoute) {
	if len(args) > 0 && (args[0] == "issue" || args[0] == "issues" || args[0] == "task" || args[0] == "tasks") && (len(args) == 1 || isCommandStart(args[1:])) {
		args = args[1:]
		if len(args) == 0 {
			args = []string{"ls"}
		}
	}
	if nargs, r := rewriteLegacy(args); r != nil {
		return nargs, r
	}
	return args, nil
}

// pluralToLs turns a bare plural alias of a command with an ls subcommand
// (wp audits, wp requests, wp pages, wp project repos…), or one followed by
// non-help flags (e.g. wp audits -p WP, wp audits --active, wp audits --json),
// into its ls subcommand so asking for the plural noun lists instead of
// starting work or printing help (WP-1364). Help flags (-h/--help) and
// explicit subcommands or positional arguments are left untouched.
func pluralToLs(args []string) []string {
	if len(args) == 0 {
		return args
	}
	cmd := findCommand(args[0])
	if cmd == nil {
		return args
	}
	path := []string{cmd.name}
	i := 1
	for i < len(args) {
		w := args[i]
		if strings.HasPrefix(w, "-") {
			break
		}
		sub := cmd.sub(w)
		if sub == nil {
			return args
		}
		cmd = sub
		path = append(path, cmd.name)
		i++
	}
	rest := args[i:]
	if len(rest) > 0 && isHelpFlag(rest[0]) {
		return args
	}
	if isPluralAlias(cmd, args[i-1]) && cmd.sub("ls") != nil {
		return append(append(path, "ls"), rest...)
	}
	return args
}

// isPluralAlias reports whether word is a plural alias of cmd (e.g. "audits"
// for "audit", or "docs" for an alias "doc" of "page"), not cmd's own name.
func isPluralAlias(cmd *command, word string) bool {
	if word == cmd.name {
		return false
	}
	if isPluralOf(word, cmd.name) {
		return true
	}
	for _, a := range cmd.aliases {
		if isPluralOf(word, a) {
			return true
		}
	}
	return false
}

func isPluralOf(word, singular string) bool {
	if singular == "" {
		return false
	}
	if word == singular+"s" || word == singular+"es" {
		return true
	}
	return strings.HasSuffix(singular, "y") && word == strings.TrimSuffix(singular, "y")+"ies"
}

// isCommandStart reports whether words begin a command, by its name now or
// an old one.
func isCommandStart(words []string) bool {
	_, r := rewriteLegacy(words)
	return r != nil || findCommand(words[0]) != nil
}

// findPath finds a command from words like ["page", "new"].
func findPath(words []string) *command {
	cmd := findCommand(words[0])
	for _, w := range words[1:] {
		if cmd == nil {
			return nil
		}
		cmd = cmd.sub(w)
	}
	return cmd
}

const scopeHelp = `Scope: which projects a command works in

ls, next, batch, new, page ls and page new use the first of:
  1. -p REF                 project key, name, repo (owner/name), repo name, or a
                            path through parents (ACME/APP); any case
  2. wp ls REF [FILTERS]    a first word naming a project, followed only by
                            key:value filters
  3. WAYPOINT_PROJECT=REF   same as -p
  4. the git repo here      the projects its origin remote is attached to
  5. wp settings set project your default project (same as wp config set project)
  6. every project (ls, next, batch and search stop and ask for -p or -A instead)
-A covers every project. Sub-projects are included; new items go in the project itself.
In a git repo attached to no project, these commands fail rather than fall back.

Commands given an issue key or page code find it anywhere, in any case, with
or without the dash (app12, apppl13). wp context shows the scope here;
wp project show takes the project as an argument.
`

// commonSyntax is how the commands agents looked up most are called (WP-239:
// wp pr, request, ship, new, page, ask, design, comment, in 274 sessions).
// Every agent session starts with it (not wp help: that would repeat it), so a call
// needs no wp X -h first. TestCommonSyntax checks each flag exists. The
// wp next line is there because agents capped its answer and ran wp ls
// beside it, not knowing it is short and whole (WP-242). KEY... marks the
// commands that take several at once, saving calls (WP-221).
var commonSyntax = []string{
	`wp next [KEY] (read whole, no | head) · wp ship [KEY] -m "SUMMARY" [--review|--skip-review WHY] [--check CMD] [--summary REPLY]`,
	`wp ls [WORDS] [-s S] [--parent KEY] [--any-status] [-n N] [-A] · wp new [bug|story|subtask] "TITLE" -d "TEXT" [-f FILE] [--parent KEY] [--blocks KEY] [--follows KEY] [--priority P]`,
	`wp show CODE... [-p PROJECT] (KEY, R-N, ADRn, PLn, #N, AUDIT.N) · wp comment KEY "TEXT" · wp edit KEY... [--status S] [--title T] [-m COMMENT]`,
	`wp pr show|check|log|todo N... · wp pr wait N · wp pr merge N... --when-ready · wp pr supersede N --by M`,
	`wp pr fixed ID... [-m NOTE] · wp pr dismiss|reject ID... -m WHY [--evidence TEXT] · wp pr ack ID... --accept|--reject|--dismiss|--fixed -m WHY (ID: c12 comment, 280 finding, 12.1 audit finding; one command reacts, replies, resolves) · wp pr reply ID -m TEXT`,
	`wp audit ls [-n N] · wp audit show ID... · wp audit mark ID.N... fixed|confirmed|rejected -m WHY [--issue KEY] [--evidence TEXT]`,
	`wp code find QUERY · wp code show REF... [--callers] · wp ci status [-v] · wp ci log SHA|--run N [--job NAME] [--full]`,
	`wp design ls [--kind K] [TEXT] · wp design show ID... [--raw] [-o FILE] · wp design edit ID -f FILE · wp design new decision "TITLE" -f FILE --for KEY`,
	`wp page new plan "TITLE" -f FILE [--issue KEY] · wp page show CODE [--raw] [-o FILE] · wp server status|problems · wp server log [--since 1h] [--grep RE] [--level warn] [-n N]`,
	`wp request ls [--answered] · wp request show|withdraw R-N... · wp request todo "WHAT" [-d DETAILS] · wp request run "COMMAND" -d WHY`,
}

func (c *cli) printHelp() {
	fmt.Fprintf(c.out, "wp %s: the Waypoint command-line client (issues, pages and the agent work queue)\n\n", version)
	c.println("Usage: wp COMMAND [ARGUMENTS] [FLAGS]")
	c.println()
	c.println("Works in the project of the git repo here (-p PROJECT; -A every project).")
	c.println()
	for i, g := range groups {
		if i > 0 {
			c.println()
		}
		c.println(g + ":")
		for _, cmd := range commands {
			if cmd.group == g && !cmd.hidden {
				fmt.Fprintf(c.out, "  %-10s %s\n", cmd.name, cmd.summary)
			}
		}
	}
	c.println()
	c.println("Help topics:")
	c.println("  wp help COMMAND   a command's flags and examples (or wp COMMAND -h)")
	c.println("  wp help scope     how the project is chosen")
	c.println("  wp help query     the query language")
	c.println("  wp help --all     everything")
	c.println()
	c.println("KEY..., R-N..., ID...: several, by spaces or commas (R-5,6,7). Every command takes --json.")
	if c.cfg.Server == "" && c.server() == "" {
		c.println("\nNot set up yet: wp setup https://your-waypoint")
	}
}

var helpCmd = &command{
	name: "help", group: "Setup", args: "[COMMAND [SUBCOMMAND] | scope | query | --all]",
	summary: "show help for a command or topic",

	examples: []string{"wp help ls", "wp help page new", "wp help query", "wp help --all"},
	run:      cmdHelp,
}

func cmdHelp(c *cli, args []string) error {
	fs := c.flags()
	all := fs.Bool("all", false, "every command, flag and topic")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	switch {
	case *all:
		c.fullReference()
		return nil
	case len(pos) == 0:
		c.printHelp()
		return nil
	case pos[0] == "scope":
		c.print(scopeHelp)
		return nil
	case pos[0] == "query" || pos[0] == "wql":
		c.print(wql.Help)
		return nil
	}
	if nargs, r := rewriteLegacy(pos); r != nil {
		c.println(legacyNote(r))
		pos = nargs
		if i := slices.IndexFunc(pos, func(w string) bool { return strings.HasPrefix(w, "-") }); i >= 0 {
			pos = pos[:i]
		}
	}
	cmd := findPath(pos)
	if cmd == nil {
		return c.usage("no command %q", strings.Join(pos, " "))
	}
	return c.showHelp(cmd)
}

// showHelp prints a command's help, flags included: commands define their
// flags as they run, so it runs them with -h.
func (c *cli) showHelp(cmd *command) error {
	if len(cmd.subs) > 0 && cmd.run == nil {
		c.commandHelp(cmd, nil)
		return nil
	}
	c.cur = cmd
	err := cmd.run(c, []string{"-h"})
	if len(cmd.subs) > 0 && errors.As(err, new(usageError)) {
		// A parent that only lists what it holds: its help, as wp CMD -h
		// gives it (dispatch).
		c.commandHelp(cmd, nil)
		return nil
	}
	if err != nil && !errors.Is(err, errHelpShown) {
		return err
	}
	return nil
}

// fullReference is `wp help --all`.
func (c *cli) fullReference() {
	c.println("# wp: the Waypoint command-line client")
	c.println()
	c.println("Generated by `wp help --all`; each section is also `wp help COMMAND`.")
	c.println()
	c.println("```")
	v := version
	version = "VERSION"
	c.printHelp()
	version = v
	c.println("```")
	c.println()
	c.println("## Scope")
	c.println()
	c.println("```")
	c.print(scopeHelp)
	c.println("```")
	var walk func(list []*command)
	walk = func(list []*command) {
		for _, cmd := range list {
			if cmd.hidden {
				continue
			}
			c.println()
			c.println("## wp " + cmd.path())
			c.println()
			c.println("```")
			_ = c.showHelp(cmd)
			c.println("```")
			walk(cmd.subs)
		}
	}
	walk(commands)
	c.println()
	c.println("## Query language")
	c.println()
	c.print(strings.ReplaceAll(strings.Replace(wql.Help, "# Waypoint query language\n", "", 1), "\n## ", "\n### "))
}

// commandHelp prints a command's help; fs (when it has flags) lists them.
func (c *cli) commandHelp(cmd *command, fs *flag.FlagSet) {
	if c.legacy != "" {
		c.println(c.legacy)
		c.legacy = ""
	}
	c.println(strings.TrimSpace("wp " + cmd.path() + " " + cmd.args))
	fmt.Fprintf(c.out, "  %s\n", cmd.summary)
	if len(cmd.aliases) > 0 {
		hasLs := cmd.sub("ls") != nil
		shown := make([]string, len(cmd.aliases))
		for i, a := range cmd.aliases {
			if hasLs && isPluralAlias(cmd, a) {
				shown[i] = a + " (lists)"
			} else {
				shown[i] = a
			}
		}
		fmt.Fprintf(c.out, "  Also: %s\n", strings.Join(shown, ", "))
	}
	if cmd.about != "" {
		c.println()
		c.println(strings.TrimRight(cmd.about, "\n"))
	}
	if len(cmd.subs) > 0 {
		var visible []*command
		for _, s := range cmd.subs {
			if !s.hidden {
				visible = append(visible, s)
			}
		}
		if len(visible) > 0 {
			c.println()
			c.println("Subcommands:")
			for _, s := range visible {
				fmt.Fprintf(c.out, "  %s\n      %s\n", strings.TrimSpace("wp "+s.path()+" "+s.args), s.summary)
			}
			fmt.Fprintf(c.out, "Run wp %s SUBCOMMAND -h for its flags.\n", cmd.path())
		}
	}
	if fs != nil {
		printFlags(c.out, fs)
	}
	if len(cmd.examples) > 0 {
		c.println()
		c.println("Examples:")
		for _, e := range cmd.examples {
			c.println("  " + e)
		}
	}
}

// printUsageError says what was wrong and how the command is called: its
// subcommands, or its flags and examples, so the next try needs no wp -h
// (agents looked one up ~4 times a session, often after an error: WP-239).
func (c *cli) printUsageError(w io.Writer, ue usageError) {
	fmt.Fprintf(w, "wp %s: %s\nusage: %s\n", ue.cmd.path(), ue.msg, strings.TrimSpace("wp "+ue.cmd.path()+" "+ue.cmd.args))
	if len(ue.cmd.subs) > 0 {
		for _, s := range ue.cmd.subs {
			if s.hidden {
				continue
			}
			fmt.Fprintf(w, "  %s\n", strings.TrimSpace("wp "+s.path()+" "+s.args))
		}
		fmt.Fprintf(w, "Run wp %s SUBCOMMAND -h for its flags.\n", ue.cmd.path())
		return
	}
	if ue.fs != nil {
		printFlags(w, ue.fs)
	}
	if n := min(len(ue.cmd.examples), 3); n > 0 {
		_, _ = fmt.Fprintln(w, "Examples:")
		for _, e := range ue.cmd.examples[:n] {
			_, _ = fmt.Fprintln(w, "  "+e)
		}
	}
}

// printFlags lists a command's flags, aliases together (-p, --project),
// leaving out the ones every command takes.
func printFlags(w io.Writer, fs *flag.FlagSet) {
	type entry struct {
		names      []string
		arg, usage string
		def        string
		boolean    bool
	}
	var list []*entry
	byValue := map[flag.Value]*entry{}
	fs.VisitAll(func(f *flag.Flag) {
		if f.Name == "json" || f.Name == "agent" && f.Usage == agentFlagUsage || f.Name == "h" || f.Name == "help" || strings.HasPrefix(f.Usage, "(hidden)") {
			return
		}
		if e := byValue[f.Value]; e != nil {
			e.names = append(e.names, f.Name)
			return
		}
		arg, usage := flag.UnquoteUsage(f)
		e := &entry{names: []string{f.Name}, usage: usage, def: f.DefValue}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			e.boolean = true
		} else {
			e.arg = strings.ToUpper(map[string]string{"string": "value", "value": "value", "int": "n", "int64": "n", "float": "n", "float64": "n"}[arg])
			if e.arg == "" {
				e.arg = arg
			}
		}
		byValue[f.Value] = e
		list = append(list, e)
	})
	if len(list) == 0 {
		return
	}
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Flags:")
	for _, e := range list {
		slices.SortFunc(e.names, func(a, b string) int { return len(a) - len(b) })
		var names []string
		for _, n := range e.names {
			if len(n) == 1 {
				names = append(names, "-"+n)
			} else {
				names = append(names, "--"+n)
			}
		}
		head := strings.Join(names, ", ")
		if !e.boolean {
			head += " " + e.arg
		}
		usage := strings.TrimPrefix(e.usage, e.arg+": ")
		if e.def != "" && e.def != "0" && e.def != "false" && !e.boolean {
			usage += " (default " + e.def + ")"
		}
		lines := wrap(usage, 80-25)
		if len(head) <= 22 {
			fmt.Fprintf(w, "  %-22s %s\n", head, lines[0])
			lines = lines[1:]
		} else {
			fmt.Fprintf(w, "  %s\n", head)
		}
		for _, l := range lines {
			fmt.Fprintf(w, "  %-22s %s\n", "", l)
		}
	}
}

// hideFlags keeps flags working but out of the help, for detail most
// callers never need (wp done's shot tuning: wp shot -h lists it).
func hideFlags(fs *flag.FlagSet, names ...string) {
	for _, n := range names {
		if f := fs.Lookup(n); f != nil && !strings.HasPrefix(f.Usage, "(hidden)") {
			f.Usage = "(hidden) " + f.Usage
		}
	}
}

// wrap breaks text into lines of at most width runes, at spaces.
func wrap(text string, width int) []string {
	var lines []string
	line := ""
	for _, w := range strings.Fields(text) {
		if line != "" && len([]rune(line))+1+len([]rune(w)) > width {
			lines = append(lines, line)
			line = w
			continue
		}
		if line != "" {
			line += " "
		}
		line += w
	}
	return append(lines, line)
}

var versionCmd = &command{
	name: "version", group: "Setup", summary: "print the version",
	examples: []string{"wp version"},
	run: func(c *cli, args []string) error {
		if _, err := c.parse(c.flags(), args); err != nil {
			return err
		}
		c.println("wp", version)
		return nil
	},
}

// usageError is a mistake in how a command was called.
type usageError struct {
	msg string
	cmd *command
	fs  *flag.FlagSet
}

func (e usageError) Error() string { return e.msg }

// usage makes a usageError for the command being run.
func (c *cli) usage(format string, a ...any) error {
	cmd := c.cur
	if cmd == nil {
		cmd = &command{name: "help"}
	}
	return usageError{msg: fmt.Sprintf(format, a...), cmd: cmd, fs: c.fs}
}

var errHelpShown = errors.New("help shown")

// exitCode ends wp with a code of the command's own after it printed why
// (wp pr wait's verdicts).
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func joinArgs(a []string) string { return strings.Join(a, " ") }
