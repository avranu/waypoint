package main

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// The classes a model call's cost is split over.
const (
	whReadFile  = "read file"
	whSearch    = "search"
	whShellRead = "shell read"
	whShellEdit = "shell edit"
	whToolEdit  = "edit tool"
	whScratch   = "scratch write"
	whTests     = "tests/build"
	whGit       = "git"
	whWP        = "wp"
	whDelegate  = "delegate"
	whWait      = "wait"
	whOther     = "other"
	whTextOnly  = "text only"
)

// whParts is a call's dollars by kind of token.
type whParts struct {
	Input        float64 `json:"input"`
	Output       float64 `json:"output"`
	Write5m      float64 `json:"cache_write_5m"`
	Write1h      float64 `json:"cache_write_1h"`
	Read         float64 `json:"cache_read"`
	Unattributed float64 `json:"unattributed,omitempty"`
}

func (p whParts) total() float64 {
	return p.Input + p.Output + p.Write5m + p.Write1h + p.Read + p.Unattributed
}

func (p *whParts) add(o whParts) {
	p.Input += o.Input
	p.Output += o.Output
	p.Write5m += o.Write5m
	p.Write1h += o.Write1h
	p.Read += o.Read
	p.Unattributed += o.Unattributed
}

// whCall is one deduplicated model call.
type whCall struct {
	session, sessionKey, harness, kind, project string
	file                                        string
	main                                        bool
	ts                                          int64
	model, trigger                              string
	blocks                                      [][]string // the classes of each tool block
	cmds                                        [][]whCmd  // the commands of each tool block
	sub                                         string     // what kind of meta message woke the call
	blockIDs                                    map[string]bool
	ctx, size                                   int64
	parts                                       whParts
	ships                                       int  // wp ship commands the call ran
	assumed                                     bool // no price is known for the model
	errored                                     bool // call ended in an API/limit error (excluded from limitIncidents ok calls)
}

func whSessionKey(harness, id string) string {
	return cmpStr(harness, "claude") + "\x00" + id
}

func (c *whCall) classes() []string {
	var out []string
	seen := map[string]bool{}
	for _, b := range c.blocks {
		for _, k := range b {
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	if len(out) == 0 {
		return []string{whTextOnly}
	}
	sort.Strings(out)
	return out
}

// shares splits the call's cost equally over its tool blocks, and a block's
// share equally over its classes.
func (c *whCall) shares() map[string]float64 {
	out := map[string]float64{}
	if len(c.blocks) == 0 {
		out[whTextOnly] = 1
		return out
	}
	for _, b := range c.blocks {
		for _, k := range b {
			out[k] += 1 / float64(len(c.blocks)) / float64(len(b))
		}
	}
	return out
}

// whSession is what the report knows of one session.
type whSession struct {
	id, project, dir, cwd, prompt, launch, harness string
	projSet, mainProjSet                           bool
	firstShip                                      int64
	ships                                          int
	cost, mainCost                                 float64
	calls                                          int
	jobKind                                        string             // from the runner's wp-job.json
	models                                         map[string]float64 // main-thread dollars by model
	mainCtx                                        int64
	mainCalls                                      int
}

// whLimit is one limit error record. kind is rateLimitType from the record's
// rate_limit_info, or "unclassified" when the record has none and only its
// text mentions a limit.
type whLimit struct {
	ts                           int64
	session, harness, text, kind string
	resets                       int64
	overage, reason              string
	usingOverage                 bool
}

// whIncident is the limit records that share a harness, limit type and stated
// reset with no successful model call on that harness between them. Lockout is
// the time from the first message to the next successful call on that harness
// in the window.
type whIncident struct {
	Time            string   `json:"time"`
	Session         string   `json:"session"`
	Harness         string   `json:"harness,omitempty"`
	Type            string   `json:"limit_type"`
	ResetsAt        string   `json:"stated_reset,omitempty"`
	Records         int      `json:"records"`
	Text            string   `json:"text"`
	ExtraUsage      string   `json:"extra_usage"`
	UsingOverage    bool     `json:"is_using_overage"`
	LockoutSeconds  *float64 `json:"lockout_seconds"`
	Lockout         string   `json:"lockout"`
	ResumedAt       string   `json:"resumed_at,omitempty"`
	ResumedEarly    bool     `json:"resumed_before_stated_reset"`
	SpendMayBeExtra *float64 `json:"spend_after_may_be_extra_usage,omitempty"`
	startMS, endMS  int64
	last            whLimit
}

// whShip is the wp ship commands of one tool call of a model call.
type whShip struct {
	call *whCall
	n    int
}

// whScan is everything read from the transcripts.
type whScan struct {
	calls      map[string]*whCall
	order      []*whCall
	sessions   map[string]*whSession
	limits     []whLimit
	limitSeen  map[string]bool
	apiErrors  map[string]int
	synthetic  int
	scriptTool map[string]int
	boundaries int
	unreadable []string
	files      int
	since, end int64
	mem        traceScripts
	// shipIDs are the tool calls that ran wp ship whose result has not come
	// yet; their ships count once a result that is not an error does.
	shipIDs map[string]whShip
}

func whParseWhen(s string, now time.Time, def time.Duration) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		if def == 0 {
			return time.Time{}, nil
		}
		return now.Add(-def), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, nil
	}
	d, err := parseSince(s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is a duration ago (24h, 3d) or a time (2026-11-24T15:00:00Z, 2026-11-24)", s)
	}
	return now.Add(-d), nil
}

func cmdUsageWhere(c *cli, args []string) error {
	fs := c.flags()
	since := fs.String("since", "", "from `TIME` or this long ago (default 24h)")
	until := fs.String("until", "", "to `TIME` or this long ago (default now)")
	dir := fs.String("dir", "", "Claude Code config `DIR` (limits scan to this Claude Code dir; default scans all local harnesses)")
	top := fs.Int("top", 10, "list the `N` costliest sessions and commands")
	csvPath := fs.String("csv", "", "also write one row per call to `FILE`")
	fs.String("task", "", "show what one task `KEY` used instead")
	fs.Bool("no-task", false, "show the spend no task has instead")
	fs.String("user", "", "with --task or --no-task, admins: another person's (`NAME`, or all)")
	fs.Bool("session", false, "show one session and its subagents instead (--session ID names it; else this shell's, else the newest here)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	now := time.Now()
	from, err := whParseWhen(*since, now, 24*time.Hour)
	if err != nil {
		return c.usage("--since: %v", err)
	}
	to, err := whParseWhen(*until, now, 0)
	if err != nil {
		return c.usage("--until: %v", err)
	}
	if to.IsZero() {
		to = now.Add(time.Minute)
	}
	if !to.After(from) {
		return c.usage("--until %s is not after --since %s", to.UTC().Format(time.RFC3339), from.UTC().Format(time.RFC3339))
	}
	files, err := discoverReportUsageFiles(*dir, time.Since(from))
	if err != nil {
		return err
	}
	prices := c.loadBurnPrices(false)
	sc := scanWhere(files, from, to, prices)
	rep := sc.report(*top)
	if *csvPath != "" {
		if err := sc.writeCSV(*csvPath); err != nil {
			return err
		}
	}
	raw, _ := json.Marshal(rep)
	return c.emit(raw, func() string { return whereText(rep) })
}

func scanWhere(files []usageFile, from, to time.Time, prices []burnPrice) *whScan {
	sc := &whScan{calls: map[string]*whCall{}, sessions: map[string]*whSession{}, limitSeen: map[string]bool{}, apiErrors: map[string]int{}, scriptTool: map[string]int{}, shipIDs: map[string]whShip{}, since: from.UnixMilli(), end: to.UnixMilli()}
	// Main transcripts first, since a fork's starts with copies of its
	// parent's calls; then the oldest file first, so that a resumed session's
	// copy of history is usually credited to the session that wrote it.
	mod := map[string]time.Time{}
	for _, f := range files {
		if fi, _, _, err := lstatTranscript(f.Path); err == nil {
			mod[f.Path] = fi.ModTime()
		} else if fi, err := os.Lstat(f.Path); err == nil { // #nosec G703 -- local non-Claude transcript or DB
			mod[f.Path] = fi.ModTime()
		}
	}
	sort.SliceStable(files, func(i, j int) bool {
		if files[i].Main != files[j].Main {
			return files[i].Main
		}
		return mod[files[i].Path].Before(mod[files[j].Path])
	})
	sc.files = len(files)
	for _, f := range files {
		if err := sc.readFile(f, prices); err != nil {
			sc.unreadable = append(sc.unreadable, f.Path)
		}
	}
	return sc
}

func (sc *whScan) in(ts int64) bool { return ts >= sc.since && ts < sc.end }

var whProjectCut = []string{"/.claude/worktrees/", "/.worktrees/"}

func isRunnerWorkPath(p string) bool {
	if p == "" {
		return false
	}
	if strings.Contains(p, "waypoint-runner-work-job") || isRunnerJobDir(p) {
		return true
	}
	slash := filepath.ToSlash(p)
	if strings.Contains(slash, "/waypoint/runner/work/job") {
		return true
	}
	segs := strings.Split(slash, "/")
	for i := 0; i+1 < len(segs); i++ {
		if segs[i] == "work" && isRunnerWorkDirName(segs[i+1]) {
			return true
		}
	}
	return false
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isRunnerWorkDirName matches runner job worktree basenames created under
// <cacheDir>/work/: plain job<id>-<rand>, warm job<id>-warm-..., or objective
// job<id>-obj-... (even when --cache-dir / WAYPOINT_RUNNER_CACHE is custom).
func isRunnerWorkDirName(seg string) bool {
	rest, ok := strings.CutPrefix(seg, "job")
	if !ok {
		return false
	}
	idPart, tail, ok := strings.Cut(rest, "-")
	if !ok || !isAllDigits(idPart) || tail == "" {
		return false
	}
	if isAllDigits(tail) {
		return true
	}
	if s, ok := strings.CutPrefix(tail, "warm-"); ok && s != "" {
		return true
	}
	if s, ok := strings.CutPrefix(tail, "obj-"); ok && s != "" {
		return true
	}
	return false
}

func isRunnerCheckoutPath(p string) bool {
	if p == "" {
		return false
	}
	return strings.Contains(p, "waypoint-runner-git") || strings.Contains(filepath.ToSlash(p), "/waypoint/runner/git")
}

// whProject names the project a session worked in, as wp record usage --from-transcripts does:
// the repository of the working directory's checkout, else the directory's
// name; the transcript's directory when it has no working directory.
func whProject(cwd, dirName string) string {
	if isRunnerWorkPath(dirName) || isRunnerWorkPath(cwd) {
		return "runner jobs"
	}
	if cwd != "" {
		for _, cut := range whProjectCut {
			if i := strings.Index(cwd, cut); i > 0 {
				cwd = cwd[:i]
			}
		}
		if b := strings.TrimSuffix(resolveRepo(cwd), ".git"); b != "" && b != "." && b != "/" {
			return b
		}
	}
	return dirName
}

func whLaunch(dirName, cwd, prompt, jobKind string) string {
	switch {
	case jobKind != "":
		return "runner job: " + jobKind
	case isRunnerWorkPath(dirName) || isRunnerWorkPath(cwd):
		return "runner job"
	case isRunnerCheckoutPath(dirName) || isRunnerCheckoutPath(cwd):
		return "runner checkout"
	case traceGivenRE.MatchString(prompt), strings.HasPrefix(prompt, cmpReviewPrompt):
		return "autopilot session"
	}
	return "interactive or unknown"
}

func whCost(model string, u *rawUsage, p burnPrice) whParts {
	cw5, cw1 := u.CacheCreation, int64(0)
	if cc := u.CC; cc != nil && cc.E5m+cc.E1h > 0 {
		cw5, cw1 = cc.E5m, cc.E1h
		if rest := u.CacheCreation - cc.E5m - cc.E1h; rest > 0 {
			cw5 += rest
		}
	}
	inUSD, outUSD, cw5USD, cw1USD, crUSD := p.costParts(model, u.Input, u.Output, cw5, cw1, u.CacheRead)
	return whParts{
		Input: inUSD, Output: outUSD,
		Write5m: cw5USD, Write1h: cw1USD,
		Read: crUSD,
	}
}

// whTrivial are commands that say nothing about what a call did.
var whTrivial = map[string]bool{"cd": true, "echo": true, "printf": true, "true": true, "false": true, "export": true, "set": true, "pwd": true, "sleep": true, "test": true, "[": true, "[[": true, "exit": true, "unset": true, "source": true, ".": true, "mkdir": true, "rm": true, "wait": true, "popd": true, "pushd": true, "": true}

// whTestHeads are the programs that test, build or check by themselves.
var whTestHeads = map[string]bool{"pytest": true, "python -m pytest": true, "tsc": true, "vite": true, "vitest": true, "jest": true, "golangci-lint": true, "gosec": true, "govulncheck": true, "playwright": true, "wp testsum": true, "mvn": true, "gradle": true, "dotnet": true, "ruff": true, "mypy": true, "eslint": true, "prettier": true, "gofmt": true, "staticcheck": true}

// whScriptPrefixes start the names of package scripts that test, build or
// check.
var whScriptPrefixes = []string{"test", "run", "build", "lint", "check", "type", "format", "e2e"}

// whIsTest says a command tests, builds or checks. A tool that also installs
// or runs programs counts only for the subcommands that do.
func whIsTest(cm traceCommand) bool {
	prog, sub, _ := strings.Cut(cm.Head, " ")
	switch prog {
	case "go":
		return sub == "test" || sub == "build" || sub == "vet"
	case "make", "gmake":
		return sub != "install" && sub != "tools"
	case "cargo":
		return slices.Contains([]string{"test", "build", "check", "clippy", "nextest", "bench", "doc", "fmt"}, sub)
	case "npm", "pnpm", "yarn", "bun", "deno":
		return sub == "t" || whTestHeads[sub] || slices.ContainsFunc(whScriptPrefixes, func(p string) bool { return strings.HasPrefix(sub, p) })
	case "npx", "bunx":
		for i := 1; i < len(cm.Words); i++ {
			w := cm.Words[i]
			if w == "-p" || w == "--package" {
				i++ // npx -p @jest/core jest: the package, not the tool run
				continue
			}
			if !strings.HasPrefix(w, "-") {
				tool, _, _ := strings.Cut(path.Base(w), "@")
				return whTestHeads[tool]
			}
		}
		return false
	}
	return whTestHeads[cm.Head] || whTestHeads[prog]
}

// whIsWait says a command only waits for something Waypoint runs.
func whIsWait(cm traceCommand) bool {
	switch cm.Head {
	case "wp pr", "wp ci", "wp request":
		return len(cm.Words) > 2 && cm.Words[2] == "wait"
	}
	return false
}

// whCommandClass sorts one command of a line.
func whCommandClass(cmds []traceCommand, i int, cwd string) string {
	cm := cmds[i]
	wrote, scratch := false, false
	for _, w := range cm.Wrote {
		if w.Kind == "output" {
			continue
		}
		if _, work := traceWritePlace(cmds, i, w, cwd); work {
			wrote = true
		} else {
			scratch = true
		}
	}
	if wrote {
		return whShellEdit
	}
	h := cm.Head
	var class string
	// a filter of another command's output reads and searches no file
	filter := cm.PipeIn && (traceReadH[h] || traceSearchH[h])
	switch {
	case cm.Sub && !scratch && (traceReadH[h] || traceSearchH[h] || h == "git grep" || h == "git ls-files"):
		return "" // a read inside $( ) is not what the call did
	case whTrivial[h], filter:
		class = ""
	case whIsWait(cm):
		class = whWait
	case whIsTest(cm):
		class = whTests
	case h == "wp code" || h == "wp brief" || traceSearchH[h] || h == "git grep" || h == "git ls-files":
		class = whSearch
	case strings.HasPrefix(h, "wp "), h == "wp":
		class = whWP
	case h == "git" || strings.HasPrefix(h, "git "), h == "gh", h == "glab":
		class = whGit
	case traceReadH[h]:
		class = whShellRead
	}
	if scratch && (class == "" || class == whShellRead) {
		return whScratch
	}
	if class == "" && !whTrivial[h] && !filter {
		return whOther
	}
	return class
}

// whUnwrap gives the commands a wp slot run line runs after its "--", so that
// they are classed as themselves; any other command is returned as it is.
func whUnwrap(cm traceCommand, cwd string, mem *traceScripts) []traceCommand {
	i := slices.Index(cm.Words, "--")
	if cm.Head != "wp slot" || i < 0 {
		return []traceCommand{cm}
	}
	words := stripParsed(cm.Words[i+1:])
	if len(words) == 0 {
		return []traceCommand{cm}
	}
	if shells[path.Base(words[0])] {
		if inner, ok := shellDashC(words[1:]); ok {
			var out []traceCommand
			traceCommands(inner, cm.Dir, traceVars(cwd), mem, &out)
			if len(out) > 0 {
				return out
			}
		}
	}
	return []traceCommand{cm.Reword(words, mem, true)}
}

// whCmd is one command of a tool block (or a tool that is not Bash), with the
// class it was filed under.
type whCmd struct {
	Head  string `json:"head"`
	Class string `json:"class"`
	Tool  bool   `json:"tool,omitempty"` // a tool name, not a shell command
}

// whBlockClasses sorts one tool_use block: the classes of every command of
// a Bash line, or the one class of another tool. ships counts the line's real
// wp ship commands (or its aliases, wp done and wp finish).
func (sc *whScan) whBlockClasses(name string, input json.RawMessage, cwd string) (classes []string, ships int, cmds []whCmd) {
	var in traceInput
	_ = json.Unmarshal(input, &in)
	one := func(class string) ([]string, int, []whCmd) {
		return []string{class}, 0, []whCmd{{Head: name, Class: class, Tool: true}}
	}
	switch name {
	case "Read":
		return one(whReadFile)
	case "Grep", "Glob", "LS":
		return one(whSearch)
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		if _, work := traceFile(usageOr(in.FilePath, in.NotebookPath), cwd); !work {
			if name == "Write" {
				sc.mem.KeepWriteInput(input, cwd)
			}
			return one(whScratch)
		}
		return one(whToolEdit)
	case "Agent", "Task", "SendMessage", "TaskStop", "Workflow":
		return one(whDelegate)
	case "TaskOutput", "AgentOutputTool", "BashOutput", "Monitor":
		return one(whWait)
	case "Bash":
		var tcs, all []traceCommand
		traceCommands(in.Command, cwd, traceVars(cwd), &sc.mem, &tcs)
		for _, cm := range tcs {
			all = append(all, whUnwrap(cm, cwd, &sc.mem)...)
		}
		seen := map[string]bool{}
		waits := ""
		for i, cm := range all {
			switch cm.Head {
			case "wp ship", "wp done", "wp finish":
				if !traceHasFlag(cm.Words, "-h", "--help", "--no-ship") {
					ships++
				}
			case "sleep", "wait":
				waits = cm.Head
			}
			if k := whCommandClass(all, i, cwd); k != "" {
				cmds = append(cmds, whCmd{Head: cm.Head, Class: k})
				if !seen[k] {
					seen[k] = true
					classes = append(classes, k)
				}
			}
		}
		if len(classes) == 0 {
			// a line that only waits is waiting; beside other work a sleep
			// is not counted
			head, class := "(shell)", whOther
			if waits != "" {
				head, class = waits, whWait
			} else if len(all) > 0 {
				head = all[0].Head
			}
			classes = []string{class}
			cmds = []whCmd{{Head: head, Class: class}}
		}
		sort.Strings(classes)
		return classes, ships, cmds
	}
	return one(whOther)
}

func (sc *whScan) readFile(f usageFile, prices []burnPrice) error {
	switch f.Harness {
	case "antigravity":
		sc.mem = nil
		return parseAntigravityHarnessFile(f, func(hc harnessCall) { sc.applyHarnessCall(hc, prices) })
	case "codex":
		sc.mem = nil
		return parseCodexHarnessFile(f, func(hc harnessCall) { sc.applyHarnessCall(hc, prices) })
	case "gemini-cli":
		sc.mem = nil
		return parseGeminiCLIHarnessFile(f, func(hc harnessCall) { sc.applyHarnessCall(hc, prices) })
	case "opencode":
		sc.mem = nil
		if f.FileKey == "opencode/db" || isSQLiteFile(f.Path) {
			return parseOpenCodeDB(f.Path, "", sc.since, func(hc harnessCall) { sc.applyHarnessCall(hc, prices) })
		}
		return parseOpenCodeJSONLFile(f, func(hc harnessCall) { sc.applyHarnessCall(hc, prices) })
	case "pi":
		sc.mem = nil
		return parsePiHarnessFile(f, func(hc harnessCall) { sc.applyHarnessCall(hc, prices) })
	}
	fh, err := openTranscriptFile(f.Path)
	if err != nil {
		return err
	}
	defer func() { _ = fh.Close() }()
	dirName := filepath.Base(filepath.Dir(f.Path))
	if !f.Main {
		for d := filepath.Dir(f.Path); d != filepath.Dir(d) && filepath.Base(filepath.Dir(d)) != "projects"; d = filepath.Dir(d) {
			dirName = filepath.Base(filepath.Dir(d))
		}
	}
	skey := whSessionKey("claude", f.Session)
	ses := sc.sessions[skey]
	if ses == nil {
		ses = &whSession{id: f.Session, harness: "claude", models: map[string]float64{}}
		sc.sessions[skey] = ses
	}
	if ses.harness == "" {
		ses.harness = "claude"
	}
	if ses.project == "" {
		ses.project, ses.dir = dirName, dirName
	}
	if f.Main && strings.Contains(dirName, "waypoint-runner-work-job") {
		ses.jobKind = whJobKind(filepath.Dir(f.Path), f.Session)
	}
	// a script one transcript kept says nothing of another's run of that name
	sc.mem = nil
	cwd, trig, sub, started := "", "", "", false
	n := 0       // the line being read
	var at int64 // the last time a record gave
	toolNames := map[string]string{}
	br := bufio.NewReaderSize(fh.Reader(), transcriptReadBuf)
	var long []byte
	for {
		line, rerr := br.ReadSlice('\n')
		if errors.Is(rerr, bufio.ErrBufferFull) {
			long = append(long, line...)
			continue
		}
		if len(long) > 0 {
			line, long = append(long, line...), nil
		}
		n++
		if len(line) > 0 && (bytes.Contains(line, markAssistant) || bytes.Contains(line, markUser) || bytes.Contains(line, markSystem)) {
			var l rawLine
			// a main transcript's sidechain records mirror a subagent's, which
			// has its own file
			if json.Unmarshal(line, &l) == nil && (!f.Main || !l.Sidechain) {
				if l.Cwd != "" {
					cwd = l.Cwd
					if f.Main && !ses.projSet {
						ses.cwd = cwd
						ses.project, ses.projSet = whProject(cwd, dirName), true
					}
				}
				ts := parseTS(l.Timestamp)
				if ts == 0 {
					ts = at
				}
				at = ts
				switch l.Type {
				case "system":
					if l.Subtype == "compact_boundary" {
						trig = "compaction/resume"
						if sc.in(ts) {
							sc.boundaries++
						}
					}
				case "user":
					trig, started = sc.userTrigger(&l, f, ses, toolNames, trig, started, &sub)
				case "assistant":
					trig = sc.assistant(&l, f, ses, n, ts, cwd, trig, sub, toolNames, prices)
					sub = ""
				}
			}
		}
		if errors.Is(rerr, io.EOF) {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// whJobKind is the kind of the runner job that ran a session, from the
// sidecar the runner writes beside its transcripts ("" when none says).
func whJobKind(dir, session string) string {
	fh, err := openRegularTranscript(filepath.Join(dir, jobSidecarFile))
	if err != nil {
		return ""
	}
	defer func() { _ = fh.Close() }()
	var m jobMeta
	if json.NewDecoder(io.LimitReader(fh, 1<<20)).Decode(&m) != nil || !slices.Contains(m.Sessions, session) && m.SessionID != session {
		return ""
	}
	return m.Kind
}

// apiError files an API error record: a limit event when it carries
// rate_limit_info (or, without it, when its text mentions a limit), else a
// count of its kind.
func (sc *whScan) apiError(l *rawLine, text, session, harness string, ts int64) {
	h := cmpStr(harness, "claude")
	// a resumed session's copy of the record is the same event
	key := fmt.Sprintf("%s|%d|%s", h, ts, text)
	if sc.limitSeen[key] {
		return
	}
	sc.limitSeen[key] = true
	ev := whLimit{ts: ts, session: session, harness: h, text: truncRunes(strings.Join(strings.Fields(text), " "), 160)}
	switch {
	case l.APIErrorParams != nil && l.APIErrorParams.RateLimitInfo != nil:
		ri := l.APIErrorParams.RateLimitInfo
		ev.kind, ev.resets, ev.overage, ev.reason, ev.usingOverage = ri.RateLimitType, ri.ResetsAt, ri.OverageStatus, ri.OverageDisabledReason, ri.IsUsingOverage
		if ev.kind == "" {
			ev.kind = "unclassified"
		}
	case core.PlanLimitText(text):
		ev.kind = "unclassified"
	default:
		kind := l.APIError
		if kind == "" {
			kind = "unnamed"
		}
		sc.apiErrors[kind]++
		return
	}
	sc.limits = append(sc.limits, ev)
}

func whText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	var blocks []rawBlock
	_ = json.Unmarshal(raw, &blocks)
	var b strings.Builder
	for _, k := range blocks {
		if k.Type == "text" {
			b.WriteString(k.Text)
		}
	}
	return b.String()
}

func (sc *whScan) userTrigger(l *rawLine, f usageFile, ses *whSession, toolNames map[string]string, trig string, started bool, sub *string) (string, bool) {
	*sub = ""
	if l.Message == nil {
		return trig, started
	}
	var blocks []rawBlock
	if c := l.Message.Content; len(c) > 0 && c[0] == '[' {
		_ = json.Unmarshal(c, &blocks)
	}
	for _, b := range blocks {
		if b.Type == "tool_result" {
			if s, ok := sc.shipIDs[b.ToolUseID]; ok {
				delete(sc.shipIDs, b.ToolUseID)
				if !b.IsError {
					s.call.ships += s.n
				}
			}
		}
	}
	for _, b := range blocks {
		if b.Type == "tool_result" {
			name := toolNames[b.ToolUseID]
			if name == "" {
				name = "unknown tool"
			}
			return "tool result: " + name, true
		}
	}
	text := whText(l.Message.Content)
	// what /compact prints after its summary does not wake the next call
	if trig == "compaction/resume" {
		if t := strings.TrimSpace(text); strings.HasPrefix(t, "<local-command") || strings.HasPrefix(t, "<command-name>") {
			return trig, started
		}
	}
	switch {
	case l.IsCompactSummary:
		return "compaction/resume", true
	case l.IsMeta:
		*sub = whMetaKind(text)
		return "meta/hook message", true
	case !f.Main && !started:
		return "subagent task prompt", true
	}
	switch cmpPromptKind(text) {
	case 'n':
		return "notification/peer message", true
	case 'x':
		return "keep-warm/interrupt", true
	}
	if f.Main && ses.prompt == "" {
		if t := strings.TrimSpace(core.UnwrapPasted(text)); t != "" && !strings.HasPrefix(t, "<local-command") && !strings.HasPrefix(t, "<command-name>") && !strings.HasPrefix(t, "Caveat:") {
			ses.prompt = t
		}
	}
	return "typed prompt", true
}

func (sc *whScan) assistant(l *rawLine, f usageFile, ses *whSession, line int, ts int64, cwd, trig, sub string, toolNames map[string]string, prices []burnPrice) string {
	m := l.Message
	if m == nil {
		return trig
	}
	var blocks []rawBlock
	if len(m.Content) > 0 && m.Content[0] == '[' {
		_ = json.Unmarshal(m.Content, &blocks)
	}
	for _, b := range blocks {
		if b.Type == "tool_use" && b.ID != "" {
			toolNames[b.ID] = b.Name
		}
	}
	model := cleanModel(m.Model)
	if l.IsAPIError {
		if sc.in(ts) {
			sc.apiError(l, whText(m.Content), f.Session, "claude", ts)
		}
		return trig
	}
	if model == "<synthetic>" {
		if sc.in(ts) {
			sc.synthetic++
			for _, b := range blocks {
				if b.Type == "tool_use" {
					cl, _, _ := sc.whBlockClasses(b.Name, b.Input, cwd)
					sc.scriptTool[strings.Join(cl, "+")]++
				}
			}
		}
		return trig
	}
	if model == "" || strings.HasPrefix(model, "<") || m.Usage == nil {
		return trig
	}
	key := m.ID + "\x00" + l.RequestID
	if m.ID == "" {
		key = fmt.Sprintf("%s\x00line %d", f.Path, line)
	}
	call := sc.calls[key]
	if call == nil {
		call = &whCall{session: f.Session, sessionKey: whSessionKey("claude", f.Session), harness: "claude", file: f.Path, kind: f.Kind, main: f.Main, ts: ts, trigger: trig, sub: sub, blockIDs: map[string]bool{}, project: ses.project}
		if trig == "" {
			call.trigger = "session start"
		}
		sc.calls[key] = call
		sc.order = append(sc.order, call)
	}
	u := m.Usage
	if size := u.Input + u.Output + u.CacheCreation + u.CacheRead; size >= call.size {
		p, known := burnPriceKnown(prices, model)
		call.size, call.model, call.parts, call.assumed = size, model, whCost(model, u, p), !known
		call.ctx = u.Input + u.CacheRead + u.CacheCreation
	}
	for _, b := range blocks {
		if b.Type != "tool_use" || (b.ID != "" && call.blockIDs[b.ID]) {
			continue
		}
		call.blockIDs[b.ID] = true
		cl, ships, cmds := sc.whBlockClasses(b.Name, b.Input, cwd)
		call.blocks = append(call.blocks, cl)
		call.cmds = append(call.cmds, cmds)
		switch {
		case ships > 0 && b.ID != "":
			sc.shipIDs[b.ID] = whShip{call, ships}
		case ships > 0:
			call.ships += ships
		}
	}
	return "continuation"
}

// applyHarnessCall records one normalized call from a non-Claude harness
// (Antigravity, Codex, OpenCode, Gemini CLI) into the whScan accumulator.
func (sc *whScan) applyHarnessCall(hc harnessCall, prices []burnPrice) {
	skey := whSessionKey(hc.Harness, hc.Session)
	ses := sc.sessions[skey]
	if ses == nil {
		ses = &whSession{id: hc.Session, harness: hc.Harness, models: map[string]float64{}}
		sc.sessions[skey] = ses
	}
	if ses.harness == "" {
		ses.harness = hc.Harness
	}
	fallbackDir := cmpStr(hc.Harness, "unknown")
	if ses.project == "" {
		ses.project, ses.dir = fallbackDir, fallbackDir
	}
	if hc.Cwd != "" && (!ses.projSet || (hc.Main && !ses.mainProjSet)) {
		ses.cwd = hc.Cwd
		ses.project, ses.projSet = whProject(hc.Cwd, fallbackDir), true
		if hc.Main {
			ses.mainProjSet = true
		}
		if ses.dir == fallbackDir {
			ses.dir = filepath.Base(hc.Cwd)
		}
	}
	if hc.Main && ses.prompt == "" && hc.Prompt != "" {
		ses.prompt = hc.Prompt
	}
	if hc.Compact {
		if sc.in(hc.TS) {
			sc.boundaries++
		}
		return
	}
	if hc.Error != "" {
		if sc.in(hc.TS) {
			sc.apiError(&rawLine{APIError: hc.Harness + "_error"}, hc.Error, hc.Session, fallbackDir, hc.TS)
		}
	}
	size := hc.Input + hc.Output + hc.CW5 + hc.CW1 + hc.CR
	if hc.Model == "" || strings.HasPrefix(hc.Model, "<") || size == 0 {
		return
	}
	key := hc.Key
	if key == "" {
		key = fmt.Sprintf("%s\x00%d\x00%d", hc.File, hc.TS, len(sc.order))
	}
	call := sc.calls[key]
	if call == nil {
		trig := hc.Trigger
		if trig == "" {
			trig = "session start"
		}
		call = &whCall{
			session:    hc.Session,
			sessionKey: skey,
			harness:    fallbackDir,
			file:       hc.File,
			kind:       cmpStr(hc.Kind, "main"),
			main:       hc.Main,
			ts:         hc.TS,
			trigger:    trig,
			blockIDs:   map[string]bool{},
			project:    ses.project,
		}
		sc.calls[key] = call
		sc.order = append(sc.order, call)
	} else if !hc.Rewrite {
		return
	} else if hc.TS > 0 {
		call.ts = hc.TS
	}
	parts, assumed, _ := resolveHarnessCost(prices, hc.Model, hc.Input, hc.Output, hc.CW5, hc.CW1, hc.CR, hc.CostHint, false)
	call.size = size
	call.model = hc.Model
	call.parts = parts
	call.assumed = assumed
	call.errored = hc.Error != ""
	call.ctx = hc.Input + hc.CR + hc.CW5 + hc.CW1
	call.blocks = nil
	call.cmds = nil
	call.ships = 0
	for _, tc := range hc.Tools {
		cl, ships, cmds := sc.whBlockClasses(tc.Name, tc.Input, hc.Cwd)
		call.blocks = append(call.blocks, cl)
		call.cmds = append(call.cmds, cmds)
		if ships > 0 && tc.Outcome == "ok" {
			call.ships += ships
		}
	}
}

// ---- the report ----

type whModelRow struct {
	Model     string  `json:"model"`
	Calls     int     `json:"calls"`
	Cost      float64 `json:"cost"`
	MedianCtx int64   `json:"median_context"`
	whParts
}

type whAgentRow struct {
	Agent  string  `json:"agent"`
	Runs   int     `json:"runs"`
	Calls  int     `json:"calls"`
	Cost   float64 `json:"cost"`
	Median float64 `json:"median_per_run"`
	Max    float64 `json:"max_per_run"`
}

type whGroupRow struct {
	Name     string  `json:"name"`
	Sessions int     `json:"sessions"`
	Calls    int     `json:"calls"`
	Cost     float64 `json:"cost"`
}

type whClassRow struct {
	Class string  `json:"class"`
	Calls int     `json:"calls"`
	Cost  float64 `json:"cost"`
}

type whActivity struct {
	Model   string       `json:"model"`
	Calls   int          `json:"calls"`
	Cost    float64      `json:"cost"`
	Classes []whClassRow `json:"classes"`
}

type whTriggerRow struct {
	Trigger string         `json:"trigger"`
	Calls   int            `json:"calls"`
	Cost    float64        `json:"cost"`
	Detail  []whTriggerRow `json:"detail,omitempty"` // meta messages by kind
}

// whCommandRow is a command head in the costliest-commands list.
type whCommandRow struct {
	Head  string  `json:"head"`
	Class string  `json:"class"`
	Tool  bool    `json:"tool,omitempty"`
	Calls int     `json:"calls"`
	Cost  float64 `json:"cost"`
}

type whCommands struct {
	Model    string         `json:"model"` // "premium main threads"
	Commands []whCommandRow `json:"commands"`
	// OtherTools are the tools other than Bash filed under "other"
	OtherTools []whCommandRow `json:"other_tools"`
}

type whPhaseRow struct {
	Session string  `json:"session"`
	Project string  `json:"project"`
	Ships   int     `json:"ships"`
	Before  float64 `json:"before_first_ship"`
	After   float64 `json:"after_first_ship"`
	// FirstShipBeforeWindow: the session's first ship came before --since, so
	// Before holds only what the window shows of the time before it.
	FirstShipBeforeWindow bool `json:"first_ship_before_window"`
}

type whPhase struct {
	Sessions      []whPhaseRow `json:"sessions"`
	Shipped       int          `json:"sessions_with_ship"`
	Ships         int          `json:"ships"`
	Before        float64      `json:"before_first_ship"`
	After         float64      `json:"after_first_ship"`
	NoShipSession int          `json:"sessions_without_ship"`
	NoShipCost    float64      `json:"cost_without_ship"`
	BeforeWindow  int          `json:"first_ship_before_window"`
}

type whTopRow struct {
	Session string  `json:"session"`
	Harness string  `json:"harness,omitempty"`
	Project string  `json:"project"`
	Launch  string  `json:"launch"`
	Cost    float64 `json:"cost"`
	Main    float64 `json:"main_cost"`
	Calls   int     `json:"calls"`
	Ships   int     `json:"ships"`
	// Model is the main thread's costliest, AvgCtx its mean context per call.
	Model  string `json:"model"`
	AvgCtx int64  `json:"average_context"`
	Prompt string `json:"first_typed_prompt"`
}

type whLimits struct {
	Incidents []whIncident   `json:"incidents"`
	OtherErrs map[string]int `json:"other_api_errors"`
}

type whNotKnown struct {
	Synthetic     int            `json:"synthetic_records"`
	ScriptTools   map[string]int `json:"tool_blocks_run_by_scripts"`
	Compactions   int            `json:"compaction_boundaries"`
	Unreadable    []string       `json:"unreadable_files,omitempty"`
	FilesRead     int            `json:"files_considered"`
	Notes         []string       `json:"notes"`
	LaunchByDir   string         `json:"launch_kind_basis"`
	UnreadableCnt int            `json:"unreadable_count"`
	// UnpricedModels are the models in the window with no known price, left out
	// of dollar totals (matching the server's priceBook).
	UnpricedModels []string `json:"unpriced_models,omitempty"`
}

type whReport struct {
	Since     string         `json:"since"`
	Until     string         `json:"until"`
	Cost      float64        `json:"cost"`
	Calls     int            `json:"calls"`
	Sessions  int            `json:"sessions"`
	Parts     whParts        `json:"cost_parts"`
	Models    []whModelRow   `json:"models"`
	Harnesses []whGroupRow   `json:"harnesses,omitempty"`
	Agents    []whAgentRow   `json:"agents"`
	Projects  []whGroupRow   `json:"projects"`
	Launches  []whGroupRow   `json:"launch_kinds"`
	Activity  []whActivity   `json:"premium_main_activity"`
	Triggers  []whTriggerRow `json:"triggers"`
	Commands  whCommands     `json:"premium_main_costliest_commands"`
	Phase     whPhase        `json:"phase"`
	Top       []whTopRow     `json:"top_sessions"`
	Limits    whLimits       `json:"limit_events"`
	NotKnown  whNotKnown     `json:"not_counted_or_not_known"`
	TopN      int            `json:"top"`
}

func (sc *whScan) report(top int) *whReport {
	r := &whReport{Since: time.UnixMilli(sc.since).UTC().Format(time.RFC3339), Until: time.UnixMilli(sc.end).UTC().Format(time.RFC3339), TopN: top}
	models := map[string]*whModelRow{}
	ctxs := map[string][]int64{}
	runs := map[string]map[string]float64{} // agent kind -> transcript -> cost
	agentCalls := map[string]int{}
	projects := map[string]*whGroupRow{}
	harnesses := map[string]*whGroupRow{}
	launches := map[string]*whGroupRow{}
	acts := map[string]*whActivity{}
	actClass := map[string]map[string]*whClassRow{}
	trigs := map[string]*whTriggerRow{}
	metas := map[string]*whTriggerRow{}
	cmdRows := map[string]*whCommandRow{}
	cmdCalls := map[string]map[*whCall]bool{}
	for _, s := range sc.sessions {
		s.cost, s.mainCost, s.calls, s.ships, s.firstShip, s.mainCtx, s.mainCalls = 0, 0, 0, 0, 0, 0, 0
		s.models = map[string]float64{}
	}
	assumed := map[string]bool{}
	sessSeen := map[string]bool{}
	for _, c := range sc.order {
		ses := sc.sessions[c.sessionKey]
		// a ship after --until is not yet a ship as far as this window goes
		if c.main && c.ships > 0 && c.ts < sc.end && (ses.firstShip == 0 || c.ts < ses.firstShip) {
			ses.firstShip = c.ts
		}
	}
	for _, c := range sc.order {
		if !sc.in(c.ts) {
			continue
		}
		ses := sc.sessions[c.sessionKey]
		cost := c.parts.total()
		r.Cost += cost
		r.Calls++
		r.Parts.add(c.parts)
		sessSeen[c.sessionKey] = true
		ses.cost += cost
		ses.calls++
		if c.assumed {
			assumed[c.model] = true
		}
		if c.main {
			ses.mainCost += cost
			ses.models[c.model] += cost
			ses.mainCtx += c.ctx
			ses.mainCalls++
			ses.ships += c.ships
		}
		mr := models[c.model]
		if mr == nil {
			mr = &whModelRow{Model: c.model}
			models[c.model] = mr
		}
		mr.Calls++
		mr.Cost += cost
		mr.add(c.parts)
		ctxs[c.model] = append(ctxs[c.model], c.ctx)

		agent := "main"
		if !c.main {
			agent = c.kind
		}
		agentCalls[agent]++
		if runs[agent] == nil {
			runs[agent] = map[string]float64{}
		}
		runs[agent][c.runID()] += cost

		if c.main {
			if premiumModel(c.model) {
				a := acts[c.model]
				if a == nil {
					a = &whActivity{Model: c.model}
					acts[c.model] = a
					actClass[c.model] = map[string]*whClassRow{}
				}
				a.Calls++
				a.Cost += cost
				for k, share := range c.shares() {
					row := actClass[c.model][k]
					if row == nil {
						row = &whClassRow{Class: k}
						actClass[c.model][k] = row
					}
					row.Cost += cost * share
					row.Calls++
				}
			}
		}
		trigs[c.trigger] = bump(trigs[c.trigger], &whTriggerRow{Trigger: c.trigger}, cost)
		if c.sub != "" {
			metas[c.sub] = bump(metas[c.sub], &whTriggerRow{Trigger: c.sub}, cost)
		}
		if c.main && premiumModel(c.model) {
			for _, cmds := range c.cmds {
				for _, cm := range cmds {
					k := cm.Class + "\x00" + cm.Head
					row := cmdRows[k]
					if row == nil {
						row = &whCommandRow{Head: cm.Head, Class: cm.Class, Tool: cm.Tool}
						cmdRows[k] = row
						cmdCalls[k] = map[*whCall]bool{}
					}
					row.Cost += cost / float64(len(c.cmds)) / float64(len(cmds))
					cmdCalls[k][c] = true
				}
			}
		}
	}
	for _, mr := range models {
		mr.MedianCtx = median(ctxs[mr.Model])
		r.Models = append(r.Models, *mr)
	}
	sort.Slice(r.Models, func(i, j int) bool {
		a, b := r.Models[i], r.Models[j]
		return a.Cost > b.Cost || a.Cost == b.Cost && a.Model < b.Model
	})
	for a, byRun := range runs {
		row := whAgentRow{Agent: a, Runs: len(byRun), Calls: agentCalls[a]}
		var v []float64
		for _, x := range byRun {
			row.Cost += x
			v = append(v, x)
			row.Max = max(row.Max, x)
		}
		sort.Float64s(v)
		row.Median = v[len(v)/2]
		r.Agents = append(r.Agents, row)
	}
	sort.Slice(r.Agents, func(i, j int) bool {
		a, b := r.Agents[i], r.Agents[j]
		return a.Cost > b.Cost || a.Cost == b.Cost && a.Agent < b.Agent
	})
	for id := range sessSeen {
		s := sc.sessions[id]
		launch := whLaunch(s.dir, s.cwd, s.prompt, s.jobKind)
		s.launch = launch
		hname := cmpStr(s.harness, "claude")
		for _, g := range []struct {
			m    map[string]*whGroupRow
			name string
		}{{projects, s.project}, {harnesses, hname}, {launches, launch}} {
			row := g.m[g.name]
			if row == nil {
				row = &whGroupRow{Name: g.name}
				g.m[g.name] = row
			}
			row.Cost += s.cost
			row.Calls += s.calls
			row.Sessions++
		}
	}
	r.Projects, r.Harnesses, r.Launches = groupRows(projects), groupRows(harnesses), groupRows(launches)
	for _, a := range acts {
		for _, row := range actClass[a.Model] {
			a.Classes = append(a.Classes, *row)
		}
		sort.Slice(a.Classes, func(i, j int) bool { return a.Classes[i].Cost > a.Classes[j].Cost })
		r.Activity = append(r.Activity, *a)
	}
	sort.Slice(r.Activity, func(i, j int) bool { return r.Activity[i].Cost > r.Activity[j].Cost })
	for _, t := range trigs {
		if t.Trigger == "meta/hook message" {
			for _, m := range metas {
				t.Detail = append(t.Detail, *m)
			}
			sort.Slice(t.Detail, func(i, j int) bool { return t.Detail[i].Cost > t.Detail[j].Cost })
		}
		r.Triggers = append(r.Triggers, *t)
	}
	r.Commands.Model = "premium main threads"
	for k, row := range cmdRows {
		row.Calls = len(cmdCalls[k])
		r.Commands.Commands = append(r.Commands.Commands, *row)
		if row.Tool && row.Class == whOther {
			r.Commands.OtherTools = append(r.Commands.OtherTools, *row)
		}
	}
	for _, l := range []*[]whCommandRow{&r.Commands.Commands, &r.Commands.OtherTools} {
		rows := *l
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].Cost != rows[j].Cost {
				return rows[i].Cost > rows[j].Cost
			}
			return rows[i].Head < rows[j].Head
		})
	}
	sort.Slice(r.Triggers, func(i, j int) bool { return r.Triggers[i].Cost > r.Triggers[j].Cost })

	// phase: main-thread cost either side of the session's first real wp ship
	before, after := map[string]float64{}, map[string]float64{}
	for _, c := range sc.order {
		if !c.main || !sc.in(c.ts) {
			continue
		}
		s := sc.sessions[c.sessionKey]
		if s.firstShip != 0 && c.ts > s.firstShip {
			after[c.sessionKey] += c.parts.total()
		} else {
			before[c.sessionKey] += c.parts.total()
		}
	}
	for skey := range sessSeen {
		s := sc.sessions[skey]
		if s.mainCost == 0 {
			continue
		}
		if s.firstShip == 0 {
			r.Phase.NoShipSession++
			r.Phase.NoShipCost += before[skey]
			continue
		}
		r.Phase.Shipped++
		r.Phase.Ships += s.ships
		r.Phase.Before += before[skey]
		r.Phase.After += after[skey]
		r.Phase.Sessions = append(r.Phase.Sessions, whPhaseRow{Session: shortID(s.id), Project: s.project, Ships: s.ships, Before: before[skey], After: after[skey], FirstShipBeforeWindow: s.firstShip < sc.since})
		if s.firstShip < sc.since {
			r.Phase.BeforeWindow++
		}
	}
	sort.Slice(r.Phase.Sessions, func(i, j int) bool { return r.Phase.Sessions[i].After > r.Phase.Sessions[j].After })

	var skeys []string
	for skey := range sessSeen {
		skeys = append(skeys, skey)
	}
	sort.Slice(skeys, func(i, j int) bool {
		a, b := sc.sessions[skeys[i]], sc.sessions[skeys[j]]
		if a.cost != b.cost {
			return a.cost > b.cost
		}
		return skeys[i] < skeys[j]
	})
	r.Sessions = len(skeys)
	for i, skey := range skeys {
		if top > 0 && i >= top {
			break
		}
		s := sc.sessions[skey]
		row := whTopRow{Session: shortID(s.id), Harness: cmpStr(s.harness, "claude"), Project: s.project, Launch: s.launch, Cost: s.cost, Main: s.mainCost, Calls: s.calls, Ships: s.ships, Prompt: truncRunes(strings.Join(strings.Fields(s.prompt), " "), 100)}
		for m, cost := range s.models {
			if row.Model == "" || cost > s.models[row.Model] || cost == s.models[row.Model] && m < row.Model {
				row.Model = m
			}
		}
		if s.mainCalls > 0 {
			row.AvgCtx = s.mainCtx / int64(s.mainCalls)
		}
		r.Top = append(r.Top, row)
	}

	r.Limits = sc.limitIncidents()
	r.NotKnown = whNotKnown{
		Synthetic: sc.synthetic, ScriptTools: sc.scriptTool, Compactions: sc.boundaries, Unreadable: sc.unreadable, UnreadableCnt: len(sc.unreadable), FilesRead: sc.files,
		LaunchByDir: "a runner job's kind from its wp-job.json, else the project directory name (waypoint-runner-work-job, waypoint-runner-git) and the first prompt (Autopilot assigned, review prompt); the transcript has no launch field",
		Notes: []string{
			"dollars are list price from wp's price table, not percent of a quota: no client code converts one to the other",
			"<synthetic> records carry no usage (zero-usage inner calls of REPL scripts): left out of calls and cost; their tool blocks are counted under tool_blocks_run_by_scripts",
			"compaction boundaries: the summarising call carries no usage in transcripts, so its cost is not in the totals",
			"other machines are not included: this reads only this machine's local transcripts (or --dir when set); runner jobs that delete their transcripts are missing",
			"launch kinds, but for runner jobs that say theirs, are guessed from directory names and first prompts; a session that matches none is listed as interactive or unknown",
			"activity classes split a call's cost equally over its tool blocks (and a block's over the classes of its commands): a judgement, not a measurement",
		},
	}
	for m := range assumed {
		r.NotKnown.UnpricedModels = append(r.NotKnown.UnpricedModels, m)
	}
	sort.Strings(r.NotKnown.UnpricedModels)
	return r
}

func groupRows(m map[string]*whGroupRow) []whGroupRow {
	var out []whGroupRow
	for _, v := range m {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Cost > out[j].Cost || out[i].Cost == out[j].Cost && out[i].Name < out[j].Name
	})
	return out
}

func bump(row, fresh *whTriggerRow, cost float64) *whTriggerRow {
	if row == nil {
		row = fresh
	}
	row.Calls++
	row.Cost += cost
	return row
}

func (c *whCall) runID() string { return c.session + "\x00" + c.kind + "\x00" + c.file }

func (sc *whScan) writeCSV(p string) error {
	fh, err := os.Create(p) // #nosec G304 -- the path the user named
	if err != nil {
		return err
	}
	w := csv.NewWriter(fh)
	_ = w.Write([]string{"session", "file_kind", "ts", "model", "trigger", "tool_classes", "context_tokens", "cost_input", "cost_output", "cost_cache_write_5m", "cost_cache_write_1h", "cost_cache_read", "cost_total"})
	f := func(x float64) string { return fmt.Sprintf("%.6f", x) }
	for _, c := range sc.order {
		if !sc.in(c.ts) {
			continue
		}
		kind := "main"
		if !c.main {
			kind = c.kind
		}
		_ = w.Write([]string{c.session, kind, time.UnixMilli(c.ts).UTC().Format(time.RFC3339), c.model, c.trigger, strings.Join(c.classes(), "+"), fmt.Sprint(c.ctx),
			f(c.parts.Input), f(c.parts.Output), f(c.parts.Write5m), f(c.parts.Write1h), f(c.parts.Read), f(c.parts.total())})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		_ = fh.Close()
		return err
	}
	return fh.Close()
}

var whTagRE = lazyre.New(`^<([A-Za-z][\w-]*)[^>]*>`)

// whMetaKind says what a meta message is from its leading tag or first
// words: a system-reminder is told by the words after the tag.
func whMetaKind(text string) string {
	t := strings.TrimSpace(text)
	tag := ""
	if m := whTagRE.FindStringSubmatch(t); m != nil {
		tag, t = m[1], strings.TrimSpace(t[len(m[0]):])
		if tag != "system-reminder" {
			return "<" + tag + ">"
		}
	}
	w := strings.Fields(t)
	if len(w) > 5 {
		w = w[:5]
	}
	kind := truncRunes(strings.Join(w, " "), 50)
	if tag != "" {
		return "<" + tag + "> " + kind
	}
	if kind == "" {
		return "(empty)"
	}
	return kind
}
